package intelclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"aira/internal/gitcontext"
)

func shortSocketPath(t *testing.T) string {
	t.Helper()
	// Unix domain socket paths are capped at ~104 bytes; keep them short.
	dir, err := os.MkdirTemp("", "aira-ic-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "intel.sock")
}

func startFakeIntelServer(t *testing.T, sock string, handler func(Request) Response) {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sock, err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req Request
				if err := json.Unmarshal(line, &req); err != nil {
					return
				}
				resp := handler(req)
				encoded, err := json.Marshal(resp)
				if err != nil {
					return
				}
				_, _ = c.Write(append(encoded, '\n'))
			}(conn)
		}
	}()
}

func TestDefaultSocketPathPrecedence(t *testing.T) {
	t.Setenv(EnvSocketPath, "/custom/intel.sock")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	t.Setenv("XDG_STATE_HOME", "/state/home")
	if got := DefaultSocketPath(); got != "/custom/intel.sock" {
		t.Fatalf("override = %q", got)
	}

	t.Setenv(EnvSocketPath, "")
	if got := DefaultSocketPath(); got != "/run/user/1000/aira/intel.sock" {
		t.Fatalf("xdg runtime = %q", got)
	}

	t.Setenv("XDG_RUNTIME_DIR", "")
	if got := DefaultSocketPath(); got != "/state/home/aira/intel.sock" {
		t.Fatalf("xdg state = %q", got)
	}
}

func TestReadOnlyGitEnvDisablesOptionalLocksAndTerminalPrompt(t *testing.T) {
	t.Setenv("GIT_DIR", "/decoy/.git")
	env := readOnlyGitEnv()
	var hasNoLocks, hasNoPrompt bool
	for _, entry := range env {
		if strings.HasPrefix(entry, "GIT_DIR=") {
			t.Fatalf("readOnlyGitEnv kept GIT_DIR: %q", entry)
		}
		if entry == "GIT_OPTIONAL_LOCKS=0" {
			hasNoLocks = true
		}
		if entry == "GIT_TERMINAL_PROMPT=0" {
			hasNoPrompt = true
		}
	}
	if !hasNoLocks || !hasNoPrompt {
		t.Fatalf("readOnlyGitEnv missing defaults: locks=%v prompt=%v", hasNoLocks, hasNoPrompt)
	}
}

func TestClientRoundTripAndConcurrency(t *testing.T) {
	sock := shortSocketPath(t)
	startFakeIntelServer(t, sock, func(req Request) Response {
		if req.ProtocolVersion != ProtocolVersion {
			t.Errorf("protocol_version = %d", req.ProtocolVersion)
		}
		data, _ := json.Marshal(map[string]any{
			"tool":            req.Tool,
			"worktree_dir":    req.WorktreeDir,
			"repo_common_dir": req.RepoCommonDir,
		})
		return Response{
			ProtocolVersion: ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              true,
			Status:          StatusOK,
			IndexState:      &IndexState{BaseSHA: "abc123", OverlayFiles: 2, Complete: true, Status: IndexStatusReady},
			Data:            data,
			ElapsedMS:       4,
		}
	})

	client := &Client{SocketPath: sock, Timeout: 5 * time.Second}
	scope := RepoScope{RepoCommonDir: "/repo/.git", WorktreeDir: "/repo-wt"}
	budget := uint32(500)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp := client.Inspect(context.Background(), scope, InspectParams{
				Target:       "cmd/aira/mcp.go",
				Operation:    "outline",
				BudgetTokens: &budget,
			})
			if !resp.OK || resp.Status != StatusOK {
				t.Errorf("unexpected response: %+v", resp)
				return
			}
			if resp.IndexState == nil || !resp.IndexState.Complete || resp.IndexState.OverlayFiles != 2 {
				t.Errorf("unexpected index_state: %+v", resp.IndexState)
			}
		}()
	}
	wg.Wait()
}

