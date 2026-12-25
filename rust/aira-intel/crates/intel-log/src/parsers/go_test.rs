//! Deterministic parser for `go test` (text & `-json`), `=== CONT` / `=== PAUSE`,
//! subtests, `file_test.go:line:` assertions, panic stacks, unattributed `DATA RACE`
//! stacks, `go build`, and `go vet` diagnostics.

use std::collections::{HashMap, HashSet};
use std::fs;
use std::path::Path;
use std::sync::LazyLock;

use regex::Regex;
use serde::Deserialize;

use crate::parsers::{
    clip_excerpt, is_in_repo_path, is_test_path, normalize_repo_path, shell_quote_if_needed,
    split_test_and_callee_frames, RawFailure,
};

static GO_RUN_OR_CONT_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^=== (?:RUN|CONT|NAME)\s+(\S+)\s*$").expect("valid go run/cont/name regex")
});

static GO_PAUSE_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^=== PAUSE\s+(\S+)\s*$").expect("valid go pause regex"));

static GO_FAIL_TEST_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s*--- FAIL:\s+(\S+)\s+\([^)]*\)\s*$").expect("valid go fail test regex")
});

static GO_PASS_OR_SKIP_TEST_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s*--- (?:PASS|SKIP):\s+(\S+)\s+\([^)]*\)\s*$")
        .expect("valid go pass/skip test regex")
});

static GO_PKG_FAIL_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^FAIL\t([^\t\s]+)(?:\t|\s|$)").expect("valid go pkg fail regex"));

static GO_PKG_OK_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^(?:ok|\?)\s+\t?([^\t\s]+)(?:\t|\s|$)").expect("valid go pkg ok regex")
});

static GO_TEST_LOG_LOC_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s+([A-Za-z0-9_./\\-]+\.go):(\d+):\s*(.*)$").expect("valid go test loc regex")
});

static GO_STACK_FILE_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s+([^\s:]+\.go):(\d+)(?:\s+\+0x[0-9a-fA-F]+)?\s*$")
        .expect("valid go stack file regex")
});

static GO_STACK_TEST_FN_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s+\S+[./](Test[A-Za-z0-9_]+)(?:\.[A-Za-z0-9_]+)*\(")
        .expect("valid go stack test fn regex")
});

static GO_TIMEOUT_RUNNING_TEST_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s+(Test\S+)\s+\([^)]+\)\s*$").expect("valid go timeout running test regex")
});

static GO_BUILD_HDR_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^#\s+\[?([^\s\]]+)\]?").expect("valid go build hdr regex"));

// Matches `path/file.go:line:col: message` (go build / go vet) or top-level `path/file.go:line: message`
static GO_DIAG_COL_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^(?:\./)?([^\s:]+\.go):(\d+):(\d+):\s+(.+)$")
        .expect("valid go build/vet col regex")
});

static GO_DIAG_NOCOL_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^(?:\./)?([^\s:]+\.go):(\d+):\s+(.+)$").expect("valid go build/vet nocol regex")
});

#[derive(Debug, Default, Clone)]
struct TestCapture {
    saw_run_header: bool,
    lines: Vec<String>,
    assertion_loc: Option<(String, u32)>,
    assertion_msg: Option<String>,
    saw_race_detected_notice: bool,
    stack_frames: Vec<(String, u32)>,
    race_summary: Option<String>,
    panic_msg: Option<String>,
}

#[derive(Debug, Clone)]
struct OrphanRace {
    summary: String,
    frames: Vec<(String, u32)>,
    excerpt_lines: Vec<String>,
    stack_tests: Vec<String>,
}

#[derive(Debug, Deserialize)]
struct GoTestJsonEvent {
    #[serde(rename = "Action")]
    action: String,
    #[serde(rename = "Package", default)]
    package: Option<String>,
    #[serde(rename = "ImportPath", default)]
    import_path: Option<String>,
    #[serde(rename = "Test", default)]
    test: Option<String>,
    #[serde(rename = "Output", default)]
    output: Option<String>,
}

