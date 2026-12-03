package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/runner"
)

func TestConfineWS3ServiceAllowServicesAndRetryOnOOMValidation(t *testing.T) {
	t.Parallel()
	// Valid combinations.
	for _, argv := range [][]string{
		{"--service", "--", "true"},
		{"--exclusive", "--allow-services", "--", "true"},
		{"--service", "--exclusive", "--allow-services", "--", "true"},
		{"--retry-on-oom", "--", "true"},
	} {
		if _, _, err := parseArgs("confine", argv); err != nil {
			t.Fatalf("parseArgs(%v) unexpectedly failed: %v", argv, err)
		}
	}

	// Refused combinations.
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"allow-services without exclusive", []string{"--allow-services", "--", "true"}},
		{"retry-on-oom with detach", []string{"--retry-on-oom", "--detach", "--", "true"}},
		{"service in management form", []string{"--service", "--list"}},
		{"allow-services in management form", []string{"--allow-services", "--list"}},
		{"retry-on-oom in management form", []string{"--retry-on-oom", "--list"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := parseArgs("confine", tc.argv)
			if err == nil || !strings.HasPrefix(err.Error(), "E_CONFINE_ARGUMENT_INVALID") {
				t.Fatalf("parseArgs(%v) err=%v, want E_CONFINE_ARGUMENT_INVALID", tc.argv, err)
			}
		})
	}
}

func TestConfineWS3FlagsAndEnvTranscribeOntoRequest(t *testing.T) {
	original := runConfined
	t.Cleanup(func() { runConfined = original })

	var seen runner.ConfineRequest
	ran := false
	runConfined = func(_ context.Context, req runner.ConfineRequest) (runner.ConfineResult, error) {
		ran = true
		seen = req
		return runner.ConfineResult{}, nil
	}

	// 1. --service + --exclusive + --allow-services + --retry-on-oom
	t.Setenv(runner.ConfineRetryOnOOMEnv, "")
	if exit := runWithInput([]string{"confine", "--service", "--exclusive", "--allow-services", "--retry-on-oom", "--", "true"},
		io.Discard, io.Discard, strings.NewReader("")); exit != 0 {
		t.Fatalf("exit=%d", exit)
	}
	if !seen.Service || !seen.Exclusive || !seen.AllowServices || !seen.RetryOnOOM {
		t.Fatalf("transcribed flags missing: %+v", seen)
	}

	// 2. AIRA_CONFINE_RETRY_ON_OOM env fallback (1/true vs 0/false/unset/whitespace)
	for _, tc := range []struct {
		env  string
		want bool
	}{
		{"1", true},
		{"true", true},
		{"0", false},
		{"false", false},
		{"   ", false},
	} {
		seen = runner.ConfineRequest{}
		t.Setenv(runner.ConfineRetryOnOOMEnv, tc.env)
		if exit := runWithInput([]string{"confine", "--", "true"}, io.Discard, io.Discard, strings.NewReader("")); exit != 0 {
			t.Fatalf("env=%q exit=%d", tc.env, exit)
		}
		if seen.RetryOnOOM != tc.want {
			t.Fatalf("env=%q RetryOnOOM=%v, want %v", tc.env, seen.RetryOnOOM, tc.want)
		}
	}

	// 3. CLI flag --retry-on-oom wins over env=0 / env=invalid
	for _, env := range []string{"0", "false", "bogus"} {
		seen = runner.ConfineRequest{}
		t.Setenv(runner.ConfineRetryOnOOMEnv, env)
		if exit := runWithInput([]string{"confine", "--retry-on-oom", "--", "true"}, io.Discard, io.Discard, strings.NewReader("")); exit != 0 {
			t.Fatalf("flag over env=%q exit=%d", env, exit)
		}
		if !seen.RetryOnOOM {
			t.Fatalf("flag did not override env=%q", env)
		}
	}

	// 4. Invalid env value refused with E_CONFINE_ARGUMENT_INVALID and does not run
	for _, bad := range []string{"", "yes", "2", "TRUE", "1 "} {
		ran = false
		t.Setenv(runner.ConfineRetryOnOOMEnv, bad)
		var stderr bytes.Buffer
		exit := runWithInput([]string{"confine", "--", "true"}, io.Discard, &stderr, strings.NewReader(""))
		if ran {
			t.Fatalf("%s=%q launched the job", runner.ConfineRetryOnOOMEnv, bad)
		}
		if want := codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID"); exit != want {
			t.Fatalf("env=%q exit=%d, want %d; stderr=%s", bad, exit, want, stderr.String())
		}
		if !strings.Contains(stderr.String(), "E_CONFINE_ARGUMENT_INVALID") {
			t.Fatalf("env=%q stderr=%q missing error code", bad, stderr.String())
		}
	}
}

func TestConfineListRendersServiceAndAutoResizedMarkers(t *testing.T) {
	pid := 1234
	reserve := int64(512 << 20)
	payload, err := json.Marshal(runner.ConfineListResult{
		Verdict: "pass",
		Scopes: []runner.ConfineRecord{
			{
				Name: "svc", Owner: "s1", SupervisorPID: &pid, ScopeID: "CONFINE-svc-1234-a",
				ReserveBytes: &reserve, Service: true, AutoResized: true,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	exit := dispatchConfineManagementRequest(context.Background(), core.Request{Verb: "confine-list"}, false, &stdout, &stderr,
		dispatcherFunc(func(context.Context, daemon.WorktreeScope, core.Request) core.Response {
			return core.Response{OK: true, Code: "OK", RawData: payload}
		}))
	if exit != 0 {
		t.Fatalf("exit=%d stderr=%s", exit, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "svc (service)") || !strings.Contains(out, "536870912 auto") {
		t.Fatalf("list output missing service/auto markers:\n%s", out)
	}
}
