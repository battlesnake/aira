package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"aira/internal/daemon"
	"aira/internal/domain"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

const (
	boardMainPage          = "board-main"
	boardDetailPage        = "board-detail"
	boardSearchPage        = "board-search"
	boardResultsPage       = "board-results"
	boardInfoWideThreshold = 90
	boardInfoReservedRows  = 11
	boardInfoMinRows       = 5
)

type boardWidgets struct {
	main           *tview.Flex
	columns        []*tview.Table
	strip          *tview.Flex
	banner         *tview.TextView
	sessions       *tview.TextView
	footer         *tview.TextView
	detail         *tview.TextView
	search         *tview.InputField
	results        *tview.List
	info           *tview.Flex
	infoArea       *tview.Flex
	infoMeta       *tview.TextView
	infoBody       *tview.TextView
	detailOuter    *tview.Flex
	detailInner    *tview.Flex
	inputOpen      bool
	resultsOpen    bool
	width, height  int
	lastStart      int
	lastEnd        int
	laidOut        bool
	infoLaidOut    bool
	lastInfoWide   bool
	lastInfoHeight int
}

// Test-only seams (nil in production).
var (
	boardScreenFactory func() tcell.Screen
	boardHopObserver   func(*tuiRuntime)
)

func boardHopScreen() tcell.Screen {
	if boardScreenFactory != nil {
		return boardScreenFactory()
	}
	return nil
}

// runBoard runs the `aira board` outer loop switching between per-project board
// and all-projects overview runtimes.
func runBoard(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, startOverview bool, stdin io.Reader, stdout, stderr io.Writer) int {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	overview := startOverview
	for {
		if overview {
			chosen, code := runOverviewMode(ctx, dispatcher, signals, stdin, stdout, stderr, boardHopScreen())
			if chosen == nil {
				return code
			}
			scope, overview = *chosen, false
			continue
		}
		toOverview, code := runProjectBoard(ctx, dispatcher, scope, signals, stdin, stdout, stderr, boardHopScreen())
		if !toOverview {
			return code
		}
		overview = true
	}
}

func runBoardHop(runtime *tuiRuntime, signals <-chan os.Signal, stderr io.Writer) int {
	if boardHopObserver != nil {
		boardHopObserver(runtime)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runTUISignalLoop(runtime.ctx, signals, runtime.executeRunning.Load, runtime.cancel, nil)
	}()
	code := runTUIRuntime(runtime, stderr)
	<-done
	return code
}

func runProjectBoard(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, signals <-chan os.Signal, stdin io.Reader, stdout, stderr io.Writer, screen tcell.Screen) (bool, int) {
	runtime := newBoardRuntime(ctx, dispatcher, scope, stdin, stdout, stderr, screen)
	code := runBoardHop(runtime, signals, stderr)
	if runtime.state.Board != nil && runtime.state.Board.ToOverview {
		return true, 0
	}
	return false, code
}

func runOverviewMode(ctx context.Context, dispatcher Dispatcher, signals <-chan os.Signal, stdin io.Reader, stdout, stderr io.Writer, screen tcell.Screen) (*daemon.WorktreeScope, int) {
	runtime := newOverviewRuntime(ctx, dispatcher, stdin, stdout, stderr, screen)
	code := runBoardHop(runtime, signals, stderr)
	if runtime.state.Overview != nil && runtime.state.Overview.Chosen != nil {
		chosen := *runtime.state.Overview.Chosen
		return &chosen, 0
	}
	return nil, code
}

func newBoardRuntime(parent context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, stdin io.Reader, stdout, stderr io.Writer, screen tcell.Screen) *tuiRuntime {
	return newTUIRuntimeForViews(parent, dispatcher, nil, scope, stdin, stdout, stderr, screen, boardViews, boardViews, true, newBoardState(), nil)
}

func newOverviewRuntime(parent context.Context, dispatcher Dispatcher, stdin io.Reader, stdout, stderr io.Writer, screen tcell.Screen) *tuiRuntime {
	return newTUIRuntimeForViews(parent, dispatcher, nil, daemon.WorktreeScope{}, stdin, stdout, stderr, screen, overviewViews, overviewViews, false, nil, newOverviewState())
}

