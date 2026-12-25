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
		{[]string{"--scope-dir", repo, "intel", "inspect", "--targets", "a.go,b.go", "--targets", "c.go", "--op", "outline"}, intelclient.ToolInspect},
		{[]string{"--scope-dir", repo, "intel", "docs", "--op", "ledger", "--ids", "VR-207,BL-10"}, intelclient.ToolDocs},
		{[]string{"--scope-dir", repo, "intel", "docs", "--op", "map"}, intelclient.ToolDocs},
		{[]string{"--scope-dir", repo, "intel", "impact", "--op", "preflight", "--targets", "a.go,b.go", "--base", "master"}, intelclient.ToolImpact},
		{[]string{"--scope-dir", repo, "intel", "diagnose", "--job-name", "merge-gate", "--slices"}, intelclient.ToolDiagnose},
		{[]string{"--scope-dir", repo, "intel", "scout", "how does admission work", "--max-tokens", "500"}, intelclient.ToolScout},
		{[]string{"--scope-dir", repo, "intel", "status"}, intelclient.ToolHealth},
		{[]string{"--scope-dir", repo, "intel", "sync", "--force"}, intelclient.ToolSync},
		{[]string{"--scope-dir", repo, "intel", "sync", "--scip", "index.scip"}, intelclient.ToolIndex},
		{[]string{"intel", "embed", "--scope", "all", "--force", "--batch-size", "32", "--scope-dir", repo}, intelclient.ToolEmbed},
		{[]string{"intel", "metrics", "--since-hours", "168", "--scope-dir", repo}, intelclient.ToolMetrics},
		{[]string{"intel", "doctor", "--scope-dir", repo}, intelclient.ToolDoctor},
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
	if exit := Run([]string{"intel", "--help"}, &stdout, &stderr); exit != 0 ||
		!strings.Contains(stdout.String(), "inspect") ||
		!strings.Contains(stdout.String(), "embed") ||
		!strings.Contains(stdout.String(), "metrics") ||
		!strings.Contains(stdout.String(), "doctor") ||
		!strings.Contains(stdout.String(), "--targets") ||
		!strings.Contains(stdout.String(), "map") {
		t.Fatalf("intel --help exit=%d stdout=%q", exit, stdout.String())
	}

	// Batch cap (>16 targets) rejected with exit 2.
	tooMany := make([]string, intelclient.MaxInspectBatch+1)
	for i := range tooMany {
		tooMany[i] = "f" + strings.Repeat("x", i+1) + ".go"
	}
	stdout.Reset()
	stderr.Reset()
	if exit := Run([]string{"intel", "inspect", "--targets", strings.Join(tooMany, ",")}, &stdout, &stderr); exit != 2 {
		t.Fatalf(">16 targets exit=%d, want 2; stderr=%q", exit, stderr.String())
	}

	// Invalid embed flags rejected with exit 2.
	stdout.Reset()
	stderr.Reset()
	if exit := Run([]string{"intel", "embed", "--scope", "bogus"}, &stdout, &stderr); exit != 2 {
		t.Fatalf("invalid embed scope exit=%d, want 2", exit)
	}
	stdout.Reset()
	stderr.Reset()
	if exit := Run([]string{"intel", "embed", "--batch-size", "0"}, &stdout, &stderr); exit != 2 {
		t.Fatalf("zero batch-size exit=%d, want 2", exit)
	}

	// Invalid metrics / doctor flags rejected with exit 2.
	stdout.Reset()
	stderr.Reset()
	if exit := Run([]string{"intel", "metrics", "--since-hours", "0"}, &stdout, &stderr); exit != 2 {
		t.Fatalf("zero since-hours exit=%d, want 2", exit)
	}
	stdout.Reset()
	stderr.Reset()
	if exit := Run([]string{"intel", "doctor", "unexpected"}, &stdout, &stderr); exit != 2 {
		t.Fatalf("doctor extra arg exit=%d, want 2", exit)
	}
}

