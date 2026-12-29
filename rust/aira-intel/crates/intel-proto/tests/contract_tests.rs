use std::collections::{BTreeMap, HashMap};

use intel_proto::{
    codes, cosine_similarity, decode_f16_le, edge_kind, encode_f16_le, estimate_tokens,
    expand_fts_or_query, f16_to_f32, f32_to_f16, glob_matches, json_tokens, redact_secrets,
    split_identifier_tokens, AiraConfigSubset, CallerGroups, CheckerOutcome, CheckerStatus,
    CitationsConfig, CommitRecord, DiagnoseParams, DiagnoseResult, DiffDiagnosticsReport,
    DocSection, DocWeightRule, DocsConfig, DocsOperation, DocsParams, DocsResult, DoctorCheck,
    DoctorParams, DoctorResult, DraftCitation, DraftClaim, DraftEdge, EdgeConfidence, EdgeRecord,
    EdgesPluginInput, EdgesPluginLine, EmbedParams, EmbedResult, EmbedScope, ExclusionsSummary,
    FailureCluster, GpuConfig, GpuMapSummary, HealthData, ImpactOperation, ImpactParams,
    ImpactPluginInput, ImpactPluginOutput, ImpactResult, IndexState, IndexStatus, InspectBatchItem,
    InspectOperation, InspectParams, InspectResult, IntelConfig, LanguageCount, LedgerRecord,
    LogParserPluginInput, LogParserPluginOutput, MetricsParams, MetricsResult, MetricsToolSummary,
    PingData, PluginLogFailure, PluginMode, PluginsConfig, PreflightReport, RepoMapResult,
    ResponseStatus, RpcRequest, RpcResponse, ScoutDraft, ScoutParams, SourceSlice, SymbolKind,
    SymbolRecord, TokenBudget, ToolName, TopDocSummary, UnitCount, UnitGlob, VerificationError,
    VerificationErrorKind, VerifiedBrief, VerifiedCitation, DEFAULT_BUDGET_TOKENS,
    MAX_BUDGET_TOKENS, MAX_INSPECT_BATCH, PROTOCOL_VERSION,
};
use serde_json::json;

#[test]
fn intel_config_roundtrip_and_validation() {
    let raw = json!({
        "schema": 2,
        "project": { "slug": "fastest-ee" },
        "store": {
            "format": "entry-v1",
            "dir": ".aira/entries",
            "classes": [{
                "name": "tickets",
                "prefixes": ["VR"],
                "statuses": ["open", "done", "superseded"],
                "dead": ["superseded"],
                "default_status": "open"
            }]
        },
        "lease": { "ttl_seconds": 900, "heartbeat_seconds": 30 },
        "intel": {
            "languages": ["python", "javascript", "markdown"],
            "exclude_globs": ["vendor/**", ".claude/worktrees/**"],
            "unit_globs": [
                {"kind": "service", "glob": "fastest_ee/services/*/**"},
                {"kind": "lib", "glob": "fastest_ee/libs/*/**"}
            ],
            "citations": {
                "covers_regex": "\\bcovers:\\s*([A-Z]+-\\d+)",
                "verifies_regex": "\\bverifies:\\s*([A-Z]+-\\d+)"
            },
            "docs": {
                "weights": [
                    {"glob": "docs/MAP.md", "weight": 120},
                    {"glob": "docs/retired/**", "weight": 5, "retired": true}
                ],
                "index_files": ["docs/README.md"]
            },
            "plugins": {
                "edges": ["python3", "scripts/intel_edges_plugin.py"],
                "impact": ["python3", "scripts/intel_impact_plugin.py"],
                "log_parsers": ["python3", "scripts/intel_logs_plugin.py"]
            },
            "checkers": {
                "ruff": ["ruff", "check", "--output-format=json"]
            },
            "gpu": {
                "llm_url": "http://127.0.0.1:18421/v1",
                "embed_url": "http://localhost:18422/v1",
                "embed_model": "qwen3-embedding:0.6b",
                "llm_model": "qwen2.5-coder:7b",
                "vram_budget": "9G",
                "max_slots": 3,
                "scout_timeout_ms": 9000
            }
        }
    });

    let cfg: AiraConfigSubset = serde_json::from_value(raw).expect("parse schema-2 config");
    assert_eq!(cfg.schema, 2);
    let store = cfg.store.as_ref().expect("store present");
    let cls = store.class_for_prefix("VR").expect("VR class");
    assert!(cls.is_dead_status("superseded"));
    assert!(!cls.is_dead_status("open"));

    let intel = cfg.intel.expect("intel block present");
    intel.validate().expect("valid intel config");
    assert_eq!(intel.languages, vec!["python", "javascript", "markdown"]);
    assert_eq!(intel.docs.weights.len(), 2);
    assert!(!intel.docs.weights[0].retired);
    assert!(intel.docs.weights[1].retired);
    assert_eq!(intel.gpu.effective_max_slots(), 3);
    assert_eq!(intel.gpu.effective_scout_timeout_ms(), 9000);

    let reserialized = serde_json::to_string(&intel).expect("serialize intel");
    let reparsed: IntelConfig = serde_json::from_str(&reserialized).expect("reparse intel");
    assert_eq!(intel, reparsed);
}

