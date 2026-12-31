//! `aira_inspect`: what a file or a symbol is, its uses, tests and source, outlines, and the
//! search for names. One size rule holds for every reply.

use std::collections::{BTreeSet, HashSet};
use std::path::Path;

use intel_proto::{
    edge_kind, json_tokens, redact_as, InspectBatchItem, InspectOperation, InspectParams,
    InspectResult, Section, SymbolRecord, TextKind, TokenBudget, DEFAULT_BUDGET_TOKENS,
    MAX_BUDGET_TOKENS, MAX_INSPECT_BATCH, REPLY_OVERHEAD_TOKENS,
};
use intel_store::{IndexStore, StoreError, WorktreeScope};

use crate::outline::{entry_line, symbol_line, Form};
use crate::resolve::{place, Names, Part, Resolved};
use crate::util::{
    extract_citation_id_sets, load_aira_config, read_redacted_slice, require_complete_index,
    resolve_worktree_path,
};
use crate::{explain, find, outline, ToolError, ToolOutcome};

/// The overhead of one item of a batch, whose envelope is charged once.
const BATCH_ITEM_OVERHEAD_TOKENS: u32 = 25;
/// The field names of the lists in an [`InspectResult`].
const RESULT_FIELDS_TOKENS: u32 = 50;
/// Kept free for what a listing says about its own cuts.
const LISTING_WARNINGS_TOKENS: u32 = 90;
/// Execute `aira_inspect`.
pub fn handle_inspect(
    store: &dyn IndexStore,
    scope: &WorktreeScope,
    params: &InspectParams,
) -> Result<ToolOutcome<InspectResult>, ToolError> {
    // 1. Tri-state honesty: refuse partial/unestablished caller lists when index is incomplete.
    let index_state = require_complete_index(store, scope)?;

    let worktree_dir = Path::new(&scope.worktree_dir);
    let aira_cfg = load_aira_config(worktree_dir)?;
    let intel_cfg = aira_cfg.intel.unwrap_or_default();

    let names = Names::new(store, scope, &intel_cfg);
    if !params.targets.is_empty() && matches!(params.operation, InspectOperation::Find) {
        return Err(ToolError::InvalidArgument(
            "`find` takes one pattern in `target`".to_string(),
        ));
    }

    // Batch multi-target mode when `params.targets` is non-empty.
    if !params.targets.is_empty() {
        if params.targets.len() > MAX_INSPECT_BATCH {
            return Err(ToolError::InvalidArgument(format!(
                "inspect `targets` exceeds maximum batch size of {MAX_INSPECT_BATCH} (got {})",
                params.targets.len()
            )));
        }

        let mut seen = HashSet::new();
        let mut combined: Vec<String> = Vec::new();
        let primary = params.target.trim();
        if !primary.is_empty() && seen.insert(primary.to_string()) {
            combined.push(primary.to_string());
        }
        for raw in &params.targets {
            let t = raw.trim();
            if !t.is_empty() && seen.insert(t.to_string()) {
                combined.push(t.to_string());
            }
        }
        if combined.is_empty() {
            return Err(ToolError::InvalidArgument(
                "inspect requires non-empty `target` or `targets`".to_string(),
            ));
        }
        if combined.len() > MAX_INSPECT_BATCH {
            return Err(ToolError::InvalidArgument(format!(
                "inspect combined targets exceed maximum batch size of {MAX_INSPECT_BATCH} (got {})",
                combined.len()
            )));
        }

        let total_budget = params
            .budget_tokens
            .unwrap_or(DEFAULT_BUDGET_TOKENS)
            .min(MAX_BUDGET_TOKENS);
        let mut remaining_budget = total_budget.saturating_sub(REPLY_OVERHEAD_TOKENS);
        let mut batch = Vec::with_capacity(combined.len());
        let mut any_truncated = false;

        for (idx, raw_target) in combined.iter().enumerate() {
            let remaining_targets = (combined.len() - idx) as u32;
            let item_budget = remaining_budget / remaining_targets;
            match inspect_single_target(&names, params, raw_target, item_budget, true) {
                Ok((res, item_truncated, tokens_used)) => {
                    remaining_budget = remaining_budget.saturating_sub(tokens_used);
                    any_truncated |= item_truncated;
                    batch.push(InspectBatchItem {
                        target: raw_target.clone(),
                        ok: true,
                        code: None,
                        message: None,
                        result: Some(Box::new(res)),
                    });
                }
                Err(
                    e @ (ToolError::NotFound(_)
                    | ToolError::Ambiguous(_)
                    | ToolError::InvalidArgument(_)
                    | ToolError::Store(StoreError::NotFound(_) | StoreError::DeadlineExceeded)),
                ) => {
                    any_truncated |= matches!(e, ToolError::Store(StoreError::DeadlineExceeded));
                    let item = InspectBatchItem {
                        target: raw_target.clone(),
                        ok: false,
                        code: Some(e.aira_code().to_string()),
                        message: Some(e.to_string()),
                        result: None,
                    };
                    remaining_budget = remaining_budget.saturating_sub(json_tokens(&item));
                    batch.push(item);
                }
                Err(e) => return Err(e),
            }
        }

        let mut data = InspectResult {
            operation: params.operation,
            batch,
            ..InspectResult::default()
        };
        if params.as_text {
            data.text = batch_text(&std::mem::take(&mut data.batch));
        }
        return Ok(ToolOutcome::ok(data, any_truncated, index_state));
    }

    // Single-target mode: retains exact fail-closed behavior.
    let raw_target = params.target.trim();
    if raw_target.is_empty() {
        return Err(ToolError::InvalidArgument(
            "inspect `target` must not be empty".to_string(),
        ));
    }
    let budget_limit = params.budget_tokens.unwrap_or(DEFAULT_BUDGET_TOKENS);
    let (mut data, truncated, _used) =
        inspect_single_target(&names, params, raw_target, budget_limit, false)?;
    data.target = params.target.clone();
    Ok(ToolOutcome::ok(data, truncated, index_state))
}

