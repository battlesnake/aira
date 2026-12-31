package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"aira/internal/core"
	"aira/internal/domain"
	"aira/internal/runner"
)

// boardHookCheck answers a turn hook. The notice in it is already recorded as
// given; the returned function takes it back when the answer was not written.
//
// covers: AIRA-435
func (s *Server) boardHookCheck(ctx context.Context, args map[string]any) (core.Response, func(bool)) {
	none := func(bool) {}
	bs, ok := s.boardStore()
	if !ok {
		return boardErrorResponse(CodeUnavailable, CodeUnavailable+": board store is unavailable"), none
	}
	var in domain.HookCheckInput
	if err := decodeBoardArgs(args, &in); err != nil {
		return boardStoreErrorResponse(err), none
	}
	if !runner.IsSessionName(in.Harness, in.SessionID, strings.TrimSpace(in.Agent)) {
		in.Harness, in.SessionID = "", ""
	}
	if in.Ended {
		if in.SessionID != "" {
			dismissBoardWaiter(s.setBoardWaiter(strings.TrimSpace(in.Agent), nil))
		}
		return core.Response{OK: true, Code: "OK", Data: domain.HookCheckResult{}}, none
	}
	notice, err := bs.TakeNotice(ctx, in)
	if err != nil {
		return boardStoreErrorResponse(err), none
	}
	res := domain.HookCheckResult{Notice: notice.Text}
	if in.Watcher != "" && in.SessionID != "" && !s.boardWaiterConnected(notice.Agent) {
		if res.Watcher, err = bs.AskForWatcher(ctx, notice.Agent, in.Watcher); err != nil {
			log.Printf("aira daemon: ask for a board watcher: %v", err)
		}
	}
	return core.Response{OK: true, Code: "OK", Data: res}, func(wrote bool) {
		if wrote || notice.Text == "" {
			return
		}
		if err := bs.WithdrawNotice(ctx, notice); err != nil {
			log.Printf("aira daemon: withdraw board notice: %v", err)
		}
	}
}

const boardWakeInterval = time.Minute

// boardWaiter is one connected unscoped wait. Whoever removes it from
// Server.boardWaiters must send it exactly one answer.
type boardWaiter struct{ answer chan waiterAnswer }

// waiterAnswer ends a wait: with a notice that wakes the session, or without a
// word. written, when set, learns whether the client was reached.
type waiterAnswer struct {
	notice  string
	written chan bool
}

// setBoardWaiter puts w in agent's place, nil for none, and returns who was there.
func (s *Server) setBoardWaiter(agent string, w *boardWaiter) *boardWaiter {
	s.boardWaitersMu.Lock()
	defer s.boardWaitersMu.Unlock()
	old := s.boardWaiters[agent]
	if w != nil {
		s.boardWaiters[agent] = w
	} else {
		delete(s.boardWaiters, agent)
	}
	return old
}

func (s *Server) boardWaiterConnected(agent string) bool {
	s.boardWaitersMu.Lock()
	defer s.boardWaitersMu.Unlock()
	return s.boardWaiters[agent] != nil
}

// leaveBoardWaiter removes w unless somebody took it already.
func (s *Server) leaveBoardWaiter(agent string, w *boardWaiter) bool {
	s.boardWaitersMu.Lock()
	defer s.boardWaitersMu.Unlock()
	if s.boardWaiters[agent] != w {
		return false
	}
	delete(s.boardWaiters, agent)
	return true
}

// dismissBoardWaiter ends w, nil for none, without a word.
func dismissBoardWaiter(w *boardWaiter) {
	if w != nil {
		w.answer <- waiterAnswer{}
	}
}

