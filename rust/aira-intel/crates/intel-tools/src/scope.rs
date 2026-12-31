//! Which definition a name means at a place, by the rules of the language: what the file defines
//! or imports there, followed by module path. It only says what the text establishes; a path that
//! cannot be followed is unclear. covers: AIRA-433

use std::cell::{Cell, OnceCell, RefCell};
use std::collections::{BTreeSet, HashMap, HashSet};
use std::path::Path;
use std::rc::Rc;

use intel_parse::ImportAlias;
use intel_proto::{SymbolKind, SymbolRecord};
use intel_store::within_deadline_ms;

use crate::util::{resolve_worktree_path, run_command_with_timeout};

/// An import can lead back to itself.
const MAX_STEPS: usize = 12;
const GIT_LS_FILES_TIMEOUT_MS: u64 = 5_000;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Lang {
    Python,
    Script,
    Rust,
    Go,
    C,
}

pub fn lang(path: &str) -> Lang {
    match path.rsplit('.').next().unwrap_or_default() {
        "py" | "pyi" => Lang::Python,
        "js" | "jsx" | "mjs" | "cjs" | "ts" | "tsx" | "mts" | "cts" => Lang::Script,
        "rs" => Lang::Rust,
        "go" => Lang::Go,
        _ => Lang::C,
    }
}

/// The symbols and imports of a file.
pub struct Space {
    pub path: String,
    pub symbols: Vec<SymbolRecord>,
    pub imports: Vec<ImportAlias>,
}

/// The parts of a path in the source.
pub fn words(path: &str) -> Vec<&str> {
    let words = path.split(['.', ':']);
    words.filter(|word| !word.is_empty()).collect()
}

fn split_path(path: &str) -> (&str, &str) {
    path.rsplit_once('/').unwrap_or(("", path))
}

fn joined(dir: &str, rest: &str) -> String {
    match (dir.is_empty(), rest.is_empty()) {
        (true, _) => rest.to_string(),
        (_, true) => dir.to_string(),
        _ => format!("{dir}/{rest}"),
    }
}

/// `path` as seen from the directory `dir`.
fn relative(dir: &str, path: &str) -> String {
    let mut at = dir.to_string();
    for part in path.split('/') {
        at = match part {
            "" | "." => at,
            ".." => split_path(&at).0.to_string(),
            _ => joined(&at, part),
        };
    }
    at
}

fn around<'a>(
    symbols: &'a [SymbolRecord],
    line: u32,
    kinds: &[SymbolKind],
) -> Option<&'a SymbolRecord> {
    let own = symbols
        .iter()
        .filter(|sym| kinds.contains(&sym.kind) && sym.start_line < line && line <= sym.end_line);
    own.max_by_key(|sym| sym.start_line)
}

const FUNCTIONS: [SymbolKind; 2] = [SymbolKind::Function, SymbolKind::Method];
const MODULES: [SymbolKind; 1] = [SymbolKind::Module];

/// Whether what stands at the line `from` of a file is known at `line`: the line where its scope
/// begins, so that the nearest one is the greatest. A module does not know what is around it.
pub fn sees(symbols: &[SymbolRecord], from: u32, line: u32) -> Option<u32> {
    let module = |line| around(symbols, line, &MODULES).map(|sym| sym.start_line);
    if module(from) != module(line) {
        return None;
    }
    let Some(function) = around(symbols, from, &FUNCTIONS) else {
        return Some(0);
    };
    // Its first line, with the defaults of its parameters, does not know what the body defines.
    let is_in = function.start_line < line && line <= function.end_line;
    is_in.then_some(function.start_line)
}

/// The module path of a line as a file path, without `mod.rs` and the like.
pub fn module_at(path: &str, symbols: &[SymbolRecord], line: u32) -> String {
    let (dir, file) = split_path(path);
    let stem = file.split('.').next().unwrap_or_default();
    let is_dir = match lang(path) {
        Lang::Go => true,
        Lang::Rust => matches!(stem, "mod" | "lib" | "main"),
        Lang::Python => stem == "__init__",
        Lang::Script => stem == "index",
        Lang::C => false,
    };
    let mut module = joined(dir, if is_dir { "" } else { stem });
    let mut own: Vec<&SymbolRecord> = symbols.iter().collect();
    own.retain(|sym| {
        sym.kind == SymbolKind::Module && sym.start_line < line && line <= sym.end_line
    });
    own.sort_by_key(|sym| sym.start_line);
    for sym in own {
        module = joined(&module, &sym.name);
    }
    module
}

