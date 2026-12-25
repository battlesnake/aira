//! Deterministic parser for `cargo test` and `rustc` compiler errors.

use std::collections::HashSet;
use std::sync::LazyLock;

use regex::Regex;

use crate::parsers::{
    clip_excerpt, is_in_repo_path, is_test_path, normalize_repo_path, shell_quote_if_needed,
    split_test_and_callee_frames, RawFailure,
};

static RUSTC_ERR_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^error(?:\[(E\d{4})\])?:\s+(.+)$").expect("valid rustc error regex")
});

static RUSTC_SPAN_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s*-->\s+([^:\s]+):(\d+):(\d+)\s*$").expect("valid rustc span regex")
});

static COMPILING_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s*Compiling\s+([A-Za-z0-9_-]+)\s+v").expect("valid compiling regex")
});

static TEST_STDOUT_HDR_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^----\s+([^\s]+)\s+stdout\s+----$").expect("valid cargo test stdout hdr regex")
});

static TEST_FAILED_LINE_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^test\s+([^\s]+)\s+\.\.\.\s+FAILED\s*$").expect("valid cargo test failed regex")
});

// Rust 1.73+ & Rust 1.95+ (with optional `(tid)`):
// `thread 'foo::bar' panicked at crates/x/src/lib.rs:42:9:`
// `thread 'foo::bar' (12345) panicked at crates/x/src/lib.rs:42:9:`
static PANIC_NEW_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^thread '([^']+)'(?:\s+\(\d+\))? panicked at ([^:\s]+):(\d+):(\d+):?\s*$")
        .expect("valid rust new panic regex")
});

// Older Rust (with optional `(tid)`):
// `thread 'foo::bar' panicked at 'msg', crates/x/src/lib.rs:42:9`
static PANIC_OLD_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^thread '([^']+)'(?:\s+\(\d+\))? panicked at '(.+)', ([^:\s]+):(\d+):(\d+)\s*$")
        .expect("valid rust old panic regex")
});

static BACKTRACE_AT_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s+at\s+([^:\s]+):(\d+)(?::\d+)?\s*$").expect("valid rust backtrace at regex")
});

