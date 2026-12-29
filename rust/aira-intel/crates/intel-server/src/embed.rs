//! Incremental embedding ingestion pipeline (`ToolName::Embed`).
//!
//! Defines the clean [`EmbedChunkSource`] seam so `LiveBackend` works immediately
//! against the current `IndexStore` + `EmbeddingStore` APIs while Wave A integration
//! can wire `SqliteIndexStore`'s fast bulk methods (`list_embeddable_chunks`,
//! `list_embedding_blobs`, `prune_stale_embeddings`, `count_embeddings`) in ~10 lines.

use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use std::thread;
use std::time::{Duration, Instant};

use intel_proto::{
    codes, redact_as, EmbedParams, EmbedResult, EmbedScope, IndexState, IntelConfig, TextKind,
};
use intel_scout::{HttpEmbeddingProvider, HttpError, LocalGpuClient, RetrievalError};
use intel_store::{
    EmbeddingRecord, EmbeddingStore, SqliteIndexStore, StoreError, VectorEncoding, WorktreeScope,
};

use crate::backend::BackendError;

pub const DEFAULT_EMBED_BATCH_SIZE: usize = 16;
pub const MIN_EMBED_BATCH_SIZE: usize = 1;
pub const MAX_EMBED_BATCH_SIZE: usize = 64;
pub const INTER_BATCH_SLEEP_MS: u64 = 50;
/// Bounded retry backoffs (2 retries = 3 total attempts) for transient local
/// embedding server failures (e.g. Ollama internal `/tokenize` keepalive EOF).
pub const EMBED_RETRY_BACKOFFS_MS: [u64; 2] = [250, 1_000];
const EMBED_PROBE_TIMEOUT: Duration = Duration::from_secs(5);
const EMBED_BATCH_TIMEOUT: Duration = Duration::from_secs(60);

/// Returns `true` when an embedding HTTP error is transient and safe to retry:
/// transport I/O errors, timeouts, truncated/malformed HTTP responses, HTTP
/// 408/429/5xx, or Ollama's intermittent `HTTP 400: Post ".../tokenize": EOF`
/// internal runner keepalive drop.
pub fn is_transient_embed_error(err: &HttpError) -> bool {
    match err {
        HttpError::Io(_) | HttpError::Timeout | HttpError::MalformedResponse(_) => true,
        HttpError::HttpStatus {
            status,
            body_excerpt,
        } => {
            if *status >= 500 || *status == 408 || *status == 429 {
                return true;
            }
            if *status == 400 {
                let lower = body_excerpt.to_ascii_lowercase();
                let has_eof = lower.contains("eof")
                    || lower.contains("connection reset")
                    || lower.contains("broken pipe");
                let is_runner_transport = lower.contains("tokenize")
                    || lower.contains("post \"http://")
                    || lower.contains("runner");
                return has_eof && is_runner_transport;
            }
            false
        }
        HttpError::NonLoopbackUrl(_) | HttpError::InvalidUrl(_) | HttpError::Json(_) => false,
    }
}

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
        model: &str,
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

/// [`EmbedChunkSource`] backed directly by [`SqliteIndexStore`]'s bulk SQLite
/// helpers (`list_embeddable_chunks`, `list_embedding_blobs`,
/// `prune_stale_embeddings`, `count_embeddings`).
pub struct SqliteEmbedSource {
    store: Arc<SqliteIndexStore>,
}

impl SqliteEmbedSource {
    pub fn new(store: Arc<SqliteIndexStore>) -> Self {
        Self { store }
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
        let rows = self
            .store
            .list_embeddable_chunks(scope, embed_scope)
            .map_err(|e| self.map_err(scope, e))?;
        Ok(rows
            .into_iter()
            .map(|c| EmbedChunk {
                item_id: c.item_id,
                kind: c.kind,
                path: (!c.path.is_empty()).then_some(c.path),
                blob_sha: (!c.blob_sha.is_empty()).then_some(c.blob_sha),
                text: c.text,
            })
            .collect())
    }

    fn existing_embeddings(
        &self,
        scope: &WorktreeScope,
        _chunk_ids: &[String],
        model: &str,
    ) -> Result<HashMap<String, (Option<String>, String)>, BackendError> {
        let blobs = self
            .store
            .list_embedding_blobs(scope, model)
            .map_err(|e| self.map_err(scope, e))?;
        Ok(blobs
            .into_iter()
            .map(|(k, sha)| {
                let sha_opt = (!sha.is_empty()).then_some(sha);
                (k, (sha_opt, model.to_string()))
            })
            .collect())
    }

