package main

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"aira/internal/core"
	"aira/internal/runner"
	"aira/internal/store"
)

type tuiView string

const (
	viewTickets            tuiView = "tickets"
	viewReady              tuiView = "ready"
	viewLeases             tuiView = "leases"
	viewFindings           tuiView = "findings"
	viewInsights           tuiView = "insights"
	viewEvents             tuiView = "events"
	viewTop                tuiView = "top"
	viewBoard              tuiView = "board"
	viewOverview           tuiView = "overview"
	viewOverviewJobs       tuiView = "overview-jobs"
	overviewCardViewPrefix         = "overview-card:"
	topRefreshInterval             = time.Second
	topKillArmTicks                = 5
)

func overviewCardView(root string) tuiView { return tuiView(overviewCardViewPrefix + root) }

func overviewCardViewRoot(view tuiView) (string, bool) {
	return strings.CutPrefix(string(view), overviewCardViewPrefix)
}

var (
	allViews      = []tuiView{viewTickets, viewReady, viewLeases, viewFindings, viewInsights, viewEvents, viewTop}
	dataViews     = []tuiView{viewTickets, viewReady, viewLeases, viewFindings, viewInsights}
	topOnlyViews  = []tuiView{viewTop}
	boardViews    = []tuiView{viewBoard}
	overviewViews = []tuiView{viewOverview, viewOverviewJobs}
)

type panelStatus string

const (
	panelLoading panelStatus = "loading"
	panelReady   panelStatus = "ready"
	panelError   panelStatus = "error"
)

type tableRow struct {
	Cells           []string
	ID              string
	Style           string
	Hold            bool
	LeaseToken      string
	LeaseVersion    int64
	Colour          string
	Queued          bool
	ConfirmText     string
	KillText        string
	PoolParentID    string
	IsPoolHeader    bool
	WorkerCount     int
	SuggestedResize string
	InspectorText   string
	WasteHighlight  bool
	EstimateStyle   string
	Detached        bool
	SessionOwner    string
}

type gaugeTile struct {
	Name        string
	Value       string
	Direction   string
	Baseline    string
	Unevaluated bool
	Reason      string
	ErrorCode   string
}

type panelModel struct {
	Headers []string
	Rows    []tableRow
	Footer  string
	Detail  string
	Tiles   []gaugeTile
	Bar     *topBar
	CPUBar  *topBar
	VRAMBar *topBar
}

type panelState struct {
	Generation         int
	Status             panelStatus
	Model              panelModel
	ErrorCode          string
	InFlight           bool
	InFlightGeneration int
	Dirty              bool
	SelectedID         string
}

type tuiState struct {
	Active                tuiView
	Views                 []tuiView
	DataViews             []tuiView
	Top                   topTick
	Board                 *boardState
	Overview              *overviewState
	Panels                map[tuiView]panelState
	Cursor                int64
	Events                []store.WatchEvent
	EventRingCapacity     int
	PendingRefresh        map[tuiView]bool
	PaletteOpen           bool
	PaletteConfirm        *paletteConfirm
	PaletteDispatching    bool
	PaletteDispatchedVerb string
	PaletteDirect         bool
	InlineAction          *inlineActionState
	InlineError           string
	CanExecute            bool
	ExecuteOpen           bool
	ExecuteSelected       *executeEntry
	ExecuteConfirm        *executeLaunch
	ExecuteRunning        bool
	ExecuteError          string
	ShuttingDown          bool
	ReconnectAttempt      int
	ConfineOwner          string
	TopKill               topKillArm
	// Projectless is `aira top` outside a project: no palette and no execute.
	Projectless bool
}

type topKillArm struct {
	ScopeID string
	Job     string
	Queued  bool
	Ticks   int
}

type paletteConfirm struct {
	Request              core.Request
	Summary              string
	Safety               core.SafetyClass
	Destructive          bool
	ConfirmIDTarget      string
	ConfirmBlockedReason string
	TypedID              string
	Verb                 string
}

