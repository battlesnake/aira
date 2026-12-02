package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestEveryProjectTableCascadesToProjects is the fail-closed schema guard for
// project ownership. Direct and composite child FKs are followed recursively:
// rant_* rows cascade through rants, and test_report_results through
// test_reports. The only deliberate exception is the durable eject tombstone.
func TestEveryProjectTableCascadesToProjects(t *testing.T) {
	base := t.TempDir()
	db, err := OpenDB(filepath.Join(base, "state.db"), filepath.Join(base, "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	tables := projectIDTables(t, db.db)
	exempt := map[string]bool{"ejections": true}
	for name := range exempt {
		if !schemaContainsString(tables, name) {
			t.Errorf("schema exemption %q is absent or lacks project_id", name)
		}
		if projectTableCascadesToProjects(t, db.db, name, map[string]bool{}) {
			t.Errorf("schema exemption %q unexpectedly cascades to projects", name)
		}
	}
	for _, table := range tables {
		if exempt[table] {
			continue
		}
		if !projectTableCascadesToProjects(t, db.db, table, map[string]bool{}) {
			t.Errorf("project-owned table %q has no ON DELETE CASCADE chain to projects", table)
		}
	}
}

func columnPresent(t *testing.T, db *sql.DB, table, column string) bool {
	t.Helper()
	cols, err := tableColumnNames(context.Background(), db, table)
	if err != nil {
		t.Fatalf("tableColumnNames(%s): %v", table, err)
	}
	return stringSliceContains(cols, column)
}

func projectIDTables(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var allTables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		allTables = append(allTables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, name := range allTables {
		if columnPresent(t, db, name, "project_id") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func projectTableCascadesToProjects(t *testing.T, db *sql.DB, table string, visiting map[string]bool) bool {
	t.Helper()
	if table == "projects" {
		return true
	}
	if visiting[table] {
		return false
	}
	visiting[table] = true
	defer delete(visiting, table)
	rows, err := db.Query(`PRAGMA foreign_key_list(` + quoteSQLiteIdentifier(table) + `)`)
	if err != nil {
		t.Fatal(err)
	}
	type edge struct{ parent, from, to, onDelete string }
	var edges []edge
	for rows.Next() {
		var id, seq int
		var parent, from, to, onUpdate, onDelete, match string
		if err := rows.Scan(&id, &seq, &parent, &from, &to, &onUpdate, &onDelete, &match); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		edges = append(edges, edge{parent: parent, from: from, to: to, onDelete: onDelete})
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	for _, edge := range edges {
		if edge.from == "project_id" && edge.to == "project_id" && strings.EqualFold(edge.onDelete, "CASCADE") && projectTableCascadesToProjects(t, db, edge.parent, visiting) {
			return true
		}
	}
	return false
}

func quoteSQLiteIdentifier(name string) string {
	return fmt.Sprintf(`"%s"`, strings.ReplaceAll(name, `"`, `""`))
}

func schemaContainsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
