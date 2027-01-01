//! `inspect --op explain`, `refs` and `tests`: what a symbol is, and every place that uses it, as
//! titled lists that a small budget cuts from the end. covers: AIRA-433

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::path::Path;

use intel_parse::{MatchSite, UseKind, Wildcard};
use intel_proto::{json_tokens, EdgeConfidence, Section, SymbolKind, SymbolRecord};
use intel_store::StoreError;

use crate::doc_comments::{header_len, whole_symbol_doc};
use crate::outline::first_fitting;
use crate::refs::{source_line, uses_of, Test, Use, Uses};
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

/// An enum of titles, so that a test can go through all of them.
macro_rules! titles {
    ($($name:ident: $text:expr,)*) => {
        #[derive(Debug, Clone, Copy, PartialEq, Eq)]
        enum Title {
            $($name,)*
        }

        impl Title {
            #[cfg(test)]
            const ALL: &'static [Self] = &[$(Self::$name,)*];

            fn text(self) -> &'static str {
                match self {
                    $(Self::$name => $text,)*
                }
            }
        }
    };
}

// Every title of these operations. The last four are the only ones with places that are not matched
// as uses of the symbol, and none of them says that a place is no use. A list of uses that is shown
// when it is empty says how they are matched, by import and name: what the text of imports and
// paths leads to, without a compiler. covers: AIRA-433
titles! {
    Place: "",
    Doc: "doc",
    Definition: "definition",
    Unread: "files not read, so uses can be missing",
    Implements: word(UseKind::Implements),
    Construct: word(UseKind::Construct),
    Match: word(UseKind::Match),
    Call: word(UseKind::Call),
    Type: word(UseKind::Type),
    Field: word(UseKind::Field),
    Value: word(UseKind::Value),
    Import: word(UseKind::Import),
    NoUses: "uses outside of tests, matched by import and name",
    UsesInTests: "uses in tests",
    HasMethods: "implemented by, as they have all its methods",
    HasMethodsInTests: "implemented in tests by, as they have all its methods",
    Implementors: "implemented or extended by",
    ImplementorsInTests: "implemented or extended in tests by",
    Constructed: "constructed or selected",
    Callers: "callers, matched by import and name",
    UsedBy: "other uses, matched by import and name",
    Plugin: "plugin edges to this name",
    Tests: "tests that use it, directly or by one helper, matched by import and name",
    RunThem: "run them",
    Others: "other places with this name",
    OthersInTests: "other places in tests with this name",
    Definitions: "other definitions of the name",
    Mentions: "in comments, strings and other files",
}

/// How a use is matched, in the titles of the lists of uses that are shown when they are empty.
const METHOD: &str = "matched by import and name";
/// What the lists rest on.
const LEGEND: &str = "uses are matched from the text of imports and paths, no compiler; a rare layout can list a place wrongly or leave a real use under other places with this name";

/// The place of the target, what the lists rest on, and what was not searched.
fn head(names: &Names, target: &SymbolRecord) -> Section {
    let mut lines = vec![place(target), LEGEND.to_string()];
    let globs = names.cfg.exclude_globs.iter();
    let patterns = globs.filter(|glob| !glob.trim().is_empty()).count();
    if patterns > 0 {
        let plural = if patterns == 1 { "" } else { "s" };
        lines.push(format!(
            "paths matching {patterns} exclude pattern{plural} not searched"
        ));
    }
    section(Title::Place, lines)
}

fn section(title: Title, lines: Vec<String>) -> Section {
    Section {
        title: title.text().to_string(),
        lines,
    }
}

fn counted(title: Title, count: usize, lines: Vec<String>) -> Section {
    debug_assert!(count > 0 || title.text().contains(METHOD));
    Section {
        title: format!("{} ({count})", title.text()),
        lines,
    }
}

/// What the syntax says of a place, whether it is known to use the symbol or not.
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
        UseKind::Local => "name",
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
    /// How many places it stands for.
    places: usize,
}

struct List {
    title: Title,
    /// How many places the title counts.
    count: usize,
    /// The first to lose detail.
    is_minor: bool,
    lines: Vec<Line>,
    /// How many more places there are.
    more: usize,
}

impl List {
    fn new(title: Title, lines: Vec<Line>) -> Self {
        Self {
            title,
            count: lines.iter().map(|line| line.places).sum(),
            is_minor: false,
            lines,
            more: 0,
        }
    }

