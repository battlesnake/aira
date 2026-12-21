//! Hybrid RAG + optional local GPU `aira_scout` engine (Wave 1 `ws5` implements).

use intel_proto::{ScoutParams, VerifiedBrief};
use intel_store::{IndexStore, StoreError, WorktreeScope};
use intel_verify::{DraftVerifier, VerifyError};
use thiserror::Error;

#[derive(Debug, Error)]
pub enum ScoutError {
    #[error("store error: {0}")]
    Store(#[from] StoreError),
    #[error("verifier error: {0}")]
    Verify(#[from] VerifyError),
    #[error("not implemented: {0}")]
    Unimplemented(&'static str),
}

pub trait ScoutEngine: Send + Sync {
    fn scout(
        &self,
        store: &dyn IndexStore,
        verifier: &dyn DraftVerifier,
        scope: &WorktreeScope,
        params: &ScoutParams,
    ) -> Result<VerifiedBrief, ScoutError>;
}

#[derive(Debug, Default)]
pub struct StubScout;

impl ScoutEngine for StubScout {
    fn scout(
        &self,
        _store: &dyn IndexStore,
        _verifier: &dyn DraftVerifier,
        _scope: &WorktreeScope,
        _params: &ScoutParams,
    ) -> Result<VerifiedBrief, ScoutError> {
        Err(ScoutError::Unimplemented("aira_scout"))
    }
}
