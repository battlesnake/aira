//! Additive storage traits and types for embeddings and verified scout cache.

use std::collections::BTreeMap;

use crate::{StoreError, WorktreeScope};

/// Storage precision for vectors persisted in SQLite `embeddings`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum VectorEncoding {
    #[default]
    F32,
    F16,
}

impl VectorEncoding {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::F32 => "f32",
            Self::F16 => "f16",
        }
    }

    pub fn from_str_lossy(s: &str) -> Self {
        match s {
            "f16" => Self::F16,
            _ => Self::F32,
        }
    }
}

/// Redacted text chunk eligible for incremental vector embedding into SQLite.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EmbedChunk {
    pub item_id: String,
    pub kind: String,
    pub path: String,
    pub blob_sha: String,
    pub text: String,
}

/// Persisted vector embedding keyed by symbol/doc/commit ID.
#[derive(Debug, Clone, PartialEq)]
pub struct EmbeddingRecord {
    pub key: String,
    pub kind: String,
    pub path: Option<String>,
    pub blob_sha: Option<String>,
    pub model: String,
    pub encoding: VectorEncoding,
    pub vector: Vec<f32>,
}

/// Ranked cosine-similarity hit returned by [`EmbeddingStore::search_embeddings`].
#[derive(Debug, Clone, PartialEq)]
pub struct EmbeddingMatch {
    pub key: String,
    /// Canonical RRF fusion key (`doc:<path>:<start_line>:<slug>`, `ledger:<id>`, `sym:<file>:<start_line>:<id>`).
    pub canonical_key: String,
    pub kind: String,
    pub path: Option<String>,
    pub blob_sha: Option<String>,
    pub model: String,
    pub start_line: u32,
    pub end_line: u32,
    pub title: Option<String>,
    pub snippet: Option<String>,
    pub score: f32,
}

/// Cached verified `aira_scout` brief keyed by query + scope hash and bound to
/// cited file blob SHAs for automatic invalidation.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VerifiedCacheEntry {
    pub key: String,
    /// Map of `relative_path -> git_blob_sha` cited by the cached brief.
    pub cited_blobs: BTreeMap<String, String>,
    pub brief_json: String,
    pub created_at: i64,
}

/// Vector embedding read/write/cosine-search surface consumed by `intel-scout`.
pub trait EmbeddingStore: Send + Sync {
    fn upsert_embedding(
        &self,
        scope: &WorktreeScope,
        record: &EmbeddingRecord,
    ) -> Result<(), StoreError>;

    fn get_embedding(
        &self,
        scope: &WorktreeScope,
        key: &str,
    ) -> Result<Option<EmbeddingRecord>, StoreError>;

    fn search_embeddings(
        &self,
        scope: &WorktreeScope,
        query_vec: &[f32],
        kind: Option<&str>,
        limit: usize,
    ) -> Result<Vec<EmbeddingMatch>, StoreError>;

    fn search_embeddings_for_model(
        &self,
        scope: &WorktreeScope,
        query_vec: &[f32],
        kind: Option<&str>,
        model_filter: Option<&str>,
        limit: usize,
    ) -> Result<Vec<EmbeddingMatch>, StoreError> {
        let _ = model_filter;
        self.search_embeddings(scope, query_vec, kind, limit)
    }

    fn delete_embeddings_for_path(
        &self,
        scope: &WorktreeScope,
        path: &str,
    ) -> Result<usize, StoreError>;
}

/// Verified scout brief cache with blob-SHA invalidation.
pub trait VerifiedCacheStore: Send + Sync {
    fn get_verified_cache(
        &self,
        scope: &WorktreeScope,
        key: &str,
    ) -> Result<Option<VerifiedCacheEntry>, StoreError>;

    fn put_verified_cache(
        &self,
        scope: &WorktreeScope,
        entry: &VerifiedCacheEntry,
    ) -> Result<(), StoreError>;

    fn invalidate_verified_cache_by_blob(
        &self,
        scope: &WorktreeScope,
        blob_sha: &str,
    ) -> Result<usize, StoreError>;

    fn invalidate_verified_cache_by_path(
        &self,
        scope: &WorktreeScope,
        path: &str,
    ) -> Result<usize, StoreError>;
}
