//! Shared SQLite index + synchronous live worktree overlay.

mod deadline;
pub mod git;
pub mod ledger;
pub mod overlay;
pub mod schema;
pub mod sqlite;
pub mod traits;

use std::path::Path;

use intel_proto::{
    CommitRecord, DocSection, EdgeRecord, IndexState, LedgerRecord, SourceSlice, SymbolRecord,
};
use thiserror::Error;

pub use deadline::{check_deadline, current_deadline, within_deadline_ms, DeadlineScope};
pub use intel_parse::trailing_ident_segment;
pub use schema::{
    cosine_similarity, decode_vector, encode_vector, resolve_db_path, SCHEMA_VERSION,
};
pub use sqlite::{RpcOverlayGuard, SqliteIndexStore};
pub use traits::{
    EmbedChunk, EmbeddingMatch, EmbeddingRecord, EmbeddingStore, VectorEncoding,
    VerifiedCacheEntry, VerifiedCacheStore,
};

#[derive(Debug, Error)]
pub enum StoreError {
    #[error("index not ready: {0}")]
    IndexNotReady(String),
    #[error("not found: {0}")]
    NotFound(String),
    #[error("parse error: {0}")]
    Parse(#[from] intel_parse::ParseError),
    #[error("storage backend error: {0}")]
    Backend(String),
    #[error("I/O error: {0}")]
    Io(#[from] std::io::Error),
    #[error("the request deadline passed")]
    DeadlineExceeded,
}

/// Identifies the shared base index (`repo_common_dir`) and the caller's live
/// checkout (`worktree_dir`) whose dirty/branch files shadow `master`.
#[derive(Debug, Clone, PartialEq, Eq, Hash)]
pub struct WorktreeScope {
    pub repo_common_dir: String,
    pub worktree_dir: String,
}

impl WorktreeScope {
    pub fn new(repo_common_dir: impl Into<String>, worktree_dir: impl Into<String>) -> Self {
        Self {
            repo_common_dir: repo_common_dir.into(),
            worktree_dir: worktree_dir.into(),
        }
    }
}

/// Aggregated structural repository statistics used by `aira_docs --op map`.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct RepoMapStats {
    pub files_total: usize,
    pub symbols_total: usize,
    pub edges_total: usize,
    pub doc_sections_total: usize,
    pub embeddings_total: usize,
    pub languages: Vec<(String, usize)>,
    pub file_symbol_counts: Vec<(String, usize)>,
    pub doc_section_counts: Vec<(String, usize)>,
}

/// Read-only query surface consumed by `intel-tools`, `intel-log`, `intel-verify`,
/// and `intel-scout`. Implementations must apply the caller worktree's live overlay
/// synchronously before returning rows.
pub trait IndexStore: Send + Sync {
    fn index_state(&self, scope: &WorktreeScope) -> Result<IndexState, StoreError>;

    fn symbols_in_file(
        &self,
        scope: &WorktreeScope,
        path: &str,
    ) -> Result<Vec<SymbolRecord>, StoreError>;

    fn find_symbols(
        &self,
        scope: &WorktreeScope,
        query: &str,
        limit: usize,
    ) -> Result<Vec<SymbolRecord>, StoreError>;

    fn edges_from(&self, scope: &WorktreeScope, src: &str) -> Result<Vec<EdgeRecord>, StoreError>;

    fn edges_to(&self, scope: &WorktreeScope, dst: &str) -> Result<Vec<EdgeRecord>, StoreError>;

    fn doc_sections(
        &self,
        scope: &WorktreeScope,
        path: &str,
    ) -> Result<Vec<DocSection>, StoreError>;

    fn search_docs(
        &self,
        scope: &WorktreeScope,
        query: &str,
        limit: usize,
    ) -> Result<Vec<DocSection>, StoreError>;

    fn ledger_entry(
        &self,
        scope: &WorktreeScope,
        id: &str,
    ) -> Result<Option<LedgerRecord>, StoreError>;

    fn recent_commits(
        &self,
        scope: &WorktreeScope,
        path: Option<&str>,
        limit: usize,
    ) -> Result<Vec<CommitRecord>, StoreError>;

    fn read_worktree_lines(
        &self,
        scope: &WorktreeScope,
        path: &str,
        start_line: u32,
        end_line: u32,
    ) -> Result<SourceSlice, StoreError>;

