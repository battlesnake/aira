//! Generic fallback parser for Python, Rust, and Go tracebacks (plus generic
//! `file:line: error:` diagnostics) when no specialized runner header matched.

use std::sync::LazyLock;

use regex::Regex;

use crate::parsers::{
    clip_excerpt, is_in_repo_path, normalize_repo_path, split_test_and_callee_frames, RawFailure,
};

static PY_FRAME_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#"^\s*File "([^"]+)", line (\d+), in (\S+)"#)
        .expect("valid generic python frame regex")
});

static PY_EXC_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"^([A-Za-z_][A-Za-z0-9_.]*(?:Error|Exception|Warning|Interrupt|Exit))(?::\s*(.*))?$",
    )
    .expect("valid generic python exception regex")
});

static RUST_PANIC_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"^thread '([^']+)'(?:\s+\(\d+\))? panicked at (?:(?:'(.+)',\s*)?([^:\s]+\.rs):(\d+):(\d+))",
    )
    .expect("valid generic rust panic regex")
});

static GO_STACK_FILE_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s+([^\s:]+\.go):(\d+)(?:\s+\+0x[0-9a-fA-F]+)?\s*$")
        .expect("valid generic go stack file regex")
});

static GENERIC_ERR_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^([^\s:]+\.[A-Za-z0-9]+):(\d+)(?::\d+)?:\s*(?:error|ERROR|fatal):\s*(.+)$")
        .expect("valid generic error regex")
});

/// Parses generic Python / Rust / Go tracebacks across `content`, returning
/// every non-empty `(tool_name, failures)` group so mixed logs never hide one
/// language's traceback behind another.
pub fn parse_all(content: &str, worktree_dir: &str) -> Vec<(String, Vec<RawFailure>)> {
    let mut groups = Vec::new();

    let py = parse_python_tracebacks(content, worktree_dir);
    if !py.is_empty() {
        groups.push(("python-traceback".to_string(), py));
    }

    let rust = parse_rust_panics(content, worktree_dir);
    if !rust.is_empty() {
        groups.push(("rust-traceback".to_string(), rust));
    }

    let go = parse_go_panics(content, worktree_dir);
    if !go.is_empty() {
        groups.push(("go-traceback".to_string(), go));
    }

    let generic = parse_generic_errors(content, worktree_dir);
    if !generic.is_empty() {
        groups.push(("generic-error".to_string(), generic));
    }

    groups
}

/// Parses generic Python / Rust / Go tracebacks when no specific runner matched.
/// Returns `(tool_name, failures)`.
pub fn parse(content: &str, worktree_dir: &str) -> (String, Vec<RawFailure>) {
    parse_all(content, worktree_dir)
        .into_iter()
        .next()
        .unwrap_or_else(|| ("unknown".to_string(), Vec::new()))
}

fn parse_python_tracebacks(content: &str, worktree_dir: &str) -> Vec<RawFailure> {
    let lines: Vec<&str> = content.lines().map(|l| l.trim_end_matches('\r')).collect();
    let mut failures = Vec::new();
    let mut i = 0;

    while i < lines.len() {
        if lines[i].trim() == "Traceback (most recent call last):" {
            let start = i;
            i += 1;
            let mut frames: Vec<(String, u32)> = Vec::new();
            let mut exc_line: Option<String> = None;

            while i < lines.len() {
                let l = lines[i];
                if let Some(caps) = PY_FRAME_RE.captures(l) {
                    if let Ok(line_no) = caps[2].parse::<u32>() {
                        frames.push((caps[1].to_string(), line_no));
                    }
                    i += 1;
                    continue;
                }
                if !l.starts_with(' ') && !l.starts_with('\t') && !l.trim().is_empty() {
                    if PY_EXC_RE.is_match(l.trim()) {
                        exc_line = Some(l.trim().to_string());
                        i += 1;
                        break;
                    }
                    if !frames.is_empty() {
                        exc_line = Some(l.trim().to_string());
                        i += 1;
                        break;
                    }
                }
                if l.trim().is_empty() && !frames.is_empty() {
                    break;
                }
                i += 1;
            }

            if !frames.is_empty() || exc_line.is_some() {
                let (file_frame, callee_frame) =
                    split_test_and_callee_frames(&frames, worktree_dir);
                let summary = exc_line.unwrap_or_else(|| "Python traceback".to_string());
                let excerpt = clip_excerpt(&lines[start..i].join("\n"), 12, 600);
                let loc = callee_frame
                    .as_ref()
                    .or(file_frame.as_ref())
                    .map(|(f, l)| format!("{f}:{l}"))
                    .unwrap_or_default();
                failures.push(RawFailure {
                    id_hint: None,
                    tool: "python-traceback".to_string(),
                    summary: summary.clone(),
                    fingerprint_hint: Some(format!("py_tb:{loc}:{summary}")),
                    file: file_frame.as_ref().map(|(f, _)| f.clone()),
                    line: file_frame.as_ref().map(|(_, l)| *l),
                    callee_file: callee_frame.as_ref().map(|(f, _)| f.clone()),
                    callee_line: callee_frame.as_ref().map(|(_, l)| *l),
                    rule_doc: None,
                    rerun_cmd: None,
                    raw_excerpt: Some(excerpt),
                });
            }
            continue;
        }
        i += 1;
    }

    failures
}

