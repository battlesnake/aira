//! Deterministic `aira_impact` handler:
//! - `preflight`: multi-hop blast radius, repo `impact` plugin merge, citation diff check
//! - `diff_diagnostics`: merge-base blob-cached differential checker findings (new/changed only)
//! - `pr_snapshot`: worktree status, merge-base ahead/behind, conflict hunks, optional `gh pr view`
//! - `query_structured`: deterministic TOML/JSON/JSONL selector & filter

use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet, VecDeque};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::Mutex;
use std::time::{Duration, Instant};

use intel_proto::{
    codes, edge_kind, estimate_tokens, redact_json_value, redact_secrets_str, redact_slice,
    CheckerOutcome, CheckerStatus, CitationDiff, ConflictHunk, DiagnosticFinding,
    DiffDiagnosticsReport, EdgeConfidence, ImpactNode, ImpactOperation, ImpactParams,
    ImpactPluginInput, ImpactResult, IndexState, IntelConfig, PrSnapshotReport, PreflightReport,
    StructuredQueryResult, SymbolKind, TokenBudget,
};
use intel_store::{IndexStore, WorktreeScope};
use serde_json::Value;

use crate::plugin_runner::PluginRunner;
use crate::util::{
    classify_unit, extract_citation_id_sets, find_aira_on_path, fnv1a_hash_hex, git_ahead_behind,
    git_blob_sha, git_changed_files, git_current_branch, git_dirty_files, git_resolve_base,
    git_show_file, git_unmerged_files, is_denied_secret_path, is_denied_secret_path_in_worktree,
    is_doc_path, is_git_worktree, is_test_path, load_aira_config, normalize_rel_path,
    require_complete_index, resolve_worktree_path, run_command_with_timeout,
    run_command_with_timeout_and_term_grace, should_confine_checker, strip_confine_stderr_lines,
    wrap_checker_argv_with_confine, CommandOutput, ResolvedBase,
};
use crate::{ToolError, ToolOutcome};

const DEFAULT_IMPACT_BUDGET_TOKENS: u32 = 600;
const MAX_BLAST_HOPS: u8 = 3;
const GO_TEST_PKG_COLLAPSE_THRESHOLD: usize = 10;
const MAX_NAME_CALLERS_WITH_RESOLVED: usize = 5;
const MAX_NAME_ONLY_TEST_PATHS: usize = 25;
/// Run time allowed to one checker process, not counting any wait for admission.
const DEFAULT_CHECKER_TIMEOUT_MS: u64 = 15_000;
/// Bound on all checker runs of one request, admission waits included. Kept under the
/// clients' 5-minute long-job timeout so they receive the per-checker outcomes.
const CHECKER_REQUEST_BOUND: Duration = Duration::from_secs(240);
/// Time a signalled `aira confine` launcher gets to end its job and print its trailer.
const CONFINE_TERM_GRACE: Duration = Duration::from_secs(5);
const MAX_CHECKER_STDERR_CHARS: usize = 1_000;
const GH_TIMEOUT_MS: u64 = 2_000;
const CONFLICT_CONTEXT_LINES: usize = 2;
const NO_BASE: &str = "no base to compare with: found no `origin/HEAD`, `main` or `master` that shares history with HEAD; name one with `--base <ref>`";

static STAGING_SEQ: AtomicU64 = AtomicU64::new(1);
static CONFINE_RUNTIME_UNAVAILABLE: AtomicBool = AtomicBool::new(false);

/// Thread-safe cache of merge-base checker findings keyed by `(checker_name, argv_hash, base_blob_sha)`.
#[derive(Debug, Default)]
pub struct CheckerBlobCache {
    entries: Mutex<HashMap<(String, String, String), Vec<DiagnosticFinding>>>,
}

impl CheckerBlobCache {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn get(
        &self,
        checker: &str,
        argv_hash: &str,
        blob_sha: &str,
    ) -> Option<Vec<DiagnosticFinding>> {
        self.entries
            .lock()
            .ok()?
            .get(&(
                checker.to_string(),
                argv_hash.to_string(),
                blob_sha.to_string(),
            ))
            .cloned()
    }

    pub fn insert(
        &self,
        checker: &str,
        argv_hash: &str,
        blob_sha: &str,
        findings: Vec<DiagnosticFinding>,
    ) {
        if let Ok(mut guard) = self.entries.lock() {
            guard.insert(
                (
                    checker.to_string(),
                    argv_hash.to_string(),
                    blob_sha.to_string(),
                ),
                findings,
            );
        }
    }

    pub fn len(&self) -> usize {
        self.entries.lock().map(|g| g.len()).unwrap_or(0)
    }

    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }
}

/// Execute `aira_impact` using ephemeral plugin and checker caches.
pub fn handle_impact(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    params: &ImpactParams,
) -> Result<ToolOutcome<ImpactResult>, ToolError> {
    let runner = PluginRunner::default();
    let cache = CheckerBlobCache::new();
    handle_impact_with_state(store, scope, params, &runner, &cache)
}

/// Execute `aira_impact` with shared `PluginRunner` and `CheckerBlobCache`.
pub fn handle_impact_with_state(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    params: &ImpactParams,
    plugin_runner: &PluginRunner,
    checker_cache: &CheckerBlobCache,
) -> Result<ToolOutcome<ImpactResult>, ToolError> {
    let worktree_dir = Path::new(&scope.worktree_dir);
    let aira_cfg = load_aira_config(worktree_dir)?;
    let intel_cfg = aira_cfg.intel.unwrap_or_default();
    let mut budget = TokenBudget::from_optional(params.budget_tokens, DEFAULT_IMPACT_BUDGET_TOKENS);

    match params.operation {
        ImpactOperation::Preflight => handle_preflight(
            store,
            scope,
            worktree_dir,
            params,
            &intel_cfg,
            plugin_runner,
            &mut budget,
        ),
        ImpactOperation::DiffDiagnostics => {
            let index_state = store.index_state(scope)?;
            handle_diff_diagnostics(
                scope,
                params,
                &intel_cfg,
                checker_cache,
                &mut budget,
                index_state,
            )
        }
        ImpactOperation::PrSnapshot => {
            let index_state = store.index_state(scope)?;
            handle_pr_snapshot(scope, params, &mut budget, index_state)
        }
        ImpactOperation::QueryStructured => {
            let index_state = store.index_state(scope)?;
            handle_query_structured(worktree_dir, params, &mut budget, index_state)
        }
    }
}

fn unevaluated(message: impl Into<String>, index_state: IndexState) -> ToolError {
    ToolError::Unevaluated {
        code: codes::U_INTEL_UNEVALUATED,
        message: message.into(),
        index_state,
    }
}

/// The files changed since `base`; without a base or an answer from git they are not known.
fn changed_files_since(
    worktree_dir: &Path,
    base: Option<&ResolvedBase>,
    index_state: &IndexState,
) -> Result<Vec<String>, ToolError> {
    let base = base.ok_or_else(|| unevaluated(NO_BASE, index_state.clone()))?;
    git_changed_files(worktree_dir, &base.merge_base_sha).ok_or_else(|| {
        let msg = format!(
            "git could not list the files changed since `{}`",
            base.ref_name
        );
        unevaluated(msg, index_state.clone())
    })
}

// ---------------------------------------------------------------------------
// 1. preflight
// ---------------------------------------------------------------------------

