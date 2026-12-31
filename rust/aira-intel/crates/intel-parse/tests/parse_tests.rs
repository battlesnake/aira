use intel_parse::{
    github_slug, resolve_doc_metadata, scip_proto, symbol_info_kind, symbol_role,
    trailing_ident_segment, DefaultMarkdownExtractor, DefaultScipIngester, MarkdownExtractor,
    ParseError, ParserRegistry, ScipIngester,
};
use intel_proto::{
    edge_kind, CitationsConfig, DocWeightRule, DocsConfig, EdgeConfidence, IntelConfig, SymbolKind,
};
use prost::Message;

#[test]
fn python_extracts_symbols_edges_decorators_tests_and_citations() {
    let src = r#"import os
from pkg.core import helper as h

MAX_RETRIES = 3

# covers: AIRA-101, AIRA-102
class Worker(BaseWorker, Mixin):
    @classmethod
    def create(cls):
        return h()

    def run(self, x):
        # verifies: AIRA-205
        return self.create()

@pytest.mark.slow
def test_worker_runs():
    w = Worker()
    w.run(1)
"#;
    let reg = ParserRegistry::new();
    let parsed = reg
        .parse_file("services/a/worker.py", src, Some("abc123"))
        .unwrap();

    assert_eq!(parsed.language, "python");
    assert_eq!(parsed.blob_sha.as_deref(), Some("abc123"));

    let const_sym = parsed
        .symbols
        .iter()
        .find(|s| s.name == "MAX_RETRIES")
        .unwrap();
    assert_eq!(const_sym.kind, SymbolKind::Const);
    assert_eq!(const_sym.start_line, 4);

    let cls = parsed.symbols.iter().find(|s| s.name == "Worker").unwrap();
    assert_eq!(cls.kind, SymbolKind::Class);
    assert_eq!(cls.start_line, 7);
    assert_eq!(cls.end_line, 14);
    assert!(!cls.is_test);

    let create = parsed
        .symbols
        .iter()
        .find(|s| s.qualified_name == "Worker.create")
        .unwrap();
    assert_eq!(create.kind, SymbolKind::Method);
    assert_eq!(create.parent_symbol.as_deref(), Some("Worker"));
    assert_eq!(create.start_line, 8);
    assert!(create
        .signature
        .as_deref()
        .unwrap()
        .contains("@classmethod"));

    let run = parsed
        .symbols
        .iter()
        .find(|s| s.qualified_name == "Worker.run")
        .unwrap();
    assert_eq!(run.start_line, 12);
    assert_eq!(run.end_line, 14);

    let test_fn = parsed
        .symbols
        .iter()
        .find(|s| s.name == "test_worker_runs")
        .unwrap();
    assert_eq!(test_fn.kind, SymbolKind::Function);
    assert!(test_fn.is_test);
    assert_eq!(test_fn.start_line, 16);

    // Imports
    assert!(parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::IMPORTS && e.dst == "os"));
    assert!(parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::IMPORTS && e.dst == "pkg.core.helper"));

    // Inheritance
    assert!(parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::INHERITS && e.src == cls.id && e.dst == "BaseWorker"));
    assert!(parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::INHERITS && e.src == cls.id && e.dst == "Mixin"));

    // Calls
    assert!(parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::CALLS && e.src == create.id && e.dst == "h"));
    assert!(parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::CALLS && e.src == run.id && e.dst == "self.create"));

    // Citations
    assert_eq!(parsed.citations.len(), 3);
    assert!(parsed.citations.iter().any(|c| c.ledger_id == "AIRA-101"
        && c.kind == "covers"
        && c.symbol.as_deref() == Some("Worker")));
    assert!(parsed
        .citations
        .iter()
        .any(|c| c.ledger_id == "AIRA-102" && c.kind == "covers"));
    assert!(parsed.citations.iter().any(|c| c.ledger_id == "AIRA-205"
        && c.kind == "verifies"
        && c.symbol.as_deref() == Some("Worker.run")));
}

#[test]
fn js_and_typescript_extract_symbols_and_edges() {
    let ts_src = r#"import { Engine } from "./engine";
const legacy = require("legacy-lib");

export const MAX_ITEMS = 10;

export interface Runner extends BaseRunner {
    run(): void;
}

export enum Mode {
    Fast,
    Safe,
}

export type JobId = string;

export class TaskRunner extends AbstractRunner implements Runner {
    run(): void {
        helperCall();
    }
}

export const launch = (id: JobId) => {
    const r = new TaskRunner();
    r.run();
};
"#;
    let reg = ParserRegistry::new();
    let parsed = reg.parse_file("web/src/runner.ts", ts_src, None).unwrap();
    assert_eq!(parsed.language, "typescript");

    assert!(parsed
        .symbols
        .iter()
        .any(|s| s.name == "MAX_ITEMS" && s.kind == SymbolKind::Const));
    assert!(parsed
        .symbols
        .iter()
        .any(|s| s.name == "Runner" && s.kind == SymbolKind::Interface));
    assert!(parsed
        .symbols
        .iter()
        .any(|s| s.name == "Mode" && s.kind == SymbolKind::Enum));
    assert!(parsed
        .symbols
        .iter()
        .any(|s| s.name == "JobId" && s.kind == SymbolKind::TypeAlias));
    assert!(parsed
        .symbols
        .iter()
        .any(|s| s.name == "TaskRunner" && s.kind == SymbolKind::Class));
    assert!(parsed
        .symbols
        .iter()
        .any(|s| s.qualified_name == "TaskRunner.run" && s.kind == SymbolKind::Method));
    assert!(parsed
        .symbols
        .iter()
        .any(|s| s.name == "launch" && s.kind == SymbolKind::Function));

    assert!(parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::IMPORTS && e.dst == "./engine"));
    assert!(parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::IMPORTS && e.dst == "legacy-lib"));
    assert!(parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::INHERITS && e.dst == "AbstractRunner"));
    assert!(parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::IMPLEMENTS && e.dst == "Runner"));
    assert!(parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::CALLS && e.dst == "helperCall"));

    // JS file with test path
    let js_src = "function compute(x) { return helper(x); }\n";
    let js_parsed = reg
        .parse_file("web/src/compute.test.js", js_src, None)
        .unwrap();
    assert_eq!(js_parsed.language, "javascript");
    let compute = js_parsed
        .symbols
        .iter()
        .find(|s| s.name == "compute")
        .unwrap();
    assert!(compute.is_test);
    assert!(js_parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::CALLS && e.dst == "helper"));
}

