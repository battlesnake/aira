//! Mechanical Verifier Gate (`ScoutDraft` -> `VerifiedBrief`, Wave 1 `ws5` implements).

use intel_proto::{ScoutDraft, VerificationError, VerifiedBrief};
use intel_store::{IndexStore, StoreError, WorktreeScope};
use thiserror::Error;

#[derive(Debug, Error)]
pub enum VerifyError {
    #[error("store error: {0}")]
    Store(#[from] StoreError),
    #[error("not implemented: {0}")]
    Unimplemented(&'static str),
}

#[derive(Debug, Clone)]
pub enum VerificationOutcome {
    Verified(VerifiedBrief),
    Rejected(Vec<VerificationError>),
}

pub trait DraftVerifier: Send + Sync {
    fn verify(
        &self,
        store: &dyn IndexStore,
        scope: &WorktreeScope,
        draft: &ScoutDraft,
        max_tokens: u32,
    ) -> Result<VerificationOutcome, VerifyError>;
}

#[derive(Debug, Default)]
pub struct StubVerifier;

impl DraftVerifier for StubVerifier {
    fn verify(
        &self,
        _store: &dyn IndexStore,
        _scope: &WorktreeScope,
        _draft: &ScoutDraft,
        _max_tokens: u32,
    ) -> Result<VerificationOutcome, VerifyError> {
        Err(VerifyError::Unimplemented("intel-verify"))
    }
}
