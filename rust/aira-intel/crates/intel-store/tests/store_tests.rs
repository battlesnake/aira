use std::cell::{Cell, RefCell};
use std::collections::{BTreeMap, HashSet};
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::time::{Duration, Instant};

use intel_parse::{encode_scip_index, scip_proto, symbol_info_kind, symbol_role};
use intel_proto::{
    edge_kind, split_identifier_tokens, EdgeConfidence, EmbedScope, IndexStatus, SymbolKind,
};
use intel_store::{
    DeadlineScope, EmbeddingRecord, EmbeddingStore, IndexStore, IndexWriter, SqliteIndexStore,
    StoreError, VectorEncoding, VerifiedCacheEntry, VerifiedCacheStore, WorktreeScope,
};
use tempfile::TempDir;

fn test_temp_dir() -> TempDir {
    let base = PathBuf::from(env!("CARGO_TARGET_TMPDIR"));
    fs::create_dir_all(&base).expect("create CARGO_TARGET_TMPDIR");
    TempDir::new_in(base).expect("create temp dir")
}

fn run_git(dir: &Path, args: &[&str]) -> String {
    let out = Command::new("git")
        .arg("-C")
        .arg(dir)
        .args(args)
        .output()
        .expect("run git");
    assert!(
        out.status.success(),
        "git {} failed in {}: {}",
        args.join(" "),
        dir.display(),
        String::from_utf8_lossy(&out.stderr)
    );
    String::from_utf8_lossy(&out.stdout).trim().to_string()
}

fn init_git_repo(dir: &Path) {
    fs::create_dir_all(dir).expect("mkdir repo");
    run_git(dir, &["init", "-b", "main"]);
    run_git(dir, &["config", "user.name", "Test Bot"]);
    run_git(dir, &["config", "user.email", "test@example.com"]);
}

fn write_rel(root: &Path, rel: &str, content: &str) {
    let path = root.join(rel);
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent).expect("mkdir parent");
    }
    fs::write(path, content).expect("write file");
}

fn make_python_with_target_at_line(target_line: usize) -> String {
    assert!(target_line >= 2);
    let mut lines = Vec::new();
    for i in 1..target_line {
        lines.push(format!("# filler line {i}"));
    }
    lines.push("def target(x):".to_string());
    lines.push("    return helper(x)".to_string());
    lines.push(String::new());
    lines.push("def helper(v):".to_string());
    lines.push("    return v + 1".to_string());
    lines.join("\n") + "\n"
}

/// MANDATORY REGRESSION TEST (PR #4569 line-shift bug):
/// Main checkout has `def target()` at line 31.
/// Linked worktree shifts `def target()` to line 36 (first dirty uncommitted,
/// then committed on a branch). Both `symbols_in_file` and `read_worktree_lines`
/// must immediately report line 36 in the linked worktree while main still sees
/// line 31, with `index_state.overlay_files >= 1`.
#[test]
fn regression_pr4569_linked_worktree_line_shift_dirty_and_committed() {
    let tmp = test_temp_dir();
    let main_dir = tmp.path().join("main-repo");
    let wt_dir = tmp.path().join("linked-wt");
    let cache_dir = tmp.path().join("cache");

    init_git_repo(&main_dir);
    write_rel(
        &main_dir,
        "services/app.py",
        &make_python_with_target_at_line(31),
    );
    run_git(&main_dir, &["add", "."]);
    run_git(
        &main_dir,
        &["commit", "-m", "initial commit with target at line 31"],
    );

    // Create linked worktree on a new branch.
    run_git(
        &main_dir,
        &[
            "worktree",
            "add",
            "-b",
            "feat/shift",
            wt_dir.to_str().unwrap(),
        ],
    );

    let common_dir = fs::canonicalize(main_dir.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let main_scope = WorktreeScope::new(common_dir.clone(), main_dir.to_string_lossy());
    let wt_scope = WorktreeScope::new(common_dir, wt_dir.to_string_lossy());

    let mut store = SqliteIndexStore::with_cache_dir(&cache_dir);

    // Before sync: fail closed.
    let pre_state = store.index_state(&main_scope).unwrap();
    assert_eq!(pre_state.status, IndexStatus::Missing);
    assert!(!pre_state.complete);
    assert!(matches!(
        store.symbols_in_file(&main_scope, "services/app.py"),
        Err(StoreError::IndexNotReady(_))
    ));

    // Index main where `def target()` is at line 31.
    let synced = store.sync(&main_scope, false).unwrap();
    assert_eq!(synced.status, IndexStatus::Ready);
    assert!(synced.complete);
    assert_eq!(synced.overlay_files, 0);

    let main_syms = store
        .symbols_in_file(&main_scope, "services/app.py")
        .unwrap();
    let main_target = main_syms.iter().find(|s| s.name == "target").unwrap();
    assert_eq!(main_target.start_line, 31);
    let main_slice = store
        .read_worktree_lines(&main_scope, "services/app.py", 31, 32)
        .unwrap();
    assert!(main_slice.content.starts_with("def target(x):"));

    // --- Phase 1: Dirty uncommitted edit shifting `def target()` to line 36 in linked worktree ---
    write_rel(
        &wt_dir,
        "services/app.py",
        &make_python_with_target_at_line(36),
    );

    let wt_state_dirty = store.index_state(&wt_scope).unwrap();
    assert_eq!(wt_state_dirty.status, IndexStatus::Ready);
    assert!(wt_state_dirty.complete);
    assert!(wt_state_dirty.overlay_files >= 1);

    let wt_syms_dirty = store.symbols_in_file(&wt_scope, "services/app.py").unwrap();
    let wt_target_dirty = wt_syms_dirty.iter().find(|s| s.name == "target").unwrap();
    assert_eq!(wt_target_dirty.start_line, 36);

    let wt_slice_dirty = store
        .read_worktree_lines(&wt_scope, "services/app.py", 36, 37)
        .unwrap();
    assert!(wt_slice_dirty.content.starts_with("def target(x):"));

    // Main checkout MUST still see line 31 with 0 overlay files.
    let main_syms_still = store
        .symbols_in_file(&main_scope, "services/app.py")
        .unwrap();
    assert_eq!(
        main_syms_still
            .iter()
            .find(|s| s.name == "target")
            .unwrap()
            .start_line,
        31
    );
    assert_eq!(store.index_state(&main_scope).unwrap().overlay_files, 0);

    // --- Phase 2: Commit the shift onto the linked worktree's branch ---
    run_git(&wt_dir, &["add", "services/app.py"]);
    run_git(
        &wt_dir,
        &["commit", "-m", "shift target to line 36 on branch"],
    );

    let wt_state_committed = store.index_state(&wt_scope).unwrap();
    assert!(wt_state_committed.overlay_files >= 1);

    let wt_syms_committed = store.symbols_in_file(&wt_scope, "services/app.py").unwrap();
    let wt_target_committed = wt_syms_committed
        .iter()
        .find(|s| s.name == "target")
        .unwrap();
    assert_eq!(wt_target_committed.start_line, 36);

    let wt_slice_committed = store
        .read_worktree_lines(&wt_scope, "services/app.py", 36, 37)
        .unwrap();
    assert!(wt_slice_committed.content.starts_with("def target(x):"));

    // Branch commit is visible in recent_commits for the linked worktree.
    let wt_commits = store
        .recent_commits(&wt_scope, Some("services/app.py"), 5)
        .unwrap();
    assert_eq!(wt_commits[0].subject, "shift target to line 36 on branch");

    // Main checkout STILL sees line 31!
    let main_syms_after = store
        .symbols_in_file(&main_scope, "services/app.py")
        .unwrap();
    assert_eq!(
        main_syms_after
            .iter()
            .find(|s| s.name == "target")
            .unwrap()
            .start_line,
        31
    );
    let main_slice_after = store
        .read_worktree_lines(&main_scope, "services/app.py", 31, 32)
        .unwrap();
    assert!(main_slice_after.content.starts_with("def target(x):"));
}

#[test]
fn overlay_shadows_deleted_modified_and_untracked_and_respects_gitignore() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    write_rel(&repo, ".gitignore", "ignored.py\n");
    write_rel(&repo, "a.py", "def alpha():\n    return beta()\n");
    write_rel(&repo, "b.py", "def beta():\n    return 1\n");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "base"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    // Delete b.py, modify a.py, add untracked c.py, and add ignored.py.
    fs::remove_file(repo.join("b.py")).unwrap();
    write_rel(&repo, "a.py", "def alpha_renamed():\n    return gamma()\n");
    write_rel(&repo, "c.py", "def gamma():\n    return 42\n");
    write_rel(&repo, "ignored.py", "def secret_ignored():\n    pass\n");

    let state = store.index_state(&scope).unwrap();
    assert_eq!(state.overlay_files, 3); // a.py modified, b.py deleted, c.py untracked; ignored.py excluded

    // Deleted file suppressed in symbols_in_file and find_symbols.
    assert!(store.symbols_in_file(&scope, "b.py").unwrap().is_empty());
    assert!(store.find_symbols(&scope, "beta", 10).unwrap().is_empty());

    // Modified file replaced cleanly (old name gone, new name found).
    assert!(
        store
            .find_symbols(&scope, "alpha_renamed", 10)
            .unwrap()
            .len()
            == 1
    );
    assert!(store
        .find_symbols(&scope, "alpha", 10)
        .unwrap()
        .iter()
        .all(|s| s.name != "alpha"));

    // Untracked file added cleanly.
    let c_syms = store.symbols_in_file(&scope, "c.py").unwrap();
    assert_eq!(c_syms.len(), 1);
    assert_eq!(c_syms[0].name, "gamma");
    assert!(store.find_symbols(&scope, "gamma", 10).unwrap().len() == 1);

    // Ignored file is NOT indexed in overlay.
    assert!(store
        .find_symbols(&scope, "secret_ignored", 10)
        .unwrap()
        .is_empty());

    // Edges reflect live overlay (`alpha_renamed` calls `gamma`).
    let callers = store.edges_to(&scope, "c.py::gamma").unwrap();
    assert!(callers
        .iter()
        .any(|e| e.src == "a.py::alpha_renamed" && e.kind == edge_kind::CALLS));

    // Rapid same-second edit with identical byte length must invalidate cache immediately!
    write_rel(&repo, "c.py", "def delta():\n    return 42\n");
    let c_syms2 = store.symbols_in_file(&scope, "c.py").unwrap();
    assert_eq!(c_syms2[0].name, "delta");
    assert!(store.overlay_cache_len() >= 1);
}

#[test]
fn incremental_blob_sync_exclude_globs_docs_ledger_citations_and_commits() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    let config_json = r#"{
  "schema": 2,
  "project": { "slug": "demo", "prefixes": ["VR"] },
  "store": {
    "format": "entry-v1",
    "dir": "entries",
    "classes": [
      {
        "name": "requirement",
        "prefixes": ["VR"],
        "statuses": ["open", "done", "superseded"],
        "dead": ["superseded"],
        "default_status": "open"
      }
    ]
  },
  "intel": {
    "exclude_globs": ["vendor/**"],
    "docs": {
      "weights": [
        { "glob": "docs/architecture/**", "weight": 120 },
        { "glob": "docs/retired/**", "weight": 5, "retired": true }
      ]
    }
  }
}"#;
    write_rel(&repo, ".aira/config", config_json);
    write_rel(
        &repo,
        "entries/VR-207.md",
        "---\nstatus: open\nowner: core\n---\n**Mesh routing invariant**\n\nService A routes through mesh.\n",
    );
    write_rel(
        &repo,
        "entries/VR-100.md",
        "---\nstatus: superseded\nsuperseded_by: VR-207\n---\nOld routing rule.\n",
    );
    write_rel(
        &repo,
        "src/router.py",
        "# covers: VR-207\ndef route_mesh(req):\n    return req\n",
    );
    write_rel(
        &repo,
        "tests/test_router.py",
        "# verifies: VR-207\ndef test_route_mesh():\n    assert route_mesh(1) == 1\n",
    );
    write_rel(
        &repo,
        "vendor/skip.py",
        "def should_not_exist():\n    pass\n",
    );
    write_rel(
        &repo,
        "docs/architecture/mesh.md",
        "# Mesh Routing\n\n## §1.1 Design\n\nActive mesh routing specification.\n",
    );
    write_rel(
        &repo,
        "docs/retired/old_mesh.md",
        "# Mesh Routing\n\n## Legacy Design\n\nRetired mesh routing specification.\n",
    );

    run_git(&repo, &["add", "."]);
    run_git(
        &repo,
        &["commit", "-m", "feat(mesh): implement VR-207 routing"],
    );

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);

    // First sync indexes all non-excluded files.
    let (state1, report1) = store.sync_with_report(&scope, false).unwrap();
    assert_eq!(state1.status, IndexStatus::Ready);
    assert!(report1.files_indexed >= 7);
    assert_eq!(report1.files_skipped, 0);

    // Excluded vendor file is absent.
    assert!(store
        .find_symbols(&scope, "should_not_exist", 10)
        .unwrap()
        .is_empty());

    // Second sync without changes skips every file.
    let (_, report2) = store.sync_with_report(&scope, false).unwrap();
    assert_eq!(report2.files_indexed, 0);
    assert_eq!(report2.files_skipped, report1.files_indexed);

    // Modify 1 file, commit, and verify incremental sync only re-indexes 1 file.
    write_rel(
        &repo,
        "src/router.py",
        "# covers: VR-207\ndef route_mesh(req):\n    return req + 1\n",
    );
    run_git(&repo, &["add", "src/router.py"]);
    run_git(&repo, &["commit", "-m", "fix(mesh): adjust VR-207 return"]);
    let (_, report3) = store.sync_with_report(&scope, false).unwrap();
    assert_eq!(report3.files_indexed, 1);
    assert_eq!(report3.files_skipped, report1.files_indexed - 1);

    // Ledger entries (active vs dead).
    let vr207 = store.ledger_entry(&scope, "VR-207").unwrap().unwrap();
    assert_eq!(vr207.class.as_deref(), Some("requirement"));
    assert_eq!(vr207.status, "open");
    assert!(!vr207.is_dead);
    assert_eq!(vr207.title, "Mesh routing invariant");

    let vr100 = store.ledger_entry(&scope, "VR-100").unwrap().unwrap();
    assert_eq!(vr100.status, "superseded");
    assert!(vr100.is_dead);

    // Citations (`covers:` and `verifies:`) persisted as graph edges.
    let cite_edges = store.edges_to(&scope, "VR-207").unwrap();
    assert!(cite_edges
        .iter()
        .any(|e| e.kind == edge_kind::COVERS && e.file == "src/router.py"));
    assert!(cite_edges
        .iter()
        .any(|e| e.kind == edge_kind::VERIFIES && e.file == "tests/test_router.py"));

    // Docs search ranks high-weight active doc ahead of retired doc.
    let docs = store.search_docs(&scope, "mesh routing", 10).unwrap();
    assert!(docs.len() >= 2);
    assert_eq!(docs[0].path, "docs/architecture/mesh.md");
    assert!(!docs[0].retired);
    assert_eq!(docs[0].weight, 120);
    assert!(docs
        .iter()
        .any(|d| d.path == "docs/retired/old_mesh.md" && d.retired));

    // Commits indexed with ledger_ids.
    let commits = store
        .recent_commits(&scope, Some("src/router.py"), 5)
        .unwrap();
    assert_eq!(commits.len(), 2);
    assert!(commits[0].ledger_ids.contains(&"VR-207".to_string()));
}

#[test]
fn scip_ingestion_upgrades_ast_edges_to_scip_confidence() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    write_rel(&repo, "a.py", "def caller():\n    return target()\n");
    write_rel(&repo, "b.py", "def target():\n    return 1\n");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "init"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    // Before SCIP: edge confidence is Ast.
    let pre_edges = store.edges_from(&scope, "a.py::caller").unwrap();
    assert_eq!(pre_edges.len(), 1);
    assert_eq!(pre_edges[0].confidence, EdgeConfidence::Ast);

    // Craft SCIP index upgrading the call on line 2 of a.py.
    let caller_scip = "scip-python python demo 0.1 caller().".to_string();
    let target_scip = "scip-python python demo 0.1 target().".to_string();
    let index = scip_proto::Index {
        metadata: None,
        documents: vec![
            scip_proto::Document {
                language: "python".to_string(),
                relative_path: "b.py".to_string(),
                occurrences: vec![scip_proto::Occurrence {
                    range: vec![0, 4, 10],
                    symbol: target_scip.clone(),
                    symbol_roles: symbol_role::DEFINITION,
                    override_documentation: vec![],
                    syntax_kind: 0,
                    enclosing_range: vec![0, 0, 1, 12],
                }],
                symbols: vec![scip_proto::SymbolInformation {
                    symbol: target_scip.clone(),
                    documentation: vec![],
                    relationships: vec![],
                    kind: symbol_info_kind::FUNCTION,
                    display_name: "target".to_string(),
                    signature_documentation: None,
                    enclosing_symbol: String::new(),
                }],
            },
            scip_proto::Document {
                language: "python".to_string(),
                relative_path: "a.py".to_string(),
                occurrences: vec![
                    scip_proto::Occurrence {
                        range: vec![0, 4, 10],
                        symbol: caller_scip.clone(),
                        symbol_roles: symbol_role::DEFINITION,
                        override_documentation: vec![],
                        syntax_kind: 0,
                        enclosing_range: vec![0, 0, 1, 20],
                    },
                    scip_proto::Occurrence {
                        range: vec![1, 11, 17], // line 2
                        symbol: target_scip.clone(),
                        symbol_roles: symbol_role::READ_ACCESS,
                        override_documentation: vec![],
                        syntax_kind: 0,
                        enclosing_range: vec![],
                    },
                ],
                symbols: vec![scip_proto::SymbolInformation {
                    symbol: caller_scip,
                    documentation: vec![],
                    relationships: vec![],
                    kind: symbol_info_kind::FUNCTION,
                    display_name: "caller".to_string(),
                    signature_documentation: None,
                    enclosing_symbol: String::new(),
                }],
            },
        ],
        external_symbols: vec![],
    };

    let scip_file = tmp.path().join("index.scip");
    fs::write(&scip_file, encode_scip_index(&index)).unwrap();

    let count = store.ingest_scip_file(&scope, &scip_file).unwrap();
    assert!(count >= 1);

    let post_edges = store.edges_from(&scope, "a.py::caller").unwrap();
    assert!(post_edges.iter().any(|e| {
        e.confidence == EdgeConfidence::Scip
            && e.dst == "b.py::target"
            && e.kind == edge_kind::CALLS
    }));
}

