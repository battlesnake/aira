//! Unix-socket NDJSON-RPC v1 daemon and CLI dispatch layer for `aira-intel`.

pub mod backend;
pub mod client;
pub mod pool;
pub mod socket;

use std::path::PathBuf;
use std::sync::atomic::AtomicBool;
use std::sync::Arc;
use std::time::{Duration, Instant};

use intel_proto::{
    codes, resolve_socket_path, DiagnoseParams, DocsParams, HealthData, ImpactParams, IndexParams,
    IndexState, InspectParams, PingData, ResponseStatus, RpcRequest, RpcResponse, ScoutParams,
    SyncParams, ToolName, DEFAULT_MAX_SLOTS, DEFAULT_SCOUT_TIMEOUT_MS, MAX_BUDGET_TOKENS,
    MAX_FRAME_BYTES, PROTOCOL_VERSION,
};
use serde_json::Value;
use thiserror::Error;

pub use backend::{
    exit_code_for_response, BackendError, BackendOutput, EvalParams, LiveBackend, ToolBackend,
    WarmCacheParams, WorkspaceBackend,
};
pub use client::{ClientError, UnixRpcClient};
pub use intel_store::WorktreeScope;
pub use pool::{default_fast_workers, default_fast_workers_for, PoolError, WorkerPool};
pub use socket::{bind_unix_socket, install_signal_handlers, ServerHandle, SocketGuard};

pub const DEFAULT_FAST_WORKERS: usize = 4;
pub const DEFAULT_MAX_CONNECTIONS: usize = 128;

#[derive(Debug, Error)]
pub enum ServerError {
    #[error("I/O error: {0}")]
    Io(#[from] std::io::Error),
    #[error("serialization error: {0}")]
    Json(#[from] serde_json::Error),
    #[error("socket path {0} already exists and is not a Unix socket")]
    SocketPathNotSocket(PathBuf),
    #[error("another aira-intel daemon is already listening on {0}")]
    AlreadyRunning(PathBuf),
    #[error("server thread error: {0}")]
    ThreadJoin(String),
}

#[derive(Debug, Clone)]
pub struct ServerConfig {
    pub socket_path: PathBuf,
    pub fast_workers: usize,
    pub gpu_slots: usize,
    pub scout_timeout_ms: u64,
    pub max_frame_bytes: usize,
    pub max_connections: usize,
}

impl ServerConfig {
    pub fn new(socket_path: impl Into<PathBuf>) -> Self {
        Self {
            socket_path: socket_path.into(),
            fast_workers: default_fast_workers(),
            gpu_slots: DEFAULT_MAX_SLOTS,
            scout_timeout_ms: DEFAULT_SCOUT_TIMEOUT_MS,
            max_frame_bytes: MAX_FRAME_BYTES,
            max_connections: DEFAULT_MAX_CONNECTIONS,
        }
    }
}

impl Default for ServerConfig {
    fn default() -> Self {
        let socket_path = resolve_socket_path().unwrap_or_else(|| PathBuf::from("aira-intel.sock"));
        Self::new(socket_path)
    }
}

/// Concurrent NDJSON-RPC v1 server with isolated fast-path and GPU-scout pools.
pub struct IntelServer {
    config: ServerConfig,
    started_at: Instant,
    backend: Arc<dyn ToolBackend>,
    fast_pool: WorkerPool,
    scout_pool: WorkerPool,
}

impl std::fmt::Debug for IntelServer {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("IntelServer")
            .field("config", &self.config)
            .field("fast_pool", &self.fast_pool)
            .field("scout_pool", &self.scout_pool)
            .finish()
    }
}

impl Default for IntelServer {
    fn default() -> Self {
        Self::new(
            ServerConfig::default(),
            Arc::new(WorkspaceBackend::with_stubs()),
        )
    }
}

impl IntelServer {
    pub fn new(config: ServerConfig, backend: Arc<dyn ToolBackend>) -> Self {
        let fast_pool = WorkerPool::new("fast", config.fast_workers.max(2));
        let scout_pool = WorkerPool::new("scout", config.gpu_slots.max(1));
        Self {
            config,
            started_at: Instant::now(),
            backend,
            fast_pool,
            scout_pool,
        }
    }

