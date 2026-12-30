use std::collections::HashMap;
use std::fs;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicUsize, Ordering};

use intel_log::{
    diagnose_with_options, handle_diagnose, DiagnoseOptions, LogError, SystemJobLogResolver,
};
use intel_proto::{
    codes, redact_secrets, CommitRecord, DiagnoseParams, DocSection, EdgeRecord, IndexState,
    IntelConfig, LedgerRecord, PluginsConfig, SourceSlice, SymbolKind, SymbolRecord,
    REPLY_OVERHEAD_TOKENS,
};
use intel_store::{IndexStore, StoreError, StubStore, WorktreeScope};

static TEST_SEQ: AtomicUsize = AtomicUsize::new(0);

struct TempWorktree {
    root: PathBuf,
}

impl TempWorktree {
    fn new(name: &str) -> Self {
        let base = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
            .join("..")
            .join("..")
            .join("target")
            .join("intel-log-test-tmp");
        let seq = TEST_SEQ.fetch_add(1, Ordering::Relaxed);
        let root = base.join(format!("fixture-{name}-{}-{seq}", std::process::id()));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(&root).expect("create temp worktree");
        Self { root }
    }

    fn write(&self, rel: &str, content: &str) -> PathBuf {
        let full = self.root.join(rel);
        if let Some(parent) = full.parent() {
            fs::create_dir_all(parent).expect("create parent dir");
        }
        fs::write(&full, content).expect("write fixture file");
        full
    }

    fn scope(&self) -> WorktreeScope {
        let s = self.root.to_string_lossy().into_owned();
        WorktreeScope::new(format!("{s}/.git"), s)
    }

    fn path(&self) -> &Path {
        &self.root
    }
}

impl Drop for TempWorktree {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.root);
    }
}

/// Mock store that serves custom worktree overlay lines and symbol metadata
/// so tests verify `IndexStore::read_worktree_lines` is preferred over disk.
struct OverlayMockStore {
    files: HashMap<String, Vec<String>>,
    symbols: HashMap<String, Vec<SymbolRecord>>,
}

impl OverlayMockStore {
    fn new() -> Self {
        Self {
            files: HashMap::new(),
            symbols: HashMap::new(),
        }
    }

    fn with_file(mut self, path: &str, content: &str) -> Self {
        self.files.insert(
            path.to_string(),
            content.lines().map(ToString::to_string).collect(),
        );
        self
    }

    fn with_symbol(mut self, sym: SymbolRecord) -> Self {
        self.symbols.entry(sym.file.clone()).or_default().push(sym);
        self
    }
}

impl IndexStore for OverlayMockStore {
    fn index_state(&self, _scope: &WorktreeScope) -> Result<IndexState, StoreError> {
        Ok(IndexState::ready("deadbeef", self.files.len()))
    }

    fn symbols_in_file(
        &self,
        _scope: &WorktreeScope,
        path: &str,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        Ok(self.symbols.get(path).cloned().unwrap_or_default())
    }

    fn find_symbols(
        &self,
        _scope: &WorktreeScope,
        _query: &str,
        _limit: usize,
    ) -> Result<Vec<SymbolRecord>, StoreError> {
        Ok(Vec::new())
    }

    fn edges_from(
        &self,
        _scope: &WorktreeScope,
        _src: &str,
    ) -> Result<Vec<EdgeRecord>, StoreError> {
        Ok(Vec::new())
    }

    fn edges_to(&self, _scope: &WorktreeScope, _dst: &str) -> Result<Vec<EdgeRecord>, StoreError> {
        Ok(Vec::new())
    }

    fn doc_sections(
        &self,
        _scope: &WorktreeScope,
        _path: &str,
    ) -> Result<Vec<DocSection>, StoreError> {
        Ok(Vec::new())
    }

    fn search_docs(
        &self,
        _scope: &WorktreeScope,
        _query: &str,
        _limit: usize,
    ) -> Result<Vec<DocSection>, StoreError> {
        Ok(Vec::new())
    }

    fn ledger_entry(
        &self,
        _scope: &WorktreeScope,
        _id: &str,
    ) -> Result<Option<LedgerRecord>, StoreError> {
        Ok(None)
    }

    fn recent_commits(
        &self,
        _scope: &WorktreeScope,
        _path: Option<&str>,
        _limit: usize,
    ) -> Result<Vec<CommitRecord>, StoreError> {
        Ok(Vec::new())
    }

    fn read_worktree_lines(
        &self,
        _scope: &WorktreeScope,
        path: &str,
        start_line: u32,
        end_line: u32,
    ) -> Result<SourceSlice, StoreError> {
        let Some(lines) = self.files.get(path) else {
            return Err(StoreError::NotFound(path.to_string()));
        };
        let start = start_line.max(1) as usize;
        let end = (end_line as usize).min(lines.len());
        if start > end {
            return Err(StoreError::NotFound(path.to_string()));
        }
        Ok(SourceSlice {
            path: path.to_string(),
            start_line: start as u32,
            end_line: end as u32,
            content: lines[start - 1..end].join("\n"),
            symbol: None,
            truncated: false,
            redacted: false,
        })
    }
}

fn numbered_lines(
    prefix: &str,
    count: usize,
    highlight_line: usize,
    highlight_text: &str,
) -> String {
    (1..=count)
        .map(|i| {
            if i == highlight_line {
                highlight_text.to_string()
            } else {
                format!("{prefix} line {i}")
            }
        })
        .collect::<Vec<_>>()
        .join("\n")
}

#[test]
fn pytest_dedup_parameterized_dual_slices_and_store_overlay() {
    let wt = TempWorktree::new("pytest");
    wt.write(
        "tests/test_pricing.py",
        &numbered_lines(
            "# test",
            25,
            14,
            "    assert apply_discount(100, rate) == 80",
        ),
    );
    wt.write(
        "src/pricing/calc.py",
        &numbered_lines(
            "# prod",
            30,
            18,
            "    return amount / divisor  # ZeroDivisionError",
        ),
    );

    let wt_str = wt.path().to_string_lossy();
    let log = format!(
        r#"============================= test session starts ==============================
collected 3 items

tests/test_pricing.py FF.                                                [100%]

=================================== FAILURES ===================================
___________________________ test_discount[tier-a] ______________________________

rate = 0

    def test_discount(rate):
>       assert apply_discount(100, rate) == 80

{wt_str}/tests/test_pricing.py:14:
_ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _
/usr/lib/python3.12/site-packages/wrapper/hook.py:88: in dispatch
    return fn(*args)
{wt_str}/src/pricing/calc.py:18: in apply_discount
    return amount / divisor
E   ZeroDivisionError: division by zero
___________________________ test_discount[tier-b] ______________________________

rate = 0

    def test_discount(rate):
>       assert apply_discount(100, rate) == 80

{wt_str}/tests/test_pricing.py:14:
_ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _
{wt_str}/src/pricing/calc.py:18: in apply_discount
    return amount / divisor
E   ZeroDivisionError: division by zero
=========================== short test summary info ============================
FAILED tests/test_pricing.py::test_discount[tier-a] - ZeroDivisionError: division by zero
FAILED tests/test_pricing.py::test_discount[tier-b] - ZeroDivisionError: division by zero
========================= 2 failed, 1 passed in 0.12s ==========================
"#
    );
    let log_file = wt.write("logs/pytest.log", &log);

    // Put a worktree overlay version in OverlayMockStore for calc.py to verify store takes precedence,
    // while test_pricing.py falls back to direct worktree filesystem read.
    let store = OverlayMockStore::new()
        .with_file(
            "src/pricing/calc.py",
            &numbered_lines(
                "# overlay",
                30,
                18,
                "    return amount / divisor  # OVERLAY_TRUTH",
            ),
        )
        .with_symbol(SymbolRecord {
            id: "sym1".to_string(),
            name: "apply_discount".to_string(),
            qualified_name: "src/pricing/calc.py::apply_discount".to_string(),
            kind: SymbolKind::Function,
            language: "python".to_string(),
            file: "src/pricing/calc.py".to_string(),
            start_line: 10,
            end_line: 24,
            signature: Some("def apply_discount(amount, divisor):".to_string()),
            doc: None,
            parent_symbol: None,
            is_test: false,
            blob_sha: None,
        });

    let resp = handle_diagnose(
        &store,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(log_file.to_string_lossy().into_owned()),
            budget_tokens: Some(1500),
            ..Default::default()
        },
    )
    .expect("diagnose pytest");

    assert_eq!(resp.result.tool.as_deref(), Some("pytest"));
    assert_eq!(resp.result.total_failures, 2);
    assert_eq!(
        resp.result.clusters.len(),
        1,
        "parameterized variants with same root cause cluster together"
    );

    let c = &resp.result.clusters[0];
    assert_eq!(c.count, 2);
    assert_eq!(c.file.as_deref(), Some("tests/test_pricing.py"));
    assert_eq!(c.line, Some(14));
    assert_eq!(c.callee_file.as_deref(), Some("src/pricing/calc.py"));
    assert_eq!(c.callee_line, Some(18));
    let rerun = c.rerun_cmd.as_deref().expect("rerun cmd");
    assert!(rerun.starts_with("pytest "));
    assert!(rerun.contains("tests/test_pricing.py::test_discount[tier-a]"));

    // Dual source slices (8-12 lines each): test_slice from disk fallback, callee_slice from store overlay!
    let t_slice = c.test_slice.as_ref().expect("test slice");
    assert_eq!(t_slice.path, "tests/test_pricing.py");
    assert_eq!(t_slice.start_line, 10);
    assert_eq!(t_slice.end_line, 19);
    assert!(t_slice.content.contains("apply_discount(100, rate)"));

    let c_slice = c.callee_slice.as_ref().expect("callee slice");
    assert_eq!(c_slice.path, "src/pricing/calc.py");
    assert_eq!(c_slice.start_line, 14);
    assert_eq!(c_slice.end_line, 23);
    assert!(c_slice.content.contains("OVERLAY_TRUTH"));
    assert_eq!(
        c_slice.symbol.as_deref(),
        Some("src/pricing/calc.py::apply_discount")
    );
}

