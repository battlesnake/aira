//! Deterministic intelligence tools (`aira_inspect`, `aira_docs`, `aira_impact`)
//! and generic JSON-stdio repo plugin runner (`PluginRunner`).

mod doc_comments;
pub mod docs;
mod find;
pub mod impact;
pub mod inspect;
mod outline;
pub mod plugin_runner;
mod resolve;
mod util;

use intel_proto::{
    codes, DocsParams, DocsResult, ImpactParams, ImpactResult, IndexState, InspectParams,
    InspectResult, ResponseStatus,
};
use intel_store::{IndexStore, StoreError, WorktreeScope};
use thiserror::Error;

pub use docs::handle_docs;
pub use impact::{handle_impact, handle_impact_with_state, parse_checker_json, CheckerBlobCache};
pub use inspect::{handle_inspect, handle_inspect_with_runner};
pub use plugin_runner::{PluginError, PluginKind, PluginRunResult, PluginRunner};
pub use util::{
    find_executable_in_path, is_denied_secret_path, resolve_worktree_path, should_confine_checker,
    strip_confine_stderr_lines, wrap_checker_argv_with_confine,
};

/// Structured output returned by deterministic tool handlers, carrying the
/// typed result alongside envelope metadata (`truncated`, `index_state`, `status`)
/// for `intel-server` RPC dispatch.
#[derive(Debug, Clone, PartialEq)]
pub struct ToolOutcome<T> {
    pub data: T,
    pub truncated: bool,
    pub index_state: IndexState,
    pub status: ResponseStatus,
    pub code: Option<&'static str>,
    pub message: Option<String>,
}

impl<T> ToolOutcome<T> {
    pub fn ok(data: T, truncated: bool, index_state: IndexState) -> Self {
        Self {
            data,
            truncated,
            index_state,
            status: ResponseStatus::Ok,
            code: None,
            message: None,
        }
    }

    pub fn partial_facts(
        data: T,
        truncated: bool,
        index_state: IndexState,
        message: impl Into<String>,
    ) -> Self {
        Self {
            data,
            truncated,
            index_state,
            status: ResponseStatus::PartialFactsOnly,
            code: Some(codes::W_INTEL_PARTIAL_FACTS),
            message: Some(message.into()),
        }
    }
}

