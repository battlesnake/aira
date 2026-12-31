//! What the parser says of every form that a grammar has: the arms of a match, and the places where
//! a name can stand. The lists of the forms are those of the grammars, so that a new one fails here
//! until somebody has decided what it says.

use std::collections::BTreeSet;

use intel_parse::{ParserRegistry, UseKind, Wildcard};
use tree_sitter::{Language, Node, Parser};

const GRAMMARS: [(&str, &str); 5] = [
    ("rs", tree_sitter_rust::NODE_TYPES),
    ("py", tree_sitter_python::NODE_TYPES),
    ("go", tree_sitter_go::NODE_TYPES),
    ("tsx", tree_sitter_typescript::TSX_NODE_TYPES),
    ("c", tree_sitter_c::NODE_TYPES),
];

fn language(extension: &str) -> Language {
    match extension {
        "rs" => tree_sitter_rust::LANGUAGE.into(),
        "py" => tree_sitter_python::LANGUAGE.into(),
        "go" => tree_sitter_go::LANGUAGE.into(),
        "tsx" => tree_sitter_typescript::LANGUAGE_TSX.into(),
        _ => tree_sitter_c::LANGUAGE.into(),
    }
}

/// Calls `see` with the parent, the field and the node of all of `source`.
fn walk(extension: &str, source: &str, see: &mut dyn FnMut(Node, &str, Node)) {
    fn below(node: Node, see: &mut dyn FnMut(Node, &str, Node)) {
        let mut cursor = node.walk();
        let mut is_left = cursor.goto_first_child();
        while is_left {
            see(node, cursor.field_name().unwrap_or(""), cursor.node());
            below(cursor.node(), see);
            is_left = cursor.goto_next_sibling();
        }
    }
    let mut parser = Parser::new();
    parser.set_language(&language(extension)).unwrap();
    below(parser.parse(source, None).unwrap().root_node(), see);
}

type Grammar = Vec<serde_json::Value>;

fn grammar(extension: &str) -> Grammar {
    let own = GRAMMARS.iter().find(|own| own.0 == extension).unwrap();
    serde_json::from_str(own.1).unwrap()
}

fn types(list: &serde_json::Value) -> Vec<String> {
    let all = list["types"].as_array().into_iter().flatten();
    all.map(|own| own["type"].as_str().unwrap().to_string())
        .collect()
}

/// The kinds that a kind of the grammar stands for.
fn subtypes(grammar: &Grammar, kind: &str) -> BTreeSet<String> {
    let own = grammar.iter().find(|own| own["type"] == kind);
    let Some(all) = own.and_then(|own| own["subtypes"].as_array()) else {
        return BTreeSet::from([kind.to_string()]);
    };
    let all = all.iter().map(|own| own["type"].as_str().unwrap());
    all.flat_map(|own| subtypes(grammar, own)).collect()
}

/// A kind of node, an arm that has it, and what that says of a wildcard: `at` that it is one,
/// `no` that it is none, `?` that it is not established.
type Arms = &'static [(&'static str, &'static str, &'static str)];

const RUST_ARMS: Arms = &[
    ("_", "_", "at"),
    ("identifier", "other", "at"),
    ("identifier", "LIMIT", "no"),
    ("boolean_literal", "true", "no"),
    ("char_literal", "'c'", "no"),
    ("float_literal", "1.0", "no"),
    ("integer_literal", "1", "no"),
    ("negative_literal", "-1", "no"),
    ("raw_string_literal", "r\"s\"", "no"),
    ("string_literal", "\"s\"", "no"),
    ("scoped_identifier", "Kind::B", "no"),
    ("scoped_identifier", "x::Kind::B", "no"),
    ("scoped_identifier", "Kind::<T>::B", "no"),
    ("scoped_identifier", "<T as U>::B", "no"),
    ("captured_pattern", "x @ Kind::B", "no"),
    ("captured_pattern", "x @ _", "at"),
    ("captured_pattern", "x @ (Kind::B | Kind::C)", "no"),
    ("const_block", "const { X }", "?"),
    ("generic_pattern", "Kind::<T>", "?"),
    ("macro_invocation", "m!()", "?"),
    ("mut_pattern", "mut x", "at"),
    ("or_pattern", "Kind::B | _", "at"),
    ("or_pattern", "Kind::B | Kind::C", "no"),
    ("or_pattern", "Kind::B | m!()", "?"),
    ("range_pattern", "1..=5", "?"),
    ("range_pattern", "1..", "?"),
    ("ref_pattern", "ref x", "at"),
    ("ref_pattern", "ref mut x", "at"),
    ("reference_pattern", "&_", "at"),
    ("reference_pattern", "&mut Kind::B", "no"),
    ("reference_pattern", "&Kind::B(_)", "?"),
    ("remaining_field_pattern", "(..)", "at"),
    ("tuple_pattern", "(_, _)", "at"),
    ("tuple_pattern", "(_, x)", "at"),
    ("tuple_pattern", "(_, Kind::B)", "?"),
    ("tuple_pattern", "(1, Kind::B)", "no"),
    ("tuple_pattern", "()", "?"),
    ("tuple_pattern", "(x,) if x.is_b()", "?"),
    ("slice_pattern", "[Kind::B, 1]", "no"),
    ("slice_pattern", "[_, ..]", "?"),
    ("slice_pattern", "[..]", "?"),
    ("struct_pattern", "Way { kind: Kind::B }", "no"),
    ("struct_pattern", "Way { .. }", "?"),
    ("struct_pattern", "Way { kind }", "?"),
    ("struct_pattern", "Way { ref kind }", "?"),
    ("tuple_struct_pattern", "Some(Kind::B)", "no"),
    ("tuple_struct_pattern", "Some(_)", "?"),
    ("tuple_struct_pattern", "Some(other)", "?"),
    ("tuple_struct_pattern", "Kind::B(_)", "?"),
    ("tuple_struct_pattern", "Kind::B()", "?"),
    ("_", "_ if k.is_b()", "?"),
    ("identifier", "x if let Kind::B = x", "?"),
    ("scoped_identifier", "Kind::B if x", "no"),
    ("attribute_item", "#[cfg(test)] _", "?"),
    ("attribute_item", "#[allow(x)] _", "at"),
    ("ERROR", "box Kind::B", "?"),
];

const PYTHON_ARMS: Arms = &[
    ("_", "_", "at"),
    ("_", "_ if k", "?"),
    ("_", "_, 1", "?"),
    ("_", "_,", "?"),
    ("dotted_name", "other", "at"),
    ("dotted_name", "OTHER", "at"),
    ("dotted_name", "Kind.B", "no"),
    ("dotted_name", "Kind.B if k", "no"),
    ("dotted_name", "Kind.B, 1", "no"),
    ("as_pattern", "_ as name", "at"),
    ("as_pattern", "_ as name if k", "?"),
    ("as_pattern", "Kind.B as name", "no"),
    ("as_pattern", "(Kind.B | _) as name", "at"),
    ("class_pattern", "object()", "?"),
    ("class_pattern", "Way(Kind.B)", "?"),
    ("keyword_pattern", "Way(kind=Kind.B)", "?"),
    ("complex_pattern", "1+2j", "no"),
    ("concatenated_string", "\"a\" \"b\"", "no"),
    ("string", "\"s\"", "no"),
    ("false", "False", "no"),
    ("true", "True", "no"),
    ("none", "None", "no"),
    ("float", "1.0", "no"),
    ("integer", "-1", "no"),
    ("dict_pattern", "{\"a\": Kind.B}", "?"),
    ("dict_pattern", "{}", "?"),
    ("list_pattern", "[Kind.B]", "no"),
    ("list_pattern", "[Kind.B, _]", "?"),
    ("list_pattern", "[]", "?"),
    ("splat_pattern", "[*_]", "?"),
    ("splat_pattern", "*_, 1", "?"),
    ("tuple_pattern", "(_)", "at"),
    ("tuple_pattern", "(_,)", "?"),
    ("tuple_pattern", "(_, _)", "?"),
    ("tuple_pattern", "(Kind.B, 1)", "no"),
    ("tuple_pattern", "()", "?"),
    ("union_pattern", "Kind.B | _", "at"),
    ("union_pattern", "Kind.B | Kind.C", "no"),
    ("union_pattern", "Kind.B | Way()", "?"),
];

