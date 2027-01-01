//! What a target names: a file, a directory, lines of a file, or one symbol. covers: AIRA-430

use std::cmp::Reverse;
use std::path::Path;

use globset::GlobSet;
use intel_proto::{split_identifier_tokens, IntelConfig, SymbolKind, SymbolRecord};
use intel_store::{overlay::build_exclude_globset, trailing_ident_segment, IndexStore};
use intel_store::{StoreError, WorktreeScope};

use crate::refs::Scan;
use crate::util::{
    is_denied_secret_path_in_worktree, is_test_path, normalize_rel_path, resolve_worktree_path,
};
use crate::ToolError;

const MAX_LISTED_CANDIDATES: usize = 12;
const MAX_NEAREST: usize = 5;

/// Resolves every name an operation takes, in the caller's worktree.
pub struct Names<'a> {
    pub store: &'a dyn IndexStore,
    pub scope: &'a WorktreeScope,
    pub cfg: &'a IntelConfig,
    excludes: GlobSet,
}

/// What of the file `Resolved::path` was named.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Part {
    File,
    Directory,
    /// Lines that are not exactly one symbol.
    Lines(u32, u32),
    Symbol,
}

pub struct Resolved {
    pub path: String,
    pub part: Part,
    /// All symbols of a file, none of a directory, those of the lines, or the symbol.
    pub symbols: Vec<SymbolRecord>,
    /// The lines that were asked for.
    pub lines: Option<(u32, u32)>,
}

/// `path:line kind name`, the form in which candidates and hits are listed.
pub fn place(sym: &SymbolRecord) -> String {
    let (file, line, kind) = (&sym.file, sym.start_line, kind_of(sym));
    format!("{file}:{line} {kind} {}", name_in_file(sym))
}

pub fn kind_of(sym: &SymbolRecord) -> &'static str {
    match sym.kind {
        SymbolKind::Other if sym.name.starts_with("impl") => "impl",
        SymbolKind::Other if sym.parent_symbol.is_some() => "member",
        kind => kind.as_str(),
    }
}

/// The qualified name without the path that some indexers put before it.
pub fn name_in_file(sym: &SymbolRecord) -> &str {
    let name = sym.qualified_name.strip_prefix(sym.file.as_str());
    name.and_then(|name| name.strip_prefix("::"))
        .unwrap_or(&sym.qualified_name)
}

pub fn is_test_symbol(sym: &SymbolRecord) -> bool {
    sym.is_test || is_test_path(&sym.file)
}

/// The parts of a name, the last one first. `Type.method` and `Type::method` are the same name.
fn segments(name: &str) -> impl Iterator<Item = &str> {
    name.rsplit(['.', ':']).filter(|part| !part.is_empty())
}

/// `path:12` or `path:12-40`.
fn split_lines(raw: &str) -> Option<(&str, u32, Option<u32>)> {
    let (path, lines) = raw.rsplit_once(':')?;
    let (start, end) = match lines.split_once('-') {
        Some((start, end)) => (start, Some(end.parse().ok()?)),
        None => (lines, None),
    };
    (!path.ends_with(':')).then_some((path, start.parse().ok()?, end))
}

impl<'a> Names<'a> {
    pub fn new(store: &'a dyn IndexStore, scope: &'a WorktreeScope, cfg: &'a IntelConfig) -> Self {
        Self {
            store,
            scope,
            cfg,
            excludes: build_exclude_globset(&cfg.exclude_globs),
        }
    }

