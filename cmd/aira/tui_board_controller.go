package main

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	boardColMinWidth  = 20
	boardCardPageStep = 10
	boardCardEndIndex = int(^uint(0) >> 1)
)

type boardSearchResult struct {
	ID      string
	Snippet string
}

type boardSearchState struct {
	Active     bool
	Query      string
	Pending    bool
	State      string
	Truncated  bool
	Results    []boardSearchResult
	ResultIdx  int
	MatchIDs   map[string]bool
	ContentIDs map[string]bool
}

type boardDetailState struct {
	ID    string
	Model boardDetailModel
	State string
	Armed bool
}

type boardState struct {
	Model      boardModel
	HasData    bool
	Stale      bool
	ErrorCode  string
	WatchError string
	FocusedCol int
	Selected   []int
	Search     boardSearchState
	ToOverview bool
	FullWidth  bool
	Detail     boardDetailState
	Expanded   bool
	Humanize   boardHumanizeState
}

func newBoardState() *boardState {
	return &boardState{Search: boardSearchState{MatchIDs: map[string]bool{}}}
}

func cloneMapNonNil[K comparable, V any](src map[K]V) map[K]V {
	if len(src) == 0 {
		return make(map[K]V)
	}
	return maps.Clone(src)
}

func cloneBoardState(source *boardState) *boardState {
	if source == nil {
		return nil
	}
	clone := *source
	clone.Selected = slices.Clone(source.Selected)
	clone.Model.Columns = slices.Clone(source.Model.Columns)
	for i := range clone.Model.Columns {
		clone.Model.Columns[i].Cards = slices.Clone(source.Model.Columns[i].Cards)
	}
	clone.Model.Sessions = slices.Clone(source.Model.Sessions)
	clone.Model.Warnings = slices.Clone(source.Model.Warnings)
	clone.Search.Results = slices.Clone(source.Search.Results)
	clone.Search.MatchIDs = cloneMapNonNil(source.Search.MatchIDs)
	clone.Search.ContentIDs = cloneMapNonNil(source.Search.ContentIDs)
	clone.Detail.Model.Relations = slices.Clone(source.Detail.Model.Relations)
	return &clone
}

func ensureBoardSelected(state *boardState) {
	if len(state.Selected) != len(state.Model.Columns) {
		next := make([]int, len(state.Model.Columns))
		copy(next, state.Selected)
		state.Selected = next
	}
}

func boardApplyModel(state boardState, model boardModel) boardState {
	state.Model, state.HasData, state.Stale, state.ErrorCode = model, true, false, ""
	ensureBoardSelected(&state)
	for i := range state.Selected {
		state.Selected[i] = clampIndex(state.Selected[i], len(model.Columns[i].Cards))
	}
	state.FocusedCol = clampIndex(state.FocusedCol, len(model.Columns))
	if state.Search.Active {
		state = boardRecomputeSearchMatches(state)
	}
	return state
}

func boardRecomputeSearchMatches(state boardState) boardState {
	if !state.Search.Active || state.Search.Query == "" {
		return state
	}
	client := boardClientSearch(boardState{Model: state.Model}, state.Search.Query).Search
	merged := slices.Clone(client.Results)
	matchIDs := make(map[string]bool, len(client.Results))
	for _, result := range client.Results {
		matchIDs[result.ID] = true
	}
	for _, result := range state.Search.Results {
		if state.Search.ContentIDs[result.ID] && !matchIDs[result.ID] {
			matchIDs[result.ID] = true
			merged = append(merged, result)
		}
	}
	state.Search.Results = merged
	state.Search.MatchIDs = matchIDs
	state.Search.ResultIdx = clampIndex(state.Search.ResultIdx, len(merged))
	return state
}

func boardApplyError(state boardState, code string) boardState {
	state.Stale, state.ErrorCode = true, code
	return state
}

func clampIndex(index, length int) int {
	if length <= 0 {
		return 0
	}
	return min(max(index, 0), length-1)
}

func boardMoveColumn(state boardState, delta int) boardState {
	if len(state.Model.Columns) == 0 {
		return state
	}
	state.FocusedCol = clampIndex(state.FocusedCol+delta, len(state.Model.Columns))
	return state
}

func boardMoveCard(state boardState, delta int) boardState {
	if len(state.Model.Columns) == 0 {
		return state
	}
	ensureBoardSelected(&state)
	return boardJumpCard(state, state.Selected[state.FocusedCol]+delta)
}