var canonicalIDPattern = regexp.MustCompile(`^[A-Z][A-Z0-9]*-[1-9][0-9]*$`)

func isCanonicalID(s string) bool { return canonicalIDPattern.MatchString(s) }

type paletteOutcome string

const (
	paletteApplied        paletteOutcome = "applied"
	paletteRejected       paletteOutcome = "rejected"
	paletteOutcomeUnknown paletteOutcome = "outcome-unknown"
)

type tuiCmdKind uint8

const (
	cmdFetch tuiCmdKind = iota + 1
	cmdScheduleRefresh
	cmdReconnect
	cmdQuit
	cmdPalette
	cmdBoardSearch
	cmdBoardGet
	cmdBoardDetailDebounce
	cmdBoardTranslate
)

type tuiCmd struct {
	Kind        tuiCmdKind
	View        tuiView
	Generation  int
	Backoff     time.Duration
	DetailID    string
	Palette     *core.Request
	Search      string
	TranslateID string
}

type fetchResult struct {
	View         tuiView
	Generation   int
	Model        panelModel
	Code         string
	Top          *runner.ConfineListResult
	Board        *boardData
	Overview     *overviewListData
	OverviewCard *overviewCardResult
}

type detailResult struct {
	View       tuiView
	Generation int
	ID         string
	Detail     string
	Board      boardDetailModel
}

type translateResult struct {
	ID     string
	Result boardHumanizeResult
}

func newTUIStateForViews(eventCapacity int, views, data []tuiView) tuiState {
	if eventCapacity < 1 {
		eventCapacity = 1
	}
	if len(views) == 0 {
		views, data = allViews, dataViews
	}
	panels := make(map[tuiView]panelState, len(views))
	for _, view := range views {
		panels[view] = panelState{Status: panelLoading}
	}
	return tuiState{
		Active:            views[0],
		Views:             slices.Clone(views),
		DataViews:         slices.Clone(data),
		Panels:            panels,
		EventRingCapacity: eventCapacity,
		PendingRefresh:    make(map[tuiView]bool),
	}
}

func tuiViews(state tuiState) []tuiView {
	if len(state.Views) == 0 {
		return allViews
	}
	return state.Views
}

func tuiDataViews(state tuiState) []tuiView {
	if len(state.Views) == 0 {
		return dataViews
	}
	return state.DataViews
}

func cloneTUIState(state tuiState) tuiState {
	copyState := state
	if state.PaletteConfirm != nil {
		confirm := *state.PaletteConfirm
		confirm.Request = clonePaletteRequest(confirm.Request)
		copyState.PaletteConfirm = &confirm
	}
	if state.InlineAction != nil {
		inline := *state.InlineAction
		inline.Options = slices.Clone(state.InlineAction.Options)
		inline.FormArgs = slices.Clone(state.InlineAction.FormArgs)
		inline.Values = cloneMapNonNil(state.InlineAction.Values)
		copyState.InlineAction = &inline
	}
	if state.ExecuteSelected != nil {
		selected := *state.ExecuteSelected
		copyState.ExecuteSelected = &selected
	}
	if state.ExecuteConfirm != nil {
		confirm := cloneExecuteLaunch(*state.ExecuteConfirm)
		copyState.ExecuteConfirm = &confirm
	}
	copyState.Views = slices.Clone(state.Views)
	copyState.DataViews = slices.Clone(state.DataViews)
	copyState.Top = cloneTopTick(state.Top)
	copyState.Board = cloneBoardState(state.Board)
	copyState.Overview = cloneOverviewState(state.Overview)
	copyState.Panels = make(map[tuiView]panelState, len(state.Panels))
	for view, panel := range state.Panels {
		panel.Model.Headers = slices.Clone(panel.Model.Headers)
		panel.Model.Rows = slices.Clone(panel.Model.Rows)
		panel.Model.Tiles = slices.Clone(panel.Model.Tiles)
		copyState.Panels[view] = panel
	}
	copyState.Events = slices.Clone(state.Events)
	copyState.PendingRefresh = cloneMapNonNil(state.PendingRefresh)
	return copyState
}

