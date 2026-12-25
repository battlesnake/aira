//! Hybrid retrieval: FTS5 (`IndexStore`) + in-memory f16/f32 cosine vector search
//! fused via Reciprocal Rank Fusion (RRF), optional cross-encoder rerank, and
//! deterministic secret redaction on all slices before LLM ingestion.

use std::collections::{BTreeMap, HashMap, HashSet};
use std::fs;
use std::path::Path;
use std::sync::RwLock;
use std::time::Instant;

use intel_proto::{
    cosine_similarity, glob_matches, is_fts_stop_word, normalize_rel_path, redact_secrets_str,
    CommitRecord, DocSection, EdgeRecord, IntelConfig, LedgerRecord, SourceSlice, SymbolRecord,
};
use intel_store::{IndexStore, StoreError, WorktreeScope};
use intel_verify::resolve_worktree_path;
use serde::{Deserialize, Serialize};
use thiserror::Error;

pub use intel_proto::{f16_to_f32, f32_to_f16};

use crate::http::{HttpError, LocalGpuClient};

/// Standard Reciprocal Rank Fusion constant (`k = 60`).
pub const RRF_K: f32 = 60.0;

#[derive(Debug, Error)]
pub enum RetrievalError {
    #[error("store error: {0}")]
    Store(#[from] StoreError),
    #[error("http error: {0}")]
    Http(#[from] HttpError),
}

// ---------------------------------------------------------------------------
// Cosine similarity helpers delegating to canonical `intel_proto` math
// ---------------------------------------------------------------------------

pub fn cosine_similarity_f32(a: &[f32], b: &[f32]) -> f32 {
    cosine_similarity(a, b)
}

pub fn cosine_similarity_f16(query_f32: &[f32], doc_f16: &[u16]) -> f32 {
    if query_f32.is_empty() || query_f32.len() != doc_f16.len() {
        return 0.0;
    }
    let decoded: Vec<f32> = doc_f16.iter().copied().map(f16_to_f32).collect();
    cosine_similarity(query_f32, &decoded)
}

// ---------------------------------------------------------------------------
// EmbeddingProvider, RerankProvider, VectorIndex Traits
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct VectorItem {
    pub id: String,
    pub path: String,
    pub start_line: u32,
    pub end_line: u32,
    pub kind: String,
    pub preview: String,
}

#[derive(Debug, Clone, PartialEq)]
pub struct ScoredVectorHit {
    pub item: VectorItem,
    pub score: f32,
}

#[derive(Debug, Clone, PartialEq)]
pub struct RerankScore {
    pub index: usize,
    pub score: f32,
}

/// Pluggable embedding provider (implemented by local GPU HTTP client or Wave 2 store).
pub trait EmbeddingProvider: Send + Sync {
    fn embed(&self, texts: &[String], deadline: Instant) -> Result<Vec<Vec<f32>>, RetrievalError>;
}

/// Optional cross-encoder reranker trait.
pub trait RerankProvider: Send + Sync {
    fn rerank(
        &self,
        query: &str,
        documents: &[String],
        top_n: usize,
        deadline: Instant,
    ) -> Result<Vec<RerankScore>, RetrievalError>;
}

/// Pluggable vector index supporting f16 and f32 embeddings (Wave 2 `SqliteIndexStore`
/// can implement this directly over persisted SQLite blobs).
pub trait VectorIndex: Send + Sync {
    fn upsert_f32(&self, item: VectorItem, vector: &[f32]);
    fn upsert_f16(&self, item: VectorItem, vector_f16: &[u16]);
    fn search(
        &self,
        query_vec: &[f32],
        top_k: usize,
        scope_glob: Option<&str>,
    ) -> Vec<ScoredVectorHit>;
    fn len(&self) -> usize;
    fn is_empty(&self) -> bool {
        self.len() == 0
    }
}

/// HTTP-backed embedding & rerank provider talking strictly to loopback `embed_url`.
#[derive(Debug, Clone)]
pub struct HttpEmbeddingProvider {
    client: LocalGpuClient,
}

impl HttpEmbeddingProvider {
    pub fn new(client: LocalGpuClient) -> Self {
        Self { client }
    }

    pub fn client(&self) -> &LocalGpuClient {
        &self.client
    }

    pub fn resolve_embed_model(&self, deadline: Instant) -> Result<String, RetrievalError> {
        Ok(self.client.resolve_embed_model(deadline)?)
    }

    pub fn embed_with_model(
        &self,
        model: &str,
        texts: &[String],
        deadline: Instant,
    ) -> Result<(Vec<Vec<f32>>, String), RetrievalError> {
        Ok(self.client.embeddings_with_model(model, texts, deadline)?)
    }
}

impl EmbeddingProvider for HttpEmbeddingProvider {
    fn embed(&self, texts: &[String], deadline: Instant) -> Result<Vec<Vec<f32>>, RetrievalError> {
        Ok(self.client.embeddings(texts, deadline)?)
    }
}

impl RerankProvider for HttpEmbeddingProvider {
    fn rerank(
        &self,
        query: &str,
        documents: &[String],
        top_n: usize,
        deadline: Instant,
    ) -> Result<Vec<RerankScore>, RetrievalError> {
        let results = self.client.rerank(query, documents, top_n, deadline)?;
        Ok(results
            .into_iter()
            .map(|r| RerankScore {
                index: r.index,
                score: r.relevance_score,
            })
            .collect())
    }
}

#[derive(Debug, Clone)]
enum StoredVector {
    F32(Vec<f32>),
    F16(Vec<u16>),
}

#[derive(Debug, Clone)]
struct VectorEntry {
    item: VectorItem,
    vector: StoredVector,
}

/// Thread-safe in-memory vector index supporting both `f16` (compact 2B/dim)
/// and `f32` cosine similarity search.
#[derive(Debug, Default)]
pub struct InMemoryVectorIndex {
    store_as_f16: bool,
    entries: RwLock<BTreeMap<String, VectorEntry>>,
}

impl InMemoryVectorIndex {
    pub fn new_f16() -> Self {
        Self {
            store_as_f16: true,
            entries: RwLock::new(BTreeMap::new()),
        }
    }

    pub fn new_f32() -> Self {
        Self {
            store_as_f16: false,
            entries: RwLock::new(BTreeMap::new()),
        }
    }
}

impl VectorIndex for InMemoryVectorIndex {
    fn upsert_f32(&self, item: VectorItem, vector: &[f32]) {
        let stored = if self.store_as_f16 {
            StoredVector::F16(vector.iter().copied().map(f32_to_f16).collect())
        } else {
            StoredVector::F32(vector.to_vec())
        };
        let mut guard = self.entries.write().expect("vector index lock");
        guard.insert(
            item.id.clone(),
            VectorEntry {
                item,
                vector: stored,
            },
        );
    }

    fn upsert_f16(&self, item: VectorItem, vector_f16: &[u16]) {
        let mut guard = self.entries.write().expect("vector index lock");
        guard.insert(
            item.id.clone(),
            VectorEntry {
                item,
                vector: StoredVector::F16(vector_f16.to_vec()),
            },
        );
    }

    fn search(
        &self,
        query_vec: &[f32],
        top_k: usize,
        scope_glob: Option<&str>,
    ) -> Vec<ScoredVectorHit> {
        let guard = self.entries.read().expect("vector index lock");
        let mut hits: Vec<ScoredVectorHit> = guard
            .values()
            .filter(|entry| path_in_scope(&entry.item.path, scope_glob))
            .map(|entry| {
                let score = match &entry.vector {
                    StoredVector::F32(v) => cosine_similarity_f32(query_vec, v),
                    StoredVector::F16(v) => cosine_similarity_f16(query_vec, v),
                };
                ScoredVectorHit {
                    item: entry.item.clone(),
                    score,
                }
            })
            .collect();

        hits.sort_by(|a, b| {
            b.score
                .total_cmp(&a.score)
                .then_with(|| a.item.id.cmp(&b.item.id))
        });
        hits.truncate(top_k);
        hits
    }

    fn len(&self) -> usize {
        self.entries.read().expect("vector index lock").len()
    }
}

// ---------------------------------------------------------------------------
// Hybrid Retrieval + Reciprocal Rank Fusion (RRF)
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, PartialEq)]
pub struct FusedCandidate {
    pub key: String,
    pub path: String,
    pub start_line: u32,
    pub end_line: u32,
    pub source_kind: String,
    pub title: String,
    pub snippet: String,
    pub rrf_score: f32,
    pub retired: bool,
}

