//! Doc comments, read from the lines of a file. They are not in the index: the file is there at
//! query time, and its lines match the symbols of the live overlay. covers: AIRA-430

use std::ops::Range;
use std::sync::LazyLock;

use regex::{Match, Regex, RegexBuilder};

/// Attributes and decorators between a comment and its symbol are looked through this far.
const MAX_ATTRIBUTE_LINES: usize = 30;
/// The decorators and the header of a Python function can be this long.
const MAX_HEADER_LINES: usize = 200;

// Strings and comments as a whole, and brackets. A quote alone opens a string that has no end.
static RUST_TOKENS: LazyLock<Regex> = LazyLock::new(|| {
    tokens(
        r##"r"[^"]*"|r#".*?"#|"(?:\\.|[^"\\])*"|'(?:\\.[^']*|[^'\\])'|//[^\n]*|/\*.*?\*/|["()\[\]{}]"##,
    )
});
static C_TOKENS: LazyLock<Regex> = LazyLock::new(|| {
    tokens(
        r#""(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|`(?:\\.|[^`\\])*`|//[^\n]*|/\*.*?\*/|["'`()\[\]{}]"#,
    )
});
/// Also the colons, and the words that begin a header.
static PYTHON_TOKENS: LazyLock<Regex> = LazyLock::new(|| {
    tokens(
        r#""""(?:\\.|[^\\])*?"""|'''(?:\\.|[^\\])*?'''|"(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|#[^\n]*|(?m:^[ \t]*(?:async[ \t]+def|def|class)\b)|["'()\[\]{}:]"#,
    )
});