func boardJumpCard(state boardState, index int) boardState {
	if len(state.Model.Columns) == 0 {
		return state
	}
	ensureBoardSelected(&state)
	state.Selected[state.FocusedCol] = clampIndex(index, len(state.Model.Columns[state.FocusedCol].Cards))
	return state
}

func boardVisibleColumns(width, focus, count int) (start, end int) {
	if count <= 0 {
		return 0, 0
	}
	fit := min(max(width/boardColMinWidth, 1), count)
	focus = clampIndex(focus, count)
	start = min(max(focus-fit+1, 0), count-fit, focus)
	return start, start + fit
}

func boardStripWindow(width, focus, count int, fullWidth bool) (start, end int) {
	if count <= 0 {
		return 0, 0
	}
	if fullWidth {
		focus = clampIndex(focus, count)
		return focus, focus + 1
	}
	return boardVisibleColumns(width, focus, count)
}

func boardSelectedCard(state boardState) (boardCard, bool) {
	if len(state.Model.Columns) == 0 || state.FocusedCol < 0 || state.FocusedCol >= len(state.Model.Columns) || state.FocusedCol >= len(state.Selected) {
		return boardCard{}, false
	}
	cards := state.Model.Columns[state.FocusedCol].Cards
	row := state.Selected[state.FocusedCol]
	if row < 0 || row >= len(cards) {
		return boardCard{}, false
	}
	return cards[row], true
}

func boardSelectedCardID(state boardState) string {
	if card, ok := boardSelectedCard(state); ok {
		return card.ID
	}
	return ""
}

var boardIDPattern = regexp.MustCompile(`^([0-9]+|[A-Za-z][A-Za-z0-9]*(-[A-Za-z][A-Za-z0-9]*)*-[0-9]+)$`)

func boardIDShaped(query string) bool {
	return boardIDPattern.MatchString(strings.TrimSpace(query))
}

func boardGrepPhrase(query string) string {
	return `"` + strings.ReplaceAll(query, `"`, `""`) + `"`
}

func boardClientSearch(state boardState, query string) boardState {
	needle := strings.ToLower(strings.TrimSpace(query))
	results := make([]boardSearchResult, 0)
	seen := map[string]bool{}
	for _, column := range state.Model.Columns {
		for _, card := range column.Cards {
			if card.ID == "" || seen[card.ID] {
				continue
			}
			if strings.Contains(strings.ToLower(card.ID), needle) || strings.Contains(strings.ToLower(card.Title), needle) {
				seen[card.ID] = true
				results = append(results, boardSearchResult{ID: card.ID, Snippet: boardEscapeTruncate(card.Title)})
			}
		}
	}
	state.Search = boardSearchState{Active: true, Query: query, Results: results, MatchIDs: seen, ContentIDs: map[string]bool{}}
	return state
}

func boardFinalizeState(state boardState) boardState {
	if len(state.Search.Results) == 0 {
		state.Search.State = "no-matches"
	} else {
		state.Search.State = "ok"
	}
	return state
}

func boardMergeGrep(state boardState, fetch boardSearchFetch) boardState {
	state.Search.Pending, state.Search.Truncated = false, fetch.Truncated
	state.Search.MatchIDs = cloneMapNonNil(state.Search.MatchIDs)
	state.Search.ContentIDs = cloneMapNonNil(state.Search.ContentIDs)
	for _, row := range fetch.Rows {
		id := textCell(row["id"])
		if id == "" {
			continue
		}
		state.Search.ContentIDs[id] = true
		if !state.Search.MatchIDs[id] {
			state.Search.MatchIDs[id] = true
			state.Search.Results = append(state.Search.Results, boardSearchResult{
				ID: id, Snippet: boardEscapeTruncate(textCell(row["snippet"])),
			})
		}
	}
	if fetch.Code != "" {
		state.Search.State = "unevaluated:" + fetch.Code
		return state
	}
	if fetch.Unevaluated {
		state.Search.State = "unevaluated:E_INDEX_UNEVALUATED"
		return state
	}
	return boardFinalizeState(state)
}

func onBoardGetResult(state tuiState, fetch boardGetFetch) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if state.Board == nil || !state.Board.Search.Active || state.Board.Search.Query != fetch.Query {
		return state, nil
	}
	search := &state.Board.Search
	search.Pending = false
	if !fetch.Found {
		search.State = "not-found"
		return state, nil
	}
	search.MatchIDs = cloneMapNonNil(search.MatchIDs)
	search.ContentIDs = cloneMapNonNil(search.ContentIDs)
	search.ContentIDs[fetch.Query] = true
	if !search.MatchIDs[fetch.Query] {
		search.MatchIDs[fetch.Query] = true
		search.Results = append(search.Results, boardSearchResult{ID: fetch.Query, Snippet: boardEscapeTruncate(fetch.Title)})
	}
	*state.Board = boardFinalizeState(*state.Board)
	return state, nil
}

