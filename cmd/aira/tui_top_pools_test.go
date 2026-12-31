package main

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/runner"
)

func topPoolTestWorker(scopeID, name string, parentPID int, reserve, rss, cpuUsec, vram int64) runner.ConfineRecord {
	capText := "1073741824"
	live := true
	return runner.ConfineRecord{
		Name:             name,
		Owner:            "session-a",
		ScopeID:          scopeID,
		SupervisorPID:    &parentPID,
		Cap:              &capText,
		ReserveBytes:     &reserve,
		RSSBytes:         &rss,
		CPUUsageUsec:     &cpuUsec,
		VRAMBytes:        &vram,
		SubtreePopulated: &live,
		Worker:           true,
	}
}

func TestTopWorkerPoolCollapsesByDefaultAndSharesOneBarRegion(t *testing.T) {
	parentPID := 5001
	parent := topTestCPURecord("CONFINE-suite-5001-aa@session-a", "suite", 2*gib, 512<<20, 1_000_000)
	parent.SupervisorPID = &parentPID
	parentVRAM := int64(1 * gib)
	parent.VRAMBytes = &parentVRAM

	// Put worker1 BEFORE parent in Scopes to ensure grouping is order-independent.
	w1 := topPoolTestWorker("CONFINE-aitest-w1-5001-bb@session-a", "aitest-w1", parentPID, 1*gib, 256<<20, 400_000, 512<<20)
	w2 := topPoolTestWorker("CONFINE-aitest-w2-5001-cc@session-a", "aitest-w2", parentPID, 1*gib, 512<<20, 600_000, 512<<20)
	other := topTestCPURecord("CONFINE-other-6001-dd@session-b", "other", 3*gib, 1*gib, 2_000_000)
	otherPID := 6001
	other.SupervisorPID = &otherPID
	otherVRAM := int64(2 * gib)
	other.VRAMBytes = &otherVRAM

	// Tick 1 establishes CPU baseline.
	frame1 := topTestCPUFrame(topTestCPUBase, 10_000_000, 5_000_000, 16)
	frame1.VRAMState = runner.VRAMStateSet
	frame1.VRAMTotalBytes = 16 * gib
	frame1.VRAMFreeBytes = 12 * gib
	frame1.VRAMOutstandingBytes = 4 * gib
	_, tick := topViewModel(topTick{}, topTestListing(frame1, w1, parent, w2, other))

	// Tick 2: +1s, parent +0.5 cores, w1 +0.25 cores, w2 +0.25 cores -> pool = 1.00 core; other = 1.00 core.
	parent2 := parent
	pCPU := int64(1_500_000)
	parent2.CPUUsageUsec = &pCPU
	w1_2 := w1
	w1CPU := int64(650_000)
	w1_2.CPUUsageUsec = &w1CPU
	w2_2 := w2
	w2CPU := int64(850_000)
	w2_2.CPUUsageUsec = &w2CPU
	other2 := other
	oCPU := int64(3_000_000)
	other2.CPUUsageUsec = &oCPU

	frame2 := topTestCPUFrame(topTestCPUBase+int64(time.Second), 14_000_000, 7_000_000, 16)
	frame2.VRAMState = runner.VRAMStateSet
	frame2.VRAMTotalBytes = 16 * gib
	frame2.VRAMFreeBytes = 12 * gib
	frame2.VRAMOutstandingBytes = 4 * gib

	model, tick := topViewModel(tick, topTestListing(frame2, w1_2, parent2, w2_2, other2))

	if len(model.Rows) != 2 {
		t.Fatalf("collapsed rows=%d, want 2 (1 pool header + 1 standalone): %+v", len(model.Rows), model.Rows)
	}
	poolRow := model.Rows[0]
	if poolRow.ID != parent.ScopeID || poolRow.PoolParentID != parent.ScopeID || !poolRow.IsPoolHeader || poolRow.WorkerCount != 2 {
		t.Fatalf("poolRow metadata=%+v, want parent ScopeID, PoolParentID, IsPoolHeader=true, WorkerCount=2", poolRow)
	}
	if poolRow.Cells[1] != "▸ suite [2w]" {
		t.Fatalf("poolRow NAME=%q, want %q", poolRow.Cells[1], "▸ suite [2w]")
	}
	// Summed booked = 2G + 1G + 1G = 4096M; RSS = 512M + 256M + 512M = 1280M; CPU = 1.00; VRAM = 2048M.
	if poolRow.Cells[6] != "4096M" || poolRow.Cells[7] != "1280M" || poolRow.Cells[8] != "1.00" || poolRow.Cells[9] != "2048M" {
		t.Fatalf("poolRow summed cells=%v, want 4096M booked, 1280M RAM, 1.00 CPU, 2048M VRAM", poolRow.Cells)
	}

	// False-pass guard: bars must have ONE shared scope region for the pool using parent colour, never separate worker regions.
	var ramScopeRegions, cpuScopeRegions, vramScopeRegions []topBarRegion
	for _, r := range model.Bar.Regions {
		if r.Kind == topRegionScope {
			ramScopeRegions = append(ramScopeRegions, r)
		}
	}
	for _, r := range model.CPUBar.Regions {
		if r.Kind == topRegionScope {
			cpuScopeRegions = append(cpuScopeRegions, r)
		}
	}
	for _, r := range model.VRAMBar.Regions {
		if r.Kind == topRegionScope {
			vramScopeRegions = append(vramScopeRegions, r)
		}
	}
	if len(ramScopeRegions) != 2 || ramScopeRegions[0].Size != 4*gib || ramScopeRegions[0].Used != 1280<<20 || ramScopeRegions[0].Colour != poolRow.Colour {
		t.Fatalf("ramScopeRegions=%+v, want 2 regions with pool size 4G, used 1280M, colour %s", ramScopeRegions, poolRow.Colour)
	}
	if len(cpuScopeRegions) != 2 || cpuScopeRegions[0].Size != topCPUMicroCores || cpuScopeRegions[0].Colour != poolRow.Colour {
		t.Fatalf("cpuScopeRegions=%+v, want 2 regions with pool CPU 1.00 core and colour %s", cpuScopeRegions, poolRow.Colour)
	}
	if len(vramScopeRegions) != 2 || vramScopeRegions[0].Size != 2*gib || vramScopeRegions[0].Colour != poolRow.Colour {
		t.Fatalf("vramScopeRegions=%+v, want 2 regions with pool VRAM 2G and colour %s", vramScopeRegions, poolRow.Colour)
	}
	if len(tick.Slots) != 2 {
		t.Fatalf("slots=%v, want only 2 top-level slots", tick.Slots)
	}
}

