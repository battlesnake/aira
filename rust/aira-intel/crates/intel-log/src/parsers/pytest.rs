//! Deterministic parser for `pytest` logs (failures, errors, short summaries,
//! parameterized nodeids, and test-vs-production traceback frame separation).

use std::collections::{HashMap, HashSet};
use std::sync::LazyLock;

use regex::Regex;

use crate::parsers::{
    clip_excerpt, is_in_repo_path, is_test_path, normalize_repo_path, shell_quote_if_needed,
    split_test_and_callee_frames, RawFailure,
};

static SECTION_HDR_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^=+\s*(.+?)\s*=+$").expect("valid pytest section regex"));

static FAILURE_HDR_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^_{3,}\s+(.+?)\s+_{3,}$").expect("valid pytest failure hdr regex")
});

static SHORT_SUMMARY_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^(FAILED|ERROR)\s+([^\s]+::[^\s]+(?:\[[^\]]*\])?)(?:\s+-\s+(.*))?$")
        .expect("valid pytest short summary regex")
});

static PYTEST_FRAME_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^([^\s:]+\.py):(\d+):(?:\s*(?:in\s+(\S+)|([A-Za-z_][A-Za-z0-9_.]*.*)))?\s*$")
        .expect("valid pytest frame regex")
});

static PYTHON_TB_FRAME_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#"^\s*File "([^"]+\.py)", line (\d+), in (\S+)"#)
        .expect("valid python tb frame regex")
});

#[derive(Debug, Clone)]
struct ShortEntry {
    kind: String,
    nodeid: String,
    reason: Option<String>,
}

#[derive(Debug, Clone)]
struct FailureBlock {
    header: String,
    lines: Vec<String>,
}

/// Parses pytest failure logs into structured [`RawFailure`] records.
pub fn parse(content: &str, worktree_dir: &str) -> Vec<RawFailure> {
    if !looks_like_pytest(content) {
        return Vec::new();
    }

    let mut short_entries: Vec<ShortEntry> = Vec::new();
    let mut blocks: Vec<FailureBlock> = Vec::new();

    let mut section = "";
    let mut current_block: Option<FailureBlock> = None;

    for raw_line in content.lines() {
        let line = raw_line.trim_end_matches('\r');

        if let Some(caps) = SECTION_HDR_RE.captures(line.trim()) {
            if let Some(blk) = current_block.take() {
                blocks.push(blk);
            }
            let title = caps.get(1).map(|m| m.as_str()).unwrap_or("").trim();
            section = if title.eq_ignore_ascii_case("FAILURES") {
                "failures"
            } else if title.eq_ignore_ascii_case("ERRORS") {
                "errors"
            } else if title.to_ascii_lowercase().contains("short test summary") {
                "short_summary"
            } else {
                ""
            };
            continue;
        }

        if section == "failures" || section == "errors" {
            if let Some(caps) = FAILURE_HDR_RE.captures(line.trim()) {
                if let Some(blk) = current_block.take() {
                    blocks.push(blk);
                }
                current_block = Some(FailureBlock {
                    header: caps[1].trim().to_string(),
                    lines: Vec::new(),
                });
                continue;
            }
            if let Some(ref mut blk) = current_block {
                blk.lines.push(line.to_string());
            }
        } else if section == "short_summary" {
            if let Some(caps) = SHORT_SUMMARY_RE.captures(line.trim()) {
                short_entries.push(ShortEntry {
                    kind: caps[1].to_string(),
                    nodeid: caps[2].to_string(),
                    reason: caps
                        .get(3)
                        .map(|m| m.as_str().trim().to_string())
                        .filter(|s| !s.is_empty()),
                });
            }
        } else if let Some(caps) = SHORT_SUMMARY_RE.captures(line.trim()) {
            // Also catch standalone FAILED/ERROR nodeid lines when -q --tb=no was used.
            short_entries.push(ShortEntry {
                kind: caps[1].to_string(),
                nodeid: caps[2].to_string(),
                reason: caps
                    .get(3)
                    .map(|m| m.as_str().trim().to_string())
                    .filter(|s| !s.is_empty()),
            });
        }
    }

    if let Some(blk) = current_block.take() {
        blocks.push(blk);
    }

    // Deduplicate identical short summary entries (in case both inline and summary matched).
    let mut seen_short: HashSet<String> = HashSet::new();
    short_entries.retain(|e| seen_short.insert(format!("{}:{}", e.kind, e.nodeid)));

    let mut matched_short_indices: HashSet<usize> = HashSet::new();
    let mut failures = Vec::new();

    for blk in &blocks {
        let matched_idx = match_block_to_short(
            &blk.header,
            &blk.lines,
            &short_entries,
            &matched_short_indices,
            worktree_dir,
        );
        let short = matched_idx.map(|i| {
            matched_short_indices.insert(i);
            &short_entries[i]
        });

        let parsed = parse_failure_block(blk, short, worktree_dir);
        failures.push(parsed);
    }

    // Emit any short summary failures whose detailed blocks were omitted or truncated.
    for (idx, entry) in short_entries.iter().enumerate() {
        if matched_short_indices.contains(&idx) {
            continue;
        }
        let raw_file = entry.nodeid.split("::").next().unwrap_or("");
        let norm_file = normalize_repo_path(raw_file, worktree_dir);
        let file = (!norm_file.is_empty()).then_some(norm_file);
        let nodeid_norm = normalize_nodeid(&entry.nodeid, worktree_dir);
        let summary = match &entry.reason {
            Some(reason) => format!("{} {}: {}", entry.kind, nodeid_norm, reason),
            None => format!("{} {}", entry.kind, nodeid_norm),
        };
        failures.push(RawFailure {
            id_hint: None,
            tool: "pytest".to_string(),
            summary,
            fingerprint_hint: Some(format!(
                "pytest:{}:{}",
                strip_param_suffix(&nodeid_norm),
                entry.reason.as_deref().unwrap_or(&entry.kind)
            )),
            file,
            line: None,
            callee_file: None,
            callee_line: None,
            rule_doc: None,
            rerun_cmd: Some(format!("pytest {}", shell_quote_if_needed(&nodeid_norm))),
            raw_excerpt: Some(format!(
                "{} {}{}",
                entry.kind,
                entry.nodeid,
                entry
                    .reason
                    .as_deref()
                    .map(|r| format!(" - {r}"))
                    .unwrap_or_default()
            )),
        });
    }

    failures
}

