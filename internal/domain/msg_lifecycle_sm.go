package domain

import (
	"strings"
	"time"
)

// MessageEventKind enumerates events accepted by MessageSM.Transition.
type MessageEventKind string

const (
	MessageEventClose  MessageEventKind = "close"
	MessageEventExpire MessageEventKind = "expire"
	MessageEventRedact MessageEventKind = "redact"
)

// MessageEvent is the input to MessageSM.Transition.
type MessageEvent struct {
	Kind  MessageEventKind
	By    string
	Force bool
	Now   time.Time
}

// MessageTransitionResult describes the outcome of MessageSM.Transition.
type MessageTransitionResult struct {
	Previous     MessageState
	Current      MessageState
	Changed      bool
	EmitEvent    bool
	EventKind    BoardEventKind
	BodyRedacted bool
}

// MessageSM owns the durable Open -> Closed | Expired | Redacted lifecycle of a
// single board message. It is never mutated by child ReceiptSM events, and
// Resolve(now) is the sole encapsulated state reader so no caller ever branches
// on raw stored state + expires_at directly.
type MessageSM struct {
	id        string
	from      string
	to        string
	state     MessageState
	expiresAt *time.Time
	closedAt  *time.Time
	closedBy  string
}

// NewMessageSM constructs a new Open MessageSM.
func NewMessageSM(id, from, to string, expiresAt *time.Time) (MessageSM, error) {
	if err := ValidateMessageID(id); err != nil {
		return MessageSM{}, err
	}
	if err := RequireBoardAgent(from); err != nil {
		return MessageSM{}, err
	}
	if to != "" {
		if err := ValidateBoardIdentity(to); err != nil {
			return MessageSM{}, err
		}
	}
	return MessageSM{
		id:        id,
		from:      from,
		to:        to,
		state:     MessageStateOpen,
		expiresAt: cloneTimeUTC(expiresAt),
	}, nil
}

// RestoreMessageSM rehydrates a MessageSM from a persisted board_messages row,
// enforcing all structural invariants.
func RestoreMessageSM(id, from, to string, state MessageState, expiresAt, closedAt *time.Time, closedBy string) (MessageSM, error) {
	if err := ValidateMessageID(id); err != nil {
		return MessageSM{}, err
	}
	if err := RequireBoardAgent(from); err != nil {
		return MessageSM{}, err
	}
	if to != "" {
		if err := ValidateBoardIdentity(to); err != nil {
			return MessageSM{}, err
		}
	}
	if err := ValidateMessageState(state); err != nil {
		return MessageSM{}, err
	}
	if closedBy != "" {
		if err := ValidateBoardIdentity(closedBy); err != nil {
			return MessageSM{}, err
		}
	}
	return MessageSM{
		id:        id,
		from:      from,
		to:        to,
		state:     state,
		expiresAt: cloneTimeUTC(expiresAt),
		closedAt:  cloneTimeUTC(closedAt),
		closedBy:  closedBy,
	}, nil
}

// ID returns the message ID.
func (sm *MessageSM) ID() string { return sm.id }

// From returns the sender identity.
func (sm *MessageSM) From() string { return sm.from }

// To returns the optional direct recipient identity (empty for broadcasts).
func (sm *MessageSM) To() string { return sm.to }

// StoredState returns the persisted state column value (for storage serialization
// only; domain logic must call Resolve(now)).
func (sm *MessageSM) StoredState() MessageState { return sm.state }

// ExpiresAt returns a defensive copy of the optional expiry timestamp.
func (sm *MessageSM) ExpiresAt() *time.Time { return cloneTimeUTC(sm.expiresAt) }

// ClosedAt returns a defensive copy of the optional close timestamp.
func (sm *MessageSM) ClosedAt() *time.Time { return cloneTimeUTC(sm.closedAt) }

// ClosedBy returns the agent that closed the message (empty if never closed).
func (sm *MessageSM) ClosedBy() string { return sm.closedBy }

