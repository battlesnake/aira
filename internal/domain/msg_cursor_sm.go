package domain

// CursorTransitionResult describes the outcome of a CursorSM transition.
type CursorTransitionResult struct {
	Previous     CursorState
	Current      CursorState
	CommittedSeq int64
	DeliveredSeq int64
	Changed      bool
}

// CursorSM owns the two-phase crash-safe delivery/commit cursor for one agent
// (1:1 under SubscriberRootSM).
//
// Invariants:
//   - Uninitialized: committedSeq == 0 && deliveredSeq == 0
//   - Clean(c):      c >= 0 && deliveredSeq == c
//   - Pending(c, d): 0 <= c < d
//
// On crash during Pending(c, d), EffectiveSince() returns c so the next poll
// redelivers from c with zero dropped events.
type CursorSM struct {
	agent        string
	state        CursorState
	committedSeq int64
	deliveredSeq int64
}

// NewCursorSM constructs an Uninitialized CursorSM for agent.
func NewCursorSM(agent string) (CursorSM, error) {
	if err := RequireBoardAgent(agent); err != nil {
		return CursorSM{}, err
	}
	return CursorSM{
		agent: agent,
		state: CursorStateUninitialized,
	}, nil
}

// RestoreCursorSM rehydrates a CursorSM from a persisted board_cursors row,
// verifying the state/seq invariant.
func RestoreCursorSM(agent string, state CursorState, committedSeq, deliveredSeq int64) (CursorSM, error) {
	if err := RequireBoardAgent(agent); err != nil {
		return CursorSM{}, err
	}
	if committedSeq < 0 || deliveredSeq < 0 {
		return CursorSM{}, newBoardError(CodeMsgInvalid, "cursor sequences must be non-negative (committed=%d, delivered=%d)", committedSeq, deliveredSeq)
	}
	switch state {
	case CursorStateUninitialized:
		if committedSeq != 0 || deliveredSeq != 0 {
			return CursorSM{}, newBoardError(CodeMsgInvalid, "uninitialized cursor must have committed=0 and delivered=0")
		}
	case CursorStateClean:
		if deliveredSeq != committedSeq {
			return CursorSM{}, newBoardError(CodeMsgInvalid, "clean cursor requires delivered_seq (%d) == committed_seq (%d)", deliveredSeq, committedSeq)
		}
	case CursorStatePending:
		if deliveredSeq <= committedSeq {
			return CursorSM{}, newBoardError(CodeMsgInvalid, "pending cursor requires delivered_seq (%d) > committed_seq (%d)", deliveredSeq, committedSeq)
		}
	default:
		return CursorSM{}, newBoardError(CodeMsgInvalid, "cursor state %q is invalid", state)
	}
	return CursorSM{
		agent:        agent,
		state:        state,
		committedSeq: committedSeq,
		deliveredSeq: deliveredSeq,
	}, nil
}

// Read-only accessors.
func (sm *CursorSM) Agent() string       { return sm.agent }
func (sm *CursorSM) State() CursorState  { return sm.state }
func (sm *CursorSM) CommittedSeq() int64 { return sm.committedSeq }
func (sm *CursorSM) DeliveredSeq() int64 { return sm.deliveredSeq }

// EffectiveSince returns the sequence number from which the next poll must scan
// when no explicit --since override is supplied.
func (sm *CursorSM) EffectiveSince() int64 {
	if sm == nil || sm.state == CursorStateUninitialized {
		return 0
	}
	return sm.committedSeq
}

// Deliver records that events up to d have been delivered to the caller (poll).
func (sm *CursorSM) Deliver(d int64, log *BoardLogSM) (CursorTransitionResult, error) {
	if err := sm.validateSeqAgainstLog(d, log); err != nil {
		return CursorTransitionResult{}, err
	}
	prev := sm.state
	switch sm.state {
	case CursorStateUninitialized:
		if d > 0 {
			sm.state = CursorStatePending
			sm.committedSeq = 0
			sm.deliveredSeq = d
		} else {
			sm.state = CursorStateClean
			sm.committedSeq = 0
			sm.deliveredSeq = 0
		}
		return sm.result(prev, true), nil

	case CursorStateClean:
		if d > sm.committedSeq {
			sm.state = CursorStatePending
			sm.deliveredSeq = d
			return sm.result(prev, true), nil
		}
		return sm.result(prev, false), nil

	case CursorStatePending:
		if d > sm.deliveredSeq {
			sm.deliveredSeq = d
			return sm.result(prev, true), nil
		}
		return sm.result(prev, false), nil

	default:
		return CursorTransitionResult{}, newBoardError(CodeMsgInvalid, "unknown cursor state %q", sm.state)
	}
}