/// Parses `rustc` compiler errors and `cargo test` test failures into [`RawFailure`] records.
pub fn parse(content: &str, worktree_dir: &str) -> Vec<RawFailure> {
    if !looks_like_cargo_or_rustc(content) {
        return Vec::new();
    }

    let mut failures = Vec::new();
    let lines: Vec<&str> = content.lines().map(|l| l.trim_end_matches('\r')).collect();

    let mut last_crate: Option<String> = None;
    for line in &lines {
        if let Some(caps) = COMPILING_RE.captures(line) {
            last_crate = Some(caps[1].to_string());
        }
    }

    // 1. Parse rustc compiler errors (`error[E0308]: ...` + ` --> file.rs:line:col`)
    let mut i = 0;
    while i < lines.len() {
        let line = lines[i];
        if let Some(caps) = RUSTC_ERR_RE.captures(line) {
            let code = caps.get(1).map(|m| m.as_str().to_string());
            let msg = caps[2].trim().to_string();
            if is_rustc_meta_summary(&msg) {
                i += 1;
                continue;
            }

            // Look ahead a few lines for ` --> path:line:col`
            let mut span: Option<(String, u32)> = None;
            let mut excerpt = vec![line.to_string()];
            let mut j = i + 1;
            while j < lines.len() && j <= i + 12 {
                let next = lines[j];
                if RUSTC_ERR_RE.is_match(next) || TEST_STDOUT_HDR_RE.is_match(next) {
                    break;
                }
                if span.is_none() {
                    if let Some(scaps) = RUSTC_SPAN_RE.captures(next) {
                        if let Ok(line_no) = scaps[2].parse::<u32>() {
                            span = Some((normalize_repo_path(&scaps[1], worktree_dir), line_no));
                        }
                    }
                }
                if excerpt.len() < 8 && !next.trim().is_empty() {
                    excerpt.push(next.to_string());
                }
                if next.trim().is_empty() && span.is_some() {
                    break;
                }
                j += 1;
            }

            // Only emit rustc compiler error if we found a span or an explicit `error[E....]` code.
            if span.is_some() || code.is_some() {
                let summary = match &code {
                    Some(c) => format!("error[{c}]: {msg}"),
                    None => format!("error: {msg}"),
                };
                let rerun_cmd = match &last_crate {
                    Some(pkg) => format!("cargo check -p {}", shell_quote_if_needed(pkg)),
                    None => "cargo check".to_string(),
                };
                let fp = format!(
                    "rustc:{}:{}:{}:{}",
                    code.as_deref().unwrap_or("err"),
                    span.as_ref().map(|(f, _)| f.as_str()).unwrap_or(""),
                    span.as_ref().map(|(_, l)| *l).unwrap_or(0),
                    msg
                );
                failures.push(RawFailure {
                    id_hint: None,
                    tool: "cargo".to_string(),
                    summary,
                    fingerprint_hint: Some(fp),
                    file: span.as_ref().map(|(f, _)| f.clone()),
                    line: span.as_ref().map(|(_, l)| *l),
                    callee_file: None,
                    callee_line: None,
                    rule_doc: code.map(|c| format!("rustc --explain {c}")),
                    rerun_cmd: Some(rerun_cmd),
                    raw_excerpt: Some(clip_excerpt(&excerpt.join("\n"), 8, 500)),
                });
                i = j;
                continue;
            }
        }
        i += 1;
    }

    // 2. Parse `cargo test` `---- <test_name> stdout ----` sections
    let mut covered_tests: HashSet<String> = HashSet::new();
    let mut i = 0;
    while i < lines.len() {
        if let Some(caps) = TEST_STDOUT_HDR_RE.captures(lines[i].trim()) {
            let test_name = caps[1].to_string();
            let mut body = Vec::new();
            let mut j = i + 1;
            while j < lines.len() {
                let l = lines[j];
                if TEST_STDOUT_HDR_RE.is_match(l.trim())
                    || l.trim() == "failures:"
                    || l.starts_with("test result:")
                {
                    break;
                }
                body.push(l);
                j += 1;
            }

            covered_tests.insert(test_name.clone());
            failures.push(parse_cargo_test_block(&test_name, &body, worktree_dir));
            i = j;
            continue;
        }
        i += 1;
    }

    // 3. Parse any `test <name> ... FAILED` lines without a captured stdout block
    for line in &lines {
        if let Some(caps) = TEST_FAILED_LINE_RE.captures(line.trim()) {
            let test_name = caps[1].to_string();
            if covered_tests.contains(&test_name) {
                continue;
            }
            covered_tests.insert(test_name.clone());
            failures.push(RawFailure {
                id_hint: None,
                tool: "cargo".to_string(),
                summary: format!("test {test_name} FAILED"),
                fingerprint_hint: Some(format!("cargo_test:{test_name}")),
                file: None,
                line: None,
                callee_file: None,
                callee_line: None,
                rule_doc: None,
                rerun_cmd: Some(format!("cargo test {}", shell_quote_if_needed(&test_name))),
                raw_excerpt: Some(line.trim().to_string()),
            });
        }
    }

    failures
}

fn looks_like_cargo_or_rustc(content: &str) -> bool {
    content.contains("error[E")
        || content.contains("... FAILED")
        || content.contains("test result: FAILED")
        || (content.contains("panicked at ") && content.contains(".rs:"))
        || (content.contains(" --> ") && content.contains(".rs:"))
}

fn is_rustc_meta_summary(msg: &str) -> bool {
    msg.starts_with("could not compile ")
        || msg.starts_with("aborting due to ")
        || msg.starts_with("test failed, to rerun")
        || msg.starts_with("process didn't exit successfully")
}