#[test]
fn embeddings_f32_f16_cosine_search_and_verified_cache_invalidation() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let db_path = tmp.path().join("custom.sqlite");
    init_git_repo(&repo);

    write_rel(&repo, "lib.py", "def compute():\n    return 1\n");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "v1"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_db_path(&db_path);
    store.sync(&scope, false).unwrap();

    // Upsert f32 and f16 embeddings and verify cosine search ranking.
    store
        .upsert_embedding(
            &scope,
            &EmbeddingRecord {
                key: "doc:routing".to_string(),
                kind: "doc".to_string(),
                path: Some("docs/routing.md".to_string()),
                blob_sha: Some("blob1".to_string()),
                model: "bge-m3".to_string(),
                encoding: VectorEncoding::F32,
                vector: vec![1.0, 0.0, 0.0],
            },
        )
        .unwrap();
    store
        .upsert_embedding(
            &scope,
            &EmbeddingRecord {
                key: "doc:storage".to_string(),
                kind: "doc".to_string(),
                path: Some("docs/storage.md".to_string()),
                blob_sha: Some("blob2".to_string()),
                model: "bge-m3".to_string(),
                encoding: VectorEncoding::F16,
                vector: vec![0.5, 0.5, 0.0],
            },
        )
        .unwrap();

    let fetched = store.get_embedding(&scope, "doc:storage").unwrap().unwrap();
    assert_eq!(fetched.encoding, VectorEncoding::F16);
    assert!((fetched.vector[0] - 0.5).abs() < 0.01);

    let hits = store
        .search_embeddings(&scope, &[0.99, 0.01, 0.0], Some("doc"), 5)
        .unwrap();
    assert_eq!(hits.len(), 2);
    assert_eq!(hits[0].key, "doc:routing");
    assert!(hits[0].score > hits[1].score);

    // Verified cache put/get + auto-invalidation on blob change during sync.
    let lib_blob = run_git(&repo, &["rev-parse", "HEAD:lib.py"]);
    let mut cited = BTreeMap::new();
    cited.insert("lib.py".to_string(), lib_blob.clone());
    store
        .put_verified_cache(
            &scope,
            &VerifiedCacheEntry {
                key: "q:compute".to_string(),
                cited_blobs: cited,
                brief_json: r#"{"status":"ok"}"#.to_string(),
                created_at: 1_700_000_000,
            },
        )
        .unwrap();
    assert!(store
        .get_verified_cache(&scope, "q:compute")
        .unwrap()
        .is_some());

    // Change lib.py, commit, and sync -> old blob invalidated automatically!
    write_rel(&repo, "lib.py", "def compute():\n    return 2\n");
    run_git(&repo, &["add", "lib.py"]);
    run_git(&repo, &["commit", "-m", "v2"]);
    store.sync(&scope, false).unwrap();

    assert!(store
        .get_verified_cache(&scope, "q:compute")
        .unwrap()
        .is_none());

    // Manual invalidation by blob SHA.
    let mut cited2 = BTreeMap::new();
    cited2.insert("lib.py".to_string(), "deadbeef".to_string());
    store
        .put_verified_cache(
            &scope,
            &VerifiedCacheEntry {
                key: "q:manual".to_string(),
                cited_blobs: cited2,
                brief_json: r#"{"status":"ok"}"#.to_string(),
                created_at: 1_700_000_001,
            },
        )
        .unwrap();
    assert_eq!(
        store
            .invalidate_verified_cache_by_blob(&scope, "deadbeef")
            .unwrap(),
        1
    );
    assert!(store
        .get_verified_cache(&scope, "q:manual")
        .unwrap()
        .is_none());
}

#[test]
fn read_worktree_lines_redacts_secrets_and_blocks_traversal() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    write_rel(
        &repo,
        "cfg.py",
        "TOKEN = \"ghp_1234567890abcdef1234567890abcdef\"\nOK = 1\n",
    );
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "cfg"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let store = SqliteIndexStore::with_cache_dir(&cache);

    let slice = store.read_worktree_lines(&scope, "cfg.py", 1, 2).unwrap();
    assert!(slice.redacted);
    assert!(slice.content.contains("[REDACTED]"));
    assert!(!slice.content.contains("ghp_1234567890"));

    // Path traversal blocked.
    assert!(store
        .read_worktree_lines(&scope, "../etc/passwd", 1, 1)
        .is_err());
}

#[test]
fn symbols_and_store_handle_all_six_languages_end_to_end() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    write_rel(&repo, "a.py", "def py_fn():\n    pass\n");
    write_rel(&repo, "b.ts", "export interface TsIface { id: string }\n");
    write_rel(&repo, "c.rs", "pub struct RsStruct { pub x: i32 }\n");
    write_rel(&repo, "d.go", "package p\ntype GoStruct struct{}\n");
    write_rel(&repo, "e.c", "int c_fn(void) { return 0; }\n");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "multi-lang"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    assert_eq!(
        store.find_symbols(&scope, "py_fn", 5).unwrap()[0].kind,
        SymbolKind::Function
    );
    assert_eq!(
        store.find_symbols(&scope, "TsIface", 5).unwrap()[0].kind,
        SymbolKind::Interface
    );
    assert_eq!(
        store.find_symbols(&scope, "RsStruct", 5).unwrap()[0].kind,
        SymbolKind::Struct
    );
    assert_eq!(
        store.find_symbols(&scope, "GoStruct", 5).unwrap()[0].kind,
        SymbolKind::Struct
    );
    assert_eq!(
        store.find_symbols(&scope, "c_fn", 5).unwrap()[0].kind,
        SymbolKind::Function
    );
}

#[test]
fn overlay_shadows_docs_and_ledger_and_handles_schema1_and_fts_punctuation() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    write_rel(
        &repo,
        ".aira/tickets/AIRA-1.md",
        "---\n{\"schema\":1,\"id\":\"AIRA-1\",\"title\":\"Initial ticket\",\"status\":\"open\",\"kind\":\"bug\"}\n---\nBody text.\n",
    );
    write_rel(
        &repo,
        "docs/guide.md",
        "# Guide\n\n## Alpha\nOld content.\n",
    );
    write_rel(&repo, "src/app.py", "def run_fast():\n    return 1\n");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "init"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    // Schema-1 ticket parsed.
    let t1 = store.ledger_entry(&scope, "AIRA-1").unwrap().unwrap();
    assert_eq!(t1.title, "Initial ticket");
    assert!(!t1.is_dead);

    // Edit ticket and doc in working tree without re-syncing.
    write_rel(
        &repo,
        ".aira/tickets/AIRA-1.md",
        "---\n{\"schema\":1,\"id\":\"AIRA-1\",\"title\":\"Closed ticket\",\"status\":\"done\",\"kind\":\"bug\"}\n---\nDone.\n",
    );
    write_rel(
        &repo,
        "docs/guide.md",
        "# Guide\n\n## Beta\nLive worktree quantum flux docs.\n",
    );

    let t1_live = store.ledger_entry(&scope, "AIRA-1").unwrap().unwrap();
    assert_eq!(t1_live.title, "Closed ticket");
    assert!(t1_live.is_dead);

    let sections_live = store.doc_sections(&scope, "docs/guide.md").unwrap();
    assert!(sections_live.iter().any(|s| s.heading == "Beta"));
    assert!(sections_live.iter().all(|s| s.heading != "Alpha"));

    let search_live = store.search_docs(&scope, "quantum flux", 5).unwrap();
    assert!(!search_live.is_empty());
    assert_eq!(search_live[0].heading, "Beta");
    assert!(search_live.iter().all(|s| s.heading != "Alpha"));

    // Hostile FTS5 punctuation queries never fail with syntax errors.
    let _ = store
        .find_symbols(&scope, "foo::bar(x) -baz* \"quoted\" OR NOT", 5)
        .unwrap();
    let _ = store
        .search_docs(&scope, "§3.2 \"hello\" (a OR b) -not*", 5)
        .unwrap();

    // Verify SQLite WAL mode and user_version migration metadata.
    let db_path = store.db_path_for_scope(&scope);
    assert!(db_path.exists());
    let conn = rusqlite::Connection::open(&db_path).unwrap();
    let journal: String = conn
        .query_row("PRAGMA journal_mode;", [], |r| r.get(0))
        .unwrap();
    assert_eq!(journal.to_ascii_lowercase(), "wal");
    let user_ver: i32 = conn
        .query_row("PRAGMA user_version;", [], |r| r.get(0))
        .unwrap();
    assert_eq!(user_ver, intel_store::SCHEMA_VERSION);

    // Fail-closed test: if meta.status is forced to 'building', queries return IndexNotReady.
    conn.execute(
        "UPDATE meta SET value = 'building' WHERE key = 'status'",
        [],
    )
    .unwrap();
    conn.execute("UPDATE meta SET value = '0' WHERE key = 'complete'", [])
        .unwrap();
    drop(conn);

    let building_state = store.index_state(&scope).unwrap();
    assert_eq!(building_state.status, IndexStatus::Building);
    assert!(!building_state.complete);
    assert!(matches!(
        store.symbols_in_file(&scope, "src/app.py"),
        Err(StoreError::IndexNotReady(_))
    ));

    // Re-syncing recovers cleanly to Ready.
    let recovered = store.sync(&scope, false).unwrap();
    assert_eq!(recovered.status, IndexStatus::Ready);
    assert!(recovered.complete);
}

#[test]
fn bulk_purge_avoids_fts_full_scans_and_skips_unparseable_files() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    // 1. Create code files with >1,000 symbols plus unparseable corpus/binary files.
    for f in 0..20 {
        let mut src = String::new();
        for s in 0..55 {
            src.push_str(&format!("def fn_{f}_{s}():\n    return {s}\n\n"));
        }
        write_rel(&repo, &format!("src/mod_{f}.py"), &src);
    }
    write_rel(&repo, "docs/guide.md", "# Guide\n\n## Alpha\nBody.\n");
    write_rel(&repo, "corpus/circuit.cir", "* SPICE netlist\nR1 1 0 1k\n");
    fs::create_dir_all(repo.join("corpus")).unwrap();
    fs::write(repo.join("corpus/blob.bin"), [0u8, 1, 2, 3, 255]).unwrap();

    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "initial corpus"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    let (_, initial_sync) = store.sync_with_report(&scope, false).unwrap();
    assert!(
        initial_sync.symbols_indexed >= 1100,
        "expected >=1100 symbols, got {}",
        initial_sync.symbols_indexed
    );

    // Unparseable `.cir` and `.bin` files must not be stored in `files`.
    let db_path = store.db_path_for_scope(&scope);
    let conn = rusqlite::Connection::open(&db_path).unwrap();
    let corpus_rows: i64 = conn
        .query_row(
            "SELECT COUNT(*) FROM files WHERE path LIKE 'corpus/%'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(corpus_rows, 0, "unparseable corpus files should be skipped");

    // 2. Simulate an existing pre-fix DB containing 600 stale excluded/deleted file rows
    //    (plus deleting 2 real code files so FTS rebuild also exercises symbol removal).
    {
        let tx = conn.unchecked_transaction().unwrap();
        for i in 0..600 {
            tx.execute(
                "INSERT INTO files (path, blob_sha, language, kind, line_count, indexed_at)
                 VALUES (?1, ?2, 'text', 'other', 10, 0)",
                rusqlite::params![format!("legacy/deck_{i}.ng42"), format!("deadbeef{i:06}")],
            )
            .unwrap();
        }
        tx.commit().unwrap();
    }
    drop(conn);

    fs::remove_file(repo.join("src/mod_0.py")).unwrap();
    fs::remove_file(repo.join("src/mod_1.py")).unwrap();
    run_git(&repo, &["add", "-A"]);
    run_git(&repo, &["commit", "-m", "drop two modules"]);

    let start = std::time::Instant::now();
    let (state, _) = store.sync_with_report(&scope, false).unwrap();
    let elapsed = start.elapsed();
    assert_eq!(state.status, IndexStatus::Ready);
    // Under unoptimized debug builds with parallel git/sqlite tests, sync takes ~150-800ms
    // (vs >10s with the old O(N_deleted * N_fts_rows) per-file FTS5 scan). It took up to 2.8 s
    // next to the other tests on a machine with a load of 100 on 16 CPUs.
    assert!(
        elapsed.as_millis() < 5000,
        "bulk purge of 602 files with 1,100 symbols took {:?} (want <5000ms)",
        elapsed
    );

    // Verify FTS symbols stayed consistent: deleted module gone, remaining modules searchable.
    let gone = store.find_symbols(&scope, "fn_0_0", 5).unwrap();
    assert!(gone.is_empty(), "deleted symbol should be absent from FTS");
    let kept = store.find_symbols(&scope, "fn_10_10", 5).unwrap();
    assert!(
        kept.iter().any(|s| s.name == "fn_10_10"),
        "surviving symbol should remain searchable in FTS"
    );
}

#[test]
fn large_index_find_symbols_and_search_docs_stay_subsecond() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    write_rel(
        &repo,
        "src/stripe_webhook.py",
        "def verify_stripe_webhook_signature(payload, sig):\n    return True\n",
    );
    write_rel(
        &repo,
        "docs/webhooks.md",
        "# Webhooks\n\n## Stripe Signature Verification\nHow to verify Stripe webhook signatures via HMAC-SHA256.\n",
    );
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "seed stripe webhook"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    // Inflate the SQLite DB to simulate a large repo (12,000 symbols + 1,500 multi-KB doc sections).
    let db_path = store.db_path_for_scope(&scope);
    let conn = rusqlite::Connection::open(&db_path).unwrap();
    let filler_body =
        "Lorem ipsum dolor sit amet webhook verification pipeline metadata. ".repeat(40);
    {
        let tx = conn.unchecked_transaction().unwrap();
        {
            let mut ins_sym = tx
                .prepare(
                    "INSERT INTO symbols (id, name, qualified_name, kind, language, file, start_line, end_line, signature, parent_symbol, is_test, blob_sha)
                     VALUES (?1, ?2, ?3, 'function', 'python', ?4, 1, 5, ?5, NULL, 0, 'sha')",
                )
                .unwrap();
            let mut ins_fts_sym = tx
                .prepare(
                    "INSERT INTO fts_symbols
                     (symbol_id, name, ident_tokens, qualified_name, file, path_tokens, signature)
                     VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)",
                )
                .unwrap();
            for i in 0..12_000 {
                let id = format!("src/gen_{i}.py::verify_item_{i}");
                let name = format!("verify_item_{i}");
                let ident_tokens = split_identifier_tokens(&name);
                let file = format!("src/gen_{i}.py");
                let path_tokens = split_identifier_tokens(&file);
                let sig = format!("def verify_item_{i}(ctx, payload)");
                ins_sym
                    .execute(rusqlite::params![id, name, name, file, sig])
                    .unwrap();
                ins_fts_sym
                    .execute(rusqlite::params![
                        id,
                        name,
                        ident_tokens,
                        name,
                        file,
                        path_tokens,
                        sig
                    ])
                    .unwrap();
            }
            let mut ins_doc = tx
                .prepare(
                    "INSERT INTO doc_sections (path, heading, level, section_num, slug, start_line, end_line, token_estimate, weight, retired, blob_sha, body_text)
                     VALUES (?1, ?2, 2, NULL, ?3, 1, 20, 400, 50, 0, 'sha', ?4)",
                )
                .unwrap();
            let mut ins_fts_doc = tx
                .prepare(
                    "INSERT INTO fts_docs
                     (section_id, path, path_tokens, heading, heading_tokens, slug, body_text)
                     VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)",
                )
                .unwrap();
            for i in 0..1_500 {
                let path = format!("docs/gen_{i}.md");
                let path_tokens = split_identifier_tokens(&path);
                let heading = format!("Pipeline Verification Section {i}");
                let heading_tokens = split_identifier_tokens(&heading);
                let slug = format!("pipeline-verification-section-{i}");
                ins_doc
                    .execute(rusqlite::params![path, heading, slug, filler_body])
                    .unwrap();
                let row_id = tx.last_insert_rowid();
                ins_fts_doc
                    .execute(rusqlite::params![
                        row_id,
                        path,
                        path_tokens,
                        heading,
                        heading_tokens,
                        slug,
                        filler_body
                    ])
                    .unwrap();
            }
        }
        tx.commit().unwrap();
    }
    drop(conn);

    // Run a realistic scout query sequence under an RPC overlay scope and assert sub-second latency.
    let _guard = store.begin_rpc_overlay_scope();
    let start = std::time::Instant::now();
    let syms_multi = store
        .find_symbols(&scope, "stripe webhook verify signatures", 15)
        .unwrap();
    let syms_stripe = store.find_symbols(&scope, "stripe", 8).unwrap();
    let syms_verify = store.find_symbols(&scope, "verify", 8).unwrap();
    let docs_multi = store
        .search_docs(&scope, "stripe webhook verify signatures", 12)
        .unwrap();
    let docs_stripe = store.search_docs(&scope, "stripe", 6).unwrap();
    let docs_verify = store.search_docs(&scope, "verify", 6).unwrap();
    let elapsed = start.elapsed();

    assert!(
        elapsed.as_millis() < 1000,
        "large-index scout retrieval queries took {:?} (want <1000ms)",
        elapsed
    );
    assert_eq!(syms_multi[0].name, "verify_stripe_webhook_signature");
    assert!(syms_stripe
        .iter()
        .any(|s| s.name == "verify_stripe_webhook_signature"));
    assert!(!syms_verify.is_empty());
    assert_eq!(docs_multi[0].path, "docs/webhooks.md");
    assert!(docs_stripe.iter().any(|d| d.path == "docs/webhooks.md"));
    assert!(!docs_verify.is_empty());
}

#[test]
fn v2_identifier_aware_find_symbols_matches_snake_pascal_and_overlay() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    write_rel(
        &repo,
        "services/billing/webhook.py",
        "def verify_webhook_signature(payload, sig):\n    return True\n\ndef unrelated_helper():\n    return False\n",
    );
    write_rel(
        &repo,
        "internal/codes/codes.go",
        "package codes\n\nfunc ExitForCode(code string) int {\n\treturn 2\n}\n",
    );
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "seed symbols"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    // snake_case identifier splitting
    let webhook_hits = store.find_symbols(&scope, "webhook signature", 5).unwrap();
    assert!(!webhook_hits.is_empty());
    assert_eq!(webhook_hits[0].name, "verify_webhook_signature");

    // PascalCase identifier splitting
    let exit_hits = store.find_symbols(&scope, "exit code", 5).unwrap();
    assert!(!exit_hits.is_empty());
    assert_eq!(exit_hits[0].name, "ExitForCode");

    // Live worktree overlay with identifier splitting (dirty + untracked files)
    write_rel(
        &repo,
        "services/billing/overlay_check.py",
        "def validate_payment_token(tok):\n    return tok != ''\n",
    );
    let overlay_hits = store.find_symbols(&scope, "payment token", 5).unwrap();
    assert!(!overlay_hits.is_empty());
    assert_eq!(overlay_hits[0].name, "validate_payment_token");
}

