//! Deterministic `aira_docs` handler: Markdown `section` & `toc` readers,
//! `entry-v1` `ledger` lookup with git history & citation sites, weighted doc
//! `search` with `docs/retired/` flagging, strictly read-only `index_hint`,
//! and compact structural repository `map`.

use std::collections::{BTreeMap, HashSet};
use std::path::Path;

use intel_parse::{github_slug, DefaultMarkdownExtractor, MarkdownExtractor};
use intel_proto::{
    codes, edge_kind, estimate_tokens, glob_matches, CitationSite, CommitRecord, DocSection,
    DocsConfig, DocsOperation, DocsParams, DocsResult, ExclusionsSummary, GpuMapSummary, IndexHint,
    IndexState, IntelConfig, LanguageCount, LedgerClassSchema, LedgerDetail, LedgerRecord,
    RepoMapResult, TokenBudget, TopDocSummary, UnitCount,
};
use intel_store::{IndexStore, StoreError, WorktreeScope};

use crate::util::{
    compact_one_line_preview, doc_weight_and_retired, git_recent_commits, load_aira_config,
    normalize_rel_path, read_redacted_slice, redact_json_value_with_key, redact_tool_secrets_str,
    require_complete_index, resolve_worktree_path, unit_prefix_from_glob,
};
use crate::{ToolError, ToolOutcome};

const DEFAULT_DOCS_BUDGET_TOKENS: u32 = 600;
const DEFAULT_MAP_BUDGET_TOKENS: u32 = 350;
const MAX_SEARCH_PREVIEW_CHARS: usize = 140;
const MAX_LEDGER_COMMITS: usize = 5;
const MAX_MAP_UNITS: usize = 24;
const MAX_MAP_TOP_DOCS: usize = 10;
const MAX_MAP_NOTABLE_EXCLUSIONS: usize = 8;
const DEFAULT_INDEX_FILES: &[&str] = &["docs/README.md", "docs/plans/README.md"];

/// Built-in fallback dead/retired ledger statuses in addition to `.aira/config` `dead` list.
const BUILTIN_DEAD_STATUSES: &[&str] = &[
    "superseded",
    "dropped",
    "retired",
    "archived",
    "obsolete",
    "rejected",
];

/// Execute `aira_docs`.
pub fn handle_docs(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    params: &DocsParams,
) -> Result<ToolOutcome<DocsResult>, ToolError> {
    let worktree_dir = Path::new(&scope.worktree_dir);
    let aira_cfg = load_aira_config(worktree_dir)?;
    let intel_cfg = aira_cfg.intel.clone().unwrap_or_default();
    let index_state = store.index_state(scope)?;
    let mut budget = TokenBudget::from_optional(params.budget_tokens, DEFAULT_DOCS_BUDGET_TOKENS);

    match params.operation {
        DocsOperation::Section => handle_section(
            store,
            scope,
            worktree_dir,
            params,
            &intel_cfg.docs,
            &mut budget,
            index_state,
        ),
        DocsOperation::Toc => handle_toc(
            store,
            scope,
            worktree_dir,
            params,
            &intel_cfg.docs,
            &mut budget,
            index_state,
        ),
        DocsOperation::Ledger => handle_ledger(
            store,
            scope,
            worktree_dir,
            params,
            &aira_cfg,
            &mut budget,
            index_state,
        ),
        DocsOperation::Search => handle_search(store, scope, params, &intel_cfg.docs, &mut budget),
        DocsOperation::IndexHint => handle_index_hint(
            worktree_dir,
            params,
            &intel_cfg.docs,
            &mut budget,
            index_state,
        ),
        DocsOperation::Map => {
            let mut map_budget =
                TokenBudget::from_optional(params.budget_tokens, DEFAULT_MAP_BUDGET_TOKENS);
            handle_map(store, scope, worktree_dir, &intel_cfg, &mut map_budget)
        }
    }
}

fn load_doc_sections(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    worktree_dir: &Path,
    rel_path: &str,
    docs_cfg: &DocsConfig,
) -> Result<Vec<DocSection>, ToolError> {
    let full = resolve_worktree_path(worktree_dir, rel_path)?;
    let (weight, retired) = doc_weight_and_retired(rel_path, docs_cfg);
    let mut sections = store.doc_sections(scope, rel_path)?;
    if sections.is_empty() {
        let content = std::fs::read_to_string(&full).map_err(|e| {
            if e.kind() == std::io::ErrorKind::NotFound {
                ToolError::NotFound(format!("document not found: {rel_path}"))
            } else {
                ToolError::Io(e)
            }
        })?;
        sections = DefaultMarkdownExtractor
            .parse_markdown(rel_path, &content, weight, retired, None)
            .map_err(StoreError::from)?;
    } else {
        for sec in &mut sections {
            sec.weight = weight;
            sec.retired = sec.retired || retired;
        }
    }
    Ok(sections)
}

