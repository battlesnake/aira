package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"aira/internal/daemon"
	"aira/internal/domain"
)

// hookNotice runs one plain hook check and returns what it printed.
func hookNotice(t *testing.T, agent string) string {
	t.Helper()
	var out, errBuf bytes.Buffer
	exit := runWithInput([]string{"msg", "hook-check", "--harness", "plain", "--as", agent, "--timeout", "5s"},
		&out, &errBuf, nonTTYReader{strings.NewReader(`{}`)})
	if exit != 0 {
		t.Fatalf("hook-check exit=%d stderr=%q", exit, errBuf.String())
	}
	return strings.TrimSpace(out.String())
}

func pollAs(t *testing.T, agent string, extra ...string) string {
	t.Helper()
	resp, exit := runMsgCLIJSON(t, append([]string{"poll", "--as", agent}, extra...)...)
	if exit != 0 {
		t.Fatalf("poll exit=%d resp=%+v", exit, resp)
	}
	var ids []string
	for _, m := range decodeRespData[domain.PollResult](t, resp).Inbox {
		ids = append(ids, m.ID)
	}
	return strings.Join(ids, ",")
}

func postTo(t *testing.T, from, to, body string) domain.PostResult {
	t.Helper()
	resp, exit := runMsgCLIJSON(t, "post", body, "--as", from, "--to", to)
	if exit != 0 {
		t.Fatalf("post exit=%d resp=%+v", exit, resp)
	}
	return decodeRespData[domain.PostResult](t, resp)
}

// The command the notice names clears what the notice counted: appendix A of
// docs/plans/2026-12-30-board-wake-after-stop.md with the expectations turned
// round.
//
// verifies: AIRA-435
func TestBoardE2E_ReadingOnceClears(t *testing.T) {
	setupRealBoardDaemon(t)
	want := func(count int) string {
		return fmt.Sprintf("this session: %d (direct %d,", count, count)
	}

	postTo(t, "agent-a", "agent-h", "one")
	if got := hookNotice(t, "agent-h"); !strings.Contains(got, want(1)) || !strings.HasSuffix(got, "aira msg poll --as agent-h") {
		t.Fatalf("first notice = %q", got)
	}
	if got := pollAs(t, "agent-h", "--peek"); got != "MSG-1" {
		t.Fatalf("peek = %q", got)
	}
	if got := pollAs(t, "agent-h"); got != "MSG-1" {
		t.Fatalf("poll = %q", got)
	}
	if got := pollAs(t, "agent-h"); got != "" {
		t.Fatalf("second poll repeats %q", got)
	}
	if got := hookNotice(t, "agent-h"); got != "" {
		t.Fatalf("notice after everything was read = %q", got)
	}

	postTo(t, "agent-a", "agent-h", "two")
	if got := hookNotice(t, "agent-h"); !strings.Contains(got, want(1)) {
		t.Fatalf("notice after one new message = %q", got)
	}
	if got := pollAs(t, "agent-h"); got != "MSG-2" {
		t.Fatalf("poll after one new message = %q", got)
	}
	if got := pollAs(t, "agent-h", "--since", "0"); got != "MSG-1,MSG-2" {
		t.Fatalf("a read message cannot be read again: %q", got)
	}
}

// A scoped view and a wait leave the unread messages unread.
//
// verifies: AIRA-435
func TestBoardE2E_OnlyAnUnscopedPollMovesThePosition(t *testing.T) {
	setupRealBoardDaemon(t)
	postTo(t, "agent-a", "agent-h", "one")
	for _, argv := range [][]string{
		{"poll", "--as", "agent-h", "--since", "0"},
		{"poll", "--as", "agent-h", "--channel", "dev"},
		{"wait", "--as", "agent-h", "--since", "0", "--timeout", "5s"},
	} {
		if resp, exit := runMsgCLIJSON(t, argv...); exit != 0 {
			t.Fatalf("%v: exit=%d resp=%+v", argv, exit, resp)
		}
	}
	if got := pollAs(t, "agent-h"); got != "MSG-1" {
		t.Fatalf("poll after scoped views = %q", got)
	}
}

// An unscoped wait prints the notice and nothing else: it runs in the background,
// where no model may ever see its output, so it neither reads nor receives.
//
// verifies: AIRA-435
func TestBoardE2E_AnUnscopedWaitOnlyWakes(t *testing.T) {
	setupRealBoardDaemon(t)
	posted := postTo(t, "agent-a", "agent-h", "for you")
	if posted.Wake == nil || posted.Wake.Result != domain.WakeNotWoken {
		t.Errorf("wake = %+v, want not-woken", posted.Wake)
	}
	run := func(argv ...string) (string, string, int) {
		var out ttyBuffer
		var errBuf bytes.Buffer
		exit := runWithInput(append([]string{"msg"}, argv...), &out, &errBuf, strings.NewReader(""))
		return out.String(), errBuf.String(), exit
	}
	out, errOut, exit := run("wait", "--as", "agent-h", "--timeout", "5s")
	if want := domain.BoardNotice("agent-h", domain.UnreadCounts{Direct: 1}) + "\n"; exit != 0 || out != want || errOut != "" {
		t.Fatalf("wait: exit=%d stdout=%q stderr=%q, want %q", exit, out, errOut, want)
	}
	out, _, _ = run("show", "MSG-1")
	if !strings.Contains(out, "received: not yet\n  wake: handed via waiter 20") {
		t.Errorf("show after the wake:\n%s", out)
	}
	if out, _, exit := run("wait", "--as", "agent-h", "--timeout", "300ms"); exit != 3 {
		t.Errorf("woken again at once: exit=%d %q", exit, out)
	}
	if out, errOut, _ := run("post", "more", "--as", "agent-a", "--to", "agent-h"); !strings.Contains(out, " wake=waiting: woken 20") && !strings.Contains(errOut, "not woken") {
		t.Errorf("second post: %q %q", out, errOut)
	}
	if got := pollAs(t, "agent-h"); got != "MSG-1,MSG-2" {
		t.Errorf("poll = %q", got)
	}

	// The owner's switch: a waiter that connects ends at once without a word.
	paths, err := daemon.PathsFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.SetBoardWake(paths, true); err != nil {
		t.Fatal(err)
	}
	if out, errOut, exit := run("wait", "--as", "agent-h", "--timeout", "5s"); out != "" || errOut != "" || exit != 0 {
		t.Errorf("wait while wakes are off: exit=%d %q %q", exit, out, errOut)
	}
}

// verifies: AIRA-435
func TestTheTwoPhaseCursorIsGone(t *testing.T) {
	setupRealBoardDaemon(t)
	for _, argv := range [][]string{
		{"poll", "--as", "a", "--auto-commit"},
		{"poll", "--as", "a", "--commit", "1"},
		{"wait", "--as", "a", "--auto-commit", "--timeout", "1s"},
		{"commit", "1", "--as", "a"},
	} {
		if resp, exit := runMsgCLIJSON(t, argv...); exit != 2 || resp.Code != domain.CodeMsgInvalid || !strings.Contains(resp.Error, "unknown") {
			t.Errorf("%v: exit=%d code=%s error=%q, want it refused as unknown", argv, exit, resp.Code, resp.Error)
		}
	}
}
