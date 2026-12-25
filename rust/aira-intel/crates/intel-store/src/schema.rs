//! SQLite schema, `user_version` migrations, DB path resolution, and vector encoding.

use std::env;
use std::fs;
use std::path::{Path, PathBuf};

use intel_parse::trailing_ident_segment;
use intel_proto::{decode_f16_le, encode_f16_le, split_identifier_tokens};
use rusqlite::{params, Connection, TransactionBehavior};
use sha2::{Digest, Sha256};

use crate::traits::VectorEncoding;
use crate::StoreError;

pub use intel_proto::cosine_similarity;

pub const SCHEMA_VERSION: i32 = 3;
pub const DEFAULT_MMAP_BYTES: i64 = 64 * 1024 * 1024; // 64 MiB shared mmap (bounds daemon VmHWM)
pub const DEFAULT_CACHE_SIZE_KIB: i64 = -16_000; // 16 MiB cap per writer SQLite connection
pub const READER_CACHE_SIZE_KIB: i64 = -4_000; // 4 MiB cap per pooled reader SQLite connection
pub const DEFAULT_BUSY_TIMEOUT_MS: i64 = 5_000;

/// Resolves the shared SQLite DB path for `repo_common_dir`:
/// `<cache_root>/<sha256(repo_common_dir)[..32]>.sqlite`
/// where default `cache_root` is `$XDG_CACHE_HOME/aira/intel/` or
/// `$HOME/.cache/aira/intel/`.
pub fn resolve_db_path(repo_common_dir: &str, cache_root: Option<&Path>) -> PathBuf {
    let base = match cache_root {
        Some(dir) => dir.to_path_buf(),
        None => default_cache_dir(),
    };
    let canonical = fs::canonicalize(repo_common_dir)
        .map(|p| p.to_string_lossy().into_owned())
        .unwrap_or_else(|_| repo_common_dir.trim().to_string());
    let mut hasher = Sha256::new();
    hasher.update(canonical.as_bytes());
    let digest = hex::encode(hasher.finalize());
    base.join(format!("{}.sqlite", &digest[..32]))
}

pub fn default_cache_dir() -> PathBuf {
    if let Ok(xdg) = env::var("XDG_CACHE_HOME") {
        let trimmed = xdg.trim();
        if !trimmed.is_empty() {
            return PathBuf::from(trimmed).join("aira").join("intel");
        }
    }
    if let Ok(home) = env::var("HOME") {
        let trimmed = home.trim();
        if !trimmed.is_empty() {
            return PathBuf::from(trimmed)
                .join(".cache")
                .join("aira")
                .join("intel");
        }
    }
    PathBuf::from(".aira-intel-cache")
}

/// Opens (creating parent directories if needed) and migrates the SQLite DB.
pub fn open_and_migrate(db_path: &Path) -> Result<Connection, StoreError> {
    if let Some(parent) = db_path.parent() {
        if !parent.as_os_str().is_empty() {
            fs::create_dir_all(parent)?;
        }
    }
    let mut conn = Connection::open(db_path)
        .map_err(|e| StoreError::Backend(format!("open sqlite {}: {e}", db_path.display())))?;

    configure_pragmas(&conn)?;
    migrate(&mut conn)?;
    Ok(conn)
}

/// Opens a dedicated read-only WAL snapshot connection without issuing write-locking
/// `journal_mode` switches or migrations, so reader queries never block while a sync
/// transaction is writing on the writer connection.
pub fn open_reader_connection(db_path: &Path) -> Result<Connection, StoreError> {
    let conn = Connection::open(db_path).map_err(|e| {
        StoreError::Backend(format!("open reader sqlite {}: {e}", db_path.display()))
    })?;
    conn.execute_batch(&format!(
        "PRAGMA busy_timeout = {DEFAULT_BUSY_TIMEOUT_MS};
         PRAGMA query_only = ON;
         PRAGMA foreign_keys = ON;
         PRAGMA mmap_size = {DEFAULT_MMAP_BYTES};
         PRAGMA cache_size = {READER_CACHE_SIZE_KIB};
         PRAGMA temp_store = MEMORY;"
    ))
    .map_err(|e| StoreError::Backend(format!("configure sqlite reader pragmas: {e}")))?;
    Ok(conn)
}

