package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"aira/internal/core"
	"aira/internal/domain"
)

const msgWaitShutdownDrainTimeout = 250 * time.Millisecond

// WaitExchangeState is the encapsulated lifecycle state owned by WaitExchangeSM.
type WaitExchangeState string

const (
	WaitStateAdmitting     WaitExchangeState = "admitting"
	WaitStateInitialScan   WaitExchangeState = "initial_scan"
	WaitStateWaiting       WaitExchangeState = "waiting"
	WaitStateScanLoop      WaitExchangeState = "scan_loop"
	WaitStateTerminalDrain WaitExchangeState = "terminal_drain"
	WaitStateReplying      WaitExchangeState = "replying"
	WaitStateClosed        WaitExchangeState = "closed"
)

// WaitTimeoutMode selects how WaitExchangeSM responds when the wait deadline
// elapses with no matching board events.
type WaitTimeoutMode uint8

const (
	// WaitTimeoutError returns U_MSG_WAIT_TIMEOUT (exit 3) on timeout (msg-wait).
	WaitTimeoutError WaitTimeoutMode = iota
	// WaitTimeoutEmptyOK returns OK with an empty PollResult on timeout
	// (msg-poll with bounded short wait_ms).
	WaitTimeoutEmptyOK
)

// MsgWaitResponse is the wire payload for msg-wait (and waiting msg-poll).
// Embedding domain.PollResult keeps all PollResult keys at the top level while
// adding `eof: true` only on daemon shutdown terminal drain.
type MsgWaitResponse struct {
	domain.PollResult
	EOF bool `json:"eof,omitempty"`
}

// WaitExchangeSM is the ephemeral in-memory state machine governing one daemon
// long-poll RPC (`msg-wait` or waiting `msg-poll`). Its fields are unexported
// and mutated exclusively through validated Transition* methods.
type WaitExchangeSM struct {
	state       WaitExchangeState
	timeoutMode WaitTimeoutMode
	slotHeld    bool
	lastResult  domain.PollResult
	response    core.Response
	hasResponse bool
	eof         bool
	scans       int
}

// NewWaitExchangeSM constructs a WaitExchangeSM in WaitStateAdmitting.
func NewWaitExchangeSM(mode WaitTimeoutMode) *WaitExchangeSM {
	return &WaitExchangeSM{
		state:       WaitStateAdmitting,
		timeoutMode: mode,
		lastResult:  normalizePollResult(domain.PollResult{}),
	}
}

// Read-only state accessors.
func (sm *WaitExchangeSM) State() WaitExchangeState {
	if sm == nil {
		return WaitStateClosed
	}
	return sm.state
}

func (sm *WaitExchangeSM) SlotHeld() bool { return sm != nil && sm.slotHeld }
func (sm *WaitExchangeSM) EOF() bool      { return sm != nil && sm.eof }
func (sm *WaitExchangeSM) Scans() int     { return sm.scans }

// Response returns the terminal response once WaitExchangeSM has reached
// WaitStateReplying (or WaitStateClosed after PeerEOF/Replying).
func (sm *WaitExchangeSM) Response() (core.Response, bool) {
	if sm == nil || !sm.hasResponse {
		return core.Response{}, false
	}
	return sm.response, true
}

func waitLegalNext(state WaitExchangeState) []string {
	switch state {
	case WaitStateAdmitting:
		return []string{string(WaitStateInitialScan), string(WaitStateReplying), string(WaitStateClosed)}
	case WaitStateInitialScan:
		return []string{string(WaitStateWaiting), string(WaitStateTerminalDrain), string(WaitStateReplying), string(WaitStateClosed)}
	case WaitStateWaiting:
		return []string{string(WaitStateScanLoop), string(WaitStateTerminalDrain), string(WaitStateReplying), string(WaitStateClosed)}
	case WaitStateScanLoop:
		return []string{string(WaitStateWaiting), string(WaitStateTerminalDrain), string(WaitStateReplying), string(WaitStateClosed)}
	case WaitStateTerminalDrain:
		return []string{string(WaitStateReplying), string(WaitStateClosed)}
	case WaitStateReplying:
		return []string{string(WaitStateClosed)}
	default:
		return nil
	}
}

