package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/entry"
)

// covers: AIRA-400, AIRA-401
// verifies: AIRA-400, AIRA-401

// entryNeverDispatcher fails the test immediately if any entry verb ever falls
// through to the daemon/store dispatcher.
type entryNeverDispatcher struct{ t *testing.T }

func (d entryNeverDispatcher) Dispatch(_ context.Context, _ daemon.WorktreeScope, request core.Request) core.Response {
	d.t.Helper()
	d.t.Fatalf("entry verb unexpectedly reached Dispatcher: %#v", request)
	return core.Response{}
}

// entryVerbDispatchCase describes a single schema-2 entry verb invocation for
// TestEntryVerbsNeverDispatch. W6 extends entryVerbDispatchCases with the write
// verbs (create, set, mv, note).
type entryVerbDispatchCase struct {
	name     string
	verb     string // canonical verb name in entry.HelpRows()
	argv     func(t *testing.T, repo string) []string
	wantExit int
}

func entryVerbDispatchCases() []entryVerbDispatchCase {
	return []entryVerbDispatchCase{
		{
			name:     "show",
			verb:     "show",
			argv:     func(_ *testing.T, _ string) []string { return []string{"show", "BL-683"} },
			wantExit: 0,
		},
		{
			name:     "get_alias",
			verb:     "show",
			argv:     func(_ *testing.T, _ string) []string { return []string{"get", "BL-683"} },
			wantExit: 0,
		},
		{
			name:     "list",
			verb:     "list",
			argv:     func(_ *testing.T, _ string) []string { return []string{"list", "--all"} },
			wantExit: 0,
		},
		{
			name:     "ls_alias",
			verb:     "list",
			argv:     func(_ *testing.T, _ string) []string { return []string{"ls", "prefix:BL", "--all"} },
			wantExit: 0,
		},
		{
			name:     "check_store",
			verb:     "check",
			argv:     func(_ *testing.T, _ string) []string { return []string{"check", "--store"} },
			wantExit: 0,
		},
		{
			name:     "refs",
			verb:     "refs",
			argv:     func(_ *testing.T, _ string) []string { return []string{"refs", "BL-683"} },
			wantExit: 0,
		},
		{
			name: "create",
			verb: "create",
			argv: func(t *testing.T, _ string) []string {
				bodyPath := filepath.Join(t.TempDir(), "create-body.md")
				if err := os.WriteFile(bodyPath, []byte("**Created without dispatch.**\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return []string{"create", "BL", "sev=P2", "--body-file", bodyPath}
			},
			wantExit: 0,
		},
		{
			name: "new_alias",
			verb: "create",
			argv: func(t *testing.T, _ string) []string {
				bodyPath := filepath.Join(t.TempDir(), "new-body.md")
				if err := os.WriteFile(bodyPath, []byte("**Created via alias without dispatch.**\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return []string{"new", "BL", "--body-file", bodyPath}
			},
			wantExit: 0,
		},
		{
			name:     "set",
			verb:     "set",
			argv:     func(_ *testing.T, _ string) []string { return []string{"set", "BL-683", "status=done"} },
			wantExit: 0,
		},
		{
			name:     "mv",
			verb:     "mv",
			argv:     func(_ *testing.T, _ string) []string { return []string{"mv", "BL-683", "blocked"} },
			wantExit: 0,
		},
		{
			name: "note",
			verb: "note",
			argv: func(t *testing.T, _ string) []string {
				notePath := filepath.Join(t.TempDir(), "note-body.md")
				if err := os.WriteFile(notePath, []byte("Noted without dispatch.\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return []string{"note", "BL-683", "--body-file", notePath}
			},
			wantExit: 0,
		},
	}
}

func assertNoStateArtifacts(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir %q: %v", dir, err)
		}
		if len(entries) != 0 {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("unexpected files created in %q: %v", dir, names)
		}
		for _, artifact := range []string{
			filepath.Join(dir, "aira", "state.db"),
			filepath.Join(dir, "aira", "daemon.lock"),
			filepath.Join(dir, "state.db"),
			filepath.Join(dir, "daemon.lock"),
		} {
			if _, err := os.Stat(artifact); !os.IsNotExist(err) {
				t.Fatalf("state/daemon artifact unexpectedly exists: %q (err=%v)", artifact, err)
			}
		}
	}
}

func runEntryDispatchCases(t *testing.T, repo string, cases []entryVerbDispatchCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			argv := append([]string{"--scope-dir", repo}, tc.argv(t, repo)...)
			exit := RunWithDispatcher(argv, &stdout, &stderr, entryNeverDispatcher{t})
			if exit != tc.wantExit {
				t.Fatalf("%v exit=%d, want %d\nstdout=%s\nstderr=%s", argv, exit, tc.wantExit, stdout.String(), stderr.String())
			}
			var env struct {
				OK   bool   `json:"ok"`
				Code string `json:"code"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
				t.Fatalf("%v invalid JSON envelope: %v\nstdout=%s", argv, err, stdout.String())
			}
			if tc.wantExit == 0 && !env.OK {
				t.Fatalf("%v envelope ok=false (code=%q)\nstdout=%s", argv, env.Code, stdout.String())
			}
		})
	}
}

// TestEntryVerbsNeverDispatch verifies that every verb in the schema-2 entry
// table runs purely client-side through RunWithDispatcher without ever touching
// the injected Dispatcher, opening state.db, creating daemon.lock, writing to a
// read-only XDG_STATE_HOME, or requiring HOME / XDG_STATE_HOME to be set.
//
// verifies: AIRA-400
func TestEntryVerbsNeverDispatch(t *testing.T) {
	cases := entryVerbDispatchCases()

	// Pin completeness: every verb registered in entry.HelpRows() must be
	// covered by at least one case in entryVerbDispatchCases().
	covered := make(map[string]bool, len(cases))
	for _, tc := range cases {
		covered[tc.verb] = true
	}
	for _, row := range entry.HelpRows() {
		verb := row["verb"]
		if !covered[verb] {
			t.Errorf("entry help verb %q is missing from TestEntryVerbsNeverDispatch table", verb)
		}
	}

	t.Run("readonly_empty_xdg_state_home", func(t *testing.T) {
		repo := initSchema2ConformanceRepo(t)
		base := t.TempDir()
		roState := filepath.Join(base, "xdg-state")
		roRuntime := filepath.Join(base, "xdg-runtime")
		for _, dir := range []string{roState, roRuntime} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		}
		t.Setenv("XDG_STATE_HOME", roState)
		t.Setenv("XDG_RUNTIME_DIR", roRuntime)

		runEntryDispatchCases(t, repo, cases)
		assertNoStateArtifacts(t, roState, roRuntime)
	})

	t.Run("unset_home_and_xdg_state_home", func(t *testing.T) {
		repo := initSchema2ConformanceRepo(t)
		// Register restoration with t.Setenv before unsetting.
		t.Setenv("HOME", "")
		t.Setenv("XDG_STATE_HOME", "")
		t.Setenv("XDG_RUNTIME_DIR", "")
		for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR"} {
			if err := os.Unsetenv(key); err != nil {
				t.Fatalf("unset %s: %v", key, err)
			}
		}

		runEntryDispatchCases(t, repo, cases)
	})
}
