package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
		if exit != 0 {
			t.Fatalf("wait should succeed even when intel is absent: exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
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
		if exit != 0 {
			t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
		}
		if diagReq.Tool != intelclient.ToolDiagnose {
			t.Fatalf("expected aira_diagnose tool, got %q", diagReq.Tool)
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
}