func TestClientTriStateHonestyWhenUnavailableOrTimedOut(t *testing.T) {
	t.Run("missing-socket-returns-unevaluated", func(t *testing.T) {
		sock := filepath.Join(t.TempDir(), "absent.sock")
		client := &Client{SocketPath: sock, Timeout: time.Second}
		resp := client.Health(context.Background(), RepoScope{})
		if resp.OK {
			t.Fatalf("expected OK=false when socket missing, got %+v", resp)
		}
		if resp.Status != StatusUnevaluated {
			t.Fatalf("status = %q, want %q", resp.Status, StatusUnevaluated)
		}
		if resp.Code != CodeIntelUnavailable {
			t.Fatalf("code = %q, want %q", resp.Code, CodeIntelUnavailable)
		}
		if !strings.Contains(resp.Message, sock) {
			t.Fatalf("message should name socket %q: %q", sock, resp.Message)
		}
	})

	t.Run("timeout-returns-unevaluated-timeout", func(t *testing.T) {
		sock := shortSocketPath(t)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		accepted := make(chan net.Conn, 1)
		go func() {
			c, err := ln.Accept()
			if err == nil {
				accepted <- c
			}
		}()
		defer func() {
			select {
			case c := <-accepted:
				_ = c.Close()
			default:
			}
		}()

		client := &Client{SocketPath: sock, Timeout: 80 * time.Millisecond}
		resp := client.Ping(context.Background(), RepoScope{})
		if resp.OK || resp.Status != StatusUnevaluated || resp.Code != CodeIntelTimeout {
			t.Fatalf("expected timeout unevaluated, got %+v", resp)
		}
	})

	t.Run("protocol-version-mismatch-returns-error", func(t *testing.T) {
		sock := shortSocketPath(t)
		startFakeIntelServer(t, sock, func(req Request) Response {
			return Response{ProtocolVersion: 99, RequestID: req.RequestID, OK: true, Status: StatusOK}
		})
		client := &Client{SocketPath: sock, Timeout: time.Second}
		resp := client.Ping(context.Background(), RepoScope{})
		if resp.OK || resp.Status != StatusError || resp.Code != CodeIntelProtocol {
			t.Fatalf("expected protocol mismatch error, got %+v", resp)
		}
	})
}

func TestClientAutoStartHook(t *testing.T) {
	t.Run("auto-start-launches-and-succeeds", func(t *testing.T) {
		sock := shortSocketPath(t)
		started := 0
		client := &Client{
			SocketPath: sock,
			Timeout:    2 * time.Second,
			AutoStart:  true,
			StartServer: func(_ context.Context, path string) error {
				started++
				startFakeIntelServer(t, path, func(req Request) Response {
					return Response{ProtocolVersion: ProtocolVersion, RequestID: req.RequestID, OK: true, Status: StatusOK}
				})
				return nil
			},
		}
		resp := client.Health(context.Background(), RepoScope{})
		if started != 1 || !resp.OK || resp.Status != StatusOK {
			t.Fatalf("started=%d resp=%+v", started, resp)
		}
	})

	t.Run("auto-start-failure-returns-unevaluated", func(t *testing.T) {
		sock := filepath.Join(t.TempDir(), "absent.sock")
		client := &Client{
			SocketPath: sock,
			Timeout:    time.Second,
			AutoStart:  true,
			StartServer: func(_ context.Context, _ string) error {
				return errors.New("binary missing")
			},
		}
		resp := client.Health(context.Background(), RepoScope{})
		if resp.OK || resp.Status != StatusUnevaluated || resp.Code != CodeIntelUnavailable {
			t.Fatalf("expected unevaluated on start failure, got %+v", resp)
		}
	})
}

