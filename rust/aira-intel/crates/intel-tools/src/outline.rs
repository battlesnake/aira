//! `inspect --op outline`: the symbols of a file with their docs, or the files of a directory.
//! covers: AIRA-430

use std::collections::{BTreeMap, HashSet, VecDeque};

use intel_proto::{json_tokens, redact_as, OutlineEntry, SymbolKind, SymbolRecord, TextKind};
use intel_store::{check_deadline, StoreError};

use crate::doc_comments::{file_doc, first_paragraph, symbol_doc, without_decorations};
use crate::resolve::{is_test_symbol, kind_of, Names};
use crate::util::{compact_one_line_preview, is_doc_path, is_test_path, read_redacted_slice};
use crate::ToolError;

const MAX_SIGNATURE_CHARS: usize = 160;
const MAX_FILE_DOC_CHARS: usize = 1_200;
/// The part of a file in which its own doc is looked for in a directory listing.
const HEAD_LINES: u32 = 60;
/// What an entry costs besides its path: the field names and a short doc.
const ENTRY_TOKENS: u32 = 25;
/// The files that describe the directory they are in, the best first.
const DIRECTORY_DOCS: [&str; 7] = [
    "doc.go",
    "src/lib.rs",
    "lib.rs",
    "mod.rs",
    "src/main.rs",
    "__init__.py",
    "README.md",
];

/// Whether the answer is short of something, which `truncated` must say.
pub type Cut = bool;

/// Takes the first of `forms` that fits, so that a small budget costs detail before entries.
/// The last form is taken whether it fits or not.
pub fn first_fitting<T: serde::Serialize>(
    tokens: u32,
    forms: usize,
    form: impl Fn(usize) -> Vec<T>,
) -> (Vec<T>, usize) {
    first_fitting_at(json_tokens, tokens, forms, form)
}

/// [`first_fitting`] for items that are not written as JSON.
fn first_fitting_at<T>(
    cost: impl Fn(&T) -> u32,
    tokens: u32,
    forms: usize,
    form: impl Fn(usize) -> Vec<T>,
) -> (Vec<T>, usize) {
    for i in 0..forms - 1 {
        let items = form(i);
        if items.iter().map(&cost).sum::<u32>() <= tokens {
            return (items, i);
        }
    }
    (form(forms - 1), forms - 1)
}

/// The line of a symbol in the outline of its file.
pub fn symbol_line(sym: &SymbolRecord) -> String {
    let (start, end, kind) = (sym.start_line, sym.end_line, kind_of(sym));
    let lines = match end > start {
        true => format!("{start}-{end}"),
        false => start.to_string(),
    };
    // The records of an outline have no more than the id.
    let name = sym.id.split_once("::").map_or(&*sym.name, |(_, name)| name);
    let doc = sym.doc.iter().map(|doc| format!(" | {doc}"));
    format!(":{lines} {kind} {name}{}", doc.collect::<String>())
}

/// The line of a file or a directory in the outline of a directory.
pub fn entry_line(entry: &OutlineEntry) -> String {
    let files = entry.files.map(|files| format!("{files} files"));
    let parts = [&files, &entry.doc, &entry.symbols].into_iter().flatten();
    let parts: String = parts.map(|part| format!(" | {part}")).collect();
    format!("{}{parts}", entry.path)
}

/// How an outline is written, which decides what it costs.
#[derive(Clone, Copy)]
pub struct Form {
    pub as_text: bool,
    /// Whether all of the doc of the file is wanted, and not only its beginning.
    pub whole_doc: bool,
}