#[test]
fn rust_extracts_structs_traits_impls_attrs_and_tests() {
    let rs_src = r#"use std::collections::HashMap;

pub const DEFAULT_CAP: usize = 64;

pub trait Store {
    fn get(&self, key: &str) -> Option<String>;
}

#[derive(Debug, Clone)]
pub struct MemStore {
    data: HashMap<String, String>,
}

pub enum StoreMode {
    Read,
    Write,
}

impl Store for MemStore {
    fn get(&self, key: &str) -> Option<String> {
        self.data.get(key).cloned()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_mem_store() {
        let _ = DEFAULT_CAP;
        assert_eq!(1, 1);
    }
}
"#;
    let reg = ParserRegistry::new();
    let parsed = reg.parse_file("src/mem.rs", rs_src, None).unwrap();
    assert_eq!(parsed.language, "rust");

    assert!(parsed
        .symbols
        .iter()
        .any(|s| s.name == "DEFAULT_CAP" && s.kind == SymbolKind::Const));
    assert!(parsed
        .symbols
        .iter()
        .any(|s| s.name == "Store" && s.kind == SymbolKind::Trait));
    assert!(parsed
        .symbols
        .iter()
        .any(|s| s.name == "MemStore" && s.kind == SymbolKind::Struct));
    assert!(parsed
        .symbols
        .iter()
        .any(|s| s.name == "StoreMode" && s.kind == SymbolKind::Enum));
    assert!(parsed
        .symbols
        .iter()
        .any(|s| s.qualified_name == "MemStore::get" && s.kind == SymbolKind::Method));

    let test_fn = parsed
        .symbols
        .iter()
        .find(|s| s.name == "test_mem_store")
        .unwrap();
    assert!(test_fn.is_test);

    assert!(parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::IMPORTS && e.dst.contains("HashMap")));
    assert!(parsed.edges.iter().any(|e| e.kind == edge_kind::IMPLEMENTS
        && e.src == "src/mem.rs::MemStore"
        && e.dst == "Store"));
    assert!(parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::IMPLEMENTS && e.dst == "Debug"));
}

#[test]
fn go_and_c_extract_symbols_and_edges() {
    let go_src = r#"package demo

import (
	"fmt"
	"strings"
)

const MaxSize = 128

type Runner interface {
	Run() error
}

type Service struct {
	Name string
}

// covers: AIRA-392
func (s *Service) Start() {
	fmt.Println(strings.ToUpper(s.Name))
}

func TestServiceStart() {
	s := &Service{}
	s.Start()
}
"#;
    let reg = ParserRegistry::new();
    let go_parsed = reg.parse_file("pkg/service.go", go_src, None).unwrap();
    assert_eq!(go_parsed.language, "go");
    assert!(go_parsed
        .symbols
        .iter()
        .any(|s| s.name == "MaxSize" && s.kind == SymbolKind::Const));
    assert!(go_parsed
        .symbols
        .iter()
        .any(|s| s.name == "Runner" && s.kind == SymbolKind::Interface));
    assert!(go_parsed
        .symbols
        .iter()
        .any(|s| s.name == "Service" && s.kind == SymbolKind::Struct));
    let start_m = go_parsed
        .symbols
        .iter()
        .find(|s| s.qualified_name == "Service.Start")
        .unwrap();
    assert_eq!(start_m.kind, SymbolKind::Method);
    assert_eq!(start_m.parent_symbol.as_deref(), Some("Service"));
    let test_fn = go_parsed
        .symbols
        .iter()
        .find(|s| s.name == "TestServiceStart")
        .unwrap();
    assert!(test_fn.is_test);
    assert!(go_parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::IMPORTS && e.dst == "fmt"));
    assert!(go_parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::CALLS && e.dst == "fmt.Println"));
    assert!(go_parsed
        .citations
        .iter()
        .any(|c| c.ledger_id == "AIRA-392" && c.symbol.as_deref() == Some("Service.Start")));

    let c_src = r#"#include <stdio.h>
#include "local.h"

#define BUF_LEN 256
#define SQR(x) ((x) * (x))

struct Node {
    int val;
};

enum Color { RED, BLUE };

typedef unsigned long u64_t;

int compute_sum(int a, int b) {
    printf("%d\n", a + b);
    return a + b;
}
"#;
    let c_parsed = reg.parse_file("native/calc.c", c_src, None).unwrap();
    assert_eq!(c_parsed.language, "c");
    assert!(c_parsed
        .symbols
        .iter()
        .any(|s| s.name == "BUF_LEN" && s.kind == SymbolKind::Const));
    assert!(c_parsed
        .symbols
        .iter()
        .any(|s| s.name == "SQR" && s.kind == SymbolKind::Macro));
    assert!(c_parsed
        .symbols
        .iter()
        .any(|s| s.name == "Node" && s.kind == SymbolKind::Struct));
    assert!(c_parsed
        .symbols
        .iter()
        .any(|s| s.name == "Color" && s.kind == SymbolKind::Enum));
    assert!(c_parsed
        .symbols
        .iter()
        .any(|s| s.name == "u64_t" && s.kind == SymbolKind::TypeAlias));
    assert!(c_parsed
        .symbols
        .iter()
        .any(|s| s.name == "compute_sum" && s.kind == SymbolKind::Function));
    assert!(c_parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::IMPORTS && e.dst == "stdio.h"));
    assert!(c_parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::IMPORTS && e.dst == "local.h"));
    assert!(c_parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::CALLS && e.dst == "printf"));
}

