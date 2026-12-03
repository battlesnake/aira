package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aira/internal/runner"
)

func openConfineHistoryTestDB(t *testing.T) *DB {
	t.Helper()
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "state.db"), filepath.Join(dir, "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestConfinePeakHistoryUnknownSamplesAndLastTwenty(t *testing.T) {
	db := openConfineHistoryTestDB(t)
	ctx := context.Background()
	base := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)
	exactSignature := "/bin/tool\x00 trailing "
	if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
		Kind: ResourcePeakKindConfine, Signature: exactSignature, OOM: true, At: base,
	}); err != nil {
		t.Fatal(err)
	}
	stats, err := db.ConfinePeakHistory(ctx, exactSignature)
	if err != nil || stats.TotalCount != 1 || stats.SampleCount != 0 || stats.PeakMax != 0 || stats.OOMCount != 1 {
		t.Fatalf("unknown stats=%+v err=%v", stats, err)
	}
	if trimmed, err := db.ConfinePeakHistory(ctx, "/bin/tool\x00 trailing"); err != nil || trimmed.TotalCount != 0 {
		t.Fatalf("signature was not byte-exact: trimmed=%+v err=%v", trimmed, err)
	}
	for index := 1; index <= 25; index++ {
		peak := int64(index)
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Signature: "bounded", Peak: &peak, OOM: index == 25,
			At: base.Add(time.Duration(index) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	stats, err = db.ConfinePeakHistory(ctx, "bounded")
	if err != nil || stats.TotalCount != 20 || stats.SampleCount != 20 || stats.PeakMax != 25 || stats.MaxOOMPeak != 25 || stats.OOMCount != 1 {
		t.Fatalf("bounded stats=%+v err=%v", stats, err)
	}
}

// TestResourcePeakHistoryReportsTheLargestCleanPeak is AIRA-314 T18: the reader
// half of the own-peak floor. PeakMax spans OOM rows, so the floor needs its own
// aggregate, and this pins that the aggregate counts only clean rows with a known
// peak, only of the confine kind, only inside the retention window.
//
// verifies: AIRA-314 §5.1 (1a), T18
func TestResourcePeakHistoryReportsTheLargestCleanPeak(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	record := func(t *testing.T, db *DB, kind ResourcePeakKind, signature string, peak int64, oom bool, at time.Time) {
		t.Helper()
		var value *int64
		if peak > 0 {
			value = &peak
		}
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: kind, Signature: signature, Peak: value, OOM: oom, At: at,
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("a clean peak beside a larger OOM peak", func(t *testing.T) {
		db := openConfineHistoryTestDB(t)
		record(t, db, ResourcePeakKindConfine, "sig", 6979321856, false, base)
		record(t, db, ResourcePeakKindConfine, "sig", 7247757312, true, base.Add(time.Second))
		stats, err := db.ConfinePeakHistory(ctx, "sig")
		if err != nil || stats.MaxCleanPeak != 6979321856 || stats.PeakMax != 7247757312 || stats.MaxOOMPeak != 7247757312 {
			t.Fatalf("stats=%+v err=%v, want MaxCleanPeak 6979321856 beside PeakMax/MaxOOMPeak 7247757312", stats, err)
		}
	})

	t.Run("an OOM row with no peak beside a clean row", func(t *testing.T) {
		db := openConfineHistoryTestDB(t)
		record(t, db, ResourcePeakKindConfine, "sig", 0, true, base)
		record(t, db, ResourcePeakKindConfine, "sig", 2947493888, false, base.Add(time.Second))
		stats, err := db.ConfinePeakHistory(ctx, "sig")
		if err != nil || stats.MaxOOMPeak != 0 || stats.OOMCount != 1 || stats.MaxCleanPeak != 2947493888 || stats.SampleCount != 1 {
			t.Fatalf("stats=%+v err=%v, want MaxOOMPeak 0, OOMCount 1, MaxCleanPeak 2947493888, SampleCount 1", stats, err)
		}
	})

	t.Run("OOM-only history has no clean peak", func(t *testing.T) {
		db := openConfineHistoryTestDB(t)
		record(t, db, ResourcePeakKindConfine, "sig", 2947493888, true, base)
		record(t, db, ResourcePeakKindConfine, "sig", 1473746944, true, base.Add(time.Second))
		stats, err := db.ConfinePeakHistory(ctx, "sig")
		if err != nil || stats.MaxCleanPeak != 0 || stats.PeakMax != 2947493888 {
			t.Fatalf("stats=%+v err=%v, want MaxCleanPeak 0 with PeakMax 2947493888", stats, err)
		}
	})

	t.Run("a clean row with no peak is not a clean peak", func(t *testing.T) {
		db := openConfineHistoryTestDB(t)
		record(t, db, ResourcePeakKindConfine, "sig", 0, false, base)
		stats, err := db.ConfinePeakHistory(ctx, "sig")
		if err != nil || stats.MaxCleanPeak != 0 || stats.TotalCount != 1 {
			t.Fatalf("stats=%+v err=%v, want MaxCleanPeak 0 over one capture-unavailable row", stats, err)
		}
	})

	t.Run("an aitest row under the same signature string is not counted", func(t *testing.T) {
		db := openConfineHistoryTestDB(t)
		record(t, db, ResourcePeakKindPytestWorker, "sig", 8053063680, false, base)
		record(t, db, ResourcePeakKindConfine, "sig", 524288000, false, base.Add(time.Second))
		stats, err := db.ConfinePeakHistory(ctx, "sig")
		if err != nil || stats.MaxCleanPeak != 524288000 {
			t.Fatalf("stats=%+v err=%v, want the confine row's 524288000 only", stats, err)
		}
	})

	t.Run("the largest clean peak, not the newest", func(t *testing.T) {
		db := openConfineHistoryTestDB(t)
		// The LARGER clean row is recorded first, so an aggregate that took the
		// newest clean row would report 524288000.
		record(t, db, ResourcePeakKindConfine, "sig", 2947493888, false, base)
		record(t, db, ResourcePeakKindConfine, "sig", 524288000, false, base.Add(time.Second))
		stats, err := db.ConfinePeakHistory(ctx, "sig")
		if err != nil || stats.MaxCleanPeak != 2947493888 {
			t.Fatalf("stats=%+v err=%v, want MaxCleanPeak 2947493888 (the larger, older clean row)", stats, err)
		}
	})

	t.Run("a row evicted from the retention window no longer counts", func(t *testing.T) {
		db := openConfineHistoryTestDB(t)
		// The OLDEST row is the largest; 20 smaller rows follow, so the 21st write
		// evicts it.
		record(t, db, ResourcePeakKindConfine, "sig", 8053063680, false, base)
		for index := 1; index <= confinePeakHistoryLimit; index++ {
			record(t, db, ResourcePeakKindConfine, "sig", 524288000+int64(index), false, base.Add(time.Duration(index)*time.Second))
		}
		stats, err := db.ConfinePeakHistory(ctx, "sig")
		want := int64(524288000 + confinePeakHistoryLimit)
		if err != nil || stats.MaxCleanPeak != want || stats.TotalCount != confinePeakHistoryLimit {
			t.Fatalf("stats=%+v err=%v, want MaxCleanPeak %d after the largest row was evicted", stats, err, want)
		}
	})
}

// TestConfinePeakHistoryWP2AutoCapAndZeroRatchet verifies RANT-207 / WP-2:
// hard memory.max incorporates 1.00x clean peak_rss (bounded by max(2*anon,
// anon+512 MiB) with a 256 MiB floor) while MaxCleanAnonPeak stays strictly
// anon-based for admission booking, with zero page-cache ratchet.
func TestConfinePeakHistoryWP2AutoCapAndZeroRatchet(t *testing.T) {
	db := openConfineHistoryTestDB(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	repo := "0123456789abcdef"

	const MiB = int64(1 << 20)
	const GiB = int64(1 << 30)

	// 1. wall_golden.py (54 MiB anon, 277 MiB peak under 512 MiB pin):
	//    EffectiveCleanReserve = 277 MiB (cap), MaxCleanAnonPeak = 54 MiB (booking).
	for i := 0; i < 4; i++ {
		peak, anon, capB := 277*MiB, 54*MiB, 512*MiB
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo, Signature: "wall-golden",
			Peak: &peak, AnonPeak: &anon, Budget: &capB, BudgetBasis: "cap:operator:--memory-reserve",
			At: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	stGolden, err := db.ConfinePeakHistoryForRepo(ctx, repo, "wall-golden")
	if err != nil {
		t.Fatal(err)
	}
	if stGolden.EffectiveCleanReserve != 277*MiB || stGolden.MaxCleanAnonPeak != 54*MiB || stGolden.MaxCleanPeak != 277*MiB {
		t.Fatalf("wall-golden stats=%+v, want EffectiveCleanReserve=277MiB MaxCleanAnonPeak=54MiB MaxCleanPeak=277MiB", stGolden)
	}
	est, ok, _ := runner.EstimateMemoryReserve(stGolden, 0)
	if !ok || est != 277*MiB {
		t.Fatalf("EstimateMemoryReserve(wall-golden) = (%d, %v), want 277MiB", est, ok)
	}

	// 2. Streaming-I/O job (100 MiB anon, 16 GiB peak): caps at 612 MiB (not 16 GiB!).
	for i := 0; i < 3; i++ {
		peak, anon, capB := 16*GiB, 100*MiB, 32*GiB
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo, Signature: "streaming-io",
			Peak: &peak, AnonPeak: &anon, Budget: &capB, BudgetBasis: "cap:operator:--memory-reserve",
			At: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	stStream, err := db.ConfinePeakHistoryForRepo(ctx, repo, "streaming-io")
	if err != nil {
		t.Fatal(err)
	}
	if stStream.EffectiveCleanReserve != 612*MiB || stStream.MaxCleanAnonPeak != 100*MiB {
		t.Fatalf("streaming-io stats=%+v, want EffectiveCleanReserve=612MiB MaxCleanAnonPeak=100MiB", stStream)
	}

	// 3. Previously trapped sub-256M cap (64 MiB cap pegged at peak=64 MiB with 45 MiB anon):
	//    must escape to the 256 MiB floor rather than remaining clamped at 64 MiB.
	for i := 0; i < 3; i++ {
		peak, anon, capB := 64*MiB, 45*MiB, 64*MiB
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo, Signature: "trapped-64m",
			Peak: &peak, AnonPeak: &anon, Budget: &capB, BudgetBasis: "cap:daemon:reserve",
			At: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	stTrapped, err := db.ConfinePeakHistoryForRepo(ctx, repo, "trapped-64m")
	if err != nil {
		t.Fatal(err)
	}
	if stTrapped.EffectiveCleanReserve != 256*MiB || stTrapped.CleanCapClamped {
		t.Fatalf("trapped-64m stats=%+v, want EffectiveCleanReserve=256MiB unclamped", stTrapped)
	}
}

// TestConfinePeakHistoryCommandKeyUsesPartialIndex verifies RANT-192 / WP-4a:
// ConfinePeakHistoryForCommandKey includes `AND command_key <> ”` so SQLite
// uses partial index confine_peak_history_cmd_key instead of range-scanning.
func TestConfinePeakHistoryCommandKeyUsesPartialIndex(t *testing.T) {
	db := openConfineHistoryTestDB(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	repo := "0123456789abcdef"

	for i := 0; i < 5; i++ {
		peak := int64((300 + i) << 20)
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo, Signature: "codex\x00run", CommandKey: "codex",
			Peak: &peak, At: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
		// Seed empty command_key rows that must be excluded by the partial index.
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo, Signature: "legacy\x00run", CommandKey: "",
			Peak: &peak, At: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}

	readConn, err := db.getConfineReadDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := readConn.QueryContext(ctx, "EXPLAIN QUERY PLAN "+confinePeakHistoryForCommandKeyQuery,
		string(ResourcePeakKindConfine), repo, "codex", confinePeakHistoryLimit)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(details, " | ")
	if !strings.Contains(plan, "USING INDEX confine_peak_history_cmd_key") {
		t.Fatalf("EXPLAIN QUERY PLAN did not use partial index confine_peak_history_cmd_key: %s", plan)
	}

	stats, err := db.ConfinePeakHistoryForCommandKey(ctx, repo, "codex")
	if err != nil || stats.TotalCount != 5 || stats.PeakMax != 304<<20 {
		t.Fatalf("ConfinePeakHistoryForCommandKey = (%+v, %v), want TotalCount=5 PeakMax=304MiB", stats, err)
	}
}

// TestConfineWALReadPoolConcurrentWithWriter verifies RANT-192 / WP-4a:
// admission and stats reads on confine.db use a dedicated mode=ro WAL pool and
// never block behind an active write transaction on the single-conn writer pool.
func TestConfineWALReadPoolConcurrentWithWriter(t *testing.T) {
	db := openConfineHistoryTestDB(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	repo := "0123456789abcdef"

	peak := int64(400 << 20)
	if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
		Kind: ResourcePeakKindConfine, Repo: repo, Signature: "make\x00test", CommandKey: "make test",
		Peak: &peak, At: base,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordConfineRun(ctx, runner.ConfineRunReport{
		ScopeID: "CONFINE-wal-1", Repo: repo, CommandKey: "make test",
		EnqueuedAtMS: base.UnixMilli(), StartedAtMS: base.UnixMilli(), EndedAtMS: base.Add(time.Second).UnixMilli(),
		WallMS: 1000, AdmitOutcome: "admitted", Containment: "cgroup", ExitCode: 0,
	}); err != nil {
		t.Fatal(err)
	}

	writeConn, err := db.getConfineDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	readConn, err := db.getConfineReadDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if readConn == writeConn {
		t.Fatalf("expected dedicated read-only WAL pool distinct from writer handle")
	}
	if _, execErr := readConn.ExecContext(ctx, `DELETE FROM confine_peak_history`); execErr == nil {
		t.Fatalf("expected confineReadDB to reject writes (mode=ro / query_only=ON)")
	}

	// Occupy the sole writer connection with an open write transaction.
	tx, err := writeConn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO confine_peak_history(kind,signature,peak_rss,oom,at,repo,command_key) VALUES('confine','inflight',12345,0,?,?,?)`,
		base.Add(time.Minute).Format(time.RFC3339Nano), repo, "inflight"); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}

	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if st, err := db.ConfinePeakHistoryForRepo(readCtx, repo, "make\x00test"); err != nil || st.TotalCount != 1 {
		_ = tx.Rollback()
		t.Fatalf("ConfinePeakHistoryForRepo blocked or failed under active writer tx: stats=%+v err=%v", st, err)
	}
	if st, err := db.ConfinePeakHistoryForCommandKey(readCtx, repo, "make test"); err != nil || st.TotalCount != 1 {
		_ = tx.Rollback()
		t.Fatalf("ConfinePeakHistoryForCommandKey blocked or failed under active writer tx: stats=%+v err=%v", st, err)
	}
	if statsRes, err := db.QueryConfineRunsStats(readCtx, runner.ConfineStatsFilter{Repo: repo, By: "command"}); err != nil || statsRes.Totals.TotalRuns != 1 {
		_ = tx.Rollback()
		t.Fatalf("QueryConfineRunsStats blocked or failed under active writer tx: res=%+v err=%v", statsRes, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("db.Close(): %v", err)
	}
	if err := readConn.PingContext(ctx); err == nil {
		t.Fatalf("expected confineReadDB to be closed after db.Close()")
	}
}

// TestConfinePeakHistoryOOMDecay verifies RANT-197 / RANT-210 / WP-4b:
// once >= 3 consecutive leading clean measured runs follow an OOM, older OOMs
// are superseded (OOMCount=0, MaxOOMPeak=0, PeakMax not poisoned) while all
// clean peaks in the 20-row window remain preserved (AIRA-273).
func TestConfinePeakHistoryOOMDecay(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 11, 28, 2, 0, 0, 0, time.UTC)
	repo := "7376fe1bf20539b3"
	const MiB = int64(1 << 20)
	const oomPeak = int64(2_600_427_520)

	t.Run("2 clean runs after OOM do not decay", func(t *testing.T) {
		db := openConfineHistoryTestDB(t)
		pOOM := oomPeak
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo, Signature: "aitest-parent\x00make\x00doc-readers",
			Peak: &pOOM, OOM: true, At: base,
		}); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 2; i++ {
			peak, anon := int64(700+i*100)*MiB, int64(480+i*50)*MiB
			if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
				Kind: ResourcePeakKindConfine, Repo: repo, Signature: "aitest-parent\x00make\x00doc-readers",
				Peak: &peak, AnonPeak: &anon, At: base.Add(time.Duration(i) * time.Hour),
			}); err != nil {
				t.Fatal(err)
			}
		}
		stats, err := db.ConfinePeakHistoryForRepo(ctx, repo, "aitest-parent\x00make\x00doc-readers")
		if err != nil {
			t.Fatal(err)
		}
		if stats.OOMCount != 1 || stats.MaxOOMPeak != oomPeak {
			t.Fatalf("2 clean runs must not decay OOM: got %+v", stats)
		}
	})

	t.Run("3 consecutive clean runs supersede older OOM while preserving older clean peaks", func(t *testing.T) {
		db := openConfineHistoryTestDB(t)
		sig := "aitest-parent\x00make\x00doc-readers"
		// Clean peak OLDER than the OOM must stay preserved (AIRA-273).
		olderCleanPeak, olderCleanAnon := int64(1100)*MiB, int64(600)*MiB
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo, Signature: sig,
			Peak: &olderCleanPeak, AnonPeak: &olderCleanAnon, At: base.Add(-time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		pOOM := oomPeak
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo, Signature: sig,
			Peak: &pOOM, OOM: true, At: base,
		}); err != nil {
			t.Fatal(err)
		}
		for i, pair := range [][2]int64{{703 * MiB, 482 * MiB}, {810 * MiB, 520 * MiB}, {967 * MiB, 632 * MiB}} {
			peak, anon := pair[0], pair[1]
			if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
				Kind: ResourcePeakKindConfine, Repo: repo, Signature: sig,
				Peak: &peak, AnonPeak: &anon, At: base.Add(time.Duration(i+1) * time.Hour),
			}); err != nil {
				t.Fatal(err)
			}
		}
		stats, err := db.ConfinePeakHistoryForRepo(ctx, repo, sig)
		if err != nil {
			t.Fatal(err)
		}
		if stats.OOMCount != 0 || stats.MaxOOMPeak != 0 {
			t.Fatalf("3 consecutive clean runs must supersede older OOM: got %+v", stats)
		}
		if stats.PeakMax != olderCleanPeak || stats.MaxCleanPeak != olderCleanPeak {
			t.Fatalf("PeakMax/MaxCleanPeak must preserve older clean peak (%d) without OOM poisoning: got %+v", olderCleanPeak, stats)
		}
		if stats.MaxCleanAnonPeak != 632*MiB || stats.EffectiveCleanReserve != olderCleanPeak {
			t.Fatalf("unexpected anon/effective stats after OOM decay: %+v", stats)
		}
	})

	t.Run("interleaved newer OOM with only 2 trailing clean runs does not decay", func(t *testing.T) {
		db := openConfineHistoryTestDB(t)
		sig := "interleaved-oom"
		for i := 0; i < 4; i++ {
			peak := int64(500) * MiB
			if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
				Kind: ResourcePeakKindConfine, Repo: repo, Signature: sig,
				Peak: &peak, At: base.Add(time.Duration(i) * time.Minute),
			}); err != nil {
				t.Fatal(err)
			}
		}
		pOOM := oomPeak
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo, Signature: sig,
			Peak: &pOOM, OOM: true, At: base.Add(10 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 2; i++ {
			peak := int64(500) * MiB
			if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
				Kind: ResourcePeakKindConfine, Repo: repo, Signature: sig,
				Peak: &peak, At: base.Add(time.Duration(10+i) * time.Minute),
			}); err != nil {
				t.Fatal(err)
			}
		}
		stats, err := db.ConfinePeakHistoryForRepo(ctx, repo, sig)
		if err != nil {
			t.Fatal(err)
		}
		if stats.OOMCount != 1 || stats.MaxOOMPeak != oomPeak {
			t.Fatalf("only 2 trailing clean runs before newest OOM must NOT decay: got %+v", stats)
		}
	})

	t.Run("capture-unavailable clean runs do not decay OOM", func(t *testing.T) {
		db := openConfineHistoryTestDB(t)
		sig := "unmeasured-clean"
		pOOM := oomPeak
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Repo: repo, Signature: sig,
			Peak: &pOOM, OOM: true, At: base,
		}); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 3; i++ {
			if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
				Kind: ResourcePeakKindConfine, Repo: repo, Signature: sig,
				Peak: nil, At: base.Add(time.Duration(i) * time.Minute),
			}); err != nil {
				t.Fatal(err)
			}
		}
		stats, err := db.ConfinePeakHistoryForRepo(ctx, repo, sig)
		if err != nil {
			t.Fatal(err)
		}
		if stats.OOMCount != 1 || stats.MaxOOMPeak != oomPeak {
			t.Fatalf("capture-unavailable clean runs must not decay OOM: got %+v", stats)
		}
	})
}
