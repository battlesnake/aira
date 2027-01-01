package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"aira/internal/runner"
)

func trendNamed(t *testing.T, result runner.ConfineTrendsResult, name string) runner.ConfineTrend {
	t.Helper()
	index := slices.IndexFunc(result.Series, func(trend runner.ConfineTrend) bool { return trend.Name == name })
	if index < 0 {
		t.Fatalf("no figure %q", name)
	}
	return result.Series[index]
}

// trendPoints is a figure's buckets as text, "." for a gap.
func trendPoints(trend runner.ConfineTrend) string {
	var points []string
	for _, point := range trend.Points {
		if point == nil {
			points = append(points, ".")
		} else {
			points = append(points, fmt.Sprintf("%g", *point))
		}
	}
	text := strings.Join(points, " ")
	if trend.Mean == nil || trend.Max == nil {
		return text + " | none"
	}
	return fmt.Sprintf("%s | %g %g", text, *trend.Mean, *trend.Max)
}

// verifies: AIRA-442 — the samples of a window by bucket: a bucket is its samples'
// mean, one without a sample or with only NULLs is a gap and never 0, a recorded 0
// is a 0, the mean is over samples and not buckets, and a sample before the window
// is left out. CPU use is the counter's rise over the time between two samples;
// a restarted counter and a long silence give none. Mutations: NULL read as 0; the
// mean of the bucket means; the rate across a restart.
func TestConfineTrendsBucketsTheSamples(t *testing.T) {
	db := openConfineSessionsDB(t, t.TempDir())
	now := time.UnixMilli(1_800_000_000_000)
	window := runner.ConfineTrendsWindow{Name: "test", Span: 50 * time.Minute, Bucket: 10 * time.Minute}
	empty, err := db.ConfineTrends(t.Context(), window, now)
	if err != nil || empty.Samples != 0 || empty.FirstSampleMS != 0 || empty.FirstRunMS != 0 || empty.Runs.Ended != 0 || empty.Grants.Jobs != 0 {
		t.Fatalf("empty: %+v %v", empty, err)
	}
	for _, trend := range empty.Series {
		if got := trendPoints(trend); got != ". . . . . | none" {
			t.Fatalf("empty %s: %s", trend.Name, got)
		}
	}
	number := func(v int64) *int64 { return &v }
	sample := func(minute, booked int64, anon, usage *int64) {
		t.Helper()
		if err := db.RecordMemorySample(t.Context(), MemorySample{At: now.Add(time.Duration(minute-50) * time.Minute),
			Leases: LeaseTally{BookedBytes: booked}, SliceAnonBytes: anon, SliceCPUUsageUsec: usage}); err != nil {
			t.Fatal(err)
		}
	}
	second := int64(1_000_000)
	sample(-5, 1000, number(1000), number(0))
	sample(1, 10, number(0), number(100*second))
	sample(2, 20, number(4), number(100*second+120*second)) // 2 cores over the minute
	sample(3, 60, nil, number(100*second+180*second))       // 1 core
	sample(12, 5, nil, number(280*second))
	sample(35, 7, number(9), number(5000*second)) // after a silence
	sample(36, 9, number(3), number(50*second))   // restarted
	sample(37, 8, nil, number(50*second))
	got, err := db.ConfineTrends(t.Context(), window, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Samples != 7 || got.FirstSampleMS != now.Add(-55*time.Minute).UnixMilli() {
		t.Errorf("%d samples, first at %d", got.Samples, got.FirstSampleMS)
	}
	for name, want := range map[string]string{
		"RAM reserved":   "30 5 . 8 . | 17 60",
		"RAM used":       "2 . . 6 . | 4 9",
		"CPU cores used": "1.5 0 . 0 . | 0.75 2",
		"RAM cap":        ". . . . . | none",
	} {
		if text := trendPoints(trendNamed(t, got, name)); text != want {
			t.Errorf("%s: %s, want %s", name, text, want)
		}
	}
}

// verifies: AIRA-442 — jobs only: what started at once, waited and never ran, the
// nearest-rank waits, each thing a job waited for, and one end for each job that
// ran; an outcome that is neither at once nor after a wait is counted as not
// recorded, so the parts add up; the oldest job kept is told, in the window or not; a worker's run and one older than the window are left out. No command text
// is in the reply. Mutations: workers counted; a job that never ran given a wait;
// an out-of-memory kill counted as a signal.
func TestConfineTrendsCountsRuns(t *testing.T) {
	const canary = "canary-7f3a"
	db := openConfineSessionsDB(t, t.TempDir())
	now := time.UnixMilli(1_800_000_000_000)
	next := 0
	run := func(change func(*runner.ConfineRunReport)) {
		t.Helper()
		next++
		report := runner.ConfineRunReport{ScopeID: fmt.Sprintf("run-%d", next), Owner: "s", Repo: repoA, Label: canary, CommandKey: canary, ArgvPreview: canary,
			EnqueuedAtMS: 1, StartedAtMS: 2, EndedAtMS: now.UnixMilli() - 1000, AdmitOutcome: "waited", WaitReason: "cpu", Containment: "enforced", TerminatedBy: runner.ConfineTerminatedNormal}
		change(&report)
		if err := db.RecordConfineRun(t.Context(), report); err != nil {
			t.Fatal(err)
		}
	}
	for wait := int64(1); wait <= 10; wait++ {
		run(func(r *runner.ConfineRunReport) { r.WaitMS = wait * 1000 })
	}
	run(func(r *runner.ConfineRunReport) { r.WaitMS, r.WaitReason = 60_000, "cpu,ram" })
	run(func(r *runner.ConfineRunReport) { r.AdmitOutcome, r.WaitReason, r.ExitCode = "immediate", "", 3 })
	run(func(r *runner.ConfineRunReport) {
		r.AdmitOutcome, r.WaitReason, r.TerminatedBy = "immediate", "", "child-signal:SIGTERM"
	})
	run(func(r *runner.ConfineRunReport) {
		r.AdmitOutcome, r.WaitReason, r.TerminatedBy, r.OOMKilled = "immediate", "", "oom", true
	})
	run(func(r *runner.ConfineRunReport) {
		r.AdmitOutcome, r.WaitReason, r.TerminatedBy, r.TimedOut = "immediate", "", "deadline:wall", true
	})
	run(func(r *runner.ConfineRunReport) {
		r.AdmitOutcome, r.StartedAtMS, r.WaitMS, r.TerminatedBy = "cancelled", 0, 999_000, "never-ran"
	})
	run(func(r *runner.ConfineRunReport) { r.AdmitOutcome, r.WaitReason = "unevaluated", "" })
	run(func(r *runner.ConfineRunReport) { r.ParentScopeID = "run-1" })
	run(func(r *runner.ConfineRunReport) { r.EndedAtMS = now.Add(-2 * time.Hour).UnixMilli() })
	window, err := runner.ParseConfineTrendsWindow("1h")
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.ConfineTrends(t.Context(), window, now)
	if err != nil {
		t.Fatal(err)
	}
	want := runner.ConfineTrendRuns{Ended: 17, NeverRan: 1, AtOnce: 4, Waited: 11, Unrecorded: 1,
		Waits:   runner.ConfineWaits{Jobs: 16, P50MS: 3000, P90MS: 10_000, MaxMS: 60_000},
		Reasons: []runner.ConfineWaits{{Name: "cpu", Jobs: 11, P50MS: 6000, P90MS: 10_000, MaxMS: 60_000}, {Name: "ram", Jobs: 1, P50MS: 60_000, P90MS: 60_000, MaxMS: 60_000}},
		Ends:    map[string]int{"normal": 12, "failed": 1, "signalled": 1, "out of memory": 1, "wall timeout": 1}}
	gotText, _ := json.Marshal(got.Runs)
	wantText, _ := json.Marshal(want)
	if string(gotText) != string(wantText) {
		t.Errorf("runs\n%s\nwant\n%s", gotText, wantText)
	}
	if parts := got.Runs.AtOnce + got.Runs.Waited + got.Runs.Unrecorded + got.Runs.NeverRan; parts != got.Runs.Ended {
		t.Errorf("the parts are %d jobs of %d", parts, got.Runs.Ended)
	}
	if want := now.Add(-2 * time.Hour).UnixMilli(); got.FirstRunMS != want {
		t.Errorf("first job at %d, want %d", got.FirstRunMS, want)
	}
	if all, _ := json.Marshal(got); strings.Contains(string(all), canary) {
		t.Errorf("command text in the reply: %s", all)
	}
}

// verifies: AIRA-442 — grants by session tier, highest first, with the counts of
// priority, pushes and the lane; a job grant stored before those columns is
// counted as unrecorded and is in no other figure; a worker's grant and a queued
// row are neither. Mutation: an unrecorded grant counted as a medium one.
func TestConfineTrendsCountsGrants(t *testing.T) {
	db := openConfineSessionsDB(t, t.TempDir())
	now := time.UnixMilli(1_800_000_000_000)
	row := func(waited int64, job *GrantedJob) AdmitObservation {
		return AdmitObservation{DecidedAt: now.Add(-time.Minute), MeasuredAt: now, Decision: "granted", SliceVerdict: "fits", FreeVerdict: "fits", WaitedMS: waited, Job: job}
	}
	worker, queued := row(5, nil), row(5, nil)
	worker.IsWorker, queued.Decision = true, "queued"
	if err := db.RecordAdmitObservations(context.Background(), []AdmitObservation{
		row(1000, &GrantedJob{Tier: "low", Priority: "normal"}), row(3000, &GrantedJob{Tier: "low", Priority: "normal", Lane: true}),
		row(0, &GrantedJob{Tier: "highest", Priority: "high", Pushed: true}), row(9, &GrantedJob{Priority: "normal"}), row(7, nil), worker, queued,
	}); err != nil {
		t.Fatal(err)
	}
	window, _ := runner.ParseConfineTrendsWindow("1h")
	got, err := db.ConfineTrends(context.Background(), window, now)
	if err != nil {
		t.Fatal(err)
	}
	gotText, _ := json.Marshal(got.Grants)
	wantText, _ := json.Marshal(runner.ConfineTrendGrants{Jobs: 4, Unrecorded: 1, High: 1, Pushed: 1, Lane: 1, Tiers: []runner.ConfineWaits{
		{Name: "unevaluated", Jobs: 1, P50MS: 9, P90MS: 9, MaxMS: 9}, {Name: "highest", Jobs: 1}, {Name: "low", Jobs: 2, P50MS: 1000, P90MS: 3000, MaxMS: 3000}}})
	if string(gotText) != string(wantText) {
		t.Fatalf("grants\n%s\nwant\n%s", gotText, wantText)
	}
}
