//! Native `tree-sitter` extractors for Python, JavaScript, TypeScript/TSX,
//! Rust, Go, and C.

use std::collections::HashSet;

use intel_proto::{
    edge_kind, CitationsConfig, EdgeConfidence, EdgeRecord, SymbolKind, SymbolRecord,
};
use tree_sitter::{Language, Node, Parser};

use crate::citations::CitationExtractor;
use crate::{LanguageExtractor, ParseError, ParsedFile};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SupportedLanguage {
    Python,
    JavaScript,
    TypeScript,
    Tsx,
    Rust,
    Go,
    C,
}

impl SupportedLanguage {
    pub fn name(self) -> &'static str {
        match self {
            Self::Python => "python",
            Self::JavaScript => "javascript",
            Self::TypeScript | Self::Tsx => "typescript",
            Self::Rust => "rust",
            Self::Go => "go",
            Self::C => "c",
        }
    }

    pub fn extensions(self) -> &'static [&'static str] {
        match self {
            Self::Python => &["py", "pyi"],
            Self::JavaScript => &["js", "mjs", "cjs", "jsx"],
            Self::TypeScript => &["ts", "mts", "cts"],
            Self::Tsx => &["tsx"],
            Self::Rust => &["rs"],
            Self::Go => &["go"],
            Self::C => &["c", "h"],
        }
    }

    fn ts_language(self) -> Language {
        match self {
            Self::Python => tree_sitter_python::LANGUAGE.into(),
            Self::JavaScript => tree_sitter_javascript::LANGUAGE.into(),
            Self::TypeScript => tree_sitter_typescript::LANGUAGE_TYPESCRIPT.into(),
            Self::Tsx => tree_sitter_typescript::LANGUAGE_TSX.into(),
            Self::Rust => tree_sitter_rust::LANGUAGE.into(),
            Self::Go => tree_sitter_go::LANGUAGE.into(),
            Self::C => tree_sitter_c::LANGUAGE.into(),
        }
    }
}

/// Tree-sitter backed [`LanguageExtractor`] for one [`SupportedLanguage`].
#[derive(Debug, Clone)]
pub struct TreeSitterExtractor {
    lang: SupportedLanguage,
    citations: CitationExtractor,
}

impl TreeSitterExtractor {
    pub fn new(lang: SupportedLanguage) -> Self {
        Self {
            lang,
            citations: CitationExtractor::default(),
        }
    }

    pub fn with_citations(
        lang: SupportedLanguage,
        cfg: &CitationsConfig,
    ) -> Result<Self, ParseError> {
        Ok(Self {
            lang,
            citations: CitationExtractor::from_config(cfg)?,
        })
    }
}

impl LanguageExtractor for TreeSitterExtractor {
    fn language(&self) -> &'static str {
        self.lang.name()
    }

    fn extensions(&self) -> &'static [&'static str] {
        self.lang.extensions()
    }

    fn parse_source(
        &self,
        path: &str,
        source: &str,
        blob_sha: Option<&str>,
    ) -> Result<ParsedFile, ParseError> {
        let mut parser = Parser::new();
        parser
            .set_language(&self.lang.ts_language())
            .map_err(|e| ParseError::Syntax {
                path: path.to_string(),
                message: format!("failed to load tree-sitter language: {e}"),
            })?;

        let tree = parser
            .parse(source, None)
            .ok_or_else(|| ParseError::Syntax {
                path: path.to_string(),
                message: "tree-sitter returned no parse tree".to_string(),
            })?;

        let mut ctx = ExtractCtx::new(path, source, self.lang, blob_sha);
        let root = tree.root_node();

        match self.lang {
            SupportedLanguage::Python => ctx.walk_python(root, None, None),
            SupportedLanguage::JavaScript
            | SupportedLanguage::TypeScript
            | SupportedLanguage::Tsx => ctx.walk_js_ts(root, None, None),
            SupportedLanguage::Rust => ctx.walk_rust(root, None, None, false),
            SupportedLanguage::Go => ctx.walk_go(root, None),
            SupportedLanguage::C => ctx.walk_c(root, None),
        }

        let (citations, mut citation_edges) = self.citations.extract(path, source, &ctx.symbols);
        ctx.edges.append(&mut citation_edges);

        Ok(ParsedFile {
            path: path.to_string(),
            language: self.lang.name().to_string(),
            blob_sha: blob_sha.map(ToString::to_string),
            symbols: ctx.symbols,
            edges: ctx.edges,
            citations,
        })
    }
}

struct ExtractCtx<'a> {
    path: &'a str,
    bytes: &'a [u8],
    lang: SupportedLanguage,
    blob_sha: Option<String>,
    file_is_test: bool,
    symbols: Vec<SymbolRecord>,
    edges: Vec<EdgeRecord>,
    seen_ids: HashSet<String>,
}

impl<'a> ExtractCtx<'a> {
    fn new(
        path: &'a str,
        source: &'a str,
        lang: SupportedLanguage,
        blob_sha: Option<&str>,
    ) -> Self {
        Self {
            path,
            bytes: source.as_bytes(),
            lang,
            blob_sha: blob_sha.map(ToString::to_string),
            file_is_test: is_test_path(path),
            symbols: Vec::new(),
            edges: Vec::new(),
            seen_ids: HashSet::new(),
        }
    }

