//! PR-Replay Evaluation Runner (`run_pr_eval`) measuring `Recall@K` (K=5, 10, 20),
//! verifier first-pass & post-repair pass rates, p50/p95 latency, and mean output
//! tokens, outputting both structured JSON and a Markdown summary report.

use std::collections::{HashMap, HashSet};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::Mutex;
use std::time::Instant;

use intel_proto::{
    redact_secrets, CommitRecord, DocSection, EdgeRecord, IndexState, IntelConfig, LedgerRecord,
    ResponseStatus, ScoutParams, SourceSlice, SymbolRecord,
};
use intel_store::{IndexStore, RepoMapStats, StoreError, WorktreeScope};
use intel_verify::{normalize_rel_path, DraftVerifier, MechanicalVerifier};
use serde::{Deserialize, Serialize};

use crate::retrieval::RetrievalBundle;
use crate::scout::{LocalScoutEngine, DEFAULT_SCOUT_MAX_TOKENS};
use crate::ScoutError;

/// Historical PR fixture replayed by [`run_pr_eval`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct PrEvalCase {
    pub pr_id: String,
    pub parent_sha: String,
    pub title: String,
    pub body: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scope: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_tokens: Option<u32>,
    #[serde(default)]
    pub ground_truth_files: Vec<String>,
    #[serde(default)]
    pub ground_truth_tests: Vec<String>,
    #[serde(default)]
    pub ground_truth_ledger_ids: Vec<String>,
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Serialize, Deserialize)]
pub struct RecallAtK {
    pub recall_at_5: f64,
    pub recall_at_10: f64,
    pub recall_at_20: f64,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct PrEvalCaseResult {
    pub pr_id: String,
    pub parent_sha: String,
    pub status: ResponseStatus,
    pub retrieved_files: Vec<String>,
    pub file_recall: RecallAtK,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub test_recall: Option<RecallAtK>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ledger_recall: Option<f64>,
    pub first_pass_verified: bool,
    pub post_repair_verified: bool,
    pub retries_used: u8,
    pub latency_ms: u64,
    pub output_tokens: u32,
}

#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct PrEvalSummary {
    pub total_cases: usize,
    pub test_cases_with_gt: usize,
    pub ledger_cases_with_gt: usize,
    pub file_recall: RecallAtK,
    pub test_recall: RecallAtK,
    pub ledger_recall: f64,
    pub first_pass_rate: f64,
    pub post_repair_pass_rate: f64,
    pub p50_latency_ms: u64,
    pub p95_latency_ms: u64,
    pub mean_output_tokens: f64,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct PrEvalReport {
    pub summary: PrEvalSummary,
    pub test_cases_with_gt: usize,
    pub ledger_cases_with_gt: usize,
    pub cases: Vec<PrEvalCaseResult>,
    pub markdown: String,
}

impl PrEvalReport {
    pub fn to_json_pretty(&self) -> Result<String, serde_json::Error> {
        serde_json::to_string_pretty(self)
    }
}

/// Replays historical PR cases against `store`, `scope`, and `config`, returning
/// structured JSON-serializable metrics and a Markdown summary report.
pub fn run_pr_eval(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    config: &IntelConfig,
    pr_cases: &[PrEvalCase],
) -> Result<PrEvalReport, ScoutError> {
    let engine = LocalScoutEngine::new(config.clone())?;
    let verifier = MechanicalVerifier::new(config.clone());
    run_pr_eval_with_engine(&engine, store, &verifier, scope, pr_cases)
}

/// Replays historical PR cases using a caller-configured [`LocalScoutEngine`]
/// (e.g. with a pre-populated [`crate::VectorIndex`] or custom embedding provider).
pub fn run_pr_eval_with_engine(
    engine: &LocalScoutEngine,
    store: &dyn IndexStore,
    verifier: &dyn DraftVerifier,
    scope: &WorktreeScope,
    pr_cases: &[PrEvalCase],
) -> Result<PrEvalReport, ScoutError> {
    let mut results = Vec::with_capacity(pr_cases.len());

    for case in pr_cases {
        let question = if case.body.trim().is_empty() {
            case.title.clone()
        } else {
            format!("{}\n{}", case.title.trim(), case.body.trim())
        };
        let params = ScoutParams {
            question: question.clone(),
            scope: case.scope.clone(),
            max_tokens: Some(case.max_tokens.unwrap_or(DEFAULT_SCOUT_MAX_TOKENS)),
            scope_dir: None,
        };

        let start = Instant::now();
        let eval_store = PreCommitEvalStore::for_case(store, scope, case);
        let mut retrieval =
            engine.retrieve(&eval_store, scope, &question, case.scope.as_deref())?;
        eval_store.scrub_retrieval_bundle(scope, &mut retrieval);
        let brief = engine.scout_with_bundle(
            &eval_store,
            verifier,
            scope,
            &params,
            None,
            Some(retrieval.clone()),
        )?;
        let latency_ms = u64::try_from(start.elapsed().as_millis()).unwrap_or(u64::MAX);

        // Build ranked deduplicated retrieved file list (citations first, then test targets,
        // then hybrid retrieval candidates).
        let mut ranked_files = Vec::new();
        let mut seen = HashSet::new();
        let mut push_file = |raw: &str| {
            let norm = normalize_rel_path(raw);
            if !norm.is_empty() && seen.insert(norm.clone()) {
                ranked_files.push(norm);
            }
        };
        for cit in &brief.citations {
            push_file(&cit.path);
        }
        for edge in &brief.edges {
            push_file(&edge.file);
        }
        for target in &brief.test_targets {
            push_file(target);
        }
        for cand in &retrieval.candidates {
            push_file(&cand.path);
        }
        for target in &retrieval.test_targets {
            push_file(target);
        }

        // Ranked test targets list (brief test_targets + retrieval test_targets + ranked_files).
        let mut ranked_tests = Vec::new();
        let mut seen_tests = HashSet::new();
        for t in brief
            .test_targets
            .iter()
            .chain(retrieval.test_targets.iter())
            .chain(ranked_files.iter())
        {
            let norm = normalize_rel_path(t);
            if !norm.is_empty() && seen_tests.insert(norm.clone()) {
                ranked_tests.push(norm);
            }
        }

        let file_recall =
            compute_recall_at_k(&ranked_files, &case.ground_truth_files).unwrap_or_default();
        let test_recall = compute_recall_at_k(&ranked_tests, &case.ground_truth_tests);

        let found_ledgers: HashSet<String> = brief
            .ledger_entries
            .iter()
            .chain(retrieval.ledger_entries.iter())
            .map(|l| l.id.clone())
            .collect();
        let ledger_gt: HashSet<&str> = case
            .ground_truth_ledger_ids
            .iter()
            .map(|id| id.trim())
            .filter(|id| !id.is_empty())
            .collect();
        let ledger_recall = if ledger_gt.is_empty() {
            None
        } else {
            let hits = ledger_gt
                .iter()
                .filter(|id| found_ledgers.contains(**id))
                .count();
            Some(hits as f64 / ledger_gt.len() as f64)
        };

        let post_repair_verified = brief.status == ResponseStatus::Ok;
        let first_pass_verified = post_repair_verified && brief.retries_used == 0;

        results.push(PrEvalCaseResult {
            pr_id: case.pr_id.clone(),
            parent_sha: case.parent_sha.clone(),
            status: brief.status,
            retrieved_files: ranked_files,
            file_recall,
            test_recall,
            ledger_recall,
            first_pass_verified,
            post_repair_verified,
            retries_used: brief.retries_used,
            latency_ms,
            output_tokens: brief.budget_tokens_used,
        });
    }

    let summary = summarize_cases(&results);
    let markdown = render_markdown_report(&summary, &results);
    Ok(PrEvalReport {
        test_cases_with_gt: summary.test_cases_with_gt,
        ledger_cases_with_gt: summary.ledger_cases_with_gt,
        summary,
        cases: results,
        markdown,
    })
}

fn compute_recall_at_k(ranked: &[String], ground_truth: &[String]) -> Option<RecallAtK> {
    if ground_truth.is_empty() {
        return None;
    }
    let truth: HashSet<String> = ground_truth
        .iter()
        .map(|p| normalize_rel_path(p))
        .filter(|p| !p.is_empty())
        .collect();
    if truth.is_empty() {
        return None;
    }
    let recall_for = |k: usize| -> f64 {
        let top: HashSet<&str> = ranked.iter().take(k).map(String::as_str).collect();
        let hits = truth.iter().filter(|gt| top.contains(gt.as_str())).count();
        hits as f64 / truth.len() as f64
    };
    Some(RecallAtK {
        recall_at_5: recall_for(5),
        recall_at_10: recall_for(10),
        recall_at_20: recall_for(20),
    })
}

fn summarize_cases(cases: &[PrEvalCaseResult]) -> PrEvalSummary {
    if cases.is_empty() {
        return PrEvalSummary::default();
    }
    let n = cases.len() as f64;
    let mean = |f: fn(&PrEvalCaseResult) -> f64| -> f64 { cases.iter().map(f).sum::<f64>() / n };

    let test_gt_cases: Vec<RecallAtK> = cases.iter().filter_map(|c| c.test_recall).collect();
    let test_cases_with_gt = test_gt_cases.len();
    let test_recall = if test_cases_with_gt == 0 {
        RecallAtK::default()
    } else {
        let tn = test_cases_with_gt as f64;
        RecallAtK {
            recall_at_5: test_gt_cases.iter().map(|r| r.recall_at_5).sum::<f64>() / tn,
            recall_at_10: test_gt_cases.iter().map(|r| r.recall_at_10).sum::<f64>() / tn,
            recall_at_20: test_gt_cases.iter().map(|r| r.recall_at_20).sum::<f64>() / tn,
        }
    };

    let ledger_gt_cases: Vec<f64> = cases.iter().filter_map(|c| c.ledger_recall).collect();
    let ledger_cases_with_gt = ledger_gt_cases.len();
    let ledger_recall = if ledger_cases_with_gt == 0 {
        0.0
    } else {
        ledger_gt_cases.iter().sum::<f64>() / ledger_cases_with_gt as f64
    };

    let mut latencies: Vec<u64> = cases.iter().map(|c| c.latency_ms).collect();
    latencies.sort_unstable();
    let p50 = percentile_u64(&latencies, 0.50);
    let p95 = percentile_u64(&latencies, 0.95);

    let first_pass_count = cases.iter().filter(|c| c.first_pass_verified).count() as f64;
    let post_repair_count = cases.iter().filter(|c| c.post_repair_verified).count() as f64;
    let mean_tokens = cases.iter().map(|c| c.output_tokens as f64).sum::<f64>() / n;

    PrEvalSummary {
        total_cases: cases.len(),
        test_cases_with_gt,
        ledger_cases_with_gt,
        file_recall: RecallAtK {
            recall_at_5: mean(|c| c.file_recall.recall_at_5),
            recall_at_10: mean(|c| c.file_recall.recall_at_10),
            recall_at_20: mean(|c| c.file_recall.recall_at_20),
        },
        test_recall,
        ledger_recall,
        first_pass_rate: first_pass_count / n,
        post_repair_pass_rate: post_repair_count / n,
        p50_latency_ms: p50,
        p95_latency_ms: p95,
        mean_output_tokens: mean_tokens,
    }
}

fn percentile_u64(sorted: &[u64], pct: f64) -> u64 {
    if sorted.is_empty() {
        return 0;
    }
    let rank = ((pct * sorted.len() as f64).ceil() as usize)
        .saturating_sub(1)
        .min(sorted.len() - 1);
    sorted[rank]
}

fn render_markdown_report(summary: &PrEvalSummary, cases: &[PrEvalCaseResult]) -> String {
    let mut md = String::with_capacity(1024);
    md.push_str("# AIRA Scout PR-Replay Evaluation Report\n\n");
    md.push_str("| Metric | Value |\n|---|---|\n");
    md.push_str(&format!("| Cases | {} |\n", summary.total_cases));
    md.push_str(&format!(
        "| File Recall@5 / @10 / @20 | {:.2}% / {:.2}% / {:.2}% |\n",
        summary.file_recall.recall_at_5 * 100.0,
        summary.file_recall.recall_at_10 * 100.0,
        summary.file_recall.recall_at_20 * 100.0
    ));
    if summary.test_cases_with_gt == 0 {
        md.push_str("| Test Recall@5 / @10 / @20 | n/a (0 cases with GT) |\n");
    } else {
        md.push_str(&format!(
            "| Test Recall@5 / @10 / @20 (n={}) | {:.2}% / {:.2}% / {:.2}% |\n",
            summary.test_cases_with_gt,
            summary.test_recall.recall_at_5 * 100.0,
            summary.test_recall.recall_at_10 * 100.0,
            summary.test_recall.recall_at_20 * 100.0
        ));
    }
    if summary.ledger_cases_with_gt == 0 {
        md.push_str("| Ledger Recall | n/a (0 cases with GT) |\n");
    } else {
        md.push_str(&format!(
            "| Ledger Recall (n={}) | {:.2}% |\n",
            summary.ledger_cases_with_gt,
            summary.ledger_recall * 100.0
        ));
    }
    md.push_str(&format!(
        "| Verifier First-Pass Rate | {:.2}% |\n",
        summary.first_pass_rate * 100.0
    ));
    md.push_str(&format!(
        "| Verifier Post-Repair Pass Rate | {:.2}% |\n",
        summary.post_repair_pass_rate * 100.0
    ));
    md.push_str(&format!(
        "| Latency p50 / p95 | {} ms / {} ms |\n",
        summary.p50_latency_ms, summary.p95_latency_ms
    ));
    md.push_str(&format!(
        "| Mean Output Tokens | {:.1} |\n\n",
        summary.mean_output_tokens
    ));

    if !cases.is_empty() {
        md.push_str("## Per-PR Breakdown\n\n");
        md.push_str(
            "| PR | Parent SHA | Status | File R@5 | Test R@5 | Ledger R | Retries | Latency (ms) | Tokens |\n",
        );
        md.push_str("|---|---|---|---|---|---|---|---|---|\n");
        for c in cases {
            let short_sha: String = c.parent_sha.chars().take(8).collect();
            let test_r5 = c
                .test_recall
                .map(|r| format!("{:.2}", r.recall_at_5))
                .unwrap_or_else(|| "n/a".to_string());
            let ledger_r = c
                .ledger_recall
                .map(|r| format!("{r:.2}"))
                .unwrap_or_else(|| "n/a".to_string());
            md.push_str(&format!(
                "| {} | `{}` | {:?} | {:.2} | {} | {} | {} | {} | {} |\n",
                c.pr_id,
                short_sha,
                c.status,
                c.file_recall.recall_at_5,
                test_r5,
                ledger_r,
                c.retries_used,
                c.latency_ms,
                c.output_tokens
            ));
        }
    }
    md
}

// =============================================================================
// Leak-free historical snapshot guard (`IDX-5` / `N2`)
// =============================================================================

#[derive(Debug)]
struct ParentGitSnapshot {
    worktree_dir: PathBuf,
    /// `norm_path -> parent_blob_sha` at `case.parent_sha`.
    files_at_parent: HashMap<String, String>,
    commits_at_parent: Vec<CommitRecord>,
    /// Lazy cache of `parent_blob_sha -> Option<utf8_text>` for files modified after `parent_sha`.
    blob_cache: Mutex<HashMap<String, Option<String>>>,
}

impl ParentGitSnapshot {
    fn blob_text(&self, blob_sha: &str) -> Option<String> {
        if let Ok(guard) = self.blob_cache.lock() {
            if let Some(cached) = guard.get(blob_sha) {
                return cached.clone();
            }
        }
        let loaded = Command::new("git")
            .arg("-C")
            .arg(&self.worktree_dir)
            .env("GIT_OPTIONAL_LOCKS", "0")
            .env("GIT_TERMINAL_PROMPT", "0")
            .stdin(Stdio::null())
            .args(["cat-file", "blob", blob_sha])
            .output()
            .ok()
            .filter(|o| o.status.success())
            .map(|o| String::from_utf8_lossy(&o.stdout).into_owned());
        if let Ok(mut guard) = self.blob_cache.lock() {
            guard.insert(blob_sha.to_string(), loaded.clone());
        }
        loaded
    }

