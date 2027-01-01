package main

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/runner"
	"aira/internal/store"
	"aira/internal/testdeadline"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// AIRA-342. The owner's complaint, made executable on a real `aira top` runtime
// over a simulated terminal: which button has focus reads from the cell
// attributes alone, Enter presses the focused button, Cancel is the safe
// default, Esc cancels, a result shows no JSON until `d`, and a refused size is
// said in place, readable at 80 and at 28 columns.
//
// verifies: AIRA-342

const dialogTestJob = "CONFINE-alpha-101-aa@session-a"

// topDialogDispatcher serves one live job (alpha, 8G reserved, 1G in use) and
// answers a confine write with reply, recording it. It carries send-evidence
// (DispatchPalette), as the real daemon dispatcher does.
type topDialogDispatcher struct {
	mu    sync.Mutex
	reply core.Response
	sent  []core.Request
	// name and owner override the job's (alpha, session-a; dialogTestJob).
	name, owner string
	// caller, when set, is the session the runtime runs as instead of the job's
	// owner; queued is listed after the live job, still waiting (AIRA-271).
	caller string
	// rss, when > 0, overrides alpha's live RSS (default 1 GiB).
	rss    int64
	queued []runner.ConfineRecord
}

// job is the served job's scope id, name and owner.
func (d *topDialogDispatcher) job() (scope, name, owner string) {
	if d.name == "" {
		return dialogTestJob, "alpha", "session-a"
	}
	return "CONFINE-" + d.name + "-101-aa@" + d.owner, d.name, d.owner
}

func (d *topDialogDispatcher) Dispatch(ctx context.Context, _ daemon.WorktreeScope, request core.Request) core.Response {
	switch request.Verb {
	case "watch":
		<-ctx.Done()
		return core.Response{Code: daemon.CodeUnavailable, Error: ctx.Err().Error()}
	case "confine-list":
		scope, name, owner := d.job()
		rss := d.rss
		if rss <= 0 {
			rss = gib
		}
		record := topTestRecord(scope, name, 8*gib, rss)
		record.Owner = owner
		listing := topTestListing(topTestFrame(), record)
		listing.Queued = d.queued
		data, _ := json.Marshal(listing)
		return core.Response{OK: true, Code: "OK", RawData: data}
	case "confine-resize", "confine-kill", "confine-front", "confine-session-tier":
		d.mu.Lock()
		defer d.mu.Unlock()
		d.sent = append(d.sent, clonePaletteRequest(request))
		return d.reply
	}
	return core.Response{OK: true, Code: "OK", RawData: json.RawMessage(`{}`)}
}

func (d *topDialogDispatcher) DispatchPalette(ctx context.Context, scope daemon.WorktreeScope, request core.Request) paletteDispatchAttempt {
	return paletteDispatchAttempt{Response: d.Dispatch(ctx, scope, request), Send: paletteSendMayHaveBeenSent}
}

func (d *topDialogDispatcher) writes() []core.Request {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]core.Request(nil), d.sent...)
}

// startTopDialogRuntime runs a real `aira top` runtime on a simulated screen of
// the given size, as the job's own session, with alpha selected.
func startTopDialogRuntime(t *testing.T, dispatcher *topDialogDispatcher, width, height int) (*tuiRuntime, tcell.SimulationScreen, *keyTracker) {
	t.Helper()
	scope, _, owner := dispatcher.job()
	if dispatcher.caller != "" {
		owner = dispatcher.caller
	}
	t.Setenv("AIRA_CONFINE_OWNER", owner)
	ctx, cancel := context.WithCancel(context.Background())
	screen := tcell.NewSimulationScreen("UTF-8")
	screen.SetSize(width, height)
	runtime := newTopRuntime(ctx, dispatcher, nil, nil, nil, screen)
	keys := trackKeys(runtime, screen)
	done := make(chan error, 1)
	go func() { done <- runtime.run() }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-testdeadline.After(5 * time.Second):
			t.Error("top runtime did not exit after cancel")
		}
	})
	resizeBoardScreen(t, runtime, screen, width, height)
	eventuallyOnUI(t, runtime, testdeadline.Wait(10*time.Second), func() bool {
		for index, row := range runtime.state.Panels[viewTop].Model.Rows {
			if row.ID == scope {
				runtime.tables[viewTop].Select(index+1, 0)
				return true
			}
		}
		return false
	}, "alpha never reached the top model")
	return runtime, screen, keys
}

