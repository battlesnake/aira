//! Deterministic parser for `lint-imports` architectural contract violations.

use std::path::Path;
use std::sync::LazyLock;

use regex::Regex;

use crate::parsers::{clip_excerpt, RawFailure};

static BROKEN_CONTRACT_LIST_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^(.+?)\s+BROKEN\s*$").expect("valid lint-imports broken regex"));

static FORBIDDEN_RULE_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^([A-Za-z0-9_.]+)\s+is not allowed to import\s+([A-Za-z0-9_.]+):?\s*$")
        .expect("valid lint-imports rule regex")
});

static CHAIN_EDGE_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^\s*(?:-\s+)?([A-Za-z0-9_.]+)\s*->\s*([A-Za-z0-9_.]+)(?:\s+\(l\.(\d+)\))?\s*$")
        .expect("valid lint-imports chain edge regex")
});

/// Parses `lint-imports` output into structured [`RawFailure`] records.
pub fn parse(content: &str, worktree_dir: &str) -> Vec<RawFailure> {
    if !looks_like_lint_imports(content) {
        return Vec::new();
    }

    let lines: Vec<&str> = content.lines().map(|l| l.trim_end_matches('\r')).collect();
    let mut failures = Vec::new();

    // Locate the `Broken contracts` detail section if present.
    let broken_idx = lines
        .iter()
        .position(|l| l.trim().eq_ignore_ascii_case("Broken contracts"));

    if let Some(start) = broken_idx {
        let mut i = start + 1;
        // Skip underline `----------------`
        if i < lines.len() && is_rule_underline(lines[i]) {
            i += 1;
        }

        let mut current_contract: Option<String> = None;
        let mut current_rule: Option<String> = None;
        let mut current_chains: Vec<Vec<(String, String, Option<u32>)>> = Vec::new();
        let mut current_chain: Vec<(String, String, Option<u32>)> = Vec::new();
        let mut current_excerpt: Vec<String> = Vec::new();

        let flush_contract = |contract: &mut Option<String>,
                              rule: &mut Option<String>,
                              chains: &mut Vec<Vec<(String, String, Option<u32>)>>,
                              chain: &mut Vec<(String, String, Option<u32>)>,
                              excerpt: &mut Vec<String>,
                              out: &mut Vec<RawFailure>| {
            if !chain.is_empty() {
                chains.push(std::mem::take(chain));
            }
            let Some(name) = contract.take() else {
                rule.take();
                chains.clear();
                excerpt.clear();
                return;
            };

            if chains.is_empty() {
                let summary = match rule.as_deref() {
                    Some(r) => format!("Broken contract '{name}': {r}"),
                    None => format!("Broken contract '{name}'"),
                };
                out.push(RawFailure {
                    id_hint: None,
                    tool: "lint_imports".to_string(),
                    summary,
                    fingerprint_hint: Some(format!("lint_imports:{name}")),
                    file: None,
                    line: None,
                    callee_file: None,
                    callee_line: None,
                    rule_doc: Some(format!("lint-imports:{name}")),
                    rerun_cmd: Some("lint-imports".to_string()),
                    raw_excerpt: Some(clip_excerpt(&excerpt.join("\n"), 10, 500)),
                });
            } else {
                for ch in chains.drain(..) {
                    let chain_text = format_chain(&ch);
                    let first = ch.first();
                    let last = ch.last();

                    let src_file = first.map(|(src, _, _)| module_to_path(src, worktree_dir));
                    let src_line = first.and_then(|(_, _, l)| *l);
                    let dst_file = last
                        .map(|(_, dst, _)| module_to_path(dst, worktree_dir))
                        .filter(|p| src_file.as_deref() != Some(p.as_str()));

                    let summary = match rule.as_deref() {
                        Some(r) => format!("Broken contract '{name}' ({r}): {chain_text}"),
                        None => format!("Broken contract '{name}': {chain_text}"),
                    };
                    let fp = format!("lint_imports:{name}:{chain_text}");
                    out.push(RawFailure {
                        id_hint: None,
                        tool: "lint_imports".to_string(),
                        summary,
                        fingerprint_hint: Some(fp),
                        file: src_file,
                        line: src_line,
                        callee_file: dst_file,
                        callee_line: None,
                        rule_doc: Some(format!("lint-imports:{name}")),
                        rerun_cmd: Some("lint-imports".to_string()),
                        raw_excerpt: Some(clip_excerpt(
                            &format!("{name}\n{}\n{chain_text}", rule.as_deref().unwrap_or("")),
                            10,
                            500,
                        )),
                    });
                }
            }
            rule.take();
            excerpt.clear();
        };

        while i < lines.len() {
            let line = lines[i];
            let trimmed = line.trim();

            // Contract heading is a non-empty line followed by `----` of dashes.
            if !trimmed.is_empty()
                && !trimmed.starts_with('-')
                && i + 1 < lines.len()
                && is_rule_underline(lines[i + 1])
            {
                flush_contract(
                    &mut current_contract,
                    &mut current_rule,
                    &mut current_chains,
                    &mut current_chain,
                    &mut current_excerpt,
                    &mut failures,
                );
                current_contract = Some(trimmed.to_string());
                current_excerpt.push(trimmed.to_string());
                i += 2;
                continue;
            }

            if current_contract.is_some() {
                if let Some(caps) = FORBIDDEN_RULE_RE.captures(trimmed) {
                    if !current_chain.is_empty() {
                        current_chains.push(std::mem::take(&mut current_chain));
                    }
                    current_rule = Some(format!(
                        "{} is not allowed to import {}",
                        &caps[1], &caps[2]
                    ));
                    current_excerpt.push(trimmed.to_string());
                } else if let Some(caps) = CHAIN_EDGE_RE.captures(line) {
                    let starts_new_chain = trimmed.starts_with("- ");
                    if starts_new_chain && !current_chain.is_empty() {
                        current_chains.push(std::mem::take(&mut current_chain));
                    }
                    let line_no = caps.get(3).and_then(|m| m.as_str().parse::<u32>().ok());
                    current_chain.push((caps[1].to_string(), caps[2].to_string(), line_no));
                    current_excerpt.push(trimmed.to_string());
                } else if trimmed.is_empty() {
                    if !current_chain.is_empty() {
                        current_chains.push(std::mem::take(&mut current_chain));
                    }
                } else if !is_rule_underline(trimmed) {
                    current_excerpt.push(trimmed.to_string());
                }
            }
            i += 1;
        }

        flush_contract(
            &mut current_contract,
            &mut current_rule,
            &mut current_chains,
            &mut current_chain,
            &mut current_excerpt,
            &mut failures,
        );
    }

    // Fallback if log only showed the summary `Contract name BROKEN` lines without detail section.
    if failures.is_empty() {
        for line in &lines {
            if let Some(caps) = BROKEN_CONTRACT_LIST_RE.captures(line.trim()) {
                let name = caps[1].trim().to_string();
                failures.push(RawFailure {
                    id_hint: None,
                    tool: "lint_imports".to_string(),
                    summary: format!("Broken contract '{name}'"),
                    fingerprint_hint: Some(format!("lint_imports:{name}")),
                    file: None,
                    line: None,
                    callee_file: None,
                    callee_line: None,
                    rule_doc: Some(format!("lint-imports:{name}")),
                    rerun_cmd: Some("lint-imports".to_string()),
                    raw_excerpt: Some(line.trim().to_string()),
                });
            }
        }
    }

    failures
}

