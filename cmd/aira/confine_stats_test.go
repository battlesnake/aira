package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/runner"
)

func TestBothConfineStatsSpellingsReachManagementDispatch(t *testing.T) {
	var seen []core.Request
	sample := runner.ConfineStatsResult{
		Verdict: "ok",
		Scope:   "all",
		By:      "command",
		Totals:  runner.ConfineStatsTotals{TotalRuns: 2, LaunchedRuns: 2, CleanRuns: 2},
		Groups: []runner.ConfineStatsGroupRow{
			{Key: "go test", Runs: 2, Launched: 2},
		},
		TotalRows: 1,
		Returned:  1,
	}
	fake := dispatcherFunc(func(_ context.Context, _ daemon.WorktreeScope, req core.Request) core.Response {
		seen = append(seen, req)
		return core.Response{
			OK:   true,
			Code: "OK",
			Data: sample,
		}
	})

	for _, argv := range [][]string{
		{"confine", "--stats", "--all", "--by", "command", "--limit", "5"},
		{"confine-stats", "--all", "--by", "command", "--limit", "5"},
	} {
		var out, errBuf bytes.Buffer
		exit := runWithInputDispatcher(argv, &out, &errBuf, strings.NewReader(""), fake)
		if exit != 0 {
			t.Fatalf("argv=%v exit=%d stderr=%q stdout=%q", argv, exit, errBuf.String(), out.String())
		}
		var envelope struct {
			OK   bool                      `json:"ok"`
			Data runner.ConfineStatsResult `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &envelope); err != nil || !envelope.OK || envelope.Data.Totals.TotalRuns != 2 {
			t.Fatalf("argv=%v unexpected JSON output=%q err=%v", argv, out.String(), err)
		}
	}
	if len(seen) != 2 || seen[0].Verb != "confine-stats" || seen[1].Verb != "confine-stats" {
		t.Fatalf("expected 2 confine-stats requests, got %+v", seen)
	}

	var textOut, textErr bytes.Buffer
	exit := renderConfineStatsResponse(core.Response{OK: true, Code: "OK", Data: sample}, &textOut, &textErr)
	if exit != 0 || !strings.Contains(textOut.String(), "go test") {
		t.Fatalf("renderConfineStatsResponse exit=%d out=%q err=%q", exit, textOut.String(), textErr.String())
	}
}

func TestConfineLaunchAttributionAndQuietOptionParsing(t *testing.T) {
	target, opts, err := parseConfineArgs([]string{"--label", "unit", "--ticket", "AIRA-383", "--phase", "build", "--quiet", "--", "go", "test", "./..."})
	if err != nil {
		t.Fatalf("parseConfineArgs: %v", err)
	}
	if len(target) != 3 || opts["label"] != "unit" || opts["ticket"] != "AIRA-383" || opts["phase"] != "build" || opts["quiet"] != "true" {
		t.Fatalf("target=%v opts=%v", target, opts)
	}

	if _, _, err := parseConfineArgs([]string{"--label", "   ", "--", "true"}); err == nil {
		t.Fatal("expected empty --label to be rejected")
	}
}

func TestConfineStatsInvalidArgsFailClosedWhenDaemonUnreachable(t *testing.T) {
	disp := &daemonDispatcher{
		paths: daemon.Paths{SocketPath: t.TempDir() + "/missing.sock"},
	}

	// Control: valid flags against unreachable daemon return Exit 3 UNEVALUATED.
	validResp := disp.dispatchConfineManagementOnce(context.Background(), core.Request{
		Verb: "confine-stats",
		Args: map[string]any{"owner": "sess-1", "all": true, "by": "command", "limit": "5"},
	})
	if validResp.Exit != 3 || validResp.Code != "UNEVALUATED" {
		t.Fatalf("valid confine-stats on unreachable daemon = %+v, want Exit=3 UNEVALUATED", validResp)
	}

	// Invalid --by, --since, and --limit must exit 2 with E_CONFINE_ARGUMENT_INVALID even when daemon is down!
	for _, badArgs := range []map[string]any{
		{"owner": "sess-1", "all": true, "by": "bogus"},
		{"owner": "sess-1", "all": true, "since": "not-a-duration"},
		{"owner": "sess-1", "all": true, "limit": "-1"},
	} {
		resp := disp.dispatchConfineManagementOnce(context.Background(), core.Request{
			Verb: "confine-stats",
			Args: badArgs,
		})
		if resp.OK || resp.Exit != 2 || resp.Code != "E_CONFINE_ARGUMENT_INVALID" {
			t.Fatalf("bad args %v on unreachable daemon = %+v, want Exit=2 E_CONFINE_ARGUMENT_INVALID", badArgs, resp)
		}
	}
}

// verifies: AIRA-434 — both spellings of `confine --sessions` send the one
// project-less request with no slice; the text form shows the session, harness,
// repository and full owner; bad and foreign options are refused before anything
// is sent; an unreachable daemon is unevaluated, never "no sessions".
func TestConfineSessionsCLI(t *testing.T) {
	var seen []core.Request
	fake := dispatcherFunc(func(_ context.Context, _ daemon.WorktreeScope, request core.Request) core.Response {
		seen = append(seen, request)
		return core.Response{OK: true, Code: "OK", Data: runner.ConfineSessionsResult{Verdict: "pass"}}
	})
	for _, argv := range [][]string{{"confine", "--sessions", "--since", "7d"}, {"confine-sessions", "--since", "7d"}} {
		var out, errBuf bytes.Buffer
		if exit := runWithInputDispatcher(argv, &out, &errBuf, strings.NewReader(""), fake); exit != 0 {
			t.Fatalf("%v: exit %d %q", argv, exit, errBuf.String())
		}
	}
	for _, request := range seen {
		if _, slice := request.Args["slice"]; request.Verb != "confine-sessions" || request.Args["since"] != "7d" || slice {
			t.Fatalf("sent %+v", request)
		}
	}
	for _, argv := range [][]string{{"confine", "--sessions", "--since", "soon"}, {"confine", "--sessions", "--slice", "x.slice"}, {"confine", "--sessions", "--list"}, {"confine", "--list", "--since", "7d"}, {"confine-sessions", "extra"}} {
		var out, errBuf bytes.Buffer
		if exit := runWithInputDispatcher(argv, &out, &errBuf, strings.NewReader(""), fake); exit != 2 {
			t.Errorf("%v: exit %d, want 2", argv, exit)
		}
	}
	if len(seen) != 2 {
		t.Fatalf("%d requests sent, want 2", len(seen))
	}
	now := time.UnixMilli(1_800_000_000_000)
	var out bytes.Buffer
	exit := renderConfineSessionsResponse(core.Response{OK: true, Data: runner.ConfineSessionsResult{Verdict: "pass", Sessions: []runner.ConfineSession{{
		Owner: "cc-1a2b3c4d-0000-4000-8000-000000000001", SessionName: "deploy-main", LastEndedMS: now.UnixMilli() - 3*3_600_000,
		Repos: []runner.ConfineSessionRepo{{Repo: "aaaaaaaaaaaaaaaa", RepoName: "aira"}, {Repo: "bbbbbbbbbbbbbbbb"}}}}}}, now, &out, &out)
	if want := "SESSION      HARNESS  REPOSITORY  LAST JOB  OWNER\ndeploy-main  claude   aira +1     3h ago    cc-1a2b3c4d-0000-4000-8000-000000000001\n"; exit != 0 || out.String() != want {
		t.Fatalf("exit %d\n%q\nwant\n%q", exit, out.String(), want)
	}
	down := &daemonDispatcher{paths: daemon.Paths{SocketPath: t.TempDir() + "/missing.sock"}}
	if response := down.dispatchConfineManagementOnce(context.Background(), core.Request{Verb: "confine-sessions", Args: map[string]any{"owner": "me"}}); response.Exit != 3 || response.Code != "UNEVALUATED" {
		t.Fatalf("daemon down: %+v", response)
	}
}

// verifies: AIRA-442 — both spellings send the window; a window that is none of the
// three, another management flag beside it and a slice are refused before anything
// is sent; an unread history says so and exits 3. Mutation: the flag missing from
// the "exactly one" check.
func TestConfineTrendsCLI(t *testing.T) {
	var seen []core.Request
	fake := dispatcherFunc(func(_ context.Context, _ daemon.WorktreeScope, request core.Request) core.Response {
		seen = append(seen, request)
		return core.Response{OK: true, Code: "UNEVALUATED", Exit: 3, Data: runner.ConfineTrendsResult{Verdict: "unevaluated", Reason: "too slow"}}
	})
	for _, argv := range [][]string{{"confine", "--trends", "--since", "7d"}, {"confine-trends", "--since", "7d"}} {
		var out, errBuf bytes.Buffer
		if exit := runWithInputDispatcher(argv, &out, &errBuf, strings.NewReader(""), fake); exit != 3 {
			t.Fatalf("%v: exit %d %q %q", argv, exit, out.String(), errBuf.String())
		}
	}
	for _, argv := range [][]string{{"confine", "--trends", "--since", "2h"}, {"confine", "--trends", "--slice", "x.slice"}, {"confine", "--trends", "--list"}, {"confine-trends", "extra"}} {
		var out, errBuf bytes.Buffer
		if exit := runWithInputDispatcher(argv, &out, &errBuf, strings.NewReader(""), fake); exit != 2 {
			t.Errorf("%v: exit %d, want 2", argv, exit)
		}
	}
	if len(seen) != 2 {
		t.Fatalf("%d requests sent, want 2", len(seen))
	}
	for _, request := range seen {
		if _, slice := request.Args["slice"]; request.Verb != "confine-trends" || request.Args["since"] != "7d" || slice {
			t.Fatalf("sent %+v", request)
		}
	}
	down := &daemonDispatcher{paths: daemon.Paths{SocketPath: t.TempDir() + "/missing.sock"}}
	response := down.dispatchConfineManagementOnce(context.Background(), core.Request{Verb: "confine-trends", Args: map[string]any{"owner": "me"}})
	var out bytes.Buffer
	if exit := renderConfineTrendsResponse(response, &out, &out); exit != 3 || !strings.HasPrefix(out.String(), "confine trends: unevaluated: the daemon is unreachable") {
		t.Fatalf("daemon down: exit %d %q", exit, out.String())
	}
	out.Reset()
	if exit := renderConfineTrendsResponse(core.Response{OK: true, Data: syntheticTrends("24h")}, &out, &out); exit != 0 || !strings.Contains(out.String(), "waited for CPU slots") {
		t.Fatalf("exit %d\n%s", exit, out.String())
	}
}

// verifies: AIRA-449 — the text face of `confine --stats` prints "-" (never 0.0s) for a
// CPU sum with no reading, and every partial CPU sum, on the totals, worker and group
// lines alike, with the count of rows it leaves out; a narrowed worker block prints as
// unevaluated with its reason.
func TestConfineStatsTextFaceMarksEveryPartialCPUSum(t *testing.T) {
	ms := func(v int64) *int64 { return &v }
	reply := runner.ConfineStatsResult{Verdict: "ok", Scope: "all", By: "command",
		Totals: runner.ConfineStatsTotals{TotalRuns: 3, LaunchedRuns: 3, TotalCPUMS: ms(3500), CPUUnevaluatedRuns: 2},
		Workers: &runner.ConfineStatsWorkers{Verdict: "ok", Admissions: 3, TotalWaitMS: 13000, P50WaitMS: ms(2000), P95WaitMS: ms(10000),
			Recorded: 3, CPUMS: ms(4500), CPUUnevaluated: 1},
		Groups: []runner.ConfineStatsGroupRow{
			{Key: "fam-a", Runs: 2, Launched: 2, TotalCPUMS: ms(3500), CPUUnevaluatedRuns: 1, Workers: 3, WorkerCPUMS: ms(12000), WorkerCPUUnevaluated: 1},
			{Key: "fam-b", Runs: 1, Launched: 1, CPUUnevaluatedRuns: 1},
			{Key: "fam-c", Runs: 1, Launched: 1, TotalCPUMS: ms(0), Workers: 2, WorkerCPUUnevaluated: 2},
		}, TotalRows: 3, Returned: 3}
	var out bytes.Buffer
	if exit := renderConfineStatsResponse(core.Response{OK: true, Data: reply}, &out, &out); exit != 0 {
		t.Fatalf("exit=%d\n%s", exit, out.String())
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("got %d lines, want 6:\n%s", len(lines), out.String())
	}
	fields := func(line string) string { return strings.Join(strings.Fields(line), " ") }
	for i, want := range map[int]string{
		1: "cpu: 3.5s (unevaluated for 2 runs)",
		2: "workers: admissions=3 wait p50=2s p95=10s total=13s; ended=3 cpu=4.5s (unevaluated for 1 ended)",
	} {
		if got := fields(lines[i]); got != want {
			t.Fatalf("line %d = %q, want %q", i, got, want)
		}
	}
	for i, suffix := range map[int]string{
		3: "cpu=3.5s (unevaluated for 1 runs) workers=3 worker-cpu=12.0s (unevaluated for 1 workers)",
		4: "cpu=- (unevaluated for 1 runs)",
		5: "cpu=0.0s workers=2 worker-cpu=- (unevaluated for 2 workers)",
	} {
		if got := fields(lines[i]); !strings.HasSuffix(got, suffix) {
			t.Fatalf("group line %d = %q, want it to end %q", i, got, suffix)
		}
	}

	narrowed := reply
	narrowed.Workers = &runner.ConfineStatsWorkers{Verdict: "unevaluated", Reason: "worker admissions are recorded per slice"}
	narrowed.Totals.TotalCPUMS, narrowed.Totals.CPUUnevaluatedRuns = nil, 0
	out.Reset()
	if exit := renderConfineStatsResponse(core.Response{OK: true, Data: narrowed}, &out, &out); exit != 0 {
		t.Fatalf("exit=%d", exit)
	}
	for _, want := range []string{"\ncpu: -\n", "\nworkers: unevaluated: worker admissions are recorded per slice\n"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("narrowed text lacks %q:\n%s", want, out.String())
		}
	}
}