#[test]
fn v2_find_files_bm25_and_overlay_semantics() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    write_rel(
        &repo,
        "internal/daemon/confine_wait.go",
        "package daemon\n\nfunc WaitConfine() {}\n",
    );
    write_rel(
        &repo,
        "internal/daemon/server.go",
        "package daemon\n\nfunc Serve() {}\n",
    );
    write_rel(
        &repo,
        "services/auth/oauth_callback.py",
        "def handle_callback():\n    pass\n",
    );
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "seed files"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    // Base FTS5 path token search
    let files = store.find_files(&scope, "confine wait", 5).unwrap();
    assert!(!files.is_empty());
    assert_eq!(files[0], "internal/daemon/confine_wait.go");

    // Untracked file appears immediately via overlay
    write_rel(
        &repo,
        "services/billing/stripe_invoice.py",
        "def build_invoice():\n    return {}\n",
    );
    let inv = store.find_files(&scope, "stripe invoice", 5).unwrap();
    assert!(!inv.is_empty());
    assert_eq!(inv[0], "services/billing/stripe_invoice.py");

    // Modified file appears once without duplication
    write_rel(
        &repo,
        "internal/daemon/confine_wait.go",
        "package daemon\n\nfunc WaitConfineUpdated() {}\n",
    );
    let mod_files = store.find_files(&scope, "confine wait", 5).unwrap();
    assert_eq!(
        mod_files
            .iter()
            .filter(|p| p.as_str() == "internal/daemon/confine_wait.go")
            .count(),
        1
    );

    // Deleted file is immediately suppressed by overlay
    fs::remove_file(repo.join("internal/daemon/confine_wait.go")).unwrap();
    let after_del = store.find_files(&scope, "confine wait", 5).unwrap();
    assert!(after_del
        .iter()
        .all(|p| p != "internal/daemon/confine_wait.go"));
}

#[test]
fn v2_natural_language_or_query_with_missing_word_avoids_zero_result_trap() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    write_rel(
        &repo,
        ".aira/config",
        r#"{
  "schema": 2,
  "intel": {
    "docs": {
      "weights": [
        { "glob": "docs/active/**", "weight": 100 },
        { "glob": "docs/retired/**", "weight": 10, "retired": true }
      ]
    }
  }
}"#,
    );
    write_rel(
        &repo,
        "services/stripe_webhook.py",
        "def verify_stripe_webhook_signature(payload, header):\n    return True\n",
    );
    write_rel(
        &repo,
        "docs/active/stripe_webhooks.md",
        "# Stripe Webhook Signature Verification\n\nValidate payload HMAC header before dispatch.\n",
    );
    write_rel(
        &repo,
        "docs/retired/old_webhooks.md",
        "# Stripe Webhook Signature Verification\n\nValidate payload header nonexistentword legacy.\n",
    );
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "seed nl query repo"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    // 6-word natural-language query with 1 word completely absent from active code/docs
    let query = "verify stripe webhook signature payload nonexistentword";

    let syms = store.find_symbols(&scope, query, 5).unwrap();
    assert!(
        !syms.is_empty(),
        "OR query with 1 missing word must not return 0 symbol hits"
    );
    assert_eq!(syms[0].name, "verify_stripe_webhook_signature");

    let files = store.find_files(&scope, query, 5).unwrap();
    assert!(
        !files.is_empty(),
        "OR query with 1 missing word must not return 0 file hits"
    );
    assert_eq!(files[0], "services/stripe_webhook.py");

    let docs = store.search_docs(&scope, query, 5).unwrap();
    assert!(
        !docs.is_empty(),
        "OR query with 1 missing word must not return 0 doc hits"
    );
    // Even though retired doc literally contains `nonexistentword`, active doc must outrank it!
    assert_eq!(docs[0].path, "docs/active/stripe_webhooks.md");
    assert!(!docs[0].retired);
}

#[test]
fn v2_schema_migration_v1_to_v2_preserves_rows_and_populates_fts_in_place() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let db_path = tmp.path().join("v1_legacy.sqlite");
    init_git_repo(&repo);

    write_rel(
        &repo,
        "internal/daemon/confine_wait.go",
        "package daemon\n\nfunc ExitForCode() int { return 0 }\n",
    );
    write_rel(
        &repo,
        "services/webhook.py",
        "def verify_webhook_signature():\n    return True\n",
    );
    write_rel(
        &repo,
        "docs/webhooks.md",
        "# Webhook Verification\n\nCheck webhook signatures.\n",
    );
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "v1 base"]);
    let head_sha = run_git(&repo, &["rev-parse", "HEAD"]);

    // Construct an authentic SCHEMA_VERSION=1 SQLite database manually.
    {
        let conn = rusqlite::Connection::open(&db_path).unwrap();
        conn.execute_batch(
            r#"
            CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
            CREATE TABLE files (
                path TEXT PRIMARY KEY,
                blob_sha TEXT NOT NULL,
                language TEXT NOT NULL,
                kind TEXT NOT NULL,
                line_count INTEGER NOT NULL,
                indexed_at INTEGER NOT NULL
            );
            CREATE TABLE symbols (
                id TEXT PRIMARY KEY,
                name TEXT NOT NULL,
                qualified_name TEXT NOT NULL,
                kind TEXT NOT NULL,
                language TEXT NOT NULL,
                file TEXT NOT NULL,
                start_line INTEGER NOT NULL,
                end_line INTEGER NOT NULL,
                signature TEXT,
                parent_symbol TEXT,
                is_test INTEGER NOT NULL,
                blob_sha TEXT
            );
            CREATE TABLE edges (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                src TEXT NOT NULL,
                dst TEXT NOT NULL,
                kind TEXT NOT NULL,
                file TEXT NOT NULL,
                line INTEGER NOT NULL,
                confidence TEXT NOT NULL,
                meta_json TEXT
            );
            CREATE TABLE citations (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                ledger_id TEXT NOT NULL,
                kind TEXT NOT NULL,
                file TEXT NOT NULL,
                line INTEGER NOT NULL,
                symbol TEXT
            );
            CREATE TABLE doc_sections (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                path TEXT NOT NULL,
                heading TEXT NOT NULL,
                level INTEGER NOT NULL,
                section_num TEXT,
                slug TEXT NOT NULL,
                start_line INTEGER NOT NULL,
                end_line INTEGER NOT NULL,
                token_estimate INTEGER NOT NULL,
                weight INTEGER NOT NULL,
                retired INTEGER NOT NULL,
                blob_sha TEXT,
                body_text TEXT NOT NULL DEFAULT ''
            );
            CREATE TABLE ledger_entries (
                id TEXT PRIMARY KEY,
                class TEXT,
                status TEXT NOT NULL,
                is_dead INTEGER NOT NULL,
                title TEXT NOT NULL,
                file TEXT NOT NULL,
                fields_json TEXT NOT NULL,
                body_excerpt TEXT,
                blob_sha TEXT
            );
            CREATE TABLE commits (
                sha TEXT PRIMARY KEY,
                short_sha TEXT NOT NULL,
                author TEXT NOT NULL,
                timestamp INTEGER NOT NULL,
                subject TEXT NOT NULL,
                files_json TEXT NOT NULL,
                ledger_ids_json TEXT NOT NULL
            );
            CREATE TABLE commit_files (
                sha TEXT NOT NULL,
                path TEXT NOT NULL,
                PRIMARY KEY (sha, path)
            );
            CREATE TABLE embeddings (
                key TEXT PRIMARY KEY,
                kind TEXT NOT NULL,
                path TEXT,
                model TEXT NOT NULL,
                dim INTEGER NOT NULL,
                encoding TEXT NOT NULL,
                vector_blob BLOB NOT NULL,
                updated_at INTEGER NOT NULL
            );
            CREATE TABLE verified_cache (
                key TEXT PRIMARY KEY,
                cited_blobs_json TEXT NOT NULL,
                brief_json TEXT NOT NULL,
                created_at INTEGER NOT NULL
            );
            CREATE VIRTUAL TABLE fts_symbols USING fts5(
                symbol_id UNINDEXED, name, qualified_name, file, signature
            );
            CREATE VIRTUAL TABLE fts_docs USING fts5(
                section_id UNINDEXED, path, heading, slug, body_text
            );
            CREATE VIRTUAL TABLE fts_commits USING fts5(
                sha UNINDEXED, subject, author, files, ledger_ids
            );
            PRAGMA user_version = 1;
            "#,
        )
        .unwrap();

        conn.execute(
            "INSERT INTO meta (key, value) VALUES ('status', 'ready')",
            [],
        )
        .unwrap();
        conn.execute("INSERT INTO meta (key, value) VALUES ('complete', '1')", [])
            .unwrap();
        conn.execute(
            "INSERT INTO meta (key, value) VALUES ('base_sha', ?1)",
            rusqlite::params![head_sha],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO files (path, blob_sha, language, kind, line_count, indexed_at)
             VALUES ('internal/daemon/confine_wait.go', 'b1', 'go', 'code', 3, 1),
                    ('services/webhook.py', 'b2', 'python', 'code', 2, 1),
                    ('docs/webhooks.md', 'b3', 'markdown', 'doc', 3, 1)",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO symbols (id, name, qualified_name, kind, language, file, start_line, end_line, signature, parent_symbol, is_test, blob_sha)
             VALUES ('internal/daemon/confine_wait.go::ExitForCode', 'ExitForCode', 'ExitForCode', 'function', 'go', 'internal/daemon/confine_wait.go', 3, 3, 'func ExitForCode() int', NULL, 0, 'b1'),
                    ('services/webhook.py::verify_webhook_signature', 'verify_webhook_signature', 'verify_webhook_signature', 'function', 'python', 'services/webhook.py', 1, 2, 'def verify_webhook_signature():', NULL, 0, 'b2')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO citations (ledger_id, kind, file, line, symbol)
             VALUES ('AIRA-1', 'covers', 'services/webhook.py', 1, 'verify_webhook_signature')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO doc_sections (path, heading, level, section_num, slug, start_line, end_line, token_estimate, weight, retired, blob_sha, body_text)
             VALUES ('docs/webhooks.md', 'Webhook Verification', 1, '§1', 'webhook-verification', 1, 3, 20, 80, 0, 'b3', 'Check webhook signatures.')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO embeddings (key, kind, path, model, dim, encoding, vector_blob, updated_at)
             VALUES ('doc:1', 'doc', 'docs/webhooks.md', 'legacy', 2, 'f32', X'0000803F00000000', 1)",
            [],
        )
        .unwrap();
    }

    // Open the v1 DB directly via SqliteIndexStore WITHOUT re-syncing!
    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let store = SqliteIndexStore::with_db_path(&db_path);

    // Queries immediately work on migrated FTS5 tables (`ident_tokens`, `fts_files`, `fts_docs`).
    let sym_webhook = store.find_symbols(&scope, "webhook signature", 5).unwrap();
    assert_eq!(sym_webhook.len(), 1);
    assert_eq!(sym_webhook[0].name, "verify_webhook_signature");

    let sym_exit = store.find_symbols(&scope, "exit code", 5).unwrap();
    assert_eq!(sym_exit.len(), 1);
    assert_eq!(sym_exit[0].name, "ExitForCode");

    let files = store.find_files(&scope, "confine wait", 5).unwrap();
    assert_eq!(files, vec!["internal/daemon/confine_wait.go".to_string()]);

    let docs = store
        .search_docs(&scope, "webhook verification", 5)
        .unwrap();
    assert_eq!(docs.len(), 1);
    assert_eq!(docs[0].path, "docs/webhooks.md");

    // Verify schema version, dropped `citations` table, added `embeddings.blob_sha`, and preserved rows.
    let conn = rusqlite::Connection::open(&db_path).unwrap();
    let ver: i32 = conn
        .query_row("PRAGMA user_version;", [], |r| r.get(0))
        .unwrap();
    assert_eq!(ver, intel_store::SCHEMA_VERSION);
    let citations_exists: i64 = conn
        .query_row(
            "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='citations'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(citations_exists, 0);
    let emb_count: i64 = conn
        .query_row("SELECT COUNT(*) FROM embeddings", [], |r| r.get(0))
        .unwrap();
    assert_eq!(emb_count, 1);
    // `blob_sha` column was added cleanly during v1->v2 migration.
    let blobs = store.list_embedding_blobs(&scope, "legacy").unwrap();
    assert_eq!(blobs.get("doc:1").map(String::as_str), Some(""));
}

#[test]
fn v2_repo_map_stats_returns_accurate_aggregates_with_overlay_deltas() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    write_rel(
        &repo,
        "src/app.py",
        "def run():\n    return helper()\n\ndef helper():\n    return 1\n",
    );
    write_rel(
        &repo,
        "pkg/util.go",
        "package pkg\n\nfunc Util() int { return 1 }\n",
    );
    write_rel(
        &repo,
        "docs/arch.md",
        "# Arch\n\n## Overview\nText.\n\n## Details\nMore.\n",
    );
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "base map"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    store
        .upsert_embedding(
            &scope,
            &EmbeddingRecord {
                key: "doc:1".to_string(),
                kind: "doc".to_string(),
                path: Some("docs/arch.md".to_string()),
                blob_sha: Some("sha1".to_string()),
                model: "test-model".to_string(),
                encoding: VectorEncoding::F16,
                vector: vec![1.0, 0.0],
            },
        )
        .unwrap();

    let stats = store.repo_map_stats(&scope).unwrap();
    assert_eq!(stats.files_total, 3);
    assert_eq!(stats.symbols_total, 3); // run, helper, Util
    assert!(stats.edges_total >= 1); // run -> helper
    assert_eq!(stats.doc_sections_total, 3); // Arch, Overview, Details
    assert_eq!(stats.embeddings_total, 1);
    assert_eq!(stats.languages.len(), 3);
    assert!(stats
        .file_symbol_counts
        .iter()
        .any(|(p, c)| p == "src/app.py" && *c == 2));
    assert!(stats
        .doc_section_counts
        .iter()
        .any(|(p, c)| p == "docs/arch.md" && *c == 3));

    // Apply live overlay: delete pkg/util.go, add src/extra.rs (2 symbols), add docs/new.md (1 section).
    fs::remove_file(repo.join("pkg/util.go")).unwrap();
    write_rel(
        &repo,
        "src/extra.rs",
        "pub fn one() {}\npub fn two() { one(); }\n",
    );
    write_rel(&repo, "docs/new.md", "# New Doc\n\nBody.\n");

    let live = store.repo_map_stats(&scope).unwrap();
    assert_eq!(live.files_total, 4); // app.py, arch.md, extra.rs, new.md
    assert_eq!(live.symbols_total, 4); // run, helper, one, two
    assert_eq!(live.doc_sections_total, 4); // 3 in arch.md + 1 in new.md
    assert!(live.languages.iter().all(|(l, _)| l != "go"));
    assert!(live.languages.iter().any(|(l, c)| l == "rust" && *c == 1));
    assert!(live
        .languages
        .iter()
        .any(|(l, c)| l == "markdown" && *c == 2));
    assert!(live
        .file_symbol_counts
        .iter()
        .all(|(p, _)| p != "pkg/util.go"));
    assert!(live
        .file_symbol_counts
        .iter()
        .any(|(p, c)| p == "src/extra.rs" && *c == 2));
}