const GO_ARMS: Arms = &[
    ("default_case", "default:", "at"),
    ("identifier", "case other:", "no"),
    ("selector_expression", "case p.B:", "no"),
    ("int_literal", "case 1:", "no"),
    ("float_literal", "case 1.0:", "no"),
    ("imaginary_literal", "case 2i:", "no"),
    ("rune_literal", "case 'c':", "no"),
    ("interpreted_string_literal", "case \"s\":", "no"),
    ("raw_string_literal", "case `s`:", "no"),
    ("nil", "case nil:", "no"),
    ("identifier", "case A, p.B:", "no"),
    ("true", "case A, true:", "?"),
    ("binary_expression", "case a + b:", "?"),
    ("call_expression", "case f():", "?"),
    ("composite_literal", "case T{}:", "?"),
    ("false", "case false:", "?"),
    ("func_literal", "case func() {}:", "?"),
    ("index_expression", "case a[1]:", "?"),
    ("iota", "case iota:", "?"),
    ("parenthesized_expression", "case (a):", "?"),
    ("slice_expression", "case a[1:2]:", "?"),
    ("true", "case true:", "?"),
    ("type_assertion_expression", "case a.(T):", "?"),
    ("type_conversion_expression", "case []byte(a):", "?"),
    ("type_instantiation_expression", "case T[[]int]:", "?"),
    ("unary_expression", "case -a:", "?"),
];

const GO_TYPE_ARMS: Arms = &[
    ("default_case", "default:", "at"),
    ("array_type", "case [2]T:", "no"),
    ("channel_type", "case chan T:", "no"),
    ("function_type", "case func():", "no"),
    ("map_type", "case map[K]T:", "no"),
    ("pointer_type", "case *T:", "no"),
    ("slice_type", "case []T:", "no"),
    ("struct_type", "case struct{}:", "no"),
    ("type_identifier", "case nil:", "no"),
    ("type_identifier", "case *T, nil:", "no"),
    ("type_identifier", "case Other:", "?"),
    ("type_identifier", "case any:", "?"),
    ("type_identifier", "case *T, error:", "?"),
    ("generic_type", "case G[int]:", "?"),
    ("interface_type", "case interface{}:", "?"),
    ("negated_type", "case ~int:", "?"),
    ("parenthesized_type", "case (T):", "?"),
    ("qualified_type", "case p.T:", "?"),
];

const SCRIPT_ARMS: Arms = &[
    ("switch_default", "default: break;", "at"),
    ("identifier", "case other: break;", "no"),
    ("member_expression", "case Kind.B: break;", "no"),
    ("null", "case null: break;", "no"),
    ("number", "case 1: break;", "no"),
    ("string", "case 's': break;", "no"),
    ("undefined", "case undefined: break;", "no"),
    ("array", "case [1]: break;", "?"),
    ("arrow_function", "case () => 1: break;", "?"),
    ("as_expression", "case a as T: break;", "?"),
    ("assignment_expression", "case a = 1: break;", "?"),
    (
        "augmented_assignment_expression",
        "case a += 1: break;",
        "?",
    ),
    ("await_expression", "case await a: break;", "?"),
    ("binary_expression", "case a === b: break;", "?"),
    ("call_expression", "case f(): break;", "?"),
    ("class", "case class {}: break;", "?"),
    ("false", "case false: break;", "?"),
    ("function_expression", "case function () {}: break;", "?"),
    ("generator_function", "case function* () {}: break;", "?"),
    ("instantiation_expression", "case f<T>: break;", "?"),
    ("internal_module", "case namespace N {}: break;", "?"),
    ("jsx_element", "case <a></a>: break;", "?"),
    ("jsx_self_closing_element", "case <a />: break;", "?"),
    ("meta_property", "case import.meta: break;", "?"),
    ("new_expression", "case new T(): break;", "?"),
    ("non_null_expression", "case a!: break;", "?"),
    ("object", "case {}: break;", "?"),
    ("parenthesized_expression", "case (a): break;", "?"),
    ("regex", "case /a/: break;", "?"),
    ("satisfies_expression", "case a satisfies T: break;", "?"),
    ("subscript_expression", "case a[1]: break;", "?"),
    ("super", "case super.a: break;", "no"),
    ("template_string", "case `a`: break;", "?"),
    ("ternary_expression", "case a ? b : c: break;", "?"),
    ("this", "case this: break;", "?"),
    ("true", "case true: break;", "?"),
    ("unary_expression", "case -1: break;", "?"),
    ("update_expression", "case a++: break;", "?"),
    ("yield_expression", "case yield a: break;", "?"),
];

const C_ARMS: Arms = &[
    ("case_statement", "default: break;", "at"),
    ("identifier", "case OTHER: break;", "no"),
    ("char_literal", "case 'c': break;", "no"),
    ("number_literal", "case 1: break;", "no"),
    ("alignof_expression", "case _Alignof(int): break;", "?"),
    ("assignment_expression", "case a = 1: break;", "?"),
    ("binary_expression", "case A + 1: break;", "?"),
    ("call_expression", "case f(): break;", "?"),
    ("cast_expression", "case (int) 1: break;", "?"),
    ("compound_literal_expression", "case (T){1}: break;", "?"),
    ("concatenated_string", "case \"a\" \"b\": break;", "?"),
    ("conditional_expression", "case a ? 1 : 2: break;", "?"),
    ("extension_expression", "case __extension__ 1: break;", "?"),
    ("false", "case false: break;", "?"),
    ("field_expression", "case a.b: break;", "?"),
    (
        "generic_expression",
        "case _Generic(a, int: 1): break;",
        "?",
    ),
    ("gnu_asm_expression", "case asm(\"\"): break;", "?"),
    ("null", "case NULL: break;", "?"),
    ("offsetof_expression", "case offsetof(T, a): break;", "?"),
    ("parenthesized_expression", "case (A): break;", "?"),
    ("pointer_expression", "case *a: break;", "?"),
    ("sizeof_expression", "case sizeof(int): break;", "?"),
    ("string_literal", "case \"s\": break;", "?"),
    ("subscript_expression", "case a[1]: break;", "?"),
    ("true", "case true: break;", "?"),
    ("unary_expression", "case -A: break;", "?"),
    ("update_expression", "case a++: break;", "?"),
    ("ERROR", "case 1 ... 3: break;", "?"),
];