fn handle_preflight(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    worktree_dir: &Path,
    params: &ImpactParams,
    intel_cfg: &IntelConfig,
    plugin_runner: &PluginRunner,
    budget: &mut TokenBudget,
) -> Result<ToolOutcome<ImpactResult>, ToolError> {
    let index_state = require_complete_index(store, scope)?;

    let base = git_resolve_base(scope, params.base.as_deref())?;
    let base_sha = base.as_ref().map(|b| b.merge_base_sha.clone());

    let mut seeds: VecDeque<(String, u8)> = VecDeque::new();
    let mut visited_keys: HashSet<String> = HashSet::new();
    let mut unresolved_targets: Vec<String> = Vec::new();
    let mut changed_paths: Vec<String> = Vec::new();
    let mut seed_symbol_kinds: Vec<SymbolKind> = Vec::new();

    match params.targets {
        Some(ref requested) if !requested.is_empty() => {
            let mut seen_files: BTreeSet<String> = BTreeSet::new();
            let mut resolved_count = 0usize;
            let wt_canon = std::fs::canonicalize(worktree_dir).ok();

            for raw_target in requested {
                let trimmed = raw_target.trim();
                if trimmed.is_empty() {
                    continue;
                }
                let file_part_opt = trimmed.split_once("::").map(|(f, _)| f);
                let path_check = file_part_opt.unwrap_or(trimmed);
                if is_denied_secret_path_in_worktree(
                    worktree_dir,
                    wt_canon.as_deref(),
                    Path::new(path_check),
                ) {
                    return Err(ToolError::InvalidArgument(format!(
                        "refusing to inspect sensitive secret/key file `{trimmed}`"
                    )));
                }
                if path_check.starts_with('/') || path_check.contains("..") {
                    let _ = resolve_worktree_path(worktree_dir, path_check)?;
                }

                if let Some(resolved_target) = resolve_preflight_target(
                    store,
                    scope,
                    worktree_dir,
                    trimmed,
                    base_sha.as_deref(),
                )? {
                    resolved_count += 1;
                    seed_symbol_kinds.extend(resolved_target.symbol_kinds);
                    for f in resolved_target.files {
                        if seen_files.insert(f.clone()) {
                            changed_paths.push(f);
                        }
                    }
                    for k in resolved_target.seed_keys {
                        if visited_keys.insert(k.clone()) {
                            seeds.push_back((k, 0));
                        }
                    }
                } else {
                    unresolved_targets.push(trimmed.to_string());
                }
            }

            if resolved_count == 0 {
                return Err(ToolError::NotFound(format!(
                    "none of the requested preflight targets resolved in worktree or index: {}",
                    unresolved_targets.join(", ")
                )));
            }
        }
        _ => {
            changed_paths = changed_files_since(worktree_dir, base.as_ref(), &index_state)?
                .into_iter()
                .filter(|p| !is_denied_secret_path(Path::new(p)))
                .collect();
            for target in &changed_paths {
                if visited_keys.insert(target.clone()) {
                    seeds.push_back((target.clone(), 0));
                }
                for sym in store.symbols_in_file(scope, target)? {
                    seed_symbol_kinds.push(sym.kind);
                    if visited_keys.insert(sym.id.clone()) {
                        seeds.push_back((sym.id, 0));
                    }
                    if visited_keys.insert(sym.qualified_name.clone()) {
                        seeds.push_back((sym.qualified_name, 0));
                    }
                }
            }
        }
    }

    let mut report = PreflightReport {
        base_ref: base.as_ref().map(|b| b.ref_name.clone()),
        changed_paths: changed_paths.clone(),
        unresolved_targets: unresolved_targets.clone(),
        docs_only: !changed_paths.is_empty() && changed_paths.iter().all(|p| is_doc_path(p)),
        ..PreflightReport::default()
    };
    if !unresolved_targets.is_empty() {
        report.warnings.push(format!(
            "unresolved preflight target(s): {}",
            unresolved_targets.join(", ")
        ));
    }

    struct CandidateBlastNode {
        target: String,
        file: String,
        relation: String,
        hops: u8,
        confidence: EdgeConfidence,
        line: u32,
        unit_kind: Option<String>,
    }

    let mut best_nodes: BTreeMap<(String, String), CandidateBlastNode> = BTreeMap::new();
    let mut test_paths_set: BTreeSet<String> = BTreeSet::new();
    let mut name_only_test_paths: BTreeSet<String> = BTreeSet::new();

    while let Some((node_key, hop)) = seeds.pop_front() {
        if hop >= MAX_BLAST_HOPS {
            continue;
        }
        let next_hop = hop + 1;
        for edge in store.edges_to(scope, &node_key)? {
            if edge.kind == edge_kind::COVERS || edge.kind == edge_kind::VERIFIES {
                continue;
            }
            let base_rel = classify_base_impact_relation(&edge);
            let is_name_only = edge.confidence == EdgeConfidence::Name;
            if base_rel == "test_target" {
                if is_name_only {
                    name_only_test_paths.insert(edge.file.clone());
                } else {
                    test_paths_set.insert(edge.file.clone());
                }
            }
            let relation = format_impact_relation(base_rel, edge.confidence);
            let target_label = if edge.src.is_empty() {
                edge.file.clone()
            } else {
                edge.src.clone()
            };
            let unit_kind = classify_unit(&edge.file, &intel_cfg.unit_globs);
            let map_key = (target_label.clone(), edge.file.clone());
            let new_rank = impact_confidence_rank(edge.confidence);
            let should_insert = match best_nodes.get(&map_key) {
                None => true,
                Some(existing) => {
                    let old_rank = impact_confidence_rank(existing.confidence);
                    (
                        new_rank,
                        std::cmp::Reverse(next_hop),
                        std::cmp::Reverse(edge.line),
                    ) > (
                        old_rank,
                        std::cmp::Reverse(existing.hops),
                        std::cmp::Reverse(existing.line),
                    )
                }
            };
            if should_insert {
                best_nodes.insert(
                    map_key,
                    CandidateBlastNode {
                        target: target_label.clone(),
                        file: edge.file.clone(),
                        relation,
                        hops: next_hop,
                        confidence: edge.confidence,
                        line: edge.line,
                        unit_kind,
                    },
                );
            }
            // Never expand hop 2/3 transitively from unresolved trailing-name coincidences.
            if !is_name_only && next_hop < MAX_BLAST_HOPS {
                if !edge.src.is_empty() && visited_keys.insert(edge.src.clone()) {
                    seeds.push_back((edge.src.clone(), next_hop));
                }
                if !edge.file.is_empty() && visited_keys.insert(edge.file.clone()) {
                    seeds.push_back((edge.file.clone(), next_hop));
                }
            }
        }
    }

    let mut all_candidates: Vec<CandidateBlastNode> = best_nodes.into_values().collect();
    // Sort by confidence descending FIRST (`Scip > Plugin > Ast > Name`), then production
    // callers ahead of `test_target` (since `test_paths` already covers test files), then
    // hops, file, line, target so real prod callers are never crowded out by tests or `Name` noise!
    all_candidates.sort_by(|a, b| {
        impact_confidence_rank(b.confidence)
            .cmp(&impact_confidence_rank(a.confidence))
            .then_with(|| {
                is_test_blast_relation(&a.relation).cmp(&is_test_blast_relation(&b.relation))
            })
            .then_with(|| a.hops.cmp(&b.hops))
            .then_with(|| a.file.cmp(&b.file))
            .then_with(|| a.line.cmp(&b.line))
            .then_with(|| a.target.cmp(&b.target))
    });

    let resolved_caller_count = all_candidates
        .iter()
        .filter(|n| n.confidence != EdgeConfidence::Name)
        .count();
    let total_name_caller_count = all_candidates
        .iter()
        .filter(|n| n.confidence == EdgeConfidence::Name)
        .count();

    // Also include changed test files directly in `test_paths`.
    for p in &changed_paths {
        if is_test_path(p) {
            test_paths_set.insert(p.clone());
        }
    }

    // Cap unverified `Name` callers cleanly when high-confidence `Ast`/`Scip`/`Plugin` callers already exist.
    let mut kept_name_callers = 0usize;
    let mut omitted_name_callers = 0usize;
    let mut blast_nodes: Vec<ImpactNode> = Vec::with_capacity(all_candidates.len());
    for cand in all_candidates {
        if cand.confidence == EdgeConfidence::Name && resolved_caller_count > 0 {
            if kept_name_callers >= MAX_NAME_CALLERS_WITH_RESOLVED {
                omitted_name_callers += 1;
                continue;
            }
            kept_name_callers += 1;
        } else if cand.confidence == EdgeConfidence::Name {
            kept_name_callers += 1;
        }
        blast_nodes.push(ImpactNode {
            target: cand.target,
            file: cand.file,
            relation: cand.relation,
            hops: cand.hops,
            confidence: Some(cand.confidence),
            unit_kind: cand.unit_kind,
        });
    }

    if total_name_caller_count > 0 {
        if omitted_name_callers > 0 {
            report.warnings.push(format!(
                "capped {total_name_caller_count} name match (unresolved) caller(s) to {kept_name_callers} (omitted {omitted_name_callers}) because {resolved_caller_count} resolved AST/SCIP/plugin caller(s) exist"
            ));
        } else {
            report.warnings.push(format!(
                "blast_radius includes {kept_name_callers} name match (unresolved) caller(s) (`confidence: \"name\"`) — verify receiver/package qualifier"
            ));
        }
    }

    let all_non_callable_seeds = !seed_symbol_kinds.is_empty()
        && seed_symbol_kinds.iter().all(|k| {
            matches!(
                k,
                SymbolKind::Const
                    | SymbolKind::Var
                    | SymbolKind::TypeAlias
                    | SymbolKind::Struct
                    | SymbolKind::Enum
                    | SymbolKind::Trait
                    | SymbolKind::Interface
            )
        });
    if !report.docs_only && (blast_nodes.is_empty() || all_non_callable_seeds) {
        report.warnings.push(
            "call-graph blast_radius indexes function/method call sites and imports only; constants, types, and function-value references require `git grep`".to_string(),
        );
    }

    // Merge repo `impact` plugin output when configured.
    let mut suites_set: BTreeSet<String> = BTreeSet::new();
    let mut boundaries_set: BTreeSet<String> = BTreeSet::new();
    let mut ratchets_set: BTreeSet<String> = BTreeSet::new();

    if let Some(ref impact_argv) = intel_cfg.plugins.impact {
        let plugin_in = ImpactPluginInput {
            worktree_dir: scope.worktree_dir.clone(),
            paths: changed_paths.clone(),
            base_sha: base_sha.clone(),
        };
        match plugin_runner.run_impact(worktree_dir, impact_argv, &plugin_in) {
            Ok(res) => {
                let pout = res.value;
                suites_set.extend(pout.suites);
                test_paths_set.extend(pout.test_paths);
                if pout.review_tier.is_some() {
                    report.review_tier = pout.review_tier;
                }
                if !pout.docs_only {
                    report.docs_only = false;
                }
                boundaries_set.extend(pout.boundaries);
                ratchets_set.extend(pout.ratchets);
                report.warnings.extend(pout.warnings);
            }
            Err(e) => {
                report.warnings.push(format!("impact plugin warning: {e}"));
            }
        }
    }

    // Citation (`covers:` / `verifies:`) diff consistency check on changed files.
    report.citation_diff = compute_citation_diff(
        store,
        scope,
        worktree_dir,
        &changed_paths,
        base_sha.as_deref(),
        intel_cfg,
        &mut report.warnings,
    )?;

    report.suites = suites_set.into_iter().collect();
    let mut name_matched: Vec<String> = name_only_test_paths
        .difference(&test_paths_set)
        .cloned()
        .collect();
    if name_matched.len() > MAX_NAME_ONLY_TEST_PATHS {
        report.warnings.push(format!(
            "name_matched_test_paths leaves out {} more test file(s) matched by name only",
            name_matched.len() - MAX_NAME_ONLY_TEST_PATHS
        ));
        name_matched.truncate(MAX_NAME_ONLY_TEST_PATHS);
    }
    report.name_matched_test_paths = name_matched;
    report.test_paths = collapse_go_package_test_paths(test_paths_set);
    report.boundaries = boundaries_set.into_iter().collect();
    report.ratchets = ratchets_set.into_iter().collect();

    // Enforce token budget across blast_radius nodes.
    let mut truncated = false;
    let _ = budget.try_consume(32);
    for node in blast_nodes {
        let cost = estimate_tokens(&node.target)
            + estimate_tokens(&node.file)
            + estimate_tokens(&node.relation)
            + 4;
        if budget.try_consume(cost) {
            report.blast_radius.push(node);
        } else {
            truncated = true;
            break;
        }
    }
    if truncated {
        report.warnings.push(format!(
            "blast_radius truncated to fit budget_tokens={}; narrow `targets` or increase budget_tokens",
            budget.limit()
        ));
    }

    let result = ImpactResult {
        operation: ImpactOperation::Preflight,
        preflight: Some(report),
        diagnostics: None,
        pr_snapshot: None,
        structured: None,
    };
    Ok(match base {
        Some(_) => ToolOutcome::ok(result, truncated, index_state),
        None => ToolOutcome::partial_facts(
            result,
            truncated,
            index_state,
            format!("citation changes were not compared: {NO_BASE}"),
        ),
    })
}

fn preflight_looks_like_file_path(raw: &str) -> bool {
    let trimmed = raw.trim();
    if trimmed.is_empty() || trimmed.contains("::") {
        return false;
    }
    if trimmed.contains('/') || trimmed.contains('\\') {
        return true;
    }
    let lower = trimmed.to_ascii_lowercase();
    [
        ".py",
        ".pyi",
        ".rs",
        ".go",
        ".js",
        ".jsx",
        ".ts",
        ".tsx",
        ".mjs",
        ".cjs",
        ".c",
        ".h",
        ".cc",
        ".cpp",
        ".hpp",
        ".md",
        ".markdown",
        ".toml",
        ".json",
        ".jsonl",
        ".yaml",
        ".yml",
        ".sh",
        ".txt",
    ]
    .iter()
    .any(|ext| lower.ends_with(ext))
}

struct ResolvedPreflightTarget {
    files: Vec<String>,
    seed_keys: Vec<String>,
    symbol_kinds: Vec<SymbolKind>,
}

/// Resolves one `preflight` target string against worktree files and indexed symbols,
/// returning `Ok(Some(ResolvedPreflightTarget))` when matched or `Ok(None)` when unresolved.
fn resolve_preflight_target(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    worktree_dir: &Path,
    raw_target: &str,
    base_sha: Option<&str>,
) -> Result<Option<ResolvedPreflightTarget>, ToolError> {
    // 1. `file::symbol` syntax
    if let Some((file_part, sym_part)) = raw_target.split_once("::") {
        if preflight_looks_like_file_path(file_part) {
            let _ = resolve_worktree_path(worktree_dir, file_part)?;
        }
        let file_norm = normalize_rel_path(worktree_dir, file_part);
        let file_syms = store.symbols_in_file(scope, &file_norm)?;
        let matching: Vec<_> = file_syms
            .into_iter()
            .filter(|s| {
                s.name == sym_part
                    || s.qualified_name == raw_target
                    || crate::util::qualified_name_matches_suffix(&s.qualified_name, sym_part)
            })
            .collect();
        if !matching.is_empty() {
            let mut seed_keys = Vec::new();
            let mut symbol_kinds = Vec::new();
            for s in matching {
                symbol_kinds.push(s.kind);
                seed_keys.push(s.id);
                seed_keys.push(s.qualified_name);
            }
            return Ok(Some(ResolvedPreflightTarget {
                files: vec![file_norm],
                seed_keys,
                symbol_kinds,
            }));
        }
        if preflight_looks_like_file_path(file_part) {
            return Ok(None);
        }
    }

    // 2. File path in store, on worktree disk, or deleted vs `base_sha`
    let norm = normalize_rel_path(worktree_dir, raw_target);
    let on_disk = if preflight_looks_like_file_path(raw_target)
        || worktree_dir.join(&norm).symlink_metadata().is_ok()
    {
        let resolved = resolve_worktree_path(worktree_dir, raw_target)?;
        resolved.is_file()
    } else {
        false
    };

    let file_syms = store.symbols_in_file(scope, &norm)?;
    let in_store = !file_syms.is_empty()
        || !store.doc_sections(scope, &norm)?.is_empty()
        || !store.edges_to(scope, &norm)?.is_empty()
        || !store.edges_from(scope, &norm)?.is_empty();
    let in_base = base_sha
        .and_then(|sha| git_blob_sha(worktree_dir, sha, &norm))
        .is_some();

    if on_disk || in_store || in_base {
        let mut seed_keys = vec![norm.clone()];
        let mut symbol_kinds = Vec::with_capacity(file_syms.len());
        for sym in file_syms {
            symbol_kinds.push(sym.kind);
            seed_keys.push(sym.id);
            seed_keys.push(sym.qualified_name);
        }
        return Ok(Some(ResolvedPreflightTarget {
            files: vec![norm],
            seed_keys,
            symbol_kinds,
        }));
    }

    if preflight_looks_like_file_path(raw_target) {
        return Ok(None);
    }

    // 3. Symbol name / qualified_name in store
    let found = store.find_symbols(scope, raw_target, 32)?;
    if !found.is_empty() {
        let exact: Vec<_> = found
            .iter()
            .filter(|s| {
                s.id == raw_target || s.qualified_name == raw_target || s.name == raw_target
            })
            .cloned()
            .collect();
        let chosen = if !exact.is_empty() { exact } else { found };
        let mut files = Vec::new();
        let mut seed_keys = Vec::new();
        let mut symbol_kinds = Vec::with_capacity(chosen.len());
        for s in chosen {
            symbol_kinds.push(s.kind);
            if !files.contains(&s.file) {
                files.push(s.file);
            }
            seed_keys.push(s.id);
            seed_keys.push(s.qualified_name);
        }
        return Ok(Some(ResolvedPreflightTarget {
            files,
            seed_keys,
            symbol_kinds,
        }));
    }

    Ok(None)
}

fn impact_confidence_rank(c: EdgeConfidence) -> u8 {
    match c {
        EdgeConfidence::Scip => 3,
        EdgeConfidence::Plugin => 2,
        EdgeConfidence::Ast => 1,
        EdgeConfidence::Name => 0,
    }
}

fn classify_base_impact_relation(edge: &intel_proto::EdgeRecord) -> &'static str {
    let k = edge.kind.to_ascii_lowercase();
    if k == edge_kind::MESH_CALLS || k.contains("mesh") {
        "mesh_peer"
    } else if k == edge_kind::CONTRACT_BINDS || k.contains("contract") {
        "contract_consumer"
    } else if k == edge_kind::TESTS || is_test_path(&edge.file) {
        "test_target"
    } else {
        "prod_caller"
    }
}

fn is_test_blast_relation(relation: &str) -> bool {
    relation.starts_with("test_target") || relation.starts_with("name_test_target")
}

fn format_impact_relation(base_relation: &'static str, confidence: EdgeConfidence) -> String {
    if confidence == EdgeConfidence::Name {
        match base_relation {
            "test_target" => "name_test_target (name match (unresolved))".to_string(),
            _ => "name_caller (name match (unresolved))".to_string(),
        }
    } else {
        base_relation.to_string()
    }
}

