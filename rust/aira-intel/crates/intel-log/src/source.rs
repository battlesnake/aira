//! Input resolution for `aira_diagnose`: single log file, gate run directory,
//! or `aira confine-log` job name, with bounded head+tail reading.

use std::collections::{BTreeMap, HashSet};
use std::env;
use std::fs::{self, File};
use std::io::{Read, Seek, SeekFrom};
use std::path::{Component, Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::LazyLock;
use std::time::{Duration, Instant};

pub use intel_proto::is_denied_secret_path;
use regex::Regex;
use serde::Deserialize;

use crate::LogError;

/// Default maximum bytes read from a single log file (512 KiB).
pub const DEFAULT_MAX_LOG_BYTES: usize = 512 * 1024;
/// Default head window when a log exceeds `DEFAULT_MAX_LOG_BYTES` (128 KiB).
pub const DEFAULT_HEAD_BYTES: usize = 128 * 1024;
/// Default tail window when a log exceeds `DEFAULT_MAX_LOG_BYTES` (384 KiB).
pub const DEFAULT_TAIL_BYTES: usize = 384 * 1024;

const MAX_DIR_SCAN_FILES: usize = 256;
const MAX_DIR_DEPTH: usize = 4;
const MAX_SELECTED_LOG_FILES: usize = 8;
const PROBE_WINDOW_BYTES: usize = 16 * 1024;
const DEFAULT_CLI_TIMEOUT_MS: u64 = 3_000;

static ANSI_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)")
        .expect("valid ANSI escape regex")
});

static FAILURE_SIGNAL_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"(?m)(?:^=+ FAILURES =+|^=+ ERRORS =+|^--- FAIL: |^FAIL\t|^FAILED |^error(?:\[E\d+\])?:|panicked at |Traceback \(most recent call last\):|AssertionError|BROKEN$|contracts? broken|WARNING: DATA RACE| - error: |\bmissing (?:covers|verifies)|dangling (?:covers|verifies)|Found [1-9]\d* error)",
    )
    .expect("valid failure signal regex")
});

/// A single bounded, ANSI-stripped log file loaded for parsing.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LoadedLogFile {
    pub path: PathBuf,
    pub display_path: String,
    pub content: String,
    pub raw_bytes: u64,
    pub truncated_middle: bool,
}

/// Resolved log input(s) ready for plugin or built-in parsing.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ResolvedSource {
    pub source_label: String,
    pub primary_path: PathBuf,
    pub files: Vec<LoadedLogFile>,
    pub warnings: Vec<String>,
    pub observed_exit_code: Option<i32>,
    /// Why `observed_exit_code` is absent, when that is known.
    pub unestablished: Option<String>,
    pub observed_terminated_by: Option<String>,
}

/// Strategy for resolving an `aira confine` job name / scope ID to log file path(s).
/// Injectable so tests never depend on `$HOME` or a live `aira` binary.
pub trait JobLogResolver: Send + Sync {
    fn resolve_job(&self, job_name: &str) -> Result<Vec<PathBuf>, LogError>;

    /// Optional exit metadata `(exit_code, terminated_by)` observed on a terminal confine record.
    fn resolve_job_meta(&self, _job_name: &str) -> (Option<i32>, Option<String>) {
        (None, None)
    }
}

/// Default `job_name` resolver: inspects AIRA's durable confine detach store
/// (`$XDG_STATE_HOME/aira/confine` or `$HOME/.local/state/aira/confine`) first,
/// then falls back to `aira confine-log` CLI lookup.
#[derive(Debug, Clone)]
pub struct SystemJobLogResolver {
    pub detach_dir: Option<PathBuf>,
    pub aira_bin: PathBuf,
    pub cli_timeout_ms: u64,
    pub enable_cli_fallback: bool,
}

impl Default for SystemJobLogResolver {
    fn default() -> Self {
        Self {
            detach_dir: default_confine_detach_dir(),
            aira_bin: PathBuf::from("aira"),
            cli_timeout_ms: DEFAULT_CLI_TIMEOUT_MS,
            enable_cli_fallback: true,
        }
    }
}

impl SystemJobLogResolver {
    /// Constructs a resolver pinned to a specific durable confine detach directory
    /// (useful for deterministic tests without CLI invocation).
    pub fn with_detach_dir(detach_dir: PathBuf) -> Self {
        Self {
            detach_dir: Some(detach_dir),
            aira_bin: PathBuf::from("aira"),
            cli_timeout_ms: DEFAULT_CLI_TIMEOUT_MS,
            enable_cli_fallback: false,
        }
    }

    /// Constructs a resolver backed by a custom CLI executable (e.g., mock script in tests).
    pub fn with_cli_only(aira_bin: PathBuf, timeout_ms: u64) -> Self {
        Self {
            detach_dir: None,
            aira_bin,
            cli_timeout_ms: timeout_ms,
            enable_cli_fallback: true,
        }
    }
}

