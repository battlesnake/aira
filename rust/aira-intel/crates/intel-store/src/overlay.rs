//! Synchronous in-memory live worktree overlay shadowing base SQLite rows.

use std::collections::{HashMap, HashSet};
use std::fs;
use std::path::Path;
use std::sync::RwLock;
use std::time::{Duration, SystemTime};

use globset::{GlobBuilder, GlobSet, GlobSetBuilder};
use intel_parse::{
    resolve_doc_metadata, DefaultMarkdownExtractor, MarkdownExtractor, ParsedFile, ParserRegistry,
};
use intel_proto::{AiraConfigSubset, DocSection, LedgerRecord};
use sha2::{Digest, Sha256};

use crate::git;
use crate::ledger::{is_ledger_path, parse_ledger_file};
use crate::{StoreError, WorktreeScope};

const MAX_OVERLAY_FILE_BYTES: u64 = 4 * 1024 * 1024;
const MTIME_FAST_PATH_AGE: Duration = Duration::from_secs(2);

#[derive(Debug, Clone)]
pub struct CachedOverlayEntry {
    pub mtime: Option<SystemTime>,
    pub size: u64,
    pub content_hash: [u8; 32],
    pub code: Option<ParsedFile>,
    pub docs: Option<Vec<DocSection>>,
    pub doc_bodies: HashMap<String, String>,
    pub ledger: Option<LedgerRecord>,
}

/// Thread-safe cache of parsed dirty/untracked/branch overlay files keyed by
/// `(worktree_dir, relative_path)`.
#[derive(Debug, Default)]
pub struct OverlayCache {
    entries: RwLock<HashMap<(String, String), CachedOverlayEntry>>,
}

impl OverlayCache {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn len(&self) -> usize {
        self.entries.read().map(|m| m.len()).unwrap_or(0)
    }

    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }

    pub fn clear_worktree(&self, worktree_dir: &str) {
        if let Ok(mut map) = self.entries.write() {
            map.retain(|(wt, _), _| wt != worktree_dir);
        }
    }
}

/// Materialized synchronous overlay snapshot for one query on `scope.worktree_dir`.
#[derive(Debug, Default)]
pub struct OverlaySnapshot {
    pub deleted_paths: HashSet<String>,
    pub modified_paths: HashSet<String>,
    pub code_files: HashMap<String, ParsedFile>,
    pub doc_files: HashMap<String, Vec<DocSection>>,
    pub doc_bodies: HashMap<(String, String), String>,
    pub ledger_entries: HashMap<String, LedgerRecord>,
}

impl OverlaySnapshot {
    /// Total distinct paths in the worktree that differ from `base_sha`.
    pub fn overlay_files(&self) -> usize {
        self.deleted_paths.len() + self.modified_paths.len()
    }

    /// Returns true if `path`'s base SQLite rows must be shadowed (deleted or modified).
    pub fn shadows_path(&self, path: &str) -> bool {
        self.deleted_paths.contains(path) || self.modified_paths.contains(path)
    }
}

/// Builds a compiled [`GlobSet`] from `exclude_globs` plus built-in `.git/**`.
pub fn build_exclude_globset(exclude_globs: &[String]) -> GlobSet {
    let mut builder = GlobSetBuilder::new();
    if let Ok(g) = GlobBuilder::new(".git/**").literal_separator(false).build() {
        builder.add(g);
    }
    for pat in exclude_globs {
        let trimmed = pat.trim();
        if trimmed.is_empty() {
            continue;
        }
        if let Ok(g) = GlobBuilder::new(trimmed).literal_separator(false).build() {
            builder.add(g);
        }
    }
    builder.build().unwrap_or_else(|_| GlobSet::empty())
}

/// Computes only the overlay file count (without parsing file contents), used by `index_state`.
pub fn count_overlay_files(
    scope: &WorktreeScope,
    base_sha: &str,
    excludes: &GlobSet,
) -> Result<usize, StoreError> {
    let wt = Path::new(&scope.worktree_dir);
    if !wt.exists() {
        return Ok(0);
    }
    let diff = git::worktree_changes_against_base(wt, base_sha)?;
    let mod_count = diff
        .modified
        .iter()
        .filter(|p| !excludes.is_match(p.as_str()))
        .count();
    let del_count = diff
        .deleted
        .iter()
        .filter(|p| !excludes.is_match(p.as_str()))
        .count();
    Ok(mod_count + del_count)
}