    fn of_uses<'a>(title: Title, uses: impl Iterator<Item = &'a Use>) -> Self {
        Self::new(title, uses.map(use_line).collect())
    }

    fn minor(self) -> Self {
        Self {
            is_minor: true,
            ..self
        }
    }

    fn cut_to(mut self, cap: usize) -> Self {
        self.more = self.lines.iter().skip(cap).map(|line| line.places).sum();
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
        places: 1,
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
fn by_file<'a>(places: impl IntoIterator<Item = (&'a str, u32)>) -> Vec<String> {
    let mut lines: Vec<String> = Vec::new();
    let mut last: Option<(&str, u32)> = None;
    for (path, line) in places {
        match (last, lines.last_mut()) {
            (Some((last, before)), Some(own)) if last == path => {
                if before != line {
                    own.push_str(&format!(",{line}"));
                }
            }
            _ => lines.push(format!("{path}:{line}")),
        }
        last = Some((path, line));
    }
    lines
}

/// Renders lists with as much detail as the budget allows. The minor ones lose theirs first.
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
                let rest = list.lines.iter().filter(|line| !is_noted(line));
                lines.extend(by_file(rest.map(|line| (line.path.as_str(), line.line))));
                lines
            }
        }
    };
    // The detail of the major lists, and of the minor ones.
    let forms = [
        (Detail::Source(MAX_SOURCE_CHARS), Detail::Source(60)),
        (Detail::Source(MAX_SOURCE_CHARS), Detail::Lines),
        (Detail::Source(60), Detail::Lines),
        (Detail::Source(0), Detail::Lines),
        (Detail::Lines, Detail::Lines),
    ];
    let (sections, _) = first_fitting(tokens, forms.len(), |form| {
        let (major, minor) = forms[form];
        let own = lists.iter().map(|list| {
            let detail = if list.is_minor { minor } else { major };
            let mut lines = lines_of(list, detail);
            if list.more > 0 {
                let operation = match list.title {
                    Title::Tests => "tests",
                    _ => "refs",
                };
                lines.push(format!("and {} more: operation `{operation}`", list.more));
            }
            counted(list.title, list.count, lines)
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
        return List::of_uses(Title::Match, uses.iter().copied());
    }
    let mut sites: BTreeMap<(&str, MatchSite), Vec<&Use>> = BTreeMap::new();
    let mut lines = Vec::new();
    for own in uses {
        match own.site {
            Some(site) => sites.entry((&own.path, site)).or_default().push(own),
            None => lines.push(use_line(own)),
        }
    }
    let one = |((path, site), own): ((&str, MatchSite), Vec<&Use>)| {
        let arms = site.arms;
        let mut note = match site.wildcard {
            Wildcard::At(line) => format!("{arms} arms, wildcard arm at line {line}"),
            Wildcard::No => format!("{arms} arms, no wildcard arm"),
            Wildcard::Unknown => format!("{arms} arms, wildcard not established"),
        };
        let mut named: Vec<u32> = own.iter().map(|u| u.line).collect();
        named.dedup();
        // Then the match is not on this type alone, or some arms take several of its variants.
        if named.len() + usize::from(matches!(site.wildcard, Wildcard::At(_))) < arms {
            let named: Vec<String> = named.iter().map(u32::to_string).collect();
            note += &format!(", named at line {}", named.join(","));
        }
        Line {
            path: path.to_string(),
            line: site.line,
            label: use_line(own[0]).label,
            note: Some(note),
            places: 1,
        }
    };
    let mut all: Vec<Line> = sites.into_iter().map(one).collect();
    all.append(&mut lines);
    List::new(Title::Match, all)
}

/// `inspect --op refs`. The last lists have all their places, whatever fits.
pub fn refs(names: &Names, target: &SymbolRecord, tokens: u32) -> Result<Vec<Section>, ToolError> {
    let uses = uses_of(names, target, false)?;
    let mut lists = Vec::new();
    for (kind, title) in [
        (UseKind::Implements, Title::Implements),
        (UseKind::Construct, Title::Construct),
        (UseKind::Match, Title::Match),
        (UseKind::Call, Title::Call),
        (UseKind::Type, Title::Type),
        (UseKind::Field, Title::Field),
        (UseKind::Value, Title::Value),
        (UseKind::Import, Title::Import),
    ] {
        let own = uses.resolved.iter().filter(|u| !u.is_test);
        let own: Vec<&Use> = own.filter(|u| u.kind == kind).collect();
        if own.is_empty() {
            continue;
        }
        lists.push(match kind {
            UseKind::Match => matches(target, &own),
            _ => List::of_uses(title, own.into_iter()),
        });
    }
    if lists.is_empty() {
        lists.push(List::new(Title::NoUses, Vec::new()));
    }
    let plugin = plugin_edges(names, target)?;
    if !plugin.is_empty() {
        lists.push(List::new(Title::Plugin, plugin));
    }
    let mut own: Vec<&Use> = uses.resolved.iter().filter(|own| own.is_test).collect();
    // By file, as the first thing that they lose is all but the lines.
    own.sort_by_key(|own| (&own.path, own.line));
    if !own.is_empty() {
        lists.push(List::of_uses(Title::UsesInTests, own.into_iter()).minor());
    }
    if !uses.others.is_empty() {
        lists.push(List::of_uses(Title::Others, uses.others.iter()).minor());
    }
    let mut sections = vec![head(names, target)];
    sections.extend(unread(&uses));
    let left = tokens.saturating_sub(120);
    sections.extend(render(names, lists, left));
    for (title, places) in [
        (Title::Definitions, &uses.definitions),
        (Title::Mentions, &uses.mentions),
    ] {
        if !places.is_empty() {
            let own = places.iter().map(|(path, line)| (path.as_str(), *line));
            sections.push(counted(title, places.len(), by_file(own)));
        }
    }
    Ok(sections)
}

fn unread(uses: &Uses) -> Option<Section> {
    let shown = uses.unread.iter().take(10).cloned().collect();
    (!uses.unread.is_empty()).then(|| counted(Title::Unread, uses.unread.len(), shown))
}

fn plugin_edges(names: &Names, target: &SymbolRecord) -> Result<Vec<Line>, StoreError> {
    let mut edges = names.store.edges_to(names.scope, &target.id)?;
    edges.retain(|edge| edge.confidence == EdgeConfidence::Plugin);
    let line = |edge: intel_proto::EdgeRecord| Line {
        path: edge.file,
        line: edge.line,
        label: format!("{} from {}", edge.kind, edge.src),
        note: None,
        places: 1,
    };
    Ok(edges.into_iter().map(line).collect())
}

/// `inspect --op tests`.
pub fn tests(names: &Names, target: &SymbolRecord, tokens: u32) -> Result<Vec<Section>, ToolError> {
    let uses = uses_of(names, target, true)?;
    let mut sections = vec![head(names, target)];
    sections.extend(unread(&uses));
    let left = tokens.saturating_sub(60);
    let others = uses.others.iter().filter(|own| own.is_test).collect();
    let others = short(Title::OthersInTests, others, usize::MAX);
    let lists = Vec::new();
    sections.extend(with_tests(
        names,
        target,
        lists,
        &uses,
        others,
        left,
        usize::MAX,
    ));
    Ok(sections)
}

/// The first of the places that are not matched as uses, and how many more there are.
fn short(title: Title, others: Vec<&Use>, cap: usize) -> Option<List> {
    let list = by_function(title, &others).cut_to(cap).minor();
    (!others.is_empty()).then_some(list)
}

/// Renders `lists`, the tests with the command that runs them, and `others`.
fn with_tests(
    names: &Names,
    target: &SymbolRecord,
    mut lists: Vec<List>,
    uses: &Uses,
    others: Option<List>,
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
            places: 1,
        }
    };
    lists.push(List::new(Title::Tests, uses.tests.iter().map(line).collect()).cut_to(cap));
    let after = lists.len();
    lists.extend(others);
    let command = test_command(target, &uses.tests);
    let command = command.map(|command| section(Title::RunThem, vec![command]));
    let left = tokens.saturating_sub(command.as_ref().map_or(0, json_tokens));
    let mut sections = render(names, lists, left);
    if let Some(command) = command {
        sections.insert(after, command);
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
    let mut sections = vec![head(names, target)];
    let doc = whole_symbol_doc(path, &lines, target.start_line);
    let inside = doc.as_ref().map_or(0..0, |doc| doc.inside.clone());
    if let Some(doc) = doc {
        let mut text = doc.text;
        while text.last().is_some_and(|line| line.is_empty()) {
            text.pop();
        }
        sections.push(section(Title::Doc, text));
    }
    let shown = |i: usize| !inside.contains(&i);
    let own = definition(target, &lines, &children, shown);
    sections.push(section(Title::Definition, own));

    let uses = match uses_of(names, target, true) {
        Ok(uses) => uses,
        Err(ToolError::Store(StoreError::DeadlineExceeded)) => return Ok((sections, true)),
        Err(e) => return Err(e),
    };
    sections.extend(unread(&uses));
    // What a section can take, so that one with many entries leaves room for the next.
    let cap = (tokens / 170).clamp(6, 40) as usize;
    let production = || uses.resolved.iter().filter(|u| !u.is_test);
    let mut lists = Vec::new();
    let implementors = go_implementors(names, target, &lines, false)?;
    let mut in_tests = go_implementors(names, target, &lines, true)?;
    let is_known = |own: &Line| {
        let mut known = implementors.iter();
        known.any(|known| (&known.path, known.line) == (&own.path, own.line))
    };
    in_tests.retain(|own| !is_known(own));
    if !implementors.is_empty() {
        lists.push(List::new(Title::HasMethods, implementors).cut_to(cap));
    }
    if !in_tests.is_empty() {
        let list = List::new(Title::HasMethodsInTests, in_tests);
        lists.push(list.minor().cut_to(cap));
    }
    let own: Vec<&Use> = production()
        .filter(|u| u.kind == UseKind::Implements)
        .collect();
    if !own.is_empty() {
        lists.push(List::of_uses(Title::Implementors, own.into_iter()).cut_to(2 * cap));
    }
    let own = uses.resolved.iter();
    let own = own.filter(|u| u.is_test && u.kind == UseKind::Implements);
    let own = List::of_uses(Title::ImplementorsInTests, own);
    if !own.lines.is_empty() {
        lists.push(own.minor().cut_to(cap));
    }
    let own: Vec<&Use> = production()
        .filter(|u| u.kind == UseKind::Construct)
        .collect();
    if !own.is_empty() {
        lists.push(by_function(Title::Constructed, &own).cut_to(cap));
    }
    let own: Vec<&Use> = production().filter(|u| u.kind == UseKind::Match).collect();
    if !own.is_empty() {
        lists.push(matches(target, &own).cut_to(cap));
    }
    let calls = matches!(
        target.kind,
        SymbolKind::Function | SymbolKind::Method | SymbolKind::Macro
    );
    let title = if calls { Title::Callers } else { Title::UsedBy };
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
        lists.push(List::new(Title::Plugin, plugin).cut_to(cap));
    }
    let others = short(Title::Others, uses.others.iter().collect(), cap);
    let used: u32 = sections.iter().map(json_tokens).sum();
    let left = tokens.saturating_sub(used);
    let own = with_tests(names, target, lists, &uses, others, left, cap);
    sections.extend(own);
    Ok((sections, late))
}

