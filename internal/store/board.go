package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"aira/internal/domain"
)

// Compile-time verification that *DB satisfies the frozen domain.BoardStore contract.
var _ domain.BoardStore = (*DB)(nil)

// BoardRetentionConfig tunes opportunistic bounded retention compaction on PostMessage.
type BoardRetentionConfig struct {
	MinEvents int64
	MinAge    time.Duration
	BatchSize int
}

// DefaultBoardRetentionConfig returns the protocol default retention policy
// (keep >= 10,000 events and >= 14 days, compact <= 200 rows per pass),
// applying optional AIRA_BOARD_RETENTION_* environment overrides when valid.
func DefaultBoardRetentionConfig() BoardRetentionConfig {
	cfg := BoardRetentionConfig{
		MinEvents: domain.DefaultBoardRetentionEvents,
		MinAge:    time.Duration(domain.DefaultBoardRetentionDays) * 24 * time.Hour,
		BatchSize: domain.DefaultBoardCompactBatch,
	}
	if raw := strings.TrimSpace(os.Getenv("AIRA_BOARD_RETENTION_EVENTS")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
			cfg.MinEvents = n
		}
	}
	if raw := strings.TrimSpace(os.Getenv("AIRA_BOARD_RETENTION_DAYS")); raw != "" {
		if d, err := strconv.Atoi(raw); err == nil && d >= 0 {
			cfg.MinAge = time.Duration(d) * 24 * time.Hour
		}
	}
	if raw := strings.TrimSpace(os.Getenv("AIRA_BOARD_COMPACT_BATCH")); raw != "" {
		if b, err := strconv.Atoi(raw); err == nil && b > 0 {
			if b > domain.DefaultBoardCompactBatch {
				b = domain.DefaultBoardCompactBatch
			}
			cfg.BatchSize = b
		}
	}
	return cfg
}

// SetBoardClock injects a deterministic UTC clock for board operations (test seam).
// Passing nil restores time.Now().UTC().
func (db *DB) SetBoardClock(fn func() time.Time) {
	if db == nil {
		return
	}
	db.boardMu.Lock()
	db.boardNow = fn
	db.boardMu.Unlock()
}

// SetBoardRetention overrides the board retention policy on this DB handle (test seam).
// Passing nil restores DefaultBoardRetentionConfig().
func (db *DB) SetBoardRetention(cfg *BoardRetentionConfig) {
	if db == nil {
		return
	}
	db.boardMu.Lock()
	if cfg == nil {
		db.boardRetention = nil
	} else {
		cp := *cfg
		db.boardRetention = &cp
	}
	db.boardMu.Unlock()
}

func (db *DB) boardNowUTC() time.Time {
	if db != nil {
		db.boardMu.RLock()
		fn := db.boardNow
		db.boardMu.RUnlock()
		if fn != nil {
			return fn().UTC()
		}
	}
	return time.Now().UTC()
}

func (db *DB) effectiveBoardRetention() BoardRetentionConfig {
	if db != nil {
		db.boardMu.RLock()
		cfg := db.boardRetention
		db.boardMu.RUnlock()
		if cfg != nil {
			out := *cfg
			if out.MinEvents < 0 {
				out.MinEvents = 0
			}
			if out.MinAge < 0 {
				out.MinAge = 0
			}
			if out.BatchSize <= 0 {
				out.BatchSize = domain.DefaultBoardCompactBatch
			}
			if out.BatchSize > domain.DefaultBoardCompactBatch {
				out.BatchSize = domain.DefaultBoardCompactBatch
			}
			return out
		}
	}
	return DefaultBoardRetentionConfig()
}

func (db *DB) withBoardImmediate(ctx context.Context, fn func(*sql.Conn) error) error {
	if db == nil || db.db == nil {
		return errors.New("E_DAEMON_UNAVAILABLE: state database is unavailable")
	}
	return (&Store{db: db.db}).withImmediate(ctx, fn)
}

func (db *DB) withBoardRead(ctx context.Context, fn func(*sql.Conn) error) error {
	if db == nil || db.db == nil {
		return errors.New("E_DAEMON_UNAVAILABLE: state database is unavailable")
	}
	conn, err := db.db.Conn(ctx)
	if err != nil {
		return translateDBError(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		return translateDBError(err)
	}
	err = fn(conn)
	if rbErr := rollbackConn(conn); rbErr != nil {
		discardConn(conn)
		if err != nil {
			return translateDBError(fmt.Errorf("%w; rollback failed: %v", err, rbErr))
		}
		return translateDBError(rbErr)
	}
	return translateDBError(err)
}

func formatBoardTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func formatBoardTimePtr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseOptionalBoardTime(raw string) (*time.Time, error) {
	if raw == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil, &domain.BoardError{
			Code:    domain.CodeMsgInvalid,
			Message: fmt.Sprintf("corrupt board timestamp %q: %v", raw, err),
		}
	}
	utc := parsed.UTC()
	return &utc, nil
}

// --- Encapsulated SM Load / Save Helpers ---

func loadBoardLogSM(ctx context.Context, conn *sql.Conn) (domain.BoardLogSM, int64, error) {
	rows, err := conn.QueryContext(ctx, `SELECT key, int_val FROM board_meta WHERE key IN ('next_seq', 'floor_seq', 'next_msg_num')`)
	if err != nil {
		return domain.BoardLogSM{}, 0, err
	}
	defer rows.Close()

	var nextSeq, floorSeq int64
	nextMsgNum := int64(1)
	for rows.Next() {
		var key string
		var val int64
		if err := rows.Scan(&key, &val); err != nil {
			return domain.BoardLogSM{}, 0, err
		}
		switch key {
		case "next_seq":
			nextSeq = val
		case "floor_seq":
			floorSeq = val
		case "next_msg_num":
			nextMsgNum = val
		}
	}
	if err := rows.Err(); err != nil {
		return domain.BoardLogSM{}, 0, err
	}
	if nextMsgNum < 1 {
		nextMsgNum = 1
	}
	logSM, err := domain.RestoreBoardLogSM(nextSeq, floorSeq)
	if err != nil {
		return domain.BoardLogSM{}, 0, err
	}
	return logSM, nextMsgNum, nil
}

