//! Comprehensive hermetic integration tests for `intel-tools`:
//! - `PluginRunner` (JSON-stdio framing, blob-SHA caching, dirty bypass, timeouts, errors)
//! - `handle_inspect` (tri-state honesty, outline, symbol slicing, caller grouping,
//!   transitive test/helper/fixture closure, citations, test commands, commits, budget)
//! - `handle_docs` (section, toc, ledger + schema + citations + dead warnings, weighted
//!   search + retired down-ranking, read-only index_hint)
//! - `handle_impact` (preflight + plugin merge + citation diff, diff_diagnostics + merge-base
//!   blob cache, pr_snapshot + conflict hunks, query_structured TOML/JSON/JSONL)

use std::collections::{BTreeMap, HashMap};
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicU64, Ordering};

use intel_proto::{
    codes, edge_kind, json_tokens, CommitRecord, DocSection, DocsOperation, DocsParams,
    EdgeConfidence, EdgeRecord, ImpactOperation, ImpactParams, ImpactPluginInput, IndexState,
    InspectOperation, InspectParams, LedgerRecord, LogParserPluginInput, SourceSlice, SymbolKind,
    SymbolRecord, MAX_INSPECT_BATCH,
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
fn plugin_runner_caching_and_dirty_bypass() {
    let wt = TempGitWorktree::new("plugin-cache");
    wt.write_file("affected.toml", "tier = \"v1\"\n");
    wt.write_file("src/a.py", "def a():\n    pass\n");
    wt.write_file(
        "scripts/impact.py",
        r#"import json, sys, pathlib
req = json.loads(sys.stdin.read())
cnt_file = pathlib.Path(req["worktree_dir"]) / ".plugin_runs"
n = int(cnt_file.read_text()) + 1 if cnt_file.exists() else 1
cnt_file.write_text(str(n))
tier = (pathlib.Path(req["worktree_dir"]) / "affected.toml").read_text().strip()
print(json.dumps({"suites": [f"run {n}"], "review_tier": tier}))
"#,
    );
    wt.write_file(".gitignore", ".plugin_runs\n");
    wt.commit_all("initial plugin setup");

    let runner = PluginRunner::new(5_000);
    let argv = vec!["python3".to_string(), "scripts/impact.py".to_string()];
    let input = ImpactPluginInput {
        worktree_dir: wt.path().to_string_lossy().into_owned(),
        paths: vec!["src/a.py".to_string()],
        base_sha: None,
    };

    // 1st run: clean worktree -> executes plugin and caches by blob SHA.
    let r1 = runner.run_impact(wt.path(), &argv, &input).expect("run 1");
    assert!(!r1.from_cache);
    assert!(!r1.cache_bypassed_dirty);
    assert_eq!(r1.value.suites, ["run 1"]);
    assert_eq!(runner.cache_len(), 1);

    // 2nd run: still clean -> hits cache, subprocess NOT re-executed.
    let r2 = runner.run_impact(wt.path(), &argv, &input).expect("run 2");
    assert!(r2.from_cache);
    assert!(!r2.cache_bypassed_dirty);
    let runs_after_2 = std::fs::read_to_string(wt.path().join(".plugin_runs")).unwrap();
    assert_eq!(runs_after_2, "1");

    // 3rd run: dirty `affected.toml` -> automatically bypasses cache!
    wt.write_file("affected.toml", "tier = \"v2-dirty\"\n");
    let r3 = runner.run_impact(wt.path(), &argv, &input).expect("run 3");
    assert!(!r3.from_cache);
    assert!(r3.cache_bypassed_dirty);
    assert_eq!(r3.value.review_tier.as_deref(), Some("tier = \"v2-dirty\""));
    let runs_after_3 = std::fs::read_to_string(wt.path().join(".plugin_runs")).unwrap();
    assert_eq!(runs_after_3, "2");

    // 4th run: commit `affected.toml` -> new blob SHA -> misses once, then caches cleanly!
    wt.commit_all("update affected.toml");
    let r4 = runner.run_impact(wt.path(), &argv, &input).expect("run 4");
    assert!(!r4.from_cache);
    assert!(!r4.cache_bypassed_dirty);
    let r5 = runner.run_impact(wt.path(), &argv, &input).expect("run 5");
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
        operation: InspectOperation::Explain,
        names: None,
        kinds: None,
        path: None,
        include_slices: None,
        as_text: false,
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
fn inspect_symbol_and_outline_mask_secrets_and_cite() {
    let wt = TempGitWorktree::new("inspect-full");
    wt.write_file(
        "services/auth/core.py",
        "# covers: VR-207, VR-208\n# verifies: AIRA-10\ndef verify_token(tok):\n    secret = 'AKIA1234567890ABCDEF'\n    return bool(tok) and secret != ''\n\ndef helper_fn():\n    return 42\n",
    );
    wt.commit_all("c1");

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

    let scope = wt.scope();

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
            as_text: false,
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
            as_text: false,
            budget_tokens: Some(500),
            scope_dir: None,
        },
    )
    .expect("inspect outline");
    assert_eq!(outline_out.data.symbols.len(), 2);
    assert!(outline_out.data.slices.is_empty());
    assert_eq!(outline_out.data.covers_ids, vec!["VR-207", "VR-208"]);
    assert_eq!(outline_out.data.verifies_ids, vec!["AIRA-10"]);

    // D. Tight `budget_tokens` enforces truncation + drill-down warning
    let tight = handle_inspect(
        &store,
        &scope,
        &InspectParams {
            target: "services/auth/core.py".into(),
            targets: Vec::new(),
            operation: InspectOperation::Explain,
            names: None,
            kinds: None,
            path: None,
            include_slices: Some(true),
            as_text: false,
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
            operation: InspectOperation::Outline,
            names: None,
            kinds: None,
            path: None,
            include_slices: Some(false),
            as_text: false,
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
            operation: InspectOperation::Explain,
            names: None,
            kinds: None,
            path: None,
            include_slices: None,
            as_text: false,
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
            operation: InspectOperation::Explain,
            names: None,
            kinds: None,
            path: None,
            include_slices: None,
            as_text: false,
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
            operation: InspectOperation::Explain,
            names: None,
            kinds: None,
            path: None,
            include_slices: None,
            as_text: false,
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
            operation: InspectOperation::Explain,
            names: None,
            kinds: None,
            path: None,
            include_slices: Some(true),
            as_text: false,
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
                as_text: false,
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
            operation: InspectOperation::Outline,
            names: None,
            kinds: None,
            path: None,
            include_slices: Some(false),
            as_text: false,
            budget_tokens: Some(1000),
            scope_dir: None,
        },
    )
    .expect("mid-path .. inside worktree");
    assert_eq!(mid_insp.data.symbols.len(), 3);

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
fn v31_compact_batch_outline_and_docs_search() {
    let wt = TempGitWorktree::new("v31-inspect-compact");
    wt.write_file(
        "crates/board/src/state.rs",
        "pub struct BoardState {\n    pub nets: usize,\n}\npub fn validate_net(\n    a: usize,\n    b: usize,\n) -> bool {\n    a == b\n}\n",
    );
    wt.commit_all("init");

    let mut store = MockIndexStore::ready();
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

    store.add_symbol(rs_sym);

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
            as_text: false,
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
    for op in [InspectOperation::Outline, InspectOperation::Explain] {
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
                as_text: false,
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

    for op in [InspectOperation::Outline, InspectOperation::Symbol] {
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
                as_text: false,
                budget_tokens: Some(800),
                scope_dir: None,
            },
        )
        .expect("inspect safe auth.py");
        assert_eq!(
            out.data.symbols[0].signature.as_deref(),
            Some("def connect(password=default_password, auth_token=fallback_token):")
        );
        if op == InspectOperation::Symbol {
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
                operation: InspectOperation::Outline,
                names: None,
                kinds: None,
                path: None,
                include_slices: Some(true),
                as_text: false,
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
    wt.write_file("src/busy.py", "def busy():\n    pass\n");
    wt.commit_all("base");
    let mut store = MockIndexStore::ready();
    let function = SymbolKind::Function;
    store.add_symbol(make_sym(
        "src/busy.py",
        "busy",
        function,
        "python",
        1,
        2,
        false,
    ));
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
    let wide = (0..3).map(commit).collect();
    let path = ".aira/entries/VR-1.md";
    store.commits_by_path.insert(path.into(), wide);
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
    for (lines, note) in [("13", Some("is blank")), ("1-3", None), ("12", None)] {
        let target = format!("internal/store/board.go:{lines}");
        let params = inspect_op(InspectOperation::Symbol, &target);
        let out = handle_inspect(&store, &scope, &params).unwrap().data;
        assert_eq!(out.warnings.len(), note.iter().len(), "{target}");
        let said = out.warnings.iter().zip(note);
        assert!(said.clone().all(|(w, note)| w.contains(note)), "{out:?}");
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
    // A blank pattern excludes nothing and is not counted.
    let config = r#"{"schema": 2, "intel": {"exclude_globs": ["gen/**", " ", "docs/private.md"]}}"#;
    wt.write_file(".aira/config", config);
    let run =
        |operation, target: &str| handle_inspect(&store, &scope, &inspect_op(operation, target));
    for operation in [
        InspectOperation::Outline,
        InspectOperation::Symbol,
        InspectOperation::Explain,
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
    // A list of places says that the excluded paths were not searched.
    for operation in [
        InspectOperation::Refs,
        InspectOperation::Tests,
        InspectOperation::Explain,
    ] {
        let head = &run(operation, "Shared").unwrap().data.sections[0];
        assert_eq!(
            head.lines[2], "paths matching 2 exclude patterns not searched",
            "{head:?}"
        );
    }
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
    // Only blank patterns: nothing is excluded, and the head says nothing of it.
    wt.write_file(
        ".aira/config",
        r#"{"schema": 2, "intel": {"exclude_globs": [""]}}"#,
    );
    let head = &run(InspectOperation::Refs, "OnlyThere")
        .unwrap()
        .data
        .sections[0];
    assert_eq!(head.lines.len(), 2, "{head:?}");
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

    // As text, the entries are lines, and the notes say the same.
    let mut params = inspect_op(InspectOperation::Outline, "top");
    params.budget_tokens = Some(300);
    params.as_text = true;
    let few = handle_inspect(&store, &scope, &params).unwrap();
    assert!(few.truncated);
    let text = few.data.text.as_str();
    let shown = text.lines().filter(|line| line.starts_with("top/")).count();
    assert!((1..40).contains(&shown), "{text}");
    for said in [
        format!("note: cut in `entries`: {shown} of 40 lines are shown"),
        format!("note: {shown} files in {shown} subdirectories are not listed"),
        format!("note: {} more files are left out", 40 - shown),
    ] {
        assert!(text.contains(&said), "{said}: {text}");
    }
    params.budget_tokens = Some(500);
    let all = handle_inspect(&store, &scope, &params).unwrap();
    let text = all.data.text.as_str();
    assert!(!text.contains("more files are left out"), "{text}");
    assert!(
        text.contains("note: 40 files in 40 subdirectories"),
        "{text}"
    );

    // A bare name that is also a directory is refused, with the symbols of that name.
    wt.write_file("other.go", "package other\n\nfunc pkg() {}\n");
    let refused = || {
        let target = inspect_op(InspectOperation::Refs, "pkg");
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
    params.as_text = true;
    let out = handle_inspect(&store, &scope, &params).unwrap();
    let text = out.data.text.as_str();
    assert!(
        out.truncated && text.contains("note: cut in `matches`: "),
        "{text}"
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

// ===========================================================================
// 11. Explain, refs, tests and text replies
// ===========================================================================

/// The beginning of the one title for the places that are not known to use a symbol.
const OTHERS: &str = "other places with this name";
const OTHERS_IN_TESTS: &str = "other places in tests with this name";

/// The lines of the section whose title begins with `title`; none if it is not there.
fn lines_in<'a>(data: &'a intel_proto::InspectResult, title: &str) -> Vec<&'a str> {
    let own = data.sections.iter().find(|s| s.title.starts_with(title));
    own.map_or(Vec::new(), |s| s.lines.iter().map(String::as_str).collect())
}

/// The same without the source line.
fn places<'a>(data: &'a intel_proto::InspectResult, title: &str) -> Vec<&'a str> {
    let place = |line: &'a str| line.split(" | ").next().unwrap();
    lines_in(data, title).into_iter().map(place).collect()
}

const TOOL_RS: &str = "//! Tools.\n\n/// A tool.\n///\n/// It has a name.\npub enum Tool {\n    Inspect,\n    Docs { page: u32 },\n}\n\nimpl Tool {\n    /// Its name.\n    pub fn label(&self) -> &str {\n        match self {\n            Self::Inspect => \"inspect\",\n            Self::Docs { .. } => \"docs\",\n        }\n    }\n}\n";
const SERVE_RS: &str = "use crate::tool::Tool;\n\npub struct Label;\n\nimpl Label {\n    pub fn label(&self) {}\n}\n\npub fn serve(tool: Tool, l: Label) {\n    match tool {\n        Tool::Inspect => {}\n        _ => {}\n    }\n    tool.label();\n    l.label();\n    // Tool in a comment.\n}\n\nfn pick() -> Tool {\n    Tool::Docs { page: 1 }\n}\n\nfn twice(x: X) {\n    x.label();\n}\n\n#[cfg(test)]\nmod tests {\n    use super::*;\n\n    #[test]\n    fn picks() {\n        assert!(matches!(pick(), Tool::Docs { .. }));\n    }\n}\n";

// verifies: AIRA-433
#[test]
fn refs_of_an_enum_list_each_match_with_its_wildcard_arm() {
    let files = [
        ("app/src/tool.rs", TOOL_RS),
        ("app/src/serve.rs", SERVE_RS),
        (
            "app/src/lib.rs",
            "pub mod serve;\npub mod tool;\npub use tool::Tool;\n",
        ),
        ("app/other.toml", "kind = \"Tool\"\n"),
        ("app/src/side.rs", "pub enum Side {\n    Left,\n}\npub enum Way {\n    To(Side),\n    On,\n}\npub fn turn(w: Way) {\n    match w {\n        Way::To(Side::Left) => {}\n        Way::On => {}\n        _ => {}\n    }\n}\npub fn back(w: Way) {\n    match w {\n        Way::To(Side::Left) => {}\n        Way::To(_) => {}\n        Way::On => {}\n    }\n}\npub enum Deep {\n    In(Box<Deep>),\n    End,\n}\npub fn deep(d: Deep) {\n    match d {\n        Deep::In(box Deep::End) => {}\n        Deep::In(_) => {}\n        Deep::End => {}\n    }\n}\n"),
        ("cmd/run.go", "package cmd\n\ntype Kind int\n\nconst (\n\tSTART Kind = iota\n\tEND\n)\n\nfunc Run(k Kind) {\n\tswitch k {\n\tcase START:\n\tcase END:\n\t}\n}\n"),
    ];
    let (_wt, scope, store) = indexed("refs-enum", &files);
    let run = |operation, target: &str| {
        let out = handle_inspect(&store, &scope, &inspect_op(operation, target)).unwrap();
        assert!(!out.truncated, "{:?}", out.data.warnings);
        out.data
    };
    let refs = run(InspectOperation::Refs, "Tool");
    // The place, and what the lists rest on.
    assert_eq!(
        refs.sections[0].lines,
        [
            "app/src/tool.rs:6 enum Tool",
            "uses are matched from the text of imports and paths, no compiler; a rare layout can list a place wrongly or leave a real use under other places with this name",
        ]
    );
    assert_eq!(
        lines_in(&refs, "match (2)"),
        [
            "app/src/serve.rs:10 match in serve | 2 arms, wildcard arm at line 12",
            "app/src/tool.rs:14 match in Tool::label | 2 arms, wildcard not established",
        ]
    );
    assert_eq!(
        lines_in(&refs, "construct (1)"),
        ["app/src/serve.rs:20 construct in pick | Tool::Docs { page: 1 }"]
    );
    assert_eq!(
        places(&refs, "type (3)"),
        [
            "app/src/serve.rs:9 type in serve",
            "app/src/serve.rs:19 type in pick",
            "app/src/tool.rs:11 type in impl Tool",
        ]
    );
    assert_eq!(
        places(&refs, "import (2)"),
        ["app/src/lib.rs:3 import", "app/src/serve.rs:1 import"]
    );
    assert_eq!(
        places(&refs, "uses in tests (1)"),
        ["app/src/serve.rs:33 match in picks"]
    );
    // Of a constant the arm is listed, and a match on something else has the arms of the type.
    let refs = run(InspectOperation::Refs, "END");
    assert_eq!(
        lines_in(&refs, "match"),
        ["cmd/run.go:13 match in Run | case END:"]
    );
    let refs = run(InspectOperation::Refs, "Side");
    assert_eq!(
        lines_in(&refs, "match"),
        [
            "app/src/side.rs:9 match in turn | 3 arms, wildcard arm at line 12, named at line 10",
            "app/src/side.rs:16 match in back | 3 arms, wildcard not established, named at line 17",
        ]
    );
    // One match is one line, also if the type is in and around a pattern.
    let refs = run(InspectOperation::Refs, "Deep");
    assert_eq!(
        lines_in(&refs, "match"),
        ["app/src/side.rs:27 match in deep | 3 arms, wildcard not established"]
    );
    let refs = run(InspectOperation::Refs, "Tool");
    let mentions = lines_in(&refs, "in comments");
    assert_eq!(mentions, ["app/other.toml:1", "app/src/serve.rs:16"]);

    // A variant and a field are no symbols of the index, but they have uses.
    for name in [
        "Docs",
        "Tool.Docs",
        "Tool::Docs",
        "app/src/tool.rs::Tool.Docs",
    ] {
        let refs = run(InspectOperation::Refs, name);
        assert_eq!(
            refs.sections[0].lines[0],
            "app/src/tool.rs:8 member Tool::Docs"
        );
        assert_eq!(
            places(&refs, "construct"),
            ["app/src/serve.rs:20 construct in pick"]
        );
        assert_eq!(
            places(&refs, "match"),
            ["app/src/tool.rs:16 match in Tool::label"]
        );
    }
    let refs = run(InspectOperation::Refs, "page");
    assert_eq!(
        places(&refs, "field"),
        ["app/src/serve.rs:20 field in pick"]
    );

    // Two types have this method. The place that names neither is not decided.
    let refs = run(InspectOperation::Refs, "Tool.label");
    assert_eq!(
        places(&refs, OTHERS),
        [
            "app/src/serve.rs:14 call in serve",
            "app/src/serve.rs:15 call in serve",
            "app/src/serve.rs:24 call in twice",
        ]
    );
    assert_eq!(lines_in(&refs, "other definitions"), ["app/src/serve.rs:6"]);

    let refused = handle_inspect(
        &store,
        &scope,
        &inspect_op(InspectOperation::Refs, "Tool.Missing"),
    );
    assert_eq!(refused.unwrap_err().aira_code(), codes::E_NOT_FOUND);
    let file = inspect_op(InspectOperation::Refs, "app/src/tool.rs");
    let refused = handle_inspect(&store, &scope, &file).unwrap_err();
    assert_eq!(refused.aira_code(), codes::E_ARGUMENT_INVALID);
}

// verifies: AIRA-433
#[test]
fn refs_tell_what_only_has_the_same_name() {
    let store_py = "class Store:\n    limit: int = 3\n\n    def load(self):\n        return self.limit\n\n    def again(self):\n        return self.load()\n\n\ndef load(path):\n    return path\n";
    let files = [
        ("app/store.py", store_py),
        ("app/__init__.py", "from app.store import load\n"),
        ("app/a.py", "from app.store import Store, load as read\nimport json\n\n\ndef one(path):\n    json.load(path)\n    return read(path)\n\n\ndef two(s: Store):\n    return s.load()\n"),
        ("app/b.py", "from app import load\nfrom lib.other import load as other\n\n\ndef three(x):\n    other(x)\n    x.load()\n    return load(x)\n\n\ndef four(load):\n    return load(1)\n"),
        ("lib/other.py", "def load(x):\n    return x\n"),
        (
            "app/view.js",
            "export function mount() {\n  return {\n    destroy() {},\n  };\n}\n\nexport function close(view) {\n  view.destroy();\n}\n",
        ),
    ];
    let (_wt, scope, store) = indexed("refs-names", &files);
    let run = |target: &str| {
        let params = inspect_op(InspectOperation::Refs, target);
        handle_inspect(&store, &scope, &params).unwrap().data
    };
    let refs = run("app/store.py::load");
    assert_eq!(
        places(&refs, "call"),
        ["app/a.py:7 call in one", "app/b.py:8 call in three"]
    );
    assert_eq!(
        places(&refs, "import"),
        [
            "app/__init__.py:1 import",
            "app/a.py:1 import",
            "app/b.py:1 import"
        ]
    );
    // What `s` and `x` are is not known. Calls and imports come first.
    assert_eq!(
        places(&refs, OTHERS),
        [
            "app/a.py:6 call in one",
            "app/a.py:11 call in two",
            "app/b.py:6 call in three",
            "app/b.py:7 call in three",
            "app/store.py:8 call in Store.again",
            "app/b.py:2 import",
            "app/b.py:11 name in four",
            "app/b.py:12 name in four",
        ]
    );
    // Without exclusions the head is the place and what the lists rest on.
    assert_eq!(refs.sections[0].lines.len(), 2, "{:?}", refs.sections[0]);
    let refs = run("Store.load");
    assert_eq!(
        places(&refs, "call"),
        ["app/store.py:8 call in Store.again"]
    );
    // `json.load` is not of this project; what `s` and `x` are is not known, nor what the package
    // `app` hands on.
    assert_eq!(
        places(&refs, OTHERS),
        [
            "app/a.py:6 call in one",
            "app/a.py:7 call in one",
            "app/a.py:11 call in two",
            "app/b.py:6 call in three",
            "app/b.py:7 call in three",
            "app/b.py:8 call in three",
            "app/__init__.py:1 import",
            "app/a.py:1 import",
            "app/b.py:1 import",
            "app/b.py:2 import",
            "app/b.py:11 name in four",
            "app/b.py:12 name in four",
        ]
    );
    // A method of an object without a name: a call can mean it.
    assert_eq!(
        places(&run("destroy"), OTHERS),
        ["app/view.js:8 call in close"]
    );
    assert_eq!(
        places(&run("limit"), "field"),
        ["app/store.py:5 field in Store.load"]
    );
}

// verifies: AIRA-433
#[test]
fn refs_keep_languages_apart_and_rank_imports_with_calls() {
    let files = [
        ("app/store.py", "def load(path):\n    return path\n"),
        // A script beside a Python file of the same stem: its import names the stem.
        (
            "app/view.ts",
            "import { load } from './store';\n\nexport function show(p: string) {\n  return load(p);\n}\n",
        ),
        (
            "app/b.py",
            "from lib.other import load as other\n\n\ndef three(x):\n    f = x.load\n    return other(f)\n",
        ),
        ("lib/other.py", "def load(x):\n    return x\n"),
    ];
    let (_wt, scope, store) = indexed("refs-languages", &files);
    let params = inspect_op(InspectOperation::Refs, "app/store.py::load");
    let refs = handle_inspect(&store, &scope, &params).unwrap().data;
    // The script's import of `./store` does not reach the Python file.
    for kind in ["call", "import"] {
        assert!(
            places(&refs, kind).is_empty(),
            "{kind}: {:?}",
            refs.sections
        );
    }
    // Calls and imports come before the other kinds of place.
    assert_eq!(
        places(&refs, OTHERS),
        [
            "app/b.py:6 call in three",
            "app/view.ts:4 call in show",
            "app/b.py:1 import",
            "app/view.ts:1 import",
            "app/b.py:5 field in three",
        ],
        "{:?}",
        refs.sections
    );
}

// verifies: AIRA-433
#[test]
fn a_method_named_key_is_not_a_key_file() {
    let files = [
        (
            "app/store.py",
            "class Store:\n    def key(self):\n        return 1\n",
        ),
        ("tls/private.key", "KEY\n"),
        ("root.key", "KEY\n"),
    ];
    let (_wt, scope, store) = indexed("key-method", &files);
    let run = |target: &str| {
        handle_inspect(
            &store,
            &scope,
            &inspect_op(InspectOperation::Symbol, target),
        )
    };
    // The bare `Type.method` form is the one the guide teaches.
    for method in [
        "app/store.py::Store.key",
        "app/store.py::key",
        "Store.key",
        "key",
    ] {
        let found = run(method).unwrap_or_else(|e| panic!("{method}: {e}")).data;
        assert_eq!(
            found.symbols[0].name, "key",
            "{method}: {:?}",
            found.symbols
        );
    }
    // No file `Store.key` exists, so this is a name that is not found, not a refused file.
    let absent = run("Store.key::x").unwrap_err();
    assert_eq!(absent.aira_code(), codes::E_NOT_FOUND, "{absent}");
    // A real key file is refused in every form, with or without a directory.
    for secret in [
        "tls/private.key",
        "tls/private.key:1",
        "tls/private.key::KEY",
        "root.key",
        "root.key:1",
    ] {
        let refused = run(secret).unwrap_err();
        assert_eq!(
            refused.aira_code(),
            codes::E_ARGUMENT_INVALID,
            "{secret}: {refused}"
        );
    }
}

// verifies: AIRA-433
#[test]
fn explain_gives_the_doc_the_definition_and_who_uses_it() {
    let backend = "/// Solves linear systems.\n///\n/// Every backend gives the same result.\npub trait Backend {\n    /// Solves once.\n    fn solve(&self) -> f64;\n    fn twice(&self) -> f64 {\n        self.solve() * 2.0\n    }\n}\n\npub struct Cpu;\n\nimpl Backend for Cpu {\n    fn solve(&self) -> f64 {\n        1.0\n    }\n}\n\npub fn run(b: &dyn Backend) -> f64 {\n    b.solve()\n}\n\n#[cfg(test)]\nmod tests {\n    use super::*;\n    struct Fake;\n    impl Backend for Fake {\n        fn solve(&self) -> f64 {\n            0.0\n        }\n    }\n    #[test]\n    fn solves() {\n        run(&Fake);\n    }\n}\n";
    let go = "package a\n\n// Runner runs.\ntype Runner interface {\n\tRun() error\n\tStop()\n}\n\ntype Job struct{}\n\nfunc (j *Job) Run() error { return nil }\nfunc (j *Job) Stop()      {}\n\ntype Half struct{}\n\nfunc (h *Half) Run() error { return nil }\n";
    let gpu = "use la::Backend;\n\npub struct Gpu<T>(T);\n\nimpl<T> Backend for Gpu<T> {\n    fn solve(&self) -> f64 {\n        2.0\n    }\n}\n";
    let python = "\"\"\"Canonical JSON.\n\nNever change a profile.\n\"\"\"\n\n\nclass Profile:\n    \"\"\"A profile.\n\n    It is fixed.\n    \"\"\"\n\n    size: int = 1\n\n    def dump(self, x):\n        \"\"\"Dumps.\"\"\"\n        return x\n\n\nBASE = Profile()\n";
    let files = [
        ("la/src/lib.rs", backend),
        ("gpu/src/lib.rs", gpu),
        (
            "gpu/Cargo.toml",
            "[package]\nname = \"gpu\"\n[dependencies]\nla = { path = \"../la\" }\n",
        ),
        ("a/run.go", go),
        ("lib/canonical.py", python),
    ];
    let (_wt, scope, store) = indexed("explain", &files);
    let run = |target: &str| {
        // It is the default.
        let params = InspectParams {
            target: target.into(),
            ..InspectParams::default()
        };
        let out = handle_inspect(&store, &scope, &params).unwrap();
        assert!(!out.truncated, "{:?}", out.data.warnings);
        out.data
    };
    let data = run("Backend");
    let titles: Vec<&str> = data.sections.iter().map(|s| s.title.as_str()).collect();
    assert_eq!(
        titles,
        [
            "",
            "doc",
            "definition",
            "implemented or extended by (2)",
            "implemented or extended in tests by (1)",
            "other uses, matched by import and name (1)",
            "tests that use it, directly or by one helper, matched by import and name (0)",
        ]
    );
    assert_eq!(
        lines_in(&data, "doc"),
        [
            "Solves linear systems.",
            "",
            "Every backend gives the same result."
        ]
    );
    // Which methods have a default is seen; what they do is not.
    assert_eq!(
        lines_in(&data, "definition"),
        [
            "4: pub trait Backend {",
            "5:     /// Solves once.",
            "6:     fn solve(&self) -> f64;",
            "7:     fn twice(&self) -> f64 {  ... 2 lines",
            "10: }",
        ]
    );
    assert_eq!(
        places(&data, "implemented"),
        [
            "gpu/src/lib.rs:5 implements Gpu",
            "la/src/lib.rs:14 implements Cpu"
        ]
    );
    assert_eq!(
        places(&data, "other uses, matched by import and name"),
        ["la/src/lib.rs:20 type in run"]
    );
    assert_eq!(
        places(&run("a/run.go::Runner"), "implemented by"),
        ["a/run.go:9 struct Job"]
    );

    let data = run("Profile");
    assert_eq!(lines_in(&data, "doc"), ["A profile.", "", "It is fixed."]);
    assert_eq!(
        lines_in(&data, "definition"),
        [
            "7: class Profile:",
            "12: ",
            "13:     size: int = 1",
            "14: ",
            "15:     def dump(self, x):  ... 2 lines",
        ]
    );
    assert_eq!(
        places(&data, "constructed"),
        ["lib/canonical.py:20 construct"]
    );
    let data = run("lib/canonical.py");
    assert_eq!(
        data.doc.as_deref(),
        Some("Canonical JSON.\n\nNever change a profile.")
    );
    assert_eq!(data.symbols.len(), 3);
    let data = run("run");
    assert_eq!(lines_in(&data, "definition").len(), 3);
    let empty = |own: &intel_proto::Section| own.title == "callers, matched by import and name (0)";
    assert!(data.sections.iter().any(empty), "{:?}", data.sections);
}

// verifies: AIRA-433
#[test]
fn tests_are_those_that_call_it_and_not_those_with_a_like_name() {
    let files = [
        ("src/stage.py", "def resume(x):\n    return x\n\n\ndef resume_input(x):\n    return x\n\n\nclass Box:\n    def open(self):\n        pass\n\n\nclass Door:\n    def open(self):\n        pass\n"),
        ("tests/conftest.py", "import pytest\nfrom src.stage import resume_input\n\n\n@pytest.fixture\ndef ready():\n    return resume_input(1)\n"),
        ("tests/test_a.py", "from src.stage import resume, resume_input\n\n\ndef test_input():\n    assert resume_input(1)\n\n\ndef test_other():\n    assert resume(1)\n\n\ndef test_named_resume_input():\n    pass\n\n\ndef check(x):\n    resume_input(x)\n\n\ndef test_by_helper():\n    check(2)\n"),
        ("tests/test_b.py", "def test_fixture(ready):\n    assert ready\n\n\ndef test_open(thing):\n    thing.open()\n"),
        ("tests/test_c.py", "from src.stage import resume_input\n\n\nclass Kit:\n    def feed(self):\n        resume_input(3)\n\n\ndef test_kit():\n    Kit.feed(None)\n\n\ndef test_of_something(thing):\n    thing.feed()\n"),
        ("go/a.go", "package a\n\nfunc Run() {}\n"),
        ("go/a_test.go", "package a\n\nfunc TestRun(t *testing.T) { Run() }\n"),
    ];
    let (_wt, scope, store) = indexed("tests-op", &files);
    let run = |target: &str| {
        let params = inspect_op(InspectOperation::Tests, target);
        handle_inspect(&store, &scope, &params).unwrap().data
    };
    let data = run("resume_input");
    assert_eq!(
        lines_in(&data, "tests that use it"),
        [
            "tests/test_a.py:5 test_input",
            "tests/test_a.py:21 test_by_helper via check",
            "tests/test_b.py:1 test_fixture via ready",
            // `thing.feed()` can be any `feed`.
            "tests/test_c.py:10 test_kit via feed",
        ]
    );
    assert_eq!(
        lines_in(&data, "run them"),
        ["pytest tests/test_a.py tests/test_b.py tests/test_c.py"]
    );
    assert_eq!(
        lines_in(&run("resume"), "tests that use it"),
        ["tests/test_a.py:9 test_other"]
    );
    let data = run("Box.open");
    assert!(lines_in(&data, "tests that use it").is_empty());
    assert_eq!(
        lines_in(&data, OTHERS_IN_TESTS),
        ["tests/test_b.py:6 call in test_open | thing.open()"]
    );
    let data = run("Run");
    assert_eq!(
        lines_in(&data, "tests that use it"),
        ["go/a_test.go:3 TestRun"]
    );
    assert_eq!(lines_in(&data, "run them"), ["go test ./go"]);
}

// verifies: AIRA-429, AIRA-433
#[test]
fn every_reply_fits_its_budget_and_says_what_is_cut() {
    let body: String = (0..26)
        .map(|i| format!("    total += weights[{i}] * \"k{i}\"\n"))
        .collect();
    let mut files = vec![(
        "src/busy.py".to_string(),
        format!("def busy(weights):\n    \"\"\"Adds.\"\"\"\n{body}    return total\n"),
    )];
    for i in 0..60 {
        let caller =
            format!("from src.busy import busy\n\n\ndef use_{i}():\n    return busy([\"{i}\"])\n");
        files.push((format!("src/caller_{i}.py"), caller.clone()));
        files.push((
            format!("tests/test_{i}.py"),
            caller.replace("use_", "test_"),
        ));
    }
    let files: Vec<(&str, &str)> = files.iter().map(|(p, c)| (&**p, &**c)).collect();
    let (_wt, scope, store) = indexed("reply-budget", &files);
    for as_text in [false, true] {
        for operation in [
            InspectOperation::Explain,
            InspectOperation::Refs,
            InspectOperation::Tests,
            InspectOperation::Symbol,
            InspectOperation::Outline,
            InspectOperation::Find,
        ] {
            for budget in [400, 1_000, 2_000, 8_192] {
                let find = operation == InspectOperation::Find;
                let target = if find { "." } else { "src/busy.py::busy" };
                let mut params = inspect_op(operation, target);
                params.budget_tokens = Some(budget);
                params.as_text = as_text;
                let out = handle_inspect(&store, &scope, &params).unwrap();
                let case = format!("{operation:?} at {budget}, text {as_text}");
                let bytes = reply_bytes(&out);
                assert!(bytes <= 4 * budget as usize, "{case}: {bytes} bytes");
                let said = match as_text {
                    true => out.data.text.contains("\nnote: "),
                    false => !out.data.warnings.is_empty(),
                };
                assert_eq!(out.truncated, said, "{case}: {:?}", out.data);
                assert_eq!(out.data.text.is_empty(), !as_text, "{case}");
                if budget == 8_192 && !find {
                    assert!(!out.truncated, "{case}: {:?}", out.data);
                }
                if find {
                    continue;
                }
                params.targets = vec!["src/caller_1.py::use_1".into(), "none.py".into()];
                let out = handle_inspect(&store, &scope, &params).unwrap();
                let bytes = reply_bytes(&out);
                assert!(bytes <= 4 * budget as usize, "batch {case}: {bytes} bytes");
            }
        }
    }
    // A small budget costs the source of places, those in tests first, and then their labels.
    let mut params = inspect_op(InspectOperation::Refs, "busy");
    params.budget_tokens = Some(2_000);
    let refs = handle_inspect(&store, &scope, &params).unwrap().data;
    let calls = lines_in(&refs, "call (60)");
    assert_eq!(calls[0], "src/caller_0.py:5 call in use_0");
    assert_eq!(calls.len(), 60);
    let in_tests = lines_in(&refs, "uses in tests (120)");
    assert_eq!(in_tests[0], "tests/test_0.py:1,5");
}

// verifies: AIRA-433
#[test]
fn text_replies_have_one_shape() {
    let files = [
        (
            "src/a.py",
            "\"\"\"Loads.\"\"\"\n\n\ndef load():\n    \"\"\"Loads it.\"\"\"\n    return 1\n",
        ),
        ("src/b/c.py", "\"\"\"Below.\"\"\"\n"),
    ];
    let (_wt, scope, store) = indexed("text", &files);
    let run = |operation, target: &str, targets: &[&str]| {
        let mut params = inspect_op(operation, target);
        params.as_text = true;
        params.targets = targets.iter().map(|t| t.to_string()).collect();
        let data = handle_inspect(&store, &scope, &params).unwrap().data;
        assert!(data.sections.is_empty() && data.symbols.is_empty() && data.slices.is_empty());
        assert!(data.batch.is_empty() && data.warnings.is_empty() && data.matches.is_empty());
        data.text
    };
    let outline = "src/a.py:\ndoc:\nLoads.\nsymbols (1):\n:4-6 function load | Loads it.\n";
    assert_eq!(run(InspectOperation::Outline, "src/a.py", &[]), outline);
    let source =
        "src/a.py:4-6 load:\n4: def load():\n5:     \"\"\"Loads it.\"\"\"\n6:     return 1\n";
    assert_eq!(run(InspectOperation::Symbol, "load", &[]), source);
    let batch = run(InspectOperation::Symbol, "", &["load", "src/none.py"]);
    let refused = batch.strip_prefix(source).unwrap();
    assert!(
        refused.starts_with("\nE_NOT_FOUND: src/none.py: "),
        "{batch}"
    );
    assert_eq!(
        run(InspectOperation::Outline, "src", &[]),
        "src/a.py | Loads. | load\nsrc/b/c.py | Below.\n"
    );
    assert_eq!(
        run(InspectOperation::Find, "load", &[]),
        "src/a.py:4 function load | def load()\n"
    );
    let blank = run(InspectOperation::Symbol, "src/a.py:2", &[]);
    assert!(blank.contains("note: `src/a.py:2` is blank\n"), "{blank}");
    let past = handle_inspect(
        &store,
        &scope,
        &inspect_op(InspectOperation::Explain, "src/a.py:9"),
    );
    let past = past.unwrap_err();
    assert_eq!(past.aira_code(), codes::E_NOT_FOUND);
    assert!(past.to_string().contains("the file has 6 lines"), "{past}");
}

// verifies: AIRA-433
#[test]
fn listings_use_their_budget_and_admit_lost_detail() {
    let long = "says very much ".repeat(6);
    let mut files: Vec<(String, String)> = (0..12)
        .map(|i| {
            (
                format!("a/f{i}.py"),
                format!("\"\"\"File {i} {long}\"\"\"\n\n\ndef f{i}(argument_{i}):\n    pass\n"),
            )
        })
        .collect();
    files.push(("b/big/x.py".into(), "\"\"\"X.\"\"\"\n".into()));
    for i in 0..80 {
        files.push((format!("b/large/g{i}.py"), "def g():\n    pass\n".into()));
    }
    files.push(("b/small/y.py".into(), "\"\"\"Y.\"\"\"\n".into()));
    let files: Vec<(&str, &str)> = files.iter().map(|(p, c)| (&**p, &**c)).collect();
    let (_wt, scope, store) = indexed("listings", &files);
    let run = |operation, target: &str, budget: u32| {
        let mut params = inspect_op(operation, target);
        params.budget_tokens = Some(budget);
        handle_inspect(&store, &scope, &params).unwrap()
    };
    // All files are there, but not all of their docs.
    let out = run(InspectOperation::Outline, "a", 500);
    assert_eq!(out.data.entries.len(), 12);
    assert!(out.data.entries.iter().all(|e| e.files.is_none()));
    assert!(out.truncated, "{:?}", out.data.warnings);
    assert!(!run(InspectOperation::Outline, "a", 4_000).truncated);
    // All symbols are there, but not all of their source lines.
    let out = run(InspectOperation::Find, "^f", 370);
    assert_eq!(out.data.matches.len(), 12, "{:?}", out.data);
    assert!(out.truncated);
    assert!(!run(InspectOperation::Find, "^f", 4_000).truncated);
    // A directory that does not fit keeps none of the others closed.
    let out = run(InspectOperation::Outline, "b", 800).data;
    let paths: Vec<&str> = out.entries.iter().map(|e| e.path.as_str()).collect();
    assert_eq!(paths, ["b/big/x.py", "b/large/", "b/small/y.py"]);
}

// verifies: AIRA-429, AIRA-433
#[test]
fn a_passed_deadline_gives_the_definition_and_names_what_is_missing() {
    let wt = TempGitWorktree::new("inspect-deadline");
    wt.write_file("src/a.py", "def f():\n    return 41\n");
    wt.commit_all("base");
    let mut store = MockIndexStore::ready();
    let function = SymbolKind::Function;
    store.add_symbol(make_sym("src/a.py", "f", function, "python", 1, 2, false));
    let mut late = 0;
    for lookups in 0..12 {
        store.lookups_left = Some(AtomicU64::new(lookups));
        let params = inspect_op(InspectOperation::Explain, "src/a.py::f");
        match handle_inspect(&store, &wt.scope(), &params) {
            Ok(out) if out.truncated => {
                late += 1;
                assert_eq!(lines_in(&out.data, "definition").len(), 2);
                let missing = "missing or incomplete: uses and tests";
                assert!(out.data.warnings[0].contains(missing), "{:?}", out.data);
            }
            Ok(out) => assert!(!out.data.sections.is_empty()),
            Err(e) => assert_eq!(e.aira_code(), codes::U_INTEL_TIMEOUT),
        }
    }
    assert!(late > 0);
    // In a batch, a target that was not reached is listed as such.
    store.lookups_left = Some(AtomicU64::new(0));
    let mut batch = inspect_op(InspectOperation::Explain, "");
    batch.targets = vec!["f".into()];
    let out = handle_inspect(&store, &wt.scope(), &batch).unwrap();
    assert!(out.truncated && !out.data.batch[0].ok);
    let code = out.data.batch[0].code.as_deref();
    assert_eq!(code, Some(codes::U_INTEL_TIMEOUT));
}

/// Round 8: the store gives an edge of the plugin to every symbol of its name (fastest-ee: 27
/// places of another `StopReason` under `loop.py::StopReason`). The edges are listed under a title
/// that says no more than the name, never among the uses.
// verifies: AIRA-433
#[test]
fn refs_have_the_edges_of_the_plugin() {
    let wt = TempGitWorktree::new("refs-plugin");
    wt.write_file("src/a.py", "def f():\n    return 41\n");
    wt.commit_all("base");
    let mut store = MockIndexStore::ready();
    let function = SymbolKind::Function;
    store.add_symbol(make_sym("src/a.py", "f", function, "python", 1, 2, false));
    for confidence in [EdgeConfidence::Plugin, EdgeConfidence::Ast] {
        store.add_edge(edge("svc/b.py::g", "src/a.py::f", "mesh_calls", confidence));
    }
    for operation in [InspectOperation::Refs, InspectOperation::Explain] {
        let params = inspect_op(operation, "f");
        let out = handle_inspect(&store, &wt.scope(), &params).unwrap().data;
        let plugin = lines_in(&out, "plugin edges to this name (1)");
        assert_eq!(
            plugin,
            ["svc/b.py:1 mesh_calls from svc/b.py::g"],
            "{out:?}"
        );
        for section in &out.sections {
            let has = section
                .lines
                .iter()
                .any(|line| line.starts_with("svc/b.py:1"));
            let title = &section.title;
            assert!(
                !has || title.starts_with("plugin edges to this name"),
                "{title}"
            );
        }
    }
}

// ===========================================================================
// 12. What a name means at a place
// ===========================================================================

/// Calls and imports are first, so that a small budget drops the names, and says so. The text has
/// the same lists as the JSON.
// verifies: AIRA-433
#[test]
fn a_cut_list_of_places_drops_the_less_likely_and_says_so() {
    let mut files = vec![
        (
            "app/run.py".to_string(),
            "class Job:\n    def run(self):\n        pass\n".to_string(),
        ),
        (
            "app/z.py".into(),
            "from app.jobs import Job\n\n\ndef one(job):\n    job.run()\n    Job.run(job)\n".into(),
        ),
    ];
    for i in 0..400 {
        let source = "import subprocess\n\n\ndef f(run):\n    subprocess.run(run)\n";
        files.push((format!("app/a{i:03}.py"), source.into()));
    }
    let files: Vec<(&str, &str)> = files.iter().map(|(p, c)| (&**p, &**c)).collect();
    let (_wt, scope, store) = indexed("cut-places", &files);
    let mut params = inspect_op(InspectOperation::Refs, "Job.run");
    params.budget_tokens = Some(1_000);
    let out = handle_inspect(&store, &scope, &params).unwrap();
    let own = out.data.sections.last().unwrap();
    assert!(own.title.starts_with(OTHERS), "{}", own.title);
    assert_eq!(own.title, "other places with this name (802)");
    assert_eq!(own.lines[0], "app/a000.py:5");
    assert!(own.lines.iter().all(|own| own.ends_with(":5")), "{own:?}");
    assert!(out.truncated);
    let said = [
        format!(
            "cut in `{}`: {} of 801 lines are shown",
            own.title,
            own.lines.len()
        ),
        "output truncated to fit budget_tokens=1000; ask for less or raise it (maximum 8192)"
            .into(),
    ];
    assert_eq!(out.data.warnings, said);

    let mut lists = String::new();
    for section in &out.data.sections {
        if !section.title.is_empty() {
            lists.push_str(&format!("{}:\n", section.title));
        }
        for line in &section.lines {
            lists.push_str(&format!("{line}\n"));
        }
    }
    params.as_text = true;
    let text = handle_inspect(&store, &scope, &params).unwrap().data.text;
    assert_eq!(
        text,
        format!("{lists}note: {}\nnote: {}\n", said[0], said[1])
    );
}

/// Review round 5: a type can use its member through its trait or base class, and these through
/// the type. Nothing here says that such a place is no use.
// verifies: AIRA-433
#[test]
fn a_call_through_a_trait_or_a_base_class_is_not_denied() {
    let traits = |own: [&str; 6]| {
        let [decl, default, body, ufcs, of_type, in_type] = own;
        format!(
            "\
pub trait Store {{
    fn load(&self) -> u32;{decl}
    fn named(&self) -> u32 {{
        self.load(){default}
    }}
}}
pub struct Sqlite;
impl Store for Sqlite {{
    fn load(&self) -> u32 {{ 1 }}{body}
}}
impl Sqlite {{
    fn again(&self) -> u32 {{
        self.load(){in_type}
    }}
}}
fn f(s: &Sqlite, d: &dyn Store) {{
    Store::load(s);{ufcs}
    Sqlite::load(s);{of_type}
    <Sqlite as Store>::load(s); // U
    s.load(); // U
    d.load(); // U
}}
"
        )
    };
    let (used, open, defined) = (" // R", " // U", " // D");
    for (tag, target, own) in [
        (
            "through-trait",
            "Sqlite.load",
            [defined, open, "", open, used, used],
        ),
        (
            "through-type",
            "Store.load",
            ["", used, defined, used, open, open],
        ),
    ] {
        check_marks(tag, target, &[("src/lib.rs", &traits(own))]);
    }

    // No zero stands above the calls without saying that it is of what is established.
    let source = traits([""; 6]);
    let index = indexed("through-explain", &[("src/lib.rs", &source)]);
    for (operation, titles) in [
        (
            InspectOperation::Explain,
            ["tests that use it, directly or by one helper, matched by import and name (0)"; 2],
        ),
        (
            InspectOperation::Refs,
            ["call (2)", "other definitions of the name (1)"],
        ),
        (
            InspectOperation::Tests,
            ["tests that use it, directly or by one helper, matched by import and name (0)"; 2],
        ),
    ] {
        for target in ["Sqlite.load", "Store.load"] {
            let data = listed(&index, operation, target);
            let own: Vec<&str> = data.sections.iter().map(|own| &*own.title).collect();
            for title in titles {
                assert!(own.contains(&title), "{target}: {own:?}");
            }
            for title in own.iter().filter(|title| title.ends_with("(0)")) {
                assert!(title.contains("matched by import and name"), "{title}");
            }
        }
    }

    let python = |own: [&str; 4]| {
        let [base, in_base, sub, in_sub] = own;
        format!(
            "\
class Base:
    def helper(self):{base}
        pass

    def run(self):
        self.helper(){in_base}


class Kind(Base):
    def helper(self):{sub}
        pass

    def again(self):
        self.helper(){in_sub}
        super().helper()  # U
"
        )
    };
    let script = |own: [&str; 4]| {
        let [base, in_base, sub, in_sub] = own;
        format!(
            "\
class Base {{
  helper() {{}}{base}
  run() {{
    this.helper();{in_base}
  }}
}}
class Kind extends Base {{
  helper() {{}}{sub}
  again() {{
    this.helper();{in_sub}
    super.helper(); // U
  }}
}}
"
        )
    };
    for (tag, target, own) in [
        ("through-base", "Kind.helper", ["D", "U", "", "R"]),
        ("through-sub", "Base.helper", ["", "R", "D", "U"]),
    ] {
        let marks = |comment: &str| {
            own.map(|mark| match mark {
                "" => String::new(),
                mark => format!("  {comment} {mark}"),
            })
        };
        let source = python(marks("#").each_ref().map(String::as_str));
        check_marks(&format!("{tag}-py"), target, &[("a.py", &source)]);
        let source = script(marks("//").each_ref().map(String::as_str));
        check_marks(&format!("{tag}-ts"), target, &[("a.ts", &source)]);
    }
}