// openResizeForm presses `e` on alpha, clears any pre-filled suggestion,
// types size and presses Enter twice: the first moves from the field to
// Continue, the second presses Continue.
func openResizeForm(t *testing.T, runtime *tuiRuntime, screen tcell.SimulationScreen, keys *keyTracker, size string) {
	t.Helper()
	keys.press(t, runeKey('e'))
	waitForSimulationText(t, runtime, screen, "New reserve")
	keys.press(t, specialKey(tcell.KeyCtrlU))
	keys.typeText(size)
	keys.press(t, specialKey(tcell.KeyEnter), specialKey(tcell.KeyEnter))
}

func openKillConfirmation(t *testing.T, runtime *tuiRuntime, screen tcell.SimulationScreen, keys *keyTracker) {
	t.Helper()
	keys.press(t, runeKey('K'), runeKey('K'))
	waitForSimulationText(t, runtime, screen, "Confirm DESTRUCTIVE")
}

// buttonCell is how a button label is drawn: its first letter's attributes and
// whether the ▶ marker sits two cells before it. The screen is read bottom-up,
// so the button row is found before a title that shares its word.
type buttonCell struct {
	found, reverse, bold, dim, marked bool
}

func readButton(t *testing.T, runtime *tuiRuntime, screen tcell.SimulationScreen, label string) buttonCell {
	t.Helper()
	return onUI(t, runtime, func() buttonCell {
		cells, width, height := screen.GetContents()
		for row := height - 1; row >= 0; row-- {
			line := make([]rune, width)
			for column := range line {
				line[column] = ' '
				if runes := cells[row*width+column].Runes; len(runes) > 0 {
					line[column] = runes[0]
				}
			}
			at := strings.Index(string(line), label)
			if at < 0 {
				continue
			}
			column := len([]rune(string(line)[:at]))
			_, _, attrs := cells[row*width+column].Style.Decompose()
			return buttonCell{
				found: true, reverse: attrs&tcell.AttrReverse != 0, bold: attrs&tcell.AttrBold != 0,
				dim: attrs&tcell.AttrDim != 0, marked: column >= 2 && line[column-2] == '▶',
			}
		}
		return buttonCell{}
	})
}

func assertFocusedButton(t *testing.T, runtime *tuiRuntime, screen tcell.SimulationScreen, focused, idle, when string) {
	t.Helper()
	got, other := readButton(t, runtime, screen, focused), readButton(t, runtime, screen, idle)
	if !got.found || !other.found {
		t.Fatalf("%s: buttons not drawn (%s=%+v %s=%+v)\n%s", when, focused, got, idle, other, simulationTextOnUI(t, runtime, screen))
	}
	if !got.reverse || !got.bold || got.dim || !got.marked {
		t.Fatalf("%s: focused %s is not reverse, bold, undimmed and ▶-marked: %+v", when, focused, got)
	}
	if other.reverse || other.bold || !other.dim || other.marked {
		t.Fatalf("%s: idle %s is not plain, dim and unmarked: %+v", when, idle, other)
	}
}

