//! Source language, Markdown, and SCIP parsing interfaces and native backends.

pub mod citations;
pub mod markdown;
pub mod registry;
pub mod scip;
pub mod treesitter;
pub mod uses;

use intel_proto::{CitationSite, DocSection, EdgeRecord, SymbolRecord};
use thiserror::Error;

pub use citations::CitationExtractor;
pub use markdown::{
    github_slug, resolve_doc_metadata, simple_glob_match, DefaultMarkdownExtractor,
};
pub use registry::ParserRegistry;
pub use scip::{encode_scip_index, scip_proto, symbol_info_kind, symbol_role, DefaultScipIngester};
pub use treesitter::{trailing_ident_segment, SupportedLanguage, TreeSitterExtractor};
pub use uses::{Behind, MatchSite, NameUse, UseKind, Wildcard};

#[derive(Debug, Error)]
pub enum ParseError {
    #[error("unsupported language: {0}")]
    UnsupportedLanguage(String),
    #[error("parse failure in {path}: {message}")]
    Syntax { path: String, message: String },
    #[error("invalid SCIP payload: {0}")]
    Scip(String),
    #[error("I/O error: {0}")]
    Io(#[from] std::io::Error),
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ImportAlias {
    pub alias: String,
    pub target: String,
    pub line: u32,
}

#[derive(Debug, Clone, Default)]
pub struct ParsedFile {
    pub path: String,
    pub language: String,
    pub blob_sha: Option<String>,
    pub symbols: Vec<SymbolRecord>,
    pub edges: Vec<EdgeRecord>,
    pub citations: Vec<CitationSite>,
    pub imports: Vec<ImportAlias>,
    /// What a script exports: the target is `module::name` of another file, `::name` of its own.
    pub exports: Vec<ImportAlias>,
}

#[derive(Debug, Clone, Default)]
pub struct ScipBatch {
    pub symbols: Vec<SymbolRecord>,
    pub edges: Vec<EdgeRecord>,
}

/// Tree-sitter or syntax extractor for a single programming language.
pub trait LanguageExtractor: Send + Sync {
    fn language(&self) -> &'static str;
    fn extensions(&self) -> &'static [&'static str];
    fn parse_source(
        &self,
        path: &str,
        source: &str,
        blob_sha: Option<&str>,
    ) -> Result<ParsedFile, ParseError>;
    /// The file and every place in it where `name` stands.
    fn parse_uses(
        &self,
        path: &str,
        source: &str,
        name: &str,
    ) -> Result<(ParsedFile, Vec<NameUse>), ParseError>;
}

/// Deterministic Markdown heading-tree extractor (`#`..`######`, `§N.M`, `#slug`).
pub trait MarkdownExtractor: Send + Sync {
    fn parse_markdown(
        &self,
        path: &str,
        source: &str,
        weight: u32,
        retired: bool,
        blob_sha: Option<&str>,
    ) -> Result<Vec<DocSection>, ParseError>;
}

/// Batch SCIP protobuf ingester upgrading edges to `EdgeConfidence::Scip`.
pub trait ScipIngester: Send + Sync {
    fn ingest_scip(&self, bytes: &[u8]) -> Result<ScipBatch, ParseError>;
}

/// Placeholder parser stub preserved for backward compatibility.
#[derive(Debug, Default)]
pub struct StubParser;

impl MarkdownExtractor for StubParser {
    fn parse_markdown(
        &self,
        _path: &str,
        _source: &str,
        _weight: u32,
        _retired: bool,
        _blob_sha: Option<&str>,
    ) -> Result<Vec<DocSection>, ParseError> {
        Ok(Vec::new())
    }
}
