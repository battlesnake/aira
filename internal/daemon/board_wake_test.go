package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/domain"
	"aira/internal/runner"
	"aira/internal/testdeadline"
)

// boardCall runs one board request over a connection; with a false read the
// caller hangs up before the answer.
func boardCall(t *testing.T, s *Server, verb string, args map[string]any, read bool) core.Response {
	t.Helper()
	server, client := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.serveConnection(context.Background(), server)
	}()
	if err := writeFrame(client, RequestFrame{Proto: ProtocolVersion, Request: core.Request{Verb: verb, Args: args}}); err != nil {
		t.Fatal(err)
	}
	var frame ResponseFrame
	if read {
		if err := readFrame(client, &frame); err != nil {
			t.Fatal(err)
		}
	}
	_ = client.Close()
	<-done
	return frame.CoreResponse()
}

func newBoardServer(t *testing.T) (*Server, *hookedBoardStore) {
	t.Helper()
	s, bs := NewServer(testPaths(t)), newBoardStore(t)
	s.BoardStore, s.stopping = bs, make(chan struct{})
	return s, bs
}

func hookNotice(t *testing.T, s *Server, agent string, read bool) string {
	t.Helper()
	resp := boardCall(t, s, core.VerbMsgHookCheck, map[string]any{"agent": agent}, read)
	if !read {
		return ""
	}
	if !resp.OK {
		t.Fatalf("hook check: %+v", resp)
	}
	var res domain.HookCheckResult
	if err := decodeBoardArgs(resp.Data.(map[string]any), &res); err != nil {
		t.Fatal(err)
	}
	return res.Notice
}

// verifies: AIRA-435
//
// A hook that is killed before it reads the answer has told its session nothing.
func TestBoardHookCheckCountsOnlyAnAnswerThatWasWritten(t *testing.T) {
	s, bs := newBoardServer(t)
	if _, err := bs.PostMessage(context.Background(), domain.PostInput{From: "a", To: "me", Body: "x"}); err != nil {
		t.Fatal(err)
	}
	hookNotice(t, s, "me", false)
	if got := hookNotice(t, s, "me", true); !strings.Contains(got, "direct 1") {
		t.Fatalf("after a lost answer: %q", got)
	}
	if got := hookNotice(t, s, "me", true); got != "" {
		t.Fatalf("told twice: %q", got)
	}
}

// wakeRig is a daemon with a clock the test moves and a fake codex program.
type wakeRig struct {
	t *testing.T
	*Server
	bs  *hookedBoardStore
	now atomic.Int64 // unix nanoseconds
	dir string       // of the fake codex
}

const (
	wakeClaude = "cc-01957d4a-0000-7000-8000-000000000001"
	codexUUID  = "0199a213-81c0-7800-8aa1-bbab2a035a53"
	wakeCodex  = "codex-" + codexUUID
)

