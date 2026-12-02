package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aira/internal/domain"
	"golang.org/x/sys/unix"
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

func TestOutOfOrderJSONLHWMDetectsReplayConflict(t *testing.T) {
	s := queryTestStore(t)
	journalPath := filepath.Join(s.auditDir, "journal.jsonl")
	ev12 := eventRecord{ProjectID: s.projectID, Seq: 12, At: "2026-12-01T00:00:12Z", Actor: "a", Verb: "v", Target: "t12", PayloadDigest: "d12"}
	ev11 := eventRecord{ProjectID: s.projectID, Seq: 11, At: "2026-12-01T00:00:11Z", Actor: "a", Verb: "v", Target: "t11", PayloadDigest: "d11"}
	if err := appendEventIfMissing(journalPath, ev12, journalPath+".lock"); err != nil {
		t.Fatal(err)
	}
	if err := appendEventIfMissing(journalPath, ev11, journalPath+".lock"); err != nil {
		t.Fatal(err)
	}
	// Replay identical seq 12: must dedup without duplicating.
	if err := appendEventIfMissing(journalPath, ev12, journalPath+".lock"); err != nil {
		t.Fatalf("idempotent replay of out-of-order seq 12 failed: %v", err)
	}
	// Replay conflicting seq 12: HWM must still be 12 (not 11!) so full scan catches conflict.
	conflict := ev12
	conflict.Actor = "evil"
	if err := appendEventIfMissing(journalPath, conflict, journalPath+".lock"); !errors.Is(err, errJournalKeyConflict) {
		t.Fatalf("conflicting replay of seq 12 err=%v, want errJournalKeyConflict", err)
	}
}

