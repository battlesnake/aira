package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
)

type ttyBuffer struct {
	bytes.Buffer
}

func (ttyBuffer) IsTerminal() bool { return true }

type nonTTYReader struct {
	*strings.Reader
}

func (nonTTYReader) IsTerminal() bool { return false }

func clearBoardEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"AIRA_AGENT",
		"AIRA_CONFINE_OWNER",
		"CLAUDE_CODE_SESSION_ID",
		"ANTIGRAVITY_CONVERSATION_ID",
		"CODEX_THREAD_ID",
		"CODEX_SESSION_ID",
		"OPENCODE_SESSION_ID",
	} {
		t.Setenv(k, "")
	}
}

func TestWaitClientSMTransitions(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 22, 0, 0, 0, time.UTC)

	t.Run("Init -> Exchanging -> GotEvents -> Done(0)", func(t *testing.T) {
		sm := newWaitClientSM(t0, 10*time.Second, 50*time.Millisecond, 200*time.Millisecond)
		if sm.State() != "init" {
			t.Fatalf("state=%s, want init", sm.State())
		}
		act, err := sm.Transition(waitClientEvent{kind: waitEventStart}, t0)
		if err != nil || act.kind != waitActionExchange || !act.hasBudget || act.timeout != 10*time.Second {
			t.Fatalf("start act=%+v err=%v", act, err)
		}
		if sm.State() != "exchanging" || sm.Attempts() != 1 {
			t.Fatalf("state=%s attempts=%d", sm.State(), sm.Attempts())
		}
		res := &msgWaitWireResult{PollResult: domain.PollResult{
			Cursor: 5,
			Inbox:  []domain.Message{{ID: "MSG-1", Seq: 5, From: "a", Body: "hi"}},
		}}
		act, err = sm.Transition(waitClientEvent{kind: waitEventGotEvents, result: res}, t0.Add(time.Second))
		if err != nil || act.kind != waitActionDone || act.exitCode != 0 || sm.State() != "done" || sm.ExitCode() != 0 {
			t.Fatalf("gotEvents act=%+v err=%v state=%s", act, err, sm.State())
		}
		// Terminal state refuses further events.
		if _, err := sm.Transition(waitClientEvent{kind: waitEventStart}, t0.Add(2*time.Second)); err == nil {
			t.Fatal("expected error transitioning out of terminal done state")
		}
	})

	t.Run("DaemonEOF empty reconnects with backoff within total timeout", func(t *testing.T) {
		sm := newWaitClientSM(t0, 5*time.Second, 50*time.Millisecond, 200*time.Millisecond)
		_, _ = sm.Transition(waitClientEvent{kind: waitEventStart}, t0)

		act, err := sm.Transition(waitClientEvent{
			kind:   waitEventDaemonEOF,
			result: &msgWaitWireResult{PollResult: domain.PollResult{Cursor: 1}, EOF: true},
		}, t0.Add(time.Second))
		if err != nil || act.kind != waitActionSleep || act.sleep != 50*time.Millisecond || sm.State() != "backoff" {
			t.Fatalf("eof act=%+v err=%v state=%s", act, err, sm.State())
		}

		// Invalid event in backoff state rejected.
		if _, err := sm.Transition(waitClientEvent{kind: waitEventGotEvents}, t0.Add(time.Second)); err == nil {
			t.Fatal("expected error for gotEvents in backoff state")
		}

		act, err = sm.Transition(waitClientEvent{kind: waitEventBackoffElapsed}, t0.Add(time.Second+50*time.Millisecond))
		if err != nil || act.kind != waitActionExchange || act.timeout != 3950*time.Millisecond || sm.Attempts() != 2 {
			t.Fatalf("reconnect act=%+v err=%v attempts=%d", act, err, sm.Attempts())
		}

		// Second EOF past deadline finishes with U_MSG_WAIT_TIMEOUT (exit 3).
		act, err = sm.Transition(waitClientEvent{
			kind:   waitEventDaemonEOF,
			result: &msgWaitWireResult{EOF: true},
		}, t0.Add(6*time.Second))
		if err != nil || act.kind != waitActionDone || act.exitCode != 3 || act.errResp == nil || act.errResp.Code != domain.CodeMsgWaitTimeout {
			t.Fatalf("expired eof act=%+v err=%v", act, err)
		}
	})

	t.Run("DaemonEOF carrying events finishes immediately exit 0", func(t *testing.T) {
		sm := newWaitClientSM(t0, 5*time.Second, 50*time.Millisecond, 200*time.Millisecond)
		_, _ = sm.Transition(waitClientEvent{kind: waitEventStart}, t0)
		act, err := sm.Transition(waitClientEvent{
			kind: waitEventDaemonEOF,
			result: &msgWaitWireResult{
				PollResult: domain.PollResult{
					Cursor: 7,
					Inbox:  []domain.Message{{ID: "MSG-7", Seq: 7, From: "a", Body: "arrived"}},
				},
				EOF: true,
			},
		}, t0.Add(time.Second))
		if err != nil || act.kind != waitActionDone || act.exitCode != 0 {
			t.Fatalf("eof with events act=%+v err=%v", act, err)
		}
	})

	t.Run("Fatal error exits immediately with code bucket", func(t *testing.T) {
		sm := newWaitClientSM(t0, 5*time.Second, 50*time.Millisecond, 200*time.Millisecond)
		_, _ = sm.Transition(waitClientEvent{kind: waitEventStart}, t0)
		fatal := &core.Response{Code: domain.CodeMsgCursorAhead, Error: "E_MSG_CURSOR_AHEAD: ahead", Exit: 2}
		act, err := sm.Transition(waitClientEvent{kind: waitEventFatal, resp: fatal}, t0.Add(time.Second))
		if err != nil || act.kind != waitActionDone || act.exitCode != 2 {
			t.Fatalf("fatal act=%+v err=%v", act, err)
		}
	})

	t.Run("Signal exits 130 from any non-terminal state", func(t *testing.T) {
		sm := newWaitClientSM(t0, 0, 50*time.Millisecond, 200*time.Millisecond)
		_, _ = sm.Transition(waitClientEvent{kind: waitEventStart}, t0)
		act, err := sm.Transition(waitClientEvent{kind: waitEventSignal}, t0.Add(time.Second))
		if err != nil || act.kind != waitActionDone || act.exitCode != 130 {
			t.Fatalf("signal act=%+v err=%v", act, err)
		}
	})

	t.Run("Transient error past deadline without seeing daemon returns exit 4", func(t *testing.T) {
		sm := newWaitClientSM(t0, 100*time.Millisecond, 50*time.Millisecond, 200*time.Millisecond)
		_, _ = sm.Transition(waitClientEvent{kind: waitEventStart}, t0)
		unavail := &core.Response{Code: daemon.CodeUnavailable, Error: "E_DAEMON_UNAVAILABLE: down", Exit: 4}
		act, err := sm.Transition(waitClientEvent{kind: waitEventTransient, resp: unavail}, t0.Add(200*time.Millisecond))
		if err != nil || act.kind != waitActionDone || act.exitCode != 4 || act.errResp.Code != daemon.CodeUnavailable {
			t.Fatalf("unavail act=%+v err=%v", act, err)
		}
	})
}