fn looks_like_lint_imports(content: &str) -> bool {
    content.contains("Import Linter")
        || (content.contains("Broken contracts") && content.contains("is not allowed to import"))
        || (content.contains("Contracts:") && content.contains("broken"))
}

fn is_rule_underline(line: &str) -> bool {
    let trimmed = line.trim();
    trimmed.len() >= 3 && trimmed.chars().all(|c| c == '-' || c == '=')
}

fn format_chain(chain: &[(String, String, Option<u32>)]) -> String {
    chain
        .iter()
        .map(|(src, dst, line)| match line {
            Some(l) => format!("{src} -> {dst} (l.{l})"),
            None => format!("{src} -> {dst}"),
        })
        .collect::<Vec<_>>()
        .join(" ; ")
}

fn module_to_path(module: &str, worktree_dir: &str) -> String {
    let rel = module.replace('.', "/");
    let candidates = [
        format!("{rel}.py"),
        format!("{rel}/__init__.py"),
        format!("src/{rel}.py"),
        format!("src/{rel}/__init__.py"),
    ];
    if !worktree_dir.trim().is_empty() {
        let wt = Path::new(worktree_dir);
        for cand in &candidates {
            if wt.join(cand).is_file() {
                return cand.clone();
            }
        }
    }
    candidates[0].clone()
}
