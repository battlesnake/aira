//! Every use of a symbol, resolved when it is asked for: git finds the files with the name, the
//! parser says what each place is, and the rules of the index edges say whether it means this
//! symbol. What they cannot decide is kept as such. covers: AIRA-433

use std::collections::{BTreeMap, BTreeSet, HashSet};
use std::path::Path;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::time::{Duration, Instant};

use intel_parse::{ImportAlias, MatchSite, NameUse, ParserRegistry, UseKind};
use intel_proto::{is_denied_secret_path, EdgeConfidence, EdgeRecord, SymbolKind, SymbolRecord};
use intel_store::{check_deadline, resolve_uses, within_deadline_ms, StoreError};

use crate::resolve::{is_test_symbol, name_in_file, Names};
use crate::util::{
    compact_one_line_preview, is_test_path, read_redacted_slice, resolve_worktree_path,
    run_command_with_timeout,
};
use crate::ToolError;

const GIT_GREP_TIMEOUT_MS: u64 = 10_000;
/// The most that is parsed for one name; the rest is listed as not read.
const MAX_PARSED_FILES: usize = 1_000;
const MAX_FILE_BYTES: u64 = 4 * 1024 * 1024;
const MAX_THREADS: usize = 8;
const MAX_HELPERS: usize = 8;
/// Files that can name a symbol: those that are not code, and code in languages that the project
/// does not index.
const OTHER_FILES: [&str; 25] = [
    "*.py",
    "*.go",
    "*.rs",
    "*.js",
    "*.jsx",
    "*.mjs",
    "*.ts",
    "*.tsx",
    "*.c",
    "*.h",
    "*.cpp",
    "*.cu",
    "*.sh",
    "*.toml",
    "*.yaml",
    "*.yml",
    "*.cfg",
    "*.ini",
    "*.mk",
    "*.tf",
    "*.service",
    "*.html",
    "*.vue",
    "*Makefile",
    "*Dockerfile*",
];

/// A file with the name in it.
struct File {
    path: String,
    text: String,
    symbols: Vec<SymbolRecord>,
    imports: Vec<ImportAlias>,
    uses: Vec<NameUse>,
}

/// Every place where a name stands.
#[derive(Default)]
pub struct Scan {
    files: Vec<File>,
    /// Places in files that are not code.
    elsewhere: BTreeSet<(String, u32)>,
    /// Files that there was no time for, or that cannot be parsed.
    unread: Vec<String>,
}

impl Scan {
    /// Looks for `name` in the files that `is_wanted` accepts.
    pub fn of(
        names: &Names,
        name: &str,
        is_wanted: impl Fn(&str) -> bool,
    ) -> Result<Self, ToolError> {
        let found = Self::all_of(names, &[name], is_wanted, |_, _, _| true)?;
        Ok(found.into_iter().next().unwrap_or_default())
    }

