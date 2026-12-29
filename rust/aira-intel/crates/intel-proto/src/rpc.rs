//! Unix socket NDJSON-RPC v1 wire envelopes and daemon lifecycle payloads.

use std::env;
use std::path::PathBuf;

use serde::{Deserialize, Serialize};
use serde_json::Value;

pub const PROTOCOL_VERSION: u32 = 1;
pub const MAX_FRAME_BYTES: usize = 16 * 1024 * 1024;
pub const ENV_AIRA_INTEL_SOCKET: &str = "AIRA_INTEL_SOCKET";

/// Resolves the `aira-intel` Unix socket path following protocol v1 precedence:
/// 1. `$AIRA_INTEL_SOCKET`
/// 2. `$XDG_RUNTIME_DIR/aira/intel.sock`
/// 3. `$XDG_STATE_HOME/aira/intel.sock`
/// 4. `$HOME/.local/state/aira/intel.sock`
pub fn resolve_socket_path() -> Option<PathBuf> {
    resolve_socket_path_from(
        env::var(ENV_AIRA_INTEL_SOCKET).ok().as_deref(),
        env::var("XDG_RUNTIME_DIR").ok().as_deref(),
        env::var("XDG_STATE_HOME").ok().as_deref(),
        env::var("HOME").ok().as_deref(),
    )
}

/// Pure precedence helper for [`resolve_socket_path`] (testable without mutating env).
pub fn resolve_socket_path_from(
    explicit: Option<&str>,
    xdg_runtime_dir: Option<&str>,
    xdg_state_home: Option<&str>,
    home: Option<&str>,
) -> Option<PathBuf> {
    if let Some(val) = explicit.map(str::trim).filter(|s| !s.is_empty()) {
        return Some(PathBuf::from(val));
    }
    if let Some(val) = xdg_runtime_dir.map(str::trim).filter(|s| !s.is_empty()) {
        return Some(PathBuf::from(val).join("aira").join("intel.sock"));
    }
    if let Some(val) = xdg_state_home.map(str::trim).filter(|s| !s.is_empty()) {
        return Some(PathBuf::from(val).join("aira").join("intel.sock"));
    }
    if let Some(val) = home.map(str::trim).filter(|s| !s.is_empty()) {
        return Some(
            PathBuf::from(val)
                .join(".local")
                .join("state")
                .join("aira")
                .join("intel.sock"),
        );
    }
    None
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ToolName {
    AiraInspect,
    AiraDocs,
    AiraImpact,
    AiraDiagnose,
    AiraScout,
    Health,
    Ping,
    Sync,
    Index,
    Embed,
    Metrics,
    Doctor,
}

impl ToolName {
    pub fn as_str(&self) -> &'static str {
        match self {
            Self::AiraInspect => "aira_inspect",
            Self::AiraDocs => "aira_docs",
            Self::AiraImpact => "aira_impact",
            Self::AiraDiagnose => "aira_diagnose",
            Self::AiraScout => "aira_scout",
            Self::Health => "health",
            Self::Ping => "ping",
            Self::Sync => "sync",
            Self::Index => "index",
            Self::Embed => "embed",
            Self::Metrics => "metrics",
            Self::Doctor => "doctor",
        }
    }

    /// Returns true if the tool requires `repo_common_dir` and `worktree_dir`.
    pub fn requires_repo_scope(&self) -> bool {
        !matches!(
            self,
            Self::Health | Self::Ping | Self::Metrics | Self::Doctor
        )
    }
}

