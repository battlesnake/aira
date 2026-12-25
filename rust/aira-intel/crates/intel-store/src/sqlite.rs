//! Shared SQLite index store (`SqliteIndexStore`) implementing `IndexStore`,
//! `IndexWriter`, `EmbeddingStore`, and `VerifiedCacheStore`.

use std::cell::RefCell;
use std::collections::{BTreeMap, HashMap, HashSet};
use std::fs;
use std::path::{Component, Path, PathBuf};
use std::sync::{Arc, Mutex, OnceLock, RwLock};
use std::time::{SystemTime, UNIX_EPOCH};

use intel_parse::{
    resolve_doc_metadata, DefaultMarkdownExtractor, DefaultScipIngester, MarkdownExtractor,
    ParsedFile, ParserRegistry, ScipIngester,
};
use intel_proto::{
    escape_fts5_term, expand_fts_or_query, normalize_rel_path, redact_secrets,
    split_identifier_tokens, CommitRecord, DocSection, EdgeConfidence, EdgeRecord, EmbedScope,
    IndexState, IndexStatus, LedgerRecord, PluginMode, SourceSlice, SymbolKind, SymbolRecord,
    SyncData,
};
use rayon::prelude::*;
use rusqlite::{params, Connection, OptionalExtension};

use crate::git;
use crate::ledger::{is_ledger_path, parse_ledger_file, try_load_aira_config};
use crate::overlay::{
    build_exclude_globset, compute_overlay, count_overlay_files, is_markdown_path,
    run_edges_plugin, OverlayCache, OverlaySnapshot,
};
use crate::schema::{
    compute_symbol_ident_tokens, decode_vector, encode_vector, open_and_migrate, rebuild_fts_docs,
    rebuild_fts_files, rebuild_fts_symbols, resolve_db_path,
};
use crate::traits::{
    EmbedChunk, EmbeddingMatch, EmbeddingRecord, EmbeddingStore, VectorEncoding,
    VerifiedCacheEntry, VerifiedCacheStore,
};
use crate::{IndexStore, IndexWriter, RepoMapStats, StoreError, WorktreeScope};

const MAX_INDEXED_FILE_BYTES: usize = 4 * 1024 * 1024;
const DEFAULT_COMMIT_HISTORY_LIMIT: usize = 500;
const EMBED_COMMIT_HISTORY_LIMIT: i64 = 200;
const MAX_EMBED_CHUNK_BYTES: usize = 8192;
pub const ENV_AIRA_INTEL_THREADS: &str = "AIRA_INTEL_THREADS";

/// Resolves the bounded Rayon worker thread count used during `sync`/`index`.
/// Defaults to `(available_parallelism / 2).clamp(2, 6)` to prevent vCPU starvation
/// on dev workstations and WSL2 hosts, overridable via `AIRA_INTEL_THREADS`.
pub fn resolve_sync_threads() -> usize {
    let available = std::thread::available_parallelism()
        .map(std::num::NonZeroUsize::get)
        .unwrap_or(4);
    let env_override = std::env::var(ENV_AIRA_INTEL_THREADS).ok();
    resolve_sync_threads_from(available, env_override.as_deref())
}

pub fn resolve_sync_threads_from(available: usize, env_override: Option<&str>) -> usize {
    if let Some(raw) = env_override.map(str::trim).filter(|s| !s.is_empty()) {
        if let Ok(parsed) = raw.parse::<usize>() {
            if parsed >= 1 {
                return parsed;
            }
        }
    }
    (available / 2).clamp(2, 6)
}

#[derive(Debug, Clone)]
enum StoreLocation {
    /// `<cache_root>/<sha256(repo_common_dir)[..32]>.sqlite` (default XDG cache dir when `None`).
    CacheDir(Option<PathBuf>),
    /// Single explicit SQLite file path (convenient for isolated tests).
    ExplicitPath(PathBuf),
}

#[derive(Default)]
struct RpcOverlayScopeState {
    depth: usize,
    snapshots: HashMap<(String, String), Arc<OverlaySnapshot>>,
    wt_heads: HashMap<String, Option<String>>,
}

thread_local! {
    static RPC_OVERLAY_SCOPE: RefCell<RpcOverlayScopeState> =
        RefCell::new(RpcOverlayScopeState::default());
}

/// RAII guard activating per-RPC thread-local caching of materialized
/// [`OverlaySnapshot`] and worktree `HEAD` lookups. Dropping the outermost
/// guard immediately clears the snapshot so subsequent RPCs always observe
/// fresh worktree state with zero staleness.
#[derive(Debug)]
pub struct RpcOverlayGuard {
    _private: (),
}

impl RpcOverlayGuard {
    fn enter() -> Self {
        RPC_OVERLAY_SCOPE.with(|cell| {
            let mut st = cell.borrow_mut();
            st.depth += 1;
        });
        Self { _private: () }
    }
}

impl Drop for RpcOverlayGuard {
    fn drop(&mut self) {
        RPC_OVERLAY_SCOPE.with(|cell| {
            let mut st = cell.borrow_mut();
            st.depth = st.depth.saturating_sub(1);
            if st.depth == 0 {
                st.snapshots.clear();
                st.wt_heads.clear();
            }
        });
    }
}

fn clear_thread_local_overlay_scope() {
    RPC_OVERLAY_SCOPE.with(|cell| {
        let mut st = cell.borrow_mut();
        st.snapshots.clear();
        st.wt_heads.clear();
    });
}

/// 65,536-entry IEEE 754 binary16 -> binary32 lookup table (256 KiB, L2-resident)
/// used by the contiguous in-memory vector scan cache.
fn f16_lut() -> &'static [f32; 65536] {
    static LUT: OnceLock<Box<[f32; 65536]>> = OnceLock::new();
    LUT.get_or_init(|| {
        let mut table = vec![0.0f32; 65536].into_boxed_slice();
        for (i, slot) in table.iter_mut().enumerate() {
            *slot = intel_proto::f16_to_f32(i as u16);
        }
        table
            .try_into()
            .expect("boxed f16 LUT slice has exact length 65536")
    })
}

#[derive(Debug)]
struct CachedEmbeddingRow {
    key: String,
    kind: String,
    path: Option<String>,
    blob_sha: Option<String>,
    dim: usize,
    offset: usize,
    is_f16: bool,
    inv_norm: f64,
}

#[derive(Debug)]
struct EmbeddingMatrixCache {
    /// `(COUNT(*), COALESCE(MAX(updated_at), 0), COALESCE(SUM(rowid), 0))`
    /// invalidates automatically on both in-process and cross-process mutations.
    fingerprint: (i64, i64, i64),
    rows: Vec<CachedEmbeddingRow>,
    f16_pool: Vec<u16>,
    f32_pool: Vec<f32>,
}

/// Production SQLite-backed code/doc/ledger/commit/vector index with
/// synchronous per-worktree live overlay.
#[derive(Debug)]
pub struct SqliteIndexStore {
    location: StoreLocation,
    conns: RwLock<HashMap<PathBuf, Arc<Mutex<Connection>>>>,
    overlay_cache: OverlayCache,
    embedding_caches: Mutex<HashMap<PathBuf, Arc<EmbeddingMatrixCache>>>,
    sync_lock: Mutex<()>,
}

impl Default for SqliteIndexStore {
    fn default() -> Self {
        Self::new()
    }
}

impl SqliteIndexStore {
    /// Creates a store placing per-repo SQLite DBs under `$XDG_CACHE_HOME/aira/intel/`
    /// (falling back to `$HOME/.cache/aira/intel/`).
    pub fn new() -> Self {
        Self {
            location: StoreLocation::CacheDir(None),
            conns: RwLock::new(HashMap::new()),
            overlay_cache: OverlayCache::new(),
            embedding_caches: Mutex::new(HashMap::new()),
            sync_lock: Mutex::new(()),
        }
    }

    /// Creates a store placing per-repo SQLite DBs under `cache_dir`.
    pub fn with_cache_dir(cache_dir: impl Into<PathBuf>) -> Self {
        Self {
            location: StoreLocation::CacheDir(Some(cache_dir.into())),
            conns: RwLock::new(HashMap::new()),
            overlay_cache: OverlayCache::new(),
            embedding_caches: Mutex::new(HashMap::new()),
            sync_lock: Mutex::new(()),
        }
    }

    /// Creates a store backed by a single explicit SQLite DB path.
    pub fn with_db_path(db_path: impl Into<PathBuf>) -> Self {
        Self {
            location: StoreLocation::ExplicitPath(db_path.into()),
            conns: RwLock::new(HashMap::new()),
            overlay_cache: OverlayCache::new(),
            embedding_caches: Mutex::new(HashMap::new()),
            sync_lock: Mutex::new(()),
        }
    }

    fn invalidate_embedding_cache(&self, db_path: &Path) {
        if let Ok(mut guard) = self.embedding_caches.lock() {
            guard.remove(db_path);
        }
    }

    fn load_embedding_matrix_cache(
        &self,
        scope: &WorktreeScope,
    ) -> Result<Arc<EmbeddingMatrixCache>, StoreError> {
        let db_path = self.db_path_for_scope(scope);
        let conn_arc = self.connection_for_scope(scope)?;
        let conn = lock_conn(&conn_arc)?;

        let fingerprint: (i64, i64, i64) = conn
            .query_row(
                "SELECT COUNT(*), COALESCE(MAX(updated_at), 0), COALESCE(SUM(rowid), 0)
                 FROM embeddings",
                [],
                |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
            )
            .map_err(sql_err)?;

        if let Ok(guard) = self.embedding_caches.lock() {
            if let Some(cached) = guard.get(&db_path) {
                if cached.fingerprint == fingerprint {
                    return Ok(Arc::clone(cached));
                }
            }
        }

        let row_cap = fingerprint.0.max(0) as usize;
        let mut rows = Vec::with_capacity(row_cap);
        let mut f16_pool = Vec::new();
        let mut f32_pool = Vec::new();
        let lut = f16_lut();

        let mut stmt = conn
            .prepare(
                "SELECT key, kind, path, blob_sha, encoding, vector_blob
                 FROM embeddings",
            )
            .map_err(sql_err)?;

        let mut q = stmt.query([]).map_err(sql_err)?;
        while let Some(r) = q.next().map_err(sql_err)? {
            let key: String = r.get(0).map_err(sql_err)?;
            let row_kind: String = r.get(1).map_err(sql_err)?;
            let path: Option<String> = r.get(2).map_err(sql_err)?;
            let blob_sha: Option<String> = r.get(3).map_err(sql_err)?;
            let enc_str = r.get_ref(4).map_err(sql_err)?.as_str().unwrap_or("f16");
            let blob = r
                .get_ref(5)
                .map_err(sql_err)?
                .as_blob()
                .map_err(|e| StoreError::Backend(format!("embedding blob: {e}")))?;
            let encoding = VectorEncoding::from_str_lossy(enc_str);

            match encoding {
                VectorEncoding::F16 => {
                    let offset = f16_pool.len();
                    let dim = blob.len() / 2;
                    f16_pool.reserve(dim);
                    let mut norm_sq = 0.0f64;
                    for chunk in blob.chunks_exact(2) {
                        let bits = u16::from_le_bytes([chunk[0], chunk[1]]);
                        f16_pool.push(bits);
                        let v = f64::from(lut[bits as usize]);
                        norm_sq += v * v;
                    }
                    let norm = norm_sq.sqrt();
                    let inv_norm = if norm > 0.0 && norm.is_finite() {
                        1.0 / norm
                    } else {
                        0.0
                    };
                    rows.push(CachedEmbeddingRow {
                        key,
                        kind: row_kind,
                        path,
                        blob_sha,
                        dim,
                        offset,
                        is_f16: true,
                        inv_norm,
                    });
                }
                VectorEncoding::F32 => {
                    let offset = f32_pool.len();
                    let dim = blob.len() / 4;
                    f32_pool.reserve(dim);
                    let mut norm_sq = 0.0f64;
                    for chunk in blob.chunks_exact(4) {
                        let val = f32::from_le_bytes([chunk[0], chunk[1], chunk[2], chunk[3]]);
                        f32_pool.push(val);
                        let v = f64::from(val);
                        norm_sq += v * v;
                    }
                    let norm = norm_sq.sqrt();
                    let inv_norm = if norm > 0.0 && norm.is_finite() {
                        1.0 / norm
                    } else {
                        0.0
                    };
                    rows.push(CachedEmbeddingRow {
                        key,
                        kind: row_kind,
                        path,
                        blob_sha,
                        dim,
                        offset,
                        is_f16: false,
                        inv_norm,
                    });
                }
            }
        }
        drop(q);
        drop(stmt);
        drop(conn);

        let built = Arc::new(EmbeddingMatrixCache {
            fingerprint,
            rows,
            f16_pool,
            f32_pool,
        });
        if let Ok(mut guard) = self.embedding_caches.lock() {
            guard.insert(db_path, Arc::clone(&built));
        }
        Ok(built)
    }

    /// Begins a thread-local per-RPC overlay snapshot scope so repeated
    /// `IndexStore` calls within a single RPC spawn `git diff` / `git status`
    /// at most once per `(worktree_dir, base_sha)`.
    pub fn begin_rpc_overlay_scope(&self) -> RpcOverlayGuard {
        RpcOverlayGuard::enter()
    }

    /// Returns the resolved SQLite database file path for `scope`.
    pub fn db_path_for_scope(&self, scope: &WorktreeScope) -> PathBuf {
        match &self.location {
            StoreLocation::CacheDir(root) => {
                resolve_db_path(&scope.repo_common_dir, root.as_deref())
            }
            StoreLocation::ExplicitPath(p) => p.clone(),
        }
    }

    /// Returns the number of cached overlay entries currently held in memory.
    pub fn overlay_cache_len(&self) -> usize {
        self.overlay_cache.len()
    }

    /// Performs an incremental (or forced full) base-index sync and returns both
    /// the updated [`IndexState`] and detailed [`SyncData`] counters.
    pub fn sync_with_report(
        &mut self,
        scope: &WorktreeScope,
        force: bool,
    ) -> Result<(IndexState, SyncData), StoreError> {
        self.sync_with_report_shared(scope, force)
    }