fn inspect_single_target(
    names: &Names,
    params: &InspectParams,
    raw_target: &str,
    budget_limit: u32,
    is_batch: bool,
) -> Result<(InspectResult, bool, u32), ToolError> {
    let mut reply = Reply {
        is_batch,
        as_text: params.as_text,
        budget_limit,
        ..Reply::default()
    };
    let is_outline = matches!(params.operation, InspectOperation::Outline);
    let mut result = InspectResult {
        target: if is_batch && is_outline {
            String::new()
        } else {
            raw_target.to_string()
        },
        operation: params.operation,
        ..InspectResult::default()
    };
    // What a listing may cost: its own warnings and the fields around it are charged too.
    let listing = TokenBudget::new(budget_limit).limit().saturating_sub(
        REPLY_OVERHEAD_TOKENS
            + RESULT_FIELDS_TOKENS
            + LISTING_WARNINGS_TOKENS
            + json_tokens(raw_target),
    );
    if matches!(params.operation, InspectOperation::Find) {
        let (matches, all, cut) = find::find(names, params, listing, &mut reply.warnings)?;
        result.matches = matches;
        reply.all_matches = all;
        reply.is_cut = cut;
        return Ok(reply.fit(result));
    }

    let target = names.resolve(raw_target)?;
    result.resolved_path = Some(target.path.clone());
    reply
        .warnings
        .extend(empty_lines(names, raw_target, &target)?);
    let form = Form {
        as_text: params.as_text,
        whole_doc: matches!(params.operation, InspectOperation::Explain),
    };
    match (params.operation, target.part) {
        (InspectOperation::Outline | InspectOperation::Explain, Part::Directory) => {
            if form.whole_doc {
                reply.warnings.extend(names.same_name(raw_target));
            }
            let dir = &target.path;
            let (entries, cut) =
                outline::outline_directory(names, dir, form.as_text, listing, &mut reply.warnings)?;
            result.entries = entries;
            reply.is_cut = cut;
        }
        (_, Part::Directory) => return Err(names.is_a_directory(raw_target)),
        (InspectOperation::Explain, Part::Symbol) => {
            let (sections, late) = explain::explain(names, &target.symbols[0], listing)?;
            result.sections = sections;
            if late {
                reply.missing.insert("uses and tests");
            }
        }
        (InspectOperation::Refs | InspectOperation::Tests, Part::Symbol) => {
            let symbol = &target.symbols[0];
            result.sections = match params.operation {
                InspectOperation::Refs => {
                    let (sections, cut) = explain::refs(names, symbol, listing)?;
                    if !cut.is_empty() {
                        reply.is_cut = true;
                        let cut = cut.join(", ");
                        reply
                            .warnings
                            .push(format!("left out: {cut}; raise budget_tokens"));
                    }
                    sections
                }
                _ => explain::tests(names, symbol, listing)?,
            };
        }
        (InspectOperation::Refs | InspectOperation::Tests, _) => {
            return Err(ToolError::InvalidArgument(format!(
                "`{raw_target}` is a file: this operation takes a symbol; `impact --op preflight` tells what depends on a file"
            )));
        }
        (InspectOperation::Explain, Part::File) | (InspectOperation::Outline, _) => {
            if params.include_slices.unwrap_or(false) {
                read_source(names, &target, &mut result, &mut reply);
            }
            let share = if result.slices.is_empty() { 1 } else { 2 };
            let (path, symbols) = (target.path.as_str(), &target.symbols);
            (result.covers_ids, result.verifies_ids) = citations(names, path, symbols, &mut reply)?;
            let (doc, symbols, cut) = outline::outline_file(
                names,
                path,
                symbols,
                target.part == Part::File,
                form,
                listing / share,
                &mut reply.warnings,
            )?;
            (result.doc, result.symbols) = (doc, symbols);
            reply.is_cut = cut;
        }
        // Lines are shown, whatever is asked about them.
        (InspectOperation::Symbol | InspectOperation::Explain | InspectOperation::Find, _) => {
            let wanted = params.names.iter().flatten().map(|name| name.trim());
            let wanted: Vec<&str> = wanted.filter(|name| !name.is_empty()).collect();
            let mut target = target;
            if !wanted.is_empty() {
                target.symbols =
                    requested_symbols(names, &target.path, &wanted, &mut reply.warnings)?;
                target.part = Part::Symbol;
            }
            if params.include_slices.unwrap_or(true) {
                read_source(names, &target, &mut result, &mut reply);
            }
            result.symbols = target.symbols.iter().map(redact_symbol_record).collect();
        }
    }
    Ok(reply.fit(result))
}