func (r *tuiRuntime) buildBoardWidgets() {
	statuses := domain.AllowedStatusStrings()
	ui := &boardWidgets{columns: make([]*tview.Table, len(statuses))}
	for i, status := range statuses {
		table := tview.NewTable().SetSelectable(true, false)
		table.SetBorder(true).SetTitle(" " + status + " ")
		ui.columns[i] = table
	}
	ui.strip = tview.NewFlex().SetDirection(tview.FlexColumn)
	ui.banner = tview.NewTextView().SetDynamicColors(true).SetWrap(true)
	ui.sessions = tview.NewTextView().SetDynamicColors(true).SetWrap(false).SetScrollable(true)
	ui.sessions.SetBorder(true).SetTitle(" Sessions ")
	ui.footer = tview.NewTextView().SetDynamicColors(true).SetWrap(false)
	ui.detail = tview.NewTextView().SetWrap(true).SetScrollable(true)
	ui.detail.SetBorder(true).SetTitle(" Detail ")
	ui.infoMeta = tview.NewTextView().SetWrap(true).SetDynamicColors(false)
	ui.infoBody = tview.NewTextView().SetWrap(true).SetScrollable(true).SetDynamicColors(false)
	ui.infoArea = tview.NewFlex()
	ui.info = tview.NewFlex().SetDirection(tview.FlexRow).AddItem(ui.infoArea, 0, 1, false)
	ui.info.SetBorder(true).SetTitle(" Ticket ")
	ui.search = tview.NewInputField().SetLabel("/ ")
	ui.search.SetDoneFunc(func(key tcell.Key) {
		switch key {
		case tcell.KeyEnter:
			var commands []tuiCmd
			r.state, commands = onBoardSearchSubmit(r.state, ui.search.GetText())
			r.boardUI.inputOpen, r.boardUI.resultsOpen = false, true
			r.outerPages.HidePage(boardSearchPage)
			r.render()
			r.submitCommands(commands)
		case tcell.KeyEscape:
			r.state, _ = onBoardAction(r.state, boardActBack)
			r.boardUI.inputOpen, r.boardUI.resultsOpen = false, false
			r.outerPages.HidePage(boardSearchPage)
			r.render()
		}
	})
	ui.results = tview.NewList().ShowSecondaryText(true)
	ui.results.SetBorder(true).SetTitle(" Search results ")
	r.boardUI = ui

	ui.main = tview.NewFlex().SetDirection(tview.FlexRow).
		AddItem(ui.banner, 1, 0, false).
		AddItem(ui.info, boardInfoPaneHeight(0), 0, false).
		AddItem(ui.strip, 0, 1, true).
		AddItem(ui.sessions, 6, 0, false).
		AddItem(ui.footer, 1, 0, false)
	ui.detailInner = tview.NewFlex().SetDirection(tview.FlexRow).
		AddItem(nil, 0, 1, false).AddItem(ui.detail, 30, 0, true).AddItem(nil, 0, 1, false)
	ui.detailOuter = tview.NewFlex().
		AddItem(nil, 0, 1, false).AddItem(ui.detailInner, 100, 0, true).AddItem(nil, 0, 1, false)
	r.outerPages = tview.NewPages().
		AddPage(boardMainPage, ui.main, true, true).
		AddPage(boardDetailPage, ui.detailOuter, true, false).
		AddPage(boardResultsPage, centeredPrimitive(ui.results, 90, 24), true, false).
		AddPage(boardSearchPage, centeredPrimitive(ui.search, 70, 3), true, false)
	r.app.SetRoot(r.outerPages, true)
	r.app.SetInputCapture(r.captureBoardInput)
	r.app.SetBeforeDrawFunc(func(screen tcell.Screen) bool {
		width, height := screen.Size()
		if width != r.boardUI.width || height != r.boardUI.height {
			r.boardUI.width, r.boardUI.height = width, height
			r.layoutBoardStrip()
			r.layoutBoardOverlay()
			if r.state.Board != nil {
				r.renderBoardInfo(r.state.Board)
			} else {
				r.layoutBoardInfo()
			}
		}
		return false
	})
}

func boardInfoPaneHeight(screenHeight int) int {
	height := min(min(max(screenHeight/4, 7), 14), screenHeight-boardInfoReservedRows)
	if height < boardInfoMinRows {
		return 0
	}
	return height
}

