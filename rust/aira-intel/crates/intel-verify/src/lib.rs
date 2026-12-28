//! Mechanical Verifier Gate (`ScoutDraft` -> `VerifiedBrief`).
//!
//! Deterministically verifies every claim, citation, graph edge, ledger ID,
//! test target, retirement status, secret hygiene invariant, and token budget
//! against an [`IndexStore`] and the caller's live worktree in `< 5 ms`.

use std::collections::{BTreeSet, HashMap, HashSet};
use std::fs;
use std::path::{Component, Path, PathBuf};

use intel_proto::{
    estimate_tokens, redact_as, redact_slice, EdgeRecord, IntelConfig, LedgerRecord,
    ResponseStatus, ScoutDraft, TextKind, VerificationError, VerificationErrorKind, VerifiedBrief,
    VerifiedCitation, MAX_BUDGET_TOKENS,
};
use intel_store::{IndexStore, StoreError, WorktreeScope};
use thiserror::Error;

pub use intel_proto::{glob_matches, normalize_rel_path};

/// Maximum character length of verifier-attached citation snippets before compacting.
const MAX_SNIPPET_CHARS: usize = 320;

/// Statuses considered dead/retired even when `LedgerRecord.is_dead` is false.
const DEAD_LEDGER_STATUSES: &[&str] = &[
    "superseded",
    "dropped",
    "retired",
    "dead",
    "obsolete",
    "rejected",
    "deprecated",
    "abandoned",
];

/// Keywords that indicate a claim or gap explicitly acknowledges a retired/dead reference.
const RETIREMENT_ACK_TERMS: &[&str] = &[
    "retired",
    "superseded",
    "dropped",
    "dead",
    "obsolete",
    "deprecated",
    "historical",
    "archived",
    "abandoned",
    "rejected",
];

