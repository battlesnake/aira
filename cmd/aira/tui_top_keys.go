package main

import (
	"cmp"
	"slices"
	"strings"

	"aira/internal/core"

	"github.com/rivo/tview"
)

// topKey is one key of an `aira top` view (AIRA-434). The table of a view is
// what the keyboard, the key bar and the mouse act on: a key that is not in it
// does nothing there.
type topKey struct {
	Key rune
	// Hint is the key bar's text, "" for a key it does not show. Legend puts it on
	// the second line; Drop is how soon a narrow terminal loses it (highest first,
	// 0 never).
	Hint   string
	Legend bool
	Drop   int
	// Sends marks a key that starts a request: while one is on its way the key is
	// refused with a notice, never silently ignored.
	Sends bool
	Do    func(tuiState, []core.DispatchDescriptor) (tuiState, []tuiCmd)
}

const (
	keyEnter  = '\r'
	keyEscape = '\x1b'
	keyTab    = '\t'
)

func isTopView(view tuiView) bool { return view == viewTop || slices.Contains(topOnlyViews, view) }

func topKeys(state tuiState) []topKey {
	var keys []topKey
	switch state.Active {
	case viewTiers:
		keys = tierKeys()
	case viewAlloc:
		keys = allocKeys()
	case viewStats:
		keys = statsKeys()
	default:
		keys = jobKeys()
		if slices.Contains(tuiViews(state), viewAlloc) {
			keys = append(keys, topKey{Key: 'S', Hint: "S by session", Legend: true, Drop: 1, Do: func(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
				state.Alloc.BySession = true
				return onTUIActivate(state, viewAlloc)
			}})
		}
	}
	if state.Active != viewStats {
		keys = append(keys,
			topKey{Key: '/', Hint: "/ filter", Legend: true, Do: onTopFilterOpen},
			topKey{Key: 'i', Hint: "i inspect", Legend: true, Do: onTopInspectKey})
	}
	mouse := "M mouse off (Shift-drag selects text)"
	if state.Mouse.Off {
		mouse = "M mouse on"
	}
	keys = append(keys,
		topKey{Key: ' ', Hint: "Space pause", Legend: true, Do: onTopPauseKey},
		topKey{Key: 'M', Hint: mouse, Legend: true, Drop: 1, Do: onMouseKey},
		topKey{Key: 'r', Hint: "r refresh", Drop: 3, Do: onRefreshKey},
		topKey{Key: keyTab, Do: onNextViewKey},
	)
	for index := range tuiViews(state) {
		key := rune('1' + index)
		keys = append(keys, topKey{Key: key, Do: func(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
			return onViewDigit(state, key)
		}})
	}
	if !state.Projectless {
		keys = append(keys, topKey{Key: ':', Hint: ": palette", Do: onPaletteKey})
		execute := topKey{Key: 'x', Do: onExecuteKey}
		if state.CanExecute {
			execute.Hint = "x execute"
		}
		keys = append(keys, execute)
	}
	return append(keys, topKey{Key: 'q', Hint: "q quit", Do: onQuitKey})
}

func jobKeys() []topKey {
	return []topKey{
		{Key: 'K', Hint: "KK kill", Sends: true, Do: onSelectedJob(func(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
			return onTopKillKey(state)
		})},
		{Key: 'f', Hint: "f front", Sends: true, Do: onSelectedJob(inlineTopKey('f'))},
		{Key: 'e', Hint: "e lower reserve", Sends: true, Do: onSelectedJob(inlineTopKey('e'))},
		{Key: 't', Hint: "t tier", Drop: 2, Sends: true, Do: onSelectedJob(inlineTopKey('t'))},
		{Key: 'c', Hint: "c cmd/dir", Drop: 1, Do: func(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
			state.Top.ShowCwd = !state.Top.ShowCwd
			return refreshOrRebuildTop(state)
		}},
		{Key: 'w', Hint: "w pools", Legend: true, Do: func(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
			state.Top.ExpandAllWorkers = !state.Top.ExpandAllWorkers
			state.Top.ExpandedPools = nil
			return refreshOrRebuildTop(state)
		}},
		{Key: '<', Hint: "< sort left", Legend: true, Do: topSortKey(-1)},
		{Key: '>', Hint: "> sort right", Legend: true, Do: topSortKey(+1)},
		{Key: 'l', Hint: "l logs", Legend: true, Do: func(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
			state.Top.LogTailOpen = !state.Top.LogTailOpen
			state.Top.LogTailScopeID, state.Top.LogTailText = "", ""
			if state.Top.LogTailOpen {
				state.Top.InspectorOpen = false
				state.Top.LogTailScopeID = state.Panels[viewTop].SelectedID
			}
			return state, nil
		}},
		{Key: keyEnter, Do: onTopEnter},
		{Key: keyEscape, Do: escapeKey(func(state tuiState) (tuiState, []tuiCmd) {
			if state.Top.Only == (topLimit{}) {
				return state, nil
			}
			state.Top.Only = topLimit{}
			return refreshOrRebuildTop(state)
		})},
	}
}

// onTopKey runs one key of the active top view.
func onTopKey(state tuiState, key rune, descriptors []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	if state.PaletteOpen || state.ExecuteOpen || state.Top.FilterInputOpen {
		return state, nil
	}
	if key == '\n' {
		key = keyEnter
	}
	if key != 'K' {
		state.TopKill = topKillArm{}
	}
	state.Top.Notice = ""
	keys := topKeys(state)
	index := slices.IndexFunc(keys, func(entry topKey) bool { return entry.Key == key })
	if index < 0 {
		return state, nil
	}
	if keys[index].Sends && state.PaletteDispatching {
		return refuseWhileSending(state), nil
	}
	return keys[index].Do(state, descriptors)
}

