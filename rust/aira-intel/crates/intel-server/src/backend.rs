//! `ToolBackend` trait, default workspace-crate wiring (`WorkspaceBackend`,
//! `LiveBackend`), error-to-envelope mapping, and protocol v1 exit codes.

use std::collections::{BTreeMap, HashMap, HashSet};
use std::env;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Condvar, Mutex};
use std::thread;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use intel_log::{handle_diagnose, LogDiagnoser, LogError, StubDiagnoser};
use intel_proto::{
    codes, AiraConfigSubset, DiagnoseParams, DiagnoseResult, DocsParams, DocsResult, EmbedParams,
    EmbedResult, ImpactParams, ImpactResult, IndexData, IndexParams, IndexState, IndexStatus,
    InspectParams, InspectResult, IntelConfig, ResponseStatus, RpcResponse, ScoutParams, SyncData,
    SyncParams, VerifiedBrief, MAX_BUDGET_TOKENS,
};
use intel_scout::{
    compute_cited_blobs, git_blob_sha, run_pr_eval_with_engine, warm_cache, GpuSlotPool,
    LocalScoutEngine, PrEvalCase, ScoredVectorHit, ScoutEngine, ScoutError, StubScout, VectorIndex,
    VectorItem, VerifiedBriefCache, WarmCacheReport, WarmTarget, DEFAULT_SCOUT_MAX_TOKENS,
};
use intel_store::{
    git, EmbeddingRecord, EmbeddingStore, IndexStore, IndexWriter, SqliteIndexStore, StoreError,
    StubStore, VectorEncoding, VerifiedCacheEntry, VerifiedCacheStore, WorktreeScope,
};
use intel_tools::{DeterministicTools, StubTools, ToolError, ToolsEngine};
use intel_verify::{DraftVerifier, MechanicalVerifier, StubVerifier};
use serde_json::Value;
use thiserror::Error;

use crate::embed::{run_embed, EmbedChunkSource, SqliteEmbedSource};

/// Minimum seconds between background auto-sync triggers for the same repo.
pub const AUTO_SYNC_DEBOUNCE_SECS: u64 = 120;

/// Set `AIRA_INTEL_AUTO_SYNC=0` to disable debounced background auto-sync.
pub const ENV_AIRA_INTEL_AUTO_SYNC: &str = "AIRA_INTEL_AUTO_SYNC";

fn is_git_hex_oid(s: &str) -> bool {
    (s.len() == 40 || s.len() == 64) && s.bytes().all(|b| b.is_ascii_hexdigit())
}

fn read_packed_ref(common_dir: &Path, ref_name: &str) -> Option<String> {
    let raw = fs::read_to_string(common_dir.join("packed-refs")).ok()?;
    for line in raw.lines() {
        let trimmed = line.trim();
        if trimmed.is_empty() || trimmed.starts_with('#') || trimmed.starts_with('^') {
            continue;
        }
        let mut parts = trimmed.split_whitespace();
        let (Some(sha), Some(rname)) = (parts.next(), parts.next()) else {
            continue;
        };
        if rname == ref_name && is_git_hex_oid(sha) {
            return Some(sha.to_string());
        }
    }
    None
}

fn resolve_origin_head_branch(common_dir: &Path) -> Option<String> {
    if let Ok(raw) = fs::read_to_string(common_dir.join("refs/remotes/origin/HEAD")) {
        let trimmed = raw.trim();
        let sym = trimmed
            .strip_prefix("ref:")
            .map(str::trim)
            .unwrap_or(trimmed);
        if let Some(branch) = sym
            .strip_prefix("refs/remotes/origin/")
            .or_else(|| sym.strip_prefix("refs/heads/"))
            .filter(|b| !b.is_empty())
        {
            return Some(branch.to_string());
        }
    }
    let out = Command::new("git")
        .arg("--git-dir")
        .arg(common_dir)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .stdin(std::process::Stdio::null())
        .args(["symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"])
        .output()
        .ok()?;
    if !out.status.success() {
        return None;
    }
    let sym = String::from_utf8_lossy(&out.stdout).trim().to_string();
    sym.strip_prefix("refs/remotes/origin/")
        .or_else(|| sym.strip_prefix("refs/heads/"))
        .filter(|b| !b.is_empty())
        .map(ToOwned::to_owned)
}

fn resolve_ref_in_common_dir(common_dir: &Path, ref_name: &str) -> Option<String> {
    // 1. Fast path: loose ref file `<common_dir>/refs/heads/<branch>` (~5µs, zero subprocesses).
    if let Ok(raw) = fs::read_to_string(common_dir.join(ref_name)) {
        let trimmed = raw.trim();
        if is_git_hex_oid(trimmed) {
            return Some(trimmed.to_string());
        }
    }
    // 2. Pure-Rust `<common_dir>/packed-refs` lookup.
    if let Some(sha) = read_packed_ref(common_dir, ref_name) {
        return Some(sha);
    }
    // 3. Fallback to `git --git-dir` (covers symbolic refs and git reftables).
    let spec = format!("{ref_name}^{{commit}}");
    let out = Command::new("git")
        .arg("--git-dir")
        .arg(common_dir)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .stdin(std::process::Stdio::null())
        .args(["rev-parse", "--verify", "--quiet", &spec])
        .output()
        .ok()?;
    if !out.status.success() {
        return None;
    }
    let sha = String::from_utf8_lossy(&out.stdout).trim().to_string();
    is_git_hex_oid(&sha).then_some(sha)
}

fn is_git_ancestor_in_common_dir(
    common_dir: &Path,
    ancestor_sha: &str,
    descendant_sha: &str,
) -> bool {
    if ancestor_sha == descendant_sha {
        return true;
    }
    Command::new("git")
        .arg("--git-dir")
        .arg(common_dir)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::null())
        .stderr(std::process::Stdio::null())
        .args(["merge-base", "--is-ancestor", ancestor_sha, descendant_sha])
        .status()
        .is_ok_and(|st| st.success())
}

fn resolve_branch_preferring_fresher_origin(
    common_dir: &Path,
    branch: &str,
    allow_remote_only: bool,
) -> Option<String> {
    let local_ref = format!("refs/heads/{branch}");
    let origin_ref = format!("refs/remotes/origin/{branch}");
    let local_sha = resolve_ref_in_common_dir(common_dir, &local_ref);
    let origin_sha = resolve_ref_in_common_dir(common_dir, &origin_ref);

    match (local_sha, origin_sha) {
        (Some(local), Some(origin)) => {
            if local != origin && is_git_ancestor_in_common_dir(common_dir, &local, &origin) {
                Some(origin)
            } else {
                Some(local)
            }
        }
        (Some(local), None) => Some(local),
        (None, Some(origin)) if allow_remote_only => Some(origin),
        _ => None,
    }
}

/// Resolves the repository's default branch commit SHA strictly from `repo_common_dir`
/// (honoring `refs/remotes/origin/HEAD` first to match `intel-store`, then two-pass
/// local-first `main`/`master` fallback, and preferring `refs/remotes/origin/<default>`
/// when local `<default>` is strictly behind it), NEVER from a caller's feature worktree `HEAD`.
pub fn resolve_default_branch_sha(repo_common_dir: &Path) -> Option<String> {
    if !repo_common_dir.exists() {
        return None;
    }
    if let Some(origin_branch) = resolve_origin_head_branch(repo_common_dir) {
        if let Some(sha) =
            resolve_branch_preferring_fresher_origin(repo_common_dir, &origin_branch, true)
        {
            return Some(sha);
        }
    }

    let prefer_master = fs::read_to_string(repo_common_dir.join("HEAD"))
        .ok()
        .is_some_and(|h| h.trim() == "ref: refs/heads/master");

    let candidates = if prefer_master {
        ["master", "main"]
    } else {
        ["main", "master"]
    };
    if let Some(sha) = candidates
        .into_iter()
        .find_map(|b| resolve_branch_preferring_fresher_origin(repo_common_dir, b, false))
    {
        return Some(sha);
    }
    candidates
        .into_iter()
        .find_map(|b| resolve_branch_preferring_fresher_origin(repo_common_dir, b, true))
}

type SharedSyncResult = Result<(IndexState, SyncData), BackendError>;
type EmbedJobKey = (intel_proto::EmbedScope, bool, Option<usize>, Option<usize>);
type SharedEmbedResult = Result<(IndexState, EmbedResult), BackendError>;

#[derive(Debug, Default)]
struct SyncSlot {
    in_flight: bool,
    in_flight_force: bool,
    generation: u64,
    last_triggered: Option<Instant>,
    last_outcome: Option<(u64, Option<SharedSyncResult>)>,
}

#[derive(Debug, Default)]
struct EmbedSlot {
    in_flight: bool,
    in_flight_key: Option<EmbedJobKey>,
    generation: u64,
    last_outcome: Option<(u64, SharedEmbedResult)>,
}

/// Per-`repo_common_dir` synchronization state enforcing at most `1` active sync
/// and `1` active embed per repository across background auto-sync and explicit RPCs.
#[derive(Debug, Default)]
pub struct AutoSyncState {
    sync_lock: Mutex<SyncSlot>,
    sync_cvar: Condvar,
    embed_lock: Mutex<EmbedSlot>,
    embed_cvar: Condvar,
}

impl AutoSyncState {
    fn is_sync_in_flight(&self) -> bool {
        self.sync_lock.lock().map(|s| s.in_flight).unwrap_or(false)
    }

    fn is_embed_in_flight(&self) -> bool {
        self.embed_lock.lock().map(|s| s.in_flight).unwrap_or(false)
    }
}

/// Coordinates debounced, non-blocking background auto-sync and per-`repo_common_dir`
/// single-flight `sync` (`1` active) and `embed` (`1` active) execution.
#[derive(Debug)]
pub struct AutoSyncController {
    debounce: Duration,
    states: Mutex<HashMap<String, Arc<AutoSyncState>>>,
}

impl Default for AutoSyncController {
    fn default() -> Self {
        Self::new(Duration::from_secs(AUTO_SYNC_DEBOUNCE_SECS))
    }
}

impl AutoSyncController {
    pub fn new(debounce: Duration) -> Self {
        Self {
            debounce,
            states: Mutex::new(HashMap::new()),
        }
    }

    /// Returns whether background auto-sync is enabled by the given env value.
    pub fn is_enabled_for_env(env_val: Option<&str>) -> bool {
        !matches!(
            env_val.map(str::trim),
            Some("0") | Some("false") | Some("FALSE") | Some("off") | Some("OFF")
        )
    }

    /// Returns whether background auto-sync is enabled via `AIRA_INTEL_AUTO_SYNC`.
    pub fn is_enabled() -> bool {
        Self::is_enabled_for_env(env::var(ENV_AIRA_INTEL_AUTO_SYNC).ok().as_deref())
    }

    fn entry_for(&self, repo_common_dir: &str) -> Option<Arc<AutoSyncState>> {
        let mut guard = self.states.lock().ok()?;
        Some(Arc::clone(
            guard
                .entry(repo_common_dir.to_string())
                .or_insert_with(|| Arc::new(AutoSyncState::default())),
        ))
    }

    /// Evaluates default-branch drift and, if eligible, atomically acquires the repo's
    /// single-flight sync slot and spawns `sync_fn` on a detached background thread.
    ///
    /// Never triggers on `overlay_files` count or feature worktree `HEAD` — triggers
    /// strictly when `default_ref_lookup()` (`refs/heads/main` or `refs/heads/master`)
    /// moved past `index_state.base_sha`.
    pub fn maybe_spawn<F>(
        &self,
        repo_common_dir: &str,
        index_state: &IndexState,
        default_ref_lookup: impl FnOnce() -> Option<String>,
        enabled: bool,
        sync_fn: F,
    ) -> bool
    where
        F: FnOnce() + Send + 'static,
    {
        self.maybe_spawn_with_result(
            repo_common_dir,
            index_state,
            default_ref_lookup,
            enabled,
            move || {
                sync_fn();
                None
            },
        )
    }

    fn maybe_spawn_with_result<F>(
        &self,
        repo_common_dir: &str,
        index_state: &IndexState,
        default_ref_lookup: impl FnOnce() -> Option<String>,
        enabled: bool,
        sync_fn: F,
    ) -> bool
    where
        F: FnOnce() -> Option<SharedSyncResult> + Send + 'static,
    {
        if !enabled || repo_common_dir.trim().is_empty() {
            return false;
        }
        let needs_stuck_recovery = !index_state.complete
            && matches!(
                index_state.status,
                IndexStatus::Building | IndexStatus::Error
            );
        if !index_state.complete && !needs_stuck_recovery {
            return false;
        }

        let now = Instant::now();
        // Fast-path pre-check under lock before reading refs.
        if let Ok(guard) = self.states.lock() {
            if let Some(entry) = guard.get(repo_common_dir) {
                if let Ok(slot) = entry.sync_lock.lock() {
                    if slot.in_flight {
                        return false;
                    }
                    if slot
                        .last_triggered
                        .is_some_and(|t| now.saturating_duration_since(t) < self.debounce)
                    {
                        return false;
                    }
                }
            }
        }

        let default_sha_opt = default_ref_lookup();
        let should_sync = if needs_stuck_recovery {
            true
        } else {
            match (index_state.base_sha.as_deref(), default_sha_opt.as_deref()) {
                (Some(base), Some(default_sha)) => {
                    !base.is_empty() && !default_sha.is_empty() && base != default_sha
                }
                _ => false,
            }
        };
        if !should_sync {
            return false;
        }

        let Some(entry) = self.entry_for(repo_common_dir) else {
            return false;
        };
        {
            let Ok(mut slot) = entry.sync_lock.lock() else {
                return false;
            };
            if slot.in_flight {
                return false;
            }
            if slot
                .last_triggered
                .is_some_and(|t| now.saturating_duration_since(t) < self.debounce)
            {
                return false;
            }
            slot.in_flight = true;
            slot.in_flight_force = false;
            slot.last_triggered = Some(now);
        }

        let entry_bg = Arc::clone(&entry);
        let spawn_res = thread::Builder::new()
            .name("intel-autosync".to_string())
            .spawn(move || {
                let mut guard = SyncInFlightGuard::new(Arc::clone(&entry_bg));
                let outcome = sync_fn();
                guard.finish(outcome);
            });
        if spawn_res.is_err() {
            if let Ok(mut slot) = entry.sync_lock.lock() {
                slot.in_flight = false;
                slot.in_flight_force = false;
                entry.sync_cvar.notify_all();
            }
            return false;
        }
        true
    }