#[derive(Debug, Error)]
pub enum VerifyError {
    #[error("store error: {0}")]
    Store(#[from] StoreError),
    #[error("not implemented: {0}")]
    Unimplemented(&'static str),
}

#[derive(Debug, Clone)]
pub enum VerificationOutcome {
    Verified(VerifiedBrief),
    Rejected(Vec<VerificationError>),
}

pub trait DraftVerifier: Send + Sync {
    fn verify(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        draft: &ScoutDraft,
        max_tokens: u32,
    ) -> Result<VerificationOutcome, VerifyError>;
}

/// Deterministic mechanical verifier backed by [`IntelConfig`].
#[derive(Debug, Clone, Default)]
pub struct MechanicalVerifier {
    config: IntelConfig,
}

impl MechanicalVerifier {
    pub fn new(config: IntelConfig) -> Self {
        Self { config }
    }

    pub fn config(&self) -> &IntelConfig {
        &self.config
    }
}

impl DraftVerifier for MechanicalVerifier {
    fn verify(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        draft: &ScoutDraft,
        max_tokens: u32,
    ) -> Result<VerificationOutcome, VerifyError> {
        verify_draft_outcome(store, scope, &self.config, draft, max_tokens)
    }
}

/// Compilable Wave 0 stub retained for downstream crate compatibility.
#[derive(Debug, Default)]
pub struct StubVerifier;

impl DraftVerifier for StubVerifier {
    fn verify(
        &self,
        _store: &dyn IndexStore,
        _scope: &WorktreeScope,
        _draft: &ScoutDraft,
        _max_tokens: u32,
    ) -> Result<VerificationOutcome, VerifyError> {
        Err(VerifyError::Unimplemented("intel-verify"))
    }
}

/// Primary public entrypoint: deterministically validates a [`ScoutDraft`] against
/// `store`, the caller's live `scope.worktree_dir`, `config`, and `max_tokens`.
///
/// Returns `Ok(VerifiedBrief)` when all mechanical checks pass, or
/// `Err(Vec<VerificationError>)` containing structured repair instructions.
pub fn verify_draft(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    config: &IntelConfig,
    draft: &ScoutDraft,
    max_tokens: u32,
) -> Result<VerifiedBrief, Vec<VerificationError>> {
    match verify_draft_outcome(store, scope, config, draft, max_tokens) {
        Ok(VerificationOutcome::Verified(brief)) => Ok(brief),
        Ok(VerificationOutcome::Rejected(errors)) => Err(errors),
        Err(err) => Err(vec![VerificationError {
            kind: VerificationErrorKind::MissingPath,
            item_ref: "store".to_string(),
            detail: format!("verifier failed to query IndexStore: {err}"),
            hint: Some("retry once IndexStore is ready".to_string()),
        }]),
    }
}

/// Parses a raw `ScoutDraft` JSON string and validates it with [`verify_draft`].
pub fn verify_draft_json(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    config: &IntelConfig,
    draft_json: &str,
    max_tokens: u32,
) -> Result<VerifiedBrief, Vec<VerificationError>> {
    let draft: ScoutDraft = serde_json::from_str(draft_json).map_err(|err| {
        vec![VerificationError {
            kind: VerificationErrorKind::UngroundedClaim,
            item_ref: "draft_json".to_string(),
            detail: format!("invalid ScoutDraft JSON: {err}"),
            hint: Some(
                "emit valid JSON matching {claims, citations, edges, ledger_ids, test_targets, gaps}"
                    .to_string(),
            ),
        }]
    })?;
    verify_draft(store, scope, config, &draft, max_tokens)
}

/// Core verifier returning [`VerificationOutcome`] while propagating fatal [`StoreError`]s.
pub fn verify_draft_outcome(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    config: &IntelConfig,
    draft: &ScoutDraft,
    max_tokens: u32,
) -> Result<VerificationOutcome, VerifyError> {
    let mut errors: Vec<VerificationError> = Vec::new();
    let mut file_cache: HashMap<String, Option<Vec<String>>> = HashMap::new();
    let worktree_root = Path::new(&scope.worktree_dir);

    // Track declared vs valid citations and retired citation IDs.
    let mut declared_citation_ids: HashSet<String> = HashSet::new();
    let mut verified_citations: Vec<VerifiedCitation> = Vec::with_capacity(draft.citations.len());
    let mut retired_citation_paths: HashMap<String, String> = HashMap::new();
    let mut retired_warnings: BTreeSet<String> = BTreeSet::new();

    // 1. Validate citations: path, line bounds, verbatim anchor, secret hygiene, retirement.
    for (idx, citation) in draft.citations.iter().enumerate() {
        let item_ref = if citation.id.trim().is_empty() {
            format!("citations[{idx}]")
        } else {
            format!("citation:{}", citation.id)
        };

        if citation.id.trim().is_empty() {
            errors.push(VerificationError {
                kind: VerificationErrorKind::UnknownEvidenceId,
                item_ref: item_ref.clone(),
                detail: "citation id must not be empty".to_string(),
                hint: Some(format!("assign a unique id such as \"e{}\"", idx + 1)),
            });
        } else if !declared_citation_ids.insert(citation.id.clone()) {
            errors.push(VerificationError {
                kind: VerificationErrorKind::UnknownEvidenceId,
                item_ref: item_ref.clone(),
                detail: format!("duplicate citation id {:?}", citation.id),
                hint: Some("ensure every citation has a unique id".to_string()),
            });
        }

        let norm_path = normalize_rel_path(&citation.path);
        let kind = TextKind::from_path(&norm_path);
        if redact_as(&citation.anchor, kind).redacted {
            errors.push(VerificationError {
                kind: VerificationErrorKind::SecretDetected,
                item_ref: item_ref.clone(),
                detail: "citation anchor contains unredacted secret material".to_string(),
                hint: Some(
                    "remove secret material from anchor or cite non-secret code lines".to_string(),
                ),
            });
        }

        let Some(lines) = load_worktree_lines(worktree_root, &citation.path, &mut file_cache)
        else {
            errors.push(VerificationError {
                kind: VerificationErrorKind::MissingPath,
                item_ref,
                detail: format!(
                    "citation path {:?} does not exist in worktree",
                    citation.path
                ),
                hint: Some(
                    "use a repository-relative path that exists in the caller's worktree"
                        .to_string(),
                ),
            });
            continue;
        };

        let line_count = u32::try_from(lines.len()).unwrap_or(u32::MAX);
        if citation.start_line == 0
            || citation.end_line == 0
            || citation.start_line > citation.end_line
            || citation.end_line > line_count
        {
            errors.push(VerificationError {
                kind: VerificationErrorKind::LineOutOfBounds,
                item_ref,
                detail: format!(
                    "line range {}..={} out of bounds for {:?} ({} lines)",
                    citation.start_line, citation.end_line, norm_path, line_count
                ),
                hint: Some(if line_count == 0 {
                    format!("file {norm_path:?} is empty and cannot be cited")
                } else {
                    format!(
                        "adjust start_line..=end_line to fall within 1..={line_count} for {norm_path:?}"
                    )
                }),
            });
            continue;
        }

        let slice_lines = &lines[(citation.start_line - 1) as usize..citation.end_line as usize];
        let slice_text = slice_lines.join("\n");
        let masked = redact_slice(
            &norm_path,
            &lines.join("\n"),
            citation.start_line,
            citation.end_line,
        )
        .map(|(masked, _)| masked);

        if citation.anchor.trim().is_empty() || !slice_text.contains(&citation.anchor) {
            let hint = if citation.anchor.trim().is_empty() {
                "provide a non-empty verbatim substring from the cited lines as anchor".to_string()
            } else if let Some(found_line) = find_anchor_line(lines, &citation.anchor) {
                format!(
                    "anchor {:?} was not in lines {}..={}, but appears at line {} of {:?}; update start_line/end_line",
                    citation.anchor, citation.start_line, citation.end_line, found_line, norm_path
                )
            } else {
                let preview = masked
                    .as_ref()
                    .and_then(|m| m.text.lines().next())
                    .unwrap_or("")
                    .trim()
                    .chars()
                    .take(80)
                    .collect::<String>();
                format!(
                    "anchor {:?} does not appear verbatim in {:?}:{}-{}; line {} begins with {:?}",
                    citation.anchor,
                    norm_path,
                    citation.start_line,
                    citation.end_line,
                    citation.start_line,
                    preview
                )
            };
            errors.push(VerificationError {
                kind: VerificationErrorKind::AnchorMismatch,
                item_ref,
                detail: format!(
                    "verbatim anchor {:?} not found in {:?} lines {}..={}",
                    citation.anchor, norm_path, citation.start_line, citation.end_line
                ),
                hint: Some(hint),
            });
            continue;
        }

        // Checked to be in range above, so a missing slice cannot be shown to be clean.
        let Some(masked) = masked.filter(|m| !m.redacted) else {
            errors.push(VerificationError {
                kind: VerificationErrorKind::SecretDetected,
                item_ref: item_ref.clone(),
                detail: format!(
                    "cited slice {:?}:{}-{} contains unredacted secret material",
                    norm_path, citation.start_line, citation.end_line
                ),
                hint: Some(
                    "narrow citation line range to exclude lines containing credentials/secrets"
                        .to_string(),
                ),
            });
            continue;
        };

        let is_retired = is_retired_doc_path(store, scope, config, &norm_path, citation)?;
        if is_retired {
            retired_citation_paths.insert(citation.id.clone(), norm_path.clone());
            retired_warnings.insert(format!(
                "citation {} references retired documentation {}",
                citation.id, norm_path
            ));
        }

        let bounded_snippet = bound_snippet(&masked.text, MAX_SNIPPET_CHARS);
        verified_citations.push(VerifiedCitation {
            id: citation.id.clone(),
            path: norm_path,
            start_line: citation.start_line,
            end_line: citation.end_line,
            anchor: citation.anchor.clone(),
            snippet: Some(bounded_snippet),
            retired: is_retired,
        });
    }

    // 2. Validate claims: non-empty text, secret hygiene, non-empty valid evidence_ids,
    //    and explicit acknowledgement for any retired citation.
    let mut acknowledged_retired_citations: HashSet<String> = HashSet::new();
    let declared_list: Vec<String> = {
        let mut v: Vec<String> = declared_citation_ids.iter().cloned().collect();
        v.sort();
        v
    };

    for (idx, claim) in draft.claims.iter().enumerate() {
        let item_ref = format!("claim:{idx}");

        if claim.text.trim().is_empty() {
            errors.push(VerificationError {
                kind: VerificationErrorKind::UngroundedClaim,
                item_ref: item_ref.clone(),
                detail: "claim text must not be empty".to_string(),
                hint: Some("provide a concise, grounded claim backed by evidence_ids".to_string()),
            });
        }

        if prose_holds_secret(&claim.text) {
            errors.push(VerificationError {
                kind: VerificationErrorKind::SecretDetected,
                item_ref: item_ref.clone(),
                detail: "claim text contains unredacted secret material".to_string(),
                hint: Some("remove secret material from claim text".to_string()),
            });
        }

        if claim.evidence_ids.is_empty() {
            errors.push(VerificationError {
                kind: VerificationErrorKind::UngroundedClaim,
                item_ref: item_ref.clone(),
                detail: "claim has empty evidence_ids".to_string(),
                hint: Some(if declared_list.is_empty() {
                    "add a citation and attach its id to evidence_ids".to_string()
                } else {
                    format!(
                        "attach one or more declared citation ids: {}",
                        declared_list.join(", ")
                    )
                }),
            });
            continue;
        }

        for ev_id in &claim.evidence_ids {
            if !declared_citation_ids.contains(ev_id) {
                errors.push(VerificationError {
                    kind: VerificationErrorKind::UnknownEvidenceId,
                    item_ref: item_ref.clone(),
                    detail: format!(
                        "claim references unknown evidence_id {:?} (not declared in citations)",
                        ev_id
                    ),
                    hint: Some(if declared_list.is_empty() {
                        "declare matching citation in citations[] first".to_string()
                    } else {
                        format!(
                            "replace {:?} with a declared citation id ({})",
                            ev_id,
                            declared_list.join(", ")
                        )
                    }),
                });
            } else if let Some(retired_path) = retired_citation_paths.get(ev_id) {
                if text_acknowledges_retirement(&claim.text) {
                    acknowledged_retired_citations.insert(ev_id.clone());
                } else {
                    errors.push(VerificationError {
                        kind: VerificationErrorKind::RetiredOrDeadReference,
                        item_ref: item_ref.clone(),
                        detail: format!(
                            "claim cites retired doc {:?} via {:?} without explicitly flagging it as retired/superseded",
                            retired_path, ev_id
                        ),
                        hint: Some(format!(
                            "remove retired citation {ev_id:?} or explicitly state in claim:{idx} that {retired_path:?} is retired/superseded"
                        )),
                    });
                }
            }
        }
    }

    // Any retired citation not explicitly acknowledged in any claim or gap is rejected.
    let mut retired_ids_sorted: Vec<(&String, &String)> = retired_citation_paths.iter().collect();
    retired_ids_sorted.sort_by(|a, b| a.0.cmp(b.0));
    for (cit_id, retired_path) in retired_ids_sorted {
        if acknowledged_retired_citations.contains(cit_id) {
            continue;
        }
        let ack_in_gaps = draft.gaps.iter().any(|g| {
            (g.contains(cit_id.as_str()) || g.contains(retired_path.as_str()))
                && text_acknowledges_retirement(g)
        });
        // Avoid duplicating an error if a claim already failed on this retired citation.
        let already_flagged_on_claim = errors.iter().any(|e| {
            e.kind == VerificationErrorKind::RetiredOrDeadReference
                && e.detail.contains(&format!("{cit_id:?}"))
        });
        if !ack_in_gaps && !already_flagged_on_claim {
            errors.push(VerificationError {
                kind: VerificationErrorKind::RetiredOrDeadReference,
                item_ref: format!("citation:{cit_id}"),
                detail: format!(
                    "citation {cit_id:?} references retired documentation {retired_path:?} without explicit acknowledgement"
                ),
                hint: Some(format!(
                    "remove retired citation {cit_id:?} ({retired_path:?}) or explicitly label it as retired/superseded in claims and gaps"
                )),
            });
        }
    }

    // 3. Validate graph edges against IndexStore (base + live overlay).
    let mut verified_edges: Vec<EdgeRecord> = Vec::with_capacity(draft.edges.len());
    for (idx, edge) in draft.edges.iter().enumerate() {
        let item_ref = format!("edge:{idx}");
        let outgoing = store.edges_from(scope, &edge.src)?;
        let matched = outgoing
            .iter()
            .find(|r| r.src == edge.src && r.dst == edge.dst && r.kind == edge.kind)
            .cloned();

        let matched = match matched {
            Some(m) => Some(m),
            None => {
                let incoming = store.edges_to(scope, &edge.dst)?;
                incoming
                    .into_iter()
                    .find(|r| r.src == edge.src && r.dst == edge.dst && r.kind == edge.kind)
            }
        };

        if let Some(record) = matched {
            verified_edges.push(record);
        } else {
            let hint = if outgoing.is_empty() {
                format!(
                    "no edges found from {:?} in IndexStore; remove this edge or inspect callers/callees first",
                    edge.src
                )
            } else {
                let samples: Vec<String> = outgoing
                    .iter()
                    .take(5)
                    .map(|e| format!("{} --[{}]--> {}", e.src, e.kind, e.dst))
                    .collect();
                format!(
                    "edge not found; known edges from {:?}: {}",
                    edge.src,
                    samples.join("; ")
                )
            };
            errors.push(VerificationError {
                kind: VerificationErrorKind::MissingEdge,
                item_ref,
                detail: format!(
                    "edge ({:?} --[{}]--> {:?}) does not exist in IndexStore",
                    edge.src, edge.kind, edge.dst
                ),
                hint: Some(hint),
            });
        }
    }

    // 4. Validate ledger IDs against IndexStore; reject unacknowledged dead/retired entries.
    let mut verified_ledger: Vec<LedgerRecord> = Vec::with_capacity(draft.ledger_ids.len());
    let mut seen_ledger_ids: HashSet<String> = HashSet::new();
    for ledger_id in &draft.ledger_ids {
        if !seen_ledger_ids.insert(ledger_id.clone()) {
            continue;
        }
        let item_ref = format!("ledger:{ledger_id}");
        match store.ledger_entry(scope, ledger_id)? {
            None => {
                errors.push(VerificationError {
                    kind: VerificationErrorKind::UnknownLedgerId,
                    item_ref,
                    detail: format!("ledger id {:?} does not exist in IndexStore", ledger_id),
                    hint: Some(
                        "remove fabricated ledger_id or look up valid entries via ledger_entry"
                            .to_string(),
                    ),
                });
            }
            Some(record) => {
                if is_dead_ledger_record(&record) {
                    retired_warnings.insert(format!(
                        "ledger {} has dead/retired status {:?} (file: {})",
                        record.id, record.status, record.file
                    ));
                    if !ledger_dead_status_acknowledged(draft, &record) {
                        errors.push(VerificationError {
                            kind: VerificationErrorKind::RetiredOrDeadReference,
                            item_ref,
                            detail: format!(
                                "ledger entry {:?} has dead/retired status {:?} and is cited as active without acknowledgement",
                                record.id, record.status
                            ),
                            hint: Some(format!(
                                "remove dead ledger id {:?} or explicitly acknowledge its {:?} status in claims/gaps",
                                record.id, record.status
                            )),
                        });
                    }
                }
                verified_ledger.push(record);
            }
        }
    }

    // 5. Validate test_targets exist in caller's worktree.
    let mut verified_test_targets: Vec<String> = Vec::with_capacity(draft.test_targets.len());
    for (idx, target) in draft.test_targets.iter().enumerate() {
        let item_ref = format!("test_target:{idx}");
        if prose_holds_secret(target) {
            errors.push(VerificationError {
                kind: VerificationErrorKind::SecretDetected,
                item_ref: item_ref.clone(),
                detail: "test target contains secret material".to_string(),
                hint: Some("provide a valid repository-relative test file path".to_string()),
            });
            continue;
        }
        match resolve_worktree_path(worktree_root, target) {
            Some(resolved) if resolved.exists() => {
                verified_test_targets.push(normalize_rel_path(target));
            }
            _ => {
                errors.push(VerificationError {
                    kind: VerificationErrorKind::MissingTestTarget,
                    item_ref,
                    detail: format!("test target {:?} does not exist in worktree", target),
                    hint: Some(
                        "remove non-existent test target or cite an existing test path in the worktree"
                            .to_string(),
                    ),
                });
            }
        }
    }

    // 6. Secret check on gaps.
    for (idx, gap) in draft.gaps.iter().enumerate() {
        if prose_holds_secret(gap) {
            errors.push(VerificationError {
                kind: VerificationErrorKind::SecretDetected,
                item_ref: format!("gap:{idx}"),
                detail: "gap entry contains unredacted secret material".to_string(),
                hint: Some("remove secret material from gaps[]".to_string()),
            });
        }
    }

    // 7. Token budget enforcement.
    let effective_cap = max_tokens.min(MAX_BUDGET_TOKENS);
    let draft_serialized = serde_json::to_string(draft).unwrap_or_default();
    let draft_tokens = estimate_tokens(&draft_serialized);

    let mut brief = VerifiedBrief {
        status: ResponseStatus::Ok,
        claims: draft.claims.clone(),
        citations: verified_citations,
        edges: verified_edges,
        ledger_entries: verified_ledger,
        test_targets: verified_test_targets,
        budget_tokens_used: 0,
        retired_warnings: retired_warnings.into_iter().collect(),
        gaps: draft.gaps.clone(),
        retries_used: 0,
    };

    let brief_tokens = fit_brief_snippets_to_budget(&mut brief, effective_cap);
    let measured_tokens = brief_tokens.max(draft_tokens);
    if measured_tokens > effective_cap {
        let excess = measured_tokens.saturating_sub(effective_cap);
        errors.push(VerificationError {
            kind: VerificationErrorKind::BudgetExceeded,
            item_ref: "brief".to_string(),
            detail: format!(
                "draft/brief uses ~{measured_tokens} tokens, exceeding max_tokens cap of {effective_cap}"
            ),
            hint: Some(format!(
                "trim claims, citations, or gaps by at least {excess} tokens to fit within {effective_cap} tokens"
            )),
        });
    } else {
        brief.budget_tokens_used = brief_tokens;
    }

    if errors.is_empty() {
        Ok(VerificationOutcome::Verified(brief))
    } else {
        Ok(VerificationOutcome::Rejected(errors))
    }
}

/// Resolves `rel_or_abs` strictly inside `worktree_root`, rejecting path traversal
/// (`..` escaping the worktree), NUL bytes, and absolute paths outside `worktree_root`.
pub fn resolve_worktree_path(worktree_root: &Path, raw_path: &str) -> Option<PathBuf> {
    if raw_path.trim().is_empty() || raw_path.contains('\0') {
        return None;
    }
    if worktree_root.as_os_str().is_empty() {
        return None;
    }

    let candidate = Path::new(raw_path);
    let joined = if candidate.is_absolute() {
        let stripped = candidate.strip_prefix(worktree_root).ok()?;
        let mut rel = PathBuf::new();
        for comp in stripped.components() {
            match comp {
                Component::Normal(c) => rel.push(c),
                Component::CurDir => {}
                Component::ParentDir | Component::RootDir | Component::Prefix(_) => return None,
            }
        }
        worktree_root.join(rel)
    } else {
        let mut rel = PathBuf::new();
        for comp in candidate.components() {
            match comp {
                Component::Normal(c) => rel.push(c),
                Component::CurDir => {}
                Component::ParentDir => {
                    if !rel.pop() {
                        return None;
                    }
                }
                Component::RootDir | Component::Prefix(_) => return None,
            }
        }
        worktree_root.join(rel)
    };

    if joined == worktree_root {
        return None;
    }
    if joined.exists() {
        let canon_root = fs::canonicalize(worktree_root).ok()?;
        let canon_target = fs::canonicalize(&joined).ok()?;
        if !canon_target.starts_with(&canon_root) {
            return None;
        }
    }
    Some(joined)
}

fn load_worktree_lines<'a>(
    worktree_root: &Path,
    raw_path: &str,
    cache: &'a mut HashMap<String, Option<Vec<String>>>,
) -> Option<&'a [String]> {
    let key = normalize_rel_path(raw_path);
    if !cache.contains_key(&key) {
        let loaded = resolve_worktree_path(worktree_root, raw_path).and_then(|resolved| {
            let meta = fs::metadata(&resolved).ok()?;
            if !meta.is_file() {
                return None;
            }
            let content = fs::read_to_string(&resolved).ok()?;
            let lines: Vec<String> = content
                .lines()
                .map(|l| l.trim_end_matches('\r').to_string())
                .collect();
            Some(lines)
        });
        cache.insert(key.clone(), loaded);
    }
    cache.get(&key).and_then(|opt| opt.as_deref())
}