fn configure_pragmas(conn: &Connection) -> Result<(), StoreError> {
    conn.execute_batch(&format!(
        "PRAGMA busy_timeout = {DEFAULT_BUSY_TIMEOUT_MS};
         PRAGMA journal_mode = WAL;
         PRAGMA synchronous = NORMAL;
         PRAGMA foreign_keys = ON;
         PRAGMA mmap_size = {DEFAULT_MMAP_BYTES};
         PRAGMA cache_size = {DEFAULT_CACHE_SIZE_KIB};
         PRAGMA temp_store = MEMORY;"
    ))
    .map_err(|e| StoreError::Backend(format!("configure sqlite pragmas: {e}")))?;
    Ok(())
}

fn migrate(conn: &mut Connection) -> Result<(), StoreError> {
    let version: i32 = conn
        .query_row("PRAGMA user_version;", [], |row| row.get(0))
        .map_err(|e| StoreError::Backend(format!("read user_version: {e}")))?;

    if version >= SCHEMA_VERSION {
        return Ok(());
    }

    // Use `BEGIN IMMEDIATE` so concurrent openers wait on `busy_timeout` instead of
    // failing immediately on a DEFERRED read->write snapshot lock upgrade, then re-read
    // `user_version` inside the write lock so followers exit instantaneously once migrated.
    let tx = conn
        .transaction_with_behavior(TransactionBehavior::Immediate)
        .map_err(|e| StoreError::Backend(format!("begin schema migration tx: {e}")))?;

    let version: i32 = tx
        .query_row("PRAGMA user_version;", [], |row| row.get(0))
        .map_err(|e| StoreError::Backend(format!("re-read user_version in migration tx: {e}")))?;
    if version >= SCHEMA_VERSION {
        return Ok(());
    }

    tx.execute_batch(SCHEMA_V2_BASE_SQL)
        .map_err(|e| StoreError::Backend(format!("apply schema base tables: {e}")))?;

    ensure_embeddings_blob_sha_column(&tx)?;
    ensure_edges_dst_name_column_and_backfill(&tx)?;

    if version < 2 {
        // Drop unused legacy `citations` table (covers/verifies live in `edges`).
        tx.execute_batch(
            "DROP INDEX IF EXISTS idx_citations_ledger;
             DROP INDEX IF EXISTS idx_citations_file;
             DROP TABLE IF EXISTS citations;",
        )
        .map_err(|e| StoreError::Backend(format!("drop legacy citations table: {e}")))?;

        // Drop and recreate FTS5 tables with v2 identifier/path/heading token columns,
        // then populate them in-place from existing base rows so v1 DBs upgrade
        // instantaneously without requiring a full re-parse.
        tx.execute_batch(SCHEMA_V2_FTS_RESET_SQL)
            .map_err(|e| StoreError::Backend(format!("recreate v2 FTS5 tables: {e}")))?;

        rebuild_fts_symbols(&tx)?;
        rebuild_fts_docs(&tx)?;
        rebuild_fts_files(&tx)?;
    }

    if version > 0 && version < 3 {
        // Clear cached code-file blob hashes on pre-v3 upgrades so the next normal `sync`
        // (without `--force`) re-extracts v3 Go/Rust/Python import-alias edge metadata and
        // upgrades cross-package callers from `name` to `ast`, while keeping `status = ready`
        // and backfilled `edges.dst_name` queries immediately operational.
        tx.execute("UPDATE files SET blob_sha = '' WHERE kind = 'code';", [])
            .map_err(|e| {
                StoreError::Backend(format!("invalidate pre-v3 code file blob hashes: {e}"))
            })?;
    }

    tx.execute_batch(&format!("PRAGMA user_version = {SCHEMA_VERSION};"))
        .map_err(|e| StoreError::Backend(format!("set user_version: {e}")))?;

    tx.commit()
        .map_err(|e| StoreError::Backend(format!("commit schema migration tx: {e}")))?;
    Ok(())
}