/// Collapses Go package directories with `> 10` affected `*_test.go` files into
/// `./<pkg_dir>` package test targets (`T04`), keeping exact file paths when
/// `<= 10` or non-Go.
fn collapse_go_package_test_paths(test_paths_set: BTreeSet<String>) -> Vec<String> {
    let mut go_by_pkg: BTreeMap<String, Vec<String>> = BTreeMap::new();
    let mut out: BTreeSet<String> = BTreeSet::new();

    for p in test_paths_set {
        let norm = p.replace('\\', "/");
        if norm.ends_with("_test.go") {
            let pkg_dir = Path::new(&norm)
                .parent()
                .map(|d| d.to_string_lossy().into_owned())
                .unwrap_or_default();
            go_by_pkg.entry(pkg_dir).or_default().push(p);
        } else {
            out.insert(p);
        }
    }

    for (pkg_dir, files) in go_by_pkg {
        if files.len() > GO_TEST_PKG_COLLAPSE_THRESHOLD {
            let pkg_target = if pkg_dir.is_empty() || pkg_dir == "." {
                ".".to_string()
            } else {
                let clean = pkg_dir.trim_start_matches("./");
                format!("./{clean}")
            };
            out.insert(pkg_target);
        } else {
            out.extend(files);
        }
    }

    out.into_iter().collect()
}

fn compute_citation_diff(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    worktree_dir: &Path,
    changed_paths: &[String],
    base_sha: Option<&str>,
    intel_cfg: &IntelConfig,
    warnings: &mut Vec<String>,
) -> Result<CitationDiff, ToolError> {
    let mut added_covers = BTreeSet::new();
    let mut removed_covers = BTreeSet::new();
    let mut added_verifies = BTreeSet::new();
    let mut removed_verifies = BTreeSet::new();
    let mut live_ids = BTreeSet::new();

    for rel in changed_paths {
        let head_text = resolve_worktree_path(worktree_dir, rel)
            .ok()
            .and_then(|p| std::fs::read_to_string(p).ok())
            .unwrap_or_default();
        let (head_c, head_v) = extract_citation_id_sets(&head_text, intel_cfg);
        // Without a base no citation is known to be added or removed.
        let (base_c, base_v) = match base_sha {
            Some(sha) => {
                let base_text = git_show_file(worktree_dir, sha, rel).unwrap_or_default();
                extract_citation_id_sets(&base_text, intel_cfg)
            }
            None => (head_c.clone(), head_v.clone()),
        };

        for id in head_c.difference(&base_c) {
            added_covers.insert(id.clone());
        }
        for id in base_c.difference(&head_c) {
            removed_covers.insert(id.clone());
        }
        for id in head_v.difference(&base_v) {
            added_verifies.insert(id.clone());
        }
        for id in base_v.difference(&head_v) {
            removed_verifies.insert(id.clone());
        }
        live_ids.extend(head_c);
        live_ids.extend(head_v);
    }

    let mut dangling_ids = BTreeSet::new();
    for id in &live_ids {
        match store.ledger_entry(scope, id)? {
            None => {
                dangling_ids.insert(id.clone());
            }
            Some(rec) if rec.is_dead => {
                warnings.push(format!(
                    "changed file cites dead/retired ledger entry `{}` (status `{}`)",
                    rec.id, rec.status
                ));
            }
            Some(_) => {}
        }
    }

    Ok(CitationDiff {
        added_covers: added_covers.into_iter().collect(),
        removed_covers: removed_covers.into_iter().collect(),
        added_verifies: added_verifies.into_iter().collect(),
        removed_verifies: removed_verifies.into_iter().collect(),
        dangling_ids: dangling_ids.into_iter().collect(),
    })
}

// ---------------------------------------------------------------------------
// 2. diff_diagnostics
// ---------------------------------------------------------------------------

/// RAII temporary staging directory under `~/tmp/` (never `/tmp`, per CLAUDE.md).
struct BaseStagingDir {
    path: PathBuf,
}

impl BaseStagingDir {
    fn create() -> Result<Self, ToolError> {
        let seq = STAGING_SEQ.fetch_add(1, Ordering::Relaxed);
        let pid = std::process::id();
        let leaf = format!("aira-intel-base-{pid}-{seq}");

        let mut roots: Vec<PathBuf> = Vec::new();
        if let Some(dir) = std::env::var_os("AIRA_INTEL_TMPDIR") {
            if !dir.is_empty() {
                roots.push(PathBuf::from(dir));
            }
        }
        if let Some(home) = std::env::var_os("HOME") {
            roots.push(PathBuf::from(home).join("tmp"));
        }
        if let Some(cargo_tmp) = std::env::var_os("CARGO_TARGET_TMPDIR") {
            if !cargo_tmp.is_empty() {
                roots.push(PathBuf::from(cargo_tmp));
            }
        }
        roots.push(std::env::temp_dir());

        let mut last_err = None;
        for root in roots {
            let candidate = root.join(&leaf);
            match std::fs::create_dir_all(&candidate) {
                Ok(()) => return Ok(Self { path: candidate }),
                Err(e) => last_err = Some(e),
            }
        }
        Err(ToolError::Io(last_err.unwrap_or_else(|| {
            std::io::Error::other("unable to create staging directory")
        })))
    }
}

impl Drop for BaseStagingDir {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.path);
    }
}

fn handle_diff_diagnostics(
    scope: &WorktreeScope,
    params: &ImpactParams,
    intel_cfg: &IntelConfig,
    checker_cache: &CheckerBlobCache,
    budget: &mut TokenBudget,
    index_state: IndexState,
) -> Result<ToolOutcome<ImpactResult>, ToolError> {
    let worktree_dir = Path::new(&scope.worktree_dir);
    let Some(base) = git_resolve_base(scope, params.base.as_deref())? else {
        return Err(unevaluated(NO_BASE, index_state));
    };
    let target_files: Vec<String> = match params.targets {
        Some(ref t) if !t.is_empty() => {
            let mut validated = Vec::with_capacity(t.len());
            for raw_p in t {
                let trimmed = raw_p.trim();
                if trimmed.is_empty() {
                    continue;
                }
                let _ = resolve_worktree_path(worktree_dir, trimmed)?;
                let norm = normalize_rel_path(worktree_dir, trimmed);
                if !norm.is_empty() {
                    validated.push(norm);
                }
            }
            validated
        }
        _ => changed_files_since(worktree_dir, Some(&base), &index_state)?,
    };

    // Only keep safe files inside the current worktree for head checking.
    let mut existing_targets: Vec<String> = Vec::new();
    for rel in &target_files {
        if is_denied_secret_path(Path::new(rel)) {
            continue;
        }
        if let Ok(full) = resolve_worktree_path(worktree_dir, rel) {
            if full.is_file() {
                existing_targets.push(rel.clone());
            }
        }
    }

    let mut report = DiffDiagnosticsReport {
        base_ref: Some(base.ref_name),
        base_sha: Some(base.merge_base_sha.clone()),
        ..DiffDiagnosticsReport::default()
    };

    // Determine which checkers to run.
    let selected_checkers: Vec<(String, Vec<String>)> = match params.checkers {
        Some(ref requested) if !requested.is_empty() => {
            let mut out = Vec::new();
            for name in requested {
                if let Some(argv) = intel_cfg.checkers.get(name) {
                    out.push((name.clone(), argv.clone()));
                } else {
                    return Err(ToolError::InvalidArgument(format!(
                        "checker `{name}` is not configured in `.aira/config` `intel.checkers`"
                    )));
                }
            }
            out
        }
        _ => {
            let mut pairs: Vec<_> = intel_cfg
                .checkers
                .iter()
                .map(|(k, v)| (k.clone(), v.clone()))
                .collect();
            pairs.sort_by(|a, b| a.0.cmp(&b.0));
            pairs
        }
    };

    // Honest unevaluated when 0 checkers are configured in `.aira/config`.
    if selected_checkers.is_empty() {
        return Err(unevaluated(
            "no checkers configured in `.aira/config` `intel.checkers`",
            index_state,
        ));
    }

    if existing_targets.is_empty() {
        for (checker_name, _) in selected_checkers {
            report.checkers.push(CheckerOutcome {
                name: checker_name,
                outcome: CheckerStatus::Skipped,
                detail: Some("no changed target files present in worktree".to_string()),
            });
        }
        return Ok(ToolOutcome::ok(
            ImpactResult {
                operation: ImpactOperation::DiffDiagnostics,
                preflight: None,
                diagnostics: Some(report),
                pr_snapshot: None,
                structured: None,
            },
            false,
            index_state,
        ));
    }

    let mut all_new_findings: Vec<DiagnosticFinding> = Vec::new();
    let mut failure_details: Vec<String> = Vec::new();
    let mut any_timed_out = false;
    let mut any_base_degraded = false;
    let deadline = Instant::now() + CHECKER_REQUEST_BOUND;

    for (checker_name, checker_argv) in selected_checkers {
        let checker_targets =
            filter_targets_for_checker(&checker_name, &checker_argv, &existing_targets);
        if checker_targets.is_empty() {
            report.checkers.push(CheckerOutcome {
                name: checker_name,
                outcome: CheckerStatus::Skipped,
                detail: Some("no matching language target files changed".to_string()),
            });
            continue;
        }

        let argv_refs: Vec<&str> = checker_argv.iter().map(String::as_str).collect();
        let argv_hash = fnv1a_hash_hex(&argv_refs);

        // 1. Run checker on live worktree files (confined via `aira confine` when available).
        let head_findings = match run_checker(
            &checker_name,
            &checker_argv,
            worktree_dir,
            worktree_dir,
            &checker_targets,
            deadline,
        ) {
            Ok(f) => f,
            Err(CheckerRunError::TimedOut(detail)) => {
                any_timed_out = true;
                failure_details.push(detail.clone());
                report.warnings.push(detail.clone());
                report.checkers.push(CheckerOutcome {
                    name: checker_name,
                    outcome: CheckerStatus::TimedOut,
                    detail: Some(detail),
                });
                continue;
            }
            Err(CheckerRunError::NeverRan(detail)) => {
                failure_details.push(detail.clone());
                report.warnings.push(detail.clone());
                report.checkers.push(CheckerOutcome {
                    name: checker_name,
                    outcome: CheckerStatus::Unevaluated,
                    detail: Some(detail),
                });
                continue;
            }
            Err(CheckerRunError::Failed(detail)) => {
                failure_details.push(detail.clone());
                report.warnings.push(detail.clone());
                report.checkers.push(CheckerOutcome {
                    name: checker_name,
                    outcome: CheckerStatus::Failed,
                    detail: Some(detail),
                });
                continue;
            }
        };

        let mut checker_detail: Option<String> = None;

        // 2. Collect base findings (from merge-base blob cache, or by staging uncached base blobs).
        let mut base_findings_by_file: HashMap<String, Vec<DiagnosticFinding>> = HashMap::new();
        let mut uncached_base_files: Vec<(String, String, String)> = Vec::new();

        let bsha = &base.merge_base_sha;
        for rel in &checker_targets {
            if let Some(blob_sha) = git_blob_sha(worktree_dir, bsha, rel) {
                if let Some(cached) = checker_cache.get(&checker_name, &argv_hash, &blob_sha) {
                    base_findings_by_file.insert(rel.clone(), cached);
                } else if let Some(content) = git_show_file(worktree_dir, bsha, rel) {
                    uncached_base_files.push((rel.clone(), blob_sha, content));
                }
            }
        }

        if !uncached_base_files.is_empty() {
            match BaseStagingDir::create() {
                Ok(staging) => {
                    let mut staged_rel_paths = Vec::new();
                    for (rel, _blob, content) in &uncached_base_files {
                        let dst = staging.path.join(rel);
                        if let Some(parent) = dst.parent() {
                            let _ = std::fs::create_dir_all(parent);
                        }
                        if std::fs::write(&dst, content).is_ok() {
                            staged_rel_paths.push(rel.clone());
                        }
                    }

                    let abs_argv = absolutize_checker_argv(&checker_argv, worktree_dir);
                    match run_checker(
                        &checker_name,
                        &abs_argv,
                        &staging.path,
                        &staging.path,
                        &staged_rel_paths,
                        deadline,
                    ) {
                        Ok(base_all) => {
                            let mut grouped: HashMap<String, Vec<DiagnosticFinding>> =
                                HashMap::new();
                            for f in base_all {
                                grouped.entry(f.file.clone()).or_default().push(f);
                            }
                            for (rel, blob_sha, _) in uncached_base_files {
                                let per_file = grouped.remove(&rel).unwrap_or_default();
                                checker_cache.insert(
                                    &checker_name,
                                    &argv_hash,
                                    &blob_sha,
                                    per_file.clone(),
                                );
                                base_findings_by_file.insert(rel, per_file);
                            }
                        }
                        Err(err) => {
                            let warn = format!(
                                "base comparison warning ({checker_name}): {}",
                                err.detail()
                            );
                            any_base_degraded = true;
                            checker_detail = Some(warn.clone());
                            report.warnings.push(warn);
                        }
                    }
                }
                Err(e) => {
                    let warn = format!("failed to stage merge-base files: {e}");
                    any_base_degraded = true;
                    checker_detail = Some(warn.clone());
                    report.warnings.push(warn);
                }
            }
        }

        // The rest compares the target files only. A build that broke elsewhere is not in it.
        let target_set: HashSet<&str> = checker_targets.iter().map(String::as_str).collect();
        let (head_findings, elsewhere): (Vec<_>, Vec<_>) = head_findings
            .into_iter()
            .partition(|f| target_set.contains(f.file.as_str()));
        // Go prints a compile error as text without a rule or a severity.
        let mut errors_elsewhere = elsewhere
            .iter()
            .filter(|f| f.severity == "error" || f.rule.is_none());
        if let Some(first) = errors_elsewhere.next() {
            report.warnings.push(format!(
                "checker `{checker_name}` also reported {} error(s) or finding(s) without a rule in files that are not targets, first {}:{}: {}",
                1 + errors_elsewhere.count(),
                first.file,
                first.line,
                first.message
            ));
        }

        // Only record in `checkers_run` after the checker actually ran cleanly on HEAD!
        report.checkers_run.push(checker_name.clone());
        report.checkers.push(CheckerOutcome {
            name: checker_name,
            outcome: CheckerStatus::Ran,
            detail: checker_detail,
        });

        // 3. Diff head findings against base findings per file (multiset comparison by (rule, message)).
        let mut head_by_file: HashMap<String, Vec<DiagnosticFinding>> = HashMap::new();
        for f in head_findings {
            head_by_file.entry(f.file.clone()).or_default().push(f);
        }

        let mut all_files: BTreeSet<String> = BTreeSet::new();
        all_files.extend(head_by_file.keys().cloned());
        all_files.extend(base_findings_by_file.keys().cloned());

        for file in all_files {
            let h_list = head_by_file.remove(&file).unwrap_or_default();
            let b_list = base_findings_by_file.remove(&file).unwrap_or_default();
            let (new_f, unchanged, fixed) = diff_file_findings(h_list, b_list);
            all_new_findings.extend(new_f);
            report.unchanged_count += unchanged;
            report.fixed_count += fixed;
        }
    }

    // If any checker failed or timed out and 0 checkers ran cleanly, return honest `Unevaluated`!
    if !failure_details.is_empty() && report.checkers_run.is_empty() {
        let code = if any_timed_out {
            codes::U_INTEL_TIMEOUT
        } else {
            codes::U_INTEL_UNEVALUATED
        };
        return Err(ToolError::Unevaluated {
            code,
            message: failure_details.join("; "),
            index_state,
        });
    }

    all_new_findings.sort_by(|a, b| {
        a.file
            .cmp(&b.file)
            .then_with(|| a.line.cmp(&b.line))
            .then_with(|| a.checker.cmp(&b.checker))
            .then_with(|| a.rule.cmp(&b.rule))
    });

    // Enforce token budget.
    let mut truncated = false;
    let _ = budget.try_consume(24);
    for finding in all_new_findings {
        let cost = estimate_tokens(&finding.file)
            + estimate_tokens(&finding.message)
            + finding.rule.as_deref().map(estimate_tokens).unwrap_or(0)
            + 6;
        if budget.try_consume(cost) {
            report.new_findings.push(finding);
        } else {
            truncated = true;
            break;
        }
    }
    if truncated {
        report.warnings.push(format!(
            "new_findings truncated to fit budget_tokens={}",
            budget.limit()
        ));
    }

    let impact_res = ImpactResult {
        operation: ImpactOperation::DiffDiagnostics,
        preflight: None,
        diagnostics: Some(report),
        pr_snapshot: None,
        structured: None,
    };

    if !failure_details.is_empty() {
        Ok(ToolOutcome::partial_facts(
            impact_res,
            truncated,
            index_state,
            failure_details.join("; "),
        ))
    } else if any_base_degraded {
        Ok(ToolOutcome::partial_facts(
            impact_res,
            truncated,
            index_state,
            "merge-base comparison degraded for one or more checkers",
        ))
    } else {
        Ok(ToolOutcome::ok(impact_res, truncated, index_state))
    }
}

