package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/testdeadline"
)

func executeEntryMap(entries []executeEntry) map[string]executeEntry {
	result := make(map[string]executeEntry, len(entries))
	for _, entry := range entries {
		result[entry.Verb] = entry
	}
	return result
}

// covers: the launcher is a closed allowlist, not a SafetyExecute predicate.
func TestExecuteListIsExplicitAllowlistAndCapabilityAware(t *testing.T) {
	descriptors := core.New(nil).DispatchDescriptors()
	enabled := executeEntryMap(buildExecuteList(descriptors, true))
	if len(enabled) != 2 {
		t.Fatalf("execute list=%v", enabled)
	}
	if entry, ok := enabled["git"]; !ok || !entry.Enabled || entry.PrintOnly {
		t.Fatalf("enabled git entry=%#v ok=%v", entry, ok)
	}
	if entry := enabled["confine"]; !entry.Enabled || !entry.PrintOnly {
		t.Fatalf("confine entry=%#v", entry)
	}
	for _, excluded := range []string{"reconcile", "check"} {
		if _, ok := enabled[excluded]; ok {
			t.Fatalf("non-allowlisted execute verb %q leaked into launcher", excluded)
		}
	}

	disabled := executeEntryMap(buildExecuteList(descriptors, false))
	if disabled["git"].Enabled || !strings.Contains(disabled["git"].Unavailable, "execute unavailable") {
		t.Fatalf("capability-absent git entry=%#v", disabled["git"])
	}
	if !disabled["confine"].Enabled || !disabled["confine"].PrintOnly {
		t.Fatalf("print-only confine was disabled: %#v", disabled["confine"])
	}
}

