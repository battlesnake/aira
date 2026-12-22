//! Shared helpers: config loading, glob matching, git queries, Markdown heading
//! parsing, secret-redacted slicing, citation scanning, and timeout-bounded subprocesses.

use std::collections::BTreeSet;
use std::io::{Read, Write};
use std::path::{Component, Path, PathBuf};
use std::process::{Command, Stdio};
use std::thread;
use std::time::{Duration, Instant};

use intel_proto::{
    codes, estimate_tokens, redact_secrets, AiraConfigSubset, CitationSite, CommitRecord,
    DocSection, DocsConfig, IndexState, IndexStatus, IntelConfig, SourceSlice, TestCoverageKind,
    UnitGlob, DEFAULT_DOC_WEIGHT,
};
use intel_store::{IndexStore, StoreError, WorktreeScope};
use regex::Regex;

use crate::ToolError;

/// Normalize a file path to a forward-slash relative path within `worktree_dir`.
pub fn normalize_rel_path(worktree_dir: &Path, raw: &str) -> String {
    let trimmed = raw.trim();
    let candidate = Path::new(trimmed);
    let rel = if candidate.is_absolute() {
        candidate
            .strip_prefix(worktree_dir)
            .unwrap_or(candidate)
            .to_string_lossy()
            .into_owned()
    } else {
        trimmed.to_string()
    };
    let mut s = rel.replace('\\', "/");
    while let Some(stripped) = s.strip_prefix("./") {
        s = stripped.to_string();
    }
    s.trim_start_matches('/').to_string()
}

/// Resolve a path inside `worktree_dir`, rejecting parent-directory traversal outside the worktree.
pub fn resolve_worktree_path(worktree_dir: &Path, rel_or_abs: &str) -> Result<PathBuf, ToolError> {
    let candidate = Path::new(rel_or_abs.trim());
    if candidate.is_absolute() {
        if candidate.starts_with(worktree_dir) {
            return Ok(candidate.to_path_buf());
        }
        return Err(ToolError::InvalidArgument(format!(
            "path {rel_or_abs:?} is outside worktree {}",
            worktree_dir.display()
        )));
    }
    let mut clean = PathBuf::new();
    for comp in candidate.components() {
        match comp {
            Component::CurDir => {}
            Component::Normal(part) => clean.push(part),
            Component::ParentDir => {
                if !clean.pop() {
                    return Err(ToolError::InvalidArgument(format!(
                        "path {rel_or_abs:?} escapes worktree"
                    )));
                }
            }
            Component::RootDir | Component::Prefix(_) => {}
        }
    }
    Ok(worktree_dir.join(clean))
}

/// Load and validate `<worktree_dir>/.aira/config` (returns default when absent).
pub fn load_aira_config(worktree_dir: &Path) -> Result<AiraConfigSubset, ToolError> {
    let cfg_path = worktree_dir.join(".aira").join("config");
    match std::fs::read_to_string(&cfg_path) {
        Ok(raw) => {
            let parsed: AiraConfigSubset = serde_json::from_str(&raw)
                .map_err(|e| ToolError::ConfigInvalid(format!(".aira/config parse error: {e}")))?;
            if let Some(ref intel) = parsed.intel {
                intel
                    .validate()
                    .map_err(|e| ToolError::ConfigInvalid(e.to_string()))?;
            }
            Ok(parsed)
        }
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(AiraConfigSubset::default()),
        Err(e) => Err(ToolError::Io(e)),
    }
}

/// Check that the backing index is complete; otherwise return honest `Unevaluated`.
pub fn require_complete_index(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
) -> Result<IndexState, ToolError> {
    let state = store.index_state(scope)?;
    if state.complete {
        return Ok(state);
    }
    let (code, message) = match state.status {
        IndexStatus::Building => (
            codes::U_INTEL_INDEX_BUILDING,
            "base index build is still in progress; refusing partial results".to_string(),
        ),
        IndexStatus::Missing => (
            codes::U_INTEL_INDEX_MISSING,
            "no base index exists yet; run `aira intel sync` or `aira intel index` first"
                .to_string(),
        ),
        IndexStatus::Error => (
            codes::U_INTEL_UNEVALUATED,
            "base index is in error state; refusing unestablished results".to_string(),
        ),
        IndexStatus::Ready => (
            codes::U_INTEL_UNEVALUATED,
            "base index reported incomplete (`complete=false`); refusing partial results"
                .to_string(),
        ),
    };
    Err(ToolError::Unevaluated {
        code,
        message,
        index_state: state,
    })
}