#[derive(Debug, Clone, Default)]
pub struct RetrievalBundle {
    pub candidates: Vec<FusedCandidate>,
    pub symbols: Vec<SymbolRecord>,
    pub docs: Vec<DocSection>,
    pub edges: Vec<EdgeRecord>,
    pub ledger_entries: Vec<LedgerRecord>,
    pub commits: Vec<CommitRecord>,
    pub slices: Vec<SourceSlice>,
    pub test_targets: Vec<String>,
    pub retired_warnings: Vec<String>,
    pub notes: Vec<String>,
}

/// Fuses multiple ranked lists of item keys using Reciprocal Rank Fusion (`k = 60`).
pub fn rrf_fuse_keys(ranked_lists: &[Vec<String>], k: f32) -> Vec<(String, f32)> {
    let mut scores: HashMap<String, f32> = HashMap::new();
    for list in ranked_lists {
        let mut seen = HashSet::new();
        for (idx, key) in list.iter().enumerate() {
            if !seen.insert(key.as_str()) {
                continue;
            }
            let rank = (idx + 1) as f32;
            *scores.entry(key.clone()).or_insert(0.0) += 1.0 / (k + rank);
        }
    }
    let mut out: Vec<(String, f32)> = scores.into_iter().collect();
    out.sort_by(|a, b| b.1.total_cmp(&a.1).then_with(|| a.0.cmp(&b.0)));
    out
}