    /// Thread-safe `&self` variant of [`Self::sync_with_report`] serialized via
    /// an internal sync lock, allowing a single shared `Arc<SqliteIndexStore>`
    /// across both readers and writers so sync immediately invalidates caches.
    pub fn sync_with_report_shared(
        &self,
        scope: &WorktreeScope,
        force: bool,
    ) -> Result<(IndexState, SyncData), StoreError> {
        let _sync_guard = self
            .sync_lock
            .lock()
            .map_err(|_| StoreError::Backend("sync lock poisoned".to_string()))?;
        let wt = Path::new(&scope.worktree_dir);
        if !wt.exists() {
            return Err(StoreError::NotFound(format!(
                "worktree_dir does not exist: {}",
                scope.worktree_dir
            )));
        }

        let conn_arc = self.connection_for_scope(scope)?;
        let prev_base_sha = {
            let conn = lock_conn(&conn_arc)?;
            let prev = read_meta(&conn, "base_sha")?;
            write_meta_status(
                &conn,
                prev.as_deref(),
                IndexStatus::Building,
                false,
                &scope.repo_common_dir,
            )?;
            prev
        };

        let build_result = self.run_base_sync(&conn_arc, scope, force);
        match build_result {
            Ok((base_sha, report)) => {
                self.overlay_cache.clear_worktree(&scope.worktree_dir);
                clear_thread_local_overlay_scope();
                let (cfg, _) = try_load_aira_config(wt)?;
                let excludes = build_exclude_globset(
                    &cfg.intel
                        .as_ref()
                        .map(|i| i.exclude_globs.clone())
                        .unwrap_or_default(),
                );
                let overlay_files = count_overlay_files(scope, &base_sha, &excludes).unwrap_or(0);
                Ok((IndexState::ready(base_sha, overlay_files), report))
            }
            Err(err) => {
                if let Ok(conn) = lock_conn(&conn_arc) {
                    let _ = write_meta_status(
                        &conn,
                        prev_base_sha.as_deref(),
                        IndexStatus::Error,
                        false,
                        &scope.repo_common_dir,
                    );
                }
                Err(err)
            }
        }
    }

