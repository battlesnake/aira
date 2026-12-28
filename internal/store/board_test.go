package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/domain"
)

func openBoardTestDB(t *testing.T) *DB {
	t.Helper()
	base := t.TempDir()
	db, err := OpenDB(filepath.Join(base, "state.db"), filepath.Join(base, "registry.jsonl"))
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func int64Ptr(v int64) *int64 { return &v }

func TestBoardSchemaFresh(t *testing.T) {
	base := t.TempDir()
	dbPath := filepath.Join(base, "state.db")
	regPath := filepath.Join(base, "registry.jsonl")

	db, err := OpenDB(dbPath, regPath)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer db.Close()

	var ver int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil || ver != stateSchemaVersion {
		t.Fatalf("user_version = %d (err=%v), want %d", ver, err, stateSchemaVersion)
	}

	wantTables := []string{
		"board_meta",
		"board_messages",
		"board_idempotency",
		"board_receipts",
		"board_cursors",
		"board_subscriptions",
		"board_events",
		"board_contacts",
	}
	for _, tbl := range wantTables {
		var n int
		if err := db.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&n); err != nil || n != 1 {
			t.Fatalf("missing table %s (n=%d, err=%v)", tbl, n, err)
		}
	}

	wantIndexes := []string{
		"idx_board_messages_seq",
		"idx_board_messages_ticket_seq",
		"idx_board_messages_project_channel_seq",
		"idx_board_messages_to_seq",
		"idx_board_messages_from_seq",
		"idx_board_receipts_seq",
	}
	for _, idx := range wantIndexes {
		var n int
		if err := db.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&n); err != nil || n != 1 {
			t.Fatalf("missing index %s (n=%d, err=%v)", idx, n, err)
		}
	}

	// Verify board_meta seed rows.
	wantMeta := map[string]int64{
		"next_seq":     0,
		"floor_seq":    0,
		"next_msg_num": 1,
	}
	for k, want := range wantMeta {
		var got int64
		if err := db.db.QueryRow(`SELECT int_val FROM board_meta WHERE key = ?`, k).Scan(&got); err != nil || got != want {
			t.Fatalf("board_meta[%q] = %d (err=%v), want %d", k, got, err, want)
		}
	}
}

