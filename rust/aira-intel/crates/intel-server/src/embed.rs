//! Incremental embedding ingestion pipeline (`ToolName::Embed`).
//!
//! Defines the clean [`EmbedChunkSource`] seam so `LiveBackend` works immediately
//! against the current `IndexStore` + `EmbeddingStore` APIs while Wave A integration
//! can wire `SqliteIndexStore`'s fast bulk methods (`list_embeddable_chunks`,
//! `list_embedding_blobs`, `prune_stale_embeddings`, `count_embeddings`) in ~10 lines.

use std::collections::{BTreeSet, HashMap, HashSet};
use std::path::Path;
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use intel_proto::{
    codes, redact_secrets, EmbedParams, EmbedResult, EmbedScope, IndexState, IntelConfig,
};
use intel_scout::{HttpEmbeddingProvider, LocalGpuClient};
use intel_store::{
    git, EmbeddingRecord, EmbeddingStore, IndexStore, SqliteIndexStore, StoreError, VectorEncoding,
    WorktreeScope,
};

use crate::backend::BackendError;

pub const DEFAULT_EMBED_BATCH_SIZE: usize = 32;
pub const MIN_EMBED_BATCH_SIZE: usize = 1;
pub const MAX_EMBED_BATCH_SIZE: usize = 64;
pub const INTER_BATCH_SLEEP_MS: u64 = 10;
const EMBED_PROBE_TIMEOUT: Duration = Duration::from_secs(5);
const EMBED_BATCH_TIMEOUT: Duration = Duration::from_secs(60);

/// One candidate text chunk eligible for vector embedding.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EmbedChunk {
    pub item_id: String,
    pub kind: String,
    pub path: Option<String>,
    pub blob_sha: Option<String>,
    pub text: String,
}

/// Clean storage seam consumed by [`run_embed`].
///
/// Wave A integration can delegate these 5 methods directly to `SqliteIndexStore`'s
/// bulk helpers (`list_embeddable_chunks`, `list_embedding_blobs`,
/// `prune_stale_embeddings`, `count_embeddings`) in ~10 lines.
pub trait EmbedChunkSource: Send + Sync {
    /// Lists all candidate chunks for the requested [`EmbedScope`].
    fn list_chunks(
        &self,
        scope: &WorktreeScope,
        embed_scope: EmbedScope,
    ) -> Result<Vec<EmbedChunk>, BackendError>;

    /// Returns persisted `(blob_sha, model)` for existing chunk IDs so unchanged
    /// `(item_id, blob_sha, model)` pairs can be skipped incrementally.
    fn existing_embeddings(
        &self,
        scope: &WorktreeScope,
        chunk_ids: &[String],
    ) -> Result<HashMap<String, (Option<String>, String)>, BackendError>;

    /// Persists one normalized `f16` embedding record.
    fn upsert_embedding(
        &self,
        scope: &WorktreeScope,
        record: &EmbeddingRecord,
    ) -> Result<(), BackendError>;

    /// Deletes stale embedding rows for chunks no longer in `live_ids` within
    /// `embed_scope`. Returns the number of deleted rows.
    fn prune_stale(
        &self,
        scope: &WorktreeScope,
        live_ids: &HashSet<String>,
        embed_scope: EmbedScope,
        model: &str,
    ) -> Result<usize, BackendError>;

    /// Returns total persisted embedding count for the repo.
    fn count_embeddings(&self, scope: &WorktreeScope) -> Result<usize, BackendError>;
}

type RepoKnownKeys = HashMap<String, (String, Option<String>)>;

/// Default [`EmbedChunkSource`] backed by [`SqliteIndexStore`] using the frozen
/// `IndexStore` + `EmbeddingStore` APIs.
pub struct SqliteEmbedSource {
    store: Arc<SqliteIndexStore>,
    /// Tracks persisted `(item_id -> (kind, path))` per `repo_common_dir` so
    /// `prune_stale` and `count_embeddings` work accurately prior to Wave A's
    /// bulk SQLite helpers.
    known_keys: Mutex<HashMap<String, RepoKnownKeys>>,
}

impl SqliteEmbedSource {
    pub fn new(store: Arc<SqliteIndexStore>) -> Self {
        Self {
            store,
            known_keys: Mutex::new(HashMap::new()),
        }
    }