fn parse_cargo_test_block(test_name: &str, body: &[&str], worktree_dir: &str) -> RawFailure {
    let mut panic_loc: Option<(String, u32)> = None;
    let mut panic_msg_lines: Vec<String> = Vec::new();
    let mut bt_frames: Vec<(String, u32)> = Vec::new();

    let mut idx = 0;
    while idx < body.len() {
        let line = body[idx].trim();
        if let Some(caps) = PANIC_NEW_RE.captures(line) {
            if let Ok(line_no) = caps[3].parse::<u32>() {
                panic_loc = Some((normalize_repo_path(&caps[2], worktree_dir), line_no));
            }
            let mut k = idx + 1;
            while k < body.len() && panic_msg_lines.len() < 4 {
                let next = body[k].trim();
                if next.is_empty()
                    || next.starts_with("note: run with")
                    || next.starts_with("stack backtrace:")
                {
                    break;
                }
                panic_msg_lines.push(next.to_string());
                k += 1;
            }
            idx = k;
            continue;
        }
        if let Some(caps) = PANIC_OLD_RE.captures(line) {
            panic_msg_lines.push(caps[2].trim().to_string());
            if let Ok(line_no) = caps[4].parse::<u32>() {
                panic_loc = Some((normalize_repo_path(&caps[3], worktree_dir), line_no));
            }
            idx += 1;
            continue;
        }
        if let Some(caps) = BACKTRACE_AT_RE.captures(body[idx]) {
            if let Ok(line_no) = caps[2].parse::<u32>() {
                let p = normalize_repo_path(&caps[1], worktree_dir);
                if is_in_repo_path(&p, worktree_dir) {
                    bt_frames.push((p, line_no));
                }
            }
        }
        idx += 1;
    }

    // Rust backtraces print innermost frame first (0 = panic site, N = test caller).
    // Reverse to outermost -> innermost for split_test_and_callee_frames.
    bt_frames.reverse();
    if let Some(ref loc) = panic_loc {
        if !bt_frames.contains(loc) {
            bt_frames.push(loc.clone());
        }
    }

    let (mut file_frame, mut callee_frame) = split_test_and_callee_frames(&bt_frames, worktree_dir);
    if file_frame.is_none() {
        file_frame = panic_loc.clone();
    } else if callee_frame.is_none() {
        if let (Some(ref ff), Some(ref pl)) = (&file_frame, &panic_loc) {
            if ff != pl && is_test_path(&ff.0) && !is_test_path(&pl.0) {
                callee_frame = Some(pl.clone());
            }
        }
    }
    if file_frame == callee_frame {
        callee_frame = None;
    }

    let detail = if panic_msg_lines.is_empty() {
        "panicked".to_string()
    } else {
        panic_msg_lines.join(" | ")
    };

    let summary = format!("test {test_name} FAILED: {detail}");
    let fp = format!(
        "cargo_test:{}:{}:{}:{}",
        test_name,
        file_frame.as_ref().map(|(f, _)| f.as_str()).unwrap_or(""),
        callee_frame.as_ref().map(|(f, _)| f.as_str()).unwrap_or(""),
        panic_msg_lines
            .first()
            .map(|s| s.as_str())
            .unwrap_or("panic")
    );

    let raw_excerpt = clip_excerpt(&body.join("\n"), 12, 600);

    RawFailure {
        id_hint: None,
        tool: "cargo".to_string(),
        summary,
        fingerprint_hint: Some(fp),
        file: file_frame.as_ref().map(|(f, _)| f.clone()),
        line: file_frame.as_ref().map(|(_, l)| *l),
        callee_file: callee_frame.as_ref().map(|(f, _)| f.clone()),
        callee_line: callee_frame.as_ref().map(|(_, l)| *l),
        rule_doc: None,
        rerun_cmd: Some(format!("cargo test {}", shell_quote_if_needed(test_name))),
        raw_excerpt: Some(raw_excerpt),
    }
}
