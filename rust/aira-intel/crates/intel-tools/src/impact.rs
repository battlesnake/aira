//! Deterministic `aira_impact` handler:
//! - `preflight`: multi-hop blast radius, repo `impact` plugin merge, citation diff check
//! - `diff_diagnostics`: merge-base blob-cached differential checker findings (new/changed only)
//! - `pr_snapshot`: worktree status, merge-base ahead/behind, conflict hunks, optional `gh pr view`
//! - `query_structured`: deterministic TOML/JSON/JSONL selector & filter

use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet, VecDeque};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Mutex;

use intel_proto::{
    edge_kind, estimate_tokens, redact_secrets_str, CitationDiff, ConflictHunk, DiagnosticFinding,
    DiffDiagnosticsReport, ImpactNode, ImpactOperation, ImpactParams, ImpactPluginInput,
    ImpactResult, IndexState, IntelConfig, PrSnapshotReport, PreflightReport,
    StructuredQueryResult, TokenBudget,
};
use intel_store::{IndexStore, WorktreeScope};
use serde_json::Value;

use crate::plugin_runner::PluginRunner;
use crate::util::{
    classify_unit, extract_citation_id_sets, fnv1a_hash_hex, git_ahead_behind, git_blob_sha,
    git_changed_files, git_current_branch, git_dirty_files, git_resolve_base, git_show_file,
    git_unmerged_files, is_doc_path, is_git_worktree, is_test_path, load_aira_config,
    normalize_rel_path, require_complete_index, resolve_worktree_path, run_command_with_timeout,
};
use crate::{ToolError, ToolOutcome};

const DEFAULT_IMPACT_BUDGET_TOKENS: u32 = 600;
const MAX_BLAST_HOPS: u8 = 3;
const DEFAULT_CHECKER_TIMEOUT_MS: u64 = 15_000;
const GH_TIMEOUT_MS: u64 = 2_000;
const CONFLICT_CONTEXT_LINES: usize = 2;

static STAGING_SEQ: AtomicU64 = AtomicU64::new(1);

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
                worktree_dir,
                params,
                &intel_cfg,
                checker_cache,
                &mut budget,
                index_state,
            )
        }
        ImpactOperation::PrSnapshot => {
            let index_state = store.index_state(scope)?;
            handle_pr_snapshot(worktree_dir, params, &mut budget, index_state)
        }
        ImpactOperation::QueryStructured => {
            let index_state = store.index_state(scope)?;
            handle_query_structured(worktree_dir, params, &mut budget, index_state)
        }
    }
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

    let (_base_ref, base_sha) = git_resolve_base(worktree_dir, params.base.as_deref());
    let changed_paths: Vec<String> = match params.targets {
        Some(ref t) if !t.is_empty() => t
            .iter()
            .map(|p| normalize_rel_path(worktree_dir, p))
            .filter(|p| !p.is_empty())
            .collect(),
        _ => git_changed_files(worktree_dir, base_sha.as_deref()),
    };

    let mut report = PreflightReport {
        changed_paths: changed_paths.clone(),
        docs_only: !changed_paths.is_empty() && changed_paths.iter().all(|p| is_doc_path(p)),
        ..PreflightReport::default()
    };

    // Multi-hop BFS blast radius over `IndexStore` edges.
    let mut seeds: VecDeque<(String, u8)> = VecDeque::new();
    let mut visited_keys: HashSet<String> = HashSet::new();
    let mut seed_files: HashSet<String> = HashSet::new();

    for target in &changed_paths {
        seed_files.insert(target.clone());
        if visited_keys.insert(target.clone()) {
            seeds.push_back((target.clone(), 0));
        }
        for sym in store.symbols_in_file(scope, target)? {
            if visited_keys.insert(sym.id.clone()) {
                seeds.push_back((sym.id.clone(), 0));
            }
            if visited_keys.insert(sym.qualified_name.clone()) {
                seeds.push_back((sym.qualified_name.clone(), 0));
            }
        }
    }

    let mut best_nodes: BTreeMap<(String, String), ImpactNode> = BTreeMap::new();
    let mut test_paths_set: BTreeSet<String> = BTreeSet::new();

    while let Some((node_key, hop)) = seeds.pop_front() {
        if hop >= MAX_BLAST_HOPS {
            continue;
        }
        let next_hop = hop + 1;
        for edge in store.edges_to(scope, &node_key)? {
            if edge.kind == edge_kind::COVERS || edge.kind == edge_kind::VERIFIES {
                continue;
            }
            let relation = classify_impact_relation(&edge);
            if relation == "test_target" {
                test_paths_set.insert(edge.file.clone());
            }
            let target_label = if edge.src.is_empty() {
                edge.file.clone()
            } else {
                edge.src.clone()
            };
            let unit_kind = classify_unit(&edge.file, &intel_cfg.unit_globs);
            let map_key = (target_label.clone(), edge.file.clone());
            let should_insert = match best_nodes.get(&map_key) {
                None => true,
                Some(existing) => next_hop < existing.hops,
            };
            if should_insert {
                best_nodes.insert(
                    map_key,
                    ImpactNode {
                        target: target_label.clone(),
                        file: edge.file.clone(),
                        relation: relation.to_string(),
                        hops: next_hop,
                        unit_kind,
                    },
                );
            }
            if next_hop < MAX_BLAST_HOPS {
                if !edge.src.is_empty() && visited_keys.insert(edge.src.clone()) {
                    seeds.push_back((edge.src.clone(), next_hop));
                }
                if !edge.file.is_empty() && visited_keys.insert(edge.file.clone()) {
                    seeds.push_back((edge.file.clone(), next_hop));
                }
            }
        }
    }

    // Also include changed test files directly in `test_paths`.
    for p in &changed_paths {
        if is_test_path(p) {
            test_paths_set.insert(p.clone());
        }
    }

    let mut blast_nodes: Vec<ImpactNode> = best_nodes.into_values().collect();
    blast_nodes.sort_by(|a, b| {
        a.hops
            .cmp(&b.hops)
            .then_with(|| a.relation.cmp(&b.relation))
            .then_with(|| a.file.cmp(&b.file))
            .then_with(|| a.target.cmp(&b.target))
    });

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
    report.test_paths = test_paths_set.into_iter().collect();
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

    Ok(ToolOutcome {
        data: ImpactResult {
            operation: ImpactOperation::Preflight,
            preflight: Some(report),
            diagnostics: None,
            pr_snapshot: None,
            structured: None,
        },
        truncated,
        index_state,
    })
}

