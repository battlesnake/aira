//! `ToolBackend` trait, default workspace-crate wiring (`WorkspaceBackend`,
//! `LiveBackend`), error-to-envelope mapping, and protocol v1 exit codes.

use std::collections::{BTreeMap, HashSet};
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::{Arc, Mutex};
use std::time::{SystemTime, UNIX_EPOCH};

use intel_log::{handle_diagnose, LogDiagnoser, LogError, StubDiagnoser};
use intel_proto::{
    codes, AiraConfigSubset, DiagnoseParams, DiagnoseResult, DocsParams, DocsResult, ImpactParams,
    ImpactResult, IndexData, IndexParams, IndexState, IndexStatus, InspectParams, InspectResult,
    IntelConfig, ResponseStatus, RpcResponse, ScoutParams, SyncData, SyncParams, VerifiedBrief,
};
use intel_scout::{
    compute_cited_blobs, run_pr_eval, warm_cache, LocalScoutEngine, PrEvalCase, ScoredVectorHit,
    ScoutEngine, ScoutError, StubScout, VectorIndex, VectorItem, VerifiedBriefCache, WarmTarget,
};
use intel_store::{
    EmbeddingRecord, EmbeddingStore, IndexStore, IndexWriter, SqliteIndexStore, StoreError,
    StubStore, VectorEncoding, VerifiedCacheEntry, VerifiedCacheStore, WorktreeScope,
};
use intel_tools::{DeterministicTools, StubTools, ToolError, ToolsEngine};
use intel_verify::{DraftVerifier, MechanicalVerifier, StubVerifier};
use serde_json::Value;
use thiserror::Error;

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
#[derive(Debug, Error)]
pub enum BackendError {
    #[error("invalid argument: {0}")]
    InvalidArgument(String),
    #[error("not a git project: {0}")]
    NotProject(String),
    #[error("not found: {0}")]
    NotFound(String),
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
        index_state: IndexState,
    },
    #[error("repo plugin failed: {0}")]
    PluginFailed(String),
    #[error("internal error: {0}")]
    Internal(String),
}

