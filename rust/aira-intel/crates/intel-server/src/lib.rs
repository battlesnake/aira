//! Unix-socket NDJSON-RPC v1 daemon and CLI dispatch layer for `aira-intel`.

pub mod backend;
pub mod client;
pub mod doctor;
pub mod embed;
pub mod metrics;
pub mod pool;
pub mod socket;

use std::path::PathBuf;
use std::sync::atomic::AtomicBool;
use std::sync::{Arc, OnceLock};
use std::time::{Duration, Instant};

use intel_proto::{
    codes, resolve_socket_path, DiagnoseParams, DocsParams, DoctorParams, EmbedParams, HealthData,
    ImpactParams, IndexParams, InspectParams, MetricsParams, PingData, ResponseStatus, RpcRequest,
    RpcResponse, ScoutParams, SyncParams, ToolName, DEFAULT_MAX_SLOTS, DEFAULT_SCOUT_TIMEOUT_MS,
    MAX_BUDGET_TOKENS, MAX_FRAME_BYTES, PROTOCOL_VERSION,
};
use serde_json::Value;
use thiserror::Error;

pub use backend::{
    exit_code_for_response, resolve_default_branch_sha, AutoSyncController, AutoSyncState,
    BackendError, BackendOutput, EvalParams, LiveBackend, ToolBackend, WarmCacheParams,
    WorkspaceBackend, AUTO_SYNC_DEBOUNCE_SECS, ENV_AIRA_INTEL_AUTO_SYNC,
};
pub use client::{ClientError, UnixRpcClient};
pub use doctor::{
    resolve_installs_path, run_doctor, DoctorContext, DEFAULT_GPU_PROBE_TIMEOUT,
    ENV_AIRA_INSTALLS_PATH,
};
pub use embed::{
    l2_normalize, run_embed, EmbedChunk, EmbedChunkSource, SqliteEmbedSource,
    DEFAULT_EMBED_BATCH_SIZE, INTER_BATCH_SLEEP_MS, MAX_EMBED_BATCH_SIZE, MIN_EMBED_BATCH_SIZE,
};
use intel_store::DeadlineScope;
pub use intel_store::WorktreeScope;
pub use metrics::{
    append_metrics_record, build_metrics_record, is_metrics_disabled, is_metrics_disabled_for_env,
    is_test_harness_binary, resolve_metrics_path, resolve_metrics_path_with_gate,
    summarize_metrics, MetricsRecord, DEFAULT_METRICS_SINCE_HOURS, ENV_AIRA_INTEL_METRICS_DISABLE,
    ENV_AIRA_INTEL_METRICS_PATH, MAX_METRICS_FILE_BYTES,
};
pub use pool::{default_fast_workers, default_fast_workers_for, PoolError, WorkerPool};
pub use socket::{bind_unix_socket, install_signal_handlers, ServerHandle, SocketGuard};

pub const DEFAULT_FAST_WORKERS: usize = 4;
pub const DEFAULT_SYNC_WORKERS: usize = 4;
pub const DEFAULT_EMBED_WORKERS: usize = 2;
/// The clients' 300 s timeout less the 240 s bound on one request's checkers and a margin.
const DIFF_DIAGNOSTICS_MAX_QUEUE: Duration = Duration::from_secs(45);
/// The time limit of a read whose client did not send one.
const DEFAULT_READ_TIMEOUT: Duration = Duration::from_secs(15);
/// No read holds a worker for longer, whatever its client asks for.
const MAX_READ_TIMEOUT: Duration = Duration::from_secs(60);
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
    pub metrics_path: Option<PathBuf>,
    pub installs_path: Option<PathBuf>,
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
            metrics_path: None,
            installs_path: None,
        }
    }
}

impl Default for ServerConfig {
    fn default() -> Self {
        let socket_path = resolve_socket_path().unwrap_or_else(|| PathBuf::from("aira-intel.sock"));
        Self::new(socket_path)
    }
}

/// Concurrent NDJSON-RPC v1 server with isolated fast-path, GPU-scout, and
/// background `sync` / `embed` worker pools.
pub struct IntelServer {
    config: ServerConfig,
    started_at: Instant,
    backend: Arc<dyn ToolBackend>,
    fast_pool: WorkerPool,
    scout_pool: WorkerPool,
    sync_pool: WorkerPool,
    embed_pool: WorkerPool,
}