#[test]
fn ruff_text_modern_and_json_formats() {
    let wt = TempWorktree::new("ruff");
    wt.write("src/app.py", &numbered_lines("# py", 30, 12, "import os"));

    // 1. Concise text
    let concise_log = wt.write(
        "ruff_concise.log",
        "src/app.py:12:8: F401 [*] `os` imported but unused\nsrc/app.py:25:89: E501 Line too long (104 > 88)\nFound 2 errors.\n",
    );
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(concise_log.to_string_lossy().into_owned()),
            budget_tokens: Some(1200),
            ..Default::default()
        },
    )
    .expect("ruff concise");
    assert_eq!(resp.result.tool.as_deref(), Some("ruff"));
    assert_eq!(resp.result.total_failures, 2);
    assert_eq!(
        resp.result.clusters[0].rule_doc.as_deref(),
        Some("ruff:F401")
    );
    assert_eq!(
        resp.result.clusters[0].rerun_cmd.as_deref(),
        Some("ruff check src/app.py")
    );
    assert!(resp.result.clusters[0].test_slice.is_some());

    // 2. Modern multiline ruff output
    let modern_log = wt.write(
        "ruff_modern.log",
        "B006 Do not use mutable data structures for argument defaults\n --> src/app.py:12:20\n  |\n12 | def f(items=[]):\n  |             ^^\n  |\nFound 1 error.\n",
    );
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(modern_log.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("ruff modern");
    assert_eq!(resp.result.tool.as_deref(), Some("ruff"));
    assert_eq!(resp.result.total_failures, 1);
    assert_eq!(
        resp.result.clusters[0].rule_doc.as_deref(),
        Some("ruff:B006")
    );
    assert_eq!(resp.result.clusters[0].line, Some(12));

    // 3. Ruff JSON output
    let json_log = wt.write(
        "ruff.json",
        r#"[
  {
    "code": "F401",
    "message": "`os` imported but unused",
    "filename": "src/app.py",
    "location": {"row": 12, "column": 8},
    "url": "https://docs.astral.sh/ruff/rules/unused-import"
  }
]"#,
    );
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(json_log.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("ruff json");
    assert_eq!(resp.result.tool.as_deref(), Some("ruff"));
    assert_eq!(resp.result.total_failures, 1);
    assert_eq!(
        resp.result.clusters[0].rule_doc.as_deref(),
        Some("https://docs.astral.sh/ruff/rules/unused-import")
    );
    assert_eq!(resp.result.clusters[0].line, Some(12));
}

#[test]
fn pyright_text_and_json_formats() {
    let wt = TempWorktree::new("pyright");
    let wt_str = wt.path().to_string_lossy();
    wt.write(
        "src/service.py",
        &numbered_lines("# svc", 50, 42, "send_id(123)"),
    );

    let text_log = wt.write(
        "pyright.log",
        &format!(
            "{wt_str}/src/service.py\n  {wt_str}/src/service.py:42:9 - error: Argument of type \"int\" cannot be assigned to parameter \"user_id\" of type \"str\"\n    \"int\" is not assignable to \"str\" (reportArgumentType)\n  {wt_str}/src/service.py:5:1 - information: Unnecessary comment\n1 error, 0 warnings, 1 information\n"
        ),
    );
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(text_log.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("pyright text");
    assert_eq!(resp.result.tool.as_deref(), Some("pyright"));
    assert_eq!(
        resp.result.total_failures, 1,
        "information diagnostic is ignored"
    );
    let c = &resp.result.clusters[0];
    assert_eq!(c.file.as_deref(), Some("src/service.py"));
    assert_eq!(c.line, Some(42));
    assert_eq!(c.rule_doc.as_deref(), Some("pyright:reportArgumentType"));
    assert_eq!(c.rerun_cmd.as_deref(), Some("pyright src/service.py"));

    // JSON output (0-based line 41 -> 1-based line 42)
    let json_log = wt.write(
        "pyright.json",
        &serde_json::json!({
            "version": "1.1.380",
            "generalDiagnostics": [
                {
                    "file": format!("{wt_str}/src/service.py"),
                    "severity": "error",
                    "message": "Cannot access attribute \"foo\" for class \"None\"",
                    "rule": "reportOptionalMemberAccess",
                    "range": {
                        "start": {"line": 41, "character": 8},
                        "end": {"line": 41, "character": 11}
                    }
                }
            ]
        })
        .to_string(),
    );
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(json_log.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("pyright json");
    assert_eq!(resp.result.tool.as_deref(), Some("pyright"));
    assert_eq!(resp.result.clusters[0].line, Some(42));
    assert_eq!(
        resp.result.clusters[0].rule_doc.as_deref(),
        Some("pyright:reportOptionalMemberAccess")
    );
}

#[test]
fn cargo_rustc_and_cargo_test_with_backtrace_dual_slices() {
    let wt = TempWorktree::new("cargo");
    wt.write(
        "src/math.rs",
        &numbered_lines("// math", 25, 11, "    panic!(\"divide by zero\");"),
    );
    wt.write(
        "tests/math_test.rs",
        &numbered_lines("// test", 25, 16, "    assert_eq!(divide(10, 0), 0);"),
    );

    // 1. rustc compiler error
    let rustc_log = wt.write(
        "rustc.log",
        r#"   Compiling demo-crate v0.1.0 (/repo)
error[E0308]: mismatched types
  --> src/math.rs:11:5
   |
11 |     "not_a_number"
   |     ^^^^^^^^^^^^^^ expected `i32`, found `&str`

error: could not compile `demo-crate` (lib) due to 1 previous error
"#,
    );
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(rustc_log.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("rustc diagnose");
    assert_eq!(resp.result.tool.as_deref(), Some("cargo"));
    assert_eq!(resp.result.total_failures, 1);
    let c = &resp.result.clusters[0];
    assert!(c.summary.contains("error[E0308]"));
    assert_eq!(c.file.as_deref(), Some("src/math.rs"));
    assert_eq!(c.line, Some(11));
    assert_eq!(c.rule_doc.as_deref(), Some("rustc --explain E0308"));
    assert_eq!(c.rerun_cmd.as_deref(), Some("cargo check -p demo-crate"));

    // 2. cargo test failure with backtrace splitting test frame and production callee frame
    let test_log = wt.write(
        "cargo_test.log",
        r#"running 2 tests
test math::test_div ... FAILED
test math::test_add ... ok

failures:

---- math::test_div stdout ----
thread 'math::test_div' panicked at src/math.rs:11:5:
divide by zero
stack backtrace:
   0: rust_begin_unwind
             at /rustc/abc123/library/std/src/panicking.rs:645:5
   1: demo_crate::math::divide
             at ./src/math.rs:11:5
   2: math_test::math::test_div
             at ./tests/math_test.rs:16:5

failures:
    math::test_div

test result: FAILED. 1 passed; 1 failed; 0 ignored
"#,
    );
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(test_log.to_string_lossy().into_owned()),
            budget_tokens: Some(1500),
            ..Default::default()
        },
    )
    .expect("cargo test diagnose");
    assert_eq!(resp.result.tool.as_deref(), Some("cargo"));
    assert_eq!(resp.result.total_failures, 1);
    let c = &resp.result.clusters[0];
    assert_eq!(c.file.as_deref(), Some("tests/math_test.rs"));
    assert_eq!(c.line, Some(16));
    assert_eq!(c.callee_file.as_deref(), Some("src/math.rs"));
    assert_eq!(c.callee_line, Some(11));
    assert_eq!(c.rerun_cmd.as_deref(), Some("cargo test math::test_div"));
    assert!(c
        .test_slice
        .as_ref()
        .unwrap()
        .content
        .contains("divide(10, 0)"));
    assert!(c
        .callee_slice
        .as_ref()
        .unwrap()
        .content
        .contains("divide by zero"));
}

#[test]
fn go_test_subtest_and_race_detector_stacks() {
    let wt = TempWorktree::new("go");
    let wt_str = wt.path().to_string_lossy();
    wt.write("go.mod", "module github.com/acme/demo\n\ngo 1.23\n");
    wt.write(
        "internal/orders/order_test.go",
        &numbered_lines(
            "// go test",
            30,
            18,
            "\tt.Fatalf(\"expected 150, got %d\", got)",
        ),
    );
    wt.write(
        "internal/cache/cache_test.go",
        &numbered_lines(
            "// cache test",
            35,
            29,
            "\tgo func() { c.Set(\"k\", \"v\") }()",
        ),
    );
    wt.write(
        "internal/cache/cache.go",
        &numbered_lines("// cache prod", 50, 44, "\tc.items[k] = v"),
    );

    // 1. Subtest assertion failure
    let subtest_log = wt.write(
        "go_subtest.log",
        r#"=== RUN   TestOrderTotal
=== RUN   TestOrderTotal/negative_discount
    order_test.go:18: expected 150, got 120
--- FAIL: TestOrderTotal (0.01s)
    --- FAIL: TestOrderTotal/negative_discount (0.00s)
FAIL
FAIL	github.com/acme/demo/internal/orders	0.012s
"#,
    );
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(subtest_log.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("go subtest");
    assert_eq!(resp.result.tool.as_deref(), Some("go_test"));
    assert_eq!(resp.result.total_failures, 1);
    let c = &resp.result.clusters[0];
    assert_eq!(c.file.as_deref(), Some("internal/orders/order_test.go"));
    assert_eq!(c.line, Some(18));
    assert_eq!(
        c.rerun_cmd.as_deref(),
        Some("go test -run ^TestOrderTotal$/^negative_discount$ ./internal/orders")
    );
    assert!(c.test_slice.is_some());

    // 2. Race detector log with dual test + production callee frames
    let race_log = wt.write(
        "go_race.log",
        &format!(
            r#"=== RUN   TestCacheConcurrent
==================
WARNING: DATA RACE
Write at 0x00c00012a080 by goroutine 8:
  github.com/acme/demo/internal/cache.(*Cache).Set()
      {wt_str}/internal/cache/cache.go:44 +0x58
  github.com/acme/demo/internal/cache.TestCacheConcurrent.func1()
      {wt_str}/internal/cache/cache_test.go:29 +0x44

Previous read at 0x00c00012a080 by goroutine 7:
  github.com/acme/demo/internal/cache.(*Cache).Get()
      {wt_str}/internal/cache/cache.go:31 +0x3c
==================
--- FAIL: TestCacheConcurrent (0.02s)
FAIL
FAIL	github.com/acme/demo/internal/cache	0.045s
"#
        ),
    );
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(race_log.to_string_lossy().into_owned()),
            budget_tokens: Some(1500),
            ..Default::default()
        },
    )
    .expect("go race");
    assert_eq!(resp.result.tool.as_deref(), Some("go_test"));
    assert_eq!(resp.result.total_failures, 1);
    let c = &resp.result.clusters[0];
    assert_eq!(c.file.as_deref(), Some("internal/cache/cache_test.go"));
    assert_eq!(c.line, Some(29));
    assert_eq!(c.callee_file.as_deref(), Some("internal/cache/cache.go"));
    assert!(c.callee_line.is_some());
    assert_eq!(c.rule_doc.as_deref(), Some("go:race"));
    assert_eq!(
        c.rerun_cmd.as_deref(),
        Some("go test -race -run ^TestCacheConcurrent$ ./internal/cache")
    );
    assert!(c.test_slice.is_some());
    assert!(c.callee_slice.is_some());
}