func TestCLIIntelV2WireParamsAndDoctorFormatting(t *testing.T) {
	repo := makeTempGitRepo(t)
	var mu sync.Mutex
	var gotReqs []intelclient.Request
	sock := startTestIntelServer(t, func(req intelclient.Request) intelclient.Response {
		mu.Lock()
		gotReqs = append(gotReqs, req)
		mu.Unlock()
		var data json.RawMessage
		if req.Tool == intelclient.ToolDoctor {
			data, _ = json.Marshal(intelclient.DoctorResult{
				DaemonPID:  4242,
				Version:    "0.2.0",
				SocketPath: "/run/user/1000/aira/intel.sock",
				Checks: []intelclient.DoctorCheck{
					{Name: "daemon", Status: "ok", Detail: "active pid=4242"},
					{Name: "registered_repos", Status: "ok", Detail: "4 repos healthy"},
					{Name: "gpu_embed", Status: "unevaluated", Detail: "embed_url unset"},
				},
			})
		}
		return intelclient.Response{
			ProtocolVersion: intelclient.ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              true,
			Status:          intelclient.StatusOK,
			Data:            data,
			ElapsedMS:       5,
		}
	})
	origClient := newIntelClient
	newIntelClient = func() *intelclient.Client {
		return &intelclient.Client{SocketPath: sock, Timeout: 5 * time.Second}
	}
	defer func() { newIntelClient = origClient }()

	var stdout, stderr bytes.Buffer
	if exit := Run([]string{"intel", "inspect", "--targets", "a.go,b.go", "--targets", "c.go", "--op", "outline", "--scope-dir", repo}, &stdout, &stderr); exit != 0 {
		t.Fatalf("batch inspect exit=%d stderr=%q", exit, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if exit := Run([]string{"intel", "embed", "--scope", "docs", "--force", "--batch-size", "64", "--scope-dir", repo}, &stdout, &stderr); exit != 0 {
		t.Fatalf("embed exit=%d stderr=%q", exit, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if exit := Run([]string{"intel", "metrics", "--since-hours", "24", "--scope-dir", repo}, &stdout, &stderr); exit != 0 {
		t.Fatalf("metrics exit=%d stderr=%q", exit, stderr.String())
	}

	mu.Lock()
	if len(gotReqs) != 3 {
		mu.Unlock()
		t.Fatalf("got %d requests, want 3", len(gotReqs))
	}
	var ip intelclient.InspectParams
	if err := json.Unmarshal(gotReqs[0].Params, &ip); err != nil {
		mu.Unlock()
		t.Fatal(err)
	}
	if ip.Target != "" || strings.Join(ip.Targets, ",") != "a.go,b.go,c.go" || ip.Operation != "outline" {
		mu.Unlock()
		t.Fatalf("unexpected batch InspectParams: %+v", ip)
	}
	var ep intelclient.EmbedParams
	if err := json.Unmarshal(gotReqs[1].Params, &ep); err != nil {
		mu.Unlock()
		t.Fatal(err)
	}
	if ep.Scope != "docs" || !ep.Force || ep.BatchSize == nil || *ep.BatchSize != 64 {
		mu.Unlock()
		t.Fatalf("unexpected EmbedParams: %+v", ep)
	}
	var mp intelclient.MetricsParams
	if err := json.Unmarshal(gotReqs[2].Params, &mp); err != nil {
		mu.Unlock()
		t.Fatal(err)
	}
	if mp.SinceHours == nil || *mp.SinceHours != 24 {
		mu.Unlock()
		t.Fatalf("unexpected MetricsParams: %+v", mp)
	}
	mu.Unlock()

	// Human rendering of doctor output prints daemon + checks cleanly.
	stdout.Reset()
	stderr.Reset()
	exit := runIntelDoctor(t.Context(), nil, repo, false, &stdout, &stderr)
	if exit != 0 {
		t.Fatalf("doctor human exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}
	for _, want := range []string{"intel doctor: status=ok", "daemon: pid=4242 version=0.2.0", "[ok] daemon:", "[ok] registered_repos:", "[unevaluated] gpu_embed:"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("doctor human output missing %q:\n%s", want, stdout.String())
		}
	}

	// Daemon down -> graceful unevaluated exit 3 in both human and JSON modes.
	newIntelClient = func() *intelclient.Client {
		return &intelclient.Client{SocketPath: filepath.Join(t.TempDir(), "missing.sock"), Timeout: time.Second}
	}
	stdout.Reset()
	stderr.Reset()
	if exit := runIntelDoctor(t.Context(), nil, repo, false, &stdout, &stderr); exit != 3 || !strings.Contains(stdout.String(), "status=unevaluated") || !strings.Contains(stderr.String(), "aira-intel") {
		t.Fatalf("doctor down human: exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if exit := Run([]string{"intel", "doctor", "--scope-dir", repo}, &stdout, &stderr); exit != 3 || !strings.Contains(stdout.String(), `"status": "unevaluated"`) {
		t.Fatalf("doctor down json: exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}
}

func TestCLIIntelDiagnosePreservesJobNameAndForwardsDetachExitStatus(t *testing.T) {
	repo := makeTempGitRepo(t)
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	// Write a terminal detached confine record with BOTH stdout and stderr captures.
	scopeID := "CONFINE-pytest-suite-42-99@local"
	recDir := filepath.Join(stateHome, "aira", "confine", scopeID)
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outLog := filepath.Join(recDir, "stdout")
	errLog := filepath.Join(recDir, "stderr")
	if err := os.WriteFile(outLog, []byte("FAILED tests/test_x.py::test_y\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(errLog, []byte("1 warning\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recJSON := map[string]any{
		"schema":      1,
		"scope_id":    scopeID,
		"name":        "pytest-suite",
		"terminal":    true,
		"exit":        137,
		"stdout_path": outLog,
		"stderr_path": errLog,
		"status": map[string]any{
			"terminated_by": "oom",
		},
	}
	rawRec, _ := json.Marshal(recJSON)
	if err := os.WriteFile(filepath.Join(recDir, "record.json"), rawRec, 0o600); err != nil {
		t.Fatal(err)
	}

	var gotParams map[string]any
	sock := startTestIntelServer(t, func(req intelclient.Request) intelclient.Response {
		_ = json.Unmarshal(req.Params, &gotParams)
		data, _ := json.Marshal(map[string]any{
			"source":         "job:pytest-suite",
			"total_failures": 0,
			"clusters":       []any{},
			"warnings":       []string{"U_INTEL_UNEVALUATED: process exited with code 137"},
		})
		return intelclient.Response{
			ProtocolVersion: intelclient.ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              true,
			Status:          intelclient.StatusOK,
			Data:            data,
			ElapsedMS:       4,
		}
	})
	origClient := newIntelClient
	newIntelClient = func() *intelclient.Client {
		return &intelclient.Client{SocketPath: sock, Timeout: 5 * time.Second}
	}
	defer func() { newIntelClient = origClient }()

	var stdout, stderr bytes.Buffer
	exit := Run([]string{"--scope-dir", repo, "intel", "diagnose", "pytest-suite"}, &stdout, &stderr)
	if exit != 3 {
		t.Fatalf("expected exit 3 (unevaluated) on 0 clusters for failed job, got %d (stdout=%q stderr=%q)", exit, stdout.String(), stderr.String())
	}
	if gotParams["job_name"] != "pytest-suite" {
		t.Fatalf("expected job_name=pytest-suite, got %+v", gotParams)
	}
	if _, hasLogPath := gotParams["log_path"]; hasLogPath {
		t.Fatalf("runIntelDiagnose must NOT replace job_name with StderrPath, got %+v", gotParams)
	}
	if gotParams["exit_code"] != float64(137) || gotParams["terminated_by"] != "oom" {
		t.Fatalf("expected exit_code=137 and terminated_by=oom forwarded from detach record, got %+v", gotParams)
	}
}
