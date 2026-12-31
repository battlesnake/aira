package store

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"aira/internal/runner"
)

// confineTrendGap is the longest time between two samples over which the slice's
// CPU counter gives a rate.
const confineTrendGap = 10 * time.Minute

// The figures of ConfineTrends that are stored as they are shown. Each needs a
// column of confine_memory_samples.
var confineTrendColumns = []struct{ name, unit, column string }{
	{"RAM reserved", runner.ConfineTrendBytes, "booked_bytes"},
	{"RAM used", runner.ConfineTrendBytes, "slice_anon_bytes"},
	{"RAM cap", runner.ConfineTrendBytes, "slice_cap_bytes"},
	{"RAM available on the machine", runner.ConfineTrendBytes, "mem_available_bytes"},
	{"CPU slots reserved", runner.ConfineTrendCount, "cpu_booked"},
	{"CPU slots in all", runner.ConfineTrendCount, "cpu_total"},
	{"CPU pressure", runner.ConfineTrendPercent, "cpu_pressure_some_avg10"},
	{"VRAM reserved", runner.ConfineTrendBytes, "vram_reserved_bytes"},
	{"VRAM free", runner.ConfineTrendBytes, "vram_free_bytes"},
	{"jobs queued", runner.ConfineTrendCount, "queued"},
	{"reservations running", runner.ConfineTrendCount, "leases"},
}

// trendSeries adds samples up by bucket.
type trendSeries struct {
	sums   []float64
	counts []int
	n      int // the sum of counts
	max    float64
}

func (s *trendSeries) add(bucket int, value float64) {
	if s.n == 0 || value > s.max {
		s.max = value
	}
	s.sums[bucket] += value
	s.counts[bucket]++
	s.n++
}

func (s *trendSeries) trend(name, unit string) runner.ConfineTrend {
	trend := runner.ConfineTrend{Name: name, Unit: unit, Points: make([]*float64, len(s.sums))}
	var sum float64
	for bucket, count := range s.counts {
		if count > 0 {
			mean := s.sums[bucket] / float64(count)
			trend.Points[bucket] = &mean
			sum += s.sums[bucket]
		}
	}
	if s.n > 0 {
		mean, highest := sum/float64(s.n), s.max
		trend.Mean, trend.Max = &mean, &highest
	}
	return trend
}

// ConfineTrends reads one window of the recorded history (AIRA-442) up to now. It
// selects no column that holds command text.
func (db *DB) ConfineTrends(ctx context.Context, window runner.ConfineTrendsWindow, now time.Time) (runner.ConfineTrendsResult, error) {
	result := runner.ConfineTrendsResult{Verdict: "pass", Window: window.Name, SinceMS: now.Add(-window.Span).UnixMilli(), UntilMS: now.UnixMilli(), BucketMS: window.Bucket.Milliseconds()}
	conn, err := db.getConfineReadDB(ctx)
	if err != nil {
		return result, translateDBError(err)
	}
	for _, read := range []func(context.Context, *sql.DB, *runner.ConfineTrendsResult) error{readTrendSamples, readTrendRuns, readTrendGrants} {
		if err := read(ctx, conn, &result); err != nil {
			return result, translateDBError(err)
		}
	}
	return result, nil
}

func readTrendSamples(ctx context.Context, conn *sql.DB, result *runner.ConfineTrendsResult) error {
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MIN(at_ms), 0) FROM confine_memory_samples`).Scan(&result.FirstSampleMS); err != nil {
		return err
	}
	columns := []string{"at_ms", "slice_cpu_usage_usec"}
	for _, stored := range confineTrendColumns {
		columns = append(columns, stored.column)
	}
	buckets := int((result.UntilMS - result.SinceMS) / result.BucketMS)
	series := make([]trendSeries, len(columns)) // [1] is the CPU rate, the rest as stored
	for i := range series {
		series[i] = trendSeries{sums: make([]float64, buckets), counts: make([]int, buckets)}
	}
	rows, err := conn.QueryContext(ctx, `SELECT `+strings.Join(columns, ", ")+` FROM confine_memory_samples WHERE at_ms > ? ORDER BY at_ms`, result.SinceMS)
	if err != nil {
		return err
	}
	defer rows.Close()
	values, targets := make([]sql.NullFloat64, len(columns)), make([]any, len(columns))
	for i := range values {
		targets[i] = &values[i]
	}
	var before, usageBefore sql.NullFloat64
	for rows.Next() {
		if err := rows.Scan(targets...); err != nil {
			return err
		}
		at, usage := values[0], values[1]
		bucket := min(int((int64(at.Float64)-result.SinceMS)/result.BucketMS), buckets-1)
		result.Samples++
		// The counter restarts with the slice: a fall is no rate.
		if elapsed := at.Float64 - before.Float64; usage.Valid && usageBefore.Valid && usage.Float64 >= usageBefore.Float64 && elapsed > 0 && elapsed <= float64(confineTrendGap.Milliseconds()) {
			series[1].add(bucket, (usage.Float64-usageBefore.Float64)/(elapsed*1000))
		}
		before, usageBefore = at, usage
		for i := 2; i < len(values); i++ {
			if values[i].Valid {
				series[i].add(bucket, values[i].Float64)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i, stored := range confineTrendColumns {
		result.Series = append(result.Series, series[i+2].trend(stored.name, stored.unit))
	}
	result.Series = append(result.Series, series[1].trend("CPU cores used", runner.ConfineTrendCores))
	return nil
}

func readTrendRuns(ctx context.Context, conn *sql.DB, result *runner.ConfineTrendsResult) error {
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MIN(ended_at_ms), 0) FROM confine_runs`).Scan(&result.FirstRunMS); err != nil {
		return err
	}
	rows, err := conn.QueryContext(ctx, `SELECT started_at_ms > 0, wait_ms, admit_outcome, wait_reason, terminated_by, exit_code, oom_killed, timed_out
		FROM confine_runs WHERE ended_at_ms > ? AND parent_scope_id = ''`, result.SinceMS)
	if err != nil {
		return err
	}
	defer rows.Close()
	var waits []int64
	reasons := map[string][]int64{}
	runs := &result.Runs
	runs.Ends = map[string]int{}
	for rows.Next() {
		var ran, oom, timedOut bool
		var wait, exit int64
		var outcome, reason, ended string
		if err := rows.Scan(&ran, &wait, &outcome, &reason, &ended, &exit, &oom, &timedOut); err != nil {
			return err
		}
		runs.Ended++
		if !ran {
			runs.NeverRan++
			continue
		}
		waits = append(waits, wait)
		switch outcome {
		case "immediate":
			runs.AtOnce++
		case "waited":
			runs.Waited++
			for _, token := range strings.Split(cmp.Or(reason, "not recorded"), ",") {
				reasons[token] = append(reasons[token], wait)
			}
		default:
			runs.Unrecorded++
		}
		runs.Ends[confineEnd(ended, exit, oom, timedOut)]++
	}
	runs.Waits, runs.Reasons = confineWaits("", waits), sortedConfineWaits(reasons)
	return rows.Err()
}