#[test]
fn lint_imports_broken_contracts_and_chains() {
    let wt = TempWorktree::new("lint-imports");
    wt.write(
        "myapp/domain/orders.py",
        &numbered_lines(
            "# domain",
            20,
            8,
            "from myapp.domain.helpers import db_conn",
        ),
    );
    wt.write("myapp/infra/db.py", "# infra db\n");

    let log = wt.write(
        "lint_imports.log",
        r#"=============
Import Linter
=============

---------
Contracts
---------

Domain isolation BROKEN
Service layering KEPT

Contracts: 1 kept, 1 broken.

----------------
Broken contracts
----------------

Domain isolation
----------------

myapp.domain is not allowed to import myapp.infra:

-   myapp.domain.orders -> myapp.domain.helpers (l.8)
    myapp.domain.helpers -> myapp.infra.db (l.22)
"#,
    );

    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(log.to_string_lossy().into_owned()),
            budget_tokens: Some(1200),
            ..Default::default()
        },
    )
    .expect("lint-imports");

    assert_eq!(resp.result.tool.as_deref(), Some("lint_imports"));
    assert_eq!(resp.result.total_failures, 1);
    let c = &resp.result.clusters[0];
    assert!(c.summary.contains("Domain isolation"));
    assert!(c
        .summary
        .contains("myapp.domain.orders -> myapp.domain.helpers (l.8)"));
    assert_eq!(c.file.as_deref(), Some("myapp/domain/orders.py"));
    assert_eq!(c.line, Some(8));
    assert_eq!(c.callee_file.as_deref(), Some("myapp/infra/db.py"));
    assert_eq!(c.rule_doc.as_deref(), Some("lint-imports:Domain isolation"));
    assert_eq!(c.rerun_cmd.as_deref(), Some("lint-imports"));
    assert!(c.test_slice.is_some());
}

#[test]
fn traceability_covers_and_verifies_failures() {
    let wt = TempWorktree::new("trace");
    wt.write(
        "internal/store/repo.go",
        &numbered_lines("// go", 20, 12, "// covers: AIRA-999"),
    );

    let log = wt.write(
        "traceability.log",
        r#"traceability check failed:
internal/store/repo.go:12: dangling covers: AIRA-999 not found in registry
UNVERIFIED: VR-207 (missing verifies: test site)
"#,
    );

    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(log.to_string_lossy().into_owned()),
            budget_tokens: Some(1200),
            ..Default::default()
        },
    )
    .expect("traceability");

    assert_eq!(resp.result.tool.as_deref(), Some("traceability"));
    assert_eq!(resp.result.total_failures, 2);
    assert_eq!(resp.result.clusters.len(), 2);

    let site_cluster = resp
        .result
        .clusters
        .iter()
        .find(|c| c.file.as_deref() == Some("internal/store/repo.go"))
        .expect("site cluster");
    assert_eq!(site_cluster.line, Some(12));
    assert!(site_cluster.summary.contains("AIRA-999"));
    assert!(site_cluster.test_slice.is_some());

    let id_cluster = resp
        .result
        .clusters
        .iter()
        .find(|c| c.summary.contains("VR-207"))
        .expect("missing verifies cluster");
    assert_eq!(
        id_cluster.rule_doc.as_deref(),
        Some("traceability:verifies")
    );
}

#[test]
fn generic_fallback_python_rust_and_go_tracebacks() {
    let wt = TempWorktree::new("generic");
    let wt_str = wt.path().to_string_lossy();
    wt.write(
        "src/worker.py",
        &numbered_lines("# py", 30, 21, "    raise ValueError('bad state')"),
    );
    wt.write(
        "tests/test_worker.py",
        &numbered_lines("# test", 20, 9, "    run_worker()"),
    );

    // 1. Generic Python traceback (no pytest markers)
    let py_tb = wt.write(
        "raw_py.log",
        &format!(
            r#"Traceback (most recent call last):
  File "{wt_str}/tests/test_worker.py", line 9, in main
    run_worker()
  File "{wt_str}/src/worker.py", line 21, in run_worker
    raise ValueError('bad state')
ValueError: bad state
"#
        ),
    );
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(py_tb.to_string_lossy().into_owned()),
            budget_tokens: Some(1200),
            ..Default::default()
        },
    )
    .expect("generic python");
    assert_eq!(resp.result.tool.as_deref(), Some("python-traceback"));
    assert_eq!(
        resp.result.clusters[0].file.as_deref(),
        Some("tests/test_worker.py")
    );
    assert_eq!(resp.result.clusters[0].line, Some(9));
    assert_eq!(
        resp.result.clusters[0].callee_file.as_deref(),
        Some("src/worker.py")
    );
    assert_eq!(resp.result.clusters[0].callee_line, Some(21));

    // 2. Generic Go panic (no go test headers)
    let go_tb = wt.write(
        "raw_go.log",
        &format!(
            r#"panic: runtime error: invalid memory address or nil pointer dereference
goroutine 1 [running]:
main.process()
	{wt_str}/cmd/app/main.go:33 +0x24
"#
        ),
    );
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(go_tb.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("generic go");
    assert_eq!(resp.result.tool.as_deref(), Some("go-traceback"));
    assert_eq!(
        resp.result.clusters[0].file.as_deref(),
        Some("cmd/app/main.go")
    );
    assert_eq!(resp.result.clusters[0].line, Some(33));
}

