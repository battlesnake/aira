package main

// AIRA-434 stage 2a: the highlight of `aira top` belongs to a JOB, only the
// active view is drawn, the list opens at its top, queued rows show their place,
// and `aira top` outside a project has no palette or execute key.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/runner"
	"aira/internal/testdeadline"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// swapListingDispatcher answers confine-list with whatever listing is current.
type swapListingDispatcher struct{ raw atomic.Pointer[[]byte] }

func (d *swapListingDispatcher) set(t testing.TB, listing runner.ConfineListResult) {
	t.Helper()
	raw, err := json.Marshal(listing)
	if err != nil {
		t.Fatal(err)
	}
	d.raw.Store(&raw)
}

func (d *swapListingDispatcher) Dispatch(ctx context.Context, _ daemon.WorktreeScope, request core.Request) core.Response {
	if request.Verb != "confine-list" {
		return core.Response{Code: "E_UNKNOWN_VERB", Error: "unexpected " + request.Verb}
	}
	return core.Response{OK: true, Code: "OK", RawData: *d.raw.Load()}
}

// startSwapTop runs `aira top` over dispatcher's listing until ready is on screen.
func startSwapTop(t *testing.T, dispatcher Dispatcher, width, height int, ready string) (*tuiRuntime, tcell.SimulationScreen, *keyTracker) {
	t.Helper()
	return startSwapTopOn(t, tcell.NewSimulationScreen("UTF-8"), dispatcher, width, height, ready)
}

func startSwapTopOn(t *testing.T, screen tcell.SimulationScreen, dispatcher Dispatcher, width, height int, ready string) (*tuiRuntime, tcell.SimulationScreen, *keyTracker) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	runtime := newTopRuntime(ctx, dispatcher, nil, nil, nil, screen)
	keys := trackKeys(runtime, screen)
	done := make(chan error, 1)
	go func() { done <- runtime.run() }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-testdeadline.After(5 * time.Second):
			t.Error("top runtime did not exit after cancel")
		}
	})
	resizeBoardScreen(t, runtime, screen, width, height)
	waitForSimulationText(t, runtime, screen, ready)
	return runtime, screen, keys
}

// swapRecords is n queued jobs named <prefix>000.. each of its own session.
func swapRecords(prefix string, n int) []runner.ConfineRecord {
	records := make([]runner.ConfineRecord, 0, n)
	for i := range n {
		name := fmt.Sprintf("%s%03d", prefix, i)
		records = append(records, topQueuedTestRecord(fmt.Sprintf("CONFINE-%s-%d-aa@owner-%s", name, 3000+i, name), name, gib))
	}
	return records
}

type highlight struct {
	selected, drawn, notice string
	visible                 bool
}

// readHighlight is the remembered job, the id of the row drawn as highlighted
// (empty when none is) and the footer notice.
func readHighlight(t *testing.T, runtime *tuiRuntime) highlight {
	t.Helper()
	return onUI(t, runtime, func() highlight {
		table, panel := runtime.tables[viewTop], runtime.state.Panels[viewTop]
		out := highlight{selected: panel.SelectedID, notice: runtime.state.Top.Notice}
		out.visible, _ = table.GetSelectable()
		if row, _ := table.GetSelection(); out.visible && row >= 1 && row <= len(panel.Model.Rows) {
			out.drawn = panel.Model.Rows[row-1].ID
		}
		return out
	})
}

// swapTo publishes a listing and waits until the rows on screen are its rows.
func swapTo(t *testing.T, runtime *tuiRuntime, dispatcher *swapListingDispatcher, queued []runner.ConfineRecord) {
	t.Helper()
	listing := topTestListing(topTestFrame())
	listing.Queued = queued
	dispatcher.set(t, listing)
	eventuallyOnUI(t, runtime, testdeadline.Wait(10*time.Second), func() bool {
		rows := runtime.state.Panels[viewTop].Model.Rows
		if len(rows) != len(queued) {
			return false
		}
		for i := range rows {
			if rows[i].ID != queued[i].ScopeID {
				return false
			}
		}
		return true
	}, "the new listing never reached the table")
}