fn handle_section(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    worktree_dir: &Path,
    params: &DocsParams,
    docs_cfg: &DocsConfig,
    budget: &mut TokenBudget,
    index_state: IndexState,
) -> Result<ToolOutcome<DocsResult>, ToolError> {
    let raw_path = params
        .path
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .ok_or_else(|| {
            ToolError::InvalidArgument("docs `section` requires non-empty `path`".to_string())
        })?;
    let query = params
        .section
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .ok_or_else(|| {
            ToolError::InvalidArgument("docs `section` requires non-empty `section`".to_string())
        })?;

    let _ = resolve_worktree_path(worktree_dir, raw_path)?;
    let rel_path = normalize_rel_path(worktree_dir, raw_path);
    let sections = load_doc_sections(store, scope, worktree_dir, &rel_path, docs_cfg)?;
    let matched = match_section(&sections, query).ok_or_else(|| {
        ToolError::NotFound(format!("section `{query}` not found in `{rel_path}`"))
    })?;

    let mut slice = read_redacted_slice(
        store,
        scope,
        &rel_path,
        matched.start_line,
        matched.end_line,
        Some(matched.heading.clone()),
    )?;

    let (fitted, truncated) = budget.truncate_text(&slice.content);
    slice.content = fitted;
    slice.truncated = truncated;

    let mut retired_warnings = Vec::new();
    if matched.retired {
        retired_warnings.push(format!(
            "retired doc: `{}` ({}) — verify against active docs before relying on it",
            matched.path, matched.heading
        ));
    }

    Ok(ToolOutcome::ok(
        DocsResult {
            operation: DocsOperation::Section,
            sections: vec![matched],
            slices: vec![slice],
            ledger_entries: Vec::new(),
            index_hints: Vec::new(),
            retired_warnings,
            repo_map: None,
        },
        truncated,
        index_state,
    ))
}

/// Deterministic section lookup priority:
/// 1. Exact `§N.M` / `N.M` section number
/// 2. Exact `#slug` anchor
/// 3. Exact case-insensitive heading text
/// 4. Fuzzy heading match (prefix -> substring -> token overlap)
fn match_section(sections: &[DocSection], raw_query: &str) -> Option<DocSection> {
    let q = raw_query.trim();
    if q.is_empty() || sections.is_empty() {
        return None;
    }

    // 1. Exact §N.M / N.M section number match (normalize leading `§` on both sides).
    let normalize_sec_num = |raw: &str| {
        raw.trim()
            .trim_start_matches('§')
            .trim()
            .trim_end_matches('.')
            .to_string()
    };
    let norm_num = normalize_sec_num(q);
    if !norm_num.is_empty()
        && norm_num
            .split('.')
            .all(|part| !part.is_empty() && part.chars().all(|c| c.is_ascii_digit()))
    {
        if let Some(found) = sections.iter().find(|s| {
            s.section_num.as_deref().map(normalize_sec_num).as_deref() == Some(norm_num.as_str())
        }) {
            return Some(found.clone());
        }
        // Fail closed for explicit `§N.M` queries rather than falling through to
        // token-overlap fuzzy matching that could confuse `§1.2` with `§2.1`.
        if q.starts_with('§') {
            return None;
        }
    }

    // 2. Exact `#slug` anchor match.
    let norm_slug = q.trim_start_matches('#').trim().to_ascii_lowercase();
    let computed_slug = github_slug(q.trim_start_matches('#'));
    if let Some(found) = sections.iter().find(|s| {
        s.slug.eq_ignore_ascii_case(&norm_slug)
            || (!computed_slug.is_empty() && s.slug.eq_ignore_ascii_case(&computed_slug))
    }) {
        return Some(found.clone());
    }

    // 3. Exact heading match (case-insensitive).
    let q_lower = q.to_ascii_lowercase();
    if let Some(found) = sections
        .iter()
        .find(|s| s.heading.trim().to_ascii_lowercase() == q_lower)
    {
        return Some(found.clone());
    }

    // 4. Fuzzy heading match (prefix, substring, slug substring, token overlap).
    let q_tokens: Vec<&str> = q_lower
        .split(|c: char| !c.is_alphanumeric())
        .filter(|t| !t.is_empty())
        .collect();

    let mut best: Option<(u32, usize)> = None;
    for (idx, sec) in sections.iter().enumerate() {
        let h_lower = sec.heading.to_ascii_lowercase();
        let score = if h_lower.starts_with(&q_lower) {
            1000
        } else if h_lower.contains(&q_lower) {
            800
        } else if !norm_slug.is_empty() && sec.slug.to_ascii_lowercase().contains(&norm_slug) {
            700
        } else if !q_tokens.is_empty() {
            let h_tokens: HashSet<&str> = h_lower
                .split(|c: char| !c.is_alphanumeric())
                .filter(|t| !t.is_empty())
                .collect();
            let overlap = q_tokens.iter().filter(|t| h_tokens.contains(*t)).count();
            if overlap == 0 {
                0
            } else {
                ((overlap * 500) / q_tokens.len()) as u32
            }
        } else {
            0
        };

        if score > 0 {
            let replace = match best {
                None => true,
                Some((best_score, _)) => score > best_score,
            };
            if replace {
                best = Some((score, idx));
            }
        }
    }

    best.map(|(_, idx)| sections[idx].clone())
}