func saveBoardLogSM(ctx context.Context, conn *sql.Conn, logSM *domain.BoardLogSM, nextMsgNum int64) error {
	for _, kv := range []struct {
		key string
		val int64
	}{
		{"next_seq", logSM.NextSeq()},
		{"floor_seq", logSM.FloorSeq()},
		{"next_msg_num", nextMsgNum},
	} {
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO board_meta(key, int_val) VALUES(?, ?)
			ON CONFLICT(key) DO UPDATE SET int_val = excluded.int_val`,
			kv.key, kv.val); err != nil {
			return err
		}
	}
	return nil
}

func loadIdempotencyGateSM(ctx context.Context, conn *sql.Conn, key string) (domain.IdempotencyGateSM, error) {
	var digest, msgID string
	err := conn.QueryRowContext(ctx,
		`SELECT payload_digest, msg_id FROM board_idempotency WHERE idempotency_key = ?`, key,
	).Scan(&digest, &msgID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.NewIdempotencyGateSM(), nil
	}
	if err != nil {
		return domain.IdempotencyGateSM{}, err
	}
	return domain.RestoreIdempotencyGateSM(key, digest, msgID)
}

func saveIdempotencyGateSM(ctx context.Context, conn *sql.Conn, gateSM *domain.IdempotencyGateSM, createdAt string) error {
	_, err := conn.ExecContext(ctx,
		`INSERT INTO board_idempotency(idempotency_key, payload_digest, msg_id, created_at) VALUES(?, ?, ?, ?)`,
		gateSM.Key(), gateSM.Digest(), gateSM.MsgID(), createdAt,
	)
	return err
}

type storedMessageRow struct {
	id        string
	seq       int64
	createdAt string
	from      string
	to        string
	project   string
	channel   string
	ticket    string
	kind      domain.MessageKind
	refs      []string
	body      string
}

func (r storedMessageRow) toDomainMessage(sm *domain.MessageSM, now time.Time) domain.Message {
	msg := domain.Message{
		ID:        sm.ID(),
		Seq:       r.seq,
		CreatedAt: r.createdAt,
		From:      sm.From(),
		To:        sm.To(),
		Project:   r.project,
		Channel:   r.channel,
		Ticket:    r.ticket,
		Kind:      r.kind,
		Refs:      r.refs,
		Body:      r.body,
		State:     sm.Resolve(now),
		ExpiresAt: formatBoardTimePtr(sm.ExpiresAt()),
		ClosedAt:  formatBoardTimePtr(sm.ClosedAt()),
		ClosedBy:  sm.ClosedBy(),
	}
	if msg.State == domain.MessageStateRedacted {
		msg.Body = domain.RedactedMsgBody
	}
	return msg
}

func decodeRefsJSON(raw string) ([]string, error) {
	if raw == "" || raw == "[]" {
		return nil, nil
	}
	var refs []string
	if err := json.Unmarshal([]byte(raw), &refs); err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, nil
	}
	return refs, nil
}

func encodeRefsJSON(refs []string) (string, error) {
	if len(refs) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(refs)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func restoreMessageFromColumns(
	id string, seq int64, createdAt, from, to, project, channel, ticket, kindStr, refsJSON, body, stateStr, expiresStr, closedStr, closedBy string,
) (storedMessageRow, domain.MessageSM, error) {
	refs, err := decodeRefsJSON(refsJSON)
	if err != nil {
		return storedMessageRow{}, domain.MessageSM{}, err
	}
	expiresAt, err := parseOptionalBoardTime(expiresStr)
	if err != nil {
		return storedMessageRow{}, domain.MessageSM{}, err
	}
	closedAt, err := parseOptionalBoardTime(closedStr)
	if err != nil {
		return storedMessageRow{}, domain.MessageSM{}, err
	}
	sm, err := domain.RestoreMessageSM(id, from, to, domain.MessageState(stateStr), expiresAt, closedAt, closedBy)
	if err != nil {
		return storedMessageRow{}, domain.MessageSM{}, err
	}
	row := storedMessageRow{
		id:        id,
		seq:       seq,
		createdAt: createdAt,
		from:      from,
		to:        to,
		project:   project,
		channel:   channel,
		ticket:    ticket,
		kind:      domain.MessageKind(kindStr),
		refs:      refs,
		body:      body,
	}
	return row, sm, nil
}

func loadMessageRow(ctx context.Context, conn *sql.Conn, msgID string) (storedMessageRow, domain.MessageSM, error) {
	var (
		id, createdAt, from, to, project, channel, ticket, kindStr, refsJSON, body, stateStr, expiresStr, closedStr, closedBy string
		seq                                                                                                                   int64
	)
	err := conn.QueryRowContext(ctx, `
		SELECT id, seq, created_at, from_agent, to_agent, project, channel, ticket,
		       kind, refs_json, body, state, expires_at, closed_at, closed_by
		FROM board_messages
		WHERE id = ?`, msgID,
	).Scan(&id, &seq, &createdAt, &from, &to, &project, &channel, &ticket,
		&kindStr, &refsJSON, &body, &stateStr, &expiresStr, &closedStr, &closedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return storedMessageRow{}, domain.MessageSM{}, &domain.BoardError{
			Code:    domain.CodeMsgNotFound,
			Message: fmt.Sprintf("message %s not found", msgID),
		}
	}
	if err != nil {
		return storedMessageRow{}, domain.MessageSM{}, err
	}
	return restoreMessageFromColumns(id, seq, createdAt, from, to, project, channel, ticket, kindStr, refsJSON, body, stateStr, expiresStr, closedStr, closedBy)
}

func materializeExpiryInTx(ctx context.Context, conn *sql.Conn, msgSM *domain.MessageSM, now time.Time) (bool, error) {
	if !msgSM.MaterializeExpiry(now) {
		return false, nil
	}
	if _, err := conn.ExecContext(ctx,
		`UPDATE board_messages SET state = ? WHERE id = ?`,
		string(msgSM.StoredState()), msgSM.ID(),
	); err != nil {
		return false, err
	}
	return true, nil
}

func loadReceiptSM(ctx context.Context, conn *sql.Conn, msgID, by string) (domain.ReceiptSM, error) {
	var (
		stateStr, reason, updatedStr string
		seq                          int64
	)
	err := conn.QueryRowContext(ctx, `
		SELECT state, reason, seq, updated_at
		FROM board_receipts
		WHERE msg_id = ? AND by_agent = ?`, msgID, by,
	).Scan(&stateStr, &reason, &seq, &updatedStr)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.NewReceiptSM(msgID, by)
	}
	if err != nil {
		return domain.ReceiptSM{}, err
	}
	updatedAt, err := parseOptionalBoardTime(updatedStr)
	if err != nil {
		return domain.ReceiptSM{}, err
	}
	var ts time.Time
	if updatedAt != nil {
		ts = *updatedAt
	}
	return domain.RestoreReceiptSM(msgID, by, domain.ReceiptState(stateStr), reason, seq, ts)
}

func saveReceiptSM(ctx context.Context, conn *sql.Conn, sm *domain.ReceiptSM) error {
	_, err := conn.ExecContext(ctx, `
		INSERT INTO board_receipts(msg_id, by_agent, state, reason, seq, updated_at)
		VALUES(?, ?, ?, ?, ?, ?)
		ON CONFLICT(msg_id, by_agent) DO UPDATE SET
			state      = excluded.state,
			reason     = excluded.reason,
			seq        = excluded.seq,
			updated_at = excluded.updated_at`,
		sm.MsgID(), sm.By(), string(sm.State()), sm.Reason(), sm.Seq(), formatBoardTime(sm.UpdatedAt()),
	)
	if err != nil {
		return err
	}
	// Who answers a message has it.
	return saveDeliveries(ctx, conn, sm.By(), []string{sm.MsgID()}, formatBoardTime(sm.UpdatedAt()))
}

// saveDeliveries records that agent was given the messages. The first time
// stands. It writes no board event, so it wakes and tells nobody.
//
// covers: AIRA-435
func saveDeliveries(ctx context.Context, conn *sql.Conn, agent string, msgIDs []string, at string) error {
	for _, id := range msgIDs {
		if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO board_deliveries(msg_id, agent, received_at) VALUES(?, ?, ?)`, id, agent, at); err != nil {
			return err
		}
	}
	return nil
}