// verifies: AIRA-434 E-1 — a refresh that reorders the rows keeps the highlight
// on the same JOB, and one that drops the job clears the highlight: `f`, `t`,
// `e` and `K` then send nothing and say why, and the next arrow key selects.
// Mutations: the highlight left on its row number; a vanished job's row given to
// the job that took its place.
func TestTopHighlightFollowsTheJobAcrossRefreshes(t *testing.T) {
	dispatcher := &swapListingDispatcher{}
	jobs := swapRecords("job", 3)
	listing := topTestListing(topTestFrame())
	listing.Queued = jobs
	dispatcher.set(t, listing)
	runtime, _, keys := startSwapTop(t, dispatcher, 140, 45, "job002")

	keys.press(t, specialKey(tcell.KeyDown))
	second := jobs[1].ScopeID
	if got := readHighlight(t, runtime); got.selected != second || got.drawn != second {
		t.Fatalf("after Down: %+v, want %s", got, second)
	}
	swapTo(t, runtime, dispatcher, []runner.ConfineRecord{jobs[1], jobs[2], jobs[0]})
	if got := readHighlight(t, runtime); got.selected != second || got.drawn != second {
		t.Fatalf("after the reorder: %+v, want still %s", got, second)
	}
	keys.press(t, specialKey(tcell.KeyDown))
	if got := readHighlight(t, runtime); got.drawn != jobs[2].ScopeID || got.selected != got.drawn {
		t.Fatalf("Down after the reorder: %+v, want the next row %s", got, jobs[2].ScopeID)
	}

	swapTo(t, runtime, dispatcher, []runner.ConfineRecord{jobs[1], jobs[0]})
	if got := readHighlight(t, runtime); got.selected != "" || got.visible {
		t.Fatalf("after the job left: %+v, want nothing selected", got)
	}
	for _, key := range "fteK" {
		keys.press(t, runeKey(key))
		got := readHighlight(t, runtime)
		if got.selected != "" || !strings.Contains(got.notice, "no longer listed") {
			t.Fatalf("%c with the job gone: %+v, want a refusal that says so", key, got)
		}
		if opened := onUI(t, runtime, func() bool {
			return runtime.state.InlineAction != nil || runtime.state.PaletteOpen || runtime.state.PaletteDispatching || runtime.state.TopKill.ScopeID != ""
		}); opened {
			t.Fatalf("%c with the job gone started an action", key)
		}
	}
	keys.press(t, specialKey(tcell.KeyDown))
	if got := readHighlight(t, runtime); got.selected != jobs[0].ScopeID || got.drawn != got.selected || got.notice != "" {
		t.Fatalf("arrow after the job left: %+v, want the row at its place, %s", got, jobs[0].ScopeID)
	}
}

// verifies: AIRA-434 E-1 — a filter the operator sets is their own change of
// view: when it hides the selected job, the first remaining row is selected.
func TestTopFilterMovesTheHighlightToTheFirstRow(t *testing.T) {
	jobs := swapRecords("job", 3)
	listing := topTestListing(topTestFrame())
	listing.Queued = jobs
	state := newTUIState(8)
	state.Active = viewTop
	state.Top.lastSnapshot = &listing
	state = onTopHighlight(rebuildTopFromSnapshot(state, listing), 1)
	state = onTopFilterSet(state, "job001")
	if got := state.Panels[viewTop].SelectedID; got != jobs[1].ScopeID || state.Top.SelectionLost {
		t.Fatalf("selected %q lost=%v, want %s", got, state.Top.SelectionLost, jobs[1].ScopeID)
	}
}

// verifies: AIRA-434 E-4 — the first frame shows the TOP of a list longer than
// the screen, on a small and a large terminal, and later refreshes keep a
// scrolled position. Mutation: tview's end tracking left on.
func TestTopOpensAtTheFirstRow(t *testing.T) {
	for _, size := range [][2]int{{100, 40}, {200, 50}} {
		t.Run(fmt.Sprintf("%dx%d", size[0], size[1]), func(t *testing.T) {
			dispatcher := &swapListingDispatcher{}
			jobs := swapRecords("job", 60)
			listing := topTestListing(topTestFrame())
			listing.Queued = jobs
			dispatcher.set(t, listing)
			runtime, screen, keys := startSwapTop(t, dispatcher, size[0], size[1], "job000")
			if text := simulationTextOnUI(t, runtime, screen); strings.Contains(text, "job059") {
				t.Fatalf("the first frame shows the end of the queue:\n%s", text)
			}
			keys.press(t, specialKey(tcell.KeyEnd))
			swapTo(t, runtime, dispatcher, append([]runner.ConfineRecord{jobs[1], jobs[0]}, jobs[2:]...))
			text := simulationTextOnUI(t, runtime, screen)
			if got := readHighlight(t, runtime); got.drawn != jobs[59].ScopeID || !strings.Contains(text, "job059") {
				t.Fatalf("a refresh moved the view from the selected last job (%+v):\n%s", got, text)
			}
		})
	}
}