    fn map_err(&self, scope: &WorktreeScope, err: StoreError) -> BackendError {
        match err {
            StoreError::IndexNotReady(msg) => BackendError::IndexMissing(msg),
            StoreError::NotFound(msg) => BackendError::NotFound(msg),
            other => BackendError::Internal(format!(
                "embed store error for {}: {other}",
                scope.repo_common_dir
            )),
        }
    }
}

impl EmbedChunkSource for SqliteEmbedSource {
    fn list_chunks(
        &self,
        scope: &WorktreeScope,
        embed_scope: EmbedScope,
    ) -> Result<Vec<EmbedChunk>, BackendError> {
        let wt_dir = Path::new(&scope.worktree_dir);
        let tracked = git::list_tracked_blobs(wt_dir).map_err(|e| self.map_err(scope, e))?;
        let mut chunks = Vec::new();
        let mut seen_ids = HashSet::new();
        let mut ledger_ids = BTreeSet::new();

        let include_docs = matches!(embed_scope, EmbedScope::Docs | EmbedScope::All);
        let include_code = matches!(embed_scope, EmbedScope::Code | EmbedScope::All);

        if include_docs {
            for (path, blob_sha) in &tracked {
                if is_doc_path(path) {
                    let sections = self
                        .store
                        .doc_sections(scope, path)
                        .map_err(|e| self.map_err(scope, e))?;
                    for sec in sections {
                        if sec.retired {
                            continue;
                        }
                        let item_id = format!("doc:{}:{}", sec.path, sec.slug);
                        if !seen_ids.insert(item_id.clone()) {
                            continue;
                        }
                        let body = self
                            .store
                            .read_worktree_lines(
                                scope,
                                &sec.path,
                                sec.start_line.max(1),
                                sec.end_line
                                    .max(sec.start_line.max(1))
                                    .min(sec.start_line + 40),
                            )
                            .map(|s| s.content)
                            .unwrap_or_default();
                        let text = if body.trim().is_empty() {
                            format!("{} — {}", sec.path, sec.heading)
                        } else {
                            format!("{} — {}\n{}", sec.path, sec.heading, body)
                        };
                        chunks.push(EmbedChunk {
                            item_id,
                            kind: "doc".to_string(),
                            path: Some(sec.path),
                            blob_sha: sec.blob_sha.or_else(|| Some(blob_sha.clone())),
                            text,
                        });
                    }
                }
            }

            let commits = self
                .store
                .recent_commits(scope, None, 200)
                .map_err(|e| self.map_err(scope, e))?;
            for c in commits {
                for lid in &c.ledger_ids {
                    ledger_ids.insert(lid.clone());
                }
                let item_id = format!("commit:{}", c.sha);
                if !seen_ids.insert(item_id.clone()) {
                    continue;
                }
                let files_preview: Vec<&str> =
                    c.files.iter().take(12).map(String::as_str).collect();
                let text = format!(
                    "commit {}: {} [files: {}]",
                    c.short_sha,
                    c.subject,
                    files_preview.join(", ")
                );
                chunks.push(EmbedChunk {
                    item_id,
                    kind: "commit".to_string(),
                    path: c.files.first().cloned(),
                    blob_sha: Some(c.sha),
                    text,
                });
            }

            for lid in ledger_ids {
                if let Ok(Some(rec)) = self.store.ledger_entry(scope, &lid) {
                    let item_id = format!("ledger:{}", rec.id);
                    if !seen_ids.insert(item_id.clone()) {
                        continue;
                    }
                    let file_sha = tracked
                        .iter()
                        .find(|(p, _)| p == &rec.file)
                        .map(|(_, sha)| sha.clone())
                        .unwrap_or_else(|| format!("{}:{}", rec.status, rec.title));
                    let text = format!(
                        "{} [{}] {}\n{}",
                        rec.id,
                        rec.status,
                        rec.title,
                        rec.body_excerpt.unwrap_or_default()
                    );
                    chunks.push(EmbedChunk {
                        item_id,
                        kind: "ledger".to_string(),
                        path: Some(rec.file),
                        blob_sha: Some(file_sha),
                        text,
                    });
                }
            }
        }

        if include_code {
            for (path, blob_sha) in &tracked {
                if is_doc_path(path) {
                    continue;
                }
                let syms = self
                    .store
                    .symbols_in_file(scope, path)
                    .map_err(|e| self.map_err(scope, e))?;
                for sym in syms {
                    let item_id = format!("sym:{}", sym.id);
                    if !seen_ids.insert(item_id.clone()) {
                        continue;
                    }
                    let sig = sym.signature.as_deref().unwrap_or("");
                    let text = format!(
                        "{} {} ({}:{}-{}) {}",
                        sym.language,
                        sym.qualified_name,
                        sym.file,
                        sym.start_line,
                        sym.end_line,
                        sig
                    );
                    chunks.push(EmbedChunk {
                        item_id,
                        kind: "symbol".to_string(),
                        path: Some(sym.file),
                        blob_sha: sym.blob_sha.or_else(|| Some(blob_sha.clone())),
                        text,
                    });
                }
            }
        }

        Ok(chunks)
    }