/// Synchronously inspects `scope.worktree_dir` against `base_sha`, parsing ONLY
/// changed/dirty/untracked files (with mtime/size + content-hash caching).
pub fn compute_overlay(
    scope: &WorktreeScope,
    base_sha: &str,
    cfg: &AiraConfigSubset,
    registry: &ParserRegistry,
    excludes: &GlobSet,
    cache: &OverlayCache,
) -> Result<OverlaySnapshot, StoreError> {
    let wt = Path::new(&scope.worktree_dir);
    if !wt.exists() {
        return Ok(OverlaySnapshot::default());
    }

    let diff = git::worktree_changes_against_base(wt, base_sha)?;
    let mut snap = OverlaySnapshot::default();

    for path in diff.deleted {
        if !excludes.is_match(&path) {
            snap.deleted_paths.insert(path);
        }
    }

    let intel_cfg = cfg.intel.clone().unwrap_or_default();
    let md_extractor = DefaultMarkdownExtractor;
    let now = SystemTime::now();

    for path in diff.modified {
        if excludes.is_match(&path) {
            continue;
        }
        let abs = wt.join(&path);
        let Ok(meta) = fs::metadata(&abs) else {
            snap.deleted_paths.insert(path);
            continue;
        };
        if !meta.is_file() {
            continue;
        }

        snap.modified_paths.insert(path.clone());
        let size = meta.len();
        if size > MAX_OVERLAY_FILE_BYTES {
            continue;
        }
        let mtime = meta.modified().ok();
        let cache_key = (scope.worktree_dir.clone(), path.clone());

        // Fast path: if mtime + size match AND mtime is older than 2 seconds,
        // skip reading bytes from disk (< 0.05 ms).
        if let Some(cached) = cache
            .entries
            .read()
            .ok()
            .and_then(|m| m.get(&cache_key).cloned())
        {
            let mtime_is_settled = mtime
                .and_then(|mt| now.duration_since(mt).ok())
                .map(|age| age >= MTIME_FAST_PATH_AGE)
                .unwrap_or(false);
            if cached.size == size && cached.mtime == mtime && mtime_is_settled {
                apply_cached_entry(&path, cached, &mut snap);
                continue;
            }
        }

        // Read file bytes and check SHA-256 content hash so rapid same-second
        // edits (even with identical byte length) are never served stale.
        let Ok(bytes) = fs::read(&abs) else {
            continue;
        };
        if bytes.iter().take(8192).any(|&b| b == 0) {
            // Binary file: still in modified_paths to shadow base, skip parsing.
            continue;
        }
        let content_hash = sha256_bytes(&bytes);

        if let Some(mut cached) = cache
            .entries
            .read()
            .ok()
            .and_then(|m| m.get(&cache_key).cloned())
        {
            if cached.content_hash == content_hash {
                cached.mtime = mtime;
                cached.size = size;
                if let Ok(mut map) = cache.entries.write() {
                    map.insert(cache_key, cached.clone());
                }
                apply_cached_entry(&path, cached, &mut snap);
                continue;
            }
        }

        let source = String::from_utf8_lossy(&bytes);
        let entry = parse_single_overlay_file(
            &path,
            &source,
            mtime,
            size,
            content_hash,
            cfg,
            &intel_cfg.docs,
            registry,
            &md_extractor,
        );

        if let Ok(mut map) = cache.entries.write() {
            map.insert(cache_key, entry.clone());
        }
        apply_cached_entry(&path, entry, &mut snap);
    }

    Ok(snap)
}

#[allow(clippy::too_many_arguments)]
fn parse_single_overlay_file(
    path: &str,
    source: &str,
    mtime: Option<SystemTime>,
    size: u64,
    content_hash: [u8; 32],
    cfg: &AiraConfigSubset,
    docs_cfg: &intel_proto::DocsConfig,
    registry: &ParserRegistry,
    md_extractor: &DefaultMarkdownExtractor,
) -> CachedOverlayEntry {
    let code = if registry.supports_path(path) {
        registry.parse_file(path, source, None).ok()
    } else {
        None
    };

    let (docs, doc_bodies) = if is_markdown_path(path) {
        let (weight, retired) = resolve_doc_metadata(path, docs_cfg);
        let parsed = md_extractor
            .parse_markdown(path, source, weight, retired, None)
            .ok();
        let mut bodies = HashMap::new();
        if let Some(ref sections) = parsed {
            let lines: Vec<&str> = source.lines().collect();
            for sec in sections {
                let start = sec.start_line.saturating_sub(1) as usize;
                let end = (sec.end_line as usize).min(lines.len());
                if start < end {
                    bodies.insert(sec.slug.clone(), lines[start..end].join("\n"));
                }
            }
        }
        (parsed, bodies)
    } else {
        (None, HashMap::new())
    };

    let ledger = if is_ledger_path(path, cfg) {
        parse_ledger_file(path, source, cfg)
    } else {
        None
    };

    CachedOverlayEntry {
        mtime,
        size,
        content_hash,
        code,
        docs,
        doc_bodies,
        ledger,
    }
}

fn apply_cached_entry(path: &str, entry: CachedOverlayEntry, snap: &mut OverlaySnapshot) {
    if let Some(code) = entry.code {
        snap.code_files.insert(path.to_string(), code);
    }
    if let Some(docs) = entry.docs {
        snap.doc_files.insert(path.to_string(), docs);
    }
    for (slug, body) in entry.doc_bodies {
        snap.doc_bodies.insert((path.to_string(), slug), body);
    }
    if let Some(ledger) = entry.ledger {
        snap.ledger_entries.insert(ledger.id.clone(), ledger);
    }
}

pub fn is_markdown_path(path: &str) -> bool {
    let lower = path.to_ascii_lowercase();
    lower.ends_with(".md") || lower.ends_with(".markdown")
}

fn sha256_bytes(bytes: &[u8]) -> [u8; 32] {
    let mut hasher = Sha256::new();
    hasher.update(bytes);
    let out = hasher.finalize();
    let mut arr = [0u8; 32];
    arr.copy_from_slice(&out);
    arr
}
