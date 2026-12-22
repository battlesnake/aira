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
	"strings"
	"sync"
	"testing"
	"time"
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
