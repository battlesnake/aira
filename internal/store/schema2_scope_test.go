package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// verifies: AIRA-395
func TestSchema2ScopeRegistersNoPrefixes(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	db, err := OpenDB(filepath.Join(base, "state", "state.db"), filepath.Join(base, "state", "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	makeScope := func(name string) ScopeOptions {
		root := filepath.Join(base, name)
		common := filepath.Join(base, name+"-common")
		gitDir := filepath.Join(common, "worktrees", name)
		for _, dir := range []string{root, common, gitDir} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		projectID, worktreeID, err := CanonicalScopeIdentity(common, gitDir)
		if err != nil {
			t.Fatal(err)
		}
		return ScopeOptions{
			Root:                root,
			CommonDir:           common,
			GitDir:              gitDir,
			ProjectID:           projectID,
			WorktreeID:          worktreeID,
			ProjectSlug:         "fastest",
			Prefixes:            nil,
			RequirementPrefixes: nil,
			IDPrefix:            "FEE",
			LeaseStateDir:       filepath.Join(base, "leases", name),
		}
	}

	assertZeroPrefixRows := func(label string, s *Store) {
		t.Helper()
		var ownershipCount, counterCount int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM prefix_ownership`).Scan(&ownershipCount); err != nil {
			t.Fatalf("%s: count prefix_ownership: %v", label, err)
		}
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM id_counters`).Scan(&counterCount); err != nil {
			t.Fatalf("%s: count id_counters: %v", label, err)
		}
		if ownershipCount != 0 || counterCount != 0 {
			t.Fatalf("%s: prefix_ownership=%d id_counters=%d, want 0 and 0", label, ownershipCount, counterCount)
		}
	}

	// Clone 1: exercise the exact adoption lifecycle (PreflightAdoption -> StageAdoption -> Rebuild -> Register).
	clone1, err := NewUnregisteredScope(db, makeScope("clone1"))
	if err != nil {
		t.Fatalf("NewUnregisteredScope(clone1): %v", err)
	}
	t.Cleanup(func() { _ = clone1.Close() })
	if err := clone1.PreflightAdoption(ctx); err != nil {
		t.Fatalf("PreflightAdoption(clone1): %v", err)
	}
	if err := clone1.StageAdoption(ctx); err != nil {
		t.Fatalf("StageAdoption(clone1): %v", err)
	}
	if err := clone1.Rebuild(ctx); err != nil {
		t.Fatalf("Rebuild(clone1): %v", err)
	}
	if err := clone1.Register(ctx); err != nil {
		t.Fatalf("Register(clone1): %v", err)
	}
	if got := clone1.IDPrefix(); got != "FEE" {
		t.Fatalf("clone1.IDPrefix() = %q, want FEE", got)
	}
	assertZeroPrefixRows("after clone1 adoption", clone1)

	// Clone 2: a second clone of the same schema-2 project registers cleanly with
	// no E_PREFIX_OWNERSHIP_CONFLICT and still writes zero prefix/counter rows.
	clone2, err := NewScope(db, makeScope("clone2"))
	if err != nil {
		t.Fatalf("NewScope(clone2) must not conflict: %v", err)
	}
	t.Cleanup(func() { _ = clone2.Close() })
	if got := clone2.IDPrefix(); got != "FEE" {
		t.Fatalf("clone2.IDPrefix() = %q, want FEE", got)
	}
	assertZeroPrefixRows("after clone2 registration", clone2)

	// An existing legacy prefix_ownership row (e.g., FEESPEND from a prior
	// schema-1 registration) stays harmless and does not block registering
	// another schema-2 clone with empty prefixes.
	legacyOpts := makeScope("legacy-schema1")
	legacyOpts.Prefixes = []string{"FEESPEND"}
	legacyOpts.IDPrefix = ""
	legacy, err := NewScope(db, legacyOpts)
	if err != nil {
		t.Fatalf("NewScope(legacy-schema1): %v", err)
	}
	t.Cleanup(func() { _ = legacy.Close() })

	var ownershipBefore, countersBefore int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM prefix_ownership`).Scan(&ownershipBefore); err != nil {
		t.Fatal(err)
	}
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM id_counters`).Scan(&countersBefore); err != nil {
		t.Fatal(err)
	}

	clone3, err := NewScope(db, makeScope("clone3"))
	if err != nil {
		t.Fatalf("NewScope(clone3) must not conflict with legacy FEESPEND row: %v", err)
	}
	t.Cleanup(func() { _ = clone3.Close() })

	var ownershipAfter, countersAfter int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM prefix_ownership`).Scan(&ownershipAfter); err != nil {
		t.Fatal(err)
	}
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM id_counters`).Scan(&countersAfter); err != nil {
		t.Fatal(err)
	}
	if ownershipAfter != ownershipBefore || countersAfter != countersBefore {
		t.Fatalf("clone3 changed prefix tables: ownership %d->%d, counters %d->%d",
			ownershipBefore, ownershipAfter, countersBefore, countersAfter)
	}
}
