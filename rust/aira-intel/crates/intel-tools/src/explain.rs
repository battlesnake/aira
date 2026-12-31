//! `inspect --op explain`, `refs` and `tests`: what a symbol is, and every place that uses it, as
//! titled lists that a small budget cuts from the end. covers: AIRA-433

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::path::Path;

use intel_parse::{UseKind, Wildcard};
use intel_proto::{json_tokens, EdgeConfidence, Section, SymbolKind, SymbolRecord, TokenBudget};
use intel_store::StoreError;

use crate::doc_comments::{header_len, whole_symbol_doc};
use crate::outline::first_fitting;
use crate::refs::{source_line, uses_of, Split, Test, Use, Uses};
use crate::resolve::{is_test_symbol, name_in_file, place, Names};
use crate::scope::sees;
use crate::util::read_redacted_slice;
use crate::ToolError;

/// A function up to this long is shown whole.
const MAX_WHOLE_LINES: usize = 30;
const MAX_TYPE_LINES: usize = 80;
const MAX_SOURCE_CHARS: usize = 110;
/// The least that a listed place costs. No source is read for more than can be listed.
const PLACE_TOKENS: u32 = 10;
const MAX_TEST_FILES: usize = 5;
const UNRESOLVED: &str = "unresolved: the name, but not known of which type or module";

fn section(title: impl Into<String>, lines: Vec<String>) -> Section {
    Section {
        title: title.into(),
        lines,
    }
}

fn word(kind: UseKind) -> &'static str {
    match kind {
        UseKind::Definition => "definition",
        UseKind::Implements => "implements",
        UseKind::Construct => "construct",
        UseKind::Match => "match",
        UseKind::Call => "call",
        UseKind::Type => "type",
        UseKind::Field => "field",
        UseKind::Value => "value",
        UseKind::Import => "import",
        UseKind::Local => "local",
        UseKind::Text => "text",
    }
}

/// One line of a list: a place, and what is there.
struct Line {
    path: String,
    line: u32,
    /// What stands between the place and the source.
    label: String,
    /// `None` to show the line of the source.
    note: Option<String>,
}

#[derive(Default)]
struct List {
    title: String,
    /// The first to lose detail.
    is_test: bool,
    lines: Vec<Line>,
    /// How many more there are.
    more: usize,
}

impl List {
    fn of_uses<'a>(title: &str, uses: impl Iterator<Item = &'a Use>) -> Self {
        let lines: Vec<Line> = uses.map(use_line).collect();
        Self {
            title: format!("{title} ({})", lines.len()),
            lines,
            ..Self::default()
        }
    }

    fn cut_to(mut self, cap: usize) -> Self {
        self.more = self.lines.len().saturating_sub(cap);
        self.lines.truncate(cap);
        self
    }
}

fn use_line(own: &Use) -> Line {
    let mut label = word(own.kind).to_string();
    if let Some(implementor) = &own.implementor {
        label.push_str(&format!(" {implementor}"));
    } else if let Some(inside) = &own.inside {
        label.push_str(&format!(" in {inside}"));
    }
    Line {
        path: own.path.clone(),
        line: own.line,
        label,
        note: None,
    }
}

/// How much is shown of each place, from the most to the least.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Detail {
    /// With this much of the source.
    Source(usize),
    /// Only the numbers of the lines, together for each file.
    Lines,
}

/// One line for each file: `path:12,40`.
fn by_file<'a>(places: impl IntoIterator<Item = &'a Line>) -> Vec<String> {
    let mut lines: Vec<String> = Vec::new();
    let mut last: Option<(&str, u32)> = None;
    for place in places {
        match (last, lines.last_mut()) {
            (Some((path, line)), Some(own)) if path == place.path => {
                if line != place.line {
                    own.push_str(&format!(",{}", place.line));
                }
            }
            _ => lines.push(format!("{}:{}", place.path, place.line)),
        }
        last = Some((&place.path, place.line));
    }
    lines
}