// boardWait serves an unscoped `aira msg wait`: it blocks until the wake decision
// makes an attempt for the agent, and answers with the notice. It delivers no
// message. The newest waiter of a name wins. The returned function must be told
// whether the answer was written.
//
// covers: AIRA-435
func (s *Server) boardWait(ctx context.Context, args map[string]any) (core.Response, func(bool)) {
	none := func(bool) {}
	bs, ok := s.boardStore()
	if !ok {
		return boardErrorResponse(CodeUnavailable, CodeUnavailable+": board store is unavailable"), none
	}
	var req struct {
		domain.PollInput
		TimeoutMS int64 `json:"timeout_ms"`
	}
	if err := decodeBoardArgs(args, &req); err != nil {
		return boardStoreErrorResponse(err), none
	}
	if err := req.PollInput.Validate(); err != nil {
		return boardStoreErrorResponse(err), none
	}
	if req.TimeoutMS < 0 || req.TimeoutMS > math.MaxInt64/int64(time.Millisecond) {
		return boardErrorResponse(domain.CodeMsgInvalid, fmt.Sprintf("wait timeout_ms %d is out of range", req.TimeoutMS)), none
	}
	agent := strings.TrimSpace(req.Agent)
	if why := s.waiterRefusal(agent); why != "" {
		return boardErrorResponse(domain.CodeMsgInvalid, why), none
	}
	slots := s.resolvedMsgWaitSlots()
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		return boardErrorResponse(CodeBusy, CodeBusy+": too many concurrent board wait requests"), none
	}
	if err := bs.TouchBoardContact(ctx, agent, req.Workspaces); err != nil {
		return boardStoreErrorResponse(err), none
	}

	w := &boardWaiter{answer: make(chan waiterAnswer, 1)}
	s.boardWakes.Add(1)
	dismissBoardWaiter(s.setBoardWaiter(agent, w))
	go func() {
		defer s.boardWakes.Done()
		s.wakeBoardAgent(context.WithoutCancel(ctx), bs, agent)
	}()
	var timeout <-chan time.Time
	if req.TimeoutMS > 0 {
		timer := time.NewTimer(time.Duration(req.TimeoutMS) * time.Millisecond)
		defer timer.Stop()
		timeout = timer.C
	}
	reply := func(res domain.WaiterResult) core.Response { return core.Response{OK: true, Code: "OK", Data: res} }
	var resp core.Response
	var answer waiterAnswer
	select {
	case answer = <-w.answer:
	case <-timeout:
		resp = boardErrorResponse(domain.CodeMsgWaitTimeout, domain.CodeMsgWaitTimeout+": timed out waiting for board events")
	case <-s.stopping:
		resp = reply(domain.WaiterResult{EOF: true})
	case <-ctx.Done():
		resp = boardErrorResponse(CodeUnavailable, CodeUnavailable+": peer disconnected during board wait")
	}
	if resp.Code != "" {
		if s.leaveBoardWaiter(agent, w) {
			return resp, none
		}
		answer = <-w.answer
	}
	if answer.notice == "" {
		return reply(domain.WaiterResult{Closed: true}), none
	}
	return reply(domain.WaiterResult{Notice: answer.notice}), func(wrote bool) { answer.written <- wrote }
}

// wakeBoardAgent asks the one wake question for agent and makes the attempt when
// one is due.
//
// covers: AIRA-435
func (s *Server) wakeBoardAgent(ctx context.Context, bs domain.BoardStore, agent string) domain.Wake {
	d, err := bs.DecideWake(ctx, agent, true, func(harness string) domain.WakeRoute { return s.wakeRoute(agent, harness) })
	if err != nil {
		return domain.Wake{Result: domain.WakeNotWoken, Reason: fmt.Sprintf("not evaluated: %v", err)}
	}
	if !d.Attempt {
		return d.Wake
	}
	var out domain.WakeOutcome
	switch d.Wake.Via {
	case domain.WakeViaWaiter:
		out = s.answerWaiter(agent, d.Notice.Text)
	case domain.WakeViaCodex:
		codex, _ := s.codexWake()
		out = runCodexQueue(ctx, codex, d.SessionID, d.Notice.Text, s.codexQueueLimit)
	}
	if err := bs.FinishWake(ctx, d.Notice, out); err != nil {
		log.Printf("aira daemon: record board wake: %v", err)
	}
	s.countBoardWake(agent, out.Result)
	d.Wake.Result, d.Wake.Reason = out.Result, out.Reason
	return d.Wake
}