func newWakeRig(t *testing.T) *wakeRig {
	s, bs := newBoardServer(t)
	r := &wakeRig{t: t, Server: s, bs: bs, dir: t.TempDir()}
	r.now.Store(time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC).UnixNano())
	bs.SetBoardClock(func() time.Time { return time.Unix(0, r.now.Load()) })
	rec, err := json.Marshal(runner.CodexWake{Binary: filepath.Join(r.dir, "codex"), Home: "/codex/home"})
	if err == nil {
		err = os.MkdirAll(filepath.Dir(runner.CodexWakePathFor(s.Paths.StateHome)), 0o700)
	}
	if err == nil {
		err = os.WriteFile(runner.CodexWakePathFor(s.Paths.StateHome), rec, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	r.codexDoes("exit 0")
	t.Cleanup(s.boardWakes.Wait)
	return r
}

// codexDoes sets what the fake codex does after it has recorded its call.
func (r *wakeRig) codexDoes(then string) {
	r.t.Helper()
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s|' \"$PWD\" \"$CODEX_HOME\" \"$@\" >> %s/calls\necho >> %[1]s/calls\n%s\n", r.dir, then)
	if err := os.WriteFile(filepath.Join(r.dir, "codex"), []byte(script), 0o755); err != nil {
		r.t.Fatal(err)
	}
}

// codexCalls returns one line per codex run.
func (r *wakeRig) codexCalls() []string {
	raw, _ := os.ReadFile(filepath.Join(r.dir, "calls"))
	lines := strings.Split(string(raw), "\n")
	return lines[:len(lines)-1]
}

func (r *wakeRig) advance(d time.Duration) { r.now.Add(int64(d)) }

func (r *wakeRig) tick() { r.boardWakeTick(context.Background()) }

// post stores one message and returns the wake the sender is told.
func (r *wakeRig) post(from, to string) domain.Wake {
	r.t.Helper()
	resp := r.handleBoardRequest(context.Background(), "msg-post", map[string]any{"from": from, "to": to, "body": "x", "project": "p"})
	if !resp.OK {
		r.t.Fatalf("post: %+v", resp)
	}
	res := resp.Data.(domain.PostResult)
	if res.Wake == nil {
		return domain.Wake{}
	}
	warned := len(resp.Warnings) > 0
	if res.Wake.Result == domain.WakeNotWoken && !warned {
		r.t.Errorf("no warning for %+v", *res.Wake)
	}
	return *res.Wake
}

// postID stores one direct message and returns its id.
func (r *wakeRig) postID(from, to string) string {
	r.t.Helper()
	res, err := r.bs.PostMessage(context.Background(), domain.PostInput{From: from, To: to, Body: "x"})
	if err != nil {
		r.t.Fatal(err)
	}
	return res.Message.ID
}

func (r *wakeRig) wantWake(why string, got domain.Wake, result domain.WakeResult, reason string) {
	r.t.Helper()
	if got.Result != result || !strings.Contains(got.Reason, reason) {
		r.t.Errorf("%s: wake = %+v, want %s %q", why, got, result, reason)
	}
}

func (r *wakeRig) read(agent string, limit int) {
	r.t.Helper()
	if _, err := r.bs.PollBoard(context.Background(), domain.PollInput{Agent: agent, Limit: limit}); err != nil {
		r.t.Fatal(err)
	}
}

// waiting is one connected waiter.
type waiting struct {
	t     *testing.T
	reply chan domain.WaiterResult
}

// wait connects a waiter and returns when the daemon has looked at it once.
func (r *wakeRig) wait(agent string) *waiting {
	r.t.Helper()
	server, client := net.Pipe()
	w := &waiting{t: r.t, reply: make(chan domain.WaiterResult, 1)}
	served := make(chan struct{})
	go func() { defer close(served); r.serveConnection(context.Background(), server) }()
	r.t.Cleanup(func() { _ = client.Close(); <-served })
	if err := writeFrame(client, RequestFrame{Proto: ProtocolVersion, Request: core.Request{Verb: core.VerbMsgWait, Args: map[string]any{"agent": agent}}}); err != nil {
		r.t.Fatal(err)
	}
	go func() {
		var frame ResponseFrame
		if readFrame(client, &frame) != nil {
			return
		}
		var res domain.WaiterResult
		_ = json.Unmarshal(frame.Data, &res)
		w.reply <- res
	}()
	r.registered(agent, func() bool { return len(w.reply) == 1 })
	return w
}

// registered returns when agent has a waiter whose first decision is done.
func (r *wakeRig) registered(agent string, or func() bool) {
	r.t.Helper()
	r.eventually("a waiter for "+agent, func() bool {
		r.boardWaitersMu.Lock()
		defer r.boardWaitersMu.Unlock()
		return r.boardWaiters[agent] != nil || or()
	})
	r.boardWakes.Wait()
}

func (r *wakeRig) eventually(what string, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(testdeadline.Wait(5 * time.Second)); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatalf("never: %s", what)
		}
	}
}

func (w *waiting) woken(why string) (notice string) {
	w.t.Helper()
	select {
	case res := <-w.reply:
		if !strings.HasPrefix(res.Notice, "AIRA board: unread items") {
			w.t.Fatalf("%s: reply %+v, want a notice", why, res)
		}
		return res.Notice
	case <-testdeadline.After(5 * time.Second):
		w.t.Fatalf("%s: not woken", why)
	}
	return ""
}

func (w *waiting) dismissed(why string) {
	w.t.Helper()
	select {
	case res := <-w.reply:
		if !res.Closed || res.Notice != "" {
			w.t.Fatalf("%s: reply %+v, want a silent end", why, res)
		}
	case <-testdeadline.After(5 * time.Second):
		w.t.Fatalf("%s: still waiting", why)
	}
}

func (w *waiting) asleep(why string) {
	w.t.Helper()
	select {
	case res := <-w.reply:
		w.t.Fatalf("%s: woken with %+v", why, res)
	case <-time.After(30 * time.Millisecond):
	}
}

