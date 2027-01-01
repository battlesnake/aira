package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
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
	conn, err := db.getConfineDB(ctx)
	if err != nil {
		return translateDBError(err)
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
	_, err = conn.ExecContext(ctx, `INSERT OR REPLACE INTO confine_runs (
		scope_id, parent_scope_id, owner, repo, worktree_id, ticket_id, phase, label,
		command_key, argv_preview, enqueued_at_ms, started_at_ms, ended_at_ms,
		wait_ms, wall_ms, admit_outcome, wait_reason, containment, scope_integrity,
		exit_code, oom_killed, timed_out, terminated_by, booked_bytes, cap_bytes,
		cpu_reserved, reserve_basis, anon_peak_bytes, cgroup_peak_bytes,
		cpu_user_us, cpu_sys_us, rusage_maxrss_bytes, repo_name, session_name
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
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
		nullableText(row.RepoName), nullableText(row.SessionName),
	)
	return translateDBError(err)
}

// nullableText stores an unknown name as NULL.
func nullableText(v string) any {
	if v == "" {
		return nil
	}
	return v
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
// and newest 100,000 rows), confine_peak_history (30 days UTC) and the admission
// records and worker runs (30 days).
func (db *DB) PruneConfineTables(ctx context.Context, now time.Time) error {
	conn, err := db.getConfineDB(ctx)
	if err != nil {
		return translateDBError(err)
	}
	utc := now.UTC()
	runsCutoffMS := utc.Add(-confineRunsRetentionAge).UnixMilli()
	if _, err := conn.ExecContext(ctx, `DELETE FROM confine_runs WHERE ended_at_ms < ?`, runsCutoffMS); err != nil {
		return translateDBError(err)
	}
	if err := db.pruneConfineRunsMaxRows(ctx, confineRunsRetentionMaxRows); err != nil {
		return err
	}
	peakCutoff := utc.Add(-confinePeakRetentionAge).Format("2006-01-02T15:04:05Z")
	if _, err := conn.ExecContext(ctx, `DELETE FROM confine_peak_history WHERE at < ?`, peakCutoff); err != nil {
		return translateDBError(err)
	}
	observeCutoffMS := utc.Add(-confineObserveRetentionAge).UnixMilli()
	if _, err := conn.ExecContext(ctx, `DELETE FROM confine_admit_observations WHERE decided_at_ms < ?`, observeCutoffMS); err != nil {
		return translateDBError(err)
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM confine_memory_samples WHERE at_ms < ?`, observeCutoffMS); err != nil {
		return translateDBError(err)
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM confine_worker_runs WHERE ended_at_ms < ?`, observeCutoffMS); err != nil {
		return translateDBError(err)
	}
	return nil
}

func (db *DB) pruneConfineRunsMaxRows(ctx context.Context, maxRows int) error {
	if maxRows <= 0 {
		return nil
	}
	conn, err := db.getConfineDB(ctx)
	if err != nil {
		return translateDBError(err)
	}
	var cutoffEndedMS int64
	var cutoffScopeID string
	err = conn.QueryRowContext(ctx,
		`SELECT ended_at_ms, scope_id FROM confine_runs ORDER BY ended_at_ms DESC, scope_id DESC LIMIT 1 OFFSET ?`,
		maxRows,
	).Scan(&cutoffEndedMS, &cutoffScopeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return translateDBError(err)
	}
	if _, err := conn.ExecContext(ctx,
		`DELETE FROM confine_runs WHERE ended_at_ms < ? OR (ended_at_ms = ? AND scope_id <= ?)`,
		cutoffEndedMS, cutoffEndedMS, cutoffScopeID,
	); err != nil {
		return translateDBError(err)
	}
	return nil
}

// QueryConfineRunsStats queries confine_runs via s.getConfineReadDB directly so both
// project-scoped and project-less callers share one implementation.
func (s *Store) QueryConfineRunsStats(ctx context.Context, filter runner.ConfineStatsFilter) (runner.ConfineStatsResult, error) {
	conn, err := s.getConfineReadDB(ctx)
	if err != nil {
		return runner.ConfineStatsResult{}, translateDBError(err)
	}
	return queryConfineRunsStatsConn(ctx, conn, filter)
}

// QueryConfineRunsStats queries confine_runs on the machine-wide confine DB.
func (db *DB) QueryConfineRunsStats(ctx context.Context, filter runner.ConfineStatsFilter) (runner.ConfineStatsResult, error) {
	conn, err := db.getConfineReadDB(ctx)
	if err != nil {
		return runner.ConfineStatsResult{}, translateDBError(err)
	}
	return queryConfineRunsStatsConn(ctx, conn, filter)
}

const (
	escapedIntegritySQL = `scope_integrity IN ('migrated','descendant-escaped','handoff-unverified')`
	failedRunSQL        = `(exit_code <> 0 OR oom_killed = 1 OR timed_out = 1)`
	// AIRA-449. A launched run's CPU time is known when both halves were recorded; the
	// sum is NULL when no run's is.
	runCPUKnownSQL       = `started_at_ms > 0 AND cpu_user_us IS NOT NULL AND cpu_sys_us IS NOT NULL`
	runCPUSQL            = `SUM(CASE WHEN ` + runCPUKnownSQL + ` THEN cpu_user_us + cpu_sys_us END)`
	runCPUUnevaluatedSQL = `COALESCE(SUM(CASE WHEN started_at_ms > 0 AND NOT (` + runCPUKnownSQL + `) THEN 1 ELSE 0 END), 0)`
)

// usecToMS rounds a recorded microsecond sum to milliseconds; NULL stays nil.
func usecToMS(usec sql.NullInt64) *int64 {
	if !usec.Valid {
		return nil
	}
	ms := (usec.Int64 + 500) / 1000
	return &ms
}

// queryConfineStatsWorkers is the suite-worker block (AIRA-449): the granted worker
// admissions and their waits from confine_admit_observations, and the ended worker
// leases from confine_worker_runs, both over the window. Neither names a repo, session,
// ticket or command, so a narrowed query gets an unevaluated block.
func queryConfineStatsWorkers(ctx context.Context, conn *sql.DB, sinceMS *int64, narrowed bool) (*runner.ConfineStatsWorkers, error) {
	if narrowed {
		return &runner.ConfineStatsWorkers{Verdict: "unevaluated",
			Reason: "worker admissions are recorded per slice, not per repo, session, ticket or command; give --all and no --session, --ticket or --command"}, nil
	}
	since := int64(math.MinInt64)
	if sinceMS != nil {
		since = *sinceMS
	}
	workers := &runner.ConfineStatsWorkers{Verdict: "ok"}
	var p50, p95 sql.NullInt64
	if err := conn.QueryRowContext(ctx, `WITH granted AS (
			SELECT waited_ms, ROW_NUMBER() OVER (ORDER BY waited_ms) AS rn, COUNT(*) OVER () AS cnt
			FROM confine_admit_observations
			WHERE is_worker = 1 AND decision = 'granted' AND decided_at_ms >= ?
		)
		SELECT COUNT(*), COALESCE(SUM(waited_ms), 0),
			MAX(CASE WHEN rn = (50 * cnt + 99) / 100 THEN waited_ms END),
			MAX(CASE WHEN rn = (95 * cnt + 99) / 100 THEN waited_ms END)
		FROM granted`, since).Scan(&workers.Admissions, &workers.TotalWaitMS, &p50, &p95); err != nil {
		return nil, translateDBError(err)
	}
	if p50.Valid {
		workers.P50WaitMS = &p50.Int64
	}
	if p95.Valid {
		workers.P95WaitMS = &p95.Int64
	}
	var cpu, wall sql.NullInt64
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*), SUM(cpu_usec),
			COALESCE(SUM(CASE WHEN cpu_usec IS NULL THEN 1 ELSE 0 END), 0),
			SUM(wall_ms), COALESCE(SUM(CASE WHEN wall_ms IS NULL THEN 1 ELSE 0 END), 0)
		FROM confine_worker_runs WHERE ended_at_ms >= ?`, since).Scan(
		&workers.Recorded, &cpu, &workers.CPUUnevaluated, &wall, &workers.WallUnevaluated); err != nil {
		return nil, translateDBError(err)
	}
	workers.CPUMS = usecToMS(cpu)
	if wall.Valid {
		workers.WallMS = &wall.Int64
	}
	return workers, nil
}