// countBoardWake counts what a wake came to, for `aira install --status`.
func (s *Server) countBoardWake(agent string, result domain.WakeResult) {
	s.recordVerbUse(map[string]any{
		"verb": VerbUseBoardWake + "-" + string(result), "face": VerbUseFaceHook, "harness": runner.SessionHarnessOf(agent),
	})
}

// connectedSessions counts the sessions with a waiter or a plugin, per harness.
func (s *Server) connectedSessions() map[string]int {
	s.boardWaitersMu.Lock()
	defer s.boardWaitersMu.Unlock()
	counts := map[string]int{}
	for agent := range s.boardWaiters {
		counts[runner.SessionHarnessOf(agent)]++
	}
	for agent, ses := range s.pluginSessions {
		if s.boardWaiters[agent] == nil && s.admitNowTime().Sub(ses.listed) < pluginListedFor {
			counts[runner.SessionHarnessOf(agent)]++
		}
	}
	return counts
}

// FetchBoardAgents asks a running daemon for its agents. It never starts one.
func FetchBoardAgents(paths Paths) (domain.ListAgentsResult, error) {
	var res domain.ListAgentsResult
	ctx, cancel := context.WithTimeout(context.Background(), dumpHistoryTimeout)
	defer cancel()
	frame, err := Exchange(ctx, paths.SocketPath, RequestFrame{Proto: ProtocolVersion, Request: core.Request{Verb: core.VerbMsgAgents, Args: map[string]any{}}})
	if err != nil {
		return res, err
	}
	if !frame.OK {
		return res, errors.New(frame.Error)
	}
	return res, json.Unmarshal(frame.Data, &res)
}

// wakeRoute returns how agent can be woken now; harness is that of the session
// the store holds for the name. A route into the session itself comes before a
// waiter, whose end does not start a turn in every harness.
//
// covers: AIRA-435
func (s *Server) wakeRoute(agent, harness string) domain.WakeRoute {
	switch {
	case harness == "codex":
		if _, known := s.codexWake(); !known {
			return domain.WakeRoute{Reason: "no codex program is recorded (aira install --board-hooks=codex records it)"}
		}
		return domain.WakeRoute{Via: domain.WakeViaCodex}
	case s.pluginListed(agent):
		return domain.WakeRoute{Via: domain.WakeViaOpenCode, Fetched: true}
	case s.boardWaiterConnected(agent):
		return domain.WakeRoute{Via: domain.WakeViaWaiter}
	}
	if _, derived := runner.ShortConfineSessionOwner(agent); !derived {
		return domain.WakeRoute{Reason: "assigned name"}
	}
	return domain.WakeRoute{Reason: "no wake channel"}
}

func (s *Server) codexWake() (runner.CodexWake, bool) {
	return runner.ReadCodexWake(runner.CodexWakePathFor(s.Paths.StateHome))
}

// waiterRefusal says why an unscoped wait cannot wake agent, "" when it can. A
// Codex session does not notice that a background command has ended, and an
// OpenCode session that a plugin names gets its notice from the plugin. A waiter
// there would only take the wake, or hold up the turn it runs in.
//
// covers: AIRA-435
func (s *Server) waiterRefusal(agent string) string {
	_, derived := runner.ShortConfineSessionOwner(agent)
	if (derived && runner.SessionHarnessOf(agent) == "codex") || s.pluginListed(agent) {
		return agent + " needs no waiter: the end of a wait does not wake this session. aira starts a turn in it itself, from its first turn with the board hook on. " +
			"To wait for an answer inside a turn, use --receipts-for <MSG-ID> or --since <seq>"
	}
	return ""
}