impl JobLogResolver for SystemJobLogResolver {
    fn resolve_job(&self, job_name: &str) -> Result<Vec<PathBuf>, LogError> {
        let trimmed = job_name.trim();
        if trimmed.is_empty() {
            return Err(LogError::InvalidArgument(
                "job_name must not be empty".to_string(),
            ));
        }

        if let Some(ref detach_dir) = self.detach_dir {
            if let Some(paths) = resolve_in_detach_dir(detach_dir, trimmed)? {
                return Ok(paths);
            }
        }

        if self.enable_cli_fallback {
            if let Some(paths) =
                resolve_via_confine_cli(&self.aira_bin, trimmed, self.cli_timeout_ms)
            {
                return Ok(paths);
            }
        }

        Err(LogError::NotFound(format!(
            "no confine log found for job_name {trimmed:?}"
        )))
    }

    fn resolve_job_meta(&self, job_name: &str) -> (Option<i32>, Option<String>) {
        let trimmed = job_name.trim();
        if trimmed.is_empty() {
            return (None, None);
        }
        if let Some(ref detach_dir) = self.detach_dir {
            if let Some(rec) = find_detach_record(detach_dir, trimmed) {
                let term = rec
                    .status
                    .and_then(|s| s.terminated_by)
                    .map(|t| t.trim().to_string())
                    .filter(|t| !t.is_empty())
                    .or_else(|| {
                        if rec.exit.is_none() {
                            rec.error_code
                                .as_deref()
                                .map(str::trim)
                                .filter(|s| !s.is_empty())
                                .map(|ec| format!("never-ran:{ec}"))
                                .or_else(|| {
                                    rec.phase
                                        .as_deref()
                                        .map(str::trim)
                                        .filter(|p| !p.is_empty() && *p != "finished")
                                        .map(|p| format!("in-progress:{p}"))
                                })
                        } else {
                            None
                        }
                    });
                return (rec.exit, term);
            }
        }
        (None, None)
    }
}

/// Computes AIRA's standard confine detach record root (`<state_home>/aira/confine`).
pub fn default_confine_detach_dir() -> Option<PathBuf> {
    if let Ok(xdg) = env::var("XDG_STATE_HOME") {
        let trimmed = xdg.trim();
        if !trimmed.is_empty() {
            return Some(PathBuf::from(trimmed).join("aira").join("confine"));
        }
    }
    if let Ok(home) = env::var("HOME") {
        let trimmed = home.trim();
        if !trimmed.is_empty() {
            return Some(
                PathBuf::from(trimmed)
                    .join(".local")
                    .join("state")
                    .join("aira")
                    .join("confine"),
            );
        }
    }
    None
}

#[derive(Debug, Deserialize)]
struct ConfineDetachStatusSubset {
    #[serde(default)]
    terminated_by: Option<String>,
}

#[derive(Debug, Deserialize)]
struct ConfineDetachRecordSubset {
    #[serde(default)]
    scope_id: String,
    #[serde(default)]
    name: String,
    #[serde(default)]
    started_at: String,
    #[serde(default)]
    stdout_path: String,
    #[serde(default)]
    stderr_path: String,
    #[serde(default)]
    exit: Option<i32>,
    #[serde(default)]
    phase: Option<String>,
    #[serde(default)]
    error_code: Option<String>,
    #[serde(default)]
    status: Option<ConfineDetachStatusSubset>,
}

fn find_detach_record(detach_dir: &Path, job_name: &str) -> Option<ConfineDetachRecordSubset> {
    if !detach_dir.is_dir() {
        return None;
    }

    let mut exact_scope: Option<ConfineDetachRecordSubset> = None;
    let mut name_matches: Vec<ConfineDetachRecordSubset> = Vec::new();

    let entries = fs::read_dir(detach_dir).ok()?;

    for entry in entries.flatten() {
        let path = entry.path();
        if !path.is_dir() {
            continue;
        }
        let record_path = path.join("record.json");
        let Ok(raw) = fs::read_to_string(&record_path) else {
            continue;
        };
        let Ok(rec) = serde_json::from_str::<ConfineDetachRecordSubset>(&raw) else {
            continue;
        };
        if rec.scope_id == job_name {
            exact_scope = Some(rec);
            break;
        }
        if rec.name == job_name {
            name_matches.push(rec);
        }
    }

    exact_scope.or_else(|| {
        name_matches.sort_by(|a, b| {
            b.started_at
                .cmp(&a.started_at)
                .then_with(|| b.scope_id.cmp(&a.scope_id))
        });
        name_matches.into_iter().next()
    })
}

fn resolve_in_detach_dir(
    detach_dir: &Path,
    job_name: &str,
) -> Result<Option<Vec<PathBuf>>, LogError> {
    let Some(rec) = find_detach_record(detach_dir, job_name) else {
        return Ok(None);
    };

    let mut candidates = Vec::new();
    for raw_path in [&rec.stderr_path, &rec.stdout_path] {
        let trimmed = raw_path.trim();
        if !trimmed.is_empty() {
            let p = PathBuf::from(trimmed);
            if p.is_file() {
                candidates.push(p);
            }
        }
    }
    if candidates.is_empty() {
        return Err(LogError::NotFound(format!(
            "confine record for {job_name:?} has no readable stdout/stderr capture files"
        )));
    }
    Ok(Some(prioritize_log_paths(candidates)))
}