// Resolve is the sole encapsulated state reader. When the stored state is Open
// and an expiry timestamp is set with now >= expiresAt, Resolve returns Expired.
func (sm *MessageSM) Resolve(now time.Time) MessageState {
	if sm == nil {
		return ""
	}
	if sm.state == MessageStateOpen && sm.expiresAt != nil && !now.IsZero() && !now.Before(*sm.expiresAt) {
		return MessageStateExpired
	}
	return sm.state
}

// MaterializeExpiry deterministically transitions Open -> Expired when
// expiresAt != nil && now >= expiresAt. Returns true iff the stored state changed.
func (sm *MessageSM) MaterializeExpiry(now time.Time) bool {
	if sm == nil || sm.state != MessageStateOpen || sm.expiresAt == nil || now.IsZero() {
		return false
	}
	if !now.Before(*sm.expiresAt) {
		sm.state = MessageStateExpired
		return true
	}
	return false
}

// LegalNextStates returns the states reachable via valid non-idempotent
// transitions from Resolve(now).
func (sm *MessageSM) LegalNextStates(now time.Time) []MessageState {
	switch sm.Resolve(now) {
	case MessageStateOpen:
		return []MessageState{MessageStateClosed, MessageStateExpired, MessageStateRedacted}
	case MessageStateClosed, MessageStateExpired:
		return []MessageState{MessageStateRedacted}
	case MessageStateRedacted:
		return nil
	default:
		return nil
	}
}

func messageLegalNextStrings(state MessageState) []string {
	switch state {
	case MessageStateOpen:
		return []string{string(MessageStateClosed), string(MessageStateExpired), string(MessageStateRedacted)}
	case MessageStateClosed, MessageStateExpired:
		return []string{string(MessageStateRedacted)}
	default:
		return nil
	}
}

// Transition applies ev according to the frozen SM-3 transition table.
// Every illegal transition fails closed with E_MSG_TRANSITION_INVALID naming
// the legal next states, leaving sm completely unchanged.
func (sm *MessageSM) Transition(ev MessageEvent) (MessageTransitionResult, error) {
	if sm == nil {
		return MessageTransitionResult{}, newBoardError(CodeMsgInvalid, "message state machine is nil")
	}

	switch ev.Kind {
	case MessageEventClose:
		return sm.transitionClose(ev)
	case MessageEventExpire:
		return sm.transitionExpire(ev)
	case MessageEventRedact:
		return sm.transitionRedact(ev)
	default:
		return MessageTransitionResult{}, newBoardError(CodeMsgInvalid, "unknown message event %q", ev.Kind)
	}
}

func (sm *MessageSM) transitionClose(ev MessageEvent) (MessageTransitionResult, error) {
	by := strings.TrimSpace(ev.By)
	if err := RequireBoardAgent(by); err != nil {
		return MessageTransitionResult{}, err
	}
	if sm.expiresAt != nil && ev.Now.IsZero() {
		return MessageTransitionResult{}, newBoardError(CodeMsgInvalid, "close requires non-zero timestamp for message with expires_at")
	}
	eff := sm.Resolve(ev.Now)
	switch eff {
	case MessageStateOpen:
		if by != sm.from && !ev.Force {
			return MessageTransitionResult{}, newTransitionError(
				"message",
				string(MessageStateOpen),
				string(MessageEventClose),
				messageLegalNextStrings(MessageStateOpen),
				"only sender may close without --force",
			)
		}
		sm.state = MessageStateClosed
		sm.closedBy = by
		if !ev.Now.IsZero() {
			t := ev.Now.UTC()
			sm.closedAt = &t
		}
		return MessageTransitionResult{
			Previous:  MessageStateOpen,
			Current:   MessageStateClosed,
			Changed:   true,
			EmitEvent: true,
			EventKind: BoardEventMsgClosed,
		}, nil

	case MessageStateClosed:
		if by != sm.from && !ev.Force {
			return MessageTransitionResult{}, newTransitionError(
				"message",
				string(MessageStateClosed),
				string(MessageEventClose),
				messageLegalNextStrings(MessageStateClosed),
				"only sender may close without --force",
			)
		}
		return MessageTransitionResult{
			Previous: MessageStateClosed,
			Current:  MessageStateClosed,
			Changed:  false,
		}, nil

	case MessageStateExpired:
		return MessageTransitionResult{}, newTransitionError(
			"message",
			string(MessageStateExpired),
			string(MessageEventClose),
			messageLegalNextStrings(MessageStateExpired),
			"expired message cannot be closed",
		)

	case MessageStateRedacted:
		return MessageTransitionResult{}, newTransitionError(
			"message",
			string(MessageStateRedacted),
			string(MessageEventClose),
			messageLegalNextStrings(MessageStateRedacted),
			"redacted message is terminal",
		)

	default:
		return MessageTransitionResult{}, newBoardError(CodeMsgInvalid, "unknown message state %q", eff)
	}
}

