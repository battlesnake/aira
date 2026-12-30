//! Frozen v1 wire, configuration, domain, tool, plugin, and verifier contracts
//! shared across all `aira-intel` crates and mirrored by `aira` (Go).

pub mod budget;
pub mod config;
pub mod domain;
pub mod glob;
pub mod ident;
pub mod plugin;
pub mod redact;
pub mod rpc;
pub mod tools;
pub mod vector;
pub mod verify;

pub use budget::{
    estimate_tokens, json_tokens, TokenBudget, DEFAULT_BUDGET_TOKENS, MAX_BUDGET_TOKENS,
    REPLY_OVERHEAD_TOKENS,
};
pub use config::{
    is_loopback_http_url, AiraConfigSubset, CitationsConfig, DocWeightRule, DocsConfig,
    EntryClassConfig, EntryKeyConfig, EntryStoreConfig, GpuConfig, IntelConfig, PluginsConfig,
    ProjectConfigSubset, UnitGlob, DEFAULT_COVERS_REGEX, DEFAULT_DOC_WEIGHT,
    DEFAULT_MAX_INPUT_PROMPT_TOKENS, DEFAULT_MAX_OUTPUT_TOKENS, DEFAULT_MAX_SLOTS,
    DEFAULT_SCOUT_TIMEOUT_MS, DEFAULT_VERIFIES_REGEX, DEFAULT_VRAM_BUDGET,
    ENV_AIRA_INTEL_EMBED_MODEL, ENV_AIRA_INTEL_EMBED_URL, ENV_AIRA_INTEL_LLM_MODEL,
    ENV_AIRA_INTEL_LLM_URL,
};
pub use domain::{
    edge_kind, CitationSite, CommitRecord, DocSection, EdgeConfidence, EdgeRecord, FailureCluster,
    LedgerClassSchema, LedgerRecord, SourceSlice, SymbolKind, SymbolRecord,
};
pub use glob::{glob_matches, normalize_rel_path};
pub use ident::{
    escape_fts5_term, expand_fts_or_query, is_fts_stop_word, split_identifier_tokens,
    MAX_FTS_OR_TERMS,
};
pub use plugin::{
    EdgesPluginInput, EdgesPluginLine, ImpactPluginInput, ImpactPluginOutput, LogParserPluginInput,
    LogParserPluginOutput, PluginLogFailure, PluginMode, DEFAULT_PLUGIN_TIMEOUT_MS,
};
pub use redact::{
    is_denied_secret_path, redact_as, redact_json_value, redact_secrets, redact_secrets_str,
    redact_slice, RedactionResult, TextKind,
};
pub use rpc::{
    resolve_socket_path, resolve_socket_path_from, DoctorCheck, DoctorParams, DoctorResult,
    EmbedParams, EmbedResult, EmbedScope, HealthData, IndexData, IndexParams, IndexState,
    IndexStatus, MetricsParams, MetricsResult, MetricsToolSummary, PingData, ResponseStatus,
    RpcRequest, RpcResponse, SyncData, SyncParams, ToolName, ENV_AIRA_INTEL_SOCKET,
    MAX_FRAME_BYTES, PROTOCOL_VERSION,
};
pub use tools::{
    CallerGroups, CheckerOutcome, CheckerStatus, CitationDiff, ConflictHunk, DiagnoseParams,
    DiagnoseResult, DiagnosticFinding, DiffDiagnosticsReport, DocsOperation, DocsParams,
    DocsResult, ExclusionsSummary, GpuMapSummary, ImpactNode, ImpactOperation, ImpactParams,
    ImpactResult, IndexHint, InspectBatchItem, InspectOperation, InspectParams, InspectResult,
    LanguageCount, LedgerDetail, OutlineEntry, PrSnapshotReport, PreflightReport, RepoMapResult,
    ScoutParams, StructuredQueryResult, TestCoverageItem, TestCoverageKind, TopDocSummary,
    UnitCount, MAX_INSPECT_BATCH,
};
pub use vector::{
    cosine_similarity, cosine_similarity_f16, decode_f16_le, encode_f16_le, f16_to_f32, f32_to_f16,
};
pub use verify::{
    DraftCitation, DraftClaim, DraftEdge, ScoutDraft, VerificationError, VerificationErrorKind,
    VerifiedBrief, VerifiedCitation, MAX_SCOUT_RETRIES,
};

/// Stable AIRA status/error codes aligned with `internal/codes/codes.go`.
pub mod codes {
    /// Degraded scout returned verified deterministic facts + explicit `gaps[]` (exit 0).
    pub const W_INTEL_PARTIAL_FACTS: &str = "W_INTEL_PARTIAL_FACTS";

    /// `aira-intel` socket absent or unreachable (exit 3 — unevaluated).
    pub const U_INTEL_UNAVAILABLE: &str = "U_INTEL_UNAVAILABLE";
    /// RPC or index operation timed out (exit 3 — unevaluated).
    pub const U_INTEL_TIMEOUT: &str = "U_INTEL_TIMEOUT";
    /// Base index is currently building (exit 3 — unevaluated).
    pub const U_INTEL_INDEX_BUILDING: &str = "U_INTEL_INDEX_BUILDING";
    /// No base index exists yet for this repo (exit 3 — unevaluated).
    pub const U_INTEL_INDEX_MISSING: &str = "U_INTEL_INDEX_MISSING";
    /// General unestablished result (exit 3 — unevaluated).
    pub const U_INTEL_UNEVALUATED: &str = "U_INTEL_UNEVALUATED";

    /// Invalid or missing tool/operation/argument (exit 2).
    pub const E_ARGUMENT_INVALID: &str = "E_ARGUMENT_INVALID";
    /// Directory is not a git worktree / project (exit 2).
    pub const E_NOT_PROJECT: &str = "E_NOT_PROJECT";
    /// Named file, symbol, section, or log does not exist (exit 2).
    pub const E_NOT_FOUND: &str = "E_NOT_FOUND";
    /// A name that several symbols have; the message lists them (exit 2).
    pub const E_SELECTOR_AMBIGUOUS: &str = "E_SELECTOR_AMBIGUOUS";
    /// Invalid `.aira/config` or `"intel"` block (exit 2).
    pub const E_CONFIG_INVALID: &str = "E_CONFIG_INVALID";
    /// Protocol version mismatch, invalid frame, or unknown tool (exit 2).
    pub const E_INTEL_PROTOCOL: &str = "E_INTEL_PROTOCOL";

    /// Internal store/daemon/I/O error (exit 4).
    pub const E_INTEL_INTERNAL: &str = "E_INTEL_INTERNAL";
    /// Repo plugin exited non-zero, timed out, or emitted invalid JSON (exit 4).
    pub const E_INTEL_PLUGIN_FAILED: &str = "E_INTEL_PLUGIN_FAILED";
}
