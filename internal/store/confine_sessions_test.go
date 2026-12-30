package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"aira/internal/runner"
)

const (
	repoA = "aaaaaaaaaaaaaaaa"
	repoB = "bbbbbbbbbbbbbbbb"
)

func openConfineSessionsDB(t testing.TB, base string) *DB {
	t.Helper()
	db, err := OpenDB(filepath.Join(base, "state.db"), filepath.Join(base, "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func recordSessionRun(t testing.TB, db *DB, id, owner, repo, repoName, sessionName string, ended int64) {
	t.Helper()
	if err := db.RecordConfineRun(context.Background(), runner.ConfineRunReport{
		ScopeID: id, Owner: owner, Repo: repo, RepoName: repoName, SessionName: sessionName,
		EnqueuedAtMS: ended - 10, EndedAtMS: ended, AdmitOutcome: "immediate", Containment: "enforced",
	}); err != nil {
		t.Fatal(err)
	}
}

// verifies: AIRA-434 — a database as the previous schema left it (no name
// columns, rows in it): the open adds the columns, twice over without an error,
// and the old rows are read with their hash and no name; from version 3 as from 4.
// Mutations: the ALTER run without the column check; the columns only in the
// create list; the step taken from version 4 only.
func TestConfineRunNamesColumnStepOnAnExistingDatabase(t *testing.T) {
	base := t.TempDir()
	db := openConfineSessionsDB(t, base)
	recordSessionRun(t, db, "old", "cc-idle", repoA, "", "", 1000)
	conn := rawConfineDB(t, base)
	_ = db.Close()
	for _, from := range []struct {
		version int
		columns bool // an older binary set the version back
	}{{3, false}, {4, false}, {4, true}, {3, true}} {
		if !from.columns {
			execAll(t, conn, `DROP INDEX confine_runs_repo_name`, `DROP INDEX confine_runs_session_name`,
				`ALTER TABLE confine_runs DROP COLUMN repo_name`, `ALTER TABLE confine_runs DROP COLUMN session_name`)
		}
		execAll(t, conn, fmt.Sprintf(`PRAGMA user_version = %d`, from.version))
		db = openConfineSessionsDB(t, base)
		got, err := db.ConfineSessions(context.Background(), 500, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Owner != "cc-idle" || got[0].SessionName != "" || len(got[0].Repos) != 1 || got[0].Repos[0] != (runner.ConfineSessionRepo{Repo: repoA, LastEndedMS: 1000}) {
			t.Fatalf("%+v: %+v", from, got)
		}
		_ = db.Close()
	}
}

// verifies: AIRA-434 — which sessions, repositories and names are read: a
// session in the window with both its repositories, latest first; a marked one
// outside it by its latest run only; an unmarked old one and a mark with no run
// not at all, nor a run of an unknown owner. A name survives a later run that recorded none, and a repository's
// name comes from another session's run. Mutations: the latest run's name even
// when empty; the window dropped; names read per session only.
func TestConfineSessionsReader(t *testing.T) {
	db := openConfineSessionsDB(t, t.TempDir())
	recordSessionRun(t, db, "1", "cc-now", repoA, "aira", "old-name", 5000)
	recordSessionRun(t, db, "2", "cc-now", repoB, "", "new-name", 6000)
	recordSessionRun(t, db, "3", "cc-now", repoB, "", "", 7000)
	recordSessionRun(t, db, "4", "agy-marked", repoB, "clops", "", 900)
	recordSessionRun(t, db, "5", "agy-marked", repoA, "", "", 100)
	recordSessionRun(t, db, "6", "cc-old", repoA, "", "", 999)
	recordSessionRun(t, db, "7", "", repoA, "", "", 9000)
	recordSessionRun(t, db, "8", runner.ConfineUnknownOwner, repoA, "", "", 9000)
	got, err := db.ConfineSessions(context.Background(), 1000, []string{"agy-marked", "never-ran", "cc-now"})
	if err != nil {
		t.Fatal(err)
	}
	want := []runner.ConfineSession{
		{Owner: "cc-now", SessionName: "new-name", LastEndedMS: 7000, Repos: []runner.ConfineSessionRepo{
			{Repo: repoB, RepoName: "clops", LastEndedMS: 7000}, {Repo: repoA, RepoName: "aira", LastEndedMS: 5000}}},
		{Owner: "agy-marked", LastEndedMS: 900, Repos: []runner.ConfineSessionRepo{{Repo: repoB, RepoName: "clops", LastEndedMS: 900}}},
	}
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

// verifies: AIRA-434 — a name recorded before the window is still the latest one:
// for a marked session by its latest run, and for a session in the window whose
// runs there recorded none. Mutations: the latest run's name even when empty;
// names looked up inside the window only.
func TestConfineSessionsKeepANameOlderThanTheWindow(t *testing.T) {
	db := openConfineSessionsDB(t, t.TempDir())
	recordSessionRun(t, db, "1", "agy-marked", repoA, "aira", "sweeper", 100)
	recordSessionRun(t, db, "2", "agy-marked", repoA, "", "", 900)
	recordSessionRun(t, db, "3", "cc-now", repoB, "clops", "older", 200)
	recordSessionRun(t, db, "4", "cc-now", repoB, "clops-moved", "newer", 300)
	recordSessionRun(t, db, "5", "cc-now", repoB, "", "", 6000)
	got, err := db.ConfineSessions(context.Background(), 5000, []string{"agy-marked"})
	if err != nil {
		t.Fatal(err)
	}
	want := []runner.ConfineSession{
		{Owner: "cc-now", SessionName: "newer", LastEndedMS: 6000, Repos: []runner.ConfineSessionRepo{{Repo: repoB, RepoName: "clops-moved", LastEndedMS: 6000}}},
		{Owner: "agy-marked", SessionName: "sweeper", LastEndedMS: 900, Repos: []runner.ConfineSessionRepo{{Repo: repoA, RepoName: "aira", LastEndedMS: 900}}},
	}
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

// BenchmarkConfineSessions is the Tiers screen's read at the retention limit:
// 100,000 runs over 11 days, 256 owners, 64 of them marked and out of the window;
// with every name recorded, and with none.
func BenchmarkConfineSessions(b *testing.B) {
	b.Run("named", func(b *testing.B) { benchmarkConfineSessions(b, "repo", "name") })
	b.Run("unnamed", func(b *testing.B) { benchmarkConfineSessions(b, nil, nil) })
}

func benchmarkConfineSessions(b *testing.B, repoName, sessionName any) {
	db := openConfineSessionsDB(b, b.TempDir())
	conn, err := db.getConfineDB(context.Background())
	if err != nil {
		b.Fatal(err)
	}
	tx, err := conn.Begin()
	if err != nil {
		b.Fatal(err)
	}
	const day = int64(24 * time.Hour / time.Millisecond)
	const runs, span = 100_000, 11 * day
	preview := fmt.Sprintf("%0240d", 0)
	var marked []string
	for i := range 64 {
		marked = append(marked, fmt.Sprintf("cc-%03d", i))
	}
	for i := range int64(runs) {
		owner := i % 256
		ended := span - i*span/runs
		if owner < 64 && ended > span-day {
			owner += 64
		}
		if _, err := tx.Exec(`INSERT INTO confine_runs(scope_id, owner, repo, argv_preview, enqueued_at_ms, ended_at_ms, admit_outcome, containment, exit_code, repo_name, session_name)
			VALUES(?,?,?,?,?,?,'immediate','enforced',0,?,?)`,
			fmt.Sprintf("s-%d", i), fmt.Sprintf("cc-%03d", owner), fmt.Sprintf("%016x", owner%40), preview, ended, ended, repoName, sessionName); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		got, err := db.ConfineSessions(context.Background(), span-day, marked)
		if err != nil || len(got) != 256 {
			b.Fatalf("%d sessions, err %v", len(got), err)
		}
	}
}