// verifies: AIRA-342 item 1, AIRA-402, at 80x24 — the kill confirmation starts
// on Cancel; focus reads from attributes and the marker; Left, Right and Tab
// move it; Enter presses only the focused button; Esc cancels.
func TestDialogButtonFocusEnterAndEsc(t *testing.T) {
	dispatcher := &topDialogDispatcher{reply: core.Response{OK: true, Code: "OK", RawData: json.RawMessage(`{}`)}}
	runtime, screen, keys := startTopDialogRuntime(t, dispatcher, 80, 24)
	openKillConfirmation(t, runtime, screen, keys)
	if text := simulationTextOnUI(t, runtime, screen); !strings.Contains(text, "Tab/←→ move · Enter presses ▶ · Esc cancels") {
		t.Fatalf("the confirmation carries no key hint:\n%s", text)
	}
	assertFocusedButton(t, runtime, screen, "Cancel", "Confirm", "initial focus")
	// The whole short confirmation is on screen without scrolling, even after
	// `d` (which a confirmation does not take).
	keys.press(t, runeKey('d'))
	keys.barrier(t)
	body := onUI(t, runtime, func() string {
		frame, _ := runtime.outerPages.GetPage(paletteConfirmPage).(*dialogFrame)
		if frame == nil {
			return ""
		}
		return frame.content.(*tview.Flex).GetItem(0).(*tview.TextView).GetText(true)
	})
	inside, _ := dialogInterior(t, runtime, screen, "")
	if !strings.Contains(body, "Action: confine-kill") || !strings.Contains(inside, strings.Join(strings.Fields(body), "")) {
		t.Fatalf("the confirmation %q is not whole inside the dialog:\n%s", body, simulationTextOnUI(t, runtime, screen))
	}
	// The request's exact arguments are in it, through the last one, and the
	// hint offers no scrolling it does not need.
	if !strings.Contains(inside, "Sends:owner=session-aselector="+dialogTestJob+"slice=") || !strings.Contains(inside, "steal=false") || strings.Contains(inside, "PgUp") {
		t.Fatalf("the confirmation does not show the request's arguments through steal=false, or offers scrolling:\n%s", simulationTextOnUI(t, runtime, screen))
	}
	keys.press(t, specialKey(tcell.KeyLeft))
	assertFocusedButton(t, runtime, screen, "Confirm", "Cancel", "after Left")
	keys.press(t, specialKey(tcell.KeyRight))
	assertFocusedButton(t, runtime, screen, "Cancel", "Confirm", "after Right")

	keys.press(t, specialKey(tcell.KeyEnter))
	keys.barrier(t)
	if writes := dispatcher.writes(); len(writes) != 0 || onUI(t, runtime, func() bool { return runtime.state.PaletteOpen }) {
		t.Fatalf("Enter on Cancel sent %+v or left the dialog open", writes)
	}

	openKillConfirmation(t, runtime, screen, keys)
	keys.press(t, specialKey(tcell.KeyTab))
	assertFocusedButton(t, runtime, screen, "Confirm", "Cancel", "after Tab")
	keys.press(t, specialKey(tcell.KeyEscape))
	keys.barrier(t)
	if writes := dispatcher.writes(); len(writes) != 0 || onUI(t, runtime, func() bool { return runtime.state.PaletteOpen }) {
		t.Fatalf("Esc sent %+v or left the dialog open", writes)
	}

	openKillConfirmation(t, runtime, screen, keys)
	keys.press(t, specialKey(tcell.KeyTab), specialKey(tcell.KeyEnter))
	testdeadline.Eventually(t, time.Second, func() bool { return len(dispatcher.writes()) == 1 }, "Enter on Confirm sent nothing")
	if write := dispatcher.writes()[0]; write.Verb != "confine-kill" || write.Args["selector"] != dialogTestJob {
		t.Fatalf("Enter on Confirm sent %+v, want alpha's kill", write)
	}
}

// verifies: AIRA-342 item 2 — the result shows no JSON until `d`, which shows
// the raw reply and hides it again.
func TestDialogResultHidesJSONBehindD(t *testing.T) {
	data, _ := json.Marshal(runner.ConfineKillResult{Status: "killed", Phase: "running", ScopeID: dialogTestJob, Name: "alpha", Owner: "session-a"})
	dispatcher := &topDialogDispatcher{reply: core.Response{OK: true, Code: "OK", RawData: data}}
	runtime, screen, keys := startTopDialogRuntime(t, dispatcher, 80, 24)
	openKillConfirmation(t, runtime, screen, keys)
	keys.press(t, specialKey(tcell.KeyTab), specialKey(tcell.KeyEnter))
	text := waitForSimulationText(t, runtime, screen, "APPLIED")
	for _, want := range []string{"Name: alpha (owner session-a)", "Status: killed", "Phase: running", "Esc closes · d details"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the result does not say %q:\n%s", want, text)
		}
	}
	if strings.ContainsAny(text, "{}") || strings.Contains(text, `"scope_id"`) {
		t.Fatalf("the result shows JSON before d:\n%s", text)
	}
	keys.press(t, runeKey('d'))
	keys.barrier(t)
	if text = simulationTextOnUI(t, runtime, screen); !strings.Contains(text, `"scope_id": "`+dialogTestJob+`"`) {
		t.Fatalf("d did not reveal the raw reply:\n%s", text)
	}
	keys.press(t, runeKey('d'))
	keys.barrier(t)
	if text = simulationTextOnUI(t, runtime, screen); strings.Contains(text, `"scope_id"`) {
		t.Fatalf("a second d did not hide the details:\n%s", text)
	}
}