    pub fn config(&self) -> &ServerConfig {
        &self.config
    }

    pub fn backend(&self) -> &Arc<dyn ToolBackend> {
        &self.backend
    }

    pub fn gpu_slots_in_use(&self) -> usize {
        self.scout_pool.in_use()
    }

    pub fn shutdown_pools(&self) {
        self.fast_pool.shutdown();
        self.scout_pool.shutdown();
    }

    /// Runs the Unix socket daemon in the current thread until `SIGINT` or `SIGTERM`.
    pub fn serve_until_signal(self: Arc<Self>) -> Result<(), ServerError> {
        install_signal_handlers();
        let (listener, guard) = bind_unix_socket(&self.config.socket_path)?;
        eprintln!(
            "aira-intel: listening on {} (pid={}, fast_workers={}, gpu_slots={})",
            self.config.socket_path.display(),
            std::process::id(),
            self.fast_pool.size(),
            self.scout_pool.size()
        );
        let local_shutdown = Arc::new(AtomicBool::new(false));
        socket::run_accept_loop(self, listener, guard, local_shutdown, true)
    }

    /// Starts the Unix socket daemon on a background thread and returns a [`ServerHandle`].
    pub fn spawn(self: Arc<Self>) -> Result<ServerHandle, ServerError> {
        socket::spawn_server(self)
    }

    /// Synchronous direct dispatch (useful for in-process CLI calls and unit tests).
    pub fn dispatch(&self, req: &RpcRequest) -> RpcResponse {
        let start = Instant::now();
        if let Some(err_resp) = self.validate_envelope(req, start) {
            return err_resp;
        }
        match req.tool {
            ToolName::Ping => self.handle_ping(req, start),
            ToolName::Health => self.handle_health(req, start),
            _ => Self::execute_tool(Arc::clone(&self.backend), req, start),
        }
    }

    /// Pool-isolated dispatch used by the Unix socket daemon:
    /// - `Ping` / `Health`: immediate inline execution (never queued).
    /// - Deterministic tools (`AiraInspect`, `AiraDocs`, `AiraImpact`, `AiraDiagnose`,
    ///   `Sync`, `Index`): executed on `fast_pool`.
    /// - GPU `AiraScout`: executed on `scout_pool` with `scout_timeout_ms` cap.
    pub fn dispatch_routed(&self, req: &RpcRequest) -> RpcResponse {
        let start = Instant::now();
        if let Some(err_resp) = self.validate_envelope(req, start) {
            return err_resp;
        }

        match req.tool {
            ToolName::Ping => self.handle_ping(req, start),
            ToolName::Health => self.handle_health(req, start),
            ToolName::AiraScout => {
                let backend = Arc::clone(&self.backend);
                let req_owned = req.clone();
                let timeout = Duration::from_millis(self.config.scout_timeout_ms.max(1));
                match self.scout_pool.execute(Some(timeout), move || {
                    Self::execute_tool(backend, &req_owned, start)
                }) {
                    Ok(resp) => resp,
                    Err(PoolError::Timeout(ms)) => RpcResponse::unevaluated(
                        &req.request_id,
                        codes::U_INTEL_TIMEOUT,
                        format!("aira_scout exceeded timeout of {ms} ms"),
                        IndexState::missing(),
                        start.elapsed().as_millis() as u64,
                    ),
                    Err(PoolError::Closed) => RpcResponse::unevaluated(
                        &req.request_id,
                        codes::U_INTEL_UNAVAILABLE,
                        "server is shutting down",
                        IndexState::missing(),
                        start.elapsed().as_millis() as u64,
                    ),
                    Err(PoolError::Panicked(msg)) => RpcResponse::error(
                        &req.request_id,
                        codes::E_INTEL_INTERNAL,
                        format!("aira_scout worker panicked: {msg}"),
                        IndexState::error(),
                        start.elapsed().as_millis() as u64,
                    ),
                }
            }
            _ => {
                let backend = Arc::clone(&self.backend);
                let req_owned = req.clone();
                match self
                    .fast_pool
                    .execute(None, move || Self::execute_tool(backend, &req_owned, start))
                {
                    Ok(resp) => resp,
                    Err(PoolError::Closed) => RpcResponse::unevaluated(
                        &req.request_id,
                        codes::U_INTEL_UNAVAILABLE,
                        "server is shutting down",
                        IndexState::missing(),
                        start.elapsed().as_millis() as u64,
                    ),
                    Err(PoolError::Timeout(ms)) => RpcResponse::unevaluated(
                        &req.request_id,
                        codes::U_INTEL_TIMEOUT,
                        format!("request timed out after {ms} ms"),
                        IndexState::missing(),
                        start.elapsed().as_millis() as u64,
                    ),
                    Err(PoolError::Panicked(msg)) => RpcResponse::error(
                        &req.request_id,
                        codes::E_INTEL_INTERNAL,
                        format!("worker panicked: {msg}"),
                        IndexState::error(),
                        start.elapsed().as_millis() as u64,
                    ),
                }
            }
        }
    }

