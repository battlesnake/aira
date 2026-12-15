package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/runner"
	"aira/internal/testdeadline"

	"github.com/gdamore/tcell/v2"
)

// AIRA-312 / AIRA-402. `aira top`'s `e` key lowers a RUNNING job's admission
// reserve: the new size is typed into the inline mini-form (pre-filled with
// SuggestedResize when available) and submitting dispatches confine-resize
// directly without a confirmation modal.
//
// verifies: AIRA-312, AIRA-402

const topResizeJobID = "CONFINE-alpha-101-aa@session-a"

// topResizeState is `aira top` with two live rows (alpha, owned by session-a,
// reserving 8 GiB and using 1 GiB; bravo) and one queued row, the caller
// identity set to caller.
func topResizeState(t *testing.T, caller string) tuiState {
	t.Helper()
	frame := topTestFrame()
	frame.Queued = 1
	frame.FreezePhase = "idle"
	listing := topTestListing(frame,
		topTestRecord(topResizeJobID, "alpha", 8*gib, gib),
		topTestRecord("CONFINE-bravo-102-bb@session-b", "bravo", 3*gib, gib),
	)
	listing.Queued = []runner.ConfineRecord{topQueuedTestRecord("CONFINE-zulu-201-cc@session-q", "zulu", 4*gib)}
	model, _ := topViewModel(topTick{}, listing)
	state := newTUIState(8)
	state.Active = viewTop
	state.ConfineOwner = caller
	panel := state.Panels[viewTop]
	panel.Status = panelReady
	panel.Model = model
	state.Panels[viewTop] = panel
	return state
}

// topResizeOpen highlights the live alpha row and presses `e`.
func topResizeOpen(t *testing.T, state tuiState) tuiState {
	t.Helper()
	state = onTopHighlight(state, 1)
	if got := state.Panels[viewTop].SelectedID; got != topResizeJobID {
		t.Fatalf("test premise: selected %q, want %q", got, topResizeJobID)
	}
	state, commands := onTUIKey(state, 'e', core.New(nil).DispatchDescriptors())
	if len(commands) != 0 || state.InlineError != "" || state.PaletteConfirm != nil {
		t.Fatalf("e: commands=%v error=%q confirm=%+v, want only the size form", commands, state.InlineError, state.PaletteConfirm)
	}
	pending := state.InlineAction
	if pending == nil || pending.Stage != inlineStageMiniForm || pending.Action.Verb != "confine-resize" || !state.PaletteOpen ||
		len(pending.FormArgs) != 1 || pending.FormArgs[0] != "memory_reserve" || pending.TargetID != topResizeJobID {
		t.Fatalf("e opened %+v (palette open %v), want the confine-resize size form for %s", pending, state.PaletteOpen, topResizeJobID)
	}
	return state
}

// verifies: AIRA-312 test 7, AIRA-402 — `e` on a running row opens the size
// form, and submitting a valid reserve dispatches confine-resize immediately
// without opening a confirmation modal.
func TestTopResizeKeyOnARunningRowDispatchesDirectlyOnSubmit(t *testing.T) {
	descriptors := core.New(nil).DispatchDescriptors()
	state := topResizeOpen(t, topResizeState(t, "session-a"))
	if body := inlineMiniFormBody(state.InlineAction); !strings.Contains(body, "alpha") || !strings.Contains(body, "current reserve 8192M") {
		t.Fatalf("size form %q does not name the job and its reserve", body)
	}
	state, commands := onInlineMiniFormSubmit(state, map[string]string{"memory_reserve": " 2G "}, descriptors)
	if state.InlineError != "" || state.InlineAction != nil || state.PaletteConfirm != nil || state.PaletteOpen {
		t.Fatalf("submit left modal/inline state: confirm=%+v inline=%+v open=%v error=%q", state.PaletteConfirm, state.InlineAction, state.PaletteOpen, state.InlineError)
	}
	if !state.PaletteDispatching || state.PaletteDispatchedVerb != "confine-resize" || !state.PaletteDirect {
		t.Fatalf("submit did not mark direct dispatch in flight: dispatching=%v verb=%q direct=%v", state.PaletteDispatching, state.PaletteDispatchedVerb, state.PaletteDirect)
	}
	if len(commands) != 1 || commands[0].Kind != cmdPalette || commands[0].Palette == nil {
		t.Fatalf("submit commands=%+v, want one immediate confine-resize dispatch", commands)
	}
	req := *commands[0].Palette
	want := map[string]any{"selector": topResizeJobID, "memory_reserve": "2G", "steal": false, "owner": "session-a", "slice": runner.ResolveConfineSlice("")}
	if req.Verb != "confine-resize" || len(req.Args) != len(want) {
		t.Fatalf("request=%+v, want exactly %v", req, want)
	}
	for name, value := range want {
		if req.Args[name] != value {
			t.Fatalf("request arg %s=%v, want %v (request %+v)", name, req.Args[name], value, req)
		}
	}
}

