//! Every place in a file where a name stands, and what the name does there. Nothing of this is
//! in the index: a request parses the files that contain the name. covers: AIRA-433

use std::cell::RefCell;
use std::collections::HashMap;
use std::rc::Rc;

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
    /// Not established: an arm has a part that takes any value (`Some(_)`), or a form that is
    /// not known here.
    Unknown,
}

/// What stands behind a name in Rust, where a function, a macro and a module can share one.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Behind {
    /// `name!`: it is a macro.
    Bang,
    /// `name::`: it is a module or a type.
    Member,
    Other,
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
    /// The text does not say what the path begins with: a local variable, or a place in the
    /// syntax that is not known here.
    pub is_unclear: bool,
    pub behind: Behind,
    /// `T { name: 1 }` and `T(name=1)`: it is a field or a parameter, and never a method.
    pub is_key: bool,
    pub site: Option<MatchSite>,
}

/// What a form of a pattern, or of the value of a case, says about the values that it takes.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Form {
    /// `_` and `..`.
    Any,
    /// A literal, a path, or a type that is no interface.
    One,
    /// In Rust a variable, or by its upper case letter a constant.
    Name,
    /// In Python a variable, if it has no dot.
    Dotted,
    /// In Go a type that can be an interface, or `nil`.
    TypeName,
    /// What the first, or the last, of its parts takes.
    First,
    Last,
    /// What one of its parts takes.
    Either,
    /// What its parts take together.
    Tuple,
    /// The same, but not all values if they do: a list has a length, and a variant has others.
    Each,
    /// `Each`, after the type.
    OfType,
    /// Every other form. It says nothing.
    Unlisted,
}

fn form_of(lang: SupportedLanguage, kind: &str) -> Form {
    match (lang, kind) {
        (SupportedLanguage::Rust, _) => match kind {
            "_" | "remaining_field_pattern" => Form::Any,
            "identifier" => Form::Name,
            "scoped_identifier" | "boolean_literal" | "char_literal" | "float_literal"
            | "integer_literal" | "negative_literal" | "raw_string_literal" | "string_literal" => {
                Form::One
            }
            "captured_pattern" | "field_pattern" | "mut_pattern" | "ref_pattern"
            | "reference_pattern" => Form::Last,
            "or_pattern" => Form::Either,
            "tuple_pattern" => Form::Tuple,
            "slice_pattern" => Form::Each,
            "struct_pattern" | "tuple_struct_pattern" => Form::OfType,
            _ => Form::Unlisted,
        },
        (SupportedLanguage::Python, _) => match kind {
            "_" => Form::Any,
            "dotted_name" => Form::Dotted,
            "complex_pattern"
            | "concatenated_string"
            | "false"
            | "float"
            | "integer"
            | "none"
            | "string"
            | "true" => Form::One,
            "as_pattern" => Form::First,
            "case_pattern" => Form::Last,
            "union_pattern" => Form::Either,
            "list_pattern" | "tuple_pattern" => Form::Each,
            _ => Form::Unlisted,
        },
        (SupportedLanguage::Go, _) => match kind {
            "identifier"
            | "selector_expression"
            | "float_literal"
            | "imaginary_literal"
            | "int_literal"
            | "interpreted_string_literal"
            | "nil"
            | "raw_string_literal"
            | "rune_literal"
            | "array_type"
            | "channel_type"
            | "function_type"
            | "map_type"
            | "pointer_type"
            | "slice_type"
            | "struct_type" => Form::One,
            "type_identifier" => Form::TypeName,
            _ => Form::Unlisted,
        },
        (SupportedLanguage::C, "identifier" | "char_literal" | "number_literal") => Form::One,
        (SupportedLanguage::C, _) => Form::Unlisted,
        (_, "identifier" | "member_expression" | "null" | "number" | "string" | "undefined") => {
            Form::One
        }
        _ => Form::Unlisted,
    }
}

/// The values that an arm takes.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Takes {
    All,
    /// Only those that it names.
    Named,
    Unknown,
}