#[test]
fn plugin_handled_fallback_and_timeout() {
    let wt = TempWorktree::new("plugin");
    wt.write(
        "src/foo.py",
        &numbered_lines(
            "# foo",
            20,
            10,
            "api_key = \"sk-ant-secretvalue1234567890\"",
        ),
    );
    wt.write(
        "src/bar.py",
        &numbered_lines("# bar", 20, 7, "return compute()"),
    );
    let log = wt.write(
        "custom.log",
        "src/foo.py:10:1: F401 `sys` imported but unused\n",
    );

    // 1. Plugin returns handled: true -> integrates failures + dual slices + redacts secrets!
    let mut cfg = IntelConfig {
        plugins: PluginsConfig {
            log_parsers: Some(vec![
                "sh".to_string(),
                "-c".to_string(),
                r#"cat >/dev/null; printf '{"handled":true,"tool":"custom-gate","failures":[{"id":"ratchet-1","summary":"ratchet regressed with Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9abc","file":"src/foo.py","line":10,"callee_file":"src/bar.py","callee_line":7,"rule_doc":"docs/quality.md#ratchet","rerun_cmd":"make check-ratchet"}]}'"#.to_string(),
            ]),
            ..Default::default()
        },
        ..Default::default()
    };

    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &cfg,
        DiagnoseParams {
            log_path: Some(log.to_string_lossy().into_owned()),
            budget_tokens: Some(1500),
            ..Default::default()
        },
    )
    .expect("plugin handled");
    assert_eq!(resp.result.tool.as_deref(), Some("custom-gate"));
    assert_eq!(resp.result.total_failures, 1);
    let c = &resp.result.clusters[0];
    assert_eq!(c.id, "ratchet-1");
    assert_eq!(c.rerun_cmd.as_deref(), Some("make check-ratchet"));
    assert!(c.summary.contains("[REDACTED]"));
    assert!(!redact_secrets(&c.summary).redacted);
    let t_slice = c.test_slice.as_ref().expect("plugin test slice");
    assert!(t_slice.redacted);
    assert!(!redact_secrets(&t_slice.content).redacted);
    assert!(c.callee_slice.is_some());

    // 2. Plugin returns handled: false -> clean fallback to built-in ruff parser
    cfg.plugins.log_parsers = Some(vec![
        "sh".to_string(),
        "-c".to_string(),
        r#"cat >/dev/null; printf '{"handled":false,"failures":[]}'"#.to_string(),
    ]);
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &cfg,
        DiagnoseParams {
            log_path: Some(log.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("plugin fallback");
    assert_eq!(resp.result.tool.as_deref(), Some("ruff"));
    assert_eq!(resp.result.total_failures, 1);

    // 3. Plugin timeout -> LogError::Plugin with E_INTEL_PLUGIN_FAILED
    cfg.plugins.log_parsers = Some(vec![
        "sh".to_string(),
        "-c".to_string(),
        "exec sleep 5".to_string(),
    ]);
    let resolver = SystemJobLogResolver::with_detach_dir(wt.path().join("none"));
    let err = diagnose_with_options(
        &StubStore,
        &wt.scope(),
        &cfg,
        &DiagnoseParams {
            log_path: Some(log.to_string_lossy().into_owned()),
            ..Default::default()
        },
        &resolver,
        DiagnoseOptions {
            max_log_bytes: 64 * 1024,
            plugin_timeout_ms: 100,
        },
    )
    .unwrap_err();
    assert!(matches!(err, LogError::Plugin(_)));
    assert_eq!(err.code(), codes::E_INTEL_PLUGIN_FAILED);
}

#[test]
fn gate_directory_job_name_huge_log_redaction_and_budget_truncation() {
    let wt = TempWorktree::new("e2e");
    wt.write(
        "src/secret.py",
        &numbered_lines(
            "# sec",
            20,
            10,
            "TOKEN = 'ghp_1234567890abcdefghijklmnop123456'  # AWS AKIAIOSFODNN7EXAMPLE",
        ),
    );

    // 1. Multi-log gate run directory prioritizing non-zero failing logs
    let gate_dir = wt.path().join("gate-run-42");
    fs::create_dir_all(&gate_dir).unwrap();
    wt.write("gate-run-42/01_ok.log", "All tests passed!\n");
    wt.write("gate-run-42/01_ok.exit", "0\n");
    wt.write(
        "gate-run-42/02_ruff.log",
        "src/secret.py:10:1: E501 Line too long with https://admin:supersecret@db.internal/app\n",
    );
    wt.write("gate-run-42/02_ruff.exit", "1\n");

    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(gate_dir.to_string_lossy().into_owned()),
            budget_tokens: Some(1200),
            ..Default::default()
        },
    )
    .expect("gate dir");
    assert_eq!(resp.result.tool.as_deref(), Some("ruff"));
    assert_eq!(resp.result.total_failures, 1);

    // Verify NO secret leaked anywhere in the serialized JSON response!
    let serialized = serde_json::to_string(&resp).unwrap();
    assert!(!serialized.contains("ghp_1234567890"));
    assert!(!serialized.contains("AKIAIOSFODNN7EXAMPLE"));
    assert!(!serialized.contains("admin:supersecret"));
    assert!(!redact_secrets(&serialized).redacted);
    assert!(
        resp.result.clusters[0]
            .test_slice
            .as_ref()
            .unwrap()
            .redacted
    );

    // 2. job_name via injectable confine detach store
    let detach_root = wt.path().join("confine-state");
    let job_err = wt.write(
        "confine-state/job.err",
        "error[E0425]: cannot find value `x`\n --> src/lib.rs:4:9\n",
    );
    let job_out = wt.write("confine-state/job.out", "building...\n");
    let scope_dir = detach_root.join("scope-xyz");
    fs::create_dir_all(&scope_dir).unwrap();
    fs::write(
        scope_dir.join("record.json"),
        serde_json::json!({
            "scope_id": "scope-xyz",
            "name": "nightly-build",
            "started_at": "2026-12-21T18:00:00Z",
            "stdout_path": job_out,
            "stderr_path": job_err
        })
        .to_string(),
    )
    .unwrap();

    let resolver = SystemJobLogResolver::with_detach_dir(detach_root);
    let resp = diagnose_with_options(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        &DiagnoseParams {
            job_name: Some("nightly-build".to_string()),
            ..Default::default()
        },
        &resolver,
        DiagnoseOptions::default(),
    )
    .expect("job_name diagnose");
    assert_eq!(resp.result.source, "job:nightly-build");
    assert_eq!(resp.result.tool.as_deref(), Some("cargo"));
    assert_eq!(resp.result.total_failures, 1);

    // 3. Huge log bounded head+tail reading without OOM
    let mut huge = String::from("test session starts\n");
    for i in 0..4000 {
        huge.push_str(&format!(
            "passed test_case_{i:05} ok padding padding padding\n"
        ));
    }
    huge.push_str(
        "=========================== short test summary info ============================\nFAILED tests/test_tail.py::test_last - AssertionError: boom\n",
    );
    let huge_log = wt.write("huge.log", &huge);
    let resp = diagnose_with_options(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        &DiagnoseParams {
            log_path: Some(huge_log.to_string_lossy().into_owned()),
            budget_tokens: Some(1200),
            ..Default::default()
        },
        &resolver,
        DiagnoseOptions {
            max_log_bytes: 8 * 1024,
            plugin_timeout_ms: 2_000,
        },
    )
    .expect("huge log diagnose");
    assert_eq!(resp.result.total_failures, 1);
    assert!(resp.result.warnings.iter().any(|w| w.contains("head+tail")));

    // 4. Budget enforcement prioritizes top clusters + rerun_cmds and sets truncated: true
    let mut many_ruff = String::new();
    for line in 1..=30 {
        many_ruff.push_str(&format!(
            "src/secret.py:{line}:1: E501 Line {line} is far too long for the configured line length limit in this repository\n"
        ));
    }
    let many_log = wt.write("many_ruff.log", &many_ruff);
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(many_log.to_string_lossy().into_owned()),
            budget_tokens: Some(140),
            include_slices: Some(true),
            ..Default::default()
        },
    )
    .expect("budgeted diagnose");
    assert!(resp.truncated, "expected truncated=true under tight budget");
    assert_eq!(
        resp.result.total_failures, 30,
        "total_failures reflects pre-truncation count"
    );
    assert!(!resp.result.clusters.is_empty());
    assert!(resp.result.clusters.len() < 30);
    assert!(
        resp.result.clusters[0].rerun_cmd.is_some(),
        "rerun_cmd is preserved for top cluster"
    );

    // The budget is counted in bytes of JSON, so quotes and field names are charged too.
    let quoted: String = (1..=60)
        .map(|n| {
            format!("src/secret.py:{n}:1: E501 \"a\" \\ \"b\" \"c\" \\ \"d\" \"e\" {n} \"f\"\n")
        })
        .collect();
    for text in [many_ruff, quoted] {
        let log = wt.write("bytes.log", &text);
        for budget in [500, 1_000, 2_000, 8_192] {
            let params = DiagnoseParams {
                log_path: Some(log.to_string_lossy().into_owned()),
                budget_tokens: Some(budget),
                include_slices: Some(true),
                ..Default::default()
            };
            let config = IntelConfig::default();
            let resp = handle_diagnose(&StubStore, &wt.scope(), &config, params).unwrap();
            let bytes = serde_json::to_string(&resp.result).unwrap().len();
            let envelope = 4 * REPLY_OVERHEAD_TOKENS as usize;
            assert!(
                bytes + envelope <= 4 * budget as usize,
                "{bytes} bytes at {budget}"
            );
            assert!(resp.truncated || budget > 500);
        }
    }

    // 5. include_slices: Some(false) suppresses slices
    let resp_no_slices = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(many_log.to_string_lossy().into_owned()),
            budget_tokens: Some(1000),
            include_slices: Some(false),
            ..Default::default()
        },
    )
    .expect("no slices");
    assert!(resp_no_slices
        .result
        .clusters
        .iter()
        .all(|c| c.test_slice.is_none() && c.callee_slice.is_none()));

    // 6. Error paths: missing args & missing path
    let err_arg = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams::default(),
    )
    .unwrap_err();
    assert_eq!(err_arg.code(), codes::E_ARGUMENT_INVALID);

    let err_missing = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some("does/not/exist.log".to_string()),
            ..Default::default()
        },
    )
    .unwrap_err();
    assert_eq!(err_missing.code(), codes::E_NOT_FOUND);
}

#[test]
fn cli_job_resolver_passing_log_ansi_and_path_traversal_guard() {
    use std::os::unix::fs::PermissionsExt;

    let wt = TempWorktree::new("edge-cases");
    let target_log = wt.write(
        "captured.log",
        "\x1b[31mFAILED\x1b[0m tests/test_a.py::test_one - AssertionError: 1 != 2\n\x1b[31mFAILED\x1b[0m tests/test_a.py::test_two - KeyError: 'missing'\n",
    );

    // 1. Mock `aira confine-log --path <job>` executable
    let mock_aira = wt.write(
        "bin/mock-aira",
        &format!(
            "#!/bin/sh\nif [ \"$1\" = \"confine-log\" ] && [ \"$2\" = \"--path\" ] && [ \"$3\" = \"ci-job\" ]; then\n  echo \"{}\"\n  exit 0\nfi\nexit 1\n",
            target_log.display()
        ),
    );
    let mut perms = fs::metadata(&mock_aira).unwrap().permissions();
    perms.set_mode(0o755);
    fs::set_permissions(&mock_aira, perms).unwrap();

    let resolver = SystemJobLogResolver::with_cli_only(mock_aira, 2_000);
    let resp = diagnose_with_options(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        &DiagnoseParams {
            job_name: Some("ci-job".to_string()),
            budget_tokens: Some(1200),
            ..Default::default()
        },
        &resolver,
        DiagnoseOptions::default(),
    )
    .expect("cli job_name");
    assert_eq!(resp.result.tool.as_deref(), Some("pytest"));
    assert_eq!(resp.result.total_failures, 2);
    assert_eq!(resp.result.clusters.len(), 2, "distinct tests do not merge");

    // 2. Clean passing log produces zero failures and no false positives
    let ok_log = wt.write(
        "passing.log",
        "============================= test session starts ==============================\ncollected 12 items\n12 passed in 0.14s\n",
    );
    let ok_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(ok_log.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("passing log");
    assert_eq!(ok_resp.result.total_failures, 0);
    assert!(ok_resp.result.clusters.is_empty());
    assert!(!ok_resp.truncated);

    // 3. Path traversal in log must NEVER read files outside worktree_dir
    let traversal_log = wt.write(
        "traversal.log",
        "../../../../../../etc/passwd:1:1: E501 suspicious line\n",
    );
    let trav_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(traversal_log.to_string_lossy().into_owned()),
            include_slices: Some(true),
            ..Default::default()
        },
    )
    .expect("traversal diagnose");
    for c in &trav_resp.result.clusters {
        assert!(
            c.test_slice.is_none() && c.callee_slice.is_none(),
            "must refuse slicing outside worktree"
        );
    }

    // 4. Generic Rust panic fallback & Go build error
    let go_build_log = wt.write(
        "go_build.log",
        "# github.com/acme/demo/internal/x [github.com/acme/demo/internal/x.test]\ninternal/x/x.go:14:9: undefined: missingFn\nFAIL\tgithub.com/acme/demo/internal/x [build failed]\n",
    );
    let go_build_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(go_build_log.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("go build error");
    assert_eq!(go_build_resp.result.tool.as_deref(), Some("go_test"));
    assert_eq!(go_build_resp.result.total_failures, 1);
    assert_eq!(
        go_build_resp.result.clusters[0].file.as_deref(),
        Some("internal/x/x.go")
    );
    assert_eq!(go_build_resp.result.clusters[0].line, Some(14));
}

