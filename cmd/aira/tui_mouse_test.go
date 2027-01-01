package main

// AIRA-434 stage 2c: the mouse in `aira top`.

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/runner"
	"aira/internal/testdeadline"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// verifies: AIRA-434 — onTUIMouse over every target and action, without a
// screen: what a click selects, sorts or presses; that a double-click counts only
// on the row clicked before; and that a drag is of the session pressed, starts
// only off the pressed line, and sends at most one request. Mutations: the
// double-click without the row check; a drag started by motion on the pressed
// line; a release off the bands moving to medium.
func TestTUIMouseTable(t *testing.T) {
	name := "deploy"
	list := tierList(map[string]string{ownerSpeed: "high"}, []runner.ConfineRecord{tierRecord("a", ownerDeploy, &name, nil, nil), tierRecord("b", ownerSpeed, nil, nil, nil)}, nil)
	fresh := func(view tuiView) tuiState {
		state := rebuildTopFromSnapshot(tiersTestState(list, nil), list)
		state.Active = view
		return state
	}
	rowAt := func(state tuiState, id string, line int) mouseTarget {
		row := rowIndexOf(state.Panels[state.Active].Model.Rows, id)
		return mouseTarget{Line: line, Row: row + 1, RowID: id, Band: state.Panels[state.Active].Model.Rows[row].Band}
	}
	const down, move, up, click, double = tview.MouseLeftDown, tview.MouseMove, tview.MouseLeftUp, tview.MouseLeftClick, tview.MouseLeftDoubleClick
	nothing := mouseTarget{Line: 50}
	high := mouseTarget{Line: 4, Row: 2, Band: "high"}
	jobB := tierRecord("b", ownerSpeed, nil, nil, nil).ScopeID
	type step struct {
		target mouseTarget
		action tview.MouseAction
	}
	for _, tc := range []struct {
		name  string
		view  tuiView
		steps func(tuiState) []step
		sent  string
		key   rune
		check func(tuiState) string
	}{
		{name: "press selects the job", view: viewTop, steps: func(s tuiState) []step { return []step{{rowAt(s, jobB, 9), down}} },
			check: func(s tuiState) string { return want("selected", s.Panels[viewTop].SelectedID, jobB) }},
		{name: "press off the rows keeps the selection", view: viewTop, steps: func(s tuiState) []step { return []step{{rowAt(s, jobB, 9), down}, {nothing, down}, {nothing, click}} },
			check: func(s tuiState) string { return want("selected", s.Panels[viewTop].SelectedID, jobB) }},
		{name: "header sorts", view: viewTop, steps: func(tuiState) []step { return []step{{mouseTarget{Header: 5}, click}} },
			check: func(s tuiState) string {
				return want("sort", topColumns[s.Top.Sort.Column].header+s.Top.Sort.marker(), "AGE ▼")
			}},
		{name: "a second click on it reverses", view: viewTop, steps: func(tuiState) []step {
			return []step{{mouseTarget{Header: 5}, click}, {mouseTarget{Header: 5}, double}}
		}, check: func(s tuiState) string {
			return want("sort", topColumns[s.Top.Sort.Column].header+s.Top.Sort.marker(), "AGE ▲")
		}},
		{name: "a hint is its key", view: viewTop, key: 'c', steps: func(tuiState) []step {
			return []step{{mouseTarget{Key: 'c'}, down}, {mouseTarget{Key: 'c'}, up}, {mouseTarget{Key: 'c'}, click}}
		}},
		{name: "a second quick click on a hint is the key again", view: viewTop, key: 'c', steps: func(tuiState) []step { return []step{{mouseTarget{Key: 'c'}, double}} }},
		{name: "double-click on one row is Enter", view: viewTiers, key: keyEnter, steps: func(s tuiState) []step {
			return []step{{rowAt(s, ownerDeploy, 9), click}, {rowAt(s, ownerDeploy, 9), double}}
		}},
		{name: "two quick clicks on two rows are not", view: viewTiers, steps: func(s tuiState) []step {
			return []step{{rowAt(s, ownerSpeed, 5), click}, {rowAt(s, ownerDeploy, 9), double}}
		}},
		{name: "a drag to a band sets its tier once", view: viewTiers, sent: ownerDeploy + " high", steps: func(s tuiState) []step {
			return []step{{rowAt(s, ownerDeploy, 9), down}, {high, move}, {high, up}, {high, up}, {high, click}}
		}},
		{name: "a release sets the tier last named, whatever a refresh put there", view: viewTiers, sent: ownerDeploy + " high", steps: func(s tuiState) []step {
			return []step{{rowAt(s, ownerDeploy, 9), down}, {high, move}, {mouseTarget{Line: 4, Row: 2, Band: "low"}, up}}
		}},
		{name: "a drag along the pressed line is no drag", view: viewTiers, steps: func(s tuiState) []step {
			other := rowAt(s, ownerSpeed, 9) // a refresh put another session there
			return []step{{rowAt(s, ownerDeploy, 9), down}, {other, move}, {other, up}}
		}},
		{name: "a release off the bands moves nothing", view: viewTiers, steps: func(s tuiState) []step {
			return []step{{rowAt(s, ownerDeploy, 9), down}, {high, move}, {nothing, move}, {nothing, up}}
		}, check: func(s tuiState) string { return want("notice", s.Top.Notice, "deploy was not moved") }},
		{name: "a release on its own band moves nothing", view: viewTiers, steps: func(s tuiState) []step {
			at := rowAt(s, ownerSpeed, 5)
			return []step{{at, down}, {high, move}, {high, up}}
		}, check: func(s tuiState) string { return want("notice", s.Top.Notice, "agy-00000002 is already high") }},
		{name: "a band header is not dragged", view: viewTiers, steps: func(s tuiState) []step {
			return []step{{high, down}, {mouseTarget{Line: 9, Row: 4, Band: "medium"}, move}, {mouseTarget{Line: 9, Row: 4, Band: "medium"}, up}}
		}},
		{name: "motion with nothing pressed", view: viewTiers, steps: func(tuiState) []step { return []step{{high, move}, {high, up}} }},
		{name: "a job is not dragged", view: viewTop, steps: func(s tuiState) []step { return []step{{rowAt(s, jobB, 9), down}, {high, move}, {high, up}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := fresh(tc.view)
			var sent []string
			var key rune
			for _, step := range tc.steps(state) {
				var commands []tuiCmd
				state, commands, key = onTUIMouse(state, step.target, step.action)
				if tier := sentTier(t, commands); tier != "" {
					sent = append(sent, tier)
				}
			}
			if got := strings.Join(sent, ","); got != tc.sent || key != tc.key || (tc.key == 0 && state.Mouse.Drag != (tierDrag{}) && tc.view == viewTiers) {
				t.Fatalf("sent %q key %q drag %+v, want %q and %q", got, key, state.Mouse.Drag, tc.sent, tc.key)
			}
			if tc.check != nil {
				if problem := tc.check(state); problem != "" {
					t.Fatal(problem)
				}
			}
		})
	}
	// Whatever takes the dragged session or the view away ends the drag.
	for name, end := range map[string]func(tuiState) tuiState{
		"Esc":         func(s tuiState) tuiState { s, _ = onTUIKey(s, keyEscape, nil); return s },
		"M":           func(s tuiState) tuiState { s, _ = onTUIKey(s, 'M', nil); return s },
		"view change": func(s tuiState) tuiState { s, _ = onTUIKey(s, '1', nil); return s },
		"session gone": func(s tuiState) tuiState {
			gone := tierList(nil, nil, nil)
			s.Top.lastSnapshot, s.Tiers.Recent = &gone, nil
			return rebuildTiers(s)
		},
	} {
		state := fresh(viewTiers)
		state, _, _ = onTUIMouse(state, rowAt(state, ownerDeploy, 9), down)
		state, _, _ = onTUIMouse(state, high, move)
		if !state.Mouse.Drag.Moving {
			t.Fatal("no drag to end")
		}
		state = end(state)
		state, commands, _ := onTUIMouse(state, high, up)
		if state.Mouse.Drag != (tierDrag{}) || len(commands) != 0 {
			t.Errorf("%s: drag %+v, %d commands", name, state.Mouse.Drag, len(commands))
		}
	}
}

func want(what, got, want string) string {
	if got != want {
		return fmt.Sprintf("%s %q, want %q", what, got, want)
	}
	return ""
}

// onScreen is where text is drawn, first occurrence from the top.
func onScreen(t *testing.T, runtime *tuiRuntime, screen tcell.SimulationScreen, text string) (x, y int) {
	t.Helper()
	at := onUI(t, runtime, func() [2]int {
		cells, width, height := screen.GetContents()
		runes := []rune(text)
		for y := range height {
			for x := 0; x+len(runes) <= width; x++ {
				match := 0
				for match < len(runes) && len(cells[y*width+x+match].Runes) > 0 && cells[y*width+x+match].Runes[0] == runes[match] {
					match++
				}
				if match == len(runes) {
					return [2]int{x, y}
				}
			}
		}
		return [2]int{-1, -1}
	})
	if at[0] < 0 {
		t.Fatalf("%q is not on the screen:\n%s", text, simulationTextOnUI(t, runtime, screen))
	}
	return at[0], at[1]
}

// clickOn clicks the text, outside the double-click interval of an earlier click.
func clickOn(t *testing.T, runtime *tuiRuntime, screen tcell.SimulationScreen, keys *keyTracker, text string) {
	t.Helper()
	x, y := onScreen(t, runtime, screen, text)
	keys.click(t, x+1, y)
}

func stateOf(t *testing.T, runtime *tuiRuntime) tuiState {
	t.Helper()
	return onUI(t, runtime, func() tuiState { return cloneTUIState(runtime.state) })
}

// verifies: AIRA-434 — in a long Jobs table on a real runtime: a click selects
// the job drawn there, before and after a scroll; the wheel scrolls and keeps the
// selected job; keys still reach the table after clicks elsewhere. Mutations: the
// scroll offset ignored; the wheel moving the selection; the press passed to the
// widget under it (the arrows then go to a text line).
func TestMouseSelectsAndScrollsJobs(t *testing.T) {
	dispatcher := &swapListingDispatcher{}
	listing := topTestListing(topTestFrame())
	listing.Queued = swapRecords("job", 60)
	dispatcher.set(t, listing)
	runtime, screen, keys := startSwapTop(t, dispatcher, 140, 40, "job000")
	clickOn(t, runtime, screen, keys, "job007")
	id := stateOf(t, runtime).Panels[viewTop].SelectedID
	if !strings.Contains(id, "job007") {
		t.Fatalf("a click on job007 selected %q", id)
	}
	x, y := onScreen(t, runtime, screen, "job007")
	for range 9 {
		keys.mouse(t, x, y, tcell.WheelDown)
	}
	onUIDraw(t, runtime, func() struct{} { runtime.render(); return struct{}{} })
	if text := simulationTextOnUI(t, runtime, screen); strings.Contains(text, "job007") || !strings.Contains(text, "job015") {
		t.Fatalf("the wheel did not scroll, or a refresh scrolled back:\n%s", text)
	}
	if now := stateOf(t, runtime).Panels[viewTop].SelectedID; now != id {
		t.Fatalf("the wheel moved the selection to %q", now)
	}
	clickOn(t, runtime, screen, keys, "job015")
	if now := stateOf(t, runtime).Panels[viewTop].SelectedID; !strings.Contains(now, "job015") {
		t.Fatalf("a click on job015 after scrolling selected %q", now)
	}
	clickOn(t, runtime, screen, keys, "System RAM")
	keys.press(t, specialKey(tcell.KeyDown))
	if now := stateOf(t, runtime).Panels[viewTop].SelectedID; !strings.Contains(now, "job016") {
		t.Fatalf("Down after a click on a panel: %q, want job016", now)
	}
}

// verifies: AIRA-434 — view names, key hints and column headers are clickable
// where they are drawn, before and after a resize; a hint is exactly its key, a
// kill still needing K twice and its dialog; a click beside an open dialog does
// nothing, its Cancel button works; `M` switches all of it off and on. Mutations:
// positions kept from before the resize; the dashboard taking clicks behind a
// dialog; `M` leaving clicks on.
func TestMouseOnTabsHintsHeadersAndDialogs(t *testing.T) {
	dispatcher := newTiersDispatcher()
	runtime, screen, keys := startTiers(t, dispatcher, 150, 40)
	for _, width := range []int{150, 110} {
		resizeBoardScreen(t, runtime, screen, width, 40)
		clickOn(t, runtime, screen, keys, "1:Jobs")
		waitForSimulationText(t, runtime, screen, "RESERVATION")
		for _, header := range []string{"AGE ▼", "AGE ▲", "CPU CORES ▼", "SESSION ▲", "SLOT ▲"} {
			clickOn(t, runtime, screen, keys, strings.TrimRight(header, " ▲▼"))
			waitForSimulationText(t, runtime, screen, header)
		}
		showCwd := stateOf(t, runtime).Top.ShowCwd
		clickOn(t, runtime, screen, keys, "c cmd/dir")
		if got := stateOf(t, runtime).Top.ShowCwd; got == showCwd {
			t.Fatalf("width %d: a click on the c hint did nothing", width)
		}
		open := stateOf(t, runtime).Top.InspectorOpen
		clickOn(t, runtime, screen, keys, "i inspect")
		if got := stateOf(t, runtime).Top.InspectorOpen; got == open {
			t.Fatalf("width %d: a click on the i hint did nothing", width)
		}
		clickOn(t, runtime, screen, keys, "2:Tiers")
		waitForSimulationText(t, runtime, screen, "HARNESS")
	}
	clickOn(t, runtime, screen, keys, "1:Jobs")
	clickOn(t, runtime, screen, keys, "build")
	before := stateOf(t, runtime).Panels[viewTop].SelectedID
	clickOn(t, runtime, screen, keys, "KK kill")
	if state := stateOf(t, runtime); state.TopKill.ScopeID == "" || state.PaletteOpen {
		t.Fatalf("one click on the K hint: armed %q, dialog %v", state.TopKill.ScopeID, state.PaletteOpen)
	}
	keys.press(t, runeKey('K'))
	waitForSimulationText(t, runtime, screen, "Cancel")
	keys.click(t, 1, 0)
	_, y := onScreen(t, runtime, screen, "test")
	keys.click(t, 3, y)
	if state := stateOf(t, runtime); state.Panels[viewTop].SelectedID != before || frontPage(t, runtime) == dashboardPage {
		t.Fatalf("a click beside the dialog: selected %q, front page %q", state.Panels[viewTop].SelectedID, frontPage(t, runtime))
	}
	clickOn(t, runtime, screen, keys, "Cancel")
	if page := frontPage(t, runtime); page != dashboardPage {
		t.Fatalf("a click on Cancel left %q open", page)
	}
	keys.press(t, runeKey('M'))
	was := stateOf(t, runtime)
	clickOn(t, runtime, screen, keys, "2:Tiers")
	clickOn(t, runtime, screen, keys, "test")
	if now := stateOf(t, runtime); now.Active != viewTop || now.Panels[viewTop].SelectedID != was.Panels[viewTop].SelectedID {
		t.Fatalf("with the mouse off: view %s, selected %q", now.Active, now.Panels[viewTop].SelectedID)
	}
	keys.press(t, runeKey('M'))
	clickOn(t, runtime, screen, keys, "2:Tiers")
	if now := stateOf(t, runtime); now.Active != viewTiers {
		t.Fatal("a second M did not switch the mouse back on")
	}
}

// verifies: AIRA-434 — drag and drop between bands on a real runtime: the band
// under the pointer and the footer say what a release would do, one release is one
// request; a refresh that puts another session under the pressed row does not
// change whose tier is set; a release outside, Esc, and a resize send nothing.
// So does a release whose report is the first at its position (tmux keeps one made
// outside the pane to itself), and a click after any of these is only a click.
// Mutations: the row looked up again at the release; the drag kept over a resize;
// the end of a drag taken from tview's actions, not from the report's buttons.
func TestMouseDragMovesASession(t *testing.T) {
	dispatcher := newTiersDispatcher()
	runtime, screen, keys := startTiers(t, dispatcher, 120, 24)
	grab := func(text string) {
		t.Helper()
		x, y := onScreen(t, runtime, screen, text)
		keys.mouse(t, x+1, y, tcell.ButtonPrimary)
	}
	over := func(text string) (int, int) {
		t.Helper()
		x, y := onScreen(t, runtime, screen, text)
		keys.mouse(t, x+5, y, tcell.ButtonPrimary)
		return x + 5, y
	}
	grab("deploy-main")
	x, y := over("-- HIGHEST")
	if text := simulationTextOnUI(t, runtime, screen); !strings.Contains(text, "move deploy-main -> highest: release to set it") {
		t.Fatalf("during the drag:\n%s", text)
	}
	if reversed := onUI(t, runtime, func() bool {
		cells, width, _ := screen.GetContents()
		_, _, attributes := cells[y*width+x].Style.Decompose()
		return attributes&tcell.AttrReverse != 0
	}); !reversed {
		t.Fatal("the band under the pointer is not highlighted")
	}
	// A new session takes the pressed row before the release.
	dispatcher.set(func(d *tiersDispatcher) {
		first := "aaa-first"
		d.list.Scopes = append([]runner.ConfineRecord{tierRecord("new", "newcomer", &first, nil, nil)}, d.list.Scopes...)
	})
	keys.press(t, runeKey('r'))
	waitForSimulationText(t, runtime, screen, "aaa-first")
	x, y = onScreen(t, runtime, screen, "-- HIGHEST")
	keys.mouse(t, x+5, y, tcell.ButtonNone)
	waitSent(t, runtime, dispatcher, ownerDeploy+" highest")

	sent := dispatcher.sentTiers()
	for name, end := range map[string]func(x, y int){
		"outside": func(int, int) { keys.mouse(t, 3, 23, tcell.ButtonPrimary); keys.mouse(t, 3, 23, tcell.ButtonNone) },
		// The release's own report is the first at its position, as when the pointer
		// comes back into a tmux pane.
		"outside, unannounced": func(int, int) { keys.mouse(t, 3, 23, tcell.ButtonNone) },
		"another band, unannounced": func(int, int) {
			x, y := onScreen(t, runtime, screen, "-- MEDIUM")
			keys.mouse(t, x+5, y, tcell.ButtonNone)
		},
		"one cell on in the same band": func(x, y int) { keys.mouse(t, x+1, y, tcell.ButtonNone) },
		"wheel in place":               func(x, y int) { keys.mouse(t, x, y, tcell.WheelDown); keys.mouse(t, x, y, tcell.ButtonNone) },
		"filter line opened, then in place": func(x, y int) {
			keys.press(t, runeKey('/'))
			keys.mouse(t, x, y, tcell.ButtonNone)
			keys.press(t, specialKey(tcell.KeyEscape))
		},
		"held again after a silence": func(x, y int) {
			silenceDrag(t, runtime, 2*dragSilence)
			keys.mouse(t, x+1, y, tcell.ButtonPrimary)
			keys.mouse(t, x+1, y, tcell.ButtonNone)
		},
		"released in place after a silence": func(x, y int) {
			silenceDrag(t, runtime, 2*dragSilence)
			keys.mouse(t, x, y, tcell.ButtonNone)
		},
		"Esc": func(x, y int) {
			keys.press(t, specialKey(tcell.KeyEscape))
			keys.mouse(t, x, y, tcell.ButtonNone)
		},
		"resize": func(x, y int) {
			resizeBoardScreen(t, runtime, screen, 118, 26)
			keys.mouse(t, x, y, tcell.ButtonNone)
			resizeBoardScreen(t, runtime, screen, 120, 24)
		},
	} {
		grab("aaa-first")
		x, y := over("-- LOW (")
		if !stateOf(t, runtime).Mouse.Drag.Moving {
			t.Fatalf("%s: no drag to end", name)
		}
		end(x, y)
		state := stateOf(t, runtime)
		if state.Mouse.Drag != (tierDrag{}) || dispatcher.sentTiers() != sent || !strings.HasPrefix(state.Top.Notice, "aaa-first was not moved") {
			t.Errorf("%s: drag %+v, sent %q, notice %q", name, state.Mouse.Drag, dispatcher.sentTiers(), state.Top.Notice)
		}
		// The next click, at a cell not reported before, is not this drag's release.
		clickOn(t, runtime, screen, keys, "- HIGH (")
		if got := dispatcher.sentTiers(); got != sent {
			t.Fatalf("%s: a click after it sent %q", name, got)
		}
	}
	// A click after all that is still a click.
	clickOn(t, runtime, screen, keys, "aaa-first")
	if got := stateOf(t, runtime).Panels[viewTiers].SelectedID; got != "newcomer" {
		t.Fatalf("selected %q", got)
	}
}

// A loaded box can take seconds between two reports of one drag.
func init() { dragSilence = time.Hour }

// silenceDrag makes the drag's last report that old.
func silenceDrag(t *testing.T, runtime *tuiRuntime, age time.Duration) {
	t.Helper()
	onUI(t, runtime, func() struct{} {
		runtime.state.Mouse.Drag.Seen = time.Now().Add(-age)
		return struct{}{}
	})
}

// verifies: AIRA-434 — a release tmux kept to itself, with no report before the
// next press: that press reads as the drag still held, so only the silence tells.
// The screen says the drag is over by itself, at a refresh, and the click on a band
// line then sends nothing. A drag whose pointer keeps moving lasts. Mutations: a
// drag that never ends without a report; the silence counted from the press.
func TestMouseDragEndsWithoutAReport(t *testing.T) {
	dispatcher := newTiersDispatcher()
	runtime, screen, keys := startTiers(t, dispatcher, 120, 24)
	x, y := onScreen(t, runtime, screen, "speed-sweep")
	keys.mouse(t, x+1, y, tcell.ButtonPrimary)
	silenceDrag(t, runtime, dragSilence*3/4)
	keys.mouse(t, 119, y+3, tcell.ButtonPrimary)
	if drag := stateOf(t, runtime).Mouse.Drag; !drag.Moving || time.Since(drag.Seen) > dragSilence/2 {
		t.Fatalf("after a motion with the button held: %+v", drag)
	}
	silenceDrag(t, runtime, 2*dragSilence)
	keys.press(t, runeKey('r'))
	waitForSimulationText(t, runtime, screen, "speed-sweep was not moved")
	clickOn(t, runtime, screen, keys, "- LOW (")
	if drag, sent := stateOf(t, runtime).Mouse.Drag, dispatcher.sentTiers(); drag != (tierDrag{}) || sent != "" {
		t.Fatalf("drag %+v, sent %q", drag, sent)
	}
}

// verifies: AIRA-442 — a press on a session held still past the silence ends with
// the same notice as a drag that moved. Mutation: the notice only after a motion.
func TestMousePressHeldStillEndsWithANotice(t *testing.T) {
	dispatcher := newTiersDispatcher()
	runtime, screen, keys := startTiers(t, dispatcher, 120, 24)
	x, y := onScreen(t, runtime, screen, "speed-sweep")
	keys.mouse(t, x+1, y, tcell.ButtonPrimary)
	silenceDrag(t, runtime, 2*dragSilence)
	keys.press(t, runeKey('r'))
	waitForSimulationText(t, runtime, screen, "speed-sweep was not moved")
	keys.mouse(t, x+1, y, tcell.ButtonNone)
	if drag, sent := stateOf(t, runtime).Mouse.Drag, dispatcher.sentTiers(); drag != (tierDrag{}) || sent != "" {
		t.Fatalf("drag %+v, sent %q", drag, sent)
	}
}

// verifies: AIRA-442 — a table report of a band header row leaves the highlight
// where it is. Mutation: the ID of any row taken.
func TestTiersHighlightIgnoresABandHeader(t *testing.T) {
	name := "one"
	state := tiersTestState(tierList(nil, []runner.ConfineRecord{tierRecord("job", ownerDeploy, &name, nil, nil)}, nil), nil)
	headers := 0
	for index, row := range state.Panels[viewTiers].Model.Rows {
		state = onTiersHighlight(state, index+1)
		if row.ID == "" {
			headers++
		}
		if got := state.Panels[viewTiers].SelectedID; got != ownerDeploy {
			t.Fatalf("row %d (%q): highlight on %q", index+1, row.Cells[0], got)
		}
	}
	if headers == 0 {
		t.Fatal("no band header row was tried")
	}
}

// verifies: AIRA-434 — when a refresh shifts the bands under a pointer that is
// still, the release sets the tier the footer names. Mutation: the release looking
// the band up again.
func TestMouseDropSetsTheTierOnScreen(t *testing.T) {
	dispatcher := newTiersDispatcher()
	runtime, screen, keys := startTiers(t, dispatcher, 120, 24)
	x, y := onScreen(t, runtime, screen, "speed-sweep")
	keys.mouse(t, x+1, y, tcell.ButtonPrimary)
	x, y = onScreen(t, runtime, screen, "-- MEDIUM")
	keys.mouse(t, x+5, y, tcell.ButtonPrimary)
	dispatcher.set(func(d *tiersDispatcher) { d.marks["another"] = "high" })
	keys.press(t, runeKey('r'))
	waitForSimulationText(t, runtime, screen, "-- HIGH (3)")
	if band := onUI(t, runtime, func() string { return runtime.mouseTargetAt(x+5, y).Band }); band != "high" {
		t.Fatalf("the refresh left %q under the pointer; the test needs another band there", band)
	}
	if text := simulationTextOnUI(t, runtime, screen); !strings.Contains(text, "move speed-sweep -> medium: release to set it") {
		t.Fatalf("after the refresh:\n%s", text)
	}
	keys.mouse(t, x+5, y, tcell.ButtonNone)
	waitSent(t, runtime, dispatcher, ownerSpeed+" medium")
}

// mouseModeScreen records whether the terminal was last asked to report the mouse.
type mouseModeScreen struct {
	tcell.SimulationScreen
	on atomic.Bool
}

func (s *mouseModeScreen) EnableMouse(flags ...tcell.MouseFlags) {
	s.on.Store(true)
	s.SimulationScreen.EnableMouse(flags...)
}

func (s *mouseModeScreen) DisableMouse() {
	s.on.Store(false)
	s.SimulationScreen.DisableMouse()
}

// verifies: AIRA-434 — `M` stops the terminal's mouse reporting, so its own text
// selection works again, and a second `M` starts it. Mutation: `M` only ignoring
// the events.
func TestMTurnsTheTerminalsMouseReportingOff(t *testing.T) {
	screen := &mouseModeScreen{SimulationScreen: tcell.NewSimulationScreen("UTF-8")}
	_, _, keys := startSwapTopOn(t, screen, newTiersDispatcher(), 120, 24, "2:Tiers")
	for press, want := range []bool{true, false, true} {
		if press > 0 {
			keys.press(t, runeKey('M'))
		}
		if got := screen.on.Load(); got != want {
			t.Fatalf("after %d presses of M the terminal reports the mouse: %v, want %v", press, got, want)
		}
	}
}

// verifies: AIRA-434 — a double-click on a session shows its jobs, as Enter does.
func TestMouseDoubleClickIsEnter(t *testing.T) {
	runtime, screen, keys := startTiers(t, newTiersDispatcher(), 120, 40)
	x, y := onScreen(t, runtime, screen, "speed-sweep")
	// A loaded box can take longer than the double-click interval between the two.
	testdeadline.Eventually(t, testdeadline.Wait(10*time.Second), func() bool {
		keys.click(t, x, y)
		keys.click(t, x, y)
		return stateOf(t, runtime).Active == viewTop
	}, "a double-click never opened the Jobs view")
	if got := stateOf(t, runtime).Top.Only; !got.ByOwner || got.ByRepo || got.Owner != ownerSpeed {
		t.Fatalf("limited to %+v", got)
	}
}
