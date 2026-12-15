package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"

	"aira/internal/core"
	"aira/internal/runner"
	"aira/internal/testdeadline"
)

// AIRA-309 / AIRA-402. `aira top`'s `f` key pushes a QUEUED job directly to
// the front of the admission queue without a confirmation modal, carrying the
// caller's identity and setting steal=!own.
//
// verifies: AIRA-309, AIRA-402

func topFrontState(t *testing.T, pushed bool) (tuiState, runner.ConfineRecord) {
	t.Helper()
	queued := topQueuedTestRecord("CONFINE-zulu-201-cc@session-q", "zulu", 4*gib)
	queued.Pushed = pushed
	model, _ := topViewModel(topTick{}, topQueuedListing(queued))
	state := newTUIState(8)
	state.Active = viewTop
	panel := state.Panels[viewTop]
	panel.Status = panelReady
	panel.Model = model
	state.Panels[viewTop] = panel
	return state, queued
}

// verifies: AIRA-309 test 16, AIRA-402 — a queued row is selectable at the
// keypress (the highlighted table row) and `f` dispatches confine-front
// immediately without opening a confirmation modal.
func TestTopFrontKeyOnAQueuedRowDispatchesDirectly(t *testing.T) {
	descriptors := core.New(nil).DispatchDescriptors()
	state, queued := topFrontState(t, false)
	// Rows: two live, then the queued one at table row 3 (row 0 is the header).
	state = onTopHighlight(state, 3)
	if got := state.Panels[viewTop].SelectedID; got != queued.ScopeID {
		t.Fatalf("highlighted queued row selected %q, want %q", got, queued.ScopeID)
	}
	state, commands := onTUIKey(state, 'f', descriptors)
	if state.InlineError != "" || state.InlineAction != nil || state.PaletteConfirm != nil || state.PaletteOpen {
		t.Fatalf("f left modal/inline state: confirm=%+v inline=%+v open=%v error=%q", state.PaletteConfirm, state.InlineAction, state.PaletteOpen, state.InlineError)
	}
	if !state.PaletteDispatching || state.PaletteDispatchedVerb != "confine-front" || !state.PaletteDirect {
		t.Fatalf("f did not mark direct dispatch in flight: dispatching=%v verb=%q direct=%v", state.PaletteDispatching, state.PaletteDispatchedVerb, state.PaletteDirect)
	}
	if len(commands) != 1 || commands[0].Kind != cmdPalette || commands[0].Palette == nil {
		t.Fatalf("f commands=%+v, want one immediate confine-front dispatch", commands)
	}
	req := *commands[0].Palette
	args := req.Args
	if req.Verb != "confine-front" || args["selector"] != queued.ScopeID || args["steal"] != true || args["owner"] != runner.ConfineUnknownOwner || args["slice"] != runner.ResolveConfineSlice("") {
		t.Fatalf("request=%+v, want confine-front of %s with steal=true as the unknown owner", req, queued.ScopeID)
	}
	// A successful direct result refreshes viewTop immediately and clears dispatch state.
	state, refresh := onPaletteResult(state, paletteApplied, descriptors)
	if state.PaletteDispatching || state.PaletteDispatchedVerb != "" || state.PaletteDirect {
		t.Fatalf("after result, dispatch state remained: %+v", state)
	}
	hasTopFetch := false
	for _, cmd := range refresh {
		if cmd.Kind == cmdFetch && cmd.View == viewTop {
			hasTopFetch = true
		}
	}
	if !hasTopFetch {
		t.Fatalf("after applied direct front, refresh=%+v, want immediate viewTop fetch", refresh)
	}
	// On standalone `aira top` (topOnlyViews, no data views), refresh is solely viewTop.
	topOnly := newTUIStateForViews(8, topOnlyViews, nil)
	topOnly.PaletteDispatching, topOnly.PaletteDispatchedVerb, topOnly.PaletteDirect = true, "confine-front", true
	topOnly, topOnlyRefresh := onPaletteResult(topOnly, paletteApplied, descriptors)
	if len(topOnlyRefresh) != 1 || topOnlyRefresh[0].Kind != cmdFetch || topOnlyRefresh[0].View != viewTop {
		t.Fatalf("standalone top refresh=%+v, want single viewTop fetch", topOnlyRefresh)
	}
}

