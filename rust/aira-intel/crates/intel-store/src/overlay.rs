//! Synchronous in-memory live worktree overlay shadowing base SQLite rows,
//! plus bounded `edges` JSON-stdio plugin execution.

use std::collections::{HashMap, HashSet};
use std::fs;
use std::io::{Read, Write};
use std::path::Path;
use std::process::{Command, Stdio};
use std::sync::{Arc, OnceLock, RwLock};
use std::thread;
use std::time::{Duration, Instant, SystemTime};

use globset::{GlobBuilder, GlobSet, GlobSetBuilder};
use intel_parse::{
    resolve_doc_metadata, DefaultMarkdownExtractor, MarkdownExtractor, ParsedFile, ParserRegistry,
};
use intel_proto::{
    is_denied_secret_path, AiraConfigSubset, DocSection, EdgeRecord, EdgesPluginInput,
    EdgesPluginLine, LedgerRecord, PluginMode, SymbolRecord, DEFAULT_PLUGIN_TIMEOUT_MS,
};
use sha2::{Digest, Sha256};

use crate::git;
use crate::ledger::{is_ledger_path, parse_ledger_file};
use crate::sqlite::edge_record_dst_name;
use crate::{check_deadline, within_deadline_ms, StoreError, WorktreeScope};

const MAX_OVERLAY_FILE_BYTES: u64 = 4 * 1024 * 1024;
const MTIME_FAST_PATH_AGE: Duration = Duration::from_secs(2);
const MAX_OVERLAY_CACHE_ENTRIES: usize = 512;
const MAX_PLUGIN_STDOUT_BYTES: usize = 16 * 1024 * 1024;

#[derive(Debug, Clone)]
pub struct CachedOverlayEntry {
    pub mtime: Option<SystemTime>,
    pub size: u64,
    pub content_hash: [u8; 32],
    pub config_hash: [u8; 32],
    pub code: Option<ParsedFile>,
    pub docs: Option<Vec<DocSection>>,
    pub doc_bodies: HashMap<String, String>,
    pub ledger: Option<LedgerRecord>,
}

/// Bounded thread-safe cache of parsed dirty/untracked/branch overlay files
/// keyed by `(worktree_dir, relative_path)` and validated by `.aira/config` hash.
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

    fn insert_bounded(&self, key: (String, String), entry: CachedOverlayEntry) {
        if let Ok(mut map) = self.entries.write() {
            if map.len() >= MAX_OVERLAY_CACHE_ENTRIES && !map.contains_key(&key) {
                // Evict half the table deterministically to keep memory bounded.
                let drop_count = map.len() / 2;
                let keys_to_drop: Vec<(String, String)> =
                    map.keys().take(drop_count).cloned().collect();
                for k in keys_to_drop {
                    map.remove(&k);
                }
            }
            map.insert(key, entry);
        }
    }
}

/// Materialized synchronous overlay snapshot for one RPC/query on `scope.worktree_dir`.
#[derive(Debug, Default)]
pub struct OverlaySnapshot {
    /// Changed paths with nothing to show in place of their base rows: deleted, or present but
    /// not indexed (excluded, denied, not a file, or a symlink out of the worktree).
    pub hidden_paths: HashSet<String>,
    pub modified_paths: HashSet<String>,
    pub code_files: HashMap<String, ParsedFile>,
    pub doc_files: HashMap<String, Vec<DocSection>>,
    pub doc_bodies: HashMap<(String, String), String>,
    pub ledger_entries: HashMap<String, LedgerRecord>,
    pub plugin_edges: Vec<EdgeRecord>,
    pub plugin_error: Option<String>,
    /// Built at the first lookup. A reply makes hundreds of lookups, and a scan of every live
    /// symbol and edge for each of them was most of the time of a checkout with many changes.
    lookup: OnceLock<LiveLookup>,
}

/// Where the live symbols and edges are: the file and the position in its list.
#[derive(Debug, Default)]
struct LiveLookup {
    /// By id, qualified name and name.
    symbols: HashMap<String, Vec<(Arc<str>, usize)>>,
    edges_from: HashMap<String, Vec<(Arc<str>, usize)>>,
    /// By destination and by the last name in it.
    edges_to: HashMap<String, Vec<(Arc<str>, usize)>>,
}