func waitTransitionError(from WaitExchangeState, event string) error {
	legal := waitLegalNext(from)
	nextText := "none (terminal)"
	if len(legal) > 0 {
		nextText = strings.Join(legal, ", ")
	}
	return &domain.BoardError{
		Code:      domain.CodeMsgTransitionInvalid,
		Message:   fmt.Sprintf("wait_exchange transition %q is invalid from state %q; legal next states: %s", event, from, nextText),
		LegalNext: legal,
	}
}

// TransitionAdmit records concurrency-slot admission.
//   - slotAcquired == true  -> Admitting -> InitialScan (slotHeld = true)
//   - slotAcquired == false -> Admitting -> Replying (E_DAEMON_BUSY, exit 4)
func (sm *WaitExchangeSM) TransitionAdmit(slotAcquired bool) error {
	if sm == nil {
		return &domain.BoardError{Code: domain.CodeMsgInvalid, Message: "wait exchange state machine is nil"}
	}
	if sm.state != WaitStateAdmitting {
		return waitTransitionError(sm.state, fmt.Sprintf("admit(%t)", slotAcquired))
	}
	if !slotAcquired {
		sm.slotHeld = false
		sm.state = WaitStateReplying
		sm.response = boardErrorResponse(CodeBusy, CodeBusy+": too many concurrent board wait requests")
		sm.hasResponse = true
		return nil
	}
	sm.slotHeld = true
	sm.state = WaitStateInitialScan
	return nil
}

// TransitionScanResult records the outcome of InitialScan or ScanLoop.
// Returns (true, nil) when the SM transitions to Replying (data ready or scan
// error) and (false, nil) when the SM transitions to Waiting for the next wake.
func (sm *WaitExchangeSM) TransitionScanResult(res domain.PollResult, scanErr error) (bool, error) {
	if sm == nil {
		return false, &domain.BoardError{Code: domain.CodeMsgInvalid, Message: "wait exchange state machine is nil"}
	}
	if sm.state != WaitStateInitialScan && sm.state != WaitStateScanLoop {
		return false, waitTransitionError(sm.state, "scan_result")
	}
	sm.scans++
	if scanErr != nil {
		sm.state = WaitStateReplying
		sm.response = boardStoreErrorResponse(scanErr)
		sm.hasResponse = true
		return true, nil
	}
	res = normalizePollResult(res)
	sm.lastResult = res
	if hasWaitPayload(res) {
		sm.state = WaitStateReplying
		sm.response = core.Response{
			OK:   true,
			Code: "OK",
			Data: MsgWaitResponse{PollResult: res},
		}
		sm.hasResponse = true
		return true, nil
	}
	sm.state = WaitStateWaiting
	return false, nil
}

// TransitionBoardNotified moves Waiting -> ScanLoop when boardNotifier fires.
func (sm *WaitExchangeSM) TransitionBoardNotified() error {
	if sm == nil {
		return &domain.BoardError{Code: domain.CodeMsgInvalid, Message: "wait exchange state machine is nil"}
	}
	if sm.state != WaitStateWaiting {
		return waitTransitionError(sm.state, "board_notified")
	}
	sm.state = WaitStateScanLoop
	return nil
}

