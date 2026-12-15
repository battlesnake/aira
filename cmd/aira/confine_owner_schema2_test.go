package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aira/internal/app"
	"aira/internal/runner"
)

// verifies: AIRA-393

func TestResolveOwnerInFallsBackOnAnUnusableConfig(t *testing.T) {
	t.Setenv("AIRA_CONFINE_OWNER", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	unusableConfigs := map[string]string{
		"old-schema-0":          `{"schema":0,"project":{"slug":"demo","prefixes":["DEMO"]}}`,
		"future-schema-99":      `{"schema":99,"project":{"slug":"demo"},"store":{"format":"entry-v99"}}`,
		"schema2-missing-store": `{"schema":2,"project":{"slug":"demo"}}`,
		"schema2-bad-store-dir": `{"schema":2,"project":{"slug":"demo"},"store":{"format":"entry-v1","dir":".aira","classes":[{"name":"backlog","prefixes":["BL"],"statuses":["queued"]}]}}`,
		"schema2-unknown-field": `{"schema":2,"project":{"slug":"demo"},"store":{"format":"entry-v1","dir":"docs/ledger","bogus":true,"classes":[{"name":"backlog","prefixes":["BL"],"statuses":["queued"]}]}}`,
		"schema1-with-store":    `{"schema":1,"project":{"slug":"demo","prefixes":["DEMO"]},"store":{"format":"entry-v1","dir":"docs/ledger","classes":[]}}`,
		"malformed-json":        `{"schema": 2, broken`,
	}

	for name, cfg := range unusableConfigs {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			gitInit(t, root)
			if err := os.MkdirAll(filepath.Join(root, ".aira"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, ".aira", "config"), []byte(cfg+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			// Confirm the config really is unusable to app.Discover.
			if _, err := app.Discover(context.Background(), root); err == nil {
				t.Fatalf("app.Discover(%s) unexpectedly succeeded", name)
			}

			// Explicit directory form falls back to inferred owner without error.
			got, err := resolveOwnerIn(context.Background(), "", root)
			if err != nil {
				t.Fatalf("resolveOwnerIn(%s) error = %v", name, err)
			}
			want := runner.InferConfineOwner(root)
			if got != want || !strings.HasPrefix(got, runner.ConfineInferredOwnerPrefix) {
				t.Fatalf("resolveOwnerIn(%s) = %q, want inferred %q", name, got, want)
			}
			if runner.ConfineOwnerIsAttested(got) {
				t.Fatalf("fallback owner %q must not be attested", got)
			}

			// CWD form (dir == "") also falls back to inferred owner.
			t.Chdir(root)
			cwd, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			gotCWD, err := resolveOwnerIn(context.Background(), "", "")
			if err != nil {
				t.Fatalf("resolveOwnerIn(%s, cwd) error = %v", name, err)
			}
			wantCWD := runner.InferConfineOwner(cwd)
			if gotCWD != wantCWD {
				t.Fatalf("resolveOwnerIn(%s, cwd) = %q, want %q", name, gotCWD, wantCWD)
			}
		})
	}

	t.Run("valid-schema2-resolves-attested-worktree-id", func(t *testing.T) {
		root := t.TempDir()
		gitInit(t, root)
		if err := os.MkdirAll(filepath.Join(root, ".aira"), 0o755); err != nil {
			t.Fatal(err)
		}
		valid := `{"schema":2,"project":{"slug":"demo"},"store":{"format":"entry-v1","dir":"docs/ledger","classes":[{"name":"backlog","prefixes":["BL"],"statuses":["queued"]}]}}`
		if err := os.WriteFile(filepath.Join(root, ".aira", "config"), []byte(valid+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		proj, err := app.Discover(context.Background(), root)
		if err != nil {
			t.Fatalf("app.Discover(valid schema 2): %v", err)
		}
		got, err := resolveOwnerIn(context.Background(), "", root)
		if err != nil {
			t.Fatalf("resolveOwnerIn(valid schema 2): %v", err)
		}
		if got != proj.WorktreeID || !runner.ConfineOwnerIsAttested(got) {
			t.Fatalf("resolveOwnerIn(valid schema 2) = %q, want attested %q", got, proj.WorktreeID)
		}
	})
}