/// What `operation` lists for `target`, each list by the beginning of its title.
fn listed(
    index: &(TempGitWorktree, WorktreeScope, SqliteIndexStore),
    operation: InspectOperation,
    target: &str,
) -> intel_proto::InspectResult {
    let out = handle_inspect(&index.2, &index.1, &inspect_op(operation, target)).unwrap();
    assert!(!out.truncated, "{:?}", out.data.warnings);
    out.data
}

const QUEUE_A: &str = "pub struct Queue;

impl Queue {
    pub fn new() -> Self {
        Queue
    }
    pub fn push(&mut self, x: u32) {}
    pub fn twice(&mut self) {
        self.push(1);
        Self::push(self, 2);
    }
}

pub fn fill(v: &mut Vec<u32>) {
    let q = Queue::new();
    v.push(7);
    q.push(8);
    Queue::push(q, 9);
}
";
const QUEUE_B: &str = "pub struct Queue;

impl Queue {
    pub fn push(&mut self, x: u32) {
        self.push(3);
    }
}

pub fn fill(q: Queue) {
    q.push(4);
    Queue::push(q, 5);
}
";

/// Review round 1, blockers 1 to 3: a hint is not a resolved use.
// verifies: AIRA-433
#[test]
fn only_a_path_or_self_resolves_a_member() {
    let index = indexed(
        "member-paths",
        &[
            ("Cargo.toml", "[package]\nname = \"fx\"\n"),
            ("src/lib.rs", "pub mod a;\npub mod b;\npub mod c;\n"),
            ("src/a.rs", QUEUE_A),
            ("src/b.rs", QUEUE_B),
            ("src/c.rs", "use crate::{a::Queue, b};\n\npub fn both(q: Queue) {\n    Queue::push(q, 1);\n    b::Queue::push(q, 2);\n}\n\npub struct Seen;\nimpl Seen {\n    pub fn is_empty(&self) -> bool {\n        true\n    }\n}\npub fn seen(s: &Seen, names: Vec<String>) {\n    if !names.is_empty() {}\n}\n"),
            ("tests/queue.rs", "use fx::a::Queue;\n\n#[test]\nfn real_push() {\n    Queue::push(Queue::new(), 1);\n}\n\n#[test]\nfn vec_push_only() {\n    let _ = Queue::new();\n    let mut v = vec![1];\n    v.push(2);\n}\n\n#[test]\nfn b_push() {\n    fx::b::Queue::push(fx::b::Queue, 1);\n}\n\nfn helper(own: &mut Queue) {\n    own.push(3);\n}\n"),
            ("alpha.py", "class Loader:\n    def load(self, x):\n        return x\n\n    def again(self):\n        return self.load(1)\n\n\ndef use(cache: dict):\n    Loader()\n    return cache.load(5)\n"),
            ("beta.py", "import alpha\n\n\nclass Loader:\n    def load(self, x, y):\n        return self.load(1, 2)\n\n\ndef use():\n    return Loader.load(None, 1, 2)\n\n\ndef other():\n    return alpha.Loader.load(None, 1)\n"),
            ("gamma.py", "import alpha\n\n\nclass Loader(alpha.Loader):\n    def run(self):\n        return self.load(3)\n"),
        ],
    );
    let refs = |target: &str| listed(&index, InspectOperation::Refs, target);
    let data = refs("src/a.rs::Queue.push");
    assert_eq!(
        places(&data, "call"),
        [
            "src/a.rs:9 call in Queue::twice",
            "src/a.rs:10 call in Queue::twice",
            "src/a.rs:18 call in fill",
            "src/c.rs:4 call in both",
        ]
    );
    assert_eq!(
        places(&data, OTHERS),
        [
            "src/a.rs:16 call in fill",
            "src/a.rs:17 call in fill",
            "src/b.rs:5 call in Queue::push",
            "src/b.rs:10 call in fill",
            "src/b.rs:11 call in fill",
            "src/c.rs:5 call in both",
            "tests/queue.rs:12 call in vec_push_only",
            "tests/queue.rs:17 call in b_push",
            "tests/queue.rs:21 call in helper",
        ]
    );
    assert_eq!(
        places(&refs("src/b.rs::Queue.push"), "call"),
        [
            "src/b.rs:5 call in Queue::push",
            "src/b.rs:11 call in fill",
            "src/c.rs:5 call in both",
        ]
    );
    // It is the only one of its name, but that does not say what `names` is.
    let data = refs("Seen.is_empty");
    assert!(places(&data, "call").is_empty(), "{:?}", data.sections);
    assert_eq!(places(&data, OTHERS), ["src/c.rs:15 call in seen"]);
    let data = refs("alpha.py::Loader.load");
    assert_eq!(
        places(&data, "call"),
        [
            "alpha.py:6 call in Loader.again",
            "beta.py:14 call in other"
        ]
    );
    // `gamma.Loader` can inherit this one, and nothing says that `beta.Loader` does not.
    assert_eq!(
        places(&data, OTHERS),
        [
            "alpha.py:11 call in use",
            "beta.py:6 call in Loader.load",
            "beta.py:10 call in use",
            "gamma.py:6 call in Loader.run"
        ]
    );

    let data = listed(&index, InspectOperation::Tests, "src/a.rs::Queue.push");
    assert_eq!(
        lines_in(&data, "tests that use it"),
        ["tests/queue.rs:5 real_push"]
    );
    assert_eq!(
        places(&data, OTHERS_IN_TESTS),
        [
            "tests/queue.rs:12 call in vec_push_only",
            "tests/queue.rs:17 call in b_push",
            "tests/queue.rs:21 call in helper",
        ]
    );
    let data = listed(&index, InspectOperation::Explain, "Seen.is_empty");
    let empty = |own: &intel_proto::Section| own.title == "callers, matched by import and name (0)";
    assert!(data.sections.iter().any(empty), "{:?}", data.sections);
    assert_eq!(places(&data, OTHERS), ["src/c.rs:15 call in seen"]);
}