func clonePaletteRequest(request core.Request) core.Request {
	copyRequest := request
	copyRequest.Content = slices.Clone(request.Content)
	copyRequest.Args = make(map[string]any, len(request.Args))
	for name, value := range request.Args {
		copyRequest.Args[name] = clonePaletteValue(value)
	}
	if request.GitContext != nil {
		gitContext := *request.GitContext
		copyRequest.GitContext = &gitContext
	}
	return copyRequest
}

func clonePaletteValue(value any) any {
	switch value := value.(type) {
	case []string:
		return slices.Clone(value)
	case []byte:
		return slices.Clone(value)
	case map[string]any:
		copyMap := make(map[string]any, len(value))
		for name, item := range value {
			copyMap[name] = clonePaletteValue(item)
		}
		return copyMap
	case []any:
		copySlice := make([]any, len(value))
		for index, item := range value {
			copySlice[index] = clonePaletteValue(item)
		}
		return copySlice
	default:
		return value
	}
}

func onPaletteSubmit(state tuiState, entry paletteEntry, request core.Request) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if state.PaletteDispatching {
		return state, nil
	}
	request = clonePaletteRequest(request)
	if entry.Safety == core.SafetyRead {
		return state, []tuiCmd{{Kind: cmdPalette, Palette: &request}}
	}
	verb := entry.Verb
	if entry.Operation != "" {
		verb += "." + entry.Operation
	}
	target, blockedReason := "", ""
	if entry.Destructive {
		if selector, ok := request.Args["selector"].(string); ok && isCanonicalID(selector) {
			target = selector
		} else {
			blockedReason = "destructive confirmation requires a canonical id selector (e.g. RANT-7)"
		}
	}
	state.PaletteConfirm = &paletteConfirm{
		Request: request, Summary: entry.Summary, Safety: entry.Safety,
		Destructive: entry.Destructive, ConfirmIDTarget: target, ConfirmBlockedReason: blockedReason, Verb: verb,
	}
	return state, nil
}

func onPaletteConfirmTypedID(state tuiState, typed string) tuiState {
	state = cloneTUIState(state)
	if state.PaletteConfirm != nil && !state.PaletteDispatching {
		state.PaletteConfirm.TypedID = typed
	}
	return state
}

func paletteConfirmEnabled(confirm *paletteConfirm) bool {
	if confirm == nil {
		return false
	}
	return !confirm.Destructive || (confirm.ConfirmIDTarget != "" && confirm.TypedID == confirm.ConfirmIDTarget)
}

func onPaletteConfirm(state tuiState) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if state.PaletteDispatching || !paletteConfirmEnabled(state.PaletteConfirm) {
		return state, nil
	}
	request := clonePaletteRequest(state.PaletteConfirm.Request)
	state.PaletteDispatching = true
	state.PaletteDispatchedVerb = state.PaletteConfirm.Verb
	state.PaletteDirect = false
	state.PaletteConfirm = nil
	return state, []tuiCmd{{Kind: cmdPalette, Palette: &request}}
}

func onPaletteCancel(state tuiState) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if !state.PaletteDispatching {
		state.PaletteConfirm, state.InlineAction, state.InlineError, state.PaletteDirect = nil, nil, "", false
	}
	return state, nil
}