#[test]
fn v3_rust_195_panic_thread_id_cargo_and_generic_regression() {
    let wt = TempWorktree::new("rust-195");
    wt.write(
        "src/engine.rs",
        &numbered_lines("// engine", 30, 19, "    panic!(\"index out of bounds\");"),
    );
    wt.write(
        "tests/engine_test.rs",
        &numbered_lines("// test", 25, 11, "    run_engine(0);"),
    );

    // 1. Cargo test with Rust 1.95.0 `(12345)` thread ID format
    let cargo_195 = wt.write(
        "cargo_195.log",
        r#"running 1 test
test engine::test_bounds ... FAILED

failures:

---- engine::test_bounds stdout ----
thread 'engine::test_bounds' (48291) panicked at src/engine.rs:19:5:
index out of bounds: the len is 0 but the index is 1
stack backtrace:
   0: rust_begin_unwind
             at /rustc/1.95.0/library/std/src/panicking.rs:695:5
   1: demo::engine::run_engine
             at ./src/engine.rs:19:5
   2: engine_test::engine::test_bounds
             at ./tests/engine_test.rs:11:5

failures:
    engine::test_bounds

test result: FAILED. 0 passed; 1 failed; 0 ignored
"#,
    );
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(cargo_195.to_string_lossy().into_owned()),
            budget_tokens: Some(1500),
            ..Default::default()
        },
    )
    .expect("cargo 1.95 panic");
    assert_eq!(resp.result.tool.as_deref(), Some("cargo"));
    assert_eq!(
        resp.result.total_failures, 1,
        "generic parser must not duplicate cargo panic"
    );
    let c = &resp.result.clusters[0];
    assert!(c.summary.contains("index out of bounds"));
    assert_eq!(c.file.as_deref(), Some("tests/engine_test.rs"));
    assert_eq!(c.line, Some(11));
    assert_eq!(c.callee_file.as_deref(), Some("src/engine.rs"));
    assert_eq!(c.callee_line, Some(19));

    // 2. Standalone binary crash with Rust 1.95.0 `(1)` thread ID (generic fallback)
    let raw_195 = wt.write(
        "raw_rust_195.log",
        "thread 'main' (1) panicked at src/engine.rs:19:5:\nindex out of bounds\nnote: run with `RUST_BACKTRACE=1`\n",
    );
    let gen_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(raw_195.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("generic rust 1.95 panic");
    assert_eq!(gen_resp.result.tool.as_deref(), Some("rust-traceback"));
    assert_eq!(gen_resp.result.total_failures, 1);
    assert_eq!(
        gen_resp.result.clusters[0].file.as_deref(),
        Some("src/engine.rs")
    );
    assert_eq!(gen_resp.result.clusters[0].line, Some(19));
    assert!(gen_resp.result.clusters[0]
        .summary
        .contains("index out of bounds"));
}

#[test]
fn v3_go_cont_json_standalone_build_vet_and_unattributed_race() {
    let wt = TempWorktree::new("go-v3");
    let wt_str = wt.path().to_string_lossy();
    wt.write("go.mod", "module github.com/acme/demo\n\ngo 1.24\n");
    wt.write(
        "internal/q/q_test.go",
        &numbered_lines("// q test", 40, 27, "\tt.Fatalf(\"parallel mismatch\")"),
    );
    wt.write(
        "internal/q/q.go",
        &numbered_lines("// q prod", 40, 15, "\tq.count++"),
    );

    // 1. Parallel `=== PAUSE` / `=== CONT` + unattributed background `WARNING: DATA RACE`
    //    must attribute line 27 to TestParallelB (never TestOther!) AND keep the orphan race!
    let cont_log = wt.write(
        "go_cont_race.log",
        &format!(
            r#"=== RUN   TestParallelB
=== PAUSE TestParallelB
=== RUN   TestOther
--- PASS: TestOther (0.00s)
=== CONT  TestParallelB
    q_test.go:27: parallel mismatch
--- FAIL: TestParallelB (0.01s)
==================
WARNING: DATA RACE
Write at 0x00c0000140a0 by goroutine 19:
  github.com/acme/demo/internal/q.(*Queue).Push()
      {wt_str}/internal/q/q.go:15 +0x38
Previous write at 0x00c0000140a0 by goroutine 20:
  github.com/acme/demo/internal/q.(*Queue).Push()
      {wt_str}/internal/q/q.go:15 +0x38
==================
FAIL
FAIL	github.com/acme/demo/internal/q	0.025s
"#
        ),
    );
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(cont_log.to_string_lossy().into_owned()),
            budget_tokens: Some(1500),
            ..Default::default()
        },
    )
    .expect("go cont + orphan race");
    assert_eq!(resp.result.tool.as_deref(), Some("go_test"));
    assert_eq!(resp.result.total_failures, 2);
    assert!(
        !resp
            .result
            .clusters
            .iter()
            .any(|c| c.summary.contains("TestOther")),
        "passing test before === CONT must never be blamed"
    );
    let b_cluster = resp
        .result
        .clusters
        .iter()
        .find(|c| c.summary.contains("TestParallelB"))
        .expect("TestParallelB cluster");
    assert_eq!(b_cluster.file.as_deref(), Some("internal/q/q_test.go"));
    assert_eq!(b_cluster.line, Some(27));
    assert!(
        !b_cluster.summary.contains("DATA RACE"),
        "post-finish orphan race must not overwrite TestParallelB assertion"
    );
    let race_cluster = resp
        .result
        .clusters
        .iter()
        .find(|c| c.summary.contains("WARNING: DATA RACE"))
        .expect("orphan race cluster");
    assert_eq!(race_cluster.file.as_deref(), Some("internal/q/q.go"));
    assert_eq!(race_cluster.line, Some(15));
    assert_eq!(race_cluster.rule_doc.as_deref(), Some("go:race"));

    // 2. Interleaved parallel `go test -json`
    let json_log = wt.write(
        "go_json.log",
        r#"{"Time":"2026-12-25T00:00:00Z","Action":"run","Package":"github.com/acme/demo/internal/q","Test":"TestPass"}
{"Time":"2026-12-25T00:00:00Z","Action":"run","Package":"github.com/acme/demo/internal/q","Test":"TestBroken"}
{"Time":"2026-12-25T00:00:00Z","Action":"output","Package":"github.com/acme/demo/internal/q","Test":"TestPass","Output":"    q_test.go:5: harmless log\n"}
{"Time":"2026-12-25T00:00:00Z","Action":"output","Package":"github.com/acme/demo/internal/q","Test":"TestBroken","Output":"    q_test.go:27: json assertion boom\n"}
{"Time":"2026-12-25T00:00:00Z","Action":"pass","Package":"github.com/acme/demo/internal/q","Test":"TestPass","Elapsed":0.01}
{"Time":"2026-12-25T00:00:00Z","Action":"fail","Package":"github.com/acme/demo/internal/q","Test":"TestBroken","Elapsed":0.01}
{"Time":"2026-12-25T00:00:00Z","Action":"fail","Package":"github.com/acme/demo/internal/q","Elapsed":0.02}
"#,
    );
    let json_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(json_log.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("go test -json");
    assert_eq!(json_resp.result.total_failures, 1);
    assert!(json_resp.result.clusters[0]
        .summary
        .contains("FAIL TestBroken: json assertion boom"));
    assert_eq!(json_resp.result.clusters[0].line, Some(27));

    // 3. Standalone `go build` & `go vet` without `FAIL\t` runner lines
    let standalone_build = wt.write(
        "standalone_build.log",
        "# github.com/acme/demo/internal/q\ninternal/q/q.go:15:4: undefined: badIdent\n",
    );
    let sb_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(standalone_build.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("standalone go build");
    assert_eq!(sb_resp.result.total_failures, 1);
    assert_eq!(
        sb_resp.result.clusters[0].file.as_deref(),
        Some("internal/q/q.go")
    );
    assert_eq!(sb_resp.result.clusters[0].line, Some(15));
    assert_eq!(
        sb_resp.result.clusters[0].rerun_cmd.as_deref(),
        Some("go build ./internal/q")
    );

    let standalone_vet = wt.write(
        "standalone_vet.log",
        "# [github.com/acme/demo/internal/q]\nvet: internal/q/q.go:15:4: unreachable code\ninternal/q/q.go:15:4: printf format %d has arg of wrong type\n",
    );
    let sv_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(standalone_vet.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("standalone go vet");
    assert_eq!(sv_resp.result.total_failures, 1);
    assert_eq!(
        sv_resp.result.clusters[0].rule_doc.as_deref(),
        Some("go:vet")
    );
    assert_eq!(
        sv_resp.result.clusters[0].rerun_cmd.as_deref(),
        Some("go vet ./internal/q")
    );
}

#[test]
fn v3_pyright_warnings_excluded_and_all_matchers_plus_plugins_merge() {
    let wt = TempWorktree::new("merge-matchers");
    let wt_str = wt.path().to_string_lossy();
    wt.write(
        "src/app.py",
        &numbered_lines("# app", 30, 14, "    raise RuntimeError('crash')"),
    );

    // 1. Pyright warnings do NOT count as failures AND never hide a real Python traceback!
    let mixed_log = wt.write(
        "mixed.log",
        &format!(
            "{wt_str}/src/app.py:4:1 - warning: Import \"typing\" is not accessed (reportUnusedImport)\n0 errors, 1 warning, 0 informations\nTraceback (most recent call last):\n  File \"{wt_str}/src/app.py\", line 14, in main\n    raise RuntimeError('crash')\nRuntimeError: crash\n"
        ),
    );
    // Also configure a plugin returning `handled: true` with 0 failures — must NOT hide the traceback!
    let cfg = IntelConfig {
        plugins: PluginsConfig {
            log_parsers: Some(vec![
                "sh".to_string(),
                "-c".to_string(),
                r#"cat >/dev/null; printf '{"handled":true,"tool":"empty-plugin","failures":[]}'"#
                    .to_string(),
            ]),
            ..Default::default()
        },
        ..Default::default()
    };
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &cfg,
        DiagnoseParams {
            log_path: Some(mixed_log.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("pyright warning + empty plugin + traceback");
    assert_eq!(resp.result.tool.as_deref(), Some("python-traceback"));
    assert_eq!(resp.result.total_failures, 1);
    assert!(resp.result.clusters[0]
        .summary
        .contains("RuntimeError: crash"));
    assert_eq!(resp.result.clusters[0].line, Some(14));
}

#[test]
fn v3_terminated_by_primary_cluster_and_unevaluated_tail_on_unparsed_failure() {
    use intel_proto::ResponseStatus;

    let wt = TempWorktree::new("honesty");
    let log = wt.write(
        "oom_and_tail.log",
        &(1..=40)
            .map(|i| format!("step {i:02}: custom C++ build line"))
            .chain(std::iter::once(
                "confine: mode=real slice=aira.slice peak-rss=2048M cpu=4.1s+0.5s".to_string(),
            ))
            .collect::<Vec<_>>()
            .join("\n"),
    );

    // 1. Non-normal `terminated_by` ("oom") emits `killed: oom` as FIRST cluster!
    let oom_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(log.to_string_lossy().into_owned()),
            exit_code: Some(137),
            terminated_by: Some("oom".to_string()),
            ..Default::default()
        },
    )
    .expect("oom diagnose");
    assert_eq!(oom_resp.status, ResponseStatus::Ok);
    assert!(oom_resp.result.total_failures >= 1);
    assert!(oom_resp.result.clusters[0]
        .summary
        .starts_with("killed: oom"));

    // 2. Non-zero exit_code (2) with normal termination and 0 matched clusters ->
    //    MUST return `ResponseStatus::Unevaluated` + last 30 non-trailer lines (NEVER fake ok!).
    let uneval_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(log.to_string_lossy().into_owned()),
            exit_code: Some(2),
            terminated_by: Some("normal".to_string()),
            budget_tokens: Some(1200),
            ..Default::default()
        },
    )
    .expect("unparsed non-zero diagnose");
    assert_eq!(uneval_resp.status, ResponseStatus::Unevaluated);
    assert_eq!(
        uneval_resp.code.as_deref(),
        Some(codes::U_INTEL_UNEVALUATED)
    );
    assert_eq!(uneval_resp.result.total_failures, 0);
    assert!(uneval_resp.result.clusters.is_empty());
    let joined_warnings = uneval_resp.result.warnings.join("\n");
    assert!(joined_warnings.contains(codes::U_INTEL_UNEVALUATED));
    assert!(
        joined_warnings.contains("step 40:") && joined_warnings.contains("step 11:"),
        "expected last 30 non-trailer lines in warnings: {joined_warnings}"
    );
    assert!(
        !joined_warnings.contains("step 10:") && !joined_warnings.contains("peak-rss="),
        "must cap at 30 lines and exclude confine trailer: {joined_warnings}"
    );
}

