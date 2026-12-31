package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"aira/internal/domain"
)

// boardSession is what the board knows about one agent: what it has read, what
// it was told, and when it was last woken.
//
// covers: AIRA-435
type boardSession struct {
	agent       string
	readSeq     int64
	notifiedSeq int64
	notifiedAt  time.Time
	wokenAt     time.Time
	woken       domain.Wake
	wakesUnread int
	harness     string
	sessionID   string
}

// lastWake is the last attempt to wake the agent, nil when there was none.
func (s boardSession) lastWake() *domain.Wake {
	if s.wokenAt.IsZero() {
		return nil
	}
	last := s.woken
	last.At = s.wokenAt.Format(time.RFC3339)
	return &last
}

func loadBoardSession(ctx context.Context, conn *sql.Conn, agent string) (boardSession, error) {
	s := boardSession{agent: agent}
	var notifiedAt, wokenAt string
	err := conn.QueryRowContext(ctx, `
		SELECT read_seq, notified_seq, notified_at, woken_at, woken_via, woken_result, woken_reason, wakes_unread, harness, session_id
		FROM board_cursors WHERE agent = ?`, agent).
		Scan(&s.readSeq, &s.notifiedSeq, &notifiedAt, &wokenAt, &s.woken.Via, &s.woken.Result, &s.woken.Reason, &s.wakesUnread, &s.harness, &s.sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if s.notifiedAt, err = parseBoardTime(notifiedAt); err != nil {
		return s, err
	}
	s.wokenAt, err = parseBoardTime(wokenAt)
	return s, err
}

// parseBoardTime reads a stored time; "" is the zero time.
func parseBoardTime(raw string) (time.Time, error) {
	at, err := parseOptionalBoardTime(raw)
	if at == nil {
		return time.Time{}, err
	}
	return *at, err
}

func saveNotified(ctx context.Context, conn *sql.Conn, agent string, seq int64, at time.Time, nowStr string) error {
	_, err := conn.ExecContext(ctx, `
		INSERT INTO board_cursors(agent, notified_seq, notified_at, updated_at) VALUES(?, ?, ?, ?)
		ON CONFLICT(agent) DO UPDATE SET notified_seq = excluded.notified_seq, notified_at = excluded.notified_at`,
		agent, seq, formatBoardTime(at), nowStr)
	return err
}

// unreadBoard is what is unread for one agent now.
type unreadBoard struct {
	session boardSession
	reader  domain.BoardReader
	filters domain.SubscriptionFilters
	// projects maps the agent's projects to its first contact with each.
	projects map[string]time.Time
	head     int64
	// urgentSeq is the newest unread item worth a wake: an open direct message,
	// or a nack or done on one of the agent's posts. 0 when there is none.
	urgentSeq int64
}

func loadUnreadBoard(ctx context.Context, conn *sql.Conn, agent string, now time.Time) (unreadBoard, error) {
	var u unreadBoard
	logSM, _, err := loadBoardLogSM(ctx, conn)
	if err != nil {
		return u, err
	}
	u.head = logSM.NextSeq()
	if u.session, err = loadBoardSession(ctx, conn, agent); err != nil {
		return u, err
	}
	sub, _, err := loadSubscriptionSM(ctx, conn, agent)
	if err != nil {
		return u, err
	}
	if u.projects, _, err = loadBoardContacts(ctx, conn, agent); err != nil {
		return u, err
	}
	u.filters = sub.Filters()
	u.reader = domain.NewBoardReader(sub, nil, u.projects)
	if u.filters.IncludeDirect {
		err = conn.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(seq), 0) FROM board_messages
			WHERE to_agent = ?1 AND seq > ?2 AND from_agent <> ?1 AND state = 'open' AND (expires_at = '' OR julianday(expires_at) > julianday(?3))`,
			agent, u.session.readSeq, formatBoardTime(now)).Scan(&u.urgentSeq)
		if err != nil {
			return u, err
		}
	}
	if u.filters.IncludeReceipts {
		var seq int64
		err = conn.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(r.seq), 0) FROM board_receipts r JOIN board_messages m ON m.id = r.msg_id
			WHERE r.seq > ? AND r.state IN ('nack', 'done') AND m.from_agent = ?`,
			u.session.readSeq, agent).Scan(&seq)
		if err != nil {
			return u, err
		}
		u.urgentSeq = max(u.urgentSeq, seq)
	}
	return u, nil
}

func (u unreadBoard) scan(ctx context.Context, conn *sql.Conn, since int64, limit int, now time.Time, message func(domain.Message) bool, receiptAfter int64) (boardPage, error) {
	return scanBoard(ctx, conn, boardScan{
		since: since, limit: limit, now: now, message: message,
		receipt: func(seq int64, _, target string) bool {
			return seq > receiptAfter && domain.MatchReceiptWithFilters(u.filters, target, u.session.agent)
		},
	})
}