    fn run_base_sync(
        &self,
        conn_arc: &Arc<Mutex<Connection>>,
        scope: &WorktreeScope,
        force: bool,
    ) -> Result<(String, SyncData), StoreError> {
        let wt = Path::new(&scope.worktree_dir);
        let (cfg, _) = try_load_aira_config(wt)?;
        let intel_cfg = cfg.intel.clone().unwrap_or_default();
        let excludes = build_exclude_globset(&intel_cfg.exclude_globs);
        let registry = ParserRegistry::from_config(&intel_cfg)?;

        let head_sha = git::head_sha(wt)?;
        let tracked = git::list_tracked_blobs(wt)?;

        let existing_files: HashMap<String, String> = {
            let conn = lock_conn(conn_arc)?;
            load_existing_file_blobs(&conn)?
        };

        let mut tracked_map: HashMap<String, String> = HashMap::with_capacity(tracked.len());
        let mut to_index: Vec<(String, String)> = Vec::new();
        let mut files_skipped = 0usize;

        for (path, blob_sha) in tracked {
            if excludes.is_match(&path) || !should_index_path(&path, &registry, &cfg) {
                continue;
            }
            tracked_map.insert(path.clone(), blob_sha.clone());
            if !force && existing_files.get(&path).map(String::as_str) == Some(blob_sha.as_str()) {
                files_skipped += 1;
            } else {
                to_index.push((path, blob_sha));
            }
        }

        let deleted_paths: Vec<String> = existing_files
            .keys()
            .filter(|p| !tracked_map.contains_key(*p))
            .cloned()
            .collect();

        // Track invalidated old blob SHAs for verified_cache invalidation.
        let mut invalidated_blobs: Vec<String> = Vec::new();
        for p in &deleted_paths {
            if let Some(old_sha) = existing_files.get(p) {
                invalidated_blobs.push(old_sha.clone());
            }
        }
        for (p, new_sha) in &to_index {
            if let Some(old_sha) = existing_files.get(p) {
                if old_sha != new_sha {
                    invalidated_blobs.push(old_sha.clone());
                }
            }
        }

        // Batch-read only the blobs that actually changed.
        let shas_to_read: Vec<String> = to_index.iter().map(|(_, sha)| sha.clone()).collect();
        let blob_bytes = git::read_blobs_batch(wt, &shas_to_read)?;

        // Parse changed files in parallel on a dedicated bounded Rayon thread pool
        // so background indexing never starves the host UI / WSL2 vCPU scheduler.
        let md_extractor = DefaultMarkdownExtractor;
        let parse_all = || -> Vec<IndexedFileBundle> {
            to_index
                .par_iter()
                .filter_map(|(path, blob_sha)| {
                    let bytes = blob_bytes.get(blob_sha)?;
                    if bytes.len() > MAX_INDEXED_FILE_BYTES
                        || bytes.iter().take(8192).any(|&b| b == 0)
                    {
                        return None;
                    }

                    let source = String::from_utf8_lossy(bytes);
                    let line_count = source.lines().count() as u32;

                    let code = if registry.supports_path(path) {
                        registry.parse_file(path, &source, Some(blob_sha)).ok()
                    } else {
                        None
                    };

                    let mut docs = Vec::new();
                    let mut doc_bodies = Vec::new();
                    if is_markdown_path(path) {
                        let (weight, retired) = resolve_doc_metadata(path, &intel_cfg.docs);
                        if let Ok(sections) = md_extractor.parse_markdown(
                            path,
                            &source,
                            weight,
                            retired,
                            Some(blob_sha),
                        ) {
                            let lines: Vec<&str> = source.lines().collect();
                            for sec in &sections {
                                let start = sec.start_line.saturating_sub(1) as usize;
                                let end = (sec.end_line as usize).min(lines.len());
                                let body = if start < end {
                                    lines[start..end].join("\n")
                                } else {
                                    String::new()
                                };
                                doc_bodies.push(body);
                            }
                            docs = sections;
                        }
                    }

                    let ledger = if is_ledger_path(path, &cfg) {
                        parse_ledger_file(path, &source, &cfg)
                    } else {
                        None
                    };

                    let (language, kind) = if let Some(ref c) = code {
                        (c.language.clone(), "code".to_string())
                    } else if ledger.is_some() {
                        ("markdown".to_string(), "ledger".to_string())
                    } else if is_markdown_path(path) {
                        ("markdown".to_string(), "doc".to_string())
                    } else {
                        ("text".to_string(), "other".to_string())
                    };

                    Some(IndexedFileBundle {
                        path: path.clone(),
                        blob_sha: blob_sha.clone(),
                        language,
                        kind,
                        line_count,
                        code,
                        docs,
                        doc_bodies,
                        ledger,
                    })
                })
                .collect()
        };
        let sync_threads = resolve_sync_threads();
        let parsed_items: Vec<IndexedFileBundle> = match rayon::ThreadPoolBuilder::new()
            .num_threads(sync_threads)
            .thread_name(|idx| format!("intel-sync-{idx}"))
            .build()
        {
            Ok(pool) => pool.install(parse_all),
            Err(_) => parse_all(),
        };

        let commits = git::recent_commits(wt, None, DEFAULT_COMMIT_HISTORY_LIMIT)?;
        let now_ts = unix_now();

        // Commit everything atomically inside one SQLite transaction.
        let mut conn = lock_conn(conn_arc)?;
        let tx = conn
            .transaction()
            .map_err(|e| StoreError::Backend(format!("begin sync tx: {e}")))?;

        let mut paths_to_purge: Vec<&str> = deleted_paths.iter().map(String::as_str).collect();
        for item in &parsed_items {
            paths_to_purge.push(item.path.as_str());
        }
        let (deleted_syms, deleted_docs, deleted_files) =
            purge_paths_without_fts(&tx, &paths_to_purge)?;
        let rebuild_fts_syms = deleted_syms > 0;
        let rebuild_fts_doc = deleted_docs > 0;
        let rebuild_fts_file = deleted_files > 0;

        let mut symbols_indexed = 0usize;
        let mut edges_indexed = 0usize;

        for item in &parsed_items {
            tx.execute(
                "INSERT OR REPLACE INTO files (path, blob_sha, language, kind, line_count, indexed_at)
                 VALUES (?1, ?2, ?3, ?4, ?5, ?6)",
                params![
                    item.path,
                    item.blob_sha,
                    item.language,
                    item.kind,
                    item.line_count,
                    now_ts
                ],
            )
            .map_err(sql_err)?;
            if !rebuild_fts_file {
                insert_file_fts(&tx, &item.path, &item.language)?;
            }

            if let Some(ref parsed) = item.code {
                for sym in &parsed.symbols {
                    insert_symbol_row(&tx, sym, !rebuild_fts_syms)?;
                    symbols_indexed += 1;
                }
                for edge in &parsed.edges {
                    insert_edge_row(&tx, edge)?;
                    edges_indexed += 1;
                }
            }

            for (sec, body) in item.docs.iter().zip(item.doc_bodies.iter()) {
                tx.execute(
                    "INSERT INTO doc_sections
                     (path, heading, level, section_num, slug, start_line, end_line, token_estimate, weight, retired, blob_sha, body_text)
                     VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12)",
                    params![
                        sec.path,
                        sec.heading,
                        sec.level,
                        sec.section_num,
                        sec.slug,
                        sec.start_line,
                        sec.end_line,
                        sec.token_estimate,
                        sec.weight,
                        i32::from(sec.retired),
                        sec.blob_sha,
                        body
                    ],
                )
                .map_err(sql_err)?;
                if !rebuild_fts_doc {
                    let sec_id = tx.last_insert_rowid();
                    insert_doc_fts(&tx, sec_id, &sec.path, &sec.heading, &sec.slug, body)?;
                }
            }

            if let Some(ref ledger) = item.ledger {
                let fields_json =
                    serde_json::to_string(&ledger.fields).unwrap_or_else(|_| "{}".to_string());
                tx.execute(
                    "INSERT OR REPLACE INTO ledger_entries
                     (id, class, status, is_dead, title, file, fields_json, body_excerpt, blob_sha)
                     VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9)",
                    params![
                        ledger.id,
                        ledger.class,
                        ledger.status,
                        i32::from(ledger.is_dead),
                        ledger.title,
                        ledger.file,
                        fields_json,
                        ledger.body_excerpt,
                        item.blob_sha
                    ],
                )
                .map_err(sql_err)?;
            }
        }

        // Rebuild FTS5 indexes once per sync when any symbol/doc/file rows were purged,
        // avoiding O(N_deleted * N_fts_rows) full-table scans on UNINDEXED FTS columns.
        if rebuild_fts_syms {
            rebuild_fts_symbols(&tx)?;
        }
        if rebuild_fts_doc {
            rebuild_fts_docs(&tx)?;
        }
        if rebuild_fts_file {
            rebuild_fts_files(&tx)?;
        }

        // Refresh commits index.
        tx.execute("DELETE FROM commit_files", [])
            .map_err(sql_err)?;
        tx.execute("DELETE FROM commits", []).map_err(sql_err)?;
        tx.execute("DELETE FROM fts_commits", []).map_err(sql_err)?;
        for commit in &commits {
            let files_json =
                serde_json::to_string(&commit.files).unwrap_or_else(|_| "[]".to_string());
            let ledger_json =
                serde_json::to_string(&commit.ledger_ids).unwrap_or_else(|_| "[]".to_string());
            tx.execute(
                "INSERT OR REPLACE INTO commits
                 (sha, short_sha, author, timestamp, subject, files_json, ledger_ids_json)
                 VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)",
                params![
                    commit.sha,
                    commit.short_sha,
                    commit.author,
                    commit.timestamp,
                    commit.subject,
                    files_json,
                    ledger_json
                ],
            )
            .map_err(sql_err)?;
            for f in &commit.files {
                tx.execute(
                    "INSERT OR IGNORE INTO commit_files (sha, path) VALUES (?1, ?2)",
                    params![commit.sha, f],
                )
                .map_err(sql_err)?;
            }
            tx.execute(
                "INSERT INTO fts_commits (sha, subject, author, files, ledger_ids)
                 VALUES (?1, ?2, ?3, ?4, ?5)",
                params![
                    commit.sha,
                    commit.subject,
                    commit.author,
                    commit.files.join(" "),
                    commit.ledger_ids.join(" ")
                ],
            )
            .map_err(sql_err)?;
        }

        // Run configured `intel.plugins.edges` in full mode so incoming & outgoing
        // domain edges (e.g. mesh_calls, contract_binds) are persisted in SQLite
        // and visible to `inspect`, `impact`, and `intel-verify`.
        if let Some(ref argv) = intel_cfg.plugins.edges {
            let plugin_edges = run_edges_plugin(argv, wt, &[], PluginMode::Full);
            tx.execute("DELETE FROM edges WHERE confidence = 'plugin'", [])
                .map_err(sql_err)?;
            for edge in &plugin_edges {
                let mut normalized = edge.clone();
                normalized.file = normalize_rel_path(&edge.file);
                normalized.confidence = EdgeConfidence::Plugin;
                insert_edge_row(&tx, &normalized)?;
                edges_indexed += 1;
            }
        }

        // Invalidate verified_cache rows referencing stale blobs in a single pass.
        if !invalidated_blobs.is_empty() {
            let _ = invalidate_cache_by_blobs_in_tx(&tx, &invalidated_blobs)?;
        }

        // Mark index ready atomically.
        write_meta_status(
            &tx,
            Some(&head_sha),
            IndexStatus::Ready,
            true,
            &scope.repo_common_dir,
        )?;
        tx.commit()
            .map_err(|e| StoreError::Backend(format!("commit sync tx: {e}")))?;

        let report = SyncData {
            base_sha: Some(head_sha.clone()),
            files_indexed: parsed_items.len(),
            files_skipped,
            symbols_indexed,
            edges_indexed,
        };
        Ok((head_sha, report))
    }

    fn connection_for_scope(
        &self,
        scope: &WorktreeScope,
    ) -> Result<Arc<Mutex<Connection>>, StoreError> {
        let path = self.db_path_for_scope(scope);
        if let Ok(map) = self.conns.read() {
            if let Some(conn) = map.get(&path) {
                return Ok(Arc::clone(conn));
            }
        }
        let conn = open_and_migrate(&path)?;
        let arc = Arc::new(Mutex::new(conn));
        if let Ok(mut map) = self.conns.write() {
            let entry = map.entry(path).or_insert_with(|| Arc::clone(&arc));
            return Ok(Arc::clone(entry));
        }
        Ok(arc)
    }

    /// Reads base index readiness state and fails closed with `StoreError::IndexNotReady`
    /// unless the base index is `Ready` and `complete`.
    fn require_ready_base(
        &self,
        scope: &WorktreeScope,
    ) -> Result<(Arc<Mutex<Connection>>, String), StoreError> {
        let path = self.db_path_for_scope(scope);
        if !path.exists() {
            return Err(StoreError::IndexNotReady(
                "base index missing (run sync first)".to_string(),
            ));
        }
        let conn_arc = self.connection_for_scope(scope)?;
        let conn = lock_conn(&conn_arc)?;
        let state = read_base_index_state(&conn)?;
        if state.status != IndexStatus::Ready || !state.complete {
            return Err(StoreError::IndexNotReady(format!(
                "base index status is {:?} (complete={})",
                state.status, state.complete
            )));
        }
        let base_sha = state
            .base_sha
            .ok_or_else(|| StoreError::IndexNotReady("base index missing base_sha".to_string()))?;
        drop(conn);
        Ok((conn_arc, base_sha))
    }

    fn load_overlay_for_query(
        &self,
        scope: &WorktreeScope,
        base_sha: &str,
    ) -> Result<Arc<OverlaySnapshot>, StoreError> {
        let scope_key = (scope.worktree_dir.clone(), base_sha.to_string());
        let cached_in_rpc = RPC_OVERLAY_SCOPE.with(|cell| {
            let st = cell.borrow();
            if st.depth > 0 {
                st.snapshots.get(&scope_key).cloned()
            } else {
                None
            }
        });
        if let Some(snap) = cached_in_rpc {
            return Ok(snap);
        }

        let wt = Path::new(&scope.worktree_dir);
        let (cfg, config_hash) = try_load_aira_config(wt)?;
        let intel_cfg = cfg.intel.clone().unwrap_or_default();
        let excludes = build_exclude_globset(&intel_cfg.exclude_globs);
        let registry = ParserRegistry::from_config(&intel_cfg)?;
        let snap = Arc::new(compute_overlay(
            scope,
            base_sha,
            &cfg,
            config_hash,
            &registry,
            &excludes,
            &self.overlay_cache,
        )?);

        RPC_OVERLAY_SCOPE.with(|cell| {
            let mut st = cell.borrow_mut();
            if st.depth > 0 {
                st.snapshots.insert(scope_key, Arc::clone(&snap));
            }
        });

        Ok(snap)
    }

    fn resolve_wt_head_cached(&self, wt: &Path) -> Option<String> {
        let key = wt.display().to_string();
        let cached = RPC_OVERLAY_SCOPE.with(|cell| {
            let st = cell.borrow();
            if st.depth > 0 {
                st.wt_heads.get(&key).cloned()
            } else {
                None
            }
        });
        if let Some(found) = cached {
            return found;
        }
        let head = git::head_sha(wt).ok();
        RPC_OVERLAY_SCOPE.with(|cell| {
            let mut st = cell.borrow_mut();
            if st.depth > 0 {
                st.wt_heads.insert(key, head.clone());
            }
        });
        head
    }

    /// Thread-safe `&self` variant of `IndexWriter::ingest_scip_file`.
    pub fn ingest_scip_file_shared(
        &self,
        scope: &WorktreeScope,
        scip_path: &Path,
    ) -> Result<usize, StoreError> {
        let _sync_guard = self
            .sync_lock
            .lock()
            .map_err(|_| StoreError::Backend("sync lock poisoned".to_string()))?;
        let bytes = fs::read(scip_path)?;
        let batch = DefaultScipIngester.ingest_scip(&bytes)?;

        let conn_arc = self.connection_for_scope(scope)?;
        let mut conn = lock_conn(&conn_arc)?;
        let tx = conn
            .transaction()
            .map_err(|e| StoreError::Backend(format!("begin scip tx: {e}")))?;

        for sym in &batch.symbols {
            let inserted = tx
                .execute(
                    "INSERT OR IGNORE INTO symbols
                     (id, name, qualified_name, kind, language, file, start_line, end_line, signature, parent_symbol, is_test, blob_sha)
                     VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12)",
                    params![
                        sym.id,
                        sym.name,
                        sym.qualified_name,
                        symbol_kind_to_str(sym.kind),
                        sym.language,
                        sym.file,
                        sym.start_line,
                        sym.end_line,
                        sym.signature,
                        sym.parent_symbol,
                        i32::from(sym.is_test),
                        sym.blob_sha
                    ],
                )
                .map_err(sql_err)?;
            if inserted > 0 {
                insert_symbol_fts(&tx, sym)?;
            }
        }

        let mut ingested = 0usize;
        for edge in &batch.edges {
            let meta_json = edge
                .meta
                .as_ref()
                .and_then(|v| serde_json::to_string(v).ok());

            let dst_candidates = expand_edge_dst_targets(&edge.dst);
            let mut upgraded_id: Option<i64> = None;
            for cand in &dst_candidates {
                if let Some(id) = tx
                    .query_row(
                        "SELECT id FROM edges
                         WHERE file = ?1 AND line = ?2 AND src = ?3 AND kind = ?4
                           AND confidence != 'scip'
                           AND (dst = ?5 OR dst LIKE '%.' || ?5 OR dst LIKE '%::' || ?5)
                         LIMIT 1",
                        params![edge.file, edge.line, edge.src, edge.kind, cand],
                        |row| row.get::<_, i64>(0),
                    )
                    .optional()
                    .map_err(sql_err)?
                {
                    upgraded_id = Some(id);
                    break;
                }
            }

            if let Some(id) = upgraded_id {
                tx.execute(
                    "UPDATE edges SET dst = ?1, confidence = 'scip', meta_json = ?2 WHERE id = ?3",
                    params![edge.dst, meta_json, id],
                )
                .map_err(sql_err)?;
                ingested += 1;
                continue;
            }

            let exists: Option<i64> = tx
                .query_row(
                    "SELECT id FROM edges
                     WHERE src = ?1 AND dst = ?2 AND kind = ?3 AND file = ?4 AND line = ?5 AND confidence = 'scip'
                     LIMIT 1",
                    params![edge.src, edge.dst, edge.kind, edge.file, edge.line],
                    |row| row.get(0),
                )
                .optional()
                .map_err(sql_err)?;

            if exists.is_none() {
                insert_edge_row(&tx, edge)?;
                ingested += 1;
            }
        }

        tx.commit()
            .map_err(|e| StoreError::Backend(format!("commit scip tx: {e}")))?;
        Ok(ingested)
    }

    /// Lists redacted chunks eligible for incremental vector embedding under `embed_scope`.
    /// - `EmbedScope::Docs`: non-retired `doc_sections` (`doc:<id>`), `ledger_entries`
    ///   (`ledger:<id>`), and recent `commits` (`commit:<sha>`, limit 200).
    /// - `EmbedScope::Code`: top-level `symbols` (`sym:<symbol_id>`).
    /// - `EmbedScope::All`: both `Docs` and `Code`.
    pub fn list_embeddable_chunks(
        &self,
        scope: &WorktreeScope,
        embed_scope: EmbedScope,
    ) -> Result<Vec<EmbedChunk>, StoreError> {
        let (conn_arc, _base_sha) = self.require_ready_base(scope)?;
        let conn = lock_conn(&conn_arc)?;
        let mut chunks = Vec::new();

        let include_docs = matches!(embed_scope, EmbedScope::Docs | EmbedScope::All);
        let include_code = matches!(embed_scope, EmbedScope::Code | EmbedScope::All);

        if include_docs {
            // 1. Non-retired doc_sections (skip paths already represented in ledger_entries
            //    so ledger files such as `docs/ledger/*.md` are never double-embedded).
            {
                let mut stmt = conn
                    .prepare(
                        "SELECT d.id, d.path, d.heading, COALESCE(d.blob_sha, ''), d.body_text
                         FROM doc_sections d
                         WHERE d.retired = 0
                           AND NOT EXISTS (SELECT 1 FROM ledger_entries l WHERE l.file = d.path)
                         ORDER BY d.id ASC",
                    )
                    .map_err(sql_err)?;
                let rows = stmt
                    .query_map([], |r| {
                        Ok((
                            r.get::<_, i64>(0)?,
                            r.get::<_, String>(1)?,
                            r.get::<_, String>(2)?,
                            r.get::<_, String>(3)?,
                            r.get::<_, String>(4)?,
                        ))
                    })
                    .map_err(sql_err)?;
                for row in rows {
                    let (id, path, heading, blob_sha, body_text) = row.map_err(sql_err)?;
                    let raw = format!("{path} — {heading}\n{body_text}");
                    let text = redact_and_clamp(&raw, MAX_EMBED_CHUNK_BYTES);
                    if !text.is_empty() {
                        chunks.push(EmbedChunk {
                            item_id: format!("doc:{id}"),
                            kind: "doc".to_string(),
                            path,
                            blob_sha,
                            text,
                        });
                    }
                }
            }

            // 2. Ledger entries
            {
                let mut stmt = conn
                    .prepare(
                        "SELECT id, status, title, file, COALESCE(body_excerpt, ''), COALESCE(blob_sha, '')
                         FROM ledger_entries
                         ORDER BY id ASC",
                    )
                    .map_err(sql_err)?;
                let rows = stmt
                    .query_map([], |r| {
                        Ok((
                            r.get::<_, String>(0)?,
                            r.get::<_, String>(1)?,
                            r.get::<_, String>(2)?,
                            r.get::<_, String>(3)?,
                            r.get::<_, String>(4)?,
                            r.get::<_, String>(5)?,
                        ))
                    })
                    .map_err(sql_err)?;
                for row in rows {
                    let (id, status, title, file, excerpt, blob_sha) = row.map_err(sql_err)?;
                    let raw = if excerpt.trim().is_empty() {
                        format!("{id} [{status}] {title}")
                    } else {
                        format!("{id} [{status}] {title}\n{excerpt}")
                    };
                    let text = redact_and_clamp(&raw, MAX_EMBED_CHUNK_BYTES);
                    if !text.is_empty() {
                        chunks.push(EmbedChunk {
                            item_id: format!("ledger:{id}"),
                            kind: "ledger".to_string(),
                            path: file,
                            blob_sha,
                            text,
                        });
                    }
                }
            }

            // 3. Recent commits (limit 200)
            {
                let mut stmt = conn
                    .prepare(
                        "SELECT sha, short_sha, subject, files_json, ledger_ids_json
                         FROM commits
                         ORDER BY timestamp DESC
                         LIMIT ?1",
                    )
                    .map_err(sql_err)?;
                let rows = stmt
                    .query_map(params![EMBED_COMMIT_HISTORY_LIMIT], |r| {
                        Ok((
                            r.get::<_, String>(0)?,
                            r.get::<_, String>(1)?,
                            r.get::<_, String>(2)?,
                            r.get::<_, String>(3)?,
                            r.get::<_, String>(4)?,
                        ))
                    })
                    .map_err(sql_err)?;
                for row in rows {
                    let (sha, short_sha, subject, files_json, ledger_json) =
                        row.map_err(sql_err)?;
                    let files: Vec<String> = serde_json::from_str(&files_json).unwrap_or_default();
                    let ledgers: Vec<String> =
                        serde_json::from_str(&ledger_json).unwrap_or_default();
                    let mut raw = format!("{short_sha} {subject}");
                    if !files.is_empty() {
                        raw.push_str("\nfiles: ");
                        raw.push_str(&files.join(", "));
                    }
                    if !ledgers.is_empty() {
                        raw.push_str("\nledgers: ");
                        raw.push_str(&ledgers.join(", "));
                    }
                    let text = redact_and_clamp(&raw, MAX_EMBED_CHUNK_BYTES);
                    if !text.is_empty() {
                        chunks.push(EmbedChunk {
                            item_id: format!("commit:{sha}"),
                            kind: "commit".to_string(),
                            path: files.first().cloned().unwrap_or_default(),
                            blob_sha: sha,
                            text,
                        });
                    }
                }
            }
        }

        if include_code {
            // 4. Top-level symbols
            let mut stmt = conn
                .prepare(
                    "SELECT id, qualified_name, file, COALESCE(signature, ''), COALESCE(blob_sha, '')
                     FROM symbols
                     WHERE parent_symbol IS NULL OR parent_symbol = ''
                     ORDER BY file ASC, start_line ASC, id ASC",
                )
                .map_err(sql_err)?;
            let rows = stmt
                .query_map([], |r| {
                    Ok((
                        r.get::<_, String>(0)?,
                        r.get::<_, String>(1)?,
                        r.get::<_, String>(2)?,
                        r.get::<_, String>(3)?,
                        r.get::<_, String>(4)?,
                    ))
                })
                .map_err(sql_err)?;
            for row in rows {
                let (id, qualified_name, file, signature, blob_sha) = row.map_err(sql_err)?;
                let raw = if signature.trim().is_empty() {
                    format!("{file} :: {qualified_name}")
                } else {
                    format!("{file} :: {qualified_name}\n{signature}")
                };
                let text = redact_and_clamp(&raw, MAX_EMBED_CHUNK_BYTES);
                if !text.is_empty() {
                    chunks.push(EmbedChunk {
                        item_id: format!("sym:{id}"),
                        kind: "symbol".to_string(),
                        path: file,
                        blob_sha,
                        text,
                    });
                }
            }
        }

        Ok(chunks)
    }

    /// Returns a map of `item_id -> blob_sha` for all persisted embeddings belonging to `model`.
    pub fn list_embedding_blobs(
        &self,
        scope: &WorktreeScope,
        model: &str,
    ) -> Result<HashMap<String, String>, StoreError> {
        let conn_arc = self.connection_for_scope(scope)?;
        let conn = lock_conn(&conn_arc)?;
        let mut stmt = conn
            .prepare("SELECT key, COALESCE(blob_sha, '') FROM embeddings WHERE model = ?1")
            .map_err(sql_err)?;
        let rows = stmt
            .query_map(params![model], |r| {
                Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?))
            })
            .map_err(sql_err)?;
        let mut out = HashMap::new();
        for row in rows {
            let (k, sha) = row.map_err(sql_err)?;
            out.insert(k, sha);
        }
        Ok(out)
    }

    /// Deletes embeddings for `model` whose `key` is not in `keep_ids`, returning
    /// the number of rows deleted.
    pub fn prune_stale_embeddings(
        &self,
        scope: &WorktreeScope,
        model: &str,
        keep_ids: &HashSet<String>,
    ) -> Result<usize, StoreError> {
        let conn_arc = self.connection_for_scope(scope)?;
        let mut conn = lock_conn(&conn_arc)?;
        let tx = conn.transaction().map_err(sql_err)?;
        let stale_keys: Vec<String> = {
            let mut stmt = tx
                .prepare("SELECT key FROM embeddings WHERE model = ?1")
                .map_err(sql_err)?;
            let rows = stmt
                .query_map(params![model], |r| r.get::<_, String>(0))
                .map_err(sql_err)?;
            let mut doomed = Vec::new();
            for row in rows {
                let k = row.map_err(sql_err)?;
                if !keep_ids.contains(&k) {
                    doomed.push(k);
                }
            }
            doomed
        };
        if !stale_keys.is_empty() {
            let mut del = tx
                .prepare("DELETE FROM embeddings WHERE key = ?1 AND model = ?2")
                .map_err(sql_err)?;
            for key in &stale_keys {
                del.execute(params![key, model]).map_err(sql_err)?;
            }
        }
        tx.commit().map_err(sql_err)?;
        drop(conn);
        if !stale_keys.is_empty() {
            let db_path = self.db_path_for_scope(scope);
            self.invalidate_embedding_cache(&db_path);
        }
        Ok(stale_keys.len())
    }

    /// Returns total persisted embeddings in SQLite for `scope` (0 if DB does not exist yet).
    pub fn count_embeddings(&self, scope: &WorktreeScope) -> Result<usize, StoreError> {
        let path = self.db_path_for_scope(scope);
        if !path.exists() {
            return Ok(0);
        }
        let conn_arc = self.connection_for_scope(scope)?;
        let conn = lock_conn(&conn_arc)?;
        let count: i64 = conn
            .query_row("SELECT COUNT(*) FROM embeddings", [], |r| r.get(0))
            .map_err(sql_err)?;
        Ok(count.max(0) as usize)
    }
}

