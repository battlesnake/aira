package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/store"
)

const (
	msgWaitBackoffMin = 50 * time.Millisecond
	msgWaitBackoffMax = 2 * time.Second
)

// exchangeMsgWait is the injectable long-poll socket seam for WaitClientSM.
var exchangeMsgWait = daemon.ExchangeLongWait

// msgWaitWireResult decodes a `msg-wait` response payload (PollResult + optional daemon-shutdown EOF flag).
type msgWaitWireResult struct {
	domain.PollResult
	EOF bool `json:"eof,omitempty"`
}

// waitClientState is the unexported state of WaitClientSM (SM-8).
type waitClientState uint8

const (
	waitClientInit waitClientState = iota
	waitClientExchanging
	waitClientBackoff
	waitClientDone
)

func (s waitClientState) String() string {
	switch s {
	case waitClientInit:
		return "init"
	case waitClientExchanging:
		return "exchanging"
	case waitClientBackoff:
		return "backoff"
	case waitClientDone:
		return "done"
	default:
		return fmt.Sprintf("unknown(%d)", s)
	}
}

type waitClientEventKind uint8

const (
	waitEventStart waitClientEventKind = iota
	waitEventGotEvents
	waitEventTimedOut
	waitEventDaemonEOF
	waitEventTransient
	waitEventBackoffElapsed
	waitEventFatal
	waitEventSignal
)

type waitClientEvent struct {
	kind   waitClientEventKind
	result *msgWaitWireResult
	resp   *core.Response
}

type waitClientActionKind uint8

const (
	waitActionExchange waitClientActionKind = iota
	waitActionSleep
	waitActionDone
)

type waitClientAction struct {
	kind      waitClientActionKind
	timeout   time.Duration
	hasBudget bool
	sleep     time.Duration
	exitCode  int
	result    *msgWaitWireResult
	errResp   *core.Response
}

// WaitClientSM (SM-8) is the encapsulated ephemeral client reconnect state
// machine for `aira msg wait`. All mutable fields are unexported and mutated
// exclusively through Transition.
type WaitClientSM struct {
	state       waitClientState
	hasDeadline bool
	deadline    time.Time
	minBackoff  time.Duration
	maxBackoff  time.Duration
	backoff     time.Duration
	attempts    int
	seenDaemon  bool
	exitCode    int
	lastResult  *msgWaitWireResult
	lastError   *core.Response
}

// newWaitClientSM initializes a WaitClientSM in the Init state.
// totalTimeout <= 0 means wait indefinitely until matching events or signal.
func newWaitClientSM(now time.Time, totalTimeout, minBackoff, maxBackoff time.Duration) *WaitClientSM {
	if minBackoff <= 0 {
		minBackoff = msgWaitBackoffMin
	}
	if maxBackoff < minBackoff {
		maxBackoff = minBackoff
	}
	sm := &WaitClientSM{
		state:      waitClientInit,
		minBackoff: minBackoff,
		maxBackoff: maxBackoff,
		backoff:    minBackoff,
	}
	if totalTimeout > 0 {
		sm.hasDeadline = true
		sm.deadline = now.Add(totalTimeout)
	}
	return sm
}

// State returns the current state name for inspection/testing.
func (sm *WaitClientSM) State() string { return sm.state.String() }

// ExitCode returns the terminal exit code once in Done state.
func (sm *WaitClientSM) ExitCode() int { return sm.exitCode }

// Attempts returns how many exchanges were started.
func (sm *WaitClientSM) Attempts() int { return sm.attempts }

func (sm *WaitClientSM) remaining(now time.Time) (time.Duration, bool) {
	if !sm.hasDeadline {
		return 0, false
	}
	rem := sm.deadline.Sub(now)
	if rem < 0 {
		rem = 0
	}
	return rem, true
}

func (sm *WaitClientSM) timeoutResponse() *core.Response {
	return &core.Response{
		OK:    false,
		Code:  domain.CodeMsgWaitTimeout,
		Error: domain.CodeMsgWaitTimeout + ": wait timed out with no matching board events",
		Exit:  codes.ExitForCode(domain.CodeMsgWaitTimeout),
	}
}