// verifies: AIRA-435, AIRA-445
//
// Only a direct message wakes a session, by every route: no broadcast, no receipt
// of any state and no received record does, when it is stored, at a tick, or when
// a waiter connects. The wake then counts everything unread, once. Nor does a
// message to its own name, or a direct message that expired unread.
//
// For a broadcast or a receipt the codex leg is quiet by the prefilter alone:
// the tick asks only about the Codex sessions that store.WakeTargets lists, and
// it lists only those with a direct message past their read position, so
// DecideWake is never asked. TestWakeTargetsHaveSomethingUnread pins that
// prefilter, and the other legs pin DecideWake for the same rows.
func TestBoardWakeSet(t *testing.T) {
	const opencodeID = "ses_d41356f42ffelt6sSEuXwRpVsN"
	const wakeAgy = "agy-71d781ac-ec12-4871-bfb4-cc9258f5e578"
	for _, tc := range []struct{ route, agent string }{
		{"claude waiter", wakeClaude}, {"agy watcher", wakeAgy}, {"wait under a chosen name", "asker"},
		{"codex queue", wakeCodex}, {"opencode plugin", "oc-" + opencodeID},
	} {
		t.Run(tc.route, func(t *testing.T) {
			r, ctx := newWakeRig(t), context.Background()
			r.admitNow = func() time.Time { return time.Unix(0, r.now.Load()) }
			if err := r.bs.TouchBoardContact(ctx, tc.agent, []string{"p"}); err != nil {
				t.Fatal(err)
			}
			var w *waiting
			fetched := ""
			switch tc.agent {
			case wakeCodex:
				boardCall(t, r.Server, core.VerbMsgHookCheck, map[string]any{"agent": wakeCodex, "harness": "codex", "session_id": codexUUID, "turn_end": true}, true)
			case "oc-" + opencodeID:
			default:
				w = r.wait(tc.agent)
			}
			// tick lets every route look once more.
			tick := func() {
				r.tick()
				if tc.agent == "oc-"+opencodeID {
					fetched += r.pluginTick(true, []string{opencodeID})
				}
			}
			quiet := func(why string) {
				t.Helper()
				tick()
				if w != nil {
					w.asleep(why)
					w = r.wait(tc.agent) // a session that connects with it unread
					w.asleep(why + ", connecting")
				}
				if calls := r.codexCalls(); len(calls) != 0 || fetched != "" {
					t.Fatalf("%s: codex runs %q, notices for %q", why, calls, fetched)
				}
				r.advance(domain.BoardNoticeRepeat)
			}
			tick()
			if got := r.post("peer", ""); got.Result != "" {
				t.Errorf("a broadcast reports a wake: %+v", got)
			}
			quiet("project broadcast")
			if resp := r.handleBoardRequest(ctx, "msg-post", map[string]any{"from": "peer", "body": "x", "all": true}); !resp.OK {
				t.Fatalf("post --all: %+v", resp)
			}
			quiet("machine broadcast")
			for i, state := range []string{"received", "ack", "nack", "done"} {
				by := fmt.Sprint("h", i)
				id := r.postID(tc.agent, by)
				if state == "received" {
					r.read(by, 0)
				} else if resp := r.handleBoardRequest(ctx, "msg-receipt", map[string]any{"msg_id": id, "by": by, "state": state, "reason": "why"}); !resp.OK {
					t.Fatalf("%s: %+v", state, resp)
				}
				quiet(state)
			}
			// A direct message to its own name and one that expired unread are not
			// unread direct messages. Unlike the rows above, both pass the codex
			// prefilter (store.WakeTargets), so here the codex leg asks DecideWake too.
			if got := r.post(tc.agent, tc.agent); got.Result != domain.WakeNone {
				t.Errorf("a message to its own name reports a wake: %+v", got)
			}
			quiet("message to its own name")
			if _, err := r.bs.PostMessage(ctx, domain.PostInput{From: "peer", To: tc.agent, Body: "x", TTLSeconds: 60}); err != nil {
				t.Fatal(err)
			}
			r.advance(2 * time.Minute)
			quiet("expired direct message")

			tick()
			got := r.post("peer", tc.agent)
			tick()
			// The expired message is still unread and a poll returns it, so the notice,
			// which counts what the poll returns, counts it.
			counts := domain.BoardNotice(tc.agent, domain.UnreadCounts{Direct: 2, Subscribed: 2, Receipts: 3})
			switch {
			case w != nil:
				r.wantWake("direct", got, domain.WakeHanded, "")
				if notice := w.woken("direct"); notice != counts {
					t.Errorf("woken with %q, want %q", notice, counts)
				}
				w = r.wait(tc.agent)
				tick()
				w.asleep("woken already")
			case tc.agent == wakeCodex:
				r.wantWake("direct", got, domain.WakeHanded, "")
				if calls := r.codexCalls(); len(calls) != 1 || !strings.Contains(calls[0], counts) {
					t.Errorf("codex runs %q, want one with %q", calls, counts)
				}
			default:
				r.wantWake("direct", got, domain.WakePending, "")
				if tick(); fetched != opencodeID {
					t.Errorf("notices for %q, want one for %q", fetched, opencodeID)
				}
			}
		})
	}
}

