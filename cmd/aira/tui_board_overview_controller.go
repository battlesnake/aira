package main

import (
	"slices"

	"aira/internal/daemon"
	"aira/internal/runner"
)

type overviewState struct {
	Cards     []overviewCard
	Data      map[string]overviewCardData
	Groups    []overviewGroup
	Jobs      []boardSessionRow
	Selected  int
	Search    overviewSearchState
	HasData   bool
	Stale     bool
	ErrorCode string
	Chosen    *daemon.WorktreeScope
}

type overviewSearchState struct {
	Active bool
	Query  string
}

func newOverviewState() *overviewState {
	return &overviewState{Data: map[string]overviewCardData{}}
}

func cloneOverviewState(source *overviewState) *overviewState {
	if source == nil {
		return nil
	}
	clone := *source
	clone.Cards = slices.Clone(source.Cards)
	clone.Groups = slices.Clone(source.Groups)
	clone.Jobs = slices.Clone(source.Jobs)
	clone.Data = cloneMapNonNil(source.Data)
	if source.Chosen != nil {
		chosen := *source.Chosen
		clone.Chosen = &chosen
	}
	return &clone
}

func overviewVisibleCards(state overviewState) []overviewCard {
	if !state.Search.Active || state.Search.Query == "" {
		return state.Cards
	}
	visible := make([]overviewCard, 0, len(state.Cards))
	for _, card := range state.Cards {
		if overviewMatches(card, state.Search.Query) {
			visible = append(visible, card)
		}
	}
	return visible
}

func overviewApplyList(state overviewState, data overviewListData) overviewState {
	cards := buildOverviewCards(data)
	state.Cards, state.Groups = cards, data.Groups
	state.HasData, state.Stale, state.ErrorCode = true, false, ""
	live := make(map[string]bool, len(cards))
	for _, card := range cards {
		live[card.ProjectID] = true
	}
	for id := range state.Data {
		if !live[id] {
			delete(state.Data, id)
		}
	}
	state.Jobs = overviewJobsRows(data.Confine, data.ConfineCode, overviewOwnerProject(cards, data.Groups))
	state.Selected = clampIndex(state.Selected, len(overviewVisibleCards(state)))
	return state
}

func overviewApplyJobs(state overviewState, confine *runner.ConfineListResult, confineCode string) overviewState {
	state.Jobs = overviewJobsRows(confine, confineCode, overviewOwnerProject(state.Cards, state.Groups))
	return state
}

func overviewApplyCard(state overviewState, root string, result *overviewCardResult) overviewState {
	projectID, ok := overviewProjectForRoot(state.Cards, root)
	if !ok {
		return state
	}
	data := overviewCardData{Loaded: true}
	switch {
	case result == nil:
		data.Code = tuiDecodeError
	case result.Code == "E_NOT_ADOPTED":
		data.Ejected = true
	case result.Code != "":
		data.Code = result.Code
	case result.ProjectID != "" && result.ProjectID != projectID:
		data.Code = overviewIdentityMismatchCode
	default:
		data.Distribution, data.Total, data.Stale = result.Distribution, result.Total, result.Stale
		if result.LeaseCode == "E_NOT_ADOPTED" {
			data.Ejected = true
		} else if result.LeaseCode != "" {
			data.LeaseCode = result.LeaseCode
		} else {
			data.LeaseCount, data.LeaseKnown = result.LeaseCount, true
		}
	}
	if state.Data == nil {
		state.Data = map[string]overviewCardData{}
	}
	state.Data[projectID] = data
	return state
}

func overviewApplyError(state overviewState, code string) overviewState {
	state.Stale, state.ErrorCode = true, code
	return state
}

func overviewSelectedCard(state overviewState) (overviewCard, bool) {
	visible := overviewVisibleCards(state)
	if state.Selected < 0 || state.Selected >= len(visible) {
		return overviewCard{}, false
	}
	return visible[state.Selected], true
}

func overviewCardNeedsFetch(state overviewState, card overviewCard) bool {
	if card.State != "available" || !card.HasScope {
		return false
	}
	_, present := state.Data[card.ProjectID]
	return !present
}

type overviewAction int

const (
	overviewActNone overviewAction = iota
	overviewActUp
	overviewActDown
	overviewActOpen
	overviewActRefresh
	overviewActQuit
	overviewActClearSearch
)

func onOverviewAction(state tuiState, action overviewAction) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if state.Overview == nil {
		return state, nil
	}
	switch action {
	case overviewActQuit:
		state.ShuttingDown = true
		return state, []tuiCmd{{Kind: cmdQuit}}
	case overviewActRefresh:
		return overviewRefreshAll(state)
	case overviewActClearSearch:
		state.Overview.Search, state.Overview.Selected = overviewSearchState{}, 0
		return state, nil
	case overviewActUp:
		*state.Overview = overviewMove(*state.Overview, -1)
	case overviewActDown:
		*state.Overview = overviewMove(*state.Overview, +1)
	case overviewActOpen:
		card, ok := overviewSelectedCard(*state.Overview)
		if !ok || card.State != "available" || !card.HasScope {
			return state, nil
		}
		if data, present := state.Overview.Data[card.ProjectID]; present && data.Ejected {
			return state, nil
		}
		scope := card.Scope
		state.Overview.Chosen, state.ShuttingDown = &scope, true
		return state, []tuiCmd{{Kind: cmdQuit}}
	}
	return overviewLazyFetchFocused(state)
}

func overviewMove(state overviewState, delta int) overviewState {
	state.Selected = clampIndex(state.Selected+delta, len(overviewVisibleCards(state)))
	return state
}

func overviewLazyFetchFocused(state tuiState) (tuiState, []tuiCmd) {
	card, ok := overviewSelectedCard(*state.Overview)
	if !ok || !overviewCardNeedsFetch(*state.Overview, card) {
		return state, nil
	}
	return requestPanelRefresh(state, overviewCardView(card.CanonicalRoot))
}

func overviewRefreshFocusedCard(state tuiState) (tuiState, []tuiCmd) {
	card, ok := overviewSelectedCard(*state.Overview)
	if !ok || card.State != "available" || !card.HasScope {
		return state, nil
	}
	return requestPanelRefresh(state, overviewCardView(card.CanonicalRoot))
}

func overviewRefreshAll(state tuiState) (tuiState, []tuiCmd) {
	var commands []tuiCmd
	for _, view := range []tuiView{viewOverview, viewOverviewJobs} {
		var cmds []tuiCmd
		state, cmds = requestPanelRefresh(state, view)
		commands = append(commands, cmds...)
	}
	for _, card := range state.Overview.Cards {
		if card.State != "available" || !card.HasScope {
			continue
		}
		if _, present := state.Overview.Data[card.ProjectID]; !present {
			continue
		}
		var cmds []tuiCmd
		state, cmds = requestPanelRefresh(state, overviewCardView(card.CanonicalRoot))
		commands = append(commands, cmds...)
	}
	return state, commands
}

func onOverviewSearchSubmit(state tuiState, query string) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if state.Overview == nil {
		return state, nil
	}
	state.Overview.Search = overviewSearchState{Active: query != "", Query: query}
	state.Overview.Selected = clampIndex(0, len(overviewVisibleCards(*state.Overview)))
	return overviewLazyFetchFocused(state)
}

func onOverviewSearchOpen(state tuiState) tuiState {
	state = cloneTUIState(state)
	if state.Overview != nil {
		state.Overview.Search = overviewSearchState{Active: true}
	}
	return state
}
