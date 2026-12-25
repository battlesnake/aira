package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// verifies: AIRA-418 — counts accumulate per (day, verb, face, harness), days are
// UTC, and the window is the last N days including today.
func TestVerbUseCountsPerDayVerbFaceAndHarness(t *testing.T) {
	db := openConfineHistoryTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 1, 0, 0, 0, time.FixedZone("EET", 2*3600)) // still 24 Dec in UTC

	empty, err := db.VerbUse(ctx, now, 14)
	if err != nil || empty.CountingSince != "" || len(empty.Rows) != 0 {
		t.Fatalf("empty report = %+v err=%v, want no rows and no counting_since", empty, err)
	}

	record := func(at time.Time, verb, face, harness string) {
		t.Helper()
		if err := db.RecordVerbUse(ctx, at, verb, face, harness); err != nil {
			t.Fatal(err)
		}
	}
	record(now, "list", "cli", "codex")
	record(now, "list", "cli", "codex")
	record(now, "list", "mcp", "codex")
	record(now, "list", "cli", "unknown")
	record(now.AddDate(0, 0, -13), "ready", "cli", "claude")
	record(now.AddDate(0, 0, -14), "ready", "cli", "claude")

	got, err := db.VerbUse(ctx, now, 14)
	if err != nil {
		t.Fatal(err)
	}
	want := VerbUseReport{CountingSince: "2026-12-10", Days: 14, Rows: []VerbUseRow{
		{"2026-12-24", "list", "cli", "codex", 2},
		{"2026-12-24", "list", "cli", "unknown", 1},
		{"2026-12-24", "list", "mcp", "codex", 1},
		{"2026-12-11", "ready", "cli", "claude", 1},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("report =\n%+v\nwant\n%+v", got, want)
	}
}

// verifies: AIRA-418 — a confine.db written by the previous release (schema 2)
// gains the table on open.
func TestConfineSchemaTwoGainsVerbUse(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	open := func() *DB {
		db, err := OpenDB(filepath.Join(dir, "state.db"), filepath.Join(dir, "registry.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	conn, err := db.getConfineDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{`DROP TABLE verb_use`, `PRAGMA user_version = 2`} {
		if _, err := conn.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	if err := db.RecordVerbUse(ctx, time.Now(), "list", "cli", "unknown"); err != nil {
		t.Fatal(err)
	}
}