impl OverlaySnapshot {
    fn lookup(&self) -> &LiveLookup {
        fn add(
            map: &mut HashMap<String, Vec<(Arc<str>, usize)>>,
            keys: &[&str],
            at: (&Arc<str>, usize),
        ) {
            for (i, key) in keys.iter().enumerate() {
                if !keys[..i].contains(key) {
                    let places = map.entry((*key).to_string()).or_default();
                    places.push((Arc::clone(at.0), at.1));
                }
            }
        }
        self.lookup.get_or_init(|| {
            let mut found = LiveLookup::default();
            for (path, file) in &self.code_files {
                let path: Arc<str> = Arc::from(path.as_str());
                for (i, sym) in file.symbols.iter().enumerate() {
                    let keys = [&*sym.id, &*sym.qualified_name, &*sym.name];
                    add(&mut found.symbols, &keys, (&path, i));
                }
                for (i, edge) in file.edges.iter().enumerate() {
                    add(&mut found.edges_from, &[&*edge.src], (&path, i));
                    let name = edge_record_dst_name(edge);
                    add(&mut found.edges_to, &[&*edge.dst, &*name], (&path, i));
                }
            }
            found
        })
    }

    /// The live symbols with this id, qualified name or name.
    pub fn symbols_named(&self, key: &str) -> impl Iterator<Item = &SymbolRecord> {
        let places = self.lookup().symbols.get(key).into_iter().flatten();
        places.map(|(path, i)| &self.code_files[&**path].symbols[*i])
    }

    pub fn edges_from(&self, src: &str) -> impl Iterator<Item = &EdgeRecord> {
        let places = self.lookup().edges_from.get(src).into_iter().flatten();
        places.map(|(path, i)| &self.code_files[&**path].edges[*i])
    }

    /// The live edges whose destination, or the last name in it, is one of `keys`.
    pub fn edges_to(&self, keys: &[&str]) -> Vec<&EdgeRecord> {
        let mut places: Vec<_> = keys
            .iter()
            .filter_map(|key| self.lookup().edges_to.get(*key))
            .flatten()
            .collect();
        places.sort();
        places.dedup();
        let edges = places.into_iter();
        edges
            .map(|(path, i)| &self.code_files[&**path].edges[*i])
            .collect()
    }

    /// Total distinct paths in the worktree that differ from `base_sha`.
    pub fn overlay_files(&self) -> usize {
        self.hidden_paths.len() + self.modified_paths.len()
    }