func (sm *MessageSM) transitionExpire(ev MessageEvent) (MessageTransitionResult, error) {
	if ev.Now.IsZero() {
		return MessageTransitionResult{}, newBoardError(CodeMsgInvalid, "expire requires non-zero timestamp")
	}
	switch sm.state {
	case MessageStateOpen:
		if sm.expiresAt == nil || ev.Now.Before(*sm.expiresAt) {
			return MessageTransitionResult{}, newTransitionError(
				"message",
				string(MessageStateOpen),
				string(MessageEventExpire),
				messageLegalNextStrings(MessageStateOpen),
				"expiry guard not met (expires_at is unset or in the future)",
			)
		}
		sm.state = MessageStateExpired
		return MessageTransitionResult{
			Previous: MessageStateOpen,
			Current:  MessageStateExpired,
			Changed:  true,
		}, nil

	case MessageStateExpired:
		return MessageTransitionResult{
			Previous: MessageStateExpired,
			Current:  MessageStateExpired,
			Changed:  false,
		}, nil

	case MessageStateClosed:
		return MessageTransitionResult{}, newTransitionError(
			"message",
			string(MessageStateClosed),
			string(MessageEventExpire),
			messageLegalNextStrings(MessageStateClosed),
			"closed message cannot expire",
		)

	case MessageStateRedacted:
		return MessageTransitionResult{}, newTransitionError(
			"message",
			string(MessageStateRedacted),
			string(MessageEventExpire),
			messageLegalNextStrings(MessageStateRedacted),
			"redacted message is terminal",
		)

	default:
		return MessageTransitionResult{}, newBoardError(CodeMsgInvalid, "unknown message state %q", sm.state)
	}
}

func (sm *MessageSM) transitionRedact(ev MessageEvent) (MessageTransitionResult, error) {
	by := strings.TrimSpace(ev.By)
	if err := RequireBoardAgent(by); err != nil {
		return MessageTransitionResult{}, err
	}
	if sm.expiresAt != nil && ev.Now.IsZero() {
		return MessageTransitionResult{}, newBoardError(CodeMsgInvalid, "redact requires non-zero timestamp for message with expires_at")
	}
	eff := sm.Resolve(ev.Now)
	switch eff {
	case MessageStateOpen, MessageStateClosed, MessageStateExpired:
		sm.state = MessageStateRedacted
		sm.closedAt = nil
		sm.closedBy = ""
		return MessageTransitionResult{
			Previous:     eff,
			Current:      MessageStateRedacted,
			Changed:      true,
			EmitEvent:    true,
			EventKind:    BoardEventMsgRedacted,
			BodyRedacted: true,
		}, nil

	case MessageStateRedacted:
		return MessageTransitionResult{
			Previous: MessageStateRedacted,
			Current:  MessageStateRedacted,
			Changed:  false,
		}, nil

	default:
		return MessageTransitionResult{}, newBoardError(CodeMsgInvalid, "unknown message state %q", eff)
	}
}

func cloneTimeUTC(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	cp := t.UTC()
	return &cp
}
