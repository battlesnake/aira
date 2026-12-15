package main

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/runner"
)

func TestTopSessionRollupAggregatesAndSortsByBookedDesc(t *testing.T) {
	const claudeOwner = "cc-1a2b3c4d-0000-4000-8000-000000000001"
	worktreeOwner := strings.Repeat("4f9ec70c", 8)

	// Session 1 (claudeOwner): 2 running (booked 2G + 4G = 6G, RSS 1G + 1G = 2G, waste 4G, cpu 1.50), 1 queued, tier=high.
	c1 := topTestCPURecord("CONFINE-c1-101-aa@"+claudeOwner, "c1", 2*gib, 1*gib, 0)
	c2 := topTestCPURecord("CONFINE-c2-102-bb@"+claudeOwner, "c2", 4*gib, 1*gib, 0)
	cq := topQueuedTestRecord("CONFINE-cq-201-cc@"+claudeOwner, "cq", 8*gib)

	// Session 2 (worktreeOwner): 1 running (booked 8G, RSS 6G, waste 2G, cpu 0.50), 0 queued, tier=medium (default).
	w1 := topTestCPURecord("CONFINE-w1-103-dd@"+worktreeOwner, "w1", 8*gib, 6*gib, 0)

	// Session 3 (plain): 0 running, 2 queued, tier=low.
	pq1 := topQueuedTestRecord("CONFINE-pq1-202-ee@plain", "pq1", 1*gib)
	pq2 := topQueuedTestRecord("CONFINE-pq2-203-ff@plain", "pq2", 1*gib)

	// Session 4 (ownerless): 1 running (booked 1G, RSS 1G), 0 queued.
	u1 := topTestCPURecord("CONFINE-u1-104-gg", "u1", 1*gib, 1*gib, 0)
	u1.Owner = ""

	frame1 := topTestCPUFrame(topTestCPUBase, 0, 0, 16)
	_, tick := topViewModel(topTick{}, topTestListing(frame1, c1, c2, w1, u1))

	uC1, uC2, uW1, uU1 := int64(1_000_000), int64(500_000), int64(500_000), int64(250_000)
	c1.CPUUsageUsec, c2.CPUUsageUsec, w1.CPUUsageUsec, u1.CPUUsageUsec = &uC1, &uC2, &uW1, &uU1
	frame2 := topTestCPUFrame(topTestCPUBase+int64(time.Second), 3_000_000, 2_250_000, 16)
	listing := topTestListing(frame2, c1, c2, w1, u1)
	listing.Queued = []runner.ConfineRecord{cq, pq1, pq2}
	tiers := []runner.ConfineSessionTier{
		{Owner: claudeOwner, Tier: "high"},
		{Owner: "plain", Tier: "low"},
	}
	listing.SessionTiers = &tiers

	normalModel, _ := topViewModel(tick, listing)

	rollupTick := cloneTopTick(tick)
	rollupTick.SessionRollup = true
	model, _ := topViewModel(rollupTick, listing)

	wantHeaders := []string{"SESSION", "TIER", "RUNNING", "QUEUED", "BOOKED", "RSS", "WASTE", "CPU CORES"}
	if !reflect.DeepEqual(model.Headers, wantHeaders) {
		t.Fatalf("headers=%v, want %v", model.Headers, wantHeaders)
	}
	if len(model.Rows) != 4 {
		t.Fatalf("rollup rows=%d, want 4 sessions: %+v", len(model.Rows), model.Rows)
	}

	// Sorted by booked desc: worktreeOwner (8G) -> claudeOwner (6G) -> ownerless (1G) -> plain (0G).
	wantOrder := []struct {
		owner string
		cells []string
	}{
		{worktreeOwner, []string{"4f9ec70c", "medium", "1", "0", "8192M", "6144M", "2048M", "0.50"}},
		{claudeOwner, []string{"cc-1a2b3c4d", "high", "2", "1", "6144M", "2048M", "4096M", "1.50"}},
		{"", []string{"unknown", "—", "1", "0", "1024M", "1024M", "0M", "0.25"}},
		{"plain", []string{"plain", "low", "0", "2", "0M", "0M", "0M", "0.00"}},
	}
	for i, want := range wantOrder {
		got := model.Rows[i]
		if got.SessionOwner != want.owner {
			t.Fatalf("row %d SessionOwner=%q, want %q", i, got.SessionOwner, want.owner)
		}
		if !reflect.DeepEqual(got.Cells, want.cells) {
			t.Fatalf("row %d cells=%v, want %v", i, got.Cells, want.cells)
		}
	}

	// Bars must remain full-slice and identical to normal mode.
	if !reflect.DeepEqual(model.Bar, normalModel.Bar) || !reflect.DeepEqual(model.CPUBar, normalModel.CPUBar) {
		t.Fatalf("session rollup mode altered bars")
	}

	// Filter in session rollup mode still keeps full-slice bars and reports showing M of N.
	filteredTick := cloneTopTick(rollupTick)
	filteredTick.FilterText = "1a2b3c4d"
	filtered, _ := topViewModel(filteredTick, listing)
	if len(filtered.Rows) != 1 || filtered.Rows[0].SessionOwner != claudeOwner {
		t.Fatalf("filtered rollup rows=%+v, want only claudeOwner", filtered.Rows)
	}
	if !strings.Contains(filtered.Footer, "showing 1 of 4") {
		t.Fatalf("filtered rollup footer=%q, want 'showing 1 of 4'", filtered.Footer)
	}
	if !reflect.DeepEqual(filtered.Bar, normalModel.Bar) {
		t.Fatalf("filtered rollup altered RAM bar")
	}
}