// verifies: AIRA-342 item 3 — a refused size is said on its own line above the
// form, whole and inside the dialog, at 80 and at 28 columns; the form stays,
// and editing the value clears the refusal.
func TestDialogRefusedSizeIsShownAboveTheForm(t *testing.T) {
	_, parseErr := runner.ParseConfineResizeReserve("2")
	want := "E_CONFINE_ARGUMENT_INVALID: new reserve " + strconv.Quote("2") + ": " + parseErr.Error()
	for _, width := range []int{80, 28} {
		t.Run(strconv.Itoa(width), func(t *testing.T) {
			runtime, screen, keys := startTopDialogRuntime(t, &topDialogDispatcher{}, width, 24)
			openResizeForm(t, runtime, screen, keys, "2")
			keys.barrier(t)
			inside, field := dialogInterior(t, runtime, screen, "New reserve")
			if !strings.Contains(inside, strings.ReplaceAll(want, " ", "")) {
				t.Fatalf("the refusal %q is not whole inside the dialog:\n%s", want, simulationTextOnUI(t, runtime, screen))
			}
			if field < 0 || strings.Index(inside, "E_CONFINE") > field {
				t.Fatalf("the refusal is not above the field:\n%s", simulationTextOnUI(t, runtime, screen))
			}
			if page := onUI(t, runtime, func() string { name, _ := runtime.outerPages.GetFrontPage(); return name }); page != inlinePage {
				t.Fatalf("a refused size left the form for %q", page)
			}
			// Editing the value retires the refusal, which was about the old value.
			keys.typeText("G")
			keys.barrier(t)
			if text := simulationTextOnUI(t, runtime, screen); strings.Contains(text, "E_CONFINE") {
				t.Fatalf("the refusal outlived the value it judged:\n%s", text)
			}
		})
	}
}

// verifies: AIRA-342 item 1 — with the longest job name (100) and owner (64)
// the CLI accepts on a short viewport, the kill confirmation is taller than the
// viewport allows: the hint says PgUp/PgDn scroll, the buttons stay with Cancel
// focused, and PgDn reaches the last argument (the form holds the focus; the
// keys go to the body).
func TestDialogLongConfirmationScrollsToItsLastArgument(t *testing.T) {
	dispatcher := &topDialogDispatcher{name: strings.Repeat("n", 100), owner: strings.Repeat("o", 64), reply: core.Response{OK: true, Code: "OK", RawData: json.RawMessage(`{}`)}}
	runtime, screen, keys := startTopDialogRuntime(t, dispatcher, 80, 18)
	openKillConfirmation(t, runtime, screen, keys)
	inside, _ := dialogInterior(t, runtime, screen, "")
	if strings.Contains(inside, "steal=false") || !strings.Contains(inside, "PgUp/PgDnscroll") {
		t.Fatalf("premise: the long confirmation fits, or the hint does not offer scrolling:\n%s", simulationTextOnUI(t, runtime, screen))
	}
	for press := 0; press < 10 && !strings.Contains(inside, "steal=false"); press++ {
		keys.press(t, specialKey(tcell.KeyPgDn))
		keys.barrier(t)
		inside, _ = dialogInterior(t, runtime, screen, "")
	}
	if !strings.Contains(inside, "steal=false") {
		t.Fatalf("PgDn never reached the last argument:\n%s", simulationTextOnUI(t, runtime, screen))
	}
	assertFocusedButton(t, runtime, screen, "Cancel", "Confirm", "after PgDn")
	if writes := dispatcher.writes(); len(writes) != 0 {
		t.Fatalf("scrolling sent %+v", writes)
	}
}