    /// Returns true if `path`'s base SQLite rows must be shadowed (hidden or modified).
    pub fn shadows_path(&self, path: &str) -> bool {
        self.hidden_paths.contains(path) || self.modified_paths.contains(path)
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

/// Resolves `<wt>/<rel_path>` only when it is a file that is not excluded, not a denied secret
/// file, and not a symlink escaping `wt_canon` or resolving to a denied secret file inside it.
fn resolve_overlay_file(
    wt: &Path,
    wt_canon: &Path,
    excludes: &GlobSet,
    rel_path: &str,
) -> Option<(std::path::PathBuf, fs::Metadata)> {
    if excludes.is_match(rel_path)
        || rel_path.is_empty()
        || rel_path.contains('\0')
        || is_denied_secret_path(Path::new(rel_path))
    {
        return None;
    }
    let abs = wt.join(rel_path);
    let canon = fs::canonicalize(&abs).ok()?;
    let rel_within_wt = canon.strip_prefix(wt_canon).ok()?;
    if is_denied_secret_path(rel_within_wt) {
        return None;
    }
    let meta = fs::metadata(&canon).ok()?;
    if !meta.is_file() {
        return None;
    }
    Some((canon, meta))
}

/// Counts the paths of [`compute_overlay`] without reading any file, used by `index_state`.
pub fn count_overlay_files(
    scope: &WorktreeScope,
    base_sha: &str,
    excludes: &GlobSet,
) -> Result<usize, StoreError> {
    let wt = Path::new(&scope.worktree_dir);
    if !wt.exists() {
        return Ok(0);
    }
    let Ok(wt_canon) = fs::canonicalize(wt) else {
        return Ok(0);
    };
    let diff = git::worktree_changes_against_base(wt, base_sha)?;
    let modified = diff.modified.iter().filter(|p| {
        !diff.added.contains(*p) || resolve_overlay_file(wt, &wt_canon, excludes, p).is_some()
    });
    Ok(modified.count() + diff.deleted.len())
}

/// Invokes a configured `intel.plugins.edges` JSON-stdio plugin in `Full` or `Delta` mode
/// with strict wall-clock timeout and non-deadlocking stdio threads.
///
/// Returns `Err` on empty argv, spawn error, timeout, non-zero exit status, or invalid
/// NDJSON stdout lines so callers can preserve prior stored plugin edges instead of
/// silently treating failures as zero edges.
pub fn run_edges_plugin(
    argv: &[String],
    worktree_dir: &Path,
    changed_files: &[String],
    mode: PluginMode,
) -> Result<Vec<EdgeRecord>, String> {
    if argv.is_empty() || argv[0].trim().is_empty() {
        return Err("edges plugin argv is empty".to_string());
    }
    let input = EdgesPluginInput {
        worktree_dir: worktree_dir.display().to_string(),
        changed_files: changed_files.to_vec(),
        mode,
    };
    let payload = serde_json::to_vec(&input)
        .map_err(|e| format!("failed to serialize edges plugin input: {e}"))?;

    let mut child = Command::new(&argv[0])
        .args(&argv[1..])
        .current_dir(worktree_dir)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .env("PYTHONDONTWRITEBYTECODE", "1")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|e| format!("failed to spawn edges plugin {:?}: {e}", argv[0]))?;

    let stdin_handle = child.stdin.take().map(|mut stdin| {
        thread::spawn(move || {
            let _ = stdin.write_all(&payload);
            let _ = stdin.write_all(b"\n");
        })
    });

    let stdout_handle = child.stdout.take().map(|stdout| {
        thread::spawn(move || {
            let mut buf = Vec::new();
            let _ = stdout
                .take(MAX_PLUGIN_STDOUT_BYTES as u64)
                .read_to_end(&mut buf);
            buf
        })
    });

    let stderr_handle = child.stderr.take().map(|stderr| {
        thread::spawn(move || {
            let mut buf = Vec::new();
            let _ = stderr.take(64 * 1024).read_to_end(&mut buf);
            buf
        })
    });

    let timeout_ms = within_deadline_ms(DEFAULT_PLUGIN_TIMEOUT_MS);
    let deadline = Instant::now() + Duration::from_millis(timeout_ms);
    enum WaitOutcome {
        Exited(std::process::ExitStatus),
        WaitErr(String),
    }
    let wait_outcome = loop {
        match child.try_wait() {
            Ok(Some(status)) => break WaitOutcome::Exited(status),
            Ok(None) => {
                if Instant::now() >= deadline {
                    let _ = child.kill();
                    let _ = child.wait();
                    let _ = check_deadline();
                    // The reader threads are left alone: a grandchild can still hold the pipes.
                    return Err(format!(
                        "edges plugin {:?} timed out after {timeout_ms}ms",
                        argv[0]
                    ));
                }
                thread::sleep(Duration::from_millis(10));
            }
            Err(e) => break WaitOutcome::WaitErr(e.to_string()),
        }
    };

    if let Some(h) = stdin_handle {
        let _ = h.join();
    }
    let stderr_bytes = stderr_handle
        .and_then(|h| h.join().ok())
        .unwrap_or_default();
    let stdout_bytes = stdout_handle
        .and_then(|h| h.join().ok())
        .unwrap_or_default();

    match wait_outcome {
        WaitOutcome::WaitErr(e) => {
            return Err(format!("edges plugin {:?} wait failed: {e}", argv[0]));
        }
        WaitOutcome::Exited(status) if !status.success() => {
            let stderr_msg = String::from_utf8_lossy(&stderr_bytes);
            let excerpt: String = stderr_msg.trim().chars().take(240).collect();
            return if excerpt.is_empty() {
                Err(format!("edges plugin {:?} exited with {status}", argv[0]))
            } else {
                Err(format!(
                    "edges plugin {:?} exited with {status}: {excerpt}",
                    argv[0]
                ))
            };
        }
        WaitOutcome::Exited(_) => {}
    }

    let stdout = String::from_utf8_lossy(&stdout_bytes);
    let mut edges = Vec::new();
    for (idx, line) in stdout.lines().enumerate() {
        let trimmed = line.trim();
        if trimmed.is_empty() {
            continue;
        }
        let parsed = serde_json::from_str::<EdgesPluginLine>(trimmed).map_err(|e| {
            format!(
                "edges plugin {:?} emitted invalid JSON on line {}: {e}",
                argv[0],
                idx + 1
            )
        })?;
        edges.push(EdgeRecord::from(parsed));
    }
    Ok(edges)
}

/// Synchronously inspects `scope.worktree_dir` against `base_sha`, parsing ONLY
/// changed/dirty/untracked files (with mtime/size + content-hash + config-hash caching).
pub fn compute_overlay(
    scope: &WorktreeScope,
    base_sha: &str,
    cfg: &AiraConfigSubset,
    config_hash: [u8; 32],
    registry: &ParserRegistry,
    excludes: &GlobSet,
    cache: &OverlayCache,
) -> Result<OverlaySnapshot, StoreError> {
    let wt = Path::new(&scope.worktree_dir);
    if !wt.exists() {
        return Ok(OverlaySnapshot::default());
    }
    let Ok(wt_canon) = fs::canonicalize(wt) else {
        return Ok(OverlaySnapshot::default());
    };

    let diff = git::worktree_changes_against_base(wt, base_sha)?;
    let mut snap = OverlaySnapshot::default();

    // Every path of the base that changed hides its base rows, also when it is not indexed.
    snap.hidden_paths.extend(diff.deleted);

    let intel_cfg = cfg.intel.clone().unwrap_or_default();
    let md_extractor = DefaultMarkdownExtractor;
    let now = SystemTime::now();
    let mut modified_list: Vec<String> = Vec::new();

    for path in diff.modified {
        let Some((canon_abs, meta)) = resolve_overlay_file(wt, &wt_canon, excludes, &path) else {
            // Never read, parsed, or handed to plugins.
            if !diff.added.contains(&path) {
                snap.hidden_paths.insert(path);
            }
            continue;
        };

        snap.modified_paths.insert(path.clone());
        modified_list.push(path.clone());
        let size = meta.len();
        if size > MAX_OVERLAY_FILE_BYTES {
            continue;
        }
        let mtime = meta.modified().ok();
        let cache_key = (scope.worktree_dir.clone(), path.clone());

        // Fast path: if mtime + size + config_hash match AND mtime is older than 2 seconds,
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
            if cached.size == size
                && cached.mtime == mtime
                && cached.config_hash == config_hash
                && mtime_is_settled
            {
                apply_cached_entry(&path, cached, &mut snap);
                continue;
            }
        }

        // Read file bytes from the canonicalized in-worktree path and check SHA-256 content hash
        // + config hash so rapid same-second edits or `.aira/config` edits are never served stale.
        let Ok(bytes) = fs::read(&canon_abs) else {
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
            if cached.content_hash == content_hash && cached.config_hash == config_hash {
                cached.mtime = mtime;
                cached.size = size;
                cache.insert_bounded(cache_key, cached.clone());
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
            config_hash,
            cfg,
            &intel_cfg.docs,
            registry,
            &md_extractor,
        );

        cache.insert_bounded(cache_key, entry.clone());
        apply_cached_entry(&path, entry, &mut snap);
    }

    // Run `edges` plugin in delta mode for modified worktree files so dirty edits
    // immediately update plugin-contributed edges (mesh_calls, contract_binds, etc.).
    // On failure, record `plugin_error` so base plugin edges are preserved rather than wiped.
    if !modified_list.is_empty() {
        if let Some(ref argv) = intel_cfg.plugins.edges {
            match run_edges_plugin(argv, wt, &modified_list, PluginMode::Delta) {
                Ok(edges) => snap.plugin_edges = edges,
                Err(err) => snap.plugin_error = Some(err),
            }
        }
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
    config_hash: [u8; 32],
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
        config_hash,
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn edges_plugin_sets_safe_child_env_defaults() {
        let argv = vec![
            "sh".to_string(),
            "-c".to_string(),
            r#"cat >/dev/null; printf '{"src":"%s","dst":"%s","kind":"%s","file":"a.py","line":1}\n' "$GIT_OPTIONAL_LOCKS" "$GIT_TERMINAL_PROMPT" "$PYTHONDONTWRITEBYTECODE""#.to_string(),
        ];
        let edges = run_edges_plugin(&argv, Path::new("."), &[], PluginMode::Delta)
            .expect("plugin succeeds");
        assert_eq!(edges.len(), 1);
        assert_eq!(edges[0].src, "0");
        assert_eq!(edges[0].dst, "0");
        assert_eq!(edges[0].kind, "1");
    }

    #[test]
    fn edges_plugin_returns_err_on_nonzero_exit_or_malformed_json() {
        let fail_argv = vec![
            "sh".to_string(),
            "-c".to_string(),
            "cat >/dev/null; echo 'plugin boom' >&2; exit 2".to_string(),
        ];
        let err = run_edges_plugin(&fail_argv, Path::new("."), &[], PluginMode::Full).unwrap_err();
        assert!(
            err.contains("plugin boom"),
            "expected stderr in error: {err}"
        );

        let bad_json_argv = vec![
            "sh".to_string(),
            "-c".to_string(),
            "cat >/dev/null; echo 'not-json'".to_string(),
        ];
        let jerr =
            run_edges_plugin(&bad_json_argv, Path::new("."), &[], PluginMode::Full).unwrap_err();
        assert!(jerr.contains("invalid JSON"), "expected JSON error: {jerr}");
    }
}