struct IndexedFileBundle {
    path: String,
    blob_sha: String,
    language: String,
    kind: String,
    line_count: u32,
    code: Option<ParsedFile>,
    docs: Vec<DocSection>,
    doc_bodies: Vec<String>,
    ledger: Option<LedgerRecord>,
}

impl IndexWriter for SqliteIndexStore {
    fn sync(&mut self, scope: &WorktreeScope, force: bool) -> Result<IndexState, StoreError> {
        let (state, _) = self.sync_with_report_shared(scope, force)?;
        Ok(state)
    }

    fn ingest_scip_file(
        &mut self,
        scope: &WorktreeScope,
        scip_path: &Path,
    ) -> Result<usize, StoreError> {
        self.ingest_scip_file_shared(scope, scip_path)
    }
}

impl IndexStore for SqliteIndexStore {
    fn index_state(&self, scope: &WorktreeScope) -> Result<IndexState, StoreError> {
        let path = self.db_path_for_scope(scope);
        if !path.exists() {
            return Ok(IndexState::missing());
        }
        let conn_arc = self.connection_for_scope(scope)?;
        let conn = lock_conn(&conn_arc)?;
        let mut state = read_base_index_state(&conn)?;
        drop(conn);

        if state.status == IndexStatus::Ready && state.complete {
            if let Some(ref base_sha) = state.base_sha {
                let scope_key = (scope.worktree_dir.clone(), base_sha.clone());
                let cached_count = RPC_OVERLAY_SCOPE.with(|cell| {
                    let st = cell.borrow();
                    if st.depth > 0 {
                        st.snapshots.get(&scope_key).map(|s| s.overlay_files())
                    } else {
                        None
                    }
                });
                if let Some(n) = cached_count {
                    state.overlay_files = n;
                } else if RPC_OVERLAY_SCOPE.with(|cell| cell.borrow().depth > 0) {
                    state.overlay_files = self
                        .load_overlay_for_query(scope, base_sha)
                        .map(|s| s.overlay_files())
                        .unwrap_or(0);
                } else {
                    let wt = Path::new(&scope.worktree_dir);
                    let (cfg, _) = try_load_aira_config(wt).unwrap_or_default();
                    let excludes = build_exclude_globset(
                        &cfg.intel
                            .as_ref()
                            .map(|i| i.exclude_globs.clone())
                            .unwrap_or_default(),
                    );
                    state.overlay_files =
                        count_overlay_files(scope, base_sha, &excludes).unwrap_or(0);
                }
            }
        }
        Ok(state)
    }