/// Deterministic glob matcher supporting `**`, `*`, `?`, and `[...]` classes on `/` paths.
pub fn glob_matches(pattern: &str, path: &str) -> bool {
    let pat = pattern
        .trim()
        .replace('\\', "/")
        .trim_start_matches("./")
        .trim_start_matches('/')
        .to_string();
    let p = path
        .trim()
        .replace('\\', "/")
        .trim_start_matches("./")
        .trim_start_matches('/')
        .to_string();
    let pat_segs: Vec<&str> = pat.split('/').filter(|s| !s.is_empty()).collect();
    let path_segs: Vec<&str> = p.split('/').filter(|s| !s.is_empty()).collect();
    let trailing_globstar_requires_child = pat_segs.len() > 1 && pat_segs.last() == Some(&"**");
    match_segments(&pat_segs, &path_segs, trailing_globstar_requires_child)
}

fn match_segments(pat: &[&str], path: &[&str], trailing_globstar_requires_child: bool) -> bool {
    match (pat.first(), path.first()) {
        (None, None) => true,
        (Some(&"**"), _) => {
            // Trailing `prefix/**` matches 1+ segments inside `prefix/`;
            // leading/middle `**/rest` matches 0+ segments.
            let is_trailing = pat.len() == 1 && trailing_globstar_requires_child;
            if !is_trailing && match_segments(&pat[1..], path, trailing_globstar_requires_child) {
                return true;
            }
            if !path.is_empty() {
                if is_trailing {
                    return true;
                }
                return match_segments(pat, &path[1..], trailing_globstar_requires_child);
            }
            false
        }
        (Some(p), Some(s)) if match_segment_chars(p, s) => {
            match_segments(&pat[1..], &path[1..], trailing_globstar_requires_child)
        }
        _ => false,
    }
}

fn match_segment_chars(pat: &str, text: &str) -> bool {
    let p: Vec<char> = pat.chars().collect();
    let t: Vec<char> = text.chars().collect();
    let (mut pi, mut ti) = (0usize, 0usize);
    let (mut star_pi, mut star_ti) = (None, 0usize);

    while ti < t.len() {
        if pi < p.len() && p[pi] == '?' {
            pi += 1;
            ti += 1;
        } else if pi < p.len() && p[pi] == '*' {
            star_pi = Some(pi);
            star_ti = ti;
            pi += 1;
        } else if pi < p.len() && p[pi] == '[' {
            if let Some((matched, next_pi)) = match_char_class(&p, pi, t[ti]) {
                if matched {
                    pi = next_pi;
                    ti += 1;
                    continue;
                }
            }
            if let Some(sp) = star_pi {
                star_ti += 1;
                ti = star_ti;
                pi = sp + 1;
            } else {
                return false;
            }
        } else if pi < p.len() && p[pi] == t[ti] {
            pi += 1;
            ti += 1;
        } else if let Some(sp) = star_pi {
            star_ti += 1;
            ti = star_ti;
            pi = sp + 1;
        } else {
            return false;
        }
    }
    while pi < p.len() && p[pi] == '*' {
        pi += 1;
    }
    pi == p.len()
}

fn match_char_class(p: &[char], start: usize, ch: char) -> Option<(bool, usize)> {
    let mut i = start + 1;
    if i >= p.len() {
        return None;
    }
    let negate = p[i] == '!' || p[i] == '^';
    if negate {
        i += 1;
    }
    let mut found = false;
    while i < p.len() && p[i] != ']' {
        if i + 2 < p.len() && p[i + 1] == '-' && p[i + 2] != ']' {
            if ch >= p[i] && ch <= p[i + 2] {
                found = true;
            }
            i += 3;
        } else {
            if ch == p[i] {
                found = true;
            }
            i += 1;
        }
    }
    if i < p.len() && p[i] == ']' {
        Some((if negate { !found } else { found }, i + 1))
    } else {
        None
    }
}

/// Classify a file path using configured `intel.unit_globs`.
pub fn classify_unit(path: &str, unit_globs: &[UnitGlob]) -> Option<String> {
    unit_globs
        .iter()
        .find(|u| glob_matches(&u.glob, path))
        .map(|u| u.kind.clone())
}