/// A count is of places in each operation, and what is left out of a list says where it is.
// verifies: AIRA-433
#[test]
fn explain_and_refs_count_the_same_places() {
    let python = |own: std::ops::Range<u32>, prefix: &str, call: &str| -> String {
        let one = |n: u32| format!("def {prefix}{n}(x):\n    {call}\n    {call}\n\n\n");
        own.map(one).collect()
    };
    let lone = "class Lone:\n    def only(self):\n        pass\n\n\n";
    let made = python(0..30, "use_", "Lone.only(x)");
    let tests = python(0..30, "test_", "Lone.only(None)");
    let index = indexed(
        "same-count",
        &[
            ("src/lone.py", &format!("{lone}{made}")),
            ("src/other.py", &python(0..30, "far_", "x.only()")),
            (
                "tests/test_lone.py",
                &format!("from src.lone import Lone\n\n\n{tests}"),
            ),
        ],
    );
    let run = |operation, tokens| {
        let mut params = inspect_op(operation, "Lone.only");
        params.budget_tokens = Some(tokens);
        handle_inspect(&index.2, &index.1, &params).unwrap().data
    };
    let explained = run(InspectOperation::Explain, 3000);
    let refs = run(InspectOperation::Refs, 24_000);
    let count = |data: &intel_proto::InspectResult, title: &str| -> usize {
        let mut own = data.sections.iter();
        let own = own.find(|own| own.title.starts_with(title)).unwrap();
        let count = own.title.rsplit(['(', ')']).nth(1).unwrap();
        count.parse().unwrap()
    };
    assert_eq!(count(&explained, "callers, matched by import and name"), 60);
    assert_eq!(count(&refs, "call"), 60);
    assert_eq!(count(&explained, OTHERS), 60);
    assert_eq!(count(&refs, OTHERS), 60);

    let last = |title: &str| *lines_in(&explained, title).last().unwrap();
    let callers = last("callers, matched by import and name");
    assert!(callers.starts_with("and ") && callers.ends_with("more: operation `refs`"));
    let tests = last("tests that use it");
    assert!(tests.starts_with("and ") && tests.ends_with("more: operation `tests`"));
}

