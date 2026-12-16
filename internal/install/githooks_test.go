package install

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The repository's own git hooks (`.githooks/pre-commit`, `.githooks/pre-push`)
// are shared by every worktree through a single absolute `core.hooksPath`, so
// they cannot be verified by reading them: the only question that matters is
// which tree they resolve when a *linked* worktree is the one committing.
// AIRA-76 is exactly that bug — `ROOT_DIR` came from the hook script's own
// location, which always names the primary checkout.
//
// These tests build a throwaway repository with a primary checkout and a linked
// worktree, install the real hook files at a shared absolute hooksPath (the same
// shape as this repository's own configuration), and run a real `git commit` /
// `git push` from the linked worktree with recording shims for `make` and
// `aira` on PATH. They fail against the pre-AIRA-76 hooks, which record the
// primary checkout.
//
// verifies: AIRA-76
// verifies: AIRA-46

// hookSourceDir returns this repository's own .githooks directory.
func hookSourceDir(t *testing.T) string {
	t.Helper()
	abs := filepath.Join(repositoryRoot(t), ".githooks")
	if _, err := os.Stat(filepath.Join(abs, "pre-commit")); err != nil {
		t.Fatalf("locate .githooks/pre-commit: %v", err)
	}
	return abs
}

// gitEnv is a sanitized environment for fixture git calls. Stripping GIT_* is
// the AIRA-46 discipline: this test itself may run from inside a git hook.
func gitEnv(t *testing.T, home, extraPath string) []string {
	t.Helper()
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch {
		case strings.HasPrefix(name, "GIT_"):
			continue
		case name == "HOME" || name == "PATH":
			continue
		case name == "AIRA_CONFINE_PRIORITY":
			// AIRA-348: the hook reads it; a value in the test's own
			// environment would decide what the hooks under test ask for.
			continue
		case name == "MAKEFLAGS" || name == "MFLAGS" || name == "MAKELEVEL" || name == "GNUMAKEFLAGS" || name == "GO":
			// AIRA-355: under the gate these tests run inside `make ci`, and
			// a real make a test starts would inherit the gate's flags (and
			// .githooks/ci-pass reads them), so a test would behave
			// differently under `make ci` than under a bare `go test`.
			continue
		}
		env = append(env, kv)
	}
	path := extraPath
	if existing := os.Getenv("PATH"); existing != "" {
		path = path + string(os.PathListSeparator) + existing
	}
	return append(env,
		"HOME="+home,
		"PATH="+path,
		"GIT_CONFIG_GLOBAL="+filepath.Join(home, "gitconfig-absent"),
		"GIT_CONFIG_SYSTEM="+filepath.Join(home, "gitconfig-absent"),
		"GIT_AUTHOR_NAME=AIRA Hook Test",
		"GIT_AUTHOR_EMAIL=hooks@aira.test",
		"GIT_COMMITTER_NAME=AIRA Hook Test",
		"GIT_COMMITTER_EMAIL=hooks@aira.test",
	)
}

type hookFixture struct {
	primary  string
	worktree string
	log      string
	env      []string
}

// writeShim writes an executable shell shim that appends its argv, cwd and a
// GIT_* census to the log, then (for `aira`) execs whatever follows `--`.
func writeShim(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write shim %s: %v", path, err)
	}
}

func newHookFixture(t *testing.T) hookFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash unavailable: %v", err)
	}

	base := t.TempDir()
	home := filepath.Join(base, "home")
	binDir := filepath.Join(base, "bin")
	primary := filepath.Join(base, "primary")
	worktree := filepath.Join(base, "linked")
	logPath := filepath.Join(base, "invocations.log")
	for _, dir := range []string{home, binDir, primary} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	// `make` records the -C directory it was told to build and the GIT_*
	// variables still visible to it, then succeeds (or exits with
	// AIRA_TEST_MAKE_SHIM_EXIT, for a test of a failing step).
	writeShim(t, filepath.Join(binDir, "make"), `#!/usr/bin/env bash
{
  echo "make argv: $*"
  echo "make cwd: $PWD"
  for v in ${!GIT_@}; do echo "make leaked-git-env: $v"; done
} >> "`+logPath+`"
exit "${AIRA_TEST_MAKE_SHIM_EXIT:-0}"
`)
	// `aira` records that it was asked to confine, then runs the real command
	// so the hook's end-to-end shape (confine wrapping make) is exercised.
	writeShim(t, filepath.Join(binDir, "aira"), airaShim(logPath))

	env := gitEnv(t, home, binDir)
	fx := hookFixture{primary: primary, worktree: worktree, log: logPath, env: env}

	fx.git(t, primary, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(primary, "seed.txt"), []byte("seed\n"), 0o644); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	fx.git(t, primary, "add", "seed.txt")
	fx.git(t, primary, "commit", "-q", "--no-verify", "-m", "seed")

	// Install the REAL hooks at a single absolute hooksPath under the primary
	// checkout — the configuration this repository actually uses, and the one
	// that made AIRA-76 possible.
	hooksDir := filepath.Join(primary, ".githooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	// Copy whatever the hooks directory actually holds, so the fixture asserts
	// behaviour rather than a particular file layout.
	src := hookSourceDir(t)
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatalf("read .githooks: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		data, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatalf("read hook %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(hooksDir, name), data, 0o755); err != nil {
			t.Fatalf("write hook %s: %v", name, err)
		}
	}
	fx.git(t, primary, "config", "core.hooksPath", hooksDir)

	fx.git(t, primary, "worktree", "add", "-q", worktree, "-b", "linked-branch")
	return fx
}

