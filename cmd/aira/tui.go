package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"unicode"

	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/runner"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

const (
	dashboardPage      = "dashboard"
	palettePage        = "palette"
	paletteConfirmPage = "palette-confirm"
	paletteResultPage  = "palette-result"
	inlinePage         = "inline"
	executePage        = "execute"
	executeConfirmPage = "execute-confirm"
	topBarMinColumns   = 20
	topRAMBarHeight    = 7
	topCPUBarHeight    = 6
	topVRAMBarHeight   = 7
	topBarSolidGlyph   = "█"
	topBarPeakGlyph    = "▓"
	topBarIdleGlyph    = "▒"
	topBarUnknownGlyph = "?"
	confirmArgLimit    = 80
	topDetailPaneRows  = 12
	rowStyleBand       = "band"
	rowStyleDim        = "dim"
)

type tuiRuntime struct {
	app                  *tview.Application
	outerPages           *tview.Pages
	panelPages           *tview.Pages
	tabs                 *tview.TextView
	topFlexes            map[tuiView]*tview.Flex // of the top views
	topBar               *tview.TextView
	topCPUBar            *tview.TextView
	topVRAMBar           *tview.TextView
	topFilterInput       *tview.InputField
	topDetailPane        *tview.TextView
	topKeyLegend         *tview.TextView
	dashboard            *tview.Flex
	namesNotice          *tview.TextView
	topFilterWasOpen     bool
	topLogTailSeq        uint64
	topLogTailFetching   string
	topLogTailLoaded     string
	placing              bool // the render is moving the highlight, not the operator
	confineDetachDir     string
	readConfineLog       func(context.Context, string, runner.ConfineLogRequest) (*runner.ConfineLogChunk, error)
	views                []tuiView
	screenSize           [2]int
	tabHints             []barHint // what the tab line and the legend were last drawn with
	legendHints          []barHint
	isBoard              bool
	isOverview           bool
	boardUI              *boardWidgets
	overviewUI           *overviewWidgets
	tables               map[tuiView]*tview.Table
	details              map[tuiView]*tview.TextView
	footers              map[tuiView]*tview.TextView
	insights             *tview.TextView
	paletteList          *tview.List
	paletteConfirmForm   *tview.Form
	paletteSubmitButton  *tview.Button
	paletteSubmit        func()
	paletteConfirmButton *tview.Button
	paletteCancelButton  *tview.Button
	paletteConfirmAction func()
	paletteCancelAction  func()
	executeSubmitButton  *tview.Button
	executeSubmit        func()
	executeConfirmButton *tview.Button
	executeCancelButton  *tview.Button
	executeConfirmAction func()
	executeCancelAction  func()
	state                tuiState
	descriptors          []core.DispatchDescriptor
	executor             *tuiExecutor
	executeDispatcher    Dispatcher
	canExecute           bool
	executeRunning       atomic.Bool
	suspend              func(func()) bool
	scope                daemon.WorktreeScope
	stdin                io.Reader
	stdout               io.Writer
	stderr               io.Writer
	ctx                  context.Context
	cancel               context.CancelFunc
	pumpDone             chan struct{}
	coordDone            chan struct{}
	appRunDone           chan struct{}
	queueUpdateStarted   chan<- struct{}
	beforeAppRun         func()
}

func runRuntimeWithSignals(runtime *tuiRuntime, stderr io.Writer) int {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	go runTUISignalLoop(runtime.ctx, signals, runtime.executeRunning.Load, runtime.cancel, nil)
	return runTUIRuntime(runtime, stderr)
}

func runTUI(ctx context.Context, dispatcher, executeDispatcher Dispatcher, scope daemon.WorktreeScope, stdin io.Reader, stdout, stderr io.Writer) int {
	return runRuntimeWithSignals(newTUIRuntime(ctx, dispatcher, executeDispatcher, scope, stdin, stdout, stderr, nil), stderr)
}

func runTop(ctx context.Context, dispatcher Dispatcher, stdin io.Reader, stdout, stderr io.Writer) int {
	return runRuntimeWithSignals(newTopRuntime(ctx, dispatcher, stdin, stdout, stderr, nil), stderr)
}

func runTUIRuntime(runtime *tuiRuntime, stderr io.Writer) int {
	if err := runtime.run(); err != nil {
		_, _ = fmt.Fprintf(stderr, "E_INTERNAL: tui: %v\n", err)
		return codes.ExitForCode("E_INTERNAL")
	}
	return 0
}

func newTUIRuntime(parent context.Context, dispatcher, executeDispatcher Dispatcher, scope daemon.WorktreeScope, stdin io.Reader, stdout, stderr io.Writer, screen tcell.Screen) *tuiRuntime {
	return newTUIRuntimeForViews(parent, dispatcher, executeDispatcher, scope, stdin, stdout, stderr, screen, allViews, dataViews, true, nil, nil)
}

func newTopRuntime(parent context.Context, dispatcher Dispatcher, stdin io.Reader, stdout, stderr io.Writer, screen tcell.Screen) *tuiRuntime {
	runtime := newTUIRuntimeForViews(parent, dispatcher, nil, daemon.WorktreeScope{}, stdin, stdout, stderr, screen, topOnlyViews, nil, false, nil, nil)
	runtime.state.Projectless = true
	return runtime
}

func newTUIRuntimeForViews(parent context.Context, dispatcher, executeDispatcher Dispatcher, scope daemon.WorktreeScope, stdin io.Reader, stdout, stderr io.Writer, screen tcell.Screen, views, data []tuiView, watch bool, board *boardState, overview *overviewState) *tuiRuntime {
	ctx, cancel := context.WithCancel(parent)
	runtime := &tuiRuntime{
		app: tview.NewApplication(), state: newTUIStateForViews(512, views, data), descriptors: core.New(nil).DispatchDescriptors(),
		ctx: ctx, cancel: cancel, pumpDone: make(chan struct{}), coordDone: make(chan struct{}), appRunDone: make(chan struct{}),
		views:  slices.Clone(views),
		tables: make(map[tuiView]*tview.Table), details: make(map[tuiView]*tview.TextView), footers: make(map[tuiView]*tview.TextView),
		executeDispatcher: executeDispatcher, canExecute: executeDispatcher != nil, scope: scope,
		stdin: stdin, stdout: stdout, stderr: stderr,
	}
	runtime.state.CanExecute = runtime.canExecute
	runtime.app.EnablePaste(true)
	if owner, err := resolveConfineOwner(ctx, ""); err == nil {
		runtime.state.ConfineOwner = owner
	}
	if board != nil {
		runtime.isBoard, runtime.state.Board = true, board
	}
	if overview != nil {
		runtime.isOverview, runtime.state.Projectless, runtime.state.Overview = true, true, overview
	}
	if screen != nil {
		runtime.app.SetScreen(screen)
	}
	runtime.executor = newTUIExecutorWithWatch(ctx, dispatcher, executeDispatcher, scope, 4, watch)
	runtime.buildWidgets()
	runtime.suspend = runtime.app.Suspend
	return runtime
}

func (r *tuiRuntime) run() error {
	for _, view := range tuiDataViews(r.state) {
		var commands []tuiCmd
		r.state, commands = requestPanelRefresh(r.state, view)
		r.submitCommands(commands)
	}
	if r.state.Active == viewTop {
		var commands []tuiCmd
		r.state, commands = requestPanelRefresh(r.state, viewTop)
		r.submitCommands(commands)
	}
	r.render()
	go r.pump()
	go r.coordinateShutdown()
	if r.beforeAppRun != nil {
		r.beforeAppRun()
	}
	err := r.app.Run()
	close(r.appRunDone)
	r.cancel()
	<-r.coordDone
	return err
}

