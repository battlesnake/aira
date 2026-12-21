package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aira/internal/intelclient"
)

func startTestIntelServer(t *testing.T, handler func(intelclient.Request) intelclient.Response) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "aira-intel-cli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "intel.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen %s: %v", sock, err)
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
				var req intelclient.Request
				if err := json.Unmarshal(line, &req); err != nil {
					return
				}
				resp := handler(req)
				encoded, _ := json.Marshal(resp)
				_, _ = c.Write(append(encoded, '\n'))
			}(conn)
		}
	}()
	return sock
}

func makeTempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, argv := range [][]string{
		{"git", "-C", dir, "init", "-q"},
		{"git", "-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "--allow-empty", "-qm", "init"},
	} {
		if out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v: %s", argv, err, out)
		}
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return dir
	}
	return resolved
}

func TestCLIIntelSubcommandsRoundTrip(t *testing.T) {
	repo := makeTempGitRepo(t)
	var mu sync.Mutex
	var gotReqs []intelclient.Request
	sock := startTestIntelServer(t, func(req intelclient.Request) intelclient.Response {
		mu.Lock()
		gotReqs = append(gotReqs, req)
		mu.Unlock()
		data, _ := json.Marshal(map[string]any{"tool": req.Tool, "worktree": req.WorktreeDir})
		return intelclient.Response{
			ProtocolVersion: intelclient.ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              true,
			Status:          intelclient.StatusOK,
			IndexState:      &intelclient.IndexState{BaseSHA: "deadbeef", Complete: true, Status: intelclient.IndexStatusReady},
			Data:            data,
			ElapsedMS:       2,
		}
	})
	origClient := newIntelClient
	newIntelClient = func() *intelclient.Client {
		return &intelclient.Client{SocketPath: sock, Timeout: 5 * time.Second}
	}
	defer func() { newIntelClient = origClient }()

	cases := []struct {
		argv     []string
		wantTool string
	}{
		{[]string{"--scope-dir", repo, "intel", "inspect", "cmd/aira/mcp.go", "--op", "outline", "--budget", "400"}, intelclient.ToolInspect},
		{[]string{"--scope-dir", repo, "intel", "docs", "--op", "ledger", "--ids", "VR-207,BL-10"}, intelclient.ToolDocs},
		{[]string{"--scope-dir", repo, "intel", "impact", "--op", "preflight", "--targets", "a.go,b.go", "--base", "master"}, intelclient.ToolImpact},
		{[]string{"--scope-dir", repo, "intel", "diagnose", "--job-name", "merge-gate", "--slices"}, intelclient.ToolDiagnose},
		{[]string{"--scope-dir", repo, "intel", "scout", "how does admission work", "--max-tokens", "500"}, intelclient.ToolScout},
		{[]string{"--scope-dir", repo, "intel", "status"}, intelclient.ToolHealth},
		{[]string{"--scope-dir", repo, "intel", "sync", "--force"}, intelclient.ToolSync},
		{[]string{"--scope-dir", repo, "intel", "sync", "--scip", "index.scip"}, intelclient.ToolIndex},
	}

	for _, tc := range cases {
		var stdout, stderr bytes.Buffer
		exit := Run(tc.argv, &stdout, &stderr)
		if exit != 0 {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", tc.argv, exit, stdout.String(), stderr.String())
		}
		var resp intelclient.Response
		if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
			t.Fatalf("%v: decode response: %v (stdout=%q)", tc.argv, err, stdout.String())
		}
		if !resp.OK || resp.Status != intelclient.StatusOK {
			t.Fatalf("%v: resp=%+v", tc.argv, resp)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotReqs) != len(cases) {
		t.Fatalf("captured %d requests, want %d", len(gotReqs), len(cases))
	}
	for i, tc := range cases {
		if gotReqs[i].Tool != tc.wantTool {
			t.Fatalf("case %d tool=%q, want %q", i, gotReqs[i].Tool, tc.wantTool)
		}
		gotWT, _ := filepath.EvalSymlinks(gotReqs[i].WorktreeDir)
		if gotWT != repo {
			t.Fatalf("case %d worktree=%q, want %q", i, gotWT, repo)
		}
	}
}

func TestCLIIntelUnavailableReturnsUnevaluatedExit3(t *testing.T) {
	repo := makeTempGitRepo(t)
	origClient := newIntelClient
	newIntelClient = func() *intelclient.Client {
		return &intelclient.Client{SocketPath: filepath.Join(t.TempDir(), "missing.sock"), Timeout: time.Second}
	}
	defer func() { newIntelClient = origClient }()

	var stdout, stderr bytes.Buffer
	exit := Run([]string{"--scope-dir", repo, "intel", "status"}, &stdout, &stderr)
	if exit != 3 {
		t.Fatalf("exit=%d, want 3 (unevaluated); stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}
	var resp intelclient.Response
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.OK || resp.Status != intelclient.StatusUnevaluated || resp.Code != intelclient.CodeIntelUnavailable {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestCLIIntelInvalidArgsExit2(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if exit := Run([]string{"intel", "bogus"}, &stdout, &stderr); exit != 2 {
		t.Fatalf("bogus subcmd exit=%d, want 2", exit)
	}
	stdout.Reset()
	stderr.Reset()
	if exit := Run([]string{"intel", "inspect"}, &stdout, &stderr); exit != 2 {
		t.Fatalf("missing inspect target exit=%d, want 2", exit)
	}
	stdout.Reset()
	stderr.Reset()
	if exit := Run([]string{"intel", "diagnose"}, &stdout, &stderr); exit != 2 {
		t.Fatalf("missing diagnose target exit=%d, want 2", exit)
	}
	stdout.Reset()
	stderr.Reset()
	if exit := Run([]string{"intel", "--help"}, &stdout, &stderr); exit != 0 || !strings.Contains(stdout.String(), "inspect") {
		t.Fatalf("intel --help exit=%d stdout=%q", exit, stdout.String())
	}
}
