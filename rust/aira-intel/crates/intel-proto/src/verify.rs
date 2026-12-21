//! Mechanical Verifier Gate schemas (`ScoutDraft` -> `VerifiedBrief`).

use serde::{Deserialize, Serialize};

use crate::domain::{EdgeRecord, LedgerRecord};
use crate::rpc::ResponseStatus;

pub const MAX_SCOUT_RETRIES: u8 = 2;

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DraftClaim {
    pub text: String,
    #[serde(default)]
    pub evidence_ids: Vec<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DraftCitation {
    pub id: String,
    pub path: String,
    pub start_line: u32,
    pub end_line: u32,
    pub anchor: String,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DraftEdge {
    pub src: String,
    pub dst: String,
    pub kind: String,
}

/// Typed JSON structure every local LLM `aira_scout` iteration must emit
/// before passing through `intel-verify`.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ScoutDraft {
    #[serde(default)]
    pub claims: Vec<DraftClaim>,
    #[serde(default)]
    pub citations: Vec<DraftCitation>,
    #[serde(default)]
    pub edges: Vec<DraftEdge>,
    #[serde(default)]
    pub ledger_ids: Vec<String>,
    #[serde(default)]
    pub test_targets: Vec<String>,
    #[serde(default)]
    pub gaps: Vec<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum VerificationErrorKind {
    MissingPath,
    LineOutOfBounds,
    AnchorMismatch,
    MissingEdge,
    UnknownEvidenceId,
    UngroundedClaim,
    RetiredOrDeadReference,
    UnknownLedgerId,
    MissingTestTarget,
    BudgetExceeded,
    SecretDetected,
}

/// Structured repair diff handed back to the local LLM when `intel-verify`
/// rejects one or more items in a `ScoutDraft`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct VerificationError {
    pub kind: VerificationErrorKind,
    pub item_ref: String,
    pub detail: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub hint: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct VerifiedCitation {
    pub id: String,
    pub path: String,
    pub start_line: u32,
    pub end_line: u32,
    pub anchor: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub snippet: Option<String>,
    #[serde(default)]
    pub retired: bool,
}

/// Final response payload for `aira_scout` (and cached verified cheat-sheets).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct VerifiedBrief {
    pub status: ResponseStatus,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub claims: Vec<DraftClaim>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub citations: Vec<VerifiedCitation>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub edges: Vec<EdgeRecord>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub ledger_entries: Vec<LedgerRecord>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub test_targets: Vec<String>,
    pub budget_tokens_used: u32,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub retired_warnings: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub gaps: Vec<String>,
    #[serde(default)]
    pub retries_used: u8,
}
