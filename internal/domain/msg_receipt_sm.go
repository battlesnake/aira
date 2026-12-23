package domain

import (
	"strings"
	"time"
)

// ReceiptEventKind enumerates events accepted by ReceiptSM.Transition.
type ReceiptEventKind string

const (
	ReceiptEventMarkSeen ReceiptEventKind = "seen"
	ReceiptEventAck      ReceiptEventKind = "ack"
	ReceiptEventNack     ReceiptEventKind = "nack"
	ReceiptEventDone     ReceiptEventKind = "done"
)

// ReceiptEventKindFromState converts a persisted ReceiptState to its matching event kind.
func ReceiptEventKindFromState(state ReceiptState) (ReceiptEventKind, error) {
	switch state {
	case ReceiptStateSeen:
		return ReceiptEventMarkSeen, nil
	case ReceiptStateAcked:
		return ReceiptEventAck, nil
	case ReceiptStateNacked:
		return ReceiptEventNack, nil
	case ReceiptStateDone:
		return ReceiptEventDone, nil
	default:
		return "", newBoardError(CodeMsgInvalid, "receipt state %q is invalid; allowed: seen, ack, nack, done", state)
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
	case ReceiptStateSeen:
		if reason != "" {
			return ReceiptSM{}, newBoardError(CodeMsgInvalid, "seen receipt must not carry a reason")
		}
		if seq == 0 {
			return ReceiptSM{}, newBoardError(CodeMsgInvalid, "persisted receipt requires seq > 0")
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
		return []ReceiptState{ReceiptStateSeen, ReceiptStateAcked, ReceiptStateNacked, ReceiptStateDone}
	case ReceiptStateSeen:
		return []ReceiptState{ReceiptStateAcked, ReceiptStateNacked, ReceiptStateDone}
	case ReceiptStateAcked:
		return []ReceiptState{ReceiptStateNacked, ReceiptStateDone}
	case ReceiptStateNacked, ReceiptStateDone:
		return nil
	default:
		return nil
	}
}

func receiptLegalNextStrings(state ReceiptState) []string {
	switch state {
	case ReceiptStateNone:
		return []string{string(ReceiptStateSeen), string(ReceiptStateAcked), string(ReceiptStateNacked), string(ReceiptStateDone)}
	case ReceiptStateSeen:
		return []string{string(ReceiptStateAcked), string(ReceiptStateNacked), string(ReceiptStateDone)}
	case ReceiptStateAcked:
		return []string{string(ReceiptStateNacked), string(ReceiptStateDone)}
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
	case ReceiptEventMarkSeen:
		targetState = ReceiptStateSeen
	case ReceiptEventAck:
		targetState = ReceiptStateAcked
	case ReceiptEventNack:
		targetState = ReceiptStateNacked
	case ReceiptEventDone:
		targetState = ReceiptStateDone
	default:
		return ReceiptTransitionResult{}, newBoardError(CodeMsgInvalid, "unknown receipt event %q; allowed: seen, ack, nack, done", ev.Kind)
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
	if ev.Kind == ReceiptEventMarkSeen && reason != "" {
		return ReceiptTransitionResult{}, newBoardError(CodeMsgInvalid, "seen receipt forbids reason")
	}
	if ev.Kind == ReceiptEventNack && reason == "" {
		return ReceiptTransitionResult{}, newBoardError(CodeMsgReasonRequired, "nack receipt requires a non-empty reason")
	}

	// Evaluate SM-4 transition table.
	prev := sm.state
	switch prev {
	case ReceiptStateNone:
		sm.apply(targetState, reason, ev.Now)
		return ReceiptTransitionResult{
			Previous: prev,
			Current:  targetState,
			Reason:   reason,
			Changed:  true,
			Target:   parent.From(),
		}, nil

	case ReceiptStateSeen:
		if targetState == ReceiptStateSeen {
			return ReceiptTransitionResult{
				Previous: prev,
				Current:  prev,
				Reason:   sm.reason,
				Changed:  false,
				Target:   parent.From(),
			}, nil
		}
		sm.apply(targetState, reason, ev.Now)
		return ReceiptTransitionResult{
			Previous: prev,
			Current:  targetState,
			Reason:   reason,
			Changed:  true,
			Target:   parent.From(),
		}, nil

	case ReceiptStateAcked:
		switch targetState {
		case ReceiptStateAcked:
			if reason == sm.reason {
				return ReceiptTransitionResult{
					Previous: prev,
					Current:  prev,
					Reason:   sm.reason,
					Changed:  false,
					Target:   parent.From(),
				}, nil
			}
			return ReceiptTransitionResult{}, newBoardError(
				CodeMsgReceiptConflict,
				"receipt for %s by %s is already ack with a different reason",
				sm.msgID,
				sm.by,
			)
		case ReceiptStateNacked, ReceiptStateDone:
			sm.apply(targetState, reason, ev.Now)
			return ReceiptTransitionResult{
				Previous: prev,
				Current:  targetState,
				Reason:   reason,
				Changed:  true,
				Target:   parent.From(),
			}, nil
		default:
			return ReceiptTransitionResult{}, newTransitionError(
				"receipt",
				string(prev),
				string(ev.Kind),
				receiptLegalNextStrings(prev),
				"",
			)
		}

	case ReceiptStateNacked:
		if targetState == ReceiptStateNacked {
			if reason == sm.reason {
				return ReceiptTransitionResult{
					Previous: prev,
					Current:  prev,
					Reason:   sm.reason,
					Changed:  false,
					Target:   parent.From(),
				}, nil
			}
			return ReceiptTransitionResult{}, newBoardError(
				CodeMsgReceiptConflict,
				"receipt for %s by %s is already nack with a different reason",
				sm.msgID,
				sm.by,
			)
		}
		return ReceiptTransitionResult{}, newTransitionError(
			"receipt",
			string(prev),
			string(ev.Kind),
			receiptLegalNextStrings(prev),
			"nack receipt is terminal",
		)

	case ReceiptStateDone:
		if targetState == ReceiptStateDone {
			if reason == sm.reason {
				return ReceiptTransitionResult{
					Previous: prev,
					Current:  prev,
					Reason:   sm.reason,
					Changed:  false,
					Target:   parent.From(),
				}, nil
			}
			return ReceiptTransitionResult{}, newBoardError(
				CodeMsgReceiptConflict,
				"receipt for %s by %s is already done with a different reason",
				sm.msgID,
				sm.by,
			)
		}
		return ReceiptTransitionResult{}, newTransitionError(
			"receipt",
			string(prev),
			string(ev.Kind),
			receiptLegalNextStrings(prev),
			"done receipt is terminal",
		)

	default:
		return ReceiptTransitionResult{}, newBoardError(CodeMsgInvalid, "unknown receipt state %q", prev)
	}
}

func (sm *ReceiptSM) apply(next ReceiptState, reason string, now time.Time) {
	sm.state = next
	sm.reason = reason
	if !now.IsZero() {
		sm.updatedAt = now.UTC()
	}
}
