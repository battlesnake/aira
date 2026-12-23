package domain

import "fmt"

// CursorWindowStatus classifies a subscriber cursor against BoardLogSM's
// retained sequence window [FloorSeq, NextSeq].
type CursorWindowStatus string

const (
	CursorWindowInWindow     CursorWindowStatus = "in_window"
	CursorWindowRetentionGap CursorWindowStatus = "retention_gap"
	CursorWindowCursorAhead  CursorWindowStatus = "cursor_ahead"
)

// CursorWindowResult is the pure result of BoardLogSM.CheckCursor.
type CursorWindowResult struct {
	Status   CursorWindowStatus
	FloorSeq int64
	NextSeq  int64
}

// BoardLogSM is the singleton root state machine owning the board's monotonic
// sequence space and retention floor (invariant: 0 <= floorSeq <= nextSeq).
// Boundary: it knows ONLY sequence numbers — zero message or agent logic.
type BoardLogSM struct {
	nextSeq  int64
	floorSeq int64
}

// NewBoardLogSM constructs an empty BoardLogSM at (nextSeq=0, floorSeq=0).
func NewBoardLogSM() BoardLogSM {
	return BoardLogSM{}
}

// RestoreBoardLogSM rehydrates a BoardLogSM from persisted board_meta values,
// enforcing 0 <= floorSeq <= nextSeq.
func RestoreBoardLogSM(nextSeq, floorSeq int64) (BoardLogSM, error) {
	if nextSeq < 0 || floorSeq < 0 {
		return BoardLogSM{}, newBoardError(CodeMsgInvalid, "board log sequences must be non-negative (next_seq=%d, floor_seq=%d)", nextSeq, floorSeq)
	}
	if floorSeq > nextSeq {
		return BoardLogSM{}, newBoardError(CodeMsgInvalid, "board log floor_seq (%d) exceeds next_seq (%d)", floorSeq, nextSeq)
	}
	return BoardLogSM{
		nextSeq:  nextSeq,
		floorSeq: floorSeq,
	}, nil
}

// NextSeq returns the highest allocated sequence number (0 if none allocated).
func (sm *BoardLogSM) NextSeq() int64 {
	if sm == nil {
		return 0
	}
	return sm.nextSeq
}

// FloorSeq returns the lowest retained sequence boundary (events <= FloorSeq
// may have been compacted).
func (sm *BoardLogSM) FloorSeq() int64 {
	if sm == nil {
		return 0
	}
	return sm.floorSeq
}

// AllocateSeq advances NextSeq monotonically by 1 and returns the newly
// allocated sequence number. Sequence numbers are never reused after compaction.
func (sm *BoardLogSM) AllocateSeq() int64 {
	sm.nextSeq++
	return sm.nextSeq
}

// Compact advances the retention floor to newFloor, guarding
// floorSeq <= newFloor <= nextSeq. Compacting to the current floorSeq is an
// idempotent no-op returning (false, nil).
func (sm *BoardLogSM) Compact(newFloor int64) (bool, error) {
	if sm == nil {
		return false, newBoardError(CodeMsgInvalid, "board log state machine is nil")
	}
	if newFloor < 0 {
		return false, newBoardError(CodeMsgInvalid, "compact floor %d must be non-negative", newFloor)
	}
	if newFloor == sm.floorSeq {
		return false, nil
	}
	if newFloor < sm.floorSeq {
		return false, newTransitionError(
			"board_log",
			fmt.Sprintf("floor=%d,next=%d", sm.floorSeq, sm.nextSeq),
			fmt.Sprintf("compact(%d)", newFloor),
			[]string{fmt.Sprintf("floor in [%d, %d]", sm.floorSeq, sm.nextSeq)},
			"retention floor cannot rewind",
		)
	}
	if newFloor > sm.nextSeq {
		return false, newTransitionError(
			"board_log",
			fmt.Sprintf("floor=%d,next=%d", sm.floorSeq, sm.nextSeq),
			fmt.Sprintf("compact(%d)", newFloor),
			[]string{fmt.Sprintf("floor in [%d, %d]", sm.floorSeq, sm.nextSeq)},
			"retention floor cannot exceed next_seq",
		)
	}
	sm.floorSeq = newFloor
	return true, nil
}

// CheckCursor evaluates since against [FloorSeq, NextSeq]:
//   - since < 0         -> E_MSG_INVALID
//   - since > NextSeq   -> CursorWindowCursorAhead + E_MSG_CURSOR_AHEAD (fail closed, never clamp)
//   - since < FloorSeq  -> CursorWindowRetentionGap{FloorSeq} (honest gap, nil error)
//   - FloorSeq <= since <= NextSeq -> CursorWindowInWindow (nil error)
func (sm *BoardLogSM) CheckCursor(since int64) (CursorWindowResult, error) {
	if sm == nil {
		return CursorWindowResult{}, newBoardError(CodeMsgInvalid, "board log state machine is nil")
	}
	if since < 0 {
		return CursorWindowResult{}, newBoardError(CodeMsgInvalid, "cursor %d must be non-negative", since)
	}
	if since > sm.nextSeq {
		return CursorWindowResult{
			Status:   CursorWindowCursorAhead,
			FloorSeq: sm.floorSeq,
			NextSeq:  sm.nextSeq,
		}, newBoardError(CodeMsgCursorAhead, "cursor %d is ahead of board next_seq %d", since, sm.nextSeq)
	}
	if since < sm.floorSeq {
		return CursorWindowResult{
			Status:   CursorWindowRetentionGap,
			FloorSeq: sm.floorSeq,
			NextSeq:  sm.nextSeq,
		}, nil
	}
	return CursorWindowResult{
		Status:   CursorWindowInWindow,
		FloorSeq: sm.floorSeq,
		NextSeq:  sm.nextSeq,
	}, nil
}