fn classify_impact_relation(edge: &intel_proto::EdgeRecord) -> &'static str {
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
        let base_text = base_sha
            .and_then(|sha| git_show_file(worktree_dir, sha, rel))
            .unwrap_or_default();

        let (head_c, head_v) = extract_citation_id_sets(&head_text, intel_cfg);
        let (base_c, base_v) = extract_citation_id_sets(&base_text, intel_cfg);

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
    worktree_dir: &Path,
    params: &ImpactParams,
    intel_cfg: &IntelConfig,
    checker_cache: &CheckerBlobCache,
    budget: &mut TokenBudget,
    index_state: IndexState,
) -> Result<ToolOutcome<ImpactResult>, ToolError> {
    let (_base_ref, base_sha) = git_resolve_base(worktree_dir, params.base.as_deref());
    let target_files: Vec<String> = match params.targets {
        Some(ref t) if !t.is_empty() => t
            .iter()
            .map(|p| normalize_rel_path(worktree_dir, p))
            .filter(|p| !p.is_empty())
            .collect(),
        _ => git_changed_files(worktree_dir, base_sha.as_deref()),
    };

    // Only keep files that actually exist in the current worktree for head checking.
    let existing_targets: Vec<String> = target_files
        .iter()
        .filter(|rel| worktree_dir.join(rel).is_file())
        .cloned()
        .collect();

    let mut report = DiffDiagnosticsReport {
        base_sha: base_sha.clone(),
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

    if selected_checkers.is_empty() {
        report
            .warnings
            .push("no checkers configured in `.aira/config` `intel.checkers`".to_string());
        return Ok(ToolOutcome {
            data: ImpactResult {
                operation: ImpactOperation::DiffDiagnostics,
                preflight: None,
                diagnostics: Some(report),
                pr_snapshot: None,
                structured: None,
            },
            truncated: false,
            index_state,
        });
    }

    if existing_targets.is_empty() {
        return Ok(ToolOutcome {
            data: ImpactResult {
                operation: ImpactOperation::DiffDiagnostics,
                preflight: None,
                diagnostics: Some(report),
                pr_snapshot: None,
                structured: None,
            },
            truncated: false,
            index_state,
        });
    }

    let mut all_new_findings: Vec<DiagnosticFinding> = Vec::new();

    for (checker_name, checker_argv) in selected_checkers {
        let checker_targets =
            filter_targets_for_checker(&checker_name, &checker_argv, &existing_targets);
        if checker_targets.is_empty() {
            continue;
        }
        report.checkers_run.push(checker_name.clone());
        let argv_refs: Vec<&str> = checker_argv.iter().map(String::as_str).collect();
        let argv_hash = fnv1a_hash_hex(&argv_refs);

        // 1. Run checker on live worktree files.
        let head_findings = match run_checker(
            &checker_name,
            &checker_argv,
            worktree_dir,
            worktree_dir,
            &checker_targets,
        ) {
            Ok(f) => f,
            Err(warn) => {
                report.warnings.push(warn);
                continue;
            }
        };

        // 2. Collect base findings (from merge-base blob cache, or by staging uncached base blobs).
        let mut base_findings_by_file: HashMap<String, Vec<DiagnosticFinding>> = HashMap::new();
        let mut uncached_base_files: Vec<(String, String, String)> = Vec::new();

        if let Some(ref bsha) = base_sha {
            for rel in &checker_targets {
                if let Some(blob_sha) = git_blob_sha(worktree_dir, bsha, rel) {
                    if let Some(cached) = checker_cache.get(&checker_name, &argv_hash, &blob_sha) {
                        base_findings_by_file.insert(rel.clone(), cached);
                    } else if let Some(content) = git_show_file(worktree_dir, bsha, rel) {
                        uncached_base_files.push((rel.clone(), blob_sha, content));
                    }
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

                    // Rewrite any relative checker script path in argv[0..] against worktree_dir
                    // so running with cwd=staging.path still finds repo-local checker scripts!
                    let abs_argv = absolutize_checker_argv(&checker_argv, worktree_dir);
                    match run_checker(
                        &checker_name,
                        &abs_argv,
                        &staging.path,
                        &staging.path,
                        &staged_rel_paths,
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
                        Err(warn) => {
                            report
                                .warnings
                                .push(format!("base comparison warning ({checker_name}): {warn}"));
                        }
                    }
                }
                Err(e) => {
                    report
                        .warnings
                        .push(format!("failed to stage merge-base files: {e}"));
                }
            }
        }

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

    Ok(ToolOutcome {
        data: ImpactResult {
            operation: ImpactOperation::DiffDiagnostics,
            preflight: None,
            diagnostics: Some(report),
            pr_snapshot: None,
            structured: None,
        },
        truncated,
        index_state,
    })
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

    let mut candidates: Vec<String> = Vec::with_capacity(3);
    candidates.push(checker_name.trim().to_ascii_lowercase());
    if let Some(bin) = checker_argv.first() {
        let stem = Path::new(bin)
            .file_name()
            .and_then(|n| n.to_str())
            .unwrap_or(bin.as_str())
            .trim()
            .to_ascii_lowercase();
        let stem = stem.strip_suffix(".exe").unwrap_or(&stem).to_string();
        candidates.push(stem);
    }
    // Also inspect `python -m <tool>` / `npx <tool>` invocation shapes.
    for win in checker_argv.windows(2) {
        if win[0] == "-m" {
            candidates.push(win[1].trim().to_ascii_lowercase());
        }
    }

    for cand in &candidates {
        match cand.as_str() {
            "ruff" | "pyright" | "mypy" | "flake8" => return Some(PYTHON_EXTS),
            "eslint" | "tsc" => return Some(JS_TS_EXTS),
            _ => {}
        }
    }
    None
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

fn run_checker(
    checker_name: &str,
    base_argv: &[String],
    cwd: &Path,
    rel_root: &Path,
    target_files: &[String],
) -> Result<Vec<DiagnosticFinding>, String> {
    let mut full_argv = base_argv.to_vec();
    full_argv.extend(target_files.iter().cloned());

    let out = run_command_with_timeout(&full_argv, cwd, None, DEFAULT_CHECKER_TIMEOUT_MS)
        .map_err(|e| format!("checker `{checker_name}` spawn failed: {e}"))?;
    if out.timed_out {
        return Err(format!(
            "checker `{checker_name}` timed out after {DEFAULT_CHECKER_TIMEOUT_MS} ms"
        ));
    }
    let stdout = String::from_utf8_lossy(&out.stdout);
    let trimmed = stdout.trim();
    if trimmed.is_empty() {
        if out.status_code == Some(0) {
            return Ok(Vec::new());
        }
        let stderr = String::from_utf8_lossy(&out.stderr);
        return Err(format!(
            "checker `{checker_name}` exited with {:?} and empty stdout: {}",
            out.status_code,
            stderr.trim()
        ));
    }
    parse_checker_json(checker_name, trimmed, rel_root)
}

/// Parse JSON output from `ruff --output-format=json`, `pyright --outputjson`,
/// or generic JSON checker arrays / `{"findings": [...]}`.
pub fn parse_checker_json(
    checker_name: &str,
    raw_json: &str,
    rel_root: &Path,
) -> Result<Vec<DiagnosticFinding>, String> {
    let val: Value = serde_json::from_str(raw_json)
        .map_err(|e| format!("checker `{checker_name}` emitted invalid JSON: {e}"))?;

    let mut findings = Vec::new();

    // Case 1: Pyright format `{"generalDiagnostics": [...]}`
    if let Some(arr) = val.get("generalDiagnostics").and_then(Value::as_array) {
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
        return Ok(findings);
    }

    // Case 2: Ruff array OR generic array OR `{"findings": [...]}` / `{"diagnostics": [...]}`
    let list_opt = val
        .as_array()
        .or_else(|| val.get("findings").and_then(Value::as_array))
        .or_else(|| val.get("diagnostics").and_then(Value::as_array));

    if let Some(arr) = list_opt {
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
        return Ok(findings);
    }

    Err(format!(
        "checker `{checker_name}` JSON format unrecognized (expected array, generalDiagnostics, or findings)"
    ))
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
    worktree_dir: &Path,
    params: &ImpactParams,
    budget: &mut TokenBudget,
    index_state: IndexState,
) -> Result<ToolOutcome<ImpactResult>, ToolError> {
    if !is_git_worktree(worktree_dir) {
        return Err(ToolError::NotProject(format!(
            "{} is not a git worktree",
            worktree_dir.display()
        )));
    }

    let branch = git_current_branch(worktree_dir);
    let (base_ref, merge_base_sha) = git_resolve_base(worktree_dir, params.base.as_deref());
    let (ahead, behind) = base_ref
        .as_deref()
        .map(|b| git_ahead_behind(worktree_dir, b))
        .unwrap_or((0, 0));
    let dirty_files = git_dirty_files(worktree_dir, &[]).unwrap_or_default();

    // Scan unmerged files + dirty files for git conflict hunks with surrounding context.
    let mut conflict_candidates: BTreeSet<String> = BTreeSet::new();
    conflict_candidates.extend(git_unmerged_files(worktree_dir));
    conflict_candidates.extend(dirty_files.iter().cloned());

    let mut all_hunks = Vec::new();
    for rel in conflict_candidates {
        let full = worktree_dir.join(&rel);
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
        base_ref,
        merge_base_sha,
        ahead,
        behind,
        dirty_files: kept_dirty,
        conflict_hunks: kept_hunks,
        pr_meta,
    };

    Ok(ToolOutcome {
        data: ImpactResult {
            operation: ImpactOperation::PrSnapshot,
            preflight: None,
            diagnostics: None,
            pr_snapshot: Some(report),
            structured: None,
        },
        truncated,
        index_state,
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
            let excerpt = redact_secrets_str(&lines[ctx_start..=ctx_end].join("\n"));
            hunks.push(ConflictHunk {
                file: rel_path.to_string(),
                start_line: (ctx_start + 1) as u32,
                end_line: (ctx_end + 1) as u32,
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
                ToolError::InvalidArgument(format!("TOML parse error in `{rel_path}`: {e}"))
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
    let raw_matches = eval_selector(&root_val, &steps);

    // Secret-redact string values and enforce token budget.
    let mut matches = Vec::new();
    let mut truncated = false;
    let _ = budget.try_consume(16);

    for m in raw_matches {
        let redacted_val = redact_json_value(m);
        let serialized = serde_json::to_string(&redacted_val).unwrap_or_default();
        let cost = estimate_tokens(&serialized);
        if budget.try_consume(cost) {
            matches.push(redacted_val);
        } else {
            truncated = true;
            break;
        }
    }

    Ok(ToolOutcome {
        data: ImpactResult {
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
    })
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

fn redact_json_value(val: Value) -> Value {
    match val {
        Value::String(s) => Value::String(redact_secrets_str(&s)),
        Value::Array(arr) => Value::Array(arr.into_iter().map(redact_json_value).collect()),
        Value::Object(map) => Value::Object(
            map.into_iter()
                .map(|(k, v)| (k, redact_json_value(v)))
                .collect(),
        ),
        other => other,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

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

        // Unknown/custom checkers keep all targets untouched
        let custom =
            filter_targets_for_checker("custom_audit", &["scripts/audit.sh".into()], &targets);
        assert_eq!(custom, targets);
    }
}