fn resolve_via_confine_cli(
    aira_bin: &Path,
    job_name: &str,
    timeout_ms: u64,
) -> Option<Vec<PathBuf>> {
    // 1. Try `aira confine-log --path <job_name>`
    if let Some(stdout) =
        run_short_command(aira_bin, &["confine-log", "--path", job_name], timeout_ms)
    {
        let paths: Vec<PathBuf> = stdout
            .lines()
            .map(str::trim)
            .filter(|l| !l.is_empty())
            .map(PathBuf::from)
            .filter(|p| p.exists())
            .collect();
        if !paths.is_empty() {
            return Some(prioritize_log_paths(paths));
        }
    }

    // 2. Fallback to `aira confine-log <job_name> --json` (+ `--stream err --json`)
    let mut found = Vec::new();
    for args in [
        vec![
            "confine-log",
            job_name,
            "--stream",
            "err",
            "--tail",
            "1",
            "--json",
        ],
        vec![
            "confine-log",
            job_name,
            "--stream",
            "out",
            "--tail",
            "1",
            "--json",
        ],
    ] {
        if let Some(stdout) = run_short_command(aira_bin, &args, timeout_ms) {
            if let Ok(val) = serde_json::from_str::<serde_json::Value>(&stdout) {
                let path_str = val
                    .get("data")
                    .and_then(|d| d.get("path"))
                    .and_then(|p| p.as_str())
                    .or_else(|| val.get("path").and_then(|p| p.as_str()));
                if let Some(p) = path_str.map(PathBuf::from).filter(|p| p.is_file()) {
                    if !found.contains(&p) {
                        found.push(p);
                    }
                }
            }
        }
    }

    if found.is_empty() {
        None
    } else {
        Some(prioritize_log_paths(found))
    }
}

fn run_short_command(bin: &Path, args: &[&str], timeout_ms: u64) -> Option<String> {
    let mut child = Command::new(bin)
        .args(args)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .env("PYTHONDONTWRITEBYTECODE", "1")
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn()
        .ok()?;

    let mut stdout_pipe = child.stdout.take()?;
    let reader = std::thread::spawn(move || {
        let mut buf = Vec::new();
        let _ = stdout_pipe.by_ref().take(64 * 1024).read_to_end(&mut buf);
        buf
    });

    let deadline = Instant::now() + Duration::from_millis(timeout_ms.max(50));
    loop {
        match child.try_wait() {
            Ok(Some(status)) => {
                let bytes = reader.join().ok()?;
                if !status.success() {
                    return None;
                }
                return Some(String::from_utf8_lossy(&bytes).into_owned());
            }
            Ok(None) => {
                if Instant::now() >= deadline {
                    let _ = child.kill();
                    let _ = child.wait();
                    drop(reader);
                    return None;
                }
                std::thread::sleep(Duration::from_millis(15));
            }
            Err(_) => {
                let _ = child.kill();
                let _ = child.wait();
                drop(reader);
                return None;
            }
        }
    }
}

/// Resolves either `log_path` (file or gate run directory) or `job_name` into bounded loaded logs.
pub fn resolve_source(
    log_path: Option<&str>,
    job_name: Option<&str>,
    worktree_dir: &str,
    resolver: &dyn JobLogResolver,
    max_bytes: usize,
) -> Result<ResolvedSource, LogError> {
    let clean_log_path = log_path.map(str::trim).filter(|s| !s.is_empty());
    let clean_job_name = job_name.map(str::trim).filter(|s| !s.is_empty());

    if clean_log_path.is_none() && clean_job_name.is_none() {
        return Err(LogError::InvalidArgument(
            "at least one of log_path or job_name must be provided".to_string(),
        ));
    }

    let head_bytes = (max_bytes / 4).clamp(1024, DEFAULT_HEAD_BYTES);
    let tail_bytes = max_bytes.saturating_sub(head_bytes).max(1024);

    if let Some(raw_path) = clean_log_path {
        let resolved = validate_and_resolve_log_path(raw_path, worktree_dir)?;

        if resolved.is_file() {
            let loaded = read_log_bounded(&resolved, max_bytes, head_bytes, tail_bytes)?;
            let mut warnings = Vec::new();
            if loaded.truncated_middle {
                warnings.push(format!(
                    "log {} ({} bytes) exceeded read cap ({} bytes); analyzed head+tail windows",
                    loaded.display_path, loaded.raw_bytes, max_bytes
                ));
            }
            return Ok(ResolvedSource {
                source_label: loaded.display_path.clone(),
                primary_path: resolved,
                files: vec![loaded],
                warnings,
                observed_exit_code: None,
                observed_terminated_by: None,
                unestablished: None,
            });
        }

        if resolved.is_dir() {
            return load_gate_directory(&resolved, max_bytes, head_bytes, tail_bytes);
        }

        return Err(LogError::NotFound(format!(
            "log_path is neither a file nor directory: {}",
            resolved.display()
        )));
    }

    let job = clean_job_name.expect("checked above");
    let resolved_paths = resolver.resolve_job(job)?;
    if resolved_paths.is_empty() {
        return Err(LogError::NotFound(format!(
            "job_name {job:?} resolved to no log files"
        )));
    }
    let (observed_exit_code, observed_terminated_by) = resolver.resolve_job_meta(job);

    let wt_trimmed = worktree_dir.trim();
    let wt_raw = (!wt_trimmed.is_empty()).then(|| Path::new(wt_trimmed));
    let wt_lex = wt_raw.and_then(lexical_clean_path);
    let wt_canon = wt_raw.and_then(|p| fs::canonicalize(p).ok());

    let mut files = Vec::new();
    let mut warnings = Vec::new();
    for p in resolved_paths.iter().take(MAX_SELECTED_LOG_FILES) {
        if is_denied_log_target_path(p, wt_raw, wt_lex.as_deref(), wt_canon.as_deref()) {
            continue;
        }
        if p.is_dir() {
            let dir_src = load_gate_directory(p, max_bytes, head_bytes, tail_bytes)?;
            warnings.extend(dir_src.warnings);
            files.extend(dir_src.files);
        } else if p.is_file() {
            let loaded = read_log_bounded(p, max_bytes, head_bytes, tail_bytes)?;
            if loaded.truncated_middle {
                warnings.push(format!(
                    "log {} ({} bytes) exceeded read cap ({} bytes); analyzed head+tail windows",
                    loaded.display_path, loaded.raw_bytes, max_bytes
                ));
            }
            files.push(loaded);
        }
    }

    if files.is_empty() {
        return Err(LogError::NotFound(format!(
            "job_name {job:?} resolved to no readable log files"
        )));
    }

    let primary_path = files[0].path.clone();
    Ok(ResolvedSource {
        source_label: format!("job:{job}"),
        primary_path,
        files,
        warnings,
        observed_exit_code,
        observed_terminated_by,
        unestablished: None,
    })
}