/// Runs deterministic FTS5 retrieval from [`IndexStore`], optionally fuses with
/// vector search (`EmbeddingProvider` + `VectorIndex`) via RRF, optionally
/// reranks via `RerankProvider`, and redacts all secrets on every returned slice.
#[allow(clippy::too_many_arguments)]
pub fn retrieve_hybrid(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    config: &IntelConfig,
    question: &str,
    scope_glob: Option<&str>,
    embedding_provider: Option<&dyn EmbeddingProvider>,
    vector_index: Option<&dyn VectorIndex>,
    rerank_provider: Option<&dyn RerankProvider>,
    deadline: Instant,
) -> Result<RetrievalBundle, RetrievalError> {
    let mut bundle = RetrievalBundle::default();
    let query_terms = extract_search_terms(question);

    // 1. FTS5 symbol search (stop-word-stripped multi-term query + top extracted identifiers).
    let mut symbol_map: BTreeMap<String, SymbolRecord> = BTreeMap::new();
    let mut symbol_rank_keys: Vec<String> = Vec::new();
    let mut collect_symbols = |q: &str, limit: usize| -> Result<(), RetrievalError> {
        if Instant::now() >= deadline {
            return Ok(());
        }
        for sym in store.find_symbols(scope, q, limit)? {
            if !path_in_scope(&sym.file, scope_glob) {
                continue;
            }
            let key = format!("sym:{}:{}:{}", sym.file, sym.start_line, sym.id);
            if let std::collections::btree_map::Entry::Vacant(e) = symbol_map.entry(key) {
                symbol_rank_keys.push(e.key().clone());
                e.insert(sym);
            }
        }
        Ok(())
    };
    if query_terms.is_empty() {
        collect_symbols(question, 15)?;
    } else if query_terms.len() == 1 {
        collect_symbols(&query_terms[0], 15)?;
    } else {
        collect_symbols(question, 15)?;
        for term in query_terms.iter().take(3) {
            collect_symbols(term, 8)?;
        }
    }

    // 2. FTS5 doc search.
    let mut doc_map: BTreeMap<String, DocSection> = BTreeMap::new();
    let mut doc_rank_keys: Vec<String> = Vec::new();
    let mut collect_docs = |q: &str, limit: usize| -> Result<(), RetrievalError> {
        if Instant::now() >= deadline {
            return Ok(());
        }
        for sec in store.search_docs(scope, q, limit)? {
            if !path_in_scope(&sec.path, scope_glob) {
                continue;
            }
            let key = format!("doc:{}:{}:{}", sec.path, sec.start_line, sec.slug);
            if let std::collections::btree_map::Entry::Vacant(e) = doc_map.entry(key) {
                doc_rank_keys.push(e.key().clone());
                e.insert(sec);
            }
        }
        Ok(())
    };
    if query_terms.is_empty() {
        collect_docs(question, 12)?;
    } else if query_terms.len() == 1 {
        collect_docs(&query_terms[0], 12)?;
    } else {
        collect_docs(question, 12)?;
        for term in query_terms.iter().take(3) {
            collect_docs(term, 6)?;
        }
    }

    // 2b. File-path lane (`IndexStore::find_files`) fused into RRF alongside symbols & docs.
    let mut file_map: BTreeMap<String, String> = BTreeMap::new();
    let mut file_rank_keys: Vec<String> = Vec::new();
    let mut collect_files = |q: &str, limit: usize| -> Result<(), RetrievalError> {
        if Instant::now() >= deadline {
            return Ok(());
        }
        for raw_path in store.find_files(scope, q, limit)? {
            let norm = normalize_rel_path(&raw_path);
            if norm.is_empty() || !path_in_scope(&norm, scope_glob) {
                continue;
            }
            let key = format!("file:{norm}");
            if let std::collections::btree_map::Entry::Vacant(e) = file_map.entry(key) {
                file_rank_keys.push(e.key().clone());
                e.insert(norm);
            }
        }
        Ok(())
    };
    if query_terms.is_empty() {
        collect_files(question, 12)?;
    } else if query_terms.len() == 1 {
        collect_files(&query_terms[0], 12)?;
    } else {
        collect_files(question, 12)?;
        for term in query_terms.iter().take(3) {
            collect_files(term, 6)?;
        }
    }

    // 3. Recent commits.
    let commits = store.recent_commits(scope, None, 10)?;
    let mut commit_rank_keys: Vec<String> = Vec::new();
    let mut commit_map: BTreeMap<String, CommitRecord> = BTreeMap::new();
    for c in commits {
        let matching_file = c
            .files
            .iter()
            .find(|f| path_in_scope(f, scope_glob))
            .cloned();
        if scope_glob.is_some() && matching_file.is_none() {
            continue;
        }
        let key = format!("commit:{}", c.sha);
        if let std::collections::btree_map::Entry::Vacant(e) = commit_map.entry(key) {
            commit_rank_keys.push(e.key().clone());
            e.insert(c);
        }
    }

    // 3b. Explicit ledger IDs mentioned in the question (canonical key `ledger:<id>`
    //     so text + vector ledger hits fuse and reinforce in RRF).
    let mut ledger_rank_keys: Vec<String> = Vec::new();
    let mut ledger_map: BTreeMap<String, LedgerRecord> = BTreeMap::new();
    for id in extract_ledger_ids(question) {
        if let Some(rec) = store.ledger_entry(scope, &id)? {
            if !path_in_scope(&rec.file, scope_glob) {
                continue;
            }
            let key = format!("ledger:{}", rec.id);
            if let std::collections::btree_map::Entry::Vacant(e) = ledger_map.entry(key) {
                ledger_rank_keys.push(e.key().clone());
                e.insert(rec);
            }
        }
    }

    // 4. Optional vector search (fails gracefully if embed server is down/timed out).
    //    Vector hits are mapped onto the EXACT canonical key namespace used by FTS5
    //    lanes (`doc:<path>:<start_line>:<slug>`, `ledger:<id>`, `sym:<file>:<start_line>:<id>`)
    //    so overlapping text + vector hits genuinely fuse and reinforce in RRF.
    let mut vector_rank_keys: Vec<String> = Vec::new();
    let mut vector_map: BTreeMap<String, VectorItem> = BTreeMap::new();
    let worktree_root = Path::new(&scope.worktree_dir);
    if let (Some(embedder), Some(vindex)) = (embedding_provider, vector_index) {
        if !vindex.is_empty() && Instant::now() < deadline {
            match embedder.embed(&[redact_secrets_str(question)], deadline) {
                Ok(mut vecs) => {
                    if let Some(qvec) = vecs.pop() {
                        for hit in vindex.search(&qvec, 20, scope_glob) {
                            if hit.score <= 0.0 {
                                continue;
                            }
                            if let Some(canonical_key) = canonicalize_vector_hit(
                                store,
                                scope,
                                worktree_root,
                                scope_glob,
                                hit.item,
                                &mut symbol_map,
                                &mut doc_map,
                                &mut ledger_map,
                                &mut vector_map,
                            )? {
                                vector_rank_keys.push(canonical_key);
                            }
                        }
                    }
                }
                Err(err) => {
                    bundle
                        .notes
                        .push(format!("vector search skipped ({err}); using FTS5 only"));
                }
            }
        }
    }

    // 5. Reciprocal Rank Fusion.
    let ranked_lists = vec![
        symbol_rank_keys,
        doc_rank_keys,
        file_rank_keys,
        ledger_rank_keys,
        commit_rank_keys,
        vector_rank_keys,
    ];
    let fused_keys = rrf_fuse_keys(&ranked_lists, RRF_K);

    let mut candidates: Vec<FusedCandidate> = Vec::new();
    let mut seen_edges: HashSet<(String, String, String)> = HashSet::new();
    let mut seen_ledger_ids: HashSet<String> = HashSet::new();
    let mut test_targets: HashSet<String> = HashSet::new();

    const MAX_BUNDLE_EDGES: usize = 64;
    for (key, rrf_score) in fused_keys.into_iter().take(24) {
        if Instant::now() >= deadline {
            break;
        }
        if let Some(sym) = symbol_map.get(&key) {
            let slice_text = read_redacted_slice(
                store,
                scope,
                worktree_root,
                &sym.file,
                sym.start_line,
                sym.end_line,
            );
            if sym.is_test
                && resolve_worktree_path(worktree_root, &sym.file).is_some_and(|p| p.exists())
            {
                test_targets.insert(normalize_rel_path(&sym.file));
            }
            if bundle.edges.len() < MAX_BUNDLE_EDGES {
                for e in store.edges_from(scope, &sym.qualified_name)? {
                    let triple = (e.src.clone(), e.dst.clone(), e.kind.clone());
                    if seen_edges.insert(triple) {
                        bundle.edges.push(e);
                        if bundle.edges.len() >= MAX_BUNDLE_EDGES {
                            break;
                        }
                    }
                }
            }
            if bundle.edges.len() < MAX_BUNDLE_EDGES
                && !sym.id.is_empty()
                && sym.id != sym.qualified_name
            {
                for e in store.edges_from(scope, &sym.id)? {
                    let triple = (e.src.clone(), e.dst.clone(), e.kind.clone());
                    if seen_edges.insert(triple) {
                        bundle.edges.push(e);
                        if bundle.edges.len() >= MAX_BUNDLE_EDGES {
                            break;
                        }
                    }
                }
            }
            let snippet = slice_text
                .as_ref()
                .map(|s| s.content.clone())
                .unwrap_or_else(|| {
                    redact_secrets_str(sym.signature.as_deref().unwrap_or(&sym.qualified_name))
                });
            if let Some(sl) = slice_text {
                bundle.slices.push(sl);
            }
            bundle.symbols.push(sym.clone());
            candidates.push(FusedCandidate {
                key,
                path: normalize_rel_path(&sym.file),
                start_line: sym.start_line.max(1),
                end_line: sym.end_line.max(sym.start_line.max(1)),
                source_kind: "symbol".to_string(),
                title: redact_secrets_str(&sym.qualified_name),
                snippet,
                rrf_score,
                retired: false,
            });
        } else if let Some(doc) = doc_map.get(&key) {
            let norm_path = normalize_rel_path(&doc.path);
            let retired = doc.retired || is_path_retired_by_config(config, &norm_path);
            if retired {
                bundle.retired_warnings.push(format!(
                    "doc section {} ({}) is marked retired",
                    norm_path, doc.heading
                ));
            }
            let slice_text = read_redacted_slice(
                store,
                scope,
                worktree_root,
                &norm_path,
                doc.start_line,
                doc.end_line,
            );
            let snippet = slice_text
                .as_ref()
                .map(|s| s.content.clone())
                .unwrap_or_else(|| redact_secrets_str(&doc.heading));
            if let Some(sl) = slice_text {
                bundle.slices.push(sl);
            }
            bundle.docs.push(doc.clone());
            candidates.push(FusedCandidate {
                key,
                path: norm_path,
                start_line: doc.start_line.max(1),
                end_line: doc.end_line.max(doc.start_line.max(1)),
                source_kind: "doc".to_string(),
                title: redact_secrets_str(&doc.heading),
                snippet,
                rrf_score,
                retired,
            });
        } else if let Some(file_path) = file_map.get(&key) {
            let retired = is_path_retired_by_config(config, file_path);
            if retired {
                bundle
                    .retired_warnings
                    .push(format!("file {} is marked retired", file_path));
            }
            let slice_text = read_redacted_slice(store, scope, worktree_root, file_path, 1, 20);
            let (end_line, snippet) = match slice_text {
                Some(sl) => {
                    let end = sl.end_line.max(1);
                    let content = sl.content.clone();
                    bundle.slices.push(sl);
                    (end, content)
                }
                None => (1, file_path.clone()),
            };
            candidates.push(FusedCandidate {
                key,
                path: file_path.clone(),
                start_line: 1,
                end_line,
                source_kind: "file".to_string(),
                title: file_path.clone(),
                snippet,
                rrf_score,
                retired,
            });
        } else if let Some(commit) = commit_map.get(&key) {
            for lid in &commit.ledger_ids {
                if seen_ledger_ids.insert(lid.clone()) {
                    if let Some(rec) = store.ledger_entry(scope, lid)? {
                        if intel_verify::is_dead_ledger_record(&rec) {
                            bundle.retired_warnings.push(format!(
                                "ledger {} has dead/retired status {:?}",
                                rec.id, rec.status
                            ));
                        }
                        bundle.ledger_entries.push(rec);
                    }
                }
            }
            let mut sanitized_commit = commit.clone();
            sanitized_commit.subject = redact_secrets_str(&commit.subject);
            let primary_path = commit
                .files
                .iter()
                .find(|f| path_in_scope(f, scope_glob))
                .or_else(|| commit.files.first())
                .cloned()
                .unwrap_or_default();
            bundle.commits.push(sanitized_commit.clone());
            candidates.push(FusedCandidate {
                key,
                path: normalize_rel_path(&primary_path),
                start_line: 1,
                end_line: 1,
                source_kind: "commit".to_string(),
                title: format!(
                    "{} {}",
                    sanitized_commit.short_sha, sanitized_commit.subject
                ),
                snippet: sanitized_commit.subject,
                rrf_score,
                retired: false,
            });
        } else if let Some(rec) = ledger_map.get(&key) {
            let norm_path = normalize_rel_path(&rec.file);
            let dead = intel_verify::is_dead_ledger_record(rec);
            if seen_ledger_ids.insert(rec.id.clone()) {
                if dead {
                    bundle.retired_warnings.push(format!(
                        "ledger {} has dead/retired status {:?}",
                        rec.id, rec.status
                    ));
                }
                bundle.ledger_entries.push(rec.clone());
            }
            let slice_text = read_redacted_slice(store, scope, worktree_root, &norm_path, 1, 25);
            let (end_line, snippet) = match slice_text {
                Some(sl) => {
                    let end = sl.end_line.max(1);
                    let content = sl.content.clone();
                    bundle.slices.push(sl);
                    (end, content)
                }
                None => (
                    1,
                    redact_secrets_str(rec.body_excerpt.as_deref().unwrap_or(&rec.title)),
                ),
            };
            candidates.push(FusedCandidate {
                key,
                path: norm_path,
                start_line: 1,
                end_line,
                source_kind: "ledger".to_string(),
                title: redact_secrets_str(&format!("{} [{}] {}", rec.id, rec.status, rec.title)),
                snippet,
                rrf_score,
                retired: dead,
            });
        } else if let Some(vitem) = vector_map.get(&key) {
            let norm_path = normalize_rel_path(&vitem.path);
            let retired = is_path_retired_by_config(config, &norm_path);
            let slice_text = read_redacted_slice(
                store,
                scope,
                worktree_root,
                &norm_path,
                vitem.start_line.max(1),
                vitem.end_line.max(vitem.start_line.max(1)),
            );
            let snippet = slice_text
                .as_ref()
                .map(|s| s.content.clone())
                .unwrap_or_else(|| redact_secrets_str(&vitem.preview));
            if let Some(sl) = slice_text {
                bundle.slices.push(sl);
            }
            candidates.push(FusedCandidate {
                key,
                path: norm_path,
                start_line: vitem.start_line.max(1),
                end_line: vitem.end_line.max(vitem.start_line.max(1)),
                source_kind: vitem.kind.clone(),
                title: redact_secrets_str(&vitem.id),
                snippet,
                rrf_score,
                retired,
            });
        }
    }

    // Extract any ledger IDs explicitly mentioned in the question (e.g., VR-207, AIRA-42).
    for id in extract_ledger_ids(question) {
        if seen_ledger_ids.insert(id.clone()) {
            if let Some(rec) = store.ledger_entry(scope, &id)? {
                if intel_verify::is_dead_ledger_record(&rec) {
                    bundle.retired_warnings.push(format!(
                        "ledger {} has dead/retired status {:?}",
                        rec.id, rec.status
                    ));
                }
                bundle.ledger_entries.push(rec);
            }
        }
    }

    // 6. Optional cross-encoder rerank over top fused candidates (degrades silently on error).
    if let Some(reranker) = rerank_provider {
        if candidates.len() > 1 && Instant::now() < deadline {
            let docs_for_rerank: Vec<String> = candidates
                .iter()
                .map(|c| {
                    redact_secrets_str(&format!(
                        "{} {}:{}-{} {}",
                        c.title, c.path, c.start_line, c.end_line, c.snippet
                    ))
                })
                .collect();
            match reranker.rerank(
                &redact_secrets_str(question),
                &docs_for_rerank,
                candidates.len(),
                deadline,
            ) {
                Ok(scores) if !scores.is_empty() => {
                    let mut reordered = Vec::with_capacity(candidates.len());
                    let mut used = vec![false; candidates.len()];
                    for rs in scores {
                        if rs.index < candidates.len() && !used[rs.index] {
                            used[rs.index] = true;
                            let mut c = candidates[rs.index].clone();
                            c.rrf_score = rs.score;
                            reordered.push(c);
                        }
                    }
                    for (idx, c) in candidates.into_iter().enumerate() {
                        if !used[idx] {
                            reordered.push(c);
                        }
                    }
                    candidates = reordered;
                }
                Ok(_) => {}
                Err(err) => {
                    bundle
                        .notes
                        .push(format!("rerank skipped ({err}); keeping RRF ranking"));
                }
            }
        }
    }

    bundle.candidates = candidates;
    let mut sorted_tests: Vec<String> = test_targets.into_iter().collect();
    sorted_tests.sort();
    bundle.test_targets = sorted_tests;
    Ok(bundle)
}