// verifies: AIRA-312 test 7, AIRA-402 — the steal flag follows the same rule
// topFrontDispatch uses: steal=false only for the caller's own job under an
// attested identity; another session's job, an inferred caller and an unknown
// caller all send steal=true.
func TestTopResizeStealFlag(t *testing.T) {
	for _, test := range []struct {
		name, caller string
		wantOwner    string
		wantSteal    bool
	}{
		{name: "own job", caller: "session-a", wantOwner: "session-a", wantSteal: false},
		{name: "another session's job", caller: "session-z", wantOwner: "session-z", wantSteal: true},
		{name: "inferred caller", caller: "@cwd-session-a", wantOwner: "@cwd-session-a", wantSteal: true},
		{name: "unknown caller", caller: "", wantOwner: runner.ConfineUnknownOwner, wantSteal: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := topResizeOpen(t, topResizeState(t, test.caller))
			state, commands := onInlineMiniFormSubmit(state, map[string]string{"memory_reserve": "2G"}, core.New(nil).DispatchDescriptors())
			if state.PaletteConfirm != nil || state.PaletteOpen || !state.PaletteDispatching || len(commands) != 1 || commands[0].Kind != cmdPalette || commands[0].Palette == nil {
				t.Fatalf("submit state confirm=%+v open=%v dispatching=%v commands=%+v, want direct dispatch", state.PaletteConfirm, state.PaletteOpen, state.PaletteDispatching, commands)
			}
			req := *commands[0].Palette
			if req.Args["owner"] != test.wantOwner || req.Args["steal"] != test.wantSteal {
				t.Fatalf("owner=%v steal=%v, want %s/%v", req.Args["owner"], req.Args["steal"], test.wantOwner, test.wantSteal)
			}
		})
	}
}

// verifies: AIRA-312 test 7, AIRA-402 — a size the shared parser refuses
// (empty, zero, malformed) stays on the mini-form with InlineError and
// dispatches nothing.
func TestTopResizeRefusesABadSizeWithoutDispatch(t *testing.T) {
	for _, raw := range []string{"", "  ", "0", "1023K", "lots"} {
		state := topResizeOpen(t, topResizeState(t, "session-a"))
		state, commands := onInlineMiniFormSubmit(state, map[string]string{"memory_reserve": raw}, core.New(nil).DispatchDescriptors())
		if state.PaletteConfirm != nil || state.PaletteDispatching || !state.PaletteOpen || state.InlineAction == nil || state.InlineAction.Stage != inlineStageMiniForm || len(commands) != 0 || !strings.HasPrefix(state.InlineError, "E_CONFINE_ARGUMENT_INVALID:") {
			t.Fatalf("size %q: confirm=%+v open=%v dispatching=%v inline=%+v commands=%v error=%q, want mini-form refusal", raw, state.PaletteConfirm, state.PaletteOpen, state.PaletteDispatching, state.InlineAction, commands, state.InlineError)
		}
	}
}

