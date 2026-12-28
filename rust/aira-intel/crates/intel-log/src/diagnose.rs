//! Failure clustering/deduplication, dual worktree source slicing,
//! secret redaction, and token-budget enforcement for `aira_diagnose`.

use std::collections::{HashMap, HashSet};
use std::fs::File;
use std::io::{BufRead, BufReader};
use std::path::{Component, Path};
use std::sync::LazyLock;

use intel_proto::{
    codes, estimate_tokens, is_denied_secret_path, DiagnoseParams, DiagnoseResult, FailureCluster,
    IntelConfig, LogParserPluginInput, PluginLogFailure, RedactionResult, ResponseStatus,
    SourceSlice, TokenBudget, DEFAULT_BUDGET_TOKENS, DEFAULT_PLUGIN_TIMEOUT_MS,
};
use intel_store::{IndexStore, WorktreeScope};
use regex::Regex;

use crate::parsers::{normalize_repo_path, parse_log_content, RawFailure};
use crate::plugin::run_log_parser_plugin;
use crate::source::{resolve_source, JobLogResolver, LoadedLogFile, DEFAULT_MAX_LOG_BYTES};
use crate::{DiagnoseResponse, LogError};

const SLICE_CONTEXT_BEFORE: u32 = 4;
const SLICE_CONTEXT_AFTER: u32 = 5;
const MIN_PARTIAL_SLICE_TOKENS: u32 = 25;
const MIN_PARTIAL_EXCERPT_TOKENS: u32 = 15;
const UNPARSED_TAIL_LINES: usize = 30;

static HEX_ADDR_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"0x[0-9a-fA-F]{6,}").expect("valid hex addr regex"));

static TIMESTAMP_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b")
        .expect("valid timestamp regex")
});

static UUID_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b")
        .expect("valid uuid regex")
});

static WS_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"\s+").expect("valid whitespace regex"));

/// Canonical secret redaction delegated directly to [`intel_proto::redact_secrets`].
pub fn redact_log_secrets(text: &str) -> RedactionResult {
    intel_proto::redact_secrets(text)
}

pub fn redact_log_secrets_str(text: &str) -> String {
    intel_proto::redact_secrets_str(text)
}

/// Runtime options for [`diagnose_with_options`], making limits and resolvers injectable in tests.
#[derive(Debug, Clone, Copy)]
pub struct DiagnoseOptions {
    pub max_log_bytes: usize,
    pub plugin_timeout_ms: u64,
}

impl Default for DiagnoseOptions {
    fn default() -> Self {
        Self {
            max_log_bytes: DEFAULT_MAX_LOG_BYTES,
            plugin_timeout_ms: DEFAULT_PLUGIN_TIMEOUT_MS,
        }
    }
}