/// Renders lists with as much detail as the budget allows. The tests lose theirs first.
fn render(names: &Names, lists: Vec<List>, tokens: u32) -> Vec<Section> {
    let mut sources = BTreeMap::new();
    let without_note = lists.iter().flat_map(|list| &list.lines);
    let without_note = without_note.filter(|line| line.note.is_none());
    for line in without_note.take((tokens / PLACE_TOKENS) as usize) {
        let source = source_line(names, &line.path, line.line, MAX_SOURCE_CHARS);
        sources.insert((line.path.as_str(), line.line), source);
    }
    let lines_of = |list: &List, detail: Detail| -> Vec<String> {
        let full = |line: &Line, chars: usize| {
            let source = sources.get(&(line.path.as_str(), line.line));
            let source: String = match &line.note {
                Some(note) => note.clone(),
                None => source.map_or(String::new(), |s| s.chars().take(chars).collect()),
            };
            let bar = if source.is_empty() { "" } else { " | " };
            format!("{}:{} {}{bar}{source}", line.path, line.line, line.label)
        };
        match detail {
            Detail::Source(chars) => list.lines.iter().map(|line| full(line, chars)).collect(),
            Detail::Lines => {
                let is_noted = |line: &&Line| line.note.as_ref().is_some_and(|n| !n.is_empty());
                let noted = list.lines.iter().filter(is_noted);
                let mut lines: Vec<String> = noted.map(|line| full(line, 0)).collect();
                lines.extend(by_file(list.lines.iter().filter(|line| !is_noted(line))));
                lines
            }
        }
    };
    // The detail of the production, and of the tests.
    let forms = [
        (Detail::Source(MAX_SOURCE_CHARS), Detail::Source(60)),
        (Detail::Source(MAX_SOURCE_CHARS), Detail::Lines),
        (Detail::Source(60), Detail::Lines),
        (Detail::Source(0), Detail::Lines),
        (Detail::Lines, Detail::Lines),
    ];
    let (sections, _) = first_fitting(tokens, forms.len(), |form| {
        let (production, tests) = forms[form];
        let own = lists.iter().map(|list| {
            let detail = if list.is_test { tests } else { production };
            let mut lines = lines_of(list, detail);
            if list.more > 0 {
                lines.push(format!("and {} more: operation `refs`", list.more));
            }
            section(list.title.clone(), lines)
        });
        own.collect()
    });
    sections
}

/// Of a type its matches, one for each `match`, and the patterns outside of one. Of a variant or
/// a constant the arms, which are its uses.
fn matches(target: &SymbolRecord, uses: &[&Use]) -> List {
    let is_value = matches!(
        target.kind,
        SymbolKind::Other | SymbolKind::Const | SymbolKind::Var
    );
    if is_value {
        return List::of_uses(word(UseKind::Match), uses.iter().copied());
    }
    // By place and number of arms, each with what is least known about a wildcard.
    let mut sites: BTreeMap<(&str, u32, usize), (Wildcard, Vec<&Use>)> = BTreeMap::new();
    let mut lines = Vec::new();
    for own in uses {
        match own.site {
            Some(site) => {
                let key = (own.path.as_str(), site.line, site.arms);
                let known = sites.entry(key).or_insert((site.wildcard, Vec::new()));
                known.0 = known.0.max(site.wildcard);
                known.1.push(own);
            }
            None => lines.push(use_line(own)),
        }
    }
    let one = |((path, line, arms), (wildcard, own)): (_, (Wildcard, Vec<&Use>))| {
        let mut note = match wildcard {
            Wildcard::At(line) => format!("{arms} arms, wildcard arm at line {line}"),
            Wildcard::No => format!("{arms} arms, no wildcard arm"),
            Wildcard::Unknown => {
                format!("{arms} arms, inside another pattern: wildcard not established")
            }
        };
        let mut named: Vec<u32> = own.iter().map(|u| u.line).collect();
        named.dedup();
        // Then the match is not on this type alone, or some arms take several of its variants.
        if named.len() + usize::from(matches!(wildcard, Wildcard::At(_))) < arms {
            let named: Vec<String> = named.iter().map(u32::to_string).collect();
            note += &format!(", named at line {}", named.join(","));
        }
        Line {
            path: str::to_string(path),
            line,
            label: use_line(own[0]).label,
            note: Some(note),
        }
    };
    let mut all: Vec<Line> = sites.into_iter().map(one).collect();
    all.append(&mut lines);
    List {
        title: format!("match ({})", all.len()),
        lines: all,
        ..List::default()
    }
}

