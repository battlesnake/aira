package domain

import (
	"slices"
	"strings"
	"time"
)

// ReceiptEventKind enumerates events accepted by ReceiptSM.Transition.
type ReceiptEventKind string

const (
	ReceiptEventAck  ReceiptEventKind = "ack"
	ReceiptEventNack ReceiptEventKind = "nack"
	ReceiptEventDone ReceiptEventKind = "done"
)

// ReceiptEventKindFromState converts a persisted ReceiptState to its matching event kind.
func ReceiptEventKindFromState(state ReceiptState) (ReceiptEventKind, error) {
	switch state {
	case ReceiptStateAcked:
		return ReceiptEventAck, nil
	case ReceiptStateNacked:
		return ReceiptEventNack, nil
	case ReceiptStateDone:
		return ReceiptEventDone, nil
	default:
		return "", newBoardError(CodeMsgInvalid, "receipt state %q is invalid; allowed: ack, nack, done", state)
	}
}

// ReceiptEvent is the input to ReceiptSM.Transition.
type ReceiptEvent struct {
	Kind   ReceiptEventKind
	By     string
	Reason string
	Now    time.Time
}

// ReceiptTransitionResult describes the outcome of ReceiptSM.Transition.
// When Changed is true, the caller must allocate one seq from BoardLogSM and
// append a board_events row with event_kind='receipt' and target_agent=Target.
type ReceiptTransitionResult struct {
	Previous ReceiptState
	Current  ReceiptState
	Reason   string
	Changed  bool
	Target   string
}

// ReceiptSM is a strict leaf state machine keyed by (msg_id, by_agent).
// It reads parent MessageSM.Resolve(now) strictly read-only, never mutates the
// parent message, never spawns messages, and never accepts child receipts.
type ReceiptSM struct {
	msgID     string
	by        string
	state     ReceiptState
	reason    string
	seq       int64
	updatedAt time.Time
}

// NewReceiptSM constructs a ReceiptSM in the initial None state.
func NewReceiptSM(msgID, by string) (ReceiptSM, error) {
	if err := ValidateMessageID(msgID); err != nil {
		return ReceiptSM{}, err
	}
	if err := RequireBoardAgent(by); err != nil {
		return ReceiptSM{}, err
	}
	return ReceiptSM{
		msgID: msgID,
		by:    by,
		state: ReceiptStateNone,
	}, nil
}

// RestoreReceiptSM rehydrates a ReceiptSM from a persisted board_receipts row.
func RestoreReceiptSM(msgID, by string, state ReceiptState, reason string, seq int64, updatedAt time.Time) (ReceiptSM, error) {
	if err := ValidateMessageID(msgID); err != nil {
		return ReceiptSM{}, err
	}
	if err := RequireBoardAgent(by); err != nil {
		return ReceiptSM{}, err
	}
	reason = strings.TrimSpace(reason)
	if err := ValidateMessageReason(reason); err != nil {
		return ReceiptSM{}, err
	}
	if seq < 0 {
		return ReceiptSM{}, newBoardError(CodeMsgInvalid, "receipt seq %d must be non-negative", seq)
	}
	switch state {
	case ReceiptStateNone:
		if reason != "" || seq != 0 {
			return ReceiptSM{}, newBoardError(CodeMsgInvalid, "none receipt must have empty reason and seq 0")
		}
	case ReceiptStateAcked, ReceiptStateDone:
		if seq == 0 {
			return ReceiptSM{}, newBoardError(CodeMsgInvalid, "persisted receipt requires seq > 0")
		}
	case ReceiptStateNacked:
		if reason == "" {
			return ReceiptSM{}, newBoardError(CodeMsgReasonRequired, "nack receipt requires a non-empty reason")
		}
		if seq == 0 {
			return ReceiptSM{}, newBoardError(CodeMsgInvalid, "persisted receipt requires seq > 0")
		}
	default:
		return ReceiptSM{}, newBoardError(CodeMsgInvalid, "receipt state %q is invalid", state)
	}
	return ReceiptSM{
		msgID:     msgID,
		by:        by,
		state:     state,
		reason:    reason,
		seq:       seq,
		updatedAt: updatedAt.UTC(),
	}, nil
}

// Read-only accessors.
func (sm *ReceiptSM) MsgID() string        { return sm.msgID }
func (sm *ReceiptSM) By() string           { return sm.by }
func (sm *ReceiptSM) State() ReceiptState  { return sm.state }
func (sm *ReceiptSM) Reason() string       { return sm.reason }
func (sm *ReceiptSM) Seq() int64           { return sm.seq }
func (sm *ReceiptSM) UpdatedAt() time.Time { return sm.updatedAt }

// LegalNextStates returns the distinct states reachable via valid transitions
// from the current ReceiptSM state.
func (sm *ReceiptSM) LegalNextStates() []ReceiptState {
	switch sm.state {
	case ReceiptStateNone:
		return []ReceiptState{ReceiptStateAcked, ReceiptStateNacked, ReceiptStateDone}
	case ReceiptStateAcked:
		return []ReceiptState{ReceiptStateNacked, ReceiptStateDone}
	default:
		return nil
	}
}

// AttachSeq records the sequence number allocated from BoardLogSM after a
// Changed transition so Receipt() projects the complete wire struct.
func (sm *ReceiptSM) AttachSeq(seq int64) error {
	if sm == nil {
		return newBoardError(CodeMsgInvalid, "receipt state machine is nil")
	}
	if sm.state == ReceiptStateNone {
		return newBoardError(CodeMsgInvalid, "cannot attach seq to an unreceipted ReceiptSM")
	}
	if seq <= 0 {
		return newBoardError(CodeMsgInvalid, "receipt seq %d must be positive", seq)
	}
	sm.seq = seq
	return nil
}

