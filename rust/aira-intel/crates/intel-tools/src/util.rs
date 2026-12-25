//! Shared helpers: config loading, git queries, secret-redacted slicing,
//! citation scanning, and timeout-bounded subprocesses.

use std::collections::BTreeSet;
use std::ffi::OsStr;
use std::io::{Read, Write};
use std::path::{Component, Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::LazyLock;
use std::thread;
use std::time::{Duration, Instant};

use intel_proto::{
    codes, glob_matches, AiraConfigSubset, CitationSite, CommitRecord, DocsConfig, IndexState,
    IndexStatus, IntelConfig, RedactionResult, SourceSlice, TestCoverageKind, UnitGlob,
    DEFAULT_DOC_WEIGHT,
};
use intel_store::{IndexStore, StoreError, WorktreeScope};
use regex::Regex;

use crate::ToolError;

static CONFINE_CHK_SEQ: AtomicU64 = AtomicU64::new(1);

static PEM_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----|-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----(?:(?:\r?\n(?:Proc-Type|DEK-Info):[^\r\n]*)+(?:\r?\n[ \t]*)?)?(?:\r?\n[ \t]*[A-Za-z0-9+/=]{8,})*",
    )
    .expect("valid PEM secret regex")
});

static TOKEN_PREFIX_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"\b(?:(?:AKIA|ASIA)[0-9A-Z]{16}|gh[pousr]_[A-Za-z0-9_]{16,}|github_pat_[A-Za-z0-9_]{16,}|sk-ant-[A-Za-z0-9_-]{16,}|sk-[A-Za-z0-9_-]{16,}|xox[baprs]-[A-Za-z0-9-]{10,})\b",
    )
    .expect("valid token prefix secret regex")
});

static BASIC_AUTH_URL_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"(https?://)([^:\s/@]+:[^@\s/]+)@").expect("valid basic auth URL regex")
});

static BEARER_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"(?i)(\bBearer[ \t]+)([A-Za-z0-9._~+/=-]{8,})").expect("valid bearer secret regex")
});

static UPPER_ENV_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r#"(\b(?:AWS_SECRET_ACCESS_KEY|[A-Z][A-Z0-9_]*(?:_SECRET|_TOKEN|_PASSWORD|_PASSWD|_API_KEY|_ACCESS_KEY|_PRIVATE_KEY|SECRET_|PASSWORD_|PASSWD_)[A-Z0-9_]*)[ \t]*=[ \t]*)(?:'([^'\r\n]{8,})'|"([^"\r\n]{8,})"|([A-Za-z0-9._~+/][A-Za-z0-9._~+/=@%-]{7,}))"#,
    )
    .expect("valid upper env secret regex")
});

static NAMED_CRED_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r#"(?i)(\b(?:aws_secret_access_key|api[_-]?key|secret(?:[_-]?key)?|access[_-]?key|private[_-]?key|client[_-]?secret|(?:auth|access|refresh|session|api|bot|github|gitlab|slack|npm|pypi)[_-]?token|password|passwd)\b[ \t]*([:=])[ \t]*)(?:'([^'\r\n]{8,})'|"([^"\r\n]{8,})"|([A-Za-z0-9._~+/][A-Za-z0-9._~+/=@%-]{7,}))"#,
    )
    .expect("valid named cred secret regex")
});

fn is_non_secret_token_count_var(key: &str) -> bool {
    key.ends_with("_TOKENS")
        || key.ends_with("_TOKEN_BUDGET")
        || key.ends_with("_TOKEN_LIMIT")
        || key.ends_with("_TOKEN_COUNT")
}