impl std::fmt::Debug for IntelServer {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("IntelServer")
            .field("config", &self.config)
            .field("fast_pool", &self.fast_pool)
            .field("scout_pool", &self.scout_pool)
            .field("sync_pool", &self.sync_pool)
            .field("embed_pool", &self.embed_pool)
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
        let sync_pool = WorkerPool::new("sync", DEFAULT_SYNC_WORKERS);
        let embed_pool = WorkerPool::new("embed", DEFAULT_EMBED_WORKERS);
        Self {
            config,
            started_at: Instant::now(),
            backend,
            fast_pool,
            scout_pool,
            sync_pool,
            embed_pool,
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
        self.sync_pool.shutdown();
        self.embed_pool.shutdown();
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
        let resp = if let Some(err_resp) = self.validate_envelope(req, start) {
            err_resp
        } else {
            match req.tool {
                ToolName::Ping => self.handle_ping(req, start),
                ToolName::Health => self.handle_health(req, start),
                ToolName::Metrics => self.handle_metrics(req, start),
                ToolName::Doctor => self.handle_doctor(req, start),
                _ => Self::execute_tool(Arc::clone(&self.backend), req, start),
            }
        };
        self.record_metrics(req, &resp);
        resp
    }

    /// Pool-isolated dispatch used by the Unix socket daemon:
    /// - `Ping` / `Health`: immediate inline execution (never queued).
    /// - Fast deterministic read tools (`AiraInspect`, `AiraDocs`, `AiraImpact` except
    ///   `diff_diagnostics`, `AiraDiagnose`, `Metrics`, `Doctor`): executed on `fast_pool`.
    /// - Long background index writes (`Sync`, `Index`) and `AiraImpact`
    ///   `diff_diagnostics`: executed on `sync_pool` (never occupying `fast_pool`).
    /// - Long embedding runs (`Embed`): executed on `embed_pool` (never occupying
    ///   `fast_pool` or `scout_pool`).
    /// - GPU `AiraScout`: executed on `scout_pool` bounded by `scout_timeout_ms`.
    pub fn dispatch_routed(&self, req: &RpcRequest) -> RpcResponse {
        let start = Instant::now();
        let resp = if let Some(err_resp) = self.validate_envelope(req, start) {
            err_resp
        } else {
            match req.tool {
                ToolName::Ping => self.handle_ping(req, start),
                ToolName::Health => self.handle_health(req, start),
                ToolName::Metrics => {
                    let metrics_path = self.effective_metrics_path();
                    let suppressed = self.is_metrics_suppressed();
                    let req_owned = req.clone();
                    self.run_read(req, start, move || {
                        Self::execute_metrics(
                            metrics_path.as_deref(),
                            suppressed,
                            &req_owned,
                            start,
                        )
                    })
                }
                ToolName::Doctor => {
                    let ctx = self.doctor_context();
                    let backend = Arc::clone(&self.backend);
                    let req_owned = req.clone();
                    self.run_read(req, start, move || {
                        Self::execute_doctor(&ctx, backend.as_ref(), &req_owned, start)
                    })
                }
                _ if runs_on_sync_pool(req) => {
                    let backend = Arc::clone(&self.backend);
                    let req_owned = req.clone();
                    let label = req.tool.as_str();
                    match self.sync_pool.execute(None, move || {
                        Self::execute_on_sync_pool(backend, &req_owned, start)
                    }) {
                        Ok(resp) => resp,
                        Err(e) => pool_error_response(&req.request_id, label, e, start),
                    }
                }
                ToolName::AiraScout => {
                    let backend = Arc::clone(&self.backend);
                    let req_owned = req.clone();
                    let timeout = Duration::from_millis(self.config.scout_timeout_ms.max(1));
                    match self.scout_pool.execute(Some(timeout), move || {
                        Self::execute_tool(backend, &req_owned, start)
                    }) {
                        Ok(resp) => resp,
                        Err(e) => pool_error_response(&req.request_id, "aira_scout", e, start),
                    }
                }
                ToolName::Embed => {
                    let backend = Arc::clone(&self.backend);
                    let req_owned = req.clone();
                    match self
                        .embed_pool
                        .execute(None, move || Self::execute_tool(backend, &req_owned, start))
                    {
                        Ok(resp) => resp,
                        Err(e) => pool_error_response(&req.request_id, "embed", e, start),
                    }
                }
                _ => {
                    let backend = Arc::clone(&self.backend);
                    let req_owned = req.clone();
                    self.run_read(req, start, move || {
                        Self::execute_tool(backend, &req_owned, start)
                    })
                }
            }
        };
        self.record_metrics(req, &resp);
        resp
    }

