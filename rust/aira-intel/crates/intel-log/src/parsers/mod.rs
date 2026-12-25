//! Built-in deterministic failure-log parsers and shared path/frame utilities.

pub mod cargo;
pub mod generic;
pub mod go_test;
pub mod lint_imports;
pub mod pyright;
pub mod pytest;
pub mod ruff;
pub mod traceability;

use std::path::Path;

/// Unclustered failure emitted by any built-in parser or repo plugin.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RawFailure {
    /// Optional stable ID supplied by a plugin.
    pub id_hint: Option<String>,
    /// Tool name that extracted this failure (e.g. `"pytest"`, `"ruff"`).
    pub tool: String,
    /// Concise human-readable failure summary.
    pub summary: String,
    /// Optional explicit deduplication key; when `None`, derived automatically.
    pub fingerprint_hint: Option<String>,
    /// Primary location (failing test file or diagnostic file), relative to worktree when in-repo.
    pub file: Option<String>,
    pub line: Option<u32>,
    /// Deepest in-repo production callee file/line when distinct from `file`/`line`.
    pub callee_file: Option<String>,
    pub callee_line: Option<u32>,
    /// Optional rule code or doc reference.
    pub rule_doc: Option<String>,
    /// Minimal command to rerun just this failure.
    pub rerun_cmd: Option<String>,
    /// Bounded raw log excerpt around this failure.
    pub raw_excerpt: Option<String>,
}

/// Output of running built-in parsers across a log text.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ParsedLog {
    pub tools: Vec<String>,
    pub failures: Vec<RawFailure>,
    pub warnings: Vec<String>,
}

type ParserFn = fn(&str, &str) -> Vec<RawFailure>;
pub type FrameLoc = (String, u32);

/// Runs all specialized deterministic parsers AND generic Python/Rust/Go
/// traceback matchers against `content`, merging non-duplicate generic failures
/// so linter warnings/errors never hide uncaught tracebacks or panics.
pub fn parse_log_content(content: &str, worktree_dir: &str) -> ParsedLog {
    let mut combined = ParsedLog::default();

    let specialized: [(&str, ParserFn); 7] = [
        ("pytest", pytest::parse),
        ("ruff", ruff::parse),
        ("pyright", pyright::parse),
        ("cargo", cargo::parse),
        ("go_test", go_test::parse),
        ("lint_imports", lint_imports::parse),
        ("traceability", traceability::parse),
    ];

    for (name, parser_fn) in specialized {
        let found = parser_fn(content, worktree_dir);
        if !found.is_empty() {
            if !combined.tools.iter().any(|t| t == name) {
                combined.tools.push(name.to_string());
            }
            combined.failures.extend(found);
        }
    }

    let existing_count = combined.failures.len();
    for (fallback_tool, found) in generic::parse_all(content, worktree_dir) {
        let mut added_for_tool = false;
        for cand in found {
            if !is_covered_by_specialized(&cand, &combined.failures[..existing_count]) {
                combined.failures.push(cand);
                added_for_tool = true;
            }
        }
        if added_for_tool && !combined.tools.iter().any(|t| t == &fallback_tool) {
            combined.tools.push(fallback_tool);
        }
    }

    combined
}

fn is_covered_by_specialized(cand: &RawFailure, specialized: &[RawFailure]) -> bool {
    if specialized.is_empty() {
        return false;
    }
    let cand_locs: Vec<(&str, Option<u32>)> = [
        cand.file.as_deref().map(|f| (f, cand.line)),
        cand.callee_file.as_deref().map(|f| (f, cand.callee_line)),
    ]
    .into_iter()
    .flatten()
    .collect();

    for spec in specialized {
        for (cf, cl) in &cand_locs {
            if (spec.file.as_deref() == Some(*cf) && (cl.is_none() || spec.line == *cl))
                || (spec.callee_file.as_deref() == Some(*cf)
                    && (cl.is_none() || spec.callee_line == *cl))
            {
                return true;
            }
        }
        // Also avoid duplicating a pytest / cargo / go_test panic already parsed by its runner.
        let runner_matched = (cand.tool == "python-traceback" && spec.tool == "pytest")
            || (cand.tool == "rust-traceback" && spec.tool == "cargo")
            || (cand.tool == "go-traceback" && spec.tool == "go_test");
        let summary_matched = spec.summary.contains(&cand.summary)
            || spec
                .raw_excerpt
                .as_deref()
                .is_some_and(|ex| ex.contains(&cand.summary));
        if runner_matched && summary_matched {
            return true;
        }
    }
    false
}

/// Normalizes a file path extracted from logs to a clean POSIX worktree-relative path
/// when it lives inside `worktree_dir`, stripping leading `./` and backslashes.
pub fn normalize_repo_path(raw: &str, worktree_dir: &str) -> String {
    let trimmed = raw
        .trim()
        .trim_matches(|c| c == '"' || c == '\'' || c == '`');
    let posix = trimmed.replace('\\', "/");

    if !worktree_dir.trim().is_empty() {
        let wt_clean = worktree_dir.trim().replace('\\', "/");
        let wt_prefix = wt_clean.trim_end_matches('/');
        if let Some(rest) = posix.strip_prefix(wt_prefix) {
            if let Some(rel) = rest.strip_prefix('/') {
                return rel.trim_start_matches("./").to_string();
            }
        }
        // Also try canonical worktree prefix if symlinks are involved.
        if let Ok(canon_wt) = std::fs::canonicalize(worktree_dir) {
            let canon_str = canon_wt.to_string_lossy().replace('\\', "/");
            let canon_prefix = canon_str.trim_end_matches('/');
            if let Some(rest) = posix.strip_prefix(canon_prefix) {
                if let Some(rel) = rest.strip_prefix('/') {
                    return rel.trim_start_matches("./").to_string();
                }
            }
        }
    }

    posix.trim_start_matches("./").to_string()
}