/// Expanded secret redaction covering `AWS_SECRET_ACCESS_KEY` (and `UPPER_SNAKE_CASE`
/// secret/token/password env assignments), named credential assignments,
/// `AKIA[0-9A-Z]{16}`, `ghp_`/`github_pat_`, `sk-`, `Bearer `, basic-auth URLs,
/// and full or truncated PEM private key blocks without corrupting code identifiers.
pub fn redact_tool_secrets(text: &str) -> RedactionResult {
    let mut current = text.to_string();
    let mut count = 0usize;

    let pem_matches = PEM_SECRET_RE.find_iter(&current).count();
    if pem_matches > 0 {
        count += pem_matches;
        current = PEM_SECRET_RE
            .replace_all(&current, "[REDACTED]")
            .into_owned();
    }

    let tok_matches = TOKEN_PREFIX_SECRET_RE.find_iter(&current).count();
    if tok_matches > 0 {
        count += tok_matches;
        current = TOKEN_PREFIX_SECRET_RE
            .replace_all(&current, "[REDACTED]")
            .into_owned();
    }

    {
        let mut url_hits = 0usize;
        let replaced = BASIC_AUTH_URL_RE
            .replace_all(&current, |caps: &regex::Captures<'_>| {
                let prefix = &caps[1];
                let creds = &caps[2];
                if creds.starts_with("[REDACTED]") {
                    caps[0].to_string()
                } else {
                    url_hits += 1;
                    format!("{prefix}[REDACTED]@")
                }
            })
            .into_owned();
        if url_hits > 0 {
            count += url_hits;
            current = replaced;
        }
    }

    {
        let mut bearer_hits = 0usize;
        let replaced = BEARER_SECRET_RE
            .replace_all(&current, |caps: &regex::Captures<'_>| {
                let prefix = &caps[1];
                let tok = &caps[2];
                let looks_like_token =
                    tok.len() >= 20 || tok.bytes().any(|b| !b.is_ascii_alphabetic());
                if tok.starts_with("[REDACTED]") || !looks_like_token {
                    caps[0].to_string()
                } else {
                    bearer_hits += 1;
                    format!("{prefix}[REDACTED]")
                }
            })
            .into_owned();
        if bearer_hits > 0 {
            count += bearer_hits;
            current = replaced;
        }
    }

    {
        let snap = current.clone();
        let snap_bytes = snap.as_bytes();
        let mut upper_hits = 0usize;
        let replaced = UPPER_ENV_SECRET_RE
            .replace_all(&snap, |caps: &regex::Captures<'_>| {
                let full = caps.get(0).expect("full match");
                let prefix = &caps[1];
                let key = prefix.split('=').next().unwrap_or("").trim();
                if is_non_secret_token_count_var(key) {
                    return full.as_str().to_string();
                }
                let eq_rel = prefix.find('=').unwrap_or(0);
                let eq_abs = full.start() + eq_rel;
                if snap_bytes.get(eq_abs + 1) == Some(&b'=') {
                    return full.as_str().to_string();
                }
                let (val, quote) = if let Some(m) = caps.get(2) {
                    (m.as_str(), "'")
                } else if let Some(m) = caps.get(3) {
                    (m.as_str(), "\"")
                } else if let Some(m) = caps.get(4) {
                    (m.as_str(), "")
                } else {
                    return full.as_str().to_string();
                };
                if val.starts_with("[REDACTED]") || val == "REDACTED" {
                    return full.as_str().to_string();
                }
                if quote.is_empty() {
                    let next_b = snap_bytes.get(full.end()).copied();
                    if matches!(next_b, Some(b'(' | b'<' | b':' | b'[')) || val.contains("::") {
                        return full.as_str().to_string();
                    }
                }
                upper_hits += 1;
                format!("{prefix}{quote}[REDACTED]{quote}")
            })
            .into_owned();
        if upper_hits > 0 {
            count += upper_hits;
            current = replaced;
        }
    }

    {
        let snap = current.clone();
        let snap_bytes = snap.as_bytes();
        let mut cred_hits = 0usize;
        let replaced = NAMED_CRED_SECRET_RE
            .replace_all(&snap, |caps: &regex::Captures<'_>| {
                let full = caps.get(0).expect("full match");
                let prefix = &caps[1];
                let sep_m = caps.get(2).expect("sep match");
                let before_sep = sep_m
                    .start()
                    .checked_sub(1)
                    .and_then(|i| snap_bytes.get(i).copied());
                let after_sep = snap_bytes.get(sep_m.end()).copied();
                if matches!(before_sep, Some(b':' | b'!' | b'=' | b'<' | b'>'))
                    || matches!(after_sep, Some(b':' | b'='))
                {
                    return full.as_str().to_string();
                }
                let (val, quote) = if let Some(m) = caps.get(3) {
                    (m.as_str(), "'")
                } else if let Some(m) = caps.get(4) {
                    (m.as_str(), "\"")
                } else if let Some(m) = caps.get(5) {
                    (m.as_str(), "")
                } else {
                    return full.as_str().to_string();
                };
                if val.starts_with("[REDACTED]") || val == "REDACTED" {
                    return full.as_str().to_string();
                }
                if quote.is_empty() {
                    let next_b = snap_bytes.get(full.end()).copied();
                    if matches!(next_b, Some(b'(' | b'<' | b':' | b'[')) || val.contains("::") {
                        return full.as_str().to_string();
                    }
                    if sep_m.as_str() == ":"
                        && val.as_bytes()[0].is_ascii_uppercase()
                        && val.bytes().all(|b| b.is_ascii_alphabetic())
                    {
                        return full.as_str().to_string();
                    }
                }
                cred_hits += 1;
                format!("{prefix}{quote}[REDACTED]{quote}")
            })
            .into_owned();
        if cred_hits > 0 {
            count += cred_hits;
            current = replaced;
        }
    }

    RedactionResult {
        text: current,
        redacted: count > 0,
        count,
    }
}