    /// Runs one read on `fast_pool` within the time its client waits. A read that got no worker
    /// in that time is dropped, one that is running stops at its next index lookup, and the
    /// client gets an answer before it gives up. covers: AIRA-429
    fn run_read(
        &self,
        req: &RpcRequest,
        start: Instant,
        read: impl FnOnce() -> RpcResponse + Send + 'static,
    ) -> RpcResponse {
        let limits = ReadLimits::of(req.timeout_ms);
        let label = req.tool.as_str();
        if limits.work.is_zero() {
            let mut resp = RpcResponse::unevaluated(
                &req.request_id,
                codes::U_INTEL_TIMEOUT,
                format!(
                    "{label} was not started: its time limit must be more than {} ms, which are kept for the reply",
                    (MIN_REPLY_SLACK * 2).as_millis()
                ),
                None,
                elapsed_ms(start),
            );
            resp.queue_ms = Some(0);
            return resp;
        }
        let work_by = start + limits.work;
        let started = Arc::new(OnceLock::new());
        let started_in_worker = Arc::clone(&started);
        let request_id = req.request_id.clone();
        let wait = limits.reply.saturating_sub(start.elapsed());
        let ran = self.fast_pool.execute(Some(wait), move || {
            if Instant::now() >= work_by {
                return read_not_started(&request_id, label, start);
            }
            let _ = started_in_worker.set(elapsed_ms(start));
            let deadline = DeadlineScope::enter(work_by);
            let mut resp = read();
            if deadline.missed() {
                mark_deadline_passed(&mut resp, limits.work);
            }
            resp
        });
        let queue_ms = started.get().copied();
        let mut resp = match ran {
            Ok(resp) => resp,
            Err(PoolError::Timeout(_)) if queue_ms.is_none() => {
                read_not_started(&req.request_id, label, start)
            }
            Err(e) => pool_error_response(&req.request_id, label, e, start),
        };
        resp.queue_ms = Some(queue_ms.unwrap_or(resp.elapsed_ms));
        resp
    }

    fn effective_metrics_path(&self) -> Option<PathBuf> {
        if metrics::is_metrics_disabled() {
            return None;
        }
        self.config
            .metrics_path
            .clone()
            .or_else(metrics::resolve_metrics_path)
    }

    fn is_metrics_suppressed(&self) -> bool {
        metrics::is_metrics_disabled()
            || (self.config.metrics_path.is_none() && metrics::is_test_harness_binary())
    }

    fn record_metrics(&self, req: &RpcRequest, resp: &RpcResponse) {
        if let Some(path) = self.effective_metrics_path() {
            let rec = metrics::build_metrics_record(req, resp);
            metrics::append_metrics_record(&path, &rec);
        }
    }

    fn doctor_context(&self) -> DoctorContext {
        DoctorContext {
            daemon_pid: std::process::id(),
            version: env!("CARGO_PKG_VERSION").to_string(),
            socket_path: self.config.socket_path.clone(),
            fast_workers: self.fast_pool.size(),
            gpu_slots_total: self.scout_pool.size(),
            gpu_slots_in_use: self.scout_pool.in_use(),
            installs_path: self.config.installs_path.clone(),
            gpu_probe_timeout: DEFAULT_GPU_PROBE_TIMEOUT,
        }
    }

    fn handle_metrics(&self, req: &RpcRequest, start: Instant) -> RpcResponse {
        let path = self.effective_metrics_path();
        let suppressed = self.is_metrics_suppressed();
        Self::execute_metrics(path.as_deref(), suppressed, req, start)
    }

    fn handle_doctor(&self, req: &RpcRequest, start: Instant) -> RpcResponse {
        let ctx = self.doctor_context();
        Self::execute_doctor(&ctx, self.backend.as_ref(), req, start)
    }