    /// One search for all names, and one scan for each. `can_use` tells from the name, the path
    /// and the text whether a file is worth parsing.
    fn all_of(
        names: &Names,
        wanted: &[&str],
        is_wanted: impl Fn(&str) -> bool,
        can_use: impl Fn(&str, &str, &str) -> bool + Sync,
    ) -> Result<Vec<Self>, ToolError> {
        let registry = ParserRegistry::from_config(names.cfg).map_err(StoreError::from)?;
        let worktree = Path::new(&names.scope.worktree_dir);
        let mut argv: Vec<String> = [
            "git",
            "grep",
            "-z",
            "-n",
            "-o",
            "-w",
            "-I",
            "-F",
            "--untracked",
        ]
        .map(String::from)
        .into();
        argv.extend(
            wanted
                .iter()
                .flat_map(|name| ["-e".into(), name.to_string()]),
        );
        argv.push("--".into());
        let extensions = registry.extensions();
        argv.extend(extensions.iter().map(|extension| format!("*.{extension}")));
        argv.extend(OTHER_FILES.map(String::from));
        argv.extend(names.excluding_pathspecs());
        let limit = within_deadline_ms(GIT_GREP_TIMEOUT_MS);
        let out = run_command_with_timeout(&argv, worktree, None, limit)?;
        check_deadline()?;
        if out.timed_out || !matches!(out.status_code, Some(0 | 1)) {
            let why = compact_one_line_preview(&String::from_utf8_lossy(&out.stderr), 200);
            let why = format!("git grep failed: {why}");
            return Err(ToolError::Store(StoreError::Backend(why)));
        }

        // The place in `wanted` and the path; tests are read last.
        let mut code: BTreeSet<(bool, usize, String)> = BTreeSet::new();
        let mut elsewhere = vec![BTreeSet::new(); wanted.len()];
        for hit in String::from_utf8_lossy(&out.stdout).lines() {
            let mut fields = hit.split('\0');
            let (Some(path), Some(line)) = (fields.next(), fields.next()) else {
                continue;
            };
            let name = fields.next().unwrap_or_default();
            let Some(own) = wanted.iter().position(|wanted| *wanted == name) else {
                continue;
            };
            if !is_wanted(path) || names.is_excluded(path) || is_denied_secret_path(Path::new(path))
            {
                continue;
            }
            if registry.supports_path(path) {
                code.insert((is_test_path(path), own, path.to_string()));
            } else if let Ok(line) = line.parse::<u32>() {
                elsewhere[own].insert((path.to_string(), line));
            }
        }
        let code: Vec<(usize, String)> =
            code.into_iter().map(|(_, own, path)| (own, path)).collect();

        // A part of the time is kept for the answer.
        let time = Duration::from_millis(within_deadline_ms(GIT_GREP_TIMEOUT_MS) * 3 / 4);
        let end = Instant::now() + time;
        // `None` if it cannot be read, `Some(None)` if nothing in it is wanted.
        let read = |name: &str, path: &str| -> Option<Option<File>> {
            let full = resolve_worktree_path(worktree, path).ok()?;
            if std::fs::metadata(&full).ok()?.len() > MAX_FILE_BYTES {
                return None;
            }
            let text = String::from_utf8_lossy(&std::fs::read(&full).ok()?).into_owned();
            if !can_use(name, path, &text) {
                return Some(None);
            }
            let extractor = registry.extractor_for_path(path)?;
            let (parsed, uses) = extractor.parse_uses(path, &text, name).ok()?;
            Some(Some(File {
                path: path.to_string(),
                text,
                symbols: parsed.symbols,
                imports: parsed.imports,
                uses,
            }))
        };
        let next = AtomicUsize::new(0);
        let work = || {
            let mut own = Vec::new();
            while Instant::now() < end {
                let i = next.fetch_add(1, Ordering::Relaxed);
                let Some((name, path)) = code.get(i).filter(|_| i < MAX_PARSED_FILES) else {
                    break;
                };
                own.extend(read(wanted[*name], path).map(|file| (i, file)));
            }
            own
        };
        let threads = std::thread::available_parallelism().map_or(1, usize::from);
        let threads = threads.min(MAX_THREADS).min(code.len());
        let mut files: BTreeMap<usize, Option<File>> = std::thread::scope(|scope| {
            let workers: Vec<_> = (0..threads).map(|_| scope.spawn(work)).collect();
            let own = workers.into_iter().filter_map(|worker| worker.join().ok());
            own.flatten().collect()
        });
        let scan = |elsewhere| Self {
            elsewhere,
            ..Self::default()
        };
        let mut scans: Vec<Self> = elsewhere.into_iter().map(scan).collect();
        for (i, (own, path)) in code.into_iter().enumerate() {
            match files.remove(&i) {
                Some(file) => scans[own].files.extend(file),
                None => scans[own].unread.push(path),
            }
        }
        Ok(scans)
    }

    /// What the name defines in a type: fields, variants and methods without a body.
    pub fn members(&self) -> Vec<SymbolRecord> {
        let mut found = Vec::new();
        for file in &self.files {
            for name_use in file.uses.iter().filter(|u| u.kind == UseKind::Definition) {
                let Some(owner) = &name_use.owner else {
                    continue;
                };
                let name = trailing_name(&name_use.edge.dst);
                let line = name_use.line;
                let around = innermost(&file.symbols, line, |sym| sym.start_line < line);
                found.push(SymbolRecord {
                    id: format!("{}::{owner}::{name}", file.path),
                    name: name.to_string(),
                    qualified_name: format!("{owner}::{name}"),
                    kind: SymbolKind::Other,
                    language: String::new(),
                    file: file.path.clone(),
                    start_line: line,
                    end_line: line,
                    signature: file.line(line).map(|l| l.trim().to_string()),
                    doc: None,
                    parent_symbol: Some(owner.clone()),
                    is_test: around.is_some_and(|sym| sym.is_test),
                    blob_sha: None,
                });
            }
        }
        found
    }
}