    fn symbols_in_file(
        &self,
        scope: &WorktreeScope,
        path: &str,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        let norm = normalize_rel_path(path);
        let (conn_arc, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;

        if overlay.deleted_paths.contains(&norm) {
            return Ok(Vec::new());
        }
        if overlay.modified_paths.contains(&norm) {
            return Ok(overlay
                .code_files
                .get(&norm)
                .map(|pf| pf.symbols.clone())
                .unwrap_or_default());
        }

        let conn = lock_conn(&conn_arc)?;
        let mut stmt = conn
            .prepare(
                "SELECT id, name, qualified_name, kind, language, file, start_line, end_line, signature, parent_symbol, is_test, blob_sha
                 FROM symbols WHERE file = ?1 ORDER BY start_line ASC, id ASC",
            )
            .map_err(sql_err)?;
        let rows = stmt
            .query_map(params![norm], row_to_symbol)
            .map_err(sql_err)?
            .collect::<Result<Vec<_>, _>>()
            .map_err(sql_err)?;
        Ok(rows)
    }

    fn find_symbols(
        &self,
        scope: &WorktreeScope,
        query: &str,
        limit: usize,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        let trimmed = query.trim();
        if trimmed.is_empty() || limit == 0 {
            return Ok(Vec::new());
        }
        let (conn_arc, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;
        let conn = lock_conn(&conn_arc)?;

        let q_lower = trimmed.to_ascii_lowercase();
        let fts_terms = build_symbol_fts_terms(trimmed);
        let unquoted_terms = unquote_fts_terms(&fts_terms);
        let fetch_cap = (limit * 4).clamp(40, 200) as i64;
        let mut seen_ids = HashSet::new();
        let mut candidates: Vec<(f64, SymbolRecord)> = Vec::new();

        // 1. Indexed exact match on name / qualified_name (O(log N) via B-tree indexes).
        {
            let mut stmt = conn
                .prepare(
                    "SELECT id, name, qualified_name, kind, language, file, start_line, end_line, signature, parent_symbol, is_test, blob_sha
                     FROM symbols
                     WHERE name = ?1 OR qualified_name = ?1
                     LIMIT ?2",
                )
                .map_err(sql_err)?;
            let rows = stmt
                .query_map(params![trimmed, fetch_cap], row_to_symbol)
                .map_err(sql_err)?;
            for sym in rows.flatten() {
                if !overlay.shadows_path(&sym.file) && seen_ids.insert(sym.id.clone()) {
                    let score = symbol_exact_or_suffix_bonus(&sym, &q_lower).max(1_000_000.0);
                    candidates.push((score, sym));
                }
            }
        }

        // 2. Identifier-aware weighted-OR FTS5 search ranked by column-weighted BM25:
        //    (symbol_id=0.0, name=10.0, ident_tokens=6.0, qualified_name=5.0,
        //     file=3.0, path_tokens=4.0, signature=1.5).
        if !fts_terms.is_empty() {
            let fts_q = fts_terms.join(" OR ");
            if let Ok(mut stmt) = conn.prepare(
                "SELECT s.id, s.name, s.qualified_name, s.kind, s.language, s.file, s.start_line,
                        s.end_line, s.signature, s.parent_symbol, s.is_test, s.blob_sha, f.r
                 FROM (
                     SELECT symbol_id, bm25(fts_symbols, 0.0, 10.0, 6.0, 5.0, 3.0, 4.0, 1.5) AS r
                     FROM fts_symbols
                     WHERE fts_symbols MATCH ?1
                     ORDER BY r
                     LIMIT ?2
                 ) f
                 JOIN symbols s ON s.id = f.symbol_id
                 ORDER BY f.r",
            ) {
                if let Ok(rows) = stmt.query_map(params![fts_q, fetch_cap], |row| {
                    let sym = row_to_symbol(row)?;
                    let bm25: f64 = row.get(12).unwrap_or(0.0);
                    Ok((sym, bm25))
                }) {
                    for (sym, bm25) in rows.flatten() {
                        if !overlay.shadows_path(&sym.file) && seen_ids.insert(sym.id.clone()) {
                            let tier = symbol_exact_or_suffix_bonus(&sym, &q_lower);
                            let bm25_pos = (-bm25).max(0.0);
                            candidates.push((tier + bm25_pos, sym));
                        }
                    }
                }
            }
        }

        // 3. Substring LIKE fallback ONLY for single-token identifier queries when
        //    indexed exact + FTS5 hits are insufficient.
        if candidates.len() < limit && !trimmed.contains(char::is_whitespace) && trimmed.len() >= 2
        {
            let like_pat = format!("%{trimmed}%");
            let mut stmt = conn
                .prepare(
                    "SELECT id, name, qualified_name, kind, language, file, start_line, end_line, signature, parent_symbol, is_test, blob_sha
                     FROM symbols
                     WHERE name LIKE ?1 OR qualified_name LIKE ?1
                     LIMIT ?2",
                )
                .map_err(sql_err)?;
            let rows = stmt
                .query_map(params![like_pat, fetch_cap], row_to_symbol)
                .map_err(sql_err)?;
            for sym in rows.flatten() {
                if !overlay.shadows_path(&sym.file) && seen_ids.insert(sym.id.clone()) {
                    let score = symbol_exact_or_suffix_bonus(&sym, &q_lower)
                        + score_symbol_substring(&sym, &q_lower);
                    candidates.push((score, sym));
                }
            }
        }
        drop(conn);

        // 4. Live worktree overlay symbols (with identifier-token splitting).
        for pf in overlay.code_files.values() {
            for sym in &pf.symbols {
                let score = score_overlay_symbol(sym, &q_lower, &unquoted_terms);
                if score > 0.0 && seen_ids.insert(sym.id.clone()) {
                    candidates.push((score, sym.clone()));
                }
            }
        }

        candidates.sort_by(|a, b| {
            b.0.total_cmp(&a.0)
                .then_with(|| a.1.file.cmp(&b.1.file))
                .then_with(|| a.1.start_line.cmp(&b.1.start_line))
                .then_with(|| a.1.id.cmp(&b.1.id))
        });
        candidates.truncate(limit);
        Ok(candidates.into_iter().map(|(_, s)| s).collect())
    }

    fn edges_from(&self, scope: &WorktreeScope, src: &str) -> Result<Vec<EdgeRecord>, StoreError> {
        let (conn_arc, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;
        let mut out: Vec<EdgeRecord> = {
            let conn = lock_conn(&conn_arc)?;
            let mut stmt = conn
                .prepare(
                    "SELECT src, dst, kind, file, line, confidence, meta_json
                     FROM edges WHERE src = ?1",
                )
                .map_err(sql_err)?;
            let rows = stmt
                .query_map(params![src], row_to_edge)
                .map_err(sql_err)?
                .collect::<Result<Vec<_>, _>>()
                .map_err(sql_err)?;
            rows.into_iter()
                .filter(|e| !overlay.shadows_path(&e.file))
                .collect()
        };

        for pf in overlay.code_files.values() {
            for e in &pf.edges {
                if e.src == src {
                    out.push(e.clone());
                }
            }
        }
        for e in &overlay.plugin_edges {
            if e.src == src {
                out.push(e.clone());
            }
        }

        dedup_and_sort_edges(&mut out);
        Ok(out)
    }

    fn edges_to(&self, scope: &WorktreeScope, dst: &str) -> Result<Vec<EdgeRecord>, StoreError> {
        let (conn_arc, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;
        let conn = lock_conn(&conn_arc)?;

        // Match exact dst, and if dst is a symbol ID (`file::qual`), also match AST edges
        // targeting the qualified name or final method/function identifier.
        let targets = expand_edge_dst_targets(dst);
        let mut out = Vec::new();
        for target in &targets {
            let mut stmt = conn
                .prepare(
                    "SELECT src, dst, kind, file, line, confidence, meta_json
                     FROM edges WHERE dst = ?1",
                )
                .map_err(sql_err)?;
            let rows = stmt
                .query_map(params![target], row_to_edge)
                .map_err(sql_err)?
                .collect::<Result<Vec<_>, _>>()
                .map_err(sql_err)?;
            for e in rows {
                if !overlay.shadows_path(&e.file) {
                    out.push(e);
                }
            }
        }
        drop(conn);

        for pf in overlay.code_files.values() {
            for e in &pf.edges {
                if targets.contains(&e.dst) {
                    out.push(e.clone());
                }
            }
        }
        for e in &overlay.plugin_edges {
            if targets.contains(&e.dst) || e.dst == dst {
                out.push(e.clone());
            }
        }

        dedup_and_sort_edges(&mut out);
        Ok(out)
    }

    fn doc_sections(
        &self,
        scope: &WorktreeScope,
        path: &str,
    ) -> Result<Vec<DocSection>, StoreError> {
        let norm = normalize_rel_path(path);
        let (conn_arc, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;

        if overlay.deleted_paths.contains(&norm) {
            return Ok(Vec::new());
        }
        if overlay.modified_paths.contains(&norm) {
            return Ok(overlay.doc_files.get(&norm).cloned().unwrap_or_default());
        }

        let conn = lock_conn(&conn_arc)?;
        let mut stmt = conn
            .prepare(
                "SELECT path, heading, level, section_num, slug, start_line, end_line, token_estimate, weight, retired, blob_sha
                 FROM doc_sections WHERE path = ?1 ORDER BY start_line ASC",
            )
            .map_err(sql_err)?;
        let rows = stmt
            .query_map(params![norm], row_to_doc_section)
            .map_err(sql_err)?
            .collect::<Result<Vec<_>, _>>()
            .map_err(sql_err)?;
        Ok(rows)
    }

    fn search_docs(
        &self,
        scope: &WorktreeScope,
        query: &str,
        limit: usize,
    ) -> Result<Vec<DocSection>, StoreError> {
        let trimmed = query.trim();
        if trimmed.is_empty() || limit == 0 {
            return Ok(Vec::new());
        }
        let (conn_arc, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;
        let conn = lock_conn(&conn_arc)?;

        let fts_terms = expand_fts_or_query(trimmed);
        let unquoted_terms = unquote_fts_terms(&fts_terms);
        let fetch_cap = (limit * 4).clamp(40, 200) as i64;
        let mut seen: HashSet<(String, String)> = HashSet::new();
        let mut hits: Vec<(i64, DocSection)> = Vec::new();

        // 1. Subquery-bounded weighted-OR FTS5 search on `fts_docs`:
        //    (section_id=0.0, path=3.0, path_tokens=4.0, heading=8.0,
        //     heading_tokens=6.0, slug=4.0, body_text=1.0).
        let fts_cap = (limit * 8).clamp(64, 200) as i64;
        if !fts_terms.is_empty() {
            let fts_q = fts_terms.join(" OR ");
            if let Ok(mut stmt) = conn.prepare(
                "SELECT d.path, d.heading, d.level, d.section_num, d.slug, d.start_line, d.end_line,
                        d.token_estimate, d.weight, d.retired, d.blob_sha, f.r
                 FROM (
                     SELECT section_id, bm25(fts_docs, 0.0, 3.0, 4.0, 8.0, 6.0, 4.0, 1.0) AS r
                     FROM fts_docs
                     WHERE fts_docs MATCH ?1
                     ORDER BY r
                     LIMIT ?2
                 ) f
                 JOIN doc_sections d ON d.id = f.section_id
                 ORDER BY d.retired ASC, (d.weight * 10 - CAST(f.r * 100 AS INTEGER)) DESC",
            ) {
                if let Ok(rows) = stmt.query_map(params![fts_q, fts_cap], |row| {
                    let sec = row_to_doc_section(row)?;
                    let bm25: f64 = row.get(11).unwrap_or(0.0);
                    Ok((sec, bm25))
                }) {
                    for (sec, bm25) in rows.flatten() {
                        if !overlay.shadows_path(&sec.path)
                            && seen.insert((sec.path.clone(), sec.slug.clone()))
                        {
                            let rank = score_doc_hit(&sec, ((-bm25).max(0.0) * 100.0) as i64);
                            hits.push((rank, sec));
                        }
                    }
                }
            }
        }

        // 2. Bounded heading/slug fallback ONLY when FTS5 produced fewer than `limit`
        //    results (never full-scans multi-megabyte `body_text` columns with LIKE).
        if hits.len() < limit {
            let like_pat = format!("%{trimmed}%");
            let mut stmt = conn
                .prepare(
                    "SELECT path, heading, level, section_num, slug, start_line, end_line, token_estimate, weight, retired, blob_sha
                     FROM doc_sections
                     WHERE heading LIKE ?1 OR slug LIKE ?1
                     ORDER BY retired ASC, weight DESC
                     LIMIT ?2",
                )
                .map_err(sql_err)?;
            let rows = stmt
                .query_map(params![like_pat, fetch_cap], row_to_doc_section)
                .map_err(sql_err)?;
            for sec in rows.flatten() {
                if !overlay.shadows_path(&sec.path)
                    && seen.insert((sec.path.clone(), sec.slug.clone()))
                {
                    let rank = score_doc_hit(&sec, 50);
                    hits.push((rank, sec));
                }
            }
        }
        drop(conn);

        // 3. Live overlay docs (identifier-aware weighted-OR matching).
        let q_lower = trimmed.to_ascii_lowercase();
        for (path, sections) in &overlay.doc_files {
            let path_tok_str = split_identifier_tokens(path);
            let path_toks: HashSet<&str> = path_tok_str.split_whitespace().collect();
            for sec in sections {
                let body = overlay
                    .doc_bodies
                    .get(&(path.clone(), sec.slug.clone()))
                    .map(String::as_str)
                    .unwrap_or("");
                let score = score_overlay_doc(sec, &path_toks, body, &q_lower, &unquoted_terms);
                if score > 0 && seen.insert((sec.path.clone(), sec.slug.clone())) {
                    hits.push((score_doc_hit(sec, score), sec.clone()));
                }
            }
        }

        hits.sort_by(|a, b| {
            b.0.cmp(&a.0)
                .then_with(|| a.1.path.cmp(&b.1.path))
                .then_with(|| a.1.start_line.cmp(&b.1.start_line))
        });
        hits.truncate(limit);
        Ok(hits.into_iter().map(|(_, d)| d).collect())
    }

    fn ledger_entry(
        &self,
        scope: &WorktreeScope,
        id: &str,
    ) -> Result<Option<LedgerRecord>, StoreError> {
        let (conn_arc, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;

        if let Some(rec) = overlay.ledger_entries.get(id) {
            return Ok(Some(rec.clone()));
        }

        let conn = lock_conn(&conn_arc)?;
        let rec: Option<LedgerRecord> = conn
            .query_row(
                "SELECT id, class, status, is_dead, title, file, fields_json, body_excerpt
                 FROM ledger_entries WHERE id = ?1",
                params![id],
                row_to_ledger,
            )
            .optional()
            .map_err(sql_err)?;

        match rec {
            Some(r) if overlay.shadows_path(&r.file) => Ok(None),
            other => Ok(other),
        }
    }

    fn recent_commits(
        &self,
        scope: &WorktreeScope,
        path: Option<&str>,
        limit: usize,
    ) -> Result<Vec<CommitRecord>, StoreError> {
        if limit == 0 {
            return Ok(Vec::new());
        }
        let (conn_arc, base_sha) = self.require_ready_base(scope)?;
        let norm_path = path.map(normalize_rel_path);

        let mut results: Vec<CommitRecord> = Vec::new();
        let mut seen_shas: HashSet<String> = HashSet::new();

        // Include branch-local commits ahead of base_sha in the caller's worktree.
        let wt = Path::new(&scope.worktree_dir);
        if let Some(wt_head) = self.resolve_wt_head_cached(wt) {
            if wt_head != base_sha {
                let range = format!("{base_sha}..HEAD");
                if let Ok(branch_commits) = git::recent_commits(wt, Some(&range), limit) {
                    for c in branch_commits {
                        let matches_path = match &norm_path {
                            Some(p) => c.files.iter().any(|f| f == p),
                            None => true,
                        };
                        if matches_path && seen_shas.insert(c.sha.clone()) {
                            results.push(c);
                        }
                    }
                }
            }
        }

        if results.len() < limit {
            let remaining = (limit - results.len()) as i64;
            let conn = lock_conn(&conn_arc)?;
            if let Some(ref p) = norm_path {
                let mut stmt = conn
                    .prepare(
                        "SELECT c.sha, c.short_sha, c.author, c.timestamp, c.subject, c.files_json, c.ledger_ids_json
                         FROM commits c
                         JOIN commit_files cf ON cf.sha = c.sha
                         WHERE cf.path = ?1
                         ORDER BY c.timestamp DESC
                         LIMIT ?2",
                    )
                    .map_err(sql_err)?;
                let rows = stmt
                    .query_map(params![p, remaining], row_to_commit)
                    .map_err(sql_err)?;
                for c in rows.flatten() {
                    if seen_shas.insert(c.sha.clone()) {
                        results.push(c);
                    }
                }
            } else {
                let mut stmt = conn
                    .prepare(
                        "SELECT sha, short_sha, author, timestamp, subject, files_json, ledger_ids_json
                         FROM commits
                         ORDER BY timestamp DESC
                         LIMIT ?1",
                    )
                    .map_err(sql_err)?;
                let rows = stmt
                    .query_map(params![remaining], row_to_commit)
                    .map_err(sql_err)?;
                for c in rows.flatten() {
                    if seen_shas.insert(c.sha.clone()) {
                        results.push(c);
                    }
                }
            }
        }

        results.truncate(limit);
        Ok(results)
    }

    fn read_worktree_lines(
        &self,
        scope: &WorktreeScope,
        path: &str,
        start_line: u32,
        end_line: u32,
    ) -> Result<SourceSlice, StoreError> {
        let norm = normalize_rel_path(path);
        let abs = resolve_safe_worktree_path(Path::new(&scope.worktree_dir), &norm)?;
        if !abs.is_file() {
            return Err(StoreError::NotFound(norm));
        }

        let content = fs::read_to_string(&abs)?;
        let lines: Vec<&str> = content.lines().collect();
        let total_lines = lines.len() as u32;

        if start_line == 0 || end_line < start_line || start_line > total_lines {
            return Err(StoreError::Backend(format!(
                "line range {start_line}..={end_line} out of bounds for {norm} ({total_lines} lines)"
            )));
        }

        let clamped_end = end_line.min(total_lines);
        let slice_raw = lines[(start_line - 1) as usize..clamped_end as usize].join("\n");
        let redacted = redact_secrets(&slice_raw);

        Ok(SourceSlice {
            path: norm,
            start_line,
            end_line: clamped_end,
            content: redacted.text,
            symbol: None,
            truncated: clamped_end < end_line,
            redacted: redacted.redacted,
        })
    }

    fn find_files(
        &self,
        scope: &WorktreeScope,
        query: &str,
        limit: usize,
    ) -> Result<Vec<String>, StoreError> {
        let trimmed = query.trim();
        if trimmed.is_empty() || limit == 0 {
            return Ok(Vec::new());
        }
        let (conn_arc, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;
        let conn = lock_conn(&conn_arc)?;

        let q_lower = trimmed.to_ascii_lowercase();
        let fts_terms = build_symbol_fts_terms(trimmed);
        let unquoted_terms = unquote_fts_terms(&fts_terms);
        let fetch_cap = (limit * 4).clamp(40, 200) as i64;
        let mut seen = HashSet::new();
        let mut candidates: Vec<(f64, String)> = Vec::new();

        // 1. Weighted-OR FTS5 query over `fts_files`:
        //    (path=0.0, path_exact=8.0, path_tokens=5.0, language=1.0).
        if !fts_terms.is_empty() {
            let fts_q = fts_terms.join(" OR ");
            if let Ok(mut stmt) = conn.prepare(
                "SELECT path, bm25(fts_files, 0.0, 8.0, 5.0, 1.0) AS r
                 FROM fts_files
                 WHERE fts_files MATCH ?1
                 ORDER BY r
                 LIMIT ?2",
            ) {
                if let Ok(rows) = stmt.query_map(params![fts_q, fetch_cap], |row| {
                    Ok((row.get::<_, String>(0)?, row.get::<_, f64>(1)?))
                }) {
                    for (path, bm25) in rows.flatten() {
                        if !overlay.shadows_path(&path) && seen.insert(path.clone()) {
                            let tier = file_exact_or_suffix_bonus(&path, &q_lower);
                            candidates.push((tier + (-bm25).max(0.0), path));
                        }
                    }
                }
            }
        }

        // 2. Single-token substring LIKE fallback when FTS5 returned fewer than `limit` hits.
        if candidates.len() < limit && !trimmed.contains(char::is_whitespace) && trimmed.len() >= 2
        {
            let like_pat = format!("%{trimmed}%");
            let mut stmt = conn
                .prepare("SELECT path FROM files WHERE path LIKE ?1 LIMIT ?2")
                .map_err(sql_err)?;
            let rows = stmt
                .query_map(params![like_pat, fetch_cap], |r| r.get::<_, String>(0))
                .map_err(sql_err)?;
            for path in rows.flatten() {
                if !overlay.shadows_path(&path) && seen.insert(path.clone()) {
                    let tier = file_exact_or_suffix_bonus(&path, &q_lower);
                    candidates.push((tier + 2.0, path));
                }
            }
        }
        drop(conn);

        // 3. Live worktree overlay files (added/modified files shadow base; deleted suppressed).
        for path in &overlay.modified_paths {
            if overlay.deleted_paths.contains(path) {
                continue;
            }
            let lang = overlay
                .code_files
                .get(path)
                .map(|pf| pf.language.as_str())
                .unwrap_or_else(|| {
                    if is_markdown_path(path) {
                        "markdown"
                    } else {
                        "text"
                    }
                });
            let score = score_overlay_file(path, lang, &q_lower, &unquoted_terms);
            if score > 0.0 && seen.insert(path.clone()) {
                candidates.push((score, path.clone()));
            }
        }

        candidates.sort_by(|a, b| b.0.total_cmp(&a.0).then_with(|| a.1.cmp(&b.1)));
        candidates.truncate(limit);
        Ok(candidates.into_iter().map(|(_, p)| p).collect())
    }

    fn repo_map_stats(&self, scope: &WorktreeScope) -> Result<RepoMapStats, StoreError> {
        let (conn_arc, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;
        let conn = lock_conn(&conn_arc)?;

        // 1. Files & language breakdown (applying overlay shadows/additions).
        let mut file_langs: HashMap<String, String> = HashMap::new();
        {
            let mut stmt = conn
                .prepare("SELECT path, language FROM files")
                .map_err(sql_err)?;
            let rows = stmt
                .query_map([], |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)))
                .map_err(sql_err)?;
            for row in rows {
                let (path, lang) = row.map_err(sql_err)?;
                if !overlay.shadows_path(&path) {
                    file_langs.insert(path, lang);
                }
            }
        }
        let overlay_ledger_files: HashSet<&str> = overlay
            .ledger_entries
            .values()
            .map(|l| l.file.as_str())
            .collect();
        for path in &overlay.modified_paths {
            if overlay.deleted_paths.contains(path) {
                continue;
            }
            if let Some(pf) = overlay.code_files.get(path) {
                file_langs.insert(path.clone(), pf.language.clone());
            } else if overlay.doc_files.contains_key(path)
                || is_markdown_path(path)
                || overlay_ledger_files.contains(path.as_str())
            {
                file_langs.insert(path.clone(), "markdown".to_string());
            } else if path == ".aira/config" {
                file_langs.insert(path.clone(), "text".to_string());
            }
        }

        let files_total = file_langs.len();
        let mut lang_counts_map: HashMap<String, usize> = HashMap::new();
        for lang in file_langs.values() {
            *lang_counts_map.entry(lang.clone()).or_insert(0) += 1;
        }
        let mut languages: Vec<(String, usize)> = lang_counts_map.into_iter().collect();
        languages.sort_by(|a, b| b.1.cmp(&a.1).then_with(|| a.0.cmp(&b.0)));

        // 2. Per-file symbol counts & symbols_total (include 0-symbol indexed files so
        //    unit aggregation can derive both file and symbol totals from one map).
        let mut file_sym_map: HashMap<String, usize> =
            file_langs.keys().map(|p| (p.clone(), 0usize)).collect();
        {
            let mut stmt = conn
                .prepare("SELECT file, COUNT(*) FROM symbols GROUP BY file")
                .map_err(sql_err)?;
            let rows = stmt
                .query_map([], |r| Ok((r.get::<_, String>(0)?, r.get::<_, i64>(1)?)))
                .map_err(sql_err)?;
            for row in rows {
                let (file, cnt) = row.map_err(sql_err)?;
                if !overlay.shadows_path(&file) {
                    file_sym_map.insert(file, cnt.max(0) as usize);
                }
            }
        }
        for (path, pf) in &overlay.code_files {
            if !overlay.deleted_paths.contains(path) {
                file_sym_map.insert(path.clone(), pf.symbols.len());
            }
        }
        let symbols_total: usize = file_sym_map.values().sum();
        let mut file_symbol_counts: Vec<(String, usize)> = file_sym_map.into_iter().collect();
        file_symbol_counts.sort_by(|a, b| b.1.cmp(&a.1).then_with(|| a.0.cmp(&b.0)));

        // 3. Edges total (fast COUNT(*) when overlay is clean; grouped delta when dirty).
        let edges_total: usize = if overlay.overlay_files() == 0 {
            let cnt: i64 = conn
                .query_row("SELECT COUNT(*) FROM edges", [], |r| r.get(0))
                .map_err(sql_err)?;
            cnt.max(0) as usize
        } else {
            let mut base_edges = 0usize;
            let mut stmt = conn
                .prepare("SELECT file, COUNT(*) FROM edges GROUP BY file")
                .map_err(sql_err)?;
            let rows = stmt
                .query_map([], |r| Ok((r.get::<_, String>(0)?, r.get::<_, i64>(1)?)))
                .map_err(sql_err)?;
            for row in rows {
                let (file, cnt) = row.map_err(sql_err)?;
                if !overlay.shadows_path(&file) {
                    base_edges += cnt.max(0) as usize;
                }
            }
            let overlay_code_edges: usize = overlay
                .code_files
                .iter()
                .filter(|(p, _)| !overlay.deleted_paths.contains(*p))
                .map(|(_, pf)| pf.edges.len())
                .sum();
            base_edges + overlay_code_edges + overlay.plugin_edges.len()
        };

        // 4. Doc section counts & doc_sections_total.
        let mut doc_map: HashMap<String, usize> = HashMap::new();
        {
            let mut stmt = conn
                .prepare("SELECT path, COUNT(*) FROM doc_sections GROUP BY path")
                .map_err(sql_err)?;
            let rows = stmt
                .query_map([], |r| Ok((r.get::<_, String>(0)?, r.get::<_, i64>(1)?)))
                .map_err(sql_err)?;
            for row in rows {
                let (path, cnt) = row.map_err(sql_err)?;
                if !overlay.shadows_path(&path) {
                    doc_map.insert(path, cnt.max(0) as usize);
                }
            }
        }
        for (path, sections) in &overlay.doc_files {
            if !overlay.deleted_paths.contains(path) && !sections.is_empty() {
                doc_map.insert(path.clone(), sections.len());
            }
        }
        let doc_sections_total: usize = doc_map.values().sum();
        let mut doc_section_counts: Vec<(String, usize)> = doc_map.into_iter().collect();
        doc_section_counts.sort_by(|a, b| b.1.cmp(&a.1).then_with(|| a.0.cmp(&b.0)));

        // 5. Embeddings total.
        let emb_cnt: i64 = conn
            .query_row("SELECT COUNT(*) FROM embeddings", [], |r| r.get(0))
            .map_err(sql_err)?;
        let embeddings_total = emb_cnt.max(0) as usize;

        Ok(RepoMapStats {
            files_total,
            symbols_total,
            edges_total,
            doc_sections_total,
            embeddings_total,
            languages,
            file_symbol_counts,
            doc_section_counts,
        })
    }
}

impl EmbeddingStore for SqliteIndexStore {
    fn upsert_embedding(
        &self,
        scope: &WorktreeScope,
        record: &EmbeddingRecord,
    ) -> Result<(), StoreError> {
        let conn_arc = self.connection_for_scope(scope)?;
        let conn = lock_conn(&conn_arc)?;
        let blob = encode_vector(&record.vector, record.encoding);
        conn.execute(
            "INSERT OR REPLACE INTO embeddings
             (key, kind, path, blob_sha, model, dim, encoding, vector_blob, updated_at)
             VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9)",
            params![
                record.key,
                record.kind,
                record.path,
                record.blob_sha,
                record.model,
                record.vector.len() as i64,
                record.encoding.as_str(),
                blob,
                unix_now()
            ],
        )
        .map_err(sql_err)?;
        drop(conn);
        let db_path = self.db_path_for_scope(scope);
        self.invalidate_embedding_cache(&db_path);
        Ok(())
    }

    fn get_embedding(
        &self,
        scope: &WorktreeScope,
        key: &str,
    ) -> Result<Option<EmbeddingRecord>, StoreError> {
        let conn_arc = self.connection_for_scope(scope)?;
        let conn = lock_conn(&conn_arc)?;
        let row = conn
            .query_row(
                "SELECT key, kind, path, blob_sha, model, encoding, vector_blob
                 FROM embeddings WHERE key = ?1",
                params![key],
                |r| {
                    let enc_str: String = r.get(5)?;
                    let blob: Vec<u8> = r.get(6)?;
                    let encoding = VectorEncoding::from_str_lossy(&enc_str);
                    Ok(EmbeddingRecord {
                        key: r.get(0)?,
                        kind: r.get(1)?,
                        path: r.get(2)?,
                        blob_sha: r.get(3)?,
                        model: r.get(4)?,
                        encoding,
                        vector: decode_vector(&blob, encoding),
                    })
                },
            )
            .optional()
            .map_err(sql_err)?;
        Ok(row)
    }

    fn search_embeddings(
        &self,
        scope: &WorktreeScope,
        query_vec: &[f32],
        kind: Option<&str>,
        limit: usize,
    ) -> Result<Vec<EmbeddingMatch>, StoreError> {
        if query_vec.is_empty() || limit == 0 {
            return Ok(Vec::new());
        }
        let cache = self.load_embedding_matrix_cache(scope)?;
        if cache.rows.is_empty() {
            return Ok(Vec::new());
        }

        let dim = query_vec.len();
        let mut q_norm_sq = 0.0f64;
        for &v in query_vec {
            let vf = f64::from(v);
            q_norm_sq += vf * vf;
        }
        let q_norm = q_norm_sq.sqrt();
        let q_inv_norm = if q_norm > 0.0 && q_norm.is_finite() {
            1.0 / q_norm
        } else {
            0.0
        };

        let lut = f16_lut();
        let mut scored_indices: Vec<(f32, usize)> = Vec::new();
        for (idx, row) in cache.rows.iter().enumerate() {
            if row.dim != dim {
                continue;
            }
            if let Some(k) = kind {
                if row.kind != k {
                    continue;
                }
            }
            let score = if q_inv_norm == 0.0 || row.inv_norm == 0.0 {
                0.0f32
            } else if row.is_f16 {
                let slice = &cache.f16_pool[row.offset..row.offset + dim];
                let mut dot = 0.0f64;
                for (&q, &bits) in query_vec.iter().zip(slice.iter()) {
                    dot += f64::from(q) * f64::from(lut[bits as usize]);
                }
                let raw = dot * q_inv_norm * row.inv_norm;
                if raw.is_finite() {
                    raw as f32
                } else {
                    0.0
                }
            } else {
                let slice = &cache.f32_pool[row.offset..row.offset + dim];
                let mut dot = 0.0f64;
                for (&q, &v) in query_vec.iter().zip(slice.iter()) {
                    dot += f64::from(q) * f64::from(v);
                }
                let raw = dot * q_inv_norm * row.inv_norm;
                if raw.is_finite() {
                    raw as f32
                } else {
                    0.0
                }
            };
            scored_indices.push((score, idx));
        }

        scored_indices.sort_by(|(sa, ia), (sb, ib)| {
            sb.partial_cmp(sa)
                .unwrap_or(std::cmp::Ordering::Equal)
                .then_with(|| cache.rows[*ia].key.cmp(&cache.rows[*ib].key))
        });
        scored_indices.truncate(limit);

        Ok(scored_indices
            .into_iter()
            .map(|(score, idx)| {
                let row = &cache.rows[idx];
                EmbeddingMatch {
                    key: row.key.clone(),
                    kind: row.kind.clone(),
                    path: row.path.clone(),
                    blob_sha: row.blob_sha.clone(),
                    score,
                }
            })
            .collect())
    }

    fn delete_embeddings_for_path(
        &self,
        scope: &WorktreeScope,
        path: &str,
    ) -> Result<usize, StoreError> {
        let conn_arc = self.connection_for_scope(scope)?;
        let conn = lock_conn(&conn_arc)?;
        let n = conn
            .execute("DELETE FROM embeddings WHERE path = ?1", params![path])
            .map_err(sql_err)?;
        drop(conn);
        if n > 0 {
            let db_path = self.db_path_for_scope(scope);
            self.invalidate_embedding_cache(&db_path);
        }
        Ok(n)
    }
}

impl VerifiedCacheStore for SqliteIndexStore {
    fn get_verified_cache(
        &self,
        scope: &WorktreeScope,
        key: &str,
    ) -> Result<Option<VerifiedCacheEntry>, StoreError> {
        let conn_arc = self.connection_for_scope(scope)?;
        let conn = lock_conn(&conn_arc)?;
        let row = conn
            .query_row(
                "SELECT key, cited_blobs_json, brief_json, created_at
                 FROM verified_cache WHERE key = ?1",
                params![key],
                |r| {
                    let cited_json: String = r.get(1)?;
                    let cited_blobs: BTreeMap<String, String> =
                        serde_json::from_str(&cited_json).unwrap_or_default();
                    Ok(VerifiedCacheEntry {
                        key: r.get(0)?,
                        cited_blobs,
                        brief_json: r.get(2)?,
                        created_at: r.get(3)?,
                    })
                },
            )
            .optional()
            .map_err(sql_err)?;
        Ok(row)
    }

    fn put_verified_cache(
        &self,
        scope: &WorktreeScope,
        entry: &VerifiedCacheEntry,
    ) -> Result<(), StoreError> {
        let conn_arc = self.connection_for_scope(scope)?;
        let conn = lock_conn(&conn_arc)?;
        let cited_json =
            serde_json::to_string(&entry.cited_blobs).unwrap_or_else(|_| "{}".to_string());
        let created_at = if entry.created_at > 0 {
            entry.created_at
        } else {
            unix_now()
        };
        conn.execute(
            "INSERT OR REPLACE INTO verified_cache (key, cited_blobs_json, brief_json, created_at)
             VALUES (?1, ?2, ?3, ?4)",
            params![entry.key, cited_json, entry.brief_json, created_at],
        )
        .map_err(sql_err)?;
        drop(conn);
        let db_path = self.db_path_for_scope(scope);
        self.invalidate_embedding_cache(&db_path);
        Ok(())
    }

    fn invalidate_verified_cache_by_blob(
        &self,
        scope: &WorktreeScope,
        blob_sha: &str,
    ) -> Result<usize, StoreError> {
        let conn_arc = self.connection_for_scope(scope)?;
        let mut conn = lock_conn(&conn_arc)?;
        let tx = conn.transaction().map_err(sql_err)?;
        let n = invalidate_cache_by_blob_in_tx(&tx, blob_sha)?;
        tx.commit().map_err(sql_err)?;
        Ok(n)
    }

    fn invalidate_verified_cache_by_path(
        &self,
        scope: &WorktreeScope,
        path: &str,
    ) -> Result<usize, StoreError> {
        let conn_arc = self.connection_for_scope(scope)?;
        let mut conn = lock_conn(&conn_arc)?;
        let tx = conn.transaction().map_err(sql_err)?;
        let keys_to_delete: Vec<String> = {
            let mut stmt = tx
                .prepare("SELECT key, cited_blobs_json FROM verified_cache")
                .map_err(sql_err)?;
            let rows = stmt
                .query_map([], |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)))
                .map_err(sql_err)?;
            let mut doomed = Vec::new();
            for row in rows.flatten() {
                if let Ok(map) = serde_json::from_str::<BTreeMap<String, String>>(&row.1) {
                    if map.contains_key(path) {
                        doomed.push(row.0);
                    }
                }
            }
            doomed
        };
        for key in &keys_to_delete {
            tx.execute("DELETE FROM verified_cache WHERE key = ?1", params![key])
                .map_err(sql_err)?;
        }
        tx.commit().map_err(sql_err)?;
        Ok(keys_to_delete.len())
    }
}

// =============================================================================
// Internal SQLite & ranking helpers
// =============================================================================

fn lock_conn(
    arc: &Arc<Mutex<Connection>>,
) -> Result<std::sync::MutexGuard<'_, Connection>, StoreError> {
    arc.lock()
        .map_err(|_| StoreError::Backend("sqlite connection mutex poisoned".to_string()))
}

fn sql_err(e: rusqlite::Error) -> StoreError {
    StoreError::Backend(e.to_string())
}

fn unix_now() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs() as i64)
        .unwrap_or(0)
}

fn read_meta(conn: &Connection, key: &str) -> Result<Option<String>, StoreError> {
    conn.query_row("SELECT value FROM meta WHERE key = ?1", params![key], |r| {
        r.get(0)
    })
    .optional()
    .map_err(sql_err)
}

fn write_meta_status(
    conn: &Connection,
    base_sha: Option<&str>,
    status: IndexStatus,
    complete: bool,
    repo_common_dir: &str,
) -> Result<(), StoreError> {
    let status_str = match status {
        IndexStatus::Ready => "ready",
        IndexStatus::Building => "building",
        IndexStatus::Missing => "missing",
        IndexStatus::Error => "error",
    };
    conn.execute(
        "INSERT OR REPLACE INTO meta (key, value) VALUES ('status', ?1)",
        params![status_str],
    )
    .map_err(sql_err)?;
    conn.execute(
        "INSERT OR REPLACE INTO meta (key, value) VALUES ('complete', ?1)",
        params![if complete { "1" } else { "0" }],
    )
    .map_err(sql_err)?;
    conn.execute(
        "INSERT OR REPLACE INTO meta (key, value) VALUES ('repo_common_dir', ?1)",
        params![repo_common_dir],
    )
    .map_err(sql_err)?;
    conn.execute(
        "INSERT OR REPLACE INTO meta (key, value) VALUES ('updated_at', ?1)",
        params![unix_now().to_string()],
    )
    .map_err(sql_err)?;
    if let Some(sha) = base_sha {
        conn.execute(
            "INSERT OR REPLACE INTO meta (key, value) VALUES ('base_sha', ?1)",
            params![sha],
        )
        .map_err(sql_err)?;
    }
    Ok(())
}

fn read_base_index_state(conn: &Connection) -> Result<IndexState, StoreError> {
    let status_str = read_meta(conn, "status")?;
    let complete = read_meta(conn, "complete")?.as_deref() == Some("1");
    let base_sha = read_meta(conn, "base_sha")?;

    let status = match status_str.as_deref() {
        Some("ready") => IndexStatus::Ready,
        Some("building") => IndexStatus::Building,
        Some("error") => IndexStatus::Error,
        _ => IndexStatus::Missing,
    };

    Ok(IndexState {
        base_sha,
        overlay_files: 0,
        complete: status == IndexStatus::Ready && complete,
        status,
        ..Default::default()
    })
}

fn load_existing_file_blobs(conn: &Connection) -> Result<HashMap<String, String>, StoreError> {
    let mut stmt = conn
        .prepare("SELECT path, blob_sha FROM files")
        .map_err(sql_err)?;
    let rows = stmt
        .query_map([], |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)))
        .map_err(sql_err)?;
    let mut map = HashMap::new();
    for pair in rows.flatten() {
        map.insert(pair.0, pair.1);
    }
    Ok(map)
}