// verifies: AIRA-435
//
// A wake that led to no read is repeated after the repeat time, without a new
// post, and given up after the limit; a read starts the count again.
func TestBoardLostWakeIsRepeatedThenGivenUp(t *testing.T) {
	r := newWakeRig(t)
	const T = domain.BoardNoticeRepeat
	w := r.wait(wakeClaude)
	first := r.post("peer", wakeClaude)
	r.wantWake("first", first, domain.WakeHanded, "")
	w.woken("first")

	// The woken session reads nothing. Its next waiter must not be woken at once,
	// nor by a second message.
	w = r.wait(wakeClaude)
	r.advance(T - time.Second)
	second := r.post("peer", wakeClaude)
	r.wantWake("second message within the repeat time", second, domain.WakeWaiting, "woken")
	if second.At != first.At || second.NextAt == "" {
		t.Errorf("waiting = %+v, want the time of the first wake and the next one", second)
	}
	r.tick()
	w.asleep("within the repeat time")
	r.advance(time.Second)
	r.tick()
	w.woken("tick at the repeat time")
	// A partial page leaves an unread direct message, but it is a read.
	r.read(wakeClaude, 1)
	for i := range domain.BoardWakeLimit {
		w = r.wait(wakeClaude)
		r.advance(T)
		r.tick()
		w.woken(fmt.Sprintf("attempt %d after a partial read", i+1))
	}
	w = r.wait(wakeClaude)
	r.advance(10 * T)
	r.tick()
	w.asleep("after the limit")
	r.wantWake("after the limit", r.post("peer", wakeClaude), domain.WakeNotWoken, "3 wakes unanswered, last ")
	r.read(wakeClaude, 0)
	r.wantWake("after a read", r.post("peer", wakeClaude), domain.WakeHanded, "")
	w.woken("after a read")
}

// verifies: AIRA-435
//
// The turn hook and a waiter that is armed at the same turn end never both tell.
func TestBoardWakeAndTurnNoticeDoNotRepeatEachOther(t *testing.T) {
	r := newWakeRig(t)
	w := r.wait("me")
	r.post("peer", "me")
	w.woken("mid-turn")
	if got := hookNotice(t, r.Server, "me", true); got != "" {
		t.Errorf("the turn end repeats the wake: %q", got)
	}
	r.read("me", 0)
	r.advance(domain.BoardNoticeRepeat)

	r.post("peer", "me") // nobody waits
	r.advance(domain.BoardNoticeRepeat)
	if got := hookNotice(t, r.Server, "me", true); got == "" {
		t.Error("no notice at the turn end")
	}
	w = r.wait("me")
	w.asleep("armed after the notice")
	r.advance(domain.BoardNoticeRepeat)
	r.tick()
	w.woken("the notice was ignored for the repeat time")
}

// verifies: AIRA-435
func TestBoardWaiterNewestWinsAndALostAnswerChangesNothing(t *testing.T) {
	r := newWakeRig(t)
	old := r.wait("me")
	w := r.wait("me")
	old.dismissed("a newer waiter")
	r.post("peer", "me")
	w.woken("the newest")
	r.read("me", 0)
	r.advance(domain.BoardNoticeRepeat)

	// The waiter dies between the decision and the answer: with a pipe, an answer
	// that nobody reads fails.
	server, client := net.Pipe()
	served := make(chan struct{})
	go func() { defer close(served); r.serveConnection(context.Background(), server) }()
	if err := writeFrame(client, RequestFrame{Proto: ProtocolVersion, Request: core.Request{Verb: core.VerbMsgWait, Args: map[string]any{"agent": "me"}}}); err != nil {
		t.Fatal(err)
	}
	r.registered("me", func() bool { return false })
	go func() { time.Sleep(20 * time.Millisecond); _ = client.Close() }()
	r.wantWake("dead waiter", r.post("peer", "me"), domain.WakeNotWoken, "")
	<-served
	if got := hookNotice(t, r.Server, "me", true); !strings.Contains(got, "direct 1") {
		t.Errorf("a lost answer counts as told: %q", got)
	}
	if n := len(r.resolvedMsgWaitSlots()); n != 0 {
		t.Errorf("%d wait slots leaked", n)
	}
}