func boardSearchLabel(search boardSearchState) string {
	if !search.Active || search.Query == "" {
		return ""
	}
	if search.Pending {
		return "searching…"
	}
	if strings.HasPrefix(search.State, "unevaluated:") {
		return "search unevaluated: " + strings.TrimPrefix(search.State, "unevaluated:")
	}
	if search.State == "no-matches" {
		return "no matches"
	}
	if search.State == "not-found" {
		return "not found"
	}
	if search.Truncated {
		return strconv.Itoa(len(search.Results)) + "+ matches (truncated)"
	}
	suffix := "es"
	if len(search.Results) == 1 {
		suffix = ""
	}
	return strconv.Itoa(len(search.Results)) + " match" + suffix
}

type boardAction int

const (
	boardActNone boardAction = iota
	boardActColLeft
	boardActColRight
	boardActCardUp
	boardActCardDown
	boardActExpand
	boardActBack
	boardActRefresh
	boardActQuit
	boardActToOverview
	boardActFullWidth
	boardActCardFirst
	boardActCardLast
	boardActCardPageUp
	boardActCardPageDown
	boardActTranslate
)

func armBoardDetailCmd(bs *boardState) []tuiCmd {
	next, arm := boardArmDetail(*bs)
	*bs = next
	if arm {
		return []tuiCmd{{Kind: cmdBoardDetailDebounce}}
	}
	return nil
}

func onBoardAction(state tuiState, action boardAction) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if state.Board == nil {
		return state, nil
	}
	switch action {
	case boardActQuit:
		state.ShuttingDown = true
		return state, []tuiCmd{{Kind: cmdQuit}}
	case boardActToOverview:
		state.Board.ToOverview, state.ShuttingDown = true, true
		return state, []tuiCmd{{Kind: cmdQuit}}
	case boardActRefresh:
		state.Board.Detail = boardDetailState{}
		state.Board.Humanize = boardHumanizeState{}
		return requestPanelRefresh(state, viewBoard)
	case boardActFullWidth:
		state.Board.FullWidth = !state.Board.FullWidth
		return state, nil
	case boardActExpand:
		id := boardSelectedCardID(*state.Board)
		if id == "" {
			return state, nil
		}
		state.Board.Expanded = true
		if state.Board.Detail.ID == id && state.Board.Detail.State == "ready" {
			return state, nil
		}
		state.Board.Detail = boardDetailState{ID: id, State: "loading"}
		return state, []tuiCmd{{Kind: cmdFetch, View: viewBoard, Generation: state.Panels[viewBoard].Generation, DetailID: id}}
	case boardActBack:
		switch {
		case state.Board.Expanded:
			state.Board.Expanded = false
			return state, armBoardDetailCmd(state.Board)
		case state.Board.Search.Active:
			state.Board.Search = boardSearchState{MatchIDs: map[string]bool{}}
		}
		return state, nil
	case boardActTranslate:
		id := boardSelectedCardID(*state.Board)
		if state.Board.Expanded {
			id = state.Board.Detail.ID
		}
		if id == "" {
			return state, nil
		}
		h := &state.Board.Humanize
		if h.ID == id && (h.State == "ready" || h.State == "loading") {
			h.Shown = !h.Shown
			return state, nil
		}
		*h = boardHumanizeState{ID: id, State: "loading", Shown: true}
		return state, []tuiCmd{{Kind: cmdBoardTranslate, TranslateID: id}}
	case boardActColLeft:
		*state.Board = boardMoveColumn(*state.Board, -1)
	case boardActColRight:
		*state.Board = boardMoveColumn(*state.Board, +1)
	case boardActCardUp:
		*state.Board = boardMoveCard(*state.Board, -1)
	case boardActCardDown:
		*state.Board = boardMoveCard(*state.Board, +1)
	case boardActCardFirst:
		*state.Board = boardJumpCard(*state.Board, 0)
	case boardActCardLast:
		*state.Board = boardJumpCard(*state.Board, boardCardEndIndex)
	case boardActCardPageUp:
		*state.Board = boardMoveCard(*state.Board, -boardCardPageStep)
	case boardActCardPageDown:
		*state.Board = boardMoveCard(*state.Board, +boardCardPageStep)
	default:
		return state, nil
	}
	return state, armBoardDetailCmd(state.Board)
}