// addGroupWorkersSQL adds to each group the worker leases recorded for its runs, joined
// on the parent scope id the worker was admitted under (AIRA-449).
func addGroupWorkersSQL(ctx context.Context, conn *sql.DB, whereSQL string, queryArgs []any, by string, groups []runner.ConfineStatsGroupRow) error {
	if len(groups) == 0 {
		return nil
	}
	index := make(map[string]int, len(groups))
	args := append([]any(nil), queryArgs...)
	for i, group := range groups {
		index[group.Key] = i
		args = append(args, group.Key)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(groups)), ",")
	rows, err := conn.QueryContext(ctx, `SELECT r.grp_key, COUNT(*), SUM(w.cpu_usec),
			COALESCE(SUM(CASE WHEN w.cpu_usec IS NULL THEN 1 ELSE 0 END), 0)
		FROM (SELECT scope_id AS run_scope_id, `+confineGroupKeySQL(by)+` AS grp_key FROM confine_runs`+whereSQL+`) r
		JOIN confine_worker_runs w ON w.parent_scope_id = r.run_scope_id
		WHERE r.grp_key IN (`+placeholders+`)
		GROUP BY r.grp_key`, args...)
	if err != nil {
		return translateDBError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var count, unevaluated int
		var cpu sql.NullInt64
		if err := rows.Scan(&key, &count, &cpu, &unevaluated); err != nil {
			return translateDBError(err)
		}
		if i, ok := index[key]; ok {
			groups[i].Workers, groups[i].WorkerCPUMS, groups[i].WorkerCPUUnevaluated = count, usecToMS(cpu), unevaluated
		}
	}
	return translateDBError(rows.Err())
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

	var totals runner.ConfineStatsTotals
	var totalCPU sql.NullInt64
	if err := conn.QueryRowContext(ctx, `SELECT
		COUNT(*),
		COALESCE(SUM(CASE WHEN started_at_ms > 0 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN started_at_ms <= 0 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN started_at_ms > 0 AND NOT `+failedRunSQL+` AND NOT `+escapedIntegritySQL+` THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN started_at_ms > 0 AND `+failedRunSQL+` THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN started_at_ms > 0 AND oom_killed = 1 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN started_at_ms > 0 AND timed_out = 1 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN started_at_ms > 0 AND `+escapedIntegritySQL+` THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(wait_ms), 0),
		COALESCE(SUM(CASE WHEN started_at_ms > 0 THEN wall_ms ELSE 0 END), 0),
		`+runCPUSQL+`,
		`+runCPUUnevaluatedSQL+`
	FROM confine_runs`+whereSQL, queryArgs...).Scan(
		&totals.TotalRuns, &totals.LaunchedRuns, &totals.NeverRanRuns,
		&totals.CleanRuns, &totals.FailedRuns, &totals.OOMRuns,
		&totals.TimedOutRuns, &totals.EscapedRuns,
		&totals.TotalWaitMS, &totals.TotalWallMS,
		&totalCPU, &totals.CPUUnevaluatedRuns,
	); err != nil {
		return runner.ConfineStatsResult{}, translateDBError(err)
	}
	totals.TotalCPUMS = usecToMS(totalCPU)

	result := runner.ConfineStatsResult{
		Verdict: "ok",
		Scope:   scope,
		By:      by,
		Totals:  totals,
	}
	if totals.TotalRuns == 0 {
		result.Verdict = "unevaluated"
		result.Reason = "no matching confine runs recorded"
		return result, nil
	}

	narrowed := filter.Repo != "" && !filter.All || filter.Session != "" || filter.Ticket != "" || filter.Command != ""
	workers, err := queryConfineStatsWorkers(ctx, conn, filter.SinceMS, narrowed)
	if err != nil {
		return runner.ConfineStatsResult{}, err
	}
	result.Workers = workers

	switch by {
	case "command", "session", "outcome":
		groups, totalGroups, err := queryConfineRunGroupsSQL(ctx, conn, whereSQL, queryArgs, by, limit)
		if err != nil {
			return runner.ConfineStatsResult{}, err
		}
		if err := addGroupWorkersSQL(ctx, conn, whereSQL, queryArgs, by, groups); err != nil {
			return runner.ConfineStatsResult{}, err
		}
		result.TotalRows = totalGroups
		result.Groups = groups
		result.Truncated = totalGroups > limit
		result.Returned = len(groups)
	case "slowest", "wasted", "oom", "failed":
		runs, totalRuns, err := queryConfineRunsModeSQL(ctx, conn, clauses, queryArgs, by, limit)
		if err != nil {
			return runner.ConfineStatsResult{}, err
		}
		result.TotalRows = totalRuns
		result.Runs = runs
		result.Truncated = totalRuns > limit
		result.Returned = len(runs)
	}
	return result, nil
}