func TestRunMsgWaitLoopReconnectsOnDaemonEOFAndHandlesTimeoutAndSignal(t *testing.T) {
	t.Run("reconnects on eof:true and delivers events on second attempt", func(t *testing.T) {
		now := time.Date(2026, 12, 22, 22, 0, 0, 0, time.UTC)
		calls := 0
		var sleeps []time.Duration
		deps := msgWaitDeps{
			now: func() time.Time { return now },
			sleep: func(_ context.Context, d time.Duration) bool {
				sleeps = append(sleeps, d)
				now = now.Add(d)
				return true
			},
			minBackoff: 10 * time.Millisecond,
			maxBackoff: 100 * time.Millisecond,
			exchange: func(_ context.Context, _ string, frame daemon.RequestFrame) (daemon.ResponseFrame, error) {
				calls++
				if frame.Request.Verb != core.VerbMsgWait {
					t.Fatalf("verb=%q, want %s", frame.Request.Verb, core.VerbMsgWait)
				}
				if calls == 1 {
					raw, _ := json.Marshal(msgWaitWireResult{PollResult: domain.PollResult{Cursor: 3, Inbox: []domain.Message{}, Receipts: []domain.Receipt{}}, EOF: true})
					return daemon.ResponseFrame{OK: true, Code: "OK", Data: raw}, nil
				}
				raw, _ := json.Marshal(msgWaitWireResult{
					PollResult: domain.PollResult{
						Cursor: 4,
						Inbox:  []domain.Message{{ID: "MSG-4", Seq: 4, From: "peer", Kind: domain.MessageKindHandoff, Body: "done"}},
					},
				})
				return daemon.ResponseFrame{OK: true, Code: "OK", Data: raw}, nil
			},
		}

		var stdout, stderr bytes.Buffer
		exit := runMsgWaitLoop(context.Background(), domain.PollInput{Agent: "agent-b"}, 5*time.Second, true, &stdout, &stderr, nil, deps)
		if exit != 0 {
			t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
		}
		if calls != 2 || len(sleeps) != 1 || sleeps[0] != 10*time.Millisecond {
			t.Fatalf("calls=%d sleeps=%v, want 2 calls and 1 sleep", calls, sleeps)
		}
		if !strings.Contains(stdout.String(), `"MSG-4"`) {
			t.Fatalf("stdout missing MSG-4: %s", stdout.String())
		}
	})

	t.Run("daemon U_MSG_WAIT_TIMEOUT returns exit 3", func(t *testing.T) {
		deps := msgWaitDeps{
			exchange: func(_ context.Context, _ string, _ daemon.RequestFrame) (daemon.ResponseFrame, error) {
				return daemon.ResponseFrame{OK: false, Code: domain.CodeMsgWaitTimeout, Error: "U_MSG_WAIT_TIMEOUT: quiet", Exit: 3}, nil
			},
		}
		var stdout, stderr bytes.Buffer
		exit := runMsgWaitLoop(context.Background(), domain.PollInput{Agent: "agent-b"}, time.Second, true, &stdout, &stderr, nil, deps)
		if exit != 3 || !strings.Contains(stdout.String(), domain.CodeMsgWaitTimeout) {
			t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
		}
	})

	t.Run("context cancel returns exit 130", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		deps := msgWaitDeps{
			exchange: func(exCtx context.Context, _ string, _ daemon.RequestFrame) (daemon.ResponseFrame, error) {
				cancel()
				<-exCtx.Done()
				return daemon.ResponseFrame{}, exCtx.Err()
			},
		}
		var stdout, stderr bytes.Buffer
		exit := runMsgWaitLoop(ctx, domain.PollInput{Agent: "agent-b"}, 5*time.Second, true, &stdout, &stderr, nil, deps)
		if exit != 130 {
			t.Fatalf("exit=%d, want 130", exit)
		}
	})
}