func (s *Server) answerWaiter(agent, notice string) domain.WakeOutcome {
	w := s.setBoardWaiter(agent, nil)
	if w == nil {
		return domain.WakeOutcome{Result: domain.WakeNotWoken, Reason: "its watcher has just ended"}
	}
	written := make(chan bool, 1)
	w.answer <- waiterAnswer{notice: notice, written: written}
	select {
	case ok := <-written:
		if ok {
			return domain.WakeOutcome{Result: domain.WakeHanded}
		}
		return domain.WakeOutcome{Result: domain.WakeNotWoken, Reason: "its watcher is gone"}
	case <-time.After(s.resolvedDeadlines().Write + 5*time.Second):
		return domain.WakeOutcome{Result: domain.WakeUnknown, Reason: "its watcher did not take the notice in time"}
	}
}

// boardWakeTick asks again for every agent that can be reached: a wake that was
// waiting is made, and one that led to no read is repeated.
func (s *Server) boardWakeTick(ctx context.Context) {
	bs, ok := s.boardStore()
	if !ok {
		return
	}
	agents, err := bs.WakeTargets(ctx)
	if err != nil {
		log.Printf("aira daemon: list board wake targets: %v", err)
	}
	s.boardWaitersMu.Lock()
	agents = slices.AppendSeq(agents, maps.Keys(s.boardWaiters))
	s.boardWaitersMu.Unlock()
	for _, agent := range agents {
		if ctx.Err() != nil {
			return
		}
		s.wakeBoardAgent(context.WithoutCancel(ctx), bs, agent)
	}
}

func (s *Server) runBoardWakes(ctx context.Context) {
	ticker := time.NewTicker(boardWakeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.boardWakeTick(ctx)
		}
	}
}

// handleBoardWakeSwitch stores the owner's switch. While wakes are off, waiters
// stay connected without an answer, because the end of one starts a turn in agy;
// turn notices go on.
func (s *Server) handleBoardWakeSwitch(ctx context.Context, bs domain.BoardStore, args map[string]any) core.Response {
	var req struct {
		Off *bool `json:"off"`
	}
	if err := decodeBoardArgs(args, &req); err != nil {
		return boardStoreErrorResponse(err)
	}
	if req.Off == nil {
		return boardErrorResponse(domain.CodeMsgInvalid, "off is required")
	}
	if err := bs.SetWakeOff(ctx, *req.Off); err != nil {
		return boardStoreErrorResponse(err)
	}
	return core.Response{OK: true, Code: "OK", Data: map[string]any{"off": *req.Off}}
}

// SetBoardWake switches wakes off or on in a running daemon. It never starts one.
func SetBoardWake(paths Paths, off bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), dumpHistoryTimeout)
	defer cancel()
	frame, err := Exchange(ctx, paths.SocketPath, RequestFrame{
		Proto: ProtocolVersion, Request: core.Request{Verb: core.VerbMsgWakeSwitch, Args: map[string]any{"off": off}},
	})
	if err == nil && !frame.OK {
		err = errors.New(frame.Error)
	}
	return err
}

// showWake reports the wake that followed a direct message, or what the board
// would do for its target now. It makes no attempt.
func (s *Server) showWake(ctx context.Context, bs domain.BoardStore, msg domain.Message) *domain.Wake {
	d, err := bs.DecideWake(ctx, msg.To, false, func(harness string) domain.WakeRoute { return s.wakeRoute(msg.To, harness) })
	if err != nil {
		return &domain.Wake{Result: domain.WakeNotWoken, Reason: fmt.Sprintf("not evaluated: %v", err)}
	}
	created, err := time.Parse(time.RFC3339Nano, msg.CreatedAt)
	switch {
	case err == nil && d.Last != nil && !d.LastAt.Before(created):
		return d.Last
	case d.Attempt:
		return &domain.Wake{Result: domain.WakeWaiting, Via: d.Wake.Via, Reason: "due"}
	case d.Wake.Result == domain.WakeNone:
		return nil
	}
	return &d.Wake
}
