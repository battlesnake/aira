package core

import (
	"encoding/json"
	"strings"
	"testing"

	"aira/internal/domain"
	"aira/internal/runner"
)

func TestMsgDaemonVerbsClassifyAsRouteDaemon(t *testing.T) {
	verbs := []string{
		VerbMsgPost,
		VerbMsgReceipt,
		VerbMsgPoll,
		VerbMsgWait,
		VerbMsgCommit,
		VerbMsgSubscribe,
		VerbMsgUnsubscribe,
		VerbMsgLs,
		VerbMsgShow,
		VerbMsgClose,
		VerbMsgRedact,
		VerbMsgTicketSummary,
		VerbMsgAgents,
	}
	for _, verb := range verbs {
		if !IsMsgDaemonVerb(verb) {
			t.Errorf("IsMsgDaemonVerb(%q) = false, want true", verb)
		}
		canonical, route := Classify(verb, "")
		if canonical != verb || route != RouteDaemon {
			t.Errorf("Classify(%q) = (%q, %v), want (%q, RouteDaemon)", verb, canonical, route, verb)
		}
		if RequiresGitContext(Request{Verb: verb}) {
			t.Errorf("RequiresGitContext(%q) = true, want false", verb)
		}
		if StoreFreeCarved(verb, nil) {
			t.Errorf("StoreFreeCarved(%q) = true, want false", verb)
		}
	}
	if IsMsgDaemonVerb("show") || IsMsgDaemonVerb("msg") || IsMsgDaemonVerb("") {
		t.Fatalf("unexpected true from IsMsgDaemonVerb for non-board verb")
	}
}

