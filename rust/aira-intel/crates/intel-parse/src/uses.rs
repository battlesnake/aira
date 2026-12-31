//! Every place in a file where a name stands, and what the name does there. Nothing of this is
//! in the index: a request parses the files that contain the name. covers: AIRA-433

use std::collections::HashMap;

use tree_sitter::Node;

use crate::treesitter::{clean_rust_type, extract_go_receiver_type, SupportedLanguage};
use crate::ImportAlias;

/// In the order in which a reader wants them.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum UseKind {
    Definition,
    /// `impl Name for T`, `#[derive(Name)]`, `class T(Name)`, an embedded struct.
    Implements,
    Construct,
    /// A pattern or a case.
    Match,
    Call,
    Type,
    Field,
    Value,
    Import,
    /// A parameter or a variable that only has the same name, and what refers to it.
    Local,
    /// In a comment or a string.
    Text,
}

/// A `match` or `switch` that has the name in one of its arms.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct MatchSite {
    pub line: u32,
    pub arms: usize,
    pub wildcard: Wildcard,
}

/// Whether an arm takes the values that no other arm names.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum Wildcard {
    No,
    /// The arm at this line does.
    At(u32),
    /// The name stands inside another pattern (`Some(Name::A)`), and an arm has a part that takes
    /// any value (`Some(_)`): whether it is one in the place of the name is not worked out.
    Unknown,
}

#[derive(Debug, Clone, PartialEq)]
pub struct NameUse {
    pub line: u32,
    pub kind: UseKind,
    /// The name with what stands before it (`queue::push`, `s.queue.push`), `?` for an
    /// expression. In an import it is what the import says.
    pub path: String,
    /// The type of a member that is defined here, or the type that implements the name.
    pub owner: Option<String>,
    /// The type of `self` (or the receiver), if the name is asked of that.
    pub on_self: Option<String>,
    /// The path begins at a local variable, whatever else has its name.
    pub on_variable: bool,
    pub site: Option<MatchSite>,
}

/// A list of patterns up to the node that binds them, and the fields of it that bind nothing.
const PATTERNS: [&str; 31] = [
    "array_declarator",
    "array_pattern",
    "as_pattern_target",
    "assignment_pattern",
    "captured_pattern",
    "case_pattern",
    "default_parameter",
    "dictionary_splat_pattern",
    "dotted_name",
    "expression_list",
    "field_pattern",
    "init_declarator",
    "list_pattern",
    "list_splat_pattern",
    "match_pattern",
    "mut_pattern",
    "object_assignment_pattern",
    "object_pattern",
    "or_pattern",
    "pair_pattern",
    "pattern_list",
    "pointer_declarator",
    "ref_pattern",
    "reference_pattern",
    "rest_pattern",
    "slice_pattern",
    "struct_pattern",
    "tuple_pattern",
    "tuple_struct_pattern",
    "typed_default_parameter",
    "typed_parameter",
];
const NOT_BOUND: [&str; 7] = [
    "type",
    "value",
    "right",
    "condition",
    "size",
    "key",
    "module_name",
];
/// The nodes that bind the pattern in this field. An empty field stands for any child.
const BINDERS: [(&str, &str); 31] = [
    ("arrow_function", "parameter"),
    ("as_pattern", "alias"),
    ("assignment", "left"),
    ("case_clause", ""),
    ("catch_clause", "parameter"),
    ("closure_parameters", ""),
    ("const_spec", "name"),
    ("declaration", "declarator"),
    ("for_expression", "pattern"),
    ("for_in_clause", "left"),
    ("for_in_statement", "left"),
    ("for_statement", "left"),
    ("formal_parameters", ""),
    ("lambda_parameters", ""),
    ("let_condition", "pattern"),
    ("let_declaration", "pattern"),
    ("match_arm", "pattern"),
    ("named_expression", "name"),
    ("optional_parameter", "pattern"),
    ("parameter", "pattern"),
    ("parameter_declaration", "declarator"),
    ("parameter_declaration", "name"),
    ("parameters", ""),
    ("range_clause", "left"),
    ("receive_statement", "left"),
    ("required_parameter", "pattern"),
    ("short_var_declaration", "left"),
    ("type_switch_statement", "alias"),
    ("var_spec", "name"),
    ("variable_declarator", "name"),
    ("variadic_parameter_declaration", "name"),
];
/// A name bound in one of these is known from the end of it to the end of its block.
const STATEMENTS: [&str; 7] = [
    "const_declaration",
    "declaration",
    "let_declaration",
    "lexical_declaration",
    "short_var_declaration",
    "var_declaration",
    "variable_declaration",
];
const BLOCKS: [&str; 5] = [
    "block",
    "compound_statement",
    "statement_block",
    "program",
    "source_file",
];
const FUNCTIONS: [&str; 13] = [
    "arrow_function",
    "closure_expression",
    "func_literal",
    "function_declaration",
    "function_definition",
    "function_expression",
    "function_item",
    "function_signature_item",
    "generator_function_declaration",
    "lambda",
    "method_declaration",
    "method_definition",
    "method_elem",
];
/// What else knows a name only in itself.
const SCOPES: [&str; 13] = [
    "case_clause",
    "catch_clause",
    "dictionary_comprehension",
    "for_expression",
    "for_in_statement",
    "for_statement",
    "generator_expression",
    "if_expression",
    "list_comprehension",
    "match_arm",
    "set_comprehension",
    "type_switch_statement",
    "while_expression",
];
const DEFINITIONS: [&str; 38] = [
    "abstract_class_declaration",
    "associated_type",
    "class_declaration",
    "class_definition",
    "const_item",
    "enum_assignment",
    "enum_body",
    "enum_declaration",
    "enum_item",
    "enum_variant",
    "enumerator",
    "field_declaration",
    "field_definition",
    "function_declaration",
    "function_definition",
    "function_item",
    "function_signature",
    "function_signature_item",
    "generator_function_declaration",
    "interface_declaration",
    "macro_definition",
    "method_declaration",
    "method_definition",
    "method_elem",
    "method_signature",
    "mod_item",
    "module",
    "preproc_def",
    "preproc_function_def",
    "property_signature",
    "public_field_definition",
    "static_item",
    "struct_item",
    "trait_item",
    "type_alias",
    "type_alias_declaration",
    "type_item",
    "type_spec",
];
const IMPORTS: [&str; 9] = [
    "export_clause",
    "extern_crate_declaration",
    "future_import_statement",
    "import_declaration",
    "import_from_statement",
    "import_statement",
    "package_clause",
    "preproc_include",
    "use_declaration",
];

