package store

import (
	"context"
	"time"
)

// confineObserveRetentionAge bounds confine_admit_observations and
// confine_memory_samples (AIRA-413); PruneConfineTables applies it.
const confineObserveRetentionAge = 30 * 24 * time.Hour

// LeaseTally is a set of granted leases as the admission ledger counts them.
type LeaseTally struct {
	Count       int64
	BookedBytes int64
	BookedCPU   int64
}

// AdmitObservation is one admission decision beside what the measured-memory
// rule would have decided (AIRA-413). A nil measurement is stored as NULL and
// means unevaluated, never zero.
type AdmitObservation struct {
	DecidedAt  time.Time
	MeasuredAt time.Time
	WaiterSeq  int64
	ScopeID    string
	IsWorker   bool
	// Decision is "granted" or "queued"; Reason says why a queued one waits.
	Decision    string
	Reason      string
	WaitedMS    int64
	BookedBytes int64
	CapBytes    int64
	BookedCPU   int64

	SliceAnonBytes       *int64
	SliceLimitBytes      *int64
	MemAvailableBytes    *int64
	SwapUsedBytes        *int64
	PredictedBytes       *int64
	PredictedBasis       string
	RecentPredictedBytes *int64
	// SliceVerdict and FreeVerdict are "fits", "refuses" or "unevaluated".
	SliceVerdict string
	FreeVerdict  string

	Workers LeaseTally
	Leases  LeaseTally
}

// MemorySample is the once-a-minute machine record (AIRA-413). OutsideAnonJSON
// is an object of cgroup name to bytes, "" when it could not be read.
type MemorySample struct {
	At                time.Time
	MemAvailableBytes *int64
	MemTotalBytes     *int64
	SwapUsedBytes     *int64
	SliceAnonBytes    *int64
	SliceFileBytes    *int64
	OutsideAnonJSON   string
	Leases            LeaseTally
	CPUTotal          int64
	Queued            int64
	// LostObservations counts decisions that could not be recorded since the
	// daemon started.
	LostObservations int64
}

// RecordAdmitObservations appends the decisions of one evaluator pass.
func (db *DB) RecordAdmitObservations(ctx context.Context, rows []AdmitObservation) error {
	conn, err := db.getConfineDB(ctx)
	if err != nil {
		return translateDBError(err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return translateDBError(err)
	}
	defer tx.Rollback()
	for _, row := range rows {
		if _, err := tx.ExecContext(ctx, `INSERT INTO confine_admit_observations (
			decided_at_ms, measured_at_ms, waiter_seq, scope_id, is_worker, decision, reason,
			waited_ms, booked_bytes, cap_bytes, booked_cpu,
			slice_anon_bytes, slice_limit_bytes, mem_available_bytes, swap_used_bytes,
			predicted_bytes, predicted_basis, recent_predicted_bytes, slice_verdict, free_verdict,
			worker_leases, worker_booked_bytes, worker_booked_cpu,
			all_leases, all_booked_bytes, all_booked_cpu
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			row.DecidedAt.UnixMilli(), row.MeasuredAt.UnixMilli(), row.WaiterSeq, row.ScopeID, row.IsWorker, row.Decision, row.Reason,
			row.WaitedMS, row.BookedBytes, row.CapBytes, row.BookedCPU,
			nullableInt64(row.SliceAnonBytes), nullableInt64(row.SliceLimitBytes), nullableInt64(row.MemAvailableBytes), nullableInt64(row.SwapUsedBytes),
			nullableInt64(row.PredictedBytes), row.PredictedBasis, nullableInt64(row.RecentPredictedBytes), row.SliceVerdict, row.FreeVerdict,
			row.Workers.Count, row.Workers.BookedBytes, row.Workers.BookedCPU,
			row.Leases.Count, row.Leases.BookedBytes, row.Leases.BookedCPU,
		); err != nil {
			return translateDBError(err)
		}
	}
	return translateDBError(tx.Commit())
}

// RecordMemorySample stores one minute sample.
func (db *DB) RecordMemorySample(ctx context.Context, sample MemorySample) error {
	conn, err := db.getConfineDB(ctx)
	if err != nil {
		return translateDBError(err)
	}
	var outside any
	if sample.OutsideAnonJSON != "" {
		outside = sample.OutsideAnonJSON
	}
	_, err = conn.ExecContext(ctx, `INSERT OR REPLACE INTO confine_memory_samples (
		at_ms, mem_available_bytes, mem_total_bytes, swap_used_bytes, slice_anon_bytes, slice_file_bytes,
		outside_anon, leases, booked_bytes, cpu_booked, cpu_total, queued, lost_observations
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		sample.At.UnixMilli(), nullableInt64(sample.MemAvailableBytes), nullableInt64(sample.MemTotalBytes), nullableInt64(sample.SwapUsedBytes),
		nullableInt64(sample.SliceAnonBytes), nullableInt64(sample.SliceFileBytes), outside,
		sample.Leases.Count, sample.Leases.BookedBytes, sample.Leases.BookedCPU, sample.CPUTotal, sample.Queued, sample.LostObservations)
	return translateDBError(err)
}