// Commit advances committedSeq to s. Refuses s < committedSeq with
// E_MSG_CURSOR_REGRESSION and s > log.NextSeq() with E_MSG_CURSOR_AHEAD.
func (sm *CursorSM) Commit(s int64, log *BoardLogSM) (CursorTransitionResult, error) {
	if err := sm.validateSeqAgainstLog(s, log); err != nil {
		return CursorTransitionResult{}, err
	}
	prev := sm.state
	switch sm.state {
	case CursorStateUninitialized:
		sm.state = CursorStateClean
		sm.committedSeq = s
		sm.deliveredSeq = s
		return sm.result(prev, true), nil

	case CursorStateClean:
		if s < sm.committedSeq {
			return CursorTransitionResult{}, newBoardError(
				CodeMsgCursorRegression,
				"cannot commit cursor %d below committed_seq %d (use --reset-cursor to rewind)",
				s,
				sm.committedSeq,
			)
		}
		if s == sm.committedSeq {
			return sm.result(prev, false), nil
		}
		sm.committedSeq = s
		sm.deliveredSeq = s
		return sm.result(prev, true), nil

	case CursorStatePending:
		if s < sm.committedSeq {
			return CursorTransitionResult{}, newBoardError(
				CodeMsgCursorRegression,
				"cannot commit cursor %d below committed_seq %d (use --reset-cursor to rewind)",
				s,
				sm.committedSeq,
			)
		}
		if s == sm.committedSeq {
			return sm.result(prev, false), nil
		}
		if s >= sm.deliveredSeq {
			sm.state = CursorStateClean
			sm.committedSeq = s
			sm.deliveredSeq = s
		} else {
			sm.committedSeq = s
		}
		return sm.result(prev, true), nil

	default:
		return CursorTransitionResult{}, newBoardError(CodeMsgInvalid, "unknown cursor state %q", sm.state)
	}
}

// DeliverAndCommit atomically delivers and commits up to d (--auto-commit).
// Refuses d < committedSeq with E_MSG_CURSOR_REGRESSION and d > log.NextSeq()
// with E_MSG_CURSOR_AHEAD.
func (sm *CursorSM) DeliverAndCommit(d int64, log *BoardLogSM) (CursorTransitionResult, error) {
	if err := sm.validateSeqAgainstLog(d, log); err != nil {
		return CursorTransitionResult{}, err
	}
	prev := sm.state
	switch sm.state {
	case CursorStateUninitialized:
		sm.state = CursorStateClean
		sm.committedSeq = d
		sm.deliveredSeq = d
		return sm.result(prev, true), nil

	case CursorStateClean:
		if d < sm.committedSeq {
			return CursorTransitionResult{}, newBoardError(
				CodeMsgCursorRegression,
				"cannot deliver-and-commit cursor %d below committed_seq %d (use --reset-cursor to rewind)",
				d,
				sm.committedSeq,
			)
		}
		if d == sm.committedSeq {
			return sm.result(prev, false), nil
		}
		sm.committedSeq = d
		sm.deliveredSeq = d
		return sm.result(prev, true), nil

	case CursorStatePending:
		if d < sm.committedSeq {
			return CursorTransitionResult{}, newBoardError(
				CodeMsgCursorRegression,
				"cannot deliver-and-commit cursor %d below committed_seq %d (use --reset-cursor to rewind)",
				d,
				sm.committedSeq,
			)
		}
		target := sm.deliveredSeq
		if d > target {
			target = d
		}
		sm.state = CursorStateClean
		sm.committedSeq = target
		sm.deliveredSeq = target
		return sm.result(prev, true), nil

	default:
		return CursorTransitionResult{}, newBoardError(CodeMsgInvalid, "unknown cursor state %q", sm.state)
	}
}

// Reset explicitly sets the cursor to Clean(s) (--reset-cursor), allowing
// intentional backward rewind while still enforcing 0 <= s <= log.NextSeq().
func (sm *CursorSM) Reset(s int64, log *BoardLogSM) (CursorTransitionResult, error) {
	if err := sm.validateSeqAgainstLog(s, log); err != nil {
		return CursorTransitionResult{}, err
	}
	prev := sm.state
	if sm.state == CursorStateClean && sm.committedSeq == s && sm.deliveredSeq == s {
		return sm.result(prev, false), nil
	}
	sm.state = CursorStateClean
	sm.committedSeq = s
	sm.deliveredSeq = s
	return sm.result(prev, true), nil
}

func (sm *CursorSM) validateSeqAgainstLog(seq int64, log *BoardLogSM) error {
	if sm == nil {
		return newBoardError(CodeMsgInvalid, "cursor state machine is nil")
	}
	if log == nil {
		return newBoardError(CodeMsgInvalid, "board log state machine is nil")
	}
	if seq < 0 {
		return newBoardError(CodeMsgInvalid, "cursor seq %d must be non-negative", seq)
	}
	if seq > log.NextSeq() {
		return newBoardError(CodeMsgCursorAhead, "cursor %d is ahead of board next_seq %d", seq, log.NextSeq())
	}
	return nil
}

func (sm *CursorSM) result(prev CursorState, changed bool) CursorTransitionResult {
	return CursorTransitionResult{
		Previous:     prev,
		Current:      sm.state,
		CommittedSeq: sm.committedSeq,
		DeliveredSeq: sm.deliveredSeq,
		Changed:      changed,
	}
}
