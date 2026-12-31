package main

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"aira/internal/runner"
)

func TestTopSortModeCyclesAndSortsRunningRowsWhileKeepingQueuedInOrder(t *testing.T) {
	// Verify exact cycle: slot -> ram -> booked -> waste -> cpu -> age -> slot.
	wantCycle := []topSortMode{topSortRAM, topSortBooked, topSortWaste, topSortCPU, topSortAge, topSortSlot}
	mode := topSortSlot
	for _, want := range wantCycle {
		mode = nextTopSortMode(mode)
		if mode != want {
			t.Fatalf("nextTopSortMode=%q, want %q", mode, want)
		}
	}

	// Build 3 running scopes where each sort mode produces a distinct #1 row:
	// - alpha (slot 0): booked=2G, rss=1.5G (waste=0.5G), cpu=2.0, age=10s
	// - bravo (slot 1): booked=8G, rss=1.0G (waste=7.0G), cpu=0.2, age=500s
	// - charlie (slot 2): booked=4G, rss=3.5G (waste=0.5G), cpu=1.0, age=100s
	ageA, ageB, ageC := int64(10), int64(500), int64(100)
	a1 := topTestCPURecord("CONFINE-alpha-101-aa", "alpha", 2*gib, 1536<<20, 0)
	b1 := topTestCPURecord("CONFINE-bravo-102-bb", "bravo", 8*gib, 1*gib, 0)
	c1 := topTestCPURecord("CONFINE-charlie-103-cc", "charlie", 4*gib, 3584<<20, 0)
	a1.AgeSeconds, b1.AgeSeconds, c1.AgeSeconds = &ageA, &ageB, &ageC

	a2 := topTestCPURecord("CONFINE-alpha-101-aa", "alpha", 2*gib, 1536<<20, 2_000_000)
	b2 := topTestCPURecord("CONFINE-bravo-102-bb", "bravo", 8*gib, 1*gib, 200_000)
	c2 := topTestCPURecord("CONFINE-charlie-103-cc", "charlie", 4*gib, 3584<<20, 1_000_000)
	a2.AgeSeconds, b2.AgeSeconds, c2.AgeSeconds = &ageA, &ageB, &ageC

	q1 := topQueuedTestRecord("CONFINE-q1-201-dd@s", "q1", 10*gib)
	q2 := topQueuedTestRecord("CONFINE-q2-202-ee@s", "q2", 1*gib)

	_, tick := topViewModel(topTick{}, topTestListing(topTestCPUFrame(topTestCPUBase, 0, 0, 8), a1, b1, c1))
	listing2 := topTestListing(topTestCPUFrame(topTestCPUBase+int64(time.Second), 4_000_000, 3_200_000, 8), a2, b2, c2)
	listing2.Queued = []runner.ConfineRecord{q1, q2}

	checkOrder := func(sortMode topSortMode, wantIDs []string) {
		t.Helper()
		testTick := cloneTopTick(tick)
		testTick.SortMode = sortMode
		model, _ := topViewModel(testTick, listing2)
		var gotIDs []string
		for _, r := range model.Rows {
			gotIDs = append(gotIDs, r.ID)
		}
		if !reflect.DeepEqual(gotIDs, wantIDs) {
			t.Fatalf("sort=%q order=%v, want %v", sortMode, gotIDs, wantIDs)
		}
	}

	checkOrder(topSortSlot, []string{"CONFINE-alpha-101-aa", "CONFINE-bravo-102-bb", "CONFINE-charlie-103-cc", q1.ScopeID, q2.ScopeID})
	checkOrder(topSortRAM, []string{"CONFINE-charlie-103-cc", "CONFINE-alpha-101-aa", "CONFINE-bravo-102-bb", q1.ScopeID, q2.ScopeID})
	checkOrder(topSortBooked, []string{"CONFINE-bravo-102-bb", "CONFINE-charlie-103-cc", "CONFINE-alpha-101-aa", q1.ScopeID, q2.ScopeID})
	checkOrder(topSortWaste, []string{"CONFINE-bravo-102-bb", "CONFINE-alpha-101-aa", "CONFINE-charlie-103-cc", q1.ScopeID, q2.ScopeID})
	checkOrder(topSortCPU, []string{"CONFINE-alpha-101-aa", "CONFINE-charlie-103-cc", "CONFINE-bravo-102-bb", q1.ScopeID, q2.ScopeID})
	checkOrder(topSortAge, []string{"CONFINE-bravo-102-bb", "CONFINE-charlie-103-cc", "CONFINE-alpha-101-aa", q1.ScopeID, q2.ScopeID})
}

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
	if strings.Contains(unfiltered.Footer, "showing") {
		t.Fatalf("unfiltered footer unexpectedly says showing: %q", unfiltered.Footer)
	}

	// Filter matching Cwd (case-insensitive) -> only bravo, but all 3 bars MUST stay 100% identical!
	tickCwd := cloneTopTick(tick)
	tickCwd.FilterText = "special-dir"
	filteredCwd, afterTick := topViewModel(tickCwd, listing)
	if len(filteredCwd.Rows) != 1 || filteredCwd.Rows[0].ID != bravo.ScopeID {
		t.Fatalf("cwd filter rows=%+v, want only bravo", filteredCwd.Rows)
	}
	if !strings.Contains(filteredCwd.Footer, "showing 1 of 4") {
		t.Fatalf("filtered footer=%q, want 'showing 1 of 4'", filteredCwd.Footer)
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
	if !strings.Contains(filteredPool.Footer, "showing 1 of 4") {
		t.Fatalf("filteredPool footer=%q, want 'showing 1 of 4'", filteredPool.Footer)
	}

	// Filter matching Command, Owner, ScopeID, and Queued name.
	for _, tc := range []struct {
		query  string
		wantID string
	}{
		{"LIBS/ENGINE", alpha.ScopeID},
		{"owner-two", bravo.ScopeID},
		{"101-aa@owner-one", alpha.ScopeID},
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

	// Press 's' while paused -> sorts PausedSnapshot immediately AND keeps CPU rates intact!
	state, cmds = onTUIKey(state, 's', nil)
	if len(cmds) != 0 || state.Top.SortMode != topSortRAM {
		t.Fatalf("s while paused: cmds=%v sort=%q", cmds, state.Top.SortMode)
	}
	if state.Panels[viewTop].Model.Rows[0].ID != "CONFINE-bravo-102-bb" {
		t.Fatalf("s to ram while paused did not sort bravo first: %+v", state.Panels[viewTop].Model.Rows)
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
