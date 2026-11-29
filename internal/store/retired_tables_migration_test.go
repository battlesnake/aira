package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenDBDropsRetiredTablesAndPassesEject(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	common := filepath.Join(base, "common")
	gitDir := filepath.Join(common, "worktrees", "main")
	mkdirAllForTest(t, root, common, gitDir)

	projectID, worktreeID, err := CanonicalScopeIdentity(common, gitDir)
	if err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(base, "state", "state.db")
	registryPath := filepath.Join(base, "state", "registry.jsonl")
	mkdirAllForTest(t, filepath.Dir(dbPath))

	raw, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	legacyDDL := []string{
		`CREATE TABLE projects (
			project_id TEXT PRIMARY KEY, slug TEXT NOT NULL, common_dir TEXT NOT NULL,
			config_digest TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL
		)`,
		`CREATE TABLE gates (
			project_id TEXT NOT NULL, gate_id TEXT NOT NULL, definition_digest TEXT NOT NULL,
			definition_json TEXT NOT NULL, PRIMARY KEY(project_id, gate_id),
			FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
		)`,
		`CREATE TABLE gate_results (
			project_id TEXT NOT NULL, gate_id TEXT NOT NULL, subject TEXT NOT NULL,
			seq INTEGER NOT NULL, verdict TEXT NOT NULL, code TEXT NOT NULL,
			trusted INTEGER NOT NULL, suspect INTEGER NOT NULL, record_json TEXT NOT NULL,
			PRIMARY KEY(project_id, gate_id, subject),
			FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE,
			FOREIGN KEY(project_id, gate_id) REFERENCES gates(project_id, gate_id) ON DELETE CASCADE
		)`,
		`CREATE TABLE gate_proofs (
			project_id TEXT NOT NULL, seq INTEGER NOT NULL, gate_id TEXT NOT NULL,
			record_json TEXT NOT NULL, PRIMARY KEY(project_id, seq),
			FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE,
			FOREIGN KEY(project_id, gate_id) REFERENCES gates(project_id, gate_id) ON DELETE CASCADE
		)`,
		`CREATE TABLE gate_attestations (
			project_id TEXT NOT NULL, seq INTEGER NOT NULL, gate_id TEXT NOT NULL,
			record_json TEXT NOT NULL, PRIMARY KEY(project_id, seq),
			FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE,
			FOREIGN KEY(project_id, gate_id) REFERENCES gates(project_id, gate_id) ON DELETE CASCADE
		)`,
		`CREATE TABLE command_event_counter (
			project_id TEXT PRIMARY KEY, next_number INTEGER NOT NULL, next_seq INTEGER NOT NULL,
			FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
		)`,
		`CREATE TABLE command_events (
			project_id TEXT NOT NULL, id TEXT NOT NULL, at TEXT NOT NULL, at_seq INTEGER NOT NULL,
			key TEXT NOT NULL, key_source TEXT NOT NULL, status TEXT NOT NULL,
			PRIMARY KEY(project_id, id),
			FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
		)`,
		`CREATE TABLE supervisor_leases (
			project_id TEXT NOT NULL, run_id TEXT NOT NULL, state TEXT NOT NULL,
			generation INTEGER NOT NULL, holder_token_hash TEXT NOT NULL,
			holder_pid INTEGER NOT NULL, holder_start_tick INTEGER NOT NULL,
			holder_boot_id TEXT NOT NULL, last_heartbeat_mono_ns INTEGER NOT NULL,
			ttl_ns INTEGER NOT NULL, actor TEXT NOT NULL, worktree_id TEXT NOT NULL,
			PRIMARY KEY(project_id, run_id),
			FOREIGN KEY(project_id) REFERENCES projects(project_id) ON DELETE CASCADE
		)`,
	}
	for _, stmt := range legacyDDL {
		if _, err := raw.Exec(stmt); err != nil {
			_ = raw.Close()
			t.Fatal(err)
		}
	}
	seedStatements := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO projects(project_id, slug, common_dir, config_digest, created_at) VALUES (?, 'legacy', ?, 'digest', '2026-01-01T00:00:00Z')`, []any{projectID, common}},
		{`INSERT INTO gates(project_id, gate_id, definition_digest, definition_json) VALUES (?, 'g1', 'd1', '{}')`, []any{projectID}},
		{`INSERT INTO gate_results(project_id, gate_id, subject, seq, verdict, code, trusted, suspect, record_json) VALUES (?, 'g1', 'HEAD', 1, 'pass', 'OK', 1, 0, '{}')`, []any{projectID}},
		{`INSERT INTO gate_proofs(project_id, seq, gate_id, record_json) VALUES (?, 1, 'g1', '{}')`, []any{projectID}},
		{`INSERT INTO gate_attestations(project_id, seq, gate_id, record_json) VALUES (?, 1, 'g1', '{}')`, []any{projectID}},
		{`INSERT INTO command_event_counter(project_id, next_number, next_seq) VALUES (?, 2, 2)`, []any{projectID}},
		{`INSERT INTO command_events(project_id, id, at, at_seq, key, key_source, status) VALUES (?, 'CMD-1', '2026-01-01T00:00:00Z', 1, 'go test', 'program-subcommand', 'exited')`, []any{projectID}},
		{`INSERT INTO supervisor_leases(project_id, run_id, state, generation, holder_token_hash, holder_pid, holder_start_tick, holder_boot_id, last_heartbeat_mono_ns, ttl_ns, actor, worktree_id) VALUES (?, 'RUN-1', 'held', 1, 'tok', 1, 1, 'boot', 0, 1000, 'sup', ?)`, []any{projectID, worktreeID}},
	}
	for _, seed := range seedStatements {
		if _, err := raw.Exec(seed.query, seed.args...); err != nil {
			_ = raw.Close()
			t.Fatal(err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := OpenDB(dbPath, registryPath)
	if err != nil {
		t.Fatalf("OpenDB on legacy DB with 7 retired tables: %v", err)
	}
	defer db.Close()

	for _, table := range retiredTablesDropOrder {
		exists, err := tableExists(context.Background(), db.db, table)
		if err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Fatalf("retired table %q survived OpenDB", table)
		}
	}

	scope, err := NewScope(db, ScopeOptions{
		Root: root, CommonDir: common, GitDir: gitDir,
		ProjectID: projectID, WorktreeID: worktreeID,
		ProjectSlug: "legacy", Prefixes: []string{"LEG"}, ConfigDigest: "digest",
	})
	if err != nil {
		t.Fatalf("NewScope after migration: %v", err)
	}
	_ = scope

	registration, err := db.ProjectRegistration(context.Background(), projectID)
	if err != nil {
		t.Fatalf("ProjectRegistration: %v", err)
	}
	ejected, err := db.Eject(context.Background(), registration, false)
	if err != nil {
		t.Fatalf("Eject failed after retired-table drop: %v", err)
	}
	if ejected.ProjectID != projectID {
		t.Fatalf("ejected=%+v", ejected)
	}
}

func TestAlreadyMigratedDatabaseTakesZeroWriteTransactionsOnReopen(t *testing.T) {
	base := t.TempDir()
	dbPath := filepath.Join(base, "state", "state.db")
	registryPath := filepath.Join(base, "state", "registry.jsonl")
	mkdirAllForTest(t, filepath.Dir(dbPath))

	raw, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE gates (project_id TEXT NOT NULL, gate_id TEXT NOT NULL, PRIMARY KEY(project_id, gate_id))`); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	first, err := OpenDB(dbPath, registryPath)
	if err != nil {
		t.Fatalf("initial OpenDB: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	pool, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	pool.SetMaxOpenConns(1)

	commits := 0
	s := &Store{db: pool, beforeCommit: func() { commits++ }}
	ctx := context.Background()
	if err := s.dropRetiredTables(ctx); err != nil {
		t.Fatalf("dropRetiredTables on migrated DB: %v", err)
	}
	if commits != 0 {
		t.Fatalf("dropRetiredTables on already-migrated DB committed %d write transactions, want 0", commits)
	}
	if err := s.initDB(ctx); err != nil {
		t.Fatalf("initDB on already-migrated DB: %v", err)
	}
	if commits != 0 {
		t.Fatalf("initDB on already-migrated DB committed %d BEGIN IMMEDIATE write transactions, want 0", commits)
	}
}

func mkdirAllForTest(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}