func loadDeliveries(ctx context.Context, conn *sql.Conn, msgID string) ([]domain.Delivery, error) {
	rows, err := conn.QueryContext(ctx, `SELECT agent, received_at FROM board_deliveries WHERE msg_id = ? ORDER BY received_at, agent`, msgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Delivery
	for rows.Next() {
		var d domain.Delivery
		if err := rows.Scan(&d.Agent, &d.ReceivedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// loadBoardReader builds the reader that agent's own unscoped poll uses.
func loadBoardReader(ctx context.Context, conn *sql.Conn, agent string) (domain.BoardReader, error) {
	sub, _, err := loadSubscriptionSM(ctx, conn, agent)
	if err != nil {
		return domain.BoardReader{}, err
	}
	projects, _, err := loadBoardContacts(ctx, conn, agent)
	return domain.NewBoardReader(sub, nil, projects), err
}

// loadReadSeq returns the board event up to which an unscoped poll by agent has
// returned everything; 0 for an agent that never polled.
func loadReadSeq(ctx context.Context, conn *sql.Conn, agent string) (int64, error) {
	var seq int64
	err := conn.QueryRowContext(ctx, `SELECT read_seq FROM board_cursors WHERE agent = ?`, agent).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return seq, err
}

// advanceReadSeq moves agent's read position forward to seq and never back.
func advanceReadSeq(ctx context.Context, conn *sql.Conn, agent string, seq int64, nowStr string) error {
	_, err := conn.ExecContext(ctx, `
		INSERT INTO board_cursors(agent, read_seq, updated_at) VALUES(?, ?, ?)
		ON CONFLICT(agent) DO UPDATE SET read_seq = excluded.read_seq, updated_at = excluded.updated_at
		WHERE excluded.read_seq > read_seq`, agent, seq, nowStr)
	return err
}

// unsubscribedFiltersJSON marks the row of an agent that unsubscribed. The row
// stays because its absence means the agent never chose.
const unsubscribedFiltersJSON = "null"

func loadSubscriptionSM(ctx context.Context, conn *sql.Conn, agent string) (domain.SubscriptionSM, string, error) {
	var filtersJSON, updatedAt string
	err := conn.QueryRowContext(ctx, `
		SELECT filters_json, updated_at
		FROM board_subscriptions
		WHERE agent = ?`, agent,
	).Scan(&filtersJSON, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		sm, err := domain.NewSubscriptionSM(agent)
		return sm, "", err
	}
	if err != nil {
		return domain.SubscriptionSM{}, "", err
	}
	if filtersJSON == unsubscribedFiltersJSON {
		sm, err := domain.NewSubscriptionSM(agent)
		sm.Unsubscribe()
		return sm, updatedAt, err
	}
	var filters domain.SubscriptionFilters
	if err := json.Unmarshal([]byte(filtersJSON), &filters); err != nil {
		return domain.SubscriptionSM{}, "", err
	}
	sm, err := domain.RestoreSubscriptionSM(agent, filters)
	if err != nil {
		return domain.SubscriptionSM{}, "", err
	}
	return sm, updatedAt, nil
}

func saveSubscriptionSM(ctx context.Context, conn *sql.Conn, sm *domain.SubscriptionSM, nowStr string) error {
	filtersJSON := unsubscribedFiltersJSON
	if sm.Active() {
		raw, err := json.Marshal(sm.Filters())
		if err != nil {
			return err
		}
		filtersJSON = string(raw)
	}
	_, err := conn.ExecContext(ctx, `
		INSERT INTO board_subscriptions(agent, filters_json, updated_at)
		VALUES(?, ?, ?)
		ON CONFLICT(agent) DO UPDATE SET
			filters_json = excluded.filters_json,
			updated_at   = excluded.updated_at`,
		sm.Agent(), filtersJSON, nowStr,
	)
	return err
}

func appendBoardEvent(ctx context.Context, conn *sql.Conn, seq int64, kind domain.BoardEventKind, msgID, by, target, createdAt string) error {
	_, err := conn.ExecContext(ctx, `
		INSERT INTO board_events(seq, event_kind, msg_id, by_agent, target_agent, created_at)
		VALUES(?, ?, ?, ?, ?, ?)`,
		seq, string(kind), msgID, by, target, createdAt,
	)
	return err
}

func loadReceiptSummaries(ctx context.Context, conn *sql.Conn, msgIDs []string) (map[string]domain.ReceiptSummary, error) {
	out := make(map[string]domain.ReceiptSummary, len(msgIDs))
	if len(msgIDs) == 0 {
		return out, nil
	}
	const chunkSize = 500
	for start := 0; start < len(msgIDs); start += chunkSize {
		end := start + chunkSize
		if end > len(msgIDs) {
			end = len(msgIDs)
		}
		chunk := msgIDs[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := conn.QueryContext(ctx, `
			SELECT msg_id, state, COUNT(*) FROM (
				SELECT msg_id, state FROM board_receipts
				UNION ALL SELECT msg_id, 'received' FROM board_deliveries
			)
			WHERE msg_id IN (`+placeholders+`)
			GROUP BY msg_id, state`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var msgID, stateStr string
			var count int
			if err := rows.Scan(&msgID, &stateStr, &count); err != nil {
				_ = rows.Close()
				return nil, err
			}
			sum := out[msgID]
			switch domain.ReceiptState(stateStr) {
			case "received":
				sum.Received += count
			case domain.ReceiptStateAcked:
				sum.Acked += count
			case domain.ReceiptStateNacked:
				sum.Nacked += count
			case domain.ReceiptStateDone:
				sum.Done += count
			}
			out[msgID] = sum
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func loadReceiptsForMessage(ctx context.Context, conn *sql.Conn, msgID string) ([]domain.Receipt, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT by_agent, state, reason, seq, updated_at
		FROM board_receipts
		WHERE msg_id = ?
		ORDER BY seq ASC`, msgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.Receipt
	for rows.Next() {
		var (
			by, stateStr, reason, updatedStr string
			seq                              int64
		)
		if err := rows.Scan(&by, &stateStr, &reason, &seq, &updatedStr); err != nil {
			return nil, err
		}
		updatedAt, err := parseOptionalBoardTime(updatedStr)
		if err != nil {
			return nil, err
		}
		var ts time.Time
		if updatedAt != nil {
			ts = *updatedAt
		}
		rsm, err := domain.RestoreReceiptSM(msgID, by, domain.ReceiptState(stateStr), reason, seq, ts)
		if err != nil {
			return nil, err
		}
		out = append(out, rsm.Receipt())
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// compactBoardInTx executes one bounded opportunistic retention compaction pass
// inside PostMessage's IMMEDIATE transaction, preserving at least cfg.MinEvents
// events and cfg.MinAge of history, deleting at most cfg.BatchSize events, and
// advancing BoardLogSM.FloorSeq atomically.
func compactBoardInTx(ctx context.Context, conn *sql.Conn, logSM *domain.BoardLogSM, now time.Time, cfg BoardRetentionConfig) error {
	maxCompactSeq := logSM.NextSeq() - cfg.MinEvents
	if maxCompactSeq <= logSM.FloorSeq() {
		return nil
	}
	cutoff := now.UTC().Add(-cfg.MinAge)

	rows, err := conn.QueryContext(ctx, `
		SELECT seq, msg_id, created_at
		FROM board_events
		WHERE seq > ? AND seq <= ?
		ORDER BY seq ASC
		LIMIT ?`, logSM.FloorSeq(), maxCompactSeq, cfg.BatchSize)
	if err != nil {
		return err
	}
	var (
		newFloor         = logSM.FloorSeq()
		candidateMsgIDs  []string
		seenCandidateMsg = map[string]struct{}{}
	)
	for rows.Next() {
		var (
			seq       int64
			msgID     string
			createdAt string
		)
		if err := rows.Scan(&seq, &msgID, &createdAt); err != nil {
			_ = rows.Close()
			return err
		}
		ts, err := parseOptionalBoardTime(createdAt)
		if err != nil {
			_ = rows.Close()
			return err
		}
		if ts != nil && ts.After(cutoff) {
			break
		}
		newFloor = seq
		if _, ok := seenCandidateMsg[msgID]; !ok {
			seenCandidateMsg[msgID] = struct{}{}
			candidateMsgIDs = append(candidateMsgIDs, msgID)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if newFloor <= logSM.FloorSeq() {
		return nil
	}

	changed, err := logSM.Compact(newFloor)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM board_events WHERE seq <= ?`, newFloor); err != nil {
		return err
	}

	// Clean up messages (and their receipts, deliveries and idempotency rows) whose creation seq
	// is <= newFloor and that have zero remaining retained events in board_events.
	for _, msgID := range candidateMsgIDs {
		var one int
		err := conn.QueryRowContext(ctx, `SELECT 1 FROM board_events WHERE msg_id = ? LIMIT 1`, msgID).Scan(&one)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var msgSeq int64
		err = conn.QueryRowContext(ctx, `SELECT seq FROM board_messages WHERE id = ?`, msgID).Scan(&msgSeq)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if msgSeq > newFloor {
			continue
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM board_receipts WHERE msg_id = ?`, msgID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM board_deliveries WHERE msg_id = ?`, msgID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM board_idempotency WHERE msg_id = ?`, msgID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM board_messages WHERE id = ?`, msgID); err != nil {
			return err
		}
	}
	return nil
}

// --- domain.BoardStore Implementation (12 methods) ---

// PostMessage validates, enforces IdempotencyGateSM, allocates seq via BoardLogSM,
// constructs MessageSM, appends board_events, and runs one bounded retention pass.
func (db *DB) PostMessage(ctx context.Context, input domain.PostInput) (domain.PostResult, error) {
	norm, err := input.Normalised()
	if err != nil {
		return domain.PostResult{}, err
	}
	digest := ""
	if norm.IdempotencyKey != "" {
		digest = norm.CanonicalDigest()
	}
	refsJSON, err := encodeRefsJSON(norm.Refs)
	if err != nil {
		return domain.PostResult{}, err
	}
	retCfg := db.effectiveBoardRetention()

	var result domain.PostResult
	err = db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
		now := db.boardNowUTC()
		nowStr := formatBoardTime(now)
		expiresAt, expErr := norm.ResolveExpiresAt(now)
		if expErr != nil {
			return expErr
		}

		var gateSM domain.IdempotencyGateSM
		if norm.IdempotencyKey != "" {
			var loadErr error
			gateSM, loadErr = loadIdempotencyGateSM(ctx, conn, norm.IdempotencyKey)
			if loadErr != nil {
				return loadErr
			}
			eval, evalErr := gateSM.Evaluate(norm.IdempotencyKey, digest)
			if evalErr != nil {
				return evalErr
			}
			if eval.Decision == domain.IdempotencyReplay {
				row, msgSM, msgErr := loadMessageRow(ctx, conn, eval.MsgID)
				if msgErr != nil {
					return msgErr
				}
				summaries, sumErr := loadReceiptSummaries(ctx, conn, []string{eval.MsgID})
				if sumErr != nil {
					return sumErr
				}
				msg := row.toDomainMessage(&msgSM, now)
				sum := summaries[eval.MsgID]
				msg.Receipts = &sum
				result = domain.PostResult{Message: msg, Idempotent: true}
				return nil
			}
		}

		logSM, nextMsgNum, loadErr := loadBoardLogSM(ctx, conn)
		if loadErr != nil {
			return loadErr
		}
		msgID := fmt.Sprintf("MSG-%d", nextMsgNum)
		nextMsgNum++
		seq := logSM.AllocateSeq()

		msgSM, smErr := domain.NewMessageSM(msgID, norm.From, norm.To, expiresAt)
		if smErr != nil {
			return smErr
		}
		msgSM.MaterializeExpiry(now)

		if _, execErr := conn.ExecContext(ctx, `
			INSERT INTO board_messages(
				id, seq, created_at, from_agent, to_agent, project, channel, ticket,
				kind, refs_json, body, state, expires_at, closed_at, closed_by
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '')`,
			msgSM.ID(), seq, nowStr, msgSM.From(), msgSM.To(), norm.Project, norm.Channel, norm.Ticket,
			string(norm.Kind), refsJSON, norm.Body, string(msgSM.StoredState()), formatBoardTimePtr(msgSM.ExpiresAt()),
		); execErr != nil {
			return execErr
		}

		if evErr := appendBoardEvent(ctx, conn, seq, domain.BoardEventMsgPosted, msgSM.ID(), msgSM.From(), msgSM.To(), nowStr); evErr != nil {
			return evErr
		}

		if norm.IdempotencyKey != "" {
			changed, commitErr := gateSM.Commit(norm.IdempotencyKey, digest, msgSM.ID())
			if commitErr != nil {
				return commitErr
			}
			if changed {
				if saveErr := saveIdempotencyGateSM(ctx, conn, &gateSM, nowStr); saveErr != nil {
					return saveErr
				}
			}
		}

		if compErr := compactBoardInTx(ctx, conn, &logSM, now, retCfg); compErr != nil {
			return compErr
		}
		if saveErr := saveBoardLogSM(ctx, conn, &logSM, nextMsgNum); saveErr != nil {
			return saveErr
		}

		row := storedMessageRow{
			id:        msgSM.ID(),
			seq:       seq,
			createdAt: nowStr,
			from:      msgSM.From(),
			to:        msgSM.To(),
			project:   norm.Project,
			channel:   norm.Channel,
			ticket:    norm.Ticket,
			kind:      norm.Kind,
			refs:      norm.Refs,
			body:      norm.Body,
		}
		msg := row.toDomainMessage(&msgSM, now)
		emptySum := domain.ReceiptSummary{}
		msg.Receipts = &emptySum
		result = domain.PostResult{Message: msg, Idempotent: false}
		return nil
	})
	if err != nil {
		return domain.PostResult{}, err
	}
	// The message is stored. A failed count must not turn that into an error.
	if audience, warning, err := db.boardAudience(ctx, result.Message); err != nil {
		result.Warning = fmt.Sprintf("audience not evaluated: %v", err)
	} else {
		result.Audience, result.Warning = &audience, warning
	}
	return result, nil
}

// RecordReceipt drives MessageSM.MaterializeExpiry(now) and ReceiptSM.Transition
// inside an IMMEDIATE transaction, allocating one BoardLogSM seq on real change.
func (db *DB) RecordReceipt(ctx context.Context, input domain.ReceiptInput) (domain.ReceiptResult, error) {
	if err := input.Validate(); err != nil {
		return domain.ReceiptResult{}, err
	}
	msgID := strings.TrimSpace(input.MsgID)
	by := strings.TrimSpace(input.By)
	reason := strings.TrimSpace(input.Reason)
	evKind, err := domain.ReceiptEventKindFromState(input.State)
	if err != nil {
		return domain.ReceiptResult{}, err
	}

	var (
		result    domain.ReceiptResult
		domainErr error
	)
	err = db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
		now := db.boardNowUTC()
		nowStr := formatBoardTime(now)

		_, msgSM, loadErr := loadMessageRow(ctx, conn, msgID)
		if loadErr != nil {
			return loadErr
		}
		expiredNow, matErr := materializeExpiryInTx(ctx, conn, &msgSM, now)
		if matErr != nil {
			return matErr
		}
		receiptSM, rLoadErr := loadReceiptSM(ctx, conn, msgID, by)
		if rLoadErr != nil {
			return rLoadErr
		}
		tr, trErr := receiptSM.Transition(&msgSM, domain.ReceiptEvent{
			Kind:   evKind,
			By:     by,
			Reason: reason,
			Now:    now,
		})
		if trErr != nil {
			if expiredNow {
				// Commit the already-true monotonic Open -> Expired materialization
				// (zero receipt/log writes occurred) and return the domain refusal.
				domainErr = trErr
				return nil
			}
			return trErr
		}
		if !tr.Changed {
			result = domain.ReceiptResult{
				Receipt:    receiptSM.Receipt(),
				Idempotent: true,
			}
			return nil
		}

		logSM, nextMsgNum, logErr := loadBoardLogSM(ctx, conn)
		if logErr != nil {
			return logErr
		}
		seq := logSM.AllocateSeq()
		if attErr := receiptSM.AttachSeq(seq); attErr != nil {
			return attErr
		}
		if saveErr := saveReceiptSM(ctx, conn, &receiptSM); saveErr != nil {
			return saveErr
		}
		if evErr := appendBoardEvent(ctx, conn, seq, domain.BoardEventReceipt, msgID, by, tr.Target, nowStr); evErr != nil {
			return evErr
		}
		if saveErr := saveBoardLogSM(ctx, conn, &logSM, nextMsgNum); saveErr != nil {
			return saveErr
		}
		result = domain.ReceiptResult{
			Receipt:    receiptSM.Receipt(),
			Idempotent: false,
		}
		return nil
	})
	if err != nil {
		return domain.ReceiptResult{}, err
	}
	if domainErr != nil {
		return domain.ReceiptResult{}, domainErr
	}
	return result, nil
}

// RecordReceiptBatch validates and applies all items atomically inside a single
// IMMEDIATE SQLite transaction. Any validation or SM refusal rolls back the
// entire batch so no partial receipts are ever committed.
func (db *DB) RecordReceiptBatch(ctx context.Context, items []domain.ReceiptInput) ([]domain.ReceiptResult, error) {
	if len(items) == 0 {
		return nil, &domain.BoardError{
			Code:    domain.CodeMsgInvalid,
			Message: "receipt batch must contain at least one item",
		}
	}
	type preparedItem struct {
		msgID  string
		by     string
		reason string
		evKind domain.ReceiptEventKind
	}
	prepared := make([]preparedItem, len(items))
	for i, input := range items {
		if err := input.Validate(); err != nil {
			return nil, err
		}
		evKind, err := domain.ReceiptEventKindFromState(input.State)
		if err != nil {
			return nil, err
		}
		prepared[i] = preparedItem{
			msgID:  strings.TrimSpace(input.MsgID),
			by:     strings.TrimSpace(input.By),
			reason: strings.TrimSpace(input.Reason),
			evKind: evKind,
		}
	}

	results := make([]domain.ReceiptResult, len(prepared))
	err := db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
		now := db.boardNowUTC()
		nowStr := formatBoardTime(now)
		logSM, nextMsgNum, logErr := loadBoardLogSM(ctx, conn)
		if logErr != nil {
			return logErr
		}
		logDirty := false

		for i, item := range prepared {
			_, msgSM, loadErr := loadMessageRow(ctx, conn, item.msgID)
			if loadErr != nil {
				return loadErr
			}
			if _, matErr := materializeExpiryInTx(ctx, conn, &msgSM, now); matErr != nil {
				return matErr
			}
			receiptSM, rLoadErr := loadReceiptSM(ctx, conn, item.msgID, item.by)
			if rLoadErr != nil {
				return rLoadErr
			}
			tr, trErr := receiptSM.Transition(&msgSM, domain.ReceiptEvent{
				Kind:   item.evKind,
				By:     item.by,
				Reason: item.reason,
				Now:    now,
			})
			if trErr != nil {
				return trErr
			}
			if !tr.Changed {
				results[i] = domain.ReceiptResult{
					Receipt:    receiptSM.Receipt(),
					Idempotent: true,
				}
				continue
			}

			seq := logSM.AllocateSeq()
			if attErr := receiptSM.AttachSeq(seq); attErr != nil {
				return attErr
			}
			if saveErr := saveReceiptSM(ctx, conn, &receiptSM); saveErr != nil {
				return saveErr
			}
			if evErr := appendBoardEvent(ctx, conn, seq, domain.BoardEventReceipt, item.msgID, item.by, tr.Target, nowStr); evErr != nil {
				return evErr
			}
			logDirty = true
			results[i] = domain.ReceiptResult{
				Receipt:    receiptSM.Receipt(),
				Idempotent: false,
			}
		}

		if logDirty {
			if saveErr := saveBoardLogSM(ctx, conn, &logSM, nextMsgNum); saveErr != nil {
				return saveErr
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// PollBoard performs one unified indexed board_events range scan returning
// {inbox, receipts, cursor, gap, floor_seq}. An unscoped poll that is not a peek
// also moves the agent's read position past what it returns, in the same
// transaction; nothing else moves it. Any poll that is not a peek records which
// of the returned messages the agent has now received.
//
// covers: AIRA-435
func (db *DB) PollBoard(ctx context.Context, input domain.PollInput) (domain.PollResult, error) {
	if err := input.Validate(); err != nil {
		return domain.PollResult{}, err
	}
	agent := strings.TrimSpace(input.Agent)
	receiptsFor := strings.TrimSpace(input.ReceiptsFor)
	limit := input.Limit
	if limit == 0 {
		limit = domain.DefaultMsgPollLimit
	}
	moves := !input.Peek && !input.Scoped()

	// Every poll is a contact, a peek included: the row is what makes the nudge
	// (a peek) and the poll it asks for agree.
	if err := db.recordBoardContact(ctx, agent, input.Workspaces); err != nil {
		return domain.PollResult{}, err
	}

	var result domain.PollResult
	var received []string
	var polledAt string
	run := func(conn *sql.Conn) error {
		now := db.boardNowUTC()
		nowStr := formatBoardTime(now)
		polledAt = nowStr
		logSM, _, err := loadBoardLogSM(ctx, conn)
		if err != nil {
			return err
		}
		since, err := loadReadSeq(ctx, conn, agent)
		if err != nil {
			return err
		}
		if input.Since != nil {
			since = *input.Since
		}

		win, err := logSM.CheckCursor(since)
		if err != nil {
			return err
		}
		gap := win.Status == domain.CursorWindowRetentionGap

		subSM, _, err := loadSubscriptionSM(ctx, conn, agent)
		if err != nil {
			return err
		}
		var effFilters domain.SubscriptionFilters
		var adhoc *domain.SubscriptionFilters
		if input.Filters != nil {
			effFilters, err = input.Filters.Normalised()
			if err != nil {
				return err
			}
			adhoc = &effFilters
		} else {
			effFilters = subSM.Filters()
			if receiptsFor != "" {
				effFilters.IncludeReceipts = true
			}
		}
		projects, _, err := loadBoardContacts(ctx, conn, agent)
		if err != nil {
			return err
		}
		reader := domain.NewBoardReader(subSM, adhoc, projects)
		own := domain.NewBoardReader(subSM, nil, projects)

		// Unified single indexed range scan over board_events joining board_messages
		// and current board_receipts (r.seq = e.seq filters out superseded receipt
		// transitions without emitting duplicates or future seq numbers).
		rows, err := conn.QueryContext(ctx, `
			SELECT
				e.seq, e.event_kind, e.msg_id, e.by_agent, e.target_agent,
				m.seq, m.created_at, m.from_agent, m.to_agent, m.project, m.channel, m.ticket,
				m.kind, m.refs_json, m.body, m.state, m.expires_at, m.closed_at, m.closed_by,
				r.state, r.reason, r.seq, r.updated_at
			FROM board_events e
			LEFT JOIN board_messages m
				ON e.event_kind IN ('msg_posted', 'msg_closed', 'msg_redacted') AND m.id = e.msg_id
			LEFT JOIN board_receipts r
				ON e.event_kind = 'receipt' AND r.msg_id = e.msg_id AND r.by_agent = e.by_agent AND r.seq = e.seq
			WHERE e.seq > ?
			ORDER BY e.seq ASC`, since)
		if err != nil {
			return err
		}

		inbox := make([]domain.Message, 0)
		receipts := make([]domain.Receipt, 0)
		seenInboxIdx := make(map[string]int)
		matchedCount := 0
		hasMore := false
		lastProcessedSeq := since

		for rows.Next() {
			var (
				evSeq                                        int64
				evKindStr, evMsgID, evByAgent, evTargetAgent string

				mSeq                                                                                                  sql.NullInt64
				mCreatedAt, mFrom, mTo, mProject, mChannel, mTicket, mKind, mRefs, mBody, mState, mExp, mClosed, mCBy sql.NullString
				rState, rReason, rUpdatedAt                                                                           sql.NullString
				rSeq                                                                                                  sql.NullInt64
			)
			if scanErr := rows.Scan(
				&evSeq, &evKindStr, &evMsgID, &evByAgent, &evTargetAgent,
				&mSeq, &mCreatedAt, &mFrom, &mTo, &mProject, &mChannel, &mTicket,
				&mKind, &mRefs, &mBody, &mState, &mExp, &mClosed, &mCBy,
				&rState, &rReason, &rSeq, &rUpdatedAt,
			); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}

			evKind := domain.BoardEventKind(evKindStr)
			switch evKind {
			case domain.BoardEventMsgPosted, domain.BoardEventMsgClosed, domain.BoardEventMsgRedacted:
				if receiptsFor != "" || !mSeq.Valid {
					lastProcessedSeq = evSeq
					continue
				}
				row, msgSM, rErr := restoreMessageFromColumns(
					evMsgID, mSeq.Int64, mCreatedAt.String, mFrom.String, mTo.String,
					mProject.String, mChannel.String, mTicket.String, mKind.String,
					mRefs.String, mBody.String, mState.String, mExp.String, mClosed.String, mCBy.String,
				)
				if rErr != nil {
					_ = rows.Close()
					return rErr
				}
				msg := row.toDomainMessage(&msgSM, now)
				if !reader.Receives(msg) {
					lastProcessedSeq = evSeq
					continue
				}
				if idx, dup := seenInboxIdx[msg.ID]; dup {
					inbox[idx] = msg
					lastProcessedSeq = evSeq
					continue
				}
				if matchedCount >= limit {
					hasMore = true
					break
				}
				seenInboxIdx[msg.ID] = len(inbox)
				inbox = append(inbox, msg)
				matchedCount++
				lastProcessedSeq = evSeq

			case domain.BoardEventReceipt:
				if !rSeq.Valid {
					// Superseded receipt event; newer state appears at r.seq.
					lastProcessedSeq = evSeq
					continue
				}
				if receiptsFor != "" && evMsgID != receiptsFor {
					lastProcessedSeq = evSeq
					continue
				}
				if !domain.MatchReceiptWithFilters(effFilters, evTargetAgent, agent) {
					lastProcessedSeq = evSeq
					continue
				}
				if matchedCount >= limit {
					hasMore = true
					break
				}
				updatedAt, tErr := parseOptionalBoardTime(rUpdatedAt.String)
				if tErr != nil {
					_ = rows.Close()
					return tErr
				}
				var ts time.Time
				if updatedAt != nil {
					ts = *updatedAt
				}
				rsm, rErr := domain.RestoreReceiptSM(evMsgID, evByAgent, domain.ReceiptState(rState.String), rReason.String, rSeq.Int64, ts)
				if rErr != nil {
					_ = rows.Close()
					return rErr
				}
				receipts = append(receipts, rsm.Receipt())
				matchedCount++
				lastProcessedSeq = evSeq

			default:
				lastProcessedSeq = evSeq
			}
			if hasMore {
				break
			}
		}
		if rowErr := rows.Err(); rowErr != nil {
			_ = rows.Close()
			return rowErr
		}
		if closeErr := rows.Close(); closeErr != nil {
			return closeErr
		}

		scanEndSeq := logSM.NextSeq()
		if hasMore {
			scanEndSeq = lastProcessedSeq
		}

		// Attach read-only ReceiptSummary projection and preview truncation to inbox messages.
		if len(inbox) > 0 {
			ids := make([]string, len(inbox))
			for i := range inbox {
				ids[i] = inbox[i].ID
			}
			summaries, sumErr := loadReceiptSummaries(ctx, conn, ids)
			if sumErr != nil {
				return sumErr
			}
			for i := range inbox {
				if !input.Peek && inbox[i].State != domain.MessageStateRedacted && own.Recipient(inbox[i]) {
					received = append(received, inbox[i].ID)
				}
				sum := summaries[inbox[i].ID]
				inbox[i].Receipts = &sum
				if !input.Full {
					inbox[i] = inbox[i].Preview(domain.MsgBodyPreviewBytes)
				}
			}
		}

		if moves && scanEndSeq > since {
			if err := advanceReadSeq(ctx, conn, agent, scanEndSeq, nowStr); err != nil {
				return err
			}
			if err := saveDeliveries(ctx, conn, agent, received, nowStr); err != nil {
				return err
			}
		}

		res := domain.PollResult{
			Cursor:   scanEndSeq,
			Inbox:    inbox,
			Receipts: receipts,
		}
		if len(inbox) > 0 || len(receipts) > 0 || gap || hasMore {
			res.NextSeq = logSM.NextSeq()
			res.Gap = gap
			res.FloorSeq = win.FloorSeq
			res.HasMore = hasMore
		}
		result = res
		return nil
	}

	if !moves {
		if err := db.withBoardRead(ctx, run); err != nil {
			return domain.PollResult{}, err
		}
		if len(received) == 0 {
			return result, nil
		}
		// Not part of the scan's transaction: a scoped wait scans at every board
		// event and must not take the write lock each time.
		return result, db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
			return saveDeliveries(ctx, conn, agent, received, polledAt)
		})
	}
	if err := db.withBoardImmediate(ctx, run); err != nil {
		return domain.PollResult{}, err
	}
	return result, nil
}

// Subscribe replaces an agent's declarative SubscriptionSM filters.
func (db *DB) Subscribe(ctx context.Context, input domain.SubscribeInput) (domain.SubscriptionRecord, error) {
	if err := input.Validate(); err != nil {
		return domain.SubscriptionRecord{}, err
	}
	agent := strings.TrimSpace(input.Agent)

	var rec domain.SubscriptionRecord
	err := db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
		nowStr := formatBoardTime(db.boardNowUTC())
		subSM, updatedAt, err := loadSubscriptionSM(ctx, conn, agent)
		if err != nil {
			return err
		}
		changed, err := subSM.Subscribe(input.Filters)
		if err != nil {
			return err
		}
		if changed {
			updatedAt = nowStr
			if saveErr := saveSubscriptionSM(ctx, conn, &subSM, updatedAt); saveErr != nil {
				return saveErr
			}
		}
		rec = domain.SubscriptionRecord{
			Agent:     subSM.Agent(),
			Active:    subSM.Active(),
			Filters:   subSM.Filters(),
			UpdatedAt: updatedAt,
		}
		return nil
	})
	if err != nil {
		return domain.SubscriptionRecord{}, err
	}
	return rec, nil
}

// Unsubscribe stores the agent's choice to get no broadcasts (idempotent).
func (db *DB) Unsubscribe(ctx context.Context, agent string) (domain.SubscriptionRecord, error) {
	agent = strings.TrimSpace(agent)
	if err := domain.RequireBoardAgent(agent); err != nil {
		return domain.SubscriptionRecord{}, err
	}
	var rec domain.SubscriptionRecord
	err := db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
		subSM, _, err := loadSubscriptionSM(ctx, conn, agent)
		if err != nil {
			return err
		}
		if subSM.Unsubscribe() {
			if saveErr := saveSubscriptionSM(ctx, conn, &subSM, formatBoardTime(db.boardNowUTC())); saveErr != nil {
				return saveErr
			}
		}
		rec = domain.SubscriptionRecord{
			Agent:   subSM.Agent(),
			Active:  subSM.Active(),
			Filters: subSM.Filters(),
		}
		return nil
	})
	if err != nil {
		return domain.SubscriptionRecord{}, err
	}
	return rec, nil
}