func (r *tuiRuntime) buildWidgets() {
	if r.isOverview {
		r.buildOverviewWidgets()
		return
	}
	if r.isBoard {
		r.buildBoardWidgets()
		return
	}
	r.tabs = tview.NewTextView().SetDynamicColors(true)
	r.panelPages = tview.NewPages()
	for _, view := range r.runtimeViews() {
		if view == viewInsights {
			r.insights = tview.NewTextView().SetWrap(true)
			r.insights.SetBorder(true).SetTitle(" Insight gauges ")
			r.panelPages.AddPage(string(view), r.insights, true, false)
			continue
		}
		table := tview.NewTable().SetSelectable(true, false).SetFixed(1, 0)
		table.SetBorder(true).SetTitle(" " + strings.Title(string(view)) + " ") //nolint:staticcheck
		r.tables[view] = table
		if view == viewTickets || view == viewFindings || view == viewLeases || view == viewReady {
			selectedView := view
			table.SetSelectionChangedFunc(func(row, _ int) {
				model := r.state.Panels[selectedView].Model
				if row < 1 || row > len(model.Rows) {
					return
				}
				var commands []tuiCmd
				r.state, commands = onTUISelect(r.state, selectedView, model.Rows[row-1].ID)
				r.submitCommands(commands)
			})
		}
		footer := tview.NewTextView().SetWrap(false)
		r.footers[view] = footer
		var content tview.Primitive
		switch view {
		case viewTop:
			r.topBar = tview.NewTextView().SetDynamicColors(true).SetWrap(false)
			r.topBar.SetBorder(true).SetTitle(topRAMPanelTitle(""))
			r.topCPUBar = tview.NewTextView().SetDynamicColors(true).SetWrap(false)
			r.topCPUBar.SetBorder(true).SetTitle(" System CPU ")
			r.topVRAMBar = tview.NewTextView().SetDynamicColors(true).SetWrap(false)
			r.topVRAMBar.SetBorder(true).SetTitle(" System VRAM ")
			r.topFilterInput = tview.NewInputField().SetLabel("/ ")
			r.topFilterInput.SetDoneFunc(func(key tcell.Key) {
				switch key {
				case tcell.KeyEnter:
					r.applyTopFilter(r.topFilterInput.GetText())
				case tcell.KeyEscape:
					r.topFilterInput.SetText("")
					r.applyTopFilter("")
				}
			})
			r.topDetailPane = tview.NewTextView().SetDynamicColors(false).SetWrap(true).SetScrollable(true)
			r.topDetailPane.SetBorder(true).SetTitle(" Inspector ")
			r.topKeyLegend = tview.NewTextView().SetWrap(false)
			table.SetSelectionChangedFunc(func(row, _ int) {
				if r.placing {
					return
				}
				r.state = onTopHighlight(r.state, row)
				r.syncTopDetailOnSelection()
			})
			flex := tview.NewFlex().SetDirection(tview.FlexRow).
				AddItem(r.topBar, topRAMBarHeight, 0, false).
				AddItem(r.topCPUBar, topCPUBarHeight, 0, false).
				AddItem(r.topVRAMBar, topVRAMBarHeight, 0, false).
				AddItem(table, 0, 1, true).
				AddItem(r.topFilterInput, 0, 0, false).
				AddItem(r.topDetailPane, 0, 0, false).
				AddItem(footer, 1, 0, false).
				AddItem(r.topKeyLegend, 1, 0, false)
			r.topFlexes = map[tuiView]*tview.Flex{view: flex}
			content = flex
		case viewTiers, viewAlloc, viewStats:
			// The filter line, the inspector and the legend are the Jobs view's own
			// widgets: only one of the views is ever drawn.
			rows := func() []tableRow { return r.state.Panels[view].Model.Rows }
			var drawn tview.Primitive = table
			switch view {
			case viewTiers:
				drawn = bandTable{Table: table, rows: rows, drag: func() tierDrag { return r.state.Mouse.Drag }}
			case viewAlloc:
				drawn = barTable{Table: table, rows: rows}
			}
			table.SetSelectionChangedFunc(func(row, _ int) {
				if !r.placing {
					r.state = onTiersHighlight(r.state, row)
					r.syncTopDetailOnSelection()
				}
			})
			flex := tview.NewFlex().SetDirection(tview.FlexRow).
				AddItem(drawn, 0, 1, true).
				AddItem(r.topFilterInput, 0, 0, false).
				AddItem(r.topDetailPane, 0, 0, false).
				AddItem(footer, 1, 0, false).
				AddItem(r.topKeyLegend, 1, 0, false)
			r.topFlexes[view] = flex
			content = flex
		case viewTickets, viewFindings:
			detail := tview.NewTextView().SetWrap(true).SetScrollable(true)
			detail.SetBorder(true).SetTitle(" Detail ")
			r.details[view] = detail
			content = tview.NewFlex().
				AddItem(tview.NewFlex().SetDirection(tview.FlexRow).AddItem(table, 0, 1, true).AddItem(footer, 1, 0, false), 0, 2, true).
				AddItem(detail, 0, 1, false)
		default:
			content = tview.NewFlex().SetDirection(tview.FlexRow).AddItem(table, 0, 1, true).AddItem(footer, 1, 0, false)
		}
		r.panelPages.AddPage(string(view), content, true, false)
	}
	r.namesNotice = tview.NewTextView().SetWrap(false).SetTextColor(tcell.ColorYellow)
	r.dashboard = tview.NewFlex().SetDirection(tview.FlexRow).
		AddItem(r.tabs, 1, 0, false).
		AddItem(r.namesNotice, 0, 0, false).
		AddItem(r.panelPages, 0, 1, true)
	r.paletteList = r.makePaletteList()
	r.outerPages = tview.NewPages().
		AddPage(dashboardPage, dashboardFrame{Flex: r.dashboard, inFront: r.dashboardInFront}, true, true).
		AddPage(palettePage, centeredPrimitive(r.paletteList, 80, 22), true, false)
	r.app.SetRoot(r.outerPages, true)
	r.app.SetInputCapture(r.captureInput)
	r.app.EnableMouse(true).SetMouseCapture(r.captureMouse)
	r.app.SetBeforeDrawFunc(func(screen tcell.Screen) bool {
		width, height := screen.Size()
		if size := [2]int{width, height}; size != r.screenSize {
			r.screenSize = size
			// tview holds its lock here, so nothing that moves the focus may run:
			// the text only, not render().
			if r.state.Mouse.Drag.Owner != "" {
				r.state = dropDrag(r.state, "the terminal was resized")
				r.footers[viewTiers].SetText(filterNote(r.state) + tiersFooter(r.state))
			}
			r.renderTabLine()
		}
		return false
	})
}

func handleConfirmKey(event *tcell.EventKey, allowN bool, confirmBtn, cancelBtn *tview.Button, onConfirm, onCancel func()) *tcell.EventKey {
	if event.Key() == tcell.KeyEscape || (allowN && event.Key() == tcell.KeyRune && event.Rune() == 'n') {
		if onCancel != nil {
			onCancel()
		}
		return nil
	}
	if event.Key() == tcell.KeyRune && event.Rune() == 'y' {
		return nil
	}
	if event.Key() == tcell.KeyEnter {
		switch {
		case cancelBtn != nil && cancelBtn.HasFocus() && onCancel != nil:
			onCancel()
		case confirmBtn != nil && confirmBtn.HasFocus() && onConfirm != nil:
			onConfirm()
		}
		return nil
	}
	return event
}