func TestResolveBoardIdentityPrecedence(t *testing.T) {
	envOf := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	const (
		claudeUUID = "01957d4a-0000-7000-8000-000000000001"
		agyUUID    = "71d781ac-ec12-4871-bfb4-cc9258f5e578"
	)

	t.Run("explicit wins over everything", func(t *testing.T) {
		got, err := ResolveBoardIdentity(BoardIdentityInput{
			Explicit:   "custom.agent",
			Env:        envOf(map[string]string{"AIRA_AGENT": "env-agent", "AIRA_CONFINE_OWNER": "confine-owner", "CLAUDE_CODE_SESSION_ID": claudeUUID}),
			WorktreeID: "wt-1234",
		})
		if err != nil || got != "custom.agent" {
			t.Fatalf("got (%q, %v), want (custom.agent, nil)", got, err)
		}
	})

	t.Run("explicit invalid refuses with E_MSG_INVALID", func(t *testing.T) {
		_, err := ResolveBoardIdentity(BoardIdentityInput{
			Explicit: "@cwd-foo",
			Env:      envOf(map[string]string{"AIRA_AGENT": "env-agent"}),
		})
		if domain.BoardErrorCode(err) != domain.CodeMsgInvalid {
			t.Fatalf("err=%v, want %s", err, domain.CodeMsgInvalid)
		}
	})

	t.Run("AIRA_AGENT beats AIRA_CONFINE_OWNER", func(t *testing.T) {
		got, err := ResolveBoardIdentity(BoardIdentityInput{
			Env:        envOf(map[string]string{"AIRA_AGENT": "agent-a", "AIRA_CONFINE_OWNER": "owner-b", "CLAUDE_CODE_SESSION_ID": claudeUUID}),
			WorktreeID: "wt-1234",
		})
		if err != nil || got != "agent-a" {
			t.Fatalf("got (%q, %v), want (agent-a, nil)", got, err)
		}
	})

	t.Run("AIRA_CONFINE_OWNER valid beats session env", func(t *testing.T) {
		got, err := ResolveBoardIdentity(BoardIdentityInput{
			Env:        envOf(map[string]string{"AIRA_CONFINE_OWNER": "owner-b", "CLAUDE_CODE_SESSION_ID": claudeUUID}),
			WorktreeID: "wt-1234",
		})
		if err != nil || got != "owner-b" {
			t.Fatalf("got (%q, %v), want (owner-b, nil)", got, err)
		}
	})

	t.Run("inferred @cwd AIRA_CONFINE_OWNER falls through to session ID", func(t *testing.T) {
		got, err := ResolveBoardIdentity(BoardIdentityInput{
			Env:        envOf(map[string]string{"AIRA_CONFINE_OWNER": "@cwd-aira", "ANTIGRAVITY_CONVERSATION_ID": agyUUID}),
			WorktreeID: "wt-1234",
		})
		if err != nil || got != "agy-"+agyUUID {
			t.Fatalf("got (%q, %v), want (%q, nil)", got, err, "agy-"+agyUUID)
		}
	})

	t.Run("attested session IDs across all four harnesses", func(t *testing.T) {
		cases := []struct {
			env  map[string]string
			want string
		}{
			{map[string]string{"CLAUDE_CODE_SESSION_ID": claudeUUID}, "cc-" + claudeUUID},
			{map[string]string{"ANTIGRAVITY_CONVERSATION_ID": agyUUID}, "agy-" + agyUUID},
			{map[string]string{"CODEX_THREAD_ID": "thr_abc123"}, "codex-thr_abc123"},
			{map[string]string{"CODEX_SESSION_ID": "sess-xyz"}, "codex-sess-xyz"},
			{map[string]string{"OPENCODE_SESSION_ID": "oc_42:foo"}, "oc-oc_42-foo"},
		}
		for _, tc := range cases {
			got, err := ResolveBoardIdentity(BoardIdentityInput{Env: envOf(tc.env), MCP: true})
			if err != nil || got != tc.want {
				t.Errorf("env=%v: got (%q, %v), want (%q, nil)", tc.env, got, err, tc.want)
			}
		}
	})

	t.Run("harness stdin ID used when matching harness env unset", func(t *testing.T) {
		got, err := ResolveBoardIdentity(BoardIdentityInput{
			Env:     envOf(nil),
			Harness: "agy",
			StdinID: agyUUID,
		})
		if err != nil || got != "agy-"+agyUUID {
			t.Fatalf("got (%q, %v), want (%q, nil)", got, err, "agy-"+agyUUID)
		}
	})

	t.Run("CLI falls back to worktree ID; MCP refuses with E_MSG_AGENT_REQUIRED", func(t *testing.T) {
		got, err := ResolveBoardIdentity(BoardIdentityInput{
			Env:        envOf(nil),
			WorktreeID: "aira.wt1234",
		})
		if err != nil || got != "aira.wt1234" {
			t.Fatalf("CLI got (%q, %v), want (aira.wt1234, nil)", got, err)
		}
		_, err = ResolveBoardIdentity(BoardIdentityInput{
			Env:        envOf(nil),
			WorktreeID: "aira.wt1234",
			MCP:        true,
		})
		if domain.BoardErrorCode(err) != domain.CodeMsgAgentRequired {
			t.Fatalf("MCP got err=%v, want %s", err, domain.CodeMsgAgentRequired)
		}
	})

	t.Run("overlong session ID is truncated to <=100 bytes", func(t *testing.T) {
		raw := strings.Repeat("a", 150)
		got, ok := runner.FormatSessionIdentity("codex-", raw)
		if !ok || len(got) != domain.MaxMsgIdentityBytes || !strings.HasPrefix(got, "codex-") {
			t.Fatalf("got=(%q, %v) len=%d", got, ok, len(got))
		}
	})
}