fn lexical_clean_path(p: &Path) -> Option<PathBuf> {
    let mut out = PathBuf::new();
    let mut normal_depth = 0usize;
    for comp in p.components() {
        match comp {
            Component::Prefix(pref) => out.push(pref.as_os_str()),
            Component::RootDir => out.push(comp.as_os_str()),
            Component::CurDir => {}
            Component::Normal(part) => {
                out.push(part);
                normal_depth += 1;
            }
            Component::ParentDir => {
                if normal_depth == 0 {
                    return None;
                }
                out.pop();
                normal_depth -= 1;
            }
        }
    }
    Some(out)
}

fn is_denied_log_target_path(
    path: &Path,
    wt_raw: Option<&Path>,
    wt_lex: Option<&Path>,
    wt_canon: Option<&Path>,
) -> bool {
    if !path.is_absolute() {
        return is_denied_secret_path(path);
    }
    for root in [wt_canon, wt_lex, wt_raw].into_iter().flatten() {
        if let Ok(rel) = path.strip_prefix(root) {
            return is_denied_secret_path(rel);
        }
    }
    if let Some(clean) = lexical_clean_path(path) {
        for root in [wt_canon, wt_lex, wt_raw].into_iter().flatten() {
            if let Ok(rel) = clean.strip_prefix(root) {
                return is_denied_secret_path(rel);
            }
        }
    }
    path.file_name()
        .map(Path::new)
        .is_some_and(is_denied_secret_path)
}

fn validate_and_resolve_log_path(raw: &str, worktree_dir: &str) -> Result<PathBuf, LogError> {
    let trimmed = raw.trim();
    if trimmed.is_empty() || trimmed.contains('\0') {
        return Err(LogError::InvalidArgument(
            "log_path must not be empty or contain NUL bytes".to_string(),
        ));
    }
    let wt_trimmed = worktree_dir.trim();
    let wt_raw = (!wt_trimmed.is_empty()).then(|| Path::new(wt_trimmed));
    let wt_lex = wt_raw.and_then(lexical_clean_path);
    let wt_canon = wt_raw.and_then(|p| fs::canonicalize(p).ok());

    let raw_path = Path::new(trimmed);
    if is_denied_log_target_path(raw_path, wt_raw, wt_lex.as_deref(), wt_canon.as_deref()) {
        return Err(LogError::InvalidArgument(format!(
            "refusing to read sensitive secret/key file {raw:?}"
        )));
    }

    if !raw_path.is_absolute() {
        let mut clean_rel = PathBuf::new();
        for comp in raw_path.components() {
            match comp {
                Component::CurDir => {}
                Component::Normal(part) => clean_rel.push(part),
                Component::ParentDir => {
                    if !clean_rel.pop() {
                        return Err(LogError::InvalidArgument(format!(
                            "log_path {raw:?} escapes worktree"
                        )));
                    }
                }
                Component::RootDir | Component::Prefix(_) => {}
            }
        }
        let base = wt_canon
            .clone()
            .unwrap_or_else(|| PathBuf::from(wt_trimmed));
        let candidate = if wt_trimmed.is_empty() {
            clean_rel
        } else {
            base.join(clean_rel)
        };
        if candidate.symlink_metadata().is_err() {
            return Err(LogError::NotFound(format!(
                "log_path does not exist: {}",
                candidate.display()
            )));
        }
        let canon = fs::canonicalize(&candidate).map_err(|_| {
            LogError::NotFound(format!("log_path does not exist: {}", candidate.display()))
        })?;
        let denied_canon = if let Some(ref wt_root) = wt_canon {
            if !canon.starts_with(wt_root) {
                return Err(LogError::InvalidArgument(format!(
                    "log_path {raw:?} escapes worktree via symlink"
                )));
            }
            canon
                .strip_prefix(wt_root)
                .map_or(true, is_denied_secret_path)
        } else {
            is_denied_log_target_path(&canon, wt_raw, wt_lex.as_deref(), None)
        };
        if denied_canon {
            return Err(LogError::InvalidArgument(format!(
                "refusing to read sensitive secret/key file {raw:?}"
            )));
        }
        return Ok(canon);
    }

    // Absolute path: lexically clean any `..` (such as `CARGO_MANIFEST_DIR/../../target/...`);
    // if `..` was present and does NOT resolve inside `worktree_dir`, reject traversal.
    let had_parent_dir = raw_path
        .components()
        .any(|c| matches!(c, Component::ParentDir));
    let Some(clean_abs) = lexical_clean_path(raw_path) else {
        return Err(LogError::InvalidArgument(format!(
            "log_path {raw:?} escapes root via parent-directory (`..`) traversal"
        )));
    };
    if is_denied_log_target_path(&clean_abs, wt_raw, wt_lex.as_deref(), wt_canon.as_deref()) {
        return Err(LogError::InvalidArgument(format!(
            "refusing to read sensitive secret/key file {raw:?}"
        )));
    }
    if had_parent_dir {
        let inside_wt_lex = wt_lex
            .as_ref()
            .is_some_and(|wt_clean| clean_abs.starts_with(wt_clean));
        let inside_wt_canon = wt_canon
            .as_ref()
            .is_some_and(|wt_root| clean_abs.starts_with(wt_root));
        if !inside_wt_lex && !inside_wt_canon {
            return Err(LogError::InvalidArgument(format!(
                "log_path {raw:?} must not contain parent-directory (`..`) traversal outside worktree"
            )));
        }
    }

    if clean_abs.symlink_metadata().is_err() {
        return Err(LogError::NotFound(format!(
            "log_path does not exist: {}",
            clean_abs.display()
        )));
    }
    let canon = fs::canonicalize(&clean_abs).map_err(|_| {
        LogError::NotFound(format!("log_path does not exist: {}", clean_abs.display()))
    })?;
    if is_denied_log_target_path(&canon, wt_raw, wt_lex.as_deref(), wt_canon.as_deref()) {
        return Err(LogError::InvalidArgument(format!(
            "refusing to read sensitive secret/key file {raw:?}"
        )));
    }
    // If the caller specified a path lexically inside `worktree_dir`, ensure
    // symlinks inside the worktree do not escape outside `worktree_dir`.
    if let Some(ref wt_root) = wt_canon {
        let started_in_wt = clean_abs.starts_with(wt_root)
            || wt_lex
                .as_ref()
                .is_some_and(|wt_clean| clean_abs.starts_with(wt_clean));
        if started_in_wt && !canon.starts_with(wt_root) {
            return Err(LogError::InvalidArgument(format!(
                "log_path {raw:?} escapes worktree via symlink"
            )));
        }
    }
    Ok(canon)
}

