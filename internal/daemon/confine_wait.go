package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/runner"
	"aira/internal/store"
)

const (
	defaultScopeWaitSettleGrace = 250 * time.Millisecond
	maxRecentScopeRuns          = 512
)

type scopeWaitEvent struct {
	scopeID   string
	report    *runner.ConfineRunReport
	released  bool
	cancelled bool
}

func (s *Server) resolvedScopeWaitSettleGrace() time.Duration {
	if s.scopeWaitSettleGrace > 0 {
		return s.scopeWaitSettleGrace
	}
	return defaultScopeWaitSettleGrace
}

func (s *Server) subscribeScopeWait(scopeID string) (<-chan scopeWaitEvent, func()) {
	ch := make(chan scopeWaitEvent, 8)
	s.scopeWaitMu.Lock()
	if s.scopeWaiters == nil {
		s.scopeWaiters = make(map[string]map[chan scopeWaitEvent]struct{})
	}
	if s.scopeWaiters[scopeID] == nil {
		s.scopeWaiters[scopeID] = make(map[chan scopeWaitEvent]struct{})
	}
	s.scopeWaiters[scopeID][ch] = struct{}{}
	s.scopeWaitMu.Unlock()

	unsubscribe := func() {
		s.scopeWaitMu.Lock()
		if subs := s.scopeWaiters[scopeID]; subs != nil {
			delete(subs, ch)
			if len(subs) == 0 {
				delete(s.scopeWaiters, scopeID)
			}
		}
		s.scopeWaitMu.Unlock()
	}
	return ch, unsubscribe
}