func TestBoardSchemaUpgradeV2ToV3PreservesExistingData(t *testing.T) {
	base := t.TempDir()
	dbPath := filepath.Join(base, "state.db")
	regPath := filepath.Join(base, "registry.jsonl")

	// Build a genuine v2 state.db with existing project, ticket, rant, and held lease rows.
	v2Conn, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range stateSchemaDDL() {
		if _, err := v2Conn.Exec(stmt); err != nil {
			t.Fatalf("v2 DDL: %v", err)
		}
	}
	if _, err := v2Conn.Exec(`INSERT INTO projects(project_id, slug, common_dir, config_digest, created_at) VALUES('p1', 'aira', '/tmp/aira/.git', 'dig1', '2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := v2Conn.Exec(`INSERT INTO worktrees(project_id, worktree_id, root, active, updated_at) VALUES('p1', 'wt1', '/tmp/aira', 1, '2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := v2Conn.Exec(`INSERT INTO tickets(project_id, worktree_id, id, path, digest, status, hold, title, kind, severity) VALUES('p1', 'wt1', 'AIRA-42', '.aira/tickets/AIRA-42.md', 'tdig', 'in_progress', 0, 'Existing v2 ticket', 'task', 'medium')`); err != nil {
		t.Fatal(err)
	}
	if _, err := v2Conn.Exec(`INSERT INTO rants(project_id, id, body, severity, actor, received_at, seq) VALUES('p1', 'RANT-1', 'existing v2 rant', 'papercut', 'agent-a', '2026-12-01T00:00:00Z', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := v2Conn.Exec(`INSERT INTO project_counters(project_id, kind, next_number, next_seq) VALUES('p1', 'rant', 2, 2)`); err != nil {
		t.Fatal(err)
	}
	tokenHash := strings.Repeat("a", 43)
	if _, err := v2Conn.Exec(`INSERT INTO leases(project_id, ticket_id, state, generation, holder_token_hash, boot_id, last_heartbeat_mono_ns, ttl_ns, actor, worktree_id) VALUES('p1', 'AIRA-42', 'held', 3, ?, 'boot-v2', 1000000, 900000000000, 'agent-a', 'wt1')`, tokenHash); err != nil {
		t.Fatal(err)
	}
	if _, err := v2Conn.Exec(`PRAGMA user_version = 2`); err != nil {
		t.Fatal(err)
	}
	if err := v2Conn.Close(); err != nil {
		t.Fatal(err)
	}

	// Open with v3 store -> additive upgrade.
	db, err := OpenDB(dbPath, regPath)
	if err != nil {
		t.Fatalf("OpenDB v2->v3 upgrade: %v", err)
	}
	defer db.Close()

	var ver int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil || ver != stateSchemaVersion {
		t.Fatalf("upgraded user_version = %d (err=%v), want %d", ver, err, stateSchemaVersion)
	}

	// Verify all existing v2 rows survived untouched.
	var title string
	if err := db.db.QueryRow(`SELECT title FROM tickets WHERE project_id='p1' AND id='AIRA-42'`).Scan(&title); err != nil || title != "Existing v2 ticket" {
		t.Fatalf("v2 ticket = %q (err=%v), want Existing v2 ticket", title, err)
	}
	var rantBody string
	if err := db.db.QueryRow(`SELECT body FROM rants WHERE project_id='p1' AND id='RANT-1'`).Scan(&rantBody); err != nil || rantBody != "existing v2 rant" {
		t.Fatalf("v2 rant = %q (err=%v), want existing v2 rant", rantBody, err)
	}
	var leaseState, leaseActor string
	var leaseGen int
	if err := db.db.QueryRow(`SELECT state, generation, actor FROM leases WHERE project_id='p1' AND ticket_id='AIRA-42'`).Scan(&leaseState, &leaseGen, &leaseActor); err != nil || leaseState != "held" || leaseGen != 3 || leaseActor != "agent-a" {
		t.Fatalf("v2 lease = (%q, %d, %q, err=%v), want (held, 3, agent-a)", leaseState, leaseGen, leaseActor, err)
	}

	// Verify board writes work immediately on the upgraded DB.
	ctx := context.Background()
	posted, err := db.PostMessage(ctx, domain.PostInput{
		From:    "agent-a",
		To:      "agent-b",
		Ticket:  "AIRA-42",
		Project: "aira",
		Kind:    domain.MessageKindHandoff,
		Body:    "Upgraded to v3 cleanly",
	})
	if err != nil {
		t.Fatalf("PostMessage on upgraded DB: %v", err)
	}
	if posted.Message.ID != "MSG-1" || posted.Message.Seq != 1 {
		t.Fatalf("posted = %+v, want MSG-1 seq 1", posted.Message)
	}
	sum, err := db.TicketThreadSummary(ctx, "AIRA-42")
	if err != nil || sum.Total != 1 || sum.Open != 1 || sum.Unacked != 1 {
		t.Fatalf("TicketThreadSummary = %+v (err=%v)", sum, err)
	}
}

func TestBoardPostIdempotencyLifecycleAndExpiry(t *testing.T) {
	db := openBoardTestDB(t)
	ctx := context.Background()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	db.SetBoardClock(func() time.Time { return now })

	// 1. Post with idempotency key, refs (unsorted + duplicate), and TTL.
	in := domain.PostInput{
		From:           "gemini.aira",
		To:             "claude.fee",
		Project:        "aira",
		Channel:        "handoff",
		Ticket:         "FAST-42",
		Kind:           domain.MessageKindHandoff,
		Refs:           []string{"PR-99", "MSG-1", "PR-99"},
		Body:           "Parser fix merged; ready for integration.",
		TTLSeconds:     60,
		IdempotencyKey: "handoff-fast-42-v1",
	}
	r1, err := db.PostMessage(ctx, in)
	if err != nil {
		t.Fatalf("PostMessage 1: %v", err)
	}
	if r1.Idempotent || r1.Message.ID != "MSG-1" || r1.Message.Seq != 1 {
		t.Fatalf("r1 = %+v", r1)
	}
	if len(r1.Message.Refs) != 2 || r1.Message.Refs[0] != "MSG-1" || r1.Message.Refs[1] != "PR-99" {
		t.Fatalf("refs = %v, want [MSG-1 PR-99]", r1.Message.Refs)
	}
	if r1.Message.State != domain.MessageStateOpen {
		t.Fatalf("state = %q, want open", r1.Message.State)
	}

	// 2. Retry after 5s with identical TTLSeconds -> idempotent replay, zero new seq!
	now = now.Add(5 * time.Second)
	r2, err := db.PostMessage(ctx, in)
	if err != nil {
		t.Fatalf("PostMessage replay: %v", err)
	}
	if !r2.Idempotent || r2.Message.ID != "MSG-1" || r2.Message.Seq != 1 {
		t.Fatalf("replay = %+v, want idempotent MSG-1 seq 1", r2)
	}
	var eventCount int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM board_events`).Scan(&eventCount); err != nil || eventCount != 1 {
		t.Fatalf("eventCount after replay = %d (err=%v), want 1", eventCount, err)
	}

	// 3. Same idempotency key with different body -> E_MSG_IDEMPOTENCY_CONFLICT.
	conflictIn := in
	conflictIn.Body = "Different body"
	if _, err := db.PostMessage(ctx, conflictIn); domain.BoardErrorCode(err) != domain.CodeMsgIdempotencyConflict {
		t.Fatalf("conflict err = %v, want %s", err, domain.CodeMsgIdempotencyConflict)
	}

	// 4. Advance clock past 60s TTL -> deterministic expiry resolution & materialization.
	now = now.Add(60 * time.Second) // t = +65s > +60s
	got, err := db.GetMessage(ctx, "MSG-1", true)
	if err != nil {
		t.Fatalf("GetMessage expired: %v", err)
	}
	if got.State != domain.MessageStateExpired {
		t.Fatalf("GetMessage resolved state = %q, want expired", got.State)
	}
	// ListMessages(open) must NOT include expired; ListMessages(expired) MUST include it.
	openMsgs, err := db.ListMessages(ctx, domain.ListMessagesInput{State: "open"})
	if err != nil || len(openMsgs) != 0 {
		t.Fatalf("ListMessages(open) = %d (err=%v), want 0", len(openMsgs), err)
	}
	expMsgs, err := db.ListMessages(ctx, domain.ListMessagesInput{State: "expired"})
	if err != nil || len(expMsgs) != 1 || expMsgs[0].ID != "MSG-1" {
		t.Fatalf("ListMessages(expired) = %+v (err=%v), want [MSG-1]", expMsgs, err)
	}

	// Receipt on expired message fails E_MSG_EXPIRED and materializes state='expired' in DB.
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{
		MsgID: "MSG-1",
		By:    "claude.fee",
		State: domain.ReceiptStateAcked,
	}); domain.BoardErrorCode(err) != domain.CodeMsgExpired {
		t.Fatalf("RecordReceipt on expired err = %v, want %s", err, domain.CodeMsgExpired)
	}
	var rawState string
	if err := db.db.QueryRow(`SELECT state FROM board_messages WHERE id = 'MSG-1'`).Scan(&rawState); err != nil || rawState != "expired" {
		t.Fatalf("materialized board_messages.state = %q (err=%v), want expired", rawState, err)
	}

	// Close on expired message fails E_MSG_TRANSITION_INVALID.
	if _, err := db.CloseMessage(ctx, domain.CloseInput{MsgID: "MSG-1", By: "gemini.aira"}); domain.BoardErrorCode(err) != domain.CodeMsgTransitionInvalid {
		t.Fatalf("CloseMessage on expired err = %v, want %s", err, domain.CodeMsgTransitionInvalid)
	}

	// Redact on expired message succeeds and scrubs body.
	red, err := db.RedactMessage(ctx, domain.RedactInput{MsgID: "MSG-1", By: "gemini.aira"})
	if err != nil || red.Idempotent || red.Message.State != domain.MessageStateRedacted || red.Message.Body != domain.RedactedMsgBody {
		t.Fatalf("RedactMessage(expired) = %+v (err=%v)", red, err)
	}
	// Repeat redact is idempotent (no new seq).
	var nextSeqBefore int64
	_ = db.db.QueryRow(`SELECT int_val FROM board_meta WHERE key='next_seq'`).Scan(&nextSeqBefore)
	red2, err := db.RedactMessage(ctx, domain.RedactInput{MsgID: "MSG-1", By: "claude.fee"})
	if err != nil || !red2.Idempotent {
		t.Fatalf("RedactMessage repeat = %+v (err=%v), want idempotent", red2, err)
	}
	var nextSeqAfter int64
	_ = db.db.QueryRow(`SELECT int_val FROM board_meta WHERE key='next_seq'`).Scan(&nextSeqAfter)
	if nextSeqAfter != nextSeqBefore {
		t.Fatalf("idempotent redact allocated seq %d -> %d", nextSeqBefore, nextSeqAfter)
	}

	// 5. CloseMessage guards: non-sender refused without --force, allowed with --force; idempotent repeat.
	m2, err := db.PostMessage(ctx, domain.PostInput{
		From: "agent-a",
		To:   "agent-b",
		Body: strings.Repeat("x", 700), // > 512 bytes for preview check
	})
	if err != nil {
		t.Fatal(err)
	}
	// Verify preview truncation when full=false vs full=true.
	preview, err := db.GetMessage(ctx, m2.Message.ID, false)
	if err != nil || !preview.BodyTruncated || preview.BodyBytes != 700 || len(preview.Body) > domain.MsgBodyPreviewBytes {
		t.Fatalf("preview = truncated:%v bytes:%d len:%d err:%v", preview.BodyTruncated, preview.BodyBytes, len(preview.Body), err)
	}
	fullMsg, err := db.GetMessage(ctx, m2.Message.ID, true)
	if err != nil || fullMsg.BodyTruncated || len(fullMsg.Body) != 700 {
		t.Fatalf("fullMsg = truncated:%v len:%d err:%v", fullMsg.BodyTruncated, len(fullMsg.Body), err)
	}

	if _, err := db.CloseMessage(ctx, domain.CloseInput{MsgID: m2.Message.ID, By: "agent-b"}); domain.BoardErrorCode(err) != domain.CodeMsgTransitionInvalid {
		t.Fatalf("non-sender close without force err = %v, want %s", err, domain.CodeMsgTransitionInvalid)
	}
	closed, err := db.CloseMessage(ctx, domain.CloseInput{MsgID: m2.Message.ID, By: "agent-b", Force: true})
	if err != nil || closed.Idempotent || closed.Message.State != domain.MessageStateClosed || closed.Message.ClosedBy != "agent-b" {
		t.Fatalf("force close = %+v (err=%v)", closed, err)
	}
	closedAgain, err := db.CloseMessage(ctx, domain.CloseInput{MsgID: m2.Message.ID, By: "agent-a"})
	if err != nil || !closedAgain.Idempotent {
		t.Fatalf("repeat close = %+v (err=%v), want idempotent", closedAgain, err)
	}
	// Receipt on closed message fails E_MSG_CLOSED.
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: m2.Message.ID, By: "agent-b", State: domain.ReceiptStateAcked}); domain.BoardErrorCode(err) != domain.CodeMsgClosed {
		t.Fatalf("receipt on closed err = %v, want %s", err, domain.CodeMsgClosed)
	}
}