/// A definition, and from where it can be named.
pub struct Definition {
    path: String,
    line: u32,
    /// Its name, after that of its type.
    words: Vec<String>,
    module: String,
    /// Its scope, if only its file can name it.
    local: Option<u32>,
}

impl Definition {
    /// `sym`, or its member `member`. `symbols` are those of its file.
    pub fn new(sym: &SymbolRecord, words: Vec<String>, symbols: &[SymbolRecord]) -> Self {
        let signature = sym.signature.as_deref().unwrap_or_default();
        let is_static = lang(&sym.file) == Lang::C && signature.starts_with("static ");
        let function = around(symbols, sym.start_line, &FUNCTIONS).map(|sym| sym.start_line);
        Self {
            path: sym.file.clone(),
            line: sym.start_line,
            words,
            module: module_at(&sym.file, symbols, sym.start_line),
            local: function.or(is_static.then_some(0)),
        }
    }

    /// Equal for all definitions of one thing: a name can be defined twice in one scope, as for
    /// two platforms.
    pub fn home(&self) -> String {
        let local = self.local.map_or(String::new(), |line| line.to_string());
        format!("{}#{local}:{}", self.module, self.words.join("."))
    }
}

/// Where a path leads.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Lead {
    /// To the definition with this [`Definition::home`].
    To(String),
    /// To a module that does not define it. This is the only definition in the modules below, and
    /// nothing here has read how it is handed on.
    Near(String),
    /// Out of the project: a module of the standard library, one that the manifest gets from
    /// elsewhere, or a name that no file or directory of the project has.
    Outside,
    /// To one of several, or on from a module that cannot be followed.
    Unclear,
    /// The file does not say what the name is.
    Unknown,
}

impl Lead {
    fn of(homes: impl Iterator<Item = String>) -> Self {
        let mut homes: BTreeSet<String> = homes.collect();
        match (homes.pop_first(), homes.is_empty()) {
            (None, _) => Self::Unknown,
            (Some(home), true) => Self::To(home),
            _ => Self::Unclear,
        }
    }

    fn home(&self) -> Option<&String> {
        match self {
            Self::To(home) | Self::Near(home) => Some(home),
            _ => None,
        }
    }

    /// Where several bindings of one name lead.
    fn all(leads: impl Iterator<Item = Self>) -> Self {
        let same = |a: Self, b: Self| match (a.home(), b.home()) {
            _ if a == b => a,
            (Some(own), Some(other)) if own == other => Self::To(own.clone()),
            _ => Self::Unclear,
        };
        leads.reduce(same).unwrap_or(Self::Unknown)
    }
}

/// The definitions of a name, and the project that uses it.
pub struct Scopes<'a> {
    worktree: &'a Path,
    defs: Vec<Definition>,
    /// The directories in which absolute imports can begin.
    roots: BTreeSet<String>,
    steps: Cell<usize>,
    reached: RefCell<HashMap<String, Lead>>,
    manifests: RefCell<HashMap<String, Option<Rc<toml::Table>>>>,
    /// The names of all files and directories of the project.
    stems: OnceCell<Option<HashSet<String>>>,
}

impl<'a> Scopes<'a> {
    pub fn new(worktree: &'a Path, defs: Vec<Definition>) -> Self {
        let modules = defs.iter().map(|def| def.module.as_str());
        let mut roots: BTreeSet<&str> = modules
            .flat_map(|module| module.match_indices('/').map(|(at, _)| &module[..at]))
            .collect();
        roots.insert("");
        // A directory in a Python package is no root.
        roots.retain(|root| !worktree.join(root).join("__init__.py").exists());
        Self {
            worktree,
            roots: roots.into_iter().map(String::from).collect(),
            defs,
            steps: Cell::new(0),
            reached: RefCell::default(),
            manifests: RefCell::default(),
            stems: OnceCell::new(),
        }
    }

