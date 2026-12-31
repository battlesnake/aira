package main

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"aira/internal/runner"
	"aira/internal/testdeadline"
)

// syntheticTrends is a day of made-up history; bytes in GiB.
func syntheticTrends(window string) runner.ConfineTrendsResult {
	series := func(name, unit string, scale float64, from int, value func(x float64) float64) runner.ConfineTrend {
		trend := runner.ConfineTrend{Name: name, Unit: unit, Points: make([]*float64, 48)}
		var sum, highest float64
		for i := from; i < 48; i++ {
			v := value(float64(i)/48) * scale
			trend.Points[i] = &v
			sum, highest = sum+v, max(highest, v)
		}
		if from < 48 {
			mean := sum / float64(48-from)
			trend.Mean, trend.Max = &mean, &highest
		}
		return trend
	}
	wave := func(low, high float64) func(float64) float64 {
		return func(x float64) float64 { return low + (high-low)*(1-math.Cos(2*math.Pi*x))/2 }
	}
	const gib = 1 << 30
	now := time.Now()
	return runner.ConfineTrendsResult{Verdict: "pass", Window: window, SinceMS: now.Add(-24 * time.Hour).UnixMilli(), UntilMS: now.UnixMilli(), Samples: 1200,
		FirstSampleMS: now.Add(-20 * time.Hour).UnixMilli(), BucketMS: 1_800_000,
		Series: []runner.ConfineTrend{
			series("RAM reserved", runner.ConfineTrendBytes, gib, 8, wave(6, 38)),
			series("RAM used", runner.ConfineTrendBytes, gib, 8, wave(2, 21)),
			series("CPU pressure", runner.ConfineTrendPercent, 1, 48, nil),
			series("jobs queued", runner.ConfineTrendCount, 1, 8, func(x float64) float64 { return max(0, 60*(x-0.5)) }),
		},
		Runs: runner.ConfineTrendRuns{Ended: 412, NeverRan: 7, AtOnce: 200, Waited: 204, Unrecorded: 1, Waits: runner.ConfineWaits{Jobs: 405, P50MS: 1200, P90MS: 312_000, MaxMS: 5_400_000},
			Reasons: []runner.ConfineWaits{{Name: "cpu", Jobs: 180, P50MS: 42_000, P90MS: 400_000, MaxMS: 5_400_000}, {Name: "ram", Jobs: 24, P50MS: 9000, P90MS: 61_000, MaxMS: 70_000}},
			Ends:    map[string]int{"normal": 371, "failed": 29, "out of memory": 1, "signalled": 4}},
		Grants: runner.ConfineTrendGrants{Jobs: 90, Unrecorded: 322, High: 3, Pushed: 2, Lane: 41, Tiers: []runner.ConfineWaits{{Name: "high", Jobs: 12, P50MS: 800, P90MS: 4000, MaxMS: 9000}, {Name: "medium", Jobs: 78, P50MS: 1500, P90MS: 330_000, MaxMS: 5_400_000}}},
	}
}

// verifies: AIRA-442 — a gap is a gap, a recorded 0 is not one, a small value is
// not drawn as 0, and the scale starts at 0.
func TestSparkline(t *testing.T) {
	values := []float64{0, 0.001, 4, 8}
	line := sparkline(runner.ConfineTrend{Points: []*float64{&values[0], nil, &values[1], &values[2], &values[3], nil}})
	if line != "_ ▁▄█ " {
		t.Fatalf("%q", line)
	}
}

