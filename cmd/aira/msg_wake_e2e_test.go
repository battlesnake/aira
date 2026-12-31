package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aira/internal/domain"
	"aira/internal/runner"
)

const wakeE2EUUID = "0199a213-81c0-7800-8aa1-bbab2a035a53"

// runHook runs one hook check as a harness does: the payload on stdin.
func runHook(t *testing.T, harness, payload string, extra ...string) (stdout, stderr string, exit int) {
	t.Helper()
	var out, errBuf bytes.Buffer
	argv := append([]string{"msg", "hook-check", "--harness", harness, "--timeout", "5s"}, extra...)
	exit = runWithInput(argv, &out, &errBuf, nonTTYReader{strings.NewReader(payload)})
	return out.String(), errBuf.String(), exit
}

// A Codex session is reached from the moment its first turn has ended: the hook
// tells the daemon the thread id, the daemon runs codex with it.
//
// verifies: AIRA-435
func TestBoardE2E_CodexIsWokenAfterItsFirstTurn(t *testing.T) {
	paths := setupRealBoardDaemon(t)
	dir := t.TempDir()
	codex, calls := filepath.Join(dir, "codex"), filepath.Join(dir, "calls")
	if err := os.WriteFile(codex, []byte("#!/bin/sh\necho \"$@\" >> "+calls+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runner.CodexWakePathFor(paths.StateHome), fmt.Appendf(nil, `{"binary":%q}`, codex), 0o600); err != nil {
		t.Fatal(err)
	}
	agent := "codex-" + wakeE2EUUID
	if out, errOut, exit := runHook(t, "codex", fmt.Sprintf(`{"hook_event_name":"Stop","session_id":%q,"stop_hook_active":false}`, wakeE2EUUID)); out != "" || exit != 0 {
		t.Fatalf("hook: exit=%d %q %q", exit, out, errOut)
	}
	posted := postTo(t, "agent-a", agent, "for you")
	if posted.Wake == nil || posted.Wake.Result != domain.WakeHanded || posted.Wake.Via != domain.WakeViaCodex {
		t.Fatalf("wake = %+v", posted.Wake)
	}
	got, _ := os.ReadFile(calls)
	if want := "queue --thread " + wakeE2EUUID + " --message " + domain.BoardNotice(agent, domain.UnreadCounts{Direct: 1}) + "\n"; string(got) != want {
		t.Errorf("codex got %q, want %q", got, want)
	}
}

// verifies: AIRA-435
//
// An Antigravity conversation at a terminal is asked for the watcher, exactly
// the command that then wakes it; a run of one prompt never is.
func TestBoardE2E_AgyIsAskedForItsWatcher(t *testing.T) {
	setupRealBoardDaemon(t)
	agent := "agy-" + wakeE2EUUID
	var counted []string
	hook := func(event string, interactive bool) string {
		t.Helper()
		deps := defaultHookCheckDeps()
		deps.interactive = func() bool { return interactive }
		deps.count = func(_, outcome string) { counted = append(counted, outcome) }
		payload := fmt.Sprintf(`{"hookEventName":%q,"invocationNum":0,"conversationId":%q,"rootConversationId":%[2]q,"terminationReason":"NO_TOOL_CALL","continuationActive":false}`, event, wakeE2EUUID)
		var out, errBuf bytes.Buffer
		if exit := runMsgHookCheckWithDeps(t.Context(), []string{"--harness", "agy", "--timeout", "5s"}, nonTTYReader{strings.NewReader(payload)}, &out, &errBuf, deps); exit != 0 {
			t.Fatalf("exit %d %q", exit, errBuf.String())
		}
		return strings.TrimSpace(out.String())
	}
	request := "AIRA board: no message watcher runs for this session. Before you end your turn, start one and leave it running: run_command: aira msg wait --as " + agent + " (WaitMsBeforeAsync: 500, BypassSandbox: true)"
	atEnd := func(text string) string { return `{"decision":"continue","reason":"` + text + `"}` }
	notice := domain.BoardNotice(agent, domain.UnreadCounts{Direct: 1}) + " (run_command needs BypassSandbox: true)"

	for _, event := range []string{"PreInvocation", "Stop"} {
		if got := hook(event, false); got != "{}" {
			t.Errorf("%s in a run of one prompt: %s", event, got)
		}
	}
	if got, want := hook("PreInvocation", true), `{"injectSteps":[{"systemMessage":{"systemMessage":"`+request+`"}}]}`; got != want {
		t.Errorf("turn start:\n got %s\nwant %s", got, want)
	}
	if got := hook("Stop", true); got != atEnd(request) {
		t.Errorf("turn end:\n got %s\nwant %s", got, atEnd(request))
	}
	if got := postTo(t, "agent-a", agent, "for you").Wake; got == nil || got.Result != domain.WakeNotWoken || got.Reason != "no wake channel" {
		t.Errorf("wake = %+v", got)
	}
	if got := hook("Stop", true); got != atEnd(notice+`\n`+request) {
		t.Errorf("turn end with a message:\n got %s\nwant %s", got, atEnd(notice+`\n`+request))
	}
	if got := fmt.Sprint(counted); got != "[nothing-new nothing-new watcher-asked watcher-asked nudged]" {
		t.Errorf("counted %s", got)
	}
}
