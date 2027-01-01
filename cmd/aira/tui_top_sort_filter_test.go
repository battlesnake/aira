package main

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"aira/internal/runner"
)

func TestTopFilterMatchesFieldsAndPreservesFullSliceBars(t *testing.T) {
	cmdAlpha := "pytest libs/engine"
	cwdBravo := "/home/mark/SPECIAL-DIR"
	parentPID := 5001

	alpha := topTestCPURecord("CONFINE-alpha-101-aa@owner-one", "alpha", 4*gib, 2*gib, 0)
	alpha.Command = &cmdAlpha
	bravo := topTestCPURecord("CONFINE-bravo-102-bb@owner-two", "bravo", 6*gib, 3*gib, 0)
	bravo.Owner = "owner-two"
	bravo.Cwd = &cwdBravo
	suite := topTestCPURecord("CONFINE-suite-5001-cc@owner-three", "suite", 2*gib, 512<<20, 0)
	suite.SupervisorPID = &parentPID
	worker := topPoolTestWorker("CONFINE-aitest-w1-5001-dd@owner-three", "needle-worker", parentPID, 1*gib, 256<<20, 0, 0)
	queued := topQueuedTestRecord("CONFINE-queued-201-ee@owner-four", "queued-match", 2*gib)

	frame1 := topTestCPUFrame(topTestCPUBase, 0, 0, 8)
	frame1.VRAMState = runner.VRAMStateSet
	frame1.VRAMTotalBytes = 16 * gib
	frame1.VRAMFreeBytes = 12 * gib
	frame1.VRAMOutstandingBytes = 4 * gib
	_, tick := topViewModel(topTick{}, topTestListing(frame1, alpha, bravo, suite, worker))

	alpha2 := alpha
	bravo2 := bravo
	suite2 := suite
	worker2 := worker
	u1, u2, u3, u4 := int64(1_000_000), int64(2_000_000), int64(500_000), int64(500_000)
	alpha2.CPUUsageUsec, bravo2.CPUUsageUsec, suite2.CPUUsageUsec, worker2.CPUUsageUsec = &u1, &u2, &u3, &u4
	v1, v2 := int64(2*gib), int64(2*gib)
	alpha2.VRAMBytes, bravo2.VRAMBytes = &v1, &v2

	frame2 := topTestCPUFrame(topTestCPUBase+int64(time.Second), 5_000_000, 4_000_000, 8)
	frame2.VRAMState = runner.VRAMStateSet
	frame2.VRAMTotalBytes = 16 * gib
	frame2.VRAMFreeBytes = 12 * gib
	frame2.VRAMOutstandingBytes = 4 * gib
	listing := topTestListing(frame2, alpha2, bravo2, suite2, worker2)
	listing.Queued = []runner.ConfineRecord{queued}

	unfiltered, tick := topViewModel(tick, listing)
	if unfiltered.Shown != unfiltered.Total {
		t.Fatalf("unfiltered view hides rows: %+v", unfiltered.Rows)
	}

	// Filter matching Cwd (case-insensitive) -> only bravo, but all 3 bars MUST stay 100% identical!
	tickCwd := cloneTopTick(tick)
	tickCwd.FilterText = "special-dir"
	filteredCwd, afterTick := topViewModel(tickCwd, listing)
	if len(filteredCwd.Rows) != 1 || filteredCwd.Rows[0].ID != bravo.ScopeID {
		t.Fatalf("cwd filter rows=%+v, want only bravo", filteredCwd.Rows)
	}
	if filteredCwd.Shown != 1 || filteredCwd.Total != 4 {
		t.Fatalf("filtered: %d of %d, want 1 of 4", filteredCwd.Shown, filteredCwd.Total)
	}
	if !reflect.DeepEqual(filteredCwd.Bar, unfiltered.Bar) ||
		!reflect.DeepEqual(filteredCwd.CPUBar, unfiltered.CPUBar) ||
		!reflect.DeepEqual(filteredCwd.VRAMBar, unfiltered.VRAMBar) {
		t.Fatalf("HONESTY VIOLATION: filtered view altered slice bars!\nRAM:  %+v vs %+v\nCPU:  %+v vs %+v\nVRAM: %+v vs %+v",
			filteredCwd.Bar, unfiltered.Bar, filteredCwd.CPUBar, unfiltered.CPUBar, filteredCwd.VRAMBar, unfiltered.VRAMBar)
	}
	if !reflect.DeepEqual(afterTick.Slots, tick.Slots) {
		t.Fatalf("filter altered slot table: %v vs %v", afterTick.Slots, tick.Slots)
	}

	// Collapsed pool matches via worker name even when parent does not match.
	tickWorker := cloneTopTick(tick)
	tickWorker.FilterText = "NEEDLE-WORKER"
	filteredPool, _ := topViewModel(tickWorker, listing)
	if len(filteredPool.Rows) != 1 || filteredPool.Rows[0].ID != suite.ScopeID || !filteredPool.Rows[0].IsPoolHeader {
		t.Fatalf("worker filter on collapsed pool rows=%+v, want collapsed suite pool header", filteredPool.Rows)
	}
	if filteredPool.Shown != 1 || filteredPool.Total != 4 {
		t.Fatalf("filtered pool: %d of %d, want 1 of 4", filteredPool.Shown, filteredPool.Total)
	}

	// Filter matching Command, Owner, ScopeID, and Queued name.
	for _, tc := range []struct {
		query  string
		wantID string
	}{
		{"LIBS/ENGINE", alpha.ScopeID},
		{"owner-two", bravo.ScopeID},
		{"confine-ALPHA-101", alpha.ScopeID},
		{"queued-match", queued.ScopeID},
	} {
		ft := cloneTopTick(tick)
		ft.FilterText = tc.query
		m, _ := topViewModel(ft, listing)
		if len(m.Rows) != 1 || m.Rows[0].ID != tc.wantID {
			t.Fatalf("filter %q got %+v, want ID %s", tc.query, m.Rows, tc.wantID)
		}
	}
}

