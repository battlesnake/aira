package main

import (
	"cmp"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"aira/internal/core"
	"aira/internal/runner"

	"github.com/rivo/tview"
)

// The Stats view of `aira top` (AIRA-442): the recorded utilisation, queue depth,
// waits and ends over an hour, a day or a week. Each number is a recorded value or
// a plain aggregate of recorded values.

// trendsViewPrefix names one window's read as a panel of its own, so the reply for
// one window can never be drawn as another's.
const trendsViewPrefix = "trends:"

type statsState struct {
	Window string // "" is 24h
	// Replies is the last reply of each window, Errors why the last read of one
	// failed.
	Replies map[string]*runner.ConfineTrendsResult
	Errors  map[string]string
}

func (s statsState) window() runner.ConfineTrendsWindow {
	window, _ := runner.ParseConfineTrendsWindow(s.Window)
	return window
}

func statsKeys() []topKey {
	show := func(name string) func(tuiState, []core.DispatchDescriptor) (tuiState, []tuiCmd) {
		return func(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
			state = cloneTUIState(state)
			state.Stats.Window = name
			return requestTrends(rebuildStats(state))
		}
	}
	return []topKey{
		{Key: 'h', Hint: "h hour", Do: show("1h")},
		{Key: 'd', Hint: "d day", Do: show("24h")},
		{Key: 'w', Hint: "w week", Do: show("7d")},
	}
}

func trendsView(window runner.ConfineTrendsWindow) tuiView {
	return tuiView(trendsViewPrefix + window.Name)
}

// requestTrends reads the window on screen, unless that is on its way.
func requestTrends(state tuiState) (tuiState, []tuiCmd) {
	view := trendsView(state.Stats.window())
	if state.Panels[view].InFlight {
		return state, nil
	}
	return requestPanelRefresh(state, view)
}

func onTrends(state tuiState, panel panelState, window string, result fetchResult) (tuiState, []tuiCmd) {
	panel.Status = panelReady
	state.Panels[result.View] = panel
	replies, failures := cloneMapNonNil(state.Stats.Replies), cloneMapNonNil(state.Stats.Errors)
	delete(failures, window)
	switch {
	case result.Code != "" || result.Trends == nil:
		failures[window] = fetchErrorCode(result.Code)
	case result.Trends.Verdict == "unevaluated":
		failures[window] = result.Trends.Reason
	default:
		replies[window] = result.Trends
	}
	state.Stats.Replies, state.Stats.Errors = replies, failures
	return scheduleTrends(rebuildStats(state), result.View)
}

// scheduleTrends asks for the next read when the daemon would have a new one.
func scheduleTrends(state tuiState, view tuiView) (tuiState, []tuiCmd) {
	window := state.Stats.window()
	if state.Active != viewStats || view != trendsView(window) || state.PendingRefresh[view] {
		return state, nil
	}
	state.PendingRefresh[view] = true
	return state, []tuiCmd{{Kind: cmdScheduleRefresh, View: view, Backoff: window.Cache}}
}

func onTrendsDue(state tuiState, view tuiView) (tuiState, []tuiCmd) {
	if state.Active != viewStats || view != trendsView(state.Stats.window()) || state.Top.Paused {
		return scheduleTrends(state, view)
	}
	return requestTrends(state)
}

func rebuildStats(state tuiState) tuiState {
	name := state.Stats.window().Name
	panel := state.Panels[viewStats]
	panel.Model = panelModel{}
	if reply := state.Stats.Replies[name]; reply != nil {
		lines := trendsLines(*reply)
		panel.Model.Headers = lines[0]
		for _, line := range lines[1:] {
			for index, text := range line {
				line[index] = tview.Escape(text)
			}
			panel.Model.Rows = append(panel.Model.Rows, tableRow{Cells: line})
		}
	} else {
		panel.Model.Headers = []string{"reading the history…"}
	}
	panel.Model.Footer = "over-reservation: `aira confine --budget`; costly commands: `aira confine --stats --by slowest` or `--by wasted`"
	if reason := state.Stats.Errors[name]; reason != "" {
		panel.Model.Footer = "history not read (unevaluated): " + topPrintable(reason) + " | " + panel.Model.Footer
		if state.Stats.Replies[name] == nil {
			panel.Model.Headers = []string{"unevaluated"}
		}
	}
	state.Panels[viewStats] = panel
	return state
}

func statsTitle(stats statsState) string {
	return " Statistics · last " + map[string]string{"1h": "hour (h)", "24h": "24 hours (d)", "7d": "7 days (w)"}[stats.window().Name] + " "
}