#[test]
fn intel_config_defaults_and_rejects_invalid_and_unknown_fields() {
    let empty: IntelConfig = serde_json::from_str("{}").expect("empty intel config");
    empty.validate().expect("empty intel config is valid");
    assert!(empty.gpu.llm_url.is_none());
    assert!(empty.gpu.embed_url.is_none());
    assert_eq!(empty.gpu.effective_max_slots(), 2);
    assert_eq!(empty.gpu.effective_vram_budget(), "9G");
    assert_eq!(empty.gpu.effective_scout_timeout_ms(), 9000);
    assert_eq!(empty.gpu.effective_max_output_tokens(), 1024);

    // Invalid max_output_tokens (0 or > MAX_BUDGET_TOKENS) must be rejected
    for bad_tok in [0u32, MAX_BUDGET_TOKENS + 1] {
        let bad_gpu = IntelConfig {
            gpu: GpuConfig {
                max_output_tokens: Some(bad_tok),
                ..Default::default()
            },
            ..Default::default()
        };
        assert!(
            bad_gpu.validate().is_err(),
            "must reject max_output_tokens={bad_tok}"
        );
    }

    // Unknown field inside intel must be rejected
    let unknown = serde_json::from_str::<IntelConfig>(r#"{"unknown_key": true}"#);
    assert!(unknown.is_err());

    // Non-loopback GPU URL, userinfo smuggling, and non-http schemes must be rejected
    for bad_url in [
        "https://api.example.com/v1",
        "http://127.0.0.1:80@evil.com/v1",
        "http://localhost@evil.com:18421/v1",
        "https://127.0.0.1:18421/v1",
        "http://127.0.0.1:0/v1",
    ] {
        let bad_gpu = IntelConfig {
            gpu: GpuConfig {
                llm_url: Some(bad_url.into()),
                ..Default::default()
            },
            ..Default::default()
        };
        assert!(bad_gpu.validate().is_err(), "must reject {bad_url}");
    }
    let ipv6_gpu = IntelConfig {
        gpu: GpuConfig {
            llm_url: Some("http://[::1]:18421/v1".into()),
            ..Default::default()
        },
        ..Default::default()
    };
    ipv6_gpu.validate().expect("loopback ipv6 valid");

    // Invalid regex rejected
    let bad_re = IntelConfig {
        citations: CitationsConfig {
            covers_regex: Some("[unclosed".into()),
            verifies_regex: None,
        },
        ..Default::default()
    };
    assert!(bad_re.validate().is_err());

    // Empty plugin argv rejected
    let bad_plugin = IntelConfig {
        plugins: PluginsConfig {
            edges: Some(vec![]),
            ..Default::default()
        },
        ..Default::default()
    };
    assert!(bad_plugin.validate().is_err());

    // Unused struct constructors sanity check
    let _u = UnitGlob {
        kind: "lib".into(),
        glob: "src/**".into(),
    };
    let _d = DocsConfig {
        weights: vec![DocWeightRule {
            glob: "docs/**".into(),
            weight: 60,
            retired: false,
        }],
        index_files: vec![],
    };
    let mut checkers = HashMap::new();
    checkers.insert("ruff".into(), vec!["ruff".into()]);
    let valid_checkers = IntelConfig {
        checkers,
        ..Default::default()
    };
    valid_checkers.validate().expect("valid checkers");
}

#[test]
fn rpc_envelopes_and_tristate_honesty() {
    let req = RpcRequest::new(
        "req-1",
        "/repo/.git",
        "/repo-wt",
        ToolName::AiraInspect,
        json!({"target": "src/app.py", "operation": "target"}),
    );
    let line = serde_json::to_string(&req).expect("serialize request");
    assert!(!line.contains('\n'));
    let parsed: RpcRequest = serde_json::from_str(&line).expect("deserialize request");
    assert_eq!(parsed.protocol_version, PROTOCOL_VERSION);
    assert_eq!(parsed.tool, ToolName::AiraInspect);
    assert!(parsed.tool.requires_repo_scope());
    assert!(!ToolName::Health.requires_repo_scope());
    assert!(!ToolName::Ping.requires_repo_scope());

    let ok_resp = RpcResponse::ok(
        "req-1",
        Some(IndexState::ready("1dfd9df0", 3)),
        json!({"target": "src/app.py"}),
        false,
        7,
    );
    assert!(ok_resp.ok);
    assert_eq!(ok_resp.status, ResponseStatus::Ok);
    assert_eq!(
        ok_resp.index_state.as_ref().unwrap().status,
        IndexStatus::Ready
    );
    assert!(ok_resp.index_state.as_ref().unwrap().complete);

    let partial = RpcResponse::partial_facts(
        "req-2",
        "GPU sidecar unavailable",
        Some(IndexState::ready("1dfd9df0", 0)),
        json!({"gaps": ["gpu offline"]}),
        false,
        12,
    );
    assert!(partial.ok);
    assert_eq!(partial.status, ResponseStatus::PartialFactsOnly);
    assert_eq!(partial.code.as_deref(), Some(codes::W_INTEL_PARTIAL_FACTS));

    let uneval = RpcResponse::unevaluated(
        "req-3",
        codes::U_INTEL_INDEX_BUILDING,
        "base index still building",
        Some(IndexState::building(Some("1dfd9df0".into()))),
        2,
    );
    assert!(!uneval.ok);
    assert_eq!(uneval.status, ResponseStatus::Unevaluated);
    assert!(!uneval.index_state.as_ref().unwrap().complete);

    let err_resp = RpcResponse::error(
        "req-4",
        codes::E_INTEL_PROTOCOL,
        "unsupported protocol_version",
        None,
        1,
    );
    assert!(!err_resp.ok);
    assert_eq!(err_resp.status, ResponseStatus::Error);

    let wire = serde_json::to_string(&uneval).expect("serialize uneval");
    let roundtrip: RpcResponse = serde_json::from_str(&wire).expect("deserialize uneval");
    assert_eq!(uneval, roundtrip);

    // Lifecycle payloads
    let ping = PingData {
        pong: true,
        protocol_version: PROTOCOL_VERSION,
        version: "0.1.0".into(),
    };
    let health = HealthData {
        version: "0.1.0".into(),
        pid: 42,
        uptime_ms: 1000,
        socket_path: "/run/user/1000/aira/intel.sock".into(),
        gpu_configured: false,
        gpu_slots_total: 0,
        gpu_slots_in_use: 0,
        read_workers: 4,
        read_workers_busy: 4,
        read_queue: 7,
    };
    assert_eq!(
        serde_json::from_str::<PingData>(&serde_json::to_string(&ping).unwrap()).unwrap(),
        ping
    );
    assert_eq!(
        serde_json::from_str::<HealthData>(&serde_json::to_string(&health).unwrap()).unwrap(),
        health
    );
}

#[test]
fn five_mcp_tools_payloads_roundtrip() {
    let inspect_params: InspectParams = serde_json::from_value(json!({
        "target": "src/foo.py",
        "operation": "symbol",
        "names": ["compute"],
        "include_slices": true,
        "budget_tokens": 450,
        "scope_dir": "/abs/wt"
    }))
    .expect("inspect params");
    assert_eq!(inspect_params.operation, InspectOperation::Symbol);

    let inspect_res = InspectResult {
        target: "src/foo.py".into(),
        operation: InspectOperation::Target,
        resolved_path: Some("src/foo.py".into()),
        symbols: vec![SymbolRecord {
            id: "src/foo.py::compute".into(),
            name: "compute".into(),
            qualified_name: "foo.compute".into(),
            kind: SymbolKind::Function,
            language: "python".into(),
            file: "src/foo.py".into(),
            start_line: 36,
            end_line: 48,
            signature: Some("def compute(x: int) -> int".into()),
            doc: None,
            parent_symbol: None,
            is_test: false,
            blob_sha: Some("abc123".into()),
        }],
        doc: None,
        entries: Vec::new(),
        matches: Vec::new(),
        slices: vec![],
        callers: CallerGroups::default(),
        callees: vec![],
        tests: vec![],
        covers_ids: vec!["AIRA-1".into()],
        verifies_ids: vec![],
        test_command: Some("pytest tests/test_foo.py".into()),
        recent_commits: vec![CommitRecord {
            sha: "1dfd9df0".into(),
            short_sha: "1dfd9df0".into(),
            author: "dev".into(),
            timestamp: 1_700_000_000,
            subject: "update compute".into(),
            files: vec!["src/foo.py".into()],
            ledger_ids: vec!["AIRA-1".into()],
        }],
        warnings: vec![],
        batch: vec![],
    };
    let s = serde_json::to_string(&inspect_res).unwrap();
    assert!(!s.contains("\"batch\""));
    assert_eq!(
        serde_json::from_str::<InspectResult>(&s).unwrap(),
        inspect_res
    );

    let docs_params: DocsParams = serde_json::from_value(json!({
        "operation": "section",
        "path": "docs/MAP.md",
        "section": "§2.1"
    }))
    .unwrap();
    assert_eq!(docs_params.operation, DocsOperation::Section);
    let docs_res = DocsResult {
        operation: DocsOperation::Toc,
        sections: vec![DocSection {
            path: "docs/MAP.md".into(),
            heading: "Overview".into(),
            level: 2,
            section_num: Some("2.1".into()),
            slug: "overview".into(),
            start_line: 10,
            end_line: 35,
            token_estimate: 120,
            weight: 120,
            retired: false,
            blob_sha: None,
        }],
        slices: vec![],
        ledger_entries: vec![],
        index_hints: vec![],
        retired_warnings: vec![],
        repo_map: None,
    };
    let docs_wire = serde_json::to_string(&docs_res).unwrap();
    assert!(!docs_wire.contains("\"repo_map\""));
    assert_eq!(
        serde_json::from_str::<DocsResult>(&docs_wire).unwrap(),
        docs_res
    );

    let impact_params: ImpactParams = serde_json::from_value(json!({
        "operation": "preflight",
        "targets": ["src/foo.py"],
        "base": "origin/master"
    }))
    .unwrap();
    assert_eq!(impact_params.operation, ImpactOperation::Preflight);
    let impact_res = ImpactResult {
        operation: ImpactOperation::Preflight,
        preflight: Some(PreflightReport {
            changed_paths: vec!["src/foo.py".into()],
            suites: vec!["unit".into()],
            test_paths: vec!["tests/test_foo.py".into()],
            ..Default::default()
        }),
        diagnostics: Some(DiffDiagnosticsReport::default()),
        pr_snapshot: None,
        structured: None,
    };
    assert_eq!(
        serde_json::from_str::<ImpactResult>(&serde_json::to_string(&impact_res).unwrap()).unwrap(),
        impact_res
    );

    let diag_params: DiagnoseParams = serde_json::from_value(json!({
        "job_name": "pytest-unit",
        "include_slices": true
    }))
    .unwrap();
    assert_eq!(diag_params.job_name.as_deref(), Some("pytest-unit"));
    let diag_res = DiagnoseResult {
        source: "pytest-unit".into(),
        tool: Some("pytest".into()),
        total_failures: 1,
        clusters: vec![FailureCluster {
            id: "c1".into(),
            fingerprint: "AssertionError:foo.py:42".into(),
            count: 1,
            summary: "AssertionError: expected 2, got 3".into(),
            file: Some("tests/test_foo.py".into()),
            line: Some(15),
            callee_file: Some("src/foo.py".into()),
            callee_line: Some(42),
            test_slice: Some(SourceSlice {
                path: "tests/test_foo.py".into(),
                start_line: 10,
                end_line: 20,
                content: "assert compute(1) == 2".into(),
                symbol: Some("test_compute".into()),
                truncated: false,
                redacted: false,
            }),
            callee_slice: None,
            rule_doc: None,
            rerun_cmd: Some("pytest tests/test_foo.py -k test_compute".into()),
            raw_excerpt: None,
        }],
        warnings: vec![],
    };
    assert_eq!(
        serde_json::from_str::<DiagnoseResult>(&serde_json::to_string(&diag_res).unwrap()).unwrap(),
        diag_res
    );

    let scout_params: ScoutParams = serde_json::from_value(json!({
        "question": "How does admission control interact with VRAM?",
        "max_tokens": 500
    }))
    .unwrap();
    assert_eq!(scout_params.max_tokens, Some(500));
}

#[test]
fn plugin_contracts_and_verifier_gate_roundtrip() {
    let edges_in = EdgesPluginInput {
        worktree_dir: "/wt".into(),
        changed_files: vec!["a.py".into()],
        mode: PluginMode::Delta,
    };
    assert_eq!(
        serde_json::from_str::<EdgesPluginInput>(&serde_json::to_string(&edges_in).unwrap())
            .unwrap(),
        edges_in
    );

    let edge_line: EdgesPluginLine = serde_json::from_value(json!({
        "src": "svc_a::send",
        "dst": "svc_b::recv",
        "kind": "mesh_calls",
        "file": "svc_a/client.py",
        "line": 12
    }))
    .unwrap();
    let rec: EdgeRecord = edge_line.into();
    assert_eq!(rec.confidence, EdgeConfidence::Plugin);
    assert_eq!(rec.kind, edge_kind::MESH_CALLS);

    let impact_in = ImpactPluginInput {
        worktree_dir: "/wt".into(),
        paths: vec!["a.py".into()],
        base_sha: Some("1dfd9df0".into()),
    };
    assert!(serde_json::to_string(&impact_in).is_ok());
    let impact_out: ImpactPluginOutput = serde_json::from_value(json!({
        "suites": ["engine"],
        "test_paths": ["tests/test_a.py"],
        "review_tier": "tier-2",
        "docs_only": false,
        "boundaries": ["engine->api"],
        "ratchets": ["dup-ratchet"],
        "warnings": []
    }))
    .unwrap();
    assert_eq!(impact_out.suites, vec!["engine"]);

    let log_in = LogParserPluginInput {
        log_path: "/logs/run.log".into(),
        worktree_dir: "/wt".into(),
    };
    assert!(serde_json::to_string(&log_in).is_ok());
    let log_out = LogParserPluginOutput {
        handled: true,
        tool: Some("dup-ratchet".into()),
        failures: vec![PluginLogFailure {
            id: "dup-1".into(),
            summary: "duplicate block exceeded budget".into(),
            file: Some("src/a.py".into()),
            line: Some(10),
            callee_file: None,
            callee_line: None,
            rule_doc: Some("docs/quality.md#ratchet".into()),
            rerun_cmd: Some("make check-dup".into()),
        }],
    };
    assert_eq!(
        serde_json::from_str::<LogParserPluginOutput>(&serde_json::to_string(&log_out).unwrap())
            .unwrap(),
        log_out
    );

    // Verifier schemas
    let draft = ScoutDraft {
        claims: vec![DraftClaim {
            text: "A calls B".into(),
            evidence_ids: vec!["e1".into()],
        }],
        citations: vec![DraftCitation {
            id: "e1".into(),
            path: "src/a.py".into(),
            start_line: 10,
            end_line: 20,
            anchor: "def call_b(".into(),
        }],
        edges: vec![DraftEdge {
            src: "src/a.py::call_b".into(),
            dst: "src/b.py::b".into(),
            kind: edge_kind::CALLS.into(),
        }],
        ledger_ids: vec!["VR-207".into()],
        test_targets: vec!["tests/test_a.py".into()],
        gaps: vec![],
    };
    assert_eq!(
        serde_json::from_str::<ScoutDraft>(&serde_json::to_string(&draft).unwrap()).unwrap(),
        draft
    );

    let verr = VerificationError {
        kind: VerificationErrorKind::AnchorMismatch,
        item_ref: "citation:e1".into(),
        detail: "anchor not found in lines 10..=20".into(),
        hint: Some("found on line 36".into()),
    };
    assert_eq!(
        serde_json::from_str::<VerificationError>(&serde_json::to_string(&verr).unwrap()).unwrap(),
        verr
    );

    let brief = VerifiedBrief {
        status: ResponseStatus::Ok,
        claims: draft.claims,
        citations: vec![VerifiedCitation {
            id: "e1".into(),
            path: "src/a.py".into(),
            start_line: 10,
            end_line: 20,
            anchor: "def call_b(".into(),
            snippet: Some("def call_b(): pass".into()),
            retired: false,
        }],
        edges: vec![rec],
        ledger_entries: vec![LedgerRecord {
            id: "VR-207".into(),
            class: Some("tickets".into()),
            status: "open".into(),
            is_dead: false,
            title: "Verify mesh call".into(),
            file: ".aira/entries/VR-207.md".into(),
            fields: BTreeMap::new(),
            body_excerpt: None,
        }],
        test_targets: vec!["tests/test_a.py".into()],
        budget_tokens_used: 140,
        retired_warnings: vec![],
        gaps: vec![],
        retries_used: 0,
    };
    assert_eq!(
        serde_json::from_str::<VerifiedBrief>(&serde_json::to_string(&brief).unwrap()).unwrap(),
        brief
    );
}

#[test]
fn token_budget_tracks_and_truncates_utf8_safely() {
    assert_eq!(estimate_tokens(""), 0);
    assert!(estimate_tokens("fn main() {}") >= 3);

    let mut budget = TokenBudget::from_optional(None, DEFAULT_BUDGET_TOKENS);
    assert_eq!(budget.limit(), DEFAULT_BUDGET_TOKENS);
    assert!(budget.try_consume(100));
    assert_eq!(budget.used(), 100);
    assert_eq!(budget.remaining(), DEFAULT_BUDGET_TOKENS - 100);

    // Clamps to MAX_BUDGET_TOKENS
    let huge = TokenBudget::new(999_999);
    assert_eq!(huge.limit(), MAX_BUDGET_TOKENS);

    // Multibyte UTF-8 truncation must never panic
    let mut tiny = TokenBudget::new(4);
    let (out, truncated) = tiny.truncate_text("§2.3 — café résumé naïve — long text here");
    assert!(truncated);
    assert!(out.ends_with('…'));
    assert!(tiny.is_exhausted());

    // Characters that JSON escapes are charged what they cost on the wire.
    let escaped = "\"\\\n\u{1}".repeat(100);
    for limit in 0..60 {
        let mut budget = TokenBudget::new(limit);
        let (out, truncated) = budget.truncate_text(&escaped);
        assert!(truncated && budget.used() <= limit);
        assert!(out.is_empty() || json_tokens(&out) <= limit, "{limit}");
    }
}

#[test]
fn redact_secrets_catches_common_credentials() {
    let sample = "\
AWS=AKIA1234567890ABCDEF
GH=ghp_1234567890abcdefghij1234567890abcd
ANTH=sk-ant-api03-abcdef1234567890abcdef
Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.payload.sig
url=https://alice:supersecretpass@internal.example.local/api
api_key = \"my_super_secret_token_value_123\"
-----BEGIN RSA PRIVATE KEY-----
MIIEpAIBAAKCAQEAtest
-----END RSA PRIVATE KEY-----
safe_value = 42";

    assert!(redact_secrets(sample).redacted);
    let res = redact_secrets(sample);
    assert!(res.redacted);
    assert!(res.count >= 7);
    assert!(!res.text.contains("AKIA1234567890ABCDEF"));
    assert!(!res.text.contains("ghp_1234567890"));
    assert!(!res.text.contains("sk-ant-api03"));
    assert!(!res.text.contains("eyJhbGciOiJIUzI1NiIs"));
    assert!(!res.text.contains("supersecretpass"));
    assert!(!res.text.contains("my_super_secret_token_value_123"));
    assert!(!res.text.contains("MIIEpAIBAAKCAQEAtest"));
    assert!(res.text.contains("Authorization: Bearer [REDACTED]"));
    assert!(res
        .text
        .contains("https://[REDACTED]@internal.example.local/api"));
    assert!(res.text.contains("api_key = \"[REDACTED]\""));
    assert!(res.text.contains("safe_value = 42"));
    assert!(!redact_secrets(&res.text).redacted);
}

#[test]
fn socket_path_precedence_matches_spec() {
    use intel_proto::resolve_socket_path_from;
    use std::path::PathBuf;

    assert_eq!(
        resolve_socket_path_from(
            Some("/custom/test.sock"),
            Some("/run/user/1000"),
            Some("/state"),
            Some("/home/u"),
        ),
        Some(PathBuf::from("/custom/test.sock"))
    );
    assert_eq!(
        resolve_socket_path_from(
            Some("  "),
            Some("/run/user/1000"),
            Some("/state"),
            Some("/home/u")
        ),
        Some(PathBuf::from("/run/user/1000/aira/intel.sock"))
    );
    assert_eq!(
        resolve_socket_path_from(None, None, Some("/state"), Some("/home/u")),
        Some(PathBuf::from("/state/aira/intel.sock"))
    );
    assert_eq!(
        resolve_socket_path_from(None, None, None, Some("/home/u")),
        Some(PathBuf::from("/home/u/.local/state/aira/intel.sock"))
    );
    assert_eq!(resolve_socket_path_from(None, None, None, None), None);
}

#[test]
fn v1_1_additive_wire_contracts_roundtrip() {
    assert_eq!(MAX_INSPECT_BATCH, 16);

    // New ToolName variants and repo-scope rules
    assert_eq!(ToolName::Embed.as_str(), "embed");
    assert_eq!(ToolName::Metrics.as_str(), "metrics");
    assert_eq!(ToolName::Doctor.as_str(), "doctor");
    assert!(ToolName::Embed.requires_repo_scope());
    assert!(!ToolName::Metrics.requires_repo_scope());
    assert!(!ToolName::Doctor.requires_repo_scope());
    for (tool, wire) in [
        (ToolName::Embed, "\"embed\""),
        (ToolName::Metrics, "\"metrics\""),
        (ToolName::Doctor, "\"doctor\""),
    ] {
        assert_eq!(serde_json::to_string(&tool).unwrap(), wire);
        assert_eq!(serde_json::from_str::<ToolName>(wire).unwrap(), tool);
    }

    // Batch InspectParams without `target` field (v1.1) and legacy single `target` (v1)
    let batch_params: InspectParams = serde_json::from_value(json!({
        "targets": ["src/a.rs", "src/b.rs"],
        "operation": "outline"
    }))
    .expect("batch InspectParams");
    assert!(batch_params.target.is_empty());
    assert_eq!(batch_params.targets, vec!["src/a.rs", "src/b.rs"]);
    assert_eq!(batch_params.operation, InspectOperation::Outline);

    let legacy_params: InspectParams = serde_json::from_value(json!({
        "target": "src/a.rs"
    }))
    .expect("legacy single InspectParams");
    assert_eq!(legacy_params.target, "src/a.rs");
    assert!(legacy_params.targets.is_empty());
    assert!(!serde_json::to_string(&legacy_params)
        .unwrap()
        .contains("\"targets\""));

    // InspectResult with batch items
    let child_res = InspectResult {
        target: "src/a.rs".into(),
        operation: InspectOperation::Target,
        resolved_path: Some("src/a.rs".into()),
        symbols: vec![],
        doc: None,
        entries: Vec::new(),
        matches: Vec::new(),
        slices: vec![],
        callers: CallerGroups::default(),
        callees: vec![],
        tests: vec![],
        covers_ids: vec![],
        verifies_ids: vec![],
        test_command: None,
        recent_commits: vec![],
        warnings: vec![],
        batch: vec![],
    };
    let batch_res = InspectResult {
        target: String::new(),
        operation: InspectOperation::Target,
        resolved_path: None,
        symbols: vec![],
        doc: None,
        entries: Vec::new(),
        matches: Vec::new(),
        slices: vec![],
        callers: CallerGroups::default(),
        callees: vec![],
        tests: vec![],
        covers_ids: vec![],
        verifies_ids: vec![],
        test_command: None,
        recent_commits: vec![],
        warnings: vec![],
        batch: vec![
            InspectBatchItem {
                target: "src/a.rs".into(),
                ok: true,
                code: None,
                message: None,
                result: Some(Box::new(child_res)),
            },
            InspectBatchItem {
                target: "src/missing.rs".into(),
                ok: false,
                code: Some(codes::E_NOT_FOUND.into()),
                message: Some("not found".into()),
                result: None,
            },
        ],
    };
    let batch_wire = serde_json::to_string(&batch_res).unwrap();
    assert_eq!(
        serde_json::from_str::<InspectResult>(&batch_wire).unwrap(),
        batch_res
    );

    // DocsOperation::Map + RepoMapResult
    let map_params: DocsParams = serde_json::from_value(json!({
        "operation": "map"
    }))
    .expect("docs map params");
    assert_eq!(map_params.operation, DocsOperation::Map);

    let map_res = DocsResult {
        operation: DocsOperation::Map,
        sections: vec![],
        slices: vec![],
        ledger_entries: vec![],
        index_hints: vec![],
        retired_warnings: vec![],
        repo_map: Some(RepoMapResult {
            files_total: 120,
            symbols_total: 980,
            edges_total: 2400,
            doc_sections_total: 65,
            units: vec![UnitCount {
                kind: "crate".into(),
                prefix: "crates/intel-proto".into(),
                files: 12,
                symbols: 110,
            }],
            languages: vec![LanguageCount {
                language: "rust".into(),
                files: 45,
            }],
            top_docs: vec![TopDocSummary {
                path: "docs/MAP.md".into(),
                weight: 120,
                sections: 8,
            }],
            index_files: vec!["docs/README.md".into()],
            plugins: vec!["edges".into()],
            checkers: vec!["ruff".into()],
            exclusions: ExclusionsSummary {
                total_globs: 3,
                notable: vec!["docs/retired/**".into()],
            },
            gpu: GpuMapSummary {
                llm_configured: false,
                embed_configured: true,
                embeddings_count: 512,
            },
        }),
    };
    let map_wire = serde_json::to_string(&map_res).unwrap();
    assert_eq!(
        serde_json::from_str::<DocsResult>(&map_wire).unwrap(),
        map_res
    );

    // EmbedParams & EmbedResult
    let default_embed: EmbedParams = serde_json::from_str("{}").expect("default EmbedParams");
    assert_eq!(default_embed.scope, EmbedScope::Docs);
    assert!(!default_embed.force);
    assert!(default_embed.batch_size.is_none());

    let embed_params: EmbedParams = serde_json::from_value(json!({
        "scope": "all",
        "force": true,
        "batch_size": 32
    }))
    .expect("EmbedParams");
    assert_eq!(embed_params.scope, EmbedScope::All);
    assert_eq!(embed_params.scope.as_str(), "all");
    let embed_res = EmbedResult {
        scope: EmbedScope::All,
        model: "qwen3-embedding-0.6b".into(),
        chunks_embedded: 120,
        chunks_skipped: 80,
        chunks_deleted: 4,
        total_embeddings: 200,
        elapsed_ms: 420,
    };
    assert_eq!(
        serde_json::from_str::<EmbedResult>(&serde_json::to_string(&embed_res).unwrap()).unwrap(),
        embed_res
    );

    // MetricsParams & MetricsResult
    let metrics_params: MetricsParams = serde_json::from_value(json!({
        "since_hours": 168
    }))
    .expect("MetricsParams");
    assert_eq!(metrics_params.since_hours, Some(168));
    let metrics_res = MetricsResult {
        since_hours: 168,
        total_calls: 42,
        by_tool: vec![MetricsToolSummary {
            tool: "aira_inspect".into(),
            calls: 42,
            ok: 40,
            partial: 0,
            unevaluated: 1,
            error: 1,
            p50_ms: 12,
            p95_ms: 48,
            mean_tokens: 310.5,
        }],
        log_path: "/home/u/.local/state/aira/intel-metrics.jsonl".into(),
    };
    assert_eq!(
        serde_json::from_str::<MetricsResult>(&serde_json::to_string(&metrics_res).unwrap())
            .unwrap(),
        metrics_res
    );

    // DoctorParams & DoctorResult
    let _doctor_params: DoctorParams = serde_json::from_str("{}").expect("DoctorParams");
    let doctor_res = DoctorResult {
        daemon_pid: 1234,
        version: "0.1.0".into(),
        socket_path: "/run/user/1000/aira/intel.sock".into(),
        checks: vec![DoctorCheck {
            name: "daemon".into(),
            status: "ok".into(),
            detail: "responding".into(),
        }],
    };
    assert_eq!(
        serde_json::from_str::<DoctorResult>(&serde_json::to_string(&doctor_res).unwrap()).unwrap(),
        doctor_res
    );

    // Public re-exports smoke check for ident, glob, vector modules
    assert_eq!(
        split_identifier_tokens("parseJSON2HTML"),
        "parsejson2html parse json 2 html"
    );
    assert!(!expand_fts_or_query("ExitForCode error").is_empty());
    assert!(glob_matches("services/*/**", "services/auth/main.py"));
    let encoded = encode_f16_le(&[0.5, -1.0]);
    let decoded = decode_f16_le(&encoded);
    assert_eq!(decoded, vec![0.5, -1.0]);
    assert_eq!(f16_to_f32(f32_to_f16(1.5)), 1.5);
    assert!((cosine_similarity(&[1.0, 0.0], &[1.0, 0.0]) - 1.0).abs() < 1e-6);
}

#[test]
fn v1_2_v3_hardening_wire_contracts_roundtrip() {
    // 1. IndexState: syncing + last_sync_error omitted when default, roundtripped when set.
    let ready = IndexState::ready("abc123", 0);
    let ready_wire = serde_json::to_string(&ready).unwrap();
    assert!(!ready_wire.contains("syncing"));
    assert!(!ready_wire.contains("last_sync_error"));
    assert_eq!(
        serde_json::from_str::<IndexState>(&ready_wire).unwrap(),
        ready
    );

    let mut syncing_with_err = IndexState::ready("abc123", 2);
    syncing_with_err.syncing = true;
    syncing_with_err.last_sync_error = Some("git rev-parse failed".into());
    let sw = serde_json::to_string(&syncing_with_err).unwrap();
    assert!(sw.contains("\"syncing\":true"));
    assert!(sw.contains("\"last_sync_error\":\"git rev-parse failed\""));
    assert_eq!(
        serde_json::from_str::<IndexState>(&sw).unwrap(),
        syncing_with_err
    );

    // 2. EmbedParams: max_chunks optional & backwards-compatible.
    let ep: EmbedParams = serde_json::from_value(json!({
        "scope": "docs",
        "max_chunks": 256
    }))
    .unwrap();
    assert_eq!(ep.max_chunks, Some(256));
    assert_eq!(
        serde_json::from_str::<EmbedParams>(&serde_json::to_string(&ep).unwrap()).unwrap(),
        ep
    );

    // 3. DiagnoseParams: exit_code & terminated_by optional & backwards-compatible.
    let dp: DiagnoseParams = serde_json::from_value(json!({
        "job_name": "pytest-engine",
        "exit_code": 137,
        "terminated_by": "oom"
    }))
    .unwrap();
    assert_eq!(dp.exit_code, Some(137));
    assert_eq!(dp.terminated_by.as_deref(), Some("oom"));
    assert_eq!(
        serde_json::from_str::<DiagnoseParams>(&serde_json::to_string(&dp).unwrap()).unwrap(),
        dp
    );

    // 4. DiffDiagnosticsReport: structured CheckerOutcome + CheckerStatus.
    let diag_report = DiffDiagnosticsReport {
        base_sha: Some("deadbeef".into()),
        checkers_run: vec!["ruff".into()],
        checkers: vec![
            CheckerOutcome {
                name: "ruff".into(),
                outcome: CheckerStatus::Ran,
                detail: None,
            },
            CheckerOutcome {
                name: "pyright".into(),
                outcome: CheckerStatus::TimedOut,
                detail: Some("exceeded 30s".into()),
            },
            CheckerOutcome {
                name: "clippy".into(),
                outcome: CheckerStatus::Failed,
                detail: Some("exit 101".into()),
            },
            CheckerOutcome {
                name: "govet".into(),
                outcome: CheckerStatus::Skipped,
                detail: Some("no .go targets".into()),
            },
        ],
        ..Default::default()
    };
    let dr_wire = serde_json::to_string(&diag_report).unwrap();
    assert!(dr_wire.contains("\"timed_out\""));
    assert_eq!(
        serde_json::from_str::<DiffDiagnosticsReport>(&dr_wire).unwrap(),
        diag_report
    );

    // 5. PreflightReport: unresolved_targets omitted when empty, roundtripped when set.
    let pf_empty = PreflightReport::default();
    assert!(!serde_json::to_string(&pf_empty)
        .unwrap()
        .contains("unresolved_targets"));
    let pf = PreflightReport {
        unresolved_targets: vec!["no_such_symbol".into()],
        ..Default::default()
    };
    assert_eq!(
        serde_json::from_str::<PreflightReport>(&serde_json::to_string(&pf).unwrap()).unwrap(),
        pf
    );

    // 6. CallerGroups: unresolved_name_matches, same_name_definitions, caller_note.
    let cg_default = CallerGroups::default();
    assert_eq!(serde_json::to_string(&cg_default).unwrap(), "{}");
    let cg = CallerGroups {
        unresolved_name_matches: 4,
        same_name_definitions: 2,
        caller_note: Some("4 callers matched by bare name across 2 definitions".into()),
        ..Default::default()
    };
    let cg_wire = serde_json::to_string(&cg).unwrap();
    assert!(cg_wire.contains("\"unresolved_name_matches\":4"));
    assert!(cg_wire.contains("\"same_name_definitions\":2"));
    assert_eq!(serde_json::from_str::<CallerGroups>(&cg_wire).unwrap(), cg);
}
