//! Generic JSON-stdio repo plugin runner with caller-worktree git blob-SHA caching
//! and strict wall-clock timeouts (`edges`, `impact`, `log_parsers`).

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::path::Path;
use std::sync::Mutex;

use intel_proto::{
    EdgeRecord, EdgesPluginInput, EdgesPluginLine, ImpactPluginInput, ImpactPluginOutput,
    LogParserPluginInput, LogParserPluginOutput, DEFAULT_PLUGIN_TIMEOUT_MS,
};
use intel_store::{check_deadline, within_deadline_ms};
use thiserror::Error;

use crate::util::{
    fnv1a_hash_hex, git_blob_sha, git_dirty_files, is_git_worktree, normalize_rel_path,
    run_command_with_timeout,
};

/// Default repo config files whose worktree blob SHAs invalidate plugin caches.
const DEFAULT_TRACKED_INPUTS: &[&str] = &[".aira/config", "affected.toml", ".importlinter"];

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum PluginKind {
    Edges,
    Impact,
    LogParsers,
}

impl PluginKind {
    pub fn as_str(&self) -> &'static str {
        match self {
            Self::Edges => "edges",
            Self::Impact => "impact",
            Self::LogParsers => "log_parsers",
        }
    }
}

#[derive(Debug, Error)]
pub enum PluginError {
    #[error("plugin `{plugin}` command argv is empty")]
    EmptyCommand { plugin: &'static str },
    #[error("plugin `{plugin}` timed out after {timeout_ms} ms")]
    Timeout {
        plugin: &'static str,
        timeout_ms: u64,
    },
    #[error("plugin `{plugin}` failed to spawn: {detail}")]
    Spawn {
        plugin: &'static str,
        detail: String,
    },
    #[error("plugin `{plugin}` exited with code {code:?}: {stderr}")]
    NonZeroExit {
        plugin: &'static str,
        code: Option<i32>,
        stderr: String,
    },
    #[error("plugin `{plugin}` emitted invalid JSON output: {detail}")]
    InvalidOutput {
        plugin: &'static str,
        detail: String,
        stderr: String,
    },
    #[error("plugin `{plugin}` failed to serialize input: {detail}")]
    SerializeInput {
        plugin: &'static str,
        detail: String,
    },
}

/// Successful plugin execution result with cache & diagnostic metadata.
#[derive(Debug, Clone, PartialEq)]
pub struct PluginRunResult<T> {
    pub value: T,
    pub from_cache: bool,
    pub cache_bypassed_dirty: bool,
    pub stderr: String,
    pub elapsed_ms: u64,
}

#[derive(Debug, Clone, PartialEq, Eq, Hash)]
struct PluginCacheKey {
    kind: PluginKind,
    argv_hash: String,
    request_hash: String,
    input_blobs: Vec<(String, String)>,
}

#[derive(Debug, Clone)]
enum CachedPayload {
    Edges(Vec<EdgeRecord>),
    Impact(ImpactPluginOutput),
    LogParser(LogParserPluginOutput),
}

/// Thread-safe JSON-stdio repo plugin runner with caller-worktree blob-SHA caching.
#[derive(Debug)]
pub struct PluginRunner {
    timeout_ms: u64,
    cache: Mutex<HashMap<PluginCacheKey, CachedPayload>>,
}

impl Default for PluginRunner {
    fn default() -> Self {
        Self::new(DEFAULT_PLUGIN_TIMEOUT_MS)
    }
}

impl PluginRunner {
    pub fn new(timeout_ms: u64) -> Self {
        Self {
            timeout_ms: timeout_ms.max(1),
            cache: Mutex::new(HashMap::new()),
        }
    }

    pub fn timeout_ms(&self) -> u64 {
        self.timeout_ms
    }

    /// Number of currently cached plugin responses (useful for diagnostics/tests).
    pub fn cache_len(&self) -> usize {
        self.cache.lock().map(|c| c.len()).unwrap_or(0)
    }

    /// Clear all cached plugin responses.
    pub fn clear_cache(&self) {
        if let Ok(mut guard) = self.cache.lock() {
            guard.clear();
        }
    }

