//! Deterministic failure-log diagnoser (`aira_diagnose`, Wave 1 `ws4` implements).

use intel_proto::{DiagnoseParams, DiagnoseResult};
use intel_store::{IndexStore, StoreError, WorktreeScope};
use thiserror::Error;

#[derive(Debug, Error)]
pub enum LogError {
    #[error("invalid argument: {0}")]
    InvalidArgument(String),
    #[error("log not found: {0}")]
    NotFound(String),
    #[error("store error: {0}")]
    Store(#[from] StoreError),
    #[error("I/O error: {0}")]
    Io(#[from] std::io::Error),
    #[error("not implemented: {0}")]
    Unimplemented(&'static str),
}

pub trait LogDiagnoser: Send + Sync {
    fn diagnose(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        params: &DiagnoseParams,
    ) -> Result<DiagnoseResult, LogError>;
}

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
