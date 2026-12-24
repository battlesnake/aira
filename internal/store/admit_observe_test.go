package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// verifies: AIRA-413 — the prune the daemon already runs drops admission records
// older than 30 days and keeps the rest.
func TestPruneAdmissionRecords(t *testing.T) {
	db := openConfineHistoryTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	for _, age := range []time.Duration{0, confineObserveRetentionAge, confineObserveRetentionAge + time.Millisecond} {
		at := now.Add(-age)
		if err := db.RecordAdmitObservations(ctx, []AdmitObservation{{DecidedAt: at, MeasuredAt: at, Decision: "granted", SliceVerdict: "unevaluated", FreeVerdict: "fits"}}); err != nil {
			t.Fatal(err)
		}
		if err := db.RecordMemorySample(ctx, MemorySample{At: at}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.PruneConfineTables(ctx, now); err != nil {
		t.Fatal(err)
	}
	for table, column := range map[string]string{"confine_admit_observations": "decided_at_ms", "confine_memory_samples": "at_ms"} {
		var rows int
		var oldest int64
		if err := db.confineDB.QueryRow(`SELECT COUNT(*), MIN(`+column+`) FROM `+table).Scan(&rows, &oldest); err != nil {
			t.Fatal(err)
		}
		if rows != 2 || oldest != now.Add(-confineObserveRetentionAge).UnixMilli() {
			t.Errorf("%s after prune: %d rows, oldest %d; want the two inside 30 days", table, rows, oldest)
		}
	}
}

// verifies: AIRA-413 — a confine.db written by the previous release (schema 1)
// gains the two tables on open and keeps its rows.
func TestConfineSchemaOneGainsAdmissionRecords(t *testing.T) {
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
	for _, statement := range []string{
		`DROP TABLE confine_admit_observations`, `DROP TABLE confine_memory_samples`,
		`INSERT INTO confine_session_tiers VALUES ('cc-a','high')`, `PRAGMA user_version = 1`,
	} {
		if _, err := conn.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	if err := db.RecordMemorySample(ctx, MemorySample{At: time.Now()}); err != nil {
		t.Fatalf("sample after upgrade: %v", err)
	}
	if err := db.RecordAdmitObservations(ctx, []AdmitObservation{{Decision: "queued", SliceVerdict: "fits", FreeVerdict: "refuses"}}); err != nil {
		t.Fatalf("observation after upgrade: %v", err)
	}
	var tiers int
	if err := db.confineDB.QueryRow(`SELECT COUNT(*) FROM confine_session_tiers`).Scan(&tiers); err != nil || tiers != 1 {
		t.Fatalf("existing rows after upgrade: %d (%v)", tiers, err)
	}
}