/// Reads a log file safely with bounded memory (full read if `<= max_bytes`,
/// otherwise head + tail splice with clean line boundaries and ANSI stripping).
pub fn read_log_bounded(
    path: &Path,
    max_bytes: usize,
    head_bytes: usize,
    tail_bytes: usize,
) -> Result<LoadedLogFile, LogError> {
    let mut file = File::open(path).map_err(|e| {
        if e.kind() == std::io::ErrorKind::NotFound {
            LogError::NotFound(format!("log file not found: {}", path.display()))
        } else {
            LogError::Io(e)
        }
    })?;
    let raw_bytes = file.metadata()?.len();
    let display_path = path.to_string_lossy().into_owned();

    if raw_bytes <= max_bytes as u64 {
        let mut buf = Vec::with_capacity(raw_bytes as usize);
        file.read_to_end(&mut buf)?;
        let text = strip_ansi(&String::from_utf8_lossy(&buf));
        return Ok(LoadedLogFile {
            path: path.to_path_buf(),
            display_path,
            content: text,
            raw_bytes,
            truncated_middle: false,
        });
    }

    let head_len = head_bytes.min(max_bytes);
    let tail_len = tail_bytes.min(max_bytes.saturating_sub(head_len).max(1));

    let mut head_buf = vec![0u8; head_len];
    let n_head = read_up_to(&mut file, &mut head_buf)?;
    head_buf.truncate(n_head);

    let tail_offset = raw_bytes.saturating_sub(tail_len as u64);
    file.seek(SeekFrom::Start(tail_offset))?;
    let mut tail_buf = vec![0u8; tail_len];
    let n_tail = read_up_to(&mut file, &mut tail_buf)?;
    tail_buf.truncate(n_tail);

    let head_str = String::from_utf8_lossy(&head_buf);
    let head_clean = match head_str.rfind('\n') {
        Some(idx) if idx > 0 => &head_str[..idx],
        _ => head_str.as_ref(),
    };

    let tail_str = String::from_utf8_lossy(&tail_buf);
    let tail_clean = match tail_str.find('\n') {
        Some(idx) if idx + 1 < tail_str.len() => &tail_str[idx + 1..],
        _ => tail_str.as_ref(),
    };

    let skipped = raw_bytes.saturating_sub((n_head + n_tail) as u64);
    let combined = format!(
        "{head_clean}\n... [truncated {skipped} bytes from middle of log] ...\n{tail_clean}"
    );
    let stripped = strip_ansi(&combined);

    Ok(LoadedLogFile {
        path: path.to_path_buf(),
        display_path,
        content: stripped,
        raw_bytes,
        truncated_middle: true,
    })
}

