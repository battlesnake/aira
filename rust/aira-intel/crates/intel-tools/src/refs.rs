//! Every use of a symbol, resolved when it is asked for: git finds the files with the name, the
//! parser says what each place is, and the scopes of the language say whether it means this
//! symbol. What they do not establish is kept as such. covers: AIRA-433

use std::collections::{BTreeMap, BTreeSet, HashSet};
use std::path::Path;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::time::{Duration, Instant};

use intel_parse::{MatchSite, NameUse, ParserRegistry, UseKind};
use intel_proto::{is_denied_secret_path, SymbolKind, SymbolRecord};
use intel_store::{check_deadline, within_deadline_ms, StoreError};

use crate::resolve::{is_test_symbol, name_in_file, Names};
use crate::scope::{lang, words, Definition, Lang, Lead, Scopes, Space};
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
    space: Space,
    text: String,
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
                space: Space {
                    path: path.to_string(),
                    symbols: parsed.symbols,
                    imports: parsed.imports,
                },
                text,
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
                let name = trailing_name(&name_use.path);
                let line = name_use.line;
                let around = innermost(&file.space.symbols, line, |sym| sym.start_line < line);
                found.push(SymbolRecord {
                    id: format!("{}::{owner}::{name}", file.space.path),
                    name: name.to_string(),
                    qualified_name: format!("{owner}::{name}"),
                    kind: SymbolKind::Other,
                    language: String::new(),
                    file: file.space.path.clone(),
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
        innermost(&self.space.symbols, line, is_function)
            .or_else(|| innermost(&self.space.symbols, line, is_named))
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

/// How sure it is that a use means the symbol. It is not a part of a use, for a reader could
/// forget to ask: what is not resolved goes into another list.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Sure {
    /// The text leads to the definition: by an import, by a path, or by `self`.
    Resolved,
    /// Only the name is the same: a member of a value of unknown type, or one of several.
    Unresolved,
}

#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
pub struct Use {
    pub is_test: bool,
    pub kind: UseKind,
    pub path: String,
    pub line: u32,
    /// The function around it.
    pub inside: Option<String>,
    /// The type that implements the symbol.
    pub implementor: Option<String>,
    pub site: Option<MatchSite>,
}

/// What is known to mean the symbol, and what only has its name.
#[derive(Debug)]
pub struct Split<T> {
    pub resolved: Vec<T>,
    pub unresolved: Vec<T>,
}

impl<T: Ord> Split<T> {
    fn new() -> Self {
        Self {
            resolved: Vec::new(),
            unresolved: Vec::new(),
        }
    }

    fn push(&mut self, sure: Sure, own: T) {
        match sure {
            Sure::Resolved => self.resolved.push(own),
            Sure::Unresolved => self.unresolved.push(own),
        }
    }

    fn sort(&mut self) {
        self.resolved.sort();
        self.unresolved.sort();
    }
}

pub struct Uses {
    pub all: Split<Use>,
    /// Other definitions of the name.
    pub definitions: BTreeSet<(String, u32)>,
    /// Places where the name means something else.
    pub others: BTreeSet<(String, u32)>,
    /// Places in comments, strings and files that are not code.
    pub mentions: BTreeSet<(String, u32)>,
    pub unread: Vec<String>,
    pub tests: Split<Test>,
}

/// A call from a test, or from a function that a test calls.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
pub struct Test {
    pub path: String,
    pub line: u32,
    pub name: Option<String>,
    pub via: Option<String>,
}

struct Judge<'a> {
    target: &'a SymbolRecord,
    /// The type that it is a member of, and what that is.
    owner: Option<&'a str>,
    owner_kind: Option<SymbolKind>,
    scopes: Scopes<'a>,
    /// The [`Definition::home`] of the target.
    home: String,
    /// The homes of the types with the name of the owner that do not define the member.
    inheriting: HashSet<String>,
    /// All definitions of the name, also the target.
    same_name: Vec<SymbolRecord>,
}