impl BackendError {
    pub fn into_response(self, request_id: &str, elapsed_ms: u64) -> RpcResponse {
        match self {
            Self::InvalidArgument(msg) => RpcResponse::error(
                request_id,
                codes::E_ARGUMENT_INVALID,
                msg,
                IndexState::missing(),
                elapsed_ms,
            ),
            Self::NotProject(msg) => RpcResponse::error(
                request_id,
                codes::E_NOT_PROJECT,
                msg,
                IndexState::missing(),
                elapsed_ms,
            ),
            Self::NotFound(msg) => RpcResponse::error(
                request_id,
                codes::E_NOT_FOUND,
                msg,
                IndexState::missing(),
                elapsed_ms,
            ),
            Self::ConfigInvalid(msg) => RpcResponse::error(
                request_id,
                codes::E_CONFIG_INVALID,
                msg,
                IndexState::missing(),
                elapsed_ms,
            ),
            Self::IndexBuilding(msg) => RpcResponse::unevaluated(
                request_id,
                codes::U_INTEL_INDEX_BUILDING,
                msg,
                IndexState::building(None),
                elapsed_ms,
            ),
            Self::IndexMissing(msg) => RpcResponse::unevaluated(
                request_id,
                codes::U_INTEL_INDEX_MISSING,
                msg,
                IndexState::missing(),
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
                IndexState::missing(),
                elapsed_ms,
            ),
            Self::Internal(msg) => RpcResponse::error(
                request_id,
                codes::E_INTEL_INTERNAL,
                msg,
                IndexState::error(),
                elapsed_ms,
            ),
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

    fn eval(
        &self,
        _scope: &WorktreeScope,
        _params: &EvalParams,
    ) -> Result<BackendOutput<Value>, BackendError> {
        Err(BackendError::Unevaluated {
            code: codes::U_INTEL_UNEVALUATED.to_string(),
            message: "eval runner not yet wired in this backend".to_string(),
            index_state: IndexState::missing(),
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
            index_state: IndexState::missing(),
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
    }
}

fn map_tool_error(store: &dyn IndexStore, scope: &WorktreeScope, err: ToolError) -> BackendError {
    match err {
        ToolError::InvalidArgument(msg) => BackendError::InvalidArgument(msg),
        ToolError::NotFound(msg) => BackendError::NotFound(msg),
        ToolError::NotProject(msg) => BackendError::NotProject(msg),
        ToolError::ConfigInvalid(msg) => BackendError::ConfigInvalid(msg),
        ToolError::Unevaluated {
            code,
            message,
            index_state,
        } => BackendError::Unevaluated {
            code: code.to_string(),
            message,
            index_state,
        },
        ToolError::Store(e) => map_store_error(store, scope, e),
        ToolError::Plugin(msg) => BackendError::PluginFailed(msg),
        ToolError::Io(e) => BackendError::Internal(format!("I/O error: {e}")),
        ToolError::Unimplemented(name) => BackendError::Unevaluated {
            code: codes::U_INTEL_UNEVALUATED.to_string(),
            message: format!("tool {name} not yet wired"),
            index_state: store
                .index_state(scope)
                .unwrap_or_else(|_| IndexState::missing()),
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
            index_state: store
                .index_state(scope)
                .unwrap_or_else(|_| IndexState::missing()),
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
            index_state: store
                .index_state(scope)
                .unwrap_or_else(|_| IndexState::missing()),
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
            index_state: state,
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
            .unwrap_or_else(|_| IndexState::missing())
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
                index_state: self.current_index_state(scope),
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
                index_state: self.current_index_state(scope),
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
            .search_embeddings(
                &self.scope,
                query_vec,
                None,
                top_k.saturating_mul(2).max(top_k),
            )
            .unwrap_or_default();
        matches
            .into_iter()
            .filter_map(|m| {
                let path = m.path?;
                if let Some(g) = scope_glob {
                    if !intel_verify::glob_matches(g, &path) {
                        return None;
                    }
                }
                Some(ScoredVectorHit {
                    item: VectorItem {
                        id: m.key,
                        path,
                        start_line: 1,
                        end_line: 1,
                        kind: m.kind,
                        preview: String::new(),
                    },
                    score: m.score,
                })
            })
            .take(top_k)
            .collect()
    }

    fn len(&self) -> usize {
        // Count via zero-allocation check is not required by hybrid retrieval;
        // returning 1 when embeddings exist or 0 otherwise is cheap if needed.
        // We probe with a 1-element dummy only if empty check is invoked; safer
        // to report non-zero so `retrieve_hybrid` delegates to `search(...)`.
        1
    }
}

/// Full production [`ToolBackend`] wiring `SqliteIndexStore`, `ToolsEngine`,
/// `intel_log::handle_diagnose`, `MechanicalVerifier`, `LocalScoutEngine`,
/// `run_pr_eval`, and `warm_cache` with per-worktree `.aira/config` loading.
pub struct LiveBackend {
    store: Arc<SqliteIndexStore>,
    writer: Mutex<SqliteIndexStore>,
    tools: ToolsEngine,
    verified_cache: Arc<VerifiedBriefCache>,
    gpu_configured: bool,
}

impl std::fmt::Debug for LiveBackend {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("LiveBackend")
            .field("gpu_configured", &self.gpu_configured)
            .finish()
    }
}

impl Default for LiveBackend {
    fn default() -> Self {
        Self::new()
    }
}

impl LiveBackend {
    /// Creates a production backend storing per-repo SQLite DBs under the
    /// default XDG cache directory (`$XDG_CACHE_HOME/aira/intel/`).
    pub fn new() -> Self {
        Self {
            store: Arc::new(SqliteIndexStore::new()),
            writer: Mutex::new(SqliteIndexStore::new()),
            tools: ToolsEngine::default(),
            verified_cache: Arc::new(VerifiedBriefCache::new()),
            gpu_configured: false,
        }
    }

    /// Creates a backend storing per-repo SQLite DBs under `cache_dir`.
    pub fn with_cache_dir(cache_dir: impl Into<PathBuf>) -> Self {
        let dir = cache_dir.into();
        Self {
            store: Arc::new(SqliteIndexStore::with_cache_dir(&dir)),
            writer: Mutex::new(SqliteIndexStore::with_cache_dir(dir)),
            tools: ToolsEngine::default(),
            verified_cache: Arc::new(VerifiedBriefCache::new()),
            gpu_configured: false,
        }
    }

    /// Creates a backend backed by a single explicit SQLite file path.
    pub fn with_db_path(db_path: impl Into<PathBuf>) -> Self {
        let path = db_path.into();
        Self {
            store: Arc::new(SqliteIndexStore::with_db_path(&path)),
            writer: Mutex::new(SqliteIndexStore::with_db_path(path)),
            tools: ToolsEngine::default(),
            verified_cache: Arc::new(VerifiedBriefCache::new()),
            gpu_configured: false,
        }
    }

    pub fn with_gpu_configured(mut self, configured: bool) -> Self {
        self.gpu_configured = configured;
        self
    }

    pub fn store(&self) -> &Arc<SqliteIndexStore> {
        &self.store
    }

    fn load_worktree_config(&self, scope: &WorktreeScope) -> Result<IntelConfig, BackendError> {
        let cfg_path = Path::new(&scope.worktree_dir).join(".aira").join("config");
        if !cfg_path.is_file() {
            return Ok(IntelConfig::default());
        }
        let raw = fs::read_to_string(&cfg_path).map_err(|e| {
            BackendError::ConfigInvalid(format!("failed to read {}: {e}", cfg_path.display()))
        })?;
        let subset: AiraConfigSubset = serde_json::from_str(&raw).map_err(|e| {
            BackendError::ConfigInvalid(format!("invalid {}: {e}", cfg_path.display()))
        })?;
        let intel = subset.intel.unwrap_or_default();
        intel
            .validate()
            .map_err(|e| BackendError::ConfigInvalid(e.to_string()))?;
        Ok(intel)
    }

    fn require_ready_index(&self, scope: &WorktreeScope) -> Result<IndexState, BackendError> {
        let state = self
            .store
            .index_state(scope)
            .map_err(|e| map_store_error(self.store.as_ref(), scope, e))?;
        match state.status {
            IndexStatus::Ready if state.complete => Ok(state),
            IndexStatus::Building => Err(BackendError::IndexBuilding(
                "base index build is currently in progress".to_string(),
            )),
            IndexStatus::Missing => Err(BackendError::IndexMissing(
                "base index has not been built; run `aira-intel sync` or `aira-intel index`"
                    .to_string(),
            )),
            _ => Err(BackendError::Unevaluated {
                code: codes::U_INTEL_UNEVALUATED.to_string(),
                message: format!("index is not complete (status={:?})", state.status),
                index_state: state,
            }),
        }
    }

    fn current_index_state(&self, scope: &WorktreeScope) -> IndexState {
        self.store
            .index_state(scope)
            .unwrap_or_else(|_| IndexState::missing())
    }
}

impl ToolBackend for LiveBackend {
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
        let (state, report) = guard
            .sync_with_report(scope, params.force)
            .map_err(|e| map_store_error(self.store.as_ref(), scope, e))?;
        Ok(BackendOutput::ok(report, state, false))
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
        let (state, report) = guard
            .sync_with_report(scope, params.force)
            .map_err(|e| map_store_error(self.store.as_ref(), scope, e))?;
        let scip_edges_ingested = if let Some(ref scip_path) = params.scip_path {
            guard
                .ingest_scip_file(scope, Path::new(scip_path))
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
        let outcome = self
            .tools
            .inspect_outcome(self.store.as_ref(), scope, &effective)
            .map_err(|e| map_tool_error(self.store.as_ref(), scope, e))?;
        Ok(BackendOutput::ok(
            outcome.data,
            outcome.index_state,
            outcome.truncated,
        ))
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
        let outcome = self
            .tools
            .docs_outcome(self.store.as_ref(), scope, &effective)
            .map_err(|e| map_tool_error(self.store.as_ref(), scope, e))?;
        Ok(BackendOutput::ok(
            outcome.data,
            outcome.index_state,
            outcome.truncated,
        ))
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
        let outcome = self
            .tools
            .impact_outcome(self.store.as_ref(), scope, &effective)
            .map_err(|e| map_tool_error(self.store.as_ref(), scope, e))?;
        Ok(BackendOutput::ok(
            outcome.data,
            outcome.index_state,
            outcome.truncated,
        ))
    }

    fn diagnose(
        &self,
        scope: &WorktreeScope,
        params: &DiagnoseParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<DiagnoseResult>, BackendError> {
        let config = self.load_worktree_config(scope)?;
        let mut effective = params.clone();
        if effective.budget_tokens.is_none() {
            effective.budget_tokens = budget_tokens;
        }
        let resp = handle_diagnose(self.store.as_ref(), scope, &config, effective)
            .map_err(|e| map_log_error(self.store.as_ref(), scope, e))?;
        let state = self.current_index_state(scope);
        Ok(BackendOutput::ok(resp.result, state, resp.truncated))
    }

    fn scout(
        &self,
        scope: &WorktreeScope,
        params: &ScoutParams,
        budget_tokens: Option<u32>,
    ) -> Result<BackendOutput<VerifiedBrief>, BackendError> {
        let state = self.require_ready_index(scope)?;
        let config = self.load_worktree_config(scope)?;
        let mut effective = params.clone();
        if effective.max_tokens.is_none() {
            effective.max_tokens = budget_tokens;
        }
        let verifier = MechanicalVerifier::new(config.clone());
        let adapter: Arc<dyn VectorIndex> = Arc::new(SqliteVectorIndexAdapter {
            store: Arc::clone(&self.store),
            scope: scope.clone(),
        });
        let engine = LocalScoutEngine::new(config)
            .map_err(|e| map_scout_error(self.store.as_ref(), scope, e))?
            .with_vector_index(adapter);
        let brief = engine
            .scout(self.store.as_ref(), &verifier, scope, &effective)
            .map_err(|e| map_scout_error(self.store.as_ref(), scope, e))?;
        map_scout_brief(brief, state)
    }

    fn eval(
        &self,
        scope: &WorktreeScope,
        params: &EvalParams,
    ) -> Result<BackendOutput<Value>, BackendError> {
        let state = self.require_ready_index(scope)?;
        let config = self.load_worktree_config(scope)?;
        let limit = params.limit.unwrap_or(10).clamp(1, 200);
        let cases = collect_pr_eval_cases(scope, params.base_ref.as_deref(), limit)?;
        let report = run_pr_eval(self.store.as_ref(), scope, &config, &cases)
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
        let state = self.require_ready_index(scope)?;
        let config = self.load_worktree_config(scope)?;
        let verifier = MechanicalVerifier::new(config.clone());
        let engine = LocalScoutEngine::new(config.clone())
            .map_err(|e| map_scout_error(self.store.as_ref(), scope, e))?;

        let targets = build_warm_targets(&config, params);
        let report = warm_cache(
            &engine,
            self.verified_cache.as_ref(),
            self.store.as_ref(),
            &verifier,
            scope,
            &config,
            &targets,
        );

        // Persist any newly verified briefs into SQLite's `verified_cache` table.
        let now = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_secs() as i64)
            .unwrap_or(0);
        let wt_root = Path::new(&scope.worktree_dir);
        for target in &targets {
            if let Some(brief) = self.verified_cache.get(scope, &target.scope_key) {
                if let Ok(cited_blobs) = compute_cited_blobs(wt_root, &brief) {
                    if let Ok(brief_json) = serde_json::to_string(&brief) {
                        let entry = VerifiedCacheEntry {
                            key: target.scope_key.clone(),
                            cited_blobs,
                            brief_json,
                            created_at: now,
                        };
                        let _ = self.store.put_verified_cache(scope, &entry);
                    }
                }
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
    let rev = base_ref.unwrap_or("HEAD");
    let output = Command::new("git")
        .arg("-C")
        .arg(&scope.worktree_dir)
        .args([
            "log",
            rev,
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

        let mut ground_truth_files = Vec::new();
        let mut ground_truth_tests = Vec::new();
        for line in files_part.lines().map(str::trim).filter(|l| !l.is_empty()) {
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
/// - `2`: bad arguments / config / not-project / not-found / protocol error
/// - `3`: `unevaluated` (never exit 0!)
/// - `4`: internal or plugin error
pub fn exit_code_for_response(resp: &RpcResponse) -> i32 {
    match resp.status {
        ResponseStatus::Ok | ResponseStatus::PartialFactsOnly => 0,
        ResponseStatus::Unevaluated => 3,
        ResponseStatus::Error => match resp.code.as_deref() {
            Some(
                codes::E_ARGUMENT_INVALID
                | codes::E_NOT_PROJECT
                | codes::E_NOT_FOUND
                | codes::E_CONFIG_INVALID
                | codes::E_INTEL_PROTOCOL,
            ) => 2,
            Some(codes::E_INTEL_INTERNAL | codes::E_INTEL_PLUGIN_FAILED) => 4,
            _ => 4,
        },
    }
}
