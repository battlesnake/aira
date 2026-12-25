//! PR-Replay Evaluation Runner (`run_pr_eval`) measuring `Recall@K` (K=5, 10, 20),
//! verifier first-pass & post-repair pass rates, p50/p95 latency, and mean output
//! tokens, outputting both structured JSON and a Markdown summary report.

use std::collections::HashSet;
use std::path::Path;
use std::process::{Command, Stdio};
use std::time::Instant;

use intel_proto::{
    CommitRecord, DocSection, EdgeRecord, IndexState, IntelConfig, LedgerRecord, ResponseStatus,
    ScoutParams, SourceSlice, SymbolRecord,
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
        eval_store.scrub_retrieval_bundle(&mut retrieval);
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
    files_at_parent: HashSet<String>,
    commits_at_parent: Vec<CommitRecord>,
}

/// Read-only `IndexStore` wrapper excluding the target PR commit and any commits,
/// doc sections, ledger entries, or symbols created after `case.parent_sha` so
/// PR-replay evaluation measures honest pre-PR retrieval with zero answer leakage.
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
        !norm.is_empty() && snap.files_at_parent.contains(&norm)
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

    fn scrub_retrieval_bundle(&self, bundle: &mut RetrievalBundle) {
        bundle.commits.retain(|c| !self.is_excluded_commit(c));
        bundle
            .symbols
            .retain(|s| self.path_existed_at_parent(&s.file));
        bundle.docs.retain(|d| self.path_existed_at_parent(&d.path));
        bundle
            .ledger_entries
            .retain(|l| self.path_existed_at_parent(&l.file));
        bundle
            .edges
            .retain(|e| self.path_existed_at_parent(&e.file));
        bundle
            .slices
            .retain(|s| self.path_existed_at_parent(&s.path));
        bundle
            .test_targets
            .retain(|t| self.path_existed_at_parent(t));
        bundle.candidates.retain(|cand| {
            if (cand.source_kind == "commit" || cand.key.starts_with("commit:"))
                && self.is_excluded_commit_key(&cand.key, &cand.title)
            {
                return false;
            }
            if !cand.path.is_empty() && !self.path_existed_at_parent(&cand.path) {
                return false;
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
        self.inner.symbols_in_file(scope, path)
    }

    fn find_symbols(
        &self,
        scope: &WorktreeScope,
        query: &str,
        limit: usize,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        let fetch = if self.git_snapshot.is_some() {
            limit.saturating_mul(2).max(limit)
        } else {
            limit
        };
        let mut syms: Vec<SymbolRecord> = self
            .inner
            .find_symbols(scope, query, fetch)?
            .into_iter()
            .filter(|s| self.path_existed_at_parent(&s.file))
            .collect();
        syms.truncate(limit);
        Ok(syms)
    }

    fn edges_from(&self, scope: &WorktreeScope, src: &str) -> Result<Vec<EdgeRecord>, StoreError> {
        Ok(self
            .inner
            .edges_from(scope, src)?
            .into_iter()
            .filter(|e| self.path_existed_at_parent(&e.file))
            .collect())
    }

    fn edges_to(&self, scope: &WorktreeScope, dst: &str) -> Result<Vec<EdgeRecord>, StoreError> {
        Ok(self
            .inner
            .edges_to(scope, dst)?
            .into_iter()
            .filter(|e| self.path_existed_at_parent(&e.file))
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
        self.inner.doc_sections(scope, path)
    }

    fn search_docs(
        &self,
        scope: &WorktreeScope,
        query: &str,
        limit: usize,
    ) -> Result<Vec<DocSection>, StoreError> {
        let fetch = if self.git_snapshot.is_some() {
            limit.saturating_mul(2).max(limit)
        } else {
            limit
        };
        let mut docs: Vec<DocSection> = self
            .inner
            .search_docs(scope, query, fetch)?
            .into_iter()
            .filter(|d| self.path_existed_at_parent(&d.path))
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
            Some(rec) if self.path_existed_at_parent(&rec.file) => Ok(Some(rec)),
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
        .args(["ls-tree", "-r", "--name-only", "-z", rev])
        .output()
        .ok()?;
    if !tree_out.status.success() {
        return None;
    }
    let files_at_parent: HashSet<String> = tree_out
        .stdout
        .split(|&b| b == 0)
        .filter(|s| !s.is_empty())
        .map(|s| normalize_rel_path(&String::from_utf8_lossy(s)))
        .filter(|s| !s.is_empty())
        .collect();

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
        files_at_parent,
        commits_at_parent,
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
}