fn owner_of(sym: &SymbolRecord) -> Option<&str> {
    let parent = sym.parent_symbol.as_deref()?;
    let parent = parent.split('<').next().unwrap_or(parent);
    Some(trailing_name(parent)).filter(|name| !name.is_empty())
}

/// Whether two files see each other's definitions without an import.
fn is_beside(a: &str, b: &str) -> bool {
    let dir = |path: &'_ str| path.rsplit_once('/').map(|(dir, _)| dir.to_string());
    a == b || (lang(a) == Lang::Go && lang(b) == Lang::Go && dir(a) == dir(b))
}

impl<'a> Judge<'a> {
    fn new(names: &'a Names, target: &'a SymbolRecord, scan: &Scan) -> Result<Self, ToolError> {
        let mut same_name = names.store.symbols_named(names.scope, &target.name)?;
        same_name.retain(|sym| {
            // In Rust a module can have the name of a function in it.
            let is_module = |sym: &SymbolRecord| sym.kind == SymbolKind::Module;
            let can_be = sym.name == target.name && is_module(sym) == is_module(target);
            can_be && !names.is_excluded(&sym.file)
        });
        for member in scan.members() {
            let is_known = |sym: &SymbolRecord| {
                sym.file == member.file
                    && (sym.start_line..=sym.end_line).contains(&member.start_line)
            };
            if !same_name.iter().any(is_known) {
                same_name.push(member);
            }
        }
        let symbols_in = |path: &str| match scan.files.iter().find(|file| file.space.path == path) {
            Some(file) => Ok(file.space.symbols.clone()),
            None => names.store.symbols_in_file(names.scope, path),
        };
        // A member is found by its type, which can be defined in another file.
        let owner = owner_of(target);
        let parent = match owner {
            Some(owner) => names.store.symbols_named(names.scope, owner)?,
            None => same_name.clone(),
        };
        let mut defs = Vec::new();
        let mut kinds = Vec::new();
        let mut inheriting = HashSet::new();
        for sym in &parent {
            let is_type = owner.is_none_or(|owner| {
                let is_member = matches!(sym.kind, SymbolKind::Other | SymbolKind::Module);
                sym.name == owner && !is_member && !is_function(sym)
            });
            let is_free = owner.is_some() || owner_of(sym).is_none() || sym.id == target.id;
            if !is_type || !is_free || names.is_excluded(&sym.file) {
                continue;
            }
            let mut own = vec![sym.name.clone()];
            own.extend(owner.map(|_| target.name.clone()));
            let def = Definition::new(sym, own, &symbols_in(&sym.file)?);
            let defines = |member: &SymbolRecord| {
                owner_of(member) == owner && is_beside(&member.file, &sym.file)
            };
            if !same_name.iter().any(defines) {
                inheriting.insert(def.home());
            }
            kinds.push((def.home(), sym.kind));
            defs.push(def);
        }
        let symbols = symbols_in(&target.file)?;
        let mut own = vec![target.name.clone()];
        own.splice(0..0, owner.map(String::from));
        let itself = Definition::new(target, own, &symbols);
        let mut home = itself.home();
        let mut scopes = Scopes::new(Path::new(&names.scope.worktree_dir), defs);
        if owner.is_some() {
            let mut files = scan.files.iter().map(|file| &file.space);
            let space = files.find(|space| space.path == target.file);
            let parent = target.parent_symbol.as_deref().unwrap_or_default();
            let path = [words(parent), vec![target.name.as_str()]].concat();
            let own = space.map(|space| scopes.find(&path, space, target.start_line));
            match own {
                Some(Lead::To(own)) => home = own,
                // The text does not define the type, as a macro does.
                _ => scopes.add(itself),
            }
        }
        let kind = kinds.iter().find(|(own, _)| *own == home);
        let owner_kind = kind.map(|(_, kind)| *kind).filter(|_| owner.is_some());
        Ok(Self {
            target,
            owner,
            owner_kind,
            scopes,
            home,
            inheriting,
            same_name,
        })
    }

