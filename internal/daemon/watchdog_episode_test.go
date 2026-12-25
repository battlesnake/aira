package daemon

import (
	"slices"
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

// verifies: AIRA-419 — every declared edge is taken and no other one can be. It
// walks EVERY state the machine can reach (its state is finite) against every
// input, so an edge missing from the table shows up as a reset, and an edge that
// nothing takes shows up as unused.
func TestWatchdogEpisodeEdges(t *testing.T) {
	taken := map[[2]watchdogPhase]bool{}
	for _, debounce := range []int{1, 3} {
		limits := watchdogThresholds{lowMemAvailable: 1000, recoverMemAvailable: 2000, minVictimRSS: 100, debounce: debounce}
		seen := map[watchdogEpisode]bool{{}: true}
		for queue := []watchdogEpisode{{}}; len(queue) > 0; queue = queue[1:] {
			from := queue[0]
			for _, input := range watchdogEpisodeInputs() {
				to := from
				action := watchdogNothing
				if input.settle != nil {
					to.Settle(*input.settle)
				} else {
					action = to.Sample(input.available, input.ok, limits)
				}
				ignored := (input.settle != nil) != (from.phase == watchdogActing)
				if ignored {
					if to != from || action != watchdogNothing {
						t.Fatalf("debounce=%d %s: %+v must ignore %q, got %+v action=%d", debounce, from.phase, from, input.name, to, action)
					}
					continue
				}
				if !slices.Contains(watchdogEdges[from.phase], to.phase) {
					t.Fatalf("debounce=%d: undeclared edge %s -> %s on %q", debounce, from.phase, to.phase, input.name)
				}
				taken[[2]watchdogPhase{from.phase, to.phase}] = true

				// What an action may follow, and what each state means.
				if wantsAction := action == watchdogTrip || action == watchdogActAgain; wantsAction != (to.phase == watchdogActing) {
					t.Fatalf("debounce=%d %+v on %q: action=%d but phase=%s", debounce, from, input.name, action, to.phase)
				}
				if action == watchdogTrip && from.lowPolls != debounce-1 {
					t.Fatalf("tripped after %d low samples, want %d", from.lowPolls+1, debounce)
				}
				if action == watchdogActAgain && (from.phase != watchdogCritical || from.cooldown != 0) {
					t.Fatalf("acted again from %+v", from)
				}
				if (action == watchdogRecovered) != (from.latched && input.name == "recovered") {
					t.Fatalf("%+v on %q: action=%d", from, input.name, action)
				}
				if (to.phase == watchdogHold || to.phase == watchdogCritical) && !to.latched || to.phase == watchdogIdle && to != (watchdogEpisode{}) {
					t.Fatalf("inconsistent state %+v", to)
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
				t.Errorf("declared edge %s -> %s is never taken", from, to)
			}
		}
	}
}

// An undeclared edge is refused, and costs a full debounce rather than a kill.
func TestWatchdogEpisodeRefusesAnUndeclaredEdge(t *testing.T) {
	episode := watchdogEpisode{phase: watchdogIdle, latched: true}
	episode.move(watchdogCritical)
	if episode != (watchdogEpisode{}) {
		t.Fatalf("episode=%+v", episode)
	}
}