fn read_up_to(file: &mut File, buf: &mut [u8]) -> Result<usize, std::io::Error> {
    let mut total = 0;
    while total < buf.len() {
        let n = file.read(&mut buf[total..])?;
        if n == 0 {
            break;
        }
        total += n;
    }
    Ok(total)
}

/// Strips ANSI CSI/OSC escape sequences so colored logs parse cleanly.
pub fn strip_ansi(text: &str) -> String {
    if !text.contains('\x1b') {
        return text.to_string();
    }
    ANSI_RE.replace_all(text, "").into_owned()
}

fn load_gate_directory(
    dir: &Path,
    max_bytes: usize,
    head_bytes: usize,
    tail_bytes: usize,
) -> Result<ResolvedSource, LogError> {
    let mut all_files = Vec::new();
    let canon_dir = fs::canonicalize(dir).unwrap_or_else(|_| dir.to_path_buf());
    let saw_all_files = collect_dir_files(&canon_dir, &canon_dir, 0, &mut all_files);

    if all_files.is_empty() {
        return Err(LogError::NotFound(format!(
            "gate directory contains no log files: {}",
            dir.display()
        )));
    }

    // One exit code per stage, keyed by its exit file without the extension
    // (`run/pytest.exit` -> `run/pytest`). If a stage has two that disagree, the failure counts.
    let mut stage_exits: BTreeMap<PathBuf, i32> = BTreeMap::new();
    // Files of a stage whose exit code is not there (yet).
    let mut without_exit: Vec<String> = Vec::new();
    let show = |p: &Path| {
        let rel = p.strip_prefix(&canon_dir).unwrap_or(p);
        rel.display().to_string()
    };
    let mut summary_failed_hints: HashSet<String> = HashSet::new();

    for path in &all_files {
        let ext = path
            .extension()
            .and_then(|e| e.to_str())
            .unwrap_or("")
            .to_ascii_lowercase();
        let file_name = path
            .file_name()
            .and_then(|n| n.to_str())
            .unwrap_or("")
            .to_ascii_lowercase();

        if matches!(ext.as_str(), "exit" | "rc" | "status") {
            let text = fs::read_to_string(path).unwrap_or_default();
            match text.trim().parse() {
                Ok(code) => {
                    let known = stage_exits.entry(path.with_extension("")).or_insert(code);
                    if *known == 0 {
                        *known = code;
                    }
                }
                Err(_) => without_exit.push(show(path)),
            }
        } else if matches!(
            file_name.as_str(),
            "summary.json" | "gate.json" | "results.json"
        ) {
            extract_failed_hints_from_summary(path, &mut summary_failed_hints);
        }
    }

    let mut scored: Vec<(i32, PathBuf)> = Vec::new();
    for path in all_files {
        if !is_candidate_log_file(&path) {
            continue;
        }
        let exit = stage_exit(&path, &stage_exits);
        if exit.is_none() {
            without_exit.push(show(&path));
        }
        let failed = exit.is_some_and(|code| code != 0);
        let score = score_candidate_file(&path, failed, &summary_failed_hints);
        scored.push((score, path));
    }

    if scored.is_empty() {
        return Err(LogError::NotFound(format!(
            "gate directory contains no readable text log files: {}",
            dir.display()
        )));
    }

    scored.sort_by(|(sa, pa), (sb, pb)| sb.cmp(sa).then_with(|| pa.cmp(pb)));

    let failing_only: Vec<PathBuf> = scored
        .iter()
        .filter(|(score, _)| *score > 0)
        .map(|(_, p)| p.clone())
        .collect();

    let selected: Vec<PathBuf> = if !failing_only.is_empty() {
        failing_only
            .into_iter()
            .take(MAX_SELECTED_LOG_FILES)
            .collect()
    } else {
        scored.into_iter().take(1).map(|(_, p)| p).collect()
    };

    let mut files = Vec::new();
    let mut warnings = Vec::new();
    for path in &selected {
        let loaded = read_log_bounded(path, max_bytes, head_bytes, tail_bytes)?;
        if loaded.truncated_middle {
            warnings.push(format!(
                "log {} ({} bytes) exceeded read cap ({} bytes); analyzed head+tail windows",
                loaded.display_path, loaded.raw_bytes, max_bytes
            ));
        }
        files.push(loaded);
    }

    // A failed stage decides for the directory. It passed only if every stage did.
    let is_failure = |code: &i32| *code != 0;
    let failed_stage = selected
        .iter()
        .find_map(|p| stage_exit(p, &stage_exits).filter(is_failure))
        .or_else(|| stage_exits.values().copied().find(is_failure));
    let all_passed = without_exit.is_empty() && saw_all_files && summary_failed_hints.is_empty();
    let observed_exit_code = failed_stage.or(all_passed.then_some(0));
    let unestablished = (!all_passed && failed_stage.is_none()).then(|| {
        if !without_exit.is_empty() {
            let more = match without_exit.len().saturating_sub(5) {
                0 => String::new(),
                n => format!(" and {n} more"),
            };
            without_exit.truncate(5);
            format!(
                "no exit code of its own for {}{more}",
                without_exit.join(", ")
            )
        } else if !saw_all_files {
            "not every file of the gate directory was read".to_string()
        } else {
            "the summary file names a failed stage".to_string()
        }
    });

    Ok(ResolvedSource {
        source_label: dir.to_string_lossy().into_owned(),
        primary_path: dir.to_path_buf(),
        files,
        warnings,
        observed_exit_code,
        observed_terminated_by: None,
        unestablished,
    })
}