fn check_arms(extension: &str, before: &str, after: &str, arms: Arms, forms: &BTreeSet<String>) {
    let registry = ParserRegistry::new();
    let path = format!("a.{extension}");
    for (kind, arm, expected) in arms {
        let source = format!("{before}{arm}{after}");
        let (at, end) = (before.len(), before.len() + arm.len());
        let mut has_kind = false;
        walk(extension, &source, &mut |_, _, node| {
            has_kind |= node.kind() == *kind && node.start_byte() >= at && node.end_byte() <= end;
        });
        assert!(has_kind, "no {kind} in `{arm}`");
        let extractor = registry.extractor_for_path(&path).unwrap();
        let (_, uses) = extractor.parse_uses(&path, &source, "Kind").unwrap();
        let line = before.matches('\n').count() as u32 + 1;
        let found = match uses[0].site.unwrap().wildcard {
            Wildcard::At(at) if at == line => "at".to_string(),
            Wildcard::At(other) => format!("at {other}"),
            Wildcard::No => "no".to_string(),
            Wildcard::Unknown => "?".to_string(),
        };
        assert_eq!(found, *expected, "`{arm}` in\n{source}");
    }
    let listed: BTreeSet<String> = arms.iter().map(|arm| arm.0.to_string()).collect();
    let missing: Vec<&String> = forms.difference(&listed).collect();
    assert!(missing.is_empty(), "no arm of {extension} for {missing:?}");
}

/// Review rounds 2 and 3: "no wildcard arm" was said of each form that the parser did not know.
// verifies: AIRA-433
#[test]
fn every_arm_of_the_grammars_is_a_wildcard_or_none_or_not_established() {
    let of = |extension: &str, kind: &str| subtypes(&grammar(extension), kind);
    check_arms(
        "rs",
        "fn f(k: K) {\n    match k {\n        Kind::A => 1,\n",
        " => 2,\n    }\n}\n",
        RUST_ARMS,
        &of("rs", "_pattern"),
    );
    let python = grammar("py");
    let case = python.iter().find(|own| own["type"] == "case_pattern");
    check_arms(
        "py",
        "def f(k):\n    match k:\n        case Kind.A: pass\n        case ",
        ": pass\n",
        PYTHON_ARMS,
        &types(&case.unwrap()["children"]).into_iter().collect(),
    );
    check_arms(
        "go",
        "package a\nfunc f(k K) {\n\tswitch k {\n\tcase Kind:\n",
        "\n\t}\n}\n",
        GO_ARMS,
        &of("go", "_expression"),
    );
    check_arms(
        "go",
        "package a\nfunc f(k K) {\n\tswitch k.(type) {\n\tcase *Kind:\n",
        "\n\t}\n}\n",
        GO_TYPE_ARMS,
        &of("go", "_type"),
    );
    check_arms(
        "tsx",
        "function* f(k: K) {\n  switch (k) {\n    case Kind.A: break;\n",
        "\n  }\n}\n",
        SCRIPT_ARMS,
        &of("tsx", "expression"),
    );
    check_arms(
        "c",
        "void f(int k) {\n  switch (k) {\n    case Kind: break;\n",
        "\n  }\n}\n",
        C_ARMS,
        &of("c", "expression"),
    );
}

/// The arm with the name is not all that there is.
// verifies: AIRA-433
#[test]
fn a_switch_that_is_no_choice_of_values_establishes_no_wildcard() {
    for (path, source) in [
        ("a.go", "package a\nfunc f() {\n\tswitch {\n\tcase k == Kind:\n\tcase isOther:\n\t}\n}\n"),
        ("a.go", "package a\nfunc f() {\n\tswitch true {\n\tcase Kind:\n\tcase isOther:\n\t}\n}\n"),
        ("a.ts", "switch (true) {\n  case Kind:\n  case isOther:\n}\n"),
        ("a.c", "void f(int k) {\n  switch (k) {\n  case Kind: break;\n#ifdef X\n  default: break;\n#endif\n  }\n}\n"),
    ] {
        let registry = ParserRegistry::new();
        let extractor = registry.extractor_for_path(path).unwrap();
        let (_, uses) = extractor.parse_uses(path, source, "Kind").unwrap();
        assert_eq!(uses[0].site.unwrap().wildcard, Wildcard::Unknown, "{source}");
    }
}

