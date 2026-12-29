//! Full-stack Wave 2 end-to-end integration tests exercising the real wired
//! `LiveBackend` (`SqliteIndexStore` + `ToolsEngine` + `intel-log` +
//! `MechanicalVerifier` + `LocalScoutEngine` + `eval` + `warm_cache`) over a
//! live Unix domain socket on a temporary git repository with a linked worktree.

use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::Arc;
use std::time::{Duration, Instant};

use intel_parse::{encode_scip_index, scip_proto};
use intel_proto::{
    codes, DiagnoseResult, DocsResult, DoctorResult, EmbedResult, ImpactResult, IndexData,
    IndexStatus, InspectResult, MetricsResult, ResponseStatus, RpcRequest, SyncData, ToolName,
    VerifiedBrief,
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
    let synced = sync_resp.index_state.expect("index state");
    assert_eq!(synced.status, IndexStatus::Ready);
    assert!(synced.complete);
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
        wt_inspect
            .index_state
            .as_ref()
            .is_some_and(|s| s.overlay_files >= 1),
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

#[test]
fn regression_p1_and_p2_counterexamples_e2e() {
    use intel_proto::{
        DraftCitation, DraftClaim, DraftEdge, HealthData, IntelConfig, ScoutDraft, VerifiedCitation,
    };
    use intel_scout::compute_cited_blobs;
    use intel_store::{VerifiedCacheEntry, VerifiedCacheStore};
    use intel_verify::verify_draft;

    let tmp = make_temp_base();
    let main_repo = tmp.path().join("reg-main");
    let linked_wt = tmp.path().join("reg-wt");
    let cache_dir = tmp.path().join("reg-cache");
    let sock_path = tmp.path().join("reg.sock");

    fs::create_dir_all(&main_repo).expect("create reg main");
    fs::create_dir_all(&cache_dir).expect("create reg cache");

    run_git(&main_repo, &["init", "-b", "main"]);
    run_git(&main_repo, &["config", "user.name", "AIRA Reg"]);
    run_git(&main_repo, &["config", "user.email", "reg@aira.local"]);

    // Mock `edges` plugin script emitting an incoming `mesh_calls` edge from another file.
    write_file(
        &main_repo,
        "scripts/mock_edges.py",
        "\
import json, sys
inp = json.loads(sys.stdin.read() or '{}')
edge = {
    'src': 'services/caller/app.py::invoke',
    'dst': 'src/engine.py::compute_score',
    'kind': 'mesh_calls',
    'file': 'services/caller/app.py',
    'line': 2,
    'confidence': 'plugin',
}
print(json.dumps(edge))
",
    );

    write_file(
        &main_repo,
        ".aira/config",
        &serde_json::to_string_pretty(&json!({
            "schema": 1,
            "project": { "slug": "reg-demo", "prefixes": ["REG"] },
            "lease": { "ttl_seconds": 900, "heartbeat_seconds": 30 },
            "intel": {
                "languages": ["python", "markdown"],
                "plugins": {
                    "edges": ["python3", "scripts/mock_edges.py"]
                },
                "gpu": {
                    "llm_url": "http://127.0.0.1:18421/v1"
                }
            }
        }))
        .unwrap(),
    );

    write_file(&main_repo, "src/engine.py", &make_engine_source(5));
    write_file(
        &main_repo,
        "services/caller/app.py",
        "def invoke(v: int) -> int:\n    return v + 1\n",
    );
    write_file(
        &main_repo,
        "tests/test_engine.py",
        "from src.engine import compute_score\ndef test_ok():\n    assert compute_score(1) == 3\n",
    );
    // P1-1 fixture: headings WITHOUT numbers in their text so section_num is purely `§1.2` / `§2.1`.
    write_file(
        &main_repo,
        "docs/GUIDE.md",
        "\
# Agent Guide

## Start here
Setup instructions.

## Persistent scratch
Never put scratch files in /tmp; use ~/tmp instead.

## Architecture
Core layout.

### Storage layer
SQLite WAL details.
",
    );

    run_git(&main_repo, &["add", "."]);
    run_git(&main_repo, &["commit", "-m", "initial commit"]);

    // P1-4 fixture: create a real --no-ff merge commit so `eval` must include merge commits.
    run_git(&main_repo, &["checkout", "-b", "feat/branch-change"]);
    write_file(
        &main_repo,
        "src/helper.py",
        "def helper(x: int) -> int:\n    return x + 10\n",
    );
    run_git(&main_repo, &["add", "src/helper.py"]);
    run_git(&main_repo, &["commit", "-m", "feat: add helper"]);
    run_git(&main_repo, &["checkout", "main"]);
    run_git(
        &main_repo,
        &[
            "merge",
            "--no-ff",
            "-m",
            "Merge feat/branch-change",
            "feat/branch-change",
        ],
    );

    run_git(
        &main_repo,
        &[
            "worktree",
            "add",
            "-b",
            "feat/delete-check",
            linked_wt.to_str().unwrap(),
        ],
    );

    let main_str = fs::canonicalize(&main_repo).unwrap().display().to_string();
    let wt_str = fs::canonicalize(&linked_wt).unwrap().display().to_string();
    let common_str = fs::canonicalize(main_repo.join(".git"))
        .unwrap()
        .display()
        .to_string();

    let backend = Arc::new(LiveBackend::with_cache_dir(&cache_dir));
    let store_ref = Arc::clone(backend.store());
    let server = Arc::new(IntelServer::new(ServerConfig::new(&sock_path), backend));
    let handle = server.clone().spawn().expect("spawn reg server");

    // Sync via socket -> runs full-mode `edges` plugin and updates `gpu_configured`.
    let sync_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "reg-sync",
            &common_str,
            &main_str,
            ToolName::Sync,
            json!({ "force": true }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc sync");
    assert!(sync_resp.ok, "sync failed: {sync_resp:?}");

    // P2-3: health reports `gpu_configured == true` after loading config with `gpu.llm_url`.
    let health_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new("reg-health", "", "", ToolName::Health, json!({})),
        RPC_TIMEOUT,
    )
    .expect("rpc health");
    assert!(health_resp.ok);
    let health: HealthData = serde_json::from_value(health_resp.data.unwrap()).unwrap();
    assert!(health.gpu_configured, "expected gpu_configured=true");

    // P1-1: `docs --op toc` produces `§1.2`, and `docs --op section --section §1.2` matches
    // exact `Persistent scratch`, while nonexistent `§9.9` fails closed with E_NOT_FOUND.
    let toc_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "reg-toc",
            &common_str,
            &main_str,
            ToolName::AiraDocs,
            json!({ "operation": "toc", "path": "docs/GUIDE.md" }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc toc");
    assert!(toc_resp.ok, "toc failed: {toc_resp:?}");
    let toc: DocsResult = serde_json::from_value(toc_resp.data.unwrap()).unwrap();
    let scratch_sec = toc
        .sections
        .iter()
        .find(|s| s.heading == "Persistent scratch")
        .expect("Persistent scratch in toc");
    let toc_sec_num = scratch_sec
        .section_num
        .clone()
        .expect("section_num present");

    let sec_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "reg-sec",
            &common_str,
            &main_str,
            ToolName::AiraDocs,
            json!({ "operation": "section", "path": "docs/GUIDE.md", "section": toc_sec_num }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc section");
    assert!(
        sec_resp.ok,
        "section lookup by toc section_num failed: {sec_resp:?}"
    );
    let sec_res: DocsResult = serde_json::from_value(sec_resp.data.unwrap()).unwrap();
    assert_eq!(sec_res.sections[0].heading, "Persistent scratch");
    assert!(sec_res.slices[0].content.contains("~/tmp"));

    let bad_sec = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "reg-bad-sec",
            &common_str,
            &main_str,
            ToolName::AiraDocs,
            json!({ "operation": "section", "path": "docs/GUIDE.md", "section": "§9.9" }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc bad section");
    assert!(!bad_sec.ok);
    assert_eq!(bad_sec.code.as_deref(), Some(codes::E_NOT_FOUND));

    // P1-6: incoming `mesh_calls` edge from `services/caller/app.py` is visible to
    // `aira_inspect`, `aira_impact --op preflight`, AND `intel-verify`.
    let inspect_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "reg-inspect-mesh",
            &common_str,
            &main_str,
            ToolName::AiraInspect,
            json!({ "target": "src/engine.py", "operation": "target" }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc inspect mesh");
    assert!(inspect_resp.ok, "inspect mesh failed: {inspect_resp:?}");
    let inspect_res: InspectResult = serde_json::from_value(inspect_resp.data.unwrap()).unwrap();
    assert!(
        inspect_res
            .callers
            .mesh_or_contract
            .iter()
            .any(|e| e.src == "services/caller/app.py::invoke" && e.kind == "mesh_calls"),
        "expected incoming mesh_calls caller from plugin, got {:?}",
        inspect_res.callers
    );

    let impact_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "reg-impact-mesh",
            &common_str,
            &main_str,
            ToolName::AiraImpact,
            json!({ "operation": "preflight", "targets": ["src/engine.py"] }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc impact mesh");
    assert!(impact_resp.ok, "impact preflight failed: {impact_resp:?}");
    let impact_res: ImpactResult = serde_json::from_value(impact_resp.data.unwrap()).unwrap();
    let preflight = impact_res.preflight.expect("preflight");
    assert!(
        preflight
            .blast_radius
            .iter()
            .any(|n| n.file == "services/caller/app.py"),
        "expected services/caller/app.py in preflight blast_radius, got {:?}",
        preflight.blast_radius
    );

    let main_scope = WorktreeScope::new(&common_str, &main_str);
    let draft = ScoutDraft {
        claims: vec![DraftClaim {
            text: "services/caller/app.py invokes compute_score via mesh".to_string(),
            evidence_ids: vec!["e1".to_string()],
        }],
        citations: vec![DraftCitation {
            id: "e1".to_string(),
            path: "src/engine.py".to_string(),
            start_line: 6,
            end_line: 10,
            anchor: "def compute_score(".to_string(),
        }],
        edges: vec![DraftEdge {
            src: "services/caller/app.py::invoke".to_string(),
            dst: "src/engine.py::compute_score".to_string(),
            kind: "mesh_calls".to_string(),
        }],
        ledger_ids: vec![],
        test_targets: vec!["tests/test_engine.py".to_string()],
        gaps: vec![],
    };
    let verified = verify_draft(
        store_ref.as_ref(),
        &main_scope,
        &IntelConfig::default(),
        &draft,
        500,
    )
    .expect("intel-verify must accept plugin mesh_calls edge");
    assert_eq!(verified.status, ResponseStatus::Ok);

    // P1-5: SQLite verified_cache read-through serves cached VerifiedBrief on `aira_scout`
    // and auto-invalidates when a cited file changes!
    let cache_key = "*::How does caller reach compute_score?";
    let cited_blobs = compute_cited_blobs(&main_repo, &verified).expect("cited blobs");
    store_ref
        .put_verified_cache(
            &main_scope,
            &VerifiedCacheEntry {
                key: cache_key.to_string(),
                cited_blobs,
                brief_json: serde_json::to_string(&verified).unwrap(),
                created_at: 1,
            },
        )
        .expect("put_verified_cache");
    let cached_scout = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "reg-scout-cache-hit",
            &common_str,
            &main_str,
            ToolName::AiraScout,
            json!({ "question": "How does caller reach compute_score?", "max_tokens": 500 }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc scout cache hit");
    assert!(cached_scout.ok);
    assert_eq!(cached_scout.status, ResponseStatus::Ok);
    let cached_brief: VerifiedBrief = serde_json::from_value(cached_scout.data.unwrap()).unwrap();
    assert_eq!(cached_brief.claims.len(), 1);
    assert!(cached_brief
        .citations
        .iter()
        .any(|c: &VerifiedCitation| c.path == "src/engine.py"));

    // P1-2: Deleting `src/engine.py` in linked worktree must fail closed with E_NOT_FOUND
    // rather than resolving to `tests/test_engine.py` via fuzzy FTS fallback!
    fs::remove_file(linked_wt.join("src/engine.py")).expect("delete engine.py in wt");
    let deleted_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "reg-deleted-file",
            &common_str,
            &wt_str,
            ToolName::AiraInspect,
            json!({ "target": "src/engine.py", "operation": "outline" }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc deleted inspect");
    assert!(
        !deleted_resp.ok,
        "deleted file must NOT return ok: {deleted_resp:?}"
    );
    assert_eq!(deleted_resp.code.as_deref(), Some(codes::E_NOT_FOUND));

    // P1-4: `eval --limit 5` includes merge commits (not silently dropped).
    let eval_resp = server.run_eval(
        &main_scope,
        &EvalParams {
            limit: Some(5),
            base_ref: None,
        },
    );
    assert!(eval_resp.ok, "eval failed: {eval_resp:?}");
    let eval_data = eval_resp.data.unwrap();
    let total_cases = eval_data["summary"]["total_cases"].as_u64().unwrap_or(0);
    assert!(
        total_cases >= 2,
        "expected merge commit + initial commit (>=2 cases), got {total_cases}: {eval_data}"
    );

    // P1-7: `pr_snapshot` makes zero outbound `gh` calls by default (`pr_meta` is None).
    let snap_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "reg-pr-snap",
            &common_str,
            &main_str,
            ToolName::AiraImpact,
            json!({ "operation": "pr_snapshot" }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc pr_snapshot");
    assert!(snap_resp.ok, "pr_snapshot failed: {snap_resp:?}");
    let snap_res: ImpactResult = serde_json::from_value(snap_resp.data.unwrap()).unwrap();
    assert!(
        snap_res.pr_snapshot.unwrap().pr_meta.is_none(),
        "pr_meta must be None without explicit opt-in"
    );

    handle.shutdown().expect("shutdown reg server");
}

#[test]
fn e2e_embed_metrics_and_doctor_over_unix_socket() {
    use std::io::{Read, Write};
    use std::net::TcpListener;
    use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
    use std::thread;

    let tmp = make_temp_base();
    let repo_dir = tmp.path().join("repo-embed");
    let cache_dir = tmp.path().join("cache");
    let sock_path = tmp.path().join("intel.sock");
    let metrics_path = tmp.path().join("intel-metrics.jsonl");
    let installs_path = tmp.path().join("installs.json");

    fs::create_dir_all(&repo_dir).expect("create repo dir");
    fs::create_dir_all(&cache_dir).expect("create cache dir");

    // Start mock OpenAI-compatible localhost /v1/models + /v1/embeddings server.
    let listener = TcpListener::bind("127.0.0.1:0").expect("bind mock embed server");
    let embed_port = listener.local_addr().unwrap().port();
    listener.set_nonblocking(true).unwrap();
    let stop_srv = Arc::new(AtomicBool::new(false));
    let stop_bg = Arc::clone(&stop_srv);
    let embed_http_calls = Arc::new(AtomicUsize::new(0));
    let calls_bg = Arc::clone(&embed_http_calls);

    let srv_handle = thread::spawn(move || {
        while !stop_bg.load(Ordering::Acquire) {
            match listener.accept() {
                Ok((mut stream, _)) => {
                    let _ = stream.set_nonblocking(false);
                    let _ = stream.set_read_timeout(Some(Duration::from_secs(2)));
                    let mut raw = Vec::new();
                    let mut buf = [0u8; 4096];
                    let mut header_end = None;
                    let mut content_len = 0usize;
                    while let Ok(n) = stream.read(&mut buf) {
                        if n == 0 {
                            break;
                        }
                        raw.extend_from_slice(&buf[..n]);
                        if header_end.is_none() {
                            if let Some(pos) = raw.windows(4).position(|w| w == b"\r\n\r\n") {
                                header_end = Some(pos + 4);
                                let hdrs = String::from_utf8_lossy(&raw[..pos]);
                                for line in hdrs.lines() {
                                    if let Some((k, v)) = line.split_once(':') {
                                        if k.trim().eq_ignore_ascii_case("content-length") {
                                            content_len = v.trim().parse().unwrap_or(0);
                                        }
                                    }
                                }
                            }
                        }
                        if let Some(hend) = header_end {
                            if raw.len().saturating_sub(hend) >= content_len {
                                break;
                            }
                        }
                    }
                    let req_head = header_end
                        .map(|h| String::from_utf8_lossy(&raw[..h]).into_owned())
                        .unwrap_or_default();
                    let req_body = header_end
                        .map(|h| String::from_utf8_lossy(&raw[h..]).into_owned())
                        .unwrap_or_default();

                    let resp_body = if req_head.starts_with("GET /v1/models ") {
                        json!({
                            "object": "list",
                            "data": [{ "id": "mock-embed-v1" }]
                        })
                        .to_string()
                    } else {
                        calls_bg.fetch_add(1, Ordering::AcqRel);
                        let parsed: serde_json::Value =
                            serde_json::from_str(&req_body).unwrap_or_default();
                        let n_inputs = parsed["input"].as_array().map(Vec::len).unwrap_or(0);
                        let data: Vec<_> = (0..n_inputs)
                            .map(|idx| {
                                json!({
                                    "index": idx,
                                    "embedding": [1.0, 2.0, 2.0]
                                })
                            })
                            .collect();
                        json!({
                            "model": "mock-embed-v1",
                            "data": data
                        })
                        .to_string()
                    };

                    let resp = format!(
                        "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                        resp_body.len(),
                        resp_body
                    );
                    let _ = stream.write_all(resp.as_bytes());
                    let _ = stream.flush();
                }
                Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => {
                    thread::sleep(Duration::from_millis(5));
                }
                Err(_) => break,
            }
        }
    });

    // Initialize git repository with docs, code, and `.aira/config` pointing at mock embed server.
    run_git(&repo_dir, &["init", "-b", "main"]);
    run_git(&repo_dir, &["config", "user.name", "AIRA E2E"]);
    run_git(&repo_dir, &["config", "user.email", "e2e@aira.local"]);
    write_file(
        &repo_dir,
        ".aira/config",
        &serde_json::to_string_pretty(&json!({
            "schema": 2,
            "project": { "slug": "embed-demo" },
            "intel": {
                "gpu": {
                    "embed_url": format!("http://127.0.0.1:{embed_port}/v1")
                }
            }
        }))
        .unwrap(),
    );
    write_file(
        &repo_dir,
        "docs/arch.md",
        "# Architecture\n\nOverview of the retrieval pipeline.\n\n## Embeddings\n\nIncremental f16 vector storage.\n",
    );
    write_file(&repo_dir, "src/engine.py", &make_engine_source(2));
    run_git(&repo_dir, &["add", "."]);
    run_git(&repo_dir, &["commit", "-m", "initial commit"]);

    fs::write(
        &installs_path,
        json!({
            "version": 1,
            "projects": [{ "root": repo_dir.display().to_string() }]
        })
        .to_string(),
    )
    .unwrap();

    let common_str = fs::canonicalize(repo_dir.join(".git"))
        .unwrap()
        .display()
        .to_string();
    let wt_str = fs::canonicalize(&repo_dir).unwrap().display().to_string();

    let mut cfg = ServerConfig::new(&sock_path);
    cfg.metrics_path = Some(metrics_path.clone());
    cfg.installs_path = Some(installs_path);

    let backend = Arc::new(LiveBackend::with_cache_dir(&cache_dir));
    let server = Arc::new(IntelServer::new(cfg, backend));
    let handle = server.spawn().expect("spawn server");

    // 1. Sync base index first.
    let sync_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new("e2e-sync", &common_str, &wt_str, ToolName::Sync, json!({})),
        RPC_TIMEOUT,
    )
    .expect("rpc sync");
    assert!(sync_resp.ok, "sync failed: {sync_resp:?}");

    // 2. Doctor while mock embed server is alive -> daemon ok, socket ok, scope ready, gpu.embed_url ok.
    let doc_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new("e2e-doc", &common_str, &wt_str, ToolName::Doctor, json!({})),
        RPC_TIMEOUT,
    )
    .expect("rpc doctor");
    assert!(doc_resp.ok, "doctor failed: {doc_resp:?}");
    let doc_res: DoctorResult = serde_json::from_value(doc_resp.data.unwrap()).unwrap();
    assert!(doc_res
        .checks
        .iter()
        .any(|c| c.name == "daemon" && c.status == "ok"));
    assert!(doc_res
        .checks
        .iter()
        .any(|c| c.name == "socket" && c.status == "ok"));
    assert!(doc_res
        .checks
        .iter()
        .any(|c| c.name == "scope.index" && c.status == "ready"));
    assert!(doc_res
        .checks
        .iter()
        .any(|c| c.name == "gpu.embed_url" && c.status == "ok"));
    assert!(doc_res
        .checks
        .iter()
        .any(|c| c.name == "project:repo-embed" && c.status == "ready"));

    // 3. Fresh embed -> embeds doc sections + commit chunks.
    let emb1_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-emb-1",
            &common_str,
            &wt_str,
            ToolName::Embed,
            json!({ "scope": "docs", "force": false, "batch_size": 2 }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc embed 1");
    assert!(emb1_resp.ok, "embed 1 failed: {emb1_resp:?}");
    let emb1: EmbedResult = serde_json::from_value(emb1_resp.data.unwrap()).unwrap();
    assert_eq!(emb1.model, "mock-embed-v1");
    assert!(
        emb1.chunks_embedded >= 2,
        "expected >=2 embedded chunks: {emb1:?}"
    );
    assert_eq!(emb1.chunks_skipped, 0);
    assert_eq!(emb1.total_embeddings, emb1.chunks_embedded);
    let calls_after_first = embed_http_calls.load(Ordering::Acquire);
    assert!(calls_after_first >= 1);

    // 4. Incremental second embed -> skips all chunks, 0 newly embedded, 0 new HTTP embed calls!
    let emb2_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-emb-2",
            &common_str,
            &wt_str,
            ToolName::Embed,
            json!({ "scope": "docs", "force": false }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc embed 2");
    assert!(emb2_resp.ok, "embed 2 failed: {emb2_resp:?}");
    let emb2: EmbedResult = serde_json::from_value(emb2_resp.data.unwrap()).unwrap();
    assert_eq!(emb2.chunks_embedded, 0);
    assert_eq!(emb2.chunks_skipped, emb1.chunks_embedded);
    assert_eq!(embed_http_calls.load(Ordering::Acquire), calls_after_first);

    // 5. Force re-embed -> re-embeds all chunks!
    let emb3_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-emb-3",
            &common_str,
            &wt_str,
            ToolName::Embed,
            json!({ "scope": "docs", "force": true }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc embed 3");
    assert!(emb3_resp.ok, "embed 3 failed: {emb3_resp:?}");
    let emb3: EmbedResult = serde_json::from_value(emb3_resp.data.unwrap()).unwrap();
    assert_eq!(emb3.chunks_embedded, emb1.chunks_embedded);
    assert_eq!(emb3.chunks_skipped, 0);

    // 6. Stop mock embed server -> embed returns explicit unevaluated (U_INTEL_UNAVAILABLE).
    stop_srv.store(true, Ordering::Release);
    srv_handle.join().expect("join mock embed server");

    let emb4_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-emb-4",
            &common_str,
            &wt_str,
            ToolName::Embed,
            json!({ "scope": "docs" }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc embed 4");
    assert!(!emb4_resp.ok);
    assert_eq!(emb4_resp.status, ResponseStatus::Unevaluated);
    assert_eq!(emb4_resp.code.as_deref(), Some(codes::U_INTEL_UNAVAILABLE));

    // 7. Query ToolName::Metrics -> sees sync, doctor, and 4 embed calls (3 ok + 1 unevaluated).
    let met_resp = UnixRpcClient::call(
        &sock_path,
        &RpcRequest::new(
            "e2e-met",
            "",
            "",
            ToolName::Metrics,
            json!({ "since_hours": 24 }),
        ),
        RPC_TIMEOUT,
    )
    .expect("rpc metrics");
    assert!(met_resp.ok, "metrics failed: {met_resp:?}");
    let met: MetricsResult = serde_json::from_value(met_resp.data.unwrap()).unwrap();
    assert_eq!(met.since_hours, 24);
    assert!(met.total_calls >= 6, "expected >=6 recorded RPCs: {met:?}");
    let embed_summary = met
        .by_tool
        .iter()
        .find(|t| t.tool == "embed")
        .expect("embed tool in metrics");
    assert_eq!(embed_summary.calls, 4);
    assert_eq!(embed_summary.ok, 3);
    assert_eq!(embed_summary.unevaluated, 1);
    assert_eq!(met.log_path, metrics_path.display().to_string());

    handle
        .shutdown()
        .expect("shutdown e2e embed/metrics/doctor server");
}

// verifies: AIRA-429
#[test]
fn a_read_that_reaches_its_deadline_while_running_answers_in_time_and_frees_its_worker() {
    let tmp = make_temp_base();
    let repo = tmp.path().join("repo");
    let sock = tmp.path().join("intel.sock");
    fs::create_dir_all(&repo).unwrap();
    run_git(&repo, &["init", "-b", "main"]);
    // The `edges` plugin runs in the middle of a read, and hangs once the marker file exists.
    let hang = "if [ -e .git/hang ]; then exec sleep 60; fi";
    let config = json!({
        "schema": 2,
        "project": { "slug": "hang" },
        "intel": { "plugins": { "edges": ["sh", "-c", hang] } }
    });
    write_file(&repo, ".aira/config", &config.to_string());
    write_file(&repo, "src/a.py", "def slow():\n    return 41\n");
    write_file(&repo, "src/b.py", "def quick():\n    return 42\n");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "base"]);

    let common = fs::canonicalize(repo.join(".git")).unwrap();
    let common = common.display().to_string();
    let worktree = fs::canonicalize(&repo).unwrap().display().to_string();
    let mut config = ServerConfig::new(&sock);
    config.fast_workers = 2;
    let backend = Arc::new(LiveBackend::with_cache_dir(tmp.path().join("cache")));
    let handle = Arc::new(IntelServer::new(config, backend)).spawn().unwrap();
    // The server is told `limit`. The client waits longer, so that an answer which a busy
    // machine delivers late is seen too.
    let patience = Duration::from_secs(120);
    let call = |tool, params, limit: Duration| {
        let mut req = RpcRequest::new("deadline", &common, &worktree, tool, params);
        req.timeout_ms = Some(limit.as_millis() as u64);
        UnixRpcClient::call(&sock, &req, patience).expect("an answer")
    };
    let inspect = |name: &str, limit| {
        let params = json!({ "target": name, "operation": "symbol" });
        call(ToolName::AiraInspect, params, limit)
    };
    let assert_workers_free = || {
        // The plugin's own limit of 10 s would free the worker later than this.
        let give_up = Instant::now() + Duration::from_secs(7);
        loop {
            let health = call(ToolName::Health, json!({}), RPC_TIMEOUT);
            let busy = health.data.unwrap()["read_workers_busy"].clone();
            if busy == 0 {
                return;
            }
            assert!(Instant::now() < give_up, "{busy} workers are still busy");
            std::thread::sleep(Duration::from_millis(20));
        }
    };
    assert!(call(ToolName::Sync, json!({}), RPC_TIMEOUT).ok);
    let whole = inspect("quick", RPC_TIMEOUT);
    assert_eq!(whole.status, ResponseStatus::Ok, "{whole:?}");

    // The source was read before the hang, and the lookups after it are refused.
    fs::write(repo.join(".git/hang"), "").unwrap();
    let cut = inspect("slow", Duration::from_secs(5));
    assert_eq!(cut.status, ResponseStatus::PartialFactsOnly, "{cut:?}");
    assert_eq!(cut.code.as_deref(), Some(codes::W_INTEL_PARTIAL_FACTS));
    assert!(cut.ok && cut.truncated);
    assert!(cut.message.unwrap().contains("deadline of 4000 ms"));
    let found: InspectResult = serde_json::from_value(cut.data.unwrap()).unwrap();
    assert!(found.slices[0].content.contains("return 41"));
    let warnings = found.warnings.join("\n");
    assert!(warnings.contains("missing or incomplete:"), "{warnings}");
    assert!(warnings.contains("citations"), "{warnings}");
    assert!(warnings.contains("timed out"), "{warnings}");
    assert_workers_free();

    // With a changed file the overlay runs the plugin, before the first lookup.
    write_file(&repo, "src/b.py", "def quick():\n    return 43\n");
    for tool in [ToolName::AiraInspect, ToolName::AiraDocs] {
        let params = match tool {
            ToolName::AiraDocs => json!({ "operation": "search", "query": "quick" }),
            _ => json!({ "target": "quick", "operation": "symbol" }),
        };
        let nothing = call(tool, params, Duration::from_secs(2));
        assert_eq!(nothing.status, ResponseStatus::Unevaluated, "{nothing:?}");
        assert_eq!(nothing.code.as_deref(), Some(codes::U_INTEL_TIMEOUT));
        assert!(nothing.index_state.is_none() && nothing.data.is_none());
        assert_workers_free();
    }

    // Nothing of the cut reads was kept.
    fs::remove_file(repo.join(".git/hang")).unwrap();
    let whole = inspect("slow", RPC_TIMEOUT);
    assert_eq!(whole.status, ResponseStatus::Ok, "{whole:?}");
    assert!(!whole.truncated);
    handle.shutdown().unwrap();
}