    /// The excluded globs for git, without those that git reads in another way.
    pub fn excluding_pathspecs(&self) -> impl Iterator<Item = String> + '_ {
        let globs = self.cfg.exclude_globs.iter().map(|glob| glob.trim());
        // Without a wildcard, a pathspec is also a directory; one outside the worktree is an error.
        let globs = globs
            .filter(|glob| glob.contains('*') && !glob.starts_with('/') && !glob.contains(".."));
        globs.map(|glob| format!(":(top,exclude){glob}"))
    }

    fn worktree(&self) -> &'a Path {
        Path::new(&self.scope.worktree_dir)
    }

    pub fn is_excluded(&self, path: &str) -> bool {
        self.excludes.is_match(path)
    }

    /// Every form that a reply prints is accepted: `path`, `path:line`, `path:start-end`,
    /// `path::Name` with or without `#L<line>`; and a name or the end of a qualified name.
    pub fn resolve(&self, raw: &str) -> Result<Resolved, ToolError> {
        let raw = raw.trim();
        if raw.is_empty() {
            return Err(ToolError::InvalidArgument("empty target".to_string()));
        }
        if let Some(found) = self.path(raw)? {
            return Ok(found);
        }
        if let Some((path, start, end)) = split_lines(raw) {
            if let Some(file) = self.path(path)? {
                return lines_of(raw, file, start, end);
            }
        }
        let (file, name) = match raw.split_once("::") {
            Some((file, name)) => (file, name),
            None => (raw, ""),
        };
        if !name.is_empty() {
            if let Some(file) = self.path(file)? {
                let found = match self.in_file(&file, name)? {
                    Some(sym) => Some(sym),
                    None => self.member(name, Some(&file.path))?,
                };
                let sym = found.ok_or_else(|| self.not_found(raw, name, &file.path))?;
                return Ok(symbol(sym));
            }
        }
        if file.contains(['/', '\\']) {
            let nearest = self.store.find_files(self.scope, file, MAX_NEAREST);
            return Err(not_found(raw, nearest?));
        }
        self.symbol(raw).map(symbol)
    }

    /// The symbol of `file` with the id `<path>::<name>`, or else the one with this name.
    pub fn in_file(&self, file: &Resolved, name: &str) -> Result<Option<SymbolRecord>, ToolError> {
        let id = format!("{}::{name}", file.path);
        if let Some(sym) = file.symbols.iter().find(|sym| sym.id == id) {
            return Ok(Some(sym.clone()));
        }
        self.one_of(file.symbols.clone(), name)
    }

    /// The path of the directory at `raw`.
    pub fn directory(&self, raw: &str) -> Result<String, ToolError> {
        let found = self.path(raw)?.filter(|at| at.part == Part::Directory);
        let missing = || ToolError::NotFound(format!("no directory `{raw}` in the worktree"));
        found.map(|at| at.path).ok_or_else(missing)
    }

    /// The refusal of a directory where a file or a symbol is wanted. A symbol of the same name
    /// is listed in it, since the bare name does not reach that.
    pub fn is_a_directory(&self, raw: &str) -> ToolError {
        let mut message = format!("`{raw}` is a directory: list it with operation `outline`");
        if let Some(symbols) = self.same_name(raw) {
            message.push_str(&format!("; {symbols}"));
        }
        ToolError::InvalidArgument(message)
    }

    /// The symbols with the name of the directory `raw`.
    pub fn same_name(&self, raw: &str) -> Option<String> {
        match self.symbol(raw) {
            Ok(sym) => Some(format!("the symbol is:\n{}", place(&sym))),
            Err(ToolError::Ambiguous(symbols)) => Some(symbols),
            Err(_) => None,
        }
    }

    /// The one symbol of the repository with this name.
    fn symbol(&self, name: &str) -> Result<SymbolRecord, ToolError> {
        let mut named = self.store.symbols_named(self.scope, name)?;
        let last = segments(name).next().unwrap_or(name);
        if last != name {
            named.extend(self.store.symbols_named(self.scope, last)?);
        }
        let found = match self.one_of(named, name)? {
            Some(sym) => Some(sym),
            None => self.member(name, None)?,
        };
        found.ok_or_else(|| self.not_found(name, name, ""))
    }

    /// The field, variant or method without a body of this name. The index has none of them, so
    /// they are looked for in the files.
    fn member(&self, name: &str, file: Option<&str>) -> Result<Option<SymbolRecord>, ToolError> {
        let last = segments(name).next().unwrap_or(name);
        let is_word = last.chars().all(|c| c.is_alphanumeric() || c == '_');
        if !is_word || last.is_empty() {
            return Ok(None);
        }
        let mut found =
            Scan::of(self, last, |path| file.is_none_or(|file| file == path))?.members();
        found.retain(|sym| sym.name == last);
        self.one_of(found, name)
    }

    /// The only one of `candidates` whose qualified name ends in `name`. A test counts only if
    /// nothing else has the name.
    fn one_of(
        &self,
        mut candidates: Vec<SymbolRecord>,
        name: &str,
    ) -> Result<Option<SymbolRecord>, ToolError> {
        candidates.retain(|sym| !self.is_excluded(&sym.file));
        candidates.retain(|sym| {
            let mut own = segments(name_in_file(sym));
            segments(name).all(|part| own.next() == Some(part))
        });
        candidates
            .sort_by_cached_key(|sym| (is_test_symbol(sym), sym.file.clone(), sym.start_line));
        candidates.dedup_by(|a, b| a.id == b.id);
        let production = candidates.iter().filter(|s| !is_test_symbol(s)).count();
        if production == 1 || candidates.len() <= 1 {
            return Ok(candidates.into_iter().next());
        }
        let mut message = format!(
            "`{name}` names {} symbols; ask for one of them by `path:line` or `path::Type.name`:",
            candidates.len()
        );
        for sym in candidates.iter().take(MAX_LISTED_CANDIDATES) {
            message.push('\n');
            message.push_str(&place(sym));
        }
        if candidates.len() > MAX_LISTED_CANDIDATES {
            let more = candidates.len() - MAX_LISTED_CANDIDATES;
            message.push_str(&format!("\nand {more} more"));
        }
        Err(ToolError::Ambiguous(message))
    }

    /// The file or directory at `raw`, if there is one.
    fn path(&self, raw: &str) -> Result<Option<Resolved>, ToolError> {
        let worktree = self.worktree();
        let canonical = std::fs::canonicalize(worktree).ok();
        // Only the file part of an id can be a secret file: `Store.key` is a method.
        let file = raw.split_once("::").map_or(raw, |(file, _)| file);
        if is_denied_secret_path_in_worktree(worktree, canonical.as_deref(), Path::new(file)) {
            return Err(ToolError::InvalidArgument(format!(
                "refusing to inspect sensitive secret/key file `{raw}`"
            )));
        }
        if raw.is_empty() || raw.contains("::") {
            return Ok(None);
        }
        let path = normalize_rel_path(worktree, raw);
        let exists = worktree.join(&path).symlink_metadata().is_ok();
        if exists || raw.starts_with('/') || raw.contains("..") {
            resolve_worktree_path(worktree, raw)?;
        }
        if (exists || path.contains('/'))
            && (self.is_excluded(&path) || self.is_excluded(&format!("{path}/_")))
        {
            return Err(ToolError::NotFound(format!(
                "`{path}` is excluded from the index by `intel.exclude_globs` in .aira/config"
            )));
        }
        if worktree.join(&path).is_dir() {
            return Ok(Some(Resolved {
                path,
                part: Part::Directory,
                symbols: Vec::new(),
                lines: None,
            }));
        }
        let symbols = self.store.symbols_in_file(self.scope, &path)?;
        let is_file = !symbols.is_empty() || worktree.join(&path).is_file();
        Ok(is_file.then_some(Resolved {
            path,
            part: Part::File,
            symbols,
            lines: None,
        }))
    }

    /// A refusal with the names most like `name`, those in `file` first.
    fn not_found(&self, raw: &str, name: &str, file: &str) -> ToolError {
        let wanted = split_identifier_tokens(trailing_ident_segment(name));
        // The first token is the whole name, unless it is one word.
        let words = wanted.split_once(' ').map_or(&*wanted, |(_, words)| words);
        let words: Vec<&str> = words.split(' ').collect();
        let mut nearest = match self.store.find_symbols(self.scope, &wanted, 60) {
            Ok(nearest) => nearest,
            Err(e @ StoreError::DeadlineExceeded) => return e.into(),
            Err(_) => Vec::new(),
        };
        // `boards` is like `board`.
        let is_like = |a: &str, b: &str| a.starts_with(b) || b.starts_with(a);
        let shared = |sym: &SymbolRecord| {
            let own = split_identifier_tokens(&sym.name);
            let has = |word: &&&str| own.split(' ').any(|own| is_like(own, word));
            words.iter().filter(has).count()
        };
        nearest.retain(|sym| !self.is_excluded(&sym.file) && shared(sym) > 0);
        nearest.sort_by_cached_key(|sym| {
            let place = (is_test_symbol(sym), sym.name.len(), sym.id.clone());
            (sym.file != file, Reverse(shared(sym)), place)
        });
        not_found(raw, nearest.iter().map(place).collect())
    }
}

