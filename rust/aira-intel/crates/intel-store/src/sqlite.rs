//! Shared SQLite index store (`SqliteIndexStore`) implementing `IndexStore`,
//! `IndexWriter`, `EmbeddingStore`, and `VerifiedCacheStore`.

use std::cell::RefCell;
use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};
use std::fs;
use std::ops::Deref;
use std::path::{Component, Path, PathBuf};
use std::sync::{Arc, Mutex, OnceLock, RwLock};
use std::time::{SystemTime, UNIX_EPOCH};

use intel_parse::{
    resolve_doc_metadata, trailing_ident_segment, DefaultMarkdownExtractor, DefaultScipIngester,
    MarkdownExtractor, ParsedFile, ParserRegistry, ScipIngester,
};
use intel_proto::{
    edge_kind, escape_fts5_term, expand_fts_or_query, is_denied_secret_path, normalize_rel_path,
    redact_as, redact_slice, split_identifier_tokens, CommitRecord, DocSection, EdgeConfidence,
    EdgeRecord, EmbedScope, IndexState, IndexStatus, LedgerRecord, PluginMode, SourceSlice,
    SymbolKind, SymbolRecord, SyncData, TextKind,
};
use rayon::prelude::*;
use rusqlite::{params, Connection, OptionalExtension, Transaction, TransactionBehavior};

use crate::git;
use crate::ledger::{
    is_ledger_path, parse_ledger_file, try_load_aira_config, try_load_aira_config_at_rev,
};
use crate::overlay::{
    build_exclude_globset, compute_overlay, count_overlay_files, is_markdown_path,
    run_edges_plugin, OverlayCache, OverlaySnapshot,
};
use crate::schema::{
    compute_edge_dst_name, compute_symbol_ident_tokens, decode_vector, encode_vector,
    open_and_migrate, open_reader_connection, rebuild_fts_docs, rebuild_fts_files,
    rebuild_fts_symbols, resolve_db_path,
};
use crate::traits::{
    EmbedChunk, EmbeddingMatch, EmbeddingRecord, EmbeddingStore, VectorEncoding,
    VerifiedCacheEntry, VerifiedCacheStore,
};
use crate::{IndexStore, IndexWriter, RepoMapStats, StoreError, WorktreeScope};

const MAX_INDEXED_FILE_BYTES: usize = 4 * 1024 * 1024;
const DEFAULT_COMMIT_HISTORY_LIMIT: usize = 500;
const MAX_EMBED_CHUNK_BYTES: usize = 8192;
const MAX_READER_POOL_PER_DB: usize = 4;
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
    model: String,
    updated_at: i64,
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
    latest_model: Option<String>,
    rows: Vec<CachedEmbeddingRow>,
    f16_pool: Vec<u16>,
    f32_pool: Vec<f32>,
}

/// RAII handle returning a checked-out WAL reader [`Connection`] back to its per-DB pool.
struct PooledReaderConn {
    conn: Option<Connection>,
    pool: Arc<Mutex<Vec<Connection>>>,
}

impl Deref for PooledReaderConn {
    type Target = Connection;

    fn deref(&self) -> &Self::Target {
        self.conn.as_ref().expect("reader connection present")
    }
}

impl Drop for PooledReaderConn {
    fn drop(&mut self) {
        if let Some(conn) = self.conn.take() {
            if let Ok(mut guard) = self.pool.lock() {
                if guard.len() < MAX_READER_POOL_PER_DB {
                    guard.push(conn);
                }
            }
        }
    }
}

struct ActiveSyncGuard<'a> {
    active_syncs: &'a Mutex<HashMap<PathBuf, usize>>,
    db_path: PathBuf,
}

impl Drop for ActiveSyncGuard<'_> {
    fn drop(&mut self) {
        if let Ok(mut guard) = self.active_syncs.lock() {
            if let Some(cnt) = guard.get_mut(&self.db_path) {
                *cnt = cnt.saturating_sub(1);
                if *cnt == 0 {
                    guard.remove(&self.db_path);
                }
            }
        }
    }
}