fn looks_like_pytest(content: &str) -> bool {
    content.contains("=== FAILURES ===")
        || content.contains("=== ERRORS ===")
        || content.contains("short test summary info")
        || content.contains("test session starts")
        || content.lines().any(|l| SHORT_SUMMARY_RE.is_match(l.trim()))
}

fn normalize_nodeid(nodeid: &str, worktree_dir: &str) -> String {
    if let Some((file_part, rest)) = nodeid.split_once("::") {
        let norm = normalize_repo_path(file_part, worktree_dir);
        format!("{norm}::{rest}")
    } else {
        normalize_repo_path(nodeid, worktree_dir)
    }
}

fn strip_param_suffix(nodeid: &str) -> &str {
    match nodeid.find('[') {
        Some(idx) => &nodeid[..idx],
        None => nodeid,
    }
}

fn match_block_to_short(
    header: &str,
    lines: &[String],
    shorts: &[ShortEntry],
    already_used: &HashSet<usize>,
    worktree_dir: &str,
) -> Option<usize> {
    // Strip "ERROR at setup of " / "ERROR at teardown of " prefix if present.
    let clean_hdr = header
        .strip_prefix("ERROR at setup of ")
        .or_else(|| header.strip_prefix("ERROR at teardown of "))
        .or_else(|| header.strip_prefix("ERROR at call of "))
        .unwrap_or(header)
        .trim();
    let hdr_colons = clean_hdr.replace('.', "::");

    // Collect candidate test files referenced in the block to break ties cleanly.
    let block_files: HashSet<String> = extract_frames(lines)
        .into_iter()
        .map(|(f, _)| normalize_repo_path(&f, worktree_dir))
        .collect();

    let mut best: Option<(usize, usize)> = None;
    for (idx, entry) in shorts.iter().enumerate() {
        if already_used.contains(&idx) {
            continue;
        }
        let nodeid_norm = normalize_nodeid(&entry.nodeid, worktree_dir);
        let (file_part, item_part) = nodeid_norm.split_once("::").unwrap_or(("", &nodeid_norm));
        let item_matches = item_part == hdr_colons
            || item_part.ends_with(&format!("::{hdr_colons}"))
            || entry.nodeid.ends_with(clean_hdr);
        if !item_matches {
            continue;
        }
        let score = if block_files.contains(file_part) {
            2
        } else {
            1
        };
        if best.is_none_or(|(best_score, _)| score > best_score) {
            best = Some((score, idx));
        }
    }
    best.map(|(_, idx)| idx)
}

fn extract_frames(lines: &[String]) -> Vec<(String, u32)> {
    let mut frames = Vec::new();
    for line in lines {
        let trimmed = line.trim();
        if let Some(caps) = PYTHON_TB_FRAME_RE.captures(trimmed) {
            if let Ok(line_no) = caps[2].parse::<u32>() {
                frames.push((caps[1].to_string(), line_no));
            }
            continue;
        }
        if let Some(caps) = PYTEST_FRAME_RE.captures(trimmed) {
            if let Ok(line_no) = caps[2].parse::<u32>() {
                frames.push((caps[1].to_string(), line_no));
            }
        }
    }
    frames
}