// verifies: AIRA-435
//
// Codex is pushed to only under the name its own thread id gives.
func TestBoardWakePushesToCodexUnderItsOwnNameOnly(t *testing.T) {
	r := newWakeRig(t)
	hook := func(agent, harness, session string) {
		t.Helper()
		if resp := boardCall(t, r.Server, core.VerbMsgHookCheck, map[string]any{"agent": agent, "harness": harness, "session_id": session}, true); !resp.OK {
			t.Fatalf("hook check: %+v", resp)
		}
	}
	hook("backend", "codex", codexUUID)
	r.wantWake("inherited name", r.post("peer", "backend"), domain.WakeNotWoken, "assigned name")
	hook("codex-main", "codex", "main")
	r.wantWake("thread name instead of an id", r.post("peer", "codex-main"), domain.WakeNotWoken, "assigned name")
	r.wantWake("no hook has run", r.post("peer", wakeCodex), domain.WakeNotWoken, "no wake channel")
	if calls := r.codexCalls(); len(calls) != 0 {
		t.Fatalf("codex ran: %q", calls)
	}
	hook(wakeCodex, "codex", codexUUID)
	r.read(wakeCodex, 0)
	got := r.post("peer", wakeCodex)
	r.wantWake("own name", got, domain.WakeHanded, "")
	want := []string{"/|/codex/home|queue|--thread|" + codexUUID + "|--message|" + domain.BoardNotice(wakeCodex, domain.UnreadCounts{Direct: 1}) + "|"}
	if calls := r.codexCalls(); got.Via != domain.WakeViaCodex || !slices.Equal(calls, want) {
		t.Errorf("via %q, codex runs:\n%q, want\n%q", got.Via, calls, want)
	}
	// The tick repeats it. A run that is stopped at the limit may have worked, and
	// what it started ends with it.
	r.codexQueueLimit = 300 * time.Millisecond
	r.codexDoes("sleep 60 & wait")
	for range 5 {
		r.advance(domain.BoardNoticeRepeat)
		r.tick()
	}
	if n := len(r.codexCalls()); n != domain.BoardWakeLimit {
		t.Errorf("%d runs, want %d", n, domain.BoardWakeLimit)
	}
	r.read(wakeCodex, 0)
	started := time.Now()
	r.wantWake("run stopped", r.post("peer", wakeCodex), domain.WakeUnknown, "stopped after")
	if took := time.Since(started); testdeadline.Exceeded(took, 1200*time.Millisecond) {
		t.Errorf("the run lasted %v: what it started was not ended", took)
	}
	// An attempt that told nobody leaves the turn notice due.
	if got := hookNotice(t, r.Server, wakeCodex, true); got == "" {
		t.Error("an unknown push silences the turn notice")
	}
}

// verifies: AIRA-435
//
// A Codex session does not notice the end of a background command, so a waiter
// must not take its wake: none connects, whether a hook has run or not, and one
// that is there all the same is passed over.
func TestBoardWakePushesToCodexPastAWaiter(t *testing.T) {
	r := newWakeRig(t)
	refused := func(why, agent string) {
		t.Helper()
		resp := boardCall(t, r.Server, core.VerbMsgWait, map[string]any{"agent": agent, "timeout_ms": 1000}, true)
		if resp.Code != domain.CodeMsgInvalid || !strings.Contains(resp.Error, agent+" needs no waiter") {
			t.Errorf("%s: %+v", why, resp)
		}
	}
	refused("no hook has run", wakeCodex)
	boardCall(t, r.Server, core.VerbMsgHookCheck, map[string]any{"agent": wakeCodex, "harness": "codex", "session_id": codexUUID}, true)
	refused("known session", wakeCodex)
	r.setBoardWaiter(wakeCodex, &boardWaiter{answer: make(chan waiterAnswer, 1)})
	got := r.post("peer", wakeCodex)
	r.wantWake("with a waiter", got, domain.WakeHanded, "")
	if n := len(r.codexCalls()); got.Via != domain.WakeViaCodex || n != 1 {
		t.Errorf("via %q, %d codex runs, want one", got.Via, n)
	}
	r.wait("codex-main").asleep("a chosen name that only starts like one")
}

// verifies: AIRA-435
//
// The same for an OpenCode session while a plugin names it.
func TestBoardWakeGoesToThePluginPastAWaiter(t *testing.T) {
	r := newWakeRig(t)
	r.admitNow = func() time.Time { return time.Unix(0, r.now.Load()) }
	const id = "ses_d41356f42ffelt6sSEuXwRpVsN"
	w := r.wait("oc-" + id)
	r.pluginTick(true, []string{id})
	w.dismissed("the plugin has taken over")
	if resp := boardCall(t, r.Server, core.VerbMsgWait, map[string]any{"agent": "oc-" + id, "timeout_ms": 1000}, true); resp.Code != domain.CodeMsgInvalid {
		t.Errorf("a waiter beside the plugin: %+v", resp)
	}
	r.setBoardWaiter("oc-"+id, &boardWaiter{answer: make(chan waiterAnswer, 1)})
	if got := r.post("peer", "oc-"+id); got.Result != domain.WakePending || got.Via != domain.WakeViaOpenCode {
		t.Errorf("wake = %+v, want the plugin's", got)
	}
	r.advance(pluginListedFor)
	r.wait("oc-" + id).woken("without a plugin")
}