func (sm *WaitClientSM) finishDone(exit int, result *msgWaitWireResult, errResp *core.Response) waitClientAction {
	sm.state = waitClientDone
	sm.exitCode = exit
	sm.lastResult = result
	sm.lastError = errResp
	return waitClientAction{
		kind:     waitActionDone,
		exitCode: exit,
		result:   result,
		errResp:  errResp,
	}
}

func (sm *WaitClientSM) finishBudgetExpired(fallbackErr *core.Response) waitClientAction {
	if sm.seenDaemon || fallbackErr == nil {
		resp := sm.timeoutResponse()
		return sm.finishDone(resp.Exit, nil, resp)
	}
	exit := fallbackErr.Exit
	if exit == 0 {
		exit = codes.ExitForCode(fallbackErr.Code)
	}
	return sm.finishDone(exit, nil, fallbackErr)
}

// Transition validates and applies one event to WaitClientSM and returns the
// next driver action.
func (sm *WaitClientSM) Transition(ev waitClientEvent, now time.Time) (waitClientAction, error) {
	if sm.state == waitClientDone {
		return waitClientAction{}, fmt.Errorf("WaitClientSM: cannot apply event %d from terminal state done", ev.kind)
	}

	if ev.kind == waitEventSignal {
		return sm.finishDone(130, nil, nil), nil
	}

	switch sm.state {
	case waitClientInit:
		if ev.kind != waitEventStart {
			return waitClientAction{}, fmt.Errorf("WaitClientSM: expected start event in init, got %d", ev.kind)
		}
		rem, hasBudget := sm.remaining(now)
		if hasBudget && rem <= 0 {
			return sm.finishBudgetExpired(nil), nil
		}
		sm.state = waitClientExchanging
		sm.attempts++
		return waitClientAction{kind: waitActionExchange, timeout: rem, hasBudget: hasBudget}, nil

	case waitClientExchanging:
		switch ev.kind {
		case waitEventGotEvents:
			sm.seenDaemon = true
			return sm.finishDone(0, ev.result, nil), nil

		case waitEventTimedOut:
			sm.seenDaemon = true
			resp := ev.resp
			if resp == nil {
				resp = sm.timeoutResponse()
			}
			exit := resp.Exit
			if exit == 0 {
				exit = codes.ExitForCode(domain.CodeMsgWaitTimeout)
			}
			return sm.finishDone(exit, nil, resp), nil

		case waitEventDaemonEOF:
			sm.seenDaemon = true
			if ev.result != nil && (len(ev.result.Inbox) > 0 || len(ev.result.Receipts) > 0 || ev.result.Gap) {
				return sm.finishDone(0, ev.result, nil), nil
			}
			rem, hasBudget := sm.remaining(now)
			if hasBudget && rem <= 0 {
				return sm.finishBudgetExpired(nil), nil
			}
			sleepDur := sm.backoff
			if hasBudget && sleepDur > rem {
				sleepDur = rem
			}
			sm.state = waitClientBackoff
			sm.advanceBackoff()
			return waitClientAction{kind: waitActionSleep, sleep: sleepDur}, nil

		case waitEventTransient:
			if ev.resp != nil {
				sm.lastError = ev.resp
			}
			rem, hasBudget := sm.remaining(now)
			if hasBudget && rem <= 0 {
				return sm.finishBudgetExpired(sm.lastError), nil
			}
			sleepDur := sm.backoff
			if hasBudget && sleepDur > rem {
				sleepDur = rem
			}
			sm.state = waitClientBackoff
			sm.advanceBackoff()
			return waitClientAction{kind: waitActionSleep, sleep: sleepDur}, nil

		case waitEventFatal:
			resp := ev.resp
			if resp == nil {
				resp = &core.Response{
					OK:    false,
					Code:  "E_INTERNAL",
					Error: "E_INTERNAL: wait failed",
					Exit:  codes.ExitForCode("E_INTERNAL"),
				}
			}
			exit := resp.Exit
			if exit == 0 {
				exit = codes.ExitForCode(resp.Code)
			}
			return sm.finishDone(exit, nil, resp), nil

		default:
			return waitClientAction{}, fmt.Errorf("WaitClientSM: invalid event %d in state exchanging", ev.kind)
		}

	case waitClientBackoff:
		if ev.kind != waitEventBackoffElapsed {
			return waitClientAction{}, fmt.Errorf("WaitClientSM: expected backoff-elapsed in state backoff, got %d", ev.kind)
		}
		rem, hasBudget := sm.remaining(now)
		if hasBudget && rem <= 0 {
			return sm.finishBudgetExpired(sm.lastError), nil
		}
		sm.state = waitClientExchanging
		sm.attempts++
		return waitClientAction{kind: waitActionExchange, timeout: rem, hasBudget: hasBudget}, nil
	}

	return waitClientAction{}, fmt.Errorf("WaitClientSM: unknown state %d", sm.state)
}

