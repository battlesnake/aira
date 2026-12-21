//! Deterministic Markdown heading-tree extractor (`#`..`######`, `§N.M`, `#slug`).

use std::collections::HashMap;
use std::sync::LazyLock;

use intel_proto::{estimate_tokens, DocSection, DocsConfig, DEFAULT_DOC_WEIGHT};
use regex::Regex;

use crate::{MarkdownExtractor, ParseError};

static EXPLICIT_SECTION_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"§(\d+(?:\.\d+)*)").expect("valid § regex"));

static LEADING_NUM_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^(\d+(?:\.\d+)*)\.?(?:\s+|$)").expect("valid leading num regex"));

static MD_LINK_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"\[([^\]]+)\]\([^)]*\)").expect("valid link regex"));

/// Production Markdown heading-tree extractor supporting `#`..`######`,
/// `§N.M` section numbering, GitHub `#slug` anchors with `-1`, `-2` duplicate
/// disambiguation, exact 1-based line bounds, and token estimates.
#[derive(Debug, Default, Clone)]
pub struct DefaultMarkdownExtractor;

#[derive(Debug)]
struct RawHeading {
    level: u8,
    heading: String,
    start_line: u32,
}

impl MarkdownExtractor for DefaultMarkdownExtractor {
    fn parse_markdown(
        &self,
        path: &str,
        source: &str,
        weight: u32,
        retired: bool,
        blob_sha: Option<&str>,
    ) -> Result<Vec<DocSection>, ParseError> {
        let lines: Vec<&str> = source.lines().collect();
        let total_lines = lines.len() as u32;
        if total_lines == 0 {
            return Ok(Vec::new());
        }

        let raw_headings = scan_headings(&lines);
        if raw_headings.is_empty() {
            return Ok(Vec::new());
        }

        let min_level = raw_headings.iter().map(|h| h.level).min().unwrap_or(1);
        let mut counters = [0u32; 6];
        let mut slug_counts: HashMap<String, usize> = HashMap::new();
        let mut sections = Vec::with_capacity(raw_headings.len());

        for (i, h) in raw_headings.iter().enumerate() {
            let end_line = raw_headings[i + 1..]
                .iter()
                .find(|next| next.level <= h.level)
                .map(|next| next.start_line.saturating_sub(1))
                .unwrap_or(total_lines)
                .max(h.start_line);

            let section_num = compute_section_num(h.level, min_level, &h.heading, &mut counters);
            let slug = disambiguate_slug(&github_slug(&h.heading), &mut slug_counts);

            let start_idx = (h.start_line - 1) as usize;
            let end_idx = (end_line as usize).min(lines.len());
            let slice_text = lines[start_idx..end_idx].join("\n");
            let token_estimate = estimate_tokens(&slice_text);

            sections.push(DocSection {
                path: path.to_string(),
                heading: h.heading.clone(),
                level: h.level,
                section_num: Some(section_num),
                slug,
                start_line: h.start_line,
                end_line,
                token_estimate,
                weight,
                retired,
                blob_sha: blob_sha.map(ToString::to_string),
            });
        }

        Ok(sections)
    }
}

/// Resolves `(weight, retired)` for `path` from [`DocsConfig`], falling back to
/// `DEFAULT_DOC_WEIGHT` and automatically flagging `docs/retired/` paths as retired.
pub fn resolve_doc_metadata(path: &str, docs: &DocsConfig) -> (u32, bool) {
    let norm = path.trim_start_matches("./");
    let mut weight = DEFAULT_DOC_WEIGHT;
    let mut retired = norm.starts_with("docs/retired/") || norm.contains("/retired/");

    for rule in &docs.weights {
        if simple_glob_match(&rule.glob, norm) {
            weight = rule.weight;
            retired = rule.retired || retired;
            break;
        }
    }

    (weight, retired)
}