    pub fn add(&mut self, def: Definition) {
        self.defs.push(def);
    }

    /// What the path `own` means at a line of `space`.
    pub fn find(&self, own: &[&str], space: &Space, line: u32) -> Lead {
        let steps = self.steps.get();
        if own.is_empty() || steps >= MAX_STEPS {
            return if own.is_empty() {
                Lead::Unknown
            } else {
                Lead::Unclear
            };
        }
        self.steps.set(steps + 1);
        let found = self.find_here(own, space, line);
        self.steps.set(steps);
        found
    }

    fn find_here(&self, own: &[&str], space: &Space, line: u32) -> Lead {
        let lang = lang(&space.path);
        if lang == Lang::C {
            return self.find_in_c(own, space, line);
        }
        // What the file defines, or in Go the package.
        let dir = split_path(&space.path).0;
        let here = self.defs.iter().filter(|def| def.words == own);
        let here = here.filter_map(|def| {
            let scope = if def.path == space.path {
                sees(&space.symbols, def.line, line)
            } else {
                let is_beside = lang == Lang::Go && split_path(&def.path).0 == dir;
                (is_beside && def.local.is_none()).then_some(0)
            };
            Some((scope?, def.home()))
        });
        let here: Vec<(u32, String)> = here.collect();
        let defined = here.iter().map(|(scope, _)| *scope).max();

        // What it imports under the longest beginning of the path.
        let seen = space.imports.iter().filter_map(|import| {
            let scope = sees(&space.symbols, import.line, line)?;
            Some((scope, words(&import.alias), import))
        });
        let seen: Vec<(u32, Vec<&str>, &ImportAlias)> = seen.collect();
        for n in (1..=own.len()).rev() {
            let named = seen.iter().filter(|(_, alias, _)| *alias == own[..n]);
            let Some(nearest) = named.clone().map(|(scope, ..)| *scope).max() else {
                continue;
            };
            // Of two in one scope, as after a `try`, either can be the one.
            if defined.is_some_and(|own| own > nearest) {
                break;
            }
            let mut named: Vec<&ImportAlias> = named
                .filter(|(scope, ..)| *scope == nearest)
                .map(|(.., import)| *import)
                .collect();
            if lang == Lang::Rust && named.len() > 1 {
                // `mod queue;` is beside `use queue::queue;`, for it names no function.
                named.retain(|import| import.target != import.alias);
            }
            let both = here.iter().filter(|(scope, _)| *scope == nearest);
            let mut both = both.map(|(_, home)| home.clone()).peekable();
            // An `impl` here of an imported type: no second type can have its name in a scope.
            if lang == Lang::Rust && both.peek().is_some() {
                return Lead::of(both);
            }
            let leads = named
                .iter()
                .map(|import| self.follow(import, &own[n..], space, line));
            return Lead::all(leads.chain(both.map(Lead::To)));
        }
        if defined.is_some() {
            let own = here
                .into_iter()
                .filter(|(scope, _)| Some(*scope) == defined);
            return Lead::of(own.map(|(_, home)| home));
        }
        // The first word is something else that the file defines, whose members are not known.
        let is_own = |sym: &SymbolRecord| {
            sym.name == own[0]
                && sym.parent_symbol.is_none()
                && !matches!(sym.kind, SymbolKind::Module | SymbolKind::Other)
                && sees(&space.symbols, sym.start_line, line).is_some()
        };
        if space.symbols.iter().any(is_own) {
            return Lead::Unknown;
        }
        let found = match lang == Lang::Rust && own.len() > 1 {
            true => self.rust_path(own, space, line),
            false => Lead::Unknown,
        };
        if found.home().is_some() || found == Lead::Outside {
            return found;
        }
        // An import of all names says nothing if it does not have this one.
        let globs = seen.iter().filter(|(_, alias, _)| *alias == ["*"]);
        let globs = globs.map(|(.., import)| self.follow(import, own, space, line));
        match Lead::all(globs.filter(|lead| lead.home().is_some())) {
            Lead::Unknown => found,
            from_glob => from_glob,
        }
    }