/// Determine architectural package/unit key for `same_pkg` vs `cross_tree` grouping.
pub fn package_group_key(path: &str, unit_globs: &[UnitGlob]) -> String {
    let norm = path.replace('\\', "/");
    for u in unit_globs {
        if glob_matches(&u.glob, &norm) {
            // If glob has a wildcard directory segment like `services/*/**`, extract up to that segment.
            let glob_parts: Vec<&str> = u.glob.split('/').filter(|s| !s.is_empty()).collect();
            let path_parts: Vec<&str> = norm.split('/').filter(|s| !s.is_empty()).collect();
            let mut key_parts = Vec::new();
            for (idx, gp) in glob_parts.iter().enumerate() {
                if *gp == "**" {
                    break;
                }
                if let Some(pp) = path_parts.get(idx) {
                    key_parts.push(*pp);
                }
            }
            if !key_parts.is_empty() {
                return key_parts.join("/");
            }
        }
    }
    // Fallback: parent directory of the file.
    Path::new(&norm)
        .parent()
        .map(|p| p.to_string_lossy().into_owned())
        .unwrap_or_default()
}

/// Compute effective `(weight, retired)` for a documentation file path.
/// Always flags paths under `docs/retired/` as retired even without config rules.
pub fn doc_weight_and_retired(path: &str, docs_cfg: &DocsConfig) -> (u32, bool) {
    let norm = path.replace('\\', "/");
    let default_retired = norm.starts_with("docs/retired/") || norm.contains("/retired/");
    for rule in &docs_cfg.weights {
        if glob_matches(&rule.glob, &norm) {
            return (rule.weight, rule.retired || default_retired);
        }
    }
    if default_retired {
        (5, true)
    } else {
        (DEFAULT_DOC_WEIGHT, false)
    }
}

/// Returns true if a path looks like a test, fixture, or test-helper file.
pub fn is_test_path(path: &str) -> bool {
    let norm = path.replace('\\', "/").to_ascii_lowercase();
    let parts: Vec<&str> = norm.split('/').collect();
    if parts
        .iter()
        .any(|seg| matches!(*seg, "tests" | "test" | "__tests__" | "spec" | "specs"))
    {
        return true;
    }
    let file_name = parts.last().copied().unwrap_or("");
    file_name == "conftest.py"
        || file_name.starts_with("test_")
        || file_name.ends_with("_test.py")
        || file_name.ends_with("_test.go")
        || file_name.ends_with("_test.rs")
        || file_name.ends_with(".test.js")
        || file_name.ends_with(".test.ts")
        || file_name.ends_with(".test.tsx")
        || file_name.ends_with(".test.mjs")
        || file_name.ends_with(".spec.js")
        || file_name.ends_with(".spec.ts")
        || file_name.ends_with(".spec.tsx")
        || file_name.contains("fixture")
        || file_name.contains("testutil")
        || file_name.contains("test_helper")
}

/// Classify a test/helper/fixture path or symbol.
pub fn classify_test_kind(path: &str, symbol: Option<&str>) -> TestCoverageKind {
    let p = path.replace('\\', "/").to_ascii_lowercase();
    let s = symbol.unwrap_or("").to_ascii_lowercase();
    let fname = p.rsplit('/').next().unwrap_or("");
    if fname == "conftest.py"
        || p.contains("fixture")
        || s.contains("fixture")
        || p.contains("/fixtures/")
    {
        TestCoverageKind::Fixture
    } else if p.contains("helper")
        || s.contains("helper")
        || p.contains("testutil")
        || p.contains("test_util")
        || p.contains("test_support")
        || p.contains("factory")
        || p.contains("factories")
        || p.contains("mock")
        || p.contains("stub")
        || s.starts_with("make_")
        || s.starts_with("build_")
    {
        TestCoverageKind::Helper
    } else {
        TestCoverageKind::Test
    }
}

/// Returns true if a path is a documentation file.
pub fn is_doc_path(path: &str) -> bool {
    let norm = path.replace('\\', "/").to_ascii_lowercase();
    norm.starts_with("docs/")
        || norm.ends_with(".md")
        || norm.ends_with(".mdx")
        || norm.ends_with(".rst")
        || norm.ends_with(".txt")
        || norm.ends_with(".adoc")
}

/// Read lines `start_line..=end_line` (1-based inclusive) from store or worktree disk,
/// always running deterministic secret redaction.
pub fn read_redacted_slice(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    rel_path: &str,
    start_line: u32,
    end_line: u32,
    symbol: Option<String>,
) -> Result<SourceSlice, ToolError> {
    let mut slice = match store.read_worktree_lines(scope, rel_path, start_line, end_line) {
        Ok(s) => s,
        Err(StoreError::NotFound(_)) => read_disk_lines(
            Path::new(&scope.worktree_dir),
            rel_path,
            start_line,
            end_line,
        )?,
        Err(e) => return Err(ToolError::Store(e)),
    };
    let red = redact_secrets(&slice.content);
    slice.content = red.text;
    slice.redacted = slice.redacted || red.redacted;
    if symbol.is_some() {
        slice.symbol = symbol;
    }
    Ok(slice)
}