    /// Invoke an `edges` plugin (NDJSON stdout -> `Vec<EdgeRecord>`).
    pub fn run_edges(
        &self,
        worktree_dir: &Path,
        argv: &[String],
        input: &EdgesPluginInput,
    ) -> Result<PluginRunResult<Vec<EdgeRecord>>, PluginError> {
        let kind = PluginKind::Edges;
        let payload = serde_json::to_vec(input).map_err(|e| PluginError::SerializeInput {
            plugin: kind.as_str(),
            detail: e.to_string(),
        })?;
        let extra_files: Vec<String> = input.changed_files.clone();
        let (cache_key, bypassed_dirty) =
            compute_cache_key(worktree_dir, kind, argv, &payload, &extra_files);

        if let Some(ref key) = cache_key {
            if let Ok(guard) = self.cache.lock() {
                if let Some(CachedPayload::Edges(edges)) = guard.get(key) {
                    return Ok(PluginRunResult {
                        value: edges.clone(),
                        from_cache: true,
                        cache_bypassed_dirty: false,
                        stderr: String::new(),
                        elapsed_ms: 0,
                    });
                }
            }
        }

        let (stdout, stderr, elapsed_ms) =
            self.exec_subprocess(worktree_dir, kind, argv, &payload)?;
        let edges = parse_edges_ndjson(&stdout, &stderr)?;

        if let Some(key) = cache_key {
            if let Ok(mut guard) = self.cache.lock() {
                guard.insert(key, CachedPayload::Edges(edges.clone()));
            }
        }

        Ok(PluginRunResult {
            value: edges,
            from_cache: false,
            cache_bypassed_dirty: bypassed_dirty,
            stderr,
            elapsed_ms,
        })
    }

    /// Invoke an `impact` plugin (single JSON object stdout -> `ImpactPluginOutput`).
    pub fn run_impact(
        &self,
        worktree_dir: &Path,
        argv: &[String],
        input: &ImpactPluginInput,
    ) -> Result<PluginRunResult<ImpactPluginOutput>, PluginError> {
        let kind = PluginKind::Impact;
        let payload = serde_json::to_vec(input).map_err(|e| PluginError::SerializeInput {
            plugin: kind.as_str(),
            detail: e.to_string(),
        })?;
        let (cache_key, bypassed_dirty) =
            compute_cache_key(worktree_dir, kind, argv, &payload, &input.paths);

        if let Some(ref key) = cache_key {
            if let Ok(guard) = self.cache.lock() {
                if let Some(CachedPayload::Impact(out)) = guard.get(key) {
                    return Ok(PluginRunResult {
                        value: out.clone(),
                        from_cache: true,
                        cache_bypassed_dirty: false,
                        stderr: String::new(),
                        elapsed_ms: 0,
                    });
                }
            }
        }

        let (stdout, stderr, elapsed_ms) =
            self.exec_subprocess(worktree_dir, kind, argv, &payload)?;
        let parsed: ImpactPluginOutput =
            serde_json::from_str(stdout.trim()).map_err(|e| PluginError::InvalidOutput {
                plugin: kind.as_str(),
                detail: e.to_string(),
                stderr: stderr.clone(),
            })?;

        if let Some(key) = cache_key {
            if let Ok(mut guard) = self.cache.lock() {
                guard.insert(key, CachedPayload::Impact(parsed.clone()));
            }
        }

        Ok(PluginRunResult {
            value: parsed,
            from_cache: false,
            cache_bypassed_dirty: bypassed_dirty,
            stderr,
            elapsed_ms,
        })
    }

    /// Invoke a `log_parsers` plugin (single JSON object stdout -> `LogParserPluginOutput`).
    pub fn run_log_parser(
        &self,
        worktree_dir: &Path,
        argv: &[String],
        input: &LogParserPluginInput,
    ) -> Result<PluginRunResult<LogParserPluginOutput>, PluginError> {
        let kind = PluginKind::LogParsers;
        let payload = serde_json::to_vec(input).map_err(|e| PluginError::SerializeInput {
            plugin: kind.as_str(),
            detail: e.to_string(),
        })?;
        let extra_files = vec![input.log_path.clone()];
        let (cache_key, bypassed_dirty) =
            compute_cache_key(worktree_dir, kind, argv, &payload, &extra_files);

        if let Some(ref key) = cache_key {
            if let Ok(guard) = self.cache.lock() {
                if let Some(CachedPayload::LogParser(out)) = guard.get(key) {
                    return Ok(PluginRunResult {
                        value: out.clone(),
                        from_cache: true,
                        cache_bypassed_dirty: false,
                        stderr: String::new(),
                        elapsed_ms: 0,
                    });
                }
            }
        }

        let (stdout, stderr, elapsed_ms) =
            self.exec_subprocess(worktree_dir, kind, argv, &payload)?;
        let parsed: LogParserPluginOutput =
            serde_json::from_str(stdout.trim()).map_err(|e| PluginError::InvalidOutput {
                plugin: kind.as_str(),
                detail: e.to_string(),
                stderr: stderr.clone(),
            })?;

        if let Some(key) = cache_key {
            if let Ok(mut guard) = self.cache.lock() {
                guard.insert(key, CachedPayload::LogParser(parsed.clone()));
            }
        }

        Ok(PluginRunResult {
            value: parsed,
            from_cache: false,
            cache_bypassed_dirty: bypassed_dirty,
            stderr,
            elapsed_ms,
        })
    }