/// Core `aira_diagnose` pipeline:
/// 1. Resolve log source (`log_path` file/dir or `job_name`).
/// 2. Invoke `intel.plugins.log_parsers` if configured; fall back to built-in parsers if `handled: false`.
/// 3. Deduplicate failures into prioritized [`FailureCluster`]s.
/// 4. Enrich each cluster with dual worktree source slices (`test_slice` + `callee_slice`).
/// 5. Redact secrets from all extracted strings & slices.
/// 6. Enforce `budget_tokens` prioritizing top clusters and `rerun_cmd`s.
pub fn diagnose_with_options(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    config: &IntelConfig,
    params: &DiagnoseParams,
    resolver: &dyn JobLogResolver,
    options: DiagnoseOptions,
) -> Result<DiagnoseResponse, LogError> {
    let resolved = resolve_source(
        params.log_path.as_deref(),
        params.job_name.as_deref(),
        &scope.worktree_dir,
        resolver,
        options.max_log_bytes,
    )?;

    let mut warnings = resolved.warnings;
    let mut tool_names: Vec<String> = Vec::new();
    let mut raw_failures: Vec<RawFailure> = Vec::new();

    // 1. Run `intel.plugins.log_parsers` additively across resolved log files (never
    //    suppressing built-in matchers when a plugin returns `handled: true` with 0
    //    failures or partial coverage!).
    if let Some(ref argv) = config.plugins.log_parsers {
        if !argv.is_empty() {
            for log_file in &resolved.files {
                let plugin_input = LogParserPluginInput {
                    log_path: log_file.path.to_string_lossy().into_owned(),
                    worktree_dir: scope.worktree_dir.clone(),
                };
                let plugin_out =
                    run_log_parser_plugin(argv, &plugin_input, options.plugin_timeout_ms)?;
                if plugin_out.handled && !plugin_out.failures.is_empty() {
                    let tool = plugin_out.tool.unwrap_or_else(|| "plugin".to_string());
                    if !tool_names.contains(&tool) {
                        tool_names.push(tool.clone());
                    }
                    for f in plugin_out.failures {
                        raw_failures.push(plugin_failure_to_raw(f, &tool, &scope.worktree_dir));
                    }
                }
            }
        }
    }

    // 2. Always run built-in + generic parsers across all resolved files and merge
    //    any failures not already covered at the same `(file, line)` by a plugin.
    let plugin_failure_count = raw_failures.len();
    for log_file in &resolved.files {
        let parsed = parse_log_content(&log_file.content, &scope.worktree_dir);
        warnings.extend(parsed.warnings);
        for cand in parsed.failures {
            if is_covered_by_plugin(&cand, &raw_failures[..plugin_failure_count]) {
                continue;
            }
            if !tool_names.contains(&cand.tool) {
                tool_names.push(cand.tool.clone());
            }
            raw_failures.push(cand);
        }
    }

    let mut total_failures = raw_failures.len();
    let mut clusters = cluster_failures(raw_failures);

    // 3. Honor `terminated_by` & `exit_code` (explicit params override observed detach record).
    let effective_exit_code = params.exit_code.or(resolved.observed_exit_code);
    let effective_terminated_by = params
        .terminated_by
        .as_deref()
        .or(resolved.observed_terminated_by.as_deref())
        .map(str::trim)
        .filter(|s| !s.is_empty());

    if let Some(kill_reason) = normalize_abnormal_termination(effective_terminated_by) {
        let summary = match effective_exit_code {
            Some(code) => format!("killed: {kill_reason} (exit {code})"),
            None => format!("killed: {kill_reason}"),
        };
        let tail = extract_non_trailer_tail(&resolved.files, 15);
        let kill_cluster = FailureCluster {
            id: "killed".to_string(),
            fingerprint: format!("confine:killed:{kill_reason}"),
            count: 1,
            summary,
            file: None,
            line: None,
            callee_file: None,
            callee_line: None,
            test_slice: None,
            callee_slice: None,
            rule_doc: Some(format!("confine:{kill_reason}")),
            rerun_cmd: None,
            raw_excerpt: (!tail.is_empty()).then(|| clip_tail_excerpt(&tail, 15, 700)),
        };
        clusters.insert(0, kill_cluster);
        total_failures += 1;
        if !tool_names.iter().any(|t| t == "confine") {
            tool_names.insert(0, "confine".to_string());
        }
    }

    let mut status = ResponseStatus::Ok;
    let mut resp_code = None;
    let mut resp_message = None;

    if clusters.is_empty() {
        let term_lower = effective_terminated_by.map(|s| s.to_ascii_lowercase());
        let is_unestablished_term = is_unestablished_termination(effective_terminated_by);

        if is_unestablished_term {
            status = ResponseStatus::Unevaluated;
            resp_code = Some(codes::U_INTEL_UNEVALUATED.to_string());
            let detail = match term_lower.as_deref() {
                Some("never-ran" | "never_ran") => {
                    "job outcome unknown or still in progress (job never ran)".to_string()
                }
                Some(t) if t.starts_with("never-ran:") || t.starts_with("never_ran:") => {
                    let ec = effective_terminated_by
                        .and_then(|raw| raw.split_once(':').map(|(_, r)| r.trim()))
                        .filter(|s| !s.is_empty())
                        .unwrap_or("unknown");
                    format!("job outcome unknown or still in progress (job never ran: {ec})")
                }
                Some("in-progress" | "in_progress") => {
                    "job outcome unknown or still in progress (in-progress)".to_string()
                }
                Some(t) if t.starts_with("in-progress:") || t.starts_with("in_progress:") => {
                    let ph = effective_terminated_by
                        .and_then(|raw| raw.split_once(':').map(|(_, r)| r.trim()))
                        .filter(|s| !s.is_empty())
                        .unwrap_or("running");
                    format!("job outcome unknown or still in progress (phase={ph})")
                }
                Some(ph @ ("starting" | "admitting" | "running" | "queued")) => {
                    format!("job outcome unknown or still in progress (phase={ph})")
                }
                _ => "job outcome unknown or still in progress (termination unestablished)"
                    .to_string(),
            };
            let msg = format!("{}: {detail}", codes::U_INTEL_UNEVALUATED);
            resp_message = Some(msg.clone());
            warnings.insert(0, msg);
            let tail = extract_non_trailer_tail(&resolved.files, UNPARSED_TAIL_LINES);
            if !tail.is_empty() {
                warnings.insert(1, format!("tail excerpt (last <=30 lines):\n{tail}"));
            }
        } else if let Some(code) = effective_exit_code.filter(|&c| c != 0) {
            status = ResponseStatus::Unevaluated;
            resp_code = Some(codes::U_INTEL_UNEVALUATED.to_string());
            let msg = format!(
                "{}: process exited with code {code} but no structured failure pattern matched",
                codes::U_INTEL_UNEVALUATED
            );
            resp_message = Some(msg.clone());
            warnings.insert(0, msg);
            let tail = extract_non_trailer_tail(&resolved.files, UNPARSED_TAIL_LINES);
            if !tail.is_empty() {
                warnings.insert(1, format!("tail excerpt (last <=30 lines):\n{tail}"));
            }
        } else if effective_exit_code.is_none() {
            status = ResponseStatus::Unevaluated;
            resp_code = Some(codes::U_INTEL_UNEVALUATED.to_string());
            let why = resolved.unestablished.as_deref();
            let msg = format!(
                "{}: job outcome unknown or still in progress ({})",
                codes::U_INTEL_UNEVALUATED,
                why.unwrap_or("no exit code observed")
            );
            resp_message = Some(msg.clone());
            warnings.insert(0, msg);
            if params
                .job_name
                .as_deref()
                .map(str::trim)
                .is_some_and(|s| !s.is_empty())
            {
                let tail = extract_non_trailer_tail(&resolved.files, UNPARSED_TAIL_LINES);
                if !tail.is_empty() {
                    warnings.insert(1, format!("tail excerpt (last <=30 lines):\n{tail}"));
                }
            }
        }
    }

    let include_slices = params.include_slices.unwrap_or(true);
    if include_slices {
        for cluster in &mut clusters {
            enrich_cluster_slices(store, scope, cluster);
        }
    }

    // Mandatory secret redaction across ALL returned fields before budget/serialization.
    let redacted_source = redact_log_secrets_str(&resolved.source_label);
    for w in &mut warnings {
        *w = redact_log_secrets_str(w);
    }
    if let Some(ref mut m) = resp_message {
        *m = redact_log_secrets_str(m);
    }
    for cluster in &mut clusters {
        redact_cluster(cluster);
    }

    let tool = match tool_names.len() {
        0 => None,
        1 => Some(tool_names[0].clone()),
        _ => Some(format!("multi:{}", tool_names.join(","))),
    };

    let mut result = DiagnoseResult {
        source: redacted_source,
        tool,
        total_failures,
        clusters,
        warnings,
    };

    let budget_limit = params.budget_tokens.unwrap_or(DEFAULT_BUDGET_TOKENS);
    let truncated = enforce_budget(&mut result, budget_limit);

    Ok(DiagnoseResponse {
        result,
        truncated,
        status,
        code: resp_code,
        message: resp_message,
    })
}