fn handle_toc(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    worktree_dir: &Path,
    params: &DocsParams,
    docs_cfg: &DocsConfig,
    budget: &mut TokenBudget,
    index_state: IndexState,
) -> Result<ToolOutcome<DocsResult>, ToolError> {
    let raw_path = params
        .path
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .ok_or_else(|| {
            ToolError::InvalidArgument("docs `toc` requires non-empty `path`".to_string())
        })?;
    let _ = resolve_worktree_path(worktree_dir, raw_path)?;
    let rel_path = normalize_rel_path(worktree_dir, raw_path);
    let all_sections = load_doc_sections(store, scope, worktree_dir, &rel_path, docs_cfg)?;

    let mut out = Vec::new();
    let mut truncated = false;
    for sec in all_sections {
        let cost = estimate_tokens(&sec.heading) + estimate_tokens(&sec.slug) + 8;
        if budget.try_consume(cost) {
            out.push(sec);
        } else {
            truncated = true;
            break;
        }
    }

    let mut retired_warnings = Vec::new();
    if out.first().is_some_and(|s| s.retired) || doc_weight_and_retired(&rel_path, docs_cfg).1 {
        retired_warnings.push(format!(
            "retired doc: `{rel_path}` — do not treat as active specification"
        ));
    }

    Ok(ToolOutcome::ok(
        DocsResult {
            operation: DocsOperation::Toc,
            sections: out,
            slices: Vec::new(),
            ledger_entries: Vec::new(),
            index_hints: Vec::new(),
            retired_warnings,
            repo_map: None,
        },
        truncated,
        index_state,
    ))
}

fn handle_ledger(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    worktree_dir: &Path,
    params: &DocsParams,
    aira_cfg: &intel_proto::AiraConfigSubset,
    budget: &mut TokenBudget,
    index_state: IndexState,
) -> Result<ToolOutcome<DocsResult>, ToolError> {
    let ids = params
        .ids
        .as_ref()
        .filter(|v| !v.is_empty())
        .ok_or_else(|| {
            ToolError::InvalidArgument("docs `ledger` requires non-empty `ids`".to_string())
        })?;

    let mut entries = Vec::new();
    let mut retired_warnings = Vec::new();
    let mut truncated = false;

    for raw_id in ids {
        let id = raw_id.trim();
        if id.is_empty() {
            continue;
        }
        if id.contains('/') || id.contains('\\') || id.contains("..") || id.contains('\0') {
            return Err(ToolError::InvalidArgument(format!(
                "invalid ledger id {id:?}: must not contain path separators or `..`"
            )));
        }

        let mut record = match store.ledger_entry(scope, id)? {
            Some(rec) => rec,
            None => {
                // Fallback: try reading entry-v1 file directly from configured store dir in worktree.
                if let Some(rec) = load_ledger_entry_from_disk(worktree_dir, aira_cfg, id) {
                    rec
                } else if !index_state.complete {
                    return Err(ToolError::Unevaluated {
                        code: codes::U_INTEL_UNEVALUATED,
                        message: format!(
                            "ledger entry `{id}` not found and base index is incomplete"
                        ),
                        index_state,
                    });
                } else {
                    return Err(ToolError::NotFound(format!(
                        "ledger entry `{id}` not found"
                    )));
                }
            }
        };
        redact_ledger_record(&mut record);

        // Match class schema from caller worktree's `.aira/config`.
        let prefix = id.split('-').next().unwrap_or("");
        let class_schema = aira_cfg
            .store
            .as_ref()
            .and_then(|st| st.class_for_prefix(prefix))
            .map(|cls| LedgerClassSchema {
                name: cls.name.clone(),
                prefixes: cls.prefixes.clone(),
                statuses: cls.statuses.clone(),
                dead: cls.dead.clone(),
                default_status: cls.default_status.clone(),
                keys: cls.keys.clone(),
            });

        // Determine dead/retired status using schema + built-in fallback list.
        let status_lower = record.status.to_ascii_lowercase();
        let is_dead_by_schema = class_schema.as_ref().is_some_and(|cs| {
            cs.dead
                .iter()
                .any(|d| d.eq_ignore_ascii_case(&record.status))
        });
        let is_dead_builtin = BUILTIN_DEAD_STATUSES.contains(&status_lower.as_str());
        if is_dead_by_schema || is_dead_builtin {
            record.is_dead = true;
        }
        if record.is_dead {
            retired_warnings.push(format!(
                "dead/retired ledger entry `{}` has status `{}` — do not treat as active",
                record.id, record.status
            ));
        }

        // Last 5 commits touching this ledger entry's file or mentioning its ID.
        let mut commits: Vec<CommitRecord> =
            store.recent_commits(scope, Some(&record.file), MAX_LEDGER_COMMITS)?;
        if commits.len() < MAX_LEDGER_COMMITS {
            let mut seen_shas: HashSet<String> = commits.iter().map(|c| c.sha.clone()).collect();
            let by_file =
                git_recent_commits(worktree_dir, Some(&record.file), None, MAX_LEDGER_COMMITS);
            let by_grep = git_recent_commits(worktree_dir, None, Some(id), MAX_LEDGER_COMMITS);
            for c in by_file.into_iter().chain(by_grep) {
                if seen_shas.insert(c.sha.clone()) {
                    commits.push(c);
                }
            }
            commits.sort_by_key(|b| std::cmp::Reverse(b.timestamp));
        }
        commits.truncate(MAX_LEDGER_COMMITS);

        // Collect all `covers:` and `verifies:` citation sites referencing this ID.
        let mut covers_sites = Vec::new();
        let mut verifies_sites = Vec::new();
        let mut seen_sites: HashSet<(String, String, u32)> = HashSet::new();
        for edge in store.edges_to(scope, id)? {
            let kind = edge.kind.as_str();
            if kind != edge_kind::COVERS && kind != edge_kind::VERIFIES {
                continue;
            }
            if !seen_sites.insert((kind.to_string(), edge.file.clone(), edge.line)) {
                continue;
            }
            let sym = if edge.src.is_empty() || edge.src == edge.file {
                None
            } else {
                Some(edge.src)
            };
            let site = CitationSite {
                ledger_id: id.to_string(),
                kind: kind.to_string(),
                file: edge.file,
                line: edge.line,
                symbol: sym,
            };
            if kind == edge_kind::COVERS {
                covers_sites.push(site);
            } else {
                verifies_sites.push(site);
            }
        }
        covers_sites.sort_by(|a, b| a.file.cmp(&b.file).then_with(|| a.line.cmp(&b.line)));
        verifies_sites.sort_by(|a, b| a.file.cmp(&b.file).then_with(|| a.line.cmp(&b.line)));

        let mut detail = LedgerDetail {
            record,
            recent_commits: commits,
            covers_sites,
            verifies_sites,
            class_schema,
        };

        // Enforce token budget cleanly.
        let base_cost = estimate_tokens(&detail.record.title)
            + estimate_tokens(&detail.record.status)
            + detail
                .record
                .body_excerpt
                .as_deref()
                .map(estimate_tokens)
                .unwrap_or(0)
            + 20;
        if !budget.try_consume(base_cost) {
            if entries.is_empty() {
                if let Some(ref body) = detail.record.body_excerpt {
                    let (cut, was_cut) = budget.truncate_text(body);
                    detail.record.body_excerpt = if cut.is_empty() { None } else { Some(cut) };
                    truncated |= was_cut;
                } else {
                    truncated = true;
                }
                entries.push(detail);
            } else {
                truncated = true;
                break;
            }
        } else {
            // Trim commits/sites if remaining budget is tight.
            let mut kept_commits = Vec::new();
            for c in detail.recent_commits {
                if budget.try_consume(estimate_tokens(&c.subject) + 6) {
                    kept_commits.push(c);
                } else {
                    truncated = true;
                    break;
                }
            }
            detail.recent_commits = kept_commits;

            let mut kept_covers = Vec::new();
            for s in detail.covers_sites {
                if budget.try_consume(estimate_tokens(&s.file) + 4) {
                    kept_covers.push(s);
                } else {
                    truncated = true;
                    break;
                }
            }
            detail.covers_sites = kept_covers;

            let mut kept_verifies = Vec::new();
            for s in detail.verifies_sites {
                if budget.try_consume(estimate_tokens(&s.file) + 4) {
                    kept_verifies.push(s);
                } else {
                    truncated = true;
                    break;
                }
            }
            detail.verifies_sites = kept_verifies;

            entries.push(detail);
        }
    }

    Ok(ToolOutcome::ok(
        DocsResult {
            operation: DocsOperation::Ledger,
            sections: Vec::new(),
            slices: Vec::new(),
            ledger_entries: entries,
            index_hints: Vec::new(),
            retired_warnings,
            repo_map: None,
        },
        truncated,
        index_state,
    ))
}