func boardArmDetail(bs boardState) (boardState, bool) {
	id := boardSelectedCardID(bs)
	if id == "" {
		bs.Detail, bs.Humanize = boardDetailState{}, boardHumanizeState{}
		return bs, false
	}
	if id == bs.Detail.ID {
		return bs, false
	}
	bs.Humanize = boardHumanizeState{}
	wasArmed := bs.Detail.Armed
	bs.Detail = boardDetailState{ID: id, State: "loading", Armed: true}
	return bs, !wasArmed
}

func onBoardDetailDue(state tuiState) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if state.Board == nil {
		return state, nil
	}
	state.Board.Detail.Armed = false
	if state.Board.Expanded {
		return state, nil
	}
	id := boardSelectedCardID(*state.Board)
	if id == "" {
		state.Board.Detail = boardDetailState{}
		return state, nil
	}
	state.Board.Detail.ID, state.Board.Detail.State = id, "loading"
	return state, []tuiCmd{{Kind: cmdFetch, View: viewBoard, Generation: state.Panels[viewBoard].Generation, DetailID: id}}
}

func onBoardTranslateResult(state tuiState, result translateResult) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if state.Board == nil || state.Board.Humanize.ID == "" || state.Board.Humanize.ID != result.ID {
		return state, nil
	}
	h := &state.Board.Humanize
	if result.Result.Code != "" {
		h.State = "unevaluated:" + result.Result.Code
		return state, nil
	}
	h.State, h.PlainTitle, h.PlainBody = "ready", result.Result.PlainTitle, result.Result.PlainBody
	return state, nil
}

func onBoardSearchSubmit(state tuiState, query string) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if state.Board == nil {
		return state, nil
	}
	if strings.TrimSpace(query) == "" {
		state.Board.Search = boardSearchState{MatchIDs: map[string]bool{}}
		return state, nil
	}
	*state.Board = boardClientSearch(*state.Board, query)
	if boardIDShaped(query) {
		if len(state.Board.Search.Results) > 0 {
			*state.Board = boardFinalizeState(*state.Board)
			return state, nil
		}
		state.Board.Search.Pending = true
		return state, []tuiCmd{{Kind: cmdBoardGet, Search: query}}
	}
	state.Board.Search.Pending = true
	return state, []tuiCmd{{Kind: cmdBoardSearch, Search: query}}
}

func boardResultMove(state boardState, delta int) boardState {
	state.Search.ResultIdx = clampIndex(state.Search.ResultIdx+delta, len(state.Search.Results))
	return state
}

func boardSelectedResultID(state boardState) string {
	idx := state.Search.ResultIdx
	if idx < 0 || idx >= len(state.Search.Results) {
		return ""
	}
	return state.Search.Results[idx].ID
}

func boardCardLoaded(state boardState, id string) bool {
	for _, column := range state.Model.Columns {
		for _, card := range column.Cards {
			if card.ID == id {
				return true
			}
		}
	}
	return false
}

func boardJumpToCard(state boardState, id string) boardState {
	for ci, column := range state.Model.Columns {
		for ri, card := range column.Cards {
			if card.ID == id {
				state.FocusedCol = ci
				ensureBoardSelected(&state)
				state.Selected[ci] = ri
				state.Search = boardSearchState{MatchIDs: map[string]bool{}}
				return state
			}
		}
	}
	return state
}

func onBoardResultOpen(state tuiState) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if state.Board == nil {
		return state, nil
	}
	id := boardSelectedResultID(*state.Board)
	if id == "" {
		return state, nil
	}
	if boardCardLoaded(*state.Board, id) {
		*state.Board = boardJumpToCard(*state.Board, id)
		return state, armBoardDetailCmd(state.Board)
	}
	state.Board.Expanded = true
	state.Board.Detail = boardDetailState{ID: id, State: "loading", Armed: state.Board.Detail.Armed}
	return state, []tuiCmd{{Kind: cmdFetch, View: viewBoard, Generation: state.Panels[viewBoard].Generation, DetailID: id}}
}

func onBoardSearchOpen(state tuiState) tuiState {
	state = cloneTUIState(state)
	if state.Board != nil {
		state.Board.Search = boardSearchState{Active: true, MatchIDs: map[string]bool{}}
	}
	return state
}

func onBoardSearchResult(state tuiState, fetch boardSearchFetch) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if state.Board == nil || !state.Board.Search.Active || state.Board.Search.Query != fetch.Query {
		return state, nil
	}
	*state.Board = boardMergeGrep(*state.Board, fetch)
	return state, nil
}
