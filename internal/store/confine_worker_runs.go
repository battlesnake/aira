package store

import (
	"context"
	"errors"
	"strings"
	"time"
)

// ConfineWorkerRun is one suite worker's lease as the daemon saw it end (AIRA-449). The
// daemon creates and tears down a worker's scope itself, so it reads the scope's CPU
// there, and no client reports it. A nil field is unevaluated, never zero: CPUUsec when
// cpu.stat could not be read (the supervisor removed the scope first), WallMS when the
// lease was re-established after a daemon restart and its start is not known.
type ConfineWorkerRun struct {
	ScopeID       string
	ParentScopeID string
	EndedAt       time.Time
	WallMS        *int64
	BookedCPU     int64
	CPUUsec       *int64
}

// RecordConfineWorkerRun stores one ended worker lease. confine_worker_runs is kept as
// long as the admission records (PruneConfineTables).
func (db *DB) RecordConfineWorkerRun(ctx context.Context, row ConfineWorkerRun) error {
	if strings.TrimSpace(row.ScopeID) == "" {
		return errors.New("E_DAEMON_PROTOCOL: confine worker run scope_id is empty")
	}
	conn, err := db.getConfineDB(ctx)
	if err != nil {
		return translateDBError(err)
	}
	_, err = conn.ExecContext(ctx, `INSERT OR REPLACE INTO confine_worker_runs (
		scope_id, parent_scope_id, ended_at_ms, wall_ms, booked_cpu, cpu_usec
	) VALUES (?,?,?,?,?,?)`,
		row.ScopeID, row.ParentScopeID, row.EndedAt.UnixMilli(),
		nullableNonNegInt64(row.WallMS), row.BookedCPU, nullableNonNegInt64(row.CPUUsec))
	return translateDBError(err)
}