#[test]
fn v2_incremental_embed_helpers_list_skip_retired_redact_and_prune() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    write_rel(
        &repo,
        ".aira/config",
        r#"{
  "schema": 2,
  "intel": {
    "docs": {
      "weights": [
        { "glob": "docs/active/**", "weight": 100 },
        { "glob": "docs/retired/**", "weight": 5, "retired": true }
      ]
    }
  }
}"#,
    );
    write_rel(
        &repo,
        "docs/active/spec.md",
        "# Active Spec\n\nToken sample: ghp_1234567890abcdef1234567890abcdef\n",
    );
    write_rel(
        &repo,
        "docs/retired/old.md",
        "# Retired Spec\n\nShould never be embedded.\n",
    );
    write_rel(
        &repo,
        ".aira/tickets/AIRA-42.md",
        "---\n{\"schema\":1,\"id\":\"AIRA-42\",\"title\":\"Embed pipeline\",\"status\":\"open\"}\n---\nTrack incremental embeddings.\n",
    );
    write_rel(
        &repo,
        "src/engine.py",
        "class Engine:\n    def nested_method(self):\n        return 1\n\ndef top_level_fn(x):\n    return x\n",
    );
    run_git(&repo, &["add", "."]);
    run_git(
        &repo,
        &["commit", "-m", "feat(embed): seed embeddable repo"],
    );

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    assert_eq!(store.count_embeddings(&scope).unwrap(), 0);
    store.sync(&scope, false).unwrap();

    let doc_chunks = store
        .list_embeddable_chunks(&scope, EmbedScope::Docs)
        .unwrap();
    assert!(doc_chunks.iter().any(|c| {
        c.item_id == "doc:docs/active/spec.md:active-spec"
            && c.kind == "doc"
            && c.path == "docs/active/spec.md"
    }));
    assert!(
        doc_chunks.iter().all(|c| c.path != "docs/retired/old.md"),
        "retired doc sections must be skipped"
    );
    assert!(doc_chunks
        .iter()
        .any(|c| c.item_id == "ledger:AIRA-42" && c.kind == "ledger"));
    assert!(
        doc_chunks
            .iter()
            .all(|c| !c.item_id.starts_with("commit:") && c.kind != "commit"),
        "commits must never be embedded into vector chunks (prevents PR file-list answer leakage)"
    );
    assert!(doc_chunks.iter().all(|c| c.kind != "symbol"));

    // Secret redaction applied to embed chunk text
    let spec_chunk = doc_chunks
        .iter()
        .find(|c| c.path == "docs/active/spec.md")
        .unwrap();
    assert!(spec_chunk.text.contains("[REDACTED]"));
    assert!(!spec_chunk.text.contains("ghp_1234567890"));

    // Code scope includes ONLY top-level symbols (not nested methods)
    let code_chunks = store
        .list_embeddable_chunks(&scope, EmbedScope::Code)
        .unwrap();
    assert!(code_chunks
        .iter()
        .any(|c| c.item_id == "sym:src/engine.py::Engine" && c.kind == "symbol"));
    assert!(code_chunks
        .iter()
        .any(|c| c.item_id == "sym:src/engine.py::top_level_fn" && c.kind == "symbol"));
    assert!(
        code_chunks
            .iter()
            .all(|c| !c.item_id.contains("nested_method")),
        "nested methods should be excluded from top-level code chunks"
    );
    assert!(code_chunks.iter().all(|c| c.kind == "symbol"));

    // All scope is the union of Docs + Code
    let all_chunks = store
        .list_embeddable_chunks(&scope, EmbedScope::All)
        .unwrap();
    assert_eq!(all_chunks.len(), doc_chunks.len() + code_chunks.len());

    // Upsert embeddings for two models, verify list_embedding_blobs, count_embeddings, prune_stale_embeddings
    for chunk in &doc_chunks {
        store
            .upsert_embedding(
                &scope,
                &EmbeddingRecord {
                    key: chunk.item_id.clone(),
                    kind: chunk.kind.clone(),
                    path: Some(chunk.path.clone()),
                    blob_sha: Some(chunk.blob_sha.clone()),
                    model: "bge-m3".to_string(),
                    encoding: VectorEncoding::F16,
                    vector: vec![0.25, 0.75, 0.5],
                },
            )
            .unwrap();
    }
    store
        .upsert_embedding(
            &scope,
            &EmbeddingRecord {
                key: "doc:stale-removed".to_string(),
                kind: "doc".to_string(),
                path: Some("docs/gone.md".to_string()),
                blob_sha: Some("oldsha".to_string()),
                model: "bge-m3".to_string(),
                encoding: VectorEncoding::F16,
                vector: vec![0.1, 0.2, 0.3],
            },
        )
        .unwrap();
    store
        .upsert_embedding(
            &scope,
            &EmbeddingRecord {
                key: "other:model-entry".to_string(),
                kind: "doc".to_string(),
                path: Some("docs/active/spec.md".to_string()),
                blob_sha: Some("other".to_string()),
                model: "qwen3-embed".to_string(),
                encoding: VectorEncoding::F16,
                vector: vec![0.9, 0.1, 0.0],
            },
        )
        .unwrap();

    assert_eq!(
        store.count_embeddings(&scope).unwrap(),
        doc_chunks.len() + 2
    );
    let bge_blobs = store.list_embedding_blobs(&scope, "bge-m3").unwrap();
    assert_eq!(bge_blobs.len(), doc_chunks.len() + 1);
    assert_eq!(
        bge_blobs.get("doc:stale-removed").map(String::as_str),
        Some("oldsha")
    );

    let keep_ids: HashSet<String> = doc_chunks.iter().map(|c| c.item_id.clone()).collect();
    let pruned = store
        .prune_stale_embeddings(&scope, "bge-m3", &keep_ids)
        .unwrap();
    assert_eq!(pruned, 1);
    assert_eq!(
        store.count_embeddings(&scope).unwrap(),
        doc_chunks.len() + 1
    );
    // Other model's embedding was untouched
    assert!(store
        .get_embedding(&scope, "other:model-entry")
        .unwrap()
        .is_some());
    assert!(store
        .get_embedding(&scope, "doc:stale-removed")
        .unwrap()
        .is_none());
}

#[test]
fn v3_idx1_callers_found_for_go_methods_cross_pkg_go_rust_mod_and_python_receiver() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    // 1. Go receiver method + caller (`s.evaluateAdmitQueue`)
    write_rel(
        &repo,
        "internal/daemon/queue.go",
        r#"package daemon

type Server struct{}

func (s *Server) evaluateAdmitQueue() bool {
	return true
}
"#,
    );
    write_rel(
        &repo,
        "internal/daemon/server.go",
        r#"package daemon

func (s *Server) Tick() bool {
	return s.evaluateAdmitQueue()
}
"#,
    );

    // 2. Cross-package Go call (`codes.ExitForCode`) + aliased import (`errcodes.ExitForCode`)
    write_rel(
        &repo,
        "internal/codes/codes.go",
        r#"package codes

func ExitForCode(code string) int {
	return 2
}
"#,
    );
    write_rel(
        &repo,
        "cmd/aira/main.go",
        r#"package main

import "github.com/battlesnake/aira/internal/codes"

func handleErr(code string) int {
	return codes.ExitForCode(code)
}
"#,
    );
    write_rel(
        &repo,
        "cmd/aira/aliased.go",
        r#"package main

import errcodes "github.com/battlesnake/aira/internal/codes"

func handleAliased(code string) int {
	return errcodes.ExitForCode(code)
}
"#,
    );

    // 3. Rust `module::func()`
    write_rel(
        &repo,
        "src/module.rs",
        r#"pub fn func() -> i32 {
    42
}
"#,
    );
    write_rel(
        &repo,
        "src/lib.rs",
        r#"mod module;

pub fn invoke_mod() -> i32 {
    module::func()
}
"#,
    );

    // 4. Python `self.svc.charge()` + duplicate `charge` definition in another class
    write_rel(
        &repo,
        "services/billing.py",
        r#"class BillingService:
    def charge(self, amount):
        return amount

class MockBilling:
    def charge(self, amount):
        return 0
"#,
    );
    write_rel(
        &repo,
        "services/checkout.py",
        r#"class CheckoutFlow:
    def pay(self):
        return self.svc.charge(100)
"#,
    );

    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "seed v3 multi-lang callers"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    // Go method call `s.evaluateAdmitQueue` -> found, tagged EdgeConfidence::Name
    let go_method_callers = store
        .edges_to(
            &scope,
            "internal/daemon/queue.go::Server.evaluateAdmitQueue",
        )
        .unwrap();
    assert_eq!(go_method_callers.len(), 1);
    assert_eq!(
        go_method_callers[0].src,
        "internal/daemon/server.go::Server.Tick"
    );
    assert_eq!(go_method_callers[0].dst, "s.evaluateAdmitQueue");
    assert_eq!(go_method_callers[0].confidence, EdgeConfidence::Name);

    // Cross-package Go calls `codes.ExitForCode` & `errcodes.ExitForCode` -> found, tagged EdgeConfidence::Ast!
    let go_pkg_callers = store
        .edges_to(&scope, "internal/codes/codes.go::ExitForCode")
        .unwrap();
    assert_eq!(go_pkg_callers.len(), 2, "got: {go_pkg_callers:?}");
    assert!(go_pkg_callers.iter().any(|e| {
        e.src == "cmd/aira/main.go::handleErr"
            && e.dst == "codes.ExitForCode"
            && e.confidence == EdgeConfidence::Ast
    }));
    assert!(go_pkg_callers.iter().any(|e| {
        e.src == "cmd/aira/aliased.go::handleAliased"
            && e.dst == "errcodes.ExitForCode"
            && e.confidence == EdgeConfidence::Ast
    }));

    // Rust `module::func()` -> found, tagged EdgeConfidence::Ast!
    let rust_callers = store.edges_to(&scope, "src/module.rs::func").unwrap();
    assert_eq!(rust_callers.len(), 1, "got: {rust_callers:?}");
    assert_eq!(rust_callers[0].src, "src/lib.rs::invoke_mod");
    assert_eq!(rust_callers[0].dst, "module::func");
    assert_eq!(rust_callers[0].confidence, EdgeConfidence::Ast);

    // Python `self.svc.charge()` -> found, tagged EdgeConfidence::Name!
    let py_callers = store
        .edges_to(&scope, "services/billing.py::BillingService.charge")
        .unwrap();
    assert_eq!(py_callers.len(), 1, "got: {py_callers:?}");
    assert_eq!(py_callers[0].src, "services/checkout.py::CheckoutFlow.pay");
    assert_eq!(py_callers[0].dst, "self.svc.charge");
    assert_eq!(py_callers[0].confidence, EdgeConfidence::Name);

    // `count_same_name_definitions` counts both base definitions + overlay changes accurately.
    assert_eq!(
        store
            .count_same_name_definitions(&scope, "evaluateAdmitQueue")
            .unwrap(),
        1
    );
    assert_eq!(
        store.count_same_name_definitions(&scope, "charge").unwrap(),
        2
    );

    // Add a dirty uncommitted file defining a 3rd `charge` method AND calling `s.evaluateAdmitQueue()`.
    write_rel(
        &repo,
        "services/extra_charge.py",
        "class Extra:\n    def charge(self, x):\n        return x\n",
    );
    write_rel(
        &repo,
        "internal/daemon/extra.go",
        "package daemon\nfunc (s *Server) Extra() bool { return s.evaluateAdmitQueue() }\n",
    );
    assert_eq!(
        store.count_same_name_definitions(&scope, "charge").unwrap(),
        3
    );
    let go_method_with_overlay = store
        .edges_to(
            &scope,
            "internal/daemon/queue.go::Server.evaluateAdmitQueue",
        )
        .unwrap();
    assert_eq!(go_method_with_overlay.len(), 2);
}

#[test]
fn v3_schema_migration_v2_to_v3_backfills_dst_name_without_resync() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let db_path = tmp.path().join("v2.sqlite");
    init_git_repo(&repo);

    write_rel(&repo, "go.mod", "module example.com/testmod\n\ngo 1.22\n");
    write_rel(
        &repo,
        "pkg/svc.go",
        "package pkg\ntype S struct{}\nfunc (s *S) Run() {}\nfunc ExitForCode() int { return 0 }\n",
    );
    write_rel(
        &repo,
        "cmd/app.go",
        "package main\nimport \"example.com/testmod/pkg\"\nfunc main() { _ = pkg.ExitForCode() }\n",
    );
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "v2 seed"]);
    let head_sha = run_git(&repo, &["rev-parse", "HEAD"]);
    let svc_sha = run_git(&repo, &["rev-parse", "HEAD:pkg/svc.go"]);
    let app_sha = run_git(&repo, &["rev-parse", "HEAD:cmd/app.go"]);

    // Construct a schema v2 database WITHOUT `edges.dst_name` or v3 import-alias `meta_json`.
    {
        let conn = rusqlite::Connection::open(&db_path).unwrap();
        conn.execute_batch(
            r#"
            CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
            CREATE TABLE files (path TEXT PRIMARY KEY, blob_sha TEXT NOT NULL, language TEXT NOT NULL, kind TEXT NOT NULL, line_count INTEGER NOT NULL, indexed_at INTEGER NOT NULL);
            CREATE TABLE symbols (id TEXT PRIMARY KEY, name TEXT NOT NULL, qualified_name TEXT NOT NULL, kind TEXT NOT NULL, language TEXT NOT NULL, file TEXT NOT NULL, start_line INTEGER NOT NULL, end_line INTEGER NOT NULL, signature TEXT, parent_symbol TEXT, is_test INTEGER NOT NULL, blob_sha TEXT);
            CREATE TABLE edges (id INTEGER PRIMARY KEY AUTOINCREMENT, src TEXT NOT NULL, dst TEXT NOT NULL, kind TEXT NOT NULL, file TEXT NOT NULL, line INTEGER NOT NULL, confidence TEXT NOT NULL, meta_json TEXT);
            CREATE TABLE doc_sections (id INTEGER PRIMARY KEY AUTOINCREMENT, path TEXT NOT NULL, heading TEXT NOT NULL, level INTEGER NOT NULL, section_num TEXT, slug TEXT NOT NULL, start_line INTEGER NOT NULL, end_line INTEGER NOT NULL, token_estimate INTEGER NOT NULL, weight INTEGER NOT NULL, retired INTEGER NOT NULL, blob_sha TEXT, body_text TEXT NOT NULL DEFAULT '');
            CREATE TABLE ledger_entries (id TEXT PRIMARY KEY, class TEXT, status TEXT NOT NULL, is_dead INTEGER NOT NULL, title TEXT NOT NULL, file TEXT NOT NULL, fields_json TEXT NOT NULL, body_excerpt TEXT, blob_sha TEXT);
            CREATE TABLE commits (sha TEXT PRIMARY KEY, short_sha TEXT NOT NULL, author TEXT NOT NULL, timestamp INTEGER NOT NULL, subject TEXT NOT NULL, files_json TEXT NOT NULL, ledger_ids_json TEXT NOT NULL);
            CREATE TABLE commit_files (sha TEXT NOT NULL, path TEXT NOT NULL, PRIMARY KEY (sha, path));
            CREATE TABLE embeddings (key TEXT PRIMARY KEY, kind TEXT NOT NULL, path TEXT, blob_sha TEXT, model TEXT NOT NULL, dim INTEGER NOT NULL, encoding TEXT NOT NULL, vector_blob BLOB NOT NULL, updated_at INTEGER NOT NULL);
            CREATE TABLE verified_cache (key TEXT PRIMARY KEY, cited_blobs_json TEXT NOT NULL, brief_json TEXT NOT NULL, created_at INTEGER NOT NULL);
            PRAGMA user_version = 2;
            "#,
        )
        .unwrap();
        conn.execute(
            "INSERT INTO meta (key, value) VALUES ('status', 'ready'), ('complete', '1'), ('base_sha', ?1)",
            rusqlite::params![head_sha],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO files (path, blob_sha, language, kind, line_count, indexed_at)
             VALUES ('pkg/svc.go', ?1, 'go', 'code', 4, 1), ('cmd/app.go', ?2, 'go', 'code', 3, 1)",
            rusqlite::params![svc_sha, app_sha],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO symbols (id, name, qualified_name, kind, language, file, start_line, end_line, signature, parent_symbol, is_test, blob_sha)
             VALUES ('pkg/svc.go::S.Run', 'Run', 'S.Run', 'method', 'go', 'pkg/svc.go', 3, 3, 'func (s *S) Run()', 'S', 0, 'b1'),
                    ('pkg/svc.go::ExitForCode', 'ExitForCode', 'ExitForCode', 'function', 'go', 'pkg/svc.go', 4, 4, 'func ExitForCode() int', NULL, 0, 'b1'),
                    ('cmd/app.go::main', 'main', 'main', 'function', 'go', 'cmd/app.go', 3, 3, 'func main()', NULL, 0, 'b2')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO edges (src, dst, kind, file, line, confidence, meta_json)
             VALUES ('pkg/caller.go::main', 's.Run', 'calls', 'pkg/caller.go', 10, 'ast', NULL),
                    ('cmd/app.go:2', 'example.com/testmod/pkg', 'imports', 'cmd/app.go', 2, 'ast', NULL),
                    ('cmd/app.go::main', 'pkg.ExitForCode', 'calls', 'cmd/app.go', 3, 'ast', NULL)",
            [],
        )
        .unwrap();
    }

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_db_path(&db_path);

    // Without re-syncing, v2->v3 migration backfilled `dst_name` so `edges_to` works immediately!
    let callers = store.edges_to(&scope, "pkg/svc.go::S.Run").unwrap();
    assert_eq!(callers.len(), 1);
    assert_eq!(callers[0].src, "pkg/caller.go::main");
    assert_eq!(callers[0].confidence, EdgeConfidence::Name);

    let pre_sync_exit_callers = store.edges_to(&scope, "pkg/svc.go::ExitForCode").unwrap();
    assert_eq!(pre_sync_exit_callers.len(), 1);
    assert_eq!(pre_sync_exit_callers[0].confidence, EdgeConfidence::Name);

    // On the next normal `sync` (force = false!), invalidated v2 code `files.blob_sha`
    // triggers automatic re-extraction of v3 Go import aliases -> upgrades to `Ast`!
    store.sync(&scope, false).unwrap();
    let post_sync_exit_callers = store.edges_to(&scope, "pkg/svc.go::ExitForCode").unwrap();
    assert_eq!(post_sync_exit_callers.len(), 1);
    assert_eq!(post_sync_exit_callers[0].src, "cmd/app.go::main");
    assert_eq!(post_sync_exit_callers[0].confidence, EdgeConfidence::Ast);
}

#[test]
fn v3_idx4_vector_hits_enrich_real_lines_filter_models_and_respect_overlay_deletes() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    write_rel(
        &repo,
        "docs/arch.md",
        "# Top\n\nIntro.\n\n## Storage Layer\n\nLine 7 details.\nLine 8 details.\nLine 9 details.\n",
    );
    write_rel(
        &repo,
        ".aira/tickets/AIRA-99.md",
        "---\n{\"schema\":1,\"id\":\"AIRA-99\",\"title\":\"Vector line spans\",\"status\":\"open\"}\n---\nJoin stable keys.\n",
    );
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "docs + ledger"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    // Upsert stable `doc:<path>:<slug>` and `ledger:<id>` for model A, plus a distractor in model B.
    store
        .upsert_embedding(
            &scope,
            &EmbeddingRecord {
                key: "doc:docs/arch.md:storage-layer".to_string(),
                kind: "doc".to_string(),
                path: Some("docs/arch.md".to_string()),
                blob_sha: Some("b1".to_string()),
                model: "qwen3-embedding:0.6b".to_string(),
                encoding: VectorEncoding::F16,
                vector: vec![1.0, 0.0, 0.0],
            },
        )
        .unwrap();
    store
        .upsert_embedding(
            &scope,
            &EmbeddingRecord {
                key: "ledger:AIRA-99".to_string(),
                kind: "ledger".to_string(),
                path: Some(".aira/tickets/AIRA-99.md".to_string()),
                blob_sha: Some("b2".to_string()),
                model: "qwen3-embedding:0.6b".to_string(),
                encoding: VectorEncoding::F16,
                vector: vec![0.8, 0.6, 0.0],
            },
        )
        .unwrap();
    store
        .upsert_embedding(
            &scope,
            &EmbeddingRecord {
                key: "doc:docs/arch.md:top".to_string(),
                kind: "doc".to_string(),
                path: Some("docs/arch.md".to_string()),
                blob_sha: Some("b1".to_string()),
                model: "legacy-other-model".to_string(),
                encoding: VectorEncoding::F16,
                vector: vec![1.0, 0.0, 0.0],
            },
        )
        .unwrap();

    // Model filter strictly isolates `qwen3-embedding:0.6b` from `legacy-other-model`.
    let qwen_hits = store
        .search_embeddings_for_model(
            &scope,
            &[1.0, 0.0, 0.0],
            None,
            Some("qwen3-embedding:0.6b"),
            10,
        )
        .unwrap();
    assert_eq!(qwen_hits.len(), 2);
    assert!(qwen_hits.iter().all(|h| h.model == "qwen3-embedding:0.6b"));

    // Verify real `start_line..end_line`, heading, snippet, and canonical RRF key!
    let doc_hit = &qwen_hits[0];
    assert_eq!(doc_hit.key, "doc:docs/arch.md:storage-layer");
    assert_eq!(doc_hit.canonical_key, "doc:docs/arch.md:5:storage-layer");
    assert_eq!(doc_hit.start_line, 5);
    assert_eq!(doc_hit.end_line, 9);
    assert_eq!(doc_hit.title.as_deref(), Some("Storage Layer"));
    assert!(doc_hit
        .snippet
        .as_deref()
        .unwrap_or("")
        .contains("Line 7 details"));

    let ledger_hit = &qwen_hits[1];
    assert_eq!(ledger_hit.canonical_key, "ledger:AIRA-99");
    assert!(ledger_hit.end_line >= 3);

    // Shift `## Storage Layer` down by 3 lines in dirty worktree overlay -> live line range updates!
    write_rel(
        &repo,
        "docs/arch.md",
        "# Top\n\nIntro.\nExtra 1\nExtra 2\nExtra 3\n\n## Storage Layer\n\nLine 10 details.\n",
    );
    let shifted_hits = store
        .search_embeddings_for_model(
            &scope,
            &[1.0, 0.0, 0.0],
            None,
            Some("qwen3-embedding:0.6b"),
            10,
        )
        .unwrap();
    assert_eq!(shifted_hits[0].start_line, 8);
    assert_eq!(
        shifted_hits[0].canonical_key,
        "doc:docs/arch.md:8:storage-layer"
    );

    // Delete `docs/arch.md` in worktree -> vector hit for deleted file is filtered out!
    fs::remove_file(repo.join("docs/arch.md")).unwrap();
    let after_del = store
        .search_embeddings_for_model(
            &scope,
            &[1.0, 0.0, 0.0],
            None,
            Some("qwen3-embedding:0.6b"),
            10,
        )
        .unwrap();
    assert_eq!(after_del.len(), 1);
    assert_eq!(after_del[0].key, "ledger:AIRA-99");
}