/// Minimal fallback parser for an `entry-v1` file on disk in `<worktree>/<store.dir>/`.
fn load_ledger_entry_from_disk(
    worktree_dir: &Path,
    aira_cfg: &intel_proto::AiraConfigSubset,
    id: &str,
) -> Option<LedgerRecord> {
    if id.is_empty()
        || id.contains('/')
        || id.contains('\\')
        || id.contains("..")
        || id.contains('\0')
    {
        return None;
    }
    let store_cfg = aira_cfg.store.as_ref()?;
    let store_dir = resolve_worktree_path(worktree_dir, &store_cfg.dir).ok()?;
    let candidates = [
        store_dir.join(format!("{id}.md")),
        store_dir.join(format!("{id}.txt")),
        store_dir.join(id),
    ];
    let file_path = candidates.into_iter().find_map(|cand| {
        let resolved = resolve_worktree_path(worktree_dir, &cand.to_string_lossy()).ok()?;
        resolved.is_file().then_some(resolved)
    })?;
    let raw_disk = std::fs::read_to_string(&file_path).ok()?;
    let raw = redact_tool_secrets_str(&raw_disk);
    let rel = normalize_rel_path(worktree_dir, &file_path.to_string_lossy());

    let mut fields: BTreeMap<String, serde_json::Value> = BTreeMap::new();
    let mut title = String::new();
    let mut status = String::new();
    let mut class = None;
    let mut body_lines = Vec::new();
    let mut in_body = false;

    for line in raw.lines() {
        if !in_body {
            if line.trim().is_empty() {
                in_body = true;
                continue;
            }
            if let Some((k, v)) = line.split_once(':') {
                let key = k.trim().to_ascii_lowercase();
                let val = redact_tool_secrets_str(v.trim());
                match key.as_str() {
                    "title" => title = val,
                    "status" => status = val,
                    "class" => class = Some(val),
                    _ => {
                        fields.insert(key, serde_json::Value::String(val));
                    }
                }
            }
        } else {
            body_lines.push(line);
        }
    }
    let body = body_lines.join("\n").trim().to_string();
    let body_excerpt = if body.is_empty() {
        None
    } else {
        Some(redact_tool_secrets_str(&body))
    };

    let mut record = LedgerRecord {
        id: id.to_string(),
        class,
        status,
        is_dead: false,
        title,
        file: rel,
        fields,
        body_excerpt,
    };
    redact_ledger_record(&mut record);
    Some(record)
}

fn redact_ledger_record(record: &mut LedgerRecord) {
    record.title = redact_tool_secrets_str(&record.title);
    record.status = redact_tool_secrets_str(&record.status);
    if let Some(ref mut cls) = record.class {
        *cls = redact_tool_secrets_str(cls);
    }
    if let Some(ref mut excerpt) = record.body_excerpt {
        *excerpt = redact_tool_secrets_str(excerpt);
    }
    for (k, v) in &mut record.fields {
        let taken = std::mem::replace(v, serde_json::Value::Null);
        *v = redact_json_value_with_key(Some(k.as_str()), taken);
    }
}