fn is_covered_by_plugin(cand: &RawFailure, plugin_failures: &[RawFailure]) -> bool {
    if plugin_failures.is_empty() {
        return false;
    }
    plugin_failures
        .iter()
        .any(|pf| match (&pf.file, pf.line, &cand.file, cand.line) {
            (Some(p_file), Some(p_line), Some(c_file), Some(c_line)) => {
                p_file == c_file && p_line == c_line
            }
            (Some(p_file), None, Some(c_file), _) => p_file == c_file && pf.summary == cand.summary,
            _ => pf.summary == cand.summary,
        })
}

fn is_unestablished_termination(raw: Option<&str>) -> bool {
    let Some(s) = raw.map(str::trim).filter(|s| !s.is_empty()) else {
        return false;
    };
    let lower = s.to_ascii_lowercase();
    matches!(
        lower.as_str(),
        "unevaluated"
            | "never-ran"
            | "never_ran"
            | "in-progress"
            | "in_progress"
            | "starting"
            | "admitting"
            | "running"
            | "queued"
            | "outcome-unknown"
            | "outcome_unknown"
            | "unknown"
    ) || lower.starts_with("never-ran:")
        || lower.starts_with("never_ran:")
        || lower.starts_with("in-progress:")
        || lower.starts_with("in_progress:")
}

fn normalize_abnormal_termination(raw: Option<&str>) -> Option<String> {
    let trimmed = raw?.trim();
    if trimmed.is_empty() || is_unestablished_termination(Some(trimmed)) {
        return None;
    }
    let s = trimmed.to_ascii_lowercase();
    if matches!(s.as_str(), "normal" | "exited" | "none" | "ok") {
        None
    } else {
        Some(s)
    }
}