#[test]
fn v3_nonblocking_wal_sync_failed_sync_preserves_ready_pins_default_branch_and_preserves_plugin_edges(
) {
    let tmp = test_temp_dir();
    let main_repo = tmp.path().join("main-repo");
    let feat_wt = tmp.path().join("feat-wt");
    let cache = tmp.path().join("cache");
    let plugin_flag = tmp.path().join("fail_plugin.flag");
    init_git_repo(&main_repo);

    // Configure an edges plugin that emits one domain edge when `fail_plugin.flag` is absent,
    // and exits non-zero when `fail_plugin.flag` exists.
    let plugin_script = format!(
        r#"cat >/dev/null; if [ -f "{}" ]; then echo "plugin crashed" >&2; exit 1; fi; printf '{{"src":"svc/a.py::call","dst":"svc/b.py::handle","kind":"mesh_calls","file":"svc/a.py","line":2}}\n'"#,
        plugin_flag.display()
    );
    let cfg_json = serde_json::json!({
        "schema": 2,
        "intel": {
            "plugins": {
                "edges": ["sh", "-c", plugin_script]
            }
        }
    })
    .to_string();

    write_rel(&main_repo, ".aira/config", &cfg_json);
    write_rel(&main_repo, "svc/a.py", "def call():\n    return 1\n");
    run_git(&main_repo, &["add", "."]);
    run_git(&main_repo, &["commit", "-m", "main commit 1"]);
    let main_sha = run_git(&main_repo, &["rev-parse", "HEAD"]);

    let common = fs::canonicalize(main_repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let main_scope = WorktreeScope::new(common.clone(), main_repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);

    let st1 = store.sync(&main_scope, false).unwrap();
    assert_eq!(st1.status, IndexStatus::Ready);
    assert!(st1.complete);
    assert_eq!(st1.base_sha.as_deref(), Some(main_sha.as_str()));
    assert_eq!(st1.last_sync_error, None);

    // Verify plugin edge was persisted.
    let plugin_files_before = store.edges_to(&main_scope, "svc/b.py::handle").unwrap();
    assert_eq!(plugin_files_before.len(), 1);
    assert_eq!(plugin_files_before[0].confidence, EdgeConfidence::Plugin);

    // 1. Failing edges plugin during forced sync MUST preserve existing `confidence='plugin'` edges!
    fs::write(&plugin_flag, "1").unwrap();
    let st_plugin_fail = store.sync(&main_scope, true).unwrap();
    assert_eq!(st_plugin_fail.status, IndexStatus::Ready);
    assert!(st_plugin_fail.complete);
    assert!(st_plugin_fail
        .last_sync_error
        .as_deref()
        .unwrap_or("")
        .contains("plugin crashed"));
    let plugin_edges_preserved = store.edges_to(&main_scope, "svc/b.py::handle").unwrap();
    assert_eq!(
        plugin_edges_preserved.len(),
        1,
        "failing edges plugin must preserve previously stored plugin edges"
    );
    let _ = fs::remove_file(&plugin_flag);

    // 2. Failed sync (e.g. corrupt `.aira/config` or missing worktree) MUST keep prior ready index
    //    servable (`status == Ready`, `complete == true`) and populate `last_sync_error`!
    let missing_wt_scope = WorktreeScope::new(
        common.clone(),
        tmp.path().join("nonexistent-wt").to_string_lossy(),
    );
    assert!(store.sync(&missing_wt_scope, false).is_err());

    let state_after_fail = store.index_state(&main_scope).unwrap();
    assert_eq!(state_after_fail.status, IndexStatus::Ready);
    assert!(state_after_fail.complete);
    assert_eq!(
        state_after_fail.base_sha.as_deref(),
        Some(main_sha.as_str())
    );
    assert!(
        state_after_fail.last_sync_error.is_some(),
        "failed sync must populate last_sync_error without taking index offline"
    );
    assert_eq!(
        store.find_symbols(&main_scope, "call", 5).unwrap().len(),
        1,
        "previous ready index must remain 100% servable after failed sync"
    );

    // Subsequent clean sync clears `last_sync_error`!
    let st_recovered = store.sync(&main_scope, false).unwrap();
    assert_eq!(st_recovered.last_sync_error, None);
    assert_eq!(
        store.index_state(&main_scope).unwrap().last_sync_error,
        None
    );

    // 3. Linked feature worktree sync MUST pin `base_sha` to `refs/heads/main` (never overwriting base)!
    run_git(
        &main_repo,
        &[
            "worktree",
            "add",
            "-b",
            "feat/branch",
            feat_wt.to_str().unwrap(),
        ],
    );
    write_rel(
        &feat_wt,
        "svc/feat_only.py",
        "def feat_fn():\n    return 99\n",
    );
    run_git(&feat_wt, &["add", "."]);
    run_git(&feat_wt, &["commit", "-m", "feature commit"]);
    let feat_sha = run_git(&feat_wt, &["rev-parse", "HEAD"]);
    assert_ne!(feat_sha, main_sha);

    let feat_scope = WorktreeScope::new(common, feat_wt.to_string_lossy());
    let feat_synced = store.sync(&feat_scope, false).unwrap();
    assert_eq!(
        feat_synced.base_sha.as_deref(),
        Some(main_sha.as_str()),
        "sync from feature worktree must stay pinned to refs/heads/main"
    );
    assert_eq!(store.index_state(&main_scope).unwrap().overlay_files, 0);
    assert!(store
        .find_symbols(&main_scope, "feat_fn", 5)
        .unwrap()
        .is_empty());
    assert_eq!(
        store.find_symbols(&feat_scope, "feat_fn", 5).unwrap().len(),
        1
    );

    // 4. Non-blocking WAL reader isolation: holding an uncommitted `BEGIN IMMEDIATE` write lock
    //    on the SQLite DB must NOT block concurrent reader queries!
    let db_file = store.db_path_for_scope(&main_scope);
    let ext_writer = rusqlite::Connection::open(&db_file).unwrap();
    ext_writer.execute_batch("BEGIN IMMEDIATE; INSERT OR REPLACE INTO meta (key, value) VALUES ('scratch_write', '1');").unwrap();

    let t0 = std::time::Instant::now();
    let syms_during_write = store.find_symbols(&main_scope, "call", 5).unwrap();
    let read_elapsed = t0.elapsed();
    assert_eq!(syms_during_write.len(), 1);
    assert!(
        read_elapsed < std::time::Duration::from_millis(500),
        "reader query blocked on writer tx ({read_elapsed:?})"
    );
    ext_writer.execute_batch("ROLLBACK;").unwrap();
}

#[test]
fn v3_idx1_prevents_false_ast_across_go_packages_rust_crates_and_unimported_calls() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    // 1. Ambiguous Go `func New()` across two packages + caller importing ONLY `pkgB`.
    write_rel(
        &repo,
        "internal/pkgA/a.go",
        "package pkgA\n\nfunc New() int { return 1 }\n",
    );
    write_rel(
        &repo,
        "internal/pkgB/b.go",
        "package pkgB\n\nfunc New() int { return 2 }\n",
    );
    write_rel(
        &repo,
        "cmd/app/main.go",
        "package main\n\nimport \"github.com/battlesnake/aira/internal/pkgB\"\n\nfunc build() int {\n\treturn pkgB.New()\n}\n",
    );

    // 2. Top-level `codes/codes.go` vs nested `internal/codes/codes.go` longest-suffix disambiguation.
    write_rel(
        &repo,
        "codes/codes.go",
        "package codes\n\nfunc ExitForCode() int { return 10 }\n",
    );
    write_rel(
        &repo,
        "internal/codes/codes.go",
        "package codes\n\nfunc ExitForCode() int { return 20 }\n",
    );
    write_rel(
        &repo,
        "cmd/cli/main.go",
        "package main\n\nimport \"github.com/battlesnake/aira/internal/codes\"\n\nfunc runCli() int {\n\treturn codes.ExitForCode()\n}\n",
    );

    // 3. Unimported cross-file bare call in Python vs same-file direct call.
    write_rel(
        &repo,
        "services/billing.py",
        "def unique_helper():\n    return 42\n\ndef same_file_caller():\n    return unique_helper()\n",
    );
    write_rel(
        &repo,
        "scripts/other.py",
        "def unimported_caller():\n    return unique_helper()\n",
    );

    // 4. Multi-crate Rust workspace: `crate-a` vs `crate-b` with `use crate::util::parse` vs `use crate_a::util::parse`.
    write_rel(
        &repo,
        "crates/crate-a/src/util.rs",
        "pub fn parse() -> i32 {\n    1\n}\n",
    );
    write_rel(
        &repo,
        "crates/crate-b/src/util.rs",
        "pub fn parse() -> i32 {\n    2\n}\n",
    );
    write_rel(
        &repo,
        "crates/crate-b/src/lib.rs",
        "pub mod util;\nuse crate::util::parse;\n\npub fn run_b() -> i32 {\n    parse()\n}\n",
    );
    write_rel(
        &repo,
        "crates/crate-c/src/lib.rs",
        "use crate_a::util::parse;\n\npub fn run_c() -> i32 {\n    parse()\n}\n",
    );

    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "seed disambiguation fixtures"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    // 1a. `internal/pkgA/a.go::New` has ZERO callers (`pkgB.New()` is excluded).
    let pkga_callers = store.edges_to(&scope, "internal/pkgA/a.go::New").unwrap();
    assert!(
        pkga_callers.is_empty(),
        "pkgB.New() must not match pkgA::New: {pkga_callers:?}"
    );

    // 1b. `internal/pkgB/b.go::New` resolves `cmd/app/main.go::build` as `Ast`.
    let pkgb_callers = store.edges_to(&scope, "internal/pkgB/b.go::New").unwrap();
    assert_eq!(pkgb_callers.len(), 1);
    assert_eq!(pkgb_callers[0].src, "cmd/app/main.go::build");
    assert_eq!(pkgb_callers[0].confidence, EdgeConfidence::Ast);

    // 1c. Ambiguous un-file-qualified `edges_to("New")` MUST tag as `Name` (never `Ast`),
    //     so `inspect`/`impact` querying both `sym.id` and `sym.qualified_name` cannot
    //     upgrade `pkgB.New()` into an `Ast` caller of `pkgA::New`!
    let bare_new_callers = store.edges_to(&scope, "New").unwrap();
    assert_eq!(bare_new_callers.len(), 1);
    assert_eq!(
        bare_new_callers[0].confidence,
        EdgeConfidence::Name,
        "ambiguous un-file-qualified edges_to(\"New\") must never return EdgeConfidence::Ast"
    );

    // 2. Longest Go `target_dir` suffix: `.../internal/codes` matches `internal/codes/codes.go`, NOT `codes/codes.go`!
    let top_codes = store
        .edges_to(&scope, "codes/codes.go::ExitForCode")
        .unwrap();
    assert!(
        top_codes.is_empty(),
        "import .../internal/codes must not match top-level codes/codes.go: {top_codes:?}"
    );
    let internal_codes = store
        .edges_to(&scope, "internal/codes/codes.go::ExitForCode")
        .unwrap();
    assert_eq!(internal_codes.len(), 1);
    assert_eq!(internal_codes[0].src, "cmd/cli/main.go::runCli");
    assert_eq!(internal_codes[0].confidence, EdgeConfidence::Ast);

    // 3. Unimported cross-file Python call -> `EdgeConfidence::Name` on both qualified and bare queries.
    for query in ["services/billing.py::unique_helper", "unique_helper"] {
        let py_callers = store.edges_to(&scope, query).unwrap();
        assert_eq!(py_callers.len(), 2, "query {query}: {py_callers:?}");
        let same_file = py_callers
            .iter()
            .find(|e| e.src == "services/billing.py::same_file_caller")
            .unwrap();
        assert_eq!(same_file.confidence, EdgeConfidence::Ast);
        let cross_unimported = py_callers
            .iter()
            .find(|e| e.src == "scripts/other.py::unimported_caller")
            .unwrap();
        assert_eq!(
            cross_unimported.confidence,
            EdgeConfidence::Name,
            "unimported cross-file Python call must be Name for query {query}"
        );
    }

    // 4. Multi-crate Rust workspace boundary: `crate-b`'s `use crate::util::parse` must NEVER match `crate-a`!
    let crate_a_edges = store
        .edges_to(&scope, "crates/crate-a/src/util.rs::parse")
        .unwrap();
    assert!(
        crate_a_edges
            .iter()
            .all(|e| e.file == "crates/crate-c/src/lib.rs" && e.confidence == EdgeConfidence::Ast),
        "expected only crate-c Ast edges for crate-a::util::parse, got: {crate_a_edges:?}"
    );
    let crate_a_calls: Vec<_> = crate_a_edges
        .iter()
        .filter(|e| e.kind == edge_kind::CALLS)
        .collect();
    assert_eq!(crate_a_calls.len(), 1);
    assert_eq!(crate_a_calls[0].src, "crates/crate-c/src/lib.rs::run_c");

    let crate_b_edges = store
        .edges_to(&scope, "crates/crate-b/src/util.rs::parse")
        .unwrap();
    assert!(
        crate_b_edges
            .iter()
            .all(|e| e.file == "crates/crate-b/src/lib.rs" && e.confidence == EdgeConfidence::Ast),
        "expected only crate-b Ast edges for crate-b::util::parse, got: {crate_b_edges:?}"
    );
    let crate_b_calls: Vec<_> = crate_b_edges
        .iter()
        .filter(|e| e.kind == edge_kind::CALLS)
        .collect();
    assert_eq!(crate_b_calls.len(), 1);
    assert_eq!(crate_b_calls[0].src, "crates/crate-b/src/lib.rs::run_b");
}

#[test]
fn v3_idx4_configured_embed_model_with_zero_rows_does_not_fallback_and_git_honors_master_head() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    fs::create_dir_all(&repo).unwrap();

    // Initialize repo directly on `master` AND create an older side `main` branch (no `origin/HEAD`).
    run_git(&repo, &["init", "-b", "master"]);
    run_git(&repo, &["config", "user.email", "test@aira.local"]);
    run_git(&repo, &["config", "user.name", "AIRA Test"]);

    write_rel(&repo, "docs/guide.md", "# Guide\n\nVector model test.\n");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "initial on master"]);
    let stale_main_sha = run_git(&repo, &["rev-parse", "HEAD"]);
    run_git(&repo, &["branch", "main", &stale_main_sha]);

    // Advance `master` with `.aira/config` configuring `qwen3-embedding:0.6b`.
    write_rel(
        &repo,
        ".aira/config",
        r#"{
  "schema": 2,
  "intel": {
    "gpu": {
      "embed_model": "qwen3-embedding:0.6b"
    }
  }
}"#,
    );
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "configure qwen3 on master"]);
    let master_sha = run_git(&repo, &["rev-parse", "HEAD"]);
    assert_ne!(master_sha, stale_main_sha);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    let synced = store.sync(&scope, false).unwrap();
    assert_eq!(
        synced.base_sha.as_deref(),
        Some(master_sha.as_str()),
        "local repo with HEAD -> refs/heads/master must prefer master over stale main"
    );

    // Populate DB ONLY with same-dimension rows from an incompatible model (`mxbai-embed-large`).
    store
        .upsert_embedding(
            &scope,
            &EmbeddingRecord {
                key: "doc:docs/guide.md:guide".to_string(),
                kind: "doc".to_string(),
                path: Some("docs/guide.md".to_string()),
                blob_sha: Some("b1".to_string()),
                model: "mxbai-embed-large".to_string(),
                encoding: VectorEncoding::F16,
                vector: vec![1.0, 0.0, 0.0],
            },
        )
        .unwrap();

    // `search_embeddings` (without explicit model_filter) resolves `.aira/config`'s
    // `qwen3-embedding:0.6b` and MUST return 0 hits rather than mixing `mxbai-embed-large`!
    let hits_before_embed = store
        .search_embeddings(&scope, &[1.0, 0.0, 0.0], None, 10)
        .unwrap();
    assert!(
        hits_before_embed.is_empty(),
        "configured model with 0 rows must not fall back to mxbai-embed-large: {hits_before_embed:?}"
    );

    // Once `qwen3-embedding:0.6b` is embedded, `search_embeddings` returns ONLY `qwen3` hits.
    store
        .upsert_embedding(
            &scope,
            &EmbeddingRecord {
                key: "doc:docs/guide.md:guide".to_string(),
                kind: "doc".to_string(),
                path: Some("docs/guide.md".to_string()),
                blob_sha: Some("b1".to_string()),
                model: "qwen3-embedding:0.6b".to_string(),
                encoding: VectorEncoding::F16,
                vector: vec![1.0, 0.0, 0.0],
            },
        )
        .unwrap();
    let hits_after_embed = store
        .search_embeddings(&scope, &[1.0, 0.0, 0.0], None, 10)
        .unwrap();
    assert_eq!(hits_after_embed.len(), 1);
    assert_eq!(hits_after_embed[0].model, "qwen3-embedding:0.6b");

    // Passing explicit `Some("default")` or `Some("DEFAULT")` must NOT filter `row.model == "default"`;
    // it delegates to active model resolution and returns the `qwen3-embedding:0.6b` row.
    let hits_default_filter = store
        .search_embeddings_for_model(&scope, &[1.0, 0.0, 0.0], None, Some("default"), 10)
        .unwrap();
    assert_eq!(hits_default_filter.len(), 1);
    assert_eq!(hits_default_filter[0].model, "qwen3-embedding:0.6b");
}

