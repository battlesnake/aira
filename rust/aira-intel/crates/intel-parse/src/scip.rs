//! Batch SCIP protobuf ingester upgrading definitions, references, and call
//! edges to `EdgeConfidence::Scip` (no external `protoc` required).

use std::collections::HashMap;

use intel_proto::{edge_kind, EdgeConfidence, EdgeRecord, SymbolKind, SymbolRecord};
use prost::Message;

use crate::{ParseError, ScipBatch, ScipIngester};

/// SCIP `SymbolRole` bitflags per `scip.proto`.
pub mod symbol_role {
    pub const DEFINITION: i32 = 0x1;
    pub const IMPORT: i32 = 0x2;
    pub const WRITE_ACCESS: i32 = 0x4;
    pub const READ_ACCESS: i32 = 0x8;
    pub const GENERATED: i32 = 0x10;
    pub const TEST: i32 = 0x20;
    pub const FORWARD_DEFINITION: i32 = 0x40;
}

/// Selected SCIP `SymbolInformation.Kind` enum values per `scip.proto`.
pub mod symbol_info_kind {
    pub const CLASS: i32 = 7;
    pub const CONSTANT: i32 = 8;
    pub const CONSTRUCTOR: i32 = 9;
    pub const ENUM: i32 = 11;
    pub const FUNCTION: i32 = 17;
    pub const INTERFACE: i32 = 21;
    pub const MACRO: i32 = 25;
    pub const METHOD: i32 = 26;
    pub const MODULE: i32 = 29;
    pub const NAMESPACE: i32 = 30;
    pub const PACKAGE: i32 = 35;
    pub const STRUCT: i32 = 49;
    pub const TRAIT: i32 = 53;
    pub const TYPE_ALIAS: i32 = 55;
    pub const VARIABLE: i32 = 61;
}

/// Wire-compatible `prost` definitions for `scip.proto` (`Index`, `Document`,
/// `Occurrence`, `SymbolInformation`, `Relationship`).
pub mod scip_proto {
    use prost::Message;

    #[derive(Clone, PartialEq, Message)]
    pub struct Index {
        #[prost(message, optional, tag = "1")]
        pub metadata: Option<Metadata>,
        #[prost(message, repeated, tag = "2")]
        pub documents: Vec<Document>,
        #[prost(message, repeated, tag = "3")]
        pub external_symbols: Vec<SymbolInformation>,
    }

    #[derive(Clone, PartialEq, Message)]
    pub struct Metadata {
        #[prost(int32, tag = "1")]
        pub version: i32,
        #[prost(message, optional, tag = "2")]
        pub tool_info: Option<ToolInfo>,
        #[prost(string, tag = "3")]
        pub project_root: String,
        #[prost(int32, tag = "4")]
        pub text_document_encoding: i32,
    }

    #[derive(Clone, PartialEq, Message)]
    pub struct ToolInfo {
        #[prost(string, tag = "1")]
        pub name: String,
        #[prost(string, tag = "2")]
        pub version: String,
        #[prost(string, repeated, tag = "3")]
        pub arguments: Vec<String>,
    }

    #[derive(Clone, PartialEq, Message)]
    pub struct Document {
        #[prost(string, tag = "4")]
        pub language: String,
        #[prost(string, tag = "1")]
        pub relative_path: String,
        #[prost(message, repeated, tag = "2")]
        pub occurrences: Vec<Occurrence>,
        #[prost(message, repeated, tag = "3")]
        pub symbols: Vec<SymbolInformation>,
    }

    #[derive(Clone, PartialEq, Message)]
    pub struct Occurrence {
        #[prost(int32, repeated, tag = "1")]
        pub range: Vec<i32>,
        #[prost(string, tag = "2")]
        pub symbol: String,
        #[prost(int32, tag = "3")]
        pub symbol_roles: i32,
        #[prost(string, repeated, tag = "4")]
        pub override_documentation: Vec<String>,
        #[prost(int32, tag = "5")]
        pub syntax_kind: i32,
        #[prost(int32, repeated, tag = "7")]
        pub enclosing_range: Vec<i32>,
    }