/// Filters target file paths by checker language when `checker_name` or
/// `checker_argv` identifies a known single-language tool so polyglot repos
/// never get false syntax errors when unrelated files (e.g. `.rs`, `.go`, `.md`) change.
pub fn filter_targets_for_checker(
    checker_name: &str,
    checker_argv: &[String],
    targets: &[String],
) -> Vec<String> {
    let Some(allowed_exts) = known_checker_extensions(checker_name, checker_argv) else {
        return targets.to_vec();
    };
    targets
        .iter()
        .filter(|path| {
            Path::new(path.as_str())
                .extension()
                .and_then(|e| e.to_str())
                .map(|ext| {
                    let lower = ext.to_ascii_lowercase();
                    allowed_exts.contains(&lower.as_str())
                })
                .unwrap_or(false)
        })
        .cloned()
        .collect()
}

fn known_checker_extensions(
    checker_name: &str,
    checker_argv: &[String],
) -> Option<&'static [&'static str]> {
    const PYTHON_EXTS: &[&str] = &["py", "pyi"];
    const JS_TS_EXTS: &[&str] = &["js", "jsx", "ts", "tsx", "mjs", "cjs"];
    const RUST_EXTS: &[&str] = &["rs"];
    const GO_EXTS: &[&str] = &["go"];

    let mut candidates: Vec<String> = Vec::with_capacity(4);
    candidates.push(checker_name.trim().to_ascii_lowercase());
    if let Some(bin) = checker_argv.first() {
        let stem = binary_stem(bin);
        candidates.push(stem);
    }
    // Also inspect `python -m <tool>` / `cargo clippy` / `go vet` invocation shapes.
    for win in checker_argv.windows(2) {
        if win[0] == "-m" {
            candidates.push(win[1].trim().to_ascii_lowercase());
        } else if binary_stem(&win[0]) == "cargo" && win[1] == "clippy" {
            candidates.push("clippy".to_string());
        } else if binary_stem(&win[0]) == "go" && win[1] == "vet" {
            candidates.push("govet".to_string());
        }
    }

    for cand in &candidates {
        match cand.as_str() {
            "ruff" | "pyright" | "mypy" | "flake8" => return Some(PYTHON_EXTS),
            "eslint" | "tsc" => return Some(JS_TS_EXTS),
            "cargo" | "clippy" | "cargo-clippy" | "cargo_clippy" | "rustc" => {
                return Some(RUST_EXTS)
            }
            "go" | "govet" | "go-vet" | "go_vet" | "staticcheck" | "golangci-lint" => {
                return Some(GO_EXTS)
            }
            _ => {}
        }
    }
    None
}

fn binary_stem(bin: &str) -> String {
    let stem = Path::new(bin)
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or(bin)
        .trim()
        .to_ascii_lowercase();
    stem.strip_suffix(".exe").unwrap_or(&stem).to_string()
}

fn is_go_checker_name(checker_name: &str) -> bool {
    let lower = checker_name.trim().to_ascii_lowercase();
    matches!(
        lower.as_str(),
        "go" | "govet" | "go-vet" | "go_vet" | "go vet" | "vet"
    )
}

fn absolutize_checker_argv(argv: &[String], worktree_dir: &Path) -> Vec<String> {
    argv.iter()
        .map(|arg| {
            if arg.starts_with('-') {
                return arg.clone();
            }
            let p = Path::new(arg);
            if !p.is_absolute() && worktree_dir.join(p).is_file() {
                worktree_dir.join(p).to_string_lossy().into_owned()
            } else {
                arg.clone()
            }
        })
        .collect()
}

fn build_checker_argv(base_argv: &[String], target_files: &[String]) -> Vec<String> {
    let mut full_argv = base_argv.to_vec();
    let bin = base_argv
        .first()
        .map(|b| binary_stem(b))
        .unwrap_or_default();
    if bin == "cargo" {
        // `cargo clippy` / `cargo check` operate on crates/workspaces and do not accept file paths.
        return full_argv;
    }
    if bin == "go" {
        // `go vet` accepts package specs (e.g. `./...` or `./pkg`), not arbitrary mixed file paths.
        let has_pkg_spec = base_argv
            .iter()
            .skip(2)
            .any(|a| !a.starts_with('-') && (a == "." || a.starts_with("./") || a.contains("...")));
        if !has_pkg_spec {
            let mut pkg_dirs = BTreeSet::new();
            for rel in target_files {
                let dir = Path::new(rel)
                    .parent()
                    .map(|p| p.to_string_lossy().replace('\\', "/"))
                    .unwrap_or_default();
                if dir.is_empty() || dir == "." {
                    pkg_dirs.insert(".".to_string());
                } else {
                    pkg_dirs.insert(format!("./{dir}"));
                }
            }
            full_argv.extend(pkg_dirs);
        }
        return full_argv;
    }
    full_argv.extend(target_files.iter().cloned());
    full_argv
}

#[derive(Debug, Clone)]
enum CheckerRunError {
    TimedOut(String),
    /// The checker's command was never executed, so there is no result to judge.
    NeverRan(String),
    Failed(String),
}

impl CheckerRunError {
    fn detail(&self) -> &str {
        match self {
            Self::TimedOut(msg) | Self::NeverRan(msg) | Self::Failed(msg) => msg,
        }
    }
}

fn run_checker(
    checker_name: &str,
    base_argv: &[String],
    cwd: &Path,
    rel_root: &Path,
    target_files: &[String],
    deadline: Instant,
) -> Result<Vec<DiagnosticFinding>, CheckerRunError> {
    let no_confine = std::env::var("AIRA_INTEL_NO_CONFINE").ok();
    let parent_scope = std::env::var("AIRA_CONFINE_SCOPE_ID").ok();
    let aira_bin = if CONFINE_RUNTIME_UNAVAILABLE.load(Ordering::Relaxed)
        || !should_confine_checker(no_confine.as_deref(), parent_scope.as_deref())
    {
        None
    } else {
        find_aira_on_path()
    };
    run_checker_with(
        aira_bin.as_deref(),
        checker_name,
        base_argv,
        cwd,
        rel_root,
        target_files,
        DEFAULT_CHECKER_TIMEOUT_MS,
        deadline,
    )
}

#[allow(clippy::too_many_arguments)]
fn run_checker_with(
    aira_bin: Option<&Path>,
    checker_name: &str,
    base_argv: &[String],
    cwd: &Path,
    rel_root: &Path,
    target_files: &[String],
    run_timeout_ms: u64,
    deadline: Instant,
) -> Result<Vec<DiagnosticFinding>, CheckerRunError> {
    let full_argv = build_checker_argv(base_argv, target_files);
    let effective_argv =
        wrap_checker_argv_with_confine(checker_name, &full_argv, aira_bin, run_timeout_ms);
    let mut confined = aira_bin.is_some();

    // A confined checker's run time is bounded by confine's own `--timeout`; here only the
    // request bound applies, which includes the wait for admission.
    let (bound_ms, term_grace) = if confined {
        let left = deadline.saturating_duration_since(Instant::now());
        if left.is_zero() {
            return Err(CheckerRunError::NeverRan(format!(
                "checker `{checker_name}` unevaluated: not started, the request's {} s bound was already used up",
                CHECKER_REQUEST_BOUND.as_secs()
            )));
        }
        (left.as_millis() as u64, CONFINE_TERM_GRACE)
    } else {
        (run_timeout_ms, Duration::ZERO)
    };

    let mut out =
        run_command_with_timeout_and_term_grace(&effective_argv, cwd, None, bound_ms, term_grace)
            .map_err(|e| {
            CheckerRunError::Failed(format!("checker `{checker_name}` spawn failed: {e}"))
        })?;

    // If `aira` is on PATH in CI/container/sandbox where `aira.slice` is unavailable
    // (`confine: ran=no code=E_CONFINE_UNAVAILABLE`), remember that confinement is
    // unavailable in this runtime and fall back cleanly to direct execution.
    if confined && !out.timed_out {
        let probe_err = String::from_utf8_lossy(&out.stderr);
        if probe_err.contains("ran=no") && probe_err.contains("E_CONFINE_UNAVAILABLE") {
            CONFINE_RUNTIME_UNAVAILABLE.store(true, Ordering::Relaxed);
            confined = false;
            out = run_command_with_timeout(&full_argv, cwd, None, run_timeout_ms).map_err(|e| {
                CheckerRunError::Failed(format!("checker `{checker_name}` spawn failed: {e}"))
            })?;
        }
    }

    let raw_stderr = String::from_utf8_lossy(&out.stderr);
    let confine_lines = raw_stderr.lines().filter(|l| l.starts_with("confine: "));
    if confined {
        // `ran=no` opens the trailer of a job whose command was never executed.
        if let Some(line) = confine_lines.clone().find(|l| l.contains(": ran=no ")) {
            return Err(CheckerRunError::NeverRan(if out.timed_out {
                format!(
                    "checker `{checker_name}` unevaluated: queued, not admitted by `aira confine` within {} ms",
                    out.elapsed_ms
                )
            } else {
                format!("checker `{checker_name}` unevaluated: never ran ({line})")
            }));
        }
        // The bound's own state: `terminated-by=` can name another cause for the same run.
        if confine_lines
            .clone()
            .any(|l| l.contains(" timeout=") && l.contains(":fired-"))
        {
            return Err(CheckerRunError::TimedOut(format!(
                "checker `{checker_name}` timed out after {run_timeout_ms} ms of run time"
            )));
        }
    }
    if out.timed_out {
        return Err(CheckerRunError::TimedOut(if confined {
            format!(
                "checker `{checker_name}` stopped before it finished: the request's bound of {} s on all its checkers was reached",
                CHECKER_REQUEST_BOUND.as_secs()
            )
        } else {
            format!("checker `{checker_name}` timed out after {run_timeout_ms} ms of run time")
        }));
    }
    // Killed some other way (`terminated-by=oom`): its output can be partial and still parse.
    if let Some(line) = confine_lines
        .filter(|_| confined)
        .find(|l| l.contains(" terminated-by=") && !l.contains(" terminated-by=normal"))
    {
        return Err(CheckerRunError::Failed(format!(
            "checker `{checker_name}` was killed before it finished ({line})"
        )));
    }
    let stderr = if confined {
        strip_confine_stderr_lines(&raw_stderr)
    } else {
        raw_stderr.to_string()
    };
    judge_checker_exit(checker_name, &out, stderr.trim(), rel_root)
}