#[test]
fn v3_stale_deleted_symbol_and_legacy_doc_embeddings_do_not_fall_through() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    write_rel(
        &repo,
        "lib.py",
        "def old_fn():\n    return 1\n\ndef keep_fn():\n    return 2\n",
    );
    write_rel(&repo, "docs/old.md", "# Old Section\n\nBody.\n");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "v1"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    for (key, kind, path) in [
        ("sym:lib.py::old_fn", "symbol", "lib.py"),
        ("sym:lib.py::keep_fn", "symbol", "lib.py"),
        ("doc:999999", "doc", "docs/old.md"),
    ] {
        store
            .upsert_embedding(
                &scope,
                &EmbeddingRecord {
                    key: key.to_string(),
                    kind: kind.to_string(),
                    path: Some(path.to_string()),
                    blob_sha: Some("b1".to_string()),
                    model: "qwen3-embedding:0.6b".to_string(),
                    encoding: VectorEncoding::F16,
                    vector: vec![1.0, 0.0],
                },
            )
            .unwrap();
    }

    // Rename `old_fn` -> `new_fn` and delete `docs/old.md`, then sync WITHOUT re-running `embed`.
    write_rel(
        &repo,
        "lib.py",
        "def new_fn():\n    return 1\n\ndef keep_fn():\n    return 2\n",
    );
    fs::remove_file(repo.join("docs/old.md")).unwrap();
    run_git(&repo, &["add", "-A"]);
    run_git(&repo, &["commit", "-m", "v2"]);
    store.sync(&scope, false).unwrap();

    let hits = store
        .search_embeddings_for_model(&scope, &[1.0, 0.0], None, Some("default"), 10)
        .unwrap();
    let keys: Vec<&str> = hits.iter().map(|h| h.key.as_str()).collect();
    assert_eq!(
        keys,
        vec!["sym:lib.py::keep_fn"],
        "stale deleted sym:lib.py::old_fn and legacy doc:999999 must not fall through: {hits:?}"
    );
}

#[test]
fn v31_overlay_skips_denied_env_files_and_refuses_symlinks_escaping_worktree() {
    use std::os::unix::fs::symlink;

    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let outside = tmp.path().join("outside");
    let cache = tmp.path().join("cache");
    fs::create_dir_all(&outside).unwrap();
    init_git_repo(&repo);

    // Populate outside sensitive files that escaping symlinks will target.
    write_rel(
        &outside,
        "private.py",
        "def leaked_outside_fn(password=\"MADE-UP-VALUE\"):\n    return 1\n",
    );
    write_rel(
        &outside,
        "private.md",
        "# Outside Secret Heading\n\nMADE-UP-VALUE outside body.\n",
    );
    write_rel(
        &outside,
        "EV-9.md",
        "---\nstatus: open\n---\n**MADE-UP-VALUE outside ledger**\n\nOutside text.\n",
    );

    write_rel(
        &repo,
        ".aira/config",
        r#"{
  "schema": 2,
  "store": {
    "format": "entry-v1",
    "dir": "ledger",
    "classes": [{"name": "events", "prefixes": ["EV"], "statuses": ["open"]}]
  }
}"#,
    );
    write_rel(
        &repo,
        "src/auth.py",
        "def login(port, db_password_value):\n    password = get_password_from_store(port)\n    client(password=db_password_value)\n    return password\n",
    );
    write_rel(
        &repo,
        "ledger/EV-5.md",
        "---\nstatus: open\npassword: MADE-UP-VALUE\n---\n**Safe ledger title**\n\nBody.\n",
    );
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "initial safe repo"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    // 1. Safe code in `read_worktree_lines` must NOT be corrupted by canonical redactor.
    let safe_slice = store
        .read_worktree_lines(&scope, "src/auth.py", 1, 4)
        .unwrap();
    assert!(
        !safe_slice.redacted,
        "safe code identifiers falsely redacted: {:?}",
        safe_slice.content
    );
    assert!(safe_slice
        .content
        .contains("password = get_password_from_store(port)"));
    assert!(safe_slice
        .content
        .contains("client(password=db_password_value)"));

    // 2. Indexed ledger fields redact credentials at parse time.
    let ev5 = store.ledger_entry(&scope, "EV-5").unwrap().unwrap();
    assert_eq!(
        ev5.fields.get("password").and_then(|v| v.as_str()),
        Some("[REDACTED]")
    );

    // 3. Add untracked `config/prod.env`, `.env`, and symlinks escaping `repo` (both file & dir symlinks).
    let fake_stripe = ["sk", "live", "51AbCdEfGhIjKlMn"].join("_");
    write_rel(
        &repo,
        "config/prod.env",
        &format!("DB_PASS=supersecret12345\ntoken=tok_prod_987654321\nSTRIPE={fake_stripe}\n"),
    );
    write_rel(
        &repo,
        ".env",
        "AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY\n",
    );
    symlink(outside.join("private.py"), repo.join("src/escape_link.py")).unwrap();
    fs::create_dir_all(repo.join("docs")).unwrap();
    symlink(outside.join("private.md"), repo.join("docs/escape_link.md")).unwrap();
    symlink(outside.join("EV-9.md"), repo.join("ledger/EV-9.md")).unwrap();
    symlink(&outside, repo.join("docs/linked_outside_dir")).unwrap();

    // Overlay must ignore denied `.env`/`*.env` files and out-of-worktree symlinks completely!
    let st = store.index_state(&scope).unwrap();
    assert_eq!(
        st.overlay_files, 0,
        "denied .env/*.env files and out-of-worktree symlinks must not enter overlay"
    );
    assert!(store
        .find_symbols(&scope, "leaked_outside_fn", 10)
        .unwrap()
        .is_empty());
    assert!(store
        .symbols_in_file(&scope, "src/escape_link.py")
        .unwrap()
        .is_empty());
    assert!(store
        .search_docs(&scope, "Outside Secret Heading", 10)
        .unwrap()
        .is_empty());
    assert!(store
        .doc_sections(&scope, "docs/escape_link.md")
        .unwrap()
        .is_empty());
    assert!(store.ledger_entry(&scope, "EV-9").unwrap().is_none());
    assert!(store.find_files(&scope, "prod.env", 10).unwrap().is_empty());

    // Direct `read_worktree_lines` must also refuse `config/prod.env` and escaping symlinks!
    for denied in [
        "config/prod.env",
        ".env",
        "src/escape_link.py",
        "docs/escape_link.md",
    ] {
        assert!(
            store.read_worktree_lines(&scope, denied, 1, 5).is_err(),
            "read_worktree_lines must refuse {denied:?}"
        );
    }
}

#[test]
fn v31_resolve_default_base_sha_prefers_fresher_origin_master_when_local_master_is_behind() {
    let tmp = test_temp_dir();
    let origin_repo = tmp.path().join("origin-repo");
    let local_repo = tmp.path().join("local-repo");
    let feat_wt = tmp.path().join("feat-wt");
    let cache = tmp.path().join("cache");

    fs::create_dir_all(&origin_repo).unwrap();
    run_git(&origin_repo, &["init", "-b", "master"]);
    run_git(&origin_repo, &["config", "user.name", "Origin Bot"]);
    run_git(
        &origin_repo,
        &["config", "user.email", "origin@example.com"],
    );
    write_rel(
        &origin_repo,
        "pkg/base.py",
        "def from_commit_a():\n    return 1\n",
    );
    run_git(&origin_repo, &["add", "."]);
    run_git(&origin_repo, &["commit", "-m", "commit A"]);
    let sha_a = run_git(&origin_repo, &["rev-parse", "HEAD"]);

    // Clone origin into `local_repo` (local `master` == `origin/master` == sha_a).
    run_git(
        tmp.path(),
        &[
            "clone",
            origin_repo.to_str().unwrap(),
            local_repo.to_str().unwrap(),
        ],
    );
    run_git(&local_repo, &["config", "user.name", "Local Bot"]);
    run_git(&local_repo, &["config", "user.email", "local@example.com"]);

    // Advance `origin/master` by two commits and `git fetch origin` WITHOUT fast-forwarding local `master`!
    write_rel(
        &origin_repo,
        "pkg/fresher.py",
        "def from_origin_master():\n    return 2\n",
    );
    run_git(&origin_repo, &["add", "."]);
    run_git(&origin_repo, &["commit", "-m", "commit B on origin"]);
    write_rel(
        &origin_repo,
        "pkg/fresher2.py",
        "def from_origin_master_c():\n    return 3\n",
    );
    run_git(&origin_repo, &["add", "."]);
    run_git(&origin_repo, &["commit", "-m", "commit C on origin"]);
    let origin_sha_c = run_git(&origin_repo, &["rev-parse", "HEAD"]);
    assert_ne!(sha_a, origin_sha_c);

    run_git(&local_repo, &["fetch", "origin"]);
    assert_eq!(
        run_git(&local_repo, &["rev-parse", "refs/heads/master"]),
        sha_a
    );
    assert_eq!(
        run_git(&local_repo, &["rev-parse", "refs/remotes/origin/master"]),
        origin_sha_c
    );

    let common_path = fs::canonicalize(local_repo.join(".git")).unwrap();
    // 1. With `origin/HEAD` present, stale local `master` resolves to fresher `origin/master`.
    assert_eq!(
        intel_store::git::resolve_default_base_sha(&common_path, &local_repo).unwrap(),
        origin_sha_c
    );

    // 2. Even WITHOUT `refs/remotes/origin/HEAD` and from a linked feature worktree branched off `origin/master`,
    //    base resolution and `store.sync` still pick `origin_sha_c` (so `overlay_files == 0`!).
    let _ = Command::new("git")
        .arg("-C")
        .arg(&local_repo)
        .args(["remote", "set-head", "origin", "-d"])
        .output();
    run_git(
        &local_repo,
        &[
            "worktree",
            "add",
            "-b",
            "feat/from-origin",
            feat_wt.to_str().unwrap(),
            "origin/master",
        ],
    );
    let feat_scope = WorktreeScope::new(
        common_path.to_string_lossy().into_owned(),
        feat_wt.to_string_lossy(),
    );
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    let synced = store.sync(&feat_scope, false).unwrap();
    assert_eq!(
        synced.base_sha.as_deref(),
        Some(origin_sha_c.as_str()),
        "stale local master strictly behind origin/master must resolve to origin/master"
    );
    assert_eq!(
        store.index_state(&feat_scope).unwrap().overlay_files,
        0,
        "worktree at origin/master must have 0 overlay files after sync"
    );

    // 3. When local `master` is AHEAD of `origin/master` (or diverged), keep `local_sha`!
    write_rel(
        &local_repo,
        "pkg/local_diverged.py",
        "def local_only():\n    return 4\n",
    );
    run_git(&local_repo, &["add", "."]);
    run_git(&local_repo, &["commit", "-m", "local diverged commit"]);
    let diverged_local_sha = run_git(&local_repo, &["rev-parse", "refs/heads/master"]);
    assert_eq!(
        intel_store::git::resolve_default_base_sha(&common_path, &local_repo).unwrap(),
        diverged_local_sha,
        "diverged local master must keep local_sha"
    );

    run_git(&local_repo, &["merge", "--no-edit", "origin/master"]);
    let ahead_local_sha = run_git(&local_repo, &["rev-parse", "refs/heads/master"]);
    assert_eq!(
        intel_store::git::resolve_default_base_sha(&common_path, &local_repo).unwrap(),
        ahead_local_sha,
        "local master ahead of origin/master must keep local_sha"
    );
}

#[test]
fn v31_shared_base_sync_reads_aira_config_from_base_sha_not_caller_worktree() {
    let tmp = test_temp_dir();
    let main_repo = tmp.path().join("main-repo");
    let feat_wt = tmp.path().join("feat-wt");
    let cache = tmp.path().join("cache");
    init_git_repo(&main_repo);

    write_rel(
        &main_repo,
        "lib/core_fn.py",
        "def shared_target():\n    return 42\n",
    );
    write_rel(
        &main_repo,
        "docs/guide.md",
        "# Guide\n\n## Zebra\nShared base doc.\n",
    );
    run_git(&main_repo, &["add", "."]);
    run_git(&main_repo, &["commit", "-m", "main base without excludes"]);

    run_git(
        &main_repo,
        &[
            "worktree",
            "add",
            "-b",
            "feat/custom-excludes",
            feat_wt.to_str().unwrap(),
        ],
    );

    let common = fs::canonicalize(main_repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let main_scope = WorktreeScope::new(common.clone(), main_repo.to_string_lossy());
    let feat_scope = WorktreeScope::new(common, feat_wt.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);

    store.sync(&main_scope, false).unwrap();
    assert_eq!(
        store
            .find_symbols(&main_scope, "shared_target", 5)
            .unwrap()
            .len(),
        1
    );
    let docs_before = store.search_docs(&main_scope, "Zebra", 5).unwrap();
    assert!(docs_before.iter().any(|s| s.heading == "Zebra"));

    // Feature worktree first writes an uncommitted `.aira/config` with `exclude_globs`, syncs,
    // and then commits `.aira/config` on its branch and syncs again!
    write_rel(
        &feat_wt,
        ".aira/config",
        r#"{
  "schema": 2,
  "intel": {
    "exclude_globs": ["lib/**", "docs/**"]
  }
}"#,
    );
    store.sync(&feat_scope, true).unwrap();
    assert_eq!(
        store
            .find_symbols(&main_scope, "shared_target", 5)
            .unwrap()
            .len(),
        1,
        "uncommitted feature worktree exclude_globs must never purge shared base symbol rows"
    );
    assert_eq!(
        store.search_docs(&main_scope, "Zebra", 5).unwrap(),
        docs_before
    );

    run_git(&feat_wt, &["add", ".aira/config"]);
    run_git(&feat_wt, &["commit", "-m", "branch-local excludes"]);

    store.sync(&feat_scope, true).unwrap();

    // Shared base rows on `main_scope` MUST remain 100% intact!
    assert_eq!(
        store
            .find_symbols(&main_scope, "shared_target", 5)
            .unwrap()
            .len(),
        1,
        "feature worktree exclude_globs must never purge shared base symbol rows"
    );
    assert_eq!(
        store.search_docs(&main_scope, "Zebra", 5).unwrap(),
        docs_before,
        "feature worktree exclude_globs must never purge shared base doc rows"
    );
}

#[test]
fn v31_edges_to_filters_cross_language_name_matches_and_import_disproved_calls() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    // Go target definitions: `pkgA.New`, `Server.Close`, and receiver method `tuiRuntime.run`.
    write_rel(
        &repo,
        "internal/pkgA/a.go",
        "package pkgA\n\nfunc New() int { return 1 }\n\ntype Server struct{}\nfunc (s *Server) Close() error { return nil }\n\ntype tuiRuntime struct{}\nfunc (r *tuiRuntime) run() {}\nfunc invokeMethod(rt *tuiRuntime) { rt.run() }\n",
    );

    // Go caller that imports stdlib `errors`/`time`/`os` + external `github.com/ext/pkgB`,
    // calls `errors.New`, `time.Now`, `os.Remove`, `pkgB.New`, and unqualified `run()`!
    write_rel(
        &repo,
        "cmd/app/unrelated.go",
        "package main\n\nimport (\n\t\"errors\"\n\t\"os\"\n\t\"time\"\n\t\"github.com/ext/pkgB\"\n)\n\nfunc run() {}\n\nfunc doUnrelated() {\n\t_ = errors.New(\"boom\")\n\t_ = time.Now()\n\t_ = os.Remove(\"tmp\")\n\t_ = pkgB.New()\n\trun()\n}\n",
    );

    // Rust crate calling same-named `New()` / `Close()` and `use thiserror::Error`.
    write_rel(
        &repo,
        "crates/tool/src/lib.rs",
        "use thiserror::Error;\n\npub fn rust_caller() {\n    New();\n    let s = acquire();\n    s.Close();\n}\n",
    );

    run_git(&repo, &["add", "."]);
    run_git(
        &repo,
        &[
            "commit",
            "-m",
            "seed cross-lang and import-disproved fixtures",
        ],
    );

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    // 1. Neither `errors.New`, `pkgB.New`, nor Rust `New()` may match `internal/pkgA/a.go::New`, `pkgA.New`, or `New`!
    for q in ["internal/pkgA/a.go::New", "pkgA.New", "New"] {
        let callers = store.edges_to(&scope, q).unwrap();
        assert!(
            callers.is_empty(),
            "expected 0 callers for {q:?} (import-disproved + cross-language filtered), got: {callers:?}"
        );
    }

    // 2. Cross-language Rust `s.Close()` must never match Go `Server.Close`!
    for q in ["internal/pkgA/a.go::Server.Close", "Server.Close"] {
        let callers = store.edges_to(&scope, q).unwrap();
        assert!(
            callers.is_empty(),
            "Rust s.Close() must not match Go {q:?}: {callers:?}"
        );
    }

    // 3. Unqualified Go `run()` must not match Go receiver method `tuiRuntime.run`, while `rt.run()` DOES match as `Name`!
    let run_callers = store
        .edges_to(&scope, "internal/pkgA/a.go::tuiRuntime.run")
        .unwrap();
    assert_eq!(run_callers.len(), 1, "got: {run_callers:?}");
    assert_eq!(run_callers[0].src, "internal/pkgA/a.go::invokeMethod");
    assert_eq!(run_callers[0].confidence, EdgeConfidence::Name);
}