pub fn redact_tool_secrets_str(text: &str) -> String {
    redact_tool_secrets(text).text
}

/// Returns `true` if `path` names a secret/credential/private-key file that
/// must NEVER be opened or sliced (`.env`, `.env.*`, `*.pem`, `*.key`,
/// `id_rsa*`, `id_ed25519*`).
pub fn is_denied_secret_path(path: &Path) -> bool {
    for comp in path.components() {
        let Component::Normal(os_name) = comp else {
            continue;
        };
        let lower = os_name.to_string_lossy().to_ascii_lowercase();
        if lower == ".env"
            || lower.starts_with(".env.")
            || lower.ends_with(".pem")
            || lower.ends_with(".key")
            || lower.starts_with("id_rsa")
            || lower.starts_with("id_ed25519")
        {
            return true;
        }
    }
    false
}

/// Normalize a file path to a forward-slash relative path within `worktree_dir`.
///
/// - For absolute paths inside `worktree_dir` (matching raw, lexically cleaned, or
///   canonicalized `worktree_dir`), returns the cleaned relative path.
/// - For absolute paths OUTSIDE `worktree_dir`, preserves the leading `/` intact
///   so [`resolve_worktree_path`] rejects them with `E_ARGUMENT_INVALID`.
/// - For relative paths, collapses `.` and internal `..` while preserving leading
///   `..` at depth 0 so parent-directory escapes are still rejected.
pub fn normalize_rel_path(worktree_dir: &Path, raw: &str) -> String {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return String::new();
    }
    let candidate = Path::new(trimmed);
    if candidate.is_absolute() {
        let Some(clean_cand) = lexical_clean_abs(candidate) else {
            return trimmed.to_string();
        };
        let stripped = clean_cand
            .strip_prefix(worktree_dir)
            .ok()
            .map(Path::to_path_buf)
            .or_else(|| {
                lexical_clean_abs(worktree_dir)
                    .and_then(|wt| clean_cand.strip_prefix(&wt).ok().map(Path::to_path_buf))
            })
            .or_else(|| {
                std::fs::canonicalize(worktree_dir)
                    .ok()
                    .and_then(|wt| clean_cand.strip_prefix(&wt).ok().map(Path::to_path_buf))
            });
        if let Some(rel_sub) = stripped {
            return rel_sub
                .to_string_lossy()
                .replace('\\', "/")
                .trim_start_matches('/')
                .to_string();
        }
        return clean_cand.to_string_lossy().into_owned();
    }

    let normalized_slashes = trimmed.replace('\\', "/");
    let mut leading_parents = 0usize;
    let mut parts: Vec<&str> = Vec::new();
    for seg in normalized_slashes.split('/') {
        match seg {
            "" | "." => {}
            ".." => {
                if parts.pop().is_none() {
                    leading_parents += 1;
                }
            }
            normal => parts.push(normal),
        }
    }
    let mut out = vec![".."; leading_parents];
    out.extend(parts);
    out.join("/")
}