impl File {
    fn line(&self, line: u32) -> Option<&str> {
        self.text.lines().nth((line as usize).checked_sub(1)?)
    }

    /// The function around a line, or else the type.
    fn around(&self, line: u32) -> Option<&SymbolRecord> {
        let is_named = |sym: &SymbolRecord| {
            !matches!(
                sym.kind,
                SymbolKind::Const | SymbolKind::Var | SymbolKind::Module
            )
        };
        innermost(&self.symbols, line, is_function)
            .or_else(|| innermost(&self.symbols, line, is_named))
    }

    fn lines_of(&self, sym: &SymbolRecord) -> impl Iterator<Item = &str> {
        let from = (sym.start_line as usize).saturating_sub(1);
        let len = (sym.end_line + 1).saturating_sub(sym.start_line) as usize;
        self.text.lines().skip(from).take(len)
    }

    /// Whether a runner calls this function: its name says so, or in Rust its attributes.
    fn is_test(&self, sym: &SymbolRecord) -> bool {
        let name = sym.name.as_str();
        match sym.language.as_str() {
            "python" => name.starts_with("test"),
            "go" => ["Test", "Benchmark", "Fuzz", "Example"]
                .iter()
                .any(|word| name.starts_with(word)),
            "rust" => {
                let above: Vec<&str> = self
                    .text
                    .lines()
                    .take(sym.start_line as usize - 1)
                    .collect();
                let mut above = above.iter().rev().map(|line| line.trim());
                let mut attributes = above
                    .by_ref()
                    .take_while(|l| l.starts_with('#') || l.starts_with("//") || l.ends_with(")]"));
                attributes.any(|l| l.starts_with("#[") && has_word(l, "test"))
                    || self
                        .lines_of(sym)
                        .next()
                        .is_some_and(|l| l.contains("test]"))
            }
            _ => name.starts_with("test"),
        }
    }

    fn is_fixture(&self, sym: &SymbolRecord) -> bool {
        sym.language == "python"
            && self
                .lines_of(sym)
                .take_while(|line| line.trim_start().starts_with('@'))
                .any(|line| line.contains("fixture"))
    }
}

fn is_function(sym: &SymbolRecord) -> bool {
    matches!(sym.kind, SymbolKind::Function | SymbolKind::Method)
}

fn innermost(
    symbols: &[SymbolRecord],
    line: u32,
    keep: impl Fn(&SymbolRecord) -> bool,
) -> Option<&SymbolRecord> {
    let around = symbols
        .iter()
        .filter(|sym| (sym.start_line..=sym.end_line).contains(&line) && keep(sym));
    around.min_by_key(|sym| sym.end_line - sym.start_line)
}

fn trailing_name(path: &str) -> &str {
    path.rsplit(['.', ':']).next().unwrap_or(path)
}

fn has_word(text: &str, word: &str) -> bool {
    let is_word = |c: char| c.is_alphanumeric() || c == '_';
    text.match_indices(word).any(|(at, _)| {
        !text[..at].ends_with(is_word) && !text[at + word.len()..].starts_with(is_word)
    })
}

/// How sure it is that a use means the symbol.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub enum Sure {
    Resolved,
    /// It is the only definition of this name here, but the type that is asked is not known.
    OnlyOne,
    Unresolved,
}

#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
pub struct Use {
    pub is_test: bool,
    pub kind: UseKind,
    pub sure: Sure,
    pub path: String,
    pub line: u32,
    /// The function around it.
    pub inside: Option<String>,
    /// The type that implements the symbol.
    pub implementor: Option<String>,
    pub site: Option<MatchSite>,
}

pub struct Uses {
    pub all: Vec<Use>,
    /// Places where the name means something else.
    pub others: BTreeSet<(String, u32)>,
    /// Places in comments, strings and files that are not code.
    pub mentions: BTreeSet<(String, u32)>,
    pub unread: Vec<String>,
    pub tests: Vec<Test>,
}

