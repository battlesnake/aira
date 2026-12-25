//! Failure clustering/deduplication, dual worktree source slicing,
//! secret redaction, and token-budget enforcement for `aira_diagnose`.

use std::collections::{HashMap, HashSet};
use std::fs::File;
use std::io::{BufRead, BufReader};
use std::path::{Component, Path};
use std::sync::LazyLock;

use intel_proto::{
    codes, estimate_tokens, DiagnoseParams, DiagnoseResult, FailureCluster, IntelConfig,
    LogParserPluginInput, PluginLogFailure, RedactionResult, ResponseStatus, SourceSlice,
    TokenBudget, DEFAULT_BUDGET_TOKENS, DEFAULT_PLUGIN_TIMEOUT_MS,
};
use intel_store::{IndexStore, WorktreeScope};
use regex::Regex;

use crate::parsers::{clip_excerpt, normalize_repo_path, parse_log_content, RawFailure};
use crate::plugin::run_log_parser_plugin;
use crate::source::{
    is_denied_secret_path, resolve_source, JobLogResolver, LoadedLogFile, DEFAULT_MAX_LOG_BYTES,
};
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

static PEM_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----|-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----(?:(?:\r?\n(?:Proc-Type|DEK-Info):[^\r\n]*)+(?:\r?\n[ \t]*)?)?(?:\r?\n[ \t]*[A-Za-z0-9+/=]{8,})*",
    )
    .expect("valid PEM secret regex")
});

static TOKEN_PREFIX_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"\b(?:(?:AKIA|ASIA)[0-9A-Z]{16}|gh[pousr]_[A-Za-z0-9_]{16,}|github_pat_[A-Za-z0-9_]{16,}|sk-ant-[A-Za-z0-9_-]{16,}|sk-[A-Za-z0-9_-]{16,}|xox[baprs]-[A-Za-z0-9-]{10,})\b",
    )
    .expect("valid token prefix secret regex")
});

static BASIC_AUTH_URL_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"(https?://)([^:\s/@]+:[^@\s/]+)@").expect("valid basic auth URL regex")
});

static BEARER_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"(?i)(\bBearer[ \t]+)([A-Za-z0-9._~+/=-]{8,})").expect("valid bearer secret regex")
});

static UPPER_ENV_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r#"(\b(?:AWS_SECRET_ACCESS_KEY|[A-Z][A-Z0-9_]*(?:_SECRET|_TOKEN|_PASSWORD|_PASSWD|_API_KEY|_ACCESS_KEY|_PRIVATE_KEY|SECRET_|PASSWORD_|PASSWD_)[A-Z0-9_]*)[ \t]*=[ \t]*)(?:'([^'\r\n]{8,})'|"([^"\r\n]{8,})"|([A-Za-z0-9._~+/][A-Za-z0-9._~+/=@%-]{7,}))"#,
    )
    .expect("valid upper env secret regex")
});

static NAMED_CRED_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r#"(?i)(\b(?:aws_secret_access_key|api[_-]?key|secret(?:[_-]?key)?|access[_-]?key|private[_-]?key|client[_-]?secret|(?:auth|access|refresh|session|api|bot|github|gitlab|slack|npm|pypi)[_-]?token|password|passwd)\b[ \t]*([:=])[ \t]*)(?:'([^'\r\n]{8,})'|"([^"\r\n]{8,})"|([A-Za-z0-9._~+/][A-Za-z0-9._~+/=@%-]{7,}))"#,
    )
    .expect("valid named cred secret regex")
});

fn is_non_secret_token_count_var(key: &str) -> bool {
    key.ends_with("_TOKENS")
        || key.ends_with("_TOKEN_BUDGET")
        || key.ends_with("_TOKEN_LIMIT")
        || key.ends_with("_TOKEN_COUNT")
}