/// The nodes between a name and the node that binds it, and the fields in which none is bound.
const PATTERNS: [&str; 38] = [
    "array_declarator",
    "array_pattern",
    "as_pattern",
    "as_pattern_target",
    "assignment_pattern",
    "attributed_declarator",
    "captured_pattern",
    "case_pattern",
    "class_pattern",
    "default_parameter",
    "dict_pattern",
    "dictionary_splat_pattern",
    "dotted_name",
    "expression_list",
    "field_pattern",
    "function_declarator",
    "init_declarator",
    "keyword_pattern",
    "list_pattern",
    "list_splat_pattern",
    "match_pattern",
    "mut_pattern",
    "object_assignment_pattern",
    "object_pattern",
    "or_pattern",
    "pair_pattern",
    "parenthesized_declarator",
    "pattern_list",
    "pointer_declarator",
    "ref_pattern",
    "reference_pattern",
    "rest_pattern",
    "slice_pattern",
    "splat_pattern",
    "struct_pattern",
    "tuple_pattern",
    "tuple_struct_pattern",
    "union_pattern",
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
const BINDERS: [(&str, &str); 43] = [
    ("arrow_function", "parameter"),
    ("as_pattern", "alias"),
    ("assignment", "left"),
    ("augmented_assignment", "left"),
    ("case_clause", ""),
    ("catch_clause", "parameter"),
    ("class", "name"),
    ("closure_parameters", ""),
    ("const_spec", "name"),
    ("declaration", "declarator"),
    ("for_expression", "pattern"),
    ("for_in_clause", "left"),
    ("for_in_statement", "left"),
    ("for_statement", "left"),
    ("formal_parameters", ""),
    ("function_expression", "name"),
    ("generator_function", "name"),
    ("index_signature", "name"),
    ("lambda_parameters", ""),
    ("let_condition", "pattern"),
    ("let_declaration", "pattern"),
    ("match_arm", "pattern"),
    ("named_expression", "name"),
    ("optional_parameter", "name"),
    ("optional_parameter", "pattern"),
    ("parameter", "pattern"),
    ("parameter_declaration", "declarator"),
    ("parameter_declaration", "name"),
    ("parameter_list", ""),
    ("parameters", ""),
    ("preproc_params", ""),
    ("range_clause", "left"),
    ("receive_statement", "left"),
    ("required_parameter", "name"),
    ("required_parameter", "pattern"),
    ("short_var_declaration", "left"),
    ("type_switch_statement", "alias"),
    ("typed_default_parameter", "name"),
    ("typed_parameter", ""),
    ("var_spec", "name"),
    ("variable_declarator", "name"),
    ("variadic_parameter", "pattern"),
    ("variadic_parameter_declaration", "name"),
];
const PARAMETERS: [&str; 6] = [
    "closure_parameters",
    "formal_parameters",
    "lambda_parameters",
    "parameter_list",
    "parameters",
    "preproc_params",
];
/// A name that a statement binds is known up to the end of the nearest of these.
const BLOCKS: [&str; 16] = [
    "block",
    "communication_case",
    "compound_statement",
    "default_case",
    "expression_case",
    "expression_switch_statement",
    "for_in_statement",
    "for_statement",
    "if_statement",
    "program",
    "source_file",
    "statement_block",
    "switch_body",
    "translation_unit",
    "type_case",
    "type_switch_statement",
];
const FUNCTIONS: [&str; 14] = [
    "arrow_function",
    "closure_expression",
    "func_literal",
    "function_declaration",
    "function_definition",
    "function_expression",
    "function_item",
    "function_signature_item",
    "generator_function",
    "generator_function_declaration",
    "lambda",
    "method_declaration",
    "method_definition",
    "method_elem",
];
/// In Rust these do not know the variables around them.
const ITEMS: [&str; 4] = ["const_item", "function_item", "mod_item", "static_item"];
/// The nodes in which a name that nothing binds is a use of what it names.
const REFERENCES: [&str; 276] = [
    "abstract_array_declarator",
    "abstract_type",
    "adding_type_annotation",
    "alignas_qualifier",
    "alignof_expression",
    "argument_list",
    "arguments",
    "array",
    "array_declarator",
    "array_expression",
    "array_type",
    "arrow_function",
    "as_expression",
    "as_pattern",
    "assert_statement",
    "asserts",
    "asserts_annotation",
    "assignment",
    "assignment_expression",
    "assignment_pattern",
    "assignment_statement",
    "associated_type",
    "augmented_assignment",
    "augmented_assignment_expression",
    "await",
    "await_expression",
    "base_field_initializer",
    "binary_expression",
    "binary_operator",
    "bitfield_clause",
    "block",
    "boolean_operator",
    "bounded_type",
    "bracketed_type",
    "break_expression",
    "break_statement",
    "call",
    "call_expression",
    "case_statement",
    "cast_expression",
    "channel_type",
    "closure_expression",
    "comma_expression",
    "comparison_operator",
    "composite_literal",
    "compound_assignment_expr",
    "compound_literal_expression",
    "computed_property_name",
    "concatenated_string",
    "conditional_expression",
    "conditional_type",
    "const_item",
    "const_parameter",
    "const_spec",
    "constrained_type",
    "constraint",
    "constructor_type",
    "continue_expression",
    "continue_statement",
    "dec_statement",
    "declaration",
    "declaration_list",
    "decorator",
    "default_parameter",
    "default_type",
    "defer_statement",
    "delete_statement",
    "dictionary_comprehension",
    "dictionary_splat",
    "do_statement",
    "dynamic_type",
    "elif_clause",
    "enum_assignment",
    "enum_specifier",
    "enum_variant",
    "enumerator",
    "except_clause",
    "except_group_clause",
    "exec_statement",
    "export_statement",
    "expression_list",
    "expression_statement",
    "expression_switch_statement",
    "extension_expression",
    "field_declaration",
    "field_definition",
    "field_expression",
    "field_initializer",
    "flow_maybe_type",
    "for_clause",
    "for_expression",
    "for_in_clause",
    "for_in_statement",
    "for_statement",
    "format_expression",
    "func_literal",
    "function_declaration",
    "function_definition",
    "function_expression",
    "function_item",
    "function_signature_item",
    "function_type",
    "future_import_statement",
    "generator_expression",
    "generic_expression",
    "generic_function",
    "generic_type",
    "generic_type_with_turbofish",
    "global_statement",
    "gnu_asm_expression",
    "go_statement",
    "goto_statement",
    "higher_ranked_trait_bound",
    "if_clause",
    "if_expression",
    "if_statement",
    "impl_item",
    "implicit_length_array_type",
    "import_from_statement",
    "inc_statement",
    "index_expression",
    "index_signature",
    "index_type_query",
    "infer_type",
    "init_declarator",
    "initializer_list",
    "initializer_pair",
    "instantiation_expression",
    "interface_type",
    "interpolation",
    "intersection_type",
    "jsx_closing_element",
    "jsx_expression",
    "jsx_namespace_name",
    "jsx_opening_element",
    "jsx_self_closing_element",
    "keyword_argument",
    "labeled_statement",
    "lambda",
    "let_chain",
    "let_condition",
    "let_declaration",
    "list",
    "list_comprehension",
    "list_splat",
    "literal_element",
    "literal_type",
    "lookup_type",
    "loop_expression",
    "macro_invocation",
    "map_type",
    "mapped_type_clause",
    "match_arm",
    "match_expression",
    "match_pattern",
    "match_statement",
    "member_expression",
    "member_type",
    "method_declaration",
    "method_elem",
    "named_expression",
    "negated_type",
    "nested_identifier",
    "nested_type_identifier",
    "new_expression",
    "non_null_expression",
    "nonlocal_statement",
    "not_operator",
    "object",
    "object_assignment_pattern",
    "object_type",
    "offsetof_expression",
    "omitting_type_annotation",
    "opting_type_annotation",
    "optional_parameter",
    "optional_type",
    "ordered_field_declaration_list",
    "pair",
    "parameter",
    "parameter_declaration",
    "parameters",
    "parenthesized_expression",
    "parenthesized_type",
    "pointer_expression",
    "pointer_type",
    "print_statement",
    "public_field_definition",
    "qualified_type",
    "raise_statement",
    "range_clause",
    "range_expression",
    "readonly_type",
    "receive_statement",
    "reference_expression",
    "reference_type",
    "removed_trait_bound",
    "required_parameter",
    "rest_type",
    "return_expression",
    "return_statement",
    "satisfies_expression",
    "scoped_identifier",
    "scoped_type_identifier",
    "selector_expression",
    "send_statement",
    "sequence_expression",
    "set",
    "set_comprehension",
    "shorthand_field_initializer",
    "sized_type_specifier",
    "sizeof_expression",
    "slice",
    "slice_expression",
    "slice_type",
    "splat_type",
    "spread_element",
    "static_item",
    "struct_expression",
    "struct_specifier",
    "struct_type",
    "subscript",
    "subscript_designator",
    "subscript_expression",
    "subscript_range_designator",
    "switch_statement",
    "template_literal_type",
    "template_substitution",
    "template_type",
    "ternary_expression",
    "throw_statement",
    "trait_bounds",
    "trait_item",
    "try_expression",
    "tuple",
    "tuple_expression",
    "tuple_type",
    "type",
    "type_alias",
    "type_alias_declaration",
    "type_alias_statement",
    "type_annotation",
    "type_arguments",
    "type_assertion_expression",
    "type_cast_expression",
    "type_constraint",
    "type_conversion_expression",
    "type_definition",
    "type_descriptor",
    "type_elem",
    "type_instantiation_expression",
    "type_item",
    "type_parameter",
    "type_parameter_declaration",
    "type_predicate",
    "type_predicate_annotation",
    "type_query",
    "type_spec",
    "type_switch_statement",
    "typed_default_parameter",
    "typed_parameter",
    "unary_expression",
    "unary_operator",
    "union_specifier",
    "union_type",
    "update_expression",
    "use_bounds",
    "var_spec",
    "variable_declarator",
    "variadic_argument",
    "variadic_parameter_declaration",
    "where_predicate",
    "while_expression",
    "while_statement",
    "with_item",
    "yield",
    "yield_expression",
];
const DEFINITIONS: [&str; 41] = [
    "abstract_class_declaration",
    "abstract_method_signature",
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
    "internal_module",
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
    "union_item",
];
const IMPORTS: [&str; 10] = [
    "export_clause",
    "extern_crate_declaration",
    "future_import_statement",
    "import_alias",
    "import_declaration",
    "import_from_statement",
    "import_statement",
    "namespace_export",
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

/// Whether a name in a node of this kind is a use of what it names.
fn refers(lang: SupportedLanguage, kind: &str) -> bool {
    // In Rust it is that of a macro.
    let is_member = kind == "attribute" && lang == SupportedLanguage::Python;
    is_member || REFERENCES.contains(&kind)
}

fn has_child(parent: Node, kind: &str) -> bool {
    let mut cursor = parent.walk();
    let mut children = parent.children(&mut cursor);
    children.any(|child| child.kind() == kind)
}

fn has_field(parent: Node, field: &str, node: Node) -> bool {
    let mut cursor = parent.walk();
    let mut own = parent.children_by_field_name(field, &mut cursor);
    own.any(|child| child == node)
}

fn ancestors(node: Node) -> impl Iterator<Item = Node> {
    std::iter::successors(node.parent(), |node| node.parent())
}

/// The block that a statement is in, `None` if that is a file or a namespace.
fn block_around(statement: Node) -> Option<Node> {
    let block = ancestors(statement).find(|a| BLOCKS.contains(&a.kind()))?;
    let is_file = matches!(block.kind(), "program" | "source_file" | "translation_unit");
    let around = block.parent().map_or("", |around| around.kind());
    (!is_file && !matches!(around, "internal_module" | "module")).then_some(block)
}

fn function_around(node: Node) -> Option<Node> {
    ancestors(node).find(|a| FUNCTIONS.contains(&a.kind()))
}

fn is_in(ranges: &[(usize, usize)], at: usize) -> bool {
    ranges.iter().any(|(from, to)| (*from..*to).contains(&at))
}

fn line_of(node: Node) -> u32 {
    node.start_position().row as u32 + 1
}

struct Found {
    kind: UseKind,
    path: String,
    owner: Option<String>,
    site: Option<MatchSite>,
    /// Where the name is that of a variable, or of a type parameter.
    hides: Vec<(usize, usize)>,
    is_type_parameter: bool,
    is_unclear: bool,
    is_key: bool,
}

impl Found {
    fn new(kind: UseKind, path: String) -> Self {
        Self {
            kind,
            path,
            owner: None,
            site: None,
            hides: Vec::new(),
            is_type_parameter: false,
            is_unclear: false,
            is_key: false,
        }
    }
}

/// A name that means a variable or a type parameter from one place to another.
struct Hidden<'a> {
    word: &'a str,
    from: usize,
    to: usize,
    is_type_parameter: bool,
    /// The [`ITEMS`] around the variable.
    item: Option<usize>,
}

/// Where a name is bound as a local variable, and where that is known.
type Bound = Vec<(usize, Vec<(usize, usize)>)>;

struct Source<'a> {
    lang: SupportedLanguage,
    text: &'a str,
    root: Node<'a>,
    variables: RefCell<HashMap<String, Rc<Bound>>>,
}