/// A call from a test, or from a function that a test calls.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
pub struct Test {
    pub sure: Sure,
    pub path: String,
    pub line: u32,
    pub name: Option<String>,
    pub via: Option<String>,
}

struct Judge<'a> {
    target: &'a SymbolRecord,
    owner: Option<&'a str>,
    owner_is_open: bool,
    /// All definitions of the name, also the target.
    same_name: &'a [SymbolRecord],
    is_only_one: bool,
}

fn owner_of(sym: &SymbolRecord) -> Option<&str> {
    let parent = sym.parent_symbol.as_deref()?;
    let parent = parent.split('<').next().unwrap_or(parent);
    Some(trailing_name(parent)).filter(|name| !name.is_empty())
}

impl Judge<'_> {
    /// `None` if the place means something else.
    fn judge(&self, name_use: &NameUse, sure: Option<EdgeConfidence>, file: &File) -> Option<Sure> {
        if sure? != EdgeConfidence::Name {
            return Some(Sure::Resolved);
        }
        let by_name = match self.is_only_one {
            true => Some(Sure::Unresolved),
            false => None,
        };
        let path = name_use.edge.dst.as_str();
        let head = path.strip_suffix(trailing_name(path)).unwrap_or_default();
        let is_member = head.ends_with('.');
        let head = trailing_name(head.trim_end_matches(['.', ':']));
        let import = name_use.edge.meta.as_ref();
        let import = import.and_then(|meta| meta.get("import_target")?.as_str());
        let import = import.or((name_use.kind == UseKind::Import).then_some(path));

        let Some(owner) = self.owner else {
            if is_member && name_use.on_self.is_some() {
                return None;
            }
            // A method of an object that has no name.
            if is_member && self.target.kind == SymbolKind::Method {
                return Some(Sure::Unresolved);
            }
            if let Some(import) = import {
                let from_here =
                    |sym: &&SymbolRecord| is_from(import, &self.target.name, &file.path, sym);
                let functions = self.same_name.iter().filter(|sym| owner_of(sym).is_none());
                let known: Vec<_> = functions.filter(from_here).collect();
                return match known.iter().any(|sym| sym.id == self.target.id) {
                    true if known.len() == 1 => Some(Sure::Resolved),
                    true => Some(Sure::Unresolved),
                    false if known.is_empty() => by_name,
                    false => None,
                };
            }
            if !head.is_empty() {
                // Only a module has functions and types that are asked for like this.
                let is_module = is_from(path, &self.target.name, &file.path, self.target);
                let is_type = head.starts_with(char::is_uppercase) || head == "?";
                let can_be = !is_member || self.is_scripted();
                return match is_module && can_be {
                    true if self.is_only_one => Some(Sure::Resolved),
                    true => Some(Sure::Unresolved),
                    false if is_type || is_member => None,
                    false => by_name,
                };
            }
            let globs = file.imports.iter().filter(|import| import.alias == "*");
            let mut globs = globs.map(|import| import.target.as_str());
            let from_glob = globs.any(|glob| is_from(glob, "*", &file.path, self.target));
            let is_visible = from_glob
                || self.target.file.ends_with(".c")
                || self.target.file.ends_with(".h")
                || self.target.kind == SymbolKind::Macro;
            return match is_visible && self.is_only_one {
                true => Some(Sure::Resolved),
                false if is_visible => Some(Sure::Unresolved),
                false => by_name,
            };
        };

        // `Tool::Docs { page }`: the field is one of the enum.
        let mut before = path.rsplit(['.', ':']).filter(|part| !part.is_empty());
        let is_in_variant = before.nth(2) == Some(owner);
        let head = if is_in_variant { owner } else { head };
        let owned_by = |name: &str| self.same_name.iter().any(|sym| owner_of(sym) == Some(name));
        if let Some(own) = name_use.on_self.as_deref() {
            return match own == owner {
                true => Some(Sure::Resolved),
                false if owned_by(own) => None,
                // It can be inherited.
                false if self.is_only_one => Some(Sure::Resolved),
                false => Some(Sure::Unresolved),
            };
        }
        let is_renamed = file
            .imports
            .iter()
            .any(|import| import.alias == head && trailing_name(&import.target) == owner);
        if head == owner || is_renamed {
            let rivals = self
                .same_name
                .iter()
                .filter(|sym| owner_of(sym) == Some(owner) && sym.file != self.target.file);
            let import = file.imports.iter().find(|import| import.alias == head);
            let is_ours = |sym: &SymbolRecord| match import {
                Some(import) => is_from(&import.target, owner, &file.path, sym),
                None => sym.file == file.path,
            };
            return match (rivals.clone().next().is_none(), is_ours(self.target)) {
                (true, _) | (_, true) => Some(Sure::Resolved),
                _ if rivals.clone().any(is_ours) => None,
                _ => Some(Sure::Unresolved),
            };
        }
        // A member is not imported but by its type.
        if owned_by(head) || name_use.kind == UseKind::Import {
            return None;
        }
        if head.is_empty() {
            let is_c = self.target.file.ends_with(".c") || self.target.file.ends_with(".h");
            // Only variants and constants stand alone.
            let is_bare = self.target.kind == SymbolKind::Other;
            let can_be = is_bare && (is_c || file.imports.iter().any(|i| i.alias == "*"));
            return match can_be && self.is_only_one {
                true => Some(Sure::Resolved),
                false if can_be => Some(Sure::Unresolved),
                false => None,
            };
        }
        if !is_member {
            // `T::name()` of a parameter, or `<X as Trait>::name()`.
            let is_open = head == "?"
                || head.len() == 1
                || self.owner_is_open
                // A literal of a type that has this one under another name.
                || name_use.kind == UseKind::Field;
            return is_open.then_some(Sure::Unresolved);
        }
        let around = file.around(name_use.line);
        let names_it = |name: &str| {
            around.is_some_and(|sym| file.lines_of(sym).any(|line| has_word(line, name)))
        };
        let others = self.same_name.iter().filter_map(owner_of);
        let mut others = others.filter(|other| *other != owner);
        if names_it(owner) && !others.any(names_it) {
            return Some(Sure::Resolved);
        }
        match self.is_only_one && has_word(&file.text, owner) {
            true => Some(Sure::OnlyOne),
            false => Some(Sure::Unresolved),
        }
    }

    /// Python and JavaScript have modules as values.
    fn is_scripted(&self) -> bool {
        !self.target.file.ends_with(".rs") && !self.target.file.ends_with(".go")
    }
}

