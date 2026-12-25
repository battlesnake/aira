//! Deterministic failure-log diagnoser (`aira_diagnose`, Wave 1 `ws4`).
//!
//! Public entrypoint for `intel-server`: [`handle_diagnose`].

pub mod diagnose;
pub mod parsers;
pub mod plugin;
pub mod source;

use intel_proto::{codes, DiagnoseParams, DiagnoseResult, IntelConfig, ResponseStatus};
use intel_store::{IndexStore, StoreError, WorktreeScope};
use serde::{Deserialize, Serialize};
use thiserror::Error;

pub use crate::diagnose::{
    cluster_failures, diagnose_with_options, fetch_worktree_slice, redact_log_secrets,
    redact_log_secrets_str, DiagnoseOptions,
};
pub use crate::parsers::{parse_log_content, ParsedLog, RawFailure};
pub use crate::plugin::run_log_parser_plugin;
pub use crate::source::{
    default_confine_detach_dir, is_denied_secret_path, read_log_bounded, resolve_source,
    strip_ansi, JobLogResolver, LoadedLogFile, ResolvedSource, SystemJobLogResolver,
    DEFAULT_HEAD_BYTES, DEFAULT_MAX_LOG_BYTES, DEFAULT_TAIL_BYTES,
};

#[derive(Debug, Error)]
pub enum LogError {
    #[error("invalid argument: {0}")]
    InvalidArgument(String),
    #[error("log not found: {0}")]
    NotFound(String),
    #[error("plugin error: {0}")]
    Plugin(String),
    #[error("store error: {0}")]
    Store(#[from] StoreError),
    #[error("I/O error: {0}")]
    Io(#[from] std::io::Error),
    #[error("not implemented: {0}")]
    Unimplemented(&'static str),
}

impl LogError {
    /// Maps this error to its stable AIRA protocol v1 error code (`intel_proto::codes`).
    pub fn code(&self) -> &'static str {
        match self {
            Self::InvalidArgument(_) => codes::E_ARGUMENT_INVALID,
            Self::NotFound(_) => codes::E_NOT_FOUND,
            Self::Plugin(_) => codes::E_INTEL_PLUGIN_FAILED,
            Self::Store(_) | Self::Io(_) | Self::Unimplemented(_) => codes::E_INTEL_INTERNAL,
        }
    }
}

fn default_response_status() -> ResponseStatus {
    ResponseStatus::Ok
}

/// Complete `aira_diagnose` response carrying the protocol [`DiagnoseResult`] payload
/// alongside the envelope-level `truncated` flag and honest tri-state `status`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DiagnoseResponse {
    pub result: DiagnoseResult,
    pub truncated: bool,
    #[serde(default = "default_response_status")]
    pub status: ResponseStatus,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub code: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub message: Option<String>,
}

/// Clean public entrypoint for `aira_diagnose` consumed by `intel-server`.
pub fn handle_diagnose(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    config: &IntelConfig,
    params: DiagnoseParams,
) -> Result<DiagnoseResponse, LogError> {
    let resolver = SystemJobLogResolver::default();
    diagnose_with_options(
        store,
        scope,
        config,
        &params,
        &resolver,
        DiagnoseOptions::default(),
    )
}

/// Trait surface retained for dependency injection across server/tests.
pub trait LogDiagnoser: Send + Sync {
    fn diagnose(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        params: &DiagnoseParams,
    ) -> Result<DiagnoseResult, LogError>;
}

/// Real [`LogDiagnoser`] implementation backed by [`diagnose_with_options`].
#[derive(Debug, Clone, Default)]
pub struct DefaultDiagnoser {
    pub config: IntelConfig,
    pub options: DiagnoseOptions,
}

impl DefaultDiagnoser {
    pub fn new(config: IntelConfig) -> Self {
        Self {
            config,
            options: DiagnoseOptions::default(),
        }
    }

    pub fn diagnose_response(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        params: &DiagnoseParams,
    ) -> Result<DiagnoseResponse, LogError> {
        let resolver = SystemJobLogResolver::default();
        diagnose_with_options(store, scope, &self.config, params, &resolver, self.options)
    }
}

impl LogDiagnoser for DefaultDiagnoser {
    fn diagnose(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        params: &DiagnoseParams,
    ) -> Result<DiagnoseResult, LogError> {
        self.diagnose_response(store, scope, params)
            .map(|resp| resp.result)
    }
}

/// Wave 0 placeholder kept so existing `intel-server` wiring continues compiling unchanged.
#[derive(Debug, Default)]
pub struct StubDiagnoser;

impl LogDiagnoser for StubDiagnoser {
    fn diagnose(
        &self,
        _store: &dyn IndexStore,
        _scope: &WorktreeScope,
        _params: &DiagnoseParams,
    ) -> Result<DiagnoseResult, LogError> {
        Err(LogError::Unimplemented("aira_diagnose"))
    }
}