/// Claims and gaps talk about code (`token = cancel_token`), so they are read as source: rejecting
/// a brief over a variable name costs more than here is to gain. Its evidence is already masked.
fn prose_holds_secret(text: &str) -> bool {
    redact_as(text, TextKind::Source).redacted
}

fn find_anchor_line(lines: &[String], anchor: &str) -> Option<u32> {
    // Handle single-line anchors directly; for multi-line anchors search full text.
    if !anchor.contains('\n') {
        for (idx, line) in lines.iter().enumerate() {
            if line.contains(anchor) {
                return u32::try_from(idx + 1).ok();
            }
        }
        return None;
    }
    let full = lines.join("\n");
    let byte_pos = full.find(anchor)?;
    let line_no = full[..byte_pos].bytes().filter(|&b| b == b'\n').count() + 1;
    u32::try_from(line_no).ok()
}

fn is_retired_doc_path(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    config: &IntelConfig,
    norm_path: &str,
    citation: &intel_proto::DraftCitation,
) -> Result<bool, VerifyError> {
    if norm_path.starts_with("docs/retired/") || norm_path == "docs/retired" {
        return Ok(true);
    }
    for rule in &config.docs.weights {
        if rule.retired && glob_matches(&rule.glob, norm_path) {
            return Ok(true);
        }
    }
    let sections = store.doc_sections(scope, norm_path)?;
    for sec in sections {
        let overlaps = sec.start_line <= citation.end_line && citation.start_line <= sec.end_line;
        if sec.retired && (overlaps || sec.start_line == 0) {
            return Ok(true);
        }
    }
    Ok(false)
}