    /// Runs or joins an active sync for `repo_common_dir`, guaranteeing at most `1`
    /// active sync per repository at all times.
    pub fn run_or_join_sync<F>(
        &self,
        repo_common_dir: &str,
        force: bool,
        run_fn: F,
    ) -> SharedSyncResult
    where
        F: FnOnce() -> SharedSyncResult,
    {
        let Some(entry) = self.entry_for(repo_common_dir) else {
            return run_fn();
        };

        {
            let mut slot = entry
                .sync_lock
                .lock()
                .map_err(|_| BackendError::Internal("repo sync slot lock poisoned".to_string()))?;
            if slot.in_flight {
                let can_join = !force || slot.in_flight_force;
                let observed_gen = slot.generation;
                while slot.in_flight && slot.generation == observed_gen {
                    slot = entry.sync_cvar.wait(slot).map_err(|_| {
                        BackendError::Internal("repo sync condvar poisoned".to_string())
                    })?;
                }
                if can_join {
                    if let Some((done_gen, Some(ref shared_res))) = slot.last_outcome {
                        if done_gen == observed_gen + 1 {
                            return shared_res.clone();
                        }
                    }
                }
                while slot.in_flight {
                    slot = entry.sync_cvar.wait(slot).map_err(|_| {
                        BackendError::Internal("repo sync condvar poisoned".to_string())
                    })?;
                }
            }
            slot.in_flight = true;
            slot.in_flight_force = force;
            slot.last_triggered = Some(Instant::now());
        }

        let mut guard = SyncInFlightGuard::new(entry);
        let res = run_fn();
        guard.finish(Some(res.clone()));
        res
    }

    /// Runs an exclusive index/SCIP write operation under the repo's single-flight sync slot.
    pub fn run_exclusive_sync_op<T, F>(
        &self,
        repo_common_dir: &str,
        force: bool,
        run_fn: F,
    ) -> Result<T, BackendError>
    where
        F: FnOnce() -> Result<T, BackendError>,
    {
        let Some(entry) = self.entry_for(repo_common_dir) else {
            return run_fn();
        };
        {
            let mut slot = entry
                .sync_lock
                .lock()
                .map_err(|_| BackendError::Internal("repo sync slot lock poisoned".to_string()))?;
            while slot.in_flight {
                slot = entry.sync_cvar.wait(slot).map_err(|_| {
                    BackendError::Internal("repo sync condvar poisoned".to_string())
                })?;
            }
            slot.in_flight = true;
            slot.in_flight_force = force;
            slot.last_triggered = Some(Instant::now());
        }
        let mut guard = SyncInFlightGuard::new(entry);
        let res = run_fn();
        guard.finish(None);
        res
    }

    /// Runs or joins an active embedding job for `repo_common_dir`, guaranteeing at
    /// most `1` active embed per repository at all times.
    pub fn run_or_join_embed<F>(
        &self,
        repo_common_dir: &str,
        params: &EmbedParams,
        run_fn: F,
    ) -> SharedEmbedResult
    where
        F: FnOnce() -> SharedEmbedResult,
    {
        let Some(entry) = self.entry_for(repo_common_dir) else {
            return run_fn();
        };
        let key: EmbedJobKey = (
            params.scope,
            params.force,
            params.batch_size,
            params.max_chunks,
        );

        {
            let mut slot = entry
                .embed_lock
                .lock()
                .map_err(|_| BackendError::Internal("repo embed slot lock poisoned".to_string()))?;
            if slot.in_flight {
                let can_join = !params.force && slot.in_flight_key == Some(key);
                let observed_gen = slot.generation;
                while slot.in_flight && slot.generation == observed_gen {
                    slot = entry.embed_cvar.wait(slot).map_err(|_| {
                        BackendError::Internal("repo embed condvar poisoned".to_string())
                    })?;
                }
                if can_join {
                    if let Some((done_gen, ref shared_res)) = slot.last_outcome {
                        if done_gen == observed_gen + 1 {
                            return shared_res.clone();
                        }
                    }
                }
                while slot.in_flight {
                    slot = entry.embed_cvar.wait(slot).map_err(|_| {
                        BackendError::Internal("repo embed condvar poisoned".to_string())
                    })?;
                }
            }
            slot.in_flight = true;
            slot.in_flight_key = Some(key);
        }

        let mut guard = EmbedInFlightGuard::new(entry);
        let res = run_fn();
        guard.finish(res.clone());
        res
    }

    /// Returns whether a sync (background auto-sync or explicit sync/index) is currently in flight.
    pub fn is_in_flight(&self, repo_common_dir: &str) -> bool {
        self.states
            .lock()
            .ok()
            .and_then(|g| g.get(repo_common_dir).map(|s| s.is_sync_in_flight()))
            .unwrap_or(false)
    }

    /// Returns whether an embed job is currently in flight for `repo_common_dir`.
    pub fn is_embed_in_flight(&self, repo_common_dir: &str) -> bool {
        self.states
            .lock()
            .ok()
            .and_then(|g| g.get(repo_common_dir).map(|s| s.is_embed_in_flight()))
            .unwrap_or(false)
    }
}

struct SyncInFlightGuard {
    entry: Arc<AutoSyncState>,
    completed: bool,
}

impl SyncInFlightGuard {
    fn new(entry: Arc<AutoSyncState>) -> Self {
        Self {
            entry,
            completed: false,
        }
    }

    fn finish(&mut self, outcome: Option<SharedSyncResult>) {
        if self.completed {
            return;
        }
        self.completed = true;
        if let Ok(mut slot) = self.entry.sync_lock.lock() {
            slot.generation = slot.generation.wrapping_add(1);
            let next_gen = slot.generation;
            slot.last_outcome = Some((next_gen, outcome));
            slot.in_flight = false;
            slot.in_flight_force = false;
            slot.last_triggered = Some(Instant::now());
            self.entry.sync_cvar.notify_all();
        }
    }
}

impl Drop for SyncInFlightGuard {
    fn drop(&mut self) {
        self.finish(None);
    }
}

struct EmbedInFlightGuard {
    entry: Arc<AutoSyncState>,
    completed: bool,
}

impl EmbedInFlightGuard {
    fn new(entry: Arc<AutoSyncState>) -> Self {
        Self {
            entry,
            completed: false,
        }
    }

    fn finish(&mut self, outcome: SharedEmbedResult) {
        if self.completed {
            return;
        }
        self.completed = true;
        if let Ok(mut slot) = self.entry.embed_lock.lock() {
            slot.generation = slot.generation.wrapping_add(1);
            let next_gen = slot.generation;
            slot.last_outcome = Some((next_gen, outcome));
            slot.in_flight = false;
            slot.in_flight_key = None;
            self.entry.embed_cvar.notify_all();
        }
    }
}

impl Drop for EmbedInFlightGuard {
    fn drop(&mut self) {
        if !self.completed {
            self.completed = true;
            if let Ok(mut slot) = self.entry.embed_lock.lock() {
                slot.generation = slot.generation.wrapping_add(1);
                slot.in_flight = false;
                slot.in_flight_key = None;
                self.entry.embed_cvar.notify_all();
            }
        }
    }
}

/// CLI parameters for `aira-intel eval` (PR-replay evaluation runner).
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct EvalParams {
    pub limit: Option<usize>,
    pub base_ref: Option<String>,
}

/// CLI parameters for `aira-intel warm-cache` (verified cheat-sheet cache warmer).
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct WarmCacheParams {
    pub scope: Option<String>,
    pub force: bool,
}

/// Successful or degraded output produced by a [`ToolBackend`] method.
#[derive(Debug, Clone)]
pub struct BackendOutput<T> {
    pub data: T,
    pub index_state: IndexState,
    pub truncated: bool,
    pub status: ResponseStatus,
    pub code: Option<String>,
    pub message: Option<String>,
}

impl<T> BackendOutput<T> {
    pub fn ok(data: T, index_state: IndexState, truncated: bool) -> Self {
        Self {
            data,
            index_state,
            truncated,
            status: ResponseStatus::Ok,
            code: None,
            message: None,
        }
    }

    pub fn partial_facts(
        data: T,
        index_state: IndexState,
        message: impl Into<String>,
        truncated: bool,
    ) -> Self {
        Self {
            data,
            index_state,
            truncated,
            status: ResponseStatus::PartialFactsOnly,
            code: Some(codes::W_INTEL_PARTIAL_FACTS.to_string()),
            message: Some(message.into()),
        }
    }
}

/// Structured errors returned by [`ToolBackend`] implementations, mapped onto
/// protocol v1 tri-state envelopes and stable AIRA codes.
#[derive(Debug, Clone, Error)]
pub enum BackendError {
    #[error("invalid argument: {0}")]
    InvalidArgument(String),
    #[error("not a git project: {0}")]
    NotProject(String),
    #[error("not found: {0}")]
    NotFound(String),
    #[error("ambiguous: {0}")]
    Ambiguous(String),
    #[error("invalid config: {0}")]
    ConfigInvalid(String),
    #[error("index is currently building: {0}")]
    IndexBuilding(String),
    #[error("base index missing: {0}")]
    IndexMissing(String),
    #[error("unevaluated ({code}): {message}")]
    Unevaluated {
        code: String,
        message: String,
        /// `None` when the index was not looked at.
        index_state: Option<IndexState>,
    },
    #[error("repo plugin failed: {0}")]
    PluginFailed(String),
    #[error("internal error: {0}")]
    Internal(String),
}

impl BackendError {
    pub fn into_response(self, request_id: &str, elapsed_ms: u64) -> RpcResponse {
        match self {
            Self::InvalidArgument(msg) => {
                RpcResponse::error(request_id, codes::E_ARGUMENT_INVALID, msg, None, elapsed_ms)
            }
            Self::NotProject(msg) => {
                RpcResponse::error(request_id, codes::E_NOT_PROJECT, msg, None, elapsed_ms)
            }
            Self::NotFound(msg) => {
                RpcResponse::error(request_id, codes::E_NOT_FOUND, msg, None, elapsed_ms)
            }
            Self::Ambiguous(msg) => {
                let code = codes::E_SELECTOR_AMBIGUOUS;
                RpcResponse::error(request_id, code, msg, None, elapsed_ms)
            }
            Self::ConfigInvalid(msg) => {
                RpcResponse::error(request_id, codes::E_CONFIG_INVALID, msg, None, elapsed_ms)
            }
            Self::IndexBuilding(msg) => RpcResponse::unevaluated(
                request_id,
                codes::U_INTEL_INDEX_BUILDING,
                msg,
                Some(IndexState::building(None)),
                elapsed_ms,
            ),
            Self::IndexMissing(msg) => RpcResponse::unevaluated(
                request_id,
                codes::U_INTEL_INDEX_MISSING,
                msg,
                Some(IndexState::missing()),
                elapsed_ms,
            ),
            Self::Unevaluated {
                code,
                message,
                index_state,
            } => RpcResponse::unevaluated(request_id, code, message, index_state, elapsed_ms),
            Self::PluginFailed(msg) => RpcResponse::error(
                request_id,
                codes::E_INTEL_PLUGIN_FAILED,
                msg,
                None,
                elapsed_ms,
            ),
            Self::Internal(msg) => {
                RpcResponse::error(request_id, codes::E_INTEL_INTERNAL, msg, None, elapsed_ms)
            }
        }
    }
}

/// Clean execution seam consumed by [`crate::IntelServer`].
pub trait ToolBackend: Send + Sync {
    /// Whether a local GPU sidecar (`llm_url`/`embed_url`) is configured.
    fn gpu_configured(&self) -> bool {
        false
    }

    fn index_state(&self, scope: &WorktreeScope) -> Result<IndexState, BackendError>;

    fn sync(
        &self,
        scope: &WorktreeScope,
        params: &SyncParams,
    ) -> Result<BackendOutput<SyncData>, BackendError>;

    fn index(
        &self,
        scope: &WorktreeScope,
        params: &IndexParams,
    ) -> Result<BackendOutput<IndexData>, BackendError>;

