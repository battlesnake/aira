//! Every use of a symbol, matched by import and name when it is asked for: git finds the files
//! with the name, the parser says what each place is, and the scopes of the language say whether
//! the text of the imports and paths leads to this symbol. There is no compiler, so a rare layout
//! can list a place wrongly or leave a real use among the others. Of those nothing more is said:
//! that one is no use would take the types of the whole program, as a call of a trait or a base
//! class can reach it too. covers: AIRA-433

use std::cell::{OnceCell, RefCell};
use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};
use std::path::Path;
use std::rc::Rc;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use intel_parse::{Behind, MatchSite, NameUse, ParsedFile, ParserRegistry, UseKind};
use intel_proto::{is_denied_secret_path, SymbolKind, SymbolRecord};
use intel_store::{check_deadline, within_deadline_ms, StoreError};

use crate::resolve::{is_test_symbol, name_in_file, Names};
use crate::scope::{lang, without_attributes, words, Definition, Lang, Lead, Scopes, Space};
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
    space: Arc<Space>,
    uses: Vec<NameUse>,
}

/// `None` if it cannot be read or is too long.
fn text_of(worktree: &Path, path: &str) -> Option<String> {
    let full = resolve_worktree_path(worktree, path).ok()?;
    if std::fs::metadata(&full).ok()?.len() > MAX_FILE_BYTES {
        return None;
    }
    Some(String::from_utf8_lossy(&std::fs::read(&full).ok()?).into_owned())
}

fn space_of(parsed: ParsedFile, text: String) -> Arc<Space> {
    Arc::new(Space {
        path: parsed.path,
        text,
        symbols: parsed.symbols,
        imports: parsed.imports,
        exports: parsed.exports,
    })
}

/// The files that paths lead through, each parsed once.
pub struct Files<'a> {
    names: &'a Names<'a>,
    registry: OnceCell<Option<ParserRegistry>>,
    known: RefCell<HashMap<String, Option<Arc<Space>>>>,
    bound: RefCell<HashMap<(String, String), Lines>>,
}

/// Lines of a file, shared.
type Lines = Rc<Vec<u32>>;

impl<'a> Files<'a> {
    fn new(names: &'a Names<'a>) -> Self {
        Self {
            names,
            registry: OnceCell::new(),
            known: RefCell::default(),
            bound: RefCell::default(),
        }
    }

    pub fn worktree(&self) -> &'a Path {
        Path::new(&self.names.scope.worktree_dir)
    }

    fn add(&self, scan: &Scan) {
        let own = scan.files.iter().map(|file| &file.space);
        let own = own.map(|space| (space.path.clone(), Some(space.clone())));
        self.known.borrow_mut().extend(own);
    }

    /// The code at `path`, `None` if there is none that can be read.
    pub fn get(&self, path: &str) -> Option<Arc<Space>> {
        if let Some(known) = self.known.borrow().get(path) {
            return known.clone();
        }
        let found = self.read(path);
        let mut known = self.known.borrow_mut();
        known.insert(path.to_string(), found.clone());
        found
    }

    /// The lines where the file `space` defines or binds `name`, as the parser reports them.
    pub fn bindings(&self, space: &Space, name: &str) -> Lines {
        let key = (space.path.clone(), name.to_string());
        if let Some(known) = self.bound.borrow().get(&key) {
            return known.clone();
        }
        let new = || ParserRegistry::from_config(self.names.cfg).ok();
        let registry = self.registry.get_or_init(new).as_ref();
        let extractor = registry.and_then(|own| own.extractor_for_path(&space.path));
        let uses = extractor.and_then(|own| own.parse_uses(&space.path, &space.text, name).ok());
        let uses = uses.map_or(Vec::new(), |(_, uses)| uses);
        let is_bound = |own: &NameUse| own.kind == UseKind::Definition && own.path == name;
        let lines = Rc::new(
            uses.iter()
                .filter(|own| is_bound(own))
                .map(|own| own.line)
                .collect(),
        );
        self.bound.borrow_mut().insert(key, Rc::clone(&lines));
        lines
    }

    fn read(&self, path: &str) -> Option<Arc<Space>> {
        let is_hidden = self.names.is_excluded(path) || is_denied_secret_path(Path::new(path));
        if is_hidden || !self.worktree().join(path).is_file() {
            return None;
        }
        let new = || ParserRegistry::from_config(self.names.cfg).ok();
        let registry = self.registry.get_or_init(new).as_ref()?;
        let text = text_of(self.worktree(), path)?;
        let parsed = registry.parse_file(path, &text, None).ok()?;
        Some(space_of(parsed, text))
    }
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
            let text = text_of(worktree, path)?;
            if !can_use(name, path, &text) {
                return Some(None);
            }
            let extractor = registry.extractor_for_path(path)?;
            let (parsed, uses) = extractor.parse_uses(path, &text, name).ok()?;
            let space = space_of(parsed, text);
            Some(Some(File { space, uses }))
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
        self.space.text.lines().nth((line as usize).checked_sub(1)?)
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
        self.space.text.lines().skip(from).take(len)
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
                    .space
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

