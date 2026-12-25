//! Deterministic parser for `pyright` (and `basedpyright`) text and JSON outputs.

use std::sync::LazyLock;

use regex::Regex;
use serde::Deserialize;

use crate::parsers::{normalize_repo_path, shell_quote_if_needed, RawFailure};

// Example:
//   /repo/src/app.py:42:10 - error: Argument of type "int" cannot be assigned... (reportArgumentType)
static PYRIGHT_LINE_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"^\s*([^\s:]+\.pyi?):(\d+):(\d+)\s+-\s+(error|warning|information):\s+(.+?)(?:\s+\(([A-Za-z][A-Za-z0-9_]+)\))?\s*$",
    )
    .expect("valid pyright line regex")
});

#[derive(Debug, Deserialize)]
struct PyrightJsonOutput {
    #[serde(rename = "generalDiagnostics", default)]
    general_diagnostics: Vec<PyrightJsonDiag>,
}

#[derive(Debug, Deserialize)]
struct PyrightJsonDiag {
    file: String,
    severity: String,
    message: String,
    #[serde(default)]
    rule: Option<String>,
    #[serde(default)]
    range: Option<PyrightJsonRange>,
}

#[derive(Debug, Deserialize)]
struct PyrightJsonRange {
    start: PyrightJsonPos,
}

#[derive(Debug, Deserialize)]
struct PyrightJsonPos {
    line: u32,
    #[serde(default)]
    character: u32,
}

/// Parses `pyright` JSON (`--outputjson`) or text diagnostics into [`RawFailure`] records.
pub fn parse(content: &str, worktree_dir: &str) -> Vec<RawFailure> {
    if let Some(json_failures) = try_parse_json(content, worktree_dir) {
        return json_failures;
    }

    let lines: Vec<&str> = content.lines().map(|l| l.trim_end_matches('\r')).collect();
    let mut failures = Vec::new();
    let mut i = 0;

    while i < lines.len() {
        let line = lines[i];
        if let Some(caps) = PYRIGHT_LINE_RE.captures(line) {
            let severity = caps[4].to_ascii_lowercase();
            // Exclude both `information` and `warning` diagnostics from failure counts.
            if severity != "error" {
                i += 1;
                continue;
            }
            let file = normalize_repo_path(&caps[1], worktree_dir);
            let line_no = caps[2].parse::<u32>().ok();
            let col_no = caps[3].parse::<u32>().ok();
            let mut msg = caps[5].trim().to_string();
            let mut rule = caps.get(6).map(|m| m.as_str().to_string());

            let mut excerpt_lines = vec![line.trim().to_string()];
            let mut j = i + 1;
            // Collect indented continuation lines (pyright multi-line type mismatch details).
            while j < lines.len() {
                let next = lines[j];
                if next.starts_with("    ") && !PYRIGHT_LINE_RE.is_match(next) {
                    let cont = next.trim();
                    if cont.is_empty() {
                        break;
                    }
                    // Trailing `(reportRule)` sometimes appears on the final continuation line.
                    if rule.is_none() {
                        if let Some((before, r)) = split_trailing_rule(cont) {
                            rule = Some(r);
                            if !before.is_empty() {
                                msg.push(' ');
                                msg.push_str(before);
                            }
                            excerpt_lines.push(cont.to_string());
                            j += 1;
                            continue;
                        }
                    }
                    msg.push(' ');
                    msg.push_str(cont);
                    excerpt_lines.push(cont.to_string());
                    j += 1;
                } else {
                    break;
                }
            }

            failures.push(build_pyright_failure(
                file,
                line_no,
                col_no,
                severity,
                rule,
                msg,
                excerpt_lines.join("\n"),
            ));
            i = j;
            continue;
        }
        i += 1;
    }

    failures
}

fn split_trailing_rule(text: &str) -> Option<(&str, String)> {
    let trimmed = text.trim();
    if !trimmed.ends_with(')') {
        return None;
    }
    let open = trimmed.rfind('(')?;
    let inner = &trimmed[open + 1..trimmed.len() - 1];
    if inner.starts_with("report") && inner.chars().all(|c| c.is_ascii_alphanumeric() || c == '_') {
        Some((trimmed[..open].trim_end(), inner.to_string()))
    } else {
        None
    }
}

fn try_parse_json(content: &str, worktree_dir: &str) -> Option<Vec<RawFailure>> {
    let trimmed = content.trim();
    if !trimmed.starts_with('{') || !trimmed.contains("\"generalDiagnostics\"") {
        return None;
    }
    let parsed: PyrightJsonOutput = serde_json::from_str(trimmed).ok()?;
    let mut out = Vec::new();
    for diag in parsed.general_diagnostics {
        let sev = diag.severity.to_ascii_lowercase();
        if sev != "error" {
            continue;
        }
        let file = normalize_repo_path(&diag.file, worktree_dir);
        // Pyright JSON positions are 0-based; convert to 1-based line/column.
        let line_no = diag.range.as_ref().map(|r| r.start.line.saturating_add(1));
        let col_no = diag
            .range
            .as_ref()
            .map(|r| r.start.character.saturating_add(1));
        let first_line_msg = diag.message.replace('\n', " ");
        let excerpt = format!(
            "{}:{}:{} - {}: {}{}",
            file,
            line_no.unwrap_or(0),
            col_no.unwrap_or(0),
            sev,
            first_line_msg,
            diag.rule
                .as_deref()
                .map(|r| format!(" ({r})"))
                .unwrap_or_default()
        );
        out.push(build_pyright_failure(
            file,
            line_no,
            col_no,
            sev,
            diag.rule,
            first_line_msg,
            excerpt,
        ));
    }
    Some(out)
}

fn build_pyright_failure(
    file: String,
    line: Option<u32>,
    col: Option<u32>,
    severity: String,
    rule: Option<String>,
    message: String,
    excerpt: String,
) -> RawFailure {
    let loc = match (line, col) {
        (Some(l), Some(c)) if c > 0 => format!("{file}:{l}:{c}"),
        (Some(l), _) => format!("{file}:{l}"),
        _ => file.clone(),
    };
    let rule_tag = rule
        .as_deref()
        .map(|r| format!(" [{r}]"))
        .unwrap_or_default();
    let summary = format!("pyright {severity}{rule_tag} at {loc}: {message}");
    let rule_doc = rule.as_ref().map(|r| format!("pyright:{r}"));
    let rerun_cmd = Some(format!("pyright {}", shell_quote_if_needed(&file)));
    let fp = format!(
        "pyright:{}:{}:{}:{}:{}",
        severity,
        rule.as_deref().unwrap_or("none"),
        file,
        line.unwrap_or(0),
        message.trim()
    );

    RawFailure {
        id_hint: None,
        tool: "pyright".to_string(),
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