/// Review round 2, blocker 2: what is not resolved is in a list of its own, in tests too.
// verifies: AIRA-433
#[test]
fn unresolved_uses_are_apart_in_production_and_in_tests() {
    let index = indexed(
        "sure-lists",
        &[
            ("go/go.mod", "module example.org/fx\n"),
            ("go/a/a.go", "package a\n\ntype Runner interface {\n\tRun() error\n}\n\ntype Real struct{}\n\nfunc (r *Real) Run() error { return nil }\n\nfunc (r *Real) Again() error { return r.Run() }\n\nfunc start(x Runner) { x.Run() }\n"),
            ("go/a/a_test.go", "package a\n\nimport \"testing\"\n\ntype fake struct{}\n\nfunc (f fake) Run() error { return nil }\n\nfunc TestFake(t *testing.T) {\n\tr := fake{}\n\tr.Run()\n}\n\nfunc TestReal(t *testing.T) {\n\t(*Real).Run(nil)\n}\n"),
            ("src/lone.py", "class Lone:\n    def only(self):\n        pass\n\n\ndef use(x):\n    x.only()\n    x.only()\n"),
            ("tests/test_lone.py", "from src.lone import Lone\n\n\ndef test_other(thing):\n    thing.only()\n\n\ndef test_lone():\n    Lone.only(None)\n"),
            ("src/part.py", "def part():\n    pass\n"),
            ("src/more.py", "def part():\n    pass\n"),
            ("src/user.py", "def use():\n    return part()\n"),
        ],
    );
    let refs = |target: &str| listed(&index, InspectOperation::Refs, target);
    let data = refs("Real.Run");
    assert_eq!(places(&data, "call"), ["go/a/a.go:11 call in Real.Again"]);
    assert_eq!(
        places(&data, OTHERS),
        [
            "go/a/a.go:13 call in start",
            "go/a/a_test.go:11 call in TestFake",
            "go/a/a_test.go:15 call in TestReal"
        ]
    );
    let sure = places(&data, "uses in tests");
    assert!(
        sure.iter().all(|line| !line.contains("TestFake")),
        "{sure:?}"
    );
    // Also if nothing else in the project has the name.
    let data = refs("Lone.only");
    assert_eq!(
        places(&data, OTHERS),
        [
            "src/lone.py:7 call in use",
            "src/lone.py:8 call in use",
            "tests/test_lone.py:5 call in test_other"
        ]
    );
    assert_eq!(
        places(&data, "uses in tests"),
        ["tests/test_lone.py:9 call in test_lone"]
    );
    let data = listed(&index, InspectOperation::Explain, "Lone.only");
    assert_eq!(
        places(&data, OTHERS),
        [
            "src/lone.py:7 call in use (2x)",
            "tests/test_lone.py:5 call in test_other"
        ]
    );
    // Nothing says which of two functions this is.
    let data = refs("src/part.py::part");
    assert_eq!(places(&data, OTHERS), ["src/user.py:2 call in use"]);

    let data = listed(&index, InspectOperation::Explain, "go/a/a.go::Runner");
    assert_eq!(places(&data, "implemented by"), ["go/a/a.go:7 struct Real"]);
    assert_eq!(
        places(&data, "implemented in tests by"),
        ["go/a/a_test.go:5 struct fake"]
    );
}