// onPaletteResult clears dispatch state after a palette or direct top action
// completes and refreshes affected views (including viewTop when active).
//
// covers: AIRA-402
func onPaletteResult(state tuiState, outcome paletteOutcome, descriptors []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if !state.PaletteDispatching {
		return state, nil
	}
	verb := state.PaletteDispatchedVerb
	state.PaletteDispatching, state.PaletteDispatchedVerb, state.PaletteDirect = false, "", false
	state.InlineAction, state.InlineError = nil, ""
	if outcome == paletteRejected {
		return state, nil
	}
	var commands []tuiCmd
	views := invalidatedViews(state, verb, descriptors)
	if state.Active == viewTop && !slices.Contains(views, viewTop) && slices.Contains(tuiViews(state), viewTop) {
		if state.Top.Paused {
			state.Top.manualRefresh = true
		}
		views = append(views, viewTop)
	}
	for _, view := range views {
		var refresh []tuiCmd
		state, refresh = requestPanelRefresh(state, view)
		commands = append(commands, refresh...)
	}
	return state, commands
}

func requestPanelRefresh(state tuiState, view tuiView) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	panel := state.Panels[view]
	if panel.InFlight {
		panel.Dirty = true
		state.Panels[view] = panel
		return state, nil
	}
	panel.Generation++
	panel.InFlight, panel.InFlightGeneration = true, panel.Generation
	panel.Status, panel.ErrorCode = panelLoading, ""
	state.Panels[view] = panel
	return state, []tuiCmd{{Kind: cmdFetch, View: view, Generation: panel.Generation}}
}

func onTUIKey(state tuiState, key rune, descriptors []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if state.Active == viewTop && state.Top.FilterInputOpen && !state.PaletteOpen && !state.PaletteDispatching && !state.ExecuteOpen {
		return state, nil
	}
	if key != 'K' {
		state.TopKill = topKillArm{}
	}
	state.Top.Notice = ""
	if state.Active == viewTop && state.Panels[viewTop].SelectedID == "" && strings.ContainsRune("Ketf", key) {
		state.Top.Notice = "no job is selected: pick one with the arrow keys"
		if state.Top.SelectionLost {
			state.Top.Notice = "the selected job is no longer listed: pick another with the arrow keys"
		}
		return state, nil
	}
	if !state.PaletteOpen && !state.PaletteDispatching && state.Panels[state.Active].SelectedID != "" {
		if action, ok := inlineActionFor(state.Active, key); ok {
			return onInlineActionStart(state, action, descriptors)
		}
	}
	switch key {
	case 'K':
		return onTopKillKey(state)
	case 'q':
		state.ShuttingDown = true
		return state, []tuiCmd{{Kind: cmdQuit}}
	case 'r':
		if state.Active == viewTop && state.Top.Paused {
			state.Top.manualRefresh = true
		}
		return requestPanelRefresh(state, state.Active)
	case ':':
		if !state.Projectless {
			state.PaletteOpen = true
		}
		return state, nil
	case 'c':
		if state.Active == viewTop && !state.PaletteOpen && !state.PaletteDispatching && !state.ExecuteOpen {
			state.Top.ShowCwd = !state.Top.ShowCwd
			if state.Top.Paused && state.Top.PausedSnapshot != nil {
				return rebuildTopFromSnapshot(state, *state.Top.PausedSnapshot), nil
			}
			return requestPanelRefresh(state, viewTop)
		}
	case 'w':
		if state.Active == viewTop && !state.PaletteOpen && !state.PaletteDispatching && !state.ExecuteOpen {
			state.Top.ExpandAllWorkers = !state.Top.ExpandAllWorkers
			state.Top.ExpandedPools = nil
			return refreshOrRebuildTop(state)
		}
	case '\r', '\n':
		if state.Active == viewTop && !state.PaletteOpen && !state.PaletteDispatching && !state.ExecuteOpen {
			panel := state.Panels[viewTop]
			if row, ok := inlineSelectedRow(panel, panel.SelectedID); ok && row.IsPoolHeader && row.PoolParentID != "" {
				return onTopTogglePool(state, row.PoolParentID), nil
			}
		}
	case 's':
		if state.Active == viewTop && !state.PaletteOpen && !state.PaletteDispatching && !state.ExecuteOpen {
			state.Top.SortMode = nextTopSortMode(state.Top.SortMode)
			return refreshOrRebuildTop(state)
		}
	case '/':
		if state.Active == viewTop && !state.PaletteOpen && !state.PaletteDispatching && !state.ExecuteOpen {
			state.Top.FilterInputOpen = true
			return state, nil
		}
	case ' ':
		if state.Active == viewTop && !state.PaletteOpen && !state.PaletteDispatching && !state.ExecuteOpen {
			return onTopTogglePause(state)
		}
	case 'i':
		if state.Active == viewTop && !state.PaletteOpen && !state.PaletteDispatching && !state.ExecuteOpen {
			state.Top.InspectorOpen = !state.Top.InspectorOpen
			if state.Top.InspectorOpen {
				state.Top.LogTailOpen = false
			}
			return state, nil
		}
	case 'l':
		if state.Active == viewTop && !state.PaletteOpen && !state.PaletteDispatching && !state.ExecuteOpen {
			state.Top.LogTailOpen = !state.Top.LogTailOpen
			if state.Top.LogTailOpen {
				state.Top.InspectorOpen = false
				state.Top.LogTailScopeID = state.Panels[viewTop].SelectedID
				state.Top.LogTailText = ""
			} else {
				state.Top.LogTailScopeID = ""
				state.Top.LogTailText = ""
			}
			return state, nil
		}
	case 'S':
		if state.Active == viewTop && !state.PaletteOpen && !state.PaletteDispatching && !state.ExecuteOpen {
			state.Top.SessionRollup = !state.Top.SessionRollup
			return refreshOrRebuildTop(state)
		}
	case 'x':
		if !state.Projectless && !state.PaletteOpen && !state.PaletteDispatching && !state.ExecuteRunning {
			return onExecuteOpen(state), nil
		}
	case '\t':
		views := tuiViews(state)
		for i, view := range views {
			if view == state.Active {
				return onTUIActivate(state, views[(i+1)%len(views)])
			}
		}
	case '1', '2', '3', '4', '5', '6', '7':
		views := tuiViews(state)
		if index := int(key - '1'); index < len(views) {
			return onTUIActivate(state, views[index])
		}
	}
	return state, nil
}

