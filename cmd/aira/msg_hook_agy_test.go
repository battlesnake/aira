package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"aira/internal/daemon"
	"aira/internal/domain"
)

// agyPayload returns one hook payload recorded from Antigravity 1.6.4, with the
// given fields replaced.
func agyPayload(t *testing.T, name string, replace map[string]any) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/agy-1.6.4-hook-payloads.json")
	if err != nil {
		t.Fatal(err)
	}
	var recorded map[string]map[string]any
	if err := json.Unmarshal(raw, &recorded); err != nil {
		t.Fatal(err)
	}
	payload := recorded[name]
	if payload == nil {
		t.Fatalf("no recorded payload %q", name)
	}
	for field, value := range replace {
		payload[field] = value
	}
	raw, err = json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// verifies: AIRA-428
//
// Which Antigravity events are a board check, what the hook prints for them, and
// the outcome it counts. One unread item waits in every case.
func TestMsgHookCheckAgyEvents(t *testing.T) {
	clearBoardEnv(t)
	const (
		notice   = "AIRA board: new unread items for this session: 1 (direct 1, subscribed 0, receipts 0). Read them with: aira msg poll --as me (run_command needs BypassSandbox: true)"
		atEnd    = `{"decision":"continue","reason":"` + notice + `"}`
		atStart  = `{"injectSteps":[{"systemMessage":{"systemMessage":"` + notice + `"}}]}`
		swarmEnd = "stop-swarm-worker"
	)
	// Recorded in a worker. A coordinator parked in swarm_wait is a root conversation.
	root := map[string]any{"rootConversationId": "cf6e417d", "conversationId": "cf6e417d"}
	end := func(reason string) map[string]any { return map[string]any{"terminationReason": reason} }
	for _, tc := range []struct {
		name, payload string
		replace       map[string]any
		want, count   string
	}{
		{"plain answer", "stop-answer", nil, atEnd, "nudged"},
		{"parked in a tool", swarmEnd, root, atEnd, "nudged"},
		{"an end not known today", "stop-answer", end("SOMETHING_NEW"), atEnd, "nudged"},
		{"no root id", "stop-answer", map[string]any{"rootConversationId": ""}, atEnd, "nudged"},
		{"long last prompt", "stop-answer", map[string]any{"lastUserInput": strings.Repeat("x", 500_000)}, atEnd, "nudged"},
		{"new session", "turn-start", nil, atStart, "nudged"},
		{"resumed session", "turn-start-resumed", nil, atStart, "nudged"},

		{"model call in mid-turn", "mid-turn", nil, "{}", ""},
		{"subagent starts", "turn-start-subagent", nil, "{}", "subagent"},
		{"subagent ends", "stop-subagent", nil, "{}", "subagent"},
		{"swarm worker ends", swarmEnd, nil, "{}", "subagent"},
		{"already continued", "stop-continuation", nil, "{}", "skipped"},
		{"cancelled", "stop-answer", end("USER_CANCELED"), "{}", "skipped"},
		{"error", "stop-answer", end("ERROR"), "{}", "skipped"},
		{"call limit", "stop-answer", end("MAX_INVOCATIONS"), "{}", "skipped"},
		{"forced call limit", "stop-answer", end("MAX_FORCED_INVOCATIONS"), "{}", "skipped"},
		{"token limit", "stop-answer", end("MAX_TOKEN_BUDGET_EXCEEDED"), "{}", "skipped"},
		{"no reason", "stop-answer", end(""), "{}", "skipped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			polls, counted := 0, ""
			deps := hookCheckDeps{
				getenv:     func(string) string { return "" },
				socketPath: func() (string, error) { return "/nonexistent/fake.sock", nil },
				statSocket: func(string) error { return nil },
				exchange: func(context.Context, string, daemon.RequestFrame) (daemon.ResponseFrame, error) {
					polls++
					raw, _ := json.Marshal(domain.PollResult{Cursor: 7, Inbox: []domain.Message{{ID: "MSG-1", Seq: 7, From: "peer", To: "me"}}})
					return daemon.ResponseFrame{OK: true, Code: "OK", Data: raw}, nil
				},
				count: func(harness, outcome string) { counted += harness + "/" + outcome },
			}
			var out, errBuf bytes.Buffer
			argv := []string{"--harness", "agy", "--as", "me", "--timeout", "10s", "--watermark-dir", t.TempDir()}
			code := runMsgHookCheckWithDeps(context.Background(), argv, nonTTYReader{strings.NewReader(agyPayload(t, tc.payload, tc.replace))}, &out, &errBuf, deps)
			if code != 0 || errBuf.Len() != 0 || strings.TrimSpace(out.String()) != tc.want {
				t.Fatalf("code=%d stderr=%q\n got %s\nwant %s", code, errBuf.String(), out.String(), tc.want)
			}
			if wantPolls := map[bool]int{true: 1}[tc.want != "{}"]; polls != wantPolls {
				t.Errorf("%d polls, want %d: a poll registers the session", polls, wantPolls)
			}
			want := ""
			if tc.count != "" {
				want = "agy/" + tc.count
			}
			if counted != want {
				t.Errorf("counted %q, want %q", counted, want)
			}
		})
	}
}

// verifies: AIRA-428
//
// A check that finds nothing and a check that gives up look the same to the
// harness, so they must be counted apart.
func TestMsgHookCheckCountsQuietAndFailedApart(t *testing.T) {
	clearBoardEnv(t)
	for name, tc := range map[string]struct {
		stdin string
		err   error
		want  string
	}{
		"nothing new":     {`{"stop_hook_active":false}`, nil, "claude/nothing-new"},
		"already blocked": {`{"stop_hook_active":true}`, nil, "claude/skipped"},
		"daemon trouble":  {`{"stop_hook_active":false}`, errors.New("timeout"), "claude/failed"},
		"bad payload":     {`{`, nil, "claude/failed"},
	} {
		counted := ""
		deps := hookCheckDeps{
			getenv:     func(string) string { return "" },
			socketPath: func() (string, error) { return "/nonexistent/fake.sock", nil },
			statSocket: func(string) error { return nil },
			exchange: func(context.Context, string, daemon.RequestFrame) (daemon.ResponseFrame, error) {
				return daemon.ResponseFrame{OK: true, Code: "OK", Data: []byte(`{}`)}, tc.err
			},
			count: func(harness, outcome string) { counted += harness + "/" + outcome },
		}
		var out bytes.Buffer
		argv := []string{"--harness", "claude", "--as", "me", "--timeout", "10s", "--watermark-dir", t.TempDir()}
		if code := runMsgHookCheckWithDeps(context.Background(), argv, nonTTYReader{strings.NewReader(tc.stdin)}, &out, nil, deps); code != 0 || out.Len() != 0 {
			t.Errorf("%s: code=%d out=%q", name, code, out.String())
		}
		if counted != tc.want {
			t.Errorf("%s: counted %q, want %q", name, counted, tc.want)
		}
	}
}