// verifies: AIRA-433
#[test]
fn files_with_secrets_are_not_listed_for_a_name() {
    let index = indexed(
        "secret-files",
        &[
            ("src/a.py", "def rotate():\n    pass\n"),
            ("deploy/.env/run.toml", "job = \"rotate\"\n"),
            ("deploy/run.toml", "job = \"rotate\"\n"),
        ],
    );
    let data = listed(&index, InspectOperation::Refs, "rotate");
    assert_eq!(lines_in(&data, "in comments"), ["deploy/run.toml:1"]);
}

/// Review round 1, blocker 4: a module in a file has its own names.
// verifies: AIRA-433
#[test]
fn explain_keeps_types_of_one_name_in_one_file_apart() {
    let source = "//! Backends.

/// The one outside.
pub trait Backend {
    fn solve(&self) {}
}
pub struct Cpu;
impl Backend for Cpu {
    fn solve(&self) {}
}
pub fn run(b: &dyn Backend) {}

pub mod other {
    /// The one inside.
    pub trait Backend {
        fn name(&self) {}
    }
    pub struct Disk;
    impl Backend for Disk {
        fn name(&self) {}
    }
    impl super::Backend for Disk {
        fn solve(&self) {}
    }
    impl dyn Backend {
        fn extra(&self) {}
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    struct Mock;
    impl Backend for Mock {
        fn solve(&self) {}
    }
    impl other::Backend for Mock {
        fn name(&self) {}
    }
}
";
    let files = [
        ("Cargo.toml", "[package]\nname = \"fx\"\n"),
        ("src/lib.rs", source),
    ];
    let index = indexed("one-file", &files);
    let explain = |target| listed(&index, InspectOperation::Explain, target);
    let data = explain("src/lib.rs:4");
    assert_eq!(
        places(&data, "implemented or extended by"),
        [
            "src/lib.rs:8 implements Cpu",
            "src/lib.rs:22 implements Disk"
        ]
    );
    assert_eq!(
        places(&data, "implemented or extended in tests by"),
        ["src/lib.rs:34 implements Mock"]
    );
    assert_eq!(
        places(&data, "other uses, matched by import and name"),
        ["src/lib.rs:11 type in run"]
    );
    let methods = |data: &intel_proto::InspectResult| {
        let own = lines_in(data, "definition").into_iter();
        own.filter(|l| l.starts_with("methods:")).count()
    };
    assert_eq!(methods(&data), 0, "{:?}", data.sections);
    let data = explain("src/lib.rs:15");
    assert_eq!(
        places(&data, "implemented or extended by"),
        ["src/lib.rs:19 implements Disk"]
    );
    assert_eq!(
        places(&data, "implemented or extended in tests by"),
        ["src/lib.rs:37 implements Mock"]
    );
    assert_eq!(
        places(&data, "other uses, matched by import and name"),
        ["src/lib.rs:25 type in impl dyn Backend"]
    );
    assert_eq!(methods(&data), 0, "{:?}", data.sections);
}

// verifies: AIRA-433
#[test]
fn an_import_leads_to_one_module_and_not_to_every_one_of_its_name() {
    let index = indexed(
        "imports",
        &[
            ("core/Cargo.toml", "[package]\nname = \"fx-core\"\n[dependencies]\nserde = \"1\"\n"),
            ("core/src/lib.rs", "mod load;\npub mod mem;\npub use load::load;\n"),
            ("core/src/load.rs", "pub fn load() {}\n"),
            ("core/src/mem.rs", "pub fn take() {}\n"),
            ("core/src/std_user.rs", "use std::mem;\n\nfn a() {\n    mem::take();\n    serde::take();\n    crate::mem::take();\n}\n"),
            ("app/Cargo.toml", "[package]\nname = \"app\"\n[dependencies]\nfx-core = { workspace = true }\n"),
            ("Cargo.toml", "[workspace]\n[workspace.dependencies]\nfx-core = { path = \"core\" }\n"),
            ("app/src/main.rs", "use fx_core::load as read;\n\nfn main() {\n    read();\n    fx_core::mem::take();\n    fn take() {}\n    take();\n}\n\n#[cfg(test)]\nmod tests {\n    use super::*;\n\n    #[test]\n    fn reads() {\n        read();\n    }\n}\n"),
            ("go/go.mod", "module example.org/fx // the module\n\ngo 1.22\n"),
            ("go/a/a.go", "package a\n\ntype Store struct{}\n\nfunc Open() {}\n"),
            ("go/b/b.go", "package b\n\nimport \"example.org/fx/a\"\n\nfunc Run(s a.Store) {\n\ta.Open()\n}\n\nfunc Not(a Opener) {\n\ta.Open()\n}\n"),
            ("go/c/c.go", "package c\n\nimport \"example.net/a\"\n\nfunc Run() {\n\ta.Open()\n}\n"),
            ("py/json.py", "def dumps(x):\n    return x\n"),
            ("py/__init__.py", ""),
            ("py/app.py", "import json\nfrom . import json as own\nfrom .json import dumps\n\n\ndef a(x):\n    json.dumps(x)\n    own.dumps(x)\n    dumps(x)\n"),
            ("c/a.c", "static int tick(void) { return 1; }\nint used_a(void) { return tick(); }\nint shared(void) { return 1; }\nstatic int lone(void) { return 1; }\n"),
            ("c/b.c", "static int tick(void) { return 2; }\nint used_b(void) { return tick() + shared(); }\nint used_c(void) { return lone(); }\n"),
            ("web/api.ts", "export function poll() {}\nexport default function start() {}\n"),
            ("web/view/a.ts", "import start, { poll as p } from '../api';\nimport * as api from '../api.js';\nimport { poll } from 'other';\n\nexport function a() {\n  p();\n  api.poll();\n  poll();\n  start();\n}\n"),
        ],
    );
    let refs = |target: &str| listed(&index, InspectOperation::Refs, target);
    let calls = |target: &str, expected: &[&str], others: &[&str]| {
        let data = refs(target);
        assert_eq!(places(&data, "call"), expected, "{:?}", data.sections);
        assert_eq!(places(&data, OTHERS), others, "{target}");
    };
    calls(
        "core/src/mem.rs::take",
        &[
            "app/src/main.rs:5 call in main",
            "core/src/std_user.rs:6 call in a",
        ],
        &[
            "app/src/main.rs:7 call in main",
            "core/src/std_user.rs:4 call in a",
            "core/src/std_user.rs:5 call in a",
        ],
    );
    calls(
        "core/src/load.rs::load",
        &["app/src/main.rs:4 call in main"],
        &[],
    );
    calls(
        "go/a/a.go::Open",
        &["go/b/b.go:6 call in Run"],
        // `a` is a variable of an unknown type; the other import is of no package here.
        &["go/b/b.go:10 call in Not", "go/c/c.go:6 call in Run"],
    );
    assert_eq!(
        places(&refs("go/a/a.go::Store"), "type"),
        ["go/b/b.go:5 type in Run"]
    );
    calls(
        "py/json.py::dumps",
        &["py/app.py:8 call in a", "py/app.py:9 call in a"],
        &["py/app.py:7 call in a"],
    );
    calls(
        "web/api.ts::poll",
        &["web/view/a.ts:6 call in a", "web/view/a.ts:7 call in a"],
        &["web/view/a.ts:8 call in a", "web/view/a.ts:3 import"],
    );
    calls(
        "c/a.c::tick",
        &["c/a.c:2 call in used_a"],
        &["c/b.c:2 call in used_b"],
    );
    calls("c/a.c::shared", &["c/b.c:2 call in used_b"], &[]);
    let lone = refs("c/a.c::lone");
    assert!(places(&lone, "call").is_empty(), "{:?}", lone.sections);
    assert_eq!(places(&lone, OTHERS), ["c/b.c:3 call in used_c"]);
    calls("web/api.ts::start", &["web/view/a.ts:9 call in a"], &[]);
    // A module in a file knows by `super::*` what the file imports.
    let data = listed(&index, InspectOperation::Tests, "core/src/load.rs::load");
    assert_eq!(
        lines_in(&data, "tests that use it"),
        ["app/src/main.rs:16 reads"]
    );
}

/// Review round 1, blocker 6: a source line can have a secret beside the name.
// verifies: AIRA-433
#[test]
fn source_lines_of_uses_are_masked() {
    let secret = format!("ghp_{}", "a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8");
    let caller = format!("from lib import send\n\n\ndef go():\n    send(\"{secret}\")\n");
    let test = format!("from lib import send\n\n\ndef test_go():\n    send(\"{secret}\")\n");
    let files = [
        ("lib.py", "def send(key):\n    return key\n"),
        ("caller.py", caller.as_str()),
        ("tests/test_lib.py", test.as_str()),
    ];
    let index = indexed("masked-uses", &files);
    for (operation, title) in [
        (InspectOperation::Refs, "call"),
        (InspectOperation::Refs, "uses in tests"),
        (
            InspectOperation::Explain,
            "callers, matched by import and name",
        ),
    ] {
        let data = listed(&index, operation, "lib.py::send");
        let lines = lines_in(&data, title);
        let line = lines.iter().find(|line| line.contains(":5 ")).unwrap();
        assert!(
            line.contains("| send(") && line.contains("REDACTED"),
            "{line}"
        );
        assert!(
            !serde_json::to_string(&data).unwrap().contains(&secret),
            "{data:?}"
        );
    }
}

/// Review round 1, blocker 7: what `truncated` says is also in the text.
// verifies: AIRA-433
#[test]
fn a_cut_doc_is_said_in_the_text() {
    let source = format!(
        "\"\"\"Long.\n\n{}\"\"\"\n\n\ndef f():\n    pass\n",
        "Many words here.\n".repeat(120)
    );
    let index = indexed("cut-doc", &[("src/a.py", source.as_str())]);
    let run = |operation| {
        let mut params = inspect_op(operation, "src/a.py");
        params.as_text = true;
        handle_inspect(&index.2, &index.1, &params).unwrap()
    };
    let out = run(InspectOperation::Outline);
    assert!(out.truncated);
    let note = "note: the doc of the file is cut to 1200 characters; `explain` gives all of it\n";
    assert!(out.data.text.ends_with(note), "{}", out.data.text);
    let out = run(InspectOperation::Explain);
    assert!(
        !out.truncated && !out.data.text.contains("note:"),
        "{}",
        out.data.text
    );
}

/// pytest gives a test the nearest fixture of the name.
// verifies: AIRA-433
#[test]
fn a_fixture_is_used_by_the_tests_that_can_see_it() {
    let fixture = "import pytest\n\n\n@pytest.fixture\ndef ready():\n    return 1\n";
    let test = "def test_it(ready):\n    assert ready\n";
    let index = indexed(
        "fixtures",
        &[
            ("tests/conftest.py", fixture),
            ("tests/test_top.py", test),
            ("tests/low/conftest.py", fixture),
            ("tests/low/test_low.py", test),
        ],
    );
    for (target, expected) in [
        ("tests/conftest.py::ready", "tests/test_top.py:1 test_it"),
        (
            "tests/low/conftest.py::ready",
            "tests/low/test_low.py:1 test_it",
        ),
    ] {
        let data = listed(&index, InspectOperation::Tests, target);
        assert_eq!(lines_in(&data, "tests that use it"), [expected]);
    }
}

/// The titles of the lists of `refs` that state a use.
const USES: [&str; 10] = [
    "implements",
    "construct",
    "match",
    "call",
    "type",
    "field",
    "value",
    "import",
    "uses outside of tests, matched by import and name",
    "uses in tests",
];

/// Checks each line of the sources that ends in a mark: `R` if the use there is resolved to the
/// target, `U` if it is listed as not established, `D` if it is another definition. No other line
/// may be listed, and no other list.
fn check_marks(tag: &str, target: &str, files: &[(&str, &str)]) {
    let index = indexed(tag, files);
    let mut params = inspect_op(InspectOperation::Refs, target);
    params.budget_tokens = Some(24_000);
    let data = handle_inspect(&index.2, &index.1, &params).unwrap().data;
    let mut found = std::collections::BTreeSet::new();
    for section in data.sections.iter().filter(|own| !own.title.is_empty()) {
        let mark = match section.title.as_str() {
            title if title.starts_with(OTHERS) => 'U',
            title if title.starts_with("other definitions") => 'D',
            title if title.starts_with("in comments") => continue,
            title if USES.contains(&title.split(" (").next().unwrap()) => 'R',
            title => panic!("{tag}: `{title}`"),
        };
        for line in &section.lines {
            let (path, lines) = line.split(' ').next().unwrap().split_once(':').unwrap();
            for line in lines.split(',') {
                found.insert((path.to_string(), line.parse::<usize>().unwrap(), mark));
            }
        }
    }
    let mut expected = std::collections::BTreeSet::new();
    for (path, source) in files {
        for (i, line) in source.lines().enumerate() {
            let mark = line.rsplit_once("//").or(line.rsplit_once('#'));
            if let Some((_, mark @ (" R" | " U" | " D"))) = mark {
                expected.insert((path.to_string(), i + 1, mark.chars().last().unwrap()));
            }
        }
    }
    let show = |own: &std::collections::BTreeSet<(String, usize, char)>| -> Vec<String> {
        let line = |(path, line, mark): &(String, usize, char)| {
            let source = files.iter().find(|own| own.0 == path).unwrap().1;
            format!(
                "{path}:{line} {mark} {}",
                source.lines().nth(line - 1).unwrap().trim()
            )
        };
        own.iter().map(line).collect()
    };
    let (wrong, missing) = (&found - &expected, &expected - &found);
    assert!(
        wrong.is_empty() && missing.is_empty(),
        "{tag}: found {:#?} in place of {:#?}",
        show(&wrong),
        show(&missing)
    );
}

/// Review round 3, blocker 3, and all other ways in which a path can lead somewhere: a use is
/// stated only if it leads to the target. Of no other place anything is said.
// verifies: AIRA-433
#[test]
fn a_rust_use_is_resolved_only_if_the_text_leads_there() {
    let kinds = "\
pub enum Kind { A, B }
impl Kind {
    pub fn run(&self) {}
    fn again(&self) {
        self.run(); // R
        Self::run(self); // R
    }
}
pub struct Other;
impl Other {
    pub fn run(&self) {} // D
    fn again(&self) {
        self.run(); // U
    }
}
pub trait Go {
    fn run(&self); // D
}
pub fn run() {} // D
";
    let shapes = "\
pub type Shape = crate::kinds::Kind;
pub use crate::kinds::Kind as K2;
pub use crate::kinds::Kind;
pub struct Wide;
";
    let user = "\
use crate::kinds::{Go, Kind, Other};
use crate::kinds::Kind as Own;
use crate::shapes::{Kind as Handed, Shape, Wide, K2};
use serde::Thing;
use std::collections::HashMap;
impl Wide {
    fn run(&self) {} // D
    fn again(&self) {
        self.run(); // U
        Wide::run(self); // U
    }
}
fn f<T: Go>(k: Kind, v: T) {
    Kind::run(&k); // R
    Own::run(&k); // R
    crate::kinds::Kind::run(&k); // R
    m!(Kind::run(&k)); // R
    [k].map(Kind::run); // R
    Shape::run(&k); // U
    K2::run(&k); // U
    Handed::run(&k); // R
    crate::shapes::Shape::run(&k); // U
    T::run(&v); // U
    <Kind as Go>::run(&k); // U
    k.run(); // U
    k.inner.run(); // U
    make().run(); // U
    Vec::run(); // U
    unknown::run(); // U
    run(); // U
    Queue { run: 1 }; // U
    Other::run(&Other); // U
    crate::kinds::run(); // U
    Go::run(&v); // U
    Thing::run(); // U
    HashMap::run(); // U
    std::mem::run(); // U
}
fn g(run: u32) { // U
    run; // U
    let x = |run| 1; // U
}
#[run] // U
fn h() {}
";
    let lib = "\
mod core;
pub mod kinds;
pub mod shapes;
pub mod user;
fn f() {
    core::Kind::run(); // R
    alloc::Kind::run(); // U
}
";
    check_marks(
        "leads-rust",
        "src/kinds.rs::Kind.run",
        &[
            (
                "Cargo.toml",
                "[package]\nname = \"fx\"\n[dependencies]\nserde = \"1\"\n",
            ),
            ("src/lib.rs", lib),
            ("src/core.rs", "pub use crate::kinds::Kind;\n"),
            ("src/kinds.rs", kinds),
            ("src/shapes.rs", shapes),
            ("src/user.rs", user),
        ],
    );
    let user = "\
use crate::kinds::Kind::{self, *};
use crate::shapes::{Shape, K2};
fn f(k: Kind) {
    let _ = Kind::First; // R
    let _ = First; // R
    let _ = K2::First; // U
    let _ = Shape::First; // U
    let _ = Side::First; // U
    let _ = k.First; // U
}
enum Side { First } // D
";
    check_marks(
        "leads-variant",
        "src/kinds.rs::Kind.First",
        &[
            ("Cargo.toml", "[package]\nname = \"fx\"\n"),
            (
                "src/lib.rs",
                "pub mod kinds;\npub mod shapes;\npub mod user;\n",
            ),
            ("src/kinds.rs", "pub enum Kind {\n    First,\n}\n"),
            ("src/shapes.rs", shapes),
            ("src/user.rs", user),
        ],
    );
}

/// Review round 7, B: a module that the file of its parent has inline is nearer than a file of its
/// path.
// verifies: AIRA-433
#[test]
fn an_inline_module_is_nearer_than_a_file_of_its_path() {
    let lib = "\
pub mod user;
pub mod kinds {
    pub struct Kind;
    impl Kind {
        pub fn run(&self) {} // D
    }
}
fn f(k: kinds::Kind) {
    kinds::Kind::run(&k); // U
}
";
    let user = "\
use crate::kinds::Kind;
fn f(k: Kind) {
    Kind::run(&k); // U
    crate::kinds::Kind::run(&k); // U
}
";
    let kinds = "pub struct Kind;\nimpl Kind {\n    pub fn run(&self) {}\n}\n";
    check_marks(
        "leads-rust-inline",
        "src/kinds.rs::Kind.run",
        &[
            ("Cargo.toml", "[package]\nname = \"fx\"\n"),
            ("src/lib.rs", lib),
            ("src/kinds.rs", kinds),
            ("src/user.rs", user),
        ],
    );
}

/// Review round 6, blocker 1: a path to a module led to the only definition of the name below it,
/// whatever the module says that the name is.
// verifies: AIRA-433
#[test]
fn a_module_hands_on_only_what_it_imports() {
    let lonely = "pub fn lonely() {}\n";
    let user = |marks: [&str; 2]| {
        format!(
            "use crate::lonely; // {}\n\nfn f() {{\n    lonely(); // {}\n}}\n",
            marks[0], marks[1]
        )
    };
    let manifest =
        "[package]\nname = \"fx\"\n[dependencies]\nserde = \"1\"\nother = { path = \"other\" }\n";
    let mods = "pub mod deep;\nmod d;\nmod e;\n";
    let own = [("R", ""), ("U", " // U")];
    for (tag, import, (mark, at)) in [
        ("other", "pub use serde::lonely;", own[1]),
        ("other-glob", "pub use serde::*;", own[1]),
        ("name", "pub use deep::inner::lonely;", own[0]),
        ("glob", "pub use deep::inner::*;", own[0]),
        ("two-globs", "pub use serde::*;\npub use deep::*;", own[0]),
        ("two-steps", "pub use deep::lonely;", own[0]),
        (
            "second-name",
            "pub use deep::inner::lonely as lone;",
            own[1],
        ),
        ("for-one-name", "pub use other::thing as lonely;", own[1]),
        ("nothing", "", own[1]),
    ] {
        // The import itself leads to the definition or is one more place.
        let at = match tag {
            "second-name" => " // R",
            "other-glob" | "nothing" => "",
            _ if mark == "R" && import.contains("lonely") => " // R",
            _ => at,
        };
        let lib = format!("{mods}{import}{at}\n");
        check_marks(
            &format!("hands-{tag}"),
            "src/deep/inner.rs::lonely",
            &[
                ("Cargo.toml", manifest),
                ("src/lib.rs", &lib),
                (
                    "src/deep/mod.rs",
                    "pub mod inner;\npub use self::inner::*;\n",
                ),
                ("src/deep/inner.rs", lonely),
                ("src/d.rs", &user([mark, mark])),
                ("src/e.rs", "use super::*;\n"),
                ("other/Cargo.toml", "[package]\nname = \"other\"\n"),
                ("other/src/lib.rs", "pub fn thing() {}\n"),
            ],
        );
    }

    // The cases in stoner: a module of another crate, and a helper in the tests of this one.
    let solve =
        "[package]\nname = \"solve\"\n[dependencies]\nfs-output = { path = \"../output\" }\n";
    check_marks(
        "hands-module",
        "solve/src/output/rollup_tests.rs::caveat",
        &[
            ("solve/Cargo.toml", solve),
            ("solve/src/lib.rs", "mod output;\nmod grade;\n"),
            ("solve/src/output/mod.rs", "use fs_output::caveat; // U\nmod rollup_tests;\n"),
            (
                "solve/src/output/rollup_tests.rs",
                "fn caveat() {}\nfn f() {\n    caveat(); // R\n    super::caveat::render(); // U\n}\n",
            ),
            (
                "solve/src/grade.rs",
                "fn f() {\n    crate::output::caveat::render(); // U\n    let _ = crate::output::caveat::Caveat {}; // U\n}\n",
            ),
            ("output/Cargo.toml", "[package]\nname = \"fs-output\"\n"),
            ("output/src/lib.rs", "pub mod caveat; // D\n"),
            ("output/src/caveat.rs", "pub fn render() {}\npub struct Caveat {}\n"),
        ],
    );
    // A module and a function of one name.
    check_marks(
        "hands-both",
        "src/load.rs::load",
        &[
            ("Cargo.toml", manifest),
            ("src/lib.rs", "mod load; // D\npub use load::load; // R\nmod user;\n"),
            ("src/load.rs", "pub fn load() {}\npub fn other() {}\nmacro_rules! load { () => {}; } // D\n"),
            (
                "src/user.rs",
                "use crate::load; // R\nfn f() {\n    load(); // R\n    crate::load(); // R\n    crate::load::load(); // R\n    crate::load::other(); // U\n    load!(); // U\n}\n",
            ),
        ],
    );
    // Only a module and those in it know its private names, and a macro can be in the root.
    let near = "use crate::deep::Fault; // R\npub fn near() {}\nmod low {\n    use super::*;\n    fn f(x: Fault) {} // R\n}\n";
    check_marks(
        "hands-private",
        "src/deep.rs::Fault",
        &[
            ("Cargo.toml", manifest),
            (
                "src/lib.rs",
                "pub mod deep;\nmod near;\nmod user;\nmod last;\n",
            ),
            ("src/deep.rs", "pub struct Fault;\n"),
            ("src/near.rs", near),
            (
                "src/user.rs",
                "use crate::near::*;\nuse serde::*;\nfn f(x: Fault) {} // U\n",
            ),
            (
                "src/last.rs",
                "use serde::*;\nuse crate::deep::*;\nfn f(x: Fault) {} // R\n",
            ),
        ],
    );
    check_marks(
        "hands-macro",
        "src/deep.rs::shout",
        &[
            ("Cargo.toml", manifest),
            ("src/lib.rs", "pub mod deep;\nmod user;\npub fn shout() {} // D\n"),
            (
                "src/deep.rs",
                "#[macro_export]\nmacro_rules! shout {\n    () => {};\n}\nfn f() {\n    shout!(); // R\n}\n",
            ),
            (
                "src/user.rs",
                "fn f() {\n    crate::shout!(); // R\n    crate::shout(); // U\n}\n",
            ),
        ],
    );
    // A program is not the library beside it.
    let program = "fn run() {} // D\nfn main() {\n    run(); // U\n    crate::run(); // U\n    fx::run(); // R\n}\n";
    check_marks(
        "hands-program",
        "src/lib.rs::run",
        &[
            ("Cargo.toml", manifest),
            (
                "src/lib.rs",
                "pub fn run() {}\nfn f() {\n    run(); // R\n}\n",
            ),
            ("src/bin/tool.rs", program),
        ],
    );
    check_marks(
        "hands-main",
        "src/lib.rs::run",
        &[
            ("Cargo.toml", manifest),
            (
                "src/lib.rs",
                "pub fn run() {}\nfn f() {\n    run(); // R\n}\n",
            ),
            (
                "src/main.rs",
                &program.replace("fx::run(); // R", "fx::run(); // U"),
            ),
        ],
    );

    let solo = "def solo():\n    pass\n\n\ndef _low():\n    pass\n";
    for (tag, package, mark, at) in [
        ("other", "from yaml import solo", "U", "  # U"),
        (
            "other-star",
            "from app.sub.mod import *\nfrom yaml import *",
            "U",
            "",
        ),
        ("name", "from app.sub.mod import solo", "R", "  # R"),
        ("near", "from .sub.mod import solo", "R", "  # R"),
        ("star", "from .sub.mod import *", "R", ""),
        ("nothing", "", "U", ""),
    ] {
        let package = format!("{package}{at}\n");
        let user = format!("import app\nfrom app import solo  # {mark}\n\nsolo()  # {mark}\napp.solo()  # {mark}\n");
        check_marks(
            &format!("hands-python-{tag}"),
            "app/sub/mod.py::solo",
            &[
                ("app/__init__.py", &package),
                ("app/sub/__init__.py", ""),
                ("app/sub/mod.py", solo),
                ("user.py", &user),
            ],
        );
    }
    let star = [
        ("app/__init__.py", ""),
        ("app/mod.py", solo),
        ("a.py", "from app.mod import *\n\n_low()  # U\n"),
        ("b.py", "from app.mod import _low  # R\n\n_low()  # R\n"),
    ];
    check_marks("hands-python-low", "app/mod.py::_low", &star);
    check_marks(
        "hands-python-all",
        "app/mod.py::solo",
        &[
            (
                "app/mod.py",
                "__all__ = [\"other\"]\n\n\ndef solo():\n    pass\n",
            ),
            ("a.py", "from app.mod import *\n\nsolo()  # U\n"),
        ],
    );

    let api =
        "export function poll() {}\nexport default function start() {}\nfunction hidden() {}\n";
    for (tag, index, mark, at) in [
        ("name", "export { poll } from './api';", "R", " // U"),
        ("star", "export * from './api';", "R", ""),
        (
            "own",
            "import { poll } from './api';\nexport { poll };",
            "R",
            " // U",
        ),
        ("other", "export { poll } from 'zod';", "U", " // U"),
        (
            "for-one-name",
            "export { start as poll } from './api';",
            "U",
            " // U",
        ),
        (
            "private",
            "import { poll } from './api';\nexport const x = 1;",
            "U",
            "",
        ),
        (
            "two-stars",
            "export * from './api';\nexport * from 'zod';",
            "U",
            "",
        ),
        ("nothing", "", "U", ""),
    ] {
        let index = match tag {
            "own" => "import { poll } from './api'; // R\nexport { poll }; // R\n".to_string(),
            "private" => index.replacen(";\n", "; // R\n", 1),
            _ => format!("{index}{at}\n"),
        };
        let user = format!("import {{ poll }} from './web'; // {mark}\nimport * as web from './web/index';\npoll(); // {mark}\nweb.poll(); // {mark}\n");
        check_marks(
            &format!("hands-script-{tag}"),
            "web/api.ts::poll",
            &[
                ("web/api.ts", api),
                ("web/index.ts", &index),
                ("user.ts", &user),
            ],
        );
    }
    check_marks(
        "hands-script-default",
        "web/api.ts::poll",
        &[
            ("web/api.ts", api),
            ("web/api.test.ts", "function poll() {} // D\npoll(); // U\n"),
            ("a.ts", "import poll from './web/api'; // U\npoll(); // U\n"),
            (
                "b.ts",
                "import * as poll from './web/api'; // U\npoll.poll(); // R\npoll.other(); // U\n",
            ),
        ],
    );
    check_marks(
        "hands-script-start",
        "web/api.ts::start",
        &[
            ("web/api.ts", api),
            (
                "a.ts",
                "import start from './web/api'; // R\nstart(); // R\n",
            ),
            (
                "b.ts",
                "import { start } from './web/api'; // U\nstart(); // U\n",
            ),
        ],
    );
    check_marks(
        "hands-script-hidden",
        "web/api.ts::hidden",
        &[
            ("web/api.ts", api),
            (
                "a.ts",
                "import * as api from './web/api';\napi.hidden(); // U\n",
            ),
        ],
    );

    check_marks(
        "hands-go-package",
        "a/a.go::open",
        &[
            ("go.mod", "module example.org/fx\n"),
            ("a/a.go", "package a\n\nfunc open() {}\n"),
            ("a/b.go", "package a\n\nfunc use() { open() } // R\n"),
            ("a/in_test.go", "package a\n\nfunc use2() { open() } // R\n"),
            (
                "a/out_test.go",
                "package a_test\n\nfunc open() {} // D\n\nfunc use3() { open() } // U\n",
            ),
        ],
    );
}

/// In Rust a field can have the name of a method, and two implementations give one type two
/// methods of one name.
// verifies: AIRA-433
#[test]
fn a_field_is_no_method_and_one_of_several_methods_is_not_known() {
    let kind = |own: [&str; 2]| {
        let [method, field] = own;
        format!(
            "\
pub struct Kind {{
    size: u32,{}
}}
impl Kind {{
    pub fn size(&self) -> u32 {{{}
        self.size{field}
    }}
    fn again(&self) -> u32 {{
        let Kind {{ size }} = self;{field}
        let own = Kind {{ size: 1 }};{field}
        format!(\"{{}}\", self.size);{field}
        let own = Kind::size;{method}
        assert!(self.size() > 1);{method}
        self.size(){method}
    }}
}}
",
            if field == " // R" { "" } else { " // D" },
            if method == " // R" { "" } else { " // D" },
        )
    };
    let (used, open) = (" // R", " // U");
    let own = [("src/lib.rs", kind([used, open]))];
    let own: Vec<(&str, &str)> = own.iter().map(|(p, c)| (*p, &**c)).collect();
    check_marks("key-method", "src/lib.rs:5", &own);

    let fault = "\
pub struct Fault;
impl From<u8> for Fault {
    fn from(x: u8) -> Self { Fault }
}
impl From<u16> for Fault {
    fn from(x: u16) -> Self { Fault } // D
}
impl Fault {
    fn go() {
        Fault::from(1); // U
        Self::from(1); // U
    }
}
";
    check_marks("several", "src/lib.rs:3", &[("src/lib.rs", fault)]);
    let store = |own: [&str; 3]| {
        let [inherent, of_trait, used] = own;
        format!(
            "\
pub struct Disk;
impl Disk {{
    fn load(&self) {{}}{inherent}
    fn go(&self) {{
        self.load();{used}
        Disk::load(self);{used}
    }}
}}
impl Store for Disk {{
    fn load(&self) {{}}{of_trait}
}}
"
        )
    };
    let own = store(["", " // D", " // R"]);
    check_marks("inherent", "src/lib.rs:3", &[("src/lib.rs", &own)]);
    let own = store([" // D", "", " // U"]);
    check_marks("of-trait", "src/lib.rs:10", &[("src/lib.rs", &own)]);

    // The import of one function is not known in another.
    let elsewhere = "\
mod kinds;
fn one() {
    use crate::kinds::Kind;
    Kind::run(); // R
}
fn two() {
    Kind::run(); // U
}
";
    let run = "pub struct Kind;\nimpl Kind {\n    pub fn run() {}\n}\n";
    check_marks(
        "import-elsewhere",
        "src/kinds.rs:3",
        &[("src/lib.rs", elsewhere), ("src/kinds.rs", run)],
    );

    let python = "\
class Kind:
    def size(self):
        pass

    def again(self):
        f(self.size)  # R
        return Kind(size=1)  # U
";
    check_marks("key-python", "Kind.size", &[("a.py", python)]);
    // A module of the standard library, and one of the programs beside it.
    let user = "import select\n\nselect.pick()  # R\n";
    check_marks(
        "far-python",
        "tools/select.py::pick",
        &[
            ("tools/select.py", "def pick():\n    pass\n"),
            ("tools/user.py", user),
            ("lib/user.py", &user.replace("# R", "# U")),
        ],
    );
}