/// `inspect --op refs`.
pub fn refs(names: &Names, target: &SymbolRecord, tokens: u32) -> Result<Vec<Section>, ToolError> {
    let uses = uses_of(names, target, false)?;
    let in_tests = |own: &&Use| own.is_test;
    let production = |own: &&Use| !own.is_test;
    let mut lists = Vec::new();
    for kind in [
        UseKind::Implements,
        UseKind::Construct,
        UseKind::Match,
        UseKind::Call,
        UseKind::Type,
        UseKind::Field,
        UseKind::Value,
        UseKind::Import,
    ] {
        let own = uses.all.resolved.iter().filter(production);
        let own: Vec<&Use> = own.filter(|u| u.kind == kind).collect();
        if own.is_empty() {
            continue;
        }
        lists.push(match kind {
            UseKind::Match => matches(target, &own),
            _ => List::of_uses(word(kind), own.into_iter()),
        });
    }
    if lists.is_empty() {
        lists.push(List::of_uses("uses outside of tests", std::iter::empty()));
    }
    let own = uses.all.unresolved.iter().filter(production);
    let unresolved = List::of_uses(UNRESOLVED, own);
    if !unresolved.lines.is_empty() {
        lists.push(unresolved);
    }
    let plugin = plugin_edges(names, target)?;
    if !plugin.is_empty() {
        lists.push(from_plugin(plugin));
    }
    for (title, own) in [
        ("in tests", &uses.all.resolved),
        ("unresolved in tests", &uses.all.unresolved),
    ] {
        let mut own: Vec<&Use> = own.iter().filter(in_tests).collect();
        // By file, as the first thing that they lose is all but the lines.
        own.sort_by_key(|own| (&own.path, own.line));
        if !own.is_empty() {
            lists.push(List {
                is_test: true,
                ..List::of_uses(title, own.into_iter())
            });
        }
    }
    let mut sections = vec![section("", vec![place(target)])];
    sections.extend(unread(&uses));
    let left = tokens.saturating_sub(120);
    sections.extend(render(names, lists, left));
    for (title, places) in [
        ("other definitions of the name", &uses.definitions),
        ("the name means something else", &uses.others),
        ("in comments, strings and other files", &uses.mentions),
    ] {
        if places.is_empty() {
            continue;
        }
        let line = |(path, line): &(String, u32)| Line {
            path: path.clone(),
            line: *line,
            label: String::new(),
            note: None,
        };
        let lines: Vec<Line> = places.iter().map(line).collect();
        let used: u32 = sections.iter().map(json_tokens).sum();
        let mut budget = TokenBudget::new(tokens.saturating_sub(used + PLACE_TOKENS));
        let mut lines = by_file(&lines);
        let all = lines.len();
        if budget.fit(&mut lines) {
            lines.push(format!("and {} more files", all - lines.len()));
        }
        sections.push(section(format!("{title} ({})", places.len()), lines));
    }
    Ok(sections)
}

fn unread(uses: &Uses) -> Option<Section> {
    let title = format!(
        "not read, so uses can be missing ({} files)",
        uses.unread.len()
    );
    let shown = uses.unread.iter().take(10).cloned().collect();
    (!uses.unread.is_empty()).then(|| section(title, shown))
}

fn from_plugin(lines: Vec<Line>) -> List {
    List {
        title: format!("from the edges plugin ({})", lines.len()),
        lines,
        ..List::default()
    }
}

fn plugin_edges(names: &Names, target: &SymbolRecord) -> Result<Vec<Line>, StoreError> {
    let mut edges = names.store.edges_to(names.scope, &target.id)?;
    edges.retain(|edge| edge.confidence == EdgeConfidence::Plugin);
    let line = |edge: intel_proto::EdgeRecord| Line {
        path: edge.file,
        line: edge.line,
        label: format!("{} from {}", edge.kind, edge.src),
        note: None,
    };
    Ok(edges.into_iter().map(line).collect())
}

/// `inspect --op tests`.
pub fn tests(names: &Names, target: &SymbolRecord, tokens: u32) -> Result<Vec<Section>, ToolError> {
    let uses = uses_of(names, target, true)?;
    let mut sections = vec![section("", vec![place(target)])];
    sections.extend(unread(&uses));
    let left = tokens.saturating_sub(60);
    sections.extend(test_sections(names, target, &uses.tests, left, usize::MAX));
    Ok(sections)
}