#[test]
fn registry_respects_config_languages_and_custom_citations() {
    let cfg = IntelConfig {
        languages: vec!["python".to_string()],
        citations: CitationsConfig {
            covers_regex: Some(r"REQ:\s*([A-Z]+-\d+)".to_string()),
            verifies_regex: None,
        },
        ..Default::default()
    };
    let reg = ParserRegistry::from_config(&cfg).unwrap();
    assert!(reg.supports_path("a.py"));
    assert!(!reg.supports_path("a.rs"));
    assert!(matches!(
        reg.parse_file("a.rs", "fn main() {}", None),
        Err(ParseError::UnsupportedLanguage(_))
    ));

    let parsed = reg
        .parse_file("a.py", "# REQ: VR-42\ndef run():\n    pass\n", None)
        .unwrap();
    assert_eq!(parsed.citations.len(), 1);
    assert_eq!(parsed.citations[0].ledger_id, "VR-42");
    assert_eq!(parsed.citations[0].symbol.as_deref(), Some("run"));
}

#[test]
fn markdown_extracts_heading_tree_slugs_dedup_fences_and_weights() {
    let md = r#"# Architecture Guide

Intro text.

## §1.1 Overview

```markdown
# Not A Heading Inside Code Fence
## Also Ignored
```

## Overview

Second overview details.

### Overview

Third overview details.

## 2.3 Protocol Details

Some content about protocol.
"#;
    let extractor = DefaultMarkdownExtractor;
    let docs_cfg = DocsConfig {
        weights: vec![
            DocWeightRule {
                glob: "docs/architecture/**".to_string(),
                weight: 100,
                retired: false,
            },
            DocWeightRule {
                glob: "docs/retired/**".to_string(),
                weight: 5,
                retired: true,
            },
        ],
        index_files: vec![],
    };

    let (weight, retired) = resolve_doc_metadata("docs/architecture/guide.md", &docs_cfg);
    assert_eq!(weight, 100);
    assert!(!retired);

    let (ret_weight, ret_flag) = resolve_doc_metadata("docs/retired/old.md", &docs_cfg);
    assert_eq!(ret_weight, 5);
    assert!(ret_flag);

    let sections = extractor
        .parse_markdown(
            "docs/architecture/guide.md",
            md,
            weight,
            retired,
            Some("sha1"),
        )
        .unwrap();

    // Fenced headings must be ignored -> exactly 5 real headings.
    assert_eq!(sections.len(), 5);

    assert_eq!(sections[0].heading, "Architecture Guide");
    assert_eq!(sections[0].level, 1);
    assert_eq!(sections[0].slug, "architecture-guide");
    assert_eq!(sections[0].start_line, 1);
    assert_eq!(sections[0].end_line, 22);
    assert!(sections[0].token_estimate > 0);

    assert_eq!(sections[1].heading, "§1.1 Overview");
    assert_eq!(sections[1].section_num.as_deref(), Some("§1.1"));
    assert_eq!(sections[1].start_line, 5);
    assert_eq!(sections[1].end_line, 11);

    // Duplicate heading slugs get -1, -2
    assert_eq!(sections[2].heading, "Overview");
    assert_eq!(sections[2].slug, "overview");
    assert_eq!(sections[2].start_line, 12);
    assert_eq!(sections[2].end_line, 19);

    assert_eq!(sections[3].heading, "Overview");
    assert_eq!(sections[3].slug, "overview-1");
    assert_eq!(sections[3].start_line, 16);
    assert_eq!(sections[3].end_line, 19);

    assert_eq!(sections[4].heading, "2.3 Protocol Details");
    assert_eq!(sections[4].section_num.as_deref(), Some("§2.3"));
    assert_eq!(sections[4].start_line, 20);
    assert_eq!(sections[4].end_line, 22);

    assert_eq!(github_slug("4.1 `aira_inspect`"), "41-aira_inspect");
}