fn should_index_path(
    path: &str,
    registry: &ParserRegistry,
    cfg: &intel_proto::AiraConfigSubset,
) -> bool {
    registry.supports_path(path)
        || is_markdown_path(path)
        || is_ledger_path(path, cfg)
        || path == ".aira/config"
}

fn purge_paths_without_fts(
    tx: &Connection,
    paths: &[&str],
) -> Result<(usize, usize, usize), StoreError> {
    if paths.is_empty() {
        return Ok((0, 0, 0));
    }
    let mut del_symbols = tx
        .prepare("DELETE FROM symbols WHERE file = ?1")
        .map_err(sql_err)?;
    let mut del_edges = tx
        .prepare("DELETE FROM edges WHERE file = ?1")
        .map_err(sql_err)?;
    let mut del_docs = tx
        .prepare("DELETE FROM doc_sections WHERE path = ?1")
        .map_err(sql_err)?;
    let mut del_ledger = tx
        .prepare("DELETE FROM ledger_entries WHERE file = ?1")
        .map_err(sql_err)?;
    let mut del_files = tx
        .prepare("DELETE FROM files WHERE path = ?1")
        .map_err(sql_err)?;

    let mut total_syms = 0usize;
    let mut total_docs = 0usize;
    let mut total_files = 0usize;
    for path in paths {
        total_syms += del_symbols.execute(params![path]).map_err(sql_err)?;
        del_edges.execute(params![path]).map_err(sql_err)?;
        total_docs += del_docs.execute(params![path]).map_err(sql_err)?;
        del_ledger.execute(params![path]).map_err(sql_err)?;
        total_files += del_files.execute(params![path]).map_err(sql_err)?;
    }
    Ok((total_syms, total_docs, total_files))
}