func TestBuildMsgRequestsValidation(t *testing.T) {
	req, err := BuildMsgPostRequest(domain.PostInput{
		From:    "agent-a",
		To:      "agent-b",
		Project: "aira",
		Channel: "handoff",
		Ticket:  "AIRA-42",
		Kind:    domain.MessageKindHandoff,
		Refs:    []string{"PR-2", "PR-1"},
		Body:    "ready for review",
	})
	if err != nil {
		t.Fatalf("BuildMsgPostRequest: %v", err)
	}
	if req.Verb != VerbMsgPost || req.Args["from"] != "agent-a" || req.Args["kind"] != "handoff" {
		t.Fatalf("unexpected post request: %+v", req)
	}

	// Semantic receipt guards (nack reason required, seen reason forbidden) are
	// owned exclusively by domain.ReceiptSM.Transition so guard precedence
	// (closed/expired/redacted -> self -> recipient -> reason) is never inverted.
	nackReq, err := BuildMsgReceiptRequest(domain.ReceiptInput{MsgID: "MSG-1", By: "agent-b", State: domain.ReceiptStateNacked})
	if err != nil || nackReq.Verb != VerbMsgReceipt || nackReq.Args["state"] != "nack" {
		t.Fatalf("nack without reason builder: req=%+v err=%v", nackReq, err)
	}
	seenReq, err := BuildMsgReceiptRequest(domain.ReceiptInput{MsgID: "MSG-1", By: "agent-b", State: domain.ReceiptStateSeen, Reason: "hi"})
	if err != nil || seenReq.Verb != VerbMsgReceipt || seenReq.Args["reason"] != "hi" {
		t.Fatalf("seen with reason builder: req=%+v err=%v", seenReq, err)
	}
	// Structural shape errors are still refused by the builder.
	if _, err := BuildMsgReceiptRequest(domain.ReceiptInput{MsgID: "BAD-1", By: "agent-b", State: domain.ReceiptStateAcked}); domain.BoardErrorCode(err) != domain.CodeMsgInvalid {
		t.Fatalf("bad msg_id: err=%v, want %s", err, domain.CodeMsgInvalid)
	}
	if _, err := BuildMsgReceiptRequest(domain.ReceiptInput{MsgID: "MSG-1", By: "", State: domain.ReceiptStateAcked}); domain.BoardErrorCode(err) != domain.CodeMsgAgentRequired {
		t.Fatalf("missing agent: err=%v, want %s", err, domain.CodeMsgAgentRequired)
	}
	// Invalid UTF-8 reason is rejected before json.Marshal coerces it to U+FFFD.
	if _, err := BuildMsgReceiptRequest(domain.ReceiptInput{MsgID: "MSG-1", By: "agent-b", State: domain.ReceiptStateAcked, Reason: string([]byte{0xff})}); domain.BoardErrorCode(err) != domain.CodeMsgInvalid {
		t.Fatalf("invalid UTF-8 reason: err=%v, want %s", err, domain.CodeMsgInvalid)
	}
	if _, err := BuildMsgBatchReceiptRequest([]domain.ReceiptInput{
		{MsgID: "MSG-1", By: "agent-b", State: domain.ReceiptStateAcked},
		{MsgID: "MSG-2", By: "agent-b", State: domain.ReceiptStateAcked, Reason: string([]byte{0xff})},
	}); domain.BoardErrorCode(err) != domain.CodeMsgInvalid {
		t.Fatalf("batch invalid UTF-8 reason: err=%v, want %s", err, domain.CodeMsgInvalid)
	}

	batchReq, err := BuildMsgBatchReceiptRequest([]domain.ReceiptInput{
		{MsgID: "MSG-1", By: "agent-b", State: domain.ReceiptStateAcked},
		{MsgID: "MSG-2", By: "agent-b", State: domain.ReceiptStateAcked},
	})
	if err != nil {
		t.Fatalf("BuildMsgBatchReceiptRequest: %v", err)
	}
	items, ok := batchReq.Args["items"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("batch items=%#v", batchReq.Args["items"])
	}

	waitReq, err := BuildMsgWaitRequest(domain.PollInput{Agent: "agent-b"}, 5000)
	if err != nil {
		t.Fatalf("BuildMsgWaitRequest: %v", err)
	}
	if waitReq.Verb != VerbMsgWait || waitReq.Args["timeout_ms"] != int64(5000) {
		t.Fatalf("unexpected wait request: %+v", waitReq)
	}
}