fn parse_failure_block(
    blk: &FailureBlock,
    short: Option<&ShortEntry>,
    worktree_dir: &str,
) -> RawFailure {
    let frames = extract_frames(&blk.lines);
    let (mut test_frame, mut callee_frame) = split_test_and_callee_frames(&frames, worktree_dir);

    // If pytest omitted the test file from frames (rare) but short summary has the test file, use it.
    if test_frame.is_none() {
        if let Some(s) = short {
            if let Some((f, _)) = s.nodeid.split_once("::") {
                let norm = normalize_repo_path(f, worktree_dir);
                if is_in_repo_path(&norm, worktree_dir) {
                    test_frame = Some((norm, 1));
                }
            }
        }
    }

    // If callee_frame accidentally equals test_frame, clear callee_frame.
    if test_frame == callee_frame {
        callee_frame = None;
    }

    // Also handle case where only one frame was found and it's a production file while short summary
    // names the test file: put test file in `file` only if we also have a line, else keep prod as file.
    if let (Some((ref tf, _)), None) = (&test_frame, &callee_frame) {
        if !is_test_path(tf) {
            if let Some(s) = short {
                if let Some((sf, _)) = s.nodeid.split_once("::") {
                    let norm_sf = normalize_repo_path(sf, worktree_dir);
                    if norm_sf != *tf && is_test_path(&norm_sf) {
                        callee_frame = test_frame.take();
                        test_frame = Some((norm_sf, 1));
                    }
                }
            }
        }
    }

    // Collect `E   ...` lines for assertion/exception summary.
    let e_lines: Vec<String> = blk
        .lines
        .iter()
        .filter_map(|l| {
            let rest = l.strip_prefix("E ")?.trim();
            if rest.is_empty() {
                None
            } else {
                Some(rest.to_string())
            }
        })
        .collect();

    let nodeid = short
        .map(|s| normalize_nodeid(&s.nodeid, worktree_dir))
        .unwrap_or_else(|| {
            if let Some((ref tf, _)) = test_frame {
                format!("{tf}::{}", blk.header.replace('.', "::"))
            } else {
                blk.header.clone()
            }
        });

    let error_headline = short
        .and_then(|s| s.reason.clone())
        .or_else(|| {
            // Prefer the last E-line that looks like an exception (`FooError: ...`), else first E-line.
            e_lines
                .iter()
                .rev()
                .find(|l| {
                    l.contains("Error:") || l.contains("Exception:") || l.starts_with("assert ")
                })
                .cloned()
                .or_else(|| e_lines.first().cloned())
        })
        .unwrap_or_else(|| "test failed".to_string());

    let summary = format!("{nodeid}: {error_headline}");

    // Build compact excerpt focusing on failing statement (`>`) and `E` lines + frame lines.
    let mut excerpt_lines: Vec<String> = Vec::new();
    let mut counts: HashMap<&str, usize> = HashMap::new();
    for line in &blk.lines {
        let trimmed = line.trim_end();
        if trimmed.starts_with("> ")
            || trimmed.starts_with("E ")
            || PYTEST_FRAME_RE.is_match(trimmed.trim())
            || PYTHON_TB_FRAME_RE.is_match(trimmed.trim())
        {
            let key = if trimmed.starts_with("E ") {
                "E"
            } else {
                "other"
            };
            let entry = counts.entry(key).or_insert(0);
            if *entry < 8 {
                *entry += 1;
                excerpt_lines.push(trimmed.to_string());
            }
        }
    }
    let raw_excerpt = if excerpt_lines.is_empty() {
        clip_excerpt(&blk.lines.join("\n"), 10, 600)
    } else {
        clip_excerpt(&excerpt_lines.join("\n"), 12, 600)
    };

    // Fingerprint clusters parameterized variants of the same test hitting the same error/location.
    let fp_test = strip_param_suffix(&nodeid);
    let fp_loc = callee_frame
        .as_ref()
        .or(test_frame.as_ref())
        .map(|(f, l)| format!("{f}:{l}"))
        .unwrap_or_default();
    let fp_err = error_headline
        .split(':')
        .next()
        .unwrap_or(&error_headline)
        .trim();
    let fingerprint_hint = Some(format!("pytest:{fp_test}:{fp_loc}:{fp_err}"));

    RawFailure {
        id_hint: None,
        tool: "pytest".to_string(),
        summary,
        fingerprint_hint,
        file: test_frame.as_ref().map(|(f, _)| f.clone()),
        line: test_frame.as_ref().map(|(_, l)| *l),
        callee_file: callee_frame.as_ref().map(|(f, _)| f.clone()),
        callee_line: callee_frame.as_ref().map(|(_, l)| *l),
        rule_doc: None,
        rerun_cmd: Some(format!("pytest {}", shell_quote_if_needed(&nodeid))),
        raw_excerpt: Some(raw_excerpt),
    }
}
