//! Which definition a name means at a place, matched from the text by the rules of the language:
//! what the file defines or imports there, followed by module path. There is no compiler, so a rare
//! layout can mislead it; a path that cannot be followed is unclear. covers: AIRA-433

use std::cell::RefCell;
use std::collections::{BTreeSet, HashMap};
use std::path::Path;
use std::rc::Rc;
use std::sync::Arc;

use intel_parse::ImportAlias;
use intel_proto::{SymbolKind, SymbolRecord};

use crate::refs::Files;
use crate::util::resolve_worktree_path;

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

/// A file, with what it defines, imports and (a script) exports.
#[derive(Default)]
pub struct Space {
    pub path: String,
    pub text: String,
    pub symbols: Vec<SymbolRecord>,
    pub imports: Vec<ImportAlias>,
    pub exports: Vec<ImportAlias>,
}

impl Space {
    /// The package of a Go file: the tests in a directory can have one of their own.
    fn package(&self) -> &str {
        let mut lines = self.text.lines();
        let own = lines.find_map(|line| line.strip_prefix("package "));
        own.and_then(|own| own.split_whitespace().next())
            .unwrap_or_default()
    }

    /// Whether `import *` gives this name of a Python module.
    fn is_in_star(&self, name: &str) -> bool {
        match self.text.contains("__all__") {
            true => ['"', '\''].iter().any(|quote| {
                let quoted = format!("{quote}{name}{quote}");
                self.text.contains(&quoted)
            }),
            false => !name.starts_with('_'),
        }
    }

    /// Whether a `use` in Rust hands its names on.
    fn is_handed_on(&self, import: &ImportAlias) -> bool {
        let line = self.text.lines().nth(import.line as usize - 1);
        let before = line.and_then(|line| line.split("use ").next());
        before.is_some_and(|before| before.contains("pub"))
    }

    /// Whether a script imports what another exports by default under this name.
    fn is_default(&self, import: &ImportAlias) -> bool {
        let is_import = |word: &str| {
            let own = format!("{word} {}", import.alias);
            let mut rest = self.text.split(&own).skip(1);
            rest.any(|rest| rest.starts_with([' ', ',']))
        };
        !import.target.contains("::")
            && import.alias != "*"
            && (is_import("import") || is_import("import type"))
    }
}

/// The parts of a path in the source.
pub fn words(path: &str) -> Vec<&str> {
    let words = path.split(['.', ':']);
    words.filter(|word| !word.is_empty()).collect()
}

fn split_path(path: &str) -> (&str, &str) {
    path.rsplit_once('/').unwrap_or(("", path))
}

/// `dir` and the directories above it, up to the root of the worktree.
fn ancestors(dir: &str) -> impl Iterator<Item = &str> {
    std::iter::successors(Some(dir), |own| {
        (!own.is_empty()).then(|| split_path(own).0)
    })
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
    let stem = match lang(path) {
        // `a.test.ts` is not `a.ts`.
        Lang::Script => {
            let stem = file.rsplit_once('.').map_or(file, |(stem, _)| stem);
            stem.strip_suffix(".d").unwrap_or(stem)
        }
        _ => file.split('.').next().unwrap_or_default(),
    };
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

/// Whether the module `from` is `module` or in it.
fn is_within(from: &str, module: &str) -> bool {
    let below = from.strip_prefix(module);
    below.is_some_and(|below| below.is_empty() || module.is_empty() || below.starts_with('/'))
}

/// A signature in Rust, which begins with the attributes.
pub fn without_attributes(signature: &str) -> &str {
    let mut item = signature;
    while let Some((_, rest)) = item.split_once("] ").filter(|_| item.starts_with("#[")) {
        item = rest;
    }
    item
}

/// A definition, and from where it can be named.
pub struct Definition {
    path: String,
    line: u32,
    /// Its name, after that of its type.
    words: Vec<String>,
    module: String,
    /// What tells apart modules of one path: a library and its program, or the packages of Go.
    package: String,
    /// Its scope, if only its file can name it.
    local: Option<u32>,
    /// Whether another module in Rust can name it.
    is_public: bool,
    /// A macro that Rust puts in the root of its crate.
    is_exported: bool,
}

impl Definition {
    /// `sym`, or its member `member`, in the file `space`.
    pub fn new(sym: &SymbolRecord, words: Vec<String>, space: &Space) -> Self {
        let signature = sym.signature.as_deref().unwrap_or_default();
        let is_static = lang(&sym.file) == Lang::C && signature.starts_with("static ");
        let function = around(&space.symbols, sym.start_line, &FUNCTIONS);
        let function = function.map(|sym| sym.start_line);
        let package = match lang(&sym.file) {
            Lang::Go => space.package(),
            Lang::Rust if split_path(&sym.file).1 == "main.rs" => "main",
            _ => "",
        };
        Self {
            path: sym.file.clone(),
            line: sym.start_line,
            words,
            module: module_at(&sym.file, &space.symbols, sym.start_line),
            package: package.to_string(),
            local: function.or(is_static.then_some(0)),
            is_public: without_attributes(signature).starts_with("pub"),
            is_exported: sym.kind == SymbolKind::Macro && signature.contains("macro_export"),
        }
    }

    /// Equal for all definitions of one thing: a name can be defined twice in one scope, as for
    /// two platforms.
    pub fn home(&self) -> String {
        let local = self.local.map_or(String::new(), |line| line.to_string());
        let (module, package) = (&self.module, &self.package);
        format!("{module}@{package}#{local}:{}", self.words.join("."))
    }
}

/// Where a path leads.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Lead {
    /// To the definition with this [`Definition::home`].
    To(String),
    /// To one of several, out of the project, or to something that is not known here.
    Unclear,
    /// What was read does not have the name.
    Unknown,
    /// Back to a path that is being followed: this says nothing.
    Again,
}