    fn upsert_embedding(
        &self,
        scope: &WorktreeScope,
        record: &EmbeddingRecord,
    ) -> Result<(), BackendError> {
        self.store
            .upsert_embedding(scope, record)
            .map_err(|e| self.map_err(scope, e))
    }

    fn prune_stale(
        &self,
        scope: &WorktreeScope,
        live_ids: &HashSet<String>,
        embed_scope: EmbedScope,
        model: &str,
    ) -> Result<usize, BackendError> {
        if embed_scope == EmbedScope::All {
            return self
                .store
                .prune_stale_embeddings(scope, model, live_ids)
                .map_err(|e| self.map_err(scope, e));
        }

        // Preserve existing rows belonging to other scopes while pruning stale
        // rows within `embed_scope`.
        let mut keep_ids = live_ids.clone();
        let existing = self
            .store
            .list_embedding_blobs(scope, model)
            .map_err(|e| self.map_err(scope, e))?;
        for key in existing.into_keys() {
            let is_code_key = key.starts_with("sym:");
            let in_scope = match embed_scope {
                EmbedScope::Docs => !is_code_key,
                EmbedScope::Code => is_code_key,
                EmbedScope::All => true,
            };
            if !in_scope {
                keep_ids.insert(key);
            }
        }
        self.store
            .prune_stale_embeddings(scope, model, &keep_ids)
            .map_err(|e| self.map_err(scope, e))
    }

