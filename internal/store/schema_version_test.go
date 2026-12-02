package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSchemaVersionFastPathAndConfineDBSplit(t *testing.T) {
	base := t.TempDir()
	dbPath := filepath.Join(base, "state.db")
	regPath := filepath.Join(base, "registry.jsonl")

	db, err := OpenDB(dbPath, regPath)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer db.Close()

	// Verify confine.db is opened lazily (not created on pure state.db OpenDB).
	if _, statErr := os.Stat(ConfineDBPathFor(dbPath)); !os.IsNotExist(statErr) {
		t.Fatalf("confine.db was eagerly created before any confine call: err=%v", statErr)
	}
	confineConn, err := db.getConfineDB(context.Background())
	if err != nil {
		t.Fatalf("getConfineDB: %v", err)
	}

	// 1. Verify PRAGMA user_version on both state.db and confine.db.
	var stateVer, confineVer int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&stateVer); err != nil || stateVer != stateSchemaVersion {
		t.Fatalf("state.db user_version = %d (err=%v), want %d", stateVer, err, stateSchemaVersion)
	}
	if err := confineConn.QueryRow(`PRAGMA user_version`).Scan(&confineVer); err != nil || confineVer != confineSchemaVersion {
		t.Fatalf("confine.db user_version = %d (err=%v), want %d", confineVer, err, confineSchemaVersion)
	}

	// 2. Verify durability/performance PRAGMAs on state.db vs confine.db.
	var stateSync, stateSecDel int
	if err := db.db.QueryRow(`PRAGMA synchronous`).Scan(&stateSync); err != nil || stateSync != 2 {
		t.Fatalf("state.db synchronous = %d (err=%v), want 2 (FULL)", stateSync, err)
	}
	if err := db.db.QueryRow(`PRAGMA secure_delete`).Scan(&stateSecDel); err != nil || stateSecDel != 1 {
		t.Fatalf("state.db secure_delete = %d (err=%v), want 1 (ON)", stateSecDel, err)
	}
	var confineMode string
	var confineSync, confineSecDel int
	if err := confineConn.QueryRow(`PRAGMA journal_mode`).Scan(&confineMode); err != nil || confineMode != "wal" {
		t.Fatalf("confine.db journal_mode = %q (err=%v), want wal", confineMode, err)
	}
	if err := confineConn.QueryRow(`PRAGMA synchronous`).Scan(&confineSync); err != nil || confineSync != 1 {
		t.Fatalf("confine.db synchronous = %d (err=%v), want 1 (NORMAL)", confineSync, err)
	}
	if err := confineConn.QueryRow(`PRAGMA secure_delete`).Scan(&confineSecDel); err != nil || confineSecDel != 0 {
		t.Fatalf("confine.db secure_delete = %d (err=%v), want 0 (OFF)", confineSecDel, err)
	}

	// 3. Verify confine_* tables live ONLY in confine.db, never state.db.
	for _, table := range []string{"confine_peak_history", "confine_runs", "confine_session_tiers"} {
		var n int
		if err := db.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("state.db unexpectedly contains %s (n=%d err=%v)", table, n, err)
		}
		if err := confineConn.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("confine.db missing %s (n=%d err=%v)", table, n, err)
		}
	}

	// 4. Verify redundant confine indexes are absent.
	for _, redundant := range []string{"confine_runs_ended_at", "confine_peak_history_signature", "confine_peak_history_kind_signature"} {
		var n int
		if err := confineConn.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, redundant).Scan(&n); err != nil || n != 0 {
			t.Fatalf("confine.db still has redundant index %s (n=%d err=%v)", redundant, n, err)
		}
	}

	// 5. Reopen executes zero write transactions (data_version unchanged on a bystander).
	bystanderState, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer bystanderState.Close()
	bystanderConfine, err := sql.Open("sqlite", ConfineDBPathFor(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer bystanderConfine.Close()

	var stateDVBefore, confineDVBefore int
	if err := bystanderState.QueryRow(`PRAGMA data_version`).Scan(&stateDVBefore); err != nil {
		t.Fatal(err)
	}
	if err := bystanderConfine.QueryRow(`PRAGMA data_version`).Scan(&confineDVBefore); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenDB(dbPath, regPath)
	if err != nil {
		t.Fatalf("reopen OpenDB: %v", err)
	}
	if _, err := reopened.getConfineDB(context.Background()); err != nil {
		t.Fatalf("reopen getConfineDB: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	var stateDVAfter, confineDVAfter int
	if err := bystanderState.QueryRow(`PRAGMA data_version`).Scan(&stateDVAfter); err != nil {
		t.Fatal(err)
	}
	if err := bystanderConfine.QueryRow(`PRAGMA data_version`).Scan(&confineDVAfter); err != nil {
		t.Fatal(err)
	}
	if stateDVAfter != stateDVBefore || confineDVAfter != confineDVBefore {
		t.Fatalf("reopen mutated schema: state data_version %d->%d, confine %d->%d", stateDVBefore, stateDVAfter, confineDVBefore, confineDVAfter)
	}
}

func TestConfinePeakHistoryCommandKeyFallback(t *testing.T) {
	db := openConfineHistoryTestDB(t)
	ctx := context.Background()
	repo := "0123456789abcdef"
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	peak := int64(512 << 20)
	anon := int64(300 << 20)
	capB := int64(1 << 30)
	for i := 0; i < 3; i++ {
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo,
			Signature: "/wt/a/pytest\x00-q", CommandKey: "argv:pytest",
			Peak: &peak, AnonPeak: &anon, Budget: &capB, BudgetBasis: "cap:daemon:reserve",
			At: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Exact hit returns usedFallback=false.
	exact, fallback, err := db.ConfinePeakHistoryWithFallback(ctx, repo, "/wt/a/pytest\x00-q", "argv:pytest")
	if err != nil || fallback || exact.TotalCount != 3 || exact.MaxCleanAnonPeak != anon {
		t.Fatalf("exact lookup = (%+v, fallback=%v, err=%v)", exact, fallback, err)
	}

	// Cold-start new worktree signature falls back to normalized command_key.
	fb, usedFallback, err := db.ConfinePeakHistoryWithFallback(ctx, repo, "/wt/b/pytest\x00-q", "argv:pytest")
	if err != nil || !usedFallback || fb.TotalCount != 3 || fb.MaxCleanAnonPeak != anon {
		t.Fatalf("fallback lookup = (%+v, usedFallback=%v, err=%v)", fb, usedFallback, err)
	}

	// Unrelated repo does not bleed fallback history.
	other, usedOther, err := db.ConfinePeakHistoryWithFallback(ctx, "fedcba9876543210", "/wt/b/pytest\x00-q", "argv:pytest")
	if err != nil || usedOther || other.TotalCount != 0 {
		t.Fatalf("cross-repo fallback = (%+v, used=%v, err=%v), want empty", other, usedOther, err)
	}
}

func TestStoreGetDoesNotScanUnrelatedTicketFiles(t *testing.T) {
	s := queryTestStore(t)
	ticket, err := s.CreateTicket(context.Background(), testCreateInput("fast get target", "body"))
	if err != nil {
		t.Fatal(err)
	}
	// Plant an unreadable ticket file in .aira/tickets/ (directory instead of regular file).
	// A full-directory scan would inspect it; single-ticket Store.Get must ignore unrelated files.
	if err := os.Mkdir(filepath.Join(s.root, ".aira", "tickets", "AIRA-999.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ticket.ID)
	if err != nil || got.Ticket.ID != ticket.ID || got.Ticket.Title != "fast get target" {
		t.Fatalf("Get(%s) with unrelated corrupt ticket entry = (%+v, %v)", ticket.ID, got, err)
	}
}

func TestAppendEventAndReceiptO1TailFastPath(t *testing.T) {
	s := queryTestStore(t)
	journalPath := filepath.Join(s.auditDir, "journal.jsonl")
	for seq := int64(1); seq <= 5; seq++ {
		ev := eventRecord{ProjectID: s.projectID, Seq: seq, At: "2026-12-01T00:00:00Z", Actor: "a", Verb: "v", Target: "t", PayloadDigest: "d"}
		if err := appendEventIfMissing(journalPath, ev, journalPath+".lock"); err != nil {
			t.Fatalf("append seq %d: %v", seq, err)
		}
	}
	// Duplicate of an earlier seq falls back and dedups cleanly.
	dup := eventRecord{ProjectID: s.projectID, Seq: 2, At: "2026-12-01T00:00:00Z", Actor: "a", Verb: "v", Target: "t", PayloadDigest: "d"}
	if err := appendEventIfMissing(journalPath, dup, journalPath+".lock"); err != nil {
		t.Fatalf("dedup earlier seq 2: %v", err)
	}
	// Conflicting earlier seq falls back and fails closed.
	conflict := dup
	conflict.Actor = "evil"
	if err := appendEventIfMissing(journalPath, conflict, journalPath+".lock"); err == nil {
		t.Fatal("expected key conflict on earlier seq 2")
	}

	// Receipts monotonic fast path + duplicate fallback.
	for seq := int64(1); seq <= 5; seq++ {
		r := AllocationReceipt{ProjectID: s.projectID, WorktreeID: s.worktreeID, ID: "AIRA-1", Path: ".aira/tickets/AIRA-1.md", Seq: seq, State: "allocated"}
		if err := s.appendReceiptIfMissing(r); err != nil {
			t.Fatalf("append receipt seq %d: %v", seq, err)
		}
	}
	// Replaying seq 2 is idempotent.
	if err := s.appendReceiptIfMissing(AllocationReceipt{ProjectID: s.projectID, WorktreeID: s.worktreeID, ID: "AIRA-1", Path: ".aira/tickets/AIRA-1.md", Seq: 2, State: "allocated"}); err != nil {
		t.Fatalf("dedup receipt seq 2: %v", err)
	}
}