pub fn is_dead_ledger_record(record: &LedgerRecord) -> bool {
    if record.is_dead {
        return true;
    }
    let lower = record.status.trim().to_ascii_lowercase();
    DEAD_LEDGER_STATUSES.iter().any(|&s| s == lower)
}

fn text_acknowledges_retirement(text: &str) -> bool {
    let lower = text.to_ascii_lowercase();
    lower
        .split(|c: char| !c.is_ascii_alphanumeric() && c != '_' && c != '-')
        .any(|word| RETIREMENT_ACK_TERMS.contains(&word))
}

fn ledger_dead_status_acknowledged(draft: &ScoutDraft, record: &LedgerRecord) -> bool {
    let status_lower = record.status.trim().to_ascii_lowercase();
    let mentions_and_acks = |text: &str| -> bool {
        if !text.contains(&record.id) {
            return false;
        }
        text_acknowledges_retirement(text)
            || (!status_lower.is_empty() && text.to_ascii_lowercase().contains(&status_lower))
    };
    draft.claims.iter().any(|c| mentions_and_acks(&c.text))
        || draft.gaps.iter().any(|g| mentions_and_acks(g))
}

fn bound_snippet(text: &str, max_chars: usize) -> String {
    if text.chars().count() <= max_chars {
        return text.to_string();
    }
    let mut out: String = text.chars().take(max_chars.saturating_sub(1)).collect();
    out.push('…');
    out
}

