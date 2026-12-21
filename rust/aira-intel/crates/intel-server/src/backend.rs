//! `ToolBackend` trait, default workspace-crate wiring (`WorkspaceBackend`),
//! error-to-envelope mapping, and protocol v1 exit codes.

use std::path::Path;
use std::sync::{Arc, Mutex};

use intel_log::{LogDiagnoser, LogError, StubDiagnoser};
use intel_proto::{
    codes, DiagnoseParams, DiagnoseResult, DocsParams, DocsResult, ImpactParams, ImpactResult,
    IndexData, IndexParams, IndexState, IndexStatus, InspectParams, InspectResult, ResponseStatus,
    RpcResponse, ScoutParams, SyncData, SyncParams, VerifiedBrief,
};
use intel_scout::{ScoutEngine, ScoutError, StubScout};
use intel_store::{IndexStore, IndexWriter, StoreError, StubStore, WorktreeScope};
use intel_tools::{DeterministicTools, StubTools, ToolError};
use intel_verify::{DraftVerifier, StubVerifier};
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
///
/// Wave 1 tests supply mock/slow backends to test concurrency isolation and
/// socket framing directly; Wave 2 `integrator` constructs [`WorkspaceBackend::new`]
/// with the real `intel-store`, `intel-tools`, `intel-log`, `intel-verify`, and
/// `intel-scout` implementations in ~20 lines without modifying server internals.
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

/// Default [`ToolBackend`] implementation delegating to the workspace crate traits.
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
    /// Wire concrete implementations of the workspace crates (Wave 2 integration entry point).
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

    fn map_store_error(&self, scope: &WorktreeScope, err: StoreError) -> BackendError {
        match err {
            StoreError::IndexNotReady(msg) => match self.store.index_state(scope) {
                Ok(state) if state.status == IndexStatus::Building => {
                    BackendError::IndexBuilding(msg)
                }
                _ => BackendError::IndexMissing(msg),
            },
            StoreError::NotFound(msg) => BackendError::NotFound(msg),
            StoreError::Parse(e) => BackendError::Internal(format!("parse error: {e}")),
            StoreError::Backend(msg) => BackendError::Internal(msg),
            StoreError::Io(e) => BackendError::Internal(format!("I/O error: {e}")),
        }
    }

    fn map_tool_error(&self, scope: &WorktreeScope, err: ToolError) -> BackendError {
        match err {
            ToolError::InvalidArgument(msg) => BackendError::InvalidArgument(msg),
            ToolError::Store(e) => self.map_store_error(scope, e),
            ToolError::Plugin(msg) => BackendError::PluginFailed(msg),
            ToolError::Unimplemented(name) => BackendError::Unevaluated {
                code: codes::U_INTEL_UNEVALUATED.to_string(),
                message: format!("tool {name} not yet wired"),
                index_state: self
                    .store
                    .index_state(scope)
                    .unwrap_or_else(|_| IndexState::missing()),
            },
        }
    }

    fn map_log_error(&self, scope: &WorktreeScope, err: LogError) -> BackendError {
        match err {
            LogError::InvalidArgument(msg) => BackendError::InvalidArgument(msg),
            LogError::NotFound(msg) => BackendError::NotFound(msg),
            LogError::Store(e) => self.map_store_error(scope, e),
            LogError::Io(e) => BackendError::Internal(format!("I/O error: {e}")),
            LogError::Unimplemented(name) => BackendError::Unevaluated {
                code: codes::U_INTEL_UNEVALUATED.to_string(),
                message: format!("tool {name} not yet wired"),
                index_state: self
                    .store
                    .index_state(scope)
                    .unwrap_or_else(|_| IndexState::missing()),
            },
        }
    }

    fn map_scout_error(&self, scope: &WorktreeScope, err: ScoutError) -> BackendError {
        match err {
            ScoutError::Store(e) => self.map_store_error(scope, e),
            ScoutError::Verify(e) => BackendError::Internal(format!("verifier error: {e}")),
            ScoutError::Unimplemented(name) => BackendError::Unevaluated {
                code: codes::U_INTEL_UNEVALUATED.to_string(),
                message: format!("tool {name} not yet wired"),
                index_state: self
                    .store
                    .index_state(scope)
                    .unwrap_or_else(|_| IndexState::missing()),
            },
        }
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
            .map_err(|e| self.map_store_error(scope, e))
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
            .map_err(|e| self.map_store_error(scope, e))?;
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
            .map_err(|e| self.map_store_error(scope, e))?;
        let scip_edges_ingested = if let Some(ref scip_path) = params.scip_path {
            writer
                .ingest_scip_file(scope, Path::new(scip_path))
                .map_err(|e| self.map_store_error(scope, e))?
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
            .map_err(|e| self.map_tool_error(scope, e))?;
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
            .map_err(|e| self.map_tool_error(scope, e))?;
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
            .map_err(|e| self.map_tool_error(scope, e))?;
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
            .map_err(|e| self.map_log_error(scope, e))?;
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
        // Protocol v1 §4.5: `max_tokens` overrides `budget_tokens` if set.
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
            .map_err(|e| self.map_scout_error(scope, e))?;
        let state = self.current_index_state(scope);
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
