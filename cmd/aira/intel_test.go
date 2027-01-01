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

	"aira/internal/gitcontext"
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
				encoder := json.NewEncoder(c)
				encoder.SetEscapeHTML(false) // as the service writes it
				_ = encoder.Encode(resp)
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
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = gitcontext.ScrubbedEnvironment()
		if out, err := cmd.CombinedOutput(); err != nil {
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
		data, _ := json.Marshal(map[string]any{
			"tool": req.Tool, "worktree": req.WorktreeDir,
			"checks": []intelclient.DoctorCheck{{Name: "daemon", Status: "ok"}},
		})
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
		exit := Run(append(tc.argv, "--json"), &stdout, &stderr)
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
					{Name: "gpu_embed", Status: "not_configured", Detail: "embed_url unset"},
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
	if exit := Run([]string{"intel", "inspect", "--targets", "a.go,b.go", "--targets", "c.go", "--op", "outline", "--scope-dir", repo, "--json"}, &stdout, &stderr); exit != 0 {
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
	for _, want := range []string{"intel doctor: status=ok", "daemon: pid=4242 version=0.2.0", "[ok] daemon:", "[ok] registered_repos:", "[not_configured] gpu_embed:"} {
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

func TestCLIIntelDiagnoseSubdirectoryRelativePathsResolveAgainstCallerCwd(t *testing.T) {
	repo := makeTempGitRepo(t)
	subDir := filepath.Join(repo, "sub")
	deepDir := filepath.Join(subDir, "deep")
	if err := os.MkdirAll(deepDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rootLog := filepath.Join(repo, "out-rev.log")
	subLog := filepath.Join(subDir, "parent.log")
	deepLog := filepath.Join(deepDir, "out-rev.log")
	for p, content := range map[string]string{
		rootLog: "--- FAIL: TestRoot (0.01s)\n",
		subLog:  "--- FAIL: TestSubParent (0.01s)\n",
		deepLog: "--- FAIL: TestSubDeep (0.01s)\n",
	} {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	fakeHome := t.TempDir()
	fakeHomeResolved, err := filepath.EvalSymlinks(fakeHome)
	if err != nil {
		fakeHomeResolved = fakeHome
	}
	t.Setenv("HOME", fakeHomeResolved)
	homeLog := filepath.Join(fakeHomeResolved, "home-fail.log")
	if err := os.WriteFile(homeLog, []byte("--- FAIL: TestHome (0.01s)\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var gotLogPaths []string
	var gotWorktrees []string
	sock := startTestIntelServer(t, func(req intelclient.Request) intelclient.Response {
		var p intelclient.DiagnoseParams
		_ = json.Unmarshal(req.Params, &p)
		mu.Lock()
		gotLogPaths = append(gotLogPaths, p.LogPath)
		gotWorktrees = append(gotWorktrees, req.WorktreeDir)
		mu.Unlock()
		return intelclient.Response{
			ProtocolVersion: intelclient.ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              true,
			Status:          intelclient.StatusOK,
			Data:            json.RawMessage(`{"source":"file","total_failures":1,"clusters":[{"id":"c1","count":1,"summary":"FAIL"}]}`),
			ElapsedMS:       2,
		}
	})
	origClient := newIntelClient
	newIntelClient = func() *intelclient.Client {
		return &intelclient.Client{SocketPath: sock, Timeout: 5 * time.Second}
	}
	defer func() { newIntelClient = origClient }()

	// Stand inside <repo>/sub/deep where BOTH <repo>/out-rev.log and
	// <repo>/sub/deep/out-rev.log exist (exact review repro).
	t.Chdir(deepDir)

	cases := []struct {
		argv        []string
		wantLogPath string
	}{
		{[]string{"intel", "diagnose", "out-rev.log"}, deepLog},
		{[]string{"intel", "diagnose", "./out-rev.log"}, deepLog},
		{[]string{"intel", "diagnose", "../parent.log"}, subLog},
		{[]string{"intel", "diagnose", "../../out-rev.log"}, rootLog},
		{[]string{"intel", "diagnose", "--log-path", "out-rev.log"}, deepLog},
		{[]string{"intel", "diagnose", "~/home-fail.log"}, homeLog},
	}

	for i, tc := range cases {
		var stdout, stderr bytes.Buffer
		if exit := Run(tc.argv, &stdout, &stderr); exit != 0 {
			t.Fatalf("case %d (%v): exit=%d stdout=%q stderr=%q", i, tc.argv, exit, stdout.String(), stderr.String())
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotLogPaths) != len(cases) {
		t.Fatalf("captured %d requests, want %d", len(gotLogPaths), len(cases))
	}
	for i, tc := range cases {
		if gotLogPaths[i] != tc.wantLogPath {
			t.Errorf("case %d (%v): sent log_path=%q, want %q", i, tc.argv, gotLogPaths[i], tc.wantLogPath)
		}
		if gotWorktrees[i] != repo {
			t.Errorf("case %d (%v): worktree_dir=%q, want %q", i, tc.argv, gotWorktrees[i], repo)
		}
	}
}

func TestCLIIntelStatusAndSyncPrintLastSyncErrorInHumanOutput(t *testing.T) {
	repo := makeTempGitRepo(t)
	sock := startTestIntelServer(t, func(req intelclient.Request) intelclient.Response {
		return intelclient.Response{
			ProtocolVersion: intelclient.ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              true,
			Status:          intelclient.StatusOK,
			IndexState: &intelclient.IndexState{
				BaseSHA:       "deadbeef",
				Complete:      true,
				Status:        intelclient.IndexStatusReady,
				Syncing:       true,
				LastSyncError: "E: git cat-file failed",
			},
			ElapsedMS: 4,
		}
	})
	origClient := newIntelClient
	newIntelClient = func() *intelclient.Client {
		return &intelclient.Client{SocketPath: sock, Timeout: 5 * time.Second}
	}
	defer func() { newIntelClient = origClient }()

	for _, runFn := range []struct {
		name string
		call func(stdout, stderr *bytes.Buffer) int
	}{
		{"status", func(out, errBuf *bytes.Buffer) int {
			return runIntelStatus(t.Context(), nil, repo, false, out, errBuf)
		}},
		{"sync", func(out, errBuf *bytes.Buffer) int {
			return runIntelSync(t.Context(), nil, repo, false, out, errBuf)
		}},
	} {
		var stdout, stderr bytes.Buffer
		exit := runFn.call(&stdout, &stderr)
		if exit != 0 {
			t.Fatalf("%s exit=%d stdout=%q stderr=%q", runFn.name, exit, stdout.String(), stderr.String())
		}
		for _, want := range []string{
			"intel: status=ok index=ready syncing=true elapsed=4ms",
			"last_sync_error: E: git cat-file failed",
		} {
			if !strings.Contains(stdout.String(), want) {
				t.Errorf("%s human output missing %q:\n%s", runFn.name, want, stdout.String())
			}
		}
	}
}

func TestCLIIntelDoctorReturnsNonZeroOnErrorCheck(t *testing.T) {
	repo := makeTempGitRepo(t)
	var checks []intelclient.DoctorCheck
	sock := startTestIntelServer(t, func(req intelclient.Request) intelclient.Response {
		data, _ := json.Marshal(intelclient.DoctorResult{
			DaemonPID:  4242,
			Version:    "0.3.0",
			SocketPath: "/run/user/1000/aira/intel.sock",
			Checks:     checks,
		})
		return intelclient.Response{
			ProtocolVersion: intelclient.ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              true,
			Status:          intelclient.StatusOK,
			Data:            data,
			ElapsedMS:       3,
		}
	})
	origClient := newIntelClient
	newIntelClient = func() *intelclient.Client {
		return &intelclient.Client{SocketPath: sock, Timeout: 5 * time.Second}
	}
	defer func() { newIntelClient = origClient }()

	// 1. Error check (e.g. typo in .aira/config) -> non-zero exit in both human and JSON modes.
	checks = []intelclient.DoctorCheck{
		{Name: "daemon", Status: "ok", Detail: "active pid=4242"},
		{Name: "scope.config", Status: "error", Detail: "unknown field `langages`"},
		{Name: "scope.index", Status: "missing", Detail: "not yet built"},
		{Name: "gpu_embed", Status: "not_configured", Detail: "not configured"},
	}

	var stdout, stderr bytes.Buffer
	exitHuman := runIntelDoctor(t.Context(), nil, repo, false, &stdout, &stderr)
	if exitHuman == 0 {
		t.Fatalf("doctor human with [error] check exited 0; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "intel doctor: status=error") ||
		!strings.Contains(stdout.String(), "[error] scope.config: unknown field `langages`") ||
		!strings.Contains(stderr.String(), "scope.config") {
		t.Fatalf("unexpected doctor human error output:\nstdout=%s\nstderr=%s", stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	exitJSON := Run([]string{"intel", "doctor", "--scope-dir", repo, "--json"}, &stdout, &stderr)
	if exitJSON == 0 {
		t.Fatalf("doctor --json with [error] check exited 0; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	var gotResp intelclient.Response
	if err := json.Unmarshal(stdout.Bytes(), &gotResp); err != nil {
		t.Fatalf("decode doctor json: %v (%s)", err, stdout.String())
	}
	if gotResp.OK || gotResp.Status != intelclient.StatusError {
		t.Fatalf("expected ok=false status=error in doctor JSON, got %+v", gotResp)
	}
	if gotResp.Code != "E_INTEL_DOCTOR_FAILED" {
		t.Fatalf("a failed doctor must carry its stable code, got %+v", gotResp)
	}

	// 2. Configured GPU endpoint that is unreachable -> non-zero exit.
	checks = []intelclient.DoctorCheck{
		{Name: "daemon", Status: "ok", Detail: "active pid=4242"},
		{Name: "gpu_embed", Status: "unreachable", Detail: "http://127.0.0.1:18421 unreachable: connection refused"},
	}
	stdout.Reset()
	stderr.Reset()
	if exit := runIntelDoctor(t.Context(), nil, repo, false, &stdout, &stderr); exit == 0 {
		t.Fatalf("doctor with [unreachable] configured GPU check exited 0; stdout=%q", stdout.String())
	}

	// 3. Informational statuses (missing, not_configured, ready) -> exit 0.
	checks = []intelclient.DoctorCheck{
		{Name: "daemon", Status: "ok", Detail: "active pid=4242"},
		{Name: "registry", Status: "missing", Detail: "installs.json not found"},
		{Name: "gpu_embed", Status: "not_configured", Detail: "not configured"},
		{Name: "project:demo", Status: "ready", Detail: "root=/tmp/demo, status=ready"},
	}
	stdout.Reset()
	stderr.Reset()
	if exit := runIntelDoctor(t.Context(), nil, repo, false, &stdout, &stderr); exit != 0 {
		t.Fatalf("doctor with only ok/ready/missing/not_configured checks exited %d; stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}
}

// verifies: AIRA-426. Every status the daemon sends has a decided verdict; one that has none is
// not a pass, and another project's index does not decide this one's exit code.
func TestIntelDoctorVerdictPerCheckStatus(t *testing.T) {
	check := func(name, status string) intelclient.DoctorCheck {
		return intelclient.DoctorCheck{Name: name, Status: status, Detail: "detail of " + status}
	}
	const failed, unevaluated = "E_INTEL_DOCTOR_FAILED", "U_INTEL_UNEVALUATED"
	for _, tc := range []struct {
		name   string
		checks []intelclient.DoctorCheck
		code   string
		exit   int
	}{
		{"ok", []intelclient.DoctorCheck{check("daemon", "ok")}, "", 0},
		{"ready", []intelclient.DoctorCheck{check("scope.index", "ready")}, "", 0},
		{"first build runs", []intelclient.DoctorCheck{check("scope.index", "building")}, "", 0},
		{"usable, last sync failed", []intelclient.DoctorCheck{check("scope.index", "warning")}, "", 0},
		{"index in error", []intelclient.DoctorCheck{check("scope.index", "error")}, failed, 1},
		{"unknown status", []intelclient.DoctorCheck{check("daemon", "ok"), check("gpu", "degraded")}, unevaluated, 3},
		{"empty status", []intelclient.DoctorCheck{check("gpu", "")}, unevaluated, 3},
		{"failure before unknown", []intelclient.DoctorCheck{check("gpu", "degraded"), check("scope.config", "error")}, failed, 1},
		{"no checks", nil, unevaluated, 3},
		{"another project in error", []intelclient.DoctorCheck{check("daemon", "ok"), check("project:other", "error")}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(intelclient.DoctorResult{DaemonPID: 1, Checks: tc.checks})
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			in := intelclient.Response{OK: true, Status: intelclient.StatusOK, Data: data}
			exit := renderIntelDoctorResponse(in, true, &stdout, &stderr)
			var got intelclient.Response
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				t.Fatalf("decode %q: %v", stdout.String(), err)
			}
			if exit != tc.exit || got.Code != tc.code || got.OK != (tc.exit == 0) {
				t.Fatalf("exit=%d code=%q ok=%v, want exit=%d code=%q", exit, got.Code, got.OK, tc.exit, tc.code)
			}
		})
	}
}

// verifies: AIRA-423. A checker that never ran is neither a pass nor a failure.
func TestNormalizeIntelImpactUnevaluatedChecker(t *testing.T) {
	const queued = "checker `ruff` unevaluated: queued"
	for _, tc := range []struct {
		ran  string
		want string
	}{
		{`[]`, intelclient.StatusUnevaluated},
		{`["pyright"]`, intelclient.StatusPartialFactsOnly},
	} {
		got := normalizeIntelImpactResponse(intelclient.Response{
			OK:     true,
			Status: intelclient.StatusOK,
			Data:   json.RawMessage(`{"diagnostics":{"checkers_run":` + tc.ran + `,"checkers":[{"name":"ruff","outcome":"unevaluated","detail":"` + queued + `"}]}}`),
		})
		if got.Status != tc.want || got.Message != queued {
			t.Fatalf("checkers_run=%s: status=%q message=%q, want %q %q", tc.ran, got.Status, got.Message, tc.want, queued)
		}
	}
}

// verifies: AIRA-429
func TestIntelReadPrintsTheReplyAsTheServiceSentIt(t *testing.T) {
	repo := makeTempGitRepo(t)
	var got intelclient.Request
	data := `{"slices":[{"content":"if a < b && c > d {"}],"callers":{"same_pkg":[]},"batch":1}`
	sock := startTestIntelServer(t, func(req intelclient.Request) intelclient.Response {
		got = req
		return intelclient.Response{
			ProtocolVersion: intelclient.ProtocolVersion, RequestID: req.RequestID, OK: true,
			Status: intelclient.StatusOK, Data: json.RawMessage(data), ElapsedMS: 2,
		}
	})
	origClient := newIntelClient
	newIntelClient = func() *intelclient.Client {
		return &intelclient.Client{SocketPath: sock, Timeout: 5 * time.Second}
	}
	defer func() { newIntelClient = origClient }()

	argv := []string{"--scope-dir", repo, "intel", "inspect", "a.go", "--json"}
	var stdout, stderr bytes.Buffer
	if exit := Run(argv, &stdout, &stderr); exit != 0 {
		t.Fatalf("%v: exit=%d stderr=%q", argv, exit, stderr.String())
	}
	if !strings.Contains(stdout.String(), data) {
		t.Errorf("%v: want the data unchanged\n%s", argv, stdout.String())
	}
	var params intelclient.InspectParams
	if err := json.Unmarshal(got.Params, &params); err != nil || params.AsText || params.Operation != "explain" {
		t.Fatalf("want the lists of the default operation: %s", got.Params)
	}
	resp := intelMCPResponse(1, intelclient.Response{OK: true, Status: intelclient.StatusOK, Data: json.RawMessage(data)})
	var result struct {
		Content []struct{ Text string }
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil || len(result.Content) != 1 {
		t.Fatalf("MCP result: %s", resp.Result)
	}
	if !strings.Contains(result.Content[0].Text, data) {
		t.Errorf("MCP text: %s", result.Content[0].Text)
	}
}

// verifies: AIRA-429
func TestIntelHelpStatesTheBudgetLimits(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if exit := Run([]string{"intel", "--help"}, &stdout, &stderr); exit != 0 {
		t.Fatalf("exit=%d stderr=%q", exit, stderr.String())
	}
	if !strings.Contains(stdout.String(), "(default 2000, maximum 8192)") {
		t.Errorf("help: %s", stdout.String())
	}
}

// verifies: AIRA-433
func TestIntelInspectPrintsTextWithoutAnEnvelope(t *testing.T) {
	repo := makeTempGitRepo(t)
	const text = "a.go:3 function run\ndefinition:\n3: func run(a <-chan int) {\n"
	var reply intelclient.Response
	var got intelclient.Request
	sock := startTestIntelServer(t, func(req intelclient.Request) intelclient.Response {
		got = req
		resp := reply
		resp.ProtocolVersion, resp.RequestID = intelclient.ProtocolVersion, req.RequestID
		return resp
	})
	origClient := newIntelClient
	newIntelClient = func() *intelclient.Client {
		return &intelclient.Client{SocketPath: sock, Timeout: 5 * time.Second}
	}
	defer func() { newIntelClient = origClient }()

	const short = "a.go:\nnote: the doc of the file is cut to 1200 characters; `explain` gives all of it\n"
	data, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		t.Fatal(err)
	}
	cut, err := json.Marshal(map[string]string{"text": short})
	if err != nil {
		t.Fatal(err)
	}
	const partial, missing, building = "W_INTEL_PARTIAL_FACTS", "E_NOT_FOUND", "U_INTEL_INDEX_MISSING"
	for _, tc := range []struct {
		reply          intelclient.Response
		exit           int
		stdout, stderr string
	}{
		{intelclient.Response{OK: true, Status: intelclient.StatusOK, Data: data}, 0, text, ""},
		// The text says itself what is cut (see a_cut_doc_is_said_in_the_text in intel-tools).
		{intelclient.Response{OK: true, Status: intelclient.StatusOK, Data: cut, Truncated: true}, 0, short, ""},
		{
			intelclient.Response{OK: true, Status: intelclient.StatusPartialFactsOnly, Code: partial, Message: "late", Data: data},
			0, partial + ": late\n" + text, "",
		},
		{
			intelclient.Response{
				OK: true, Status: intelclient.StatusOK, Data: data,
				IndexState: &intelclient.IndexState{Status: intelclient.IndexStatusReady, LastSyncError: "disk full"},
			},
			0, "note: the last sync of the index failed: disk full\n" + text, "",
		},
		{intelclient.Response{Status: intelclient.StatusError, Code: missing, Message: "no `x`"}, 2, "", missing + ": no `x`\n"},
		{intelclient.Response{Status: intelclient.StatusUnevaluated, Code: building, Message: "no index"}, 3, "", building + ": no index\n"},
		// A service that is older than this command does not know the text.
		{
			intelclient.Response{OK: true, Status: intelclient.StatusOK, Data: json.RawMessage(`{"symbols":[]}`)},
			4, "", "E_INTEL_PROTOCOL: the reply has no text; use --json, or restart aira-intel with the version of this aira\n",
		},
	} {
		reply = tc.reply
		var stdout, stderr bytes.Buffer
		exit := Run([]string{"--scope-dir", repo, "intel", "inspect", "run"}, &stdout, &stderr)
		if exit != tc.exit || stdout.String() != tc.stdout || stderr.String() != tc.stderr {
			t.Errorf("%+v: exit=%d stdout=%q stderr=%q", tc.reply, exit, stdout.String(), stderr.String())
		}
	}
	var params intelclient.InspectParams
	if err := json.Unmarshal(got.Params, &params); err != nil || !params.AsText || params.Operation != "explain" {
		t.Fatalf("want the text of the default operation: %s", got.Params)
	}
	var stdout, stderr bytes.Buffer
	reply = intelclient.Response{OK: true, Status: intelclient.StatusOK, Data: data}
	for _, op := range intelclient.InspectOperations {
		if exit := Run([]string{"--scope-dir", repo, "intel", "inspect", "run", "--op", op}, &stdout, &stderr); exit != 0 {
			t.Errorf("--op %s: exit=%d stderr=%q", op, exit, stderr.String())
		}
	}
	if exit := Run([]string{"--scope-dir", repo, "intel", "inspect", "a.go", "--names", "run"}, &stdout, &stderr); exit != 0 {
		t.Fatalf("--names: exit=%d stderr=%q", exit, stderr.String())
	}
	if err := json.Unmarshal(got.Params, &params); err != nil || params.Operation != "symbol" {
		t.Errorf("names ask for the source: %s", got.Params)
	}
	stderr.Reset()
	if exit := Run([]string{"--scope-dir", repo, "intel", "inspect", "run", "--op", "target"}, &stdout, &stderr); exit != 2 || !strings.HasPrefix(stderr.String(), "E_ARGUMENT_INVALID") {
		t.Errorf("--op target: exit=%d stderr=%q", exit, stderr.String())
	}
}