func (r *tuiRuntime) layoutBoardInfo() {
	if r.boardUI == nil || r.state.Board == nil {
		return
	}
	paneHeight := boardInfoPaneHeight(r.boardUI.height)
	wide := r.boardUI.width >= boardInfoWideThreshold
	if r.boardUI.infoLaidOut && wide == r.boardUI.lastInfoWide && paneHeight == r.boardUI.lastInfoHeight {
		return
	}
	r.boardUI.lastInfoWide, r.boardUI.lastInfoHeight, r.boardUI.infoLaidOut = wide, paneHeight, true
	r.boardUI.main.ResizeItem(r.boardUI.info, paneHeight, 0)
	r.boardUI.infoArea.Clear()
	if paneHeight == 0 {
		return
	}
	if wide {
		r.boardUI.infoArea.SetDirection(tview.FlexColumn).
			AddItem(r.boardUI.infoMeta, 0, 2, false).
			AddItem(r.boardUI.infoBody, 0, 3, false)
	} else {
		r.boardUI.infoArea.SetDirection(tview.FlexRow).
			AddItem(r.boardUI.infoBody, 0, 1, false)
	}
}

func (r *tuiRuntime) layoutBoardOverlay() {
	if r.boardUI == nil || r.boardUI.detailOuter == nil {
		return
	}
	r.boardUI.detailOuter.ResizeItem(r.boardUI.detailInner, max(min(100, r.boardUI.width-2), 1), 0)
	r.boardUI.detailInner.ResizeItem(r.boardUI.detail, max(min(30, r.boardUI.height-2), 1), 0)
}

func boardInfoOverflow(content string, width, rows int) int {
	if width < 1 || rows < 1 {
		return 0
	}
	total := 0
	for _, line := range strings.Split(content, "\n") {
		total += max(1, len(tview.WordWrap(line, width)))
	}
	return max(total-rows, 0)
}

func boardInfoLeftWidth(width int) int {
	inner := width - 2
	if inner < 2 {
		return 1
	}
	return inner * 2 / 5
}

func boardInfoBodyWidth(width int) int {
	inner := width - 2
	if inner < 2 {
		return 1
	}
	return inner - inner*2/5
}

func (r *tuiRuntime) layoutBoardStrip() {
	if r.boardUI == nil || r.state.Board == nil {
		return
	}
	start, end := boardStripWindow(r.boardUI.width, r.state.Board.FocusedCol, len(r.boardUI.columns), r.state.Board.FullWidth)
	if r.boardUI.laidOut && start == r.boardUI.lastStart && end == r.boardUI.lastEnd {
		return
	}
	r.boardUI.lastStart, r.boardUI.lastEnd, r.boardUI.laidOut = start, end, true
	r.boardUI.strip.Clear()
	for i := start; i < end; i++ {
		r.boardUI.strip.AddItem(r.boardUI.columns[i], 0, 1, false)
	}
}

func (r *tuiRuntime) renderBoardInfo(bs *boardState) {
	r.layoutBoardInfo()
	card, ok := boardSelectedCard(*bs)
	if !ok {
		r.boardUI.info.SetTitle(" Ticket ")
		r.boardUI.infoMeta.SetText("")
		r.boardUI.infoBody.SetText("no ticket selected")
		return
	}
	detail := boardInfoDetail(card, bs.Detail)
	title, body, humanizeLabel := boardHumanizeDisplay(card.ID, card.Title, boardDetailBodyText(detail), bs.Humanize)
	meta := strings.Join(boardDetailMetaLines(card, detail), "\n")
	innerRows := boardInfoPaneHeight(r.boardUI.height) - 2
	overflow := 0
	if r.boardUI.width >= boardInfoWideThreshold {
		left := title + "\n\n" + meta
		r.boardUI.infoMeta.SetText(left)
		r.boardUI.infoBody.SetText(body)
		overflow = max(
			boardInfoOverflow(left, boardInfoLeftWidth(r.boardUI.width), innerRows),
			boardInfoOverflow(body, boardInfoBodyWidth(r.boardUI.width), innerRows),
		)
	} else {
		stacked := title + "\n\n" + meta + "\n\n" + body
		r.boardUI.infoMeta.SetText("")
		r.boardUI.infoBody.SetText(stacked)
		overflow = boardInfoOverflow(stacked, r.boardUI.width-2, innerRows)
	}
	header := boardDetailHeaderLine(card)
	if humanizeLabel != "" {
		header += " · " + humanizeLabel
	}
	if overflow > 0 {
		header += " · +" + strconv.Itoa(overflow) + " ↵"
	}
	r.boardUI.info.SetTitle(" " + header + " ")
}