#[test]
fn scip_ingester_parses_protobuf_and_upgrades_edges() {
    let callee_sym = "scip-python python demo 0.1 services/b/handler/handle().".to_string();
    let caller_sym = "scip-python python demo 0.1 services/a/client/Client#call_b().".to_string();
    let iface_sym = "scip-python python demo 0.1 services/a/client/BaseClient#".to_string();
    let class_sym = "scip-python python demo 0.1 services/a/client/Client#".to_string();

    let index = scip_proto::Index {
        metadata: Some(scip_proto::Metadata {
            version: 0,
            tool_info: Some(scip_proto::ToolInfo {
                name: "scip-python".to_string(),
                version: "0.6.0".to_string(),
                arguments: vec![],
            }),
            project_root: "file:///repo".to_string(),
            text_document_encoding: 1,
        }),
        documents: vec![
            scip_proto::Document {
                language: "python".to_string(),
                relative_path: "services/b/handler.py".to_string(),
                occurrences: vec![scip_proto::Occurrence {
                    range: vec![9, 4, 10], // line 10 (1-based)
                    symbol: callee_sym.clone(),
                    symbol_roles: symbol_role::DEFINITION,
                    override_documentation: vec![],
                    syntax_kind: 0,
                    enclosing_range: vec![9, 0, 14, 0],
                }],
                symbols: vec![scip_proto::SymbolInformation {
                    symbol: callee_sym.clone(),
                    documentation: vec![],
                    relationships: vec![],
                    kind: symbol_info_kind::FUNCTION,
                    display_name: "handle".to_string(),
                    signature_documentation: None,
                    enclosing_symbol: String::new(),
                }],
            },
            scip_proto::Document {
                language: "python".to_string(),
                relative_path: "services/a/client.py".to_string(),
                occurrences: vec![
                    scip_proto::Occurrence {
                        range: vec![0, 5, 11],
                        symbol: callee_sym.clone(),
                        symbol_roles: symbol_role::IMPORT,
                        override_documentation: vec![],
                        syntax_kind: 0,
                        enclosing_range: vec![],
                    },
                    scip_proto::Occurrence {
                        range: vec![4, 6, 12],
                        symbol: class_sym.clone(),
                        symbol_roles: symbol_role::DEFINITION,
                        override_documentation: vec![],
                        syntax_kind: 0,
                        enclosing_range: vec![4, 0, 20, 0],
                    },
                    scip_proto::Occurrence {
                        range: vec![7, 8, 14],
                        symbol: caller_sym.clone(),
                        symbol_roles: symbol_role::DEFINITION,
                        override_documentation: vec![],
                        syntax_kind: 0,
                        enclosing_range: vec![7, 4, 12, 0],
                    },
                    scip_proto::Occurrence {
                        range: vec![9, 12, 18], // inside call_b() at line 10
                        symbol: callee_sym.clone(),
                        symbol_roles: symbol_role::READ_ACCESS,
                        override_documentation: vec![],
                        syntax_kind: 0,
                        enclosing_range: vec![],
                    },
                ],
                symbols: vec![
                    scip_proto::SymbolInformation {
                        symbol: class_sym.clone(),
                        documentation: vec![],
                        relationships: vec![scip_proto::Relationship {
                            symbol: iface_sym.clone(),
                            is_reference: false,
                            is_implementation: true,
                            is_type_definition: false,
                            is_definition: false,
                        }],
                        kind: symbol_info_kind::CLASS,
                        display_name: "Client".to_string(),
                        signature_documentation: None,
                        enclosing_symbol: String::new(),
                    },
                    scip_proto::SymbolInformation {
                        symbol: caller_sym.clone(),
                        documentation: vec![],
                        relationships: vec![],
                        kind: symbol_info_kind::METHOD,
                        display_name: "call_b".to_string(),
                        signature_documentation: None,
                        enclosing_symbol: class_sym.clone(),
                    },
                ],
            },
        ],
        external_symbols: vec![],
    };

    let bytes = index.encode_to_vec();
    let ingester = DefaultScipIngester;
    let batch = ingester.ingest_scip(&bytes).unwrap();

    assert_eq!(batch.symbols.len(), 3);
    assert!(batch
        .symbols
        .iter()
        .any(|s| s.id == "services/b/handler.py::handler.handle" && s.start_line == 10));

    // All SCIP edges carry EdgeConfidence::Scip
    assert!(!batch.edges.is_empty());
    assert!(batch
        .edges
        .iter()
        .all(|e| e.confidence == EdgeConfidence::Scip));

    // Call edge resolved to target definition ID inside enclosing method
    assert!(batch.edges.iter().any(|e| {
        e.kind == edge_kind::CALLS
            && e.src == "services/a/client.py::Client.call_b"
            && e.dst == "services/b/handler.py::handler.handle"
            && e.line == 10
    }));

    // Import edge
    assert!(batch
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::IMPORTS && e.file == "services/a/client.py"));

    // Implementation relationship edge
    assert!(batch
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::IMPLEMENTS && e.dst == iface_sym));

    // Empty / invalid payloads return ParseError::Scip
    assert!(matches!(
        ingester.ingest_scip(&[]),
        Err(ParseError::Scip(_))
    ));
    assert!(matches!(
        ingester.ingest_scip(&[0xff, 0xff, 0xff, 0xff, 0xff]),
        Err(ParseError::Scip(_))
    ));
}

#[test]
fn markdown_duplicate_slugs_disambiguate_dash_1_and_dash_2() {
    let md = "# Guide\n\n## Notes\nfirst\n\n## Notes\nsecond\n\n## Notes\nthird\n";
    let sections = DefaultMarkdownExtractor
        .parse_markdown("docs/guide.md", md, 50, false, None)
        .unwrap();
    let note_slugs: Vec<&str> = sections
        .iter()
        .filter(|s| s.heading == "Notes")
        .map(|s| s.slug.as_str())
        .collect();
    assert_eq!(note_slugs, vec!["notes", "notes-1", "notes-2"]);
}

#[test]
fn python_async_and_tsx_components_parse_cleanly() {
    let reg = ParserRegistry::new();
    let py = "async def fetch_data(url):\n    return await client.get(url)\n";
    let py_parsed = reg.parse_file("svc/net.py", py, None).unwrap();
    assert_eq!(py_parsed.symbols.len(), 1);
    assert_eq!(py_parsed.symbols[0].name, "fetch_data");
    assert_eq!(py_parsed.symbols[0].kind, SymbolKind::Function);
    assert!(py_parsed
        .edges
        .iter()
        .any(|e| e.kind == edge_kind::CALLS && e.dst == "client.get"));

    let tsx = "export function Badge({ label }: { label: string }) {\n  return <span>{label}</span>;\n}\n";
    let tsx_parsed = reg.parse_file("ui/Badge.tsx", tsx, None).unwrap();
    assert_eq!(tsx_parsed.language, "typescript");
    assert!(tsx_parsed
        .symbols
        .iter()
        .any(|s| s.name == "Badge" && s.kind == SymbolKind::Function));
}