func TestBoardGuideTopicExistsAndHasRecipes(t *testing.T) {
	guide := []byte(generatedGuide(t))
	section, ok := GuideTopicSection(guide, "board")
	if !ok {
		t.Fatal("board topic missing from generated guide")
	}
	for _, needle := range []string{
		"aira msg wait",
		"aira msg hook-check",
		"aira msg poll",
		"aira_msg",
		"E_MSG_AGENT_REQUIRED",
		"U_MSG_WAIT_TIMEOUT",
		"AIRA_AGENT",
		"ANTIGRAVITY_CONVERSATION_ID",
	} {
		if !strings.Contains(section, needle) {
			t.Errorf("board guide section missing %q", needle)
		}
	}
}

// verifies: AIRA-422
func TestMarkPeerText(t *testing.T) {
	const (
		message  = `{"id":"MSG-1","from":"peer","body":"text"}`
		reason   = `{"msg_id":"MSG-1","by":"peer","state":"nack","reason":"no"}`
		noReason = `{"msg_id":"MSG-1","by":"peer","state":"seen"}`
	)
	for _, tc := range []struct {
		name, verb, data string
		want             bool
	}{
		{"poll empty", VerbMsgPoll, `{"cursor":1,"inbox":[],"receipts":[]}`, false},
		{"poll null lists", VerbMsgPoll, `{"cursor":1,"inbox":null,"receipts":null}`, false},
		{"poll message", VerbMsgPoll, `{"inbox":[` + message + `],"receipts":[]}`, true},
		{"poll receipt reason after a bare one", VerbMsgPoll, `{"inbox":[],"receipts":[` + noReason + `,` + reason + `]}`, true},
		{"poll receipt without a reason", VerbMsgPoll, `{"inbox":[],"receipts":[` + noReason + `]}`, false},
		{"wait message", VerbMsgWait, `{"inbox":[` + message + `],"receipts":[]}`, true},
		{"wait empty", VerbMsgWait, `{"inbox":[],"receipts":[],"eof":true}`, false},
		{"ls empty", VerbMsgLs, `{"messages":[]}`, false},
		{"ls message", VerbMsgLs, `{"messages":[` + message + `]}`, true},
		{"show", VerbMsgShow, message, true},
		{"close", VerbMsgClose, `{"message":` + message + `}`, true},
		{"redact", VerbMsgRedact, `{"message":` + message + `}`, true},
		// The caller's own text and plain counts are not peer text.
		{"post", VerbMsgPost, `{"message":` + message + `}`, false},
		{"receipt", VerbMsgReceipt, `{"receipt":` + reason + `}`, false},
		{"agents", VerbMsgAgents, `{"agents":[{"agent":"peer","projects":["p"],"last_seen":""}],"total":1}`, false},
		{"ticket summary", VerbMsgTicketSummary, `{"open":1,"unacked":1,"total":1}`, false},
		// The absence of peer text was not established, so the reader is told.
		{"unreadable payload", VerbMsgPoll, `{"inbox":"text"}`, true},
	} {
		want := ""
		if tc.want {
			want = PeerTextNotice
		}
		// A payload arrives as wire bytes from the daemon and as a value in process.
		for form, response := range map[string]Response{
			"wire":  {OK: true, Code: "OK", RawData: json.RawMessage(tc.data)},
			"value": {OK: true, Code: "OK", Data: json.RawMessage(tc.data)},
		} {
			if got := MarkPeerText(tc.verb, response).Notice; got != want {
				t.Errorf("%s (%s): notice = %q, want %q", tc.name, form, got, want)
			}
		}
		if got := MarkPeerText(tc.verb, Response{Code: "E_X", RawData: json.RawMessage(tc.data)}).Notice; got != "" {
			t.Errorf("%s: a failed response is marked: %q", tc.name, got)
		}
	}
	if n := len(PeerTextNotice); n > 64 {
		t.Errorf("notice is %d bytes, want about 60", n)
	}
}