    fn file_text_at_parent(&self, path: &str) -> Option<String> {
        let norm = normalize_rel_path(path);
        let blob_sha = self.files_at_parent.get(&norm)?;
        self.blob_text(blob_sha)
    }
}

/// Read-only `IndexStore` wrapper excluding the target PR commit and any commits,
/// doc sections, ledger entries, or symbols created after `case.parent_sha`
/// (including additions inside pre-existing files!) so PR-replay evaluation measures
/// honest pre-PR retrieval with zero answer leakage.
struct PreCommitEvalStore<'a> {
    inner: &'a dyn IndexStore,
    case: &'a PrEvalCase,
    git_snapshot: Option<ParentGitSnapshot>,
    parent_timestamp: Option<i64>,
    case_commit_timestamp: Option<i64>,
}

impl<'a> PreCommitEvalStore<'a> {
    fn for_case(inner: &'a dyn IndexStore, scope: &WorktreeScope, case: &'a PrEvalCase) -> Self {
        let wt = Path::new(&scope.worktree_dir);
        let git_snapshot = load_parent_git_snapshot(wt, &case.parent_sha);

        let mut parent_timestamp = None;
        let mut case_commit_timestamp = None;
        if git_snapshot.is_none() {
            if let Ok(recent) = inner.recent_commits(scope, None, 200) {
                for c in &recent {
                    if sha_matches_ref(&c.sha, &c.short_sha, &case.parent_sha) {
                        parent_timestamp = Some(c.timestamp);
                    }
                    if is_direct_case_commit(c, case) {
                        case_commit_timestamp = Some(c.timestamp);
                    }
                }
            }
        }

        Self {
            inner,
            case,
            git_snapshot,
            parent_timestamp,
            case_commit_timestamp,
        }
    }