// GetSubscription returns an agent's SubscriptionSM view (default filters when Absent).
func (db *DB) GetSubscription(ctx context.Context, agent string) (domain.SubscriptionRecord, error) {
	agent = strings.TrimSpace(agent)
	if err := domain.RequireBoardAgent(agent); err != nil {
		return domain.SubscriptionRecord{}, err
	}
	var rec domain.SubscriptionRecord
	err := db.withBoardRead(ctx, func(conn *sql.Conn) error {
		subSM, updatedAt, err := loadSubscriptionSM(ctx, conn, agent)
		if err != nil {
			return err
		}
		rec = domain.SubscriptionRecord{
			Agent:     subSM.Agent(),
			Active:    subSM.Active(),
			Filters:   subSM.Filters(),
			UpdatedAt: updatedAt,
		}
		return nil
	})
	if err != nil {
		return domain.SubscriptionRecord{}, err
	}
	return rec, nil
}

// ListMessages queries board_messages with indexed filters, resolving effective
// state strictly through MessageSM.Resolve(now) and projecting ReceiptSummary.
func (db *DB) ListMessages(ctx context.Context, input domain.ListMessagesInput) ([]domain.Message, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}
	project := strings.TrimSpace(input.Project)
	channel := strings.TrimSpace(input.Channel)
	ticket := strings.TrimSpace(input.Ticket)
	from := strings.TrimSpace(input.From)
	to := strings.TrimSpace(input.To)
	stateFilter := strings.ToLower(strings.TrimSpace(input.State))
	if stateFilter == "" {
		stateFilter = string(domain.MessageStateOpen)
	}
	limit := input.Limit
	if limit == 0 {
		limit = domain.DefaultMsgListLimit
	}
	now := db.boardNowUTC()

	where := []string{"seq > ?"}
	args := []any{input.Since}
	if project != "" {
		where = append(where, "project = ?")
		args = append(args, project)
	}
	if channel != "" {
		where = append(where, "channel = ?")
		args = append(args, channel)
	}
	if ticket != "" {
		where = append(where, "ticket = ?")
		args = append(args, ticket)
	}
	if from != "" {
		where = append(where, "from_agent = ?")
		args = append(args, from)
	}
	if to != "" {
		where = append(where, "to_agent = ?")
		args = append(args, to)
	}
	switch stateFilter {
	case string(domain.MessageStateOpen):
		where = append(where, "state = 'open'")
	case string(domain.MessageStateExpired):
		where = append(where, "state IN ('open', 'expired')")
	case string(domain.MessageStateClosed):
		where = append(where, "state = 'closed'")
	case string(domain.MessageStateRedacted):
		where = append(where, "state = 'redacted'")
	case "all":
	}

	query := `
		SELECT id, seq, created_at, from_agent, to_agent, project, channel, ticket,
		       kind, refs_json, body, state, expires_at, closed_at, closed_by
		FROM board_messages
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY seq ASC`

	out := make([]domain.Message, 0)
	err := db.withBoardRead(ctx, func(conn *sql.Conn) error {
		if input.Since > 0 {
			logSM, _, logErr := loadBoardLogSM(ctx, conn)
			if logErr != nil {
				return logErr
			}
			if _, chkErr := logSM.CheckCursor(input.Since); chkErr != nil {
				return chkErr
			}
		}
		rows, err := conn.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var (
				id, createdAt, f, t, proj, ch, tkt, kindStr, refsJSON, body, stateStr, expStr, closedStr, closedBy string
				seq                                                                                                int64
			)
			if scanErr := rows.Scan(&id, &seq, &createdAt, &f, &t, &proj, &ch, &tkt,
				&kindStr, &refsJSON, &body, &stateStr, &expStr, &closedStr, &closedBy); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			row, msgSM, rErr := restoreMessageFromColumns(
				id, seq, createdAt, f, t, proj, ch, tkt, kindStr, refsJSON, body, stateStr, expStr, closedStr, closedBy,
			)
			if rErr != nil {
				_ = rows.Close()
				return rErr
			}
			msg := row.toDomainMessage(&msgSM, now)
			if stateFilter != "all" && string(msg.State) != stateFilter {
				continue
			}
			out = append(out, msg)
			if len(out) >= limit {
				break
			}
		}
		if rowErr := rows.Err(); rowErr != nil {
			_ = rows.Close()
			return rowErr
		}
		if closeErr := rows.Close(); closeErr != nil {
			return closeErr
		}
		if len(out) == 0 {
			return nil
		}
		ids := make([]string, len(out))
		for i := range out {
			ids[i] = out[i].ID
		}
		summaries, sumErr := loadReceiptSummaries(ctx, conn, ids)
		if sumErr != nil {
			return sumErr
		}
		for i := range out {
			sum := summaries[out[i].ID]
			out[i].Receipts = &sum
			if !input.Full {
				out[i] = out[i].Preview(domain.MsgBodyPreviewBytes)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetMessage fetches one message with its resolved state, receipts, who received
// it and, for a broadcast, who would receive it now. When reader names a
// recipient, this is one more way it was given the message.
func (db *DB) GetMessage(ctx context.Context, msgID, reader string, full bool) (domain.Message, error) {
	msgID, reader = strings.TrimSpace(msgID), strings.TrimSpace(reader)
	if err := domain.ValidateMessageID(msgID); err != nil {
		return domain.Message{}, err
	}
	if reader != "" {
		if err := domain.ValidateBoardIdentity(reader); err != nil {
			return domain.Message{}, err
		}
	}
	now := db.boardNowUTC()

	var msg domain.Message
	recipient := false
	load := func(conn *sql.Conn) error {
		row, msgSM, err := loadMessageRow(ctx, conn, msgID)
		if err != nil {
			return err
		}
		msg = row.toDomainMessage(&msgSM, now)
		if reader != "" && msg.State != domain.MessageStateRedacted {
			own, err := loadBoardReader(ctx, conn, reader)
			if err != nil {
				return err
			}
			recipient = own.Recipient(msg)
		}
		if msg.ReceiptItems, err = loadReceiptsForMessage(ctx, conn, msgID); err != nil {
			return err
		}
		if msg.Deliveries, err = loadDeliveries(ctx, conn, msgID); err != nil {
			return err
		}
		if msg.To == "" {
			if msg.Audience, _, err = loadAudience(ctx, conn, msg, now); err != nil {
				return err
			}
		}
		sum := domain.SummarizeReceipts(msg.ReceiptItems)
		sum.Received = len(msg.Deliveries)
		msg.Receipts = &sum
		if !full {
			msg = msg.Preview(domain.MsgBodyPreviewBytes)
		}
		return nil
	}
	err := db.withBoardRead(ctx, load)
	if err == nil && recipient && !slices.ContainsFunc(msg.Deliveries, func(d domain.Delivery) bool { return d.Agent == reader }) {
		err = db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
			if err := saveDeliveries(ctx, conn, reader, []string{msgID}, formatBoardTime(now)); err != nil {
				return err
			}
			return load(conn)
		})
	}
	if err != nil {
		return domain.Message{}, err
	}
	return msg, nil
}

// CloseMessage drives MessageSM.MaterializeExpiry(now) and MessageSM.Transition(Close)
// inside an IMMEDIATE transaction, emitting msg_closed on real state change.
func (db *DB) CloseMessage(ctx context.Context, input domain.CloseInput) (domain.CloseResult, error) {
	if err := input.Validate(); err != nil {
		return domain.CloseResult{}, err
	}
	msgID := strings.TrimSpace(input.MsgID)
	by := strings.TrimSpace(input.By)

	var (
		result    domain.CloseResult
		domainErr error
	)
	err := db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
		now := db.boardNowUTC()
		nowStr := formatBoardTime(now)

		row, msgSM, err := loadMessageRow(ctx, conn, msgID)
		if err != nil {
			return err
		}
		expiredNow, matErr := materializeExpiryInTx(ctx, conn, &msgSM, now)
		if matErr != nil {
			return matErr
		}
		tr, trErr := msgSM.Transition(domain.MessageEvent{
			Kind:  domain.MessageEventClose,
			By:    by,
			Force: input.Force,
			Now:   now,
		})
		if trErr != nil {
			if expiredNow {
				domainErr = trErr
				return nil
			}
			return trErr
		}
		if tr.Changed {
			if _, execErr := conn.ExecContext(ctx, `
				UPDATE board_messages
				SET state = ?, closed_at = ?, closed_by = ?
				WHERE id = ?`,
				string(msgSM.StoredState()), formatBoardTimePtr(msgSM.ClosedAt()), msgSM.ClosedBy(), msgSM.ID(),
			); execErr != nil {
				return execErr
			}
			if tr.EmitEvent {
				logSM, nextMsgNum, logErr := loadBoardLogSM(ctx, conn)
				if logErr != nil {
					return logErr
				}
				seq := logSM.AllocateSeq()
				if evErr := appendBoardEvent(ctx, conn, seq, tr.EventKind, msgSM.ID(), by, msgSM.To(), nowStr); evErr != nil {
					return evErr
				}
				if saveErr := saveBoardLogSM(ctx, conn, &logSM, nextMsgNum); saveErr != nil {
					return saveErr
				}
			}
		}

		summaries, sumErr := loadReceiptSummaries(ctx, conn, []string{msgID})
		if sumErr != nil {
			return sumErr
		}
		msg := row.toDomainMessage(&msgSM, now)
		sum := summaries[msgID]
		msg.Receipts = &sum
		result = domain.CloseResult{
			Message:    msg,
			Idempotent: !tr.Changed,
		}
		return nil
	})
	if err != nil {
		return domain.CloseResult{}, err
	}
	if domainErr != nil {
		return domain.CloseResult{}, domainErr
	}
	return result, nil
}