    fn count_embeddings(&self, scope: &WorktreeScope) -> Result<usize, BackendError> {
        self.store
            .count_embeddings(scope)
            .map_err(|e| self.map_err(scope, e))
    }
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
    if params.max_chunks == Some(0) {
        return Err(BackendError::InvalidArgument(
            "embed `max_chunks` must be >= 1".to_string(),
        ));
    }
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
            index_state: Some(index_state),
        });
    };

    let embed_gpu = intel_proto::GpuConfig {
        embed_url: Some(embed_url.to_string()),
        embed_model: config.gpu.embed_model.clone(),
        ..intel_proto::GpuConfig::default()
    };
    let client = LocalGpuClient::from_gpu_config(&embed_gpu).map_err(|err| {
        BackendError::ConfigInvalid(format!("invalid intel.gpu.embed_url {embed_url:?}: {err}"))
    })?;
    let provider = HttpEmbeddingProvider::new(client);

    let mut effective_model = provider
        .resolve_embed_model(Instant::now() + EMBED_PROBE_TIMEOUT)
        .map_err(|err| BackendError::Unevaluated {
            code: codes::U_INTEL_UNAVAILABLE.to_string(),
            message: format!("embedding server at {embed_url} is unreachable: {err}"),
            index_state: Some(index_state.clone()),
        })?;

    let chunks = source.list_chunks(scope, params.scope)?;
    let all_ids: Vec<String> = chunks.iter().map(|c| c.item_id.clone()).collect();
    let live_ids: HashSet<String> = all_ids.iter().cloned().collect();
    let existing = source.existing_embeddings(scope, &all_ids, &effective_model)?;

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

    if let Some(max_chunks) = params.max_chunks {
        to_embed.truncate(max_chunks);
    }

    let batch_size = params
        .batch_size
        .unwrap_or(DEFAULT_EMBED_BATCH_SIZE)
        .clamp(MIN_EMBED_BATCH_SIZE, MAX_EMBED_BATCH_SIZE);

    let mut chunks_embedded = 0usize;
    let total_batches = to_embed.len().div_ceil(batch_size);

    for (batch_idx, batch) in to_embed.chunks(batch_size).enumerate() {
        let redacted_inputs: Vec<String> = batch
            .iter()
            .map(|c| {
                redact_as(
                    &c.text,
                    TextKind::from_path(c.path.as_deref().unwrap_or("")),
                )
                .text
            })
            .collect();

        let (vectors, returned_model) = embed_batch_with_retry(
            &provider,
            &effective_model,
            &redacted_inputs,
            embed_url,
            &index_state,
            &EMBED_RETRY_BACKOFFS_MS,
        )?;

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

fn embed_batch_with_retry(
    provider: &HttpEmbeddingProvider,
    model: &str,
    inputs: &[String],
    embed_url: &str,
    index_state: &IndexState,
    backoffs_ms: &[u64],
) -> Result<(Vec<Vec<f32>>, String), BackendError> {
    let mut attempt = 0usize;
    loop {
        match provider.embed_with_model(model, inputs, Instant::now() + EMBED_BATCH_TIMEOUT) {
            Ok(res) => return Ok(res),
            Err(err) => {
                let transient = matches!(
                    &err,
                    RetrievalError::Http(http_err) if is_transient_embed_error(http_err)
                );
                if attempt < backoffs_ms.len() && transient {
                    let delay = backoffs_ms[attempt];
                    attempt += 1;
                    if delay > 0 {
                        thread::sleep(Duration::from_millis(delay));
                    }
                    continue;
                }
                return Err(BackendError::Unevaluated {
                    code: codes::U_INTEL_UNAVAILABLE.to_string(),
                    message: format!(
                        "embedding request to {embed_url} failed after {} attempt(s): {err}",
                        attempt + 1
                    ),
                    index_state: Some(index_state.clone()),
                });
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::{Read, Write};
    use std::net::TcpListener;
    use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
    use std::sync::Mutex;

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
            _model: &str,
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
            Self::start_with_scripted_errors(model_name, Vec::new())
        }

        /// Starts a mock `/v1/embeddings` server that responds to the first
        /// `scripted_errors.len()` POST calls with `(status, reason, body)` before
        /// serving normal embeddings.
        fn start_with_scripted_errors(
            model_name: &str,
            scripted_errors: Vec<(u16, &'static str, String)>,
        ) -> Self {
            let listener = TcpListener::bind("127.0.0.1:0").expect("bind mock embed server");
            let port = listener.local_addr().unwrap().port();
            listener.set_nonblocking(true).unwrap();

            let stop = Arc::new(AtomicBool::new(false));
            let stop_bg = Arc::clone(&stop);
            let embed_calls = Arc::new(AtomicUsize::new(0));
            let calls_bg = Arc::clone(&embed_calls);
            let bodies = Arc::new(Mutex::new(Vec::new()));
            let bodies_bg = Arc::clone(&bodies);
            let scripted = Arc::new(Mutex::new(std::collections::VecDeque::from(
                scripted_errors,
            )));
            let scripted_bg = Arc::clone(&scripted);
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

                            let (status_line, resp_body) =
                                if req_head.starts_with("GET /v1/models ") {
                                    (
                                        "200 OK".to_string(),
                                        serde_json::json!({
                                            "object": "list",
                                            "data": [{ "id": model_owned }]
                                        })
                                        .to_string(),
                                    )
                                } else {
                                    calls_bg.fetch_add(1, Ordering::AcqRel);
                                    bodies_bg.lock().unwrap().push(req_body.clone());
                                    if let Some((code, reason, body)) =
                                        scripted_bg.lock().unwrap().pop_front()
                                    {
                                        (format!("{code} {reason}"), body)
                                    } else {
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
                                        (
                                            "200 OK".to_string(),
                                            serde_json::json!({
                                                "model": model_owned,
                                                "data": data
                                            })
                                            .to_string(),
                                        )
                                    }
                                };

                            let resp = format!(
                                "HTTP/1.1 {status_line}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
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
                ..Default::default()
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
                ..Default::default()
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
                ..Default::default()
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
                ..Default::default()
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

    #[test]
    fn embed_propagates_explicit_gpu_embed_model_override() {
        let srv = MockEmbedServer::start("server-advertised-model");
        let scope = WorktreeScope::new("/repo/.git", "/repo");
        let idx_state = IndexState::ready("abc123", 0);
        let cfg = IntelConfig {
            gpu: GpuConfig {
                embed_url: Some(srv.url.clone()),
                embed_model: Some("qwen3-embedding:0.6b".to_string()),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };
        let source = InMemoryEmbedSource::new(vec![EmbedChunk {
            item_id: "doc:README.md:intro".to_string(),
            kind: "doc".to_string(),
            path: Some("README.md".to_string()),
            blob_sha: Some("sha1".to_string()),
            text: "Hello embeddings".to_string(),
        }]);

        let res = run_embed(
            &source,
            &scope,
            &cfg,
            &EmbedParams {
                scope: EmbedScope::Docs,
                force: false,
                batch_size: Some(8),
                ..Default::default()
            },
            idx_state,
        )
        .expect("embed with explicit model");
        assert_eq!(res.model, "qwen3-embedding:0.6b");
        let bodies = srv.bodies.lock().unwrap();
        assert_eq!(bodies.len(), 1);
        let req_json: serde_json::Value = serde_json::from_str(&bodies[0]).expect("json req");
        assert_eq!(req_json["model"].as_str(), Some("qwen3-embedding:0.6b"));
    }

    #[test]
    fn embed_retries_transient_ollama_tokenize_eof_and_5xx_then_succeeds() {
        assert!(is_transient_embed_error(&HttpError::HttpStatus {
            status: 400,
            body_excerpt:
                r#"{"error":{"message":"Post \"http://127.0.0.1:41234/tokenize\": EOF"}}"#
                    .to_string(),
        }));
        assert!(is_transient_embed_error(&HttpError::HttpStatus {
            status: 503,
            body_excerpt: "service overloaded".to_string(),
        }));
        assert!(!is_transient_embed_error(&HttpError::HttpStatus {
            status: 400,
            body_excerpt: r#"{"error":{"message":"model \"nope\" not found"}}"#.to_string(),
        }));

        // 2 transient failures (Ollama /tokenize EOF + HTTP 503) followed by 200 OK.
        let srv = MockEmbedServer::start_with_scripted_errors(
            "qwen3-embedding:0.6b",
            vec![
                (
                    400,
                    "Bad Request",
                    r#"{"error":{"message":"Post \"http://127.0.0.1:41234/tokenize\": EOF"}}"#
                        .to_string(),
                ),
                (
                    503,
                    "Service Unavailable",
                    r#"{"error":"runner restarting"}"#.to_string(),
                ),
            ],
        );
        let scope = WorktreeScope::new("/repo/.git", "/repo");
        let idx_state = IndexState::ready("abc123", 0);
        let cfg = IntelConfig {
            gpu: GpuConfig {
                embed_url: Some(srv.url.clone()),
                embed_model: Some("qwen3-embedding:0.6b".to_string()),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };
        let source = InMemoryEmbedSource::new(vec![
            EmbedChunk {
                item_id: "doc:a".to_string(),
                kind: "doc".to_string(),
                path: Some("docs/a.md".to_string()),
                blob_sha: Some("sha1".to_string()),
                text: "Chunk A".to_string(),
            },
            EmbedChunk {
                item_id: "doc:b".to_string(),
                kind: "doc".to_string(),
                path: Some("docs/b.md".to_string()),
                blob_sha: Some("sha2".to_string()),
                text: "Chunk B".to_string(),
            },
        ]);

        let res = run_embed(
            &source,
            &scope,
            &cfg,
            &EmbedParams {
                scope: EmbedScope::Docs,
                force: false,
                batch_size: Some(32),
                ..Default::default()
            },
            idx_state,
        )
        .expect("transient errors should recover via bounded retry");

        assert_eq!(res.chunks_embedded, 2);
        assert_eq!(res.total_embeddings, 2);
        assert_eq!(srv.embed_calls.load(Ordering::Acquire), 3);
    }

    #[test]
    fn embed_does_not_retry_permanent_400_errors() {
        let srv = MockEmbedServer::start_with_scripted_errors(
            "qwen3-embedding:0.6b",
            vec![(
                400,
                "Bad Request",
                r#"{"error":{"message":"model \"missing\" not found"}}"#.to_string(),
            )],
        );
        let scope = WorktreeScope::new("/repo/.git", "/repo");
        let idx_state = IndexState::ready("abc123", 0);
        let cfg = IntelConfig {
            gpu: GpuConfig {
                embed_url: Some(srv.url.clone()),
                embed_model: Some("qwen3-embedding:0.6b".to_string()),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };
        let source = InMemoryEmbedSource::new(vec![EmbedChunk {
            item_id: "doc:a".to_string(),
            kind: "doc".to_string(),
            path: Some("docs/a.md".to_string()),
            blob_sha: Some("sha1".to_string()),
            text: "Chunk A".to_string(),
        }]);

        let err = run_embed(
            &source,
            &scope,
            &cfg,
            &EmbedParams {
                scope: EmbedScope::Docs,
                force: false,
                batch_size: Some(32),
                ..Default::default()
            },
            idx_state,
        )
        .unwrap_err();
        assert!(matches!(
            err,
            BackendError::Unevaluated { ref code, .. } if code == codes::U_INTEL_UNAVAILABLE
        ));
        assert_eq!(srv.embed_calls.load(Ordering::Acquire), 1);
    }

    #[test]
    fn embed_gpu_friendly_defaults_and_max_chunks_bounded_resumable_passes() {
        assert_eq!(DEFAULT_EMBED_BATCH_SIZE, 16);
        assert_eq!(INTER_BATCH_SLEEP_MS, 50);

        let srv = MockEmbedServer::start("qwen3-embedding:0.6b");
        let scope = WorktreeScope::new("/repo/.git", "/repo");
        let idx_state = IndexState::ready("abc123", 0);
        let cfg = IntelConfig {
            gpu: GpuConfig {
                embed_url: Some(srv.url.clone()),
                embed_model: Some("qwen3-embedding:0.6b".to_string()),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };

        let chunks: Vec<EmbedChunk> = (1..=5)
            .map(|i| EmbedChunk {
                item_id: format!("doc:sec-{i}"),
                kind: "doc".to_string(),
                path: Some(format!("docs/sec_{i}.md")),
                blob_sha: Some(format!("sha-{i}")),
                text: format!("Section {i} body"),
            })
            .collect();
        let source = InMemoryEmbedSource::new(chunks);

        // Pass 1: max_chunks = 2 -> embeds 2 chunks, stops politely.
        let p1 = run_embed(
            &source,
            &scope,
            &cfg,
            &EmbedParams {
                scope: EmbedScope::Docs,
                force: false,
                batch_size: Some(2),
                max_chunks: Some(2),
            },
            idx_state.clone(),
        )
        .expect("pass 1");
        assert_eq!(p1.chunks_embedded, 2);
        assert_eq!(p1.chunks_skipped, 0);
        assert_eq!(p1.chunks_deleted, 0);
        assert_eq!(p1.total_embeddings, 2);
        assert_eq!(srv.embed_calls.load(Ordering::Acquire), 1);

        // Pass 2: max_chunks = 2 -> skips first 2 cached chunks, embeds next 2.
        let p2 = run_embed(
            &source,
            &scope,
            &cfg,
            &EmbedParams {
                scope: EmbedScope::Docs,
                force: false,
                batch_size: Some(2),
                max_chunks: Some(2),
            },
            idx_state.clone(),
        )
        .expect("pass 2");
        assert_eq!(p2.chunks_embedded, 2);
        assert_eq!(p2.chunks_skipped, 2);
        assert_eq!(p2.chunks_deleted, 0);
        assert_eq!(p2.total_embeddings, 4);
        assert_eq!(srv.embed_calls.load(Ordering::Acquire), 2);

        // Pass 3: max_chunks = 2 -> skips 4 cached chunks, embeds remaining 1.
        let p3 = run_embed(
            &source,
            &scope,
            &cfg,
            &EmbedParams {
                scope: EmbedScope::Docs,
                force: false,
                batch_size: Some(2),
                max_chunks: Some(2),
            },
            idx_state.clone(),
        )
        .expect("pass 3");
        assert_eq!(p3.chunks_embedded, 1);
        assert_eq!(p3.chunks_skipped, 4);
        assert_eq!(p3.total_embeddings, 5);
        assert_eq!(srv.embed_calls.load(Ordering::Acquire), 3);

        // Pass 4: all 5 cached -> 0 new HTTP embed calls.
        let p4 = run_embed(
            &source,
            &scope,
            &cfg,
            &EmbedParams {
                scope: EmbedScope::Docs,
                force: false,
                batch_size: Some(2),
                max_chunks: Some(2),
            },
            idx_state.clone(),
        )
        .expect("pass 4");
        assert_eq!(p4.chunks_embedded, 0);
        assert_eq!(p4.chunks_skipped, 5);
        assert_eq!(p4.total_embeddings, 5);
        assert_eq!(srv.embed_calls.load(Ordering::Acquire), 3);

        // max_chunks: Some(0) over RPC rejected with BackendError::InvalidArgument (matching CLI).
        let zero_err = run_embed(
            &source,
            &scope,
            &cfg,
            &EmbedParams {
                scope: EmbedScope::Docs,
                force: false,
                batch_size: Some(2),
                max_chunks: Some(0),
            },
            idx_state,
        )
        .unwrap_err();
        assert!(matches!(zero_err, BackendError::InvalidArgument(_)));
    }
}