/// Read lines directly from a worktree file on disk (1-based inclusive).
pub fn read_disk_lines(
    worktree_dir: &Path,
    rel_path: &str,
    start_line: u32,
    end_line: u32,
) -> Result<SourceSlice, ToolError> {
    let full = resolve_worktree_path(worktree_dir, rel_path)?;
    let content = std::fs::read_to_string(&full).map_err(|e| {
        if e.kind() == std::io::ErrorKind::NotFound {
            ToolError::NotFound(rel_path.to_string())
        } else {
            ToolError::Io(e)
        }
    })?;
    let lines: Vec<&str> = content.lines().collect();
    if lines.is_empty() {
        return Ok(SourceSlice {
            path: rel_path.to_string(),
            start_line: 1,
            end_line: 1,
            content: String::new(),
            symbol: None,
            truncated: false,
            redacted: false,
        });
    }
    let s = start_line.max(1) as usize;
    let e = (end_line.max(start_line) as usize).min(lines.len());
    let sliced = if s > lines.len() {
        String::new()
    } else {
        lines[s - 1..e].join("\n")
    };
    let red = redact_secrets(&sliced);
    Ok(SourceSlice {
        path: rel_path.to_string(),
        start_line: s as u32,
        end_line: e as u32,
        content: red.text,
        symbol: None,
        truncated: false,
        redacted: red.redacted,
    })
}

/// Extract `covers:` and `verifies:` citations from raw text using configured regexes.
pub fn extract_citations_from_text(
    text: &str,
    file: &str,
    cfg: &IntelConfig,
) -> (Vec<CitationSite>, Vec<CitationSite>) {
    let covers_re = Regex::new(cfg.effective_covers_regex()).ok();
    let verifies_re = Regex::new(cfg.effective_verifies_regex()).ok();

    let mut covers = Vec::new();
    let mut verifies = Vec::new();

    for (idx, line) in text.lines().enumerate() {
        let line_no = (idx + 1) as u32;
        if let Some(ref re) = covers_re {
            for cap in re.captures_iter(line) {
                if let Some(m) = cap.get(1) {
                    for id in m.as_str().split(',') {
                        let id = id.trim();
                        if !id.is_empty() {
                            covers.push(CitationSite {
                                ledger_id: id.to_string(),
                                kind: "covers".to_string(),
                                file: file.to_string(),
                                line: line_no,
                                symbol: None,
                            });
                        }
                    }
                }
            }
        }
        if let Some(ref re) = verifies_re {
            for cap in re.captures_iter(line) {
                if let Some(m) = cap.get(1) {
                    for id in m.as_str().split(',') {
                        let id = id.trim();
                        if !id.is_empty() {
                            verifies.push(CitationSite {
                                ledger_id: id.to_string(),
                                kind: "verifies".to_string(),
                                file: file.to_string(),
                                line: line_no,
                                symbol: None,
                            });
                        }
                    }
                }
            }
        }
    }

    (covers, verifies)
}

/// Extract unique sorted `(covers_ids, verifies_ids)` from text.
pub fn extract_citation_id_sets(
    text: &str,
    cfg: &IntelConfig,
) -> (BTreeSet<String>, BTreeSet<String>) {
    let (c, v) = extract_citations_from_text(text, "", cfg);
    (
        c.into_iter().map(|x| x.ledger_id).collect(),
        v.into_iter().map(|x| x.ledger_id).collect(),
    )
}

/// Generate a GitHub-compatible Markdown heading slug.
pub fn github_slug(heading: &str) -> String {
    let mut out = String::new();
    let mut prev_hyphen = false;
    for ch in heading.trim().chars() {
        if ch.is_alphanumeric() {
            for lc in ch.to_lowercase() {
                out.push(lc);
            }
            prev_hyphen = false;
        } else if ch == '-' || ch == '_' || ch.is_whitespace() {
            if ch == '_' {
                out.push('_');
                prev_hyphen = false;
            } else if !out.is_empty() && !prev_hyphen {
                out.push('-');
                prev_hyphen = true;
            }
        }
    }
    while out.ends_with('-') {
        out.pop();
    }
    out
}

