//! Synchronous in-memory live worktree overlay shadowing base SQLite rows,
//! plus bounded `edges` JSON-stdio plugin execution.

use std::collections::{HashMap, HashSet};
use std::fs;
use std::io::{Read, Write};
use std::os::unix::fs::MetadataExt;
use std::path::Path;
use std::process::{Command, Stdio};
use std::sync::{Arc, Mutex, OnceLock};
use std::thread;
use std::time::{Duration, Instant, SystemTime};

use globset::{GlobBuilder, GlobSet, GlobSetBuilder};
use intel_parse::{
    resolve_doc_metadata, DefaultMarkdownExtractor, MarkdownExtractor, ParsedFile, ParserRegistry,
};
use intel_proto::{
    is_denied_secret_path, AiraConfigSubset, DocSection, EdgeRecord, EdgesPluginInput,
    EdgesPluginLine, IntelConfig, LedgerRecord, PluginMode, SymbolRecord,
    DEFAULT_PLUGIN_TIMEOUT_MS,
};
use rayon::prelude::*;

use crate::git;
use crate::ledger::{is_ledger_path, parse_ledger_file};
use crate::sqlite::{edge_record_dst_name, resolve_sync_threads};
use crate::{check_deadline, current_deadline, within_deadline_ms, StoreError, WorktreeScope};

const MAX_OVERLAY_FILE_BYTES: u64 = 4 * 1024 * 1024;
/// A file that changed this shortly before it was read can change again within one tick of the
/// file system's clock, and its stamp would not show that.
const SETTLED_AGE: Duration = Duration::from_secs(2);
/// How many parsed files the live states keep in memory. The state in use is always kept.
const MAX_LIVE_FILES: usize = 4096;
const MAX_PLUGIN_STDOUT_BYTES: usize = 16 * 1024 * 1024;

/// What tells one state of a file from another without reading it. The time is that of the last
/// change of the inode, which no program can set back.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct Stamp {
    changed: (i64, i64),
    inode: u64,
    size: u64,
}

impl Stamp {
    fn of(path: &Path) -> Option<Self> {
        let meta = fs::metadata(path).ok()?;
        Some(Self {
            changed: (meta.ctime(), meta.ctime_nsec()),
            inode: meta.ino(),
            size: meta.size(),
        })
    }

    fn is_settled(&self, now: SystemTime) -> bool {
        let changed = Duration::new(self.changed.0.max(0) as u64, self.changed.1 as u32);
        now.duration_since(SystemTime::UNIX_EPOCH)
            .is_ok_and(|now| now.checked_sub(changed) >= Some(SETTLED_AGE))
    }
}

/// What the index holds of one changed file.
#[derive(Debug, Default)]
struct LiveFile {
    code: Option<Arc<ParsedFile>>,
    docs: Option<Arc<Vec<DocSection>>>,
    doc_bodies: Arc<HashMap<String, String>>,
    ledger: Option<LedgerRecord>,
}

/// A changed path as it was read.
#[derive(Debug, Clone)]
struct LivePath {
    /// `None` if there was no file.
    stamp: Option<Stamp>,
    /// Whether an equal stamp means the same content.
    is_settled: bool,
    /// `None` if it is not indexed.
    file: Option<Arc<LiveFile>>,
}

/// The snapshot of one worktree and all that it was computed from.
#[derive(Debug)]
struct LiveState {
    base_sha: String,
    config_hash: [u8; 32],
    changes: git::WorktreeDiff,
    paths: HashMap<String, LivePath>,
    snapshot: Arc<OverlaySnapshot>,
}

impl LiveState {
    fn is_current(
        &self,
        base_sha: &str,
        config_hash: [u8; 32],
        changes: &git::WorktreeDiff,
        stamps: &[Option<Stamp>],
    ) -> bool {
        self.base_sha == base_sha
            && self.config_hash == config_hash
            && self.changes == *changes
            && self.snapshot.plugin_error.is_none()
            && changes.modified.iter().zip(stamps).all(|(path, stamp)| {
                let known = self.paths.get(path);
                known.is_some_and(|known| known.is_settled && known.stamp == *stamp)
            })
    }
}