    fn execute_metrics(
        metrics_path: Option<&std::path::Path>,
        suppressed: bool,
        req: &RpcRequest,
        start: Instant,
    ) -> RpcResponse {
        let params = match serde_json::from_value::<MetricsParams>(req.params.clone()) {
            Ok(p) => p,
            Err(e) => return bad_params_response(&req.request_id, "metrics", e, start),
        };
        let Some(path) = metrics_path else {
            if suppressed {
                let empty = intel_proto::MetricsResult {
                    since_hours: params
                        .since_hours
                        .unwrap_or(metrics::DEFAULT_METRICS_SINCE_HOURS),
                    total_calls: 0,
                    by_tool: Vec::new(),
                    log_path: String::new(),
                };
                let data = serde_json::to_value(empty).expect("serialize empty MetricsResult");
                return RpcResponse::ok(
                    &req.request_id,
                    None,
                    data,
                    false,
                    start.elapsed().as_millis() as u64,
                );
            }
            return RpcResponse::unevaluated(
                &req.request_id,
                codes::U_INTEL_UNAVAILABLE,
                "could not resolve intel-metrics.jsonl path (XDG_STATE_HOME/HOME unset)",
                None,
                start.elapsed().as_millis() as u64,
            );
        };
        let summary = metrics::summarize_metrics(path, params.since_hours, None);
        let data = serde_json::to_value(summary).expect("serialize MetricsResult");
        RpcResponse::ok(
            &req.request_id,
            None,
            data,
            false,
            start.elapsed().as_millis() as u64,
        )
    }

    fn execute_doctor(
        ctx: &DoctorContext,
        backend: &dyn ToolBackend,
        req: &RpcRequest,
        start: Instant,
    ) -> RpcResponse {
        if let Err(e) = serde_json::from_value::<DoctorParams>(req.params.clone()) {
            return bad_params_response(&req.request_id, "doctor", e, start);
        }
        let scope = if !req.repo_common_dir.trim().is_empty() && !req.worktree_dir.trim().is_empty()
        {
            Some(WorktreeScope::new(
                req.repo_common_dir.clone(),
                req.worktree_dir.clone(),
            ))
        } else {
            None
        };
        let index_state = scope.as_ref().and_then(|s| backend.index_state(s).ok());
        let result = doctor::run_doctor(ctx, backend, scope.as_ref());
        let data = serde_json::to_value(result).expect("serialize DoctorResult");
        RpcResponse::ok(
            &req.request_id,
            index_state,
            data,
            false,
            start.elapsed().as_millis() as u64,
        )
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
                None,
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
                    None,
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
                None,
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
            None,
            data,
            false,
            start.elapsed().as_millis() as u64,
        )
    }

    fn handle_health(&self, req: &RpcRequest, start: Instant) -> RpcResponse {
        let index_state = if !req.repo_common_dir.trim().is_empty()
            && !req.worktree_dir.trim().is_empty()
        {
            let scope = WorktreeScope::new(req.repo_common_dir.clone(), req.worktree_dir.clone());
            self.backend.index_state(&scope).ok()
        } else {
            None
        };
        let data = serde_json::to_value(HealthData {
            version: env!("CARGO_PKG_VERSION").to_string(),
            pid: std::process::id(),
            uptime_ms: self.started_at.elapsed().as_millis() as u64,
            socket_path: self.config.socket_path.display().to_string(),
            gpu_configured: self.backend.gpu_configured(),
            gpu_slots_total: self.scout_pool.size(),
            gpu_slots_in_use: self.scout_pool.in_use(),
            read_workers: self.fast_pool.size(),
            read_workers_busy: self.fast_pool.in_use(),
            read_queue: self.fast_pool.queued(),
        })
        .expect("serialize HealthData");
        RpcResponse::ok(
            &req.request_id,
            index_state,
            data,
            false,
            start.elapsed().as_millis() as u64,
        )
    }

    /// A `diff_diagnostics` request that waited too long for a worker would outlive its
    /// client, so it launches no checkers. `start` is its arrival. covers: AIRA-423
    fn execute_on_sync_pool(
        backend: Arc<dyn ToolBackend>,
        req: &RpcRequest,
        start: Instant,
    ) -> RpcResponse {
        if req.tool == ToolName::AiraImpact && start.elapsed() > DIFF_DIAGNOSTICS_MAX_QUEUE {
            return RpcResponse::unevaluated(
                &req.request_id,
                codes::U_INTEL_TIMEOUT,
                "diff_diagnostics waited too long for a free worker; no checker was started",
                None,
                start.elapsed().as_millis() as u64,
            );
        }
        Self::execute_tool(backend, req, start)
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
                                None,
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
                                None,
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
            ToolName::Embed => match serde_json::from_value::<EmbedParams>(req.params.clone()) {
                Ok(params) => value_output_to_response(
                    &req.request_id,
                    serialize_output(backend.embed(&scope, &params), serde_json::to_value),
                    start,
                ),
                Err(e) => bad_params_response(&req.request_id, "embed", e, start),
            },
            ToolName::Ping | ToolName::Health | ToolName::Metrics | ToolName::Doctor => {
                RpcResponse::error(
                    &req.request_id,
                    codes::E_INTEL_INTERNAL,
                    "unreachable server-handled tool in execute_tool",
                    None,
                    start.elapsed().as_millis() as u64,
                )
            }
        }
    }
}