fn is_confine_trailer_line(line: &str) -> bool {
    let t = line.trim();
    t.starts_with("confine:")
        && (t.starts_with("confine: waiting for ")
            || t.starts_with("confine: admitted ")
            || t.contains("peak-rss=")
            || t.contains("ran=")
            || t.contains("scope=")
            || t.contains("slice=")
            || t.contains("mode="))
}

fn extract_non_trailer_tail(files: &[LoadedLogFile], max_lines: usize) -> String {
    if max_lines == 0 || files.is_empty() {
        return String::new();
    }
    let per_stream: Vec<Vec<&str>> = files
        .iter()
        .map(|f| {
            f.content
                .lines()
                .map(|l| l.trim_end_matches('\r'))
                .filter(|t| !t.trim().is_empty() && !is_confine_trailer_line(t))
                .collect::<Vec<_>>()
        })
        .filter(|v| !v.is_empty())
        .collect();

    if per_stream.is_empty() {
        return String::new();
    }
    if per_stream.len() == 1 {
        let lines = &per_stream[0];
        let start = lines.len().saturating_sub(max_lines);
        return lines[start..].join("\n");
    }

    // Multiple non-empty streams (e.g. confine `stderr` + `stdout`): preserve the final
    // lines of EVERY non-empty stream so 30 `stdout` lines never evict `stderr`'s failure tail.
    let n_streams = per_stream.len();
    let min_share = (max_lines / n_streams).max(1);
    let mut allocations: Vec<usize> = per_stream
        .iter()
        .map(|lines| lines.len().min(min_share))
        .collect();
    let mut used: usize = allocations.iter().sum();
    if used < max_lines {
        for (idx, lines) in per_stream.iter().enumerate() {
            if used >= max_lines {
                break;
            }
            let extra = (lines.len() - allocations[idx]).min(max_lines - used);
            allocations[idx] += extra;
            used += extra;
        }
    }

    let mut out = Vec::with_capacity(used);
    for (lines, keep) in per_stream.iter().zip(allocations) {
        let start = lines.len().saturating_sub(keep);
        out.extend_from_slice(&lines[start..]);
    }
    out.join("\n")
}

/// Clips an excerpt to at most `max_lines` final lines and `max_chars` final characters,
/// truncating from the FRONT so the end of the log is never lost!
fn clip_tail_excerpt(text: &str, max_lines: usize, max_chars: usize) -> String {
    let all_lines: Vec<&str> = text.lines().collect();
    let line_start = all_lines.len().saturating_sub(max_lines);
    let joined = all_lines[line_start..].join("\n");
    truncate_from_front_chars(&joined, max_chars).0
}

fn truncate_from_front_chars(text: &str, max_chars: usize) -> (String, bool) {
    let total_chars = text.chars().count();
    if total_chars <= max_chars {
        return (text.to_string(), false);
    }
    if max_chars <= 3 {
        let tail: String = text
            .chars()
            .skip(total_chars.saturating_sub(max_chars))
            .collect();
        return (tail, true);
    }
    let keep = max_chars - 3;
    let skip = total_chars - keep;
    let byte_idx = text.char_indices().nth(skip).map(|(i, _)| i).unwrap_or(0);
    let suffix = &text[byte_idx..];
    // Prefer snapping cleanly to the next newline if it keeps at least half the budget,
    // so the returned tail starts on a clean line boundary while keeping the exact final line.
    if let Some(nl_pos) = suffix.find('\n') {
        let after_nl = &suffix[nl_pos + 1..];
        if after_nl.chars().count() >= keep / 2 && !after_nl.is_empty() {
            return (format!("...\n{after_nl}"), true);
        }
    }
    (format!("...{suffix}"), true)
}

fn truncate_warning_preserving_tail(warning: &str, budget: &mut TokenBudget) -> (String, bool) {
    let avail_tokens = budget.remaining();
    if avail_tokens == 0 {
        return (String::new(), true);
    }
    let max_chars = (avail_tokens as usize).saturating_mul(4);
    if let Some((hdr, body)) = warning.split_once(":\n") {
        if warning.starts_with("tail excerpt") {
            let prefix = format!("{hdr}:\n");
            let prefix_chars = prefix.chars().count();
            if max_chars > prefix_chars + 8 {
                let (tail_cut, was_cut) = truncate_from_front_chars(body, max_chars - prefix_chars);
                let combined = format!("{prefix}{tail_cut}");
                let consumed = estimate_tokens(&combined).min(avail_tokens);
                let _ = budget.try_consume(consumed);
                return (combined, was_cut);
            }
        }
    }
    budget.truncate_text(warning)
}