func rebuildTopFromSnapshot(state tuiState, snapshot runner.ConfineListResult) tuiState {
	panel := state.Panels[viewTop]
	panel.Model, state.Top = topViewModel(state.Top, snapshot)
	panel.Status, panel.ErrorCode = panelReady, ""
	state.Panels[viewTop] = panel
	return followTopSelection(state)
}

// followTopSelection keeps the remembered job selected across new rows. A job
// that is no longer listed clears the selection: the highlight never passes to
// whatever job now sits on its row. Before anything was ever selected the first
// row is.
func followTopSelection(state tuiState) tuiState {
	panel := state.Panels[viewTop]
	if _, listed := inlineSelectedRow(panel, panel.SelectedID); panel.SelectedID != "" && !listed {
		panel.SelectedID, state.Top.SelectionLost = "", true
	}
	if panel.SelectedID == "" && !state.Top.SelectionLost && len(panel.Model.Rows) > 0 {
		panel.SelectedID = panel.Model.Rows[0].ID
	}
	state.Panels[viewTop] = panel
	return state
}

// refreshOrRebuildTop applies the operator's own change of what is shown (sort,
// filter, grouping), so a selection it hides moves to the first row.
func refreshOrRebuildTop(state tuiState) (tuiState, []tuiCmd) {
	snap := state.Top.lastSnapshot
	if state.Top.Paused && state.Top.PausedSnapshot != nil {
		snap = state.Top.PausedSnapshot
	}
	if snap != nil {
		state = rebuildTopFromSnapshot(state, *snap)
		state.Top.SelectionLost = false
		return followTopSelection(state), nil
	}
	if state.Top.Paused {
		return state, nil
	}
	return requestPanelRefresh(state, viewTop)
}