// TransitionTimeout moves Waiting -> Replying when the wait deadline elapses.
func (sm *WaitExchangeSM) TransitionTimeout() error {
	if sm == nil {
		return &domain.BoardError{Code: domain.CodeMsgInvalid, Message: "wait exchange state machine is nil"}
	}
	if sm.state != WaitStateWaiting {
		return waitTransitionError(sm.state, "timeout")
	}
	sm.state = WaitStateReplying
	sm.hasResponse = true
	if sm.timeoutMode == WaitTimeoutEmptyOK {
		sm.response = core.Response{
			OK:   true,
			Code: "OK",
			Data: normalizePollResult(sm.lastResult),
		}
		return nil
	}
	sm.response = boardErrorResponse(domain.CodeMsgWaitTimeout, domain.CodeMsgWaitTimeout+": timed out waiting for board events")
	return nil
}

// TransitionScanTimeout moves InitialScan or ScanLoop -> Replying when a
// deadline-bounded PollBoard scan expires before returning. On WaitTimeoutEmptyOK
// it preserves sm.lastResult when at least one scan completed (scans > 0), and
// returns E_DAEMON_TIMEOUT if the initial scan itself timed out (never
// fabricating a synthetic cursor: 0 OK).
func (sm *WaitExchangeSM) TransitionScanTimeout() error {
	if sm == nil {
		return &domain.BoardError{Code: domain.CodeMsgInvalid, Message: "wait exchange state machine is nil"}
	}
	if sm.state != WaitStateInitialScan && sm.state != WaitStateScanLoop {
		return waitTransitionError(sm.state, "scan_timeout")
	}
	sm.state = WaitStateReplying
	sm.hasResponse = true
	if sm.timeoutMode == WaitTimeoutEmptyOK {
		if sm.scans > 0 {
			sm.response = core.Response{
				OK:   true,
				Code: "OK",
				Data: normalizePollResult(sm.lastResult),
			}
			return nil
		}
		sm.response = boardErrorResponse(CodeTimeout, CodeTimeout+": initial board scan timed out")
		return nil
	}
	sm.response = boardErrorResponse(domain.CodeMsgWaitTimeout, domain.CodeMsgWaitTimeout+": timed out waiting for board events")
	return nil
}

// TransitionDaemonStopping moves an active scan/wait state into TerminalDrain.
func (sm *WaitExchangeSM) TransitionDaemonStopping() error {
	if sm == nil {
		return &domain.BoardError{Code: domain.CodeMsgInvalid, Message: "wait exchange state machine is nil"}
	}
	switch sm.state {
	case WaitStateInitialScan, WaitStateWaiting, WaitStateScanLoop:
		sm.state = WaitStateTerminalDrain
		return nil
	default:
		return waitTransitionError(sm.state, "daemon_stopping")
	}
}

// TransitionTerminalDrainResult moves TerminalDrain -> Replying. A successful
// drain replies OK with eof:true; a failed drain replies with the error and
// never claims eof:true.
func (sm *WaitExchangeSM) TransitionTerminalDrainResult(res domain.PollResult, drainErr error) error {
	if sm == nil {
		return &domain.BoardError{Code: domain.CodeMsgInvalid, Message: "wait exchange state machine is nil"}
	}
	if sm.state != WaitStateTerminalDrain {
		return waitTransitionError(sm.state, "terminal_drain_result")
	}
	sm.state = WaitStateReplying
	sm.hasResponse = true
	if drainErr != nil {
		sm.eof = false
		sm.response = boardStoreErrorResponse(drainErr)
		return nil
	}
	res = normalizePollResult(res)
	sm.lastResult = res
	sm.eof = true
	sm.response = core.Response{
		OK:   true,
		Code: "OK",
		Data: MsgWaitResponse{PollResult: res, EOF: true},
	}
	return nil
}

// TransitionPeerEOF moves any active non-terminal state directly to Closed,
// marking the concurrency slot released.
func (sm *WaitExchangeSM) TransitionPeerEOF() error {
	if sm == nil {
		return &domain.BoardError{Code: domain.CodeMsgInvalid, Message: "wait exchange state machine is nil"}
	}
	switch sm.state {
	case WaitStateAdmitting, WaitStateInitialScan, WaitStateWaiting, WaitStateScanLoop, WaitStateTerminalDrain:
		sm.state = WaitStateClosed
		sm.slotHeld = false
		sm.hasResponse = true
		sm.response = boardErrorResponse(CodeUnavailable, CodeUnavailable+": peer disconnected during board wait")
		return nil
	default:
		return waitTransitionError(sm.state, "peer_eof")
	}
}