// airaShim is the recording `aira`: it logs its argv and the
// AIRA_CONFINE_PRIORITY it was handed (AIRA-348), and, for `confine`, runs
// whatever follows `--` (skipping any confine options before it).
func airaShim(logPath string) string {
	return `#!/usr/bin/env bash
echo "aira argv: $*" >> "` + logPath + `"
echo "aira priority-env: ${AIRA_CONFINE_PRIORITY-<unset>}" >> "` + logPath + `"
if [ "${1-}" = "confine" ]; then
  shift
  while [ $# -gt 0 ] && [ "$1" != "--" ]; do shift; done
  [ "${1-}" = "--" ] && shift
  exec "$@"
fi
exit 0
`
}

func (fx hookFixture) git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := fx.tryGit(dir, args...)
	if err != nil {
		t.Fatalf("git %s in %s failed: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return out
}

func (fx hookFixture) tryGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = fx.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (fx hookFixture) logLines(t *testing.T) []string {
	t.Helper()
	f, err := os.Open(fx.log)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("open log: %v", err)
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read log: %v", err)
	}
	return lines
}

func findLine(lines []string, prefix string) (string, bool) {
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			return line, true
		}
	}
	return "", false
}

// TestPreCommitHookBuildsTheCommittingWorktreeNotThePrimaryCheckout is the
// AIRA-76 regression: a commit in a linked worktree must build that worktree.
func TestPreCommitHookBuildsTheCommittingWorktreeNotThePrimaryCheckout(t *testing.T) {
	fx := newHookFixture(t)

	if err := os.WriteFile(filepath.Join(fx.worktree, "change.txt"), []byte("change\n"), 0o644); err != nil {
		t.Fatalf("write change: %v", err)
	}
	fx.git(t, fx.worktree, "add", "change.txt")
	fx.git(t, fx.worktree, "commit", "-q", "-m", "linked change")

	lines := fx.logLines(t)
	makeLine, ok := findLine(lines, "make argv: ")
	if !ok {
		t.Fatalf("pre-commit hook never invoked make; log:\n%s", strings.Join(lines, "\n"))
	}
	wantTarget := "-C " + fx.worktree + " fmt-check vet build"
	if !strings.Contains(makeLine, wantTarget) {
		t.Errorf("pre-commit built the wrong tree.\n got: %s\nwant it to contain: %s\n(primary checkout is %s)",
			makeLine, wantTarget, fx.primary)
	}
	if strings.Contains(makeLine, "-C "+fx.primary+" ") {
		t.Errorf("pre-commit built the shared primary checkout (AIRA-76): %s", makeLine)
	}
}

// TestPreCommitHookConfinesTheBuild pins CLAUDE.md's hard rule: the hook's
// heavy targets run under `aira confine --`, never bare.
func TestPreCommitHookConfinesTheBuild(t *testing.T) {
	fx := newHookFixture(t)

	if err := os.WriteFile(filepath.Join(fx.worktree, "change.txt"), []byte("change\n"), 0o644); err != nil {
		t.Fatalf("write change: %v", err)
	}
	fx.git(t, fx.worktree, "add", "change.txt")
	fx.git(t, fx.worktree, "commit", "-q", "-m", "linked change")

	lines := fx.logLines(t)
	airaLine, ok := findLine(lines, "aira argv: ")
	if !ok {
		t.Fatalf("pre-commit did not run the build under `aira confine`; log:\n%s", strings.Join(lines, "\n"))
	}
	if !strings.HasPrefix(airaLine, "aira argv: confine -- make ") {
		t.Errorf("build was not confined as `aira confine -- make ...`: %s", airaLine)
	}
}