// untold reports whether something is unread that no notice has covered: it is
// newer than the last one, or it is a broadcast to a project that the agent
// entered since.
func (u unreadBoard) untold(ctx context.Context, conn *sql.Conn, now time.Time) (bool, error) {
	since := max(u.session.readSeq, u.session.notifiedSeq)
	for _, first := range u.projects {
		if first.After(u.session.notifiedAt) {
			since = u.session.readSeq
		}
	}
	page, err := u.scan(ctx, conn, since, 1, now, func(m domain.Message) bool {
		entered := m.To == "" && u.projects[m.Project].After(u.session.notifiedAt)
		return (m.Seq > u.session.notifiedSeq || entered) && u.reader.Receives(m)
	}, u.session.notifiedSeq)
	return len(page.inbox)+len(page.receipts) > 0, err
}

// counts says what the next unscoped poll returns.
func (u unreadBoard) counts(ctx context.Context, conn *sql.Conn, now time.Time) (domain.UnreadCounts, error) {
	page, err := u.scan(ctx, conn, u.session.readSeq, domain.DefaultMsgPollLimit, now, u.reader.Receives, 0)
	counts := domain.UnreadCounts{Receipts: len(page.receipts), AtLeast: page.more}
	for _, m := range page.inbox {
		if m.To != "" {
			counts.Direct++
		} else {
			counts.Subscribed++
		}
	}
	return counts, err
}

func (u unreadBoard) notice(ctx context.Context, conn *sql.Conn, now time.Time) (domain.GivenNotice, error) {
	counts, err := u.counts(ctx, conn, now)
	return domain.GivenNotice{
		Agent: u.session.agent, Text: domain.BoardNotice(u.session.agent, counts),
		Seq: u.head, At: now, PrevSeq: u.session.notifiedSeq, PrevAt: u.session.notifiedAt,
	}, err
}

// TakeNotice returns the notice a session is due at a turn start or end and
// records it as given; Text is empty when none is due. One is due when
// something unread is new since the last notice, or when a direct message, a
// nack or a done is still unread domain.BoardNoticeRepeat after it.
//
// covers: AIRA-435
func (db *DB) TakeNotice(ctx context.Context, in domain.HookCheckInput) (domain.GivenNotice, error) {
	agent := strings.TrimSpace(in.Agent)
	if err := domain.RequireBoardAgent(agent); err != nil {
		return domain.GivenNotice{}, err
	}
	if err := db.TouchBoardContact(ctx, agent, in.Workspaces); err != nil {
		return domain.GivenNotice{}, err
	}
	if err := db.saveHarnessSession(ctx, agent, in.Harness, in.SessionID); err != nil {
		return domain.GivenNotice{}, err
	}
	var notice domain.GivenNotice
	decide := func(conn *sql.Conn) error {
		now := db.boardNowUTC()
		notice = domain.GivenNotice{Agent: agent}
		u, err := loadUnreadBoard(ctx, conn, agent, now)
		if err != nil {
			return err
		}
		due := u.urgentSeq > 0 && now.Sub(u.session.notifiedAt) >= domain.BoardNoticeRepeat
		if !due {
			if due, err = u.untold(ctx, conn, now); err != nil || !due {
				return err
			}
		}
		notice, err = u.notice(ctx, conn, now)
		return err
	}
	// Most checks find nothing, so look first without the write lock.
	if err := db.withBoardRead(ctx, decide); err != nil || notice.Text == "" {
		return notice, err
	}
	err := db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
		if err := decide(conn); err != nil || notice.Text == "" {
			return err
		}
		return saveNotified(ctx, conn, agent, notice.Seq, notice.At, formatBoardTime(notice.At))
	})
	return notice, err
}

// WithdrawNotice puts back what the session had been told before n, unless it
// was told something else since. It is for a notice that did not arrive.
//
// covers: AIRA-435
func (db *DB) WithdrawNotice(ctx context.Context, n domain.GivenNotice) error {
	return db.withBoardImmediate(ctx, func(conn *sql.Conn) error { return withdrawNotice(ctx, conn, n) })
}

func withdrawNotice(ctx context.Context, conn *sql.Conn, n domain.GivenNotice) error {
	_, err := conn.ExecContext(ctx, `UPDATE board_cursors SET notified_seq = ?, notified_at = ? WHERE agent = ? AND notified_seq = ? AND notified_at = ?`,
		n.PrevSeq, formatBoardTime(n.PrevAt), n.Agent, n.Seq, formatBoardTime(n.At))
	return err
}