// verifies: AIRA-342 item 3 — a refusal of a pasted 600-character value stays
// inside the dialog at 80x24, 28x24 and a short 28x14: its code is above the
// field, the value is echoed clipped (then the reason, where the rows allow),
// and nothing is drawn above the dialog's top border.
func TestDialogRefusalOfALongValueStaysInsideTheDialog(t *testing.T) {
	long := strings.Repeat("x", 600)
	for _, size := range [][2]int{{80, 24}, {28, 24}, {28, 14}} {
		width, height := size[0], size[1]
		t.Run(strconv.Itoa(width)+"x"+strconv.Itoa(height), func(t *testing.T) {
			runtime, screen, keys := startTopDialogRuntime(t, &topDialogDispatcher{}, width, height)
			openResizeForm(t, runtime, screen, keys, long)
			keys.barrier(t)
			text := simulationTextOnUI(t, runtime, screen)
			inside, field := dialogInterior(t, runtime, screen, "New reserve")
			code := strings.Index(inside, "E_CONFINE_ARGUMENT_INVALID:newreserve")
			if code < 0 || field < 0 || code > field {
				t.Fatalf("the refusal's code is not inside the dialog above the field:\n%s", text)
			}
			if height == 24 && !strings.Contains(inside, `"`+strings.Repeat("x", 24)+`…"must`) {
				t.Fatalf("the refusal does not echo the value clipped, then its reason:\n%s", text)
			}
			if !strings.Contains(inside, "Continue") || !strings.Contains(inside, "Esccancels") {
				t.Fatalf("the buttons or the hint left the dialog:\n%s", text)
			}
			rows := strings.Split(text, "\n")
			for index, row := range rows {
				if strings.Contains(row, "Lower reserve") {
					if !strings.ContainsAny(row, "┌╔") {
						t.Fatalf("the title row is not the dialog's top border: %q\n%s", row, text)
					}
					for _, above := range rows[:index] {
						if strings.Contains(above, "xx") || strings.Contains(above, "E_CONFINE") {
							t.Fatalf("the refusal is drawn above the dialog:\n%s", text)
						}
					}
					return
				}
			}
			t.Fatalf("the dialog's title row is not on screen:\n%s", text)
		})
	}
}

// dialogInterior is the text between the dialog's side borders, row after row,
// with spaces removed (wrapping moves words between rows), and where marker
// begins in it (-1 when absent).
func dialogInterior(t *testing.T, runtime *tuiRuntime, screen tcell.SimulationScreen, marker string) (string, int) {
	t.Helper()
	var inside strings.Builder
	lines := strings.Split(simulationTextOnUI(t, runtime, screen), "\n")
	hasDouble := false
	for _, line := range lines {
		if strings.Contains(line, "║") {
			hasDouble = true
			break
		}
	}
	border := "│"
	if hasDouble {
		border = "║"
	}
	for _, line := range lines {
		left, right := strings.Index(line, border), strings.LastIndex(line, border)
		if left >= 0 && right > left {
			inside.WriteString(strings.ReplaceAll(line[left+len(border):right], " ", ""))
		}
	}
	text := inside.String()
	return text, strings.Index(text, strings.ReplaceAll(marker, " ", ""))
}