pub struct Uses {
    /// What is matched by import and name as a use of the symbol.
    pub resolved: Vec<Use>,
    /// All other places in the code with its name, calls and imports first.
    pub others: Vec<Use>,
    /// Other definitions of the name.
    pub definitions: BTreeSet<(String, u32)>,
    /// Places in comments, strings and files that are not code.
    pub mentions: BTreeSet<(String, u32)>,
    pub unread: Vec<String>,
    /// Only those that are matched as uses.
    pub tests: Vec<Test>,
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
    /// All definitions of the name, also the target.
    same_name: Vec<SymbolRecord>,
    /// In Rust another implementation gives its type a method of this name, as `From` does for
    /// each type that it is of: a path to the name does not say which.
    is_one_of_several: bool,
}

fn owner_of(sym: &SymbolRecord) -> Option<&str> {
    let parent = sym.parent_symbol.as_deref()?;
    let parent = parent.split('<').next().unwrap_or(parent);
    Some(trailing_name(parent)).filter(|name| !name.is_empty())
}

impl<'a> Judge<'a> {
    fn new(files: &'a Files<'a>, target: &'a SymbolRecord, scan: &Scan) -> Result<Self, ToolError> {
        let names = files.names;
        files.add(scan);
        let mut same_name = names.store.symbols_named(names.scope, &target.name)?;
        same_name.retain(|sym| {
            // In Rust a module, a macro and a function can share a name.
            let space = |sym: &SymbolRecord| match sym.kind {
                kind @ (SymbolKind::Module | SymbolKind::Macro) => Some(kind),
                _ => None,
            };
            let can_be = sym.name == target.name && space(sym) == space(target);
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
        let space_at = |path: &str| -> Result<Arc<Space>, ToolError> {
            if let Some(space) = files.get(path) {
                return Ok(space);
            }
            let symbols = names.store.symbols_in_file(names.scope, path)?;
            Ok(Arc::new(Space {
                path: path.to_string(),
                symbols,
                ..Space::default()
            }))
        };
        // A member is found by its type, which can be defined in another file.
        let owner = owner_of(target);
        let parent = match owner {
            Some(owner) => names.store.symbols_named(names.scope, owner)?,
            None => same_name.clone(),
        };
        let mut defs = Vec::new();
        let mut kinds = Vec::new();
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
            let def = Definition::new(sym, own, &*space_at(&sym.file)?);
            kinds.push((def.home(), sym.kind));
            defs.push(def);
        }
        // The other definitions of the name: a path that can lead to one of them does not lead to
        // the target.
        for sym in &same_name {
            let own = owner_of(sym);
            if own == owner || lang(&sym.file) != lang(&target.file) {
                continue;
            }
            let mut words = vec![sym.name.clone()];
            words.splice(0..0, own.map(String::from));
            defs.push(Definition::new(sym, words, &*space_at(&sym.file)?));
        }
        let space = space_at(&target.file)?;
        let mut own = vec![target.name.clone()];
        own.splice(0..0, owner.map(String::from));
        let itself = Definition::new(target, own, &space);
        let mut home = itself.home();
        let mut scopes = Scopes::new(files, &itself, defs);
        if owner.is_some() {
            let parent = target.parent_symbol.as_deref().unwrap_or_default();
            let path = [words(parent), vec![target.name.as_str()]].concat();
            match scopes.find(&path, &space, target.start_line) {
                Lead::To(own) => home = own,
                // The text does not define the type, as a macro does.
                _ => scopes.add(itself),
            }
        }
        let kind = kinds.iter().find(|(own, _)| *own == home);
        let owner_kind = kind.map(|(_, kind)| *kind).filter(|_| owner.is_some());

        let implements = |sym: &SymbolRecord, space: &Space| -> Option<String> {
            let is_impl =
                |own: &SymbolRecord| own.kind == SymbolKind::Other && own.name.starts_with("impl");
            let own = innermost(&space.symbols, sym.start_line, is_impl)?;
            let own = own
                .signature
                .as_deref()
                .filter(|_| own.name.contains(" for "))?;
            Some(without_attributes(own).to_string())
        };
        let mut is_one_of_several = false;
        let own = implements(target, &space);
        if own.is_some() && lang(&target.file) == Lang::Rust {
            for sym in same_name.iter().filter(|sym| owner_of(sym) == owner) {
                let space = space_at(&sym.file)?;
                let path = [
                    words(sym.parent_symbol.as_deref().unwrap_or_default()),
                    vec![&*sym.name],
                ];
                is_one_of_several |= is_function(sym)
                    && implements(sym, &space) != own
                    && scopes.find(&path.concat(), &space, sym.start_line)
                        == Lead::To(home.clone());
            }
        }
        Ok(Self {
            target,
            owner,
            owner_kind,
            scopes,
            home,
            same_name,
            is_one_of_several,
        })
    }

    /// Whether the text leads from the place to the target: by an import, by a path, or by
    /// `self`.
    fn judge(&self, name_use: &NameUse, file: &File) -> bool {
        let (space, line) = (&file.space, name_use.line);
        let language = lang(&space.path);
        if language != lang(&self.target.file) {
            return false;
        }
        let mut path = words(&name_use.path);
        // `Tool::Docs::page`: the field is one of the enum.
        if self
            .owner
            .is_some_and(|owner| path.iter().rev().nth(2) == Some(&owner))
        {
            path.remove(path.len() - 2);
        }
        let is_member_call = name_use.path.contains('.');
        let is_import = name_use.kind == UseKind::Import;
        let mut imports = space.imports.iter();
        let import = imports.find(|import| is_import && import.target == name_use.path);
        // Only a value has a dot behind it in these languages.
        let is_member = name_use.path.contains('.') && matches!(language, Lang::Rust | Lang::C);
        // The module in `from name import other`; a script exports what it defines.
        let is_module = is_import && language != Lang::Script;
        // `name!` is a macro, and `name::other` is in a module or a type.
        let is_macro = self.target.kind == SymbolKind::Macro;
        let is_value = is_function(self.target)
            || matches!(self.target.kind, SymbolKind::Const | SymbolKind::Var);
        let is_other = match name_use.behind {
            Behind::Bang => !is_macro,
            Behind::Member => is_macro || is_value,
            Behind::Other => is_macro && !is_import && language == Lang::Rust,
        };
        // In Rust a field can have the name of a method: only the method is called.
        let signature = self.target.signature.as_deref().unwrap_or_default();
        let is_method = is_function(self.target) || has_word(signature, "fn");
        let is_other = is_other
            || is_method && name_use.is_key
            || language == Lang::Rust
                && self.owner.is_some()
                && match name_use.kind {
                    UseKind::Field => is_method,
                    UseKind::Call => is_member_call && !is_method,
                    _ => false,
                };
        let lead = match (&name_use.on_self, import) {
            _ if is_other => Lead::Unclear,
            (Some(own), _) => {
                let path = [&words(own)[..], &[self.target.name.as_str()]].concat();
                self.scopes.find(&path, space, line)
            }
            (_, Some(import)) => self.scopes.follow(import, &[], space, import.line),
            _ if is_member || is_module || name_use.is_unclear => Lead::Unknown,
            _ => self.scopes.find(&path, space, line),
        };
        lead == Lead::To(self.home.clone()) && !self.is_one_of_several
    }

    /// Of each place of the name whether it is matched as a use of the target.
    fn all(&self, scan: &Scan) -> Vec<Vec<bool>> {
        let own_file = |file: &&File| file.space.path == self.target.file;
        let own_file = scan.files.iter().find(own_file);
        let is_fixture = own_file.is_some_and(|file| file.is_fixture(self.target));
        let judge = |file: &File, name_use: &NameUse| match name_use.kind {
            // pytest gives a fixture to the parameter with its name.
            UseKind::Local
                if is_fixture
                    && is_test_path(&file.space.path)
                    && self.is_fixture_of(&file.space.path) =>
            {
                true
            }
            UseKind::Local | UseKind::Definition => false,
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
    let mut scan = Scan::of(names, &target.name, |_| true)?;
    let files = Files::new(names);
    let judge = Judge::new(&files, target, &scan)?;
    let judged = judge.all(&scan);
    let mut uses = Uses {
        resolved: Vec::new(),
        others: Vec::new(),
        definitions: BTreeSet::new(),
        mentions: std::mem::take(&mut scan.elsewhere),
        unread: std::mem::take(&mut scan.unread),
        tests: Vec::new(),
    };
    let mut helpers: BTreeMap<String, SymbolRecord> = BTreeMap::new();
    let is_variant = judge.owner_kind == Some(SymbolKind::Enum) && !is_function(target);
    for (file, own) in scan.files.iter().zip(judged) {
        for (name_use, is_known) in file.uses.iter().zip(own) {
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
            let around = file.around(name_use.line);
            let is_test = is_test_path(&file.space.path) || around.is_some_and(is_test_symbol);
            // A variant is chosen where it stands as a value.
            let kind = match name_use.kind {
                UseKind::Value | UseKind::Local if is_known && is_variant => UseKind::Construct,
                UseKind::Local if is_known => UseKind::Call,
                kind => kind,
            };
            if is_known && is_test && kind != UseKind::Import {
                let helper = around.filter(|sym| !file.is_test(sym));
                match helper.filter(|sym| sym.kind != SymbolKind::Class) {
                    Some(helper) => {
                        if is_function(helper) && helper.id != target.id {
                            helpers.insert(helper.id.clone(), helper.clone());
                        }
                    }
                    None => uses.tests.push(Test {
                        path: file.space.path.clone(),
                        line: name_use.line,
                        name: around.map(|sym| name_in_file(sym).to_string()),
                        via: None,
                    }),
                }
            }
            let list = match is_known {
                true => &mut uses.resolved,
                false => &mut uses.others,
            };
            list.push(Use {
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
            });
        }
    }
    uses.resolved.sort();
    uses.resolved.dedup();
    // Each line once, where it comes first: in `load::load()` the first is only the module. Calls
    // and imports are the likelier uses.
    let rank = |own: &Use| !matches!(own.kind, UseKind::Call | UseKind::Import);
    let key = |own: &Use| (own.is_test, rank(own));
    uses.others
        .sort_by(|a, b| key(a).cmp(&key(b)).then(a.cmp(b)));
    let known = uses.resolved.iter().map(|u| (u.path.clone(), u.line));
    let mut seen: HashSet<(String, u32)> = known.collect();
    uses.others
        .retain(|own| seen.insert((own.path.clone(), own.line)));
    let direct: HashSet<(String, Option<String>)> = uses
        .tests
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
        let judged = Judge::new(&files, helper, scan)?.all(scan);
        for (file, own) in scan.files.iter().zip(judged) {
            for (name_use, is_known) in file.uses.iter().zip(own) {
                let around = file.around(name_use.line).filter(|sym| file.is_test(sym));
                let is_call = !matches!(
                    name_use.kind,
                    UseKind::Definition | UseKind::Import | UseKind::Text
                );
                let Some(test) = around.filter(|_| is_call && is_known) else {
                    continue;
                };
                let name = Some(name_in_file(test).to_string());
                if !direct.contains(&(file.space.path.clone(), name.clone())) {
                    uses.tests.push(Test {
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
    uses.tests.dedup_by(is_same);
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
