package main

// AIRA-442: the one sort of the Jobs view.

import (
	"slices"
	"strings"
	"testing"
	"time"

	"aira/internal/runner"
)

func topColumnNamed(t *testing.T, header string) int {
	t.Helper()
	index := slices.IndexFunc(topColumns, func(column topColumn) bool { return column.header == header })
	if index < 0 {
		t.Fatalf("no column %s", header)
	}
	return index
}

// verifies: AIRA-442 — every column of the table sorts, running and queued jobs
// together, both ways; a job with no value there is last both ways, in slot order.
// A column with no expectation here fails. Mutations: missing first when reversed;
// a quantity compared as text (9 after 10); one column's cell without its value.
func TestEveryJobsColumnSortsBothWaysMissingLast(t *testing.T) {
	number := func(v int64) *int64 { return &v }
	text := func(s string) *string { return &s }
	job := func(name string, pid int, age, reserve, rss, usage, vram int64, pane, command string) runner.ConfineRecord {
		record := topTestCPURecord("CONFINE-"+name+"-1-aa@"+ownerDeploy, name, reserve, rss, usage)
		record.Owner, record.SupervisorPID, record.AgeSeconds, record.VRAMBytes = ownerDeploy, &pid, &age, &vram
		record.Pane, record.Command, record.Cwd = &pane, &command, &command
		return record
	}
	build := func(usageA, usageB int64) (records, queued []runner.ConfineRecord) {
		alpha := job("alpha", 1000, 9, 2*gib, 900<<20, usageA, 4*gib, "zeta", "make zz")
		bravo := job("bravo", 999, 500, 10*gib, 10*gib, usageB, 0, "eta", "make aa")
		bravo.RunStartedMS = number(1)
		charlie := topTestRecord("CONFINE-charlie-3-aa", "charlie", 0, 0) // nothing about it is known
		charlie.SupervisorPID, charlie.AgeSeconds, charlie.ReserveBytes, charlie.RSSBytes, charlie.SubtreePopulated, charlie.Owner = nil, nil, nil, nil, nil, ""
		kilo := topQueuedTestRecord("CONFINE-kilo-4-aa@"+ownerDeploy, "kilo", 3*gib)
		mike := topQueuedTestRecord("CONFINE-mike-5-aa@"+ownerDeploy, "mike", gib)
		pidK, pidM := 20, 30
		kilo.SupervisorPID, mike.SupervisorPID = &pidK, &pidM
		kilo.AgeSeconds, mike.AgeSeconds, kilo.VRAMBytes, mike.VRAMBytes = number(70), number(100), number(2*gib), nil
		kilo.Pane, mike.Pane, kilo.Command, mike.Command, kilo.Owner, mike.Owner = text("mid"), text("Mie"), text("go"), text("python"), ownerDeploy, ownerDeploy
		kilo.RunEstimate, mike.RunEstimate = minutes(6, 8, 11), minutes(90, 100, 110)
		return []runner.ConfineRecord{alpha, bravo, charlie}, []runner.ConfineRecord{kilo, mike}
	}
	first, _ := build(0, 0)
	_, tick := topViewModel(topTick{}, topTestListing(topTestCPUFrame(topTestCPUBase, 0, 0, 16), first...))
	running, queued := build(9_000_000, 10_000_000)
	listing := topTestListing(topTestCPUFrame(topTestCPUBase+int64(time.Second), 20_000_000, 19_000_000, 16), running...)
	listing.Queued = queued
	for _, column := range topColumns {
		want, ok := map[string]string{ // smallest first, then "|" and the ones with no value
			"SLOT":        "alpha bravo charlie kilo mike|",
			"NAME":        "alpha bravo charlie kilo mike|",
			"PID":         "kilo mike bravo alpha|charlie",
			"LIVE":        "kilo mike alpha bravo|charlie",
			"AGE":         "alpha kilo mike bravo|charlie",
			"EST":         "kilo mike|alpha bravo charlie",
			"RESERVATION": "mike alpha kilo bravo|charlie",
			"RAM":         "alpha bravo|charlie kilo mike",
			"CPU CORES":   "alpha bravo|charlie kilo mike",
			"VRAM":        "bravo kilo alpha|charlie mike",
			"SESSION":     "bravo kilo mike alpha|charlie",
			"COMMAND":     "kilo bravo alpha mike|charlie",
		}[column.header]
		if !ok {
			t.Errorf("no order written for column %s", column.header)
			continue
		}
		known, missing, _ := strings.Cut(want, "|")
		ascending, last := strings.Fields(known), strings.Fields(missing)
		descending := slices.Clone(ascending)
		slices.Reverse(descending)
		if column.header == "LIVE" { // two pairs of equals: ties keep slot order
			descending = []string{"alpha", "bravo", "kilo", "mike"}
		}
		for _, reversed := range []bool{false, true} {
			by := topSort{Column: topColumnNamed(t, column.header), Reversed: reversed}
			order := ascending
			if by.descending() {
				order = descending
			}
			at := cloneTopTick(tick)
			at.Sort = by
			model, _ := topViewModel(at, listing)
			var got []string
			for _, row := range model.Rows {
				got = append(got, strings.TrimSpace(row.Cells[1]))
			}
			if want := slices.Concat(order, last); !slices.Equal(got, want) {
				t.Errorf("%s%s: %v, want %v", column.header, by.marker(), got, want)
			}
		}
	}
}