    /// Finds matching file paths for a natural-language or path query.
    fn find_files(
        &self,
        _scope: &WorktreeScope,
        _query: &str,
        _limit: usize,
    ) -> Result<Vec<String>, StoreError> {
        Ok(Vec::new())
    }

    /// Returns aggregated file, symbol, edge, doc, and embedding counts for `docs --op map`.
    fn repo_map_stats(&self, _scope: &WorktreeScope) -> Result<RepoMapStats, StoreError> {
        Ok(RepoMapStats::default())
    }

    /// Counts distinct symbol definitions sharing `short_name` across the repo (base + live overlay).
    fn count_same_name_definitions(
        &self,
        _scope: &WorktreeScope,
        _short_name: &str,
    ) -> Result<usize, StoreError> {
        Ok(0)
    }

    /// The symbols with this id, qualified name or name, in the order of the files.
    fn symbols_named(
        &self,
        scope: &WorktreeScope,
        key: &str,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        let mut found = self.find_symbols(scope, key, 32)?;
        found.retain(|s| s.id == key || s.qualified_name == key || s.name == key);
        Ok(found)
    }

    /// The symbols whose name or qualified name passes `keep`, in the files of the directory `dir`
    /// (all files if it is empty). Looks at every name there. No order.
    fn symbols_matching(
        &self,
        _scope: &WorktreeScope,
        _dir: &str,
        _keep: &dyn Fn(&str) -> bool,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        Ok(Vec::new())
    }

    /// The indexed files in the directory `dir` and below it, sorted.
    fn files_under(&self, _scope: &WorktreeScope, _dir: &str) -> Result<Vec<String>, StoreError> {
        Ok(Vec::new())
    }

    /// Whether `path` is a file of the index, seen through the worktree overlay.
    fn is_indexed_file(&self, scope: &WorktreeScope, path: &str) -> Result<bool, StoreError> {
        Ok(!self.symbols_in_file(scope, path)?.is_empty())
    }
}

/// Write/sync surface for building and refreshing the shared base index.
pub trait IndexWriter: Send + Sync {
    fn sync(&mut self, scope: &WorktreeScope, force: bool) -> Result<IndexState, StoreError>;

    fn ingest_scip_file(
        &mut self,
        scope: &WorktreeScope,
        scip_path: &Path,
    ) -> Result<usize, StoreError>;
}

/// Compilable stub store returning `IndexState::missing()` and empty results.
#[derive(Debug, Default)]
pub struct StubStore;

impl IndexStore for StubStore {
    fn index_state(&self, _scope: &WorktreeScope) -> Result<IndexState, StoreError> {
        Ok(IndexState::missing())
    }

    fn symbols_in_file(
        &self,
        _scope: &WorktreeScope,
        _path: &str,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        Ok(Vec::new())
    }

    fn find_symbols(
        &self,
        _scope: &WorktreeScope,
        _query: &str,
        _limit: usize,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        Ok(Vec::new())
    }

    fn edges_from(
        &self,
        _scope: &WorktreeScope,
        _src: &str,
    ) -> Result<Vec<EdgeRecord>, StoreError> {
        Ok(Vec::new())
    }

    fn edges_to(&self, _scope: &WorktreeScope, _dst: &str) -> Result<Vec<EdgeRecord>, StoreError> {
        Ok(Vec::new())
    }

    fn doc_sections(
        &self,
        _scope: &WorktreeScope,
        _path: &str,
    ) -> Result<Vec<DocSection>, StoreError> {
        Ok(Vec::new())
    }

    fn search_docs(
        &self,
        _scope: &WorktreeScope,
        _query: &str,
        _limit: usize,
    ) -> Result<Vec<DocSection>, StoreError> {
        Ok(Vec::new())
    }

    fn ledger_entry(
        &self,
        _scope: &WorktreeScope,
        _id: &str,
    ) -> Result<Option<LedgerRecord>, StoreError> {
        Ok(None)
    }

    fn recent_commits(
        &self,
        _scope: &WorktreeScope,
        _path: Option<&str>,
        _limit: usize,
    ) -> Result<Vec<CommitRecord>, StoreError> {
        Ok(Vec::new())
    }

    fn read_worktree_lines(
        &self,
        _scope: &WorktreeScope,
        path: &str,
        _start_line: u32,
        _end_line: u32,
    ) -> Result<SourceSlice, StoreError> {
        Err(StoreError::NotFound(path.to_string()))
    }
}