type SharedState = Arc<Mutex<Option<LiveState>>>;

/// The live state of the worktrees that were asked about last. A request finds out what changed
/// since then, and only that is read again. covers: AIRA-431, AIRA-433
#[derive(Debug, Default)]
pub struct OverlayCache {
    /// The last used one first, each with the number of its parsed files.
    worktrees: Mutex<Vec<(String, usize, SharedState)>>,
}

impl OverlayCache {
    pub fn new() -> Self {
        Self::default()
    }

    /// The number of parsed files.
    pub fn len(&self) -> usize {
        let worktrees = self.worktrees.lock();
        worktrees.map_or(0, |all| all.iter().map(|(_, files, _)| files).sum())
    }

    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }

    fn state_of(&self, worktree_dir: &str) -> SharedState {
        let Ok(mut all) = self.worktrees.lock() else {
            return SharedState::default();
        };
        let known = all.iter().position(|(dir, _, _)| dir == worktree_dir);
        let used = match known {
            Some(at) => all.remove(at),
            None => (worktree_dir.to_string(), 0, SharedState::default()),
        };
        let state = Arc::clone(&used.2);
        all.insert(0, used);
        state
    }

    fn note_size(&self, worktree_dir: &str, files: usize) {
        let Ok(mut all) = self.worktrees.lock() else {
            return;
        };
        if let Some(own) = all.iter_mut().find(|(dir, _, _)| dir == worktree_dir) {
            own.1 = files;
        }
        let mut total = 0;
        let mut first = true;
        all.retain(|(_, files, _)| {
            total += files;
            std::mem::take(&mut first) || total <= MAX_LIVE_FILES
        });
    }
}

