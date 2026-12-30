//! Shared domain data types used across storage, parsing, tools, logs, and verification.

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use serde_json::Value;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum SymbolKind {
    Module,
    Class,
    Struct,
    Enum,
    Trait,
    Interface,
    Function,
    Method,
    Const,
    Var,
    TypeAlias,
    Macro,
    Other,
}

impl SymbolKind {
    /// The name on the wire and in the index.
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Module => "module",
            Self::Class => "class",
            Self::Struct => "struct",
            Self::Enum => "enum",
            Self::Trait => "trait",
            Self::Interface => "interface",
            Self::Function => "function",
            Self::Method => "method",
            Self::Const => "const",
            Self::Var => "var",
            Self::TypeAlias => "type_alias",
            Self::Macro => "macro",
            Self::Other => "other",
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct SymbolRecord {
    pub id: String,
    pub name: String,
    /// An outline leaves out this one, `language` and `file`: the id says the same.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub qualified_name: String,
    pub kind: SymbolKind,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub language: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub file: String,
    pub start_line: u32,
    pub end_line: u32,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub signature: Option<String>,
    /// The first paragraph of its doc comment, read from the file for an outline. Not indexed.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub doc: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub parent_symbol: Option<String>,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub is_test: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub blob_sha: Option<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum EdgeConfidence {
    Ast,
    Scip,
    Name,
    Plugin,
}

/// Canonical well-known edge kinds. `EdgeRecord.kind` remains a `String` so repo
/// plugins can emit domain-specific edge kinds without schema breakage.
pub mod edge_kind {
    pub const CALLS: &str = "calls";
    pub const IMPORTS: &str = "imports";
    pub const INHERITS: &str = "inherits";
    pub const IMPLEMENTS: &str = "implements";
    pub const REFERENCES: &str = "references";
    pub const MESH_CALLS: &str = "mesh_calls";
    pub const CONTRACT_BINDS: &str = "contract_binds";
    pub const COVERS: &str = "covers";
    pub const VERIFIES: &str = "verifies";
    pub const TESTS: &str = "tests";
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct EdgeRecord {
    pub src: String,
    pub dst: String,
    pub kind: String,
    pub file: String,
    pub line: u32,
    pub confidence: EdgeConfidence,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub meta: Option<Value>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DocSection {
    pub path: String,
    pub heading: String,
    pub level: u8,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub section_num: Option<String>,
    pub slug: String,
    pub start_line: u32,
    pub end_line: u32,
    pub token_estimate: u32,
    pub weight: u32,
    #[serde(default)]
    pub retired: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub blob_sha: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct LedgerRecord {
    pub id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub class: Option<String>,
    pub status: String,
    #[serde(default)]
    pub is_dead: bool,
    pub title: String,
    pub file: String,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub fields: BTreeMap<String, Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub body_excerpt: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct LedgerClassSchema {
    pub name: String,
    pub prefixes: Vec<String>,
    pub statuses: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub dead: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub default_status: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub keys: Vec<crate::EntryKeyConfig>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct CitationSite {
    pub ledger_id: String,
    /// `"covers"` or `"verifies"`
    pub kind: String,
    pub file: String,
    pub line: u32,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub symbol: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct CommitRecord {
    pub sha: String,
    pub short_sha: String,
    pub author: String,
    pub timestamp: i64,
    pub subject: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub files: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub ledger_ids: Vec<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct SourceSlice {
    pub path: String,
    pub start_line: u32,
    pub end_line: u32,
    pub content: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub symbol: Option<String>,
    #[serde(default)]
    pub truncated: bool,
    #[serde(default)]
    pub redacted: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct FailureCluster {
    pub id: String,
    pub fingerprint: String,
    pub count: usize,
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
    pub test_slice: Option<SourceSlice>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub callee_slice: Option<SourceSlice>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub rule_doc: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub rerun_cmd: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub raw_excerpt: Option<String>,
}