// verifies: AIRA-433
#[test]
fn a_go_use_is_resolved_only_if_the_text_leads_there() {
    let deps = "\
package install

type installDeps struct{}

func newDeps() (installDeps, map[string][]byte, map[string]error) { // R
	return installDeps{}, nil, nil // R
}

func two(installDeps, map[string]error) { // R
	var d installDeps // R
	_ = d
}

func named(installDeps int) { // U
	_ = installDeps // U
}

func call(f func(installDeps int)) { // U
	_ = installDeps{} // R
}
";
    check_marks(
        "leads-go-type",
        "installDeps",
        &[
            ("go.mod", "module example.org/fx\n"),
            ("install/install.go", deps),
        ],
    );
    let a = "\
package a

type Kind struct{}

func (k Kind) Run() {}

func (k Kind) Again() {
	k.Run() // R
	k.next.Run() // U
}

type Other struct{}

func (o Other) Run() {} // D

func (o Other) Again() {
	o.Run() // U
}

func (k Kind) Bound(o Other) {
	run := func(k Other) { k.Run() } // U
	run(o)
	func() { k.Run() }() // R
	for _, k := range others {
		k.Run() // U
	}
	if k := o; ok {
		k.Run() // U
	}
	k.Run() // R
	k := Other{}
	k.Run() // U
}

type Wrap struct{ Kind }

func (w Wrap) Go() {
	w.Run() // U
	w.Kind.Run() // U
}

type Alias = Kind

type Runner interface {
	Run() // D
}

func use(k Kind, r Runner) {
	Kind.Run(k) // R
	Alias.Run(k) // U
	Kind{}.Run() // U
	k.Run() // U
	r.Run() // U
	make().Run() // U
	Other.Run(Other{}) // U
	Runner.Run(r) // U
}
";
    let b = "\
package b

import (
	\"example.net/z\"
	\"example.org/fx/a\"
	q \"example.org/fx/a\"
)

func use(k a.Kind) {
	a.Kind.Run(k) // R
	q.Kind.Run(k) // R
	a.Alias.Run(k) // U
	a.Wrap.Run(k) // U
	z.Kind.Run(k) // U
	Run() // U
	a.Other.Run(k) // U
	z.Run() // U
	Run := 1 // U
	_ = Run // U
}
";
    // A definition in the external test package of the directory is not of the package.
    let outside = "package a_test\n\ntype Kind struct{}\n\nfunc (k Kind) Run() {} // D\n";
    check_marks(
        "leads-go",
        "a/a.go::Kind.Run",
        &[
            ("go.mod", "module example.org/fx\n"),
            ("a/a.go", a),
            ("a/a_test.go", outside),
            ("b/b.go", b),
        ],
    );
    // Without `go.mod` no import path is that of a directory, whatever its end.
    let b = "package b\n\nimport \"example.org/fx/a\"\n\nfunc use(k a.Kind) {\n\ta.Kind.Run(k) // U\n}\n";
    check_marks(
        "leads-go-without-module",
        "a/a.go::Kind.Run",
        &[
            (
                "a/a.go",
                "package a\n\ntype Kind struct{}\n\nfunc (k Kind) Run() {}\n",
            ),
            ("b/b.go", b),
        ],
    );
}

