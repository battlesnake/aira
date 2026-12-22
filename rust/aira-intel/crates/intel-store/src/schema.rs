//! SQLite schema, `user_version` migrations, DB path resolution, and vector encoding.

use std::env;
use std::fs;
use std::path::{Path, PathBuf};

use rusqlite::Connection;
use sha2::{Digest, Sha256};

use crate::traits::VectorEncoding;
use crate::StoreError;

pub const SCHEMA_VERSION: i32 = 1;
pub const DEFAULT_MMAP_BYTES: i64 = 64 * 1024 * 1024; // 64 MiB shared mmap (bounds daemon VmHWM)
pub const DEFAULT_CACHE_SIZE_KIB: i64 = -16_000; // 16 MiB cap per SQLite connection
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
    let conn = Connection::open(db_path)
        .map_err(|e| StoreError::Backend(format!("open sqlite {}: {e}", db_path.display())))?;

    configure_pragmas(&conn)?;
    migrate(&conn)?;
    Ok(conn)
}

fn configure_pragmas(conn: &Connection) -> Result<(), StoreError> {
    conn.execute_batch(&format!(
        "PRAGMA journal_mode = WAL;
         PRAGMA synchronous = NORMAL;
         PRAGMA busy_timeout = {DEFAULT_BUSY_TIMEOUT_MS};
         PRAGMA foreign_keys = ON;
         PRAGMA mmap_size = {DEFAULT_MMAP_BYTES};
         PRAGMA cache_size = {DEFAULT_CACHE_SIZE_KIB};
         PRAGMA temp_store = MEMORY;"
    ))
    .map_err(|e| StoreError::Backend(format!("configure sqlite pragmas: {e}")))?;
    Ok(())
}

fn migrate(conn: &Connection) -> Result<(), StoreError> {
    let version: i32 = conn
        .query_row("PRAGMA user_version;", [], |row| row.get(0))
        .map_err(|e| StoreError::Backend(format!("read user_version: {e}")))?;

    if version >= SCHEMA_VERSION {
        return Ok(());
    }

    conn.execute_batch(SCHEMA_V1_SQL)
        .map_err(|e| StoreError::Backend(format!("apply schema v1: {e}")))?;
    conn.execute_batch(&format!("PRAGMA user_version = {SCHEMA_VERSION};"))
        .map_err(|e| StoreError::Backend(format!("set user_version: {e}")))?;
    Ok(())
}

const SCHEMA_V1_SQL: &str = r#"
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

CREATE TABLE IF NOT EXISTS citations (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    ledger_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    file TEXT NOT NULL,
    line INTEGER NOT NULL,
    symbol TEXT
);
CREATE INDEX IF NOT EXISTS idx_citations_ledger ON citations(ledger_id);
CREATE INDEX IF NOT EXISTS idx_citations_file ON citations(file);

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

CREATE TABLE IF NOT EXISTS verified_cache (
    key TEXT PRIMARY KEY,
    cited_blobs_json TEXT NOT NULL,
    brief_json TEXT NOT NULL,
    created_at INTEGER NOT NULL
);

CREATE VIRTUAL TABLE IF NOT EXISTS fts_symbols USING fts5(
    symbol_id UNINDEXED,
    name,
    qualified_name,
    file,
    signature
);

CREATE VIRTUAL TABLE IF NOT EXISTS fts_docs USING fts5(
    section_id UNINDEXED,
    path,
    heading,
    slug,
    body_text
);

CREATE VIRTUAL TABLE IF NOT EXISTS fts_commits USING fts5(
    sha UNINDEXED,
    subject,
    author,
    files,
    ledger_ids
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
        VectorEncoding::F16 => {
            let mut out = Vec::with_capacity(vec.len() * 2);
            for &v in vec {
                out.extend_from_slice(&f32_to_f16_bits(v).to_le_bytes());
            }
            out
        }
    }
}