    fn existing_embeddings(
        &self,
        scope: &WorktreeScope,
        chunk_ids: &[String],
    ) -> Result<HashMap<String, (Option<String>, String)>, BackendError> {
        let mut out = HashMap::new();
        for id in chunk_ids {
            if let Some(rec) = self
                .store
                .get_embedding(scope, id)
                .map_err(|e| self.map_err(scope, e))?
            {
                out.insert(rec.key, (rec.blob_sha, rec.model));
            }
        }
        Ok(out)
    }

    fn upsert_embedding(
        &self,
        scope: &WorktreeScope,
        record: &EmbeddingRecord,
    ) -> Result<(), BackendError> {
        self.store
            .upsert_embedding(scope, record)
            .map_err(|e| self.map_err(scope, e))?;
        if let Ok(mut guard) = self.known_keys.lock() {
            guard
                .entry(scope.repo_common_dir.clone())
                .or_default()
                .insert(
                    record.key.clone(),
                    (record.kind.clone(), record.path.clone()),
                );
        }
        Ok(())
    }

    fn prune_stale(
        &self,
        scope: &WorktreeScope,
        live_ids: &HashSet<String>,
        embed_scope: EmbedScope,
        _model: &str,
    ) -> Result<usize, BackendError> {
        let stale_paths: Vec<(String, Option<String>)> = {
            let Ok(mut guard) = self.known_keys.lock() else {
                return Ok(0);
            };
            let Some(repo_map) = guard.get_mut(&scope.repo_common_dir) else {
                return Ok(0);
            };
            let stale_keys: Vec<String> = repo_map
                .iter()
                .filter(|(k, (kind, _))| kind_in_scope(kind, embed_scope) && !live_ids.contains(*k))
                .map(|(k, _)| k.clone())
                .collect();
            let mut removed = Vec::with_capacity(stale_keys.len());
            for k in stale_keys {
                if let Some((_, p)) = repo_map.remove(&k) {
                    removed.push((k, p));
                }
            }
            removed
        };

        let mut deleted_paths = HashSet::new();
        let mut deleted_rows = 0usize;
        for (_, path_opt) in stale_paths {
            if let Some(path) = path_opt {
                // Only bulk-delete by path when no remaining live chunk shares this path.
                let still_live_for_path = self
                    .known_keys
                    .lock()
                    .ok()
                    .and_then(|g| {
                        g.get(&scope.repo_common_dir)
                            .map(|m| m.values().any(|(_, p)| p.as_deref() == Some(path.as_str())))
                    })
                    .unwrap_or(false);
                if !still_live_for_path && deleted_paths.insert(path.clone()) {
                    deleted_rows += self
                        .store
                        .delete_embeddings_for_path(scope, &path)
                        .map_err(|e| self.map_err(scope, e))?;
                }
            }
        }
        Ok(deleted_rows)
    }

    fn count_embeddings(&self, scope: &WorktreeScope) -> Result<usize, BackendError> {
        let count = self
            .known_keys
            .lock()
            .ok()
            .and_then(|g| g.get(&scope.repo_common_dir).map(HashMap::len))
            .unwrap_or(0);
        Ok(count)
    }
}

fn is_doc_path(path: &str) -> bool {
    let lower = path.to_ascii_lowercase();
    lower.ends_with(".md") || lower.ends_with(".mdx") || lower.ends_with(".rst")
}

pub fn kind_in_scope(kind: &str, scope: EmbedScope) -> bool {
    match scope {
        EmbedScope::Docs => matches!(kind, "doc" | "commit" | "ledger"),
        EmbedScope::Code => kind == "symbol",
        EmbedScope::All => true,
    }
}