func (r *tuiRuntime) renderBoard() {
	bs := r.state.Board
	if bs == nil || r.boardUI == nil {
		return
	}
	r.boardUI.banner.SetText(boardBannerText(bs))
	statuses := domain.AllowedStatusStrings()
	for i, table := range r.boardUI.columns {
		table.Clear()
		column := boardColumn{Status: statuses[i]}
		if i < len(bs.Model.Columns) {
			column = bs.Model.Columns[i]
		}
		table.SetTitle(" " + boardColumnTitle(statuses[i], column, bs.HasData, bs.Stale, bs.ErrorCode) + " ")
		for row, card := range column.Cards {
			cell := tview.NewTableCell(boardCardLine(card))
			if bs.Search.Active {
				if bs.Search.MatchIDs[card.ID] {
					cell.SetTextColor(tcell.ColorYellow)
				} else {
					cell.SetTextColor(tcell.ColorGray)
				}
			}
			table.SetCell(row, 0, cell)
		}
		if i < len(bs.Selected) && len(column.Cards) > 0 {
			table.Select(clampIndex(bs.Selected[i], len(column.Cards)), 0)
		}
	}
	r.boardUI.sessions.SetText(boardSessionsText(bs.Model.Sessions))
	sessionCount := len(bs.Model.Sessions)
	if sessionCount == 1 && bs.Model.Sessions[0].Text == "no active claims" {
		sessionCount = 0
	}
	r.boardUI.sessions.SetTitle(" Sessions (" + strconv.Itoa(sessionCount) + ") ")
	r.boardUI.footer.SetText(boardFooterText(bs))
	r.renderBoardInfo(bs)

	detailShown := bs.Expanded
	resultsShown := !detailShown && !r.boardUI.inputOpen && r.boardUI.resultsOpen && bs.Search.Active
	if detailShown {
		r.boardUI.detail.SetTitle(" " + bs.Detail.ID + " (Esc to close) ")
		r.boardUI.detail.SetText(boardDetailOverlayText(bs.Detail.ID, bs.Detail, bs.Humanize))
		r.outerPages.ShowPage(boardDetailPage)
	} else {
		r.outerPages.HidePage(boardDetailPage)
	}
	if resultsShown {
		r.populateBoardResults(bs)
		r.outerPages.ShowPage(boardResultsPage)
	} else {
		r.outerPages.HidePage(boardResultsPage)
	}
	if !r.boardUI.inputOpen {
		r.outerPages.HidePage(boardSearchPage)
	}
	r.layoutBoardStrip()
	switch {
	case r.boardUI.inputOpen:
		r.app.SetFocus(r.boardUI.search)
	case detailShown:
		r.app.SetFocus(r.boardUI.detail)
	case resultsShown:
		r.app.SetFocus(r.boardUI.results)
	default:
		if focus := bs.FocusedCol; focus >= 0 && focus < len(r.boardUI.columns) {
			r.app.SetFocus(r.boardUI.columns[focus])
		}
	}
}

func (r *tuiRuntime) populateBoardResults(bs *boardState) {
	r.boardUI.results.Clear()
	title := " Search results "
	if label := boardSearchLabel(bs.Search); label != "" {
		title = " Search: " + label + " (Enter open · Esc close) "
	}
	r.boardUI.results.SetTitle(title)
	for _, result := range bs.Search.Results {
		secondary := result.Snippet
		if !boardCardLoaded(*bs, result.ID) {
			secondary = "(not in a loaded column) " + secondary
		}
		r.boardUI.results.AddItem(result.ID, secondary, 0, nil)
	}
	if idx := bs.Search.ResultIdx; idx >= 0 && idx < len(bs.Search.Results) {
		r.boardUI.results.SetCurrentItem(idx)
	}
}

