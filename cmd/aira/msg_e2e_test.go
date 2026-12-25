package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/testdeadline"
)

func setupRealBoardDaemon(t *testing.T) daemon.Paths {
	t.Helper()
	clearBoardEnv(t)
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_RUNTIME_DIR", shortRuntimeDir(t))
	paths, err := daemon.PathsFromEnv()
	if err != nil {
		t.Fatalf("PathsFromEnv: %v", err)
	}
	startCommandDaemon(t, daemon.NewServer(paths))
	return paths
}

func runMsgCLIJSON(t *testing.T, argv ...string) (core.Response, int) {
	t.Helper()
	full := append([]string{"msg"}, argv...)
	full = append(full, "--json")
	var stdout, stderr bytes.Buffer
	exit := runWithInput(full, &stdout, &stderr, strings.NewReader(""))
	var resp core.Response
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		t.Fatalf("argv=%v exit=%d stdout=%q stderr=%q: unmarshal response: %v", full, exit, stdout.String(), stderr.String(), err)
	}
	return resp, exit
}

func decodeRespData[T any](t *testing.T, resp core.Response) T {
	t.Helper()
	raw, err := json.Marshal(resp.Data)
	if err != nil {
		t.Fatalf("marshal resp.Data: %v", err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal resp.Data (%s): %v", string(raw), err)
	}
	return out
}

func makeAiraProjectRepo(t *testing.T, slug, prefix string) string {
	t.Helper()
	dir := t.TempDir()
	gitInit(t, dir)
	if err := os.MkdirAll(filepath.Join(dir, ".aira"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `{"schema":1,"project":{"slug":"` + slug + `","prefixes":["` + prefix + `"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`
	if err := os.WriteFile(filepath.Join(dir, ".aira", "config"), []byte(cfg+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Scenario 1: Cross-project handoff (`post --ticket FAST-42 --to agent-b` ->
// `wait` wakes immediately -> `ack` -> `done --reason` -> sender `poll` sees
// receipts in `receipts[]`, never `inbox[]`, zero ping-pong).
func TestBoardE2E_CrossProjectHandoffAndReceipts(t *testing.T) {
	clearBoardEnv(t)
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_RUNTIME_DIR", shortRuntimeDir(t))
	paths, err := daemon.PathsFromEnv()
	if err != nil {
		t.Fatal(err)
	}

	waitEntered := make(chan struct{}, 1)
	server := daemon.NewServer(paths)
	server.OnRequest = func(_ daemon.WorktreeScope, req core.Request) {
		if req.Verb == "msg-wait" {
			select {
			case waitEntered <- struct{}{}:
			default:
			}
		}
	}
	startCommandDaemon(t, server)

	repoX := makeAiraProjectRepo(t, "repo-x", "FAST")
	repoY := makeAiraProjectRepo(t, "repo-y", "AIRA")

	type waitOut struct {
		stdout string
		stderr string
		exit   int
		at     time.Time
	}
	waitCh := make(chan waitOut, 1)
	go func() {
		var out, errBuf bytes.Buffer
		// Run wait directly from repoY scope using real daemon dispatcher.
		exit := runMsgCommand(context.Background(), []string{"wait", "--as", "agent-b", "--timeout", "5s"}, repoY, true, strings.NewReader(""), &out, &errBuf, nil)
		waitCh <- waitOut{stdout: out.String(), stderr: errBuf.String(), exit: exit, at: time.Now()}
	}()

	select {
	case <-waitEntered:
		// Give WaitExchangeSM a moment to enter its select loop after InitialScan.
		time.Sleep(15 * time.Millisecond)
	case <-testdeadline.After(3 * time.Second):
		t.Fatal("daemon never observed msg-wait")
	}

	// Agent A posts from repoX (project auto-inferred as repo-x).
	postStart := time.Now()
	var postOut, postErr bytes.Buffer
	if exit := runMsgCommand(context.Background(), []string{"post", "handoff ready", "--as", "agent-a", "--to", "agent-b", "--ticket", "FAST-42", "--kind", "handoff"}, repoX, true, strings.NewReader(""), &postOut, &postErr, nil); exit != 0 {
		t.Fatalf("post exit=%d stdout=%q stderr=%q", exit, postOut.String(), postErr.String())
	}
	var postResp core.Response
	if err := json.Unmarshal(postOut.Bytes(), &postResp); err != nil || !postResp.OK {
		t.Fatalf("post resp=%+v err=%v", postResp, err)
	}
	posted := decodeRespData[domain.PostResult](t, postResp)
	if posted.Message.Project != "repo-x" || posted.Message.Ticket != "FAST-42" {
		t.Fatalf("posted message = %+v, want project=repo-x ticket=FAST-42", posted.Message)
	}

	var gotWait waitOut
	select {
	case gotWait = <-waitCh:
	case <-testdeadline.After(3 * time.Second):
		t.Fatal("agent-b wait did not wake up after post")
	}
	wakeLatency := gotWait.at.Sub(postStart)
	t.Logf("cross-project wait wakeup latency: %v", wakeLatency)
	if gotWait.exit != 0 {
		t.Fatalf("wait exit=%d stdout=%q stderr=%q", gotWait.exit, gotWait.stdout, gotWait.stderr)
	}
	if wakeLatency > 500*time.Millisecond {
		t.Fatalf("wait wakeup took %v, expected event-driven immediate wake", wakeLatency)
	}
	var waitResp core.Response
	if err := json.Unmarshal([]byte(gotWait.stdout), &waitResp); err != nil || !waitResp.OK {
		t.Fatalf("wait resp=%+v err=%v", waitResp, err)
	}
	waitData := decodeRespData[domain.PollResult](t, waitResp)
	if len(waitData.Inbox) != 1 || waitData.Inbox[0].ID != posted.Message.ID {
		t.Fatalf("wait inbox = %+v, want [%s]", waitData.Inbox, posted.Message.ID)
	}

	// Agent B acks, then Agent A polls -> observes ack in receipts[] (never inbox[]).
	ackResp, exit := runMsgCLIJSON(t, "ack", posted.Message.ID, "--as", "agent-b")
	if exit != 0 || !ackResp.OK {
		t.Fatalf("ack exit=%d resp=%+v", exit, ackResp)
	}
	pollA1, exit := runMsgCLIJSON(t, "poll", "--as", "agent-a", "--auto-commit")
	if exit != 0 || !pollA1.OK {
		t.Fatalf("pollA1 exit=%d resp=%+v", exit, pollA1)
	}
	a1 := decodeRespData[domain.PollResult](t, pollA1)
	if len(a1.Inbox) != 0 {
		t.Fatalf("sender inbox must be empty (zero ping-pong), got %+v", a1.Inbox)
	}
	if len(a1.Receipts) != 1 || a1.Receipts[0].State != domain.ReceiptStateAcked || a1.Receipts[0].By != "agent-b" {
		t.Fatalf("sender receipts after ack = %+v, want [ack by agent-b]", a1.Receipts)
	}

	// Agent B marks done --reason "PR #99", then Agent A polls -> observes done in receipts[].
	doneResp, exit := runMsgCLIJSON(t, "done", posted.Message.ID, "--as", "agent-b", "--reason", "PR #99")
	if exit != 0 || !doneResp.OK {
		t.Fatalf("done exit=%d resp=%+v", exit, doneResp)
	}
	pollA2, exit := runMsgCLIJSON(t, "poll", "--as", "agent-a", "--auto-commit")
	if exit != 0 || !pollA2.OK {
		t.Fatalf("pollA2 exit=%d resp=%+v", exit, pollA2)
	}
	a2 := decodeRespData[domain.PollResult](t, pollA2)
	if len(a2.Inbox) != 0 {
		t.Fatalf("sender inbox must remain empty, got %+v", a2.Inbox)
	}
	if len(a2.Receipts) != 1 || a2.Receipts[0].State != domain.ReceiptStateDone || a2.Receipts[0].Reason != "PR #99" {
		t.Fatalf("sender receipts after done = %+v, want [done PR #99]", a2.Receipts)
	}
}

// Scenario 2: Broadcast + mid-flight nack (`ack` + `nack --reason` from sibling
// agents; `nack -> ack` refused E_MSG_TRANSITION_INVALID).
func TestBoardE2E_BroadcastAndMidFlightNack(t *testing.T) {
	setupRealBoardDaemon(t)

	for _, agent := range []string{"agent-b", "agent-c"} {
		resp, exit := runMsgCLIJSON(t, "subscribe", "--as", agent, "--channel", "fetching")
		if exit != 0 || !resp.OK {
			t.Fatalf("subscribe %s exit=%d resp=%+v", agent, exit, resp)
		}
	}

	postResp, exit := runMsgCLIJSON(t, "post", "sync batch 42", "--as", "agent-a", "--channel", "fetching", "--kind", "request")
	if exit != 0 || !postResp.OK {
		t.Fatalf("post exit=%d resp=%+v", exit, postResp)
	}
	msgID := decodeRespData[domain.PostResult](t, postResp).Message.ID

	// Both B and C see the broadcast via their saved SubscriptionSM.
	for _, agent := range []string{"agent-b", "agent-c"} {
		pr, exit := runMsgCLIJSON(t, "poll", "--as", agent, "--auto-commit")
		if exit != 0 || !pr.OK {
			t.Fatalf("poll %s exit=%d resp=%+v", agent, exit, pr)
		}
		data := decodeRespData[domain.PollResult](t, pr)
		if len(data.Inbox) != 1 || data.Inbox[0].ID != msgID {
			t.Fatalf("%s inbox = %+v, want [%s]", agent, data.Inbox, msgID)
		}
	}

	// B acks; C acks then mid-flight nacks with reason.
	if resp, exit := runMsgCLIJSON(t, "ack", msgID, "--as", "agent-b"); exit != 0 || !resp.OK {
		t.Fatalf("agent-b ack exit=%d resp=%+v", exit, resp)
	}
	if resp, exit := runMsgCLIJSON(t, "ack", msgID, "--as", "agent-c"); exit != 0 || !resp.OK {
		t.Fatalf("agent-c ack exit=%d resp=%+v", exit, resp)
	}
	if resp, exit := runMsgCLIJSON(t, "nack", msgID, "--as", "agent-c", "--reason", "rate limited"); exit != 0 || !resp.OK {
		t.Fatalf("agent-c nack exit=%d resp=%+v", exit, resp)
	}

	// C attempting nack -> ack is refused E_MSG_TRANSITION_INVALID (exit 1).
	refused, exit := runMsgCLIJSON(t, "ack", msgID, "--as", "agent-c")
	if exit != 1 || refused.OK || refused.Code != domain.CodeMsgTransitionInvalid {
		t.Fatalf("nack->ack exit=%d resp=%+v, want exit=1 code=%s", exit, refused, domain.CodeMsgTransitionInvalid)
	}

	// Sender A sees both B's ack and C's nack in receipts[] (never inbox[]).
	pollA, exit := runMsgCLIJSON(t, "poll", "--as", "agent-a", "--auto-commit")
	if exit != 0 || !pollA.OK {
		t.Fatalf("pollA exit=%d resp=%+v", exit, pollA)
	}
	aData := decodeRespData[domain.PollResult](t, pollA)
	if len(aData.Inbox) != 0 {
		t.Fatalf("sender inbox = %+v, want empty", aData.Inbox)
	}
	byAgent := map[string]domain.Receipt{}
	for _, r := range aData.Receipts {
		byAgent[r.By] = r
	}
	if byAgent["agent-b"].State != domain.ReceiptStateAcked {
		t.Fatalf("agent-b receipt = %+v, want ack", byAgent["agent-b"])
	}
	if byAgent["agent-c"].State != domain.ReceiptStateNacked || byAgent["agent-c"].Reason != "rate limited" {
		t.Fatalf("agent-c receipt = %+v, want nack/rate limited", byAgent["agent-c"])
	}
}

// Scenario 3: Crash-before-commit recovery (`Pending` redelivery -> idempotent
// `ack` -> `commit` -> `Clean`).
func TestBoardE2E_CrashBeforeCommitRecovery(t *testing.T) {
	setupRealBoardDaemon(t)

	p1, exit := runMsgCLIJSON(t, "post", "job one", "--as", "agent-a", "--to", "agent-b")
	if exit != 0 || !p1.OK {
		t.Fatalf("post 1 exit=%d resp=%+v", exit, p1)
	}
	id1 := decodeRespData[domain.PostResult](t, p1).Message.ID

	p2, exit := runMsgCLIJSON(t, "post", "job two", "--as", "agent-a", "--to", "agent-b")
	if exit != 0 || !p2.OK {
		t.Fatalf("post 2 exit=%d resp=%+v", exit, p2)
	}
	id2 := decodeRespData[domain.PostResult](t, p2).Message.ID

	// First poll delivers batch -> CursorSM enters Pending(0, cursor).
	poll1Resp, exit := runMsgCLIJSON(t, "poll", "--as", "agent-b")
	if exit != 0 || !poll1Resp.OK {
		t.Fatalf("poll1 exit=%d resp=%+v", exit, poll1Resp)
	}
	poll1 := decodeRespData[domain.PollResult](t, poll1Resp)
	if poll1.CursorState != domain.CursorStatePending || len(poll1.Inbox) != 2 {
		t.Fatalf("poll1 = %+v, want pending with 2 messages", poll1)
	}

	// Agent B acks MSG-1 then crashes before committing cursor.
	if resp, exit := runMsgCLIJSON(t, "ack", id1, "--as", "agent-b", "--reason", "started"); exit != 0 || !resp.OK {
		t.Fatalf("first ack exit=%d resp=%+v", exit, resp)
	}

	// Restart: second poll redelivers from committed_seq=0 (zero dropped messages).
	poll2Resp, exit := runMsgCLIJSON(t, "poll", "--as", "agent-b")
	if exit != 0 || !poll2Resp.OK {
		t.Fatalf("poll2 exit=%d resp=%+v", exit, poll2Resp)
	}
	poll2 := decodeRespData[domain.PollResult](t, poll2Resp)
	if len(poll2.Inbox) != 2 || poll2.Inbox[0].ID != id1 || poll2.Inbox[1].ID != id2 {
		t.Fatalf("redelivered inbox = %+v, want [%s, %s]", poll2.Inbox, id1, id2)
	}

	// Re-acking MSG-1 with same reason is an idempotent no-op.
	reAckResp, exit := runMsgCLIJSON(t, "ack", id1, "--as", "agent-b", "--reason", "started")
	if exit != 0 || !reAckResp.OK {
		t.Fatalf("idempotent re-ack exit=%d resp=%+v", exit, reAckResp)
	}
	reAck := decodeRespData[domain.ReceiptResult](t, reAckResp)
	if !reAck.Idempotent {
		t.Fatalf("expected idempotent=true on retry ack, got %+v", reAck)
	}

	// Commit advances CursorSM to Clean.
	commitResp, exit := runMsgCLIJSON(t, "commit", int64Str(poll2.Cursor), "--as", "agent-b")
	if exit != 0 || !commitResp.OK {
		t.Fatalf("commit exit=%d resp=%+v", exit, commitResp)
	}
	committed := decodeRespData[domain.CommitCursorResult](t, commitResp)
	if committed.State != domain.CursorStateClean || committed.CommittedSeq != poll2.Cursor {
		t.Fatalf("commit result = %+v, want clean at %d", committed, poll2.Cursor)
	}

	// Quiet empty poll after commit prints 0 bytes.
	var qOut, qErr bytes.Buffer
	if exit := runWithInput([]string{"msg", "poll", "--as", "agent-b", "--quiet-empty"}, &qOut, &qErr, strings.NewReader("")); exit != 0 {
		t.Fatalf("quiet-empty poll exit=%d stderr=%q", exit, qErr.String())
	}
	if qOut.Len() != 0 {
		t.Fatalf("quiet-empty poll printed %q, want 0 bytes", qOut.String())
	}
}

// Scenario 4: Daemon restart during `aira msg wait` (`eof: true` -> reconnect
// -> receives message posted during/after restart).
func TestBoardE2E_DaemonRestartDuringWait(t *testing.T) {
	clearBoardEnv(t)
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_RUNTIME_DIR", shortRuntimeDir(t))
	paths, err := daemon.PathsFromEnv()
	if err != nil {
		t.Fatal(err)
	}

	startManaged := func(onReq func(core.Request)) (context.CancelFunc, <-chan error) {
		ctx, cancel := context.WithCancel(context.Background())
		srv := daemon.NewServer(paths)
		ready := make(chan struct{}, 1)
		srv.Ready = ready
		if onReq != nil {
			srv.OnRequest = func(_ daemon.WorktreeScope, req core.Request) { onReq(req) }
		}
		done := make(chan error, 1)
		go func() { done <- srv.Serve(ctx) }()
		select {
		case <-ready:
		case err := <-done:
			t.Fatalf("daemon exited before ready: %v", err)
		case <-testdeadline.After(5 * time.Second):
			t.Fatal("daemon did not become ready")
		}
		return cancel, done
	}

	waitEntered := make(chan struct{}, 1)
	cancel1, done1 := startManaged(func(req core.Request) {
		if req.Verb == "msg-wait" {
			select {
			case waitEntered <- struct{}{}:
			default:
			}
		}
	})

	type waitRes struct {
		stdout string
		stderr string
		exit   int
	}
	waitCh := make(chan waitRes, 1)
	go func() {
		var out, errBuf bytes.Buffer
		exit := runWithInput([]string{"msg", "wait", "--as", "agent-b", "--timeout", "8s", "--json"}, &out, &errBuf, strings.NewReader(""))
		waitCh <- waitRes{stdout: out.String(), stderr: errBuf.String(), exit: exit}
	}()

	select {
	case <-waitEntered:
		time.Sleep(20 * time.Millisecond)
	case <-testdeadline.After(3 * time.Second):
		t.Fatal("daemon #1 never saw msg-wait")
	}

	// Stop daemon #1 while wait is blocked -> daemon drains with eof:true.
	cancel1()
	select {
	case err := <-done1:
		if err != nil {
			t.Fatalf("daemon #1 shutdown: %v", err)
		}
	case <-testdeadline.After(5 * time.Second):
		t.Fatal("daemon #1 did not stop")
	}

	// Start daemon #2 on the same SQLite DB & socket, then post a message.
	var daemon2Waits atomic.Int32
	cancel2, done2 := startManaged(func(req core.Request) {
		if req.Verb == "msg-wait" {
			daemon2Waits.Add(1)
		}
	})
	t.Cleanup(func() {
		cancel2()
		select {
		case err := <-done2:
			if err != nil {
				t.Errorf("daemon #2 shutdown: %v", err)
			}
		case <-testdeadline.After(5 * time.Second):
			t.Error("daemon #2 did not stop")
		}
	})

	postResp, exit := runMsgCLIJSON(t, "post", "arrived across restart", "--as", "agent-a", "--to", "agent-b")
	if exit != 0 || !postResp.OK {
		t.Fatalf("post on daemon #2 exit=%d resp=%+v", exit, postResp)
	}
	wantID := decodeRespData[domain.PostResult](t, postResp).Message.ID

	select {
	case res := <-waitCh:
		if res.exit != 0 {
			t.Fatalf("wait across restart exit=%d stdout=%q stderr=%q", res.exit, res.stdout, res.stderr)
		}
		var env core.Response
		if err := json.Unmarshal([]byte(res.stdout), &env); err != nil || !env.OK {
			t.Fatalf("wait envelope = %+v err=%v", env, err)
		}
		data := decodeRespData[domain.PollResult](t, env)
		if len(data.Inbox) != 1 || data.Inbox[0].ID != wantID {
			t.Fatalf("wait inbox = %+v, want [%s]", data.Inbox, wantID)
		}
	case <-testdeadline.After(8 * time.Second):
		t.Fatal("wait did not reconnect and return message after daemon restart")
	}
}

// Scenario 5: Retention gap honesty (compact past cursor -> `gap: true, floor_seq`).
func TestBoardE2E_RetentionGapHonesty(t *testing.T) {
	t.Setenv("AIRA_BOARD_RETENTION_EVENTS", "2")
	t.Setenv("AIRA_BOARD_RETENTION_DAYS", "0")
	setupRealBoardDaemon(t)

	// Post initial message and commit B's cursor at seq 1.
	if resp, exit := runMsgCLIJSON(t, "post", "msg 1", "--as", "agent-a", "--to", "agent-b"); exit != 0 || !resp.OK {
		t.Fatalf("post 1 exit=%d resp=%+v", exit, resp)
	}
	poll1Resp, exit := runMsgCLIJSON(t, "poll", "--as", "agent-b", "--auto-commit")
	if exit != 0 || !poll1Resp.OK {
		t.Fatalf("poll1 exit=%d resp=%+v", exit, poll1Resp)
	}
	firstCursor := decodeRespData[domain.PollResult](t, poll1Resp).Cursor
	if firstCursor != 1 {
		t.Fatalf("firstCursor = %d, want 1", firstCursor)
	}

	// Post 6 more messages -> opportunistic compaction advances floor_seq past 1.
	for i := 2; i <= 7; i++ {
		if resp, exit := runMsgCLIJSON(t, "post", "msg "+int64Str(int64(i)), "--as", "agent-a", "--to", "agent-b"); exit != 0 || !resp.OK {
			t.Fatalf("post %d exit=%d resp=%+v", i, exit, resp)
		}
	}

	poll2Resp, exit := runMsgCLIJSON(t, "poll", "--as", "agent-b")
	if exit != 0 || !poll2Resp.OK {
		t.Fatalf("poll2 exit=%d resp=%+v", exit, poll2Resp)
	}
	poll2 := decodeRespData[domain.PollResult](t, poll2Resp)
	if !poll2.Gap || poll2.FloorSeq <= firstCursor {
		t.Fatalf("expected honest retention gap past %d, got gap=%v floor_seq=%d", firstCursor, poll2.Gap, poll2.FloorSeq)
	}
	if len(poll2.Inbox) == 0 {
		t.Fatalf("expected retained messages after gap, got empty inbox")
	}
}

// Scenario 6: `aira show <ticket>` badge omitted at 0 messages, shown at >0,
// full thread included with `--messages`.
func TestBoardE2E_ShowTicketBadgeAndMessagesFlag(t *testing.T) {
	setupRealBoardDaemon(t)
	repo := makeAiraProjectRepo(t, "demo", "AIRA")
	t.Chdir(repo)

	runShow := func(extra ...string) map[string]any {
		t.Helper()
		argv := append([]string{"show", "AIRA-1", "--json"}, extra...)
		var out, errBuf bytes.Buffer
		if exit := runWithInput(argv, &out, &errBuf, strings.NewReader("")); exit != 0 {
			t.Fatalf("argv=%v exit=%d stdout=%q stderr=%q", argv, exit, out.String(), errBuf.String())
		}
		var env struct {
			OK   bool           `json:"ok"`
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &env); err != nil || !env.OK {
			t.Fatalf("show decode err=%v out=%q", err, out.String())
		}
		return env.Data
	}

	// Create ticket AIRA-1.
	var cOut, cErr bytes.Buffer
	if exit := runWithInput([]string{"create", "Board badge ticket", "--json"}, &cOut, &cErr, strings.NewReader("")); exit != 0 {
		t.Fatalf("create exit=%d out=%q err=%q", exit, cOut.String(), cErr.String())
	}

	// 0 messages -> `messages` badge MUST be omitted.
	data0 := runShow()
	if _, has := data0["messages"]; has {
		t.Fatalf("messages badge must be omitted at 0 messages, got %v", data0["messages"])
	}
	if _, has := data0["message_items"]; has {
		t.Fatalf("message_items must be omitted without --messages")
	}

	// Post 2 messages on AIRA-1; ack only the first.
	p1, exit := runMsgCLIJSON(t, "post", "first note", "--as", "agent-a", "--ticket", "AIRA-1")
	if exit != 0 || !p1.OK {
		t.Fatalf("post 1 exit=%d resp=%+v", exit, p1)
	}
	id1 := decodeRespData[domain.PostResult](t, p1).Message.ID
	if resp, exit := runMsgCLIJSON(t, "post", "second note", "--as", "agent-a", "--ticket", "AIRA-1"); exit != 0 || !resp.OK {
		t.Fatalf("post 2 exit=%d resp=%+v", exit, resp)
	}
	if resp, exit := runMsgCLIJSON(t, "ack", id1, "--as", "agent-b"); exit != 0 || !resp.OK {
		t.Fatalf("ack exit=%d resp=%+v", exit, resp)
	}

	// Default `aira show AIRA-1` shows compact badge `{open:2, unacked:1, total:2}`, no `message_items`.
	data1 := runShow()
	badgeRaw, err := json.Marshal(data1["messages"])
	if err != nil {
		t.Fatalf("marshal badge: %v", err)
	}
	var badge domain.TicketThreadSummary
	if err := json.Unmarshal(badgeRaw, &badge); err != nil {
		t.Fatalf("unmarshal badge %s: %v", string(badgeRaw), err)
	}
	if badge.Open != 2 || badge.Unacked != 1 || badge.Total != 2 {
		t.Fatalf("badge = %+v, want {Open:2 Unacked:1 Total:2}", badge)
	}
	if _, has := data1["message_items"]; has {
		t.Fatalf("message_items must be omitted without --messages")
	}

	// `aira show AIRA-1 --messages` includes both badge and full thread items.
	data2 := runShow("--messages")
	itemsRaw, err := json.Marshal(data2["message_items"])
	if err != nil {
		t.Fatalf("marshal message_items: %v", err)
	}
	var items []domain.Message
	if err := json.Unmarshal(itemsRaw, &items); err != nil {
		t.Fatalf("unmarshal message_items %s: %v", string(itemsRaw), err)
	}
	if len(items) != 2 {
		t.Fatalf("message_items len = %d, want 2", len(items))
	}
}

// Scenario 7: `aira msg hook-check` end-to-end against real daemon (Claude,
// Agy, Codex, OpenCode output formats, Layer-1 & Layer-2 non-looping watermark,
// zero CursorSM mutation, and daemon-down fail-open exit 0).
func TestBoardE2E_HookCheckAgainstRealDaemon(t *testing.T) {
	setupRealBoardDaemon(t)

	if resp, exit := runMsgCLIJSON(t, "post", "urgent review needed", "--as", "agent-a", "--to", "agent-h", "--kind", "request"); exit != 0 || !resp.OK {
		t.Fatalf("post exit=%d resp=%+v", exit, resp)
	}

	runHook := func(harness, wmDir, stdinJSON string) (string, int) {
		t.Helper()
		var out, errBuf bytes.Buffer
		argv := []string{"msg", "hook-check", "--harness", harness, "--as", "agent-h", "--watermark-dir", wmDir}
		exit := runWithInput(argv, &out, &errBuf, nonTTYReader{strings.NewReader(stdinJSON)})
		if errBuf.Len() != 0 {
			t.Fatalf("hook-check(%s) wrote unexpected stderr: %q", harness, errBuf.String())
		}
		return out.String(), exit
	}

	// Verify all 4 harness output contracts using isolated watermark dirs.
	t.Run("claude", func(t *testing.T) {
		wm := t.TempDir()
		// Layer-1 skip when stop_hook_active=true.
		out, exit := runHook("claude", wm, `{"stop_hook_active":true}`)
		if exit != 0 || out != "" {
			t.Fatalf("claude Layer-1 skip: exit=%d out=%q", exit, out)
		}
		// First check emits block decision.
		out, exit = runHook("claude", wm, `{"stop_hook_active":false}`)
		if exit != 0 {
			t.Fatalf("claude exit=%d", exit)
		}
		var payload map[string]string
		if err := json.Unmarshal([]byte(out), &payload); err != nil || payload["decision"] != "block" || !strings.Contains(payload["reason"], ": 1 (direct 1,") {
			t.Fatalf("claude output = %q", out)
		}
		// Layer-2 watermark prevents loop on second check.
		out2, exit2 := runHook("claude", wm, `{"stop_hook_active":false}`)
		if exit2 != 0 || out2 != "" {
			t.Fatalf("claude Layer-2 repeat should be silent, got exit=%d out=%q", exit2, out2)
		}
	})

	t.Run("agy", func(t *testing.T) {
		wm := t.TempDir()
		// Layer-1 skip on non-NO_TOOL_CALL or continuationActive=true -> empty protojson `{}`.
		out, exit := runHook("agy", wm, `{"terminationReason":"TOOL_CALL","continuationActive":false}`)
		if exit != 0 || strings.TrimSpace(out) != "{}" {
			t.Fatalf("agy Layer-1 skip: exit=%d out=%q", exit, out)
		}
		out, exit = runHook("agy", wm, `{"terminationReason":"NO_TOOL_CALL","continuationActive":true}`)
		if exit != 0 || strings.TrimSpace(out) != "{}" {
			t.Fatalf("agy continuation skip: exit=%d out=%q", exit, out)
		}
		// First check emits continue decision.
		out, exit = runHook("agy", wm, `{"terminationReason":"NO_TOOL_CALL","continuationActive":false}`)
		if exit != 0 {
			t.Fatalf("agy exit=%d", exit)
		}
		var payload map[string]string
		if err := json.Unmarshal([]byte(out), &payload); err != nil || payload["decision"] != "continue" || !strings.Contains(payload["reason"], ": 1 (direct 1,") {
			t.Fatalf("agy output = %q", out)
		}
		// Layer-2 repeat emits `{}`.
		out2, exit2 := runHook("agy", wm, `{"terminationReason":"NO_TOOL_CALL","continuationActive":false}`)
		if exit2 != 0 || strings.TrimSpace(out2) != "{}" {
			t.Fatalf("agy Layer-2 repeat: exit=%d out=%q", exit2, out2)
		}
	})

	t.Run("codex", func(t *testing.T) {
		wm := t.TempDir()
		out, exit := runHook("codex", wm, `{"stop_hook_active":false}`)
		if exit != 0 {
			t.Fatalf("codex exit=%d", exit)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(out), &payload); err != nil || payload["decision"] != "block" || len(payload) != 2 {
			t.Fatalf("codex strict 2-field output = %q", out)
		}
	})

	t.Run("opencode", func(t *testing.T) {
		wm := t.TempDir()
		out, exit := runHook("opencode", wm, `{}`)
		if exit != 0 {
			t.Fatalf("opencode exit=%d", exit)
		}
		var payload map[string]string
		if err := json.Unmarshal([]byte(out), &payload); err != nil || !strings.Contains(payload["nudge"], ": 1 (direct 1,") {
			t.Fatalf("opencode output = %q", out)
		}
	})

	// hook-check must NEVER mutate CursorSM: normal poll still delivers MSG-1
	// without emitting a peer-text notice banner.
	pollResp, exit := runMsgCLIJSON(t, "poll", "--as", "agent-h")
	if exit != 0 || !pollResp.OK || pollResp.Notice != "" {
		t.Fatalf("poll after hook-check exit=%d resp=%+v", exit, pollResp)
	}
	if got := decodeRespData[domain.PollResult](t, pollResp); len(got.Inbox) != 1 || got.Inbox[0].ID != "MSG-1" {
		t.Fatalf("hook-check mutated cursor: inbox = %+v", got.Inbox)
	}

	// Daemon-down fail-open: point XDG_RUNTIME_DIR to an empty dir without socket.
	t.Setenv("XDG_RUNTIME_DIR", shortRuntimeDir(t))
	downOut, downExit := runHook("claude", t.TempDir(), `{}`)
	if downExit != 0 || downOut != "" {
		t.Fatalf("daemon-down hook-check: exit=%d out=%q, want exit=0 empty", downExit, downOut)
	}
}

// Scenario 8: Real MCP `aira_msg` round-trip over real daemon socket
// (`post` -> `poll` -> `ack` -> sender receipt; `E_MSG_AGENT_REQUIRED` when unattested).
func TestBoardE2E_MCPAiraMsgRoundTrip(t *testing.T) {
	setupRealBoardDaemon(t)
	// Run outside any git/AIRA project to prove projectless MCP operation.
	t.Chdir(t.TempDir())

	callMCP := func(id int, args map[string]any) core.Response {
		t.Helper()
		reqLine, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "aira_msg",
				"arguments": args,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		if exit := runMCPWithDispatcher(context.Background(), strings.NewReader(string(reqLine)+"\n"), &out, &diag, nil); exit != 0 {
			t.Fatalf("MCP exit=%d out=%q diag=%q", exit, out.String(), diag.String())
		}
		var rpcResp struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(out.Bytes(), &rpcResp); err != nil || len(rpcResp.Result.Content) == 0 {
			t.Fatalf("decode MCP response %q: %v", out.String(), err)
		}
		var env core.Response
		if err := json.Unmarshal([]byte(rpcResp.Result.Content[0].Text), &env); err != nil {
			t.Fatalf("decode tool response %q: %v", rpcResp.Result.Content[0].Text, err)
		}
		return env
	}

	// Unattested caller without `agent` refused with E_MSG_AGENT_REQUIRED.
	unattested := callMCP(1, map[string]any{"operation": "poll"})
	if unattested.OK || unattested.Code != domain.CodeMsgAgentRequired {
		t.Fatalf("unattested MCP poll = %+v, want %s", unattested, domain.CodeMsgAgentRequired)
	}

	// Post -> Poll -> Ack -> Sender sees receipt.
	postEnv := callMCP(2, map[string]any{
		"operation": "post",
		"agent":     "mcp-a",
		"to":        "mcp-b",
		"body":      "hello from MCP",
		"kind":      "request",
	})
	if !postEnv.OK {
		t.Fatalf("MCP post failed: %+v", postEnv)
	}
	msgID := decodeRespData[domain.PostResult](t, postEnv).Message.ID

	pollBEnv := callMCP(3, map[string]any{
		"operation":   "poll",
		"agent":       "mcp-b",
		"auto_commit": true,
	})
	if !pollBEnv.OK || pollBEnv.Notice != "" {
		t.Fatalf("MCP pollB failed or had unexpected notice: %+v", pollBEnv)
	}
	pollB := decodeRespData[domain.PollResult](t, pollBEnv)
	if len(pollB.Inbox) != 1 || pollB.Inbox[0].ID != msgID {
		t.Fatalf("MCP pollB inbox = %+v, want [%s]", pollB.Inbox, msgID)
	}

	ackEnv := callMCP(4, map[string]any{
		"operation": "ack",
		"agent":     "mcp-b",
		"msg_id":    msgID,
		"reason":    "mcp acked",
	})
	if !ackEnv.OK {
		t.Fatalf("MCP ack failed: %+v", ackEnv)
	}

	pollAEnv := callMCP(5, map[string]any{
		"operation":   "poll",
		"agent":       "mcp-a",
		"auto_commit": true,
	})
	if !pollAEnv.OK {
		t.Fatalf("MCP pollA failed: %+v", pollAEnv)
	}
	pollA := decodeRespData[domain.PollResult](t, pollAEnv)
	if len(pollA.Inbox) != 0 {
		t.Fatalf("MCP sender inbox = %+v, want empty", pollA.Inbox)
	}
	if len(pollA.Receipts) != 1 || pollA.Receipts[0].State != domain.ReceiptStateAcked || pollA.Receipts[0].Reason != "mcp acked" {
		t.Fatalf("MCP sender receipts = %+v, want [ack / mcp acked]", pollA.Receipts)
	}
}

func int64Str(v int64) string {
	return strconv.FormatInt(v, 10)
}

// Round-2 E2E regressions against real daemon + real SQLite:
//   - P2-15: ReceiptSM guard precedence (closed/not-recipient wins over nack empty reason).
//   - P2-11: Stale hook watermark > head seq on fresh DB resets and nudges immediately.
//   - P2-16: Read-only MCP aira_msg (poll + peek:true + wait_ms) runs asynchronously and
//     never blocks pipelined JSON-RPC ping.
func TestBoardE2E_Round2Regressions(t *testing.T) {
	t.Run("P2-15 ReceiptSM guard precedence preserved end-to-end", func(t *testing.T) {
		setupRealBoardDaemon(t)
		p, exit := runMsgCLIJSON(t, "post", "guard order", "--as", "agent-a", "--to", "agent-b")
		if exit != 0 || !p.OK {
			t.Fatalf("post exit=%d resp=%+v", exit, p)
		}
		msgID := decodeRespData[domain.PostResult](t, p).Message.ID

		// Non-recipient calling `nack` without `--reason` must get E_MSG_NOT_RECIPIENT (Guard 3 before Guard 4).
		rNotRecip, exit := runMsgCLIJSON(t, "nack", msgID, "--as", "agent-c")
		if exit != 2 || rNotRecip.Code != domain.CodeMsgNotRecipient {
			t.Fatalf("non-recipient nack exit=%d resp=%+v, want E_MSG_NOT_RECIPIENT", exit, rNotRecip)
		}

		// Close the message, then addressed recipient calling `nack` without `--reason` must get E_MSG_CLOSED (Guard 1 before Guard 4).
		if cResp, cExit := runMsgCLIJSON(t, "close", msgID, "--as", "agent-a"); cExit != 0 || !cResp.OK {
			t.Fatalf("close exit=%d resp=%+v", cExit, cResp)
		}
		rClosed, exit := runMsgCLIJSON(t, "nack", msgID, "--as", "agent-b")
		if exit != 1 || rClosed.Code != domain.CodeMsgClosed {
			t.Fatalf("closed nack exit=%d resp=%+v, want exit=1 E_MSG_CLOSED", exit, rClosed)
		}
		// P2-5: oversized 513B reason on closed message must still return E_MSG_CLOSED (Guard 1 before Guard 4).
		rClosedLong, exit := runMsgCLIJSON(t, "nack", msgID, "--as", "agent-b", "--reason", strings.Repeat("x", domain.MaxMsgReasonBytes+1))
		if exit != 1 || rClosedLong.Code != domain.CodeMsgClosed {
			t.Fatalf("closed nack 513B reason exit=%d resp=%+v, want exit=1 E_MSG_CLOSED", exit, rClosedLong)
		}
	})

	t.Run("P2-6 hook-check advances watermark past >100 closed msgs against real SQLite", func(t *testing.T) {
		setupRealBoardDaemon(t)
		wmDir := t.TempDir()
		// Post 105 direct messages and close all 105 so >100 lifecycle events sit after seq 105.
		for i := 1; i <= 105; i++ {
			p, exit := runMsgCLIJSON(t, "post", "old "+int64Str(int64(i)), "--as", "agent-a", "--to", "agent-many")
			if exit != 0 || !p.OK {
				t.Fatalf("post %d exit=%d resp=%+v", i, exit, p)
			}
		}
		// Seed watermark at 105 (simulating user already nudged on initial posts, before closes).
		wmPath := hookWatermarkPath(wmDir, "agent-many")
		if err := writeHookWatermarkAtomic(wmPath, hookWatermarkRecord{Agent: "agent-many", LastNudgedSeq: 105}); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 105; i++ {
			id := "MSG-" + int64Str(int64(i))
			if c, exit := runMsgCLIJSON(t, "close", id, "--as", "agent-a"); exit != 0 || !c.OK {
				t.Fatalf("close %s exit=%d resp=%+v", id, exit, c)
			}
		}
		// Post 1 fresh message after the 105 closes (MSG-106).
		fresh, exit := runMsgCLIJSON(t, "post", "brand new after 105 closes", "--as", "agent-a", "--to", "agent-many")
		if exit != 0 || !fresh.OK {
			t.Fatalf("fresh post exit=%d resp=%+v", exit, fresh)
		}
		freshID := decodeRespData[domain.PostResult](t, fresh).Message.ID

		// Run up to 4 hook-check invocations; watermark progress must persist across empty runs and reach freshID!
		nudged := false
		for attempt := 0; attempt < 4; attempt++ {
			var out, errBuf bytes.Buffer
			exit := runWithInput([]string{"msg", "hook-check", "--harness", "claude", "--as", "agent-many", "--timeout", "2s", "--watermark-dir", wmDir}, &out, &errBuf, nonTTYReader{strings.NewReader(`{}`)})
			if exit != 0 {
				t.Fatalf("attempt %d exit=%d err=%q", attempt, exit, errBuf.String())
			}
			if strings.Contains(out.String(), ": 1 (direct 1,") {
				nudged = true
				break
			}
		}
		if !nudged {
			t.Fatalf("hook-check starved behind >100 closed events and never nudged %s", freshID)
		}
	})

	t.Run("P2-10 discoverBoardWorktreeID includes project_slug prefix and refuses >100B truncation", func(t *testing.T) {
		repo := makeAiraProjectRepo(t, "demo-proj", "DEMO")
		got := discoverBoardWorktreeID(context.Background(), repo)
		if !strings.HasPrefix(got, "demo-proj.") || domain.ValidateBoardIdentity(got) != nil {
			t.Fatalf("discoverBoardWorktreeID = %q, want demo-proj.<worktree_id>", got)
		}
		// Oversized slug + worktree_id (>100 bytes) must return "" rather than silently truncating.
		longSlug := strings.Repeat("a", 85)
		longRepo := makeAiraProjectRepo(t, longSlug, "LONG")
		if gotLong := discoverBoardWorktreeID(context.Background(), longRepo); gotLong != "" {
			t.Fatalf("oversized slug.worktree_id = %q, want empty (no silent truncation)", gotLong)
		}
	})

	t.Run("P2-11 scoped read-only MCP aira_msg poll (since:0, wait_ms) does not block pipelined ping", func(t *testing.T) {
		setupRealBoardDaemon(t)
		t.Chdir(t.TempDir())

		req1 := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"aira_msg","arguments":{"operation":"poll","agent":"mcp-scoped","since":0,"wait_ms":3000}}}`
		req2 := `{"jsonrpc":"2.0","id":2,"method":"ping"}`

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pr.Close()
		defer pw.Close()

		var outBuf safeBuffer
		done := make(chan int, 1)
		go func() {
			done <- runMCPWithDispatcher(ctx, pr, &outBuf, bytes.NewBuffer(nil), nil)
		}()

		_, _ = pw.WriteString(req1 + "\n" + req2 + "\n")
		deadline := time.Now().Add(time.Second)
		gotPing := false
		for time.Now().Before(deadline) {
			if strings.Contains(outBuf.String(), `"id":2`) {
				gotPing = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !gotPing {
			t.Fatalf("pipelined ping blocked behind scoped aira_msg poll (out=%q)", outBuf.String())
		}
		if p, exit := runMsgCLIJSON(t, "post", "wake scoped mcp", "--as", "agent-a", "--to", "mcp-scoped"); exit != 0 || !p.OK {
			t.Fatalf("wake post exit=%d resp=%+v", exit, p)
		}
		_ = pw.Close()
		select {
		case exit := <-done:
			if exit != 0 {
				t.Fatalf("MCP exit=%d out=%q", exit, outBuf.String())
			}
		case <-testdeadline.After(5 * time.Second):
			t.Fatal("MCP server did not exit")
		}
		if !strings.Contains(outBuf.String(), "wake scoped mcp") {
			t.Fatalf("scoped MCP poll missed wake message: %q", outBuf.String())
		}
	})

	t.Run("P2-11 stale watermark resets automatically against real fresh DB", func(t *testing.T) {
		setupRealBoardDaemon(t)
		wmDir := t.TempDir()
		wmPath := hookWatermarkPath(wmDir, "agent-fresh")
		// Simulate stale watermark from a previous DB that had reached seq 500.
		if err := writeHookWatermarkAtomic(wmPath, hookWatermarkRecord{Agent: "agent-fresh", LastNudgedSeq: 500}); err != nil {
			t.Fatal(err)
		}
		// Fresh DB only has 1 message at seq 1 (<20 items!).
		if p, exit := runMsgCLIJSON(t, "post", "hello fresh db", "--as", "agent-a", "--to", "agent-fresh"); exit != 0 || !p.OK {
			t.Fatalf("post exit=%d resp=%+v", exit, p)
		}
		var out, errBuf bytes.Buffer
		exit := runWithInput([]string{"msg", "hook-check", "--harness", "claude", "--as", "agent-fresh", "--watermark-dir", wmDir}, &out, &errBuf, nonTTYReader{strings.NewReader(`{}`)})
		if exit != 0 || !strings.Contains(out.String(), ": 1 (direct 1,") {
			t.Fatalf("stale watermark hook-check exit=%d out=%q err=%q, want nudge for MSG-1", exit, out.String(), errBuf.String())
		}
	})

	t.Run("P2-16 read-only MCP aira_msg poll+peek+wait_ms does not block pipelined ping", func(t *testing.T) {
		setupRealBoardDaemon(t)
		t.Chdir(t.TempDir())

		// Pipeline a 3s waiting read-only peek poll followed immediately by a ping.
		// Ping MUST return well before the 3s wait finishes!
		req1 := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"aira_msg","arguments":{"operation":"poll","agent":"mcp-waiter","peek":true,"wait_ms":3000}}}`
		req2 := `{"jsonrpc":"2.0","id":2,"method":"ping"}`

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pr.Close()
		defer pw.Close()

		var outBuf safeBuffer
		done := make(chan int, 1)
		go func() {
			done <- runMCPWithDispatcher(ctx, pr, &outBuf, bytes.NewBuffer(nil), nil)
		}()

		start := time.Now()
		_, _ = pw.WriteString(req1 + "\n" + req2 + "\n")

		// Wait up to 1s for ping response (id:2) while id:1 is still waiting for 3s!
		deadline := time.Now().Add(time.Second)
		gotPing := false
		for time.Now().Before(deadline) {
			if strings.Contains(outBuf.String(), `"id":2`) {
				gotPing = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !gotPing {
			t.Fatalf("pipelined ping blocked behind waiting aira_msg poll (elapsed=%v, out=%q)", time.Since(start), outBuf.String())
		}
		if strings.Contains(outBuf.String(), `"id":1`) {
			t.Fatalf("expected ping (id:2) to arrive before 3s wait (id:1): %q", outBuf.String())
		}
		// Wake the waiting poll by posting a message to mcp-waiter, then close stdin.
		if p, exit := runMsgCLIJSON(t, "post", "wake mcp", "--as", "agent-a", "--to", "mcp-waiter"); exit != 0 || !p.OK {
			t.Fatalf("wake post exit=%d resp=%+v", exit, p)
		}
		_ = pw.Close()
		select {
		case exit := <-done:
			if exit != 0 {
				t.Fatalf("MCP server exit=%d out=%q", exit, outBuf.String())
			}
		case <-testdeadline.After(5 * time.Second):
			t.Fatal("MCP server did not exit after wake + EOF")
		}
		if !strings.Contains(outBuf.String(), "wake mcp") {
			t.Fatalf("waiting MCP poll did not receive wake message: %q", outBuf.String())
		}
	})
}

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