#[test]
fn trailing_ident_segment_and_per_file_import_aliases_across_languages() {
    assert_eq!(
        trailing_ident_segment("s.evaluateAdmitQueue"),
        "evaluateAdmitQueue"
    );
    assert_eq!(trailing_ident_segment("codes.ExitForCode"), "ExitForCode");
    assert_eq!(trailing_ident_segment("mod::fn"), "fn");
    assert_eq!(trailing_ident_segment("self.svc.charge"), "charge");
    assert_eq!(
        trailing_ident_segment("internal/daemon/queue.go::Server.evaluateAdmitQueue"),
        "evaluateAdmitQueue"
    );
    assert_eq!(trailing_ident_segment("mod::parse::<u32>"), "parse");
    assert_eq!(trailing_ident_segment("ptr->dispatch"), "dispatch");
    assert_eq!(trailing_ident_segment("crate::my_macro!"), "my_macro");
    assert_eq!(trailing_ident_segment("VR-207"), "VR-207");

    let reg = ParserRegistry::new();

    // Go: default package alias + explicit alias + blank import + receiver method call
    let go_src = r#"package main

import (
	"github.com/battlesnake/aira/internal/codes"
	errcodes "github.com/battlesnake/aira/internal/errpkg/v2"
	_ "github.com/battlesnake/aira/internal/sideeffect"
)

func run(s *Server) int {
	s.evaluateAdmitQueue()
	_ = errcodes.Format("bad")
	return codes.ExitForCode("E_NOT_FOUND")
}
"#;
    let go_parsed = reg.parse_file("cmd/aira/main.go", go_src, None).unwrap();
    assert!(go_parsed
        .imports
        .iter()
        .any(|i| i.alias == "codes" && i.target == "github.com/battlesnake/aira/internal/codes"));
    assert!(go_parsed
        .imports
        .iter()
        .any(|i| i.alias == "errcodes"
            && i.target == "github.com/battlesnake/aira/internal/errpkg/v2"));
    assert!(go_parsed.imports.iter().all(|i| i.alias != "_"));

    let exit_edge = go_parsed
        .edges
        .iter()
        .find(|e| e.kind == edge_kind::CALLS && e.dst == "codes.ExitForCode")
        .unwrap();
    assert_eq!(
        exit_edge.meta.as_ref().unwrap()["import_target"].as_str(),
        Some("github.com/battlesnake/aira/internal/codes")
    );
    let recv_edge = go_parsed
        .edges
        .iter()
        .find(|e| e.kind == edge_kind::CALLS && e.dst == "s.evaluateAdmitQueue")
        .unwrap();
    assert!(
        recv_edge.meta.is_none(),
        "receiver variable is not an import alias"
    );

    // Rust: use tree + alias + mod decl
    let rs_src = r#"mod submod;
use crate::codes::{ExitForCode, helper as h};
use crate::billing as bill;

pub fn caller() {
    submod::func();
    bill::charge();
    ExitForCode();
    h();
}
"#;
    let rs_parsed = reg.parse_file("src/caller.rs", rs_src, None).unwrap();
    assert!(rs_parsed
        .imports
        .iter()
        .any(|i| i.alias == "submod" && i.target == "submod"));
    assert!(rs_parsed
        .imports
        .iter()
        .any(|i| i.alias == "bill" && i.target == "crate::billing"));
    assert!(rs_parsed
        .imports
        .iter()
        .any(|i| i.alias == "h" && i.target == "crate::codes::helper"));
    let sub_call = rs_parsed
        .edges
        .iter()
        .find(|e| e.kind == edge_kind::CALLS && e.dst == "submod::func")
        .unwrap();
    assert_eq!(
        sub_call.meta.as_ref().unwrap()["import_target"].as_str(),
        Some("submod")
    );

    // Python: import as + from import + unresolved self.svc.charge
    let py_src = r#"import services.billing as bill
from services.auth import verify as check_auth

class Handler:
    def handle(self):
        check_auth()
        bill.invoice()
        return self.svc.charge()
"#;
    let py_parsed = reg.parse_file("services/handler.py", py_src, None).unwrap();
    assert!(py_parsed
        .imports
        .iter()
        .any(|i| i.alias == "bill" && i.target == "services.billing"));
    assert!(py_parsed
        .imports
        .iter()
        .any(|i| i.alias == "check_auth" && i.target == "services.auth.verify"));
    let bill_call = py_parsed
        .edges
        .iter()
        .find(|e| e.kind == edge_kind::CALLS && e.dst == "bill.invoice")
        .unwrap();
    assert_eq!(
        bill_call.meta.as_ref().unwrap()["import_target"].as_str(),
        Some("services.billing")
    );
    let self_call = py_parsed
        .edges
        .iter()
        .find(|e| e.kind == edge_kind::CALLS && e.dst == "self.svc.charge")
        .unwrap();
    assert!(self_call.meta.is_none());

    // TypeScript: namespace + named + default imports
    let ts_src = r#"import * as api from "./api";
import { Helper as H } from "./helper";

export function run(svc: any) {
    api.send();
    H();
    svc.charge();
}
"#;
    let ts_parsed = reg.parse_file("web/app.ts", ts_src, None).unwrap();
    assert!(ts_parsed
        .imports
        .iter()
        .any(|i| i.alias == "api" && i.target == "./api"));
    assert!(ts_parsed
        .imports
        .iter()
        .any(|i| i.alias == "H" && i.target == "./helper::Helper"));
}

// verifies: AIRA-433
#[test]
fn a_script_exports_names_of_its_own_and_of_other_files() {
    let source = "export function run() {}
export const a = 1, b = 2;
export class Box {}
export default function start() {}
export { run as go, Box };
export { poll, send as post } from './api';
export * from './all';
export * as api from './api';
function own() {}
export default () => 1;
";
    let parsed = ParserRegistry::new()
        .parse_file("a.ts", source, None)
        .unwrap();
    let own = parsed.exports.iter();
    let own: Vec<String> = own
        .map(|own| format!("{} {}={}", own.line, own.alias, own.target))
        .collect();
    assert_eq!(
        own,
        [
            "1 run=::run",
            "2 a=::a",
            "2 b=::b",
            "3 Box=::Box",
            "4 default=::start",
            "5 go=::run",
            "5 Box=::Box",
            "6 poll=./api::poll",
            "6 post=./api::send",
            "7 *=./all",
            "8 api=./api",
            "10 default=::",
        ]
    );
}