fn is_word(c: char) -> bool {
    c.is_alphanumeric() || matches!(c, '_' | '$')
}

fn is_upper(name: &str) -> bool {
    name.starts_with(char::is_uppercase)
}

/// `T::new()` and the like make a `T`.
fn is_constructor(name: &str) -> bool {
    ["new", "from", "with", "default", "try_new", "try_from"]
        .iter()
        .any(|word| {
            let rest = name.strip_prefix(word);
            rest.is_some_and(|rest| rest.is_empty() || rest.starts_with('_'))
        })
}

fn has_field(parent: Node, field: &str, node: Node) -> bool {
    let mut cursor = parent.walk();
    let mut own = parent.children_by_field_name(field, &mut cursor);
    own.any(|child| child == node)
}

fn ancestors(node: Node) -> impl Iterator<Item = Node> {
    std::iter::successors(node.parent(), |node| node.parent())
}

fn line_of(node: Node) -> u32 {
    node.start_position().row as u32 + 1
}

fn pattern_of(arm: Node) -> Option<Node> {
    match arm.kind() {
        "match_arm" => arm.child_by_field_name("pattern"),
        "case_clause" => arm.named_child(0),
        _ => None,
    }
}

/// Whether the pattern `around` stands for the same value as its part `part`: `A | B` and
/// `x @ A`, or `A(..)` of its own name `A`. In every other one the part is of something inside.
fn takes_the_place_of(around: Node, part: Node) -> bool {
    let kind = around.kind();
    let is_path = kind.contains("identifier") || kind.starts_with("generic_");
    let is_same = matches!(
        kind,
        "as_pattern"
            | "attribute"
            | "captured_pattern"
            | "case_pattern"
            | "dotted_name"
            | "mut_pattern"
            | "or_pattern"
            | "ref_pattern"
            | "reference_pattern"
            | "union_pattern"
    );
    let is_name = kind == "class_pattern" && around.named_child(0) == Some(part);
    let mut cursor = around.walk();
    let has_comma = around
        .children(&mut cursor)
        .any(|child| child.kind() == ",");
    let is_bracket = kind == "tuple_pattern" && !has_comma;
    is_bracket || is_path || is_same || is_name || has_field(around, "type", part)
}

struct Found {
    kind: UseKind,
    path: String,
    owner: Option<String>,
    site: Option<MatchSite>,
    /// Where the name is that of a variable.
    hides: Option<(usize, usize)>,
}

impl Found {
    fn new(kind: UseKind, path: String) -> Self {
        Self {
            kind,
            path,
            owner: None,
            site: None,
            hides: None,
        }
    }
}

struct Source<'a> {
    lang: SupportedLanguage,
    text: &'a str,
    root: Node<'a>,
}