func TestBoardReceiptsGuardsTransitionsAndDeduplication(t *testing.T) {
	db := openBoardTestDB(t)
	ctx := context.Background()

	// Direct message A -> B.
	direct, err := db.PostMessage(ctx, domain.PostInput{
		From: "agent-a",
		To:   "agent-b",
		Body: "Please review PR-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Self-receipt refused.
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: direct.Message.ID, By: "agent-a", State: domain.ReceiptStateAcked}); domain.BoardErrorCode(err) != domain.CodeMsgSelfReceipt {
		t.Fatalf("self receipt err = %v, want %s", err, domain.CodeMsgSelfReceipt)
	}
	// Non-recipient refused.
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: direct.Message.ID, By: "agent-c", State: domain.ReceiptStateAcked}); domain.BoardErrorCode(err) != domain.CodeMsgNotRecipient {
		t.Fatalf("non-recipient err = %v, want %s", err, domain.CodeMsgNotRecipient)
	}
	// Seen with reason refused.
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: direct.Message.ID, By: "agent-b", State: domain.ReceiptStateSeen, Reason: "no"}); domain.BoardErrorCode(err) != domain.CodeMsgInvalid {
		t.Fatalf("seen with reason err = %v, want %s", err, domain.CodeMsgInvalid)
	}
	// Nack without reason refused.
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: direct.Message.ID, By: "agent-b", State: domain.ReceiptStateNacked}); domain.BoardErrorCode(err) != domain.CodeMsgReasonRequired {
		t.Fatalf("nack without reason err = %v, want %s", err, domain.CodeMsgReasonRequired)
	}

	// B transitions: none -> seen -> ack -> done (and verifies idempotency & conflicts).
	rSeen, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: direct.Message.ID, By: "agent-b", State: domain.ReceiptStateSeen})
	if err != nil || rSeen.Idempotent || rSeen.Receipt.State != domain.ReceiptStateSeen {
		t.Fatalf("seen = %+v (err=%v)", rSeen, err)
	}
	rSeen2, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: direct.Message.ID, By: "agent-b", State: domain.ReceiptStateSeen})
	if err != nil || !rSeen2.Idempotent || rSeen2.Receipt.Seq != rSeen.Receipt.Seq {
		t.Fatalf("seen repeat = %+v (err=%v)", rSeen2, err)
	}
	rAck, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: direct.Message.ID, By: "agent-b", State: domain.ReceiptStateAcked, Reason: "on it"})
	if err != nil || rAck.Idempotent || rAck.Receipt.Seq <= rSeen.Receipt.Seq {
		t.Fatalf("ack = %+v (err=%v)", rAck, err)
	}
	// Ack -> seen refused.
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: direct.Message.ID, By: "agent-b", State: domain.ReceiptStateSeen}); domain.BoardErrorCode(err) != domain.CodeMsgTransitionInvalid {
		t.Fatalf("ack->seen err = %v, want %s", err, domain.CodeMsgTransitionInvalid)
	}
	// Ack with different reason refused with E_MSG_RECEIPT_CONFLICT.
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: direct.Message.ID, By: "agent-b", State: domain.ReceiptStateAcked, Reason: "other"}); domain.BoardErrorCode(err) != domain.CodeMsgReceiptConflict {
		t.Fatalf("ack conflict err = %v, want %s", err, domain.CodeMsgReceiptConflict)
	}
	// Ack -> done succeeds.
	rDone, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: direct.Message.ID, By: "agent-b", State: domain.ReceiptStateDone, Reason: "merged"})
	if err != nil || rDone.Idempotent || rDone.Receipt.State != domain.ReceiptStateDone {
		t.Fatalf("done = %+v (err=%v)", rDone, err)
	}
	// Done is terminal: done -> nack refused.
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: direct.Message.ID, By: "agent-b", State: domain.ReceiptStateNacked, Reason: "oops"}); domain.BoardErrorCode(err) != domain.CodeMsgTransitionInvalid {
		t.Fatalf("done->nack err = %v, want %s", err, domain.CodeMsgTransitionInvalid)
	}

	// Sender A polls from 0: must receive ONLY the latest non-superseded receipt (done) ONCE, never inbox.
	pollA, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-a", Peek: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(pollA.Inbox) != 0 {
		t.Fatalf("sender inbox = %+v, want empty", pollA.Inbox)
	}
	if len(pollA.Receipts) != 1 || pollA.Receipts[0].State != domain.ReceiptStateDone || pollA.Receipts[0].Seq != rDone.Receipt.Seq {
		t.Fatalf("sender receipts = %+v, want single done receipt seq=%d", pollA.Receipts, rDone.Receipt.Seq)
	}

	// Broadcast message with independent per-recipient verdicts + mid-flight nack.
	bcast, err := db.PostMessage(ctx, domain.PostInput{
		From:    "agent-a",
		Channel: "fetching",
		Kind:    domain.MessageKindRequest,
		Body:    "Run fetch workers",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: bcast.Message.ID, By: "agent-b", State: domain.ReceiptStateAcked}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: bcast.Message.ID, By: "agent-c", State: domain.ReceiptStateAcked}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: bcast.Message.ID, By: "agent-c", State: domain.ReceiptStateNacked, Reason: "rate limited"}); err != nil {
		t.Fatal(err)
	}
	// Nack is terminal.
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: bcast.Message.ID, By: "agent-c", State: domain.ReceiptStateAcked}); domain.BoardErrorCode(err) != domain.CodeMsgTransitionInvalid {
		t.Fatalf("nack->ack err = %v, want %s", err, domain.CodeMsgTransitionInvalid)
	}

	// GetMessage includes ReceiptSummary AND ReceiptItems; ListMessages includes ReceiptSummary only.
	shown, err := db.GetMessage(ctx, bcast.Message.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if shown.State != domain.MessageStateOpen {
		t.Fatalf("broadcast message state mutated to %q, must stay open", shown.State)
	}
	if shown.Receipts == nil || shown.Receipts.Acked != 1 || shown.Receipts.Nacked != 1 || shown.Receipts.Done != 0 {
		t.Fatalf("shown.Receipts = %+v, want acked=1 nacked=1", shown.Receipts)
	}
	if len(shown.ReceiptItems) != 2 {
		t.Fatalf("shown.ReceiptItems = %+v, want 2", shown.ReceiptItems)
	}

	listed, err := db.ListMessages(ctx, domain.ListMessagesInput{Channel: "fetching"})
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListMessages(fetching) = %+v (err=%v)", listed, err)
	}
	if listed[0].Receipts == nil || listed[0].Receipts.Acked != 1 || listed[0].Receipts.Nacked != 1 {
		t.Fatalf("listed receipts summary = %+v", listed[0].Receipts)
	}
	if len(listed[0].ReceiptItems) != 0 {
		t.Fatalf("listed should omit receipt_items, got %+v", listed[0].ReceiptItems)
	}
}