#[test]
fn v3_security_secret_file_deny_symlink_escape_and_expanded_redaction() {
    use std::os::unix::fs::symlink;

    let wt = TempWorktree::new("sec-log");
    let outside = TempWorktree::new("sec-outside");
    let outside_secret = outside.write("outside.txt", "TOP_SECRET_OUTSIDE_CONTENT\n");

    wt.write(
        ".env",
        "AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY\n",
    );
    wt.write(".env.production", "DB_PASS=supersecret12345\n");
    wt.write(
        "certs/server.pem",
        "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA\n",
    );
    wt.write("certs/tls.key", "PRIVATE_KEY_MATERIAL\n");
    wt.write("keys/id_rsa", "SSH_RSA_KEY\n");
    wt.write("keys/id_ed25519_deploy", "SSH_ED25519_KEY\n");
    symlink(&outside_secret, wt.path().join("escaped_link.py")).expect("create escaping symlink");

    // 1. Direct `log_path` pointing to `.env*`, `*.pem`, `*.key`, `id_rsa*`, `id_ed25519*`, `..`, or escaping symlink MUST be rejected!
    for forbidden in [
        ".env",
        ".env.production",
        "certs/server.pem",
        "certs/tls.key",
        "keys/id_rsa",
        "keys/id_ed25519_deploy",
        "escaped_link.py",
        "../sec-outside/outside.txt",
    ] {
        let err = handle_diagnose(
            &StubStore,
            &wt.scope(),
            &IntelConfig::default(),
            DiagnoseParams {
                log_path: Some(forbidden.to_string()),
                ..Default::default()
            },
        )
        .unwrap_err();
        assert_eq!(
            err.code(),
            codes::E_ARGUMENT_INVALID,
            "expected E_ARGUMENT_INVALID for {forbidden}, got {err:?}"
        );
    }

    // 2. Stack trace referencing `.env` or an escaping symlink must NEVER attach a source slice!
    let trick_log = wt.write(
        "trick.log",
        ".env:1:1: E501 bad\nescaped_link.py:1:1: E501 escape\n",
    );
    let trick_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(trick_log.to_string_lossy().into_owned()),
            include_slices: Some(true),
            ..Default::default()
        },
    )
    .expect("trick log");
    for c in &trick_resp.result.clusters {
        assert!(c.test_slice.is_none() && c.callee_slice.is_none());
    }
    let trick_json = serde_json::to_string(&trick_resp).unwrap();
    assert!(!trick_json.contains("TOP_SECRET_OUTSIDE_CONTENT"));
    assert!(!trick_json.contains("wJalrXUtnFEMI"));

    // 3. Expanded secret redaction catches AWS_SECRET_ACCESS_KEY, AKIA, ghp_, github_pat_, sk-, Bearer, and PEM headers!
    let fake_akia = ["AKIA", "1234567890ABCDEF"].join("");
    let fake_ghp = ["ghp", "1234567890abcdefghij"].join("_");
    let fake_ghpat = ["github", "pat", "11ABCDEFG0123456789abcdef"].join("_");
    let fake_oa = ["sk", "proj", "abcdef1234567890abcdef"].join("-");
    wt.write(
        "src/leak.py",
        &format!(
            "\
AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY
aws_id = '{fake_akia}'
gh1 = '{fake_ghp}'
gh2 = '{fake_ghpat}'
oa = '{fake_oa}'
hdr = 'Bearer shortBearerTok123'
pem = '''-----BEGIN OPENSSH PRIVATE KEY-----
b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQ=='''
"
        ),
    );
    let leak_log = wt.write(
        "leak.log",
        "src/leak.py:2:1: E501 leak AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY Bearer shortBearerTok123\n",
    );
    let leak_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(leak_log.to_string_lossy().into_owned()),
            include_slices: Some(true),
            budget_tokens: Some(1500),
            ..Default::default()
        },
    )
    .expect("leak redaction");
    let raw_out = serde_json::to_string(&leak_resp).unwrap();
    for secret_sub in [
        "wJalrXUtnFEMI",
        fake_akia.as_str(),
        fake_ghp.as_str(),
        fake_ghpat.as_str(),
        fake_oa.as_str(),
        "shortBearerTok123",
        "BEGIN OPENSSH PRIVATE KEY",
        "b3BlbnNzaC1rZXktdjE",
    ] {
        assert!(
            !raw_out.contains(secret_sub),
            "unredacted secret {secret_sub:?} leaked in diagnose output: {raw_out}"
        );
    }

    // 4. Regression for #226 P1-1: redaction must NEVER corrupt Rust/Go/TS code identifiers,
    //    type annotations, prose `"Bearer authentication"`, or timestamped lines after a truncated PEM!
    for safe_code in [
        "let mut budget = TokenBudget::from_optional(params.budget_tokens, DEFAULT);",
        "pub budget_tokens: Option<u32>,\npub max_output_tokens: Option<u32>,",
        "secret = config.LoadSecret()",
        "// Handles bearer authentication and Bearer credentials validation",
        "const DEFAULT_BUDGET_TOKENS: u32 = 12000000;",
    ] {
        let r = intel_proto::redact_as(safe_code, intel_proto::TextKind::Source);
        assert!(
            !r.redacted && r.text == safe_code,
            "false-positive redaction corrupted safe code {safe_code:?} -> {:?}",
            r.text
        );
    }

    let pem_then_log = "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA0Z3VS5JJcds3xfn/ygWyF8PbnGy0AHB7MhgHcTz6sE2I2yPB\n2026-12-25 03:00:00 ERROR server failed\n";
    let pem_red = intel_proto::redact_secrets(pem_then_log);
    assert!(pem_red.redacted);
    assert!(
        !pem_red.text.contains("MIIEpAIBAAKCAQEA")
            && pem_red
                .text
                .contains("2026-12-25 03:00:00 ERROR server failed"),
        "truncated PEM redaction must preserve subsequent log line, got {:?}",
        pem_red.text
    );
}

