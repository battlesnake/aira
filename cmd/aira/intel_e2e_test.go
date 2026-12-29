package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"aira/internal/gitcontext"
	"aira/internal/intelclient"
)

func findAiraIntelBinary(t *testing.T) string {
	t.Helper()
	rustRoot, _ := filepath.Abs(filepath.Join("..", "..", "rust", "aira-intel"))
	candidates := []string{
		filepath.Join(rustRoot, "target", "release", "aira-intel"),
		filepath.Join(rustRoot, "target", "debug", "aira-intel"),
	}
	bin, skipReason, err := resolveAiraIntelBinary(os.Getenv("AIRA_INTEL_BIN"), candidates, rustRoot)
	if err != nil {
		t.Fatal(err)
	}
	if skipReason != "" {
		t.Skip(skipReason)
	}
	return bin
}

func resolveAiraIntelBinary(envBin string, candidates []string, rustRoot string) (string, string, error) {
	newestSrcPath, newestSrcMod := newestRustSourceModTime(rustRoot)

	if trimmed := strings.TrimSpace(envBin); trimmed != "" {
		info, err := os.Stat(trimmed)
		if err != nil || info.IsDir() {
			return "", "", fmt.Errorf("AIRA_INTEL_BIN=%q does not exist or is a directory", trimmed)
		}
		if info.Mode()&0o111 == 0 {
			return "", "", fmt.Errorf("AIRA_INTEL_BIN=%q is not executable", trimmed)
		}
		if !newestSrcMod.IsZero() && newestSrcMod.After(info.ModTime().Add(time.Second)) {
			return "", "", fmt.Errorf("AIRA_INTEL_BIN=%q (mtime %s) is older than Rust source %s (mtime %s); rebuild `aira-intel` first",
				trimmed, info.ModTime().Format(time.RFC3339), newestSrcPath, newestSrcMod.Format(time.RFC3339))
		}
		return trimmed, "", nil
	}

	var bestPath string
	var bestMod time.Time
	for _, cand := range candidates {
		abs, err := filepath.Abs(cand)
		if err != nil {
			continue
		}
		info, err := os.Stat(abs)
		if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
			continue
		}
		if bestPath == "" || info.ModTime().After(bestMod) {
			bestPath = abs
			bestMod = info.ModTime()
		}
	}
	if bestPath == "" {
		return "", "aira-intel Rust binary not built (run `make build-intel` or set AIRA_INTEL_BIN to enable Go<->Rust E2E test)", nil
	}
	if !newestSrcMod.IsZero() && newestSrcMod.After(bestMod.Add(time.Second)) {
		return "", "", fmt.Errorf("local aira-intel binary %q (mtime %s) is older than Rust source %s (mtime %s); rebuild `aira-intel` or remove stale target binary",
			bestPath, bestMod.Format(time.RFC3339), newestSrcPath, newestSrcMod.Format(time.RFC3339))
	}
	return bestPath, "", nil
}

func newestRustSourceModTime(rustRoot string) (string, time.Time) {
	if strings.TrimSpace(rustRoot) == "" {
		return "", time.Time{}
	}
	info, err := os.Stat(rustRoot)
	if err != nil || !info.IsDir() {
		return "", time.Time{}
	}
	var newestPath string
	var newestTime time.Time
	_ = filepath.WalkDir(rustRoot, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == "target" || strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".rs") && name != "Cargo.toml" && name != "Cargo.lock" {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if newestPath == "" || fi.ModTime().After(newestTime) {
			newestPath = path
			newestTime = fi.ModTime()
		}
		return nil
	})
	return newestPath, newestTime
}