/// Parses `go test` (text and `-json`), `go build`, and `go vet` logs into structured [`RawFailure`] records.
pub fn parse(content: &str, worktree_dir: &str) -> Vec<RawFailure> {
    let module_path = read_go_module_path(worktree_dir);

    // 1. Check for `go test -json` NDJSON event stream (either pure or mixed with wrapper lines).
    if looks_like_go_test_json(content) {
        let json_failures = parse_go_test_json(content, module_path.as_deref(), worktree_dir);
        if !json_failures.is_empty() {
            return json_failures;
        }
    }

    if !looks_like_go_output(content) {
        return Vec::new();
    }

    let is_vet_only = looks_like_standalone_go_vet(content);
    let is_build_only = !is_vet_only && !has_go_test_runner_markers(content);

    let lines: Vec<&str> = content.lines().map(|l| l.trim_end_matches('\r')).collect();

    // Map blocks to their package via `FAIL\t<pkg>` or `ok\t<pkg>` lines.
    let mut pkg_blocks: Vec<(Option<String>, Vec<&str>)> = Vec::new();
    let mut current_lines: Vec<&str> = Vec::new();
    for line in &lines {
        current_lines.push(line);
        if let Some(caps) = GO_PKG_FAIL_RE.captures(line) {
            let pkg = caps[1].to_string();
            pkg_blocks.push((Some(pkg), std::mem::take(&mut current_lines)));
        } else if GO_PKG_OK_RE.is_match(line) {
            // Close a passing package block so its `=== RUN` state never bleeds into the next package.
            pkg_blocks.push((None, std::mem::take(&mut current_lines)));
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
            module_path.as_deref(),
            worktree_dir,
            is_vet_only,
            is_build_only,
            &mut failures,
        );
    }

    failures
}

fn looks_like_go_test_json(content: &str) -> bool {
    content.contains("\"Action\"")
        && (content.contains("\"Package\"") || content.contains("\"ImportPath\""))
}

fn has_go_test_runner_markers(content: &str) -> bool {
    content.contains("--- FAIL:")
        || content.contains("=== RUN")
        || content.contains("=== CONT")
        || content.contains("=== NAME")
        || content.contains("WARNING: DATA RACE")
        || content.lines().any(|l| GO_PKG_FAIL_RE.is_match(l))
}

fn looks_like_standalone_go_vet(content: &str) -> bool {
    if has_go_test_runner_markers(content) {
        return false;
    }
    content.lines().any(|l| {
        let t = l.trim();
        t.starts_with("vet:") || (!t.contains("[build failed]") && t.starts_with("# ["))
    })
}

fn looks_like_go_output(content: &str) -> bool {
    if has_go_test_runner_markers(content) {
        return true;
    }
    for raw_line in content.lines() {
        let line = raw_line.trim_end_matches('\r');
        // Must start at column 0 (not indented stack trace frames `    foo.go:12 +0x34`).
        if line.starts_with(' ') || line.starts_with('\t') {
            continue;
        }
        if GO_DIAG_COL_RE.is_match(line) {
            return true;
        }
        if line.starts_with("# ") && content.contains(".go:") {
            return true;
        }
    }
    false
}

