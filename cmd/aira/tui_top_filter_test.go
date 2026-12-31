package main

// AIRA-442: the filter line of the `aira top` views.

import (
	"strings"
	"testing"

	"aira/internal/runner"

	"github.com/gdamore/tcell/v2"
)

// verifies: AIRA-442 — `/`, text, Enter and Esc on the real runtime, in the Jobs
// and the Tiers view, with the mouse on and off, a refresh in mid-typing and a
// click and the wheel on the table before it ends: the rows narrow to the session
// named, the footer says so and counts, a notice does not push that off, and Esc
// brings every row back. Mutations: no Esc in one view's key table; the notice
// before the filter; the band headers counted.
func TestFilterOnTheRealRuntime(t *testing.T) {
	runtime, screen, keys := startTiers(t, newTiersDispatcher(), 150, 40)
	for _, step := range []struct {
		view      rune
		shown     string
		here, not string
	}{
		{'1', `filter "deploy-main": 2 of 3 shown (Esc clears)`, "test", "sweep"},
		{'2', `filter "deploy-main": 1 of 4 shown (Esc clears)`, "deploy-main", "field-notes"},
	} {
		for _, mouse := range []string{"on", "off"} {
			keys.press(t, runeKey(step.view), runeKey('/'))
			keys.typeText("deploy")
			keys.barrier(t)
			onUIDraw(t, runtime, func() struct{} { runtime.render(); return struct{}{} })
			x, y := onScreen(t, runtime, screen, "SESSION")
			keys.click(t, x, y+2)
			keys.mouse(t, x, y+2, tcell.WheelDown)
			keys.typeText("-main")
			keys.press(t, specialKey(tcell.KeyEnter))
			text := simulationTextOnUI(t, runtime, screen)
			if !strings.Contains(text, step.shown) || !strings.Contains(text, step.here) || strings.Contains(text, step.not) {
				t.Fatalf("view %c, mouse %s, filtered:\n%s", step.view, mouse, text)
			}
			onUIDraw(t, runtime, func() struct{} { runtime.state.Top.Notice = "a message"; runtime.render(); return struct{}{} })
			if text := simulationTextOnUI(t, runtime, screen); !strings.Contains(text, step.shown+" | a message") {
				t.Fatalf("view %c: a notice displaces the filter:\n%s", step.view, text)
			}
			keys.press(t, specialKey(tcell.KeyEscape))
			if text := simulationTextOnUI(t, runtime, screen); strings.Contains(text, `filter "`) || !strings.Contains(text, step.not) {
				t.Fatalf("view %c, mouse %s, after Esc:\n%s", step.view, mouse, text)
			}
			keys.press(t, runeKey('M'))
		}
	}
}

// verifies: AIRA-442 — a dialog that opens while the filter line is being typed
// in (the refusal of an earlier key) and is closed gives the keyboard back to the
// line. Before, the table had it, the line stayed open, and Enter, Esc and q did
// nothing at all. Mutation: the focus given to the table.
func TestFilterLineGetsTheKeyboardBackFromADialog(t *testing.T) {
	dispatcher := newTiersDispatcher()
	hold := make(chan struct{})
	dispatcher.set(func(d *tiersDispatcher) { d.refuse, d.hold = "E_CONFINE_SESSION_TIERS_FULL", hold })
	runtime, screen, keys := startTiers(t, dispatcher, 150, 40)
	keys.press(t, runeKey('+'), runeKey('/'))
	keys.typeText("dep")
	keys.barrier(t)
	close(hold)
	waitForSimulationText(t, runtime, screen, "refused")
	keys.press(t, specialKey(tcell.KeyEscape))
	keys.typeText("loy")
	keys.press(t, specialKey(tcell.KeyEnter))
	if text := simulationTextOnUI(t, runtime, screen); !strings.Contains(text, `filter "deploy": 1 of 4 shown`) {
		t.Fatalf("after the dialog:\n%s", text)
	}
}

// verifies: AIRA-442 — a job matches by everything its row shows and by the start
// of a full id, not by the parts of an id that no column shows. Mutations: one
// field left out; the scope id searched whole.
func TestFilterMatchesWhatTheRowShows(t *testing.T) {
	pane, repo, name, command, cwd, pid := "deploy-main", repoAira, "aira-core", "make ci", "/home/x/work", 4242
	record := topTestRecord("CONFINE-gate-4242-c0ffee@"+ownerDeploy, "gate", gib, gib)
	record.Owner, record.Pane, record.Repo, record.RepoName = ownerDeploy, &pane, &repo, &name
	record.Command, record.Cwd, record.SupervisorPID = &command, &cwd, &pid
	marks := map[string]string{ownerDeploy: "lowest"}
	for text, want := range map[string]bool{
		"GATE": true, "4242": true, "Deploy-M": true, "cc-1a2b": true, "lowest": true, "aira-core": true, "make c": true, "x/work": true,
		ownerDeploy: true, "CONFINE-gate-4242-c0ffee": true, "c0ffee": false, "4000-8000": false, "nothing": false, "": true,
	} {
		if got := topRecordMatchesFilter(record, topLook{marks: marks}, strings.ToLower(text)); got != want {
			t.Errorf("filter %q matches: %v, want %v", text, got, want)
		}
	}
	other := runner.ConfineRecord{Name: "bare"}
	if topRecordMatchesFilter(other, topLook{}, "unevaluated") {
		t.Error("a missing value matches as text")
	}
}