func (r *tuiRuntime) captureInput(event *tcell.EventKey) *tcell.EventKey {
	if r.state.ExecuteOpen {
		if event.Key() == tcell.KeyEscape && r.executeCancelAction != nil && !r.state.ExecuteRunning {
			r.executeCancelAction()
			return nil
		}
		if r.state.ExecuteConfirm != nil {
			return handleConfirmKey(event, false, r.executeConfirmButton, r.executeCancelButton, r.executeConfirmAction, r.executeCancelAction)
		}
		if event.Key() == tcell.KeyEnter && r.executeSubmit != nil && r.executeSubmitButton != nil && r.executeSubmitButton.HasFocus() {
			r.executeSubmit()
			return nil
		}
		return event
	}
	if r.state.PaletteOpen {
		if r.state.PaletteConfirm != nil {
			return handleConfirmKey(event, true, r.paletteConfirmButton, r.paletteCancelButton, r.paletteConfirmAction, r.paletteCancelAction)
		}
		if r.state.PaletteDispatching && event.Key() == tcell.KeyEnter {
			return nil
		}
		if event.Key() == tcell.KeyEnter && r.paletteSubmit != nil && r.paletteSubmitButton != nil && r.paletteSubmitButton.HasFocus() {
			r.paletteSubmit()
			return nil
		}
		return event
	}
	if isTopView(r.state.Active) && r.state.Top.FilterInputOpen {
		return event
	}
	if r.state.TopKill.ScopeID != "" && event.Key() != tcell.KeyRune {
		r.state = onTopKillDisarm(r.state)
		r.render()
	}
	key := event.Rune()
	switch event.Key() {
	case tcell.KeyTab:
		key = keyTab
	case tcell.KeyEnter:
		key = keyEnter
	case tcell.KeyEscape:
		key = keyEscape
	}
	if key == 0 {
		if isTopView(r.state.Active) && r.resumeHighlight(event.Key()) {
			return nil
		}
		return event
	}
	r.pressKey(key)
	return nil
}

// pressKey runs one key, whether typed or clicked in the key bar.
func (r *tuiRuntime) pressKey(key rune) {
	var commands []tuiCmd
	r.state, commands = onTUIKey(r.state, key, r.descriptors)
	if key == 'r' && r.state.Active == viewTop && r.state.Top.LogTailOpen {
		r.topLogTailLoaded = ""
	}
	if key == 'M' {
		r.app.EnableMouse(!r.state.Mouse.Off)
	}
	r.render()
	r.submitCommands(commands)
	switch {
	case key == ':' && r.state.PaletteOpen:
		r.showPaletteList()
	case key == 'x' && r.state.ExecuteOpen:
		r.showExecuteList()
	case r.state.InlineError != "":
		r.showPaletteResult("ERROR "+r.state.InlineError, "")
	case r.state.InlineAction != nil:
		switch {
		case r.state.PaletteConfirm != nil:
			r.showPaletteConfirmation()
		case r.state.InlineAction.Stage == inlineStagePicker:
			r.showInlinePicker()
		case r.state.InlineAction.Stage == inlineStageMiniForm:
			r.showInlineMiniForm()
		}
	}
}

func (r *tuiRuntime) submitCommands(commands []tuiCmd) {
	for _, command := range commands {
		if command.Kind == cmdQuit {
			r.cancel()
			return
		}
		r.executor.submit(command)
	}
}

func (r *tuiRuntime) pump() {
	defer close(r.pumpDone)
	for {
		select {
		case <-r.ctx.Done():
			return
		case message := <-r.executor.messages:
			if r.queueUpdateStarted != nil {
				select {
				case r.queueUpdateStarted <- struct{}{}:
				default:
				}
			}
			done := make(chan struct{})
			go func() {
				r.app.QueueUpdateDraw(func() {
					if r.state.ShuttingDown {
						return
					}
					r.applyAsync(message)
					r.render()
				})
				close(done)
			}()
			select {
			case <-done:
			case <-r.ctx.Done():
				return
			}
		}
	}
}

func (r *tuiRuntime) applyAsync(message tuiMessage) {
	var commands []tuiCmd
	switch message.Kind {
	case msgFetchResult:
		r.state, commands = onTUIFetchResult(r.state, message.Fetch)
	case msgRefreshDue:
		if message.View == viewTop && r.state.Top.Paused {
			delete(r.state.PendingRefresh, viewTop)
			return
		}
		r.state, commands = onTUIRefreshDue(r.state, message.View)
	case msgWatchBatch:
		r.state, commands = onTUIWatchBatch(r.state, message.Events, message.Cursor, r.descriptors)
	case msgEOF:
		r.state, commands = onTUIEOF(r.state)
	case msgWatchError:
		if r.state.Board != nil {
			r.state.Board.WatchError = message.Code
		} else {
			panel := r.state.Panels[viewEvents]
			panel.Status, panel.ErrorCode = panelError, message.Code
			r.state.Panels[viewEvents] = panel
		}
	case msgBoardSearchResult:
		r.state, commands = onBoardSearchResult(r.state, message.BoardSearch)
	case msgBoardGetResult:
		r.state, commands = onBoardGetResult(r.state, message.BoardGet)
	case msgBoardDetailDue:
		r.state, commands = onBoardDetailDue(r.state)
	case msgBoardTranslateResult:
		r.state, commands = onBoardTranslateResult(r.state, message.Translate)
	case msgPaletteResult:
		direct := r.state.PaletteDispatching && r.state.PaletteDirect
		if message.PaletteOutcome == paletteApplied && r.state.PaletteDispatchedVerb == topTierVerb {
			r.state = onTierSet(r.state, message.PaletteData)
		}
		if strings.Contains(message.PaletteResult, "E_CONFINE_SESSION_TIERS_FULL") {
			message.PaletteResult += "\n\nIn the Tiers view, m on a dimmed row clears the tier of a session that has run nothing for a day."
		}
		r.state, commands = onPaletteResult(r.state, message.PaletteOutcome, r.descriptors)
		if r.state.PaletteOpen || (direct && message.PaletteOutcome != paletteApplied) {
			r.showPaletteResult(message.PaletteResult, message.PaletteDetails)
		}
	case msgDetailResult:
		r.state, commands = onTUIDetailResult(r.state, message.Detail)
	case msgExecuteResume:
		r.state, commands = onExecuteResume(r.state)
	}
	r.submitCommands(commands)
}

// coordinateShutdown joins executor and pump off the UI goroutine, then queues
// app.Stop via QueueUpdate so an early cancel cannot drop an injected screen or
// panic on an uninitialised screen after a failed app.Run().
func (r *tuiRuntime) coordinateShutdown() {
	defer close(r.coordDone)
	<-r.ctx.Done()
	r.executor.wait()
	<-r.pumpDone
	select {
	case <-r.appRunDone:
		return
	default:
	}
	go r.app.QueueUpdate(r.app.Stop)
}

func (r *tuiRuntime) runtimeViews() []tuiView {
	if len(r.views) == 0 {
		return allViews
	}
	return r.views
}

func (r *tuiRuntime) render() {
	if r.isOverview {
		r.renderOverview()
		return
	}
	if r.isBoard {
		r.renderBoard()
		return
	}
	r.renderTabLine()
	view := r.state.Active
	// Only a change of view: switching gives the table the keyboard, and a refresh
	// must not take it from an open filter line.
	if shown, _ := r.panelPages.GetFrontPage(); shown != string(view) {
		r.panelPages.SwitchToPage(string(view))
	}
	lines := 0
	if why := namesUnread(r.state); isTopView(view) && why != "" {
		lines = 1
		r.namesNotice.SetText("no tmux window names: " + topPrintable(why) + "; a dimmed session name is its last recorded one")
	}
	r.dashboard.ResizeItem(r.namesNotice, lines, 0)
	panel := r.state.Panels[view]
	model := panel.Model
	switch view {
	case viewInsights:
		r.renderInsights(panel)
		return
	case viewEvents:
		model = eventViewModel(r.state.Events)
	case viewTop:
		r.renderTopBar(r.topBar, model.Bar, panel)
		r.renderTopBar(r.topCPUBar, model.CPUBar, panel)
		r.renderTopBar(r.topVRAMBar, model.VRAMBar, panel)
		if r.state.Top.Notice != "" {
			model.Footer = r.state.Top.Notice + " | " + model.Footer
		}
	case viewTiers:
		model.Footer = tiersFooter(r.state)
		panel.Status = panelReady
	case viewAlloc, viewStats:
		if r.state.Top.Notice != "" {
			model.Footer = r.state.Top.Notice + " | " + model.Footer
		}
		if list := r.state.Panels[viewTop]; view == viewAlloc && list.Status == panelError {
			model.Footer = "ERROR " + list.ErrorCode + ": the job list was not read | " + model.Footer
		}
		panel.Status = panelReady
	}
	if isTopView(view) {
		model.Footer = filterNote(r.state) + model.Footer
	}
	r.renderTable(view, model, panel)
	if isTopView(view) {
		r.placeHighlight(r.tables[view], rowIndexOf(model.Rows, panel.SelectedID)+1)
		r.renderTopControls()
	}
}