/// The uses of `name` in `text`, also under the names that the file imports it as.
pub(crate) fn find_uses(
    lang: SupportedLanguage,
    text: &str,
    root: Node,
    imports: &[ImportAlias],
    name: &str,
) -> Vec<NameUse> {
    let source = Source {
        lang,
        text,
        root,
        variables: RefCell::default(),
    };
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
    let mut hidden: Vec<Hidden> = Vec::new();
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
        let item = source.item_of(leaf);
        hidden.extend(found.hides.iter().map(|(from, to)| Hidden {
            word,
            from: *from,
            to: *to,
            is_type_parameter: found.is_type_parameter,
            item,
        }));
        let head = found.path.rsplit_once(['.', ':']).map(|(head, _)| head);
        let on_self = head
            // `self::name` is a path to a module.
            .map(|head| {
                head.strip_suffix(':')
                    .filter(|h| *h != "self")
                    .unwrap_or(head)
            })
            .and_then(|head| source.type_of_receiver(leaf, head));
        let imported = Some(leaf).filter(|_| found.kind == UseKind::Import);
        let imported = imported.and_then(|leaf| source.import_at(leaf, imports));
        // The name of a macro is never that of a variable.
        let behind = source.behind(at + word.len());
        uses.push((
            at,
            word,
            if behind == Behind::Bang {
                Some(usize::MAX)
            } else {
                item
            },
            NameUse {
                line,
                kind: found.kind,
                path: imported.map_or(found.path, |import| import.target.clone()),
                owner: found.owner,
                on_self,
                is_unclear: found.is_unclear,
                behind,
                is_key: found.is_key,
                site: found.site,
            },
        ));
    }
    for (at, word, item, name_use) in &mut uses {
        let is_value = matches!(
            name_use.kind,
            UseKind::Call | UseKind::Construct | UseKind::Value
        );
        let is_type = matches!(name_use.kind, UseKind::Type | UseKind::Implements);
        let is_hidden = |own: &Hidden| {
            let is_seen = match own.is_type_parameter {
                true => is_value || is_type,
                false => is_value && own.item == *item,
            };
            is_seen && own.word == *word && (own.from..own.to).contains(at)
        };
        if name_use.path == *word && hidden.iter().any(is_hidden) {
            name_use.kind = UseKind::Local;
        }
    }
    for (at, _, _, name_use) in &mut uses {
        let head = match name_use.path.split_once('.') {
            Some((head, _)) if name_use.kind != UseKind::Import && !head.is_empty() => head,
            _ => continue,
        };
        let known = source.variables(head);
        name_use.is_unclear |= known.iter().any(|(_, ranges)| is_in(ranges, *at));
    }
    uses.into_iter().map(|(.., name_use)| name_use).collect()
}