    fn inspect(
        &self,
        scope: &WorktreeScope,
        params: &InspectParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<InspectResult>, BackendError>;

    fn docs(
        &self,
        scope: &WorktreeScope,
        params: &DocsParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<DocsResult>, BackendError>;

    fn impact(
        &self,
        scope: &WorktreeScope,
        params: &ImpactParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<ImpactResult>, BackendError>;

    fn diagnose(
        &self,
        scope: &WorktreeScope,
        params: &DiagnoseParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<DiagnoseResult>, BackendError>;

    fn scout(
        &self,
        scope: &WorktreeScope,
        params: &ScoutParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<VerifiedBrief>, BackendError>;

    fn embed(
        &self,
        _scope: &WorktreeScope,
        _params: &EmbedParams,
    ) -> Result<BackendOutput<EmbedResult>, BackendError> {
        Err(BackendError::Unevaluated {
            code: codes::U_INTEL_UNAVAILABLE.to_string(),
            message: "embedding pipeline is not available in this backend".to_string(),
            index_state: None,
        })
    }

    fn eval(
        &self,
        _scope: &WorktreeScope,
        _params: &EvalParams,
    ) -> Result<BackendOutput<Value>, BackendError> {
        Err(BackendError::Unevaluated {
            code: codes::U_INTEL_UNEVALUATED.to_string(),
            message: "eval runner not yet wired in this backend".to_string(),
            index_state: None,
        })
    }

    fn warm_cache(
        &self,
        _scope: &WorktreeScope,
        _params: &WarmCacheParams,
    ) -> Result<BackendOutput<Value>, BackendError> {
        Err(BackendError::Unevaluated {
            code: codes::U_INTEL_UNEVALUATED.to_string(),
            message: "verified cache warmer not yet wired in this backend".to_string(),
            index_state: None,
        })
    }
}

// ---------------------------------------------------------------------------
// Shared error mappers
// ---------------------------------------------------------------------------

fn map_store_error(store: &dyn IndexStore, scope: &WorktreeScope, err: StoreError) -> BackendError {
    match err {
        StoreError::IndexNotReady(msg) => match store.index_state(scope) {
            Ok(state) if state.status == IndexStatus::Building => BackendError::IndexBuilding(msg),
            _ => BackendError::IndexMissing(msg),
        },
        StoreError::NotFound(msg) => BackendError::NotFound(msg),
        StoreError::Parse(e) => BackendError::Internal(format!("parse error: {e}")),
        StoreError::Backend(msg) => BackendError::Internal(msg),
        StoreError::Io(e) => BackendError::Internal(format!("I/O error: {e}")),
        StoreError::DeadlineExceeded => BackendError::Unevaluated {
            code: codes::U_INTEL_TIMEOUT.to_string(),
            message: "the request deadline passed before anything was established".to_string(),
            // Reading the state can load the overlay, which there is no time for.
            index_state: None,
        },
    }
}

fn map_tool_error(store: &dyn IndexStore, scope: &WorktreeScope, err: ToolError) -> BackendError {
    match err {
        ToolError::InvalidArgument(msg) => BackendError::InvalidArgument(msg),
        ToolError::NotFound(msg) => BackendError::NotFound(msg),
        ToolError::Ambiguous(msg) => BackendError::Ambiguous(msg),
        ToolError::NotProject(msg) => BackendError::NotProject(msg),
        ToolError::ConfigInvalid(msg) => BackendError::ConfigInvalid(msg),
        ToolError::Unevaluated {
            code,
            message,
            index_state,
        } => BackendError::Unevaluated {
            code: code.to_string(),
            message,
            index_state: Some(index_state),
        },
        ToolError::Store(e) => map_store_error(store, scope, e),
        ToolError::Plugin(msg) => BackendError::PluginFailed(msg),
        ToolError::Io(e) => BackendError::Internal(format!("I/O error: {e}")),
        ToolError::Unimplemented(name) => BackendError::Unevaluated {
            code: codes::U_INTEL_UNEVALUATED.to_string(),
            message: format!("tool {name} not yet wired"),
            index_state: store.index_state(scope).ok(),
        },
    }
}

fn map_log_error(store: &dyn IndexStore, scope: &WorktreeScope, err: LogError) -> BackendError {
    match err {
        LogError::InvalidArgument(msg) => BackendError::InvalidArgument(msg),
        LogError::NotFound(msg) => BackendError::NotFound(msg),
        LogError::Plugin(msg) => BackendError::PluginFailed(msg),
        LogError::Store(e) => map_store_error(store, scope, e),
        LogError::Io(e) => BackendError::Internal(format!("I/O error: {e}")),
        LogError::Unimplemented(name) => BackendError::Unevaluated {
            code: codes::U_INTEL_UNEVALUATED.to_string(),
            message: format!("tool {name} not yet wired"),
            index_state: store.index_state(scope).ok(),
        },
    }
}

fn map_scout_error(store: &dyn IndexStore, scope: &WorktreeScope, err: ScoutError) -> BackendError {
    match err {
        ScoutError::Store(e) => map_store_error(store, scope, e),
        ScoutError::Verify(e) => BackendError::Internal(format!("verifier error: {e}")),
        ScoutError::Http(e) => BackendError::ConfigInvalid(format!("scout gpu/http config: {e}")),
        ScoutError::Cache(e) => BackendError::Internal(format!("scout cache error: {e}")),
        ScoutError::Unimplemented(name) => BackendError::Unevaluated {
            code: codes::U_INTEL_UNEVALUATED.to_string(),
            message: format!("tool {name} not yet wired"),
            index_state: store.index_state(scope).ok(),
        },
    }
}

fn map_scout_brief(
    brief: VerifiedBrief,
    state: IndexState,
) -> Result<BackendOutput<VerifiedBrief>, BackendError> {
    match brief.status {
        ResponseStatus::Ok => Ok(BackendOutput::ok(brief, state, false)),
        ResponseStatus::PartialFactsOnly => Ok(BackendOutput::partial_facts(
            brief,
            state,
            "scout degraded to verified deterministic facts only",
            false,
        )),
        ResponseStatus::Unevaluated => Err(BackendError::Unevaluated {
            code: codes::U_INTEL_UNEVALUATED.to_string(),
            message: "scout returned unevaluated status".to_string(),
            index_state: Some(state),
        }),
        ResponseStatus::Error => Err(BackendError::Internal(
            "scout returned error status".to_string(),
        )),
    }
}

// ---------------------------------------------------------------------------
// Generic trait-based WorkspaceBackend (preserved for DI & unit tests)
// ---------------------------------------------------------------------------

/// Trait-injected [`ToolBackend`] delegating to the workspace crate traits.
pub struct WorkspaceBackend {
    store: Arc<dyn IndexStore>,
    writer: Mutex<Option<Box<dyn IndexWriter>>>,
    tools: Arc<dyn DeterministicTools>,
    diagnoser: Arc<dyn LogDiagnoser>,
    verifier: Arc<dyn DraftVerifier>,
    scout: Arc<dyn ScoutEngine>,
    gpu_configured: bool,
}

impl std::fmt::Debug for WorkspaceBackend {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("WorkspaceBackend")
            .field("gpu_configured", &self.gpu_configured)
            .finish()
    }
}

impl WorkspaceBackend {
    pub fn new(
        store: Arc<dyn IndexStore>,
        writer: Option<Box<dyn IndexWriter>>,
        tools: Arc<dyn DeterministicTools>,
        diagnoser: Arc<dyn LogDiagnoser>,
        verifier: Arc<dyn DraftVerifier>,
        scout: Arc<dyn ScoutEngine>,
        gpu_configured: bool,
    ) -> Self {
        Self {
            store,
            writer: Mutex::new(writer),
            tools,
            diagnoser,
            verifier,
            scout,
            gpu_configured,
        }
    }

    /// Construct a backend wired to the Wave 0 crate stubs.
    pub fn with_stubs() -> Self {
        Self::new(
            Arc::new(StubStore),
            None,
            Arc::new(StubTools),
            Arc::new(StubDiagnoser),
            Arc::new(StubVerifier),
            Arc::new(StubScout),
            false,
        )
    }

    fn current_index_state(&self, scope: &WorktreeScope) -> IndexState {
        self.store
            .index_state(scope)
            .unwrap_or_else(|_| IndexState::error())
    }
}

impl Default for WorkspaceBackend {
    fn default() -> Self {
        Self::with_stubs()
    }
}

impl ToolBackend for WorkspaceBackend {
    fn gpu_configured(&self) -> bool {
        self.gpu_configured
    }

    fn index_state(&self, scope: &WorktreeScope) -> Result<IndexState, BackendError> {
        self.store
            .index_state(scope)
            .map_err(|e| map_store_error(self.store.as_ref(), scope, e))
    }

    fn sync(
        &self,
        scope: &WorktreeScope,
        params: &SyncParams,
    ) -> Result<BackendOutput<SyncData>, BackendError> {
        let mut guard = self
            .writer
            .lock()
            .map_err(|_| BackendError::Internal("index writer mutex poisoned".to_string()))?;
        let Some(writer) = guard.as_mut() else {
            return Err(BackendError::Unevaluated {
                code: codes::U_INTEL_UNEVALUATED.to_string(),
                message: "index writer not yet wired".to_string(),
                index_state: Some(self.current_index_state(scope)),
            });
        };
        let state = writer
            .sync(scope, params.force)
            .map_err(|e| map_store_error(self.store.as_ref(), scope, e))?;
        let data = SyncData {
            base_sha: state.base_sha.clone(),
            ..SyncData::default()
        };
        Ok(BackendOutput::ok(data, state, false))
    }

    fn index(
        &self,
        scope: &WorktreeScope,
        params: &IndexParams,
    ) -> Result<BackendOutput<IndexData>, BackendError> {
        let mut guard = self
            .writer
            .lock()
            .map_err(|_| BackendError::Internal("index writer mutex poisoned".to_string()))?;
        let Some(writer) = guard.as_mut() else {
            return Err(BackendError::Unevaluated {
                code: codes::U_INTEL_UNEVALUATED.to_string(),
                message: "index writer not yet wired".to_string(),
                index_state: Some(self.current_index_state(scope)),
            });
        };
        let state = writer
            .sync(scope, params.force)
            .map_err(|e| map_store_error(self.store.as_ref(), scope, e))?;
        let scip_edges_ingested = if let Some(ref scip_path) = params.scip_path {
            writer
                .ingest_scip_file(scope, Path::new(scip_path))
                .map_err(|e| map_store_error(self.store.as_ref(), scope, e))?
        } else {
            0
        };
        let data = IndexData {
            base_sha: state.base_sha.clone(),
            scip_edges_ingested,
            ..IndexData::default()
        };
        Ok(BackendOutput::ok(data, state, false))
    }

    fn inspect(
        &self,
        scope: &WorktreeScope,
        params: &InspectParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<InspectResult>, BackendError> {
        let mut effective = params.clone();
        if effective.budget_tokens.is_none() {
            effective.budget_tokens = budget_tokens;
        }
        let result = self
            .tools
            .inspect(self.store.as_ref(), scope, &effective)
            .map_err(|e| map_tool_error(self.store.as_ref(), scope, e))?;
        let state = self.current_index_state(scope);
        Ok(BackendOutput::ok(result, state, false))
    }

    fn docs(
        &self,
        scope: &WorktreeScope,
        params: &DocsParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<DocsResult>, BackendError> {
        let mut effective = params.clone();
        if effective.budget_tokens.is_none() {
            effective.budget_tokens = budget_tokens;
        }
        let result = self
            .tools
            .docs(self.store.as_ref(), scope, &effective)
            .map_err(|e| map_tool_error(self.store.as_ref(), scope, e))?;
        let state = self.current_index_state(scope);
        Ok(BackendOutput::ok(result, state, false))
    }

    fn impact(
        &self,
        scope: &WorktreeScope,
        params: &ImpactParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<ImpactResult>, BackendError> {
        let mut effective = params.clone();
        if effective.budget_tokens.is_none() {
            effective.budget_tokens = budget_tokens;
        }
        let result = self
            .tools
            .impact(self.store.as_ref(), scope, &effective)
            .map_err(|e| map_tool_error(self.store.as_ref(), scope, e))?;
        let state = self.current_index_state(scope);
        Ok(BackendOutput::ok(result, state, false))
    }

    fn diagnose(
        &self,
        scope: &WorktreeScope,
        params: &DiagnoseParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<DiagnoseResult>, BackendError> {
        let mut effective = params.clone();
        if effective.budget_tokens.is_none() {
            effective.budget_tokens = budget_tokens;
        }
        let result = self
            .diagnoser
            .diagnose(self.store.as_ref(), scope, &effective)
            .map_err(|e| map_log_error(self.store.as_ref(), scope, e))?;
        let state = self.current_index_state(scope);
        Ok(BackendOutput::ok(result, state, false))
    }

    fn scout(
        &self,
        scope: &WorktreeScope,
        params: &ScoutParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<VerifiedBrief>, BackendError> {
        let mut effective = params.clone();
        if effective.max_tokens.is_none() {
            effective.max_tokens = budget_tokens;
        }
        let brief = self
            .scout
            .scout(
                self.store.as_ref(),
                self.verifier.as_ref(),
                scope,
                &effective,
            )
            .map_err(|e| map_scout_error(self.store.as_ref(), scope, e))?;
        let state = self.current_index_state(scope);
        map_scout_brief(brief, state)
    }
}

// ---------------------------------------------------------------------------
// Production wired LiveBackend (Wave 2 full stack)
// ---------------------------------------------------------------------------

/// Adapter exposing [`SqliteIndexStore`]'s persisted [`EmbeddingStore`] through
/// `intel-scout`'s [`VectorIndex`] trait for a given [`WorktreeScope`].
struct SqliteVectorIndexAdapter {
    store: Arc<SqliteIndexStore>,
    scope: WorktreeScope,
    embed_model: Option<String>,
}

impl VectorIndex for SqliteVectorIndexAdapter {
    fn upsert_f32(&self, item: VectorItem, vector: &[f32]) {
        let rec = EmbeddingRecord {
            key: item.id,
            path: Some(item.path),
            kind: item.kind,
            blob_sha: None,
            model: "default".to_string(),
            encoding: VectorEncoding::F32,
            vector: vector.to_vec(),
        };
        let _ = self.store.upsert_embedding(&self.scope, &rec);
    }

    fn upsert_f16(&self, item: VectorItem, vector_f16: &[u16]) {
        let vector: Vec<f32> = vector_f16
            .iter()
            .copied()
            .map(intel_scout::f16_to_f32)
            .collect();
        let rec = EmbeddingRecord {
            key: item.id,
            path: Some(item.path),
            kind: item.kind,
            blob_sha: None,
            model: "default".to_string(),
            encoding: VectorEncoding::F16,
            vector,
        };
        let _ = self.store.upsert_embedding(&self.scope, &rec);
    }

    fn search(
        &self,
        query_vec: &[f32],
        top_k: usize,
        scope_glob: Option<&str>,
    ) -> Vec<ScoredVectorHit> {
        let matches = self
            .store
            .search_embeddings_for_model(
                &self.scope,
                query_vec,
                None,
                self.embed_model.as_deref(),
                top_k.saturating_mul(2).max(top_k),
            )
            .unwrap_or_default();
        let wt_root = Path::new(&self.scope.worktree_dir);
        let mut doc_cache: HashMap<String, Vec<intel_proto::DocSection>> = HashMap::new();
        let mut sym_cache: HashMap<String, Vec<intel_proto::SymbolRecord>> = HashMap::new();

        matches
            .into_iter()
            .filter_map(|m| {
                let path = intel_proto::normalize_rel_path(m.path.as_deref()?);
                if path.is_empty() {
                    return None;
                }
                if !intel_scout::path_in_scope(&path, scope_glob) {
                    return None;
                }
                // Filter out paths deleted or escaping outside the caller's live worktree.
                if !intel_verify::resolve_worktree_path(wt_root, &path)
                    .is_some_and(|full| full.is_file())
                {
                    return None;
                }

                let (id, start_line, end_line, preview) =
                    if !m.canonical_key.is_empty() && m.start_line > 0 {
                        (
                            m.canonical_key,
                            m.start_line,
                            m.end_line.max(m.start_line),
                            m.snippet.or(m.title).unwrap_or_default(),
                        )
                    } else {
                        self.enrich_vector_hit_metadata(
                            &m.key,
                            &m.kind,
                            &path,
                            &mut doc_cache,
                            &mut sym_cache,
                        )
                    };

                Some(ScoredVectorHit {
                    item: VectorItem {
                        id,
                        path,
                        start_line,
                        end_line,
                        kind: m.kind,
                        preview,
                    },
                    score: m.score,
                })
            })
            .take(top_k)
            .collect()
    }

    fn len(&self) -> usize {
        self.store.count_embeddings(&self.scope).unwrap_or(0)
    }
}

impl SqliteVectorIndexAdapter {
    fn enrich_vector_hit_metadata(
        &self,
        raw_key: &str,
        kind: &str,
        path: &str,
        doc_cache: &mut HashMap<String, Vec<intel_proto::DocSection>>,
        sym_cache: &mut HashMap<String, Vec<intel_proto::SymbolRecord>>,
    ) -> (String, u32, u32, String) {
        if kind == "doc" || raw_key.starts_with("doc:") {
            let sections = doc_cache.entry(path.to_string()).or_insert_with(|| {
                self.store
                    .doc_sections(&self.scope, path)
                    .unwrap_or_default()
            });
            let matched = sections
                .iter()
                .find(|sec| {
                    raw_key == format!("doc:{}:{}:{}", sec.path, sec.start_line, sec.slug)
                        || raw_key == format!("doc:{}:{}", sec.path, sec.slug)
                        || (!sec.slug.is_empty() && raw_key.ends_with(&format!(":{}", sec.slug)))
                })
                .or_else(|| (sections.len() == 1).then(|| &sections[0]));
            if let Some(sec) = matched {
                let start = sec.start_line.max(1);
                let end = sec.end_line.max(start);
                let canonical_id = format!("doc:{}:{}:{}", sec.path, start, sec.slug);
                return (canonical_id, start, end, sec.heading.clone());
            }
        } else if kind == "ledger" || raw_key.starts_with("ledger:") {
            let lid = raw_key.strip_prefix("ledger:").unwrap_or(raw_key);
            if let Ok(Some(entry)) = self.store.ledger_entry(&self.scope, lid) {
                let end = self
                    .store
                    .read_worktree_lines(&self.scope, path, 1, 60)
                    .ok()
                    .map(|sl| sl.end_line.max(1))
                    .unwrap_or(1);
                let preview = match entry
                    .body_excerpt
                    .as_deref()
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                {
                    Some(excerpt) => format!("{}: {excerpt}", entry.title),
                    None => entry.title,
                };
                return (format!("ledger:{}", entry.id), 1, end, preview);
            }
        } else if kind == "symbol" || raw_key.starts_with("sym:") {
            let syms = sym_cache.entry(path.to_string()).or_insert_with(|| {
                self.store
                    .symbols_in_file(&self.scope, path)
                    .unwrap_or_default()
            });
            let matched = syms.iter().find(|sym| {
                raw_key == format!("sym:{}", sym.id)
                    || raw_key == format!("sym:{}:{}:{}", sym.file, sym.start_line, sym.id)
                    || raw_key.ends_with(&format!(":{}", sym.name))
            });
            if let Some(sym) = matched {
                let start = sym.start_line.max(1);
                let end = sym.end_line.max(start);
                let preview = sym
                    .signature
                    .clone()
                    .unwrap_or_else(|| sym.qualified_name.clone());
                let canonical_id = format!("sym:{}:{}:{}", sym.file, start, sym.id);
                return (canonical_id, start, end, preview);
            }
        }

        if let Ok(slice) = self.store.read_worktree_lines(&self.scope, path, 1, 20) {
            let end = slice.end_line.max(1);
            let first_line = slice
                .content
                .lines()
                .map(str::trim)
                .find(|l| !l.is_empty())
                .unwrap_or_default()
                .to_string();
            return (raw_key.to_string(), 1, end, first_line);
        }
        (raw_key.to_string(), 1, 1, String::new())
    }
}

/// Full production [`ToolBackend`] wiring one shared `SqliteIndexStore`
/// (with per-RPC overlay snapshot scoping), `ToolsEngine`, `intel_log::handle_diagnose`,
/// `MechanicalVerifier`, `LocalScoutEngine` (with shared `VerifiedBriefCache` + SQLite
/// persistence and shared `GpuSlotPool`), `run_pr_eval`, and `warm_cache`.
pub struct LiveBackend {
    store: Arc<SqliteIndexStore>,
    embed_source: Arc<dyn EmbedChunkSource>,
    tools: ToolsEngine,
    verified_cache: Arc<VerifiedBriefCache>,
    slot_pools: Mutex<HashMap<usize, Arc<GpuSlotPool>>>,
    auto_sync: Arc<AutoSyncController>,
    enable_auto_sync: bool,
    gpu_configured: AtomicBool,
}

impl std::fmt::Debug for LiveBackend {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("LiveBackend")
            .field("enable_auto_sync", &self.enable_auto_sync)
            .field(
                "gpu_configured",
                &self.gpu_configured.load(Ordering::Relaxed),
            )
            .finish()
    }
}

impl Default for LiveBackend {
    fn default() -> Self {
        Self::new()
    }
}

fn load_intel_config_from_dir_with_env<F>(
    worktree_dir: &Path,
    get_env: F,
) -> Result<IntelConfig, BackendError>
where
    F: FnMut(&str) -> Option<String>,
{
    let cfg_path = worktree_dir.join(".aira").join("config");
    let mut intel = if cfg_path.is_file() {
        let raw = fs::read_to_string(&cfg_path).map_err(|e| {
            BackendError::ConfigInvalid(format!("failed to read {}: {e}", cfg_path.display()))
        })?;
        let subset: AiraConfigSubset = serde_json::from_str(&raw).map_err(|e| {
            BackendError::ConfigInvalid(format!("invalid {}: {e}", cfg_path.display()))
        })?;
        subset.intel.unwrap_or_default()
    } else {
        IntelConfig::default()
    };
    intel
        .apply_gpu_env_overrides_from(get_env)
        .map_err(|e| BackendError::ConfigInvalid(e.to_string()))?;
    intel
        .validate()
        .map_err(|e| BackendError::ConfigInvalid(e.to_string()))?;
    Ok(intel)
}

fn probe_cwd_gpu_configured() -> bool {
    let mut intel = IntelConfig::default();
    if let Ok(cwd) = std::env::current_dir() {
        let mut cur = cwd.as_path();
        loop {
            let cfg_path = cur.join(".aira").join("config");
            if cfg_path.is_file() {
                if let Ok(raw) = fs::read_to_string(&cfg_path) {
                    if let Ok(subset) = serde_json::from_str::<AiraConfigSubset>(&raw) {
                        if let Some(cfg) = subset.intel {
                            intel = cfg;
                        }
                    }
                }
                break;
            }
            let Some(parent) = cur.parent() else {
                break;
            };
            cur = parent;
        }
    }
    if intel.apply_gpu_env_overrides().is_err() {
        return false;
    }
    intel.gpu.llm_url.is_some() || intel.gpu.embed_url.is_some()
}

impl LiveBackend {
    /// Creates a production backend storing per-repo SQLite DBs under the
    /// default XDG cache directory (`$XDG_CACHE_HOME/aira/intel/`).
    pub fn new() -> Self {
        let store = Arc::new(SqliteIndexStore::new());
        let embed_source: Arc<dyn EmbedChunkSource> =
            Arc::new(SqliteEmbedSource::new(Arc::clone(&store)));
        Self {
            store,
            embed_source,
            tools: ToolsEngine::default(),
            verified_cache: Arc::new(VerifiedBriefCache::new()),
            slot_pools: Mutex::new(HashMap::new()),
            auto_sync: Arc::new(AutoSyncController::default()),
            enable_auto_sync: false,
            gpu_configured: AtomicBool::new(probe_cwd_gpu_configured()),
        }
    }

    /// Creates a backend storing per-repo SQLite DBs under `cache_dir`.
    pub fn with_cache_dir(cache_dir: impl Into<PathBuf>) -> Self {
        let store = Arc::new(SqliteIndexStore::with_cache_dir(cache_dir));
        let embed_source: Arc<dyn EmbedChunkSource> =
            Arc::new(SqliteEmbedSource::new(Arc::clone(&store)));
        Self {
            store,
            embed_source,
            tools: ToolsEngine::default(),
            verified_cache: Arc::new(VerifiedBriefCache::new()),
            slot_pools: Mutex::new(HashMap::new()),
            auto_sync: Arc::new(AutoSyncController::default()),
            enable_auto_sync: false,
            gpu_configured: AtomicBool::new(probe_cwd_gpu_configured()),
        }
    }

    /// Creates a backend backed by a single explicit SQLite file path.
    pub fn with_db_path(db_path: impl Into<PathBuf>) -> Self {
        let store = Arc::new(SqliteIndexStore::with_db_path(db_path));
        let embed_source: Arc<dyn EmbedChunkSource> =
            Arc::new(SqliteEmbedSource::new(Arc::clone(&store)));
        Self {
            store,
            embed_source,
            tools: ToolsEngine::default(),
            verified_cache: Arc::new(VerifiedBriefCache::new()),
            slot_pools: Mutex::new(HashMap::new()),
            auto_sync: Arc::new(AutoSyncController::default()),
            enable_auto_sync: false,
            gpu_configured: AtomicBool::new(probe_cwd_gpu_configured()),
        }
    }

    /// Enables or disables debounced background auto-sync on read RPCs.
    ///
    /// Defaults to `false` so one-shot `--direct` CLI invocations never spawn
    /// a background sync thread that could be terminated mid-flight on process
    /// exit (leaving `meta.status = 'building'`). Long-lived `aira-intel serve`
    /// daemons explicitly opt in with `.with_auto_sync(true)`.
    pub fn with_auto_sync(mut self, enabled: bool) -> Self {
        self.enable_auto_sync = enabled;
        self
    }

    pub fn is_auto_sync_enabled(&self) -> bool {
        self.enable_auto_sync
    }

    pub fn with_embed_source(mut self, source: Arc<dyn EmbedChunkSource>) -> Self {
        self.embed_source = source;
        self
    }

    pub fn with_gpu_configured(self, configured: bool) -> Self {
        self.gpu_configured.store(configured, Ordering::Relaxed);
        self
    }

    pub fn store(&self) -> &Arc<SqliteIndexStore> {
        &self.store
    }

    pub fn auto_sync_controller(&self) -> &Arc<AutoSyncController> {
        &self.auto_sync
    }

    fn stamp_index_state(&self, scope: &WorktreeScope, mut state: IndexState) -> IndexState {
        // `syncing` reflects in-memory single-flight execution ONLY — never a stale persisted
        // `meta.status = 'building'` row left behind by an interrupted first build.
        state.syncing = self.auto_sync.is_in_flight(&scope.repo_common_dir);
        state
    }

    fn map_live_tool_error(&self, scope: &WorktreeScope, err: ToolError) -> BackendError {
        let mut mapped = map_tool_error(self.store.as_ref(), scope, err);
        if let BackendError::Unevaluated {
            ref mut message,
            index_state: Some(ref mut index_state),
            ..
        } = mapped
        {
            let was_in_flight = self.auto_sync.is_in_flight(&scope.repo_common_dir);
            self.maybe_trigger_auto_sync(scope, index_state);
            *index_state = self.stamp_index_state(scope, index_state.clone());
            if index_state.status == IndexStatus::Building && !index_state.syncing && !was_in_flight
            {
                *message = "previous base index build was interrupted and no sync is active; run `aira intel sync` to rebuild".to_string();
            }
        }
        mapped
    }

    fn default_branch_sync_scope(scope: &WorktreeScope, default_sha: &str) -> WorktreeScope {
        let common_path = Path::new(&scope.repo_common_dir);
        if common_path.file_name().and_then(|s| s.to_str()) == Some(".git") {
            if let Some(main_root) = common_path.parent().filter(|p| p.is_dir()) {
                if git::head_sha(main_root).ok().as_deref() == Some(default_sha) {
                    return WorktreeScope::new(
                        scope.repo_common_dir.clone(),
                        main_root.display().to_string(),
                    );
                }
            }
        }
        scope.clone()
    }

    fn maybe_trigger_auto_sync(&self, scope: &WorktreeScope, index_state: &IndexState) {
        if !self.enable_auto_sync {
            return;
        }
        let store = Arc::clone(&self.store);
        let scope_owned = scope.clone();
        let common_path = PathBuf::from(&scope.repo_common_dir);
        let resolved_default = Arc::new(Mutex::new(None::<String>));
        let resolved_for_lookup = Arc::clone(&resolved_default);

        self.auto_sync.maybe_spawn_with_result(
            &scope.repo_common_dir,
            index_state,
            move || {
                let sha = resolve_default_branch_sha(&common_path);
                if let Ok(mut slot) = resolved_for_lookup.lock() {
                    *slot = sha.clone();
                }
                sha
            },
            AutoSyncController::is_enabled(),
            move || {
                let target_scope = resolved_default
                    .lock()
                    .ok()
                    .and_then(|g| g.clone())
                    .map(|sha| Self::default_branch_sync_scope(&scope_owned, &sha))
                    .unwrap_or_else(|| scope_owned.clone());
                let res = store
                    .sync_with_report_shared(&target_scope, false)
                    .map_err(|e| map_store_error(store.as_ref(), &target_scope, e));
                Some(res)
            },
        );
    }

    fn shared_slot_pool(&self, max_slots: usize) -> Arc<GpuSlotPool> {
        let slots = max_slots.max(1);
        let mut guard = self.slot_pools.lock().expect("slot_pools lock");
        Arc::clone(
            guard
                .entry(slots)
                .or_insert_with(|| GpuSlotPool::new(slots)),
        )
    }

    fn load_worktree_config(&self, scope: &WorktreeScope) -> Result<IntelConfig, BackendError> {
        let intel = load_intel_config_from_dir_with_env(Path::new(&scope.worktree_dir), |k| {
            env::var(k).ok()
        })?;
        self.gpu_configured.store(
            intel.gpu.llm_url.is_some() || intel.gpu.embed_url.is_some(),
            Ordering::Relaxed,
        );
        Ok(intel)
    }

    fn lookup_sqlite_verified_cache(
        &self,
        scope: &WorktreeScope,
        cache_key: &str,
        max_tokens: u32,
    ) -> Option<VerifiedBrief> {
        let entry = self
            .store
            .get_verified_cache(scope, cache_key)
            .ok()
            .flatten()?;
        let wt_root = Path::new(&scope.worktree_dir);
        for (rel_path, expected_sha) in &entry.cited_blobs {
            let live_sha = intel_verify::resolve_worktree_path(wt_root, rel_path)
                .and_then(|p| fs::read(p).ok())
                .map(|bytes| git_blob_sha(&bytes));
            if live_sha.as_deref() != Some(expected_sha.as_str()) {
                let _ = self
                    .store
                    .invalidate_verified_cache_by_blob(scope, expected_sha);
                return None;
            }
        }
        let brief: VerifiedBrief = serde_json::from_str(&entry.brief_json).ok()?;
        if brief.status == ResponseStatus::Ok && brief.budget_tokens_used <= max_tokens {
            Some(brief)
        } else {
            None
        }
    }

    fn persist_verified_brief(
        &self,
        scope: &WorktreeScope,
        cache_key: &str,
        brief: &VerifiedBrief,
    ) {
        if brief.status != ResponseStatus::Ok {
            return;
        }
        let wt_root = Path::new(&scope.worktree_dir);
        let Ok(cited_blobs) = compute_cited_blobs(wt_root, brief) else {
            return;
        };
        let Ok(brief_json) = serde_json::to_string(brief) else {
            return;
        };
        let now = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_secs() as i64)
            .unwrap_or(0);
        let entry = VerifiedCacheEntry {
            key: cache_key.to_string(),
            cited_blobs,
            brief_json,
            created_at: now,
        };
        let _ = self.store.put_verified_cache(scope, &entry);
    }

    fn require_ready_index(&self, scope: &WorktreeScope) -> Result<IndexState, BackendError> {
        let raw_state = self
            .store
            .index_state(scope)
            .map_err(|e| map_store_error(self.store.as_ref(), scope, e))?;
        let was_in_flight = self.auto_sync.is_in_flight(&scope.repo_common_dir);
        if !raw_state.complete {
            self.maybe_trigger_auto_sync(scope, &raw_state);
        }
        let state = self.stamp_index_state(scope, raw_state);
        match state.status {
            IndexStatus::Ready if state.complete => Ok(state),
            IndexStatus::Building => {
                let msg = if !state.syncing && !was_in_flight {
                    "previous base index build was interrupted and no sync is active; run `aira-intel sync` to rebuild".to_string()
                } else {
                    "base index build is currently in progress".to_string()
                };
                Err(BackendError::Unevaluated {
                    code: codes::U_INTEL_INDEX_BUILDING.to_string(),
                    message: msg,
                    index_state: Some(state),
                })
            }
            IndexStatus::Missing => Err(BackendError::IndexMissing(
                "base index has not been built; run `aira-intel sync` or `aira-intel index`"
                    .to_string(),
            )),
            _ => Err(BackendError::Unevaluated {
                code: codes::U_INTEL_UNEVALUATED.to_string(),
                message: format!("index is not complete (status={:?})", state.status),
                index_state: Some(state),
            }),
        }
    }

    fn current_index_state(&self, scope: &WorktreeScope) -> IndexState {
        let state = self
            .store
            .index_state(scope)
            .unwrap_or_else(|_| IndexState::error());
        self.stamp_index_state(scope, state)
    }
}

impl ToolBackend for LiveBackend {
    fn gpu_configured(&self) -> bool {
        self.gpu_configured.load(Ordering::Relaxed)
    }

    fn index_state(&self, scope: &WorktreeScope) -> Result<IndexState, BackendError> {
        let _ = self.load_worktree_config(scope);
        let state = self
            .store
            .index_state(scope)
            .map_err(|e| map_store_error(self.store.as_ref(), scope, e))?;
        if !state.complete {
            self.maybe_trigger_auto_sync(scope, &state);
        }
        Ok(self.stamp_index_state(scope, state))
    }

    fn sync(
        &self,
        scope: &WorktreeScope,
        params: &SyncParams,
    ) -> Result<BackendOutput<SyncData>, BackendError> {
        let _ = self.load_worktree_config(scope)?;
        let (leader_state, report) =
            self.auto_sync
                .run_or_join_sync(&scope.repo_common_dir, params.force, || {
                    self.store
                        .sync_with_report_shared(scope, params.force)
                        .map_err(|e| map_store_error(self.store.as_ref(), scope, e))
                })?;
        // Refresh caller-scoped `overlay_files` in case this caller joined a sync
        // initiated from another worktree sharing the same `repo_common_dir`.
        let caller_state = self.store.index_state(scope).unwrap_or(leader_state);
        Ok(BackendOutput::ok(
            report,
            self.stamp_index_state(scope, caller_state),
            false,
        ))
    }

    fn index(
        &self,
        scope: &WorktreeScope,
        params: &IndexParams,
    ) -> Result<BackendOutput<IndexData>, BackendError> {
        let _ = self.load_worktree_config(scope)?;
        let (state, data) =
            self.auto_sync
                .run_exclusive_sync_op(&scope.repo_common_dir, params.force, || {
                    let (state, report) =
                        self.store
                            .sync_with_report_shared(scope, params.force)
                            .map_err(|e| map_store_error(self.store.as_ref(), scope, e))?;
                    let scip_edges_ingested = if let Some(ref scip_path) = params.scip_path {
                        self.store
                            .ingest_scip_file_shared(scope, Path::new(scip_path))
                            .map_err(|e| map_store_error(self.store.as_ref(), scope, e))?
                    } else {
                        0
                    };
                    let data = IndexData {
                        base_sha: report.base_sha.or_else(|| state.base_sha.clone()),
                        files_indexed: report.files_indexed,
                        files_skipped: report.files_skipped,
                        symbols_indexed: report.symbols_indexed,
                        edges_indexed: report.edges_indexed,
                        scip_edges_ingested,
                    };
                    Ok((state, data))
                })?;
        Ok(BackendOutput::ok(
            data,
            self.stamp_index_state(scope, state),
            false,
        ))
    }

    fn inspect(
        &self,
        scope: &WorktreeScope,
        params: &InspectParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<InspectResult>, BackendError> {
        let _overlay_guard = self.store.begin_rpc_overlay_scope();
        let mut effective = params.clone();
        if effective.budget_tokens.is_none() {
            effective.budget_tokens = budget_tokens;
        }
        let outcome = self
            .tools
            .inspect_outcome(self.store.as_ref(), scope, &effective)
            .map_err(|e| self.map_live_tool_error(scope, e))?;
        self.maybe_trigger_auto_sync(scope, &outcome.index_state);
        let state = self.stamp_index_state(scope, outcome.index_state);
        Ok(BackendOutput {
            data: outcome.data,
            index_state: state,
            truncated: outcome.truncated,
            status: outcome.status,
            code: outcome.code.map(str::to_string),
            message: outcome.message,
        })
    }

    fn docs(
        &self,
        scope: &WorktreeScope,
        params: &DocsParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<DocsResult>, BackendError> {
        let _overlay_guard = self.store.begin_rpc_overlay_scope();
        let mut effective = params.clone();
        if effective.budget_tokens.is_none() {
            effective.budget_tokens = budget_tokens;
        }
        let outcome = self
            .tools
            .docs_outcome(self.store.as_ref(), scope, &effective)
            .map_err(|e| self.map_live_tool_error(scope, e))?;
        self.maybe_trigger_auto_sync(scope, &outcome.index_state);
        let state = self.stamp_index_state(scope, outcome.index_state);
        Ok(BackendOutput {
            data: outcome.data,
            index_state: state,
            truncated: outcome.truncated,
            status: outcome.status,
            code: outcome.code.map(str::to_string),
            message: outcome.message,
        })
    }

    fn impact(
        &self,
        scope: &WorktreeScope,
        params: &ImpactParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<ImpactResult>, BackendError> {
        let _overlay_guard = self.store.begin_rpc_overlay_scope();
        let mut effective = params.clone();
        if effective.budget_tokens.is_none() {
            effective.budget_tokens = budget_tokens;
        }
        let outcome = self
            .tools
            .impact_outcome(self.store.as_ref(), scope, &effective)
            .map_err(|e| self.map_live_tool_error(scope, e))?;
        self.maybe_trigger_auto_sync(scope, &outcome.index_state);
        let state = self.stamp_index_state(scope, outcome.index_state);
        Ok(BackendOutput {
            data: outcome.data,
            index_state: state,
            truncated: outcome.truncated,
            status: outcome.status,
            code: outcome.code.map(str::to_string),
            message: outcome.message,
        })
    }

    fn diagnose(
        &self,
        scope: &WorktreeScope,
        params: &DiagnoseParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<DiagnoseResult>, BackendError> {
        let _overlay_guard = self.store.begin_rpc_overlay_scope();
        let config = self.load_worktree_config(scope)?;
        let mut effective = params.clone();
        if effective.budget_tokens.is_none() {
            effective.budget_tokens = budget_tokens;
        }
        let resp = handle_diagnose(self.store.as_ref(), scope, &config, effective)
            .map_err(|e| map_log_error(self.store.as_ref(), scope, e))?;
        let raw_state = self.current_index_state(scope);
        self.maybe_trigger_auto_sync(scope, &raw_state);
        let state = self.stamp_index_state(scope, raw_state);
        Ok(BackendOutput {
            data: resp.result,
            index_state: state,
            truncated: resp.truncated,
            status: resp.status,
            code: resp.code,
            message: resp.message,
        })
    }

    fn scout(
        &self,
        scope: &WorktreeScope,
        params: &ScoutParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<VerifiedBrief>, BackendError> {
        let _overlay_guard = self.store.begin_rpc_overlay_scope();
        let state = self.require_ready_index(scope)?;
        let config = self.load_worktree_config(scope)?;
        let mut effective = params.clone();
        if effective.max_tokens.is_none() {
            effective.max_tokens = budget_tokens;
        }
        let max_tokens = effective
            .max_tokens
            .unwrap_or(DEFAULT_SCOUT_MAX_TOKENS)
            .min(MAX_BUDGET_TOKENS);
        let cache_key = format!(
            "{}::{}",
            effective.scope.as_deref().unwrap_or("*"),
            effective.question.trim()
        );

        // Check in-memory and SQLite persisted verified caches before calling GPU/retrieval.
        if let Some(cached) = self.verified_cache.get(scope, &cache_key) {
            if cached.budget_tokens_used <= max_tokens {
                return map_scout_brief(cached, self.stamp_index_state(scope, state));
            }
        }
        if let Some(cached) = self.lookup_sqlite_verified_cache(scope, &cache_key, max_tokens) {
            let _ = self.verified_cache.insert_verified(
                self.store.as_ref(),
                scope,
                &config,
                cache_key.clone(),
                cached.clone(),
                max_tokens,
            );
            return map_scout_brief(cached, self.stamp_index_state(scope, state));
        }

        let verifier = MechanicalVerifier::new(config.clone());
        let adapter: Arc<dyn VectorIndex> = Arc::new(SqliteVectorIndexAdapter {
            store: Arc::clone(&self.store),
            scope: scope.clone(),
            embed_model: config.gpu.embed_model.clone(),
        });
        let slot_pool = self.shared_slot_pool(config.gpu.effective_max_slots());
        let engine = LocalScoutEngine::new(config)
            .map_err(|e| map_scout_error(self.store.as_ref(), scope, e))?
            .with_vector_index(adapter)
            .with_cache(Arc::clone(&self.verified_cache))
            .with_slot_pool(slot_pool);
        let brief = engine
            .scout_with_cache_key(
                self.store.as_ref(),
                &verifier,
                scope,
                &effective,
                Some(&cache_key),
            )
            .map_err(|e| map_scout_error(self.store.as_ref(), scope, e))?;
        self.persist_verified_brief(scope, &cache_key, &brief);
        self.maybe_trigger_auto_sync(scope, &state);
        map_scout_brief(brief, self.stamp_index_state(scope, state))
    }

    fn embed(
        &self,
        scope: &WorktreeScope,
        params: &EmbedParams,
    ) -> Result<BackendOutput<EmbedResult>, BackendError> {
        let (leader_state, result) =
            self.auto_sync
                .run_or_join_embed(&scope.repo_common_dir, params, || {
                    let _overlay_guard = self.store.begin_rpc_overlay_scope();
                    let state = self.require_ready_index(scope)?;
                    let config = self.load_worktree_config(scope)?;
                    let result = run_embed(
                        self.embed_source.as_ref(),
                        scope,
                        &config,
                        params,
                        state.clone(),
                    )?;
                    Ok((state, result))
                })?;
        let caller_state = self.store.index_state(scope).unwrap_or(leader_state);
        Ok(BackendOutput::ok(
            result,
            self.stamp_index_state(scope, caller_state),
            false,
        ))
    }

    fn eval(
        &self,
        scope: &WorktreeScope,
        params: &EvalParams,
    ) -> Result<BackendOutput<Value>, BackendError> {
        let _overlay_guard = self.store.begin_rpc_overlay_scope();
        let state = self.require_ready_index(scope)?;
        let config = self.load_worktree_config(scope)?;
        let limit = params.limit.unwrap_or(10).clamp(1, 200);
        let cases = collect_pr_eval_cases(scope, params.base_ref.as_deref(), limit)?;
        let verifier = MechanicalVerifier::new(config.clone());
        let adapter: Arc<dyn VectorIndex> = Arc::new(SqliteVectorIndexAdapter {
            store: Arc::clone(&self.store),
            scope: scope.clone(),
            embed_model: config.gpu.embed_model.clone(),
        });
        let slot_pool = self.shared_slot_pool(config.gpu.effective_max_slots());
        let engine = LocalScoutEngine::new(config)
            .map_err(|e| map_scout_error(self.store.as_ref(), scope, e))?
            .with_vector_index(adapter)
            .with_slot_pool(slot_pool);
        let report =
            run_pr_eval_with_engine(&engine, self.store.as_ref(), &verifier, scope, &cases)
                .map_err(|e| map_scout_error(self.store.as_ref(), scope, e))?;
        let value = serde_json::to_value(&report)
            .map_err(|e| BackendError::Internal(format!("serialize eval report: {e}")))?;
        Ok(BackendOutput::ok(value, state, false))
    }

    fn warm_cache(
        &self,
        scope: &WorktreeScope,
        params: &WarmCacheParams,
    ) -> Result<BackendOutput<Value>, BackendError> {
        let _overlay_guard = self.store.begin_rpc_overlay_scope();
        let state = self.require_ready_index(scope)?;
        let config = self.load_worktree_config(scope)?;
        let verifier = MechanicalVerifier::new(config.clone());
        let slot_pool = self.shared_slot_pool(config.gpu.effective_max_slots());
        let engine = LocalScoutEngine::new(config.clone())
            .map_err(|e| map_scout_error(self.store.as_ref(), scope, e))?
            .with_cache(Arc::clone(&self.verified_cache))
            .with_slot_pool(slot_pool);

        let all_targets = build_warm_targets(&config, params);
        let mut to_warm = Vec::new();
        let mut already_cached = 0usize;
        for target in all_targets {
            let max_tokens = target.max_tokens.unwrap_or(DEFAULT_SCOUT_MAX_TOKENS);
            if params.force {
                let _ = self.verified_cache.invalidate(&target.scope_key);
                to_warm.push(target);
            } else if self.verified_cache.get(scope, &target.scope_key).is_some()
                || self
                    .lookup_sqlite_verified_cache(scope, &target.scope_key, max_tokens)
                    .is_some()
            {
                already_cached += 1;
            } else {
                to_warm.push(target);
            }
        }

        let mut report: WarmCacheReport = warm_cache(
            &engine,
            self.verified_cache.as_ref(),
            self.store.as_ref(),
            &verifier,
            scope,
            &config,
            &to_warm,
        );
        report.attempted += already_cached;
        report.cached += already_cached;

        // Persist any newly verified briefs into SQLite's `verified_cache` table.
        for target in &to_warm {
            if let Some(brief) = self.verified_cache.get(scope, &target.scope_key) {
                self.persist_verified_brief(scope, &target.scope_key, &brief);
            }
        }

        let value = serde_json::to_value(&report)
            .map_err(|e| BackendError::Internal(format!("serialize warm-cache report: {e}")))?;
        Ok(BackendOutput::ok(value, state, false))
    }
}

fn build_warm_targets(config: &IntelConfig, params: &WarmCacheParams) -> Vec<WarmTarget> {
    if let Some(ref scope_glob) = params.scope {
        return vec![WarmTarget {
            scope_key: format!("scope:{scope_glob}"),
            question: format!("Summarize key entrypoints, callers, and tests under {scope_glob}"),
            scope: Some(scope_glob.clone()),
            max_tokens: Some(600),
        }];
    }
    let mut targets = Vec::new();
    let mut seen = HashSet::new();
    for unit in &config.unit_globs {
        let key = format!("unit:{}:{}", unit.kind, unit.glob);
        if seen.insert(key.clone()) {
            targets.push(WarmTarget {
                scope_key: key,
                question: format!(
                    "Summarize key symbols, contracts, and tests for {} ({})",
                    unit.kind, unit.glob
                ),
                scope: Some(unit.glob.clone()),
                max_tokens: Some(600),
            });
        }
    }
    if targets.is_empty() {
        targets.push(WarmTarget {
            scope_key: "repo:overview".to_string(),
            question: "Summarize the primary modules, entrypoints, and test targets".to_string(),
            scope: None,
            max_tokens: Some(600),
        });
    }
    targets
}

fn collect_pr_eval_cases(
    scope: &WorktreeScope,
    base_ref: Option<&str>,
    limit: usize,
) -> Result<Vec<PrEvalCase>, BackendError> {
    let raw_rev = base_ref
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .unwrap_or("HEAD");
    if raw_rev.starts_with('-') || raw_rev.contains('\0') {
        return Err(BackendError::InvalidArgument(format!(
            "invalid eval base ref `{raw_rev}`"
        )));
    }
    let verify_spec = format!("{raw_rev}^{{commit}}");
    let verify_out = Command::new("git")
        .arg("-C")
        .arg(&scope.worktree_dir)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .stdin(std::process::Stdio::null())
        .args([
            "rev-parse",
            "--verify",
            "--quiet",
            "--end-of-options",
            &verify_spec,
        ])
        .output()
        .map_err(|e| BackendError::Internal(format!("git rev-parse failed for eval: {e}")))?;
    if !verify_out.status.success() {
        return Err(BackendError::InvalidArgument(format!(
            "eval base ref `{raw_rev}` could not be resolved to a commit"
        )));
    }
    let verified_rev = String::from_utf8_lossy(&verify_out.stdout)
        .trim()
        .to_string();
    let output = Command::new("git")
        .arg("-C")
        .arg(&scope.worktree_dir)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .stdin(std::process::Stdio::null())
        .args([
            "log",
            &verified_rev,
            "--first-parent",
            "-m",
            "-n",
            &limit.to_string(),
            "--pretty=format:===COMMIT===%n%H%n%P%n%s%n%b===FILES===",
            "--name-only",
        ])
        .output()
        .map_err(|e| BackendError::Internal(format!("git log failed for eval: {e}")))?;

    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr);
        return Err(BackendError::NotProject(format!(
            "git log failed in {}: {}",
            scope.worktree_dir,
            stderr.trim()
        )));
    }

    let stdout = String::from_utf8_lossy(&output.stdout);
    let mut cases = Vec::new();
    for chunk in stdout.split("===COMMIT===").skip(1) {
        let Some((header, files_part)) = chunk.split_once("===FILES===") else {
            continue;
        };
        let mut lines = header.trim_start_matches('\n').lines();
        let sha = lines.next().unwrap_or("").trim();
        let parents = lines.next().unwrap_or("").trim();
        let subject = lines.next().unwrap_or("").trim();
        let body: String = lines.collect::<Vec<_>>().join("\n").trim().to_string();
        if sha.is_empty() || subject.is_empty() {
            continue;
        }
        let parent_sha = parents.split_whitespace().next().unwrap_or(sha).to_string();

        let mut seen_files = HashSet::new();
        let mut ground_truth_files = Vec::new();
        let mut ground_truth_tests = Vec::new();
        for line in files_part.lines().map(str::trim).filter(|l| !l.is_empty()) {
            if !seen_files.insert(line.to_string()) {
                continue;
            }
            ground_truth_files.push(line.to_string());
            if is_probable_test_path(line) {
                ground_truth_tests.push(line.to_string());
            }
        }
        if ground_truth_files.is_empty() {
            continue;
        }

        let ground_truth_ledger_ids = extract_ledger_ids(&format!("{subject}\n{body}"));
        cases.push(PrEvalCase {
            pr_id: sha.chars().take(12).collect(),
            parent_sha,
            title: subject.to_string(),
            body,
            scope: None,
            max_tokens: Some(600),
            ground_truth_files,
            ground_truth_tests,
            ground_truth_ledger_ids,
        });
    }
    Ok(cases)
}

fn is_probable_test_path(path: &str) -> bool {
    let lower = path.to_ascii_lowercase();
    lower.contains("/test")
        || lower.starts_with("test")
        || lower.ends_with("_test.go")
        || lower.ends_with("_test.rs")
        || lower.ends_with("_test.py")
        || lower.ends_with(".test.ts")
        || lower.ends_with(".test.js")
        || lower.contains("test_")
}

fn extract_ledger_ids(text: &str) -> Vec<String> {
    let mut ids = BTreeMap::new();
    for token in text.split(|c: char| !c.is_ascii_alphanumeric() && c != '-') {
        if let Some((prefix, num)) = token.split_once('-') {
            if prefix.len() >= 2
                && prefix.chars().all(|c| c.is_ascii_uppercase())
                && !num.is_empty()
                && num.chars().all(|c| c.is_ascii_digit())
            {
                ids.insert(token.to_string(), ());
            }
        }
    }
    ids.into_keys().collect()
}

/// Maps an [`RpcResponse`] onto the frozen protocol v1 CLI exit buckets (§3.4):
/// - `0`: `ok` or `partial_facts_only`
/// - `2`: bad arguments / config / not-project / not-found / ambiguous / protocol error
/// - `3`: `unevaluated` (never exit 0!)
/// - `4`: internal or plugin error
pub fn exit_code_for_response(resp: &RpcResponse) -> i32 {
    match resp.status {
        ResponseStatus::Ok | ResponseStatus::PartialFactsOnly => 0,
        ResponseStatus::Unevaluated => 3,
        // Every other error code is about the request.
        ResponseStatus::Error => match resp.code.as_deref() {
            Some(codes::E_INTEL_INTERNAL | codes::E_INTEL_PLUGIN_FAILED) | None => 4,
            Some(_) => 2,
        },
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::AtomicUsize;
    use std::sync::mpsc;

    // verifies: AIRA-430
    #[test]
    fn an_error_about_the_request_exits_2_and_one_of_the_server_4() {
        let text = String::new;
        for (error, exit) in [
            (BackendError::InvalidArgument(text()), 2),
            (BackendError::NotProject(text()), 2),
            (BackendError::NotFound(text()), 2),
            (BackendError::Ambiguous(text()), 2),
            (BackendError::ConfigInvalid(text()), 2),
            (BackendError::IndexBuilding(text()), 3),
            (BackendError::PluginFailed(text()), 4),
            (BackendError::Internal(text()), 4),
        ] {
            let said = format!("{error:?}");
            let exits = exit_code_for_response(&error.into_response("r", 0));
            assert_eq!(exits, exit, "{said}");
        }
    }

    #[test]
    fn auto_sync_ignores_heavy_overlay_and_only_triggers_on_default_branch_drift() {
        let ctrl = AutoSyncController::new(Duration::from_secs(120));
        let heavy_overlay_same_sha = IndexState::ready("sha-main-v1", 250);

        // 0. Heavy overlay (250 files >= old 25 threshold) with unchanged default branch
        //    ref MUST NOT spawn auto-sync!
        let spawned_overlay = ctrl.maybe_spawn(
            "/repo/.git",
            &heavy_overlay_same_sha,
            || Some("sha-main-v1".to_string()),
            true,
            || panic!("must never sync when default branch ref did not move"),
        );
        assert!(
            !spawned_overlay,
            "heavy overlay alone must never trigger background auto-sync"
        );
        assert!(!ctrl.is_in_flight("/repo/.git"));

        let (started_tx, started_rx) = mpsc::channel();
        let (release_tx, release_rx) = mpsc::channel();
        let sync_calls = Arc::new(AtomicUsize::new(0));

        // 1. Default branch ref moved (`sha-main-v1` -> `sha-main-v2`) -> spawns 1 background sync.
        let calls_1 = Arc::clone(&sync_calls);
        let spawned_1 = ctrl.maybe_spawn(
            "/repo/.git",
            &heavy_overlay_same_sha,
            || Some("sha-main-v2".to_string()),
            true,
            move || {
                calls_1.fetch_add(1, Ordering::SeqCst);
                let _ = started_tx.send(());
                let _ = release_rx.recv_timeout(Duration::from_secs(5));
            },
        );
        assert!(spawned_1, "default branch ref drift should spawn sync");
        started_rx
            .recv_timeout(Duration::from_secs(2))
            .expect("background sync started");
        assert!(ctrl.is_in_flight("/repo/.git"));

        // 2. Concurrent trigger while in_flight == true MUST NOT spawn a second sync.
        let calls_2 = Arc::clone(&sync_calls);
        let spawned_2 = ctrl.maybe_spawn(
            "/repo/.git",
            &heavy_overlay_same_sha,
            || Some("sha-main-v3".to_string()),
            true,
            move || {
                calls_2.fetch_add(1, Ordering::SeqCst);
            },
        );
        assert!(
            !spawned_2,
            "in_flight must prevent duplicate concurrent sync"
        );

        // Release first sync and wait for in_flight to reset.
        let _ = release_tx.send(());
        let deadline = Instant::now() + Duration::from_secs(2);
        while ctrl.is_in_flight("/repo/.git") && Instant::now() < deadline {
            thread::sleep(Duration::from_millis(5));
        }
        assert!(!ctrl.is_in_flight("/repo/.git"));
        assert_eq!(sync_calls.load(Ordering::SeqCst), 1);

        // 3. Immediate re-trigger inside 120s debounce window is skipped.
        let calls_3 = Arc::clone(&sync_calls);
        let spawned_3 = ctrl.maybe_spawn(
            "/repo/.git",
            &heavy_overlay_same_sha,
            || Some("sha-main-v3".to_string()),
            true,
            move || {
                calls_3.fetch_add(1, Ordering::SeqCst);
            },
        );
        assert!(!spawned_3, "debounce window must skip immediate re-trigger");

        // 4. Separate repo with default branch drift triggers independently.
        let other_state = IndexState::ready("sha-old", 1);
        let (done_tx, done_rx) = mpsc::channel();
        let spawned_other = ctrl.maybe_spawn(
            "/other/.git",
            &other_state,
            || Some("sha-new".to_string()),
            true,
            move || {
                let _ = done_tx.send(());
            },
        );
        assert!(
            spawned_other,
            "default branch drift on new repo should trigger sync"
        );
        done_rx
            .recv_timeout(Duration::from_secs(2))
            .expect("other repo sync ran");

        // 5. Missing index never triggers auto-sync, while stuck `building`/`error`
        //    with no active in-memory sync recovers automatically!
        let missing = IndexState::missing();
        assert!(!ctrl.maybe_spawn(
            "/missing/.git",
            &missing,
            || Some("sha-new".to_string()),
            true,
            || {}
        ));

        let building = IndexState::building(None);
        let (rec_tx, rec_rx) = mpsc::channel();
        assert!(ctrl.maybe_spawn(
            "/stuck-building/.git",
            &building,
            || Some("sha-new".to_string()),
            true,
            move || {
                let _ = rec_tx.send(());
            }
        ));
        rec_rx
            .recv_timeout(Duration::from_secs(2))
            .expect("stuck building recovery sync ran");
    }

    #[test]
    fn live_backend_auto_sync_pins_to_default_branch_not_feature_worktree_and_marks_syncing() {
        let tmp = tempfile::Builder::new()
            .prefix("ai-autosync-pin-")
            .tempdir()
            .expect("tempdir");
        let main_repo = tmp.path().join("main-repo");
        let feat_wt = tmp.path().join("feat-wt");
        let cache_dir = tmp.path().join("cache");
        fs::create_dir_all(&main_repo).unwrap();
        fs::create_dir_all(&cache_dir).unwrap();

        let git_in = |dir: &Path, args: &[&str]| -> String {
            let out = Command::new("git")
                .arg("-C")
                .arg(dir)
                .args(args)
                .env("GIT_AUTHOR_NAME", "Test")
                .env("GIT_AUTHOR_EMAIL", "test@aira.local")
                .env("GIT_COMMITTER_NAME", "Test")
                .env("GIT_COMMITTER_EMAIL", "test@aira.local")
                .output()
                .expect("git");
            assert!(
                out.status.success(),
                "git {:?} failed: {}",
                args,
                String::from_utf8_lossy(&out.stderr)
            );
            String::from_utf8_lossy(&out.stdout).trim().to_string()
        };

        git_in(&main_repo, &["init", "-b", "main"]);
        fs::write(
            main_repo.join("app.py"),
            "def hello() -> int:\n    return 1\n",
        )
        .unwrap();
        git_in(&main_repo, &["add", "."]);
        git_in(&main_repo, &["commit", "-m", "main v1"]);
        let main_v1 = git_in(&main_repo, &["rev-parse", "HEAD"]);

        // Create linked feature worktree with a diverging branch commit AND 30 untracked files!
        git_in(
            &main_repo,
            &[
                "worktree",
                "add",
                "-b",
                "feat/diverged",
                feat_wt.to_str().unwrap(),
            ],
        );
        fs::write(
            feat_wt.join("app.py"),
            "def hello() -> int:\n    return 2\n",
        )
        .unwrap();
        git_in(&feat_wt, &["add", "app.py"]);
        git_in(&feat_wt, &["commit", "-m", "feat commit"]);
        let feat_sha = git_in(&feat_wt, &["rev-parse", "HEAD"]);
        assert_ne!(main_v1, feat_sha);
        for i in 0..30 {
            fs::write(
                feat_wt.join(format!("dirty_{i}.py")),
                format!("X_{i} = {i}\n"),
            )
            .unwrap();
        }

        let common_dir = fs::canonicalize(main_repo.join(".git")).unwrap();
        let main_canon = fs::canonicalize(&main_repo).unwrap();
        let feat_canon = fs::canonicalize(&feat_wt).unwrap();
        assert_eq!(
            resolve_default_branch_sha(&common_dir).as_deref(),
            Some(main_v1.as_str())
        );

        let main_scope = WorktreeScope::new(
            common_dir.display().to_string(),
            main_canon.display().to_string(),
        );
        let feat_scope = WorktreeScope::new(
            common_dir.display().to_string(),
            feat_canon.display().to_string(),
        );

        let mut backend = LiveBackend::with_cache_dir(&cache_dir).with_auto_sync(true);
        backend.auto_sync = Arc::new(AutoSyncController::new(Duration::ZERO));

        // Initial sync on main -> base_sha == main_v1.
        let init_sync = backend
            .sync(&main_scope, &SyncParams { force: false })
            .expect("initial sync");
        assert_eq!(
            init_sync.index_state.base_sha.as_deref(),
            Some(main_v1.as_str())
        );

        // 1. Inspect from feature worktree (`HEAD = feat_sha != main_v1`, `overlay_files >= 30`)
        //    MUST NOT trigger auto-sync because `refs/heads/main` is still `main_v1`!
        let insp_feat = backend
            .inspect(
                &feat_scope,
                &InspectParams {
                    target: "app.py".to_string(),
                    targets: Vec::new(),
                    operation: intel_proto::InspectOperation::Outline,
                    names: None,
                    kinds: None,
                    path: None,
                    include_slices: None,
                    include_commits: None,
                    budget_tokens: None,
                    scope_dir: None,
                },
                None,
            )
            .expect("inspect feat");
        assert!(insp_feat.index_state.overlay_files >= 30);
        assert!(!insp_feat.index_state.syncing);
        assert!(!backend
            .auto_sync_controller()
            .is_in_flight(&feat_scope.repo_common_dir));
        assert_eq!(
            backend
                .index_state(&main_scope)
                .unwrap()
                .base_sha
                .as_deref(),
            Some(main_v1.as_str())
        );

        // 2. Advance `refs/heads/main` in `main_repo` (including packed-refs coverage!)
        //    and query again from `feat_wt` -> triggers auto-sync to `main_v2` (NOT `feat_sha`)!
        fs::write(
            main_repo.join("new_on_main.py"),
            "def added() -> int:\n    return 3\n",
        )
        .unwrap();
        git_in(&main_repo, &["add", "new_on_main.py"]);
        git_in(&main_repo, &["commit", "-m", "main v2"]);
        let main_v2 = git_in(&main_repo, &["rev-parse", "HEAD"]);
        git_in(&main_repo, &["pack-refs", "--all"]);
        assert_eq!(
            resolve_default_branch_sha(&common_dir).as_deref(),
            Some(main_v2.as_str())
        );

        let _ = backend
            .inspect(
                &feat_scope,
                &InspectParams {
                    target: "app.py".to_string(),
                    targets: Vec::new(),
                    operation: intel_proto::InspectOperation::Outline,
                    names: None,
                    kinds: None,
                    path: None,
                    include_slices: None,
                    include_commits: None,
                    budget_tokens: None,
                    scope_dir: None,
                },
                None,
            )
            .expect("inspect feat after main moved");

        let deadline = Instant::now() + Duration::from_secs(5);
        while backend
            .auto_sync_controller()
            .is_in_flight(&feat_scope.repo_common_dir)
            && Instant::now() < deadline
        {
            thread::sleep(Duration::from_millis(10));
        }
        // Wait briefly for background thread completion if it just spawned.
        let mut updated_base = backend.index_state(&main_scope).unwrap().base_sha;
        while updated_base.as_deref() != Some(main_v2.as_str()) && Instant::now() < deadline {
            thread::sleep(Duration::from_millis(10));
            updated_base = backend.index_state(&main_scope).unwrap().base_sha;
        }
        assert_eq!(
            updated_base.as_deref(),
            Some(main_v2.as_str()),
            "shared base index must advance to refs/heads/main, never feature HEAD"
        );

        // 3. Explicit `sync` on dirty `feat_scope` preserves `feat_scope`'s live `overlay_files >= 30`.
        let feat_sync = backend
            .sync(&feat_scope, &SyncParams { force: false })
            .expect("sync from feat_scope");
        assert!(
            feat_sync.index_state.overlay_files >= 30,
            "caller-scoped overlay_files must reflect feat_scope, got {:?}",
            feat_sync.index_state
        );
    }

    #[test]
    fn single_flight_sync_and_embed_join_per_common_dir() {
        use std::sync::Barrier;

        let ctrl = AutoSyncController::new(Duration::from_secs(60));
        let active_syncs = Arc::new(AtomicUsize::new(0));
        let max_active_syncs = Arc::new(AtomicUsize::new(0));
        let total_sync_runs = Arc::new(AtomicUsize::new(0));
        let start_barrier = Arc::new(Barrier::new(4));
        let (leader_entered_tx, leader_entered_rx) = mpsc::channel();
        let (release_leader_tx, release_leader_rx) = mpsc::channel();
        let release_shared = Arc::new(Mutex::new(release_leader_rx));

        let ctrl_arc = Arc::new(ctrl);
        let mut handles = Vec::new();
        for _ in 0..4 {
            let c = Arc::clone(&ctrl_arc);
            let act = Arc::clone(&active_syncs);
            let max_act = Arc::clone(&max_active_syncs);
            let runs = Arc::clone(&total_sync_runs);
            let bar = Arc::clone(&start_barrier);
            let entered = leader_entered_tx.clone();
            let rel = Arc::clone(&release_shared);
            handles.push(thread::spawn(move || {
                bar.wait();
                c.run_or_join_sync("/same/.git", false, || {
                    let cur = act.fetch_add(1, Ordering::SeqCst) + 1;
                    max_act.fetch_max(cur, Ordering::SeqCst);
                    runs.fetch_add(1, Ordering::SeqCst);
                    let _ = entered.send(());
                    let _ = rel.lock().unwrap().recv_timeout(Duration::from_secs(5));
                    act.fetch_sub(1, Ordering::SeqCst);
                    Ok((
                        IndexState::ready("joined-sha", 0),
                        SyncData {
                            base_sha: Some("joined-sha".to_string()),
                            files_indexed: 7,
                            ..SyncData::default()
                        },
                    ))
                })
            }));
        }
        leader_entered_rx
            .recv_timeout(Duration::from_secs(5))
            .expect("leader entered sync");
        // Give the 3 barrier-aligned peer threads a brief window to park on `sync_cvar`
        // before releasing the leader so the test never flakes under heavy VM CPU load.
        thread::sleep(Duration::from_millis(100));
        let _ = release_leader_tx.send(());

        for h in handles {
            let (st, data) = h.join().unwrap().expect("joined sync ok");
            assert_eq!(st.base_sha.as_deref(), Some("joined-sha"));
            assert_eq!(data.files_indexed, 7);
        }
        assert_eq!(max_active_syncs.load(Ordering::SeqCst), 1);
        assert_eq!(
            total_sync_runs.load(Ordering::SeqCst),
            1,
            "concurrent force=false syncs on same common_dir must coalesce into 1 run"
        );
    }

    #[test]
    fn resolve_default_branch_sha_honors_origin_head_over_stale_main_and_tolerates_malformed_packed_refs(
    ) {
        let tmp = tempfile::Builder::new()
            .prefix("ai-origin-head-")
            .tempdir()
            .expect("tempdir");
        let common_dir = tmp.path().join(".git");
        fs::create_dir_all(common_dir.join("refs/heads")).unwrap();
        fs::create_dir_all(common_dir.join("refs/remotes/origin")).unwrap();

        let sha_stale_main = "1111111111111111111111111111111111111111";
        let sha_master = "2222222222222222222222222222222222222222";
        let sha_trunk = "3333333333333333333333333333333333333333";

        // Common dir HEAD is detached (NOT `ref: refs/heads/master`), a stale loose `main`
        // exists, `master` and `trunk` live in `packed-refs` AFTER a malformed 1-token line,
        // and `refs/remotes/origin/HEAD` points to `refs/remotes/origin/master`.
        fs::write(
            common_dir.join("HEAD"),
            "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n",
        )
        .unwrap();
        fs::write(
            common_dir.join("refs/heads/main"),
            format!("{sha_stale_main}\n"),
        )
        .unwrap();
        fs::write(
            common_dir.join("packed-refs"),
            format!(
                "# pack-refs with: peeled fully-peeled sorted\nmalformed_single_token_line\n{sha_master} refs/heads/master\n{sha_trunk} refs/heads/trunk\n"
            ),
        )
        .unwrap();
        fs::write(
            common_dir.join("refs/remotes/origin/HEAD"),
            "ref: refs/remotes/origin/master\n",
        )
        .unwrap();

        // 1. `origin/HEAD -> origin/master` wins over stale `refs/heads/main` and survives malformed packed-refs line!
        assert_eq!(
            resolve_default_branch_sha(&common_dir).as_deref(),
            Some(sha_master)
        );

        // 2. `origin/HEAD -> origin/trunk` resolves custom default branch `refs/heads/trunk`!
        fs::write(
            common_dir.join("refs/remotes/origin/HEAD"),
            "ref: refs/remotes/origin/trunk\n",
        )
        .unwrap();
        assert_eq!(
            resolve_default_branch_sha(&common_dir).as_deref(),
            Some(sha_trunk)
        );

        // 3. Repository with neither `origin/HEAD` nor `main`/`master` returns `None` (never feature HEAD).
        let _ = fs::remove_file(common_dir.join("refs/remotes/origin/HEAD"));
        let _ = fs::remove_file(common_dir.join("refs/heads/main"));
        fs::write(
            common_dir.join("packed-refs"),
            format!("{sha_trunk} refs/heads/feat-only\n"),
        )
        .unwrap();
        assert_eq!(resolve_default_branch_sha(&common_dir), None);
    }

    #[test]
    fn auto_sync_env_opt_out_disables_sync() {
        assert!(!AutoSyncController::is_enabled_for_env(Some("0")));
        assert!(!AutoSyncController::is_enabled_for_env(Some(" 0 ")));
        assert!(!AutoSyncController::is_enabled_for_env(Some("false")));
        assert!(AutoSyncController::is_enabled_for_env(Some("1")));
        assert!(AutoSyncController::is_enabled_for_env(None));

        let ctrl = AutoSyncController::new(Duration::from_secs(0));
        let state = IndexState::ready("sha-base", 50);
        let ran = Arc::new(AtomicBool::new(false));
        let ran_clone = Arc::clone(&ran);
        let spawned = ctrl.maybe_spawn(
            "/repo-optout/.git",
            &state,
            || Some("sha-new".to_string()),
            AutoSyncController::is_enabled_for_env(Some("0")),
            move || {
                ran_clone.store(true, Ordering::SeqCst);
            },
        );
        assert!(!spawned, "AIRA_INTEL_AUTO_SYNC=0 must suppress auto-sync");
        assert!(!ran.load(Ordering::SeqCst));
    }

    #[test]
    fn load_worktree_config_applies_gpu_env_overrides_without_editing_aira_config() {
        use intel_proto::{
            ENV_AIRA_INTEL_EMBED_MODEL, ENV_AIRA_INTEL_EMBED_URL, ENV_AIRA_INTEL_LLM_MODEL,
            ENV_AIRA_INTEL_LLM_URL,
        };

        let tmp = tempfile::Builder::new()
            .prefix("ai-gpu-env-")
            .tempdir()
            .expect("tempdir");
        let aira_dir = tmp.path().join(".aira");
        fs::create_dir_all(&aira_dir).unwrap();
        let raw_cfg = serde_json::json!({
            "schema": 2,
            "project": { "slug": "demo" },
            "intel": {
                "gpu": {
                    "embed_url": "http://127.0.0.1:19001/v1",
                    "llm_url": "http://127.0.0.1:19002/v1"
                }
            }
        })
        .to_string();
        fs::write(aira_dir.join("config"), &raw_cfg).unwrap();

        let mk_env = |pairs: &[(&str, &str)]| {
            let map: HashMap<String, String> = pairs
                .iter()
                .map(|(k, v)| ((*k).to_string(), (*v).to_string()))
                .collect();
            move |k: &str| map.get(k).cloned()
        };

        // Arm 1: both explicitly disabled via empty env strings.
        let arm1 = load_intel_config_from_dir_with_env(
            tmp.path(),
            mk_env(&[(ENV_AIRA_INTEL_EMBED_URL, ""), (ENV_AIRA_INTEL_LLM_URL, "")]),
        )
        .expect("arm1");
        assert_eq!(arm1.gpu.embed_url, None);
        assert_eq!(arm1.gpu.llm_url, None);

        // Arm 2: embed enabled + model, llm explicitly disabled.
        let arm2 = load_intel_config_from_dir_with_env(
            tmp.path(),
            mk_env(&[
                (ENV_AIRA_INTEL_EMBED_URL, "http://127.0.0.1:18422/v1"),
                (ENV_AIRA_INTEL_EMBED_MODEL, "qwen3-embedding:0.6b"),
                (ENV_AIRA_INTEL_LLM_URL, ""),
            ]),
        )
        .expect("arm2");
        assert_eq!(
            arm2.gpu.embed_url.as_deref(),
            Some("http://127.0.0.1:18422/v1")
        );
        assert_eq!(
            arm2.gpu.embed_model.as_deref(),
            Some("qwen3-embedding:0.6b")
        );
        assert_eq!(arm2.gpu.llm_url, None);

        // Arm 3: both enabled with models.
        let arm3 = load_intel_config_from_dir_with_env(
            tmp.path(),
            mk_env(&[
                (ENV_AIRA_INTEL_EMBED_URL, "http://127.0.0.1:18422/v1"),
                (ENV_AIRA_INTEL_EMBED_MODEL, "qwen3-embedding:0.6b"),
                (ENV_AIRA_INTEL_LLM_URL, "http://127.0.0.1:18422/v1"),
                (ENV_AIRA_INTEL_LLM_MODEL, "qwen2.5-coder:7b-instruct-q4_K_M"),
            ]),
        )
        .expect("arm3");
        assert_eq!(
            arm3.gpu.embed_url.as_deref(),
            Some("http://127.0.0.1:18422/v1")
        );
        assert_eq!(
            arm3.gpu.llm_url.as_deref(),
            Some("http://127.0.0.1:18422/v1")
        );
        assert_eq!(
            arm3.gpu.llm_model.as_deref(),
            Some("qwen2.5-coder:7b-instruct-q4_K_M")
        );

        // Non-loopback env URL fails closed with ConfigInvalid.
        let bad = load_intel_config_from_dir_with_env(
            tmp.path(),
            mk_env(&[(ENV_AIRA_INTEL_EMBED_URL, "https://api.example.com/v1")]),
        )
        .unwrap_err();
        assert!(matches!(bad, BackendError::ConfigInvalid(_)));

        // `.aira/config` remained untouched on disk.
        assert_eq!(
            fs::read_to_string(aira_dir.join("config")).unwrap(),
            raw_cfg
        );

        // Works even when `.aira/config` does not exist at all.
        let no_cfg = tempfile::Builder::new()
            .prefix("ai-gpu-nocfg-")
            .tempdir()
            .expect("tempdir");
        let loaded = load_intel_config_from_dir_with_env(
            no_cfg.path(),
            mk_env(&[
                (ENV_AIRA_INTEL_EMBED_URL, "http://localhost:18422/v1"),
                (ENV_AIRA_INTEL_EMBED_MODEL, "qwen3-embedding:0.6b"),
            ]),
        )
        .expect("env without .aira/config");
        assert_eq!(
            loaded.gpu.embed_url.as_deref(),
            Some("http://localhost:18422/v1")
        );
        assert_eq!(
            loaded.gpu.embed_model.as_deref(),
            Some("qwen3-embedding:0.6b")
        );
    }

    #[test]
    fn direct_mode_default_backend_disables_auto_sync_and_preserves_ready_status() {
        let tmp = tempfile::Builder::new()
            .prefix("ai-direct-no-autosync-")
            .tempdir()
            .expect("tempdir");
        let backend = LiveBackend::with_cache_dir(tmp.path());
        assert!(!backend.is_auto_sync_enabled());
        assert!(LiveBackend::with_cache_dir(tmp.path())
            .with_auto_sync(true)
            .is_auto_sync_enabled());

        // Even with a drifted/heavy-overlay ready IndexState, calling
        // maybe_trigger_auto_sync on a default (--direct) backend must be a no-op
        // so one-shot CLI calls never spawn a sync thread or leave status='building'.
        let scope = WorktreeScope::new("/repo/.git", "/repo");
        let heavy_overlay_state = IndexState::ready("0000000000000000", 50);
        backend.maybe_trigger_auto_sync(&scope, &heavy_overlay_state);

        assert!(!backend.auto_sync_controller().is_in_flight("/repo/.git"));
        assert!(backend
            .auto_sync_controller()
            .states
            .lock()
            .unwrap()
            .is_empty());
    }

    #[test]
    fn sqlite_vector_adapter_accepts_directory_prefix_and_empty_scopes() {
        use intel_store::{EmbeddingRecord, EmbeddingStore, IndexWriter, VectorEncoding};

        let tmp = tempfile::Builder::new()
            .prefix("ai-vec-scope-")
            .tempdir()
            .expect("tempdir");
        let repo = tmp.path().join("repo");
        let cache = tmp.path().join("cache");
        fs::create_dir_all(repo.join("rust/aira-intel/src")).expect("mkdir");
        fs::write(
            repo.join("rust/aira-intel/src/main.rs"),
            "fn main() {}\nfn run_cli() {}\n",
        )
        .expect("write");

        let git = |args: &[&str]| {
            let out = Command::new("git")
                .arg("-C")
                .arg(&repo)
                .env("GIT_OPTIONAL_LOCKS", "0")
                .env("GIT_TERMINAL_PROMPT", "0")
                .args(args)
                .output()
                .expect("git");
            assert!(out.status.success(), "git {args:?} failed");
        };
        git(&["init", "-b", "main"]);
        git(&["config", "user.email", "test@aira.local"]);
        git(&["config", "user.name", "Test"]);
        git(&["add", "."]);
        git(&["commit", "-m", "init"]);

        let common = fs::canonicalize(repo.join(".git"))
            .unwrap()
            .to_string_lossy()
            .into_owned();
        let scope = WorktreeScope::new(common, repo.to_string_lossy());
        let mut store = SqliteIndexStore::with_cache_dir(&cache);
        store.sync(&scope, false).expect("sync");
        store
            .upsert_embedding(
                &scope,
                &EmbeddingRecord {
                    key: "sym:rust/aira-intel/src/main.rs::run_cli".to_string(),
                    kind: "symbol".to_string(),
                    path: Some("rust/aira-intel/src/main.rs".to_string()),
                    blob_sha: Some("b1".to_string()),
                    model: "qwen3-embedding:0.6b".to_string(),
                    encoding: VectorEncoding::F16,
                    vector: vec![1.0, 0.0],
                },
            )
            .expect("upsert_embedding");

        let adapter = SqliteVectorIndexAdapter {
            store: Arc::new(store),
            scope,
            embed_model: Some("default".to_string()),
        };

        // Plain directory prefix (no trailing `/**`) and empty scope `""` must both match,
        // while `"default"` embed_model must resolve to the stored `"qwen3-embedding:0.6b"` rows.
        assert_eq!(
            adapter
                .search(&[1.0, 0.0], 5, Some("rust/aira-intel"))
                .len(),
            1
        );
        assert_eq!(adapter.search(&[1.0, 0.0], 5, Some("")).len(), 1);
        assert!(adapter.search(&[1.0, 0.0], 5, Some("cmd/aira")).is_empty());
    }

    #[test]
    fn resolve_default_branch_sha_prefers_fresher_origin_when_local_behind_and_keeps_ahead_or_diverged(
    ) {
        let tmp = tempfile::Builder::new()
            .prefix("ai-fresher-origin-")
            .tempdir()
            .expect("tempdir");
        let repo = tmp.path().join("repo");
        fs::create_dir_all(&repo).unwrap();

        let git_in = |args: &[&str]| -> String {
            let out = Command::new("git")
                .arg("-C")
                .arg(&repo)
                .args(args)
                .env("GIT_OPTIONAL_LOCKS", "0")
                .env("GIT_TERMINAL_PROMPT", "0")
                .env("GIT_AUTHOR_NAME", "Test")
                .env("GIT_AUTHOR_EMAIL", "test@aira.local")
                .env("GIT_COMMITTER_NAME", "Test")
                .env("GIT_COMMITTER_EMAIL", "test@aira.local")
                .output()
                .expect("git");
            assert!(
                out.status.success(),
                "git {args:?} failed: {}",
                String::from_utf8_lossy(&out.stderr)
            );
            String::from_utf8_lossy(&out.stdout).trim().to_string()
        };

        git_in(&["init", "-b", "master"]);
        fs::write(repo.join("a.go"), "package a\n").unwrap();
        git_in(&["add", "."]);
        git_in(&["commit", "-m", "c1"]);
        let c1 = git_in(&["rev-parse", "HEAD"]);

        fs::write(repo.join("b.go"), "package a\nfunc B() {}\n").unwrap();
        git_in(&["add", "."]);
        git_in(&["commit", "-m", "c2"]);
        let c2 = git_in(&["rev-parse", "HEAD"]);

        let common_dir = fs::canonicalize(repo.join(".git")).unwrap();

        // 1. Simulate stale local `refs/heads/master` at `c1` while `refs/remotes/origin/master` is ahead at `c2`!
        git_in(&["update-ref", "refs/remotes/origin/master", &c2]);
        git_in(&[
            "symbolic-ref",
            "refs/remotes/origin/HEAD",
            "refs/remotes/origin/master",
        ]);
        git_in(&["reset", "--hard", &c1]);
        assert_eq!(
            resolve_default_branch_sha(&common_dir).as_deref(),
            Some(c2.as_str()),
            "stale local master behind origin/master must resolve to fresher origin/master"
        );

        // 2. Local `master` commits `c3` diverging from `origin/master` (`c2`) -> keep local `c3`!
        fs::write(repo.join("local.go"), "package a\nfunc Local() {}\n").unwrap();
        git_in(&["add", "."]);
        git_in(&["commit", "-m", "c3 local diverged"]);
        let c3 = git_in(&["rev-parse", "HEAD"]);
        assert_eq!(
            resolve_default_branch_sha(&common_dir).as_deref(),
            Some(c3.as_str()),
            "diverged local master must not be overwritten by origin/master"
        );

        // 3. Two-pass local-first fallback (matching `intel-store/src/git.rs`): when `origin/HEAD`
        //    is absent, `.git/HEAD` is on a feature branch, local `refs/heads/master` is at `c3`
        //    (no local `main`), and a stray `refs/remotes/origin/main` exists at `c1 != c3`,
        //    `resolve_default_branch_sha` MUST pick local `master` (`c3`), NOT remote-only `origin/main`!
        let c1 = git_in(&["rev-parse", "HEAD~1"]);
        let _ = fs::remove_file(repo.join(".git/refs/remotes/origin/HEAD"));
        let _ = fs::remove_file(repo.join(".git/refs/remotes/origin/master"));
        fs::create_dir_all(repo.join(".git/refs/remotes/origin")).unwrap();
        fs::write(
            repo.join(".git/refs/remotes/origin/main"),
            format!("{c1}\n"),
        )
        .unwrap();
        git_in(&["checkout", "-b", "feat/no-origin-head"]);
        assert_eq!(
            resolve_default_branch_sha(&common_dir).as_deref(),
            Some(c3.as_str()),
            "local master must win over remote-only origin/main when origin/HEAD is unset"
        );
        // When NO local main/master exists either, remote-only `origin/main` is still used as pass-2 fallback!
        git_in(&["branch", "-D", "master"]);
        assert_eq!(
            resolve_default_branch_sha(&common_dir).as_deref(),
            Some(c1.as_str()),
            "remote-only origin/main must still resolve in pass 2 when no local default branch exists"
        );

        // 4. `eval` rejects flag-injection `--base=--output=...` with `BackendError::InvalidArgument`!
        let scope =
            WorktreeScope::new(common_dir.display().to_string(), repo.display().to_string());
        let canary = tmp.path().join("canary.txt");
        fs::write(&canary, "keep me").unwrap();
        let bad_base = format!("--output={}", canary.display());
        let err = collect_pr_eval_cases(&scope, Some(&bad_base), 3).unwrap_err();
        assert!(matches!(err, BackendError::InvalidArgument(_)));
        assert_eq!(fs::read_to_string(&canary).unwrap(), "keep me");
    }

    #[test]
    fn interrupted_first_build_stuck_building_recovers_via_auto_sync_and_reports_honest_syncing() {
        let tmp = tempfile::Builder::new()
            .prefix("ai-stuck-recovery-")
            .tempdir()
            .expect("tempdir");
        let repo = tmp.path().join("repo");
        let db_path = tmp.path().join("stuck.sqlite");
        fs::create_dir_all(&repo).unwrap();

        let git_in = |args: &[&str]| {
            let out = Command::new("git")
                .arg("-C")
                .arg(&repo)
                .args(args)
                .env("GIT_OPTIONAL_LOCKS", "0")
                .env("GIT_TERMINAL_PROMPT", "0")
                .env("GIT_AUTHOR_NAME", "Test")
                .env("GIT_AUTHOR_EMAIL", "test@aira.local")
                .env("GIT_COMMITTER_NAME", "Test")
                .env("GIT_COMMITTER_EMAIL", "test@aira.local")
                .output()
                .expect("git");
            assert!(out.status.success());
        };
        git_in(&["init", "-b", "main"]);
        fs::write(repo.join("app.py"), "def hello():\n    return 42\n").unwrap();
        git_in(&["add", "."]);
        git_in(&["commit", "-m", "init"]);

        let common_dir = fs::canonicalize(repo.join(".git")).unwrap();
        let repo_canon = fs::canonicalize(&repo).unwrap();
        let scope = WorktreeScope::new(
            common_dir.display().to_string(),
            repo_canon.display().to_string(),
        );

        // Seed SQLite DB, then simulate an interrupted first build (`status = 'building'`, `complete = '0'`).
        {
            let seed_backend = LiveBackend::with_db_path(&db_path);
            seed_backend
                .sync(&scope, &SyncParams { force: false })
                .expect("initial sync");
            let conn = intel_store::schema::open_and_migrate(&db_path).expect("open sqlite");
            conn.execute_batch(
                "UPDATE meta SET value = 'building' WHERE key = 'status';
                 UPDATE meta SET value = '0' WHERE key = 'complete';",
            )
            .unwrap();
        }

        // 1. Without auto-sync (`--direct` mode), `index_state` must NOT falsely claim `syncing: true`!
        let direct_backend = LiveBackend::with_db_path(&db_path);
        let direct_state = direct_backend.index_state(&scope).expect("direct state");
        assert_eq!(direct_state.status, IndexStatus::Building);
        assert!(!direct_state.complete);
        assert!(
            !direct_state.syncing,
            "stale persisted building row must never report syncing=true when no sync is running"
        );

        // 2. With daemon auto-sync enabled, an `inspect` call triggers background recovery sync
        //    automatically and brings the index to `Ready` without manual intervention!
        let mut daemon_backend = LiveBackend::with_db_path(&db_path).with_auto_sync(true);
        daemon_backend.auto_sync = Arc::new(AutoSyncController::new(Duration::ZERO));

        let first_err = daemon_backend
            .inspect(
                &scope,
                &InspectParams {
                    target: "app.py".to_string(),
                    targets: Vec::new(),
                    operation: intel_proto::InspectOperation::Outline,
                    names: None,
                    kinds: None,
                    path: None,
                    include_slices: None,
                    include_commits: None,
                    budget_tokens: None,
                    scope_dir: None,
                },
                None,
            )
            .unwrap_err();
        assert!(matches!(first_err, BackendError::Unevaluated { .. }));

        let deadline = Instant::now() + Duration::from_secs(5);
        while Instant::now() < deadline {
            if let Ok(st) = daemon_backend.index_state(&scope) {
                if st.complete && st.status == IndexStatus::Ready {
                    break;
                }
            }
            thread::sleep(Duration::from_millis(15));
        }

        let recovered = daemon_backend
            .inspect(
                &scope,
                &InspectParams {
                    target: "app.py".to_string(),
                    targets: Vec::new(),
                    operation: intel_proto::InspectOperation::Outline,
                    names: None,
                    kinds: None,
                    path: None,
                    include_slices: None,
                    include_commits: None,
                    budget_tokens: None,
                    scope_dir: None,
                },
                None,
            )
            .expect("inspect succeeds after automatic stuck-building recovery");
        assert!(recovered.index_state.complete);
        assert_eq!(recovered.index_state.status, IndexStatus::Ready);
        assert_eq!(recovered.data.symbols.len(), 1);
    }
}