func onTopTogglePool(state tuiState, parentScopeID string) tuiState {
	state = cloneTUIState(state)
	if parentScopeID == "" {
		return state
	}
	if state.Top.ExpandedPools == nil {
		state.Top.ExpandedPools = make(map[string]bool)
	}
	if state.Top.ExpandAllWorkers {
		for _, row := range state.Panels[viewTop].Model.Rows {
			if row.IsPoolHeader && row.PoolParentID != "" && row.PoolParentID != parentScopeID {
				state.Top.ExpandedPools[row.PoolParentID] = true
			}
		}
		state.Top.ExpandAllWorkers = false
		state.Top.ExpandedPools[parentScopeID] = false
	} else {
		state.Top.ExpandedPools[parentScopeID] = !state.Top.ExpandedPools[parentScopeID]
	}
	state, _ = refreshOrRebuildTop(state)
	return state
}

func onTopFilterSet(state tuiState, text string) tuiState {
	state = cloneTUIState(state)
	state.Top.FilterText = text
	state.Top.FilterInputOpen = false
	state, _ = refreshOrRebuildTop(state)
	return state
}

func onTopFilterClear(state tuiState) tuiState {
	return onTopFilterSet(state, "")
}

func onTopTogglePause(state tuiState) (tuiState, []tuiCmd) {
	if !state.Top.Paused {
		state.Top.Paused = true
		state.Top.manualRefresh = false
		if state.Top.PausedSnapshot == nil && state.Top.lastSnapshot != nil {
			snap := *state.Top.lastSnapshot
			state.Top.PausedSnapshot = &snap
		}
		if state.Top.PausedSnapshot != nil {
			state = rebuildTopFromSnapshot(state, *state.Top.PausedSnapshot)
		}
		return state, nil
	}
	state.Top.Paused = false
	state.Top.PausedSnapshot = nil
	state.Top.manualRefresh = false
	if state.Top.lastSnapshot != nil {
		state = rebuildTopFromSnapshot(state, *state.Top.lastSnapshot)
	}
	if state.Panels[viewTop].InFlight || state.PendingRefresh[viewTop] {
		return state, nil
	}
	return requestPanelRefresh(state, viewTop)
}

func onTUIActivate(state tuiState, view tuiView) (tuiState, []tuiCmd) {
	state.Active = view
	if view != viewTop || state.Top.Paused || state.Panels[view].InFlight || state.PendingRefresh[view] {
		return state, nil
	}
	return requestPanelRefresh(state, view)
}

func fetchErrorCode(code string) string {
	if code == "" {
		return tuiDecodeError
	}
	return code
}