fn plugin_failure_to_raw(f: PluginLogFailure, tool: &str, worktree_dir: &str) -> RawFailure {
    RawFailure {
        id_hint: (!f.id.trim().is_empty()).then_some(f.id),
        tool: tool.to_string(),
        summary: f.summary,
        fingerprint_hint: None,
        file: f.file.map(|p| normalize_repo_path(&p, worktree_dir)),
        line: f.line,
        callee_file: f.callee_file.map(|p| normalize_repo_path(&p, worktree_dir)),
        callee_line: f.callee_line,
        rule_doc: f.rule_doc,
        rerun_cmd: f.rerun_cmd,
        raw_excerpt: None,
    }
}

/// Deduplicates repeated identical failure signatures into [`FailureCluster`]s,
/// sorted by frequency descending then first appearance ascending.
pub fn cluster_failures(raw: Vec<RawFailure>) -> Vec<FailureCluster> {
    struct Accumulator {
        first_idx: usize,
        cluster: FailureCluster,
        extra_samples: Vec<String>,
    }

    let mut by_fp: HashMap<String, usize> = HashMap::new();
    let mut accs: Vec<Accumulator> = Vec::new();
    let mut used_ids: HashSet<String> = HashSet::new();

    for (idx, item) in raw.into_iter().enumerate() {
        let fp = compute_fingerprint(&item);
        if let Some(&acc_idx) = by_fp.get(&fp) {
            let acc = &mut accs[acc_idx];
            acc.cluster.count += 1;
            if acc.extra_samples.len() < 2 && item.summary != acc.cluster.summary {
                let sample = match (&item.file, item.line) {
                    (Some(f), Some(l)) => format!("{} ({f}:{l})", item.summary),
                    _ => item.summary.clone(),
                };
                if !acc.extra_samples.contains(&sample) {
                    acc.extra_samples.push(sample);
                }
            }
            continue;
        }

        let id = match item.id_hint {
            Some(hint) if used_ids.insert(hint.clone()) => hint,
            _ => {
                let mut n = accs.len() + 1;
                loop {
                    let cand = format!("c{n}");
                    if used_ids.insert(cand.clone()) {
                        break cand;
                    }
                    n += 1;
                }
            }
        };

        let cluster = FailureCluster {
            id,
            fingerprint: fp.clone(),
            count: 1,
            summary: item.summary,
            file: item.file,
            line: item.line,
            callee_file: item.callee_file,
            callee_line: item.callee_line,
            test_slice: None,
            callee_slice: None,
            rule_doc: item.rule_doc,
            rerun_cmd: item.rerun_cmd,
            raw_excerpt: item.raw_excerpt,
        };

        let acc_idx = accs.len();
        by_fp.insert(fp, acc_idx);
        accs.push(Accumulator {
            first_idx: idx,
            cluster,
            extra_samples: Vec::new(),
        });
    }

    // Append concise sample occurrence notes if duplicate cluster had varied instances.
    for acc in &mut accs {
        if !acc.extra_samples.is_empty() {
            let note = format!("also: {}", acc.extra_samples.join("; "));
            match &mut acc.cluster.raw_excerpt {
                Some(existing) if !existing.is_empty() => {
                    existing.push('\n');
                    existing.push_str(&note);
                }
                slot => {
                    *slot = Some(note);
                }
            }
        }
    }

    // Prioritize highest-count clusters first, breaking ties by original appearance order.
    accs.sort_by(|a, b| {
        b.cluster
            .count
            .cmp(&a.cluster.count)
            .then_with(|| a.first_idx.cmp(&b.first_idx))
    });

    accs.into_iter().map(|a| a.cluster).collect()
}

fn compute_fingerprint(item: &RawFailure) -> String {
    let raw_basis = if let Some(ref hint) = item.fingerprint_hint {
        hint.clone()
    } else {
        format!(
            "{}:{}:{}:{}:{}:{}",
            item.tool,
            item.file.as_deref().unwrap_or(""),
            item.line.unwrap_or(0),
            item.callee_file.as_deref().unwrap_or(""),
            item.callee_line.unwrap_or(0),
            item.summary
        )
    };
    let norm = normalize_signature(&raw_basis);
    let hash = fnv1a_64(norm.as_bytes());
    format!("{}:{hash:016x}", item.tool)
}

