package main

import (
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"aira/internal/runner"

	"github.com/gdamore/tcell/v2"
)

const estimateLaunchMS = int64(1_790_000_000_000)

// estimateRecord is a job launched at a fixed time that queued for queuedMS and
// is now ageSeconds old.
func estimateRecord(queuedMS, ageSeconds int64, estimate *runner.RunEstimate) runner.ConfineRecord {
	started := estimateLaunchMS + queuedMS
	record := topTestRecord("CONFINE-job-4242-"+strconv.FormatInt(estimateLaunchMS*1e6, 36)+"@session-a", "job", gib, gib)
	record.AgeSeconds, record.RunStartedMS, record.RunEstimate = &ageSeconds, &started, estimate
	return record
}

func minutes(p10, p50, p90 int64) *runner.RunEstimate {
	return &runner.RunEstimate{Basis: runner.RunEstimateExact, Runs: 14, P10MS: p10 * 60_000, P50MS: p50 * 60_000, P90MS: p90 * 60_000}
}

// verifies: AIRA-434 — every form of the EST cell (spec section 5). Mutations:
// the queue wait left out of a running job's total; a total the job has passed
// shown without `>`; an unknown shown as a number; a loose range undimmed.
func TestTopEstimateCell(t *testing.T) {
	for _, test := range []struct {
		name        string
		record      runner.ConfineRecord
		queued      bool
		want, style string
	}{
		{"running, tight: queue wait plus median", estimateRecord(9*60_000, 60, minutes(6, 8, 11)), false, "~17m", ""},
		{"queued, tight", estimateRecord(0, 60, minutes(6, 8, 11)), true, "+~8m", ""},
		{"running, wider", estimateRecord(9*60_000, 60, minutes(5, 8, 16)), false, "14-25m", ""},
		{"queued, wider", estimateRecord(0, 60, minutes(5, 8, 16)), true, "+5-16m", ""},
		{"running, loose", estimateRecord(0, 60, minutes(3, 8, 16)), false, "3-16m", cellDim},
		{"queued, loose", estimateRecord(0, 60, minutes(3, 8, 16)), true, "+3-16m", cellDim},
		{"tight, past its median", estimateRecord(9*60_000, 17*60+30, minutes(6, 8, 11)), false, "18-20m", ""},
		{"tight, about to pass its range", estimateRecord(9*60_000, 19*60+30, minutes(6, 8, 11)), false, "~20m", ""},
		{"past its range", estimateRecord(9*60_000, 25*60+1, minutes(5, 8, 16)), false, ">25m", cellWarn},
		{"past a loose range", estimateRecord(0, 17*60, minutes(3, 8, 16)), false, ">16m", cellWarn},
		{"units differ", estimateRecord(0, 5, &runner.RunEstimate{P10MS: 45_000, P50MS: 100_000, P90MS: 720_000}), false, "45s-12m", cellDim},
		{"nothing known", estimateRecord(0, 60, nil), false, "?", ""},
		{"nothing known, queued", estimateRecord(0, 60, nil), true, "?", ""},
	} {
		if got := topEstimate(test.record, test.queued); got.text != test.want || got.style != test.style {
			t.Errorf("%s: %q %q, want %q %q", test.name, got.text, got.style, test.want, test.style)
		}
	}
	for _, blank := range []func(*runner.ConfineRecord){
		func(r *runner.ConfineRecord) { r.RunStartedMS = nil },
		func(r *runner.ConfineRecord) { r.AgeSeconds = nil },
		func(r *runner.ConfineRecord) { r.ScopeID = "not-a-scope" },
	} {
		record := estimateRecord(0, 60, minutes(6, 8, 11))
		blank(&record)
		if got := topEstimate(record, false); got.text != "?" || !got.missing {
			t.Errorf("a running job with no launch, start or age shows %q, want ?", got.text)
		}
	}
}

// spanSeconds reads one side of an EST cell back.
func spanSeconds(t *testing.T, text string, unit byte) int64 {
	t.Helper()
	if last := text[len(text)-1]; last > '9' {
		text, unit = text[:len(text)-1], last
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		t.Fatalf("cell side %q: %v", text, err)
	}
	return value * map[byte]int64{'s': 1, 'm': 60, 'h': 3600, 'd': 86400}[unit]
}