func onTUIFetchResult(state tuiState, result fetchResult) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	panel := state.Panels[result.View]
	if result.Generation != panel.InFlightGeneration {
		return state, nil
	}
	panel.InFlight = false
	dirty := panel.Dirty
	panel.Dirty = false

	switch {
	case result.View == viewOverview:
		if result.Code != "" || result.Overview == nil {
			code := fetchErrorCode(result.Code)
			panel.Status, panel.ErrorCode = panelError, code
			if state.Overview != nil {
				*state.Overview = overviewApplyError(*state.Overview, code)
			}
		} else {
			panel.Status, panel.ErrorCode = panelReady, ""
			if state.Overview != nil {
				*state.Overview = overviewApplyList(*state.Overview, *result.Overview)
			}
		}
		state.Panels[result.View] = panel
		if dirty {
			return requestPanelRefresh(state, result.View)
		}
		if panel.Status == panelReady {
			return overviewLazyFetchFocused(state)
		}
		return state, nil

	case result.View == viewOverviewJobs:
		if state.Overview != nil {
			if result.Code != "" || result.Top == nil {
				*state.Overview = overviewApplyJobs(*state.Overview, nil, fetchErrorCode(result.Code))
			} else {
				*state.Overview = overviewApplyJobs(*state.Overview, result.Top, "")
			}
		}
		panel.Status = panelReady
		state.Panels[result.View] = panel
		var commands []tuiCmd
		if !state.PendingRefresh[viewOverviewJobs] {
			state.PendingRefresh[viewOverviewJobs] = true
			commands = append(commands, tuiCmd{Kind: cmdScheduleRefresh, View: viewOverviewJobs, Backoff: topRefreshInterval})
		}
		var refresh []tuiCmd
		state, refresh = overviewRefreshFocusedCard(state)
		return state, append(commands, refresh...)

	case strings.HasPrefix(string(result.View), overviewCardViewPrefix):
		root, _ := overviewCardViewRoot(result.View)
		if state.Overview != nil {
			*state.Overview = overviewApplyCard(*state.Overview, root, result.OverviewCard)
		}
		panel.Status = panelReady
		state.Panels[result.View] = panel
		return state, nil

	case result.View == viewBoard:
		if result.Code != "" || result.Board == nil {
			code := fetchErrorCode(result.Code)
			panel.Status, panel.ErrorCode = panelError, code
			if state.Board != nil {
				*state.Board = boardApplyError(*state.Board, code)
			}
		} else {
			panel.Status, panel.ErrorCode = panelReady, ""
			if state.Board != nil {
				*state.Board = boardApplyModel(*state.Board, buildBoardModel(*result.Board))
			}
		}
		state.Panels[result.View] = panel
		var detailCmds []tuiCmd
		if state.Board != nil && panel.Status == panelReady && !state.Board.Expanded {
			detailCmds = armBoardDetailCmd(state.Board)
		}
		if dirty {
			rstate, rcmds := requestPanelRefresh(state, result.View)
			return rstate, append(detailCmds, rcmds...)
		}
		return state, detailCmds
	}

	if result.View == viewTop && state.Top.Paused && !state.Top.manualRefresh {
		if panel.Status == panelLoading && (state.Top.PausedSnapshot != nil || panel.Model.Bar != nil) {
			panel.Status = panelReady
		}
		state.Panels[result.View] = panel
		if dirty {
			return requestPanelRefresh(state, result.View)
		}
		return state, nil
	}
	wasManual := false
	if result.View == viewTop {
		wasManual = state.Top.manualRefresh
		state.Top.manualRefresh = false
	}
	if result.Code != "" {
		panel.Status, panel.ErrorCode, panel.Model = panelError, result.Code, panelModel{}
	} else {
		panel.Status, panel.ErrorCode, panel.Model = panelReady, "", result.Model
		if result.View == viewTop {
			if result.Top == nil {
				panel.Status, panel.ErrorCode, panel.Model = panelError, tuiDecodeError, state.Panels[result.View].Model
			} else {
				panel.Model, state.Top = topViewModel(state.Top, *result.Top)
				if wasManual && state.Top.Paused {
					snap := *result.Top
					state.Top.PausedSnapshot = &snap
				}
				if state.TopKill.ScopeID != "" {
					state.TopKill.Ticks++
					if _, listed := inlineSelectedRow(panel, state.TopKill.ScopeID); !listed || state.TopKill.Ticks >= topKillArmTicks {
						state.TopKill = topKillArm{}
					}
				}
			}
		}
	}
	if result.View == viewTop && panel.Status == panelError {
		state.TopKill = topKillArm{}
	}
	state.Panels[result.View] = panel
	if result.View == viewTop && panel.Status == panelReady {
		state = followTopSelection(state)
	}
	if dirty {
		return requestPanelRefresh(state, result.View)
	}
	if result.View == viewTop && state.Active == viewTop && !state.PendingRefresh[viewTop] && !state.Top.Paused {
		state.PendingRefresh[viewTop] = true
		return state, []tuiCmd{{Kind: cmdScheduleRefresh, View: viewTop, Backoff: topRefreshInterval}}
	}
	return state, nil
}