func confineGroupKeySQL(by string) string {
	switch by {
	case "command":
		return `CASE WHEN command_key = '' THEN '(unknown)' ELSE command_key END`
	case "session":
		return fmt.Sprintf(`CASE WHEN owner = '' THEN '%s' ELSE owner END`, runner.ConfineUnknownOwner)
	case "outcome":
		return `CASE WHEN started_at_ms = 0 THEN 'ran=no:' || admit_outcome WHEN terminated_by <> '' THEN terminated_by ELSE admit_outcome END`
	default:
		return `command_key`
	}
}

func queryConfineRunGroupsSQL(ctx context.Context, conn *sql.DB, whereSQL string, queryArgs []any, by string, limit int) ([]runner.ConfineStatsGroupRow, int, error) {
	keyExpr := confineGroupKeySQL(by)
	orderSQL := `total_wall_ms DESC, runs DESC, grp_key ASC`
	if by == "outcome" {
		orderSQL = `runs DESC, grp_key ASC`
	}
	args := append(append([]any(nil), queryArgs...), limit)
	rows, err := conn.QueryContext(ctx, `SELECT
		`+keyExpr+` AS grp_key,
		COUNT(*) AS runs,
		SUM(CASE WHEN started_at_ms > 0 THEN 1 ELSE 0 END) AS launched,
		SUM(CASE WHEN started_at_ms <= 0 THEN 1 ELSE 0 END) AS never_ran,
		SUM(CASE WHEN started_at_ms > 0 AND `+failedRunSQL+` THEN 1 ELSE 0 END) AS failed,
		SUM(CASE WHEN started_at_ms > 0 AND oom_killed = 1 THEN 1 ELSE 0 END) AS oom,
		SUM(CASE WHEN started_at_ms > 0 AND timed_out = 1 THEN 1 ELSE 0 END) AS timed_out,
		SUM(CASE WHEN started_at_ms > 0 AND `+escapedIntegritySQL+` THEN 1 ELSE 0 END) AS escaped,
		COALESCE(SUM(CASE WHEN started_at_ms > 0 THEN wall_ms ELSE 0 END), 0) AS total_wall_ms,
		SUM(wait_ms) / COUNT(*) AS mean_wait_ms,
		MAX(CASE WHEN started_at_ms > 0 THEN wall_ms END) AS max_wall_ms,
		MAX(CASE WHEN booked_bytes > 0 THEN booked_bytes END) AS max_booked_bytes,
		MAX(CASE WHEN anon_peak_bytes > 0 THEN anon_peak_bytes END) AS max_anon_peak_bytes,
		MAX(CASE WHEN cgroup_peak_bytes > 0 THEN cgroup_peak_bytes END) AS max_cgroup_peak_bytes,
		`+runCPUSQL+` AS cpu_usec,
		`+runCPUUnevaluatedSQL+` AS cpu_unevaluated,
		COUNT(*) OVER() AS total_groups
	FROM confine_runs`+whereSQL+`
	GROUP BY grp_key
	ORDER BY `+orderSQL+`
	LIMIT ?`, args...)
	if err != nil {
		return nil, 0, translateDBError(err)
	}
	defer rows.Close()

	groups := make([]runner.ConfineStatsGroupRow, 0, limit)
	keyIdx := make(map[string]int, limit)
	var launchedKeys []string
	totalGroups := 0
	for rows.Next() {
		var g runner.ConfineStatsGroupRow
		var meanWait, maxWall, maxBooked, maxAnon, maxCgroup, cpu sql.NullInt64
		if err := rows.Scan(
			&g.Key, &g.Runs, &g.Launched, &g.NeverRan,
			&g.Failed, &g.OOM, &g.TimedOut, &g.Escaped,
			&g.TotalWallMS, &meanWait, &maxWall,
			&maxBooked, &maxAnon, &maxCgroup, &cpu, &g.CPUUnevaluatedRuns, &totalGroups,
		); err != nil {
			return nil, 0, translateDBError(err)
		}
		g.TotalCPUMS = usecToMS(cpu)
		if meanWait.Valid {
			v := meanWait.Int64
			g.MeanWaitMS = &v
		}
		if maxWall.Valid {
			v := maxWall.Int64
			g.MaxWallMS = &v
		}
		if maxBooked.Valid {
			v := maxBooked.Int64
			g.MaxBookedBytes = &v
		}
		if maxAnon.Valid {
			v := maxAnon.Int64
			g.MaxAnonPeakBytes = &v
		}
		if maxCgroup.Valid {
			v := maxCgroup.Int64
			g.MaxCgroupPeakBytes = &v
		}
		keyIdx[g.Key] = len(groups)
		if g.Launched > 0 {
			launchedKeys = append(launchedKeys, g.Key)
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, translateDBError(err)
	}

	if len(launchedKeys) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(launchedKeys)), ",")
		pctWhere := " WHERE started_at_ms > 0 AND " + keyExpr + " IN (" + placeholders + ")"
		if whereSQL != "" {
			pctWhere = whereSQL + " AND started_at_ms > 0 AND " + keyExpr + " IN (" + placeholders + ")"
		}
		pctArgs := make([]any, 0, len(queryArgs)+len(launchedKeys))
		pctArgs = append(pctArgs, queryArgs...)
		for _, k := range launchedKeys {
			pctArgs = append(pctArgs, k)
		}
		pctRows, err := conn.QueryContext(ctx, `WITH ranked AS (
			SELECT `+keyExpr+` AS grp_key, wall_ms,
				ROW_NUMBER() OVER (PARTITION BY `+keyExpr+` ORDER BY wall_ms ASC) AS rn,
				COUNT(*) OVER (PARTITION BY `+keyExpr+`) AS cnt
			FROM confine_runs`+pctWhere+`
		)
		SELECT grp_key, wall_ms, rn, cnt
		FROM ranked
		WHERE rn = ((50 * cnt + 99) / 100) OR rn = ((95 * cnt + 99) / 100)`, pctArgs...)
		if err != nil {
			return nil, 0, translateDBError(err)
		}
		defer pctRows.Close()
		for pctRows.Next() {
			var k string
			var wallMS, rn, cnt int64
			if err := pctRows.Scan(&k, &wallMS, &rn, &cnt); err != nil {
				return nil, 0, translateDBError(err)
			}
			idx, ok := keyIdx[k]
			if !ok {
				continue
			}
			if rn == (50*cnt+99)/100 {
				v := wallMS
				groups[idx].P50WallMS = &v
			}
			if rn == (95*cnt+99)/100 {
				v := wallMS
				groups[idx].P95WallMS = &v
			}
		}
		if err := pctRows.Err(); err != nil {
			return nil, 0, translateDBError(err)
		}
	}
	return groups, totalGroups, nil
}