// saveHarnessSession remembers which harness session agent is.
func (db *DB) saveHarnessSession(ctx context.Context, agent, harness, sessionID string) error {
	if harness == "" || sessionID == "" {
		return nil
	}
	var known bool
	err := db.withBoardRead(ctx, func(conn *sql.Conn) error {
		s, err := loadBoardSession(ctx, conn, agent)
		known = s.harness == harness && s.sessionID == sessionID
		return err
	})
	if err != nil || known {
		return err
	}
	return db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO board_cursors(agent, harness, session_id, updated_at) VALUES(?, ?, ?, ?)
			ON CONFLICT(agent) DO UPDATE SET harness = excluded.harness, session_id = excluded.session_id`,
			agent, harness, sessionID, formatBoardTime(db.boardNowUTC()))
		return err
	})
}

// DecideWake says whether agent is to be woken now, through what route answers
// for its stored harness session. With act set, an attempt that is due is
// recorded, with its notice, before it is made: FinishWake must follow.
//
// covers: AIRA-435
func (db *DB) DecideWake(ctx context.Context, agent string, act bool, route func(harness string) domain.WakeRoute) (domain.WakeDecision, error) {
	var d domain.WakeDecision
	decide := func(conn *sql.Conn) error {
		now := db.boardNowUTC()
		u, err := loadUnreadBoard(ctx, conn, agent, now)
		if err != nil {
			return err
		}
		s := u.session
		d = domain.WakeDecision{SessionID: s.sessionID}
		d.Last, d.LastAt = s.lastWake(), s.wokenAt
		off, err := loadWakeOff(ctx, conn)
		if err != nil {
			return err
		}
		d.Wake, d.Attempt = domain.DecideWake(domain.WakeState{
			Off: off, UrgentSeq: u.urgentSeq, NotifiedSeq: s.notifiedSeq, NotifiedAt: s.notifiedAt,
			WokenAt: s.wokenAt, WakesUnread: s.wakesUnread,
		}, route(s.harness), now)
		if d.Attempt {
			d.Notice, err = u.notice(ctx, conn, now)
		}
		return err
	}
	// Most decisions make no attempt, so look first without the write lock.
	if err := db.withBoardRead(ctx, decide); err != nil || !act || !d.Attempt {
		return d, err
	}
	err := db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
		if err := decide(conn); err != nil || !d.Attempt {
			return err
		}
		at := formatBoardTime(d.Notice.At)
		if err := saveNotified(ctx, conn, agent, d.Notice.Seq, d.Notice.At, at); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `UPDATE board_cursors SET woken_at = ?, woken_via = ?, woken_result = ?, woken_reason = '', wakes_unread = wakes_unread + 1 WHERE agent = ?`,
			at, d.Wake.Via, string(d.Wake.Result), agent)
		return err
	})
	return d, err
}

// FinishWake records what an attempt came to. One that may have told nobody
// takes its notice back; one that was handed over lets a watcher be asked for
// again. A watcher that only connected does not: its end alone starts a turn.
func (db *DB) FinishWake(ctx context.Context, n domain.GivenNotice, outcome domain.WakeOutcome) error {
	return db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `UPDATE board_cursors SET woken_result = ?, woken_reason = ? WHERE agent = ? AND woken_at = ?`,
			string(outcome.Result), outcome.Reason, n.Agent, formatBoardTime(n.At)); err != nil {
			return err
		}
		if outcome.Result == domain.WakeHanded {
			_, err := conn.ExecContext(ctx, `UPDATE board_cursors SET watcher_asks = 0 WHERE agent = ? AND watcher_asks > 0`, n.Agent)
			return err
		}
		return withdrawNotice(ctx, conn, n)
	})
}

// WakeTargets lists the agents that the daemon itself can push to, that may have
// something unread worth a wake, and that have wakes left. The others are asked
// about when they connect.
func (db *DB) WakeTargets(ctx context.Context) ([]string, error) {
	var agents []string
	err := db.withBoardRead(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `
			SELECT agent FROM board_cursors c WHERE harness = 'codex' AND wakes_unread < ? AND (
				EXISTS (SELECT 1 FROM board_messages WHERE to_agent = c.agent AND seq > c.read_seq)
				OR EXISTS (SELECT 1 FROM board_receipts r JOIN board_messages m ON m.id = r.msg_id
					WHERE m.from_agent = c.agent AND r.seq > c.read_seq AND r.state IN ('nack', 'done')))`, domain.BoardWakeLimit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var agent string
			if err := rows.Scan(&agent); err != nil {
				return err
			}
			agents = append(agents, agent)
		}
		return rows.Err()
	})
	return agents, err
}

// AskForWatcher says whether agent is to be asked for a message watcher; the
// caller knows that none is connected. Asks at a turn end are counted, whatever
// comes of them, and end at domain.BoardWatcherAskLimit.
//
// covers: AIRA-435
func (db *DB) AskForWatcher(ctx context.Context, agent string, ask domain.WatcherAsk) (bool, error) {
	var off bool
	err := db.withBoardRead(ctx, func(conn *sql.Conn) (err error) {
		off, err = loadWakeOff(ctx, conn)
		return err
	})
	if err != nil || off || ask != domain.WatcherAskTurnEnd {
		return err == nil && !off, err
	}
	var counted int64
	err = db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `UPDATE board_cursors SET watcher_asks = watcher_asks + 1 WHERE agent = ? AND watcher_asks < ?`, agent, domain.BoardWatcherAskLimit)
		if err == nil {
			counted, err = res.RowsAffected()
		}
		return err
	})
	return counted == 1, err
}

func loadWakeOff(ctx context.Context, conn *sql.Conn) (bool, error) {
	var off bool
	err := conn.QueryRowContext(ctx, `SELECT int_val FROM board_meta WHERE key = 'wake_off'`).Scan(&off)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return off, err
}

// SetWakeOff stores the owner's switch for all wakes.
func (db *DB) SetWakeOff(ctx context.Context, off bool) error {
	return db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO board_meta(key, int_val) VALUES('wake_off', ?) ON CONFLICT(key) DO UPDATE SET int_val = excluded.int_val`, off)
		return err
	})
}