func rowIndexOf(rows []tableRow, id string) int {
	return slices.IndexFunc(rows, func(row tableRow) bool { return id != "" && row.ID == id })
}

// placeHighlight puts a refilled table's highlight on row, the remembered
// selection's place now, or hides it for row 0 (nothing is selected). The scroll
// position is kept: the view follows the highlight only if it was in view, so a
// refresh does not undo a wheel scroll.
func (r *tuiRuntime) placeHighlight(table *tview.Table, row int) {
	current, _ := table.GetSelection()
	offset, column := table.GetOffset()
	// SetOffset also stops tview from following the end of the list, which it
	// starts to do as soon as a table is drawn shorter than its box.
	table.SetOffset(offset, column)
	if row == 0 {
		table.SetSelectable(false, false)
		return
	}
	if row == current {
		table.SetSelectable(true, false)
		return
	}
	_, _, _, height := table.GetInnerRect()
	inView := current < 1 || (current > offset && current < offset+height)
	// tview scrolls to a new selection only while rows are selectable; the next
	// render (or resumeHighlight) makes them selectable again.
	table.SetSelectable(inView, false)
	r.placing = true
	table.Select(row, 0)
	r.placing = false
}

// resumeHighlight prepares a top view's table for a navigation key. With nothing
// selected the key selects the row where the lost job was and goes no further.
func (r *tuiRuntime) resumeHighlight(key tcell.Key) bool {
	switch key {
	case tcell.KeyUp, tcell.KeyDown, tcell.KeyPgUp, tcell.KeyPgDn, tcell.KeyHome, tcell.KeyEnd:
	default:
		return false
	}
	rows := len(r.state.Panels[r.state.Active].Model.Rows)
	if rows == 0 || r.state.Active == viewStats { // its lines are not rows to select
		return false
	}
	table := r.tables[r.state.Active]
	table.SetSelectable(true, false)
	if r.state.Panels[r.state.Active].SelectedID != "" {
		return false
	}
	current, _ := table.GetSelection()
	table.Select(max(1, min(current, rows)), 0)
	r.render()
	return true
}

func (r *tuiRuntime) renderTabLine() {
	views := r.runtimeViews()
	tabNames := make([]string, 0, len(views))
	r.tabHints, r.legendHints = nil, nil
	column := 0
	for index, view := range views {
		title := strings.Title(string(view)) //nolint:staticcheck
		if view == viewTop && r.state.Projectless {
			title = "Jobs"
		}
		name := fmt.Sprintf("%d:%s", index+1, title)
		if view == r.state.Active {
			name = "[black:white] " + name + " [-:-]"
		}
		tabNames = append(tabNames, name)
		width := tview.TaggedStringWidth(name)
		r.tabHints = append(r.tabHints, barHint{Column: column, Width: width, Key: rune('1' + index)})
		column += width + len("  ")
	}
	line := strings.Join(tabNames, "  ")
	switch arm := r.state.TopKill; {
	case r.state.Active == viewTop && arm.ScopeID != "":
		action := "KILL"
		if arm.Queued {
			action = "CANCEL"
		}
		line = "[red::b]" + action + " ARMED:[-:-:-] " + tview.Escape(arm.Job) + " · K again to confirm, any other key cancels"
		r.tabHints = nil
	case isTopView(r.state.Active):
		const gap = "   "
		keys := topKeys(r.state)
		bar, hints := topKeyBar(keys, false, "  ", tview.TaggedStringWidth(line)+len(gap), r.screenSize[0])
		line += gap + bar
		r.tabHints = append(r.tabHints, hints...)
		legend, hints := topKeyBar(keys, true, " · ", 0, r.screenSize[0])
		r.topKeyLegend.SetText(legend)
		r.legendHints = hints
	case r.canExecute:
		line += "    r refresh  : palette  x execute  q quit"
	default:
		line += "    r refresh  : palette  q quit"
	}
	r.tabs.SetText(line)
}

func topBarNouns(bar *topBar) (resource, total, claim, free string) {
	resource, total, claim, free = "RAM", "total", "reserved", "free"
	switch bar.Kind {
	case topBarCPU:
		resource, total, claim, free = "CPU", "capacity", "slice", "idle"
	case topBarVRAM:
		resource = "VRAM"
	}
	if bar.TotalIsBudget {
		total, free = "budget", "unreserved"
	}
	return resource, total, claim, free
}

func (r *tuiRuntime) renderTopBar(target *tview.TextView, bar *topBar, panel panelState) {
	if target == nil {
		return
	}
	if target == r.topBar || (bar != nil && bar.Kind == topBarRAM) {
		lane := ""
		if bar != nil {
			lane = bar.Lane
		}
		align := tview.AlignCenter
		if lane != "" {
			align = tview.AlignLeft
		}
		target.SetTitle(topRAMPanelTitle(lane)).SetTitleAlign(align)
	}
	var out strings.Builder
	if panel.Status == panelError {
		fmt.Fprintf(&out, "ERROR %s\n", panel.ErrorCode)
	}
	switch {
	case bar == nil:
		out.WriteString("loading…")
	case !bar.Evaluated:
		fmt.Fprintf(&out, "UNEVALUATED: %s", bar.Reason)
	default:
		_, _, width, _ := target.GetInnerRect()
		if width < topBarMinColumns {
			fmt.Fprintf(&out, "terminal too narrow for the bar (%d columns, %d needed)", width, topBarMinColumns)
			target.SetText(out.String())
			return
		}
		for _, cell := range topBarCells(bar, width) {
			switch {
			case cell.Marker != "":
				fmt.Fprintf(&out, "[%s]%s[-]", topColourMarker, topMarkerGlyph(cell.Marker))
			case cell.Colour != "":
				fmt.Fprintf(&out, "[%s]%s[-]", cell.Colour, topBarGlyph(cell))
			default:
				out.WriteByte(' ')
			}
		}
		out.WriteByte('\n')
		out.WriteString(topBarLegend(bar))
		if legend := topMarkerLegend(bar); legend != "" {
			out.WriteString("\n" + legend)
		}
		if bar.Overcommitted {
			resource, _, claim, _ := topBarNouns(bar)
			if bar.TotalIsBudget {
				fmt.Fprintf(&out, "\nOVER-SUBSCRIBED: %s %s exceeds the budget", claim, resource)
			} else {
				fmt.Fprintf(&out, "\nOVER-SUBSCRIBED: %s plus out-of-slice usage exceed the %s total", claim, resource)
			}
		}
		for _, note := range bar.Notes {
			out.WriteString("\n" + note)
		}
	}
	target.SetText(out.String())
}

func topBarLegend(bar *topBar) string {
	_, totalNoun, claimNoun, freeNoun := topBarNouns(bar)
	outside := "unevaluated"
	if bar.OutsideKnown {
		outside = topFormatQuantity(bar.Kind, bar.Outside)
	}
	legend := fmt.Sprintf("%s %s | %s %s%s | rest of system %s | %s %s",
		totalNoun, topFormatQuantity(bar.Kind, bar.Total),
		claimNoun, topFormatQuantity(bar.Kind, bar.Claimed), topShadeLegend(bar),
		outside, freeNoun, topFormatQuantity(bar.Kind, bar.Free))
	if bar.Kind == topBarRAM && bar.SliceUsageKnown {
		anon := max(bar.SliceAnonBytes, 0)
		cache := max(bar.SliceCacheBytes, 0)
		legend += fmt.Sprintf(" | slice used %s (%s anon + %s cache)",
			topFormatQuantity(bar.Kind, anon+cache),
			topFormatQuantity(bar.Kind, anon),
			topFormatQuantity(bar.Kind, cache))
	}
	return legend
}

func topRAMPanelTitle(lane string) string {
	if lane == "" {
		return " System RAM "
	}
	return " System RAM · " + lane + " "
}

func topMarkerGlyph(name string) string {
	switch name {
	case topMarkerSoft:
		return "┊"
	case topMarkerCeiling:
		return "╎"
	default:
		return "│"
	}
}