/// Whether the module path `import` can lead to the file of `sym`: a part of it is a part of
/// that path, or it stays in the crate or directory. A module can hand on what another defines.
fn is_from(import: &str, name: &str, user: &str, sym: &SymbolRecord) -> bool {
    let mut parts: Vec<&str> = import
        .split(['.', ':', '/'])
        .filter(|part| !part.is_empty())
        .collect();
    if parts.last() == Some(&name) {
        parts.pop();
    }
    let is_local =
        import.starts_with('.') || matches!(parts.first(), Some(&"crate" | &"super" | &"self"));
    parts.retain(|part| !matches!(*part, "crate" | "super" | "self" | "src"));
    let stem = sym
        .file
        .rsplit_once('.')
        .map_or(&*sym.file, |(stem, _)| stem);
    let own: Vec<String> = stem.split('/').map(|part| part.replace('-', "_")).collect();
    if parts.is_empty() {
        let root = |path: &str| match path.split_once("/src/") {
            Some((root, _)) => root.to_string(),
            None => path.rsplit_once('/').map_or("", |(dir, _)| dir).to_string(),
        };
        return is_local && root(user) == root(&sym.file);
    }
    parts
        .iter()
        .any(|part| own.contains(&part.replace('-', "_")))
}

/// The uses of `target`, and with `by_helper` also the tests that reach it by a helper.
pub fn uses_of(names: &Names, target: &SymbolRecord, by_helper: bool) -> Result<Uses, ToolError> {
    let scan = Scan::of(names, &target.name, |_| true)?;
    let judged = judge_all(names, target, &scan)?;
    let mut uses = Uses {
        all: Vec::new(),
        others: BTreeSet::new(),
        mentions: scan.elsewhere,
        unread: scan.unread,
        tests: Vec::new(),
    };
    let mut helpers: BTreeMap<String, SymbolRecord> = BTreeMap::new();
    let is_enum = parent_kind(&scan.files, target) == Some(SymbolKind::Enum);
    for (file, own) in scan.files.iter().zip(judged) {
        for (name_use, sure) in file.uses.iter().zip(own) {
            let is_own = name_use.kind == UseKind::Definition
                && file.path == target.file
                && (target.start_line..=target.end_line).contains(&name_use.line)
                && name_use.owner.as_deref().map(trailing_name) == owner_of(target);
            if is_own {
                continue;
            }
            if name_use.kind == UseKind::Text {
                uses.mentions.insert((file.path.clone(), name_use.line));
                continue;
            }
            let Some(sure) = sure else {
                uses.others.insert((file.path.clone(), name_use.line));
                continue;
            };
            let around = file.around(name_use.line);
            let is_test = is_test_path(&file.path) || around.is_some_and(is_test_symbol);
            // A variant is chosen where it stands as a value.
            let kind = match name_use.kind {
                UseKind::Value | UseKind::Local if is_enum => UseKind::Construct,
                UseKind::Local => UseKind::Call,
                kind => kind,
            };
            if is_test && !matches!(kind, UseKind::Import | UseKind::Definition) {
                match around.filter(|sym| !file.is_test(sym) && sym.kind != SymbolKind::Class) {
                    Some(helper) => {
                        if sure == Sure::Resolved && is_function(helper) && helper.id != target.id {
                            helpers.insert(helper.id.clone(), helper.clone());
                        }
                    }
                    None => uses.tests.push(Test {
                        sure,
                        path: file.path.clone(),
                        line: name_use.line,
                        name: around.map(|sym| name_in_file(sym).to_string()),
                        via: None,
                    }),
                }
            }
            uses.all.push(Use {
                is_test,
                kind,
                sure,
                path: file.path.clone(),
                line: name_use.line,
                inside: around.map(|sym| name_in_file(sym).to_string()),
                implementor: name_use
                    .owner
                    .clone()
                    .filter(|_| kind == UseKind::Implements),
                site: name_use.site,
            });
        }
    }
    uses.all.sort();
    uses.all.dedup();
    let direct: HashSet<(String, Option<String>)> = uses
        .tests
        .iter()
        .filter(|test| test.sure == Sure::Resolved)
        .map(|test| (test.path.clone(), test.name.clone()))
        .collect();
    let max = if by_helper { MAX_HELPERS } else { 0 };
    let helpers: Vec<SymbolRecord> = helpers.into_values().take(max).collect();
    let wanted: BTreeSet<&str> = helpers.iter().map(|helper| &*helper.name).collect();
    let wanted: Vec<&str> = wanted.into_iter().collect();
    let scans = match wanted.is_empty() {
        true => Vec::new(),
        false => {
            let is_wanted =
                |path: &str| is_test_path(path) || helpers.iter().any(|helper| helper.file == path);
            let can_use = |name: &str, path: &str, text: &str| {
                let mut own = helpers.iter().filter(|helper| helper.name == name);
                own.any(|helper| can_reach(helper, path, text))
            };
            Scan::all_of(names, &wanted, is_wanted, can_use)?
        }
    };
    let unread = scans.iter().flat_map(|scan| scan.unread.iter().cloned());
    uses.unread.extend(unread);
    uses.unread.sort();
    uses.unread.dedup();
    for helper in &helpers {
        let scan = &scans[wanted.partition_point(|name| *name < helper.name.as_str())];
        let judged = judge_all(names, helper, scan)?;
        for (file, own) in scan.files.iter().zip(judged) {
            for (name_use, sure) in file.uses.iter().zip(own) {
                let around = file.around(name_use.line).filter(|sym| file.is_test(sym));
                let is_call = !matches!(
                    name_use.kind,
                    UseKind::Definition | UseKind::Import | UseKind::Text
                );
                let Some(test) = around.filter(|_| is_call && sure == Some(Sure::Resolved)) else {
                    continue;
                };
                let name = Some(name_in_file(test).to_string());
                if !direct.contains(&(file.path.clone(), name.clone())) {
                    uses.tests.push(Test {
                        sure: Sure::Resolved,
                        path: file.path.clone(),
                        line: name_use.line,
                        name,
                        via: Some(helper.name.clone()),
                    });
                }
            }
        }
    }
    uses.tests.sort();
    // One line for each test.
    uses.tests.dedup_by(|b, a| {
        a.name.is_some() && (a.sure, &a.path, &a.name) == (b.sure, &b.path, &b.name)
    });
    Ok(uses)
}