fn scan_headings(lines: &[&str]) -> Vec<RawHeading> {
    let mut out = Vec::new();
    let mut fence: Option<(char, usize)> = None;

    for (idx, raw_line) in lines.iter().enumerate() {
        let trimmed_start = raw_line.trim_start_matches(' ');
        let leading_spaces = raw_line.len() - trimmed_start.len();

        if leading_spaces <= 3 {
            if let Some((fchar, flen)) = fence {
                let count = trimmed_start.chars().take_while(|&c| c == fchar).count();
                if count >= flen && trimmed_start[count..].trim().is_empty() {
                    fence = None;
                }
                continue;
            }
            if let Some(first) = trimmed_start.chars().next() {
                if first == '`' || first == '~' {
                    let count = trimmed_start.chars().take_while(|&c| c == first).count();
                    if count >= 3 {
                        // Backtick info strings cannot contain backticks in CommonMark.
                        let rest = &trimmed_start[count..];
                        if first == '~' || !rest.contains('`') {
                            fence = Some((first, count));
                            continue;
                        }
                    }
                }
            }
        } else if fence.is_some() {
            continue;
        }

        if fence.is_some() || leading_spaces > 3 {
            continue;
        }

        let hashes = trimmed_start.bytes().take_while(|&b| b == b'#').count();
        if (1..=6).contains(&hashes) {
            let after = &trimmed_start[hashes..];
            if after.is_empty() || after.starts_with(' ') || after.starts_with('\t') {
                let text = strip_closing_hashes(after.trim());
                if !text.is_empty() {
                    out.push(RawHeading {
                        level: hashes as u8,
                        heading: text.to_string(),
                        start_line: (idx + 1) as u32,
                    });
                }
            }
        }
    }

    out
}

fn strip_closing_hashes(s: &str) -> &str {
    let trimmed = s.trim_end();
    let without_hashes = trimmed.trim_end_matches('#');
    if without_hashes.len() < trimmed.len()
        && (without_hashes.is_empty() || without_hashes.ends_with([' ', '\t']))
    {
        without_hashes.trim_end()
    } else {
        trimmed
    }
}

fn compute_section_num(level: u8, min_level: u8, heading: &str, counters: &mut [u32; 6]) -> String {
    // Always advance hierarchical counters so subsequent unnumbered headings stay monotonic.
    let depth = (level.saturating_sub(min_level) as usize).min(5);
    counters[depth] += 1;
    for slot in &mut counters[depth + 1..] {
        *slot = 0;
    }

    if let Some(caps) = EXPLICIT_SECTION_RE.captures(heading) {
        if let Some(m) = caps.get(1) {
            return format!("§{}", m.as_str());
        }
    }
    if let Some(caps) = LEADING_NUM_RE.captures(heading) {
        if let Some(m) = caps.get(1) {
            return format!("§{}", m.as_str());
        }
    }

    let mut parts = Vec::with_capacity(depth + 1);
    for &c in &counters[..=depth] {
        parts.push(c.max(1).to_string());
    }
    format!("§{}", parts.join("."))
}

/// Computes a GitHub-Flavored Markdown heading slug (without leading `#`).
pub fn github_slug(heading: &str) -> String {
    let unlinked = MD_LINK_RE.replace_all(heading, "$1");
    let mut slug = String::with_capacity(unlinked.len());
    for ch in unlinked.to_lowercase().chars() {
        if ch.is_alphanumeric() || ch == '_' || ch == '-' {
            slug.push(ch);
        } else if ch == ' ' {
            slug.push('-');
        }
    }
    if slug.is_empty() {
        "section".to_string()
    } else {
        slug
    }
}

fn disambiguate_slug(base: &str, counts: &mut HashMap<String, usize>) -> String {
    let entry = counts.entry(base.to_string()).or_insert(0);
    let idx = *entry;
    *entry += 1;
    if idx == 0 {
        base.to_string()
    } else {
        let mut suffix = idx;
        loop {
            let candidate = format!("{base}-{suffix}");
            if !counts.contains_key(&candidate) {
                counts.insert(candidate.clone(), 1);
                return candidate;
            }
            suffix += 1;
        }
    }
}

/// Lightweight gitignore-style glob matcher (`*`, `?`, `**`) for doc weight rules.
pub fn simple_glob_match(pattern: &str, path: &str) -> bool {
    let pat: Vec<char> = pattern.chars().collect();
    let txt: Vec<char> = path.chars().collect();
    glob_match_rec(&pat, &txt)
}

fn glob_match_rec(pat: &[char], txt: &[char]) -> bool {
    if pat.is_empty() {
        return txt.is_empty();
    }
    if pat.len() >= 2 && pat[0] == '*' && pat[1] == '*' {
        let mut rest = &pat[2..];
        if rest.first() == Some(&'/') {
            rest = &rest[1..];
        }
        if glob_match_rec(rest, txt) {
            return true;
        }
        if !txt.is_empty() {
            return glob_match_rec(pat, &txt[1..]);
        }
        return false;
    }
    if pat[0] == '*' {
        if glob_match_rec(&pat[1..], txt) {
            return true;
        }
        if !txt.is_empty() && txt[0] != '/' {
            return glob_match_rec(pat, &txt[1..]);
        }
        return false;
    }
    if pat[0] == '?' {
        return !txt.is_empty() && txt[0] != '/' && glob_match_rec(&pat[1..], &txt[1..]);
    }
    !txt.is_empty() && pat[0] == txt[0] && glob_match_rec(&pat[1..], &txt[1..])
}