/// The one place that decides whether a checker process that ended has a result. It has one if
/// it exited 0, or if it reported at least one finding: linters exit non-zero because they
/// found something. A crash after the first finding is not told apart from that. Everything
/// else is a failure, never "no findings".
/// covers: AIRA-426
fn judge_checker_exit(
    checker_name: &str,
    out: &CommandOutput,
    stderr: &str,
    rel_root: &Path,
) -> Result<Vec<DiagnosticFinding>, CheckerRunError> {
    let stdout = String::from_utf8_lossy(&out.stdout);
    // `go vet` reports on stderr.
    let on_stderr = stdout.trim().is_empty();
    let report = if on_stderr { stderr } else { stdout.trim() };
    let parsed = parse_checker_json(checker_name, report, rel_root);

    let why = match (out.status_code, parsed) {
        (Some(0), Ok(findings)) => return Ok(findings),
        // Remarks on stderr are no report, unless they look like one that was not understood.
        (Some(0), Err(_)) if on_stderr && !stderr.lines().any(|l| l.starts_with('{')) => {
            return Ok(Vec::new())
        }
        (Some(_), Ok(findings)) if !findings.is_empty() => return Ok(findings),
        (Some(code), Ok(_)) => format!("exited with {code} but reported no finding"),
        (Some(code), Err(why)) => format!("exited with {code}: {why}"),
        (None, _) => "was ended by a signal".to_string(),
    };
    // The end of stderr names the cause; a build prints its progress before it.
    let stderr = redact_secrets_str(stderr);
    let skip = stderr
        .chars()
        .count()
        .saturating_sub(MAX_CHECKER_STDERR_CHARS);
    let tail: String = stderr.chars().skip(skip).collect();
    Err(CheckerRunError::Failed(format!(
        "checker `{checker_name}` {why}; stderr: {tail}"
    )))
}

/// Parse diagnostic output from:
/// - `cargo clippy --message-format=json` (NDJSON lines with `"reason": "compiler-message"`)
/// - `go vet -json` (JSON object(s) mapping `pkg -> analyzer -> [{posn, message}]`) + plain text fallback
/// - `ruff --output-format=json`
/// - `pyright --outputjson`
/// - generic JSON checker arrays / `{"findings": [...]}` / `{"diagnostics": [...]}`
pub fn parse_checker_json(
    checker_name: &str,
    raw_json: &str,
    rel_root: &Path,
) -> Result<Vec<DiagnosticFinding>, String> {
    let trimmed = raw_json.trim();
    if trimmed.is_empty() {
        return Ok(Vec::new());
    }

    // Case 0: `cargo clippy --message-format=json` NDJSON stream.
    if let Some(result) = try_parse_cargo_clippy_ndjson(checker_name, trimmed, rel_root) {
        return result;
    }

    // Try single JSON document first (Pyright, Ruff, generic arrays, single-package `go vet -json`).
    let single_err = match serde_json::from_str::<Value>(trimmed) {
        Ok(val) => {
            // Case 1: Pyright format `{"generalDiagnostics": [...]}`
            if let Some(arr) = val.get("generalDiagnostics").and_then(Value::as_array) {
                return Ok(parse_pyright_diagnostics(checker_name, arr, rel_root));
            }

            // Case 2: Ruff array OR generic array OR `{"findings": [...]}` / `{"diagnostics": [...]}`
            let list_opt = val
                .as_array()
                .or_else(|| val.get("findings").and_then(Value::as_array))
                .or_else(|| val.get("diagnostics").and_then(Value::as_array));
            if let Some(arr) = list_opt {
                return Ok(parse_generic_diagnostics(checker_name, arr, rel_root));
            }

            // Case 3: Single-package `go vet -json` object `{"pkg": {"analyzer": [{"posn": ..., "message": ...}]}}`
            if let Some(findings) = try_parse_go_vet_object(
                checker_name,
                &val,
                rel_root,
                is_go_checker_name(checker_name),
            ) {
                return Ok(findings);
            }

            return Err("JSON format unrecognized (expected array, generalDiagnostics, findings, cargo clippy NDJSON, or go vet JSON)".to_string());
        }
        Err(e) => e,
    };

    // Case 4: `go vet`, with `-json` or as text.
    if let Some(findings) = try_parse_go_vet_output(checker_name, trimmed, rel_root) {
        return Ok(findings);
    }

    Err(format!("output is not valid JSON: {single_err}"))
}

fn parse_pyright_diagnostics(
    checker_name: &str,
    arr: &[Value],
    rel_root: &Path,
) -> Vec<DiagnosticFinding> {
    let mut findings = Vec::new();
    for item in arr {
        let file_raw = item.get("file").and_then(Value::as_str).unwrap_or("");
        let file = normalize_rel_path(rel_root, file_raw);
        let range_start = item.get("range").and_then(|r| r.get("start"));
        // Pyright uses 0-indexed lines and columns.
        let line = range_start
            .and_then(|s| s.get("line"))
            .and_then(Value::as_u64)
            .map(|n| n as u32 + 1)
            .unwrap_or(1);
        let column = range_start
            .and_then(|s| s.get("character"))
            .and_then(Value::as_u64)
            .map(|n| n as u32 + 1);
        let severity = item
            .get("severity")
            .and_then(Value::as_str)
            .unwrap_or("error")
            .to_string();
        let rule = item.get("rule").and_then(Value::as_str).map(str::to_string);
        let message = item
            .get("message")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        findings.push(DiagnosticFinding {
            checker: checker_name.to_string(),
            file,
            line,
            column,
            severity,
            rule,
            message: redact_secrets_str(&message),
        });
    }
    findings
}

fn parse_generic_diagnostics(
    checker_name: &str,
    arr: &[Value],
    rel_root: &Path,
) -> Vec<DiagnosticFinding> {
    let mut findings = Vec::new();
    for item in arr {
        let file_raw = item
            .get("filename")
            .or_else(|| item.get("file"))
            .or_else(|| item.get("path"))
            .and_then(Value::as_str)
            .unwrap_or("");
        let file = normalize_rel_path(rel_root, file_raw);

        let (line, column) = if let Some(loc) = item.get("location") {
            let row = loc.get("row").and_then(Value::as_u64).unwrap_or(1) as u32;
            let col = loc.get("column").and_then(Value::as_u64).map(|c| c as u32);
            (row, col)
        } else {
            let l = item.get("line").and_then(Value::as_u64).unwrap_or(1) as u32;
            let c = item.get("column").and_then(Value::as_u64).map(|v| v as u32);
            (l, c)
        };

        let rule = item
            .get("code")
            .or_else(|| item.get("rule"))
            .and_then(Value::as_str)
            .map(str::to_string);
        let severity = item
            .get("severity")
            .and_then(Value::as_str)
            .unwrap_or("error")
            .to_string();
        let message = item
            .get("message")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();

        findings.push(DiagnosticFinding {
            checker: checker_name.to_string(),
            file,
            line,
            column,
            severity,
            rule,
            message: redact_secrets_str(&message),
        });
    }
    findings
}

/// Parses `cargo clippy --message-format=json` NDJSON output.
/// Returns `Some` when every non-empty line is a JSON object and at least one object carries
/// Cargo's `"reason"` discriminator. A build that did not succeed is an error unless a finding
/// says why: a failed build script or linker has no source position to report.
fn try_parse_cargo_clippy_ndjson(
    checker_name: &str,
    raw: &str,
    rel_root: &Path,
) -> Option<Result<Vec<DiagnosticFinding>, String>> {
    let mut objects = Vec::new();
    let mut saw_reason = false;
    let mut build_succeeded = None;

    for line in raw.lines() {
        let l = line.trim();
        if l.is_empty() {
            continue;
        }
        let val: Value = serde_json::from_str(l).ok()?;
        let obj = val.as_object()?;
        if let Some(reason) = obj.get("reason").and_then(Value::as_str) {
            saw_reason = true;
            if reason == "build-finished" {
                build_succeeded = obj.get("success").and_then(Value::as_bool);
            }
        }
        objects.push(val);
    }

    if !saw_reason {
        return None;
    }

    let mut findings = Vec::new();
    for val in objects {
        if val.get("reason").and_then(Value::as_str) != Some("compiler-message") {
            continue;
        }
        let Some(msg) = val.get("message").and_then(Value::as_object) else {
            continue;
        };
        let Some(spans) = msg.get("spans").and_then(Value::as_array) else {
            continue;
        };
        let primary = spans
            .iter()
            .find(|s| s.get("is_primary").and_then(Value::as_bool) == Some(true))
            .or_else(|| spans.first());
        let Some(span) = primary else {
            // Skip summary/aborting messages without source spans.
            continue;
        };

        let file_raw = span.get("file_name").and_then(Value::as_str).unwrap_or("");
        if file_raw.is_empty() {
            continue;
        }
        let manifest_path = val.get("manifest_path").and_then(Value::as_str);
        let file = resolve_cargo_span_file(rel_root, file_raw, manifest_path);

        let line = span
            .get("line_start")
            .and_then(Value::as_u64)
            .map(|n| n as u32)
            .unwrap_or(1);
        let column = span
            .get("column_start")
            .and_then(Value::as_u64)
            .map(|n| n as u32);
        let severity = msg
            .get("level")
            .and_then(Value::as_str)
            .unwrap_or("warning")
            .to_string();
        let rule = msg
            .get("code")
            .and_then(Value::as_object)
            .and_then(|c| c.get("code"))
            .and_then(Value::as_str)
            .map(str::to_string);
        let message = msg
            .get("message")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();

        findings.push(DiagnosticFinding {
            checker: checker_name.to_string(),
            file,
            line,
            column,
            severity,
            rule,
            message: redact_secrets_str(&message),
        });
    }

    if build_succeeded != Some(true) && !findings.iter().any(|f| f.severity == "error") {
        let what = match build_succeeded {
            Some(_) => "the build did not succeed",
            None => "the output does not say if the build succeeded",
        };
        return Some(Err(format!(
            "{what}, and it has no error with a source position"
        )));
    }
    Some(Ok(findings))
}

fn resolve_cargo_span_file(rel_root: &Path, file_raw: &str, manifest_path: Option<&str>) -> String {
    let direct = normalize_rel_path(rel_root, file_raw);
    if Path::new(file_raw).is_absolute() || rel_root.join(&direct).is_file() {
        return direct;
    }
    if let Some(mp) = manifest_path {
        let mut dir = Path::new(mp).parent();
        for _ in 0..4 {
            let Some(anc) = dir else {
                break;
            };
            let candidate = anc.join(file_raw);
            if candidate.is_file() {
                if let Ok(stripped) = candidate.strip_prefix(rel_root) {
                    return normalize_rel_path(rel_root, &stripped.to_string_lossy());
                }
            }
            dir = anc.parent();
        }
    }
    direct
}

/// Parses a single `go vet -json` JSON object:
/// `{ "pkg/path": { "analyzer": [ { "posn": "file.go:12:4", "message": "..." } ] } }`.
fn try_parse_go_vet_object(
    checker_name: &str,
    val: &Value,
    rel_root: &Path,
    allow_empty: bool,
) -> Option<Vec<DiagnosticFinding>> {
    let top = val.as_object()?;
    if top.is_empty() {
        return allow_empty.then(Vec::new);
    }

    let mut findings = Vec::new();
    for (_pkg, analyzers_val) in top {
        let analyzers = analyzers_val.as_object()?;
        for (analyzer_name, items_val) in analyzers {
            let items = items_val.as_array()?;
            for item in items {
                let obj = item.as_object()?;
                let posn = obj.get("posn").and_then(Value::as_str)?;
                let message = obj.get("message").and_then(Value::as_str)?;
                let (file, line, column) = parse_go_posn(posn, rel_root)?;
                findings.push(DiagnosticFinding {
                    checker: checker_name.to_string(),
                    file,
                    line,
                    column,
                    severity: "warning".to_string(),
                    rule: Some(analyzer_name.clone()),
                    message: redact_secrets_str(message),
                });
            }
        }
    }
    Some(findings)
}

/// Parses what `go vet` prints for several packages: `# <pkg>` headers, then for each package
/// JSON objects (`-json`) or `file.go:line:col: message` lines. Either form can also hold a
/// `vet: file.go:line:col: message` line for a package that did not type-check, which was
/// therefore not analysed, and `warning: ` and `go: downloading ` lines of the go command.
fn try_parse_go_vet_output(
    checker_name: &str,
    raw: &str,
    rel_root: &Path,
) -> Option<Vec<DiagnosticFinding>> {
    let mut findings = Vec::new();
    let mut saw_hash_header = false;
    let mut rest = String::with_capacity(raw.len());
    for line in raw.lines() {
        let trimmed = line.trim();
        if line.starts_with('#') {
            saw_hash_header = true;
        } else if let Some(type_error) = line.strip_prefix("vet: ") {
            let mut finding = parse_go_vet_text_line(checker_name, type_error, rel_root)?;
            finding.severity = "error".to_string();
            findings.push(finding);
        } else if !trimmed.is_empty()
            && !line.starts_with("warning: ")
            && !line.starts_with("go: downloading ")
        {
            rest.push_str(line);
            rest.push('\n');
        }
    }

    if rest.is_empty() {
        return (saw_hash_header || !findings.is_empty()).then_some(findings);
    }
    if rest.starts_with('{') {
        let allow_empty = saw_hash_header || is_go_checker_name(checker_name);
        for object in serde_json::Deserializer::from_str(&rest).into_iter::<Value>() {
            findings.extend(try_parse_go_vet_object(
                checker_name,
                &object.ok()?,
                rel_root,
                allow_empty,
            )?);
        }
    } else {
        for line in rest.lines() {
            findings.push(parse_go_vet_text_line(checker_name, line.trim(), rel_root)?);
        }
    }
    Some(findings)
}