// Receipt projects the ReceiptSM into the wire Receipt struct.
func (sm *ReceiptSM) Receipt() Receipt {
	var ts string
	if !sm.updatedAt.IsZero() {
		ts = sm.updatedAt.UTC().Format(time.RFC3339Nano)
	}
	return Receipt{
		MsgID:     sm.msgID,
		Seq:       sm.seq,
		By:        sm.by,
		State:     sm.state,
		Reason:    sm.reason,
		UpdatedAt: ts,
	}
}

// Transition validates all SM-4 guards in strict order and applies ev.
// Parent MessageSM is read-only and never mutated.
func (sm *ReceiptSM) Transition(parent *MessageSM, ev ReceiptEvent) (ReceiptTransitionResult, error) {
	if sm == nil {
		return ReceiptTransitionResult{}, newBoardError(CodeMsgInvalid, "receipt state machine is nil")
	}
	if parent == nil {
		return ReceiptTransitionResult{}, newBoardError(CodeMsgInvalid, "parent message state machine is nil")
	}
	if parent.ID() != sm.msgID {
		return ReceiptTransitionResult{}, newBoardError(CodeMsgInvalid, "receipt message ID %q does not match parent %q", sm.msgID, parent.ID())
	}
	by := strings.TrimSpace(ev.By)
	if err := RequireBoardAgent(by); err != nil {
		return ReceiptTransitionResult{}, err
	}
	if by != sm.by {
		return ReceiptTransitionResult{}, newBoardError(CodeMsgInvalid, "receipt actor %q does not match ReceiptSM owner %q", by, sm.by)
	}
	if parent.ExpiresAt() != nil && ev.Now.IsZero() {
		return ReceiptTransitionResult{}, newBoardError(CodeMsgInvalid, "receipt requires non-zero timestamp for message with expires_at")
	}

	// Validate event kind before guards so unknown verbs fail as E_MSG_INVALID.
	var targetState ReceiptState
	switch ev.Kind {
	case ReceiptEventAck:
		targetState = ReceiptStateAcked
	case ReceiptEventNack:
		targetState = ReceiptStateNacked
	case ReceiptEventDone:
		targetState = ReceiptStateDone
	default:
		return ReceiptTransitionResult{}, newBoardError(CodeMsgInvalid, "unknown receipt event %q; allowed: ack, nack, done", ev.Kind)
	}

	// Guard 1: Parent MessageSM.Resolve(now) must be Open.
	switch parent.Resolve(ev.Now) {
	case MessageStateOpen:
	case MessageStateClosed:
		return ReceiptTransitionResult{}, newBoardError(CodeMsgClosed, "message %s is closed and cannot accept receipts", parent.ID())
	case MessageStateExpired:
		return ReceiptTransitionResult{}, newBoardError(CodeMsgExpired, "message %s is expired and cannot accept receipts", parent.ID())
	case MessageStateRedacted:
		return ReceiptTransitionResult{}, newBoardError(CodeMsgRedacted, "message %s is redacted and cannot accept receipts", parent.ID())
	default:
		return ReceiptTransitionResult{}, newBoardError(CodeMsgInvalid, "unknown parent message state %q", parent.Resolve(ev.Now))
	}

	// Guard 2: No self-receipt.
	if by == parent.From() {
		return ReceiptTransitionResult{}, newBoardError(CodeMsgSelfReceipt, "sender %q cannot receipt own message %s", by, parent.ID())
	}

	// Guard 3: Addressed-recipient guard.
	if parent.To() != "" && by != parent.To() {
		return ReceiptTransitionResult{}, newBoardError(CodeMsgNotRecipient, "agent %q is not the addressed recipient (%q) of message %s", by, parent.To(), parent.ID())
	}

	// Guard 4: Reason rules.
	reason := strings.TrimSpace(ev.Reason)
	if err := ValidateMessageReason(reason); err != nil {
		return ReceiptTransitionResult{}, err
	}
	if ev.Kind == ReceiptEventNack && reason == "" {
		return ReceiptTransitionResult{}, newBoardError(CodeMsgReasonRequired, "nack receipt requires a non-empty reason")
	}

	// Evaluate SM-4 transition table.
	prev := sm.state
	legal := sm.LegalNextStates()
	changed := false
	switch {
	case targetState == prev && reason == sm.reason:
		// The same answer again is a retry.
	case targetState == prev:
		return ReceiptTransitionResult{}, newBoardError(CodeMsgReceiptConflict, "receipt for %s by %s is already %s with a different reason", sm.msgID, sm.by, prev)
	case slices.Contains(legal, targetState):
		sm.apply(targetState, reason, ev.Now)
		changed = true
	default:
		names := make([]string, len(legal))
		for i, state := range legal {
			names[i] = string(state)
		}
		detail := ""
		if len(legal) == 0 {
			detail = string(prev) + " receipt is terminal"
		}
		return ReceiptTransitionResult{}, newTransitionError("receipt", string(prev), string(ev.Kind), names, detail)
	}
	return ReceiptTransitionResult{
		Previous: prev,
		Current:  sm.state,
		Reason:   sm.reason,
		Changed:  changed,
		Target:   parent.From(),
	}, nil
}

func (sm *ReceiptSM) apply(next ReceiptState, reason string, now time.Time) {
	sm.state = next
	sm.reason = reason
	if !now.IsZero() {
		sm.updatedAt = now.UTC()
	}
}
