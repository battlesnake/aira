package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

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
