package domain

import "strings"

// IdempotencyState is the durable state of IdempotencyGateSM.
type IdempotencyState string

const (
	IdempotencyStateAbsent    IdempotencyState = "absent"
	IdempotencyStateCommitted IdempotencyState = "committed"
)

// IdempotencyDecision is the outcome of IdempotencyGateSM.Evaluate.
type IdempotencyDecision string

const (
	IdempotencyAllowCreate IdempotencyDecision = "allow_create"
	IdempotencyReplay      IdempotencyDecision = "replay"
)

// IdempotencyEvalResult carries the decision and, on replay, the committed MsgID.
type IdempotencyEvalResult struct {
	Decision IdempotencyDecision
	MsgID    string
}

// IdempotencyGateSM owns the Absent -> Committed(key, digest, msgID) lifecycle
// for a single idempotency key.
type IdempotencyGateSM struct {
	state  IdempotencyState
	key    string
	digest string
	msgID  string
}

// NewIdempotencyGateSM constructs an Absent IdempotencyGateSM.
func NewIdempotencyGateSM() IdempotencyGateSM {
	return IdempotencyGateSM{state: IdempotencyStateAbsent}
}

// RestoreIdempotencyGateSM rehydrates a Committed IdempotencyGateSM from a
// persisted board_idempotency row.
func RestoreIdempotencyGateSM(key, digest, msgID string) (IdempotencyGateSM, error) {
	if err := validateGateKeyDigest(key, digest); err != nil {
		return IdempotencyGateSM{}, err
	}
	if err := ValidateMessageID(msgID); err != nil {
		return IdempotencyGateSM{}, err
	}
	return IdempotencyGateSM{
		state:  IdempotencyStateCommitted,
		key:    key,
		digest: digest,
		msgID:  msgID,
	}, nil
}

// State returns Absent or Committed.
func (sm *IdempotencyGateSM) State() IdempotencyState {
	if sm == nil || sm.state == "" {
		return IdempotencyStateAbsent
	}
	return sm.state
}

// Key returns the committed idempotency key (empty when Absent).
func (sm *IdempotencyGateSM) Key() string {
	if sm == nil {
		return ""
	}
	return sm.key
}

// Digest returns the committed canonical payload digest (empty when Absent).
func (sm *IdempotencyGateSM) Digest() string {
	if sm == nil {
		return ""
	}
	return sm.digest
}

// MsgID returns the committed message ID (empty when Absent).
func (sm *IdempotencyGateSM) MsgID() string {
	if sm == nil {
		return ""
	}
	return sm.msgID
}

// Evaluate decides whether (key, digest) should create a new message, replay an
// existing committed message, or fail with E_MSG_IDEMPOTENCY_CONFLICT.
func (sm *IdempotencyGateSM) Evaluate(key, digest string) (IdempotencyEvalResult, error) {
	if sm == nil {
		return IdempotencyEvalResult{}, newBoardError(CodeMsgInvalid, "idempotency gate state machine is nil")
	}
	if err := validateGateKeyDigest(key, digest); err != nil {
		return IdempotencyEvalResult{}, err
	}
	switch sm.State() {
	case IdempotencyStateAbsent:
		return IdempotencyEvalResult{Decision: IdempotencyAllowCreate}, nil
	case IdempotencyStateCommitted:
		if key != sm.key {
			return IdempotencyEvalResult{}, newBoardError(CodeMsgInvalid, "idempotency gate key mismatch: got %q, gate owns %q", key, sm.key)
		}
		if digest == sm.digest {
			return IdempotencyEvalResult{
				Decision: IdempotencyReplay,
				MsgID:    sm.msgID,
			}, nil
		}
		return IdempotencyEvalResult{}, newBoardError(
			CodeMsgIdempotencyConflict,
			"idempotency key %q was already committed with a different payload (msg %s)",
			sm.key,
			sm.msgID,
		)
	default:
		return IdempotencyEvalResult{}, newBoardError(CodeMsgInvalid, "unknown idempotency gate state %q", sm.state)
	}
}

// Commit transitions Absent -> Committed(key, digest, msgID). Re-committing the
// identical (key, digest, msgID) tuple is an idempotent no-op returning (false, nil);
// committing a conflicting digest or msgID for the same key refuses with
// E_MSG_IDEMPOTENCY_CONFLICT.
func (sm *IdempotencyGateSM) Commit(key, digest, msgID string) (bool, error) {
	if sm == nil {
		return false, newBoardError(CodeMsgInvalid, "idempotency gate state machine is nil")
	}
	if err := validateGateKeyDigest(key, digest); err != nil {
		return false, err
	}
	if err := ValidateMessageID(msgID); err != nil {
		return false, err
	}
	switch sm.State() {
	case IdempotencyStateAbsent:
		sm.state = IdempotencyStateCommitted
		sm.key = key
		sm.digest = digest
		sm.msgID = msgID
		return true, nil
	case IdempotencyStateCommitted:
		if key != sm.key {
			return false, newBoardError(CodeMsgInvalid, "idempotency gate key mismatch: got %q, gate owns %q", key, sm.key)
		}
		if digest == sm.digest && msgID == sm.msgID {
			return false, nil
		}
		return false, newBoardError(
			CodeMsgIdempotencyConflict,
			"idempotency key %q is already committed to %s with a different payload",
			sm.key,
			sm.msgID,
		)
	default:
		return false, newBoardError(CodeMsgInvalid, "unknown idempotency gate state %q", sm.state)
	}
}

func validateGateKeyDigest(key, digest string) error {
	if strings.TrimSpace(key) == "" {
		return newBoardError(CodeMsgInvalid, "idempotency key must not be empty")
	}
	if err := ValidateIdempotencyKey(key); err != nil {
		return err
	}
	if strings.TrimSpace(digest) == "" {
		return newBoardError(CodeMsgInvalid, "idempotency payload digest must not be empty")
	}
	return nil
}
