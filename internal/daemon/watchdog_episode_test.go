package daemon

import (
	"bytes"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"testing"
)

// watchdogEpisodeInput is one thing that can happen to an episode: a memory
// sample (settle nil) or the result of an action.
type watchdogEpisodeInput struct {
	name      string
	available int64
	ok        bool
	settle    *watchdogActResult
}

func watchdogEpisodeInputs() []watchdogEpisodeInput {
	acted, noVictim, unevaluated := watchdogActed, watchdogNoVictim, watchdogUnevaluated
	return []watchdogEpisodeInput{
		{name: "low", available: 999, ok: true},
		{name: "low boundary is healthy", available: 1000, ok: true},
		{name: "below recovery", available: 1999, ok: true},
		{name: "recovered", available: 2000, ok: true},
		{name: "unreadable"},
		{name: "acted", settle: &acted},
		{name: "no victim", settle: &noVictim},
		{name: "unevaluated", settle: &unevaluated},
	}
}

// verifies: AIRA-419 — every declared edge is taken and no other one can be.
func TestWatchdogEpisodeEdges(t *testing.T) {
	if err := walkWatchdogEpisode(t); err != nil {
		t.Fatal(err)
	}
}

// verifies: AIRA-419 — the walk above can fail: it rejects the table with any one
// edge removed, and with any one edge added.
func TestWatchdogEpisodeWalkRejectsEveryWrongTable(t *testing.T) {
	original := watchdogEdges
	t.Cleanup(func() { watchdogEdges = original })
	phases := []watchdogPhase{watchdogIdle, watchdogArming, watchdogActing, watchdogCritical, watchdogHold}
	for _, from := range phases {
		for _, to := range phases {
			watchdogEdges = maps.Clone(original)
			change := "added"
			if slices.Contains(original[from], to) {
				change = "removed"
				watchdogEdges[from] = slices.DeleteFunc(slices.Clone(original[from]), func(p watchdogPhase) bool { return p == to })
			} else {
				watchdogEdges[from] = append(slices.Clone(original[from]), to)
			}
			if walkWatchdogEpisode(t) == nil {
				t.Errorf("edge %s -> %s %s: the walk still passes", from, to, change)
			}
		}
	}
}

// walkWatchdogEpisode takes EVERY state the machine can reach (its state is
// finite) through every input, and returns the first contradiction with
// watchdogEdges or with what the states mean.
func walkWatchdogEpisode(t *testing.T) error {
	t.Helper()
	taken := map[[2]watchdogPhase]bool{}
	for _, debounce := range []int{1, 3} {
		limits := watchdogThresholds{lowMemAvailable: 1000, recoverMemAvailable: 2000, minVictimRSS: 100, debounce: debounce}
		seen := map[watchdogEpisode]bool{{}: true}
		for queue := []watchdogEpisode{{}}; len(queue) > 0; queue = queue[1:] {
			from := queue[0]
			for _, input := range watchdogEpisodeInputs() {
				to := from
				action := watchdogNothing
				step := func() {
					if input.settle != nil {
						to.Settle(*input.settle)
					} else {
						action = to.Sample(input.available, input.ok, limits)
					}
				}
				refusal := loggedRefusal(step)
				ignored := (input.settle != nil) != (from.phase == watchdogActing)
				if ignored {
					if to != from || action != watchdogNothing {
						return fmt.Errorf("debounce=%d %s: %+v must ignore %q, got %+v action=%d", debounce, from.phase, from, input.name, to, action)
					}
					continue
				}
				// A refused edge resets to idle, which is itself a legal target from
				// every phase, so only the refusal tells the two apart.
				if refusal != "" {
					return fmt.Errorf("debounce=%d %+v on %q: %s", debounce, from, input.name, refusal)
				}
				if !slices.Contains(watchdogEdges[from.phase], to.phase) {
					return fmt.Errorf("debounce=%d: undeclared edge %s -> %s on %q", debounce, from.phase, to.phase, input.name)
				}
				taken[[2]watchdogPhase{from.phase, to.phase}] = true

				// What an action may follow, and what each state means.
				if wantsAction := action == watchdogTrip || action == watchdogActAgain; wantsAction != (to.phase == watchdogActing) {
					return fmt.Errorf("debounce=%d %+v on %q: action=%d but phase=%s", debounce, from, input.name, action, to.phase)
				}
				if action == watchdogTrip && from.lowPolls != debounce-1 {
					return fmt.Errorf("tripped after %d low samples, want %d", from.lowPolls+1, debounce)
				}
				if action == watchdogActAgain && (from.phase != watchdogCritical || from.cooldown != 0) {
					return fmt.Errorf("acted again from %+v", from)
				}
				if (action == watchdogRecovered) != (from.latched && input.name == "recovered") {
					return fmt.Errorf("%+v on %q: action=%d", from, input.name, action)
				}
				if from.latched && !to.latched && input.name != "recovered" {
					return fmt.Errorf("%+v on %q: an episode that acted ended without recovering", from, input.name)
				}
				if (to.phase == watchdogHold || to.phase == watchdogCritical) && !to.latched || to.phase == watchdogIdle && to != (watchdogEpisode{}) {
					return fmt.Errorf("inconsistent state %+v", to)
				}
				if !seen[to] {
					seen[to] = true
					queue = append(queue, to)
				}
			}
		}
	}
	for from, edges := range watchdogEdges {
		for _, to := range edges {
			if !taken[[2]watchdogPhase{from, to}] {
				return fmt.Errorf("declared edge %s -> %s is never taken", from, to)
			}
		}
	}
	return nil
}

// loggedRefusal returns the refused edge that step reported to the process log,
// ignoring anything another goroutine logs meanwhile.
func loggedRefusal(step func()) string {
	var buffer bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buffer)
	defer log.SetOutput(previous)
	step()
	log.SetOutput(previous) // also ends any concurrent write to buffer
	for line := range strings.Lines(buffer.String()) {
		if strings.Contains(line, "undeclared edge") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// An undeclared edge is refused and reported, and costs a full debounce rather
// than a kill.
func TestWatchdogEpisodeRefusesAnUndeclaredEdge(t *testing.T) {
	episode := watchdogEpisode{phase: watchdogIdle, latched: true}
	refusal := loggedRefusal(func() { episode.move(watchdogCritical) })
	if episode != (watchdogEpisode{}) || !strings.Contains(refusal, "undeclared edge idle -> critical") {
		t.Fatalf("episode=%+v log=%q", episode, refusal)
	}
}