/// Reconstructs clean per-(Package, Test) text blocks from `go test -json` NDJSON
/// so parallel interleaved subtests and package outputs never misattribute lines.
fn parse_go_test_json(
    content: &str,
    module_path: Option<&str>,
    worktree_dir: &str,
) -> Vec<RawFailure> {
    let mut pkg_order: Vec<String> = Vec::new();
    let mut pkg_seen: HashSet<String> = HashSet::new();
    let mut pkg_test_order: HashMap<String, Vec<String>> = HashMap::new();
    let mut pkg_test_lines: HashMap<(String, String), Vec<String>> = HashMap::new();
    let mut pkg_failed_tests: HashMap<String, HashSet<String>> = HashMap::new();
    let mut pkg_level_lines: HashMap<String, Vec<String>> = HashMap::new();
    let mut pkg_failed: HashSet<String> = HashSet::new();
    let mut parsed_events = 0usize;

    for raw_line in content.lines() {
        let trimmed = raw_line.trim();
        if !trimmed.starts_with('{') {
            continue;
        }
        let Ok(ev) = serde_json::from_str::<GoTestJsonEvent>(trimmed) else {
            continue;
        };
        let Some(pkg) = ev.package.or(ev.import_path) else {
            continue;
        };
        parsed_events += 1;
        if pkg_seen.insert(pkg.clone()) {
            pkg_order.push(pkg.clone());
        }

        match ev.action.as_str() {
            "run" | "cont" => {
                if let Some(test) = ev.test {
                    let order = pkg_test_order.entry(pkg.clone()).or_default();
                    if !order.contains(&test) {
                        order.push(test);
                    }
                }
            }
            "output" | "build-output" => {
                if let Some(out_str) = ev.output {
                    let clean_line = out_str.trim_end_matches(['\r', '\n']).to_string();
                    if let Some(test) = ev.test {
                        let order = pkg_test_order.entry(pkg.clone()).or_default();
                        if !order.contains(&test) {
                            order.push(test.clone());
                        }
                        pkg_test_lines
                            .entry((pkg, test))
                            .or_default()
                            .push(clean_line);
                    } else {
                        pkg_level_lines.entry(pkg).or_default().push(clean_line);
                    }
                }
            }
            "fail" => {
                if let Some(test) = ev.test {
                    let order = pkg_test_order.entry(pkg.clone()).or_default();
                    if !order.contains(&test) {
                        order.push(test.clone());
                    }
                    pkg_failed_tests.entry(pkg).or_default().insert(test);
                } else {
                    pkg_failed.insert(pkg);
                }
            }
            "build-fail" => {
                pkg_failed.insert(pkg);
            }
            _ => {}
        }
    }

    if parsed_events == 0 {
        return Vec::new();
    }

    let mut failures = Vec::new();
    for pkg in pkg_order {
        let failed_tests = pkg_failed_tests.remove(&pkg).unwrap_or_default();
        let pkg_did_fail = pkg_failed.contains(&pkg) || !failed_tests.is_empty();
        if !pkg_did_fail {
            continue;
        }

        let mut synth: Vec<String> = Vec::new();
        if let Some(plines) = pkg_level_lines.remove(&pkg) {
            for l in plines {
                if !GO_PKG_FAIL_RE.is_match(&l) && l.trim() != "FAIL" {
                    synth.push(l);
                }
            }
        }
        if let Some(tests) = pkg_test_order.remove(&pkg) {
            for t in tests {
                let t_failed = failed_tests.contains(&t);
                let t_lines = pkg_test_lines
                    .remove(&(pkg.clone(), t.clone()))
                    .unwrap_or_default();
                let has_race_or_panic = t_lines
                    .iter()
                    .any(|l| l.contains("WARNING: DATA RACE") || l.starts_with("panic: "));
                if !t_failed && !has_race_or_panic {
                    continue;
                }
                synth.push(format!("=== RUN   {t}"));
                for l in t_lines {
                    if GO_RUN_OR_CONT_RE.is_match(l.trim())
                        || GO_PAUSE_RE.is_match(l.trim())
                        || GO_PASS_OR_SKIP_TEST_RE.is_match(&l)
                    {
                        continue;
                    }
                    synth.push(l);
                }
                if t_failed
                    && !synth
                        .last()
                        .is_some_and(|last| GO_FAIL_TEST_RE.is_match(last))
                {
                    synth.push(format!("--- FAIL: {t} (0.00s)"));
                }
            }
        }
        synth.push(format!("FAIL\t{pkg}\t0.00s"));

        let refs: Vec<&str> = synth.iter().map(String::as_str).collect();
        let rel_pkg = resolve_go_pkg_rel_dir(&pkg, module_path, worktree_dir);
        parse_package_block(
            &refs,
            Some(&pkg),
            Some(&rel_pkg),
            module_path,
            worktree_dir,
            false,
            false,
            &mut failures,
        );
    }

    failures
}