    /// Direct helper for CLI `eval` subcommand.
    pub fn run_eval(&self, scope: &WorktreeScope, params: &EvalParams) -> RpcResponse {
        let start = Instant::now();
        let res = self.backend.eval(scope, params);
        value_output_to_response("cli-eval", res, start)
    }

    /// Direct helper for CLI `warm-cache` subcommand.
    pub fn run_warm_cache(&self, scope: &WorktreeScope, params: &WarmCacheParams) -> RpcResponse {
        let start = Instant::now();
        let res = self.backend.warm_cache(scope, params);
        value_output_to_response("cli-warm-cache", res, start)
    }

    fn validate_envelope(&self, req: &RpcRequest, start: Instant) -> Option<RpcResponse> {
        if req.protocol_version != PROTOCOL_VERSION {
            return Some(RpcResponse::error(
                &req.request_id,
                codes::E_INTEL_PROTOCOL,
                format!(
                    "unsupported protocol_version {} (expected {})",
                    req.protocol_version, PROTOCOL_VERSION
                ),
                IndexState::missing(),
                start.elapsed().as_millis() as u64,
            ));
        }

        if let Some(budget) = req.budget_tokens {
            if budget == 0 || budget > MAX_BUDGET_TOKENS {
                return Some(RpcResponse::error(
                    &req.request_id,
                    codes::E_ARGUMENT_INVALID,
                    format!(
                        "budget_tokens must be between 1 and {MAX_BUDGET_TOKENS} (got {budget})"
                    ),
                    IndexState::missing(),
                    start.elapsed().as_millis() as u64,
                ));
            }
        }

        if req.tool.requires_repo_scope()
            && (req.repo_common_dir.trim().is_empty() || req.worktree_dir.trim().is_empty())
        {
            return Some(RpcResponse::error(
                &req.request_id,
                codes::E_NOT_PROJECT,
                format!(
                    "tool {} requires non-empty repo_common_dir and worktree_dir",
                    req.tool.as_str()
                ),
                IndexState::missing(),
                start.elapsed().as_millis() as u64,
            ));
        }

        None
    }

    fn handle_ping(&self, req: &RpcRequest, start: Instant) -> RpcResponse {
        let data = serde_json::to_value(PingData {
            pong: true,
            protocol_version: PROTOCOL_VERSION,
            version: env!("CARGO_PKG_VERSION").to_string(),
        })
        .expect("serialize PingData");
        RpcResponse::ok(
            &req.request_id,
            IndexState::missing(),
            data,
            false,
            start.elapsed().as_millis() as u64,
        )
    }