/// The least time kept between the end of the work, the reply, and the client's own limit.
const MIN_REPLY_SLACK: Duration = Duration::from_millis(150);

/// How long a read may take, counted from its arrival.
#[derive(Clone, Copy)]
struct ReadLimits {
    /// Lookups end here; what is left of the time builds the reply.
    work: Duration,
    /// The client has some answer by now.
    reply: Duration,
}

impl ReadLimits {
    fn of(client_timeout_ms: Option<u64>) -> Self {
        let client = client_timeout_ms
            .map_or(DEFAULT_READ_TIMEOUT, Duration::from_millis)
            .min(MAX_READ_TIMEOUT);
        let margin = (client / 5).min(Duration::from_secs(3));
        // Building a reply takes about as long whatever the limit is.
        let slack = (margin / 3).max(MIN_REPLY_SLACK);
        Self {
            work: client.saturating_sub(margin.max(slack * 2)),
            reply: client.saturating_sub(slack),
        }
    }
}

fn elapsed_ms(start: Instant) -> u64 {
    start.elapsed().as_millis() as u64
}

fn read_not_started(request_id: &str, label: &str, start: Instant) -> RpcResponse {
    let waited = elapsed_ms(start);
    RpcResponse::unevaluated(
        request_id,
        codes::U_INTEL_TIMEOUT,
        format!("{label} waited {waited} ms for a free read worker and was not started"),
        None,
        waited,
    )
}

/// `resp` was built after index lookups were refused, so it can lack results, and a "not found"
/// in it is not established.
fn mark_deadline_passed(resp: &mut RpcResponse, limit: Duration) {
    let limit = limit.as_millis();
    match resp.status {
        ResponseStatus::Ok | ResponseStatus::PartialFactsOnly => {
            let note = format!(
                "the read stopped at its deadline of {limit} ms, so results can be missing"
            );
            resp.status = ResponseStatus::PartialFactsOnly;
            resp.code = Some(codes::W_INTEL_PARTIAL_FACTS.to_string());
            resp.message = Some(match resp.message.take() {
                Some(message) => format!("{note}; {message}"),
                None => note,
            });
            resp.truncated = true;
        }
        ResponseStatus::Error => {
            resp.status = ResponseStatus::Unevaluated;
            resp.code = Some(codes::U_INTEL_TIMEOUT.to_string());
            resp.message = Some(format!(
                "the read stopped at its deadline of {limit} ms before it established an answer"
            ));
        }
        ResponseStatus::Unevaluated => {}
    }
}

/// `diff_diagnostics` can wait minutes for `aira confine` to admit its checkers, so it must
/// not hold a fast-pool worker. covers: AIRA-423
fn runs_on_sync_pool(req: &RpcRequest) -> bool {
    match req.tool {
        ToolName::Sync | ToolName::Index => true,
        ToolName::AiraImpact => {
            req.params.get("operation").and_then(Value::as_str) == Some("diff_diagnostics")
        }
        _ => false,
    }
}

