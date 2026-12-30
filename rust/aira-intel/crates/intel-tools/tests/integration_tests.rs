//! Comprehensive hermetic integration tests for `intel-tools`:
//! - `PluginRunner` (JSON-stdio framing, blob-SHA caching, dirty bypass, timeouts, errors)
//! - `handle_inspect` (tri-state honesty, outline, symbol slicing, caller grouping,
//!   transitive test/helper/fixture closure, citations, test commands, commits, budget)
//! - `handle_docs` (section, toc, ledger + schema + citations + dead warnings, weighted
//!   search + retired down-ranking, read-only index_hint)
//! - `handle_impact` (preflight + plugin merge + citation diff, diff_diagnostics + merge-base
//!   blob cache, pr_snapshot + conflict hunks, query_structured TOML/JSON/JSONL)

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicU64, Ordering};

use intel_proto::{
    codes, edge_kind, json_tokens, CommitRecord, DocSection, DocsOperation, DocsParams,
    EdgeConfidence, EdgeRecord, EdgesPluginInput, ImpactOperation, ImpactParams, ImpactPluginInput,
    IndexState, InspectOperation, InspectParams, LedgerRecord, LogParserPluginInput, PluginMode,
    SourceSlice, SymbolKind, SymbolRecord, TestCoverageKind, MAX_INSPECT_BATCH,
};
use intel_store::{
    IndexStore, IndexWriter, RepoMapStats, SqliteIndexStore, StoreError, WorktreeScope,
};
use intel_tools::{
    handle_docs, handle_impact, handle_inspect, DeterministicTools, PluginError, PluginRunner,
    ToolError, ToolsEngine,
};

static TEST_DIR_SEQ: AtomicU64 = AtomicU64::new(1);

// ---------------------------------------------------------------------------
// Hermetic Test Helpers (TempGitWorktree under ~/tmp/ + MockIndexStore)
// ---------------------------------------------------------------------------

struct TempGitWorktree {
    root: PathBuf,
}

impl TempGitWorktree {
    fn new(tag: &str) -> Self {
        let seq = TEST_DIR_SEQ.fetch_add(1, Ordering::Relaxed);
        let pid = std::process::id();
        let leaf = format!("{tag}-{pid}-{seq}");

        let mut candidates = Vec::new();
        if let Some(home) = std::env::var_os("HOME") {
            candidates.push(PathBuf::from(home).join("tmp").join("intel-tools-tests"));
        }
        if let Some(cargo_tmp) = option_env!("CARGO_TARGET_TMPDIR") {
            candidates.push(PathBuf::from(cargo_tmp).join("intel-tools-tests"));
        }
        candidates.push(
            PathBuf::from(env!("CARGO_MANIFEST_DIR"))
                .join("..")
                .join("..")
                .join("target")
                .join("tmp")
                .join("intel-tools-tests"),
        );

        let mut root = None;
        for base in candidates {
            let dir = base.join(&leaf);
            if std::fs::create_dir_all(&dir).is_ok() {
                root = Some(dir);
                break;
            }
        }
        let root = root.expect("create temp test dir");

        let wt = Self { root };
        wt.git(&["init", "-b", "main"]);
        wt.git(&["config", "user.name", "Test Bot"]);
        wt.git(&["config", "user.email", "test@example.com"]);
        wt.git(&["config", "commit.gpgsign", "false"]);
        wt
    }

    fn path(&self) -> &Path {
        &self.root
    }

    fn scope(&self) -> WorktreeScope {
        let common = self.root.join(".git").to_string_lossy().into_owned();
        let wt = self.root.to_string_lossy().into_owned();
        WorktreeScope::new(common, wt)
    }

    fn write_file(&self, rel: &str, content: &str) {
        let p = self.root.join(rel);
        if let Some(parent) = p.parent() {
            std::fs::create_dir_all(parent).expect("create parent dirs");
        }
        std::fs::write(&p, content).expect("write file");
    }

    fn git(&self, args: &[&str]) -> String {
        let out = Command::new("git")
            .arg("-C")
            .arg(&self.root)
            .args(args)
            .output()
            .expect("spawn git");
        assert!(
            out.status.success(),
            "git {:?} failed: stdout={} stderr={}",
            args,
            String::from_utf8_lossy(&out.stdout),
            String::from_utf8_lossy(&out.stderr)
        );
        String::from_utf8_lossy(&out.stdout).trim().to_string()
    }

    fn commit_all(&self, msg: &str) -> String {
        self.git(&["add", "-A"]);
        self.git(&["commit", "-m", msg]);
        self.git(&["rev-parse", "HEAD"])
    }
}

impl Drop for TempGitWorktree {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.root);
    }
}

#[derive(Default)]
struct MockIndexStore {
    state: IndexState,
    symbols_by_file: HashMap<String, Vec<SymbolRecord>>,
    edges_from: HashMap<String, Vec<EdgeRecord>>,
    edges_to: HashMap<String, Vec<EdgeRecord>>,
    doc_sections: HashMap<String, Vec<DocSection>>,
    search_results: Vec<DocSection>,
    ledger: HashMap<String, LedgerRecord>,
    commits_by_path: HashMap<String, Vec<CommitRecord>>,
    map_stats: RepoMapStats,
    /// Lookups of edges and searches that succeed before the request deadline passes.
    lookups_left: Option<AtomicU64>,
}

impl MockIndexStore {
    fn check_deadline(&self) -> Result<(), StoreError> {
        let Some(left) = &self.lookups_left else {
            return Ok(());
        };
        left.fetch_update(Ordering::SeqCst, Ordering::SeqCst, |n| n.checked_sub(1))
            .map(|_| ())
            .map_err(|_| StoreError::DeadlineExceeded)
    }

    fn ready() -> Self {
        Self {
            state: IndexState::ready("deadbeef00000000000000000000000000000000", 0),
            ..Self::default()
        }
    }

    fn add_symbol(&mut self, sym: SymbolRecord) {
        self.symbols_by_file
            .entry(sym.file.clone())
            .or_default()
            .push(sym);
    }

    fn add_edge(&mut self, edge: EdgeRecord) {
        self.edges_from
            .entry(edge.src.clone())
            .or_default()
            .push(edge.clone());
        self.edges_to
            .entry(edge.dst.clone())
            .or_default()
            .push(edge);
    }
}

impl IndexStore for MockIndexStore {
    fn index_state(&self, _scope: &WorktreeScope) -> Result<IndexState, StoreError> {
        Ok(self.state.clone())
    }

    fn symbols_in_file(
        &self,
        _scope: &WorktreeScope,
        path: &str,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        Ok(self.symbols_by_file.get(path).cloned().unwrap_or_default())
    }

    fn find_symbols(
        &self,
        _scope: &WorktreeScope,
        query: &str,
        limit: usize,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        self.check_deadline()?;
        let mut out = Vec::new();
        for syms in self.symbols_by_file.values() {
            for s in syms {
                if s.name.contains(query) || s.qualified_name.contains(query) || s.id == query {
                    out.push(s.clone());
                    if out.len() >= limit {
                        return Ok(out);
                    }
                }
            }
        }
        Ok(out)
    }

    fn edges_from(&self, _scope: &WorktreeScope, src: &str) -> Result<Vec<EdgeRecord>, StoreError> {
        self.check_deadline()?;
        Ok(self.edges_from.get(src).cloned().unwrap_or_default())
    }

    fn edges_to(&self, _scope: &WorktreeScope, dst: &str) -> Result<Vec<EdgeRecord>, StoreError> {
        self.check_deadline()?;
        Ok(self.edges_to.get(dst).cloned().unwrap_or_default())
    }

    fn doc_sections(
        &self,
        _scope: &WorktreeScope,
        path: &str,
    ) -> Result<Vec<DocSection>, StoreError> {
        Ok(self.doc_sections.get(path).cloned().unwrap_or_default())
    }

    fn search_docs(
        &self,
        _scope: &WorktreeScope,
        _query: &str,
        limit: usize,
    ) -> Result<Vec<DocSection>, StoreError> {
        Ok(self.search_results.iter().take(limit).cloned().collect())
    }

    fn ledger_entry(
        &self,
        _scope: &WorktreeScope,
        id: &str,
    ) -> Result<Option<LedgerRecord>, StoreError> {
        Ok(self.ledger.get(id).cloned())
    }

    fn recent_commits(
        &self,
        _scope: &WorktreeScope,
        path: Option<&str>,
        limit: usize,
    ) -> Result<Vec<CommitRecord>, StoreError> {
        let key = path.unwrap_or("*");
        Ok(self
            .commits_by_path
            .get(key)
            .cloned()
            .unwrap_or_default()
            .into_iter()
            .take(limit)
            .collect())
    }

    fn read_worktree_lines(
        &self,
        scope: &WorktreeScope,
        path: &str,
        start_line: u32,
        end_line: u32,
    ) -> Result<SourceSlice, StoreError> {
        let full = Path::new(&scope.worktree_dir).join(path);
        let content =
            std::fs::read_to_string(&full).map_err(|_| StoreError::NotFound(path.to_string()))?;
        let lines: Vec<&str> = content.lines().collect();
        let s = start_line.max(1) as usize;
        let e = (end_line.max(start_line) as usize).min(lines.len());
        let body = if s > lines.len() || lines.is_empty() {
            String::new()
        } else {
            lines[s - 1..e].join("\n")
        };
        Ok(SourceSlice {
            path: path.to_string(),
            start_line: s as u32,
            end_line: e as u32,
            content: body,
            symbol: None,
            truncated: false,
            redacted: false,
        })
    }

    fn repo_map_stats(&self, _scope: &WorktreeScope) -> Result<RepoMapStats, StoreError> {
        Ok(self.map_stats.clone())
    }

    fn count_same_name_definitions(
        &self,
        _scope: &WorktreeScope,
        short_name: &str,
    ) -> Result<usize, StoreError> {
        let all = self.symbols_by_file.values().flatten();
        Ok(all.filter(|s| s.name == short_name).count())
    }
}

fn make_sym(
    file: &str,
    name: &str,
    kind: SymbolKind,
    lang: &str,
    start: u32,
    end: u32,
    is_test: bool,
) -> SymbolRecord {
    let qn = format!("{file}::{name}");
    SymbolRecord {
        id: qn.clone(),
        name: name.to_string(),
        qualified_name: qn,
        kind,
        language: lang.to_string(),
        file: file.to_string(),
        start_line: start,
        end_line: end,
        signature: Some(format!("def {name}()")),
        doc: None,
        parent_symbol: None,
        is_test,
        blob_sha: None,
    }
}

// ===========================================================================
// 1. PluginRunner tests
// ===========================================================================

#[test]
fn plugin_runner_edges_caching_and_dirty_bypass() {
    let wt = TempGitWorktree::new("plugin-edges");
    wt.write_file("affected.toml", "tier = \"v1\"\n");
    wt.write_file("src/a.py", "def a():\n    pass\n");
    wt.write_file(
        "scripts/edges.py",
        r#"import json, sys, pathlib
req = json.loads(sys.stdin.read())
cnt_file = pathlib.Path(req["worktree_dir"]) / ".plugin_runs"
n = int(cnt_file.read_text()) + 1 if cnt_file.exists() else 1
cnt_file.write_text(str(n))
tier = (pathlib.Path(req["worktree_dir"]) / "affected.toml").read_text().strip()
print(json.dumps({
    "src": "services/b/client.py::call_a",
    "dst": "src/a.py::a",
    "kind": "mesh_calls",
    "file": "services/b/client.py",
    "line": 12,
    "meta": {"tier": tier, "run": n}
}))
"#,
    );
    wt.write_file(".gitignore", ".plugin_runs\n");
    wt.commit_all("initial plugin setup");

    let runner = PluginRunner::new(5_000);
    let argv = vec!["python3".to_string(), "scripts/edges.py".to_string()];
    let input = EdgesPluginInput {
        worktree_dir: wt.path().to_string_lossy().into_owned(),
        changed_files: vec!["src/a.py".to_string()],
        mode: PluginMode::Delta,
    };

    // 1st run: clean worktree -> executes plugin and caches by blob SHA.
    let r1 = runner.run_edges(wt.path(), &argv, &input).expect("run 1");
    assert!(!r1.from_cache);
    assert!(!r1.cache_bypassed_dirty);
    assert_eq!(r1.value.len(), 1);
    assert_eq!(r1.value[0].confidence, EdgeConfidence::Plugin);
    assert_eq!(r1.value[0].kind, "mesh_calls");
    assert_eq!(runner.cache_len(), 1);

    // 2nd run: still clean -> hits cache, subprocess NOT re-executed.
    let r2 = runner.run_edges(wt.path(), &argv, &input).expect("run 2");
    assert!(r2.from_cache);
    assert!(!r2.cache_bypassed_dirty);
    let runs_after_2 = std::fs::read_to_string(wt.path().join(".plugin_runs")).unwrap();
    assert_eq!(runs_after_2, "1");

    // 3rd run: dirty `affected.toml` -> automatically bypasses cache!
    wt.write_file("affected.toml", "tier = \"v2-dirty\"\n");
    let r3 = runner.run_edges(wt.path(), &argv, &input).expect("run 3");
    assert!(!r3.from_cache);
    assert!(r3.cache_bypassed_dirty);
    assert_eq!(
        r3.value[0].meta.as_ref().unwrap()["tier"],
        serde_json::json!("tier = \"v2-dirty\"")
    );
    let runs_after_3 = std::fs::read_to_string(wt.path().join(".plugin_runs")).unwrap();
    assert_eq!(runs_after_3, "2");

    // 4th run: commit `affected.toml` -> new blob SHA -> misses once, then caches cleanly!
    wt.commit_all("update affected.toml");
    let r4 = runner.run_edges(wt.path(), &argv, &input).expect("run 4");
    assert!(!r4.from_cache);
    assert!(!r4.cache_bypassed_dirty);
    let r5 = runner.run_edges(wt.path(), &argv, &input).expect("run 5");
    assert!(r5.from_cache);
    assert_eq!(runner.cache_len(), 2);
}

#[test]
fn plugin_runner_impact_log_parser_timeout_and_errors() {
    let wt = TempGitWorktree::new("plugin-errors");
    wt.write_file(
        "scripts/impact.py",
        r#"import json, sys
req = json.loads(sys.stdin.read())
print(json.dumps({
    "suites": ["unit", "mesh"],
    "test_paths": ["tests/test_mesh.py"],
    "review_tier": "strict",
    "docs_only": False,
    "boundaries": ["auth->billing"],
    "ratchets": ["dup-ratchet"],
    "warnings": ["check migration"]
}))
"#,
    );
    wt.write_file(
        "scripts/logs.py",
        r#"import json, sys
req = json.loads(sys.stdin.read())
print(json.dumps({
    "handled": True,
    "tool": "custom-gate",
    "failures": [{"id": "f1", "summary": "ratchet +2", "file": "a.py", "line": 7}]
}))
"#,
    );
    wt.write_file("scripts/slow.py", "import time; time.sleep(5)\n");
    wt.write_file(
        "scripts/fail.py",
        "import sys; sys.stderr.write('boom'); sys.exit(2)\n",
    );
    wt.write_file("scripts/bad_json.py", "print('not json at all')\n");
    wt.write_file("gate.log", "failure line\n");
    wt.commit_all("add plugin scripts");

    let runner = PluginRunner::new(5_000);

    // Impact plugin success
    let imp = runner
        .run_impact(
            wt.path(),
            &["python3".into(), "scripts/impact.py".into()],
            &ImpactPluginInput {
                worktree_dir: wt.path().to_string_lossy().into_owned(),
                paths: vec!["src/a.py".into()],
                base_sha: Some("abc123".into()),
            },
        )
        .expect("impact plugin");
    assert_eq!(imp.value.suites, vec!["unit", "mesh"]);
    assert_eq!(imp.value.review_tier.as_deref(), Some("strict"));
    assert_eq!(imp.value.ratchets, vec!["dup-ratchet"]);

    // Log parser plugin success
    let lp = runner
        .run_log_parser(
            wt.path(),
            &["python3".into(), "scripts/logs.py".into()],
            &LogParserPluginInput {
                log_path: wt.path().join("gate.log").to_string_lossy().into_owned(),
                worktree_dir: wt.path().to_string_lossy().into_owned(),
            },
        )
        .expect("log parser plugin");
    assert!(lp.value.handled);
    assert_eq!(lp.value.tool.as_deref(), Some("custom-gate"));
    assert_eq!(lp.value.failures.len(), 1);

    // Strict wall-clock timeout (fast: 150 ms)
    let fast_timeout = PluginRunner::new(150);
    let err = fast_timeout
        .run_impact(
            wt.path(),
            &["python3".into(), "scripts/slow.py".into()],
            &ImpactPluginInput {
                worktree_dir: wt.path().to_string_lossy().into_owned(),
                paths: vec![],
                base_sha: None,
            },
        )
        .unwrap_err();
    assert!(matches!(err, PluginError::Timeout { .. }), "got {err:?}");

    // Non-zero exit
    let err = runner
        .run_impact(
            wt.path(),
            &["python3".into(), "scripts/fail.py".into()],
            &ImpactPluginInput {
                worktree_dir: wt.path().to_string_lossy().into_owned(),
                paths: vec![],
                base_sha: None,
            },
        )
        .unwrap_err();
    match err {
        PluginError::NonZeroExit { code, stderr, .. } => {
            assert_eq!(code, Some(2));
            assert!(stderr.contains("boom"));
        }
        other => panic!("expected NonZeroExit, got {other:?}"),
    }

    // Invalid JSON output
    let err = runner
        .run_impact(
            wt.path(),
            &["python3".into(), "scripts/bad_json.py".into()],
            &ImpactPluginInput {
                worktree_dir: wt.path().to_string_lossy().into_owned(),
                paths: vec![],
                base_sha: None,
            },
        )
        .unwrap_err();
    assert!(
        matches!(err, PluginError::InvalidOutput { .. }),
        "got {err:?}"
    );
}

// ===========================================================================
// 2. aira_inspect tests
// ===========================================================================

#[test]
fn inspect_honest_unevaluated_when_index_incomplete() {
    let wt = TempGitWorktree::new("inspect-uneval");
    wt.write_file("src/app.py", "def run():\n    return 1\n");
    let scope = wt.scope();

    let params = InspectParams {
        target: "src/app.py".into(),
        targets: Vec::new(),
        operation: InspectOperation::Target,
        names: None,
        kinds: None,
        path: None,
        include_slices: None,
        include_commits: None,
        budget_tokens: None,
        scope_dir: None,
    };

    // Missing index
    let missing_store = MockIndexStore {
        state: IndexState::missing(),
        ..MockIndexStore::default()
    };
    let err = handle_inspect(&missing_store, &scope, &params).unwrap_err();
    assert!(err.is_unevaluated());
    assert_eq!(err.aira_code(), codes::U_INTEL_INDEX_MISSING);

    // Building index
    let building_store = MockIndexStore {
        state: IndexState::building(None),
        ..MockIndexStore::default()
    };
    let err = handle_inspect(&building_store, &scope, &params).unwrap_err();
    assert!(err.is_unevaluated());
    assert_eq!(err.aira_code(), codes::U_INTEL_INDEX_BUILDING);

    // Ready status but complete=false -> still unevaluated!
    let incomplete_store = MockIndexStore {
        state: IndexState {
            base_sha: Some("abc".into()),
            overlay_files: 0,
            complete: false,
            status: intel_proto::IndexStatus::Ready,
            ..Default::default()
        },
        ..MockIndexStore::default()
    };
    let err = handle_inspect(&incomplete_store, &scope, &params).unwrap_err();
    assert!(err.is_unevaluated());
    assert_eq!(err.aira_code(), codes::U_INTEL_UNEVALUATED);
}

#[test]
fn inspect_target_caller_splits_test_closure_citations_commits_and_budget() {
    let wt = TempGitWorktree::new("inspect-full");
    wt.write_file(
        ".aira/config",
        r#"{
  "schema": 2,
  "intel": {
    "unit_globs": [
      {"kind": "service", "glob": "services/*/**"},
      {"kind": "lib", "glob": "libs/*/**"}
    ],
    "plugins": {
      "edges": ["python3", "scripts/mesh_edges.py"]
    }
  }
}"#,
    );
    wt.write_file(
        "scripts/mesh_edges.py",
        r#"import json
print(json.dumps({
    "src": "services/billing/worker.py::charge",
    "dst": "services/auth/core.py::verify_token",
    "kind": "mesh_calls",
    "file": "services/billing/worker.py",
    "line": 88
}))
"#,
    );
    wt.write_file(
        "services/auth/core.py",
        "# covers: VR-207, VR-208\n# verifies: AIRA-10\ndef verify_token(tok):\n    secret = 'AKIA1234567890ABCDEF'\n    return bool(tok) and secret != ''\n\ndef helper_fn():\n    return 42\n",
    );
    wt.commit_all("c1");
    wt.write_file("services/auth/core.py", "# covers: VR-207, VR-208\n# verifies: AIRA-10\ndef verify_token(tok):\n    secret = 'AKIA1234567890ABCDEF'\n    return bool(tok) and secret != '' # c2\n\ndef helper_fn():\n    return 42\n");
    wt.commit_all("c2");
    wt.write_file("services/auth/core.py", "# covers: VR-207, VR-208\n# verifies: AIRA-10\ndef verify_token(tok):\n    secret = 'AKIA1234567890ABCDEF'\n    return bool(tok) and secret != '' # c3\n\ndef helper_fn():\n    return 42\n");
    wt.commit_all("c3");
    wt.write_file("services/auth/core.py", "# covers: VR-207, VR-208\n# verifies: AIRA-10\ndef verify_token(tok):\n    secret = 'AKIA1234567890ABCDEF'\n    return bool(tok) and secret != '' # c4\n\ndef helper_fn():\n    return 42\n");
    wt.commit_all("c4");

    let mut store = MockIndexStore::ready();
    let target_sym = make_sym(
        "services/auth/core.py",
        "verify_token",
        SymbolKind::Function,
        "python",
        3,
        5,
        false,
    );
    let helper_sym = make_sym(
        "services/auth/core.py",
        "helper_fn",
        SymbolKind::Function,
        "python",
        7,
        8,
        false,
    );
    store.add_symbol(target_sym.clone());
    store.add_symbol(helper_sym);

    // Same-package caller (same unit `services/auth`)
    store.add_edge(EdgeRecord {
        src: "services/auth/routes.py::login".into(),
        dst: target_sym.id.clone(),
        kind: edge_kind::CALLS.into(),
        file: "services/auth/routes.py".into(),
        line: 20,
        confidence: EdgeConfidence::Ast,
        meta: None,
    });
    // Cross-tree caller (`libs/gateway`)
    store.add_edge(EdgeRecord {
        src: "libs/gateway/mw.py::check".into(),
        dst: target_sym.id.clone(),
        kind: edge_kind::CALLS.into(),
        file: "libs/gateway/mw.py".into(),
        line: 14,
        confidence: EdgeConfidence::Scip,
        meta: None,
    });
    // Transitive test helper -> test -> fixture chain!
    // Direct caller: test helper (distance 1)
    store.add_edge(EdgeRecord {
        src: "tests/helpers/auth_helper.py::make_verified".into(),
        dst: target_sym.id.clone(),
        kind: edge_kind::CALLS.into(),
        file: "tests/helpers/auth_helper.py".into(),
        line: 9,
        confidence: EdgeConfidence::Ast,
        meta: None,
    });
    // Test calls test helper (distance 2)
    store.add_edge(EdgeRecord {
        src: "tests/test_login.py::test_valid_login".into(),
        dst: "tests/helpers/auth_helper.py::make_verified".into(),
        kind: edge_kind::CALLS.into(),
        file: "tests/test_login.py".into(),
        line: 33,
        confidence: EdgeConfidence::Ast,
        meta: None,
    });
    // Test uses conftest fixture (distance 3)
    store.add_symbol(make_sym(
        "tests/conftest.py",
        "auth_fixture",
        SymbolKind::Function,
        "python",
        1,
        2,
        false,
    ));
    store.add_edge(EdgeRecord {
        src: "tests/test_login.py::test_valid_login".into(),
        dst: "tests/conftest.py::auth_fixture".into(),
        kind: edge_kind::REFERENCES.into(),
        file: "tests/test_login.py".into(),
        line: 31,
        confidence: EdgeConfidence::Ast,
        meta: None,
    });

    let scope = wt.scope();

    // A. `target` operation
    let out = handle_inspect(
        &store,
        &scope,
        &InspectParams {
            target: "services/auth/core.py".into(),
            targets: Vec::new(),
            operation: InspectOperation::Target,
            names: None,
            kinds: None,
            path: None,
            include_slices: Some(false),
            include_commits: Some(true),
            budget_tokens: Some(1500),
            scope_dir: None,
        },
    )
    .expect("inspect target");
    assert!(!out.truncated);
    assert_eq!(
        out.data.resolved_path.as_deref(),
        Some("services/auth/core.py")
    );
    assert_eq!(out.data.callers.same_pkg.len(), 1);
    assert_eq!(out.data.callers.cross_tree.len(), 1);
    assert_eq!(out.data.callers.mesh_or_contract.len(), 1);
    assert_eq!(out.data.callers.test.len(), 1);

    // Transitive test closure must contain Helper (d=1), Test (d=2), and Fixture (d=3)!
    assert!(out
        .data
        .tests
        .iter()
        .any(|t| t.path == "tests/helpers/auth_helper.py"
            && t.kind == TestCoverageKind::Helper
            && t.distance == 1));
    assert!(out
        .data
        .tests
        .iter()
        .any(|t| t.path == "tests/test_login.py"
            && t.kind == TestCoverageKind::Test
            && t.distance == 2));
    assert!(out.data.tests.iter().any(|t| t.path == "tests/conftest.py"
        && t.kind == TestCoverageKind::Fixture
        && t.distance == 3));

    assert_eq!(out.data.covers_ids, vec!["VR-207", "VR-208"]);
    assert_eq!(out.data.verifies_ids, vec!["AIRA-10"]);
    assert_eq!(
        out.data.test_command.as_deref(),
        Some("pytest tests/test_login.py")
    );
    // Capped at last 3 commits even though 4 exist in git history!
    assert_eq!(out.data.recent_commits.len(), 3);
    assert_eq!(out.data.recent_commits[0].subject, "c4");

    // B. `symbol` (`read_symbol`) operation with exact AST line slicing & secret redaction!
    let sym_out = handle_inspect(
        &store,
        &scope,
        &InspectParams {
            target: "services/auth/core.py".into(),
            targets: Vec::new(),
            operation: InspectOperation::Symbol,
            names: Some(vec!["verify_token".into()]),
            kinds: None,
            path: None,
            include_slices: None, // defaults to true for Symbol
            include_commits: None,
            budget_tokens: Some(1000),
            scope_dir: None,
        },
    )
    .expect("inspect symbol");
    assert_eq!(sym_out.data.slices.len(), 1);
    let sl = &sym_out.data.slices[0];
    assert_eq!(sl.start_line, 3);
    assert_eq!(sl.end_line, 5);
    assert!(sl.redacted);
    assert!(!sl.content.contains("AKIA1234567890ABCDEF"));
    assert!(sl.content.contains("[REDACTED]"));

    // C. `outline` operation (compact symbols, no callers)
    let outline_out = handle_inspect(
        &store,
        &scope,
        &InspectParams {
            target: "services/auth/core.py".into(),
            targets: Vec::new(),
            operation: InspectOperation::Outline,
            names: None,
            kinds: None,
            path: None,
            include_slices: None,
            include_commits: None,
            budget_tokens: Some(500),
            scope_dir: None,
        },
    )
    .expect("inspect outline");
    assert_eq!(outline_out.data.symbols.len(), 2);
    assert!(outline_out.data.slices.is_empty());
    assert!(outline_out.data.callers.same_pkg.is_empty());

    // D. Tight `budget_tokens` enforces truncation + drill-down warning
    let tight = handle_inspect(
        &store,
        &scope,
        &InspectParams {
            target: "services/auth/core.py".into(),
            targets: Vec::new(),
            operation: InspectOperation::Target,
            names: None,
            kinds: None,
            path: None,
            include_slices: Some(true),
            include_commits: None,
            budget_tokens: Some(35),
            scope_dir: None,
        },
    )
    .expect("inspect tight budget");
    assert!(tight.truncated);
    assert!(tight
        .data
        .warnings
        .iter()
        .any(|w| w.contains("truncated") && w.contains("budget_tokens")));
}