// trendsLines is the reply as a table: its header, then a line for each figure.
func trendsLines(result runner.ConfineTrendsResult) [][]string {
	lines := [][]string{{"FIGURE", "MEAN", "MAX", "LAST " + strings.ToUpper(result.Window)}}
	say := func(name, text string) { lines = append(lines, []string{name, "", "", text}) }
	section := func(name, text string) { say("", ""); say(strings.ToUpper(name), text) }
	since := func(what string, firstMS int64) string {
		if firstMS <= result.SinceMS {
			return ""
		}
		return what + "recorded since " + time.UnixMilli(firstMS).Format("2006-01-02 15:04")
	}
	section("utilisation and queue", since("", result.FirstSampleMS))
	for _, series := range result.Series {
		switch {
		case series.Mean != nil && series.Max != nil:
			lines = append(lines, []string{series.Name, trendValue(series.Unit, *series.Mean), trendValue(series.Unit, *series.Max), sparkline(series)})
		case result.Samples == 0:
			say(series.Name, "no data")
		default:
			say(series.Name, "not recorded")
		}
	}

	runs := result.Runs
	section("admission", since("jobs ", result.FirstRunMS))
	if runs.Ended == 0 {
		say("jobs", "no data")
	} else {
		unrecorded := ""
		if runs.Unrecorded > 0 {
			unrecorded = fmt.Sprintf(", %d not recorded", runs.Unrecorded)
		}
		say("jobs", fmt.Sprintf("%d ended: %d started at once, %d after a wait%s, %d never ran", runs.Ended, runs.AtOnce, runs.Waited, unrecorded, runs.NeverRan))
		if runs.Waits.Jobs > 0 {
			say("wait, all that ran", waitText(runs.Waits))
		}
		for _, reason := range runs.Reasons {
			say("  waited for "+cmp.Or(waitReasons[reason.Name], reason.Name), countedWaitText(reason))
		}
	}
	const grantsName = "tier, priority, lane"
	grants := result.Grants
	switch {
	case grants.Jobs > 0:
		for _, tier := range grants.Tiers {
			say("  session tier "+tier.Name, countedWaitText(tier))
		}
		say("grants", fmt.Sprintf("%d: %d with --priority high, %d pushed to the front, %d by the small-job lane", grants.Jobs, grants.High, grants.Pushed, grants.Lane))
		if grants.Unrecorded > 0 {
			say("", fmt.Sprintf("%d earlier: not recorded", grants.Unrecorded))
		}
	case grants.Unrecorded > 0:
		say(grantsName, "not recorded")
	default:
		say(grantsName, "no data")
	}

	section("ends", "")
	if runs.Ended == runs.NeverRan {
		say("jobs that ran", "no data")
		return lines
	}
	for _, end := range []string{runner.ConfineEndNormal, runner.ConfineEndFailed, runner.ConfineEndOOM, runner.ConfineEndTimeout, runner.ConfineEndSignalled, runner.ConfineEndUnattributed, runner.ConfineEndUnknown} {
		if count := runs.Ends[end]; count > 0 || end != runner.ConfineEndUnknown {
			say(end, strconv.Itoa(count))
		}
	}
	return lines
}

// waitReasons is the recorded wait reasons in words.
var waitReasons = map[string]string{
	"cpu": "CPU slots", "ram": "RAM", "ceiling-cut": "a cut RAM ceiling", "head": "the queue's head", "exclusive": "an exclusive job", "not recorded": "(not recorded)",
}

func waitText(waits runner.ConfineWaits) string {
	return fmt.Sprintf("median %s, 90%% within %s, longest %s", waitSpan(waits.P50MS), waitSpan(waits.P90MS), waitSpan(waits.MaxMS))
}

func countedWaitText(waits runner.ConfineWaits) string {
	return fmt.Sprintf("%d %s: %s", waits.Jobs, confinePlural(waits.Jobs, "job", "jobs"), waitText(waits))
}

func waitSpan(ms int64) string {
	if ms < 10_000 {
		return strconv.FormatFloat(float64(ms)/1000, 'f', 1, 64) + "s"
	}
	return formatConfineAgeShort(ms / 1000)
}

func trendValue(unit string, value float64) string {
	switch unit {
	case runner.ConfineTrendBytes:
		return allocBytes(int64(value))
	case runner.ConfineTrendPercent:
		return strconv.FormatFloat(value, 'f', 0, 64) + "%"
	}
	return strconv.FormatFloat(value, 'f', 1, 64)
}

// sparkline draws a figure from 0 to its largest point. A bucket without a sample
// is a gap; a value above 0 is never drawn as 0.
func sparkline(series runner.ConfineTrend) string {
	levels := []rune("▁▂▃▄▅▆▇█")
	highest := 0.0
	for _, point := range series.Points {
		if point != nil {
			highest = max(highest, *point)
		}
	}
	line := make([]rune, 0, len(series.Points))
	for _, point := range series.Points {
		switch {
		case point == nil:
			line = append(line, ' ')
		case *point <= 0:
			line = append(line, '_')
		default:
			line = append(line, levels[min(int(math.Ceil(*point/highest*float64(len(levels))))-1, len(levels)-1)])
		}
	}
	return string(line)
}