func topBarGlyph(cell topBarCell) string {
	switch cell.Fill {
	case topFillPeak:
		return topBarPeakGlyph
	case topFillIdle:
		return topBarIdleGlyph
	case topFillUnknown:
		return topBarUnknownGlyph
	default:
		return topBarSolidGlyph
	}
}

func topMarkerLegend(bar *topBar) string {
	if len(bar.Markers) == 0 {
		if bar.Kind != topBarRAM {
			return ""
		}
		return "no slice limit could be established"
	}
	parts := make([]string, 0, len(bar.Markers))
	for _, marker := range bar.Markers {
		parts = append(parts, fmt.Sprintf("%s %s %s", topMarkerGlyph(marker.Name), marker.Label, topFormatQuantity(bar.Kind, marker.At)))
	}
	return strings.Join(parts, "  ")
}

func topShadeLegend(bar *topBar) string {
	if bar == nil || bar.Kind != topBarRAM {
		return ""
	}
	hasKnown, hasUnknown, hasPeak := false, false, false
	for _, region := range bar.Regions {
		if region.Kind != topRegionScope {
			continue
		}
		if region.UsedKnown {
			hasKnown = true
			if region.PeakKnown && region.Peak > region.Used {
				hasPeak = true
			}
		} else {
			hasUnknown = true
		}
	}
	parts := make([]string, 0, 2)
	if hasKnown {
		clause := topBarSolidGlyph + " in use"
		if hasPeak {
			clause += ", " + topBarPeakGlyph + " peak reached"
		}
		parts = append(parts, clause+", "+topBarIdleGlyph+" reserved and idle")
	}
	if hasUnknown {
		parts = append(parts, topBarUnknownGlyph+" usage unevaluated")
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, "; ") + ")"
}

func (r *tuiRuntime) renderTable(view tuiView, model panelModel, panel panelState) {
	table := r.tables[view]
	table.Clear()
	for column, header := range model.Headers {
		if column == model.SortColumn {
			header += model.SortMarker
		}
		headerCell := tview.NewTableCell(header).SetSelectable(false).SetAttributes(tcell.AttrBold)
		if view == viewAlloc && column == allocBarColumn {
			headerCell.SetExpansion(1)
		}
		table.SetCell(0, column, headerCell)
	}
	for rowIndex, row := range model.Rows {
		for column, cell := range row.Cells {
			tableCell := tview.NewTableCell(cell)
			switch row.Style {
			case rowStyleBand: // bandTable draws the text across the row
				tableCell.SetText("").SetSelectable(false)
			case rowStyleDim:
				tableCell.SetAttributes(tcell.AttrDim)
			case "unevaluated":
				tableCell.SetTextColor(tcell.ColorYellow)
			case "expired":
				tableCell.SetTextColor(tcell.ColorRed)
			case "stale":
				tableCell.SetTextColor(tcell.ColorOrange)
			}
			if row.Colour != "" {
				tableCell.SetTextColor(tcell.GetColor(row.Colour))
			}
			if column < len(row.Styles) {
				switch row.Styles[column] {
				case cellDim:
					tableCell.SetAttributes(tcell.AttrDim)
				case cellWarn:
					tableCell.SetTextColor(tcell.ColorYellow)
				}
			}
			table.SetCell(rowIndex+1, column, tableCell)
		}
	}
	status := model.Footer
	switch panel.Status {
	case panelLoading:
		status = strings.TrimSpace(status + "  loading…")
	case panelError:
		status = strings.TrimSpace(status + "  ERROR " + panel.ErrorCode)
	}
	r.footers[view].SetText(status)
	if detail := r.details[view]; detail != nil {
		detail.SetText(model.Detail)
	}
	if view == viewEvents && len(model.Rows) > 0 {
		table.Select(len(model.Rows), 0)
	}
}

func (r *tuiRuntime) renderInsights(panel panelState) {
	var out strings.Builder
	if panel.Status == panelError {
		fmt.Fprintf(&out, "ERROR %s\n", panel.ErrorCode)
	} else if panel.Status == panelLoading {
		out.WriteString("loading…\n")
	}
	for _, tile := range panel.Model.Tiles {
		fmt.Fprintf(&out, "\n%s\n  %s", tile.Name, tile.Value)
		if tile.ErrorCode != "" {
			fmt.Fprintf(&out, " %s", tile.ErrorCode)
		}
		if tile.Reason != "" {
			fmt.Fprintf(&out, " — %s", tile.Reason)
		}
		if tile.Direction != "" {
			fmt.Fprintf(&out, "\n  direction: %s", tile.Direction)
		}
		if tile.Baseline != "" {
			fmt.Fprintf(&out, "  baseline: %s", tile.Baseline)
		}
		out.WriteByte('\n')
	}
	r.insights.SetText(out.String())
}

func (r *tuiRuntime) resetPaletteWidgets() {
	r.paletteSubmit, r.paletteSubmitButton = nil, nil
	r.paletteConfirmAction, r.paletteCancelAction = nil, nil
	r.paletteConfirmButton, r.paletteCancelButton = nil, nil
}

func (r *tuiRuntime) resetExecuteWidgets() {
	r.executeSubmit, r.executeSubmitButton = nil, nil
	r.executeConfirmAction, r.executeCancelAction = nil, nil
	r.executeConfirmButton, r.executeCancelButton = nil, nil
}

// focusActivePanel gives the keyboard back to the view, or to its filter line
// while that is open.
func (r *tuiRuntime) focusActivePanel() {
	if r.state.Top.FilterInputOpen && r.topFilterInput != nil {
		r.app.SetFocus(r.topFilterInput)
	} else if table := r.tables[r.state.Active]; table != nil {
		r.app.SetFocus(table)
	} else if r.insights != nil {
		r.app.SetFocus(r.insights)
	}
}

func (r *tuiRuntime) makePaletteList() *tview.List {
	list := tview.NewList().ShowSecondaryText(true)
	list.SetBorder(true).SetTitle(" Command palette ")
	for _, item := range buildPalette(r.descriptors) {
		entry := item
		marker := string(entry.Safety)
		if entry.Destructive {
			marker += " · DESTRUCTIVE"
		}
		list.AddItem(entryKey(entry), marker+" — "+entry.Summary, 0, func() { r.openPaletteEntry(entry) })
	}
	list.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEscape {
			r.closePalette()
			return nil
		}
		return event
	})
	return list
}

func (r *tuiRuntime) showOverlayPage(page string, focus tview.Primitive) {
	for _, other := range []string{palettePage, paletteConfirmPage, paletteResultPage, inlinePage, executePage, executeConfirmPage} {
		if other != page {
			r.outerPages.HidePage(other)
		}
	}
	r.outerPages.ShowPage(dashboardPage).ShowPage(page).SendToFront(page)
	if focus != nil {
		r.app.SetFocus(focus)
	}
}

func (r *tuiRuntime) hideOverlayPages() {
	for _, page := range []string{palettePage, paletteConfirmPage, paletteResultPage, inlinePage, executePage, executeConfirmPage} {
		r.outerPages.HidePage(page)
	}
	r.outerPages.ShowPage(dashboardPage).SendToFront(dashboardPage)
	r.focusActivePanel()
}

func (r *tuiRuntime) showPaletteList() {
	r.state.InlineAction, r.state.InlineError, r.state.PaletteOpen = nil, "", true
	r.showOverlayPage(palettePage, r.paletteList)
}

