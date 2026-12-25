package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/intelclient"
	"aira/internal/runner"
)

func TestConfineWaitCLIFlagsValidation(t *testing.T) {
	cases := []struct {
		argv []string
		want string
	}{
		{[]string{"--wait"}, "requires a value"},
		{[]string{"--wait="}, "requires a value"},
		{[]string{"--wait", "gate", "--list"}, "exactly one of"},
		{[]string{"--wait", "gate", "--status"}, "exactly one of"},
		{[]string{"--wait", "gate", "--slice", "aira.slice"}, "--slice is not valid with --wait"},
		{[]string{"--wait", "gate", "--timeout", "0s"}, "--timeout must be positive"},
		{[]string{"--wait", "gate", "--timeout", "bogus"}, "--timeout"},
		{[]string{"--list", "--diagnose"}, "--diagnose is valid only with --wait"},
		{[]string{"--status", "gate", "--timeout", "10s"}, "valid only with --wait"},
	}
	for _, tc := range cases {
		if _, _, err := parseConfineManagementArgs(tc.argv); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("parseConfineManagementArgs(%v) err=%v, want %q", tc.argv, err, tc.want)
		}
	}

	_, opts, err := parseConfineManagementArgs([]string{"--wait", "gate", "--timeout", "30s", "--diagnose", "--owner", "sess-a"})
	if err != nil {
		t.Fatalf("valid --wait flags failed: %v", err)
	}
	if opts["wait"] != "gate" || opts["timeout"] != "30s" || opts["diagnose"] != "true" || opts["owner"] != "sess-a" {
		t.Fatalf("unexpected parsed options: %+v", opts)
	}
}