func (s *Server) broadcastScopeWaitEvent(ev scopeWaitEvent) {
	if ev.scopeID == "" {
		return
	}
	s.scopeWaitMu.Lock()
	var targets []chan scopeWaitEvent
	if subs := s.scopeWaiters[ev.scopeID]; len(subs) > 0 {
		targets = make([]chan scopeWaitEvent, 0, len(subs))
		for ch := range subs {
			targets = append(targets, ch)
		}
	}
	s.scopeWaitMu.Unlock()
	for _, ch := range targets {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (s *Server) notifyScopeRunCompleted(report runner.ConfineRunReport) {
	if report.ScopeID == "" {
		return
	}
	copyReport := report
	s.scopeWaitMu.Lock()
	if s.recentScopeRuns == nil {
		s.recentScopeRuns = make(map[string]runner.ConfineRunReport)
	}
	if _, exists := s.recentScopeRuns[report.ScopeID]; !exists {
		s.recentScopeOrder = append(s.recentScopeOrder, report.ScopeID)
	}
	s.recentScopeRuns[report.ScopeID] = copyReport
	for len(s.recentScopeOrder) > maxRecentScopeRuns {
		evict := s.recentScopeOrder[0]
		s.recentScopeOrder = s.recentScopeOrder[1:]
		delete(s.recentScopeRuns, evict)
	}
	s.scopeWaitMu.Unlock()

	s.broadcastScopeWaitEvent(scopeWaitEvent{
		scopeID: report.ScopeID,
		report:  &copyReport,
	})
}

func (s *Server) notifyScopeLeaseReleased(scopeID string) {
	if scopeID == "" {
		return
	}
	s.broadcastScopeWaitEvent(scopeWaitEvent{
		scopeID:  scopeID,
		released: true,
	})
}

func (s *Server) notifyScopeCancelled(scopeID string) {
	if scopeID == "" {
		return
	}
	s.broadcastScopeWaitEvent(scopeWaitEvent{
		scopeID:   scopeID,
		cancelled: true,
	})
}

func (s *Server) recentScopeRun(scopeID string) (runner.ConfineRunReport, bool) {
	s.scopeWaitMu.Lock()
	defer s.scopeWaitMu.Unlock()
	if s.recentScopeRuns == nil {
		return runner.ConfineRunReport{}, false
	}
	rep, ok := s.recentScopeRuns[scopeID]
	return rep, ok
}

func (s *Server) isScopeActiveInQueue(scopeID string) bool {
	if scopeID == "" {
		return false
	}
	s.admitRegistryMu.Lock()
	queue := s.admitQueue
	if queue == nil {
		s.admitRegistryMu.Unlock()
		return false
	}
	queue.mu.Lock()
	active := false
	for _, w := range queue.waiters {
		if w != nil && w.scopeID == scopeID && (w.state == admitQueued || w.state == admitGranted) {
			active = true
			break
		}
	}
	queue.mu.Unlock()
	s.admitRegistryMu.Unlock()
	return active
}

func (s *Server) isScopeCancelled(scopeID string) bool {
	s.admitRegistryMu.Lock()
	defer s.admitRegistryMu.Unlock()
	return s.scopeCancelledLocked(scopeID, s.admitNowTime())
}

// resolveActiveScopesForWait finds live (queued or granted) waiters matching
// selector. Exact scope ID matches regardless of owner; name or supervisor PID
// matches only jobs owned by callerOwner.
func (s *Server) resolveActiveScopesForWait(selector, callerOwner string) ([]string, int) {
	s.admitRegistryMu.Lock()
	queue := s.admitQueue
	if queue == nil {
		s.admitRegistryMu.Unlock()
		return nil, 0
	}
	queue.mu.Lock()
	seen := map[string]struct{}{}
	var matches []string
	foreign := 0
	trimmedOwner := strings.TrimSpace(callerOwner)
	for _, w := range queue.waiters {
		if w == nil || w.scopeID == "" || (w.state != admitQueued && w.state != admitGranted) {
			continue
		}
		if !confineFrontSelects(w, selector) {
			continue
		}
		if w.scopeID != selector {
			_, _, owner, ok := w.scopeMeta()
			if ok && strings.TrimSpace(owner) != trimmedOwner {
				foreign++
				continue
			}
		}
		if _, dup := seen[w.scopeID]; !dup {
			seen[w.scopeID] = struct{}{}
			matches = append(matches, w.scopeID)
		}
	}
	queue.mu.Unlock()
	s.admitRegistryMu.Unlock()
	sort.Strings(matches)
	return matches, foreign
}

func (s *Server) resolveRecentRunsForWait(selector, callerOwner string) ([]runner.ConfineRunReport, int) {
	s.scopeWaitMu.Lock()
	defer s.scopeWaitMu.Unlock()
	if len(s.recentScopeRuns) == 0 {
		return nil, 0
	}
	trimmedOwner := strings.TrimSpace(callerOwner)
	var matches []runner.ConfineRunReport
	foreign := 0
	for _, rep := range s.recentScopeRuns {
		byScope := rep.ScopeID == selector
		matched := byScope
		if !matched {
			name, pid, _, _, ok := runner.ParseConfineScopeID(rep.ScopeID)
			if ok && (selector == name || (pid > 0 && selector == fmt.Sprintf("%d", pid))) {
				matched = true
			} else if rep.Label != "" && rep.Label == selector {
				matched = true
			}
		}
		if !matched {
			continue
		}
		if !byScope {
			repOwner := strings.TrimSpace(rep.Owner)
			if repOwner == "" {
				if _, _, _, parsedOwner, ok := runner.ParseConfineScopeID(rep.ScopeID); ok {
					repOwner = strings.TrimSpace(parsedOwner)
				}
			}
			if repOwner != trimmedOwner {
				foreign++
				continue
			}
		}
		matches = append(matches, rep)
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].EndedAtMS != matches[j].EndedAtMS {
			return matches[i].EndedAtMS > matches[j].EndedAtMS
		}
		return matches[i].ScopeID > matches[j].ScopeID
	})
	return matches, foreign
}

func (s *Server) readDetachStatus(scopeID string) (runner.ConfineDetachStatus, bool) {
	dir := strings.TrimSpace(s.Paths.ConfineDetachDir)
	if dir == "" || scopeID == "" {
		return runner.ConfineDetachStatus{}, false
	}
	status, err := runner.ConfineDetachStatusFor(dir, scopeID, "")
	if err != nil {
		return runner.ConfineDetachStatus{}, false
	}
	return status, true
}