impl Lead {
    fn of(homes: impl Iterator<Item = String>) -> Self {
        Self::all(homes.map(Self::To))
    }

    /// Where several bindings of one name lead.
    fn all(leads: impl Iterator<Item = Self>) -> Self {
        let same = |a: Self, b: Self| match (a, b) {
            (Self::Again, other) | (other, Self::Again) => other,
            (a, b) if a == b => a,
            _ => Self::Unclear,
        };
        leads.reduce(same).unwrap_or(Self::Unknown)
    }

    /// The same for places of which only one has to have the name.
    fn any(leads: impl Iterator<Item = Self>) -> Self {
        Self::all(leads.filter(|lead| *lead != Self::Unknown))
    }

    /// For a name that is bound: if that does not lead to a definition, it is something else.
    fn bound(self) -> Self {
        match self {
            Self::Unknown => Self::Unclear,
            lead => lead,
        }
    }

    fn is_found(&self) -> bool {
        matches!(self, Self::To(_))
    }
}

/// What is known of the paths, each as seen from a module.
#[derive(Default)]
struct Reached {
    known: HashMap<(String, String), Lead>,
    /// Those that are being followed.
    open: Vec<(String, String)>,
    /// Those that were found while a path led back to an open one, so that a part can be missing.
    partial: Vec<(String, String)>,
    is_partial: bool,
    /// The imports that are being followed, by file: one can lead back to itself, as `use load::load`
    /// does if no file has the module.
    imports: Vec<(String, ImportAlias)>,
}

/// The definitions of a name, and the project that uses it.
pub struct Scopes<'a> {
    worktree: &'a Path,
    lang: Lang,
    /// The words of the target.
    wanted: Vec<String>,
    defs: Vec<Definition>,
    /// The directories in which absolute imports can begin.
    roots: BTreeSet<String>,
    files: &'a Files<'a>,
    reached: RefCell<Reached>,
    manifests: RefCell<HashMap<String, Option<Rc<toml::Table>>>>,
}

impl<'a> Scopes<'a> {
    pub fn new(files: &'a Files<'a>, target: &Definition, defs: Vec<Definition>) -> Self {
        let worktree = files.worktree();
        let modules = defs.iter().map(|def| def.module.as_str());
        let mut roots: BTreeSet<&str> = modules
            .flat_map(|module| module.match_indices('/').map(|(at, _)| &module[..at]))
            .collect();
        roots.insert("");
        // A directory in a Python package is no root.
        roots.retain(|root| !worktree.join(root).join("__init__.py").exists());
        Self {
            worktree,
            lang: lang(&target.path),
            wanted: target.words.clone(),
            roots: roots.into_iter().map(String::from).collect(),
            defs,
            files,
            reached: RefCell::default(),
            manifests: RefCell::default(),
        }
    }

    pub fn add(&mut self, def: Definition) {
        self.defs.push(def);
    }

    /// What the path `own` means at a line of `space`.
    pub fn find(&self, own: &[&str], space: &Space, line: u32) -> Lead {
        self.find_as(own, space, line, true)
    }