    /// `None` if the place means something else.
    fn judge(&self, name_use: &NameUse, file: &File) -> Option<Sure> {
        let (space, line) = (&file.space, name_use.line);
        let language = lang(&space.path);
        if language != lang(&self.target.file) {
            return None;
        }
        let itself = name_use.on_self.as_deref().map(words);
        let mut path = words(&name_use.path);
        let is_dotted = name_use.path.contains('.');
        // `Tool::Docs::page`: the field is one of the enum.
        if self
            .owner
            .is_some_and(|owner| path.iter().rev().nth(2) == Some(&owner))
        {
            path.remove(path.len() - 2);
        }
        let import = space
            .imports
            .iter()
            .find(|import| name_use.kind == UseKind::Import && import.target == name_use.path);
        // Only a value has a dot behind it in these languages.
        let is_value = is_dotted && matches!(language, Lang::Rust | Lang::C);
        let lead = match (&itself, import) {
            (Some(own), _) => {
                let path = [&own[..], &[self.target.name.as_str()]].concat();
                self.scopes.find(&path, space, line)
            }
            (_, Some(import)) => self.scopes.follow(import, &[], space, import.line),
            _ if is_value || name_use.on_variable => Lead::Unknown,
            _ => self.scopes.find(&path, space, line),
        };
        let head = path.iter().rev().nth(1).copied().unwrap_or_default();
        let is_type = head.starts_with(char::is_uppercase);
        match lead {
            Lead::To(home) if home == self.home => return Some(Sure::Resolved),
            Lead::Outside => return None,
            // A type of the same name can inherit this member.
            Lead::To(home) => return self.inheriting.contains(&home).then_some(Sure::Unresolved),
            // A function of a type is not one of a module.
            Lead::Unclear if self.owner.is_none() && is_type => return None,
            Lead::Unclear => return Some(Sure::Unresolved),
            Lead::Unknown => {}
        }

        let Some(owner) = self.owner else {
            return match (is_dotted, itself.is_some()) {
                (true, true) => None,
                // A method of an object that has no name.
                (true, _) if self.target.kind == SymbolKind::Method => Some(Sure::Unresolved),
                (true, _) => None,
                _ if is_type => None,
                _ => Some(Sure::Unresolved),
            };
        };
        // A member is not imported but by its type.
        if name_use.kind == UseKind::Import {
            return None;
        }
        let owned_by = |name: &str| self.same_name.iter().any(|sym| owner_of(sym) == Some(name));
        if let Some(own) = itself {
            // Or else it can be inherited.
            let is_other = own.last().is_some_and(|own| owned_by(own));
            return (!is_other).then_some(Sure::Unresolved);
        }
        if path.len() == 1 {
            // Only variants and constants stand alone.
            let has_globs = space.imports.iter().any(|import| import.alias == "*");
            let can_be = self.target.kind == SymbolKind::Other
                && (has_globs
                    || (language == Lang::C && self.owner_kind == Some(SymbolKind::Enum)));
            return can_be.then_some(Sure::Unresolved);
        }
        if head != owner && owned_by(head) {
            return None;
        }
        if !is_dotted {
            // `T::name()` of a parameter, or `<X as Trait>::name()`.
            let is_open = matches!(self.owner_kind, Some(SymbolKind::Trait | SymbolKind::Interface))
                || head == "?"
                || head == owner
                || head.len() == 1
                // A literal of a type that has this one under another name.
                || name_use.kind == UseKind::Field;
            return is_open.then_some(Sure::Unresolved);
        }
        Some(Sure::Unresolved)
    }

    /// What each place of the name has to do with the target.
    fn all(&self, scan: &Scan) -> Vec<Vec<Option<Sure>>> {
        let own_file = |file: &&File| file.space.path == self.target.file;
        let own_file = scan.files.iter().find(own_file);
        let is_fixture = own_file.is_some_and(|file| file.is_fixture(self.target));
        let judge = |file: &File, name_use: &NameUse| match name_use.kind {
            // pytest gives a fixture to the parameter with its name.
            UseKind::Local if is_fixture && is_test_path(&file.space.path) => self
                .is_fixture_of(&file.space.path)
                .then_some(Sure::Resolved),
            UseKind::Local | UseKind::Definition => None,
            _ => self.judge(name_use, file),
        };
        let of_file = |file: &File| file.uses.iter().map(|own| judge(file, own)).collect();
        scan.files.iter().map(of_file).collect()
    }

