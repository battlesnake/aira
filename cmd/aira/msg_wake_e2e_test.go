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