impl Source<'_> {
    /// The import whose name or alias stands at `leaf`.
    fn import_at<'i>(&self, leaf: Node, imports: &'i [ImportAlias]) -> Option<&'i ImportAlias> {
        let word = self.text(leaf);
        let is_alias = leaf.parent().is_some_and(|a| has_field(a, "alias", leaf));
        // The file itself begins on the line of its first import.
        let around = std::iter::once(leaf).chain(ancestors(leaf));
        let begins: Vec<u32> = around
            .filter(|node| node.parent().is_some())
            .map(line_of)
            .collect();
        let is_it = |import: &&ImportAlias| {
            let is_target = import.target.rsplit(['.', ':']).next() == Some(word);
            begins.contains(&import.line) && (import.alias == word || is_target && !is_alias)
        };
        imports.iter().filter(is_it).max_by_key(|import| {
            let is_target = import.target.rsplit(['.', ':']).next() == Some(word);
            (import.line, is_target != is_alias)
        })
    }

    fn text(&self, node: Node) -> &str {
        &self.text[node.byte_range()]
    }

    fn item_of(&self, leaf: Node) -> Option<usize> {
        let mut around = ancestors(leaf).filter(|_| self.lang == SupportedLanguage::Rust);
        around
            .find(|a| ITEMS.contains(&a.kind()))
            .map(|a| a.start_byte())
    }

    /// What stands behind the word that ends at `end`.
    fn behind(&self, end: usize) -> Behind {
        let rest = &self.text[end..];
        match self.lang {
            SupportedLanguage::Rust if rest.starts_with('!') && !rest.starts_with("!=") => {
                Behind::Bang
            }
            SupportedLanguage::Rust if self.after(end).starts_with("::") => Behind::Member,
            _ => Behind::Other,
        }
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
        if is_whole && kind == "label_name" {
            return Found::new(UseKind::Local, path);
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
        let around = leaf.parent().map_or("", |parent| parent.kind());
        if kind == "statement_identifier"
            || matches!(around, "label" | "lifetime" | "package_clause")
        {
            return Found::new(UseKind::Local, path);
        }
        if ancestors(leaf).any(|a| IMPORTS.contains(&a.kind())) {
            return Found::new(UseKind::Import, path);
        }
        if let Some(found) = self.definition(leaf, &path) {
            return found;
        }
        if let Some(path) = self.member_of_literal(leaf) {
            let mut found = Found::new(UseKind::Field, path);
            found.is_key = true;
            // `let T { name } = t` also names a variable.
            if kind.starts_with("shorthand") {
                found.hides = self.bound_in(leaf).flatten().unwrap_or_default();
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
        let mut found = Found::new(kind, path);
        found.is_unclear = !refers(self.lang, parent.kind());
        found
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
            || self.is_type_name(leaf, parent)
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
        if let Some(item) = self.type_parameter_of(leaf, parent) {
            let mut found = Found::new(UseKind::Local, path.to_string());
            found.hides = vec![(item.start_byte(), item.end_byte())];
            found.is_type_parameter = true;
            return Some(found);
        }
        if leaf.kind().starts_with("shorthand_field") {
            return None;
        }
        let Some(ranges) = self.bound_in(leaf)? else {
            return define();
        };
        let mut found = Found::new(UseKind::Local, path.to_string());
        found.hides = ranges;
        Some(found)
    }

    /// `type name = ..` in Python and `typedef .. name` in C, which can be in brackets.
    fn is_type_name(&self, leaf: Node, parent: Node) -> bool {
        let mut own = leaf;
        while let Some(around) = own.parent().filter(|a| a.kind().ends_with("_declarator")) {
            own = around;
        }
        let is_typedef = |a: Node| a.kind() == "type_definition" && has_field(a, "declarator", own);
        let is_alias = |a: Node| a.kind() == "type_alias_statement" && has_field(a, "left", parent);
        own.parent().is_some_and(is_typedef) || parent.parent().is_some_and(is_alias)
    }

    /// What knows the type parameter that is defined at `leaf`.
    fn type_parameter_of<'t>(&self, leaf: Node<'t>, parent: Node<'t>) -> Option<Node<'t>> {
        let with_list = |a: &Node| a.child_by_field_name("type_parameters").is_some();
        match parent.kind() {
            "type_parameter" | "const_parameter" | "type_parameter_declaration"
                if has_field(parent, "name", leaf) =>
            {
                ancestors(leaf).find(with_list)
            }
            "type" if self.lang == SupportedLanguage::Python => {
                let around = parent.parent()?;
                let is_bound = around.kind() == "constrained_type";
                let is_first = around.named_child(0) == Some(parent);
                let list = match is_bound {
                    true => around.parent()?.parent()?,
                    false => around,
                };
                // `list[name]` has such a list too.
                let own = list
                    .parent()
                    .filter(|own| has_field(*own, "type_parameters", list));
                own.filter(|_| is_first || !is_bound)
            }
            "mapped_type_clause" if has_field(parent, "name", leaf) => parent.parent()?.parent(),
            "infer_type" => ancestors(parent).find(|a| a.kind() == "conditional_type"),
            _ => None,
        }
    }

    /// Where a name that is bound at `leaf` is known besides there: `Some(None)` if everywhere, so
    /// that it is not a local variable, and `None` if the text does not say that it is bound.
    #[allow(clippy::option_option)]
    fn bound_in(&self, leaf: Node) -> Option<Option<Vec<(usize, usize)>>> {
        let mut top = leaf;
        let binder = loop {
            let parent = top.parent()?;
            let is_value = NOT_BOUND.iter().any(|field| has_field(parent, field, top));
            let is_pair = matches!(parent.kind(), "pair_pattern" | "dict_pattern");
            if is_value && (!is_pair || has_field(parent, "key", top)) {
                return None;
            }
            let is_name_of_class = parent.kind() == "class_pattern" && top.kind() == "dotted_name";
            // `T { name: x }` and `T(name=x)` bind `x`.
            let is_name_of_member = match parent.kind() {
                "keyword_pattern" => top == leaf,
                "field_pattern" => {
                    has_field(parent, "name", top)
                        && parent.child_by_field_name("pattern").is_some()
                }
                _ => false,
            };
            // `a.b` is not bound.
            let is_path = top.kind() == "dotted_name" && top.named_child_count() > 1;
            // `int f(int x) NAME;` ends in a macro.
            let is_macro =
                parent.kind() == "function_declarator" && !has_field(parent, "declarator", top);
            if is_name_of_class || is_name_of_member || is_path || is_macro {
                return None;
            }
            // `case A as name` has no field for the name.
            let is_alias = parent.kind() == "as_pattern"
                && top == leaf
                && parent.child_count() > 1
                && parent.child(parent.child_count() - 1) == Some(top);
            let is_binder = |(kind, field): &(&str, &str)| {
                parent.kind() == *kind && (field.is_empty() || has_field(parent, field, top))
            };
            if is_alias || BINDERS.iter().any(is_binder) {
                break parent;
            }
            if !PATTERNS.contains(&parent.kind()) {
                return None;
            }
            top = parent;
        };
        let is_bound = match binder.kind() {
            // An upper case name in a Rust pattern is a constant or a variant.
            _ if self.lang == SupportedLanguage::Rust => !is_upper(self.text(leaf)),
            "range_clause" | "receive_statement" => has_child(binder, ":="),
            "for_in_statement" => binder.child_by_field_name("kind").is_some(),
            "parameter_declaration" => !self.is_type_list(binder),
            _ => true,
        };
        is_bound.then(|| self.extent(binder, leaf))
    }

    /// `(name, map[K]V)` in Go is a list of types, which the grammar takes for one of names.
    fn is_type_list(&self, parameter: Node) -> bool {
        let mut cursor = parameter.walk();
        let mut names = parameter.children_by_field_name("name", &mut cursor);
        self.lang == SupportedLanguage::Go
            && names.any(|name| matches!(self.text(name), "map" | "chan"))
    }

    /// Where the name that `binder` binds at `leaf` is known. A binder that is not known here says
    /// nothing about any other place.
    fn extent(&self, binder: Node, leaf: Node) -> Option<Vec<(usize, usize)>> {
        let range = |own: Node| vec![(own.start_byte(), own.end_byte())];
        let field = |own: Option<Node>, name: &str| {
            let own = own.and_then(|own| own.child_by_field_name(name));
            own.map_or(Vec::new(), range)
        };
        let parent = binder.parent();
        if self.lang == SupportedLanguage::Python && binder.kind() != "for_in_clause" {
            let function = self.python_function(binder, self.text(leaf))?;
            return Some(field(Some(function), "body"));
        }
        let own = match binder.kind() {
            // The first list is evaluated outside.
            "for_in_clause" => parent.map_or(Vec::new(), |around| {
                let mut cursor = around.walk();
                let mut clauses = around.named_children(&mut cursor);
                let first = clauses.find(|clause| clause.kind() == "for_in_clause");
                let list = first.and_then(|first| first.child_by_field_name("right"));
                list.map_or(Vec::new(), |list| {
                    vec![
                        (around.start_byte(), list.start_byte()),
                        (list.end_byte(), around.end_byte()),
                    ]
                })
            }),
            "catch_clause"
            | "class"
            | "function_expression"
            | "generator_function"
            | "match_arm" => range(binder),
            "let_condition" => {
                let kinds = ["if_expression", "while_expression", "match_arm"];
                let around = ancestors(binder)
                    .take_while(|a| !a.kind().contains("block"))
                    .find(|a| kinds.contains(&a.kind()));
                around.map_or(Vec::new(), |around| {
                    let to = around.child_by_field_name("consequence").unwrap_or(around);
                    vec![(binder.end_byte(), to.end_byte())]
                })
            }
            "for_expression" => field(Some(binder), "body"),
            "range_clause" => field(parent, "body"),
            "receive_statement" => parent.map_or(Vec::new(), |case| {
                vec![(binder.end_byte(), case.end_byte())]
            }),
            "type_switch_statement" => {
                let value = binder.child_by_field_name("value");
                value.map_or(Vec::new(), |value| {
                    vec![(value.end_byte(), binder.end_byte())]
                })
            }
            "for_in_statement" => match binder.child_by_field_name("kind") {
                Some(kind) if self.text(kind) == "var" => range(function_around(binder)?),
                _ => field(Some(binder), "body"),
            },
            "variable_declarator"
                if parent.is_some_and(|own| own.kind() == "variable_declaration") =>
            {
                range(function_around(binder)?)
            }
            "variable_declarator" => range(block_around(binder)?),
            "let_declaration" | "short_var_declaration" | "var_spec" | "const_spec" => {
                vec![(binder.end_byte(), block_around(binder)?.end_byte())]
            }
            "declaration" if self.text(binder).starts_with("extern") => return None,
            "declaration" if parent.is_none_or(|own| own.kind() != "function_definition") => {
                vec![(leaf.end_byte(), block_around(binder)?.end_byte())]
            }
            "arrow_function" | "declaration" => self.parameter_extent(binder),
            kind if kind.contains("parameter") || kind == "preproc_params" => {
                self.parameter_extent(binder)
            }
            _ => Vec::new(),
        };
        Some(own)
    }

    fn parameter_extent(&self, binder: Node) -> Vec<(usize, usize)> {
        let is_list = |a: &Node| PARAMETERS.contains(&a.kind());
        let own = match binder.kind() {
            "arrow_function" => Some(binder),
            // `int f(a) int a; {}`
            "declaration" => binder.parent(),
            _ if is_list(&binder) => binder.parent(),
            // The label in the type `[name: T]` has no list.
            _ => binder
                .parent()
                .filter(is_list)
                .and_then(|list| list.parent()),
        };
        let Some(mut own) = own else {
            return Vec::new();
        };
        while own.kind().ends_with("declarator") {
            match own.parent() {
                Some(parent) => own = parent,
                None => return Vec::new(),
            }
        }
        let is_script = !matches!(
            self.lang,
            SupportedLanguage::Rust | SupportedLanguage::Go | SupportedLanguage::C
        );
        let known = match own.kind() {
            "preproc_function_def" => Some(own),
            // A default can name another parameter.
            _ if is_script => Some(own),
            _ => own.child_by_field_name("body"),
        };
        known.map_or(Vec::new(), |own| vec![(own.start_byte(), own.end_byte())])
    }

    /// The function whose variable `name` is, if `binder` binds it. `None` if that is a module or
    /// a class.
    fn python_function<'t>(&self, binder: Node<'t>, name: &str) -> Option<Node<'t>> {
        let is_scope = |a: &Node| {
            matches!(
                a.kind(),
                "function_definition" | "lambda" | "class_definition"
            )
        };
        for scope in ancestors(binder).filter(is_scope) {
            if scope.kind() == "class_definition" {
                return None;
            }
            let declared = |kind: &str| {
                let word = kind.split('_').next().unwrap_or(kind);
                let places = self.text(scope).match_indices(word);
                places.into_iter().any(|(at, _)| {
                    let at = scope.start_byte() + at;
                    let leaf = self.root.descendant_for_byte_range(at, at + word.len());
                    let own = leaf.and_then(|leaf| leaf.parent());
                    own.filter(|own| own.kind() == kind).is_some_and(|own| {
                        let mut cursor = own.walk();
                        let mut names = own.named_children(&mut cursor);
                        ancestors(own).find(is_scope) == Some(scope)
                            && names.any(|own| self.text(own) == name)
                    })
                })
            };
            if declared("global_statement") {
                return None;
            }
            if !declared("nonlocal_statement") {
                return Some(scope);
            }
        }
        None
    }

    fn variables(&self, name: &str) -> Rc<Bound> {
        if let Some(known) = self.variables.borrow().get(name) {
            return known.clone();
        }
        let is_whole = |at: usize| {
            !self.text[..at].ends_with(is_word)
                && !self.text[at + name.len()..].starts_with(is_word)
        };
        let places = self
            .text
            .match_indices(name)
            .filter(|(at, _)| is_whole(*at));
        let bound = places.filter_map(|(at, _)| {
            let leaf = self.root.descendant_for_byte_range(at, at + name.len())?;
            let is_name = leaf.kind().contains("identifier") && self.text(leaf) == name;
            Some((at, is_name.then(|| self.bound_in(leaf))???))
        });
        let bound: Rc<Bound> = Rc::new(bound.collect());
        let mut known = self.variables.borrow_mut();
        known.insert(name.to_string(), bound.clone());
        bound
    }

    /// `int name(void)`, as a prototype and in brackets too.
    fn is_c_function(&self, leaf: Node) -> bool {
        let mut own = leaf;
        let is_bracket = |a: &Node| {
            matches!(
                a.kind(),
                "attributed_declarator" | "parenthesized_declarator"
            )
        };
        while let Some(around) = own.parent().filter(is_bracket) {
            own = around;
        }
        self.lang == SupportedLanguage::C
            && own.parent().is_some_and(|parent| {
                parent.kind() == "function_declarator" && has_field(parent, "declarator", own)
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

    /// The type of `head`, if that is what the method around `leaf` is called on: a keyword, or
    /// in Go and Python its first parameter, if nothing nearer has that name.
    fn type_of_receiver(&self, leaf: Node, head: &str) -> Option<String> {
        let around = || ancestors(leaf).take_while(|a| self.type_of(*a).is_none());
        let parameter = match self.lang {
            SupportedLanguage::Rust => {
                return self
                    .type_around(leaf)
                    .filter(|_| matches!(head, "self" | "Self"))
            }
            SupportedLanguage::C => return None,
            SupportedLanguage::Go => {
                let method = around().find(|a| a.kind() == "method_declaration")?;
                let receiver = method.child_by_field_name("receiver")?.named_child(0)?;
                receiver.child_by_field_name("name")?
            }
            SupportedLanguage::Python => {
                let method = around()
                    .filter(|a| a.kind() == "function_definition")
                    .last()?;
                let is_static = method.parent().is_some_and(|own| {
                    own.kind() == "decorated_definition" && {
                        let mut cursor = own.walk();
                        let mut all = own.named_children(&mut cursor);
                        all.any(|own| self.text(own) == "@staticmethod")
                    }
                });
                let list = method.child_by_field_name("parameters")?;
                let mut cursor = list.walk();
                let mut own = list.named_children(&mut cursor).filter(|a| !a.is_extra());
                let first = own.next().filter(|_| !is_static)?;
                match first.kind() {
                    "typed_parameter" => first.named_child(0)?,
                    _ => first,
                }
            }
            // An object, a function and a class in a method have their own `this`.
            _ => {
                let is_own = |a: Node| {
                    let kind = a.kind();
                    matches!(kind, "object" | "class" | "internal_module")
                        || kind.contains("function") && kind != "arrow_function"
                };
                let is_this = head == "this" && !around().any(is_own);
                return self.type_around(leaf).filter(|_| is_this);
            }
        };
        let at = leaf.start_byte();
        let known = self.variables(head);
        let mut near = known.iter().filter(|(_, ranges)| is_in(ranges, at));
        let is_it = self.text(parameter) == head
            && parameter.kind() == "identifier"
            && near.all(|(from, _)| *from == parameter.start_byte());
        self.type_around(leaf).filter(|_| is_it)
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
            "pair" | "pair_pattern" if has_field(parent, "key", leaf) => None,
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
        for around in ancestors(node) {
            match around.kind() {
                "match_pattern" if !has_field(around, "condition", child) => {
                    return Some(self.site(around.parent()?, "match_arm"));
                }
                "case_pattern" if around.parent()?.kind() == "case_clause" => {
                    return Some(self.site(around.parent()?, "case_clause"));
                }
                "let_condition" | "let_declaration" if has_field(around, "pattern", child) => {
                    return Some(None);
                }
                "expression_case" if has_field(around, "value", child) => {
                    return Some(self.site(around, "_case"));
                }
                "type_case" if has_field(around, "type", child) => {
                    return Some(self.site(around, "_case"));
                }
                "switch_case" if has_field(around, "value", child) => {
                    return Some(self.site(around, "switch_"));
                }
                "case_statement" if has_field(around, "value", child) => {
                    return Some(self.site(around, "case_statement"));
                }
                "match_pattern" => return None,
                kind if kind.contains("block")
                    || kind.ends_with("statement")
                    || FUNCTIONS.contains(&kind) =>
                {
                    return None;
                }
                _ => child = around,
            }
        }
        None
    }

    fn site(&self, arm: Node, arms: &str) -> Option<MatchSite> {
        let list = arm.parent()?;
        let mut all = Vec::new();
        // Something else between the arms can have more of them, as `#ifdef` in C.
        let mut is_known = !list.has_error();
        let mut cursor = list.walk();
        let mut is_left = cursor.goto_first_child();
        while is_left {
            let child = cursor.node();
            if child.is_named() && child.kind().contains(arms) {
                all.push(child);
            } else if child.is_named() && !child.is_extra() {
                is_known &= cursor.field_name().is_some();
            }
            is_left = cursor.goto_next_sibling();
        }
        let site = match list.kind() {
            kind if kind.ends_with("_statement") && kind != "compound_statement" => list,
            _ => list.parent()?,
        };
        let is_test = matches!(arms, "_case" | "switch_") && self.is_test_of_truth(site);
        let takes: Vec<Takes> = all.iter().map(|arm| self.arm_takes(*arm)).collect();
        let wildcard = match takes.iter().position(|takes| *takes == Takes::All) {
            Some(at) => Wildcard::At(line_of(
                all[at].child_by_field_name("pattern").unwrap_or(all[at]),
            )),
            None if is_known && !is_test && takes.iter().all(|takes| *takes == Takes::Named) => {
                Wildcard::No
            }
            None => Wildcard::Unknown,
        };
        Some(MatchSite {
            line: line_of(site),
            arms: all.len(),
            wildcard,
        })
    }

    /// `switch { case a > b: }` and `switch (true)`: every case is a condition.
    fn is_test_of_truth(&self, switch: Node) -> bool {
        let value = switch.child_by_field_name("value");
        value.is_none_or(|value| self.text(value).trim_matches(['(', ')', ' ']) == "true")
    }

    fn arm_takes(&self, arm: Node) -> Takes {
        let mut cursor = arm.walk();
        let children: Vec<Node> = arm.children(&mut cursor).collect();
        let part = |field: &str| -> Vec<Node> {
            let own = children.iter().copied();
            own.filter(|child| child.is_named() && has_field(arm, field, *child))
                .collect()
        };
        match arm.kind() {
            "default_case" | "switch_default" => Takes::All,
            "case_statement" if part("value").is_empty() => Takes::All,
            "match_arm" => {
                let pattern = part("pattern");
                let Some(pattern) = pattern.first() else {
                    return Takes::Unknown;
                };
                let is_cfg = |child: &Node| {
                    child.kind() == "attribute_item" && self.text(*child).contains("cfg")
                };
                let is_sometimes = pattern.child_by_field_name("condition").is_some()
                    || children.iter().any(is_cfg);
                self.unless(is_sometimes, self.takes_first(*pattern))
            }
            "case_clause" => {
                let is_pattern = |child: &&Node| child.kind() == "case_pattern";
                let patterns: Vec<Node> = children.iter().filter(is_pattern).copied().collect();
                let has_comma = children.iter().any(|child| child.kind() == ",");
                let takes = match patterns[..] {
                    [one] if !has_comma => self.takes(one),
                    _ => self.each(&patterns),
                };
                self.unless(arm.child_by_field_name("guard").is_some(), takes)
            }
            "type_case" => self.each(&part("type")),
            "expression_case" => match part("value").first() {
                Some(list) => {
                    let mut cursor = list.walk();
                    let values: Vec<Node> = list.named_children(&mut cursor).collect();
                    self.each(&values)
                }
                None => Takes::Unknown,
            },
            "case_statement" | "switch_case" => self.each(&part("value")),
            _ => Takes::Unknown,
        }
    }

    /// An arm that is not always there, or has a condition, does not take all values.
    fn unless(&self, is_sometimes: bool, takes: Takes) -> Takes {
        match takes {
            Takes::All if is_sometimes => Takes::Unknown,
            takes => takes,
        }
    }

    fn each(&self, parts: &[Node]) -> Takes {
        let is_named = |part: &Node| self.takes(*part) == Takes::Named;
        match !parts.is_empty() && parts.iter().all(is_named) {
            true => Takes::Named,
            false => Takes::Unknown,
        }
    }

    /// What the pattern of a Rust arm takes; behind it can be a condition.
    fn takes_first(&self, pattern: Node) -> Takes {
        let first = pattern.child(0).filter(|_| !pattern.has_error());
        first.map_or(Takes::Unknown, |first| self.takes(first))
    }

    /// The values that a pattern takes. Only what is recognised is stated.
    fn takes(&self, pattern: Node) -> Takes {
        let mut cursor = pattern.walk();
        let children: Vec<Node> = pattern.children(&mut cursor).collect();
        let is_part =
            |child: &&Node| (child.is_named() && !child.is_extra()) || child.kind() == "_";
        let parts: Vec<Node> = children.iter().filter(is_part).copied().collect();
        let of = |part: Option<&Node>| part.map_or(Takes::Unknown, |part| self.takes(*part));
        let is_all = |part: &Node| self.takes(*part) == Takes::All;
        let text = self.text(pattern);
        match form_of(self.lang, pattern.kind()) {
            Form::Any => Takes::All,
            Form::One => Takes::Named,
            Form::Name if is_upper(text) => Takes::Named,
            Form::Name => Takes::All,
            Form::Dotted if parts.len() == 1 => Takes::All,
            Form::Dotted => Takes::Named,
            Form::TypeName if text == "nil" => Takes::Named,
            Form::First => of(parts.first()),
            Form::Last => of(parts.last()),
            Form::Either if parts.iter().any(is_all) => Takes::All,
            Form::Tuple if !parts.is_empty() && parts.iter().all(is_all) => Takes::All,
            // Brackets around one pattern.
            Form::Each
                if pattern.kind() == "tuple_pattern"
                    && parts.len() == 1
                    && !children.iter().any(|child| child.kind() == ",") =>
            {
                of(parts.first())
            }
            Form::Either | Form::Tuple | Form::Each => self.each(&parts),
            Form::OfType => self.each(parts.get(1..).unwrap_or_default()),
            Form::TypeName | Form::Unlisted => Takes::Unknown,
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
            || ancestors(leaf).any(|a| a.kind() == "parameter_declaration" && self.is_type_list(a))
            || ancestors(leaf)
                .take_while(|a| !a.kind().ends_with("statement") && a.kind() != "call")
                .any(|a| matches!(a.kind(), "type" | "type_annotation"))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const ALL: [SupportedLanguage; 7] = [
        SupportedLanguage::Python,
        SupportedLanguage::JavaScript,
        SupportedLanguage::TypeScript,
        SupportedLanguage::Tsx,
        SupportedLanguage::Rust,
        SupportedLanguage::Go,
        SupportedLanguage::C,
    ];

    /// A form that the tables do not have says nothing of the values that it takes, binds no name
    /// and is no use that is known. The forms that a grammar has are in `tests/form_tables.rs`.
    // verifies: AIRA-433
    #[test]
    fn an_unlisted_node_kind_establishes_nothing() {
        for lang in ALL {
            for kind in [
                "frobnicated",
                "frobnicated_expression",
                "frobnicated_pattern",
                "frobnicated_type",
                "ERROR",
                "",
            ] {
                assert_eq!(form_of(lang, kind), Form::Unlisted, "{lang:?} {kind}");
                assert!(!refers(lang, kind), "{lang:?} {kind}");
                assert!(!PATTERNS.contains(&kind) && !BINDERS.iter().any(|own| own.0 == kind));
            }
        }
    }
}