// verifies: AIRA-442 — a pool's workers stay under it and are sorted among
// themselves. Mutation: workers in list order.
func TestSortKeepsWorkersUnderTheirPool(t *testing.T) {
	pid := 5001
	suite := topTestRecord("CONFINE-suite-5001-aa@s", "suite", gib, gib/2)
	suite.SupervisorPID = &pid
	big := topTestRecord("CONFINE-big-9-aa@s", "big", 8*gib, 6*gib)
	tick := topTick{ExpandAllWorkers: true, Sort: topSort{}.to(topColumnNamed(t, "RAM"))}
	model, _ := topViewModel(tick, topTestListing(topTestFrame(), suite, big,
		topPoolTestWorker("CONFINE-aitest-w1-5001-bb@s", "w1", pid, gib, gib/8, 0, 0), topPoolTestWorker("CONFINE-aitest-w2-5001-cc@s", "w2", pid, gib, gib/4, 0, 0)))
	var got []string
	for _, row := range model.Rows {
		got = append(got, strings.Trim(row.Cells[1], " ▾└"))
	}
	if want := []string{"big", "suite [2w]", "w2", "w1"}; !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
}

// verifies: AIRA-442 — `<` and `>` on the real runtime: they walk every column,
// reverse at the ends instead of wrapping, the header names the column and the
// direction, and the highlight stays on its job. Mutations: a wrap-around; the
// highlight left on its line.
func TestSortKeysWalkEveryColumn(t *testing.T) {
	runtime, screen, keys := startTiers(t, newTiersDispatcher(), 200, 40)
	keys.press(t, runeKey('1'))
	waitForSimulationText(t, runtime, screen, "SLOT ▲")
	clickOn(t, runtime, screen, keys, "build")
	selected := stateOf(t, runtime).Panels[viewTop].SelectedID
	if !strings.Contains(selected, "build") {
		t.Fatalf("selected %q", selected)
	}
	step := func(key rune, header string) {
		t.Helper()
		keys.press(t, runeKey(key))
		waitForSimulationText(t, runtime, screen, header)
		state := stateOf(t, runtime)
		if got := state.Panels[viewTop].SelectedID; got != selected {
			t.Fatalf("%c to %s moved the highlight to %q", key, header, got)
		}
		row := onUI(t, runtime, func() int { row, _ := runtime.tables[viewTop].GetSelection(); return row })
		if at := rowIndexOf(state.Panels[viewTop].Model.Rows, selected) + 1; row != at {
			t.Fatalf("%c to %s: line %d is highlighted, the job is on %d", key, header, row, at)
		}
	}
	step('<', "SLOT ▼")
	step('<', "SLOT ▲")
	for index := 1; index < len(topColumns); index++ {
		step('>', topColumns[index].header+topSort{Column: index}.marker())
	}
	step('>', "COMMAND ▼")
	step('<', "SESSION ▲")
}