fn normalize_signature(s: &str) -> String {
    let s1 = HEX_ADDR_RE.replace_all(s, "0xADDR");
    let s2 = TIMESTAMP_RE.replace_all(&s1, "TIMESTAMP");
    let s3 = UUID_RE.replace_all(&s2, "UUID");
    WS_RE.replace_all(s3.trim(), " ").into_owned()
}

fn fnv1a_64(bytes: &[u8]) -> u64 {
    const OFFSET_BASIS: u64 = 0xcbf29ce484222325;
    const PRIME: u64 = 0x00000100000001b3;
    let mut hash = OFFSET_BASIS;
    for &b in bytes {
        hash ^= u64::from(b);
        hash = hash.wrapping_mul(PRIME);
    }
    hash
}

fn enrich_cluster_slices(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    cluster: &mut FailureCluster,
) {
    if let (Some(ref file), Some(line)) = (&cluster.file, cluster.line) {
        cluster.test_slice = fetch_worktree_slice(store, scope, file, line);
    }
    if let (Some(ref cfile), Some(cline)) = (&cluster.callee_file, cluster.callee_line) {
        let same_as_primary =
            cluster.file.as_deref() == Some(cfile.as_str()) && cluster.line == Some(cline);
        if !same_as_primary {
            cluster.callee_slice = fetch_worktree_slice(store, scope, cfile, cline);
        }
    }
}

/// Fetches an 8-12 line (10-line centered) window from the caller's worktree via
/// [`IndexStore::read_worktree_lines`] with direct worktree filesystem fallback.
/// Refuses parent/symlink escapes outside `worktree_dir` and sensitive `.env`/key files.
pub fn fetch_worktree_slice(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    rel_path: &str,
    target_line: u32,
) -> Option<SourceSlice> {
    if rel_path.trim().is_empty() || target_line == 0 {
        return None;
    }
    if !is_safe_worktree_slice_path(&scope.worktree_dir, rel_path) {
        return None;
    }

    let start_line = target_line.saturating_sub(SLICE_CONTEXT_BEFORE).max(1);
    let end_line = target_line.saturating_add(SLICE_CONTEXT_AFTER);

    let mut slice = match store.read_worktree_lines(scope, rel_path, start_line, end_line) {
        Ok(s) if !s.content.is_empty() => s,
        _ => read_worktree_file_lines(&scope.worktree_dir, rel_path, start_line, end_line)?,
    };

    if slice.symbol.is_none() {
        if let Ok(symbols) = store.symbols_in_file(scope, rel_path) {
            let best_sym = symbols
                .into_iter()
                .filter(|s| s.start_line <= target_line && target_line <= s.end_line)
                .min_by_key(|s| s.end_line.saturating_sub(s.start_line));
            if let Some(sym) = best_sym {
                slice.symbol = Some(sym.qualified_name);
            }
        }
    }

    Some(slice)
}

fn is_safe_worktree_slice_path(worktree_dir: &str, rel_path: &str) -> bool {
    let trimmed = rel_path.trim();
    if trimmed.is_empty() || trimmed.contains('\0') {
        return false;
    }
    let rel = Path::new(trimmed);
    if is_denied_secret_path(rel)
        || rel.is_absolute()
        || rel.components().any(|c| {
            matches!(
                c,
                Component::ParentDir | Component::RootDir | Component::Prefix(_)
            )
        })
    {
        return false;
    }

    let wt = worktree_dir.trim();
    if wt.is_empty() {
        return true;
    }
    let Ok(wt_canon) = std::fs::canonicalize(wt) else {
        return true;
    };
    let candidate = wt_canon.join(rel);
    if candidate.symlink_metadata().is_ok() {
        let Ok(canon) = std::fs::canonicalize(&candidate) else {
            return false;
        };
        if !canon.starts_with(&wt_canon)
            || canon
                .strip_prefix(&wt_canon)
                .map_or(true, is_denied_secret_path)
        {
            return false;
        }
        return true;
    }
    let mut anc = candidate.parent();
    while let Some(cur) = anc {
        if cur.symlink_metadata().is_ok() {
            let Ok(canon_anc) = std::fs::canonicalize(cur) else {
                return false;
            };
            if !canon_anc.starts_with(&wt_canon)
                || canon_anc
                    .strip_prefix(&wt_canon)
                    .map_or(true, is_denied_secret_path)
            {
                return false;
            }
            break;
        }
        anc = cur.parent();
    }
    true
}

