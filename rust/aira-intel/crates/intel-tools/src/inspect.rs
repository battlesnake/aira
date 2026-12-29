//! Deterministic `aira_inspect` handler: target inspection, AST symbol slicing
//! (`read_symbol`), compact outlines, caller grouping, transitive test/helper
//! closure, traceability citations, minimal test command, and budget enforcement.

use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet, VecDeque};
use std::path::Path;

use intel_proto::{
    edge_kind, json_tokens, redact_as, CallerGroups, EdgeConfidence, EdgeRecord, EdgesPluginInput,
    InspectBatchItem, InspectOperation, InspectParams, InspectResult, IntelConfig, PluginMode,
    SymbolKind, SymbolRecord, TestCoverageItem, TestCoverageKind, TextKind, TokenBudget,
    DEFAULT_BUDGET_TOKENS, MAX_BUDGET_TOKENS, MAX_INSPECT_BATCH, REPLY_OVERHEAD_TOKENS,
};
use intel_store::{IndexStore, StoreError, WorktreeScope};

use crate::plugin_runner::PluginRunner;
use crate::util::{
    classify_test_kind, compact_one_line_preview, extract_citation_id_sets, git_recent_commits,
    is_denied_secret_path_in_worktree, is_test_path, load_aira_config, normalize_rel_path,
    package_group_key, read_redacted_slice, require_complete_index, resolve_worktree_path,
};
use crate::{ToolError, ToolOutcome};

const MAX_TEST_CLOSURE_HOPS: u8 = 3;
/// Bounds the closure of a helper that a whole test suite uses.
const MAX_TEST_CLOSURE_ITEMS: usize = 500;
const MAX_RECENT_COMMITS: usize = 3;
/// The definitions of one requested name that is not in the target file.
const MAX_SAME_NAME_SYMBOLS: usize = 8;
/// The overhead of one item of a batch, whose envelope is charged once.
const BATCH_ITEM_OVERHEAD_TOKENS: u32 = 25;
/// The field names of the lists in an [`InspectResult`].
const RESULT_FIELDS_TOKENS: u32 = 50;
const MAX_OUTLINE_SIGNATURE_CHARS: usize = 160;
const MAX_GO_TEST_PACKAGES: usize = 6;

/// Execute `aira_inspect` using a fresh (ephemeral) `PluginRunner`.
pub fn handle_inspect(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    params: &InspectParams,
) -> Result<ToolOutcome<InspectResult>, ToolError> {
    let runner = PluginRunner::default();
    handle_inspect_with_runner(store, scope, params, &runner)
}

/// Execute `aira_inspect` with a shared `PluginRunner` (preserving blob-SHA plugin cache).
pub fn handle_inspect_with_runner(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    params: &InspectParams,
    plugin_runner: &PluginRunner,
) -> Result<ToolOutcome<InspectResult>, ToolError> {
    // 1. Tri-state honesty: refuse partial/unestablished caller lists when index is incomplete.
    let index_state = require_complete_index(store, scope)?;

    let worktree_dir = Path::new(&scope.worktree_dir);
    let aira_cfg = load_aira_config(worktree_dir)?;
    let intel_cfg = aira_cfg.intel.unwrap_or_default();

    // Batch multi-target mode when `params.targets` is non-empty.
    if !params.targets.is_empty() {
        if params.targets.len() > MAX_INSPECT_BATCH {
            return Err(ToolError::InvalidArgument(format!(
                "inspect `targets` exceeds maximum batch size of {MAX_INSPECT_BATCH} (got {})",
                params.targets.len()
            )));
        }

        let mut seen = HashSet::new();
        let mut combined: Vec<String> = Vec::new();
        let primary = params.target.trim();
        if !primary.is_empty() && seen.insert(primary.to_string()) {
            combined.push(primary.to_string());
        }
        for raw in &params.targets {
            let t = raw.trim();
            if !t.is_empty() && seen.insert(t.to_string()) {
                combined.push(t.to_string());
            }
        }
        if combined.is_empty() {
            return Err(ToolError::InvalidArgument(
                "inspect requires non-empty `target` or `targets`".to_string(),
            ));
        }
        if combined.len() > MAX_INSPECT_BATCH {
            return Err(ToolError::InvalidArgument(format!(
                "inspect combined targets exceed maximum batch size of {MAX_INSPECT_BATCH} (got {})",
                combined.len()
            )));
        }

        let total_budget = params
            .budget_tokens
            .unwrap_or(DEFAULT_BUDGET_TOKENS)
            .min(MAX_BUDGET_TOKENS);
        let mut remaining_budget = total_budget.saturating_sub(REPLY_OVERHEAD_TOKENS);
        let mut batch = Vec::with_capacity(combined.len());
        let mut any_truncated = false;

        for (idx, raw_target) in combined.iter().enumerate() {
            let remaining_targets = (combined.len() - idx) as u32;
            let item_budget = remaining_budget / remaining_targets;
            match inspect_single_target(
                store,
                scope,
                worktree_dir,
                &intel_cfg,
                plugin_runner,
                params,
                raw_target,
                item_budget,
                true,
            ) {
                Ok((res, item_truncated, tokens_used)) => {
                    remaining_budget = remaining_budget.saturating_sub(tokens_used);
                    any_truncated |= item_truncated;
                    batch.push(InspectBatchItem {
                        target: raw_target.clone(),
                        ok: true,
                        code: None,
                        message: None,
                        result: Some(Box::new(res)),
                    });
                }
                Err(
                    e @ (ToolError::NotFound(_)
                    | ToolError::InvalidArgument(_)
                    | ToolError::Store(StoreError::NotFound(_) | StoreError::DeadlineExceeded)),
                ) => {
                    any_truncated |= matches!(e, ToolError::Store(StoreError::DeadlineExceeded));
                    let item = InspectBatchItem {
                        target: raw_target.clone(),
                        ok: false,
                        code: Some(e.aira_code().to_string()),
                        message: Some(e.to_string()),
                        result: None,
                    };
                    remaining_budget = remaining_budget.saturating_sub(json_tokens(&item));
                    batch.push(item);
                }
                Err(e) => return Err(e),
            }
        }

        return Ok(ToolOutcome::ok(
            InspectResult {
                target: String::new(),
                operation: params.operation,
                resolved_path: None,
                symbols: Vec::new(),
                slices: Vec::new(),
                callers: CallerGroups::default(),
                callees: Vec::new(),
                tests: Vec::new(),
                covers_ids: Vec::new(),
                verifies_ids: Vec::new(),
                test_command: None,
                recent_commits: Vec::new(),
                warnings: Vec::new(),
                batch,
            },
            any_truncated,
            index_state,
        ));
    }

    // Single-target mode: retains exact fail-closed behavior.
    let raw_target = params.target.trim();
    if raw_target.is_empty() {
        return Err(ToolError::InvalidArgument(
            "inspect `target` must not be empty".to_string(),
        ));
    }
    let budget_limit = params.budget_tokens.unwrap_or(DEFAULT_BUDGET_TOKENS);
    let (mut data, truncated, _used) = inspect_single_target(
        store,
        scope,
        worktree_dir,
        &intel_cfg,
        plugin_runner,
        params,
        raw_target,
        budget_limit,
        false,
    )?;
    data.target = params.target.clone();
    Ok(ToolOutcome::ok(data, truncated, index_state))
}