    /// Whether the target is the nearest fixture of its name for the tests in the file at `path`:
    /// one of the file, or of a `conftest.py` above it.
    fn is_fixture_of(&self, path: &str) -> bool {
        let depth = |sym: &SymbolRecord| match sym.file.strip_suffix("conftest.py") {
            _ if sym.file == path => Some(usize::MAX),
            Some(dir) => path.starts_with(dir).then_some(dir.len()),
            None => None,
        };
        let nearest = self.same_name.iter().filter_map(depth).max();
        nearest.is_some() && depth(self.target) == nearest
    }
}

/// The uses of `target`, and with `by_helper` also the tests that reach it by a helper.
pub fn uses_of(names: &Names, target: &SymbolRecord, by_helper: bool) -> Result<Uses, ToolError> {
    let scan = Scan::of(names, &target.name, |_| true)?;
    let judge = Judge::new(names, target, &scan)?;
    let judged = judge.all(&scan);
    let mut uses = Uses {
        all: Split::new(),
        definitions: BTreeSet::new(),
        others: BTreeSet::new(),
        mentions: scan.elsewhere,
        unread: scan.unread,
        tests: Split::new(),
    };
    let mut helpers: BTreeMap<String, SymbolRecord> = BTreeMap::new();
    let is_enum = judge.owner_kind == Some(SymbolKind::Enum);
    for (file, own) in scan.files.iter().zip(judged) {
        for (name_use, sure) in file.uses.iter().zip(own) {
            let is_own = name_use.kind == UseKind::Definition
                && file.space.path == target.file
                && (target.start_line..=target.end_line).contains(&name_use.line)
                && name_use.owner.as_deref().map(trailing_name) == owner_of(target);
            if is_own {
                continue;
            }
            if name_use.kind == UseKind::Text {
                uses.mentions
                    .insert((file.space.path.clone(), name_use.line));
                continue;
            }
            if name_use.kind == UseKind::Definition {
                uses.definitions
                    .insert((file.space.path.clone(), name_use.line));
                continue;
            }
            let Some(sure) = sure else {
                uses.others.insert((file.space.path.clone(), name_use.line));
                continue;
            };
            let around = file.around(name_use.line);
            let is_test = is_test_path(&file.space.path) || around.is_some_and(is_test_symbol);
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
                    None => {
                        let test = Test {
                            path: file.space.path.clone(),
                            line: name_use.line,
                            name: around.map(|sym| name_in_file(sym).to_string()),
                            via: None,
                        };
                        uses.tests.push(sure, test);
                    }
                }
            }
            let own = Use {
                is_test,
                kind,
                path: file.space.path.clone(),
                line: name_use.line,
                inside: around.map(|sym| name_in_file(sym).to_string()),
                implementor: name_use
                    .owner
                    .clone()
                    .filter(|_| kind == UseKind::Implements),
                site: name_use.site,
            };
            uses.all.push(sure, own);
        }
    }
    uses.all.sort();
    uses.all.resolved.dedup();
    uses.all.unresolved.dedup();
    let direct: HashSet<(String, Option<String>)> = uses
        .tests
        .resolved
        .iter()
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
        let judged = Judge::new(names, helper, scan)?.all(scan);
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
                if !direct.contains(&(file.space.path.clone(), name.clone())) {
                    uses.tests.resolved.push(Test {
                        path: file.space.path.clone(),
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
    let is_same =
        |b: &mut Test, a: &mut Test| a.name.is_some() && (&a.path, &a.name) == (&b.path, &b.name);
    uses.tests.resolved.dedup_by(is_same);
    uses.tests.unresolved.dedup_by(is_same);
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