/// Production SQLite-backed code/doc/ledger/commit/vector index with
/// synchronous per-worktree live overlay, non-blocking WAL reader pools,
/// and per-DB sync serialization.
#[derive(Debug)]
pub struct SqliteIndexStore {
    location: StoreLocation,
    writer_conns: RwLock<HashMap<PathBuf, Arc<Mutex<Connection>>>>,
    initialized_dbs: RwLock<HashSet<PathBuf>>,
    reader_pools: RwLock<HashMap<PathBuf, Arc<Mutex<Vec<Connection>>>>>,
    overlay_cache: OverlayCache,
    embedding_caches: Mutex<HashMap<PathBuf, Arc<EmbeddingMatrixCache>>>,
    sync_locks: Mutex<HashMap<PathBuf, Arc<Mutex<()>>>>,
    active_syncs: Mutex<HashMap<PathBuf, usize>>,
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
        Self::from_location(StoreLocation::CacheDir(None))
    }

    /// Creates a store placing per-repo SQLite DBs under `cache_dir`.
    pub fn with_cache_dir(cache_dir: impl Into<PathBuf>) -> Self {
        Self::from_location(StoreLocation::CacheDir(Some(cache_dir.into())))
    }

    /// Creates a store backed by a single explicit SQLite DB path.
    pub fn with_db_path(db_path: impl Into<PathBuf>) -> Self {
        Self::from_location(StoreLocation::ExplicitPath(db_path.into()))
    }

    fn from_location(location: StoreLocation) -> Self {
        Self {
            location,
            writer_conns: RwLock::new(HashMap::new()),
            initialized_dbs: RwLock::new(HashSet::new()),
            reader_pools: RwLock::new(HashMap::new()),
            overlay_cache: OverlayCache::new(),
            embedding_caches: Mutex::new(HashMap::new()),
            sync_locks: Mutex::new(HashMap::new()),
            active_syncs: Mutex::new(HashMap::new()),
        }
    }

    fn sync_lock_for_db(&self, db_path: &Path) -> Result<Arc<Mutex<()>>, StoreError> {
        let mut guard = self
            .sync_locks
            .lock()
            .map_err(|_| StoreError::Backend("sync_locks mutex poisoned".to_string()))?;
        Ok(Arc::clone(
            guard
                .entry(db_path.to_path_buf())
                .or_insert_with(|| Arc::new(Mutex::new(()))),
        ))
    }

    fn enter_active_sync(&self, db_path: &Path) -> ActiveSyncGuard<'_> {
        if let Ok(mut guard) = self.active_syncs.lock() {
            *guard.entry(db_path.to_path_buf()).or_insert(0) += 1;
        }
        ActiveSyncGuard {
            active_syncs: &self.active_syncs,
            db_path: db_path.to_path_buf(),
        }
    }

    fn is_sync_active(&self, db_path: &Path) -> bool {
        self.active_syncs
            .lock()
            .ok()
            .and_then(|g| g.get(db_path).copied())
            .unwrap_or(0)
            > 0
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
        let conn = self.reader_connection_for_scope(scope)?;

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
        let mut latest_ts = i64::MIN;
        let mut latest_model: Option<String> = None;
        let lut = f16_lut();

        let mut stmt = conn
            .prepare(
                "SELECT key, kind, path, blob_sha, model, updated_at, encoding, vector_blob
                 FROM embeddings",
            )
            .map_err(sql_err)?;

        let mut q = stmt.query([]).map_err(sql_err)?;
        while let Some(r) = q.next().map_err(sql_err)? {
            let key: String = r.get(0).map_err(sql_err)?;
            let row_kind: String = r.get(1).map_err(sql_err)?;
            let path: Option<String> = r.get(2).map_err(sql_err)?;
            let blob_sha: Option<String> = r.get(3).map_err(sql_err)?;
            let model: String = r.get(4).map_err(sql_err)?;
            let updated_at: i64 = r.get(5).map_err(sql_err)?;
            let enc_str = r.get_ref(6).map_err(sql_err)?.as_str().unwrap_or("f16");
            let blob = r
                .get_ref(7)
                .map_err(sql_err)?
                .as_blob()
                .map_err(|e| StoreError::Backend(format!("embedding blob: {e}")))?;
            let encoding = VectorEncoding::from_str_lossy(enc_str);

            if updated_at >= latest_ts {
                latest_ts = updated_at;
                latest_model = Some(model.clone());
            }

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
                        model,
                        updated_at,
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
                        model,
                        updated_at,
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
            latest_model,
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

    /// The number of parsed changed files currently held in memory.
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
    /// a per-DB sync lock while readers continue serving the last complete WAL snapshot.
    pub fn sync_with_report_shared(
        &self,
        scope: &WorktreeScope,
        force: bool,
    ) -> Result<(IndexState, SyncData), StoreError> {
        let db_path = self.db_path_for_scope(scope);
        let db_lock = self.sync_lock_for_db(&db_path)?;
        let _sync_guard = db_lock
            .lock()
            .map_err(|_| StoreError::Backend("per-db sync lock poisoned".to_string()))?;
        let _active_guard = self.enter_active_sync(&db_path);

        let conn_arc = self.writer_connection_for_scope(scope)?;
        mark_index_unless_ready(
            &*lock_conn(&conn_arc)?,
            IndexStatus::Building,
            &scope.repo_common_dir,
        )?;

        let wt = Path::new(&scope.worktree_dir);
        let build_result = if !wt.exists() {
            Err(StoreError::NotFound(format!(
                "worktree_dir does not exist: {}",
                scope.worktree_dir
            )))
        } else {
            self.run_base_sync(&conn_arc, scope, force)
        };

        match build_result {
            Ok((base_sha, report, non_fatal_sync_warning)) => {
                clear_thread_local_overlay_scope();
                let (cfg, _) = try_load_aira_config(wt).unwrap_or_default();
                let excludes = build_exclude_globset(
                    &cfg.intel
                        .as_ref()
                        .map(|i| i.exclude_globs.clone())
                        .unwrap_or_default(),
                );
                let overlay_files = count_overlay_files(scope, &base_sha, &excludes).unwrap_or(0);
                let mut ready_state = IndexState::ready(base_sha, overlay_files);
                ready_state.last_sync_error = non_fatal_sync_warning;
                Ok((ready_state, report))
            }
            Err(err) => {
                let err_msg = err.to_string();
                if let Ok(conn) = lock_conn(&conn_arc) {
                    let _ =
                        mark_index_unless_ready(&conn, IndexStatus::Error, &scope.repo_common_dir);
                    let _ = write_meta_last_sync_error(&conn, Some(&err_msg));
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
    ) -> Result<(String, SyncData, Option<String>), StoreError> {
        let wt = Path::new(&scope.worktree_dir);
        let common_dir = Path::new(&scope.repo_common_dir);

        // Pin shared base sync strictly to the repo's default branch ref
        // (`refs/remotes/origin/<default>` when strictly ahead of local `<default>`,
        // else `refs/heads/<default>`, falling back to `HEAD` when neither exists),
        // AND read `.aira/config` from `<base_sha>:.aira/config` rather than the caller's worktree!
        let base_sha = git::resolve_default_base_sha(common_dir, wt)?;
        let (cfg, _) = try_load_aira_config_at_rev(wt, &base_sha)?;
        let intel_cfg = cfg.intel.clone().unwrap_or_default();
        let excludes = build_exclude_globset(&intel_cfg.exclude_globs);
        let registry = ParserRegistry::from_config(&intel_cfg)?;
        let tracked = git::list_tracked_blobs_at(wt, &base_sha)?;

        let existing_files: HashMap<String, String> = {
            let conn = self.reader_connection_for_scope(scope)?;
            load_existing_file_blobs(&conn)?
        };

        let mut tracked_map: HashMap<String, String> = HashMap::with_capacity(tracked.len());
        let mut to_index: Vec<(String, String)> = Vec::new();
        let mut files_skipped = 0usize;

        for (path, blob_sha) in tracked {
            if excludes.is_match(&path)
                || is_denied_secret_path(Path::new(&path))
                || !should_index_path(&path, &registry, &cfg)
            {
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
                if !old_sha.is_empty() {
                    invalidated_blobs.push(old_sha.clone());
                }
            }
        }
        for (p, new_sha) in &to_index {
            if let Some(old_sha) = existing_files.get(p) {
                if !old_sha.is_empty() && old_sha != new_sha {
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

        let commits = git::recent_commits(wt, Some(&base_sha), DEFAULT_COMMIT_HISTORY_LIMIT)?;
        let now_ts = unix_now();

        // Run configured `intel.plugins.edges` BEFORE opening the SQLite write transaction
        // so subprocess execution never holds a SQLite write lock.
        let plugin_outcome: Option<Result<Vec<EdgeRecord>, String>> =
            intel_cfg.plugins.edges.as_ref().map(|argv| {
                let plugin_wt = resolve_base_checkout_dir(common_dir, wt, &base_sha);
                run_edges_plugin(argv, plugin_wt, &[], PluginMode::Full)
            });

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

        // Persist `intel.plugins.edges` results. If the plugin failed, preserve all
        // previously stored `confidence = 'plugin'` edges and record the failure in
        // `meta.last_sync_error` instead of wiping domain edges.
        let mut non_fatal_warning: Option<String> = None;
        match plugin_outcome {
            Some(Ok(plugin_edges)) => {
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
            Some(Err(plugin_err)) => {
                non_fatal_warning = Some(format!(
                    "edges plugin failed (preserved prior plugin edges): {plugin_err}"
                ));
            }
            None => {
                tx.execute("DELETE FROM edges WHERE confidence = 'plugin'", [])
                    .map_err(sql_err)?;
            }
        }

        // Invalidate verified_cache rows referencing stale blobs in a single pass.
        if !invalidated_blobs.is_empty() {
            let _ = invalidate_cache_by_blobs_in_tx(&tx, &invalidated_blobs)?;
        }

        // Mark index ready atomically and update/clear `last_sync_error`.
        write_meta_status(
            &tx,
            Some(&base_sha),
            IndexStatus::Ready,
            true,
            &scope.repo_common_dir,
        )?;
        write_meta_last_sync_error(&tx, non_fatal_warning.as_deref())?;
        tx.commit()
            .map_err(|e| StoreError::Backend(format!("commit sync tx: {e}")))?;

        let report = SyncData {
            base_sha: Some(base_sha.clone()),
            files_indexed: parsed_items.len(),
            files_skipped,
            symbols_indexed,
            edges_indexed,
        };
        Ok((base_sha, report, non_fatal_warning))
    }

    fn writer_connection_for_scope(
        &self,
        scope: &WorktreeScope,
    ) -> Result<Arc<Mutex<Connection>>, StoreError> {
        let path = self.db_path_for_scope(scope);
        if let Ok(map) = self.writer_conns.read() {
            if let Some(conn) = map.get(&path) {
                return Ok(Arc::clone(conn));
            }
        }
        let conn = open_and_migrate(&path)?;
        if let Ok(mut init) = self.initialized_dbs.write() {
            init.insert(path.clone());
        }
        let arc = Arc::new(Mutex::new(conn));
        if let Ok(mut map) = self.writer_conns.write() {
            let entry = map.entry(path).or_insert_with(|| Arc::clone(&arc));
            return Ok(Arc::clone(entry));
        }
        Ok(arc)
    }

    fn reader_connection_for_scope(
        &self,
        scope: &WorktreeScope,
    ) -> Result<PooledReaderConn, StoreError> {
        let path = self.db_path_for_scope(scope);
        let already_init = self
            .initialized_dbs
            .read()
            .map(|s| s.contains(&path))
            .unwrap_or(false);
        if !already_init {
            // Run schema initialization/migration once before opening query_only readers.
            let _ = self.writer_connection_for_scope(scope)?;
        }

        let pool_arc = {
            if let Ok(map) = self.reader_pools.read() {
                if let Some(pool) = map.get(&path) {
                    Some(Arc::clone(pool))
                } else {
                    None
                }
            } else {
                None
            }
        };
        let pool_arc = match pool_arc {
            Some(p) => p,
            None => {
                let fresh = Arc::new(Mutex::new(Vec::new()));
                if let Ok(mut map) = self.reader_pools.write() {
                    Arc::clone(
                        map.entry(path.clone())
                            .or_insert_with(|| Arc::clone(&fresh)),
                    )
                } else {
                    fresh
                }
            }
        };

        let reused = pool_arc.lock().ok().and_then(|mut g| g.pop());
        let conn = match reused {
            Some(c) => c,
            None => open_reader_connection(&path)?,
        };
        Ok(PooledReaderConn {
            conn: Some(conn),
            pool: pool_arc,
        })
    }

    /// Reads base index readiness state via a non-blocking WAL reader connection and fails
    /// closed with `StoreError::IndexNotReady` unless the base index is `Ready` and `complete`.
    fn require_ready_base(
        &self,
        scope: &WorktreeScope,
    ) -> Result<(PooledReaderConn, String), StoreError> {
        crate::check_deadline()?;
        let path = self.db_path_for_scope(scope);
        if !path.exists() {
            return Err(StoreError::IndexNotReady(
                "base index missing (run sync first)".to_string(),
            ));
        }
        let conn = self.reader_connection_for_scope(scope)?;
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
        Ok((conn, base_sha))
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
        let snap = compute_overlay(scope, base_sha, &cfg, config_hash, &self.overlay_cache)?;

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
        let db_path = self.db_path_for_scope(scope);
        let db_lock = self.sync_lock_for_db(&db_path)?;
        let _sync_guard = db_lock
            .lock()
            .map_err(|_| StoreError::Backend("per-db sync lock poisoned".to_string()))?;
        let bytes = fs::read(scip_path)?;
        let batch = DefaultScipIngester.ingest_scip(&bytes)?;

        let conn_arc = self.writer_connection_for_scope(scope)?;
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
                        sym.kind.as_str(),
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
            let new_dst_name = compute_edge_dst_name(&edge.dst, meta_json.as_deref());

            let dst_candidates = expand_edge_dst_targets(&edge.dst);
            let mut upgraded_id: Option<i64> = None;
            for cand in &dst_candidates {
                if let Some(id) = tx
                    .query_row(
                        "SELECT id FROM edges
                         WHERE file = ?1 AND line = ?2 AND src = ?3 AND kind = ?4
                           AND confidence != 'scip'
                           AND (dst = ?5 OR dst_name = ?5 OR dst LIKE '%.' || ?5 OR dst LIKE '%::' || ?5)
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
                    "UPDATE edges SET dst = ?1, dst_name = ?2, confidence = 'scip', meta_json = ?3 WHERE id = ?4",
                    params![edge.dst, new_dst_name, meta_json, id],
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
    /// - `EmbedScope::Docs`: non-retired `doc_sections` (`doc:<path>:<slug>`, excluding
    ///   paths already in `ledger_entries`) and `ledger_entries` (`ledger:<id>`).
    ///   Commits are intentionally never embedded so PR file-lists cannot leak answers.
    /// - `EmbedScope::Code`: top-level `symbols` (`sym:<symbol_id>`).
    /// - `EmbedScope::All`: both `Docs` and `Code`.
    pub fn list_embeddable_chunks(
        &self,
        scope: &WorktreeScope,
        embed_scope: EmbedScope,
    ) -> Result<Vec<EmbedChunk>, StoreError> {
        let (conn, _base_sha) = self.require_ready_base(scope)?;
        let mut chunks = Vec::new();

        let include_docs = matches!(embed_scope, EmbedScope::Docs | EmbedScope::All);
        let include_code = matches!(embed_scope, EmbedScope::Code | EmbedScope::All);

        if include_docs {
            // 1. Non-retired doc_sections keyed by stable `doc:<path>:<slug>` (skip paths
            //    already represented in ledger_entries so ledger files are never double-embedded).
            {
                let mut stmt = conn
                    .prepare(
                        "SELECT d.path, d.slug, d.heading, COALESCE(d.blob_sha, ''), d.body_text
                         FROM doc_sections d
                         WHERE d.retired = 0
                           AND NOT EXISTS (SELECT 1 FROM ledger_entries l WHERE l.file = d.path)
                         ORDER BY d.path ASC, d.start_line ASC, d.id ASC",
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
                    let (path, slug, heading, blob_sha, body_text) = row.map_err(sql_err)?;
                    let raw = format!("{path} — {heading}\n{body_text}");
                    let text = redact_and_clamp(&path, &raw, MAX_EMBED_CHUNK_BYTES);
                    if !text.is_empty() {
                        chunks.push(EmbedChunk {
                            item_id: format!("doc:{path}:{slug}"),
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
                    let text = redact_and_clamp(&file, &raw, MAX_EMBED_CHUNK_BYTES);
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
        }

        if include_code {
            // 3. Top-level symbols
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
                let text = redact_and_clamp(&file, &raw, MAX_EMBED_CHUNK_BYTES);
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
        let conn = self.reader_connection_for_scope(scope)?;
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
        let conn_arc = self.writer_connection_for_scope(scope)?;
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
        let conn = self.reader_connection_for_scope(scope)?;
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
        let conn = self.reader_connection_for_scope(scope)?;
        let mut state = read_base_index_state(&conn)?;
        drop(conn);

        if self.is_sync_active(&path) {
            state.syncing = true;
        }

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
        let (conn, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;

        if overlay.hidden_paths.contains(&norm) {
            return Ok(Vec::new());
        }
        if overlay.modified_paths.contains(&norm) {
            return Ok(overlay
                .code_files
                .get(&norm)
                .map(|pf| pf.symbols.clone())
                .unwrap_or_default());
        }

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
        let (conn, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;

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
        let (conn, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;
        let mut out: Vec<EdgeRecord> = {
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
                .filter(|e| keep_base_edge_with_overlay(e, &overlay))
                .map(strip_internal_parser_edge_meta)
                .collect()
        };
        drop(conn);

        for e in overlay.edges_from(src) {
            out.push(strip_internal_parser_edge_meta(e.clone()));
        }
        for e in &overlay.plugin_edges {
            if e.src == src {
                let mut pe = e.clone();
                pe.file = normalize_rel_path(&pe.file);
                pe.confidence = EdgeConfidence::Plugin;
                out.push(pe);
            }
        }

        dedup_and_sort_edges(&mut out);
        Ok(out)
    }

    fn edges_to(&self, scope: &WorktreeScope, dst: &str) -> Result<Vec<EdgeRecord>, StoreError> {
        let trimmed = dst.trim();
        if trimmed.is_empty() {
            return Ok(Vec::new());
        }
        let (conn, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;

        // File-only targets (e.g. `internal/daemon/queue.go`) match exact `dst` only.
        if is_file_path_only_target(trimmed) {
            let norm_file = normalize_rel_path(trimmed);
            let mut out = Vec::new();
            for cand in [trimmed, norm_file.as_str()] {
                let mut stmt = conn
                    .prepare(
                        "SELECT src, dst, kind, file, line, confidence, meta_json
                         FROM edges WHERE dst = ?1",
                    )
                    .map_err(sql_err)?;
                let rows = stmt
                    .query_map(params![cand], row_to_edge)
                    .map_err(sql_err)?
                    .collect::<Result<Vec<_>, _>>()
                    .map_err(sql_err)?;
                for e in rows {
                    if keep_base_edge_with_overlay(&e, &overlay) {
                        out.push(strip_internal_parser_edge_meta(e));
                    }
                }
            }
            drop(conn);
            for e in overlay.edges_to(&[trimmed, norm_file.as_str()]) {
                if e.dst == trimmed || e.dst == norm_file {
                    out.push(strip_internal_parser_edge_meta(e.clone()));
                }
            }
            for e in &overlay.plugin_edges {
                if e.dst == trimmed || e.dst == norm_file {
                    let mut pe = e.clone();
                    pe.file = normalize_rel_path(&pe.file);
                    pe.confidence = EdgeConfidence::Plugin;
                    out.push(pe);
                }
            }
            dedup_and_sort_edges(&mut out);
            return Ok(out);
        }

        // Decompose `dst` into optional target file, qualified symbol name, exact targets,
        // and trailing short identifier (`dst_name`).
        let (explicit_target_file, target_qual) = match trimmed.split_once("::") {
            Some((left, right)) if is_file_path_only_target(left) && !right.is_empty() => {
                (Some(normalize_rel_path(left)), right)
            }
            _ => (None, trimmed),
        };
        let short_name = trailing_ident_segment(target_qual);

        let mut exact_targets = vec![trimmed.to_string()];
        if target_qual != trimmed && !exact_targets.iter().any(|x| x == target_qual) {
            exact_targets.push(target_qual.to_string());
        }

        // Load symbol definitions sharing `short_name` across base SQLite + live overlay
        // so import-qualified callers (`codes.ExitForCode`, `module::func`, `bill.invoice`)
        // can be resolved accurately to `EdgeConfidence::Ast` while receiver/unresolved
        // trailing-name callers (`s.evaluateAdmitQueue`, `self.svc.charge`) get `EdgeConfidence::Name`.
        let mut all_same_name_defs: Vec<TargetSymDef> = Vec::new();
        if !short_name.is_empty() {
            let mut stmt = conn
                .prepare(
                    "SELECT file, qualified_name, parent_symbol
                     FROM symbols WHERE name = ?1",
                )
                .map_err(sql_err)?;
            let rows = stmt
                .query_map(params![short_name], |r| {
                    Ok(TargetSymDef {
                        file: r.get(0)?,
                        qualified_name: r.get(1)?,
                        parent_symbol: r.get(2)?,
                    })
                })
                .map_err(sql_err)?;
            for def in rows.flatten() {
                if !overlay.shadows_path(&def.file) {
                    all_same_name_defs.push(def);
                }
            }
            let live = overlay.symbols_named(short_name);
            for sym in live.filter(|sym| sym.name == short_name) {
                all_same_name_defs.push(TargetSymDef {
                    file: sym.file.clone(),
                    qualified_name: sym.qualified_name.clone(),
                    parent_symbol: sym.parent_symbol.clone(),
                });
            }
        }

        let target_defs: Vec<TargetSymDef> = all_same_name_defs
            .iter()
            .filter(|d| {
                if let Some(ref tf) = explicit_target_file {
                    if d.file != *tf {
                        return false;
                    }
                }
                if target_qual != short_name && explicit_target_file.is_some() {
                    return d.qualified_name == target_qual;
                }
                if target_qual != short_name {
                    return d.qualified_name == target_qual
                        || import_target_matches_def(
                            target_qual,
                            true,
                            "",
                            d,
                            short_name,
                            &all_same_name_defs,
                        );
                }
                true
            })
            .cloned()
            .collect();
        let effective_target_defs: &[TargetSymDef] = if !target_defs.is_empty() {
            &target_defs
        } else {
            &all_same_name_defs
        };
        let distinct_def_units = count_distinct_def_units(effective_target_defs);
        let ambiguous_unqualified_query = explicit_target_file.is_none() && distinct_def_units > 1;
        let match_ctx = EdgeMatchContext {
            query_dst: trimmed,
            explicit_target_file: explicit_target_file.as_deref(),
            target_qual,
            short_name,
            target_defs: &target_defs,
            effective_target_defs,
            all_same_name_defs: &all_same_name_defs,
            ambiguous_unqualified_query,
        };

        let mut out = Vec::new();

        // 1. Exact `dst` matches (tagged `Ast` when file/import-verified, or `Scip`/`Plugin`).
        for target in &exact_targets {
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
            for mut e in rows {
                if keep_base_edge_with_overlay(&e, &overlay) {
                    if let Some(conf) = classify_exact_edge_match(&e, &match_ctx) {
                        e.confidence = conf;
                        out.push(strip_internal_parser_edge_meta(e));
                    }
                }
            }
        }

        // 2. Indexed `dst_name = short_name` matches across base SQLite.
        if !short_name.is_empty() {
            let mut stmt = conn
                .prepare(
                    "SELECT src, dst, kind, file, line, confidence, meta_json
                     FROM edges WHERE dst_name = ?1",
                )
                .map_err(sql_err)?;
            let rows = stmt
                .query_map(params![short_name], row_to_edge)
                .map_err(sql_err)?
                .collect::<Result<Vec<_>, _>>()
                .map_err(sql_err)?;
            for mut e in rows {
                if !keep_base_edge_with_overlay(&e, &overlay) {
                    continue;
                }
                if exact_targets.contains(&e.dst) {
                    continue;
                }
                if let Some(conf) = classify_dst_name_edge_match(&e, &match_ctx) {
                    e.confidence = conf;
                    out.push(strip_internal_parser_edge_meta(e));
                }
            }
        }
        drop(conn);

        // 3. Live worktree overlay code edges (exact `dst` + `dst_name` matching).
        let mut live_keys: Vec<&str> = exact_targets.iter().map(String::as_str).collect();
        live_keys.push(short_name);
        for raw_e in overlay.edges_to(&live_keys) {
            if exact_targets.contains(&raw_e.dst) {
                let mut e = raw_e.clone();
                if let Some(conf) = classify_exact_edge_match(&e, &match_ctx) {
                    e.confidence = conf;
                    out.push(strip_internal_parser_edge_meta(e));
                }
            } else if !short_name.is_empty() && edge_record_dst_name(raw_e) == short_name {
                let mut e = raw_e.clone();
                if let Some(conf) = classify_dst_name_edge_match(&e, &match_ctx) {
                    e.confidence = conf;
                    out.push(strip_internal_parser_edge_meta(e));
                }
            }
        }

        // 4. Live worktree overlay plugin edges.
        for raw_e in &overlay.plugin_edges {
            if exact_targets.contains(&raw_e.dst)
                || raw_e.dst == trimmed
                || (!short_name.is_empty() && edge_record_dst_name(raw_e) == short_name)
            {
                let mut pe = raw_e.clone();
                pe.file = normalize_rel_path(&pe.file);
                pe.confidence = EdgeConfidence::Plugin;
                out.push(pe);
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
        let (conn, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;

        if overlay.hidden_paths.contains(&norm) {
            return Ok(Vec::new());
        }
        if overlay.modified_paths.contains(&norm) {
            let live = overlay.doc_files.get(&norm);
            return Ok(live.map(|sections| sections.to_vec()).unwrap_or_default());
        }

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
        let (conn, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;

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
            for sec in sections.iter() {
                let body = overlay
                    .doc_bodies
                    .get(path)
                    .and_then(|bodies| bodies.get(&sec.slug))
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
        let (conn, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;

        if let Some(rec) = overlay.ledger_entries.get(id) {
            return Ok(Some(rec.clone()));
        }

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
        let (conn, base_sha) = self.require_ready_base(scope)?;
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
        let slice = match redact_slice(&norm, &content, start_line, end_line) {
            // An empty file is all of itself.
            None if content.is_empty() && start_line == 1 => Some(Default::default()),
            slice => slice,
        };
        let Some((redacted, clamped_end)) = slice else {
            return Err(StoreError::Backend(format!(
                "line range {start_line}..={end_line} out of bounds for {norm} ({} lines)",
                content.lines().count()
            )));
        };
        let clamped_end = clamped_end.max(start_line);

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
        let (conn, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;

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
            if overlay.hidden_paths.contains(path) {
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
        let (conn, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;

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
            if overlay.hidden_paths.contains(path) {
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
            if !overlay.hidden_paths.contains(path) {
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
                .filter(|(p, _)| !overlay.hidden_paths.contains(*p))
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
            if !overlay.hidden_paths.contains(path) && !sections.is_empty() {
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

    fn count_same_name_definitions(
        &self,
        scope: &WorktreeScope,
        short_name: &str,
    ) -> Result<usize, StoreError> {
        let name = trailing_ident_segment(short_name.trim());
        if name.is_empty() {
            return Ok(0);
        }
        let (conn, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;

        let mut seen_ids: HashSet<String> = HashSet::new();
        {
            let mut stmt = conn
                .prepare("SELECT id, file FROM symbols WHERE name = ?1")
                .map_err(sql_err)?;
            let rows = stmt
                .query_map(params![name], |r| {
                    Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?))
                })
                .map_err(sql_err)?;
            for row in rows {
                let (id, file) = row.map_err(sql_err)?;
                if !overlay.shadows_path(&file) {
                    seen_ids.insert(id);
                }
            }
        }
        drop(conn);

        let live = overlay.symbols_named(name).filter(|sym| sym.name == name);
        seen_ids.extend(live.map(|sym| sym.id.clone()));

        Ok(seen_ids.len())
    }

    /// One indexed lookup. A ranked search per caller was most of the cost of `inspect`.
    fn symbols_named(
        &self,
        scope: &WorktreeScope,
        key: &str,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        let (conn, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;
        let mut stmt = conn
            .prepare_cached(
                "SELECT id, name, qualified_name, kind, language, file, start_line, end_line, signature, parent_symbol, is_test, blob_sha
                 FROM symbols
                 WHERE id = ?1 OR qualified_name = ?1 OR name = ?1",
            )
            .map_err(sql_err)?;
        let mut found = stmt
            .query_map(params![key], row_to_symbol)
            .map_err(sql_err)?
            .collect::<Result<Vec<_>, _>>()
            .map_err(sql_err)?;
        found.retain(|sym| !overlay.shadows_path(&sym.file));
        found.extend(overlay.symbols_named(key).cloned());
        found.sort_by(|a, b| (&a.file, a.start_line, &a.id).cmp(&(&b.file, b.start_line, &b.id)));
        Ok(found)
    }

    fn symbols_matching(
        &self,
        scope: &WorktreeScope,
        dir: &str,
        keep: &dyn Fn(&str) -> bool,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        let (conn, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;
        let (from, to) = paths_below(dir);
        // The names of a whole repository are read from their indexes: the table is 100 times as
        // big, and only the rows that match are needed.
        let bounds = [from.as_str(), to.as_str()];
        let scans: &[(&str, &[&str])] = if dir.is_empty() {
            &[
                (
                    "SELECT rowid, name FROM symbols INDEXED BY idx_symbols_name",
                    &[],
                ),
                (
                    "SELECT rowid, qualified_name FROM symbols INDEXED BY idx_symbols_qname",
                    &[],
                ),
            ]
        } else {
            &[(
                "SELECT rowid, name, qualified_name FROM symbols WHERE file >= ?1 AND file < ?2",
                &bounds,
            )]
        };
        let mut matching: BTreeSet<i64> = BTreeSet::new();
        let mut seen = 0usize;
        for (scan, bounds) in scans {
            let mut stmt = conn.prepare_cached(scan).map_err(sql_err)?;
            let columns = stmt.column_count();
            let mut rows = stmt
                .query(rusqlite::params_from_iter(*bounds))
                .map_err(sql_err)?;
            while let Some(row) = rows.next().map_err(sql_err)? {
                seen += 1;
                if seen.is_multiple_of(256) {
                    crate::check_deadline()?;
                }
                let is_match = |i| row.get_ref(i).is_ok_and(|v| v.as_str().is_ok_and(keep));
                if (1..columns).any(is_match) {
                    matching.insert(row.get(0).map_err(sql_err)?);
                }
            }
        }
        let mut stmt = conn
            .prepare_cached(
                "SELECT id, name, qualified_name, kind, language, file, start_line, end_line, signature, parent_symbol, is_test, blob_sha
                 FROM symbols WHERE rowid = ?1",
            )
            .map_err(sql_err)?;
        let mut found = Vec::with_capacity(matching.len());
        for (i, rowid) in matching.into_iter().enumerate() {
            if i.is_multiple_of(256) {
                crate::check_deadline()?;
            }
            found.push(stmt.query_row([rowid], row_to_symbol).map_err(sql_err)?);
        }
        found.retain(|sym| !overlay.shadows_path(&sym.file));
        let live = overlay
            .code_files
            .iter()
            .filter(|(path, _)| (from.as_str()..to.as_str()).contains(&path.as_str()));
        found.extend(
            live.flat_map(|(_, pf)| &pf.symbols)
                .filter(|sym| keep(&sym.name) || keep(&sym.qualified_name))
                .cloned(),
        );
        Ok(found)
    }

    fn files_under(&self, scope: &WorktreeScope, dir: &str) -> Result<Vec<String>, StoreError> {
        let (conn, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;
        let (from, to) = paths_below(dir);
        let mut stmt = conn
            .prepare_cached("SELECT path FROM files WHERE path >= ?1 AND path < ?2")
            .map_err(sql_err)?;
        let mut paths = stmt
            .query_map(params![from, to], |row| row.get::<_, String>(0))
            .map_err(sql_err)?
            .collect::<Result<Vec<_>, _>>()
            .map_err(sql_err)?;
        paths.retain(|path| !overlay.shadows_path(path));
        let (cfg, _) = try_load_aira_config(Path::new(&scope.worktree_dir))?;
        let registry = ParserRegistry::from_config(&cfg.intel.clone().unwrap_or_default())?;
        let live = overlay.modified_paths.iter().filter(|path| {
            (from.as_str()..to.as_str()).contains(&path.as_str())
                && should_index_path(path, &registry, &cfg)
        });
        paths.extend(live.cloned());
        paths.sort();
        Ok(paths)
    }

    fn is_indexed_file(&self, scope: &WorktreeScope, path: &str) -> Result<bool, StoreError> {
        let (conn, base_sha) = self.require_ready_base(scope)?;
        let overlay = self.load_overlay_for_query(scope, &base_sha)?;
        if overlay.shadows_path(path) {
            return Ok(!overlay.hidden_paths.contains(path));
        }
        conn.prepare_cached("SELECT 1 FROM files WHERE path = ?1")
            .and_then(|mut stmt| stmt.exists(params![path]))
            .map_err(sql_err)
    }
}

impl SqliteIndexStore {
    /// Model-filtered, metadata-enriched cosine vector search.
    ///
    /// Joins stable `item_id` keys (`doc:<path>:<slug>`, `ledger:<id>`, `sym:<id>`)
    /// back to `doc_sections` / `ledger_entries` / `symbols` + live worktree overlay
    /// so returned hits carry real `start_line..end_line`, heading/title, snippet,
    /// and canonical RRF fusion keys, while excluding rows deleted/superseded in the
    /// live worktree overlay or belonging to another embedding model.
    pub fn search_embeddings_with_model(
        &self,
        scope: &WorktreeScope,
        query_vec: &[f32],
        kind: Option<&str>,
        model_filter: Option<&str>,
        limit: usize,
    ) -> Result<Vec<EmbeddingMatch>, StoreError> {
        if query_vec.is_empty() || limit == 0 {
            return Ok(Vec::new());
        }
        let cache = self.load_embedding_matrix_cache(scope)?;
        if cache.rows.is_empty() {
            return Ok(Vec::new());
        }

        let explicit_model = model_filter
            .map(str::trim)
            .filter(|s| !s.is_empty() && !s.eq_ignore_ascii_case("default"));
        let resolved_active_model: Option<String> = match explicit_model {
            Some(m) => Some(m.to_string()),
            None => self.resolve_active_embed_model(scope, &cache),
        };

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
            // Never return legacy commit file-list embeddings (`commit:<sha>`).
            if row.kind == "commit" || row.key.starts_with("commit:") {
                continue;
            }
            if let Some(k) = kind {
                if row.kind != k {
                    continue;
                }
            }
            if let Some(ref target_model) = resolved_active_model {
                if row.model != *target_model {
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

        let conn = self.reader_connection_for_scope(scope)?;
        let base_state = read_base_index_state(&conn).unwrap_or_default();
        let overlay = if base_state.status == IndexStatus::Ready
            && base_state.complete
            && Path::new(&scope.worktree_dir).exists()
        {
            base_state
                .base_sha
                .as_deref()
                .and_then(|sha| self.load_overlay_for_query(scope, sha).ok())
        } else {
            None
        };

        let mut results = Vec::with_capacity(limit.min(scored_indices.len()));
        for (score, idx) in scored_indices {
            if results.len() >= limit {
                break;
            }
            let row = &cache.rows[idx];
            if let Some(hit) = enrich_embedding_hit(&conn, overlay.as_deref(), row, score)? {
                results.push(hit);
            }
        }
        Ok(results)
    }

    fn resolve_active_embed_model(
        &self,
        scope: &WorktreeScope,
        cache: &EmbeddingMatrixCache,
    ) -> Option<String> {
        let env_val = std::env::var(intel_proto::ENV_AIRA_INTEL_EMBED_MODEL).ok();
        let _ = cache.rows.first().map(|r| r.updated_at);
        resolve_embed_model_from_sources(
            env_val.as_deref(),
            Path::new(&scope.worktree_dir),
            cache.latest_model.as_deref(),
        )
    }
}

fn resolve_embed_model_from_sources(
    env_override: Option<&str>,
    worktree_dir: &Path,
    latest_cached_model: Option<&str>,
) -> Option<String> {
    if let Some(trimmed) = env_override
        .map(str::trim)
        .filter(|s| !s.is_empty() && !s.eq_ignore_ascii_case("default"))
    {
        return Some(trimmed.to_string());
    }
    if worktree_dir.exists() {
        let cfg_path = worktree_dir.join(".aira").join("config");
        if let Ok(bytes) = fs::read(&cfg_path) {
            if let Ok(raw) = serde_json::from_slice::<serde_json::Value>(&bytes) {
                if let Some(cfg_model) = raw
                    .get("intel")
                    .and_then(|i| i.get("gpu"))
                    .and_then(|g| g.get("embed_model"))
                    .and_then(|v| v.as_str())
                    .map(str::trim)
                    .filter(|s| !s.is_empty() && !s.eq_ignore_ascii_case("default"))
                {
                    return Some(cfg_model.to_string());
                }
            }
        }
    }
    latest_cached_model.map(ToString::to_string)
}

impl EmbeddingStore for SqliteIndexStore {
    fn upsert_embedding(
        &self,
        scope: &WorktreeScope,
        record: &EmbeddingRecord,
    ) -> Result<(), StoreError> {
        let conn_arc = self.writer_connection_for_scope(scope)?;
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
        let conn = self.reader_connection_for_scope(scope)?;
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
        self.search_embeddings_with_model(scope, query_vec, kind, None, limit)
    }

    fn search_embeddings_for_model(
        &self,
        scope: &WorktreeScope,
        query_vec: &[f32],
        kind: Option<&str>,
        model_filter: Option<&str>,
        limit: usize,
    ) -> Result<Vec<EmbeddingMatch>, StoreError> {
        self.search_embeddings_with_model(scope, query_vec, kind, model_filter, limit)
    }

    fn delete_embeddings_for_path(
        &self,
        scope: &WorktreeScope,
        path: &str,
    ) -> Result<usize, StoreError> {
        let conn_arc = self.writer_connection_for_scope(scope)?;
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
        let conn = self.reader_connection_for_scope(scope)?;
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
        let conn_arc = self.writer_connection_for_scope(scope)?;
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
        let conn_arc = self.writer_connection_for_scope(scope)?;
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
        let conn_arc = self.writer_connection_for_scope(scope)?;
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

/// Writes `status` unless the database holds a complete index. The check and the write share a
/// transaction: another process may have finished a build since this one last looked.
fn mark_index_unless_ready(
    conn: &Connection,
    status: IndexStatus,
    repo_common_dir: &str,
) -> Result<(), StoreError> {
    let is_ready = |state: &IndexState| state.complete && state.base_sha.is_some();
    if is_ready(&read_base_index_state(conn)?) {
        return Ok(());
    }
    let tx = Transaction::new_unchecked(conn, TransactionBehavior::Immediate).map_err(sql_err)?;
    let now = read_base_index_state(&tx)?;
    if !is_ready(&now) {
        write_meta_status(&tx, now.base_sha.as_deref(), status, false, repo_common_dir)?;
    }
    tx.commit().map_err(sql_err)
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

fn write_meta_last_sync_error(conn: &Connection, err_msg: Option<&str>) -> Result<(), StoreError> {
    match err_msg.map(str::trim).filter(|s| !s.is_empty()) {
        Some(msg) => {
            conn.execute(
                "INSERT OR REPLACE INTO meta (key, value) VALUES ('last_sync_error', ?1)",
                params![msg],
            )
            .map_err(sql_err)?;
        }
        None => {
            conn.execute("DELETE FROM meta WHERE key = 'last_sync_error'", [])
                .map_err(sql_err)?;
        }
    }
    Ok(())
}

fn read_base_index_state(conn: &Connection) -> Result<IndexState, StoreError> {
    let status_str = read_meta(conn, "status")?;
    let complete = read_meta(conn, "complete")?.as_deref() == Some("1");
    let base_sha = read_meta(conn, "base_sha")?;
    let last_sync_error = read_meta(conn, "last_sync_error")?.filter(|s| !s.trim().is_empty());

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
        syncing: false,
        last_sync_error,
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
        .prepare("DELETE FROM edges WHERE file = ?1 AND confidence != 'plugin'")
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
            sym.kind.as_str(),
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

fn redact_and_clamp(path: &str, raw: &str, max_bytes: usize) -> String {
    let redacted = redact_as(raw, TextKind::from_path(path)).text;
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
    let dst_name = compute_edge_dst_name(&edge.dst, meta_json.as_deref());
    tx.execute(
        "INSERT INTO edges (src, dst, dst_name, kind, file, line, confidence, meta_json)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8)",
        params![
            edge.src,
            edge.dst,
            dst_name,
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
        doc: None,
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

#[derive(Debug, Clone)]
struct TargetSymDef {
    file: String,
    qualified_name: String,
    parent_symbol: Option<String>,
}

fn resolve_base_checkout_dir<'a>(
    common_dir: &'a Path,
    fallback_wt: &'a Path,
    base_sha: &str,
) -> &'a Path {
    if common_dir.file_name().and_then(|s| s.to_str()) == Some(".git") {
        if let Some(parent) = common_dir.parent() {
            if parent.is_dir() && git::head_sha(parent).ok().as_deref() == Some(base_sha) {
                return parent;
            }
        }
    }
    fallback_wt
}

/// The bounds of the paths below the directory `dir`; of all paths if it is empty.
fn paths_below(dir: &str) -> (String, String) {
    let dir = dir.trim_matches('/');
    if dir.is_empty() {
        return (String::new(), char::MAX.to_string());
    }
    // `0` is the character after `/`.
    (format!("{dir}/"), format!("{dir}0"))
}

fn keep_base_edge_with_overlay(e: &EdgeRecord, overlay: &OverlaySnapshot) -> bool {
    if overlay.hidden_paths.contains(&e.file) {
        return false;
    }
    if e.confidence == EdgeConfidence::Plugin && overlay.plugin_error.is_some() {
        return true;
    }
    !overlay.shadows_path(&e.file)
}

fn strip_internal_parser_edge_meta(mut e: EdgeRecord) -> EdgeRecord {
    if matches!(e.confidence, EdgeConfidence::Ast | EdgeConfidence::Name) {
        let only_internal = e
            .meta
            .as_ref()
            .and_then(|v| v.as_object())
            .is_some_and(|obj| {
                !obj.is_empty()
                    && obj.keys().all(|k| {
                        matches!(
                            k.as_str(),
                            "import_target" | "qualifier" | "imported_symbol" | "alias"
                        )
                    })
            });
        if only_internal {
            e.meta = None;
        }
    }
    e
}

fn is_file_path_only_target(raw: &str) -> bool {
    let trimmed = raw.trim();
    if trimmed.is_empty() || trimmed.contains("::") {
        return false;
    }
    if trimmed.contains('/') || trimmed.contains('\\') {
        return true;
    }
    let lower = trimmed.to_ascii_lowercase();
    const KNOWN_EXTS: &[&str] = &[
        ".py",
        ".pyi",
        ".rs",
        ".go",
        ".js",
        ".jsx",
        ".ts",
        ".tsx",
        ".mts",
        ".cts",
        ".mjs",
        ".cjs",
        ".c",
        ".h",
        ".cc",
        ".cpp",
        ".hpp",
        ".md",
        ".markdown",
        ".toml",
        ".json",
        ".jsonl",
        ".yaml",
        ".yml",
        ".sh",
        ".txt",
    ];
    KNOWN_EXTS.iter().any(|ext| lower.ends_with(ext))
}

pub(crate) fn edge_record_dst_name(e: &EdgeRecord) -> String {
    if let Some(ref meta) = e.meta {
        if meta.get("imported_symbol").and_then(|v| v.as_bool()) == Some(true) {
            if let Some(imp) = meta.get("import_target").and_then(|v| v.as_str()) {
                let seg = trailing_ident_segment(imp);
                if !seg.is_empty() {
                    return seg.to_string();
                }
            }
        }
    }
    trailing_ident_segment(&e.dst).to_string()
}

fn extract_import_resolution(e: &EdgeRecord) -> Option<(String, bool)> {
    if e.kind == edge_kind::IMPORTS && !is_file_path_only_target(&e.dst) {
        return Some((e.dst.clone(), true));
    }
    if let Some(ref meta) = e.meta {
        if let Some(imp) = meta.get("import_target").and_then(|v| v.as_str()) {
            if !imp.is_empty() {
                let imported_sym = meta
                    .get("imported_symbol")
                    .and_then(|v| v.as_bool())
                    .unwrap_or(false);
                return Some((imp.to_string(), imported_sym));
            }
        }
    }
    if !e.dst.contains('.') {
        if let Some((qual, _)) = e.dst.rsplit_once("::") {
            if qual.starts_with("crate::")
                || qual == "crate"
                || qual.starts_with("super::")
                || qual == "super"
                || qual.starts_with("self::")
                || qual == "self"
            {
                return Some((qual.to_string(), false));
            }
        }
    }
    None
}

fn parent_dir_str(path: &str) -> &str {
    match path.rsplit_once('/') {
        Some((dir, _)) => dir,
        None => "",
    }
}

struct EdgeMatchContext<'a> {
    query_dst: &'a str,
    explicit_target_file: Option<&'a str>,
    target_qual: &'a str,
    short_name: &'a str,
    target_defs: &'a [TargetSymDef],
    effective_target_defs: &'a [TargetSymDef],
    all_same_name_defs: &'a [TargetSymDef],
    ambiguous_unqualified_query: bool,
}

fn def_unit_key(d: &TargetSymDef) -> (&'static str, &str, &str) {
    if d.file.ends_with(".go") {
        ("go", parent_dir_str(&d.file), d.qualified_name.as_str())
    } else {
        ("file", d.file.as_str(), d.qualified_name.as_str())
    }
}

fn count_distinct_def_units(defs: &[TargetSymDef]) -> usize {
    defs.iter().map(def_unit_key).collect::<HashSet<_>>().len()
}

fn code_language_family(path: &str) -> Option<&'static str> {
    let lower = path.to_ascii_lowercase();
    if lower.ends_with(".go") {
        Some("go")
    } else if lower.ends_with(".rs") {
        Some("rust")
    } else if lower.ends_with(".py") || lower.ends_with(".pyi") {
        Some("python")
    } else if lower.ends_with(".js")
        || lower.ends_with(".jsx")
        || lower.ends_with(".mjs")
        || lower.ends_with(".cjs")
        || lower.ends_with(".ts")
        || lower.ends_with(".tsx")
        || lower.ends_with(".mts")
        || lower.ends_with(".cts")
    {
        Some("js_ts")
    } else if lower.ends_with(".c")
        || lower.ends_with(".h")
        || lower.ends_with(".cc")
        || lower.ends_with(".cpp")
        || lower.ends_with(".cxx")
        || lower.ends_with(".hpp")
        || lower.ends_with(".hh")
    {
        Some("c_cpp")
    } else {
        None
    }
}

fn edge_shares_target_language(e: &EdgeRecord, ctx: &EdgeMatchContext<'_>) -> bool {
    if matches!(e.confidence, EdgeConfidence::Scip | EdgeConfidence::Plugin)
        || e.kind == edge_kind::COVERS
        || e.kind == edge_kind::VERIFIES
    {
        return true;
    }
    let Some(caller_lang) = code_language_family(&e.file) else {
        return true;
    };
    if let Some(tf) = ctx.explicit_target_file {
        if let Some(target_lang) = code_language_family(tf) {
            return caller_lang == target_lang;
        }
    }
    if !ctx.effective_target_defs.is_empty() {
        return ctx
            .effective_target_defs
            .iter()
            .any(|d| match code_language_family(&d.file) {
                Some(def_lang) => def_lang == caller_lang,
                None => true,
            });
    }
    true
}

fn is_unqualified_go_call_to_only_methods(e: &EdgeRecord, ctx: &EdgeMatchContext<'_>) -> bool {
    e.file.ends_with(".go")
        && e.kind == edge_kind::CALLS
        && !e.dst.contains('.')
        && !ctx.effective_target_defs.is_empty()
        && ctx.effective_target_defs.iter().all(|d| {
            d.file.ends_with(".go")
                && d.parent_symbol
                    .as_deref()
                    .is_some_and(|p| !p.trim().is_empty())
        })
}

fn is_import_disproved_for_target_defs(
    e: &EdgeRecord,
    imp_target: &str,
    imported_sym: bool,
    ctx: &EdgeMatchContext<'_>,
) -> bool {
    let Some(caller_lang) = code_language_family(&e.file) else {
        return false;
    };

    match caller_lang {
        "go" => {
            // Go has no re-exports: an import-resolved call whose package does not match any
            // target definition (e.g. `errors.New`, `time.Now`, `pkgB.New`) can NEVER reach
            // `effective_target_defs`, except:
            //   (a) a root-directory Go package when `imp_target` is a domain module path, or
            //   (b) a receiver method (`Store.Close`) in that imported package directory called
            //       through a local variable whose name shadows the package alias (`store.Close()`).
            let mut raw_imp = imp_target.trim().trim_matches('/');
            if imported_sym {
                if let Some(stripped) = raw_imp.strip_suffix(&format!(".{}", ctx.short_name)) {
                    raw_imp = stripped;
                }
            }
            let clean_imp = strip_go_major_version_suffix(raw_imp);
            let plausible = ctx.effective_target_defs.iter().any(|d| {
                if !d.file.ends_with(".go") {
                    return false;
                }
                let dir = parent_dir_str(&d.file);
                let has_parent = d
                    .parent_symbol
                    .as_deref()
                    .is_some_and(|p| !p.trim().is_empty());
                if dir.is_empty() && !has_parent && imp_target.contains('.') {
                    return true;
                }
                has_parent && go_import_matches_dir(clean_imp, dir)
            });
            !plausible
        }
        "rust" => {
            // Only Rust standard-library roots are provably unreachable for repository symbols;
            // non-matching crate/module paths may reach definitions via `pub use` re-exports
            // (including associated calls on re-exported types like `SqliteIndexStore::with_cache_dir`).
            let head = imp_target.trim().split("::").next().unwrap_or("");
            matches!(head, "std" | "core" | "alloc" | "proc_macro")
        }
        // Python and JS/TS allow arbitrary module/package re-exports, barrels, and workspace
        // package aliases (`@org/shared`), so keep the `Name` fallback unless `all_same_name_defs`
        // already proved the import resolves to a different repository definition.
        _ => false,
    }
}

fn classify_import_resolved_edge(
    e: &EdgeRecord,
    imp_target: &str,
    imported_sym: bool,
    ctx: &EdgeMatchContext<'_>,
) -> Option<EdgeConfidence> {
    if !ctx.effective_target_defs.is_empty() {
        let matching_units: HashSet<(&'static str, &str, &str)> = ctx
            .effective_target_defs
            .iter()
            .filter(|d| {
                import_target_matches_def(
                    imp_target,
                    imported_sym,
                    &e.file,
                    d,
                    ctx.short_name,
                    ctx.all_same_name_defs,
                )
            })
            .map(def_unit_key)
            .collect();
        if !matching_units.is_empty() {
            if ctx.ambiguous_unqualified_query {
                // Un-file-qualified queries covering multiple distinct definitions (`"New"`,
                // `"Server.Close"`) must NOT upgrade to `Ast` unless `target_qual` carried a
                // package/module qualifier (`"pkgB.New"`) that uniquely resolves to 1 unit.
                if ctx.target_defs.is_empty()
                    && ctx.target_qual != ctx.short_name
                    && import_target_matches_qual(imp_target, ctx.target_qual, ctx.short_name)
                    && matching_units.len() == 1
                {
                    return Some(EdgeConfidence::Ast);
                }
                return Some(EdgeConfidence::Name);
            }
            return Some(EdgeConfidence::Ast);
        }
        if ctx.all_same_name_defs.iter().any(|d| {
            import_target_matches_def(
                imp_target,
                imported_sym,
                &e.file,
                d,
                ctx.short_name,
                ctx.all_same_name_defs,
            )
        }) {
            return None;
        }
        if is_import_disproved_for_target_defs(e, imp_target, imported_sym, ctx) {
            return None;
        }
        return Some(EdgeConfidence::Name);
    }

    if ctx.target_qual != ctx.short_name {
        if import_target_matches_qual(imp_target, ctx.target_qual, ctx.short_name) {
            return Some(EdgeConfidence::Ast);
        }
        if e.file.ends_with(".go") {
            return None;
        }
    }
    Some(EdgeConfidence::Name)
}

/// How sure it is that each of `uses` is a use of `target`, judged as [`IndexStore::edges_to`]
/// judges the edges of the index: `None` for another symbol of the same name, `Name` if nothing
/// but the name says so. `same_name` are the definitions of the name. covers: AIRA-433
pub fn resolve_uses<'a>(
    target: &SymbolRecord,
    same_name: &[SymbolRecord],
    uses: impl Iterator<Item = &'a EdgeRecord>,
) -> Vec<Option<EdgeConfidence>> {
    let definition = |sym: &SymbolRecord| {
        let own = sym.qualified_name.strip_prefix(sym.file.as_str());
        let own = own.and_then(|name| name.strip_prefix("::"));
        TargetSymDef {
            file: sym.file.clone(),
            qualified_name: own.unwrap_or(&sym.qualified_name).to_string(),
            parent_symbol: sym.parent_symbol.clone(),
        }
    };
    let all: Vec<TargetSymDef> = same_name.iter().map(definition).collect();
    let own = [definition(target)];
    let ctx = EdgeMatchContext {
        query_dst: &target.id,
        explicit_target_file: Some(&target.file),
        target_qual: &own[0].qualified_name,
        short_name: &target.name,
        target_defs: &own,
        effective_target_defs: &own,
        all_same_name_defs: &all,
        ambiguous_unqualified_query: false,
    };
    uses.map(
        |edge| match edge.dst == target.id || edge.dst == own[0].qualified_name {
            true => classify_exact_edge_match(edge, &ctx),
            false => classify_dst_name_edge_match(edge, &ctx),
        },
    )
    .collect()
}

fn classify_exact_edge_match(e: &EdgeRecord, ctx: &EdgeMatchContext<'_>) -> Option<EdgeConfidence> {
    if matches!(e.confidence, EdgeConfidence::Scip | EdgeConfidence::Plugin) {
        return Some(e.confidence);
    }
    if !edge_shares_target_language(e, ctx) {
        return None;
    }
    if is_unqualified_go_call_to_only_methods(e, ctx) {
        return None;
    }
    // Literal `file::symbol` edge destinations explicitly name the target file.
    if ctx.explicit_target_file.is_some() && e.dst == ctx.query_dst {
        return Some(EdgeConfidence::Ast);
    }
    if let Some((imp_target, imported_sym)) = extract_import_resolution(e) {
        return classify_import_resolved_edge(e, &imp_target, imported_sym, ctx);
    }
    // Non-symbol edge targets (e.g. ledger citation `VR-207`) have zero symbol definitions.
    if ctx.effective_target_defs.is_empty() {
        return if e.dst == ctx.query_dst {
            Some(EdgeConfidence::Ast)
        } else {
            Some(EdgeConfidence::Name)
        };
    }
    if ctx.ambiguous_unqualified_query {
        return Some(EdgeConfidence::Name);
    }

    // `distinct_def_units == 1`: verify same-file or same-Go-package direct resolution.
    if ctx.effective_target_defs.iter().any(|d| {
        d.file == e.file
            && (e.dst == d.qualified_name || (e.dst == ctx.short_name && d.parent_symbol.is_none()))
    }) {
        return Some(EdgeConfidence::Ast);
    }
    if ctx.effective_target_defs.iter().any(|d| d.file == e.file) {
        return Some(EdgeConfidence::Name);
    }

    if e.file.ends_with(".go")
        && ctx
            .effective_target_defs
            .iter()
            .any(|d| d.file.ends_with(".go"))
    {
        let caller_pkg = parent_dir_str(&e.file);
        if ctx.effective_target_defs.iter().any(|d| {
            d.file.ends_with(".go")
                && parent_dir_str(&d.file) == caller_pkg
                && d.parent_symbol.is_none()
                && (e.dst == ctx.short_name || e.dst == d.qualified_name)
        }) {
            return Some(EdgeConfidence::Ast);
        }
        if e.dst == ctx.short_name
            && ctx.all_same_name_defs.iter().any(|d| {
                d.file.ends_with(".go")
                    && d.parent_symbol.is_none()
                    && parent_dir_str(&d.file) == caller_pkg
            })
        {
            return None;
        }
        return Some(EdgeConfidence::Name);
    }

    // Non-Go cross-file call with NO import binding: exclude if the caller file defines its
    // own top-level symbol of the same name when an explicit target file was requested;
    // otherwise tag as `EdgeConfidence::Name` (never `Ast` without import proof).
    if ctx.explicit_target_file.is_some()
        && e.dst == ctx.short_name
        && ctx
            .all_same_name_defs
            .iter()
            .any(|d| d.file == e.file && d.parent_symbol.is_none())
    {
        return None;
    }
    Some(EdgeConfidence::Name)
}

fn classify_dst_name_edge_match(
    e: &EdgeRecord,
    ctx: &EdgeMatchContext<'_>,
) -> Option<EdgeConfidence> {
    if e.kind == edge_kind::IMPORTS && is_file_path_only_target(&e.dst) {
        return None;
    }
    if matches!(e.confidence, EdgeConfidence::Scip | EdgeConfidence::Plugin) {
        return Some(e.confidence);
    }
    if !edge_shares_target_language(e, ctx) {
        return None;
    }
    if is_unqualified_go_call_to_only_methods(e, ctx) {
        return None;
    }
    if let Some((imp_target, imported_sym)) = extract_import_resolution(e) {
        return classify_import_resolved_edge(e, &imp_target, imported_sym, ctx);
    }
    Some(EdgeConfidence::Name)
}

fn import_target_matches_qual(imp_target: &str, target_qual: &str, short_name: &str) -> bool {
    let clean_imp = imp_target
        .trim()
        .trim_end_matches(&format!("::{short_name}"))
        .trim_end_matches(&format!(".{short_name}"));
    let clean_qual = target_qual
        .trim()
        .trim_end_matches(&format!("::{short_name}"))
        .trim_end_matches(&format!(".{short_name}"));
    if clean_imp.is_empty() || clean_qual.is_empty() {
        return false;
    }
    let imp_norm = clean_imp.replace("::", "/").replace('.', "/");
    let qual_norm = clean_qual.replace("::", "/").replace('.', "/");
    imp_norm == qual_norm || imp_norm.ends_with(&format!("/{qual_norm}"))
}

fn strip_go_major_version_suffix(path: &str) -> &str {
    if let Some((prefix, last)) = path.rsplit_once('/') {
        if last.len() >= 2
            && last.starts_with('v')
            && last[1..].chars().all(|c| c.is_ascii_digit())
            && !prefix.is_empty()
        {
            return prefix;
        }
    }
    path
}

fn resolve_relative_module_path(caller_dir: &str, rel_mod: &str) -> String {
    let mut stack: Vec<&str> = if caller_dir.is_empty() {
        Vec::new()
    } else {
        caller_dir.split('/').filter(|s| !s.is_empty()).collect()
    };
    for part in rel_mod.split('/') {
        match part {
            "" | "." => {}
            ".." => {
                let _ = stack.pop();
            }
            seg => stack.push(seg),
        }
    }
    stack.join("/")
}

fn go_import_matches_dir(clean_imp: &str, dir: &str) -> bool {
    !dir.is_empty() && (clean_imp == dir || clean_imp.ends_with(&format!("/{dir}")))
}

fn rust_crate_root_and_ident(path: &str) -> (&str, Option<String>) {
    for marker in ["/src/", "/tests/", "/benches/", "/examples/"] {
        if let Some((prefix, _)) = path.rsplit_once(marker) {
            let ident = prefix
                .rsplit('/')
                .next()
                .filter(|s| !s.is_empty())
                .map(|s| s.replace('-', "_"));
            return (prefix, ident);
        }
    }
    for root_marker in ["src/", "tests/", "benches/", "examples/"] {
        if path.starts_with(root_marker) {
            return ("", None);
        }
    }
    let dir = parent_dir_str(path);
    let ident = dir
        .rsplit('/')
        .next()
        .filter(|s| !s.is_empty())
        .map(|s| s.replace('-', "_"));
    (dir, ident)
}

fn import_target_matches_def(
    imp_target: &str,
    imported_sym: bool,
    caller_file: &str,
    def: &TargetSymDef,
    short_name: &str,
    all_same_name_defs: &[TargetSymDef],
) -> bool {
    let target_file = def.file.as_str();
    let parent = def
        .parent_symbol
        .as_deref()
        .filter(|p| !p.trim().is_empty());

    // 1. Go packages (`import "github.com/org/repo/internal/codes"` -> `internal/codes/*.go`)
    if target_file.ends_with(".go") {
        if parent.is_some() {
            // Go package qualifier cannot directly address a struct receiver method.
            return false;
        }
        let target_dir = parent_dir_str(target_file);
        let mut raw_imp = imp_target.trim().trim_matches('/');
        if imported_sym {
            if let Some(stripped) = raw_imp.strip_suffix(&format!(".{short_name}")) {
                raw_imp = stripped;
            }
        }
        let clean_imp = strip_go_major_version_suffix(raw_imp);
        if !go_import_matches_dir(clean_imp, target_dir) {
            return false;
        }
        // Prefer the longest matching `target_dir` suffix so `.../internal/codes`
        // does not falsely match top-level `codes/codes.go` when both exist.
        let has_longer_match = all_same_name_defs.iter().any(|other| {
            if !other.file.ends_with(".go") {
                return false;
            }
            if other
                .parent_symbol
                .as_deref()
                .is_some_and(|p| !p.trim().is_empty())
            {
                return false;
            }
            let other_dir = parent_dir_str(&other.file);
            other_dir.len() > target_dir.len() && go_import_matches_dir(clean_imp, other_dir)
        });
        return !has_longer_match;
    }

    // 2. Rust modules (`use crate::foo::bar`, `mod module;`, `use crate_a::util::parse`)
    if target_file.ends_with(".rs") {
        let (target_crate_root, target_crate_ident) = rust_crate_root_and_ident(target_file);
        let (caller_crate_root, _) = if caller_file.is_empty() {
            (target_crate_root, None)
        } else {
            rust_crate_root_and_ident(caller_file)
        };

        let mut mod_file = match target_file.rsplit_once("/src/") {
            Some((_, after_src)) => after_src,
            None => target_file.strip_prefix("src/").unwrap_or(target_file),
        };
        mod_file = mod_file.strip_suffix(".rs").unwrap_or(mod_file);
        mod_file = mod_file.strip_suffix("/mod").unwrap_or(mod_file);
        if mod_file == "lib" || mod_file == "main" {
            mod_file = "";
        }

        let mut imp = imp_target.trim();
        if imported_sym {
            if let Some(stripped) = imp.strip_suffix(&format!("::{short_name}")) {
                imp = stripped;
            } else if imp == short_name {
                imp = "";
            }
        }
        if let Some(p) = parent {
            if let Some(stripped) = imp.strip_suffix(&format!("::{p}")) {
                imp = stripped;
            } else if imp == p {
                return caller_file == target_file
                    || (caller_crate_root == target_crate_root && mod_file.is_empty());
            } else {
                return false;
            }
        }

        let is_explicit_crate_local = imp.is_empty()
            || matches!(imp, "crate" | "super" | "self")
            || imp.starts_with("crate::")
            || imp.starts_with("super::")
            || imp.starts_with("self::");

        if !caller_file.is_empty() && caller_crate_root != target_crate_root {
            if is_explicit_crate_local {
                return false;
            }
            let Some(ref crate_ident) = target_crate_ident else {
                return false;
            };
            if imp == crate_ident {
                imp = "";
            } else if let Some(after_crate) = imp.strip_prefix(&format!("{crate_ident}::")) {
                imp = after_crate;
            } else {
                return false;
            }
        } else if let Some(ref crate_ident) = target_crate_ident {
            if imp == crate_ident {
                imp = "";
            } else if let Some(after_crate) = imp.strip_prefix(&format!("{crate_ident}::")) {
                imp = after_crate;
            }
        }

        let mut imp_norm = imp.replace("::", "/");
        for prefix in ["crate/", "super/", "self/"] {
            while let Some(rest) = imp_norm.strip_prefix(prefix) {
                imp_norm = rest.to_string();
            }
        }
        if matches!(imp_norm.as_str(), "crate" | "super" | "self" | "") {
            return mod_file.is_empty();
        }
        if mod_file.is_empty() {
            return false;
        }
        return imp_norm == mod_file
            || imp_norm.ends_with(&format!("/{mod_file}"))
            || (!imp_norm.contains('/') && mod_file.ends_with(&format!("/{imp_norm}")));
    }

    // 3. Python modules (`import services.billing as bill`, `from pkg.core import helper as h`)
    if target_file.ends_with(".py") || target_file.ends_with(".pyi") {
        let mut mod_file = target_file
            .strip_suffix(".pyi")
            .or_else(|| target_file.strip_suffix(".py"))
            .unwrap_or(target_file);
        mod_file = mod_file.strip_suffix("/__init__").unwrap_or(mod_file);

        let mut imp = imp_target.trim();
        if imported_sym {
            if let Some(stripped) = imp.strip_suffix(&format!(".{short_name}")) {
                imp = stripped;
            }
        }
        if let Some(p) = parent {
            if let Some(stripped) = imp.strip_suffix(&format!(".{p}")) {
                imp = stripped;
            } else if imp == p {
                return caller_file == target_file;
            } else {
                return false;
            }
        }

        let imp_norm = if imp.starts_with('.') {
            let dots = imp.chars().take_while(|&c| c == '.').count();
            let rest = imp[dots..].replace('.', "/");
            let mut base_dir = parent_dir_str(caller_file).to_string();
            for _ in 1..dots {
                base_dir = parent_dir_str(&base_dir).to_string();
            }
            if rest.is_empty() {
                base_dir
            } else if base_dir.is_empty() {
                rest
            } else {
                format!("{base_dir}/{rest}")
            }
        } else {
            imp.replace('.', "/")
        };

        if imp_norm.is_empty() {
            return false;
        }
        return imp_norm == mod_file || mod_file.ends_with(&format!("/{imp_norm}"));
    }

    // 4. JavaScript / TypeScript (`import * as api from "./api"`, `import { H } from "./helper.js"`)
    const JS_TS_EXTS: &[&str] = &[".tsx", ".ts", ".mts", ".cts", ".jsx", ".js", ".mjs", ".cjs"];
    let mut mod_file = target_file;
    for ext in JS_TS_EXTS {
        if let Some(s) = mod_file.strip_suffix(ext) {
            mod_file = s;
            break;
        }
    }
    mod_file = mod_file.strip_suffix("/index").unwrap_or(mod_file);

    let (raw_mod, imported_orig) = match imp_target.split_once("::") {
        Some((m, orig)) => (m.trim(), Some(orig.trim())),
        None => (imp_target.trim(), None),
    };
    if let Some(p) = parent {
        if imported_orig != Some(p) {
            return false;
        }
    } else if imported_sym {
        if let Some(orig) = imported_orig {
            if orig != short_name {
                return false;
            }
        }
    }

    let raw_resolved = if raw_mod.starts_with("./") || raw_mod.starts_with("../") {
        resolve_relative_module_path(parent_dir_str(caller_file), raw_mod)
    } else {
        raw_mod
            .trim_start_matches("@/")
            .trim_start_matches("~/")
            .to_string()
    };
    let mut imp_norm = raw_resolved.as_str();
    for ext in JS_TS_EXTS {
        if let Some(s) = imp_norm.strip_suffix(ext) {
            imp_norm = s;
            break;
        }
    }
    imp_norm = imp_norm.strip_suffix("/index").unwrap_or(imp_norm);
    if imp_norm.is_empty() {
        return false;
    }
    imp_norm == mod_file || mod_file.ends_with(&format!("/{imp_norm}"))
}

fn first_nonempty_excerpt(text: &str, max_chars: usize) -> Option<String> {
    let trimmed = text.trim();
    if trimmed.is_empty() {
        return None;
    }
    let out: String = trimmed.chars().take(max_chars).collect();
    Some(out)
}

fn enrich_embedding_hit(
    conn: &Connection,
    overlay: Option<&OverlaySnapshot>,
    row: &CachedEmbeddingRow,
    score: f32,
) -> Result<Option<EmbeddingMatch>, StoreError> {
    if let Some(ov) = overlay {
        if let Some(ref p) = row.path {
            if ov.hidden_paths.contains(p) {
                return Ok(None);
            }
        }
    }

    // 1. `doc:<path>:<slug>` (stable v3 key) or legacy `doc:<rowid>` / synthetic test `doc:<tag>`
    if let Some(rest) = row.key.strip_prefix("doc:") {
        if let Some((doc_path, slug)) = rest.rsplit_once(':') {
            if let Some(ov) = overlay {
                if ov.hidden_paths.contains(doc_path) {
                    return Ok(None);
                }
                if ov.modified_paths.contains(doc_path) {
                    let Some(sections) = ov.doc_files.get(doc_path) else {
                        return Ok(None);
                    };
                    let Some(sec) = sections.iter().find(|s| s.slug == slug && !s.retired) else {
                        return Ok(None);
                    };
                    let body = ov
                        .doc_bodies
                        .get(doc_path)
                        .and_then(|bodies| bodies.get(slug))
                        .map(String::as_str)
                        .unwrap_or("");
                    return Ok(Some(EmbeddingMatch {
                        key: row.key.clone(),
                        canonical_key: format!("doc:{}:{}:{}", sec.path, sec.start_line, sec.slug),
                        kind: row.kind.clone(),
                        path: Some(sec.path.clone()),
                        blob_sha: row.blob_sha.clone(),
                        model: row.model.clone(),
                        start_line: sec.start_line.max(1),
                        end_line: sec.end_line.max(sec.start_line.max(1)),
                        title: Some(sec.heading.clone()),
                        snippet: first_nonempty_excerpt(body, 320)
                            .or_else(|| Some(sec.heading.clone())),
                        score,
                    }));
                }
            }

            let db_sec: Option<(String, u32, u32, i32, String)> = conn
                .query_row(
                    "SELECT heading, start_line, end_line, retired, body_text
                     FROM doc_sections
                     WHERE path = ?1 AND slug = ?2
                     ORDER BY start_line ASC
                     LIMIT 1",
                    params![doc_path, slug],
                    |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?, r.get(4)?)),
                )
                .optional()
                .map_err(sql_err)?;

            if let Some((heading, start_line, end_line, retired, body)) = db_sec {
                if retired != 0 {
                    return Ok(None);
                }
                let s = start_line.max(1);
                let e = end_line.max(s);
                return Ok(Some(EmbeddingMatch {
                    key: row.key.clone(),
                    canonical_key: format!("doc:{doc_path}:{s}:{slug}"),
                    kind: row.kind.clone(),
                    path: Some(doc_path.to_string()),
                    blob_sha: row.blob_sha.clone(),
                    model: row.model.clone(),
                    start_line: s,
                    end_line: e,
                    title: Some(heading.clone()),
                    snippet: first_nonempty_excerpt(&body, 320).or(Some(heading)),
                    score,
                }));
            }

            // If base index is synced and `files` was populated, a missing `(doc_path, slug)`
            // means the section no longer exists in the base snapshot.
            let has_any_docs: bool = conn
                .query_row(
                    "SELECT EXISTS(SELECT 1 FROM doc_sections LIMIT 1)",
                    [],
                    |r| r.get(0),
                )
                .unwrap_or(false);
            if has_any_docs || has_completed_sync(conn) {
                return Ok(None);
            }
        } else if let Ok(legacy_id) = rest.parse::<i64>() {
            let db_sec: Option<(String, String, String, u32, u32, i32, String)> = conn
                .query_row(
                    "SELECT path, heading, slug, start_line, end_line, retired, body_text
                     FROM doc_sections WHERE id = ?1",
                    params![legacy_id],
                    |r| {
                        Ok((
                            r.get(0)?,
                            r.get(1)?,
                            r.get(2)?,
                            r.get(3)?,
                            r.get(4)?,
                            r.get(5)?,
                            r.get(6)?,
                        ))
                    },
                )
                .optional()
                .map_err(sql_err)?;
            if let Some((path, heading, slug, start_line, end_line, retired, body)) = db_sec {
                if retired != 0 || overlay.is_some_and(|ov| ov.shadows_path(&path)) {
                    return Ok(None);
                }
                let s = start_line.max(1);
                let e = end_line.max(s);
                return Ok(Some(EmbeddingMatch {
                    key: row.key.clone(),
                    canonical_key: format!("doc:{path}:{s}:{slug}"),
                    kind: row.kind.clone(),
                    path: Some(path),
                    blob_sha: row.blob_sha.clone(),
                    model: row.model.clone(),
                    start_line: s,
                    end_line: e,
                    title: Some(heading.clone()),
                    snippet: first_nonempty_excerpt(&body, 320).or(Some(heading)),
                    score,
                }));
            }
            let has_any_docs: bool = conn
                .query_row(
                    "SELECT EXISTS(SELECT 1 FROM doc_sections LIMIT 1)",
                    [],
                    |r| r.get(0),
                )
                .unwrap_or(false);
            if has_any_docs || has_completed_sync(conn) {
                return Ok(None);
            }
        }
    }

    // 2. `ledger:<id>`
    if let Some(ledger_id) = row.key.strip_prefix("ledger:") {
        if let Some(ov) = overlay {
            if let Some(rec) = ov.ledger_entries.get(ledger_id) {
                if ov.hidden_paths.contains(&rec.file) {
                    return Ok(None);
                }
                let title = format!("{} [{}] {}", rec.id, rec.status, rec.title);
                let snippet = rec
                    .body_excerpt
                    .as_deref()
                    .and_then(|b| first_nonempty_excerpt(b, 320))
                    .or_else(|| Some(title.clone()));
                return Ok(Some(EmbeddingMatch {
                    key: row.key.clone(),
                    canonical_key: format!("ledger:{}", rec.id),
                    kind: row.kind.clone(),
                    path: Some(rec.file.clone()),
                    blob_sha: row.blob_sha.clone(),
                    model: row.model.clone(),
                    start_line: 1,
                    end_line: 20,
                    title: Some(title),
                    snippet,
                    score,
                }));
            }
            if row.path.as_deref().is_some_and(|p| ov.shadows_path(p)) {
                return Ok(None);
            }
        }

        let db_led: Option<(String, String, String, String, Option<String>)> = conn
            .query_row(
                "SELECT id, status, title, file, body_excerpt
                 FROM ledger_entries WHERE id = ?1",
                params![ledger_id],
                |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?, r.get(4)?)),
            )
            .optional()
            .map_err(sql_err)?;
        if let Some((id, status, title_raw, file, excerpt)) = db_led {
            if overlay.is_some_and(|ov| ov.shadows_path(&file)) {
                return Ok(None);
            }
            let line_count: u32 = conn
                .query_row(
                    "SELECT line_count FROM files WHERE path = ?1",
                    params![file],
                    |r| r.get::<_, u32>(0),
                )
                .unwrap_or(20)
                .clamp(1, 40);
            let title = format!("{id} [{status}] {title_raw}");
            let snippet = excerpt
                .as_deref()
                .and_then(|b| first_nonempty_excerpt(b, 320))
                .or_else(|| Some(title.clone()));
            return Ok(Some(EmbeddingMatch {
                key: row.key.clone(),
                canonical_key: format!("ledger:{id}"),
                kind: row.kind.clone(),
                path: Some(file),
                blob_sha: row.blob_sha.clone(),
                model: row.model.clone(),
                start_line: 1,
                end_line: line_count,
                title: Some(title),
                snippet,
                score,
            }));
        }

        let has_any_ledgers: bool = conn
            .query_row(
                "SELECT EXISTS(SELECT 1 FROM ledger_entries LIMIT 1)",
                [],
                |r| r.get(0),
            )
            .unwrap_or(false);
        if has_any_ledgers || has_completed_sync(conn) {
            return Ok(None);
        }
    }

    // 3. `sym:<symbol_id>`
    if let Some(sym_id) = row.key.strip_prefix("sym:") {
        if let Some(ov) = overlay {
            if let Some(ref p) = row.path {
                if ov.hidden_paths.contains(p) {
                    return Ok(None);
                }
                if ov.modified_paths.contains(p) {
                    let Some(pf) = ov.code_files.get(p) else {
                        return Ok(None);
                    };
                    let Some(sym) = pf.symbols.iter().find(|s| s.id == sym_id) else {
                        return Ok(None);
                    };
                    let s = sym.start_line.max(1);
                    let e = sym.end_line.max(s);
                    return Ok(Some(EmbeddingMatch {
                        key: row.key.clone(),
                        canonical_key: format!("sym:{}:{}:{}", sym.file, s, sym.id),
                        kind: row.kind.clone(),
                        path: Some(sym.file.clone()),
                        blob_sha: row.blob_sha.clone(),
                        model: row.model.clone(),
                        start_line: s,
                        end_line: e,
                        title: Some(sym.qualified_name.clone()),
                        snippet: sym
                            .signature
                            .clone()
                            .or_else(|| Some(sym.qualified_name.clone())),
                        score,
                    }));
                }
            }
        }

        let db_sym: Option<(String, String, u32, u32, Option<String>)> = conn
            .query_row(
                "SELECT file, qualified_name, start_line, end_line, signature
                 FROM symbols WHERE id = ?1",
                params![sym_id],
                |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?, r.get(4)?)),
            )
            .optional()
            .map_err(sql_err)?;
        if let Some((file, qname, start_line, end_line, sig)) = db_sym {
            if overlay.is_some_and(|ov| ov.shadows_path(&file)) {
                return Ok(None);
            }
            let s = start_line.max(1);
            let e = end_line.max(s);
            return Ok(Some(EmbeddingMatch {
                key: row.key.clone(),
                canonical_key: format!("sym:{file}:{s}:{sym_id}"),
                kind: row.kind.clone(),
                path: Some(file),
                blob_sha: row.blob_sha.clone(),
                model: row.model.clone(),
                start_line: s,
                end_line: e,
                title: Some(qname.clone()),
                snippet: sig.or(Some(qname)),
                score,
            }));
        }

        let has_any_symbols: bool = conn
            .query_row("SELECT EXISTS(SELECT 1 FROM symbols LIMIT 1)", [], |r| {
                r.get(0)
            })
            .unwrap_or(false);
        if has_any_symbols || has_completed_sync(conn) {
            return Ok(None);
        }
    }

    // 4. Fallback for synthetic unit-test embedding records (`doc:a`, `doc:routing`, `sym:c`).
    if let Some(ov) = overlay {
        if let Some(ref p) = row.path {
            if ov.shadows_path(p) {
                return Ok(None);
            }
        }
    }
    Ok(Some(EmbeddingMatch {
        key: row.key.clone(),
        canonical_key: row.key.clone(),
        kind: row.kind.clone(),
        path: row.path.clone(),
        blob_sha: row.blob_sha.clone(),
        model: row.model.clone(),
        start_line: 1,
        end_line: 1,
        title: None,
        snippet: None,
        score,
    }))
}

fn has_completed_sync(conn: &Connection) -> bool {
    conn.query_row(
        "SELECT EXISTS(SELECT 1 FROM meta WHERE key = 'complete' AND value = '1')",
        [],
        |r| r.get::<_, bool>(0),
    )
    .unwrap_or(false)
}

fn resolve_safe_worktree_path(worktree_dir: &Path, rel_path: &str) -> Result<PathBuf, StoreError> {
    if rel_path.is_empty() || rel_path.contains('\0') {
        return Err(StoreError::Backend(
            "path must not be empty or contain NUL bytes".to_string(),
        ));
    }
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
    if is_denied_secret_path(rel) {
        return Err(StoreError::Backend(format!(
            "refusing to read denied secret path: {rel_path}"
        )));
    }
    let joined = worktree_dir.join(rel);
    if fs::symlink_metadata(&joined).is_err() {
        return Err(StoreError::NotFound(rel_path.to_string()));
    }
    let wt_canon = fs::canonicalize(worktree_dir).map_err(|e| {
        StoreError::Backend(format!(
            "failed to canonicalize worktree_dir {}: {e}",
            worktree_dir.display()
        ))
    })?;
    let canon = fs::canonicalize(&joined).map_err(|e| {
        StoreError::Backend(format!(
            "failed to canonicalize worktree path {rel_path}: {e}"
        ))
    })?;
    let Ok(rel_within_wt) = canon.strip_prefix(&wt_canon) else {
        return Err(StoreError::Backend(format!(
            "path escapes worktree_dir via symlink: {rel_path}"
        )));
    };
    if is_denied_secret_path(rel_within_wt) {
        return Err(StoreError::Backend(format!(
            "refusing to read symlink to denied secret path: {rel_path}"
        )));
    }
    Ok(canon)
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
            let conn_arc = store.writer_connection_for_scope(&scope).expect("conn");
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
        assert!(chunks.iter().any(|c| c.kind == "doc"
            && c.path == "docs/GUIDE.md"
            && c.item_id == "doc:docs/GUIDE.md:guide"));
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

    #[test]
    fn resolve_embed_model_never_falls_back_across_models_when_configured() {
        let dir = std::env::temp_dir().join(format!(
            "aira-intel-embed-model-cfg-{}-{:?}",
            std::process::id(),
            std::thread::current().id()
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(dir.join(".aira")).expect("mkdir");
        fs::write(
            dir.join(".aira/config"),
            r#"{"schema":2,"intel":{"gpu":{"embed_model":"qwen3-embedding:0.6b"}}}"#,
        )
        .expect("write config");

        // 1. Explicit env override takes precedence even if DB only has `mxbai-embed-large`.
        assert_eq!(
            resolve_embed_model_from_sources(
                Some("nomic-embed-text"),
                &dir,
                Some("mxbai-embed-large")
            ),
            Some("nomic-embed-text".to_string())
        );

        // 2. `.aira/config` `intel.gpu.embed_model` is returned unconditionally even if DB only has `mxbai-embed-large`.
        assert_eq!(
            resolve_embed_model_from_sources(None, &dir, Some("mxbai-embed-large")),
            Some("qwen3-embedding:0.6b".to_string())
        );

        // 3. Only when neither env nor config specifies a model do we fall back to `latest_cached_model`.
        let _ = fs::remove_file(dir.join(".aira/config"));
        assert_eq!(
            resolve_embed_model_from_sources(None, &dir, Some("mxbai-embed-large")),
            Some("mxbai-embed-large".to_string())
        );

        let _ = fs::remove_dir_all(&dir);
    }
}