// TestHooksDoNotLeakGitEnvironmentIntoTheBuild pins the AIRA-46 hardening: git
// exports GIT_DIR/GIT_INDEX_FILE to hooks, and a suite that shells out to git
// with those inherited writes to the real repository.
func TestHooksDoNotLeakGitEnvironmentIntoTheBuild(t *testing.T) {
	fx := newHookFixture(t)

	if err := os.WriteFile(filepath.Join(fx.worktree, "change.txt"), []byte("change\n"), 0o644); err != nil {
		t.Fatalf("write change: %v", err)
	}
	fx.git(t, fx.worktree, "add", "change.txt")
	fx.git(t, fx.worktree, "commit", "-q", "-m", "linked change")

	lines := fx.logLines(t)
	if _, ok := findLine(lines, "make argv: "); !ok {
		t.Fatalf("pre-commit hook never invoked make; log:\n%s", strings.Join(lines, "\n"))
	}
	if leaked, ok := findLine(lines, "make leaked-git-env: "); ok {
		t.Errorf("hook leaked git's hook environment into the build (AIRA-46): %s", leaked)
	}
}

// TestPrePushHookBuildsThePushingWorktree is the same AIRA-76 property on the
// push side, which is the instance that was known and routed around all along.
func TestPrePushHookBuildsThePushingWorktree(t *testing.T) {
	fx := newHookFixture(t)

	// A bare remote inside the fixture, so the push is real and local.
	remote := filepath.Join(filepath.Dir(fx.primary), "remote.git")
	fx.git(t, fx.primary, "init", "-q", "--bare", remote)
	fx.git(t, fx.worktree, "remote", "add", "origin", remote)

	if err := os.WriteFile(filepath.Join(fx.worktree, "pushed.txt"), []byte("pushed\n"), 0o644); err != nil {
		t.Fatalf("write pushed: %v", err)
	}
	fx.git(t, fx.worktree, "add", "pushed.txt")
	fx.git(t, fx.worktree, "commit", "-q", "--no-verify", "-m", "to push")

	if err := os.Remove(fx.log); err != nil && !os.IsNotExist(err) {
		t.Fatalf("reset log: %v", err)
	}
	fx.git(t, fx.worktree, "push", "-q", "origin", "linked-branch")

	lines := fx.logLines(t)
	makeLine, ok := findLine(lines, "make argv: ")
	if !ok {
		t.Fatalf("pre-push hook never invoked make; log:\n%s", strings.Join(lines, "\n"))
	}
	wantTarget := "-C " + fx.worktree + " ci"
	if !strings.Contains(makeLine, wantTarget) {
		t.Errorf("pre-push built the wrong tree.\n got: %s\nwant it to contain: %s\n(primary checkout is %s)",
			makeLine, wantTarget, fx.primary)
	}
}

// TestHooksRefuseWhenConfinementIsUnavailable pins the fail-closed direction:
// with no `aira` on PATH the hook refuses rather than silently running the
// heavy targets unconfined.
func TestHooksRefuseWhenConfinementIsUnavailable(t *testing.T) {
	fx := newHookFixture(t)

	binDir := ""
	for _, kv := range fx.env {
		if name, value, _ := strings.Cut(kv, "="); name == "PATH" {
			binDir = strings.Split(value, string(os.PathListSeparator))[0]
		}
	}
	if binDir == "" {
		t.Fatal("could not locate the fixture bin directory")
	}
	if err := os.Remove(filepath.Join(binDir, "aira")); err != nil {
		t.Fatalf("remove aira shim: %v", err)
	}

	// Narrow PATH to the fixture shims plus wherever git and bash really live,
	// so the hook still runs but cannot find any `aira`. If a real `aira` sits
	// beside them there is nothing to test.
	dirs := []string{binDir}
	for _, tool := range []string{"git", "bash", "env"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s unavailable: %v", tool, err)
		}
		dir := filepath.Dir(p)
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	for _, dir := range dirs[1:] {
		if info, err := os.Stat(filepath.Join(dir, "aira")); err == nil && !info.IsDir() {
			t.Skipf("a real aira lives in %s, which this test needs on PATH for git/bash", dir)
		}
	}
	restricted := strings.Join(dirs, string(os.PathListSeparator))
	for i, kv := range fx.env {
		if name, _, _ := strings.Cut(kv, "="); name == "PATH" {
			fx.env[i] = "PATH=" + restricted
		}
	}

	if err := os.WriteFile(filepath.Join(fx.worktree, "change.txt"), []byte("change\n"), 0o644); err != nil {
		t.Fatalf("write change: %v", err)
	}
	fx.git(t, fx.worktree, "add", "change.txt")
	out, err := fx.tryGit(fx.worktree, "commit", "-q", "-m", "should be refused")
	if err == nil {
		t.Fatalf("commit succeeded with no confinement available; output:\n%s", out)
	}
	if !strings.Contains(out, "aira` is not on PATH") {
		t.Errorf("refusal did not name the missing confinement:\n%s", out)
	}
	if _, ok := findLine(fx.logLines(t), "make argv: "); ok {
		t.Error("hook ran make unconfined when `aira` was unavailable")
	}
}