#[allow(clippy::too_many_arguments)]
fn canonicalize_vector_hit(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    worktree_root: &Path,
    scope_glob: Option<&str>,
    mut item: VectorItem,
    symbol_map: &mut BTreeMap<String, SymbolRecord>,
    doc_map: &mut BTreeMap<String, DocSection>,
    ledger_map: &mut BTreeMap<String, LedgerRecord>,
    vector_map: &mut BTreeMap<String, VectorItem>,
) -> Result<Option<String>, RetrievalError> {
    if item.kind == "commit" || item.id.starts_with("commit:") {
        return Ok(None);
    }

    // 1. `doc:<path>:<slug>` or `doc:<path>:<line>:<slug>` or legacy `doc:<id>`
    if let Some(rest) = item.id.strip_prefix("doc:") {
        let mut parsed_path = normalize_rel_path(&item.path);
        let mut slug_opt: Option<&str> = None;

        // Parse `doc:<path>:<line>:<slug>` vs `doc:<path>:<slug>`
        if let Some((before_slug, slug)) = rest.rsplit_once(':') {
            if !before_slug.is_empty() && !slug.is_empty() {
                slug_opt = Some(slug);
                if let Some((p, maybe_line)) = before_slug.rsplit_once(':') {
                    if !maybe_line.is_empty() && maybe_line.chars().all(|c| c.is_ascii_digit()) {
                        if parsed_path.is_empty() {
                            parsed_path = normalize_rel_path(p);
                        }
                        if item.start_line <= 1 {
                            if let Ok(ln) = maybe_line.parse::<u32>() {
                                item.start_line = ln.max(1);
                                item.end_line = item.end_line.max(item.start_line);
                            }
                        }
                    } else if parsed_path.is_empty() {
                        parsed_path = normalize_rel_path(before_slug);
                    }
                } else if parsed_path.is_empty() {
                    parsed_path = normalize_rel_path(before_slug);
                }
            }
        }

        if !parsed_path.is_empty() {
            if !path_in_scope(&parsed_path, scope_glob) {
                return Ok(None);
            }
            let sections = store.doc_sections(scope, &parsed_path)?;
            let matched_sec = if let Some(slug) = slug_opt {
                sections.into_iter().find(|s| s.slug == slug)
            } else {
                sections
                    .into_iter()
                    .find(|s| s.start_line == item.start_line)
            };

            if let Some(sec) = matched_sec {
                let key = format!("doc:{}:{}:{}", sec.path, sec.start_line, sec.slug);
                doc_map.entry(key.clone()).or_insert(sec);
                return Ok(Some(key));
            }

            if worktree_root.exists() {
                return Ok(None);
            }

            if let Some(slug) = slug_opt {
                if item.start_line <= 1 && item.end_line <= 1 {
                    return Ok(None);
                }
                let start = item.start_line.max(1);
                item.path = parsed_path.clone();
                item.start_line = start;
                item.end_line = item.end_line.max(start);
                let key = format!("doc:{parsed_path}:{start}:{slug}");
                vector_map.entry(key.clone()).or_insert(item);
                return Ok(Some(key));
            }
        } else if worktree_root.exists() {
            return Ok(None);
        }
    }

    // 2. `ledger:<id>`
    if let Some(ledger_id) = item.id.strip_prefix("ledger:") {
        let trimmed_id = ledger_id.trim();
        if trimmed_id.is_empty() {
            return Ok(None);
        }
        if let Some(rec) = store.ledger_entry(scope, trimmed_id)? {
            if !path_in_scope(&rec.file, scope_glob) {
                return Ok(None);
            }
            let key = format!("ledger:{}", rec.id);
            ledger_map.entry(key.clone()).or_insert(rec);
            return Ok(Some(key));
        }
        if worktree_root.exists() {
            return Ok(None);
        }
        let norm_path = normalize_rel_path(&item.path);
        if norm_path.is_empty() || !path_in_scope(&norm_path, scope_glob) {
            return Ok(None);
        }
        let key = format!("ledger:{trimmed_id}");
        item.path = norm_path;
        vector_map.entry(key.clone()).or_insert(item);
        return Ok(Some(key));
    }

    // 3. `sym:<symbol_id>` or `sym:<file>:<line>:<symbol_id>`
    if let Some(sym_rest) = item.id.strip_prefix("sym:") {
        let mut norm_path = normalize_rel_path(&item.path);
        let parsed = parse_canonical_sym_rest(sym_rest, &norm_path);
        if norm_path.is_empty() {
            if let Some((file_part, _)) = parsed {
                norm_path = normalize_rel_path(file_part);
            }
        }
        let extracted_id = parsed.map(|(_, eid)| eid);

        if !norm_path.is_empty() && path_in_scope(&norm_path, scope_glob) {
            let syms = store.symbols_in_file(scope, &norm_path)?;
            let matched_sym = syms
                .into_iter()
                .filter(|s| {
                    s.id == sym_rest
                        || extracted_id.is_some_and(|eid| s.id == eid)
                        || format!("{}:{}:{}", s.file, s.start_line, s.id) == sym_rest
                })
                .min_by_key(|s| s.start_line.abs_diff(item.start_line));
            if let Some(sym) = matched_sym {
                let key = format!("sym:{}:{}:{}", sym.file, sym.start_line, sym.id);
                symbol_map.entry(key.clone()).or_insert(sym);
                return Ok(Some(key));
            }
        }
        if worktree_root.exists() {
            return Ok(None);
        }
    }

    // 4. Synthetic/custom VectorItem fallback (no `vec:` prefix pollution).
    let norm_path = normalize_rel_path(&item.path);
    if !norm_path.is_empty() && !path_in_scope(&norm_path, scope_glob) {
        return Ok(None);
    }
    let key = item.id.clone();
    vector_map.entry(key.clone()).or_insert(item);
    Ok(Some(key))
}