#[allow(clippy::too_many_arguments)]
fn parse_package_block(
    lines: &[&str],
    raw_pkg: Option<&str>,
    rel_pkg: Option<&str>,
    module_path: Option<&str>,
    worktree_dir: &str,
    is_vet_only: bool,
    is_build_only: bool,
    out: &mut Vec<RawFailure>,
) {
    // 1. Parse `go build` and `go vet` errors (`# pkg` + `file.go:line:col: msg` or standalone `file.go:line:col: msg`).
    let mut in_build_section = false;
    let mut section_is_vet = is_vet_only;
    let mut build_pkg: Option<String> = None;
    let mut in_test_run = false;

    for line in lines {
        let trimmed = line.trim();
        if GO_RUN_OR_CONT_RE.is_match(trimmed) {
            in_test_run = true;
            in_build_section = false;
        } else if line.starts_with("FAIL\t") || GO_PKG_OK_RE.is_match(line) {
            in_test_run = false;
            in_build_section = false;
        }

        if let Some(caps) = GO_BUILD_HDR_RE.captures(line) {
            in_build_section = true;
            if line.starts_with("# [") {
                // `# [pkg]` header is emitted by `go vet` when analyzing test binaries
                section_is_vet = is_vet_only || !lines.iter().any(|l| l.contains("[build failed]"));
            }
            build_pkg = Some(caps[1].to_string());
            continue;
        }
        if trimmed.starts_with("vet:") {
            section_is_vet = true;
            in_build_section = true;
            continue;
        }

        // Top-level (unindented) `file.go:line:col: msg` is ALWAYS a Go compiler or `go vet` diagnostic
        // (test assertion logs are indented with 4 spaces, and stack traces end with `+0x...`).
        let is_unindented = !line.starts_with(' ') && !line.starts_with('\t');
        let diag_match: Option<(String, Option<u32>, String)> = if is_unindented {
            if let Some(caps) = GO_DIAG_COL_RE.captures(line) {
                Some((
                    normalize_repo_path(&caps[1], worktree_dir),
                    caps[2].parse::<u32>().ok(),
                    caps[4].trim().to_string(),
                ))
            } else if (in_build_section || is_vet_only || is_build_only) && !in_test_run {
                GO_DIAG_NOCOL_RE.captures(line).and_then(|caps| {
                    let msg = caps[3].trim();
                    if msg.starts_with("+0x") {
                        None
                    } else {
                        Some((
                            normalize_repo_path(&caps[1], worktree_dir),
                            caps[2].parse::<u32>().ok(),
                            msg.to_string(),
                        ))
                    }
                })
            } else {
                None
            }
        } else {
            None
        };

        if let Some((file, line_no, msg)) = diag_match {
            let inferred_pkg_dir = Path::new(&file)
                .parent()
                .map(|p| p.to_string_lossy().into_owned())
                .filter(|s| !s.is_empty());
            let pkg_arg = rel_pkg
                .map(format_go_pkg_arg)
                .or_else(|| {
                    build_pkg.as_deref().map(|p| {
                        format_go_pkg_arg(&resolve_go_pkg_rel_dir(p, module_path, worktree_dir))
                    })
                })
                .or_else(|| inferred_pkg_dir.as_deref().map(format_go_pkg_arg))
                .unwrap_or_else(|| "./...".to_string());

            let (kind_label, fp_prefix, subcmd, rule_doc) = if section_is_vet {
                ("go vet", "go_vet", "go vet", Some("go:vet".to_string()))
            } else if is_build_only {
                ("go build", "go_build", "go build", None)
            } else {
                ("go build", "go_build", "go test", None)
            };

            out.push(RawFailure {
                id_hint: None,
                tool: "go_test".to_string(),
                summary: format!(
                    "{kind_label} error at {file}:{}: {msg}",
                    line_no.unwrap_or(0)
                ),
                fingerprint_hint: Some(format!(
                    "{fp_prefix}:{}:{}:{}",
                    file,
                    line_no.unwrap_or(0),
                    msg
                )),
                file: Some(file),
                line: line_no,
                callee_file: None,
                callee_line: None,
                rule_doc,
                rerun_cmd: Some(format!("{subcmd} {}", shell_quote_if_needed(&pkg_arg))),
                raw_excerpt: Some(trimmed.to_string()),
            });
        }
    }

    // 2. Track per-test output lines, `=== CONT` / `=== PAUSE` / `=== NAME`, assertion locations, panics, and race stacks.
    let mut captures: HashMap<String, TestCapture> = HashMap::new();
    let mut failed_order: Vec<String> = Vec::new();
    let mut passed_tests: HashSet<String> = HashSet::new();
    let mut current_test: Option<String> = None;
    let mut post_fail_indent_only = false;

    let mut in_race = false;
    let mut race_header_lines: Vec<String> = Vec::new();
    let mut race_frames: Vec<(String, u32)> = Vec::new();
    let mut race_raw_lines: Vec<String> = Vec::new();
    let mut race_stack_tests: Vec<String> = Vec::new();
    let mut orphan_races: Vec<OrphanRace> = Vec::new();

    let mut in_panic = false;
    let mut in_panic_running_tests = false;
    let mut panic_msg: Option<String> = None;
    let mut panic_frames: Vec<(String, u32)> = Vec::new();
    let mut panic_raw_lines: Vec<String> = Vec::new();
    let mut panic_running_tests: Vec<String> = Vec::new();
    let mut panic_stack_tests: Vec<String> = Vec::new();
    let mut panic_owner: Option<String> = None;

    for line in lines {
        let trimmed = line.trim();

        if let Some(caps) = GO_RUN_OR_CONT_RE.captures(trimmed) {
            let name = caps[1].to_string();
            let entry = captures.entry(name.clone()).or_default();
            entry.saw_run_header = true;
            current_test = Some(name);
            post_fail_indent_only = false;
            continue;
        }

        if let Some(caps) = GO_PAUSE_RE.captures(trimmed) {
            let paused = &caps[1];
            if current_test.as_deref() == Some(paused) {
                current_test = None;
                post_fail_indent_only = false;
            }
            continue;
        }

        if let Some(caps) = GO_PASS_OR_SKIP_TEST_RE.captures(line) {
            let finished = caps[1].to_string();
            passed_tests.insert(finished.clone());
            if panic_owner.as_deref() == Some(finished.as_str()) {
                // Passing test merely printed `"panic: ..."` as stdout noise; clear pending panic!
                in_panic = false;
                in_panic_running_tests = false;
                panic_msg = None;
                panic_frames.clear();
                panic_raw_lines.clear();
                panic_running_tests.clear();
                panic_stack_tests.clear();
                panic_owner = None;
            }
            if current_test.as_deref() == Some(finished.as_str()) {
                current_test = None;
                post_fail_indent_only = false;
            }
            continue;
        }

        // In non-verbose `go test`, indented log lines follow `--- FAIL: TestFoo`,
        // so clear `current_test` as soon as a non-indented line begins.
        if post_fail_indent_only && !line.starts_with("    ") && !line.starts_with('\t') {
            current_test = None;
            post_fail_indent_only = false;
        }

        if trimmed == "WARNING: DATA RACE" {
            in_race = true;
            race_header_lines.clear();
            race_frames.clear();
            race_raw_lines.clear();
            race_stack_tests.clear();
            race_raw_lines.push((*line).to_string());
            continue;
        }

        if in_race {
            race_raw_lines.push((*line).to_string());
            if trimmed.starts_with("==================") {
                in_race = false;
                let summary = if race_header_lines.is_empty() {
                    "WARNING: DATA RACE".to_string()
                } else {
                    format!("WARNING: DATA RACE ({})", race_header_lines.join(" vs "))
                };

                // Determine whether this race belongs to `current_test` or is unattributed / from a different test.
                let attributed_test =
                    resolve_race_attribution(current_test.as_deref(), &race_stack_tests);
                if let Some(owner_test) = attributed_test {
                    let cap = captures.entry(owner_test).or_default();
                    cap.race_summary = Some(summary);
                    cap.stack_frames.extend(race_frames.iter().cloned());
                    cap.lines.extend(race_raw_lines.iter().cloned());
                } else {
                    orphan_races.push(OrphanRace {
                        summary,
                        frames: race_frames.clone(),
                        excerpt_lines: race_raw_lines.clone(),
                        stack_tests: race_stack_tests.clone(),
                    });
                }
                continue;
            }
            if race_header_lines.len() < 2
                && (trimmed.starts_with("Write at ")
                    || trimmed.starts_with("Read at ")
                    || trimmed.starts_with("Previous write at ")
                    || trimmed.starts_with("Previous read at "))
            {
                race_header_lines.push(trimmed.trim_end_matches(':').to_string());
            }
            if let Some(caps) = GO_STACK_TEST_FN_RE.captures(line) {
                let fn_name = caps[1].to_string();
                if !race_stack_tests.contains(&fn_name) {
                    race_stack_tests.push(fn_name);
                }
            }
            if let Some(caps) = GO_STACK_FILE_RE.captures(line) {
                if let Ok(line_no) = caps[2].parse::<u32>() {
                    let p = normalize_repo_path(&caps[1], worktree_dir);
                    if is_in_repo_path(&p, worktree_dir) {
                        race_frames.push((p, line_no));
                    }
                }
            }
            continue;
        }

        if let Some(rest) = line.strip_prefix("panic: ") {
            in_panic = true;
            in_panic_running_tests = false;
            panic_msg = Some(rest.trim().to_string());
            panic_frames.clear();
            panic_raw_lines.clear();
            panic_running_tests.clear();
            panic_stack_tests.clear();
            panic_raw_lines.push((*line).to_string());
            panic_owner = current_test.clone();
            if let Some(ref test_name) = panic_owner {
                if let Some(cap) = captures.get_mut(test_name) {
                    cap.panic_msg = panic_msg.clone();
                    cap.lines.push((*line).to_string());
                }
            }
            continue;
        }

        if in_panic {
            if line.starts_with("FAIL\t")
                || GO_PKG_OK_RE.is_match(line)
                || line.starts_with("exit status")
                || GO_RUN_OR_CONT_RE.is_match(trimmed)
                || GO_FAIL_TEST_RE.is_match(line)
                || GO_PASS_OR_SKIP_TEST_RE.is_match(line)
            {
                in_panic = false;
                in_panic_running_tests = false;
                if GO_PKG_OK_RE.is_match(line) || GO_PASS_OR_SKIP_TEST_RE.is_match(line) {
                    panic_msg = None;
                }
            } else {
                panic_raw_lines.push((*line).to_string());
                if trimmed == "running tests:" {
                    in_panic_running_tests = true;
                    continue;
                }
                if in_panic_running_tests {
                    if let Some(caps) = GO_TIMEOUT_RUNNING_TEST_RE.captures(line) {
                        let running_name = caps[1].to_string();
                        if !panic_running_tests.contains(&running_name) {
                            panic_running_tests.push(running_name);
                        }
                        continue;
                    } else if trimmed.is_empty() || trimmed.starts_with("goroutine ") {
                        in_panic_running_tests = false;
                    }
                }
                if let Some(caps) = GO_STACK_TEST_FN_RE.captures(line) {
                    let fn_name = caps[1].to_string();
                    if !panic_stack_tests.contains(&fn_name) {
                        panic_stack_tests.push(fn_name);
                    }
                }
                if let Some(caps) = GO_STACK_FILE_RE.captures(line) {
                    if let Ok(line_no) = caps[2].parse::<u32>() {
                        let p = normalize_repo_path(&caps[1], worktree_dir);
                        if is_in_repo_path(&p, worktree_dir) {
                            panic_frames.push((p, line_no));
                        }
                    }
                }
                if let Some(ref test_name) = panic_owner {
                    if let Some(cap) = captures.get_mut(test_name) {
                        cap.lines.push((*line).to_string());
                    }
                }
                continue;
            }
        }

        if let Some(caps) = GO_FAIL_TEST_RE.captures(line) {
            let test_name = caps[1].to_string();
            let saw_run = captures
                .entry(test_name.clone())
                .or_default()
                .saw_run_header;
            if !failed_order.contains(&test_name) {
                failed_order.push(test_name.clone());
            }
            if saw_run {
                // Verbose mode (`-v`): test output preceded `--- FAIL:`, so test is now finished.
                if current_test.as_deref() == Some(test_name.as_str()) {
                    current_test = None;
                }
                post_fail_indent_only = false;
            } else {
                // Non-verbose `go test`: indented lines directly follow `--- FAIL:`.
                current_test = Some(test_name);
                post_fail_indent_only = true;
            }
            continue;
        }

        // Indented `file_test.go:42: message` line under current test (works for both `-v` and default output).
        if let Some(caps) = GO_TEST_LOG_LOC_RE.captures(line) {
            if let Some(ref test_name) = current_test {
                let cap = captures.entry(test_name.clone()).or_default();
                cap.lines.push((*line).to_string());
                if let Ok(line_no) = caps[2].parse::<u32>() {
                    let raw_file = &caps[1];
                    let msg = caps[3].trim().to_string();
                    let is_stdlib_race_marker = raw_file == "testing.go"
                        && msg.starts_with("race detected during execution of test");
                    if is_stdlib_race_marker {
                        cap.saw_race_detected_notice = true;
                        if cap.assertion_msg.is_none() {
                            cap.assertion_msg = Some(msg);
                        }
                    } else if raw_file != "testing.go" {
                        let full_file = qualify_go_file(raw_file, rel_pkg, worktree_dir);
                        // Prefer the final non-empty `*_test.go:N:` failure line over earlier `t.Log` setup lines.
                        if !msg.is_empty() || cap.assertion_loc.is_none() {
                            cap.assertion_loc = Some((full_file, line_no));
                            if !msg.is_empty() {
                                cap.assertion_msg = Some(msg);
                            }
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

    // Reconcile non-verbose `go test -race` output where `WARNING: DATA RACE` appears
    // BEFORE `--- FAIL: TestRacy` + `testing.go:N: race detected during execution of test`:
    // attach the matching orphan race to `TestRacy` instead of double-counting!
    let mut consumed_orphans: HashSet<usize> = HashSet::new();
    for test_name in &failed_order {
        let test_root = test_name.split('/').next().unwrap_or(test_name.as_str());
        let needs_race = captures
            .get(test_name)
            .is_some_and(|c| c.race_summary.is_none());
        if !needs_race {
            continue;
        }
        let saw_race_notice = captures
            .get(test_name)
            .is_some_and(|c| c.saw_race_detected_notice);

        let matched_idx = orphan_races
            .iter()
            .enumerate()
            .find(|(idx, r)| {
                !consumed_orphans.contains(idx) && r.stack_tests.iter().any(|t| t == test_root)
            })
            .or_else(|| {
                if !saw_race_notice {
                    return None;
                }
                orphan_races.iter().enumerate().find(|(idx, r)| {
                    !consumed_orphans.contains(idx)
                        && (r.stack_tests.is_empty()
                            || r.stack_tests.iter().any(|t| t == test_root))
                })
            })
            .map(|(idx, _)| idx);

        if let Some(idx) = matched_idx {
            consumed_orphans.insert(idx);
            let orphan = &orphan_races[idx];
            let cap = captures.entry(test_name.clone()).or_default();
            cap.race_summary = Some(orphan.summary.clone());
            cap.stack_frames.extend(orphan.frames.iter().cloned());
            let mut combined_lines = orphan.excerpt_lines.clone();
            combined_lines.append(&mut cap.lines);
            cap.lines = combined_lines;
        }
    }
    if !consumed_orphans.is_empty() {
        orphan_races = orphan_races
            .into_iter()
            .enumerate()
            .filter_map(|(idx, r)| (!consumed_orphans.contains(&idx)).then_some(r))
            .collect();
    }

    // If a panic (such as `panic: test timed out after 2s`) aborted the test binary before
    // `--- FAIL:` could print, attribute it to `running tests:` (or stack `Test*`) when available!
    let mut synthetic_panic_labels: HashSet<String> = HashSet::new();
    if let Some(pmsg) = panic_msg {
        let resolved_panic_test = select_timeout_running_test(&panic_running_tests)
            .or_else(|| panic_owner.filter(|t| !passed_tests.contains(t)))
            .or_else(|| current_test.filter(|t| !passed_tests.contains(t)))
            .or_else(|| {
                panic_stack_tests
                    .iter()
                    .find(|t| !passed_tests.contains(*t))
                    .cloned()
            });

        let test_name = match resolved_panic_test {
            Some(real_test) => real_test,
            None => {
                let synth = raw_pkg
                    .map(|p| format!("panic@{p}"))
                    .unwrap_or_else(|| "go_panic".to_string());
                synthetic_panic_labels.insert(synth.clone());
                synth
            }
        };

        if !failed_order.contains(&test_name) {
            let cap = captures.entry(test_name.clone()).or_default();
            cap.panic_msg = Some(pmsg);
            cap.stack_frames.extend(panic_frames);
            if cap.lines.is_empty() {
                cap.lines.extend(panic_raw_lines);
            }
            failed_order.push(test_name);
        } else if let Some(cap) = captures.get_mut(&test_name) {
            if cap.panic_msg.is_none() {
                cap.panic_msg = Some(pmsg);
            }
            cap.stack_frames.extend(panic_frames);
            if cap.lines.is_empty() {
                cap.lines.extend(panic_raw_lines);
            }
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
        let race_flag = if cap.race_summary.is_some() || cap.saw_race_detected_notice {
            "-race "
        } else {
            ""
        };
        let rerun_cmd = if synthetic_panic_labels.contains(test_name) {
            // Never emit `-run '^panic@...'` for package-level panics without a `Test*` name (`[no tests to run]`)!
            format!("go test {race_flag}{}", shell_quote_if_needed(&pkg_arg))
        } else {
            let run_pattern = format_go_run_regex(test_name);
            format!(
                "go test {race_flag}-run {} {}",
                shell_quote_if_needed(&run_pattern),
                shell_quote_if_needed(&pkg_arg)
            )
        };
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

    // Always emit any unattributed `DATA RACE` blocks (even when other tests also failed)
    // without misattributing them to an unrelated test.
    for race in orphan_races {
        let mut frames = race.frames;
        frames.reverse();
        let (file_frame, callee_frame) = split_test_and_callee_frames(&frames, worktree_dir);
        out.push(RawFailure {
            id_hint: None,
            tool: "go_test".to_string(),
            summary: race.summary.clone(),
            fingerprint_hint: Some(format!(
                "go_race:{}:{}",
                callee_frame
                    .as_ref()
                    .or(file_frame.as_ref())
                    .map(|(f, l)| format!("{f}:{l}"))
                    .unwrap_or_default(),
                race.summary
            )),
            file: file_frame.as_ref().map(|(f, _)| f.clone()),
            line: file_frame.as_ref().map(|(_, l)| *l),
            callee_file: callee_frame.as_ref().map(|(f, _)| f.clone()),
            callee_line: callee_frame.as_ref().map(|(_, l)| *l),
            rule_doc: Some("go:race".to_string()),
            rerun_cmd: Some(format!("go test -race {}", shell_quote_if_needed(&pkg_arg))),
            raw_excerpt: Some(clip_excerpt(&race.excerpt_lines.join("\n"), 12, 600)),
        });
    }
}

/// Attributes a `WARNING: DATA RACE` block to `current_test` ONLY when `current_test`
/// is active AND the race stack does not exclusively point to a different `Test...` function
/// (preventing leaked goroutines from `TestA` from being misattributed to `TestB`).
fn resolve_race_attribution(
    current_test: Option<&str>,
    race_stack_tests: &[String],
) -> Option<String> {
    let cur = current_test?;
    let cur_root = cur.split('/').next().unwrap_or(cur);
    if race_stack_tests.is_empty() || race_stack_tests.iter().any(|t| t == cur_root) {
        Some(cur.to_string())
    } else {
        // Stack explicitly names a different Test function and NOT `current_test`: leave unattributed.
        None
    }
}

/// Selects the most specific active test from Go's `running tests:` timeout dump
/// (preferring `TestSlow/sub` when its parent `TestSlow` is also listed).
fn select_timeout_running_test(running: &[String]) -> Option<String> {
    if running.is_empty() {
        return None;
    }
    if running.len() == 1 {
        return Some(running[0].clone());
    }
    // If all entries share a root `TestFoo` (e.g. `TestSlow` and `TestSlow/sub`), pick the deepest subtest.
    let first_root = running[0].split('/').next().unwrap_or(&running[0]);
    if running
        .iter()
        .all(|t| t == first_root || t.starts_with(&format!("{first_root}/")))
    {
        return running.iter().max_by_key(|t| t.len()).cloned();
    }
    Some(running[0].clone())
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