    fn path_existed_at_parent(&self, path: &str) -> bool {
        let Some(ref snap) = self.git_snapshot else {
            return true;
        };
        let norm = normalize_rel_path(path);
        !norm.is_empty() && snap.files_at_parent.contains_key(&norm)
    }

    fn project_symbol_to_parent(&self, mut sym: SymbolRecord) -> Option<SymbolRecord> {
        let Some(ref snap) = self.git_snapshot else {
            return Some(sym);
        };
        let norm = normalize_rel_path(&sym.file);
        let parent_blob = snap.files_at_parent.get(&norm)?;
        if sym.blob_sha.as_deref() == Some(parent_blob.as_str()) {
            return Some(sym);
        }
        let parent_text = snap.blob_text(parent_blob)?;
        if let Some(ref p) = sym.parent_symbol {
            let pt = p.trim();
            if !pt.is_empty() && !text_contains_ident_token(&parent_text, pt) {
                return None;
            }
        }
        let parent_line = locate_symbol_line_in_text(&parent_text, &sym.name, sym.start_line)?;
        let total_lines = (parent_text.lines().count() as u32).max(1);
        let span = sym.end_line.saturating_sub(sym.start_line);
        sym.start_line = parent_line;
        sym.end_line = parent_line
            .saturating_add(span)
            .min(total_lines)
            .max(parent_line);
        sym.blob_sha = Some(parent_blob.clone());
        Some(sym)
    }

    fn project_doc_section_to_parent(&self, mut sec: DocSection) -> Option<DocSection> {
        let Some(ref snap) = self.git_snapshot else {
            return Some(sec);
        };
        let norm = normalize_rel_path(&sec.path);
        let parent_blob = snap.files_at_parent.get(&norm)?;
        if sec.blob_sha.as_deref() == Some(parent_blob.as_str()) {
            return Some(sec);
        }
        let parent_text = snap.blob_text(parent_blob)?;
        let total_lines = parent_text.lines().count() as u32;
        if total_lines == 0 {
            return None;
        }
        if sec.level == 0 {
            sec.start_line = 1;
            sec.end_line = sec.end_line.min(total_lines).max(1);
            sec.blob_sha = Some(parent_blob.clone());
            return Some(sec);
        }
        let (h_start, h_end) = locate_markdown_heading_span(&parent_text, sec.level, &sec.heading)?;
        sec.start_line = h_start;
        sec.end_line = h_end.max(h_start);
        sec.blob_sha = Some(parent_blob.clone());
        Some(sec)
    }

    fn doc_section_matches_query_at_parent(
        &self,
        original_blob_sha: Option<&str>,
        projected: &DocSection,
        query: &str,
    ) -> bool {
        let Some(ref snap) = self.git_snapshot else {
            return true;
        };
        let norm = normalize_rel_path(&projected.path);
        let Some(parent_blob) = snap.files_at_parent.get(&norm) else {
            return false;
        };
        // Fast path: file unchanged since `parent_sha`, so FTS5 hit at HEAD is authentic.
        if original_blob_sha == Some(parent_blob.as_str()) {
            return true;
        }
        let Some(parent_text) = snap.blob_text(parent_blob) else {
            return false;
        };
        let tokens = split_eval_query_tokens(query);
        if tokens.is_empty() {
            return true;
        }
        let lines: Vec<&str> = parent_text.lines().collect();
        if lines.is_empty() {
            return false;
        }
        let start_idx = (projected.start_line.saturating_sub(1) as usize).min(lines.len() - 1);
        let end_idx = (projected.end_line as usize).min(lines.len());
        let slice_lower = lines[start_idx..end_idx].join("\n").to_ascii_lowercase();
        let path_lower = norm.to_ascii_lowercase();
        tokens
            .iter()
            .any(|tok| slice_lower.contains(tok.as_str()) || path_lower.contains(tok.as_str()))
    }

    fn ledger_existed_at_parent(&self, rec: &LedgerRecord) -> bool {
        let Some(ref snap) = self.git_snapshot else {
            return true;
        };
        let norm = normalize_rel_path(&rec.file);
        let Some(parent_blob) = snap.files_at_parent.get(&norm) else {
            return false;
        };
        let dedicated_name = format!("{}.md", rec.id);
        if norm == dedicated_name || norm.ends_with(&format!("/{dedicated_name}")) {
            return true;
        }
        let Some(parent_text) = snap.blob_text(parent_blob) else {
            return false;
        };
        text_contains_ledger_id(&parent_text, &rec.id)
    }

    fn edge_existed_at_parent(&self, e: &EdgeRecord) -> bool {
        let Some(ref snap) = self.git_snapshot else {
            return true;
        };
        let norm = normalize_rel_path(&e.file);
        let Some(parent_blob) = snap.files_at_parent.get(&norm) else {
            return false;
        };
        let Some((_, src_qual)) = e.src.split_once("::") else {
            return true;
        };
        let src_short = intel_store::trailing_ident_segment(src_qual);
        if src_short.is_empty() {
            return true;
        }
        let Some(parent_text) = snap.blob_text(parent_blob) else {
            return false;
        };
        text_contains_ident_token(&parent_text, src_short)
    }

    fn is_excluded_commit(&self, c: &CommitRecord) -> bool {
        if is_direct_case_commit(c, self.case) {
            return true;
        }
        if let Some(pts) = self.parent_timestamp {
            if c.timestamp > pts && !sha_matches_ref(&c.sha, &c.short_sha, &self.case.parent_sha) {
                return true;
            }
        }
        if let Some(cts) = self.case_commit_timestamp {
            if c.timestamp >= cts && !sha_matches_ref(&c.sha, &c.short_sha, &self.case.parent_sha) {
                return true;
            }
        }
        false
    }

    fn is_excluded_commit_key(&self, key: &str, title: &str) -> bool {
        let sha_part = key.strip_prefix("commit:").unwrap_or(key);
        if is_hex_prefix(&self.case.pr_id) && sha_prefix_matches(sha_part, &self.case.pr_id) {
            return true;
        }
        let case_title = self.case.title.trim();
        if !case_title.is_empty() && (title.trim() == case_title || title.ends_with(case_title)) {
            return true;
        }
        if let Some(ref snap) = self.git_snapshot {
            return !snap
                .commits_at_parent
                .iter()
                .any(|c| sha_prefix_matches(&c.sha, sha_part));
        }
        false
    }