/// Computes `edges.dst_name` (the trailing identifier segment of `dst`, or of the
/// resolved `import_target` for direct aliased symbol calls such as `from x import y as z`).
pub fn compute_edge_dst_name(dst: &str, meta_json: Option<&str>) -> String {
    if let Some(raw_meta) = meta_json {
        if let Ok(val) = serde_json::from_str::<serde_json::Value>(raw_meta) {
            if val.get("imported_symbol").and_then(|v| v.as_bool()) == Some(true) {
                if let Some(imp) = val.get("import_target").and_then(|v| v.as_str()) {
                    let seg = trailing_ident_segment(imp);
                    if !seg.is_empty() {
                        return seg.to_string();
                    }
                }
            }
        }
    }
    trailing_ident_segment(dst).to_string()
}

fn ensure_edges_dst_name_column_and_backfill(tx: &Connection) -> Result<(), StoreError> {
    let mut stmt = tx
        .prepare("PRAGMA table_info(edges);")
        .map_err(|e| StoreError::Backend(format!("inspect edges columns: {e}")))?;
    let cols: Vec<String> = stmt
        .query_map([], |row| row.get::<_, String>(1))
        .map_err(|e| StoreError::Backend(format!("read edges columns: {e}")))?
        .collect::<Result<Vec<_>, _>>()
        .map_err(|e| StoreError::Backend(format!("collect edges columns: {e}")))?;
    drop(stmt);

    if !cols.iter().any(|c| c == "dst_name") {
        tx.execute(
            "ALTER TABLE edges ADD COLUMN dst_name TEXT NOT NULL DEFAULT '';",
            [],
        )
        .map_err(|e| StoreError::Backend(format!("add edges.dst_name column: {e}")))?;
    }

    tx.execute(
        "CREATE INDEX IF NOT EXISTS idx_edges_dst_name ON edges(dst_name);",
        [],
    )
    .map_err(|e| StoreError::Backend(format!("create idx_edges_dst_name: {e}")))?;

    // Backfill any pre-v3 rows whose `dst_name` is empty.
    let pending: Vec<(i64, String, Option<String>)> = {
        let mut scan = tx
            .prepare("SELECT id, dst, meta_json FROM edges WHERE dst_name = '' AND dst != ''")
            .map_err(|e| {
                StoreError::Backend(format!("prepare edges.dst_name backfill scan: {e}"))
            })?;
        let mapped = scan
            .query_map([], |r| {
                Ok((
                    r.get::<_, i64>(0)?,
                    r.get::<_, String>(1)?,
                    r.get::<_, Option<String>>(2)?,
                ))
            })
            .map_err(|e| StoreError::Backend(format!("scan edges for dst_name backfill: {e}")))?;
        mapped
            .collect::<Result<Vec<_>, _>>()
            .map_err(|e| StoreError::Backend(format!("collect edges for dst_name backfill: {e}")))?
    };

    if !pending.is_empty() {
        let mut upd = tx
            .prepare("UPDATE edges SET dst_name = ?1 WHERE id = ?2")
            .map_err(|e| StoreError::Backend(format!("prepare edges.dst_name update: {e}")))?;
        for (id, dst, meta_json) in pending {
            let seg = compute_edge_dst_name(&dst, meta_json.as_deref());
            if !seg.is_empty() {
                upd.execute(params![seg, id])
                    .map_err(|e| StoreError::Backend(format!("backfill edges.dst_name: {e}")))?;
            }
        }
    }

    Ok(())
}

