//! Deterministic parser for `covers:` / `verifies:` traceability check failures.

use std::sync::LazyLock;

use regex::Regex;

use crate::parsers::{normalize_repo_path, RawFailure};

// Site-bearing traceability failure:
//   src/foo.py:42: dangling covers: AIRA-999 not found in registry
//   ERROR: internal/store/x.go:18: unknown verifies: VR-404
static TRACE_SITE_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"(?i)^(?:(?:ERROR|FAIL|WARN)(?:\s+traceability)?:\s*)?([^\s:]+\.[A-Za-z0-9]+):(\d+)(?::\d+)?:\s*(.*(?:covers:|verifies:).*)$",
    )
    .expect("valid traceability site regex")
});

// ID-bearing traceability failure without a file:line:
//   ERROR: VR-207 missing verifies: site
//   UNCOVERED: REQ-12 (no covers: citation)
//   MISSING_VERIFIES: AIRA-101 has no verifies: test site
//   traceability: AIRA-42 missing covers: citation
static TRACE_MISSING_ID_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"(?i)^(?:ERROR|FAIL|UNCOVERED|UNVERIFIED|MISSING_COVERS|MISSING_VERIFIES|TRACEABILITY)(?:\s+traceability)?:\s*(.+)$",
    )
    .expect("valid traceability missing id regex")
});

static REQ_ID_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"\b([A-Z][A-Z0-9]*-\d+)\b").expect("valid req id regex"));

/// Parses `covers:`/`verifies:` traceability gate failures into [`RawFailure`] records.
pub fn parse(content: &str, worktree_dir: &str) -> Vec<RawFailure> {
    if !looks_like_traceability(content) {
        return Vec::new();
    }

    let mut failures = Vec::new();

    for raw_line in content.lines() {
        let line = raw_line.trim();
        if line.is_empty() {
            continue;
        }

        if let Some(caps) = TRACE_SITE_RE.captures(line) {
            let file = normalize_repo_path(&caps[1], worktree_dir);
            let line_no = caps[2].parse::<u32>().ok();
            let detail = caps[3].trim().to_string();
            let lower = detail.to_ascii_lowercase();
            // Avoid accidentally matching plain source code lines that aren't failure diagnostics.
            if !has_traceability_error_word(&lower)
                && !line.to_ascii_lowercase().starts_with("error")
                && !line.to_ascii_lowercase().starts_with("fail")
            {
                continue;
            }
            let kind = infer_citation_kind(&lower);
            let ids = extract_req_ids(&detail);
            let id_tag = if ids.is_empty() {
                String::new()
            } else {
                format!(" [{}]", ids.join(", "))
            };
            let summary = format!(
                "traceability ({kind}) at {file}:{}{id_tag}: {detail}",
                line_no.unwrap_or(0)
            );
            let fp = format!(
                "traceability:{kind}:{}:{}:{}",
                file,
                line_no.unwrap_or(0),
                ids.join(",")
            );
            failures.push(RawFailure {
                id_hint: None,
                tool: "traceability".to_string(),
                summary,
                fingerprint_hint: Some(fp),
                file: Some(file),
                line: line_no,
                callee_file: None,
                callee_line: None,
                rule_doc: Some(format!("traceability:{kind}")),
                rerun_cmd: None,
                raw_excerpt: Some(line.to_string()),
            });
            continue;
        }

        if let Some(caps) = TRACE_MISSING_ID_RE.captures(line) {
            let body = caps[1].trim();
            let lower_line = line.to_ascii_lowercase();
            let mentions_trace = lower_line.contains("covers:")
                || lower_line.contains("verifies:")
                || lower_line.contains("missing_covers")
                || lower_line.contains("missing_verifies")
                || lower_line.contains("uncovered")
                || lower_line.contains("unverified")
                || lower_line.contains("traceability")
                || lower_line.contains("dangling")
                || lower_line.contains("missing covers")
                || lower_line.contains("missing verifies");

            if !mentions_trace {
                continue;
            }

            let ids = extract_req_ids(body);
            if ids.is_empty()
                && !lower_line.contains("covers:")
                && !lower_line.contains("verifies:")
            {
                continue;
            }

            let kind = infer_citation_kind(&lower_line);
            let id_key = if ids.is_empty() {
                body.to_string()
            } else {
                ids.join(",")
            };
            let summary = format!("traceability ({kind}): {body}");
            failures.push(RawFailure {
                id_hint: None,
                tool: "traceability".to_string(),
                summary,
                fingerprint_hint: Some(format!("traceability:{kind}:{id_key}")),
                file: None,
                line: None,
                callee_file: None,
                callee_line: None,
                rule_doc: Some(format!("traceability:{kind}")),
                rerun_cmd: None,
                raw_excerpt: Some(line.to_string()),
            });
        }
    }

    failures
}

fn looks_like_traceability(content: &str) -> bool {
    let lower = content.to_ascii_lowercase();
    let has_citation_marker = lower.contains("covers:")
        || lower.contains("verifies:")
        || lower.contains("missing_covers")
        || lower.contains("missing_verifies")
        || lower.contains("traceability");
    if !has_citation_marker {
        return false;
    }
    has_traceability_error_word(&lower)
        || lower.contains("traceability check failed")
        || lower.contains("traceability:")
        || lower.contains("missing_covers:")
        || lower.contains("missing_verifies:")
        || lower.contains("uncovered:")
        || lower.contains("unverified:")
}

fn has_traceability_error_word(lower: &str) -> bool {
    lower.contains("missing")
        || lower.contains("dangling")
        || lower.contains("unknown")
        || lower.contains("not found")
        || lower.contains("uncovered")
        || lower.contains("unverified")
        || lower.contains("orphan")
        || lower.contains("invalid id")
        || lower.contains("dead id")
}

fn infer_citation_kind(lower: &str) -> &'static str {
    let has_covers = lower.contains("covers") || lower.contains("uncovered");
    let has_verifies = lower.contains("verifies") || lower.contains("unverified");
    match (has_covers, has_verifies) {
        (true, true) => "covers+verifies",
        (false, true) => "verifies",
        _ => "covers",
    }
}

fn extract_req_ids(text: &str) -> Vec<String> {
    let mut ids = Vec::new();
    for caps in REQ_ID_RE.captures_iter(text) {
        let id = caps[1].to_string();
        if !ids.contains(&id) {
            ids.push(id);
        }
    }
    ids
}