/// One line for each function that uses the symbol, with the number of its uses.
fn by_function(title: Title, uses: &[&Use]) -> List {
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
        line.places = key.map_or(1, |key| counts[&key]);
        if line.places > 1 {
            line.label.push_str(&format!(" ({}x)", line.places));
        }
        line
    };
    List::new(title, firsts.into_iter().map(line).collect())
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
            places: 1,
        });
    }
    Ok(found)
}

#[cfg(test)]
mod tests {
    use super::*;

    /// What a text says of the places beside it.
    #[derive(Debug, PartialEq)]
    enum Says {
        /// They use the symbol.
        Use,
        /// What the syntax is there, or no more than that the name is there.
        Nothing,
        /// It has no place.
        NoPlace,
    }

    /// Five reviews found a use under a title that denied it. No text denies one. The matches have
    /// no wildcard arm here, so that a new text is judged too.
    // verifies: AIRA-433
    #[test]
    fn no_title_and_no_mark_says_that_a_place_is_no_use() {
        let of_title = |title: Title| match title {
            Title::Place | Title::Doc | Title::Definition => Says::NoPlace,
            Title::Unread | Title::RunThem => Says::NoPlace,
            Title::Implements | Title::Construct | Title::Match | Title::Call => Says::Use,
            Title::Type | Title::Field | Title::Value | Title::Import => Says::Use,
            Title::NoUses | Title::UsesInTests | Title::Constructed => Says::Use,
            Title::HasMethods | Title::HasMethodsInTests => Says::Use,
            Title::Implementors | Title::ImplementorsInTests => Says::Use,
            Title::Callers | Title::UsedBy | Title::Tests => Says::Use,
            // Round 8: the store gives an edge of the plugin to every symbol of its name.
            Title::Plugin | Title::Others | Title::OthersInTests => Says::Nothing,
            Title::Definitions | Title::Mentions => Says::Nothing,
        };
        let said = |says: Says| -> Vec<&str> {
            let own = Title::ALL.iter().filter(|title| of_title(**title) == says);
            own.map(|title| title.text()).collect()
        };
        assert_eq!(
            said(Says::NoPlace),
            [
                "",
                "doc",
                "definition",
                "files not read, so uses can be missing",
                "run them",
            ]
        );
        assert_eq!(
            said(Says::Use),
            [
                "implements",
                "construct",
                "match",
                "call",
                "type",
                "field",
                "value",
                "import",
                "uses outside of tests, matched by import and name",
                "uses in tests",
                "implemented by, as they have all its methods",
                "implemented in tests by, as they have all its methods",
                "implemented or extended by",
                "implemented or extended in tests by",
                "constructed or selected",
                "callers, matched by import and name",
                "other uses, matched by import and name",
                "tests that use it, directly or by one helper, matched by import and name",
            ]
        );
        assert_eq!(
            said(Says::Nothing),
            [
                "plugin edges to this name",
                "other places with this name",
                "other places in tests with this name",
                "other definitions of the name",
                "in comments, strings and other files",
            ]
        );

        // A place that uses it can be among the others: these are shown when they are empty, and
        // say how a use is matched.
        for title in [Title::NoUses, Title::Callers, Title::UsedBy, Title::Tests] {
            let own = counted(title, 0, Vec::new()).title;
            assert!(own.contains("matched by import and name"), "{own}");
        }
        // Round 7: what is matched from the text is no more than that. No title claims more.
        for title in Title::ALL {
            for word in ["establish", "resolved", "verified", "confirmed", "known"] {
                assert!(!title.text().contains(word), "{title:?}: {word}");
            }
        }
        assert!(LEGEND.contains("no compiler"), "{LEGEND}");

        // The mark of a line is what the syntax is there, also in the lists that say nothing.
        let marks = [
            (UseKind::Definition, "definition"),
            (UseKind::Implements, "implements"),
            (UseKind::Construct, "construct"),
            (UseKind::Match, "match"),
            (UseKind::Call, "call"),
            (UseKind::Type, "type"),
            (UseKind::Field, "field"),
            (UseKind::Value, "value"),
            (UseKind::Import, "import"),
            (UseKind::Local, "name"),
            (UseKind::Text, "text"),
        ];
        let place = |kind: UseKind, implementor: Option<&str>| {
            use_line(&Use {
                is_test: false,
                kind,
                path: "a.rs".into(),
                line: 1,
                inside: Some("f".into()),
                implementor: implementor.map(String::from),
                site: None,
            })
        };
        for (kind, mark) in marks {
            // All kinds are in the table.
            match kind {
                UseKind::Definition | UseKind::Implements | UseKind::Construct => {}
                UseKind::Match | UseKind::Call | UseKind::Type | UseKind::Field => {}
                UseKind::Value | UseKind::Import | UseKind::Local | UseKind::Text => {}
            }
            assert_eq!(place(kind, None).label, format!("{mark} in f"));
            assert!(place(kind, None).note.is_none());
        }
        assert_eq!(place(UseKind::Implements, Some("T")).label, "implements T");
        let twice = [place_of("a.rs"), place_of("a.rs")];
        let twice: Vec<&Use> = twice.iter().collect();
        let list = short(Title::Others, twice, 9).unwrap();
        assert_eq!(list.lines[0].label, "call in f (2x)");
    }

    fn place_of(path: &str) -> Use {
        Use {
            is_test: false,
            kind: UseKind::Call,
            path: path.into(),
            line: 1,
            inside: Some("f".into()),
            implementor: None,
            site: None,
        }
    }
}
