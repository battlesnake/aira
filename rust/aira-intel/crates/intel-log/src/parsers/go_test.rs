//! Deterministic parser for `go test` output: failing tests, subtests,
//! `file_test.go:line:` assertions, panic stacks, race detector stacks, and build errors.

use std::collections::{HashMap, HashSet};
use std::fs;
use std::path::Path;
use std::sync::LazyLock;

use regex::Regex;

use crate::parsers::{
    clip_excerpt, is_in_repo_path, is_test_path, normalize_repo_path, shell_quote_if_needed,
    split_test_and_callee_frames, RawFailure,
};

static GO_RUN_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^=== RUN\s+(\S+)\s*$").expect("valid go run regex"));

static GO_FAIL_TEST_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s*--- FAIL:\s+(\S+)\s+\([^)]*\)\s*$").expect("valid go fail test regex")
});

static GO_PKG_FAIL_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^FAIL\t([^\t\s]+)(?:\t|\s)").expect("valid go pkg fail regex"));

static GO_TEST_LOG_LOC_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s+([A-Za-z0-9_./-]+\.go):(\d+):\s*(.*)$").expect("valid go test loc regex")
});

static GO_STACK_FILE_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s+([^\s:]+\.go):(\d+)(?:\s+\+0x[0-9a-fA-F]+)?\s*$")
        .expect("valid go stack file regex")
});

static GO_BUILD_HDR_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^#\s+([^\s]+)").expect("valid go build hdr regex"));

static GO_BUILD_ERR_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^([^\s:]+\.go):(\d+)(?::(\d+))?:\s+(.+)$").expect("valid go build err regex")
});

#[derive(Debug, Default, Clone)]
struct TestCapture {
    lines: Vec<String>,
    assertion_loc: Option<(String, u32)>,
    assertion_msg: Option<String>,
    stack_frames: Vec<(String, u32)>,
    race_summary: Option<String>,
    panic_msg: Option<String>,
}

/// Parses `go test` logs into structured [`RawFailure`] records.
pub fn parse(content: &str, worktree_dir: &str) -> Vec<RawFailure> {
    if !looks_like_go_test(content) {
        return Vec::new();
    }

    let module_path = read_go_module_path(worktree_dir);
    let lines: Vec<&str> = content.lines().map(|l| l.trim_end_matches('\r')).collect();

    // First pass: map test blocks to their package via `FAIL\t<pkg>` lines.
    // `go test ./...` outputs package blocks sequentially; each `FAIL\t<pkg>` closes the current package.
    let mut pkg_blocks: Vec<(Option<String>, Vec<&str>)> = Vec::new();
    let mut current_lines: Vec<&str> = Vec::new();
    for line in &lines {
        current_lines.push(line);
        if let Some(caps) = GO_PKG_FAIL_RE.captures(line) {
            let pkg = caps[1].to_string();
            pkg_blocks.push((Some(pkg), std::mem::take(&mut current_lines)));
        }
    }
    if !current_lines.is_empty() {
        pkg_blocks.push((None, current_lines));
    }

    let mut failures = Vec::new();
    for (pkg, block_lines) in pkg_blocks {
        let rel_pkg = pkg
            .as_deref()
            .map(|p| resolve_go_pkg_rel_dir(p, module_path.as_deref(), worktree_dir));
        parse_package_block(
            &block_lines,
            pkg.as_deref(),
            rel_pkg.as_deref(),
            worktree_dir,
            &mut failures,
        );
    }

    failures
}

fn looks_like_go_test(content: &str) -> bool {
    content.contains("--- FAIL:")
        || content.contains("=== RUN   ")
        || content.contains("WARNING: DATA RACE")
        || content.lines().any(|l| GO_PKG_FAIL_RE.is_match(l))
}