// ===========================================================================
// 3. aira_docs tests
// ===========================================================================

#[test]
fn docs_section_toc_ledger_search_and_readonly_index_hint() {
    let wt = TempGitWorktree::new("docs-all");
    wt.write_file(
        ".aira/config",
        r#"{
  "schema": 2,
  "store": {
    "format": "entry-v1",
    "dir": ".aira/entries",
    "classes": [
      {
        "name": "requirement",
        "prefixes": ["VR"],
        "statuses": ["draft", "active", "superseded", "dropped"],
        "dead": ["superseded", "dropped"],
        "default_status": "draft",
        "keys": [
          {"name": "owner", "type": "string"},
          {"name": "priority", "type": "enum", "values": ["p0", "p1", "p2"]}
        ]
      }
    ]
  },
  "intel": {
    "docs": {
      "weights": [
        {"glob": "docs/MAP.md", "weight": 120},
        {"glob": "docs/architecture/**", "weight": 100},
        {"glob": "docs/retired/**", "weight": 5, "retired": true}
      ],
      "index_files": ["docs/README.md", "docs/plans/README.md"]
    }
  }
}"#,
    );
    wt.write_file(
        "docs/architecture/mesh.md",
        "\
# 1. Mesh Overview
Intro paragraph.

## §2.1 Token Auth & Rotation
Auth tokens use Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.payload.sig
Line two of auth.

## 2.2 Retry Policy
Bounded exponential backoff.
",
    );
    wt.write_file(
        "docs/retired/old-mesh.md",
        "# Old Mesh\nDeprecated design.\n",
    );
    wt.write_file(
        "docs/README.md",
        "\
# Documentation Index

## Architecture

| Doc | Summary |
| --- | --- |
| [Mesh](architecture/mesh.md) | Mesh overview |

## Misc
- [Notes](notes.md) — misc notes
",
    );
    wt.write_file(
        "docs/plans/README.md",
        "\
# Plans

## 2026 Plans
- [2026-12-01 Alpha](2026-12-01-alpha.md) — initial alpha
",
    );
    wt.write_file(
        ".aira/entries/VR-207.md",
        "title: Old Token Rule\nstatus: superseded\n\nReplaced by VR-300.\n",
    );
    wt.commit_all("initial docs and VR-207");

    let mut store = MockIndexStore::ready();
    store.ledger.insert(
        "VR-207".into(),
        LedgerRecord {
            id: "VR-207".into(),
            class: Some("requirement".into()),
            status: "superseded".into(),
            is_dead: false, // Handler must still detect dead from `.aira/config` + builtin!
            title: "Old Token Rule".into(),
            file: ".aira/entries/VR-207.md".into(),
            fields: BTreeMap::new(),
            body_excerpt: Some("Replaced by VR-300.".into()),
        },
    );
    store.add_edge(EdgeRecord {
        src: "services/auth/core.py::verify_token".into(),
        dst: "VR-207".into(),
        kind: edge_kind::COVERS.into(),
        file: "services/auth/core.py".into(),
        line: 1,
        confidence: EdgeConfidence::Ast,
        meta: None,
    });
    store.add_edge(EdgeRecord {
        src: "tests/test_auth.py::test_token".into(),
        dst: "VR-207".into(),
        kind: edge_kind::VERIFIES.into(),
        file: "tests/test_auth.py".into(),
        line: 10,
        confidence: EdgeConfidence::Ast,
        meta: None,
    });

    // Search results intentionally put retired doc FIRST to verify handler down-ranks it!
    store.search_results = vec![
        DocSection {
            path: "docs/retired/old-mesh.md".into(),
            heading: "Old Mesh".into(),
            level: 1,
            section_num: None,
            slug: "old-mesh".into(),
            start_line: 1,
            end_line: 2,
            token_estimate: 10,
            weight: 50,
            retired: false,
            blob_sha: None,
        },
        DocSection {
            path: "docs/architecture/mesh.md".into(),
            heading: "Mesh Overview".into(),
            level: 1,
            section_num: Some("1".into()),
            slug: "mesh-overview".into(),
            start_line: 1,
            end_line: 3,
            token_estimate: 15,
            weight: 50,
            retired: false,
            blob_sha: None,
        },
        DocSection {
            path: "docs/MAP.md".into(),
            heading: "Mesh Map".into(),
            level: 1,
            section_num: None,
            slug: "mesh-map".into(),
            start_line: 1,
            end_line: 10,
            token_estimate: 20,
            weight: 50,
            retired: false,
            blob_sha: None,
        },
    ];

    let scope = wt.scope();

    // A. `section` by `§2.1` + secret redaction
    let sec_num = handle_docs(
        &store,
        &scope,
        &DocsParams {
            operation: DocsOperation::Section,
            path: Some("docs/architecture/mesh.md".into()),
            section: Some("§2.1".into()),
            ids: None,
            query: None,
            budget_tokens: Some(600),
            scope_dir: None,
        },
    )
    .expect("docs section by §2.1");
    assert_eq!(sec_num.data.slices.len(), 1);
    assert_eq!(sec_num.data.slices[0].start_line, 4);
    assert_eq!(sec_num.data.slices[0].end_line, 7);
    assert!(sec_num.data.slices[0].redacted);
    assert!(!sec_num.data.slices[0].content.contains("eyJhbGci"));
    assert!(sec_num.data.slices[0].content.contains("[REDACTED]"));

    // B. `section` by `#slug` and fuzzy heading
    let sec_slug = handle_docs(
        &store,
        &scope,
        &DocsParams {
            operation: DocsOperation::Section,
            path: Some("docs/architecture/mesh.md".into()),
            section: Some("#22-retry-policy".into()),
            ids: None,
            query: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("docs section by slug");
    assert!(sec_slug.data.slices[0]
        .content
        .contains("Bounded exponential backoff"));

    let sec_fuzzy = handle_docs(
        &store,
        &scope,
        &DocsParams {
            operation: DocsOperation::Section,
            path: Some("docs/architecture/mesh.md".into()),
            section: Some("Retry".into()),
            ids: None,
            query: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("docs section fuzzy");
    assert_eq!(sec_fuzzy.data.sections[0].heading, "2.2 Retry Policy");

    // C. `toc`
    let toc = handle_docs(
        &store,
        &scope,
        &DocsParams {
            operation: DocsOperation::Toc,
            path: Some("docs/architecture/mesh.md".into()),
            section: None,
            ids: None,
            query: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("docs toc");
    assert_eq!(toc.data.sections.len(), 3);
    assert_eq!(toc.data.sections[1].section_num.as_deref(), Some("§2.1"));
    assert!(toc.data.sections[1].token_estimate > 0);

    // D. `ledger` (row + commits + covers/verifies sites + `.aira/config` schema + dead warning)
    let ledger = handle_docs(
        &store,
        &scope,
        &DocsParams {
            operation: DocsOperation::Ledger,
            path: None,
            section: None,
            ids: Some(vec!["VR-207".into()]),
            query: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("docs ledger");
    assert_eq!(ledger.data.ledger_entries.len(), 1);
    let entry = &ledger.data.ledger_entries[0];
    assert!(entry.record.is_dead);
    assert_eq!(entry.covers_sites.len(), 1);
    assert_eq!(entry.verifies_sites.len(), 1);
    assert!(!entry.recent_commits.is_empty());
    let schema = entry.class_schema.as_ref().expect("class_schema loaded");
    assert_eq!(schema.name, "requirement");
    assert!(schema.dead.contains(&"superseded".to_string()));
    assert_eq!(schema.keys.len(), 2);
    assert!(ledger
        .data
        .retired_warnings
        .iter()
        .any(|w| w.contains("VR-207") && w.contains("superseded")));

    // E. `search` (weighted ranking + `docs/retired/` down-ranked and flagged!)
    let search = handle_docs(
        &store,
        &scope,
        &DocsParams {
            operation: DocsOperation::Search,
            path: None,
            section: None,
            ids: None,
            query: Some("mesh".into()),
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("docs search");
    assert_eq!(search.data.sections.len(), 3);
    // MAP.md (weight 120) should outrank architecture (100), and retired must be LAST!
    assert_eq!(search.data.sections[0].path, "docs/MAP.md");
    assert_eq!(search.data.sections[2].path, "docs/retired/old-mesh.md");
    assert!(search.data.sections[2].retired);
    assert!(search
        .data
        .retired_warnings
        .iter()
        .any(|w| w.contains("docs/retired/old-mesh.md")));

    // F. `index_hint` (read-only analysis: exact line + matching table/bullet format; NO mutation)
    let before_readme = std::fs::read_to_string(wt.path().join("docs/README.md")).unwrap();
    let before_plans = std::fs::read_to_string(wt.path().join("docs/plans/README.md")).unwrap();

    let hint_arch = handle_docs(
        &store,
        &scope,
        &DocsParams {
            operation: DocsOperation::IndexHint,
            path: Some("docs/architecture/new-protocol.md".into()),
            section: None,
            ids: None,
            query: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("index_hint arch");
    let first_hint = &hint_arch.data.index_hints[0];
    assert_eq!(first_hint.index_file, "docs/README.md");
    assert_eq!(first_hint.suggested_section, "Architecture");
    assert_eq!(first_hint.insert_after_line, 7);
    assert!(first_hint
        .suggested_line
        .starts_with("| [new protocol](architecture/new-protocol.md) |"));

    let hint_plan = handle_docs(
        &store,
        &scope,
        &DocsParams {
            operation: DocsOperation::IndexHint,
            path: Some("docs/plans/2026-12-21-beta.md".into()),
            section: None,
            ids: None,
            query: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("index_hint plan");
    let plan_hint = &hint_plan.data.index_hints[0];
    assert_eq!(plan_hint.index_file, "docs/plans/README.md");
    assert_eq!(plan_hint.insert_after_line, 4);
    assert!(plan_hint
        .suggested_line
        .starts_with("- [2026 12 21 beta](2026-12-21-beta.md) — "));

    // Verify strictly read-only: zero file mutations!
    assert_eq!(
        before_readme,
        std::fs::read_to_string(wt.path().join("docs/README.md")).unwrap()
    );
    assert_eq!(
        before_plans,
        std::fs::read_to_string(wt.path().join("docs/plans/README.md")).unwrap()
    );
}

// ===========================================================================
// 4. aira_impact tests
// ===========================================================================

#[test]
fn impact_preflight_multihop_plugin_merge_and_citation_diff() {
    let wt = TempGitWorktree::new("impact-preflight");
    wt.write_file(
        ".aira/config",
        r#"{
  "schema": 2,
  "intel": {
    "unit_globs": [
      {"kind": "service", "glob": "services/*/**"},
      {"kind": "contract", "glob": "contracts/**"}
    ],
    "plugins": {
      "impact": ["python3", "scripts/impact.py"]
    }
  }
}"#,
    );
    wt.write_file(
        "scripts/impact.py",
        r#"import json
print(json.dumps({
    "suites": ["auth-unit", "mesh-smoke"],
    "test_paths": ["tests/test_plugin_extra.py"],
    "review_tier": "tier-2",
    "docs_only": False,
    "boundaries": ["auth->billing"],
    "ratchets": ["dup-ratchet"],
    "warnings": ["plugin advisory"]
}))
"#,
    );
    wt.write_file(
        "services/auth/core.py",
        "# covers: VR-100\ndef auth(): pass\n",
    );
    wt.commit_all("base main");

    // Feature branch edits `services/auth/core.py`: removes VR-100, adds VR-200 (exists), VR-999 (dangling), VR-301 (dead)
    wt.git(&["checkout", "-b", "feat/auth-change"]);
    wt.write_file(
        "services/auth/core.py",
        "# covers: VR-200, VR-999, VR-301\n# verifies: VR-200\ndef auth(): return True\n",
    );

    let mut store = MockIndexStore::ready();
    store.add_symbol(make_sym(
        "services/auth/core.py",
        "auth",
        SymbolKind::Function,
        "python",
        3,
        3,
        false,
    ));
    // Hop 1: prod caller
    store.add_edge(EdgeRecord {
        src: "services/api/handler.py::handle".into(),
        dst: "services/auth/core.py::auth".into(),
        kind: edge_kind::CALLS.into(),
        file: "services/api/handler.py".into(),
        line: 10,
        confidence: EdgeConfidence::Ast,
        meta: None,
    });
    // Hop 2: mesh peer calling hop-1 handler
    store.add_edge(EdgeRecord {
        src: "services/edge/proxy.py::forward".into(),
        dst: "services/api/handler.py::handle".into(),
        kind: edge_kind::MESH_CALLS.into(),
        file: "services/edge/proxy.py".into(),
        line: 22,
        confidence: EdgeConfidence::Plugin,
        meta: None,
    });
    // Hop 2: contract consumer
    store.add_edge(EdgeRecord {
        src: "contracts/auth_v1.py::schema".into(),
        dst: "services/api/handler.py::handle".into(),
        kind: edge_kind::CONTRACT_BINDS.into(),
        file: "contracts/auth_v1.py".into(),
        line: 5,
        confidence: EdgeConfidence::Plugin,
        meta: None,
    });
    // Hop 1: test target
    store.add_edge(EdgeRecord {
        src: "tests/test_auth.py::test_auth".into(),
        dst: "services/auth/core.py::auth".into(),
        kind: edge_kind::CALLS.into(),
        file: "tests/test_auth.py".into(),
        line: 12,
        confidence: EdgeConfidence::Ast,
        meta: None,
    });

    store.ledger.insert(
        "VR-200".into(),
        LedgerRecord {
            id: "VR-200".into(),
            class: None,
            status: "active".into(),
            is_dead: false,
            title: "Active req".into(),
            file: ".aira/entries/VR-200.md".into(),
            fields: BTreeMap::new(),
            body_excerpt: None,
        },
    );
    store.ledger.insert(
        "VR-301".into(),
        LedgerRecord {
            id: "VR-301".into(),
            class: None,
            status: "retired".into(),
            is_dead: true,
            title: "Retired req".into(),
            file: ".aira/entries/VR-301.md".into(),
            fields: BTreeMap::new(),
            body_excerpt: None,
        },
    );

    let out = handle_impact(
        &store,
        &wt.scope(),
        &ImpactParams {
            operation: ImpactOperation::Preflight,
            targets: None, // auto-detects changed files vs main!
            base: Some("main".into()),
            checkers: None,
            path: None,
            selector: None,
            budget_tokens: Some(1500),
            scope_dir: None,
        },
    )
    .expect("impact preflight");

    let pf = out.data.preflight.expect("preflight report");
    assert_eq!(pf.changed_paths, vec!["services/auth/core.py"]);
    assert!(!pf.docs_only);
    assert!(pf
        .blast_radius
        .iter()
        .any(|n| n.file == "services/api/handler.py"
            && n.hops == 1
            && n.relation == "prod_caller"));
    assert!(pf
        .blast_radius
        .iter()
        .any(|n| n.file == "services/edge/proxy.py" && n.hops == 2 && n.relation == "mesh_peer"));
    assert!(pf
        .blast_radius
        .iter()
        .any(|n| n.file == "contracts/auth_v1.py"
            && n.hops == 2
            && n.relation == "contract_consumer"
            && n.unit_kind.as_deref() == Some("contract")));
    // Merged test_paths from both AST graph and impact plugin
    assert!(pf.test_paths.contains(&"tests/test_auth.py".to_string()));
    assert!(pf
        .test_paths
        .contains(&"tests/test_plugin_extra.py".to_string()));
    assert_eq!(pf.suites, vec!["auth-unit", "mesh-smoke"]);
    assert_eq!(pf.review_tier.as_deref(), Some("tier-2"));
    assert_eq!(pf.boundaries, vec!["auth->billing"]);
    assert_eq!(pf.ratchets, vec!["dup-ratchet"]);

    // Citation diff consistency checks
    assert_eq!(pf.citation_diff.removed_covers, vec!["VR-100"]);
    assert_eq!(
        pf.citation_diff.added_covers,
        vec!["VR-200", "VR-301", "VR-999"]
    );
    assert_eq!(pf.citation_diff.added_verifies, vec!["VR-200"]);
    assert_eq!(pf.citation_diff.dangling_ids, vec!["VR-999"]);
    assert!(pf.warnings.iter().any(|w| w.contains("VR-301")));
}

#[test]
fn impact_diff_diagnostics_only_new_findings_and_blob_cache() {
    let wt = TempGitWorktree::new("impact-diag");
    // Mock ruff-format checker and pyright-format checker that flag marker comments
    wt.write_file(
        "scripts/mock_ruff.py",
        r#"import json, sys, pathlib
out = []
for f in sys.argv[1:]:
    p = pathlib.Path(f)
    if not p.exists():
        continue
    for idx, line in enumerate(p.read_text().splitlines(), 1):
        if "BAD_RUFF_OLD" in line:
            out.append({"filename": f, "code": "F401", "message": "unused old import", "location": {"row": idx, "column": 1}})
        if "BAD_RUFF_FIXED" in line:
            out.append({"filename": f, "code": "F841", "message": "unused local fixed", "location": {"row": idx, "column": 1}})
        if "BAD_RUFF_NEW" in line:
            out.append({"filename": f, "code": "E711", "message": "comparison to None", "location": {"row": idx, "column": 5}})
print(json.dumps(out))
sys.exit(1 if out else 0)
"#,
    );
    wt.write_file(
        "scripts/mock_pyright.py",
        r#"import json, sys, pathlib
diags = []
for f in sys.argv[1:]:
    p = pathlib.Path(f)
    if not p.exists():
        continue
    for idx, line in enumerate(p.read_text().splitlines()):
        if "BAD_TYPE_NEW" in line:
            diags.append({
                "file": f,
                "severity": "error",
                "rule": "reportArgumentType",
                "message": "str is not assignable to int",
                "range": {"start": {"line": idx, "character": 3}}
            })
print(json.dumps({"generalDiagnostics": diags}))
sys.exit(1 if diags else 0)
"#,
    );
    wt.write_file(
        ".aira/config",
        r#"{
  "schema": 1,
  "intel": {
    "checkers": {
      "ruff": ["python3", "scripts/mock_ruff.py"],
      "pyright": ["python3", "scripts/mock_pyright.py"]
    }
  }
}"#,
    );
    wt.write_file(
        "src/app.py",
        "# line 1\nimport os  # BAD_RUFF_OLD\nx = 1  # BAD_RUFF_FIXED\n",
    );
    wt.commit_all("base main with pre-existing lint issues");

    // Branch shifts BAD_RUFF_OLD down by 2 lines, fixes BAD_RUFF_FIXED, adds BAD_RUFF_NEW & BAD_TYPE_NEW
    wt.git(&["checkout", "-b", "feat/lint-test"]);
    wt.write_file(
        "src/app.py",
        "# added header 1\n# added header 2\n# line 3\nimport os  # BAD_RUFF_OLD\ny = None == True  # BAD_RUFF_NEW\nz: int = 'oops'  # BAD_TYPE_NEW\n",
    );

    let engine = ToolsEngine::default();
    let store = MockIndexStore::ready();
    let params = ImpactParams {
        operation: ImpactOperation::DiffDiagnostics,
        targets: None,
        base: Some("main".into()),
        checkers: None,
        path: None,
        selector: None,
        budget_tokens: Some(1500),
        scope_dir: None,
    };

    let out = engine
        .impact_outcome(&store, &wt.scope(), &params)
        .expect("diff_diagnostics run 1");
    let diag = out.data.diagnostics.expect("diagnostics report");

    assert_eq!(diag.checkers_run, vec!["pyright", "ruff"]);
    assert_eq!(
        diag.unchanged_count, 1,
        "shifted BAD_RUFF_OLD must be unchanged"
    );
    assert_eq!(diag.fixed_count, 1, "removed BAD_RUFF_FIXED must be fixed");
    assert_eq!(
        diag.new_findings.len(),
        2,
        "only new ruff + new pyright findings"
    );

    let ruff_new = diag
        .new_findings
        .iter()
        .find(|f| f.checker == "ruff")
        .expect("new ruff finding");
    assert_eq!(ruff_new.rule.as_deref(), Some("E711"));
    assert_eq!(ruff_new.line, 5);

    let pyright_new = diag
        .new_findings
        .iter()
        .find(|f| f.checker == "pyright")
        .expect("new pyright finding");
    assert_eq!(pyright_new.rule.as_deref(), Some("reportArgumentType"));
    assert_eq!(pyright_new.line, 6); // 0-indexed line 5 -> 1-indexed line 6!

    // Merge-base blob cache was populated for both checkers on `src/app.py`
    assert_eq!(engine.checker_cache().len(), 2);

    // 2nd run reuses merge-base blob cache with identical output
    let out2 = engine
        .impact_outcome(&store, &wt.scope(), &params)
        .expect("diff_diagnostics run 2");
    assert_eq!(out2.data.diagnostics, Some(diag));
}

#[test]
fn impact_diff_diagnostics_filters_polyglot_targets_by_checker_language() {
    let wt = TempGitWorktree::new("impact-polyglot");
    // Mock ruff that fails loudly if passed any non-Python file!
    wt.write_file(
        "scripts/strict_ruff.py",
        r#"import json, sys, pathlib
out = []
for f in sys.argv[1:]:
    if not f.endswith((".py", ".pyi")):
        out.append({"filename": f, "code": "E999", "message": f"SyntaxError: non-python file {f}", "location": {"row": 1, "column": 1}})
    else:
        for idx, line in enumerate(pathlib.Path(f).read_text().splitlines(), 1):
            if "BAD_PY" in line:
                out.append({"filename": f, "code": "F401", "message": "unused import", "location": {"row": idx, "column": 1}})
print(json.dumps(out))
sys.exit(1 if out else 0)
"#,
    );
    wt.write_file(
        ".aira/config",
        r#"{
  "schema": 1,
  "intel": {
    "checkers": {
      "ruff": ["python3", "scripts/strict_ruff.py"]
    }
  }
}"#,
    );
    wt.write_file("src/app.py", "x = 1\n");
    wt.write_file("src/lib.rs", "pub fn ok() {}\n");
    wt.write_file("README.md", "# Docs\n");
    wt.commit_all("base");

    wt.git(&["checkout", "-b", "feat/polyglot"]);
    wt.write_file("src/lib.rs", "pub fn ok() -> i32 { 42 }\n");
    wt.write_file("README.md", "# Updated Docs\n");

    let engine = ToolsEngine::default();
    let store = MockIndexStore::ready();
    let params = ImpactParams {
        operation: ImpactOperation::DiffDiagnostics,
        targets: None,
        base: Some("main".into()),
        checkers: None,
        path: None,
        selector: None,
        budget_tokens: Some(1500),
        scope_dir: None,
    };

    // Only .rs and .md changed: ruff must be skipped completely (no false syntax errors).
    let out_non_py = engine
        .impact_outcome(&store, &wt.scope(), &params)
        .expect("diff_diagnostics non-py only");
    let diag_non_py = out_non_py.data.diagnostics.expect("diagnostics");
    assert!(diag_non_py.checkers_run.is_empty());
    assert!(diag_non_py.new_findings.is_empty());
    assert!(diag_non_py.warnings.is_empty());

    // Now also edit a .py file: ruff runs ONLY on src/app.py, never on src/lib.rs or README.md.
    wt.write_file("src/app.py", "import os  # BAD_PY\n");
    let out_mixed = engine
        .impact_outcome(&store, &wt.scope(), &params)
        .expect("diff_diagnostics mixed");
    let diag_mixed = out_mixed.data.diagnostics.expect("diagnostics");
    assert_eq!(diag_mixed.checkers_run, vec!["ruff"]);
    assert_eq!(diag_mixed.new_findings.len(), 1);
    assert_eq!(diag_mixed.new_findings[0].file, "src/app.py");
    assert_eq!(diag_mixed.new_findings[0].rule.as_deref(), Some("F401"));
}

#[test]
fn impact_pr_snapshot_ahead_behind_and_conflict_hunks() {
    let wt = TempGitWorktree::new("impact-pr");
    wt.write_file(
        "src/config.py",
        "line1 = 1\nline2 = 2\nval = 'base'\nline4 = 4\nline5 = 5\n",
    );
    wt.commit_all("base");

    wt.git(&["checkout", "-b", "feat/branch"]);
    wt.write_file("src/extra.py", "a = 1\n");
    wt.commit_all("ahead commit 1");
    wt.write_file("src/extra.py", "a = 2\n");
    wt.commit_all("ahead commit 2");

    // Advance main by 1 commit so feature branch is 2 ahead, 1 behind!
    wt.git(&["checkout", "main"]);
    wt.write_file("src/main_only.py", "m = 1\n");
    wt.commit_all("main advance");
    wt.git(&["checkout", "feat/branch"]);

    // Inject conflict markers + a secret into a dirty file
    wt.write_file(
        "src/config.py",
        "\
line1 = 1
line2 = 2
<<<<<<< HEAD
val = 'ours'
token = 'ghp_1234567890abcdefghijklmnop'
=======
val = 'theirs'
>>>>>>> main
line4 = 4
line5 = 5
",
    );

    let store = MockIndexStore::ready();
    let out = handle_impact(
        &store,
        &wt.scope(),
        &ImpactParams {
            operation: ImpactOperation::PrSnapshot,
            targets: None,
            base: Some("main".into()),
            checkers: None,
            path: None,
            selector: None,
            budget_tokens: Some(1500),
            scope_dir: None,
        },
    )
    .expect("pr_snapshot");

    let snap = out.data.pr_snapshot.expect("pr_snapshot report");
    assert_eq!(snap.branch.as_deref(), Some("feat/branch"));
    assert_eq!(snap.base_ref.as_deref(), Some("main"));
    assert!(snap.merge_base_sha.is_some());
    assert_eq!((snap.ahead, snap.behind), (Some(2), Some(1)));
    assert!(snap.dirty_files.contains(&"src/config.py".to_string()));
    assert_eq!(snap.conflict_hunks.len(), 1);
    let hunk = &snap.conflict_hunks[0];
    assert_eq!(hunk.file, "src/config.py");
    assert_eq!(hunk.start_line, 1); // includes 2 context lines before line 3
    assert_eq!(hunk.end_line, 10); // includes 2 context lines after line 8
    assert!(hunk.excerpt.contains("<<<<<<< HEAD"));
    assert!(hunk.excerpt.contains("[REDACTED]"));
    assert!(!hunk.excerpt.contains("ghp_1234567890abcdefghijklmnop"));
}

#[test]
fn impact_query_structured_toml_json_and_jsonl() {
    let wt = TempGitWorktree::new("impact-query");
    wt.write_file(
        "affected.toml",
        r#"
[meta]
version = 2

[tool."my.pkg"]
strict = true

[[rules]]
name = "auth-service"
kind = "service"
suite = "pytest services/auth"

[[rules]]
name = "billing-lib"
kind = "lib"
suite = "pytest libs/billing"
"#,
    );
    wt.write_file(
        "data/items.json",
        r#"{
  "items": [
    {"id": "a", "active": true, "secret": "AKIA1234567890ABCDEF"},
    {"id": "b", "active": false, "secret": "none"}
  ]
}"#,
    );
    wt.write_file(
        "logs/events.jsonl",
        "{\"level\":\"INFO\",\"msg\":\"started\"}\n{\"level\":\"ERROR\",\"msg\":\"rpc timeout on auth\"}\n{\"level\":\"ERROR\",\"msg\":\"disk full\"}\n",
    );

    let store = MockIndexStore::ready();
    let scope = wt.scope();

    // 1. TOML filter selector on array-of-tables
    let q_toml = handle_impact(
        &store,
        &scope,
        &ImpactParams {
            operation: ImpactOperation::QueryStructured,
            targets: None,
            base: None,
            checkers: None,
            path: Some("affected.toml".into()),
            selector: Some("rules[kind==\"service\"].suite".into()),
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("query toml");
    let sq = q_toml.data.structured.unwrap();
    assert_eq!(sq.format, "toml");
    assert_eq!(sq.matches, vec![serde_json::json!("pytest services/auth")]);

    // 2. TOML quoted key with dot
    let q_quoted = handle_impact(
        &store,
        &scope,
        &ImpactParams {
            operation: ImpactOperation::QueryStructured,
            targets: None,
            base: None,
            checkers: None,
            path: Some("affected.toml".into()),
            selector: Some("tool.\"my.pkg\".strict".into()),
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("query quoted toml key");
    assert_eq!(
        q_quoted.data.structured.unwrap().matches,
        vec![serde_json::json!(true)]
    );

    // 3. JSON filter + secret redaction
    let q_json = handle_impact(
        &store,
        &scope,
        &ImpactParams {
            operation: ImpactOperation::QueryStructured,
            targets: None,
            base: None,
            checkers: None,
            path: Some("data/items.json".into()),
            selector: Some("items[active==true]".into()),
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("query json");
    let json_matches = q_json.data.structured.unwrap().matches;
    assert_eq!(json_matches.len(), 1);
    assert_eq!(json_matches[0]["id"], serde_json::json!("a"));
    assert_eq!(json_matches[0]["secret"], serde_json::json!("[REDACTED]"));

    // 4. JSONL chained filter (`level==ERROR` and `msg~=timeout`)
    let q_jsonl = handle_impact(
        &store,
        &scope,
        &ImpactParams {
            operation: ImpactOperation::QueryStructured,
            targets: None,
            base: None,
            checkers: None,
            path: Some("logs/events.jsonl".into()),
            selector: Some("[level==\"ERROR\"][msg~=\"timeout\"].msg".into()),
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("query jsonl");
    let jl = q_jsonl.data.structured.unwrap();
    assert_eq!(jl.format, "jsonl");
    assert_eq!(jl.matches, vec![serde_json::json!("rpc timeout on auth")]);
}

#[test]
fn deterministic_tools_trait_dispatch_via_engine() {
    let wt = TempGitWorktree::new("engine-trait");
    wt.write_file("README.md", "# Title\nHello world.\n");
    let store = MockIndexStore::ready();
    let engine = ToolsEngine::default();
    let tools: &dyn DeterministicTools = &engine;

    let res = tools
        .docs(
            &store,
            &wt.scope(),
            &DocsParams {
                operation: DocsOperation::Toc,
                path: Some("README.md".into()),
                section: None,
                ids: None,
                query: None,
                budget_tokens: None,
                scope_dir: None,
            },
        )
        .expect("trait docs");
    assert_eq!(res.sections.len(), 1);
    assert_eq!(res.sections[0].heading, "Title");

    // Verify ToolError::InvalidArgument maps to E_ARGUMENT_INVALID
    let err = tools
        .docs(
            &store,
            &wt.scope(),
            &DocsParams {
                operation: DocsOperation::Section,
                path: None,
                section: None,
                ids: None,
                query: None,
                budget_tokens: None,
                scope_dir: None,
            },
        )
        .unwrap_err();
    assert!(matches!(err, ToolError::InvalidArgument(_)));
    assert_eq!(err.aira_code(), codes::E_ARGUMENT_INVALID);
}

// ===========================================================================
// 5. Additional edge-case & adversarial tests
// ===========================================================================

#[test]
fn inspect_rust_go_test_commands_symbol_lookup_and_plugin_failure_degradation() {
    let wt = TempGitWorktree::new("inspect-lang-cmd");
    wt.write_file(
        ".aira/config",
        r#"{"schema":1,"intel":{"plugins":{"edges":["python3","scripts/broken.py"]}}}"#,
    );
    wt.write_file("scripts/broken.py", "import sys; sys.exit(9)\n");
    wt.write_file("crates/mycrate/src/lib.rs", "pub fn calc() -> i32 { 42 }\n");
    wt.write_file("internal/pkg/foo.go", "package pkg\nfunc Foo() {}\n");
    wt.commit_all("init");

    let mut store = MockIndexStore::ready();
    store.add_symbol(make_sym(
        "crates/mycrate/src/lib.rs",
        "calc",
        SymbolKind::Function,
        "rust",
        1,
        1,
        false,
    ));
    store.add_symbol(make_sym(
        "internal/pkg/foo.go",
        "Foo",
        SymbolKind::Function,
        "go",
        2,
        2,
        false,
    ));

    // Look up Rust symbol by bare name (not file path); broken plugin emits warning instead of failing!
    let rs = handle_inspect(
        &store,
        &wt.scope(),
        &InspectParams {
            target: "calc".into(),
            targets: Vec::new(),
            operation: InspectOperation::Target,
            names: None,
            kinds: None,
            path: None,
            include_slices: Some(false),
            include_commits: None,
            budget_tokens: Some(600),
            scope_dir: None,
        },
    )
    .expect("inspect rust by symbol");
    assert_eq!(
        rs.data.resolved_path.as_deref(),
        Some("crates/mycrate/src/lib.rs")
    );
    assert_eq!(
        rs.data.test_command.as_deref(),
        Some("cargo test -p mycrate")
    );
    assert!(rs
        .data
        .warnings
        .iter()
        .any(|w| w.contains("edges plugin warning")));

    // Go file test command
    let go = handle_inspect(
        &store,
        &wt.scope(),
        &InspectParams {
            target: "internal/pkg/foo.go".into(),
            targets: Vec::new(),
            operation: InspectOperation::Target,
            names: None,
            kinds: None,
            path: None,
            include_slices: Some(false),
            include_commits: None,
            budget_tokens: Some(600),
            scope_dir: None,
        },
    )
    .expect("inspect go");
    assert_eq!(
        go.data.test_command.as_deref(),
        Some("go test ./internal/pkg")
    );

    // Missing target -> E_NOT_FOUND
    let nf = handle_inspect(
        &store,
        &wt.scope(),
        &InspectParams {
            target: "does/not/exist.rs".into(),
            targets: Vec::new(),
            operation: InspectOperation::Target,
            names: None,
            kinds: None,
            path: None,
            include_slices: None,
            include_commits: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .unwrap_err();
    assert_eq!(nf.aira_code(), codes::E_NOT_FOUND);
}

#[test]
fn docs_retired_section_utf8_truncation_and_incomplete_search_unevaluated() {
    let wt = TempGitWorktree::new("docs-edge");
    wt.write_file(
        "docs/retired/legacy.md",
        "# §1.0 Legacy Guide\nαβγδεζηθικλμνξοπρστυφχψω — very long UTF-8 body repeated "
            .repeat(10)
            .as_str(),
    );
    wt.write_file(
        ".aira/config",
        r#"{"schema":2,"store":{"format":"entry-v1","dir":".aira/entries","classes":[]}}"#,
    );
    wt.write_file(
        ".aira/entries/VR-500.md",
        "title: Disk Entry\nstatus: dropped\n\nBody text.\n",
    );
    wt.commit_all("docs edge");

    let ready_store = MockIndexStore::ready();
    let scope = wt.scope();

    // Reading retired section with tight budget truncates UTF-8 safely & warns retired
    let sec = handle_docs(
        &ready_store,
        &scope,
        &DocsParams {
            operation: DocsOperation::Section,
            path: Some("docs/retired/legacy.md".into()),
            section: Some("§1.0".into()),
            ids: None,
            query: None,
            budget_tokens: Some(300),
            scope_dir: None,
        },
    )
    .expect("retired section");
    assert!(sec.truncated);
    assert!(sec.data.slices[0].truncated);
    let content = &sec.data.slices[0].content;
    assert!(content.starts_with("# §1.0") && json_tokens(content) <= 300);
    assert!(sec.data.sections[0].retired);
    assert!(!sec.data.retired_warnings.is_empty());

    // Ledger disk fallback detects built-in dead status `dropped`
    let led = handle_docs(
        &ready_store,
        &scope,
        &DocsParams {
            operation: DocsOperation::Ledger,
            path: None,
            section: None,
            ids: Some(vec!["VR-500".into()]),
            query: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("disk fallback ledger");
    assert!(led.data.ledger_entries[0].record.is_dead);
    assert!(led
        .data
        .retired_warnings
        .iter()
        .any(|w| w.contains("VR-500") && w.contains("dropped")));

    // Search with incomplete index -> Unevaluated
    let missing_store = MockIndexStore {
        state: IndexState::missing(),
        ..MockIndexStore::default()
    };
    let err = handle_docs(
        &missing_store,
        &scope,
        &DocsParams {
            operation: DocsOperation::Search,
            path: None,
            section: None,
            ids: None,
            query: Some("legacy".into()),
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .unwrap_err();
    assert!(err.is_unevaluated());
    assert_eq!(err.aira_code(), codes::U_INTEL_INDEX_MISSING);
}

#[test]
fn impact_edge_cases_docs_only_path_escape_and_unknown_checker() {
    let wt = TempGitWorktree::new("impact-edge");
    wt.write_file("docs/guide.md", "# Guide\nhello\n");
    wt.commit_all("base");
    wt.write_file("docs/guide.md", "# Guide\nupdated\n");

    let ready_store = MockIndexStore::ready();
    let scope = wt.scope();

    // Preflight docs_only=true
    let pf = handle_impact(
        &ready_store,
        &scope,
        &ImpactParams {
            operation: ImpactOperation::Preflight,
            targets: None,
            base: Some("HEAD".into()),
            checkers: None,
            path: None,
            selector: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("docs_only preflight");
    assert!(pf.data.preflight.unwrap().docs_only);

    // Preflight with incomplete index -> Unevaluated
    let missing_store = MockIndexStore {
        state: IndexState::building(None),
        ..MockIndexStore::default()
    };
    let err = handle_impact(
        &missing_store,
        &scope,
        &ImpactParams {
            operation: ImpactOperation::Preflight,
            targets: Some(vec!["docs/guide.md".into()]),
            base: None,
            checkers: None,
            path: None,
            selector: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .unwrap_err();
    assert!(err.is_unevaluated());
    assert_eq!(err.aira_code(), codes::U_INTEL_INDEX_BUILDING);

    // Unknown checker -> E_ARGUMENT_INVALID
    let err = handle_impact(
        &ready_store,
        &scope,
        &ImpactParams {
            operation: ImpactOperation::DiffDiagnostics,
            targets: Some(vec!["docs/guide.md".into()]),
            base: None,
            checkers: Some(vec!["nonexistent_checker".into()]),
            path: None,
            selector: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .unwrap_err();
    assert_eq!(err.aira_code(), codes::E_ARGUMENT_INVALID);

    // Path traversal attempt in query_structured -> E_ARGUMENT_INVALID
    let err = handle_impact(
        &ready_store,
        &scope,
        &ImpactParams {
            operation: ImpactOperation::QueryStructured,
            targets: None,
            base: None,
            checkers: None,
            path: Some("../../etc/passwd".into()),
            selector: Some(".".into()),
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .unwrap_err();
    assert_eq!(err.aira_code(), codes::E_ARGUMENT_INVALID);
}

// ===========================================================================
// 6. AIRA Intel v2 tests (batch inspect, docs map, clippy/go vet checkers)
// ===========================================================================

#[test]
fn inspect_batch_multi_target_partial_missing_dedup_validation_and_budget() {
    let wt = TempGitWorktree::new("inspect-batch");
    wt.write_file("src/a.py", "def alpha():\n    return 1\n");
    wt.write_file("src/b.py", "def beta():\n    return 2\n");
    wt.commit_all("add a and b");

    let mut store = MockIndexStore::ready();
    store.add_symbol(make_sym(
        "src/a.py",
        "alpha",
        SymbolKind::Function,
        "python",
        1,
        2,
        false,
    ));
    store.add_symbol(make_sym(
        "src/b.py",
        "beta",
        SymbolKind::Function,
        "python",
        1,
        2,
        false,
    ));
    let scope = wt.scope();

    // 1. Batch with valid targets, duplicate target, and a missing target.
    //    `target` + `targets` are combined and deduped preserving order; missing target records
    //    `ok: false, code: E_NOT_FOUND` inside `batch[]` without failing the rest!
    let out = handle_inspect(
        &store,
        &scope,
        &InspectParams {
            target: "src/a.py".into(),
            targets: vec![
                "src/a.py".into(),
                "src/missing.py".into(),
                "src/b.py".into(),
            ],
            operation: InspectOperation::Target,
            names: None,
            kinds: None,
            path: None,
            include_slices: Some(false),
            include_commits: None,
            budget_tokens: Some(900),
            scope_dir: None,
        },
    )
    .expect("batch inspect succeeds with partial missing");
    assert!(!out.truncated);
    assert_eq!(out.data.batch.len(), 3);

    assert_eq!(out.data.batch[0].target, "src/a.py");
    assert!(out.data.batch[0].ok);
    assert!(out.data.batch[0].code.is_none());
    let res_a = out.data.batch[0].result.as_ref().expect("result a");
    assert_eq!(res_a.resolved_path.as_deref(), Some("src/a.py"));
    assert_eq!(res_a.symbols.len(), 1);
    assert_eq!(res_a.symbols[0].name, "alpha");

    assert_eq!(out.data.batch[1].target, "src/missing.py");
    assert!(!out.data.batch[1].ok);
    assert_eq!(out.data.batch[1].code.as_deref(), Some(codes::E_NOT_FOUND));
    assert!(out.data.batch[1].result.is_none());

    assert_eq!(out.data.batch[2].target, "src/b.py");
    assert!(out.data.batch[2].ok);
    let res_b = out.data.batch[2].result.as_ref().expect("result b");
    assert_eq!(res_b.resolved_path.as_deref(), Some("src/b.py"));
    assert_eq!(res_b.symbols[0].name, "beta");

    // 2. Exceeding MAX_INSPECT_BATCH -> E_ARGUMENT_INVALID
    let too_many: Vec<String> = (0..=MAX_INSPECT_BATCH)
        .map(|i| format!("src/f{i}.py"))
        .collect();
    let err = handle_inspect(
        &store,
        &scope,
        &InspectParams {
            target: String::new(),
            targets: too_many,
            operation: InspectOperation::Target,
            names: None,
            kinds: None,
            path: None,
            include_slices: None,
            include_commits: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .unwrap_err();
    assert_eq!(err.aira_code(), codes::E_ARGUMENT_INVALID);

    // 3. Both `target` and `targets` empty -> E_ARGUMENT_INVALID
    let err = handle_inspect(
        &store,
        &scope,
        &InspectParams {
            target: "   ".into(),
            targets: Vec::new(),
            operation: InspectOperation::Target,
            names: None,
            kinds: None,
            path: None,
            include_slices: None,
            include_commits: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .unwrap_err();
    assert_eq!(err.aira_code(), codes::E_ARGUMENT_INVALID);

    // 4. Incomplete index fails closed up front for batch mode too!
    let missing_store = MockIndexStore {
        state: IndexState::missing(),
        ..MockIndexStore::default()
    };
    let err = handle_inspect(
        &missing_store,
        &scope,
        &InspectParams {
            target: String::new(),
            targets: vec!["src/a.py".into(), "src/b.py".into()],
            operation: InspectOperation::Target,
            names: None,
            kinds: None,
            path: None,
            include_slices: None,
            include_commits: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .unwrap_err();
    assert!(err.is_unevaluated());
    assert_eq!(err.aira_code(), codes::U_INTEL_INDEX_MISSING);

    // 5. Tight budget on batch truncates fairly and surfaces `truncated: true`
    let tight = handle_inspect(
        &store,
        &scope,
        &InspectParams {
            target: String::new(),
            targets: vec!["src/a.py".into(), "src/b.py".into()],
            operation: InspectOperation::Target,
            names: None,
            kinds: None,
            path: None,
            include_slices: Some(true),
            include_commits: None,
            budget_tokens: Some(40),
            scope_dir: None,
        },
    )
    .expect("tight batch inspect");
    assert!(tight.truncated);
    assert_eq!(tight.data.batch.len(), 2);
    assert!(tight.data.batch[0].ok && tight.data.batch[1].ok);
}

#[test]
fn docs_map_aggregates_units_languages_docs_exclusions_gpu_and_budget() {
    let wt = TempGitWorktree::new("docs-map");
    wt.write_file(
        ".aira/config",
        r#"{
  "schema": 2,
  "intel": {
    "exclude_globs": ["ohw-corpus/**", "vendor/**", "tmp/**"],
    "unit_globs": [
      {"kind": "service", "glob": "services/*/**"},
      {"kind": "crate", "glob": "crates/*/**"}
    ],
    "docs": {
      "weights": [
        {"glob": "docs/MAP.md", "weight": 120},
        {"glob": "docs/architecture/**", "weight": 95},
        {"glob": "docs/retired/**", "weight": 5, "retired": true}
      ],
      "index_files": ["docs/README.md"]
    },
    "plugins": {
      "edges": ["python3", "scripts/edges.py"],
      "impact": ["python3", "scripts/impact.py"]
    },
    "checkers": {
      "ruff": ["ruff", "check", "--output-format=json"],
      "clippy": ["cargo", "clippy", "--message-format=json"]
    },
    "gpu": {
      "embed_url": "http://127.0.0.1:18422"
    }
  }
}"#,
    );
    wt.write_file("docs/README.md", "# Docs\n");
    wt.commit_all("config");

    let mut store = MockIndexStore::ready();
    store.map_stats = RepoMapStats {
        files_total: 42,
        symbols_total: 510,
        edges_total: 1200,
        doc_sections_total: 35,
        embeddings_total: 256,
        languages: vec![("python".into(), 20), ("rust".into(), 22)],
        file_symbol_counts: vec![
            ("services/auth/core.py".into(), 45),
            ("services/auth/routes.py".into(), 30),
            ("services/billing/pay.py".into(), 25),
            ("crates/intel-tools/src/docs.rs".into(), 120),
            ("crates/intel-proto/src/tools.rs".into(), 60),
        ],
        doc_section_counts: vec![
            ("docs/MAP.md".into(), 6),
            ("docs/architecture/design.md".into(), 12),
            ("docs/notes.md".into(), 20),
            ("docs/retired/old.md".into(), 30),
        ],
    };
    let scope = wt.scope();

    // 1. Complete index returns compact structured RepoMapResult.
    let out = handle_docs(
        &store,
        &scope,
        &DocsParams {
            operation: DocsOperation::Map,
            path: None,
            section: None,
            ids: None,
            query: None,
            budget_tokens: Some(400),
            scope_dir: None,
        },
    )
    .expect("docs map");
    assert!(!out.truncated);
    assert_eq!(out.data.operation, DocsOperation::Map);
    let map = out.data.repo_map.expect("repo_map populated");
    assert_eq!(map.files_total, 42);
    assert_eq!(map.symbols_total, 510);
    assert_eq!(map.edges_total, 1200);
    assert_eq!(map.doc_sections_total, 35);

    // Units sorted by symbols descending: crates/intel-tools (120) > services/auth (75) > crates/intel-proto (60) > services/billing (25).
    assert_eq!(map.units.len(), 4);
    assert_eq!(map.units[0].kind, "crate");
    assert_eq!(map.units[0].prefix, "crates/intel-tools");
    assert_eq!(map.units[0].files, 1);
    assert_eq!(map.units[0].symbols, 120);
    assert_eq!(map.units[1].kind, "service");
    assert_eq!(map.units[1].prefix, "services/auth");
    assert_eq!(map.units[1].files, 2);
    assert_eq!(map.units[1].symbols, 75);

    // Languages sorted by file count descending.
    assert_eq!(map.languages[0].language, "rust");
    assert_eq!(map.languages[0].files, 22);
    assert_eq!(map.languages[1].language, "python");

    // Top docs includes only `weight >= 80` non-retired docs (MAP.md weight 120, design.md weight 95).
    assert_eq!(map.top_docs.len(), 2);
    assert_eq!(map.top_docs[0].path, "docs/MAP.md");
    assert_eq!(map.top_docs[0].weight, 120);
    assert_eq!(map.top_docs[1].path, "docs/architecture/design.md");

    assert_eq!(map.index_files, vec!["docs/README.md"]);
    assert_eq!(map.plugins, vec!["edges", "impact"]);
    assert_eq!(map.checkers, vec!["clippy", "ruff"]);

    assert_eq!(map.exclusions.total_globs, 4);
    assert!(map
        .exclusions
        .notable
        .contains(&"ohw-corpus/**".to_string()));
    assert!(map
        .exclusions
        .notable
        .contains(&"docs/retired/**".to_string()));
    assert!(map.exclusions.notable.contains(&"vendor/**".to_string()));

    assert!(!map.gpu.llm_configured);
    assert!(map.gpu.embed_configured);
    assert_eq!(map.gpu.embeddings_count, 256);

    // 2. Tight budget trims lists and marks `truncated: true`.
    let tight = handle_docs(
        &store,
        &scope,
        &DocsParams {
            operation: DocsOperation::Map,
            path: None,
            section: None,
            ids: None,
            query: None,
            budget_tokens: Some(35),
            scope_dir: None,
        },
    )
    .expect("tight docs map");
    assert!(tight.truncated);

    // 3. Incomplete index fails closed with `Unevaluated`.
    let missing_store = MockIndexStore {
        state: IndexState::missing(),
        ..MockIndexStore::default()
    };
    let err = handle_docs(
        &missing_store,
        &scope,
        &DocsParams {
            operation: DocsOperation::Map,
            path: None,
            section: None,
            ids: None,
            query: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .unwrap_err();
    assert!(err.is_unevaluated());
    assert_eq!(err.aira_code(), codes::U_INTEL_INDEX_MISSING);
}

#[test]
fn impact_diff_diagnostics_clippy_ndjson_and_govet_json_merge_base_diff() {
    let wt = TempGitWorktree::new("impact-rust-go");
    // Mock `cargo clippy --message-format=json` NDJSON checker
    wt.write_file(
        "scripts/mock_clippy.py",
        r#"import json, sys, pathlib
print(json.dumps({"reason": "compiler-artifact", "package_id": "demo#0.1.0"}))
found = False
for f in sys.argv[1:]:
    p = pathlib.Path(f)
    if not p.exists():
        continue
    for idx, line in enumerate(p.read_text().splitlines(), 1):
        if "CLIPPY_OLD" in line:
            found = True
            print(json.dumps({
                "reason": "compiler-message",
                "message": {
                    "level": "warning",
                    "code": {"code": "clippy::needless_return", "explanation": None},
                    "message": "unneeded `return` statement",
                    "spans": [{"file_name": f, "line_start": idx, "column_start": 5, "is_primary": True}]
                }
            }))
        if "CLIPPY_NEW" in line:
            found = True
            print(json.dumps({
                "reason": "compiler-message",
                "message": {
                    "level": "warning",
                    "code": {"code": "clippy::redundant_clone", "explanation": None},
                    "message": "redundant clone",
                    "spans": [{"file_name": f, "line_start": idx, "column_start": 9, "is_primary": True}]
                }
            }))
# Also emit a warning on an untouched file to verify diff_diagnostics scopes to changed targets!
print(json.dumps({
    "reason": "compiler-message",
    "message": {
        "level": "warning",
        "code": {"code": "dead_code", "explanation": None},
        "message": "unused helper in untouched file",
        "spans": [{"file_name": "crates/app/src/untouched.rs", "line_start": 1, "column_start": 1, "is_primary": True}]
    }
}))
print(json.dumps({"reason": "build-finished", "success": True}))
sys.exit(0)
"#,
    );
    // Mock `go vet -json` checker emitting to STDERR (matching real `go vet -json`!)
    wt.write_file(
        "scripts/mock_govet.py",
        r##"import json, sys, pathlib
findings = {}
for f in sys.argv[1:]:
    p = pathlib.Path(f)
    if not p.exists():
        continue
    for idx, line in enumerate(p.read_text().splitlines(), 1):
        if "GOVET_FIXED" in line:
            findings.setdefault("printf", []).append({"posn": f"{f}:{idx}:2", "message": "old printf mismatch"})
        if "GOVET_NEW" in line:
            findings.setdefault("unreachable", []).append({"posn": f"{f}:{idx}:4", "message": "unreachable code"})
sys.stderr.write("# demo/internal/svc\n")
if findings:
    sys.stderr.write(json.dumps({"demo/internal/svc": findings}) + "\n")
    sys.exit(1)
else:
    sys.stderr.write("{}\n")
    sys.exit(0)
"##,
    );
    wt.write_file(
        ".aira/config",
        r#"{
  "schema": 1,
  "intel": {
    "checkers": {
      "clippy": ["python3", "scripts/mock_clippy.py"],
      "govet": ["python3", "scripts/mock_govet.py"]
    }
  }
}"#,
    );
    wt.write_file(
        "crates/app/src/lib.rs",
        "pub fn f() -> i32 {\n    return 1; // CLIPPY_OLD\n}\n",
    );
    wt.write_file("crates/app/src/untouched.rs", "fn unused() {}\n");
    wt.write_file(
        "internal/svc/svc.go",
        "package svc\nfunc Run() { // GOVET_FIXED\n}\n",
    );
    wt.write_file("README.md", "# Demo\n");
    wt.commit_all("base");

    wt.git(&["checkout", "-b", "feat/rust-go-checkers"]);

    let engine = ToolsEngine::default();
    let store = MockIndexStore::ready();
    let params = ImpactParams {
        operation: ImpactOperation::DiffDiagnostics,
        targets: None,
        base: Some("main".into()),
        checkers: None,
        path: None,
        selector: None,
        budget_tokens: Some(1500),
        scope_dir: None,
    };

    // 1. Only README.md changed -> both `clippy` and `govet` are skipped!
    wt.write_file("README.md", "# Demo updated\n");
    let docs_only = engine
        .impact_outcome(&store, &wt.scope(), &params)
        .expect("docs-only diff_diagnostics");
    let d0 = docs_only.data.diagnostics.unwrap();
    assert!(d0.checkers_run.is_empty());
    assert!(d0.new_findings.is_empty());

    // 2. Edit both .rs (shift CLIPPY_OLD, add CLIPPY_NEW) and .go (fix GOVET_FIXED, add GOVET_NEW)
    wt.write_file(
        "crates/app/src/lib.rs",
        "// header comment\npub fn f() -> i32 {\n    return 1; // CLIPPY_OLD\n    let _x = String::new().clone(); // CLIPPY_NEW\n}\n",
    );
    wt.write_file(
        "internal/svc/svc.go",
        "package svc\nfunc Run() {\n    return\n    _ = 1 // GOVET_NEW\n}\n",
    );

    let out = engine
        .impact_outcome(&store, &wt.scope(), &params)
        .expect("rust+go diff_diagnostics");
    let diag = out.data.diagnostics.unwrap();
    assert_eq!(diag.checkers_run, vec!["clippy", "govet"]);
    assert_eq!(diag.unchanged_count, 1, "shifted CLIPPY_OLD unchanged");
    assert_eq!(diag.fixed_count, 1, "removed GOVET_FIXED counted as fixed");
    assert_eq!(
        diag.new_findings.len(),
        2,
        "only CLIPPY_NEW and GOVET_NEW reported (untouched.rs filtered out)"
    );

    let clippy_f = diag
        .new_findings
        .iter()
        .find(|f| f.checker == "clippy")
        .expect("clippy finding");
    assert_eq!(clippy_f.file, "crates/app/src/lib.rs");
    assert_eq!(clippy_f.line, 4);
    assert_eq!(clippy_f.column, Some(9));
    assert_eq!(clippy_f.rule.as_deref(), Some("clippy::redundant_clone"));

    let govet_f = diag
        .new_findings
        .iter()
        .find(|f| f.checker == "govet")
        .expect("govet finding");
    assert_eq!(govet_f.file, "internal/svc/svc.go");
    assert_eq!(govet_f.line, 4);
    assert_eq!(govet_f.column, Some(4));
    assert_eq!(govet_f.rule.as_deref(), Some("unreachable"));

    // Merge-base blob cache populated for both files!
    assert_eq!(engine.checker_cache().len(), 2);
}

// ===========================================================================
// 7. AIRA Intel v3 Hardening Tests (Checker Honesty, Preflight Target
//    Resolution, CallerGroups Name-Match Notes, Confine Wrapping & Security)
// ===========================================================================

#[test]
fn v3_diff_diagnostics_checker_outcomes_and_tri_state_honesty() {
    use intel_proto::{CheckerStatus, ResponseStatus};

    let wt = TempGitWorktree::new("v3-checker-honesty");
    wt.write_file("src/app.py", "x = 1\n");
    wt.commit_all("base");
    wt.git(&["checkout", "-b", "feat/honesty"]);
    wt.write_file("src/app.py", "x = 2  # NEW_LINT\n");

    let engine = ToolsEngine::default();
    let store = MockIndexStore::ready();
    let params = ImpactParams {
        operation: ImpactOperation::DiffDiagnostics,
        targets: None,
        base: Some("main".into()),
        checkers: None,
        path: None,
        selector: None,
        budget_tokens: Some(1500),
        scope_dir: None,
    };

    // 1. 0 checkers configured -> MUST return Unevaluated (never fake ok!)
    wt.write_file(
        ".aira/config",
        r#"{"schema": 1, "intel": {"checkers": {}}}"#,
    );
    let err_no_chk = engine
        .impact_outcome(&store, &wt.scope(), &params)
        .unwrap_err();
    assert!(err_no_chk.is_unevaluated());
    assert_eq!(err_no_chk.aira_code(), codes::U_INTEL_UNEVALUATED);

    // 2. All matching checkers fail -> MUST return Unevaluated (never fake ok with empty findings!)
    wt.write_file(
        "scripts/broken_chk.py",
        "import sys\nsys.stderr.write('ImportError: missing linter')\nsys.exit(2)\n",
    );
    wt.write_file(
        ".aira/config",
        r#"{"schema": 1, "intel": {"checkers": {"pyright": ["python3", "scripts/broken_chk.py"]}}}"#,
    );
    let err_all_fail = engine
        .impact_outcome(&store, &wt.scope(), &params)
        .unwrap_err();
    assert!(err_all_fail.is_unevaluated());
    assert_eq!(err_all_fail.aira_code(), codes::U_INTEL_UNEVALUATED);

    // 3. Partial run: `ruff` runs cleanly, `pyright` fails, `clippy` skipped (no .rs changed)
    //    -> returns `PartialFactsOnly`, `checkers_run == ["ruff"]`, and structured `checkers`!
    wt.write_file(
        "scripts/good_ruff.py",
        r#"import json, sys
out = []
for f in sys.argv[1:]:
    if f.endswith(".py"):
        out.append({"filename": f, "code": "F401", "message": "unused x", "location": {"row": 1, "column": 1}})
print(json.dumps(out))
sys.exit(0)
"#,
    );
    wt.write_file(
        ".aira/config",
        r#"{
  "schema": 1,
  "intel": {
    "checkers": {
      "clippy": ["cargo", "clippy", "--message-format=json"],
      "pyright": ["python3", "scripts/broken_chk.py"],
      "ruff": ["python3", "scripts/good_ruff.py"]
    }
  }
}"#,
    );
    let partial = engine
        .impact_outcome(&store, &wt.scope(), &params)
        .expect("partial checker outcome");
    assert_eq!(partial.status, ResponseStatus::PartialFactsOnly);
    assert_eq!(partial.code, Some(codes::W_INTEL_PARTIAL_FACTS));
    let diag = partial.data.diagnostics.expect("diagnostics report");
    assert_eq!(
        diag.checkers_run,
        vec!["ruff"],
        "checkers_run must ONLY list checkers that actually ran cleanly"
    );
    assert_eq!(diag.checkers.len(), 3);
    assert!(diag
        .checkers
        .iter()
        .any(|c| c.name == "clippy" && c.outcome == CheckerStatus::Skipped));
    assert!(diag.checkers.iter().any(|c| c.name == "pyright"
        && c.outcome == CheckerStatus::Failed
        && c.detail
            .as_deref()
            .is_some_and(|d| d.contains("ImportError"))));
    assert!(diag
        .checkers
        .iter()
        .any(|c| c.name == "ruff" && c.outcome == CheckerStatus::Ran));
}

#[test]
fn v3_preflight_target_resolution_unresolved_targets_and_e_not_found() {
    let wt = TempGitWorktree::new("v3-preflight");
    wt.write_file(
        "services/auth/core.py",
        "def verify_token(tok):\n    return True\n",
    );
    wt.write_file(
        "services/api/routes.py",
        "def handle():\n    return verify_token('x')\n",
    );
    wt.commit_all("base");

    let mut store = MockIndexStore::ready();
    let sym = make_sym(
        "services/auth/core.py",
        "verify_token",
        SymbolKind::Function,
        "python",
        1,
        2,
        false,
    );
    store.add_symbol(sym.clone());
    store.add_edge(EdgeRecord {
        src: "services/api/routes.py::handle".into(),
        dst: sym.id.clone(),
        kind: edge_kind::CALLS.into(),
        file: "services/api/routes.py".into(),
        line: 2,
        confidence: EdgeConfidence::Ast,
        meta: None,
    });

    // 1. Zero targets resolve -> E_NOT_FOUND!
    let err = handle_impact(
        &store,
        &wt.scope(),
        &ImpactParams {
            operation: ImpactOperation::Preflight,
            targets: Some(vec![
                "services/missing/nope.py".into(),
                "CompletelyUnknownSymbol".into(),
            ]),
            base: None,
            checkers: None,
            path: None,
            selector: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .unwrap_err();
    assert_eq!(err.aira_code(), codes::E_NOT_FOUND);

    // 2. Symbol target + unresolved target -> resolves symbol blast radius AND populates `unresolved_targets`!
    let out = handle_impact(
        &store,
        &wt.scope(),
        &ImpactParams {
            operation: ImpactOperation::Preflight,
            targets: Some(vec!["verify_token".into(), "GhostSymbol".into()]),
            base: None,
            checkers: None,
            path: None,
            selector: None,
            budget_tokens: Some(1200),
            scope_dir: None,
        },
    )
    .expect("partial preflight");
    let pf = out.data.preflight.expect("preflight");
    assert_eq!(pf.changed_paths, vec!["services/auth/core.py"]);
    assert_eq!(pf.unresolved_targets, vec!["GhostSymbol"]);
    assert!(pf
        .blast_radius
        .iter()
        .any(|n| n.file == "services/api/routes.py"));
    assert!(pf.warnings.iter().any(|w| w.contains("GhostSymbol")));
}

#[test]
fn v3_inspect_caller_groups_populates_unresolved_name_matches_and_note() {
    let wt = TempGitWorktree::new("v3-caller-note");
    wt.write_file("internal/a/svc.go", "package a\nfunc Charge() {}\n");
    wt.write_file("internal/b/other.go", "package b\nfunc Charge() {}\n");
    wt.write_file("cmd/main.go", "package main\nfunc main() { s.Charge() }\n");
    wt.commit_all("go methods");

    let mut store = MockIndexStore::ready();
    let target_sym = make_sym(
        "internal/a/svc.go",
        "Charge",
        SymbolKind::Method,
        "go",
        2,
        2,
        false,
    );
    let homonym_sym = make_sym(
        "internal/b/other.go",
        "Charge",
        SymbolKind::Method,
        "go",
        2,
        2,
        false,
    );
    store.add_symbol(target_sym.clone());
    store.add_symbol(homonym_sym);

    // Unresolved receiver call (`s.Charge`) matched by trailing segment (`EdgeConfidence::Name`)
    store.add_edge(EdgeRecord {
        src: "cmd/main.go::main".into(),
        dst: target_sym.id.clone(),
        kind: edge_kind::CALLS.into(),
        file: "cmd/main.go".into(),
        line: 2,
        confidence: EdgeConfidence::Name,
        meta: None,
    });

    let out = handle_inspect(
        &store,
        &wt.scope(),
        &InspectParams {
            target: "internal/a/svc.go".into(),
            targets: Vec::new(),
            operation: InspectOperation::Target,
            names: None,
            kinds: None,
            path: None,
            include_slices: Some(false),
            include_commits: None,
            budget_tokens: Some(1000),
            scope_dir: None,
        },
    )
    .expect("inspect go method callers");

    assert_eq!(out.data.callers.cross_tree.len(), 1);
    assert_eq!(out.data.callers.unresolved_name_matches, 1);
    assert_eq!(out.data.callers.same_name_definitions, 2);
    let note = out
        .data
        .callers
        .caller_note
        .as_deref()
        .expect("caller_note must be populated for name-only matches");
    assert!(
        note.contains("1 of 1")
            && note.contains("confidence: \"name\"")
            && note.contains("2 definitions"),
        "unexpected caller_note: {note}"
    );
}

#[test]
fn v3_confine_checker_wrapping_and_stderr_trailer_stripping() {
    use intel_tools::{
        find_executable_in_path, should_confine_checker, strip_confine_stderr_lines,
        wrap_checker_argv_with_confine,
    };
    use std::os::unix::fs::PermissionsExt;

    let wt = TempGitWorktree::new("v3-confine-wrap");
    let mock_aira = wt.path().join("bin").join("aira");
    wt.write_file("bin/aira", "#!/bin/sh\nexit 0\n");
    let mut perms = std::fs::metadata(&mock_aira).unwrap().permissions();
    perms.set_mode(0o755);
    std::fs::set_permissions(&mock_aira, perms).unwrap();

    let found = find_executable_in_path("aira", Some(wt.path().join("bin").as_os_str()));
    assert_eq!(found.as_deref(), Some(mock_aira.as_path()));

    // 1. Eligible daemon environment (`AIRA_INTEL_NO_CONFINE` unset, `AIRA_CONFINE_SCOPE_ID` unset)
    let raw_argv = vec![
        "pyright".to_string(),
        "--outputjson".to_string(),
        "src/a.py".to_string(),
    ];
    let wrapped = wrap_checker_argv_with_confine("pyright", &raw_argv, Some(&mock_aira), 15_000);
    assert_eq!(wrapped[0], mock_aira.to_string_lossy());
    assert_eq!(wrapped[1], "confine");
    assert_eq!(wrapped[2], "--name");
    assert!(wrapped[3].starts_with("intel-chk-pyright-"));
    assert_eq!(wrapped[4], "--memory-reserve");
    assert_eq!(wrapped[5], "1024M");
    assert_eq!(wrapped[6], "--timeout");
    assert_eq!(wrapped[7], "15000ms");
    assert_eq!(wrapped[8], "--");
    assert_eq!(&wrapped[9..], &raw_argv[..]);

    // 2. Fallback when `AIRA_INTEL_NO_CONFINE=1`, nested inside `AIRA_CONFINE_SCOPE_ID`, or `aira` absent
    assert!(!should_confine_checker(Some("1"), None));
    assert!(!should_confine_checker(
        None,
        Some("CONFINE-outer-1-abc@s1")
    ));
    assert!(should_confine_checker(Some("0"), None));
    let unwrapped = wrap_checker_argv_with_confine("pyright", &raw_argv, None, 15_000);
    assert_eq!(unwrapped, raw_argv);

    // 3. `confine:` trailer lines stripped cleanly before parsing `go vet` stderr
    let govet_stderr = "# aira/internal/app\n./internal/app/a.go:12:4: unreachable code\nconfine: mode=real slice=aira.slice peak-rss=48M cpu=0.1s+0.02s\n";
    let cleaned = strip_confine_stderr_lines(govet_stderr);
    let parsed = intel_tools::parse_checker_json("govet", &cleaned, Path::new("/repo"))
        .expect("go vet parses cleanly after stripping confine trailer");
    assert_eq!(parsed.len(), 1);
    assert_eq!(parsed[0].line, 12);
}

#[test]
fn v3_security_worktree_path_guard_env_deny_and_expanded_redaction() {
    use intel_proto::redact_secrets;
    use intel_tools::resolve_worktree_path;
    use std::os::unix::fs::symlink;

    let wt = TempGitWorktree::new("v3-sec-tools");
    let outside = TempGitWorktree::new("v3-sec-outside");
    outside.write_file("secret.py", "OUTSIDE_SECRET = 1\n");

    wt.write_file(
        ".env",
        "AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY\n",
    );
    wt.write_file(".env.local", "TOKEN=abc\n");
    wt.write_file("tls/cert.pem", "CERT\n");
    wt.write_file("tls/private.key", "KEY\n");
    wt.write_file("ssh/id_rsa", "RSA\n");
    wt.write_file("ssh/id_ed25519.pub", "ED25519\n");
    wt.write_file("src/ok.py", "def ok():\n    return 1\n");
    symlink(
        outside.path().join("secret.py"),
        wt.path().join("src/escape_link.py"),
    )
    .expect("create escaping symlink");
    symlink(wt.path().join(".env"), wt.path().join("src/env_link.txt"))
        .expect("create symlink to .env");

    let mut store = MockIndexStore::ready();
    store.add_symbol(make_sym(
        "src/ok.py",
        "ok",
        SymbolKind::Function,
        "python",
        1,
        2,
        false,
    ));

    // 1. Every escape / secret-file path must fail closed with `E_ARGUMENT_INVALID`!
    for bad in [
        "../v3-sec-outside/secret.py",
        "/etc/passwd",
        "src/escape_link.py",
        "src/env_link.txt",
        ".env",
        ".env.local",
        "tls/cert.pem",
        "tls/private.key",
        "ssh/id_rsa",
        "ssh/id_ed25519.pub",
    ] {
        let err = resolve_worktree_path(wt.path(), bad).unwrap_err();
        assert_eq!(
            err.aira_code(),
            codes::E_ARGUMENT_INVALID,
            "resolve_worktree_path must reject {bad:?}, got {err:?}"
        );

        let insp_err = handle_inspect(
            &store,
            &wt.scope(),
            &InspectParams {
                target: bad.to_string(),
                targets: Vec::new(),
                operation: InspectOperation::Outline,
                names: None,
                kinds: None,
                path: None,
                include_slices: Some(true),
                include_commits: None,
                budget_tokens: None,
                scope_dir: None,
            },
        )
        .unwrap_err();
        assert_eq!(
            insp_err.aira_code(),
            codes::E_ARGUMENT_INVALID,
            "handle_inspect must reject {bad:?}, got {insp_err:?}"
        );
    }

    // 2. Valid in-worktree path still resolves cleanly
    assert!(resolve_worktree_path(wt.path(), "src/ok.py").is_ok());

    // 3. Expanded secret redaction catches AWS_SECRET_ACCESS_KEY, AKIA, ghp_, github_pat_, sk-, Bearer, and truncated PEM
    let fake_akia = ["AKIA", "1234567890ABCDEF"].join("");
    let fake_ghp = ["ghp", "1234567890abcdefghij"].join("_");
    let fake_ghpat = ["github", "pat", "11ABCDEFG0123456789abcdef"].join("_");
    let fake_oa = ["sk", "live", "1234567890abcdefghij"].join("-");
    let raw_secrets = format!(
        "\
AWS_SECRET_ACCESS_KEY = 'wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY'
id = {fake_akia}
gh1 = {fake_ghp}
gh2 = {fake_ghpat}
oa = {fake_oa}
auth = Bearer shortTok98765
-----BEGIN EC PRIVATE KEY-----
MHcCAQEEIN8x2a3b4c5d6e7f8g9h0i1j2k3l4m5n
"
    );
    let res = redact_secrets(&raw_secrets);
    assert!(res.redacted);
    for forbidden in [
        "wJalrXUtnFEMI",
        fake_akia.as_str(),
        fake_ghp.as_str(),
        fake_ghpat.as_str(),
        fake_oa.as_str(),
        "shortTok98765",
        "BEGIN EC PRIVATE KEY",
        "MHcCAQEEIN8x2a3b",
    ] {
        assert!(
            !res.text.contains(forbidden),
            "secret {forbidden:?} leaked in redact_secrets: {}",
            res.text
        );
    }

    // 4. Regression for #226 P1-1: code identifiers, type annotations, prose Bearer, and post-PEM lines preserved!
    for safe_code in [
        "let mut budget = TokenBudget::from_optional(params.budget_tokens, DEFAULT);",
        "pub budget_tokens: Option<u32>,\npub max_output_tokens: Option<u32>,\npub client_secret: SecretString,",
        "secret = config.LoadSecret()",
        "// bearer authentication and Bearer credentials",
        "const DEFAULT_BUDGET_TOKENS: u32 = 12000000;",
    ] {
        let r = intel_proto::redact_as(safe_code, intel_proto::TextKind::Source);
        assert!(
            !r.redacted && r.text == safe_code,
            "false-positive redaction corrupted safe code {safe_code:?} -> {:?}",
            r.text
        );
    }
    let pem_then_log = "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA0Z3VS5JJcds3xfn/ygWyF8PbnGy0AHB7MhgHcTz6sE2I2yPB\n2026-12-25 03:00:00 ERROR server failed";
    let pem_red = redact_secrets(pem_then_log);
    assert!(
        pem_red.redacted
            && !pem_red.text.contains("MIIEpAIBAAKCAQEA")
            && pem_red
                .text
                .contains("2026-12-25 03:00:00 ERROR server failed"),
        "truncated PEM redaction swallowed log line: {:?}",
        pem_red.text
    );
}

#[test]
fn v3_review_regressions_ledger_escape_norm_path_homonyms_and_dir_targets() {
    let wt = TempGitWorktree::new("v3-rev-reg");
    wt.write_file(
        ".aira/config",
        r#"{
  "schema": 2,
  "store": {
    "format": "entry-v1",
    "dir": ".aira/entries",
    "classes": [{"name": "tickets", "prefixes": ["VR"], "statuses": ["open"]}]
  },
  "intel": {
    "checkers": {
      "ok_chk": ["sh", "-c", "printf '[]'"]
    }
  }
}"#,
    );
    wt.write_file("README.md", "# Root Doc\n\n## Intro\nHello\n");
    wt.write_file(
        ".env",
        "AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY\n",
    );
    wt.write_file(
        ".aira/entries/VR-100.md",
        "title: Safe entry\nstatus: open\napi_key: \"secret_api_key_value_12345\"\n\nBody text.\n",
    );
    wt.write_file(
        "internal/a/svc.go",
        "package a\nfunc Foo() {}\nfunc Bar() {}\nfunc Charge() {}\n",
    );
    wt.write_file("configs/app.toml", "port = 8080\n");
    wt.write_file("src/parse.rs", "pub fn unparse() {}\n");
    wt.commit_all("init");

    let mut store = MockIndexStore::ready();
    let foo_sym = make_sym(
        "internal/a/svc.go",
        "Foo",
        SymbolKind::Function,
        "go",
        2,
        2,
        false,
    );
    let bar_sym = make_sym(
        "internal/a/svc.go",
        "Bar",
        SymbolKind::Function,
        "go",
        3,
        3,
        false,
    );
    let charge_sym = make_sym(
        "internal/a/svc.go",
        "Charge",
        SymbolKind::Function,
        "go",
        4,
        4,
        false,
    );
    let unparse_sym = make_sym(
        "src/parse.rs",
        "unparse",
        SymbolKind::Function,
        "rust",
        1,
        1,
        false,
    );
    store.add_symbol(foo_sym);
    store.add_symbol(bar_sym);
    store.add_symbol(charge_sym.clone());
    store.add_symbol(unparse_sym);
    store.add_edge(EdgeRecord {
        src: "cmd/main.go::main".into(),
        dst: charge_sym.id.clone(),
        kind: edge_kind::CALLS.into(),
        file: "cmd/main.go".into(),
        line: 10,
        confidence: EdgeConfidence::Name,
        meta: None,
    });

    // 1. P1-2a: `docs --op ledger` must reject `/etc/passwd` and `../../.env` with E_ARGUMENT_INVALID,
    //    and redact frontmatter `fields` when reading a valid ledger entry from disk!
    for bad_id in ["/etc/passwd", "../../.env", "../.env", "sub/VR-100"] {
        let err = handle_docs(
            &store,
            &wt.scope(),
            &DocsParams {
                operation: DocsOperation::Ledger,
                path: None,
                section: None,
                ids: Some(vec![bad_id.into()]),
                query: None,
                budget_tokens: None,
                scope_dir: None,
            },
        )
        .unwrap_err();
        assert_eq!(
            err.aira_code(),
            codes::E_ARGUMENT_INVALID,
            "ledger must reject {bad_id:?}, got {err:?}"
        );
    }
    let ledger_ok = handle_docs(
        &store,
        &wt.scope(),
        &DocsParams {
            operation: DocsOperation::Ledger,
            path: None,
            section: None,
            ids: Some(vec!["VR-100".into()]),
            query: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("valid ledger entry from disk");
    let ledger_json = serde_json::to_string(&ledger_ok.data).unwrap();
    assert!(
        !ledger_json.contains("secret_api_key_value_12345"),
        "frontmatter fields must be redacted: {ledger_json}"
    );

    // 2. P1-2b: Outside-worktree absolute paths `/README.md` and `/etc/passwd` in `docs` (`toc`, `section`,
    //    `index_hint`) and `.env` / `../outside.py` in `diff_diagnostics` must return E_ARGUMENT_INVALID!
    for op in [
        DocsOperation::Toc,
        DocsOperation::Section,
        DocsOperation::IndexHint,
    ] {
        for bad_path in ["/README.md", "/etc/passwd", ".env", "../outside.md"] {
            let err = handle_docs(
                &store,
                &wt.scope(),
                &DocsParams {
                    operation: op,
                    path: Some(bad_path.into()),
                    section: Some("Intro".into()),
                    ids: None,
                    query: None,
                    budget_tokens: None,
                    scope_dir: None,
                },
            )
            .unwrap_err();
            assert_eq!(
                err.aira_code(),
                codes::E_ARGUMENT_INVALID,
                "docs {op:?} must reject {bad_path:?}, got {err:?}"
            );
        }
    }
    for bad_target in [".env", "../outside.py", "/etc/passwd"] {
        let err = handle_impact(
            &store,
            &wt.scope(),
            &ImpactParams {
                operation: ImpactOperation::DiffDiagnostics,
                targets: Some(vec![bad_target.into()]),
                base: None,
                checkers: None,
                path: None,
                selector: None,
                budget_tokens: None,
                scope_dir: None,
            },
        )
        .unwrap_err();
        assert_eq!(
            err.aira_code(),
            codes::E_ARGUMENT_INVALID,
            "diff_diagnostics must reject explicit {bad_target:?}, got {err:?}"
        );
    }

    // Mid-path `..` inside worktree (`internal/a/../a/svc.go`) collapses cleanly and resolves symbols!
    let mid_insp = handle_inspect(
        &store,
        &wt.scope(),
        &InspectParams {
            target: "internal/a/../a/svc.go".into(),
            targets: Vec::new(),
            operation: InspectOperation::Target,
            names: None,
            kinds: None,
            path: None,
            include_slices: Some(false),
            include_commits: None,
            budget_tokens: Some(1000),
            scope_dir: None,
        },
    )
    .expect("mid-path .. inside worktree");
    assert_eq!(mid_insp.data.symbols.len(), 3);

    // 3. P1-3: File with 3 distinct functions (`Foo`, `Bar`, `Charge`) where only `Charge` has 1
    //    `EdgeConfidence::Name` caller and 1 repo-wide definition must set `same_name_definitions = 0`!
    assert_eq!(mid_insp.data.callers.unresolved_name_matches, 1);
    assert_eq!(
        mid_insp.data.callers.same_name_definitions, 0,
        "distinct functions in the same file must not be counted as homonyms"
    );
    assert!(
        !mid_insp
            .data
            .callers
            .caller_note
            .as_deref()
            .unwrap_or("")
            .contains("definitions share bare name"),
        "unexpected homonym note: {:?}",
        mid_insp.data.callers.caller_note
    );

    // 4. P2-5: Directory target `configs` (a real git tree object `HEAD:configs` with 0 symbols)
    //    must NOT falsely resolve as a file via `git_blob_sha`, nor `internal` as the files
    //    whose path has that word, and `src/parse.rs::parse`
    //    must not suffix-match `unparse`!
    for non_matching in ["configs", "internal", "src/parse.rs::parse"] {
        let err = handle_impact(
            &store,
            &wt.scope(),
            &ImpactParams {
                operation: ImpactOperation::Preflight,
                targets: Some(vec![non_matching.into()]),
                base: Some("HEAD".into()),
                checkers: None,
                path: None,
                selector: None,
                budget_tokens: None,
                scope_dir: None,
            },
        )
        .unwrap_err();
        assert_eq!(
            err.aira_code(),
            codes::E_NOT_FOUND,
            "preflight must not falsely resolve {non_matching:?}, got {err:?}"
        );
    }
    // 5. P2-6: Indented `  confine:` snippet preserved while column-0 `confine: ` trailer stripped!
    let mixed_stderr =
        "  confine: helper label in compiler snippet\nconfine: slice=aira.slice peak-rss=10M\n";
    let stripped = intel_tools::strip_confine_stderr_lines(mixed_stderr);
    assert!(stripped.contains("  confine: helper label"));
    assert!(!stripped.contains("slice=aira.slice"));
}

// ===========================================================================
// 8. AIRA Intel v3.1 Hardening & Compactness Regressions
// ===========================================================================

#[test]
fn v31_preflight_confidence_sorting_name_label_cap_and_go_test_pkg_collapse() {
    let wt = TempGitWorktree::new("v31-preflight-conf");
    wt.write_file("internal/codes/codes.go", "package codes\nfunc New() {}\n");
    wt.commit_all("base");

    let mut store = MockIndexStore::ready();
    let target_sym = make_sym(
        "internal/codes/codes.go",
        "New",
        SymbolKind::Function,
        "go",
        2,
        2,
        false,
    );
    store.add_symbol(target_sym.clone());

    // 15 alphabetically-early `EdgeConfidence::Name` coincidences (`cmd/a00.go`..`cmd/a14.go`)
    for i in 0..15 {
        let f = format!("cmd/a{i:02}.go");
        let src = format!("{f}::noise_{i}");
        store.add_edge(EdgeRecord {
            src: src.clone(),
            dst: target_sym.id.clone(),
            kind: edge_kind::CALLS.into(),
            file: f,
            line: 10,
            confidence: EdgeConfidence::Name,
            meta: None,
        });
        // Add a hop-2 caller off the Name coincidence — MUST NOT be transitively expanded!
        store.add_edge(EdgeRecord {
            src: format!("cmd/hop2_{i:02}.go::should_never_expand"),
            dst: src,
            kind: edge_kind::CALLS.into(),
            file: format!("cmd/hop2_{i:02}.go"),
            line: 20,
            confidence: EdgeConfidence::Ast,
            meta: None,
        });
    }

    // 2 alphabetically-late resolved `EdgeConfidence::Ast` callers (`services/z_real.go`)
    store.add_edge(EdgeRecord {
        src: "services/z_real_1.go::Build".into(),
        dst: target_sym.id.clone(),
        kind: edge_kind::CALLS.into(),
        file: "services/z_real_1.go".into(),
        line: 42,
        confidence: EdgeConfidence::Ast,
        meta: None,
    });
    store.add_edge(EdgeRecord {
        src: "services/z_real_2.go::Serve".into(),
        dst: target_sym.id.clone(),
        kind: edge_kind::CALLS.into(),
        file: "services/z_real_2.go".into(),
        line: 55,
        confidence: EdgeConfidence::Plugin,
        meta: None,
    });

    // 12 `cmd/aira/*_test.go` (> 10 -> collapse to `./cmd/aira`) + 2 `internal/codes/*_test.go` (<= 10 -> keep exact)
    for i in 0..12 {
        let tf = format!("cmd/aira/cli_{i:02}_test.go");
        store.add_edge(EdgeRecord {
            src: format!("{tf}::TestCLI{i:02}"),
            dst: target_sym.id.clone(),
            kind: edge_kind::CALLS.into(),
            file: tf,
            line: 15,
            confidence: EdgeConfidence::Ast,
            meta: None,
        });
    }
    for i in 0..2 {
        let tf = format!("internal/codes/codes_{i}_test.go");
        store.add_edge(EdgeRecord {
            src: format!("{tf}::TestCodes{i}"),
            dst: target_sym.id.clone(),
            kind: edge_kind::CALLS.into(),
            file: tf,
            line: 9,
            confidence: EdgeConfidence::Ast,
            meta: None,
        });
    }

    let out = handle_impact(
        &store,
        &wt.scope(),
        &ImpactParams {
            operation: ImpactOperation::Preflight,
            targets: Some(vec!["internal/codes/codes.go".into()]),
            base: None,
            checkers: None,
            path: None,
            selector: None,
            budget_tokens: Some(1200),
            scope_dir: None,
        },
    )
    .expect("v3.1 preflight");
    let pf = out.data.preflight.expect("preflight report");

    // 1. Confidence-first ordering: Plugin > Ast > Name (`services/z_real_2.go`, `services/z_real_1.go` appear FIRST!)
    assert_eq!(pf.blast_radius[0].file, "services/z_real_2.go");
    assert_eq!(pf.blast_radius[0].relation, "prod_caller");
    assert_eq!(pf.blast_radius[0].confidence, Some(EdgeConfidence::Plugin));
    assert_eq!(pf.blast_radius[1].file, "services/z_real_1.go");
    assert_eq!(pf.blast_radius[1].relation, "prod_caller");
    assert_eq!(pf.blast_radius[1].confidence, Some(EdgeConfidence::Ast));

    // 2. Hop-2 off Name edges was NEVER expanded, and Name callers are labeled `name_caller (name match (unresolved))` & capped <= 5!
    assert!(
        !pf.blast_radius.iter().any(|n| n.file.contains("hop2_")
            || (n.file.starts_with("cmd/a") && n.relation == "prod_caller")),
        "Name matches must never be labeled prod_caller or expanded to hop 2: {:?}",
        pf.blast_radius
    );
    let name_nodes: Vec<_> = pf
        .blast_radius
        .iter()
        .filter(|n| n.relation.contains("name_caller"))
        .collect();
    assert!(!name_nodes.is_empty() && name_nodes.len() <= 5);
    assert!(name_nodes
        .iter()
        .all(|n| n.relation.contains("name match (unresolved)")
            && n.confidence == Some(EdgeConfidence::Name)));
    assert!(pf
        .warnings
        .iter()
        .any(|w| w.contains("name match (unresolved)")));

    // 3. T04 `test_paths` Go package collapsing: >10 in `cmd/aira` -> `./cmd/aira`, <=10 in `internal/codes` kept exact!
    assert_eq!(
        pf.test_paths,
        vec![
            "./cmd/aira".to_string(),
            "internal/codes/codes_0_test.go".to_string(),
            "internal/codes/codes_1_test.go".to_string(),
        ]
    );
}

#[test]
fn v31_explicit_bad_base_ref_fails_closed_with_e_argument_invalid() {
    let wt = TempGitWorktree::new("v31-bad-base");
    wt.write_file("src/app.py", "def run():\n    return 1\n");
    wt.commit_all("init");
    wt.write_file("src/app.py", "def run():\n    return 2\n");
    wt.commit_all("second");

    let mut store = MockIndexStore::ready();
    store.add_symbol(make_sym(
        "src/app.py",
        "run",
        SymbolKind::Function,
        "python",
        1,
        2,
        false,
    ));

    for op in [
        ImpactOperation::Preflight,
        ImpactOperation::DiffDiagnostics,
        ImpactOperation::PrSnapshot,
    ] {
        for bad_base in ["no-such-branch-or-sha", "--output=/tmp/should_not_exist"] {
            let err = handle_impact(
                &store,
                &wt.scope(),
                &ImpactParams {
                    operation: op,
                    targets: None,
                    base: Some(bad_base.into()),
                    checkers: None,
                    path: None,
                    selector: None,
                    budget_tokens: None,
                    scope_dir: None,
                },
            )
            .unwrap_err();
            assert_eq!(
                err.aira_code(),
                codes::E_ARGUMENT_INVALID,
                "op {op:?} with bad base {bad_base:?} must fail closed with E_ARGUMENT_INVALID, got {err:?}"
            );
        }
    }
}

#[test]
fn v31_inspect_non_call_caveat_confidence_sort_multi_pkg_go_test_and_compact_batch_outline() {
    let wt = TempGitWorktree::new("v31-inspect-compact");
    wt.write_file(
        "internal/codes/codes.go",
        "package codes\nconst ProtocolVersion = 1\nfunc ExitForCode(c string) int { return 0 }\n",
    );
    wt.write_file(
        "crates/board/src/state.rs",
        "pub struct BoardState {\n    pub nets: usize,\n}\npub fn validate_net(\n    a: usize,\n    b: usize,\n) -> bool {\n    a == b\n}\n",
    );
    wt.commit_all("init");

    let mut store = MockIndexStore::ready();
    let const_sym = make_sym(
        "internal/codes/codes.go",
        "ProtocolVersion",
        SymbolKind::Const,
        "go",
        2,
        2,
        false,
    );
    let fn_sym = make_sym(
        "internal/codes/codes.go",
        "ExitForCode",
        SymbolKind::Function,
        "go",
        3,
        3,
        false,
    );
    let mut rs_sym = make_sym(
        "crates/board/src/state.rs",
        "validate_net",
        SymbolKind::Function,
        "rust",
        4,
        9,
        false,
    );
    rs_sym.signature = Some("pub fn validate_net(\n    a: usize,\n    b: usize,\n) -> bool".into());
    rs_sym.blob_sha = Some("0123456789abcdef0123456789abcdef01234567".into());
    rs_sym.parent_symbol = Some("crates/board/src/state.rs::BoardState".into());

    store.add_symbol(const_sym);
    store.add_symbol(fn_sym.clone());
    store.add_symbol(rs_sym);

    // 1. Inspecting a `Const` symbol with 0 call edges populates crisp `caller_note` mentioning `git grep`!
    let const_insp = handle_inspect(
        &store,
        &wt.scope(),
        &InspectParams {
            target: "internal/codes/codes.go::ProtocolVersion".into(),
            targets: Vec::new(),
            operation: InspectOperation::Symbol,
            names: None,
            kinds: None,
            path: None,
            include_slices: Some(false),
            include_commits: None,
            budget_tokens: Some(800),
            scope_dir: None,
        },
    )
    .expect("inspect const");
    let note = const_insp
        .data
        .callers
        .caller_note
        .as_deref()
        .expect("caller_note must explain non-call uses");
    assert!(
        note.contains("call sites") && note.contains("git grep"),
        "unexpected const caller_note: {note}"
    );

    // 2. Multi-package Go `test_command` (defining package `./internal/codes` FIRST, then `./cmd/aira`, `./internal/app`)
    //    AND confidence-first caller sorting (`Ast` in `internal/z_last.go` ahead of `Name` in `cmd/a_first.go`)!
    store.add_edge(EdgeRecord {
        src: "cmd/a_first.go::Alpha".into(),
        dst: fn_sym.id.clone(),
        kind: edge_kind::CALLS.into(),
        file: "cmd/a_first.go".into(),
        line: 5,
        confidence: EdgeConfidence::Name,
        meta: None,
    });
    store.add_edge(EdgeRecord {
        src: "internal/z_last.go::Zeta".into(),
        dst: fn_sym.id.clone(),
        kind: edge_kind::CALLS.into(),
        file: "internal/z_last.go".into(),
        line: 9,
        confidence: EdgeConfidence::Ast,
        meta: None,
    });
    store.add_edge(EdgeRecord {
        src: "cmd/aira/cli_test.go::TestCLI".into(),
        dst: fn_sym.id.clone(),
        kind: edge_kind::CALLS.into(),
        file: "cmd/aira/cli_test.go".into(),
        line: 12,
        confidence: EdgeConfidence::Ast,
        meta: None,
    });
    store.add_edge(EdgeRecord {
        src: "internal/app/app_test.go::TestApp".into(),
        dst: fn_sym.id.clone(),
        kind: edge_kind::CALLS.into(),
        file: "internal/app/app_test.go".into(),
        line: 20,
        confidence: EdgeConfidence::Ast,
        meta: None,
    });

    let fn_insp = handle_inspect(
        &store,
        &wt.scope(),
        &InspectParams {
            target: "internal/codes/codes.go::ExitForCode".into(),
            targets: Vec::new(),
            operation: InspectOperation::Target,
            names: None,
            kinds: None,
            path: None,
            include_slices: Some(false),
            include_commits: None,
            budget_tokens: Some(1000),
            scope_dir: None,
        },
    )
    .expect("inspect ExitForCode");
    assert_eq!(
        fn_insp.data.callers.cross_tree[0].file,
        "internal/z_last.go"
    );
    assert_eq!(
        fn_insp.data.callers.cross_tree[0].confidence,
        EdgeConfidence::Ast
    );
    assert_eq!(
        fn_insp.data.test_command.as_deref(),
        Some("go test ./internal/codes ./cmd/aira ./internal/app")
    );

    // 3. `inspect --op outline` (`T03`) keeps the id that later calls take, omits what it says
    //    already, and collapses multi-line signatures to 1 line!
    let batch_out = handle_inspect(
        &store,
        &wt.scope(),
        &InspectParams {
            target: String::new(),
            targets: vec!["crates/board/src/state.rs".into()],
            operation: InspectOperation::Outline,
            names: None,
            kinds: None,
            path: None,
            include_slices: None,
            include_commits: None,
            budget_tokens: Some(600),
            scope_dir: None,
        },
    )
    .expect("batch outline");
    let item_res = batch_out.data.batch[0]
        .result
        .as_ref()
        .expect("item result");
    assert_eq!(
        item_res.resolved_path.as_deref(),
        Some("crates/board/src/state.rs")
    );
    let sym0 = &item_res.symbols[0];
    assert!(sym0.blob_sha.is_none());
    assert!(sym0.file.is_empty());
    assert_eq!(sym0.id, "crates/board/src/state.rs::validate_net");
    assert!(sym0.parent_symbol.is_none());
    assert_eq!(
        sym0.signature.as_deref(),
        Some("pub fn validate_net( a: usize, b: usize, ) -> bool")
    );

    // 4. `docs --op search` (`T07`) trims multi-line/long headings to 1 crisp line <= 140 chars and drops `blob_sha`!
    store.search_results.push(DocSection {
        path: "docs/spec.md".into(),
        heading: format!("Cache Validity\n   Contract   {}", "x".repeat(180)),
        level: 2,
        section_num: Some("2.0".into()),
        slug: "cache-validity-contract".into(),
        start_line: 10,
        end_line: 40,
        token_estimate: 120,
        weight: 100,
        retired: false,
        blob_sha: Some("abcdef0123456789abcdef0123456789abcdef01".into()),
    });
    let search_out = handle_docs(
        &store,
        &wt.scope(),
        &DocsParams {
            operation: DocsOperation::Search,
            path: None,
            section: None,
            ids: None,
            query: Some("cache".into()),
            budget_tokens: Some(400),
            scope_dir: None,
        },
    )
    .expect("docs search compact");
    assert_eq!(search_out.data.sections.len(), 1);
    let hit = &search_out.data.sections[0];
    assert!(hit.blob_sha.is_none());
    assert!(!hit.heading.contains('\n'));
    assert!(hit.heading.chars().count() <= 140);
    assert!(hit.heading.starts_with("Cache Validity Contract "));
}

#[test]
fn v31_security_prod_env_denylist_and_json_signature_indexed_ledger_redaction() {
    let wt = TempGitWorktree::new("v31-sec3");
    wt.write_file("config/prod.env", "DB_PASS=supersecret12345\n");
    wt.write_file(
        "configs/creds.json",
        r#"{"api_key":"MADE-UP-VALUE","client_secret":"s3cr3t","password":"hunter2","budget_tokens":1200}"#,
    );
    wt.write_file(
        "src/k.go",
        "package src\nconst APIKey = \"MADE-UP-VALUE\"\n",
    );
    wt.commit_all("sec3 fixtures");

    let mut store = MockIndexStore::ready();
    let mut key_sym = make_sym("src/k.go", "APIKey", SymbolKind::Const, "go", 2, 2, false);
    key_sym.signature = Some("const APIKey = \"MADE-UP-VALUE\"".into());
    let mut py_sym = make_sym(
        "src/k.go",
        "connect",
        SymbolKind::Function,
        "python",
        3,
        3,
        false,
    );
    py_sym.signature = Some(
        "def connect(password=\"MADE-UP-VALUE\", url=\"postgres://admin:pgPass99@db/app\")".into(),
    );
    store.add_symbol(key_sym);
    store.add_symbol(py_sym);

    // Indexed ledger entry (stored unredacted in SQLite `ledger_entries`, NOT disk fallback!)
    let mut fields = BTreeMap::new();
    fields.insert("password".into(), serde_json::json!("MADE-UP-VALUE"));
    fields.insert("api_key".into(), serde_json::json!("s3cr3t"));
    fields.insert("budget_tokens".into(), serde_json::json!(900));
    let fake_stripe = ["sk", "live", "1234567890abcdef"].join("_");
    store.ledger.insert(
        "EV-5".into(),
        LedgerRecord {
            id: "EV-5".into(),
            class: Some("ticket".into()),
            status: "open".into(),
            is_dead: false,
            title: "Token leak token=mySecretToken999".into(),
            file: ".aira/entries/EV-5.md".into(),
            fields,
            body_excerpt: Some(format!(
                "DB_PASS=dbSecretValue99 stripe={fake_stripe} url=postgres://u:p123@h/d"
            )),
        },
    );

    // 1. `config/prod.env` (`*.env`) MUST be denied across `is_denied_secret_path`, `resolve_worktree_path`, `inspect`, `docs`, and `impact`!
    assert!(intel_tools::is_denied_secret_path(Path::new(
        "config/prod.env"
    )));
    assert_eq!(
        intel_tools::resolve_worktree_path(wt.path(), "config/prod.env")
            .unwrap_err()
            .aira_code(),
        codes::E_ARGUMENT_INVALID
    );
    assert_eq!(
        handle_docs(
            &store,
            &wt.scope(),
            &DocsParams {
                operation: DocsOperation::Section,
                path: Some("config/prod.env".into()),
                section: Some("1".into()),
                ids: None,
                query: None,
                budget_tokens: None,
                scope_dir: None,
            }
        )
        .unwrap_err()
        .aira_code(),
        codes::E_ARGUMENT_INVALID
    );

    // 2. `impact --op query_structured` redacts credential keys both on `$` and direct leaf `$.password`, preserving `budget_tokens`!
    for sel in ["$", "$.password"] {
        let qs = handle_impact(
            &store,
            &wt.scope(),
            &ImpactParams {
                operation: ImpactOperation::QueryStructured,
                targets: None,
                base: None,
                checkers: None,
                path: Some("configs/creds.json".into()),
                selector: Some(sel.into()),
                budget_tokens: Some(600),
                scope_dir: None,
            },
        )
        .expect("query_structured creds");
        let raw = serde_json::to_string(&qs.data).unwrap();
        for secret in ["MADE-UP-VALUE", "s3cr3t", "hunter2"] {
            assert!(
                !raw.contains(secret),
                "query_structured selector {sel} leaked {secret:?}: {raw}"
            );
        }
        if sel == "$" {
            assert!(
                raw.contains("1200"),
                "budget_tokens must stay intact: {raw}"
            );
        }
    }

    // 3. `inspect` redacts `SymbolRecord.signature` in both `Outline` and `Target` modes!
    for op in [InspectOperation::Outline, InspectOperation::Target] {
        let insp = handle_inspect(
            &store,
            &wt.scope(),
            &InspectParams {
                target: "src/k.go".into(),
                targets: Vec::new(),
                operation: op,
                names: None,
                kinds: None,
                path: None,
                include_slices: Some(false),
                include_commits: None,
                budget_tokens: Some(800),
                scope_dir: None,
            },
        )
        .expect("inspect signature redaction");
        let raw = serde_json::to_string(&insp.data).unwrap();
        assert!(
            !raw.contains("MADE-UP-VALUE") && !raw.contains("pgPass99"),
            "inspect {op:?} leaked signature secret: {raw}"
        );
    }

    // 4. `docs --op ledger` redacts indexed `store.ledger_entry` fields, title, and body_excerpt!
    let led = handle_docs(
        &store,
        &wt.scope(),
        &DocsParams {
            operation: DocsOperation::Ledger,
            path: None,
            section: None,
            ids: Some(vec!["EV-5".into()]),
            query: None,
            budget_tokens: Some(800),
            scope_dir: None,
        },
    )
    .expect("indexed ledger redaction");
    let raw_led = serde_json::to_string(&led.data).unwrap();
    for secret in [
        "MADE-UP-VALUE",
        "s3cr3t",
        "mySecretToken999",
        "dbSecretValue99",
        fake_stripe.as_str(),
        "u:p123@",
    ] {
        assert!(
            !raw_led.contains(secret),
            "indexed ledger leaked {secret:?}: {raw_led}"
        );
    }
    assert_eq!(
        led.data.ledger_entries[0].record.fields["budget_tokens"],
        serde_json::json!(900)
    );
}

#[test]
fn v31_review_redaction_preserves_code_identifiers_signatures_and_bearer_prose() {
    for safe_sample in [
        "let token = cancel_token;",
        "AuthConfig { token: auth_token }",
        "AuthConfig { token: supplied }",
        "const AUTH_TOKEN = default_token;",
        "cfg.Token = defaultToken\n",
        "Auth{Token: authToken}",
        "cfg.Password = defaultPassword\n",
        "req.Token = cfg.authToken\n",
        "def connect(password=default_password, auth_token=fallback_token):",
        "password = supplied\n",
        "token = incoming\n",
        "return { token: accessToken }",
        "this.apiKey = opts.clientSecret\n",
        "const opts = { token: undefined }",
        "This endpoint requires Bearer authentication.",
        "Supports Bearer token-based auth",
        "### Bearer Authentication",
    ] {
        let r = intel_proto::redact_as(safe_sample, intel_proto::TextKind::Source);
        assert!(
            !r.redacted && r.text == safe_sample,
            "false-positive redaction corrupted {safe_sample:?} -> {:?}",
            r.text
        );
    }

    for (secret_input, leaked_needle) in [
        ("token=mySecretToken999", "mySecretToken999"),
        ("DB_PASS=supersecret12345", "supersecret12345"),
        (
            "token=eyJhbGciOiJIUzI1NiJ9.payload987654",
            "eyJhbGciOiJIUzI1NiJ9",
        ),
        ("Header: Bearer shortTok98765.", "shortTok98765"),
        ("password: supersecretalpha\n", "supersecretalpha"),
        ("password=\"MADE-UP-VALUE\"", "MADE-UP-VALUE"),
    ] {
        let r = intel_proto::redact_secrets(secret_input);
        assert!(
            r.redacted && !r.text.contains(leaked_needle),
            "expected secret in {secret_input:?} to be redacted, got {:?}",
            r.text
        );
    }

    // End-to-end `inspect` (`Outline` + `Target` with slices) must keep safe signatures & code intact.
    let wt = TempGitWorktree::new("v31-red");
    wt.write_file(
        "src/auth.py",
        "def connect(password=default_password, auth_token=fallback_token):\n    \"\"\"This endpoint requires Bearer authentication.\"\"\"\n    token = auth_token\n    return token\n",
    );
    let mut store = MockIndexStore::ready();
    let mut sym = make_sym(
        "src/auth.py",
        "connect",
        SymbolKind::Function,
        "python",
        1,
        4,
        false,
    );
    sym.signature =
        Some("def connect(password=default_password, auth_token=fallback_token):".into());
    store.add_symbol(sym);

    for op in [InspectOperation::Outline, InspectOperation::Target] {
        let out = handle_inspect(
            &store,
            &wt.scope(),
            &InspectParams {
                target: "src/auth.py".into(),
                targets: Vec::new(),
                operation: op,
                names: None,
                kinds: None,
                path: None,
                include_slices: Some(true),
                include_commits: None,
                budget_tokens: Some(800),
                scope_dir: None,
            },
        )
        .expect("inspect safe auth.py");
        assert_eq!(
            out.data.symbols[0].signature.as_deref(),
            Some("def connect(password=default_password, auth_token=fallback_token):")
        );
        if op == InspectOperation::Target {
            assert_eq!(out.data.slices.len(), 1);
            assert!(
                !out.data.slices[0].redacted
                    && out.data.slices[0]
                        .content
                        .contains("This endpoint requires Bearer authentication."),
                "safe code/docstring slice was falsely redacted: {:?}",
                out.data.slices[0]
            );
        }
    }
}

#[test]
fn v31_review_worktree_under_secret_named_ancestor_dir_allows_safe_files() {
    let outer = TempGitWorktree::new("v31-anc");
    let repo = outer
        .path()
        .join("test.env")
        .join("id_rsa_fix")
        .join("repo");
    std::fs::create_dir_all(repo.join("src")).unwrap();
    std::fs::create_dir_all(repo.join("docs")).unwrap();
    std::fs::create_dir_all(repo.join("config")).unwrap();
    std::fs::write(repo.join("src/ok.py"), "def hello():\n    return 1\n").unwrap();
    std::fs::write(repo.join("docs/guide.md"), "# Guide\n\nSafe body.\n").unwrap();
    std::fs::write(repo.join("config/prod.env"), "DB_PASS=secret999\n").unwrap();
    #[cfg(unix)]
    std::os::unix::fs::symlink("../config/prod.env", repo.join("src/sneaky_env.py")).unwrap();

    let scope = WorktreeScope::new(
        repo.join(".git").display().to_string(),
        repo.display().to_string(),
    );
    let mut store = MockIndexStore::ready();
    store.add_symbol(make_sym(
        "src/ok.py",
        "hello",
        SymbolKind::Function,
        "python",
        1,
        2,
        false,
    ));

    let abs_ok = repo.join("src/ok.py").display().to_string();
    let abs_ok_sym = format!("{abs_ok}::hello");
    let abs_doc = repo.join("docs/guide.md").display().to_string();
    let abs_prod_env = repo.join("config/prod.env").display().to_string();

    assert!(intel_tools::resolve_worktree_path(&repo, "src/ok.py").is_ok());
    assert!(intel_tools::resolve_worktree_path(&repo, &abs_ok).is_ok());

    for target in ["src/ok.py", abs_ok.as_str(), abs_ok_sym.as_str()] {
        let insp = handle_inspect(
            &store,
            &scope,
            &InspectParams {
                target: target.to_string(),
                targets: Vec::new(),
                operation: InspectOperation::Target,
                names: None,
                kinds: None,
                path: None,
                include_slices: Some(true),
                include_commits: None,
                budget_tokens: Some(800),
                scope_dir: None,
            },
        )
        .unwrap_or_else(|e| panic!("inspect failed on {target}: {e:?}"));
        assert_eq!(insp.data.symbols.len(), 1);
    }

    for doc_path in ["docs/guide.md", abs_doc.as_str()] {
        let doc = handle_docs(
            &store,
            &scope,
            &DocsParams {
                operation: DocsOperation::Section,
                path: Some(doc_path.to_string()),
                section: Some("Guide".into()),
                ids: None,
                query: None,
                budget_tokens: Some(600),
                scope_dir: None,
            },
        )
        .unwrap_or_else(|e| panic!("docs failed on {doc_path}: {e:?}"));
        assert!(doc
            .data
            .slices
            .first()
            .is_some_and(|s| s.content.contains("Safe body.")));
    }

    let impact = handle_impact(
        &store,
        &scope,
        &ImpactParams {
            operation: ImpactOperation::Preflight,
            targets: Some(vec![abs_ok.clone()]),
            base: None,
            checkers: None,
            path: None,
            selector: None,
            budget_tokens: Some(800),
            scope_dir: None,
        },
    )
    .expect("impact preflight on worktree under test.env ancestor");
    assert_eq!(
        impact.data.preflight.expect("preflight").changed_paths,
        vec!["src/ok.py".to_string()]
    );

    // Real secret files (and in-worktree symlinks targeting them) are STILL denied!
    for denied in ["config/prod.env", abs_prod_env.as_str()] {
        assert_eq!(
            intel_tools::resolve_worktree_path(&repo, denied)
                .unwrap_err()
                .aira_code(),
            codes::E_ARGUMENT_INVALID
        );
    }
    #[cfg(unix)]
    assert_eq!(
        intel_tools::resolve_worktree_path(&repo, "src/sneaky_env.py")
            .unwrap_err()
            .aira_code(),
        codes::E_ARGUMENT_INVALID
    );
}

// ===========================================================================
// AIRA-426: a result that was not established is not reported as one
// ===========================================================================

use intel_proto::ResponseStatus;

fn impact_params(operation: ImpactOperation) -> ImpactParams {
    ImpactParams {
        operation,
        targets: None,
        base: None,
        checkers: None,
        path: None,
        selector: None,
        budget_tokens: None,
        scope_dir: None,
    }
}

/// Default branch `develop`; `feat` is two commits ahead of it, one file changed in each.
fn develop_repo(tag: &str) -> TempGitWorktree {
    let wt = TempGitWorktree::new(tag);
    wt.write_file(
        ".aira/config",
        r#"{"schema": 1, "intel": {"checkers": {"none": ["sh", "-c", "echo '[]'"]}}}"#,
    );
    wt.write_file("one.py", "x = 1\n");
    wt.write_file("two.py", "x = 1\n");
    wt.commit_all("base");
    wt.git(&["branch", "-m", "develop"]);
    wt.git(&["checkout", "-q", "-b", "feat"]);
    wt.write_file("one.py", "x = 2\n");
    wt.commit_all("first");
    wt.write_file("two.py", "x = 2\n");
    wt.commit_all("second");
    wt
}

// verifies: AIRA-426
#[test]
fn the_default_base_is_the_branch_origin_head_names_and_the_answer_says_so() {
    let wt = develop_repo("base-develop");
    let base = wt.git(&["rev-parse", "develop"]);
    wt.git(&["update-ref", "refs/remotes/origin/develop", &base]);
    wt.git(&[
        "symbolic-ref",
        "refs/remotes/origin/HEAD",
        "refs/remotes/origin/develop",
    ]);
    let store = MockIndexStore::ready();
    let run = |op| {
        let out = handle_impact(&store, &wt.scope(), &impact_params(op)).expect("impact");
        assert_eq!(out.status, ResponseStatus::Ok);
        out.data
    };

    let pf = run(ImpactOperation::Preflight).preflight.unwrap();
    assert_eq!(pf.changed_paths, ["one.py", "two.py"]);
    assert_eq!(pf.base_ref.as_deref(), Some("origin/develop"));

    let diag = run(ImpactOperation::DiffDiagnostics).diagnostics.unwrap();
    assert_eq!(diag.base_sha.as_deref(), Some(base.as_str()));
    assert_eq!(diag.base_ref.as_deref(), Some("origin/develop"));

    let snap = run(ImpactOperation::PrSnapshot).pr_snapshot.unwrap();
    assert_eq!(snap.base_ref.as_deref(), Some("origin/develop"));
    assert_eq!((snap.ahead, snap.behind), (Some(2), Some(0)));
}

// verifies: AIRA-426
#[test]
fn a_base_that_cannot_be_found_is_not_guessed() {
    // No remote, and no branch called `main` or `master`.
    let wt = develop_repo("base-unknown");
    let store = MockIndexStore::ready();
    let run = |params: &ImpactParams| handle_impact(&store, &wt.scope(), params);

    for op in [ImpactOperation::Preflight, ImpactOperation::DiffDiagnostics] {
        let err = run(&impact_params(op)).expect_err("the changed files are not known");
        assert!(err.is_unevaluated(), "{op:?}: {err:?}");
        assert!(err.to_string().contains("--base"), "{op:?}: {err}");
    }

    // The parts of a snapshot that need no base are still facts; the counts are left out.
    let out = run(&impact_params(ImpactOperation::PrSnapshot)).expect("snapshot");
    assert_eq!(out.status, ResponseStatus::PartialFactsOnly);
    assert!(out.message.as_deref().is_some_and(|m| m.contains("--base")));
    let snap = out.data.pr_snapshot.unwrap();
    assert_eq!(snap.branch.as_deref(), Some("feat"));
    assert_eq!((snap.ahead, snap.behind), (None, None));
    let wire = serde_json::to_string(&snap).unwrap();
    assert!(
        !wire.contains("ahead") && !wire.contains("behind"),
        "{wire}"
    );

    // Named targets need no base for their callers, only for the citation comparison.
    wt.write_file("one.py", "x = 3  # covers: VR-1\n");
    let mut targeted = impact_params(ImpactOperation::Preflight);
    targeted.targets = Some(vec!["one.py".into()]);
    let out = run(&targeted).expect("preflight of a named file");
    assert_eq!(out.status, ResponseStatus::PartialFactsOnly);
    let pf = out.data.preflight.unwrap();
    assert_eq!(pf.changed_paths, ["one.py"]);
    assert!(
        pf.citation_diff.added_covers.is_empty(),
        "without a base no citation is known to be new: {:?}",
        pf.citation_diff
    );

    // With the base named, all of it is established.
    let mut named = impact_params(ImpactOperation::Preflight);
    named.base = Some("develop".into());
    let pf = run(&named).expect("explicit base").data.preflight.unwrap();
    assert_eq!(pf.changed_paths, ["one.py", "two.py"]);
}

// verifies: AIRA-426
#[test]
fn preflight_lists_name_matched_test_files_next_to_resolved_ones() {
    let wt = TempGitWorktree::new("name-tests");
    wt.write_file("internal/svc/svc.go", "package svc\n");
    wt.commit_all("base");
    let edge = |src: String, dst: &str, confidence| EdgeRecord {
        file: src.split("::").next().unwrap().to_string(),
        src,
        dst: dst.into(),
        kind: edge_kind::CALLS.into(),
        line: 3,
        confidence,
        meta: None,
    };
    let mut store = MockIndexStore::ready();
    for name in ["Helper", "Charge"] {
        store.add_symbol(make_sym(
            "internal/svc/svc.go",
            name,
            SymbolKind::Function,
            "go",
            2,
            2,
            false,
        ));
    }
    let (helper, charge) = ("internal/svc/svc.go::Helper", "internal/svc/svc.go::Charge");
    store.add_edge(edge(
        "internal/web/web.go::Serve".into(),
        helper,
        EdgeConfidence::Ast,
    ));
    store.add_edge(edge(
        "internal/svc/svc_test.go::TestCharge".into(),
        charge,
        EdgeConfidence::Name,
    ));
    store.add_edge(edge(
        "internal/web/web_test.go::TestWeb".into(),
        charge,
        EdgeConfidence::Name,
    ));

    let mut params = impact_params(ImpactOperation::Preflight);
    let mut run = |store: &MockIndexStore, target: &str| {
        params.targets = Some(vec![target.into()]);
        let out = handle_impact(store, &wt.scope(), &params).expect("preflight");
        out.data.preflight.expect("report")
    };
    let want = ["internal/svc/svc_test.go", "internal/web/web_test.go"];
    // The file has a resolved caller, the method alone has none: the same tests either way.
    for target in ["internal/svc/svc.go", charge] {
        let pf = run(&store, target);
        assert_eq!(pf.name_matched_test_paths, want, "{target}");
        assert!(pf.test_paths.is_empty(), "{target}: {:?}", pf.test_paths);
    }

    // A file that is also established by a resolved call is listed once, as established.
    store.add_edge(edge(
        "internal/svc/svc_test.go::TestHelper".into(),
        helper,
        EdgeConfidence::Ast,
    ));
    let pf = run(&store, "internal/svc/svc.go");
    assert_eq!(pf.test_paths, ["internal/svc/svc_test.go"]);
    assert_eq!(pf.name_matched_test_paths, ["internal/web/web_test.go"]);

    // A list that is cut says how many files it left out.
    for i in 0..30 {
        store.add_edge(edge(
            format!("pkg{i:02}/a_test.go::TestA"),
            charge,
            EdgeConfidence::Name,
        ));
    }
    let pf = run(&store, "internal/svc/svc.go");
    assert_eq!(pf.name_matched_test_paths.len(), 25);
    assert!(
        pf.warnings.iter().any(|w| w.contains("6 more test file")),
        "{:?}",
        pf.warnings
    );
}

// verifies: AIRA-426
#[test]
fn diff_diagnostics_reports_a_failed_build_and_a_crashed_linter() {
    let wt = TempGitWorktree::new("checker-exit");
    wt.write_file(
        ".aira/config",
        r#"{"schema": 1, "intel": {"checkers": {
            "clippy": ["sh", "clippy.sh"], "ruff": ["sh", "ruff.sh"],
            "govet": ["sh", "govet.sh"]}}}"#,
    );
    wt.write_file(
        "govet.sh",
        "echo '# p' >&2; echo './b.go:9:12: undefined: x' >&2; exit 1\n",
    );
    wt.write_file(
        "clippy.sh",
        "echo '{\"reason\":\"build-finished\",\"success\":false}'; echo 'build script failed' >&2; exit 101\n",
    );
    wt.write_file("ruff.sh", "echo '[]'; echo 'internal error' >&2; exit 2\n");
    wt.write_file("a.rs", "// 1\n");
    wt.write_file("a.py", "x = 1\n");
    wt.commit_all("base");
    wt.write_file("a.rs", "// 2\n");
    wt.write_file("a.py", "x = 2\n");
    let store = MockIndexStore::ready();
    let params = impact_params(ImpactOperation::DiffDiagnostics);

    let err =
        handle_impact(&store, &wt.scope(), &params).expect_err("neither checker has a result");
    assert!(err.is_unevaluated(), "{err:?}");
    let msg = err.to_string();
    assert!(
        msg.contains("build script failed") && msg.contains("internal error"),
        "{msg}"
    );

    // An error in a file that is not a target is not listed, but it is not silent either.
    wt.write_file(
        "clippy.sh",
        r#"echo '{"reason":"compiler-message","message":{"level":"error","code":{"code":"E0061"},"message":"wrong arguments","spans":[{"file_name":"b.rs","line_start":7,"column_start":1,"is_primary":true}]}}'
echo '{"reason":"build-finished","success":false}'; exit 101
"#,
    );
    wt.write_file("ruff.sh", "echo '[]'\n");
    // Go prints a compile error as text, without a severity.
    wt.write_file("a.go", "package p\n");
    let out = handle_impact(&store, &wt.scope(), &params).expect("all ran");
    let diag = out.data.diagnostics.unwrap();
    assert!(diag.new_findings.is_empty());
    assert!(
        diag.warnings
            .iter()
            .any(|w| w.contains("clippy") && w.contains("b.rs:7")),
        "{:?}",
        diag.warnings
    );
    assert!(
        diag.warnings
            .iter()
            .any(|w| w.contains("govet") && w.contains("b.go:9")),
        "{:?}",
        diag.warnings
    );
}

#[test]
fn structured_and_ledger_output_mask_every_scalar_under_a_credential_key_in_any_spelling() {
    let wt = TempGitWorktree::new("redact-structured");
    wt.write_file(
        "conf/creds.json",
        r#"{"clientSecret":"made-up-1","dbPassword":"made-up-2","accessToken":"made-up-3",
"passphrase":"made-up-4","api_key":55512345,"password":66612345,
"credentials":{"user":"made-up-5"},"tokenCount":777,"budget_tokens":888,"token_type":"opaque-kind"}"#,
    );
    wt.write_file(
        "conf/creds.toml",
        "clientSecret = \"made-up-1\"\npassword = 66612345\ntokenCount = 777\n",
    );
    let mut store = MockIndexStore::ready();
    let query = |path: &str, selector: &str| {
        let out = handle_impact(
            &store,
            &wt.scope(),
            &ImpactParams {
                operation: ImpactOperation::QueryStructured,
                targets: None,
                base: None,
                checkers: None,
                path: Some(path.into()),
                selector: Some(selector.into()),
                budget_tokens: None,
                scope_dir: None,
            },
        )
        .expect("query_structured");
        serde_json::to_string(&out.data.structured.unwrap().matches).unwrap()
    };
    for (path, selector) in [
        ("conf/creds.json", "$"),
        ("conf/creds.json", "$.password"),
        ("conf/creds.json", "$.clientSecret"),
        ("conf/creds.json", "$.credentials.user"),
        ("conf/creds.toml", "$"),
        ("conf/creds.toml", "$.password"),
    ] {
        let raw = query(path, selector);
        assert!(
            !raw.contains("made-up-") && !raw.contains("12345") && raw.contains("[REDACTED]"),
            "{path} {selector} leaked: {raw}"
        );
    }
    // A wildcard drops the key, so nothing in the match itself says that it is secret.
    wt.write_file(
        "conf/nested.json",
        r#"{"clientSecret":"made-up-1","password":66612345,"db":{"dbPassword":"made-up-2","api_key":"made-up-3","port":5432},
"users":[{"name":"a","password":"made-up-4"}]}"#,
    );
    for (selector, kept) in [
        ("$.*", "5432"),
        ("$[*]", "5432"),
        ("$.db.*", "5432"),
        ("$.db[*]", "5432"),
        ("$.users[0].*", "\"a\""),
        ("$.users.*.*", "\"a\""),
        ("$.users[*].password", "[REDACTED]"),
        ("$.users[name=a].*", "\"a\""),
    ] {
        let raw = query("conf/nested.json", selector);
        assert!(
            !raw.contains("made-up-") && !raw.contains("12345") && raw.contains("[REDACTED]"),
            "{selector} leaked: {raw}"
        );
        assert!(raw.contains(kept), "{selector} must keep {kept}: {raw}");
    }
    // A filter sees the masked value too, so it does not confirm a guess.
    for guess in ["password=made-up-4", "password~=made-up"] {
        assert_eq!(
            query("conf/nested.json", &format!("$.users[{guess}].name")),
            "[]"
        );
    }

    let whole = query("conf/creds.json", "$");
    for kept in ["777", "888", "opaque-kind"] {
        assert!(whole.contains(kept), "{kept} must stay readable: {whole}");
    }

    let fields = BTreeMap::from([
        ("clientSecret".to_string(), serde_json::json!("made-up-1")),
        ("tokenCount".to_string(), serde_json::json!(777)),
    ]);
    store.ledger.insert(
        "EV-8".into(),
        LedgerRecord {
            id: "EV-8".into(),
            class: None,
            status: "open".into(),
            is_dead: false,
            title: "T".into(),
            file: ".aira/entries/EV-8.md".into(),
            fields,
            body_excerpt: None,
        },
    );
    let led = handle_docs(
        &store,
        &wt.scope(),
        &DocsParams {
            operation: DocsOperation::Ledger,
            path: None,
            section: None,
            ids: Some(vec!["EV-8".into()]),
            query: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect("ledger");
    let record = &led.data.ledger_entries[0].record;
    assert_eq!(record.fields["clientSecret"], "[REDACTED]");
    assert_eq!(record.fields["tokenCount"], 777);
}

#[test]
fn a_toml_parse_error_names_the_line_and_does_not_quote_the_file() {
    let wt = TempGitWorktree::new("redact-toml-error");
    wt.write_file(
        "conf/broken.toml",
        "a = 1\nnotes = [\n  \"x\", made-up-pass-phrase\n]\n",
    );
    let err = handle_impact(
        &MockIndexStore::ready(),
        &wt.scope(),
        &ImpactParams {
            operation: ImpactOperation::QueryStructured,
            targets: None,
            base: None,
            checkers: None,
            path: Some("conf/broken.toml".into()),
            selector: None,
            budget_tokens: None,
            scope_dir: None,
        },
    )
    .expect_err("broken TOML")
    .to_string();
    assert!(err.contains("line 3"), "{err}");
    assert!(!err.contains("made-up"), "{err}");
}

// ===========================================================================
// AIRA-429: reads end in time, and a reply stays within its budget
// ===========================================================================

fn edge(src: &str, dst: &str, kind: &str, confidence: EdgeConfidence) -> EdgeRecord {
    EdgeRecord {
        src: src.into(),
        dst: dst.into(),
        kind: kind.into(),
        file: src.split("::").next().unwrap().into(),
        line: 1,
        confidence,
        meta: None,
    }
}

fn inspect_symbol(target: &str, budget: u32) -> InspectParams {
    let mut params = InspectParams {
        target: target.into(),
        operation: InspectOperation::Symbol,
        ..InspectParams::default()
    };
    params.budget_tokens = Some(budget);
    params
}

/// The bytes of the whole reply of the service, which is what a reader pays for.
fn reply_bytes<T: serde::Serialize>(out: &intel_tools::ToolOutcome<T>) -> usize {
    let mut state = out.index_state.clone();
    state.base_sha = Some("a".repeat(40));
    let data = serde_json::to_value(&out.data).unwrap();
    let mut reply =
        intel_proto::RpcResponse::ok("req-1234567-1", Some(state), data, out.truncated, 12_345);
    reply.queue_ms = Some(12_345);
    serde_json::to_string(&reply).unwrap().len()
}

// verifies: AIRA-429
#[test]
fn a_call_expression_that_mentions_a_fixture_path_is_not_a_test_file() {
    let wt = TempGitWorktree::new("closure-text");
    wt.write_file("src/lib.rs", "pub fn map_it() {\n}\n");
    wt.commit_all("base");
    let mut store = MockIndexStore::ready();
    let function = SymbolKind::Function;
    store.add_symbol(make_sym(
        "src/lib.rs",
        "map_it",
        function,
        "rust",
        1,
        2,
        false,
    ));
    store.add_symbol(make_sym(
        "tests/map.rs",
        "maps",
        function,
        "rust",
        1,
        9,
        true,
    ));
    store.add_symbol(make_sym(
        "tests/fixtures/make.rs",
        "board",
        function,
        "rust",
        1,
        9,
        false,
    ));
    let calls = edge_kind::CALLS;
    let ast = EdgeConfidence::Ast;
    store.add_edge(edge("tests/map.rs::maps", "src/lib.rs::map_it", calls, ast));
    store.add_edge(edge(
        "tests/map.rs::maps",
        "tests/fixtures/make.rs::board",
        calls,
        ast,
    ));
    for text in [
        "serde_json::from_str(include_str!(\"../tests/fixtures/x.json\")).unwrap",
        "include_str!(\"../tests/fixtures/x.json\").parse",
    ] {
        store.add_edge(edge("tests/map.rs::maps", text, calls, ast));
        // What a lookup by the trailing name `unwrap` or `parse` finds.
        let unrelated = (0..400).map(|i| edge(&format!("tests/t{i}.rs::t"), "unwrap", calls, ast));
        store
            .edges_to
            .entry(text.into())
            .or_default()
            .extend(unrelated);
    }

    let out = handle_inspect(
        &store,
        &wt.scope(),
        &inspect_symbol("src/lib.rs::map_it", 8_000),
    );
    let found: Vec<String> = out
        .unwrap()
        .data
        .tests
        .into_iter()
        .map(|t| t.path)
        .collect();
    assert_eq!(found, ["tests/map.rs", "tests/fixtures/make.rs"]);
}

// verifies: AIRA-429
#[test]
fn the_test_closure_stops_at_its_cap_and_says_so() {
    let wt = TempGitWorktree::new("closure-cap");
    wt.write_file("src/a.py", "def f():\n    pass\n");
    wt.commit_all("base");
    let mut store = MockIndexStore::ready();
    store.add_symbol(make_sym(
        "src/a.py",
        "f",
        SymbolKind::Function,
        "python",
        1,
        2,
        false,
    ));
    let ast = EdgeConfidence::Ast;
    let helper = "tests/helpers/h.py::make";
    store.add_edge(edge(helper, "src/a.py::f", edge_kind::CALLS, ast));
    for i in 0..2_000 {
        store.add_edge(edge(
            &format!("tests/test_{i}.py::t"),
            helper,
            edge_kind::CALLS,
            ast,
        ));
    }
    // A walk that went on from the 2000 callers would run out of lookups.
    store.lookups_left = Some(AtomicU64::new(50));
    let out = handle_inspect(&store, &wt.scope(), &inspect_symbol("src/a.py::f", 8_192)).unwrap();
    assert!(out.truncated);
    let late = |w: &String| w.contains("deadline");
    assert!(!out.data.warnings.iter().any(late), "too many lookups");
    assert_eq!(
        out.data.tests[0].path, "tests/helpers/h.py",
        "nearest first"
    );
    assert!(out.data.tests.len() <= 500);
    let warned = |w: &String| w.contains("`tests` stopped at 500");
    assert!(
        out.data.warnings.iter().any(warned),
        "{:?}",
        out.data.warnings
    );
}

// verifies: AIRA-429
#[test]
fn a_passed_deadline_gives_the_source_and_names_what_is_missing() {
    let wt = TempGitWorktree::new("inspect-deadline");
    wt.write_file("src/a.py", "def f():\n    return 41\n");
    wt.commit_all("base");
    let mut store = MockIndexStore::ready();
    store.add_symbol(make_sym(
        "src/a.py",
        "f",
        SymbolKind::Function,
        "python",
        1,
        2,
        false,
    ));
    let ast = EdgeConfidence::Ast;
    store.add_edge(edge(
        "tests/test_a.py::t",
        "src/a.py::f",
        edge_kind::CALLS,
        ast,
    ));
    let ask = |lookups: Option<u64>, store: &mut MockIndexStore| {
        store.lookups_left = lookups.map(AtomicU64::new);
        handle_inspect(store, &wt.scope(), &inspect_symbol("src/a.py::f", 2_000)).unwrap()
    };
    let full = ask(None, &mut store);
    assert!(!full.truncated && full.data.warnings.is_empty());

    for lookups in 0..6 {
        let out = ask(Some(lookups), &mut store);
        assert!(out.data.slices[0].content.contains("return 41"));
        assert!(out.truncated, "{lookups} lookups");
        let warning = &out.data.warnings[0];
        assert!(warning.contains("deadline passed; missing or incomplete:"));
        if out.data.callers.test.is_empty() {
            assert!(warning.contains("callers"), "{lookups} lookups: {warning}");
        }
        assert!(
            warning.contains("citations"),
            "{lookups} lookups: {warning}"
        );
    }
    let none = ask(Some(0), &mut store).data.callers;
    assert!(none.caller_note.is_none(), "nobody counted 0 callers");

    // In a batch, a target that was not reached is listed as such.
    store.lookups_left = Some(AtomicU64::new(0));
    let mut batch = inspect_symbol("", 2_000);
    batch.targets = vec!["src/a.py::f".into()];
    let out = handle_inspect(&store, &wt.scope(), &batch).unwrap();
    assert!(out.truncated && out.data.batch[0].ok);
    // A bare name needs a search, which is refused, so not even the target is known.
    batch.targets = vec!["f".into()];
    let out = handle_inspect(&store, &wt.scope(), &batch).unwrap();
    let item = &out.data.batch[0];
    assert!(out.truncated && !item.ok);
    assert_eq!(item.code.as_deref(), Some(codes::U_INTEL_TIMEOUT));

    // A budget that is too small for anything still leaves the names of the missing parts.
    let tiny = handle_inspect(&store, &wt.scope(), &inspect_symbol("src/a.py::f", 20)).unwrap();
    let warning = &tiny.data.warnings[0];
    assert!(warning.contains("missing or incomplete: callees, callers"));
}

/// A function of 38 lines with callers, tests, imports and commits that touch many files.
fn busy_function(wt: &TempGitWorktree) -> MockIndexStore {
    let body: String = (0..36)
        .map(|i| format!("    total += weights[{i}] * \"k{i}\"\n"))
        .collect();
    let source = format!("def busy(weights):\n{body}    return total\n");
    wt.write_file("src/busy.py", &source);
    wt.commit_all("base");
    let mut store = MockIndexStore::ready();
    let function = SymbolKind::Function;
    store.add_symbol(make_sym(
        "src/busy.py",
        "busy",
        function,
        "python",
        1,
        38,
        false,
    ));
    let target = "src/busy.py::busy";
    let calls = edge_kind::CALLS;
    for i in 0..60 {
        let src = format!("src/caller_{i}.py::use_{i}");
        store.add_edge(edge(&src, target, calls, EdgeConfidence::Name));
        let src = format!("tests/test_{i}.py::test_{i}");
        store.add_edge(edge(&src, target, calls, EdgeConfidence::Ast));
        let dst = format!("src/dep_{i}.py");
        store.add_edge(edge(target, &dst, edge_kind::IMPORTS, EdgeConfidence::Ast));
    }
    store.add_edge(edge(target, "src/dep.py::help", calls, EdgeConfidence::Ast));
    let commit = |i: usize| CommitRecord {
        sha: format!("{i:040}"),
        short_sha: format!("{i:07}"),
        author: "A".into(),
        timestamp: 1,
        subject: "wide".into(),
        files: (0..2_000)
            .map(|f| format!("src/generated/file_{f}.py"))
            .collect(),
        ledger_ids: Vec::new(),
    };
    let commits = (0..3).map(commit).collect();
    store.commits_by_path.insert("src/busy.py".into(), commits);
    store
}

// verifies: AIRA-429
#[test]
fn the_budget_bounds_the_whole_reply_and_every_cut_is_reported() {
    let wt = TempGitWorktree::new("inspect-budget");
    let store = busy_function(&wt);
    for budget in [500, 1_000, 2_000, 8_192] {
        for operation in [
            InspectOperation::Symbol,
            InspectOperation::Target,
            InspectOperation::Outline,
        ] {
            for commits in [None, Some(true)] {
                let mut params = inspect_symbol("src/busy.py::busy", budget);
                params.operation = operation;
                params.include_slices = Some(true);
                params.include_commits = commits;
                let out = handle_inspect(&store, &wt.scope(), &params).unwrap();
                let bytes = reply_bytes(&out);
                let case = format!("{operation:?} at {budget}, commits {commits:?}");
                assert!(bytes <= 4 * budget as usize, "{case}: {bytes} bytes");
                let data = &out.data;
                let whole = operation == InspectOperation::Outline
                    || (data.callers.cross_tree.len() + data.callers.same_pkg.len() == 60
                        && data.callers.test.len() == 60
                        && data.tests.len() == 60
                        && commits.is_none());
                let whole = whole && data.slices.len() == 1 && !data.slices[0].truncated;
                assert_eq!(out.truncated, !whole, "{case}");

                let mut batch = params.clone();
                batch.targets = vec!["src/busy.py".into(), "src/none.py".into()];
                let out = handle_inspect(&store, &wt.scope(), &batch).unwrap();
                let bytes = reply_bytes(&out);
                assert!(bytes <= 4 * budget as usize, "batch {case}: {bytes} bytes");
            }
        }
    }
}

// verifies: AIRA-429
#[test]
fn a_reply_is_ordered_source_then_calls_then_tests_and_imports_are_not_callees() {
    let wt = TempGitWorktree::new("inspect-order");
    let store = busy_function(&wt);
    let params = inspect_symbol("src/busy.py::busy", 1_000);
    let out = handle_inspect(&store, &wt.scope(), &params).unwrap();
    let slice = &out.data.slices[0];
    assert!(!slice.truncated && slice.content.contains("weights[35]"));
    assert_eq!(out.data.callees.len(), 1, "{:?}", out.data.callees);
    assert!(out.data.recent_commits.is_empty(), "nobody asked for them");
    assert!(
        out.data.callers.same_pkg.is_empty() && out.data.callers.cross_tree.is_empty(),
        "resolved edges come before edges that only share a name"
    );
    let wire = serde_json::to_value(&out.data).unwrap().to_string();
    let at = |field: &str| wire.find(&format!("\"{field}\":")).expect(field);
    assert!(at("slices") < at("callers"));
    assert!(at("callers") < at("callees"));
    assert!(at("callees") < at("test_command"));

    // The default budget is enough for the function, and a cut slice says where it ends.
    let mut params = inspect_symbol("src/busy.py::busy", 500);
    let out = handle_inspect(&store, &wt.scope(), &params).unwrap();
    let slice = &out.data.slices[0];
    assert!(slice.truncated && slice.end_line < 38);
    assert_eq!(slice.content.lines().count() as u32, slice.end_line);
    params.budget_tokens = None;
    let out = handle_inspect(&store, &wt.scope(), &params).unwrap();
    assert!(!out.data.slices[0].truncated);
}

// verifies: AIRA-429
#[test]
fn docs_and_impact_replies_stay_within_the_budget_too() {
    let wt = TempGitWorktree::new("other-budgets");
    let long_doc: String = (0..300)
        .map(|i| format!("## Part {i}\nSome \"quoted\" text about part {i}.\n"))
        .collect();
    wt.write_file("docs/long.md", &format!("# Long\n{long_doc}"));
    wt.write_file(
        ".aira/config",
        r#"{"schema":2,"store":{"format":"entry-v1","dir":".aira/entries","classes":[
            {"name":"tickets","prefixes":["VR"],"statuses":["open","done","superseded"],
             "dead":["superseded"],"default_status":"open"}]}}"#,
    );
    let entry = "title: Wide\nstatus: open\n\nBody text.\n";
    wt.write_file(".aira/entries/VR-1.md", entry);
    let quoted = "A \"quoted\" line\\n\n".repeat(20);
    for id in 2..=6 {
        let entry = format!("title: Dead {id}\nstatus: superseded\n\n{quoted}");
        wt.write_file(&format!(".aira/entries/VR-{id}.md"), &entry);
    }
    let mut store = busy_function(&wt);
    let wide = store.commits_by_path["src/busy.py"].clone();
    store
        .commits_by_path
        .insert(".aira/entries/VR-1.md".into(), wide);
    for i in 0..400 {
        let src = format!("tests/test_more_{i}.py::test_{i}");
        let ast = EdgeConfidence::Ast;
        store.add_edge(edge(&src, "src/busy.py::busy", edge_kind::CALLS, ast));
        store.add_edge(edge(&src, "VR-1", edge_kind::VERIFIES, ast));
    }

    for budget in [500, 2_000] {
        for params in [
            serde_json::json!({"operation": "ledger", "ids": ["VR-1"]}),
            serde_json::json!({"operation": "ledger", "ids": ["VR-2", "VR-3", "VR-4", "VR-5", "VR-6", "VR-1"]}),
            serde_json::json!({"operation": "toc", "path": "docs/long.md"}),
            serde_json::json!({"operation": "section", "path": "docs/long.md", "section": "Long"}),
        ] {
            let mut params: DocsParams = serde_json::from_value(params).unwrap();
            params.budget_tokens = Some(budget);
            let out = handle_docs(&store, &wt.scope(), &params).unwrap();
            let bytes = reply_bytes(&out);
            assert!(out.truncated, "{:?} at {budget}", params.operation);
            assert!(
                bytes <= 4 * budget as usize,
                "{:?} at {budget}: {bytes} bytes",
                params.operation
            );
        }
        let params = serde_json::json!({
            "operation": "preflight", "targets": ["src/busy.py"], "base": "HEAD",
            "budget_tokens": budget,
        });
        let params: ImpactParams = serde_json::from_value(params).unwrap();
        let out = handle_impact(&store, &wt.scope(), &params).unwrap();
        let bytes = reply_bytes(&out);
        assert!(
            bytes <= 4 * budget as usize,
            "preflight at {budget}: {bytes}"
        );
        let report = out.data.preflight.unwrap();
        assert!(out.truncated && !report.test_paths.is_empty());
        let warned = |w: &String| w.contains("test_paths, ") && w.contains("truncated");
        assert!(report.warnings.iter().any(warned), "{:?}", report.warnings);
    }
}

// verifies: AIRA-429
#[test]
fn names_of_symbols_in_other_files_are_found_too() {
    let wt = TempGitWorktree::new("names-elsewhere");
    wt.write_file("src/a.py", "def f():\n    return 41\n");
    wt.write_file("src/b.py", "def g():\n    return 42\n");
    wt.commit_all("base");
    let mut store = MockIndexStore::ready();
    let function = SymbolKind::Function;
    for (file, name) in [("src/a.py", "f"), ("src/b.py", "g")] {
        store.add_symbol(make_sym(file, name, function, "python", 1, 2, false));
    }
    let mut params = inspect_symbol("src/a.py", 2_000);
    params.names = Some(vec!["g".into(), "none".into()]);
    let out = handle_inspect(&store, &wt.scope(), &params).unwrap();
    assert_eq!(out.data.symbols.len(), 1);
    assert_eq!(out.data.symbols[0].file, "src/b.py");
    assert!(out.data.warnings[0].contains("no file or symbol `none`"));
    assert!(!out.truncated);

    for i in 0..9 {
        let file = format!("src/many_{i}.py");
        store.add_symbol(make_sym(&file, "many", function, "python", 1, 2, false));
    }
    params.names = Some(vec!["many".into()]);
    let out = handle_inspect(&store, &wt.scope(), &params).unwrap_err();
    assert_eq!(out.aira_code(), codes::E_SELECTOR_AMBIGUOUS);
    assert!(out.to_string().contains("`many` names 9 symbols"));
}

/// How `inspect` told a test caller before it used an index: the 4 best hits of a ranked search.
/// `None` if the caller itself was not among them, which the old code took for "not a test".
fn is_test_by_ranked_search(
    store: &SqliteIndexStore,
    scope: &WorktreeScope,
    caller: &str,
) -> Option<bool> {
    let mut hits = store.find_symbols(scope, caller, 4).unwrap();
    hits.retain(|s| s.id == caller || s.qualified_name == caller || s.name == caller);
    (!hits.is_empty()).then(|| hits.iter().any(|s| s.is_test))
}

// verifies: AIRA-429
#[test]
fn inline_tests_are_told_from_other_callers_as_the_ranked_search_did() {
    let wt = TempGitWorktree::new("inline-tests");
    let lib = "pub fn run() {}\n\npub fn go() {\n    run();\n}\n\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn runs() {\n        super::run();\n    }\n}\n";
    let core = "def charge(x):\n    return x\n\n\ndef pay(x):\n    return charge(x)\n";
    let checks = "from src.core import charge\n\n\ndef test_inline():\n    charge(1)\n\n\ndef plain():\n    charge(2)\n";
    // Two callers that keep their ids when the attribute moves from one to the other.
    let first =
        "#[test]\nfn first() {\n    crate::run();\n}\n\nfn second() {\n    crate::run();\n}\n";
    let second =
        "fn first() {\n    crate::run();\n}\n\n#[test]\nfn second() {\n    crate::run();\n}\n";
    wt.write_file("src/lib.rs", lib);
    wt.write_file("src/core.py", core);
    wt.write_file("src/checks.py", checks);
    wt.write_file("src/swap.rs", first);
    wt.commit_all("base");
    let common = std::fs::canonicalize(wt.path().join(".git")).unwrap();
    let scope = WorktreeScope::new(common.to_string_lossy(), wt.path().to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(common.join("intel-cache"));
    store.sync(&scope, false).unwrap();

    // The callers of `target` in the test group and in the others, compared with the old rule.
    let callers_of = |target: &str| {
        let out = handle_inspect(&store, &scope, &inspect_symbol(target, 8_192)).unwrap();
        assert!(!out.truncated);
        let callers = out.data.callers;
        let names = |edges: &[EdgeRecord]| -> BTreeSet<String> {
            edges.iter().map(|e| e.src.clone()).collect()
        };
        let tests = names(&callers.test);
        let mut others = names(&callers.same_pkg);
        others.extend(names(&callers.cross_tree));
        for caller in tests.union(&others) {
            let file = caller.split("::").next().unwrap();
            let symbols = store.symbols_in_file(&scope, file).unwrap();
            // Where the search did not list the caller, its own record decides.
            let old = is_test_by_ranked_search(&store, &scope, caller)
                .unwrap_or_else(|| symbols.iter().any(|s| s.id == *caller && s.is_test));
            assert_eq!(tests.contains(caller), old, "{caller}");
        }
        let covering: BTreeSet<String> = out
            .data
            .tests
            .into_iter()
            .filter_map(|t| t.symbol)
            .collect();
        assert_eq!(covering, tests, "`tests` of {target}");
        (tests, others)
    };
    let set =
        |names: &[&str]| -> BTreeSet<String> { names.iter().map(|n| (*n).to_string()).collect() };

    assert_eq!(
        callers_of("src/lib.rs::run"),
        (
            set(&["src/lib.rs::runs", "src/swap.rs::first"]),
            set(&["src/lib.rs::go", "src/swap.rs::second"])
        )
    );
    assert_eq!(
        callers_of("src/core.py::charge"),
        (
            set(&["src/checks.py::test_inline"]),
            // The import statement of `src/checks.py` is an edge of the file.
            set(&["src/checks.py", "src/checks.py::plain", "src/core.py::pay"])
        )
    );

    // An uncommitted edit counts, and the indexed rows of the edited file do not.
    wt.write_file("src/swap.rs", second);
    assert_eq!(
        callers_of("src/lib.rs::run"),
        (
            set(&["src/lib.rs::runs", "src/swap.rs::second"]),
            set(&["src/lib.rs::go", "src/swap.rs::first"])
        )
    );
}

// ===========================================================================
// 10. Names, outlines and find
// ===========================================================================

/// The files committed in a worktree and indexed.
fn indexed(
    tag: &str,
    files: &[(&str, &str)],
) -> (TempGitWorktree, WorktreeScope, SqliteIndexStore) {
    let wt = TempGitWorktree::new(tag);
    for (path, content) in files {
        wt.write_file(path, content);
    }
    wt.commit_all("base");
    let common = std::fs::canonicalize(wt.path().join(".git")).unwrap();
    let scope = WorktreeScope::new(common.to_string_lossy(), wt.path().to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(common.join("intel-cache"));
    store.sync(&scope, false).unwrap();
    (wt, scope, store)
}

fn inspect_op(operation: InspectOperation, target: &str) -> InspectParams {
    InspectParams {
        target: target.into(),
        operation,
        budget_tokens: Some(8_192),
        ..InspectParams::default()
    }
}

const BOARD_GO: &str = "// Package store keeps the board.\n//\n// It is durable.\npackage store\n\n// DB is the store.\ntype DB struct{}\n\n// PollBoard reads the board once.\n//\n// Details follow.\nfunc (d *DB) PollBoard() {}\n\nfunc (d *DB) Close() {}\n\ntype File struct{}\n\nfunc (f *File) Close() {}\n\nfunc init() {}\n\nfunc init() {}\n";
const BOARD_TEST_GO: &str = "package store\n\ntype memDB struct{}\n\nfunc (m *memDB) PollBoard() {}\n\nfunc (m *memDB) Close() {}\n\nfunc helper() {}\n";
const SERVER_RS: &str = "//! Serves tools.\n\n/// A server.\npub struct Server;\n\nimpl Server {\n    /// Runs one tool.\n    #[inline]\n    pub fn execute_tool(&self) {}\n}\n\npub trait Run {\n    fn run(&self);\n}\n\nimpl Run for Server {\n    fn run(&self) {}\n}\n\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn runs() {}\n}\n";
const JSON_PY: &str = "\"\"\"Canonical JSON.\n\nOne rule per line.\n\"\"\"\n\n\nclass Writer:\n    \"\"\"Writes it.\"\"\"\n\n    def dump(self, value):\n        \"\"\"Dump the value.\n\n        Sorted.\n        \"\"\"\n        return {\"tool_name\": value}\n";

// verifies: AIRA-430
#[test]
fn every_id_that_an_outline_prints_names_that_symbol() {
    let files = [
        ("internal/store/board.go", BOARD_GO),
        ("internal/store/board_test.go", BOARD_TEST_GO),
        ("crates/server/src/lib.rs", SERVER_RS),
        ("lib/json.py", JSON_PY),
    ];
    let (_wt, scope, store) = indexed("outline-ids", &files);
    let mut seen = 0;
    for (path, _) in files {
        let single = handle_inspect(&store, &scope, &inspect_op(InspectOperation::Outline, path));
        let mut params = inspect_op(InspectOperation::Outline, "");
        params.targets = vec![path.into()];
        let batch = handle_inspect(&store, &scope, &params).unwrap().data.batch;
        let single = single.unwrap().data.symbols;
        assert_eq!(batch[0].result.as_ref().unwrap().symbols, single);
        for printed in single {
            for target in [
                printed.id.clone(),
                format!("{path}:{}-{}", printed.start_line, printed.end_line),
            ] {
                let named = inspect_op(InspectOperation::Symbol, &target);
                let named = handle_inspect(&store, &scope, &named).unwrap().data;
                let found: Vec<_> = named
                    .symbols
                    .iter()
                    .map(|s| (&s.id, s.start_line))
                    .collect();
                assert_eq!(found, [(&printed.id, printed.start_line)], "{target}");
                assert_eq!(named.slices[0].start_line, printed.start_line);
                seen += 1;
            }
        }
    }
    assert!(seen > 40, "{seen}");
}

// verifies: AIRA-430
#[test]
fn a_name_is_one_symbol_or_a_refusal_with_the_candidates() {
    let files = [
        ("internal/store/board.go", BOARD_GO),
        ("internal/a_test.go", BOARD_TEST_GO),
        ("crates/server/src/lib.rs", SERVER_RS),
    ];
    let (_wt, scope, store) = indexed("names", &files);
    let symbol = |target: &str| {
        let params = inspect_op(InspectOperation::Symbol, target);
        handle_inspect(&store, &scope, &params).map(|out| {
            let ids = out.data.symbols.iter().map(|s| s.id.clone());
            ids.collect::<Vec<_>>().join(" ")
        })
    };
    // The method of the test double sorts first, and does not count.
    for name in [
        "PollBoard",
        "DB.PollBoard",
        "DB::PollBoard",
        "internal/store/board.go:12",
    ] {
        let found = symbol(name).unwrap();
        assert_eq!(found, "internal/store/board.go::DB.PollBoard", "{name}");
    }
    assert_eq!(
        symbol("memDB.PollBoard").unwrap(),
        "internal/a_test.go::memDB.PollBoard"
    );
    assert_eq!(symbol("helper").unwrap(), "internal/a_test.go::helper");
    let tool = "crates/server/src/lib.rs::Server::execute_tool";
    for name in [
        "Server.execute_tool",
        "crates/server/src/lib.rs::Server.execute_tool",
    ] {
        assert_eq!(symbol(name).unwrap(), tool, "{name}");
    }

    let refused = symbol("Close").unwrap_err();
    assert_eq!(refused.aira_code(), codes::E_SELECTOR_AMBIGUOUS);
    let refused = refused.to_string();
    let lines: Vec<&str> = refused.lines().skip(1).collect();
    assert_eq!(
        lines,
        [
            "internal/store/board.go:14 method DB.Close",
            "internal/store/board.go:18 method File.Close",
            "internal/a_test.go:7 method memDB.Close",
        ]
    );

    // Similar names are offered, never taken.
    let missing = symbol("PollBoards").unwrap_err();
    assert_eq!(missing.aira_code(), codes::E_NOT_FOUND);
    let missing = missing.to_string();
    assert!(
        missing.contains("internal/store/board.go:12 method DB.PollBoard"),
        "{missing}"
    );
    assert!(missing.lines().count() <= 6, "{missing}");
    let missing = symbol("internal/store/bord.go").unwrap_err();
    assert_eq!(missing.aira_code(), codes::E_NOT_FOUND);
    assert!(
        missing.to_string().contains("internal/store/board.go"),
        "{missing}"
    );

    // Lines in a function name it only as what is around them; the lines are what is read.
    let params = inspect_op(InspectOperation::Symbol, "internal/store/board.go:1-3");
    let out = handle_inspect(&store, &scope, &params).unwrap().data;
    assert_eq!((out.slices[0].start_line, out.slices[0].end_line), (1, 3));
    assert!(out.symbols.is_empty());

    // Lines that are not one symbol are read as asked, not as the symbols in them.
    let params = inspect_op(InspectOperation::Symbol, "internal/store/board.go:9-14");
    let out = handle_inspect(&store, &scope, &params).unwrap().data;
    let slices: Vec<_> = out
        .slices
        .iter()
        .map(|s| (s.start_line, s.end_line))
        .collect();
    assert_eq!((slices, out.symbols.len()), (vec![(9, 14)], 2));
    for (lines, count) in [("13", 1), ("999", 1), ("1-3", 0), ("12", 0)] {
        let target = format!("internal/store/board.go:{lines}");
        let params = inspect_op(InspectOperation::Symbol, &target);
        let out = handle_inspect(&store, &scope, &params).unwrap().data;
        let named = out.warnings.iter().filter(|w| w.contains("names nothing"));
        assert_eq!(named.count(), count, "{target}: {:?}", out.warnings);
    }

    // The other operation that takes names has the same rule.
    let preflight = |target: &str| {
        let params = ImpactParams {
            operation: ImpactOperation::Preflight,
            targets: Some(vec!["DB.PollBoard".into(), target.into()]),
            base: Some("HEAD".into()),
            checkers: None,
            path: None,
            selector: None,
            budget_tokens: None,
            scope_dir: None,
        };
        handle_impact(&store, &scope, &params)
            .unwrap()
            .data
            .preflight
            .unwrap()
    };
    let report = preflight("Close");
    assert_eq!(report.unresolved_targets, ["Close"]);
    assert_eq!(report.changed_paths, ["internal/store/board.go"]);
    assert!(report
        .warnings
        .iter()
        .any(|w| w.contains("board.go:18 method File.Close")));
    assert_eq!(preflight("PollBoards").unresolved_targets, ["PollBoards"]);
    for (targets, code) in [
        (vec!["Close"], codes::E_SELECTOR_AMBIGUOUS),
        (vec!["Close", "PollBoards"], codes::E_NOT_FOUND),
    ] {
        let params = ImpactParams {
            targets: Some(targets.into_iter().map(String::from).collect()),
            base: Some("HEAD".into()),
            ..impact_params(ImpactOperation::Preflight)
        };
        let refused = handle_impact(&store, &scope, &params).unwrap_err();
        assert_eq!(refused.aira_code(), code, "{refused}");
    }
}

// verifies: AIRA-430
#[test]
fn an_excluded_path_is_reported_and_never_returned() {
    let files = [
        (
            "src/a.go",
            "package a\n\nfunc Shared() {}\n\nvar k = \"the_key\"\n",
        ),
        (
            "gen/b.go",
            "package b\n\nfunc Shared() {}\n\nfunc OnlyThere() {}\n\nvar k = \"the_key\"\n",
        ),
        ("docs/private.md", "# Private\n\nSet \"the_key\".\n"),
        ("docs/public.md", "# Public\n"),
    ];
    // The files are indexed first, and excluded later.
    let (wt, scope, store) = indexed("excluded", &files);
    let config = r#"{"schema": 2, "intel": {"exclude_globs": ["gen/**", "docs/private.md"]}}"#;
    wt.write_file(".aira/config", config);
    let run =
        |operation, target: &str| handle_inspect(&store, &scope, &inspect_op(operation, target));
    for operation in [
        InspectOperation::Outline,
        InspectOperation::Symbol,
        InspectOperation::Target,
    ] {
        for target in ["gen/b.go", "gen", "gen/b.go::Shared", "gen/b.go:3"] {
            let refused = run(operation, target).unwrap_err();
            assert_eq!(refused.aira_code(), codes::E_NOT_FOUND, "{target}");
            assert!(
                refused.to_string().contains("is excluded"),
                "{target}: {refused}"
            );
        }
    }
    let shared = run(InspectOperation::Symbol, "Shared").unwrap().data;
    assert_eq!(shared.symbols[0].file, "src/a.go");
    let missing = run(InspectOperation::Symbol, "OnlyThere").unwrap_err();
    assert!(!missing.to_string().contains("gen/b.go"), "{missing}");
    for pattern in ["shared", "\"the_key\""] {
        let hits = run(InspectOperation::Find, pattern).unwrap().data.matches;
        assert_eq!(hits.len(), 1, "{hits:?}");
        assert!(hits[0].starts_with("src/a.go:"), "{hits:?}");
    }
    for path in ["gen", "gen/*.go", "docs/private.md"] {
        let mut inside = inspect_op(InspectOperation::Find, "\"the_key\"");
        inside.path = Some(path.into());
        let refused = handle_inspect(&store, &scope, &inside).unwrap_err();
        assert!(refused.to_string().contains("is excluded"), "{refused}");
    }
    let docs = run(InspectOperation::Outline, "docs").unwrap().data.entries;
    assert_eq!(docs.len(), 1, "{docs:?}");
    let root = run(InspectOperation::Outline, ".").unwrap().data;
    assert!(root.entries.iter().all(|e| !e.path.starts_with("gen")));
    assert!(root.entries.iter().any(|e| e.path == "src/a.go"));
}

// verifies: AIRA-430
#[test]
fn an_outline_shows_the_docs_and_gives_them_up_before_symbols() {
    let files = [
        ("internal/store/board.go", BOARD_GO),
        ("crates/server/src/lib.rs", SERVER_RS),
        ("lib/json.py", JSON_PY),
    ];
    let (wt, scope, store) = indexed("outline-docs", &files);
    let outline = |target: &str, budget: u32| {
        let mut params = inspect_op(InspectOperation::Outline, target);
        params.budget_tokens = Some(budget);
        handle_inspect(&store, &scope, &params).unwrap()
    };
    let doc_of = |out: &intel_proto::InspectResult, name: &str| {
        let sym = out.symbols.iter().find(|s| s.name == name).unwrap();
        sym.doc.clone().unwrap_or_default()
    };
    let go = outline(files[0].0, 8_192);
    assert!(!go.truncated, "{:?}", go.data.warnings);
    let own = go.data.doc.as_deref();
    assert_eq!(
        own,
        Some("Package store keeps the board.\n\nIt is durable.")
    );
    assert_eq!(
        doc_of(&go.data, "PollBoard"),
        "PollBoard reads the board once."
    );
    assert_eq!(doc_of(&go.data, "init"), "");
    let rust = outline(files[1].0, 8_192).data;
    assert_eq!(rust.doc.as_deref(), Some("Serves tools."));
    assert_eq!(doc_of(&rust, "execute_tool"), "Runs one tool.");
    let python = outline(files[2].0, 8_192).data;
    assert_eq!(
        python.doc.as_deref(),
        Some("Canonical JSON.\n\nOne rule per line.")
    );
    assert_eq!(doc_of(&python, "Writer"), "Writes it.");
    assert_eq!(doc_of(&python, "dump"), "Dump the value.");

    // An uncommitted edit counts, also for the lines the docs are read from.
    wt.write_file(files[2].0, &format!("\"\"\"Edited.\"\"\"\n\n\n{JSON_PY}"));
    let python = outline(files[2].0, 8_192).data;
    assert_eq!(python.doc.as_deref(), Some("Edited."));
    assert_eq!(doc_of(&python, "dump"), "Dump the value.");

    let mut long = String::from("package long\n");
    for i in 0..12 {
        long += &format!("\n// F{i} {}\nfunc F{i}() {{}}\n", "says much ".repeat(20));
    }
    wt.write_file("long.go", &long);
    for (budget, doc_len, count) in [(8_192, 200, 12), (1_200, 80, 12), (700, 0, 12), (420, 0, 4)] {
        let out = outline("long.go", budget);
        assert!(reply_bytes(&out) <= budget as usize * 4, "{budget}");
        assert!(
            out.data.symbols.len() >= count,
            "{budget}: {}",
            out.data.symbols.len()
        );
        let longest = doc_of(&out.data, "F1").len();
        assert!(
            (doc_len / 2..=doc_len + 10).contains(&longest),
            "{budget}: {longest}"
        );
        assert_eq!(out.truncated, budget < 8_192);
        assert_eq!(out.data.warnings.is_empty(), !out.truncated);
    }
}

// verifies: AIRA-430
#[test]
fn a_directory_outline_lists_its_files_or_says_how_many_it_left_out() {
    let mut files = vec![
        (
            "pkg/doc.go".to_string(),
            "// Package pkg is the top.\npackage pkg\n".to_string(),
        ),
        (
            "pkg/a.go".into(),
            "package pkg\n\ntype T struct{}\n\nfunc Run() {}\n\nfunc quiet() {}\n".into(),
        ),
        (
            "pkg/a_test.go".into(),
            "package pkg\n\nfunc TestRun() {}\n".into(),
        ),
        ("pkg/README.md".into(), "# How it works\n".into()),
        (
            "pkg/sub/doc.go".into(),
            "// Package sub is below.\npackage sub\n".into(),
        ),
        ("pkgother/x.go".into(), "package pkgother\n".into()),
        (
            "pkg/gone.go".into(),
            "package pkg\n\nfunc Gone() {}\n".into(),
        ),
        ("pkg/old.go".into(), "package pkg\n\nfunc Old() {}\n".into()),
        (
            "pkg/shape.rs".into(),
            "struct Quiet;\n\n#[derive(Debug, Clone)]\n#[serde(tag = \"]\")]\npub struct Shape;\n"
                .into(),
        ),
        ("pkg/empty.py".into(), String::new()),
    ];
    for i in 0..60 {
        files.push((
            format!("pkg/sub/deep/file_{i:02}.go"),
            format!("package deep\n\nfunc F{i}() {{}}\n"),
        ));
    }
    let files: Vec<(&str, &str)> = files.iter().map(|(p, c)| (&**p, &**c)).collect();
    let (wt, scope, store) = indexed("outline-dir", &files);
    wt.write_file("pkg/new.go", "package pkg\n\nfunc New() {}\n");
    wt.write_file("pkg/old.go", "package pkg\n\nfunc Edited() {}\n");
    std::fs::remove_file(wt.path().join("pkg/gone.go")).unwrap();
    // The index holds no files of this type, so a new one is not listed either.
    wt.write_file("pkg/new.dat", "1 2 3\n");
    let outline = |target: &str, budget: u32| {
        let mut params = inspect_op(InspectOperation::Outline, target);
        params.budget_tokens = Some(budget);
        let out = handle_inspect(&store, &scope, &params).unwrap();
        assert!(
            reply_bytes(&out) <= budget as usize * 4,
            "{budget}: {:?}",
            out.data.warnings
        );
        out
    };
    let all = outline("pkg/", 8_192);
    assert!(!all.truncated, "{:?}", all.data.warnings);
    let paths: Vec<&str> = all.data.entries.iter().map(|e| e.path.as_str()).collect();
    assert_eq!(paths.len(), 69);
    assert_eq!(
        &paths[..6],
        [
            "pkg/a.go",
            "pkg/doc.go",
            "pkg/empty.py",
            "pkg/new.go",
            "pkg/old.go",
            "pkg/shape.rs"
        ]
    );
    assert_eq!(&paths[67..], ["pkg/README.md", "pkg/a_test.go"]);
    let entry = |out: &intel_proto::InspectResult, path: &str| {
        out.entries.iter().find(|e| e.path == path).unwrap().clone()
    };
    assert_eq!(
        entry(&all.data, "pkg/a.go").symbols.as_deref(),
        Some("T, Run, quiet")
    );
    assert_eq!(
        entry(&all.data, "pkg/old.go").symbols.as_deref(),
        Some("Edited")
    );
    assert_eq!(
        entry(&all.data, "pkg/shape.rs").symbols.as_deref(),
        Some("Shape, Quiet")
    );
    let empty = outline("pkg/empty.py", 2_000);
    assert!(empty.data.warnings.is_empty(), "{:?}", empty.data.warnings);
    assert_eq!(
        entry(&all.data, "pkg/doc.go").doc.as_deref(),
        Some("Package pkg is the top.")
    );
    assert_eq!(
        entry(&all.data, "pkg/README.md").doc.as_deref(),
        Some("How it works")
    );

    let some = outline("pkg", 900);
    assert!(some.truncated);
    let deep = entry(&some.data, "pkg/sub/deep/");
    assert_eq!(deep.files, Some(60));
    assert!(some
        .data
        .warnings
        .iter()
        .any(|w| w.starts_with("60 files in 1 sub")));
    let top = outline("pkg", 430);
    let sub = entry(&top.data, "pkg/sub/");
    assert_eq!(
        (sub.files, sub.doc.as_deref()),
        (Some(61), Some("Package sub is below."))
    );

    // Not even the names of the files fit.
    let few = outline("pkg/sub/deep", 500);
    assert!(few.truncated);
    let left = 60 - few.data.entries.len();
    assert!((1..60).contains(&left));
    let said = format!("{left} more files are left out");
    assert!(few.data.warnings.contains(&said), "{:?}", few.data.warnings);

    // Files in a listed subdirectory and files that are left out are counted apart.
    let many: Vec<(String, String)> = (0..40)
        .map(|i| (format!("top/d{i:02}/a.go"), "package a\n".to_string()))
        .collect();
    for (path, content) in &many {
        wt.write_file(path, content);
    }
    let few = outline("top", 500);
    let shown = few.data.entries.len();
    assert!((1..40).contains(&shown), "{shown}");
    let said = [
        format!("{shown} files in {shown} subdirectories are not listed"),
        format!("{} more files are left out", 40 - shown),
    ];
    for said in said {
        let mut warnings = few.data.warnings.iter();
        assert!(
            warnings.any(|w| w.starts_with(&said)),
            "{said}: {:?}",
            few.data.warnings
        );
    }

    // A bare name that is also a directory is refused, with the symbols of that name.
    wt.write_file("other.go", "package other\n\nfunc pkg() {}\n");
    let refused = || {
        let target = inspect_op(InspectOperation::Target, "pkg");
        let refused = handle_inspect(&store, &scope, &target).unwrap_err();
        assert_eq!(refused.aira_code(), codes::E_ARGUMENT_INVALID);
        refused.to_string()
    };
    assert!(refused().contains("other.go:3 function pkg"));
    wt.write_file("other2.go", "package other\n\nfunc pkg() {}\n");
    assert!(refused().contains("other2.go:3 function pkg"));
}

// verifies: AIRA-430
#[test]
fn find_lists_symbols_and_strings() {
    let files = [
        ("cmd/hook.go", "package main\n\nfunc runMsgHookCheck() {}\n\ntype Hook struct {\n\tName string `json:\"tool_name,omitempty\"`\n}\n\nfunc (h *Hook) Fire() {}\n"),
        ("cmd/hook_test.go", "package main\n\nfunc TestHook() { use(\"tool_name\") }\n"),
        ("lib/json.py", JSON_PY),
        ("docs/hooks.md", "# Hooks\n\nSet \"tool_name\", not `tool_name`.\n"),
        ("web/hook.json", "{\"tool_name\": 1, \"other_tool_name\": 2}\n"),
        ("lib/old.py", "def old_probe():\n    return \"old_key\"\n"),
        ("lib/gone.py", "def gone_probe():\n    return \"old_key\"\n"),
    ];
    let (wt, scope, store) = indexed("find", &files);
    let find = |pattern: &str, kinds: Option<Vec<SymbolKind>>, path: Option<&str>| {
        let mut params = inspect_op(InspectOperation::Find, pattern);
        params.kinds = kinds;
        params.path = path.map(String::from);
        handle_inspect(&store, &scope, &params)
    };
    let hits = |pattern: &str| find(pattern, None, None).unwrap().data.matches;
    assert_eq!(
        hits("hook"),
        [
            "cmd/hook.go:5 struct Hook | type Hook struct",
            "cmd/hook.go:3 function runMsgHookCheck | func runMsgHookCheck() {}",
            "cmd/hook.go:9 method Hook.Fire | func (h *Hook) Fire() {}",
            "cmd/hook_test.go:3 function TestHook | func TestHook() { use(\"tool_name\") }",
        ]
    );
    assert_eq!(hits("^run.*check$").len(), 1);
    let methods = find("hook", Some(vec![SymbolKind::Method]), None).unwrap();
    assert_eq!(methods.data.matches.len(), 1);
    assert!(!methods.truncated);

    let place = |hit: &String| hit.split(" | ").next().unwrap().to_string();
    let strings = hits("\"tool_name\"");
    assert_eq!(
        strings.iter().map(place).collect::<Vec<_>>(),
        [
            "cmd/hook.go:6 string in Hook",
            "lib/json.py:15 string in Writer.dump",
            "web/hook.json:1 string",
            "docs/hooks.md:3 string",
            "cmd/hook_test.go:3 string in TestHook",
        ]
    );
    assert!(strings[1].ends_with("| return {\"tool_name\": value}"));
    for (path, count) in [
        ("cmd", 2),
        ("lib/json.py", 1),
        ("**/*.json", 1),
        ("cmd/*.go", 2),
    ] {
        let found = find("\"tool_name\"", None, Some(path))
            .unwrap()
            .data
            .matches;
        assert_eq!(found.len(), count, "{path}: {found:?}");
    }
    assert_eq!(
        find("hook", None, Some("cmd/hook.go"))
            .unwrap()
            .data
            .matches
            .len(),
        3
    );
    // A glob is checked like a path, and is one of the names in it.
    let absolute = format!("{}/cmd/*_test.go", scope.worktree_dir);
    let found = find("hook", None, Some(&absolute)).unwrap().data.matches;
    assert_eq!(found.len(), 1, "{found:?}");
    for (path, code) in [
        ("/etc/*", codes::E_ARGUMENT_INVALID),
        ("/*.go", codes::E_ARGUMENT_INVALID),
        ("../other/*.go", codes::E_ARGUMENT_INVALID),
        ("cmd/*/../../../x", codes::E_ARGUMENT_INVALID),
        ("no_such_dir/*.go", codes::E_NOT_FOUND),
    ] {
        for pattern in ["hook", "\"tool_name\""] {
            let refused = find(pattern, None, Some(path)).unwrap_err();
            assert_eq!(refused.aira_code(), code, "{path}: {refused}");
        }
    }

    // The rows and lines of an edited or deleted file are gone, and its new ones come once.
    assert_eq!((hits("_probe").len(), hits("\"old_key\"").len()), (2, 2));
    wt.write_file(
        "lib/old.py",
        "\n\ndef new_probe():\n    return \"old_key\"\n",
    );
    std::fs::remove_file(wt.path().join("lib/gone.py")).unwrap();
    assert_eq!(
        hits("_probe"),
        ["lib/old.py:3 function new_probe | def new_probe()"]
    );
    assert_eq!(
        hits("\"old_key\""),
        ["lib/old.py:4 string in new_probe | return \"old_key\""]
    );

    // Edits and new files count; a secret file and a secret value do not come out.
    let secret = format!("sk-{}", "a1B2".repeat(10));
    wt.write_file(
        "new.py",
        &format!("def hooked():\n    return (\"tool_name\", \"{secret}\")\n"),
    );
    // The signature of a constant is its source line, value included.
    wt.write_file("probe.py", &format!("PROBE_VALUE = \"{secret}\"\n"));
    wt.write_file(
        "probe.go",
        &format!("package main\n\nconst probeValue = \"{secret}\"\n"),
    );
    let probes = hits("probe_?value");
    assert_eq!(probes.len(), 2, "{probes:?}");
    for hit in &probes {
        assert!(
            hit.contains(" = ") && hit.contains("REDACTED") && !hit.contains(&secret),
            "{hit}"
        );
    }
    wt.write_file(".env", "X=\"tool_name\"\n");
    assert!(hits("hooked")[0].starts_with("new.py:1 function hooked"));
    let strings = hits("\"tool_name\"");
    assert!(strings
        .iter()
        .any(|hit| hit.starts_with("new.py:2 string in hooked")));
    assert!(strings
        .iter()
        .all(|hit| !hit.starts_with(".env") && !hit.contains(&secret)));

    let nothing = find("no_such_name", None, None).unwrap();
    assert!(nothing.data.matches.is_empty() && nothing.data.warnings.len() == 1);
    for (pattern, kinds) in [
        ("(", None),
        ("\"a\"", Some(vec![SymbolKind::Method])),
        // Git reads a pattern of two lines as two patterns.
        ("\"tool_name\nhook\"", None),
    ] {
        let refused = find(pattern, kinds, None).unwrap_err();
        assert_eq!(refused.aira_code(), codes::E_ARGUMENT_INVALID);
    }

    let mut many = String::from("package many\n");
    for i in 0..300 {
        many += &format!("\nfunc Many{i}() {{}}\n");
    }
    wt.write_file("many.go", &many);
    let mut params = inspect_op(InspectOperation::Find, "many");
    params.budget_tokens = Some(1_000);
    let out = handle_inspect(&store, &scope, &params).unwrap();
    assert!(out.truncated && reply_bytes(&out) <= 4_000);
    let shown = out.data.matches.len();
    let said = format!(
        "{shown} of 300 matches are listed; {} are left out",
        300 - shown
    );
    assert!(
        shown > 50 && out.data.warnings.contains(&said),
        "{:?}",
        out.data.warnings
    );
}

// verifies: AIRA-430
#[test]
fn a_ledger_lookup_without_a_ledger_says_so() {
    let entry = (
        "docs/decisions/entries/DL-547.md",
        "# DL-547\n\nWe decided.\n",
    );
    let (_wt, scope, store) = indexed("no-ledger", &[entry]);
    let params = DocsParams {
        operation: DocsOperation::Ledger,
        path: None,
        section: None,
        ids: Some(vec!["DL-547".into()]),
        query: None,
        budget_tokens: None,
        scope_dir: None,
    };
    let refused = handle_docs(&store, &scope, &params).unwrap_err();
    assert_eq!(refused.aira_code(), codes::E_NOT_FOUND);
    let refused = refused.to_string();
    assert!(
        refused.contains("no `store`") && refused.contains(entry.0),
        "{refused}"
    );
}