    #[derive(Clone, PartialEq, Message)]
    pub struct SymbolInformation {
        #[prost(string, tag = "1")]
        pub symbol: String,
        #[prost(string, repeated, tag = "2")]
        pub documentation: Vec<String>,
        #[prost(message, repeated, tag = "3")]
        pub relationships: Vec<Relationship>,
        #[prost(int32, tag = "4")]
        pub kind: i32,
        #[prost(string, tag = "5")]
        pub display_name: String,
        #[prost(message, optional, tag = "6")]
        pub signature_documentation: Option<Document>,
        #[prost(string, tag = "7")]
        pub enclosing_symbol: String,
    }

    #[derive(Clone, PartialEq, Message)]
    pub struct Relationship {
        #[prost(string, tag = "1")]
        pub symbol: String,
        #[prost(bool, tag = "2")]
        pub is_reference: bool,
        #[prost(bool, tag = "3")]
        pub is_implementation: bool,
        #[prost(bool, tag = "4")]
        pub is_type_definition: bool,
        #[prost(bool, tag = "5")]
        pub is_definition: bool,
    }
}

/// Encodes a [`scip_proto::Index`] into wire protobuf bytes.
pub fn encode_scip_index(index: &scip_proto::Index) -> Vec<u8> {
    index.encode_to_vec()
}

/// Default batch SCIP protobuf ingester.
#[derive(Debug, Default, Clone)]
pub struct DefaultScipIngester;

#[derive(Debug, Clone)]
struct DefSpan {
    symbol_id: String,
    start_line: u32,
    end_line: u32,
}