// verifies: AIRA-435
//
// What an attempt came to is what `aira install --status` counts, and what the
// sender reads: a wake that fails is never counted as handed.
func TestBoardWakeCountsWhatAnAttemptCameTo(t *testing.T) {
	r := newWakeRig(t)
	r.db = r.bs.DB
	counted := func(why string, want map[string]int64) {
		t.Helper()
		report, err := r.db.VerbUse(context.Background(), time.Now(), 2)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]int64{}
		for _, row := range report.Rows {
			got[row.Verb+"/"+row.Harness] += row.Count
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s: counted %v, want %v", why, got, want)
		}
	}
	next := func() { r.read(wakeCodex, 0); r.advance(domain.BoardNoticeRepeat) }
	boardCall(t, r.Server, core.VerbMsgHookCheck, map[string]any{"agent": wakeCodex, "harness": "codex", "session_id": codexUUID}, true)

	r.codexDoes("echo no such thread >&2; exit 1")
	r.wantWake("failing", r.post("peer", wakeCodex), domain.WakeNotWoken, "codex queue: exit status 1")
	counted("failing", map[string]int64{"board-wake-not-woken/codex": 1})
	next()
	r.codexDoes("sleep 60")
	r.codexQueueLimit = 300 * time.Millisecond
	r.wantWake("cut off", r.post("peer", wakeCodex), domain.WakeUnknown, "stopped after")
	counted("cut off", map[string]int64{"board-wake-not-woken/codex": 1, "board-wake-unknown/codex": 1})
	next()
	if err := os.Remove(runner.CodexWakePathFor(r.Paths.StateHome)); err != nil {
		t.Fatal(err)
	}
	r.wantWake("no codex recorded", r.post("peer", wakeCodex), domain.WakeNotWoken, "no codex program is recorded")
	counted("no codex recorded", map[string]int64{"board-wake-not-woken/codex": 2, "board-wake-unknown/codex": 1})

	const id = "ses_d41356f42ffelt6sSEuXwRpVsN"
	if _, err := r.bs.PostMessage(context.Background(), domain.PostInput{From: "peer", To: "oc-" + id, Body: "x"}); err != nil {
		t.Fatal(err)
	}
	r.pluginTick(true, []string{id})
	r.pluginTick(true, []string{id}, map[string]any{"session_id": id, "error": strings.Repeat("x", 5000)})
	counted("refused by the session", map[string]int64{"board-wake-not-woken/codex": 2, "board-wake-unknown/codex": 1, "board-wake-not-woken/opencode": 1})
	d, err := r.bs.DecideWake(context.Background(), "oc-"+id, false, func(string) domain.WakeRoute { return domain.WakeRoute{} })
	if err != nil || d.Last == nil || len(d.Last.Reason) > 250 {
		t.Errorf("stored reason: %+v, %v", d.Last, err)
	}
}

// verifies: AIRA-435
//
// Off: no attempt, and no waiter ends, because in Antigravity the end alone
// starts a turn; turn notices go on. On again: the message that
// waited is handed over. The switch and the wake record survive a restart.
func TestBoardWakeSwitch(t *testing.T) {
	r := newWakeRig(t)
	set := func(off bool) {
		t.Helper()
		if resp := r.handleBoardRequest(context.Background(), core.VerbMsgWakeSwitch, map[string]any{"off": off}); !resp.OK {
			t.Fatalf("switch: %+v", resp)
		}
	}
	w := r.wait("me")
	set(true)
	r.wantWake("off", r.post("peer", "me"), domain.WakeNotWoken, "wake is off")
	r.tick()
	w.asleep("switched off")
	w = r.wait("me")
	w.asleep("connecting while off")
	set(false)
	r.tick()
	w.woken("switched on")

	set(true)
	r.Server = NewServer(testPaths(t))
	r.BoardStore, r.stopping = r.bs, make(chan struct{})
	r.wantWake("off after a restart", r.post("peer", "me"), domain.WakeNotWoken, "wake is off")
	if got := hookNotice(t, r.Server, "me", true); !strings.Contains(got, "direct 2") {
		t.Errorf("turn notice while off: %q", got)
	}
	set(false)
	r.advance(domain.BoardNoticeRepeat)
	r.wait("me").woken("switched on after a restart")
	r.Server = NewServer(testPaths(t))
	r.BoardStore, r.stopping = r.bs, make(chan struct{})
	r.wantWake("nobody connected after a restart", r.post("peer", "me"), domain.WakeNotWoken, "assigned name")
	w = r.wait("me")
	r.wantWake("woken before a restart", r.post("peer", "me"), domain.WakeWaiting, "woken")
	w.asleep("woken before a restart")
}