/// Extracts `(file, symbol_id)` from a canonicalized `sym:` suffix of the form
/// `<file>:<line_digits>:<symbol_id>`, preferring `norm_path` prefix matching first
/// and falling back to first-colon splitting when `item.path` was empty/unnormalized.
fn parse_canonical_sym_rest<'a>(sym_rest: &'a str, norm_path: &str) -> Option<(&'a str, &'a str)> {
    if !norm_path.is_empty() {
        if let Some(after_file) = sym_rest
            .strip_prefix(norm_path)
            .and_then(|r| r.strip_prefix(':'))
        {
            if let Some((digits, extracted_id)) = after_file.split_once(':') {
                if !digits.is_empty()
                    && digits.chars().all(|c| c.is_ascii_digit())
                    && !extracted_id.is_empty()
                {
                    return Some((&sym_rest[..norm_path.len()], extracted_id));
                }
            }
        }
    }
    let (file_part, after_first_colon) = sym_rest.split_once(':')?;
    let (digits, extracted_id) = after_first_colon.split_once(':')?;
    if !file_part.is_empty()
        && !digits.is_empty()
        && digits.chars().all(|c| c.is_ascii_digit())
        && !extracted_id.is_empty()
    {
        Some((file_part, extracted_id))
    } else {
        None
    }
}