// RedactMessage drives MessageSM.MaterializeExpiry(now) and MessageSM.Transition(Redact),
// overwriting body with "[redacted]" and emitting msg_redacted on real change.
func (db *DB) RedactMessage(ctx context.Context, input domain.RedactInput) (domain.RedactResult, error) {
	if err := input.Validate(); err != nil {
		return domain.RedactResult{}, err
	}
	msgID := strings.TrimSpace(input.MsgID)
	by := strings.TrimSpace(input.By)

	var result domain.RedactResult
	err := db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
		now := db.boardNowUTC()
		nowStr := formatBoardTime(now)

		row, msgSM, err := loadMessageRow(ctx, conn, msgID)
		if err != nil {
			return err
		}
		if _, matErr := materializeExpiryInTx(ctx, conn, &msgSM, now); matErr != nil {
			return matErr
		}
		tr, trErr := msgSM.Transition(domain.MessageEvent{
			Kind: domain.MessageEventRedact,
			By:   by,
			Now:  now,
		})
		if trErr != nil {
			return trErr
		}
		if tr.Changed {
			if _, execErr := conn.ExecContext(ctx, `
				UPDATE board_messages
				SET state = ?, body = ?, closed_at = '', closed_by = ''
				WHERE id = ?`,
				string(msgSM.StoredState()), domain.RedactedMsgBody, msgSM.ID(),
			); execErr != nil {
				return execErr
			}
			row.body = domain.RedactedMsgBody
			if tr.EmitEvent {
				logSM, nextMsgNum, logErr := loadBoardLogSM(ctx, conn)
				if logErr != nil {
					return logErr
				}
				seq := logSM.AllocateSeq()
				if evErr := appendBoardEvent(ctx, conn, seq, tr.EventKind, msgSM.ID(), by, msgSM.To(), nowStr); evErr != nil {
					return evErr
				}
				if saveErr := saveBoardLogSM(ctx, conn, &logSM, nextMsgNum); saveErr != nil {
					return saveErr
				}
			}
		}

		summaries, sumErr := loadReceiptSummaries(ctx, conn, []string{msgID})
		if sumErr != nil {
			return sumErr
		}
		msg := row.toDomainMessage(&msgSM, now)
		sum := summaries[msgID]
		msg.Receipts = &sum
		result = domain.RedactResult{
			Message:    msg,
			Idempotent: !tr.Changed,
		}
		return nil
	})
	if err != nil {
		return domain.RedactResult{}, err
	}
	return result, nil
}

