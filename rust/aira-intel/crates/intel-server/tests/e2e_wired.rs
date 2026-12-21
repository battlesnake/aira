//! Full-stack Wave 2 end-to-end integration tests exercising the real wired
//! `LiveBackend` (`SqliteIndexStore` + `ToolsEngine` + `intel-log` +
//! `MechanicalVerifier` + `LocalScoutEngine` + `eval` + `warm_cache`) over a
//! live Unix domain socket on a temporary git repository with a linked worktree.

use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::Arc;
use std::time::Duration;

use intel_parse::{encode_scip_index, scip_proto};
use intel_proto::{
    codes, DiagnoseResult, DocsResult, ImpactResult, IndexData, IndexStatus, InspectResult,
    ResponseStatus, RpcRequest, SyncData, ToolName, VerifiedBrief,
};
use intel_server::{
    EvalParams, IntelServer, LiveBackend, ServerConfig, UnixRpcClient, WarmCacheParams,
    WorktreeScope,
};
use serde_json::json;
use tempfile::TempDir;

const RPC_TIMEOUT: Duration = Duration::from_secs(15);

fn run_git(dir: &Path, args: &[&str]) -> String {
    let out = Command::new("git")
        .arg("-C")
        .arg(dir)
        .args(args)
        .env("GIT_AUTHOR_NAME", "AIRA E2E")
        .env("GIT_AUTHOR_EMAIL", "e2e@aira.local")
        .env("GIT_COMMITTER_NAME", "AIRA E2E")
        .env("GIT_COMMITTER_EMAIL", "e2e@aira.local")
        .output()
        .expect("spawn git");
    assert!(
        out.status.success(),
        "git {:?} failed in {}:\nstdout: {}\nstderr: {}",
        args,
        dir.display(),
        String::from_utf8_lossy(&out.stdout),
        String::from_utf8_lossy(&out.stderr)
    );
    String::from_utf8_lossy(&out.stdout).trim().to_string()
}

fn write_file(root: &Path, rel: &str, content: &str) {
    let full = root.join(rel);
    if let Some(parent) = full.parent() {
        fs::create_dir_all(parent).expect("create parent dirs");
    }
    fs::write(full, content).expect("write fixture file");
}

fn make_engine_source(leading_comment_lines: usize) -> String {
    let mut lines: Vec<String> = Vec::new();
    for i in 1..=leading_comment_lines {
        lines.push(format!("# header filler line {i}"));
    }
    // `def compute_score(x: int) -> int:` lands on line `leading_comment_lines + 1`.
    lines.push("def compute_score(x: int) -> int:".to_string());
    lines.push("    # covers: VR-207".to_string());
    lines.push("    if x < 0:".to_string());
    lines.push("        raise ValueError(\"negative input\")".to_string());
    lines.push("    return x * 2 + 1".to_string());
    lines.push(String::new());
    lines.push("def caller_entry(v: int) -> int:".to_string());
    lines.push("    return compute_score(v)".to_string());
    lines.join("\n") + "\n"
}

fn make_temp_base() -> TempDir {
    if let Some(home) = std::env::var_os("HOME").map(PathBuf::from) {
        let home_tmp = home.join("tmp");
        if fs::create_dir_all(&home_tmp).is_ok() {
            if let Ok(dir) = tempfile::Builder::new().prefix("aw2-").tempdir_in(home_tmp) {
                return dir;
            }
        }
    }
    tempfile::Builder::new()
        .prefix("aw2-")
        .tempdir()
        .expect("create short tempdir for unix socket")
}