// verifies: AIRA-312 test 7 — row-kind default-deny both ways: `e` on a QUEUED
// row is refused visibly (a waiting job holds no reserve to lower), and `f` (a
// queued-row action) is still refused on a live row.
func TestTopResizeRowKindDefaultDeny(t *testing.T) {
	descriptors := core.New(nil).DispatchDescriptors()
	state := topResizeState(t, "session-a")

	queued := onTopHighlight(state, 3)
	if !strings.HasPrefix(queued.Panels[viewTop].SelectedID, "CONFINE-zulu") {
		t.Fatalf("test premise: selected %q, want the queued row", queued.Panels[viewTop].SelectedID)
	}
	refused, commands := onTUIKey(queued, 'e', descriptors)
	if refused.PaletteConfirm != nil || refused.InlineAction != nil || len(commands) != 0 || !strings.HasPrefix(refused.InlineError, "E_TUI_INLINE_ROW_KIND:") {
		t.Fatalf("e on a queued row: confirm=%+v inline=%+v commands=%v error=%q, want a visible row-kind refusal", refused.PaletteConfirm, refused.InlineAction, commands, refused.InlineError)
	}

	live := onTopHighlight(state, 1)
	refused, commands = onTUIKey(live, 'f', descriptors)
	if refused.PaletteConfirm != nil || len(commands) != 0 || !strings.HasPrefix(refused.InlineError, "E_TUI_INLINE_ROW_KIND:") {
		t.Fatalf("f on a live row: confirm=%+v commands=%v error=%q, want refused", refused.PaletteConfirm, commands, refused.InlineError)
	}

	// `e` is bound only on the top view, and no other view gains it.
	for _, view := range []tuiView{viewTickets, viewFindings, viewLeases, viewReady} {
		if action, ok := inlineActionFor(view, 'e'); ok {
			t.Fatalf("view %v binds e to %+v", view, action)
		}
	}
}

// verifies: AIRA-312, AIRA-402 — the description and target scope id are
// captured at the keypress: a refresh between `e` and the size submit does not
// alter the mini-form description or the dispatched request's selector.
func TestTopResizeDescriptionIsCapturedAtTheKeypress(t *testing.T) {
	state := topResizeOpen(t, topResizeState(t, "session-a"))
	panel := state.Panels[viewTop]
	panel.Model = panelModel{}
	state.Panels[viewTop] = panel
	if body := inlineMiniFormBody(state.InlineAction); !strings.Contains(body, "current reserve 8192M") {
		t.Fatalf("mini-form body lost keypress-time description: %q", body)
	}
	state, commands := onInlineMiniFormSubmit(state, map[string]string{"memory_reserve": "2G"}, core.New(nil).DispatchDescriptors())
	if state.PaletteConfirm != nil || len(commands) != 1 || commands[0].Kind != cmdPalette || commands[0].Palette == nil || commands[0].Palette.Args["selector"] != topResizeJobID {
		t.Fatalf("commands=%+v confirm=%+v, want direct dispatch targeting %s", commands, state.PaletteConfirm, topResizeJobID)
	}
}

// verifies: AIRA-312, AIRA-402 — the `aira top` resize reaches the daemon
// through the palette's management arm (confine-resize is client-routed, which
// the palette otherwise refuses), as one project-less exchange; a daemon
// refusal is shown as a rejection carrying its code, without the old-daemon hint.
func TestTopResizeReachesTheDaemonThroughThePalette(t *testing.T) {
	state := topResizeOpen(t, topResizeState(t, "session-a"))
	state, commands := onInlineMiniFormSubmit(state, map[string]string{"memory_reserve": "2G"}, core.New(nil).DispatchDescriptors())
	if state.PaletteConfirm != nil || len(commands) != 1 || commands[0].Kind != cmdPalette || commands[0].Palette == nil {
		t.Fatalf("submit did not dispatch directly: confirm=%+v commands=%+v", state.PaletteConfirm, commands)
	}
	request := *commands[0].Palette

	var sent []daemon.RequestFrame
	reply := daemon.ResponseFrame{OK: true, Code: "OK"}
	d := &daemonDispatcher{}
	d.exchange = func(_ context.Context, _ string, frame daemon.RequestFrame) (daemon.ResponseFrame, error) {
		sent = append(sent, frame)
		return reply, nil
	}
	data, _ := json.Marshal(runner.ConfineResizeResult{Status: "resized", ScopeID: topResizeJobID, OldReserveBytes: 8 * gib, NewReserveBytes: 2 * gib})
	reply.Data = data
	result := executePaletteRequest(context.Background(), d, daemon.WorktreeScope{}, request)
	if len(sent) != 1 {
		t.Fatalf("resize sent %d frames (result %+v), want exactly one exchange", len(sent), result)
	}
	args := sent[0].Request.Args
	if sent[0].Request.Verb != "confine-resize" || args["selector"] != topResizeJobID || args["memory_reserve"] != "2G" || sent[0].Scope.Root != "" {
		t.Fatalf("frame=%+v, want a project-less confine-resize of %s to 2G", sent[0], topResizeJobID)
	}
	if result.Outcome != paletteApplied {
		t.Fatalf("outcome=%v text=%q, want applied", result.Outcome, result.Text)
	}

	reply = daemon.ResponseFrame{OK: false, Code: runner.CodeConfineResizeBelowUsage, Error: runner.CodeConfineResizeBelowUsage + ": using more"}
	result = executePaletteRequest(context.Background(), d, daemon.WorktreeScope{}, request)
	if result.Outcome != paletteRejected || !strings.Contains(result.Text, runner.CodeConfineResizeBelowUsage) || strings.Contains(result.Text, "predate") {
		t.Fatalf("refusal outcome=%v text=%q, want rejected with %s and no old-daemon hint", result.Outcome, result.Text, runner.CodeConfineResizeBelowUsage)
	}
}