// verifies: AIRA-434 — whatever the history, a running job's cell never states a
// total below its AGE, except as `>` a figure it has passed, and never an empty
// or inverted range. Mutation: the lower end not raised to AGE; AGE rounded down.
func TestTopEstimateNeverStatesAnExceededTotal(t *testing.T) {
	random := rand.New(rand.NewPCG(4, 34))
	for range 20_000 {
		p10 := random.Int64N(1 << random.IntN(28))
		p50 := p10 + random.Int64N(1<<random.IntN(28))
		p90 := p50 + random.Int64N(1<<random.IntN(28))
		queuedMS, age := random.Int64N(1<<random.IntN(24)), random.Int64N(1<<random.IntN(19))
		cell := topEstimate(estimateRecord(queuedMS, age, &runner.RunEstimate{P10MS: p10, P50MS: p50, P90MS: p90}), false).text
		unit := cell[len(cell)-1]
		if passed, ok := strings.CutPrefix(cell, ">"); ok {
			if shown := spanSeconds(t, passed, unit); shown >= age+1 {
				t.Fatalf("%q at age %ds claims more than the job has run", cell, age)
			}
			continue
		}
		low, high, ranged := strings.Cut(strings.TrimPrefix(cell, "~"), "-")
		lowest := spanSeconds(t, low, unit)
		if lowest < age {
			t.Fatalf("%q at age %ds (queued %dms, runs %d/%d/%d): a total already exceeded", cell, age, queuedMS, p10, p50, p90)
		}
		if ranged && spanSeconds(t, high, unit) <= lowest {
			t.Fatalf("%q is not a range", cell)
		}
	}
}

// verifies: AIRA-434 — the inspector states what the figure rests on, or why
// there is none, and EST sits right of AGE in both row kinds and is dimmed or
// yellow on screen.
func TestTopEstimateOnScreenAndInTheInspector(t *testing.T) {
	loose := estimateRecord(0, 60, minutes(3, 8, 16))
	outrun := estimateRecord(9*60_000, 40*60, minutes(5, 8, 16))
	outrun.ScopeID, outrun.Name = strings.Replace(outrun.ScopeID, "job", "late", 1), "late"
	waiting := topQueuedTestRecord("CONFINE-wait-9-aa@s", "wait", gib)
	waiting.RunEstimateUnknown = runner.RunEstimateTooFewRuns
	listing := topTestListing(topTestFrame(), loose, outrun)
	listing.Queued = []runner.ConfineRecord{waiting}
	dispatcher := &swapListingDispatcher{}
	dispatcher.set(t, listing)
	runtime, screen, keys := startSwapTop(t, dispatcher, 160, 45, "3-16m")
	text := simulationTextOnUI(t, runtime, screen)
	if !strings.Contains(text, "AGE   EST") || !strings.Contains(text, ">25m") {
		t.Fatalf("EST is not right of AGE, or a figure is missing:\n%s", text)
	}
	if _, attrs := cellAttrsAt(t, runtime, screen, "3-16m"); attrs&tcell.AttrDim == 0 {
		t.Fatalf("a loose estimate is not dimmed (attrs %v)", attrs)
	}
	if colour := onUI(t, runtime, func() tcell.Color {
		foreground, _, _ := runtime.tables[viewTop].GetCell(2, 5).Style.Decompose()
		return foreground
	}); colour != tcell.ColorYellow {
		t.Fatalf("a job past its range is drawn %v, want yellow", colour)
	}
	keys.press(t, runeKey('i'), specialKey(tcell.KeyDown))
	waitForSimulationText(t, runtime, screen, "typical run 8m (5m to 16m) from 14 recorded runs of this exact command")
	if text := onUI(t, runtime, func() string { return runtime.topDetailPane.GetText(true) }); !strings.Contains(text, "over 1 GiB); queued 9m before starting. Says nothing") {
		t.Fatalf("inspector:\n%s", text)
	}
	keys.press(t, specialKey(tcell.KeyDown))
	waitForSimulationText(t, runtime, screen, "typical run: unknown (fewer than 5 usable past runs")
}