    fn exec_subprocess(
        &self,
        worktree_dir: &Path,
        kind: PluginKind,
        argv: &[String],
        stdin_payload: &[u8],
    ) -> Result<(String, String, u64), PluginError> {
        if argv.is_empty() || argv[0].trim().is_empty() {
            return Err(PluginError::EmptyCommand {
                plugin: kind.as_str(),
            });
        }
        let timeout_ms = within_deadline_ms(self.timeout_ms);
        let out = run_command_with_timeout(argv, worktree_dir, Some(stdin_payload), timeout_ms)
            .map_err(|e| PluginError::Spawn {
                plugin: kind.as_str(),
                detail: e.to_string(),
            })?;
        let stderr = String::from_utf8_lossy(&out.stderr).trim().to_string();
        if out.timed_out {
            let _ = check_deadline();
            return Err(PluginError::Timeout {
                plugin: kind.as_str(),
                timeout_ms,
            });
        }
        if out.status_code != Some(0) {
            return Err(PluginError::NonZeroExit {
                plugin: kind.as_str(),
                code: out.status_code,
                stderr,
            });
        }
        let stdout = String::from_utf8_lossy(&out.stdout).into_owned();
        Ok((stdout, stderr, out.elapsed_ms))
    }
}

fn parse_edges_ndjson(stdout: &str, stderr: &str) -> Result<Vec<EdgeRecord>, PluginError> {
    let mut edges = Vec::new();
    for (idx, raw_line) in stdout.lines().enumerate() {
        let line = raw_line.trim();
        if line.is_empty() {
            continue;
        }
        let parsed: EdgesPluginLine =
            serde_json::from_str(line).map_err(|e| PluginError::InvalidOutput {
                plugin: PluginKind::Edges.as_str(),
                detail: format!("line {}: {e}", idx + 1),
                stderr: stderr.to_string(),
            })?;
        edges.push(EdgeRecord::from(parsed));
    }
    Ok(edges)
}

/// Compute a blob-SHA cache key from the caller worktree's tracked inputs.
/// Returns `(None, true)` when any tracked input is dirty/untracked in `worktree_dir`
/// (or when a referenced target file does not have a clean HEAD blob), signaling
/// automatic cache bypass.
fn compute_cache_key(
    worktree_dir: &Path,
    kind: PluginKind,
    argv: &[String],
    request_payload: &[u8],
    extra_files: &[String],
) -> (Option<PluginCacheKey>, bool) {
    if !is_git_worktree(worktree_dir) {
        return (None, false);
    }

    let mut tracked = BTreeSet::new();
    for default_path in DEFAULT_TRACKED_INPUTS {
        tracked.insert((*default_path).to_string());
    }
    // Include any script/file paths referenced in argv that reside in the worktree.
    for arg in argv {
        if arg.starts_with('-') {
            continue;
        }
        let rel = normalize_rel_path(worktree_dir, arg);
        if !rel.is_empty() && worktree_dir.join(&rel).is_file() {
            tracked.insert(rel);
        }
    }
    // Include target / changed / log files passed to the plugin.
    for f in extra_files {
        let p = Path::new(f);
        if p.is_absolute() && !p.starts_with(worktree_dir) {
            // External file (e.g., log path outside worktree): bypass git blob cache.
            return (None, true);
        }
        let rel = normalize_rel_path(worktree_dir, f);
        if !rel.is_empty() {
            tracked.insert(rel);
        }
    }

    let tracked_vec: Vec<String> = tracked.iter().cloned().collect();
    match git_dirty_files(worktree_dir, &tracked_vec) {
        Some(dirty) if !dirty.is_empty() => {
            // At least one plugin input or config file is modified/untracked in worktree.
            return (None, true);
        }
        None => return (None, false),
        Some(_) => {}
    }

    // Collect deterministic git blob SHAs for every tracked input at HEAD.
    let mut blob_map: BTreeMap<String, String> = BTreeMap::new();
    for rel in &tracked {
        let on_disk = worktree_dir.join(rel).exists();
        match git_blob_sha(worktree_dir, "HEAD", rel) {
            Some(sha) => {
                blob_map.insert(rel.clone(), sha);
            }
            None if on_disk => {
                // Present on disk but not in HEAD (e.g. gitignored or untracked): bypass cache.
                return (None, true);
            }
            None => {
                blob_map.insert(rel.clone(), "<absent>".to_string());
            }
        }
    }

    let argv_refs: Vec<&str> = argv.iter().map(String::as_str).collect();
    let argv_hash = fnv1a_hash_hex(&argv_refs);
    let req_str = String::from_utf8_lossy(request_payload);
    let request_hash = fnv1a_hash_hex(&[&req_str]);

    let key = PluginCacheKey {
        kind,
        argv_hash,
        request_hash,
        input_blobs: blob_map.into_iter().collect(),
    };
    (Some(key), false)
}