func onTopHighlight(state tuiState, tableRow int) tuiState {
	state = cloneTUIState(state)
	panel := state.Panels[viewTop]
	panel.SelectedID, state.Top.Notice = "", ""
	if tableRow >= 1 && tableRow <= len(panel.Model.Rows) {
		panel.SelectedID, state.Top.SelectionLost = panel.Model.Rows[tableRow-1].ID, false
	}
	state.Panels[viewTop] = panel
	if state.Top.LogTailOpen && panel.SelectedID != state.Top.LogTailScopeID {
		state.Top.LogTailScopeID = panel.SelectedID
		state.Top.LogTailText = ""
	}
	return state
}

func onTUISelect(state tuiState, view tuiView, id string) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	panel := state.Panels[view]
	if id == "" || panel.SelectedID == id {
		return state, nil
	}
	panel.SelectedID = id
	state.Panels[view] = panel
	if view != viewTickets && view != viewFindings {
		return state, nil
	}
	return state, []tuiCmd{{Kind: cmdFetch, View: view, Generation: panel.Generation, DetailID: id}}
}

func onTUIDetailResult(state tuiState, result detailResult) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if result.View == viewBoard {
		if state.Board == nil || state.Board.Detail.ID == "" || state.Board.Detail.ID != result.ID {
			return state, nil
		}
		state.Board.Detail.Model, state.Board.Detail.State = result.Board, "ready"
		return state, nil
	}
	panel := state.Panels[result.View]
	if result.Generation != panel.Generation || result.ID != panel.SelectedID {
		return state, nil
	}
	panel.Model.Detail = result.Detail
	state.Panels[result.View] = panel
	return state, nil
}

func onTUIWatchBatch(state tuiState, events []store.WatchEvent, cursor int64, descriptors []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	state.Events = append(state.Events, events...)
	if overflow := len(state.Events) - state.EventRingCapacity; overflow > 0 {
		state.Events = slices.Clone(state.Events[overflow:])
	}
	state.Cursor, state.ReconnectAttempt = cursor, 0
	if state.Board != nil {
		state.Board.WatchError = ""
	}
	affected := make(map[tuiView]bool)
	for _, event := range events {
		for _, view := range invalidatedViews(state, event.Verb, descriptors) {
			affected[view] = true
		}
	}
	cmds := make([]tuiCmd, 0, len(affected))
	for _, view := range tuiDataViews(state) {
		if !affected[view] {
			continue
		}
		if state.Panels[view].InFlight {
			state, _ = requestPanelRefresh(state, view)
			continue
		}
		if !state.PendingRefresh[view] {
			state.PendingRefresh[view] = true
			cmds = append(cmds, tuiCmd{Kind: cmdScheduleRefresh, View: view})
		}
	}
	return state, cmds
}

func onTUIRefreshDue(state tuiState, view tuiView) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	delete(state.PendingRefresh, view)
	if view == viewTop && state.Top.Paused {
		return state, nil
	}
	return requestPanelRefresh(state, view)
}

func onTUIEOF(state tuiState) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	state.ReconnectAttempt++
	backoff := 50 * time.Millisecond
	for i := 1; i < state.ReconnectAttempt && backoff < 2*time.Second; i++ {
		backoff *= 2
	}
	return state, []tuiCmd{{Kind: cmdReconnect, Backoff: min(backoff, 2*time.Second)}}
}

func invalidatedViews(state tuiState, verb string, descriptors []core.DispatchDescriptor) []tuiView {
	for _, descriptor := range descriptors {
		if len(descriptor.Operations) == 0 {
			if descriptor.Name == verb && descriptor.Safety == core.SafetyRead {
				return nil
			}
			continue
		}
		for _, operation := range descriptor.Operations {
			if descriptor.Name+"."+operation.Name == verb && operation.Safety == core.SafetyRead {
				return nil
			}
		}
	}
	return slices.Clone(tuiDataViews(state))
}