/// Says that the lines that were asked for are blank or not there.
fn empty_lines(
    names: &Names,
    raw_target: &str,
    target: &Resolved,
) -> Result<Option<String>, ToolError> {
    let Some((start, end)) = target.lines else {
        return Ok(None);
    };
    let path = &target.path;
    let source = read_redacted_slice(names.store, names.scope, path, 1, u32::MAX, None)?;
    let lines: Vec<&str> = source.content.lines().collect();
    if start as usize > lines.len() {
        return Err(ToolError::NotFound(format!(
            "`{raw_target}` is past the end: the file has {} lines",
            lines.len()
        )));
    }
    let end = (end as usize).min(lines.len());
    let is_blank = lines[start as usize - 1..end]
        .iter()
        .all(|line| line.trim().is_empty());
    let around = target
        .symbols
        .first()
        .map(|sym| format!("; around it is {}", place(sym)));
    let around = around.unwrap_or_default();
    Ok(is_blank.then(|| format!("`{raw_target}` is blank{around}")))
}

/// Reads the source of what was asked for, until the budget is used.
fn read_source(names: &Names, target: &Resolved, result: &mut InspectResult, reply: &mut Reply) {
    let mut reading = TokenBudget::new(reply.budget_limit);
    let places: Vec<(&str, u32, u32, Option<String>)> = match target.part {
        Part::Lines(start, end) => vec![(&target.path, start, end, None)],
        _ => {
            let place = |sym: &'_ SymbolRecord| {
                let name = Some(sym.qualified_name.clone());
                (sym.start_line, sym.end_line, name)
            };
            let own = target.symbols.iter().map(|sym| (sym, place(sym)));
            own.map(|(sym, (start, end, name))| (sym.file.as_str(), start, end, name))
                .collect()
        }
    };
    for (path, start, end, name) in places {
        match read_redacted_slice(names.store, names.scope, path, start, end, name) {
            Ok(slice) => {
                reading.charge(json_tokens(&slice));
                result.slices.push(slice);
            }
            Err(e) => {
                let warning = format!("failed to read {path}:{start}-{end}: {e}");
                reply.warnings.push(warning);
            }
        }
        if reading.is_exhausted() {
            break;
        }
    }
}