// boardScan selects board events after since that one agent sees.
type boardScan struct {
	since   int64
	limit   int
	now     time.Time
	message func(domain.Message) bool // nil: no messages
	receipt func(seq int64, msgID, target string) bool
}

// boardPage is what a scan found: at most limit items, more when others follow,
// and end, the last event it read.
type boardPage struct {
	inbox    []domain.Message
	receipts []domain.Receipt
	more     bool
	end      int64
}

// scanBoard reads the events after in.since in order. A poll and a notice's
// counts both use it, so they cannot disagree.
func scanBoard(ctx context.Context, conn *sql.Conn, in boardScan) (page boardPage, err error) {
	page.inbox, page.receipts, page.end = []domain.Message{}, []domain.Receipt{}, in.since
	// One indexed range scan over board_events. r.seq = e.seq drops superseded
	// receipt transitions.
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
		ORDER BY e.seq ASC`, in.since)
	if err != nil {
		return page, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	at := make(map[string]int) // message id -> index in page.inbox
	for rows.Next() {
		var (
			seq                                                                                                   int64
			kind, msgID, by, target                                                                               string
			mSeq, rSeq                                                                                            sql.NullInt64
			mCreatedAt, mFrom, mTo, mProject, mChannel, mTicket, mKind, mRefs, mBody, mState, mExp, mClosed, mCBy sql.NullString
			rState, rReason, rUpdatedAt                                                                           sql.NullString
		)
		if err := rows.Scan(
			&seq, &kind, &msgID, &by, &target,
			&mSeq, &mCreatedAt, &mFrom, &mTo, &mProject, &mChannel, &mTicket,
			&mKind, &mRefs, &mBody, &mState, &mExp, &mClosed, &mCBy,
			&rState, &rReason, &rSeq, &rUpdatedAt,
		); err != nil {
			return page, err
		}
		var msg *domain.Message
		var receipt *domain.Receipt
		switch {
		case mSeq.Valid && in.message != nil:
			row, msgSM, err := restoreMessageFromColumns(
				msgID, mSeq.Int64, mCreatedAt.String, mFrom.String, mTo.String,
				mProject.String, mChannel.String, mTicket.String, mKind.String,
				mRefs.String, mBody.String, mState.String, mExp.String, mClosed.String, mCBy.String,
			)
			if err != nil {
				return page, err
			}
			if m := row.toDomainMessage(&msgSM, in.now); in.message(m) {
				msg = &m
			}
		case rSeq.Valid && in.receipt(seq, msgID, target):
			updatedAt, err := parseBoardTime(rUpdatedAt.String)
			if err != nil {
				return page, err
			}
			rsm, err := domain.RestoreReceiptSM(msgID, by, domain.ReceiptState(rState.String), rReason.String, rSeq.Int64, updatedAt)
			if err != nil {
				return page, err
			}
			r := rsm.Receipt()
			receipt = &r
		}
		if msg != nil {
			if i, again := at[msg.ID]; again {
				page.inbox[i], page.end = *msg, seq
				continue
			}
		}
		if (msg != nil || receipt != nil) && len(page.inbox)+len(page.receipts) >= in.limit {
			page.more = true
			return page, nil
		}
		if msg != nil {
			at[msg.ID] = len(page.inbox)
			page.inbox = append(page.inbox, *msg)
		}
		if receipt != nil {
			page.receipts = append(page.receipts, *receipt)
		}
		page.end = seq
	}
	return page, rows.Err()
}