fn test_sections(
    names: &Names,
    target: &SymbolRecord,
    tests: &Split<Test>,
    tokens: u32,
    cap: usize,
) -> Vec<Section> {
    let line = |test: &Test| {
        let mut label = test.name.clone().unwrap_or_else(|| "(no function)".into());
        if let Some(via) = &test.via {
            label.push_str(&format!(" via {via}"));
        }
        Line {
            path: test.path.clone(),
            line: test.line,
            label,
            note: Some(String::new()),
        }
    };
    let (sure, by_name) = (&tests.resolved, &tests.unresolved);
    let title = "tests that use it, directly or by one helper";
    let mut lists = vec![List {
        title: format!("{title} ({})", sure.len()),
        lines: sure.iter().map(line).collect(),
        ..List::default()
    }];
    if !by_name.is_empty() {
        lists.push(List {
            title: format!("tests where only the name says so ({})", by_name.len()),
            lines: by_name.iter().map(line).collect(),
            ..List::default()
        });
    }
    let lists = lists.into_iter().map(|list| list.cut_to(cap)).collect();
    let mut sections = render(names, lists, tokens);
    if let Some(command) = test_command(target, sure) {
        sections.insert(1, section("run them", vec![command]));
    }
    sections
}

/// The command that runs these tests.
fn test_command(target: &SymbolRecord, tests: &[Test]) -> Option<String> {
    let all: BTreeSet<&str> = tests.iter().map(|test| test.path.as_str()).collect();
    let mut files: Vec<&str> = all.iter().take(MAX_TEST_FILES).copied().collect();
    let extension = Path::new(files.first()?).extension()?.to_str()?;
    let command = match extension {
        "py" => format!("pytest {}", files.join(" ")),
        "rs" => {
            // The tests of a crate have names in common only by chance, so the crate is run.
            let root = |path: &&str| {
                let at = ["/src/", "/tests/"].iter().find_map(|dir| path.find(dir))?;
                path[..at].rsplit('/').next().map(str::to_string)
            };
            let crates: BTreeSet<String> = files.iter().filter_map(root).collect();
            let crates: Vec<String> = crates.iter().map(|name| format!(" -p {name}")).collect();
            let named: BTreeSet<&str> = tests
                .iter()
                .filter_map(|test| test.name.as_deref()?.rsplit(':').next())
                .collect();
            let only = named.first().filter(|_| named.len() == 1);
            let only = only.map(|name| format!(" {name}")).unwrap_or_default();
            format!("cargo test{}{only}", crates.concat())
        }
        "go" => {
            files.push(&target.file);
            let package = |path: &str| match path.rsplit_once('/') {
                Some((dir, _)) => format!("./{dir}"),
                None => ".".to_string(),
            };
            let packages: BTreeSet<String> = files.into_iter().map(package).collect();
            let packages: Vec<String> = packages.into_iter().collect();
            format!("go test {}", packages.join(" "))
        }
        "js" | "jsx" | "mjs" | "cjs" | "ts" | "tsx" => format!("npm test -- {}", files.join(" ")),
        _ => return None,
    };
    let more = all.len().saturating_sub(MAX_TEST_FILES);
    Some(match more {
        0 => command,
        more => format!("{command}  # and {more} more files"),
    })
}