// verifies: AIRA-340, AIRA-348 — the pre-commit hook's short checks ask for
// high priority through AIRA_CONFINE_PRIORITY, never through a flag, and only
// when the caller has not set it, so `AIRA_CONFINE_PRIORITY=normal git commit`
// overrides the hook; both pre-push forms (`make ci` and the store tests) ask
// for nothing, so they run at normal unless the caller explicitly sets high.
// Mutations: drop the export (pre-commit unset); `:-` removed so the hook
// always forces high (the override is ignored); pre-push asks for high (unset
// expected); pass `--priority high` again (argv line no longer plain).
func TestHooksQueuePriority(t *testing.T) {
	commit := func(t *testing.T, fx hookFixture, extraEnv ...string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(fx.worktree, "change.txt"), []byte("change\n"), 0o644); err != nil {
			t.Fatalf("write change: %v", err)
		}
		fx.git(t, fx.worktree, "add", "change.txt")
		fx.env = append(slices.Clone(fx.env), extraEnv...)
		fx.git(t, fx.worktree, "commit", "-m", "linked change")
	}
	push := func(t *testing.T, fx hookFixture, extraEnv ...string) {
		t.Helper()
		remote := filepath.Join(filepath.Dir(fx.primary), "remote.git")
		fx.git(t, fx.primary, "init", "-q", "--bare", remote)
		fx.git(t, fx.worktree, "remote", "add", "origin", remote)
		if err := os.WriteFile(filepath.Join(fx.worktree, "pushed.txt"), []byte("pushed\n"), 0o644); err != nil {
			t.Fatalf("write pushed: %v", err)
		}
		fx.git(t, fx.worktree, "add", "pushed.txt")
		fx.git(t, fx.worktree, "commit", "-q", "--no-verify", "-m", "to push")
		if err := os.Remove(fx.log); err != nil && !os.IsNotExist(err) {
			t.Fatalf("reset log: %v", err)
		}
		fx.env = append(slices.Clone(fx.env), extraEnv...)
		fx.git(t, fx.worktree, "push", "-q", "origin", "linked-branch")
	}
	expect := func(t *testing.T, fx hookFixture, argvPrefix, priority string) {
		t.Helper()
		lines := fx.logLines(t)
		line, ok := findLine(lines, "aira argv: ")
		if !ok || !strings.HasPrefix(line, argvPrefix) {
			t.Fatalf("confine line=%q, want prefix %q (no --priority flag)", line, argvPrefix)
		}
		env, ok := findLine(lines, "aira priority-env: ")
		if !ok || env != "aira priority-env: "+priority {
			t.Fatalf("aira was handed %q, want AIRA_CONFINE_PRIORITY %s", env, priority)
		}
	}
	for _, test := range []struct {
		name     string
		env      []string
		priority string
	}{
		{"pre-commit asks for high", nil, "high"},
		{"caller overrides pre-commit to normal", []string{"AIRA_CONFINE_PRIORITY=normal"}, "normal"},
		{"caller's empty value is replaced by the hook's high", []string{"AIRA_CONFINE_PRIORITY="}, "high"},
		// A typo is handed through unchanged, so `aira confine` refuses it
		// (loud), rather than the hook replacing it with high or dropping it.
		{"caller's invalid value reaches aira unchanged", []string{"AIRA_CONFINE_PRIORITY=urgent"}, "urgent"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fx := newHookFixture(t)
			commit(t, fx, test.env...)
			expect(t, fx, "aira argv: confine -- make -C "+fx.worktree+" fmt-check vet build", test.priority)
		})
	}
	t.Run("pre-push asks for nothing", func(t *testing.T) {
		fx := newHookFixture(t)
		push(t, fx)
		expect(t, fx, "aira argv: confine --memory-reserve 1536M -- make -C "+fx.worktree+" ci", "<unset>")
	})
	t.Run("caller's explicit high reaches pre-push", func(t *testing.T) {
		fx := newHookFixture(t)
		push(t, fx, "AIRA_CONFINE_PRIORITY=high")
		expect(t, fx, "aira argv: confine --memory-reserve 1536M -- make -C "+fx.worktree+" ci", "high")
	})
	t.Run("every pre-push step is normal", func(t *testing.T) {
		// Every pre-push form stays normal: `make ci` is long, and AIRA-359's
		// narrowed runs (test-docs, test-store, both) go through the same
		// single call, at the priority the store tier always had.
		data, err := os.ReadFile(filepath.Join(hookSourceDir(t), "pre-push"))
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 3 || fields[0] != "aira_hook_run_make" {
				continue
			}
			calls++
			if fields[2] != "normal" {
				t.Fatalf("pre-push step %q is not normal priority", line)
			}
		}
		if calls != 1 {
			t.Fatalf("found %d aira_hook_run_make calls in pre-push, want 1 (ci or the narrowed targets)", calls)
		}
	})
}
