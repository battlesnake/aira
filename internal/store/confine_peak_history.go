package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"aira/internal/runner"
)

const (
	confinePeakHistoryLimit = 20
	// oomDecayCleanRuns matches runner's memoryEstimateMinSamples (3): once a
	// subject completes this many consecutive clean measured runs after an OOM,
	// older OOM rows in the 20-row window are superseded (RANT-197, RANT-210).
	oomDecayCleanRuns = 3
)

const confinePeakHistoryForCommandKeyQuery = `SELECT peak_rss, anon_peak, oom, budget, budget_basis, wall_ms, cpu_us
FROM confine_peak_history
WHERE kind=? AND COALESCE(repo, '')=? AND command_key=? AND command_key <> ''
ORDER BY at DESC, rowid DESC
LIMIT ?`

// ResourcePeakKind namespaces one subject family inside confine_peak_history.
//
// AIRA-180 Decision 1. The discriminator is a COLUMN rather than a signature
// prefix because a prefix is a convention a signature can in principle collide
// with — a ResourceSignature for a one-element argv contains no NUL separator
// (runner.ResourceSignature) — whereas a column cannot collide. Every reader
// filters on it: ConfinePeakHistory, which sizes live admission, reads only its
// own kind.
type ResourcePeakKind string

const (
	// ResourcePeakKindConfine is one `aira confine` / `aira run` invocation,
	// keyed by runner.ResourceSignature. It is the column default, so every row
	// written before AIRA-180 backfills to it correctly by construction: those
	// rows ARE confine rows.
	ResourcePeakKindConfine ResourcePeakKind = "confine"
	// ResourcePeakKindPytestWorker is one aitest worker-pool run, keyed by the
	// pytest rootdir followed by the invocation arguments, joined by the unit
	// separator (\x1f, not NUL -- the key travels as an argv element to the
	// relay, and argv strings are NUL-terminated). Unlike a confine signature —
	// argv-only, and therefore shared by `make test` in two different
	// repositories — a key that leads with the rootdir does not collide across
	// projects.
	ResourcePeakKindPytestWorker ResourcePeakKind = "pytest-worker"
)

// ResourcePeakKinds is the closed vocabulary. A kind outside it is refused at
// the store boundary rather than stored as a row no reader will ever name.
func ResourcePeakKinds() []ResourcePeakKind {
	return []ResourcePeakKind{ResourcePeakKindConfine, ResourcePeakKindPytestWorker}
}

func validResourcePeakKind(kind ResourcePeakKind) bool {
	for _, known := range ResourcePeakKinds() {
		if kind == known {
			return true
		}
	}
	return false
}

// Budget-basis families. AIRA-180 §5s.4: the two quantities a caller could mean
// by "budget" are not interchangeable, so which one a row carries is part of the
// row. `cap:` is a kernel-enforced bound (scope memory.max) and is what an OOM
// is evidenced against; `reserve:` is a ledger booking that bounds nothing, and
// is what slice-holding waste is measured in. The classifier never summarises
// the two families together.
//
// The values are runner's, not restatements of them: the confine launch path
// writes these prefixes and this package classifies them, and two independent
// definitions of the same vocabulary is exactly the drift the whole
// family-partitioning rule exists to prevent.
const (
	ResourceBudgetFamilyCap     = runner.ConfineBudgetFamilyCap
	ResourceBudgetFamilyReserve = runner.ConfineBudgetFamilyReserve
)

// ResourceBudgetFamily returns the family prefix of a budget basis, or "" when
// the basis names none.
func ResourceBudgetFamily(basis string) string {
	return runner.ConfineBudgetFamilyOf(basis)
}

// ResourcePeakObservation is one machine-wide, project-less usage sample.
//
// Peak and Budget are both nullable on purpose and mean the same thing when
// absent: the term could not be established for this run. Neither is ever
// written as a zero standing in for "unknown" — a fabricated zero would make an
// over-provisioned subject look infinitely over-provisioned.
//
// WallMS, WaitMS, StartedAtMS and Repo are AIRA-323's four raw completion facts
// (how long the job ran, how long it waited for admission, when it started, and
// which repository it ran in). Nil or "" means the fact was not established and
// is stored as NULL, never as 0 or "": a 0 duration is a real measurement.
type ResourcePeakObservation struct {
	Kind        ResourcePeakKind
	Signature   string
	CommandKey  string
	Peak        *int64
	OOM         bool
	Budget      *int64
	BudgetBasis string
	At          time.Time
	WallMS      *int64
	WaitMS      *int64
	StartedAtMS *int64
	Repo        string
	AnonPeak    *int64
	CPUUS       *int64
}