#[test]
fn v31_reexported_rust_assoc_fn_ts_esm_js_specifier_go_shadowed_method_and_env_parent_dir_work() {
    use std::os::unix::fs::symlink;

    let tmp = test_temp_dir();
    // Place the worktree under ancestor directories named `test.env` and `id_rsa_fix`
    // to verify `is_denied_secret_path` only inspects relative components inside `wt_canon`!
    let repo = tmp.path().join("test.env").join("id_rsa_fix").join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);

    // 1. Rust associated function on a crate-root re-exported type + stdlib `std::collections::HashMap::new`.
    write_rel(
        &repo,
        "crates/intel-store/src/sqlite.rs",
        "pub struct SqliteIndexStore;\nimpl SqliteIndexStore {\n    pub fn with_cache_dir() -> Self { Self }\n    pub fn new() -> Self { Self }\n}\n",
    );
    write_rel(
        &repo,
        "crates/intel-store/src/lib.rs",
        "pub mod sqlite;\npub use sqlite::SqliteIndexStore;\n",
    );
    write_rel(
        &repo,
        "crates/intel-server/src/backend.rs",
        "use std::collections::HashMap;\nuse intel_store::SqliteIndexStore;\n\npub fn open_store() {\n    let _m = HashMap::new();\n    let _s = SqliteIndexStore::with_cache_dir();\n}\n",
    );

    // 2. TypeScript Node16/NodeNext `.js` import specifier targeting `.ts` definition.
    write_rel(
        &repo,
        "web/src/helper.ts",
        "export function runTsHelper(): number {\n    return 1;\n}\n",
    );
    write_rel(
        &repo,
        "web/src/app.ts",
        "import { runTsHelper } from \"./helper.js\";\n\nexport function boot(): number {\n    return runTsHelper();\n}\n",
    );

    // 3. Python re-exported `Class.create()` (`from pkg import User; User.create()`).
    write_rel(
        &repo,
        "pkg/models.py",
        "class User:\n    @classmethod\n    def create(cls):\n        return cls()\n",
    );
    write_rel(
        &repo,
        "app/service.py",
        "from pkg import User\n\ndef make_user():\n    return User.create()\n",
    );

    // 4. Go shadowed variable calling receiver method (`import ".../internal/store"; func closeIt(store *store.Store) { store.Close() }`).
    write_rel(
        &repo,
        "internal/store/store.go",
        "package store\n\ntype Store struct{}\nfunc (s *Store) Close() error { return nil }\n",
    );
    write_rel(
        &repo,
        "cmd/cli/run.go",
        "package main\n\nimport \"github.com/battlesnake/aira/internal/store\"\n\nfunc closeIt(store *store.Store) error {\n\treturn store.Close()\n}\n",
    );

    run_git(&repo, &["add", "."]);
    run_git(
        &repo,
        &["commit", "-m", "re-export and ancestor-dir fixtures"],
    );

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();

    // Rust `SqliteIndexStore::with_cache_dir()` via `use intel_store::SqliteIndexStore` is preserved!
    let with_cache_callers = store
        .edges_to(
            &scope,
            "crates/intel-store/src/sqlite.rs::SqliteIndexStore::with_cache_dir",
        )
        .unwrap();
    assert!(
        with_cache_callers
            .iter()
            .any(|e| e.src == "crates/intel-server/src/backend.rs::open_store"),
        "re-exported Type::assoc_fn() caller must not be dropped: {with_cache_callers:?}"
    );

    // Rust `std::collections::HashMap::new()` is still disproved for `SqliteIndexStore::new`!
    let store_new_callers = store
        .edges_to(
            &scope,
            "crates/intel-store/src/sqlite.rs::SqliteIndexStore::new",
        )
        .unwrap();
    assert!(
        store_new_callers.is_empty(),
        "std::collections::HashMap::new() must be disproved: {store_new_callers:?}"
    );

    // TypeScript `./helper.js` resolves `web/src/helper.ts::runTsHelper` as `EdgeConfidence::Ast`!
    let ts_callers = store
        .edges_to(&scope, "web/src/helper.ts::runTsHelper")
        .unwrap();
    let ts_call = ts_callers
        .iter()
        .find(|e| e.src == "web/src/app.ts::boot")
        .expect("TS ./helper.js caller found");
    assert_eq!(ts_call.confidence, EdgeConfidence::Ast);

    // Python re-exported `User.create()` is preserved as `Name`!
    let py_callers = store
        .edges_to(&scope, "pkg/models.py::User.create")
        .unwrap();
    assert!(
        py_callers
            .iter()
            .any(|e| e.src == "app/service.py::make_user"),
        "Python re-exported User.create() caller must be preserved: {py_callers:?}"
    );

    // Go shadowed `store.Close()` is preserved as `Name`!
    let go_close_callers = store
        .edges_to(&scope, "internal/store/store.go::Store.Close")
        .unwrap();
    assert_eq!(go_close_callers.len(), 1, "got: {go_close_callers:?}");
    assert_eq!(go_close_callers[0].src, "cmd/cli/run.go::closeIt");
    assert_eq!(go_close_callers[0].confidence, EdgeConfidence::Name);

    // Ancestor dirs `test.env` and `id_rsa_fix` above `wt_canon` must NOT block valid worktree files
    // in either `read_worktree_lines` or live overlay!
    assert!(store
        .read_worktree_lines(&scope, "web/src/app.ts", 1, 4)
        .is_ok());
    write_rel(
        &repo,
        "web/src/dirty.ts",
        "export function dirtyOk(): number { return 7; }\n",
    );
    write_rel(&repo, "config/prod.env", "DB_PASS=supersecret12345\n");
    symlink(
        repo.join("config/prod.env"),
        repo.join("web/src/env_alias.ts"),
    )
    .unwrap();

    assert_eq!(
        store.find_symbols(&scope, "dirtyOk", 5).unwrap().len(),
        1,
        "overlay must index dirty files even when worktree sits under test.env/id_rsa_fix"
    );
    assert!(
        store
            .read_worktree_lines(&scope, "web/src/env_alias.ts", 1, 1)
            .is_err(),
        "in-worktree symlink to config/prod.env must still be denied"
    );
}

#[test]
fn v31_concurrent_v2_migration_waits_cleanly_and_stale_building_status_reports_syncing_false() {
    use std::sync::{Arc, Barrier};
    use std::thread;

    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    let cache = tmp.path().join("cache");
    init_git_repo(&repo);
    write_rel(&repo, "src/app.py", "def target():\n    return 1\n");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "v2 migration repo"]);

    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    let scope = WorktreeScope::new(common, repo.to_string_lossy());

    // Build initial DB, then downgrade it in-place to a v2 schema (`user_version = 2`,
    // `edges` table WITHOUT `dst_name`) containing 2,000 edges to exercise backfill lock duration.
    let probe_store = SqliteIndexStore::with_cache_dir(&cache);
    let db_path = probe_store.db_path_for_scope(&scope);
    drop(probe_store);
    fs::create_dir_all(db_path.parent().unwrap()).unwrap();
    let base_sha = run_git(&repo, &["rev-parse", "HEAD"]);
    {
        let conn = rusqlite::Connection::open(&db_path).unwrap();
        conn.execute_batch(
            "PRAGMA journal_mode = WAL;
             CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
             CREATE TABLE files (path TEXT PRIMARY KEY, blob_sha TEXT NOT NULL, language TEXT NOT NULL, kind TEXT NOT NULL, line_count INTEGER NOT NULL, indexed_at INTEGER NOT NULL);
             CREATE TABLE symbols (id TEXT PRIMARY KEY, name TEXT NOT NULL, qualified_name TEXT NOT NULL, kind TEXT NOT NULL, language TEXT NOT NULL, file TEXT NOT NULL, start_line INTEGER NOT NULL, end_line INTEGER NOT NULL, signature TEXT, parent_symbol TEXT, is_test INTEGER NOT NULL, blob_sha TEXT);
             CREATE TABLE edges (id INTEGER PRIMARY KEY AUTOINCREMENT, src TEXT NOT NULL, dst TEXT NOT NULL, kind TEXT NOT NULL, file TEXT NOT NULL, line INTEGER NOT NULL, confidence TEXT NOT NULL, meta_json TEXT);
             INSERT INTO meta (key, value) VALUES ('status', 'ready'), ('complete', '1');",
        )
        .unwrap();
        conn.execute(
            "INSERT INTO meta (key, value) VALUES ('base_sha', ?1)",
            rusqlite::params![base_sha],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO symbols VALUES ('src/app.py::target', 'target', 'target', 'function', 'python', 'src/app.py', 1, 2, 'def target()', NULL, 0, 'b1')",
            [],
        )
        .unwrap();
        let tx = conn.unchecked_transaction().unwrap();
        for i in 0..2000 {
            tx.execute(
                "INSERT INTO edges (src, dst, kind, file, line, confidence, meta_json) VALUES (?1, 'obj.target', 'calls', 'src/caller.py', ?2, 'ast', NULL)",
                rusqlite::params![format!("src/caller.py::fn_{i}"), i + 1],
            )
            .unwrap();
        }
        tx.commit().unwrap();
        conn.execute_batch("PRAGMA user_version = 2;").unwrap();
    }

    // 1. Six concurrent threads opening separate `SqliteIndexStore` instances on the v2 DB
    //    must all wait cleanly via `BEGIN IMMEDIATE` + `busy_timeout` with ZERO lock errors!
    let barrier = Arc::new(Barrier::new(6));
    let mut handles = Vec::new();
    for _ in 0..6 {
        let b = Arc::clone(&barrier);
        let c = cache.clone();
        let sc = scope.clone();
        handles.push(thread::spawn(move || {
            let s = SqliteIndexStore::with_cache_dir(&c);
            b.wait();
            let edges = s.edges_to(&sc, "src/app.py::target")?;
            Ok::<usize, StoreError>(edges.len())
        }));
    }
    for h in handles {
        let count = h
            .join()
            .expect("thread join")
            .expect("concurrent v2->v3 open_and_migrate");
        assert_eq!(count, 2000);
    }

    // 2. Stale persisted `status = 'building'` row (left by a killed process) must NOT report `syncing = true`!
    {
        let conn = rusqlite::Connection::open(&db_path).unwrap();
        conn.execute(
            "UPDATE meta SET value = 'building' WHERE key = 'status'",
            [],
        )
        .unwrap();
        conn.execute("UPDATE meta SET value = '0' WHERE key = 'complete'", [])
            .unwrap();
    }
    let fresh_store = SqliteIndexStore::with_cache_dir(&cache);
    let stale_state = fresh_store.index_state(&scope).unwrap();
    assert_eq!(stale_state.status, IndexStatus::Building);
    assert!(!stale_state.complete);
    assert!(
        !stale_state.syncing,
        "stale persisted status='building' with no active sync must report syncing=false"
    );
}

// verifies: AIRA-426
#[test]
fn a_changed_path_the_overlay_does_not_index_hides_its_base_rows() {
    let tmp = test_temp_dir();
    let (repo, cache) = (tmp.path().join("repo"), tmp.path().join("cache"));
    init_git_repo(&repo);
    write_rel(&repo, "src/a.py", "def link_fn():\n    return 1\n");
    write_rel(&repo, "lib/core.py", "def lib_fn():\n    return 1\n");
    write_rel(&repo, "lib/gone.py", "def gone_fn():\n    return 1\n");
    write_rel(&repo, "lib/same.py", "def same_fn():\n    return 1\n");
    write_rel(&repo, "nested/x.py", "def nested_fn():\n    return 1\n");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "base"]);
    let scope = WorktreeScope::new(repo.join(".git").to_string_lossy(), repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    store.sync(&scope, false).unwrap();
    let files_before = store.repo_map_stats(&scope).unwrap().files_total;

    // A symlink that leaves the worktree, a file and a deletion under a new exclude, and a
    // file replaced by a nested repository.
    write_rel(
        tmp.path(),
        "outside.py",
        "def outside_fn():\n    return 2\n",
    );
    fs::remove_file(repo.join("src/a.py")).unwrap();
    std::os::unix::fs::symlink(tmp.path().join("outside.py"), repo.join("src/a.py")).unwrap();
    write_rel(
        &repo,
        ".aira/config",
        r#"{"schema": 1, "intel": {"exclude_globs": ["lib/**"]}}"#,
    );
    write_rel(
        &repo,
        "lib/core.py",
        "def lib_fn_renamed():\n    return 2\n",
    );
    fs::remove_file(repo.join("lib/gone.py")).unwrap();
    fs::remove_file(repo.join("nested/x.py")).unwrap();
    init_git_repo(&repo.join("nested/x.py"));

    for (file, name) in [
        ("src/a.py", "link_fn"),
        ("lib/core.py", "lib_fn"),
        ("lib/gone.py", "gone_fn"),
        ("nested/x.py", "nested_fn"),
    ] {
        assert!(
            store.find_symbols(&scope, name, 10).unwrap().is_empty(),
            "{name} no longer exists in {file}"
        );
        assert!(store.symbols_in_file(&scope, file).unwrap().is_empty());
    }
    // Neither the outside file nor the excluded one is indexed.
    for name in ["outside_fn", "lib_fn_renamed"] {
        assert!(store.find_symbols(&scope, name, 10).unwrap().is_empty());
    }
    // An unchanged file under the new exclude still shows its base rows: they are current.
    assert_eq!(store.find_symbols(&scope, "same_fn", 10).unwrap().len(), 1);

    let stats = store.repo_map_stats(&scope).unwrap();
    assert_eq!(stats.files_total, files_before - 4 + 1, "the config is new");
    // The count and the snapshot agree.
    let counted = store.index_state(&scope).unwrap().overlay_files;
    let _rpc = store.begin_rpc_overlay_scope();
    assert_eq!(counted, 5);
    assert_eq!(store.index_state(&scope).unwrap().overlay_files, counted);
}

// verifies: AIRA-426
#[test]
fn a_failed_second_build_does_not_mark_the_finished_index_as_error() {
    use std::time::{Duration, Instant};
    let tmp = test_temp_dir();
    let (repo, cache) = (tmp.path().join("repo"), tmp.path().join("cache"));
    init_git_repo(&repo);
    write_rel(&repo, "a.py", "def alpha():\n    return 1\n");
    // The first build to run the plugin waits in it until `go` exists; later ones do not.
    let (started, go) = (tmp.path().join("started"), tmp.path().join("go"));
    let script = format!(
        "cat >/dev/null; if mkdir '{}' 2>/dev/null; then while [ ! -e '{}' ]; do sleep 0.02; done; fi",
        started.display(),
        go.display()
    );
    let config = serde_json::json!({
        "schema": 1, "intel": {"plugins": {"edges": ["sh", "-c", script]}}
    });
    write_rel(&repo, ".aira/config", &config.to_string());
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "base"]);
    let scope = WorktreeScope::new(repo.join(".git").to_string_lossy(), repo.to_string_lossy());

    let slow = {
        let (cache, scope) = (cache.clone(), scope.clone());
        std::thread::spawn(move || {
            SqliteIndexStore::with_cache_dir(&cache).sync_with_report_shared(&scope, false)
        })
    };
    let deadline = Instant::now() + Duration::from_secs(10);
    while !started.exists() {
        assert!(Instant::now() < deadline, "the first build never started");
        std::thread::sleep(Duration::from_millis(5));
    }
    // A second store is a second process: they share no in-process lock.
    let mut store = SqliteIndexStore::with_cache_dir(&cache);
    assert_eq!(
        store.sync(&scope, false).unwrap().status,
        IndexStatus::Ready
    );
    // Now let the first build go on and fail, as it does with "database is locked".
    rusqlite::Connection::open(store.db_path_for_scope(&scope))
        .unwrap()
        .execute_batch(
            "CREATE TRIGGER refuse BEFORE INSERT ON files BEGIN SELECT RAISE(ABORT, 'refused'); END;",
        )
        .unwrap();
    fs::write(&go, "").unwrap();
    slow.join().unwrap().expect_err("the first build fails");

    let state = store.index_state(&scope).unwrap();
    assert_eq!(state.status, IndexStatus::Ready);
    assert!(state.complete);
    assert_eq!(store.find_symbols(&scope, "alpha", 5).unwrap().len(), 1);
}

fn committed_scope(repo: &Path) -> WorktreeScope {
    run_git(repo, &["add", "."]);
    run_git(repo, &["commit", "-m", "fixture"]);
    let common = fs::canonicalize(repo.join(".git"))
        .unwrap()
        .to_string_lossy()
        .into_owned();
    WorktreeScope::new(common, repo.to_string_lossy())
}

#[test]
fn slices_mask_prefixed_keys_settings_literals_and_a_key_body_cut_from_its_begin_line() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    init_git_repo(&repo);
    write_rel(
        &repo,
        "src/settings.py",
        "db_password = \"made-up-db-value\"\nstripe_api_key = \"made-up-stripe-value\"\npassword = supplied\n",
    );
    write_rel(
        &repo,
        "src/dial.go",
        "package src\n\nfunc dial() {\n\tpassword := \"made-up-dial-value\"\n\tuse(password)\n}\n",
    );
    write_rel(
        &repo,
        "deploy/app.ini",
        "[db]\nhost = localhost\npassword = correcthorsebattery\n",
    );
    let body: Vec<String> = (0..10)
        .map(|i| format!("FAKEKEYBODY{i}{}", "Zm9v".repeat(12)))
        .collect();
    write_rel(
        &repo,
        "tests/fixture_key.py",
        &format!(
            "KEY = \"\"\"\n-----BEGIN RSA PRIVATE KEY-----\n{}\n-----END RSA PRIVATE KEY-----\n\"\"\"\nAFTER = 1\n",
            body.join("\n")
        ),
    );
    let scope = committed_scope(&repo);
    let store = SqliteIndexStore::with_cache_dir(tmp.path().join("cache"));

    let py = store
        .read_worktree_lines(&scope, "src/settings.py", 1, 3)
        .unwrap();
    assert_eq!(
        py.content,
        "db_password = \"[REDACTED]\"\nstripe_api_key = \"[REDACTED]\"\npassword = supplied"
    );
    assert!(py.redacted);

    let go = store
        .read_worktree_lines(&scope, "src/dial.go", 4, 5)
        .unwrap();
    assert_eq!(go.content, "\tpassword := \"[REDACTED]\"\n\tuse(password)");

    let ini = store
        .read_worktree_lines(&scope, "deploy/app.ini", 2, 3)
        .unwrap();
    assert_eq!(ini.content, "host = localhost\npassword = [REDACTED]");

    // The window starts below the BEGIN line, and one window holds neither marker.
    for (start, end) in [(4, 13), (5, 8)] {
        let key = store
            .read_worktree_lines(&scope, "tests/fixture_key.py", start, end)
            .unwrap();
        assert!(
            key.redacted && !key.content.contains("FAKEKEYBODY"),
            "key body leaked from lines {start}..={end}: {:?}",
            key.content
        );
        assert_eq!((key.start_line, key.end_line), (start, end));
    }
    // Line numbers below the key are those of the file on disk.
    let after = store
        .read_worktree_lines(&scope, "tests/fixture_key.py", 15, 15)
        .unwrap();
    assert_eq!(after.content, "AFTER = 1");
    assert!(!after.redacted);
}