func TestConfineWaitWithDiagnoseGracefulWhenIntelAbsentAndPresent(t *testing.T) {
	exitFail := 1
	peak := int64(48 << 20)
	waitPayload := runner.ConfineWaitResult{
		ScopeID:      "CONFINE-gate-55-100@sess-a",
		Name:         "gate",
		Owner:        "sess-a",
		State:        runner.ConfineDetachFinished,
		ExitCode:     &exitFail,
		TerminatedBy: "normal",
		PeakRSSBytes: &peak,
		ElapsedMS:    900,
		LogPath:      "/nonexistent/gate/stderr",
	}

	var capturedReq core.Request
	dispatcher := dispatcherFunc(func(_ context.Context, _ daemon.WorktreeScope, req core.Request) core.Response {
		capturedReq = req
		return core.Response{OK: true, Code: "OK", Data: waitPayload}
	})

	t.Run("diagnose-graceful-unevaluated-when-intel-not-running", func(t *testing.T) {
		origClient := newIntelClient
		newIntelClient = func() *intelclient.Client {
			return &intelclient.Client{SocketPath: filepath.Join(t.TempDir(), "absent.sock"), Timeout: time.Second}
		}
		defer func() { newIntelClient = origClient }()

		var stdout, stderr bytes.Buffer
		exit := RunWithDispatcher([]string{"confine", "--wait", "gate", "--timeout", "10s", "--diagnose", "--owner", "sess-a"}, &stdout, &stderr, dispatcher)
		if exit != 1 {
			t.Fatalf("wait must return the job's exit status even when intel is absent: exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
		}
		if capturedReq.Verb != "confine-wait" || capturedReq.Args["selector"] != "gate" || capturedReq.Args["timeout_ms"] != int64(10000) {
			t.Fatalf("captured request = %+v", capturedReq)
		}
		var got struct {
			ScopeID   string               `json:"scope_id"`
			ExitCode  *int                 `json:"exit_code"`
			Diagnosis intelclient.Response `json:"diagnosis"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal wait output: %v (stdout=%q)", err, stdout.String())
		}
		if got.ScopeID != waitPayload.ScopeID || got.ExitCode == nil || *got.ExitCode != 1 {
			t.Fatalf("unexpected wait result: %+v", got)
		}
		if got.Diagnosis.Status != intelclient.StatusUnevaluated || got.Diagnosis.Code != intelclient.CodeIntelUnavailable {
			t.Fatalf("expected unevaluated diagnosis notice, got %+v", got.Diagnosis)
		}
	})

	t.Run("diagnose-populated-when-intel-running", func(t *testing.T) {
		var diagReq intelclient.Request
		sock := startTestIntelServer(t, func(req intelclient.Request) intelclient.Response {
			diagReq = req
			data, _ := json.Marshal(map[string]any{"clusters": 1})
			return intelclient.Response{
				ProtocolVersion: intelclient.ProtocolVersion,
				RequestID:       req.RequestID,
				OK:              true,
				Status:          intelclient.StatusOK,
				IndexState:      &intelclient.IndexState{Complete: true, Status: intelclient.IndexStatusReady},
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
		exit := RunWithDispatcher([]string{"confine", "--wait", "gate", "--diagnose", "--owner", "sess-a"}, &stdout, &stderr, dispatcher)
		if exit != 1 {
			t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
		}
		if diagReq.Tool != intelclient.ToolDiagnose {
			t.Fatalf("expected aira_diagnose tool, got %q", diagReq.Tool)
		}
		var sentParams struct {
			JobName       string `json:"job_name"`
			LogPath       string `json:"log_path"`
			IncludeSlices *bool  `json:"include_slices"`
			ExitCode      *int   `json:"exit_code"`
			TerminatedBy  string `json:"terminated_by"`
		}
		if err := json.Unmarshal(diagReq.Params, &sentParams); err != nil {
			t.Fatalf("unmarshal diagnose params: %v", err)
		}
		if sentParams.JobName != waitPayload.ScopeID || sentParams.LogPath != "" {
			t.Fatalf("must send exact ScopeID as job_name without single log_path override, got job_name=%q log_path=%q", sentParams.JobName, sentParams.LogPath)
		}
		if sentParams.ExitCode == nil || *sentParams.ExitCode != 1 || sentParams.TerminatedBy != "normal" {
			t.Fatalf("must forward exit_code and terminated_by, got %+v", sentParams)
		}
		var got struct {
			Diagnosis intelclient.Response `json:"diagnosis"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if !got.Diagnosis.OK || got.Diagnosis.Status != intelclient.StatusOK {
			t.Fatalf("expected ok diagnosis, got %+v", got.Diagnosis)
		}
	})

	t.Run("diagnose-human-output-renders-clusters-and-preserves-job-exit-code", func(t *testing.T) {
		exitOOM := 137
		oomPayload := waitPayload
		oomPayload.ExitCode = &exitOOM
		oomPayload.TerminatedBy = "oom"
		oomDispatcher := dispatcherFunc(func(_ context.Context, _ daemon.WorktreeScope, _ core.Request) core.Response {
			return core.Response{OK: true, Code: "OK", Data: oomPayload}
		})

		var gotParams map[string]any
		sock := startTestIntelServer(t, func(req intelclient.Request) intelclient.Response {
			_ = json.Unmarshal(req.Params, &gotParams)
			data, _ := json.Marshal(map[string]any{
				"source":         "job:gate",
				"tool":           "multi:confine,pytest",
				"total_failures": 3,
				"clusters": []map[string]any{
					{
						"id":      "killed",
						"count":   1,
						"summary": "killed: oom (exit 137)",
					},
					{
						"id":          "c1",
						"count":       2,
						"summary":     "tests/test_app.py::test_calc: ZeroDivisionError",
						"file":        "tests/test_app.py",
						"line":        14,
						"callee_file": "src/calc.py",
						"callee_line": 18,
						"rerun_cmd":   "pytest tests/test_app.py::test_calc",
					},
				},
				"warnings": []string{"head+tail truncated"},
			})
			return intelclient.Response{
				ProtocolVersion: intelclient.ProtocolVersion,
				RequestID:       req.RequestID,
				OK:              true,
				Status:          intelclient.StatusOK,
				IndexState:      &intelclient.IndexState{Complete: true, Status: intelclient.IndexStatusReady},
				Data:            data,
				ElapsedMS:       7,
			}
		})
		origClient := newIntelClient
		newIntelClient = func() *intelclient.Client {
			return &intelclient.Client{SocketPath: sock, Timeout: 5 * time.Second}
		}
		defer func() { newIntelClient = origClient }()

		var stdout, stderr bytes.Buffer
		gotExit := runConfineWaitCommand(
			context.Background(),
			map[string]string{"wait": "gate", "diagnose": "true", "owner": "sess-a"},
			false,
			&stdout,
			&stderr,
			oomDispatcher,
		)
		if gotExit != 137 {
			t.Fatalf("human --wait --diagnose must preserve job exit 137, got %d (stdout=%q stderr=%q)", gotExit, stdout.String(), stderr.String())
		}
		if gotParams["terminated_by"] != "oom" || gotParams["job_name"] != oomPayload.ScopeID {
			t.Fatalf("unexpected wire params: %+v", gotParams)
		}
		if _, hasLogPath := gotParams["log_path"]; hasLogPath {
			t.Fatalf("log_path must not be sent when job_name is present: %+v", gotParams)
		}
		rendered := stdout.String()
		for _, want := range []string{
			"confine: diagnose=ok tool=multi:confine,pytest failures=3 clusters=2 elapsed=7ms",
			"confine:   [killed] killed: oom (exit 137)",
			"confine:   [c1] (x2) tests/test_app.py::test_calc: ZeroDivisionError [tests/test_app.py:14 -> src/calc.py:18]",
			"confine:     rerun: pytest tests/test_app.py::test_calc",
			"confine:   warning: head+tail truncated",
		} {
			if !strings.Contains(rendered, want) {
				t.Fatalf("human diagnose output missing %q:\n%s", want, rendered)
			}
		}
	})

	t.Run("diagnose-skipped-on-zero-exit", func(t *testing.T) {
		exitZero := 0
		okPayload := waitPayload
		okPayload.ExitCode = &exitZero
		okDispatcher := dispatcherFunc(func(_ context.Context, _ daemon.WorktreeScope, _ core.Request) core.Response {
			return core.Response{OK: true, Code: "OK", Data: okPayload}
		})
		called := 0
		origClient := newIntelClient
		newIntelClient = func() *intelclient.Client {
			called++
			return &intelclient.Client{SocketPath: filepath.Join(t.TempDir(), "absent.sock"), Timeout: time.Second}
		}
		defer func() { newIntelClient = origClient }()

		var stdout, stderr bytes.Buffer
		exit := RunWithDispatcher([]string{"confine", "--wait", "gate", "--diagnose", "--owner", "sess-a"}, &stdout, &stderr, okDispatcher)
		if exit != 0 {
			t.Fatalf("exit=%d", exit)
		}
		if called != 0 {
			t.Fatalf("diagnose should not be called on exit 0, called=%d", called)
		}
	})

	t.Run("diagnose-human-output-prints-code-and-message-on-error-and-unevaluated", func(t *testing.T) {
		// 1. Unevaluated (daemon absent) in human terminal mode.
		origClient := newIntelClient
		absentSock := filepath.Join(t.TempDir(), "absent.sock")
		newIntelClient = func() *intelclient.Client {
			return &intelclient.Client{SocketPath: absentSock, Timeout: time.Second}
		}
		defer func() { newIntelClient = origClient }()

		var stdout, stderr bytes.Buffer
		gotExit := runConfineWaitCommand(
			context.Background(),
			map[string]string{"wait": "gate", "diagnose": "true", "owner": "sess-a"},
			false,
			&stdout,
			&stderr,
			dispatcher,
		)
		if gotExit != 1 {
			t.Fatalf("human --wait --diagnose on unevaluated must preserve job exit 1, got %d", gotExit)
		}
		if !strings.Contains(stdout.String(), "confine: diagnose=unevaluated code=U_INTEL_UNAVAILABLE (") ||
			!strings.Contains(stdout.String(), absentSock) {
			t.Fatalf("human unevaluated diagnose output missing code/message:\n%s", stdout.String())
		}

		// 2. Error response (e.g. E_NOT_PROJECT outside git or E_INTEL_PROTOCOL) in human terminal mode.
		sock := startTestIntelServer(t, func(req intelclient.Request) intelclient.Response {
			return intelclient.Response{
				ProtocolVersion: intelclient.ProtocolVersion,
				RequestID:       req.RequestID,
				OK:              false,
				Status:          intelclient.StatusError,
				Code:            "E_NOT_PROJECT",
				Message:         "tool aira_diagnose requires non-empty repo_common_dir and worktree_dir",
				ElapsedMS:       3,
			}
		})
		newIntelClient = func() *intelclient.Client {
			return &intelclient.Client{SocketPath: sock, Timeout: 5 * time.Second}
		}

		stdout.Reset()
		stderr.Reset()
		gotExit = runConfineWaitCommand(
			context.Background(),
			map[string]string{"wait": "gate", "diagnose": "true", "owner": "sess-a"},
			false,
			&stdout,
			&stderr,
			dispatcher,
		)
		if gotExit != 1 {
			t.Fatalf("human --wait --diagnose on error must preserve job exit 1, got %d", gotExit)
		}
		const wantErrLine = "confine: diagnose=error code=E_NOT_PROJECT (tool aira_diagnose requires non-empty repo_common_dir and worktree_dir)"
		if !strings.Contains(stdout.String(), wantErrLine) {
			t.Fatalf("human error diagnose output missing %q:\n%s", wantErrLine, stdout.String())
		}
	})
}

// The exit status of `confine --wait` is the waited job's own, so that
// `aira confine --wait gate && merge` cannot merge on a failed gate. 3 is kept
// for every result that does not establish the job's exit code.
//
// verifies: AIRA-416
func TestConfineWaitExitStatusIsTheJobs(t *testing.T) {
	code := func(value int) *int { return &value }
	const unevaluated = 3
	cases := []struct {
		name string
		resp core.Response
		want int
	}{
		{"passed", waitResponse(runner.ConfineDetachFinished, code(0), "normal"), 0},
		{"failed", waitResponse(runner.ConfineDetachFinished, code(2), "normal"), 2},
		{"oom-killed", waitResponse(runner.ConfineDetachFinished, code(137), "oom"), 137},
		{"cancelled-before-run", waitResponse(runner.ConfineDetachFinished, nil, "cancelled"), unevaluated},
		{"never-launched", waitResponse(runner.ConfineDetachFinished, nil, ""), unevaluated},
		{"outcome-unknown", waitResponse(runner.ConfineDetachOutcomeUnknown, nil, ""), unevaluated},
		{"no-state", core.Response{OK: true, Code: "OK", RawData: []byte(`null`)}, unevaluated},
		{"undecodable", core.Response{OK: true, Code: "OK", Data: "not a wait result"}, unevaluated},
		{"wait-timeout", core.Response{Code: daemon.CodeTimeout, Error: daemon.CodeTimeout + ": timed out", Exit: codes.ExitForCode(daemon.CodeTimeout)}, codes.ExitForCode(daemon.CodeTimeout)},
		{"no-such-job", core.Response{Code: runner.CodeConfineNotFound, Error: runner.CodeConfineNotFound + ": none", Exit: 2}, 2},
	}
	for _, tc := range cases {
		dispatcher := dispatcherFunc(func(context.Context, daemon.WorktreeScope, core.Request) core.Response {
			return tc.resp
		})
		for _, renderJSON := range []bool{true, false} {
			var stdout, stderr bytes.Buffer
			got := runConfineWaitCommand(context.Background(), map[string]string{"wait": "gate", "owner": "sess-a"}, renderJSON, &stdout, &stderr, dispatcher)
			if got != tc.want {
				t.Errorf("%s json=%t: exit=%d, want %d (stdout=%q stderr=%q)", tc.name, renderJSON, got, tc.want, stdout.String(), stderr.String())
			}
		}
	}
}

func waitResponse(state runner.ConfineDetachState, exit *int, terminatedBy string) core.Response {
	return core.Response{OK: true, Code: "OK", Data: runner.ConfineWaitResult{
		ScopeID: "CONFINE-gate-55-100@sess-a", Name: "gate", State: state, ExitCode: exit, TerminatedBy: terminatedBy,
	}}
}