// TransitionClose finishes Replying -> Closed (idempotent when already Closed).
func (sm *WaitExchangeSM) TransitionClose() error {
	if sm == nil {
		return &domain.BoardError{Code: domain.CodeMsgInvalid, Message: "wait exchange state machine is nil"}
	}
	switch sm.state {
	case WaitStateReplying:
		sm.state = WaitStateClosed
		sm.slotHeld = false
		return nil
	case WaitStateClosed:
		return nil
	default:
		return waitTransitionError(sm.state, "close")
	}
}

func hasWaitPayload(res domain.PollResult) bool {
	return len(res.Inbox) > 0 || len(res.Receipts) > 0 || res.Gap
}

func normalizePollResult(res domain.PollResult) domain.PollResult {
	if res.Inbox == nil {
		res.Inbox = []domain.Message{}
	}
	if res.Receipts == nil {
		res.Receipts = []domain.Receipt{}
	}
	return res
}

func isChannelClosed(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

type waitWakeKind uint8

const (
	waitWakeNotified waitWakeKind = iota
	waitWakeTimeout
	waitWakeStopping
	waitWakePeerEOF
)

// runBoardWait executes one blocking board wait driven strictly through
// WaitExchangeSM. It enforces the lost-wakeup invariant by ALWAYS capturing
// s.boardNotifier.Current() BEFORE calling bs.PollBoard.
func (s *Server) runBoardWait(
	connCtx context.Context,
	bs domain.BoardStore,
	input domain.PollInput,
	timeout time.Duration,
	mode WaitTimeoutMode,
) core.Response {
	sm := NewWaitExchangeSM(mode)
	slots := s.resolvedMsgWaitSlots()

	slotAcquired := false
	select {
	case slots <- struct{}{}:
		slotAcquired = true
	default:
	}
	if err := sm.TransitionAdmit(slotAcquired); err != nil {
		if slotAcquired {
			<-slots
		}
		return boardStoreErrorResponse(err)
	}
	if !slotAcquired {
		resp, _ := sm.Response()
		_ = sm.TransitionClose()
		return resp
	}

	defer func() {
		<-slots
		if sm.State() == WaitStateReplying {
			_ = sm.TransitionClose()
		} else if sm.State() != WaitStateClosed {
			_ = sm.TransitionPeerEOF()
		}
	}()

	if connCtx.Err() != nil {
		_ = sm.TransitionPeerEOF()
		resp, _ := sm.Response()
		return resp
	}
	if isChannelClosed(s.stopping) {
		return s.finishBoardTerminalDrain(connCtx, bs, sm, input)
	}

	hasDeadline := timeout > 0
	var deadline time.Time
	if hasDeadline {
		deadline = time.Now().Add(timeout)
	}

	pollWithDeadline := func(scanIn domain.PollInput) (domain.PollResult, error, bool) {
		if !hasDeadline {
			res, err := bs.PollBoard(connCtx, scanIn)
			return res, err, false
		}
		scanCtx, cancel := context.WithDeadline(connCtx, deadline)
		defer cancel()
		res, err := bs.PollBoard(scanCtx, scanIn)
		if err != nil && connCtx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return domain.PollResult{}, nil, true
		}
		return res, err, false
	}

	scanInput := input
	// LOST-WAKEUP INVARIANT: capture the broadcast channel BEFORE scanning.
	notifyCh := s.boardNotifier.Current()
	res, err, timedOut := pollWithDeadline(scanInput)
	if timedOut {
		if tErr := sm.TransitionScanTimeout(); tErr != nil {
			return boardStoreErrorResponse(tErr)
		}
		resp, _ := sm.Response()
		return resp
	}
	if err != nil && connCtx.Err() != nil {
		_ = sm.TransitionPeerEOF()
		resp, _ := sm.Response()
		return resp
	}
	ready, transErr := sm.TransitionScanResult(res, err)
	if transErr != nil {
		return boardStoreErrorResponse(transErr)
	}
	if ready {
		resp, _ := sm.Response()
		return resp
	}
	// InitialScan already applied any explicit CommitSeq; clear it so re-scans
	// never regress a cursor advanced during InitialScan.
	scanInput.CommitSeq = nil

	for {
		if connCtx.Err() != nil {
			_ = sm.TransitionPeerEOF()
			resp, _ := sm.Response()
			return resp
		}
		if isChannelClosed(s.stopping) {
			return s.finishBoardTerminalDrain(connCtx, bs, sm, scanInput)
		}

		var timer *time.Timer
		var timerCh <-chan time.Time
		if hasDeadline {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				if err := sm.TransitionTimeout(); err != nil {
					return boardStoreErrorResponse(err)
				}
				resp, _ := sm.Response()
				return resp
			}
			timer = time.NewTimer(remaining)
			timerCh = timer.C
		}

		var wake waitWakeKind
		select {
		case <-notifyCh:
			wake = waitWakeNotified
		case <-timerCh:
			wake = waitWakeTimeout
		case <-s.stopping:
			wake = waitWakeStopping
		case <-connCtx.Done():
			wake = waitWakePeerEOF
		}
		stopTimer(timer)

		// On coincident wakes, prioritize peer disconnect and daemon stopping.
		if wake == waitWakePeerEOF || connCtx.Err() != nil {
			_ = sm.TransitionPeerEOF()
			resp, _ := sm.Response()
			return resp
		}
		if wake == waitWakeStopping || isChannelClosed(s.stopping) {
			return s.finishBoardTerminalDrain(connCtx, bs, sm, scanInput)
		}
		if wake == waitWakeTimeout {
			if err := sm.TransitionTimeout(); err != nil {
				return boardStoreErrorResponse(err)
			}
			resp, _ := sm.Response()
			return resp
		}

		if err := sm.TransitionBoardNotified(); err != nil {
			return boardStoreErrorResponse(err)
		}
		// LOST-WAKEUP INVARIANT: always capture Current() BEFORE re-scanning.
		notifyCh = s.boardNotifier.Current()
		res, err, timedOut = pollWithDeadline(scanInput)
		if timedOut {
			if tErr := sm.TransitionScanTimeout(); tErr != nil {
				return boardStoreErrorResponse(tErr)
			}
			resp, _ := sm.Response()
			return resp
		}
		if err != nil && connCtx.Err() != nil {
			_ = sm.TransitionPeerEOF()
			resp, _ := sm.Response()
			return resp
		}
		ready, transErr = sm.TransitionScanResult(res, err)
		if transErr != nil {
			return boardStoreErrorResponse(transErr)
		}
		if ready {
			resp, _ := sm.Response()
			return resp
		}
	}
}

func (s *Server) finishBoardTerminalDrain(
	connCtx context.Context,
	bs domain.BoardStore,
	sm *WaitExchangeSM,
	input domain.PollInput,
) core.Response {
	if err := sm.TransitionDaemonStopping(); err != nil {
		return boardStoreErrorResponse(err)
	}
	drainCtx, cancel := context.WithTimeout(connCtx, msgWaitShutdownDrainTimeout)
	defer cancel()
	res, err := bs.PollBoard(drainCtx, input)
	if err != nil && connCtx.Err() != nil {
		_ = sm.TransitionPeerEOF()
		resp, _ := sm.Response()
		return resp
	}
	if transErr := sm.TransitionTerminalDrainResult(res, err); transErr != nil {
		return boardStoreErrorResponse(transErr)
	}
	resp, _ := sm.Response()
	return resp
}