// verifies: AIRA-433
#[test]
fn a_python_use_is_resolved_only_if_the_text_leads_there() {
    let kinds = "\
class Kind:
    def run(self):
        pass

    def again(self):
        self.run()  # R
        self.next.run()  # U
        run()  # U

    def bound(self, others):
        def loose(self):
            self.run()  # U

        def close():
            self.run()  # R

        f = lambda self: self.run()  # U
        g = [self.run() for self in others]  # U

        class Inner:
            def go(self):
                self.run()  # U

        return f, g, loose, close, Inner

    def again_bound(self):
        self = Other()
        self.run()  # U

    @classmethod
    def of(cls, self):
        cls.run(cls)  # R
        self.run()  # U

    @staticmethod
    def free(self):
        self.run()  # U


class Other:
    def run(self):  # D
        self.run()  # U


class Sub(Kind):
    def go(self):
        self.run()  # U
        super().run()  # U


def run():  # D
    pass
";
    let user = "\
import json
import yaml
import helpers
import app.kinds as kinds
from app.kinds import Kind, Other, Sub
from app.shapes import K2, Shape
try:
    from yaml import Maybe
except ImportError:
    from app.kinds import Kind as Maybe


def use(k):
    Kind.run(k)  # R
    kinds.Kind.run(k)  # R
    K2.run(k)  # U
    Shape.run(k)  # U
    Sub.run(k)  # U
    Maybe.run(k)  # U
    helpers.run(k)  # U
    helpers.Kind.run(k)  # U
    k.run()  # U
    k().run()  # U
    k[0].run()  # U
    f(run=1)  # U
    run()  # U
    Other.run(k)  # U
    kinds.run()  # U
    json.run()  # U
    yaml.run()  # U


def bound(run):  # U
    run()  # U


def inner(x=run):  # U
    [run for run in x]  # U

    def run():  # D
        pass

    run()  # U
";
    check_marks(
        "leads-python",
        "app/kinds.py::Kind.run",
        &[
            ("app/__init__.py", ""),
            ("app/kinds.py", kinds),
            (
                "app/shapes.py",
                "from app.kinds import Kind as K2\n\nShape = K2\n",
            ),
            ("app/user.py", user),
            // A directory that only `sys.path` names.
            ("tools/lib/helpers.py", "from app.kinds import *\n"),
        ],
    );

    // Review round 4: any directory can be one where imports begin, also one in a package, and
    // the index does not have all files.
    let target = "def helper():\n    pass\n";
    let user = "\
import json
import built
import kept
import near
import scripts.far
import yaml
from far import helper  # U
from near import helper as own  # U


def use():
    built.helper()  # U
    kept.helper()  # U
    near.helper()  # U
    scripts.far.helper()  # U
    own()  # U
    json.helper()  # U
    yaml.helper()  # U


def again():
    import os as helper  # U

    return helper  # U
";
    check_marks(
        "leads-python-package",
        "scripts/near.py::helper",
        &[
            ("scripts/__init__.py", ""),
            ("scripts/near.py", target),
            ("scripts/far.py", "from near import *\n"),
            ("scripts/user.py", user),
            ("scripts/built.pyx", ""),
            (
                ".aira/config",
                "{\"schema\": 2, \"intel\": {\"exclude_globs\": [\"kept/**\"]}}",
            ),
            ("kept/__init__.py", "from scripts.near import *\n"),
        ],
    );
    // Review round 7, A and C: a package of the first name nearer to the importer, and a binding
    // of the name beside the import, can be what the path means.
    let kinds = "class Kind:\n    def run(self):\n        pass\n";
    let user = "from app.kinds import Kind\n\n\ndef use(k):\n    Kind.run(k)  # R\n";
    let near = "from app.kinds import Kind\n\n\ndef use(k):\n    Kind.run(k)  # U\n";
    let rebound = "\
from app.kinds import Kind
from app.other import Other

Kind = Other


def use(k):
    Kind.run(k)  # U
";
    check_marks(
        "leads-python-nearer",
        "app/kinds.py::Kind.run",
        &[
            ("app/__init__.py", ""),
            ("app/kinds.py", kinds),
            ("app/user.py", user),
            (
                "app/other.py",
                "class Other:\n    def run(self):  # D\n        pass\n",
            ),
            ("app/rebound.py", rebound),
            ("tools/app/__init__.py", ""),
            ("tools/user.py", near),
            ("tools/sub/user.py", near),
        ],
    );
    // The nearer package is the target: the one further away does not make it unclear.
    let other = "class Kind:\n    def run(self):  # D\n        pass\n";
    check_marks(
        "leads-python-nearer-root",
        "tools/app/kinds.py::Kind.run",
        &[
            ("app/__init__.py", ""),
            ("app/kinds.py", other),
            ("app/user.py", near),
            ("tools/app/__init__.py", ""),
            ("tools/app/kinds.py", kinds),
            ("tools/user.py", user),
        ],
    );
    // The name of the project itself is not in it.
    check_marks(
        "leads-python-root",
        "near.py::helper",
        &[
            ("__init__.py", ""),
            ("near.py", target),
            (
                "user.py",
                "import fx.near\nimport json\n\nfx.near.helper()  # U\njson.helper()  # U\n",
            ),
        ],
    );
}

