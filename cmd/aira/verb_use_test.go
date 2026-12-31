package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/store"
	"aira/internal/testdeadline"
)

// captureVerbUse replaces the counter with a recorder for one test.
func captureVerbUse(t *testing.T) *[]string {
	t.Helper()
	var got []string
	previous := countVerbUse
	countVerbUse = func(verb, face, harness string) { got = append(got, verb+"/"+face+"/"+harness) }
	t.Cleanup(func() { countVerbUse = previous })
	return &got
}

// verifies: AIRA-418 — each command line counts as one canonical verb, equal to
// the MCP spelling of the same operation, and text that is not a verb is never
// counted.
func TestCLIVerbUseNamesTheInvokedVerb(t *testing.T) {
	for _, tc := range []struct{ line, want string }{
		{"list status:planned", "list"},
		{"ls", "list"},
		{"new a-title", "create"},
		{"--scope-dir /x --json ready", "ready"},
		{"confine --name a -- make --list", "confine"},
		{"confine --list", "confine-list"},
		{"confine-list", "confine-list"},
		{"confine --kill=a", "confine-kill"},
		{"confine --wait a --diagnose", "confine-wait"},
		{"confine-log a --follow", "confine-log"},
		{"worktree audit", "worktree-audit"},
		{"msg post hello --as a", "msg-post"},
		{"msg list", "msg-ls"},
		{"intel docs q", "intel"},
		{"skill guide", "skill"},
		{"top", "top"},
		{"mcp", "mcp"},
		{"daemon status", "daemon"},
		{"-v", "version"},
		{"list --help", "help"},
		{"", "help"},
		{"help list", "help"},
		// Never counted: aira's own processes, and anything that is not a verb.
		{"daemon", ""},
		{"daemon serve", ""},
		{"__confine-supervise --control c", ""},
		{"tok-3f9a1c77", ""},
		{"tok-3f9a1c77 --help", ""},
		{"msg tok-3f9a1c77", ""},
		{"worktree tok-3f9a1c77", ""},
	} {
		if got := cliVerb(strings.Fields(tc.line)); got != tc.want {
			t.Errorf("aira %s counts as %q, want %q", tc.line, got, tc.want)
		}
	}
}

// verifies: AIRA-418 — no verb of the dispatch table or of the CLI's own option
// table is missing from the counter.
func TestEveryCLIVerbIsCounted(t *testing.T) {
	verbs := map[string]bool{}
	for _, descriptor := range core.DispatchDescriptors() {
		verbs[descriptor.Name] = true
	}
	allowed, _ := parseArgsOptionTables()
	for verb := range allowed {
		verbs[verb] = true
	}
	for verb := range verbs {
		if got := cliVerb([]string{verb}); got == "" {
			t.Errorf("aira %s would not be counted", verb)
		}
	}
}

// verifies: AIRA-418 — the harness kind is the table's name for the session
// variable, never its value; a hook is its own face and its --harness wins.
func TestVerbUseFaceAndHarness(t *testing.T) {
	got := captureVerbUse(t)
	countCLIVerbUse([]string{"ready"})
	countCLIVerbUse([]string{"msg", "hook-check", "--harness", "opencode"}) // counted when the check ends
	countHookCheck("opencode", hookOutcomeFailed)
	t.Setenv("CODEX_THREAD_ID", "0199c5a0-7f5e-7d10-8e53-0242ac120002")
	countCLIVerbUse([]string{"ready"})
	countHookCheck("plain", hookOutcomeNudged)
	countHookCheck("agy", hookOutcomeNothingNew)
	countCLIVerbUse([]string{"no-such-verb"})
	want := []string{"ready/cli/unknown", "msg-hook-check-failed/hook/opencode", "ready/cli/codex", "msg-hook-check-nudged/hook/codex", "msg-hook-check-nothing-new/hook/agy"}
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("counted %q, want %q", *got, want)
	}
}