func TestUpgradeMigratesLegacyConfineTablesAndProjectCounters(t *testing.T) {
	base := t.TempDir()
	dbPath := filepath.Join(base, "state.db")
	regPath := filepath.Join(base, "registry.jsonl")

	legacyConn, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	legacyDDL := []string{
		`CREATE TABLE projects (project_id TEXT PRIMARY KEY, slug TEXT NOT NULL, common_dir TEXT NOT NULL, config_digest TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)`,
		`CREATE TABLE rant_counter (project_id TEXT PRIMARY KEY, next_number INTEGER NOT NULL, next_seq INTEGER NOT NULL)`,
		`CREATE TABLE test_report_counter (project_id TEXT PRIMARY KEY, next_number INTEGER NOT NULL, next_seq INTEGER NOT NULL)`,
		`CREATE TABLE compute_event_counter (project_id TEXT PRIMARY KEY, next_number INTEGER NOT NULL, next_seq INTEGER NOT NULL)`,
		`CREATE TABLE quota_snapshot_counter (project_id TEXT PRIMARY KEY, next_number INTEGER NOT NULL, next_seq INTEGER NOT NULL)`,
		`CREATE TABLE rants (project_id TEXT NOT NULL, id TEXT NOT NULL, body TEXT NOT NULL, severity TEXT NOT NULL DEFAULT '', idempotency_key TEXT, actor TEXT NOT NULL, session TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '', observed_at TEXT NOT NULL DEFAULT '', received_at TEXT NOT NULL, resolver_version TEXT NOT NULL DEFAULT '', seq INTEGER NOT NULL, redacted INTEGER NOT NULL DEFAULT 0, origin_project_id TEXT NOT NULL DEFAULT '', PRIMARY KEY(project_id,id), UNIQUE(project_id,seq))`,
		`CREATE TABLE confine_peak_history (signature TEXT NOT NULL, peak_rss INTEGER, oom INTEGER NOT NULL, at TEXT NOT NULL, kind TEXT NOT NULL DEFAULT 'confine', budget INTEGER, budget_basis TEXT, wall_ms INTEGER, wait_ms INTEGER, started_at_ms INTEGER, repo TEXT, anon_peak INTEGER, cpu_us INTEGER)`,
		`CREATE TABLE confine_runs (scope_id TEXT PRIMARY KEY, parent_scope_id TEXT NOT NULL DEFAULT '', owner TEXT NOT NULL DEFAULT '', repo TEXT NOT NULL DEFAULT 'none', worktree_id TEXT NOT NULL DEFAULT '', ticket_id TEXT NOT NULL DEFAULT '', phase TEXT NOT NULL DEFAULT '', label TEXT NOT NULL DEFAULT '', command_key TEXT NOT NULL DEFAULT '', argv_preview TEXT NOT NULL DEFAULT '', enqueued_at_ms INTEGER NOT NULL, started_at_ms INTEGER NOT NULL DEFAULT 0, ended_at_ms INTEGER NOT NULL, wait_ms INTEGER NOT NULL DEFAULT 0, wall_ms INTEGER NOT NULL DEFAULT 0, admit_outcome TEXT NOT NULL, wait_reason TEXT NOT NULL DEFAULT '', containment TEXT NOT NULL, scope_integrity TEXT NOT NULL DEFAULT '', exit_code INTEGER NOT NULL, oom_killed INTEGER NOT NULL DEFAULT 0, timed_out INTEGER NOT NULL DEFAULT 0, terminated_by TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE confine_session_tiers (owner TEXT PRIMARY KEY, tier TEXT NOT NULL)`,
	}
	for _, stmt := range legacyDDL {
		if _, err := legacyConn.Exec(stmt); err != nil {
			t.Fatalf("legacy DDL %s: %v", stmt, err)
		}
	}
	if _, err := legacyConn.Exec(`INSERT INTO projects VALUES('p1','demo','/tmp/c','','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyConn.Exec(`INSERT INTO rants(project_id,id,body,actor,received_at,seq) VALUES('p1','RANT-1','old rant','a','2026-01-01T00:00:00Z',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyConn.Exec(`INSERT INTO rant_counter VALUES('p1', 4, 4)`); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyConn.Exec(`INSERT INTO confine_peak_history(signature,peak_rss,oom,at,repo) VALUES('sig-legacy',104857600,0,'2026-01-01T00:00:00Z','0123456789abcdef')`); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyConn.Exec(`INSERT INTO confine_runs(scope_id,owner,repo,enqueued_at_ms,ended_at_ms,admit_outcome,containment,exit_code) VALUES('CONFINE-old-1','owner1','0123456789abcdef',100,200,'immediate','enforced',0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyConn.Exec(`INSERT INTO confine_session_tiers VALUES('owner1','high')`); err != nil {
		t.Fatal(err)
	}
	if err := legacyConn.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := OpenDB(dbPath, regPath)
	if err != nil {
		t.Fatalf("OpenDB upgrade: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	stats, err := db.ConfinePeakHistoryForRepo(ctx, "0123456789abcdef", "sig-legacy")
	if err != nil || stats.TotalCount != 1 || stats.PeakMax != 104857600 {
		t.Fatalf("migrated confine_peak_history = (%+v, %v)", stats, err)
	}
	tiers, err := db.ConfineSessionTiers(ctx)
	if err != nil || len(tiers) != 1 || tiers["owner1"] != "high" {
		t.Fatalf("migrated confine_session_tiers = (%+v, %v)", tiers, err)
	}
	confineConn, err := db.getConfineDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var runCount int
	if err := confineConn.QueryRow(`SELECT COUNT(*) FROM confine_runs WHERE scope_id='CONFINE-old-1'`).Scan(&runCount); err != nil || runCount != 1 {
		t.Fatalf("migrated confine_runs count=%d err=%v", runCount, err)
	}
	// Verify migrated project counter advances from 4 -> 5 without colliding at (1, 1).
	var nextNum, nextSeq int64
	if err := db.db.QueryRow(`SELECT next_number, next_seq FROM project_counters WHERE project_id='p1' AND kind='rant'`).Scan(&nextNum, &nextSeq); err != nil || nextNum != 4 || nextSeq != 4 {
		t.Fatalf("migrated project_counters = (%d, %d, %v), want (4, 4)", nextNum, nextSeq, err)
	}
}

func TestStoreGetIncomingRelationsDetectsStaleEdit(t *testing.T) {
	s := queryTestStore(t)
	ctx := context.Background()
	t1, err := s.CreateTicket(ctx, testCreateInput("blocker", "body"))
	if err != nil {
		t.Fatal(err)
	}
	t2, err := s.CreateTicket(ctx, testCreateInput("blocked", "body"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Link(ctx, t1.ID, domain.RelationBlocks, t2.ID); err != nil {
		t.Fatal(err)
	}
	// Mutate t1 on disk directly without re-indexing so SQLite has a stale incoming edge for t2.
	t1Path := s.ticketPath(t1.ID)
	raw, err := os.ReadFile(t1Path)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(raw), `[{"kind":"blocks","from":"AIRA-1","to":"AIRA-2"}]`, `[]`, 1)
	if edited == string(raw) {
		t.Fatalf("unexpected ticket frontmatter layout:\n%s", raw)
	}
	if err := os.WriteFile(t1Path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(t2.ID)
	if err != nil {
		t.Fatal(err)
	}
	hasStale := false
	for _, w := range got.Warnings {
		if w == "W_STALE_INDEX" {
			hasStale = true
		}
	}
	if !hasStale {
		t.Fatalf("Get(%s) warnings=%v, want W_STALE_INDEX after mutating referencing ticket", t2.ID, got.Warnings)
	}
	if len(got.Relations) != 0 {
		t.Fatalf("Get(%s) relations=%+v, want empty live relations after removing edge on disk", t2.ID, got.Relations)
	}
}

func TestPartialConfineMergeAndV1CounterRepair(t *testing.T) {
	base := t.TempDir()
	dbPath := filepath.Join(base, "state.db")
	regPath := filepath.Join(base, "registry.jsonl")

	// Simulate a DB partially touched at user_version=1 (e.g. b1d67d14):
	// confine.db already exists with one newer row + one matching row, while
	// state.db still holds legacy confine_peak_history rows and unseeded rants.
	confineConn, err := sql.Open("sqlite", ConfineDBPathFor(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range confineSchemaDDL() {
		if _, err := confineConn.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := confineConn.Exec(`INSERT INTO confine_peak_history(signature,peak_rss,oom,at,repo,wall_ms,command_key) VALUES('sig-new',209715200,0,'2026-02-01T00:00:00Z','0123456789abcdef',1000,'pytest')`); err != nil {
		t.Fatal(err)
	}
	if _, err := confineConn.Exec(`PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}
	_ = confineConn.Close()

	stateConn, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range stateSchemaDDL() {
		if _, err := stateConn.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := stateConn.Exec(`CREATE TABLE confine_peak_history (signature TEXT NOT NULL, peak_rss INTEGER, oom INTEGER NOT NULL, at TEXT NOT NULL, kind TEXT NOT NULL DEFAULT 'confine', budget INTEGER, budget_basis TEXT, wall_ms INTEGER, wait_ms INTEGER, started_at_ms INTEGER, repo TEXT, anon_peak INTEGER, cpu_us INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := stateConn.Exec(`INSERT INTO projects VALUES('p1','demo','/tmp/c','','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := stateConn.Exec(`INSERT INTO rants(project_id,id,body,actor,received_at,seq) VALUES('p1','RANT-7','unseeded','a','2026-01-01T00:00:00Z',7)`); err != nil {
		t.Fatal(err)
	}
	if _, err := stateConn.Exec(`INSERT INTO confine_peak_history(signature,peak_rss,oom,at,repo,wall_ms) VALUES('sig-new',209715200,0,'2026-02-01T00:00:00Z','0123456789abcdef',1000),('sig-new',209715200,0,'2026-02-01T00:00:00Z','0123456789abcdef',9000),('sig-old',104857600,0,'2026-01-01T00:00:00Z','0123456789abcdef',500)`); err != nil {
		t.Fatal(err)
	}
	if _, err := stateConn.Exec(`PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}
	_ = stateConn.Close()

	db, err := OpenDB(dbPath, regPath)
	if err != nil {
		t.Fatalf("OpenDB upgrade from v1: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	oldStats, err := db.ConfinePeakHistoryForRepo(ctx, "0123456789abcdef", "sig-old")
	if err != nil || oldStats.TotalCount != 1 || oldStats.PeakMax != 104857600 {
		t.Fatalf("sig-old lost during partial merge: stats=%+v err=%v", oldStats, err)
	}
	newStats, err := db.ConfinePeakHistoryForRepo(ctx, "0123456789abcdef", "sig-new")
	if err != nil || newStats.TotalCount != 3 || newStats.PeakMax != 209715200 {
		t.Fatalf("sig-new rows dropped during merge (want dst cmd=pytest + 2 legacy rows = 3): stats=%+v err=%v", newStats, err)
	}
	confineCheck, err := db.getConfineDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var dstCmdPytest, legacyCmdEmpty int
	if err := confineCheck.QueryRow(`SELECT COUNT(*) FROM confine_peak_history WHERE signature='sig-new' AND command_key='pytest'`).Scan(&dstCmdPytest); err != nil || dstCmdPytest != 1 {
		t.Fatalf("sig-new command_key=pytest count=%d err=%v, want 1", dstCmdPytest, err)
	}
	if err := confineCheck.QueryRow(`SELECT COUNT(*) FROM confine_peak_history WHERE signature='sig-new' AND command_key=''`).Scan(&legacyCmdEmpty); err != nil || legacyCmdEmpty != 2 {
		t.Fatalf("sig-new command_key='' count=%d err=%v, want 2", legacyCmdEmpty, err)
	}
	var nextNum, nextSeq int64
	if err := db.db.QueryRow(`SELECT next_number, next_seq FROM project_counters WHERE project_id='p1' AND kind='rant'`).Scan(&nextNum, &nextSeq); err != nil || nextNum != 8 || nextSeq != 8 {
		t.Fatalf("v1 counter repair = (%d, %d, %v), want (8, 8)", nextNum, nextSeq, err)
	}

	// Non-blocking FIFO check in readRegularTicket (direct FIFO + TOCTOU swap via scanReadHook).
	fifoPath := filepath.Join(base, "test.fifo")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readRegularTicket(fifoPath); err == nil {
		t.Fatal("readRegularTicket unexpectedly succeeded on FIFO")
	}
	swapPath := filepath.Join(base, "swap-ticket.yaml")
	if err := os.WriteFile(swapPath, []byte("id: AIRA-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	swapped := false
	scanReadHook = func() {
		if swapped {
			return
		}
		swapped = true
		_ = os.Remove(swapPath)
		_ = unix.Mkfifo(swapPath, 0o600)
	}
	defer func() { scanReadHook = nil }()
	if _, _, err := readRegularTicket(swapPath); err == nil {
		t.Fatal("readRegularTicket unexpectedly succeeded after swap to FIFO")
	}
}