// verifies: AIRA-442 — missing data in words: an empty window is "no data"; samples
// and grants from before the columns were stored are "not recorded"; neither shows
// a 0. Jobs kept for less than the window say since when, and only then. Mutations:
// a nil mean printed as 0; the line without its condition.
func TestTrendsLinesSayWhatIsMissing(t *testing.T) {
	text := func(result runner.ConfineTrendsResult) string {
		var lines []string
		for _, line := range trendsLines(result) {
			lines = append(lines, strings.Join(line, " | "))
		}
		return strings.Join(lines, "\n")
	}
	empty := runner.ConfineTrendsResult{Window: "1h", Series: []runner.ConfineTrend{{Name: "VRAM free"}}}
	got := text(empty)
	for _, want := range []string{"VRAM free |  |  | no data", "jobs |  |  | no data", "lane |  |  | no data", "jobs that ran |  |  | no data"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if strings.ContainsAny(strings.ReplaceAll(got, "1H", ""), "0123456789") {
		t.Errorf("a figure with no data behind it:\n%s", got)
	}
	empty.Samples, empty.Grants.Unrecorded = 5, 9
	if got := text(empty); !strings.Contains(got, "VRAM free |  |  | not recorded") || !strings.Contains(got, "tier, priority, lane |  |  | not recorded") {
		t.Errorf("rows from before the columns:\n%s", got)
	}
	since := time.Date(2026, 12, 25, 8, 30, 0, 0, time.Local).UnixMilli()
	for first, want := range map[int64]bool{0: false, since - 1: false, since: false, since + 60_000: true} {
		got := text(runner.ConfineTrendsResult{SinceMS: since, FirstRunMS: first, Runs: runner.ConfineTrendRuns{Ended: 2, AtOnce: 2}})
		if strings.Contains(got, "jobs recorded since 2026-12-25 08:31") != want || strings.Contains(got, "jobs recorded since") != want {
			t.Errorf("first job %d ms after the start of the window:\n%s", first-since, got)
		}
		if !strings.Contains(got, "2 ended: 2 started at once, 0 after a wait, 0 never ran") {
			t.Errorf("every outcome is recorded:\n%s", got)
		}
	}
}

// verifies: AIRA-442 — on a real `aira top`: nothing is read before the view is
// opened, `4` shows the day, `w` reads the week and shows no day figure under it
// while the reply is out, a tick of the list reads nothing, `r` reads again, and an
// unevaluated reply says why beside the last figures. Mutations: a read at each
// tick; one reply kept for all windows; the reason dropped.
func TestStatsViewOnScreen(t *testing.T) {
	dispatcher := newTiersDispatcher()
	dispatcher.trends = syntheticTrends
	runtime, screen, keys := startSwapTop(t, dispatcher, 130, 40, "4:Stats")
	waitForSimulationText(t, runtime, screen, "deploy-main")
	asked := func() string {
		dispatcher.mu.Lock()
		defer dispatcher.mu.Unlock()
		return strings.Join(dispatcher.asked, " ")
	}
	if got := asked(); got != "" {
		t.Fatalf("read before the view was opened: %q", got)
	}
	keys.press(t, runeKey('4'))
	waitForSimulationText(t, runtime, screen, "waited for CPU slots")
	text := simulationTextOnUI(t, runtime, screen)
	t.Logf("the Stats view:\n%s", text)
	for _, want := range []string{"last 24 hours", "recorded since ", "38.0G", "█", "412 ended: 200 started at once, 204 after a wait, 1 not recorded, 7 never ran", "session tier medium", "41 by the small-job lane", "322 earlier: not recorded", "aira confine --budget"} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q", want)
		}
	}
	if line := text[strings.Index(text, "CPU pressure"):]; !strings.Contains(line[:strings.Index(line, "\n")], "not recorded") {
		t.Error("an unrecorded figure is not said to be")
	}
	keys.press(t, runeKey('w'))
	waitForSimulationText(t, runtime, screen, "LAST 7D")
	if got := asked(); got != "24h 7d" {
		t.Fatalf("asked %q", got)
	}
	ticks := onUI(t, runtime, func() int { return runtime.state.Panels[viewTop].Generation })
	eventuallyOnUI(t, runtime, testdeadline.Wait(10*time.Second), func() bool { return runtime.state.Panels[viewTop].Generation > ticks+1 }, "the list was not read again")
	if got := asked(); got != "24h 7d" {
		t.Fatalf("after two ticks: asked %q", got)
	}
	dispatcher.set(func(d *tiersDispatcher) {
		d.trends = func(window string) runner.ConfineTrendsResult {
			return runner.ConfineTrendsResult{Verdict: "unevaluated", Reason: "context deadline exceeded", Window: window}
		}
	})
	keys.press(t, runeKey('r'))
	waitForSimulationText(t, runtime, screen, "history not read (unevaluated): context deadline exceeded")
	if text := simulationTextOnUI(t, runtime, screen); !strings.Contains(text, "waited for CPU slots") {
		t.Errorf("the last figures are gone:\n%s", text)
	}
	ticks = onUI(t, runtime, func() int { return runtime.state.Panels[viewTop].Generation })
	eventuallyOnUI(t, runtime, testdeadline.Wait(10*time.Second), func() bool { return runtime.state.Panels[viewTop].Generation > ticks+1 }, "`r` stopped the list's own reads")
	keys.press(t, runeKey('h'))
	waitForSimulationText(t, runtime, screen, "last hour")
	keys.barrier(t)
	if text := simulationTextOnUI(t, runtime, screen); strings.Contains(text, "waited for CPU slots") {
		t.Errorf("figures of another window:\n%s", text)
	}
}

// verifies: AIRA-442 — the next read of the window comes after its cache period,
// only while the view is on screen, and not twice; paused, it reads nothing and
// asks again later. Mutation: a timer for each reply of a window left behind.
func TestStatsReadSchedule(t *testing.T) {
	state := newTUIStateForViews(8, topOnlyViews, nil)
	state.Projectless, state.ConfineOwner, state.Active = true, "operator", viewStats
	count := func(commands []tuiCmd, kind tuiCmdKind, view tuiView) int {
		n := 0
		for _, command := range commands {
			if command.Kind == kind && command.View == view {
				n++
			}
		}
		return n
	}
	day := tuiView(trendsViewPrefix + "24h")
	state, commands := requestTrends(state)
	if count(commands, cmdFetch, day) != 1 {
		t.Fatalf("commands %+v", commands)
	}
	if _, again := requestTrends(state); len(again) != 0 {
		t.Fatalf("asked twice: %+v", again)
	}
	reply := syntheticTrends("24h")
	answer := func() []tuiCmd {
		var commands []tuiCmd
		state, commands = onTUIFetchResult(state, fetchResult{View: day, Generation: state.Panels[day].Generation, Trends: &reply})
		return commands
	}
	commands = answer()
	if index := slices.IndexFunc(commands, func(c tuiCmd) bool { return c.Kind == cmdScheduleRefresh }); index < 0 || commands[index].Backoff != time.Minute {
		t.Fatalf("commands %+v", commands)
	}
	state.Top.Paused = true
	state, commands = onTUIRefreshDue(state, day)
	if count(commands, cmdFetch, day) != 0 || count(commands, cmdScheduleRefresh, day) != 1 {
		t.Fatalf("paused: %+v", commands)
	}
	state.Top.Paused = false
	state, commands = onTUIRefreshDue(state, day)
	if count(commands, cmdFetch, day) != 1 {
		t.Fatalf("due: %+v", commands)
	}
	state.Active = viewTop
	if commands := answer(); count(commands, cmdScheduleRefresh, day) != 0 {
		t.Fatalf("off screen: %+v", commands)
	}
}