#[test]
fn source_and_docs_named_after_a_key_are_indexed_while_key_and_credential_files_are_not() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    init_git_repo(&repo);
    write_rel(
        &repo,
        "ssh/id_rsa_test.go",
        "package ssh\n\nfunc CheckMadeUpKeyLoad() bool {\n\treturn true\n}\n",
    );
    write_rel(
        &repo,
        "docs/id_ed25519_rotation.md",
        "# Rotation steps\n\nText.\n",
    );
    write_rel(&repo, "ssh/id_ecdsa", "made-up key file\n");
    write_rel(&repo, "terraform.tfvars", "region = \"made-up\"\n");
    let scope = committed_scope(&repo);
    let mut store = SqliteIndexStore::with_cache_dir(tmp.path().join("cache"));
    store.sync(&scope, false).unwrap();

    let found = store.find_symbols(&scope, "CheckMadeUpKeyLoad", 5).unwrap();
    assert!(
        found.iter().any(|s| s.file == "ssh/id_rsa_test.go"),
        "ssh/id_rsa_test.go is missing from the index: {found:?}"
    );
    assert!(!store
        .search_docs(&scope, "Rotation steps", 5)
        .unwrap()
        .is_empty());
    for denied in ["ssh/id_ecdsa", "terraform.tfvars"] {
        assert!(
            store.read_worktree_lines(&scope, denied, 1, 1).is_err(),
            "{denied} must be refused"
        );
    }
}

#[test]
fn ledger_fields_are_masked_by_key_even_when_front_matter_defeats_text_masking() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    init_git_repo(&repo);
    // The first string ends in `password=`; masking the raw text would swallow the closing quote
    // and leave the front matter unparsable.
    write_rel(
        &repo,
        ".aira/tickets/AIRA-7.md",
        "---\n{\"schema\":1,\"id\":\"AIRA-7\",\"title\":\"T\",\"status\":\"open\",\n \"note\":\"set password=\"        ,\"other\":\"api_key=made-up-value-77\",\n \"clientSecret\":\"made-up-client\",\"api_key\":12345678}\n---\nBody.\n",
    );
    let scope = committed_scope(&repo);
    let mut store = SqliteIndexStore::with_cache_dir(tmp.path().join("cache"));
    store.sync(&scope, false).unwrap();
    let rec = store.ledger_entry(&scope, "AIRA-7").unwrap().unwrap();
    assert_eq!(rec.fields["note"], "set password=");
    assert_eq!(rec.fields["other"], "api_key=[REDACTED]");
    assert_eq!(rec.fields["clientSecret"], "[REDACTED]");
    assert_eq!(rec.fields["api_key"], "[REDACTED]");
    assert_eq!(rec.fields["schema"], 1);
}

// verifies: AIRA-429
#[test]
fn is_indexed_file_follows_the_overlay_and_rejects_expression_text() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    init_git_repo(&repo);
    write_rel(&repo, "tests/conftest.py", "X = 1\n");
    write_rel(&repo, "tests/gone.py", "Y = 1\n");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "base"]);
    let common = fs::canonicalize(repo.join(".git")).unwrap();
    let scope = WorktreeScope::new(common.to_string_lossy(), repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(tmp.path().join("cache"));
    store.sync(&scope, false).unwrap();
    fs::remove_file(repo.join("tests/gone.py")).unwrap();
    write_rel(&repo, "tests/new.py", "Z = 1\n");

    let known = |p: &str| store.is_indexed_file(&scope, p).unwrap();
    assert!(known("tests/conftest.py"));
    assert!(known("tests/new.py"), "overlay file");
    assert!(!known("tests/gone.py"), "deleted in the worktree");
    assert!(!known(
        "serde_json::from_str(include_str!(\"../tests/fixtures/x.json\")).unwrap"
    ));
}

// verifies: AIRA-429
#[test]
fn a_passed_deadline_refuses_lookups_and_is_remembered_until_the_scope_ends() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    init_git_repo(&repo);
    write_rel(&repo, "a.py", "def a():\n    pass\n");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "base"]);
    let common = fs::canonicalize(repo.join(".git")).unwrap();
    let scope = WorktreeScope::new(common.to_string_lossy(), repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(tmp.path().join("cache"));
    store.sync(&scope, false).unwrap();

    let ample = DeadlineScope::enter(Instant::now() + Duration::from_secs(60));
    assert_eq!(store.symbols_in_file(&scope, "a.py").unwrap().len(), 1);
    assert!(!ample.missed());
    drop(ample);

    let past = DeadlineScope::enter(Instant::now());
    assert!(!past.missed(), "nothing was refused yet");
    assert!(matches!(
        store.edges_to(&scope, "a"),
        Err(StoreError::DeadlineExceeded)
    ));
    assert!(past.missed());
    assert!(
        store.index_state(&scope).unwrap().complete,
        "the state stays readable"
    );
    drop(past);
    assert_eq!(store.symbols_in_file(&scope, "a.py").unwrap().len(), 1);
}

/// What every read method of [`IndexStore`] says about the files of the test below.
fn all_reads(store: &SqliteIndexStore, scope: &WorktreeScope) -> Vec<(&'static str, Vec<String>)> {
    fn rows<T: std::fmt::Debug>(found: Vec<T>) -> Vec<String> {
        // The blob is known only for committed files. It is the last field.
        let row = |row: &T| {
            format!("{row:?}")
                .split(", blob_sha: ")
                .next()
                .map(String::from)
        };
        let mut rows: Vec<String> = found.iter().filter_map(row).collect();
        rows.sort();
        rows
    }
    let code = ["src/edited.py", "src/gone.py"];
    let docs = ["docs/edited.md", "docs/gone.md"];
    let callers = ["old_shared", "new_shared", "gone_shared"].map(|name| {
        let file = if name == "gone_shared" {
            code[1]
        } else {
            code[0]
        };
        format!("{file}::{name}")
    });
    let read = |path: &&str| store.read_worktree_lines(scope, path, 1, 1).ok();
    let known = |path: &&str| store.is_indexed_file(scope, path).unwrap();
    let in_file = |path: &str| store.symbols_in_file(scope, path).unwrap();
    let sections = |path: &str| store.doc_sections(scope, path).unwrap();
    let from = |src: &String| store.edges_from(scope, src).unwrap();
    let to = |dst: &str| store.edges_to(scope, dst).unwrap();
    let search = |query: &str| store.find_symbols(scope, query, 50).unwrap();
    let files = |query: &str| store.find_files(scope, query, 50).unwrap();
    let ledger = |id: &str| store.ledger_entry(scope, id).unwrap();
    let is_shared = |name: &str| name.contains("shared");
    vec![
        (
            "symbols_in_file",
            rows(code.into_iter().flat_map(in_file).collect()),
        ),
        (
            "find_symbols",
            rows(["shared", "twice"].into_iter().flat_map(search).collect()),
        ),
        ("edges_from", rows(callers.iter().flat_map(from).collect())),
        (
            "edges_to",
            // How sure an edge is depends on where the callee is defined.
            rows(
                ["callee", "src/gone.py::gone_shared"]
                    .into_iter()
                    .flat_map(to)
                    .collect(),
            ),
        ),
        (
            "doc_sections",
            rows(docs.into_iter().flat_map(sections).collect()),
        ),
        (
            "search_docs",
            rows(store.search_docs(scope, "shared", 50).unwrap()),
        ),
        (
            "ledger_entry",
            rows(
                ["AIRA-1", "AIRA-2"]
                    .into_iter()
                    .filter_map(ledger)
                    .collect(),
            ),
        ),
        (
            "read_worktree_lines",
            rows(code.iter().filter_map(read).collect()),
        ),
        (
            "find_files",
            // `one` is a word of no path, only a part of one.
            rows(
                ["edited gone new", "one"]
                    .into_iter()
                    .flat_map(files)
                    .collect(),
            ),
        ),
        (
            "repo_map_stats",
            rows(vec![store.repo_map_stats(scope).unwrap()]),
        ),
        (
            "count_same_name_definitions",
            rows(vec![store
                .count_same_name_definitions(scope, "twice")
                .unwrap()]),
        ),
        (
            "symbols_named",
            rows(store.symbols_named(scope, "twice").unwrap()),
        ),
        (
            "symbols_matching",
            rows(
                ["", "src"]
                    .into_iter()
                    .flat_map(|dir| store.symbols_matching(scope, dir, &is_shared).unwrap())
                    .collect(),
            ),
        ),
        ("files_under", rows(store.files_under(scope, "").unwrap())),
        (
            "is_indexed_file",
            rows(code.iter().filter(|path| known(path)).collect()),
        ),
    ]
}

// A dirty worktree reads like an index that was built from its files: no row of an edited or
// deleted file comes back, and none comes twice.
// verifies: AIRA-430
#[test]
fn every_read_sees_the_worktree_and_not_the_rows_it_replaced() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    init_git_repo(&repo);
    let ticket = |id: &str, title: &str| {
        write_rel(
            &repo,
            &format!(".aira/tickets/{id}.md"),
            &format!("---\n{{\"schema\":1,\"id\":\"{id}\",\"title\":\"{title}\",\"status\":\"open\",\"kind\":\"bug\"}}\n---\nBody.\n"),
        );
    };
    let twice = "def twice():\n    return 1\n";
    write_rel(
        &repo,
        "src/kept.py",
        &format!("from src.gone import gone_shared\n\n\ndef callee():\n    return gone_shared()\n\n\n{twice}"),
    );
    for (path, name) in [
        ("src/edited.py", "old_shared"),
        ("src/gone.py", "gone_shared"),
    ] {
        let source = format!("def {name}():\n    return callee()\n\n\n{twice}");
        write_rel(&repo, path, &source);
    }
    write_rel(&repo, "docs/edited.md", "# Old shared\n\nText.\n");
    write_rel(&repo, "docs/gone.md", "# Gone shared\n\nText.\n");
    ticket("AIRA-1", "Old");
    ticket("AIRA-2", "Gone");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "base"]);
    let common = fs::canonicalize(repo.join(".git")).unwrap();
    let scope = WorktreeScope::new(common.to_string_lossy(), repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(tmp.path().join("cache"));
    store.sync(&scope, false).unwrap();
    let base = all_reads(&store, &scope);

    // A new read method has to be in the list above.
    let source = include_str!("../src/lib.rs");
    let source = source.split_once("pub trait IndexStore").unwrap().1;
    let source = source.split_once("\n}\n").unwrap().0;
    let methods = source
        .lines()
        .filter_map(|line| line.trim().strip_prefix("fn "));
    let methods: std::collections::BTreeSet<&str> =
        methods.filter_map(|line| line.split('(').next()).collect();
    // These two are about the index and the history, not about files of the worktree.
    let other = ["index_state", "recent_commits"];
    let read = base.iter().map(|(method, _)| *method).chain(other);
    assert_eq!(read.collect::<std::collections::BTreeSet<_>>(), methods);

    write_rel(
        &repo,
        "src/edited.py",
        "\ndef new_shared():\n    return callee()\n",
    );
    write_rel(&repo, "src/new.py", twice);
    write_rel(&repo, "docs/edited.md", "# New shared\n\nText.\n");
    ticket("AIRA-1", "New");
    for path in ["src/gone.py", "docs/gone.md", ".aira/tickets/AIRA-2.md"] {
        fs::remove_file(repo.join(path)).unwrap();
    }
    let live = all_reads(&store, &scope);

    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "edited"]);
    let mut rebuilt = SqliteIndexStore::with_cache_dir(tmp.path().join("rebuilt"));
    rebuilt.sync(&scope, true).unwrap();
    let rebuilt = all_reads(&rebuilt, &scope);
    for ((base, live), rebuilt) in base.iter().zip(&live).zip(&rebuilt) {
        assert_ne!(base, live, "the edits do not show");
        assert_eq!(live, rebuilt);
    }
}

// verifies: AIRA-430
#[test]
fn a_search_over_all_names_stops_soon_after_its_deadline() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    init_git_repo(&repo);
    let source: String = (0..600)
        .map(|i| format!("def f{i}():\n    pass\n"))
        .collect();
    write_rel(&repo, "a.py", &source);
    write_rel(&repo, "empty.py", "");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "base"]);
    let common = fs::canonicalize(repo.join(".git")).unwrap();
    let scope = WorktreeScope::new(common.to_string_lossy(), repo.to_string_lossy());
    let mut store = SqliteIndexStore::with_cache_dir(tmp.path().join("cache"));
    store.sync(&scope, false).unwrap();

    // The deadline passes while the first name is looked at.
    let (looked_at, deadline) = (Cell::new(0), RefCell::new(None));
    let keep = |_: &str| {
        looked_at.set(looked_at.get() + 1);
        let mut deadline = deadline.borrow_mut();
        deadline.get_or_insert_with(|| DeadlineScope::enter(Instant::now()));
        true
    };
    assert!(matches!(
        store.symbols_matching(&scope, "", &keep),
        Err(StoreError::DeadlineExceeded)
    ));
    assert!(looked_at.get() <= 256, "{}", looked_at.get());
    deadline.take();

    // An empty file can be read, but not from its second line.
    let whole = store.read_worktree_lines(&scope, "empty.py", 1, u32::MAX);
    let whole = whole.unwrap();
    assert_eq!((whole.content.as_str(), whole.end_line), ("", 1));
    assert!(store.read_worktree_lines(&scope, "empty.py", 2, 3).is_err());
}

// verifies: AIRA-431, AIRA-433
#[test]
fn changes_against_the_base_are_those_of_the_branch_and_of_the_worktree() {
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    init_git_repo(&repo);
    for name in [
        "same",
        "branch",
        "dirty",
        "gone",
        "gone_dirty",
        "back",
        "old",
        "untrack",
    ] {
        write_rel(
            &repo,
            &format!("{name}.py"),
            &format!("def {name}(): pass\n"),
        );
    }
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "base"]);
    let base = run_git(&repo, &["rev-parse", "HEAD"]).trim().to_string();

    write_rel(&repo, "branch.py", "def changed(): pass\n");
    write_rel(&repo, "new.py", "def new(): pass\n");
    write_rel(&repo, "new_gone.py", "def new_gone(): pass\n");
    run_git(&repo, &["rm", "-q", "gone.py", "back.py"]);
    run_git(&repo, &["mv", "old.py", "moved.py"]);
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "branch"]);

    write_rel(&repo, "dirty.py", "def edited(): pass\n");
    write_rel(&repo, "back.py", "def again(): pass\n");
    write_rel(&repo, "staged.py", "def staged(): pass\n");
    run_git(&repo, &["add", "staged.py"]);
    run_git(&repo, &["rm", "-q", "--cached", "untrack.py"]);
    write_rel(&repo, "dir/untracked file.py", "def untracked(): pass\n");
    fs::remove_file(repo.join("gone_dirty.py")).unwrap();
    fs::remove_file(repo.join("new_gone.py")).unwrap();

    let found = intel_store::git::worktree_changes_against_base(&repo, &base).unwrap();
    assert_eq!(
        found.modified,
        [
            "back.py",
            "branch.py",
            "dir/untracked file.py",
            "dirty.py",
            "moved.py",
            "new.py",
            "staged.py",
            "untrack.py"
        ]
    );
    let added: Vec<&str> = found.added.iter().map(String::as_str).collect();
    assert_eq!(
        added,
        ["dir/untracked file.py", "moved.py", "new.py", "staged.py"]
    );
    assert_eq!(found.deleted, ["gone.py", "gone_dirty.py", "old.py"]);
}

/// A base that is far behind makes every request see hundreds of changed files.
// verifies: AIRA-431
#[test]
fn a_worktree_state_is_read_once_and_a_change_reads_only_what_changed() {
    use intel_store::overlay::{compute_overlay, OverlayCache};
    let tmp = test_temp_dir();
    let repo = tmp.path().join("repo");
    init_git_repo(&repo);
    write_rel(&repo, "base.py", "def base(): pass\n");
    run_git(&repo, &["add", "."]);
    run_git(&repo, &["commit", "-m", "base"]);
    let base = run_git(&repo, &["rev-parse", "HEAD"]).trim().to_string();
    // More than the 512 files that were kept when each request parsed the rest again.
    for i in 0..600 {
        write_rel(
            &repo,
            &format!("m{i}.py"),
            &format!("def f{i:04}(): pass\n"),
        );
    }
    std::os::unix::fs::symlink("nowhere", repo.join("broken.py")).unwrap();
    let scope = WorktreeScope::new(repo.join(".git").to_string_lossy(), repo.to_string_lossy());
    let cache = OverlayCache::new();
    let read = || compute_overlay(&scope, &base, &Default::default(), [0; 32], &cache).unwrap();

    std::thread::sleep(std::time::Duration::from_millis(2_100));
    let first = read();
    assert_eq!(cache.len(), 600);
    // A request without time takes what is known, and does not lose it.
    write_rel(&repo, "late.py", "def late(): pass\n");
    let late = {
        let _deadline = intel_store::DeadlineScope::enter(std::time::Instant::now());
        compute_overlay(&scope, &base, &Default::default(), [0; 32], &cache)
    };
    assert!(
        matches!(late, Err(StoreError::DeadlineExceeded)),
        "{late:?}"
    );
    let then = read();
    assert_eq!(then.code_files["late.py"].symbols[0].name, "late");
    assert!(std::sync::Arc::ptr_eq(
        &first.code_files["m8.py"],
        &then.code_files["m8.py"]
    ));
    fs::remove_file(repo.join("late.py")).unwrap();
    let first = read();
    let again = read();
    assert!(std::sync::Arc::ptr_eq(&first, &again));

    // The same length and the same modification time: only the inode tells.
    let path = repo.join("m7.py");
    let modified = fs::metadata(&path).unwrap().modified().unwrap();
    write_rel(&repo, "m7.py", "def g0007(): pass\n");
    let file = fs::File::options().write(true).open(&path).unwrap();
    file.set_modified(modified).unwrap();
    let edited = read();
    assert_eq!(edited.code_files["m7.py"].symbols[0].name, "g0007");
    assert!(std::sync::Arc::ptr_eq(
        &first.code_files["m8.py"],
        &edited.code_files["m8.py"]
    ));
    // It was edited a moment ago, so it is read again; the others are not.
    write_rel(&repo, "m7.py", "def h0007(): pass\n");
    assert_eq!(read().code_files["m7.py"].symbols[0].name, "h0007");

    fs::remove_file(&path).unwrap();
    assert!(!read().code_files.contains_key("m7.py"));
}