// verifies: AIRA-342 — showInlineMiniForm pre-fills the InputField with
// pending.Values[name] when present (from SuggestedResize) and leaves it blank
// when absent.
func TestTopResizeMiniFormPrefillsSuggestedReserve(t *testing.T) {
	// False-pass guard: when live RSS*1.5 >= reserve (6G vs 8G), no suggestion is
	// computed and the input field starts blank.
	noSuggestDispatcher := &topDialogDispatcher{rss: 6 * gib, reply: core.Response{OK: true, Code: "OK", RawData: json.RawMessage(`{}`)}}
	runtimeNoSuggest, screenNoSuggest, keysNoSuggest := startTopDialogRuntime(t, noSuggestDispatcher, 100, 30)
	keysNoSuggest.press(t, runeKey('e'))
	text := waitForSimulationText(t, runtimeNoSuggest, screenNoSuggest, "New reserve")
	if strings.Contains(text, "1536M") || strings.Contains(text, "9216M") {
		t.Fatalf("no-suggestion prefill unexpectedly showed a suggested size:\n%s", text)
	}
	keysNoSuggest.press(t, specialKey(tcell.KeyEscape))
	keysNoSuggest.barrier(t)

	// False-fail (AIRA-342, AIRA-402): for alpha (8G reserve, 1G RSS ->
	// SuggestedResize 1536M), pressing `e` pre-fills 1536M and pressing Enter
	// twice dispatches confine-resize directly with 1536M (no confirmation modal)
	// and closes the mini-form back to the dashboard.
	dispatcher := &topDialogDispatcher{reply: core.Response{OK: true, Code: "OK", RawData: json.RawMessage(`{}`)}}
	runtime, screen, keys := startTopDialogRuntime(t, dispatcher, 100, 30)
	keys.press(t, runeKey('e'))
	prefilled := waitForSimulationText(t, runtime, screen, "1536M")
	if !strings.Contains(prefilled, "New reserve:") || !strings.Contains(prefilled, "1536M") {
		t.Fatalf("mini-form did not pre-fill 1536M:\n%s", prefilled)
	}
	keys.press(t, specialKey(tcell.KeyEnter), specialKey(tcell.KeyEnter))
	testdeadline.Eventually(t, time.Second, func() bool { return len(dispatcher.writes()) == 1 }, "submitting pre-filled form did not dispatch confine-resize")
	eventuallyOnUI(t, runtime, time.Second, func() bool { return !runtime.state.PaletteDispatching }, "direct resize dispatch did not settle")
	if page := frontPage(t, runtime); page != dashboardPage {
		t.Fatalf("direct resize success left %q open, want dashboardPage", page)
	}
	if onUI(t, runtime, func() bool { return runtime.state.PaletteConfirm != nil || runtime.state.PaletteOpen }) {
		t.Fatal("direct resize left confirmation or palette open")
	}
	write := dispatcher.writes()[0]
	if write.Verb != "confine-resize" || write.Args["memory_reserve"] != "1536M" || write.Args["selector"] != dialogTestJob {
		t.Fatalf("submitting pre-filled form dispatched %+v, want confine-resize 1536M", write)
	}

	// Daemon refusal after direct resize dispatch surfaces cleanly on paletteResultPage.
	dispatcher.mu.Lock()
	dispatcher.reply = core.Response{Code: runner.CodeConfineResizeBelowUsage, Error: runner.CodeConfineResizeBelowUsage + ": using more", Exit: 1}
	dispatcher.mu.Unlock()
	openResizeForm(t, runtime, screen, keys, "2G")
	text = waitForSimulationText(t, runtime, screen, runner.CodeConfineResizeBelowUsage)
	if page := frontPage(t, runtime); page != paletteResultPage || !strings.Contains(text, "REJECTED") {
		t.Fatalf("direct resize refusal page=%q text=\n%s", page, text)
	}
}