func TestResolveAiraIntelBinaryFailsOnMissingEnvAndStaleLocalBinary(t *testing.T) {
	tmp := t.TempDir()
	rustRoot := filepath.Join(tmp, "rust", "aira-intel")
	srcFile := filepath.Join(rustRoot, "src", "main.rs")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, []byte("fn main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Explicit AIRA_INTEL_BIN pointing to missing path -> hard error (never skip!).
	if _, skip, err := resolveAiraIntelBinary(filepath.Join(tmp, "missing-bin"), nil, rustRoot); err == nil || skip != "" {
		t.Fatalf("expected hard error for missing AIRA_INTEL_BIN, got skip=%q err=%v", skip, err)
	}

	// 2. Unset AIRA_INTEL_BIN and no built candidate -> clean skip.
	if bin, skip, err := resolveAiraIntelBinary("", []string{filepath.Join(tmp, "no-bin")}, rustRoot); err != nil || bin != "" || skip == "" {
		t.Fatalf("expected skip when local binary not built, got bin=%q skip=%q err=%v", bin, skip, err)
	}

	// 3. Stale local binary older than Rust source -> hard error (never false-pass against stale daemon!).
	localBin := filepath.Join(tmp, "aira-intel")
	if err := os.WriteFile(localBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	oldTime := now.Add(-1 * time.Hour)
	if err := os.Chtimes(localBin, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(srcFile, now, now); err != nil {
		t.Fatal(err)
	}
	if _, skip, err := resolveAiraIntelBinary("", []string{localBin}, rustRoot); err == nil || !strings.Contains(err.Error(), "older than Rust source") || skip != "" {
		t.Fatalf("expected stale binary error, got skip=%q err=%v", skip, err)
	}
	if _, skip, err := resolveAiraIntelBinary(localBin, nil, rustRoot); err == nil || !strings.Contains(err.Error(), "older than Rust source") || skip != "" {
		t.Fatalf("expected stale AIRA_INTEL_BIN error, got skip=%q err=%v", skip, err)
	}

	// 4. Fresh binary newer than Rust source -> succeeds!
	freshTime := now.Add(10 * time.Second)
	if err := os.Chtimes(localBin, freshTime, freshTime); err != nil {
		t.Fatal(err)
	}
	gotBin, skip, err := resolveAiraIntelBinary("", []string{localBin}, rustRoot)
	if err != nil || skip != "" || gotBin != localBin {
		t.Fatalf("expected fresh binary %q, got bin=%q skip=%q err=%v", localBin, gotBin, skip, err)
	}
}

func runGitE2E(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(gitcontext.ScrubbedEnvironment(),
		"GIT_AUTHOR_NAME=AIRA GoRust E2E",
		"GIT_AUTHOR_EMAIL=e2e@aira.local",
		"GIT_COMMITTER_NAME=AIRA GoRust E2E",
		"GIT_COMMITTER_EMAIL=e2e@aira.local",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
}

func TestRunGitE2EScrubsInheritedGitEnvVars(t *testing.T) {
	poisonBase := t.TempDir()
	// Create a decoy "outer" git repository whose config must never be mutated,
	// and also test poisoned nonexistent GIT_* paths when running git init/config/commit.
	outerRepo := filepath.Join(poisonBase, "outer-repo")
	if err := os.MkdirAll(outerRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitE2E(t, outerRepo, "init", "-b", "main")
	runGitE2E(t, outerRepo, "config", "--local", "user.name", "Outer Untouched")

	outerGitDir := filepath.Join(outerRepo, ".git")
	t.Setenv("GIT_DIR", outerGitDir)
	t.Setenv("GIT_WORK_TREE", outerRepo)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(outerGitDir, "index"))
	t.Setenv("GIT_COMMON_DIR", outerGitDir)

	scratchRepo := filepath.Join(t.TempDir(), "scratch-repo")
	if err := os.MkdirAll(scratchRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitE2E(t, scratchRepo, "init", "-b", "main")
	runGitE2E(t, scratchRepo, "config", "--local", "user.name", "Scratch E2E")
	runGitE2E(t, scratchRepo, "config", "--local", "user.email", "scratch@aira.local")
	writeFixtureFile(t, scratchRepo, "hello.txt", "isolated\n")
	runGitE2E(t, scratchRepo, "add", ".")
	runGitE2E(t, scratchRepo, "commit", "-m", "isolated commit")

	// Verify outerRepo's user.name and working tree were never touched despite GIT_* env vars.
	checkCmd := exec.Command("git", "-C", outerRepo, "config", "--local", "--get", "user.name")
	checkCmd.Env = gitcontext.ScrubbedEnvironment()
	out, err := checkCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("read outer config: %v (%s)", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "Outer Untouched" {
		t.Fatalf("outer repo user.name mutated via inherited GIT_*: got %q, want %q", got, "Outer Untouched")
	}
	if _, err := os.Stat(filepath.Join(outerRepo, "hello.txt")); !os.IsNotExist(err) {
		t.Fatalf("outer repo should not contain scratch file, stat err=%v", err)
	}
}

func writeFixtureFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func makePythonEngineFixture(leadingCommentLines int) string {
	var b strings.Builder
	for i := 1; i <= leadingCommentLines; i++ {
		fmt.Fprintf(&b, "# filler line %d\n", i)
	}
	// `def compute_score(x: int) -> int:` lands on line leadingCommentLines+1.
	b.WriteString("def compute_score(x: int) -> int:\n")
	b.WriteString("    # covers: VR-207\n")
	b.WriteString("    if x < 0:\n")
	b.WriteString("        raise ValueError(\"negative input\")\n")
	b.WriteString("    return x * 2 + 1\n")
	return b.String()
}

func TestGoRustIntelLiveUnixSocketE2E(t *testing.T) {
	intelBin := findAiraIntelBinary(t)

	// Short socket directory under ~/tmp (fallback to os.MkdirTemp) so sun_path < 108 bytes.
	sockBase := ""
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		homeTmp := filepath.Join(home, "tmp")
		if os.MkdirAll(homeTmp, 0o755) == nil {
			sockBase = homeTmp
		}
	}
	sockDir, err := os.MkdirTemp(sockBase, "aira-e2e-")
	if err != nil {
		t.Fatalf("mkdirtemp sockdir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	sockPath := filepath.Join(sockDir, "intel.sock")
	cacheDir := filepath.Join(sockDir, "cache")
	stateDir := filepath.Join(sockDir, "state")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatalf("mkdir cache: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	// Build a temporary git repository + linked worktree.
	mainRepo := filepath.Join(sockDir, "repo-main")
	linkedWT := filepath.Join(sockDir, "repo-wt")
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatalf("mkdir mainRepo: %v", err)
	}
	runGitE2E(t, mainRepo, "init", "-b", "main")
	runGitE2E(t, mainRepo, "config", "--local", "user.name", "AIRA GoRust E2E")
	runGitE2E(t, mainRepo, "config", "--local", "user.email", "e2e@aira.local")

	writeFixtureFile(t, mainRepo, ".aira/config", `{
  "schema": 2,
  "project": { "slug": "go-rust-e2e" },
  "store": {
    "format": "entry-v1",
    "dir": ".aira/entries",
    "classes": [{
      "name": "tickets",
      "prefixes": ["VR"],
      "statuses": ["open", "done", "superseded"],
      "dead": ["superseded"],
      "default_status": "open"
    }]
  },
  "lease": { "ttl_seconds": 900, "heartbeat_seconds": 30 },
  "intel": {
    "languages": ["python", "markdown"],
    "docs": {
      "weights": [
        {"glob": "docs/GUIDE.md", "weight": 120},
        {"glob": "docs/retired/**", "weight": 5, "retired": true}
      ]
    }
  }
}
`)
	// `def compute_score` at line 31 on main.
	writeFixtureFile(t, mainRepo, "src/engine.py", makePythonEngineFixture(30))
	writeFixtureFile(t, mainRepo, "src/webhook.py", `def verify_webhook_signature(payload: bytes) -> bool:
    return len(payload) > 0

class ExitForCode:
    def resolve(self, code: int) -> int:
        return code
`)
	writeFixtureFile(t, mainRepo, "tests/test_engine.py", `from src.engine import compute_score

# verifies: VR-207
def test_compute_positive():
    assert compute_score(2) == 5

def test_compute_negative():
    assert compute_score(-1) == 0
`)
	writeFixtureFile(t, mainRepo, "docs/GUIDE.md", `# Guide

## Start here
Setup steps.

## Persistent scratch
Never put scratch files in /tmp; use ~/tmp instead.
`)
	writeFixtureFile(t, mainRepo, ".aira/entries/VR-207.md", "---\nstatus: open\n---\n\n# Engine contract\n\nKeep compute_score accurate.\n")
	writeFixtureFile(t, mainRepo, ".aira/entries/VR-208.md", "---\nstatus: superseded\n---\n\n# Old engine\n\nSuperseded by VR-207.\n")
	writeFixtureFile(t, mainRepo, "affected.toml", "[suites.unit]\npaths = [\"tests/test_engine.py\"]\ntimeout_s = 60\n")

	runGitE2E(t, mainRepo, "add", ".")
	runGitE2E(t, mainRepo, "commit", "-m", "feat(engine): add compute_score for VR-207")
	runGitE2E(t, mainRepo, "worktree", "add", "-b", "feat/shift", linkedWT)

	// Shift `def compute_score` to line 36 in the linked worktree (uncommitted).
	writeFixtureFile(t, linkedWT, "src/engine.py", makePythonEngineFixture(35))

	mainCanon, _ := filepath.EvalSymlinks(mainRepo)
	wtCanon, _ := filepath.EvalSymlinks(linkedWT)

	// Start the real Rust `aira-intel serve` daemon with isolated XDG_CACHE_HOME.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	daemonCmd := exec.CommandContext(ctx, intelBin, "serve", "--socket", sockPath)
	var daemonStderr bytes.Buffer
	daemonCmd.Stderr = &daemonStderr
	daemonCmd.Env = append(gitcontext.ScrubbedEnvironment(),
		"XDG_CACHE_HOME="+cacheDir,
		"XDG_STATE_HOME="+stateDir,
		"AIRA_INTEL_AUTO_SYNC=0",
	)
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start aira-intel serve: %v", err)
	}
	t.Cleanup(func() {
		if daemonCmd.Process != nil {
			_ = daemonCmd.Process.Signal(syscall.SIGTERM)
			done := make(chan error, 1)
			go func() { done <- daemonCmd.Wait() }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = daemonCmd.Process.Kill()
				<-done
			}
		}
	})

	client := &intelclient.Client{SocketPath: sockPath, Timeout: 10 * time.Second}
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp := client.Health(context.Background(), intelclient.RepoScope{})
		if resp.OK && resp.Status == intelclient.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("aira-intel daemon did not become healthy on %s; last=%+v stderr=%s", sockPath, resp, daemonStderr.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	origClient := newIntelClient
	newIntelClient = func() *intelclient.Client {
		return &intelclient.Client{SocketPath: sockPath, Timeout: 15 * time.Second}
	}
	defer func() { newIntelClient = origClient }()

	// 1. Go CLI: pre-sync inspect must return exit 3 (`unevaluated`, `U_INTEL_INDEX_MISSING`).
	var stdout, stderr bytes.Buffer
	exit := Run([]string{"--scope-dir", mainCanon, "intel", "inspect", "src/engine.py", "--op", "outline"}, &stdout, &stderr)
	if exit != 3 {
		t.Fatalf("pre-sync CLI inspect exit=%d, want 3; stdout=%s stderr=%s", exit, stdout.String(), stderr.String())
	}
	var preResp intelclient.Response
	if err := json.Unmarshal(stdout.Bytes(), &preResp); err != nil {
		t.Fatalf("decode pre-sync response: %v", err)
	}
	if preResp.OK || preResp.Status != intelclient.StatusUnevaluated || preResp.Code != "U_INTEL_INDEX_MISSING" {
		t.Fatalf("unexpected pre-sync response: %+v", preResp)
	}

	// 2. Go CLI: `aira intel sync` indexes the repo.
	stdout.Reset()
	stderr.Reset()
	if exit := Run([]string{"--scope-dir", mainCanon, "intel", "sync"}, &stdout, &stderr); exit != 0 {
		t.Fatalf("CLI sync exit=%d stdout=%s stderr=%s", exit, stdout.String(), stderr.String())
	}
	var syncResp intelclient.Response
	if err := json.Unmarshal(stdout.Bytes(), &syncResp); err != nil {
		t.Fatalf("decode sync response: %v", err)
	}
	if !syncResp.OK || syncResp.IndexState == nil || !syncResp.IndexState.Complete {
		t.Fatalf("unexpected sync response: %+v", syncResp)
	}

	// 3. Go CLI: `aira intel inspect` shows line 31 on main vs line 36 on linked worktree!
	inspectLine := func(scopeDir string) (int, int) {
		stdout.Reset()
		stderr.Reset()
		code := Run([]string{"--scope-dir", scopeDir, "intel", "inspect", "src/engine.py", "--op", "symbol", "--names", "compute_score", "--slices"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("CLI inspect(%s) exit=%d stdout=%s stderr=%s", scopeDir, code, stdout.String(), stderr.String())
		}
		var resp intelclient.Response
		if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
			t.Fatalf("decode inspect: %v", err)
		}
		var data struct {
			Symbols []struct {
				Name      string `json:"name"`
				StartLine int    `json:"start_line"`
			} `json:"symbols"`
		}
		if err := json.Unmarshal(resp.Data, &data); err != nil {
			t.Fatalf("decode inspect data: %v", err)
		}
		for _, sym := range data.Symbols {
			if sym.Name == "compute_score" {
				overlay := 0
				if resp.IndexState != nil {
					overlay = resp.IndexState.OverlayFiles
				}
				return sym.StartLine, overlay
			}
		}
		t.Fatalf("compute_score missing in %s: %s", scopeDir, string(resp.Data))
		return 0, 0
	}
	if line, _ := inspectLine(mainCanon); line != 31 {
		t.Fatalf("main compute_score start_line=%d, want 31", line)
	}
	if line, overlay := inspectLine(wtCanon); line != 36 || overlay < 1 {
		t.Fatalf("wt compute_score start_line=%d overlay=%d, want line=36 overlay>=1", line, overlay)
	}

	// 4. Go MCP server live calls against the Rust daemon across all 5 tools!
	mcpCall := func(id int, tool string, args map[string]any) (bool, intelclient.Response) {
		server := newMCPServer(nil)
		reqObj := map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params":  map[string]any{"name": tool, "arguments": args},
		}
		lineBytes, err := json.Marshal(reqObj)
		if err != nil {
			t.Fatalf("marshal mcp req: %v", err)
		}
		var out bytes.Buffer
		if err := server.Serve(context.Background(), bytes.NewReader(append(lineBytes, '\n')), &out, &bytes.Buffer{}); err != nil {
			t.Fatalf("mcp Serve(%s): %v", tool, err)
		}
		var rpcResp mcpResponse
		if err := json.Unmarshal(out.Bytes(), &rpcResp); err != nil {
			t.Fatalf("unmarshal mcpResponse(%s): %v (raw=%s)", tool, err, out.String())
		}
		if rpcResp.Error != nil {
			t.Fatalf("mcp RPC error(%s): %+v", tool, rpcResp.Error)
		}
		var res struct {
			IsError           bool                 `json:"isError"`
			StructuredContent intelclient.Response `json:"structuredContent"`
		}
		if err := json.Unmarshal(rpcResp.Result, &res); err != nil {
			t.Fatalf("unmarshal mcp result(%s): %v", tool, err)
		}
		return res.IsError, res.StructuredContent
	}

	// 4a. MCP `aira_inspect` on linked worktree -> line 36 + slice.
	isErr, inspResp := mcpCall(1, "aira_inspect", map[string]any{
		"target":         "src/engine.py",
		"operation":      "symbol",
		"names":          []string{"compute_score"},
		"include_slices": true,
		"scope_dir":      wtCanon,
	})
	if isErr || !inspResp.OK || !strings.Contains(string(inspResp.Data), `"start_line":36`) {
		t.Fatalf("MCP aira_inspect wt mismatch: isErr=%v resp=%+v data=%s", isErr, inspResp, string(inspResp.Data))
	}

	// 4b. MCP `aira_docs` section `§1.2` (`Persistent scratch`) + ledger (`VR-207`, `VR-208`).
	isErr, docSecResp := mcpCall(2, "aira_docs", map[string]any{
		"operation": "section",
		"path":      "docs/GUIDE.md",
		"section":   "§1.2",
		"scope_dir": wtCanon,
	})
	if isErr || !docSecResp.OK || !strings.Contains(string(docSecResp.Data), "Persistent scratch") {
		t.Fatalf("MCP aira_docs §1.2 mismatch: isErr=%v resp=%+v data=%s", isErr, docSecResp, string(docSecResp.Data))
	}

	isErr, ledgerResp := mcpCall(3, "aira_docs", map[string]any{
		"operation": "ledger",
		"ids":       []string{"VR-207", "VR-208"},
		"scope_dir": wtCanon,
	})
	if isErr || !ledgerResp.OK || !strings.Contains(string(ledgerResp.Data), "VR-208") || !strings.Contains(string(ledgerResp.Data), "retired_warnings") {
		t.Fatalf("MCP aira_docs ledger mismatch: isErr=%v resp=%+v data=%s", isErr, ledgerResp, string(ledgerResp.Data))
	}

	// 4c. MCP `aira_impact` (`query_structured` + `preflight`).
	isErr, impResp := mcpCall(4, "aira_impact", map[string]any{
		"operation": "query_structured",
		"path":      "affected.toml",
		"selector":  "suites.unit.timeout_s",
		"scope_dir": wtCanon,
	})
	if isErr || !impResp.OK || !strings.Contains(string(impResp.Data), "60") {
		t.Fatalf("MCP aira_impact query_structured mismatch: isErr=%v resp=%+v data=%s", isErr, impResp, string(impResp.Data))
	}

	// 4d. MCP `aira_diagnose` on a pytest failure log with secret redaction + dual slices.
	logPath := filepath.Join(sockDir, "pytest.log")
	pytestLog := `============================= FAILURES =============================
_______________________ test_compute_negative ______________________

    def test_compute_negative():
>       assert compute_score(-1) == 0

tests/test_engine.py:8:
_ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _

    def compute_score(x: int) -> int:
        if x < 0:
>           raise ValueError("negative input token=ghp_1234567890abcdefghij1234567890abcd")
E           ValueError: negative input token=ghp_1234567890abcdefghij1234567890abcd

src/engine.py:39: ValueError
=========================== short test summary info ============================
FAILED tests/test_engine.py::test_compute_negative - ValueError: negative input
`
	if err := os.WriteFile(logPath, []byte(pytestLog), 0o644); err != nil {
		t.Fatalf("write pytest.log: %v", err)
	}
	isErr, diagResp := mcpCall(5, "aira_diagnose", map[string]any{
		"log_path":       logPath,
		"include_slices": true,
		"scope_dir":      wtCanon,
	})
	diagData := string(diagResp.Data)
	if isErr || !diagResp.OK || !strings.Contains(diagData, `"tool":"pytest"`) || strings.Contains(diagData, "ghp_1234567890") || !strings.Contains(diagData, "callee_slice") {
		t.Fatalf("MCP aira_diagnose mismatch: isErr=%v resp=%+v data=%s", isErr, diagResp, diagData)
	}

	// 4e. MCP `aira_scout` without GPU sidecar returns honest `partial_facts_only`.
	isErr, scoutResp := mcpCall(6, "aira_scout", map[string]any{
		"question":   "How does compute_score handle VR-207?",
		"max_tokens": 500,
		"scope_dir":  wtCanon,
	})
	if isErr || !scoutResp.OK || scoutResp.Status != intelclient.StatusPartialFactsOnly || scoutResp.Code != "W_INTEL_PARTIAL_FACTS" {
		t.Fatalf("MCP aira_scout mismatch: isErr=%v resp=%+v data=%s", isErr, scoutResp, string(scoutResp.Data))
	}

	// 4e2. v1.1 batch `aira_inspect` (`targets[]`) via MCP & CLI.
	isErr, batchResp := mcpCall(7, "aira_inspect", map[string]any{
		"targets":   []string{"src/engine.py", "src/webhook.py", "src/does_not_exist.py"},
		"operation": "outline",
		"scope_dir": wtCanon,
	})
	if isErr || !batchResp.OK {
		t.Fatalf("MCP batch aira_inspect failed: isErr=%v resp=%+v", isErr, batchResp)
	}
	var batchData struct {
		Batch []struct {
			Target string `json:"target"`
			OK     bool   `json:"ok"`
			Code   string `json:"code"`
		} `json:"batch"`
	}
	if err := json.Unmarshal(batchResp.Data, &batchData); err != nil {
		t.Fatalf("decode batch inspect data: %v (%s)", err, string(batchResp.Data))
	}
	if len(batchData.Batch) != 3 || !batchData.Batch[0].OK || !batchData.Batch[1].OK || batchData.Batch[2].OK || batchData.Batch[2].Code != "E_NOT_FOUND" {
		t.Fatalf("unexpected batch inspect items: %+v", batchData.Batch)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"--scope-dir", wtCanon, "intel", "inspect", "--targets", "src/engine.py,src/webhook.py", "--op", "outline"}, &stdout, &stderr); code != 0 {
		t.Fatalf("CLI batch inspect exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	// 4e3. v1.1 `aira_docs --op map` via MCP & CLI.
	isErr, mapResp := mcpCall(8, "aira_docs", map[string]any{
		"operation": "map",
		"scope_dir": wtCanon,
	})
	if isErr || !mapResp.OK {
		t.Fatalf("MCP aira_docs map failed: isErr=%v resp=%+v", isErr, mapResp)
	}
	var mapData struct {
		RepoMap *struct {
			FilesTotal   int `json:"files_total"`
			SymbolsTotal int `json:"symbols_total"`
			Languages    []struct {
				Language string `json:"language"`
				Files    int    `json:"files"`
			} `json:"languages"`
			TopDocs []struct {
				Path string `json:"path"`
			} `json:"top_docs"`
			GPU struct {
				EmbedConfigured bool `json:"embed_configured"`
			} `json:"gpu"`
		} `json:"repo_map"`
	}
	if err := json.Unmarshal(mapResp.Data, &mapData); err != nil || mapData.RepoMap == nil {
		t.Fatalf("decode repo_map: err=%v data=%s", err, string(mapResp.Data))
	}
	if mapData.RepoMap.FilesTotal < 4 || mapData.RepoMap.SymbolsTotal < 3 || mapData.RepoMap.GPU.EmbedConfigured {
		t.Fatalf("unexpected repo_map: %+v", mapData.RepoMap)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"--scope-dir", wtCanon, "intel", "docs", "--op", "map"}, &stdout, &stderr); code != 0 {
		t.Fatalf("CLI docs map exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	// 4e4. Words that are no name are refused with the nearest names, never answered with a
	// similar symbol; `find` is for a part of a name. verifies: AIRA-430
	isErr, splitSymResp := mcpCall(9, "aira_inspect", map[string]any{
		"target":    "webhook signature",
		"operation": "target",
		"scope_dir": wtCanon,
	})
	if !isErr || splitSymResp.Code != "E_NOT_FOUND" || !strings.Contains(splitSymResp.Message, "function verify_webhook_signature") {
		t.Fatalf("inspect('webhook signature'): isErr=%v resp=%+v", isErr, splitSymResp)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"--scope-dir", wtCanon, "intel", "inspect", "--op", "find", "webhook.*SIG", "--kind", "function", "--path", "src"}, &stdout, &stderr); code != 0 {
		t.Fatalf("CLI find exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `"src/webhook.py:1 function verify_webhook_signature | `) {
		t.Fatalf("CLI find: %s", stdout.String())
	}
	isErr, splitScoutResp := mcpCall(10, "aira_scout", map[string]any{
		"question":   "Where is exit code handled in the webhook module?",
		"max_tokens": 500,
		"scope_dir":  wtCanon,
	})
	if isErr || !splitScoutResp.OK || !strings.Contains(string(splitScoutResp.Data), "src/webhook.py") {
		t.Fatalf("identifier-split scout('exit code') failed: isErr=%v resp=%+v data=%s", isErr, splitScoutResp, string(splitScoutResp.Data))
	}

	// 4e5. v1.1 `aira intel metrics`, `aira intel doctor`, and `aira intel embed` (U_INTEL_UNAVAILABLE when unset).
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"--scope-dir", wtCanon, "intel", "metrics", "--since-hours", "1"}, &stdout, &stderr); code != 0 {
		t.Fatalf("CLI metrics exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var metricsResp intelclient.Response
	if err := json.Unmarshal(stdout.Bytes(), &metricsResp); err != nil {
		t.Fatalf("decode metrics response: %v", err)
	}
	var metricsData struct {
		TotalCalls uint64 `json:"total_calls"`
		ByTool     []struct {
			Tool  string `json:"tool"`
			Calls uint64 `json:"calls"`
		} `json:"by_tool"`
	}
	if err := json.Unmarshal(metricsResp.Data, &metricsData); err != nil {
		t.Fatalf("decode metrics data: %v (%s)", err, string(metricsResp.Data))
	}
	if !metricsResp.OK || metricsData.TotalCalls < 5 || len(metricsData.ByTool) == 0 {
		t.Fatalf("unexpected metrics result: resp=%+v data=%+v", metricsResp, metricsData)
	}

	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"--scope-dir", wtCanon, "intel", "doctor", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("CLI doctor --json exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var doctorResp intelclient.Response
	if err := json.Unmarshal(stdout.Bytes(), &doctorResp); err != nil {
		t.Fatalf("decode doctor response: %v", err)
	}
	var doctorData intelclient.DoctorResult
	if err := json.Unmarshal(doctorResp.Data, &doctorData); err != nil {
		t.Fatalf("decode doctor data: %v (%s)", err, string(doctorResp.Data))
	}
	if !doctorResp.OK || doctorData.DaemonPID == 0 || len(doctorData.Checks) == 0 {
		t.Fatalf("unexpected doctor result: resp=%+v data=%+v", doctorResp, doctorData)
	}

	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"--scope-dir", wtCanon, "intel", "embed", "--scope", "docs"}, &stdout, &stderr); code != 3 {
		t.Fatalf("CLI embed (unset embed_url) exit=%d, want 3; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var embedResp intelclient.Response
	if err := json.Unmarshal(stdout.Bytes(), &embedResp); err != nil {
		t.Fatalf("decode embed response: %v", err)
	}
	if embedResp.OK || embedResp.Status != intelclient.StatusUnevaluated || embedResp.Code != "U_INTEL_UNAVAILABLE" {
		t.Fatalf("unexpected embed response: %+v", embedResp)
	}

	// 4f. Deleting `src/engine.py` in linked worktree fails closed with `E_NOT_FOUND`.
	if err := os.Remove(filepath.Join(wtCanon, "src", "engine.py")); err != nil {
		t.Fatalf("remove wt src/engine.py: %v", err)
	}
	isErr, delResp := mcpCall(11, "aira_inspect", map[string]any{
		"target":    "src/engine.py",
		"operation": "outline",
		"scope_dir": wtCanon,
	})
	if !isErr || delResp.OK || delResp.Code != "E_NOT_FOUND" {
		t.Fatalf("deleted file must fail closed with E_NOT_FOUND: isErr=%v resp=%+v", isErr, delResp)
	}

	// 4g. v3 Go<->Rust honesty & security regressions over live Unix socket:
	// - non-zero exit with 0 matched failures -> `unevaluated` (CLI exit 3, MCP isError=true) + tail excerpt
	// - `terminated_by: "oom"` -> `killed: oom` first cluster
	// - Rust 1.95.0 `(tid)` panic format + `AWS_SECRET_ACCESS_KEY` redaction
	// - `diff_diagnostics` with 0 configured checkers -> `unevaluated`
	// - `preflight` with 0 resolved targets -> `E_NOT_FOUND`
	// - `.env` path denial -> `E_INVALID_PARAM`
	unmatchedLog := filepath.Join(sockDir, "unmatched-fail.log")
	if err := os.WriteFile(unmatchedLog, []byte("custom runner step 1\ncustom runner fatal abort without standard frame\n"), 0o644); err != nil {
		t.Fatalf("write unmatched-fail.log: %v", err)
	}
	isErr, unevalDiag := mcpCall(12, "aira_diagnose", map[string]any{
		"log_path":  unmatchedLog,
		"exit_code": 1,
		"scope_dir": mainCanon,
	})
	if !isErr || unevalDiag.OK || unevalDiag.Status != intelclient.StatusUnevaluated || !strings.Contains(string(unevalDiag.Data), "custom runner fatal abort") {
		t.Fatalf("expected unevaluated diagnose for exit_code=1 with 0 clusters: isErr=%v resp=%+v data=%s", isErr, unevalDiag, string(unevalDiag.Data))
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"--scope-dir", mainCanon, "intel", "diagnose", "--log-path", unmatchedLog, "--exit-code", "1"}, &stdout, &stderr); code != 3 {
		t.Fatalf("CLI diagnose exit_code=1 with 0 clusters exit=%d, want 3; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	isErr, oomDiag := mcpCall(13, "aira_diagnose", map[string]any{
		"log_path":      unmatchedLog,
		"exit_code":     137,
		"terminated_by": "oom",
		"scope_dir":     mainCanon,
	})
	if isErr || !oomDiag.OK || !strings.Contains(string(oomDiag.Data), "killed: oom") {
		t.Fatalf("expected killed: oom cluster for terminated_by=oom: isErr=%v resp=%+v data=%s", isErr, oomDiag, string(oomDiag.Data))
	}

	rust195Log := filepath.Join(sockDir, "rust195.log")
	rust195Body := "thread 'webhook::tests::boom' (54321) panicked at src/webhook.rs:2:5:\nAWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY\n"
	if err := os.WriteFile(rust195Log, []byte(rust195Body), 0o644); err != nil {
		t.Fatalf("write rust195.log: %v", err)
	}
	isErr, rust195Diag := mcpCall(14, "aira_diagnose", map[string]any{
		"log_path":  rust195Log,
		"exit_code": 101,
		"scope_dir": mainCanon,
	})
	rust195Data := string(rust195Diag.Data)
	if isErr || !rust195Diag.OK || !strings.Contains(rust195Data, "webhook::tests::boom") || strings.Contains(rust195Data, "wJalrXUtnFEMI") {
		t.Fatalf("Rust 1.95 panic / AWS secret redaction mismatch: isErr=%v resp=%+v data=%s", isErr, rust195Diag, rust195Data)
	}

	isErr, diffUneval := mcpCall(15, "aira_impact", map[string]any{
		"operation": "diff_diagnostics",
		"scope_dir": mainCanon,
	})
	if !isErr || diffUneval.OK || diffUneval.Status != intelclient.StatusUnevaluated {
		t.Fatalf("diff_diagnostics with 0 checkers must be unevaluated: isErr=%v resp=%+v data=%s", isErr, diffUneval, string(diffUneval.Data))
	}

	isErr, preflightMissing := mcpCall(16, "aira_impact", map[string]any{
		"operation": "preflight",
		"targets":   []string{"NoSuchSymbolAnywhere999"},
		"scope_dir": mainCanon,
	})
	if !isErr || preflightMissing.OK || preflightMissing.Code != "E_NOT_FOUND" {
		t.Fatalf("preflight with 0 resolved targets must return E_NOT_FOUND: isErr=%v resp=%+v data=%s", isErr, preflightMissing, string(preflightMissing.Data))
	}

	writeFixtureFile(t, mainRepo, ".env", "AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY\n")
	isErr, envInspect := mcpCall(17, "aira_inspect", map[string]any{
		"target":         ".env",
		"operation":      "outline",
		"include_slices": true,
		"scope_dir":      mainCanon,
	})
	if !isErr || envInspect.OK || strings.Contains(string(envInspect.Data), "wJalrXUtnFEMI") {
		t.Fatalf("inspect on .env must be denied: isErr=%v resp=%+v data=%s", isErr, envInspect, string(envInspect.Data))
	}
}