func TestTopWorkerPoolExpandViaWAndEnterKeepsSlotsAndBarsIdentical(t *testing.T) {
	parentPID := 5001
	parent := topTestRecord("CONFINE-suite-5001-aa@session-a", "suite", 2*gib, 512<<20)
	parent.SupervisorPID = &parentPID
	w1 := topPoolTestWorker("CONFINE-aitest-w1-5001-bb@session-a", "aitest-w1", parentPID, 1*gib, 256<<20, 0, 0)
	w2 := topPoolTestWorker("CONFINE-aitest-w2-5001-cc@session-a", "aitest-w2", parentPID, 1*gib, 512<<20, 0, 0)
	other := topTestRecord("CONFINE-other-6001-dd@session-b", "other", 3*gib, 1*gib)
	otherPID := 6001
	other.SupervisorPID = &otherPID
	otherW1 := topPoolTestWorker("CONFINE-aitest-w3-6001-ee@session-b", "aitest-w3", otherPID, 512<<20, 128<<20, 0, 0)

	listing := topTestListing(topTestFrame(), parent, w1, w2, other, otherW1)
	state := newTUIStateForViews(8, topOnlyViews, nil)
	state, _ = requestPanelRefresh(state, viewTop)
	state, _ = onTUIFetchResult(state, fetchResult{View: viewTop, Generation: state.Panels[viewTop].InFlightGeneration, Top: &listing})

	collapsedModel := state.Panels[viewTop].Model
	if len(collapsedModel.Rows) != 2 {
		t.Fatalf("collapsed rows=%d, want 2 pool headers", len(collapsedModel.Rows))
	}

	// Highlight pool 1 and press Enter -> expands only pool 1.
	state = onTopHighlight(state, 1)
	state, _ = onTUIKey(state, '\r', nil)
	expandedOne := state.Panels[viewTop].Model
	if len(expandedOne.Rows) != 4 {
		t.Fatalf("expanded one pool rows=%d, want 4 (header1 + 2 children + header2)", len(expandedOne.Rows))
	}
	if expandedOne.Rows[0].Cells[1] != "▾ suite [2w]" || !expandedOne.Rows[0].IsPoolHeader {
		t.Fatalf("expanded header=%+v", expandedOne.Rows[0])
	}
	if expandedOne.Rows[1].Cells[1] != "  └ aitest-w1" || expandedOne.Rows[1].PoolParentID != parent.ScopeID || expandedOne.Rows[1].IsPoolHeader || expandedOne.Rows[1].Colour != expandedOne.Rows[0].Colour {
		t.Fatalf("child 1=%+v", expandedOne.Rows[1])
	}
	if expandedOne.Rows[2].Cells[1] != "  └ aitest-w2" || expandedOne.Rows[2].PoolParentID != parent.ScopeID {
		t.Fatalf("child 2=%+v", expandedOne.Rows[2])
	}
	if expandedOne.Rows[3].Cells[1] != "▸ other [1w]" {
		t.Fatalf("second pool should remain collapsed, got %q", expandedOne.Rows[3].Cells[1])
	}
	// Bars must be identical when expanded vs collapsed.
	if !reflect.DeepEqual(expandedOne.Bar, collapsedModel.Bar) {
		t.Fatalf("RAM bar changed on pool expand:\n%+v\nvs\n%+v", expandedOne.Bar, collapsedModel.Bar)
	}

	// Press Enter again -> collapses pool 1 back.
	state = onTopHighlight(state, 1)
	state, _ = onTUIKey(state, '\r', nil)
	if got := len(state.Panels[viewTop].Model.Rows); got != 2 {
		t.Fatalf("after Enter toggle back, rows=%d, want 2", got)
	}

	// Press 'w' -> ExpandAllWorkers=true expands both pools.
	state, _ = onTUIKey(state, 'w', nil)
	if !state.Top.ExpandAllWorkers || len(state.Panels[viewTop].Model.Rows) != 5 {
		t.Fatalf("after w: ExpandAllWorkers=%v rows=%d, want true and 5 rows", state.Top.ExpandAllWorkers, len(state.Panels[viewTop].Model.Rows))
	}

	// Press Enter on pool 1 while ExpandAllWorkers=true -> collapses pool 1, keeps pool 2 expanded.
	state = onTopHighlight(state, 1)
	state, _ = onTUIKey(state, '\r', nil)
	rows := state.Panels[viewTop].Model.Rows
	if len(rows) != 3 || rows[0].Cells[1] != "▸ suite [2w]" || rows[1].Cells[1] != "▾ other [1w]" || rows[2].Cells[1] != "  └ aitest-w3" {
		t.Fatalf("after Enter on expanded-all pool 1: rows=%+v", rows)
	}

	// Press 'w' -> toggles ExpandAllWorkers=true (or back), wait: since ExpandAllWorkers became false, 'w' sets ExpandAllWorkers=true, then 'w' again sets ExpandAllWorkers=false (all collapsed).
	state, _ = onTUIKey(state, 'w', nil)
	if !state.Top.ExpandAllWorkers || len(state.Panels[viewTop].Model.Rows) != 5 {
		t.Fatalf("after w expand all: ExpandAllWorkers=%v rows=%d", state.Top.ExpandAllWorkers, len(state.Panels[viewTop].Model.Rows))
	}
	state, _ = onTUIKey(state, 'w', nil)
	if state.Top.ExpandAllWorkers || len(state.Panels[viewTop].Model.Rows) != 2 {
		t.Fatalf("after w collapse all: ExpandAllWorkers=%v rows=%d", state.Top.ExpandAllWorkers, len(state.Panels[viewTop].Model.Rows))
	}
}

