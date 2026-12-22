//! Deterministic `aira_docs` handler: Markdown `section` & `toc` readers,
//! `entry-v1` `ledger` lookup with git history & citation sites, weighted doc
//! `search` with `docs/retired/` flagging, and strictly read-only `index_hint`.

use std::collections::{BTreeMap, HashSet};
use std::path::Path;

use intel_proto::{
    codes, edge_kind, estimate_tokens, CitationSite, CommitRecord, DocSection, DocsConfig,
    DocsOperation, DocsParams, DocsResult, IndexHint, IndexState, LedgerClassSchema, LedgerDetail,
    LedgerRecord, TokenBudget,
};
use intel_store::{IndexStore, WorktreeScope};

use crate::util::{
    doc_weight_and_retired, git_recent_commits, github_slug, load_aira_config, normalize_rel_path,
    parse_markdown_sections, read_redacted_slice, require_complete_index, resolve_worktree_path,
};
use crate::{ToolError, ToolOutcome};

const DEFAULT_DOCS_BUDGET_TOKENS: u32 = 600;
const MAX_LEDGER_COMMITS: usize = 5;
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
        DocsOperation::Map => Err(ToolError::Unimplemented("docs operation 'map'")),
    }
}

fn load_doc_sections(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    worktree_dir: &Path,
    rel_path: &str,
    docs_cfg: &DocsConfig,
) -> Result<Vec<DocSection>, ToolError> {
    let (weight, retired) = doc_weight_and_retired(rel_path, docs_cfg);
    let mut sections = store.doc_sections(scope, rel_path)?;
    if sections.is_empty() {
        let full = resolve_worktree_path(worktree_dir, rel_path)?;
        let content = std::fs::read_to_string(&full).map_err(|e| {
            if e.kind() == std::io::ErrorKind::NotFound {
                ToolError::NotFound(format!("document not found: {rel_path}"))
            } else {
                ToolError::Io(e)
            }
        })?;
        sections = parse_markdown_sections(rel_path, &content, weight, retired);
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

    Ok(ToolOutcome {
        data: DocsResult {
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
    })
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

    Ok(ToolOutcome {
        data: DocsResult {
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
    })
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

    Ok(ToolOutcome {
        data: DocsResult {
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
    })
}

/// Minimal fallback parser for an `entry-v1` file on disk in `<worktree>/<store.dir>/`.
fn load_ledger_entry_from_disk(
    worktree_dir: &Path,
    aira_cfg: &intel_proto::AiraConfigSubset,
    id: &str,
) -> Option<LedgerRecord> {
    let store_cfg = aira_cfg.store.as_ref()?;
    let store_dir = worktree_dir.join(&store_cfg.dir);
    let candidates = [
        store_dir.join(format!("{id}.md")),
        store_dir.join(format!("{id}.txt")),
        store_dir.join(id),
    ];
    let file_path = candidates.into_iter().find(|p| p.is_file())?;
    let raw = std::fs::read_to_string(&file_path).ok()?;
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
                let val = v.trim();
                match key.as_str() {
                    "title" => title = val.to_string(),
                    "status" => status = val.to_string(),
                    "class" => class = Some(val.to_string()),
                    _ => {
                        fields.insert(key, serde_json::Value::String(val.to_string()));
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
        Some(intel_proto::redact_secrets_str(&body))
    };

    Some(LedgerRecord {
        id: id.to_string(),
        class,
        status,
        is_dead: false,
        title,
        file: rel,
        fields,
        body_excerpt,
    })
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
    let mut retired_warnings = Vec::new();
    let mut truncated = false;

    for (_, _, sec) in scored {
        let cost = estimate_tokens(&sec.path) + estimate_tokens(&sec.heading) + 8;
        if budget.try_consume(cost) {
            if sec.retired {
                retired_warnings.push(format!(
                    "retired doc match: `{}` ({}) — down-ranked; prefer active docs",
                    sec.path, sec.heading
                ));
            }
            sections.push(sec);
        } else {
            truncated = true;
            break;
        }
    }

    Ok(ToolOutcome {
        data: DocsResult {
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
    })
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
    let target_doc = params
        .path
        .as_deref()
        .map(|p| normalize_rel_path(worktree_dir, p))
        .filter(|s| !s.is_empty());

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

    Ok(ToolOutcome {
        data: DocsResult {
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
    })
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