fn symbol(sym: SymbolRecord) -> Resolved {
    Resolved {
        path: sym.file.clone(),
        part: Part::Symbol,
        symbols: vec![sym],
        lines: None,
    }
}

fn not_found(raw: &str, mut nearest: Vec<String>) -> ToolError {
    nearest.truncate(MAX_NEAREST);
    let mut message = format!("no file or symbol `{raw}` in the worktree");
    if !nearest.is_empty() {
        message.push_str("; the nearest names are:\n");
        message.push_str(&nearest.join("\n"));
    }
    ToolError::NotFound(message)
}

/// The symbols that lines name: the one with exactly these lines (or that starts at the only
/// line), or else those that start in them, or else the innermost one around them.
fn lines_of(
    raw: &str,
    file: Resolved,
    start: u32,
    end: Option<u32>,
) -> Result<Resolved, ToolError> {
    let last = end.unwrap_or(start);
    if start == 0 || last < start || file.part != Part::File {
        return Err(ToolError::InvalidArgument(format!(
            "`{raw}` is not a range of lines of a file"
        )));
    }
    let some = |keep: &dyn Fn(&SymbolRecord) -> bool| -> Vec<SymbolRecord> {
        file.symbols.iter().filter(|s| keep(s)).cloned().collect()
    };
    let exact = some(&|s| s.start_line == start && end.is_none_or(|end| s.end_line == end));
    let (part, symbols) = if !exact.is_empty() {
        (Part::Symbol, exact)
    } else {
        let mut inside = some(&|s| (start..=last).contains(&s.start_line));
        if inside.is_empty() {
            let around = some(&|s| s.start_line <= start && s.end_line >= last);
            inside.extend(around.into_iter().min_by_key(|s| s.end_line - s.start_line));
        }
        match end {
            None if !inside.is_empty() => (Part::Symbol, inside),
            _ => (Part::Lines(start, last), inside),
        }
    };
    Ok(Resolved {
        path: file.path,
        part,
        symbols,
        lines: Some((start, last)),
    })
}