/// Decodes little-endian `f32` or IEEE 754 `f16` bytes back into `Vec<f32>`.
pub fn decode_vector(bytes: &[u8], encoding: VectorEncoding) -> Vec<f32> {
    match encoding {
        VectorEncoding::F32 => bytes
            .chunks_exact(4)
            .map(|c| f32::from_le_bytes([c[0], c[1], c[2], c[3]]))
            .collect(),
        VectorEncoding::F16 => bytes
            .chunks_exact(2)
            .map(|c| f16_bits_to_f32(u16::from_le_bytes([c[0], c[1]])))
            .collect(),
    }
}

/// Computes cosine similarity between two equal-length vectors (returns `0.0` if
/// mismatched or zero-norm).
pub fn cosine_similarity(a: &[f32], b: &[f32]) -> f32 {
    if a.is_empty() || a.len() != b.len() {
        return 0.0;
    }
    let mut dot = 0.0f64;
    let mut norm_a = 0.0f64;
    let mut norm_b = 0.0f64;
    for (&x, &y) in a.iter().zip(b.iter()) {
        let xf = f64::from(x);
        let yf = f64::from(y);
        dot += xf * yf;
        norm_a += xf * xf;
        norm_b += yf * yf;
    }
    let denom = norm_a.sqrt() * norm_b.sqrt();
    if denom == 0.0 {
        0.0
    } else {
        (dot / denom) as f32
    }
}

/// IEEE 754 binary32 -> binary16 (round-to-nearest-even) without external crates.
fn f32_to_f16_bits(val: f32) -> u16 {
    let bits = val.to_bits();
    let sign = ((bits >> 16) & 0x8000) as u16;
    let exp = ((bits >> 23) & 0xff) as i32;
    let mant = bits & 0x007f_ffff;

    if exp == 0xff {
        // Inf or NaN
        return if mant == 0 {
            sign | 0x7c00
        } else {
            sign | 0x7e00 | ((mant >> 13) as u16)
        };
    }

    let unbiased = exp - 127;
    if unbiased > 15 {
        return sign | 0x7c00; // overflow -> Inf
    }
    if unbiased < -24 {
        return sign; // underflow -> 0
    }
    if unbiased < -14 {
        // Subnormal f16
        let shift = (-14 - unbiased) as u32;
        let sub = (mant | 0x0080_0000) >> (shift + 13);
        return sign | (sub as u16);
    }

    let f16_exp = ((unbiased + 15) as u16) << 10;
    let f16_mant = (mant >> 13) as u16;
    let round_bit = (mant >> 12) & 1;
    let sticky = mant & 0x0fff;
    let mut res = sign | f16_exp | f16_mant;
    if round_bit != 0 && (sticky != 0 || (f16_mant & 1) != 0) {
        res = res.wrapping_add(1);
    }
    res
}

/// IEEE 754 binary16 -> binary32.
fn f16_bits_to_f32(bits: u16) -> f32 {
    let sign = u32::from(bits & 0x8000) << 16;
    let exp = u32::from((bits >> 10) & 0x1f);
    let mant = u32::from(bits & 0x03ff);

    if exp == 0 {
        if mant == 0 {
            return f32::from_bits(sign);
        }
        // Subnormal
        let mut m = mant;
        let mut e: i32 = -14;
        while (m & 0x0400) == 0 {
            m <<= 1;
            e -= 1;
        }
        m &= 0x03ff;
        let f32_exp = ((e + 127) as u32) << 23;
        return f32::from_bits(sign | f32_exp | (m << 13));
    }
    if exp == 0x1f {
        return f32::from_bits(sign | 0x7f80_0000 | (mant << 13));
    }
    let f32_exp = (exp + 112) << 23;
    f32::from_bits(sign | f32_exp | (mant << 13))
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

        assert_eq!(journal_mode.to_ascii_lowercase(), "wal");
        assert_eq!(busy_timeout, DEFAULT_BUSY_TIMEOUT_MS);
        assert_eq!(cache_size, DEFAULT_CACHE_SIZE_KIB);
        assert_eq!(mmap_size, DEFAULT_MMAP_BYTES);

        drop(conn);
        let _ = fs::remove_dir_all(&dir);
    }
}