    fn scrub_retrieval_bundle(&self, scope: &WorktreeScope, bundle: &mut RetrievalBundle) {
        bundle.commits.retain(|c| !self.is_excluded_commit(c));
        bundle.symbols = std::mem::take(&mut bundle.symbols)
            .into_iter()
            .filter_map(|s| self.project_symbol_to_parent(s))
            .collect();
        bundle.docs = std::mem::take(&mut bundle.docs)
            .into_iter()
            .filter_map(|d| self.project_doc_section_to_parent(d))
            .collect();
        bundle
            .ledger_entries
            .retain(|l| self.ledger_existed_at_parent(l));
        bundle.edges.retain(|e| self.edge_existed_at_parent(e));
        bundle.slices = std::mem::take(&mut bundle.slices)
            .into_iter()
            .filter_map(|s| {
                self.read_worktree_lines(scope, &s.path, s.start_line, s.end_line)
                    .ok()
            })
            .collect();
        bundle
            .test_targets
            .retain(|t| self.path_existed_at_parent(t));
        bundle.candidates.retain_mut(|cand| {
            if (cand.source_kind == "commit" || cand.key.starts_with("commit:"))
                && self.is_excluded_commit_key(&cand.key, &cand.title)
            {
                return false;
            }
            if !cand.path.is_empty() && !self.path_existed_at_parent(&cand.path) {
                return false;
            }
            if self.git_snapshot.is_some() {
                if let Some(lid) = cand.key.strip_prefix("ledger:") {
                    return self
                        .ledger_entry(scope, lid.trim())
                        .ok()
                        .flatten()
                        .is_some();
                }
                if let Some(rest) = cand.key.strip_prefix("doc:") {
                    if !cand.path.is_empty() {
                        let slug_opt = rest.rsplit_once(':').map(|(_, slug)| slug);
                        let secs = self.doc_sections(scope, &cand.path).unwrap_or_default();
                        let matched = secs.into_iter().find(|s| {
                            slug_opt.is_some_and(|sl| s.slug == sl) || s.heading == cand.title
                        });
                        if let Some(sec) = matched {
                            cand.start_line = sec.start_line;
                            cand.end_line = sec.end_line;
                            return true;
                        }
                        return false;
                    }
                }
                if let Some(rest) = cand.key.strip_prefix("sym:") {
                    if !cand.path.is_empty() {
                        let syms = self.symbols_in_file(scope, &cand.path).unwrap_or_default();
                        let matched = syms.into_iter().find(|s| {
                            rest == s.id
                                || rest.ends_with(&format!(":{}", s.id))
                                || s.qualified_name == cand.title
                                || s.name == cand.title
                        });
                        if let Some(sym) = matched {
                            cand.start_line = sym.start_line;
                            cand.end_line = sym.end_line;
                            return true;
                        }
                        return false;
                    }
                }
            }
            true
        });
    }
}

impl IndexStore for PreCommitEvalStore<'_> {
    fn index_state(&self, scope: &WorktreeScope) -> Result<IndexState, StoreError> {
        self.inner.index_state(scope)
    }

    fn symbols_in_file(
        &self,
        scope: &WorktreeScope,
        path: &str,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        if !self.path_existed_at_parent(path) {
            return Ok(Vec::new());
        }
        Ok(self
            .inner
            .symbols_in_file(scope, path)?
            .into_iter()
            .filter_map(|s| self.project_symbol_to_parent(s))
            .collect())
    }

    fn find_symbols(
        &self,
        scope: &WorktreeScope,
        query: &str,
        limit: usize,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        let fetch = if self.git_snapshot.is_some() {
            limit.saturating_mul(3).max(limit)
        } else {
            limit
        };
        let mut syms: Vec<SymbolRecord> = self
            .inner
            .find_symbols(scope, query, fetch)?
            .into_iter()
            .filter_map(|s| self.project_symbol_to_parent(s))
            .collect();
        syms.truncate(limit);
        Ok(syms)
    }

    fn edges_from(&self, scope: &WorktreeScope, src: &str) -> Result<Vec<EdgeRecord>, StoreError> {
        Ok(self
            .inner
            .edges_from(scope, src)?
            .into_iter()
            .filter(|e| self.edge_existed_at_parent(e))
            .collect())
    }

    fn edges_to(&self, scope: &WorktreeScope, dst: &str) -> Result<Vec<EdgeRecord>, StoreError> {
        Ok(self
            .inner
            .edges_to(scope, dst)?
            .into_iter()
            .filter(|e| self.edge_existed_at_parent(e))
            .collect())
    }

    fn doc_sections(
        &self,
        scope: &WorktreeScope,
        path: &str,
    ) -> Result<Vec<DocSection>, StoreError> {
        if !self.path_existed_at_parent(path) {
            return Ok(Vec::new());
        }
        Ok(self
            .inner
            .doc_sections(scope, path)?
            .into_iter()
            .filter_map(|d| self.project_doc_section_to_parent(d))
            .collect())
    }

    fn search_docs(
        &self,
        scope: &WorktreeScope,
        query: &str,
        limit: usize,
    ) -> Result<Vec<DocSection>, StoreError> {
        let fetch = if self.git_snapshot.is_some() {
            limit.saturating_mul(3).max(limit)
        } else {
            limit
        };
        let mut docs: Vec<DocSection> = self
            .inner
            .search_docs(scope, query, fetch)?
            .into_iter()
            .filter_map(|d| {
                let orig_blob = d.blob_sha.clone();
                let projected = self.project_doc_section_to_parent(d)?;
                if self.doc_section_matches_query_at_parent(orig_blob.as_deref(), &projected, query)
                {
                    Some(projected)
                } else {
                    None
                }
            })
            .collect();
        docs.truncate(limit);
        Ok(docs)
    }

    fn ledger_entry(
        &self,
        scope: &WorktreeScope,
        id: &str,
    ) -> Result<Option<LedgerRecord>, StoreError> {
        match self.inner.ledger_entry(scope, id)? {
            Some(rec) if self.ledger_existed_at_parent(&rec) => Ok(Some(rec)),
            _ => Ok(None),
        }
    }

    fn recent_commits(
        &self,
        scope: &WorktreeScope,
        path: Option<&str>,
        limit: usize,
    ) -> Result<Vec<CommitRecord>, StoreError> {
        if limit == 0 {
            return Ok(Vec::new());
        }
        if let Some(ref snap) = self.git_snapshot {
            let norm_p = path.map(normalize_rel_path);
            let mut out: Vec<CommitRecord> = snap
                .commits_at_parent
                .iter()
                .filter(|c| !is_direct_case_commit(c, self.case))
                .filter(|c| match &norm_p {
                    Some(p) => c.files.iter().any(|f| normalize_rel_path(f) == *p),
                    None => true,
                })
                .cloned()
                .collect();
            out.truncate(limit);
            return Ok(out);
        }

        let mut out: Vec<CommitRecord> = self
            .inner
            .recent_commits(scope, path, limit.saturating_add(32))?
            .into_iter()
            .filter(|c| !self.is_excluded_commit(c))
            .collect();
        out.truncate(limit);
        Ok(out)
    }

    fn read_worktree_lines(
        &self,
        scope: &WorktreeScope,
        path: &str,
        start_line: u32,
        end_line: u32,
    ) -> Result<SourceSlice, StoreError> {
        if !self.path_existed_at_parent(path) {
            return Err(StoreError::NotFound(path.to_string()));
        }
        if let Some(ref snap) = self.git_snapshot {
            if start_line == 0 || end_line < start_line {
                return Err(StoreError::NotFound(format!(
                    "invalid line span {start_line}..={end_line} for {path}"
                )));
            }
            let norm = normalize_rel_path(path);
            let text = snap
                .file_text_at_parent(&norm)
                .ok_or_else(|| StoreError::NotFound(path.to_string()))?;
            let lines: Vec<&str> = text.lines().collect();
            let total = lines.len() as u32;
            if total == 0 || start_line > total {
                return Err(StoreError::NotFound(format!(
                    "line {start_line} out of range (1..={total}) for {norm}"
                )));
            }
            let clamped_end = end_line.min(total);
            let slice_raw = lines[(start_line - 1) as usize..clamped_end as usize].join("\n");
            let res = redact_secrets(&slice_raw);
            return Ok(SourceSlice {
                path: norm,
                start_line,
                end_line: clamped_end,
                content: res.text,
                symbol: None,
                truncated: clamped_end < end_line,
                redacted: res.redacted,
            });
        }
        self.inner
            .read_worktree_lines(scope, path, start_line, end_line)
    }

    fn find_files(
        &self,
        scope: &WorktreeScope,
        query: &str,
        limit: usize,
    ) -> Result<Vec<String>, StoreError> {
        let fetch = if self.git_snapshot.is_some() {
            limit.saturating_mul(2).max(limit)
        } else {
            limit
        };
        let mut files: Vec<String> = self
            .inner
            .find_files(scope, query, fetch)?
            .into_iter()
            .filter(|p| self.path_existed_at_parent(p))
            .collect();
        files.truncate(limit);
        Ok(files)
    }

    fn repo_map_stats(&self, scope: &WorktreeScope) -> Result<RepoMapStats, StoreError> {
        self.inner.repo_map_stats(scope)
    }

    fn count_same_name_definitions(
        &self,
        scope: &WorktreeScope,
        short_name: &str,
    ) -> Result<usize, StoreError> {
        self.inner.count_same_name_definitions(scope, short_name)
    }
}

fn is_ident_byte(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b == b'_'
}