/// Expanded secret redaction covering `AWS_SECRET_ACCESS_KEY` (and `UPPER_SNAKE_CASE`
/// secret/token/password env assignments), named credential assignments,
/// `AKIA[0-9A-Z]{16}`, `ghp_`/`github_pat_`, `sk-`, `Bearer `, basic-auth URLs,
/// and full or truncated PEM private key blocks without corrupting code identifiers
/// or swallowing subsequent log lines.
pub fn redact_log_secrets(text: &str) -> RedactionResult {
    let mut current = text.to_string();
    let mut count = 0usize;

    let pem_matches = PEM_SECRET_RE.find_iter(&current).count();
    if pem_matches > 0 {
        count += pem_matches;
        current = PEM_SECRET_RE
            .replace_all(&current, "[REDACTED]")
            .into_owned();
    }

    let tok_matches = TOKEN_PREFIX_SECRET_RE.find_iter(&current).count();
    if tok_matches > 0 {
        count += tok_matches;
        current = TOKEN_PREFIX_SECRET_RE
            .replace_all(&current, "[REDACTED]")
            .into_owned();
    }

    {
        let mut url_hits = 0usize;
        let replaced = BASIC_AUTH_URL_RE
            .replace_all(&current, |caps: &regex::Captures<'_>| {
                let prefix = &caps[1];
                let creds = &caps[2];
                if creds.starts_with("[REDACTED]") {
                    caps[0].to_string()
                } else {
                    url_hits += 1;
                    format!("{prefix}[REDACTED]@")
                }
            })
            .into_owned();
        if url_hits > 0 {
            count += url_hits;
            current = replaced;
        }
    }

    {
        let mut bearer_hits = 0usize;
        let replaced = BEARER_SECRET_RE
            .replace_all(&current, |caps: &regex::Captures<'_>| {
                let prefix = &caps[1];
                let tok = &caps[2];
                let looks_like_token =
                    tok.len() >= 20 || tok.bytes().any(|b| !b.is_ascii_alphabetic());
                if tok.starts_with("[REDACTED]") || !looks_like_token {
                    caps[0].to_string()
                } else {
                    bearer_hits += 1;
                    format!("{prefix}[REDACTED]")
                }
            })
            .into_owned();
        if bearer_hits > 0 {
            count += bearer_hits;
            current = replaced;
        }
    }

    {
        let snap = current.clone();
        let snap_bytes = snap.as_bytes();
        let mut upper_hits = 0usize;
        let replaced = UPPER_ENV_SECRET_RE
            .replace_all(&snap, |caps: &regex::Captures<'_>| {
                let full = caps.get(0).expect("full match");
                let prefix = &caps[1];
                let key = prefix.split('=').next().unwrap_or("").trim();
                if is_non_secret_token_count_var(key) {
                    return full.as_str().to_string();
                }
                let eq_rel = prefix.find('=').unwrap_or(0);
                let eq_abs = full.start() + eq_rel;
                if snap_bytes.get(eq_abs + 1) == Some(&b'=') {
                    return full.as_str().to_string();
                }
                let (val, quote) = if let Some(m) = caps.get(2) {
                    (m.as_str(), "'")
                } else if let Some(m) = caps.get(3) {
                    (m.as_str(), "\"")
                } else if let Some(m) = caps.get(4) {
                    (m.as_str(), "")
                } else {
                    return full.as_str().to_string();
                };
                if val.starts_with("[REDACTED]") || val == "REDACTED" {
                    return full.as_str().to_string();
                }
                if quote.is_empty() {
                    let next_b = snap_bytes.get(full.end()).copied();
                    if matches!(next_b, Some(b'(' | b'<' | b':' | b'[')) || val.contains("::") {
                        return full.as_str().to_string();
                    }
                }
                upper_hits += 1;
                format!("{prefix}{quote}[REDACTED]{quote}")
            })
            .into_owned();
        if upper_hits > 0 {
            count += upper_hits;
            current = replaced;
        }
    }

    {
        let snap = current.clone();
        let snap_bytes = snap.as_bytes();
        let mut cred_hits = 0usize;
        let replaced = NAMED_CRED_SECRET_RE
            .replace_all(&snap, |caps: &regex::Captures<'_>| {
                let full = caps.get(0).expect("full match");
                let prefix = &caps[1];
                let sep_m = caps.get(2).expect("sep match");
                let before_sep = sep_m
                    .start()
                    .checked_sub(1)
                    .and_then(|i| snap_bytes.get(i).copied());
                let after_sep = snap_bytes.get(sep_m.end()).copied();
                if matches!(before_sep, Some(b':' | b'!' | b'=' | b'<' | b'>'))
                    || matches!(after_sep, Some(b':' | b'='))
                {
                    return full.as_str().to_string();
                }
                let (val, quote) = if let Some(m) = caps.get(3) {
                    (m.as_str(), "'")
                } else if let Some(m) = caps.get(4) {
                    (m.as_str(), "\"")
                } else if let Some(m) = caps.get(5) {
                    (m.as_str(), "")
                } else {
                    return full.as_str().to_string();
                };
                if val.starts_with("[REDACTED]") || val == "REDACTED" {
                    return full.as_str().to_string();
                }
                if quote.is_empty() {
                    let next_b = snap_bytes.get(full.end()).copied();
                    if matches!(next_b, Some(b'(' | b'<' | b':' | b'[')) || val.contains("::") {
                        return full.as_str().to_string();
                    }
                    if sep_m.as_str() == ":"
                        && val.as_bytes()[0].is_ascii_uppercase()
                        && val.bytes().all(|b| b.is_ascii_alphabetic())
                    {
                        return full.as_str().to_string();
                    }
                }
                cred_hits += 1;
                format!("{prefix}{quote}[REDACTED]{quote}")
            })
            .into_owned();
        if cred_hits > 0 {
            count += cred_hits;
            current = replaced;
        }
    }

    RedactionResult {
        text: current,
        redacted: count > 0,
        count,
    }
}

pub fn redact_log_secrets_str(text: &str) -> String {
    redact_log_secrets(text).text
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
            raw_excerpt: (!tail.is_empty()).then(|| clip_excerpt(&tail, 15, 700)),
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
        if let Some(code) = effective_exit_code.filter(|&c| c != 0) {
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

fn normalize_abnormal_termination(raw: Option<&str>) -> Option<String> {
    let s = raw?.trim().to_ascii_lowercase();
    if s.is_empty() || matches!(s.as_str(), "normal" | "exited" | "none" | "ok") {
        None
    } else {
        Some(s)
    }
}

fn is_confine_trailer_line(line: &str) -> bool {
    let t = line.trim();
    t.starts_with("confine:")
        && (t.contains("peak-rss=")
            || t.contains("ran=")
            || t.contains("scope=")
            || t.contains("slice=")
            || t.contains("mode="))
}

fn extract_non_trailer_tail(files: &[LoadedLogFile], max_lines: usize) -> String {
    let mut collected: Vec<&str> = Vec::new();
    for f in files {
        for line in f.content.lines() {
            let trimmed = line.trim_end_matches('\r');
            if trimmed.trim().is_empty() || is_confine_trailer_line(trimmed) {
                continue;
            }
            collected.push(trimmed);
        }
    }
    let start = collected.len().saturating_sub(max_lines);
    collected[start..].join("\n")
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
        if !canon.starts_with(&wt_canon) || is_denied_secret_path(&canon) {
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
            if !canon_anc.starts_with(&wt_canon) || is_denied_secret_path(&canon_anc) {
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
        || is_denied_secret_path(&full_canon)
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
            let (cut, was_cut) = budget.truncate_text(&w);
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