fn parse_package_block(
    lines: &[&str],
    raw_pkg: Option<&str>,
    rel_pkg: Option<&str>,
    worktree_dir: &str,
    out: &mut Vec<RawFailure>,
) {
    // Check for build failure lines (`# pkg` + `file.go:line:col: msg`).
    let mut in_build_section = false;
    let mut build_pkg: Option<String> = None;
    let mut build_errors: Vec<RawFailure> = Vec::new();
    for line in lines {
        if let Some(caps) = GO_BUILD_HDR_RE.captures(line) {
            in_build_section = true;
            build_pkg = Some(caps[1].to_string());
            continue;
        }
        if in_build_section {
            if line.starts_with("FAIL\t") || line.starts_with("=== RUN") || line.starts_with("--- ")
            {
                in_build_section = false;
                continue;
            }
            if let Some(caps) = GO_BUILD_ERR_RE.captures(line.trim()) {
                let file = normalize_repo_path(&caps[1], worktree_dir);
                let line_no = caps[2].parse::<u32>().ok();
                let msg = caps[4].trim().to_string();
                let pkg_arg = rel_pkg
                    .map(format_go_pkg_arg)
                    .or_else(|| {
                        build_pkg.as_deref().map(|p| {
                            format_go_pkg_arg(&resolve_go_pkg_rel_dir(p, None, worktree_dir))
                        })
                    })
                    .unwrap_or_else(|| "./...".to_string());
                build_errors.push(RawFailure {
                    id_hint: None,
                    tool: "go_test".to_string(),
                    summary: format!("go build error at {file}:{}: {msg}", line_no.unwrap_or(0)),
                    fingerprint_hint: Some(format!(
                        "go_build:{}:{}:{}",
                        file,
                        line_no.unwrap_or(0),
                        msg
                    )),
                    file: Some(file),
                    line: line_no,
                    callee_file: None,
                    callee_line: None,
                    rule_doc: None,
                    rerun_cmd: Some(format!("go test {}", shell_quote_if_needed(&pkg_arg))),
                    raw_excerpt: Some(line.trim().to_string()),
                });
            }
        }
    }
    out.extend(build_errors);

    // Track per-test output lines, assertion locations, panics, and race stacks.
    let mut captures: HashMap<String, TestCapture> = HashMap::new();
    let mut failed_order: Vec<String> = Vec::new();
    let mut current_test: Option<String> = None;
    let mut in_race = false;
    let mut race_header_lines: Vec<String> = Vec::new();
    let mut race_frames: Vec<(String, u32)> = Vec::new();
    let mut orphan_race_frames: Vec<(String, u32)> = Vec::new();
    let mut orphan_race_summary: Option<String> = None;
    let mut in_panic = false;
    let mut panic_msg: Option<String> = None;
    let mut panic_frames: Vec<(String, u32)> = Vec::new();

    for line in lines {
        if let Some(caps) = GO_RUN_RE.captures(line.trim()) {
            let name = caps[1].to_string();
            captures.entry(name.clone()).or_default();
            current_test = Some(name);
            continue;
        }

        if line.trim() == "WARNING: DATA RACE" {
            in_race = true;
            race_header_lines.clear();
            race_frames.clear();
            continue;
        }

        if in_race {
            if line.trim().starts_with("==================") {
                in_race = false;
                let summary = if race_header_lines.is_empty() {
                    "WARNING: DATA RACE".to_string()
                } else {
                    format!("WARNING: DATA RACE ({})", race_header_lines.join(" vs "))
                };
                if let Some(ref test_name) = current_test {
                    let cap = captures.entry(test_name.clone()).or_default();
                    cap.race_summary = Some(summary);
                    cap.stack_frames.extend(race_frames.iter().cloned());
                } else {
                    orphan_race_summary = Some(summary);
                    orphan_race_frames.extend(race_frames.iter().cloned());
                }
                continue;
            }
            let trimmed = line.trim();
            if race_header_lines.len() < 2
                && (trimmed.starts_with("Write at ")
                    || trimmed.starts_with("Read at ")
                    || trimmed.starts_with("Previous write at ")
                    || trimmed.starts_with("Previous read at "))
            {
                race_header_lines.push(trimmed.trim_end_matches(':').to_string());
            }
            if let Some(caps) = GO_STACK_FILE_RE.captures(line) {
                if let Ok(line_no) = caps[2].parse::<u32>() {
                    let p = normalize_repo_path(&caps[1], worktree_dir);
                    if is_in_repo_path(&p, worktree_dir) {
                        race_frames.push((p, line_no));
                    }
                }
            }
            if let Some(ref test_name) = current_test {
                if let Some(cap) = captures.get_mut(test_name) {
                    cap.lines.push((*line).to_string());
                }
            }
            continue;
        }

        if let Some(rest) = line.strip_prefix("panic: ") {
            in_panic = true;
            panic_msg = Some(rest.trim().to_string());
            panic_frames.clear();
            if let Some(ref test_name) = current_test {
                if let Some(cap) = captures.get_mut(test_name) {
                    cap.panic_msg = panic_msg.clone();
                    cap.lines.push((*line).to_string());
                }
            }
            continue;
        }

        if in_panic {
            if line.starts_with("FAIL\t") || line.starts_with("exit status") {
                in_panic = false;
            } else if let Some(caps) = GO_STACK_FILE_RE.captures(line) {
                if let Ok(line_no) = caps[2].parse::<u32>() {
                    let p = normalize_repo_path(&caps[1], worktree_dir);
                    if is_in_repo_path(&p, worktree_dir) {
                        panic_frames.push((p, line_no));
                    }
                }
            }
            if let Some(ref test_name) = current_test {
                if let Some(cap) = captures.get_mut(test_name) {
                    cap.lines.push((*line).to_string());
                }
            }
            continue;
        }

        if let Some(caps) = GO_FAIL_TEST_RE.captures(line) {
            let test_name = caps[1].to_string();
            captures.entry(test_name.clone()).or_default();
            if !failed_order.contains(&test_name) {
                failed_order.push(test_name.clone());
            }
            // Also attach any indented lines directly following `--- FAIL:` if `go test` was non-verbose.
            current_test = Some(test_name);
            continue;
        }

        // Indented `file_test.go:42: message` line under current test (works for both `-v` and default output).
        if let Some(caps) = GO_TEST_LOG_LOC_RE.captures(line) {
            if let Some(ref test_name) = current_test {
                let cap = captures.entry(test_name.clone()).or_default();
                cap.lines.push((*line).to_string());
                if let Ok(line_no) = caps[2].parse::<u32>() {
                    let raw_file = &caps[1];
                    let full_file = qualify_go_file(raw_file, rel_pkg, worktree_dir);
                    let msg = caps[3].trim().to_string();
                    if cap.assertion_loc.is_none() {
                        cap.assertion_loc = Some((full_file, line_no));
                        if !msg.is_empty() {
                            cap.assertion_msg = Some(msg);
                        }
                    }
                }
            }
        } else if let Some(ref test_name) = current_test {
            if line.starts_with("    ") || line.starts_with('\t') {
                if let Some(cap) = captures.get_mut(test_name) {
                    cap.lines.push((*line).to_string());
                }
            }
        }
    }

    // If a panic aborted the test binary before `--- FAIL:` could print, still emit the test failure.
    if let Some(pmsg) = panic_msg {
        let test_name = current_test.clone().unwrap_or_else(|| {
            raw_pkg
                .map(|p| format!("panic@{p}"))
                .unwrap_or_else(|| "go_panic".to_string())
        });
        if !failed_order.contains(&test_name) {
            let cap = captures.entry(test_name.clone()).or_default();
            cap.panic_msg = Some(pmsg);
            cap.stack_frames.extend(panic_frames.clone());
            failed_order.push(test_name);
        } else if let Some(cap) = captures.get_mut(&test_name) {
            cap.stack_frames.extend(panic_frames.clone());
        }
    }

    // If a race detector fired without an enclosing `--- FAIL:` line, emit it directly.
    if failed_order.is_empty() {
        if let Some(rsummary) = orphan_race_summary {
            let mut frames = orphan_race_frames;
            frames.reverse();
            let (file_frame, callee_frame) = split_test_and_callee_frames(&frames, worktree_dir);
            let pkg_arg = rel_pkg
                .map(format_go_pkg_arg)
                .unwrap_or_else(|| "./...".to_string());
            out.push(RawFailure {
                id_hint: None,
                tool: "go_test".to_string(),
                summary: rsummary.clone(),
                fingerprint_hint: Some(format!(
                    "go_race:{}:{}",
                    callee_frame
                        .as_ref()
                        .or(file_frame.as_ref())
                        .map(|(f, l)| format!("{f}:{l}"))
                        .unwrap_or_default(),
                    rsummary
                )),
                file: file_frame.as_ref().map(|(f, _)| f.clone()),
                line: file_frame.as_ref().map(|(_, l)| *l),
                callee_file: callee_frame.as_ref().map(|(f, _)| f.clone()),
                callee_line: callee_frame.as_ref().map(|(_, l)| *l),
                rule_doc: Some("go:race".to_string()),
                rerun_cmd: Some(format!("go test -race {}", shell_quote_if_needed(&pkg_arg))),
                raw_excerpt: Some(clip_excerpt(&lines.join("\n"), 12, 600)),
            });
            return;
        }
    }

    // Filter out parent tests that only failed because a subtest failed (and have no own assertion/race/panic).
    let failed_set: HashSet<&str> = failed_order.iter().map(String::as_str).collect();
    let pkg_arg = rel_pkg
        .map(format_go_pkg_arg)
        .unwrap_or_else(|| "./...".to_string());

    for test_name in &failed_order {
        let has_failing_subtest = failed_set
            .iter()
            .any(|other| other.starts_with(&format!("{test_name}/")));
        let cap = captures.get(test_name).cloned().unwrap_or_default();
        if has_failing_subtest
            && cap.assertion_loc.is_none()
            && cap.race_summary.is_none()
            && cap.panic_msg.is_none()
        {
            continue;
        }

        // Go stacks list innermost frame first; reverse to outermost -> innermost.
        let mut frames = cap.stack_frames.clone();
        frames.reverse();
        let (mut file_frame, mut callee_frame) =
            split_test_and_callee_frames(&frames, worktree_dir);

        if let Some(ref aloc) = cap.assertion_loc {
            if file_frame.is_none() {
                file_frame = Some(aloc.clone());
            } else if let Some(ref ff) = file_frame {
                if !is_test_path(&ff.0) && is_test_path(&aloc.0) {
                    callee_frame = Some(ff.clone());
                    file_frame = Some(aloc.clone());
                }
            }
        }
        if file_frame == callee_frame {
            callee_frame = None;
        }

        let detail = if let Some(ref race) = cap.race_summary {
            race.clone()
        } else if let Some(ref pmsg) = cap.panic_msg {
            format!("panic: {pmsg}")
        } else if let Some(ref amsg) = cap.assertion_msg {
            amsg.clone()
        } else {
            "test failed".to_string()
        };

        let summary = format!("FAIL {test_name}: {detail}");
        let run_pattern = format_go_run_regex(test_name);
        let race_flag = if cap.race_summary.is_some() {
            "-race "
        } else {
            ""
        };
        let rerun_cmd = format!(
            "go test {race_flag}-run {} {}",
            shell_quote_if_needed(&run_pattern),
            shell_quote_if_needed(&pkg_arg)
        );
        let rule_doc = cap.race_summary.as_ref().map(|_| "go:race".to_string());
        let fp = format!(
            "go_test:{}:{}:{}:{}",
            test_name,
            file_frame.as_ref().map(|(f, _)| f.as_str()).unwrap_or(""),
            callee_frame.as_ref().map(|(f, _)| f.as_str()).unwrap_or(""),
            detail
        );

        let excerpt = if cap.lines.is_empty() {
            format!("--- FAIL: {test_name}")
        } else {
            clip_excerpt(&cap.lines.join("\n"), 12, 600)
        };

        out.push(RawFailure {
            id_hint: None,
            tool: "go_test".to_string(),
            summary,
            fingerprint_hint: Some(fp),
            file: file_frame.as_ref().map(|(f, _)| f.clone()),
            line: file_frame.as_ref().map(|(_, l)| *l),
            callee_file: callee_frame.as_ref().map(|(f, _)| f.clone()),
            callee_line: callee_frame.as_ref().map(|(_, l)| *l),
            rule_doc,
            rerun_cmd: Some(rerun_cmd),
            raw_excerpt: Some(excerpt),
        });
    }
}