/// Returns `true` if `qualified_name` equals `sym_part` or ends with `sym_part`
/// immediately after a `::` or `.` qualifier separator.
pub fn qualified_name_matches_suffix(qualified_name: &str, sym_part: &str) -> bool {
    if qualified_name == sym_part {
        return true;
    }
    let Some(prefix) = qualified_name.strip_suffix(sym_part) else {
        return false;
    };
    prefix.ends_with("::") || prefix.ends_with('.')
}

fn lexical_clean_abs(p: &Path) -> Option<PathBuf> {
    let mut out = PathBuf::new();
    let mut depth = 0usize;
    for comp in p.components() {
        match comp {
            Component::Prefix(pref) => out.push(pref.as_os_str()),
            Component::RootDir => out.push(comp.as_os_str()),
            Component::CurDir => {}
            Component::Normal(part) => {
                out.push(part);
                depth += 1;
            }
            Component::ParentDir => {
                if depth == 0 {
                    return None;
                }
                out.pop();
                depth -= 1;
            }
        }
    }
    Some(out)
}

/// Resolve a path inside `worktree_dir`, canonicalizing symlinks, rejecting
/// parent-directory or symlink escapes outside `worktree_dir`, and refusing
/// `.env*` / private-key files.
pub fn resolve_worktree_path(worktree_dir: &Path, rel_or_abs: &str) -> Result<PathBuf, ToolError> {
    let trimmed = rel_or_abs.trim();
    if trimmed.is_empty() || trimmed.contains('\0') {
        return Err(ToolError::InvalidArgument(
            "path must not be empty or contain NUL bytes".to_string(),
        ));
    }
    let candidate = Path::new(trimmed);
    if is_denied_secret_path(candidate) {
        return Err(ToolError::InvalidArgument(format!(
            "refusing to read sensitive secret/key file {rel_or_abs:?}"
        )));
    }

    let wt_canon = std::fs::canonicalize(worktree_dir).ok();

    let joined = if candidate.is_absolute() {
        let Some(clean_cand) = lexical_clean_abs(candidate) else {
            return Err(ToolError::InvalidArgument(format!(
                "path {rel_or_abs:?} escapes root via parent-directory traversal"
            )));
        };
        if is_denied_secret_path(&clean_cand) {
            return Err(ToolError::InvalidArgument(format!(
                "refusing to read sensitive secret/key file {rel_or_abs:?}"
            )));
        }
        let wt_lex = lexical_clean_abs(worktree_dir);
        let in_wt = clean_cand.starts_with(worktree_dir)
            || wt_lex.as_ref().is_some_and(|wt| clean_cand.starts_with(wt))
            || wt_canon
                .as_ref()
                .is_some_and(|wt| clean_cand.starts_with(wt));
        if !in_wt {
            return Err(ToolError::InvalidArgument(format!(
                "path {rel_or_abs:?} is outside worktree {}",
                worktree_dir.display()
            )));
        }
        clean_cand
    } else {
        let mut clean = PathBuf::new();
        for comp in candidate.components() {
            match comp {
                Component::CurDir => {}
                Component::Normal(part) => clean.push(part),
                Component::ParentDir => {
                    if let Some(ref wt_root) = wt_canon {
                        let mid = wt_root.join(&clean);
                        if mid
                            .symlink_metadata()
                            .is_ok_and(|m| m.file_type().is_symlink())
                        {
                            let canon_mid = std::fs::canonicalize(&mid).map_err(|_| {
                                ToolError::InvalidArgument(format!(
                                    "symlink {rel_or_abs:?} cannot be resolved inside worktree"
                                ))
                            })?;
                            if !canon_mid.starts_with(wt_root) {
                                return Err(ToolError::InvalidArgument(format!(
                                    "path {rel_or_abs:?} escapes worktree via symlink"
                                )));
                            }
                        }
                    }
                    if !clean.pop() {
                        return Err(ToolError::InvalidArgument(format!(
                            "path {rel_or_abs:?} escapes worktree"
                        )));
                    }
                }
                Component::RootDir | Component::Prefix(_) => {}
            }
        }
        if is_denied_secret_path(&clean) {
            return Err(ToolError::InvalidArgument(format!(
                "refusing to read sensitive secret/key file {rel_or_abs:?}"
            )));
        }
        match wt_canon {
            Some(ref wt) => wt.join(clean),
            None => worktree_dir.join(clean),
        }
    };

    if let Some(ref wt_root) = wt_canon {
        if let Ok(meta) = joined.symlink_metadata() {
            let canon = std::fs::canonicalize(&joined).map_err(|_| {
                if meta.file_type().is_symlink() {
                    ToolError::InvalidArgument(format!(
                        "symlink {rel_or_abs:?} cannot be resolved inside worktree"
                    ))
                } else {
                    ToolError::NotFound(rel_or_abs.to_string())
                }
            })?;
            if !canon.starts_with(wt_root) {
                return Err(ToolError::InvalidArgument(format!(
                    "path {rel_or_abs:?} escapes worktree via symlink"
                )));
            }
            if is_denied_secret_path(&canon) {
                return Err(ToolError::InvalidArgument(format!(
                    "refusing to read sensitive secret/key file {rel_or_abs:?}"
                )));
            }
            return Ok(canon);
        }

        // Leaf does not exist on disk yet: verify deepest existing ancestor stays inside `wt_root`.
        let mut anc = joined.parent();
        while let Some(cur) = anc {
            if cur.symlink_metadata().is_ok() {
                let canon_anc = std::fs::canonicalize(cur).map_err(|_| {
                    ToolError::InvalidArgument(format!(
                        "ancestor of {rel_or_abs:?} cannot be resolved inside worktree"
                    ))
                })?;
                if !canon_anc.starts_with(wt_root) {
                    return Err(ToolError::InvalidArgument(format!(
                        "path {rel_or_abs:?} escapes worktree via symlinked directory"
                    )));
                }
                if is_denied_secret_path(&canon_anc) {
                    return Err(ToolError::InvalidArgument(format!(
                        "refusing to read sensitive secret/key file {rel_or_abs:?}"
                    )));
                }
                break;
            }
            anc = cur.parent();
        }
    }

    Ok(joined)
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

/// Classify a file path using configured `intel.unit_globs`.
pub fn classify_unit(path: &str, unit_globs: &[UnitGlob]) -> Option<String> {
    unit_globs
        .iter()
        .find(|u| glob_matches(&u.glob, path))
        .map(|u| u.kind.clone())
}

/// Extract the unit directory prefix for a path that matched `glob`.
pub fn unit_prefix_from_glob(path: &str, glob: &str) -> String {
    let norm = intel_proto::normalize_rel_path(path);
    let norm_glob = intel_proto::normalize_rel_path(glob);
    let glob_parts: Vec<&str> = norm_glob.split('/').filter(|s| !s.is_empty()).collect();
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
    if path_parts.len() > 1 {
        path_parts[0].to_string()
    } else {
        ".".to_string()
    }
}

/// Determine architectural package/unit key for `same_pkg` vs `cross_tree` grouping.
pub fn package_group_key(path: &str, unit_globs: &[UnitGlob]) -> String {
    let norm = intel_proto::normalize_rel_path(path);
    for u in unit_globs {
        if glob_matches(&u.glob, &norm) {
            return unit_prefix_from_glob(&norm, &u.glob);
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
/// enforcing worktree boundary & secret-file deny first and running deterministic secret redaction.
pub fn read_redacted_slice(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    rel_path: &str,
    start_line: u32,
    end_line: u32,
    symbol: Option<String>,
) -> Result<SourceSlice, ToolError> {
    let wt_dir = Path::new(&scope.worktree_dir);
    let _validated = resolve_worktree_path(wt_dir, rel_path)?;
    let mut slice = match store.read_worktree_lines(scope, rel_path, start_line, end_line) {
        Ok(s) => s,
        Err(StoreError::NotFound(_)) => read_disk_lines(wt_dir, rel_path, start_line, end_line)?,
        Err(e) => return Err(ToolError::Store(e)),
    };
    let red = redact_tool_secrets(&slice.content);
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
    let red = redact_tool_secrets(&sliced);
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

/// Search `path_os` (e.g. `PATH`) for an executable file named `bin_name`.
pub fn find_executable_in_path(bin_name: &str, path_os: Option<&OsStr>) -> Option<PathBuf> {
    let paths = path_os?;
    for dir in std::env::split_paths(paths) {
        if dir.as_os_str().is_empty() {
            continue;
        }
        let cand = dir.join(bin_name);
        let Ok(meta) = std::fs::metadata(&cand) else {
            continue;
        };
        if !meta.is_file() {
            continue;
        }
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            if meta.permissions().mode() & 0o111 == 0 {
                continue;
            }
        }
        return Some(cand);
    }
    None
}

/// Find `aira` executable on the current process `PATH`.
pub fn find_aira_on_path() -> Option<PathBuf> {
    find_executable_in_path("aira", std::env::var_os("PATH").as_deref())
}

/// Returns `true` when repo checkers should be isolated inside `aira confine`
/// (i.e. `AIRA_INTEL_NO_CONFINE` is unset/falsy and we are not already nested
/// inside an outer `AIRA_CONFINE_SCOPE_ID` scope per AIRA-187).
pub fn should_confine_checker(
    no_confine_env: Option<&str>,
    parent_scope_env: Option<&str>,
) -> bool {
    if let Some(v) = no_confine_env.map(str::trim).filter(|s| !s.is_empty()) {
        if !matches!(v, "0" | "false" | "FALSE" | "off" | "OFF") {
            return false;
        }
    }
    if parent_scope_env
        .map(str::trim)
        .is_some_and(|s| !s.is_empty())
    {
        return false;
    }
    true
}

/// Wraps `full_argv` in `aira confine --name intel-chk-<short> --memory-reserve 1024M -- <argv...>`
/// when eligible, returning `(effective_argv, Option<(aira_bin, confine_job_name)>)`.
pub fn wrap_checker_argv_with_confine(
    checker_name: &str,
    full_argv: &[String],
    aira_bin: Option<&Path>,
    no_confine_env: Option<&str>,
    parent_scope_env: Option<&str>,
) -> (Vec<String>, Option<(PathBuf, String)>) {
    if !should_confine_checker(no_confine_env, parent_scope_env) {
        return (full_argv.to_vec(), None);
    }
    let Some(bin) = aira_bin else {
        return (full_argv.to_vec(), None);
    };

    let short: String = checker_name
        .chars()
        .map(|c| {
            if c.is_ascii_alphanumeric() {
                c.to_ascii_lowercase()
            } else {
                '-'
            }
        })
        .collect::<String>()
        .trim_matches('-')
        .chars()
        .take(12)
        .collect();
    let label = if short.is_empty() { "chk" } else { &short };
    let seq = CONFINE_CHK_SEQ.fetch_add(1, Ordering::Relaxed);
    let job_name = format!("intel-chk-{label}-{}-{seq}", std::process::id());

    let mut wrapped = Vec::with_capacity(full_argv.len() + 7);
    wrapped.push(bin.to_string_lossy().into_owned());
    wrapped.push("confine".to_string());
    wrapped.push("--name".to_string());
    wrapped.push(job_name.clone());
    wrapped.push("--memory-reserve".to_string());
    wrapped.push("1024M".to_string());
    wrapped.push("--".to_string());
    wrapped.extend(full_argv.iter().cloned());

    (wrapped, Some((bin.to_path_buf(), job_name)))
}

/// Strips column-0 `confine: ` status/trailer lines emitted by `aira confine` on `stderr`
/// so stderr-emitting checkers (`go vet`) parse cleanly without eating indented code snippets.
pub fn strip_confine_stderr_lines(stderr: &str) -> String {
    stderr
        .lines()
        .filter(|l| !l.starts_with("confine: "))
        .collect::<Vec<_>>()
        .join("\n")
}

/// Run an external command with optional stdin bytes and a strict wall-clock timeout.
/// Spawns the child in its own Unix process group and kills the whole process group on timeout.
pub fn run_command_with_timeout(
    argv: &[String],
    cwd: &Path,
    stdin_bytes: Option<&[u8]>,
    timeout_ms: u64,
) -> Result<CommandOutput, std::io::Error> {
    run_command_with_timeout_and_confine(argv, cwd, stdin_bytes, timeout_ms, None)
}

/// Like [`run_command_with_timeout`], additionally invoking `<aira_bin> confine --kill <job_name>`
/// on timeout when the command was wrapped in `aira confine`.
pub fn run_command_with_timeout_and_confine(
    argv: &[String],
    cwd: &Path,
    stdin_bytes: Option<&[u8]>,
    timeout_ms: u64,
    confine_kill_target: Option<(&Path, &str)>,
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
    #[cfg(unix)]
    {
        use std::os::unix::process::CommandExt;
        cmd.process_group(0);
    }

    let mut child = cmd.spawn()?;
    let child_pid = child.id();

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
                    if let Some((aira_bin, job_name)) = confine_kill_target {
                        best_effort_confine_kill(aira_bin, job_name);
                    }
                    kill_process_group_and_child(&mut child, child_pid);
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

fn best_effort_confine_kill(aira_bin: &Path, job_name: &str) {
    let Ok(mut killer) = Command::new(aira_bin)
        .args(["confine", "--kill", job_name])
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
    else {
        return;
    };
    let kill_deadline = Instant::now() + Duration::from_millis(1_500);
    loop {
        match killer.try_wait() {
            Ok(Some(_)) => break,
            Ok(None) if Instant::now() < kill_deadline => {
                thread::sleep(Duration::from_millis(10));
            }
            _ => {
                let _ = killer.kill();
                let _ = killer.wait();
                break;
            }
        }
    }
}

fn kill_process_group_and_child(child: &mut std::process::Child, child_pid: u32) {
    #[cfg(unix)]
    {
        extern "C" {
            fn kill(pid: std::ffi::c_int, sig: std::ffi::c_int) -> std::ffi::c_int;
        }
        if let Ok(pgid) = std::ffi::c_int::try_from(child_pid) {
            if pgid > 0 {
                // Child was spawned with `process_group(0)`, so its PGID equals its PID.
                unsafe {
                    let _ = kill(-pgid, 9);
                }
            }
        }
    }
    let _ = child.kill();
    let _ = child.wait();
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
/// Verifies `git cat-file -t` is `"blob"` so directory (`tree`) paths never falsely resolve as files.
pub fn git_blob_sha(worktree_dir: &Path, git_ref: &str, rel_path: &str) -> Option<String> {
    let spec = format!("{git_ref}:{rel_path}");
    if run_git(worktree_dir, &["cat-file", "-t", &spec])?.trim() != "blob" {
        return None;
    }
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

    #[test]
    fn process_group_timeout_kills_grandchild_holding_pipes() {
        // Without `process_group(0)` + `kill(-pgid, 9)`, `sleep 30 &` keeps stdout open
        // and `stdout_handle.join()` hangs for 30s!
        let argv = vec![
            "sh".to_string(),
            "-c".to_string(),
            "sleep 30 &\nwait".to_string(),
        ];
        let start = Instant::now();
        let out = run_command_with_timeout(&argv, Path::new("."), None, 120).expect("timeout run");
        assert!(out.timed_out);
        assert!(
            start.elapsed() < Duration::from_secs(3),
            "process group kill must not wait for background grandchild: {:?}",
            start.elapsed()
        );
    }
}