func TestBoardCursorCrashRedeliveryPollModesAndSubscriptions(t *testing.T) {
	db := openBoardTestDB(t)
	ctx := context.Background()

	// Default subscription (Absent): direct + receipts, zero unsolicited broadcasts.
	sub0, err := db.GetSubscription(ctx, "agent-b")
	if err != nil || sub0.Active || !sub0.Filters.IncludeDirect || !sub0.Filters.IncludeReceipts {
		t.Fatalf("default subscription = %+v (err=%v)", sub0, err)
	}

	mDirect, err := db.PostMessage(ctx, domain.PostInput{From: "agent-a", To: "agent-b", Body: "direct msg 1"})
	if err != nil {
		t.Fatal(err)
	}
	mBcast, err := db.PostMessage(ctx, domain.PostInput{From: "agent-a", Project: "aira", Channel: "dev", Kind: domain.MessageKindFYI, Body: "broadcast 1"})
	if err != nil {
		t.Fatal(err)
	}

	// Peek must not mutate cursor.
	peeked, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", Peek: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(peeked.Inbox) != 1 || peeked.Inbox[0].ID != mDirect.Message.ID {
		t.Fatalf("peek inbox = %+v, want [%s] (no unsolicited broadcast)", peeked.Inbox, mDirect.Message.ID)
	}
	if peeked.CursorState != domain.CursorStateUninitialized {
		t.Fatalf("peek mutated cursor state to %q", peeked.CursorState)
	}

	// Normal poll delivers and transitions Uninitialized -> Pending(0, 2).
	p1, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(p1.Inbox) != 1 || p1.CursorState != domain.CursorStatePending || p1.CommittedSeq != 0 || p1.DeliveredSeq != mBcast.Message.Seq {
		t.Fatalf("p1 = %+v", p1)
	}

	// Simulate crash before commit: next poll with since=auto redelivers from committed_seq=0!
	pCrashRetry, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pCrashRetry.Inbox) != 1 || pCrashRetry.Inbox[0].ID != mDirect.Message.ID {
		t.Fatalf("crash retry did not redeliver %s: %+v", mDirect.Message.ID, pCrashRetry)
	}

	// Commit cursor via inline --commit on next poll -> transitions to Clean(2) and returns compact empty JSON!
	pCommitted, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", CommitSeq: int64Ptr(p1.Cursor)})
	if err != nil {
		t.Fatal(err)
	}
	if len(pCommitted.Inbox) != 0 || len(pCommitted.Receipts) != 0 || pCommitted.Cursor != mBcast.Message.Seq {
		t.Fatalf("pCommitted = %+v", pCommitted)
	}
	rawJSON, err := json.Marshal(pCommitted)
	if err != nil {
		t.Fatal(err)
	}
	wantCompact := fmt.Sprintf(`{"cursor":%d,"inbox":[],"receipts":[]}`, mBcast.Message.Seq)
	if string(rawJSON) != wantCompact {
		t.Fatalf("compact empty poll JSON = %s, want %s", rawJSON, wantCompact)
	}

	// Fail-closed cursor guards.
	if _, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", Since: int64Ptr(999)}); domain.BoardErrorCode(err) != domain.CodeMsgCursorAhead {
		t.Fatalf("since ahead err = %v, want %s", err, domain.CodeMsgCursorAhead)
	}
	if _, err := db.CommitCursor(ctx, domain.CommitCursorInput{Agent: "agent-b", Seq: 999}); domain.BoardErrorCode(err) != domain.CodeMsgCursorAhead {
		t.Fatalf("commit ahead err = %v, want %s", err, domain.CodeMsgCursorAhead)
	}
	if _, err := db.CommitCursor(ctx, domain.CommitCursorInput{Agent: "agent-b", Seq: 1}); domain.BoardErrorCode(err) != domain.CodeMsgCursorRegression {
		t.Fatalf("commit regression err = %v, want %s", err, domain.CodeMsgCursorRegression)
	}

	// Reset cursor rewinds cleanly to 0.
	resetRes, err := db.CommitCursor(ctx, domain.CommitCursorInput{Agent: "agent-b", Seq: 0, Reset: true})
	if err != nil || resetRes.State != domain.CursorStateClean || resetRes.CommittedSeq != 0 || resetRes.DeliveredSeq != 0 {
		t.Fatalf("reset = %+v (err=%v)", resetRes, err)
	}

	// Subscribe to channel=dev (broadcasts) + ad-hoc override without mutating saved subscription.
	subRec, err := db.Subscribe(ctx, domain.SubscribeInput{
		Agent: "agent-b",
		Filters: domain.SubscriptionFilters{
			Channels:        []string{"dev"},
			IncludeDirect:   true,
			IncludeReceipts: true,
		},
	})
	if err != nil || !subRec.Active || len(subRec.Filters.Channels) != 1 || subRec.Filters.Channels[0] != "dev" {
		t.Fatalf("Subscribe = %+v (err=%v)", subRec, err)
	}

	// Ad-hoc filter override for channel=other returns 0 items and must NOT commit cursor past unread messages!
	adhoc, err := db.PollBoard(ctx, domain.PollInput{
		Agent:   "agent-b",
		Filters: &domain.SubscriptionFilters{Channels: []string{"other"}},
	})
	if err != nil || len(adhoc.Inbox) != 0 {
		t.Fatalf("adhoc = %+v (err=%v)", adhoc, err)
	}

	// Now normal auto poll sees BOTH mDirect and mBcast with auto-commit + limit pagination.
	page1, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", Limit: 1, AutoCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(page1.Inbox) != 1 || page1.Inbox[0].ID != mDirect.Message.ID || !page1.HasMore || page1.CursorState != domain.CursorStateClean {
		t.Fatalf("page1 = %+v", page1)
	}
	page2, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", Limit: 1, AutoCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Inbox) != 1 || page2.Inbox[0].ID != mBcast.Message.ID || page2.HasMore {
		t.Fatalf("page2 = %+v", page2)
	}

	// Close mDirect -> agent-b observes msg_closed cancellation event on next poll!
	if _, err := db.CloseMessage(ctx, domain.CloseInput{MsgID: mDirect.Message.ID, By: "agent-a"}); err != nil {
		t.Fatal(err)
	}
	pClose, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", AutoCommit: true})
	if err != nil || len(pClose.Inbox) != 1 || pClose.Inbox[0].ID != mDirect.Message.ID || pClose.Inbox[0].State != domain.MessageStateClosed {
		t.Fatalf("close observation = %+v (err=%v)", pClose, err)
	}

	// ReceiptsFor isolates receipts for a single message and suppresses unrelated inbox.
	mA1, err := db.PostMessage(ctx, domain.PostInput{From: "agent-a", To: "agent-b", Body: "for receipt 1"})
	if err != nil {
		t.Fatal(err)
	}
	mA2, err := db.PostMessage(ctx, domain.PostInput{From: "agent-a", To: "agent-b", Body: "for receipt 2"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.PostMessage(ctx, domain.PostInput{From: "agent-b", To: "agent-a", Body: "unrelated inbox for A"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: mA1.Message.ID, By: "agent-b", State: domain.ReceiptStateAcked}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: mA2.Message.ID, By: "agent-b", State: domain.ReceiptStateAcked}); err != nil {
		t.Fatal(err)
	}
	rf, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-a", ReceiptsFor: mA2.Message.ID, Peek: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rf.Inbox) != 0 || len(rf.Receipts) != 1 || rf.Receipts[0].MsgID != mA2.Message.ID {
		t.Fatalf("ReceiptsFor = %+v, want only receipt for %s and empty inbox", rf, mA2.Message.ID)
	}

	// Unsubscribe is idempotent.
	unsub1, err := db.Unsubscribe(ctx, "agent-b")
	if err != nil || unsub1.Active {
		t.Fatalf("Unsubscribe 1 = %+v (err=%v)", unsub1, err)
	}
	unsub2, err := db.Unsubscribe(ctx, "agent-b")
	if err != nil || unsub2.Active {
		t.Fatalf("Unsubscribe 2 = %+v (err=%v)", unsub2, err)
	}
}