const RUST_NAMES: Names = &[
    ("abstract_type", "trait", "fn f() -> impl load { load() }\n", "Type Call"),
    ("associated_type", "name", "trait T { type load; }\n", "Definition"),
    ("attribute", "", "#[load] fn f() {}\n", "Value?"),
    ("call_expression", "function", "fn f() { load() }\n", "Call"),
    ("captured_pattern", "", "fn f(k: K) { match k { load @ 1 => load(), _ => load() } }\n", "Local Local Call"),
    ("closure_parameters", "", "fn f() { g(|load| load(), load) }\n", "Local Local Value"),
    ("const_item", "name", "const load: T = 1; fn f() { load }\n", "Definition Value"),
    ("const_parameter", "name", "fn f<const load: usize>() { load } fn g() { load }\n", "Local Local Value"),
    ("const_parameter", "value", "fn f<const N: usize = load>() {}\n", "Value"),
    ("dynamic_type", "trait", "fn f(x: &dyn load) {}\n", "Type"),
    ("enum_item", "name", "enum load { A }\n", "Definition"),
    ("enum_variant", "name", "enum E { load }\n", "Definition"),
    ("extern_crate_declaration", "alias", "extern crate l as load;\n", "Import"),
    ("extern_crate_declaration", "name", "extern crate load as l;\n", "Import"),
    ("field_declaration", "name", "struct S { load: T }\n", "Definition"),
    ("field_expression", "field", "fn f() { x.load; x.load() }\n", "Field Call"),
    ("field_initializer", "field", "fn f() { S { load: load } }\n", "Field Value"),
    ("field_pattern", "name", "fn f() { let S { load } = s; load() }\n", "Field Local"),
    ("field_pattern", "name", "fn f() { let S { load: x } = s; load() }\n", "Field Call"),
    ("field_pattern", "pattern", "fn f() { let S { x: load } = s; load() }\n", "Local Local"),
    ("for_expression", "pattern", "fn f() { for load in load() { load() } load() }\n", "Local Call Local Call"),
    ("function_item", "name", "fn load() { load() }\n", "Definition Call"),
    ("function_signature_item", "name", "trait T { fn load(); }\n", "Definition"),
    ("function_type", "trait", "fn f(x: load(u8) -> u8) {}\n", "Type"),
    ("generic_function", "function", "fn f() { load::<T>() }\n", "Call"),
    ("generic_pattern", "", "fn f(k: K) { match k { load::<T> => 1, _ => 2 } }\n", "Match"),
    ("generic_type", "type", "fn f(x: load<T>) {}\n", "Type"),
    ("generic_type_with_turbofish", "type", "fn f() { load::<T> { x: 1 } }\n", "Construct"),
    ("impl_item", "trait", "impl load for X {}\n", "Implements"),
    ("label", "", "fn f() { 'load: loop { break 'load } }\n", "Local Local"),
    ("let_condition", "pattern", "fn f() { if let load = load() { load() } else { load() } load() }\n", "Local Call Local Call Call"),
    ("let_condition", "pattern", "fn f(k: K) { match k { 1 if let load = load() => load(), _ => load() } }\n", "Local Call Local Call"),
    ("let_declaration", "pattern", "fn f() { load(); let load = load(); load(); g(|| load()); fn g() { load() } load!(1); assert!(load()) }\n", "Call Local Call Local Local Call Call Local"),
    ("let_declaration", "pattern", "fn f() { { let load = 1; load() } let Some(load) = load() else { load() }; load() }\n", "Local Local Local Call Call Local"),
    ("lifetime", "", "fn f(x: &'load T) { load() }\n", "Local Call"),
    ("macro_definition", "name", "macro_rules! load { () => {} }\n", "Definition"),
    ("macro_invocation", "macro", "fn f() { load!(1) }\n", "Call"),
    ("match_pattern", "", "fn f(k: K) { match k { load => load(), } load() }\n", "Local Local Call"),
    ("mod_item", "name", "mod load { }\n", "Definition"),
    ("mut_pattern", "", "fn f(k: K) { match k { mut load => load() } }\n", "Local Local"),
    ("or_pattern", "", "fn f(k: K) { match k { load | 1 => load(), _ => load() } }\n", "Local Local Call"),
    ("parameter", "pattern", "fn f(mut load: T) { load() }\n", "Local Local"),
    ("parameter", "pattern", "fn f(load: T) -> [u8; load] { load() } fn g() { load() }\n", "Local Value Local Call"),
    ("parameter", "pattern", "fn f(x: fn(load: T) -> T) { load() } trait Q { fn g(load: T); }\n", "Local Call Local"),
    ("range_pattern", "left", "fn f(k: K) { match k { load..=2 => 1, _ => 2 } }\n", "Match"),
    ("range_pattern", "right", "fn f(k: K) { match k { 1..=load => 1, _ => 2 } }\n", "Match"),
    ("ref_pattern", "", "fn f() { let ref load = x; load() }\n", "Local Local"),
    ("reference_pattern", "", "fn f(&load: &T) { load() }\n", "Local Local"),
    ("scoped_identifier", "name", "fn f() { x::load() }\n", "Call"),
    ("scoped_identifier", "path", "fn f() { load::x() }\n", "Call"),
    ("scoped_type_identifier", "name", "fn f(x: y::load) {}\n", "Type"),
    ("scoped_type_identifier", "path", "fn f(x: load::Y) {}\n", "Value"),
    ("scoped_use_list", "path", "use load::{a};\n", "Import"),
    ("shorthand_field_initializer", "", "fn f() { let load = 1; S { load } }\n", "Local Field"),
    ("slice_pattern", "", "fn f() { let [load, 1] = x; load() }\n", "Local Local"),
    ("static_item", "name", "static load: T = 1;\n", "Definition"),
    ("struct_expression", "name", "fn f() { load { x: 1 } }\n", "Construct"),
    ("struct_item", "name", "struct load;\n", "Definition"),
    ("struct_pattern", "type", "fn f() { let load { x } = y; load() }\n", "Match Call"),
    ("token_repetition", "", "macro_rules! m { () => { $(load)* } }\n", "Value"),
    ("token_repetition_pattern", "", "macro_rules! m { ($(load)*) => {} }\n", "Value?"),
    ("token_tree", "", "fn f() { m!(load) }\n", "Value"),
    ("token_tree_pattern", "", "macro_rules! m { (load) => {} }\n", "Value?"),
    ("trait_item", "name", "trait load {}\n", "Definition"),
    ("tuple_pattern", "", "fn f(k: K) { match k { (load, 1) | (1, load) => load(), _ => load() } }\n", "Local Local Local Call"),
    ("tuple_pattern", "", "fn f() { let (load, x) = y; load() }\n", "Local Local"),
    ("tuple_struct_pattern", "", "fn f() { if let Some(load) = load() && load() { load() } while let Some(load) = load() { load() } }\n", "Local Call Local Local Local Call Local"),
    ("tuple_struct_pattern", "", "fn f() { let S(load) = y; load() }\n", "Local Local"),
    ("tuple_struct_pattern", "type", "fn f() { let load(x) = y; load() }\n", "Match Call"),
    ("type_binding", "name", "fn f(x: impl T<load = u8>) {}\n", "Type?"),
    ("type_item", "name", "type load = u8;\n", "Definition"),
    ("type_parameter", "name", "fn f<load>(x: load) -> load {} fn g(x: load) {}\n", "Local Local Local Type"),
    ("type_parameter", "name", "impl<load> S<load> { fn g(x: load) {} }\n", "Local Local Local"),
    ("union_item", "name", "union load { a: u8 }\n", "Definition"),
    ("use_as_clause", "alias", "use x as load;\n", "Import"),
    ("use_as_clause", "path", "use load as x;\n", "Import Import"),
    ("use_bounds", "", "fn f() -> impl T + use<load> {}\n", "Type"),
    ("use_declaration", "argument", "use load;\n", "Import"),
    ("use_list", "", "use a::{load};\n", "Import"),
    ("use_wildcard", "", "use load::*;\n", "Import"),
    ("variadic_parameter", "pattern", "unsafe extern fn f(load: ...) { load() }\n", "Local Local"),
    ("visibility_modifier", "", "pub(in load) fn f() {}\n", "Value?"),
    ("where_predicate", "left", "fn f() where load: T {}\n", "Type"),
];

