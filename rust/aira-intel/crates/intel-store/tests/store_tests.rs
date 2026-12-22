use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;

use intel_parse::{encode_scip_index, scip_proto, symbol_info_kind, symbol_role};
use intel_proto::{edge_kind, EdgeConfidence, IndexStatus, SymbolKind};
use intel_store::{
    CitationStore, EmbeddingRecord, EmbeddingStore, IndexStore, IndexWriter, SqliteIndexStore,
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

    // Citations (`covers:` and `verifies:`).
    let cites = store.citations_for_ledger(&scope, "VR-207").unwrap();
    assert_eq!(cites.len(), 2);
    assert!(cites
        .iter()
        .any(|c| c.kind == "covers" && c.file == "src/router.py"));
    assert!(cites
        .iter()
        .any(|c| c.kind == "verifies" && c.file == "tests/test_router.py"));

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
    // (vs >10s with the old O(N_deleted * N_fts_rows) per-file FTS5 scan).
    assert!(
        elapsed.as_millis() < 2500,
        "bulk purge of 602 files with 1,100 symbols took {:?} (want <2500ms)",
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
                    "INSERT INTO fts_symbols (symbol_id, name, qualified_name, file, signature)
                     VALUES (?1, ?2, ?3, ?4, ?5)",
                )
                .unwrap();
            for i in 0..12_000 {
                let id = format!("src/gen_{i}.py::verify_item_{i}");
                let name = format!("verify_item_{i}");
                let file = format!("src/gen_{i}.py");
                let sig = format!("def verify_item_{i}(ctx, payload)");
                ins_sym
                    .execute(rusqlite::params![id, name, name, file, sig])
                    .unwrap();
                ins_fts_sym
                    .execute(rusqlite::params![id, name, name, file, sig])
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
                    "INSERT INTO fts_docs (section_id, path, heading, slug, body_text)
                     VALUES (?1, ?2, ?3, ?4, ?5)",
                )
                .unwrap();
            for i in 0..1_500 {
                let path = format!("docs/gen_{i}.md");
                let heading = format!("Pipeline Verification Section {i}");
                let slug = format!("pipeline-verification-section-{i}");
                ins_doc
                    .execute(rusqlite::params![path, heading, slug, filler_body])
                    .unwrap();
                let row_id = tx.last_insert_rowid();
                ins_fts_doc
                    .execute(rusqlite::params![row_id, path, heading, slug, filler_body])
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
    assert!(syms_stripe
        .iter()
        .any(|s| s.name == "verify_stripe_webhook_signature"));
    assert!(!syms_verify.is_empty());
    assert!(docs_stripe.iter().any(|d| d.path == "docs/webhooks.md"));
    assert!(!docs_verify.is_empty());
    let _ = (syms_multi, docs_multi);
}