fn parse_go_vet_text_line(
    checker_name: &str,
    line: &str,
    rel_root: &Path,
) -> Option<DiagnosticFinding> {
    let (posn, msg) = line.split_once(": ")?;
    let (file, line_no, col_no) = parse_go_posn(posn, rel_root)?;
    if !file.to_ascii_lowercase().ends_with(".go") {
        return None;
    }
    Some(DiagnosticFinding {
        checker: checker_name.to_string(),
        file,
        line: line_no,
        column: col_no,
        severity: "warning".to_string(),
        rule: None,
        message: redact_secrets_str(msg.trim()),
    })
}

/// Parse `file.go:line:col` or `file.go:line` from right to left (safe with Windows drive letters).
fn parse_go_posn(posn: &str, rel_root: &Path) -> Option<(String, u32, Option<u32>)> {
    let (prefix, last) = posn.trim().rsplit_once(':')?;
    let last_num = last.parse::<u32>().ok()?;
    if let Some((file_part, mid)) = prefix.rsplit_once(':') {
        if let Ok(line_num) = mid.parse::<u32>() {
            let file = normalize_rel_path(rel_root, file_part);
            if !file.is_empty() {
                return Some((file, line_num.max(1), Some(last_num)));
            }
        }
    }
    let file = normalize_rel_path(rel_root, prefix);
    if file.is_empty() {
        return None;
    }
    Some((file, last_num.max(1), None))
}

/// Compare head findings against base findings for one file.
/// Matches first by exact `(rule, message, line)`, then by `(rule, message)` multiset so
/// harmless line-number shifts from edits above don't create false-positive "new" findings.
fn diff_file_findings(
    head: Vec<DiagnosticFinding>,
    base: Vec<DiagnosticFinding>,
) -> (Vec<DiagnosticFinding>, usize, usize) {
    let mut base_used = vec![false; base.len()];
    let mut head_matched = vec![false; head.len()];
    let mut unchanged = 0usize;

    // Pass 1: exact (rule, message, line) match.
    for (hi, h) in head.iter().enumerate() {
        if let Some((bi, _)) = base.iter().enumerate().find(|(bi, b)| {
            !base_used[*bi] && b.rule == h.rule && b.message == h.message && b.line == h.line
        }) {
            base_used[bi] = true;
            head_matched[hi] = true;
            unchanged += 1;
        }
    }

    // Pass 2: line-shifted (rule, message) match.
    for (hi, h) in head.iter().enumerate() {
        if head_matched[hi] {
            continue;
        }
        if let Some((bi, _)) = base
            .iter()
            .enumerate()
            .find(|(bi, b)| !base_used[*bi] && b.rule == h.rule && b.message == h.message)
        {
            base_used[bi] = true;
            head_matched[hi] = true;
            unchanged += 1;
        }
    }

    let new_findings: Vec<DiagnosticFinding> = head
        .into_iter()
        .enumerate()
        .filter_map(|(hi, h)| if head_matched[hi] { None } else { Some(h) })
        .collect();
    let fixed_count = base_used.iter().filter(|&&used| !used).count();
    (new_findings, unchanged, fixed_count)
}

// ---------------------------------------------------------------------------
// 3. pr_snapshot
// ---------------------------------------------------------------------------

fn handle_pr_snapshot(
    scope: &WorktreeScope,
    params: &ImpactParams,
    budget: &mut TokenBudget,
    index_state: IndexState,
) -> Result<ToolOutcome<ImpactResult>, ToolError> {
    let worktree_dir = Path::new(&scope.worktree_dir);
    if !is_git_worktree(worktree_dir) {
        return Err(ToolError::NotProject(format!(
            "{} is not a git worktree",
            worktree_dir.display()
        )));
    }

    let branch = git_current_branch(worktree_dir);
    let base = git_resolve_base(scope, params.base.as_deref())?;
    let counts = base
        .as_ref()
        .and_then(|b| git_ahead_behind(worktree_dir, &b.ref_name));
    let missing = match (&base, counts) {
        (None, _) => Some(format!("`ahead` and `behind` are not known: {NO_BASE}")),
        (Some(b), None) => Some(format!(
            "`ahead` and `behind` are not known: git could not count the commits against `{}`",
            b.ref_name
        )),
        (Some(_), Some(_)) => None,
    };
    let Some(dirty_files) = git_dirty_files(worktree_dir, &[]) else {
        return Err(unevaluated("`git status` failed", index_state));
    };

    // Scan unmerged files + dirty files for git conflict hunks with surrounding context.
    let mut conflict_candidates: BTreeSet<String> = BTreeSet::new();
    conflict_candidates.extend(git_unmerged_files(worktree_dir));
    conflict_candidates.extend(dirty_files.iter().cloned());

    let mut all_hunks = Vec::new();
    for rel in conflict_candidates {
        if is_denied_secret_path(Path::new(&rel)) {
            continue;
        }
        let Ok(full) = resolve_worktree_path(worktree_dir, &rel) else {
            continue;
        };
        if let Ok(content) = std::fs::read_to_string(&full) {
            if content.contains("<<<<<<<") {
                all_hunks.extend(extract_conflict_hunks(&rel, &content));
            }
        }
    }

    // Optional `gh pr view` pass-through is strictly opt-in (disabled by default to uphold
    // protocol v1 §1.6 local-only guarantee and keep `pr_snapshot` latency < 30 ms).
    let pr_meta = if std::env::var("AIRA_INTEL_ENABLE_GH_PR_META").as_deref() == Ok("1") {
        query_gh_pr_meta(worktree_dir)
    } else {
        None
    };

    let mut truncated = false;
    let _ = budget.try_consume(32);

    let mut kept_dirty = Vec::new();
    for f in dirty_files {
        if budget.try_consume(estimate_tokens(&f) + 2) {
            kept_dirty.push(f);
        } else {
            truncated = true;
            break;
        }
    }

    let mut kept_hunks = Vec::new();
    for mut h in all_hunks {
        let (cut, was_cut) = budget.truncate_text(&h.excerpt);
        if was_cut {
            truncated = true;
        }
        if !cut.is_empty() {
            h.excerpt = cut;
            kept_hunks.push(h);
        } else {
            truncated = true;
            break;
        }
    }

    let report = PrSnapshotReport {
        worktree: worktree_dir.to_string_lossy().into_owned(),
        branch,
        base_ref: base.as_ref().map(|b| b.ref_name.clone()),
        merge_base_sha: base.map(|b| b.merge_base_sha),
        ahead: counts.map(|(ahead, _)| ahead),
        behind: counts.map(|(_, behind)| behind),
        dirty_files: kept_dirty,
        conflict_hunks: kept_hunks,
        pr_meta,
    };

    let result = ImpactResult {
        operation: ImpactOperation::PrSnapshot,
        preflight: None,
        diagnostics: None,
        pr_snapshot: Some(report),
        structured: None,
    };
    Ok(match missing {
        None => ToolOutcome::ok(result, truncated, index_state),
        Some(why) => ToolOutcome::partial_facts(result, truncated, index_state, why),
    })
}

fn extract_conflict_hunks(rel_path: &str, content: &str) -> Vec<ConflictHunk> {
    let lines: Vec<&str> = content.lines().collect();
    let mut hunks = Vec::new();
    let mut i = 0usize;
    while i < lines.len() {
        if lines[i].starts_with("<<<<<<<") {
            let start_idx = i;
            let mut end_idx = i;
            let mut j = i + 1;
            while j < lines.len() {
                end_idx = j;
                if lines[j].starts_with(">>>>>>>") {
                    break;
                }
                j += 1;
            }
            let ctx_start = start_idx.saturating_sub(CONFLICT_CONTEXT_LINES);
            let ctx_end = (end_idx + CONFLICT_CONTEXT_LINES).min(lines.len().saturating_sub(1));
            let (start_line, end_line) = ((ctx_start + 1) as u32, (ctx_end + 1) as u32);
            let excerpt = redact_slice(rel_path, content, start_line, end_line)
                .map(|(masked, _)| masked.text)
                .unwrap_or_default();
            hunks.push(ConflictHunk {
                file: rel_path.to_string(),
                start_line,
                end_line,
                excerpt,
            });
            i = end_idx + 1;
        } else {
            i += 1;
        }
    }
    hunks
}

fn query_gh_pr_meta(worktree_dir: &Path) -> Option<Value> {
    let argv: Vec<String> = vec![
        "gh".to_string(),
        "pr".to_string(),
        "view".to_string(),
        "--json".to_string(),
        "number,title,state,url,headRefName,baseRefName,mergeable,isDraft,reviewDecision"
            .to_string(),
    ];
    let out = run_command_with_timeout(&argv, worktree_dir, None, GH_TIMEOUT_MS).ok()?;
    if out.timed_out || out.status_code != Some(0) {
        return None;
    }
    let text = String::from_utf8_lossy(&out.stdout);
    serde_json::from_str::<Value>(text.trim()).ok()
}

// ---------------------------------------------------------------------------
// 4. query_structured (TOML / JSON / JSONL deterministic selector)
// ---------------------------------------------------------------------------

