package domain

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func assertBoardErrCode(t *testing.T, err error, wantCode string) *BoardError {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with code %s, got nil", wantCode)
	}
	got := BoardErrorCode(err)
	if got != wantCode {
		t.Fatalf("error code = %q, want %q (err=%v)", got, wantCode, err)
	}
	if !strings.HasPrefix(err.Error(), wantCode+": ") {
		t.Fatalf("error string %q does not start with %q", err.Error(), wantCode+": ")
	}
	var be *BoardError
	if !errors.As(err, &be) {
		t.Fatalf("expected *BoardError, got %T", err)
	}
	return be
}

func assertTransitionErr(t *testing.T, err error, wantLegal []string) {
	t.Helper()
	be := assertBoardErrCode(t, err, CodeMsgTransitionInvalid)
	if len(be.LegalNext) != len(wantLegal) {
		t.Fatalf("LegalNext = %v, want %v (err=%v)", be.LegalNext, wantLegal, err)
	}
	for i := range wantLegal {
		if be.LegalNext[i] != wantLegal[i] {
			t.Fatalf("LegalNext[%d] = %q, want %q (err=%v)", i, be.LegalNext[i], wantLegal[i], err)
		}
		if !strings.Contains(be.Error(), wantLegal[i]) {
			t.Fatalf("error %q should mention legal next state %q", be.Error(), wantLegal[i])
		}
	}
	if len(wantLegal) == 0 && !strings.Contains(be.Error(), "none") {
		t.Fatalf("terminal transition error %q should indicate no legal next states", be.Error())
	}
}

// --- Validation, Types & Projection Tests ---

func TestBoardValidationHelpers(t *testing.T) {
	t.Run("identity grammar matches runner.ValidateConfineIdentity", func(t *testing.T) {
		valid := []string{
			"a",
			"claude.fastest-ee.fetch",
			"gemini_aira-1",
			"codex.astra",
			strings.Repeat("a", MaxMsgIdentityBytes),
		}
		for _, id := range valid {
			if err := ValidateBoardIdentity(id); err != nil {
				t.Errorf("ValidateBoardIdentity(%q) unexpected error: %v", id, err)
			}
			if err := RequireBoardAgent(id); err != nil {
				t.Errorf("RequireBoardAgent(%q) unexpected error: %v", id, err)
			}
		}

		assertBoardErrCode(t, ValidateBoardIdentity(""), CodeMsgInvalid)
		assertBoardErrCode(t, RequireBoardAgent(""), CodeMsgAgentRequired)
		assertBoardErrCode(t, RequireBoardAgent("   "), CodeMsgAgentRequired)

		invalid := []string{
			"@inferred",
			"bad/slash",
			"has space",
			"colon:not-allowed",
			"null\x00byte",
			strings.Repeat("x", MaxMsgIdentityBytes+1),
		}
		for _, id := range invalid {
			assertBoardErrCode(t, ValidateBoardIdentity(id), CodeMsgInvalid)
			assertBoardErrCode(t, RequireBoardAgent(id), CodeMsgInvalid)
		}
	})

	t.Run("message ID grammar", func(t *testing.T) {
		for _, id := range []string{"MSG-1", "MSG-42", "MSG-999999"} {
			if err := ValidateMessageID(id); err != nil {
				t.Errorf("ValidateMessageID(%q) unexpected error: %v", id, err)
			}
		}
		for _, id := range []string{"", "MSG-0", "MSG-01", "MSG--1", "msg-1", "RANT-1", "MSG-1a"} {
			assertBoardErrCode(t, ValidateMessageID(id), CodeMsgInvalid)
		}
	})

	t.Run("body size and UTF-8 bounds", func(t *testing.T) {
		if err := ValidateMessageBody(strings.Repeat("b", MaxMsgBodyBytes)); err != nil {
			t.Fatalf("exact 8 KiB body failed: %v", err)
		}
		assertBoardErrCode(t, ValidateMessageBody(strings.Repeat("b", MaxMsgBodyBytes+1)), CodeMsgTooLarge)
		assertBoardErrCode(t, ValidateMessageBody(""), CodeMsgInvalid)
		assertBoardErrCode(t, ValidateMessageBody("   \t\n "), CodeMsgInvalid)
		assertBoardErrCode(t, ValidateMessageBody("hi\x00there"), CodeMsgInvalid)
		assertBoardErrCode(t, ValidateMessageBody(string([]byte{0xff, 0xfe})), CodeMsgInvalid)
	})

	t.Run("reason size and UTF-8 bounds", func(t *testing.T) {
		if err := ValidateMessageReason(""); err != nil {
			t.Fatalf("empty reason failed: %v", err)
		}
		if err := ValidateMessageReason(strings.Repeat("r", MaxMsgReasonBytes)); err != nil {
			t.Fatalf("exact 512 B reason failed: %v", err)
		}
		assertBoardErrCode(t, ValidateMessageReason(strings.Repeat("r", MaxMsgReasonBytes+1)), CodeMsgTooLarge)
		assertBoardErrCode(t, ValidateMessageReason("bad\x00reason"), CodeMsgInvalid)
		assertBoardErrCode(t, ValidateMessageReason(string([]byte{0xff})), CodeMsgInvalid)
	})

	t.Run("refs count, size, dedup and sort", func(t *testing.T) {
		exact := make([]string, MaxMsgRefs)
		for i := range exact {
			exact[i] = "MSG-" + string(rune('a'+i))
		}
		got, err := NormaliseMessageRefs(exact)
		if err != nil || len(got) != MaxMsgRefs {
			t.Fatalf("exact 16 refs failed: len=%d err=%v", len(got), err)
		}
		tooMany := append(exact, "MSG-extra")
		assertBoardErrCode(t, func() error { _, e := NormaliseMessageRefs(tooMany); return e }(), CodeMsgTooLarge)

		deduped, err := NormaliseMessageRefs([]string{" PR-2 ", "PR-1", "PR-2"})
		if err != nil {
			t.Fatalf("dedup failed: %v", err)
		}
		if len(deduped) != 2 || deduped[0] != "PR-1" || deduped[1] != "PR-2" {
			t.Fatalf("unexpected deduped refs: %v", deduped)
		}

		assertBoardErrCode(t, func() error { _, e := NormaliseMessageRefs([]string{""}); return e }(), CodeMsgInvalid)
		assertBoardErrCode(t, func() error { _, e := NormaliseMessageRefs([]string{strings.Repeat("x", MaxMsgRefBytes+1)}); return e }(), CodeMsgTooLarge)
	})

	t.Run("PostInput normalisation, TTL digest stability, and preview", func(t *testing.T) {
		now := time.Date(2026, 12, 22, 22, 0, 0, 0, time.UTC)
		in1, err := (PostInput{
			From:           "gemini.aira",
			To:             "claude.fee",
			Project:        "aira",
			Channel:        "handoff",
			Ticket:         "AIRA-400",
			Refs:           []string{"MSG-2", "MSG-1", "MSG-2"},
			Body:           "ready for review",
			TTLSeconds:     3600,
			IdempotencyKey: "k-1",
		}).Normalised()
		if err != nil {
			t.Fatalf("PostInput.Normalised failed: %v", err)
		}
		if in1.Kind != MessageKindFYI {
			t.Fatalf("default kind = %q, want %q", in1.Kind, MessageKindFYI)
		}
		if len(in1.Refs) != 2 || in1.Refs[0] != "MSG-1" || in1.Refs[1] != "MSG-2" {
			t.Fatalf("unexpected normalised refs: %v", in1.Refs)
		}
		// Retrying with same TTL at a later wall clock yields identical digest.
		in2, err := (PostInput{
			From:           "gemini.aira",
			To:             "claude.fee",
			Project:        "aira",
			Channel:        "handoff",
			Ticket:         "AIRA-400",
			Kind:           "FYI",
			Refs:           []string{"MSG-1", "MSG-2"},
			Body:           "ready for review",
			TTLSeconds:     3600,
			IdempotencyKey: "k-1",
		}).Normalised()
		if err != nil {
			t.Fatalf("second Normalised failed: %v", err)
		}
		if in1.CanonicalDigest() != in2.CanonicalDigest() {
			t.Fatalf("digests differ across identical normalised inputs: %s vs %s", in1.CanonicalDigest(), in2.CanonicalDigest())
		}
		exp, err := in1.ResolveExpiresAt(now)
		if err != nil || exp == nil || !exp.Equal(now.Add(time.Hour)) {
			t.Fatalf("ResolveExpiresAt = %v, err=%v", exp, err)
		}

		// Both ttl_seconds and expires_at is refused.
		_, err = (PostInput{
			From:       "gemini.aira",
			To:         "b",
			Body:       "hi",
			TTLSeconds: 60,
			ExpiresAt:  now.Add(time.Minute).Format(time.RFC3339),
		}).Normalised()
		assertBoardErrCode(t, err, CodeMsgInvalid)

		// UTF-8 safe preview truncation.
		// Each 'é' is 2 bytes; 300 runes = 600 bytes > 512.
		multiByte := strings.Repeat("é", 300)
		msg := Message{ID: "MSG-1", Body: multiByte}
		prev := msg.Preview(0)
		if !prev.BodyTruncated || prev.BodyBytes != 600 || len(prev.Body) > MsgBodyPreviewBytes || len(prev.Body)%2 != 0 {
			t.Fatalf("unexpected UTF-8 preview: truncated=%v bytes=%d len=%d", prev.BodyTruncated, prev.BodyBytes, len(prev.Body))
		}
		short := Message{ID: "MSG-2", Body: "short"}.Preview(0)
		if short.BodyTruncated || short.Body != "short" || short.BodyBytes != 0 {
			t.Fatalf("short message should not truncate: %+v", short)
		}

		// Empty poll JSON compactness.
		emptyPoll := PollResult{Cursor: 42, Inbox: []Message{}, Receipts: []Receipt{}}
		raw, err := json.Marshal(emptyPoll)
		if err != nil {
			t.Fatalf("marshal PollResult: %v", err)
		}
		if string(raw) != `{"cursor":42,"inbox":[],"receipts":[]}` {
			t.Fatalf("empty poll JSON = %s, want compact wire shape", string(raw))
		}

		// SummarizeReceipts.
		sum := SummarizeReceipts([]Receipt{
			{State: ReceiptStateSeen},
			{State: ReceiptStateAcked},
			{State: ReceiptStateAcked},
			{State: ReceiptStateNacked},
			{State: ReceiptStateDone},
		})
		if sum != (ReceiptSummary{Seen: 1, Acked: 2, Nacked: 1, Done: 1}) {
			t.Fatalf("SummarizeReceipts = %+v", sum)
		}
	})
}