#[allow(clippy::too_many_arguments)]
fn inspect_single_target(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    worktree_dir: &Path,
    intel_cfg: &IntelConfig,
    plugin_runner: &PluginRunner,
    params: &InspectParams,
    raw_target: &str,
    budget_limit: u32,
    is_batch: bool,
) -> Result<(InspectResult, bool, u32), ToolError> {
    // 2. Resolve target to file path and symbols.
    let ResolvedTarget {
        path: resolved_path,
        file_symbols,
        focused_symbols,
    } = resolve_target(store, scope, worktree_dir, raw_target)?;

    let mut warnings: Vec<String> = Vec::new();
    let mut gaps = Gaps::default();
    let mut capped = false;

    // 3. Determine selected symbols based on operation.
    let selected_symbols: Vec<SymbolRecord> = match params.operation {
        InspectOperation::Symbol => {
            if let Some(ref names) = params.names {
                if names.is_empty() {
                    focused_symbols.clone()
                } else {
                    let mut matched = Vec::new();
                    let mut seen_ids = HashSet::new();
                    for wanted in names {
                        let w = wanted.trim();
                        if w.is_empty() {
                            continue;
                        }
                        let mut found_any = false;
                        for sym in &file_symbols {
                            if sym.name == w || sym.qualified_name == w || sym.id == w {
                                if seen_ids.insert(sym.id.clone()) {
                                    matched.push(sym.clone());
                                }
                                found_any = true;
                            }
                        }
                        if !found_any {
                            // The name can belong to a symbol of another file.
                            let elsewhere = store.symbols_named(scope, w)?;
                            found_any = !elsewhere.is_empty();
                            if elsewhere.len() > MAX_SAME_NAME_SYMBOLS {
                                capped = true;
                                warnings.push(format!(
                                    "`{w}` has {} definitions in other files; the first {MAX_SAME_NAME_SYMBOLS} are listed",
                                    elsewhere.len()
                                ));
                            }
                            for sym in elsewhere.into_iter().take(MAX_SAME_NAME_SYMBOLS) {
                                if seen_ids.insert(sym.id.clone()) {
                                    matched.push(sym);
                                }
                            }
                        }
                        if !found_any {
                            warnings.push(format!("requested symbol `{w}` not found"));
                        }
                    }
                    matched
                }
            } else {
                focused_symbols.clone()
            }
        }
        InspectOperation::Target | InspectOperation::Outline => focused_symbols.clone(),
    };

    if matches!(params.operation, InspectOperation::Symbol)
        && selected_symbols.is_empty()
        && params.names.as_ref().is_some_and(|n| !n.is_empty())
    {
        return Err(ToolError::NotFound(format!(
            "none of the requested symbols were found for target `{raw_target}`"
        )));
    }

    let include_slices = params
        .include_slices
        .unwrap_or(matches!(params.operation, InspectOperation::Symbol));

    let mut result = InspectResult {
        target: if is_batch && matches!(params.operation, InspectOperation::Outline) {
            String::new()
        } else {
            raw_target.to_string()
        },
        operation: params.operation,
        resolved_path: resolved_path.clone(),
        warnings: Vec::new(),
        slices: Vec::new(),
        symbols: Vec::new(),
        callers: CallerGroups::default(),
        callees: Vec::new(),
        tests: Vec::new(),
        covers_ids: Vec::new(),
        verifies_ids: Vec::new(),
        test_command: None,
        recent_commits: Vec::new(),
        batch: Vec::new(),
    };

    // The source is what most readers came for, so it is read before the deadline can pass.
    if include_slices {
        let mut reading = TokenBudget::new(budget_limit);
        for sym in &selected_symbols {
            match read_redacted_slice(
                store,
                scope,
                &sym.file,
                sym.start_line,
                sym.end_line,
                Some(sym.qualified_name.clone()),
            ) {
                Ok(slice) => {
                    reading.charge(json_tokens(&slice));
                    result.slices.push(slice);
                }
                Err(e) => warnings.push(format!(
                    "failed to read slice for `{}` ({}:{}-{}): {e}",
                    sym.qualified_name, sym.file, sym.start_line, sym.end_line
                )),
            }
            if reading.is_exhausted() {
                break;
            }
        }
    }

    // 4. An outline is the compact symbols, their citations and optional slices.
    if matches!(params.operation, InspectOperation::Outline) {
        (result.covers_ids, result.verifies_ids) = collect_target_citations(
            store,
            scope,
            worktree_dir,
            resolved_path.as_deref(),
            &selected_symbols,
            intel_cfg,
            &mut gaps,
        )?;
        result.symbols = selected_symbols
            .iter()
            .map(|sym| compact_outline_symbol(sym, resolved_path.as_deref(), is_batch))
            .collect();
        return Ok(fit_reply(result, warnings, &gaps, budget_limit, is_batch));
    }

    // 5. Collect callers, callees, and optional `edges` plugin edges.
    let target_keys = collect_lookup_keys(resolved_path.as_deref(), &selected_symbols);
    let mut raw_callers = Vec::new();
    let mut raw_callees = Vec::new();
    for key in &target_keys {
        raw_callers.extend(gaps.or_gap("callers", store.edges_to(scope, key))?);
        raw_callees.extend(gaps.or_gap("callees", store.edges_from(scope, key))?);
    }

    if let Some(ref edges_argv) = intel_cfg.plugins.edges {
        let changed = resolved_path
            .as_ref()
            .map(|p| vec![p.clone()])
            .unwrap_or_default();
        let plugin_in = EdgesPluginInput {
            worktree_dir: scope.worktree_dir.clone(),
            changed_files: changed,
            mode: PluginMode::Delta,
        };
        match plugin_runner.run_edges(worktree_dir, edges_argv, &plugin_in) {
            Ok(res) => {
                for edge in res.value {
                    if target_keys.contains(&edge.dst)
                        || resolved_path.as_deref() == Some(edge.dst.as_str())
                    {
                        raw_callers.push(edge);
                    } else if target_keys.contains(&edge.src)
                        || resolved_path.as_deref() == Some(edge.file.as_str())
                    {
                        raw_callees.push(edge);
                    }
                }
            }
            Err(e) => {
                warnings.push(format!("edges plugin warning: {e}"));
            }
        }
    }

    raw_callers = dedup_edges(raw_callers);
    raw_callees = dedup_edges(raw_callees);

    // Filter out pure citation edges from call/dependency groups (they are surfaced in covers/verifies).
    let (citation_edges, dep_callers): (Vec<_>, Vec<_>) = raw_callers
        .into_iter()
        .partition(|e| e.kind == edge_kind::COVERS || e.kind == edge_kind::VERIFIES);
    let (out_citation_edges, dep_callees): (Vec<_>, Vec<_>) = raw_callees
        .into_iter()
        .partition(|e| e.kind == edge_kind::COVERS || e.kind == edge_kind::VERIFIES);
    // An import statement calls nothing.
    result.callees = dep_callees
        .into_iter()
        .filter(|e| e.kind != edge_kind::IMPORTS)
        .collect();

    // 6. Split callers into `same_pkg`, `cross_tree`, `mesh_or_contract`, and `test`,
    //    populating `unresolved_name_matches`, `same_name_definitions`, and `caller_note`.
    let target_pkg_key = resolved_path
        .as_deref()
        .map(|p| package_group_key(p, &intel_cfg.unit_globs))
        .unwrap_or_default();
    let mut sym_test_cache: HashMap<String, bool> = HashMap::new();
    result.callers = group_callers(
        store,
        scope,
        &dep_callers,
        &selected_symbols,
        &target_pkg_key,
        intel_cfg,
        &mut sym_test_cache,
        &mut gaps,
    )?;

    // 7. Transitive test + test-helper/fixture closure.
    let (tests, closure_capped) = build_test_closure(
        store,
        scope,
        &result.callers.test,
        resolved_path.as_deref(),
        &mut sym_test_cache,
        &mut gaps,
    )?;
    result.tests = tests;
    if closure_capped {
        capped = true;
        warnings.push(format!(
            "`tests` stopped at {MAX_TEST_CLOSURE_ITEMS} entries, nearest first; more exist"
        ));
    }

    // 8. `covers:` / `verifies:` IDs from edges + live worktree content.
    let (covers, verifies) = collect_target_citations(
        store,
        scope,
        worktree_dir,
        resolved_path.as_deref(),
        &selected_symbols,
        intel_cfg,
        &mut gaps,
    )?;
    let mut covers_set: BTreeSet<String> = covers.into_iter().collect();
    let mut verifies_set: BTreeSet<String> = verifies.into_iter().collect();
    for e in citation_edges.iter().chain(out_citation_edges.iter()) {
        if e.kind == edge_kind::COVERS {
            covers_set.insert(e.dst.clone());
        } else if e.kind == edge_kind::VERIFIES {
            verifies_set.insert(e.dst.clone());
        }
    }
    result.covers_ids = covers_set.into_iter().collect();
    result.verifies_ids = verifies_set.into_iter().collect();

    // 9. Suggested minimal local test command.
    result.test_command = suggest_test_command(
        resolved_path.as_deref(),
        &selected_symbols,
        &result.tests,
        &result.callers.test,
        result.callers.same_name_definitions,
        &mut warnings,
    );

    // 10. The last commits that touch the target, only when asked for.
    if params.include_commits.unwrap_or(false) {
        result.recent_commits = gaps.or_gap(
            "recent commits",
            store.recent_commits(scope, resolved_path.as_deref(), MAX_RECENT_COMMITS),
        )?;
        if result.recent_commits.is_empty() {
            result.recent_commits = git_recent_commits(
                worktree_dir,
                resolved_path.as_deref(),
                None,
                MAX_RECENT_COMMITS,
            );
        }
        result.recent_commits.truncate(MAX_RECENT_COMMITS);
    }

    result.symbols = selected_symbols
        .iter()
        .map(|sym| {
            let mut clean = redact_symbol_record(sym);
            clean.blob_sha = None;
            clean
        })
        .collect();
    let (data, truncated, used) = fit_reply(result, warnings, &gaps, budget_limit, is_batch);
    Ok((data, truncated || capped, used))
}