fn split_eval_query_tokens(query: &str) -> Vec<String> {
    let mut out = Vec::new();
    for raw in query.split(|c: char| !c.is_ascii_alphanumeric()) {
        if raw.len() < 2 {
            continue;
        }
        // Push both the full lowercase word and any camelCase sub-tokens (`>= 3` chars).
        let full = raw.to_ascii_lowercase();
        if full.len() >= 3 && !out.contains(&full) {
            out.push(full);
        }
        let mut cur = String::new();
        let chars: Vec<char> = raw.chars().collect();
        for (i, &ch) in chars.iter().enumerate() {
            if i > 0
                && ch.is_ascii_uppercase()
                && (chars[i - 1].is_ascii_lowercase()
                    || (i + 1 < chars.len() && chars[i + 1].is_ascii_lowercase()))
            {
                if cur.len() >= 3 {
                    let sub = cur.to_ascii_lowercase();
                    if !out.contains(&sub) {
                        out.push(sub);
                    }
                }
                cur.clear();
            }
            cur.push(ch);
        }
        if cur.len() >= 3 {
            let sub = cur.to_ascii_lowercase();
            if !out.contains(&sub) {
                out.push(sub);
            }
        }
    }
    out
}

fn text_contains_ident_token(haystack: &str, needle: &str) -> bool {
    let n = needle.trim();
    if n.is_empty() {
        return false;
    }
    let h_bytes = haystack.as_bytes();
    let n_bytes = n.as_bytes();
    let mut pos = 0;
    while let Some(rel) = haystack[pos..].find(n) {
        let start = pos + rel;
        let end = start + n_bytes.len();
        let before_ok = start == 0 || !is_ident_byte(h_bytes[start - 1]);
        let after_ok = end >= h_bytes.len() || !is_ident_byte(h_bytes[end]);
        if before_ok && after_ok {
            return true;
        }
        pos = start + 1;
        while pos < h_bytes.len() && !haystack.is_char_boundary(pos) {
            pos += 1;
        }
    }
    false
}

fn is_ledger_token_byte(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b == b'-' || b == b'_'
}

fn text_contains_ledger_id(haystack: &str, ledger_id: &str) -> bool {
    let n = ledger_id.trim();
    if n.is_empty() {
        return false;
    }
    let h_bytes = haystack.as_bytes();
    let n_bytes = n.as_bytes();
    let mut pos = 0;
    while let Some(rel) = haystack[pos..].find(n) {
        let start = pos + rel;
        let end = start + n_bytes.len();
        let before_ok = start == 0 || !is_ledger_token_byte(h_bytes[start - 1]);
        let after_ok = end >= h_bytes.len() || !is_ledger_token_byte(h_bytes[end]);
        if before_ok && after_ok {
            return true;
        }
        pos = start + 1;
        while pos < h_bytes.len() && !haystack.is_char_boundary(pos) {
            pos += 1;
        }
    }
    false
}

fn locate_symbol_line_in_text(text: &str, sym_name: &str, approx_line: u32) -> Option<u32> {
    let mut best_def: Option<(u32, u32)> = None;
    let mut best_any: Option<(u32, u32)> = None;
    for (idx, line) in text.lines().enumerate() {
        if !text_contains_ident_token(line, sym_name) {
            continue;
        }
        let ln = (idx as u32) + 1;
        let dist = ln.abs_diff(approx_line.max(1));
        let trimmed = line.trim_start();
        let looks_like_def = [
            "fn ",
            "pub fn ",
            "pub(crate) fn ",
            "async fn ",
            "pub async fn ",
            "func ",
            "def ",
            "async def ",
            "class ",
            "struct ",
            "pub struct ",
            "enum ",
            "pub enum ",
            "trait ",
            "pub trait ",
            "type ",
            "interface ",
            "const ",
            "pub const ",
            "var ",
            "let ",
            "export ",
        ]
        .iter()
        .any(|kw| trimmed.starts_with(kw) || trimmed.contains(&format!(" {kw}")));

        if looks_like_def && best_def.is_none_or(|(_, d)| dist < d) {
            best_def = Some((ln, dist));
        }
        if best_any.is_none_or(|(_, d)| dist < d) {
            best_any = Some((ln, dist));
        }
    }
    best_def.or(best_any).map(|(ln, _)| ln)
}

fn locate_markdown_heading_span(
    text: &str,
    target_level: u8,
    target_heading: &str,
) -> Option<(u32, u32)> {
    let lines: Vec<&str> = text.lines().collect();
    let total_lines = lines.len() as u32;
    if total_lines == 0 {
        return None;
    }

    let mut headings: Vec<(u8, String, u32)> = Vec::new();
    let mut fence: Option<(char, usize)> = None;
    for (idx, raw_line) in lines.iter().enumerate() {
        let trimmed_start = raw_line.trim_start_matches(' ');
        let leading_spaces = raw_line.len() - trimmed_start.len();
        if leading_spaces <= 3 {
            if let Some((fchar, flen)) = fence {
                let run = trimmed_start.chars().take_while(|&c| c == fchar).count();
                if run >= flen && trimmed_start[run..].trim().is_empty() {
                    fence = None;
                    continue;
                }
            } else {
                let tick_run = trimmed_start.chars().take_while(|&c| c == '`').count();
                let tilde_run = trimmed_start.chars().take_while(|&c| c == '~').count();
                if tick_run >= 3 {
                    fence = Some(('`', tick_run));
                    continue;
                } else if tilde_run >= 3 {
                    fence = Some(('~', tilde_run));
                    continue;
                }
            }
        }
        if fence.is_some() || leading_spaces > 3 {
            continue;
        }
        let hashes = trimmed_start.chars().take_while(|&c| c == '#').count();
        if (1..=6).contains(&hashes) {
            let after = &trimmed_start[hashes..];
            if after.is_empty() || after.starts_with(' ') || after.starts_with('\t') {
                let mut clean = after.trim();
                if let Some(without_trail) = clean
                    .trim_end_matches('#')
                    .strip_suffix(' ')
                    .map(str::trim_end)
                {
                    clean = without_trail;
                } else if clean.chars().all(|c| c == '#') {
                    clean = "";
                }
                if !clean.is_empty() {
                    headings.push((hashes as u8, clean.to_string(), (idx as u32) + 1));
                }
            }
        }
    }

    let wanted = target_heading.trim();
    let pos = headings
        .iter()
        .position(|(lvl, h, _)| *lvl == target_level && h == wanted)
        .or_else(|| headings.iter().position(|(_, h, _)| h == wanted))?;
    let (h_lvl, _, h_start) = headings[pos];
    let h_end = headings[pos + 1..]
        .iter()
        .find(|(next_lvl, _, _)| *next_lvl <= h_lvl)
        .map(|(_, _, next_start)| next_start.saturating_sub(1))
        .unwrap_or(total_lines)
        .max(h_start);
    Some((h_start, h_end))
}

fn is_hex_prefix(s: &str) -> bool {
    let t = s.trim();
    t.len() >= 7 && t.chars().all(|c| c.is_ascii_hexdigit())
}

fn sha_prefix_matches(a: &str, b: &str) -> bool {
    let al = a.trim().to_ascii_lowercase();
    let bl = b.trim().to_ascii_lowercase();
    if al.len() < 7 || bl.len() < 7 {
        return false;
    }
    al.starts_with(&bl) || bl.starts_with(&al)
}

fn sha_matches_ref(sha: &str, short_sha: &str, reference: &str) -> bool {
    if !is_hex_prefix(reference) {
        return false;
    }
    sha_prefix_matches(sha, reference)
        || (!short_sha.is_empty() && sha_prefix_matches(short_sha, reference))
}

fn is_direct_case_commit(c: &CommitRecord, case: &PrEvalCase) -> bool {
    if is_hex_prefix(&case.pr_id) && sha_matches_ref(&c.sha, &c.short_sha, &case.pr_id) {
        return true;
    }
    let title = case.title.trim();
    !title.is_empty() && c.subject.trim() == title
}