// verifies: AIRA-434 E-4 — a refresh that gives the highlighted job another row
// does not scroll back to it once the wheel has taken it off the screen.
// Mutation: placeHighlight following the highlight always.
func TestRefreshKeepsAWheelScrollWhenTheHighlightedRowMoves(t *testing.T) {
	dispatcher := &swapListingDispatcher{}
	jobs := swapRecords("job", 60)
	listing := topTestListing(topTestFrame())
	listing.Queued = jobs
	dispatcher.set(t, listing)
	runtime, screen, keys := startSwapTop(t, dispatcher, 140, 40, "job000")
	x, y := onScreen(t, runtime, screen, "job003")
	for range 9 {
		keys.mouse(t, x, y, tcell.WheelDown)
	}
	offset := func() int {
		return onUIDraw(t, runtime, func() int { row, _ := runtime.tables[viewTop].GetOffset(); return row })
	}
	before := offset()
	swapTo(t, runtime, dispatcher, append([]runner.ConfineRecord{jobs[1], jobs[0]}, jobs[2:]...))
	offset() // draws the refreshed table
	if after := offset(); before == 0 || after != before {
		t.Fatalf("scrolled to %d, after the refresh %d", before, after)
	}
	if got := readHighlight(t, runtime); got.selected != jobs[0].ScopeID {
		t.Fatalf("selected %q, want %q", got.selected, jobs[0].ScopeID)
	}
}

// verifies: AIRA-434 E-2 — a render fills the active view's table only.
// Mutation: the loop over every view restored.
func TestOnlyTheActiveViewIsDrawn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	screen := tcell.NewSimulationScreen("UTF-8")
	runtime := newTUIRuntime(ctx, &tuiSmokeDispatcher{started: make(chan struct{})}, nil, daemon.WorktreeScope{}, nil, nil, nil, screen)
	for _, view := range []tuiView{viewTickets, viewLeases} {
		panel := runtime.state.Panels[view]
		panel.Model = panelModel{Headers: []string{"ID"}, Rows: []tableRow{{ID: "A", Cells: []string{"A"}}}}
		runtime.state.Panels[view] = panel
	}
	runtime.state.Active = viewLeases
	runtime.tables[viewTickets].SetCell(0, 0, tview.NewTableCell("sentinel"))
	runtime.render()
	if got := runtime.tables[viewTickets].GetCell(0, 0).Text; got != "sentinel" {
		t.Fatalf("the hidden tickets table was refilled: %q", got)
	}
	if got := runtime.tables[viewLeases].GetCell(1, 0).Text; got != "A" {
		t.Fatalf("the active table was not filled: %q", got)
	}
}

// verifies: AIRA-434 E-6 — queued rows show their place in the queue, and a
// queue longer than the listing says so before anything else about the queue, at
// 80 columns. Mutation: the note left at the end of the footer.
func TestTopQueuePlaceAndTruncationAreOnScreen(t *testing.T) {
	dispatcher := &swapListingDispatcher{}
	frame := topTestFrame()
	frame.Queued, frame.FreezePhase = 172, "idle"
	listing := topTestListing(frame)
	listing.Queued = swapRecords("job", 64)
	listing.SessionTiers = &[]runner.ConfineSessionTier{}
	dispatcher.set(t, listing)
	runtime, screen, _ := startSwapTop(t, dispatcher, 80, 45, "job011")
	text := simulationTextOnUI(t, runtime, screen)
	if !strings.Contains(text, "q12") || !strings.Contains(text, "showing 64 of 172 queued") {
		t.Fatalf("no q12 or no truncation note at 80 columns:\n%s", text)
	}
	footer := topFooter(listing)
	if !strings.HasPrefix(footer, "showing 64 of 172 queued |") || !strings.HasSuffix(footer, "at most 64 are listed") {
		t.Fatalf("footer=%q, want the count first and its explanation last", footer)
	}
}

// verifies: AIRA-434 E-8 — `:` and `x` do nothing in project-less `aira top`
// and still work in a project's TUI. Mutation: the guard dropped, or applied to
// both.
func TestProjectlessTopHasNoPaletteOrExecute(t *testing.T) {
	for _, projectless := range []bool{true, false} {
		state := newTUIState(8)
		state.Active, state.Projectless, state.CanExecute = viewTop, projectless, true
		for _, key := range ":x" {
			after, commands := onTUIKey(state, key, core.New(nil).DispatchDescriptors())
			if opened := after.PaletteOpen || after.ExecuteOpen; opened == projectless || len(commands) != 0 {
				t.Fatalf("projectless=%v key %c opened=%v commands=%v", projectless, key, opened, commands)
			}
		}
	}
}
