package runner

import "time"

// RunEstimate is how long past runs of a job's command took, from grant to
// exit (AIRA-434). The daemon takes it from the history it has already read to
// size the job's memory and only publishes it: no admission decision uses it.
type RunEstimate struct {
	// Basis is RunEstimateExact or RunEstimateFamily.
	Basis string `json:"basis"`
	Runs  int    `json:"runs"`
	P10MS int64  `json:"p10_ms"`
	P50MS int64  `json:"p50_ms"`
	P90MS int64  `json:"p90_ms"`
}

const (
	RunEstimateExact  = "exact"  // the same command line in the same repository
	RunEstimateFamily = "family" // the same kind of command in the same repository

	// Why there is no estimate (ConfineRecord.RunEstimateUnknown).
	RunEstimateNoKey      = "no-key"
	RunEstimateNoRepo     = "no-repository" // outside one, or git did not answer
	RunEstimateTooFewRuns = "too-few-runs"
	RunEstimateNotRead    = "not-read"
	RunEstimateRedeclared = "redeclared"

	runEstimateMinRuns     = 5
	runEstimateOwnRuns     = 3
	runEstimateTightSpread = 2
	runEstimateLooseSpread = 4
)

// Tight reports a 90th percentile at most twice the 10th: past runs agree well
// enough for one figure. Loose reports one more than four times the 10th.
func (e RunEstimate) Tight() bool { return e.P90MS <= runEstimateTightSpread*e.P10MS }
func (e RunEstimate) Loose() bool { return e.P90MS > runEstimateLooseSpread*e.P10MS }

// EstimateRun picks the run-time figure from the two histories admission read:
// the exact command's, however wide, else the command family's when that one is
// not loose. A command with three or four runs of its own has shown that it is not
// new, so its family does not speak for it. It returns nil and the reason when
// there is no figure.
func EstimateRun(exact, family PeakRSSStats) (*RunEstimate, string) {
	if exact.TimedRuns >= runEstimateMinRuns {
		return runEstimateFrom(RunEstimateExact, exact), ""
	}
	if exact.TimedRuns < runEstimateOwnRuns && family.TimedRuns >= runEstimateMinRuns {
		if estimate := runEstimateFrom(RunEstimateFamily, family); !estimate.Loose() {
			return estimate, ""
		}
	}
	return nil, RunEstimateTooFewRuns
}

func runEstimateFrom(basis string, stats PeakRSSStats) *RunEstimate {
	return &RunEstimate{Basis: basis, Runs: stats.TimedRuns, P10MS: stats.P10RunMS, P50MS: stats.P50RunMS, P90MS: stats.P90RunMS}
}

// ConfineRunInfo is what the daemon knows about one job's run time.
type ConfineRunInfo struct {
	Estimate *RunEstimate
	Unknown  string
	// Started is the grant time; zero while queued and for a lease re-declared
	// after a daemon restart, whose real start the daemon did not see.
	Started time.Time
}

func (info ConfineRunInfo) stamp(record *ConfineRecord) {
	record.RunEstimate, record.RunEstimateUnknown, record.RunStartedMS = info.Estimate, info.Unknown, nil
	if !info.Started.IsZero() {
		started := info.Started.UnixMilli()
		record.RunStartedMS = &started
	}
}

// ApplyConfineScopeRuns stamps each scope's run-time figures from the daemon's
// locked admission snapshot, matched by scope id.
func ApplyConfineScopeRuns(scopes []ConfineRecord, runs map[string]ConfineRunInfo) {
	for index := range scopes {
		if info, ok := runs[scopes[index].ScopeID]; ok {
			info.stamp(&scopes[index])
		}
	}
}