// verifies: AIRA-402 — on a live `aira top` runtime, pressing `f` on a queued
// row dispatches confine-front immediately with no confirmation modal, stays on
// the dashboard on success, and surfaces daemon refusals cleanly on failure.
func TestTopFrontRuntimeDispatchesDirectlyAndSurfacesErrors(t *testing.T) {
	queued := topQueuedTestRecord("CONFINE-zulu-201-cc@session-q", "zulu", 4*gib)
	data, _ := json.Marshal(runner.ConfineFrontResult{Status: "pushed", ScopeID: queued.ScopeID})
	dispatcher := &topDialogDispatcher{
		caller: "session-a",
		queued: []runner.ConfineRecord{queued},
		reply:  core.Response{OK: true, Code: "OK", RawData: data},
	}
	runtime, screen, keys := startTopKillRuntime(t, dispatcher, 100, 30, 2)
	keys.press(t, runeKey('f'))
	testdeadline.Eventually(t, time.Second, func() bool { return len(dispatcher.writes()) == 1 }, "f did not dispatch confine-front directly")
	eventuallyOnUI(t, runtime, time.Second, func() bool { return !runtime.state.PaletteDispatching }, "direct front dispatch did not settle")
	if page := frontPage(t, runtime); page != dashboardPage {
		t.Fatalf("direct front success opened %q, want dashboardPage", page)
	}
	write := dispatcher.writes()[0]
	if write.Verb != "confine-front" || write.Args["selector"] != queued.ScopeID || write.Args["steal"] != true || write.Args["owner"] != "session-a" {
		t.Fatalf("sent %+v, want confine-front of %s with steal=true as session-a", write, queued.ScopeID)
	}

	// On daemon refusal, the error is surfaced cleanly via the Result dialog.
	dispatcher.mu.Lock()
	dispatcher.reply = core.Response{Code: runner.CodeConfineNotQueued, Error: runner.CodeConfineNotQueued + ": already admitted", Exit: 1}
	dispatcher.mu.Unlock()
	keys.press(t, runeKey('f'))
	text := waitForSimulationText(t, runtime, screen, runner.CodeConfineNotQueued)
	if page := frontPage(t, runtime); page != paletteResultPage || !strings.Contains(text, "REJECTED") {
		t.Fatalf("direct front refusal page=%q text=\n%s", page, text)
	}
	keys.press(t, specialKey(tcell.KeyEscape))
	keys.barrier(t)
	if page := frontPage(t, runtime); page != dashboardPage {
		t.Fatalf("Esc did not close refusal dialog: %q", page)
	}
}

// verifies: AIRA-309 tests 17 and 18 — the row-kind default-deny. `f` on a LIVE
// row is refused visibly; an action that did not opt in to queued rows (every
// action but `f`) is refused on a queued row.
func TestTopFrontRowKindDefaultDeny(t *testing.T) {
	descriptors := core.New(nil).DispatchDescriptors()
	state, queued := topFrontState(t, false)

	live := onTopHighlight(state, 1)
	if live.Panels[viewTop].SelectedID == "" {
		t.Fatal("test premise: the live row has an id")
	}
	refused, commands := onTUIKey(live, 'f', descriptors)
	if refused.PaletteConfirm != nil || len(commands) != 0 || !strings.HasPrefix(refused.InlineError, "E_TUI_INLINE_ROW_KIND:") {
		t.Fatalf("f on a live row: confirm=%+v commands=%v error=%q, want a visible row-kind refusal", refused.PaletteConfirm, commands, refused.InlineError)
	}

	onQueued := onTopHighlight(state, 3)
	liveOnly := inlineAction{Key: 'k', Label: "kill", Verb: "confine-kill", Safety: core.SafetyExecute, Destructive: true, ValueSource: inlineValueFixed}
	refused, commands = onInlineActionStart(onQueued, liveOnly, descriptors)
	if refused.PaletteConfirm != nil || len(commands) != 0 || refused.InlineAction != nil || !strings.HasPrefix(refused.InlineError, "E_TUI_INLINE_ROW_KIND:") {
		t.Fatalf("live-only action on queued row %s: confirm=%+v commands=%v error=%q, want refused", queued.ScopeID, refused.PaletteConfirm, commands, refused.InlineError)
	}
}