    /// C has one space of names for all files, but for what is static.
    fn find_in_c(&self, own: &[&str], space: &Space, line: u32) -> Lead {
        let named = self.defs.iter().filter(|def| def.words == own);
        let here = named.clone().filter(|def| def.path == space.path);
        let scope = |def: &Definition| sees(&space.symbols, def.line, line);
        if let Some(nearest) = here.clone().filter_map(scope).max() {
            let here = here.filter(|def| scope(def) == Some(nearest));
            return Lead::of(here.map(Definition::home));
        }
        Lead::of(
            named
                .filter(|def| def.local.is_none())
                .map(Definition::home),
        )
    }

    /// Where an import leads, and on to its member `rest`.
    pub fn follow(&self, import: &ImportAlias, rest: &[&str], space: &Space, line: u32) -> Lead {
        let dir = split_path(&space.path).0;
        let target = import.target.as_str();
        let with_rest = |module: &str| joined(module, &rest.join("/"));
        match lang(&space.path) {
            Lang::Go => {
                let own = self.defs.iter().filter(|def| {
                    let is_it = def.local.is_none() && def.words == rest;
                    is_it && self.is_go_import(target, split_path(&def.path).0)
                });
                // A package hands nothing on.
                match Lead::of(own.map(Definition::home)) {
                    // More words are the member of a variable of the package.
                    Lead::Unknown if rest.len() == 1 => Lead::Outside,
                    found => found,
                }
            }
            Lang::Rust => self.rust_path(&[&words(target), rest].concat(), space, line),
            Lang::Python => {
                let path = with_rest(&words(target).join("/"));
                match target.len() - target.trim_start_matches('.').len() {
                    0 => match self.below_a_root(&path) {
                        Lead::Unknown if !self.has_stem(&path) => Lead::Outside,
                        found => found,
                    },
                    dots => {
                        let up = "../".repeat(dots - 1);
                        self.reach(&relative(dir, &format!("{up}{path}")))
                    }
                }
            }
            Lang::Script => {
                let (module, name) = target.split_once("::").unwrap_or((target, ""));
                let (stem, extension) = module.rsplit_once('.').unwrap_or((module, ""));
                let is_script = matches!(extension, "js" | "jsx" | "mjs" | "cjs" | "ts" | "tsx");
                let module = if is_script { stem } else { module };
                let module = module.strip_suffix("/index").unwrap_or(module);
                // What a module exports by default is taken to have the name that it is given.
                let is_default = name.is_empty() && rest.is_empty();
                let name = if is_default {
                    import.alias.as_str()
                } else {
                    name
                };
                let path = with_rest(&joined(module, name));
                let root = module.strip_prefix("@/").or(module.strip_prefix("~/"));
                // Any other name can be an alias from the configuration of a build tool.
                match root {
                    _ if module.starts_with('.') => self.reach(&relative(dir, &path)),
                    Some(_) => self.below_a_root(&path[2..]),
                    None => self.below_a_root(&path),
                }
            }
            Lang::C => Lead::Unknown,
        }
    }