func (r *tuiRuntime) openPaletteEntry(entry paletteEntry) {
	if len(entry.Args) == 0 {
		request, err := parsePaletteRequest(entry, map[string]string{})
		if err != nil {
			r.showPaletteResult("ERROR "+err.Error(), "")
			return
		}
		r.submitPaletteEntry(entry, request)
		return
	}
	form := tview.NewForm()
	form.SetBorder(true).SetTitle(" " + entryKey(entry) + " ")
	fields := make(map[string]*tview.InputField, len(entry.Args))
	for _, arg := range entry.Args {
		label := arg.Spec.Name
		if arg.Required {
			label += " *"
		}
		field := tview.NewInputField().SetLabel(label + ": ")
		if len(arg.Spec.Enum) > 0 {
			field.SetPlaceholder(strings.Join(arg.Spec.Enum, "|"))
		}
		fields[arg.Spec.Name] = field
		form.AddFormItem(field)
	}
	buttonLabel := "Run"
	if entry.Safety != core.SafetyRead {
		buttonLabel = "Continue"
	}
	form.AddButton(buttonLabel, func() { r.paletteSubmit() })
	r.paletteSubmit = func() {
		values := make(map[string]string, len(fields))
		for name, field := range fields {
			values[name] = field.GetText()
		}
		request, err := parsePaletteRequest(entry, values)
		if err != nil {
			r.showPaletteResult("ERROR "+err.Error(), "")
			return
		}
		r.submitPaletteEntry(entry, request)
	}
	r.paletteSubmitButton = form.GetButton(0)
	form.AddButton("Cancel", r.showPaletteList)
	form.SetCancelFunc(r.showPaletteList)
	styleDialogButtons(form)
	r.outerPages.RemovePage(palettePage).AddPage(palettePage, centeredPrimitive(form, 80, len(entry.Args)+6), true, true)
	r.showOverlayPage(palettePage, form)
}

func (r *tuiRuntime) submitPaletteEntry(entry paletteEntry, request core.Request) {
	var commands []tuiCmd
	r.state, commands = onPaletteSubmit(r.state, entry, request)
	r.submitCommands(commands)
	if r.state.PaletteConfirm != nil {
		r.showPaletteConfirmation()
	} else if len(commands) > 0 {
		r.showPaletteResult("dispatching…", "")
	}
}

func (r *tuiRuntime) showPaletteConfirmation() {
	confirm := r.state.PaletteConfirm
	if confirm == nil || r.state.PaletteDispatching {
		return
	}
	form := tview.NewForm()
	r.paletteSubmit, r.paletteSubmitButton, r.paletteConfirmForm = nil, nil, form
	title := "Confirm mutation"
	if confirm.Destructive || confirm.Verb == "confine-kill" {
		title = "Confirm DESTRUCTIVE mutation"
	}
	var idField *tview.InputField
	if confirm.Destructive && confirm.ConfirmIDTarget != "" {
		idField = tview.NewInputField().SetLabel("Type " + confirm.ConfirmIDTarget + ": ")
		form.AddFormItem(idField)
	}
	r.paletteConfirmAction = func() {
		var commands []tuiCmd
		r.state, commands = onPaletteConfirm(r.state)
		if len(commands) == 0 {
			return
		}
		r.submitCommands(commands)
		r.showPaletteResult("dispatching…", "")
	}
	r.paletteCancelAction = func() {
		if r.state.InlineAction != nil {
			r.closeInline()
		} else {
			r.state, _ = onPaletteCancel(r.state)
			r.showPaletteList()
		}
	}
	form.AddButton("Confirm", r.paletteConfirmAction)
	form.AddButton("Cancel", r.paletteCancelAction)
	confirmButton := form.GetButton(0)
	r.paletteConfirmButton, r.paletteCancelButton = confirmButton, form.GetButton(1)
	confirmButton.SetDisabled(!paletteConfirmEnabled(confirm))
	if idField != nil {
		idField.SetChangedFunc(func(text string) {
			r.state = onPaletteConfirmTypedID(r.state, text)
			confirmButton.SetDisabled(!paletteConfirmEnabled(r.state.PaletteConfirm))
		})
	}
	cancel := r.paletteCancelAction
	form.SetCancelFunc(cancel)
	d := newDialog(title, paletteConfirmationText(confirm), form, "")
	previous := form.GetInputCapture()
	form.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEscape || (event.Key() == tcell.KeyRune && event.Rune() == 'n') {
			cancel()
			return nil
		}
		if event.Key() == tcell.KeyRune && event.Rune() == 'y' {
			return nil
		}
		return previous(event)
	})
	form.SetFocus(form.GetFormItemCount() + 1)
	r.outerPages.RemovePage(paletteConfirmPage).AddPage(paletteConfirmPage, d.page(), true, true)
	r.showOverlayPage(paletteConfirmPage, form)
	r.app.SetFocus(form.GetButton(1))
}

func paletteConfirmationText(confirm *paletteConfirm) string {
	if confirm == nil {
		return ""
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Safety: %s\nAction: %s\n", confirm.Safety, confirm.Verb)
	if confirm.Summary != "" {
		fmt.Fprintf(&out, "\n%s\n", confirm.Summary)
	}
	names := make([]string, 0, len(confirm.Request.Args))
	for name := range confirm.Request.Args {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) > 0 {
		out.WriteString("\nSends:")
		for _, name := range names {
			value := []rune(fmt.Sprint(confirm.Request.Args[name]))
			if len(value) > confirmArgLimit {
				value = append(value[:confirmArgLimit], '…')
			}
			fmt.Fprintf(&out, " %s=%s", name, string(value))
		}
		out.WriteByte('\n')
	}
	if confirm.ConfirmBlockedReason != "" {
		fmt.Fprintf(&out, "\n⚠ cannot confirm: %s\n", confirm.ConfirmBlockedReason)
	}
	return strings.TrimRight(out.String(), "\n")
}

func (r *tuiRuntime) showPaletteResult(text, details string) {
	r.resetPaletteWidgets()
	d := newDialog("Result", text, nil, details)
	d.body.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEscape {
			r.closePalette()
			return nil
		}
		return event
	})
	r.state.PaletteOpen = true
	r.outerPages.RemovePage(paletteResultPage).AddPage(paletteResultPage, d.page(), true, true)
	r.showOverlayPage(paletteResultPage, d.body)
}

func (r *tuiRuntime) closePalette() {
	r.state, _ = onPaletteCancel(r.state)
	r.state.PaletteOpen = false
	r.resetPaletteWidgets()
	r.hideOverlayPages()
}

func (r *tuiRuntime) showInlinePicker() {
	pending := r.state.InlineAction
	if pending == nil || pending.Stage != inlineStagePicker {
		return
	}
	list := tview.NewList().ShowSecondaryText(false)
	list.SetBorder(true).SetTitle(" " + pending.Action.Label + " — " + pending.TargetID + " ")
	for _, option := range pending.Options {
		value := option
		list.AddItem(value, "", 0, func() {
			var commands []tuiCmd
			r.state, commands = onInlineActionPick(r.state, value, r.descriptors)
			r.submitCommands(commands)
			switch {
			case r.state.InlineError != "":
				r.showPaletteResult("ERROR "+r.state.InlineError, "")
			case r.state.PaletteConfirm != nil:
				r.showPaletteConfirmation()
			case r.state.InlineAction != nil && r.state.InlineAction.Stage == inlineStageMiniForm:
				r.showInlineMiniForm()
			case len(commands) > 0 && !r.state.PaletteOpen:
				r.resetPaletteWidgets()
				r.hideOverlayPages()
			}
		})
	}
	list.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEscape {
			r.closeInline()
			return nil
		}
		return event
	})
	r.outerPages.RemovePage(inlinePage).AddPage(inlinePage, centeredPrimitive(list, 72, len(pending.Options)+4), true, true)
	r.showOverlayPage(inlinePage, list)
}