/// Extract leading section number like `§2.3`, `2.3`, `1.2.3`, `4.` from a heading string.
pub fn extract_section_num(heading: &str) -> Option<String> {
    let trimmed = heading.trim().trim_start_matches('§').trim();
    let token = trimmed.split_whitespace().next()?;
    let clean = token.trim_end_matches(&['.', ':', ')'][..]);
    if clean.is_empty() {
        return None;
    }
    if clean
        .split('.')
        .all(|part| !part.is_empty() && part.chars().all(|c| c.is_ascii_digit()))
    {
        Some(clean.to_string())
    } else {
        None
    }
}

/// Deterministic Markdown ATX heading-tree parser used as fallback when a file is
/// not yet present in `IndexStore::doc_sections`.
pub fn parse_markdown_sections(
    path: &str,
    content: &str,
    weight: u32,
    retired: bool,
) -> Vec<DocSection> {
    let lines: Vec<&str> = content.lines().collect();
    if lines.is_empty() {
        return Vec::new();
    }
    let mut headings: Vec<(u32, u8, String)> = Vec::new();
    let mut in_fence = false;
    let mut fence_char = '`';

    for (idx, line) in lines.iter().enumerate() {
        let trimmed = line.trim_start();
        if trimmed.starts_with("```") || trimmed.starts_with("~~~") {
            let fc = trimmed.chars().next().unwrap_or('`');
            if !in_fence {
                in_fence = true;
                fence_char = fc;
            } else if fc == fence_char {
                in_fence = false;
            }
            continue;
        }
        if in_fence {
            continue;
        }
        let hashes = trimmed.bytes().take_while(|&b| b == b'#').count();
        if (1..=6).contains(&hashes) {
            let rest = &trimmed[hashes..];
            if rest.is_empty() || rest.starts_with(' ') || rest.starts_with('\t') {
                let text = rest.trim().trim_end_matches('#').trim().to_string();
                if !text.is_empty() {
                    headings.push(((idx + 1) as u32, hashes as u8, text));
                }
            }
        }
    }

    let total_lines = lines.len() as u32;
    let mut slug_counts: std::collections::HashMap<String, usize> =
        std::collections::HashMap::new();
    let mut sections = Vec::with_capacity(headings.len());

    for (i, (start_line, level, heading)) in headings.iter().enumerate() {
        let mut end_line = total_lines;
        for (next_start, next_level, _) in headings.iter().skip(i + 1) {
            if *next_level <= *level {
                end_line = next_start.saturating_sub(1).max(*start_line);
                break;
            }
        }
        let base_slug = github_slug(heading);
        let count = slug_counts.entry(base_slug.clone()).or_insert(0);
        let slug = if *count == 0 {
            base_slug
        } else {
            format!("{base_slug}-{}", *count)
        };
        *count += 1;

        let slice_text = lines[(*start_line as usize - 1)..=(end_line as usize - 1)].join("\n");
        let token_estimate = estimate_tokens(&slice_text);
        let section_num = extract_section_num(heading);

        sections.push(DocSection {
            path: path.to_string(),
            heading: heading.clone(),
            level: *level,
            section_num,
            slug,
            start_line: *start_line,
            end_line,
            token_estimate,
            weight,
            retired,
            blob_sha: None,
        });
    }

    sections
}

/// Deterministic 64-bit FNV-1a hex digest for cache keys.
pub fn fnv1a_hash_hex(parts: &[&str]) -> String {
    let mut hash: u64 = 0xcbf29ce484222325;
    for part in parts {
        for byte in part.as_bytes() {
            hash ^= u64::from(*byte);
            hash = hash.wrapping_mul(0x100000001b3);
        }
        // Field separator byte
        hash ^= 0xff;
        hash = hash.wrapping_mul(0x100000001b3);
    }
    format!("{hash:016x}")
}

/// Result of running a timeout-bounded subprocess.
#[derive(Debug, Clone)]
pub struct CommandOutput {
    pub status_code: Option<i32>,
    pub stdout: Vec<u8>,
    pub stderr: Vec<u8>,
    pub timed_out: bool,
    pub elapsed_ms: u64,
}

