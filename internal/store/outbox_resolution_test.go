// verifies: AIRA-73 — the outbox carries exactly ONE truth about whether an
// intent is still outstanding (`materialised`), never a second, never-written
// `resolution` column alongside it.

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aira/internal/domain"
)

// assertOutboxResolutionAbsent is the shared oracle for both directions of the
// AIRA-73 deletion: the column must not exist, and the partial unique index
// must key off `materialised` alone. Asserting both matters — dropping the
// column while leaving the index predicate behind is not representable (SQLite
// refuses the DROP), but recreating the index without re-establishing its
// uniqueness IS representable, and silently loses the single-writer guard.
func assertOutboxResolutionAbsent(t *testing.T, db *sql.DB) {
	t.Helper()
	rows, err := db.Query(`PRAGMA table_info(outbox)`)
	if err != nil {
		t.Fatalf("table_info(outbox): %v", err)
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var cid int
		var name, columnType string
		var notNull, primaryKey int
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatal(err)
		}
		columns = append(columns, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, name := range columns {
		if name == "resolution" {
			t.Fatalf("outbox still carries the deleted resolution column: %v", columns)
		}
	}
	if len(columns) == 0 {
		t.Fatal("outbox has no columns at all — the schema read did not establish anything")
	}

	var indexSQL string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='index' AND name='unresolved_path_intent'`).Scan(&indexSQL); err != nil {
		t.Fatalf("outbox partial unique index is missing entirely: %v", err)
	}
	normalized := strings.Join(strings.Fields(indexSQL), " ")
	if !strings.Contains(normalized, "UNIQUE INDEX") {
		t.Fatalf("unresolved_path_intent is no longer UNIQUE: %q", normalized)
	}
	if !strings.Contains(normalized, "WHERE materialised = 0") {
		t.Fatalf("unresolved_path_intent lost its materialised predicate: %q", normalized)
	}
	if strings.Contains(normalized, "resolution IS NULL") {
		t.Fatalf("unresolved_path_intent still filters on the deleted resolution column: %q", normalized)
	}
}

// assertUnmaterialisedPathIntentIsExclusive proves the surviving predicate
// still enforces what the two-predicate one did: at most one unmaterialised
// intent per (project, worktree, path). Without this, a migration that dropped
// the index and forgot to recreate it would pass every schema-shape check.
func assertUnmaterialisedPathIntentIsExclusive(t *testing.T, db *sql.DB, project, worktree, path string) {
	t.Helper()
	insert := func(seq int) error {
		_, err := db.Exec(`INSERT INTO outbox(project_id,seq,worktree_id,path,verb,precondition_digest,intended_digest)
			VALUES(?,?,?,?,'set','before','after')`, project, seq, worktree, path)
		return err
	}
	if err := insert(9001); err != nil {
		t.Fatalf("first unmaterialised intent must be accepted: %v", err)
	}
	if err := insert(9002); err == nil {
		t.Fatal("second unmaterialised intent on the same path was accepted; the partial unique index no longer bites")
	} else if !strings.Contains(strings.ToLower(err.Error()), "unique") {
		t.Fatalf("second intent failed for the wrong reason: %v", err)
	}
	// The index is partial, so materialising the first one must free the path.
	if _, err := db.Exec(`UPDATE outbox SET materialised=1 WHERE project_id=? AND seq=9001`, project); err != nil {
		t.Fatal(err)
	}
	if err := insert(9002); err != nil {
		t.Fatalf("materialising the first intent must free the path, got: %v", err)
	}
}

// TestFreshOutboxSchemaCarriesNoResolutionColumn covers a database created by
// the current DDL.
func TestFreshOutboxSchemaCarriesNoResolutionColumn(t *testing.T) {
	base := t.TempDir()
	db, err := OpenDB(filepath.Join(base, "state.db"), filepath.Join(base, "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	assertOutboxResolutionAbsent(t, db.db)
	if _, err := db.db.Exec(`INSERT INTO projects VALUES ('fresh','fresh','/fresh','','now')`); err != nil {
		t.Fatal(err)
	}
	assertUnmaterialisedPathIntentIsExclusive(t, db.db, "fresh", "main", ".aira/tickets/FRESH-1.md")
}

func TestConflictedIntentIsRetirable(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "main")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	s := testStore(t, root, filepath.Join(base, "common"), filepath.Join(base, "state"))
	ctx := context.Background()

	ticket, err := s.CreateTicket(ctx, domain.CreateTicketInput{
		Title: "conflicted", Kind: domain.KindFeature, Severity: domain.SeverityP2,
	})
	if err != nil {
		t.Fatalf("create ticket: %v", err)
	}
	path := filepath.Join(root, ".aira", "tickets", ticket.ID+".md")
	precondition, err := fileDigest(path)
	if err != nil {
		t.Fatal(err)
	}

	// An intent is committed against that precondition, and then a writer
	// outside AIRA (a human edit, a branch checkout, a merge) changes the file
	// before the intent is materialised.
	intended := []byte("--- intended body, never written ---\n")
	intent, err := s.preparePathMutation(ctx, path, precondition, intended, "set")
	if err != nil {
		t.Fatalf("prepare the intent: %v", err)
	}
	thirdParty := []byte("--- a third party got here first ---\n")
	if err := os.WriteFile(path, thirdParty, 0o644); err != nil {
		t.Fatal(err)
	}

	pendingCount := func() int {
		t.Helper()
		var pending int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE project_id=? AND materialised=0`, s.projectID).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		return pending
	}

	// Reconcile still records a finding and still leaves the intent pending —
	// every time, not just the first. Retire is an EXPLICIT operator decision,
	// so nothing automatic may make it for them.
	for pass := 0; pass < 2; pass++ {
		if err := s.reconcile(ctx); !errors.Is(err, ErrWriteConflict) {
			t.Fatalf("reconcile pass %d = %v, want ErrWriteConflict", pass, err)
		}
		if got := pendingCount(); got != 1 {
			t.Fatalf("after reconcile pass %d, pending=%d, want 1", pass, got)
		}
	}

	// Nor does a full index rebuild, the heaviest automatic repair AIRA offers.
	if err := s.Rebuild(ctx); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if got := pendingCount(); got != 1 {
		t.Fatalf("after Rebuild, pending=%d, want 1 (no automatic repair may retire a conflicted intent)", got)
	}

	// The explicit resolution, by the reconciliation finding key the operator
	// actually sees.
	result, err := s.RetireIntent(ctx, fmt.Sprintf("reconcile:%s:%d", s.worktreeID, intent.Seq))
	if err != nil {
		t.Fatalf("retire the conflicted intent: %v", err)
	}
	if result.Seq != intent.Seq || result.Path != path {
		t.Fatalf("retire reported %+v, want seq=%d path=%s", result, intent.Seq, path)
	}

	// Consequence 1, closed: the physical path admits a later writer again.
	if _, err := s.preparePathMutation(ctx, path, digestBytes(thirdParty), intended, "set"); err != nil {
		t.Fatalf("later writer after retire = %v, want it to be admitted", err)
	}

	// Consequence 2, closed: the eject durability guard's own query no longer
	// counts the retired intent. The admission probe above deliberately left a
	// new pending row of its own — a different intent, not the retired one — so
	// it is dropped here rather than being allowed to mask the assertion.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM outbox WHERE project_id=? AND seq=?`,
		s.projectID, pendingSeqFor(t, s, path)); err != nil {
		t.Fatal(err)
	}
	var ejectGuard int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE project_id=? AND materialised=0`, s.projectID).Scan(&ejectGuard); err != nil {
		t.Fatal(err)
	}
	if ejectGuard != 0 {
		t.Fatalf("eject's durability guard still counts %d unresolved materialisations", ejectGuard)
	}

	// Consequence 3, closed: reconcile does not see the retired intent again.
	if err := s.reconcile(ctx); err != nil {
		t.Fatalf("reconcile after retire = %v, want nil", err)
	}

	// And the third party's content is untouched: retire abandons AIRA's claim,
	// it does not overwrite anyone.
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(onDisk) != string(thirdParty) {
		t.Fatalf("retire modified the working tree; file=%q", onDisk)
	}

	// Finally, the guard is genuinely PASSED, not merely counted: a real Eject
	// now gets through the durability check that used to refuse forever. This is
	// last because a successful eject drops the project's rows.
	db := &DB{db: s.db}
	if _, err := db.Eject(ctx, ProjectRegistration{
		ProjectID: s.projectID, Slug: "aira", CommonDir: filepath.Join(base, "common"),
		Prefixes: []ProjectPrefix{{Prefix: "AIRA", Kind: "ticket"}},
	}, false); err != nil {
		t.Fatalf("eject after retire = %v, want it to pass the durability guard", err)
	}
}

// pendingSeqFor returns the single pending intent sequence for a path.
func pendingSeqFor(t *testing.T, s *Store, path string) int64 {
	t.Helper()
	var seq int64
	if err := s.db.QueryRowContext(context.Background(),
		`SELECT seq FROM outbox WHERE project_id=? AND worktree_id=? AND path=? AND materialised=0`,
		s.projectID, s.worktreeID, path).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	return seq
}