/// The uses of `name` in `text`, also under the names that the file imports it as.
pub(crate) fn find_uses(
    lang: SupportedLanguage,
    text: &str,
    root: Node,
    imports: &[ImportAlias],
    name: &str,
) -> Vec<NameUse> {
    let source = Source { lang, text, root };
    let is_named = |import: &&ImportAlias| import.target.rsplit(['.', ':']).next() == Some(name);
    let own: Vec<&ImportAlias> = imports.iter().filter(is_named).collect();
    let mut names = vec![name];
    names.extend(own.iter().map(|import| import.alias.as_str()));
    names.retain(|name| !name.is_empty() && name.chars().all(is_word));
    names.sort_unstable();
    names.dedup();

    let mut places: Vec<(usize, &str)> = Vec::new();
    for word in &names {
        places.extend(text.match_indices(word));
    }
    if lang == SupportedLanguage::Rust && is_upper(name) {
        places.extend(text.match_indices("Self"));
    }
    places.retain(|(at, word)| {
        !text[..*at].ends_with(is_word) && !text[at + word.len()..].starts_with(is_word)
    });
    places.sort_unstable();

    let ends: Vec<usize> = text.match_indices('\n').map(|(at, _)| at).collect();
    let mut uses = Vec::new();
    let mut hidden: Vec<(&str, usize, usize)> = Vec::new();
    for (at, word) in places {
        let Some(leaf) = root.descendant_for_byte_range(at, at + word.len()) else {
            continue;
        };
        let is_self = word == "Self";
        // `Self` is the name in the blocks of its type.
        if is_self && source.type_around(leaf).as_deref() != Some(name) {
            continue;
        }
        // A comment or a string can begin on another line.
        let line = ends.partition_point(|end| *end < at) as u32 + 1;
        let mut found = source.classify(leaf, at, at + word.len());
        if is_self {
            if matches!(found.kind, UseKind::Type | UseKind::Text | UseKind::Call) {
                continue;
            }
            found.path = name.to_string();
        }
        if let Some((from, to)) = found.hides {
            hidden.push((word, from, to));
        }
        let head = found.path.rsplit_once(['.', ':']).map(|(head, _)| head);
        let on_self = head
            // `self::name` is a path to a module.
            .map(|head| {
                head.strip_suffix(':')
                    .filter(|h| *h != "self")
                    .unwrap_or(head)
            })
            .filter(|head| source.is_receiver(leaf, head))
            .and_then(|_| source.type_around(leaf));
        let imported = own.iter().filter(|_| found.kind == UseKind::Import);
        let imported = imported.min_by_key(|import| import.line.abs_diff(line));
        uses.push((
            at,
            word,
            NameUse {
                line,
                kind: found.kind,
                path: imported.map_or(found.path, |import| import.target.clone()),
                owner: found.owner,
                on_self,
                on_variable: false,
                site: found.site,
            },
        ));
    }
    for (at, word, name_use) in &mut uses {
        let is_bare = name_use.path == *word
            && matches!(
                name_use.kind,
                UseKind::Call | UseKind::Construct | UseKind::Value
            );
        let is_hidden =
            |(own, from, to): &(&str, usize, usize)| own == word && (*from..*to).contains(at);
        if is_bare && hidden.iter().any(is_hidden) {
            name_use.kind = UseKind::Local;
        }
    }
    let mut variables: HashMap<String, Vec<(usize, usize)>> = HashMap::new();
    for (at, _, name_use) in &mut uses {
        let head = match name_use.path.split_once('.') {
            Some((head, _)) if name_use.kind != UseKind::Import && !head.is_empty() => head,
            _ => continue,
        };
        let known = variables.entry(head.to_string());
        let known = known.or_insert_with(|| source.variables(root, head));
        name_use.on_variable = known.iter().any(|(from, to)| (*from..*to).contains(at));
    }
    uses.into_iter().map(|(_, _, name_use)| name_use).collect()
}

