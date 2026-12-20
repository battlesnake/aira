package install

import (
	"strings"
	"testing"
)

// AIRA-405. A push whose every ref line deletes a remote branch or tag sends no
// objects, so the pre-push hook runs no target at all. Skipping a gate is a
// false-pass hazard, so only a deletion exactly as git writes it skips: every
// other line below (a deletion pushed with an update, an empty push, a
// malformed line, another ref namespace, a zero remote id) keeps the behaviour
// it had before, the full `make ci`. Each "delete-skip" case asserts the make
// and aira shims never ran.
//
// Mutations each case below is built to kill (each run against the hook): accept
// any input (every "ci" case); accept once the FIRST line is a deletion
// (delete-plus-update, delete-then-update-unterminated, delete-then-garbage);
// drop the `(delete)`, extra-field, namespace, 40-or-64 length, zero-local,
// equal-length, hex or non-zero-remote check (the case named for it); remove
// the call (every "delete-skip" case).
//
// verifies: AIRA-405

func TestPrePushDeleteOnlySkipsEveryTarget(t *testing.T) {
	t.Parallel()
	zeros40 := strings.Repeat("0", 40)
	zeros64 := strings.Repeat("0", 64)
	// deleteLine is the line git writes for deleting remote ref, whose
	// remote id is the fixture's base commit.
	deleteLine := func(fx pushFixture, ref string) string {
		return "(delete) " + zeros40 + " " + ref + " " + fx.base
	}
	cases := []struct {
		name string
		want string
		run  func(t *testing.T, fx pushFixture) (string, error)
	}{
		{"branch-delete", "delete-skip", func(t *testing.T, fx pushFixture) (string, error) {
			fx.git(t, fx.worktree, "push", "-q", "--no-verify", "origin", "HEAD:refs/heads/doomed")
			return fx.push(t, "origin", "--delete", "doomed")
		}},
		{"lightweight-tag-delete", "delete-skip", func(t *testing.T, fx pushFixture) (string, error) {
			fx.git(t, fx.worktree, "tag", "v-doomed")
			fx.git(t, fx.worktree, "push", "-q", "--no-verify", "origin", "v-doomed")
			return fx.push(t, "origin", ":refs/tags/v-doomed")
		}},
		{"annotated-tag-delete", "delete-skip", func(t *testing.T, fx pushFixture) (string, error) {
			fx.git(t, fx.worktree, "tag", "-a", "v-doomed", "-m", "annotated")
			fx.git(t, fx.worktree, "push", "-q", "--no-verify", "origin", "v-doomed")
			return fx.push(t, "origin", "--delete", "refs/tags/v-doomed")
		}},
		{"branch-and-tag-delete", "delete-skip", func(t *testing.T, fx pushFixture) (string, error) {
			fx.git(t, fx.worktree, "tag", "v-doomed")
			fx.git(t, fx.worktree, "push", "-q", "--no-verify", "origin", "HEAD:refs/heads/doomed", "v-doomed")
			return fx.push(t, "origin", "--delete", "doomed", "refs/tags/v-doomed")
		}},
		{"delete-plus-update", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			fx.git(t, fx.worktree, "push", "-q", "--no-verify", "origin", "HEAD:refs/heads/doomed")
			fx.write(t, "src/b.txt", "b\n")
			fx.commitAll(t, "code")
			return fx.push(t, "origin", "linked-branch", ":refs/heads/doomed")
		}},
		{"delete-plus-docs-update", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			// The docs-only update alone narrows to test-docs; the deletion
			// beside it keeps the whole push on the full make ci.
			fx.git(t, fx.worktree, "push", "-q", "--no-verify", "origin", "HEAD:refs/heads/doomed")
			fx.write(t, "docs/a.md", "a\n")
			fx.commitAll(t, "docs")
			return fx.push(t, "origin", "linked-branch", ":refs/heads/doomed")
		}},
		// Input shapes fed to the real hook directly.
		{"stdin-delete-control", "delete-skip", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, deleteLine(fx, "refs/heads/doomed")+"\n")
		}},
		{"stdin-sha256-delete", "delete-skip", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, "(delete) "+zeros64+" refs/heads/doomed "+strings.Repeat("ab", 32)+"\n")
		}},
		{"stdin-two-deletes-unterminated", "delete-skip", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, deleteLine(fx, "refs/heads/a")+"\n"+deleteLine(fx, "refs/tags/b"))
		}},
		{"stdin-empty", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, "")
		}},
		{"stdin-blank-line", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, "\n")
		}},
		{"stdin-delete-then-update-unterminated", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			// linked-branch is checked out, so the AIRA-355 check passes it.
			return fx.runHookDirectly(t, deleteLine(fx, "refs/heads/doomed")+"\n"+refLine(t, fx, "linked-branch"))
		}},
		{"stdin-delete-then-garbage", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, deleteLine(fx, "refs/heads/doomed")+"\ngarbage\n")
		}},
		{"stdin-three-fields", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, "(delete) "+zeros40+" refs/heads/doomed\n")
		}},
		{"stdin-extra-field", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, deleteLine(fx, "refs/heads/doomed")+" extra\n")
		}},
		{"stdin-local-ref-not-delete", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, "refs/heads/doomed "+zeros40+" refs/heads/doomed "+fx.base+"\n")
		}},
		{"stdin-zero-remote-sha", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, "(delete) "+zeros40+" refs/heads/doomed "+zeros40+"\n")
		}},
		{"stdin-notes-namespace", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, deleteLine(fx, "refs/notes/commits")+"\n")
		}},
		{"stdin-empty-branch-name", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, deleteLine(fx, "refs/heads/")+"\n")
		}},
		{"stdin-nonzero-local-sha", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, "(delete) "+fx.base+" refs/heads/doomed "+fx.base+"\n")
		}},
		{"stdin-39-char-ids", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			// Both ids are 39 characters, so only the 40-or-64 check refuses.
			return fx.runHookDirectly(t, "(delete) "+zeros40[1:]+" refs/heads/doomed "+fx.base[1:]+"\n")
		}},
		{"stdin-remote-sha-length-mismatch", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, "(delete) "+zeros64+" refs/heads/doomed "+fx.base+"\n")
		}},
		{"stdin-remote-sha-not-hex", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, "(delete) "+zeros40+" refs/heads/doomed "+strings.ToUpper(strings.Repeat("ab", 20))+"\n")
		}},
		{"stdin-crlf", "ci", func(t *testing.T, fx pushFixture) (string, error) {
			return fx.runHookDirectly(t, deleteLine(fx, "refs/heads/doomed")+"\r\n")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := newPushFixture(t)
			output, err := tc.run(t, fx)
			fx.expectScope(t, output, err, tc.want)
		})
	}
}