fn load_parent_git_snapshot(worktree_dir: &Path, parent_sha: &str) -> Option<ParentGitSnapshot> {
    let rev = parent_sha.trim();
    if !is_hex_prefix(rev) || !worktree_dir.exists() {
        return None;
    }

    let check = Command::new("git")
        .arg("-C")
        .arg(worktree_dir)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .stdin(Stdio::null())
        .args(["cat-file", "-t", rev])
        .output()
        .ok()?;
    if !check.status.success() || String::from_utf8_lossy(&check.stdout).trim() != "commit" {
        return None;
    }

    let tree_out = Command::new("git")
        .arg("-C")
        .arg(worktree_dir)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .stdin(Stdio::null())
        .args(["ls-tree", "-r", "-z", rev])
        .output()
        .ok()?;
    if !tree_out.status.success() {
        return None;
    }
    let mut files_at_parent: HashMap<String, String> = HashMap::new();
    for entry in tree_out.stdout.split(|&b| b == 0) {
        if entry.is_empty() {
            continue;
        }
        // Format: `<mode> <type> <blob_sha>\t<path>`
        let Some(tab_pos) = entry.iter().position(|&b| b == b'\t') else {
            continue;
        };
        let meta = String::from_utf8_lossy(&entry[..tab_pos]);
        let raw_path = String::from_utf8_lossy(&entry[tab_pos + 1..]);
        let mut parts = meta.split_whitespace();
        let _mode = parts.next().unwrap_or("");
        let kind = parts.next().unwrap_or("");
        let blob_sha = parts.next().unwrap_or("");
        if kind == "blob" && !blob_sha.is_empty() {
            let norm = normalize_rel_path(&raw_path);
            if !norm.is_empty() {
                files_at_parent.insert(norm, blob_sha.to_string());
            }
        }
    }

    let log_out = Command::new("git")
        .arg("-C")
        .arg(worktree_dir)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .stdin(Stdio::null())
        .args([
            "log",
            "-n25",
            "--name-only",
            "--format=---AIRA-COMMIT---%x00%H%x00%h%x00%an%x00%at%x00%s",
            rev,
        ])
        .output()
        .ok();

    let mut commits_at_parent = Vec::new();
    if let Some(out) = log_out.filter(|o| o.status.success()) {
        let text = String::from_utf8_lossy(&out.stdout);
        for line in text.lines() {
            if let Some(rest) = line.strip_prefix("---AIRA-COMMIT---\0") {
                let parts: Vec<&str> = rest.splitn(5, '\0').collect();
                if parts.len() == 5 {
                    let subject = parts[4].to_string();
                    let ledger_ids = crate::retrieval::extract_ledger_ids(&subject);
                    commits_at_parent.push(CommitRecord {
                        sha: parts[0].to_string(),
                        short_sha: parts[1].to_string(),
                        author: parts[2].to_string(),
                        timestamp: parts[3].parse::<i64>().unwrap_or(0),
                        subject,
                        files: Vec::new(),
                        ledger_ids,
                    });
                }
            } else {
                let trimmed = line.trim();
                if !trimmed.is_empty() {
                    if let Some(last) = commits_at_parent.last_mut() {
                        last.files.push(trimmed.to_string());
                    }
                }
            }
        }
    }

    Some(ParentGitSnapshot {
        worktree_dir: worktree_dir.to_path_buf(),
        files_at_parent,
        commits_at_parent,
        blob_cache: Mutex::new(HashMap::new()),
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Arc;
    use std::time::Instant;

    use crate::retrieval::{
        EmbeddingProvider, InMemoryVectorIndex, RetrievalError, VectorIndex, VectorItem,
    };

    struct ZeroEmbedder;
    impl EmbeddingProvider for ZeroEmbedder {
        fn embed(
            &self,
            texts: &[String],
            _deadline: Instant,
        ) -> Result<Vec<Vec<f32>>, RetrievalError> {
            Ok(texts.iter().map(|_| vec![1.0, 0.0]).collect())
        }
    }

    #[derive(Default)]
    struct LeakProbeStore {
        commits: Vec<CommitRecord>,
    }

    impl IndexStore for LeakProbeStore {
        fn index_state(&self, _scope: &WorktreeScope) -> Result<IndexState, StoreError> {
            Ok(IndexState::ready("deadbeef", 0))
        }
        fn symbols_in_file(
            &self,
            _scope: &WorktreeScope,
            _path: &str,
        ) -> Result<Vec<SymbolRecord>, StoreError> {
            Ok(vec![])
        }
        fn find_symbols(
            &self,
            _scope: &WorktreeScope,
            _query: &str,
            _limit: usize,
        ) -> Result<Vec<SymbolRecord>, StoreError> {
            Ok(vec![])
        }
        fn edges_from(
            &self,
            _scope: &WorktreeScope,
            _src: &str,
        ) -> Result<Vec<EdgeRecord>, StoreError> {
            Ok(vec![])
        }
        fn edges_to(
            &self,
            _scope: &WorktreeScope,
            _dst: &str,
        ) -> Result<Vec<EdgeRecord>, StoreError> {
            Ok(vec![])
        }
        fn doc_sections(
            &self,
            _scope: &WorktreeScope,
            _path: &str,
        ) -> Result<Vec<DocSection>, StoreError> {
            Ok(vec![])
        }
        fn search_docs(
            &self,
            _scope: &WorktreeScope,
            _query: &str,
            _limit: usize,
        ) -> Result<Vec<DocSection>, StoreError> {
            Ok(vec![])
        }
        fn ledger_entry(
            &self,
            _scope: &WorktreeScope,
            _id: &str,
        ) -> Result<Option<LedgerRecord>, StoreError> {
            Ok(None)
        }
        fn recent_commits(
            &self,
            _scope: &WorktreeScope,
            _path: Option<&str>,
            limit: usize,
        ) -> Result<Vec<CommitRecord>, StoreError> {
            let mut out = self.commits.clone();
            out.truncate(limit);
            Ok(out)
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

    #[test]
    fn pr_eval_excludes_target_pr_commit_and_post_parent_commits_from_top_k() {
        // Store contains ONLY the PR's own commit and a later commit touching
        // `secret/leaked_answer.rs` (zero symbols, zero docs, zero files matching).
        // Before IDX-5/N2 fix, `recent_commits` + `commit:<sha>` vectors leaked
        // `secret/leaked_answer.rs` straight into top-K with 100% fake Recall!
        let pr_sha = "abcdef1234567890abcdef1234567890abcdef12";
        let parent_sha = "1111111122222222333333334444444455555555";
        let later_sha = "fedcba9876543210fedcba9876543210fedcba98";

        let store = LeakProbeStore {
            commits: vec![
                CommitRecord {
                    sha: later_sha.to_string(),
                    short_sha: "fedcba98".to_string(),
                    author: "dev".to_string(),
                    timestamp: 2_000,
                    subject: "Follow-up tweak after PR".to_string(),
                    files: vec!["secret/post_parent_leak.rs".to_string()],
                    ledger_ids: vec![],
                },
                CommitRecord {
                    sha: pr_sha.to_string(),
                    short_sha: "abcdef12".to_string(),
                    author: "dev".to_string(),
                    timestamp: 1_500,
                    subject: "feat: implement invisible gizmo".to_string(),
                    files: vec!["secret/leaked_answer.rs".to_string()],
                    ledger_ids: vec![],
                },
                CommitRecord {
                    sha: parent_sha.to_string(),
                    short_sha: "11111111".to_string(),
                    author: "dev".to_string(),
                    timestamp: 1_000,
                    subject: "chore: unrelated base commit".to_string(),
                    files: vec!["README.md".to_string()],
                    ledger_ids: vec![],
                },
            ],
        };

        // Even if a stale `commit:<sha>` vector item were still in a VectorIndex,
        // it must ALSO be blocked from leaking into top-K!
        let vindex = Arc::new(InMemoryVectorIndex::new_f16());
        vindex.upsert_f32(
            VectorItem {
                id: format!("commit:{pr_sha}"),
                path: "secret/leaked_answer.rs".to_string(),
                start_line: 1,
                end_line: 1,
                kind: "commit".to_string(),
                preview: "files: secret/leaked_answer.rs".to_string(),
            },
            &[1.0, 0.0],
        );

        let cfg = IntelConfig::default();
        let engine = LocalScoutEngine::new(cfg.clone())
            .unwrap()
            .with_embedding_provider(Arc::new(ZeroEmbedder))
            .with_vector_index(vindex);
        let verifier = MechanicalVerifier::new(cfg);
        let scope = WorktreeScope::new("/nonexistent/.git", "/nonexistent");

        let cases = vec![PrEvalCase {
            pr_id: pr_sha[..12].to_string(),
            parent_sha: parent_sha.to_string(),
            title: "feat: implement invisible gizmo".to_string(),
            body: String::new(),
            scope: None,
            max_tokens: Some(400),
            ground_truth_files: vec![
                "secret/leaked_answer.rs".to_string(),
                "secret/post_parent_leak.rs".to_string(),
            ],
            ground_truth_tests: vec![],
            ground_truth_ledger_ids: vec![],
        }];

        let report =
            run_pr_eval_with_engine(&engine, &store, &verifier, &scope, &cases).expect("eval");
        assert_eq!(report.cases.len(), 1);
        let res = &report.cases[0];
        assert!(
            !res.retrieved_files
                .contains(&"secret/leaked_answer.rs".to_string()),
            "PR's own commit leaked into retrieved_files: {:?}",
            res.retrieved_files
        );
        assert!(
            !res.retrieved_files
                .contains(&"secret/post_parent_leak.rs".to_string()),
            "Post-parent commit leaked into retrieved_files: {:?}",
            res.retrieved_files
        );
        assert_eq!(res.file_recall.recall_at_20, 0.0);
    }

    #[test]
    fn pr_eval_blocks_post_parent_symbols_docs_and_ledgers_inside_existing_files() {
        use intel_store::{IndexWriter, SqliteIndexStore};
        use std::collections::BTreeMap;
        use std::fs;

        struct MultiLedgerOverlayStore {
            sqlite: SqliteIndexStore,
            extra_ledgers: HashMap<String, LedgerRecord>,
        }

        impl IndexStore for MultiLedgerOverlayStore {
            fn index_state(&self, scope: &WorktreeScope) -> Result<IndexState, StoreError> {
                self.sqlite.index_state(scope)
            }
            fn symbols_in_file(
                &self,
                scope: &WorktreeScope,
                path: &str,
            ) -> Result<Vec<SymbolRecord>, StoreError> {
                self.sqlite.symbols_in_file(scope, path)
            }
            fn find_symbols(
                &self,
                scope: &WorktreeScope,
                query: &str,
                limit: usize,
            ) -> Result<Vec<SymbolRecord>, StoreError> {
                self.sqlite.find_symbols(scope, query, limit)
            }
            fn edges_from(
                &self,
                scope: &WorktreeScope,
                src: &str,
            ) -> Result<Vec<EdgeRecord>, StoreError> {
                self.sqlite.edges_from(scope, src)
            }
            fn edges_to(
                &self,
                scope: &WorktreeScope,
                dst: &str,
            ) -> Result<Vec<EdgeRecord>, StoreError> {
                self.sqlite.edges_to(scope, dst)
            }
            fn doc_sections(
                &self,
                scope: &WorktreeScope,
                path: &str,
            ) -> Result<Vec<DocSection>, StoreError> {
                self.sqlite.doc_sections(scope, path)
            }
            fn search_docs(
                &self,
                scope: &WorktreeScope,
                query: &str,
                limit: usize,
            ) -> Result<Vec<DocSection>, StoreError> {
                self.sqlite.search_docs(scope, query, limit)
            }
            fn ledger_entry(
                &self,
                scope: &WorktreeScope,
                id: &str,
            ) -> Result<Option<LedgerRecord>, StoreError> {
                if let Some(rec) = self.extra_ledgers.get(id) {
                    return Ok(Some(rec.clone()));
                }
                self.sqlite.ledger_entry(scope, id)
            }
            fn recent_commits(
                &self,
                scope: &WorktreeScope,
                path: Option<&str>,
                limit: usize,
            ) -> Result<Vec<CommitRecord>, StoreError> {
                self.sqlite.recent_commits(scope, path, limit)
            }
            fn read_worktree_lines(
                &self,
                scope: &WorktreeScope,
                path: &str,
                start_line: u32,
                end_line: u32,
            ) -> Result<SourceSlice, StoreError> {
                self.sqlite
                    .read_worktree_lines(scope, path, start_line, end_line)
            }
            fn find_files(
                &self,
                scope: &WorktreeScope,
                query: &str,
                limit: usize,
            ) -> Result<Vec<String>, StoreError> {
                self.sqlite.find_files(scope, query, limit)
            }
        }

        let dir = std::env::temp_dir().join(format!(
            "aira-intel-eval-in-file-leak-{}-{:?}",
            std::process::id(),
            std::thread::current().id()
        ));
        let _ = fs::remove_dir_all(&dir);
        let repo = dir.join("repo");
        let cache = dir.join("cache");
        fs::create_dir_all(&repo).expect("mkdir repo");

        let git = |args: &[&str]| -> String {
            let out = Command::new("git")
                .arg("-C")
                .arg(&repo)
                .env("GIT_OPTIONAL_LOCKS", "0")
                .env("GIT_TERMINAL_PROMPT", "0")
                .args(args)
                .output()
                .expect("git");
            assert!(
                out.status.success(),
                "git {:?} failed: {}",
                args,
                String::from_utf8_lossy(&out.stderr)
            );
            String::from_utf8_lossy(&out.stdout).trim().to_string()
        };

        git(&["init", "-b", "main"]);
        git(&["config", "user.email", "eval@aira.local"]);
        git(&["config", "user.name", "Eval Test"]);

        // Commit 1 (`parent_sha`): create pre-existing `pkg/client.go`, `CLAUDE.md`, and `docs/ledger/verification.md`.
        fs::create_dir_all(repo.join("pkg")).unwrap();
        fs::create_dir_all(repo.join("docs/ledger")).unwrap();
        fs::write(
            repo.join("pkg/client.go"),
            "package pkg\n\nfunc LegacyDial() int {\n\treturn 1\n}\n",
        )
        .unwrap();
        fs::write(
            repo.join("CLAUDE.md"),
            "# Guide\n\nPreExistingOperationalRule details.\n",
        )
        .unwrap();
        fs::write(
            repo.join("docs/ledger/verification.md"),
            "# Verification Ledger\n\n| VR-100 | active | Baseline check |\n",
        )
        .unwrap();
        // Seed `00_bootstrap.txt` so Commit 1's `commit.files.first()` in `git log --name-only`
        // is `00_bootstrap.txt` rather than `CLAUDE.md`.
        fs::write(repo.join("00_bootstrap.txt"), "bootstrap\n").unwrap();
        git(&["add", "."]);
        git(&["commit", "-m", "chore: baseline parent commit"]);
        let parent_sha = git(&["rev-parse", "HEAD"]);

        // Commit 2 (`pr_sha` at HEAD): modify ALL THREE pre-existing files in place!
        // - Prepend 25 comment lines in `pkg/client.go` (shifting `LegacyDial` down!) AND add `CanonicalizePath`.
        // - Append `## LeakFreeSection` to `CLAUDE.md`.
        // - Append `VR-251` to `docs/ledger/verification.md`.
        let mut shifted_go = String::from("package pkg\n");
        for i in 1..=25 {
            shifted_go.push_str(&format!("// header shift line {i}\n"));
        }
        shifted_go.push_str(
            "\nfunc LegacyDial() int {\n\treturn 1\n}\n\nfunc CanonicalizePath() string {\n\treturn \"/\"\n}\n",
        );
        fs::write(repo.join("pkg/client.go"), shifted_go).unwrap();
        fs::write(
            repo.join("CLAUDE.md"),
            "# Guide\n\nPreExistingOperationalRule details.\n\n## LeakFreeSection\n\nZebraQuantumPayload details.\n",
        )
        .unwrap();
        fs::write(
            repo.join("docs/ledger/verification.md"),
            "# Verification Ledger\n\n| VR-100 | active | Baseline check |\n| VR-251 | active | Post-parent leaked rule |\n",
        )
        .unwrap();
        git(&["add", "."]);
        git(&["commit", "-m", "feat: add CanonicalizePath and VR-251"]);
        let pr_sha = git(&["rev-parse", "HEAD"]);

        let common = fs::canonicalize(repo.join(".git"))
            .unwrap()
            .to_string_lossy()
            .into_owned();
        let scope = WorktreeScope::new(common, repo.to_string_lossy());
        let mut sqlite = SqliteIndexStore::with_cache_dir(&cache);
        sqlite.sync(&scope, false).expect("sync at HEAD");

        // Confirm HEAD store genuinely contains the post-parent symbol and doc section
        // (including enclosing `# Guide` + `## LeakFreeSection` in `CLAUDE.md`).
        assert_eq!(
            sqlite
                .find_symbols(&scope, "CanonicalizePath", 5)
                .unwrap()
                .len(),
            1
        );
        let head_doc_hits = sqlite
            .search_docs(&scope, "ZebraQuantumPayload", 5)
            .unwrap();
        assert!(
            head_doc_hits.iter().any(|d| d.path == "CLAUDE.md"),
            "expected CLAUDE.md in HEAD search_docs, got {head_doc_hits:?}"
        );

        let mut extra_ledgers = HashMap::new();
        extra_ledgers.insert(
            "VR-100".to_string(),
            LedgerRecord {
                id: "VR-100".to_string(),
                class: Some("verification".to_string()),
                status: "active".to_string(),
                is_dead: false,
                title: "Baseline check".to_string(),
                file: "docs/ledger/verification.md".to_string(),
                fields: BTreeMap::new(),
                body_excerpt: Some("VR-100 Baseline check".to_string()),
            },
        );
        extra_ledgers.insert(
            "VR-251".to_string(),
            LedgerRecord {
                id: "VR-251".to_string(),
                class: Some("verification".to_string()),
                status: "active".to_string(),
                is_dead: false,
                title: "Post-parent leaked rule".to_string(),
                file: "docs/ledger/verification.md".to_string(),
                fields: BTreeMap::new(),
                body_excerpt: Some("VR-251 Post-parent leaked rule".to_string()),
            },
        );
        let store = MultiLedgerOverlayStore {
            sqlite,
            extra_ledgers,
        };

        struct SemanticRoutingEmbedder;
        impl crate::retrieval::EmbeddingProvider for SemanticRoutingEmbedder {
            fn embed(
                &self,
                texts: &[String],
                _deadline: std::time::Instant,
            ) -> Result<Vec<Vec<f32>>, crate::retrieval::RetrievalError> {
                Ok(texts
                    .iter()
                    .map(|t| {
                        if t.contains("socket_handshake_semantic") {
                            vec![0.0, 1.0]
                        } else {
                            vec![1.0, 0.0]
                        }
                    })
                    .collect())
            }
        }

        // Seed `InMemoryVectorIndex` with `SqliteVectorIndexAdapter`-shaped canonical HEAD keys
        // (`sym:<file>:<head_line>:<sym_id>` and `doc:<path>:<head_line>:<slug>`) for both
        // post-parent additions AND the line-shifted pre-existing symbol `LegacyDial` (line 28 at HEAD,
        // line 3 at `parent_sha`).
        let vindex = Arc::new(InMemoryVectorIndex::new_f16());
        vindex.upsert_f32(
            VectorItem {
                id: "sym:pkg/client.go:32:pkg/client.go::CanonicalizePath".to_string(),
                path: "pkg/client.go".to_string(),
                start_line: 32,
                end_line: 34,
                kind: "symbol".to_string(),
                preview: "func CanonicalizePath() string".to_string(),
            },
            &[1.0, 0.0],
        );
        vindex.upsert_f32(
            VectorItem {
                id: "doc:CLAUDE.md:5:leakfreesection".to_string(),
                path: "CLAUDE.md".to_string(),
                start_line: 5,
                end_line: 7,
                kind: "doc".to_string(),
                preview: "LeakFreeSection ZebraQuantumPayload".to_string(),
            },
            &[1.0, 0.0],
        );
        vindex.upsert_f32(
            VectorItem {
                id: "ledger:VR-251".to_string(),
                path: "docs/ledger/verification.md".to_string(),
                start_line: 4,
                end_line: 4,
                kind: "ledger".to_string(),
                preview: "VR-251 Post-parent leaked rule".to_string(),
            },
            &[1.0, 0.0],
        );
        vindex.upsert_f32(
            VectorItem {
                id: "sym:pkg/client.go:28:pkg/client.go::LegacyDial".to_string(),
                path: "pkg/client.go".to_string(),
                start_line: 28,
                end_line: 30,
                kind: "symbol".to_string(),
                preview: "func LegacyDial() int".to_string(),
            },
            &[0.0, 1.0],
        );

        let cfg = IntelConfig::default();
        let engine = LocalScoutEngine::new(cfg.clone())
            .unwrap()
            .with_embedding_provider(Arc::new(SemanticRoutingEmbedder))
            .with_vector_index(vindex);
        let verifier = MechanicalVerifier::new(cfg);

        // Case 1 (No false-pass leakage): querying ONLY post-parent identifiers/sections/ledger IDs
        // added inside pre-existing files MUST NOT leak `pkg/client.go`, `CLAUDE.md`, or `VR-251`!
        let leak_case = PrEvalCase {
            pr_id: pr_sha[..12].to_string(),
            parent_sha: parent_sha.clone(),
            title: "CanonicalizePath LeakFreeSection ZebraQuantumPayload VR-251".to_string(),
            body: String::new(),
            scope: None,
            max_tokens: Some(500),
            ground_truth_files: vec!["pkg/client.go".to_string(), "CLAUDE.md".to_string()],
            ground_truth_tests: vec![],
            ground_truth_ledger_ids: vec!["VR-251".to_string()],
        };
        // Case 2 (No false-fail suppression): pre-existing symbols (`LegacyDial`, even shifted by 25 lines
        // at HEAD!), pre-existing doc headings (`Guide`), and pre-existing ledger rows (`VR-100`) inside
        // those EXACT SAME modified files MUST still be retrieved and pass mechanical line verification!
        let honest_case = PrEvalCase {
            pr_id: pr_sha[..12].to_string(),
            parent_sha: parent_sha.clone(),
            title: "LegacyDial PreExistingOperationalRule VR-100".to_string(),
            body: String::new(),
            scope: None,
            max_tokens: Some(500),
            ground_truth_files: vec!["pkg/client.go".to_string(), "CLAUDE.md".to_string()],
            ground_truth_tests: vec![],
            ground_truth_ledger_ids: vec!["VR-100".to_string()],
        };
        // Case 3 (P1-1 vector-only line-shift regression): semantic query with ZERO FTS overlap
        // retrieves `LegacyDial` strictly via `SqliteVectorIndexAdapter` canonical key
        // `sym:pkg/client.go:28:pkg/client.go::LegacyDial` and projects it back to `parent_sha` line 3!
        let vector_shifted_case = PrEvalCase {
            pr_id: pr_sha[..12].to_string(),
            parent_sha: parent_sha.clone(),
            title: "socket_handshake_semantic".to_string(),
            body: String::new(),
            scope: None,
            max_tokens: Some(500),
            ground_truth_files: vec!["pkg/client.go".to_string()],
            ground_truth_tests: vec![],
            ground_truth_ledger_ids: vec![],
        };

        let report = run_pr_eval_with_engine(
            &engine,
            &store,
            &verifier,
            &scope,
            &[leak_case, honest_case.clone(), vector_shifted_case],
        )
        .expect("eval report");
        assert_eq!(report.cases.len(), 3);

        let vec_shifted_res = &report.cases[2];
        assert!(
            vec_shifted_res
                .retrieved_files
                .contains(&"pkg/client.go".to_string()),
            "vector hit sym:pkg/client.go:28:pkg/client.go::LegacyDial was dropped on line-shifted file: {:?}",
            vec_shifted_res.retrieved_files
        );
        assert_eq!(vec_shifted_res.file_recall.recall_at_5, 1.0);

        let leak_res = &report.cases[0];
        assert!(
            !leak_res
                .retrieved_files
                .contains(&"pkg/client.go".to_string()),
            "post-parent symbol CanonicalizePath inside existing pkg/client.go leaked: {:?}",
            leak_res.retrieved_files
        );
        assert!(
            !leak_res.retrieved_files.contains(&"CLAUDE.md".to_string()),
            "post-parent doc section LeakFreeSection inside existing CLAUDE.md leaked: {:?}",
            leak_res.retrieved_files
        );
        assert_eq!(
            leak_res.ledger_recall,
            Some(0.0),
            "post-parent ledger VR-251 inside existing verification.md leaked"
        );

        let honest_res = &report.cases[1];
        assert!(
            honest_res
                .retrieved_files
                .contains(&"pkg/client.go".to_string()),
            "pre-existing LegacyDial in modified pkg/client.go was falsely suppressed: {:?}",
            honest_res.retrieved_files
        );
        assert!(
            honest_res
                .retrieved_files
                .contains(&"CLAUDE.md".to_string()),
            "pre-existing # Guide in modified CLAUDE.md was falsely suppressed: {:?}",
            honest_res.retrieved_files
        );
        assert_eq!(
            honest_res.ledger_recall,
            Some(1.0),
            "pre-existing VR-100 in modified verification.md was falsely suppressed"
        );
        assert_eq!(honest_res.status, ResponseStatus::PartialFactsOnly);

        // Verify `PreCommitEvalStore` relocated `LegacyDial` from shifted HEAD line 28 back to
        // `parent_sha` line 3 and slices `parent_sha` blob content rather than HEAD disk!
        let eval_store = PreCommitEvalStore::for_case(&store, &scope, &honest_case);
        let projected_syms = eval_store.find_symbols(&scope, "LegacyDial", 5).unwrap();
        assert_eq!(projected_syms.len(), 1);
        assert_eq!(projected_syms[0].start_line, 3);
        let parent_slice = eval_store
            .read_worktree_lines(
                &scope,
                "pkg/client.go",
                projected_syms[0].start_line,
                projected_syms[0].end_line,
            )
            .unwrap();
        assert!(parent_slice.content.contains("func LegacyDial()"));
        assert!(!parent_slice.content.contains("CanonicalizePath"));

        drop(store);
        let _ = fs::remove_dir_all(&dir);
    }
}