// TicketThreadSummary computes the compact {open, unacked, total} projection for
// a ticket using idx_board_messages_ticket_seq and MessageSM.Resolve(now).
func (db *DB) TicketThreadSummary(ctx context.Context, ticketID string) (domain.TicketThreadSummary, error) {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return domain.TicketThreadSummary{}, nil
	}
	if err := domain.ValidateBoardLabel("ticket", ticketID); err != nil {
		return domain.TicketThreadSummary{}, err
	}
	now := db.boardNowUTC()

	summary := domain.TicketThreadSummary{Ticket: ticketID}
	err := db.withBoardRead(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `
			SELECT id, seq, created_at, from_agent, to_agent, project, channel, ticket,
			       kind, refs_json, body, state, expires_at, closed_at, closed_by
			FROM board_messages
			WHERE ticket = ?
			ORDER BY seq ASC`, ticketID)
		if err != nil {
			return err
		}
		var openIDs []string
		for rows.Next() {
			var (
				id, createdAt, f, t, proj, ch, tkt, kindStr, refsJSON, body, stateStr, expStr, closedStr, closedBy string
				seq                                                                                                int64
			)
			if scanErr := rows.Scan(&id, &seq, &createdAt, &f, &t, &proj, &ch, &tkt,
				&kindStr, &refsJSON, &body, &stateStr, &expStr, &closedStr, &closedBy); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			_, msgSM, rErr := restoreMessageFromColumns(
				id, seq, createdAt, f, t, proj, ch, tkt, kindStr, refsJSON, body, stateStr, expStr, closedStr, closedBy,
			)
			if rErr != nil {
				_ = rows.Close()
				return rErr
			}
			summary.Total++
			if msgSM.Resolve(now) == domain.MessageStateOpen {
				summary.Open++
				openIDs = append(openIDs, id)
			}
		}
		if rowErr := rows.Err(); rowErr != nil {
			_ = rows.Close()
			return rowErr
		}
		if closeErr := rows.Close(); closeErr != nil {
			return closeErr
		}
		if len(openIDs) == 0 {
			return nil
		}

		ackedCount := 0
		const chunkSize = 500
		for start := 0; start < len(openIDs); start += chunkSize {
			end := start + chunkSize
			if end > len(openIDs) {
				end = len(openIDs)
			}
			chunk := openIDs[start:end]
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			var n int
			if qErr := conn.QueryRowContext(ctx, `
				SELECT COUNT(DISTINCT msg_id)
				FROM board_receipts
				WHERE msg_id IN (`+placeholders+`)`, args...,
			).Scan(&n); qErr != nil {
				return qErr
			}
			ackedCount += n
		}
		summary.Unacked = summary.Open - ackedCount
		return nil
	})
	if err != nil {
		return domain.TicketThreadSummary{}, err
	}
	return summary, nil
}