func (sm *WaitClientSM) advanceBackoff() {
	next := sm.backoff * 2
	if next > sm.maxBackoff {
		next = sm.maxBackoff
	}
	sm.backoff = next
}

func isMsgWaitTransientCode(code string) bool {
	switch code {
	case daemon.CodeUnavailable, daemon.CodeTimeout, "U_DAEMON_OUTCOME_UNKNOWN", "E_DB_BUSY":
		return true
	default:
		return false
	}
}

type msgWaitExchangeFunc func(ctx context.Context, socket string, frame daemon.RequestFrame) (daemon.ResponseFrame, error)

type msgWaitDeps struct {
	exchange     msgWaitExchangeFunc
	ensureDaemon func(ctx context.Context) error
	sleep        func(ctx context.Context, d time.Duration) bool
	now          func() time.Time
	minBackoff   time.Duration
	maxBackoff   time.Duration
}

func defaultMsgWaitSleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func decodeMsgWaitWireResult(resp core.Response) (msgWaitWireResult, error) {
	if direct, ok := resp.Data.(msgWaitWireResult); ok {
		return normaliseMsgWaitResult(direct), nil
	}
	if ptr, ok := resp.Data.(*msgWaitWireResult); ok && ptr != nil {
		return normaliseMsgWaitResult(*ptr), nil
	}
	if direct, ok := resp.Data.(domain.PollResult); ok {
		return normaliseMsgWaitResult(msgWaitWireResult{PollResult: direct}), nil
	}
	var raw []byte
	if len(resp.RawData) > 0 {
		raw = resp.RawData
	} else if resp.Data != nil {
		var err error
		raw, err = json.Marshal(resp.Data)
		if err != nil {
			return msgWaitWireResult{}, err
		}
	}
	if len(raw) == 0 {
		return msgWaitWireResult{}, errors.New("empty msg-wait payload")
	}
	var parsed msgWaitWireResult
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return msgWaitWireResult{}, err
	}
	return normaliseMsgWaitResult(parsed), nil
}

func normaliseMsgWaitResult(res msgWaitWireResult) msgWaitWireResult {
	if res.Inbox == nil {
		res.Inbox = []domain.Message{}
	}
	if res.Receipts == nil {
		res.Receipts = []domain.Receipt{}
	}
	return res
}

