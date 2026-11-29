package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"aira/internal/runner"
)

const (
	confineRunsRetentionAge     = 14 * 24 * time.Hour
	confineRunsRetentionMaxRows = 100_000
	confinePeakRetentionAge     = 30 * 24 * time.Hour
	defaultConfineStatsLimit    = 20
	maxConfineStatsLimit        = 1_000
)

// RecordConfineRun upserts one execution record into the machine-wide
// confine_runs ledger (AIRA-383).
func (db *DB) RecordConfineRun(ctx context.Context, row runner.ConfineRunReport) error {
	if db == nil || db.db == nil {
		return errors.New("E_DAEMON_UNAVAILABLE: state database is unavailable")
	}
	if strings.TrimSpace(row.ScopeID) == "" {
		return errors.New("E_DAEMON_PROTOCOL: confine-run scope_id is empty")
	}
	repo := row.Repo
	if repo == "" {
		repo = runner.RepoIdentityNone
	}
	oomKilled := 0
	if row.OOMKilled {
		oomKilled = 1
	}
	timedOut := 0
	if row.TimedOut {
		timedOut = 1
	}
	_, err := db.db.ExecContext(ctx, `INSERT OR REPLACE INTO confine_runs (
		scope_id, parent_scope_id, owner, repo, worktree_id, ticket_id, phase, label,
		command_key, argv_preview, enqueued_at_ms, started_at_ms, ended_at_ms,
		wait_ms, wall_ms, admit_outcome, wait_reason, containment, scope_integrity,
		exit_code, oom_killed, timed_out, terminated_by, booked_bytes, cap_bytes,
		cpu_reserved, reserve_basis, anon_peak_bytes, cgroup_peak_bytes,
		cpu_user_us, cpu_sys_us, rusage_maxrss_bytes
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		row.ScopeID, row.ParentScopeID, row.Owner, repo, row.WorktreeID, row.TicketID,
		row.Phase, row.Label, row.CommandKey, row.ArgvPreview, row.EnqueuedAtMS,
		row.StartedAtMS, row.EndedAtMS, row.WaitMS, row.WallMS, row.AdmitOutcome,
		row.WaitReason, row.Containment, row.ScopeIntegrity, row.ExitCode,
		oomKilled, timedOut, row.TerminatedBy, row.BookedBytes, row.CapBytes,
		row.CPUReserved, row.ReserveBasis,
		nullablePositiveInt64(row.AnonPeakBytes),
		nullablePositiveInt64(row.CgroupPeakBytes),
		nullableNonNegInt64(row.CPUUserUS),
		nullableNonNegInt64(row.CPUSysUS),
		nullablePositiveInt64(row.RusageMaxRSSBytes),
	)
	return translateDBError(err)
}

func nullablePositiveInt64(v *int64) any {
	if v == nil || *v <= 0 {
		return nil
	}
	return *v
}

func nullableNonNegInt64(v *int64) any {
	if v == nil || *v < 0 {
		return nil
	}
	return *v
}

// ResolveUnambiguousWorktreeTicket returns the single bound ticket_id in
// worktree_bindings for (repo, worktreeID) when exactly one binding exists,
// or "" when none or multiple bindings exist.
func (db *DB) ResolveUnambiguousWorktreeTicket(ctx context.Context, repo, worktreeID string) string {
	if db == nil || db.db == nil || len(repo) != 16 || repo == runner.RepoIdentityNone || worktreeID == "" {
		return ""
	}
	rows, err := db.db.QueryContext(ctx, `SELECT ticket_id FROM worktree_bindings WHERE project_id >= ? AND project_id <= ? AND worktree_id = ? LIMIT 2`, repo, repo+"\uffff", worktreeID)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var tickets []string
	for rows.Next() {
		var ticketID string
		if err := rows.Scan(&ticketID); err != nil {
			return ""
		}
		tickets = append(tickets, ticketID)
	}
	if rows.Err() != nil {
		return ""
	}
	if len(tickets) == 1 {
		return tickets[0]
	}
	return ""
}

// PruneConfineTables enforces machine-wide retention on confine_runs (14 days
// and newest 100,000 rows) and confine_peak_history (30 days UTC).
func (db *DB) PruneConfineTables(ctx context.Context, now time.Time) error {
	if db == nil || db.db == nil {
		return errors.New("E_DAEMON_UNAVAILABLE: state database is unavailable")
	}
	utc := now.UTC()
	runsCutoffMS := utc.Add(-confineRunsRetentionAge).UnixMilli()
	if _, err := db.db.ExecContext(ctx, `DELETE FROM confine_runs WHERE ended_at_ms < ?`, runsCutoffMS); err != nil {
		return translateDBError(err)
	}
	if err := db.pruneConfineRunsMaxRows(ctx, confineRunsRetentionMaxRows); err != nil {
		return err
	}
	peakCutoff := utc.Add(-confinePeakRetentionAge).Format("2006-01-02T15:04:05Z")
	if _, err := db.db.ExecContext(ctx, `DELETE FROM confine_peak_history WHERE at < ?`, peakCutoff); err != nil {
		return translateDBError(err)
	}
	return nil
}

func (db *DB) pruneConfineRunsMaxRows(ctx context.Context, maxRows int) error {
	if maxRows <= 0 {
		return nil
	}
	var cutoffEndedMS int64
	var cutoffScopeID string
	err := db.db.QueryRowContext(ctx,
		`SELECT ended_at_ms, scope_id FROM confine_runs ORDER BY ended_at_ms DESC, scope_id DESC LIMIT 1 OFFSET ?`,
		maxRows,
	).Scan(&cutoffEndedMS, &cutoffScopeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return translateDBError(err)
	}
	if _, err := db.db.ExecContext(ctx,
		`DELETE FROM confine_runs WHERE ended_at_ms < ? OR (ended_at_ms = ? AND scope_id <= ?)`,
		cutoffEndedMS, cutoffEndedMS, cutoffScopeID,
	); err != nil {
		return translateDBError(err)
	}
	return nil
}

// QueryConfineRunsStats queries confine_runs via s.db directly so both
// project-scoped and project-less callers share one implementation.
func (s *Store) QueryConfineRunsStats(ctx context.Context, filter runner.ConfineStatsFilter) (runner.ConfineStatsResult, error) {
	if s == nil || s.db == nil {
		return runner.ConfineStatsResult{}, errors.New("E_DAEMON_UNAVAILABLE: state database is unavailable")
	}
	return queryConfineRunsStatsConn(ctx, s.db, filter)
}

// QueryConfineRunsStats queries confine_runs on the machine-wide DB.
func (db *DB) QueryConfineRunsStats(ctx context.Context, filter runner.ConfineStatsFilter) (runner.ConfineStatsResult, error) {
	if db == nil || db.db == nil {
		return runner.ConfineStatsResult{}, errors.New("E_DAEMON_UNAVAILABLE: state database is unavailable")
	}
	return queryConfineRunsStatsConn(ctx, db.db, filter)
}

func queryConfineRunsStatsConn(ctx context.Context, conn *sql.DB, filter runner.ConfineStatsFilter) (runner.ConfineStatsResult, error) {
	by := filter.By
	if by == "" {
		by = "command"
	}
	if !runner.ValidConfineStatsBy(by) {
		return runner.ConfineStatsResult{}, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: unknown --by mode %q", by)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = defaultConfineStatsLimit
	}
	if limit > maxConfineStatsLimit {
		limit = maxConfineStatsLimit
	}

	var clauses []string
	var queryArgs []any
	scope := "all"
	if !filter.All && filter.Repo != "" {
		clauses = append(clauses, "repo = ?")
		queryArgs = append(queryArgs, filter.Repo)
		scope = "repo:" + filter.Repo
	}
	if filter.Session != "" {
		clauses = append(clauses, "owner = ?")
		queryArgs = append(queryArgs, filter.Session)
	}
	if filter.Ticket != "" {
		clauses = append(clauses, "ticket_id = ?")
		queryArgs = append(queryArgs, filter.Ticket)
	}
	if filter.Command != "" {
		clauses = append(clauses, "(command_key = ? OR instr(command_key, ?) > 0 OR instr(argv_preview, ?) > 0)")
		queryArgs = append(queryArgs, filter.Command, filter.Command, filter.Command)
	}
	if filter.SinceMS != nil {
		clauses = append(clauses, "ended_at_ms >= ?")
		queryArgs = append(queryArgs, *filter.SinceMS)
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	rows, err := conn.QueryContext(ctx, `SELECT
		scope_id, owner, repo, ticket_id, phase, label, command_key, argv_preview,
		started_at_ms, ended_at_ms, wait_ms, wall_ms, admit_outcome, containment,
		scope_integrity, exit_code, oom_killed, timed_out, terminated_by,
		booked_bytes, cap_bytes, cpu_reserved, reserve_basis,
		anon_peak_bytes, cgroup_peak_bytes
	FROM confine_runs`+whereSQL+` ORDER BY ended_at_ms DESC, scope_id DESC`, queryArgs...)
	if err != nil {
		return runner.ConfineStatsResult{}, translateDBError(err)
	}
	defer rows.Close()

	var allRuns []runner.ConfineStatsRunRow
	var totals runner.ConfineStatsTotals
	for rows.Next() {
		var r runner.ConfineStatsRunRow
		var oomInt, timedOutInt int
		var anonPeak, cgroupPeak sql.NullInt64
		if err := rows.Scan(
			&r.ScopeID, &r.Owner, &r.Repo, &r.TicketID, &r.Phase, &r.Label,
			&r.CommandKey, &r.ArgvPreview, &r.StartedAtMS, &r.EndedAtMS,
			&r.WaitMS, &r.WallMS, &r.AdmitOutcome, &r.Containment,
			&r.ScopeIntegrity, &r.ExitCode, &oomInt, &timedOutInt,
			&r.TerminatedBy, &r.BookedBytes, &r.CapBytes, &r.CPUReserved,
			&r.ReserveBasis, &anonPeak, &cgroupPeak,
		); err != nil {
			return runner.ConfineStatsResult{}, translateDBError(err)
		}
		r.OOMKilled = oomInt == 1
		r.TimedOut = timedOutInt == 1
		if anonPeak.Valid && anonPeak.Int64 > 0 {
			v := anonPeak.Int64
			r.AnonPeakBytes = &v
		}
		if cgroupPeak.Valid && cgroupPeak.Int64 > 0 {
			v := cgroupPeak.Int64
			r.CgroupPeakBytes = &v
		}
		totals.TotalRuns++
		totals.TotalWaitMS += r.WaitMS
		if r.StartedAtMS > 0 {
			totals.LaunchedRuns++
			totals.TotalWallMS += r.WallMS
			escaped := runner.ScopeIntegrity(r.ScopeIntegrity).EscapedOrUnplaced()
			failed := r.ExitCode != 0 || r.OOMKilled || r.TimedOut
			if failed {
				totals.FailedRuns++
			} else if !escaped {
				totals.CleanRuns++
			}
			if r.OOMKilled {
				totals.OOMRuns++
			}
			if r.TimedOut {
				totals.TimedOutRuns++
			}
			if escaped {
				totals.EscapedRuns++
			}
		} else {
			totals.NeverRanRuns++
		}
		allRuns = append(allRuns, r)
	}
	if err := rows.Err(); err != nil {
		return runner.ConfineStatsResult{}, translateDBError(err)
	}

	result := runner.ConfineStatsResult{
		Verdict: "ok",
		Scope:   scope,
		By:      by,
		Totals:  totals,
	}
	if len(allRuns) == 0 {
		result.Verdict = "unevaluated"
		result.Reason = "no matching confine runs recorded"
		return result, nil
	}

	switch by {
	case "command", "session", "outcome":
		groups := aggregateConfineRunGroups(allRuns, by)
		result.TotalRows = len(groups)
		if len(groups) > limit {
			result.Groups = groups[:limit]
			result.Truncated = true
		} else {
			result.Groups = groups
		}
		result.Returned = len(result.Groups)
	case "slowest", "wasted", "oom", "failed":
		filtered := selectConfineRunsByMode(allRuns, by)
		result.TotalRows = len(filtered)
		if len(filtered) > limit {
			result.Runs = filtered[:limit]
			result.Truncated = true
		} else {
			result.Runs = filtered
		}
		result.Returned = len(result.Runs)
	}
	return result, nil
}

type confineGroupAcc struct {
	row       runner.ConfineStatsGroupRow
	walls     []int64
	waitSum   int64
	waitCount int64
}

func aggregateConfineRunGroups(runs []runner.ConfineStatsRunRow, by string) []runner.ConfineStatsGroupRow {
	accs := map[string]*confineGroupAcc{}
	for _, r := range runs {
		key := ""
		switch by {
		case "command":
			key = r.CommandKey
			if key == "" {
				key = "(unknown)"
			}
		case "session":
			key = r.Owner
			if key == "" {
				key = runner.ConfineUnknownOwner
			}
		case "outcome":
			if r.StartedAtMS == 0 {
				key = "ran=no:" + r.AdmitOutcome
			} else if r.TerminatedBy != "" {
				key = r.TerminatedBy
			} else {
				key = r.AdmitOutcome
			}
		}
		acc := accs[key]
		if acc == nil {
			acc = &confineGroupAcc{row: runner.ConfineStatsGroupRow{Key: key}}
			accs[key] = acc
		}
		acc.row.Runs++
		acc.waitSum += r.WaitMS
		acc.waitCount++
		if r.BookedBytes > 0 && (acc.row.MaxBookedBytes == nil || r.BookedBytes > *acc.row.MaxBookedBytes) {
			v := r.BookedBytes
			acc.row.MaxBookedBytes = &v
		}
		if r.AnonPeakBytes != nil && (acc.row.MaxAnonPeakBytes == nil || *r.AnonPeakBytes > *acc.row.MaxAnonPeakBytes) {
			v := *r.AnonPeakBytes
			acc.row.MaxAnonPeakBytes = &v
		}
		if r.CgroupPeakBytes != nil && (acc.row.MaxCgroupPeakBytes == nil || *r.CgroupPeakBytes > *acc.row.MaxCgroupPeakBytes) {
			v := *r.CgroupPeakBytes
			acc.row.MaxCgroupPeakBytes = &v
		}
		if r.StartedAtMS == 0 {
			acc.row.NeverRan++
			continue
		}
		acc.row.Launched++
		acc.row.TotalWallMS += r.WallMS
		acc.walls = append(acc.walls, r.WallMS)
		if r.ExitCode != 0 || r.OOMKilled || r.TimedOut {
			acc.row.Failed++
		}
		if r.OOMKilled {
			acc.row.OOM++
		}
		if r.TimedOut {
			acc.row.TimedOut++
		}
		if runner.ScopeIntegrity(r.ScopeIntegrity).EscapedOrUnplaced() {
			acc.row.Escaped++
		}
	}

	out := make([]runner.ConfineStatsGroupRow, 0, len(accs))
	for _, acc := range accs {
		if acc.waitCount > 0 {
			mean := acc.waitSum / acc.waitCount
			acc.row.MeanWaitMS = &mean
		}
		if len(acc.walls) > 0 {
			sort.Slice(acc.walls, func(i, j int) bool { return acc.walls[i] < acc.walls[j] })
			p50 := acc.walls[nearestRankIdx(len(acc.walls), 50)]
			p95 := acc.walls[nearestRankIdx(len(acc.walls), 95)]
			mx := acc.walls[len(acc.walls)-1]
			acc.row.P50WallMS = &p50
			acc.row.P95WallMS = &p95
			acc.row.MaxWallMS = &mx
		}
		out = append(out, acc.row)
	}
	sort.Slice(out, func(i, j int) bool {
		if by == "outcome" {
			if out[i].Runs != out[j].Runs {
				return out[i].Runs > out[j].Runs
			}
			return out[i].Key < out[j].Key
		}
		if out[i].TotalWallMS != out[j].TotalWallMS {
			return out[i].TotalWallMS > out[j].TotalWallMS
		}
		if out[i].Runs != out[j].Runs {
			return out[i].Runs > out[j].Runs
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func selectConfineRunsByMode(runs []runner.ConfineStatsRunRow, by string) []runner.ConfineStatsRunRow {
	var selected []runner.ConfineStatsRunRow
	for _, r := range runs {
		switch by {
		case "slowest":
			if r.StartedAtMS > 0 {
				selected = append(selected, r)
			}
		case "wasted":
			if r.StartedAtMS <= 0 || r.BookedBytes <= 0 {
				continue
			}
			var used int64
			switch {
			case r.AnonPeakBytes != nil && *r.AnonPeakBytes > 0:
				used = *r.AnonPeakBytes
			case r.CgroupPeakBytes != nil && *r.CgroupPeakBytes > 0:
				used = *r.CgroupPeakBytes
			default:
				continue
			}
			slack := r.BookedBytes - used
			if slack <= 0 {
				slack = 0
			}
			dur := r.WallMS
			if dur < 1 {
				dur = 1
			}
			var wasted int64
			if slack > 0 && dur > math.MaxInt64/slack {
				wasted = math.MaxInt64
			} else {
				wasted = slack * dur
			}
			r.WastedByteMS = &wasted
			selected = append(selected, r)
		case "oom":
			if r.OOMKilled {
				selected = append(selected, r)
			}
		case "failed":
			if r.StartedAtMS > 0 && (r.ExitCode != 0 || r.OOMKilled || r.TimedOut) {
				selected = append(selected, r)
			}
		}
	}
	sort.Slice(selected, func(i, j int) bool {
		switch by {
		case "slowest":
			if selected[i].WallMS != selected[j].WallMS {
				return selected[i].WallMS > selected[j].WallMS
			}
		case "wasted":
			wi, wj := int64(0), int64(0)
			if selected[i].WastedByteMS != nil {
				wi = *selected[i].WastedByteMS
			}
			if selected[j].WastedByteMS != nil {
				wj = *selected[j].WastedByteMS
			}
			if wi != wj {
				return wi > wj
			}
			if selected[i].BookedBytes != selected[j].BookedBytes {
				return selected[i].BookedBytes > selected[j].BookedBytes
			}
		}
		if selected[i].EndedAtMS != selected[j].EndedAtMS {
			return selected[i].EndedAtMS > selected[j].EndedAtMS
		}
		return selected[i].ScopeID > selected[j].ScopeID
	})
	return selected
}