/// The doc of a file and the compact records of `symbols`, whose ids name them in later calls.
pub fn outline_file(
    names: &Names,
    path: &str,
    symbols: &[SymbolRecord],
    whole_file: bool,
    form: Form,
    tokens: u32,
    warnings: &mut Vec<String>,
) -> Result<(Option<String>, Vec<SymbolRecord>, Cut), ToolError> {
    let source = match read_redacted_slice(names.store, names.scope, path, 1, u32::MAX, None) {
        Ok(source) => source.content,
        Err(ToolError::Store(StoreError::DeadlineExceeded)) => {
            return Err(StoreError::DeadlineExceeded.into());
        }
        Err(e) => {
            warnings.push(format!("no doc comments, `{path}` is not readable: {e}"));
            String::new()
        }
    };
    let lines: Vec<&str> = source.lines().collect();
    let own = file_doc(path, &lines).filter(|_| whole_file);
    let max_chars = if form.whole_doc {
        usize::MAX
    } else {
        MAX_FILE_DOC_CHARS
    };
    let doc = own.as_deref().map(|doc| shorten(doc, max_chars));
    let mut cut = doc != own;
    if cut {
        warnings.push(format!(
            "the doc of the file is cut to {MAX_FILE_DOC_CHARS} characters; `explain` gives all of it"
        ));
    }
    let compact: Vec<SymbolRecord> = symbols
        .iter()
        .map(|sym| {
            let signature = sym.signature.as_deref().map(|signature| {
                let clean = redact_as(signature, TextKind::from_path(path)).text;
                compact_one_line_preview(&clean, MAX_SIGNATURE_CHARS)
            });
            SymbolRecord {
                id: sym.id.clone(),
                name: sym.name.clone(),
                // The id says all of these.
                qualified_name: String::new(),
                language: String::new(),
                file: String::new(),
                parent_symbol: None,
                blob_sha: None,
                kind: sym.kind,
                start_line: sym.start_line,
                end_line: sym.end_line,
                signature,
                doc: symbol_doc(path, &lines, sym.start_line),
                is_test: sym.is_test,
            }
        })
        .collect();

    let left = tokens.saturating_sub(json_tokens(&doc));
    let cost = |sym: &SymbolRecord| match form.as_text {
        true => json_tokens(&symbol_line(sym)),
        false => json_tokens(sym),
    };
    let (symbols, form) = first_fitting_at(cost, left, 3, |form| {
        let mut symbols = compact.clone();
        for sym in &mut symbols {
            sym.doc = sym.doc.take().filter(|_| form < 2).map(|doc| match form {
                0 => doc,
                _ => compact_one_line_preview(&doc, 80),
            });
        }
        symbols
    });
    if form > 0 && compact.iter().any(|sym| sym.doc.is_some()) {
        cut = true;
        let what = ["", "cut to 80 characters", "left out"][form];
        warnings.push(format!(
            "the docs of the symbols are {what} to fit budget_tokens"
        ));
    }
    Ok((doc, symbols, cut))
}

fn shorten(text: &str, max_chars: usize) -> String {
    match text.char_indices().nth(max_chars) {
        Some((end, _)) => format!("{}...", text[..end].trim_end()),
        None => text.to_string(),
    }
}

/// The files below `dir`, as deep as the budget allows; a directory that is not entered is one
/// entry with its number of files. Source comes before documents and tests.
pub fn outline_directory(
    names: &Names,
    dir: &str,
    as_text: bool,
    tokens: u32,
    warnings: &mut Vec<String>,
) -> Result<(Vec<OutlineEntry>, Cut), ToolError> {
    let mut files = names.store.files_under(names.scope, dir)?;
    files.retain(|path| !names.is_excluded(path));
    if files.is_empty() {
        warnings.push(format!("the index has no files in `{dir}`"));
    }
    let cost = |entry: &OutlineEntry| entry.path.len() as u32 / 4 + ENTRY_TOKENS;
    let below = if dir.is_empty() {
        String::new()
    } else {
        format!("{dir}/")
    };
    let mut entries = Vec::new();
    let mut used = 0;
    // Directories are entered one by one, those near the top first, while there is room.
    let mut closed = VecDeque::from([OutlineEntry {
        path: below,
        ..OutlineEntry::default()
    }]);
    while let Some(next) = closed.pop_front() {
        let own = entries_of(&files, &next.path);
        let more: u32 = own.iter().map(cost).sum();
        let is_top = next.files.is_none();
        let used_then = used + more - if is_top { 0 } else { cost(&next) };
        if !is_top && used_then > tokens {
            entries.push(next);
            continue;
        }
        used = used_then;
        for entry in own {
            match entry.files {
                Some(_) => closed.push_back(entry),
                None => entries.push(entry),
            }
        }
    }
    entries.sort_by_cached_key(|e| (rank(&e.path), e.path.clone()));

    // No more entries can fit than this, so no others are read.
    let readable = entries.len().min(tokens as usize / 8);
    let known: HashSet<&str> = files.iter().map(String::as_str).collect();
    let mut late = false;
    for entry in &mut entries[..readable] {
        if check_deadline().is_err() {
            late = true;
            break;
        }
        if entry.files.is_some() {
            let doc = |file: &&str| {
                let path = format!("{}{file}", entry.path);
                known.contains(&*path).then(|| head_doc(names, &path))?
            };
            entry.doc = DIRECTORY_DOCS.iter().find_map(doc);
            continue;
        }
        entry.doc = head_doc(names, &entry.path);
        entry.symbols = main_symbols(names.store.symbols_in_file(names.scope, &entry.path)?);
    }
    if late {
        warnings.push("the request deadline passed; some docs and symbols are missing".into());
    }

    let cost = |entry: &OutlineEntry| match as_text {
        true => json_tokens(&entry_line(entry)),
        false => json_tokens(entry),
    };
    let (entries, form) = first_fitting_at(cost, tokens, 5, |form| {
        let mut entries = entries.clone();
        for entry in &mut entries {
            let is_test = is_test_path(&entry.path);
            let doc_chars = [120, 120, 70, 70, 0][form];
            entry.doc = entry
                .doc
                .take()
                .filter(|_| doc_chars > 0 && !(is_test && form > 0))
                .map(|doc| compact_one_line_preview(&doc, doc_chars));
            entry.symbols = entry
                .symbols
                .take()
                .filter(|_| form < 3 && !(is_test && form > 0));
        }
        entries
    });
    if form > 0 {
        let what = [
            "",
            "the docs and symbols of the tests are left out",
            "docs are cut and those of tests, with their symbols, are left out",
            "docs are cut and symbols are left out",
            "docs and symbols are left out",
        ][form];
        warnings.push(format!("{what} to fit budget_tokens"));
    }
    let is_closed = entries.iter().any(|entry| entry.files.is_some());
    Ok((entries, late || form > 0 || is_closed))
}