/// The symbols called `wanted`: those of the file at `path`, or else of the repository. A name
/// that is not there or is ambiguous is a warning, unless no other gives a symbol.
fn requested_symbols(
    names: &Names,
    path: &str,
    wanted: &[&str],
    warnings: &mut Vec<String>,
) -> Result<Vec<SymbolRecord>, ToolError> {
    let file = names.resolve(path)?;
    let mut found: Vec<SymbolRecord> = Vec::new();
    let mut refused = None;
    for name in wanted {
        let symbols = match names.in_file(&file, name) {
            Ok(Some(sym)) => Ok(vec![sym]),
            Ok(None) => names.resolve(name).and_then(|other| match other.part {
                Part::Symbol => Ok(other.symbols),
                _ => Err(ToolError::NotFound(format!("`{name}` is not a symbol"))),
            }),
            Err(e) => Err(e),
        };
        match symbols {
            Ok(symbols) => {
                for sym in symbols {
                    if !found.iter().any(|known| known.id == sym.id) {
                        found.push(sym);
                    }
                }
            }
            Err(e @ (ToolError::NotFound(_) | ToolError::Ambiguous(_))) => {
                warnings.push(e.to_string());
                refused.get_or_insert(e);
            }
            Err(e) => return Err(e),
        }
    }
    match refused {
        Some(refusal) if found.is_empty() => Err(refusal),
        _ => Ok(found),
    }
}

/// What a reply says about itself besides its data.
#[derive(Default)]
struct Reply {
    is_batch: bool,
    as_text: bool,
    budget_limit: u32,
    warnings: Vec<String>,
    /// The parts of the answer that the request deadline cut short.
    missing: BTreeSet<&'static str>,
    is_cut: bool,
    all_matches: usize,
}

impl Reply {
    /// Turns a passed deadline into a missing `part`; every other error stays an error.
    fn or_missing<T: Default>(
        &mut self,
        part: &'static str,
        found: Result<T, StoreError>,
    ) -> Result<T, StoreError> {
        if matches!(found, Err(StoreError::DeadlineExceeded)) {
            self.missing.insert(part);
            return Ok(T::default());
        }
        found
    }