#[derive(Debug, Error)]
pub enum ToolError {
    #[error("invalid argument: {0}")]
    InvalidArgument(String),
    #[error("not found: {0}")]
    NotFound(String),
    #[error("ambiguous: {0}")]
    Ambiguous(String),
    #[error("not a git project: {0}")]
    NotProject(String),
    #[error("invalid config: {0}")]
    ConfigInvalid(String),
    #[error("unevaluated ({code}): {message}")]
    Unevaluated {
        code: &'static str,
        message: String,
        index_state: IndexState,
    },
    #[error("store error: {0}")]
    Store(#[from] StoreError),
    #[error("plugin error: {0}")]
    Plugin(String),
    #[error("I/O error: {0}")]
    Io(#[from] std::io::Error),
    #[error("not implemented: {0}")]
    Unimplemented(&'static str),
}

impl From<PluginError> for ToolError {
    fn from(err: PluginError) -> Self {
        Self::Plugin(err.to_string())
    }
}

impl ToolError {
    /// Map this error to a frozen AIRA stable code from `intel_proto::codes`.
    pub fn aira_code(&self) -> &'static str {
        match self {
            Self::InvalidArgument(_) => codes::E_ARGUMENT_INVALID,
            Self::NotFound(_) => codes::E_NOT_FOUND,
            Self::Ambiguous(_) => codes::E_SELECTOR_AMBIGUOUS,
            Self::NotProject(_) => codes::E_NOT_PROJECT,
            Self::ConfigInvalid(_) => codes::E_CONFIG_INVALID,
            Self::Unevaluated { code, .. } => code,
            Self::Store(StoreError::IndexNotReady(_)) => codes::U_INTEL_UNEVALUATED,
            Self::Store(StoreError::NotFound(_)) => codes::E_NOT_FOUND,
            Self::Store(StoreError::DeadlineExceeded) => codes::U_INTEL_TIMEOUT,
            Self::Store(_) | Self::Io(_) | Self::Unimplemented(_) => codes::E_INTEL_INTERNAL,
            Self::Plugin(_) => codes::E_INTEL_PLUGIN_FAILED,
        }
    }

    /// Returns true if this error represents an honest `unevaluated` outcome
    /// (exit bucket 3) rather than a hard error.
    pub fn is_unevaluated(&self) -> bool {
        matches!(
            self,
            Self::Unevaluated { .. }
                | Self::Store(StoreError::IndexNotReady(_) | StoreError::DeadlineExceeded)
        )
    }

    /// Returns the `IndexState` attached to an `Unevaluated` error, if any.
    pub fn index_state(&self) -> Option<&IndexState> {
        match self {
            Self::Unevaluated { index_state, .. } => Some(index_state),
            _ => None,
        }
    }
}

pub trait DeterministicTools: Send + Sync {
    fn inspect(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        params: &InspectParams,
    ) -> Result<InspectResult, ToolError>;

    fn docs(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        params: &DocsParams,
    ) -> Result<DocsResult, ToolError>;

    fn impact(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        params: &ImpactParams,
    ) -> Result<ImpactResult, ToolError>;
}

/// Stateful deterministic tools engine holding shared blob-SHA caches for
/// repo plugins and merge-base diagnostic checkers across daemon RPC calls.
#[derive(Debug, Default)]
pub struct ToolsEngine {
    plugin_runner: PluginRunner,
    checker_cache: CheckerBlobCache,
}

impl ToolsEngine {
    pub fn new(plugin_timeout_ms: u64) -> Self {
        Self {
            plugin_runner: PluginRunner::new(plugin_timeout_ms),
            checker_cache: CheckerBlobCache::new(),
        }
    }

    pub fn plugin_runner(&self) -> &PluginRunner {
        &self.plugin_runner
    }

    pub fn checker_cache(&self) -> &CheckerBlobCache {
        &self.checker_cache
    }

    pub fn inspect_outcome(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        params: &InspectParams,
    ) -> Result<ToolOutcome<InspectResult>, ToolError> {
        handle_inspect_with_runner(store, scope, params, &self.plugin_runner)
    }

    pub fn docs_outcome(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        params: &DocsParams,
    ) -> Result<ToolOutcome<DocsResult>, ToolError> {
        handle_docs(store, scope, params)
    }

    pub fn impact_outcome(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        params: &ImpactParams,
    ) -> Result<ToolOutcome<ImpactResult>, ToolError> {
        handle_impact_with_state(
            store,
            scope,
            params,
            &self.plugin_runner,
            &self.checker_cache,
        )
    }
}

impl DeterministicTools for ToolsEngine {
    fn inspect(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        params: &InspectParams,
    ) -> Result<InspectResult, ToolError> {
        self.inspect_outcome(store, scope, params).map(|o| o.data)
    }

    fn docs(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        params: &DocsParams,
    ) -> Result<DocsResult, ToolError> {
        self.docs_outcome(store, scope, params).map(|o| o.data)
    }

    fn impact(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        params: &ImpactParams,
    ) -> Result<ImpactResult, ToolError> {
        self.impact_outcome(store, scope, params).map(|o| o.data)
    }
}

#[derive(Debug, Default)]
pub struct StubTools;

impl DeterministicTools for StubTools {
    fn inspect(
        &self,
        _store: &dyn IndexStore,
        _scope: &WorktreeScope,
        _params: &InspectParams,
    ) -> Result<InspectResult, ToolError> {
        Err(ToolError::Unimplemented("aira_inspect"))
    }

    fn docs(
        &self,
        _store: &dyn IndexStore,
        _scope: &WorktreeScope,
        _params: &DocsParams,
    ) -> Result<DocsResult, ToolError> {
        Err(ToolError::Unimplemented("aira_docs"))
    }

    fn impact(
        &self,
        _store: &dyn IndexStore,
        _scope: &WorktreeScope,
        _params: &ImpactParams,
    ) -> Result<ImpactResult, ToolError> {
        Err(ToolError::Unimplemented("aira_impact"))
    }
}