/// Returns `true` if a normalized path appears to belong to the repository rather than
/// third-party libraries, stdlib, virtualenvs, or tool internals.
pub fn is_in_repo_path(path: &str, worktree_dir: &str) -> bool {
    let p = path.trim();
    if p.is_empty() || p.starts_with('<') {
        return false;
    }

    let lower = p.to_ascii_lowercase();
    for external_marker in [
        "/site-packages/",
        "/dist-packages/",
        "/.venv/",
        "/venv/",
        "/.tox/",
        "/_pytest/",
        "/pluggy/",
        "/usr/lib/",
        "/usr/local/lib/",
        "/usr/local/go/",
        "/opt/homebrew/",
        "/.cargo/registry/",
        "/.rustup/",
        "/rustc/",
        "/pkg/mod/",
        "go/pkg/mod/",
        "/node_modules/",
        "/testing/testing.go",
    ] {
        if lower.contains(external_marker) {
            return false;
        }
    }

    // Absolute path that did NOT strip to worktree-relative is external unless it exists inside worktree.
    if p.starts_with('/') {
        if !worktree_dir.trim().is_empty() {
            let wt = worktree_dir.trim_end_matches('/');
            if p.starts_with(wt) && p.as_bytes().get(wt.len()) == Some(&b'/') {
                return true;
            }
        }
        return false;
    }

    // Relative path: if worktree_dir is non-empty and exists, check if it's obviously a repo path.
    // Note: in unit tests with fixture logs, files may not exist on disk yet, so relative paths
    // without external markers are treated as in-repo.
    true
}

/// Returns `true` if the path looks like a test, fixture, or test helper file.
pub fn is_test_path(path: &str) -> bool {
    let lower = path.replace('\\', "/").to_ascii_lowercase();
    let file_name = Path::new(&lower)
        .file_name()
        .and_then(|s| s.to_str())
        .unwrap_or("");

    if file_name.starts_with("test_")
        || file_name.ends_with("_test.py")
        || file_name.ends_with("_test.go")
        || file_name.ends_with("_test.rs")
        || file_name.ends_with(".test.ts")
        || file_name.ends_with(".test.js")
        || file_name.ends_with(".spec.ts")
        || file_name.ends_with(".spec.js")
        || file_name == "conftest.py"
        || file_name == "tests.py"
    {
        return true;
    }

    lower.starts_with("tests/")
        || lower.starts_with("test/")
        || lower.contains("/tests/")
        || lower.contains("/test/")
        || lower.contains("/__tests__/")
}

/// Quotes a shell argument with single quotes only when it contains shell metacharacters.
pub fn shell_quote_if_needed(arg: &str) -> String {
    let safe = !arg.is_empty()
        && arg.chars().all(|c| {
            c.is_ascii_alphanumeric() || matches!(c, '_' | '-' | '.' | '/' | ':' | '^' | '$')
        });
    if safe {
        arg.to_string()
    } else {
        format!("'{}'", arg.replace('\'', r"'\''"))
    }
}

/// Clips a multiline excerpt cleanly to at most `max_lines` and `max_chars`.
pub fn clip_excerpt(text: &str, max_lines: usize, max_chars: usize) -> String {
    let joined: String = text.lines().take(max_lines).collect::<Vec<_>>().join("\n");
    if joined.chars().count() <= max_chars {
        joined
    } else {
        let mut out: String = joined.chars().take(max_chars.saturating_sub(1)).collect();
        out.push('…');
        out
    }
}

/// Splits ordered traceback frames `(file, line)` (outermost -> innermost) into
/// `(test_frame, deepest_prod_callee_frame)`.
pub fn split_test_and_callee_frames(
    frames: &[FrameLoc],
    worktree_dir: &str,
) -> (Option<FrameLoc>, Option<FrameLoc>) {
    let in_repo: Vec<(String, u32)> = frames
        .iter()
        .map(|(f, l)| (normalize_repo_path(f, worktree_dir), *l))
        .filter(|(f, _)| is_in_repo_path(f, worktree_dir))
        .collect();

    if in_repo.is_empty() {
        return (None, None);
    }

    let test_frame = in_repo.iter().rev().find(|(f, _)| is_test_path(f)).cloned();
    let prod_frame = in_repo
        .iter()
        .rev()
        .find(|(f, _)| !is_test_path(f))
        .cloned();

    match (test_frame, prod_frame) {
        (Some(t), Some(p)) => (Some(t), Some(p)),
        (Some(t), None) => (Some(t), None),
        (None, Some(p)) => {
            // No test file in stack: if multiple distinct in-repo frames exist,
            // outermost is caller and innermost is callee.
            let first = in_repo.first().cloned().unwrap();
            if first != p {
                (Some(first), Some(p))
            } else {
                (Some(p), None)
            }
        }
        (None, None) => (None, None),
    }
}