func queryConfineRunsModeSQL(ctx context.Context, conn *sql.DB, baseClauses []string, queryArgs []any, by string, limit int) ([]runner.ConfineStatsRunRow, int, error) {
	clauses := append([]string(nil), baseClauses...)
	var orderSQL string
	switch by {
	case "slowest":
		clauses = append(clauses, "started_at_ms > 0")
		orderSQL = "wall_ms DESC, ended_at_ms DESC, scope_id DESC"
	case "wasted":
		clauses = append(clauses, "started_at_ms > 0", "booked_bytes > 0", "(anon_peak_bytes > 0 OR cgroup_peak_bytes > 0)")
		usedExpr := `CASE WHEN anon_peak_bytes > 0 THEN anon_peak_bytes ELSE cgroup_peak_bytes END`
		slackExpr := `CASE WHEN booked_bytes > ` + usedExpr + ` THEN booked_bytes - ` + usedExpr + ` ELSE 0 END`
		durExpr := `CASE WHEN wall_ms < 1 THEN 1 ELSE wall_ms END`
		orderSQL = `MIN(9.223372036854775e18, CAST(` + slackExpr + ` AS REAL) * CAST(` + durExpr + ` AS REAL)) DESC, booked_bytes DESC, ended_at_ms DESC, scope_id DESC`
	case "oom":
		clauses = append(clauses, "oom_killed = 1")
		orderSQL = "ended_at_ms DESC, scope_id DESC"
	case "failed":
		clauses = append(clauses, "started_at_ms > 0", failedRunSQL)
		orderSQL = "ended_at_ms DESC, scope_id DESC"
	}
	whereSQL := " WHERE " + strings.Join(clauses, " AND ")

	var total int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM confine_runs`+whereSQL, queryArgs...).Scan(&total); err != nil {
		return nil, 0, translateDBError(err)
	}
	if total == 0 {
		return nil, 0, nil
	}

	args := append(append([]any(nil), queryArgs...), limit)
	rows, err := conn.QueryContext(ctx, `SELECT
		scope_id, owner, repo, ticket_id, phase, label, command_key, argv_preview,
		started_at_ms, ended_at_ms, wait_ms, wall_ms, admit_outcome, containment,
		scope_integrity, exit_code, oom_killed, timed_out, terminated_by,
		booked_bytes, cap_bytes, cpu_reserved, reserve_basis,
		anon_peak_bytes, cgroup_peak_bytes
	FROM confine_runs`+whereSQL+` ORDER BY `+orderSQL+` LIMIT ?`, args...)
	if err != nil {
		return nil, 0, translateDBError(err)
	}
	defer rows.Close()

	out := make([]runner.ConfineStatsRunRow, 0, min(total, limit))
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
			return nil, 0, translateDBError(err)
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
		if by == "wasted" {
			var used int64
			if r.AnonPeakBytes != nil && *r.AnonPeakBytes > 0 {
				used = *r.AnonPeakBytes
			} else if r.CgroupPeakBytes != nil && *r.CgroupPeakBytes > 0 {
				used = *r.CgroupPeakBytes
			}
			slack := r.BookedBytes - used
			if slack < 0 {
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
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, translateDBError(err)
	}
	return out, total, nil
}