const PYTHON_NAMES: Names = &[
    ("aliased_import", "alias", "import x as load\n", "Import"),
    ("as_pattern", "", "match k:\n    case 1 as load: load()\n", "Definition Call"),
    ("as_pattern", "", "with load as x: load()\n", "Value Call"),
    ("as_pattern", "", "def f(k):\n    match k:\n        case 1 as load: load()\ndef g(): load()\n", "Local Local Call"),
    ("as_pattern_target", "", "def f():\n    with x as load: load()\n    load()\n", "Local Local Local"),
    ("as_pattern_target", "", "def f():\n    try: x\n    except E as load: load()\n", "Local Local"),
    ("assignment", "left", "load = 1\ndef f(): load()\n", "Definition Call"),
    ("assignment", "left", "def f():\n    load()\n    load = 1\n    def g(): load()\ndef h(): load()\n", "Local Local Local Call"),
    ("assignment", "left", "def f():\n    global load\n    load = 1\n    load()\n", "Value Definition Call"),
    ("assignment", "left", "def f():\n    load = 1\n    def g():\n        nonlocal load\n        load = 2\n    load()\n", "Local Local Local Local"),
    ("assignment", "left", "class A:\n    load = 1\n    def f(self): load()\n", "Definition Call"),
    ("attribute", "attribute", "x.load()\n", "Call"),
    ("attribute", "object", "def f(x: load.T): pass\n", "Value"),
    ("augmented_assignment", "left", "def f():\n    load += 1\n    load()\n", "Local Local"),
    ("class_definition", "name", "class load: pass\n", "Definition"),
    ("default_parameter", "name", "def f(a=load, load=load): load()\nload()\n", "Value Local Value Local Call"),
    ("dictionary_splat_pattern", "", "def f(**load): load()\n", "Local Local"),
    ("dotted_name", "", "import load as x\n", "Import Import"),
    ("dotted_name", "", "def f(k):\n    match k:\n        case load: load()\n", "Local Local"),
    ("dotted_name", "", "def f(k):\n    match k:\n        case load(): load()\n", "Match Call"),
    ("dotted_name", "", "def f(k):\n    match k:\n        case {load.a: 1}: load()\n", "Match Call"),
    ("dotted_name", "", "def f(k):\n    match k:\n        case {\"a\": load}: load()\n", "Local Local"),
    ("dotted_name", "", "def f(k):\n    match k:\n        case load.A: load()\n", "Match Call"),
    ("dotted_name", "", "from __future__ import load\n", "Import"),
    ("dotted_name", "", "from load import x\n", "Import"),
    ("dotted_name", "", "from x import load\n", "Import"),
    ("dotted_name", "", "import load\n", "Import"),
    ("dotted_name", "", "def f(k):\n    match k:\n        case A(x=load): load()\n", "Local Local"),
    ("dotted_name", "", "def f(k):\n    match k:\n        case [load, 1]: load()\n", "Local Local"),
    ("dotted_name", "", "from .load import x\n", "Import"),
    ("dotted_name", "", "def f(k):\n    match k:\n        case (load, 1): load()\n", "Local Local"),
    ("dotted_name", "", "def f(k):\n    match k:\n        case 1 | load: load()\n", "Local Local"),
    ("exec_statement", "code", "exec load\n", "Value"),
    ("for_in_clause", "left", "def f(): [load for load in load() if load]; load()\n", "Local Local Call Local Call"),
    ("for_in_clause", "left", "def f(): [load for x in load() for load in load(x)]\n", "Local Call Local Local"),
    ("for_statement", "left", "def f():\n    for load in x: load()\n    load()\n", "Local Local Local"),
    ("function_definition", "name", "def load(): load()\n", "Definition Call"),
    ("generic_type", "", "def f(x: load[int]): pass\n", "Type"),
    ("global_statement", "", "def f():\n    global load\n    load()\n", "Value Call"),
    ("keyword_argument", "name", "f(load=load)\n", "Field Value"),
    ("keyword_pattern", "", "def f(k):\n    match k:\n        case A(load=1): load()\n", "Field Call"),
    ("lambda_parameters", "", "lambda load: load()\nload()\n", "Local Local Call"),
    ("list_pattern", "", "def f():\n    [load, x] = y; load()\n", "Local Local"),
    ("list_splat", "", "f(*load)\n", "Value"),
    ("list_splat_pattern", "", "def f(*load): load()\n", "Local Local"),
    ("member_type", "", "def f(x: A[int].load): pass\n", "Type"),
    ("named_expression", "name", "def f():\n    if (load := 1): load()\n", "Local Local"),
    ("nonlocal_statement", "", "def f():\n    load = 1\n    def g():\n        nonlocal load\n", "Local Local"),
    ("parameters", "", "def f(load): load()\ndef g(): load()\n", "Local Local Call"),
    ("pattern_list", "", "def f():\n    load, x = y; load()\n", "Local Local"),
    ("splat_pattern", "", "def f(k):\n    match k:\n        case [*load]: load()\n", "Local Local"),
    ("splat_pattern", "", "def f(k):\n    match k:\n        case {\"a\": 1, **load}: load()\n", "Local Local"),
    ("splat_type", "", "def f(*a: *load): pass\n", "Type"),
    ("tuple_pattern", "", "def f():\n    (load, x) = y; load()\n", "Local Local"),
    ("type", "", "type load = int\nx: load\n", "Definition Type"),
    ("type", "", "def f[load](x: load): pass\ndef g(x: load): pass\n", "Local Local Type"),
    ("type", "", "class A[load: int](B): x: load\n", "Local Local"),
    ("type", "", "def f(x: list[load]): pass\n", "Type"),
    ("typed_default_parameter", "name", "def f(load: T = load): load()\n", "Local Value Local"),
    ("typed_parameter", "", "def f(load: load): load()\n", "Local Type Local"),
];

const GO_NAMES: Names = &[
    (
        "break_statement",
        "",
        "package a\nfunc f() { load: for { break load } }\n",
        "Local Local",
    ),
    (
        "composite_literal",
        "type",
        "package a\nfunc f() { g(load{}) }\n",
        "Construct",
    ),
    (
        "const_spec",
        "name",
        "package a\nconst load = 1\n",
        "Definition",
    ),
    (
        "const_spec",
        "name",
        "package a\nfunc f() { load(); const load = 1; load() }\n",
        "Call Local Local",
    ),
    (
        "continue_statement",
        "",
        "package a\nfunc f() { load: for { continue load } }\n",
        "Local Local",
    ),
    (
        "expression_list",
        "",
        "package a\nfunc f() { for load := range load() { load() }; load() }\n",
        "Local Call Local Call",
    ),
    (
        "expression_list",
        "",
        "package a\nfunc f() { for load = range x { load() } }\n",
        "Value Call",
    ),
    (
        "expression_list",
        "",
        "package a\nfunc f() { select { case load := <-load(): load(); case <-x: load() } }\n",
        "Local Call Local Call",
    ),
    (
        "expression_list",
        "",
        "package a\nfunc f() { select { case load = <-x: load() } }\n",
        "Value Call",
    ),
    (
        "expression_list",
        "",
        "package a\nfunc f() { load := load(); load() }\n",
        "Local Call Local",
    ),
    (
        "expression_list",
        "",
        "package a\nfunc f() { if load := load(); load() { load() } else { load() }; load() }\n",
        "Local Call Local Local Local Call",
    ),
    (
        "expression_list",
        "",
        "package a\nfunc f() { switch load := x; load { case 1: load() }; load() }\n",
        "Local Local Local Call",
    ),
    (
        "expression_list",
        "",
        "package a\nfunc f() { switch x { case 1: load := 1; load(); case 2: load() } }\n",
        "Local Local Call",
    ),
    (
        "expression_list",
        "",
        "package a\nfunc f() { for load := 0; load < 1; load++ { load() }; load() }\n",
        "Local Local Local Local Call",
    ),
    (
        "expression_list",
        "",
        "package a\nfunc f() { switch load := load.(type) { case T: load() }; load() }\n",
        "Local Value Local Call",
    ),
    (
        "field_declaration",
        "name",
        "package a\ntype S struct { load int }\n",
        "Definition",
    ),
    (
        "field_declaration",
        "type",
        "package a\ntype S struct { load }\n",
        "Implements",
    ),
    (
        "function_declaration",
        "name",
        "package a\nfunc load() { load() }\n",
        "Definition Call",
    ),
    (
        "generic_type",
        "type",
        "package a\nfunc f(x load[int]) {}\n",
        "Type",
    ),
    (
        "goto_statement",
        "",
        "package a\nfunc f() { load: goto load }\n",
        "Local Local",
    ),
    (
        "import_spec",
        "name",
        "package a\nimport load \"x\"\n",
        "Import",
    ),
    (
        "labeled_statement",
        "label",
        "package a\nfunc f() { load: for { break load } }\n",
        "Local Local",
    ),
    (
        "method_declaration",
        "name",
        "package a\nfunc (s *S) load() { load() }\n",
        "Definition Call",
    ),
    (
        "method_elem",
        "name",
        "package a\ntype I interface { load() }\n",
        "Definition",
    ),
    (
        "package_clause",
        "",
        "package load\nfunc f() { load() }\n",
        "Local Call",
    ),
    (
        "parameter_declaration",
        "name",
        "package a\nfunc f(load T) { load() }\nfunc g() { load() }\n",
        "Local Local Call",
    ),
    (
        "parameter_declaration",
        "name",
        "package a\nfunc (load *S) f() { load() }\n",
        "Local Local",
    ),
    (
        "parameter_declaration",
        "name",
        "package a\nfunc f() (load T, err error) { load() }\n",
        "Local Local",
    ),
    (
        "parameter_declaration",
        "name",
        "package a\nfunc f() (load, map[string][]byte, map[string]error) { load() }\n",
        "Type Call",
    ),
    (
        "parameter_declaration",
        "name",
        "package a\nfunc f() (load, chan int) { load() }\n",
        "Type Call",
    ),
    (
        "parameter_declaration",
        "name",
        "package a\nfunc f(cb func(load, map[load]int) error) { load() }\n",
        "Type Type Call",
    ),
    (
        "parameter_declaration",
        "name",
        "package a\nfunc f(cb func(load int) error) { load() }\n",
        "Local Call",
    ),
    (
        "parameter_declaration",
        "name",
        "package a\ntype I interface { M(load int) }\nfunc g() { load() }\n",
        "Local Call",
    ),
    (
        "parameter_declaration",
        "name",
        "package a\nfunc f() { g(func(load int) { load() }); load() }\n",
        "Local Local Call",
    ),
    (
        "parameter_declaration",
        "type",
        "package a\nfunc f() (load, error) { load() }\n",
        "Type Call",
    ),
    (
        "qualified_type",
        "name",
        "package a\nfunc f(x a.load) {}\n",
        "Type",
    ),
    (
        "qualified_type",
        "package",
        "package a\nfunc f(x load.T) {}\n",
        "Value",
    ),
    (
        "selector_expression",
        "field",
        "package a\nfunc f() { x.load() }\n",
        "Call",
    ),
    (
        "type_alias",
        "name",
        "package a\ntype load = int\n",
        "Definition",
    ),
    (
        "type_parameter_declaration",
        "name",
        "package a\nfunc f[load any](x load) {}\nfunc g(x load) {}\n",
        "Local Local Type",
    ),
    (
        "type_spec",
        "name",
        "package a\ntype load int\n",
        "Definition",
    ),
    (
        "var_spec",
        "name",
        "package a\nvar load = 1\nfunc f() { load() }\n",
        "Definition Call",
    ),
    (
        "var_spec",
        "name",
        "package a\nfunc f() { var (\nload = load()\ny = load()\n)\nload() }\n",
        "Local Call Local Local",
    ),
    (
        "variadic_parameter_declaration",
        "name",
        "package a\nfunc f(load ...T) { load() }\n",
        "Local Local",
    ),
];