func TestTopOrphanWorkerRendersStandaloneAndPoolHeaderActionsTargetParent(t *testing.T) {
	orphanPID := 9999
	age := int64(300)
	orphan := topPoolTestWorker("CONFINE-aitest-w9-9999-ff@session-a", "aitest-w9", orphanPID, 1*gib, 64<<20, 0, 0)
	orphan.AgeSeconds = &age

	parentPID := 5001
	parent := topTestRecord("CONFINE-suite-5001-aa@session-a", "suite", 4*gib, 512<<20)
	parent.SupervisorPID = &parentPID
	w1 := topPoolTestWorker("CONFINE-aitest-w1-5001-bb@session-a", "aitest-w1", parentPID, 1*gib, 128<<20, 0, 0)

	listing := topTestListing(topTestFrame(), parent, w1, orphan)
	model, tick := topViewModel(topTick{}, listing)
	if len(model.Rows) != 2 {
		t.Fatalf("rows=%d, want 2 (1 pool + 1 orphan)", len(model.Rows))
	}
	if model.Rows[1].ID != orphan.ScopeID || model.Rows[1].IsPoolHeader || model.Rows[1].PoolParentID != "" || model.Rows[1].Cells[1] != "aitest-w9" {
		t.Fatalf("orphan row=%+v, want standalone worker row", model.Rows[1])
	}
	if model.Rows[1].Styles[6] != cellPlain {
		t.Fatalf("an orphan worker's reservation is marked %q", model.Rows[1].Styles[6])
	}

	// Verify K, e, t, f on pool header act on parent ScopeID.
	state := newTUIState(8)
	state.Active = viewTop
	state.ConfineOwner = "session-a"
	state.Top = tick
	panel := state.Panels[viewTop]
	panel.Status = panelReady
	panel.Model = model
	state.Panels[viewTop] = panel
	descriptors := core.New(nil).DispatchDescriptors()

	// K on pool header -> targets parent.ScopeID.
	state = onTopHighlight(state, 1)
	sK, _ := onTUIKey(state, 'K', descriptors)
	sK, _ = onTUIKey(sK, 'K', descriptors)
	if sK.PaletteConfirm == nil || sK.PaletteConfirm.Verb != "confine-kill" || sK.PaletteConfirm.Request.Args["selector"] != parent.ScopeID {
		t.Fatalf("KK on pool header=%+v, want confine-kill targeting parent %s", sK.PaletteConfirm, parent.ScopeID)
	}

	// e on pool header -> resize form targeting parent.ScopeID with parent's SuggestedResize (512M*1.5 = 768M).
	sE, _ := onTUIKey(state, 'e', descriptors)
	if sE.InlineAction == nil || sE.InlineAction.TargetID != parent.ScopeID || sE.InlineAction.Values[topResizeMemoryArg] != "768M" {
		t.Fatalf("e on pool header=%+v, want TargetID=%s SuggestedResize=768M", sE.InlineAction, parent.ScopeID)
	}

	// t on pool header -> session tier targeting session-a.
	sT, _ := onTUIKey(state, 't', descriptors)
	if sT.InlineAction == nil || sT.InlineAction.TargetID != parent.ScopeID || sT.InlineAction.Values["session"] != "session-a" {
		t.Fatalf("t on pool header=%+v, want TargetID=%s session=session-a", sT.InlineAction, parent.ScopeID)
	}

	// f on running pool header -> refused as running row.
	sF, _ := onTUIKey(state, 'f', descriptors)
	if !strings.HasPrefix(sF.InlineError, "E_TUI_INLINE_ROW_KIND:") {
		t.Fatalf("f on running pool header error=%q, want E_TUI_INLINE_ROW_KIND", sF.InlineError)
	}
}
