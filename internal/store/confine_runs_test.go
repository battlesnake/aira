package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aira/internal/domain"
	"aira/internal/runner"
)

func TestConfineRunsLedgerStatsRetentionAndCommandLatency(t *testing.T) {
	base := t.TempDir()
	s := testStore(t, base, base+"/common", base+"/state")
	db := s.owner
	ctx := context.Background()

	repoID, ok := s.resolveConfineRepoID()
	if !ok || len(repoID) != 16 {
		t.Fatalf("resolveConfineRepoID() = (%q, %v), want 16-hex repo ID", repoID, ok)
	}

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	nowMS := now.UnixMilli()
	anon200M := int64(200 << 20)
	peak1G := int64(1 << 30)

	for i := 0; i < 6; i++ {
		wall := int64((i + 1) * 100)
		err := db.RecordConfineRun(ctx, runner.ConfineRunReport{
			ScopeID:         "aira-job-cmd-" + string(rune('a'+i)) + ".scope",
			Owner:           "sess-alpha",
			Repo:            repoID,
			TicketID:        "AIRA-383",
			Phase:           "build",
			Label:           "unit",
			CommandKey:      "label:unit",
			ArgvPreview:     "go test ./...",
			EnqueuedAtMS:    nowMS - 10_000,
			StartedAtMS:     nowMS - 9_000,
			EndedAtMS:       nowMS - int64(1000-i*10),
			WaitMS:          50,
			WallMS:          wall,
			AdmitOutcome:    "admitted",
			Containment:     "enforced",
			ScopeIntegrity:  string(runner.ScopeContained),
			ExitCode:        0,
			TerminatedBy:    runner.ConfineTerminatedNormal,
			BookedBytes:     1 << 30,
			CapBytes:        1 << 30,
			CPUReserved:     1,
			ReserveBasis:    "fallback:no-history",
			AnonPeakBytes:   &anon200M,
			CgroupPeakBytes: &peak1G,
		})
		if err != nil {
			t.Fatalf("RecordConfineRun %d: %v", i, err)
		}
	}

	// Add one OOM run and one ran=no rejection.
	if err := db.RecordConfineRun(ctx, runner.ConfineRunReport{
		ScopeID:         "aira-job-oom.scope",
		Owner:           "sess-beta",
		Repo:            repoID,
		CommandKey:      "argv:pytest",
		ArgvPreview:     "pytest",
		EnqueuedAtMS:    nowMS - 5000,
		StartedAtMS:     nowMS - 4000,
		EndedAtMS:       nowMS - 100,
		WaitMS:          10,
		WallMS:          3900,
		AdmitOutcome:    "admitted",
		Containment:     "enforced",
		ScopeIntegrity:  string(runner.ScopeContained),
		ExitCode:        137,
		OOMKilled:       true,
		TerminatedBy:    "oom",
		BookedBytes:     512 << 20,
		CapBytes:        512 << 20,
		CgroupPeakBytes: &peak1G,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordConfineRun(ctx, runner.ConfineRunReport{
		ScopeID:      "aira-job-rejected.scope",
		Owner:        "sess-beta",
		Repo:         repoID,
		CommandKey:   "argv:heavy",
		ArgvPreview:  "heavy",
		EnqueuedAtMS: nowMS - 200,
		StartedAtMS:  0,
		EndedAtMS:    nowMS - 150,
		WaitMS:       50,
		WallMS:       0,
		AdmitOutcome: "rejected:E_ADMIT_TOO_LARGE",
		Containment:  "none",
		ExitCode:     1,
		TerminatedBy: "never-ran",
	}); err != nil {
		t.Fatal(err)
	}

	byCmd, err := db.QueryConfineRunsStats(ctx, runner.ConfineStatsFilter{Repo: repoID, By: "command"})
	if err != nil {
		t.Fatalf("QueryConfineRunsStats(command): %v", err)
	}
	if byCmd.Verdict != "ok" || byCmd.Totals.TotalRuns != 8 || byCmd.Totals.LaunchedRuns != 7 || byCmd.Totals.NeverRanRuns != 1 || byCmd.Totals.OOMRuns != 1 {
		t.Fatalf("unexpected totals: %+v", byCmd)
	}

	byWasted, err := db.QueryConfineRunsStats(ctx, runner.ConfineStatsFilter{Repo: repoID, By: "wasted", Limit: 3})
	if err != nil {
		t.Fatalf("QueryConfineRunsStats(wasted): %v", err)
	}
	if len(byWasted.Runs) != 3 || byWasted.Runs[0].WastedByteMS == nil || *byWasted.Runs[0].WastedByteMS <= 0 {
		t.Fatalf("unexpected wasted rows: %+v", byWasted)
	}

	byOOM, err := db.QueryConfineRunsStats(ctx, runner.ConfineStatsFilter{Repo: repoID, By: "oom"})
	if err != nil || len(byOOM.Runs) != 1 || byOOM.Runs[0].ScopeID != "aira-job-oom.scope" {
		t.Fatalf("unexpected oom rows: %+v err=%v", byOOM, err)
	}

	// Verify command-latency gauge works even when s.owner is nil (daemon scope),
	// both via commonDir fallback and via 64-hex projectID, and never panics when
	// projectID is a short non-hex string (P1-2).
	daemonScope := &Store{db: s.db, projectID: s.projectID, commonDir: s.commonDir}
	gauge, err := ComputeGauge(daemonScope, "command-latency")
	if err != nil {
		t.Fatalf("ComputeGauge(command-latency): %v", err)
	}
	if gauge.Unevaluated || gauge.Universe.Count != 2 {
		t.Fatalf("unexpected command-latency gauge: %+v", gauge)
	}
	unitCell, ok := gauge.Breakdown["label:unit"]
	if !ok || unitCell.Fields["p50_ms"].Unevaluated {
		t.Fatalf("expected evaluated p50_ms on 6 runs: %+v", unitCell)
	}

	hexScope := &Store{db: s.db, projectID: repoID + strings.Repeat("0", 48)}
	hexGauge, err := ComputeGauge(hexScope, "command-latency")
	if err != nil || hexGauge.Unevaluated || hexGauge.Universe.Count != 2 {
		t.Fatalf("expected 64-hex projectID scope to resolve repoID: %+v err=%v", hexGauge, err)
	}

	shortScope := &Store{db: s.db, projectID: "routing-project"}
	shortGauge, err := ComputeGauge(shortScope, "command-latency")
	if err != nil || !shortGauge.Unevaluated {
		t.Fatalf("short non-hex projectID with no commonDir must return unevaluated without panic: %+v err=%v", shortGauge, err)
	}

	// Verify PruneConfineTables removes runs >14d and peak history >30d.
	oldRunMS := now.Add(-15 * 24 * time.Hour).UnixMilli()
	if err := db.RecordConfineRun(ctx, runner.ConfineRunReport{
		ScopeID:      "aira-job-old.scope",
		Repo:         repoID,
		CommandKey:   "argv:old",
		EnqueuedAtMS: oldRunMS - 100,
		StartedAtMS:  oldRunMS - 50,
		EndedAtMS:    oldRunMS,
		AdmitOutcome: "admitted",
		Containment:  "enforced",
		ExitCode:     0,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
		Kind:      ResourcePeakKindConfine,
		Repo:      repoID,
		Signature: "old\x00cmd",
		Peak:      &anon200M,
		At:        now.Add(-31 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
		Kind:      ResourcePeakKindConfine,
		Repo:      repoID,
		Signature: "fresh\x00cmd",
		Peak:      &anon200M,
		At:        now.Add(-2 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.PruneConfineTables(ctx, now); err != nil {
		t.Fatalf("PruneConfineTables: %v", err)
	}
	afterPrune, err := db.QueryConfineRunsStats(ctx, runner.ConfineStatsFilter{Repo: repoID, By: "command"})
	if err != nil || afterPrune.Totals.TotalRuns != 8 {
		t.Fatalf("expected old run pruned leaving 8 runs, got %+v err=%v", afterPrune, err)
	}
	oldPeak, err := db.ConfinePeakHistoryForRepo(ctx, repoID, "old\x00cmd")
	if err != nil || oldPeak.TotalCount != 0 {
		t.Fatalf("expected >30d peak history pruned, got %+v err=%v", oldPeak, err)
	}
	freshPeak, err := db.ConfinePeakHistoryForRepo(ctx, repoID, "fresh\x00cmd")
	if err != nil || freshPeak.TotalCount != 1 {
		t.Fatalf("expected fresh peak history retained, got %+v err=%v", freshPeak, err)
	}
}

func TestConfinePeakHistoryRepoKeyingCapClampAndP80(t *testing.T) {
	db := openConfineHistoryTestDB(t)
	ctx := context.Background()
	base := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)

	repoA := "0123456789abcdef"
	repoB := "fedcba9876543210"
	sig := "pytest"

	// Repo A: 500 MiB anon under 1 GiB cap (filled to 1 GiB by page cache).
	// 1.20 * 500 MiB = 600 MiB; Repo B: 3 GiB anon under 4 GiB cap -> 3.6 GiB.
	for i := 0; i < 5; i++ {
		peakA, anonA, capA := int64(1<<30), int64(500<<20), int64(1<<30)
		wallA := int64((i + 1) * 1000) // 1000..5000 -> p80 = 4000
		cpuA := wallA * 2000           // 2.0 avg cores
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repoA, Signature: sig,
			Peak: &peakA, AnonPeak: &anonA, Budget: &capA, BudgetBasis: "cap:daemon:reserve",
			WallMS: &wallA, CPUUS: &cpuA, At: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}

		peakB, anonB, capB := int64(4<<30), int64(3<<30), int64(4<<30)
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repoB, Signature: sig,
			Peak: &peakB, AnonPeak: &anonB, Budget: &capB, BudgetBasis: "cap:daemon:reserve",
			At: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}

	statsA, err := db.ConfinePeakHistoryForRepo(ctx, repoA, sig)
	if err != nil {
		t.Fatal(err)
	}
	wantEstA := runner.GrowByAnonMargin(500 << 20)
	if statsA.EffectiveCleanReserve != wantEstA || statsA.P80WallMS != 4000 || statsA.P80AvgCores != 2.0 {
		t.Fatalf("repoA stats=%+v, want EffectiveCleanReserve=%d P80WallMS=4000 P80AvgCores=2.0", statsA, wantEstA)
	}

	statsB, err := db.ConfinePeakHistoryForRepo(ctx, repoB, sig)
	if err != nil {
		t.Fatal(err)
	}
	// In repoB, 3 GiB <= 80% of 4 GiB (3.2 GiB) and 1.20 * 3 GiB = 3.6 GiB <= 4 GiB, so unclamped 3.6 GiB.
	wantEstB := runner.GrowByAnonMargin(3 << 30)
	if statsB.EffectiveCleanReserve != wantEstB {
		t.Fatalf("repoB stats=%+v, want EffectiveCleanReserve=%d", statsB, wantEstB)
	}

	// AIRA-318 cap-ratchet clamp:
	// (a) anon_peak = 800 MiB (80% of 1 GiB cap) -> 1.20 * 800 MiB = 960 MiB <= 1 GiB;
	//     anon_peak = 850 MiB (>80%) grows above 1 GiB;
	//     anon_peak = 800 MiB against 900 MiB cap? 800/900 = 88.8% > 80%.
	//     anon_peak = 750 MiB against 950 MiB cap? 750 <= 760 (80%), 1.20*750 = 900 <= 950 -> wait:
	//     1.20 * 0.80 = 0.96 <= 1.00! What about small caps < 80 MiB where 64 MiB floor > cap? E.g. 50 MiB cap with 20 MiB anon -> 64 MiB clamped to 50 MiB!
	// (b) legacy/fallback row (anon_peak = NULL) with peak_rss = 1 GiB at 1 GiB cap:
	//     1.15 * 1 GiB = 1.15 GiB > 1 GiB -> MUST clamp to 1 GiB instead of ratcheting!
	for i := 0; i < 3; i++ {
		peak, capBytes := int64(1<<30), int64(1<<30)
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repoA, Signature: "pagecache-heavy",
			Peak: &peak, Budget: &capBytes, BudgetBasis: "cap:daemon:reserve",
			At: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	clampedStats, err := db.ConfinePeakHistoryForRepo(ctx, repoA, "pagecache-heavy")
	if err != nil {
		t.Fatal(err)
	}
	if !clampedStats.CleanCapClamped || clampedStats.EffectiveCleanReserve != 1<<30 {
		t.Fatalf("expected legacy at-cap clean row to clamp at 1 GiB, got %+v", clampedStats)
	}
	est, ok, basis := runner.EstimateMemoryReserve(clampedStats, 0)
	if !ok || est != 1<<30 {
		t.Fatalf("EstimateMemoryReserve(clampedStats) = (%d, %v, %q), want 1 GiB", est, ok, basis)
	}

	// Verify migration guard on anon_peak and cpu_us.
	legacyDir := t.TempDir()
	legacyPath := filepath.Join(legacyDir, "legacy.db")
	raw, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE confine_peak_history (
		signature TEXT NOT NULL, peak_rss INTEGER, oom INTEGER NOT NULL, at TEXT NOT NULL
	)`); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	migrated, err := OpenDB(legacyPath, filepath.Join(legacyDir, "registry.jsonl"))
	if err != nil {
		t.Fatalf("OpenDB migrate: %v", err)
	}
	defer migrated.Close()
	assertLosingRacerIsANoOp(t, migrated, "confine_peak_history", "anon_peak", `ALTER TABLE confine_peak_history ADD COLUMN anon_peak INTEGER`)
	assertLosingRacerIsANoOp(t, migrated, "confine_peak_history", "cpu_us", `ALTER TABLE confine_peak_history ADD COLUMN cpu_us INTEGER`)
}

func TestConfineIndexesCursorPruneWorktreeTicketsAndOverflow(t *testing.T) {
	base := t.TempDir()
	s := testStore(t, base, base+"/common", base+"/state")
	db := s.owner
	ctx := context.Background()

	// 1. Verify confine_peak_history_at and idx_confine_runs_ended exist in sqlite_master.
	for _, idxName := range []string{"confine_peak_history_at", "idx_confine_runs_ended"} {
		var found string
		if err := db.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idxName).Scan(&found); err != nil || found != idxName {
			t.Fatalf("missing index %q in sqlite_master: err=%v", idxName, err)
		}
	}

	// 2. ResolveUnambiguousWorktreeTicket: 0 tickets -> "", 1 ticket -> ticket, 2 tickets -> "", other repo -> "".
	// Use CanonicalScopeIdentity so project_id is the canonical 64-hex SHA256 whose 16-hex prefix equals repoID.
	projectID, worktreeID, err := CanonicalScopeIdentity(s.commonDir, s.commonDir)
	if err != nil {
		t.Fatal(err)
	}
	repoID := projectID[:16]
	realScope, err := NewScope(db, ScopeOptions{
		Root: base + "/wt", CommonDir: s.commonDir, GitDir: s.commonDir,
		ProjectID: projectID, WorktreeID: worktreeID, ProjectSlug: "wt-demo",
		Prefixes: []string{"WT"}, Bootstrap: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := db.ResolveUnambiguousWorktreeTicket(ctx, repoID, worktreeID); got != "" {
		t.Fatalf("0 tickets resolved %q, want empty", got)
	}
	if _, err := realScope.RegisterWorktreeBinding(ctx, domain.WorktreeBindingInput{TicketID: "WT-383", Owner: "sess-1"}); err != nil {
		t.Fatal(err)
	}
	if got := db.ResolveUnambiguousWorktreeTicket(ctx, repoID, worktreeID); got != "WT-383" {
		t.Fatalf("1 ticket resolved %q, want WT-383", got)
	}
	if gotOther := db.ResolveUnambiguousWorktreeTicket(ctx, "ffffffffffffffff", worktreeID); gotOther != "" {
		t.Fatalf("mismatched repo resolved %q, want empty", gotOther)
	}
	if _, err := realScope.RegisterWorktreeBinding(ctx, domain.WorktreeBindingInput{TicketID: "WT-384", Owner: "sess-1"}); err != nil {
		t.Fatal(err)
	}
	if gotAmb := db.ResolveUnambiguousWorktreeTicket(ctx, repoID, worktreeID); gotAmb != "" {
		t.Fatalf("2 tickets resolved %q, want empty on ambiguity", gotAmb)
	}

	// 3. CleanRuns excludes descendant-escaped / migrated / handoff-unverified, AND wasted overflow clamps to MaxInt64.
	// Choose slack = 1<<32, wall_ms = (1<<32)+1 -> unsigned 64-bit product wraps to (1<<32) > 0,
	// so naive `wasted < 0` would miss the overflow while `dur > math.MaxInt64/slack` catches it!
	nowMS := time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC).UnixMilli()
	anonOne := int64(1)
	hugeBook := (int64(1) << 32) + 1 // slack = hugeBook - anonOne = 1<<32
	hugeWall := (int64(1) << 32) + 1
	for _, r := range []runner.ConfineRunReport{
		{
			ScopeID: "scope-clean-overflow", Repo: repoID, CommandKey: "cmd:a",
			EnqueuedAtMS: nowMS - 100, StartedAtMS: nowMS - 90, EndedAtMS: nowMS - 50,
			WallMS: hugeWall, AdmitOutcome: "admitted", Containment: "enforced",
			ScopeIntegrity: string(runner.ScopeContained), ExitCode: 0,
			BookedBytes: hugeBook, AnonPeakBytes: &anonOne,
		},
		{
			ScopeID: "scope-escaped", Repo: repoID, CommandKey: "cmd:a",
			EnqueuedAtMS: nowMS - 100, StartedAtMS: nowMS - 90, EndedAtMS: nowMS - 40,
			WallMS: 100, AdmitOutcome: "admitted", Containment: "enforced",
			ScopeIntegrity: string(runner.ScopeDescendantEscaped), ExitCode: 0,
			BookedBytes: 64 << 20,
		},
		{
			ScopeID: "scope-unplaced", Repo: repoID, CommandKey: "cmd:a",
			EnqueuedAtMS: nowMS - 100, StartedAtMS: nowMS - 90, EndedAtMS: nowMS - 30,
			WallMS: 100, AdmitOutcome: "admitted", Containment: "enforced",
			ScopeIntegrity: string(runner.ScopeHandoffUnverified), ExitCode: 0,
			BookedBytes: 64 << 20,
		},
	} {
		if err := db.RecordConfineRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	stats, err := db.QueryConfineRunsStats(ctx, runner.ConfineStatsFilter{Repo: repoID, By: "wasted", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Totals.LaunchedRuns != 3 || stats.Totals.CleanRuns != 1 {
		t.Fatalf("Totals=%+v, want LaunchedRuns=3 and CleanRuns=1 (escaped/unplaced excluded)", stats.Totals)
	}
	if len(stats.Runs) != 1 || stats.Runs[0].WastedByteMS == nil || *stats.Runs[0].WastedByteMS != math.MaxInt64 {
		t.Fatalf("expected overflow-clamped MaxInt64 wasted_byte_ms, got %+v", stats.Runs)
	}

	// 4. Cursor-seek pruneConfineRunsMaxRows with exact row cap and ended_at_ms ties broken by scope_id DESC.
	for i := 0; i < 4; i++ {
		if err := db.RecordConfineRun(ctx, runner.ConfineRunReport{
			ScopeID: fmt.Sprintf("tie-scope-%d", i), Repo: repoID, CommandKey: "cmd:tie",
			EnqueuedAtMS: nowMS, StartedAtMS: nowMS, EndedAtMS: nowMS,
			AdmitOutcome: "admitted", Containment: "enforced", ScopeIntegrity: string(runner.ScopeContained),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.pruneConfineRunsMaxRows(ctx, 2); err != nil {
		t.Fatalf("pruneConfineRunsMaxRows(2): %v", err)
	}
	var kept []string
	rows, err := db.db.QueryContext(ctx, `SELECT scope_id FROM confine_runs ORDER BY ended_at_ms DESC, scope_id DESC`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		kept = append(kept, id)
	}
	_ = rows.Close()
	if len(kept) != 2 || kept[0] != "tie-scope-3" || kept[1] != "tie-scope-2" {
		t.Fatalf("cursor-seek prune kept=%v, want [tie-scope-3 tie-scope-2]", kept)
	}
}

func TestConfinePeakHistoryAnonClampBoundariesOverflowAndMixedWindow(t *testing.T) {
	db := openConfineHistoryTestDB(t)
	ctx := context.Background()
	base := time.Date(2026, 11, 28, 6, 0, 0, 0, time.UTC)
	repo := "0123456789abcdef"

	// 1. anon_peak <= 0.80 * budget clamps when GrowByAnonMargin exceeds budget (20 MiB anon at 50 MiB cap -> 64 MiB floor clamped to 50 MiB).
	for i := 0; i < 3; i++ {
		peak, anon, capB := int64(45<<20), int64(20<<20), int64(50<<20)
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo, Signature: "anon-clamp-50m",
			Peak: &peak, AnonPeak: &anon, Budget: &capB, BudgetBasis: "cap:daemon:reserve",
			At: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	stClamp, err := db.ConfinePeakHistoryForRepo(ctx, repo, "anon-clamp-50m")
	if err != nil {
		t.Fatal(err)
	}
	if !stClamp.CleanCapClamped || !stClamp.EffectiveCleanUsedAnon || stClamp.EffectiveCleanReserve != 50<<20 {
		t.Fatalf("anon <=80%% clamp failed: %+v", stClamp)
	}

	// 2. anon_peak > 0.80 * budget does NOT clamp (900 MiB anon at 1024 MiB cap -> 900 > 819, grows to 1080 MiB).
	for i := 0; i < 3; i++ {
		peak, anon, capB := int64(1000<<20), int64(900<<20), int64(1024<<20)
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo, Signature: "anon-noclamp-900m",
			Peak: &peak, AnonPeak: &anon, Budget: &capB, BudgetBasis: "cap:daemon:reserve",
			At: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	stNoClamp, err := db.ConfinePeakHistoryForRepo(ctx, repo, "anon-noclamp-900m")
	if err != nil {
		t.Fatal(err)
	}
	want900 := runner.GrowByAnonMargin(900 << 20)
	if stNoClamp.CleanCapClamped || !stNoClamp.EffectiveCleanUsedAnon || stNoClamp.EffectiveCleanReserve != want900 {
		t.Fatalf("anon >80%% unexpectedly clamped: %+v, want %d", stNoClamp, want900)
	}

	// 3. Overflow-safe huge budget (1<<60 bytes, where budget*80 would overflow signed int64).
	for i := 0; i < 3; i++ {
		hugeCap := int64(1) << 60
		anon := int64(256 << 20)
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo, Signature: "huge-budget",
			Peak: &anon, AnonPeak: &anon, Budget: &hugeCap, BudgetBasis: "cap:operator:--memory-reserve",
			At: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	stHuge, err := db.ConfinePeakHistoryForRepo(ctx, repo, "huge-budget")
	if err != nil || stHuge.CleanCapClamped || stHuge.EffectiveCleanReserve != runner.GrowByAnonMargin(256<<20) {
		t.Fatalf("huge budget overflowed scalePctFloor: %+v err=%v", stHuge, err)
	}

	// 4. Mixed legacy + anon window where LEGACY row wins EffectiveCleanReserve:
	//    - 2 anon rows (one cap-clamped 20 MiB at 50 MiB cap, one 200 MiB at 512 MiB cap)
	//    - 1 legacy row (anon=nil, peak_rss=1000 MiB at 2048 MiB cap -> 1150 MiB wins!)
	//    Must emit f=115 with legacy peak=1000 MiB and NO cap-clamped suffix!
	{
		p1, a1, c1 := int64(45<<20), int64(20<<20), int64(50<<20)
		p2, a2, c2 := int64(300<<20), int64(200<<20), int64(512<<20)
		p3, c3 := int64(1000<<20), int64(2048<<20)
		for idx, obs := range []ResourcePeakObservation{
			{Kind: ResourcePeakKindConfine, Repo: repo, Signature: "mixed-legacy-wins", Peak: &p1, AnonPeak: &a1, Budget: &c1, BudgetBasis: "cap:daemon:reserve"},
			{Kind: ResourcePeakKindConfine, Repo: repo, Signature: "mixed-legacy-wins", Peak: &p2, AnonPeak: &a2, Budget: &c2, BudgetBasis: "cap:daemon:reserve"},
			{Kind: ResourcePeakKindConfine, Repo: repo, Signature: "mixed-legacy-wins", Peak: &p3, Budget: &c3, BudgetBasis: "cap:daemon:reserve"},
		} {
			obs.At = base.Add(time.Duration(idx) * time.Second)
			if err := db.RecordConfinePeak(ctx, obs); err != nil {
				t.Fatal(err)
			}
		}
		stMixed, err := db.ConfinePeakHistoryForRepo(ctx, repo, "mixed-legacy-wins")
		if err != nil {
			t.Fatal(err)
		}
		if stMixed.EffectiveCleanUsedAnon || stMixed.CleanCapClamped || stMixed.EffectiveCleanPeak != 1000<<20 {
			t.Fatalf("mixed window winning-row provenance wrong: %+v", stMixed)
		}
		estMixed, okMixed, basisMixed := runner.EstimateMemoryReserve(stMixed, 0)
		if !okMixed || estMixed != runner.GrowByEstimatorMargin(1000<<20) || strings.Contains(basisMixed, "anon") || !strings.Contains(basisMixed, "f=115") || strings.Contains(basisMixed, "cap-clamped") {
			t.Fatalf("EstimateMemoryReserve(mixed legacy win) = (%d, %v, %q), want legacy f=115 without anon/cap-clamped", estMixed, okMixed, basisMixed)
		}
	}

	// 5. Mixed OOM + small anon window where OOM wins (oomReserve > EffectiveCleanReserve):
	//    Must emit estimate:oom-max=...f=115, NOT f=120!
	{
		pSmall, aSmall, cSmall := int64(250<<20), int64(200<<20), int64(512<<20)
		pOOM, cOOM := int64(1024<<20), int64(1024<<20)
		for i := 0; i < 3; i++ {
			if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
				Kind: ResourcePeakKindConfine, Repo: repo, Signature: "oom-beats-anon",
				Peak: &pSmall, AnonPeak: &aSmall, Budget: &cSmall, BudgetBasis: "cap:daemon:reserve",
				At: base.Add(time.Duration(i) * time.Second),
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo, Signature: "oom-beats-anon",
			Peak: &pOOM, OOM: true, Budget: &cOOM, BudgetBasis: "cap:daemon:reserve",
			At: base.Add(10 * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
		stOOM, err := db.ConfinePeakHistoryForRepo(ctx, repo, "oom-beats-anon")
		if err != nil {
			t.Fatal(err)
		}
		estOOM, okOOM, basisOOM := runner.EstimateMemoryReserve(stOOM, 0)
		if !okOOM || estOOM != runner.GrowByEstimatorMargin(1024<<20) || !strings.Contains(basisOOM, "f=115") || strings.Contains(basisOOM, "f=120") {
			t.Fatalf("EstimateMemoryReserve(oom beats anon) = (%d, %v, %q), want oom f=115", estOOM, okOOM, basisOOM)
		}
	}
}
