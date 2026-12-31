package store

import (
	"context"
	"database/sql"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"aira/internal/runner"
)

// confineTierDB opens (and closes) the store's confine database on base, then
// returns a raw connection to it.
func confineTierDB(t *testing.T, base string) *sql.DB {
	t.Helper()
	readTiers(t, base)
	return rawConfineDB(t, base)
}

func rawConfineDB(t *testing.T, base string) *sql.DB {
	t.Helper()
	conn, err := sql.Open("sqlite", ConfineDBPathFor(filepath.Join(base, "state.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readTiers(t *testing.T, base string) map[string]string {
	t.Helper()
	db, err := OpenDB(filepath.Join(base, "state.db"), filepath.Join(base, "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	marks, err := db.ConfineSessionTiers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return marks
}

func execAll(t *testing.T, conn *sql.DB, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		if _, err := conn.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

// verifies: AIRA-434 — a schema 3 database (the two-name CHECK, as shipped)
// opens as the current one with the same marks, `highest` can then be stored,
// and the default and an unknown word still cannot. Mutations: no rebuild step
// (highest refused by the old CHECK); rows not copied; the CHECK hand-written.
func TestConfineSessionTiersV3IsRebuiltWithItsMarks(t *testing.T) {
	base := t.TempDir()
	conn := confineTierDB(t, base)
	execAll(t, conn,
		`DROP TABLE confine_session_tiers`,
		`CREATE TABLE confine_session_tiers (owner TEXT PRIMARY KEY, tier TEXT NOT NULL CHECK (tier IN ('high','low')))`,
		`INSERT INTO confine_session_tiers VALUES('up','high'),('down','low')`,
		`PRAGMA user_version = 3`)
	if _, err := conn.Exec(`INSERT INTO confine_session_tiers VALUES('x','highest')`); err == nil {
		t.Fatal("test premise: the schema 3 table accepts highest")
	}
	if got, want := readTiers(t, base), map[string]string{"up": "high", "down": "low"}; !maps.Equal(got, want) {
		t.Fatalf("marks after the rebuild %v, want %v", got, want)
	}
	var version int
	if err := conn.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != confineSchemaVersion {
		t.Fatalf("user_version %d err %v", version, err)
	}
	for _, name := range runner.MarkedSessionTierNames() {
		if _, err := conn.Exec(`INSERT INTO confine_session_tiers VALUES(?, ?)`, "s-"+name, name); err != nil {
			t.Fatalf("%s refused: %v", name, err)
		}
	}
	for _, name := range []string{runner.SessionTierMedium.String(), "urgent", "High", ""} {
		if _, err := conn.Exec(`INSERT INTO confine_session_tiers VALUES('bad', ?)`, name); err == nil {
			t.Fatalf("%q was stored", name)
		}
	}
	var ddl string
	if err := conn.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'confine_session_tiers'`).Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	if want := "('" + strings.Join(runner.MarkedSessionTierNames(), "','") + "')"; !strings.Contains(ddl, want) {
		t.Fatalf("CHECK in %q is not %s", ddl, want)
	}
	var leftover int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'confine_session_tiers_%'`).Scan(&leftover); err != nil || leftover != 0 {
		t.Fatalf("%d leftover tables, err %v", leftover, err)
	}
}

// verifies: AIRA-434 — an older binary sets the version back to 3 and leaves the
// table alone; the next open runs the step again and every mark survives, the
// new names included. Mutation: a step that empties or refuses the rows.
func TestConfineSessionTiersSurviveAnOlderBinary(t *testing.T) {
	base := t.TempDir()
	conn := confineTierDB(t, base)
	execAll(t, conn, `INSERT INTO confine_session_tiers VALUES('a','highest'),('b','lowest'),('c','low')`)
	for range 2 {
		execAll(t, conn, `PRAGMA user_version = 3`)
		if got, want := readTiers(t, base), map[string]string{"a": "highest", "b": "lowest", "c": "low"}; !maps.Equal(got, want) {
			t.Fatalf("marks %v, want %v", got, want)
		}
	}
}

// verifies: AIRA-434 — a new, empty database (version 0) has no table to rename
// and opens with an empty one. Mutation: the rename run unconditionally.
func TestConfineSessionTiersOnANewDatabase(t *testing.T) {
	base := t.TempDir()
	conn := rawConfineDB(t, base)
	var version int
	if err := conn.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 0 {
		t.Fatalf("test premise: version %d err %v", version, err)
	}
	if got := readTiers(t, base); len(got) != 0 {
		t.Fatalf("a new database holds marks %v", got)
	}
}