    /// Fits `out` into the budget. Every part is charged what it costs on the wire, in the order
    /// in which it is written. covers: AIRA-429, AIRA-433
    fn fit(self, mut out: InspectResult) -> (InspectResult, bool, u32) {
        let mut warnings = self.warnings;
        let mut budget = TokenBudget::new(self.budget_limit);
        budget.charge(if self.is_batch {
            BATCH_ITEM_OVERHEAD_TOKENS
        } else {
            REPLY_OVERHEAD_TOKENS
        });
        budget.charge(RESULT_FIELDS_TOKENS);
        budget.charge(json_tokens(&out.target) + json_tokens(&out.resolved_path));

        // What is missing is always said, whatever the budget.
        if !self.missing.is_empty() {
            let parts: Vec<&str> = self.missing.iter().copied().collect();
            let missing = format!(
                "the request deadline passed; missing or incomplete: {}",
                parts.join(", ")
            );
            budget.charge(json_tokens(&missing));
            out.warnings.push(missing);
        }
        let mut cut = budget.fit(&mut warnings);
        out.warnings.append(&mut warnings);

        // The files in the subdirectories that are entries themselves. As text, the entries are
        // lines of a section.
        let files: Vec<Option<usize>> = out.entries.iter().map(|entry| entry.files).collect();
        let closed = |files: &[Option<usize>]| {
            let (dirs, count) = files
                .iter()
                .flatten()
                .fold((0, 0), |(dirs, count), n| (dirs + 1, count + n));
            (dirs > 0).then(|| {
                format!("{count} files in {dirs} subdirectories are not listed; outline one of them, or raise budget_tokens")
            })
        };
        budget.charge(closed(&files).map_or(0, |warning| json_tokens(&warning)));
        let untitled = match (files.is_empty(), self.all_matches) {
            (false, _) => "entries",
            (_, 1..) => "matches",
            _ => "symbol",
        };
        let mut listed = 0;

        // The lists that a reader sees only a part of.
        let mut sections = std::mem::take(&mut out.sections);
        if self.as_text {
            sections.extend(as_sections(&mut out));
        }
        let mut sections = sections.into_iter();
        for mut section in sections.by_ref() {
            let all = section.lines.len();
            budget.charge(json_tokens(&section.title));
            let is_part = budget.fit(&mut section.lines);
            let shown = section.lines.len();
            if section.title.is_empty() {
                listed = shown;
            }
            if is_part {
                let title = match section.title.as_str() {
                    "" => untitled,
                    title => title,
                };
                out.warnings.push(format!(
                    "cut in `{title}`: {shown} of {all} lines are shown"
                ));
            }
            out.sections.push(section);
            if is_part {
                cut = true;
                break;
            }
        }
        let left: Vec<String> = sections.map(|section| section.title).collect();
        if !left.is_empty() {
            out.warnings.push(format!("left out: {}", left.join("; ")));
        }

        if let Some(doc) = out.doc.take() {
            let (doc, was_cut) = budget.truncate_text(&doc);
            out.doc = Some(doc);
            cut |= was_cut;
        }
        budget.fit(&mut out.matches);
        if !self.as_text {
            let entries = budget.fit_count(&out.entries);
            out.entries.truncate(entries);
            listed = entries + out.matches.len();
        }
        if listed < self.all_matches {
            cut = true;
            out.warnings.push(format!(
                "{listed} of {} matches are listed; {} are left out",
                self.all_matches,
                self.all_matches - listed
            ));
        }
        let (shown, left) = files.split_at(listed.min(files.len()));
        out.warnings.extend(closed(shown));
        if !left.is_empty() {
            cut = true;
            let files: usize = left.iter().map(|files| files.unwrap_or(1)).sum();
            out.warnings
                .push(format!("{files} more files are left out"));
        }

        // The symbol records of a large file must leave room for what was asked about them.
        let symbols_only =
            matches!(out.operation, InspectOperation::Outline) && out.slices.is_empty();
        let share = if symbols_only { 1 } else { 2 };
        let mut head = TokenBudget::new(budget.remaining() / share);
        let mut later_symbols = out.symbols.split_off(head.fit_count(&out.symbols));
        budget.charge(head.used());

        for slice in std::mem::take(&mut out.slices) {
            let (fitted, was_cut) = budget.fit_slice(slice);
            out.slices.extend(fitted);
            if was_cut {
                cut = true;
                break;
            }
        }

        cut |= budget.fit(&mut out.covers_ids);
        cut |= budget.fit(&mut out.verifies_ids);
        cut |= budget.fit(&mut later_symbols);
        out.symbols.append(&mut later_symbols);

        if cut {
            out.warnings.push(if self.is_batch {
                "truncated to fit budget_tokens".to_string()
            } else {
                format!(
                    "output truncated to fit budget_tokens={}; ask for less or raise it (maximum {MAX_BUDGET_TOKENS})",
                    budget.limit()
                )
            });
        }
        // The text has no other sign of it. covers: AIRA-433
        let is_short = cut || self.is_cut || !self.missing.is_empty();
        if is_short && out.warnings.is_empty() {
            out.warnings.push("a part of the answer is left out".into());
        }
        if self.as_text {
            out.text = text_of(&out.sections, &out.warnings);
            out.sections.clear();
            out.warnings.clear();
            out.resolved_path = None;
        }
        (out, is_short, budget.used())
    }
}