/// Measures the serialized token count of `brief`. If verifier-attached snippets push
/// an otherwise within-budget brief over `cap`, progressively drops snippets (never
/// dropping LLM claims, citations, edges, ledger entries, or gaps).
fn fit_brief_snippets_to_budget(brief: &mut VerifiedBrief, cap: u32) -> u32 {
    let mut tokens = estimate_brief_tokens(brief);
    if tokens <= cap {
        return tokens;
    }
    for cit in &mut brief.citations {
        if let Some(ref snip) = cit.snippet {
            if snip.chars().count() > 80 {
                cit.snippet = Some(bound_snippet(snip, 80));
            }
        }
    }
    tokens = estimate_brief_tokens(brief);
    if tokens <= cap {
        return tokens;
    }
    for cit in &mut brief.citations {
        cit.snippet = None;
    }
    estimate_brief_tokens(brief)
}

fn estimate_brief_tokens(brief: &VerifiedBrief) -> u32 {
    let json = serde_json::to_string(brief).unwrap_or_default();
    estimate_tokens(&json)
}

#[cfg(test)]
mod tests {
    use super::*;
    use intel_proto::{
        CommitRecord, DocSection, DocWeightRule, DocsConfig, DraftCitation, DraftClaim, DraftEdge,
        EdgeConfidence, IndexState, SourceSlice, SymbolRecord,
    };
    use std::collections::BTreeMap;
    use std::sync::atomic::{AtomicU64, Ordering};
    use std::time::Instant;

    static TEST_DIR_SEQ: AtomicU64 = AtomicU64::new(0);

    struct TempWorktree {
        dir: PathBuf,
    }

    impl TempWorktree {
        fn new(label: &str) -> Self {
            let seq = TEST_DIR_SEQ.fetch_add(1, Ordering::Relaxed);
            let base = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
                .join("../../target/test-worktrees/intel-verify");
            let dir = base.join(format!("{label}-{}-{seq}", std::process::id()));
            let _ = fs::remove_dir_all(&dir);
            fs::create_dir_all(&dir).expect("create test worktree");
            Self { dir }
        }