fn tokens(pattern: &str) -> Regex {
    let regex = RegexBuilder::new(pattern)
        .dot_matches_new_line(true)
        .build();
    regex.expect("a valid pattern")
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Style {
    Go,
    Rust,
    Python,
    /// C, JavaScript and TypeScript.
    C,
    Markdown,
    None,
}

fn style_of(path: &str) -> Style {
    let extension = path.rsplit_once('.').map_or("", |(_, extension)| extension);
    match extension.to_ascii_lowercase().as_str() {
        "go" => Style::Go,
        "rs" => Style::Rust,
        "py" | "pyi" => Style::Python,
        "js" | "jsx" | "mjs" | "cjs" | "ts" | "tsx" | "mts" | "cts" | "c" | "h" | "cc" | "cpp"
        | "hpp" => Style::C,
        "md" | "markdown" => Style::Markdown,
        _ => Style::None,
    }
}

/// What the file says about itself, with its paragraphs.
pub fn file_doc(path: &str, lines: &[&str]) -> Option<String> {
    let style = style_of(path);
    let text = match style {
        Style::Python => docstring(lines).map(|(_, text)| text),
        Style::Rust => {
            let from = lines
                .iter()
                .position(|l| l.trim_start().starts_with("//!"))?;
            // Only the attributes and other comments of the file may stand before it.
            let is_code =
                |l: &&str| !l.trim().is_empty() && !l.trim_start().starts_with(['/', '#']);
            if lines[..from].iter().any(is_code) {
                return None;
            }
            let own = lines[from..].iter().map(|l| l.trim_start());
            let own = own.map_while(|l| l.strip_prefix("//!").map(unindent));
            Some(own.collect())
        }
        Style::Go => {
            let package = lines.iter().position(|l| l.starts_with("package "))?;
            comment_above(Style::Go, lines, package)
        }
        Style::C => {
            let first = lines.iter().position(|l| !l.trim().is_empty())?;
            let comment = |l: &&&str| l.trim_start().starts_with(['/', '*']);
            let len = lines[first..].iter().take_while(comment).count();
            let after = lines.get(first + len).map_or("", |l| l.trim());
            let is_detached = after.is_empty() || after.starts_with(['#', '\'', '"']);
            comment_above(Style::C, lines, first + len)
                .filter(|_| is_detached || after.starts_with("import"))
        }
        Style::Markdown => {
            // In a block of code, `# ` begins a comment.
            let is_fence = |l: &&&str| ["```", "~~~"].iter().any(|f| l.trim_start().starts_with(f));
            let mut text = lines.iter().take_while(|l| !is_fence(l));
            let heading = text.find_map(|l| l.strip_prefix("# "));
            heading.map(|h| vec![h.trim().to_string()])
        }
        Style::None => None,
    }?;
    let is_licence = |l: &String| l.contains("Copyright") || l.contains("SPDX-");
    if matches!(style, Style::Go | Style::C) && text.iter().any(is_licence) {
        return None;
    }
    let text = text.join("\n").trim().to_string();
    (!text.is_empty()).then_some(text)
}

/// The first paragraph of the doc comment of the symbol that starts at `start_line`.
pub fn symbol_doc(path: &str, lines: &[&str], start_line: u32) -> Option<String> {
    let doc = whole_symbol_doc(path, lines, start_line)?;
    Some(first_paragraph(&doc.text)).filter(|text| !text.is_empty())
}

pub struct SymbolDoc {
    pub text: Vec<String>,
    /// The lines of the symbol itself that hold it, from 0 on.
    pub inside: Range<usize>,
}

/// All of the doc comment of the symbol that starts at `start_line`.
pub fn whole_symbol_doc(path: &str, lines: &[&str], start_line: u32) -> Option<SymbolDoc> {
    let at = (start_line as usize).checked_sub(1)?;
    match style_of(path) {
        Style::Markdown | Style::None => None,
        Style::Python => {
            let body = at + python_header_len(lines.get(at..)?)?;
            let (from, text) = docstring(lines.get(body..)?)?;
            let inside = body + from..body + from + text.len();
            Some(SymbolDoc { text, inside })
        }
        style => {
            let text = comment_above(style, lines, at.min(lines.len()))?;
            Some(SymbolDoc { text, inside: 0..0 })
        }
    }
}

/// How many of the lines from `start_line` on are the header of a function, up to its body.
pub fn header_len(path: &str, lines: &[&str]) -> usize {
    if style_of(path) == Style::Python {
        return python_header_len(lines).unwrap_or(1);
    }
    let opens = |l: &&str| l.contains('{') || l.trim_end().ends_with(';');
    lines.iter().position(opens).map_or(1, |at| at + 1)
}

/// The first paragraph of `text` in one line.
pub fn first_paragraph<S: AsRef<str>>(text: &[S]) -> String {
    let lines = text.iter().map(|l| l.as_ref().trim());
    let mut lines = lines.skip_while(|l| l.is_empty());
    let own: Vec<&str> = lines
        .by_ref()
        .take_while(|l| !l.is_empty() && !l.starts_with('@'))
        .collect();
    own.join(" ")
}

fn unindent(line: &str) -> String {
    let line = line.trim_end();
    line.strip_prefix(' ').unwrap_or(line).to_string()
}

/// The first token of `text` that `is_stop` accepts, given how many brackets are open after it.
/// Brackets in strings and comments do not count. `None` if a string is not closed.
fn find_token<'t>(
    tokens: &Regex,
    text: &'t str,
    is_stop: impl Fn(i32, &str) -> bool,
) -> Option<Match<'t>> {
    let mut depth = 0;
    for token in tokens.find_iter(text) {
        match token.as_str() {
            "(" | "[" | "{" => depth += 1,
            ")" | "]" | "}" => depth -= 1,
            "\"" | "'" | "`" => return None,
            _ => {}
        }
        if is_stop(depth, token.as_str()) {
            return Some(token);
        }
    }
    None
}

/// How the attributes or decorators of a language begin, and its tokens.
fn decorations(style: Style) -> Option<(&'static str, &'static Regex)> {
    match style {
        Style::Rust => Some(("#[", &RUST_TOKENS)),
        Style::C => Some(("@", &C_TOKENS)),
        _ => None,
    }
}

/// `text` after the attributes or decorators, and the comments, that it begins with. `None` if
/// one of them has no end.
fn after_decorations(style: Style, text: &str) -> Option<&str> {
    let (mark, tokens) = decorations(style)?;
    let mut rest = text.trim_start();
    loop {
        if rest.starts_with("//") {
            rest = rest.split_once('\n').map_or("", |(_, rest)| rest);
        } else if let Some(own) = rest.strip_prefix(&mark[..1]) {
            let is_name = |c: char| c.is_alphanumeric() || matches!(c, '_' | '$' | '.');
            rest = own.trim_start_matches(is_name);
            if rest.starts_with(['(', '[']) {
                rest = &rest[find_token(tokens, rest, |depth, _| depth == 0)?.end()..];
            }
        } else {
            return Some(rest);
        }
        rest = rest.trim_start();
    }
}

/// The signature of a symbol without its attributes or decorators.
pub fn without_decorations<'t>(path: &str, signature: &'t str) -> &'t str {
    after_decorations(style_of(path), signature).unwrap_or(signature)
}