// verifies: AIRA-435
//
// show tells the sender the wake that followed the message, or what would happen
// now, and makes no attempt itself.
func TestBoardShowReportsTheWake(t *testing.T) {
	r := newWakeRig(t)
	show := func(id string) *domain.Wake {
		t.Helper()
		resp := r.handleBoardRequest(context.Background(), "msg-show", map[string]any{"msg_id": id})
		if !resp.OK {
			t.Fatalf("show: %+v", resp)
		}
		return resp.Data.(domain.Message).Wake
	}
	r.post("peer", "me")
	r.wantWake("no channel", *show("MSG-1"), domain.WakeNotWoken, "assigned name")
	w := r.wait("me")
	w.woken("connects")
	r.eventually("the wake is recorded", func() bool { got := show("MSG-1"); return got != nil && got.Result == domain.WakeHanded })
	if got := show("MSG-1"); got.Via != domain.WakeViaWaiter || got.At == "" {
		t.Errorf("wake = %+v", got)
	}
	r.read("me", 0)
	r.advance(domain.BoardNoticeRepeat)
	w = r.wait("me")
	if _, err := r.bs.PostMessage(context.Background(), domain.PostInput{From: "peer", To: "me", Body: "stored without a wake"}); err != nil {
		t.Fatal(err)
	}
	r.wantWake("not attempted yet", *show("MSG-2"), domain.WakeWaiting, "")
	w.asleep("show")
	r.post("peer", "")
	if got := show("MSG-3"); got != nil {
		t.Errorf("a broadcast has a wake: %+v", got)
	}
}