const SCRIPT_NAMES: Names = &[
    (
        "abstract_class_declaration",
        "name",
        "abstract class load {}\n",
        "Definition",
    ),
    (
        "abstract_method_signature",
        "name",
        "abstract class A { abstract load(): T }\n",
        "Definition",
    ),
    (
        "ambient_declaration",
        "",
        "declare module.load: T;\n",
        "Value?",
    ),
    (
        "array_pattern",
        "",
        "function f() { const [load] = x; load() }\n",
        "Local Local",
    ),
    (
        "array_pattern",
        "",
        "function f() { [load] = x; load() }\n",
        "Value? Call",
    ),
    (
        "arrow_function",
        "parameter",
        "const f = load => load(); load();\n",
        "Local Local Call",
    ),
    (
        "asserts",
        "",
        "function f(load): asserts load { load() }\n",
        "Local Local Local",
    ),
    (
        "assignment_expression",
        "left",
        "load = 1; load();\n",
        "Value Call",
    ),
    (
        "assignment_pattern",
        "left",
        "function f({ x: load = load }) { load() }\n",
        "Local Local Local",
    ),
    (
        "augmented_assignment_expression",
        "left",
        "load += 1;\n",
        "Value",
    ),
    (
        "break_statement",
        "label",
        "load: for (;;) { break load }\n",
        "Local Local",
    ),
    (
        "catch_clause",
        "parameter",
        "function f() { try {} catch (load) { load() } load() }\n",
        "Local Local Call",
    ),
    (
        "class",
        "name",
        "const x = class load { m() { load() } }; load();\n",
        "Local Local Call",
    ),
    ("class_declaration", "name", "class load {}\n", "Definition"),
    (
        "continue_statement",
        "label",
        "load: for (;;) { continue load }\n",
        "Local Local",
    ),
    ("decorator", "", "@load class A {}\n", "Call"),
    (
        "enum_assignment",
        "name",
        "enum E { load = 1 }\n",
        "Definition",
    ),
    ("enum_body", "name", "enum E { load }\n", "Definition"),
    (
        "enum_declaration",
        "name",
        "enum load { A }\n",
        "Definition",
    ),
    (
        "export_specifier",
        "alias",
        "export { x as load };\n",
        "Import",
    ),
    ("export_specifier", "name", "export { load };\n", "Import"),
    ("export_statement", "", "export = load;\n", "Value"),
    (
        "extends_type_clause",
        "type",
        "interface A extends load {}\n",
        "Implements",
    ),
    (
        "for_in_statement",
        "left",
        "function f() { for (const load of x) { load() } load() }\n",
        "Local Local Call",
    ),
    (
        "for_in_statement",
        "left",
        "function f() { for (var load of x) { load() } load() }\n",
        "Local Local Local",
    ),
    (
        "for_in_statement",
        "left",
        "function f() { for (load of x) { load() } }\n",
        "Value Call",
    ),
    (
        "function_declaration",
        "name",
        "function load() { load() }\n",
        "Definition Call",
    ),
    (
        "function_expression",
        "name",
        "const x = function load() { load() }; load();\n",
        "Local Local Call",
    ),
    (
        "function_signature",
        "name",
        "declare function load(): T;\n",
        "Definition",
    ),
    (
        "generator_function",
        "name",
        "const x = function* load() { load() }; load();\n",
        "Local Local Call",
    ),
    (
        "generator_function_declaration",
        "name",
        "function* load() {}\n",
        "Definition",
    ),
    ("generic_type", "name", "let x: load<T>;\n", "Type"),
    ("import_alias", "", "import load = a.b;\n", "Import"),
    ("import_clause", "", "import load from 'x';\n", "Import"),
    (
        "import_require_clause",
        "",
        "import load = require('x');\n",
        "Import",
    ),
    (
        "import_specifier",
        "alias",
        "import { x as load } from 'x';\n",
        "Import",
    ),
    (
        "import_specifier",
        "name",
        "import { load } from 'x';\n",
        "Import",
    ),
    (
        "index_signature",
        "name",
        "function f(x: { [load: string]: T }) { load() }\n",
        "Local Call",
    ),
    (
        "index_signature",
        "name",
        "interface A { [load: string]: T }\nload();\n",
        "Local Call",
    ),
    (
        "infer_type",
        "",
        "type A<T> = T extends infer load ? load : T; let x: load;\n",
        "Local Local Type",
    ),
    (
        "instantiation_expression",
        "",
        "const x = load<T>;\n",
        "Value",
    ),
    (
        "instantiation_expression",
        "function",
        "let x: typeof load<T>;\n",
        "Type",
    ),
    (
        "interface_declaration",
        "name",
        "interface load {}\n",
        "Definition",
    ),
    (
        "internal_module",
        "name",
        "namespace load {}\n",
        "Definition",
    ),
    ("jsx_attribute", "", "const x = <a load={1} />;\n", "Field"),
    (
        "jsx_closing_element",
        "name",
        "const x = <load></load>;\n",
        "Construct Value",
    ),
    ("jsx_namespace_name", "", "const x = <load:b />;\n", "Value"),
    (
        "jsx_opening_element",
        "name",
        "const x = <load>1</load>;\n",
        "Construct Value",
    ),
    (
        "jsx_self_closing_element",
        "name",
        "const x = <load />;\n",
        "Construct",
    ),
    (
        "labeled_statement",
        "label",
        "load: for (;;) { load() }\n",
        "Local Call",
    ),
    (
        "mapped_type_clause",
        "name",
        "type A = { [load in K]: load }; let x: load;\n",
        "Local Local Type",
    ),
    ("member_expression", "property", "x.load();\n", "Call"),
    (
        "method_definition",
        "name",
        "class A { load() { load() } }\n",
        "Definition Call",
    ),
    (
        "method_signature",
        "name",
        "interface A { load(): T }\n",
        "Definition",
    ),
    ("module", "name", "module load {}\n", "Definition"),
    (
        "namespace_export",
        "",
        "export * as load from 'x';\n",
        "Import",
    ),
    (
        "namespace_import",
        "",
        "import * as load from 'x';\n",
        "Import",
    ),
    (
        "nested_identifier",
        "object",
        "import a = load.x;\n",
        "Import",
    ),
    (
        "nested_identifier",
        "property",
        "import a = x.load;\n",
        "Import",
    ),
    (
        "nested_type_identifier",
        "module",
        "let x: load.T;\n",
        "Value",
    ),
    ("nested_type_identifier", "name", "let x: a.load;\n", "Type"),
    (
        "object",
        "",
        "const x = { load }; function f(load) { return { load } }\n",
        "Value Local Local",
    ),
    (
        "object_assignment_pattern",
        "left",
        "function f() { const { load = 1 } = x; load() }\n",
        "Local Local",
    ),
    (
        "object_pattern",
        "",
        "function f() { const { load } = x; load() }\n",
        "Local Local",
    ),
    (
        "object_pattern",
        "",
        "function f() { ({ load } = x); load() }\n",
        "Value? Call",
    ),
    (
        "optional_parameter",
        "name",
        "function f(x: [load?: T]) { load() }\n",
        "Local Call",
    ),
    (
        "optional_parameter",
        "pattern",
        "function f(load?: T) { load() }\n",
        "Local Local",
    ),
    ("pair", "key", "const x = { load: 1 };\n", "Field"),
    (
        "pair_pattern",
        "key",
        "function f() { const { load: x } = y; load() }\n",
        "Field Call",
    ),
    (
        "pair_pattern",
        "value",
        "function f() { const { x: load } = y; load() }\n",
        "Local Local",
    ),
    ("parenthesized_expression", "", "(load)();\n", "Value"),
    (
        "property_signature",
        "name",
        "interface A { load: T }\n",
        "Definition",
    ),
    (
        "public_field_definition",
        "name",
        "class A { load = load }\n",
        "Definition Value",
    ),
    (
        "required_parameter",
        "name",
        "function f(x: [load: T]) { load() }\n",
        "Local Call",
    ),
    (
        "required_parameter",
        "pattern",
        "function f(load: T, x = load) { load() }\nload();\n",
        "Local Local Local Call",
    ),
    (
        "required_parameter",
        "pattern",
        "function f(cb: (load: T) => void) { load() }\n",
        "Local Call",
    ),
    (
        "required_parameter",
        "pattern",
        "interface A { m(load: T): U; (load: T): U; new (load: T): U }\nload();\n",
        "Local Local Local Call",
    ),
    (
        "rest_pattern",
        "",
        "function f(...load) { load() }\n",
        "Local Local",
    ),
    (
        "type_alias_declaration",
        "name",
        "type load = T;\n",
        "Definition",
    ),
    (
        "type_parameter",
        "name",
        "function f<load>(x: load) {}\nlet x: load;\n",
        "Local Local Type",
    ),
    (
        "type_predicate",
        "name",
        "function f(load): load is T {}\n",
        "Local Local",
    ),
    ("type_query", "", "let x: typeof load;\n", "Type"),
    (
        "variable_declarator",
        "name",
        "const load = 1; load();\n",
        "Definition Call",
    ),
    (
        "variable_declarator",
        "name",
        "function f() { load(); { const g = () => load(); const load = 1; } load() }\n",
        "Call Local Local Call",
    ),
    (
        "variable_declarator",
        "name",
        "function f() { { var load = 1; } load() }\nload();\n",
        "Local Local Call",
    ),
    (
        "variable_declarator",
        "name",
        "function f() { switch (k) { case 1: let load = 1; default: load() } load() }\n",
        "Local Local Call",
    ),
    (
        "variable_declarator",
        "name",
        "function f() { for (let load = 0; load < 1; load++) { load() } load() }\n",
        "Local Local Local Local Call",
    ),
    (
        "variable_declarator",
        "name",
        "namespace N { export const load = 1; load() }\n",
        "Definition Call",
    ),
];