#[test]
fn v31_unknown_outcome_unevaluated_tail_preserves_end_prod_env_deny_and_go_race_timeout() {
    use intel_proto::ResponseStatus;

    let wt = TempWorktree::new("v31-log-fixes");
    let wt_str = wt.path().to_string_lossy().into_owned();
    wt.write("go.mod", "module example.com/demo\n\ngo 1.24\n");
    wt.write(
        "q/q_test.go",
        &numbered_lines("// q test", 35, 19, "\tgo Inc()"),
    );
    wt.write("q/q.go", &numbered_lines("// q prod", 20, 6, "\tcounter++"));
    let fake_stripe = ["sk", "live", "1234567890abcdef"].join("_");
    wt.write(
        "config/prod.env",
        &format!("DB_PASS=superSecretProd123\nSTRIPE={fake_stripe}\nURL=postgres://user:pgSecret99@db.internal/app\n"),
    );

    // 1. Queued / running / cancelled jobs (`exit: None`, `terminated_by: None`) with 0 matched
    //    clusters MUST return `ResponseStatus::Unevaluated` (`U_INTEL_UNEVALUATED`), NEVER `Ok`!
    let detach_dir = wt.path().join("detach");
    let running_out = wt.write("detach-logs/running.out", "building crate 1 of 12...\n");
    let running_rec_dir = detach_dir.join("CONFINE-running-1");
    fs::create_dir_all(&running_rec_dir).unwrap();
    fs::write(
        running_rec_dir.join("record.json"),
        serde_json::json!({
            "scope_id": "CONFINE-running-1",
            "name": "running-job",
            "started_at": "2026-12-25T18:00:00Z",
            "phase": "running",
            "stdout_path": running_out,
            "stderr_path": ""
        })
        .to_string(),
    )
    .unwrap();
    let resolver = SystemJobLogResolver::with_detach_dir(detach_dir);
    let running_resp = diagnose_with_options(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        &DiagnoseParams {
            job_name: Some("running-job".to_string()),
            ..Default::default()
        },
        &resolver,
        DiagnoseOptions::default(),
    )
    .expect("diagnose running job");
    assert_eq!(running_resp.status, ResponseStatus::Unevaluated);
    assert_eq!(
        running_resp.code.as_deref(),
        Some(codes::U_INTEL_UNEVALUATED)
    );
    assert!(running_resp
        .message
        .as_deref()
        .unwrap_or("")
        .contains("job outcome unknown or still in progress"));

    // Explicit `exit_code: Some(0)` with 0 failures still returns `ResponseStatus::Ok`!
    let clean_pass_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(running_out.to_string_lossy().into_owned()),
            exit_code: Some(0),
            ..Default::default()
        },
    )
    .expect("explicit exit_code=0");
    assert_eq!(clean_pass_resp.status, ResponseStatus::Ok);
    assert_eq!(clean_pass_resp.result.total_failures, 0);

    // Gate directory with non-zero `.exit` companion and unparsed log -> `Unevaluated`!
    let gate_dir = wt.path().join("gate-unparsed");
    fs::create_dir_all(&gate_dir).unwrap();
    fs::write(
        gate_dir.join("drift.log"),
        "step one ok\ncustom gate says NO: 3 rows drifted\n",
    )
    .unwrap();
    fs::write(gate_dir.join("drift.exit"), "2\n").unwrap();
    let gate_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(gate_dir.to_string_lossy().into_owned()),
            ..Default::default()
        },
    )
    .expect("gate dir nonzero exit");
    assert_eq!(gate_resp.status, ResponseStatus::Unevaluated);
    assert_eq!(gate_resp.code.as_deref(), Some(codes::U_INTEL_UNEVALUATED));

    // 2. `unevaluated` tail excerpt strips `confine: waiting for ` queue lines AND truncates from
    //    the FRONT under tight budgets so the final lines of the log are ALWAYS preserved!
    let mut long_tail_lines = Vec::new();
    for _ in 0..8 {
        long_tail_lines.push(
            "confine: waiting for memory admission on aira.slice: requested ~2048M".to_string(),
        );
    }
    for i in 1..=35 {
        long_tail_lines.push(format!(
            "line-{i:02}: verbose custom tool progress output padding {}",
            "x".repeat(70)
        ));
    }
    long_tail_lines.push("FINAL_LINE_36: custom linker fatal symbol drift".to_string());
    let tail_log = wt.write("long_unparsed.log", &long_tail_lines.join("\n"));
    let tight_tail_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(tail_log.to_string_lossy().into_owned()),
            exit_code: Some(7),
            budget_tokens: Some(140),
            ..Default::default()
        },
    )
    .expect("tight unevaluated tail");
    assert_eq!(tight_tail_resp.status, ResponseStatus::Unevaluated);
    assert!(tight_tail_resp.truncated);
    let joined_w = tight_tail_resp.result.warnings.join("\n");
    assert!(
        !joined_w.contains("waiting for memory admission"),
        "queue notices must be stripped: {joined_w}"
    );
    assert!(
        joined_w.contains("FINAL_LINE_36: custom linker fatal symbol drift"),
        "tail excerpt must preserve the END of the log under tight budget: {joined_w}"
    );

    // 3. Plain `go test -race` (without `-v`): NO double-counting, NO invented `q/testing.go`,
    //    and rerun command includes `-race`!
    let plain_race_log = wt.write(
        "plain_race.log",
        &format!(
            r#"==================
WARNING: DATA RACE
Write at 0x00c0000140a0 by goroutine 7:
  example.com/demo/q.Inc()
      {wt_str}/q/q.go:6 +0x38
  example.com/demo/q.TestRacy.func1()
      {wt_str}/q/q_test.go:19 +0x25

Previous write at 0x00c0000140a0 by goroutine 6:
  example.com/demo/q.Inc()
      {wt_str}/q/q.go:6 +0x38
  example.com/demo/q.TestRacy()
      {wt_str}/q/q_test.go:20 +0x44
==================
--- FAIL: TestRacy (0.01s)
    testing.go:1490: race detected during execution of test
FAIL
FAIL	example.com/demo/q	0.025s
"#
        ),
    );
    let race_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(plain_race_log.to_string_lossy().into_owned()),
            budget_tokens: Some(1200),
            ..Default::default()
        },
    )
    .expect("plain go test -race");
    assert_eq!(
        race_resp.result.total_failures, 1,
        "plain go test -race must not double-count: {:?}",
        race_resp.result.clusters
    );
    let rc0 = &race_resp.result.clusters[0];
    assert_eq!(rc0.file.as_deref(), Some("q/q_test.go"));
    assert_eq!(rc0.callee_file.as_deref(), Some("q/q.go"));
    assert_eq!(rc0.rule_doc.as_deref(), Some("go:race"));
    assert_eq!(
        rc0.rerun_cmd.as_deref(),
        Some("go test -race -run ^TestRacy$ ./q")
    );

    // 4. `=== NAME` context switch, `t.Log` before `t.Fatal`, and Go timeout `running tests:` rerun!
    let timeout_and_name_log = wt.write(
        "go_timeout_and_name.log",
        &format!(
            r#"=== RUN   TestLogThenFail
=== PAUSE TestLogThenFail
=== RUN   TestOtherPass
--- PASS: TestOtherPass (0.00s)
=== NAME  TestLogThenFail
    q_test.go:10: setup: using temp dir
    q_test.go:19: got 1, want 2
--- FAIL: TestLogThenFail (0.01s)
FAIL	example.com/demo/q	0.02s
panic: test timed out after 2s
	running tests:
		TestSlow (2s)

goroutine 7 [running]:
testing.(*M).startAlarm.func1()
	/usr/local/go/src/testing/testing.go:2373 +0x385

goroutine 6 [chan receive]:
example.com/demo/q.TestSlow(0xc00011c820)
	{wt_str}/q/q_test.go:19 +0x45
FAIL	example.com/demo/q	2.005s
"#
        ),
    );
    let tn_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(timeout_and_name_log.to_string_lossy().into_owned()),
            budget_tokens: Some(1500),
            ..Default::default()
        },
    )
    .expect("go timeout and === NAME");
    assert_eq!(tn_resp.result.clusters.len(), 2);
    let log_fail_c = tn_resp
        .result
        .clusters
        .iter()
        .find(|c| c.summary.contains("TestLogThenFail"))
        .expect("TestLogThenFail cluster");
    assert_eq!(log_fail_c.line, Some(19));
    assert!(log_fail_c.summary.contains("got 1, want 2"));

    let timeout_c = tn_resp
        .result
        .clusters
        .iter()
        .find(|c| c.summary.contains("timed out after 2s"))
        .expect("TestSlow timeout cluster");
    assert!(timeout_c.summary.contains("FAIL TestSlow:"));
    assert_eq!(
        timeout_c.rerun_cmd.as_deref(),
        Some("go test -run ^TestSlow$ ./q")
    );

    // 5. `config/prod.env` (`*.env`) denied directly and never sliced when cited by a log!
    let env_err = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some("config/prod.env".to_string()),
            ..Default::default()
        },
    )
    .unwrap_err();
    assert_eq!(env_err.code(), codes::E_ARGUMENT_INVALID);

    let cite_env_log = wt.write(
        "cite_prod_env.log",
        &format!("config/prod.env:1:1: E501 bad DB_PASS=superSecretProd123 {fake_stripe} postgres://user:pgSecret99@db.internal/app\n"),
    );
    let cite_env_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(cite_env_log.to_string_lossy().into_owned()),
            include_slices: Some(true),
            ..Default::default()
        },
    )
    .expect("cite prod.env");
    for c in &cite_env_resp.result.clusters {
        assert!(c.test_slice.is_none() && c.callee_slice.is_none());
    }
    let cite_json = serde_json::to_string(&cite_env_resp).unwrap();
    for secret in [
        "superSecretProd123",
        fake_stripe.as_str(),
        "user:pgSecret99@",
    ] {
        assert!(
            !cite_json.contains(secret),
            "secret {secret:?} leaked in diagnose output: {cite_json}"
        );
    }
}