func (r *tuiRuntime) showInlineMiniForm() {
	pending := r.state.InlineAction
	if pending == nil || pending.Stage != inlineStageMiniForm {
		return
	}
	form := tview.NewForm()
	fields := make(map[string]*tview.InputField, len(pending.FormArgs))
	for _, name := range pending.FormArgs {
		field := tview.NewInputField().SetLabel(inlineMiniFormLabel(pending, name)).SetText(pending.Values[name])
		fields[name] = field
		form.AddFormItem(field)
	}
	form.AddButton("Continue", func() { r.paletteSubmit() })
	r.paletteSubmitButton = form.GetButton(0)
	form.AddButton("Cancel", r.closeInline)
	form.SetCancelFunc(r.closeInline)
	d := newDialog(inlineMiniFormTitle(pending), inlineMiniFormBody(pending), form, "")
	for _, field := range fields {
		field.SetChangedFunc(func(string) { d.setNotice("") })
	}
	r.paletteSubmit = func() {
		values := make(map[string]string, len(fields))
		for name, field := range fields {
			values[name] = field.GetText()
		}
		var commands []tuiCmd
		r.state, commands = onInlineMiniFormSubmit(r.state, values, r.descriptors)
		r.submitCommands(commands)
		switch {
		case r.state.InlineError != "" && r.state.InlineAction != nil && r.state.InlineAction.Stage == inlineStageMiniForm:
			d.setNotice(r.state.InlineError)
			form.SetFocus(0)
			r.app.SetFocus(form)
		case r.state.InlineError != "":
			r.showPaletteResult("ERROR "+r.state.InlineError, "")
		case r.state.PaletteConfirm != nil:
			r.showPaletteConfirmation()
		case len(commands) > 0 && !r.state.PaletteOpen:
			r.resetPaletteWidgets()
			r.hideOverlayPages()
		}
	}
	r.outerPages.RemovePage(inlinePage).AddPage(inlinePage, d.page(), true, true)
	r.showOverlayPage(inlinePage, form)
}

func (r *tuiRuntime) closeInline() {
	r.state, _ = onInlineActionCancel(r.state)
	r.resetPaletteWidgets()
	r.hideOverlayPages()
}

func (r *tuiRuntime) showExecuteList() {
	r.state = onExecuteOpen(r.state)
	list := tview.NewList().ShowSecondaryText(true)
	list.SetBorder(true).SetTitle(" Foreground execute ")
	for _, item := range buildExecuteList(r.descriptors, r.canExecute) {
		entry := item
		label, secondary := entry.Verb, entry.Summary
		if entry.PrintOnly {
			secondary = "PRINT ONLY — " + secondary
		}
		if !entry.Enabled {
			label, secondary = "[gray]"+entry.Verb+"[-]", "[gray]"+entry.Unavailable
		}
		list.AddItem(label, secondary, 0, func() {
			r.state = onExecuteSelect(r.state, entry)
			if r.state.ExecuteError != "" {
				list.SetTitle(" Foreground execute — " + r.state.ExecuteError + " ")
				return
			}
			r.showExecuteArgForm()
		})
	}
	r.executeCancelAction = r.closeExecute
	list.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEscape {
			r.closeExecute()
			return nil
		}
		return event
	})
	r.outerPages.RemovePage(executePage).AddPage(executePage, centeredPrimitive(list, 84, 12), true, true)
	r.showOverlayPage(executePage, list)
}

func (r *tuiRuntime) showExecuteArgForm() {
	entry := r.state.ExecuteSelected
	if entry == nil {
		return
	}
	form := tview.NewForm()
	field := tview.NewInputField().SetLabel("arguments (include --): ").SetPlaceholder("-- command arg")
	form.AddFormItem(field).SetBorder(true).SetTitle(" " + entry.Verb + " foreground arguments ")
	r.executeSubmit = func() {
		var err error
		r.state, err = onExecuteSubmit(r.state, field.GetText())
		if err != nil {
			form.SetTitle(" " + entry.Verb + " — " + err.Error() + " ")
			return
		}
		r.showExecuteConfirmation()
	}
	form.AddButton("Continue", func() { r.executeSubmit() })
	r.executeSubmitButton, r.executeCancelAction = form.GetButton(0), r.closeExecute
	form.AddButton("Cancel", r.closeExecute).SetCancelFunc(r.closeExecute)
	r.outerPages.RemovePage(executePage).AddPage(executePage, centeredPrimitive(form, 92, 8), true, true)
	r.showOverlayPage(executePage, form)
}

func (r *tuiRuntime) showExecuteConfirmation() {
	launch := r.state.ExecuteConfirm
	if launch == nil || r.state.ExecuteRunning {
		return
	}
	text := launch.Entry.Verb + "\n\n" + executeRequestText(launch.Request)
	if launch.Entry.PrintOnly {
		text = "PRINT ONLY — no command will be launched\n\n" + launch.ConfineText
	}
	details := tview.NewTextView().SetWrap(true).SetText(text)
	details.SetBorder(true).SetTitle(" Resolved foreground request ")
	form := tview.NewForm()
	form.SetBorder(true).SetTitle(" Confirm foreground action ")
	r.executeSubmit, r.executeSubmitButton = nil, nil
	r.executeConfirmAction, r.executeCancelAction = r.confirmExecuteOnUI, r.closeExecute
	form.AddButton("Confirm", r.executeConfirmAction).AddButton("Cancel", r.executeCancelAction)
	r.executeConfirmButton, r.executeCancelButton = form.GetButton(0), form.GetButton(1)
	form.SetCancelFunc(r.executeCancelAction)
	form.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEscape {
			r.executeCancelAction()
			return nil
		}
		if event.Key() == tcell.KeyRune && event.Rune() == 'y' {
			return nil
		}
		return event
	})
	form.SetFocus(1)
	content := tview.NewFlex().SetDirection(tview.FlexRow).AddItem(details, 0, 1, false).AddItem(form, 5, 0, true)
	r.outerPages.RemovePage(executeConfirmPage).AddPage(executeConfirmPage, centeredPrimitive(content, 94, 24), true, true)
	r.showOverlayPage(executeConfirmPage, form)
	r.app.SetFocus(form.GetButton(1))
}

func executeRequestText(request core.Request) string {
	var out strings.Builder
	fmt.Fprintf(&out, "verb: %s\n", request.Verb)
	names := make([]string, 0, len(request.Args))
	for name := range request.Args {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(&out, "%s → %v\n", name, request.Args[name])
	}
	return out.String()
}

func (r *tuiRuntime) confirmExecuteOnUI() {
	if !r.executeRunning.CompareAndSwap(false, true) {
		return
	}
	var launch *executeLaunch
	r.state, launch = onExecuteConfirm(r.state)
	if launch == nil {
		r.executeRunning.Store(false)
		return
	}
	r.executeLaunchOnUIGuarded(*launch)
}

func (r *tuiRuntime) executeLaunchOnUIGuarded(launch executeLaunch) {
	stdin, stdout, stderr := r.stdin, r.stdout, r.stderr
	if stdin == nil {
		stdin = strings.NewReader("\n")
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	defer func() {
		r.state = onExecuteComplete(r.state)
		r.resetExecuteWidgets()
		r.hideOverlayPages()
		r.render()
		r.executeRunning.Store(false)
	}()
	callback := func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				_, _ = fmt.Fprintf(stderr, "E_INTERNAL: execute callback panic: %v\n", recovered)
			}
			_, _ = fmt.Fprint(stdout, "\nPress Enter to return to AIRA…")
			_, _ = bufio.NewReader(stdin).ReadString('\n')
		}()
		report := dispatchExecuteLaunch(r.ctx, r.executeDispatcher, r.scope, launch)
		_, _ = fmt.Fprintf(stdout, "\n%s\n", report.String())
	}
	if r.suspend == nil || !r.suspend(callback) {
		_, _ = fmt.Fprintln(stderr, "E_TUI_EXECUTE_SUSPEND: not launched; terminal suspension failed")
		return
	}
	r.app.Sync()
	r.applyAsync(tuiMessage{Kind: msgExecuteResume})
}

func (r *tuiRuntime) closeExecute() {
	r.state = onExecuteCancel(r.state)
	r.resetExecuteWidgets()
	r.hideOverlayPages()
}

func centeredPrimitive(primitive tview.Primitive, width, height int) tview.Primitive {
	return &dialogFrame{
		Box:     tview.NewBox(),
		content: primitive,
		size: func(maxWidth, maxHeight int) (int, int) {
			return min(width, maxWidth), min(height, maxHeight)
		},
	}
}

func topTableTitle(top topTick) string {
	badges := make([]string, 0, 3)
	if top.Paused {
		badges = append(badges, tview.Escape("[PAUSED · Space to resume]"))
	}
	if top.Only != (topLimit{}) {
		badges = append(badges, tview.Escape("[only "+top.Only.Label+" · Esc shows all]"))
	}
	if len(badges) == 0 {
		return " Top "
	}
	return " Top " + strings.Join(badges, " ") + " "
}

