package store

import (
	"context"
	"testing"
	"time"
)

// verifies: AIRA-434 — nearest-rank run-time percentiles over the 20-row window,
// OOM kills left out. Mutations: an off-by-one rank; the OOM rows counted.
func TestConfinePeakHistoryRunTimePercentiles(t *testing.T) {
	ctx := context.Background()
	db := openConfineHistoryTestDB(t)
	base := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	record := func(signature string, i int, wall int64, oom bool) {
		t.Helper()
		peak := int64(1000)
		if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
			Kind: ResourcePeakKindConfine, Signature: signature, Peak: &peak, OOM: oom, At: base.Add(time.Duration(i) * time.Second),
			WallMS: &wall, Repo: "aaaaaaaaaaaaaaaa",
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 20 {
		record("full", i, int64((i*7%20)+1)*1000, false) // 1..20 s, shuffled
	}
	for i := range 10 {
		record("oom", i, int64(i+1)*1000, false)
	}
	for i := range 3 {
		record("oom", 10+i, 1, true) // newest, so they are not decayed away
	}
	for _, test := range []struct {
		signature          string
		runs               int
		p10, p50, p80, p90 int64
	}{
		{"full", 20, 2000, 10000, 16000, 18000},
		{"oom", 10, 1000, 5000, 8000, 9000},
	} {
		got, err := db.ConfinePeakHistoryForRepo(ctx, "aaaaaaaaaaaaaaaa", test.signature)
		if err != nil {
			t.Fatal(err)
		}
		if got.WallSampleCount != test.runs || got.P10WallMS != test.p10 || got.P50WallMS != test.p50 || got.P80WallMS != test.p80 || got.P90WallMS != test.p90 {
			t.Fatalf("%s: runs=%d p10=%d p50=%d p80=%d p90=%d, want %+v", test.signature, got.WallSampleCount, got.P10WallMS, got.P50WallMS, got.P80WallMS, got.P90WallMS, test)
		}
	}
}