/// The exit code of the stage that wrote `log`: `lint.exit` is for `lint`, `lint.log` and
/// `lint.stdout.log` beside it.
fn stage_exit(log: &Path, stage_exits: &BTreeMap<PathBuf, i32>) -> Option<i32> {
    let mut stage = log.to_path_buf();
    loop {
        if let Some(code) = stage_exits.get(&stage) {
            return Some(*code);
        }
        stage.extension()?;
        stage.set_extension("");
    }
}

/// Returns `false` if anything but a hidden file was left out: past a limit, unreadable,
/// denied, or a link that leaves the directory.
fn collect_dir_files(root_canon: &Path, dir: &Path, depth: usize, out: &mut Vec<PathBuf>) -> bool {
    if depth > MAX_DIR_DEPTH {
        return false;
    }
    let Ok(entries) = fs::read_dir(dir) else {
        return false;
    };
    let mut saw_all = true;
    let mut children: Vec<PathBuf> = entries.flatten().map(|e| e.path()).collect();
    children.sort();
    for child in children {
        if out.len() >= MAX_DIR_SCAN_FILES {
            return false;
        }
        if let Some(name) = child.file_name().and_then(|n| n.to_str()) {
            if name.starts_with('.') {
                continue;
            }
        }
        if child.strip_prefix(root_canon).map_or_else(
            |_| {
                child
                    .file_name()
                    .map(Path::new)
                    .is_some_and(is_denied_secret_path)
            },
            is_denied_secret_path,
        ) {
            saw_all = false;
            continue;
        }
        let Ok(canon_child) = fs::canonicalize(&child) else {
            saw_all = false;
            continue;
        };
        if !canon_child.starts_with(root_canon)
            || canon_child
                .strip_prefix(root_canon)
                .map_or(true, is_denied_secret_path)
        {
            saw_all = false;
            continue;
        }
        if canon_child.is_dir() {
            saw_all &= collect_dir_files(root_canon, &canon_child, depth + 1, out);
        } else if canon_child.is_file() {
            out.push(canon_child);
        }
    }
    saw_all
}

fn is_candidate_log_file(path: &Path) -> bool {
    let ext = path
        .extension()
        .and_then(|e| e.to_str())
        .unwrap_or("")
        .to_ascii_lowercase();
    let file_name = path
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or("")
        .to_ascii_lowercase();

    if matches!(
        ext.as_str(),
        "exit"
            | "rc"
            | "status"
            | "png"
            | "jpg"
            | "jpeg"
            | "gif"
            | "pdf"
            | "zip"
            | "gz"
            | "tar"
            | "xz"
            | "zst"
            | "sqlite"
            | "db"
            | "pyc"
            | "so"
            | "o"
            | "a"
            | "wasm"
            | "bin"
    ) {
        return false;
    }
    if matches!(
        file_name.as_str(),
        "summary.json" | "gate.json" | "results.json"
    ) {
        return false;
    }
    true
}

fn extract_failed_hints_from_summary(path: &Path, hints: &mut HashSet<String>) {
    let Ok(raw) = fs::read_to_string(path) else {
        return;
    };
    let Ok(val) = serde_json::from_str::<serde_json::Value>(&raw) else {
        return;
    };
    collect_failed_names(&val, hints);
}

fn collect_failed_names(val: &serde_json::Value, hints: &mut HashSet<String>) {
    match val {
        serde_json::Value::Array(items) => {
            for item in items {
                collect_failed_names(item, hints);
            }
        }
        serde_json::Value::Object(map) => {
            let is_failed = map
                .get("exit_code")
                .or_else(|| map.get("exit"))
                .and_then(|v| v.as_i64())
                .is_some_and(|c| c != 0)
                || map.get("status").and_then(|v| v.as_str()).is_some_and(|s| {
                    let low = s.to_ascii_lowercase();
                    low == "fail" || low == "failed" || low == "error"
                })
                || map
                    .get("ok")
                    .and_then(|v| v.as_bool())
                    .is_some_and(|ok| !ok);

            if is_failed {
                for key in ["name", "step", "log", "log_path", "file"] {
                    if let Some(s) = map.get(key).and_then(|v| v.as_str()) {
                        hints.insert(s.to_ascii_lowercase());
                    }
                }
            }
            for child in map.values() {
                collect_failed_names(child, hints);
            }
        }
        _ => {}
    }
}

fn score_candidate_file(path: &Path, stage_failed: bool, summary_hints: &HashSet<String>) -> i32 {
    let mut score = 0i32;
    let file_name = path
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or("")
        .to_ascii_lowercase();
    let stem = path
        .file_stem()
        .and_then(|n| n.to_str())
        .unwrap_or("")
        .to_ascii_lowercase();

    if stage_failed {
        score += 100;
    }
    if summary_hints.contains(&file_name) || summary_hints.contains(&stem) {
        score += 80;
    }
    if file_name.contains("fail") || file_name.contains("err") {
        score += 15;
    }

    let Ok(meta) = fs::metadata(path) else {
        return -1;
    };
    if meta.len() == 0 {
        return -10;
    }

    if let Ok(sample) = read_log_bounded(
        path,
        PROBE_WINDOW_BYTES * 2,
        PROBE_WINDOW_BYTES,
        PROBE_WINDOW_BYTES,
    ) {
        let signal_count = FAILURE_SIGNAL_RE
            .find_iter(&sample.content)
            .take(10)
            .count();
        if signal_count > 0 {
            score += 40 + (signal_count as i32 * 5);
        } else if sample.content.trim_start().starts_with('[')
            && sample.content.contains("\"code\"")
            && sample.content.contains("\"filename\"")
        {
            // Ruff JSON diagnostic array
            score += 50;
        } else if sample.content.trim_start().starts_with('{')
            && sample.content.contains("\"generalDiagnostics\"")
        {
            // Pyright JSON diagnostics
            score += 50;
        }
    }

    score
}