/// Run an external command with optional stdin bytes and a strict wall-clock timeout.
/// Drains stdout/stderr on concurrent threads so pipe buffers never deadlock.
pub fn run_command_with_timeout(
    argv: &[String],
    cwd: &Path,
    stdin_bytes: Option<&[u8]>,
    timeout_ms: u64,
) -> Result<CommandOutput, std::io::Error> {
    if argv.is_empty() {
        return Err(std::io::Error::new(
            std::io::ErrorKind::InvalidInput,
            "empty argv",
        ));
    }
    let start = Instant::now();
    let mut cmd = Command::new(&argv[0]);
    cmd.args(&argv[1..])
        .current_dir(cwd)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .env("PYTHONDONTWRITEBYTECODE", "1")
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    if stdin_bytes.is_some() {
        cmd.stdin(Stdio::piped());
    } else {
        cmd.stdin(Stdio::null());
    }

    let mut child = cmd.spawn()?;

    let stdin_handle = if let Some(payload) = stdin_bytes {
        let mut child_stdin = child.stdin.take();
        let data = payload.to_vec();
        Some(thread::spawn(move || {
            if let Some(ref mut sin) = child_stdin {
                let _ = sin.write_all(&data);
                let _ = sin.flush();
            }
            drop(child_stdin);
        }))
    } else {
        None
    };

    let mut child_stdout = child.stdout.take();
    let stdout_handle = thread::spawn(move || {
        let mut buf = Vec::new();
        if let Some(ref mut out) = child_stdout {
            let _ = out.read_to_end(&mut buf);
        }
        buf
    });

    let mut child_stderr = child.stderr.take();
    let stderr_handle = thread::spawn(move || {
        let mut buf = Vec::new();
        if let Some(ref mut err) = child_stderr {
            let _ = err.read_to_end(&mut buf);
        }
        buf
    });

    let timeout = Duration::from_millis(timeout_ms.max(1));
    let deadline = start + timeout;
    let mut timed_out = false;
    let status = loop {
        match child.try_wait()? {
            Some(st) => break Some(st),
            None => {
                if Instant::now() >= deadline {
                    timed_out = true;
                    let _ = child.kill();
                    let _ = child.wait();
                    break None;
                }
                thread::sleep(Duration::from_millis(5));
            }
        }
    };

    if let Some(h) = stdin_handle {
        let _ = h.join();
    }
    let stdout = stdout_handle.join().unwrap_or_default();
    let stderr = stderr_handle.join().unwrap_or_default();
    let elapsed_ms = start.elapsed().as_millis() as u64;

    Ok(CommandOutput {
        status_code: status.and_then(|s| s.code()),
        stdout,
        stderr,
        timed_out,
        elapsed_ms,
    })
}

// ---------------------------------------------------------------------------
// Git helpers (strictly scoped to caller's worktree_dir)
// ---------------------------------------------------------------------------

pub fn run_git(worktree_dir: &Path, args: &[&str]) -> Option<String> {
    let out = Command::new("git")
        .arg("-C")
        .arg(worktree_dir)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .args(args)
        .stdin(Stdio::null())
        .output()
        .ok()?;
    if out.status.success() {
        Some(String::from_utf8_lossy(&out.stdout).into_owned())
    } else {
        None
    }
}

/// Returns true if `worktree_dir` is inside a valid git worktree.
pub fn is_git_worktree(worktree_dir: &Path) -> bool {
    run_git(worktree_dir, &["rev-parse", "--is-inside-work-tree"])
        .map(|s| s.trim() == "true")
        .unwrap_or(false)
}

/// Returns dirty/untracked file paths in `worktree_dir` via `git status --porcelain`.
pub fn git_dirty_files(worktree_dir: &Path, pathspecs: &[String]) -> Option<Vec<String>> {
    let mut args = vec![
        "status",
        "--porcelain",
        "--untracked-files=all",
        "--ignore-submodules=all",
    ];
    if !pathspecs.is_empty() {
        args.push("--");
        for p in pathspecs {
            args.push(p.as_str());
        }
    }
    let out = run_git(worktree_dir, &args)?;
    let mut files = Vec::new();
    for line in out.lines() {
        if line.len() < 4 {
            continue;
        }
        let raw_path = line[3..].trim();
        // Handle renames `old -> new`
        let path = raw_path
            .rsplit_once(" -> ")
            .map(|(_, new_p)| new_p)
            .unwrap_or(raw_path)
            .trim_matches('"');
        if !path.is_empty() {
            files.push(path.to_string());
        }
    }
    files.sort();
    files.dedup();
    Some(files)
}