/// The lists of `out` as lines, in the order in which JSON has them.
fn as_sections(out: &mut InspectResult) -> Vec<Section> {
    let section = |title: String, lines: Vec<String>| Section { title, lines };
    let path = out.resolved_path.clone().unwrap_or_default();
    let mut sections = Vec::new();
    let is_outline = !matches!(out.operation, InspectOperation::Symbol);
    let symbols = std::mem::take(&mut out.symbols);
    if is_outline && (out.doc.is_some() || !symbols.is_empty()) {
        sections.push(section(path, Vec::new()));
    }
    if let Some(doc) = out.doc.take() {
        let lines = doc.lines().map(str::to_string).collect();
        sections.push(section("doc".to_string(), lines));
    }
    if is_outline && !symbols.is_empty() {
        let title = format!("symbols ({})", symbols.len());
        let lines = symbols.iter().map(symbol_line).collect();
        sections.push(section(title, lines));
    }
    for (title, ids) in [
        ("covers", std::mem::take(&mut out.covers_ids)),
        ("verifies", std::mem::take(&mut out.verifies_ids)),
    ] {
        if !ids.is_empty() {
            sections.push(section(title.to_string(), vec![ids.join(" ")]));
        }
    }
    for slice in std::mem::take(&mut out.slices) {
        let name = slice
            .symbol
            .map(|name| format!(" {name}"))
            .unwrap_or_default();
        let title = format!(
            "{}:{}-{}{name}",
            slice.path, slice.start_line, slice.end_line
        );
        let lines = slice.content.lines().zip(slice.start_line..);
        let lines = lines.map(|(line, at)| format!("{at}: {line}")).collect();
        sections.push(section(title, lines));
    }
    let entries = std::mem::take(&mut out.entries);
    if !entries.is_empty() {
        let lines = entries.iter().map(entry_line).collect();
        sections.push(section(String::new(), lines));
    }
    let matches = std::mem::take(&mut out.matches);
    if !matches.is_empty() {
        sections.push(section(String::new(), matches));
    }
    sections
}

fn text_of(sections: &[Section], warnings: &[String]) -> String {
    let mut text = String::new();
    for section in sections {
        if !section.title.is_empty() {
            text.push_str(&section.title);
            text.push_str(":\n");
        }
        for line in &section.lines {
            text.push_str(line);
            text.push('\n');
        }
    }
    for warning in warnings {
        text.push_str(&format!("note: {warning}\n"));
    }
    text
}

/// The texts one after another. A target that failed has its code first.
fn batch_text(batch: &[InspectBatchItem]) -> String {
    let one = |item: &InspectBatchItem| match &item.result {
        Some(result) => result.text.clone(),
        None => format!(
            "{}: {}: {}\n",
            item.code.as_deref().unwrap_or_default(),
            item.target,
            item.message.as_deref().unwrap_or_default()
        ),
    };
    batch.iter().map(one).collect::<Vec<_>>().join("\n")
}

/// The ids that the file and the symbols cite.
fn citations(
    names: &Names,
    path: &str,
    symbols: &[SymbolRecord],
    reply: &mut Reply,
) -> Result<(Vec<String>, Vec<String>), StoreError> {
    let (mut covers, mut verifies) = (BTreeSet::new(), BTreeSet::new());
    let worktree = Path::new(&names.scope.worktree_dir);
    let text = resolve_worktree_path(worktree, path).ok();
    if let Some(text) = text.and_then(|full| std::fs::read_to_string(full).ok()) {
        let (c, v) = extract_citation_id_sets(&text, names.cfg);
        covers.extend(c);
        verifies.extend(v);
    }
    let own = symbols
        .iter()
        .flat_map(|sym| [sym.id.as_str(), sym.qualified_name.as_str()]);
    for key in std::iter::once(path).chain(own) {
        let edges = names.store.edges_from(names.scope, key);
        for e in reply.or_missing("citations", edges)? {
            if e.kind == edge_kind::COVERS {
                covers.insert(e.dst);
            } else if e.kind == edge_kind::VERIFIES {
                verifies.insert(e.dst);
            }
        }
    }
    Ok((covers.into_iter().collect(), verifies.into_iter().collect()))
}

fn redact_symbol_record(sym: &SymbolRecord) -> SymbolRecord {
    let mut out = sym.clone();
    out.blob_sha = None;
    if let Some(ref sig) = out.signature {
        out.signature = Some(redact_as(sig, TextKind::from_path(&out.file)).text);
    }
    out
}
