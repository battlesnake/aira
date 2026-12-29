//! `inspect --op outline`: the symbols of a file with their docs, or the files of a directory.
//! covers: AIRA-430

use std::collections::{BTreeMap, HashSet};

use intel_proto::{json_tokens, redact_as, OutlineEntry, SymbolKind, SymbolRecord, TextKind};
use intel_store::{check_deadline, StoreError};

use crate::doc_comments::{file_doc, first_paragraph, symbol_doc};
use crate::resolve::{is_test_symbol, Names};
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
    for i in 0..forms - 1 {
        let items = form(i);
        if items.iter().map(json_tokens).sum::<u32>() <= tokens {
            return (items, i);
        }
    }
    (form(forms - 1), forms - 1)
}

/// The doc of a file and the compact records of `symbols`, whose ids name them in later calls.
pub fn outline_file(
    names: &Names,
    path: &str,
    symbols: &[SymbolRecord],
    whole_file: bool,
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
    let doc = own.as_deref().map(|doc| shorten(doc, MAX_FILE_DOC_CHARS));
    let mut cut = doc != own;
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
    let (symbols, form) = first_fitting(left, 3, |form| {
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
    tokens: u32,
    warnings: &mut Vec<String>,
) -> Result<(Vec<OutlineEntry>, Cut), ToolError> {
    let mut files = names.store.files_under(names.scope, dir)?;
    files.retain(|path| !names.is_excluded(path));
    if files.is_empty() {
        warnings.push(format!("the index has no files in `{dir}`"));
    }
    let skip = if dir.is_empty() { 0 } else { dir.len() + 1 };
    let depth = |path: &str| path[skip..].matches('/').count();
    let deepest = files.iter().map(|path| depth(path)).max().unwrap_or(0);
    let cost = |entries: &[OutlineEntry]| -> u32 {
        entries
            .iter()
            .map(|e| e.path.len() as u32 / 4 + ENTRY_TOKENS)
            .sum()
    };
    let mut entries = entries_to_depth(&files, skip, 0);
    for level in 1..=deepest {
        let deeper = entries_to_depth(&files, skip, level);
        if cost(&deeper) > tokens {
            break;
        }
        entries = deeper;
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

    let (entries, form) = first_fitting(tokens, 5, |form| {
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
    let closed: usize = entries.iter().filter_map(|entry| entry.files).sum();
    if closed > 0 {
        let dirs = entries.iter().filter(|entry| entry.files.is_some()).count();
        warnings.push(format!(
            "{closed} files in {dirs} subdirectories are not listed; outline one of them, or raise budget_tokens"
        ));
    }
    Ok((entries, late || form > 0 || closed > 0))
}

/// Source, then documents, then tests.
pub fn rank(path: &str) -> u8 {
    match (is_test_path(path), is_doc_path(path)) {
        (true, _) => 2,
        (_, true) => 1,
        _ => 0,
    }
}

/// The files at most `depth` directories down, and the directories below that.
fn entries_to_depth(files: &[String], skip: usize, depth: usize) -> Vec<OutlineEntry> {
    let mut entries = Vec::new();
    let mut closed: BTreeMap<&str, usize> = BTreeMap::new();
    for path in files {
        match path[skip..].match_indices('/').nth(depth) {
            Some((end, _)) => *closed.entry(&path[..=skip + end]).or_default() += 1,
            None => entries.push(OutlineEntry {
                path: path.clone(),
                ..OutlineEntry::default()
            }),
        }
    }
    entries.extend(closed.into_iter().map(|(path, files)| OutlineEntry {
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
    let signature = sym.signature.as_deref().unwrap_or_default().trim_start();
    match sym.language.as_str() {
        "go" => sym.name.starts_with(char::is_uppercase),
        "rust" => signature.starts_with("pub"),
        "javascript" | "typescript" => signature.starts_with("export"),
        _ => !sym.name.starts_with('_'),
    }
}