fn handle_search(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    params: &DocsParams,
    docs_cfg: &DocsConfig,
    budget: &mut TokenBudget,
) -> Result<ToolOutcome<DocsResult>, ToolError> {
    let index_state = require_complete_index(store, scope)?;
    let query = params
        .query
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .ok_or_else(|| {
            ToolError::InvalidArgument("docs `search` requires non-empty `query`".to_string())
        })?;

    let mut raw_hits = store.search_docs(scope, query, 50)?;
    let q_lower = query.to_ascii_lowercase();
    let q_tokens: Vec<&str> = q_lower
        .split(|c: char| !c.is_alphanumeric())
        .filter(|t| !t.is_empty())
        .collect();

    // Re-apply configured weights and `docs/retired/` flags, then rank with explicit down-ranking.
    let mut scored: Vec<(f64, usize, DocSection)> = raw_hits
        .drain(..)
        .enumerate()
        .map(|(orig_rank, mut sec)| {
            let (cfg_weight, cfg_retired) = doc_weight_and_retired(&sec.path, docs_cfg);
            sec.weight = cfg_weight;
            sec.retired = sec.retired || cfg_retired;

            let heading_lower = sec.heading.to_ascii_lowercase();
            let path_lower = sec.path.to_ascii_lowercase();
            let mut relevance = 1.0 / (1.0 + orig_rank as f64 * 0.15);
            if heading_lower.contains(&q_lower) {
                relevance += 2.0;
            }
            if path_lower.contains(&q_lower) {
                relevance += 0.5;
            }
            for tok in &q_tokens {
                if heading_lower.contains(tok) {
                    relevance += 0.4;
                }
            }
            let weight_factor = (sec.weight.max(1) as f64) / 50.0;
            let retired_penalty = if sec.retired { 0.05 } else { 1.0 };
            let final_score = relevance * weight_factor * retired_penalty;
            (final_score, orig_rank, sec)
        })
        .collect();

    scored.sort_by(|a, b| {
        // Non-retired documents always outrank retired ones; within each tier sort by weighted score descending.
        a.2.retired
            .cmp(&b.2.retired)
            .then_with(|| b.0.total_cmp(&a.0))
            .then_with(|| a.1.cmp(&b.1))
    });

    let mut sections = Vec::new();
    let mut retired_matched: Vec<(String, String)> = Vec::new();
    let mut truncated = false;

    // Reserve envelope overhead so `docs --op search` stays crisp inside `budget_tokens`.
    let _ = budget.try_consume(24);

    for (_, _, mut sec) in scored {
        sec.blob_sha = None;
        sec.heading = compact_one_line_preview(
            &redact_tool_secrets_str(&sec.heading),
            MAX_SEARCH_PREVIEW_CHARS,
        );
        sec.slug = compact_one_line_preview(&sec.slug, MAX_SEARCH_PREVIEW_CHARS);

        let cost = estimate_tokens(&sec.path)
            + estimate_tokens(&sec.heading)
            + estimate_tokens(&sec.slug)
            + sec
                .section_num
                .as_deref()
                .map(|n| estimate_tokens(n) + 4)
                .unwrap_or(0)
            + 30;
        if budget.try_consume(cost) {
            if sec.retired {
                retired_matched.push((sec.path.clone(), sec.heading.clone()));
            }
            sections.push(sec);
        } else {
            truncated = true;
            break;
        }
    }

    let retired_warnings = match retired_matched.as_slice() {
        [] => Vec::new(),
        [(path, heading)] => vec![format!(
            "retired doc match: `{path}` ({heading}) — down-ranked; prefer active docs"
        )],
        [(first_path, first_heading), rest @ ..] => vec![format!(
            "retired doc match: `{first_path}` ({first_heading}) (+{} more) — down-ranked; prefer active docs",
            rest.len()
        )],
    };

    Ok(ToolOutcome::ok(
        DocsResult {
            operation: DocsOperation::Search,
            sections,
            slices: Vec::new(),
            ledger_entries: Vec::new(),
            index_hints: Vec::new(),
            retired_warnings,
            repo_map: None,
        },
        truncated,
        index_state,
    ))
}