/// Return git blob SHA for `rel_path` at `git_ref` (e.g. `HEAD` or a merge-base SHA).
pub fn git_blob_sha(worktree_dir: &Path, git_ref: &str, rel_path: &str) -> Option<String> {
    let spec = format!("{git_ref}:{rel_path}");
    let out = run_git(worktree_dir, &["rev-parse", "--verify", &spec])?;
    let sha = out.trim();
    if sha.is_empty() {
        None
    } else {
        Some(sha.to_string())
    }
}

/// Return file bytes at `<git_ref>:<rel_path>`.
pub fn git_show_file(worktree_dir: &Path, git_ref: &str, rel_path: &str) -> Option<String> {
    let spec = format!("{git_ref}:{rel_path}");
    run_git(worktree_dir, &["show", &spec])
}

/// Resolve base ref (`explicit` or auto-detected default branch) and merge-base SHA.
pub fn git_resolve_base(
    worktree_dir: &Path,
    explicit_base: Option<&str>,
) -> (Option<String>, Option<String>) {
    let candidates: Vec<String> = if let Some(b) = explicit_base.filter(|s| !s.trim().is_empty()) {
        vec![b.trim().to_string()]
    } else {
        vec![
            "origin/main".to_string(),
            "main".to_string(),
            "origin/master".to_string(),
            "master".to_string(),
            "HEAD~1".to_string(),
        ]
    };
    for cand in candidates {
        if let Some(mb) = run_git(worktree_dir, &["merge-base", "HEAD", &cand]) {
            let sha = mb.trim();
            if !sha.is_empty() {
                return (Some(cand), Some(sha.to_string()));
            }
        }
    }
    let head = run_git(worktree_dir, &["rev-parse", "HEAD"]).map(|s| s.trim().to_string());
    (None, head)
}

/// Return changed files relative to `base_sha` plus any staged/unstaged/untracked files.
pub fn git_changed_files(worktree_dir: &Path, base_sha: Option<&str>) -> Vec<String> {
    let mut set = BTreeSet::new();
    if let Some(base) = base_sha {
        if let Some(diff_out) = run_git(
            worktree_dir,
            &["diff", "--name-only", "--ignore-submodules=all", base],
        ) {
            for line in diff_out.lines() {
                let p = line.trim();
                if !p.is_empty() {
                    set.insert(p.to_string());
                }
            }
        }
    }
    if let Some(dirty) = git_dirty_files(worktree_dir, &[]) {
        for p in dirty {
            set.insert(p);
        }
    }
    set.into_iter().collect()
}

/// Return current branch name, or `None` if detached HEAD.
pub fn git_current_branch(worktree_dir: &Path) -> Option<String> {
    let out = run_git(worktree_dir, &["rev-parse", "--abbrev-ref", "HEAD"])?;
    let name = out.trim();
    if name.is_empty() || name == "HEAD" {
        None
    } else {
        Some(name.to_string())
    }
}

/// Return `(ahead, behind)` commit counts comparing `HEAD` against `base_ref`.
pub fn git_ahead_behind(worktree_dir: &Path, base_ref: &str) -> (usize, usize) {
    let spec = format!("{base_ref}...HEAD");
    if let Some(out) = run_git(
        worktree_dir,
        &["rev-list", "--left-right", "--count", &spec],
    ) {
        let mut parts = out.split_whitespace();
        let behind = parts
            .next()
            .and_then(|s| s.parse::<usize>().ok())
            .unwrap_or(0);
        let ahead = parts
            .next()
            .and_then(|s| s.parse::<usize>().ok())
            .unwrap_or(0);
        return (ahead, behind);
    }
    (0, 0)
}

/// Return unmerged files from `git diff --name-only --diff-filter=U`.
pub fn git_unmerged_files(worktree_dir: &Path) -> Vec<String> {
    run_git(
        worktree_dir,
        &[
            "diff",
            "--name-only",
            "--diff-filter=U",
            "--ignore-submodules=all",
        ],
    )
    .map(|s| {
        s.lines()
            .map(str::trim)
            .filter(|l| !l.is_empty())
            .map(str::to_string)
            .collect()
    })
    .unwrap_or_default()
}