fn read_worktree_file_lines(
    worktree_dir: &str,
    rel_path: &str,
    start_line: u32,
    end_line: u32,
) -> Option<SourceSlice> {
    let wt = worktree_dir.trim();
    if wt.is_empty() || !is_safe_worktree_slice_path(wt, rel_path) {
        return None;
    }

    let wt_canon = std::fs::canonicalize(wt).ok()?;
    let full_path = wt_canon.join(rel_path);
    let full_canon = std::fs::canonicalize(&full_path).ok()?;
    if !full_canon.starts_with(&wt_canon)
        || !full_canon.is_file()
        || full_canon
            .strip_prefix(&wt_canon)
            .map_or(true, is_denied_secret_path)
    {
        return None;
    }

    let file = File::open(&full_canon).ok()?;
    let reader = BufReader::new(file);

    let mut lines_out = Vec::new();
    let mut actual_end = 0u32;

    for (idx, line_res) in reader.lines().enumerate() {
        let line_no = u32::try_from(idx + 1).ok()?;
        if line_no > end_line {
            break;
        }
        let line = line_res.ok()?;
        if line_no >= start_line {
            lines_out.push(line);
            actual_end = line_no;
        }
    }

    if lines_out.is_empty() {
        return None;
    }

    Some(SourceSlice {
        path: rel_path.to_string(),
        start_line,
        end_line: actual_end,
        content: lines_out.join("\n"),
        symbol: None,
        truncated: false,
        redacted: false,
    })
}

fn redact_cluster(cluster: &mut FailureCluster) {
    cluster.summary = redact_log_secrets_str(&cluster.summary);
    if let Some(ref mut doc) = cluster.rule_doc {
        *doc = redact_log_secrets_str(doc);
    }
    if let Some(ref mut cmd) = cluster.rerun_cmd {
        *cmd = redact_log_secrets_str(cmd);
    }
    if let Some(ref mut excerpt) = cluster.raw_excerpt {
        *excerpt = redact_log_secrets_str(excerpt);
    }
    if let Some(ref mut slice) = cluster.test_slice {
        let res = redact_log_secrets(&slice.content);
        slice.content = res.text;
        slice.redacted = slice.redacted || res.redacted;
    }
    if let Some(ref mut slice) = cluster.callee_slice {
        let res = redact_log_secrets(&slice.content);
        slice.content = res.text;
        slice.redacted = slice.redacted || res.redacted;
    }
}