fn insert_symbol_row(
    tx: &Connection,
    sym: &SymbolRecord,
    insert_fts: bool,
) -> Result<(), StoreError> {
    tx.execute(
        "INSERT OR REPLACE INTO symbols
         (id, name, qualified_name, kind, language, file, start_line, end_line, signature, parent_symbol, is_test, blob_sha)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12)",
        params![
            sym.id,
            sym.name,
            sym.qualified_name,
            symbol_kind_to_str(sym.kind),
            sym.language,
            sym.file,
            sym.start_line,
            sym.end_line,
            sym.signature,
            sym.parent_symbol,
            i32::from(sym.is_test),
            sym.blob_sha
        ],
    )
    .map_err(sql_err)?;
    if insert_fts {
        insert_symbol_fts(tx, sym)?;
    }
    Ok(())
}

fn insert_symbol_fts(tx: &Connection, sym: &SymbolRecord) -> Result<(), StoreError> {
    let ident_tokens = compute_symbol_ident_tokens(&sym.name, &sym.qualified_name);
    let path_tokens = split_identifier_tokens(&sym.file);
    tx.execute(
        "INSERT INTO fts_symbols
         (symbol_id, name, ident_tokens, qualified_name, file, path_tokens, signature)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)",
        params![
            sym.id,
            sym.name,
            ident_tokens,
            sym.qualified_name,
            sym.file,
            path_tokens,
            sym.signature.as_deref().unwrap_or("")
        ],
    )
    .map_err(sql_err)?;
    Ok(())
}

fn insert_doc_fts(
    tx: &Connection,
    section_id: i64,
    path: &str,
    heading: &str,
    slug: &str,
    body: &str,
) -> Result<(), StoreError> {
    let path_tokens = split_identifier_tokens(path);
    let heading_tokens = split_identifier_tokens(heading);
    tx.execute(
        "INSERT INTO fts_docs
         (section_id, path, path_tokens, heading, heading_tokens, slug, body_text)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)",
        params![
            section_id,
            path,
            path_tokens,
            heading,
            heading_tokens,
            slug,
            body
        ],
    )
    .map_err(sql_err)?;
    Ok(())
}

fn insert_file_fts(tx: &Connection, path: &str, language: &str) -> Result<(), StoreError> {
    let path_tokens = split_identifier_tokens(path);
    tx.execute(
        "INSERT INTO fts_files (path, path_exact, path_tokens, language)
         VALUES (?1, ?2, ?3, ?4)",
        params![path, path, path_tokens, language],
    )
    .map_err(sql_err)?;
    Ok(())
}

fn redact_and_clamp(raw: &str, max_bytes: usize) -> String {
    let redacted = redact_secrets(raw).text;
    let trimmed = redacted.trim();
    if trimmed.len() <= max_bytes {
        trimmed.to_string()
    } else {
        let mut end = max_bytes;
        while end > 0 && !trimmed.is_char_boundary(end) {
            end -= 1;
        }
        trimmed[..end].to_string()
    }
}

fn insert_edge_row(tx: &Connection, edge: &EdgeRecord) -> Result<(), StoreError> {
    let meta_json = edge
        .meta
        .as_ref()
        .and_then(|v| serde_json::to_string(v).ok());
    tx.execute(
        "INSERT INTO edges (src, dst, kind, file, line, confidence, meta_json)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)",
        params![
            edge.src,
            edge.dst,
            edge.kind,
            edge.file,
            edge.line,
            confidence_to_str(edge.confidence),
            meta_json
        ],
    )
    .map_err(sql_err)?;
    Ok(())
}

fn invalidate_cache_by_blobs_in_tx(
    tx: &Connection,
    blob_shas: &[String],
) -> Result<usize, StoreError> {
    if blob_shas.is_empty() {
        return Ok(0);
    }
    let doomed_blobs: HashSet<&str> = blob_shas.iter().map(String::as_str).collect();
    let keys: Vec<String> = {
        let mut stmt = tx
            .prepare("SELECT key, cited_blobs_json FROM verified_cache")
            .map_err(sql_err)?;
        let rows = stmt
            .query_map([], |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)))
            .map_err(sql_err)?;
        let mut doomed = Vec::new();
        for row in rows.flatten() {
            if let Ok(map) = serde_json::from_str::<BTreeMap<String, String>>(&row.1) {
                if map.values().any(|v| doomed_blobs.contains(v.as_str())) {
                    doomed.push(row.0);
                }
            }
        }
        doomed
    };
    if keys.is_empty() {
        return Ok(0);
    }
    let mut del = tx
        .prepare("DELETE FROM verified_cache WHERE key = ?1")
        .map_err(sql_err)?;
    for key in &keys {
        del.execute(params![key]).map_err(sql_err)?;
    }
    Ok(keys.len())
}

#[allow(dead_code)]
fn invalidate_cache_by_blob_in_tx(tx: &Connection, blob_sha: &str) -> Result<usize, StoreError> {
    invalidate_cache_by_blobs_in_tx(tx, &[blob_sha.to_string()])
}

fn row_to_symbol(row: &rusqlite::Row<'_>) -> rusqlite::Result<SymbolRecord> {
    let kind_str: String = row.get(3)?;
    let is_test: i32 = row.get(10)?;
    Ok(SymbolRecord {
        id: row.get(0)?,
        name: row.get(1)?,
        qualified_name: row.get(2)?,
        kind: str_to_symbol_kind(&kind_str),
        language: row.get(4)?,
        file: row.get(5)?,
        start_line: row.get(6)?,
        end_line: row.get(7)?,
        signature: row.get(8)?,
        parent_symbol: row.get(9)?,
        is_test: is_test != 0,
        blob_sha: row.get(11)?,
    })
}

fn row_to_edge(row: &rusqlite::Row<'_>) -> rusqlite::Result<EdgeRecord> {
    let conf_str: String = row.get(5)?;
    let meta_json: Option<String> = row.get(6)?;
    let meta = meta_json.and_then(|s| serde_json::from_str(&s).ok());
    Ok(EdgeRecord {
        src: row.get(0)?,
        dst: row.get(1)?,
        kind: row.get(2)?,
        file: row.get(3)?,
        line: row.get(4)?,
        confidence: str_to_confidence(&conf_str),
        meta,
    })
}

fn row_to_doc_section(row: &rusqlite::Row<'_>) -> rusqlite::Result<DocSection> {
    let retired: i32 = row.get(9)?;
    Ok(DocSection {
        path: row.get(0)?,
        heading: row.get(1)?,
        level: row.get(2)?,
        section_num: row.get(3)?,
        slug: row.get(4)?,
        start_line: row.get(5)?,
        end_line: row.get(6)?,
        token_estimate: row.get(7)?,
        weight: row.get(8)?,
        retired: retired != 0,
        blob_sha: row.get(10)?,
    })
}

fn row_to_ledger(row: &rusqlite::Row<'_>) -> rusqlite::Result<LedgerRecord> {
    let is_dead: i32 = row.get(3)?;
    let fields_json: String = row.get(6)?;
    let fields = serde_json::from_str(&fields_json).unwrap_or_default();
    Ok(LedgerRecord {
        id: row.get(0)?,
        class: row.get(1)?,
        status: row.get(2)?,
        is_dead: is_dead != 0,
        title: row.get(4)?,
        file: row.get(5)?,
        fields,
        body_excerpt: row.get(7)?,
    })
}

fn row_to_commit(row: &rusqlite::Row<'_>) -> rusqlite::Result<CommitRecord> {
    let files_json: String = row.get(5)?;
    let ledger_json: String = row.get(6)?;
    Ok(CommitRecord {
        sha: row.get(0)?,
        short_sha: row.get(1)?,
        author: row.get(2)?,
        timestamp: row.get(3)?,
        subject: row.get(4)?,
        files: serde_json::from_str(&files_json).unwrap_or_default(),
        ledger_ids: serde_json::from_str(&ledger_json).unwrap_or_default(),
    })
}

fn symbol_kind_to_str(k: SymbolKind) -> &'static str {
    match k {
        SymbolKind::Module => "module",
        SymbolKind::Class => "class",
        SymbolKind::Struct => "struct",
        SymbolKind::Enum => "enum",
        SymbolKind::Trait => "trait",
        SymbolKind::Interface => "interface",
        SymbolKind::Function => "function",
        SymbolKind::Method => "method",
        SymbolKind::Const => "const",
        SymbolKind::Var => "var",
        SymbolKind::TypeAlias => "type_alias",
        SymbolKind::Macro => "macro",
        SymbolKind::Other => "other",
    }
}

fn str_to_symbol_kind(s: &str) -> SymbolKind {
    match s {
        "module" => SymbolKind::Module,
        "class" => SymbolKind::Class,
        "struct" => SymbolKind::Struct,
        "enum" => SymbolKind::Enum,
        "trait" => SymbolKind::Trait,
        "interface" => SymbolKind::Interface,
        "function" => SymbolKind::Function,
        "method" => SymbolKind::Method,
        "const" => SymbolKind::Const,
        "var" => SymbolKind::Var,
        "type_alias" => SymbolKind::TypeAlias,
        "macro" => SymbolKind::Macro,
        _ => SymbolKind::Other,
    }
}

fn confidence_to_str(c: EdgeConfidence) -> &'static str {
    match c {
        EdgeConfidence::Ast => "ast",
        EdgeConfidence::Scip => "scip",
        EdgeConfidence::Name => "name",
        EdgeConfidence::Plugin => "plugin",
    }
}

fn str_to_confidence(s: &str) -> EdgeConfidence {
    match s {
        "scip" => EdgeConfidence::Scip,
        "name" => EdgeConfidence::Name,
        "plugin" => EdgeConfidence::Plugin,
        _ => EdgeConfidence::Ast,
    }
}

fn confidence_rank(c: EdgeConfidence) -> u8 {
    match c {
        EdgeConfidence::Scip => 0,
        EdgeConfidence::Plugin => 1,
        EdgeConfidence::Ast => 2,
        EdgeConfidence::Name => 3,
    }
}

fn build_symbol_fts_terms(trimmed: &str) -> Vec<String> {
    if !trimmed.is_empty() && trimmed.chars().all(|c| c.is_alphanumeric() || c == '_') {
        vec![escape_fts5_term(&trimmed.to_ascii_lowercase())]
    } else {
        expand_fts_or_query(trimmed)
    }
}

fn unquote_fts_terms(fts_terms: &[String]) -> Vec<String> {
    fts_terms
        .iter()
        .map(|t| {
            t.strip_prefix('"')
                .and_then(|s| s.strip_suffix('"'))
                .unwrap_or(t)
                .replace("\"\"", "\"")
        })
        .filter(|t| !t.is_empty())
        .collect()
}

fn symbol_exact_or_suffix_bonus(sym: &SymbolRecord, q_lower: &str) -> f64 {
    let name_l = sym.name.to_ascii_lowercase();
    let qual_l = sym.qualified_name.to_ascii_lowercase();
    if name_l == q_lower || qual_l == q_lower {
        1_000_000.0
    } else if qual_l.ends_with(&format!(".{q_lower}")) || qual_l.ends_with(&format!("::{q_lower}"))
    {
        500_000.0
    } else {
        0.0
    }
}

fn score_symbol_substring(sym: &SymbolRecord, q_lower: &str) -> f64 {
    let name_l = sym.name.to_ascii_lowercase();
    let qual_l = sym.qualified_name.to_ascii_lowercase();
    if name_l.starts_with(q_lower) || qual_l.starts_with(q_lower) {
        8.0
    } else if name_l.contains(q_lower) || qual_l.contains(q_lower) {
        4.0
    } else if sym
        .signature
        .as_deref()
        .map(|s| s.to_ascii_lowercase().contains(q_lower))
        .unwrap_or(false)
    {
        1.5
    } else {
        0.0
    }
}

