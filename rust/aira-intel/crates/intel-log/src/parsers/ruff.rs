//! Deterministic parser for `ruff` text (concise + modern multiline) and JSON outputs.

use std::sync::LazyLock;

use regex::Regex;
use serde::Deserialize;

use crate::parsers::{normalize_repo_path, shell_quote_if_needed, RawFailure};

// Concise format: `path/to/file.py:12:5: E501 Line too long (95 > 88)`
// or `path/to/file.py:12:5: F401 [*] `os` imported but unused`
static RUFF_CONCISE_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^([^\s:]+\.pyi?):(\d+):(\d+):\s+([A-Z]{1,6}\d{3,4})\s+(?:\[\*\]\s+)?(.+)$")
        .expect("valid ruff concise regex")
});

// Modern ruff header line: `F401 [*] `os` imported but unused` or `E501 Line too long`
static RUFF_MODERN_HDR_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^([A-Z]{1,6}\d{3,4})\s+(?:\[\*\]\s+)?(.+)$")
        .expect("valid ruff modern header regex")
});

static RUFF_ARROW_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s*-->\s+([^\s:]+\.pyi?):(\d+):(\d+)\s*$").expect("valid ruff arrow regex")
});

#[derive(Debug, Deserialize)]
struct RuffJsonItem {
    #[serde(default)]
    code: Option<String>,
    #[serde(default)]
    message: String,
    #[serde(default)]
    filename: String,
    #[serde(default)]
    location: Option<RuffJsonLoc>,
    #[serde(default)]
    url: Option<String>,
}

#[derive(Debug, Deserialize)]
struct RuffJsonLoc {
    row: u32,
    #[serde(default)]
    column: u32,
}

/// Parses `ruff` JSON or text output into [`RawFailure`] records.
pub fn parse(content: &str, worktree_dir: &str) -> Vec<RawFailure> {
    if let Some(json_failures) = try_parse_json(content, worktree_dir) {
        return json_failures;
    }

    let mut failures = Vec::new();
    let lines: Vec<&str> = content.lines().map(|l| l.trim_end_matches('\r')).collect();
    let mut i = 0;

    while i < lines.len() {
        let line = lines[i];

        if let Some(caps) = RUFF_CONCISE_RE.captures(line) {
            let file = normalize_repo_path(&caps[1], worktree_dir);
            let line_no = caps[2].parse::<u32>().ok();
            let col_no = caps[3].parse::<u32>().ok();
            let code = caps[4].to_string();
            let msg = caps[5].trim().to_string();

            failures.push(build_ruff_failure(
                file,
                line_no,
                col_no,
                code,
                msg,
                None,
                line.to_string(),
            ));
            i += 1;
            continue;
        }

        if let Some(hdr_caps) = RUFF_MODERN_HDR_RE.captures(line) {
            if i + 1 < lines.len() {
                if let Some(arrow_caps) = RUFF_ARROW_RE.captures(lines[i + 1]) {
                    let code = hdr_caps[1].to_string();
                    let msg = hdr_caps[2].trim().to_string();
                    let file = normalize_repo_path(&arrow_caps[1], worktree_dir);
                    let line_no = arrow_caps[2].parse::<u32>().ok();
                    let col_no = arrow_caps[3].parse::<u32>().ok();

                    // Capture the short snippet lines (` | ...`) right below ` --> `.
                    let mut excerpt = vec![line.to_string(), lines[i + 1].to_string()];
                    let mut j = i + 2;
                    while j < lines.len() && excerpt.len() < 7 {
                        let l = lines[j];
                        if l.trim().is_empty()
                            || RUFF_MODERN_HDR_RE.is_match(l)
                            || RUFF_CONCISE_RE.is_match(l)
                        {
                            break;
                        }
                        if l.contains('|') || l.trim_start().starts_with("help:") {
                            excerpt.push(l.to_string());
                            j += 1;
                        } else {
                            break;
                        }
                    }

                    failures.push(build_ruff_failure(
                        file,
                        line_no,
                        col_no,
                        code,
                        msg,
                        None,
                        excerpt.join("\n"),
                    ));
                    i = j;
                    continue;
                }
            }
        }

        i += 1;
    }

    failures
}

fn try_parse_json(content: &str, worktree_dir: &str) -> Option<Vec<RawFailure>> {
    let trimmed = content.trim();
    if !trimmed.starts_with('[') {
        return None;
    }
    let items: Vec<RuffJsonItem> = serde_json::from_str(trimmed).ok()?;
    if items.is_empty() {
        return None;
    }
    // Verify it actually looks like ruff JSON output.
    if !items
        .iter()
        .any(|it| !it.filename.is_empty() && !it.message.is_empty() && it.location.is_some())
    {
        return None;
    }

    let mut out = Vec::with_capacity(items.len());
    for item in items {
        if item.filename.is_empty() && item.message.is_empty() {
            continue;
        }
        let file = normalize_repo_path(&item.filename, worktree_dir);
        let line_no = item.location.as_ref().map(|l| l.row);
        let col_no = item.location.as_ref().map(|l| l.column);
        let code = item.code.unwrap_or_else(|| "RUFF".to_string());
        let excerpt = format!(
            "{}:{}:{}: {} {}",
            file,
            line_no.unwrap_or(0),
            col_no.unwrap_or(0),
            code,
            item.message
        );
        out.push(build_ruff_failure(
            file,
            line_no,
            col_no,
            code,
            item.message,
            item.url,
            excerpt,
        ));
    }
    Some(out)
}

fn build_ruff_failure(
    file: String,
    line: Option<u32>,
    col: Option<u32>,
    code: String,
    message: String,
    url: Option<String>,
    excerpt: String,
) -> RawFailure {
    let loc_suffix = match (line, col) {
        (Some(l), Some(c)) if c > 0 => format!("{file}:{l}:{c}"),
        (Some(l), _) => format!("{file}:{l}"),
        _ => file.clone(),
    };
    let summary = format!("{code} at {loc_suffix}: {message}");
    let rule_doc = url.or_else(|| Some(format!("ruff:{code}")));
    let rerun_cmd = Some(format!("ruff check {}", shell_quote_if_needed(&file)));

    // Fingerprint by rule + file + line so duplicate invocations collapse while
    // distinct diagnostics remain distinct unless exact duplicates occur.
    let fp = format!(
        "ruff:{}:{}:{}:{}",
        code,
        file,
        line.unwrap_or(0),
        message.trim()
    );

    RawFailure {
        id_hint: None,
        tool: "ruff".to_string(),
        summary,
        fingerprint_hint: Some(fp),
        file: Some(file),
        line,
        callee_file: None,
        callee_line: None,
        rule_doc,
        rerun_cmd,
        raw_excerpt: Some(excerpt),
    }
}