/// The line that opens the attributes or decorators that are all of the lines up to the last.
fn decoration_start(style: Style, lines: &[&str]) -> Option<usize> {
    let (mark, _) = decorations(style)?;
    let last = lines.last()?.trim();
    if last.is_empty() || last.starts_with("//") || last.ends_with("*/") {
        return None;
    }
    let mut near = lines.iter().rev().take(MAX_ATTRIBUTE_LINES);
    let from = lines.len() - 1 - near.position(|l| l.trim_start().starts_with(mark))?;
    let text = lines[from..].join("\n");
    after_decorations(style, &text)?.is_empty().then_some(from)
}

/// The lines of the comment that ends directly above line `at` (counted from 0).
fn comment_above(style: Style, lines: &[&str], at: usize) -> Option<Vec<String>> {
    let mut end = at;
    while let Some(from) = decoration_start(style, &lines[..end]) {
        end = from;
    }
    let above = &lines[..end];
    if above.last()?.trim_end().ends_with("*/") {
        let from = above.iter().rposition(|l| l.contains("/*"))?;
        let first = above[from].trim_start();
        if !first.starts_with("/*") || (style == Style::Rust && !first.starts_with("/**")) {
            return None;
        }
        // The comment that ends here is not the one that begins the line.
        let text = above[from..].join("\n");
        let text = text.trim();
        if text.find("*/") != Some(text.len() - 2) {
            return None;
        }
        let strip = |line: &&str| {
            let line = line.trim();
            let line = line.strip_suffix("*/").unwrap_or(line);
            let line = line.strip_prefix('/').unwrap_or(line);
            unindent(line.trim_start_matches('*'))
        };
        return Some(above[from..].iter().map(strip).collect());
    }
    let marker = if style == Style::Rust { "///" } else { "//" };
    let own = above.iter().rev().map(|l| l.trim_start());
    let own = own.map_while(|l| l.strip_prefix(marker));
    // `//go:build`, `//nolint` and `// eslint-disable-next-line` are for tools.
    let is_directive = |l: &&str| {
        let word = l.split(' ').next().unwrap_or_default();
        match style {
            Style::Go => word.contains(':') || word == "nolint" || *l == " +build",
            Style::C => ["eslint-", "@ts-", "prettier-"]
                .iter()
                .any(|tool| l.trim_start().starts_with(tool)),
            _ => false,
        }
    };
    let mut text: Vec<String> = own.filter(|l| !is_directive(l)).map(unindent).collect();
    text.reverse();
    (!text.is_empty()).then_some(text)
}

/// How many lines the decorators and the header of a `def` or `class` take. `None` for other
/// statements and for a body on the header line.
fn python_header_len(lines: &[&str]) -> Option<usize> {
    let is_header = |token: &str| token.trim_start().starts_with(['a', 'c', 'd']);
    let text = lines[..lines.len().min(MAX_HEADER_LINES)].join("\n");
    let header = find_token(&PYTHON_TOKENS, &text, |_, token| is_header(token))?;
    if header.start() > 0 && !lines[0].trim_start().starts_with('@') {
        return None;
    }
    // In code that is being written, the next header can come before the end of this one.
    let is_end = |depth, token: &str| is_header(token) || (depth == 0 && token == ":");
    let after = &text[header.end()..];
    let end = find_token(&PYTHON_TOKENS, after, is_end).filter(|token| token.as_str() == ":")?;
    let body = after[end.end()..].lines().next().unwrap_or_default().trim();
    let header_lines = text[..header.end() + end.end()].lines().count();
    (body.is_empty() || body.starts_with('#')).then_some(header_lines)
}

/// The string that is the first statement of `lines`, and the line where it begins.
fn docstring(lines: &[&str]) -> Option<(usize, Vec<String>)> {
    let is_blank = |l: &&str| l.trim().is_empty() || l.trim_start().starts_with('#');
    let from = lines.iter().position(|l| !is_blank(l))?;
    let first = lines[from]
        .trim_start()
        .trim_start_matches(['r', 'R', 'u', 'U']);
    let quote = ["\"\"\"", "'''", "\"", "'"]
        .into_iter()
        .find(|quote| first.starts_with(quote))?;
    let mut text = Vec::new();
    let rest = lines[from + 1..].iter().map(|l| l.trim_end());
    for line in std::iter::once(&first[quote.len()..]).chain(rest) {
        if let Some((last, after)) = line.split_once(quote) {
            text.push(last.trim().to_string());
            // Else the string is a part of an expression.
            let after = after.trim_start();
            return (after.is_empty() || after.starts_with(['#', ';'])).then_some((from, text));
        }
        if quote.len() == 1 {
            return None;
        }
        text.push(line.trim().to_string());
    }
    None
}