func TestTopSessionRollupKeyAndTierAction(t *testing.T) {
	const claudeOwner = "cc-1a2b3c4d-0000-4000-8000-000000000001"
	c1 := topTestRecord("CONFINE-c1-101-aa@"+claudeOwner, "c1", 4*gib, 1*gib)
	u1 := topTestRecord("CONFINE-u1-102-bb", "u1", 1*gib, 512<<20)
	u1.Owner = ""
	listing := topTestListing(topTestFrame(), c1, u1)
	tiers := []runner.ConfineSessionTier{}
	listing.SessionTiers = &tiers

	state := newTUIStateForViews(8, topOnlyViews, nil)
	state.ConfineOwner = "operator"
	state, _ = requestPanelRefresh(state, viewTop)
	state, _ = onTUIFetchResult(state, fetchResult{View: viewTop, Generation: state.Panels[viewTop].InFlightGeneration, Top: &listing})

	descriptors := core.New(nil).DispatchDescriptors()

	// Press 'S' -> switches to session rollup mode immediately.
	state, cmds := onTUIKey(state, 'S', descriptors)
	if !state.Top.SessionRollup || len(cmds) != 0 || len(state.Panels[viewTop].Model.Headers) != 8 {
		t.Fatalf("S failed: rollup=%v cmds=%v headers=%v", state.Top.SessionRollup, cmds, state.Panels[viewTop].Model.Headers)
	}

	// Highlight claude session row (row 1) and press 't' -> uses full SessionOwner.
	state = onTopHighlight(state, 1)
	sT, _ := onTUIKey(state, 't', descriptors)
	if sT.InlineAction == nil || sT.InlineAction.Stage != inlineStagePicker {
		t.Fatalf("t on session rollup row failed: inline=%+v err=%q", sT.InlineAction, sT.InlineError)
	}
	// verifies: AIRA-402 — picking a tier dispatches confine-session-tier directly.
	sT, tCmds := onInlineActionPick(sT, "high", descriptors)
	if sT.PaletteConfirm != nil || sT.PaletteOpen || !sT.PaletteDispatching || len(tCmds) != 1 || tCmds[0].Kind != cmdPalette || tCmds[0].Palette == nil ||
		tCmds[0].Palette.Args["session"] != claudeOwner || tCmds[0].Palette.Args["tier"] != "high" {
		t.Fatalf("t direct dispatch state=(confirm=%+v open=%v dispatching=%v) cmds=%+v, want session=%s tier=high", sT.PaletteConfirm, sT.PaletteOpen, sT.PaletteDispatching, tCmds, claudeOwner)
	}

	// e, f, K must not treat a session rollup row as a single job.
	sE, _ := onTUIKey(state, 'e', descriptors)
	if !strings.HasPrefix(sE.InlineError, "E_TUI_INLINE_ROW_KIND:") || sE.InlineAction != nil {
		t.Fatalf("e on session rollup row should refuse, got err=%q inline=%+v", sE.InlineError, sE.InlineAction)
	}
	sK, _ := onTUIKey(state, 'K', descriptors)
	if sK.TopKill.ScopeID != "" {
		t.Fatalf("K on session rollup row should not arm kill, got %+v", sK.TopKill)
	}

	// Highlight ownerless "unknown" session row (row 2) and press 't' -> refused cleanly.
	stateUnknown := onTopHighlight(state, 2)
	sU, _ := onTUIKey(stateUnknown, 't', descriptors)
	if !strings.Contains(sU.InlineError, "no session owner to mark") || sU.InlineAction != nil {
		t.Fatalf("t on unknown session rollup row: err=%q inline=%+v", sU.InlineError, sU.InlineAction)
	}

	// Press 'S' again -> returns to normal scope view.
	state, _ = onTUIKey(state, 'S', descriptors)
	if state.Top.SessionRollup || state.Panels[viewTop].Model.Headers[0] != "SLOT" {
		t.Fatalf("second S did not return to normal view: rollup=%v headers=%v", state.Top.SessionRollup, state.Panels[viewTop].Model.Headers)
	}
}