/// Enforces `budget_tokens` with a two-pass priority strategy:
/// - Pass 1 reserves budget for top failure clusters' core fields + `rerun_cmd`.
/// - Pass 2 fills remaining budget with `callee_slice`, `test_slice`, and `raw_excerpt`.
///
/// Returns `true` if any cluster, slice, or excerpt was trimmed or dropped.
fn enforce_budget(result: &mut DiagnoseResult, budget_limit: u32) -> bool {
    let mut budget = TokenBudget::new(budget_limit);
    let mut truncated = false;

    // Reserve minimal envelope cost (source + tool + warnings).
    let env_tokens = estimate_tokens(&result.source)
        + result.tool.as_deref().map(estimate_tokens).unwrap_or(0)
        + 6;
    if !budget.try_consume(env_tokens) {
        // Tiny budget: consume all remaining if envelope exceeds it? Leave room for at least 1 cluster core.
        let half = budget.limit() / 4;
        let _ = budget.try_consume(half);
    }

    // Keep warnings bounded inside envelope budget (when clusters are empty, e.g.
    // unevaluated tail excerpt, allow warnings to use full remaining budget cleanly).
    let no_clusters = result.clusters.is_empty();
    let mut kept_warnings = Vec::new();
    for w in std::mem::take(&mut result.warnings) {
        let cost = estimate_tokens(&w);
        let max_share = if no_clusters {
            budget.remaining()
        } else {
            budget.remaining() / 4
        };
        if cost <= max_share && budget.try_consume(cost) {
            kept_warnings.push(w);
        } else if no_clusters && budget.remaining() >= MIN_PARTIAL_EXCERPT_TOKENS {
            let (cut, was_cut) = truncate_warning_preserving_tail(&w, &mut budget);
            if !cut.is_empty() {
                kept_warnings.push(cut);
            }
            truncated = truncated || was_cut;
        } else {
            truncated = true;
        }
    }
    result.warnings = kept_warnings;

    let original_clusters = std::mem::take(&mut result.clusters);
    if original_clusters.is_empty() {
        return truncated;
    }

    // Detach heavy optional fields so Pass 1 can pack top clusters + rerun commands first.
    struct PendingRich {
        test_slice: Option<SourceSlice>,
        callee_slice: Option<SourceSlice>,
        raw_excerpt: Option<String>,
    }

    let mut kept_clusters: Vec<FailureCluster> = Vec::new();
    let mut pending_rich: Vec<PendingRich> = Vec::new();

    for mut cluster in original_clusters {
        let rich = PendingRich {
            test_slice: cluster.test_slice.take(),
            callee_slice: cluster.callee_slice.take(),
            raw_excerpt: cluster.raw_excerpt.take(),
        };

        let core_cost = estimate_cluster_core_tokens(&cluster);
        if budget.try_consume(core_cost) {
            kept_clusters.push(cluster);
            pending_rich.push(rich);
        } else if kept_clusters.is_empty() {
            // Always surface at least the top failure cluster + rerun_cmd even under tiny budgets.
            truncated = true;
            if let Some(ref cmd) = cluster.rerun_cmd {
                let cmd_cost = estimate_tokens(cmd);
                if !budget.try_consume(cmd_cost) {
                    let (cut_cmd, _) = budget.truncate_text(cmd);
                    cluster.rerun_cmd = (!cut_cmd.is_empty()).then_some(cut_cmd);
                }
            }
            let (cut_summary, _) = budget.truncate_text(&cluster.summary);
            if !cut_summary.is_empty() {
                cluster.summary = cut_summary;
            }
            kept_clusters.push(cluster);
            pending_rich.push(PendingRich {
                test_slice: None,
                callee_slice: None,
                raw_excerpt: None,
            });
            break;
        } else {
            truncated = true;
            break;
        }
    }

    // Pass 2: attach slices (callee + test) and excerpts with remaining budget.
    for (cluster, rich) in kept_clusters.iter_mut().zip(pending_rich) {
        if let Some(slice) = rich.callee_slice {
            if let Some((fitted, was_cut)) = fit_slice(slice, &mut budget) {
                cluster.callee_slice = Some(fitted);
                if was_cut {
                    truncated = true;
                }
            } else {
                truncated = true;
            }
        }
        if let Some(slice) = rich.test_slice {
            if let Some((fitted, was_cut)) = fit_slice(slice, &mut budget) {
                cluster.test_slice = Some(fitted);
                if was_cut {
                    truncated = true;
                }
            } else {
                truncated = true;
            }
        }
        if let Some(excerpt) = rich.raw_excerpt {
            let cost = estimate_tokens(&excerpt);
            if budget.try_consume(cost) {
                cluster.raw_excerpt = Some(excerpt);
            } else if budget.remaining() >= MIN_PARTIAL_EXCERPT_TOKENS {
                let (cut, was_cut) = budget.truncate_text(&excerpt);
                if !cut.is_empty() {
                    cluster.raw_excerpt = Some(cut);
                }
                if was_cut {
                    truncated = true;
                }
            } else {
                truncated = true;
            }
        }
    }

    result.clusters = kept_clusters;
    truncated
}

fn estimate_cluster_core_tokens(cluster: &FailureCluster) -> u32 {
    let mut total = 6u32; // structural keys (id, fingerprint, count)
    total = total.saturating_add(estimate_tokens(&cluster.summary));
    if let Some(ref f) = cluster.file {
        total = total.saturating_add(estimate_tokens(f) + 1);
    }
    if let Some(ref cf) = cluster.callee_file {
        total = total.saturating_add(estimate_tokens(cf) + 1);
    }
    if let Some(ref rd) = cluster.rule_doc {
        total = total.saturating_add(estimate_tokens(rd));
    }
    if let Some(ref rc) = cluster.rerun_cmd {
        total = total.saturating_add(estimate_tokens(rc));
    }
    total
}

fn fit_slice(mut slice: SourceSlice, budget: &mut TokenBudget) -> Option<(SourceSlice, bool)> {
    let header_cost = estimate_tokens(&slice.path) + 4;
    let content_cost = estimate_tokens(&slice.content);
    let total_cost = header_cost.saturating_add(content_cost);

    if budget.try_consume(total_cost) {
        return Some((slice, false));
    }

    if budget.remaining() < header_cost.saturating_add(MIN_PARTIAL_SLICE_TOKENS) {
        return None;
    }

    let _ = budget.try_consume(header_cost);
    let (cut, was_cut) = budget.truncate_text(&slice.content);
    if cut.is_empty() {
        return None;
    }
    slice.content = cut;
    slice.truncated = slice.truncated || was_cut;
    Some((slice, was_cut))
}