// verifies: AIRA-433
#[test]
fn a_script_or_c_use_is_resolved_only_if_the_text_leads_there() {
    let kinds = "\
export class Kind {
  run() {}
  again() {
    this.run(); // R
    this.next.run(); // U
    self.run(); // U
    list.map(() => this.run()); // R
    list.map(function* () { this.run(); }); // U
    return class { go() { this.run(); } }; // U
  }
}
export class Other {
  run() {} // D
  again() {
    this.run(); // U
  }
}
class Sub extends Kind {
  go() {
    this.run(); // U
    super.run(); // U
  }
}
export function run() {} // D
";
    let user = "\
import { Kind, Other } from './kinds';
import { K2 } from './shapes';
import * as kinds from './kinds';
import { Kind as Mapped } from '$lib/kinds';
import { z } from 'zod';

function use(k) {
  Mapped.run(k); // U
  Kind.run(k); // R
  kinds.Kind.run(k); // R
  K2.run(k); // U
  k.run(); // U
  k?.run(); // U
  k().run(); // U
  f({ run: 1 }); // U
  run(); // U
  Other.run(k); // U
  kinds.run(); // U
  z.run(); // U
}
function bound(k) {
  const { run } = k; // U
  run(); // U
}
function label(k: [run: number]) { // U
  run(); // U
}
";
    check_marks(
        "leads-script",
        "web/kinds.ts::Kind.run",
        &[
            ("web/kinds.ts", kinds),
            ("web/shapes.ts", "export { Kind as K2 } from './kinds';\n"),
            ("web/user.ts", user),
        ],
    );
    let c = "\
struct node {
  int size;
};
int f(struct node *n) {
  struct node own = { .size = 1 }; // U
  n->size = own.size; // U
  size(); // U
  int size = 1; // U
  return size; // U
}
int g(int size); // U
";
    check_marks("leads-c", "a.c::node.size", &[("a.c", c)]);
    let c = "\
int helper(int a) { return a; }
int f(void) {
  typedef int helper; // D
  helper own = 1; // U
  return own;
}
int g(void) {
  return helper(1); // R
}
";
    check_marks("leads-c-scope", "a.c::helper", &[("a.c", c)]);
}

/// Review round 4: the import on another line was taken, and a method for a variant.
// verifies: AIRA-433
#[test]
fn a_use_is_resolved_only_by_its_own_import_and_constructed_only_as_a_variant() {
    let user = "\
from app.near import helper  # R
from helper import other  # U
from app.near import (
    helper as own,  # R
)
from app.side import (
    helper as far,  # U
    thing as helper,  # U
)


def use(k):
    import os as helper  # U

    match k:
        case {\"k\": far}:  # U
            return far  # U
";
    check_marks(
        "leads-import",
        "app/near.py::helper",
        &[
            ("app/__init__.py", ""),
            ("app/near.py", "def helper():\n    pass\n"),
            ("app/side.py", "def helper():  # D\n    pass\n"),
            ("app/user.py", user),
        ],
    );
    let kinds = "\
pub enum Kind { A }
impl Kind {
    pub fn run(&self) {}
}
fn f(k: Kind) {
    let g = Kind::run;
    let own = Kind::A;
}
";
    let (_wt, scope, store) = indexed("refs-enum-method", &[("src/lib.rs", kinds)]);
    let first = |target: &str| {
        let params = inspect_op(InspectOperation::Refs, target);
        let data = handle_inspect(&store, &scope, &params).unwrap().data;
        data.sections[1].lines[0].clone()
    };
    assert_eq!(
        first("src/lib.rs::Kind.run"),
        "src/lib.rs:6 value in f | let g = Kind::run;"
    );
    assert_eq!(
        first("src/lib.rs::Kind.A"),
        "src/lib.rs:7 construct in f | let own = Kind::A;"
    );
}
