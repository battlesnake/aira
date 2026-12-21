//! Deterministic intelligence tools (`aira_inspect`, `aira_docs`, `aira_impact`)
//! and JSON-stdio repo plugin runner (Wave 1 `ws3` implements).

use intel_proto::{
    DocsParams, DocsResult, ImpactParams, ImpactResult, InspectParams, InspectResult,
};
use intel_store::{IndexStore, StoreError, WorktreeScope};
use thiserror::Error;

#[derive(Debug, Error)]
pub enum ToolError {
    #[error("invalid argument: {0}")]
    InvalidArgument(String),
    #[error("store error: {0}")]
    Store(#[from] StoreError),
    #[error("plugin error: {0}")]
    Plugin(String),
    #[error("not implemented: {0}")]
    Unimplemented(&'static str),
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
