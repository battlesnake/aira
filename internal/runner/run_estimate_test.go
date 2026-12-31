package runner

import (
	"testing"
	"time"
)

func wallStats(runs int, p10, p50, p90 int64) PeakRSSStats {
	return PeakRSSStats{TotalCount: runs, SampleCount: runs, WallSampleCount: runs, P10WallMS: p10, P50WallMS: p50, P90WallMS: p90}
}

// verifies: AIRA-434 — which history serves the estimate: the exact one from
// five runs on, however wide; else a family that is not loose; else nothing,
// with a reason. Mutations: the family preferred over a wide exact history; a
// loose family used; the run floor at 4.
func TestEstimateRunChoosesTheHistory(t *testing.T) {
	tight, wide := wallStats(20, 1000, 1500, 2000), wallStats(5, 1000, 9000, 50000)
	for _, test := range []struct {
		name          string
		exact, family PeakRSSStats
		basis         string
	}{
		{"tight exact", tight, PeakRSSStats{}, RunEstimateExact},
		{"wide exact is kept beside a tight family", wide, tight, RunEstimateExact},
		{"four exact runs", wallStats(4, 1, 1, 1), PeakRSSStats{}, ""},
		{"family at spread 4", PeakRSSStats{}, wallStats(5, 1000, 2000, 4000), RunEstimateFamily},
		{"family just over spread 4", PeakRSSStats{}, wallStats(20, 1000, 2000, 4001), ""},
		{"four family runs", PeakRSSStats{}, wallStats(4, 1000, 1000, 1000), ""},
		{"nothing", PeakRSSStats{}, PeakRSSStats{}, ""},
	} {
		estimate, unknown := EstimateRun(test.exact, test.family)
		if test.basis == "" {
			if estimate != nil || unknown != RunEstimateTooFewRuns {
				t.Errorf("%s: %+v %q, want no estimate and %s", test.name, estimate, unknown, RunEstimateTooFewRuns)
			}
			continue
		}
		if estimate == nil || estimate.Basis != test.basis || unknown != "" {
			t.Errorf("%s: %+v %q, want basis %s", test.name, estimate, unknown, test.basis)
		}
	}
	if got, _ := EstimateRun(wide, tight); *got != (RunEstimate{Basis: RunEstimateExact, Runs: 5, P10MS: 1000, P50MS: 9000, P90MS: 50000}) {
		t.Errorf("figures %+v", *got)
	}
	for _, test := range []struct {
		p90          int64
		tight, loose bool
	}{{2000, true, false}, {2001, false, false}, {4000, false, false}, {4001, false, true}} {
		estimate := RunEstimate{P10MS: 1000, P90MS: test.p90}
		if estimate.Tight() != test.tight || estimate.Loose() != test.loose {
			t.Errorf("p90 %d over 1000: tight=%v loose=%v", test.p90, estimate.Tight(), estimate.Loose())
		}
	}
}

// verifies: AIRA-434 — a queued row carries its estimate and no start time.
func TestQueuedRowCarriesItsRunEstimate(t *testing.T) {
	estimate := &RunEstimate{Basis: RunEstimateExact, Runs: 7, P10MS: 1, P50MS: 2, P90MS: 3}
	entry := ConfineQueuedEntry{ScopeID: "CONFINE-job-77-rs@s", Run: ConfineRunInfo{Estimate: estimate}}
	record, _, ok := queuedConfineRecord(entry, time.Unix(1, 0))
	if !ok || record.RunEstimate != estimate || record.RunEstimateUnknown != "" || record.RunStartedMS != nil {
		t.Fatalf("ok=%v row %+v", ok, record)
	}
}