impl ScipIngester for DefaultScipIngester {
    fn ingest_scip(&self, bytes: &[u8]) -> Result<ScipBatch, ParseError> {
        if bytes.is_empty() {
            return Err(ParseError::Scip("empty SCIP protobuf payload".to_string()));
        }
        let index = scip_proto::Index::decode(bytes)
            .map_err(|e| ParseError::Scip(format!("protobuf decode failed: {e}")))?;

        // Build global lookup maps for SymbolInformation and defined symbol IDs.
        let mut sym_info_map: HashMap<&str, &scip_proto::SymbolInformation> = HashMap::new();
        for ext in &index.external_symbols {
            if !ext.symbol.is_empty() {
                sym_info_map.insert(ext.symbol.as_str(), ext);
            }
        }
        for doc in &index.documents {
            for sym in &doc.symbols {
                if !sym.symbol.is_empty() {
                    sym_info_map.insert(sym.symbol.as_str(), sym);
                }
            }
        }

        // Pass 1: collect all definitions across documents so references resolve to
        // canonical `{file}::{qualified_name}` IDs whenever defined in the index.
        let mut scip_to_id: HashMap<String, String> = HashMap::new();
        let mut doc_def_spans: Vec<Vec<DefSpan>> = Vec::with_capacity(index.documents.len());
        let mut symbols = Vec::new();

        for doc in &index.documents {
            let path = normalize_path(&doc.relative_path);
            let lang = normalize_language(&doc.language, &path);
            let mut spans = Vec::new();

            for occ in &doc.occurrences {
                if occ.symbol.is_empty() || occ.symbol.starts_with("local ") {
                    continue;
                }
                if (occ.symbol_roles & symbol_role::DEFINITION) == 0 {
                    continue;
                }
                let Some((range_start, range_end)) = parse_scip_range(&occ.range) else {
                    continue;
                };
                let (enc_start, enc_end) =
                    parse_scip_range(&occ.enclosing_range).unwrap_or((range_start, range_end));

                let info = sym_info_map.get(occ.symbol.as_str()).copied();
                let (name, qualified_name, parent) = parse_scip_symbol_names(&occ.symbol, info);
                let sym_id = format!("{path}::{qualified_name}");
                let kind = infer_symbol_kind(&occ.symbol, info);
                let is_test = (occ.symbol_roles & symbol_role::TEST) != 0
                    || name.starts_with("test_")
                    || name.starts_with("Test")
                    || path.contains("test");

                let signature = info
                    .and_then(|i| i.signature_documentation.as_ref())
                    .and_then(|sig| {
                        let s = sig.relative_path.trim();
                        if !s.is_empty() {
                            Some(s.to_string())
                        } else {
                            None
                        }
                    });

                scip_to_id.insert(occ.symbol.clone(), sym_id.clone());
                spans.push(DefSpan {
                    symbol_id: sym_id.clone(),
                    start_line: enc_start,
                    end_line: enc_end.max(range_end),
                });

                symbols.push(SymbolRecord {
                    id: sym_id,
                    name,
                    qualified_name,
                    kind,
                    language: lang.clone(),
                    file: path.clone(),
                    start_line: range_start,
                    end_line: enc_end.max(range_end),
                    signature,
                    doc: None,
                    parent_symbol: parent,
                    is_test,
                    blob_sha: None,
                });
            }

            doc_def_spans.push(spans);
        }

        // Pass 2: emit SCIP-confidence edges for occurrences & SymbolInformation relationships.
        let mut edges = Vec::new();

        for (doc, spans) in index.documents.iter().zip(doc_def_spans.iter()) {
            let path = normalize_path(&doc.relative_path);

            // Relationships attached to SymbolInformation.
            for info in &doc.symbols {
                let src_id = scip_to_id
                    .get(&info.symbol)
                    .cloned()
                    .unwrap_or_else(|| info.symbol.clone());
                let def_line = spans
                    .iter()
                    .find(|s| s.symbol_id == src_id)
                    .map(|s| s.start_line)
                    .unwrap_or(1);

                for rel in &info.relationships {
                    if rel.symbol.is_empty() {
                        continue;
                    }
                    let dst_id = scip_to_id
                        .get(&rel.symbol)
                        .cloned()
                        .unwrap_or_else(|| rel.symbol.clone());
                    let kind = if rel.is_implementation {
                        edge_kind::IMPLEMENTS
                    } else {
                        edge_kind::REFERENCES
                    };
                    edges.push(EdgeRecord {
                        src: src_id.clone(),
                        dst: dst_id,
                        kind: kind.to_string(),
                        file: path.clone(),
                        line: def_line,
                        confidence: EdgeConfidence::Scip,
                        meta: Some(serde_json::json!({
                            "scip_symbol": rel.symbol,
                            "is_type_definition": rel.is_type_definition,
                        })),
                    });
                }
            }

            // Reference / import / call occurrences.
            for occ in &doc.occurrences {
                if occ.symbol.is_empty() || occ.symbol.starts_with("local ") {
                    continue;
                }
                if (occ.symbol_roles & symbol_role::DEFINITION) != 0 {
                    continue;
                }
                let Some((line, _)) = parse_scip_range(&occ.range) else {
                    continue;
                };

                let enclosing_src = spans
                    .iter()
                    .filter(|s| s.start_line <= line && line <= s.end_line)
                    .min_by_key(|s| s.end_line.saturating_sub(s.start_line))
                    .map(|s| s.symbol_id.clone())
                    .unwrap_or_else(|| path.clone());

                let dst_id = scip_to_id
                    .get(&occ.symbol)
                    .cloned()
                    .unwrap_or_else(|| occ.symbol.clone());

                if enclosing_src == dst_id {
                    continue;
                }

                let dst_info = sym_info_map.get(occ.symbol.as_str()).copied();
                let kind = if (occ.symbol_roles & symbol_role::IMPORT) != 0 {
                    edge_kind::IMPORTS
                } else if is_callable_scip_symbol(&occ.symbol, dst_info) {
                    edge_kind::CALLS
                } else {
                    edge_kind::REFERENCES
                };

                edges.push(EdgeRecord {
                    src: enclosing_src,
                    dst: dst_id,
                    kind: kind.to_string(),
                    file: path.clone(),
                    line,
                    confidence: EdgeConfidence::Scip,
                    meta: Some(serde_json::json!({
                        "scip_symbol": occ.symbol,
                    })),
                });
            }
        }

        Ok(ScipBatch { symbols, edges })
    }
}

fn parse_scip_range(range: &[i32]) -> Option<(u32, u32)> {
    match range.len() {
        3 => {
            let line = u32::try_from(range[0]).ok()?.saturating_add(1);
            Some((line, line))
        }
        4 => {
            let start = u32::try_from(range[0]).ok()?.saturating_add(1);
            let end = u32::try_from(range[2]).ok()?.saturating_add(1).max(start);
            Some((start, end))
        }
        _ => None,
    }
}