func (r *tuiRuntime) captureBoardInput(event *tcell.EventKey) *tcell.EventKey {
	if r.boardUI != nil && r.boardUI.inputOpen {
		return event
	}
	if r.state.Board != nil && r.state.Board.Expanded {
		switch {
		case event.Key() == tcell.KeyRune && event.Rune() == 'q':
			r.applyBoardAction(boardActQuit)
			return nil
		case event.Key() == tcell.KeyEscape:
			r.applyBoardAction(boardActBack)
			return nil
		case event.Key() == tcell.KeyRune && event.Rune() == 't':
			r.applyBoardAction(boardActTranslate)
			return nil
		}
		return event
	}
	if r.boardUI != nil && r.boardUI.resultsOpen && r.state.Board != nil && r.state.Board.Search.Active {
		switch {
		case event.Key() == tcell.KeyRune && event.Rune() == 'q':
			r.applyBoardAction(boardActQuit)
		case event.Key() == tcell.KeyEscape:
			r.state, _ = onBoardAction(r.state, boardActBack)
			r.boardUI.resultsOpen = false
			r.render()
		case event.Key() == tcell.KeyEnter:
			var commands []tuiCmd
			r.state, commands = onBoardResultOpen(r.state)
			if r.state.Board == nil || !r.state.Board.Search.Active {
				r.boardUI.resultsOpen = false
			}
			r.render()
			r.submitCommands(commands)
		case event.Key() == tcell.KeyUp || (event.Key() == tcell.KeyRune && event.Rune() == 'k'):
			r.state = cloneTUIState(r.state)
			*r.state.Board = boardResultMove(*r.state.Board, -1)
			r.render()
		case event.Key() == tcell.KeyDown || (event.Key() == tcell.KeyRune && event.Rune() == 'j'):
			r.state = cloneTUIState(r.state)
			*r.state.Board = boardResultMove(*r.state.Board, +1)
			r.render()
		}
		return nil
	}
	action := boardActNone
	switch event.Key() {
	case tcell.KeyLeft:
		action = boardActColLeft
	case tcell.KeyRight:
		action = boardActColRight
	case tcell.KeyUp:
		action = boardActCardUp
	case tcell.KeyDown:
		action = boardActCardDown
	case tcell.KeyHome:
		action = boardActCardFirst
	case tcell.KeyEnd:
		action = boardActCardLast
	case tcell.KeyPgUp:
		action = boardActCardPageUp
	case tcell.KeyPgDn:
		action = boardActCardPageDown
	case tcell.KeyEnter:
		action = boardActExpand
	case tcell.KeyEscape:
		action = boardActBack
	case tcell.KeyRune:
		switch event.Rune() {
		case 'h':
			action = boardActColLeft
		case 'l':
			action = boardActColRight
		case 'k':
			action = boardActCardUp
		case 'j':
			action = boardActCardDown
		case 'r':
			action = boardActRefresh
		case 'q':
			action = boardActQuit
		case 'o':
			action = boardActToOverview
		case 'f':
			action = boardActFullWidth
		case 't':
			action = boardActTranslate
		case '/':
			r.openBoardSearch()
			return nil
		}
	}
	if action == boardActNone {
		return event
	}
	r.applyBoardAction(action)
	return nil
}

func (r *tuiRuntime) applyBoardAction(action boardAction) {
	var commands []tuiCmd
	r.state, commands = onBoardAction(r.state, action)
	r.render()
	r.submitCommands(commands)
}

func (r *tuiRuntime) openBoardSearch() {
	r.state = onBoardSearchOpen(r.state)
	r.boardUI.inputOpen, r.boardUI.resultsOpen = true, false
	r.boardUI.search.SetText("")
	r.outerPages.ShowPage(boardSearchPage)
	r.app.SetFocus(r.boardUI.search)
	r.render()
}

func boardBannerText(bs *boardState) string {
	if bs == nil {
		return ""
	}
	parts := make([]string, 0, 3)
	if bs.Stale && bs.ErrorCode != "" {
		if bs.HasData {
			parts = append(parts, "[red]daemon unreachable — showing last-good (ERROR "+bs.ErrorCode+")[-]")
		} else {
			parts = append(parts, "[red]board unavailable (ERROR "+bs.ErrorCode+")[-]")
		}
	}
	if bs.WatchError != "" {
		parts = append(parts, "[orange]live refresh unavailable (ERROR "+bs.WatchError+") — press r to refresh[-]")
	}
	for _, warning := range bs.Model.Warnings {
		if warning == "W_STALE_INDEX" {
			parts = append(parts, "[orange]index stale — reconcile pending (counts are read from canonical files and are correct)[-]")
		} else {
			parts = append(parts, "[orange]"+tview.Escape(warning)+"[-]")
		}
	}
	return strings.Join(parts, "  |  ")
}

func boardFooterText(bs *boardState) string {
	keys := "←/→ h/l column · ↑/↓ j/k card · Enter expand · t plain-English · f full-width · / search · o overview · r refresh · q quit"
	if bs != nil && bs.Search.Active {
		if label := boardSearchLabel(bs.Search); label != "" {
			return "search \"" + tview.Escape(bs.Search.Query) + "\": " + label + "   ·   Esc clears   ·   " + keys
		}
	}
	return keys
}
