package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"aira/internal/app"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/runner"
)

func TestParseConfineArgsKeepsTargetByteTransparent(t *testing.T) {
	positional, options, err := parseArgs("confine", []string{"--slice", "safe.slice", "--name", "job", "--", "pytest", "--json", "--name", "child"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(positional, []string{"pytest", "--json", "--name", "child"}) {
		t.Fatalf("target=%q", positional)
	}
	if options["slice"] != "safe.slice" || options["name"] != "job" {
		t.Fatalf("options=%v", options)
	}

	args, jsonOutput := removeJSON([]string{"confine", "--", "tool", "--json"})
	if jsonOutput || !reflect.DeepEqual(args, []string{"confine", "--", "tool", "--json"}) {
		t.Fatalf("removeJSON args=%q json=%v", args, jsonOutput)
	}
}

func TestParseConfineManagementAndJSON(t *testing.T) {
	args, jsonOutput := removeJSON([]string{"confine", "--list", "--owner", "session-a", "--json"})
	if !jsonOutput {
		t.Fatal("management --json was not recognized")
	}
	positional, options, err := parseArgs("confine", args[1:])
	if err != nil || len(positional) != 0 || options["list"] != "true" || options["owner"] != "session-a" {
		t.Fatalf("positional=%v options=%v err=%v", positional, options, err)
	}
	_, options, err = parseArgs("confine", []string{"--kill", "CONFINE-job-1-a", "--steal", "--slice", "aira.slice"})
	if err != nil || options["kill"] != "CONFINE-job-1-a" || options["steal"] != "true" {
		t.Fatalf("options=%v err=%v", options, err)
	}
	for _, argv := range [][]string{{"--list", "--kill", "x"}, {"--list", "--steal"}, {"--kill"}, {"--list", "--owner", "../bad"}} {
		if _, _, err := parseArgs("confine", argv); err == nil || !strings.HasPrefix(err.Error(), "E_CONFINE_ARGUMENT_INVALID:") {
			t.Fatalf("argv=%v err=%v", argv, err)
		}
	}
}

func TestConfineOwnerDerivationChain(t *testing.T) {
	t.Setenv("AIRA_CONFINE_OWNER", "environment-owner")
	if owner, err := resolveConfineOwner(context.Background(), "flag-owner"); err != nil || owner != "flag-owner" {
		t.Fatalf("flag owner=%q err=%v", owner, err)
	}
	if owner, err := resolveConfineOwner(context.Background(), ""); err != nil || owner != "environment-owner" {
		t.Fatalf("environment owner=%q err=%v", owner, err)
	}
	t.Setenv("AIRA_CONFINE_OWNER", "")
	projectRoot := t.TempDir()
	gitInit(t, projectRoot)
	if err := os.MkdirAll(filepath.Join(projectRoot, ".aira"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := `{"schema":1,"project":{"slug":"demo","prefixes":["AIRA"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`
	if err := os.WriteFile(filepath.Join(projectRoot, ".aira", "config"), []byte(config+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(projectRoot)
	project, err := app.Discover(context.Background(), ".")
	if err != nil {
		t.Fatal(err)
	}
	if owner, err := resolveConfineOwner(context.Background(), ""); err != nil || owner != project.WorktreeID {
		t.Fatalf("project owner=%q want=%q err=%v", owner, project.WorktreeID, err)
	}
	// AIRA-23: the tail of the chain is no longer the literal "unknown". With no
	// flag, no environment and no discoverable project, the owner is INFERRED
	// from the launch directory — marked, so the kill guard still treats it as
	// unattested, but printed by --list instead of the useless "unknown" that let
	// one session nearly kill two siblings' jobs.
	last := t.TempDir()
	t.Chdir(last)
	inferred, err := resolveConfineOwner(context.Background(), "")
	if err != nil {
		t.Fatalf("inferred owner err=%v", err)
	}
	if inferred != runner.InferConfineOwner(last) || !strings.HasPrefix(inferred, runner.ConfineInferredOwnerPrefix) {
		t.Fatalf("owner=%q want the marked inference for %q", inferred, last)
	}
	if runner.ConfineOwnerIsAttested(inferred) {
		t.Fatalf("inferred owner %q must never be attested", inferred)
	}
	// A caller can never SUPPLY the inferred form: '@' is outside the identity
	// alphabet, so an inferred owner cannot be forged into an attested one, on
	// the command line or on the wire.
	if _, err := resolveConfineOwner(context.Background(), inferred); err == nil {
		t.Fatalf("explicit owner %q was accepted; the inferred marker is forgeable", inferred)
	}
	if _, err := resolveConfineOwner(context.Background(), "bad/owner"); err == nil {
		t.Fatal("invalid explicit owner accepted")
	}
}

func TestConfineLaunchOwnerThreadsIntoAdmissionRequest(t *testing.T) {
	original := runConfined
	t.Cleanup(func() { runConfined = original })
	t.Setenv("AIRA_CONFINE_OWNER", "session-launch")
	runConfined = func(_ context.Context, request runner.ConfineRequest) (runner.ConfineResult, error) {
		if request.Owner != "session-launch" {
			t.Fatalf("owner=%q", request.Owner)
		}
		return runner.ConfineResult{}, nil
	}
	if exit := runWithInput([]string{"confine", "--owner", "session-launch", "--", "true"}, io.Discard, io.Discard, strings.NewReader("")); exit != 0 {
		t.Fatalf("exit=%d", exit)
	}
}

// verifies: AIRA-222 -- the --require-admission flag actually threads into the
// request. The option key is duplicated between option_suggest.go's valueless
// list and main.go's request build with no compile-time link; a typo in either
// makes the flag silently inert = default-off = an ungoverned launch, the exact
// silent, load-bearing failure the flag exists to prevent (Fable P2).
func TestConfineLaunchRequireAdmissionThreadsIntoRequest(t *testing.T) {
	original := runConfined
	t.Cleanup(func() { runConfined = original })
	t.Setenv("AIRA_CONFINE_OWNER", "session-req")
	for _, tc := range []struct {
		name string
		argv []string
		want bool
	}{
		{"flag set", []string{"confine", "--require-admission", "--", "true"}, true},
		{"flag absent", []string{"confine", "--", "true"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got bool
			runConfined = func(_ context.Context, request runner.ConfineRequest) (runner.ConfineResult, error) {
				got = request.RequireAdmission
				return runner.ConfineResult{}, nil
			}
			if exit := runWithInput(tc.argv, io.Discard, io.Discard, strings.NewReader("")); exit != 0 {
				t.Fatalf("exit=%d", exit)
			}
			if got != tc.want {
				t.Fatalf("RequireAdmission=%v want %v", got, tc.want)
			}
		})
	}
}

func TestConfineManagementDispatchesOutsideProject(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("AIRA_CONFINE_OWNER", "session-a")
	called := false
	dispatch := dispatcherFunc(func(_ context.Context, scope daemon.WorktreeScope, request core.Request) core.Response {
		called = true
		if scope.Root != "" || request.Verb != "confine-kill" || request.Args["owner"] != "session-a" || request.Args["selector"] != "job" || request.Args["steal"] != true {
			t.Fatalf("scope=%+v request=%+v", scope, request)
		}
		return core.Response{OK: true, Code: "OK", Data: runner.ConfineKillResult{Status: "killed", ScopeID: "CONFINE-job-1-a", Name: "job", Owner: "session-a"}}
	})
	var stdout, stderr bytes.Buffer
	if exit := runWithInputDispatcher([]string{"confine", "--kill", "job", "--steal"}, &stdout, &stderr, strings.NewReader(""), dispatch); exit != 0 || !called {
		t.Fatalf("exit=%d called=%v stdout=%q stderr=%q", exit, called, stdout.String(), stderr.String())
	}
}

func TestConfineListRendersHumanTableAndAllowsJSON(t *testing.T) {
	zero, pid, rss, age, cap := 0, 123, int64(4096), int64(2), "8192"
	result := runner.ConfineListResult{Verdict: "pass", Scopes: []runner.ConfineRecord{{
		Name: "husk", Owner: runner.ConfineUnknownOwner, SupervisorPID: &pid,
		ScopeID: "CONFINE-husk-123-abc", Populated: &zero, RSSBytes: &rss, AgeSeconds: &age, Cap: &cap,
	}}}
	dispatch := dispatcherFunc(func(_ context.Context, _ daemon.WorktreeScope, request core.Request) core.Response {
		if request.Verb != "confine-list" {
			t.Fatalf("request=%+v", request)
		}
		return core.Response{OK: true, Code: "OK", Data: result}
	})
	var stdout terminalBuffer
	var stderr bytes.Buffer
	if exit := runWithInputDispatcher([]string{"confine", "--list"}, &stdout, &stderr, strings.NewReader(""), dispatch); exit != 0 || !strings.Contains(stdout.String(), "SUPERVISOR-PID") || !strings.Contains(stdout.String(), "husk") || !strings.Contains(stdout.String(), "  0") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if exit := runWithInputDispatcher([]string{"confine", "--list", "--json"}, &stdout, &stderr, strings.NewReader(""), dispatch); exit != 0 || !strings.Contains(stdout.String(), `"populated":0`) {
		t.Fatalf("json exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}
}

// AIRA-102: the LIVE column is what an operator reads to decide whether a job is
// running, and it must come from the SUBTREE-aware signal. A job that relocates
// its processes into a child cgroup -- an aitest suite draining into
// `.aira-supervisor`, or `podman run --cgroups=split` moving everything into
// `<scope>/runtime` plus the container payload -- has an empty LEAF count while
// very much alive, and the old single POPULATED column rendered exactly that as
// a bare 0.
//
// verifies: AIRA-102
func TestRenderConfineListLiveColumnUsesSubtreePopulation(t *testing.T) {
	pid, zero, rss, age := 4242, 0, int64(1<<20), int64(7)
	scopeCap := "2147483648"
	live, dead := true, false

	render := func(t *testing.T, subtree *bool) string {
		t.Helper()
		result := runner.ConfineListResult{Verdict: "pass", Scopes: []runner.ConfineRecord{{
			Name: "split-job", Owner: runner.ConfineUnknownOwner, SupervisorPID: &pid,
			ScopeID: "CONFINE-split-job-4242-abc", Populated: &zero, SubtreePopulated: subtree,
			RSSBytes: &rss, AgeSeconds: &age, Cap: &scopeCap,
		}}}
		dispatch := dispatcherFunc(func(_ context.Context, _ daemon.WorktreeScope, _ core.Request) core.Response {
			return core.Response{OK: true, Code: "OK", Data: result}
		})
		var stdout terminalBuffer
		var stderr bytes.Buffer
		if exit := runWithInputDispatcher([]string{"confine", "--list"}, &stdout, &stderr, strings.NewReader(""), dispatch); exit != 0 {
			t.Fatalf("exit=%d stderr=%q", exit, stderr.String())
		}
		return stdout.String()
	}

	output := render(t, &live)
	for _, want := range []string{"LIVE", "LEAF-PROCS", "yes"} {
		if !strings.Contains(output, want) {
			t.Fatalf("a RUNNING split job's row lacks %q: %q", want, output)
		}
	}
	// The whole point: a leaf count of 0 must no longer be the thing an operator
	// reads as "not running".
	if strings.Contains(output, "POPULATED") {
		t.Fatalf("the ambiguous POPULATED column survived: %q", output)
	}
	// AIRA-183 tightened the two assertions below. They were
	// strings.Contains(output, "no") and (output, "unevaluated") over the WHOLE
	// table, and the first was porous: the OWNER column renders
	// runner.ConfineUnknownOwner — "unknown" — which contains "no", so it passed
	// against any rendering at all, including the POPULATED column this very test
	// exists to have removed. Both now read the LIVE cell of the named row.
	if got := liveCell(t, render(t, &dead), "split-job"); got != "no" {
		t.Fatalf("a genuinely empty scope renders LIVE=%q, want no", got)
	}
	// An unreadable population is unevaluated, never a fabricated "no".
	if got := liveCell(t, render(t, nil), "split-job"); got != "unevaluated" {
		t.Fatalf("an unreadable population renders LIVE=%q, want unevaluated", got)
	}
}

// AIRA-191. The per-scope RESERVE column, printed BESIDE the cap rather than
// instead of it.
//
// The gap: `confine --list` exposed only CAP per scope, and a --delegate-ram
// scope's cap is an AIRA-15 containment ceiling, not its charged reserve. The
// reporter's own incident is the whole ticket: a 45 GiB cap read as another
// session's held reserve, when the real reserve was 512M. Nothing in the listing
// could attribute the slice's granted total back to the jobs holding it.
//
// verifies: AIRA-191
func TestRenderConfineListShowsTheReserveBesideTheCap(t *testing.T) {
	pid, leaf, rss, age := 4242, 1, int64(9)<<30, int64(7)
	ceiling := "48318382080" // 45 GiB
	reserve := int64(536870912)
	live := true

	render := func(t *testing.T, held *int64) string {
		t.Helper()
		result := runner.ConfineListResult{Verdict: "pass", Scopes: []runner.ConfineRecord{{
			Name: "suite", Owner: "session-b", SupervisorPID: &pid,
			ScopeID: "CONFINE-suite-4242-abc@session-b", Populated: &leaf, SubtreePopulated: &live,
			RSSBytes: &rss, AgeSeconds: &age, Cap: &ceiling, ReserveBytes: held,
		}}}
		dispatch := dispatcherFunc(func(_ context.Context, _ daemon.WorktreeScope, _ core.Request) core.Response {
			return core.Response{OK: true, Code: "OK", Data: result}
		})
		var stdout terminalBuffer
		var stderr bytes.Buffer
		if exit := runWithInputDispatcher([]string{"confine", "--list"}, &stdout, &stderr, strings.NewReader(""), dispatch); exit != 0 {
			t.Fatalf("exit=%d stderr=%q", exit, stderr.String())
		}
		return stdout.String()
	}

	output := render(t, &reserve)
	for _, want := range []string{"RESERVE", "CAP", "536870912", "48318382080"} {
		if !strings.Contains(output, want) {
			t.Fatalf("a delegate scope's row lacks %q; the reserve and the ceiling are different facts and BOTH are printed: %q", want, output)
		}
	}
	// The honesty case, and the one a cap-shaped fallback would get wrong: an
	// unestablished reserve says so, and the 45 GiB ceiling does not stand in.
	output = render(t, nil)
	if !strings.Contains(output, "unevaluated") {
		t.Fatalf("an unestablished reserve must render unevaluated: %q", output)
	}
	if strings.Count(output, "48318382080") != 1 {
		t.Fatalf("the cap appears %d times; an unevaluated reserve must not be filled in with it: %q",
			strings.Count(output, "48318382080"), output)
	}
}

func TestRenderConfineListReserveSummary(t *testing.T) {
	tests := []struct {
		name    string
		reserve *runner.ConfineSliceReserve
		want    string
	}{
		{
			name:    "present",
			reserve: &runner.ConfineSliceReserve{GrantedBytes: 3 << 30, CeilingBytes: 12 << 30, Jobs: 1, GrantedEstablished: true},
			want:    "slice reserve: 3G granted / 12G ceiling across 1 admitted job\n",
		},
		{
			// An idle slice (0 granted) renders a genuine zero as "0B", never
			// "unknown" — reserve/ceiling here are always established values.
			name:    "idle-zero",
			reserve: &runner.ConfineSliceReserve{GrantedBytes: 0, CeilingBytes: 12 << 30, Jobs: 0, GrantedEstablished: true},
			want:    "slice reserve: 0B granted / 12G ceiling across 0 admitted jobs\n",
		},
		{name: "unavailable"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := runner.ConfineListResult{Verdict: "pass", Scopes: []runner.ConfineRecord{}, SliceReserve: test.reserve}
			var stdout, stderr bytes.Buffer
			exit := renderConfineListResponse(core.Response{OK: true, Code: "OK", Data: result}, &stdout, &stderr)
			if exit != 0 || stderr.Len() != 0 {
				t.Fatalf("exit=%d stderr=%q", exit, stderr.String())
			}
			if gotSummary := strings.Contains(stdout.String(), "slice reserve:"); gotSummary != (test.reserve != nil) {
				t.Fatalf("stdout=%q", stdout.String())
			}
			if test.want != "" && !strings.Contains(stdout.String(), test.want) {
				t.Fatalf("stdout=%q, want summary %q", stdout.String(), test.want)
			}
		})
	}
}

func TestConfineDaemonDownRequiresSteal(t *testing.T) {
	d := &daemonDispatcher{}
	d.exchange = func(context.Context, string, daemon.RequestFrame) (daemon.ResponseFrame, error) {
		return daemon.ResponseFrame{}, &daemon.RequestNotSentError{Err: errors.New(daemon.CodeUnavailable + ": down")}
	}
	d.resolveConfineSlice = func(string) (string, string, error) { return "aira.slice", filepath.Join("/unused", "slice"), nil }
	d.killConfine = func(_ context.Context, _ string, selector, caller string, steal bool, _ []runner.ConfineRegistryEntry) (runner.ConfineKillResult, error) {
		if selector != "job" || caller != "session-a" {
			t.Fatalf("selector=%q caller=%q", selector, caller)
		}
		if !steal {
			return runner.ConfineKillResult{}, errors.New(runner.CodeConfineOwnerUnverified + ": daemon down")
		}
		return runner.ConfineKillResult{Status: "killed", ScopeID: "CONFINE-job-1-a"}, nil
	}
	base := core.Request{Verb: "confine-kill", Args: map[string]any{"selector": "job", "owner": "session-a", "steal": false}}
	if response := d.Dispatch(context.Background(), daemon.WorktreeScope{}, base); response.Code != runner.CodeConfineOwnerUnverified || response.OK {
		t.Fatalf("without steal response=%+v", response)
	}
	base.Args["steal"] = true
	if response := d.Dispatch(context.Background(), daemon.WorktreeScope{}, base); !response.OK || response.Code != "OK" {
		t.Fatalf("with steal response=%+v", response)
	}
}

func TestConfineRunsDirectlyWithoutProjectOrDispatcher(t *testing.T) {
	// AIRA-187 pins the nesting coordinate rather than reading the ambient one.
	// Its assertions are unchanged; without this they would depend on HOW the
	// suite was invoked, because this repository runs its own tests under `aira
	// confine` and the test binary therefore inherits a real parent scope id —
	// which makes this launch genuinely nested and correctly warned about.
	withInheritedConfineScope(t, "")
	original := runConfined
	t.Cleanup(func() { runConfined = original })
	called := false
	runConfined = func(_ context.Context, request runner.ConfineRequest) (runner.ConfineResult, error) {
		called = true
		if request.Slice != "test.slice" || request.Name != "job" || !reflect.DeepEqual(request.Argv, []string{"tool", "--flag"}) {
			t.Fatalf("request=%+v", request)
		}
		return runner.ConfineResult{Exit: 27}, nil
	}
	var stdout, stderr bytes.Buffer
	exit := runWithInput([]string{"confine", "--slice", "test.slice", "--name", "job", "--", "tool", "--flag"}, &stdout, &stderr, strings.NewReader("stdin"))
	if !called || exit != 27 || stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("called=%v exit=%d stdout=%q stderr=%q", called, exit, stdout.String(), stderr.String())
	}
}

// covers: task-57 confine CLI parsing and request threading.
func TestConfineMemoryFlagsThreadIntoRequest(t *testing.T) {
	original := runConfined
	t.Cleanup(func() { runConfined = original })
	runConfined = func(_ context.Context, request runner.ConfineRequest) (runner.ConfineResult, error) {
		if request.ScopeMemoryMax != 32<<20 || request.ScopeMemoryHigh != 16<<20 {
			t.Fatalf("request=%+v", request)
		}
		return runner.ConfineResult{}, nil
	}
	if exit := runWithInput([]string{"confine", "--memory-max", "32M", "--memory-high", "16m", "--", "true"}, io.Discard, io.Discard, strings.NewReader("")); exit != 0 {
		t.Fatalf("exit=%d", exit)
	}
}

// S13 removed --admit-timeout: the admission wait no longer self-expires (a
// blocking wait ends on the grant or on interrupting the command, design §4/§6),
// so the flag has no meaning and is rejected as an unknown confine option rather
// than parsed. This pins that removal so a later change cannot silently re-add a
// flag that does nothing.
func TestConfineAdmitTimeoutRemovedAndRejected(t *testing.T) {
	for _, raw := range []string{"25ms", "5m", "0", "48h"} {
		if _, _, err := parseArgs("confine", []string{"--admit-timeout", raw, "--", "true"}); err == nil || !strings.Contains(err.Error(), "not valid for confine") {
			t.Fatalf("--admit-timeout %q err=%v, want an unknown-option rejection", raw, err)
		}
	}
}

func TestConfineDelegateRAMFlagThreadsIntoRequest(t *testing.T) {
	original := runConfined
	t.Cleanup(func() { runConfined = original })
	runConfined = func(_ context.Context, request runner.ConfineRequest) (runner.ConfineResult, error) {
		if !request.DelegateRAM {
			t.Fatalf("request=%+v", request)
		}
		return runner.ConfineResult{}, nil
	}
	if exit := runWithInput([]string{"confine", "--delegate-ram", "--memory-reserve", "512M", "--", "pytest", "-q"}, io.Discard, io.Discard, strings.NewReader("")); exit != 0 {
		t.Fatalf("exit=%d", exit)
	}
}

func TestConfineReserveCLIParsesPinnedRequestAndHoldsUntilStdinClose(t *testing.T) {
	original := reserveConfined
	t.Cleanup(func() { reserveConfined = original })
	granted := make(chan runner.ConfineReserveRequest, 1)
	reserveConfined = func(_ context.Context, request runner.ConfineReserveRequest) (*runner.ConfineReservation, error) {
		granted <- request
		return &runner.ConfineReservation{State: "immediate", Reserve: request.Bytes, Basis: "pinned:client"}, nil
	}
	reader, writer := io.Pipe()
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runWithInput([]string{"confine-reserve", "--bytes", "512M", "--pinned", "--signature", "pytest:test_x.py::test_y", "--max-wait", "5s"}, &stdout, &stderr, reader)
	}()
	request := <-granted
	if request.Bytes != 512<<20 || !request.Pinned || request.Signature != "pytest:test_x.py::test_y" || request.MaxWait != 5*time.Second {
		t.Fatalf("request=%+v", request)
	}
	select {
	case exit := <-done:
		t.Fatalf("helper exited before stdin close: %d", exit)
	case <-time.After(20 * time.Millisecond):
	}
	_ = writer.Close()
	if exit := <-done; exit != 0 || stdout.String() != "granted reserve=536870912 basis=pinned:client\n" || stderr.Len() != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}
}

// AIRA-62. This replaces TestConfinePinnedReserveFlagEnvironmentAndMemoryMaxPrecedence,
// whose "memory-max" case asserted `--memory-reserve 12M --memory-max 16M` reached the
// runner as MemoryReserve=16M. That assertion WAS the bug, pinned: the CLI pre-resolved
// the ledger charge, which made the runner's delegate-ram carve-out dead code.
//
// The invariant that test really protected — a non-delegate --memory-max UP-CHARGES the
// charge to the cap — is not dropped; it moves to `wantCharge` below, where it is now
// decided, and is independently pinned at the runner in
// TestConfineReserveResolutionAcrossDelegateAndMemoryMax.
//
// Both halves are asserted deliberately, so neither layer can drift silently:
//   - TRANSCRIPTION: what the operator typed reaches ConfineRequest verbatim. A
//     reintroduced CLI substitution fails here.
//   - RESOLVED CHARGE: that request run through the production resolver. A broken
//     resolution rule fails here.
//
// verifies: AIRA-62 the CLI transcribes and never resolves the admission charge.
func TestConfineReserveTranscriptionAndResolvedChargeAcrossFlagsAndEnvironment(t *testing.T) {
	original := runConfined
	t.Cleanup(func() { runConfined = original })
	for _, test := range []struct {
		name             string
		env              string
		argv             []string
		wantReserve      int64
		wantPinned       bool
		wantMax          int64
		wantDelegate     bool
		wantCharge       int64
		wantChargePinned bool
	}{
		// Rows 1-3 of the plan's truth table: non-delegate, unchanged by AIRA-62.
		{
			name: "flag beats environment", env: "8M",
			argv:        []string{"confine", "--memory-reserve", "12M", "--", "true"},
			wantReserve: 12 << 20, wantPinned: true,
			wantCharge: 12 << 20, wantChargePinned: true,
		},
		{
			name: "environment supplies a pinned reserve", env: "8M",
			argv:        []string{"confine", "--", "true"},
			wantReserve: 8 << 20, wantPinned: true,
			wantCharge: 8 << 20, wantChargePinned: true,
		},
		{
			// The documented up-charge (internal/core/skill.go): "--memory-max N on any
			// confine job ... UP-CHARGES the admission reserve to N" — a --delegate-ram
			// parent included (rows 4-6 below prove it). Preserved exactly, but it is now
			// the RESOLVER that does it, not the CLI.
			name: "non-delegate memory-max up-charges the declared reserve", env: "8M",
			argv:        []string{"confine", "--memory-reserve", "12M", "--memory-max", "16M", "--", "true"},
			wantReserve: 12 << 20, wantPinned: true, wantMax: 16 << 20,
			wantCharge: 16 << 20, wantChargePinned: true,
		},
		{
			name: "non-delegate memory-max alone up-charges from unpinned", env: "",
			argv:        []string{"confine", "--memory-max", "16M", "--", "true"},
			wantReserve: 0, wantPinned: false, wantMax: 16 << 20,
			wantCharge: 16 << 20, wantChargePinned: true,
		},
		// Rows 4-6: delegate-ram. S2a §4/§16 collapsed `--delegate-ram` into an
		// ordinary confine job, so each of these resolves EXACTLY as its non-delegate
		// twin above: the CLI still transcribes the flags verbatim (--delegate-ram
		// only sets DelegateRAM, which now gates aitest-coordinate publication and
		// sibling worker placement, never the reserve), and the RESOLVER charges the
		// same number a non-delegate request would.
		{
			name: "delegate honours an explicit reserve, like any confine job", env: "",
			argv:        []string{"confine", "--delegate-ram", "--memory-reserve", "512M", "--", "pytest"},
			wantReserve: 512 << 20, wantPinned: true, wantDelegate: true,
			wantCharge: 512 << 20, wantChargePinned: true,
		},
		{
			// The retired `--delegate-ram --memory-max ... --memory-reserve` idiom:
			// --memory-max now SETS the reserve to the cap, so the ledger charge is 32G.
			name: "delegate memory-max SETS the reserve to the cap (retired idiom)", env: "",
			argv:        []string{"confine", "--delegate-ram", "--memory-max", "32G", "--memory-reserve", "512M", "--", "pytest"},
			wantReserve: 512 << 20, wantPinned: true, wantMax: 32 << 30, wantDelegate: true,
			wantCharge: 32 << 30, wantChargePinned: true,
		},
		{
			name: "delegate memory-max alone up-charges the reserve to the cap", env: "",
			argv:        []string{"confine", "--delegate-ram", "--memory-max", "32G", "--", "pytest"},
			wantReserve: 0, wantPinned: false, wantMax: 32 << 30, wantDelegate: true,
			wantCharge: 32 << 30, wantChargePinned: true,
		},
		{
			name: "delegate memory-max up-charges over an environment reserve", env: "8M",
			argv:        []string{"confine", "--delegate-ram", "--memory-max", "32G", "--", "pytest"},
			wantReserve: 8 << 20, wantPinned: true, wantMax: 32 << 30, wantDelegate: true,
			wantCharge: 32 << 30, wantChargePinned: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("AIRA_CONFINE_RESERVE", test.env)
			var captured runner.ConfineRequest
			runConfined = func(_ context.Context, request runner.ConfineRequest) (runner.ConfineResult, error) {
				captured = request
				return runner.ConfineResult{}, nil
			}
			if exit := runWithInput(test.argv, io.Discard, io.Discard, strings.NewReader("")); exit != 0 {
				t.Fatalf("exit=%d", exit)
			}
			if captured.MemoryReserve != test.wantReserve || captured.MemoryReservePinned != test.wantPinned ||
				captured.ScopeMemoryMax != test.wantMax || captured.DelegateRAM != test.wantDelegate {
				t.Fatalf("transcription: reserve=%d pinned=%v max=%d delegate=%v, want %d/%v/%d/%v",
					captured.MemoryReserve, captured.MemoryReservePinned, captured.ScopeMemoryMax, captured.DelegateRAM,
					test.wantReserve, test.wantPinned, test.wantMax, test.wantDelegate)
			}
			charge, chargePinned := runner.ResolveConfineReserve(captured)
			if charge != test.wantCharge || chargePinned != test.wantChargePinned {
				t.Fatalf("resolved charge=%d pinned=%v, want %d/%v", charge, chargePinned, test.wantCharge, test.wantChargePinned)
			}
		})
	}
}

// verifies: AIRA-310 the CLI records whether a pinned reserve came from the
// AIRA_CONFINE_RESERVE environment rather than --memory-reserve, so the runner
// can withhold the over-reservation hint from an inherited environment pin, and
// (AIRA-324) withhold the pin-charge discount from it; an explicit flag beside the
// variable is the job's own pin and stays eligible.
func TestConfineReserveFromEnvTranscription(t *testing.T) {
	original := runConfined
	t.Cleanup(func() { runConfined = original })
	for _, test := range []struct {
		name, env   string
		argv        []string
		wantFromEnv bool
	}{
		{"environment only", "8G", []string{"confine", "--", "true"}, true},
		{"flag overrides the environment", "8G", []string{"confine", "--memory-reserve", "4G", "--", "true"}, false},
		{"flag only", "", []string{"confine", "--memory-reserve", "4G", "--", "true"}, false},
		{"neither", "", []string{"confine", "--", "true"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("AIRA_CONFINE_RESERVE", test.env)
			var captured runner.ConfineRequest
			runConfined = func(_ context.Context, request runner.ConfineRequest) (runner.ConfineResult, error) {
				captured = request
				return runner.ConfineResult{}, nil
			}
			if exit := runWithInput(test.argv, io.Discard, io.Discard, strings.NewReader("")); exit != 0 {
				t.Fatalf("exit=%d", exit)
			}
			if captured.MemoryReserveFromEnv != test.wantFromEnv {
				t.Fatalf("MemoryReserveFromEnv=%v, want %v (request %+v)", captured.MemoryReserveFromEnv, test.wantFromEnv, captured)
			}
		})
	}
}

// verifies: task-57 confine rejects invalid cap relationships before launch.
func TestConfineMemoryFlagValidation(t *testing.T) {
	for _, argv := range [][]string{
		{"--memory-high", "1M", "--", "true"},
		{"--memory-high", "0", "--", "true"},
		{"--memory-max", "0", "--", "true"},
		{"--memory-max", "1023K", "--", "true"},
		{"--memory-max", "2M", "--memory-high", "3M", "--", "true"},
		{"--memory-max", "garbage", "--", "true"},
		{"--memory-reserve", "garbage", "--", "true"},
		{"--memory-reserve", "1023K", "--", "true"},
	} {
		if _, _, err := parseArgs("confine", argv); err == nil || !strings.HasPrefix(err.Error(), "E_CONFINE_ARGUMENT_INVALID:") {
			t.Fatalf("parseArgs(%q) err=%v", argv, err)
		}
	}
}

func TestConfineInfraErrorUsesDedicatedExitAndDoesNotDispatch(t *testing.T) {
	original := runConfined
	t.Cleanup(func() { runConfined = original })
	runConfined = func(context.Context, runner.ConfineRequest) (runner.ConfineResult, error) {
		return runner.ConfineResult{}, errors.New("E_CONFINE_UNAVAILABLE: slice missing.slice: not found")
	}
	var stderr bytes.Buffer
	if exit := runWithInput([]string{"confine", "--slice", "missing.slice", "--", "must-not-run"}, io.Discard, &stderr, strings.NewReader("")); exit != 4 {
		t.Fatalf("exit=%d stderr=%q", exit, stderr.String())
	}
	if !strings.Contains(stderr.String(), "E_CONFINE_UNAVAILABLE") {
		t.Fatalf("stderr=%q", stderr.String())
	}
}

func TestParseConfineArgsRejectsUnsafeShapes(t *testing.T) {
	for _, argv := range [][]string{
		{"true"},
		{"--", ""},
		{"--unsafe-unconfined", "--", "true"},
		{"--slice", "one", "--slice", "two", "--", "true"},
		{"positional", "--", "true"},
	} {
		if _, _, err := parseArgs("confine", argv); err == nil || !strings.Contains(err.Error(), "E_CONFINE_ARGUMENT_INVALID") {
			t.Fatalf("parseArgs(%q) err=%v", argv, err)
		}
	}
}

// TestConfineHelpPrintsBothModesAndExitsZero pins AIRA-243 (a): `aira confine
// --help` used to fall through to the generic "not valid for confine
// management" refusal, leaving no way to discover confine's flags short of
// reading source. It must now exit 0 and print BOTH the management
// subcommands and the launch-form options (confine's own Usage string
// already names every launch flag, so asserting one, --memory-reserve, pins
// that the launch form specifically is present, not just the management
// list).
//
// verifies: AIRA-243
func TestConfineHelpPrintsBothModesAndExitsZero(t *testing.T) {
	var stdout, stderr bytes.Buffer
	exit := runWithInput([]string{"confine", "--help"}, &stdout, &stderr, strings.NewReader(""))
	if exit != 0 {
		t.Fatalf("exit=%d stderr=%q stdout=%q", exit, stderr.String(), stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"--memory-reserve", "--cpu-timeout", "--delegate-ram", "--exclusive", "--require-admission", "--detach", "--stdin-connect", // launch form
		"confine-list", "confine-budget", "confine-dump", "confine-kill", "confine-status", // management subcommands
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("confine --help output missing %q; stdout=%q", want, out)
		}
	}
}

// TestConfineBareInvocationDocumentsBothModes pins AIRA-243 (b): the
// zero-management-flags refusal (a bare `aira confine`, or any launch attempt
// that mis-parsed to no recognised management flags) used to document ONLY
// the management form. It must now also point at the launch form and at
// `aira confine --help`.
//
// verifies: AIRA-243
func TestConfineBareInvocationDocumentsBothModes(t *testing.T) {
	_, _, err := parseArgs("confine", nil)
	if err == nil {
		t.Fatal("expected an error for a bare confine invocation")
	}
	message := err.Error()
	for _, want := range []string{"E_CONFINE_ARGUMENT_INVALID", "launch target", "--list", "confine --help"} {
		if !strings.Contains(message, want) {
			t.Fatalf("bare-confine error missing %q; got %q", want, message)
		}
	}
}

// TestConfineLaunchFlagWithoutDelimiterNamesTheDelimiterRequirement pins
// AIRA-243 (c): a launch-intent flag typed without `-- <cmd>` (the reported
// case was --cpu-timeout) used to get the SAME generic "not valid for
// confine management" refusal as a genuine typo, which previously led a
// peer to conclude the flag did not exist at all. It must now name the real
// problem: the flag is real, but launch options require the -- delimiter.
//
// verifies: AIRA-243
func TestConfineLaunchFlagWithoutDelimiterNamesTheDelimiterRequirement(t *testing.T) {
	for _, name := range []string{"cpu-timeout", "memory-reserve", "exclusive", "delegate-ram"} {
		_, _, err := parseArgs("confine", []string{"--" + name, "2"})
		if err == nil {
			t.Fatalf("--%s without a delimiter should still be refused", name)
		}
		message := err.Error()
		if !strings.Contains(message, "-- <cmd>") || !strings.Contains(message, "--"+name) {
			t.Fatalf("--%s error should name the flag and the -- <cmd> requirement; got %q", name, message)
		}
	}
	// An option that is NOT a real launch or management flag at all keeps the
	// plain, unembellished refusal — the clearer message is reserved for
	// options the parser actually recognises.
	_, _, err := parseArgs("confine", []string{"--totally-unknown-option"})
	if err == nil || strings.Contains(err.Error(), "-- <cmd>") {
		t.Fatalf("a genuinely unknown option should not claim to be a launch flag; err=%v", err)
	}
}

// TestConfineManagementArgsAcceptsHelpAloneAndAlongsideOtherFlags is the
// parser-level pin for AIRA-243 (a): --help must parse successfully by
// itself, and short-circuit ahead of the exactly-one-management-flag check
// even when combined with something else.
//
// verifies: AIRA-243
func TestConfineManagementArgsAcceptsHelpAloneAndAlongsideOtherFlags(t *testing.T) {
	_, options, err := parseConfineManagementArgs([]string{"--help"})
	if err != nil || options["help"] != "true" {
		t.Fatalf("options=%v err=%v", options, err)
	}
	// --list and --budget together would normally be the "exactly one"
	// refusal; --help must win before that check ever runs.
	_, options, err = parseConfineManagementArgs([]string{"--help", "--list", "--budget"})
	if err != nil || options["help"] != "true" {
		t.Fatalf("options=%v err=%v", options, err)
	}
	if _, _, err := parseConfineManagementArgs([]string{"--help=x"}); err == nil {
		t.Fatal("--help does not take a value")
	}
}

func TestConfineDescriptorIsClientExecuteWithoutMCP(t *testing.T) {
	canonical, route := core.Classify("confine", "")
	if canonical != "confine" || route != core.RouteClient {
		t.Fatalf("classify=%q/%v", canonical, route)
	}
	var found bool
	for _, descriptor := range core.New(nil).DispatchDescriptors() {
		if descriptor.Name != "confine" {
			continue
		}
		found = true
		// AIRA-138 adds --timeout and --cpu-timeout to the usage line. AIRA-196 adds
		// --stdin-connect, which is meaningful only with --detach. AIRA-222 adds
		// --require-admission (fail closed when the job was not admitted). S13 removed
		// --admit-timeout (the admission wait no longer self-expires). AIRA-268 adds
		// --vram (declared GPU VRAM; the daemon gates admission on real free VRAM).
		// AIRA-281 adds --summary-file/--summary-tree-hash and (a pre-existing gap)
		// --fail-fast, which the parser accepted but the help never named. AIRA-340
		// adds --priority high|normal (admission queue order only). AIRA-386 adds
		// --cpus N and --no-cpu-env.
		if descriptor.Safety != core.SafetyExecute || descriptor.MCPTool != "" || descriptor.Include || descriptor.Usage != "confine [--slice S] [--name N] [--owner ID] [--memory-reserve S] [--memory-max S] [--memory-high S] [--cpus N] [--vram S] [--priority high|normal] [--timeout D] [--cpu-timeout D] [--summary-file PATH] [--summary-tree-hash H] [--delegate-ram] [--exclusive] [--allow-services] [--service] [--retry-on-oom] [--require-admission] [--fail-fast] [--no-cpu-env] [--detach] [--stdin-connect] -- <argv...>" {
			t.Fatalf("descriptor=%+v", descriptor)
		}
	}
	if !found {
		t.Fatal("confine descriptor missing")
	}
}

// confine-status is CLI-only for the same reason confine is, and for one of its
// own: it reads a durable filesystem record, so routing it through the daemon
// would make AIRA-22's survivability verb depend on the component most likely to
// have been restarted during the pause it exists to survive.
//
// verifies: AIRA-22
func TestConfineStatusDescriptorIsCLIOnlyWithoutMCP(t *testing.T) {
	canonical, route := core.Classify("confine-status", "")
	if canonical != "confine-status" || route != core.RouteClient {
		t.Fatalf("classify=%q/%v", canonical, route)
	}
	var found bool
	for _, descriptor := range core.New(nil).DispatchDescriptors() {
		if descriptor.Name != "confine-status" {
			continue
		}
		found = true
		if descriptor.MCPTool != "" || descriptor.Include {
			t.Fatalf("confine-status must not be a generated action or MCP tool: %+v", descriptor)
		}
		if descriptor.Safety != core.SafetyRead {
			t.Fatalf("confine-status is a read: %+v", descriptor)
		}
		if descriptor.Usage != "confine --status [<name|supervisor-pid|scope-id>] [--owner ID] [--json]" {
			t.Fatalf("usage=%q", descriptor.Usage)
		}
	}
	if !found {
		t.Fatal("confine-status descriptor missing")
	}
	response := core.New(nil).Do(context.Background(), core.Request{Verb: "confine-status", Args: map[string]any{"selector": "gate"}})
	if response.OK || response.Code != "E_CONFINE_UNAVAILABLE" {
		t.Fatalf("confine-status must refuse dispatcher routing: %+v", response)
	}
}

func TestConfineReserveDescriptorIsCLIOnly(t *testing.T) {
	canonical, route := core.Classify("confine-reserve", "")
	if canonical != "confine-reserve" || route != core.RouteClient {
		t.Fatalf("classify=%q/%v", canonical, route)
	}
	response := core.New(nil).Do(context.Background(), core.Request{Verb: "confine-reserve", Args: map[string]any{
		"bytes": "1", "pinned": true, "signature": "pytest:x",
	}})
	if response.Code != "E_CONFINE_UNAVAILABLE" || response.OK {
		t.Fatalf("response=%+v", response)
	}
	for _, descriptor := range core.New(nil).DispatchDescriptors() {
		if descriptor.Name == "confine-reserve" && (descriptor.Include || descriptor.MCPTool != "") {
			t.Fatalf("descriptor=%+v", descriptor)
		}
	}
}

// verifies: AIRA-103's `slice ceiling:` line. It exists so an operator waiting on
// admission can tell external system memory pressure from "the slice happens to
// be full of AIRA's own jobs", which the reserve line above it cannot
// distinguish. Every case pins the honesty rule: nothing is printed when the
// subsystem is off, an unevaluated ceiling prints its REASON and never a number,
// observe mode says plainly that nothing was applied, and an unestablished
// MemAvailable prints no figure rather than "0B".
func TestRenderConfineListCeilingLine(t *testing.T) {
	for _, test := range []struct {
		name    string
		reserve runner.ConfineSliceReserve
		want    []string
		absent  []string
	}{
		{
			name:    "subsystem-off",
			reserve: runner.ConfineSliceReserve{GrantedBytes: 1 << 30, CeilingBytes: 12 << 30, Jobs: 1},
			absent:  []string{"slice ceiling:"},
		},
		{
			name: "throttled",
			reserve: runner.ConfineSliceReserve{
				GrantedBytes: 1 << 30, CeilingBytes: 30 << 30, Jobs: 1,
				CeilingMode: "enforce", CeilingState: "throttled", CeilingBasis: "system-pressure",
				CeilingStaticBytes: 64 << 30, MemAvailableBytes: 6 << 30,
			},
			want: []string{
				"slice ceiling: reduced below the 64G configured ceiling to keep the configured system free-memory reserve",
				"(system MemAvailable 6G)",
				"running jobs are untouched",
			},
		},
		{
			// AIRA-106. The STATIC term reduced this ceiling, not pressure. Before
			// the basis existed this line asserted the pressure cause for every
			// reduced ceiling, which the machine-reserve term makes false on an
			// otherwise idle box -- an operator would go hunting for memory nothing
			// is using.
			name: "throttled-by-the-machine-reserve",
			reserve: runner.ConfineSliceReserve{
				GrantedBytes: 1 << 30, CeilingBytes: 30 << 30, Jobs: 1,
				CeilingMode: "enforce", CeilingState: "throttled", CeilingBasis: "machine-reserve",
				CeilingStaticBytes: 64 << 30, MemAvailableBytes: 40 << 30,
			},
			want:   []string{"slice ceiling: reduced below the 64G configured ceiling to keep the configured share of this machine outside the slice"},
			absent: []string{"free-memory reserve"},
		},
		{
			// An absent or unrecognised basis claims NO cause at all. Saying less
			// is the honest failure mode; defaulting to either cause is not.
			name: "throttled-without-a-basis",
			reserve: runner.ConfineSliceReserve{
				GrantedBytes: 1 << 30, CeilingBytes: 30 << 30, Jobs: 1,
				CeilingMode: "enforce", CeilingState: "throttled",
				CeilingStaticBytes: 64 << 30, MemAvailableBytes: 6 << 30,
			},
			want:   []string{"slice ceiling: reduced below the 64G configured ceiling (system MemAvailable 6G)"},
			absent: []string{"free-memory reserve", "share of this machine"},
		},
		{
			name: "throttled-draining",
			reserve: runner.ConfineSliceReserve{
				GrantedBytes: 40 << 30, CeilingBytes: 30 << 30, Jobs: 4,
				CeilingMode: "enforce", CeilingState: "throttled", CeilingStaticBytes: 64 << 30,
			},
			// granted > ceiling is a DRAIN state, not the ledger inconsistency
			// the residual line reports; it must say so in its own words.
			want:   []string{"granted exceeds the effective ceiling by 10G: draining"},
			absent: []string{"LEDGER INCONSISTENCY", "MemAvailable"},
		},
		{
			name: "unthrottled",
			reserve: runner.ConfineSliceReserve{
				CeilingBytes: 62 << 30, CeilingMode: "enforce", CeilingState: "unthrottled",
				CeilingStaticBytes: 64 << 30, MemAvailableBytes: 34 << 30,
			},
			want:   []string{"slice ceiling: at its 64G configured ceiling; not reduced by either policy term (system MemAvailable 34G)"},
			absent: []string{"draining"},
		},
		{
			// In observe mode CeilingBytes is the UNTOUCHED static capacity --
			// observe applies nothing -- so the counterfactual must be read from
			// CeilingWouldBeBytes. Rendering CeilingBytes here reported the static
			// figure as though it were the observed decision, leaving the
			// observe-then-enforce rollout blind on its own operator surface.
			name: "observe",
			reserve: runner.ConfineSliceReserve{
				CeilingBytes: 62 << 30, CeilingWouldBeBytes: 30 << 30,
				CeilingMode: "observe", CeilingState: "throttled", CeilingBasis: "system-pressure",
				CeilingStaticBytes: 64 << 30, MemAvailableBytes: 6 << 30,
			},
			want:   []string{"30G would be effective to keep the configured system free-memory reserve (observe mode, not applied)"},
			absent: []string{"62G would be effective"},
		},
		{
			// AIRA-106. The observe line CHOOSES its cause clause from the basis
			// rather than appending one, so it can never state two causes.
			name: "observe-machine-reserve",
			reserve: runner.ConfineSliceReserve{
				CeilingBytes: 62 << 30, CeilingWouldBeBytes: 60 << 30,
				CeilingMode: "observe", CeilingState: "throttled", CeilingBasis: "machine-reserve",
				CeilingStaticBytes: 64 << 30, MemAvailableBytes: 40 << 30,
			},
			want:   []string{"60G would be effective to keep the configured share of this machine outside the slice (observe mode, not applied)"},
			absent: []string{"free-memory reserve"},
		},
		{
			// An UNTHROTTLED observe snapshot has no basis at all: nothing reduced
			// the ceiling, so the line must not borrow either cause -- and must not
			// print a "would be effective" figure that is just the static capacity.
			name: "observe-unthrottled",
			reserve: runner.ConfineSliceReserve{
				CeilingBytes: 62 << 30, CeilingWouldBeBytes: 62 << 30,
				CeilingMode: "observe", CeilingState: "unthrottled",
				CeilingStaticBytes: 64 << 30, MemAvailableBytes: 40 << 30,
			},
			want:   []string{"slice ceiling: 64G configured; not reduced (observe mode, not applied) (system MemAvailable 40G)"},
			absent: []string{"would be effective", "free-memory reserve", "share of this machine"},
		},
		{
			// A HELD ceiling's numbers are up to a TTL old. Rendering them
			// unmarked states a current fact the daemon cannot establish.
			name: "held",
			reserve: runner.ConfineSliceReserve{
				CeilingBytes: 30 << 30, CeilingMode: "enforce", CeilingState: "throttled",
				CeilingBasis: "system-pressure", CeilingHeld: true, CeilingReason: "memavailable:read-error",
				CeilingStaticBytes: 64 << 30, MemAvailableBytes: 6 << 30,
			},
			// A held snapshot keeps its established basis: dropping it would make a
			// still-applied throttle render with no cause, which reads as "the
			// daemon does not know" when it does.
			want: []string{"to keep the configured system free-memory reserve", "(system MemAvailable 6G, last established)", "holding: memavailable:read-error"},
		},
		{
			// A newer daemon's vocabulary must read as unknown, never be silently
			// rendered as one of the states this binary happens to know.
			name: "unrecognised-state",
			reserve: runner.ConfineSliceReserve{
				CeilingBytes: 62 << 30, CeilingMode: "enforce", CeilingState: "draining-forever",
				CeilingStaticBytes: 64 << 30,
			},
			want:   []string{`slice ceiling: unevaluated (unrecognised state "draining-forever")`},
			absent: []string{"configured ceiling"},
		},
		{
			// AIRA-106. The unknown-state fallback used to sit AFTER the mode
			// branch, so an observe snapshot carrying a state this binary does not
			// know fell through to the numeric "would be effective" line and
			// rendered a figure for a state it could not interpret.
			name: "observe-unrecognised-state",
			reserve: runner.ConfineSliceReserve{
				CeilingBytes: 62 << 30, CeilingWouldBeBytes: 30 << 30,
				CeilingMode: "observe", CeilingState: "draining-forever", CeilingStaticBytes: 64 << 30,
			},
			want:   []string{`slice ceiling: unevaluated (unrecognised state "draining-forever")`},
			absent: []string{"would be effective", "configured ceiling"},
		},
		{
			// The same hole with an EMPTY state, which is what a daemon that
			// published nothing looks like on the wire.
			name: "observe-empty-state",
			reserve: runner.ConfineSliceReserve{
				CeilingBytes: 62 << 30, CeilingWouldBeBytes: 30 << 30,
				CeilingMode: "observe", CeilingStaticBytes: 64 << 30,
			},
			want:   []string{`slice ceiling: unevaluated (unrecognised state "")`},
			absent: []string{"would be effective", "configured ceiling"},
		},
		{
			name: "unevaluated",
			reserve: runner.ConfineSliceReserve{
				CeilingBytes: 62 << 30, CeilingMode: "enforce", CeilingState: "unevaluated",
				CeilingReason: "memavailable:read-error",
			},
			want:   []string{"slice ceiling: unevaluated (memavailable:read-error)"},
			absent: []string{"0B", "configured ceiling"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			reserve := test.reserve
			result := runner.ConfineListResult{Verdict: "pass", Scopes: []runner.ConfineRecord{}, SliceReserve: &reserve}
			var stdout, stderr bytes.Buffer
			if exit := renderConfineListResponse(core.Response{OK: true, Code: "OK", Data: result}, &stdout, &stderr); exit != 0 || stderr.Len() != 0 {
				t.Fatalf("exit=%d stderr=%q", exit, stderr.String())
			}
			for _, want := range test.want {
				if !strings.Contains(stdout.String(), want) {
					t.Fatalf("stdout=%q, want %q", stdout.String(), want)
				}
			}
			// Scoped to the ceiling block, so an absence assertion cannot be
			// satisfied or defeated by the reserve lines above it.
			ceilingBlock := ""
			if index := strings.Index(stdout.String(), "slice ceiling:"); index >= 0 {
				ceilingBlock = stdout.String()[index:]
			}
			for _, absent := range test.absent {
				haystack := ceilingBlock
				if absent == "slice ceiling:" {
					haystack = stdout.String()
				}
				if strings.Contains(haystack, absent) {
					t.Fatalf("ceiling block=%q, must not contain %q", haystack, absent)
				}
			}
		})
	}
}

// gitInit makes dir a git repository, failing the test if git init fails.
func gitInit(t *testing.T, dir string) {
	t.Helper()
	if err := exec.Command("git", "-C", dir, "init", "-q").Run(); err != nil {
		t.Fatal(err)
	}
}

// Two distinct Claude Code session ids, in the canonical form the harness puts in
// CLAUDE_CODE_SESSION_ID (AIRA-313).
const (
	testClaudeSessionX = "b6b9daa7-4e9b-4de2-b1be-fff8ea5fb6d2"
	testClaudeSessionY = "0d4c5f1e-9a2b-4c3d-8e7f-001122334455"
)

// makeConfineTestProject turns dir into an aira project (a git repo with a
// .aira/config), so app.Discover yields an attested worktree id for it.
func makeConfineTestProject(t *testing.T, dir string) {
	t.Helper()
	gitInit(t, dir)
	writeConfineTestConfig(t, dir)
}

func writeConfineTestConfig(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".aira"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := `{"schema":1,"project":{"slug":"demo","prefixes":["AIRA"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`
	if err := os.WriteFile(filepath.Join(dir, ".aira", "config"), []byte(config+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// makeConfineTestWorktrees builds a real repository A and a linked worktree B of
// it (`git worktree add`), each with a .aira/config, and returns both paths and
// their (distinct, attested) worktree ids. The commit uses a per-invocation
// identity, which writes no git config file.
func makeConfineTestWorktrees(t *testing.T) (a, b, idA, idB string) {
	t.Helper()
	base := t.TempDir()
	a = filepath.Join(base, "a")
	b = filepath.Join(base, "b")
	if err := os.MkdirAll(a, 0o755); err != nil {
		t.Fatal(err)
	}
	gitInit(t, a)
	commit := exec.Command("git", "-C", a, "-c", "user.name=aira-test", "-c", "user.email=aira-test@invalid", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "base")
	if output, err := commit.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v: %s", err, output)
	}
	if output, err := exec.Command("git", "-C", a, "worktree", "add", "-q", "--detach", b).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v: %s", err, output)
	}
	writeConfineTestConfig(t, a)
	writeConfineTestConfig(t, b)
	for _, side := range []struct {
		dir string
		id  *string
	}{{a, &idA}, {b, &idB}} {
		project, err := app.Discover(context.Background(), side.dir)
		if err != nil || project.WorktreeID == "" {
			t.Fatalf("discover %s: %+v err=%v", side.dir, project, err)
		}
		*side.id = project.WorktreeID
	}
	if idA == idB {
		t.Fatalf("setup: worktrees A and B share id %q", idA)
	}
	return a, b, idA, idB
}

// TestConfineOwnerClaudeSessionStep pins the new owner-chain step (AIRA-313)
// through the real resolveConfineOwner: a valid CLAUDE_CODE_SESSION_ID (padding
// trimmed) gives the attested owner cc-<id>; --owner and AIRA_CONFINE_OWNER still
// win, and an invalid AIRA_CONFINE_OWNER still errors; every other value falls
// through to exactly the result the variable's absence gives, without error.
//
// verifies: AIRA-313
func TestConfineOwnerClaudeSessionStep(t *testing.T) {
	ctx := context.Background()
	want := "cc-" + testClaudeSessionX
	projectRoot := t.TempDir()
	makeConfineTestProject(t, projectRoot)
	outside := t.TempDir()
	t.Setenv("AIRA_CONFINE_OWNER", "")

	resolveUnset := func() string {
		t.Helper()
		if err := os.Unsetenv("CLAUDE_CODE_SESSION_ID"); err != nil {
			t.Fatal(err)
		}
		owner, err := resolveConfineOwner(ctx, "")
		if err != nil {
			t.Fatalf("unset: err=%v", err)
		}
		return owner
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "") // registers the restore for the Unsetenv calls

	for _, dir := range []string{projectRoot, outside} {
		t.Chdir(dir)
		baseline := resolveUnset()
		if dir == projectRoot && !runner.ConfineOwnerIsAttested(baseline) {
			t.Fatalf("setup: project baseline %q is not the attested worktree id", baseline)
		}
		if dir == outside && !strings.HasPrefix(baseline, runner.ConfineInferredOwnerPrefix) {
			t.Fatalf("setup: outside baseline %q is not an inferred owner", baseline)
		}
		for _, raw := range []string{testClaudeSessionX, " " + testClaudeSessionX, testClaudeSessionX + " ", "\t" + testClaudeSessionX + "\t", testClaudeSessionX + "\n"} {
			t.Setenv("CLAUDE_CODE_SESSION_ID", raw)
			owner, err := resolveConfineOwner(ctx, "")
			if err != nil || owner != want || !runner.ConfineOwnerIsAttested(owner) {
				t.Fatalf("dir=%s session=%q: owner=%q err=%v, want attested %q", dir, raw, owner, err, want)
			}
		}
		// Any canonical lowercase UUID, not only v4 (a v7 id here).
		const v7SessionID = "01890a5d-ac96-774b-bcce-b302099a8057"
		t.Setenv("CLAUDE_CODE_SESSION_ID", v7SessionID)
		if owner, err := resolveConfineOwner(ctx, ""); err != nil || owner != "cc-"+v7SessionID || !runner.ConfineOwnerIsAttested(owner) {
			t.Fatalf("dir=%s v7 session: owner=%q err=%v, want attested %q", dir, owner, err, "cc-"+v7SessionID)
		}

		t.Setenv("CLAUDE_CODE_SESSION_ID", testClaudeSessionX)
		if owner, err := resolveConfineOwner(ctx, "flag-owner"); err != nil || owner != "flag-owner" {
			t.Fatalf("--owner must win: owner=%q err=%v", owner, err)
		}
		t.Setenv("AIRA_CONFINE_OWNER", "environment-owner")
		if owner, err := resolveConfineOwner(ctx, ""); err != nil || owner != "environment-owner" {
			t.Fatalf("AIRA_CONFINE_OWNER must win: owner=%q err=%v", owner, err)
		}
		t.Setenv("AIRA_CONFINE_OWNER", " environment-owner ")
		if owner, err := resolveConfineOwner(ctx, ""); err != nil || owner != "environment-owner" {
			t.Fatalf("padded AIRA_CONFINE_OWNER must win: owner=%q err=%v", owner, err)
		}
		t.Setenv("AIRA_CONFINE_OWNER", "bad/owner")
		if owner, err := resolveConfineOwner(ctx, ""); err == nil {
			t.Fatalf("an invalid AIRA_CONFINE_OWNER was masked by the session id: owner=%q", owner)
		}
		t.Setenv("AIRA_CONFINE_OWNER", "")

		for _, raw := range []string{
			"",
			"   ",
			"\t \n",
			strings.ToUpper(testClaudeSessionX),
			"B6b9daa7-4e9b-4de2-b1be-fff8ea5fb6d2",
			testClaudeSessionX[:35],
			testClaudeSessionX + "0",
			testClaudeSessionX + "x",
			strings.Replace(testClaudeSessionX, "-", "", 1) + "0",
			"b6b9daa74-e9b-4de2-b1be-fff8ea5fb6d2",
			"../x",
			"b6b9daa7@4e9b-4de2-b1be-fff8ea5fb6d2",
			"b6b9daa7/4e9b-4de2-b1be-fff8ea5fb6d2",
			testClaudeSessionX[:8] + " " + testClaudeSessionX[8:],
			testClaudeSessionX[:8] + "\t" + testClaudeSessionX[8:],
			strings.Repeat("a", 200),
		} {
			t.Setenv("CLAUDE_CODE_SESSION_ID", raw)
			owner, err := resolveConfineOwner(ctx, "")
			if err != nil || owner != baseline {
				t.Fatalf("dir=%s session=%q: owner=%q err=%v, want the unset result %q", dir, raw, owner, err, baseline)
			}
		}
	}
}

// TestConfineSessionOwnerIsCwdIndependentAndSessionDistinct is the regression
// for RANT-50/51/53 and the shared-worktree false pass (AIRA-313), over a real
// repository and a real linked worktree: one session id resolves to the same
// owner in both, so the guard opens; two session ids in ONE worktree resolve to
// different owners, so the guard refuses without --steal.
//
// verifies: AIRA-313
func TestConfineSessionOwnerIsCwdIndependentAndSessionDistinct(t *testing.T) {
	ctx := context.Background()
	a, b, _, _ := makeConfineTestWorktrees(t)
	t.Setenv("AIRA_CONFINE_OWNER", "")
	resolveIn := func(dir, session string) string {
		t.Helper()
		t.Chdir(dir)
		t.Setenv("CLAUDE_CODE_SESSION_ID", session)
		owner, err := resolveConfineOwner(ctx, "")
		if err != nil {
			t.Fatalf("resolve in %s: %v", dir, err)
		}
		return owner
	}

	launched := resolveIn(a, testClaudeSessionX)
	caller := resolveIn(b, testClaudeSessionX)
	if launched != caller {
		t.Fatalf("one session resolved %q in A and %q in B", launched, caller)
	}
	if err := runner.CheckConfineOwner("CONFINE-job-1-a", launched, caller, false); err != nil {
		t.Fatalf("same session, different worktree: %v", err)
	}

	x := resolveIn(a, testClaudeSessionX)
	y := resolveIn(a, testClaudeSessionY)
	if x == y {
		t.Fatalf("two sessions in one worktree share owner %q", x)
	}
	if err := runner.CheckConfineOwner("CONFINE-job-1-a", x, y, false); err == nil {
		t.Fatal("another session in the same worktree opened the guard without --steal")
	}
	if err := runner.CheckConfineOwner("CONFINE-job-1-a", x, y, true); err != nil {
		t.Fatalf("--steal: %v", err)
	}
}

// TestConfineSessionOwnerOutsideAnyProject is RANT-48's outcome for a Claude
// session (AIRA-313): launched from a directory that is not an aira project, the
// job gets an attested cc- owner instead of an inferred @cwd one, so the same
// session can act on it from another non-project directory without --steal.
//
// verifies: AIRA-313
func TestConfineSessionOwnerOutsideAnyProject(t *testing.T) {
	ctx := context.Background()
	t.Setenv("AIRA_CONFINE_OWNER", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", testClaudeSessionX)
	var owners []string
	for _, dir := range []string{filepath.Join(t.TempDir(), "kit-fix"), filepath.Join(t.TempDir(), "elsewhere")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		owner, err := resolveConfineOwner(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		owners = append(owners, owner)
	}
	if owners[0] != owners[1] || owners[0] != "cc-"+testClaudeSessionX {
		t.Fatalf("owners=%q, want both cc-%s", owners, testClaudeSessionX)
	}
	if err := runner.CheckConfineOwner("CONFINE-job-1-a", owners[0], owners[1], false); err != nil {
		t.Fatalf("same session, two non-project directories: %v", err)
	}
}