fn ensure_embeddings_blob_sha_column(tx: &Connection) -> Result<(), StoreError> {
    let mut stmt = tx
        .prepare("PRAGMA table_info(embeddings);")
        .map_err(|e| StoreError::Backend(format!("inspect embeddings columns: {e}")))?;
    let cols: Vec<String> = stmt
        .query_map([], |row| row.get::<_, String>(1))
        .map_err(|e| StoreError::Backend(format!("read embeddings columns: {e}")))?
        .collect::<Result<Vec<_>, _>>()
        .map_err(|e| StoreError::Backend(format!("collect embeddings columns: {e}")))?;
    drop(stmt);

    if !cols.iter().any(|c| c == "blob_sha") {
        tx.execute("ALTER TABLE embeddings ADD COLUMN blob_sha TEXT;", [])
            .map_err(|e| StoreError::Backend(format!("add embeddings.blob_sha column: {e}")))?;
    }
    Ok(())
}

/// Computes `ident_tokens` for a symbol row from `name` and `qualified_name`.
pub(crate) fn compute_symbol_ident_tokens(name: &str, qualified_name: &str) -> String {
    if qualified_name == name || qualified_name.is_empty() {
        split_identifier_tokens(name)
    } else {
        split_identifier_tokens(&format!("{name} {qualified_name}"))
    }
}

/// Rebuilds `fts_symbols` in-place from `symbols`, populating `ident_tokens`
/// and `path_tokens` via [`split_identifier_tokens`].
pub(crate) fn rebuild_fts_symbols(tx: &Connection) -> Result<(), StoreError> {
    tx.execute("DELETE FROM fts_symbols", [])
        .map_err(|e| StoreError::Backend(format!("clear fts_symbols: {e}")))?;

    let rows: Vec<(String, String, String, String, String)> = {
        let mut stmt = tx
            .prepare("SELECT id, name, qualified_name, file, COALESCE(signature, '') FROM symbols")
            .map_err(|e| StoreError::Backend(format!("prepare symbols scan: {e}")))?;
        let mapped = stmt
            .query_map([], |r| {
                Ok((
                    r.get::<_, String>(0)?,
                    r.get::<_, String>(1)?,
                    r.get::<_, String>(2)?,
                    r.get::<_, String>(3)?,
                    r.get::<_, String>(4)?,
                ))
            })
            .map_err(|e| StoreError::Backend(format!("scan symbols for fts: {e}")))?;
        mapped
            .collect::<Result<Vec<_>, _>>()
            .map_err(|e| StoreError::Backend(format!("collect symbols for fts: {e}")))?
    };

    let mut ins = tx
        .prepare(
            "INSERT INTO fts_symbols
             (symbol_id, name, ident_tokens, qualified_name, file, path_tokens, signature)
             VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)",
        )
        .map_err(|e| StoreError::Backend(format!("prepare fts_symbols insert: {e}")))?;

    for (id, name, qualified_name, file, signature) in rows {
        let ident_tokens = compute_symbol_ident_tokens(&name, &qualified_name);
        let path_tokens = split_identifier_tokens(&file);
        ins.execute(params![
            id,
            name,
            ident_tokens,
            qualified_name,
            file,
            path_tokens,
            signature
        ])
        .map_err(|e| StoreError::Backend(format!("insert fts_symbols row: {e}")))?;
    }
    Ok(())
}