func TestResolveRepoScopeForLinkedWorktree(t *testing.T) {
	base := t.TempDir()
	mainRepo := filepath.Join(base, "main")
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = gitcontext.ScrubbedEnvironment()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	runGit(mainRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(mainRepo, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(mainRepo, "add", "a.go")
	runGit(mainRepo, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-qm", "init")

	wtDir := filepath.Join(base, "wt-feature")
	runGit(mainRepo, "worktree", "add", "-q", "-b", "feat-x", wtDir)

	mainResolved, _ := filepath.EvalSymlinks(mainRepo)
	wtResolved, _ := filepath.EvalSymlinks(wtDir)

	scope, err := ResolveRepoScope(context.Background(), wtDir, "")
	if err != nil {
		t.Fatalf("ResolveRepoScope(scopeDir): %v", err)
	}
	gotWT, _ := filepath.EvalSymlinks(scope.WorktreeDir)
	gotCommon, _ := filepath.EvalSymlinks(scope.RepoCommonDir)
	if gotWT != wtResolved {
		t.Fatalf("worktree = %q, want %q", gotWT, wtResolved)
	}
	if gotCommon != filepath.Join(mainResolved, ".git") {
		t.Fatalf("common = %q, want %q", gotCommon, filepath.Join(mainResolved, ".git"))
	}

	// Target file path resolution without explicit scopeDir resolves the file's enclosing worktree.
	targetFile := filepath.Join(wtDir, "a.go")
	scopeFromTarget, err := ResolveRepoScope(context.Background(), "", targetFile)
	if err != nil {
		t.Fatalf("ResolveRepoScope(targetPath): %v", err)
	}
	gotWT2, _ := filepath.EvalSymlinks(scopeFromTarget.WorktreeDir)
	if gotWT2 != wtResolved {
		t.Fatalf("target worktree = %q, want %q", gotWT2, wtResolved)
	}
}

func TestClientV2WireParamsAndTools(t *testing.T) {
	sock := shortSocketPath(t)
	var mu sync.Mutex
	var got []Request
	startFakeIntelServer(t, sock, func(req Request) Response {
		mu.Lock()
		got = append(got, req)
		mu.Unlock()
		return Response{
			ProtocolVersion: ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              true,
			Status:          StatusOK,
			ElapsedMS:       1,
		}
	})

	client := &Client{SocketPath: sock, Timeout: 5 * time.Second}
	scope := RepoScope{RepoCommonDir: "/repo/.git", WorktreeDir: "/repo"}

	batchSize := uint32(32)
	sinceHours := uint64(168)
	if resp := client.Inspect(context.Background(), scope, InspectParams{
		Targets:   []string{"a.go", "b.go"},
		Operation: "outline",
	}); !resp.OK {
		t.Fatalf("batch inspect failed: %+v", resp)
	}
	if resp := client.Docs(context.Background(), scope, DocsParams{Operation: "map"}); !resp.OK {
		t.Fatalf("docs map failed: %+v", resp)
	}
	if resp := client.Embed(context.Background(), scope, EmbedParams{
		Scope:     "all",
		Force:     true,
		BatchSize: &batchSize,
	}); !resp.OK {
		t.Fatalf("embed failed: %+v", resp)
	}
	if resp := client.Metrics(context.Background(), scope, MetricsParams{SinceHours: &sinceHours}); !resp.OK {
		t.Fatalf("metrics failed: %+v", resp)
	}
	if resp := client.Doctor(context.Background(), scope); !resp.OK {
		t.Fatalf("doctor failed: %+v", resp)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 5 {
		t.Fatalf("captured %d requests, want 5", len(got))
	}
	if got[0].Tool != ToolInspect || !strings.Contains(string(got[0].Params), `"targets":["a.go","b.go"]`) || strings.Contains(string(got[0].Params), `"target":`) {
		t.Fatalf("inspect batch wire = %s %s", got[0].Tool, string(got[0].Params))
	}
	if got[1].Tool != ToolDocs || !strings.Contains(string(got[1].Params), `"operation":"map"`) {
		t.Fatalf("docs map wire = %s %s", got[1].Tool, string(got[1].Params))
	}
	if got[2].Tool != ToolEmbed || !strings.Contains(string(got[2].Params), `"scope":"all"`) || !strings.Contains(string(got[2].Params), `"force":true`) || !strings.Contains(string(got[2].Params), `"batch_size":32`) {
		t.Fatalf("embed wire = %s %s", got[2].Tool, string(got[2].Params))
	}
	if got[3].Tool != ToolMetrics || !strings.Contains(string(got[3].Params), `"since_hours":168`) {
		t.Fatalf("metrics wire = %s %s", got[3].Tool, string(got[3].Params))
	}
	if got[4].Tool != ToolDoctor || string(got[4].Params) != "{}" {
		t.Fatalf("doctor wire = %s %s", got[4].Tool, string(got[4].Params))
	}
}

func TestCanonicalizePathTildeRelativeBaseDirSymlinksAndErrors(t *testing.T) {
	tmp := t.TempDir()
	tmpResolved, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	fakeHome := filepath.Join(tmpResolved, "home-user")
	baseDir := filepath.Join(tmpResolved, "workspace", "sub")
	if err := os.MkdirAll(filepath.Join(fakeHome, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	// 1. Empty / whitespace path fails closed with E_ARGUMENT_INVALID.
	if _, err := CanonicalizePath("   ", baseDir); err == nil || !strings.Contains(err.Error(), CodeIntelArgumentInvalid) {
		t.Fatalf("expected E_ARGUMENT_INVALID on blank path, got %v", err)
	}

	// 2. `~` and `~/...` expand against HOME regardless of baseDir.
	gotHome, err := CanonicalizePath("~", baseDir)
	if err != nil || gotHome != fakeHome {
		t.Fatalf("CanonicalizePath(~) = %q, %v; want %q", gotHome, err, fakeHome)
	}
	gotTildeFile, err := CanonicalizePath("~/logs/../logs/run.log", baseDir)
	if err != nil || gotTildeFile != filepath.Join(fakeHome, "logs", "run.log") {
		t.Fatalf("CanonicalizePath(~/...) = %q, %v", gotTildeFile, err)
	}

	// 3. Relative path resolves against explicit baseDir (`scope_dir` / caller cwd) and cleans `..`.
	gotRel, err := CanonicalizePath("../docs/GUIDE.md", baseDir)
	wantRel := filepath.Join(tmpResolved, "workspace", "docs", "GUIDE.md")
	if err != nil || gotRel != wantRel {
		t.Fatalf("CanonicalizePath(relative, baseDir) = %q, %v; want %q", gotRel, err, wantRel)
	}

	// 4. Relative path with empty baseDir resolves against caller cwd.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cwdResolved, _ := filepath.EvalSymlinks(cwd)
	gotCwdRel, err := CanonicalizePath("client.go", "")
	if err != nil || gotCwdRel != filepath.Join(cwdResolved, "client.go") {
		t.Fatalf("CanonicalizePath(relative, empty) = %q, %v; want %q", gotCwdRel, err, filepath.Join(cwdResolved, "client.go"))
	}

	// 5. Symlinked ancestor directory resolves to physical path even when leaf file doesn't exist yet.
	symLinkDir := filepath.Join(tmpResolved, "sym-workspace")
	if err := os.Symlink(filepath.Join(tmpResolved, "workspace"), symLinkDir); err != nil {
		t.Fatal(err)
	}
	gotSymLeaf, err := CanonicalizePath("nonexistent/future.go", filepath.Join(symLinkDir, "sub"))
	wantSymLeaf := filepath.Join(baseDir, "nonexistent", "future.go")
	if err != nil || gotSymLeaf != wantSymLeaf {
		t.Fatalf("CanonicalizePath(symlinked base) = %q, %v; want %q", gotSymLeaf, err, wantSymLeaf)
	}
}

func TestClientCanonicalizesWirePathsFromSubdirectoryAndTildeWithoutCorruptingSymbols(t *testing.T) {
	tmp := t.TempDir()
	tmpResolved, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	fakeHome := filepath.Join(tmpResolved, "home")
	repoRoot := filepath.Join(fakeHome, "repo")
	subDir := filepath.Join(repoRoot, "cmd", "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoRoot, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoRoot}, args...)...)
		cmd.Env = gitcontext.ScrubbedEnvironment()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	runGit("init", "-q")
	localFile := filepath.Join(subDir, "handler.go")
	if err := os.WriteFile(localFile, []byte("package sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-qm", "init")

	// ResolveRepoScope with `~/repo` expands tilde cleanly.
	tildeScope, err := ResolveRepoScope(context.Background(), "~/repo", "")
	if err != nil {
		t.Fatalf("ResolveRepoScope(~/repo): %v", err)
	}
	if tildeScope.WorktreeDir != repoRoot {
		t.Fatalf("WorktreeDir = %q, want %q", tildeScope.WorktreeDir, repoRoot)
	}

	sock := shortSocketPath(t)
	var mu sync.Mutex
	var got []Request
	startFakeIntelServer(t, sock, func(req Request) Response {
		mu.Lock()
		got = append(got, req)
		mu.Unlock()
		return Response{ProtocolVersion: ProtocolVersion, RequestID: req.RequestID, OK: true, Status: StatusOK}
	})
	client := &Client{SocketPath: sock, Timeout: DefaultTimeout}

	// Simulate CLI caller standing inside subdirectory `repo/cmd/sub` (no explicit scopeDir).
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(subDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	subScope, err := ResolveRepoScope(context.Background(), "", "handler.go")
	if err != nil {
		t.Fatalf("ResolveRepoScope from subdir: %v", err)
	}
	if subScope.WorktreeDir != repoRoot {
		t.Fatalf("subScope.WorktreeDir = %q, want %q", subScope.WorktreeDir, repoRoot)
	}

	// 1. Inspect local filename in subdir -> canonicalized to `/.../repo/cmd/sub/handler.go`!
	_ = client.Inspect(context.Background(), subScope, InspectParams{Target: "handler.go", Operation: "outline"})
	// 2. Inspect bare symbol name & natural-language query -> preserved verbatim (NOT turned into paths)!
	_ = client.Inspect(context.Background(), subScope, InspectParams{
		Target:    "webhook signature",
		Targets:   []string{"compute_score", "intel_server::IntelServer", "./handler.go::Serve"},
		Operation: "explain",
	})
	// 3. Docs, Impact, Diagnose (`~/...`), and Sync (`--scip ./index.scip`) all send canonical absolute paths!
	_ = client.Docs(context.Background(), subScope, DocsParams{Operation: "toc", Path: "../../docs/GUIDE.md"})
	_ = client.Impact(context.Background(), subScope, ImpactParams{Operation: "query_structured", Path: "../affected.toml", Selector: "suites"})
	_ = client.Diagnose(context.Background(), tildeScope, DiagnoseParams{LogPath: "~/tmp/pytest.log"})
	_ = client.Sync(context.Background(), subScope, SyncParams{SCIPPath: "./index.scip"})

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 6 {
		t.Fatalf("got %d requests, want 6", len(got))
	}

	var p0, p1 InspectParams
	_ = json.Unmarshal(got[0].Params, &p0)
	if p0.Target != localFile {
		t.Fatalf("subdir inspect target = %q, want %q", p0.Target, localFile)
	}
	_ = json.Unmarshal(got[1].Params, &p1)
	if p1.Target != "webhook signature" ||
		p1.Targets[0] != "compute_score" ||
		p1.Targets[1] != "intel_server::IntelServer" ||
		p1.Targets[2] != localFile+"::Serve" {
		t.Fatalf("symbol preservation / file::sym mismatch: %+v", p1)
	}

	var dp DocsParams
	_ = json.Unmarshal(got[2].Params, &dp)
	if dp.Path != filepath.Join(repoRoot, "docs", "GUIDE.md") {
		t.Fatalf("docs path = %q, want %q", dp.Path, filepath.Join(repoRoot, "docs", "GUIDE.md"))
	}

	var imp ImpactParams
	_ = json.Unmarshal(got[3].Params, &imp)
	if imp.Path != filepath.Join(repoRoot, "cmd", "affected.toml") {
		t.Fatalf("impact path = %q, want %q", imp.Path, filepath.Join(repoRoot, "cmd", "affected.toml"))
	}

	var diag DiagnoseParams
	_ = json.Unmarshal(got[4].Params, &diag)
	if diag.LogPath != filepath.Join(fakeHome, "tmp", "pytest.log") {
		t.Fatalf("diagnose log_path = %q, want %q", diag.LogPath, filepath.Join(fakeHome, "tmp", "pytest.log"))
	}

	var sp SyncParams
	_ = json.Unmarshal(got[5].Params, &sp)
	if got[5].Tool != ToolIndex || sp.SCIPPath != filepath.Join(subDir, "index.scip") {
		t.Fatalf("sync scip_path = (%s, %q), want (%s, %q)", got[5].Tool, sp.SCIPPath, ToolIndex, filepath.Join(subDir, "index.scip"))
	}

	// Verify long-job timeout selection: 15s for fast reads, 5m for sync/index/embed, custom small timeout respected.
	defaultClient := NewClient()
	if got := defaultClient.timeoutFor(Request{Tool: ToolInspect}); got != DefaultTimeout {
		t.Fatalf("inspect timeout = %v, want %v", got, DefaultTimeout)
	}
	for _, longTool := range []string{ToolSync, ToolIndex, ToolEmbed} {
		if got := defaultClient.timeoutFor(Request{Tool: longTool}); got != DefaultLongJobTimeout {
			t.Fatalf("%s timeout = %v, want %v", longTool, got, DefaultLongJobTimeout)
		}
		if got := client.timeoutFor(Request{Tool: longTool}); got != DefaultLongJobTimeout {
			t.Fatalf("15s-client %s timeout = %v, want %v", longTool, got, DefaultLongJobTimeout)
		}
	}
	// verifies: AIRA-423. Checkers can wait minutes for `aira confine` admission.
	for op, want := range map[string]time.Duration{"diff_diagnostics": DefaultLongJobTimeout, "preflight": DefaultTimeout} {
		req := Request{Tool: ToolImpact, Params: json.RawMessage(`{"operation":"` + op + `"}`)}
		if got := defaultClient.timeoutFor(req); got != want {
			t.Fatalf("impact %s timeout = %v, want %v", op, got, want)
		}
	}
	shortClient := &Client{Timeout: 80 * time.Millisecond}
	if got := shortClient.timeoutFor(Request{Tool: ToolSync}); got != 80*time.Millisecond {
		t.Fatalf("short test client sync timeout = %v, want 80ms", got)
	}
}

func TestClientSubdirRepoRelativeFallbackDirCollisionMidPathDotDotAndCrossRepoTarget(t *testing.T) {
	tmp := t.TempDir()
	tmpResolved, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	repoA := filepath.Join(tmpResolved, "repo-a")
	repoB := filepath.Join(tmpResolved, "repo-b")
	subInternal := filepath.Join(repoB, "internal")
	subStoreDir := filepath.Join(subInternal, "store")
	docsDevDir := filepath.Join(repoB, "docs", "dev")
	airaDir := filepath.Join(repoB, ".aira")
	cmdAiraDir := filepath.Join(repoB, "cmd", "aira")
	for _, d := range []string{repoA, subStoreDir, docsDevDir, airaDir, cmdAiraDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	initRepo := func(dir string) {
		t.Helper()
		for _, args := range [][]string{
			{"init", "-q"},
			{"-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "--allow-empty", "-qm", "init"},
		} {
			cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
			cmd.Env = gitcontext.ScrubbedEnvironment()
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
		}
	}
	initRepo(repoA)
	initRepo(repoB)

	styleGuide := filepath.Join(docsDevDir, "docs-style-guide.md")
	airaCfg := filepath.Join(airaDir, "config")
	intelGo := filepath.Join(cmdAiraDir, "intel.go")
	repoBMod := filepath.Join(repoB, "go.mod")
	for p, body := range map[string]string{
		styleGuide: "# Style\n",
		airaCfg:    "{}\n",
		intelGo:    "package main\n",
		repoBMod:   "module repob\n",
	} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	sock := shortSocketPath(t)
	var mu sync.Mutex
	var got []Request
	startFakeIntelServer(t, sock, func(req Request) Response {
		mu.Lock()
		got = append(got, req)
		mu.Unlock()
		return Response{ProtocolVersion: ProtocolVersion, RequestID: req.RequestID, OK: true, Status: StatusOK}
	})
	client := &Client{SocketPath: sock, Timeout: DefaultTimeout}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	// Counterexamples 1 & 2: Standing in `<repoB>/internal` (where `internal/store` is a directory!).
	if err := os.Chdir(subInternal); err != nil {
		t.Fatal(err)
	}
	internalScope, err := ResolveRepoScope(context.Background(), "", "")
	if err != nil {
		t.Fatalf("ResolveRepoScope in internal: %v", err)
	}

	// 1a. Repo-root-relative Docs.Path & Impact.Path from a subdirectory must fall back to WorktreeDir!
	_ = client.Docs(context.Background(), internalScope, DocsParams{Operation: "toc", Path: "docs/dev/docs-style-guide.md"})
	_ = client.Impact(context.Background(), internalScope, ImpactParams{Operation: "query_structured", Path: ".aira/config", Selector: "intel"})

	// 1b. Directory-name collision (`internal/store` is a dir): `Inspect(Target: "store")` MUST stay `"store"` (symbol lookup)!
	//     And `Foo.Bar` MUST stay `"Foo.Bar"`.
	_ = client.Inspect(context.Background(), internalScope, InspectParams{
		Target:    "store",
		Targets:   []string{"Foo.Bar"},
		Operation: "explain",
	})

	// 1c. Mid-path `..` in `Inspect` (`cmd/aira/../aira/intel.go`) from repo root / scope_dir MUST be collapsed!
	rootScope, err := ResolveRepoScope(context.Background(), repoB, "")
	if err != nil {
		t.Fatalf("ResolveRepoScope(repoB): %v", err)
	}
	_ = client.Inspect(context.Background(), rootScope, InspectParams{
		Target:    "cmd/aira/../aira/intel.go",
		Targets:   []string{"cmd/aira/../aira/intel.go:12-40"},
		Operation: "outline",
	})

	// 1d. Standing in external `repoA` while targeting a file in `repoB` (`scopeDir == ""`) MUST NOT leak `repoA` into `inWorktreeDir`!
	if err := os.Chdir(repoA); err != nil {
		t.Fatal(err)
	}
	crossScope, err := ResolveRepoScope(context.Background(), "", intelGo)
	if err != nil {
		t.Fatalf("ResolveRepoScope cross-repo target: %v", err)
	}
	if crossScope.WorktreeDir != repoB {
		t.Fatalf("crossScope.WorktreeDir = %q, want %q", crossScope.WorktreeDir, repoB)
	}
	_ = client.Docs(context.Background(), crossScope, DocsParams{Operation: "toc", Path: "docs/dev/docs-style-guide.md"})
	_ = client.Impact(context.Background(), crossScope, ImpactParams{Operation: "preflight", Targets: []string{"go.mod", "cmd/aira/../aira/intel.go"}})

	// 1e. DiagnoseParams v1.2 `exit_code` and `terminated_by` wire serialization.
	exitCode := 137
	_ = client.Diagnose(context.Background(), rootScope, DiagnoseParams{
		JobName:      "oom-job",
		ExitCode:     &exitCode,
		TerminatedBy: "oom",
	})

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 7 {
		t.Fatalf("got %d requests, want 7", len(got))
	}

	var dp0 DocsParams
	_ = json.Unmarshal(got[0].Params, &dp0)
	if dp0.Path != styleGuide {
		t.Fatalf("subdir repo-relative Docs.Path = %q, want %q", dp0.Path, styleGuide)
	}

	var imp1 ImpactParams
	_ = json.Unmarshal(got[1].Params, &imp1)
	if imp1.Path != airaCfg {
		t.Fatalf("subdir repo-relative Impact.Path = %q, want %q", imp1.Path, airaCfg)
	}

	var insp2 InspectParams
	_ = json.Unmarshal(got[2].Params, &insp2)
	if insp2.Target != "store" || len(insp2.Targets) != 1 || insp2.Targets[0] != "Foo.Bar" {
		t.Fatalf("directory collision / symbol target corrupted: %+v", insp2)
	}

	var insp3 InspectParams
	_ = json.Unmarshal(got[3].Params, &insp3)
	if insp3.Target != intelGo {
		t.Fatalf("mid-path .. Target = %q, want %q", insp3.Target, intelGo)
	}
	if len(insp3.Targets) != 1 || insp3.Targets[0] != intelGo+":12-40" {
		t.Fatalf("lines of a file = %v, want %s:12-40", insp3.Targets, intelGo)
	}

	var dp4 DocsParams
	_ = json.Unmarshal(got[4].Params, &dp4)
	if dp4.Path != styleGuide {
		t.Fatalf("cross-repo Docs.Path leaked external cwd: got %q, want %q", dp4.Path, styleGuide)
	}

	var imp5 ImpactParams
	_ = json.Unmarshal(got[5].Params, &imp5)
	if len(imp5.Targets) != 2 || imp5.Targets[0] != "go.mod" || imp5.Targets[1] != intelGo {
		t.Fatalf("cross-repo Impact.Targets = %v, want [go.mod %s]", imp5.Targets, intelGo)
	}

	var diag6 DiagnoseParams
	_ = json.Unmarshal(got[6].Params, &diag6)
	if diag6.ExitCode == nil || *diag6.ExitCode != 137 || diag6.TerminatedBy != "oom" {
		t.Fatalf("DiagnoseParams v1.2 wire mismatch: %+v", diag6)
	}
}

// verifies: AIRA-429
func TestClientReportsNoIndexStateItDidNotReceive(t *testing.T) {
	garbage := func(line string) func(t *testing.T) *Client {
		return func(t *testing.T) *Client {
			sock := shortSocketPath(t)
			ln, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			go func() {
				for {
					conn, err := ln.Accept()
					if err != nil {
						return
					}
					buf := make([]byte, 64<<10)
					_, _ = conn.Read(buf)
					if line == "" { // never answer
						t.Cleanup(func() { _ = conn.Close() })
						continue
					}
					_, _ = conn.Write([]byte(line))
					_ = conn.Close()
				}
			}()
			return &Client{SocketPath: sock, Timeout: 150 * time.Millisecond}
		}
	}
	for _, tc := range []struct {
		name, code string
		client     func(t *testing.T) *Client
	}{
		{"no socket", CodeIntelUnavailable, func(t *testing.T) *Client {
			return &Client{SocketPath: filepath.Join(t.TempDir(), "absent.sock"), Timeout: time.Second}
		}},
		{"start fails", CodeIntelUnavailable, func(t *testing.T) *Client {
			return &Client{
				SocketPath: filepath.Join(t.TempDir(), "absent.sock"), Timeout: time.Second, AutoStart: true,
				StartServer: func(context.Context, string) error { return errors.New("no binary") },
			}
		}},
		{"connect times out", CodeIntelTimeout, func(t *testing.T) *Client {
			return &Client{SocketPath: "unused", Timeout: 20 * time.Millisecond,
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				}}
		}},
		{"no answer", CodeIntelTimeout, garbage("")},
		{"not JSON", CodeIntelProtocol, garbage("nonsense\n")},
		{"other version", CodeIntelProtocol, garbage(`{"protocol_version":99}` + "\n")},
		{"other request", CodeIntelProtocol, garbage(`{"protocol_version":1,"request_id":"x"}` + "\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := tc.client(t).Ping(context.Background(), RepoScope{})
			if resp.OK || resp.IndexState != nil {
				t.Fatalf("index_state must be left out: %+v %+v", resp, resp.IndexState)
			}
			if resp.Code != tc.code {
				t.Fatalf("code = %q (%s), want %q", resp.Code, resp.Message, tc.code)
			}
			if tc.code == CodeIntelTimeout && !strings.Contains(resp.Message, " ms") {
				t.Fatalf("message must say how long the call took: %q", resp.Message)
			}
		})
	}
}

// verifies: AIRA-429
func TestClientSendsTheTimeItWaits(t *testing.T) {
	sock := shortSocketPath(t)
	got := make(chan uint64, 2)
	startFakeIntelServer(t, sock, func(req Request) Response {
		got <- req.TimeoutMS
		return Response{ProtocolVersion: ProtocolVersion, RequestID: req.RequestID, OK: true, Status: StatusOK}
	})
	client := &Client{SocketPath: sock, Timeout: 9 * time.Second}
	client.Ping(context.Background(), RepoScope{})
	if ms := <-got; ms < 5_000 || ms > 9_000 {
		t.Fatalf("timeout_ms = %d, want at most the client timeout", ms)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client.Ping(ctx, RepoScope{})
	if ms := <-got; ms < 1_000 || ms > 3_000 {
		t.Fatalf("timeout_ms = %d, want at most the deadline of the caller", ms)
	}
}

// The usage texts print these limits, and the service applies its own copy.
// verifies: AIRA-429
func TestBudgetLimitsMatchTheService(t *testing.T) {
	src, err := os.ReadFile("../../rust/aira-intel/crates/intel-proto/src/budget.rs")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]int{"DEFAULT_BUDGET_TOKENS": DefaultBudgetTokens, "MAX_BUDGET_TOKENS": MaxBudgetTokens} {
		m := regexp.MustCompile(`pub const ` + name + `: u32 = ([0-9_]+);`).FindSubmatch(src)
		if m == nil {
			t.Fatalf("%s not found", name)
		}
		if got := strings.ReplaceAll(string(m[1]), "_", ""); got != strconv.Itoa(want) {
			t.Errorf("%s = %s in the service, %d here", name, got, want)
		}
	}
}
