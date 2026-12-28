package store

import (
	"context"
	"database/sql"
)

// boardSchemaDDL returns the strictly additive SQLite schema v3 statements for
// the AIRA global agent messageboard (docs/specs/aira-board-protocol-v1.md §2).
// All existing v2 tables remain untouched.
func boardSchemaDDL() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS board_meta (
            key     TEXT PRIMARY KEY,
            int_val INTEGER NOT NULL
        )`,
		`INSERT OR IGNORE INTO board_meta (key, int_val) VALUES
            ('next_seq',     0),
            ('floor_seq',    0),
            ('next_msg_num', 1)`,
		`CREATE TABLE IF NOT EXISTS board_messages (
            id         TEXT PRIMARY KEY,
            seq        INTEGER NOT NULL UNIQUE,
            created_at TEXT NOT NULL,
            from_agent TEXT NOT NULL,
            to_agent   TEXT NOT NULL DEFAULT '',
            project    TEXT NOT NULL DEFAULT '',
            channel    TEXT NOT NULL DEFAULT '',
            ticket     TEXT NOT NULL DEFAULT '',
            kind       TEXT NOT NULL,
            refs_json  TEXT NOT NULL DEFAULT '[]',
            body       TEXT NOT NULL,
            state      TEXT NOT NULL,
            expires_at TEXT NOT NULL DEFAULT '',
            closed_at  TEXT NOT NULL DEFAULT '',
            closed_by  TEXT NOT NULL DEFAULT ''
        )`,
		`CREATE INDEX IF NOT EXISTS idx_board_messages_seq
            ON board_messages (seq)`,
		`CREATE INDEX IF NOT EXISTS idx_board_messages_ticket_seq
            ON board_messages (ticket, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_board_messages_project_channel_seq
            ON board_messages (project, channel, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_board_messages_to_seq
            ON board_messages (to_agent, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_board_messages_from_seq
            ON board_messages (from_agent, seq)`,
		`CREATE TABLE IF NOT EXISTS board_idempotency (
            idempotency_key TEXT PRIMARY KEY,
            payload_digest  TEXT NOT NULL,
            msg_id          TEXT NOT NULL,
            created_at      TEXT NOT NULL
        )`,
		`CREATE INDEX IF NOT EXISTS idx_board_idempotency_msg_id
            ON board_idempotency (msg_id)`,
		`CREATE TABLE IF NOT EXISTS board_receipts (
            msg_id     TEXT NOT NULL,
            by_agent   TEXT NOT NULL,
            state      TEXT NOT NULL,
            reason     TEXT NOT NULL DEFAULT '',
            seq        INTEGER NOT NULL UNIQUE,
            updated_at TEXT NOT NULL,
            PRIMARY KEY (msg_id, by_agent)
        )`,
		`CREATE INDEX IF NOT EXISTS idx_board_receipts_seq
            ON board_receipts (seq)`,
		`CREATE TABLE IF NOT EXISTS board_cursors (
            agent         TEXT PRIMARY KEY,
            state         TEXT NOT NULL,
            committed_seq INTEGER NOT NULL,
            delivered_seq INTEGER NOT NULL,
            updated_at    TEXT NOT NULL
        )`,
		`CREATE TABLE IF NOT EXISTS board_subscriptions (
            agent        TEXT PRIMARY KEY,
            filters_json TEXT NOT NULL,
            updated_at   TEXT NOT NULL
        )`,
		`CREATE TABLE IF NOT EXISTS board_events (
            seq          INTEGER PRIMARY KEY,
            event_kind   TEXT NOT NULL,
            msg_id       TEXT NOT NULL,
            by_agent     TEXT NOT NULL,
            target_agent TEXT NOT NULL DEFAULT '',
            created_at   TEXT NOT NULL
        )`,
		`CREATE INDEX IF NOT EXISTS idx_board_events_msg_id
            ON board_events (msg_id)`,
	}
}

// migrateBoardV3 applies the additive board schema v3 DDL inside initDB's
// IMMEDIATE transaction.
func migrateBoardV3(ctx context.Context, conn *sql.Conn) error {
	for _, stmt := range boardSchemaDDL() {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// boardContactsDDL is schema v4: which agents polled the board, and from which
// projects ("" outside any). It holds what the board observed; what an agent
// chose is in board_subscriptions.
//
// covers: AIRA-425
const boardContactsDDL = `CREATE TABLE IF NOT EXISTS board_contacts (
            agent      TEXT NOT NULL,
            project    TEXT NOT NULL,
            first_seen TEXT NOT NULL,
            last_seen  TEXT NOT NULL,
            PRIMARY KEY (agent, project)
        )`