/// Reads lines `[start_line, end_line]` from the live worktree (preferring `IndexStore`,
/// falling back to direct worktree read) and ALWAYS runs `redact_secrets_str`.
pub fn read_redacted_slice(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    worktree_root: &Path,
    path: &str,
    start_line: u32,
    end_line: u32,
) -> Option<SourceSlice> {
    let norm = normalize_rel_path(path);
    if norm.is_empty() || start_line == 0 || end_line < start_line {
        return None;
    }
    let capped_end = end_line.min(start_line.saturating_add(40));

    if let Ok(mut slice) = store.read_worktree_lines(scope, &norm, start_line, capped_end) {
        let res = intel_proto::redact_secrets(&slice.content);
        slice.content = res.text;
        slice.redacted = slice.redacted || res.redacted;
        return Some(slice);
    }

    let full = resolve_worktree_path(worktree_root, &norm)?;
    let content = fs::read_to_string(full).ok()?;
    let lines: Vec<&str> = content.lines().collect();
    if lines.is_empty() || (start_line as usize) > lines.len() {
        return None;
    }
    let end_idx = (capped_end as usize).min(lines.len());
    let raw = lines[(start_line as usize) - 1..end_idx].join("\n");
    let res = intel_proto::redact_secrets(&raw);
    Some(SourceSlice {
        path: norm,
        start_line,
        end_line: u32::try_from(end_idx).unwrap_or(capped_end),
        content: res.text,
        symbol: None,
        truncated: end_idx < (end_line as usize),
        redacted: res.redacted,
    })
}

pub fn path_in_scope(path: &str, scope_glob: Option<&str>) -> bool {
    let Some(glob) = scope_glob.map(str::trim).filter(|g| !g.is_empty()) else {
        return true;
    };
    let norm = normalize_rel_path(path);
    if glob_matches(glob, &norm) {
        return true;
    }
    // Also allow plain directory prefix scopes like `services/a` without trailing `/**`.
    let norm_glob = normalize_rel_path(glob);
    norm == norm_glob || norm.starts_with(&format!("{norm_glob}/"))
}

fn is_path_retired_by_config(config: &IntelConfig, norm_path: &str) -> bool {
    if norm_path.starts_with("docs/retired/") || norm_path == "docs/retired" {
        return true;
    }
    config
        .docs
        .weights
        .iter()
        .any(|w| w.retired && glob_matches(&w.glob, norm_path))
}