fn normalize_path(raw: &str) -> String {
    raw.trim_start_matches("./").replace('\\', "/")
}

fn normalize_language(raw: &str, path: &str) -> String {
    let lower = raw.trim().to_ascii_lowercase();
    if !lower.is_empty() {
        return lower;
    }
    match path.rsplit('.').next().unwrap_or("") {
        "py" | "pyi" => "python",
        "js" | "mjs" | "cjs" | "jsx" => "javascript",
        "ts" | "mts" | "cts" | "tsx" => "typescript",
        "rs" => "rust",
        "go" => "go",
        "c" | "h" => "c",
        _ => "unknown",
    }
    .to_string()
}

fn is_callable_scip_symbol(symbol: &str, info: Option<&scip_proto::SymbolInformation>) -> bool {
    if let Some(i) = info {
        if matches!(
            i.kind,
            symbol_info_kind::FUNCTION | symbol_info_kind::METHOD | symbol_info_kind::CONSTRUCTOR
        ) {
            return true;
        }
    }
    symbol.ends_with("().") || symbol.contains("().")
}

fn infer_symbol_kind(symbol: &str, info: Option<&scip_proto::SymbolInformation>) -> SymbolKind {
    if let Some(i) = info {
        match i.kind {
            symbol_info_kind::CLASS => return SymbolKind::Class,
            symbol_info_kind::CONSTANT => return SymbolKind::Const,
            symbol_info_kind::ENUM => return SymbolKind::Enum,
            symbol_info_kind::FUNCTION => return SymbolKind::Function,
            symbol_info_kind::INTERFACE => return SymbolKind::Interface,
            symbol_info_kind::MACRO => return SymbolKind::Macro,
            symbol_info_kind::METHOD | symbol_info_kind::CONSTRUCTOR => return SymbolKind::Method,
            symbol_info_kind::MODULE | symbol_info_kind::NAMESPACE | symbol_info_kind::PACKAGE => {
                return SymbolKind::Module;
            }
            symbol_info_kind::STRUCT => return SymbolKind::Struct,
            symbol_info_kind::TRAIT => return SymbolKind::Trait,
            symbol_info_kind::TYPE_ALIAS => return SymbolKind::TypeAlias,
            symbol_info_kind::VARIABLE => return SymbolKind::Var,
            _ => {}
        }
    }
    if symbol.ends_with("().") {
        if symbol.contains('#') {
            SymbolKind::Method
        } else {
            SymbolKind::Function
        }
    } else if symbol.ends_with('#') {
        SymbolKind::Class
    } else if symbol.ends_with('/') {
        SymbolKind::Module
    } else if symbol.ends_with('.') {
        SymbolKind::Var
    } else {
        SymbolKind::Other
    }
}

fn parse_scip_symbol_names(
    symbol: &str,
    info: Option<&scip_proto::SymbolInformation>,
) -> (String, String, Option<String>) {
    // Global SCIP symbols have 5 space-separated fields:
    // `<scheme> <manager> <package> <version> <descriptors>`
    let descriptors = symbol.splitn(5, ' ').nth(4).unwrap_or(symbol);
    let cleaned = descriptors
        .replace("().", "")
        .replace(['#', '/'], ".")
        .trim_matches('.')
        .trim_matches('`')
        .to_string();

    let parts: Vec<&str> = cleaned
        .split('.')
        .map(|p| p.trim_matches('`'))
        .filter(|p| !p.is_empty())
        .collect();

    let display = info
        .map(|i| i.display_name.trim())
        .filter(|s| !s.is_empty());

    let name = display
        .map(ToString::to_string)
        .or_else(|| parts.last().map(|s| (*s).to_string()))
        .unwrap_or_else(|| symbol.to_string());

    if parts.len() >= 2 {
        let parent = parts[parts.len() - 2].to_string();
        let qualified = format!("{parent}.{name}");
        (name, qualified, Some(parent))
    } else {
        let qualified = name.clone();
        (name, qualified, None)
    }
}