/// Materialized synchronous overlay snapshot for one RPC/query on `scope.worktree_dir`.
#[derive(Debug, Default)]
pub struct OverlaySnapshot {
    /// Changed paths with nothing to show in place of their base rows: deleted, or present but
    /// not indexed (excluded, denied, not a file, or a symlink out of the worktree).
    pub hidden_paths: HashSet<String>,
    pub modified_paths: HashSet<String>,
    pub code_files: HashMap<String, Arc<ParsedFile>>,
    pub doc_files: HashMap<String, Arc<Vec<DocSection>>>,
    /// The text of each section of a file, by its slug.
    pub doc_bodies: HashMap<String, Arc<HashMap<String, String>>>,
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

/// The live files of `scope.worktree_dir` that differ from `base_sha`. One `git status` and one
/// `stat` per changed file say whether the last snapshot still holds; else the files that
/// changed since then are parsed. covers: AIRA-431
pub fn compute_overlay(
    scope: &WorktreeScope,
    base_sha: &str,
    cfg: &AiraConfigSubset,
    config_hash: [u8; 32],
    cache: &OverlayCache,
) -> Result<Arc<OverlaySnapshot>, StoreError> {
    let wt = Path::new(&scope.worktree_dir);
    let Ok(wt_canon) = fs::canonicalize(wt) else {
        return Ok(Arc::default());
    };

    let changes = git::worktree_changes_against_base(wt, base_sha)?;
    let now = SystemTime::now();
    let stamps: Vec<Option<Stamp>> = changes
        .modified
        .iter()
        .map(|path| Stamp::of(&wt.join(path)))
        .collect();
    let shared = cache.state_of(&scope.worktree_dir);
    let mut state = shared
        .lock()
        .map_err(|_| StoreError::Backend("overlay state mutex poisoned".to_string()))?;
    if let Some(last) = state.as_ref() {
        if last.is_current(base_sha, config_hash, &changes, &stamps) {
            return Ok(Arc::clone(&last.snapshot));
        }
    }

    let intel_cfg = cfg.intel.clone().unwrap_or_default();
    let excludes = build_exclude_globset(&intel_cfg.exclude_globs);
    let registry = ParserRegistry::from_config(&intel_cfg)?;
    let last = state.take().filter(|last| last.config_hash == config_hash);
    let deadline = current_deadline();
    let read = |(path, stamp): (&String, &Option<Stamp>)| -> Option<LivePath> {
        let known = last.as_ref().and_then(|last| last.paths.get(path));
        if let Some(known) = known.filter(|known| known.is_settled && known.stamp == *stamp) {
            return Some(known.clone());
        }
        if deadline.is_some_and(|at| Instant::now() >= at) {
            return None;
        }
        let found = resolve_overlay_file(wt, &wt_canon, &excludes, path);
        Some(LivePath {
            stamp: *stamp,
            is_settled: stamp.is_none_or(|stamp| stamp.is_settled(now)),
            file: found.map(|(file, meta)| {
                let is_small = meta.len() <= MAX_OVERLAY_FILE_BYTES;
                let bytes = is_small.then(|| fs::read(file).ok()).flatten();
                // A binary file only hides its base rows.
                let bytes = bytes.filter(|b| !b.iter().take(8192).any(|&b| b == 0));
                let parse = |b: Vec<u8>| parse_live_file(path, &b, cfg, &intel_cfg, &registry);
                Arc::new(bytes.map(parse).unwrap_or_default())
            }),
        })
    };
    let read_all = || -> Vec<Option<LivePath>> {
        let changed = changes.modified.par_iter().zip(&stamps);
        changed.map(read).collect()
    };
    // Bounded like the index build: a request must not take all processors.
    let pool = rayon::ThreadPoolBuilder::new()
        .num_threads(resolve_sync_threads())
        .build();
    let live = match pool {
        Ok(pool) => pool.install(read_all),
        Err(_) => read_all(),
    };

    let mut state_then = LiveState {
        base_sha: base_sha.to_string(),
        config_hash,
        paths: HashMap::new(),
        snapshot: Arc::default(),
        changes,
    };
    if live.iter().any(Option::is_none) {
        // The next request goes on from here: it finds that paths are missing.
        let read = state_then.changes.modified.iter().cloned().zip(live);
        state_then.paths = read
            .filter_map(|(path, live)| Some((path, live?)))
            .collect();
        *state = Some(state_then);
        return Err(StoreError::DeadlineExceeded);
    }
    let live: Vec<LivePath> = live.into_iter().flatten().collect();
    let changes = &state_then.changes;

    let mut snap = OverlaySnapshot::default();
    // Every path of the base that changed hides its base rows, also when it is not indexed.
    snap.hidden_paths.extend(changes.deleted.iter().cloned());
    let mut indexed: Vec<String> = Vec::new();
    for (path, live) in changes.modified.iter().zip(&live) {
        let Some(file) = &live.file else {
            if !changes.added.contains(path) {
                snap.hidden_paths.insert(path.clone());
            }
            continue;
        };
        snap.modified_paths.insert(path.clone());
        indexed.push(path.clone());
        if let Some(code) = &file.code {
            snap.code_files.insert(path.clone(), Arc::clone(code));
        }
        if let Some(docs) = &file.docs {
            snap.doc_files.insert(path.clone(), Arc::clone(docs));
            let bodies = Arc::clone(&file.doc_bodies);
            snap.doc_bodies.insert(path.clone(), bodies);
        }
        if let Some(ledger) = &file.ledger {
            let id = ledger.id.clone();
            snap.ledger_entries.insert(id, ledger.clone());
        }
    }

    // Run `edges` plugin in delta mode for modified worktree files so dirty edits
    // immediately update plugin-contributed edges (mesh_calls, contract_binds, etc.).
    // On failure, record `plugin_error` so base plugin edges are preserved rather than wiped.
    if !indexed.is_empty() {
        if let Some(ref argv) = intel_cfg.plugins.edges {
            match run_edges_plugin(argv, wt, &indexed, PluginMode::Delta) {
                Ok(edges) => snap.plugin_edges = edges,
                Err(err) => snap.plugin_error = Some(err),
            }
        }
    }

    let snapshot = Arc::new(snap);
    let parsed = snapshot.code_files.len() + snapshot.doc_files.len();
    state_then.paths = changes.modified.iter().cloned().zip(live).collect();
    state_then.snapshot = Arc::clone(&snapshot);
    *state = Some(state_then);
    drop(state);
    cache.note_size(&scope.worktree_dir, parsed);
    Ok(snapshot)
}

fn parse_live_file(
    path: &str,
    bytes: &[u8],
    cfg: &AiraConfigSubset,
    intel_cfg: &IntelConfig,
    registry: &ParserRegistry,
) -> LiveFile {
    let source = String::from_utf8_lossy(bytes);
    let mut live = LiveFile::default();
    if registry.supports_path(path) {
        let code = registry.parse_file(path, &source, None).ok();
        live.code = code.map(Arc::new);
    }
    if is_markdown_path(path) {
        let (weight, retired) = resolve_doc_metadata(path, &intel_cfg.docs);
        let sections =
            DefaultMarkdownExtractor.parse_markdown(path, &source, weight, retired, None);
        if let Ok(sections) = sections {
            let lines: Vec<&str> = source.lines().collect();
            let body = |sec: &DocSection| {
                let start = sec.start_line.saturating_sub(1) as usize;
                let end = (sec.end_line as usize).min(lines.len());
                let text = lines.get(start..end).filter(|text| !text.is_empty())?;
                Some((sec.slug.clone(), text.join("\n")))
            };
            live.doc_bodies = Arc::new(sections.iter().filter_map(body).collect());
            live.docs = Some(Arc::new(sections));
        }
    }
    if is_ledger_path(path, cfg) {
        live.ledger = parse_ledger_file(path, &source, cfg);
    }
    live
}

pub fn is_markdown_path(path: &str) -> bool {
    let lower = path.to_ascii_lowercase();
    lower.ends_with(".md") || lower.ends_with(".markdown")
}

#[cfg(test)]
mod tests {
    use super::*;

