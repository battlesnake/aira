//! Typed request & response payloads for the 5 anticipatory MCP tools.

use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::domain::{
    CitationSite, CommitRecord, DocSection, EdgeConfidence, EdgeRecord, FailureCluster,
    LedgerClassSchema, LedgerRecord, SourceSlice, SymbolKind, SymbolRecord,
};

// ---------------------------------------------------------------------------
// 1. aira_inspect
// ---------------------------------------------------------------------------

/// Maximum number of targets accepted in a single batch `aira_inspect` request.
pub const MAX_INSPECT_BATCH: usize = 16;

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum InspectOperation {
    #[default]
    Target,
    Symbol,
    Outline,
    /// `target` is part of a name, a regular expression over names, or a quoted string.
    Find,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct InspectParams {
    #[serde(default)]
    pub target: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub targets: Vec<String>,
    #[serde(default)]
    pub operation: InspectOperation,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub names: Option<Vec<String>>,
    /// `find` only: the kinds of symbols to look for.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub kinds: Option<Vec<SymbolKind>>,
    /// `find` only: the file, directory or glob to look in.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub path: Option<String>,
    /// Adds the last commits that touch the target. Off by default.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub include_commits: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub include_slices: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub budget_tokens: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scope_dir: Option<String>,
}

fn is_zero_usize(v: &usize) -> bool {
    *v == 0
}

impl CallerGroups {
    fn is_empty(&self) -> bool {
        *self == Self::default()
    }
}

#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct CallerGroups {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub same_pkg: Vec<EdgeRecord>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub cross_tree: Vec<EdgeRecord>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub mesh_or_contract: Vec<EdgeRecord>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub test: Vec<EdgeRecord>,
    /// Number of callers matched by trailing identifier segment (`confidence: "name"`)
    /// rather than import/AST-resolved qualified target.
    #[serde(default, skip_serializing_if = "is_zero_usize")]
    pub unresolved_name_matches: usize,
    /// Number of distinct symbol definitions in the repository sharing the target's bare name.
    #[serde(default, skip_serializing_if = "is_zero_usize")]
    pub same_name_definitions: usize,
    /// Optional human/agent diagnostic note explaining name-only caller ambiguity.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub caller_note: Option<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum TestCoverageKind {
    Test,
    Fixture,
    Helper,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct TestCoverageItem {
    pub path: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub symbol: Option<String>,
    pub kind: TestCoverageKind,
    pub distance: u8,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct InspectBatchItem {
    pub target: String,
    pub ok: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub code: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub message: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub result: Option<Box<InspectResult>>,
}

/// One file or subdirectory in the outline of a directory.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct OutlineEntry {
    pub path: String,
    /// How many indexed files a subdirectory holds. Absent for a file.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub files: Option<usize>,
    /// The first line of its own documentation.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub doc: Option<String>,
    /// The names of its main symbols.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub symbols: Option<String>,
}

/// The fields are in the order in which a reader needs them, which is the order on the wire.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct InspectResult {
    pub target: String,
    pub operation: InspectOperation,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub resolved_path: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub warnings: Vec<String>,
    /// `outline`: what the file says about itself.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub doc: Option<String>,
    /// `outline` of a directory: its files and subdirectories.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub entries: Vec<OutlineEntry>,
    /// `find`: one `path:line kind name | source line` each.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub matches: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub slices: Vec<SourceSlice>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub symbols: Vec<SymbolRecord>,
    #[serde(default, skip_serializing_if = "CallerGroups::is_empty")]
    pub callers: CallerGroups,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub callees: Vec<EdgeRecord>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub tests: Vec<TestCoverageItem>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub test_command: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub covers_ids: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub verifies_ids: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub recent_commits: Vec<CommitRecord>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub batch: Vec<InspectBatchItem>,
}

