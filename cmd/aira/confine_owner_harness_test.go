package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aira/internal/core"
	"aira/internal/runner"
)

const (
	testHarnessUUIDX = "01890a5d-ac96-774b-bcce-b302099a8057"
	testHarnessUUIDY = "01890a5d-b111-7222-8333-0123456789ab"
)

// harnessSessionCases is one row per session variable: what the confine owner
// and the board identity must both read for that variable alone.
var harnessSessionCases = []struct{ variable, raw, want string }{
	{"CLAUDE_CODE_SESSION_ID", testClaudeSessionX, "cc-" + testClaudeSessionX},
	{"ANTIGRAVITY_CONVERSATION_ID", testHarnessUUIDX, "agy-" + testHarnessUUIDX},
	{"CODEX_THREAD_ID", testHarnessUUIDX, "codex-" + testHarnessUUIDX},
	{"CODEX_SESSION_ID", testHarnessUUIDY, "codex-" + testHarnessUUIDY},
	{"OPENCODE_SESSION_ID", "ses_01993a2b4c5dAbCdEfGhIjKlMn", "oc-ses_01993a2b4c5dAbCdEfGhIjKlMn"},
}

// clearOwnerEnv empties every variable either owner chain reads, and puts the
// test in a directory belonging to no aira project, so the baseline owner is the
// inferred @cwd one that every session in a like-named directory would share.
func clearOwnerEnv(t *testing.T) {
	t.Helper()
	t.Setenv("AIRA_AGENT", "")
	t.Setenv("AIRA_CONFINE_OWNER", "")
	for _, c := range harnessSessionCases {
		t.Setenv(c.variable, "")
	}
	dir := filepath.Join(t.TempDir(), "shared")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
}

func resolveOwnerForTest(t *testing.T, explicit string) string {
	t.Helper()
	owner, err := resolveConfineOwner(context.Background(), explicit)
	if err != nil {
		t.Fatalf("resolveConfineOwner(%q): %v", explicit, err)
	}
	return owner
}

// Each harness session variable alone gives that session its own attested owner,
// the same string the message board gives it.
//
// verifies: AIRA-410
func TestConfineOwnerPerHarnessSession(t *testing.T) {
	for _, c := range harnessSessionCases {
		t.Run(c.variable, func(t *testing.T) {
			clearOwnerEnv(t)
			t.Setenv(c.variable, " "+c.raw+"\n")
			owner := resolveOwnerForTest(t, "")
			if owner != c.want || !runner.ConfineOwnerIsAttested(owner) {
				t.Fatalf("owner=%q, want attested %q", owner, c.want)
			}
			if err := runner.ValidateConfineOwner(owner); err != nil {
				t.Fatalf("owner %q cannot be carried in a scope id: %v", owner, err)
			}
			board, err := core.ResolveBoardIdentity(core.BoardIdentityInput{MCP: true})
			if err != nil || board != owner {
				t.Fatalf("board identity=%q err=%v, want the confine owner %q", board, err, owner)
			}
		})
	}
}

// Two sessions of one non-Claude harness in one directory are two owners, so
// the guard refuses the other's job without --steal.
//
// verifies: AIRA-410
func TestConfineOwnerSeparatesSessionsInOneDirectory(t *testing.T) {
	clearOwnerEnv(t)
	t.Setenv("CODEX_THREAD_ID", testHarnessUUIDX)
	launched := resolveOwnerForTest(t, "")
	if err := runner.CheckConfineOwner("CONFINE-job-1-a", launched, resolveOwnerForTest(t, ""), false); err != nil {
		t.Fatalf("a codex session cannot act on its own job: %v", err)
	}
	t.Setenv("CODEX_THREAD_ID", testHarnessUUIDY)
	if err := runner.CheckConfineOwner("CONFINE-job-1-a", launched, resolveOwnerForTest(t, ""), false); err == nil {
		t.Fatalf("another codex session in the same directory opened the guard on %q", launched)
	}
}

// --owner and AIRA_CONFINE_OWNER win over every session variable, and a Claude
// session id wins over the others, so an existing cc- owner is byte for byte
// what it was even when a nested harness adds its own variable.
//
// verifies: AIRA-410
func TestConfineOwnerHarnessPrecedence(t *testing.T) {
	clearOwnerEnv(t)
	for _, c := range harnessSessionCases {
		t.Setenv(c.variable, c.raw)
	}
	if owner, want := resolveOwnerForTest(t, ""), "cc-"+testClaudeSessionX; owner != want {
		t.Fatalf("all variables set: owner=%q, want %q", owner, want)
	}
	if owner := resolveOwnerForTest(t, "flag-owner"); owner != "flag-owner" {
		t.Fatalf("--owner must win: %q", owner)
	}
	t.Setenv("AIRA_CONFINE_OWNER", "environment-owner")
	if owner := resolveOwnerForTest(t, ""); owner != "environment-owner" {
		t.Fatalf("AIRA_CONFINE_OWNER must win: %q", owner)
	}
}

// A value that gives no usable owner is ignored without error: nothing to
// sanitise into an identity, too long for a scope id (never truncated, which
// could make two sessions one owner), or a Claude value that is not a canonical
// session id (AIRA-313). The next variable, else the old chain, answers.
//
// verifies: AIRA-410
func TestConfineOwnerUnusableSessionValueFallsThrough(t *testing.T) {
	clearOwnerEnv(t)
	baseline := resolveOwnerForTest(t, "")
	if baseline != "@cwd-shared" {
		t.Fatalf("setup: baseline %q", baseline)
	}
	for _, c := range []struct{ variable, raw string }{
		{"CLAUDE_CODE_SESSION_ID", "not-a-uuid"},
		{"CODEX_THREAD_ID", "   "},
		{"CODEX_THREAD_ID", "///"},
		{"ANTIGRAVITY_CONVERSATION_ID", "-.-"},
		{"OPENCODE_SESSION_ID", strings.Repeat("a", 62)},
	} {
		t.Setenv(c.variable, c.raw)
		if owner := resolveOwnerForTest(t, ""); owner != baseline {
			t.Fatalf("%s=%q: owner=%q, want %q", c.variable, c.raw, owner, baseline)
		}
		t.Setenv(c.variable, "")
	}
	// 61 + "oc-" is the longest owner a scope id carries.
	t.Setenv("OPENCODE_SESSION_ID", strings.Repeat("a", 61))
	if owner := resolveOwnerForTest(t, ""); owner != "oc-"+strings.Repeat("a", 61) {
		t.Fatalf("64-byte owner: %q", owner)
	}
	t.Setenv("OPENCODE_SESSION_ID", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "not-a-uuid")
	t.Setenv("CODEX_THREAD_ID", "///")
	t.Setenv("CODEX_SESSION_ID", testHarnessUUIDX)
	if owner := resolveOwnerForTest(t, ""); owner != "codex-"+testHarnessUUIDX {
		t.Fatalf("an unusable value stopped the chain: %q", owner)
	}
}