/// Rebuilds `fts_docs` in-place from `doc_sections`, populating `path_tokens`
/// and `heading_tokens` via [`split_identifier_tokens`].
pub(crate) fn rebuild_fts_docs(tx: &Connection) -> Result<(), StoreError> {
    tx.execute("DELETE FROM fts_docs", [])
        .map_err(|e| StoreError::Backend(format!("clear fts_docs: {e}")))?;

    let rows: Vec<(i64, String, String, String, String)> = {
        let mut stmt = tx
            .prepare("SELECT id, path, heading, slug, body_text FROM doc_sections")
            .map_err(|e| StoreError::Backend(format!("prepare doc_sections scan: {e}")))?;
        let mapped = stmt
            .query_map([], |r| {
                Ok((
                    r.get::<_, i64>(0)?,
                    r.get::<_, String>(1)?,
                    r.get::<_, String>(2)?,
                    r.get::<_, String>(3)?,
                    r.get::<_, String>(4)?,
                ))
            })
            .map_err(|e| StoreError::Backend(format!("scan doc_sections for fts: {e}")))?;
        mapped
            .collect::<Result<Vec<_>, _>>()
            .map_err(|e| StoreError::Backend(format!("collect doc_sections for fts: {e}")))?
    };

    let mut ins = tx
        .prepare(
            "INSERT INTO fts_docs
             (section_id, path, path_tokens, heading, heading_tokens, slug, body_text)
             VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)",
        )
        .map_err(|e| StoreError::Backend(format!("prepare fts_docs insert: {e}")))?;

    for (id, path, heading, slug, body_text) in rows {
        let path_tokens = split_identifier_tokens(&path);
        let heading_tokens = split_identifier_tokens(&heading);
        ins.execute(params![
            id,
            path,
            path_tokens,
            heading,
            heading_tokens,
            slug,
            body_text
        ])
        .map_err(|e| StoreError::Backend(format!("insert fts_docs row: {e}")))?;
    }
    Ok(())
}

/// Rebuilds `fts_files` in-place from `files`, populating `path_tokens` via
/// [`split_identifier_tokens`].
pub(crate) fn rebuild_fts_files(tx: &Connection) -> Result<(), StoreError> {
    tx.execute("DELETE FROM fts_files", [])
        .map_err(|e| StoreError::Backend(format!("clear fts_files: {e}")))?;

    let rows: Vec<(String, String)> = {
        let mut stmt = tx
            .prepare("SELECT path, language FROM files")
            .map_err(|e| StoreError::Backend(format!("prepare files scan: {e}")))?;
        let mapped = stmt
            .query_map([], |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)))
            .map_err(|e| StoreError::Backend(format!("scan files for fts: {e}")))?;
        mapped
            .collect::<Result<Vec<_>, _>>()
            .map_err(|e| StoreError::Backend(format!("collect files for fts: {e}")))?
    };

    let mut ins = tx
        .prepare(
            "INSERT INTO fts_files (path, path_exact, path_tokens, language)
             VALUES (?1, ?2, ?3, ?4)",
        )
        .map_err(|e| StoreError::Backend(format!("prepare fts_files insert: {e}")))?;

    for (path, language) in rows {
        let path_tokens = split_identifier_tokens(&path);
        ins.execute(params![path, path, path_tokens, language])
            .map_err(|e| StoreError::Backend(format!("insert fts_files row: {e}")))?;
    }
    Ok(())
}

