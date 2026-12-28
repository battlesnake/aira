package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// verifies: AIRA-425
func TestBoardProject(t *testing.T) {
	base := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		args = append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "protocol.file.allow=always"}, args...)
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	at := func(parts ...string) string { return filepath.Join(append([]string{base}, parts...)...) }
	mkdir := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	repo := func(name string) {
		t.Helper()
		git("init", "-q", at(name))
		git("-C", at(name), "commit", "-q", "--allow-empty", "-m", "x")
	}
	config := func(dir, text string) {
		t.Helper()
		mkdir(filepath.Join(dir, ".aira"))
		if err := os.WriteFile(filepath.Join(dir, ".aira", "config"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	const slugConfig = `{"schema":1,"project":{"slug":"the-slug","prefixes":["AB"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`
	// A stray config above the repositories names none of them.
	config(base, strings.Replace(slugConfig, "the-slug", "stray-parent", 1))
	repo("clops")
	mkdir(at("clops", "cmd", "deep"))
	git("-C", at("clops"), "worktree", "add", "-q", at("wt", "clops-fix"))
	repo("checkout")
	config(at("checkout"), slugConfig)
	mkdir(at("checkout", "cmd"))
	repo("broken")
	config(at("broken"), `{`)
	repo("two words")
	git("clone", "-q", "--bare", at("clops"), at("store.git"))
	git("-C", at("store.git"), "worktree", "add", "-q", at("wt", "of-bare"))
	repo("super")
	git("-C", at("super"), "submodule", "add", "-q", at("clops"), "vendored")
	mkdir(at("clops", "stray", ".git"))
	if err := os.Symlink(at("clops"), at("link")); err != nil {
		t.Fatal(err)
	}

	for dir, want := range map[string]string{
		at("clops"):             "clops",
		at("clops", "cmd/deep"): "clops",
		at("link"):              "clops",
		at("wt", "clops-fix"):   "clops",
		at("checkout"):          "the-slug",
		at("checkout", "cmd"):   "the-slug",
		at("broken"):            "broken",
		at("two words"):         "",
		at("wt", "of-bare"):     "store",
		at("super", "vendored"): "vendored",
		at("clops", "stray"):    "clops",
		"/":                     "",
		at("clops", "missing"):  "clops",
	} {
		if got := BoardProject(dir); got != want {
			t.Errorf("BoardProject(%s) = %q, want %q", dir, got, want)
		}
	}
}