// verifies: AIRA-309 — the highlight is re-read at the keypress: a cursor
// outside the rows clears the selection, so `f` can never act on a job the
// cursor has left.
func TestTopHighlightOutsideTheRowsClearsTheSelection(t *testing.T) {
	state, _ := topFrontState(t, false)
	state = onTopHighlight(state, 3)
	for _, row := range []int{0, 99} {
		cleared := onTopHighlight(state, row)
		if got := cleared.Panels[viewTop].SelectedID; got != "" {
			t.Fatalf("table row %d left selection %q", row, got)
		}
		after, commands := onTUIKey(cleared, 'f', core.New(nil).DispatchDescriptors())
		if after.PaletteConfirm != nil || len(commands) != 0 {
			t.Fatalf("f with no selection opened %+v", after.PaletteConfirm)
		}
	}
}

// verifies: AIRA-309 — a pushed queued row says so in its LIVE column.
func TestTopQueuedRowMarksAPushedJob(t *testing.T) {
	state, _ := topFrontState(t, true)
	if cell := state.Panels[viewTop].Model.Rows[2].Cells[3]; cell != "pushed" {
		t.Fatalf("pushed row LIVE cell=%q, want pushed", cell)
	}
	plain, _ := topFrontState(t, false)
	if cell := plain.Panels[viewTop].Model.Rows[2].Cells[3]; cell != "queued" {
		t.Fatalf("unpushed row LIVE cell=%q, want queued", cell)
	}
}

// verifies: AIRA-309 review advisory, AIRA-402 — a push from `top` is
// attributed: the request carries the caller identity resolved at startup, so
// the daemon's audit line names the pusher. steal=false only for the caller's
// OWN job under an attested identity; every other push sends steal=true.
func TestTopFrontPushIsAttributedToTheCaller(t *testing.T) {
	descriptors := core.New(nil).DispatchDescriptors()
	for _, test := range []struct {
		name, caller, scopeID string
		wantOwner             string
		wantSteal             bool
	}{
		{name: "another session's job", caller: "session-a", scopeID: "CONFINE-zulu-201-cc@session-q",
			wantOwner: "session-a", wantSteal: true},
		{name: "own job", caller: "session-q", scopeID: "CONFINE-zulu-201-cc@session-q",
			wantOwner: "session-q", wantSteal: false},
		{name: "inferred caller", caller: "@cwd-session-q", scopeID: "CONFINE-zulu-201-cc@session-q",
			wantOwner: "@cwd-session-q", wantSteal: true},
		{name: "unknown caller on an unknown-owned job", caller: "", scopeID: "CONFINE-zulu-201-cc@" + runner.ConfineUnknownOwner,
			wantOwner: runner.ConfineUnknownOwner, wantSteal: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			queued := topQueuedTestRecord(test.scopeID, "zulu", 4*gib)
			model, _ := topViewModel(topTick{}, topQueuedListing(queued))
			state := newTUIState(8)
			state.Active = viewTop
			state.ConfineOwner = test.caller
			panel := state.Panels[viewTop]
			panel.Status = panelReady
			panel.Model = model
			state.Panels[viewTop] = panel
			state = onTopHighlight(state, 3)
			if got := state.Panels[viewTop].SelectedID; got != test.scopeID {
				t.Fatalf("test premise: selected %q, want %q", got, test.scopeID)
			}
			state, commands := onTUIKey(state, 'f', descriptors)
			if state.PaletteConfirm != nil || state.PaletteOpen || !state.PaletteDispatching || len(commands) != 1 || commands[0].Kind != cmdPalette || commands[0].Palette == nil {
				t.Fatalf("f state confirm=%+v open=%v dispatching=%v commands=%+v, want direct dispatch", state.PaletteConfirm, state.PaletteOpen, state.PaletteDispatching, commands)
			}
			args := commands[0].Palette.Args
			if args["owner"] != test.wantOwner || args["steal"] != test.wantSteal {
				t.Fatalf("owner=%v steal=%v, want owner=%s steal=%v", args["owner"], args["steal"], test.wantOwner, test.wantSteal)
			}
		})
	}
}

// verifies: AIRA-309 review advisory — the runtime resolves the caller identity
// once at startup by the CLI's own chain, so `top`'s push carries it.
func TestTopRuntimeResolvesTheConfineOwner(t *testing.T) {
	t.Setenv("AIRA_CONFINE_OWNER", "session-z")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	screen := tcell.NewSimulationScreen("UTF-8")
	runtime := newTopRuntime(ctx, &tuiSmokeDispatcher{started: make(chan struct{})}, nil, nil, nil, screen)
	if runtime.state.ConfineOwner != "session-z" {
		t.Fatalf("ConfineOwner=%q, want the AIRA_CONFINE_OWNER identity", runtime.state.ConfineOwner)
	}
}