const SCHEMA_V2_BASE_SQL: &str = r#"
CREATE TABLE IF NOT EXISTS meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS files (
    path TEXT PRIMARY KEY,
    blob_sha TEXT NOT NULL,
    language TEXT NOT NULL,
    kind TEXT NOT NULL,
    line_count INTEGER NOT NULL,
    indexed_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_files_blob ON files(blob_sha);

CREATE TABLE IF NOT EXISTS symbols (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    qualified_name TEXT NOT NULL,
    kind TEXT NOT NULL,
    language TEXT NOT NULL,
    file TEXT NOT NULL,
    start_line INTEGER NOT NULL,
    end_line INTEGER NOT NULL,
    signature TEXT,
    parent_symbol TEXT,
    is_test INTEGER NOT NULL,
    blob_sha TEXT
);
CREATE INDEX IF NOT EXISTS idx_symbols_file ON symbols(file);
CREATE INDEX IF NOT EXISTS idx_symbols_name ON symbols(name);
CREATE INDEX IF NOT EXISTS idx_symbols_qname ON symbols(qualified_name);

CREATE TABLE IF NOT EXISTS edges (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    src TEXT NOT NULL,
    dst TEXT NOT NULL,
    dst_name TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL,
    file TEXT NOT NULL,
    line INTEGER NOT NULL,
    confidence TEXT NOT NULL,
    meta_json TEXT
);
CREATE INDEX IF NOT EXISTS idx_edges_src ON edges(src);
CREATE INDEX IF NOT EXISTS idx_edges_dst ON edges(dst);
CREATE INDEX IF NOT EXISTS idx_edges_file ON edges(file);
CREATE INDEX IF NOT EXISTS idx_edges_kind ON edges(kind);

CREATE TABLE IF NOT EXISTS doc_sections (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    path TEXT NOT NULL,
    heading TEXT NOT NULL,
    level INTEGER NOT NULL,
    section_num TEXT,
    slug TEXT NOT NULL,
    start_line INTEGER NOT NULL,
    end_line INTEGER NOT NULL,
    token_estimate INTEGER NOT NULL,
    weight INTEGER NOT NULL,
    retired INTEGER NOT NULL,
    blob_sha TEXT,
    body_text TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_doc_sections_path ON doc_sections(path);
CREATE INDEX IF NOT EXISTS idx_doc_sections_slug ON doc_sections(slug);
CREATE INDEX IF NOT EXISTS idx_doc_sections_path_slug ON doc_sections(path, slug);

CREATE TABLE IF NOT EXISTS ledger_entries (
    id TEXT PRIMARY KEY,
    class TEXT,
    status TEXT NOT NULL,
    is_dead INTEGER NOT NULL,
    title TEXT NOT NULL,
    file TEXT NOT NULL,
    fields_json TEXT NOT NULL,
    body_excerpt TEXT,
    blob_sha TEXT
);
CREATE INDEX IF NOT EXISTS idx_ledger_file ON ledger_entries(file);

CREATE TABLE IF NOT EXISTS commits (
    sha TEXT PRIMARY KEY,
    short_sha TEXT NOT NULL,
    author TEXT NOT NULL,
    timestamp INTEGER NOT NULL,
    subject TEXT NOT NULL,
    files_json TEXT NOT NULL,
    ledger_ids_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_commits_ts ON commits(timestamp DESC);

CREATE TABLE IF NOT EXISTS commit_files (
    sha TEXT NOT NULL,
    path TEXT NOT NULL,
    PRIMARY KEY (sha, path)
);
CREATE INDEX IF NOT EXISTS idx_commit_files_path ON commit_files(path);

CREATE TABLE IF NOT EXISTS embeddings (
    key TEXT PRIMARY KEY,
    kind TEXT NOT NULL,
    path TEXT,
    blob_sha TEXT,
    model TEXT NOT NULL,
    dim INTEGER NOT NULL,
    encoding TEXT NOT NULL,
    vector_blob BLOB NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_embeddings_kind ON embeddings(kind);
CREATE INDEX IF NOT EXISTS idx_embeddings_path ON embeddings(path);
CREATE INDEX IF NOT EXISTS idx_embeddings_model ON embeddings(model);

CREATE TABLE IF NOT EXISTS verified_cache (
    key TEXT PRIMARY KEY,
    cited_blobs_json TEXT NOT NULL,
    brief_json TEXT NOT NULL,
    created_at INTEGER NOT NULL
);

CREATE VIRTUAL TABLE IF NOT EXISTS fts_commits USING fts5(
    sha UNINDEXED,
    subject,
    author,
    files,
    ledger_ids
);

CREATE VIRTUAL TABLE IF NOT EXISTS fts_symbols USING fts5(
    symbol_id UNINDEXED,
    name,
    ident_tokens,
    qualified_name,
    file,
    path_tokens,
    signature
);

CREATE VIRTUAL TABLE IF NOT EXISTS fts_docs USING fts5(
    section_id UNINDEXED,
    path,
    path_tokens,
    heading,
    heading_tokens,
    slug,
    body_text
);

CREATE VIRTUAL TABLE IF NOT EXISTS fts_files USING fts5(
    path UNINDEXED,
    path_exact,
    path_tokens,
    language
);
"#;

const SCHEMA_V2_FTS_RESET_SQL: &str = r#"
DROP TABLE IF EXISTS fts_symbols;
DROP TABLE IF EXISTS fts_docs;
DROP TABLE IF EXISTS fts_files;

CREATE VIRTUAL TABLE fts_symbols USING fts5(
    symbol_id UNINDEXED,
    name,
    ident_tokens,
    qualified_name,
    file,
    path_tokens,
    signature
);

CREATE VIRTUAL TABLE fts_docs USING fts5(
    section_id UNINDEXED,
    path,
    path_tokens,
    heading,
    heading_tokens,
    slug,
    body_text
);

CREATE VIRTUAL TABLE fts_files USING fts5(
    path UNINDEXED,
    path_exact,
    path_tokens,
    language
);
"#;

/// Encodes an `f32` vector into little-endian bytes using either `f32` or IEEE 754 `f16`.
pub fn encode_vector(vec: &[f32], encoding: VectorEncoding) -> Vec<u8> {
    match encoding {
        VectorEncoding::F32 => {
            let mut out = Vec::with_capacity(vec.len() * 4);
            for &v in vec {
                out.extend_from_slice(&v.to_le_bytes());
            }
            out
        }
        VectorEncoding::F16 => encode_f16_le(vec),
    }
}

/// Decodes little-endian `f32` or IEEE 754 `f16` bytes back into `Vec<f32>`.
pub fn decode_vector(bytes: &[u8], encoding: VectorEncoding) -> Vec<f32> {
    match encoding {
        VectorEncoding::F32 => bytes
            .chunks_exact(4)
            .map(|c| f32::from_le_bytes([c[0], c[1], c[2], c[3]]))
            .collect(),
        VectorEncoding::F16 => decode_f16_le(bytes),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn open_and_migrate_applies_bounded_memory_and_lock_pragmas() {
        let dir = env::temp_dir().join(format!(
            "aira-intel-schema-pragmas-{}-{:?}",
            std::process::id(),
            std::thread::current().id()
        ));
        let _ = fs::remove_dir_all(&dir);
        let db_path = dir.join("test.sqlite");

        let conn = open_and_migrate(&db_path).expect("open_and_migrate");
        let journal_mode: String = conn
            .query_row("PRAGMA journal_mode;", [], |r| r.get(0))
            .expect("journal_mode");
        let busy_timeout: i64 = conn
            .query_row("PRAGMA busy_timeout;", [], |r| r.get(0))
            .expect("busy_timeout");
        let cache_size: i64 = conn
            .query_row("PRAGMA cache_size;", [], |r| r.get(0))
            .expect("cache_size");
        let mmap_size: i64 = conn
            .query_row("PRAGMA mmap_size;", [], |r| r.get(0))
            .expect("mmap_size");
        let user_version: i32 = conn
            .query_row("PRAGMA user_version;", [], |r| r.get(0))
            .expect("user_version");

        assert_eq!(journal_mode.to_ascii_lowercase(), "wal");
        assert_eq!(busy_timeout, DEFAULT_BUSY_TIMEOUT_MS);
        assert_eq!(cache_size, DEFAULT_CACHE_SIZE_KIB);
        assert_eq!(mmap_size, DEFAULT_MMAP_BYTES);
        assert_eq!(user_version, SCHEMA_VERSION);

        drop(conn);
        let _ = fs::remove_dir_all(&dir);
    }
}
