//! PR-Replay Evaluation Runner (`run_pr_eval`) measuring `Recall@K` (K=5, 10, 20),
//! verifier first-pass & post-repair pass rates, p50/p95 latency, and mean output
//! tokens, outputting both structured JSON and a Markdown summary report.

use std::collections::HashSet;
use std::time::Instant;

use intel_proto::{IntelConfig, ResponseStatus, ScoutParams};
use intel_store::{IndexStore, WorktreeScope};
use intel_verify::{normalize_rel_path, DraftVerifier, MechanicalVerifier};
use serde::{Deserialize, Serialize};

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
        let retrieval = engine.retrieve(store, scope, &question, case.scope.as_deref())?;
        let brief = engine.scout_with_bundle(
            store,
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