    fn handle_health(&self, req: &RpcRequest, start: Instant) -> RpcResponse {
        let data = serde_json::to_value(HealthData {
            version: env!("CARGO_PKG_VERSION").to_string(),
            pid: std::process::id(),
            uptime_ms: self.started_at.elapsed().as_millis() as u64,
            socket_path: self.config.socket_path.display().to_string(),
            gpu_configured: self.backend.gpu_configured(),
            gpu_slots_total: self.scout_pool.size(),
            gpu_slots_in_use: self.scout_pool.in_use(),
        })
        .expect("serialize HealthData");
        RpcResponse::ok(
            &req.request_id,
            IndexState::missing(),
            data,
            false,
            start.elapsed().as_millis() as u64,
        )
    }

    fn execute_tool(
        backend: Arc<dyn ToolBackend>,
        req: &RpcRequest,
        start: Instant,
    ) -> RpcResponse {
        let scope = WorktreeScope::new(req.repo_common_dir.clone(), req.worktree_dir.clone());
        match req.tool {
            ToolName::Sync => match serde_json::from_value::<SyncParams>(req.params.clone()) {
                Ok(params) => value_output_to_response(
                    &req.request_id,
                    serialize_output(backend.sync(&scope, &params), serde_json::to_value),
                    start,
                ),
                Err(e) => bad_params_response(&req.request_id, "sync", e, start),
            },
            ToolName::Index => match serde_json::from_value::<IndexParams>(req.params.clone()) {
                Ok(params) => value_output_to_response(
                    &req.request_id,
                    serialize_output(backend.index(&scope, &params), serde_json::to_value),
                    start,
                ),
                Err(e) => bad_params_response(&req.request_id, "index", e, start),
            },
            ToolName::AiraInspect => {
                match serde_json::from_value::<InspectParams>(req.params.clone()) {
                    Ok(params) => value_output_to_response(
                        &req.request_id,
                        serialize_output(
                            backend.inspect(&scope, &params, req.budget_tokens),
                            serde_json::to_value,
                        ),
                        start,
                    ),
                    Err(e) => bad_params_response(&req.request_id, "aira_inspect", e, start),
                }
            }
            ToolName::AiraDocs => match serde_json::from_value::<DocsParams>(req.params.clone()) {
                Ok(params) => value_output_to_response(
                    &req.request_id,
                    serialize_output(
                        backend.docs(&scope, &params, req.budget_tokens),
                        serde_json::to_value,
                    ),
                    start,
                ),
                Err(e) => bad_params_response(&req.request_id, "aira_docs", e, start),
            },
            ToolName::AiraImpact => {
                match serde_json::from_value::<ImpactParams>(req.params.clone()) {
                    Ok(params) => value_output_to_response(
                        &req.request_id,
                        serialize_output(
                            backend.impact(&scope, &params, req.budget_tokens),
                            serde_json::to_value,
                        ),
                        start,
                    ),
                    Err(e) => bad_params_response(&req.request_id, "aira_impact", e, start),
                }
            }
            ToolName::AiraDiagnose => {
                match serde_json::from_value::<DiagnoseParams>(req.params.clone()) {
                    Ok(params) => {
                        if params.log_path.is_none() && params.job_name.is_none() {
                            return RpcResponse::error(
                                &req.request_id,
                                codes::E_ARGUMENT_INVALID,
                                "aira_diagnose requires at least one of log_path or job_name",
                                IndexState::missing(),
                                start.elapsed().as_millis() as u64,
                            );
                        }
                        value_output_to_response(
                            &req.request_id,
                            serialize_output(
                                backend.diagnose(&scope, &params, req.budget_tokens),
                                serde_json::to_value,
                            ),
                            start,
                        )
                    }
                    Err(e) => bad_params_response(&req.request_id, "aira_diagnose", e, start),
                }
            }
            ToolName::AiraScout => {
                match serde_json::from_value::<ScoutParams>(req.params.clone()) {
                    Ok(params) => {
                        if params.question.trim().is_empty() {
                            return RpcResponse::error(
                                &req.request_id,
                                codes::E_ARGUMENT_INVALID,
                                "aira_scout requires a non-empty question",
                                IndexState::missing(),
                                start.elapsed().as_millis() as u64,
                            );
                        }
                        value_output_to_response(
                            &req.request_id,
                            serialize_output(
                                backend.scout(&scope, &params, req.budget_tokens),
                                serde_json::to_value,
                            ),
                            start,
                        )
                    }
                    Err(e) => bad_params_response(&req.request_id, "aira_scout", e, start),
                }
            }
            ToolName::Embed | ToolName::Metrics | ToolName::Doctor => RpcResponse::error(
                &req.request_id,
                codes::E_INTEL_INTERNAL,
                format!("tool {} is not yet implemented", req.tool.as_str()),
                IndexState::missing(),
                start.elapsed().as_millis() as u64,
            ),
            ToolName::Ping | ToolName::Health => RpcResponse::error(
                &req.request_id,
                codes::E_INTEL_INTERNAL,
                "unreachable lifecycle tool in execute_tool",
                IndexState::error(),
                start.elapsed().as_millis() as u64,
            ),
        }
    }
}

fn bad_params_response(
    request_id: &str,
    tool: &str,
    err: serde_json::Error,
    start: Instant,
) -> RpcResponse {
    RpcResponse::error(
        request_id,
        codes::E_ARGUMENT_INVALID,
        format!("invalid params for {tool}: {err}"),
        IndexState::missing(),
        start.elapsed().as_millis() as u64,
    )
}

fn serialize_output<T, F>(
    result: Result<BackendOutput<T>, BackendError>,
    to_value: F,
) -> Result<BackendOutput<Value>, BackendError>
where
    F: FnOnce(T) -> Result<Value, serde_json::Error>,
{
    let out = result?;
    let data = to_value(out.data)
        .map_err(|e| BackendError::Internal(format!("failed to serialize tool response: {e}")))?;
    Ok(BackendOutput {
        data,
        index_state: out.index_state,
        truncated: out.truncated,
        status: out.status,
        code: out.code,
        message: out.message,
    })
}

fn value_output_to_response(
    request_id: &str,
    result: Result<BackendOutput<Value>, BackendError>,
    start: Instant,
) -> RpcResponse {
    let elapsed_ms = start.elapsed().as_millis() as u64;
    match result {
        Ok(out) => match out.status {
            ResponseStatus::Ok => RpcResponse::ok(
                request_id,
                out.index_state,
                out.data,
                out.truncated,
                elapsed_ms,
            ),
            ResponseStatus::PartialFactsOnly => RpcResponse::partial_facts(
                request_id,
                out.message
                    .unwrap_or_else(|| "returned verified deterministic facts only".to_string()),
                out.index_state,
                out.data,
                out.truncated,
                elapsed_ms,
            ),
            ResponseStatus::Unevaluated => RpcResponse::unevaluated(
                request_id,
                out.code
                    .unwrap_or_else(|| codes::U_INTEL_UNEVALUATED.to_string()),
                out.message
                    .unwrap_or_else(|| "result could not be established".to_string()),
                out.index_state,
                elapsed_ms,
            ),
            ResponseStatus::Error => RpcResponse::error(
                request_id,
                out.code
                    .unwrap_or_else(|| codes::E_INTEL_INTERNAL.to_string()),
                out.message.unwrap_or_else(|| "backend error".to_string()),
                out.index_state,
                elapsed_ms,
            ),
        },
        Err(err) => err.into_response(request_id, elapsed_ms),
    }
}