/// Whether a file can call `helper`: it is near enough, or it names the module of the helper. The
/// name alone, as `setup` or `files`, stands in a thousand tests.
fn can_reach(helper: &SymbolRecord, path: &str, text: &str) -> bool {
    let split = |path: &'_ str| match path.rsplit_once('/') {
        Some((dir, file)) => (dir.to_string(), file.to_string()),
        None => (String::new(), path.to_string()),
    };
    let (dir, file) = split(&helper.file);
    let stem = file.split('.').next().unwrap_or_default();
    let module = match stem {
        "mod" | "lib" | "index" | "__init__" => split(&dir).1,
        _ => stem.to_string(),
    };
    let is_near = match (file.as_str(), helper.language.as_str()) {
        ("conftest.py", _) => dir.is_empty() || path.starts_with(&format!("{dir}/")),
        (_, "go" | "c") => split(path).0 == dir,
        _ => path == helper.file,
    };
    is_near || (!module.is_empty() && has_word(text, &module))
}

fn parent_kind(files: &[File], target: &SymbolRecord) -> Option<SymbolKind> {
    let owner = owner_of(target)?;
    let file = files.iter().find(|file| file.path == target.file)?;
    let named = |sym: &&SymbolRecord| {
        sym.name == owner && !matches!(sym.kind, SymbolKind::Other | SymbolKind::Module)
    };
    file.symbols.iter().find(named).map(|sym| sym.kind)
}

