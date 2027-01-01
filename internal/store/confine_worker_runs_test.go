package store

import (
	"context"
	"testing"
	"time"

	"aira/internal/runner"
)

// verifies: AIRA-449 — `confine --stats` adds CPU time to the totals and to each group
// (only launched runs that recorded both halves; the rest counted as unevaluated, and no
// CPU reads "-", never 0), each group's recorded worker leases joined on the parent scope
// id, and a worker block: granted worker admissions with their waits from the admission
// records and the ended worker leases. The block honours --since and is unevaluated under
// a repo filter. The worker rows are pruned with the admission records.
func TestConfineStatsCPUAndWorkers(t *testing.T) {
	db := openConfineHistoryTestDB(t)
	ctx := context.Background()
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	nowMS := now.UnixMilli()
	us := func(v int64) *int64 { return &v }
	run := func(scope, key string, started int64, user, sys *int64) {
		t.Helper()
		if err := db.RecordConfineRun(ctx, runner.ConfineRunReport{
			ScopeID: scope, Repo: "aaaaaaaaaaaaaaaa", CommandKey: key, EnqueuedAtMS: nowMS - 60_000,
			StartedAtMS: started, EndedAtMS: nowMS - 1000, WallMS: 30_000, AdmitOutcome: "immediate",
			Containment: "enforced", CPUUserUS: user, CPUSysUS: sys,
		}); err != nil {
			t.Fatal(err)
		}
	}
	started := nowMS - 50_000
	run("CONFINE-a-1-x", "fam-a", started, us(1_000_000), us(500_000))
	run("CONFINE-a-2-x", "fam-a", started, us(2_000_000), us(0))
	run("CONFINE-a-3-x", "fam-a", started, us(7_000_000), nil)     // half a reading: unevaluated
	run("CONFINE-a-4-x", "fam-a", 0, us(9_000_000), us(9_000_000)) // never ran
	run("CONFINE-b-1-x", "fam-b", started, nil, nil)

	worker := func(scope, parent string, ended time.Time, wall, cpu *int64) {
		t.Helper()
		if err := db.RecordConfineWorkerRun(ctx, ConfineWorkerRun{ScopeID: scope, ParentScopeID: parent, EndedAt: ended, WallMS: wall, CPUUsec: cpu}); err != nil {
			t.Fatal(err)
		}
	}
	worker("CONFINE-aitest-w1-1-x", "CONFINE-a-1-x", now, us(20_000), us(3_000_000))
	worker("CONFINE-aitest-w2-1-x", "CONFINE-a-1-x", now, nil, nil)
	worker("CONFINE-aitest-w3-9-x", "CONFINE-gone-9-x", now, us(5_000), us(1_500_000))
	worker("CONFINE-aitest-w4-9-x", "CONFINE-a-2-x", now.Add(-48*time.Hour), us(5_000), us(9_000_000))

	for _, obs := range []AdmitObservation{
		{DecidedAt: now, IsWorker: true, Decision: "granted", WaitedMS: 1000},
		{DecidedAt: now, IsWorker: true, Decision: "granted", WaitedMS: 2000},
		{DecidedAt: now, IsWorker: true, Decision: "granted", WaitedMS: 10_000},
		{DecidedAt: now, IsWorker: true, Decision: "queued", WaitedMS: 50_000},
		{DecidedAt: now, Decision: "granted", WaitedMS: 70_000},
		{DecidedAt: now.Add(-48 * time.Hour), IsWorker: true, Decision: "granted", WaitedMS: 90_000},
	} {
		obs.MeasuredAt, obs.SliceVerdict, obs.FreeVerdict = obs.DecidedAt, "unevaluated", "unevaluated"
		if err := db.RecordAdmitObservations(ctx, []AdmitObservation{obs}); err != nil {
			t.Fatal(err)
		}
	}

	since := nowMS - 24*3600*1000
	result, err := db.QueryConfineRunsStats(ctx, runner.ConfineStatsFilter{All: true, SinceMS: &since})
	if err != nil {
		t.Fatal(err)
	}
	ms := func(p *int64) any {
		if p == nil {
			return nil
		}
		return *p
	}
	if got := ms(result.Totals.TotalCPUMS); got != int64(3500) || result.Totals.CPUUnevaluatedRuns != 2 {
		t.Fatalf("totals cpu=%v unevaluated=%d, want 3500 and 2", got, result.Totals.CPUUnevaluatedRuns)
	}
	groups := map[string]runner.ConfineStatsGroupRow{}
	for _, g := range result.Groups {
		groups[g.Key] = g
	}
	a, b := groups["fam-a"], groups["fam-b"]
	if ms(a.TotalCPUMS) != int64(3500) || a.CPUUnevaluatedRuns != 1 || a.Workers != 3 || ms(a.WorkerCPUMS) != int64(12_000) || a.WorkerCPUUnevaluated != 1 {
		t.Fatalf("fam-a cpu=%v unevaluated=%d workers=%d worker-cpu=%v worker-unevaluated=%d, want 3500, 1, 3, 12000, 1",
			ms(a.TotalCPUMS), a.CPUUnevaluatedRuns, a.Workers, ms(a.WorkerCPUMS), a.WorkerCPUUnevaluated)
	}
	if b.TotalCPUMS != nil || b.CPUUnevaluatedRuns != 1 || b.Workers != 0 || b.WorkerCPUMS != nil {
		t.Fatalf("fam-b cpu=%v unevaluated=%d workers=%d, want none, 1, 0", ms(b.TotalCPUMS), b.CPUUnevaluatedRuns, b.Workers)
	}
	w := result.Workers
	if w == nil || w.Verdict != "ok" || w.Admissions != 3 || w.TotalWaitMS != 13_000 || ms(w.P50WaitMS) != int64(2000) || ms(w.P95WaitMS) != int64(10_000) {
		t.Fatalf("workers = %+v, want ok, 3 admissions, 13000 ms, p50 2000, p95 10000", w)
	}
	if w.Recorded != 3 || ms(w.CPUMS) != int64(4500) || w.CPUUnevaluated != 1 {
		t.Fatalf("worker leases = %+v, want 3 ended, 4500 ms cpu (1 unevaluated)", w)
	}

	narrowed, err := db.QueryConfineRunsStats(ctx, runner.ConfineStatsFilter{Repo: "aaaaaaaaaaaaaaaa", SinceMS: &since})
	if err != nil {
		t.Fatal(err)
	}
	if narrowed.Workers == nil || narrowed.Workers.Verdict != "unevaluated" || narrowed.Workers.Reason == "" || narrowed.Workers.Admissions != 0 {
		t.Fatalf("repo-filtered workers = %+v, want unevaluated with a reason", narrowed.Workers)
	}

	if err := db.PruneConfineTables(ctx, now.Add(confineObserveRetentionAge-time.Hour)); err != nil {
		t.Fatal(err)
	}
	conn, err := db.getConfineDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var kept int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM confine_worker_runs`).Scan(&kept); err != nil || kept != 3 {
		t.Fatalf("after the prune %d worker rows (err=%v), want the 3 inside 30 days", kept, err)
	}
}

// verifies: AIRA-449 — a CPU sum over worker leases none of which has a reading is none
// (nil), never 0, in a group and in the worker block, and the rows left out are counted;
// a query narrowed by --session, --command or --ticket (not only by repo) gets an
// unevaluated worker block.
func TestConfineStatsUnreadWorkerCPUAndNarrowing(t *testing.T) {
	db := openConfineHistoryTestDB(t)
	ctx := context.Background()
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	nowMS := now.UnixMilli()
	user, sys := int64(1_000_000), int64(0)
	if err := db.RecordConfineRun(ctx, runner.ConfineRunReport{
		ScopeID: "CONFINE-c-1-x", Owner: "sess-c", Repo: "cccccccccccccccc", TicketID: "AIRA-1", CommandKey: "fam-c",
		EnqueuedAtMS: nowMS - 60_000, StartedAtMS: nowMS - 50_000, EndedAtMS: nowMS - 1000, WallMS: 49_000,
		AdmitOutcome: "immediate", Containment: "enforced", CPUUserUS: &user, CPUSysUS: &sys,
	}); err != nil {
		t.Fatal(err)
	}
	wall := int64(1000)
	for _, scope := range []string{"CONFINE-aitest-w1-1-c", "CONFINE-aitest-w2-1-c"} {
		if err := db.RecordConfineWorkerRun(ctx, ConfineWorkerRun{ScopeID: scope, ParentScopeID: "CONFINE-c-1-x", EndedAt: now, WallMS: &wall}); err != nil {
			t.Fatal(err)
		}
	}

	result, err := db.QueryConfineRunsStats(ctx, runner.ConfineStatsFilter{All: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Groups) != 1 {
		t.Fatalf("groups = %+v, want fam-c only", result.Groups)
	}
	if g := result.Groups[0]; g.Key != "fam-c" || g.Workers != 2 || g.WorkerCPUMS != nil || g.WorkerCPUUnevaluated != 2 {
		t.Fatalf("fam-c workers=%d worker-cpu=%v unevaluated=%d, want 2, none, 2", g.Workers, g.WorkerCPUMS, g.WorkerCPUUnevaluated)
	}
	if w := result.Workers; w == nil || w.Verdict != "ok" || w.Recorded != 2 || w.CPUMS != nil || w.CPUUnevaluated != 2 {
		t.Fatalf("workers = %+v, want ok, 2 ended, no cpu, 2 unevaluated", w)
	}

	for name, filter := range map[string]runner.ConfineStatsFilter{
		"repo":    {Repo: "cccccccccccccccc"},
		"session": {All: true, Session: "sess-c"},
		"command": {All: true, Command: "fam-c"},
		"ticket":  {All: true, Ticket: "AIRA-1"},
	} {
		narrowed, err := db.QueryConfineRunsStats(ctx, filter)
		if err != nil {
			t.Fatal(err)
		}
		if narrowed.Verdict != "ok" || narrowed.Totals.TotalRuns != 1 {
			t.Fatalf("%s: verdict=%q runs=%d, want the one run matched", name, narrowed.Verdict, narrowed.Totals.TotalRuns)
		}
		if w := narrowed.Workers; w == nil || w.Verdict != "unevaluated" || w.Reason == "" || w.Recorded != 0 {
			t.Fatalf("%s-filtered workers = %+v, want unevaluated with a reason", name, w)
		}
	}
}