/// `inspect` without an operation, for a symbol.
pub fn explain(
    names: &Names,
    target: &SymbolRecord,
    tokens: u32,
) -> Result<(Vec<Section>, bool), ToolError> {
    let (path, scope) = (target.file.as_str(), names.scope);
    let source = read_redacted_slice(names.store, scope, path, 1, u32::MAX, None)?.content;
    let lines: Vec<&str> = source.lines().collect();
    let children = names.store.symbols_in_file(scope, path)?;
    let mut sections = vec![section("", vec![place(target)])];
    let doc = whole_symbol_doc(path, &lines, target.start_line);
    let inside = doc.as_ref().map_or(0..0, |doc| doc.inside.clone());
    if let Some(doc) = doc {
        let mut text = doc.text;
        while text.last().is_some_and(|line| line.is_empty()) {
            text.pop();
        }
        sections.push(section("doc", text));
    }
    let shown = |i: usize| !inside.contains(&i);
    let own = definition(target, &lines, &children, shown);
    sections.push(section("definition", own));

    let uses = match uses_of(names, target, true) {
        Ok(uses) => uses,
        Err(ToolError::Store(StoreError::DeadlineExceeded)) => return Ok((sections, true)),
        Err(e) => return Err(e),
    };
    sections.extend(unread(&uses));
    // What a section can take, so that one with many entries leaves room for the next.
    let cap = (tokens / 170).clamp(6, 40) as usize;
    let production = || uses.all.resolved.iter().filter(|u| !u.is_test);
    let mut lists = Vec::new();
    let implementors = go_implementors(names, target, &lines, false)?;
    let mut with_tests = go_implementors(names, target, &lines, true)?;
    let is_known = |own: &Line| {
        let mut known = implementors.iter();
        known.any(|known| (&known.path, known.line) == (&own.path, own.line))
    };
    with_tests.retain(|own| !is_known(own));
    for (is_test, place, lines) in [(false, "", implementors), (true, "in tests ", with_tests)] {
        if !lines.is_empty() {
            let count = lines.len();
            let list = List {
                title: format!("implemented {place}by, as they have all its methods ({count})"),
                is_test,
                lines,
                ..List::default()
            };
            lists.push(list.cut_to(cap));
        }
    }
    let own: Vec<&Use> = production()
        .filter(|u| u.kind == UseKind::Implements)
        .collect();
    if !own.is_empty() {
        lists.push(List::of_uses("implemented or extended by", own.into_iter()).cut_to(2 * cap));
    }
    let own = uses.all.resolved.iter();
    let own = own.filter(|u| u.is_test && u.kind == UseKind::Implements);
    let own = List::of_uses("implemented or extended in tests by", own);
    if !own.lines.is_empty() {
        lists.push(List {
            is_test: true,
            ..own.cut_to(cap)
        });
    }
    let own: Vec<&Use> = production()
        .filter(|u| u.kind == UseKind::Construct)
        .collect();
    if !own.is_empty() {
        lists.push(by_function("constructed or selected", &own).cut_to(cap));
    }
    let own: Vec<&Use> = production().filter(|u| u.kind == UseKind::Match).collect();
    if !own.is_empty() {
        lists.push(matches(target, &own).cut_to(cap));
    }
    let calls = matches!(
        target.kind,
        SymbolKind::Function | SymbolKind::Method | SymbolKind::Macro
    );
    let title = if calls { "callers" } else { "used by" };
    let own: Vec<&Use> = production()
        .filter(|u| {
            matches!(
                u.kind,
                UseKind::Call | UseKind::Type | UseKind::Field | UseKind::Value
            )
        })
        .collect();
    lists.push(by_function(title, &own).cut_to(cap));
    let (plugin, late) = match plugin_edges(names, target) {
        Ok(plugin) => (plugin, false),
        Err(StoreError::DeadlineExceeded) => (Vec::new(), true),
        Err(e) => return Err(e.into()),
    };
    if !plugin.is_empty() {
        lists.push(from_plugin(plugin).cut_to(cap));
    }
    let own = uses.all.unresolved.iter().filter(|u| !u.is_test);
    let own: Vec<&Use> = own.collect();
    if !own.is_empty() {
        lists.push(by_function(UNRESOLVED, &own).cut_to(cap));
    }
    let used: u32 = sections.iter().map(json_tokens).sum();
    let left = tokens.saturating_sub(used);
    sections.extend(render(names, lists, left));
    sections.extend(test_sections(names, target, &uses.tests, left, cap));
    Ok((sections, late))
}

/// One line for each function that uses the symbol, with the number of its uses.
fn by_function(title: &str, uses: &[&Use]) -> List {
    let mut counts: HashMap<(&str, &str), usize> = HashMap::new();
    let mut firsts = Vec::new();
    for own in uses {
        let key = own.inside.as_deref().map(|inside| (&*own.path, inside));
        let count = key.map(|key| counts.entry(key).or_default());
        if count.is_none_or(|count| {
            *count += 1;
            *count == 1
        }) {
            firsts.push((key, own));
        }
    }
    let line = |(key, own): (Option<(&str, &str)>, &&Use)| {
        let mut line = use_line(own);
        if let Some(count) = key.map(|key| counts[&key]).filter(|count| *count > 1) {
            line.label.push_str(&format!(" ({count}x)"));
        }
        line
    };
    let lines: Vec<Line> = firsts.into_iter().map(line).collect();
    List {
        title: format!("{title} ({})", lines.len()),
        lines,
        ..List::default()
    }
}