/// Source, then documents, then tests.
pub fn rank(path: &str) -> u8 {
    match (is_test_path(path), is_doc_path(path)) {
        (true, _) => 2,
        (_, true) => 1,
        _ => 0,
    }
}

/// The files in the directory `dir` (`""` or with a slash at the end), then its directories.
fn entries_of(files: &[String], dir: &str) -> Vec<OutlineEntry> {
    let mut entries = Vec::new();
    let mut dirs: BTreeMap<&str, usize> = BTreeMap::new();
    for path in files.iter().filter(|path| path.starts_with(dir)) {
        match path[dir.len()..].find('/') {
            Some(end) => *dirs.entry(&path[..=dir.len() + end]).or_default() += 1,
            None => entries.push(OutlineEntry {
                path: path.clone(),
                ..OutlineEntry::default()
            }),
        }
    }
    let mut dirs: Vec<(&str, usize)> = dirs.into_iter().collect();
    dirs.sort_by_key(|(path, _)| rank(path));
    entries.extend(dirs.into_iter().map(|(path, files)| OutlineEntry {
        path: path.to_string(),
        files: Some(files),
        ..OutlineEntry::default()
    }));
    entries
}

fn head_doc(names: &Names, path: &str) -> Option<String> {
    let head = read_redacted_slice(names.store, names.scope, path, 1, HEAD_LINES, None).ok()?;
    let lines: Vec<&str> = head.content.lines().collect();
    let doc = file_doc(path, &lines)?;
    Some(first_paragraph(&doc.lines().collect::<Vec<_>>()))
}

/// The names of up to 6 symbols: exported ones first, and types before functions.
fn main_symbols(mut symbols: Vec<SymbolRecord>) -> Option<String> {
    const SHOWN: usize = 6;
    // An implementation block repeats the name of its type.
    symbols.retain(|sym| {
        !matches!(sym.kind, SymbolKind::Other | SymbolKind::Module) && !is_test_symbol(sym)
    });
    symbols.sort_by_key(|sym| {
        let kind = match sym.kind {
            SymbolKind::Function => 1,
            SymbolKind::Method => 2,
            SymbolKind::Const | SymbolKind::Var => 3,
            _ => 0,
        };
        (!is_exported(sym), kind, sym.start_line)
    });
    let mut shown: Vec<String> = symbols.iter().take(SHOWN).map(|s| s.name.clone()).collect();
    if symbols.len() > SHOWN {
        shown.push(format!("+{}", symbols.len() - SHOWN));
    }
    (!shown.is_empty()).then(|| shown.join(", "))
}

fn is_exported(sym: &SymbolRecord) -> bool {
    let signature = sym.signature.as_deref().unwrap_or_default();
    let signature = without_decorations(&sym.file, signature);
    match sym.language.as_str() {
        "go" => sym.name.starts_with(char::is_uppercase),
        "rust" => signature.starts_with("pub"),
        "javascript" | "typescript" => signature.starts_with("export"),
        _ => !sym.name.starts_with('_'),
    }
}