const C_NAMES: Names = &[
    (
        "argument_list",
        "",
        "void f(void) __attribute__((load));\n",
        "Value",
    ),
    (
        "array_declarator",
        "declarator",
        "void f(void) { int load[3]; load(); }\n",
        "Local Local",
    ),
    (
        "assignment_expression",
        "left",
        "void f(void) { load = 1; }\n",
        "Value",
    ),
    ("attribute", "name", "[[load]] int x;\n", "Value?"),
    ("attribute", "prefix", "[[load::y]] int x;\n", "Value?"),
    (
        "attributed_declarator",
        "",
        "void f(void) { int load [[x]]; load(); }\n",
        "Local Local",
    ),
    (
        "concatenated_string",
        "",
        "char *x = \"a\" load;\n",
        "Value",
    ),
    (
        "declaration",
        "declarator",
        "int load; void f(void) { load(); }\n",
        "Definition Call",
    ),
    (
        "declaration",
        "declarator",
        "void f(void) { load(); { int load; load(); } load(); }\n",
        "Call Local Local Call",
    ),
    (
        "declaration",
        "declarator",
        "void f(void) { extern int load; load(); }\n",
        "Definition Call",
    ),
    (
        "declaration",
        "declarator",
        "int f(load) int load; { load(); }\n",
        "Local Local Local",
    ),
    (
        "enum_specifier",
        "name",
        "enum load { A }; enum load x;\n",
        "Definition Type",
    ),
    ("enumerator", "name", "enum E { load };\n", "Definition"),
    (
        "field_declaration",
        "declarator",
        "struct S { int load; };\n",
        "Definition",
    ),
    (
        "field_designator",
        "",
        "struct S s = { .load = 1 };\n",
        "Field",
    ),
    (
        "field_expression",
        "field",
        "void f(void) { x->load; }\n",
        "Field",
    ),
    (
        "function_declarator",
        "",
        "int f(int x) load { load(); }\n",
        "Value? Call",
    ),
    (
        "function_declarator",
        "declarator",
        "int load(int); int load(int x) { return load(1); }\n",
        "Definition Definition Call",
    ),
    (
        "function_definition",
        "declarator",
        "int load { return 1; }\n",
        "Value",
    ),
    (
        "gnu_asm_goto_list",
        "label",
        "void f(void) { asm goto(\"\" : : : : load); }\n",
        "Value?",
    ),
    (
        "gnu_asm_input_operand",
        "symbol",
        "void f(void) { asm(\"\" : : [load] \"r\" (x)); }\n",
        "Value?",
    ),
    (
        "gnu_asm_output_operand",
        "symbol",
        "void f(void) { asm(\"\" : [load] \"=r\" (x)); }\n",
        "Value?",
    ),
    (
        "goto_statement",
        "label",
        "void f(void) { load: goto load; }\n",
        "Local Local",
    ),
    (
        "init_declarator",
        "declarator",
        "void f(void) { for (int load = 0; load < 1; load++) { load(); } load(); }\n",
        "Local Local Local Local Call",
    ),
    (
        "init_declarator",
        "declarator",
        "void f(void) { int load = 1; load(); }\n",
        "Local Local",
    ),
    (
        "initializer_pair",
        "designator",
        "struct S s = { load: 1 };\n",
        "Field",
    ),
    (
        "labeled_statement",
        "label",
        "void f(void) { load: load(); }\n",
        "Local Call",
    ),
    ("macro_type_specifier", "name", "load(int) x;\n", "Value?"),
    (
        "ms_declspec_modifier",
        "",
        "__declspec(load) int x;\n",
        "Value?",
    ),
    (
        "offsetof_expression",
        "member",
        "int x = offsetof(struct S, load);\n",
        "Field",
    ),
    (
        "parameter_declaration",
        "declarator",
        "int f(int load) { load(); } int g(void) { load(); }\n",
        "Local Local Call",
    ),
    (
        "parameter_declaration",
        "declarator",
        "int f(int load); int g(void) { load(); }\n",
        "Local Call",
    ),
    (
        "parameter_declaration",
        "declarator",
        "void f(void (*cb)(int load)) { load(); }\n",
        "Local Call",
    ),
    (
        "parameter_list",
        "",
        "int f(load) { load(); }\n",
        "Local Local",
    ),
    (
        "parenthesized_declarator",
        "",
        "int (load)(int x) { return load(1); }\n",
        "Definition Call",
    ),
    (
        "parenthesized_declarator",
        "",
        "void f(void) { int (load); load(); }\n",
        "Local Local",
    ),
    (
        "pointer_declarator",
        "declarator",
        "struct S { int (*load)(int x); };\n",
        "Definition",
    ),
    (
        "pointer_declarator",
        "declarator",
        "void f(void) { int (*load)(int x); load(); }\n",
        "Local Local",
    ),
    (
        "pointer_declarator",
        "declarator",
        "void f(void) { int *load; load(); }\n",
        "Local Local",
    ),
    (
        "pointer_declarator",
        "declarator",
        "typedef int (*load)(int);\n",
        "Definition",
    ),
    ("preproc_def", "name", "#define load 1\n", "Definition"),
    (
        "preproc_defined",
        "",
        "#if defined(load)\n#endif\n",
        "Value?",
    ),
    (
        "preproc_elif",
        "condition",
        "#if A\n#elif load\n#endif\n",
        "Value?",
    ),
    (
        "preproc_elifdef",
        "name",
        "#ifdef A\n#elifdef load\n#endif\n",
        "Value?",
    ),
    (
        "preproc_function_def",
        "name",
        "#define load(x) x\n",
        "Definition",
    ),
    ("preproc_if", "condition", "#if load\n#endif\n", "Value?"),
    ("preproc_ifdef", "name", "#ifdef load\n#endif\n", "Value?"),
    ("preproc_include", "path", "#include load\n", "Import"),
    (
        "preproc_params",
        "",
        "#define M(load) load(1)\nint x = load(1);\n",
        "Local Local Call",
    ),
    ("sized_type_specifier", "type", "unsigned load x;\n", "Type"),
    (
        "struct_specifier",
        "name",
        "struct load { int a; }; struct load x;\n",
        "Definition Type",
    ),
    (
        "type_definition",
        "declarator",
        "typedef int load;\n",
        "Definition",
    ),
    (
        "union_specifier",
        "name",
        "union load { int a; };\n",
        "Definition",
    ),
];

