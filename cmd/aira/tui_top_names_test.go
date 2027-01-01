package main

import (
	"strings"
	"testing"
	"time"

	"aira/internal/runner"
	"aira/internal/testdeadline"

	"github.com/gdamore/tcell/v2"
)

// verifies: AIRA-442 — while tmux cannot be asked, both views say why in one line
// under the view names and show a working session's last recorded name dimmed (in
// the Jobs view without a visit to the Tiers view); a session with no recorded
// name keeps its short id; once tmux answers the notice and the dimming are gone.
// Mutations: the history read only for the Tiers view; a stored name not dimmed;
// the notice kept.
func TestSessionNamesWhileTmuxCannotBeAsked(t *testing.T) {
	const reason = "the tmux socket /run/x/default is missing"
	dispatcher := newTiersDispatcher()
	unread := func(d *tiersDispatcher, why string) {
		for _, records := range [][]runner.ConfineRecord{d.list.Scopes, d.list.Queued} {
			for index := range records {
				records[index].Pane, records[index].PaneError = nil, why
			}
		}
	}
	dispatcher.history.Sessions = append(dispatcher.history.Sessions, runner.ConfineSession{Owner: ownerDeploy, SessionName: "deploy-main", LastEndedMS: 1})
	dispatcher.set(func(d *tiersDispatcher) { unread(d, reason) })
	runtime, screen, keys := startSwapTop(t, dispatcher, 200, 40, "2:Tiers")
	waitForSimulationText(t, runtime, screen, "deploy-main")
	dim := func(text string) bool {
		x, y := onScreen(t, runtime, screen, text)
		return onUI(t, runtime, func() bool {
			cells, width, _ := screen.GetContents()
			_, _, attributes := cells[y*width+x].Style.Decompose()
			return attributes&tcell.AttrDim != 0
		})
	}
	for _, view := range []rune{'1', '2'} {
		keys.press(t, runeKey(view))
		keys.barrier(t)
		text := simulationTextOnUI(t, runtime, screen)
		if !strings.Contains(strings.Split(text, "\n")[1], reason) {
			t.Fatalf("view %c: no notice on the second line:\n%s", view, text)
		}
		if !dim("deploy-main") {
			t.Fatalf("view %c: a stored name reads as a live one:\n%s", view, text)
		}
		if !strings.Contains(text, "agy-00000002") {
			t.Fatalf("view %c: a session with no recorded name lost its id:\n%s", view, text)
		}
	}
	dispatcher.set(func(d *tiersDispatcher) {
		unread(d, "")
		name := "deploy-main"
		d.list.Scopes[0].Pane, d.list.Queued[0].Pane = &name, &name
	})
	testdeadline.Eventually(t, testdeadline.Wait(10*time.Second), func() bool {
		return !strings.Contains(simulationTextOnUI(t, runtime, screen), reason)
	}, "the notice stayed after tmux answered")
	for _, view := range []rune{'1', '2'} {
		keys.press(t, runeKey(view))
		keys.barrier(t)
		if dim("deploy-main") {
			t.Fatalf("view %c: a live name is dimmed", view)
		}
	}
}