// confineEnd sorts a job that ran into one of the Ends.
func confineEnd(terminatedBy string, exit int64, oom, timedOut bool) string {
	switch {
	case oom || terminatedBy == runner.ConfineTerminatedOOM:
		return runner.ConfineEndOOM
	case timedOut:
		return runner.ConfineEndTimeout
	case terminatedBy == runner.ConfineTerminatedUnattributedSIGKILL:
		return runner.ConfineEndUnattributed
	case terminatedBy == "" || terminatedBy == runner.ConfineTerminatedUnevaluated:
		return runner.ConfineEndUnknown
	case terminatedBy != runner.ConfineTerminatedNormal:
		return runner.ConfineEndSignalled
	case exit != 0:
		return runner.ConfineEndFailed
	}
	return runner.ConfineEndNormal
}

func readTrendGrants(ctx context.Context, conn *sql.DB, result *runner.ConfineTrendsResult) error {
	rows, err := conn.QueryContext(ctx, `SELECT waited_ms, COALESCE(tier, 'unevaluated'), COALESCE(job_priority, ''), COALESCE(pushed, 0), COALESCE(lane, 0)
		FROM confine_admit_observations WHERE decided_at_ms > ? AND decision = 'granted' AND is_worker = 0`, result.SinceMS)
	if err != nil {
		return err
	}
	defer rows.Close()
	grants, tiers := &result.Grants, map[string][]int64{}
	for rows.Next() {
		var wait int64
		var tier, priority string
		var pushed, lane bool
		if err := rows.Scan(&wait, &tier, &priority, &pushed, &lane); err != nil {
			return err
		}
		if priority == "" {
			grants.Unrecorded++
			continue
		}
		grants.Jobs++
		tiers[tier] = append(tiers[tier], wait)
		for _, count := range []struct {
			is   bool
			into *int
		}{{priority == runner.ConfinePriorityHigh, &grants.High}, {pushed, &grants.Pushed}, {lane, &grants.Lane}} {
			if count.is {
				*count.into++
			}
		}
	}
	order := runner.SessionTierNames()
	grants.Tiers = sortedConfineWaits(tiers)
	slices.SortStableFunc(grants.Tiers, func(a, b runner.ConfineWaits) int {
		return cmp.Compare(slices.Index(order, a.Name), slices.Index(order, b.Name))
	})
	return rows.Err()
}

func confineWaits(name string, waits []int64) runner.ConfineWaits {
	if len(waits) == 0 {
		return runner.ConfineWaits{Name: name}
	}
	slices.Sort(waits)
	at := func(rank int) int64 { return waits[nearestRankIdx(len(waits), rank)] }
	return runner.ConfineWaits{Name: name, Jobs: len(waits), P50MS: at(50), P90MS: at(90), MaxMS: waits[len(waits)-1]}
}

// sortedConfineWaits is most jobs first.
func sortedConfineWaits(by map[string][]int64) []runner.ConfineWaits {
	all := make([]runner.ConfineWaits, 0, len(by))
	for name, waits := range by {
		all = append(all, confineWaits(name, waits))
	}
	slices.SortFunc(all, func(a, b runner.ConfineWaits) int {
		return cmp.Or(cmp.Compare(b.Jobs, a.Jobs), strings.Compare(a.Name, b.Name))
	})
	return all
}
