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
		notice   = "2 unread (run_command needs BypassSandbox: true)"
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
			checks, counted := 0, ""
			deps := hookCheckDeps{
				getenv:     func(string) string { return "" },
				socketPath: func() (string, error) { return "/nonexistent/fake.sock", nil },
				statSocket: func(string) error { return nil },
				exchange: func(context.Context, string, daemon.RequestFrame) (daemon.ResponseFrame, error) {
					checks++
					return hookCheckReply("2 unread"), nil
				},
				count: func(harness, outcome string) { counted += harness + "/" + outcome },
			}
			var out, errBuf bytes.Buffer
			argv := []string{"--harness", "agy", "--as", "me", "--timeout", "10s"}
			code := runMsgHookCheckWithDeps(context.Background(), argv, nonTTYReader{strings.NewReader(agyPayload(t, tc.payload, tc.replace))}, &out, &errBuf, deps)
			if code != 0 || errBuf.Len() != 0 || strings.TrimSpace(out.String()) != tc.want {
				t.Fatalf("code=%d stderr=%q\n got %s\nwant %s", code, errBuf.String(), out.String(), tc.want)
			}
			if wantChecks := map[bool]int{true: 1}[tc.want != "{}"]; checks != wantChecks {
				t.Errorf("%d daemon calls, want %d: a call registers the session", checks, wantChecks)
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
		argv := []string{"--harness", "claude", "--as", "me", "--timeout", "10s"}
		if code := runMsgHookCheckWithDeps(context.Background(), argv, nonTTYReader{strings.NewReader(tc.stdin)}, &out, nil, deps); code != 0 || out.Len() != 0 {
			t.Errorf("%s: code=%d out=%q", name, code, out.String())
		}
		if counted != tc.want {
			t.Errorf("%s: counted %q, want %q", name, counted, tc.want)
		}
	}
}