fn prioritize_log_paths(paths: Vec<PathBuf>) -> Vec<PathBuf> {
    let empty_hints = HashSet::new();
    let mut scored: Vec<(i32, usize, PathBuf)> = paths
        .into_iter()
        .enumerate()
        .map(|(idx, p)| {
            let s = score_candidate_file(&p, false, &empty_hints);
            (s, idx, p)
        })
        .collect();
    scored.sort_by(|(sa, ia, _), (sb, ib, _)| sb.cmp(sa).then_with(|| ia.cmp(ib)));
    scored.into_iter().map(|(_, _, p)| p).collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    fn unique_test_dir(prefix: &str) -> PathBuf {
        let base = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
            .join("..")
            .join("..")
            .join("target")
            .join("intel-log-test-tmp");
        let dir = base
            .join(format!("{prefix}-{}", std::process::id()))
            .join(format!(
                "{}",
                std::time::SystemTime::now()
                    .duration_since(std::time::UNIX_EPOCH)
                    .unwrap_or_default()
                    .as_nanos()
            ));
        fs::create_dir_all(&dir).expect("create test dir");
        dir
    }

    #[test]
    fn strip_ansi_removes_color_codes() {
        let colored = "\x1b[31mFAILED\x1b[0m tests/test_a.py::test_one";
        assert_eq!(strip_ansi(colored), "FAILED tests/test_a.py::test_one");
    }

    #[test]
    fn read_log_bounded_handles_large_file_with_head_and_tail() {
        let dir = unique_test_dir("bounded");
        let path = dir.join("huge.log");
        let mut data = String::from("HEAD_MARKER_LINE\n");
        for i in 0..5000 {
            data.push_str(&format!(
                "filler log line number {i:06} padding padding padding\n"
            ));
        }
        data.push_str("TAIL_MARKER_FAILED tests/test_x.py::test_y\n");
        fs::write(&path, &data).expect("write huge log");

        let loaded = read_log_bounded(&path, 8192, 2048, 4096).expect("bounded read");
        assert!(loaded.truncated_middle);
        assert_eq!(loaded.raw_bytes, data.len() as u64);
        assert!(loaded.content.contains("HEAD_MARKER_LINE"));
        assert!(loaded.content.contains("TAIL_MARKER_FAILED"));
        assert!(loaded.content.contains("truncated"));
        assert!(loaded.content.len() < 10_000);

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn gate_directory_prioritizes_nonzero_failing_logs() {
        let dir = unique_test_dir("gate-dir");
        fs::write(dir.join("01_lint.log"), "All checks passed!\n").unwrap();
        fs::write(dir.join("01_lint.exit"), "0\n").unwrap();
        fs::write(
            dir.join("02_pytest.log"),
            "=== FAILURES ===\nFAILED tests/test_app.py::test_calc - AssertionError\n",
        )
        .unwrap();
        fs::write(dir.join("02_pytest.exit"), "1\n").unwrap();

        let resolver = SystemJobLogResolver::with_detach_dir(dir.join("none"));
        let resolved = resolve_source(
            Some(dir.to_str().unwrap()),
            None,
            dir.to_str().unwrap(),
            &resolver,
            DEFAULT_MAX_LOG_BYTES,
        )
        .expect("resolve dir");

        assert_eq!(resolved.files.len(), 1);
        assert!(resolved.files[0].path.ends_with("02_pytest.log"));

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn detach_dir_job_resolver_finds_latest_job_logs() {
        let dir = unique_test_dir("detach");
        let out_log = dir.join("job.stdout.log");
        let err_log = dir.join("job.stderr.log");
        fs::write(&out_log, "running tests...\n").unwrap();
        fs::write(&err_log, "error[E0308]: mismatched types\n").unwrap();

        let scope_dir = dir.join("scope-001");
        fs::create_dir_all(&scope_dir).unwrap();
        fs::write(
            scope_dir.join("record.json"),
            serde_json::json!({
                "scope_id": "scope-001",
                "name": "ws4-gate",
                "started_at": "2026-12-21T10:00:00Z",
                "stdout_path": out_log,
                "stderr_path": err_log
            })
            .to_string(),
        )
        .unwrap();

        let resolver = SystemJobLogResolver::with_detach_dir(dir.clone());
        let paths = resolver.resolve_job("ws4-gate").expect("resolve by name");
        assert_eq!(paths.len(), 2);
        assert_eq!(paths[0], err_log);

        let by_scope = resolver.resolve_job("scope-001").expect("resolve by scope");
        assert_eq!(by_scope[0], err_log);

        let _ = fs::remove_dir_all(&dir);
    }
}