fn score_overlay_symbol(sym: &SymbolRecord, q_lower: &str, query_terms: &[String]) -> f64 {
    let mut score = symbol_exact_or_suffix_bonus(sym, q_lower);
    let name_l = sym.name.to_ascii_lowercase();
    let ident_str = compute_symbol_ident_tokens(&sym.name, &sym.qualified_name);
    let ident_set: HashSet<&str> = ident_str.split_whitespace().collect();
    let qual_str = split_identifier_tokens(&sym.qualified_name);
    let qual_set: HashSet<&str> = qual_str.split_whitespace().collect();
    let path_str = split_identifier_tokens(&sym.file);
    let path_set: HashSet<&str> = path_str.split_whitespace().collect();
    let sig_str = sym
        .signature
        .as_deref()
        .map(split_identifier_tokens)
        .unwrap_or_default();
    let sig_set: HashSet<&str> = sig_str.split_whitespace().collect();

    for term in query_terms {
        let t = term.as_str();
        if name_l == t {
            score += 10.0;
        }
        if ident_set.contains(t) {
            score += 6.0;
        }
        if qual_set.contains(t) {
            score += 5.0;
        }
        if path_set.contains(t) {
            score += 4.0;
        }
        if sig_set.contains(t) {
            score += 1.5;
        }
    }

    if !q_lower.contains(char::is_whitespace) && q_lower.len() >= 2 {
        score += score_symbol_substring(sym, q_lower);
    }
    score
}

fn score_overlay_doc(
    sec: &DocSection,
    path_toks: &HashSet<&str>,
    body: &str,
    q_lower: &str,
    query_terms: &[String],
) -> i64 {
    let heading_tok_str = split_identifier_tokens(&sec.heading);
    let heading_toks: HashSet<&str> = heading_tok_str.split_whitespace().collect();
    let slug_tok_str = split_identifier_tokens(&sec.slug);
    let slug_toks: HashSet<&str> = slug_tok_str.split_whitespace().collect();
    let body_lower = body.to_ascii_lowercase();

    let mut score = 0i64;
    for term in query_terms {
        let t = term.as_str();
        if heading_toks.contains(t) {
            score += 600;
        }
        if path_toks.contains(t) {
            score += 400;
        }
        if slug_toks.contains(t) {
            score += 400;
        }
        if body_lower.contains(t) {
            score += 100;
        }
    }
    if !q_lower.is_empty() && sec.heading.to_ascii_lowercase().contains(q_lower) {
        score += 800;
    }
    score
}

fn file_exact_or_suffix_bonus(path: &str, q_lower: &str) -> f64 {
    let p_lower = path.to_ascii_lowercase();
    if p_lower == q_lower {
        1_000_000.0
    } else if p_lower.ends_with(&format!("/{q_lower}")) {
        500_000.0
    } else {
        0.0
    }
}

fn score_overlay_file(path: &str, language: &str, q_lower: &str, query_terms: &[String]) -> f64 {
    let mut score = file_exact_or_suffix_bonus(path, q_lower);
    let p_lower = path.to_ascii_lowercase();
    let lang_lower = language.to_ascii_lowercase();
    let path_tok_str = split_identifier_tokens(path);
    let path_toks: HashSet<&str> = path_tok_str.split_whitespace().collect();

    for term in query_terms {
        let t = term.as_str();
        if p_lower.split('/').any(|seg| seg == t) {
            score += 8.0;
        }
        if path_toks.contains(t) {
            score += 5.0;
        }
        if lang_lower == t {
            score += 1.0;
        }
    }

    if !q_lower.contains(char::is_whitespace) && q_lower.len() >= 2 && p_lower.contains(q_lower) {
        score += 2.0;
    }
    score
}

fn score_doc_hit(sec: &DocSection, base_score: i64) -> i64 {
    let retired_penalty = if sec.retired { -1_000_000 } else { 0 };
    retired_penalty + i64::from(sec.weight) * 10 + i64::from(sec.level) * 5 + base_score
}

fn expand_edge_dst_targets(dst: &str) -> Vec<String> {
    let mut out = vec![dst.to_string()];
    if let Some((_, qual)) = dst.split_once("::") {
        if !qual.is_empty() && !out.iter().any(|x| x == qual) {
            out.push(qual.to_string());
        }
        if let Some(short) = qual.rsplit(['.', ':']).next() {
            if !short.is_empty() && !out.iter().any(|x| x == short) {
                out.push(short.to_string());
            }
        }
    }
    out
}

fn dedup_and_sort_edges(edges: &mut Vec<EdgeRecord>) {
    edges.sort_by(|a, b| {
        confidence_rank(a.confidence)
            .cmp(&confidence_rank(b.confidence))
            .then_with(|| a.file.cmp(&b.file))
            .then_with(|| a.line.cmp(&b.line))
            .then_with(|| a.src.cmp(&b.src))
            .then_with(|| a.dst.cmp(&b.dst))
            .then_with(|| a.kind.cmp(&b.kind))
    });
    let mut seen = HashSet::new();
    edges.retain(|e| {
        seen.insert((
            e.src.clone(),
            e.dst.clone(),
            e.kind.clone(),
            e.file.clone(),
            e.line,
        ))
    });
}

fn resolve_safe_worktree_path(worktree_dir: &Path, rel_path: &str) -> Result<PathBuf, StoreError> {
    let rel = Path::new(rel_path);
    if rel.is_absolute() {
        return Err(StoreError::Backend(format!(
            "path must be relative to worktree_dir: {rel_path}"
        )));
    }
    for comp in rel.components() {
        if matches!(
            comp,
            Component::ParentDir | Component::RootDir | Component::Prefix(_)
        ) {
            return Err(StoreError::Backend(format!(
                "path escapes worktree_dir: {rel_path}"
            )));
        }
    }
    Ok(worktree_dir.join(rel))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn resolve_sync_threads_bounds_default_and_honors_env_override() {
        assert_eq!(resolve_sync_threads_from(1, None), 2);
        assert_eq!(resolve_sync_threads_from(2, None), 2);
        assert_eq!(resolve_sync_threads_from(4, None), 2);
        assert_eq!(resolve_sync_threads_from(8, None), 4);
        assert_eq!(resolve_sync_threads_from(12, None), 6);
        assert_eq!(resolve_sync_threads_from(24, None), 6);
        assert_eq!(resolve_sync_threads_from(64, None), 6);

        // Explicit AIRA_INTEL_THREADS override
        assert_eq!(resolve_sync_threads_from(16, Some("1")), 1);
        assert_eq!(resolve_sync_threads_from(16, Some("10")), 10);
        // Invalid/zero/empty values fall back safely to default clamp
        assert_eq!(resolve_sync_threads_from(16, Some("0")), 6);
        assert_eq!(resolve_sync_threads_from(16, Some("abc")), 6);
        assert_eq!(resolve_sync_threads_from(8, Some("  ")), 4);
    }

    #[test]
    fn embedding_matrix_cache_matches_cosine_parity_and_invalidates_on_mutations() {
        let dir = std::env::temp_dir().join(format!(
            "aira-intel-vec-cache-{}-{:?}",
            std::process::id(),
            std::thread::current().id()
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).expect("mkdir");
        let db_path = dir.join("vec.sqlite");
        let store = SqliteIndexStore::with_db_path(&db_path);
        let scope = WorktreeScope::new("/repo/.git", "/repo");

        let v_a = vec![1.0f32, 0.25, -0.5, 0.75];
        let v_b = vec![-0.5f32, 0.5, 1.0, 0.0];
        let v_c = vec![0.25f32, 0.75, 0.5, -0.25];
        let query = vec![0.9f32, 0.2, -0.4, 0.8];

        for (key, kind, path, enc, vec) in [
            ("doc:a", "doc", "docs/a.md", VectorEncoding::F16, &v_a),
            ("doc:b", "doc", "docs/b.md", VectorEncoding::F32, &v_b),
            ("sym:c", "symbol", "src/c.rs", VectorEncoding::F16, &v_c),
        ] {
            store
                .upsert_embedding(
                    &scope,
                    &EmbeddingRecord {
                        key: key.into(),
                        kind: kind.into(),
                        path: Some(path.into()),
                        blob_sha: Some("sha1".into()),
                        model: "qwen3-embedding:0.6b".into(),
                        encoding: enc,
                        vector: vec.clone(),
                    },
                )
                .expect("upsert");
        }

        // First call populates cache; second call hits cache with identical parity.
        let hits1 = store
            .search_embeddings(&scope, &query, None, 10)
            .expect("search 1");
        let hits2 = store
            .search_embeddings(&scope, &query, None, 10)
            .expect("search 2");
        assert_eq!(hits1.len(), 3);
        assert_eq!(hits1[0].key, "doc:a");
        for (h1, h2) in hits1.iter().zip(hits2.iter()) {
            assert_eq!(h1.key, h2.key);
            assert!((h1.score - h2.score).abs() < 1e-6);
        }
        let expected_a = intel_proto::cosine_similarity(
            &query,
            &intel_proto::decode_f16_le(&intel_proto::encode_f16_le(&v_a)),
        );
        let expected_b = intel_proto::cosine_similarity(&query, &v_b);
        assert!((hits1[0].score - expected_a).abs() < 1e-5);
        let hit_b = hits1.iter().find(|h| h.key == "doc:b").unwrap();
        assert!((hit_b.score - expected_b).abs() < 1e-5);

        // Kind filter works from cached matrix.
        let sym_only = store
            .search_embeddings(&scope, &query, Some("symbol"), 10)
            .expect("search symbol");
        assert_eq!(sym_only.len(), 1);
        assert_eq!(sym_only[0].key, "sym:c");

        // In-place update invalidates cache and changes ranking.
        store
            .upsert_embedding(
                &scope,
                &EmbeddingRecord {
                    key: "doc:b".into(),
                    kind: "doc".into(),
                    path: Some("docs/b.md".into()),
                    blob_sha: Some("sha2".into()),
                    model: "qwen3-embedding:0.6b".into(),
                    encoding: VectorEncoding::F16,
                    vector: query.clone(),
                },
            )
            .expect("update doc:b");
        let hits_updated = store
            .search_embeddings(&scope, &query, None, 10)
            .expect("search updated");
        assert_eq!(hits_updated[0].key, "doc:b");
        assert!((hits_updated[0].score - 1.0).abs() < 1e-3);

        // delete_embeddings_for_path invalidates cache.
        assert_eq!(
            store
                .delete_embeddings_for_path(&scope, "docs/b.md")
                .expect("delete"),
            1
        );
        let hits_after_del = store
            .search_embeddings(&scope, &query, None, 10)
            .expect("search after del");
        assert_eq!(hits_after_del.len(), 2);
        assert!(hits_after_del.iter().all(|h| h.key != "doc:b"));

        // prune_stale_embeddings invalidates cache.
        let keep: HashSet<String> = ["doc:a".to_string()].into_iter().collect();
        assert_eq!(
            store
                .prune_stale_embeddings(&scope, "qwen3-embedding:0.6b", &keep)
                .expect("prune"),
            1
        );
        let hits_after_prune = store
            .search_embeddings(&scope, &query, None, 10)
            .expect("search after prune");
        assert_eq!(hits_after_prune.len(), 1);
        assert_eq!(hits_after_prune[0].key, "doc:a");

        // External SQLite write (simulating another process) invalidates via fingerprint!
        {
            let ext_conn = Connection::open(&db_path).expect("ext conn");
            let ext_blob = encode_vector(&query, VectorEncoding::F16);
            ext_conn
                .execute(
                    "INSERT OR REPLACE INTO embeddings
                     (key, kind, path, blob_sha, model, dim, encoding, vector_blob, updated_at)
                     VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9)",
                    params![
                        "doc:ext",
                        "doc",
                        "docs/ext.md",
                        "sha-ext",
                        "qwen3-embedding:0.6b",
                        query.len() as i64,
                        "f16",
                        ext_blob,
                        unix_now()
                    ],
                )
                .expect("ext insert");
        }
        let hits_after_ext = store
            .search_embeddings(&scope, &query, None, 10)
            .expect("search after ext");
        assert_eq!(hits_after_ext.len(), 2);
        assert_eq!(hits_after_ext[0].key, "doc:ext");

        drop(store);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn list_embeddable_chunks_skips_doc_sections_already_in_ledger_entries() {
        let dir = std::env::temp_dir().join(format!(
            "aira-intel-dedup-ledger-{}-{:?}",
            std::process::id(),
            std::thread::current().id()
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).expect("mkdir");
        let db_path = dir.join("dedup.sqlite");
        let store = SqliteIndexStore::with_db_path(&db_path);
        let scope = WorktreeScope::new("/repo/.git", "/repo");

        {
            let conn_arc = store.connection_for_scope(&scope).expect("conn");
            let conn = lock_conn(&conn_arc).expect("lock");
            conn.execute(
                "INSERT OR REPLACE INTO meta (key, value) VALUES ('status', 'ready'), ('complete', '1'), ('base_sha', 'abc123')",
                [],
            )
            .expect("meta");
            conn.execute(
                "INSERT INTO doc_sections (path, heading, level, slug, start_line, end_line, token_estimate, weight, retired, blob_sha, body_text)
                 VALUES
                   ('docs/GUIDE.md', 'Guide', 1, 'guide', 1, 10, 20, 100, 0, 'sha-guide', 'Normal guide content'),
                   ('docs/ledger/VR-101.md', 'VR-101', 1, 'vr-101', 1, 10, 20, 50, 0, 'sha-vr', 'Ledger body duplicated as doc')",
                [],
            )
            .expect("doc_sections");
            conn.execute(
                "INSERT INTO ledger_entries (id, class, status, is_dead, title, file, fields_json, body_excerpt, blob_sha)
                 VALUES ('VR-101', 'tickets', 'open', 0, 'Verify rule', 'docs/ledger/VR-101.md', '{}', 'Ledger excerpt', 'sha-vr')",
                [],
            )
            .expect("ledger_entries");
        }

        let chunks = store
            .list_embeddable_chunks(&scope, EmbedScope::Docs)
            .expect("list_embeddable_chunks");
        let ids: Vec<&str> = chunks.iter().map(|c| c.item_id.as_str()).collect();
        assert_eq!(
            chunks.len(),
            2,
            "expected 1 normal doc + 1 ledger, got {ids:?}"
        );
        assert!(chunks
            .iter()
            .any(|c| c.kind == "doc" && c.path == "docs/GUIDE.md"));
        assert!(chunks
            .iter()
            .any(|c| c.kind == "ledger" && c.item_id == "ledger:VR-101"));
        assert!(
            !chunks
                .iter()
                .any(|c| c.kind == "doc" && c.path == "docs/ledger/VR-101.md"),
            "ledger file must not be double-embedded as a doc chunk: {chunks:?}"
        );

        drop(store);
        let _ = fs::remove_dir_all(&dir);
    }
}