fn format_go_run_regex(test_name: &str) -> String {
    test_name
        .split('/')
        .map(|part| format!("^{}$", regex::escape(part)))
        .collect::<Vec<_>>()
        .join("/")
}

fn format_go_pkg_arg(rel_pkg: &str) -> String {
    let trimmed = rel_pkg.trim().trim_matches('/');
    if trimmed.is_empty() || trimmed == "." {
        ".".to_string()
    } else if trimmed.starts_with("./") {
        trimmed.to_string()
    } else {
        format!("./{trimmed}")
    }
}

fn qualify_go_file(raw_file: &str, rel_pkg: Option<&str>, worktree_dir: &str) -> String {
    let norm = normalize_repo_path(raw_file, worktree_dir);
    if norm.contains('/') {
        return norm;
    }
    if let Some(pkg) = rel_pkg {
        let trimmed = pkg.trim().trim_matches('/');
        if !trimmed.is_empty() && trimmed != "." {
            return format!("{trimmed}/{norm}");
        }
    }
    norm
}

fn read_go_module_path(worktree_dir: &str) -> Option<String> {
    if worktree_dir.trim().is_empty() {
        return None;
    }
    let go_mod = Path::new(worktree_dir).join("go.mod");
    let text = fs::read_to_string(go_mod).ok()?;
    for line in text.lines() {
        let trimmed = line.trim();
        if let Some(rest) = trimmed.strip_prefix("module ") {
            let m = rest.trim().trim_matches('"');
            if !m.is_empty() {
                return Some(m.to_string());
            }
        }
    }
    None
}

fn resolve_go_pkg_rel_dir(
    import_path: &str,
    module_path: Option<&str>,
    worktree_dir: &str,
) -> String {
    let clean = import_path.trim().trim_matches('/');
    if let Some(mod_path) = module_path {
        if clean == mod_path {
            return ".".to_string();
        }
        if let Some(rest) = clean.strip_prefix(&format!("{mod_path}/")) {
            return rest.to_string();
        }
    }

    // Try matching progressively shorter suffixes against worktree_dir.
    if !worktree_dir.trim().is_empty() {
        let wt = Path::new(worktree_dir);
        let parts: Vec<&str> = clean.split('/').collect();
        for start in 0..parts.len() {
            let candidate = parts[start..].join("/");
            if wt.join(&candidate).is_dir() {
                return candidate;
            }
        }
    }

    // Heuristic for standard `host/org/repo/pkg/sub` import paths when worktree has no go.mod.
    let parts: Vec<&str> = clean.split('/').collect();
    if parts.len() > 3 && parts[0].contains('.') {
        parts[3..].join("/")
    } else {
        clean.to_string()
    }
}