    fn rust_path(&self, own: &[&str], space: &Space, line: u32) -> Lead {
        let path = space.path.as_str();
        let here = module_at(path, &space.symbols, line);
        let file = module_at(path, &[], 0);
        let dirs = ["src", "tests", "benches", "examples"];
        let last = |name: &&str| {
            let mut above = path.match_indices('/').map(|(at, _)| &path[..at]);
            above.rfind(|dir| split_path(dir).1 == *name)
        };
        let root = dirs.iter().find_map(last).unwrap_or(split_path(path).0);
        // Every file in `tests` is a crate; its modules are in the same directory.
        let is_crate = split_path(path).0 == root && split_path(root).1 != "src";
        let within = |module: &str, rest: &[&str]| {
            let module = if is_crate && module == file {
                root
            } else {
                module
            };
            joined(module, &rest.join("/"))
        };
        // `mod core;` in this file is nearer than the crate.
        let is_module = |name: &str| {
            let mut declared = space.imports.iter();
            let mut inside = space.symbols.iter();
            declared.any(|import| import.alias == name && import.target == name)
                || inside.any(|sym| sym.kind == SymbolKind::Module && sym.name == name)
        };
        match own[0] {
            "std" | "core" | "alloc" if !is_module(own[0]) => Lead::Outside,
            "crate" => self.reach(&within(if is_crate { &file } else { root }, &own[1..])),
            "self" | "super" => {
                let mut rest = own;
                let mut at = here;
                let mut line = line;
                while let [first @ ("self" | "super"), left @ ..] = rest {
                    if *first == "super" {
                        at = split_path(&at).0.to_string();
                        line = around(&space.symbols, line, &MODULES).map_or(0, |m| m.start_line);
                    }
                    rest = left;
                }
                // A module in the file knows its imports too.
                if line > 0 && !rest.is_empty() && module_at(path, &space.symbols, line) == at {
                    match self.find(rest, space, line) {
                        Lead::Unknown => {}
                        found => return found,
                    }
                }
                self.reach(&within(&at, rest))
            }
            first => {
                let beside = self.reach(&within(&here, own));
                if beside.home().is_some() || is_module(first) {
                    return beside;
                }
                match self.crate_dir(first, split_path(path).0) {
                    Some(Some(dir)) => {
                        self.reach(&joined(&joined(&dir, "src"), &own[1..].join("/")))
                    }
                    Some(None) => Lead::Outside,
                    // `use Kind::*` after `use crate::kind::Kind`.
                    None if space
                        .imports
                        .iter()
                        .any(|i| i.alias == first && i.target != first) =>
                    {
                        self.find(own, space, line)
                    }
                    None => beside,
                }
            }
        }
    }

    /// A path from a directory where imports begin, which the importing file does not name.
    fn below_a_root(&self, path: &str) -> Lead {
        let leads = self
            .roots
            .iter()
            .map(|root| self.reach(&joined(root, path)));
        Lead::all(leads.filter(|lead| lead.home().is_some()))
    }

    /// Whether a file or directory of the project can have the first name of `path`, wherever it
    /// is: a program can add any directory to those where imports begin.
    fn has_stem(&self, path: &str) -> bool {
        let name = path.split('/').next().unwrap_or_default();
        let stems = self.stems.get_or_init(|| self.list_stems());
        stems.as_ref().is_none_or(|all| all.contains(name))
    }

    /// `None` if the files cannot be listed, or if the project is itself a package, whose name is
    /// not in it. The index does not have all files, so it is not asked.
    fn list_stems(&self) -> Option<HashSet<String>> {
        let argv = "git ls-files -z --cached --others --exclude-standard";
        let argv: Vec<String> = argv.split(' ').map(String::from).collect();
        let limit = within_deadline_ms(GIT_LS_FILES_TIMEOUT_MS);
        let out = run_command_with_timeout(&argv, self.worktree, None, limit).ok()?;
        if out.timed_out || out.status_code != Some(0) {
            return None;
        }
        let files = String::from_utf8_lossy(&out.stdout);
        let files = files.split('\0');
        let is_package = files.clone().any(|path| path == "__init__.py");
        let stem = |part: &str| part.split('.').next().map(String::from);
        (!is_package).then(|| {
            files
                .flat_map(|path| path.split('/'))
                .filter_map(stem)
                .collect()
        })
    }

    /// Whether `path` ends in the name of a definition, with its type.
    fn is_wanted(&self, path: &str) -> bool {
        let own: Vec<&str> = path.split('/').collect();
        self.defs.iter().any(|def| {
            let at = own.len().checked_sub(def.words.len());
            at.is_some_and(|at| def.words == own[at..])
        })
    }

    /// The definition with the full path `path`. A module can hand on what one below it defines.
    fn reach(&self, path: &str) -> Lead {
        if !self.is_wanted(path) {
            return Lead::Unknown;
        }
        if let Some(known) = self.reached.borrow().get(path) {
            return known.clone();
        }
        let found = self.look_up(path);
        let mut reached = self.reached.borrow_mut();
        reached.insert(path.to_string(), found.clone());
        found
    }