// verifies: AIRA-342 item 2 — a verdict reply keeps its verdict and its code,
// never "malformed"; a reply missing a field never has it made up.
func TestPaletteResultKeepsVerdictsAndInventsNothing(t *testing.T) {
	report, _ := json.Marshal(map[string]any{"Verdict": "unevaluated", "Code": "U_CHECK_UNEVALUATED"})
	verdict := classifyPaletteDispatch(paletteDispatchAttempt{Response: core.Response{OK: true, Code: "UNEVALUATED", RawData: report}})
	head, _, _ := strings.Cut(verdict.Text, "\n")
	if verdict.Outcome != paletteApplied || head != "VERDICT UNEVALUATED: the daemon could not establish a result, so it is not a pass." ||
		!strings.Contains(verdict.Text, "Code: U_CHECK_UNEVALUATED") {
		t.Fatalf("verdict reply = %#v", verdict)
	}
	if strings.Contains(verdict.Text, "malformed") || strings.Contains(verdict.Text, "APPLIED") {
		t.Fatalf("verdict reply worded as something else: %q", verdict.Text)
	}
	// UNEVALUATED is also the code of a check that established a fail and could
	// not establish the rest (core.Do; exit 1): the headline keeps that fail and
	// never says "not a fail".
	mixed := store.CheckReport{Verdict: "fail", Unevaluated: true,
		Findings:            []store.CheckFinding{{Code: "E_RELATION_CYCLE", Subject: "AIRA-1", Kind: "error"}},
		UnevaluatedFindings: []store.CheckFinding{{Code: "U_TRACE_UNSCANNED", Subject: "AIRA-2", Kind: "unevaluated"}}}
	mixedResult := classifyPaletteDispatch(paletteDispatchAttempt{Response: core.Response{OK: true, Code: "UNEVALUATED", Data: mixed}})
	if mixedHead, _, _ := strings.Cut(mixedResult.Text, "\n"); mixedHead != "VERDICT UNEVALUATED: the result is a fail, and the daemon could not establish the rest." ||
		strings.Contains(mixedResult.Text, "not a fail") || !strings.Contains(mixedResult.Text, "• AIRA-1: E_RELATION_CYCLE") {
		t.Fatalf("a fail-plus-unevaluated report loses its fail:\n%s", mixedResult.Text)
	}

	// Bounded: the verdict's reason comes before passes, at most five lines,
	// then a count of the rest.
	var entries []map[string]any
	for index := range 6 {
		entries = append(entries, map[string]any{"subject": "ok-" + strconv.Itoa(index), "verdict": "pass"})
	}
	entries = append(entries, map[string]any{"subject": "AIRA-9", "verdict": "unevaluated", "code": "U_TRACE_UNSCANNED"})
	manyRaw, _ := json.Marshal(map[string]any{"verdict": "unevaluated", "unevaluated_findings": entries})
	bounded := classifyPaletteDispatch(paletteDispatchAttempt{Response: core.Response{OK: true, Code: "UNEVALUATED", RawData: manyRaw}})
	if lines := strings.Split(bounded.Text, "\n"); !strings.HasPrefix(bounded.Text, "VERDICT UNEVALUATED") || len(lines) != 7 ||
		lines[1] != "• AIRA-9: unevaluated U_TRACE_UNSCANNED" || lines[6] != "• … and 2 more (d shows them)" {
		t.Fatalf("a long check report is not the reason first, five lines, then the count:\n%s", bounded.Text)
	}
	check := store.CheckReport{Verdict: "fail", Findings: []store.CheckFinding{{Code: "E_RELATION_CYCLE", Subject: "AIRA-1", Message: "cycle through AIRA-2", Kind: "error"}},
		Warnings: []store.CheckFinding{{Code: "E_COMPUTE_CONSERVATION", Subject: "AIRA-3", Kind: "warning"}}}
	failed := classifyPaletteDispatch(paletteDispatchAttempt{Response: core.Response{OK: true, Code: "FAIL", Data: check}})
	if !strings.Contains(failed.Text, "• AIRA-1: E_RELATION_CYCLE cycle through AIRA-2\n• warning: AIRA-3: E_COMPUTE_CONSERVATION") {
		t.Fatalf("check report text lacks its finding, or does not label its warning:\n%s", failed.Text)
	}

	partial := classifyPaletteDispatch(paletteDispatchAttempt{Response: core.Response{OK: true, Code: "OK", RawData: json.RawMessage(`{"new_reserve_bytes":2147483648}`)}})
	if partial.Text != "APPLIED: the daemon accepted the request." {
		t.Fatalf("a reply with only the new size = %q, want the bare acceptance (no before value, no change claimed)", partial.Text)
	}
	unknown := classifyPaletteDispatch(paletteDispatchAttempt{Response: core.Response{OK: true, Code: "OK", RawData: json.RawMessage(`{"queued":[1,2]}`)}})
	if unknown.Text != "APPLIED: the daemon accepted the request." || !strings.Contains(unknown.Details, `"queued"`) {
		t.Fatalf("an unrecognised reply = %#v, want the bare acceptance and the raw reply in Details", unknown)
	}
	refusal := classifyPaletteDispatch(paletteDispatchAttempt{Response: core.Response{Code: "E_X", Error: "it broke", RawData: json.RawMessage(`{"hint":"pass --steal"}`)}})
	if refusal.Text != "REJECTED: the daemon refused the request.\nE_X: it broke\nHint: pass --steal" {
		t.Fatalf("refusal = %q", refusal.Text)
	}
}

// cellAttrsAt finds the first occurrence of needle on screen and returns its
// row, column, and first-rune tcell attributes.
func cellAttrsAt(t *testing.T, runtime *tuiRuntime, screen tcell.SimulationScreen, needle string) (bool, tcell.AttrMask) {
	t.Helper()
	type cellProbe struct {
		found bool
		attrs tcell.AttrMask
	}
	got := onUI(t, runtime, func() cellProbe {
		cells, width, height := screen.GetContents()
		for row := 0; row < height; row++ {
			line := make([]rune, width)
			for col := 0; col < width; col++ {
				line[col] = ' '
				if runes := cells[row*width+col].Runes; len(runes) > 0 {
					line[col] = runes[0]
				}
			}
			at := strings.Index(string(line), needle)
			if at < 0 {
				continue
			}
			col := len([]rune(string(line)[:at]))
			_, _, a := cells[row*width+col].Style.Decompose()
			return cellProbe{found: true, attrs: a}
		}
		return cellProbe{}
	})
	return got.found, got.attrs
}