pub fn extract_search_terms(text: &str) -> Vec<String> {
    let (first_line, rest) = match text.split_once('\n') {
        Some((head, tail)) => (head, tail),
        None => (text, ""),
    };
    let mut seen = HashSet::new();
    let mut ranked: Vec<(usize, bool, String)> = Vec::new();
    let mut push_segment = |segment: &str, in_title: bool| {
        for raw in segment.split(|c: char| !c.is_ascii_alphanumeric() && c != '_' && c != '-') {
            let trimmed = raw.trim_matches(|c| c == '-' || c == '_');
            if trimmed.len() < 3 || trimmed.chars().all(|c| c.is_ascii_digit()) {
                continue;
            }
            let lower = trimmed.to_ascii_lowercase();
            if is_fts_stop_word(&lower) {
                continue;
            }
            if seen.insert(lower) {
                let idx = ranked.len();
                ranked.push((idx, in_title, trimmed.to_string()));
            }
        }
    };
    push_segment(first_line, true);
    if !rest.is_empty() {
        push_segment(rest, false);
    }
    ranked.sort_by(|(idx_a, title_a, a), (idx_b, title_b, b)| {
        let compound_a = a.contains('_') || a.contains('-');
        let compound_b = b.contains('_') || b.contains('-');
        title_b
            .cmp(title_a)
            .then_with(|| compound_b.cmp(&compound_a))
            .then_with(|| b.len().cmp(&a.len()))
            .then_with(|| idx_a.cmp(idx_b))
    });
    ranked.into_iter().map(|(_, _, term)| term).collect()
}