/// The parts of an answer that the request deadline cut short.
#[derive(Default)]
struct Gaps(BTreeSet<&'static str>);

impl Gaps {
    /// Turns a passed deadline into a gap in `part`; every other error stays an error.
    fn or_gap<T: Default>(
        &mut self,
        part: &'static str,
        found: Result<T, StoreError>,
    ) -> Result<T, StoreError> {
        if matches!(found, Err(StoreError::DeadlineExceeded)) {
            self.0.insert(part);
            return Ok(T::default());
        }
        found
    }
}

/// Fits `out` into the budget. Every part is charged what it costs on the wire, in this order:
/// source, resolved edges, tests, citations, name-only edges, commits. covers: AIRA-429
fn fit_reply(
    mut out: InspectResult,
    mut warnings: Vec<String>,
    gaps: &Gaps,
    budget_limit: u32,
    is_batch: bool,
) -> (InspectResult, bool, u32) {
    let mut budget = TokenBudget::new(budget_limit);
    budget.charge(if is_batch {
        BATCH_ITEM_OVERHEAD_TOKENS
    } else {
        REPLY_OVERHEAD_TOKENS
    });
    budget.charge(RESULT_FIELDS_TOKENS);
    for part in [
        json_tokens(&out.target),
        json_tokens(&out.resolved_path),
        json_tokens(&out.test_command),
        json_tokens(&out.callers.caller_note),
    ] {
        budget.charge(part);
    }

    // What is missing is always said, whatever the budget.
    if !gaps.0.is_empty() {
        let parts: Vec<&str> = gaps.0.iter().copied().collect();
        let missing = format!(
            "the request deadline passed; missing or incomplete: {}",
            parts.join(", ")
        );
        budget.charge(json_tokens(&missing));
        out.warnings.push(missing);
    }
    let mut cut = budget.fit(&mut warnings);
    out.warnings.append(&mut warnings);

    // The symbol records of a large file must leave room for what was asked about them.
    let symbols_only = matches!(out.operation, InspectOperation::Outline) && out.slices.is_empty();
    let share = if symbols_only { 1 } else { 2 };
    let mut head = TokenBudget::new(budget.remaining() / share);
    let mut later_symbols = out.symbols.split_off(head.fit_count(&out.symbols));
    budget.charge(head.used());

    for slice in std::mem::take(&mut out.slices) {
        let (fitted, was_cut) = budget.fit_slice(slice);
        out.slices.extend(fitted);
        if was_cut {
            cut = true;
            break;
        }
    }

    // `Vec::partition` keeps the order, so the edges that only share a name come last.
    let mut by_name = Vec::new();
    for group in [
        &mut out.callers.same_pkg,
        &mut out.callers.cross_tree,
        &mut out.callers.mesh_or_contract,
        &mut out.callees,
        &mut out.callers.test,
    ] {
        let (mut resolved, guessed): (Vec<_>, Vec<_>) = std::mem::take(group)
            .into_iter()
            .partition(|e| e.confidence != EdgeConfidence::Name);
        cut |= budget.fit(&mut resolved);
        *group = resolved;
        by_name.push((group, guessed));
    }
    cut |= budget.fit(&mut out.tests);
    cut |= budget.fit(&mut out.covers_ids);
    cut |= budget.fit(&mut out.verifies_ids);
    for (group, mut guessed) in by_name {
        cut |= budget.fit(&mut guessed);
        group.append(&mut guessed);
    }
    cut |= budget.fit(&mut later_symbols);
    out.symbols.append(&mut later_symbols);
    cut |= budget.fit(&mut out.recent_commits);

    if cut {
        out.warnings.push(if is_batch {
            "truncated to fit budget_tokens".to_string()
        } else {
            format!(
                "output truncated to fit budget_tokens={}; ask for fewer names or raise it (maximum {MAX_BUDGET_TOKENS})",
                budget.limit()
            )
        });
    }
    (out, cut || !gaps.0.is_empty(), budget.used())
}

struct ResolvedTarget {
    path: Option<String>,
    file_symbols: Vec<SymbolRecord>,
    focused_symbols: Vec<SymbolRecord>,
}

fn resolve_target(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    worktree_dir: &Path,
    raw_target: &str,
) -> Result<ResolvedTarget, ToolError> {
    let trimmed_target = raw_target.trim();
    let wt_canon = std::fs::canonicalize(worktree_dir).ok();
    if let Some((file_part, _)) = trimmed_target.split_once("::") {
        if is_denied_secret_path_in_worktree(
            worktree_dir,
            wt_canon.as_deref(),
            Path::new(file_part),
        ) {
            return Err(ToolError::InvalidArgument(format!(
                "refusing to inspect sensitive secret/key file `{file_part}`"
            )));
        }
        if file_part.starts_with('/')
            || file_part.contains("..")
            || looks_like_file_path(file_part)
            || worktree_dir
                .join(normalize_rel_path(worktree_dir, file_part))
                .symlink_metadata()
                .is_ok()
        {
            let _ = resolve_worktree_path(worktree_dir, file_part)?;
        }
    } else if is_denied_secret_path_in_worktree(
        worktree_dir,
        wt_canon.as_deref(),
        Path::new(trimmed_target),
    ) {
        return Err(ToolError::InvalidArgument(format!(
            "refusing to inspect sensitive secret/key file `{raw_target}`"
        )));
    }

    let norm = normalize_rel_path(worktree_dir, raw_target);
    let is_path_shaped = !trimmed_target.contains("::")
        && (trimmed_target.starts_with('/')
            || trimmed_target.contains("..")
            || looks_like_file_path(trimmed_target)
            || worktree_dir.join(&norm).symlink_metadata().is_ok());

    let validated_disk_path = if is_path_shaped {
        Some(resolve_worktree_path(worktree_dir, raw_target)?)
    } else {
        None
    };

    // Case A: target is a known indexed file path.
    let syms_in_file = store.symbols_in_file(scope, &norm)?;
    if !syms_in_file.is_empty() {
        return Ok(ResolvedTarget {
            path: Some(norm),
            file_symbols: syms_in_file.clone(),
            focused_symbols: syms_in_file,
        });
    }

    // Case B: target is an existing file on disk in the worktree (even if 0 symbols).
    let disk_candidate = match validated_disk_path {
        Some(p) => Some(p),
        None => resolve_worktree_path(worktree_dir, raw_target).ok(),
    };
    if let Some(full_path) = disk_candidate {
        if full_path.is_file() {
            return Ok(ResolvedTarget {
                path: Some(norm),
                file_symbols: Vec::new(),
                focused_symbols: Vec::new(),
            });
        }
    }

    // Case C: `file.py::SymbolName` syntax.
    if let Some((file_part, sym_part)) = raw_target.split_once("::") {
        let file_norm = normalize_rel_path(worktree_dir, file_part);
        let file_syms = store.symbols_in_file(scope, &file_norm)?;
        if !file_syms.is_empty() {
            let matching: Vec<SymbolRecord> = file_syms
                .iter()
                .filter(|s| {
                    s.name == sym_part
                        || s.qualified_name == raw_target
                        || crate::util::qualified_name_matches_suffix(&s.qualified_name, sym_part)
                })
                .cloned()
                .collect();
            if !matching.is_empty() {
                return Ok(ResolvedTarget {
                    path: Some(file_norm),
                    file_symbols: file_syms,
                    focused_symbols: matching,
                });
            }
        }
        // Fail closed when the path side looks like a file path (e.g. deleted in worktree).
        if looks_like_file_path(file_part) {
            return Err(ToolError::NotFound(format!(
                "target `{raw_target}` not found in worktree or index"
            )));
        }
    }

    // Fail closed if target looks like a file path (e.g. deleted in worktree overlay)
    // instead of falling through to fuzzy FTS symbol search on another file.
    if looks_like_file_path(raw_target) {
        return Err(ToolError::NotFound(format!(
            "file `{raw_target}` not found in worktree"
        )));
    }

    // Case D: symbol name / qualified name search via `find_symbols`.
    let found = store.find_symbols(scope, raw_target, 32)?;
    if !found.is_empty() {
        // Prefer exact matches on id / qualified_name / name.
        let exact: Vec<SymbolRecord> = found
            .iter()
            .filter(|s| {
                s.id == raw_target || s.qualified_name == raw_target || s.name == raw_target
            })
            .cloned()
            .collect();
        let chosen = if !exact.is_empty() { exact } else { found };
        let resolved_file = chosen.first().map(|s| s.file.clone());
        let file_syms = if let Some(ref f) = resolved_file {
            let fs = store.symbols_in_file(scope, f)?;
            if fs.is_empty() {
                chosen.clone()
            } else {
                fs
            }
        } else {
            chosen.clone()
        };
        return Ok(ResolvedTarget {
            path: resolved_file,
            file_symbols: file_syms,
            focused_symbols: chosen,
        });
    }

    Err(ToolError::NotFound(format!(
        "target `{raw_target}` not found in worktree or index"
    )))
}

fn looks_like_file_path(raw: &str) -> bool {
    let trimmed = raw.trim();
    if trimmed.is_empty() || trimmed.contains("::") {
        return false;
    }
    if trimmed.contains('/') || trimmed.contains('\\') {
        return true;
    }
    let lower = trimmed.to_ascii_lowercase();
    const KNOWN_EXTS: &[&str] = &[
        ".py",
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
    ];
    KNOWN_EXTS.iter().any(|ext| lower.ends_with(ext))
}

fn collect_lookup_keys(resolved_path: Option<&str>, symbols: &[SymbolRecord]) -> BTreeSet<String> {
    let mut keys = BTreeSet::new();
    if let Some(p) = resolved_path {
        keys.insert(p.to_string());
    }
    for sym in symbols {
        keys.insert(sym.id.clone());
        keys.insert(sym.qualified_name.clone());
        keys.insert(sym.file.clone());
    }
    keys
}

fn edge_confidence_rank(c: EdgeConfidence) -> u8 {
    match c {
        EdgeConfidence::Scip => 3,
        EdgeConfidence::Plugin => 2,
        EdgeConfidence::Ast => 1,
        EdgeConfidence::Name => 0,
    }
}

fn dedup_edges(edges: Vec<EdgeRecord>) -> Vec<EdgeRecord> {
    let mut index_by_key: HashMap<(String, String, String, String, u32), usize> = HashMap::new();
    let mut out: Vec<EdgeRecord> = Vec::new();
    for e in edges {
        let key = (
            e.src.clone(),
            e.dst.clone(),
            e.kind.clone(),
            e.file.clone(),
            e.line,
        );
        if let Some(&idx) = index_by_key.get(&key) {
            if edge_confidence_rank(e.confidence) > edge_confidence_rank(out[idx].confidence) {
                out[idx] = e;
            }
        } else {
            index_by_key.insert(key, out.len());
            out.push(e);
        }
    }
    // Preserve highest-confidence edges first (`Scip > Plugin > Ast > Name`), then file/line
    // so real callers are never crowded out by alphabetical `Name` coincidences!
    out.sort_by(|a, b| {
        edge_confidence_rank(b.confidence)
            .cmp(&edge_confidence_rank(a.confidence))
            .then_with(|| a.file.cmp(&b.file))
            .then_with(|| a.line.cmp(&b.line))
            .then_with(|| a.src.cmp(&b.src))
            .then_with(|| a.dst.cmp(&b.dst))
            .then_with(|| a.kind.cmp(&b.kind))
    });
    out
}

fn is_mesh_or_contract_edge(edge: &EdgeRecord) -> bool {
    let k = edge.kind.to_ascii_lowercase();
    k == edge_kind::MESH_CALLS
        || k == edge_kind::CONTRACT_BINDS
        || k.contains("mesh")
        || k.contains("contract")
        || k.contains("rpc")
        || k.contains("topic")
        || k.contains("event")
        || (edge.confidence == EdgeConfidence::Plugin
            && !matches!(
                k.as_str(),
                edge_kind::CALLS
                    | edge_kind::IMPORTS
                    | edge_kind::INHERITS
                    | edge_kind::IMPLEMENTS
                    | edge_kind::REFERENCES
                    | edge_kind::TESTS
            ))
}

fn is_test_caller(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    edge: &EdgeRecord,
    sym_test_cache: &mut HashMap<String, bool>,
) -> Result<bool, StoreError> {
    if edge.kind == edge_kind::TESTS || is_test_path(&edge.file) {
        return Ok(true);
    }
    if let Some(&cached) = sym_test_cache.get(&edge.src) {
        return Ok(cached);
    }
    let named = store.symbols_named(scope, &edge.src)?;
    let is_test = named.iter().any(|s| s.is_test);
    sym_test_cache.insert(edge.src.clone(), is_test);
    Ok(is_test)
}

#[allow(clippy::too_many_arguments)]
fn group_callers(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    edges: &[EdgeRecord],
    selected_symbols: &[SymbolRecord],
    target_pkg_key: &str,
    cfg: &IntelConfig,
    sym_test_cache: &mut HashMap<String, bool>,
    gaps: &mut Gaps,
) -> Result<CallerGroups, StoreError> {
    let mut groups = CallerGroups::default();
    let mut name_only_count = 0usize;

    for edge in edges {
        if edge.confidence == EdgeConfidence::Name {
            name_only_count += 1;
        }
        if is_mesh_or_contract_edge(edge) {
            groups.mesh_or_contract.push(edge.clone());
            continue;
        }
        let is_test = is_test_caller(store, scope, edge, sym_test_cache).map(Some);
        let Some(is_test) = gaps.or_gap("callers", is_test)? else {
            continue;
        };
        if is_test {
            groups.test.push(edge.clone());
        } else {
            let caller_pkg = package_group_key(&edge.file, &cfg.unit_globs);
            if !target_pkg_key.is_empty() && caller_pkg == target_pkg_key {
                groups.same_pkg.push(edge.clone());
            } else {
                groups.cross_tree.push(edge.clone());
            }
        }
    }

    groups.unresolved_name_matches = name_only_count;
    if name_only_count > 0 {
        let mut bare_names = BTreeSet::new();
        for edge in edges {
            if edge.confidence == EdgeConfidence::Name {
                let short = edge
                    .dst
                    .rsplit(['.', ':'])
                    .next()
                    .unwrap_or(&edge.dst)
                    .trim()
                    .trim_end_matches('!');
                let short = short.split('<').next().unwrap_or(short).trim();
                if !short.is_empty() {
                    bare_names.insert(short.to_string());
                }
            }
        }

        let mut homonym_defs_total = 0usize;
        for bare in &bare_names {
            let count_for_name = gaps.or_gap(
                "same-name definitions",
                store.count_same_name_definitions(scope, bare),
            )?;
            if count_for_name > 1 {
                homonym_defs_total += count_for_name;
            }
        }
        groups.same_name_definitions = homonym_defs_total;

        let total = edges.len();
        let note = if groups.same_name_definitions > 1 {
            format!(
                "{name_only_count} of {total} caller(s) matched by trailing identifier name (`confidence: \"name\"`, not exact import/AST resolution); {} definitions share bare name(s) in this repo — verify receiver/package qualifier",
                groups.same_name_definitions
            )
        } else {
            format!(
                "{name_only_count} of {total} caller(s) matched by trailing identifier name (`confidence: \"name\"`) rather than exact import/AST resolution — verify receiver/package qualifier"
            )
        };
        groups.caller_note = Some(note);
    }

    let is_non_callable_symbol = !selected_symbols.is_empty()
        && selected_symbols.iter().all(|s| {
            matches!(
                s.kind,
                SymbolKind::Const
                    | SymbolKind::Var
                    | SymbolKind::TypeAlias
                    | SymbolKind::Struct
                    | SymbolKind::Enum
                    | SymbolKind::Trait
                    | SymbolKind::Interface
            )
        });
    const NON_CALL_CAVEAT: &str = "call-graph edges index function/method call sites and imports only (constants, types, and function-value references require `git grep`)";
    if edges.is_empty() && !gaps.0.contains("callers") {
        groups.caller_note = Some(format!("0 call-graph edges found; {NON_CALL_CAVEAT}"));
    } else if is_non_callable_symbol {
        match groups.caller_note {
            Some(ref mut existing) => {
                existing.push_str("; ");
                existing.push_str(NON_CALL_CAVEAT);
            }
            None => {
                groups.caller_note = Some(NON_CALL_CAVEAT.to_string());
            }
        }
    }

    Ok(groups)
}

/// Build transitive test + test-helper/fixture closure up to `MAX_TEST_CLOSURE_HOPS`. The flag
/// says that it stopped at `MAX_TEST_CLOSURE_ITEMS`.
fn build_test_closure(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    direct_test_edges: &[EdgeRecord],
    resolved_path: Option<&str>,
    sym_test_cache: &mut HashMap<String, bool>,
    gaps: &mut Gaps,
) -> Result<(Vec<TestCoverageItem>, bool), StoreError> {
    // Map (path, symbol) -> (kind, min_distance)
    let mut discovered: BTreeMap<(String, Option<String>), (TestCoverageKind, u8)> =
        BTreeMap::new();
    let mut queue: VecDeque<(String, Option<String>, TestCoverageKind, u8)> = VecDeque::new();
    let mut visited_nodes: HashSet<(String, u8)> = HashSet::new();

    for edge in direct_test_edges {
        let sym_opt = if edge.src.is_empty() || edge.src == edge.file {
            None
        } else {
            Some(edge.src.clone())
        };
        let kind = classify_test_kind(&edge.file, sym_opt.as_deref());
        record_test_item(
            &mut discovered,
            &mut queue,
            edge.file.clone(),
            sym_opt,
            kind,
            1,
        );
    }

    // If the inspected target itself is a test helper/fixture, seed from it so tests calling it are found.
    if let Some(rp) = resolved_path {
        if is_test_path(rp) {
            let kind = classify_test_kind(rp, None);
            if kind != TestCoverageKind::Test {
                queue.push_back((rp.to_string(), None, kind, 0));
            }
        }
    }

    // The walk goes outwards, so what it does not reach is farther than what it found.
    while let Some((path, sym, kind, dist)) = queue.pop_front() {
        if discovered.len() > MAX_TEST_CLOSURE_ITEMS {
            break;
        }
        if dist >= MAX_TEST_CLOSURE_HOPS {
            continue;
        }
        let next_dist = dist + 1;

        // 1. If this item is a Helper or Fixture, follow incoming edges (`edges_to`) to find
        //    the Tests (or outer helpers) that use it.
        if matches!(kind, TestCoverageKind::Helper | TestCoverageKind::Fixture) {
            let mut lookup_keys = vec![path.clone()];
            if let Some(ref s) = sym {
                lookup_keys.push(s.clone());
            }
            for key in lookup_keys {
                if !visited_nodes.insert((format!("in:{key}"), next_dist)) {
                    continue;
                }
                for e in gaps.or_gap("tests", store.edges_to(scope, &key))? {
                    let is_test = is_test_caller(store, scope, &e, sym_test_cache);
                    if !gaps.or_gap("tests", is_test)? {
                        continue;
                    }
                    let caller_sym = if e.src.is_empty() || e.src == e.file {
                        None
                    } else {
                        Some(e.src.clone())
                    };
                    let caller_kind = classify_test_kind(&e.file, caller_sym.as_deref());
                    record_test_item(
                        &mut discovered,
                        &mut queue,
                        e.file,
                        caller_sym,
                        caller_kind,
                        next_dist,
                    );
                }
            }
        }

        // 2. If this item is a Test, follow outgoing edges (`edges_from`) to include any
        //    test Helpers/Fixtures it relies on.
        if kind == TestCoverageKind::Test {
            let mut lookup_keys = vec![path.clone()];
            if let Some(ref s) = sym {
                lookup_keys.push(s.clone());
            }
            for key in lookup_keys {
                if !visited_nodes.insert((format!("out:{key}"), next_dist)) {
                    continue;
                }
                for e in gaps.or_gap("tests", store.edges_from(scope, &key))? {
                    let named = test_file_named_by(store, scope, &e.dst);
                    let Some(dp) = gaps.or_gap("tests", named)?.filter(|dp| *dp != path) else {
                        continue;
                    };
                    let dst_sym = (e.dst != dp).then(|| e.dst.clone());
                    let dst_kind = classify_test_kind(&dp, dst_sym.as_deref());
                    if dst_kind != TestCoverageKind::Test {
                        record_test_item(
                            &mut discovered,
                            &mut queue,
                            dp,
                            dst_sym,
                            dst_kind,
                            next_dist,
                        );
                    }
                }
            }
        }
    }

    let mut items: Vec<TestCoverageItem> = discovered
        .into_iter()
        .map(|((path, symbol), (kind, distance))| TestCoverageItem {
            path,
            symbol,
            kind,
            distance,
        })
        .collect();
    items.sort_by(|a, b| {
        a.distance
            .cmp(&b.distance)
            .then_with(|| test_kind_rank(a.kind).cmp(&test_kind_rank(b.kind)))
            .then_with(|| a.path.cmp(&b.path))
            .then_with(|| a.symbol.cmp(&b.symbol))
    });
    let capped = items.len() > MAX_TEST_CLOSURE_ITEMS;
    items.truncate(MAX_TEST_CLOSURE_ITEMS);
    Ok((items, capped))
}

fn record_test_item(
    discovered: &mut BTreeMap<(String, Option<String>), (TestCoverageKind, u8)>,
    queue: &mut VecDeque<(String, Option<String>, TestCoverageKind, u8)>,
    path: String,
    symbol: Option<String>,
    kind: TestCoverageKind,
    distance: u8,
) {
    let key = (path.clone(), symbol.clone());
    match discovered.get_mut(&key) {
        Some((_, existing_dist)) if *existing_dist <= distance => {}
        Some((existing_kind, existing_dist)) => {
            *existing_kind = kind;
            *existing_dist = distance;
            queue.push_back((path, symbol, kind, distance));
        }
        None => {
            discovered.insert(key, (kind, distance));
            queue.push_back((path, symbol, kind, distance));
        }
    }
}

fn test_kind_rank(kind: TestCoverageKind) -> u8 {
    match kind {
        TestCoverageKind::Test => 0,
        TestCoverageKind::Fixture => 1,
        TestCoverageKind::Helper => 2,
    }
}

/// The test file in `dst`, if `dst` is `<file>` or `<file>::<symbol>` for a file of the index.
/// The destination of an unresolved call is its expression text, which can look like a path.
fn test_file_named_by(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    dst: &str,
) -> Result<Option<String>, StoreError> {
    let file = dst.split_once("::").map_or(dst, |(file, _)| file);
    let known = is_test_path(file) && store.is_indexed_file(scope, file)?;
    Ok(known.then(|| file.to_string()))
}

fn collect_target_citations(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    worktree_dir: &Path,
    resolved_path: Option<&str>,
    symbols: &[SymbolRecord],
    cfg: &IntelConfig,
    gaps: &mut Gaps,
) -> Result<(Vec<String>, Vec<String>), StoreError> {
    let mut covers = BTreeSet::new();
    let mut verifies = BTreeSet::new();

    if let Some(rp) = resolved_path {
        if let Ok(full) = resolve_worktree_path(worktree_dir, rp) {
            if let Ok(text) = std::fs::read_to_string(&full) {
                let (c, v) = extract_citation_id_sets(&text, cfg);
                covers.extend(c);
                verifies.extend(v);
            }
        }
    }
    let keys = resolved_path.into_iter().chain(
        symbols
            .iter()
            .flat_map(|sym| [sym.id.as_str(), sym.qualified_name.as_str()]),
    );
    for key in keys {
        for e in gaps.or_gap("citations", store.edges_from(scope, key))? {
            if e.kind == edge_kind::COVERS {
                covers.insert(e.dst);
            } else if e.kind == edge_kind::VERIFIES {
                verifies.insert(e.dst);
            }
        }
    }

    Ok((covers.into_iter().collect(), verifies.into_iter().collect()))
}

fn format_go_pkg_spec(path: &str) -> Option<String> {
    let norm = path.replace('\\', "/");
    let parent = Path::new(&norm)
        .parent()
        .map(|p| p.to_string_lossy().into_owned())
        .unwrap_or_default();
    let trimmed = parent.trim_matches('/').trim_start_matches("./");
    if trimmed.is_empty() || trimmed == "." {
        Some(".".to_string())
    } else {
        Some(format!("./{trimmed}"))
    }
}

#[allow(clippy::too_many_arguments)]
fn suggest_test_command(
    resolved_path: Option<&str>,
    symbols: &[SymbolRecord],
    tests: &[TestCoverageItem],
    direct_test_edges: &[EdgeRecord],
    same_name_definitions: usize,
    warnings: &mut Vec<String>,
) -> Option<String> {
    let lang = symbols
        .first()
        .map(|s| s.language.to_ascii_lowercase())
        .or_else(|| {
            resolved_path.and_then(|p| {
                let ext = Path::new(p).extension()?.to_str()?.to_ascii_lowercase();
                Some(match ext.as_str() {
                    "py" => "python".to_string(),
                    "rs" => "rust".to_string(),
                    "go" => "go".to_string(),
                    "js" | "mjs" | "cjs" => "javascript".to_string(),
                    "ts" | "tsx" => "typescript".to_string(),
                    _ => ext,
                })
            })
        })?;

    let mut test_files: Vec<String> = tests
        .iter()
        .filter(|t| t.kind == TestCoverageKind::Test)
        .map(|t| t.path.clone())
        .collect();
    test_files.sort();
    test_files.dedup();
    test_files.truncate(5);

    if test_files.is_empty() {
        if let Some(rp) = resolved_path {
            if is_test_path(rp) {
                test_files.push(rp.to_string());
            }
        }
    }

    match lang.as_str() {
        "python" | "py" => {
            if !test_files.is_empty() {
                Some(format!("pytest {}", test_files.join(" ")))
            } else {
                resolved_path.map(|rp| {
                    let parent = Path::new(rp)
                        .parent()
                        .map(|p| p.to_string_lossy().into_owned())
                        .unwrap_or_default();
                    if parent.is_empty() {
                        "pytest".to_string()
                    } else {
                        format!("pytest {parent}")
                    }
                })
            }
        }
        "rust" | "rs" => {
            if let Some(first_test) = tests.iter().find(|t| t.kind == TestCoverageKind::Test) {
                if let Some(ref sym) = first_test.symbol {
                    let short = sym.rsplit("::").next().unwrap_or(sym);
                    return Some(format!("cargo test {short}"));
                }
            }
            if let Some(sym) = symbols.iter().find(|s| s.is_test) {
                return Some(format!("cargo test {}", sym.name));
            }
            if let Some(rp) = resolved_path {
                // Infer crate name if path is `crates/<crate>/...`
                let parts: Vec<&str> = rp.split('/').collect();
                if let Some(idx) = parts.iter().position(|&p| p == "crates") {
                    if let Some(crate_name) = parts.get(idx + 1) {
                        return Some(format!("cargo test -p {crate_name}"));
                    }
                }
            }
            Some("cargo test".to_string())
        }
        "go" => {
            let mut ordered_pkgs: Vec<String> = Vec::new();
            let mut seen_pkgs: HashSet<String> = HashSet::new();

            // 1. Always put the defining package first so local unit tests are never skipped!
            if let Some(def_pkg) = resolved_path.and_then(format_go_pkg_spec) {
                let spec = if def_pkg == "." {
                    "./...".to_string()
                } else {
                    def_pkg
                };
                if seen_pkgs.insert(spec.clone()) {
                    ordered_pkgs.push(spec);
                }
            }

            // 2. Add distinct Go packages of resolved (`Scip | Plugin | Ast`) test callers,
            //    falling back to `tests` closure only when no resolved edges exist AND the
            //    target name is unique (`same_name_definitions <= 1`, never homonyms like `Remove`/`Close`).
            let mut caller_pkgs: BTreeSet<String> = BTreeSet::new();
            let mut has_resolved_test_edge = false;
            for edge in direct_test_edges {
                if edge.confidence != EdgeConfidence::Name {
                    has_resolved_test_edge = true;
                    if let Some(spec) = format_go_pkg_spec(&edge.file) {
                        if spec != "." {
                            caller_pkgs.insert(spec);
                        }
                    }
                }
            }
            if !has_resolved_test_edge && same_name_definitions <= 1 {
                for item in tests.iter().filter(|t| t.kind == TestCoverageKind::Test) {
                    if let Some(spec) = format_go_pkg_spec(&item.path) {
                        if spec != "." {
                            caller_pkgs.insert(spec);
                        }
                    }
                }
            }

            for pkg in caller_pkgs {
                if !ordered_pkgs.iter().any(|p| p == "./...") && seen_pkgs.insert(pkg.clone()) {
                    ordered_pkgs.push(pkg);
                }
            }

            if ordered_pkgs.is_empty() {
                ordered_pkgs.push("./...".to_string());
            }

            let total_pkgs = ordered_pkgs.len();
            if total_pkgs > MAX_GO_TEST_PACKAGES {
                ordered_pkgs.truncate(MAX_GO_TEST_PACKAGES);
                warnings.push(format!(
                    "test_command capped at {MAX_GO_TEST_PACKAGES} of {total_pkgs} Go packages"
                ));
            }

            if ordered_pkgs.len() == 1 {
                if let Some(sym) = symbols.iter().find(|s| s.is_test) {
                    return Some(format!("go test {} -run {}", ordered_pkgs[0], sym.name));
                }
            }
            Some(format!("go test {}", ordered_pkgs.join(" ")))
        }
        "javascript" | "typescript" | "js" | "ts" => {
            if !test_files.is_empty() {
                Some(format!("npm test -- {}", test_files.join(" ")))
            } else {
                Some("npm test".to_string())
            }
        }
        _ => None,
    }
}

fn redact_symbol_record(sym: &SymbolRecord) -> SymbolRecord {
    let mut out = sym.clone();
    if let Some(ref sig) = out.signature {
        out.signature = Some(redact_as(sig, TextKind::from_path(&out.file)).text);
    }
    out
}

fn strip_redundant_file_prefix(raw: &str, header_file: &str) -> String {
    if header_file.is_empty() {
        return raw.to_string();
    }
    if let Some(rest) = raw.strip_prefix(header_file) {
        if let Some(stripped) = rest.strip_prefix("::") {
            if !stripped.is_empty() {
                return stripped.to_string();
            }
        }
    }
    raw.to_string()
}

fn compact_outline_symbol(
    sym: &SymbolRecord,
    header_file: Option<&str>,
    is_batch: bool,
) -> SymbolRecord {
    let mut out = redact_symbol_record(sym);
    out.blob_sha = None;
    if let Some(ref sig) = out.signature {
        out.signature = Some(compact_one_line_preview(sig, MAX_OUTLINE_SIGNATURE_CHARS));
    }
    if let Some(hf) = header_file.filter(|f| *f == out.file) {
        out.id = strip_redundant_file_prefix(&out.id, hf);
        out.qualified_name = strip_redundant_file_prefix(&out.qualified_name, hf);
        if let Some(ref parent) = out.parent_symbol {
            let stripped = strip_redundant_file_prefix(parent, hf);
            out.parent_symbol = (!stripped.is_empty()).then_some(stripped);
        }
        if is_batch {
            out.file.clear();
        }
    }
    out
}
