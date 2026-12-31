package main

import (
	"fmt"
	"strconv"

	"aira/internal/runner"
)

// topEstimate is a job's EST cell (AIRA-434). A running job's figure is the
// estimated TOTAL, on AGE's clock: the time it queued plus what past runs took.
// A queued job's is marked `+`: run time once it starts, its wait being unknown.
// No figure is shown that the job has already exceeded. It is dimmed when past runs
// vary more than fourfold and marked when the job has outlasted nine in ten.
func topEstimate(record runner.ConfineRecord, queued bool) topCell {
	unknown := topCell{text: "?", missing: true}
	estimate := record.RunEstimate
	if estimate == nil {
		return unknown
	}
	prefix, before, age := "+", int64(0), int64(0)
	if !queued {
		wait, ok := topQueueWaitMS(record)
		if !ok || record.AgeSeconds == nil || *record.AgeSeconds < 0 {
			return unknown
		}
		prefix, before, age = "", wait, *record.AgeSeconds*1000
	}
	low, mid, high := before+estimate.P10MS, before+estimate.P50MS, before+estimate.P90MS
	if age > high {
		return topCell{text: ">" + topSpan(high, false), style: cellWarn, number: age}
	}
	style := cellPlain
	if estimate.Loose() {
		style = cellDim
	}
	if estimate.Tight() && age <= mid {
		return topCell{text: prefix + "~" + topSpan(mid, true), style: style, number: mid}
	}
	from, to := topSpan(max(low, age), true), topSpan(high, true)
	if from == to {
		return topCell{text: prefix + "~" + to, style: style, number: high}
	}
	if unit := len(from) - 1; from[unit] == to[len(to)-1] {
		from = from[:unit]
	}
	return topCell{text: prefix + from + "-" + to, style: style, number: high}
}

// topQueueWaitMS is how long a running job queued: its admission time minus the
// launch time in its scope id.
func topQueueWaitMS(record runner.ConfineRecord) (int64, bool) {
	_, _, launched, _, ok := runner.ParseConfineScopeID(record.ScopeID)
	if !ok || record.RunStartedMS == nil {
		return 0, false
	}
	return max(*record.RunStartedMS-launched/1e6, 0), true
}

// topSpan writes a duration as one number and one unit, rounded up (or down):
// at most five characters for anything under 1000 days.
func topSpan(ms int64, up bool) string {
	divide := func(unit int64) int64 {
		if up {
			return (ms + unit - 1) / unit
		}
		return ms / unit
	}
	const second, minute, hour = 1000, 60 * 1000, 3600 * 1000
	switch {
	case ms < 100*second:
		return strconv.FormatInt(divide(second), 10) + "s"
	case ms < 100*minute:
		return strconv.FormatInt(divide(minute), 10) + "m"
	case ms < 100*hour:
		return strconv.FormatInt(divide(hour), 10) + "h"
	}
	return strconv.FormatInt(divide(24*hour), 10) + "d"
}

var topEstimateUnknownText = map[string]string{
	runner.RunEstimateNoKey:      "the command has no history key",
	runner.RunEstimateNoRepo:     "no repository is known for this job, so past runs cannot be told apart by project",
	runner.RunEstimateTooFewRuns: "fewer than 5 usable past runs of this command in this repository",
	runner.RunEstimateNotRead:    "admission did not read this command's history",
	runner.RunEstimateRedeclared: "the daemon restarted after this job started",
}

// topEstimateText is the inspector's line: the figures and what they rest on.
func topEstimateText(record runner.ConfineRecord, queued bool) string {
	estimate := record.RunEstimate
	if estimate == nil {
		reason := topEstimateUnknownText[record.RunEstimateUnknown]
		if reason == "" {
			reason = "the daemon sent none"
		}
		return "typical run: unknown (" + reason + ")"
	}
	span := func(ms int64) string { return formatConfineAgeShort((ms + 999) / 1000) }
	of := "this exact command"
	if estimate.Basis == runner.RunEstimateFamily {
		of = "this kind of command"
	}
	wait := "wait not included"
	if !queued {
		wait = "queue wait unknown"
		if ms, ok := topQueueWaitMS(record); ok {
			wait = "queued " + span(ms) + " before starting"
		}
	}
	return fmt.Sprintf("typical run %s (%s to %s) from %d recorded runs of %s in this repository (successes, and failures that used over 1 GiB); %s. Says nothing about a run that fails early or is killed.",
		span(estimate.P50MS), span(estimate.P10MS), span(estimate.P90MS), estimate.Runs, of, wait)
}
