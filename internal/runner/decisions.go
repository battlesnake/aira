package runner

import "time"

// decideCPUBudgetExceeded is the whole CPU-budget comparison (AIRA-136),
// isolated so it cannot silently become an absolute-counter test or an
// off-by-one. consumed is measured from the run's own baseline, so this is never
// the scope's absolute counter. An unestablished sample never reaches it — the
// sampler skips — and a non-positive budget means no budget was requested.
func decideCPUBudgetExceeded(consumed, budget time.Duration) bool {
	return budget > 0 && consumed >= budget
}

// decideFinalCPUConsumed is the run's final consumed CPU-time, from the
// authoritative teardown total and the pre-start baseline (AIRA-136).
//
// When the pre-start baseline read FAILED there is no established baseline to
// subtract, and the sampler's own adopted baseline is deliberately private to
// its goroutine (it is a lower bound taken after the child was already running,
// and publishing it back would be shared mutable state carrying no evidence).
// The absolute counter is used instead. That is an UPPER BOUND on what this run
// consumed, so it errs only toward reporting U_RUN_CPU_BUDGET_UNENFORCED — the
// honest "AIRA cannot assert your bound held" direction — and never toward a
// kill, because this value is not an input to any kill decision.
func decideFinalCPUConsumed(total, baseline time.Duration, baselineEstablished bool) time.Duration {
	if !baselineEstablished {
		return total
	}
	return total - baseline
}

// decideCPUBudgetUnenforced reports whether a REQUESTED CPU-time budget cannot
// be asserted to have been applied (AIRA-136). Two states reach it:
//
//   - nothing was ever established: no cpu.stat read succeeded during the run
//     AND the teardown read did not succeed either, so AIRA has no idea how much
//     CPU the job used;
//   - the final total DID reach the budget and no CPU-budget kill was executed:
//     sampling was degraded for long enough to miss the crossing, or another
//     bound ended the run first.
//
// A run whose final established total is under the budget is fully evaluated
// even if the sampler was blind for part of it — the teardown read is a
// two-sided proof that the bound held, and AIRA already collects it.
//
// killedByCPUBudget, NOT "the CPU deadline fired", is the suppressing input, and
// that distinction is the whole honesty of the rule.
func decideCPUBudgetUnenforced(budget time.Duration, killedByCPUBudget bool, finalConsumed time.Duration, finalEstablished bool) bool {
	if budget <= 0 || killedByCPUBudget {
		return false
	}
	if !finalEstablished {
		return true
	}
	return finalConsumed >= budget
}

// decideConfineDeadlineNotExecuted is AIRA-126's IDEA in a supervisor with no
// ledger (AIRA-138).
func decideConfineDeadlineNotExecuted(killErr error, attempt confineKillResult, leader processLiveness) bool {
	return killErr == nil && attempt.Empty && !attempt.Started && leader == processDead
}

// decideConfineDeadlineState is the TOTAL function from arbitration evidence to
// the one state ONE bound's trailer field renders (AIRA-138).
func decideConfineDeadlineState(
	requested, firedThisBound bool,
	attempt confineKillResult, killErr error,
	notExecuted, cpuUnenforced bool,
) ConfineDeadlineState {
	switch {
	case !requested:
		return ""
	case firedThisBound && notExecuted:
		return ConfineDeadlineFiredNotExecuted
	case firedThisBound && attempt.Started && attempt.Completed && killErr == nil:
		return ConfineDeadlineFiredKillCompleted
	case firedThisBound && attempt.Started:
		return ConfineDeadlineFiredKillUnconfirmed
	case firedThisBound:
		return ConfineDeadlineFiredUnevaluated
	case cpuUnenforced:
		return ConfineDeadlineUnenforced
	default:
		return ConfineDeadlineNotReached
	}
}
