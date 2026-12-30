package main

import (
	"slices"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// The mouse in the TUI (AIRA-434). A position is looked up in what was last
// drawn, giving a mouseTarget; onTUIMouse decides what that means. A key hint or
// a view name is the key it names, so the mouse can do nothing the keyboard
// cannot. The wheel and an open dialog are left to the widgets.

type mouseState struct {
	Off bool
	// Clicked is the row last clicked: a double-click counts only on that row.
	Clicked string
	Drag    tierDrag
}

// tierDrag is a session of the Tiers view held with the button down. It names the
// session, not its row: the list is refreshed every second.
type tierDrag struct {
	Owner, Label string
	Line         int  // the screen line of the press
	Moving       bool // the pointer has left that line
	// Over is the band under the pointer at its last motion, "" outside them. The
	// screen names it and a release there sets it, though a refresh has since shifted
	// the rows.
	Over string
	Seen time.Time // the last report with the button down
}

// dragSilence is how long a drag lasts without a report. tmux keeps a release made
// outside the pane to itself, and the next press then reads as the button still
// held: only the time between the two tells them apart.
var dragSilence = 3 * time.Second

// mouseTarget is what is under the pointer; the zero value is nothing.
type mouseTarget struct {
	Line  int
	Key   rune // a view name or a key hint
	Row   int  // a table row, 1 for the first
	RowID string
	Band  string
	Sort  topSortMode // a sortable column's header
}

// topSortColumns are the Jobs headers that sort. `s` also has "waste", which has
// no column of its own.
var topSortColumns = map[string]topSortMode{
	"SLOT": topSortSlot, "AGE": topSortAge, "RESERVATION": topSortBooked, "RAM": topSortRAM, "CPU CORES": topSortCPU,
}

// onTUIMouse is one left-button action or, during a drag, one motion with the
// button held; a release is one where that motion ended (endedDrag has the others).
// A key other than 0 is one the caller then presses.
func onTUIMouse(state tuiState, target mouseTarget, action tview.MouseAction) (next tuiState, commands []tuiCmd, key rune) {
	state = cloneTUIState(state)
	drag := state.Mouse.Drag
	switch action {
	case tview.MouseLeftDown:
		state.Mouse.Drag = tierDrag{}
		if target.Key == 0 {
			state.TopKill = topKillArm{}
		}
		if target.Row == 0 {
			return state, nil, 0
		}
		switch state.Active {
		case viewTop:
			state = onTopHighlight(state, target.Row)
		case viewTiers:
			state = onTiersHighlight(state, target.Row)
			if row, ok := inlineSelectedRow(state.Panels[viewTiers], target.RowID); ok && target.RowID != "" {
				state.Mouse.Drag = tierDrag{Owner: row.ID, Label: row.Label, Line: target.Line, Over: row.Band, Seen: time.Now()}
			}
		}
	case tview.MouseMove:
		if drag.Owner != "" && (drag.Moving || target.Line != drag.Line) {
			state.Mouse.Drag.Moving, state.Mouse.Drag.Over = true, target.Band
		}
	case tview.MouseLeftUp:
		state.Mouse.Drag = tierDrag{}
		switch {
		case !drag.Moving:
		case drag.Over == "":
			state.Top.Notice = drag.Label + " was not moved"
		default:
			state, commands = moveSession(state, drag.Owner, drag.Over)
		}
	case tview.MouseLeftClick, tview.MouseLeftDoubleClick:
		again := action == tview.MouseLeftDoubleClick && target.RowID != "" && target.RowID == state.Mouse.Clicked
		state.Mouse.Clicked = target.RowID
		switch {
		case target.Key != 0:
			return state, nil, target.Key
		case again:
			return state, nil, keyEnter
		case target.Sort != "":
			state.Top.SortMode, state.Top.Notice = target.Sort, ""
			state, commands = refreshOrRebuildTop(state)
		}
	}
	return state, commands, 0
}

// dropDrag ends a drag without a move.
func dropDrag(state tuiState, why string) tuiState {
	if state.Mouse.Drag.Moving {
		state.Top.Notice = state.Mouse.Drag.Label + " was not moved: " + why
	}
	state.Mouse.Drag = tierDrag{}
	return state
}

// dropSilentDrag ends a drag that has had no report for dragSilence.
func dropSilentDrag(state tuiState) tuiState {
	if drag := state.Mouse.Drag; drag.Owner != "" && time.Since(drag.Seen) > dragSilence {
		return dropDrag(state, "the pointer was still for too long")
	}
	return state
}

// endedDrag is state after a report that ends the drag without a move, and
// otherwise state with the drag seen now. The buttons of the report decide, not
// tview's actions: tview loses the release of a report whose motion was handled
// here. A motion action without the button is a release at a new position.
func endedDrag(state tuiState, event *tcell.EventMouse, action tview.MouseAction) tuiState {
	state = dropSilentDrag(cloneTUIState(state))
	if state.Mouse.Drag.Owner == "" {
		return state
	}
	held := event.Buttons()&tcell.ButtonPrimary != 0
	inPlace := event.Buttons() == tcell.ButtonNone && action == tview.MouseLeftUp
	if state.Top.FilterInputOpen || !held && !inPlace {
		_, y := event.Position()
		state.Mouse.Drag.Moving = state.Mouse.Drag.Moving || y != state.Mouse.Drag.Line
		return dropDrag(state, "it was not released where the pointer last held it")
	}
	state.Mouse.Drag.Seen = time.Now()
	return state
}

// captureMouse sees every mouse action before the widgets do. A nil event is one
// handled here; tview then redraws, so an action that changes nothing is returned.
func (r *tuiRuntime) captureMouse(event *tcell.EventMouse, action tview.MouseAction) (*tcell.EventMouse, tview.MouseAction) {
	if event == nil || r.state.Mouse.Off || r.state.ShuttingDown {
		return nil, action
	}
	if !r.dashboardInFront() {
		r.state.Mouse.Drag = tierDrag{}
		if action == tview.MouseLeftDoubleClick {
			// tview calls any click soon after another one that, and its buttons and
			// lists do not know it.
			action = tview.MouseLeftClick
		}
		return event, action
	}
	if r.state.Mouse.Drag.Owner != "" {
		r.state = endedDrag(r.state, event, action)
		if r.state.Mouse.Drag.Owner == "" {
			r.render()
			return nil, action
		}
	}
	switch action {
	case tview.MouseMove:
		if r.state.Mouse.Drag.Owner == "" {
			return event, action
		}
	case tview.MouseLeftDown, tview.MouseLeftUp, tview.MouseLeftClick, tview.MouseLeftDoubleClick:
		// The filter line keeps the keyboard until Enter or Esc.
		if isTopView(r.state.Active) && r.state.Top.FilterInputOpen {
			return nil, action
		}
	default:
		return event, action
	}
	x, y := event.Position()
	target := r.mouseTargetAt(x, y)
	before := r.state.Mouse.Drag
	next, commands, key := onTUIMouse(r.state, target, action)
	r.state = next
	switch {
	case action == tview.MouseMove && next.Mouse.Drag == before:
		return event, action
	case action == tview.MouseLeftUp && !before.Moving:
		return event, action // a click follows
	}
	if action == tview.MouseLeftDown && target.Row > 0 {
		// The top views have it in their state already; the others take it from here.
		table := r.tables[r.state.Active]
		table.SetSelectable(true, false)
		r.placing = isTopView(r.state.Active)
		table.Select(target.Row, 0)
		r.placing = false
	}
	if key != 0 {
		r.pressKey(key)
		return nil, action
	}
	r.render()
	r.submitCommands(commands)
	return nil, action
}

func (r *tuiRuntime) dashboardInFront() bool {
	front, _ := r.outerPages.GetFrontPage()
	return front == dashboardPage
}

// mouseTargetAt looks a position up in the last drawn frame.
func (r *tuiRuntime) mouseTargetAt(x, y int) mouseTarget {
	target := mouseTarget{Line: y}
	hintAt := func(line *tview.TextView, hints []barHint) {
		left, top, _, _ := line.GetInnerRect()
		index := slices.IndexFunc(hints, func(hint barHint) bool {
			return y == top && x-left >= hint.Column && x-left < hint.Column+hint.Width
		})
		if index >= 0 {
			target.Key = hints[index].Key
		}
	}
	hintAt(r.tabs, r.tabHints)
	if isTopView(r.state.Active) {
		hintAt(r.topKeyLegend, r.legendHints)
	}
	table := r.tables[r.state.Active]
	if table == nil {
		return target
	}
	left, top, width, height := table.GetInnerRect()
	if x < left || x >= left+width || y < top || y >= top+height {
		return target
	}
	row, column := table.CellAt(x, y)
	rows := r.state.Panels[r.state.Active].Model.Rows
	switch {
	case row == 0 && r.state.Active == viewTop && column >= 0:
		target.Sort = topSortColumns[table.GetCell(0, column).Text]
	case row > 0:
		target.Row = row
		if isTopView(r.state.Active) && row <= len(rows) {
			target.RowID, target.Band = rows[row-1].ID, rows[row-1].Band
		}
	}
	return target
}

// dashboardFrame is the page under the dialogs. It takes no mouse events while a
// dialog is open: a click beside the dialog would give its table the keyboard.
type dashboardFrame struct {
	*tview.Flex
	inFront func() bool
}

func (d dashboardFrame) MouseHandler() func(tview.MouseAction, *tcell.EventMouse, func(tview.Primitive)) (bool, tview.Primitive) {
	if !d.inFront() {
		return func(tview.MouseAction, *tcell.EventMouse, func(tview.Primitive)) (bool, tview.Primitive) {
			return false, nil
		}
	}
	return d.Flex.MouseHandler()
}