#[cfg(test)]
mod tests {
    use super::*;

    fn doc(path: &str, source: &str, at: &str) -> Option<String> {
        let lines: Vec<&str> = source.lines().collect();
        let line = lines.iter().position(|l| l.contains(at)).expect(at);
        symbol_doc(path, &lines, line as u32 + 1)
    }

    fn of_file(path: &str, source: &str) -> Option<String> {
        file_doc(path, &source.lines().collect::<Vec<_>>())
    }

    // verifies: AIRA-430
    #[test]
    fn go_comments() {
        let go = "//go:build linux\n\n// Package a does\n// two things.\n//\n// More.\npackage a\n\n// Run starts\n// the job.\n//\n// It blocks.\n//\n//nolint:gocyclo\nfunc Run() {}\n\nfunc Bare() {}\n\n/*\nBlock says so.\n*/\ntype T struct{}\n\n// Far away.\n\nvar X = 1\n";
        assert_eq!(
            doc("a.go", go, "Run()").as_deref(),
            Some("Run starts the job.")
        );
        assert_eq!(doc("a.go", go, "Bare"), None);
        assert_eq!(doc("a.go", go, "type T").as_deref(), Some("Block says so."));
        assert_eq!(doc("a.go", go, "var X"), None);
        let own = of_file("a.go", go);
        assert_eq!(own.as_deref(), Some("Package a does\ntwo things.\n\nMore."));
        assert_eq!(of_file("a.go", "//go:build linux\n\npackage a\n"), None);
        assert_eq!(of_file("a.go", "// Copyright X\npackage a\n"), None);
        // The line above begins with one comment, and another one ends on it.
        let two = "/* a */ var x = 2 /* tail\n more */\nfunc F() {}\n/* a */ var y = 2 /* b */\nfunc G() {}\n/* of src/*.go */\nfunc H() {}\n";
        assert_eq!(doc("a.go", two, "func F"), None);
        assert_eq!(doc("a.go", two, "func G"), None);
        assert_eq!(doc("a.go", two, "func H").as_deref(), Some("of src/*.go"));
    }

    // verifies: AIRA-430
    #[test]
    fn rust_comments() {
        let rust = "#![allow(dead_code)]\n//! The crate.\n//!\n//! Details.\n\n/// Runs\n/// it.\n#[derive(\n    Debug,\n    Clone,\n)]\n#[serde(default)]\npub struct Run;\n\n// Not a doc comment.\nfn quiet() {}\n\n/** Block. */\nfn block() {}\n";
        assert_eq!(doc("a.rs", rust, "struct Run").as_deref(), Some("Runs it."));
        assert_eq!(doc("a.rs", rust, "fn quiet"), None);
        assert_eq!(doc("a.rs", rust, "fn block").as_deref(), Some("Block."));
        let own = of_file("a.rs", rust);
        assert_eq!(own.as_deref(), Some("The crate.\n\nDetails."));
        assert_eq!(of_file("a.rs", "mod x {\n    //! Inner.\n}\n"), None);

        // Only whole attributes stand between a comment and its symbol.
        let inner = "/// Doc of the module tests.\n#[cfg(test)]\nmod inner {\n    #![allow(clippy::unwrap_used)]\n    fn helper_no_doc() {}\n}\n";
        assert_eq!(doc("a.rs", inner, "fn helper_no_doc"), None);
        assert_eq!(
            doc("a.rs", inner, "mod inner").as_deref(),
            Some("Doc of the module tests.")
        );
        let same_line = "trait T {\n    /// Doc of a.\n    #[must_use] fn a() -> [u8; 2];\n    fn b();\n    /// Doc of c.\n    #[x] #[y(\n        1)] // why\n    fn c();\n    #[doc = \"]\"] const D: [u8; 1] = [\n        1]\n    fn e();\n}\n";
        assert_eq!(doc("a.rs", same_line, "fn b"), None);
        assert_eq!(doc("a.rs", same_line, "fn c").as_deref(), Some("Doc of c."));
        assert_eq!(doc("a.rs", same_line, "fn e"), None);
        let text = "/// Says it.\n#[error(\n    \"no ] {name:?} // here\", c = '[',\n    r = r#\"a \"[\" b\"#, l = x::<'a>\n)]\nenum E {}\n";
        assert_eq!(doc("a.rs", text, "enum E").as_deref(), Some("Says it."));
    }