func (s *Server) readTerminalDetachStatus(scopeID string) (runner.ConfineDetachStatus, bool) {
	status, ok := s.readDetachStatus(scopeID)
	if !ok {
		return runner.ConfineDetachStatus{}, false
	}
	if status.State == runner.ConfineDetachFinished || status.State == runner.ConfineDetachOutcomeUnknown {
		return status, true
	}
	return runner.ConfineDetachStatus{}, false
}

// confineWait handles the project-less "confine-wait" RPC: event-driven
// blocking wait on a confine job's completion, handling already-exited scopes
// cleanly and never polling with sleep loops.
func (s *Server) confineWait(ctx context.Context, args map[string]any) core.Response {
	selector := strings.TrimSpace(stringArg(args, "selector"))
	if selector == "" {
		return confineManagementError(errors.New("E_CONFINE_ARGUMENT_INVALID: confine-wait requires a selector (<name|scope-id>)"))
	}
	callerOwner := stringArg(args, "owner")
	if err := runner.ValidateConfineOwner(callerOwner); err != nil {
		return confineManagementError(fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: owner: %w", err))
	}
	var timeoutMS int64
	if raw, present := args["timeout_ms"]; present {
		val, ok := exactAdmitInt64(raw)
		if !ok || val < 0 {
			return confineManagementError(errors.New("E_CONFINE_ARGUMENT_INVALID: timeout_ms must be a non-negative integer"))
		}
		timeoutMS = val
	}

	activeMatches, activeForeign := s.resolveActiveScopesForWait(selector, callerOwner)
	if len(activeMatches) > 1 {
		return confineManagementError(fmt.Errorf("E_SELECTOR_AMBIGUOUS: selector %q matched %d active confine jobs: %s",
			selector, len(activeMatches), strings.Join(activeMatches, ", ")))
	}

	var detachStatus *runner.ConfineDetachStatus
	var detachErr error
	if dir := strings.TrimSpace(s.Paths.ConfineDetachDir); dir != "" {
		st, err := runner.ConfineDetachStatusFor(dir, selector, callerOwner)
		if err == nil {
			detachStatus = &st
		} else {
			detachErr = err
		}
	}

	// If detach store explicitly reported ambiguity and no exact active scope
	// disambiguates it, refuse ambiguously.
	if detachErr != nil && store.ErrorCode(detachErr) == "E_SELECTOR_AMBIGUOUS" {
		if len(activeMatches) == 0 {
			return confineManagementError(detachErr)
		}
	}

	// Determine the target scopeID.
	var targetScopeID string
	switch {
	case len(activeMatches) == 1:
		targetScopeID = activeMatches[0]
		if detachStatus != nil && detachStatus.Record.ScopeID != targetScopeID {
			// Active scope exists, and an older/different detached record shares the name;
			// waiting targets the live job unless selector was ambiguous across live jobs.
			detachStatus = nil
		}
	case detachStatus != nil:
		targetScopeID = detachStatus.Record.ScopeID
		// Already terminal on disk -> return immediately.
		if detachStatus.State == runner.ConfineDetachFinished || detachStatus.State == runner.ConfineDetachOutcomeUnknown {
			res := runner.BuildConfineWaitResultFromDetach(*detachStatus)
			return waitCoreResponse(res)
		}
	default:
		recentMatches, recentForeign := s.resolveRecentRunsForWait(selector, callerOwner)
		if len(recentMatches) == 1 {
			rep := recentMatches[0]
			var rec *runner.ConfineDetachRecord
			if st, ok := s.readDetachStatus(rep.ScopeID); ok {
				r := st.Record
				rec = &r
			}
			res := runner.BuildConfineWaitResultFromRun(rep, rec)
			return waitCoreResponse(res)
		}
		if len(recentMatches) > 1 {
			ids := make([]string, len(recentMatches))
			for i, r := range recentMatches {
				ids[i] = r.ScopeID
			}
			return confineManagementError(fmt.Errorf("E_SELECTOR_AMBIGUOUS: selector %q matched %d recent confine jobs: %s",
				selector, len(recentMatches), strings.Join(ids, ", ")))
		}
		if detachErr != nil && store.ErrorCode(detachErr) != runner.CodeConfineNotFound {
			return confineManagementError(detachErr)
		}
		if activeForeign > 0 || recentForeign > 0 {
			return confineManagementError(fmt.Errorf("%s: selector %q matched no confine job for owner %q (matched other owners; pass the scope id)",
				runner.CodeConfineNotFound, selector, callerOwner))
		}
		return confineManagementError(fmt.Errorf("%s: selector %q matched no active or recorded confine job",
			runner.CodeConfineNotFound, selector))
	}

	// Subscribe BEFORE re-checking terminal/active state so no exit event is missed.
	ch, unsubscribe := s.subscribeScopeWait(targetScopeID)
	defer unsubscribe()

	// Re-check after subscribing.
	if !s.isScopeActiveInQueue(targetScopeID) {
		if st, ok := s.readTerminalDetachStatus(targetScopeID); ok {
			return waitCoreResponse(runner.BuildConfineWaitResultFromDetach(st))
		}
		if rep, ok := s.recentScopeRun(targetScopeID); ok {
			return s.finalizeWaitWithReport(targetScopeID, rep)
		}
		if s.isScopeCancelled(targetScopeID) {
			return s.finalizeWaitCancelled(targetScopeID)
		}
	}

	var timeoutTimer *time.Timer
	var timeoutCh <-chan time.Time
	if timeoutMS > 0 {
		timeoutTimer = time.NewTimer(time.Duration(timeoutMS) * time.Millisecond)
		defer timeoutTimer.Stop()
		timeoutCh = timeoutTimer.C
	}

	var settleTimer *time.Timer
	var settleCh <-chan time.Time
	stopSettle := func() {
		if settleTimer != nil {
			settleTimer.Stop()
			settleTimer = nil
			settleCh = nil
		}
	}
	defer stopSettle()

	for {
		select {
		case ev := <-ch:
			if ev.report != nil {
				stopSettle()
				return s.finalizeWaitWithReport(targetScopeID, *ev.report)
			}
			if ev.cancelled {
				stopSettle()
				return s.finalizeWaitCancelled(targetScopeID)
			}
			if ev.released {
				if st, ok := s.readTerminalDetachStatus(targetScopeID); ok {
					stopSettle()
					return waitCoreResponse(runner.BuildConfineWaitResultFromDetach(st))
				}
				if rep, ok := s.recentScopeRun(targetScopeID); ok {
					stopSettle()
					return s.finalizeWaitWithReport(targetScopeID, rep)
				}
				if settleTimer == nil {
					settleTimer = time.NewTimer(s.resolvedScopeWaitSettleGrace())
					settleCh = settleTimer.C
				}
			}
		case <-settleCh:
			stopSettle()
			return s.finalizeWaitAfterRelease(targetScopeID)
		case <-timeoutCh:
			return core.Response{
				Code:  CodeTimeout,
				Error: fmt.Sprintf("%s: timed out waiting for confine job %q after %dms", CodeTimeout, selector, timeoutMS),
				Exit:  codes.ExitForCode(CodeTimeout),
			}
		case <-ctx.Done():
			return core.Response{
				Code:  CodeUnavailable,
				Error: CodeUnavailable + ": confine wait cancelled",
				Exit:  codes.ExitForCode(CodeUnavailable),
			}
		case <-s.stopping:
			return core.Response{
				Code:  CodeUnavailable,
				Error: CodeUnavailable + ": daemon is stopping",
				Exit:  codes.ExitForCode(CodeUnavailable),
			}
		}
	}
}

func (s *Server) finalizeWaitWithReport(scopeID string, report runner.ConfineRunReport) core.Response {
	var rec *runner.ConfineDetachRecord
	if st, ok := s.readDetachStatus(scopeID); ok {
		r := st.Record
		rec = &r
	}
	res := runner.BuildConfineWaitResultFromRun(report, rec)
	return waitCoreResponse(res)
}

func (s *Server) finalizeWaitCancelled(scopeID string) core.Response {
	if st, ok := s.readTerminalDetachStatus(scopeID); ok {
		return waitCoreResponse(runner.BuildConfineWaitResultFromDetach(st))
	}
	name, _, _, owner, _ := runner.ParseConfineScopeID(scopeID)
	res := runner.ConfineWaitResult{
		ScopeID:      scopeID,
		Name:         name,
		Owner:        owner,
		State:        runner.ConfineDetachFinished,
		TerminatedBy: "cancelled",
		ErrorCode:    "U_ADMIT_CANCELLED",
		Reason:       "queued confine job was cancelled before admission",
	}
	return waitCoreResponse(res)
}

func (s *Server) finalizeWaitAfterRelease(scopeID string) core.Response {
	if st, ok := s.readTerminalDetachStatus(scopeID); ok {
		return waitCoreResponse(runner.BuildConfineWaitResultFromDetach(st))
	}
	if rep, ok := s.recentScopeRun(scopeID); ok {
		return s.finalizeWaitWithReport(scopeID, rep)
	}
	if s.isScopeCancelled(scopeID) {
		return s.finalizeWaitCancelled(scopeID)
	}
	name, _, _, owner, _ := runner.ParseConfineScopeID(scopeID)
	res := runner.ConfineWaitResult{
		ScopeID: scopeID,
		Name:    name,
		Owner:   owner,
		State:   runner.ConfineDetachOutcomeUnknown,
		Reason:  "scope admission lease was released without a recorded terminal outcome",
	}
	if st, ok := s.readDetachStatus(scopeID); ok {
		res.StdoutPath = st.Record.StdoutPath
		res.StderrPath = st.Record.StderrPath
		res.SupervisorLogPath = st.Record.SupervisorLogPath
		res.LogPath = runner.SelectConfineWaitLogPath(nil, res.StdoutPath, res.StderrPath, res.SupervisorLogPath)
	}
	return waitCoreResponse(res)
}

func waitCoreResponse(result runner.ConfineWaitResult) core.Response {
	if result.State == runner.ConfineDetachOutcomeUnknown {
		return core.Response{
			OK:   true,
			Code: runner.CodeConfineOutcomeUnknown,
			Data: result,
			Exit: codes.ExitForCode(runner.CodeConfineOutcomeUnknown),
		}
	}
	return core.Response{OK: true, Code: "OK", Data: result}
}

// ExchangeLongWait sends one request frame and waits for its response without
// applying the short default response read deadline, so blocking event-driven
// waits such as `confine-wait` can outlast long-running jobs while still
// honoring ctx cancellation and any explicit deadline on ctx.
func ExchangeLongWait(ctx context.Context, socket string, request RequestFrame) (ResponseFrame, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ResponseFrame{}, &RequestNotSentError{Err: fmt.Errorf("%s: %w", CodeTimeout, err)}
		}
		return ResponseFrame{}, &RequestNotSentError{Err: fmt.Errorf("%s: %w", CodeUnavailable, err)}
	}
	defer conn.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()

	_ = conn.SetWriteDeadline(requestPhaseDeadline(ctx, time.Now(), defaultDeadlines))
	writer := &countingWriter{Writer: conn}
	if writeErr := writeFrame(writer, request); writeErr != nil {
		wrapped := wrapTransportError(ctx, writeErr)
		if writer.written == 0 {
			return ResponseFrame{}, &RequestNotSentError{Err: wrapped}
		}
		return ResponseFrame{}, &RequestOutcomeUnknownError{Err: wrapped}
	}
	if deadline, has := ctx.Deadline(); has {
		_ = conn.SetReadDeadline(deadline)
	} else {
		_ = conn.SetReadDeadline(time.Time{})
	}
	var response ResponseFrame
	if err := readResponse(conn, &response); err != nil {
		return ResponseFrame{}, &RequestOutcomeUnknownError{Err: wrapTransportError(ctx, err)}
	}
	return response, nil
}