fn default_params() -> Value {
    Value::Object(serde_json::Map::new())
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct RpcRequest {
    pub protocol_version: u32,
    pub request_id: String,
    #[serde(default)]
    pub repo_common_dir: String,
    #[serde(default)]
    pub worktree_dir: String,
    pub tool: ToolName,
    #[serde(default = "default_params")]
    pub params: Value,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub budget_tokens: Option<u32>,
    /// How long the client waits for the reply, from when it sent the request.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timeout_ms: Option<u64>,
}

impl RpcRequest {
    pub fn new(
        request_id: impl Into<String>,
        repo_common_dir: impl Into<String>,
        worktree_dir: impl Into<String>,
        tool: ToolName,
        params: Value,
    ) -> Self {
        Self {
            protocol_version: PROTOCOL_VERSION,
            request_id: request_id.into(),
            repo_common_dir: repo_common_dir.into(),
            worktree_dir: worktree_dir.into(),
            tool,
            params,
            budget_tokens: None,
            timeout_ms: None,
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ResponseStatus {
    Ok,
    PartialFactsOnly,
    Unevaluated,
    Error,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum IndexStatus {
    Ready,
    Building,
    Missing,
    Error,
}

fn is_false(b: &bool) -> bool {
    !*b
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct IndexState {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base_sha: Option<String>,
    #[serde(default)]
    pub overlay_files: usize,
    #[serde(default)]
    pub complete: bool,
    pub status: IndexStatus,
    /// `true` while a background sync is refreshing the shared base index
    /// while readers continue serving the last complete WAL snapshot.
    #[serde(default, skip_serializing_if = "is_false")]
    pub syncing: bool,
    /// Most recent background sync failure diagnostic, if any, preserved
    /// without clobbering `status: "ready"` on an existing complete snapshot.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_sync_error: Option<String>,
}

impl IndexState {
    pub fn ready(base_sha: impl Into<String>, overlay_files: usize) -> Self {
        Self {
            base_sha: Some(base_sha.into()),
            overlay_files,
            complete: true,
            status: IndexStatus::Ready,
            syncing: false,
            last_sync_error: None,
        }
    }

    pub fn building(base_sha: Option<String>) -> Self {
        Self {
            base_sha,
            overlay_files: 0,
            complete: false,
            status: IndexStatus::Building,
            syncing: true,
            last_sync_error: None,
        }
    }

    pub fn missing() -> Self {
        Self {
            base_sha: None,
            overlay_files: 0,
            complete: false,
            status: IndexStatus::Missing,
            syncing: false,
            last_sync_error: None,
        }
    }

    pub fn error() -> Self {
        Self {
            base_sha: None,
            overlay_files: 0,
            complete: false,
            status: IndexStatus::Error,
            syncing: false,
            last_sync_error: None,
        }
    }
}

impl Default for IndexState {
    fn default() -> Self {
        Self::missing()
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct RpcResponse {
    pub protocol_version: u32,
    pub request_id: String,
    pub ok: bool,
    pub status: ResponseStatus,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub code: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub message: Option<String>,
    /// Absent when this reply did not look at the index.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub index_state: Option<IndexState>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub data: Option<Value>,
    #[serde(default)]
    pub truncated: bool,
    #[serde(default)]
    pub elapsed_ms: u64,
    /// The part of `elapsed_ms` that a read waited for a free worker.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub queue_ms: Option<u64>,
}

impl RpcResponse {
    pub fn ok(
        request_id: impl Into<String>,
        index_state: Option<IndexState>,
        data: Value,
        truncated: bool,
        elapsed_ms: u64,
    ) -> Self {
        Self {
            protocol_version: PROTOCOL_VERSION,
            request_id: request_id.into(),
            ok: true,
            status: ResponseStatus::Ok,
            code: None,
            message: None,
            index_state,
            data: Some(data),
            truncated,
            elapsed_ms,
            queue_ms: None,
        }
    }

    pub fn partial_facts(
        request_id: impl Into<String>,
        message: impl Into<String>,
        index_state: Option<IndexState>,
        data: Value,
        truncated: bool,
        elapsed_ms: u64,
    ) -> Self {
        Self {
            protocol_version: PROTOCOL_VERSION,
            request_id: request_id.into(),
            ok: true,
            status: ResponseStatus::PartialFactsOnly,
            code: Some(crate::codes::W_INTEL_PARTIAL_FACTS.to_string()),
            message: Some(message.into()),
            index_state,
            data: Some(data),
            truncated,
            elapsed_ms,
            queue_ms: None,
        }
    }

    pub fn unevaluated(
        request_id: impl Into<String>,
        code: impl Into<String>,
        message: impl Into<String>,
        index_state: Option<IndexState>,
        elapsed_ms: u64,
    ) -> Self {
        Self {
            protocol_version: PROTOCOL_VERSION,
            request_id: request_id.into(),
            ok: false,
            status: ResponseStatus::Unevaluated,
            code: Some(code.into()),
            message: Some(message.into()),
            index_state,
            data: None,
            truncated: false,
            elapsed_ms,
            queue_ms: None,
        }
    }

    pub fn error(
        request_id: impl Into<String>,
        code: impl Into<String>,
        message: impl Into<String>,
        index_state: Option<IndexState>,
        elapsed_ms: u64,
    ) -> Self {
        Self {
            protocol_version: PROTOCOL_VERSION,
            request_id: request_id.into(),
            ok: false,
            status: ResponseStatus::Error,
            code: Some(code.into()),
            message: Some(message.into()),
            index_state,
            data: None,
            truncated: false,
            elapsed_ms,
            queue_ms: None,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct PingData {
    pub pong: bool,
    pub protocol_version: u32,
    pub version: String,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct HealthData {
    pub version: String,
    pub pid: u32,
    pub uptime_ms: u64,
    pub socket_path: String,
    pub gpu_configured: bool,
    pub gpu_slots_total: usize,
    pub gpu_slots_in_use: usize,
    /// Workers that serve reads, how many are busy, and how many reads wait for one.
    #[serde(default)]
    pub read_workers: usize,
    #[serde(default)]
    pub read_workers_busy: usize,
    #[serde(default)]
    pub read_queue: usize,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct SyncParams {
    #[serde(default)]
    pub force: bool,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct SyncData {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base_sha: Option<String>,
    pub files_indexed: usize,
    pub files_skipped: usize,
    pub symbols_indexed: usize,
    pub edges_indexed: usize,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct IndexParams {
    #[serde(default)]
    pub force: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scip_path: Option<String>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct IndexData {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base_sha: Option<String>,
    pub files_indexed: usize,
    pub files_skipped: usize,
    pub symbols_indexed: usize,
    pub edges_indexed: usize,
    #[serde(default)]
    pub scip_edges_ingested: usize,
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum EmbedScope {
    #[default]
    Docs,
    Code,
    All,
}

impl EmbedScope {
    pub fn as_str(&self) -> &'static str {
        match self {
            Self::Docs => "docs",
            Self::Code => "code",
            Self::All => "all",
        }
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct EmbedParams {
    #[serde(default)]
    pub scope: EmbedScope,
    #[serde(default)]
    pub force: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub batch_size: Option<usize>,
    /// Optional cap on chunks embedded in a single polite pass (resumable incrementally).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_chunks: Option<usize>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct EmbedResult {
    pub scope: EmbedScope,
    pub model: String,
    pub chunks_embedded: usize,
    pub chunks_skipped: usize,
    pub chunks_deleted: usize,
    pub total_embeddings: usize,
    pub elapsed_ms: u64,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct MetricsParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub since_hours: Option<u64>,
}

#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct MetricsToolSummary {
    pub tool: String,
    pub calls: u64,
    pub ok: u64,
    pub partial: u64,
    pub unevaluated: u64,
    pub error: u64,
    pub p50_ms: u64,
    pub p95_ms: u64,
    pub mean_tokens: f64,
}

#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct MetricsResult {
    pub since_hours: u64,
    pub total_calls: u64,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub by_tool: Vec<MetricsToolSummary>,
    pub log_path: String,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct DoctorParams {}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct DoctorCheck {
    pub name: String,
    pub status: String,
    pub detail: String,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct DoctorResult {
    pub daemon_pid: u32,
    pub version: String,
    pub socket_path: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub checks: Vec<DoctorCheck>,
}