fn parse_rust_panics(content: &str, worktree_dir: &str) -> Vec<RawFailure> {
    let lines: Vec<&str> = content.lines().map(|l| l.trim_end_matches('\r')).collect();
    let mut failures = Vec::new();
    let mut i = 0;

    while i < lines.len() {
        let trimmed = lines[i].trim();
        if let Some(caps) = RUST_PANIC_RE.captures(trimmed) {
            let thread = &caps[1];
            let old_msg = caps.get(2).map(|m| m.as_str().to_string());
            let file = normalize_repo_path(&caps[3], worktree_dir);
            let line_no = caps[4].parse::<u32>().ok();

            let msg = old_msg.unwrap_or_else(|| {
                lines
                    .get(i + 1)
                    .map(|s| s.trim().to_string())
                    .filter(|s| !s.is_empty())
                    .unwrap_or_else(|| "panicked".to_string())
            });
            let end = (i + 5).min(lines.len());
            let excerpt = clip_excerpt(&lines[i..end].join("\n"), 6, 400);
            failures.push(RawFailure {
                id_hint: None,
                tool: "rust-traceback".to_string(),
                summary: format!(
                    "thread '{thread}' panicked at {file}:{}: {msg}",
                    line_no.unwrap_or(0)
                ),
                fingerprint_hint: Some(format!("rust_panic:{file}:{}:{msg}", line_no.unwrap_or(0))),
                file: Some(file),
                line: line_no,
                callee_file: None,
                callee_line: None,
                rule_doc: None,
                rerun_cmd: None,
                raw_excerpt: Some(excerpt),
            });
        }
        i += 1;
    }

    failures
}

fn parse_go_panics(content: &str, worktree_dir: &str) -> Vec<RawFailure> {
    let lines: Vec<&str> = content.lines().map(|l| l.trim_end_matches('\r')).collect();
    let mut failures = Vec::new();
    let mut i = 0;

    while i < lines.len() {
        if let Some(msg) = lines[i].strip_prefix("panic: ") {
            let start = i;
            let panic_msg = msg.trim().to_string();
            i += 1;
            let mut frames: Vec<(String, u32)> = Vec::new();
            while i < lines.len() && i < start + 60 {
                let l = lines[i];
                if l.starts_with("panic: ") {
                    break;
                }
                if let Some(caps) = GO_STACK_FILE_RE.captures(l) {
                    if let Ok(line_no) = caps[2].parse::<u32>() {
                        let p = normalize_repo_path(&caps[1], worktree_dir);
                        if is_in_repo_path(&p, worktree_dir) {
                            frames.push((p, line_no));
                        }
                    }
                }
                i += 1;
            }
            frames.reverse();
            let (file_frame, callee_frame) = split_test_and_callee_frames(&frames, worktree_dir);
            let loc = callee_frame
                .as_ref()
                .or(file_frame.as_ref())
                .map(|(f, l)| format!("{f}:{l}"))
                .unwrap_or_default();
            failures.push(RawFailure {
                id_hint: None,
                tool: "go-traceback".to_string(),
                summary: format!("panic: {panic_msg}"),
                fingerprint_hint: Some(format!("go_panic:{loc}:{panic_msg}")),
                file: file_frame.as_ref().map(|(f, _)| f.clone()),
                line: file_frame.as_ref().map(|(_, l)| *l),
                callee_file: callee_frame.as_ref().map(|(f, _)| f.clone()),
                callee_line: callee_frame.as_ref().map(|(_, l)| *l),
                rule_doc: None,
                rerun_cmd: None,
                raw_excerpt: Some(clip_excerpt(&lines[start..i].join("\n"), 12, 600)),
            });
            continue;
        }
        i += 1;
    }

    failures
}

fn parse_generic_errors(content: &str, worktree_dir: &str) -> Vec<RawFailure> {
    let mut failures = Vec::new();
    for raw_line in content.lines() {
        let line = raw_line.trim();
        if let Some(caps) = GENERIC_ERR_RE.captures(line) {
            let file = normalize_repo_path(&caps[1], worktree_dir);
            let line_no = caps[2].parse::<u32>().ok();
            let msg = caps[3].trim().to_string();
            failures.push(RawFailure {
                id_hint: None,
                tool: "generic-error".to_string(),
                summary: format!("{file}:{}: {msg}", line_no.unwrap_or(0)),
                fingerprint_hint: Some(format!("generic:{file}:{}:{msg}", line_no.unwrap_or(0))),
                file: Some(file),
                line: line_no,
                callee_file: None,
                callee_line: None,
                rule_doc: None,
                rerun_cmd: None,
                raw_excerpt: Some(line.to_string()),
            });
        }
    }
    failures
}