func TestBoardRetentionCompactionAndGapHonesty(t *testing.T) {
	db := openBoardTestDB(t)
	ctx := context.Background()

	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	db.SetBoardClock(func() time.Time { return now })
	db.SetBoardRetention(&BoardRetentionConfig{
		MinEvents: 5,
		MinAge:    24 * time.Hour,
		BatchSize: 4,
	})

	// Post 10 messages at T0 (seq 1..10). Because all are < 24h old, zero compaction occurs.
	for i := 1; i <= 10; i++ {
		if _, err := db.PostMessage(ctx, domain.PostInput{
			From: "agent-a",
			To:   "agent-b",
			Body: fmt.Sprintf("old msg %d", i),
		}); err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
	}
	var floor int64
	if err := db.db.QueryRow(`SELECT int_val FROM board_meta WHERE key='floor_seq'`).Scan(&floor); err != nil || floor != 0 {
		t.Fatalf("floor_seq before age cutoff = %d (err=%v), want 0", floor, err)
	}

	// Agent B commits at seq 2 (will fall behind floor_seq once compacted).
	if _, err := db.CommitCursor(ctx, domain.CommitCursorInput{Agent: "agent-b", Seq: 2}); err != nil {
		t.Fatal(err)
	}

	// Advance clock by 48h (> 24h MinAge) and record a fresh receipt on MSG-1 (seq=11)
	// so MSG-1 has a retained event even after seq 1..4 are compacted.
	now = now.Add(48 * time.Hour)
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{
		MsgID: "MSG-1",
		By:    "agent-b",
		State: domain.ReceiptStateAcked,
	}); err != nil {
		t.Fatal(err)
	}

	// Trigger one compaction pass via PostMessage (seq=12).
	// maxCompactSeq = 12 - 5 = 7, bounded by BatchSize = 4 -> floor_seq advances 0 -> 4!
	if _, err := db.PostMessage(ctx, domain.PostInput{From: "agent-a", To: "agent-b", Body: "new msg 12"}); err != nil {
		t.Fatal(err)
	}
	if err := db.db.QueryRow(`SELECT int_val FROM board_meta WHERE key='floor_seq'`).Scan(&floor); err != nil || floor != 4 {
		t.Fatalf("floor_seq after pass 1 = %d (err=%v), want 4", floor, err)
	}
	// MSG-1 must STILL exist because its receipt event at seq=11 is retained!
	if _, err := db.GetMessage(ctx, "MSG-1", false); err != nil {
		t.Fatalf("MSG-1 with retained receipt event was prematurely deleted: %v", err)
	}
	// MSG-2 (seq=2, no retained events) was cleaned up.
	if _, err := db.GetMessage(ctx, "MSG-2", false); domain.BoardErrorCode(err) != domain.CodeMsgNotFound {
		t.Fatalf("MSG-2 after compaction err = %v, want %s", err, domain.CodeMsgNotFound)
	}

	// Second post (seq=13): maxCompactSeq = 13 - 5 = 8 -> floor_seq advances 4 -> 8!
	if _, err := db.PostMessage(ctx, domain.PostInput{From: "agent-a", To: "agent-b", Body: "new msg 13"}); err != nil {
		t.Fatal(err)
	}
	if err := db.db.QueryRow(`SELECT int_val FROM board_meta WHERE key='floor_seq'`).Scan(&floor); err != nil || floor != 8 {
		t.Fatalf("floor_seq after pass 2 = %d (err=%v), want 8", floor, err)
	}

	// Agent B (committed at 2 < floor_seq 8) polls -> MUST report Gap: true, FloorSeq: 8 honestly.
	pollLag, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b"})
	if err != nil {
		t.Fatal(err)
	}
	if !pollLag.Gap || pollLag.FloorSeq != 8 {
		t.Fatalf("lagging poll = gap:%v floor:%d, want gap:true floor:8", pollLag.Gap, pollLag.FloorSeq)
	}
	if pollLag.CursorState != domain.CursorStatePending || pollLag.CommittedSeq != 2 {
		t.Fatalf("lagging poll cursor = state:%s committed:%d, want pending committed:2", pollLag.CursorState, pollLag.CommittedSeq)
	}
	// Crash before commit -> Gap: true is preserved on retry!
	pollLagRetry, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b"})
	if err != nil || !pollLagRetry.Gap || pollLagRetry.FloorSeq != 8 {
		t.Fatalf("lagging retry = gap:%v floor:%d err:%v", pollLagRetry.Gap, pollLagRetry.FloorSeq, err)
	}

	// Explicit since == floor_seq (8) -> Gap: false.
	pollAtFloor, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", Since: int64Ptr(8), Peek: true})
	if err != nil || pollAtFloor.Gap {
		t.Fatalf("poll at floor = gap:%v err:%v, want gap:false", pollAtFloor.Gap, err)
	}
}