#[test]
fn v31_review_redaction_never_ran_and_ancestor_secret_dir_regressions() {
    use intel_proto::ResponseStatus;
    // 1. P1-1: masking source code must NEVER corrupt Rust / Go / Python / TS code identifiers
    //    or `"Bearer authentication."` / `"Bearer token-based auth"` prose!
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
            "false-positive log redaction corrupted {safe_sample:?} -> {:?}",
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

    // 2. P1-2: Bare `"never-ran"` (`confineTerminatedNeverRan`) and bare phase/state values
    //    MUST return `ResponseStatus::Unevaluated` (`U_INTEL_UNEVALUATED`) with 0 clusters,
    //    NEVER a fabricated `"killed: never-ran"` cluster!
    let wt = TempWorktree::new("v31-review");
    let empty_run_log = wt.write(
        "never_ran.log",
        "confine: waiting for memory admission (2048M requested)\n",
    );
    for unestablished in [
        "never-ran",
        "never-ran:E_CONFINE_BUSY",
        "in-progress",
        "in-progress:running",
        "starting",
        "admitting",
        "running",
        "queued",
        "outcome-unknown",
        "unevaluated",
    ] {
        let resp = handle_diagnose(
            &StubStore,
            &wt.scope(),
            &IntelConfig::default(),
            DiagnoseParams {
                log_path: Some(empty_run_log.to_string_lossy().into_owned()),
                exit_code: None,
                terminated_by: Some(unestablished.to_string()),
                ..Default::default()
            },
        )
        .unwrap_or_else(|e| panic!("diagnose failed for terminated_by={unestablished}: {e:?}"));
        assert_eq!(
            resp.status,
            ResponseStatus::Unevaluated,
            "terminated_by={unestablished} must be Unevaluated, got {resp:?}"
        );
        assert_eq!(resp.code.as_deref(), Some(codes::U_INTEL_UNEVALUATED));
        assert_eq!(
            resp.result.total_failures, 0,
            "terminated_by={unestablished} must NOT fabricate a killed cluster: {:?}",
            resp.result.clusters
        );
        assert!(resp.result.clusters.is_empty());
    }

    // Also verify detach `record.json` carrying `status.terminated_by = "never-ran"` (Go's exact shape).
    let detach_dir = wt.path().join("detach-never-ran");
    let rec_dir = detach_dir.join("CONFINE-nr-1");
    fs::create_dir_all(&rec_dir).unwrap();
    fs::write(
        rec_dir.join("record.json"),
        serde_json::json!({
            "scope_id": "CONFINE-nr-1",
            "name": "never-ran-job",
            "started_at": "2026-12-25T19:00:00Z",
            "stdout_path": empty_run_log,
            "stderr_path": "",
            "status": { "terminated_by": "never-ran" }
        })
        .to_string(),
    )
    .unwrap();
    let resolver = SystemJobLogResolver::with_detach_dir(detach_dir);
    let detach_nr = diagnose_with_options(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        &DiagnoseParams {
            job_name: Some("never-ran-job".to_string()),
            ..Default::default()
        },
        &resolver,
        DiagnoseOptions::default(),
    )
    .expect("diagnose detach never-ran");
    assert_eq!(detach_nr.status, ResponseStatus::Unevaluated);
    assert_eq!(detach_nr.code.as_deref(), Some(codes::U_INTEL_UNEVALUATED));
    assert_eq!(detach_nr.result.total_failures, 0);
    assert!(detach_nr.result.clusters.is_empty());

    // Real abnormal termination (`"oom"`) still produces `"killed: oom"`!
    let oom_resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some(empty_run_log.to_string_lossy().into_owned()),
            exit_code: Some(137),
            terminated_by: Some("oom".to_string()),
            ..Default::default()
        },
    )
    .expect("diagnose oom");
    assert_eq!(oom_resp.status, ResponseStatus::Ok);
    assert_eq!(oom_resp.result.total_failures, 1);
    assert!(oom_resp.result.clusters[0].summary.contains("killed: oom"));

    // 3. P2-4: Worktree, external log, and gate directory under a `*.env` / `id_rsa*` ancestor
    //    directory must diagnose and slice legitimate files cleanly while still blocking `.env` / `*.env`!
    let outer = TempWorktree::new("v31-anc-outer");
    let outer_canon = fs::canonicalize(outer.path()).expect("canonicalize outer");
    let anc_root = outer_canon.join("test.env").join("id_rsa_fix");
    let repo = anc_root.join("repo");
    let gate_dir = anc_root.join("gate-logs");
    fs::create_dir_all(repo.join("src")).unwrap();
    fs::create_dir_all(repo.join("config")).unwrap();
    fs::create_dir_all(&gate_dir).unwrap();

    fs::write(
        repo.join("src/app.py"),
        "def connect(password=default_password):\n    token = password\n    raise ValueError('bad')\n",
    )
    .unwrap();
    fs::write(repo.join("config/prod.env"), "DB_PASS=secret999\n").unwrap();
    #[cfg(unix)]
    std::os::unix::fs::symlink("../config/prod.env", repo.join("src/sneaky.py")).unwrap();

    let in_wt_log = repo.join("in_wt.log");
    fs::write(&in_wt_log, "src/app.py:3:1: E999 value failed\n").unwrap();
    let ext_log = anc_root.join("ext.log");
    fs::write(&ext_log, "src/app.py:3:1: E999 external value failed\n").unwrap();
    fs::write(
        gate_dir.join("lint.log"),
        "src/app.py:3:1: E999 gate value failed\n",
    )
    .unwrap();
    let ext_prod_env = anc_root.join("prod.env");
    fs::write(&ext_prod_env, "DB_PASS=secret999\n").unwrap();

    let anc_scope = WorktreeScope::new(
        repo.join(".git").display().to_string(),
        repo.display().to_string(),
    );
    for valid_log in [
        "in_wt.log".to_string(),
        in_wt_log.display().to_string(),
        ext_log.display().to_string(),
        gate_dir.display().to_string(),
    ] {
        let resp = handle_diagnose(
            &StubStore,
            &anc_scope,
            &IntelConfig::default(),
            DiagnoseParams {
                log_path: Some(valid_log.clone()),
                include_slices: Some(true),
                ..Default::default()
            },
        )
        .unwrap_or_else(|e| {
            panic!("diagnose failed under test.env ancestor for {valid_log}: {e:?}")
        });
        assert_eq!(resp.result.total_failures, 1);
        let slice = resp.result.clusters[0]
            .test_slice
            .as_ref()
            .expect("worktree slice under test.env ancestor must be attached");
        assert!(
            slice
                .content
                .contains("def connect(password=default_password):"),
            "slice content was missing or falsely redacted: {slice:?}"
        );
    }

    for denied_log in [
        "config/prod.env".to_string(),
        repo.join("config/prod.env").display().to_string(),
        ext_prod_env.display().to_string(),
    ] {
        let err = handle_diagnose(
            &StubStore,
            &anc_scope,
            &IntelConfig::default(),
            DiagnoseParams {
                log_path: Some(denied_log.clone()),
                ..Default::default()
            },
        )
        .unwrap_err();
        assert_eq!(err.code(), codes::E_ARGUMENT_INVALID);
    }

    #[cfg(unix)]
    {
        let sneaky_log = repo.join("sneaky_cite.log");
        fs::write(&sneaky_log, "src/sneaky.py:1:1: E999 sneaky symlink\n").unwrap();
        let sneaky_resp = handle_diagnose(
            &StubStore,
            &anc_scope,
            &IntelConfig::default(),
            DiagnoseParams {
                log_path: Some(sneaky_log.display().to_string()),
                include_slices: Some(true),
                ..Default::default()
            },
        )
        .expect("diagnose citing symlink to prod.env");
        assert!(
            sneaky_resp.result.clusters[0].test_slice.is_none(),
            "symlink to config/prod.env inside worktree must NEVER be sliced"
        );
    }
}

// verifies: AIRA-426
#[test]
fn a_gate_directory_passes_only_when_every_stage_has_its_own_zero_exit() {
    use intel_proto::ResponseStatus;
    let wt = TempWorktree::new("gate-stages");
    let diagnose_dir = |dir: &Path| {
        handle_diagnose(
            &StubStore,
            &wt.scope(),
            &IntelConfig::default(),
            DiagnoseParams {
                log_path: Some(dir.to_string_lossy().into_owned()),
                ..Default::default()
            },
        )
        .expect("gate directory")
    };
    let diagnose = |files: &[(&str, &str)]| {
        let dir = wt.path().join("run");
        let _ = fs::remove_dir_all(&dir);
        for (name, text) in files {
            wt.write(&format!("run/{name}"), text);
        }
        diagnose_dir(&dir)
    };
    let lint = [("lint.log", "All checks passed!\n"), ("lint.exit", "0\n")];

    let passed: &[&[(&str, &str)]] = &[
        &[("pytest.log", "3 passed\n"), ("pytest.exit", "0\n")],
        // One exit file for both streams of a stage, and a stage in a subdirectory.
        &[
            ("unit.stdout.log", "3 passed\n"),
            ("unit.stderr.log", "note\n"),
            ("unit.rc", "0\n"),
            ("sub/build.log", "done\n"),
            ("sub/build.exit", "0\n"),
        ],
        // A log without an extension, and two exit files that agree.
        &[("pytest", "3 passed\n"), ("pytest.exit", "0\n")],
        &[
            ("pytest.log", "3 passed\n"),
            ("pytest.exit", "0\n"),
            ("pytest.rc", "0\n"),
        ],
    ];
    for extra in passed {
        let resp = diagnose(&[&lint[..], extra].concat());
        assert_eq!(resp.status, ResponseStatus::Ok, "{extra:?}: {resp:?}");
    }

    let not_established: &[(&str, &[(&str, &str)])] = &[
        ("pytest.log", &[("pytest.log", "collecting\nKilled\n")]),
        (
            "pytest.log",
            &[("pytest.log", "collecting\n"), ("pytest.exit", "\n")],
        ),
        // The exit file of another directory's stage of the same name.
        ("b/lint.log", &[("b/lint.log", "collecting\n")]),
        // A stage that wrote no log, and whose exit file is empty.
        ("deploy.exit", &[("deploy.exit", "")]),
        // Logs that the scan does not reach (too deep) or does not read (a denied name).
        (
            "not every file",
            &[("a/b/c/d/e/f/deep.log", "collecting\n")],
        ),
        ("not every file", &[("id_rsa", "not a key\n")]),
        // Two exit files of one stage that disagree, in both orders of reading.
        (
            "exited with code 1",
            &[
                ("pytest.log", "boom\n"),
                ("pytest.exit", "1\n"),
                ("pytest.rc", "0\n"),
            ],
        ),
        (
            "exited with code 1",
            &[
                ("pytest.log", "boom\n"),
                ("pytest.exit", "0\n"),
                ("pytest.rc", "1\n"),
            ],
        ),
    ];
    for (why, extra) in not_established {
        let resp = diagnose(&[&lint[..], extra].concat());
        assert_eq!(
            resp.status,
            ResponseStatus::Unevaluated,
            "{extra:?}: {resp:?}"
        );
        let msg = resp.message.unwrap_or_default();
        assert!(msg.contains(why), "{extra:?}: {msg}");
    }

    // A log reached only by a link that leaves the directory.
    #[cfg(unix)]
    {
        wt.write("outside.log", "collecting\n");
        let dir = wt.path().join("run");
        let _ = fs::remove_dir_all(&dir);
        for (name, text) in lint {
            wt.write(&format!("run/{name}"), text);
        }
        std::os::unix::fs::symlink(wt.path().join("outside.log"), dir.join("stage.log")).unwrap();
        let resp = diagnose_dir(&dir);
        assert_eq!(resp.status, ResponseStatus::Unevaluated, "{resp:?}");
        let msg = resp.message.unwrap_or_default();
        assert!(msg.contains("not every file"), "{msg}");
    }
}

#[test]
fn diagnose_slice_inside_a_private_key_shows_no_key_body_and_keeps_code_readable() {
    let wt = TempWorktree::new("key-body");
    let body: Vec<String> = (0..12)
        .map(|i| format!("FAKEKEYBODY{i}{}", "Zm9v".repeat(12)))
        .collect();
    wt.write(
        "tests/key_fixture.py",
        &format!(
            "KEY = \"\"\"\n-----BEGIN RSA PRIVATE KEY-----\n{}\n-----END RSA PRIVATE KEY-----\n\"\"\"\n",
            body.join("\n")
        ),
    );
    wt.write(
        "src/login.py",
        "def login():\n    password = supplied\n    raise ValueError\n",
    );
    wt.write(
        "lint.log",
        "tests/key_fixture.py:9:1: E501 Line too long\nsrc/login.py:3:1: E501 Line too long\n",
    );
    let resp = handle_diagnose(
        &StubStore,
        &wt.scope(),
        &IntelConfig::default(),
        DiagnoseParams {
            log_path: Some("lint.log".into()),
            ..Default::default()
        },
    )
    .expect("diagnose");
    let raw = serde_json::to_string(&resp).unwrap();
    assert!(!raw.contains("FAKEKEYBODY"), "key body leaked: {raw}");
    let slices: Vec<_> = resp
        .result
        .clusters
        .iter()
        .filter_map(|c| c.test_slice.as_ref())
        .collect();
    assert!(slices
        .iter()
        .any(|s| s.path == "tests/key_fixture.py" && s.redacted));
    assert!(slices
        .iter()
        .any(|s| s.path == "src/login.py" && s.content.contains("password = supplied")));
}