// verifies: AIRA-342 — overlays use ShowPage+SendToFront and dialogFrame.Draw
// dims existing screen cells instead of blanking the dashboard behind them,
// and closing restores undimmed cells and table focus.
func TestDialogOverlayPreservesAndDimsDashboardCells(t *testing.T) {
	dispatcher := &topDialogDispatcher{reply: core.Response{OK: true, Code: "OK", RawData: json.RawMessage(`{}`)}}
	runtime, screen, keys := startTopDialogRuntime(t, dispatcher, 100, 30)
	waitForSimulationText(t, runtime, screen, "System RAM")
	waitForSimulationText(t, runtime, screen, "total 65536M")

	// Before opening any overlay, dashboard text is undimmed.
	found, attrs := cellAttrsAt(t, runtime, screen, "System RAM")
	if !found || attrs&tcell.AttrDim != 0 {
		t.Fatalf("before overlay: System RAM found=%v attrs=%v, want undimmed", found, attrs)
	}

	// Open confirmation overlay over the top dashboard.
	openKillConfirmation(t, runtime, screen, keys)

	// Underlying dashboard cells outside the centered dialog remain visible AND dimmed.
	found, attrs = cellAttrsAt(t, runtime, screen, "System RAM")
	if !found {
		t.Fatalf("dashboard text 'System RAM' was blanked behind confirmation overlay:\n%s", simulationTextOnUI(t, runtime, screen))
	}
	if attrs&tcell.AttrDim == 0 {
		t.Fatalf("dashboard text 'System RAM' behind confirmation overlay is not dimmed (attrs=%v)", attrs)
	}
	foundLegend, attrsLegend := cellAttrsAt(t, runtime, screen, "w pools")
	if !foundLegend || attrsLegend&tcell.AttrDim == 0 {
		t.Fatalf("bottom key legend behind confirmation overlay found=%v attrs=%v, want visible and dimmed", foundLegend, attrsLegend)
	}

	// Dialog's own title/body inside the centered box is NOT dimmed.
	foundTitle, attrsTitle := cellAttrsAt(t, runtime, screen, "Confirm DESTRUCTIVE")
	if !foundTitle || attrsTitle&tcell.AttrDim != 0 {
		t.Fatalf("dialog title found=%v attrs=%v, want visible and undimmed", foundTitle, attrsTitle)
	}

	// Closing with Esc returns front page to dashboard, restores table focus, and undims dashboard cells.
	keys.press(t, specialKey(tcell.KeyEscape))
	keys.barrier(t)
	if front := frontPage(t, runtime); front != dashboardPage {
		t.Fatalf("after Esc frontPage=%q, want %q", front, dashboardPage)
	}
	if !onUI(t, runtime, func() bool { return runtime.tables[viewTop].HasFocus() }) {
		t.Fatal("after closing overlay, focus did not return to top table")
	}
	found, attrs = cellAttrsAt(t, runtime, screen, "System RAM")
	if !found || attrs&tcell.AttrDim != 0 {
		t.Fatalf("after Esc: System RAM found=%v attrs=%v, want undimmed", found, attrs)
	}

	// Command palette overlay (`:`, a project's TUI only) also keeps the dashboard
	// visible and dimmed underneath.
	onUI(t, runtime, func() bool { runtime.state.Projectless = false; return true })
	keys.press(t, runeKey(':'))
	waitForSimulationText(t, runtime, screen, "Command palette")
	found, attrs = cellAttrsAt(t, runtime, screen, "System RAM")
	if !found || attrs&tcell.AttrDim == 0 {
		t.Fatalf("behind palette overlay: System RAM found=%v attrs=%v, want visible and dimmed", found, attrs)
	}
	keys.press(t, specialKey(tcell.KeyEscape))
	keys.barrier(t)
	if !onUI(t, runtime, func() bool { return runtime.tables[viewTop].HasFocus() }) {
		t.Fatal("after closing palette, focus did not return to top table")
	}
}