    /// The same, or without `all` only what the file gives to those outside of it.
    fn find_as(&self, own: &[&str], space: &Space, line: u32, all: bool) -> Lead {
        if own.is_empty() {
            return Lead::Unknown;
        }
        let lang = lang(&space.path);
        if lang == Lang::C {
            return self.find_in_c(own, space, line);
        }
        // What the file defines, or in Go the package.
        let (dir, file) = split_path(&space.path);
        let is_root = matches!(file, "lib.rs" | "main.rs");
        let package = space.package();
        let is_given = |is_public: bool| match lang {
            _ if all => true,
            Lang::Python => space.is_in_star(own[0]),
            _ => is_public,
        };
        let here = self.defs.iter().filter(|def| def.words == own);
        let here = here.filter_map(|def| {
            let scope = if is_root && def.is_exported && is_within(&def.path, dir) {
                Some(0)
            } else if !is_given(def.is_public) {
                None
            } else if def.path == space.path {
                sees(&space.symbols, def.line, line)
            } else {
                let is_beside =
                    lang == Lang::Go && split_path(&def.path).0 == dir && def.package == package;
                (is_beside && def.local.is_none()).then_some(0)
            };
            Some((scope?, def.home()))
        });
        let here: Vec<(u32, String)> = here.collect();
        let defined = here.iter().map(|(scope, _)| *scope).max();

        // What it imports under the longest beginning of the path.
        let seen = space.imports.iter().filter_map(|import| {
            let scope = sees(&space.symbols, import.line, line)?;
            let is_given = is_given(lang == Lang::Rust && space.is_handed_on(import));
            is_given.then(|| (scope, words(&import.alias), import))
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
            // A binding as near as the import, as `Kind = Other` after it: the name can be either.
            let is_bound = |at: &u32| sees(&space.symbols, *at, line) >= Some(nearest);
            if lang == Lang::Python && self.files.bindings(space, own[0]).iter().any(is_bound) {
                return Lead::Unclear;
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
            return Lead::all(leads.chain(both.map(Lead::To))).bound();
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
            return Lead::Unclear;
        }
        let found = match lang == Lang::Rust && own.len() > 1 && all {
            true => self.rust_path(own, space, line),
            false => Lead::Unknown,
        };
        // A path that leads out of the project, or to one of several, ends the search too.
        if found.is_found() || found == Lead::Unclear {
            return found;
        }
        let globs = seen.iter().filter(|(_, alias, _)| *alias == ["*"]);
        let globs = globs.map(|(.., import)| self.follow(import, own, space, line));
        // In Rust two of them cannot give one name. In Python the last one does.
        let from_glob = match lang {
            Lang::Rust => Lead::any(globs.filter(Lead::is_found)),
            _ => Lead::any(globs),
        };
        match from_glob {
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
        let own = (space.path.clone(), import.clone());
        let mut reached = self.reached.borrow_mut();
        if reached.imports.contains(&own) {
            reached.is_partial = true;
            return Lead::Again;
        }
        reached.imports.push(own);
        drop(reached);
        let found = self.lead_of(import, rest, space, line);
        self.reached.borrow_mut().imports.pop();
        found
    }

    fn lead_of(&self, import: &ImportAlias, rest: &[&str], space: &Space, line: u32) -> Lead {
        let dir = split_path(&space.path).0;
        let target = import.target.as_str();
        let with_rest = |module: &str| joined(module, &rest.join("/"));
        match lang(&space.path) {
            Lang::Go => {
                let of_package = self.defs.iter().filter(|def| {
                    let is_test = def.path.ends_with("_test.go") && def.package.ends_with("_test");
                    !is_test && self.is_go_import(target, split_path(&def.path).0)
                });
                let of_package: Vec<&Definition> = of_package.collect();
                let own = of_package.iter();
                let own = own.filter(|def| def.local.is_none() && def.words == rest);
                // A package hands nothing on.
                match of_package.is_empty() {
                    true => Lead::Unclear,
                    false => Lead::of(own.map(|def| def.home())),
                }
            }
            Lang::Rust => self.rust_path(&[&words(target), rest].concat(), space, line),
            Lang::Python => {
                let path = with_rest(&words(target).join("/"));
                // Only `import *` does not give all names.
                let all = import.alias != "*";
                match target.len() - target.trim_start_matches('.').len() {
                    0 => self.below_a_root(&path, dir, all),
                    dots => {
                        let up = "../".repeat(dots - 1);
                        let path = relative(dir, &format!("{up}{path}"));
                        self.reach(&path, if all { &path } else { "" })
                    }
                }
            }
            Lang::Script => {
                let (module, name) = target.split_once("::").unwrap_or((target, ""));
                if module.is_empty() {
                    // An export of what the file itself has.
                    return self.find(&[&[name], rest].concat(), space, 0).bound();
                }
                let (stem, extension) = module.rsplit_once('.').unwrap_or((module, ""));
                let is_script = matches!(extension, "js" | "jsx" | "mjs" | "cjs" | "ts" | "tsx");
                let module = if is_script { stem } else { module };
                let module = module.strip_suffix("/index").unwrap_or(module);
                let name = match space.is_default(import) {
                    true => "default",
                    false => name,
                };
                let path = with_rest(&joined(module, name));
                let root = module.strip_prefix("@/").or(module.strip_prefix("~/"));
                // Any other name can be an alias from the configuration of a build tool.
                match root {
                    _ if module.starts_with('.') => self.reach(&relative(dir, &path), ""),
                    Some(_) => self.below_a_root(&path[2..], dir, false),
                    None => self.below_a_root(&path, dir, false),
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
        let mut root = dirs.iter().find_map(last).unwrap_or(split_path(path).0);
        // A program beside the library, unless `bin` is a module of that.
        let programs = joined(root, "bin");
        if is_within(path, &programs) && self.files_of(&programs, Lang::Rust).is_empty() {
            let below = &path[programs.len() + 1..];
            let len = below.find('/').map_or(0, |len| len + 1);
            root = &path[..programs.len() + len];
        }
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
            "std" | "core" | "alloc" if !is_module(own[0]) => Lead::Unclear,
            "crate" => self.reach(
                &within(if is_crate { &file } else { root }, &own[1..]),
                &here,
            ),
            "self" | "super" => {
                let mut rest = own;
                let mut at = here.clone();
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
                self.reach(&within(&at, rest), &here)
            }
            first => {
                let beside = self.reach(&within(&here, own), &here);
                if beside.is_found() || is_module(first) {
                    return beside;
                }
                match self.crate_dir(first, split_path(path).0) {
                    Some(Some(dir)) => {
                        let path = joined(&joined(&dir, "src"), &own[1..].join("/"));
                        self.reach(&path, &here)
                    }
                    Some(None) => Lead::Unclear,
                    // `use Kind::*` after `use crate::kind::Kind`.
                    None if space.imports.iter().any(|i| {
                        let is_it = i.alias == first && i.target != first;
                        is_it && sees(&space.symbols, i.line, line).is_some()
                    }) =>
                    {
                        self.find(own, space, line)
                    }
                    None => beside,
                }
            }
        }
    }

    /// A path from a directory where imports begin, which the importing file does not name.
    /// `dir` is the directory of that. A module that is only a file is one of a program beside it:
    /// elsewhere `import select` is that of the standard library. A package or module of the first
    /// name in a directory of the importer below the root is nearer: the path can be that one.
    fn below_a_root(&self, path: &str, dir: &str, all: bool) -> Lead {
        let first = path.split('/').next().unwrap_or_default();
        let leads = self.roots.iter().filter_map(|root| {
            let is_package = self.worktree.join(joined(root, first)).is_dir();
            if !self.is_module(&joined(root, first)) {
                return None;
            }
            let mut nearer = ancestors(dir).take_while(|own| !is_within(root, own));
            let nearer = nearer.find(|own| self.is_module(&joined(own, first)));
            // A nearer root has its own lead.
            if nearer.is_some_and(|own| self.roots.contains(own)) {
                return None;
            }
            let path = joined(root, path);
            Some(
                match (is_package || is_within(dir, root)) && nearer.is_none() {
                    true => self.reach(&path, if all { &path } else { "" }),
                    false => Lead::Unclear,
                },
            )
        });
        let leads: Vec<Lead> = leads.collect();
        match leads.is_empty() {
            true => Lead::Unclear,
            false => Lead::any(leads.into_iter()),
        }
    }

    /// Whether a module of the path `module` is in the project: a directory or a file.
    fn is_module(&self, module: &str) -> bool {
        self.worktree.join(module).is_dir() || !self.files_of(module, self.lang).is_empty()
    }

    /// Whether `path` ends in the name of the target, with its type. A second name is not followed.
    fn is_wanted(&self, path: &str) -> bool {
        let own: Vec<&str> = path.split('/').collect();
        let at = own.len().checked_sub(self.wanted.len());
        // What a module exports by default has its name there.
        own.contains(&"default") || at.is_some_and(|at| self.wanted == own[at..])
    }

    /// Where the full path `path` leads, asked in the module `from`: only a module and those in it
    /// know its private names.
    fn reach(&self, path: &str, from: &str) -> Lead {
        if !self.is_wanted(path) {
            return Lead::Unknown;
        }
        let key = (path.to_string(), from.to_string());
        let mut reached = self.reached.borrow_mut();
        if let Some(known) = reached.known.get(&key) {
            return known.clone();
        }
        if reached.open.contains(&key) {
            reached.is_partial = true;
            return Lead::Again;
        }
        reached.open.push(key.clone());
        drop(reached);
        let found = self.look_up(path, from);
        let mut reached = self.reached.borrow_mut();
        reached.open.pop();
        if reached.open.is_empty() {
            for own in std::mem::take(&mut reached.partial) {
                reached.known.remove(&own);
            }
            reached.is_partial = false;
        } else if reached.is_partial {
            reached.partial.push(key.clone());
        }
        reached.known.insert(key, found.clone());
        found
    }

    /// Reads the nearest module on the path: it defines the rest, or its imports lead on.
    fn look_up(&self, path: &str, from: &str) -> Lead {
        let ends = path.rmatch_indices('/').map(|(at, _)| at).chain([0]);
        for end in ends {
            let (module, rest) = (&path[..end], path[end..].trim_start_matches('/'));
            let files = self.files_of(module, self.lang);
            if files.is_empty() {
                continue;
            }
            if self.lang == Lang::Rust && self.is_inline(module) {
                return Lead::Unclear;
            }
            let rest: Vec<&str> = rest.split('/').collect();
            let all = is_within(from, module);
            return Lead::any(files.iter().map(|space| match self.lang {
                Lang::Script => self.exported(&rest, space),
                _ => self.find_in(&rest, space, all),
            }));
        }
        Lead::Unknown
    }

    /// Whether the file of the parent of `module` has it inline, as `mod kinds { .. }`: that is
    /// nearer than any file of its path.
    fn is_inline(&self, module: &str) -> bool {
        let (parent, name) = split_path(module);
        let is_inline = |space: &Arc<Space>| {
            space.symbols.iter().any(|sym| {
                sym.kind == SymbolKind::Module
                    && sym.name == name
                    && sym.start_line < sym.end_line
                    && around(&space.symbols, sym.start_line, &MODULES).is_none()
            })
        };
        !module.is_empty() && self.files_of(parent, Lang::Rust).iter().any(is_inline)
    }

    /// The files that can be the module at `module`.
    fn files_of(&self, module: &str, lang: Lang) -> Vec<Arc<Space>> {
        const SCRIPTS: [&str; 9] = ["ts", "tsx", "d.ts", "js", "jsx", "mjs", "cjs", "mts", "cts"];
        let (file, extensions): (&[&str], &[&str]) = match lang {
            Lang::Python => (&["__init__"], &["py", "pyi"]),
            Lang::Rust => (&["mod", "lib", "main"], &["rs"]),
            Lang::Script => (&["index"], &SCRIPTS),
            Lang::Go | Lang::C => return Vec::new(),
        };
        let beside = Some(module.to_string()).filter(|module| !module.is_empty());
        let inside = file.iter().map(|file| joined(module, file));
        let stems = beside.into_iter().chain(inside);
        let paths = stems.flat_map(|stem| {
            let own = extensions.iter();
            own.map(move |extension| format!("{stem}.{extension}"))
        });
        paths.filter_map(|path| self.files.get(&path)).collect()
    }

    /// What the module in the file `space` has under the path `rest`, which can begin with modules
    /// in the same file.
    fn find_in(&self, mut rest: &[&str], space: &Space, all: bool) -> Lead {
        let mut line = 0;
        while rest.len() > 1 {
            let inner = space.symbols.iter().find(|sym| {
                let is_it = sym.kind == SymbolKind::Module && sym.name == rest[0];
                let has_body = sym.start_line < sym.end_line;
                is_it && has_body && sees(&space.symbols, sym.start_line, line).is_some()
            });
            let Some(inner) = inner else { break };
            line = inner.end_line;
            rest = &rest[1..];
        }
        self.find_as(rest, space, line, all)
    }

    /// What a script exports as `rest`.
    fn exported(&self, rest: &[&str], space: &Space) -> Lead {
        let exports = |name: &'_ str| -> Vec<&ImportAlias> {
            let own = space.exports.iter();
            own.filter(|own| own.alias == name).collect()
        };
        let named = exports(rest[0]);
        if !named.is_empty() {
            let named = named.iter();
            return Lead::all(named.map(|own| self.follow(own, &rest[1..], space, 0))).bound();
        }
        if rest[0] == "default" {
            return Lead::Unknown;
        }
        let stars = exports("*");
        Lead::any(stars.iter().map(|own| self.follow(own, rest, space, 0)))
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
                return false;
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