/// L2-normalizes a vector using `f64` accumulation; returns unchanged input if zero/non-finite.
pub fn l2_normalize(vec: &[f32]) -> Vec<f32> {
    if vec.is_empty() {
        return Vec::new();
    }
    let norm_sq: f64 = vec.iter().map(|&v| f64::from(v) * f64::from(v)).sum();
    let norm = norm_sq.sqrt();
    if norm == 0.0 || !norm.is_finite() {
        return vec.to_vec();
    }
    vec.iter().map(|&v| (f64::from(v) / norm) as f32).collect()
}

/// Executes incremental embedding ingestion for `ToolName::Embed`.
pub fn run_embed(
    source: &dyn EmbedChunkSource,
    scope: &WorktreeScope,
    config: &IntelConfig,
    params: &EmbedParams,
    index_state: IndexState,
) -> Result<EmbedResult, BackendError> {
    let start = Instant::now();
    let Some(embed_url) = config
        .gpu
        .embed_url
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    else {
        return Err(BackendError::Unevaluated {
            code: codes::U_INTEL_UNAVAILABLE.to_string(),
            message: "intel.gpu.embed_url is not configured in .aira/config".to_string(),
            index_state,
        });
    };

    let client = LocalGpuClient::from_urls(None, Some(embed_url)).map_err(|err| {
        BackendError::ConfigInvalid(format!("invalid intel.gpu.embed_url {embed_url:?}: {err}"))
    })?;
    let provider = HttpEmbeddingProvider::new(client);

    let mut effective_model = provider
        .resolve_embed_model(Instant::now() + EMBED_PROBE_TIMEOUT)
        .map_err(|err| BackendError::Unevaluated {
            code: codes::U_INTEL_UNAVAILABLE.to_string(),
            message: format!("embedding server at {embed_url} is unreachable: {err}"),
            index_state: index_state.clone(),
        })?;

    let chunks = source.list_chunks(scope, params.scope)?;
    let all_ids: Vec<String> = chunks.iter().map(|c| c.item_id.clone()).collect();
    let live_ids: HashSet<String> = all_ids.iter().cloned().collect();
    let existing = source.existing_embeddings(scope, &all_ids)?;

    let mut to_embed: Vec<EmbedChunk> = Vec::new();
    let mut chunks_skipped = 0usize;

    for chunk in chunks {
        let unchanged = !params.force
            && chunk.blob_sha.is_some()
            && existing
                .get(&chunk.item_id)
                .is_some_and(|(sha, model)| sha == &chunk.blob_sha && model == &effective_model);
        if unchanged {
            chunks_skipped += 1;
        } else {
            to_embed.push(chunk);
        }
    }

    let batch_size = params
        .batch_size
        .unwrap_or(DEFAULT_EMBED_BATCH_SIZE)
        .clamp(MIN_EMBED_BATCH_SIZE, MAX_EMBED_BATCH_SIZE);

    let mut chunks_embedded = 0usize;
    let total_batches = to_embed.len().div_ceil(batch_size);

    for (batch_idx, batch) in to_embed.chunks(batch_size).enumerate() {
        let redacted_inputs: Vec<String> =
            batch.iter().map(|c| redact_secrets(&c.text).text).collect();

        let (vectors, returned_model) = provider
            .embed_with_model(
                &effective_model,
                &redacted_inputs,
                Instant::now() + EMBED_BATCH_TIMEOUT,
            )
            .map_err(|err| BackendError::Unevaluated {
                code: codes::U_INTEL_UNAVAILABLE.to_string(),
                message: format!("embedding request to {embed_url} failed: {err}"),
                index_state: index_state.clone(),
            })?;

        if effective_model == "default" && !returned_model.trim().is_empty() {
            effective_model = returned_model;
        }

        for (chunk, raw_vec) in batch.iter().zip(vectors) {
            let normalized = l2_normalize(&raw_vec);
            let record = EmbeddingRecord {
                key: chunk.item_id.clone(),
                kind: chunk.kind.clone(),
                path: chunk.path.clone(),
                blob_sha: chunk.blob_sha.clone(),
                model: effective_model.clone(),
                encoding: VectorEncoding::F16,
                vector: normalized,
            };
            source.upsert_embedding(scope, &record)?;
            chunks_embedded += 1;
        }

        if batch_idx + 1 < total_batches {
            thread::sleep(Duration::from_millis(INTER_BATCH_SLEEP_MS));
        }
    }

    let chunks_deleted = source.prune_stale(scope, &live_ids, params.scope, &effective_model)?;
    let total_embeddings = source.count_embeddings(scope)?;

    Ok(EmbedResult {
        scope: params.scope,
        model: effective_model,
        chunks_embedded,
        chunks_skipped,
        chunks_deleted,
        total_embeddings,
        elapsed_ms: start.elapsed().as_millis() as u64,
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::{Read, Write};
    use std::net::TcpListener;
    use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};

    use intel_proto::GpuConfig;

    struct InMemoryEmbedSource {
        chunks: Mutex<Vec<EmbedChunk>>,
        stored: Mutex<HashMap<String, EmbeddingRecord>>,
    }

    impl InMemoryEmbedSource {
        fn new(chunks: Vec<EmbedChunk>) -> Self {
            Self {
                chunks: Mutex::new(chunks),
                stored: Mutex::new(HashMap::new()),
            }
        }

        fn set_chunks(&self, chunks: Vec<EmbedChunk>) {
            *self.chunks.lock().unwrap() = chunks;
        }
    }

    impl EmbedChunkSource for InMemoryEmbedSource {
        fn list_chunks(
            &self,
            _scope: &WorktreeScope,
            embed_scope: EmbedScope,
        ) -> Result<Vec<EmbedChunk>, BackendError> {
            Ok(self
                .chunks
                .lock()
                .unwrap()
                .iter()
                .filter(|c| kind_in_scope(&c.kind, embed_scope))
                .cloned()
                .collect())
        }

        fn existing_embeddings(
            &self,
            _scope: &WorktreeScope,
            chunk_ids: &[String],
        ) -> Result<HashMap<String, (Option<String>, String)>, BackendError> {
            let guard = self.stored.lock().unwrap();
            let mut out = HashMap::new();
            for id in chunk_ids {
                if let Some(rec) = guard.get(id) {
                    out.insert(id.clone(), (rec.blob_sha.clone(), rec.model.clone()));
                }
            }
            Ok(out)
        }

        fn upsert_embedding(
            &self,
            _scope: &WorktreeScope,
            record: &EmbeddingRecord,
        ) -> Result<(), BackendError> {
            self.stored
                .lock()
                .unwrap()
                .insert(record.key.clone(), record.clone());
            Ok(())
        }

        fn prune_stale(
            &self,
            _scope: &WorktreeScope,
            live_ids: &HashSet<String>,
            embed_scope: EmbedScope,
            _model: &str,
        ) -> Result<usize, BackendError> {
            let mut guard = self.stored.lock().unwrap();
            let before = guard.len();
            guard.retain(|k, v| !kind_in_scope(&v.kind, embed_scope) || live_ids.contains(k));
            Ok(before - guard.len())
        }

        fn count_embeddings(&self, _scope: &WorktreeScope) -> Result<usize, BackendError> {
            Ok(self.stored.lock().unwrap().len())
        }
    }

    struct MockEmbedServer {
        url: String,
        stop: Arc<AtomicBool>,
        embed_calls: Arc<AtomicUsize>,
        bodies: Arc<Mutex<Vec<String>>>,
        handle: Option<thread::JoinHandle<()>>,
    }

    impl MockEmbedServer {
        fn start(model_name: &str) -> Self {
            let listener = TcpListener::bind("127.0.0.1:0").expect("bind mock embed server");
            let port = listener.local_addr().unwrap().port();
            listener.set_nonblocking(true).unwrap();

            let stop = Arc::new(AtomicBool::new(false));
            let stop_bg = Arc::clone(&stop);
            let embed_calls = Arc::new(AtomicUsize::new(0));
            let calls_bg = Arc::clone(&embed_calls);
            let bodies = Arc::new(Mutex::new(Vec::new()));
            let bodies_bg = Arc::clone(&bodies);
            let model_owned = model_name.to_string();

            let handle = thread::spawn(move || {
                while !stop_bg.load(Ordering::Acquire) {
                    match listener.accept() {
                        Ok((mut stream, _)) => {
                            let _ = stream.set_nonblocking(false);
                            let _ = stream.set_read_timeout(Some(Duration::from_secs(2)));
                            let mut raw = Vec::new();
                            let mut buf = [0u8; 4096];
                            let mut header_end = None;
                            let mut content_len = 0usize;
                            while let Ok(n) = stream.read(&mut buf) {
                                if n == 0 {
                                    break;
                                }
                                raw.extend_from_slice(&buf[..n]);
                                if header_end.is_none() {
                                    if let Some(pos) = raw.windows(4).position(|w| w == b"\r\n\r\n")
                                    {
                                        header_end = Some(pos + 4);
                                        let hdrs = String::from_utf8_lossy(&raw[..pos]);
                                        for line in hdrs.lines() {
                                            if let Some((k, v)) = line.split_once(':') {
                                                if k.trim().eq_ignore_ascii_case("content-length") {
                                                    content_len = v.trim().parse().unwrap_or(0);
                                                }
                                            }
                                        }
                                    }
                                }
                                if let Some(hend) = header_end {
                                    if raw.len().saturating_sub(hend) >= content_len {
                                        break;
                                    }
                                }
                            }
                            let req_head = header_end
                                .map(|h| String::from_utf8_lossy(&raw[..h]).into_owned())
                                .unwrap_or_default();
                            let req_body = header_end
                                .map(|h| String::from_utf8_lossy(&raw[h..]).into_owned())
                                .unwrap_or_default();

                            let resp_body = if req_head.starts_with("GET /v1/models ") {
                                serde_json::json!({
                                    "object": "list",
                                    "data": [{ "id": model_owned }]
                                })
                                .to_string()
                            } else {
                                calls_bg.fetch_add(1, Ordering::AcqRel);
                                bodies_bg.lock().unwrap().push(req_body.clone());
                                let parsed: serde_json::Value =
                                    serde_json::from_str(&req_body).unwrap_or_default();
                                let n_inputs =
                                    parsed["input"].as_array().map(Vec::len).unwrap_or(0);
                                let data: Vec<_> = (0..n_inputs)
                                    .map(|idx| {
                                        serde_json::json!({
                                            "index": idx,
                                            "embedding": [3.0, 4.0, 0.0]
                                        })
                                    })
                                    .collect();
                                serde_json::json!({
                                    "model": model_owned,
                                    "data": data
                                })
                                .to_string()
                            };

                            let resp = format!(
                                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                                resp_body.len(),
                                resp_body
                            );
                            let _ = stream.write_all(resp.as_bytes());
                            let _ = stream.flush();
                        }
                        Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => {
                            thread::sleep(Duration::from_millis(5));
                        }
                        Err(_) => break,
                    }
                }
            });

            Self {
                url: format!("http://127.0.0.1:{port}/v1"),
                stop,
                embed_calls,
                bodies,
                handle: Some(handle),
            }
        }
    }

    impl Drop for MockEmbedServer {
        fn drop(&mut self) {
            self.stop.store(true, Ordering::Release);
            if let Some(h) = self.handle.take() {
                let _ = h.join();
            }
        }
    }

    #[test]
    fn embed_fresh_incremental_skip_force_prune_redaction_and_unavailable() {
        let srv = MockEmbedServer::start("qwen3-embed-0.6b");
        let scope = WorktreeScope::new("/repo/.git", "/repo");
        let idx_state = IndexState::ready("abc123", 0);
        let cfg = IntelConfig {
            gpu: GpuConfig {
                embed_url: Some(srv.url.clone()),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };

        let source = InMemoryEmbedSource::new(vec![
            EmbedChunk {
                item_id: "doc:README.md:intro".to_string(),
                kind: "doc".to_string(),
                path: Some("README.md".to_string()),
                blob_sha: Some("sha1".to_string()),
                text: "Intro api_key=SUPERSECRETTOKEN999999".to_string(),
            },
            EmbedChunk {
                item_id: "commit:1111".to_string(),
                kind: "commit".to_string(),
                path: Some("src/lib.rs".to_string()),
                blob_sha: Some("sha2".to_string()),
                text: "Initial commit".to_string(),
            },
            EmbedChunk {
                item_id: "doc:OLD.md:old".to_string(),
                kind: "doc".to_string(),
                path: Some("OLD.md".to_string()),
                blob_sha: Some("sha3".to_string()),
                text: "Old section".to_string(),
            },
        ]);

        // 1. Fresh embed with batch_size=2 -> 2 HTTP calls, 3 embedded, 0 skipped, L2 normalized f16.
        let r1 = run_embed(
            &source,
            &scope,
            &cfg,
            &EmbedParams {
                scope: EmbedScope::Docs,
                force: false,
                batch_size: Some(2),
            },
            idx_state.clone(),
        )
        .expect("fresh embed");
        assert_eq!(r1.model, "qwen3-embed-0.6b");
        assert_eq!(r1.chunks_embedded, 3);
        assert_eq!(r1.chunks_skipped, 0);
        assert_eq!(r1.chunks_deleted, 0);
        assert_eq!(r1.total_embeddings, 3);
        assert_eq!(srv.embed_calls.load(Ordering::Acquire), 2);

        // Verify secret was redacted before leaving process!
        for body in srv.bodies.lock().unwrap().iter() {
            assert!(!body.contains("SUPERSECRETTOKEN999999"));
        }
        // Verify vector was L2-normalized ([3,4,0] -> [0.6, 0.8, 0.0]) and stored as F16.
        let stored_rec = source
            .stored
            .lock()
            .unwrap()
            .get("doc:README.md:intro")
            .unwrap()
            .clone();
        assert_eq!(stored_rec.encoding, VectorEncoding::F16);
        assert!((stored_rec.vector[0] - 0.6).abs() < 1e-5);
        assert!((stored_rec.vector[1] - 0.8).abs() < 1e-5);

        // 2. Second run with unchanged blobs -> skips all 3, 0 new HTTP embed calls!
        let r2 = run_embed(
            &source,
            &scope,
            &cfg,
            &EmbedParams {
                scope: EmbedScope::Docs,
                force: false,
                batch_size: Some(32),
            },
            idx_state.clone(),
        )
        .expect("incremental skip");
        assert_eq!(r2.chunks_embedded, 0);
        assert_eq!(r2.chunks_skipped, 3);
        assert_eq!(r2.chunks_deleted, 0);
        assert_eq!(r2.total_embeddings, 3);
        assert_eq!(srv.embed_calls.load(Ordering::Acquire), 2);

        // 3. Remove one chunk -> prune_stale deletes it!
        source.set_chunks(vec![
            EmbedChunk {
                item_id: "doc:README.md:intro".to_string(),
                kind: "doc".to_string(),
                path: Some("README.md".to_string()),
                blob_sha: Some("sha1".to_string()),
                text: "Intro".to_string(),
            },
            EmbedChunk {
                item_id: "commit:1111".to_string(),
                kind: "commit".to_string(),
                path: Some("src/lib.rs".to_string()),
                blob_sha: Some("sha2".to_string()),
                text: "Initial commit".to_string(),
            },
        ]);
        let r3 = run_embed(
            &source,
            &scope,
            &cfg,
            &EmbedParams {
                scope: EmbedScope::Docs,
                force: false,
                batch_size: None,
            },
            idx_state.clone(),
        )
        .expect("prune stale");
        assert_eq!(r3.chunks_embedded, 0);
        assert_eq!(r3.chunks_skipped, 2);
        assert_eq!(r3.chunks_deleted, 1);
        assert_eq!(r3.total_embeddings, 2);

        // 4. force: true -> re-embeds both chunks!
        let r4 = run_embed(
            &source,
            &scope,
            &cfg,
            &EmbedParams {
                scope: EmbedScope::Docs,
                force: true,
                batch_size: None,
            },
            idx_state.clone(),
        )
        .expect("force re-embed");
        assert_eq!(r4.chunks_embedded, 2);
        assert_eq!(r4.chunks_skipped, 0);
        assert_eq!(r4.total_embeddings, 2);
        assert_eq!(srv.embed_calls.load(Ordering::Acquire), 3);

        // 5. Unset embed_url -> U_INTEL_UNAVAILABLE.
        let err_unset = run_embed(
            &source,
            &scope,
            &IntelConfig::default(),
            &EmbedParams::default(),
            idx_state.clone(),
        )
        .unwrap_err();
        assert!(matches!(
            err_unset,
            BackendError::Unevaluated { ref code, .. } if code == codes::U_INTEL_UNAVAILABLE
        ));

        // 6. Unreachable embed_url -> U_INTEL_UNAVAILABLE.
        drop(srv);
        let err_down =
            run_embed(&source, &scope, &cfg, &EmbedParams::default(), idx_state).unwrap_err();
        assert!(matches!(
            err_down,
            BackendError::Unevaluated { ref code, .. } if code == codes::U_INTEL_UNAVAILABLE
        ));
    }
}