// verifies: AIRA-435
//
// An agent is asked for a watcher while none is connected. A turn that has ended
// is continued for it at most three times until one has woken it; the line at a turn
// start costs nothing and goes on.
func TestBoardHookCheckAsksForAWatcher(t *testing.T) {
	r := newWakeRig(t)
	const id = "71d781ac-ec12-4871-bfb4-cc9258f5e578"
	const agent = "agy-" + id
	type moment struct{ watcher, end bool }
	none, start, end := moment{}, moment{watcher: true}, moment{watcher: true, end: true}
	asked := func(why, as string, at moment, want bool) {
		t.Helper()
		resp := boardCall(t, r.Server, core.VerbMsgHookCheck, map[string]any{"agent": as, "harness": "agy", "session_id": id, "watcher": at.watcher, "turn_end": at.end}, true)
		var res domain.HookCheckResult
		if err := decodeBoardArgs(resp.Data.(map[string]any), &res); err != nil {
			t.Fatal(err)
		}
		if res.Watcher != want {
			t.Errorf("%s: asked = %v, want %v", why, res.Watcher, want)
		}
	}
	asked("a harness that cannot run one", agent, none, false)
	asked("an assigned name", "backend", start, false)
	for range domain.BoardWatcherAskLimit {
		asked("turn end, none connected", agent, end, true)
	}
	asked("turn end, asked often enough", agent, end, false)
	asked("turn start", agent, start, true)

	w := r.wait(agent)
	dismissBoardWaiter(r.setBoardWaiter(agent, nil))
	w.dismissed("ended early")
	asked("turn end, after a watcher that woke nobody", agent, end, false)
	w = r.wait(agent)
	asked("turn start with a watcher", agent, start, false)
	asked("turn end with a watcher", agent, end, false)
	r.wantWake("through the watcher", r.post("peer", agent), domain.WakeHanded, "")
	w.woken("asked for")
	asked("turn end after the watcher has done its work", agent, end, true)

	if err := r.bs.SetWakeOff(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	asked("wakes are off, turn start", agent, start, false)
	asked("wakes are off, turn end", agent, end, false)
}

// pluginTick is one tick of an OpenCode plugin instance: it returns the sessions that
// got a notice.
func (r *wakeRig) pluginTick(read bool, sessions []string, outcomes ...map[string]any) string {
	r.t.Helper()
	resp := boardCall(r.t, r.Server, core.VerbMsgWakeDue, map[string]any{"sessions": sessions, "outcomes": outcomes}, read)
	if !read {
		return ""
	}
	var res domain.PluginTickResult
	if err := decodeBoardArgs(resp.Data.(map[string]any), &res); !resp.OK || err != nil {
		r.t.Fatalf("tick: %+v, %v", resp, err)
	}
	var ids []string
	for _, n := range res.Notices {
		if name := "oc-" + n.SessionID; !strings.HasSuffix(n.Text, "aira msg poll --as "+name) {
			r.t.Errorf("notice for %s: %q", name, n.Text)
		}
		ids = append(ids, n.SessionID)
	}
	return strings.Join(ids, " ")
}

// verifies: AIRA-435
//
// The OpenCode plugin comes for its notices. Each instance gets those of the
// sessions it names; only its report says whether the session has it.
func TestBoardWakeDueForThePluginsOwnSessions(t *testing.T) {
	r := newWakeRig(t)
	r.admitNow = func() time.Time { return time.Unix(0, r.now.Load()) }
	const a, b = "ses_d41356f42ffelt6sSEuXwRpVsN", "ses_d41356f42ffelt6sSEuXwRpVsO"
	here, there := []string{a}, []string{b}
	want := func(why, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: notices for %q, want %q", why, got, want)
		}
	}
	last := func(why string, result domain.WakeResult, reason string) {
		t.Helper()
		d, err := r.bs.DecideWake(context.Background(), "oc-"+a, false, func(string) domain.WakeRoute { return domain.WakeRoute{} })
		if err != nil || d.Last == nil {
			t.Fatalf("%s: %+v, %v", why, d, err)
		}
		r.wantWake(why, *d.Last, result, reason)
	}

	r.wantWake("no instance names it", r.post("peer", "oc-"+a), domain.WakeNotWoken, "no wake channel")
	want("another directory's instance", r.pluginTick(true, there), "")
	if got := r.connectedSessions(); len(got) != 1 || got["opencode"] != 1 {
		t.Errorf("connected: %v", got)
	}
	want("its own instance", r.pluginTick(true, here), a)
	last("not reported yet", domain.WakePending, "")
	want("the next tick", r.pluginTick(true, here, map[string]any{"session_id": a}), "")
	last("reported", domain.WakeHanded, "")
	if got := hookNotice(t, r.Server, "oc-"+a, true); got != "" {
		t.Errorf("told again at the turn end: %q", got)
	}

	r.read("oc-"+a, 0)
	r.advance(domain.BoardNoticeRepeat)
	r.pluginTick(true, here)
	r.wantWake("while the instance ticks", r.post("peer", "oc-"+a), domain.WakePending, "")
	want("the other directory's instance, while a notice for a is due", r.pluginTick(true, there), "")
	r.advance(pluginListedFor)
	if got := r.connectedSessions(); len(got) != 0 {
		t.Errorf("connected after the instance is gone: %v", got)
	}
	r.wantWake("the instance is gone", r.post("peer", "oc-"+a), domain.WakeNotWoken, "no wake channel")
	r.pluginTick(false, here)
	last("the instance died before it read the answer", domain.WakeNotWoken, "did not take it")
	r.advance(domain.BoardNoticeRepeat)
	want("again", r.pluginTick(true, here), a)
	want("the session refused it", r.pluginTick(true, here, map[string]any{"session_id": a, "error": "Error: gone"}), "")
	last("the session refused it", domain.WakeNotWoken, "opencode: Error: gone")
	if got := hookNotice(t, r.Server, "oc-"+a, true); got == "" {
		t.Error("a refused notice silences the turn notice")
	}

	r.read("oc-"+a, 0)
	r.advance(domain.BoardNoticeRepeat)
	r.post("peer", "oc-"+a)
	if err := r.bs.SetWakeOff(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	want("wakes are off", r.pluginTick(true, here), "")
}

// verifies: AIRA-435
//
// Only a stored direct message wakes: a dry run and a post to every session do not.
// A dry run does not even make the connected waits look again.
func TestBoardWakeNotForADryRunOrABroadcast(t *testing.T) {
	r := newWakeRig(t)
	r.wantWake("a stored message", r.post("peer", "cc-x"), domain.WakeNotWoken, "assigned name")
	for name, args := range map[string]map[string]any{
		"dry run":       {"to": "cc-x", "dry_run": true},
		"every session": {"all": true},
	} {
		args["from"], args["body"] = "peer", "y"
		looked := r.boardNotifier.Current()
		resp := r.handleBoardRequest(context.Background(), "msg-post", args)
		if !resp.OK || resp.Data.(domain.PostResult).Wake != nil {
			t.Errorf("%s: %+v", name, resp)
		}
		notified := false
		select {
		case <-looked:
			notified = true
		default:
		}
		if stored := args["dry_run"] == nil; notified != stored {
			t.Errorf("%s: waits notified = %v, want %v", name, notified, stored)
		}
	}
}