fn handle_query_structured(
    worktree_dir: &Path,
    params: &ImpactParams,
    budget: &mut TokenBudget,
    index_state: IndexState,
) -> Result<ToolOutcome<ImpactResult>, ToolError> {
    let raw_path = params
        .path
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .ok_or_else(|| {
            ToolError::InvalidArgument(
                "impact `query_structured` requires non-empty `path`".to_string(),
            )
        })?;
    let selector = params.selector.as_deref().unwrap_or("").trim().to_string();

    let rel_path = normalize_rel_path(worktree_dir, raw_path);
    let full = resolve_worktree_path(worktree_dir, raw_path)?;
    let content = std::fs::read_to_string(&full).map_err(|e| {
        if e.kind() == std::io::ErrorKind::NotFound {
            ToolError::NotFound(format!("structured file not found: {rel_path}"))
        } else {
            ToolError::Io(e)
        }
    })?;

    let ext = full
        .extension()
        .and_then(|e| e.to_str())
        .unwrap_or("")
        .to_ascii_lowercase();

    let (format, root_val): (&str, Value) = match ext.as_str() {
        "toml" => {
            let tv: toml::Value = toml::from_str(&content).map_err(|e| {
                // The full error quotes the line of the file, which may hold a secret.
                let before = e.span().and_then(|s| content.get(..s.start)).unwrap_or("");
                ToolError::InvalidArgument(format!(
                    "TOML parse error in `{rel_path}` line {}: {}",
                    before.matches('\n').count() + 1,
                    e.message()
                ))
            })?;
            let jv = serde_json::to_value(tv).map_err(|e| {
                ToolError::InvalidArgument(format!("TOML conversion error in `{rel_path}`: {e}"))
            })?;
            ("toml", jv)
        }
        "jsonl" | "ndjson" => {
            let mut rows = Vec::new();
            for (idx, line) in content.lines().enumerate() {
                let l = line.trim();
                if l.is_empty() {
                    continue;
                }
                let row: Value = serde_json::from_str(l).map_err(|e| {
                    ToolError::InvalidArgument(format!(
                        "JSONL parse error in `{rel_path}` line {}: {e}",
                        idx + 1
                    ))
                })?;
                rows.push(row);
            }
            ("jsonl", Value::Array(rows))
        }
        "json" => {
            let jv: Value = serde_json::from_str(&content).map_err(|e| {
                ToolError::InvalidArgument(format!("JSON parse error in `{rel_path}`: {e}"))
            })?;
            ("json", jv)
        }
        _ => {
            // Content fallback: try JSON, then TOML, then JSONL.
            if let Ok(jv) = serde_json::from_str::<Value>(&content) {
                ("json", jv)
            } else if let Ok(tv) = toml::from_str::<toml::Value>(&content) {
                let jv = serde_json::to_value(tv).unwrap_or(Value::Null);
                ("toml", jv)
            } else {
                let mut rows = Vec::new();
                for line in content.lines() {
                    let l = line.trim();
                    if l.is_empty() {
                        continue;
                    }
                    let row: Value = serde_json::from_str(l).map_err(|e| {
                        ToolError::InvalidArgument(format!(
                            "unable to parse `{rel_path}` as JSON, TOML, or JSONL: {e}"
                        ))
                    })?;
                    rows.push(row);
                }
                ("jsonl", Value::Array(rows))
            }
        }
    };

    let steps = parse_selector(&selector)?;
    // Masked before the selector runs: a match has lost its key (`$.db.*`), and a filter must not
    // confirm a guess of a hidden value.
    let selected = eval_selector(&redact_json_value(None, root_val), &steps);

    let mut matches = Vec::new();
    let mut truncated = false;
    let _ = budget.try_consume(16);

    for value in selected {
        let serialized = serde_json::to_string(&value).unwrap_or_default();
        let cost = estimate_tokens(&serialized);
        if budget.try_consume(cost) {
            matches.push(value);
        } else {
            truncated = true;
            break;
        }
    }

    Ok(ToolOutcome::ok(
        ImpactResult {
            operation: ImpactOperation::QueryStructured,
            preflight: None,
            diagnostics: None,
            pr_snapshot: None,
            structured: Some(StructuredQueryResult {
                path: rel_path,
                format: format.to_string(),
                selector,
                matches,
            }),
        },
        truncated,
        index_state,
    ))
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum FilterOp {
    Eq,
    Ne,
    Contains,
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum SelectorStep {
    Key(String),
    Wildcard,
    Index(usize),
    Filter {
        field: String,
        op: FilterOp,
        value: String,
    },
}

fn parse_selector(raw: &str) -> Result<Vec<SelectorStep>, ToolError> {
    let s = raw.trim().trim_start_matches('$').trim_start_matches('.');
    if s.is_empty() {
        return Ok(Vec::new());
    }
    let chars: Vec<char> = s.chars().collect();
    let mut i = 0usize;
    let mut steps = Vec::new();

    while i < chars.len() {
        match chars[i] {
            '.' => {
                i += 1;
            }
            '*' => {
                steps.push(SelectorStep::Wildcard);
                i += 1;
            }
            '"' | '\'' => {
                let quote = chars[i];
                i += 1;
                let mut key = String::new();
                while i < chars.len() && chars[i] != quote {
                    if chars[i] == '\\' && i + 1 < chars.len() {
                        i += 1;
                    }
                    key.push(chars[i]);
                    i += 1;
                }
                if i >= chars.len() {
                    return Err(ToolError::InvalidArgument(format!(
                        "unterminated quote in selector `{raw}`"
                    )));
                }
                i += 1;
                steps.push(SelectorStep::Key(key));
            }
            '[' => {
                i += 1;
                let mut inner = String::new();
                let mut in_quote: Option<char> = None;
                while i < chars.len() {
                    let c = chars[i];
                    if let Some(q) = in_quote {
                        if c == q {
                            in_quote = None;
                        }
                        inner.push(c);
                        i += 1;
                    } else if c == '"' || c == '\'' {
                        in_quote = Some(c);
                        inner.push(c);
                        i += 1;
                    } else if c == ']' {
                        break;
                    } else {
                        inner.push(c);
                        i += 1;
                    }
                }
                if i >= chars.len() || chars[i] != ']' {
                    return Err(ToolError::InvalidArgument(format!(
                        "unclosed `[` in selector `{raw}`"
                    )));
                }
                i += 1;
                let trimmed = inner.trim();
                if trimmed.is_empty() || trimmed == "*" {
                    steps.push(SelectorStep::Wildcard);
                } else if (trimmed.starts_with('"') && trimmed.ends_with('"'))
                    || (trimmed.starts_with('\'') && trimmed.ends_with('\''))
                {
                    steps.push(SelectorStep::Key(trimmed[1..trimmed.len() - 1].to_string()));
                } else if let Ok(idx) = trimmed.parse::<usize>() {
                    steps.push(SelectorStep::Index(idx));
                } else if let Some(filter) = parse_filter_expr(trimmed) {
                    steps.push(filter);
                } else {
                    return Err(ToolError::InvalidArgument(format!(
                        "invalid bracket expression `[{trimmed}]` in selector `{raw}`"
                    )));
                }
            }
            _ => {
                let mut key = String::new();
                while i < chars.len() && chars[i] != '.' && chars[i] != '[' {
                    key.push(chars[i]);
                    i += 1;
                }
                let k = key.trim();
                if !k.is_empty() {
                    steps.push(SelectorStep::Key(k.to_string()));
                }
            }
        }
    }

    Ok(steps)
}

fn parse_filter_expr(expr: &str) -> Option<SelectorStep> {
    let (op, sep) = if expr.contains("==") {
        (FilterOp::Eq, "==")
    } else if expr.contains("!=") {
        (FilterOp::Ne, "!=")
    } else if expr.contains("~=") {
        (FilterOp::Contains, "~=")
    } else if expr.contains('=') {
        (FilterOp::Eq, "=")
    } else {
        return None;
    };
    let (lhs, rhs) = expr.split_once(sep)?;
    let field = lhs.trim().trim_start_matches('.').to_string();
    if field.is_empty() {
        return None;
    }
    let val_raw = rhs.trim();
    let value = if (val_raw.starts_with('"') && val_raw.ends_with('"') && val_raw.len() >= 2)
        || (val_raw.starts_with('\'') && val_raw.ends_with('\'') && val_raw.len() >= 2)
    {
        val_raw[1..val_raw.len() - 1].to_string()
    } else {
        val_raw.to_string()
    };
    Some(SelectorStep::Filter { field, op, value })
}

fn eval_selector(root: &Value, steps: &[SelectorStep]) -> Vec<Value> {
    let mut current: Vec<&Value> = vec![root];
    for step in steps {
        let mut next: Vec<&Value> = Vec::new();
        for val in current {
            match step {
                SelectorStep::Key(k) => match val {
                    Value::Object(map) => {
                        if let Some(child) = map.get(k) {
                            next.push(child);
                        }
                    }
                    Value::Array(arr) => {
                        for item in arr {
                            if let Some(child) = item.as_object().and_then(|m| m.get(k)) {
                                next.push(child);
                            }
                        }
                    }
                    _ => {}
                },
                SelectorStep::Wildcard => match val {
                    Value::Array(arr) => next.extend(arr.iter()),
                    Value::Object(map) => next.extend(map.values()),
                    _ => {}
                },
                SelectorStep::Index(idx) => {
                    if let Value::Array(arr) = val {
                        if let Some(item) = arr.get(*idx) {
                            next.push(item);
                        }
                    }
                }
                SelectorStep::Filter { field, op, value } => match val {
                    Value::Array(arr) => {
                        for item in arr {
                            if matches_filter(item, field, op, value) {
                                next.push(item);
                            }
                        }
                    }
                    Value::Object(_) if matches_filter(val, field, op, value) => {
                        next.push(val);
                    }
                    _ => {}
                },
            }
        }
        current = next;
        if current.is_empty() {
            break;
        }
    }
    current.into_iter().cloned().collect()
}

fn matches_filter(item: &Value, field_path: &str, op: &FilterOp, expected: &str) -> bool {
    let mut cur = item;
    for part in field_path.split('.') {
        match cur {
            Value::Object(map) => match map.get(part) {
                Some(v) => cur = v,
                None => return matches!(op, FilterOp::Ne),
            },
            _ => return matches!(op, FilterOp::Ne),
        }
    }
    let actual = match cur {
        Value::String(s) => s.clone(),
        Value::Number(n) => n.to_string(),
        Value::Bool(b) => b.to_string(),
        Value::Null => "null".to_string(),
        other => other.to_string(),
    };
    match op {
        FilterOp::Eq => actual == expected,
        FilterOp::Ne => actual != expected,
        FilterOp::Contains => actual.contains(expected),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// A stand-in for `aira`: `body` runs for `confine --name N ... -- <cmd>`. Any
    /// `confine --kill` is refused, as the real one is when the caller's inferred owner is
    /// not the job's, which is the case in the deployed service.
    fn fake_aira(tag: &str, body: &str) -> (BaseStagingDir, std::path::PathBuf) {
        use std::os::unix::fs::PermissionsExt;
        let dir = BaseStagingDir::create().expect("temp dir");
        let bin = dir.path.join(format!("aira-{tag}"));
        let script = format!(
            "#!/bin/sh\necho \"$@\" >> \"$0.argv\"\nif [ \"$2\" = --kill ]; then exit 4; fi\n{body}\n"
        );
        std::fs::write(&bin, script).expect("write fake aira");
        std::fs::set_permissions(&bin, std::fs::Permissions::from_mode(0o755)).expect("chmod");
        (dir, bin)
    }

    fn run_fake(bin: &Path, run_ms: u64, bound: Duration) -> Result<usize, CheckerRunError> {
        let cwd = bin.parent().expect("fake aira dir");
        run_checker_with(
            Some(bin),
            "chk",
            &["true".to_string()],
            cwd,
            cwd,
            &["a.py".to_string()],
            run_ms,
            Instant::now() + bound,
        )
        .map(|findings| findings.len())
    }

    // verifies: AIRA-423
    #[test]
    fn checker_admission_wait_does_not_count_as_run_time() {
        let (_dir, bin) = fake_aira(
            "waits",
            "sleep 0.6; echo '[]'; echo 'confine: slice=aira.slice name=x terminated-by=normal timeout=100ms:not-reached' >&2",
        );
        let got = run_fake(&bin, 100, Duration::from_secs(20));
        assert!(
            matches!(got, Ok(0)),
            "queued 600 ms, run bound 100 ms: {got:?}"
        );
        let argv =
            std::fs::read_to_string(format!("{}.argv", bin.display())).expect("recorded argv");
        assert!(
            argv.contains(" --timeout 100ms "),
            "confine itself must bound the run time: {argv}"
        );
    }

    // verifies: AIRA-423
    #[test]
    fn checker_still_queued_at_the_request_bound_is_unevaluated() {
        // Like the real launcher: signalled in the queue, it takes a moment and then prints
        // the never-ran trailer.
        let (_dir, bin) = fake_aira(
            "queued",
            "trap 'sleep 0.3; echo \"confine: ran=no code=U_ADMIT_CANCELLED slice=aira.slice name=x admission=cancelled\" >&2; exit 3' TERM\nwhile :; do sleep 0.02; done",
        );
        let got = run_fake(&bin, 100, Duration::from_millis(300));
        let Err(CheckerRunError::NeverRan(detail)) = got else {
            panic!("a checker that never ran must not be a failure or a timeout: {got:?}");
        };
        assert!(detail.contains("unevaluated: queued"), "{detail}");
    }

    // verifies: AIRA-423
    #[test]
    fn checker_running_at_the_request_bound_is_timed_out() {
        // The partial output parses, and the launcher's trailer has no `ran=no`.
        let (_dir, bin) = fake_aira(
            "running",
            "echo '[]'\ntrap 'echo \"confine: slice=aira.slice name=x terminated-by=supervisor-signal:SIGTERM\" >&2; exit 143' TERM\nwhile :; do sleep 0.02; done",
        );
        let got = run_fake(&bin, 100, Duration::from_millis(300));
        let Err(CheckerRunError::TimedOut(detail)) = got else {
            panic!("a checker cut short has no result: {got:?}");
        };
        assert!(detail.contains("request's bound"), "{detail}");
    }

    // verifies: AIRA-423
    #[test]
    fn checker_refused_before_it_ran_is_unevaluated() {
        let (_dir, bin) = fake_aira(
            "refused",
            "echo 'confine: ran=no code=E_ADMIT_SATURATED slice=aira.slice name=x admission=saturated' >&2; exit 4",
        );
        let got = run_fake(&bin, 100, Duration::from_secs(20));
        let Err(CheckerRunError::NeverRan(detail)) = got else {
            panic!("a refused checker must not be a failure: {got:?}");
        };
        assert!(detail.contains("E_ADMIT_SATURATED"), "{detail}");
    }

    // verifies: AIRA-423
    #[test]
    fn checker_past_the_request_bound_is_not_launched() {
        let (_dir, bin) = fake_aira("late", "echo '[]'");
        let got = run_fake(&bin, 100, Duration::ZERO);
        assert!(matches!(got, Err(CheckerRunError::NeverRan(_))), "{got:?}");
        assert!(!Path::new(&format!("{}.argv", bin.display())).exists());
    }

    // verifies: AIRA-423
    #[test]
    fn checker_killed_by_the_confine_run_bound_is_timed_out() {
        // The partial output parses, so only the trailer says the run was cut short.
        // `terminated-by=` can name another cause for a run that the bound killed.
        for cause in ["deadline:wall", "oom", "unevaluated"] {
            let (_dir, bin) = fake_aira(
                "bound",
                &format!("echo '[]'; echo 'confine: slice=aira.slice name=x terminated-by={cause} timeout=100ms:fired-kill-completed' >&2; exit 137"),
            );
            let got = run_fake(&bin, 100, Duration::from_secs(20));
            assert!(
                matches!(got, Err(CheckerRunError::TimedOut(_))),
                "{cause}: {got:?}"
            );
        }
    }

    // verifies: AIRA-423
    #[test]
    fn checker_killed_for_memory_is_failed_even_when_its_partial_output_parses() {
        let (_dir, bin) = fake_aira(
            "oom",
            "echo '[]'; echo 'confine: slice=aira.slice name=x terminated-by=oom timeout=15s:not-reached' >&2; exit 137",
        );
        let got = run_fake(&bin, 100, Duration::from_secs(20));
        assert!(matches!(got, Err(CheckerRunError::Failed(_))), "{got:?}");
    }

    /// Runs an unconfined stand-in checker that prints `stdout` and `stderr`, then `exit`.
    fn run_stand_in(
        name: &str,
        stdout: &str,
        stderr: &str,
        exit: &str,
    ) -> Result<Vec<DiagnosticFinding>, CheckerRunError> {
        let dir = BaseStagingDir::create().expect("temp dir");
        std::fs::write(dir.path.join("out"), stdout).expect("write out");
        std::fs::write(dir.path.join("err"), stderr).expect("write err");
        run_checker_with(
            None,
            name,
            &["sh", "-c", &format!("cat out; cat err >&2; {exit}")].map(String::from),
            &dir.path,
            &dir.path,
            &["a.py".to_string()],
            10_000,
            Instant::now() + Duration::from_secs(20),
        )
    }

    const CARGO_WARNING: &str = r#"{"reason":"compiler-message","message":{"level":"warning","code":{"code":"dead_code"},"message":"unused","spans":[{"file_name":"a.rs","line_start":1,"column_start":1,"is_primary":true}]}}"#;
    const CARGO_ERROR: &str = r#"{"reason":"compiler-message","message":{"level":"error","code":{"code":"E0308"},"message":"mismatched types","spans":[{"file_name":"a.rs","line_start":1,"column_start":1,"is_primary":true}]}}"#;
    const CARGO_LINK_ERROR: &str = r#"{"reason":"compiler-message","message":{"level":"error","code":null,"message":"linking with `cc` failed","spans":[]}}"#;
    const CARGO_FAILED: &str = r#"{"reason":"build-finished","success":false}"#;
    const GO_FINDING: &str =
        r#"{"p":{"printf":[{"posn":"p/a.go:3:12","message":"wrong type string"}]}}"#;

    // verifies: AIRA-426
    #[test]
    fn a_checker_exit_that_no_finding_explains_is_failed() {
        let go_json_cut_short = format!("note\n{}", GO_FINDING.replace("}]}}", ""));
        let cases: &[(&str, &str, String, &str, &str)] = &[
            // name, checker, stdout, stderr, exit
            (
                "build script failed",
                "clippy",
                CARGO_FAILED.to_string(),
                "error: build script failed",
                "exit 101",
            ),
            (
                "warnings, then a failed build",
                "clippy",
                format!("{CARGO_WARNING}\n{CARGO_FAILED}"),
                "",
                "exit 101",
            ),
            (
                "linker error without a source position",
                "clippy",
                format!("{CARGO_LINK_ERROR}\n{CARGO_FAILED}"),
                "",
                "exit 101",
            ),
            (
                "warnings, and the stream stops before `build-finished`",
                "clippy",
                CARGO_WARNING.to_string(),
                "thread 'main' panicked",
                "exit 101",
            ),
            (
                "internal error",
                "ruff",
                "[]".to_string(),
                "internal error",
                "exit 2",
            ),
            (
                "fatal pyright error",
                "pyright",
                r#"{"generalDiagnostics":[]}"#.to_string(),
                "",
                "exit 2",
            ),
            ("go header only", "govet", String::new(), "# p\n", "exit 1"),
            ("go empty object", "govet", String::new(), "{}", "exit 1"),
            (
                "killed after its first finding",
                "ruff",
                r#"[{"filename":"a.py","code":"F401","message":"unused"}]"#.to_string(),
                "",
                "kill -9 $$",
            ),
            // Real `go vet -json` exits 0 with its findings on stderr.
            (
                "findings that do not parse",
                "govet",
                String::new(),
                &go_json_cut_short,
                "exit 0",
            ),
        ];
        for (case, checker, stdout, stderr, exit) in cases {
            let got = run_stand_in(checker, stdout, stderr, exit);
            let Err(CheckerRunError::Failed(detail)) = got else {
                panic!("{case}: a run without a result must be failed: {got:?}");
            };
            assert!(
                detail.contains(stderr.lines().next().unwrap_or("")),
                "{case}: the detail must carry the reason: {detail}"
            );
        }
    }

    // verifies: AIRA-426
    #[test]
    fn a_checker_exit_that_its_findings_explain_is_a_result() {
        let ruff = r#"[{"filename":"a.py","code":"F401","message":"unused"}]"#;
        let cases: &[(&str, &str, String, &str, &str, usize)] = &[
            ("clean", "ruff", "[]".into(), "", "exit 0", 0),
            ("silent", "custom", String::new(), "", "exit 0", 0),
            ("chatty", "custom", String::new(), "all good", "exit 0", 0),
            ("lint findings", "ruff", ruff.into(), "", "exit 1", 1),
            (
                "clean build",
                "clippy",
                format!(
                    "{CARGO_WARNING}\n{}",
                    CARGO_FAILED.replace("false", "true")
                ),
                "",
                "exit 0",
                1,
            ),
            (
                "compile error",
                "clippy",
                format!("{CARGO_ERROR}\n{CARGO_FAILED}"),
                "",
                "exit 101",
                1,
            ),
            (
                "go vet text",
                "govet",
                String::new(),
                "# p\np/a.go:3:12: wrong type string",
                "exit 1",
                1,
            ),
            // Real `go vet` names a package that does not type-check on a `vet: ` line, and the
            // go command puts its own warnings in front.
            (
                "go vet type error",
                "govet",
                String::new(),
                "warning: GOPATH set\n# p\np/a.go:3:12: wrong type string\n# q\nvet: q/a.go:2:12: undefined: x",
                "exit 1",
                2,
            ),
            (
                "go vet json",
                "govet",
                String::new(),
                &format!(
                    "warning: GOPATH set\ngo: downloading example.com/m v1.0.0\n# p\n{GO_FINDING}"
                ),
                "exit 0",
                1,
            ),
        ];
        for (case, checker, stdout, stderr, exit, want) in cases {
            let got = run_stand_in(checker, stdout, stderr, exit);
            assert!(
                matches!(&got, Ok(f) if f.len() == *want),
                "{case}: want {want} finding(s): {got:?}"
            );
        }
    }

    #[test]
    fn filter_targets_for_known_language_checkers() {
        let targets: Vec<String> = vec![
            "src/app.py".into(),
            "src/types.pyi".into(),
            "web/index.ts".into(),
            "web/App.tsx".into(),
            "web/util.mjs".into(),
            "web/legacy.cjs".into(),
            "web/script.js".into(),
            "web/view.jsx".into(),
            "crates/core/lib.rs".into(),
            "cmd/main.go".into(),
            "README.md".into(),
        ];

        for py_tool in ["ruff", "pyright", "mypy", "flake8"] {
            let filtered = filter_targets_for_checker(py_tool, &[py_tool.into()], &targets);
            assert_eq!(
                filtered,
                vec!["src/app.py", "src/types.pyi"],
                "python checker {py_tool}"
            );
        }

        // Also detects tool from argv binary path even with custom checker name
        let by_path = filter_targets_for_checker(
            "py_lint",
            &[
                "fastest_ee/libs/engine/.venv/bin/ruff".into(),
                "check".into(),
            ],
            &targets,
        );
        assert_eq!(by_path, vec!["src/app.py", "src/types.pyi"]);

        for js_tool in ["eslint", "tsc"] {
            let filtered = filter_targets_for_checker(js_tool, &[js_tool.into()], &targets);
            assert_eq!(
                filtered,
                vec![
                    "web/index.ts",
                    "web/App.tsx",
                    "web/util.mjs",
                    "web/legacy.cjs",
                    "web/script.js",
                    "web/view.jsx",
                ],
                "js/ts checker {js_tool}"
            );
        }

        for rs_tool in ["cargo", "clippy", "cargo-clippy"] {
            let filtered = filter_targets_for_checker(rs_tool, &[rs_tool.into()], &targets);
            assert_eq!(
                filtered,
                vec!["crates/core/lib.rs"],
                "rust checker {rs_tool}"
            );
        }

        let rs_by_argv = filter_targets_for_checker(
            "rust_lint",
            &[
                "/usr/bin/cargo".into(),
                "clippy".into(),
                "--message-format=json".into(),
            ],
            &targets,
        );
        assert_eq!(rs_by_argv, vec!["crates/core/lib.rs"]);

        for go_tool in ["go", "govet", "go-vet"] {
            let filtered = filter_targets_for_checker(go_tool, &[go_tool.into()], &targets);
            assert_eq!(filtered, vec!["cmd/main.go"], "go checker {go_tool}");
        }

        let go_by_argv = filter_targets_for_checker(
            "go_lint",
            &["/usr/local/go/bin/go".into(), "vet".into(), "-json".into()],
            &targets,
        );
        assert_eq!(go_by_argv, vec!["cmd/main.go"]);

        // Unknown/custom checkers keep all targets untouched
        let custom =
            filter_targets_for_checker("custom_audit", &["scripts/audit.sh".into()], &targets);
        assert_eq!(custom, targets);
    }

    #[test]
    fn parse_cargo_clippy_ndjson_fixture() {
        let ndjson = r#"{"reason":"compiler-artifact","package_id":"path+file:///repo/crates/foo#0.1.0","manifest_path":"/repo/crates/foo/Cargo.toml","target":{"kind":["lib"],"name":"foo"}}
{"reason":"compiler-message","package_id":"path+file:///repo/crates/foo#0.1.0","manifest_path":"/repo/crates/foo/Cargo.toml","message":{"rendered":"warning: unneeded return","children":[],"code":{"code":"clippy::needless_return","explanation":null},"level":"warning","message":"unneeded `return` statement","spans":[{"file_name":"crates/foo/src/other.rs","line_start":3,"column_start":1,"is_primary":false},{"file_name":"crates/foo/src/lib.rs","line_start":42,"column_start":5,"is_primary":true}]}}
{"reason":"compiler-message","package_id":"path+file:///repo/crates/foo#0.1.0","manifest_path":"/repo/crates/foo/Cargo.toml","message":{"rendered":"error: mismatched types","children":[],"code":{"code":"E0308","explanation":null},"level":"error","message":"mismatched types with key AKIA1234567890ABCDEF","spans":[{"file_name":"/repo/crates/foo/src/main.rs","line_start":10,"column_start":12,"is_primary":true}]}}
{"reason":"compiler-message","package_id":"path+file:///repo/crates/foo#0.1.0","manifest_path":"/repo/crates/foo/Cargo.toml","message":{"rendered":"warning: 1 warning emitted","children":[],"code":null,"level":"warning","message":"`foo` (lib) generated 1 warning","spans":[]}}
{"reason":"build-finished","success":false}"#;

        let findings = parse_checker_json("clippy", ndjson, Path::new("/repo"))
            .expect("parse cargo clippy NDJSON");
        assert_eq!(findings.len(), 2);

        assert_eq!(findings[0].checker, "clippy");
        assert_eq!(findings[0].file, "crates/foo/src/lib.rs");
        assert_eq!(findings[0].line, 42);
        assert_eq!(findings[0].column, Some(5));
        assert_eq!(findings[0].severity, "warning");
        assert_eq!(findings[0].rule.as_deref(), Some("clippy::needless_return"));
        assert_eq!(findings[0].message, "unneeded `return` statement");

        assert_eq!(findings[1].file, "crates/foo/src/main.rs");
        assert_eq!(findings[1].line, 10);
        assert_eq!(findings[1].column, Some(12));
        assert_eq!(findings[1].severity, "error");
        assert_eq!(findings[1].rule.as_deref(), Some("E0308"));
        assert!(findings[1].message.contains("[REDACTED]"));
        assert!(!findings[1].message.contains("AKIA1234567890ABCDEF"));

        // Clean cargo clippy run (no compiler-message lines) returns empty Ok!
        let clean = r#"{"reason":"compiler-artifact","package_id":"foo#0.1.0"}
{"reason":"build-finished","success":true}"#;
        let clean_findings =
            parse_checker_json("clippy", clean, Path::new("/repo")).expect("clean clippy");
        assert!(clean_findings.is_empty());
    }

    #[test]
    fn parse_go_vet_json_stream_and_plain_text_fallback() {
        // 1. Multi-package `go vet -json` stream with `# pkg` headers and empty `{}` package.
        let govet_json = r#"# aira/internal/codes
# [aira/internal/codes]
{}
# aira/internal/store
{
  "aira/internal/store": {
    "printf": [
      {
        "posn": "/repo/internal/store/sync.go:84:15",
        "message": "fmt.Errorf format %d has arg name of wrong type string"
      }
    ],
    "unreachable": [
      {
        "posn": "./internal/store/db.go:29",
        "message": "unreachable code"
      }
    ]
  }
}
"#;
        let findings = parse_checker_json("govet", govet_json, Path::new("/repo"))
            .expect("parse go vet json stream");
        assert_eq!(findings.len(), 2);
        assert_eq!(findings[0].checker, "govet");
        assert_eq!(findings[0].file, "internal/store/sync.go");
        assert_eq!(findings[0].line, 84);
        assert_eq!(findings[0].column, Some(15));
        assert_eq!(findings[0].rule.as_deref(), Some("printf"));
        assert_eq!(
            findings[0].message,
            "fmt.Errorf format %d has arg name of wrong type string"
        );

        assert_eq!(findings[1].file, "internal/store/db.go");
        assert_eq!(findings[1].line, 29);
        assert_eq!(findings[1].column, None);
        assert_eq!(findings[1].rule.as_deref(), Some("unreachable"));

        // 2. Single-package JSON object directly.
        let single_pkg = r#"{"aira/cmd/aira":{"shadow":[{"posn":"cmd/aira/main.go:12:4","message":"declaration of err shadows declaration"}]}}"#;
        let single_findings = parse_checker_json("go", single_pkg, Path::new("/repo"))
            .expect("parse single go vet json");
        assert_eq!(single_findings.len(), 1);
        assert_eq!(single_findings[0].file, "cmd/aira/main.go");
        assert_eq!(single_findings[0].line, 12);
        assert_eq!(single_findings[0].column, Some(4));
        assert_eq!(single_findings[0].rule.as_deref(), Some("shadow"));

        // 3. Plain-text `go vet` fallback (`file.go:line:col: message`).
        let plain_text = "\
# aira/internal/store
./internal/store/sync.go:84:15: fmt.Errorf format %d has arg name of wrong type string
/repo/cmd/aira/main.go:19: unreachable code
";
        let text_findings = parse_checker_json("govet", plain_text, Path::new("/repo"))
            .expect("parse go vet text fallback");
        assert_eq!(text_findings.len(), 2);
        assert_eq!(text_findings[0].file, "internal/store/sync.go");
        assert_eq!(text_findings[0].line, 84);
        assert_eq!(text_findings[0].column, Some(15));
        assert_eq!(text_findings[1].file, "cmd/aira/main.go");
        assert_eq!(text_findings[1].line, 19);
        assert_eq!(text_findings[1].column, None);

        // 4. Garbage input still errors loudly.
        assert!(
            parse_checker_json("govet", "not valid json or go vet", Path::new("/repo")).is_err()
        );
    }
}