impl Source<'_> {
    fn text(&self, node: Node) -> &str {
        &self.text[node.byte_range()]
    }

    /// The word that ends at `end` and what it is asked of, `?` for an expression.
    fn path_to(&self, start: usize, end: usize) -> String {
        let separators: &[&str] = match self.lang {
            SupportedLanguage::Rust => &["::", "."],
            SupportedLanguage::C => &["->", "."],
            SupportedLanguage::Python | SupportedLanguage::Go => &["."],
            _ => &["?.", "!.", "."],
        };
        let mut path = self.text[start..end].to_string();
        let mut at = start;
        loop {
            let before = self.text[..at].trim_end();
            let ends = |separator: &&&str| before.ends_with(**separator);
            let Some(separator) = separators.iter().find(ends) else {
                return path;
            };
            let head = before[..before.len() - separator.len()].trim_end();
            // The line above can be a comment that ends in a dot.
            let is_comment = |node: Node| node.kind().contains("comment");
            let dot = before.len() - 1;
            let dot = self.root.descendant_for_byte_range(dot, dot + 1);
            if before.len() < at && dot.is_some_and(is_comment) {
                return path;
            }
            // `..` is a range or a spread.
            if *separator == "." && head.ends_with('.') {
                return path;
            }
            let joint = if *separator == "::" { "::" } else { "." };
            let is_word_byte = |c: &char| is_word(*c);
            let word = head.chars().rev().take_while(is_word_byte);
            let word: usize = word.map(char::len_utf8).sum();
            if word == 0 {
                let is_relative = self.lang == SupportedLanguage::Python
                    && (head.ends_with("from") || head.is_empty());
                return if is_relative {
                    path
                } else {
                    format!("?{joint}{path}")
                };
            }
            at = head.len() - word;
            path = format!("{}{joint}{path}", &head[at..]);
        }
    }

    /// What follows the word that ends at `end`, without the arguments of a generic.
    fn after(&self, end: usize) -> &str {
        let rest = self.text[end..].trim_start();
        let Some(generic) = rest.strip_prefix("::<") else {
            return rest;
        };
        let mut depth = 1;
        let close = generic.find(|c| {
            depth += i32::from(c == '<') - i32::from(c == '>');
            depth == 0
        });
        close.map_or(rest, |close| generic[close + 1..].trim_start())
    }

    /// `T::member`: what a use of `T` in front of a member is.
    fn owner_use(&self, end: usize) -> Option<UseKind> {
        let rest = self.after(end);
        let separators: &[&str] = match self.lang {
            SupportedLanguage::Rust => &["::"],
            SupportedLanguage::C => return None,
            _ => &["?.", "."],
        };
        let member = separators.iter().find_map(|s| rest.strip_prefix(s))?;
        let member = member.trim_start();
        let len = member.find(|c| !is_word(c)).unwrap_or(member.len());
        let (word, end) = (&member[..len], self.text.len() - member.len() + len);
        if word.is_empty() {
            return None;
        }
        let is_rust = self.lang == SupportedLanguage::Rust;
        let is_called = self.after(end).starts_with('(');
        let is_variant = is_upper(word) && word.contains(char::is_lowercase);
        Some(match (is_called, is_rust && is_variant) {
            (_, true) => UseKind::Construct,
            (true, _) if is_rust && is_constructor(word) => UseKind::Construct,
            (true, _) => UseKind::Call,
            _ => UseKind::Value,
        })
    }

    fn classify(&self, leaf: Node, start: usize, end: usize) -> Found {
        let path = self.path_to(start, end);
        let is_whole = leaf.start_byte() == start && leaf.end_byte() == end;
        let kind = leaf.kind();
        if kind == "preproc_arg" || (is_whole && ancestors(leaf).any(|a| a.kind() == "token_tree"))
        {
            return self.in_tokens(leaf, start, end, path);
        }
        if !is_whole || !(kind.contains("identifier") || kind == "self") {
            // `def f(x: "Name")` is a type too.
            let mut around = ancestors(leaf).take_while(|a| !a.kind().ends_with("statement"));
            let is_type = self.lang == SupportedLanguage::Python
                && kind == "string_content"
                && around.any(|a| a.kind() == "type");
            let kind = if is_type {
                UseKind::Type
            } else {
                UseKind::Text
            };
            return Found::new(kind, path);
        }
        if ancestors(leaf).any(|a| IMPORTS.contains(&a.kind())) {
            return Found::new(UseKind::Import, path);
        }
        if let Some(found) = self.definition(leaf, &path) {
            return found;
        }
        if let Some(path) = self.member_of_literal(leaf) {
            let mut found = Found::new(UseKind::Field, path);
            // `let T { name } = t` also names a variable.
            if kind.starts_with("shorthand") {
                found.hides = self.bound_in(leaf).and_then(|(_, range)| range);
            }
            return found;
        }

        // All of the path that ends in the name, with the arguments of a generic.
        let mut outer = leaf;
        while let Some(parent) = outer.parent() {
            let is_path = matches!(
                parent.kind(),
                "scoped_identifier"
                    | "scoped_type_identifier"
                    | "field_expression"
                    | "member_expression"
                    | "nested_identifier"
                    | "nested_type_identifier"
                    | "selector_expression"
                    | "qualified_type"
                    | "dotted_name"
            ) || (parent.kind() == "attribute"
                && self.lang == SupportedLanguage::Python);
            let is_generic = parent.kind().starts_with("generic_")
                || parent.kind() == "type_instantiation_expression";
            if (is_path && parent.end_byte() == outer.end_byte())
                || (is_generic && parent.start_byte() == outer.start_byte())
            {
                outer = parent;
            } else {
                break;
            }
        }
        if let Some(site) = self.pattern(outer) {
            let mut found = Found::new(UseKind::Match, path);
            found.site = site;
            return found;
        }
        let Some(parent) = outer.parent() else {
            return Found::new(UseKind::Value, path);
        };
        if let Some(owner) = self.implementor(parent, outer) {
            let mut found = Found::new(UseKind::Implements, path);
            found.owner = Some(owner);
            return found;
        }
        let name = &self.text[start..end];
        let kind = match parent.kind() {
            "struct_expression" if has_field(parent, "name", outer) => UseKind::Construct,
            "new_expression" if has_field(parent, "constructor", outer) => UseKind::Construct,
            "jsx_opening_element" | "jsx_self_closing_element" => UseKind::Construct,
            "call" | "call_expression" if has_field(parent, "function", outer) => {
                // In Go and C this is a conversion or a function.
                let makes = matches!(
                    self.lang,
                    SupportedLanguage::Rust | SupportedLanguage::Python
                );
                match makes && is_upper(name) && name.contains(char::is_lowercase) {
                    true => UseKind::Construct,
                    false => UseKind::Call,
                }
            }
            "type_conversion_expression" => UseKind::Construct,
            "decorator" => UseKind::Call,
            "macro_invocation" => UseKind::Call,
            _ if self.is_go_literal_of(outer) => UseKind::Construct,
            _ => match self.owner_use(end) {
                Some(kind) => kind,
                None if self.is_type(leaf) => UseKind::Type,
                None if outer.kind().ends_with("_expression")
                    || outer.kind() == "attribute"
                    || leaf.kind() == "field_identifier" =>
                {
                    UseKind::Field
                }
                None => UseKind::Value,
            },
        };
        Found::new(kind, path)
    }

    /// In the arguments of a macro there are only words and brackets.
    fn in_tokens(&self, leaf: Node, start: usize, end: usize, path: String) -> Found {
        let name = &self.text[start..end];
        let around = |kind: &str| ancestors(leaf).find(|a| a.kind() == kind);
        if let Some(attribute) = around("attribute_item") {
            let is_derive = self.text(attribute).contains("derive(");
            let item = std::iter::successors(attribute.next_named_sibling(), |next| {
                next.next_named_sibling()
            })
            .find_map(|item| item.child_by_field_name("name"));
            if let Some(item) = item.filter(|_| is_derive) {
                let mut found = Found::new(UseKind::Implements, path);
                found.owner = Some(self.text(item).to_string());
                return found;
            }
        }
        let mut trees = ancestors(leaf).filter(|a| a.kind() == "token_tree");
        let is_pattern = trees.any(|tree| {
            let before = self.text[..tree.start_byte()].trim_end();
            before.ends_with("matches!") && self.text[tree.start_byte()..start].contains(',')
        });
        let next = self.after(end);
        let kind = if is_pattern {
            UseKind::Match
        } else if next.starts_with('(') {
            match is_upper(name) && name.contains(char::is_lowercase) {
                true => UseKind::Construct,
                false => UseKind::Call,
            }
        } else if next.starts_with("!(") || next.starts_with("![") {
            UseKind::Call
        } else if next.starts_with('{') && is_upper(name) {
            UseKind::Construct
        } else if let Some(kind) = self.owner_use(end) {
            kind
        } else if path.contains('.') {
            UseKind::Field
        } else {
            UseKind::Value
        };
        Found::new(kind, path)
    }

    /// The definition of the name, or of a variable that only has the same name.
    fn definition(&self, leaf: Node, path: &str) -> Option<Found> {
        let parent = leaf.parent()?;
        let kind = parent.kind();
        let is_named = has_field(parent, "name", leaf) || has_field(parent, "property", leaf);
        let is_definition = (is_named && DEFINITIONS.contains(&kind))
            // `struct name x;` only uses it.
            || (kind.ends_with("_specifier") && parent.child_by_field_name("body").is_some())
            || (kind == "type_definition" && has_field(parent, "declarator", leaf))
            || self.is_c_function(leaf)
            || (leaf.kind() == "field_identifier" && self.is_c_member(leaf));
        let define = || {
            let mut found = Found::new(UseKind::Definition, path.to_string());
            found.owner = self.owner_of(leaf);
            Some(found)
        };
        if is_definition {
            return define();
        }
        if is_named && matches!(kind, "type_parameter" | "const_parameter") {
            let item =
                ancestors(leaf).find(|a| a.child_by_field_name("type_parameters").is_some())?;
            let mut found = Found::new(UseKind::Local, path.to_string());
            found.hides = Some((item.start_byte(), item.end_byte()));
            return Some(found);
        }
        if leaf.kind().starts_with("shorthand_field") {
            return None;
        }
        let (binder, range) = self.bound_in(leaf)?;
        // An upper case name in a Rust pattern is a constant or a variant.
        let is_constant = self.lang == SupportedLanguage::Rust && is_upper(self.text(leaf));
        if is_constant || (binder.kind() == "case_clause" && is_upper(self.text(leaf))) {
            return None;
        }
        let Some(range) = range else {
            return define();
        };
        let mut found = Found::new(UseKind::Local, path.to_string());
        found.hides = Some(range);
        Some(found)
    }

    /// The node that binds a variable called like this, and where that is known; `None` if
    /// everywhere, so that it is not a local variable.
    fn bound_in<'t>(&self, leaf: Node<'t>) -> Option<(Node<'t>, Option<(usize, usize)>)> {
        let mut top = leaf;
        let binder = loop {
            let parent = top.parent()?;
            if NOT_BOUND.iter().any(|field| has_field(parent, field, top)) {
                return None;
            }
            // `a.b` is not bound, and `T` of `case T(a)` is the class.
            if top.kind() == "dotted_name"
                && (top.named_child_count() > 1 || parent.kind() == "class_pattern")
            {
                return None;
            }
            let is_binder = |(kind, field): &(&str, &str)| {
                parent.kind() == *kind && (field.is_empty() || has_field(parent, field, top))
            };
            if BINDERS.iter().any(is_binder) {
                break parent;
            }
            if !PATTERNS.contains(&parent.kind()) && parent.kind() != "class_pattern" {
                return None;
            }
            top = parent;
        };
        let is_scope = |a: &Node| {
            FUNCTIONS.contains(&a.kind())
                || SCOPES.contains(&a.kind())
                || a.kind() == "class_definition"
        };
        if self.lang == SupportedLanguage::Python && binder.kind() != "for_in_clause" {
            let around = ancestors(binder).find(|a| {
                matches!(
                    a.kind(),
                    "function_definition" | "lambda" | "class_definition"
                )
            });
            let local = around.filter(|a| a.kind() != "class_definition");
            return Some((binder, local.map(|a| (a.start_byte(), a.end_byte()))));
        }
        let itself = std::iter::once(binder).chain(ancestors(binder));
        let statement = itself
            .take_while(|a| !is_scope(a))
            .find(|a| STATEMENTS.contains(&a.kind()));
        let Some(statement) = statement else {
            let around = std::iter::once(binder)
                .chain(ancestors(binder))
                .find(is_scope);
            return Some((binder, around.map(|a| (a.start_byte(), a.end_byte()))));
        };
        let is_local = ancestors(statement).any(|a| FUNCTIONS.contains(&a.kind()));
        let block = ancestors(statement).find(|a| BLOCKS.contains(&a.kind()) || is_scope(a));
        let block = block.filter(|_| is_local);
        Some((
            binder,
            block.map(|block| (statement.end_byte(), block.end_byte())),
        ))
    }

    /// Where `name` is a local variable.
    fn variables(&self, root: Node, name: &str) -> Vec<(usize, usize)> {
        let is_whole = |at: usize| {
            !self.text[..at].ends_with(is_word)
                && !self.text[at + name.len()..].starts_with(is_word)
        };
        let places = self
            .text
            .match_indices(name)
            .filter(|(at, _)| is_whole(*at));
        let bound = places.filter_map(|(at, _)| {
            let leaf = root.descendant_for_byte_range(at, at + name.len())?;
            let is_name = leaf.kind().contains("identifier") && self.text(leaf) == name;
            is_name.then(|| self.bound_in(leaf))??.1
        });
        bound.collect()
    }

    /// `int name(void)`, as a prototype too.
    fn is_c_function(&self, leaf: Node) -> bool {
        self.lang == SupportedLanguage::C
            && leaf.parent().is_some_and(|parent| {
                parent.kind() == "function_declarator" && has_field(parent, "declarator", leaf)
            })
    }

    fn is_c_member(&self, leaf: Node) -> bool {
        self.lang == SupportedLanguage::C
            && ancestors(leaf)
                .find(|a| !a.kind().ends_with("declarator"))
                .is_some_and(|a| a.kind() == "field_declaration")
    }

    /// The type that the member defined at `leaf` belongs to.
    fn owner_of(&self, leaf: Node) -> Option<String> {
        let own = leaf.parent()?;
        if own.kind() == "method_declaration" {
            return self.type_around(leaf);
        }
        // A function in a function is no member.
        let mut around = ancestors(own).take_while(|a| !FUNCTIONS.contains(&a.kind()));
        around.find_map(|a| self.type_of(a))
    }

    /// The type that a node defines or implements.
    fn type_of(&self, node: Node) -> Option<String> {
        let name = match node.kind() {
            "impl_item" => {
                return Some(clean_rust_type(
                    self.text(node.child_by_field_name("type")?),
                ))
            }
            "abstract_class_declaration"
            | "class_declaration"
            | "class_definition"
            | "enum_declaration"
            | "enum_item"
            | "enum_specifier"
            | "interface_declaration"
            | "struct_item"
            | "struct_specifier"
            | "trait_item"
            | "type_spec"
            | "union_item"
            | "union_specifier" => node.child_by_field_name("name")?,
            "type_definition" => node.child_by_field_name("declarator")?,
            _ => return None,
        };
        Some(self.text(name).to_string())
    }

    /// The type of the block of methods that a node is in.
    fn type_around(&self, node: Node) -> Option<String> {
        ancestors(node).find_map(|a| match a.kind() {
            "method_declaration" => {
                extract_go_receiver_type(self.text(a.child_by_field_name("receiver")?))
            }
            _ => self.type_of(a),
        })
    }

    fn is_receiver(&self, leaf: Node, head: &str) -> bool {
        if self.lang != SupportedLanguage::Go {
            // An object or a function in a method has its own `this`.
            let own = |a: &Node| {
                matches!(
                    a.kind(),
                    "object" | "function_expression" | "function_declaration"
                )
            };
            let mut inside = ancestors(leaf).take_while(|a| self.type_of(*a).is_none());
            return matches!(head, "self" | "Self" | "cls")
                || (head == "this" && !inside.any(|a| own(&a)));
        }
        let method = ancestors(leaf).find(|a| a.kind() == "method_declaration");
        let receiver = method.and_then(|method| method.child_by_field_name("receiver"));
        let text = receiver.map_or("", |receiver| self.text(receiver));
        text.trim_start_matches('(').split_whitespace().next() == Some(head)
    }

    /// `T { name: 1 }` and `T(name=1)`: the name as a member of `T`.
    fn member_of_literal(&self, leaf: Node) -> Option<String> {
        let parent = leaf.parent()?;
        let around = |kind: &str, field: &str| {
            let literal = ancestors(leaf).find(|a| a.kind() == kind)?;
            literal.child_by_field_name(field)
        };
        let owner = match parent.kind() {
            "field_initializer" if has_field(parent, "field", leaf) => {
                around("struct_expression", "name")
            }
            "shorthand_field_initializer" => around("struct_expression", "name"),
            "field_pattern" if has_field(parent, "name", leaf) => around("struct_pattern", "type"),
            "keyword_argument" if has_field(parent, "name", leaf) => around("call", "function"),
            "keyword_pattern" if parent.named_child(0) == Some(leaf) => ancestors(leaf)
                .find(|a| a.kind() == "class_pattern")?
                .named_child(0),
            "literal_element" => {
                let element = parent.parent()?;
                if element.kind() != "keyed_element" || !has_field(element, "key", parent) {
                    return None;
                }
                let literal = element.parent()?.parent()?;
                let own = literal.child_by_field_name("type");
                let own = own.filter(|_| literal.kind() == "composite_literal");
                if own.is_some_and(|own| own.kind() == "map_type") {
                    return None;
                }
                own.filter(|own| !own.kind().ends_with("_type") || own.kind() == "qualified_type")
            }
            "field_designator" | "initializer_pair" | "jsx_attribute" => None,
            "pair" if has_field(parent, "key", leaf) => None,
            _ => return None,
        };
        let owner = owner.map_or("?", |owner| self.text(owner));
        let owner = owner
            .split('<')
            .next()
            .unwrap_or(owner)
            .trim_end_matches(':');
        let is_path = owner == "?" || owner.chars().all(|c| is_word(c) || matches!(c, '.' | ':'));
        let own = self.type_around(leaf).filter(|_| owner == "Self");
        let owner = match &own {
            Some(own) => own,
            None if is_path => owner,
            None => "?",
        };
        let joint = match self.lang {
            SupportedLanguage::Rust => "::",
            _ => ".",
        };
        Some(format!("{owner}{joint}{}", self.text(leaf)))
    }

    /// Whether `node` is in a pattern or a case, and of which `match`.
    fn pattern(&self, node: Node) -> Option<Option<MatchSite>> {
        let mut child = node;
        let mut is_nested = false;
        for around in ancestors(node) {
            match around.kind() {
                "match_pattern" if !has_field(around, "condition", child) => {
                    return Some(self.site(around.parent()?, "match_arm", is_nested));
                }
                "case_pattern" if around.parent()?.kind() == "case_clause" => {
                    return Some(self.site(around.parent()?, "case_clause", is_nested));
                }
                "let_condition" | "let_declaration" if has_field(around, "pattern", child) => {
                    return Some(None);
                }
                "expression_case" if has_field(around, "value", child) => {
                    return Some(self.site(around, "_case", false));
                }
                "type_case" if has_field(around, "type", child) => {
                    return Some(self.site(around, "_case", false));
                }
                "switch_case" if has_field(around, "value", child) => {
                    return Some(self.site(around, "switch_", false));
                }
                "case_statement" if has_field(around, "value", child) => {
                    return Some(self.site(around, "case_statement", false));
                }
                "match_pattern" => return None,
                kind if kind.contains("block")
                    || kind.ends_with("statement")
                    || FUNCTIONS.contains(&kind) =>
                {
                    return None;
                }
                _ => is_nested |= !takes_the_place_of(around, child),
            }
            child = around;
        }
        None
    }

    fn site(&self, arm: Node, arms: &str, is_nested: bool) -> Option<MatchSite> {
        let list = arm.parent()?;
        let mut cursor = list.walk();
        let all: Vec<Node> = list
            .named_children(&mut cursor)
            .filter(|child| child.kind().contains(arms))
            .collect();
        let site = match list.kind() {
            kind if kind.ends_with("_statement") && kind != "compound_statement" => list,
            _ => list.parent()?,
        };
        let wildcard = match all.iter().find(|arm| self.takes_all(**arm)) {
            Some(arm) => Wildcard::At(line_of(*arm)),
            None if is_nested && all.iter().any(|arm| self.has_open_part(*arm)) => {
                Wildcard::Unknown
            }
            None => Wildcard::No,
        };
        Some(MatchSite {
            line: line_of(site),
            arms: all.len(),
            wildcard,
        })
    }

    fn takes_all(&self, arm: Node) -> bool {
        match arm.kind() {
            "default_case" | "switch_default" => true,
            "case_statement" => arm.child_by_field_name("value").is_none(),
            "case_clause" if arm.child_by_field_name("guard").is_some() => false,
            _ => pattern_of(arm).is_some_and(|pattern| self.is_open(pattern)),
        }
    }

    /// Whether something in the pattern can be `_`, `..` or a variable. A field or a guard counts
    /// too, for only the answer "no" is used as proof.
    fn has_open_part(&self, arm: Node) -> bool {
        let text = pattern_of(arm).map_or("", |pattern| self.text(pattern));
        let is_low = |word: &str| word.starts_with(|c: char| c.is_lowercase() || c == '_');
        text.contains("..") || text.split(|c| !is_word(c)).any(is_low)
    }

    /// Whether a pattern fits every value.
    fn is_open(&self, pattern: Node) -> bool {
        let text = self.text(pattern).trim();
        let is_variable = text.starts_with(|c: char| c.is_lowercase() || c == '_')
            && text.chars().all(is_word)
            && !matches!(text, "true" | "false");
        if is_variable || text == ".." {
            return true;
        }
        let mut cursor = pattern.walk();
        let parts = pattern.children(&mut cursor);
        let parts = parts.filter(|part| !matches!(part.kind(), "|" | "@" | "," | "(" | ")"));
        let parts: Vec<Node> = parts.collect();
        match pattern.kind() {
            "or_pattern" | "union_pattern" => parts.iter().any(|part| self.is_open(*part)),
            "captured_pattern" | "reference_pattern" | "ref_pattern" | "mut_pattern" => {
                parts.last().is_some_and(|part| self.is_open(*part))
            }
            "tuple_pattern" => parts.iter().all(|part| self.is_open(*part)),
            // With a guard there are more parts.
            "match_pattern" | "case_pattern" => parts.len() == 1 && self.is_open(parts[0]),
            _ => false,
        }
    }

    /// The type that implements or extends `outer` by `parent`.
    fn implementor(&self, parent: Node, outer: Node) -> Option<String> {
        let is_base = match parent.kind() {
            "impl_item" => has_field(parent, "trait", outer),
            "argument_list" => parent.parent()?.kind() == "class_definition",
            "class_heritage" | "extends_clause" | "implements_clause" | "extends_type_clause" => {
                true
            }
            "field_declaration" => {
                self.lang == SupportedLanguage::Go && parent.child_by_field_name("name").is_none()
            }
            "type_elem" => true,
            _ => false,
        };
        if !is_base {
            return None;
        }
        std::iter::once(parent)
            .chain(ancestors(parent))
            .find_map(|a| self.type_of(a))
    }

    /// `T{}`, `&T{}`, `[]T{}` and `map[K]T{}`.
    fn is_go_literal_of(&self, outer: Node) -> bool {
        let mut child = outer;
        for around in ancestors(outer).take(4) {
            match around.kind() {
                "composite_literal" => return has_field(around, "type", child),
                "slice_type" | "array_type" | "implicit_length_array_type" | "map_type" => {
                    child = around;
                }
                _ => return false,
            }
        }
        false
    }

    fn is_type(&self, leaf: Node) -> bool {
        leaf.kind() == "type_identifier"
            || ancestors(leaf)
                .take_while(|a| !a.kind().ends_with("statement") && a.kind() != "call")
                .any(|a| matches!(a.kind(), "type" | "type_annotation"))
    }
}