// filterNote starts a top view's footer while a filter is on.
func filterNote(state tuiState) string {
	text := *viewFilter(&state)
	if text == "" {
		return ""
	}
	model := state.Panels[state.Active].Model
	return fmt.Sprintf("filter %q: %d of %d shown (Esc clears) | ", topBounded(text, tiersNameRunes), model.Shown, model.Total)
}

func (r *tuiRuntime) applyTopFilter(filterText string) {
	r.state = onTopFilterSet(r.state, filterText)
	r.topFilterWasOpen = false
	if !r.state.Top.Paused && r.state.Top.lastSnapshot == nil {
		var commands []tuiCmd
		r.state, commands = requestPanelRefresh(r.state, viewTop)
		r.submitCommands(commands)
	}
	r.render()
	r.focusActivePanel()
}

func (r *tuiRuntime) renderTopControls() {
	flex := r.topFlexes[r.state.Active]
	if flex == nil {
		return
	}
	title := topTableTitle(r.state.Top)
	switch r.state.Active {
	case viewTiers:
		title = tiersTitle(r.state)
	case viewAlloc:
		title = allocTitle(r.state.Alloc)
	case viewStats:
		title = statsTitle(r.state.Stats)
	}
	if table := r.tables[r.state.Active]; table != nil {
		table.SetTitle(title)
	}
	if r.topFilterInput != nil {
		if r.state.Top.FilterInputOpen {
			flex.ResizeItem(r.topFilterInput, 1, 0)
			if !r.topFilterWasOpen {
				r.topFilterInput.SetText(*viewFilter(&r.state))
				r.app.SetFocus(r.topFilterInput)
			}
			r.topFilterWasOpen = true
		} else {
			flex.ResizeItem(r.topFilterInput, 0, 0)
			if r.topFilterWasOpen {
				r.topFilterWasOpen = false
				r.focusActivePanel()
			}
		}
	}
	if r.topDetailPane != nil {
		if r.state.Top.InspectorOpen && r.state.Active != viewStats || r.logTailShown() {
			flex.ResizeItem(r.topDetailPane, topDetailPaneRows, 0)
			if r.logTailShown() {
				r.maybeFetchTopLogTail()
			}
			r.renderTopDetailPane()
		} else {
			flex.ResizeItem(r.topDetailPane, 0, 0)
			r.topLogTailFetching = ""
			r.topLogTailLoaded = ""
		}
	}
}

// logTailShown: the log tail follows a job, so only the Jobs view shows it.
func (r *tuiRuntime) logTailShown() bool { return r.state.Top.LogTailOpen && r.state.Active == viewTop }

func (r *tuiRuntime) syncTopDetailOnSelection() {
	if r.logTailShown() {
		r.state.Top.LogTailScopeID = r.state.Panels[viewTop].SelectedID
		r.maybeFetchTopLogTail()
		r.renderTopDetailPane()
		return
	}
	if r.state.Top.InspectorOpen {
		r.renderTopDetailPane()
	}
}

func (r *tuiRuntime) renderTopDetailPane() {
	if r.topDetailPane == nil {
		return
	}
	if r.logTailShown() {
		scopeID := r.topLogTailTargetScope()
		if scopeID == "" {
			r.topDetailPane.SetTitle(" Log tail ")
			r.topDetailPane.SetText("no job selected")
			return
		}
		r.topDetailPane.SetTitle(" Log tail · " + topPrintable(scopeID) + " ")
		r.topDetailPane.SetText(r.state.Top.LogTailText)
		return
	}
	if r.state.Top.InspectorOpen {
		panel := r.state.Panels[r.state.Active]
		row, ok := inlineSelectedRow(panel, panel.SelectedID)
		if !ok {
			r.topDetailPane.SetTitle(" Inspector ")
			r.topDetailPane.SetText("nothing selected")
			return
		}
		r.topDetailPane.SetTitle(" Inspector · " + topPrintable(row.ID) + " ")
		text := row.InspectorText
		if text == "" {
			text = row.ConfirmText
		}
		if text == "" {
			text = row.ID
		}
		r.topDetailPane.SetText(text)
	}
}

func (r *tuiRuntime) topLogTailTargetScope() string {
	if r.state.Top.LogTailScopeID != "" {
		return r.state.Top.LogTailScopeID
	}
	return r.state.Panels[viewTop].SelectedID
}

func (r *tuiRuntime) resolveConfineDetachDir() string {
	if r.confineDetachDir != "" {
		return r.confineDetachDir
	}
	paths, err := daemon.PathsFromEnv()
	if err != nil {
		return ""
	}
	return paths.ConfineDetachDir
}

func (r *tuiRuntime) maybeFetchTopLogTail() {
	if !r.state.Top.LogTailOpen {
		return
	}
	scopeID := r.topLogTailTargetScope()
	if scopeID == "" {
		return
	}
	if r.topLogTailFetching == scopeID || r.topLogTailLoaded == scopeID {
		return
	}
	r.topLogTailSeq++
	seq := r.topLogTailSeq
	r.topLogTailFetching = scopeID
	r.state.Top.LogTailScopeID = scopeID
	r.state.Top.LogTailText = "loading detached log for " + scopeID + "…"
	ctx := r.ctx
	owner := r.state.ConfineOwner
	detachDir := r.resolveConfineDetachDir()
	readFn := r.readConfineLog
	if readFn == nil {
		readFn = runner.ReadConfineLog
	}
	go func() {
		text := fetchTopLogTailText(ctx, detachDir, scopeID, owner, readFn)
		if ctx.Err() != nil {
			return
		}
		select {
		case <-r.appRunDone:
			return
		default:
		}
		r.app.QueueUpdateDraw(func() {
			if r.state.ShuttingDown || seq != r.topLogTailSeq || !r.state.Top.LogTailOpen {
				return
			}
			r.topLogTailFetching = ""
			r.topLogTailLoaded = scopeID
			r.state.Top.LogTailText = text
			r.renderTopDetailPane()
		})
	}()
}

func fetchTopLogTailText(ctx context.Context, detachDir, scopeID, owner string, readFn func(context.Context, string, runner.ConfineLogRequest) (*runner.ConfineLogChunk, error)) string {
	if strings.TrimSpace(detachDir) == "" {
		return fmt.Sprintf("no detached log for %s (job was not launched with --detach)", scopeID)
	}
	chunk, err := readFn(ctx, detachDir, runner.ConfineLogRequest{
		Selector: scopeID,
		Owner:    owner,
		Stream:   "out",
		Tail:     30,
		MaxBytes: 64 * 1024,
	})
	if err != nil {
		if strings.Contains(err.Error(), runner.CodeConfineNotFound) {
			return fmt.Sprintf("no detached log for %s (job was not launched with --detach)", scopeID)
		}
		return err.Error()
	}
	if chunk != nil && len(chunk.Bytes) > 0 {
		return topPrintableMultiline(string(chunk.Bytes))
	}
	if errChunk, errErr := readFn(ctx, detachDir, runner.ConfineLogRequest{
		Selector: scopeID,
		Owner:    owner,
		Stream:   "err",
		Tail:     30,
		MaxBytes: 32 * 1024,
	}); errErr == nil && errChunk != nil && len(errChunk.Bytes) > 0 {
		return topPrintableMultiline(string(errChunk.Bytes))
	}
	if chunk != nil && chunk.State != "" {
		return fmt.Sprintf("(no log output yet for %s; state=%s)", scopeID, chunk.State)
	}
	return fmt.Sprintf("(no log output yet for %s)", scopeID)
}

func topPrintableMultiline(text string) string {
	var builder strings.Builder
	for _, r := range text {
		if r == '\n' || r == '\t' || (r != unicode.ReplacementChar && unicode.IsPrint(r)) {
			builder.WriteRune(r)
		} else {
			builder.WriteString(strconv.QuoteRune(r))
		}
	}
	return builder.String()
}