// refuseWhileSending says that a request was not sent because an earlier one is
// still on its way.
func refuseWhileSending(state tuiState) tuiState {
	state.Top.Notice = "still sending " + cmp.Or(state.Tiers.Sending, "the last "+state.PaletteDispatchedVerb) + "; press again"
	return state
}

// onSelectedJob refuses a job's action while no job is highlighted.
func onSelectedJob(do func(tuiState, []core.DispatchDescriptor) (tuiState, []tuiCmd)) func(tuiState, []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	return func(state tuiState, descriptors []core.DispatchDescriptor) (tuiState, []tuiCmd) {
		if state.Panels[viewTop].SelectedID != "" {
			return do(state, descriptors)
		}
		state.Top.Notice = "no job is selected: pick one with the arrow keys"
		if state.Top.SelectionLost {
			state.Top.Notice = "the selected job is no longer listed: pick another with the arrow keys"
		}
		return state, nil
	}
}

func inlineTopKey(key rune) func(tuiState, []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	return func(state tuiState, descriptors []core.DispatchDescriptor) (tuiState, []tuiCmd) {
		action, _ := inlineActionFor(state.Active, key)
		return onInlineActionStart(state, action, descriptors)
	}
}

func topSortKey(delta int) func(tuiState, []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	return func(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
		state.Top.Sort = state.Top.Sort.step(delta)
		return refreshOrRebuildTop(state)
	}
}

// escapeKey clears the view's filter, if there is one, else does what Esc means
// there.
func escapeKey(otherwise func(tuiState) (tuiState, []tuiCmd)) func(tuiState, []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	return func(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
		if state.Mouse.Drag.Owner == "" && *viewFilter(&state) != "" {
			return onTopFilterSet(state, ""), nil
		}
		return otherwise(state)
	}
}

func onTopEnter(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	panel := state.Panels[viewTop]
	row, ok := inlineSelectedRow(panel, panel.SelectedID)
	if !ok || !row.IsPoolHeader {
		return state, nil
	}
	poolID := row.PoolParentID
	if poolID == "" {
		poolID = row.ID
	}
	return onTopTogglePool(state, poolID), nil
}

func onTopFilterOpen(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	state.Top.FilterInputOpen = true
	return state, nil
}

func onTopPauseKey(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	return onTopTogglePause(state)
}

func onTopInspectKey(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	state.Top.InspectorOpen = !state.Top.InspectorOpen
	if state.Top.InspectorOpen {
		state.Top.LogTailOpen = false
	}
	return state, nil
}

func onMouseKey(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	state.Mouse = mouseState{Off: !state.Mouse.Off}
	return state, nil
}

func onRefreshKey(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	if !isTopView(state.Active) {
		return requestPanelRefresh(state, state.Active)
	}
	if state.Top.Paused {
		state.Top.manualRefresh = true
	}
	state, commands := requestPanelRefresh(state, viewTop)
	var history []tuiCmd
	switch state.Active {
	case viewTiers:
		state, history = requestPanelRefresh(state, viewTiers)
	case viewStats:
		state, history = requestTrends(state)
	}
	return state, append(commands, history...)
}

func onPaletteKey(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	state.PaletteOpen = true
	return state, nil
}

func onExecuteKey(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	if state.PaletteOpen || state.PaletteDispatching || state.ExecuteRunning {
		return state, nil
	}
	return onExecuteOpen(state), nil
}

func onQuitKey(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	state.ShuttingDown = true
	return state, []tuiCmd{{Kind: cmdQuit}}
}

func onNextViewKey(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	views := tuiViews(state)
	return onTUIActivate(state, views[(slices.Index(views, state.Active)+1)%len(views)])
}

func onViewDigit(state tuiState, key rune) (tuiState, []tuiCmd) {
	if index, views := int(key-'1'), tuiViews(state); index >= 0 && index < len(views) {
		return onTUIActivate(state, views[index])
	}
	return state, nil
}

// barHint is one item of a key bar line: where it is drawn and the key it names.
type barHint struct {
	Column, Width int
	Key           rune
}

// topKeyBar lays out one line of key hints that starts at column, dropping the
// least needed ones until it fits width.
func topKeyBar(keys []topKey, legend bool, separator string, column, width int) (string, []barHint) {
	var shown []topKey
	for _, key := range keys {
		if key.Hint != "" && key.Legend == legend {
			shown = append(shown, key)
		}
	}
	for {
		var line strings.Builder
		hints := make([]barHint, 0, len(shown))
		at, drop := column, -1
		for index, key := range shown {
			if index > 0 {
				line.WriteString(separator)
				at += tview.TaggedStringWidth(separator)
			}
			line.WriteString(key.Hint)
			hints = append(hints, barHint{Column: at, Width: len(key.Hint), Key: key.Key})
			at += len(key.Hint)
			if key.Drop > 0 && (drop < 0 || key.Drop > shown[drop].Drop) {
				drop = index
			}
		}
		if at <= width || drop < 0 {
			return line.String(), hints
		}
		shown = slices.Delete(shown, drop, drop+1)
	}
}