func TestShellWordsQuotesEscapesEmptyAndErrors(t *testing.T) {
	got, err := shellWords(`-- printf '%s %s' "a b" c\ d '' "" 'single\literal'`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--", "printf", "%s %s", "a b", "c d", "", "", `single\literal`}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("shell words=%#v want=%#v", got, want)
	}
	for _, input := range []string{`-- sh -c 'unterminated`, `-- sh -c "unterminated`, `-- echo trailing\`} {
		if _, err := shellWords(input); err == nil || !strings.Contains(err.Error(), "unterminated") {
			t.Fatalf("shellWords(%q) error=%v", input, err)
		}
	}
}

// verifies: lexed text is fed through the real CLI parsers/buildRequest.
func TestParseExecuteRequestMatchesCLIAndStoreFreeCarved(t *testing.T) {
	request, err := parseExecuteRequest("git", `-- push origin -- HEAD:main`)
	if err != nil {
		t.Fatal(err)
	}
	positional, options, err := parseGitArgs([]string{"--", "push", "origin", "--", "HEAD:main"})
	if err != nil {
		t.Fatal(err)
	}
	want, err := buildRequest("git", positional, options)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(request, want) {
		t.Fatalf("execute request=%#v CLI=%#v", request, want)
	}
	if !core.StoreFreeCarved(request.Verb, request.Args) {
		t.Fatalf("StoreFreeCarved=false for %#v", request)
	}
	if _, err := parseExecuteRequest("git", `fetch origin`); err == nil || !strings.Contains(err.Error(), "standalone --") {
		t.Fatalf("git missing delimiter error=%v", err)
	}
	if _, err := parseExecuteRequest("git", `--detach -- fetch origin`); err == nil {
		t.Fatal("git accepted --detach")
	}
	gitReq, err := parseExecuteRequest("git", `-- fetch origin`)
	if err != nil || gitReq.Args["subverb"] != "fetch" || gitReq.Args["remote"] != "origin" {
		t.Fatalf("git request=%#v err=%v", gitReq, err)
	}
}

func TestExecuteControllerConfirmIsExactlyOnce(t *testing.T) {
	state := newTUIState(8)
	state.CanExecute = true
	state = onExecuteOpen(state)
	entry := executeEntryMap(buildExecuteList(core.New(nil).DispatchDescriptors(), true))["git"]
	state = onExecuteSelect(state, entry)
	var err error
	state, err = onExecuteSubmit(state, `-- fetch origin`)
	if err != nil || state.ExecuteConfirm == nil || state.ExecuteRunning {
		t.Fatalf("submit state=%#v running=%v err=%v", state.ExecuteConfirm, state.ExecuteRunning, err)
	}
	state, launch := onExecuteConfirm(state)
	if launch == nil || !state.ExecuteRunning || state.ExecuteConfirm != nil {
		t.Fatalf("confirm launch=%#v state=%#v", launch, state)
	}
	for i := 0; i < 8; i++ {
		var repeated *executeLaunch
		state, repeated = onExecuteConfirm(state)
		if repeated != nil {
			t.Fatalf("repeat %d relaunched %#v", i, repeated)
		}
	}
	state = onExecuteComplete(state)
	if state.ExecuteRunning || state.ExecuteOpen {
		t.Fatalf("completion left execute active: %#v", state)
	}
}

func TestExecuteResumeForcesAllViewsBeforeRunningClears(t *testing.T) {
	state := newTUIState(8)
	state.ExecuteRunning = true
	state, commands := onExecuteResume(state)
	if !state.ExecuteRunning || len(commands) != len(dataViews) {
		t.Fatalf("resume state running=%v commands=%#v", state.ExecuteRunning, commands)
	}
	for index, view := range dataViews {
		if commands[index].Kind != cmdFetch || commands[index].View != view {
			t.Fatalf("resume command[%d]=%#v want %s fetch", index, commands[index], view)
		}
	}
}

type executeRouteRecorder struct {
	mu            sync.Mutex
	dispatch      int
	dispatchRoute core.Route
	palette       int
	response      core.Response
}

func (r *executeRouteRecorder) Dispatch(_ context.Context, _ daemon.WorktreeScope, request core.Request) core.Response {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dispatch++
	_, r.dispatchRoute = core.ClassifyRequest(request)
	return r.response
}

func (r *executeRouteRecorder) DispatchPalette(context.Context, daemon.WorktreeScope, core.Request) paletteDispatchAttempt {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.palette++
	return paletteDispatchAttempt{Err: errors.New("wrong route"), Send: paletteSendNotSent}
}

func (r *executeRouteRecorder) counts() (int, int, core.Route) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dispatch, r.palette, r.dispatchRoute
}

// verifies: execute dispatch is physically disjoint from the palette, while
// confine is permanently print-only and shell-quotes every positional argument.
func TestExecuteDispatchUsesClientRouteAndConfineDispatchesNothing(t *testing.T) {
	recorder := &executeRouteRecorder{response: core.Response{OK: true, Code: "OK"}}
	req, err := parseExecuteRequest("git", `-- fetch origin`)
	if err != nil {
		t.Fatal(err)
	}
	report := dispatchExecuteLaunch(context.Background(), recorder, daemon.WorktreeScope{}, executeLaunch{Entry: executeEntry{Verb: "git", Enabled: true}, Request: req})
	dispatch, palette, route := recorder.counts()
	if dispatch != 1 || palette != 0 || route != core.RouteClient || report.Execution == "" {
		t.Fatalf("routes dispatch=%d palette=%d route=%v report=%#v", dispatch, palette, route, report)
	}

	line, err := renderConfineCommand(`--slice 'safe slice' -- printf '%s' 'a b' "x'y"`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(line, " -- ") || !strings.Contains(line, `'a b'`) || !strings.Contains(line, `'x'"'"'y'`) {
		t.Fatalf("unsafe confine rendering %q", line)
	}
	confine := dispatchExecuteLaunch(context.Background(), recorder, daemon.WorktreeScope{}, executeLaunch{
		Entry: executeEntry{Verb: "confine", Enabled: true, PrintOnly: true}, ConfineText: line,
	})
	dispatchAfter, paletteAfter, _ := recorder.counts()
	if dispatchAfter != dispatch || paletteAfter != palette || !strings.Contains(confine.Execution, "print only") {
		t.Fatalf("confine dispatched or claimed execution: before=%d/%d after=%d/%d report=%#v", dispatch, palette, dispatchAfter, paletteAfter, confine)
	}
}

func TestExecuteHonestyClassifiesNotLaunchedAndGitOutcome(t *testing.T) {
	tests := []struct {
		name      string
		verb      string
		response  core.Response
		execution string
	}{
		{name: "ensure scope unavailable not launched", verb: "git", response: core.Response{Code: daemon.CodeUnavailable, Error: "dial failed", Exit: 4}, execution: "not launched"},
		{name: "ensure scope policy rejection not launched", verb: "git", response: core.Response{Code: "E_PREFIX_OWNERSHIP_CONFLICT", Error: "prefix owned by another project", Exit: 1}, execution: "not launched"},
		{name: "git reports gitops exit", verb: "git", response: core.Response{Code: "E_GIT_FAILED", Exit: 1, RawData: []byte(`{"exit_code":128}`)}, execution: "gitops exit 128"},
		{name: "git success", verb: "git", response: core.Response{OK: true, Code: "OK", Exit: 0}, execution: "gitops exit 0"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			report := classifyExecuteResponse(test.verb, test.response)
			if !strings.Contains(strings.ToLower(report.Execution), strings.ToLower(test.execution)) {
				t.Fatalf("execution=%q want containing %q", report.Execution, test.execution)
			}
		})
	}
}

func TestTUISignalLoopSwallowsDuringExecuteAndCancelsWhenIdle(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	signals := make(chan os.Signal, 2)
	var mu sync.Mutex
	running := true
	cancelled := 0
	processed := make(chan struct{}, 2)
	done := make(chan struct{})
	go func() {
		runTUISignalLoop(ctx, signals, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return running
		}, func() {
			mu.Lock()
			cancelled++
			mu.Unlock()
		}, func() { processed <- struct{}{} })
		close(done)
	}()
	signals <- syscall.SIGINT
	select {
	case <-processed:
	case <-testdeadline.After(time.Second):
		t.Fatal("signal loop did not process SIGINT while execute was running")
	}
	mu.Lock()
	if cancelled != 0 {
		mu.Unlock()
		t.Fatal("SIGINT cancelled TUI while execute was running")
	}
	running = false
	mu.Unlock()
	signals <- syscall.SIGINT
	select {
	case <-processed:
	case <-testdeadline.After(time.Second):
		t.Fatal("signal loop did not process SIGINT while idle")
	}
	mu.Lock()
	got := cancelled
	mu.Unlock()
	if got != 1 {
		t.Fatalf("idle SIGINT cancel count=%d", got)
	}
	stop()
	select {
	case <-done:
	case <-testdeadline.After(time.Second):
		t.Fatal("signal loop did not stop with context")
	}
}

type panicExecuteDispatcher struct{}

func (panicExecuteDispatcher) Dispatch(context.Context, daemon.WorktreeScope, core.Request) core.Response {
	panic("execute seam panic")
}

func TestExecuteSuspendAbortAndCallbackPanicClearAtomicGuard(t *testing.T) {
	request, err := parseExecuteRequest("git", `-- fetch origin`)
	if err != nil {
		t.Fatal(err)
	}
	launch := executeLaunch{Entry: executeEntry{Verb: "git", Enabled: true}, Request: request}
	for _, test := range []struct {
		name       string
		dispatcher Dispatcher
		suspend    func(func()) bool
		want       string
	}{
		{name: "suspend false", dispatcher: &executeRouteRecorder{}, suspend: func(func()) bool { return false }, want: "not launched"},
		{name: "callback panic", dispatcher: panicExecuteDispatcher{}, suspend: func(callback func()) bool { callback(); return true }, want: "callback panic"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			var stdout, stderr bytes.Buffer
			runtime := newTUIRuntime(ctx, &tuiSmokeDispatcher{started: make(chan struct{})}, test.dispatcher,
				daemon.WorktreeScope{}, strings.NewReader("\n"), &stdout, &stderr, nil)
			runtime.suspend = test.suspend
			runtime.state.ExecuteRunning = true
			runtime.executeLaunchOnUI(launch)
			if runtime.executeRunning.Load() || runtime.state.ExecuteRunning {
				t.Fatalf("execute guard stuck: atomic=%v state=%v", runtime.executeRunning.Load(), runtime.state.ExecuteRunning)
			}
			if combined := stdout.String() + stderr.String(); !strings.Contains(combined, test.want) {
				t.Fatalf("output=%q want %q", combined, test.want)
			}
			cancel()
			runtime.executor.wait()
		})
	}
}