// RecordConfinePeak appends one project-less machine-wide observation and
// retains only the newest observations for that exact (kind, COALESCE(repo, ”), signature).
// A nil peak is durable evidence that a run happened but capture was unknown.
func (db *DB) RecordConfinePeak(ctx context.Context, observation ResourcePeakObservation) error {
	conn, err := db.getConfineDB(ctx)
	if err != nil {
		return translateDBError(err)
	}
	if !validResourcePeakKind(observation.Kind) {
		return fmt.Errorf("E_DAEMON_PROTOCOL: confine peak kind %q is not a known subject kind", observation.Kind)
	}
	if observation.Signature == "" {
		return errors.New("E_DAEMON_PROTOCOL: confine peak signature is empty")
	}
	peak := observation.Peak
	if peak != nil && *peak <= 0 {
		peak = nil
	}
	anonPeak := observation.AnonPeak
	if anonPeak != nil && *anonPeak <= 0 {
		anonPeak = nil
	}
	cpuUS := observation.CPUUS
	if cpuUS != nil && *cpuUS < 0 {
		cpuUS = nil
	}
	budget := observation.Budget
	basis := observation.BudgetBasis
	if budget != nil && *budget <= 0 {
		budget, basis = nil, ""
	}
	if budget == nil && basis != "" {
		return errors.New("E_DAEMON_PROTOCOL: confine peak budget_basis was supplied without a budget")
	}
	if budget != nil {
		if basis == "" {
			return errors.New("E_DAEMON_PROTOCOL: confine peak budget was supplied without a budget_basis")
		}
		if ResourceBudgetFamily(basis) == "" {
			return fmt.Errorf("E_DAEMON_PROTOCOL: confine peak budget_basis %q names no cap:/reserve: family", basis)
		}
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return translateDBError(err)
	}
	defer tx.Rollback()
	var peakValue any
	if peak != nil {
		peakValue = *peak
	}
	var budgetValue, basisValue any
	if budget != nil {
		budgetValue, basisValue = *budget, basis
	}
	oomValue := 0
	if observation.OOM {
		oomValue = 1
	}
	var repoValue any
	if observation.Repo != "" {
		repoValue = observation.Repo
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO confine_peak_history(kind,signature,peak_rss,oom,at,budget,budget_basis,wall_ms,wait_ms,started_at_ms,repo,anon_peak,cpu_us,command_key) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		string(observation.Kind), observation.Signature, peakValue, oomValue,
		observation.At.UTC().Format(time.RFC3339Nano), budgetValue, basisValue,
		nullableInt64(observation.WallMS), nullableInt64(observation.WaitMS),
		nullableInt64(observation.StartedAtMS), repoValue,
		nullableInt64(anonPeak), nullableInt64(cpuUS), observation.CommandKey); err != nil {
		return translateDBError(err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM confine_peak_history
WHERE kind=? AND COALESCE(repo, '')=? AND signature=? AND rowid NOT IN (
 SELECT rowid FROM confine_peak_history WHERE kind=? AND COALESCE(repo, '')=? AND signature=? ORDER BY at DESC,rowid DESC LIMIT ?
)`, string(observation.Kind), observation.Repo, observation.Signature, string(observation.Kind), observation.Repo, observation.Signature, confinePeakHistoryLimit); err != nil {
		return translateDBError(err)
	}
	return translateDBError(tx.Commit())
}

// nullableInt64 maps an unestablished (nil) measurement to SQL NULL. A non-nil
// pointer is stored as its value, 0 included: 0 is a real measurement.
func nullableInt64(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

// ConfinePeakHistory returns aggregate confine observations for one exact
// signature when repo context is empty/legacy.
func (db *DB) ConfinePeakHistory(ctx context.Context, signature string) (runner.PeakRSSStats, error) {
	return db.ConfinePeakHistoryForRepo(ctx, "", signature)
}

// ConfinePeakHistoryForRepo returns aggregate confine observations for one exact
// (repo, signature) subject (AIRA-321, AIRA-384).
func (db *DB) ConfinePeakHistoryForRepo(ctx context.Context, repo, signature string) (runner.PeakRSSStats, error) {
	return db.ResourcePeakHistoryForRepo(ctx, ResourcePeakKindConfine, repo, signature)
}

// ResourcePeakHistory returns aggregate observations for one exact
// (kind, signature) subject with empty/legacy repo context.
func (db *DB) ResourcePeakHistory(ctx context.Context, kind ResourcePeakKind, signature string) (runner.PeakRSSStats, error) {
	return db.ResourcePeakHistoryForRepo(ctx, kind, "", signature)
}

func scalePctFloor(b, p int64) int64 {
	if b <= 0 || p <= 0 {
		return 0
	}
	return (b/100)*p + ((b%100)*p)/100
}

// ConfinePeakHistoryForCommandKey returns aggregate confine observations for
// one normalized (repo, commandKey) cold-start fallback subject.
func (db *DB) ConfinePeakHistoryForCommandKey(ctx context.Context, repo, commandKey string) (runner.PeakRSSStats, error) {
	conn, err := db.getConfineReadDB(ctx)
	if err != nil {
		return runner.PeakRSSStats{}, translateDBError(err)
	}
	if commandKey == "" {
		return runner.PeakRSSStats{}, nil
	}
	rows, err := conn.QueryContext(ctx, confinePeakHistoryForCommandKeyQuery,
		string(ResourcePeakKindConfine), repo, commandKey, confinePeakHistoryLimit)
	if err != nil {
		return runner.PeakRSSStats{}, translateDBError(err)
	}
	defer rows.Close()
	return scanPeakRSSStats(rows)
}

// ConfinePeakHistoryWithFallback returns exact (repo, signature) history when
// observed, falling back to normalized (repo, commandKey) on cold start.
func (db *DB) ConfinePeakHistoryWithFallback(ctx context.Context, repo, signature, commandKey string) (runner.PeakRSSStats, bool, error) {
	stats, err := db.ConfinePeakHistoryForRepo(ctx, repo, signature)
	if err != nil || stats.TotalCount > 0 || commandKey == "" {
		return stats, false, err
	}
	fallback, err := db.ConfinePeakHistoryForCommandKey(ctx, repo, commandKey)
	if err != nil {
		return runner.PeakRSSStats{}, false, err
	}
	return fallback, fallback.TotalCount > 0, nil
}

// ResourcePeakHistoryForRepo scans the newest 20 rows for (kind, COALESCE(repo, ”), signature)
// and computes anon-aware effective clean demand, per-row cap-ratchet clamping
// (AIRA-318), and nearest-rank P80 wall_ms / avg CPU cores.
func (db *DB) ResourcePeakHistoryForRepo(ctx context.Context, kind ResourcePeakKind, repo, signature string) (runner.PeakRSSStats, error) {
	conn, err := db.getConfineReadDB(ctx)
	if err != nil {
		return runner.PeakRSSStats{}, translateDBError(err)
	}
	rows, err := conn.QueryContext(ctx, `SELECT peak_rss, anon_peak, oom, budget, budget_basis, wall_ms, cpu_us
FROM confine_peak_history
WHERE kind=? AND COALESCE(repo, '')=? AND signature=?
ORDER BY at DESC, rowid DESC
LIMIT ?`, string(kind), repo, signature, confinePeakHistoryLimit)
	if err != nil {
		return runner.PeakRSSStats{}, translateDBError(err)
	}
	defer rows.Close()
	return scanPeakRSSStats(rows)
}

func scanPeakRSSStats(rows *sql.Rows) (runner.PeakRSSStats, error) {
	var stats runner.PeakRSSStats
	var cleanWalls, runTimes []int64
	var cleanAvgCores []float64
	leadingCleanRuns := 0
	seenOOM := false
	for rows.Next() {
		var peakRSS, anonPeak, budget, wallMS, cpuUS sql.NullInt64
		var basis sql.NullString
		var oom int
		if err := rows.Scan(&peakRSS, &anonPeak, &oom, &budget, &basis, &wallMS, &cpuUS); err != nil {
			return runner.PeakRSSStats{}, translateDBError(err)
		}
		hasPeak := peakRSS.Valid && peakRSS.Int64 > 0
		hasAnon := anonPeak.Valid && anonPeak.Int64 > 0
		var rowPeak int64
		if hasPeak {
			rowPeak = peakRSS.Int64
		} else if hasAnon {
			rowPeak = anonPeak.Int64
		}
		if oom == 1 {
			seenOOM = true
			if leadingCleanRuns >= oomDecayCleanRuns {
				// Older OOM superseded by >= 3 consecutive leading clean runs
				// (RANT-197, RANT-210): ignore for OOM escalation and PeakMax
				// while preserving all clean peaks in the 20-row window (AIRA-273).
				continue
			}
			stats.TotalCount++
			if rowPeak > 0 {
				stats.SampleCount++
				if rowPeak > stats.PeakMax {
					stats.PeakMax = rowPeak
				}
			}
			stats.OOMCount++
			if rowPeak > stats.MaxOOMPeak {
				stats.MaxOOMPeak = rowPeak
			}
			continue
		}
		stats.TotalCount++
		if rowPeak > 0 {
			if !seenOOM {
				leadingCleanRuns++
			}
			stats.SampleCount++
			if rowPeak > stats.PeakMax {
				stats.PeakMax = rowPeak
			}
		}
		if rowPeak > stats.MaxCleanPeak {
			stats.MaxCleanPeak = rowPeak
		}
		isCapBudget := budget.Valid && budget.Int64 > 0 && basis.Valid && ResourceBudgetFamily(basis.String) == ResourceBudgetFamilyCap
		if hasAnon {
			stats.CleanAnonSampleCount++
			if anonPeak.Int64 > stats.MaxCleanAnonPeak {
				stats.MaxCleanAnonPeak = anonPeak.Int64
			}
			var rowPeakForCap int64
			if hasPeak {
				rowPeakForCap = peakRSS.Int64
			}
			rowEst := runner.AutoMemoryCap(anonPeak.Int64, rowPeakForCap)
			rowClamped := false
			if isCapBudget && anonPeak.Int64 <= scalePctFloor(budget.Int64, 80) &&
				(!hasPeak || peakRSS.Int64 < scalePctFloor(budget.Int64, 95)) && rowEst > budget.Int64 {
				rowEst = budget.Int64
				rowClamped = true
			}
			if rowEst > stats.EffectiveCleanReserve {
				stats.EffectiveCleanReserve = rowEst
				stats.EffectiveCleanUsedAnon = true
				stats.EffectiveCleanPeak = anonPeak.Int64
				stats.CleanCapClamped = rowClamped
			}
		} else if hasPeak {
			rowEst := runner.GrowByEstimatorMargin(peakRSS.Int64)
			rowClamped := false
			if isCapBudget && peakRSS.Int64 >= scalePctFloor(budget.Int64, 90) && rowEst > budget.Int64 {
				rowEst = budget.Int64
				rowClamped = true
			}
			if rowEst > stats.EffectiveCleanReserve {
				stats.EffectiveCleanReserve = rowEst
				stats.EffectiveCleanUsedAnon = false
				stats.EffectiveCleanPeak = peakRSS.Int64
				stats.CleanCapClamped = rowClamped
			}
		}
		if wallMS.Valid && wallMS.Int64 >= 0 {
			stats.WallSampleCount++
			cleanWalls = append(cleanWalls, wallMS.Int64)
			if wallMS.Int64 > 0 {
				runTimes = append(runTimes, wallMS.Int64)
			}
			if wallMS.Int64 > 0 && cpuUS.Valid && cpuUS.Int64 >= 0 {
				cleanAvgCores = append(cleanAvgCores, float64(cpuUS.Int64)/(float64(wallMS.Int64)*1000.0))
			}
		}
	}
	if err := rows.Err(); err != nil {
		return runner.PeakRSSStats{}, translateDBError(err)
	}
	if len(cleanWalls) > 0 {
		slices.Sort(cleanWalls)
		stats.P80WallMS = cleanWalls[nearestRankIdx(len(cleanWalls), 80)]
	}
	if stats.TimedRuns = len(runTimes); stats.TimedRuns > 0 {
		slices.Sort(runTimes)
		at := func(rank int) int64 { return runTimes[nearestRankIdx(len(runTimes), rank)] }
		stats.P10RunMS, stats.P50RunMS, stats.P90RunMS = at(10), at(50), at(90)
	}
	stats.CPUSampleCount = len(cleanAvgCores)
	if len(cleanAvgCores) > 0 {
		sort.Float64s(cleanAvgCores)
		stats.P80AvgCores = cleanAvgCores[nearestRankIdx(len(cleanAvgCores), 80)]
	}
	return stats, nil
}

func nearestRankIdx(n, pct int) int {
	if n <= 1 {
		return 0
	}
	idx := (pct*n+99)/100 - 1
	if idx < 0 {
		return 0
	}
	if idx >= n {
		return n - 1
	}
	return idx
}

// ResourceBudgetSample is one persisted row as the classifier sees it. Every
// nullable term stays nullable all the way to the classifier: it is the
// classifier's job to name an absence, and it cannot do that if the reader has
// already turned one into a zero.
type ResourceBudgetSample struct {
	Peak        *int64
	AnonPeak    *int64
	OOM         bool
	Budget      *int64
	BudgetBasis string
	At          string
}

// ResourceBudgetSubjectRows is one (kind, signature) subject and its retained
// window, newest first.
type ResourceBudgetSubjectRows struct {
	Kind      ResourcePeakKind
	Repo      string
	Signature string
	Samples   []ResourceBudgetSample
}

const resourceBudgetSelect = `SELECT kind,COALESCE(repo, ''),signature,peak_rss,anon_peak,oom,budget,budget_basis,at
FROM confine_peak_history`

// scanResourceBudgetRow reads the current row of a resourceBudgetSelect query.
// Shared by the unpaged and the streaming reader so the nullable-field handling
// (a NULL or non-positive peak or budget stays nil, never 0) cannot diverge.
func scanResourceBudgetRow(rows *sql.Rows) (kind, repo, signature string, sample ResourceBudgetSample, err error) {
	var at string
	var peak, anonPeak, budget sql.NullInt64
	var basis sql.NullString
	var oom int
	if err := rows.Scan(&kind, &repo, &signature, &peak, &anonPeak, &oom, &budget, &basis, &at); err != nil {
		return "", "", "", ResourceBudgetSample{}, translateDBError(err)
	}
	sample = ResourceBudgetSample{OOM: oom == 1, At: at}
	if peak.Valid && peak.Int64 > 0 {
		value := peak.Int64
		sample.Peak = &value
	}
	if anonPeak.Valid && anonPeak.Int64 > 0 {
		value := anonPeak.Int64
		sample.AnonPeak = &value
	}
	if budget.Valid && budget.Int64 > 0 {
		value := budget.Int64
		sample.Budget = &value
		if basis.Valid {
			sample.BudgetBasis = basis.String
		}
	}
	return kind, repo, signature, sample, nil
}

const resourceBudgetSelectWithRowID = `SELECT rowid,kind,repo,signature,peak_rss,anon_peak,oom,budget,budget_basis,at
FROM confine_peak_history`

func scanResourceBudgetRowsUnordered(rows *sql.Rows) ([]ResourceBudgetSubjectRows, error) {
	type flatRow struct {
		rowid     int64
		kind      string
		repo      string
		signature string
		sample    ResourceBudgetSample
	}
	flat := make([]flatRow, 0, 256)
	for rows.Next() {
		var (
			r                   flatRow
			at                  string
			peak, anonPeak, bgt sql.NullInt64
			repoNull, basis     sql.NullString
			oom                 int
		)
		if err := rows.Scan(&r.rowid, &r.kind, &repoNull, &r.signature, &peak, &anonPeak, &oom, &bgt, &basis, &at); err != nil {
			return nil, translateDBError(err)
		}
		r.repo = repoNull.String
		r.sample = ResourceBudgetSample{OOM: oom == 1, At: at}
		if peak.Valid && peak.Int64 > 0 {
			v := peak.Int64
			r.sample.Peak = &v
		}
		if anonPeak.Valid && anonPeak.Int64 > 0 {
			v := anonPeak.Int64
			r.sample.AnonPeak = &v
		}
		if bgt.Valid && bgt.Int64 > 0 {
			v := bgt.Int64
			r.sample.Budget = &v
			if basis.Valid {
				r.sample.BudgetBasis = basis.String
			}
		}
		flat = append(flat, r)
	}
	if err := rows.Err(); err != nil {
		return nil, translateDBError(err)
	}
	if len(flat) == 0 {
		return []ResourceBudgetSubjectRows{}, nil
	}
	sort.Slice(flat, func(i, j int) bool {
		if flat[i].kind != flat[j].kind {
			return flat[i].kind < flat[j].kind
		}
		if flat[i].repo != flat[j].repo {
			return flat[i].repo < flat[j].repo
		}
		if flat[i].signature != flat[j].signature {
			return flat[i].signature < flat[j].signature
		}
		if flat[i].sample.At != flat[j].sample.At {
			return flat[i].sample.At > flat[j].sample.At
		}
		return flat[i].rowid > flat[j].rowid
	})
	allSamples := make([]ResourceBudgetSample, len(flat))
	for i := range flat {
		allSamples[i] = flat[i].sample
	}
	// Count distinct subjects first so result is allocated once at exact capacity.
	subjectsCount := 1
	for i := 1; i < len(flat); i++ {
		if flat[i].kind != flat[i-1].kind || flat[i].repo != flat[i-1].repo || flat[i].signature != flat[i-1].signature {
			subjectsCount++
		}
	}
	result := make([]ResourceBudgetSubjectRows, 0, subjectsCount)
	for start := 0; start < len(flat); {
		end := start + 1
		for end < len(flat) && flat[end].kind == flat[start].kind && flat[end].repo == flat[start].repo && flat[end].signature == flat[start].signature {
			end++
		}
		result = append(result, ResourceBudgetSubjectRows{
			Kind:      ResourcePeakKind(flat[start].kind),
			Repo:      flat[start].repo,
			Signature: flat[start].signature,
			Samples:   allSamples[start:end:end],
		})
		start = end
	}
	return result, nil
}

func reverseEqualAtSamples(samples []ResourceBudgetSample) {
	for i := 0; i < len(samples); {
		j := i + 1
		for j < len(samples) && samples[j].At == samples[i].At {
			j++
		}
		for l, r := i, j-1; l < r; l, r = l+1, r-1 {
			samples[l], samples[r] = samples[r], samples[l]
		}
		i = j
	}
}

// StreamResourceBudgetSubjects reads the retained history ONE ROW AT A TIME, in
// (kind, COALESCE(repo, ”), signature) order, starting strictly after the cursor
// (afterKind, afterRepo, afterSignature; empty means the beginning -- every row
// has a non-empty signature and kind by the table's CHECKs), and offers each
// COMPLETE subject to take. take returning true keeps going; false stops at once,
// closes the cursor and returns more=true (the subject just offered exists and was
// not taken). End of rows returns the last subject to take and then more=false, so
// more is exact: true if and only if a subject after the last one taken existed
// when it was read.
//
// Memory is bounded by what take keeps plus the one subject in flight (at most
// confinePeakHistoryLimit rows): there is no LIMIT and no slice of every row.
// Ordering is SQLite's BINARY collation, which is Go's bytewise string order, so
// a client may compare cursors with Go's < on strings. A subject is never split.
//
// AIRA-280 / AIRA-384. This is the reader behind the paged confine dump and budget.
func (db *DB) StreamResourceBudgetSubjects(ctx context.Context, afterKind, afterRepo, afterSignature string, take func(ResourceBudgetSubjectRows) bool) (bool, error) {
	conn, err := db.getConfineReadDB(ctx)
	if err != nil {
		return false, translateDBError(err)
	}
	rows, err := conn.QueryContext(ctx, resourceBudgetSelect+` WHERE kind >= ? AND (kind > ? OR (COALESCE(repo, '') >= ? AND (COALESCE(repo, '') > ? OR signature > ?))) ORDER BY kind ASC,COALESCE(repo, '') ASC,signature ASC,at DESC`,
		afterKind, afterKind, afterRepo, afterRepo, afterSignature)
	if err != nil {
		return false, translateDBError(err)
	}
	defer rows.Close()
	var current *ResourceBudgetSubjectRows
	for rows.Next() {
		kind, repo, signature, sample, err := scanResourceBudgetRow(rows)
		if err != nil {
			return false, err
		}
		if current != nil && (string(current.Kind) != kind || current.Repo != repo || current.Signature != signature) {
			reverseEqualAtSamples(current.Samples)
			if !take(*current) {
				return true, nil
			}
			current = nil
		}
		if current == nil {
			current = &ResourceBudgetSubjectRows{Kind: ResourcePeakKind(kind), Repo: repo, Signature: signature}
		}
		current.Samples = append(current.Samples, sample)
	}
	if err := rows.Err(); err != nil {
		return false, translateDBError(err)
	}
	if current != nil {
		reverseEqualAtSamples(current.Samples)
		if !take(*current) {
			return true, nil
		}
	}
	return false, nil
}

// ResourceBudgetSubjects returns every retained subject with its window, newest
// sample first within each subject. Read-only.
func (db *DB) ResourceBudgetSubjects(ctx context.Context) ([]ResourceBudgetSubjectRows, error) {
	conn, err := db.getConfineReadDB(ctx)
	if err != nil {
		return nil, translateDBError(err)
	}
	rows, err := conn.QueryContext(ctx, resourceBudgetSelectWithRowID)
	if err != nil {
		return nil, translateDBError(err)
	}
	defer rows.Close()
	return scanResourceBudgetRowsUnordered(rows)
}

// ResourceBudgetSubjectsForRepo returns every retained subject scoped to repo
// (`COALESCE(repo, ”) = ?`), newest sample first within each subject (AIRA-321).
func (db *DB) ResourceBudgetSubjectsForRepo(ctx context.Context, repo string) ([]ResourceBudgetSubjectRows, error) {
	conn, err := db.getConfineReadDB(ctx)
	if err != nil {
		return nil, translateDBError(err)
	}
	rows, err := conn.QueryContext(ctx, resourceBudgetSelectWithRowID+` WHERE COALESCE(repo, '')=?`, repo)
	if err != nil {
		return nil, translateDBError(err)
	}
	defer rows.Close()
	return scanResourceBudgetRowsUnordered(rows)
}

// ResourceBudgetSubjects returns every retained subject via s.getConfineReadDB directly
// (safe on daemon scopes where s.owner == nil).
func (s *Store) ResourceBudgetSubjects(ctx context.Context) ([]ResourceBudgetSubjectRows, error) {
	conn, err := s.getConfineReadDB(ctx)
	if err != nil {
		return nil, translateDBError(err)
	}
	return (&DB{confineDB: conn}).ResourceBudgetSubjects(ctx)
}

// ResourceBudgetSubjectsForRepo returns retained subjects for repo via s.getConfineReadDB directly
// (safe on daemon scopes where s.owner == nil).
func (s *Store) ResourceBudgetSubjectsForRepo(ctx context.Context, repo string) ([]ResourceBudgetSubjectRows, error) {
	conn, err := s.getConfineReadDB(ctx)
	if err != nil {
		return nil, translateDBError(err)
	}
	return (&DB{confineDB: conn}).ResourceBudgetSubjectsForRepo(ctx, repo)
}

// ResourceBudgetSubject returns one subject's window, newest sample first. A
// subject that has never been seen comes back with an empty sample slice rather
// than an error: "never observed" is an answer, not a failure.
func (db *DB) ResourceBudgetSubject(ctx context.Context, kind ResourcePeakKind, signature string) (ResourceBudgetSubjectRows, error) {
	empty := ResourceBudgetSubjectRows{Kind: kind, Signature: signature}
	conn, err := db.getConfineReadDB(ctx)
	if err != nil {
		return empty, translateDBError(err)
	}
	rows, err := conn.QueryContext(ctx, resourceBudgetSelectWithRowID+` WHERE kind=? AND COALESCE(repo, '')='' AND signature=?`,
		string(kind), signature)
	if err != nil {
		return empty, translateDBError(err)
	}
	defer rows.Close()
	subjects, err := scanResourceBudgetRowsUnordered(rows)
	if err != nil {
		return empty, err
	}
	if len(subjects) == 0 {
		return empty, nil
	}
	return subjects[0], nil
}