/// Fallback git log reader for recent commits touching an optional path or matching a grep query.
pub fn git_recent_commits(
    worktree_dir: &Path,
    path: Option<&str>,
    grep: Option<&str>,
    limit: usize,
) -> Vec<CommitRecord> {
    let limit_str = limit.to_string();
    let mut args: Vec<String> = vec![
        "log".to_string(),
        "-n".to_string(),
        limit_str,
        "--format=%H%x1f%h%x1f%an%x1f%at%x1f%s%x1e".to_string(),
    ];
    if let Some(g) = grep {
        args.push(format!("--grep={g}"));
    }
    if let Some(p) = path {
        args.push("--".to_string());
        args.push(p.to_string());
    }
    let arg_refs: Vec<&str> = args.iter().map(String::as_str).collect();
    let Some(out) = run_git(worktree_dir, &arg_refs) else {
        return Vec::new();
    };
    let mut commits = Vec::new();
    for rec in out.split('\x1e') {
        let rec = rec.trim();
        if rec.is_empty() {
            continue;
        }
        let fields: Vec<&str> = rec.split('\x1f').collect();
        if fields.len() < 5 {
            continue;
        }
        let ts = fields[3].parse::<i64>().unwrap_or(0);
        commits.push(CommitRecord {
            sha: fields[0].to_string(),
            short_sha: fields[1].to_string(),
            author: fields[2].to_string(),
            timestamp: ts,
            subject: fields[4].to_string(),
            files: path.map(|p| vec![p.to_string()]).unwrap_or_default(),
            ledger_ids: Vec::new(),
        });
    }
    commits
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn glob_matches_single_double_and_classes() {
        assert!(glob_matches("docs/MAP.md", "docs/MAP.md"));
        assert!(!glob_matches("docs/MAP.md", "docs/other.md"));
        assert!(glob_matches("docs/retired/**", "docs/retired/old.md"));
        assert!(glob_matches("docs/retired/**", "docs/retired/a/b/c.md"));
        assert!(!glob_matches("docs/retired/**", "docs/retired2/old.md"));
        assert!(glob_matches("services/*/**", "services/auth/main.py"));
        assert!(glob_matches("services/*/**", "services/auth/sub/mod.py"));
        assert!(!glob_matches("services/*/**", "services/main.py"));
        assert!(glob_matches("**/*.py", "root.py"));
        assert!(glob_matches("**/*.py", "a/b/c.py"));
        assert!(glob_matches("file_[0-9].txt", "file_7.txt"));
        assert!(!glob_matches("file_[0-9].txt", "file_a.txt"));
    }

    #[test]
    fn markdown_parser_handles_fences_slugs_and_section_nums() {
        let md = "\
# 1. Overview
Intro text.
```python
# not a heading
```
## §1.1 Design Goals
Details here.
## 1.2 Architecture & Flow
More text.
### Sub-detail
Deep text.
";
        let secs = parse_markdown_sections("docs/guide.md", md, 80, false);
        assert_eq!(secs.len(), 4);
        assert_eq!(secs[0].section_num.as_deref(), Some("1"));
        assert_eq!(secs[0].start_line, 1);
        assert_eq!(secs[0].end_line, 11);
        assert_eq!(secs[1].section_num.as_deref(), Some("1.1"));
        assert_eq!(secs[1].start_line, 6);
        assert_eq!(secs[1].end_line, 7);
        assert_eq!(secs[2].section_num.as_deref(), Some("1.2"));
        assert_eq!(secs[2].slug, "12-architecture-flow");
        assert_eq!(secs[2].start_line, 8);
        assert_eq!(secs[2].end_line, 11);
        assert_eq!(secs[3].heading, "Sub-detail");
        assert_eq!(secs[3].start_line, 10);
        assert_eq!(secs[3].end_line, 11);
    }

    #[test]
    fn citation_extraction_handles_comma_lists() {
        let src = "# covers: VR-101, VR-102\n# verifies: AIRA-55\n";
        let (covers, verifies) = extract_citations_from_text(src, "a.py", &IntelConfig::default());
        assert_eq!(covers.len(), 2);
        assert_eq!(covers[0].ledger_id, "VR-101");
        assert_eq!(covers[1].ledger_id, "VR-102");
        assert_eq!(verifies.len(), 1);
        assert_eq!(verifies[0].ledger_id, "AIRA-55");
    }

    #[test]
    fn subprocess_helper_sets_safe_git_and_python_env_defaults() {
        let argv = vec![
            "sh".to_string(),
            "-c".to_string(),
            r#"printf '%s,%s,%s' "$GIT_OPTIONAL_LOCKS" "$GIT_TERMINAL_PROMPT" "$PYTHONDONTWRITEBYTECODE""#.to_string(),
        ];
        let out = run_command_with_timeout(&argv, Path::new("."), None, 2_000).expect("run sh");
        assert!(!out.timed_out);
        assert_eq!(out.status_code, Some(0));
        assert_eq!(String::from_utf8_lossy(&out.stdout), "0,0,1");
    }
}