    // verifies: AIRA-430
    #[test]
    fn python_docstrings() {
        let python = "#!/usr/bin/env python3\n\"\"\"Canonical JSON.\n\nRules follow.\n\"\"\"\nimport os\n\n@cache\ndef dump(\n    x: dict[str, int],\n    y=(1, 2),\n) -> str:\n    r'''Write x\n    as text.\n\n    More.\n    '''\n\ndef one(x): return x\n\nclass Box:\n    \"One line.\"\n\n    def bare(self):\n        return 1\n\nLIMIT = 3\n";
        assert_eq!(
            doc("a.py", python, "@cache").as_deref(),
            Some("Write x as text.")
        );
        assert_eq!(
            doc("a.py", python, "def dump").as_deref(),
            Some("Write x as text.")
        );
        assert_eq!(doc("a.py", python, "def one"), None);
        assert_eq!(
            doc("a.py", python, "class Box").as_deref(),
            Some("One line.")
        );
        assert_eq!(doc("a.py", python, "def bare"), None);
        assert_eq!(doc("a.py", python, "LIMIT"), None);

        // Brackets, colons and headers in strings are text.
        let strings = "def f(sep=\"(\"):\n    return 1\n\ndef g(x):\n    \"\"\"Doc of g.\"\"\"\n\ndef h(end=\")\"):\n    \"\"\"Doc of h.\"\"\"\n\ndef i(sep='(', *, a: str = \"\\\"[\"):  # (:\n    \"\"\"Doc of i.\"\"\"\n\n@mark(\"\"\"\ndef inner():\n    'Doc of inner.'\n\"\"\")\ndef j(): # one\n    'Doc of j.'\n";
        for (at, own) in [
            ("def f", None),
            ("def g", Some("Doc of g.")),
            ("def h", Some("Doc of h.")),
            ("def i(", Some("Doc of i.")),
            ("@mark", Some("Doc of j.")),
        ] {
            assert_eq!(doc("a.py", strings, at).as_deref(), own, "{at}");
        }
        let part = "def f():\n    \"%s\" % 1\n\ndef g():\n    'Doc of g.'  # why\n";
        assert_eq!(doc("a.py", part, "def f"), None);
        assert_eq!(doc("a.py", part, "def g").as_deref(), Some("Doc of g."));
        let lines: Vec<&str> = "\n@cache\ndef f():\n    'Doc of f.'\n".lines().collect();
        assert_eq!(symbol_doc("a.py", &lines, 1), None);
        assert_eq!(symbol_doc("a.py", &lines, 2).as_deref(), Some("Doc of f."));
        // A header without an end has no doc, and does not take the next one.
        for open in ["def f(x", "def f(x)", "def f(x=\"):", "class F(A, [)"] {
            let source = format!("{open}\n    return 1\n\ndef g(x)):\n    \"Doc of g.\"\n");
            assert_eq!(doc("a.py", &source, open), None, "{open}");
        }
        let own = of_file("a.py", python);
        assert_eq!(own.as_deref(), Some("Canonical JSON.\n\nRules follow."));
    }

    // verifies: AIRA-430
    #[test]
    fn other_comments() {
        let ts = "/**\n * Reads the board.\n */\n\nimport a from 'a';\n\n/**\n * Polls it.\n * @param x the id\n */\nexport function poll(x) {}\n";
        assert_eq!(of_file("a.ts", ts).as_deref(), Some("Reads the board."));
        assert_eq!(
            doc("a.ts", ts, "function poll").as_deref(),
            Some("Polls it.")
        );
        let class = "/** The part. */\n@Component({\n  selector: ')',\n})\nclass Part {\n  /** Doc of a. */\n  @Input() a() {}\n  b() {}\n}\n// eslint-disable-next-line\nfunction c() {}\n";
        assert_eq!(
            doc("a.ts", class, "class Part").as_deref(),
            Some("The part.")
        );
        assert_eq!(doc("a.ts", class, "b()"), None);
        assert_eq!(doc("a.ts", class, "function c"), None);
        assert_eq!(of_file("a.c", "// Copyright X\n\nint x;\n"), None);
        assert_eq!(of_file("a.c", "/* Doc of x. */\nint x;\n"), None);
        assert_eq!(
            of_file("a.md", "text\n\n# Title\n").as_deref(),
            Some("Title")
        );
        assert_eq!(of_file("a.md", "Text.\n\n```sh\n# install\n```\n"), None);
        assert_eq!(of_file("a.json", "{}\n"), None);
    }
}
