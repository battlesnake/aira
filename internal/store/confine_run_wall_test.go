package store

import (
	"context"
	"testing"
	"time"
)

// verifies: AIRA-434 — nearest-rank run-time percentiles over the 20-row window,
// OOM kills left out. AIRA-442 — a wall time of 0 ms is no run there, and still
// counts in the figures admission uses. Mutations: an off-by-one rank; the OOM
// rows counted; the zeros counted, or dropped from both.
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
	for i := range 10 {
		record("zeros", i, int64(max(i-4, 0))*1000, false) // five zeros, then 1..5 s
	}
	for _, test := range []struct {
		signature          string
		samples, runs      int
		p10, p50, p80, p90 int64
	}{
		{"full", 20, 20, 2000, 10000, 16000, 18000},
		{"oom", 10, 10, 1000, 5000, 8000, 9000},
		{"zeros", 10, 5, 1000, 3000, 3000, 5000},
	} {
		got, err := db.ConfinePeakHistoryForRepo(ctx, "aaaaaaaaaaaaaaaa", test.signature)
		if err != nil {
			t.Fatal(err)
		}
		if got.WallSampleCount != test.samples || got.TimedRuns != test.runs || got.P10RunMS != test.p10 || got.P50RunMS != test.p50 || got.P80WallMS != test.p80 || got.P90RunMS != test.p90 {
			t.Fatalf("%s: got %+v, want %+v", test.signature, got, test)
		}
	}
}