pub fn extract_ledger_ids(text: &str) -> Vec<String> {
    let mut out = Vec::new();
    let mut seen = HashSet::new();
    for token in text.split(|c: char| !c.is_ascii_alphanumeric() && c != '-') {
        if let Some((prefix, num)) = token.split_once('-') {
            if prefix.len() >= 2
                && prefix.chars().all(|c| c.is_ascii_uppercase())
                && !num.is_empty()
                && num.chars().all(|c| c.is_ascii_digit())
                && seen.insert(token.to_string())
            {
                out.push(token.to_string());
            }
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn f16_roundtrip_and_cosine_similarity_accurate() {
        for &v in &[0.0f32, 1.0, -1.0, 0.5, 0.25, -3.5, 0.0001, 42.25] {
            let h = f32_to_f16(v);
            let back = f16_to_f32(h);
            assert!(
                (v - back).abs() < 0.05,
                "f16 roundtrip mismatch for {v}: got {back}"
            );
        }

        let idx = InMemoryVectorIndex::new_f16();
        idx.upsert_f32(
            VectorItem {
                id: "a".to_string(),
                path: "services/a/client.py".to_string(),
                start_line: 1,
                end_line: 5,
                kind: "symbol".to_string(),
                preview: "call_b".to_string(),
            },
            &[1.0, 0.0, 0.0],
        );
        idx.upsert_f32(
            VectorItem {
                id: "b".to_string(),
                path: "services/b/handler.py".to_string(),
                start_line: 1,
                end_line: 5,
                kind: "symbol".to_string(),
                preview: "handle".to_string(),
            },
            &[0.1, 0.99, 0.0],
        );

        let hits = idx.search(&[0.98, 0.1, 0.0], 5, None);
        assert_eq!(hits.len(), 2);
        assert_eq!(hits[0].item.id, "a");
        assert!(hits[0].score > hits[1].score);

        // Scope filtering
        let scoped = idx.search(&[0.98, 0.1, 0.0], 5, Some("services/b/**"));
        assert_eq!(scoped.len(), 1);
        assert_eq!(scoped[0].item.id, "b");
    }

    #[test]
    fn rrf_fusion_combines_ranks_deterministically() {
        let fts = vec!["doc1".to_string(), "doc2".to_string(), "doc3".to_string()];
        let vec_hits = vec!["doc2".to_string(), "doc4".to_string(), "doc1".to_string()];
        let fused = rrf_fuse_keys(&[fts, vec_hits], RRF_K);
        assert_eq!(fused[0].0, "doc2"); // rank 2 + rank 1 beats rank 1 + rank 3
        assert_eq!(fused[1].0, "doc1");
    }

    #[test]
    fn vector_doc_and_ledger_hits_merge_with_fts_under_canonical_rrf_keys_and_real_lines() {
        struct EmbedProviderStub;
        impl EmbeddingProvider for EmbedProviderStub {
            fn embed(
                &self,
                texts: &[String],
                _deadline: Instant,
            ) -> Result<Vec<Vec<f32>>, RetrievalError> {
                Ok(texts.iter().map(|_| vec![1.0, 0.0, 0.0]).collect())
            }
        }

        #[derive(Default)]
        struct MiniStore {
            docs: Vec<DocSection>,
            ledgers: HashMap<String, LedgerRecord>,
        }

        impl IndexStore for MiniStore {
            fn index_state(
                &self,
                _scope: &WorktreeScope,
            ) -> Result<intel_proto::IndexState, StoreError> {
                Ok(intel_proto::IndexState::ready("abc", 0))
            }
            fn symbols_in_file(
                &self,
                _scope: &WorktreeScope,
                _path: &str,
            ) -> Result<Vec<SymbolRecord>, StoreError> {
                Ok(vec![])
            }
            fn find_symbols(
                &self,
                _scope: &WorktreeScope,
                _query: &str,
                _limit: usize,
            ) -> Result<Vec<SymbolRecord>, StoreError> {
                Ok(vec![])
            }
            fn edges_from(
                &self,
                _scope: &WorktreeScope,
                _src: &str,
            ) -> Result<Vec<EdgeRecord>, StoreError> {
                Ok(vec![])
            }
            fn edges_to(
                &self,
                _scope: &WorktreeScope,
                _dst: &str,
            ) -> Result<Vec<EdgeRecord>, StoreError> {
                Ok(vec![])
            }
            fn doc_sections(
                &self,
                _scope: &WorktreeScope,
                path: &str,
            ) -> Result<Vec<DocSection>, StoreError> {
                Ok(self
                    .docs
                    .iter()
                    .filter(|d| d.path == path)
                    .cloned()
                    .collect())
            }
            fn search_docs(
                &self,
                _scope: &WorktreeScope,
                _query: &str,
                _limit: usize,
            ) -> Result<Vec<DocSection>, StoreError> {
                // FTS ranks `other.md` #1 and `target.md` #2.
                Ok(self.docs.clone())
            }
            fn ledger_entry(
                &self,
                _scope: &WorktreeScope,
                id: &str,
            ) -> Result<Option<LedgerRecord>, StoreError> {
                Ok(self.ledgers.get(id).cloned())
            }
            fn recent_commits(
                &self,
                _scope: &WorktreeScope,
                _path: Option<&str>,
                _limit: usize,
            ) -> Result<Vec<CommitRecord>, StoreError> {
                Ok(vec![])
            }
            fn read_worktree_lines(
                &self,
                _scope: &WorktreeScope,
                path: &str,
                _start: u32,
                _end: u32,
            ) -> Result<SourceSlice, StoreError> {
                Err(StoreError::NotFound(path.to_string()))
            }
        }

        let mut store = MiniStore::default();
        store.docs.push(DocSection {
            path: "docs/other.md".to_string(),
            heading: "Other Section".to_string(),
            level: 2,
            section_num: None,
            slug: "other-section".to_string(),
            start_line: 5,
            end_line: 12,
            token_estimate: 20,
            weight: 100,
            retired: false,
            blob_sha: None,
        });
        store.docs.push(DocSection {
            path: "docs/target.md".to_string(),
            heading: "Target Architecture".to_string(),
            level: 2,
            section_num: None,
            slug: "target-architecture".to_string(),
            start_line: 42,
            end_line: 68,
            token_estimate: 40,
            weight: 100,
            retired: false,
            blob_sha: None,
        });
        store.docs.push(DocSection {
            path: "CHANGELOG.md".to_string(),
            heading: "2026".to_string(),
            level: 2,
            section_num: None,
            slug: "2026".to_string(),
            start_line: 14,
            end_line: 29,
            token_estimate: 25,
            weight: 100,
            retired: false,
            blob_sha: None,
        });
        store.ledgers.insert(
            "AIRA-77".to_string(),
            LedgerRecord {
                id: "AIRA-77".to_string(),
                class: Some("ticket".to_string()),
                status: "open".to_string(),
                is_dead: false,
                title: "Vector fusion".to_string(),
                file: ".aira/tickets/AIRA-77.md".to_string(),
                fields: BTreeMap::new(),
                body_excerpt: Some("Merge RRF keys".to_string()),
            },
        );

        // Vector index has `doc:docs/target.md:target-architecture` (with dummy 1..1 lines)
        // ranked #1, `ledger:AIRA-77` ranked #2, and numeric heading slug `doc:CHANGELOG.md:2026` #3.
        let vindex = InMemoryVectorIndex::new_f16();
        vindex.upsert_f32(
            VectorItem {
                id: "doc:docs/target.md:target-architecture".to_string(),
                path: "docs/target.md".to_string(),
                start_line: 1,
                end_line: 1,
                kind: "doc".to_string(),
                preview: String::new(),
            },
            &[1.0, 0.0, 0.0],
        );
        vindex.upsert_f32(
            VectorItem {
                id: "ledger:AIRA-77".to_string(),
                path: ".aira/tickets/AIRA-77.md".to_string(),
                start_line: 1,
                end_line: 1,
                kind: "ledger".to_string(),
                preview: String::new(),
            },
            &[0.9, 0.1, 0.0],
        );
        vindex.upsert_f32(
            VectorItem {
                id: "doc:CHANGELOG.md:2026".to_string(),
                path: "CHANGELOG.md".to_string(),
                start_line: 1,
                end_line: 1,
                kind: "doc".to_string(),
                preview: String::new(),
            },
            &[0.8, 0.2, 0.0],
        );

        let scope = WorktreeScope::new("/nonexistent/.git", "/nonexistent");
        let bundle = retrieve_hybrid(
            &store,
            &scope,
            &IntelConfig::default(),
            "target architecture AIRA-77 2026",
            None,
            Some(&EmbedProviderStub),
            Some(&vindex),
            None,
            Instant::now() + std::time::Duration::from_secs(5),
        )
        .expect("retrieve_hybrid");

        // `docs/target.md` MUST merge (1 candidate, NOT 2 duplicates), promote to #1
        // via reinforced RRF score (FTS rank 2 + Vector rank 1 > FTS rank 1 alone),
        // and carry real lines 42..68 instead of dummy 1..1!
        let target_hits: Vec<&FusedCandidate> = bundle
            .candidates
            .iter()
            .filter(|c| c.path == "docs/target.md")
            .collect();
        assert_eq!(target_hits.len(), 1, "expected merged single candidate");
        assert_eq!(
            target_hits[0].key,
            "doc:docs/target.md:42:target-architecture"
        );
        assert_eq!(target_hits[0].start_line, 42);
        assert_eq!(target_hits[0].end_line, 68);
        assert_eq!(bundle.candidates[0].path, "docs/target.md");

        // Numeric Markdown heading slug `## 2026` (`doc:CHANGELOG.md:2026`) also merges cleanly!
        let numeric_slug_hits: Vec<&FusedCandidate> = bundle
            .candidates
            .iter()
            .filter(|c| c.path == "CHANGELOG.md")
            .collect();
        assert_eq!(numeric_slug_hits.len(), 1);
        assert_eq!(numeric_slug_hits[0].key, "doc:CHANGELOG.md:14:2026");
        assert_eq!(numeric_slug_hits[0].start_line, 14);
        assert_eq!(numeric_slug_hits[0].end_line, 29);

        // `ledger:AIRA-77` ALSO merged text + vector under canonical `ledger:AIRA-77`!
        let ledger_hits: Vec<&FusedCandidate> = bundle
            .candidates
            .iter()
            .filter(|c| c.key == "ledger:AIRA-77")
            .collect();
        assert_eq!(ledger_hits.len(), 1);
        assert!(ledger_hits[0].rrf_score > 1.0 / (RRF_K + 1.0));
    }
}