/// Read-only index insertion analyzer for `docs/README.md`, `docs/plans/README.md`,
/// and any configured `intel.docs.index_files`. NEVER mutates files.
fn handle_index_hint(
    worktree_dir: &Path,
    params: &DocsParams,
    docs_cfg: &DocsConfig,
    budget: &mut TokenBudget,
    index_state: IndexState,
) -> Result<ToolOutcome<DocsResult>, ToolError> {
    let target_doc = match params
        .path
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(raw) => {
            let _ = resolve_worktree_path(worktree_dir, raw)?;
            let norm = normalize_rel_path(worktree_dir, raw);
            (!norm.is_empty()).then_some(norm)
        }
        None => None,
    };

    let configured: Vec<String> = if docs_cfg.index_files.is_empty() {
        DEFAULT_INDEX_FILES
            .iter()
            .map(|s| (*s).to_string())
            .collect()
    } else {
        docs_cfg.index_files.clone()
    };

    // Prioritize index files whose parent directory is a prefix of `target_doc`.
    let mut candidates: Vec<String> = configured
        .into_iter()
        .filter(|idx_file| worktree_dir.join(idx_file).is_file())
        .collect();

    if let Some(ref td) = target_doc {
        candidates.sort_by_key(|idx_file| {
            let dir = Path::new(idx_file)
                .parent()
                .map(|p| p.to_string_lossy().into_owned())
                .unwrap_or_default();
            if !dir.is_empty() && td.starts_with(&format!("{dir}/")) {
                // Prefer deeper matching directory (e.g. `docs/plans/README.md` over `docs/README.md`).
                (0usize, usize::MAX - dir.len())
            } else {
                (1usize, 0usize)
            }
        });
    }

    let mut hints = Vec::new();
    let mut truncated = false;

    for idx_file in candidates {
        let full = resolve_worktree_path(worktree_dir, &idx_file)?;
        let content = std::fs::read_to_string(&full)?;
        let hint = analyze_index_file(&idx_file, &content, target_doc.as_deref());
        let cost = estimate_tokens(&hint.index_file)
            + estimate_tokens(&hint.suggested_section)
            + estimate_tokens(&hint.suggested_line)
            + 6;
        if budget.try_consume(cost) {
            hints.push(hint);
        } else {
            truncated = true;
            break;
        }
    }

    if hints.is_empty() {
        return Err(ToolError::NotFound(
            "no configured index README files exist in worktree".to_string(),
        ));
    }

    Ok(ToolOutcome::ok(
        DocsResult {
            operation: DocsOperation::IndexHint,
            sections: Vec::new(),
            slices: Vec::new(),
            ledger_entries: Vec::new(),
            index_hints: hints,
            retired_warnings: Vec::new(),
            repo_map: None,
        },
        truncated,
        index_state,
    ))
}

fn analyze_index_file(index_file: &str, content: &str, target_doc: Option<&str>) -> IndexHint {
    let lines: Vec<&str> = content.lines().collect();
    let idx_dir = Path::new(index_file)
        .parent()
        .map(|p| p.to_string_lossy().into_owned())
        .unwrap_or_default();

    let (link_target, title) = match target_doc {
        Some(td) => {
            let rel_link = if !idx_dir.is_empty() {
                td.strip_prefix(&format!("{idx_dir}/"))
                    .unwrap_or(td)
                    .to_string()
            } else {
                td.to_string()
            };
            let stem = Path::new(td)
                .file_stem()
                .and_then(|s| s.to_str())
                .unwrap_or("new-doc");
            let pretty = stem.replace(['-', '_'], " ");
            (rel_link, pretty)
        }
        None => ("<path>.md".to_string(), "<Title>".to_string()),
    };

    // Group sections with their table rows or bullet list items.
    struct SecInfo {
        heading: String,
        start_line: u32,
        last_table_line: Option<u32>,
        table_cols: usize,
        last_bullet_line: Option<u32>,
        bullet_marker: char,
        bullet_has_dash: bool,
        matched_subdir: bool,
    }

    let target_subdir = target_doc.and_then(|td| {
        let rel = if !idx_dir.is_empty() {
            td.strip_prefix(&format!("{idx_dir}/")).unwrap_or(td)
        } else {
            td
        };
        rel.split('/').next().filter(|_| rel.contains('/'))
    });

    let mut sections: Vec<SecInfo> = Vec::new();
    let mut current = SecInfo {
        heading: "Root".to_string(),
        start_line: 1,
        last_table_line: None,
        table_cols: 0,
        last_bullet_line: None,
        bullet_marker: '-',
        bullet_has_dash: false,
        matched_subdir: false,
    };

    for (i, raw_line) in lines.iter().enumerate() {
        let line_no = (i + 1) as u32;
        let trimmed = raw_line.trim();
        if trimmed.starts_with('#') {
            let heading = trimmed.trim_start_matches('#').trim().to_string();
            if !heading.is_empty() {
                sections.push(current);
                let matched_subdir = target_subdir.is_some_and(|sd| {
                    heading
                        .to_ascii_lowercase()
                        .contains(&sd.to_ascii_lowercase())
                });
                current = SecInfo {
                    heading,
                    start_line: line_no,
                    last_table_line: None,
                    table_cols: 0,
                    last_bullet_line: None,
                    bullet_marker: '-',
                    bullet_has_dash: false,
                    matched_subdir,
                };
            }
            continue;
        }
        if trimmed.starts_with('|') && trimmed.ends_with('|') && trimmed.len() >= 3 {
            let cols = trimmed.matches('|').count().saturating_sub(1);
            if cols >= 2 {
                current.last_table_line = Some(line_no);
                current.table_cols = cols;
                if let Some(sd) = target_subdir {
                    if trimmed.contains(&format!("{sd}/")) {
                        current.matched_subdir = true;
                    }
                }
            }
        } else if trimmed.starts_with("- ") || trimmed.starts_with("* ") {
            current.last_bullet_line = Some(line_no);
            current.bullet_marker = trimmed.chars().next().unwrap_or('-');
            if trimmed.contains(" — ") || trimmed.contains(" - ") {
                current.bullet_has_dash = true;
            }
            if let Some(sd) = target_subdir {
                if trimmed.contains(&format!("{sd}/")) {
                    current.matched_subdir = true;
                }
            }
        }
    }
    sections.push(current);

    // Choose best section: prefer matching subdir with a table/list, else last section with a table,
    // else last section with a bullet list, else end of file.
    let chosen = sections
        .iter()
        .rev()
        .find(|s| s.matched_subdir && (s.last_table_line.is_some() || s.last_bullet_line.is_some()))
        .or_else(|| sections.iter().rev().find(|s| s.last_table_line.is_some()))
        .or_else(|| sections.iter().rev().find(|s| s.last_bullet_line.is_some()))
        .or_else(|| sections.last());

    if let Some(sec) = chosen {
        if let Some(tline) = sec.last_table_line {
            let mut cells = vec![format!("[{title}]({link_target})")];
            while cells.len() < sec.table_cols {
                cells.push("<summary>".to_string());
            }
            let suggested_line = format!("| {} |", cells.join(" | "));
            return IndexHint {
                index_file: index_file.to_string(),
                suggested_section: sec.heading.clone(),
                insert_after_line: tline,
                suggested_line,
            };
        }
        if let Some(bline) = sec.last_bullet_line {
            let suggested_line = if sec.bullet_has_dash {
                format!("{} [{title}]({link_target}) — <summary>", sec.bullet_marker)
            } else {
                format!("{} [{title}]({link_target})", sec.bullet_marker)
            };
            return IndexHint {
                index_file: index_file.to_string(),
                suggested_section: sec.heading.clone(),
                insert_after_line: bline,
                suggested_line,
            };
        }
        return IndexHint {
            index_file: index_file.to_string(),
            suggested_section: sec.heading.clone(),
            insert_after_line: (lines.len() as u32).max(sec.start_line),
            suggested_line: format!("- [{title}]({link_target}) — <summary>"),
        };
    }

    IndexHint {
        index_file: index_file.to_string(),
        suggested_section: "Root".to_string(),
        insert_after_line: lines.len() as u32,
        suggested_line: format!("- [{title}]({link_target}) — <summary>"),
    }
}