/// The place of a name in the grammar (the node and its field), a source with the name `load`
/// there, and what each `load` is. `?` marks a place that says nothing of what the name means.
type Names = &'static [(&'static str, &'static str, &'static str, &'static str)];

/// The kinds of nodes that are a name, and those that stand for one.
const NAMES: [&str; 15] = [
    "_declarator",
    "_field_declarator",
    "_pattern",
    "_type_declarator",
    "field_identifier",
    "identifier",
    "label_name",
    "package_identifier",
    "pattern",
    "property_identifier",
    "shorthand_field_identifier",
    "shorthand_property_identifier",
    "shorthand_property_identifier_pattern",
    "statement_identifier",
    "type_identifier",
];

/// Review rounds 2 and 3: a place was said to mean something else because the parser took a type
/// for a variable, or a variable to be known where it is not.
// verifies: AIRA-433
#[test]
fn every_place_of_a_name_in_the_grammars_is_a_binding_or_a_use() {
    for (extension, names) in [
        ("rs", RUST_NAMES),
        ("py", PYTHON_NAMES),
        ("go", GO_NAMES),
        ("tsx", SCRIPT_NAMES),
        ("c", C_NAMES),
    ] {
        let registry = ParserRegistry::new();
        let path = format!("a.{extension}");
        for (kind, field, source, expected) in names {
            let mut has_place = false;
            walk(extension, source, &mut |parent, own, node| {
                has_place |= (parent.kind(), own) == (*kind, *field)
                    && node.child_count() == 0
                    && &source[node.byte_range()] == "load";
            });
            assert!(has_place, "no name in {kind}/{field} in\n{source}");
            let extractor = registry.extractor_for_path(&path).unwrap();
            let (_, uses) = extractor.parse_uses(&path, source, "load").unwrap();
            let show = |own: &intel_parse::NameUse| {
                let is_unclear = own.is_unclear && own.kind != UseKind::Local;
                format!("{:?}{}", own.kind, if is_unclear { "?" } else { "" })
            };
            let found: Vec<String> = uses.iter().map(show).collect();
            assert_eq!(found.join(" "), *expected, "{kind}/{field} in\n{source}");
        }

        let listed: BTreeSet<(&str, &str)> = names.iter().map(|own| (own.0, own.1)).collect();
        let mut missing = Vec::new();
        for node in grammar(extension) {
            let kind = node["type"].as_str().unwrap();
            if node["named"] != true || node["subtypes"].is_array() {
                continue;
            }
            let fields = node["fields"].as_object().into_iter().flatten();
            let fields = fields.map(|(field, own)| (field.as_str(), own));
            for (field, own) in fields.chain([("", &node["children"])]) {
                let has_name = types(own).iter().any(|own| NAMES.contains(&own.as_str()));
                if has_name && !listed.contains(&(kind, field)) {
                    missing.push(format!("{kind}/{field}"));
                }
            }
        }
        assert!(
            missing.is_empty(),
            "no place of {extension} for {missing:?}"
        );
    }
}

/// What the parser cannot read is no use that is known, and no binding.
// verifies: AIRA-433
#[test]
fn a_name_in_a_syntax_error_says_nothing() {
    for (path, source) in [
        ("a.rs", "fn f() { let ( load ] ; }\n"),
        ("a.py", "def f(:\n    load $ 1\n"),
        ("a.ts", "function f( { load load\n"),
    ] {
        let registry = ParserRegistry::new();
        let extractor = registry.extractor_for_path(path).unwrap();
        let (_, uses) = extractor.parse_uses(path, source, "load").unwrap();
        for own in &uses {
            assert!(own.is_unclear, "{own:?} in {source}");
        }
    }
}