// ---------------------------------------------------------------------------
// 2. aira_docs
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum DocsOperation {
    Section,
    Toc,
    Ledger,
    Search,
    IndexHint,
    Map,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DocsParams {
    pub operation: DocsOperation,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub path: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub section: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ids: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub query: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub budget_tokens: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scope_dir: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct LedgerDetail {
    pub record: LedgerRecord,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub recent_commits: Vec<CommitRecord>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub covers_sites: Vec<CitationSite>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub verifies_sites: Vec<CitationSite>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub class_schema: Option<LedgerClassSchema>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct IndexHint {
    pub index_file: String,
    pub suggested_section: String,
    pub insert_after_line: u32,
    pub suggested_line: String,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct UnitCount {
    pub kind: String,
    pub prefix: String,
    pub files: usize,
    pub symbols: usize,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct LanguageCount {
    pub language: String,
    pub files: usize,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct TopDocSummary {
    pub path: String,
    pub weight: u32,
    pub sections: usize,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ExclusionsSummary {
    pub total_globs: usize,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub notable: Vec<String>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct GpuMapSummary {
    pub llm_configured: bool,
    pub embed_configured: bool,
    pub embeddings_count: usize,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct RepoMapResult {
    #[serde(default)]
    pub files_total: usize,
    #[serde(default)]
    pub symbols_total: usize,
    #[serde(default)]
    pub edges_total: usize,
    #[serde(default)]
    pub doc_sections_total: usize,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub units: Vec<UnitCount>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub languages: Vec<LanguageCount>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub top_docs: Vec<TopDocSummary>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub index_files: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub plugins: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub checkers: Vec<String>,
    #[serde(default)]
    pub exclusions: ExclusionsSummary,
    #[serde(default)]
    pub gpu: GpuMapSummary,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct DocsResult {
    pub operation: DocsOperation,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub sections: Vec<DocSection>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub slices: Vec<SourceSlice>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub ledger_entries: Vec<LedgerDetail>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub index_hints: Vec<IndexHint>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub retired_warnings: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub repo_map: Option<RepoMapResult>,
}

// ---------------------------------------------------------------------------
// 3. aira_impact
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ImpactOperation {
    Preflight,
    DiffDiagnostics,
    PrSnapshot,
    QueryStructured,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ImpactParams {
    pub operation: ImpactOperation,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub targets: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub checkers: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub path: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub selector: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub budget_tokens: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scope_dir: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ImpactNode {
    pub target: String,
    pub file: String,
    pub relation: String,
    pub hops: u8,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub confidence: Option<EdgeConfidence>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub unit_kind: Option<String>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct CitationDiff {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub added_covers: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub removed_covers: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub added_verifies: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub removed_verifies: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub dangling_ids: Vec<String>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct PreflightReport {
    /// The ref the change was compared with; absent when none was given or found.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base_ref: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub changed_paths: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub unresolved_targets: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub blast_radius: Vec<ImpactNode>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub suites: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub test_paths: Vec<String>,
    /// Test files that reach the change only by a name match (`confidence: "name"`), so they
    /// may be about another symbol of that name.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub name_matched_test_paths: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub review_tier: Option<String>,
    #[serde(default)]
    pub docs_only: bool,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub boundaries: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub ratchets: Vec<String>,
    #[serde(default)]
    pub citation_diff: CitationDiff,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub warnings: Vec<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum CheckerStatus {
    Ran,
    Failed,
    TimedOut,
    Skipped,
    /// Never executed (still queued for admission, or refused): neither a pass nor a failure.
    Unevaluated,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct CheckerOutcome {
    pub name: String,
    pub outcome: CheckerStatus,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub detail: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DiagnosticFinding {
    pub checker: String,
    pub file: String,
    pub line: u32,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub column: Option<u32>,
    pub severity: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub rule: Option<String>,
    pub message: String,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct DiffDiagnosticsReport {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base_ref: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base_sha: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub checkers_run: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub checkers: Vec<CheckerOutcome>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub new_findings: Vec<DiagnosticFinding>,
    #[serde(default)]
    pub fixed_count: usize,
    #[serde(default)]
    pub unchanged_count: usize,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub warnings: Vec<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ConflictHunk {
    pub file: String,
    pub start_line: u32,
    pub end_line: u32,
    pub excerpt: String,
}

#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct PrSnapshotReport {
    pub worktree: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub branch: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base_ref: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub merge_base_sha: Option<String>,
    /// Commit counts against `base_ref`; absent when they could not be counted.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ahead: Option<usize>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub behind: Option<usize>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub dirty_files: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub conflict_hunks: Vec<ConflictHunk>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pr_meta: Option<Value>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct StructuredQueryResult {
    pub path: String,
    pub format: String,
    pub selector: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub matches: Vec<Value>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ImpactResult {
    pub operation: ImpactOperation,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub preflight: Option<PreflightReport>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub diagnostics: Option<DiffDiagnosticsReport>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pr_snapshot: Option<PrSnapshotReport>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub structured: Option<StructuredQueryResult>,
}

// ---------------------------------------------------------------------------
// 4. aira_diagnose
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct DiagnoseParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub log_path: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub job_name: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub include_slices: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub exit_code: Option<i32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub terminated_by: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub budget_tokens: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scope_dir: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DiagnoseResult {
    pub source: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool: Option<String>,
    pub total_failures: usize,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub clusters: Vec<FailureCluster>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub warnings: Vec<String>,
}

// ---------------------------------------------------------------------------
// 5. aira_scout
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ScoutParams {
    pub question: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scope: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_tokens: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scope_dir: Option<String>,
}