    // verifies: AIRA-431
    #[test]
    fn a_file_is_settled_when_its_last_change_is_long_enough_ago() {
        let stamp = Stamp {
            changed: (1_000, 0),
            inode: 1,
            size: 1,
        };
        let at = |ms| SystemTime::UNIX_EPOCH + Duration::from_millis(ms);
        assert!(!stamp.is_settled(at(1_001_999)));
        assert!(stamp.is_settled(at(1_002_000)));
        // A clock that was set back proves nothing.
        assert!(!stamp.is_settled(at(999_000)));
    }

    /// Two edits within one tick of the clock give one stamp.
    // verifies: AIRA-431
    #[test]
    fn a_state_with_a_file_that_was_not_settled_is_not_current() {
        let stamp = Some(Stamp {
            changed: (1_000, 0),
            inode: 1,
            size: 1,
        });
        let changes = git::WorktreeDiff {
            modified: vec!["a.py".to_string()],
            ..Default::default()
        };
        for is_settled in [true, false] {
            let known = LivePath {
                stamp,
                is_settled,
                file: None,
            };
            let state = LiveState {
                base_sha: "base".to_string(),
                config_hash: [0; 32],
                changes: changes.clone(),
                paths: HashMap::from([("a.py".to_string(), known)]),
                snapshot: Arc::default(),
            };
            let is_current = state.is_current("base", [0; 32], &changes, &[stamp]);
            assert_eq!(is_current, is_settled);
        }
    }

    // verifies: AIRA-431
    #[test]
    fn the_worktrees_used_last_stay_within_the_limit() {
        let cache = OverlayCache::new();
        for (dir, files) in [("a", 3_000), ("b", 1_000), ("c", 1_000)] {
            cache.state_of(dir);
            cache.note_size(dir, files);
        }
        assert_eq!(cache.len(), 2_000);
        // The one in use is kept, whatever its size.
        cache.state_of("b");
        cache.note_size("b", 2 * MAX_LIVE_FILES);
        assert_eq!(cache.len(), 2 * MAX_LIVE_FILES);
    }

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