#[test]
fn go_generic_single_and_multi_type_arg_calls_captured_with_import_aliases() {
    assert_eq!(trailing_ident_segment("zzcodes.ZZGen[int]"), "ZZGen");
    assert_eq!(
        trailing_ident_segment("decodeResponseData[MyResp]"),
        "decodeResponseData"
    );

    let go_src = r#"package main

import (
	"reflect"
	"github.com/battlesnake/aira/internal/zzcodes"
)

type MyResp struct{}

func decodeResponseData[T any](raw []byte) T {
	var zero T
	return zero
}

func decodeRespData[T any](tag string, raw []byte) T {
	var zero T
	return zero
}

func runGenericCalls(raw string, ptr *MyResp) {
	b := []byte(raw)
	_ = (*MyResp)(ptr)
	_ = decodeResponseData[MyResp](b)
	_ = decodeRespData[MyResp]("ok", b)
	_ = zzcodes.ZZGen[int](1)
	_ = zzcodes.ZZMap[string, int](raw)
	_ = zzcodes.ZZPair[string, zzcodes.Item]("k", 2)
	_ = reflect.TypeFor[MyResp]()
}
"#;
    let reg = ParserRegistry::new();
    let parsed = reg.parse_file("cmd/aira/msg.go", go_src, None).unwrap();
    let call_dsts: Vec<&str> = parsed
        .edges
        .iter()
        .filter(|e| e.kind == edge_kind::CALLS && e.src == "cmd/aira/msg.go::runGenericCalls")
        .map(|e| e.dst.as_str())
        .collect();

    for expected in [
        "decodeResponseData",
        "decodeRespData",
        "zzcodes.ZZGen",
        "zzcodes.ZZMap",
        "zzcodes.ZZPair",
        "reflect.TypeFor",
    ] {
        assert!(
            call_dsts.contains(&expected),
            "missing Go generic call edge {expected:?} in {call_dsts:?}"
        );
    }
    assert!(
        !call_dsts
            .iter()
            .any(|d| d.contains("[]byte") || d.contains("*MyResp")),
        "slice/pointer type conversions must not emit call edges: {call_dsts:?}"
    );

    for pkg_call in ["zzcodes.ZZGen", "zzcodes.ZZMap", "zzcodes.ZZPair"] {
        let edge = parsed
            .edges
            .iter()
            .find(|e| e.kind == edge_kind::CALLS && e.dst == pkg_call)
            .unwrap();
        assert_eq!(
            edge.meta.as_ref().unwrap()["import_target"].as_str(),
            Some("github.com/battlesnake/aira/internal/zzcodes"),
            "expected import_target annotation on {pkg_call}"
        );
    }
}

/// `line kind dst`, with the owner in `<>`, the type of `self` in `[]` and the arms of a match.
fn uses(path: &str, source: &str, name: &str) -> Vec<String> {
    let registry = ParserRegistry::new();
    let extractor = registry.extractor_for_path(path).unwrap();
    let (_, uses) = extractor.parse_uses(path, source, name).unwrap();
    let show = |u: &intel_parse::NameUse| {
        let mut text = format!("{} {:?} {}", u.line, u.kind, u.path);
        if let Some(owner) = &u.owner {
            text.push_str(&format!(" <{owner}>"));
        }
        if let Some(on_self) = &u.on_self {
            text.push_str(&format!(" [{on_self}]"));
        }
        if let Some(site) = u.site {
            let rest = match site.wildcard {
                intel_parse::Wildcard::No => String::new(),
                intel_parse::Wildcard::At(line) => format!(" rest {line}"),
                intel_parse::Wildcard::Unknown => " rest unknown".to_string(),
            };
            text.push_str(&format!(" of {} at {}{rest}", site.arms, site.line));
        }
        text
    };
    uses.iter().map(show).collect()
}

fn assert_uses(path: &str, source: &str, name: &str, expected: &[&str]) {
    assert_eq!(uses(path, source, name), expected, "{name} in\n{source}");
}