func TestMsgCLISubverbs(t *testing.T) {
	clearBoardEnv(t)

	var mu sync.Mutex
	var captured []core.Request
	dispatcher := dispatcherFunc(func(_ context.Context, scope daemon.WorktreeScope, req core.Request) core.Response {
		if scope.Root != "" || scope.ProjectID != "" {
			t.Errorf("board verb %q received non-empty WorktreeScope: %+v", req.Verb, scope)
		}
		mu.Lock()
		captured = append(captured, req)
		mu.Unlock()

		switch req.Verb {
		case core.VerbMsgPost:
			return core.Response{OK: true, Code: "OK", Data: domain.PostResult{
				Message: domain.Message{
					ID: "MSG-1", Seq: 1, From: fmt.Sprint(req.Args["from"]),
					To: fmt.Sprint(req.Args["to"]), Project: fmt.Sprint(req.Args["project"]),
					Kind: domain.MessageKind(fmt.Sprint(req.Args["kind"])), Body: fmt.Sprint(req.Args["body"]),
					State: domain.MessageStateOpen,
				},
			}}
		case core.VerbMsgReceipt:
			if items, ok := req.Args["items"].([]any); ok {
				results := make([]domain.ReceiptResult, len(items))
				for i, raw := range items {
					m := raw.(map[string]any)
					results[i] = domain.ReceiptResult{
						Receipt: domain.Receipt{
							MsgID: fmt.Sprint(m["msg_id"]), Seq: int64(10 + i),
							By: fmt.Sprint(m["by"]), State: domain.ReceiptState(fmt.Sprint(m["state"])),
						},
					}
				}
				return core.Response{OK: true, Code: "OK", Data: map[string]any{"results": results}}
			}
			msgID := fmt.Sprint(req.Args["msg_id"])
			by := fmt.Sprint(req.Args["by"])
			state := domain.ReceiptState(fmt.Sprint(req.Args["state"]))
			reason, _ := req.Args["reason"].(string)
			parent, _ := domain.NewMessageSM(msgID, "agent-a", "", nil)
			rsm, _ := domain.NewReceiptSM(msgID, by)
			evKind, _ := domain.ReceiptEventKindFromState(state)
			if _, trErr := rsm.Transition(&parent, domain.ReceiptEvent{
				Kind: evKind, By: by, Reason: reason, Now: time.Now().UTC(),
			}); trErr != nil {
				return boardErrorResponse(trErr)
			}
			return core.Response{OK: true, Code: "OK", Data: domain.ReceiptResult{
				Receipt: domain.Receipt{
					MsgID: msgID, Seq: 2,
					By: by, State: state, Reason: reason,
				},
			}}
		case core.VerbMsgPoll:
			if req.Args["agent"] == "empty-agent" {
				return core.Response{OK: true, Code: "OK", Data: domain.PollResult{
					Cursor: 5, Inbox: []domain.Message{}, Receipts: []domain.Receipt{},
				}}
			}
			return core.Response{OK: true, Code: "OK", Data: domain.PollResult{
				Cursor: 6, CursorState: domain.CursorStatePending,
				Inbox:    []domain.Message{{ID: "MSG-1", Seq: 6, From: "a", Kind: domain.MessageKindFYI, Body: "hello"}},
				Receipts: []domain.Receipt{},
			}}
		case core.VerbMsgWait:
			return core.Response{OK: true, Code: "OK", Data: msgWaitWireResult{
				PollResult: domain.PollResult{
					Cursor: 7,
					Inbox:  []domain.Message{{ID: "MSG-7", Seq: 7, From: "a", Kind: domain.MessageKindHandoff, Body: "woken"}},
				},
			}}
		case core.VerbMsgSubscribe:
			return core.Response{OK: true, Code: "OK", Data: domain.SubscriptionRecord{
				Agent:   fmt.Sprint(req.Args["agent"]),
				Active:  true,
				Filters: domain.SubscriptionFilters{Projects: []string{"aira"}, IncludeDirect: true, IncludeReceipts: true},
			}}
		case core.VerbMsgUnsubscribe:
			return core.Response{OK: true, Code: "OK", Data: domain.SubscriptionRecord{Agent: fmt.Sprint(req.Args["agent"]), Active: false}}
		case core.VerbMsgLs:
			return core.Response{OK: true, Code: "OK", Data: map[string]any{
				"messages": []domain.Message{{ID: "MSG-1", Seq: 1, From: "a", Kind: domain.MessageKindFYI, Body: "hello", State: domain.MessageStateOpen}},
			}}
		case core.VerbMsgShow:
			return core.Response{OK: true, Code: "OK", Data: domain.Message{
				ID: "MSG-1", Seq: 1, From: "a", Kind: domain.MessageKindFYI, Body: "full body", State: domain.MessageStateOpen,
			}}
		case core.VerbMsgClose:
			return core.Response{OK: true, Code: "OK", Data: domain.CloseResult{
				Message: domain.Message{ID: "MSG-1", State: domain.MessageStateClosed, ClosedBy: fmt.Sprint(req.Args["by"])},
			}}
		case core.VerbMsgRedact:
			return core.Response{OK: true, Code: "OK", Data: domain.RedactResult{
				Message: domain.Message{ID: "MSG-1", State: domain.MessageStateRedacted, Body: domain.RedactedMsgBody},
			}}
		case core.VerbMsgCommit:
			return core.Response{OK: true, Code: "OK", Data: domain.CommitCursorResult{
				Agent: fmt.Sprint(req.Args["agent"]), State: domain.CursorStateClean, CommittedSeq: 6, DeliveredSeq: 6,
			}}
		default:
			return core.Response{Code: "E_UNKNOWN_VERB", Error: "unknown: " + req.Verb, Exit: 2}
		}
	})

	run := func(argv ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		code := RunWithDispatcher(argv, &out, &errBuf, dispatcher)
		return code, out.String(), errBuf.String()
	}

	// 1. post (explicit project + ttl + refs + idempotency-key)
	code, out, errOut := run("msg", "post", "Parser fix ready", "--as", "agent-a", "--to", "agent-b", "--project", "aira", "--channel", "handoff", "--ticket", "AIRA-42", "--kind", "handoff", "--ref", "PR-99", "--ref", "MSG-12", "--ttl", "30m", "--idempotency-key", "k1")
	if code != 0 || !strings.Contains(out, `"MSG-1"`) {
		t.Fatalf("post: code=%d out=%q err=%q", code, out, errOut)
	}
	last := captured[len(captured)-1]
	if last.Args["ttl_seconds"] != float64(1800) || last.Args["idempotency_key"] != "k1" || last.Args["project"] != "aira" {
		t.Fatalf("post args=%+v", last.Args)
	}

	// 2. post auto-infers project from .aira/config when omitted; empty outside repo
	tmpRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tmpRepo, ".aira"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpRepo, ".aira", "config"), []byte(`{"schema":1,"project":{"slug":"inferred-proj","prefixes":["INF"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Create a non-repo temp dir to confirm outside-repo works with empty project.
	outsideDir := t.TempDir()
	code, _, errOut = run("--scope-dir", outsideDir, "msg", "post", "outside repo", "--as", "agent-a")
	if code != 0 {
		t.Fatalf("post outside repo: code=%d err=%q", code, errOut)
	}
	if p, _ := captured[len(captured)-1].Args["project"].(string); p != "" {
		t.Fatalf("outside repo inferred project=%q, want empty", p)
	}

	// 3. ack single + batch
	code, out, errOut = run("msg", "ack", "MSG-1", "--as", "agent-b", "--reason", "on it")
	if code != 0 || !strings.Contains(out, `"ack"`) {
		t.Fatalf("ack single: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut = run("msg", "ack", "MSG-1", "MSG-2", "MSG-3", "--as", "agent-b")
	if code != 0 || !strings.Contains(out, `"MSG-3"`) {
		t.Fatalf("ack batch: code=%d out=%q err=%q", code, out, errOut)
	}

	// 4. nack requires reason; seen forbids reason; done works
	code, out, _ = run("msg", "nack", "MSG-1", "--as", "agent-b")
	if code != 2 || !strings.Contains(out, domain.CodeMsgReasonRequired) {
		t.Fatalf("nack missing reason: code=%d out=%q", code, out)
	}
	code, _, errOut = run("msg", "nack", "MSG-1", "--as", "agent-b", "--reason", "blocked")
	if code != 0 {
		t.Fatalf("nack: code=%d err=%q", code, errOut)
	}
	code, out, _ = run("msg", "seen", "MSG-1", "--as", "agent-b", "--reason", "nope")
	if code != 2 || !strings.Contains(out, domain.CodeMsgInvalid) {
		t.Fatalf("seen with reason: code=%d out=%q", code, out)
	}
	code, _, errOut = run("msg", "seen", "MSG-1", "--as", "agent-b")
	if code != 0 {
		t.Fatalf("seen: code=%d err=%q", code, errOut)
	}
	code, _, errOut = run("msg", "done", "MSG-1", "--as", "agent-b", "--reason", "merged")
	if code != 0 {
		t.Fatalf("done: code=%d err=%q", code, errOut)
	}

	// 5. poll --quiet-empty prints 0 bytes when empty, prints when non-empty
	code, out, errOut = run("msg", "poll", "--as", "empty-agent", "--quiet-empty")
	if code != 0 || out != "" || errOut != "" {
		t.Fatalf("poll quiet-empty: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut = run("msg", "poll", "--as", "agent-b", "--quiet-empty", "--commit", "5", "--full")
	if code != 0 || !strings.Contains(out, `"MSG-1"`) {
		t.Fatalf("poll non-empty: code=%d out=%q err=%q", code, out, errOut)
	}

	// 6. wait, subscribe, unsubscribe, ls, show, close, redact, commit, help
	for _, argv := range [][]string{
		{"msg", "wait", "--as", "agent-b", "--timeout", "2s", "--auto-commit"},
		{"msg", "subscribe", "--as", "agent-b", "--project", "aira", "--channel", "handoff"},
		{"msg", "unsubscribe", "--as", "agent-b"},
		{"msg", "ls", "--project", "aira", "--state", "all", "--limit", "10"},
		{"msg", "show", "MSG-1"},
		{"msg", "close", "MSG-1", "--as", "agent-a", "--force"},
		{"msg", "redact", "MSG-1", "--as", "agent-a"},
		{"msg", "commit", "6", "--as", "agent-b", "--reset-cursor"},
		{"msg", "help"},
	} {
		code, out, errOut = run(argv...)
		if code != 0 || out == "" {
			t.Fatalf("%v: code=%d out=%q err=%q", argv, code, out, errOut)
		}
	}

	// 7. Human TTY rendering sanity check
	var ttyOut ttyBuffer
	var ttyErr bytes.Buffer
	if code := RunWithDispatcher([]string{"msg", "poll", "--as", "agent-b"}, &ttyOut, &ttyErr, dispatcher); code != 0 {
		t.Fatalf("human poll code=%d err=%q", code, ttyErr.String())
	}
	if !strings.Contains(ttyOut.String(), "cursor=6 inbox=1 receipts=0") || !strings.Contains(ttyOut.String(), "[MSG-1 seq=6 fyi from=a]") {
		t.Fatalf("unexpected human poll output:\n%s", ttyOut.String())
	}
}

func TestMsgHookCheckAllHarnessesAndGuards(t *testing.T) {
	clearBoardEnv(t)

	newTestSocket := func(t *testing.T) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "daemon.sock")
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("daemon down skips in <1ms without calling exchange (fail-open silent)", func(t *testing.T) {
		exchanged := false
		deps := hookCheckDeps{
			getenv:     func(string) string { return "" },
			socketPath: func() (string, error) { return filepath.Join(t.TempDir(), "missing.sock"), nil },
			statSocket: func(p string) error { _, err := os.Stat(p); return err },
			exchange: func(context.Context, string, daemon.RequestFrame) (daemon.ResponseFrame, error) {
				exchanged = true
				return daemon.ResponseFrame{}, errors.New("should never be called")
			},
		}
		var out, errBuf bytes.Buffer
		code := runMsgHookCheckWithDeps(context.Background(), []string{"--harness", "claude", "--as", "agent-a"}, nonTTYReader{strings.NewReader(`{}`)}, &out, &errBuf, deps)
		if code != 0 || out.Len() != 0 || errBuf.Len() != 0 || exchanged {
			t.Fatalf("code=%d out=%q err=%q exchanged=%v", code, out.String(), errBuf.String(), exchanged)
		}

		// With --debug-stderr, diagnostic goes to stderr while still exiting 0.
		out.Reset()
		errBuf.Reset()
		code = runMsgHookCheckWithDeps(context.Background(), []string{"--harness", "agy", "--as", "agent-a", "--debug-stderr"}, nonTTYReader{strings.NewReader(`{"terminationReason":"NO_TOOL_CALL","continuationActive":false}`)}, &out, &errBuf, deps)
		if code != 0 || out.String() != "{}" || !strings.Contains(errBuf.String(), "daemon socket unavailable") {
			t.Fatalf("agy daemon down debug: code=%d out=%q err=%q", code, out.String(), errBuf.String())
		}
	})

	t.Run("Layer-1 stdin guards skip without contacting daemon", func(t *testing.T) {
		sock := newTestSocket(t)
		exchanged := false
		deps := hookCheckDeps{
			getenv:     func(string) string { return "" },
			socketPath: func() (string, error) { return sock, nil },
			exchange: func(context.Context, string, daemon.RequestFrame) (daemon.ResponseFrame, error) {
				exchanged = true
				return daemon.ResponseFrame{}, nil
			},
		}
		cases := []struct {
			harness   string
			stdinJSON string
			wantOut   string
		}{
			{"claude", `{"stop_hook_active":true,"session_id":"01957d4a-0000-7000-8000-000000000001"}`, ""},
			{"codex", `{"stop_hook_active":true,"session_id":"thr-1"}`, ""},
			{"agy", `{"terminationReason":"TOOL_CALL","continuationActive":false,"conversationId":"c1"}`, "{}"},
			{"agy", `{"terminationReason":"NO_TOOL_CALL","continuationActive":true,"conversationId":"c1"}`, "{}"},
			{"agy", ``, "{}"},
		}
		for _, tc := range cases {
			var out, errBuf bytes.Buffer
			code := runMsgHookCheckWithDeps(context.Background(), []string{"--harness", tc.harness, "--as", "agent-a"}, nonTTYReader{strings.NewReader(tc.stdinJSON)}, &out, &errBuf, deps)
			if code != 0 || out.String() != tc.wantOut || errBuf.Len() != 0 || exchanged {
				t.Errorf("%s (%s): code=%d out=%q err=%q exchanged=%v", tc.harness, tc.stdinJSON, code, out.String(), errBuf.String(), exchanged)
			}
		}
	})

	t.Run("all 5 harnesses format nudges + Layer-2 watermark prevents loop", func(t *testing.T) {
		sock := newTestSocket(t)
		harnesses := []struct {
			name      string
			stdinJSON string
			wantAgent string
			check     func(t *testing.T, out string)
		}{
			{
				name:      "claude",
				stdinJSON: `{"stop_hook_active":false,"session_id":"01957d4a-0000-7000-8000-000000000001"}`,
				wantAgent: "cc-01957d4a-0000-7000-8000-000000000001",
				check: func(t *testing.T, out string) {
					var m map[string]any
					if err := json.Unmarshal([]byte(out), &m); err != nil {
						t.Fatalf("claude json: %v (%q)", err, out)
					}
					if len(m) != 2 || m["decision"] != "block" || !strings.Contains(fmt.Sprint(m["reason"]), "MSG-9") {
						t.Fatalf("claude payload=%v", m)
					}
				},
			},
			{
				name:      "codex",
				stdinJSON: `{"stop_hook_active":false,"session_id":"thr-abc"}`,
				wantAgent: "codex-thr-abc",
				check: func(t *testing.T, out string) {
					var m map[string]any
					if err := json.Unmarshal([]byte(out), &m); err != nil {
						t.Fatalf("codex json: %v (%q)", err, out)
					}
					// Strict deny_unknown_fields check: ONLY decision + reason.
					if len(m) != 2 || m["decision"] != "block" || !strings.Contains(fmt.Sprint(m["reason"]), "MSG-9") {
						t.Fatalf("codex payload=%v", m)
					}
				},
			},
			{
				name:      "agy",
				stdinJSON: `{"terminationReason":"NO_TOOL_CALL","continuationActive":false,"conversationId":"71d781ac-ec12-4871-bfb4-cc9258f5e578"}`,
				wantAgent: "agy-71d781ac-ec12-4871-bfb4-cc9258f5e578",
				check: func(t *testing.T, out string) {
					var m map[string]any
					if err := json.Unmarshal([]byte(out), &m); err != nil {
						t.Fatalf("agy json: %v (%q)", err, out)
					}
					if len(m) != 2 || m["decision"] != "continue" || !strings.Contains(fmt.Sprint(m["reason"]), "MSG-9") {
						t.Fatalf("agy payload=%v", m)
					}
				},
			},
			{
				name:      "opencode",
				stdinJSON: `{"sessionID":"ses_99"}`,
				wantAgent: "oc-ses_99",
				check: func(t *testing.T, out string) {
					var m map[string]any
					if err := json.Unmarshal([]byte(out), &m); err != nil {
						t.Fatalf("opencode json: %v (%q)", err, out)
					}
					if len(m) != 1 || !strings.Contains(fmt.Sprint(m["nudge"]), "MSG-9") {
						t.Fatalf("opencode payload=%v", m)
					}
				},
			},
			{
				name:      "plain",
				stdinJSON: ``,
				wantAgent: "plain-agent",
				check: func(t *testing.T, out string) {
					if !strings.Contains(out, "MSG-9") || !strings.Contains(out, "aira msg poll --as plain-agent") {
						t.Fatalf("plain output=%q", out)
					}
				},
			},
		}

		for _, h := range harnesses {
			t.Run(h.name, func(t *testing.T) {
				wmDir := t.TempDir()
				var gotAgent string
				deps := hookCheckDeps{
					getenv:     func(string) string { return "" },
					socketPath: func() (string, error) { return sock, nil },
					discoverWT: func(context.Context, string) string { return "" },
					exchange: func(_ context.Context, _ string, frame daemon.RequestFrame) (daemon.ResponseFrame, error) {
						gotAgent = fmt.Sprint(frame.Request.Args["agent"])
						if frame.Request.Args["peek"] != true {
							t.Fatalf("hook-check must always set peek=true: %+v", frame.Request.Args)
						}
						raw, _ := json.Marshal(domain.PollResult{
							Cursor: 10,
							Inbox:  []domain.Message{{ID: "MSG-9", Seq: 10, From: "peer", Kind: domain.MessageKindHandoff, Body: "please review"}},
						})
						return daemon.ResponseFrame{OK: true, Code: "OK", Data: raw}, nil
					},
				}

				argv := []string{"--harness", h.name, "--watermark-dir", wmDir}
				if h.name == "plain" {
					argv = append(argv, "--as", "plain-agent")
				}

				// First run: nudges and writes watermark file atomically.
				var out, errBuf bytes.Buffer
				code := runMsgHookCheckWithDeps(context.Background(), argv, nonTTYReader{strings.NewReader(h.stdinJSON)}, &out, &errBuf, deps)
				if code != 0 || errBuf.Len() != 0 {
					t.Fatalf("first run: code=%d err=%q", code, errBuf.String())
				}
				if gotAgent != h.wantAgent {
					t.Fatalf("agent=%q, want %q", gotAgent, h.wantAgent)
				}
				h.check(t, out.String())

				// Verify watermark file path uses sha256(agent).json and records seq=10.
				sum := sha256.Sum256([]byte(h.wantAgent))
				wmPath := filepath.Join(wmDir, hex.EncodeToString(sum[:])+".json")
				rec, err := readHookWatermark(wmPath)
				if err != nil || rec.LastNudgedSeq != 10 || rec.Agent != h.wantAgent {
					t.Fatalf("watermark=(%+v, %v)", rec, err)
				}

				// Second run with same uncommitted seq=10: MUST NOT re-nudge (Layer-2 loop prevention)!
				out.Reset()
				errBuf.Reset()
				code = runMsgHookCheckWithDeps(context.Background(), argv, nonTTYReader{strings.NewReader(h.stdinJSON)}, &out, &errBuf, deps)
				wantSecond := ""
				if h.name == "agy" {
					wantSecond = "{}"
				}
				if code != 0 || out.String() != wantSecond || errBuf.Len() != 0 {
					t.Fatalf("second run re-nudged! code=%d out=%q err=%q", code, out.String(), errBuf.String())
				}
			})
		}
	})

	t.Run("overflow follow-up poll & E_MSG_CURSOR_AHEAD resets watermark", func(t *testing.T) {
		sock := newTestSocket(t)
		wmDir := t.TempDir()
		agent := "agent-overflow"
		wmPath := hookWatermarkPath(wmDir, agent)
		if err := writeHookWatermarkAtomic(wmPath, hookWatermarkRecord{Agent: agent, LastNudgedSeq: 20}); err != nil {
			t.Fatal(err)
		}

		// Build 20 deferred items (seq 1..20) on first poll, then item seq=25 on follow-up poll(since:20).
		firstPage := make([]domain.Message, 20)
		for i := range firstPage {
			firstPage[i] = domain.Message{ID: fmt.Sprintf("MSG-%d", i+1), Seq: int64(i + 1), From: "peer", Kind: domain.MessageKindFYI, Body: "old"}
		}
		calls := 0
		deps := hookCheckDeps{
			getenv:     func(string) string { return "" },
			socketPath: func() (string, error) { return sock, nil },
			exchange: func(_ context.Context, _ string, frame daemon.RequestFrame) (daemon.ResponseFrame, error) {
				calls++
				if calls == 1 {
					raw, _ := json.Marshal(domain.PollResult{Cursor: 20, Inbox: firstPage})
					return daemon.ResponseFrame{OK: true, Code: "OK", Data: raw}, nil
				}
				if frame.Request.Args["since"] != float64(20) {
					t.Fatalf("follow-up since=%#v, want 20", frame.Request.Args["since"])
				}
				raw, _ := json.Marshal(domain.PollResult{
					Cursor: 25,
					Inbox:  []domain.Message{{ID: "MSG-25", Seq: 25, From: "peer", Kind: domain.MessageKindBlocker, Body: "fresh"}},
				})
				return daemon.ResponseFrame{OK: true, Code: "OK", Data: raw}, nil
			},
		}
		var out, errBuf bytes.Buffer
		code := runMsgHookCheckWithDeps(context.Background(), []string{"--harness", "plain", "--as", agent, "--watermark-dir", wmDir}, nil, &out, &errBuf, deps)
		if code != 0 || calls != 2 || !strings.Contains(out.String(), "MSG-25") {
			t.Fatalf("overflow: code=%d calls=%d out=%q", code, calls, out.String())
		}
		rec, _ := readHookWatermark(wmPath)
		if rec.LastNudgedSeq != 25 {
			t.Fatalf("watermark=%d, want 25", rec.LastNudgedSeq)
		}

		// Now simulate DB reset -> E_MSG_CURSOR_AHEAD resets watermark to 0 and fails open.
		depsReset := hookCheckDeps{
			getenv:     func(string) string { return "" },
			socketPath: func() (string, error) { return sock, nil },
			exchange: func(_ context.Context, _ string, _ daemon.RequestFrame) (daemon.ResponseFrame, error) {
				return daemon.ResponseFrame{OK: false, Code: domain.CodeMsgCursorAhead, Error: "E_MSG_CURSOR_AHEAD: reset", Exit: 2}, nil
			},
		}
		out.Reset()
		code = runMsgHookCheckWithDeps(context.Background(), []string{"--harness", "plain", "--as", agent, "--watermark-dir", wmDir}, nil, &out, &errBuf, depsReset)
		if code != 0 || out.Len() != 0 {
			t.Fatalf("reset: code=%d out=%q", code, out.String())
		}
		rec, _ = readHookWatermark(wmPath)
		if rec.LastNudgedSeq != 0 {
			t.Fatalf("watermark after reset=%d, want 0", rec.LastNudgedSeq)
		}
	})

	t.Run("nudge payload is strictly capped at <= 1024 bytes", func(t *testing.T) {
		var events []hookCheckEvent
		for i := 1; i <= 15; i++ {
			events = append(events, hookCheckEvent{
				seq:     int64(i),
				summary: fmt.Sprintf("MSG-%d (handoff AIRA-99) from peer: %s", i, strings.Repeat("x", 110)),
			})
		}
		nudge := formatHookCheckNudge("agent-long-name", events, 10, hookCheckMaxNudgeBytes)
		if len(nudge) > hookCheckMaxNudgeBytes {
			t.Fatalf("nudge len=%d > %d", len(nudge), hookCheckMaxNudgeBytes)
		}
		if !strings.Contains(nudge, "aira msg poll --as agent-long-name") {
			t.Fatalf("nudge missing poll hint: %q", nudge)
		}
	})
}

func TestMCPMsgToolOperationsAndIdentityEnforcement(t *testing.T) {
	clearBoardEnv(t)

	var lastReq core.Request
	var lastScope daemon.WorktreeScope
	dispatcher := dispatcherFunc(func(_ context.Context, scope daemon.WorktreeScope, req core.Request) core.Response {
		lastScope = scope
		lastReq = req
		switch req.Verb {
		case core.VerbMsgPost:
			return core.Response{OK: true, Code: "OK", Data: domain.PostResult{Message: domain.Message{ID: "MSG-1", Seq: 1, From: fmt.Sprint(req.Args["from"]), Body: fmt.Sprint(req.Args["body"])}}}
		case core.VerbMsgReceipt:
			return core.Response{OK: true, Code: "OK", Data: map[string]any{"ok": true}}
		case core.VerbMsgPoll:
			return core.Response{OK: true, Code: "OK", Data: domain.PollResult{Cursor: 1, Inbox: []domain.Message{}, Receipts: []domain.Receipt{}}}
		case core.VerbMsgSubscribe, core.VerbMsgUnsubscribe:
			return core.Response{OK: true, Code: "OK", Data: domain.SubscriptionRecord{Agent: fmt.Sprint(req.Args["agent"])}}
		case core.VerbMsgLs:
			return core.Response{OK: true, Code: "OK", Data: map[string]any{"messages": []domain.Message{}}}
		case core.VerbMsgShow:
			return core.Response{OK: true, Code: "OK", Data: domain.Message{ID: "MSG-1", Body: "hi"}}
		case core.VerbMsgClose:
			return core.Response{OK: true, Code: "OK", Data: domain.CloseResult{Message: domain.Message{ID: "MSG-1", State: domain.MessageStateClosed}}}
		case core.VerbMsgRedact:
			return core.Response{OK: true, Code: "OK", Data: domain.RedactResult{Message: domain.Message{ID: "MSG-1", State: domain.MessageStateRedacted}}}
		case core.VerbMsgCommit:
			return core.Response{OK: true, Code: "OK", Data: domain.CommitCursorResult{Agent: fmt.Sprint(req.Args["agent"]), State: domain.CursorStateClean, CommittedSeq: 5}}
		default:
			return core.Response{Code: "E_UNKNOWN_VERB", Error: req.Verb, Exit: 2}
		}
	})

	callMCP := func(args map[string]any) mcpResponse {
		reqObj := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "aira_msg",
				"arguments": args,
			},
		}
		line, _ := json.Marshal(reqObj)
		var out, diag bytes.Buffer
		if exit := runMCPWithDispatcher(context.Background(), bytes.NewReader(append(line, '\n')), &out, &diag, dispatcher); exit != 0 {
			t.Fatalf("runMCPWithDispatcher exit=%d diag=%q", exit, diag.String())
		}
		var resp mcpResponse
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal mcpResponse: %v (%q)", err, out.String())
		}
		return resp
	}

	decodeToolCoreResp := func(resp mcpResponse) (bool, core.Response) {
		if resp.Error != nil {
			t.Fatalf("unexpected protocol error: %+v", resp.Error)
		}
		var result struct {
			IsError           bool          `json:"isError"`
			StructuredContent core.Response `json:"structuredContent"`
		}
		if err := json.Unmarshal(resp.Result, &result); err != nil {
			t.Fatalf("unmarshal tool result: %v", err)
		}
		return result.IsError, result.StructuredContent
	}

	// 1. scope_dir is rejected (projectless tool).
	resp := callMCP(map[string]any{"operation": "ls", "scope_dir": "/tmp"})
	if resp.Error == nil || !strings.Contains(resp.Error.Message, "unknown argument") {
		t.Fatalf("expected unknown argument error for scope_dir, got %+v", resp)
	}

	// 2. Missing agent without attested env refuses with E_MSG_AGENT_REQUIRED (never guesses @cwd-...).
	isErr, coreResp := decodeToolCoreResp(callMCP(map[string]any{"operation": "post", "body": "hello"}))
	if !isErr || coreResp.Code != domain.CodeMsgAgentRequired || coreResp.Exit != 2 {
		t.Fatalf("unattested MCP post: isErr=%v resp=%+v", isErr, coreResp)
	}

	// 3. Attested ANTIGRAVITY_CONVERSATION_ID env resolves agy-<id> automatically.
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "71d781ac-ec12-4871-bfb4-cc9258f5e578")
	isErr, coreResp = decodeToolCoreResp(callMCP(map[string]any{"operation": "post", "body": "from agy"}))
	if isErr || !coreResp.OK || lastReq.Args["from"] != "agy-71d781ac-ec12-4871-bfb4-cc9258f5e578" || lastScope.Root != "" {
		t.Fatalf("attested agy post: isErr=%v resp=%+v req=%+v scope=%+v", isErr, coreResp, lastReq, lastScope)
	}

	// 4. poll wait_ms bounded 0..25000; >25000 refused with E_MSG_INVALID.
	isErr, coreResp = decodeToolCoreResp(callMCP(map[string]any{"operation": "poll", "agent": "agent-b", "wait_ms": 25000}))
	if isErr || !coreResp.OK || lastReq.Verb != core.VerbMsgPoll || lastReq.Args["wait_ms"] != int64(25000) {
		t.Fatalf("poll wait_ms=25000: isErr=%v resp=%+v req=%+v", isErr, coreResp, lastReq)
	}
	isErr, coreResp = decodeToolCoreResp(callMCP(map[string]any{"operation": "poll", "agent": "agent-b", "wait_ms": 25001}))
	if !isErr || coreResp.Code != domain.CodeMsgInvalid {
		t.Fatalf("poll wait_ms=25001: isErr=%v resp=%+v", isErr, coreResp)
	}

	// 5. All remaining operations succeed cleanly.
	cases := []struct {
		args     map[string]any
		wantVerb string
	}{
		{map[string]any{"operation": "ack", "agent": "b", "msg_id": "MSG-1"}, core.VerbMsgReceipt},
		{map[string]any{"operation": "done", "agent": "b", "msg_ids": []string{"MSG-1", "MSG-2"}, "reason": "ok"}, core.VerbMsgReceipt},
		{map[string]any{"operation": "nack", "agent": "b", "msg_id": "MSG-1", "reason": "blocked"}, core.VerbMsgReceipt},
		{map[string]any{"operation": "seen", "agent": "b", "msg_id": "MSG-1"}, core.VerbMsgReceipt},
		{map[string]any{"operation": "subscribe", "agent": "b", "projects": []string{"aira"}}, core.VerbMsgSubscribe},
		{map[string]any{"operation": "unsubscribe", "agent": "b"}, core.VerbMsgUnsubscribe},
		{map[string]any{"operation": "ls", "project": "aira"}, core.VerbMsgLs},
		{map[string]any{"operation": "show", "msg_id": "MSG-1"}, core.VerbMsgShow},
		{map[string]any{"operation": "close", "agent": "a", "msg_id": "MSG-1", "force": true}, core.VerbMsgClose},
		{map[string]any{"operation": "redact", "agent": "a", "msg_id": "MSG-1"}, core.VerbMsgRedact},
		{map[string]any{"operation": "commit", "agent": "b", "seq": 5, "reset": true}, core.VerbMsgCommit},
	}
	for _, tc := range cases {
		isErr, coreResp := decodeToolCoreResp(callMCP(tc.args))
		if isErr || !coreResp.OK || lastReq.Verb != tc.wantVerb {
			t.Errorf("op=%v: isErr=%v resp=%+v gotVerb=%q want=%q", tc.args["operation"], isErr, coreResp, lastReq.Verb, tc.wantVerb)
		}
	}
}

func TestShowTicketBoardMessagesBadgeAndFlag(t *testing.T) {
	baseTicket := map[string]any{"id": "AIRA-42", "title": "Test ticket", "status": "planned"}

	t.Run("omits messages field when total == 0", func(t *testing.T) {
		disp := dispatcherFunc(func(_ context.Context, _ daemon.WorktreeScope, req core.Request) core.Response {
			if req.Verb == core.VerbMsgTicketSummary {
				return core.Response{OK: true, Code: "OK", Data: domain.TicketThreadSummary{Open: 0, Unacked: 0, Total: 0}}
			}
			return core.Response{Code: "E_UNKNOWN_VERB", Exit: 2}
		})
		resp := core.Response{OK: true, Code: "OK", Data: baseTicket}
		attachShowBoardMessages(context.Background(), disp, &resp, false, "")
		raw, _ := json.Marshal(resp.Data)
		if strings.Contains(string(raw), `"messages"`) {
			t.Fatalf("expected messages omitted when total==0, got %s", raw)
		}
	})

	t.Run("attaches compact messages badge when total > 0", func(t *testing.T) {
		disp := dispatcherFunc(func(_ context.Context, _ daemon.WorktreeScope, req core.Request) core.Response {
			if req.Verb == core.VerbMsgTicketSummary {
				return core.Response{OK: true, Code: "OK", Data: domain.TicketThreadSummary{Open: 2, Unacked: 1, Total: 4}}
			}
			return core.Response{Code: "E_UNKNOWN_VERB", Exit: 2}
		})
		resp := core.Response{OK: true, Code: "OK", Data: baseTicket}
		attachShowBoardMessages(context.Background(), disp, &resp, false, "")
		m, ok := resp.Data.(map[string]any)
		if !ok {
			t.Fatalf("data type=%T", resp.Data)
		}
		badge, ok := m["messages"].(domain.TicketThreadSummary)
		if !ok || badge.Open != 2 || badge.Unacked != 1 || badge.Total != 4 {
			t.Fatalf("badge=%+v", m["messages"])
		}
		if _, hasItems := m["message_items"]; hasItems {
			t.Fatal("message_items should not be attached without --messages")
		}
	})

	t.Run("attaches message_items when --messages flag set", func(t *testing.T) {
		disp := dispatcherFunc(func(_ context.Context, _ daemon.WorktreeScope, req core.Request) core.Response {
			switch req.Verb {
			case core.VerbMsgTicketSummary:
				return core.Response{OK: true, Code: "OK", Data: domain.TicketThreadSummary{Open: 1, Unacked: 1, Total: 1}}
			case core.VerbMsgLs:
				return core.Response{OK: true, Code: "OK", Data: map[string]any{
					"messages": []domain.Message{{ID: "MSG-5", Seq: 5, From: "a", Ticket: "AIRA-42", Body: "thread note"}},
				}}
			default:
				return core.Response{Code: "E_UNKNOWN_VERB", Exit: 2}
			}
		})
		resp := core.Response{OK: true, Code: "OK", Data: baseTicket}
		attachShowBoardMessages(context.Background(), disp, &resp, true, "")
		m := resp.Data.(map[string]any)
		items, ok := m["message_items"].([]domain.Message)
		if !ok || len(items) != 1 || items[0].ID != "MSG-5" {
			t.Fatalf("message_items=%+v", m["message_items"])
		}
	})

	t.Run("best-effort omits badge when daemon does not serve board verbs", func(t *testing.T) {
		disp := dispatcherFunc(func(_ context.Context, _ daemon.WorktreeScope, _ core.Request) core.Response {
			return core.Response{Code: "E_UNKNOWN_VERB", Error: "unsupported", Exit: 2}
		})
		resp := core.Response{OK: true, Code: "OK", Data: baseTicket}
		attachShowBoardMessages(context.Background(), disp, &resp, false, "")
		raw, _ := json.Marshal(resp.Data)
		if strings.Contains(string(raw), `"messages"`) {
			t.Fatalf("expected graceful omit, got %s", raw)
		}
	})
}

// Round-2 adversarial regression tests for P1-5, P2-6, P2-7, P2-12, P2-13, P2-14.
func TestWaitClientAndHookCheckRound2Regressions(t *testing.T) {
	t.Run("P1-5 RequestOutcomeUnknownError fails closed on --auto-commit", func(t *testing.T) {
		var calls int
		var out, errBuf bytes.Buffer
		exit := runMsgWaitLoop(
			context.Background(),
			domain.PollInput{Agent: "agent-b", AutoCommit: true},
			5*time.Second,
			true,
			&out,
			&errBuf,
			nil,
			msgWaitDeps{
				exchange: func(_ context.Context, _ string, _ daemon.RequestFrame) (daemon.ResponseFrame, error) {
					calls++
					return daemon.ResponseFrame{}, &daemon.RequestOutcomeUnknownError{Err: errors.New("EOF after write")}
				},
				sleep: func(_ context.Context, _ time.Duration) bool { return true },
			},
		)
		if exit != 3 || calls != 1 || !strings.Contains(out.String(), "U_DAEMON_OUTCOME_UNKNOWN") {
			t.Fatalf("exit=%d calls=%d out=%q, want exit=3 calls=1 U_DAEMON_OUTCOME_UNKNOWN", exit, calls, out.String())
		}
	})

	t.Run("P2-6 WaitClientSM clears CommitSeq after daemon EOF before reconnect", func(t *testing.T) {
		commitSeq := int64(4)
		var seenCommits []bool
		var out, errBuf bytes.Buffer
		exit := runMsgWaitLoop(
			context.Background(),
			domain.PollInput{Agent: "agent-b", CommitSeq: &commitSeq},
			5*time.Second,
			true,
			&out,
			&errBuf,
			nil,
			msgWaitDeps{
				exchange: func(_ context.Context, _ string, frame daemon.RequestFrame) (daemon.ResponseFrame, error) {
					_, hasCommit := frame.Request.Args["commit_seq"]
					seenCommits = append(seenCommits, hasCommit)
					if len(seenCommits) == 1 {
						raw, _ := json.Marshal(msgWaitWireResult{
							PollResult: domain.PollResult{Cursor: 4, Inbox: []domain.Message{}, Receipts: []domain.Receipt{}},
							EOF:        true,
						})
						return daemon.ResponseFrame{OK: true, Code: "OK", Data: raw}, nil
					}
					raw, _ := json.Marshal(msgWaitWireResult{
						PollResult: domain.PollResult{
							Cursor: 5,
							Inbox:  []domain.Message{{ID: "MSG-5", Seq: 5, From: "a", Body: "hi"}},
						},
					})
					return daemon.ResponseFrame{OK: true, Code: "OK", Data: raw}, nil
				},
				sleep: func(_ context.Context, _ time.Duration) bool { return true },
			},
		)
		if exit != 0 || len(seenCommits) != 2 || !seenCommits[0] || seenCommits[1] {
			t.Fatalf("exit=%d seenCommits=%v, want exit=0 [true, false]", exit, seenCommits)
		}
	})

	t.Run("P2-7 WaitClientSM fails fast on E_DAEMON_BUSY (exit 4, no retry)", func(t *testing.T) {
		var calls int
		var out, errBuf bytes.Buffer
		exit := runMsgWaitLoop(
			context.Background(),
			domain.PollInput{Agent: "agent-b"},
			5*time.Second,
			true,
			&out,
			&errBuf,
			nil,
			msgWaitDeps{
				exchange: func(_ context.Context, _ string, _ daemon.RequestFrame) (daemon.ResponseFrame, error) {
					calls++
					return daemon.ResponseFrame{OK: false, Code: daemon.CodeBusy, Error: "E_DAEMON_BUSY: full", Exit: 4}, nil
				},
				sleep: func(_ context.Context, _ time.Duration) bool { return true },
			},
		)
		if exit != 4 || calls != 1 || !strings.Contains(out.String(), daemon.CodeBusy) {
			t.Fatalf("exit=%d calls=%d out=%q, want exit=4 calls=1 E_DAEMON_BUSY", exit, calls, out.String())
		}
	})

	t.Run("P2-12 hook-check paginates via res.Cursor past >=20 close/redact updates", func(t *testing.T) {
		wmDir := t.TempDir()
		wmPath := hookWatermarkPath(wmDir, "agent-b")
		if err := writeHookWatermarkAtomic(wmPath, hookWatermarkRecord{Agent: "agent-b", LastNudgedSeq: 20}); err != nil {
			t.Fatal(err)
		}
		var sinceHistory []int64
		deps := hookCheckDeps{
			getenv:     func(string) string { return "" },
			socketPath: func() (string, error) { return "/tmp/fake.sock", nil },
			statSocket: func(string) error { return nil },
			discoverWT: func(context.Context, string) string { return "" },
			now:        time.Now,
			stdinIsTTY: func(io.Reader) bool { return true },
			exchange: func(_ context.Context, _ string, frame daemon.RequestFrame) (daemon.ResponseFrame, error) {
				var since int64
				if raw, ok := frame.Request.Args["since"]; ok && raw != nil {
					since = int64(raw.(float64))
				}
				sinceHistory = append(sinceHistory, since)
				if len(sinceHistory) == 1 {
					// First page: 20 older closed/redacted messages with creation seq <= 20, HasMore=true, Cursor=40.
					inbox := make([]domain.Message, 20)
					for i := range inbox {
						inbox[i] = domain.Message{ID: fmt.Sprintf("MSG-%d", i+1), Seq: int64(i + 1), From: "a", Body: "old"}
					}
					raw, _ := json.Marshal(domain.PollResult{Cursor: 40, NextSeq: 41, HasMore: true, Inbox: inbox, Receipts: []domain.Receipt{}})
					return daemon.ResponseFrame{OK: true, Code: "OK", Data: raw}, nil
				}
				// Second page starting at Cursor=40 returns new message at seq 41!
				raw, _ := json.Marshal(domain.PollResult{
					Cursor: 41, NextSeq: 41, HasMore: false,
					Inbox:    []domain.Message{{ID: "MSG-41", Seq: 41, From: "a", Kind: domain.MessageKindRequest, Body: "fresh after closes"}},
					Receipts: []domain.Receipt{},
				})
				return daemon.ResponseFrame{OK: true, Code: "OK", Data: raw}, nil
			},
		}
		var out, errBuf bytes.Buffer
		code := runMsgHookCheckWithDeps(context.Background(), []string{"--harness", "claude", "--as", "agent-b", "--watermark-dir", wmDir}, nil, &out, &errBuf, deps)
		if code != 0 || !strings.Contains(out.String(), "MSG-41") {
			t.Fatalf("code=%d out=%q sinceHistory=%v, want nudge containing MSG-41", code, out.String(), sinceHistory)
		}
	})

	t.Run("P2-13 concurrent hook-check flock emits at most one nudge", func(t *testing.T) {
		wmDir := t.TempDir()
		gate := make(chan struct{})
		deps := hookCheckDeps{
			getenv:     func(string) string { return "" },
			socketPath: func() (string, error) { return "/tmp/fake.sock", nil },
			statSocket: func(string) error { return nil },
			discoverWT: func(context.Context, string) string { return "" },
			now:        time.Now,
			stdinIsTTY: func(io.Reader) bool { return true },
			exchange: func(_ context.Context, _ string, _ daemon.RequestFrame) (daemon.ResponseFrame, error) {
				<-gate
				raw, _ := json.Marshal(domain.PollResult{
					Cursor: 5, NextSeq: 5,
					Inbox:    []domain.Message{{ID: "MSG-5", Seq: 5, From: "a", Body: "once"}},
					Receipts: []domain.Receipt{},
				})
				return daemon.ResponseFrame{OK: true, Code: "OK", Data: raw}, nil
			},
		}
		var wg sync.WaitGroup
		nudges := make(chan string, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var out, errBuf bytes.Buffer
				_ = runMsgHookCheckWithDeps(context.Background(), []string{"--harness", "claude", "--as", "agent-race", "--watermark-dir", wmDir}, nil, &out, &errBuf, deps)
				if strings.TrimSpace(out.String()) != "" {
					nudges <- out.String()
				}
			}()
		}
		time.Sleep(25 * time.Millisecond)
		close(gate)
		wg.Wait()
		close(nudges)
		count := 0
		for range nudges {
			count++
		}
		if count != 1 {
			t.Fatalf("concurrent hook-check emitted %d nudges, want exactly 1", count)
		}
	})

	t.Run("P2-14 hook-check bounds blocking stdin by timeout and skips discoverWT when --as is set", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pw.Close()
		defer pr.Close()

		var discovered int
		deps := hookCheckDeps{
			getenv:     func(string) string { return "" },
			socketPath: func() (string, error) { return "/tmp/fake.sock", nil },
			statSocket: func(string) error { return nil },
			discoverWT: func(context.Context, string) string { discovered++; return "wt" },
			now:        time.Now,
			stdinIsTTY: func(io.Reader) bool { return false },
			exchange: func(_ context.Context, _ string, _ daemon.RequestFrame) (daemon.ResponseFrame, error) {
				raw, _ := json.Marshal(domain.PollResult{Cursor: 0, Inbox: []domain.Message{}, Receipts: []domain.Receipt{}})
				return daemon.ResponseFrame{OK: true, Code: "OK", Data: raw}, nil
			},
		}
		start := time.Now()
		var out, errBuf bytes.Buffer
		code := runMsgHookCheckWithDeps(context.Background(), []string{"--harness", "claude", "--as", "agent-fast", "--timeout", "40ms", "--watermark-dir", t.TempDir()}, pr, &out, &errBuf, deps)
		elapsed := time.Since(start)
		if code != 0 || out.Len() != 0 {
			t.Fatalf("blocking stdin code=%d out=%q", code, out.String())
		}
		if elapsed > time.Second {
			t.Fatalf("blocking stdin exceeded hook timeout: %v", elapsed)
		}

		// With fast stdin and explicit --as, discoverWT must never be called.
		code = runMsgHookCheckWithDeps(context.Background(), []string{"--harness", "claude", "--as", "agent-fast", "--watermark-dir", t.TempDir()}, nonTTYReader{strings.NewReader(`{}`)}, &out, &errBuf, deps)
		if code != 0 || discovered != 0 {
			t.Fatalf("code=%d discovered=%d, want 0 git worktree lookups when --as is set", code, discovered)
		}
	})

	t.Run("P2-7 RequestOutcomeUnknownError fails closed on inline --commit", func(t *testing.T) {
		cSeq := int64(5)
		var calls int
		var out, errBuf bytes.Buffer
		exit := runMsgWaitLoop(
			context.Background(),
			domain.PollInput{Agent: "agent-b", CommitSeq: &cSeq},
			5*time.Second,
			true,
			&out,
			&errBuf,
			nil,
			msgWaitDeps{
				exchange: func(_ context.Context, _ string, _ daemon.RequestFrame) (daemon.ResponseFrame, error) {
					calls++
					return daemon.ResponseFrame{}, &daemon.RequestOutcomeUnknownError{Err: errors.New("EOF after write")}
				},
				sleep: func(_ context.Context, _ time.Duration) bool { return true },
			},
		)
		if exit != 3 || calls != 1 || !strings.Contains(out.String(), "U_DAEMON_OUTCOME_UNKNOWN") {
			t.Fatalf("exit=%d calls=%d out=%q, want exit=3 calls=1 U_DAEMON_OUTCOME_UNKNOWN", exit, calls, out.String())
		}
	})

	t.Run("P2-9 ensureDaemon probe is bounded by remaining wait timeout", func(t *testing.T) {
		var hasDeadline bool
		var out, errBuf bytes.Buffer
		start := time.Now()
		exit := runMsgWaitLoop(
			context.Background(),
			domain.PollInput{Agent: "agent-b"},
			80*time.Millisecond,
			true,
			&out,
			&errBuf,
			nil,
			msgWaitDeps{
				exchange: func(_ context.Context, _ string, _ daemon.RequestFrame) (daemon.ResponseFrame, error) {
					return daemon.ResponseFrame{}, errors.New("E_DAEMON_UNAVAILABLE: dial failed")
				},
				ensureDaemon: func(ctx context.Context) error {
					_, hasDeadline = ctx.Deadline()
					<-ctx.Done()
					return ctx.Err()
				},
				sleep: func(_ context.Context, _ time.Duration) bool { return true },
			},
		)
		elapsed := time.Since(start)
		if !hasDeadline {
			t.Fatal("ensureDaemon did not receive a deadline-bounded context")
		}
		// Daemon was never reached within the 80ms budget, so WaitClientSM finishes
		// promptly with E_DAEMON_UNAVAILABLE (exit 4) without escaping --timeout.
		if exit != 4 || !strings.Contains(out.String(), daemon.CodeUnavailable) || elapsed > time.Second {
			t.Fatalf("exit=%d elapsed=%v out=%q, want exit=4 E_DAEMON_UNAVAILABLE within budget", exit, elapsed, out.String())
		}
	})

	t.Run("Round-4 P2 structured transient E_DAEMON_TIMEOUT fails closed on inline --commit", func(t *testing.T) {
		cSeq := int64(5)
		var calls int
		var out, errBuf bytes.Buffer
		exit := runMsgWaitLoop(
			context.Background(),
			domain.PollInput{Agent: "agent-b", CommitSeq: &cSeq},
			5*time.Second,
			true,
			&out,
			&errBuf,
			nil,
			msgWaitDeps{
				exchange: func(_ context.Context, _ string, _ daemon.RequestFrame) (daemon.ResponseFrame, error) {
					calls++
					return daemon.ResponseFrame{OK: false, Code: daemon.CodeTimeout, Error: "E_DAEMON_TIMEOUT: drain timed out", Exit: 3}, nil
				},
				sleep: func(_ context.Context, _ time.Duration) bool { return true },
			},
		)
		if exit != 3 || calls != 1 || !strings.Contains(out.String(), daemon.CodeTimeout) {
			t.Fatalf("exit=%d calls=%d out=%q, want exit=3 calls=1 E_DAEMON_TIMEOUT (no replay)", exit, calls, out.String())
		}
	})
}