func TestTopControllerPauseSortAndFilterLifecycle(t *testing.T) {
	state := newTUIStateForViews(8, topOnlyViews, nil)
	state, _ = requestPanelRefresh(state, viewTop)

	t1 := topTestListing(topTestCPUFrame(topTestCPUBase, 0, 0, 8),
		topTestCPURecord("CONFINE-alpha-101-aa", "alpha", 2*gib, 512<<20, 0),
		topTestCPURecord("CONFINE-bravo-102-bb", "bravo", 6*gib, 2*gib, 0))
	state, _ = onTUIFetchResult(state, fetchResult{View: viewTop, Generation: state.Panels[viewTop].InFlightGeneration, Top: &t1})

	// Second tick so CPU rate is established.
	state, _ = onTUIRefreshDue(state, viewTop)
	t2 := topTestListing(topTestCPUFrame(topTestCPUBase+int64(time.Second), 2_000_000, 1_500_000, 8),
		topTestCPURecord("CONFINE-alpha-101-aa", "alpha", 2*gib, 512<<20, 1_000_000),
		topTestCPURecord("CONFINE-bravo-102-bb", "bravo", 6*gib, 2*gib, 500_000))
	state, cmds := onTUIFetchResult(state, fetchResult{View: viewTop, Generation: state.Panels[viewTop].InFlightGeneration, Top: &t2})
	if len(cmds) != 1 || cmds[0].Kind != cmdScheduleRefresh {
		t.Fatalf("expected scheduled refresh before pause, got %+v", cmds)
	}

	// Press Space -> Paused=true, PausedSnapshot preserved, footer shows [PAUSED].
	state, cmds = onTUIKey(state, ' ', nil)
	if !state.Top.Paused || state.Top.PausedSnapshot == nil || len(cmds) != 0 {
		t.Fatalf("after Space: Paused=%v snap=%v cmds=%v", state.Top.Paused, state.Top.PausedSnapshot, cmds)
	}
	if !strings.Contains(state.Panels[viewTop].Model.Footer, "[PAUSED]") {
		t.Fatalf("paused footer=%q, want [PAUSED]", state.Panels[viewTop].Model.Footer)
	}

	// Scheduled refresh due while paused MUST NOT issue cmdFetch.
	state, cmds = onTUIRefreshDue(state, viewTop)
	if len(cmds) != 0 {
		t.Fatalf("onTUIRefreshDue while paused emitted %+v, want none", cmds)
	}

	// Background fetch arriving while paused MUST NOT overwrite PausedSnapshot or rows.
	t3 := topTestListing(topTestCPUFrame(topTestCPUBase+2*int64(time.Second), 3_000_000, 2_000_000, 8),
		topTestCPURecord("CONFINE-charlie-103-cc", "charlie", 1*gib, 100<<20, 100_000))
	state.Panels[viewTop] = func(p panelState) panelState {
		p.InFlight = true
		p.InFlightGeneration = 99
		return p
	}(state.Panels[viewTop])
	state, cmds = onTUIFetchResult(state, fetchResult{View: viewTop, Generation: 99, Top: &t3})
	if len(cmds) != 0 || len(state.Panels[viewTop].Model.Rows) != 2 {
		t.Fatalf("background fetch while paused altered model: cmds=%v rows=%+v", cmds, state.Panels[viewTop].Model.Rows)
	}

	// Press '>' while paused -> sorts PausedSnapshot immediately AND keeps CPU rates intact!
	for range topColumnNamed(t, "RAM") {
		state, cmds = onTUIKey(state, '>', nil)
		if len(cmds) != 0 {
			t.Fatalf("> while paused: cmds=%v", cmds)
		}
	}
	if state.Panels[viewTop].Model.Rows[0].ID != "CONFINE-bravo-102-bb" {
		t.Fatalf("sorting by RAM while paused did not sort bravo first: %+v", state.Panels[viewTop].Model.Rows)
	}
	if cpuCell := topRowCells(t, state.Panels[viewTop].Model, "CPU CORES")["CONFINE-alpha-101-aa"]; cpuCell != "1.00" {
		t.Fatalf("rebuilding paused snapshot lost CPU rate: got %q, want 1.00", cpuCell)
	}

	// Press '/' -> opens FilterInputOpen, and global keys like 'q' are ignored while FilterInputOpen=true.
	state, _ = onTUIKey(state, '/', nil)
	if !state.Top.FilterInputOpen {
		t.Fatal("/ did not open FilterInputOpen")
	}
	state, cmds = onTUIKey(state, 'q', nil)
	if state.ShuttingDown || len(cmds) != 0 {
		t.Fatalf("q while FilterInputOpen should be inert, got shuttingDown=%v cmds=%v", state.ShuttingDown, cmds)
	}
	state = onTopFilterSet(state, "alpha")
	if state.Top.FilterInputOpen || state.Top.FilterText != "alpha" || len(state.Panels[viewTop].Model.Rows) != 1 {
		t.Fatalf("onTopFilterSet failed: top=%+v rows=%d", state.Top, len(state.Panels[viewTop].Model.Rows))
	}
	state = onTopFilterSet(state, "")
	if state.Top.FilterText != "" || len(state.Panels[viewTop].Model.Rows) != 2 {
		t.Fatalf("clearing the filter failed: top=%+v rows=%d", state.Top, len(state.Panels[viewTop].Model.Rows))
	}

	// Explicit manual refresh 'r' while paused MUST fetch and update model while staying paused.
	state, cmds = onTUIKey(state, 'r', nil)
	if len(cmds) != 1 || cmds[0].Kind != cmdFetch || !state.Top.Paused {
		t.Fatalf("r while paused: cmds=%+v Paused=%v", cmds, state.Top.Paused)
	}
	state, cmds = onTUIFetchResult(state, fetchResult{View: viewTop, Generation: state.Panels[viewTop].InFlightGeneration, Top: &t3})
	if len(cmds) != 0 || !state.Top.Paused || len(state.Panels[viewTop].Model.Rows) != 1 || state.Panels[viewTop].Model.Rows[0].ID != "CONFINE-charlie-103-cc" {
		t.Fatalf("manual refresh result while paused: cmds=%v paused=%v rows=%+v", cmds, state.Top.Paused, state.Panels[viewTop].Model.Rows)
	}

	// Press Space again -> unpauses and resumes fetching.
	state, cmds = onTUIKey(state, ' ', nil)
	if state.Top.Paused || state.Top.PausedSnapshot != nil || len(cmds) != 1 || cmds[0].Kind != cmdFetch {
		t.Fatalf("unpause failed: paused=%v snap=%v cmds=%+v", state.Top.Paused, state.Top.PausedSnapshot, cmds)
	}
}