// verifies: AIRA-418 — one MCP tool call is one count, on the pipelined read path
// and on the ordinary one, for dispatch-table and board tools.
func TestMCPVerbUse(t *testing.T) {
	got := captureVerbUse(t)
	server := newMCPServer(nil)
	server.dispatch = func(context.Context, core.Request, string) core.Response {
		return core.Response{OK: true, Code: "OK"}
	}
	for _, call := range []string{
		`{"name":"aira_list","arguments":{}}`,
		`{"name":"aira_msg","arguments":{"operation":"ls"}}`,
		`{"name":"no_such_tool","arguments":{}}`,
	} {
		server.handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+call+`}`))
	}
	if want := []string{"list/mcp/unknown", "msg-ls/mcp/unknown"}; !reflect.DeepEqual(*got, want) {
		t.Fatalf("counted %q, want %q", *got, want)
	}
	*got = nil
	line := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"aira_list","arguments":{}}}` + "\n"
	if err := server.Serve(context.Background(), strings.NewReader(line), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if want := []string{"list/mcp/unknown"}; !reflect.DeepEqual(*got, want) {
		t.Fatalf("pipelined read counted %q, want %q", *got, want)
	}
}

// verifies: AIRA-418 — an action a person takes in a TUI is counted; a refresh is not.
func TestTUIVerbUseCountsActionsNotRefreshes(t *testing.T) {
	got := captureVerbUse(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	executor := &tuiExecutor{ctx: ctx, dispatcher: &executeRouteRecorder{response: core.Response{OK: true, Code: "OK"}},
		jobs: make(chan tuiJob), messages: make(chan tuiMessage, 1)}
	executor.wg.Add(1)
	go executor.worker()
	executor.jobs <- tuiJob{View: viewTickets}
	<-executor.messages
	executor.jobs <- tuiJob{Palette: &core.Request{Verb: "create"}}
	<-executor.messages
	cancel()
	executor.wg.Wait()
	if want := []string{"create/tui/unknown"}; !reflect.DeepEqual(*got, want) {
		t.Fatalf("counted %q, want %q", *got, want)
	}
}

// verifies: AIRA-418 — a count sent by the CLI entry reaches the daemon's table
// and is read back as JSON and as text; a count the daemon cannot place is dropped.
func TestVerbUseEndToEnd(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_RUNTIME_DIR", shortRuntimeDir(t))
	paths, err := daemon.PathsFromEnv()
	if err != nil {
		t.Fatal(err)
	}

	// No daemon: the count is lost, silently and at once, and none is started.
	started := time.Now()
	sendVerbUse("list", daemon.VerbUseFaceCLI, "codex")
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("a count with no daemon took %s", elapsed)
	}
	var stdout, stderr bytes.Buffer
	if exit := runDaemonCommand([]string{"verb-use", "--json"}, &stdout, &stderr); exit != 4 || !strings.Contains(stdout.String(), daemon.CodeUnavailable) {
		t.Fatalf("read with no daemon: exit=%d stdout=%q, want 4 and %s", exit, stdout.String(), daemon.CodeUnavailable)
	}

	startCommandDaemon(t, daemon.NewServer(paths))
	sendVerbUse("free text", daemon.VerbUseFaceCLI, "codex")
	sendVerbUse("list", "elsewhere", "codex")
	sendVerbUse("list", daemon.VerbUseFaceCLI, "cc-0199c5a0")
	previous := countVerbUse
	countVerbUse = sendVerbUse
	t.Cleanup(func() { countVerbUse = previous })
	countCLIVerbUse([]string{"list"})
	countCLIVerbUse([]string{"list"})

	var report store.VerbUseReport
	deadline := time.Now().Add(testdeadline.Wait(10 * time.Second))
	for {
		stdout.Reset()
		if exit := runDaemonCommand([]string{"verb-use", "--days", "2", "--json"}, &stdout, &stderr); exit != 0 {
			t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
		}
		var envelope struct{ Data store.VerbUseReport }
		if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		report = envelope.Data
		if len(report.Rows) > 0 && report.Rows[0].Count == 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(report.Rows) != 1 || report.CountingSince == "" || report.Days != 2 {
		t.Fatalf("report = %+v, want the one counted verb", report)
	}
	row := report.Rows[0]
	if row.Verb != "list" || row.Face != "cli" || row.Harness != "unknown" || row.Count != 2 {
		t.Fatalf("row = %+v, want list/cli/unknown 2", row)
	}

	stdout.Reset()
	if exit := RunWithDispatcher([]string{"daemon", "verb-use", "--tsv", "verb,count"}, &stdout, &stderr, nil); exit != 0 || stdout.String() != "verb\tcount\nlist\t2\n" {
		t.Fatalf("verb-use --tsv: exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}

	stdout.Reset()
	renderVerbUse(report, &stdout)
	for _, want := range []string{"counting since " + report.CountingSince, "DAY", row.Day + "  list  cli   unknown  2"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("text output lacks %q:\n%s", want, stdout.String())
		}
	}
	for _, args := range [][]string{{"verb-use", "--days", "0"}, {"verb-use", "--days", "x"}, {"verb-use", "--nope"}} {
		if exit := runDaemonCommand(args, io.Discard, io.Discard); exit != 2 {
			t.Errorf("aira daemon %s: exit=%d, want 2", strings.Join(args, " "), exit)
		}
	}
}