/// Compact structural repository overview (`aira_docs --op map`).
fn handle_map(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    worktree_dir: &Path,
    intel_cfg: &IntelConfig,
    budget: &mut TokenBudget,
) -> Result<ToolOutcome<DocsResult>, ToolError> {
    let index_state = require_complete_index(store, scope)?;
    let stats = store.repo_map_stats(scope)?;

    // 1. Group `file_symbol_counts` by `unit_globs` (or top-level directory when unconfigured).
    let mut unit_buckets: BTreeMap<(String, String), (usize, usize)> = BTreeMap::new();
    for (raw_path, sym_count) in &stats.file_symbol_counts {
        let norm = intel_proto::normalize_rel_path(raw_path);
        if norm.is_empty() {
            continue;
        }
        let key = if intel_cfg.unit_globs.is_empty() {
            let prefix = norm
                .split_once('/')
                .map(|(top, _)| top.to_string())
                .unwrap_or_else(|| ".".to_string());
            Some(("dir".to_string(), prefix))
        } else {
            intel_cfg
                .unit_globs
                .iter()
                .find(|u| glob_matches(&u.glob, &norm))
                .map(|u| (u.kind.clone(), unit_prefix_from_glob(&norm, &u.glob)))
        };
        if let Some(k) = key {
            let entry = unit_buckets.entry(k).or_insert((0, 0));
            entry.0 += 1;
            entry.1 += *sym_count;
        }
    }

    let mut all_units: Vec<UnitCount> = unit_buckets
        .into_iter()
        .map(|((kind, prefix), (files, symbols))| UnitCount {
            kind,
            prefix,
            files,
            symbols,
        })
        .collect();
    all_units.sort_by(|a, b| {
        b.symbols
            .cmp(&a.symbols)
            .then_with(|| b.files.cmp(&a.files))
            .then_with(|| a.kind.cmp(&b.kind))
            .then_with(|| a.prefix.cmp(&b.prefix))
    });

    let mut truncated = false;
    if all_units.len() > MAX_MAP_UNITS {
        all_units.truncate(MAX_MAP_UNITS);
        truncated = true;
    }

    // 2. Languages sorted by file count descending.
    let mut all_languages: Vec<LanguageCount> = stats
        .languages
        .iter()
        .map(|(language, files)| LanguageCount {
            language: language.clone(),
            files: *files,
        })
        .collect();
    all_languages.sort_by(|a, b| {
        b.files
            .cmp(&a.files)
            .then_with(|| a.language.cmp(&b.language))
    });

    // 3. Top weighted docs (`weight >= 80`, or fallback top 10 non-retired docs).
    let mut non_retired_docs: Vec<TopDocSummary> = stats
        .doc_section_counts
        .iter()
        .filter_map(|(raw_path, sections)| {
            let norm = intel_proto::normalize_rel_path(raw_path);
            let (weight, retired) = doc_weight_and_retired(&norm, &intel_cfg.docs);
            if retired {
                return None;
            }
            Some(TopDocSummary {
                path: norm,
                weight,
                sections: *sections,
            })
        })
        .collect();
    non_retired_docs.sort_by(|a, b| {
        b.weight
            .cmp(&a.weight)
            .then_with(|| b.sections.cmp(&a.sections))
            .then_with(|| a.path.cmp(&b.path))
    });
    let high_weight_docs: Vec<TopDocSummary> = non_retired_docs
        .iter()
        .filter(|d| d.weight >= 80)
        .take(MAX_MAP_TOP_DOCS)
        .cloned()
        .collect();
    let all_top_docs = if !high_weight_docs.is_empty() {
        high_weight_docs
    } else {
        non_retired_docs
            .into_iter()
            .take(MAX_MAP_TOP_DOCS)
            .collect()
    };

    // 4. Configured index files, plugins, checkers.
    let mut all_index_files: Vec<String> = if !intel_cfg.docs.index_files.is_empty() {
        intel_cfg.docs.index_files.clone()
    } else {
        DEFAULT_INDEX_FILES
            .iter()
            .filter(|f| worktree_dir.join(f).is_file())
            .map(|f| (*f).to_string())
            .collect()
    };
    let mut seen_idx = HashSet::new();
    all_index_files.retain(|f| seen_idx.insert(f.clone()));

    let mut all_plugins = Vec::new();
    if intel_cfg.plugins.edges.is_some() {
        all_plugins.push("edges".to_string());
    }
    if intel_cfg.plugins.impact.is_some() {
        all_plugins.push("impact".to_string());
    }
    if intel_cfg.plugins.log_parsers.is_some() {
        all_plugins.push("log_parsers".to_string());
    }

    let mut all_checkers: Vec<String> = intel_cfg.checkers.keys().cloned().collect();
    all_checkers.sort();

    // 5. Exclusions summary (exclude_globs + retired doc globs).
    let mut seen_excl = HashSet::new();
    let mut all_exclusions = Vec::new();
    for g in &intel_cfg.exclude_globs {
        let trimmed = g.trim();
        if !trimmed.is_empty() && seen_excl.insert(trimmed.to_string()) {
            all_exclusions.push(trimmed.to_string());
        }
    }
    for rule in &intel_cfg.docs.weights {
        if rule.retired {
            let trimmed = rule.glob.trim();
            if !trimmed.is_empty() && seen_excl.insert(trimmed.to_string()) {
                all_exclusions.push(trimmed.to_string());
            }
        }
    }
    let total_globs = all_exclusions.len();
    let mut notable_exclusions: Vec<String> = all_exclusions
        .iter()
        .filter(|g| is_notable_exclusion_glob(g))
        .take(MAX_MAP_NOTABLE_EXCLUSIONS)
        .cloned()
        .collect();
    if notable_exclusions.is_empty() {
        notable_exclusions = all_exclusions
            .into_iter()
            .take(MAX_MAP_NOTABLE_EXCLUSIONS)
            .collect();
    }

    // 6. GPU summary.
    let gpu = GpuMapSummary {
        llm_configured: intel_cfg
            .gpu
            .llm_url
            .as_deref()
            .is_some_and(|u| !u.trim().is_empty()),
        embed_configured: intel_cfg
            .gpu
            .embed_url
            .as_deref()
            .is_some_and(|u| !u.trim().is_empty()),
        embeddings_count: stats.embeddings_total,
    };

    // 7. Apply token budget across variable-length lists.
    let _ = budget.try_consume(20); // scalar totals + gpu + exclusions count

    let mut languages = Vec::new();
    for lang in all_languages {
        let cost = estimate_tokens(&lang.language) + 3;
        if budget.try_consume(cost) {
            languages.push(lang);
        } else {
            truncated = true;
            break;
        }
    }

    let mut units = Vec::new();
    for unit in all_units {
        let cost = estimate_tokens(&unit.kind) + estimate_tokens(&unit.prefix) + 5;
        if budget.try_consume(cost) {
            units.push(unit);
        } else {
            truncated = true;
            break;
        }
    }

    let mut top_docs = Vec::new();
    for doc in all_top_docs {
        let cost = estimate_tokens(&doc.path) + 4;
        if budget.try_consume(cost) {
            top_docs.push(doc);
        } else {
            truncated = true;
            break;
        }
    }

    let mut index_files = Vec::new();
    for f in all_index_files {
        let cost = estimate_tokens(&f) + 2;
        if budget.try_consume(cost) {
            index_files.push(f);
        } else {
            truncated = true;
            break;
        }
    }

    let mut plugins = Vec::new();
    for p in all_plugins {
        let cost = estimate_tokens(&p) + 2;
        if budget.try_consume(cost) {
            plugins.push(p);
        } else {
            truncated = true;
            break;
        }
    }

    let mut checkers = Vec::new();
    for c in all_checkers {
        let cost = estimate_tokens(&c) + 2;
        if budget.try_consume(cost) {
            checkers.push(c);
        } else {
            truncated = true;
            break;
        }
    }

    let mut notable = Vec::new();
    for g in notable_exclusions {
        let cost = estimate_tokens(&g) + 2;
        if budget.try_consume(cost) {
            notable.push(g);
        } else {
            truncated = true;
            break;
        }
    }

    let repo_map = RepoMapResult {
        files_total: stats.files_total,
        symbols_total: stats.symbols_total,
        edges_total: stats.edges_total,
        doc_sections_total: stats.doc_sections_total,
        units,
        languages,
        top_docs,
        index_files,
        plugins,
        checkers,
        exclusions: ExclusionsSummary {
            total_globs,
            notable,
        },
        gpu,
    };

    Ok(ToolOutcome::ok(
        DocsResult {
            operation: DocsOperation::Map,
            sections: Vec::new(),
            slices: Vec::new(),
            ledger_entries: Vec::new(),
            index_hints: Vec::new(),
            retired_warnings: Vec::new(),
            repo_map: Some(repo_map),
        },
        truncated,
        index_state,
    ))
}

fn is_notable_exclusion_glob(glob: &str) -> bool {
    let lower = glob.to_ascii_lowercase();
    [
        "retired",
        "corpus",
        "clean",
        "ohw",
        "archive",
        "legacy",
        "deprecated",
        "vendor",
        "third_party",
        "third-party",
    ]
    .iter()
    .any(|kw| lower.contains(kw))
}