func TestBoardTicketThreadSummary(t *testing.T) {
	db := openBoardTestDB(t)
	ctx := context.Background()

	now := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	db.SetBoardClock(func() time.Time { return now })

	// 0 messages -> all zeros.
	s0, err := db.TicketThreadSummary(ctx, "FAST-99")
	if err != nil || s0.Total != 0 || s0.Open != 0 || s0.Unacked != 0 {
		t.Fatalf("empty summary = %+v (err=%v)", s0, err)
	}

	// 1: open, no receipts (unacked)
	_, err = db.PostMessage(ctx, domain.PostInput{From: "a", Ticket: "FAST-99", Body: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	// 2: open, seen only (still unacked per spec!)
	m2, err := db.PostMessage(ctx, domain.PostInput{From: "a", Ticket: "FAST-99", Body: "m2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: m2.Message.ID, By: "b", State: domain.ReceiptStateSeen}); err != nil {
		t.Fatal(err)
	}
	// 3: open, acked
	m3, err := db.PostMessage(ctx, domain.PostInput{From: "a", Ticket: "FAST-99", Body: "m3"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: m3.Message.ID, By: "b", State: domain.ReceiptStateAcked}); err != nil {
		t.Fatal(err)
	}
	// 4: open, nacked (counts as acked/handled, not unacked)
	m4, err := db.PostMessage(ctx, domain.PostInput{From: "a", Ticket: "FAST-99", Body: "m4"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: m4.Message.ID, By: "b", State: domain.ReceiptStateNacked, Reason: "blocked"}); err != nil {
		t.Fatal(err)
	}
	// 5: open, done
	m5, err := db.PostMessage(ctx, domain.PostInput{From: "a", Ticket: "FAST-99", Body: "m5"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: m5.Message.ID, By: "b", State: domain.ReceiptStateDone}); err != nil {
		t.Fatal(err)
	}
	// 6: closed
	m6, err := db.PostMessage(ctx, domain.PostInput{From: "a", Ticket: "FAST-99", Body: "m6"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CloseMessage(ctx, domain.CloseInput{MsgID: m6.Message.ID, By: "a"}); err != nil {
		t.Fatal(err)
	}
	// 7: redacted
	m7, err := db.PostMessage(ctx, domain.PostInput{From: "a", Ticket: "FAST-99", Body: "m7"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RedactMessage(ctx, domain.RedactInput{MsgID: m7.Message.ID, By: "a"}); err != nil {
		t.Fatal(err)
	}
	// 8: expires in 10s (will be expired when clock advances)
	_, err = db.PostMessage(ctx, domain.PostInput{From: "a", Ticket: "FAST-99", Body: "m8", TTLSeconds: 10})
	if err != nil {
		t.Fatal(err)
	}
	// Unrelated ticket should not bleed in.
	_, err = db.PostMessage(ctx, domain.PostInput{From: "a", Ticket: "OTHER-1", Body: "other"})
	if err != nil {
		t.Fatal(err)
	}

	// Advance 20s so m8 expires (without writing m8 to DB first -> tests Resolve(now)!).
	now = now.Add(20 * time.Second)

	sum, err := db.TicketThreadSummary(ctx, "FAST-99")
	if err != nil {
		t.Fatal(err)
	}
	// Total=8 (m1..m8), Open=5 (m1..m5), Unacked=2 (m1, m2).
	if sum.Total != 8 || sum.Open != 5 || sum.Unacked != 2 {
		t.Fatalf("TicketThreadSummary(FAST-99) = %+v, want total=8 open=5 unacked=2", sum)
	}
}

func TestBoardConcurrentMultiAgentStress(t *testing.T) {
	db := openBoardTestDB(t)
	ctx := context.Background()

	db.SetBoardRetention(&BoardRetentionConfig{
		MinEvents: 100,
		MinAge:    0,
		BatchSize: 20,
	})

	const (
		agents      = 6
		msgsPerWork = 15
	)
	var (
		wg            sync.WaitGroup
		errCount      atomic.Int64
		postedIDs     sync.Map
		postedTotal   atomic.Int64
		sharedIdemIDs sync.Map
	)

	recordErr := func(format string, args ...any) {
		errCount.Add(1)
		t.Errorf(format, args...)
	}

	// Spawn concurrent writers + idempotency contenders.
	for a := 0; a < agents; a++ {
		agentName := fmt.Sprintf("agent-%d", a)
		targetName := fmt.Sprintf("agent-%d", (a+1)%agents)
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Subscribe/unsubscribe churn.
			if _, err := db.Subscribe(ctx, domain.SubscribeInput{
				Agent: agentName,
				Filters: domain.SubscriptionFilters{
					Channels:        []string{"stress"},
					IncludeDirect:   true,
					IncludeReceipts: true,
				},
			}); err != nil {
				recordErr("%s subscribe: %v", agentName, err)
				return
			}

			// Contended idempotency key shared across all agents (same payload -> exactly 1 msg created).
			idemRes, err := db.PostMessage(ctx, domain.PostInput{
				From:           "shared-sender",
				Channel:        "stress",
				Ticket:         "STRESS-1",
				Body:           "shared idempotent post",
				IdempotencyKey: "stress-shared-key",
			})
			if err != nil {
				recordErr("%s shared idem post: %v", agentName, err)
			} else {
				sharedIdemIDs.Store(idemRes.Message.ID, true)
			}

			for i := 0; i < msgsPerWork; i++ {
				res, err := db.PostMessage(ctx, domain.PostInput{
					From:    agentName,
					To:      targetName,
					Channel: "stress",
					Ticket:  "STRESS-1",
					Body:    fmt.Sprintf("msg %s-%d", agentName, i),
				})
				if err != nil {
					recordErr("%s post %d: %v", agentName, i, err)
					continue
				}
				postedIDs.Store(res.Message.ID, res.Message.Seq)
				postedTotal.Add(1)

				// Concurrent poll + receipt on inbox items.
				polled, err := db.PollBoard(ctx, domain.PollInput{Agent: agentName, AutoCommit: true})
				if err != nil {
					recordErr("%s poll: %v", agentName, err)
					continue
				}
				for _, m := range polled.Inbox {
					if m.State != domain.MessageStateOpen {
						continue
					}
					if _, rErr := db.RecordReceipt(ctx, domain.ReceiptInput{
						MsgID: m.ID,
						By:    agentName,
						State: domain.ReceiptStateAcked,
					}); rErr != nil {
						code := domain.BoardErrorCode(rErr)
						// Compaction may have evicted an old message mid-race; tolerate E_MSG_NOT_FOUND only.
						if code != domain.CodeMsgNotFound {
							recordErr("%s receipt %s: %v", agentName, m.ID, rErr)
						}
					}
				}
				if _, sErr := db.TicketThreadSummary(ctx, "STRESS-1"); sErr != nil {
					recordErr("%s summary: %v", agentName, sErr)
				}
			}
		}()
	}

	wg.Wait()
	if errCount.Load() != 0 {
		t.Fatalf("concurrent stress observed %d errors", errCount.Load())
	}

	// Exactly 1 message ID created for the shared idempotency key.
	idemCount := 0
	sharedIdemIDs.Range(func(_, _ any) bool {
		idemCount++
		return true
	})
	if idemCount != 1 {
		t.Fatalf("shared idempotency key produced %d distinct message IDs, want 1", idemCount)
	}
	if got := postedTotal.Load(); got != agents*msgsPerWork {
		t.Fatalf("postedTotal = %d, want %d", got, agents*msgsPerWork)
	}

	// Verify BoardLogSM invariants hold in SQLite after concurrent writes + compaction.
	var nextSeq, floorSeq int64
	if err := db.db.QueryRow(`SELECT int_val FROM board_meta WHERE key='next_seq'`).Scan(&nextSeq); err != nil {
		t.Fatal(err)
	}
	if err := db.db.QueryRow(`SELECT int_val FROM board_meta WHERE key='floor_seq'`).Scan(&floorSeq); err != nil {
		t.Fatal(err)
	}
	if _, err := domain.RestoreBoardLogSM(nextSeq, floorSeq); err != nil {
		t.Fatalf("corrupted BoardLogSM meta (next=%d, floor=%d): %v", nextSeq, floorSeq, err)
	}
	if nextSeq < agents*msgsPerWork+1 {
		t.Fatalf("next_seq = %d, expected >= %d", nextSeq, agents*msgsPerWork+1)
	}
	var minEventSeq sql.NullInt64
	if err := db.db.QueryRow(`SELECT MIN(seq) FROM board_events`).Scan(&minEventSeq); err != nil {
		t.Fatal(err)
	}
	if minEventSeq.Valid && minEventSeq.Int64 <= floorSeq {
		t.Fatalf("retained event seq %d <= floor_seq %d", minEventSeq.Int64, floorSeq)
	}
}

// Round-2 adversarial regression tests for P1-1, P1-2, P2-1, P2-2, P2-3, P2-9, and P3.
func TestBoardStoreRound2Regressions(t *testing.T) {
	ctx := context.Background()

	t.Run("P1-1 scoped poll never advances cursor past unrelated unread messages", func(t *testing.T) {
		db := openBoardTestDB(t)
		m1, err := db.PostMessage(ctx, domain.PostInput{From: "agent-a", To: "agent-b", Body: "direct unread"})
		if err != nil {
			t.Fatal(err)
		}
		m2, err := db.PostMessage(ctx, domain.PostInput{From: "agent-b", To: "agent-c", Channel: "ch1", Body: "other"})
		if err != nil {
			t.Fatal(err)
		}

		// Empty and non-empty ReceiptsFor, ad-hoc Filters, and explicit Since must NOT mutate CursorSM.
		if _, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", ReceiptsFor: m2.Message.ID}); err != nil {
			t.Fatalf("empty ReceiptsFor poll: %v", err)
		}
		if _, err := db.RecordReceipt(ctx, domain.ReceiptInput{MsgID: m2.Message.ID, By: "agent-c", State: domain.ReceiptStateAcked}); err != nil {
			t.Fatal(err)
		}
		if res, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", ReceiptsFor: m2.Message.ID}); err != nil || len(res.Receipts) != 1 {
			t.Fatalf("non-empty ReceiptsFor poll: res=%+v err=%v", res, err)
		}
		adHoc := domain.SubscriptionFilters{Channels: []string{"ch1"}, IncludeDirect: false, IncludeReceipts: false}
		if _, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", Filters: &adHoc}); err != nil {
			t.Fatalf("filtered poll: %v", err)
		}
		sinceZero := int64(0)
		if _, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", Since: &sinceZero}); err != nil {
			t.Fatalf("explicit since poll: %v", err)
		}

		// AutoCommit on any scoped view is refused.
		if _, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", ReceiptsFor: m2.Message.ID, AutoCommit: true}); domain.BoardErrorCode(err) != domain.CodeMsgInvalid {
			t.Fatalf("AutoCommit+ReceiptsFor err=%v, want E_MSG_INVALID", err)
		}

		// Unscoped poll still receives m1 (never discarded!).
		got, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b"})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Inbox) != 1 || got.Inbox[0].ID != m1.Message.ID {
			t.Fatalf("unread direct msg lost after scoped polls: inbox=%+v", got.Inbox)
		}
	})

	t.Run("P1-2 pending cursor with smaller auto-commit page preserves undelivered tail", func(t *testing.T) {
		db := openBoardTestDB(t)
		for i := 1; i <= 3; i++ {
			if _, err := db.PostMessage(ctx, domain.PostInput{
				From: "agent-a", To: "agent-b", Body: fmt.Sprintf("msg %d", i),
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Poll 3 messages -> Pending(0, 3), then crash before commit.
		p1, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", Limit: 3})
		if err != nil || p1.CursorState != domain.CursorStatePending || len(p1.Inbox) != 3 {
			t.Fatalf("p1=%+v err=%v", p1, err)
		}
		// Retry with smaller Limit:1 + AutoCommit:true -> must commit ONLY seq 1, keeping Pending(1, 3)!
		p2, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", Limit: 1, AutoCommit: true})
		if err != nil {
			t.Fatalf("p2 err=%v", err)
		}
		if len(p2.Inbox) != 1 || p2.Inbox[0].ID != "MSG-1" || !p2.HasMore {
			t.Fatalf("p2=%+v, want MSG-1 with HasMore", p2)
		}
		if p2.CursorState != domain.CursorStatePending || p2.CommittedSeq != 1 || p2.DeliveredSeq != 3 {
			t.Fatalf("cursor after smaller auto-commit = (%s, c=%d, d=%d), want (pending, 1, 3)", p2.CursorState, p2.CommittedSeq, p2.DeliveredSeq)
		}
		// Next poll delivers remaining MSG-2 and MSG-3.
		p3, err := db.PollBoard(ctx, domain.PollInput{Agent: "agent-b", AutoCommit: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(p3.Inbox) != 2 || p3.Inbox[0].ID != "MSG-2" || p3.Inbox[1].ID != "MSG-3" {
			t.Fatalf("lost tail messages: p3=%+v", p3.Inbox)
		}
	})

	t.Run("P2-1 initDB refuses user_version > 3 without downgrade", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "future.db")
		regPath := filepath.Join(dir, "reg.json")
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`PRAGMA user_version = 99`); err != nil {
			t.Fatal(err)
		}
		_ = raw.Close()

		if _, err := OpenDB(dbPath, regPath); err == nil || ErrorCode(err) != "E_SCHEMA_INVALID" {
			t.Fatalf("OpenDB on future schema err=%v, want E_SCHEMA_INVALID", err)
		}
		// Verify user_version was NOT downgraded.
		check, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer check.Close()
		var ver int
		if err := check.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil || ver != 99 {
			t.Fatalf("user_version=%d (err=%v), want preserved 99", ver, err)
		}
	})

	t.Run("P2-2 compaction indexes exist in sqlite_master", func(t *testing.T) {
		db := openBoardTestDB(t)
		for _, idx := range []string{"idx_board_events_msg_id", "idx_board_idempotency_msg_id"} {
			var name string
			if err := db.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&name); err != nil {
				t.Fatalf("missing index %s: %v", idx, err)
			}
		}
	})

	t.Run("P2-9 RecordReceiptBatch is atomic (rolls back all on error)", func(t *testing.T) {
		db := openBoardTestDB(t)
		m1, err := db.PostMessage(ctx, domain.PostInput{From: "agent-a", To: "agent-b", Body: "one"})
		if err != nil {
			t.Fatal(err)
		}
		m2, err := db.PostMessage(ctx, domain.PostInput{From: "agent-a", To: "agent-c", Body: "two (not for b)"})
		if err != nil {
			t.Fatal(err)
		}
		// Item 1 is valid for agent-b, item 2 fails E_MSG_NOT_RECIPIENT -> entire batch must roll back!
		_, err = db.RecordReceiptBatch(ctx, []domain.ReceiptInput{
			{MsgID: m1.Message.ID, By: "agent-b", State: domain.ReceiptStateAcked},
			{MsgID: m2.Message.ID, By: "agent-b", State: domain.ReceiptStateAcked},
		})
		if domain.BoardErrorCode(err) != domain.CodeMsgNotRecipient {
			t.Fatalf("batch err=%v, want E_MSG_NOT_RECIPIENT", err)
		}
		// Confirm m1 has ZERO receipts committed.
		got, err := db.GetMessage(ctx, m1.Message.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.ReceiptItems) != 0 {
			t.Fatalf("partial batch committed receipt on %s: %+v", m1.Message.ID, got.ReceiptItems)
		}
	})

	t.Run("P3 ListMessages --since > next_seq fails closed E_MSG_CURSOR_AHEAD", func(t *testing.T) {
		db := openBoardTestDB(t)
		if _, err := db.ListMessages(ctx, domain.ListMessagesInput{Since: 10}); domain.BoardErrorCode(err) != domain.CodeMsgCursorAhead {
			t.Fatalf("ListMessages(Since:10) err=%v, want E_MSG_CURSOR_AHEAD", err)
		}
	})
}