    fn look_up(&self, path: &str) -> Lead {
        let shared = || self.defs.iter().filter(|def| def.local.is_none());
        let exact = shared().filter(|def| joined(&def.module, &def.words.join("/")) == path);
        match Lead::of(exact.map(Definition::home)) {
            Lead::Unknown => {}
            found => return found,
        }
        let below = shared().filter(|def| {
            let module = path.strip_suffix(&def.words.join("/"));
            module.is_some_and(|module| def.module.starts_with(module) && !module.is_empty())
        });
        match Lead::of(below.map(Definition::home)) {
            Lead::To(home) => Lead::Near(home),
            _ => Lead::Unclear,
        }
    }

    /// The directory of the crate that is called `name` in a file of `dir`: `Some(None)` if it is
    /// not of this project, `None` if there is no crate of this name.
    fn crate_dir(&self, name: &str, dir: &str) -> Option<Option<String>> {
        let (own, manifest) = self.manifest(dir, |all| all.contains_key("package"))?;
        let called = |table: &str| {
            let own = manifest.get(table)?.get("name")?.as_str()?;
            Some(own.replace('-', "_"))
        };
        if called("lib").or_else(|| called("package")).as_deref() == Some(name) {
            return Some(Some(own));
        }
        let entry = |table: &toml::Value| {
            let mut all = table.as_table()?.iter();
            all.find(|(key, _)| key.replace('-', "_") == name)
                .map(|(_, value)| value.clone())
        };
        let kinds = ["dependencies", "dev-dependencies", "build-dependencies"];
        let targets = manifest.get("target").and_then(|all| all.as_table());
        let targets = targets.into_iter().flat_map(|all| all.values());
        let targets = targets.filter_map(|target| target.as_table());
        let mut tables = std::iter::once(&*manifest).chain(targets);
        let own_entry = tables.find_map(|table| {
            let mut own = kinds.iter().filter_map(|kind| table.get(*kind));
            own.find_map(entry)
        })?;
        let (from, found) = match own_entry.get("workspace") {
            Some(_) => {
                let (root, all) = self.manifest(&own, |all| all.contains_key("workspace"))?;
                let all = all.get("workspace")?.get("dependencies")?;
                (root, entry(all)?)
            }
            None => (own, own_entry),
        };
        let path = found.get("path").and_then(|path| path.as_str());
        Some(path.map(|path| relative(&from, path)))
    }

    /// The nearest `Cargo.toml` above `dir` that is `wanted`, and its directory.
    fn manifest(
        &self,
        dir: &str,
        wanted: impl Fn(&toml::Table) -> bool,
    ) -> Option<(String, Rc<toml::Table>)> {
        let mut at = dir;
        loop {
            let read = |text: &str| text.parse().ok();
            let own = self.read(&joined(at, "Cargo.toml"), read);
            if let Some(own) = own.filter(|own| wanted(own)) {
                return Some((at.to_string(), own));
            }
            if at.is_empty() {
                return None;
            }
            at = split_path(at).0;
        }
    }

    /// Whether the import path `target` is that of the package in `dir`.
    fn is_go_import(&self, target: &str, dir: &str) -> bool {
        let mut root = dir;
        loop {
            let read = |text: &str| {
                let own = text.lines().find_map(|line| line.strip_prefix("module "))?;
                let own = own.split("//").next()?.trim().trim_matches('"');
                Some(toml::Table::from_iter([("module".into(), own.into())]))
            };
            if let Some(own) = self.read(&joined(root, "go.mod"), read) {
                let module = own["module"].as_str().unwrap_or_default();
                let below = dir[root.len()..].trim_start_matches('/');
                return joined(module, below) == target;
            }
            if root.is_empty() {
                return !dir.is_empty() && (target == dir || target.ends_with(&format!("/{dir}")));
            }
            root = split_path(root).0;
        }
    }

    fn read(
        &self,
        path: &str,
        parse: impl Fn(&str) -> Option<toml::Table>,
    ) -> Option<Rc<toml::Table>> {
        let mut known = self.manifests.borrow_mut();
        let own = known.entry(path.to_string()).or_insert_with(|| {
            let full = resolve_worktree_path(self.worktree, path).ok()?;
            parse(&std::fs::read_to_string(full).ok()?).map(Rc::new)
        });
        own.clone()
    }
}