// --- SM-1: BoardLogSM Tests ---

func TestBoardLogSM(t *testing.T) {
	sm := NewBoardLogSM()
	if sm.NextSeq() != 0 || sm.FloorSeq() != 0 {
		t.Fatalf("initial state = (%d,%d), want (0,0)", sm.NextSeq(), sm.FloorSeq())
	}

	// Restore validation.
	assertBoardErrCode(t, func() error { _, e := RestoreBoardLogSM(-1, 0); return e }(), CodeMsgInvalid)
	assertBoardErrCode(t, func() error { _, e := RestoreBoardLogSM(5, -1); return e }(), CodeMsgInvalid)
	assertBoardErrCode(t, func() error { _, e := RestoreBoardLogSM(5, 6); return e }(), CodeMsgInvalid)

	restored, err := RestoreBoardLogSM(10, 4)
	if err != nil || restored.NextSeq() != 10 || restored.FloorSeq() != 4 {
		t.Fatalf("RestoreBoardLogSM(10,4) = (%d,%d), err=%v", restored.NextSeq(), restored.FloorSeq(), err)
	}

	// Strict monotonicity and non-reuse after compaction.
	for want := int64(1); want <= 5; want++ {
		got := sm.AllocateSeq()
		if got != want {
			t.Fatalf("AllocateSeq = %d, want %d", got, want)
		}
	}

	// Compact transitions.
	changed, err := sm.Compact(0)
	if err != nil || changed {
		t.Fatalf("Compact(0) idempotent = (%v,%v), want (false,nil)", changed, err)
	}
	changed, err = sm.Compact(3)
	if err != nil || !changed || sm.FloorSeq() != 3 {
		t.Fatalf("Compact(3) = (%v,%v,floor=%d), want (true,nil,3)", changed, err, sm.FloorSeq())
	}
	changed, err = sm.Compact(3)
	if err != nil || changed {
		t.Fatalf("Compact(3) repeat = (%v,%v), want (false,nil)", changed, err)
	}
	// Rewind and ahead both refused, leaving floor unchanged.
	_, err = sm.Compact(2)
	assertBoardErrCode(t, err, CodeMsgTransitionInvalid)
	_, err = sm.Compact(6)
	assertBoardErrCode(t, err, CodeMsgTransitionInvalid)
	_, err = sm.Compact(-1)
	assertBoardErrCode(t, err, CodeMsgInvalid)
	if sm.FloorSeq() != 3 {
		t.Fatalf("failed Compact mutated floorSeq to %d", sm.FloorSeq())
	}

	// Sequence continues strictly monotonically after compaction.
	if got := sm.AllocateSeq(); got != 6 {
		t.Fatalf("AllocateSeq after compact = %d, want 6", got)
	}

	// CheckCursor boundary matrix (floor=3, next=6).
	cases := []struct {
		name       string
		since      int64
		wantStatus CursorWindowStatus
		wantErr    string
	}{
		{"negative", -1, "", CodeMsgInvalid},
		{"below_floor_0", 0, CursorWindowRetentionGap, ""},
		{"below_floor_2", 2, CursorWindowRetentionGap, ""},
		{"at_floor", 3, CursorWindowInWindow, ""},
		{"mid_window", 4, CursorWindowInWindow, ""},
		{"at_next", 6, CursorWindowInWindow, ""},
		{"ahead_by_1", 7, CursorWindowCursorAhead, CodeMsgCursorAhead},
		{"far_ahead", 100, CursorWindowCursorAhead, CodeMsgCursorAhead},
	}
	for _, tc := range cases {
		t.Run("CheckCursor/"+tc.name, func(t *testing.T) {
			res, err := sm.CheckCursor(tc.since)
			if tc.wantErr != "" {
				assertBoardErrCode(t, err, tc.wantErr)
				if tc.wantStatus != "" && res.Status != tc.wantStatus {
					t.Fatalf("status = %q, want %q", res.Status, tc.wantStatus)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Status != tc.wantStatus || res.FloorSeq != 3 || res.NextSeq != 6 {
				t.Fatalf("res = %+v, want status=%q floor=3 next=6", res, tc.wantStatus)
			}
		})
	}
}

// --- SM-2: IdempotencyGateSM Tests ---

func TestIdempotencyGateSM(t *testing.T) {
	gate := NewIdempotencyGateSM()
	if gate.State() != IdempotencyStateAbsent {
		t.Fatalf("initial state = %q, want absent", gate.State())
	}

	inA, _ := (PostInput{From: "agent-a", To: "b", Body: "hello"}).Normalised()
	inB, _ := (PostInput{From: "agent-a", To: "b", Body: "different"}).Normalised()
	digestA := inA.CanonicalDigest()
	digestB := inB.CanonicalDigest()

	// Absent + Evaluate -> AllowCreate.
	ev, err := gate.Evaluate("key-1", digestA)
	if err != nil || ev.Decision != IdempotencyAllowCreate || ev.MsgID != "" {
		t.Fatalf("Absent.Evaluate = (%+v, %v), want AllowCreate", ev, err)
	}

	// Absent + Commit -> Committed.
	changed, err := gate.Commit("key-1", digestA, "MSG-17")
	if err != nil || !changed || gate.State() != IdempotencyStateCommitted || gate.MsgID() != "MSG-17" {
		t.Fatalf("Absent.Commit = (%v, %v, state=%q, msg=%q)", changed, err, gate.State(), gate.MsgID())
	}

	// Committed + identical Commit -> idempotent no-op.
	changed, err = gate.Commit("key-1", digestA, "MSG-17")
	if err != nil || changed {
		t.Fatalf("identical Commit = (%v, %v), want (false, nil)", changed, err)
	}

	// Committed + conflicting Commit (different digest or different msgID) -> E_MSG_IDEMPOTENCY_CONFLICT.
	_, err = gate.Commit("key-1", digestB, "MSG-17")
	assertBoardErrCode(t, err, CodeMsgIdempotencyConflict)
	_, err = gate.Commit("key-1", digestA, "MSG-18")
	assertBoardErrCode(t, err, CodeMsgIdempotencyConflict)

	// Committed + Evaluate same digest -> Replay{MsgID}.
	ev, err = gate.Evaluate("key-1", digestA)
	if err != nil || ev.Decision != IdempotencyReplay || ev.MsgID != "MSG-17" {
		t.Fatalf("Committed.Evaluate same digest = (%+v, %v), want Replay MSG-17", ev, err)
	}

	// Committed + Evaluate different digest -> E_MSG_IDEMPOTENCY_CONFLICT.
	_, err = gate.Evaluate("key-1", digestB)
	assertBoardErrCode(t, err, CodeMsgIdempotencyConflict)

	// Key mismatch or bad inputs -> E_MSG_INVALID.
	_, err = gate.Evaluate("other-key", digestA)
	assertBoardErrCode(t, err, CodeMsgInvalid)
	_, err = gate.Evaluate("", digestA)
	assertBoardErrCode(t, err, CodeMsgInvalid)
	_, err = gate.Evaluate("key-1", "")
	assertBoardErrCode(t, err, CodeMsgInvalid)

	// Restore validation.
	restored, err := RestoreIdempotencyGateSM("key-1", digestA, "MSG-17")
	if err != nil || restored.State() != IdempotencyStateCommitted || restored.Key() != "key-1" || restored.Digest() != digestA || restored.MsgID() != "MSG-17" {
		t.Fatalf("RestoreIdempotencyGateSM unexpected: %+v err=%v", restored, err)
	}
	assertBoardErrCode(t, func() error { _, e := RestoreIdempotencyGateSM("key-1", digestA, "BAD"); return e }(), CodeMsgInvalid)
	assertBoardErrCode(t, func() error {
		_, e := RestoreIdempotencyGateSM(strings.Repeat("k", MaxMsgIdempotencyBytes+1), digestA, "MSG-1")
		return e
	}(), CodeMsgTooLarge)
}

// --- SM-3: MessageSM Exhaustive Matrix & Expiry Tests ---

func TestMessageSM_Matrix(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 22, 0, 0, 0, time.UTC)
	expFuture := t0.Add(time.Hour)
	expPast := t0.Add(-time.Minute)

	makeSM := func(t *testing.T, state MessageState, expiresAt *time.Time) MessageSM {
		t.Helper()
		var closedAt *time.Time
		var closedBy string
		if state == MessageStateClosed {
			c := t0.Add(-2 * time.Minute)
			closedAt = &c
			closedBy = "sender-a"
		}
		sm, err := RestoreMessageSM("MSG-1", "sender-a", "recip-b", state, expiresAt, closedAt, closedBy)
		if err != nil {
			t.Fatalf("RestoreMessageSM(%s): %v", state, err)
		}
		return sm
	}

	type testCase struct {
		name        string
		startState  MessageState
		expiresAt   *time.Time
		event       MessageEvent
		wantState   MessageState
		wantChanged bool
		wantEmit    BoardEventKind
		wantRedact  bool
		wantErr     string
		wantLegal   []string
	}

	matrix := []testCase{
		// From Open (no expiry / future expiry)
		{
			name:        "Open + Close(by sender) -> Closed",
			startState:  MessageStateOpen,
			expiresAt:   &expFuture,
			event:       MessageEvent{Kind: MessageEventClose, By: "sender-a", Now: t0},
			wantState:   MessageStateClosed,
			wantChanged: true,
			wantEmit:    BoardEventMsgClosed,
		},
		{
			name:       "Open + Close(by non-sender, !force) -> E_MSG_TRANSITION_INVALID",
			startState: MessageStateOpen,
			expiresAt:  &expFuture,
			event:      MessageEvent{Kind: MessageEventClose, By: "other-c", Force: false, Now: t0},
			wantState:  MessageStateOpen,
			wantErr:    CodeMsgTransitionInvalid,
			wantLegal:  []string{"closed", "expired", "redacted"},
		},
		{
			name:        "Open + Close(by non-sender, force=true) -> Closed",
			startState:  MessageStateOpen,
			expiresAt:   &expFuture,
			event:       MessageEvent{Kind: MessageEventClose, By: "other-c", Force: true, Now: t0},
			wantState:   MessageStateClosed,
			wantChanged: true,
			wantEmit:    BoardEventMsgClosed,
		},
		{
			name:       "Open(no expiry) + Expire -> E_MSG_TRANSITION_INVALID",
			startState: MessageStateOpen,
			expiresAt:  nil,
			event:      MessageEvent{Kind: MessageEventExpire, Now: t0},
			wantState:  MessageStateOpen,
			wantErr:    CodeMsgTransitionInvalid,
			wantLegal:  []string{"closed", "expired", "redacted"},
		},
		{
			name:       "Open(future expiry) + Expire -> E_MSG_TRANSITION_INVALID",
			startState: MessageStateOpen,
			expiresAt:  &expFuture,
			event:      MessageEvent{Kind: MessageEventExpire, Now: t0},
			wantState:  MessageStateOpen,
			wantErr:    CodeMsgTransitionInvalid,
			wantLegal:  []string{"closed", "expired", "redacted"},
		},
		{
			name:        "Open(past expiry) + Expire -> Expired",
			startState:  MessageStateOpen,
			expiresAt:   &expPast,
			event:       MessageEvent{Kind: MessageEventExpire, Now: t0},
			wantState:   MessageStateExpired,
			wantChanged: true,
		},
		{
			name:        "Open(exact boundary expiry) + Expire -> Expired",
			startState:  MessageStateOpen,
			expiresAt:   &t0,
			event:       MessageEvent{Kind: MessageEventExpire, Now: t0},
			wantState:   MessageStateExpired,
			wantChanged: true,
		},
		{
			name:       "Open(past expiry, resolved Expired) + Close -> E_MSG_TRANSITION_INVALID",
			startState: MessageStateOpen,
			expiresAt:  &expPast,
			event:      MessageEvent{Kind: MessageEventClose, By: "sender-a", Now: t0},
			wantState:  MessageStateOpen, // stored state unchanged on refused transition
			wantErr:    CodeMsgTransitionInvalid,
			wantLegal:  []string{"redacted"},
		},
		{
			name:        "Open + Redact -> Redacted",
			startState:  MessageStateOpen,
			expiresAt:   &expFuture,
			event:       MessageEvent{Kind: MessageEventRedact, By: "other-c", Now: t0},
			wantState:   MessageStateRedacted,
			wantChanged: true,
			wantEmit:    BoardEventMsgRedacted,
			wantRedact:  true,
		},

		// From Closed
		{
			name:        "Closed + Close(sender) -> idempotent no-op",
			startState:  MessageStateClosed,
			expiresAt:   &expPast,
			event:       MessageEvent{Kind: MessageEventClose, By: "sender-a", Now: t0},
			wantState:   MessageStateClosed,
			wantChanged: false,
		},
		{
			name:       "Closed + Close(non-sender, !force) -> E_MSG_TRANSITION_INVALID",
			startState: MessageStateClosed,
			event:      MessageEvent{Kind: MessageEventClose, By: "other-c", Now: t0},
			wantState:  MessageStateClosed,
			wantErr:    CodeMsgTransitionInvalid,
			wantLegal:  []string{"redacted"},
		},
		{
			name:        "Closed + Close(non-sender, force) -> idempotent no-op",
			startState:  MessageStateClosed,
			event:       MessageEvent{Kind: MessageEventClose, By: "other-c", Force: true, Now: t0},
			wantState:   MessageStateClosed,
			wantChanged: false,
		},
		{
			name:       "Closed + Expire -> E_MSG_TRANSITION_INVALID",
			startState: MessageStateClosed,
			expiresAt:  &expPast,
			event:      MessageEvent{Kind: MessageEventExpire, Now: t0},
			wantState:  MessageStateClosed,
			wantErr:    CodeMsgTransitionInvalid,
			wantLegal:  []string{"redacted"},
		},
		{
			name:        "Closed + Redact -> Redacted",
			startState:  MessageStateClosed,
			event:       MessageEvent{Kind: MessageEventRedact, By: "sender-a", Now: t0},
			wantState:   MessageStateRedacted,
			wantChanged: true,
			wantEmit:    BoardEventMsgRedacted,
			wantRedact:  true,
		},

		// From Expired
		{
			name:       "Expired + Close -> E_MSG_TRANSITION_INVALID",
			startState: MessageStateExpired,
			expiresAt:  &expPast,
			event:      MessageEvent{Kind: MessageEventClose, By: "sender-a", Force: true, Now: t0},
			wantState:  MessageStateExpired,
			wantErr:    CodeMsgTransitionInvalid,
			wantLegal:  []string{"redacted"},
		},
		{
			name:        "Expired + Expire -> idempotent no-op",
			startState:  MessageStateExpired,
			expiresAt:   &expPast,
			event:       MessageEvent{Kind: MessageEventExpire, Now: t0},
			wantState:   MessageStateExpired,
			wantChanged: false,
		},
		{
			name:        "Expired + Redact -> Redacted",
			startState:  MessageStateExpired,
			expiresAt:   &expPast,
			event:       MessageEvent{Kind: MessageEventRedact, By: "sender-a", Now: t0},
			wantState:   MessageStateRedacted,
			wantChanged: true,
			wantEmit:    BoardEventMsgRedacted,
			wantRedact:  true,
		},

		// From Redacted (strictly terminal)
		{
			name:       "Redacted + Close -> E_MSG_TRANSITION_INVALID",
			startState: MessageStateRedacted,
			event:      MessageEvent{Kind: MessageEventClose, By: "sender-a", Force: true, Now: t0},
			wantState:  MessageStateRedacted,
			wantErr:    CodeMsgTransitionInvalid,
			wantLegal:  nil,
		},
		{
			name:       "Redacted + Expire -> E_MSG_TRANSITION_INVALID",
			startState: MessageStateRedacted,
			expiresAt:  &expPast,
			event:      MessageEvent{Kind: MessageEventExpire, Now: t0},
			wantState:  MessageStateRedacted,
			wantErr:    CodeMsgTransitionInvalid,
			wantLegal:  nil,
		},
		{
			name:        "Redacted + Redact -> idempotent no-op",
			startState:  MessageStateRedacted,
			event:       MessageEvent{Kind: MessageEventRedact, By: "other-c", Now: t0},
			wantState:   MessageStateRedacted,
			wantChanged: false,
		},
	}

	for _, tc := range matrix {
		t.Run(tc.name, func(t *testing.T) {
			sm := makeSM(t, tc.startState, tc.expiresAt)
			res, err := sm.Transition(tc.event)
			if tc.wantErr != "" {
				if tc.wantErr == CodeMsgTransitionInvalid {
					assertTransitionErr(t, err, tc.wantLegal)
				} else {
					assertBoardErrCode(t, err, tc.wantErr)
				}
				if sm.StoredState() != tc.wantState {
					t.Fatalf("failed transition mutated stored state to %q, want %q", sm.StoredState(), tc.wantState)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Current != tc.wantState || sm.StoredState() != tc.wantState {
				t.Fatalf("state = (%q, stored=%q), want %q", res.Current, sm.StoredState(), tc.wantState)
			}
			if res.Changed != tc.wantChanged {
				t.Fatalf("Changed = %v, want %v", res.Changed, tc.wantChanged)
			}
			if res.EventKind != tc.wantEmit {
				t.Fatalf("EventKind = %q, want %q", res.EventKind, tc.wantEmit)
			}
			if res.BodyRedacted != tc.wantRedact {
				t.Fatalf("BodyRedacted = %v, want %v", res.BodyRedacted, tc.wantRedact)
			}
		})
	}
}

func TestMessageSM_ResolveAndMaterializeExpiry(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 22, 0, 0, 0, time.UTC)
	exp := t0.Add(10 * time.Minute)

	sm, err := NewMessageSM("MSG-5", "agent-a", "", &exp)
	if err != nil {
		t.Fatalf("NewMessageSM: %v", err)
	}
	// Mutating caller's pointer does not affect sm.
	exp = t0.Add(-10 * time.Minute)
	if got := sm.Resolve(t0); got != MessageStateOpen {
		t.Fatalf("Resolve(t0) = %q, want open (defensive copy failed)", got)
	}
	// Returned ExpiresAt pointer is also a defensive copy.
	gotExp := sm.ExpiresAt()
	*gotExp = t0.Add(-time.Hour)
	if got := sm.Resolve(t0.Add(9 * time.Minute)); got != MessageStateOpen {
		t.Fatalf("Resolve(t0+9m) = %q, want open", got)
	}
	if sm.MaterializeExpiry(t0.Add(9 * time.Minute)) {
		t.Fatalf("MaterializeExpiry before expiry returned true")
	}
	// Exact boundary: now == expiresAt -> Expired.
	if got := sm.Resolve(t0.Add(10 * time.Minute)); got != MessageStateExpired {
		t.Fatalf("Resolve(exact boundary) = %q, want expired", got)
	}
	if !sm.MaterializeExpiry(t0.Add(10 * time.Minute)) {
		t.Fatalf("MaterializeExpiry at boundary returned false")
	}
	if sm.StoredState() != MessageStateExpired {
		t.Fatalf("StoredState after MaterializeExpiry = %q, want expired", sm.StoredState())
	}
	// Second MaterializeExpiry is a no-op.
	if sm.MaterializeExpiry(t0.Add(20 * time.Minute)) {
		t.Fatalf("second MaterializeExpiry should return false")
	}

	// Zero-clock smuggling refused on Close when expires_at is set and on Expire.
	sm2, _ := NewMessageSM("MSG-6", "agent-a", "", sm.ExpiresAt())
	_, err = sm2.Transition(MessageEvent{Kind: MessageEventClose, By: "agent-a"})
	assertBoardErrCode(t, err, CodeMsgInvalid)
	_, err = sm2.Transition(MessageEvent{Kind: MessageEventExpire})
	assertBoardErrCode(t, err, CodeMsgInvalid)
}

// --- SM-4: ReceiptSM Exhaustive Matrix & Guard Tests ---

func TestReceiptSM_Matrix(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 22, 0, 0, 0, time.UTC)
	expFuture := t0.Add(time.Hour)

	makeParent := func(t *testing.T) MessageSM {
		t.Helper()
		p, err := NewMessageSM("MSG-10", "sender-a", "recip-b", &expFuture)
		if err != nil {
			t.Fatalf("NewMessageSM: %v", err)
		}
		return p
	}

	makeReceipt := func(t *testing.T, state ReceiptState, reason string) ReceiptSM {
		t.Helper()
		if state == ReceiptStateNone {
			r, err := NewReceiptSM("MSG-10", "recip-b")
			if err != nil {
				t.Fatalf("NewReceiptSM: %v", err)
			}
			return r
		}
		r, err := RestoreReceiptSM("MSG-10", "recip-b", state, reason, 5, t0.Add(-time.Minute))
		if err != nil {
			t.Fatalf("RestoreReceiptSM(%s): %v", state, err)
		}
		return r
	}

	type testCase struct {
		name        string
		startState  ReceiptState
		startReason string
		evKind      ReceiptEventKind
		evReason    string
		wantState   ReceiptState
		wantReason  string
		wantChanged bool
		wantErr     string
		wantLegal   []string
	}

	matrix := []testCase{
		// From None
		{"None + Seen -> Seen", ReceiptStateNone, "", ReceiptEventMarkSeen, "", ReceiptStateSeen, "", true, "", nil},
		{"None + Ack -> Acked", ReceiptStateNone, "", ReceiptEventAck, "on it", ReceiptStateAcked, "on it", true, "", nil},
		{"None + Nack -> Nacked", ReceiptStateNone, "", ReceiptEventNack, "blocked", ReceiptStateNacked, "blocked", true, "", nil},
		{"None + Done -> Done", ReceiptStateNone, "", ReceiptEventDone, "PR #9", ReceiptStateDone, "PR #9", true, "", nil},

		// From Seen
		{"Seen + Seen -> no-op", ReceiptStateSeen, "", ReceiptEventMarkSeen, "", ReceiptStateSeen, "", false, "", nil},
		{"Seen + Ack -> Acked", ReceiptStateSeen, "", ReceiptEventAck, "", ReceiptStateAcked, "", true, "", nil},
		{"Seen + Nack -> Nacked", ReceiptStateSeen, "", ReceiptEventNack, "rate limited", ReceiptStateNacked, "rate limited", true, "", nil},
		{"Seen + Done -> Done", ReceiptStateSeen, "", ReceiptEventDone, "", ReceiptStateDone, "", true, "", nil},

		// From Acked
		{"Acked + Seen -> E_MSG_TRANSITION_INVALID", ReceiptStateAcked, "ok", ReceiptEventMarkSeen, "", ReceiptStateAcked, "ok", false, CodeMsgTransitionInvalid, []string{"nack", "done"}},
		{"Acked + Ack(same reason) -> no-op", ReceiptStateAcked, "ok", ReceiptEventAck, "ok", ReceiptStateAcked, "ok", false, "", nil},
		{"Acked + Ack(different reason) -> E_MSG_RECEIPT_CONFLICT", ReceiptStateAcked, "ok", ReceiptEventAck, "different", ReceiptStateAcked, "ok", false, CodeMsgReceiptConflict, nil},
		{"Acked + Nack -> Nacked (mid-flight block)", ReceiptStateAcked, "ok", ReceiptEventNack, "hit blocker", ReceiptStateNacked, "hit blocker", true, "", nil},
		{"Acked + Done -> Done (work finished)", ReceiptStateAcked, "ok", ReceiptEventDone, "merged", ReceiptStateDone, "merged", true, "", nil},

		// From Nacked (terminal)
		{"Nacked + Seen -> E_MSG_TRANSITION_INVALID", ReceiptStateNacked, "nope", ReceiptEventMarkSeen, "", ReceiptStateNacked, "nope", false, CodeMsgTransitionInvalid, nil},
		{"Nacked + Ack -> E_MSG_TRANSITION_INVALID", ReceiptStateNacked, "nope", ReceiptEventAck, "", ReceiptStateNacked, "nope", false, CodeMsgTransitionInvalid, nil},
		{"Nacked + Nack(same reason) -> no-op", ReceiptStateNacked, "nope", ReceiptEventNack, "nope", ReceiptStateNacked, "nope", false, "", nil},
		{"Nacked + Nack(different reason) -> E_MSG_RECEIPT_CONFLICT", ReceiptStateNacked, "nope", ReceiptEventNack, "other", ReceiptStateNacked, "nope", false, CodeMsgReceiptConflict, nil},
		{"Nacked + Done -> E_MSG_TRANSITION_INVALID", ReceiptStateNacked, "nope", ReceiptEventDone, "", ReceiptStateNacked, "nope", false, CodeMsgTransitionInvalid, nil},

		// From Done (terminal)
		{"Done + Seen -> E_MSG_TRANSITION_INVALID", ReceiptStateDone, "shipped", ReceiptEventMarkSeen, "", ReceiptStateDone, "shipped", false, CodeMsgTransitionInvalid, nil},
		{"Done + Ack -> E_MSG_TRANSITION_INVALID", ReceiptStateDone, "shipped", ReceiptEventAck, "", ReceiptStateDone, "shipped", false, CodeMsgTransitionInvalid, nil},
		{"Done + Nack -> E_MSG_TRANSITION_INVALID", ReceiptStateDone, "shipped", ReceiptEventNack, "oops", ReceiptStateDone, "shipped", false, CodeMsgTransitionInvalid, nil},
		{"Done + Done(same reason) -> no-op", ReceiptStateDone, "shipped", ReceiptEventDone, "shipped", ReceiptStateDone, "shipped", false, "", nil},
		{"Done + Done(different reason) -> E_MSG_RECEIPT_CONFLICT", ReceiptStateDone, "shipped", ReceiptEventDone, "other", ReceiptStateDone, "shipped", false, CodeMsgReceiptConflict, nil},
	}

	for _, tc := range matrix {
		t.Run(tc.name, func(t *testing.T) {
			parent := makeParent(t)
			r := makeReceipt(t, tc.startState, tc.startReason)
			res, err := r.Transition(&parent, ReceiptEvent{
				Kind:   tc.evKind,
				By:     "recip-b",
				Reason: tc.evReason,
				Now:    t0,
			})
			// Strict leaf invariant: parent is NEVER mutated by child receipt transitions.
			if parent.StoredState() != MessageStateOpen || parent.ClosedBy() != "" {
				t.Fatalf("ReceiptSM mutated parent MessageSM: state=%q closedBy=%q", parent.StoredState(), parent.ClosedBy())
			}
			if tc.wantErr != "" {
				if tc.wantErr == CodeMsgTransitionInvalid {
					assertTransitionErr(t, err, tc.wantLegal)
				} else {
					assertBoardErrCode(t, err, tc.wantErr)
				}
				if r.State() != tc.wantState || r.Reason() != tc.wantReason {
					t.Fatalf("failed transition mutated ReceiptSM: state=%q reason=%q", r.State(), r.Reason())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Current != tc.wantState || r.State() != tc.wantState {
				t.Fatalf("state = (%q, stored=%q), want %q", res.Current, r.State(), tc.wantState)
			}
			if res.Reason != tc.wantReason || r.Reason() != tc.wantReason {
				t.Fatalf("reason = (%q, stored=%q), want %q", res.Reason, r.Reason(), tc.wantReason)
			}
			if res.Changed != tc.wantChanged {
				t.Fatalf("Changed = %v, want %v", res.Changed, tc.wantChanged)
			}
			if res.Target != "sender-a" {
				t.Fatalf("Target = %q, want sender-a", res.Target)
			}
		})
	}
}

func TestReceiptSM_GuardsAndWireProjection(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 22, 0, 0, 0, time.UTC)
	expPast := t0.Add(-time.Second)

	// Guard 1: Parent not Open (Closed, stored Expired, live-resolved Expired, Redacted).
	for _, tc := range []struct {
		name     string
		state    MessageState
		exp      *time.Time
		wantCode string
	}{
		{"closed", MessageStateClosed, nil, CodeMsgClosed},
		{"expired_stored", MessageStateExpired, &expPast, CodeMsgExpired},
		{"expired_live_resolve", MessageStateOpen, &expPast, CodeMsgExpired},
		{"redacted", MessageStateRedacted, nil, CodeMsgRedacted},
	} {
		t.Run("parent_"+tc.name, func(t *testing.T) {
			parent, err := RestoreMessageSM("MSG-20", "sender-a", "recip-b", tc.state, tc.exp, nil, "")
			if err != nil {
				t.Fatalf("RestoreMessageSM: %v", err)
			}
			r, _ := NewReceiptSM("MSG-20", "recip-b")
			_, err = r.Transition(&parent, ReceiptEvent{Kind: ReceiptEventAck, By: "recip-b", Now: t0})
			assertBoardErrCode(t, err, tc.wantCode)
		})
	}

	// Guard 2: Self-receipt refused.
	parentDirect, _ := NewMessageSM("MSG-21", "sender-a", "recip-b", nil)
	rSelf, _ := NewReceiptSM("MSG-21", "sender-a")
	_, err := rSelf.Transition(&parentDirect, ReceiptEvent{Kind: ReceiptEventAck, By: "sender-a", Now: t0})
	assertBoardErrCode(t, err, CodeMsgSelfReceipt)

	// Guard 3: Non-recipient on direct message refused; broadcast accepts any non-sender.
	rOther, _ := NewReceiptSM("MSG-21", "other-c")
	_, err = rOther.Transition(&parentDirect, ReceiptEvent{Kind: ReceiptEventAck, By: "other-c", Now: t0})
	assertBoardErrCode(t, err, CodeMsgNotRecipient)

	parentBroadcast, _ := NewMessageSM("MSG-22", "sender-a", "", nil)
	rBcast, _ := NewReceiptSM("MSG-22", "other-c")
	res, err := rBcast.Transition(&parentBroadcast, ReceiptEvent{Kind: ReceiptEventAck, By: "other-c", Reason: "got it", Now: t0})
	if err != nil || !res.Changed || res.Current != ReceiptStateAcked {
		t.Fatalf("broadcast receipt failed: %+v err=%v", res, err)
	}
	if err := rBcast.AttachSeq(43); err != nil {
		t.Fatalf("AttachSeq: %v", err)
	}
	wire := rBcast.Receipt()
	if wire.MsgID != "MSG-22" || wire.Seq != 43 || wire.By != "other-c" || wire.State != ReceiptStateAcked || wire.Reason != "got it" {
		t.Fatalf("unexpected wire Receipt: %+v", wire)
	}

	// Guard 4: Reason rules.
	rReason, _ := NewReceiptSM("MSG-21", "recip-b")
	_, err = rReason.Transition(&parentDirect, ReceiptEvent{Kind: ReceiptEventMarkSeen, By: "recip-b", Reason: "nope", Now: t0})
	assertBoardErrCode(t, err, CodeMsgInvalid)
	_, err = rReason.Transition(&parentDirect, ReceiptEvent{Kind: ReceiptEventNack, By: "recip-b", Reason: "   ", Now: t0})
	assertBoardErrCode(t, err, CodeMsgReasonRequired)
	_, err = rReason.Transition(&parentDirect, ReceiptEvent{Kind: ReceiptEventAck, By: "recip-b", Reason: strings.Repeat("x", MaxMsgReasonBytes+1), Now: t0})
	assertBoardErrCode(t, err, CodeMsgTooLarge)

	// Zero-clock smuggling refused when parent has expires_at.
	expFuture := t0.Add(time.Hour)
	parentExp, _ := NewMessageSM("MSG-23", "sender-a", "recip-b", &expFuture)
	rExp, _ := NewReceiptSM("MSG-23", "recip-b")
	_, err = rExp.Transition(&parentExp, ReceiptEvent{Kind: ReceiptEventAck, By: "recip-b"})
	assertBoardErrCode(t, err, CodeMsgInvalid)
}

// --- SM-5: CursorSM Exhaustive Matrix & Crash-Recovery Tests ---

func TestCursorSM_Matrix(t *testing.T) {
	log, err := RestoreBoardLogSM(20, 0)
	if err != nil {
		t.Fatalf("RestoreBoardLogSM: %v", err)
	}

	makeCursor := func(t *testing.T, state CursorState, c, d int64) CursorSM {
		t.Helper()
		sm, err := RestoreCursorSM("agent-a", state, c, d)
		if err != nil {
			t.Fatalf("RestoreCursorSM(%s,%d,%d): %v", state, c, d, err)
		}
		return sm
	}

	type opKind string
	const (
		opDeliver          opKind = "deliver"
		opCommit           opKind = "commit"
		opDeliverAndCommit opKind = "deliver_and_commit"
		opReset            opKind = "reset"
	)

	cases := []struct {
		name        string
		startState  CursorState
		startC      int64
		startD      int64
		op          opKind
		seq         int64
		wantState   CursorState
		wantC       int64
		wantD       int64
		wantChanged bool
		wantErr     string
	}{
		// From Uninitialized
		{"Uninit + Deliver(0) -> Clean(0)", CursorStateUninitialized, 0, 0, opDeliver, 0, CursorStateClean, 0, 0, true, ""},
		{"Uninit + Deliver(5) -> Pending(0,5)", CursorStateUninitialized, 0, 0, opDeliver, 5, CursorStatePending, 0, 5, true, ""},
		{"Uninit + Commit(5) -> Clean(5)", CursorStateUninitialized, 0, 0, opCommit, 5, CursorStateClean, 5, 5, true, ""},
		{"Uninit + DeliverAndCommit(5) -> Clean(5)", CursorStateUninitialized, 0, 0, opDeliverAndCommit, 5, CursorStateClean, 5, 5, true, ""},
		{"Uninit + Reset(5) -> Clean(5)", CursorStateUninitialized, 0, 0, opReset, 5, CursorStateClean, 5, 5, true, ""},
		{"Uninit + Deliver(21) -> E_MSG_CURSOR_AHEAD", CursorStateUninitialized, 0, 0, opDeliver, 21, CursorStateUninitialized, 0, 0, false, CodeMsgCursorAhead},
		{"Uninit + Commit(-1) -> E_MSG_INVALID", CursorStateUninitialized, 0, 0, opCommit, -1, CursorStateUninitialized, 0, 0, false, CodeMsgInvalid},

		// From Clean(5)
		{"Clean(5) + Deliver(3) -> Clean(5) no-op", CursorStateClean, 5, 5, opDeliver, 3, CursorStateClean, 5, 5, false, ""},
		{"Clean(5) + Deliver(5) -> Clean(5) no-op", CursorStateClean, 5, 5, opDeliver, 5, CursorStateClean, 5, 5, false, ""},
		{"Clean(5) + Deliver(10) -> Pending(5,10)", CursorStateClean, 5, 5, opDeliver, 10, CursorStatePending, 5, 10, true, ""},
		{"Clean(5) + Commit(4) -> E_MSG_CURSOR_REGRESSION", CursorStateClean, 5, 5, opCommit, 4, CursorStateClean, 5, 5, false, CodeMsgCursorRegression},
		{"Clean(5) + Commit(5) -> Clean(5) no-op", CursorStateClean, 5, 5, opCommit, 5, CursorStateClean, 5, 5, false, ""},
		{"Clean(5) + Commit(12) -> Clean(12)", CursorStateClean, 5, 5, opCommit, 12, CursorStateClean, 12, 12, true, ""},
		{"Clean(5) + Commit(21) -> E_MSG_CURSOR_AHEAD", CursorStateClean, 5, 5, opCommit, 21, CursorStateClean, 5, 5, false, CodeMsgCursorAhead},
		{"Clean(5) + DeliverAndCommit(4) -> E_MSG_CURSOR_REGRESSION", CursorStateClean, 5, 5, opDeliverAndCommit, 4, CursorStateClean, 5, 5, false, CodeMsgCursorRegression},
		{"Clean(5) + DeliverAndCommit(5) -> Clean(5) no-op", CursorStateClean, 5, 5, opDeliverAndCommit, 5, CursorStateClean, 5, 5, false, ""},
		{"Clean(5) + DeliverAndCommit(12) -> Clean(12)", CursorStateClean, 5, 5, opDeliverAndCommit, 12, CursorStateClean, 12, 12, true, ""},
		{"Clean(5) + Reset(2) -> Clean(2) (allowed rewind)", CursorStateClean, 5, 5, opReset, 2, CursorStateClean, 2, 2, true, ""},
		{"Clean(5) + Reset(5) -> Clean(5) no-op", CursorStateClean, 5, 5, opReset, 5, CursorStateClean, 5, 5, false, ""},
		{"Clean(5) + Reset(21) -> E_MSG_CURSOR_AHEAD", CursorStateClean, 5, 5, opReset, 21, CursorStateClean, 5, 5, false, CodeMsgCursorAhead},

		// From Pending(5, 10)
		{"Pending(5,10) + Deliver(8) -> Pending(5,10) no-op", CursorStatePending, 5, 10, opDeliver, 8, CursorStatePending, 5, 10, false, ""},
		{"Pending(5,10) + Deliver(10) -> Pending(5,10) no-op", CursorStatePending, 5, 10, opDeliver, 10, CursorStatePending, 5, 10, false, ""},
		{"Pending(5,10) + Deliver(15) -> Pending(5,15)", CursorStatePending, 5, 10, opDeliver, 15, CursorStatePending, 5, 15, true, ""},
		{"Pending(5,10) + Commit(4) -> E_MSG_CURSOR_REGRESSION", CursorStatePending, 5, 10, opCommit, 4, CursorStatePending, 5, 10, false, CodeMsgCursorRegression},
		{"Pending(5,10) + Commit(5) -> Pending(5,10) no-op", CursorStatePending, 5, 10, opCommit, 5, CursorStatePending, 5, 10, false, ""},
		{"Pending(5,10) + Commit(8) -> Pending(8,10) partial commit", CursorStatePending, 5, 10, opCommit, 8, CursorStatePending, 8, 10, true, ""},
		{"Pending(5,10) + Commit(10) -> Clean(10)", CursorStatePending, 5, 10, opCommit, 10, CursorStateClean, 10, 10, true, ""},
		{"Pending(5,10) + Commit(14) -> Clean(14)", CursorStatePending, 5, 10, opCommit, 14, CursorStateClean, 14, 14, true, ""},
		{"Pending(5,10) + Commit(21) -> E_MSG_CURSOR_AHEAD", CursorStatePending, 5, 10, opCommit, 21, CursorStatePending, 5, 10, false, CodeMsgCursorAhead},
		{"Pending(5,10) + DeliverAndCommit(4) -> E_MSG_CURSOR_REGRESSION", CursorStatePending, 5, 10, opDeliverAndCommit, 4, CursorStatePending, 5, 10, false, CodeMsgCursorRegression},
		{"Pending(5,10) + DeliverAndCommit(7) -> Clean(10) max(d0,d)", CursorStatePending, 5, 10, opDeliverAndCommit, 7, CursorStateClean, 10, 10, true, ""},
		{"Pending(5,10) + DeliverAndCommit(14) -> Clean(14) max(d0,d)", CursorStatePending, 5, 10, opDeliverAndCommit, 14, CursorStateClean, 14, 14, true, ""},
		{"Pending(5,10) + Reset(0) -> Clean(0)", CursorStatePending, 5, 10, opReset, 0, CursorStateClean, 0, 0, true, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sm := makeCursor(t, tc.startState, tc.startC, tc.startD)
			var (
				res CursorTransitionResult
				err error
			)
			switch tc.op {
			case opDeliver:
				res, err = sm.Deliver(tc.seq, &log)
			case opCommit:
				res, err = sm.Commit(tc.seq, &log)
			case opDeliverAndCommit:
				res, err = sm.DeliverAndCommit(tc.seq, &log)
			case opReset:
				res, err = sm.Reset(tc.seq, &log)
			}
			if tc.wantErr != "" {
				assertBoardErrCode(t, err, tc.wantErr)
				if sm.State() != tc.wantState || sm.CommittedSeq() != tc.wantC || sm.DeliveredSeq() != tc.wantD {
					t.Fatalf("failed op mutated cursor: (%q,%d,%d)", sm.State(), sm.CommittedSeq(), sm.DeliveredSeq())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Current != tc.wantState || sm.State() != tc.wantState ||
				sm.CommittedSeq() != tc.wantC || sm.DeliveredSeq() != tc.wantD ||
				res.Changed != tc.wantChanged {
				t.Fatalf("got (%q,%d,%d,changed=%v), want (%q,%d,%d,changed=%v)",
					sm.State(), sm.CommittedSeq(), sm.DeliveredSeq(), res.Changed,
					tc.wantState, tc.wantC, tc.wantD, tc.wantChanged)
			}
		})
	}

	// Crash-redelivery invariant: Pending(5, 10) restarts polling from 5.
	pending := makeCursor(t, CursorStatePending, 5, 10)
	if pending.EffectiveSince() != 5 {
		t.Fatalf("Pending(5,10).EffectiveSince() = %d, want 5", pending.EffectiveSince())
	}

	// RestoreCursorSM enforces strict invariants.
	assertBoardErrCode(t, func() error { _, e := RestoreCursorSM("agent-a", CursorStateUninitialized, 1, 1); return e }(), CodeMsgInvalid)
	assertBoardErrCode(t, func() error { _, e := RestoreCursorSM("agent-a", CursorStateClean, 5, 6); return e }(), CodeMsgInvalid)
	assertBoardErrCode(t, func() error { _, e := RestoreCursorSM("agent-a", CursorStatePending, 5, 5); return e }(), CodeMsgInvalid)
	assertBoardErrCode(t, func() error { _, e := RestoreCursorSM("agent-a", CursorStatePending, 6, 5); return e }(), CodeMsgInvalid)
}

// --- SM-6: SubscriptionSM Lifecycle & Declarative Match Tests ---

func TestSubscriptionSM(t *testing.T) {
	sm, err := NewSubscriptionSM("agent-b")
	if err != nil {
		t.Fatalf("NewSubscriptionSM: %v", err)
	}
	if sm.State() != SubscriptionStateAbsent || sm.Active() {
		t.Fatalf("initial state = %q, active=%v", sm.State(), sm.Active())
	}
	// Unsubscribing without ever subscribing is a choice too, and is kept.
	fresh := sm
	if !fresh.Unsubscribe() || fresh.State() != SubscriptionStateOff || fresh.Unsubscribe() {
		t.Fatalf("Absent.Unsubscribe() did not go to Off exactly once: %q", fresh.State())
	}

	directToB := Message{ID: "MSG-1", From: "agent-a", To: "agent-b", Project: "other", Channel: "misc", Kind: MessageKindRequest}
	directToC := Message{ID: "MSG-2", From: "agent-a", To: "agent-c", Project: "aira", Channel: "fetching", Ticket: "AIRA-1", Kind: MessageKindBlocker}
	ownPost := Message{ID: "MSG-3", From: "agent-b", To: "agent-b", Project: "aira", Channel: "fetching", Kind: MessageKindFYI}
	ownBroadcast := Message{ID: "MSG-4", From: "agent-b", Project: "aira", Channel: "fetching", Kind: MessageKindFYI}
	bcastMatch := Message{ID: "MSG-5", From: "agent-a", Project: "aira", Channel: "fetching", Ticket: "AIRA-1", Kind: MessageKindBlocker}
	bcastWrongChan := Message{ID: "MSG-6", From: "agent-a", Project: "aira", Channel: "other", Ticket: "AIRA-1", Kind: MessageKindBlocker}
	bcastWrongKind := Message{ID: "MSG-7", From: "agent-a", Project: "aira", Channel: "fetching", Ticket: "AIRA-1", Kind: MessageKindFYI}

	// Absent defaults: receives direct messages + own receipts, never global broadcasts or own posts.
	if !sm.Matches(directToB, "agent-b") {
		t.Fatalf("Absent should match direct message to agent-b")
	}
	if sm.Matches(directToC, "agent-b") {
		t.Fatalf("Absent must never match direct message to agent-c")
	}
	if sm.Matches(ownPost, "agent-b") || sm.Matches(ownBroadcast, "agent-b") {
		t.Fatalf("must never match self-authored messages")
	}
	if sm.Matches(bcastMatch, "agent-b") {
		t.Fatalf("Absent must not match unsolicited broadcast")
	}
	if !sm.MatchesReceipt("agent-b", "agent-b") || sm.MatchesReceipt("agent-a", "agent-b") {
		t.Fatalf("Absent receipt matching wrong")
	}

	// Subscribe -> Active.
	changed, err := sm.Subscribe(SubscriptionFilters{
		Projects:        []string{"aira", "aira"},
		Channels:        []string{"fetching"},
		Kinds:           []MessageKind{MessageKindBlocker, MessageKindRequest},
		IncludeDirect:   true,
		IncludeReceipts: true,
	})
	if err != nil || !changed || !sm.Active() {
		t.Fatalf("Subscribe failed: changed=%v err=%v active=%v", changed, err, sm.Active())
	}
	// Identical normalized resubscribe is a no-op.
	changed, err = sm.Subscribe(SubscriptionFilters{
		Projects:        []string{"aira"},
		Channels:        []string{"fetching"},
		Kinds:           []MessageKind{MessageKindRequest, MessageKindBlocker},
		IncludeDirect:   true,
		IncludeReceipts: true,
	})
	if err != nil || changed {
		t.Fatalf("identical resubscribe = (%v, %v), want (false, nil)", changed, err)
	}

	// Defensive copy check: mutating returned slice does not mutate sm.
	fcopy := sm.Filters()
	fcopy.Projects[0] = "tampered"
	if sm.Filters().Projects[0] != "aira" {
		t.Fatalf("Filters() leaked mutable slice")
	}

	// Active matching.
	if !sm.Matches(directToB, "agent-b") {
		t.Fatalf("Active(IncludeDirect=true) should match directToB")
	}
	if sm.Matches(directToC, "agent-b") {
		t.Fatalf("Active must never match direct message addressed to agent-c")
	}
	if !sm.Matches(bcastMatch, "agent-b") {
		t.Fatalf("Active should match bcastMatch")
	}
	if sm.Matches(bcastWrongChan, "agent-b") {
		t.Fatalf("Active should reject wrong channel")
	}
	if sm.Matches(bcastWrongKind, "agent-b") {
		t.Fatalf("Active should reject wrong kind")
	}

	// Disable IncludeDirect and IncludeReceipts.
	changed, err = sm.Subscribe(SubscriptionFilters{
		Projects:        []string{"aira"},
		IncludeDirect:   false,
		IncludeReceipts: false,
	})
	if err != nil || !changed {
		t.Fatalf("Subscribe update failed: changed=%v err=%v", changed, err)
	}
	if sm.Matches(directToB, "agent-b") {
		t.Fatalf("IncludeDirect=false should exclude directToB")
	}
	if sm.MatchesReceipt("agent-b", "agent-b") {
		t.Fatalf("IncludeReceipts=false should exclude receipts")
	}
	if !sm.Matches(bcastWrongChan, "agent-b") {
		t.Fatalf("project-only filter should match any channel in project aira")
	}

	// Ad-hoc filter evaluation does not mutate SubscriptionSM.
	adhoc := SubscriptionFilters{Tickets: []string{"AIRA-1"}, IncludeDirect: true, IncludeReceipts: true}
	if !MatchMessageWithFilters(adhoc, directToB, "agent-b") || !MatchMessageWithFilters(adhoc, bcastMatch, "agent-b") {
		t.Fatalf("ad-hoc filter evaluation failed")
	}
	if sm.Filters().IncludeDirect {
		t.Fatalf("ad-hoc evaluation mutated saved SubscriptionSM")
	}

	// Invalid filter rejected without mutating sm.
	_, err = sm.Subscribe(SubscriptionFilters{Kinds: []MessageKind{"bogus"}})
	assertBoardErrCode(t, err, CodeMsgInvalid)
	if !sm.Active() || len(sm.Filters().Projects) != 1 {
		t.Fatalf("failed Subscribe mutated SubscriptionSM")
	}

	// Unsubscribe -> Off.
	if !sm.Unsubscribe() || sm.Active() || sm.State() != SubscriptionStateOff {
		t.Fatalf("Unsubscribe failed: state=%q", sm.State())
	}
	if sm.Matches(bcastMatch, "agent-b") {
		t.Fatalf("after Unsubscribe, broadcasts must no longer match")
	}
}

func TestBoardRound2Regressions(t *testing.T) {
	// P2-4 & P1-1: PollInput refuses --peek --commit and --auto-commit with scoped views.
	seq := int64(3)
	filters := DefaultSubscriptionFilters()
	assertBoardErrCode(t, (PollInput{Agent: "a", Peek: true, CommitSeq: &seq}).Validate(), CodeMsgInvalid)
	assertBoardErrCode(t, (PollInput{Agent: "a", AutoCommit: true, Filters: &filters}).Validate(), CodeMsgInvalid)
	assertBoardErrCode(t, (PollInput{Agent: "a", AutoCommit: true, ReceiptsFor: "MSG-1"}).Validate(), CodeMsgInvalid)
	assertBoardErrCode(t, (PollInput{Agent: "a", AutoCommit: true, Since: &seq}).Validate(), CodeMsgInvalid)

	// P3: TTLSeconds duration overflow refused.
	_, err := (PostInput{From: "a", To: "b", Body: "hi", TTLSeconds: (1 << 62)}).Normalised()
	assertBoardErrCode(t, err, CodeMsgInvalid)

	// P3: MessageSM.Transition(Redact) requires non-zero Now when expires_at is set and clears closed metadata.
	t0 := time.Date(2026, 12, 22, 22, 0, 0, 0, time.UTC)
	exp := t0.Add(time.Hour)
	sm, err := NewMessageSM("MSG-9", "a", "", &exp)
	if err != nil {
		t.Fatal(err)
	}
	_, err = sm.Transition(MessageEvent{Kind: MessageEventRedact, By: "a"})
	assertBoardErrCode(t, err, CodeMsgInvalid)
	if _, err := sm.Transition(MessageEvent{Kind: MessageEventClose, By: "a", Now: t0}); err != nil {
		t.Fatal(err)
	}
	if sm.ClosedBy() != "a" || sm.ClosedAt() == nil {
		t.Fatalf("expected closed metadata before redact")
	}
	if _, err := sm.Transition(MessageEvent{Kind: MessageEventRedact, By: "a", Now: t0.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if sm.ClosedBy() != "" || sm.ClosedAt() != nil {
		t.Fatalf("redact should clear closed metadata, got by=%q at=%v", sm.ClosedBy(), sm.ClosedAt())
	}
}