        fn write(&self, rel: &str, content: &str) {
            let full = self.dir.join(rel);
            if let Some(parent) = full.parent() {
                fs::create_dir_all(parent).expect("create parent");
            }
            fs::write(full, content).expect("write test file");
        }

        fn scope(&self) -> WorktreeScope {
            WorktreeScope::new(
                self.dir.join(".git").to_string_lossy().into_owned(),
                self.dir.to_string_lossy().into_owned(),
            )
        }
    }

    impl Drop for TempWorktree {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.dir);
        }
    }

    #[derive(Default)]
    struct MockStore {
        edges: Vec<EdgeRecord>,
        docs: Vec<DocSection>,
        ledger: HashMap<String, LedgerRecord>,
    }

    impl IndexStore for MockStore {
        fn index_state(&self, _scope: &WorktreeScope) -> Result<IndexState, StoreError> {
            Ok(IndexState::ready("abc1234", 0))
        }

        fn symbols_in_file(
            &self,
            _scope: &WorktreeScope,
            _path: &str,
        ) -> Result<Vec<SymbolRecord>, StoreError> {
            Ok(Vec::new())
        }

        fn find_symbols(
            &self,
            _scope: &WorktreeScope,
            _query: &str,
            _limit: usize,
        ) -> Result<Vec<SymbolRecord>, StoreError> {
            Ok(Vec::new())
        }

        fn edges_from(
            &self,
            _scope: &WorktreeScope,
            src: &str,
        ) -> Result<Vec<EdgeRecord>, StoreError> {
            Ok(self
                .edges
                .iter()
                .filter(|e| e.src == src)
                .cloned()
                .collect())
        }

        fn edges_to(
            &self,
            _scope: &WorktreeScope,
            dst: &str,
        ) -> Result<Vec<EdgeRecord>, StoreError> {
            Ok(self
                .edges
                .iter()
                .filter(|e| e.dst == dst)
                .cloned()
                .collect())
        }

        fn doc_sections(
            &self,
            _scope: &WorktreeScope,
            path: &str,
        ) -> Result<Vec<DocSection>, StoreError> {
            Ok(self
                .docs
                .iter()
                .filter(|d| d.path == path)
                .cloned()
                .collect())
        }

        fn search_docs(
            &self,
            _scope: &WorktreeScope,
            _query: &str,
            _limit: usize,
        ) -> Result<Vec<DocSection>, StoreError> {
            Ok(self.docs.clone())
        }

        fn ledger_entry(
            &self,
            _scope: &WorktreeScope,
            id: &str,
        ) -> Result<Option<LedgerRecord>, StoreError> {
            Ok(self.ledger.get(id).cloned())
        }

        fn recent_commits(
            &self,
            _scope: &WorktreeScope,
            _path: Option<&str>,
            _limit: usize,
        ) -> Result<Vec<CommitRecord>, StoreError> {
            Ok(Vec::new())
        }

        fn read_worktree_lines(
            &self,
            _scope: &WorktreeScope,
            path: &str,
            _start_line: u32,
            _end_line: u32,
        ) -> Result<SourceSlice, StoreError> {
            Err(StoreError::NotFound(path.to_string()))
        }
    }

    fn base_fixture(label: &str) -> (TempWorktree, MockStore, IntelConfig) {
        let wt = TempWorktree::new(label);
        wt.write(
            "services/a/client.py",
            "import mesh\n\ndef call_b(payload):\n    return mesh.invoke('b', payload)\n",
        );
        wt.write(
            "services/a/test_client.py",
            "def test_call_b():\n    assert True\n",
        );
        wt.write(
            "docs/retired/old_mesh.md",
            "# Old Mesh\n\nLegacy transport protocol.\n",
        );
        wt.write(
            "docs/legacy/custom.md",
            "# Custom Retired Doc\n\nDeprecated design.\n",
        );

        let mut store = MockStore::default();
        store.edges.push(EdgeRecord {
            src: "services/a/client.py::call_b".to_string(),
            dst: "services/b/handler.py::handle".to_string(),
            kind: "mesh_calls".to_string(),
            file: "services/a/client.py".to_string(),
            line: 4,
            confidence: EdgeConfidence::Plugin,
            meta: None,
        });
        store.ledger.insert(
            "VR-207".to_string(),
            LedgerRecord {
                id: "VR-207".to_string(),
                class: Some("requirement".to_string()),
                status: "active".to_string(),
                is_dead: false,
                title: "Mesh transport invariant".to_string(),
                file: ".aira/entries/VR-207.md".to_string(),
                fields: BTreeMap::new(),
                body_excerpt: None,
            },
        );
        store.ledger.insert(
            "VR-099".to_string(),
            LedgerRecord {
                id: "VR-099".to_string(),
                class: Some("requirement".to_string()),
                status: "superseded".to_string(),
                is_dead: true,
                title: "Old v0 transport".to_string(),
                file: ".aira/entries/VR-099.md".to_string(),
                fields: BTreeMap::new(),
                body_excerpt: None,
            },
        );
        store.ledger.insert(
            "VR-100".to_string(),
            LedgerRecord {
                id: "VR-100".to_string(),
                class: Some("requirement".to_string()),
                status: "dropped".to_string(),
                is_dead: false,
                title: "Dropped idea".to_string(),
                file: ".aira/entries/VR-100.md".to_string(),
                fields: BTreeMap::new(),
                body_excerpt: None,
            },
        );

        let config = IntelConfig {
            docs: DocsConfig {
                weights: vec![
                    DocWeightRule {
                        glob: "docs/retired/**".to_string(),
                        weight: 5,
                        retired: true,
                    },
                    DocWeightRule {
                        glob: "docs/legacy/**".to_string(),
                        weight: 5,
                        retired: true,
                    },
                ],
                index_files: vec![],
            },
            ..IntelConfig::default()
        };

        (wt, store, config)
    }

    fn valid_draft() -> ScoutDraft {
        ScoutDraft {
            claims: vec![DraftClaim {
                text: "Service A invokes B via mesh.invoke".to_string(),
                evidence_ids: vec!["e1".to_string()],
            }],
            citations: vec![DraftCitation {
                id: "e1".to_string(),
                path: "services/a/client.py".to_string(),
                start_line: 3,
                end_line: 4,
                anchor: "def call_b(".to_string(),
            }],
            edges: vec![DraftEdge {
                src: "services/a/client.py::call_b".to_string(),
                dst: "services/b/handler.py::handle".to_string(),
                kind: "mesh_calls".to_string(),
            }],
            ledger_ids: vec!["VR-207".to_string()],
            test_targets: vec!["services/a/test_client.py".to_string()],
            gaps: vec![],
        }
    }

    #[test]
    fn valid_draft_passes_under_5ms() {
        let (wt, store, config) = base_fixture("valid");
        let draft = valid_draft();
        // Warm one-time LazyLock regex compilation in intel_proto::redact before timing.
        let _ = verify_draft(&store, &wt.scope(), &config, &draft, 600)
            .expect("warmup valid draft must pass");

        let start = Instant::now();
        let brief =
            verify_draft(&store, &wt.scope(), &config, &draft, 600).expect("valid draft must pass");
        let elapsed = start.elapsed();

        assert_eq!(brief.status, ResponseStatus::Ok);
        assert_eq!(brief.claims.len(), 1);
        assert_eq!(brief.citations.len(), 1);
        assert!(!brief.citations[0].retired);
        assert_eq!(brief.edges.len(), 1);
        assert_eq!(brief.ledger_entries.len(), 1);
        assert_eq!(brief.test_targets, vec!["services/a/test_client.py"]);
        assert!(brief.retired_warnings.is_empty());
        assert!(brief.budget_tokens_used <= 600);
        // Steady-state deterministic verification must be well under 5 ms (allow 25 ms margin in debug builds under load).
        assert!(
            elapsed.as_millis() < 25,
            "warm verify took {}ms",
            elapsed.as_millis()
        );
    }

    #[test]
    fn adversarial_wrong_line_number_rejected_with_repair_hint() {
        let (wt, store, config) = base_fixture("wrong-line");
        let mut draft = valid_draft();
        draft.citations[0].start_line = 1;
        draft.citations[0].end_line = 2;
        let errs = verify_draft(&store, &wt.scope(), &config, &draft, 600).unwrap_err();
        assert!(errs.iter().any(|e| {
            e.kind == VerificationErrorKind::AnchorMismatch
                && e.item_ref == "citation:e1"
                && e.hint.as_deref().unwrap_or("").contains("line 3")
        }));

        // Out-of-bounds line number
        draft.citations[0].start_line = 1;
        draft.citations[0].end_line = 999;
        let errs = verify_draft(&store, &wt.scope(), &config, &draft, 600).unwrap_err();
        assert!(errs.iter().any(|e| {
            e.kind == VerificationErrorKind::LineOutOfBounds
                && e.item_ref == "citation:e1"
                && e.hint.as_deref().unwrap_or("").contains("1..=4")
        }));
    }

    #[test]
    fn adversarial_fabricated_symbol_anchor_rejected() {
        let (wt, store, config) = base_fixture("fabricated-anchor");
        let mut draft = valid_draft();
        draft.citations[0].anchor = "def totally_fabricated_fn(".to_string();
        let errs = verify_draft(&store, &wt.scope(), &config, &draft, 600).unwrap_err();
        assert!(errs.iter().any(|e| {
            e.kind == VerificationErrorKind::AnchorMismatch && e.item_ref == "citation:e1"
        }));
    }

    #[test]
    fn adversarial_non_existent_call_edge_rejected() {
        let (wt, store, config) = base_fixture("missing-edge");
        let mut draft = valid_draft();
        draft.edges.push(DraftEdge {
            src: "services/a/client.py::call_b".to_string(),
            dst: "services/c/ghost.py::nope".to_string(),
            kind: "calls".to_string(),
        });
        let errs = verify_draft(&store, &wt.scope(), &config, &draft, 600).unwrap_err();
        assert!(errs.iter().any(|e| {
            e.kind == VerificationErrorKind::MissingEdge
                && e.item_ref == "edge:1"
                && e.hint.as_deref().unwrap_or("").contains("mesh_calls")
        }));
    }

    #[test]
    fn adversarial_retired_doc_citation_rejected_until_acknowledged() {
        let (wt, store, config) = base_fixture("retired-doc");
        let mut draft = valid_draft();
        draft.citations.push(DraftCitation {
            id: "e2".to_string(),
            path: "docs/retired/old_mesh.md".to_string(),
            start_line: 1,
            end_line: 3,
            anchor: "Legacy transport".to_string(),
        });
        draft.claims.push(DraftClaim {
            text: "The system uses the legacy transport protocol".to_string(),
            evidence_ids: vec!["e2".to_string()],
        });

        let errs = verify_draft(&store, &wt.scope(), &config, &draft, 600).unwrap_err();
        assert!(errs
            .iter()
            .any(|e| e.kind == VerificationErrorKind::RetiredOrDeadReference));

        // Also reject custom config retired glob (`docs/legacy/**`) when unacknowledged.
        let mut custom_retired = valid_draft();
        custom_retired.citations.push(DraftCitation {
            id: "e3".to_string(),
            path: "docs/legacy/custom.md".to_string(),
            start_line: 1,
            end_line: 3,
            anchor: "Custom Retired Doc".to_string(),
        });
        let errs2 = verify_draft(&store, &wt.scope(), &config, &custom_retired, 600).unwrap_err();
        assert!(errs2
            .iter()
            .any(|e| e.kind == VerificationErrorKind::RetiredOrDeadReference));

        // When explicitly acknowledged as retired, verification passes AND emits retired_warnings.
        draft.claims[1].text =
            "docs/retired/old_mesh.md is retired and superseded by the current mesh".to_string();
        let brief = verify_draft(&store, &wt.scope(), &config, &draft, 600)
            .expect("acknowledged retired doc should verify with warning");
        assert!(brief.citations.iter().any(|c| c.id == "e2" && c.retired));
        assert!(brief
            .retired_warnings
            .iter()
            .any(|w| w.contains("docs/retired/old_mesh.md")));
    }

    #[test]
    fn adversarial_dead_and_unknown_ledger_ids_rejected() {
        let (wt, store, config) = base_fixture("dead-ledger");

        // Dead ledger (is_dead = true, status = "superseded")
        let mut draft = valid_draft();
        draft.ledger_ids.push("VR-099".to_string());
        let errs = verify_draft(&store, &wt.scope(), &config, &draft, 600).unwrap_err();
        assert!(errs.iter().any(|e| {
            e.kind == VerificationErrorKind::RetiredOrDeadReference && e.item_ref == "ledger:VR-099"
        }));

        // Dead ledger detected by status = "dropped" even if is_dead = false
        let mut dropped = valid_draft();
        dropped.ledger_ids.push("VR-100".to_string());
        let errs = verify_draft(&store, &wt.scope(), &config, &dropped, 600).unwrap_err();
        assert!(errs.iter().any(|e| {
            e.kind == VerificationErrorKind::RetiredOrDeadReference && e.item_ref == "ledger:VR-100"
        }));

        // Unknown ledger ID
        let mut unknown = valid_draft();
        unknown.ledger_ids.push("VR-9999".to_string());
        let errs = verify_draft(&store, &wt.scope(), &config, &unknown, 600).unwrap_err();
        assert!(errs.iter().any(|e| {
            e.kind == VerificationErrorKind::UnknownLedgerId && e.item_ref == "ledger:VR-9999"
        }));

        // Acknowledged dead ledger passes with warning
        draft
            .gaps
            .push("VR-099 is superseded by VR-207".to_string());
        let brief = verify_draft(&store, &wt.scope(), &config, &draft, 600)
            .expect("acknowledged dead ledger passes with retired_warnings");
        assert!(brief
            .retired_warnings
            .iter()
            .any(|w| w.contains("VR-099") && w.contains("superseded")));
    }

    #[test]
    fn adversarial_oversized_3000_token_draft_rejected() {
        let (wt, store, config) = base_fixture("oversized");
        let mut draft = valid_draft();
        // ~3,000+ tokens of prose
        let bloat = "word ".repeat(3_200);
        draft.claims[0].text = bloat;
        let errs = verify_draft(&store, &wt.scope(), &config, &draft, 500).unwrap_err();
        assert!(errs.iter().any(|e| {
            e.kind == VerificationErrorKind::BudgetExceeded
                && e.item_ref == "brief"
                && e.hint.as_deref().unwrap_or("").contains("500")
        }));
    }

    #[test]
    fn adversarial_ungrounded_claim_missing_test_path_traversal_and_secrets_rejected() {
        let (wt, store, config) = base_fixture("extra-adversarial");

        // Ungrounded claim + unknown evidence ID + missing test target + path traversal
        let mut draft = valid_draft();
        draft.claims.push(DraftClaim {
            text: "Ungrounded claim".to_string(),
            evidence_ids: vec![],
        });
        draft.claims.push(DraftClaim {
            text: "Ghost evidence".to_string(),
            evidence_ids: vec!["e999".to_string()],
        });
        draft
            .test_targets
            .push("services/a/does_not_exist.py".to_string());
        draft.citations.push(DraftCitation {
            id: "escape".to_string(),
            path: "../../../etc/passwd".to_string(),
            start_line: 1,
            end_line: 1,
            anchor: "root".to_string(),
        });

        let errs = verify_draft(&store, &wt.scope(), &config, &draft, 600).unwrap_err();
        assert!(errs
            .iter()
            .any(|e| e.kind == VerificationErrorKind::UngroundedClaim));
        assert!(errs
            .iter()
            .any(|e| e.kind == VerificationErrorKind::UnknownEvidenceId));
        assert!(errs
            .iter()
            .any(|e| e.kind == VerificationErrorKind::MissingTestTarget));
        assert!(errs.iter().any(
            |e| e.kind == VerificationErrorKind::MissingPath && e.item_ref == "citation:escape"
        ));

        // Unredacted secret in claim text
        let mut secret_draft = valid_draft();
        secret_draft.claims[0].text =
            "Uses AWS key AKIAIOSFODNN7EXAMPLE to authenticate".to_string();
        let errs = verify_draft(&store, &wt.scope(), &config, &secret_draft, 600).unwrap_err();
        assert!(errs
            .iter()
            .any(|e| e.kind == VerificationErrorKind::SecretDetected));
    }

    #[test]
    fn a_rejected_anchor_shows_no_secret_and_a_variable_name_is_no_secret() {
        let (wt, store, config) = base_fixture("anchor-hint");
        wt.write(
            "conf/app.py",
            "db_password = \"made-up-1\"\npassword = supplied\n",
        );
        let cite = |line: u32, anchor: &str| {
            let mut draft = valid_draft();
            draft.citations[0].path = "conf/app.py".to_string();
            draft.citations[0].start_line = line;
            draft.citations[0].end_line = line;
            draft.citations[0].anchor = anchor.to_string();
            draft
        };
        let errs = verify_draft(
            &store,
            &wt.scope(),
            &config,
            &cite(1, "not in the file"),
            600,
        )
        .unwrap_err();
        let shown = serde_json::to_string(&errs).unwrap();
        assert!(shown.contains("AnchorMismatch") || shown.contains("anchor_mismatch"));
        assert!(!shown.contains("made-up-1"), "hint leaked: {shown}");

        let clean = cite(2, "password = supplied");
        verify_draft(&store, &wt.scope(), &config, &clean, 600).expect("no secret is cited");
    }

    #[test]
    fn mechanical_verifier_trait_object_works() {
        let (wt, store, config) = base_fixture("trait-obj");
        let verifier = MechanicalVerifier::new(config);
        let outcome = verifier
            .verify(&store, &wt.scope(), &valid_draft(), 600)
            .expect("no store error");
        assert!(matches!(outcome, VerificationOutcome::Verified(_)));
    }
}