    fn text(&self, node: Node<'_>) -> &str {
        node.utf8_text(self.bytes).unwrap_or("")
    }

    fn line_span(&self, node: Node<'_>) -> (u32, u32) {
        let start = (node.start_position().row + 1) as u32;
        let end_pos = node.end_position();
        let mut end = (end_pos.row + 1) as u32;
        if end_pos.column == 0 && end > start {
            end -= 1;
        }
        (start, end)
    }

    fn first_line_signature(&self, node: Node<'_>, prefix: Option<&str>) -> Option<String> {
        let raw = self.text(node);
        let first = raw.lines().next()?.trim();
        let trimmed = first.trim_end_matches('{').trim_end_matches(':').trim();
        let sig = if let Some(pref) = prefix.filter(|p| !p.is_empty()) {
            format!("{pref} {trimmed}")
        } else {
            trimmed.to_string()
        };
        if sig.is_empty() {
            None
        } else if sig.len() > 240 {
            Some(sig.chars().take(240).collect())
        } else {
            Some(sig)
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn push_symbol(
        &mut self,
        name: String,
        qualified_name: String,
        kind: SymbolKind,
        start_line: u32,
        end_line: u32,
        signature: Option<String>,
        parent_symbol: Option<String>,
        is_test: bool,
    ) -> String {
        let base_id = format!("{}::{qualified_name}", self.path);
        let id = if self.seen_ids.insert(base_id.clone()) {
            base_id
        } else {
            let disambig = format!("{}::{qualified_name}#L{start_line}", self.path);
            self.seen_ids.insert(disambig.clone());
            disambig
        };

        self.symbols.push(SymbolRecord {
            id: id.clone(),
            name,
            qualified_name,
            kind,
            language: self.lang.name().to_string(),
            file: self.path.to_string(),
            start_line,
            end_line,
            signature,
            parent_symbol,
            is_test,
            blob_sha: self.blob_sha.clone(),
        });

        id
    }

    fn push_edge(&mut self, src: String, dst: String, kind: &str, line: u32) {
        if dst.is_empty() {
            return;
        }
        self.edges.push(EdgeRecord {
            src,
            dst,
            kind: kind.to_string(),
            file: self.path.to_string(),
            line,
            confidence: EdgeConfidence::Ast,
            meta: None,
        });
    }

    // =========================================================================
    // Python
    // =========================================================================

    fn walk_python(
        &mut self,
        node: Node<'_>,
        enclosing_class: Option<&str>,
        enclosing_sym_id: Option<&str>,
    ) {
        match node.kind() {
            "decorated_definition" => {
                let mut decorators = Vec::new();
                let mut inner_def = None;
                let mut cursor = node.walk();
                for child in node.named_children(&mut cursor) {
                    if child.kind() == "decorator" {
                        decorators.push(self.text(child).trim().to_string());
                    } else if matches!(child.kind(), "function_definition" | "class_definition") {
                        inner_def = Some(child);
                    }
                }
                if let Some(def) = inner_def {
                    self.extract_python_def(
                        def,
                        Some(node),
                        &decorators,
                        enclosing_class,
                        enclosing_sym_id,
                    );
                    return;
                }
            }
            "function_definition" | "class_definition" => {
                self.extract_python_def(node, None, &[], enclosing_class, enclosing_sym_id);
                return;
            }
            "import_statement" => {
                let (line, _) = self.line_span(node);
                let mut cursor = node.walk();
                for child in node.named_children(&mut cursor) {
                    let target = match child.kind() {
                        "dotted_name" => self.text(child).trim().to_string(),
                        "aliased_import" => child
                            .child_by_field_name("name")
                            .map(|n| self.text(n).trim().to_string())
                            .unwrap_or_default(),
                        _ => String::new(),
                    };
                    if !target.is_empty() {
                        self.push_edge(self.path.to_string(), target, edge_kind::IMPORTS, line);
                    }
                }
                return;
            }
            "import_from_statement" => {
                let (line, _) = self.line_span(node);
                let module = node
                    .child_by_field_name("module_name")
                    .map(|n| self.text(n).trim().to_string())
                    .unwrap_or_default();
                let mut emitted = false;
                let mut cursor = node.walk();
                for child in node.children_by_field_name("name", &mut cursor) {
                    let imported = match child.kind() {
                        "dotted_name" => self.text(child).trim().to_string(),
                        "aliased_import" => child
                            .child_by_field_name("name")
                            .map(|n| self.text(n).trim().to_string())
                            .unwrap_or_default(),
                        _ => self.text(child).trim().to_string(),
                    };
                    if !imported.is_empty() {
                        let dst = if module.is_empty() {
                            imported
                        } else {
                            format!("{module}.{imported}")
                        };
                        self.push_edge(self.path.to_string(), dst, edge_kind::IMPORTS, line);
                        emitted = true;
                    }
                }
                if !emitted && !module.is_empty() {
                    self.push_edge(self.path.to_string(), module, edge_kind::IMPORTS, line);
                }
                return;
            }
            "call" => {
                if let Some(func) = node.child_by_field_name("function") {
                    let callee = self.text(func).trim().to_string();
                    let (line, _) = self.line_span(node);
                    let src = enclosing_sym_id.unwrap_or(self.path).to_string();
                    self.push_edge(src, callee, edge_kind::CALLS, line);
                }
            }
            "expression_statement" if enclosing_sym_id.is_none() && enclosing_class.is_none() => {
                if let Some(assign) = node.named_child(0).filter(|n| n.kind() == "assignment") {
                    if let Some(left) = assign.child_by_field_name("left") {
                        if left.kind() == "identifier" {
                            let name = self.text(left).trim().to_string();
                            if is_upper_const_name(&name) {
                                let (start, end) = self.line_span(assign);
                                let sig = self.first_line_signature(assign, None);
                                self.push_symbol(
                                    name.clone(),
                                    name,
                                    SymbolKind::Const,
                                    start,
                                    end,
                                    sig,
                                    None,
                                    self.file_is_test,
                                );
                            }
                        }
                    }
                }
            }
            _ => {}
        }

        let mut cursor = node.walk();
        for child in node.named_children(&mut cursor) {
            self.walk_python(child, enclosing_class, enclosing_sym_id);
        }
    }

    fn extract_python_def(
        &mut self,
        def_node: Node<'_>,
        decorated_node: Option<Node<'_>>,
        decorators: &[String],
        enclosing_class: Option<&str>,
        _enclosing_sym_id: Option<&str>,
    ) {
        let Some(name_node) = def_node.child_by_field_name("name") else {
            return;
        };
        let name = self.text(name_node).trim().to_string();
        let span_node = decorated_node.unwrap_or(def_node);
        let (start_line, end_line) = self.line_span(span_node);
        let dec_prefix = if decorators.is_empty() {
            None
        } else {
            Some(decorators.join(" "))
        };
        let sig = self.first_line_signature(def_node, dec_prefix.as_deref());

        let has_test_dec = decorators
            .iter()
            .any(|d| d.contains("pytest") || d.contains("unittest") || d.contains("fixture"));

        if def_node.kind() == "class_definition" {
            let qualified = match enclosing_class {
                Some(cls) => format!("{cls}.{name}"),
                None => name.clone(),
            };
            let is_test = self.file_is_test || name.starts_with("Test") || has_test_dec;
            let sym_id = self.push_symbol(
                name.clone(),
                qualified.clone(),
                SymbolKind::Class,
                start_line,
                end_line,
                sig,
                enclosing_class.map(ToString::to_string),
                is_test,
            );

            // Superclasses -> inherits edges
            if let Some(superclasses) = def_node.child_by_field_name("superclasses") {
                let mut cursor = superclasses.walk();
                for base in superclasses.named_children(&mut cursor) {
                    let base_name = self.text(base).trim().to_string();
                    if !base_name.is_empty() && base.kind() != "keyword_argument" {
                        self.push_edge(sym_id.clone(), base_name, edge_kind::INHERITS, start_line);
                    }
                }
            }

            // Decorator call edges
            for dec in decorators {
                let dec_target = dec
                    .trim_start_matches('@')
                    .split('(')
                    .next()
                    .unwrap_or("")
                    .trim();
                if !dec_target.is_empty() {
                    self.push_edge(
                        sym_id.clone(),
                        dec_target.to_string(),
                        edge_kind::REFERENCES,
                        start_line,
                    );
                }
            }

            if let Some(body) = def_node.child_by_field_name("body") {
                let mut cursor = body.walk();
                for child in body.named_children(&mut cursor) {
                    self.walk_python(child, Some(&qualified), Some(&sym_id));
                }
            }
        } else {
            let (kind, qualified, parent) = match enclosing_class {
                Some(cls) => (
                    SymbolKind::Method,
                    format!("{cls}.{name}"),
                    Some(cls.to_string()),
                ),
                None => (SymbolKind::Function, name.clone(), None),
            };
            let is_test = self.file_is_test || name.starts_with("test_") || has_test_dec;
            let sym_id = self.push_symbol(
                name, qualified, kind, start_line, end_line, sig, parent, is_test,
            );

            for dec in decorators {
                let dec_target = dec
                    .trim_start_matches('@')
                    .split('(')
                    .next()
                    .unwrap_or("")
                    .trim();
                if !dec_target.is_empty() {
                    self.push_edge(
                        sym_id.clone(),
                        dec_target.to_string(),
                        edge_kind::REFERENCES,
                        start_line,
                    );
                }
            }

            if let Some(body) = def_node.child_by_field_name("body") {
                let mut cursor = body.walk();
                for child in body.named_children(&mut cursor) {
                    self.walk_python(child, enclosing_class, Some(&sym_id));
                }
            }
        }
    }

    // =========================================================================
    // JavaScript / TypeScript / TSX
    // =========================================================================

    fn walk_js_ts(
        &mut self,
        node: Node<'_>,
        enclosing_class: Option<&str>,
        enclosing_sym_id: Option<&str>,
    ) {
        match node.kind() {
            "function_declaration" | "generator_function_declaration" => {
                if let Some(name_node) = node.child_by_field_name("name") {
                    let name = self.text(name_node).trim().to_string();
                    let (start, end) = self.line_span(node);
                    let sig = self.first_line_signature(node, None);
                    let is_test = self.file_is_test || name.starts_with("test");
                    let sym_id = self.push_symbol(
                        name.clone(),
                        name,
                        SymbolKind::Function,
                        start,
                        end,
                        sig,
                        enclosing_class.map(ToString::to_string),
                        is_test,
                    );
                    if let Some(body) = node.child_by_field_name("body") {
                        self.walk_js_ts(body, enclosing_class, Some(&sym_id));
                    }
                    return;
                }
            }
            "class_declaration" => {
                if let Some(name_node) = node.child_by_field_name("name") {
                    let name = self.text(name_node).trim().to_string();
                    let (start, end) = self.line_span(node);
                    let sig = self.first_line_signature(node, None);
                    let is_test = self.file_is_test || name.starts_with("Test");
                    let sym_id = self.push_symbol(
                        name.clone(),
                        name.clone(),
                        SymbolKind::Class,
                        start,
                        end,
                        sig,
                        enclosing_class.map(ToString::to_string),
                        is_test,
                    );

                    // Heritage: extends / implements
                    let mut cursor = node.walk();
                    for child in node.named_children(&mut cursor) {
                        if child.kind() == "class_heritage" {
                            self.extract_js_ts_heritage(child, &sym_id, start);
                        }
                    }

                    if let Some(body) = node.child_by_field_name("body") {
                        self.walk_js_ts(body, Some(&name), Some(&sym_id));
                    }
                    return;
                }
            }
            "method_definition" => {
                if let Some(name_node) = node.child_by_field_name("name") {
                    let name = self.text(name_node).trim().to_string();
                    let (start, end) = self.line_span(node);
                    let sig = self.first_line_signature(node, None);
                    let qualified = match enclosing_class {
                        Some(cls) => format!("{cls}.{name}"),
                        None => name.clone(),
                    };
                    let is_test = self.file_is_test || name.starts_with("test");
                    let sym_id = self.push_symbol(
                        name,
                        qualified,
                        SymbolKind::Method,
                        start,
                        end,
                        sig,
                        enclosing_class.map(ToString::to_string),
                        is_test,
                    );
                    if let Some(body) = node.child_by_field_name("body") {
                        self.walk_js_ts(body, enclosing_class, Some(&sym_id));
                    }
                    return;
                }
            }
            "interface_declaration" => {
                if let Some(name_node) = node.child_by_field_name("name") {
                    let name = self.text(name_node).trim().to_string();
                    let (start, end) = self.line_span(node);
                    let sig = self.first_line_signature(node, None);
                    let sym_id = self.push_symbol(
                        name.clone(),
                        name,
                        SymbolKind::Interface,
                        start,
                        end,
                        sig,
                        None,
                        self.file_is_test,
                    );
                    let mut cursor = node.walk();
                    for child in node.named_children(&mut cursor) {
                        if child.kind() == "extends_type_clause" {
                            let mut tc = child.walk();
                            for t in child.named_children(&mut tc) {
                                let base = self.text(t).trim().to_string();
                                self.push_edge(sym_id.clone(), base, edge_kind::INHERITS, start);
                            }
                        }
                    }
                    return;
                }
            }
            "type_alias_declaration" => {
                if let Some(name_node) = node.child_by_field_name("name") {
                    let name = self.text(name_node).trim().to_string();
                    let (start, end) = self.line_span(node);
                    let sig = self.first_line_signature(node, None);
                    self.push_symbol(
                        name.clone(),
                        name,
                        SymbolKind::TypeAlias,
                        start,
                        end,
                        sig,
                        None,
                        self.file_is_test,
                    );
                    return;
                }
            }
            "enum_declaration" => {
                if let Some(name_node) = node.child_by_field_name("name") {
                    let name = self.text(name_node).trim().to_string();
                    let (start, end) = self.line_span(node);
                    let sig = self.first_line_signature(node, None);
                    self.push_symbol(
                        name.clone(),
                        name,
                        SymbolKind::Enum,
                        start,
                        end,
                        sig,
                        None,
                        self.file_is_test,
                    );
                    return;
                }
            }
            "lexical_declaration" | "variable_declaration" if enclosing_sym_id.is_none() => {
                let mut cursor = node.walk();
                for child in node.named_children(&mut cursor) {
                    if child.kind() == "variable_declarator" {
                        let Some(name_node) = child.child_by_field_name("name") else {
                            continue;
                        };
                        let Some(value_node) = child.child_by_field_name("value") else {
                            continue;
                        };
                        if name_node.kind() != "identifier" {
                            continue;
                        }
                        let name = self.text(name_node).trim().to_string();
                        let (start, end) = self.line_span(node);
                        if matches!(
                            value_node.kind(),
                            "arrow_function" | "function_expression" | "function"
                        ) {
                            let sig = self.first_line_signature(node, None);
                            let sym_id = self.push_symbol(
                                name.clone(),
                                name,
                                SymbolKind::Function,
                                start,
                                end,
                                sig,
                                None,
                                self.file_is_test,
                            );
                            self.walk_js_ts(value_node, enclosing_class, Some(&sym_id));
                        } else if is_upper_const_name(&name) {
                            let sig = self.first_line_signature(node, None);
                            self.push_symbol(
                                name.clone(),
                                name,
                                SymbolKind::Const,
                                start,
                                end,
                                sig,
                                None,
                                self.file_is_test,
                            );
                        } else {
                            self.walk_js_ts(value_node, enclosing_class, enclosing_sym_id);
                        }
                    }
                }
                return;
            }
            "import_statement" => {
                let (line, _) = self.line_span(node);
                if let Some(src_node) = node.child_by_field_name("source") {
                    let target = strip_quotes(self.text(src_node));
                    self.push_edge(self.path.to_string(), target, edge_kind::IMPORTS, line);
                }
                return;
            }
            "call_expression" => {
                if let Some(func) = node.child_by_field_name("function") {
                    let callee = self.text(func).trim().to_string();
                    let (line, _) = self.line_span(node);
                    if callee == "require" {
                        if let Some(args) = node.child_by_field_name("arguments") {
                            if let Some(first_arg) = args.named_child(0) {
                                let target = strip_quotes(self.text(first_arg));
                                self.push_edge(
                                    self.path.to_string(),
                                    target,
                                    edge_kind::IMPORTS,
                                    line,
                                );
                            }
                        }
                    } else {
                        let src = enclosing_sym_id.unwrap_or(self.path).to_string();
                        self.push_edge(src, callee, edge_kind::CALLS, line);
                    }
                }
            }
            _ => {}
        }

        let mut cursor = node.walk();
        for child in node.named_children(&mut cursor) {
            self.walk_js_ts(child, enclosing_class, enclosing_sym_id);
        }
    }

    fn extract_js_ts_heritage(&mut self, heritage: Node<'_>, sym_id: &str, line: u32) {
        let mut cursor = heritage.walk();
        for child in heritage.named_children(&mut cursor) {
            match child.kind() {
                "extends_clause" => {
                    let mut ec = child.walk();
                    for base in child.named_children(&mut ec) {
                        let name = self.text(base).trim().to_string();
                        self.push_edge(sym_id.to_string(), name, edge_kind::INHERITS, line);
                    }
                }
                "implements_clause" => {
                    let mut ic = child.walk();
                    for iface in child.named_children(&mut ic) {
                        let name = self.text(iface).trim().to_string();
                        self.push_edge(sym_id.to_string(), name, edge_kind::IMPLEMENTS, line);
                    }
                }
                // JS grammar places the extended identifier directly under class_heritage.
                "identifier" | "member_expression" => {
                    let name = self.text(child).trim().to_string();
                    self.push_edge(sym_id.to_string(), name, edge_kind::INHERITS, line);
                }
                _ => {}
            }
        }
    }

    // =========================================================================
    // Rust
    // =========================================================================

    fn walk_rust(
        &mut self,
        node: Node<'_>,
        enclosing_type: Option<&str>,
        enclosing_sym_id: Option<&str>,
        in_test_mod: bool,
    ) {
        let mut pending_attrs: Vec<String> = Vec::new();
        let mut cursor = node.walk();
        let children: Vec<Node<'_>> = node.named_children(&mut cursor).collect();

        for child in children {
            if child.kind() == "attribute_item" {
                pending_attrs.push(self.text(child).trim().to_string());
                continue;
            }

            let attrs = std::mem::take(&mut pending_attrs);
            let attr_has_test = attrs.iter().any(|a| {
                a.contains("#[test]")
                    || a.contains("::test]")
                    || a.contains("::test(")
                    || a.contains("cfg(test)")
            });
            let attr_prefix = if attrs.is_empty() {
                None
            } else {
                Some(attrs.join(" "))
            };
            let is_test_here = self.file_is_test || in_test_mod || attr_has_test;

            match child.kind() {
                "function_item" => {
                    if let Some(name_node) = child.child_by_field_name("name") {
                        let name = self.text(name_node).trim().to_string();
                        let (start, end) = self.line_span(child);
                        let sig = self.first_line_signature(child, attr_prefix.as_deref());
                        let (kind, qualified, parent) = match enclosing_type {
                            Some(ty) => (
                                SymbolKind::Method,
                                format!("{ty}::{name}"),
                                Some(ty.to_string()),
                            ),
                            None => (SymbolKind::Function, name.clone(), None),
                        };
                        let sym_id = self.push_symbol(
                            name,
                            qualified,
                            kind,
                            start,
                            end,
                            sig,
                            parent,
                            is_test_here,
                        );
                        if let Some(body) = child.child_by_field_name("body") {
                            self.walk_rust(body, enclosing_type, Some(&sym_id), is_test_here);
                        }
                        continue;
                    }
                }
                "struct_item" => {
                    if let Some(name_node) = child.child_by_field_name("name") {
                        let name = self.text(name_node).trim().to_string();
                        let (start, end) = self.line_span(child);
                        let sig = self.first_line_signature(child, attr_prefix.as_deref());
                        let sym_id = self.push_symbol(
                            name.clone(),
                            name,
                            SymbolKind::Struct,
                            start,
                            end,
                            sig,
                            None,
                            is_test_here,
                        );
                        self.emit_rust_derive_edges(&sym_id, &attrs, start);
                        continue;
                    }
                }
                "enum_item" => {
                    if let Some(name_node) = child.child_by_field_name("name") {
                        let name = self.text(name_node).trim().to_string();
                        let (start, end) = self.line_span(child);
                        let sig = self.first_line_signature(child, attr_prefix.as_deref());
                        let sym_id = self.push_symbol(
                            name.clone(),
                            name,
                            SymbolKind::Enum,
                            start,
                            end,
                            sig,
                            None,
                            is_test_here,
                        );
                        self.emit_rust_derive_edges(&sym_id, &attrs, start);
                        continue;
                    }
                }
                "trait_item" => {
                    if let Some(name_node) = child.child_by_field_name("name") {
                        let name = self.text(name_node).trim().to_string();
                        let (start, end) = self.line_span(child);
                        let sig = self.first_line_signature(child, attr_prefix.as_deref());
                        let sym_id = self.push_symbol(
                            name.clone(),
                            name.clone(),
                            SymbolKind::Trait,
                            start,
                            end,
                            sig,
                            None,
                            is_test_here,
                        );
                        if let Some(body) = child.child_by_field_name("body") {
                            self.walk_rust(body, Some(&name), Some(&sym_id), is_test_here);
                        }
                        continue;
                    }
                }
                "impl_item" => {
                    let ty_name = child
                        .child_by_field_name("type")
                        .map(|n| clean_rust_type(self.text(n)))
                        .unwrap_or_else(|| "impl".to_string());
                    let trait_name = child
                        .child_by_field_name("trait")
                        .map(|n| clean_rust_type(self.text(n)));
                    let (start, end) = self.line_span(child);
                    let sig = self.first_line_signature(child, attr_prefix.as_deref());

                    let impl_label = match &trait_name {
                        Some(tr) => format!("impl {tr} for {ty_name}"),
                        None => format!("impl {ty_name}"),
                    };
                    let sym_id = self.push_symbol(
                        impl_label.clone(),
                        impl_label,
                        SymbolKind::Other,
                        start,
                        end,
                        sig,
                        Some(ty_name.clone()),
                        is_test_here,
                    );

                    if let Some(tr) = trait_name {
                        let type_id = format!("{}::{ty_name}", self.path);
                        self.push_edge(type_id, tr, edge_kind::IMPLEMENTS, start);
                    }

                    if let Some(body) = child.child_by_field_name("body") {
                        self.walk_rust(body, Some(&ty_name), Some(&sym_id), is_test_here);
                    }
                    continue;
                }
                "const_item" | "static_item" => {
                    if let Some(name_node) = child.child_by_field_name("name") {
                        let name = self.text(name_node).trim().to_string();
                        let (start, end) = self.line_span(child);
                        let sig = self.first_line_signature(child, attr_prefix.as_deref());
                        let qualified = match enclosing_type {
                            Some(ty) => format!("{ty}::{name}"),
                            None => name.clone(),
                        };
                        self.push_symbol(
                            name,
                            qualified,
                            SymbolKind::Const,
                            start,
                            end,
                            sig,
                            enclosing_type.map(ToString::to_string),
                            is_test_here,
                        );
                        continue;
                    }
                }
                "type_item" => {
                    if let Some(name_node) = child.child_by_field_name("name") {
                        let name = self.text(name_node).trim().to_string();
                        let (start, end) = self.line_span(child);
                        let sig = self.first_line_signature(child, attr_prefix.as_deref());
                        self.push_symbol(
                            name.clone(),
                            name,
                            SymbolKind::TypeAlias,
                            start,
                            end,
                            sig,
                            enclosing_type.map(ToString::to_string),
                            is_test_here,
                        );
                        continue;
                    }
                }
                "macro_definition" => {
                    if let Some(name_node) = child.child_by_field_name("name") {
                        let name = self.text(name_node).trim().to_string();
                        let (start, end) = self.line_span(child);
                        let sig = self.first_line_signature(child, attr_prefix.as_deref());
                        self.push_symbol(
                            name.clone(),
                            name,
                            SymbolKind::Macro,
                            start,
                            end,
                            sig,
                            None,
                            is_test_here,
                        );
                        continue;
                    }
                }
                "mod_item" => {
                    if let Some(name_node) = child.child_by_field_name("name") {
                        let name = self.text(name_node).trim().to_string();
                        let (start, end) = self.line_span(child);
                        let sig = self.first_line_signature(child, attr_prefix.as_deref());
                        let mod_is_test = is_test_here || name == "tests" || name == "test";
                        let sym_id = self.push_symbol(
                            name.clone(),
                            name,
                            SymbolKind::Module,
                            start,
                            end,
                            sig,
                            None,
                            mod_is_test,
                        );
                        if let Some(body) = child.child_by_field_name("body") {
                            self.walk_rust(body, None, Some(&sym_id), mod_is_test);
                        }
                        continue;
                    }
                }
                "use_declaration" => {
                    let (line, _) = self.line_span(child);
                    if let Some(arg) = child.child_by_field_name("argument") {
                        let target = self.text(arg).trim().to_string();
                        self.push_edge(self.path.to_string(), target, edge_kind::IMPORTS, line);
                    }
                    continue;
                }
                "call_expression" => {
                    if let Some(func) = child.child_by_field_name("function") {
                        let callee = self.text(func).trim().to_string();
                        let (line, _) = self.line_span(child);
                        let src = enclosing_sym_id.unwrap_or(self.path).to_string();
                        self.push_edge(src, callee, edge_kind::CALLS, line);
                    }
                }
                "macro_invocation" => {
                    if let Some(mac) = child.child_by_field_name("macro") {
                        let callee = format!("{}!", self.text(mac).trim());
                        let (line, _) = self.line_span(child);
                        let src = enclosing_sym_id.unwrap_or(self.path).to_string();
                        self.push_edge(src, callee, edge_kind::CALLS, line);
                    }
                }
                _ => {}
            }

            self.walk_rust(child, enclosing_type, enclosing_sym_id, is_test_here);
        }
    }

    fn emit_rust_derive_edges(&mut self, sym_id: &str, attrs: &[String], line: u32) {
        for attr in attrs {
            if let Some(start) = attr.find("derive(") {
                let rest = &attr[start + "derive(".len()..];
                if let Some(end) = rest.find(')') {
                    for trait_name in rest[..end]
                        .split(',')
                        .map(str::trim)
                        .filter(|s| !s.is_empty())
                    {
                        self.push_edge(
                            sym_id.to_string(),
                            trait_name.to_string(),
                            edge_kind::IMPLEMENTS,
                            line,
                        );
                    }
                }
            }
        }
    }

    // =========================================================================
    // Go
    // =========================================================================

    fn walk_go(&mut self, node: Node<'_>, enclosing_sym_id: Option<&str>) {
        match node.kind() {
            "function_declaration" => {
                if let Some(name_node) = node.child_by_field_name("name") {
                    let name = self.text(name_node).trim().to_string();
                    let (start, end) = self.line_span(node);
                    let sig = self.first_line_signature(node, None);
                    let is_test = self.file_is_test
                        || name.starts_with("Test")
                        || name.starts_with("Benchmark")
                        || name.starts_with("Fuzz")
                        || name.starts_with("Example");
                    let sym_id = self.push_symbol(
                        name.clone(),
                        name,
                        SymbolKind::Function,
                        start,
                        end,
                        sig,
                        None,
                        is_test,
                    );
                    if let Some(body) = node.child_by_field_name("body") {
                        self.walk_go(body, Some(&sym_id));
                    }
                    return;
                }
            }
            "method_declaration" => {
                if let Some(name_node) = node.child_by_field_name("name") {
                    let name = self.text(name_node).trim().to_string();
                    let receiver = node
                        .child_by_field_name("receiver")
                        .and_then(|r| extract_go_receiver_type(self.text(r)));
                    let (start, end) = self.line_span(node);
                    let sig = self.first_line_signature(node, None);
                    let qualified = match &receiver {
                        Some(r) => format!("{r}.{name}"),
                        None => name.clone(),
                    };
                    let sym_id = self.push_symbol(
                        name,
                        qualified,
                        SymbolKind::Method,
                        start,
                        end,
                        sig,
                        receiver,
                        self.file_is_test,
                    );
                    if let Some(body) = node.child_by_field_name("body") {
                        self.walk_go(body, Some(&sym_id));
                    }
                    return;
                }
            }
            "type_spec" => {
                if let Some(name_node) = node.child_by_field_name("name") {
                    let name = self.text(name_node).trim().to_string();
                    let kind = match node.child_by_field_name("type").map(|t| t.kind()) {
                        Some("struct_type") => SymbolKind::Struct,
                        Some("interface_type") => SymbolKind::Interface,
                        _ => SymbolKind::TypeAlias,
                    };
                    let (start, end) = self.line_span(node);
                    let sig = self.first_line_signature(node, Some("type"));
                    self.push_symbol(
                        name.clone(),
                        name,
                        kind,
                        start,
                        end,
                        sig,
                        None,
                        self.file_is_test,
                    );
                    return;
                }
            }
            "const_spec" if enclosing_sym_id.is_none() => {
                if let Some(name_node) = node.child_by_field_name("name") {
                    let name = self.text(name_node).trim().to_string();
                    let (start, end) = self.line_span(node);
                    let sig = self.first_line_signature(node, Some("const"));
                    self.push_symbol(
                        name.clone(),
                        name,
                        SymbolKind::Const,
                        start,
                        end,
                        sig,
                        None,
                        self.file_is_test,
                    );
                    return;
                }
            }
            "import_spec" => {
                if let Some(path_node) = node.child_by_field_name("path") {
                    let target = strip_quotes(self.text(path_node));
                    let (line, _) = self.line_span(node);
                    self.push_edge(self.path.to_string(), target, edge_kind::IMPORTS, line);
                }
                return;
            }
            "call_expression" => {
                if let Some(func) = node.child_by_field_name("function") {
                    let callee = self.text(func).trim().to_string();
                    let (line, _) = self.line_span(node);
                    let src = enclosing_sym_id.unwrap_or(self.path).to_string();
                    self.push_edge(src, callee, edge_kind::CALLS, line);
                }
            }
            _ => {}
        }

        let mut cursor = node.walk();
        for child in node.named_children(&mut cursor) {
            self.walk_go(child, enclosing_sym_id);
        }
    }

    // =========================================================================
    // C
    // =========================================================================

    fn walk_c(&mut self, node: Node<'_>, enclosing_sym_id: Option<&str>) {
        match node.kind() {
            "function_definition" => {
                if let Some(decl) = node.child_by_field_name("declarator") {
                    if let Some(name) = extract_c_declarator_name(decl, self.bytes) {
                        let (start, end) = self.line_span(node);
                        let sig = self.first_line_signature(node, None);
                        let is_test = self.file_is_test || name.starts_with("test_");
                        let sym_id = self.push_symbol(
                            name.clone(),
                            name,
                            SymbolKind::Function,
                            start,
                            end,
                            sig,
                            None,
                            is_test,
                        );
                        if let Some(body) = node.child_by_field_name("body") {
                            self.walk_c(body, Some(&sym_id));
                        }
                        return;
                    }
                }
            }
            "struct_specifier" => {
                if let (Some(name_node), Some(_body)) = (
                    node.child_by_field_name("name"),
                    node.child_by_field_name("body"),
                ) {
                    let name = self.text(name_node).trim().to_string();
                    let (start, end) = self.line_span(node);
                    let sig = self.first_line_signature(node, None);
                    self.push_symbol(
                        name.clone(),
                        name,
                        SymbolKind::Struct,
                        start,
                        end,
                        sig,
                        None,
                        self.file_is_test,
                    );
                    return;
                }
            }
            "enum_specifier" => {
                if let (Some(name_node), Some(_body)) = (
                    node.child_by_field_name("name"),
                    node.child_by_field_name("body"),
                ) {
                    let name = self.text(name_node).trim().to_string();
                    let (start, end) = self.line_span(node);
                    let sig = self.first_line_signature(node, None);
                    self.push_symbol(
                        name.clone(),
                        name,
                        SymbolKind::Enum,
                        start,
                        end,
                        sig,
                        None,
                        self.file_is_test,
                    );
                    return;
                }
            }
            "type_definition" => {
                if let Some(decl) = node.child_by_field_name("declarator") {
                    if let Some(name) = extract_c_declarator_name(decl, self.bytes) {
                        let (start, end) = self.line_span(node);
                        let sig = self.first_line_signature(node, None);
                        self.push_symbol(
                            name.clone(),
                            name,
                            SymbolKind::TypeAlias,
                            start,
                            end,
                            sig,
                            None,
                            self.file_is_test,
                        );
                        return;
                    }
                }
            }
            "preproc_def" | "preproc_function_def" => {
                if let Some(name_node) = node.child_by_field_name("name") {
                    let name = self.text(name_node).trim().to_string();
                    let (start, end) = self.line_span(node);
                    let sig = self.first_line_signature(node, None);
                    let kind = if node.kind() == "preproc_function_def" {
                        SymbolKind::Macro
                    } else {
                        SymbolKind::Const
                    };
                    self.push_symbol(
                        name.clone(),
                        name,
                        kind,
                        start,
                        end,
                        sig,
                        None,
                        self.file_is_test,
                    );
                    return;
                }
            }
            "preproc_include" => {
                if let Some(path_node) = node.child_by_field_name("path") {
                    let target = strip_quotes(self.text(path_node));
                    let (line, _) = self.line_span(node);
                    self.push_edge(self.path.to_string(), target, edge_kind::IMPORTS, line);
                }
                return;
            }
            "call_expression" => {
                if let Some(func) = node.child_by_field_name("function") {
                    let callee = self.text(func).trim().to_string();
                    let (line, _) = self.line_span(node);
                    let src = enclosing_sym_id.unwrap_or(self.path).to_string();
                    self.push_edge(src, callee, edge_kind::CALLS, line);
                }
            }
            _ => {}
        }

        let mut cursor = node.walk();
        for child in node.named_children(&mut cursor) {
            self.walk_c(child, enclosing_sym_id);
        }
    }
}

fn is_test_path(path: &str) -> bool {
    let norm = path.replace('\\', "/").to_ascii_lowercase();
    let file = norm.rsplit('/').next().unwrap_or(&norm);
    file.starts_with("test_")
        || file.ends_with("_test.py")
        || file.ends_with("_test.go")
        || file.ends_with("_test.rs")
        || file.ends_with("_test.c")
        || file.contains(".test.")
        || file.contains(".spec.")
        || file == "conftest.py"
        || norm.starts_with("tests/")
        || norm.contains("/tests/")
        || norm.contains("/__tests__/")
}

fn is_upper_const_name(name: &str) -> bool {
    !name.is_empty()
        && name.chars().any(|c| c.is_ascii_uppercase())
        && name
            .chars()
            .all(|c| c.is_ascii_uppercase() || c.is_ascii_digit() || c == '_')
}

fn strip_quotes(raw: &str) -> String {
    raw.trim()
        .trim_matches(|c| matches!(c, '"' | '\'' | '<' | '>' | '`'))
        .to_string()
}

fn clean_rust_type(raw: &str) -> String {
    raw.split('<')
        .next()
        .unwrap_or(raw)
        .trim()
        .trim_start_matches('&')
        .trim()
        .to_string()
}

fn extract_go_receiver_type(raw: &str) -> Option<String> {
    let inner = raw
        .trim()
        .trim_start_matches('(')
        .trim_end_matches(')')
        .trim();
    let last = inner.split_whitespace().last()?;
    let cleaned = last
        .trim_start_matches('*')
        .split('[')
        .next()
        .unwrap_or(last)
        .trim();
    if cleaned.is_empty() {
        None
    } else {
        Some(cleaned.to_string())
    }
}

fn extract_c_declarator_name(node: Node<'_>, bytes: &[u8]) -> Option<String> {
    match node.kind() {
        "identifier" | "type_identifier" => {
            let s = node.utf8_text(bytes).ok()?.trim();
            if s.is_empty() {
                None
            } else {
                Some(s.to_string())
            }
        }
        _ => {
            if let Some(inner) = node.child_by_field_name("declarator") {
                if let Some(name) = extract_c_declarator_name(inner, bytes) {
                    return Some(name);
                }
            }
            let mut cursor = node.walk();
            for child in node.named_children(&mut cursor) {
                if let Some(name) = extract_c_declarator_name(child, bytes) {
                    return Some(name);
                }
            }
            None
        }
    }
}