// verifies: AIRA-433
#[test]
fn uses_of_a_rust_enum_and_its_variants() {
    let source = "\
use crate::tools::Tool;
#[derive(Debug)]
pub enum Tool {
    Inspect,
    Docs { page: u32 },
}
impl Tool {
    fn name(&self) -> &str {
        match self {
            Self::Inspect => \"inspect\",
            Self::Docs { .. } => \"docs\",
        }
    }
}
impl Shown for Tool {}
// A Tool in a comment.
fn run(tool: Tool) -> Option<Tool> {
    let other = Tool::Docs { page: 1 };
    if let Tool::Inspect = tool {}
    match other {
        x::Tool::Inspect if tool == Tool::Inspect => {}
        _ => {}
    }
    assert!(matches!(tool, Tool::Inspect | Tool::Docs { .. }));
    Tool::parse(\"Tool\").map(Tool::Inspect)
}
";
    assert_uses(
        "a.rs",
        source,
        "Tool",
        &[
            "1 Import crate::tools::Tool",
            "3 Definition Tool",
            "7 Type Tool",
            "10 Match Tool of 2 at 9 rest unknown",
            "11 Match Tool of 2 at 9 rest unknown",
            "15 Type Tool",
            "16 Text Tool",
            "17 Type Tool",
            "17 Type Tool",
            "18 Construct Tool",
            "19 Match Tool",
            "21 Match x::Tool of 2 at 20 rest 22",
            "21 Construct Tool",
            "24 Match Tool",
            "24 Match Tool",
            "25 Call Tool",
            "25 Text Tool",
            "25 Construct Tool",
        ],
    );
    assert_uses(
        "a.rs",
        source,
        "Docs",
        &[
            "5 Definition Docs <Tool>",
            "11 Match Self::Docs [Tool] of 2 at 9 rest unknown",
            "18 Construct Tool::Docs",
            "24 Match Tool::Docs",
        ],
    );
    assert_uses(
        "a.rs",
        source,
        "page",
        &["5 Definition page <Tool>", "18 Field Tool::Docs::page"],
    );
}

// verifies: AIRA-433
#[test]
fn uses_of_rust_functions_traits_and_fields() {
    let source = "\
use crate::queue::{push as put, Queue};
trait Backend: Send {
    fn apply(&self);
}
impl<T: Clone> Backend for Cpu<T> {
    fn apply(&self) {
        self.apply();
        self.inner.apply();
    }
}
fn a(b: &dyn Backend, list: Vec<Cpu>) {
    b.apply();
    put::<u8>(1);
    crate::queue::push(2);
    list.iter().map(crate::queue::push);
    println!(\"{}\", push(3));
    (list.len()).apply();
}
fn b(push: u8) {
    let q = Queue { len: push, push };
    q.push += q.push();
    let len = len(q.len);
    len;
}
";
    assert_uses(
        "a.rs",
        source,
        "Backend",
        &[
            "2 Definition Backend",
            "5 Implements Backend <Cpu>",
            "11 Type Backend",
        ],
    );
    assert_uses(
        "a.rs",
        source,
        "apply",
        &[
            "3 Definition apply <Backend>",
            "6 Definition apply <Cpu>",
            "7 Call self.apply [Cpu]",
            "8 Call self.inner.apply",
            "12 Call b.apply",
            "17 Call ?.apply",
        ],
    );
    assert_uses(
        "a.rs",
        source,
        "push",
        &[
            "1 Import crate::queue::push",
            "1 Import crate::queue::push",
            "13 Call put",
            "14 Call crate::queue::push",
            "15 Value crate::queue::push",
            "16 Call push",
            "19 Local push",
            "20 Local push",
            "20 Field Queue::push",
            "21 Field q.push",
            "21 Call q.push",
        ],
    );
    assert_uses(
        "a.rs",
        source,
        "len",
        &[
            "17 Call list.len",
            "20 Field Queue::len",
            "22 Local len",
            "22 Call len",
            "22 Field q.len",
            "23 Local len",
        ],
    );
}

// verifies: AIRA-433
#[test]
fn uses_in_python() {
    let source = "\
from .store import Store, load
import app.store as st
LIMIT = 3
class Local(Store):
    size: int = LIMIT
    def load(self, x: \"Store\"):
        self.load(x)
        return super().load(Store(size=1), LIMIT)
def f(load, *, size=LIMIT) -> Store:
    return load(size)
@load
def g(items):
    st.load(1)
    size = 2
    match items:
        case Store(size=1):
            pass
        case Kind.LIMIT | 3:
            pass
        case other:
            pass
    return [load for load in items]
";
    assert_uses(
        "a.py",
        source,
        "Store",
        &[
            "1 Import .store.Store",
            "4 Implements Store <Local>",
            "6 Type Store",
            "8 Construct Store",
            "9 Type Store",
            "16 Match Store of 3 at 15 rest 20",
        ],
    );
    assert_uses(
        "a.py",
        source,
        "load",
        &[
            "1 Import .store.load",
            "6 Definition load <Local>",
            "7 Call self.load [Local]",
            "8 Call ?.load",
            "9 Local load",
            "10 Local load",
            "11 Call load",
            "13 Call st.load",
            "22 Local load",
            "22 Local load",
        ],
    );
    assert_uses(
        "a.py",
        source,
        "size",
        &[
            "5 Definition size <Local>",
            "8 Field Store.size",
            "9 Local size",
            "10 Local size",
            "14 Local size",
            "16 Field Store.size",
        ],
    );
    assert_uses(
        "a.py",
        source,
        "LIMIT",
        &[
            "3 Definition LIMIT",
            "5 Value LIMIT",
            "8 Value LIMIT",
            "9 Value LIMIT",
            "18 Match Kind.LIMIT of 3 at 15 rest 20",
        ],
    );
}

// verifies: AIRA-433
#[test]
fn uses_in_go() {
    let source = "\
package a
import \"x/store\"
type Kind int
const Big Kind = 1
type Box struct {
\tstore.Base
\tSize int
}
type Runner interface{ Run(k Kind) error }
func (b *Box) Run(k Kind) error {
\tswitch k {
\tcase Big:
\tdefault:
\t}
\tb.Run(k)
\tstore.Run(Box{Size: 1}, b.Size)
\tlist := []Box{{Size: 2}}
\tRun := list
\treturn Run
}
func use(v any) Kind {
\tswitch v := v.(type) {
\tcase *Box:
\t\treturn Kind(v.Size)
\t}
\treturn Big
}
";
    assert_uses(
        "a.go",
        source,
        "Run",
        &[
            "9 Definition Run <Runner>",
            "10 Definition Run <Box>",
            "15 Call b.Run [Box]",
            "16 Call store.Run",
            "18 Local Run",
            "19 Local Run",
        ],
    );
    assert_uses(
        "a.go",
        source,
        "Box",
        &[
            "5 Definition Box",
            "10 Type Box",
            "16 Construct Box",
            "17 Construct Box",
            "23 Match Box of 1 at 22",
        ],
    );
    assert_uses(
        "a.go",
        source,
        "Big",
        &[
            "4 Definition Big",
            "12 Match Big of 2 at 11 rest 13",
            "26 Value Big",
        ],
    );
    assert_uses(
        "a.go",
        source,
        "Size",
        &[
            "7 Definition Size <Box>",
            "16 Field Box.Size",
            "16 Field b.Size [Box]",
            "17 Field ?.Size",
            "24 Field v.Size",
        ],
    );
    assert_uses("a.go", source, "Base", &["6 Implements store.Base <Box>"]);
}

// verifies: AIRA-433
#[test]
fn uses_in_typescript_and_c() {
    let source = "\
import { Board as B, poll } from './board';
export enum Kind { Big, Small }
interface Wide extends B { size: number }
export class Part extends B implements Wide {
  size = 1;
  poll(kind: Kind): B {
    switch (kind) {
      case Kind.Big: return new B<Kind>({ size: 1 });
      default: return this.poll(kind);
    }
  }
}
const view = <Part size={1} />;
export const run = (poll) => poll(Kind.Small);
poll();
";
    assert_uses(
        "a.tsx",
        source,
        "Board",
        &[
            "1 Import ./board::Board",
            "1 Import ./board::Board",
            "3 Implements B <Wide>",
            "4 Implements B <Part>",
            "6 Type B",
            "8 Construct B",
        ],
    );
    assert_uses(
        "a.tsx",
        source,
        "Kind",
        &[
            "2 Definition Kind",
            "6 Type Kind",
            "8 Match Kind of 2 at 7 rest 9",
            "8 Type Kind",
            "14 Value Kind",
        ],
    );
    assert_uses(
        "a.tsx",
        source,
        "poll",
        &[
            "1 Import ./board::poll",
            "6 Definition poll <Part>",
            "9 Call this.poll [Part]",
            "14 Local poll",
            "14 Local poll",
            "15 Call poll",
        ],
    );
    let c = "\
#define TWICE(x) add(x, x)
struct node { int size; struct node *next; };
enum mode { FAST, SLOW };
int add(int a, int b);
int add(int a, int b) { return a + b; }
int run(struct node *n, enum mode m) {
  int add2 = add(n->size, n->next->size);
  switch (m) { case FAST: return 1; default: break; }
  return add2;
}
";
    assert_uses(
        "a.c",
        c,
        "add",
        &[
            "1 Call add",
            "4 Definition add",
            "5 Definition add",
            "7 Call add",
        ],
    );
    assert_uses(
        "a.c",
        c,
        "size",
        &[
            "2 Definition size <node>",
            "7 Field n.size",
            "7 Field n.next.size",
        ],
    );
    assert_uses(
        "a.c",
        c,
        "FAST",
        &["3 Definition FAST <mode>", "8 Match FAST of 2 at 8 rest 8"],
    );
}

// verifies: AIRA-433
#[test]
fn a_name_in_a_long_text_has_the_line_that_it_stands_on() {
    let python = "\"\"\"Loads.\n\nNot `load` alone.\n\"\"\"\n\n\ndef load():\n    pass\n";
    let expected = ["3 Text load", "7 Definition load"];
    assert_uses("a.py", python, "load", &expected);
    let rust = "/* One.\n   See load. */\nfn load() {}\n";
    let expected = ["2 Text load", "3 Definition load"];
    assert_uses("a.rs", rust, "load", &expected);
}

/// Review round 2, blocker 3: `Some(_)` takes every other variant, but not every value. Whether
/// the name stands in the place of the open part is not asked, so `Kind::B(_)` is not denied to be
/// one either.
// verifies: AIRA-433
#[test]
fn a_wildcard_beside_a_nested_name_is_not_denied() {
    let rust = |first: &str, arm: &str| {
        let text = format!("fn f(k: K) {{\n    match k {{\n        {first} => {{}}\n        {arm} => {{}}\n        None => {{}}\n    }}\n}}\n");
        uses("a.rs", &text, "Kind")[0].clone()
    };
    for (first, arm, rest) in [
        ("Some(Kind::A)", "Some(_)", " rest unknown"),
        ("Some(Kind::A)", "Some(other)", " rest unknown"),
        ("Some(Kind::A)", "Some(Kind::B(_))", " rest unknown"),
        ("Some(Kind::A)", "(..)", " rest 4"),
        ("Some(Kind::A)", "_", " rest 4"),
        ("Some(Kind::A)", "Some(Kind::B)", ""),
        ("(Kind::A, 1)", "(_, 2)", " rest unknown"),
        ("(Kind::A,)", "(x,) if x.is_b()", " rest unknown"),
        ("(1, Kind::A)", "(x, _) if x > 1", " rest unknown"),
        ("[Kind::A, 1]", "[_, ..]", " rest unknown"),
        ("Way { kind: Kind::A }", "Way { .. }", " rest unknown"),
        ("&Some(Kind::A)", "&Some(_)", " rest unknown"),
        ("Kind::A(Some(1))", "Kind::B(_)", " rest unknown"),
        ("Kind::A { x: 1 }", "Kind::B { .. }", " rest unknown"),
        ("k @ (Kind::A | Kind::C)", "Kind::B", ""),
        ("&Kind::A", "&Kind::B(_)", " rest unknown"),
        ("&Kind::A", "&Kind::B", ""),
    ] {
        let expected = format!("3 Match Kind of 3 at 2{rest}");
        assert_eq!(rust(first, arm), expected, "{first} / {arm}");
    }
    for (first, arm, rest) in [
        ("(Kind.A, 1)", "(_, 1)", " rest unknown"),
        ("[Kind.A]", "[Kind.B]", ""),
        ("Way(kind=Kind.A)", "Way()", " rest unknown"),
        ("Kind.A | Kind.B", "Kind.C", ""),
        ("Kind(x=1)", "Kind(x=y)", " rest unknown"),
        ("Kind.A", "_ as name", " rest 5"),
    ] {
        let text = format!("def f(k):\n    match k:\n        case {first}:\n            pass\n        case {arm}:\n            pass\n");
        let found = &uses("a.py", &text, "Kind")[0];
        let expected = format!("3 Match Kind of 2 at 2{rest}");
        assert_eq!(*found, expected, "{first} / {arm}");
    }
}

// verifies: AIRA-433
#[test]
fn self_and_variables_are_not_the_modules_of_their_name() {
    assert_uses(
        "a.rs",
        "struct Q;\nimpl Q {\n    fn f(&self) {\n        self::push();\n        self.push();\n        Self::push();\n    }\n}\n",
        "push",
        &["4 Call self::push", "5 Call self.push [Q]", "6 Call Self::push [Q]"],
    );
    assert_uses(
        "a.js",
        "class Q {\n  f() {\n    this.push();\n    [].map(() => this.push());\n    [].map(function () { this.push(); });\n    return { g() { this.push(); } };\n  }\n}\n",
        "push",
        &["3 Call this.push [Q]", "4 Call this.push [Q]", "5 Call this.push", "6 Call this.push"],
    );
    assert_uses(
        "a.rs",
        "fn f() {\n    // A small box.\n    push(1);\n    q.\n        push(2);\n}\n",
        "push",
        &["3 Call push", "5 Call q.push"],
    );
    let registry = ParserRegistry::new();
    let go = "package a\n\nfunc f(store Store) {\n\tstore.Open()\n}\n\nfunc g() {\n\tstore.Open()\n\tstore := New()\n\tstore.Open()\n}\n";
    let (_, uses) = registry
        .extractor_for_path("a.go")
        .unwrap()
        .parse_uses("a.go", go, "Open")
        .unwrap();
    let on_variable: Vec<bool> = uses.iter().map(|own| own.is_unclear).collect();
    assert_eq!(on_variable, [true, false, true]);
}
