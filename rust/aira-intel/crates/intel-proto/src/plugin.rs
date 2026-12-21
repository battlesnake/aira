//! Repo plugin JSON-stdio contract (short-lived, caller-worktree blob-cached).

use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::domain::{EdgeConfidence, EdgeRecord};

pub const DEFAULT_PLUGIN_TIMEOUT_MS: u64 = 10_000;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum PluginMode {
    Full,
    Delta,
}

/// Stdin payload for `.aira/config` `intel.plugins.edges`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct EdgesPluginInput {
    pub worktree_dir: String,
    #[serde(default)]
    pub changed_files: Vec<String>,
    pub mode: PluginMode,
}

/// One NDJSON output line emitted on stdout by an `edges` plugin.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct EdgesPluginLine {
    pub src: String,
    pub dst: String,
    pub kind: String,
    pub file: String,
    pub line: u32,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub confidence: Option<EdgeConfidence>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub meta: Option<Value>,
}

impl From<EdgesPluginLine> for EdgeRecord {
    fn from(line: EdgesPluginLine) -> Self {
        Self {
            src: line.src,
            dst: line.dst,
            kind: line.kind,
            file: line.file,
            line: line.line,
            confidence: line.confidence.unwrap_or(EdgeConfidence::Plugin),
            meta: line.meta,
        }
    }
}

/// Stdin payload for `.aira/config` `intel.plugins.impact`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ImpactPluginInput {
    pub worktree_dir: String,
    #[serde(default)]
    pub paths: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base_sha: Option<String>,
}

/// Single JSON object emitted on stdout by an `impact` plugin.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ImpactPluginOutput {
    #[serde(default)]
    pub suites: Vec<String>,
    #[serde(default)]
    pub test_paths: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub review_tier: Option<String>,
    #[serde(default)]
    pub docs_only: bool,
    #[serde(default)]
    pub boundaries: Vec<String>,
    #[serde(default)]
    pub ratchets: Vec<String>,
    #[serde(default)]
    pub warnings: Vec<String>,
}

/// Stdin payload for `.aira/config` `intel.plugins.log_parsers`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct LogParserPluginInput {
    pub log_path: String,
    pub worktree_dir: String,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct PluginLogFailure {
    pub id: String,
    pub summary: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub file: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub line: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub callee_file: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub callee_line: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub rule_doc: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub rerun_cmd: Option<String>,
}

/// Single JSON object emitted on stdout by a `log_parsers` plugin.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct LogParserPluginOutput {
    pub handled: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool: Option<String>,
    #[serde(default)]
    pub failures: Vec<PluginLogFailure>,
}