#[test]
fn full_wired_stack_e2e_over_unix_socket() {
    let tmp = make_temp_base();
    let main_repo = tmp.path().join("repo-main");
    let linked_wt = tmp.path().join("repo-wt");
    let cache_dir = tmp.path().join("cache");
    let sock_path = tmp.path().join("intel.sock");

    fs::create_dir_all(&main_repo).expect("create main repo dir");
    fs::create_dir_all(&cache_dir).expect("create cache dir");

    // 1. Initialize git repository with schema-2 `.aira/config`, code, tests, docs, ledger, TOML.
    run_git(&main_repo, &["init", "-b", "main"]);
    run_git(&main_repo, &["config", "user.name", "AIRA E2E"]);
    run_git(&main_repo, &["config", "user.email", "e2e@aira.local"]);

    write_file(
        &main_repo,
        ".aira/config",
        &serde_json::to_string_pretty(&json!({
            "schema": 2,
            "project": { "slug": "demo-intel" },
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
                "languages": ["python", "markdown"],
                "unit_globs": [
                    { "kind": "lib", "glob": "src/**" },
                    { "kind": "test", "glob": "tests/**" }
                ],
                "docs": {
                    "weights": [
                        { "glob": "docs/MAP.md", "weight": 120 },
                        { "glob": "docs/retired/**", "weight": 5, "retired": true }
                    ],
                    "index_files": ["docs/README.md"]
                }
            }
        }))
        .unwrap(),
    );

    // Put `def compute_score` at line 31 in `main` (30 header lines).
    write_file(&main_repo, "src/engine.py", &make_engine_source(30));

    write_file(
        &main_repo,
        "tests/test_engine.py",
        "\
from src.engine import compute_score

# verifies: VR-207
def test_compute_score_positive():
    assert compute_score(2) == 5

def test_compute_score_negative():
    assert compute_score(-1) == 0
",
    );

    write_file(
        &main_repo,
        "docs/MAP.md",
        "\
# Repository Map

## 1. Overview
High-level map of the engine library.

## 2. Architecture

### 2.1 Scoring Engine
The scoring engine lives in `src/engine.py` and computes `compute_score`.
It is tracked under VR-207.
",
    );

    write_file(
        &main_repo,
        "docs/retired/old.md",
        "# Legacy Notes\n\nDeprecated scoring notes.\n",
    );

    write_file(
        &main_repo,
        ".aira/entries/VR-207.md",
        "\
---
status: open
---

# Scoring engine contract

Ensure `compute_score` handles negative inputs safely.
",
    );

    write_file(
        &main_repo,
        ".aira/entries/VR-208.md",
        "\
---
status: superseded
---

# Old legacy scorer

Replaced by VR-207.
",
    );

    write_file(
        &main_repo,
        "affected.toml",
        "\
[suites.unit]
paths = [\"tests/test_engine.py\"]
timeout_s = 60
",
    );

    run_git(&main_repo, &["add", "."]);
    run_git(
        &main_repo,
        &["commit", "-m", "feat(engine): add compute_score for VR-207"],
    );

    // Create a linked git worktree on a feature branch.
    run_git(
        &main_repo,
        &[
            "worktree",
            "add",
            "-b",
            "feat/shift",
            linked_wt.to_str().unwrap(),
        ],
    );

    let main_canon = fs::canonicalize(&main_repo).expect("canon main");
    let wt_canon = fs::canonicalize(&linked_wt).expect("canon wt");
    let common_dir = fs::canonicalize(main_repo.join(".git")).expect("canon .git");
    let common_str = common_dir.display().to_string();
    let main_str = main_canon.display().to_string();
    let wt_str = wt_canon.display().to_string();

    // 2. Spawn the real wired IntelServer (`LiveBackend`) on a live Unix socket.
    let backend = Arc::new(LiveBackend::with_cache_dir(&cache_dir));
    let server = Arc::new(IntelServer::new(ServerConfig::new(&sock_path), backend));
    let handle = server.clone().spawn().expect("spawn live wired server");

    // 3. Before indexing, `aira_inspect` must honestly report `unevaluated` (never silent empty).
    let pre_sync = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-pre",
            &common_str,
            &main_str,
            ToolName::AiraInspect,
            json!({ "target": "src/engine.py", "operation": "outline" }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc pre-sync");
    assert!(!pre_sync.ok);
    assert_eq!(pre_sync.status, ResponseStatus::Unevaluated);

    // 4. `sync` over Unix socket builds the shared SQLite base index.
    let sync_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-sync",
            &common_str,
            &main_str,
            ToolName::Sync,
            json!({ "force": false }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc sync");
    assert!(sync_resp.ok, "sync failed: {sync_resp:?}");
    assert_eq!(sync_resp.status, ResponseStatus::Ok);
    assert_eq!(sync_resp.index_state.status, IndexStatus::Ready);
    assert!(sync_resp.index_state.complete);
    let sync_data: SyncData =
        serde_json::from_value(sync_resp.data.clone().unwrap()).expect("parse SyncData");
    assert!(sync_data.files_indexed >= 4, "sync_data={sync_data:?}");
    assert!(sync_data.symbols_indexed >= 2, "sync_data={sync_data:?}");

    // 5. `index --scip` over Unix socket ingests SCIP edges into SQLite.
    let scip_file = tmp.path().join("sample.scip");
    let scip_index = scip_proto::Index {
        documents: vec![scip_proto::Document {
            language: "python".to_string(),
            relative_path: "src/engine.py".to_string(),
            occurrences: vec![
                scip_proto::Occurrence {
                    range: vec![30, 4, 17],
                    symbol: "scip-python python demo 0.1 src/engine/compute_score().".to_string(),
                    symbol_roles: 1, // Definition
                    ..Default::default()
                },
                scip_proto::Occurrence {
                    range: vec![37, 11, 24],
                    symbol: "scip-python python demo 0.1 src/engine/compute_score().".to_string(),
                    symbol_roles: 0, // Reference
                    ..Default::default()
                },
            ],
            symbols: vec![scip_proto::SymbolInformation {
                symbol: "scip-python python demo 0.1 src/engine/compute_score().".to_string(),
                display_name: "compute_score".to_string(),
                ..Default::default()
            }],
        }],
        ..Default::default()
    };
    fs::write(&scip_file, encode_scip_index(&scip_index)).expect("write scip file");
    let scip_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-scip",
            &common_str,
            &main_str,
            ToolName::Index,
            json!({ "force": false, "scip_path": scip_file.display().to_string() }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc index --scip");
    assert!(scip_resp.ok, "index --scip failed: {scip_resp:?}");
    let scip_data: IndexData =
        serde_json::from_value(scip_resp.data.unwrap()).expect("parse IndexData");
    assert!(
        scip_data.scip_edges_ingested >= 1,
        "expected SCIP edges ingested, got {scip_data:?}"
    );

    // 6. `aira_inspect` worktree line-shift regression test (PR #4569):
    // Shift `def compute_score` in linked worktree from line 31 -> line 36 (dirty).
    write_file(&linked_wt, "src/engine.py", &make_engine_source(35));

    let main_inspect = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-inspect-main",
            &common_str,
            &main_str,
            ToolName::AiraInspect,
            json!({
                "target": "src/engine.py",
                "operation": "symbol",
                "names": ["compute_score"],
                "include_slices": true
            }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc inspect main");
    assert!(main_inspect.ok, "main inspect failed: {main_inspect:?}");
    let main_res: InspectResult =
        serde_json::from_value(main_inspect.data.unwrap()).expect("InspectResult main");
    let main_sym = main_res
        .symbols
        .iter()
        .find(|s| s.name == "compute_score")
        .expect("compute_score in main");
    assert_eq!(main_sym.start_line, 31, "main should stay at line 31");

    let wt_inspect = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-inspect-wt",
            &common_str,
            &wt_str,
            ToolName::AiraInspect,
            json!({
                "target": "src/engine.py",
                "operation": "symbol",
                "names": ["compute_score"],
                "include_slices": true
            }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc inspect wt");
    assert!(wt_inspect.ok, "wt inspect failed: {wt_inspect:?}");
    assert!(
        wt_inspect.index_state.overlay_files >= 1,
        "linked worktree must show live overlay_files >= 1: {:?}",
        wt_inspect.index_state
    );
    let wt_res: InspectResult =
        serde_json::from_value(wt_inspect.data.unwrap()).expect("InspectResult wt");
    let wt_sym = wt_res
        .symbols
        .iter()
        .find(|s| s.name == "compute_score")
        .expect("compute_score in wt");
    assert_eq!(wt_sym.start_line, 36, "linked worktree must see line 36");
    assert!(
        wt_res
            .slices
            .iter()
            .any(|sl| sl.start_line == 36 && sl.content.contains("def compute_score")),
        "expected AST slice at line 36, got {:?}",
        wt_res.slices
    );

    // 7. `aira_docs` section (§2.1) + ledger (`VR-207` active + `VR-208` dead) over Unix socket.
    let docs_sec = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-docs-sec",
            &common_str,
            &wt_str,
            ToolName::AiraDocs,
            json!({ "operation": "section", "path": "docs/MAP.md", "section": "§2.1" }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc docs section");
    assert!(docs_sec.ok, "docs section failed: {docs_sec:?}");
    let docs_sec_res: DocsResult =
        serde_json::from_value(docs_sec.data.unwrap()).expect("DocsResult section");
    assert!(
        docs_sec_res
            .slices
            .iter()
            .any(|s| s.content.contains("Scoring Engine") && s.content.contains("VR-207")),
        "expected §2.1 content, got {docs_sec_res:?}"
    );

    let docs_ledger = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-docs-ledger",
            &common_str,
            &wt_str,
            ToolName::AiraDocs,
            json!({ "operation": "ledger", "ids": ["VR-207", "VR-208"] }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc docs ledger");
    assert!(docs_ledger.ok, "docs ledger failed: {docs_ledger:?}");
    let ledger_res: DocsResult =
        serde_json::from_value(docs_ledger.data.unwrap()).expect("DocsResult ledger");
    assert_eq!(ledger_res.ledger_entries.len(), 2);
    assert!(
        ledger_res
            .retired_warnings
            .iter()
            .any(|w| w.contains("VR-208")),
        "dead ledger entry VR-208 must emit retired warning: {:?}",
        ledger_res.retired_warnings
    );

    // 8. `aira_impact` preflight + query_structured over Unix socket.
    let impact_pre = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-impact-pre",
            &common_str,
            &wt_str,
            ToolName::AiraImpact,
            json!({ "operation": "preflight", "targets": ["src/engine.py"] }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc impact preflight");
    assert!(impact_pre.ok, "impact preflight failed: {impact_pre:?}");
    let impact_pre_res: ImpactResult =
        serde_json::from_value(impact_pre.data.unwrap()).expect("ImpactResult preflight");
    let preflight = impact_pre_res.preflight.expect("preflight report");
    assert!(preflight.changed_paths.iter().any(|p| p == "src/engine.py"));

    let impact_struct = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-impact-struct",
            &common_str,
            &wt_str,
            ToolName::AiraImpact,
            json!({
                "operation": "query_structured",
                "path": "affected.toml",
                "selector": "suites.unit.timeout_s"
            }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc impact query_structured");
    assert!(
        impact_struct.ok,
        "impact query_structured failed: {impact_struct:?}"
    );
    let struct_res: ImpactResult =
        serde_json::from_value(impact_struct.data.unwrap()).expect("ImpactResult structured");
    let structured = struct_res.structured.expect("structured result");
    assert_eq!(structured.matches, vec![json!(60)]);

    // 9. `aira_diagnose` on a pytest failure log with dual slices (test + linked worktree callee).
    let log_file = tmp.path().join("pytest.log");
    fs::write(
        &log_file,
        "\
============================= FAILURES =============================
___________________ test_compute_score_negative ____________________

    def test_compute_score_negative():
>       assert compute_score(-1) == 0

tests/test_engine.py:8:
_ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _

x = -1

    def compute_score(x: int) -> int:
        # covers: VR-207
        if x < 0:
>           raise ValueError(\"negative input token=ghp_1234567890abcdefghij1234567890abcd\")
E           ValueError: negative input token=ghp_1234567890abcdefghij1234567890abcd

src/engine.py:39: ValueError
=========================== short test summary info ============================
FAILED tests/test_engine.py::test_compute_score_negative - ValueError: negative input
",
    )
    .expect("write pytest log");

    let diag_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-diagnose",
            &common_str,
            &wt_str,
            ToolName::AiraDiagnose,
            json!({
                "log_path": log_file.display().to_string(),
                "include_slices": true
            }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc diagnose");
    assert!(diag_resp.ok, "diagnose failed: {diag_resp:?}");
    let diag_res: DiagnoseResult =
        serde_json::from_value(diag_resp.data.unwrap()).expect("DiagnoseResult");
    assert_eq!(diag_res.tool.as_deref(), Some("pytest"));
    assert_eq!(diag_res.total_failures, 1);
    assert_eq!(diag_res.clusters.len(), 1);
    let cluster = &diag_res.clusters[0];
    assert!(
        cluster.test_slice.is_some(),
        "expected test_slice in {cluster:?}"
    );
    assert!(
        cluster.callee_slice.is_some(),
        "expected callee_slice in {cluster:?}"
    );
    assert!(
        cluster
            .callee_slice
            .as_ref()
            .unwrap()
            .content
            .contains("ValueError"),
        "callee_slice should come from linked worktree line 39: {:?}",
        cluster.callee_slice
    );
    assert!(
        !cluster.summary.contains("ghp_1234567890"),
        "secret must be redacted from summary"
    );
    assert!(cluster.rerun_cmd.is_some());

    // 10. `aira_scout` without GPU sidecar degrades honestly to `partial_facts_only`.
    let scout_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-scout",
            &common_str,
            &wt_str,
            ToolName::AiraScout,
            json!({
                "question": "How does compute_score handle negative inputs in VR-207?",
                "max_tokens": 500
            }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc scout");
    assert!(scout_resp.ok, "scout partial facts should have ok=true");
    assert_eq!(scout_resp.status, ResponseStatus::PartialFactsOnly);
    assert_eq!(
        scout_resp.code.as_deref(),
        Some(codes::W_INTEL_PARTIAL_FACTS)
    );
    let brief: VerifiedBrief =
        serde_json::from_value(scout_resp.data.unwrap()).expect("VerifiedBrief");
    assert_eq!(brief.status, ResponseStatus::PartialFactsOnly);
    assert!(
        brief.claims.is_empty(),
        "unverified LLM claims must be stripped"
    );
    assert!(!brief.gaps.is_empty(), "gaps[] must explain degradation");
    assert!(
        !brief.citations.is_empty() || !brief.ledger_entries.is_empty(),
        "deterministic facts should still be returned: {brief:?}"
    );

    // 11. `eval` and `warm_cache` wired CLI paths succeed cleanly on the indexed repo.
    let wt_scope = WorktreeScope::new(&common_str, &wt_str);
    let eval_resp = server.run_eval(
        &wt_scope,
        &EvalParams {
            limit: Some(5),
            base_ref: None,
        },
    );
    assert!(eval_resp.ok, "eval failed: {eval_resp:?}");
    let eval_data = eval_resp.data.expect("eval data");
    assert!(eval_data["summary"]["total_cases"].as_u64().unwrap_or(0) >= 1);

    let warm_resp = server.run_warm_cache(
        &wt_scope,
        &WarmCacheParams {
            scope: Some("src/**".to_string()),
            force: true,
        },
    );
    assert!(warm_resp.ok, "warm-cache failed: {warm_resp:?}");
    let warm_data = warm_resp.data.expect("warm-cache data");
    assert_eq!(warm_data["attempted"].as_u64(), Some(1));

    handle.shutdown().expect("shutdown server");
}