func runMsgWaitLoop(
	ctx context.Context,
	pollIn domain.PollInput,
	totalTimeout time.Duration,
	renderJSON bool,
	stdout, stderr io.Writer,
	injected Dispatcher,
	deps msgWaitDeps,
) int {
	nowFn := deps.now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := deps.sleep
	if sleepFn == nil {
		sleepFn = defaultMsgWaitSleep
	}
	minB := deps.minBackoff
	if minB <= 0 {
		minB = msgWaitBackoffMin
	}
	maxB := deps.maxBackoff
	if maxB <= 0 {
		maxB = msgWaitBackoffMax
	}

	var socketPath string
	exchangeFn := deps.exchange
	ensureFn := deps.ensureDaemon
	if injected == nil && exchangeFn == nil {
		paths, err := daemon.PathsFromEnv()
		if err != nil {
			return render(transportErrorResponse(err), renderJSON, stdout, stderr)
		}
		socketPath = paths.SocketPath
		exchangeFn = exchangeMsgWait
		if ensureFn == nil {
			ensureFn = func(ctx context.Context) error {
				disp, err := newDaemonDispatcher(nil, io.Discard, io.Discard, true)
				if err != nil {
					return err
				}
				probeReq, err := core.BuildMsgLsRequest(domain.ListMessagesInput{Limit: 1})
				if err != nil {
					return err
				}
				_, err = disp.exchangeOrStart(ctx, daemon.RequestFrame{
					Proto:   daemon.ProtocolVersion,
					Scope:   daemon.WorktreeScope{},
					Request: probeReq,
				})
				return err
			}
		}
	}

	sm := newWaitClientSM(nowFn(), totalTimeout, minB, maxB)
	action, err := sm.Transition(waitClientEvent{kind: waitEventStart}, nowFn())
	if err != nil {
		return render(core.Response{Code: "E_INTERNAL", Error: "E_INTERNAL: " + err.Error(), Exit: codes.ExitForCode("E_INTERNAL")}, renderJSON, stdout, stderr)
	}

	for {
		switch action.kind {
		case waitActionDone:
			if action.exitCode == 130 {
				return 130
			}
			if action.result != nil {
				resp := core.MarkPeerText(core.VerbMsgWait, core.Response{OK: true, Code: "OK", Data: action.result.PollResult})
				if renderJSON {
					return render(resp, true, stdout, stderr)
				}
				printNotice(resp, stdout)
				renderMsgPollHuman(action.result.PollResult, stdout)
				return 0
			}
			if action.errResp != nil {
				return render(*action.errResp, renderJSON, stdout, stderr)
			}
			return action.exitCode

		case waitActionSleep:
			if !sleepFn(ctx, action.sleep) {
				action, _ = sm.Transition(waitClientEvent{kind: waitEventSignal}, nowFn())
				continue
			}
			action, err = sm.Transition(waitClientEvent{kind: waitEventBackoffElapsed}, nowFn())
			if err != nil {
				return render(core.Response{Code: "E_INTERNAL", Error: "E_INTERNAL: " + err.Error(), Exit: codes.ExitForCode("E_INTERNAL")}, renderJSON, stdout, stderr)
			}

		case waitActionExchange:
			if ctx.Err() != nil {
				action, _ = sm.Transition(waitClientEvent{kind: waitEventSignal}, nowFn())
				continue
			}
			var timeoutMS int64
			if action.hasBudget {
				timeoutMS = action.timeout.Milliseconds()
				if timeoutMS <= 0 {
					timeoutMS = 1
				}
			}
			req, reqErr := core.BuildMsgWaitRequest(pollIn, timeoutMS)
			if reqErr != nil {
				resp := boardErrorResponse(reqErr)
				action, _ = sm.Transition(waitClientEvent{kind: waitEventFatal, resp: &resp}, nowFn())
				continue
			}

			var coreResp core.Response
			attemptStart := nowFn()
			if exchangeFn != nil {
				exCtx := ctx
				var cancel context.CancelFunc
				if action.hasBudget {
					// Small grace past timeout_ms so the daemon's own structured
					// U_MSG_WAIT_TIMEOUT frame arrives before client cancels the socket.
					exCtx, cancel = context.WithTimeout(ctx, action.timeout+2*time.Second)
				}
				frame, exErr := exchangeFn(exCtx, socketPath, daemon.RequestFrame{
					Proto:   daemon.ProtocolVersion,
					Scope:   daemon.WorktreeScope{},
					Request: req,
				})
				if cancel != nil {
					cancel()
				}
				if ctx.Err() != nil {
					action, _ = sm.Transition(waitClientEvent{kind: waitEventSignal}, nowFn())
					continue
				}
				if exErr != nil {
					if daemon.IsRequestOutcomeUnknown(exErr) && (pollIn.AutoCommit || pollIn.CommitSeq != nil) {
						unknownResp := core.Response{
							Code:  "U_DAEMON_OUTCOME_UNKNOWN",
							Error: "U_DAEMON_OUTCOME_UNKNOWN: daemon disconnected during mutating wait; outcome unknown",
							Exit:  codes.ExitForCode("U_DAEMON_OUTCOME_UNKNOWN"),
						}
						action, _ = sm.Transition(waitClientEvent{kind: waitEventFatal, resp: &unknownResp}, nowFn())
						continue
					}
					if ensureFn != nil && (daemon.IsRequestNotSent(exErr) || store.ErrorCode(exErr) == daemon.CodeUnavailable) {
						func() {
							if action.hasBudget {
								rem := action.timeout - nowFn().Sub(attemptStart)
								if rem <= 0 {
									return
								}
								ensureCtx, ensureCancel := context.WithTimeout(ctx, rem)
								defer ensureCancel()
								_ = ensureFn(ensureCtx)
								return
							}
							_ = ensureFn(ctx)
						}()
					}
					if ctx.Err() != nil {
						action, _ = sm.Transition(waitClientEvent{kind: waitEventSignal}, nowFn())
						continue
					}
					tResp := transportErrorResponse(exErr)
					if isMsgWaitTransientCode(tResp.Code) {
						action, _ = sm.Transition(waitClientEvent{kind: waitEventTransient, resp: &tResp}, nowFn())
					} else {
						action, _ = sm.Transition(waitClientEvent{kind: waitEventFatal, resp: &tResp}, nowFn())
					}
					continue
				}
				coreResp = frame.CoreResponse()
			} else {
				coreResp = injected.Dispatch(ctx, daemon.WorktreeScope{}, req)
				if ctx.Err() != nil {
					action, _ = sm.Transition(waitClientEvent{kind: waitEventSignal}, nowFn())
					continue
				}
			}

			if !coreResp.OK {
				switch {
				case coreResp.Code == domain.CodeMsgWaitTimeout:
					action, _ = sm.Transition(waitClientEvent{kind: waitEventTimedOut, resp: &coreResp}, nowFn())
				case isMsgWaitTransientCode(coreResp.Code):
					if pollIn.AutoCommit || pollIn.CommitSeq != nil {
						action, _ = sm.Transition(waitClientEvent{kind: waitEventFatal, resp: &coreResp}, nowFn())
					} else {
						action, _ = sm.Transition(waitClientEvent{kind: waitEventTransient, resp: &coreResp}, nowFn())
					}
				default:
					action, _ = sm.Transition(waitClientEvent{kind: waitEventFatal, resp: &coreResp}, nowFn())
				}
				continue
			}

			// Daemon acknowledged this exchange (OK or terminal-drain EOF), so any
			// inline --commit has already been applied; never replay it on reconnect.
			pollIn.CommitSeq = nil

			wireRes, decErr := decodeMsgWaitWireResult(coreResp)
			if decErr != nil {
				protoResp := core.Response{
					Code:  daemon.CodeProtocol,
					Error: daemon.CodeProtocol + ": " + decErr.Error(),
					Exit:  codes.ExitForCode(daemon.CodeProtocol),
				}
				action, _ = sm.Transition(waitClientEvent{kind: waitEventFatal, resp: &protoResp}, nowFn())
				continue
			}

			if wireRes.EOF {
				action, _ = sm.Transition(waitClientEvent{kind: waitEventDaemonEOF, result: &wireRes}, nowFn())
				continue
			}
			if len(wireRes.Inbox) == 0 && len(wireRes.Receipts) == 0 && !wireRes.Gap {
				// Defensive: daemon returned empty OK without EOF; treat as timeout if budget expired, else reconnect.
				action, _ = sm.Transition(waitClientEvent{kind: waitEventDaemonEOF, result: &wireRes}, nowFn())
				continue
			}
			action, _ = sm.Transition(waitClientEvent{kind: waitEventGotEvents, result: &wireRes}, nowFn())
		}
	}
}