/// The source of a symbol without the bodies of its functions, and where the methods are that
/// stand outside of it.
fn definition(
    target: &SymbolRecord,
    lines: &[&str],
    children: &[SymbolRecord],
    is_shown: impl Fn(usize) -> bool,
) -> Vec<String> {
    let from = (target.start_line as usize)
        .saturating_sub(1)
        .min(lines.len());
    let to = (target.end_line as usize).clamp(from, lines.len());
    let path = &target.file;
    let is_function = |sym: &SymbolRecord| {
        matches!(
            sym.kind,
            SymbolKind::Function | SymbolKind::Method | SymbolKind::Macro
        )
    };
    let mut hidden: Vec<(usize, usize)> = Vec::new();
    let mut max = MAX_TYPE_LINES;
    if is_function(target) {
        if to - from > MAX_WHOLE_LINES {
            hidden.push((from + header_len(path, &lines[from..to]), to));
        }
        max = usize::MAX;
    } else {
        for child in children
            .iter()
            .filter(|sym| is_function(sym) && sym.id != target.id)
        {
            let start = child.start_line as usize - 1;
            let end = (child.end_line as usize).min(to);
            if (from..to).contains(&start) && start < end {
                hidden.push((start + header_len(path, &lines[start..end]), end));
            }
        }
    }
    let mut own = Vec::new();
    let mut at = from;
    while at < to {
        if let Some((_, end)) = hidden
            .iter()
            .find(|(start, end)| *start == at && end > start)
        {
            if let Some(header) = own.last_mut() {
                let header: &mut String = header;
                header.push_str(&format!("  ... {} lines", end - at));
            }
            at = *end;
            continue;
        }
        if is_shown(at) {
            own.push(format!("{}: {}", at + 1, lines[at]));
        }
        at += 1;
    }
    if own.len() > max {
        let more = own.len() - max;
        own.truncate(max);
        own.push(format!("and {more} more lines: operation `symbol`"));
    }
    if !is_function(target) {
        let outside = |sym: &&SymbolRecord| {
            is_function(sym)
                && sym.parent_symbol.as_deref() == Some(&*target.name)
                // Another module in the file can have a type of this name.
                && sees(children, target.start_line, sym.start_line).is_some()
                && !(from..to).contains(&(sym.start_line as usize - 1))
        };
        let methods: Vec<String> = children
            .iter()
            .filter(outside)
            .map(|sym| format!("{}:{}", sym.name, sym.start_line))
            .collect();
        if !methods.is_empty() {
            own.push(format!("methods: {}", methods.join(", ")));
        }
    }
    own
}

/// The types that have every method of a Go interface, `with_tests` also those of tests. Nothing
/// else says that they implement it.
fn go_implementors(
    names: &Names,
    target: &SymbolRecord,
    lines: &[&str],
    with_tests: bool,
) -> Result<Vec<Line>, ToolError> {
    if target.kind != SymbolKind::Interface || !target.file.ends_with(".go") {
        return Ok(Vec::new());
    }
    let to = (target.end_line as usize).min(lines.len());
    let body = &lines[(target.start_line as usize).min(to)..to];
    let method = |line: &&str| {
        let line = line.trim_start();
        let len = line.find(|c: char| !(c.is_alphanumeric() || c == '_'))?;
        (len > 0 && line[len..].starts_with('(')).then(|| line[..len].to_string())
    };
    let mut types: Option<BTreeSet<(String, String)>> = None;
    for method in body.iter().filter_map(method) {
        let own = names.store.symbols_named(names.scope, &method)?;
        let own = own
            .iter()
            .filter(|sym| sym.name == method && (with_tests || !is_test_symbol(sym)));
        let own = own.filter_map(|sym| {
            let dir = sym.file.rsplit_once('/').map_or("", |(dir, _)| dir);
            let parent = sym.parent_symbol.as_deref()?;
            Some((dir.to_string(), parent.trim_start_matches('*').to_string()))
        });
        let own: BTreeSet<_> = own.collect();
        types = Some(match types {
            Some(known) => known.intersection(&own).cloned().collect(),
            None => own,
        });
    }
    let mut found = Vec::new();
    for (dir, name) in types.into_iter().flatten() {
        let own = names.store.symbols_named(names.scope, &name)?;
        let is_it = |sym: &&SymbolRecord| {
            let own = sym.file.rsplit_once('/').map_or("", |(dir, _)| dir);
            sym.name == name && own == dir && sym.kind != SymbolKind::Interface
        };
        let Some(sym) = own.iter().find(is_it) else {
            continue;
        };
        found.push(Line {
            path: sym.file.clone(),
            line: sym.start_line,
            label: format!("{} {}", sym.kind.as_str(), name_in_file(sym)),
            note: Some(String::new()),
        });
    }
    Ok(found)
}