type Judged = Vec<Vec<Option<Sure>>>;

/// The places of the name of `target`, and for each what it has to do with `target`.
fn judge_all(names: &Names, target: &SymbolRecord, scan: &Scan) -> Result<Judged, ToolError> {
    let mut same_name = names.store.symbols_named(names.scope, &target.name)?;
    same_name.retain(|sym| sym.name == target.name && !names.is_excluded(&sym.file));
    for member in scan.members() {
        let is_known = |sym: &SymbolRecord| {
            sym.file == member.file && (sym.start_line..=sym.end_line).contains(&member.start_line)
        };
        if !same_name.iter().any(is_known) {
            same_name.push(member);
        }
    }
    let production = same_name.iter().filter(|sym| !is_test_symbol(sym));
    let distinct: HashSet<_> = production
        .map(|sym| match sym.file.ends_with(".go") {
            true => (
                sym.file.rsplit_once('/').map_or("", |(dir, _)| dir),
                owner_of(sym),
            ),
            false => (sym.file.as_str(), owner_of(sym)),
        })
        .collect();
    let judge = Judge {
        target,
        owner: owner_of(target),
        owner_is_open: matches!(
            parent_kind(&scan.files, target),
            Some(SymbolKind::Trait | SymbolKind::Interface)
        ),
        same_name: &same_name,
        is_only_one: distinct.len() <= 1,
    };
    let own_file = scan.files.iter().find(|file| file.path == target.file);
    let is_fixture = own_file.is_some_and(|file| file.is_fixture(target));
    let mut judged = Vec::with_capacity(scan.files.len());
    for file in &scan.files {
        let edges: Vec<&EdgeRecord> = file.uses.iter().map(|u| &u.edge).collect();
        let sure = resolve_uses(target, &same_name, edges.into_iter());
        let own = file
            .uses
            .iter()
            .zip(sure)
            .map(|(name_use, sure)| match name_use.kind {
                // pytest gives a fixture to the parameter with its name.
                UseKind::Local if is_fixture && is_test_path(&file.path) => Some(Sure::Resolved),
                UseKind::Local | UseKind::Definition => None,
                _ => judge.judge(name_use, sure, file),
            });
        judged.push(own.collect());
    }
    Ok(judged)
}

/// One line of the source, masked.
pub fn source_line(names: &Names, path: &str, line: u32, max_chars: usize) -> String {
    if max_chars == 0 {
        return String::new();
    }
    let slice = read_redacted_slice(names.store, names.scope, path, line, line, None);
    slice.map_or(String::new(), |slice| {
        compact_one_line_preview(&slice.content, max_chars)
    })
}