fn pool_error_response(
    request_id: &str,
    label: &str,
    err: PoolError,
    start: Instant,
) -> RpcResponse {
    let elapsed_ms = start.elapsed().as_millis() as u64;
    match err {
        PoolError::Timeout(ms) => RpcResponse::unevaluated(
            request_id,
            codes::U_INTEL_TIMEOUT,
            format!("{label} exceeded timeout of {ms} ms"),
            None,
            elapsed_ms,
        ),
        PoolError::Closed => RpcResponse::unevaluated(
            request_id,
            codes::U_INTEL_UNAVAILABLE,
            "server is shutting down",
            None,
            elapsed_ms,
        ),
        PoolError::Panicked(msg) => RpcResponse::error(
            request_id,
            codes::E_INTEL_INTERNAL,
            format!("{label} worker panicked: {msg}"),
            None,
            elapsed_ms,
        ),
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
        None,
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
                Some(out.index_state),
                out.data,
                out.truncated,
                elapsed_ms,
            ),
            ResponseStatus::PartialFactsOnly => RpcResponse::partial_facts(
                request_id,
                out.message
                    .unwrap_or_else(|| "returned verified deterministic facts only".to_string()),
                Some(out.index_state),
                out.data,
                out.truncated,
                elapsed_ms,
            ),
            ResponseStatus::Unevaluated => {
                let mut resp = RpcResponse::unevaluated(
                    request_id,
                    out.code
                        .unwrap_or_else(|| codes::U_INTEL_UNEVALUATED.to_string()),
                    out.message
                        .unwrap_or_else(|| "result could not be established".to_string()),
                    Some(out.index_state),
                    elapsed_ms,
                );
                if !out.data.is_null() {
                    resp.data = Some(out.data);
                    resp.truncated = out.truncated;
                }
                resp
            }
            ResponseStatus::Error => RpcResponse::error(
                request_id,
                out.code
                    .unwrap_or_else(|| codes::E_INTEL_INTERNAL.to_string()),
                out.message.unwrap_or_else(|| "backend error".to_string()),
                Some(out.index_state),
                elapsed_ms,
            ),
        },
        Err(err) => err.into_response(request_id, elapsed_ms),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    // verifies: AIRA-429
    #[test]
    fn a_reply_built_past_the_deadline_is_partial_and_its_refusals_are_not_established() {
        let limit = Duration::from_secs(12);
        let data = serde_json::json!({});
        let mut full = RpcResponse::ok("r", None, data, false, 1);
        mark_deadline_passed(&mut full, limit);
        assert_eq!(full.status, ResponseStatus::PartialFactsOnly);
        assert!(full.ok && full.truncated);
        assert!(full.message.unwrap().contains("12000 ms"));

        let mut absent = RpcResponse::error("r", codes::E_NOT_FOUND, "no such symbol", None, 1);
        mark_deadline_passed(&mut absent, limit);
        assert_eq!(absent.status, ResponseStatus::Unevaluated);
        assert_eq!(absent.code.as_deref(), Some(codes::U_INTEL_TIMEOUT));
        assert!(!absent.message.unwrap().contains("no such symbol"));
    }

    // verifies: AIRA-429
    #[test]
    fn read_limits_leave_time_to_answer_and_are_bounded() {
        let ms = |t| {
            let limits = ReadLimits::of(t);
            (limits.work.as_millis(), limits.reply.as_millis())
        };
        assert_eq!(ms(None), (12_000, 14_000));
        assert_eq!(ms(Some(1_500)), (1_200, 1_350));
        assert_eq!(ms(Some(500)), (200, 350));
        assert_eq!(ms(Some(100)), (0, 0));
        assert_eq!(ms(Some(3_600_000)), (57_000, 59_000));
        assert_eq!(ms(Some(0)), (0, 0));
    }

    // verifies: AIRA-423
    #[test]
    fn diff_diagnostics_that_waited_too_long_for_a_worker_starts_no_checkers() {
        let tmp = tempfile::tempdir().expect("tempdir");
        let backend = LiveBackend::with_cache_dir(tmp.path().join("cache"));
        let backend: Arc<dyn ToolBackend> = Arc::new(backend);
        let run = |operation: &str, waited: Duration| {
            let dir = tmp.path().to_string_lossy();
            let req = RpcRequest::new(
                "r1",
                format!("{dir}/.git"),
                dir,
                ToolName::AiraImpact,
                serde_json::json!({ "operation": operation }),
            );
            let start = Instant::now().checked_sub(waited).expect("uptime");
            let resp = IntelServer::execute_on_sync_pool(Arc::clone(&backend), &req, start);
            serde_json::to_string(&resp).expect("json")
        };
        let late = run(
            "diff_diagnostics",
            DIFF_DIAGNOSTICS_MAX_QUEUE + Duration::from_secs(1),
        );
        assert!(late.contains("no checker was started"), "{late}");
        assert!(late.contains(codes::U_INTEL_TIMEOUT), "{late}");
        let prompt = run("diff_diagnostics", Duration::ZERO);
        assert!(!prompt.contains("no checker was started"), "{prompt}");
    }
}
