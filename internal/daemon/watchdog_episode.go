package daemon

import (
	"log"
	"slices"
)

// watchdogPhase is where one host memory-pressure episode stands. The zero value
// is idle, so a new daemon always starts with no episode and a full debounce.
type watchdogPhase uint8

const (
	// watchdogIdle: no episode. Memory is fine, or low has not been seen yet.
	watchdogIdle watchdogPhase = iota
	// watchdogArming: consecutive low samples are being counted.
	watchdogArming
	// watchdogActing: Sample asked for an action and Settle has not reported it.
	watchdogActing
	// watchdogCritical: acted, and memory has been low on every sample since.
	watchdogCritical
	// watchdogHold: acted earlier; memory is no longer critical but has not
	// reached the recovery threshold either.
	watchdogHold
)

func (p watchdogPhase) String() string {
	return [...]string{"idle", "arming", "acting", "critical", "hold"}[p]
}

// watchdogEdges declares every edge an episode may take. watchdogEpisode.move
// refuses any other, and TestWatchdogEpisodeEdges proves that the machine takes
// each of these and no more.
var watchdogEdges = map[watchdogPhase][]watchdogPhase{
	watchdogIdle:     {watchdogIdle, watchdogArming, watchdogActing},
	watchdogArming:   {watchdogArming, watchdogActing, watchdogIdle, watchdogHold},
	watchdogActing:   {watchdogCritical, watchdogIdle, watchdogHold},
	watchdogCritical: {watchdogCritical, watchdogActing, watchdogHold, watchdogIdle},
	watchdogHold:     {watchdogHold, watchdogArming, watchdogActing, watchdogIdle},
}

// watchdogAction is what one sample asks the caller to do.
type watchdogAction uint8

const (
	watchdogNothing   watchdogAction = iota
	watchdogTrip                     // first action of a continuous low run
	watchdogActAgain                 // memory stayed low after the previous action settled
	watchdogRecovered                // an episode that acted is over
)

// watchdogActResult is what came of an action, reported to Settle.
type watchdogActResult uint8

const (
	watchdogActed       watchdogActResult = iota // a victim was signalled, or would have been
	watchdogNoVictim                             // nothing was signalled: debounce again
	watchdogUnevaluated                          // the process table could not be read
)

// watchdogEpisode decides WHEN the memory watchdog may act: a debounce before the
// first action, one settle pause between actions while memory stays low, and one
// "recovered" per episode that acted. It never chooses or signals a victim.
//
// Sample and Settle are its only writers. It lives on the watchdog goroutine;
// nothing is persisted, so a victim that had only SIGTERM when the daemon stopped
// is not pursued by the next one.
//
// covers: AIRA-419
type watchdogEpisode struct {
	phase    watchdogPhase
	lowPolls int  // Arming: consecutive low samples so far
	cooldown int  // Critical: samples to let pass before the next action
	actAgain bool // Acting: entered from Critical, not from a debounce
	latched  bool // acted and not yet fully recovered; gates the recovered report
}

// Sample advances the episode by one MemAvailable reading. Every reading that is
// not positively low ends the low run: a killer needs consecutive evidence.
func (e *watchdogEpisode) Sample(available int64, ok bool, t watchdogThresholds) watchdogAction {
	switch {
	case e.phase == watchdogActing:
		// The caller settles every action before it samples again.
		return watchdogNothing
	case !ok:
		e.rest()
	case available >= t.recoverMemAvailable:
		recovered := e.latched
		e.latched = false
		e.rest()
		if recovered {
			return watchdogRecovered
		}
	case available >= t.lowMemAvailable:
		e.rest()
	case e.phase == watchdogCritical && e.cooldown > 0:
		e.cooldown--
		e.move(watchdogCritical)
	case e.phase == watchdogCritical:
		e.move(watchdogActing)
		e.actAgain = true
		return watchdogActAgain
	case e.lowPolls+1 < t.debounce:
		e.lowPolls++
		e.move(watchdogArming)
	default:
		e.move(watchdogActing)
		return watchdogTrip
	}
	return watchdogNothing
}

// Settle records what came of the action the last Sample asked for.
func (e *watchdogEpisode) Settle(result watchdogActResult) {
	switch {
	case e.phase != watchdogActing:
	case result == watchdogActed:
		e.latched = true
		e.move(watchdogCritical)
		e.cooldown = watchdogReArmCooldown
	case result == watchdogUnevaluated && e.actAgain:
		// Still critical, and nothing was signalled: try again on the next sample.
		e.move(watchdogCritical)
	default:
		e.rest()
	}
}

// rest leaves the low run: hold while an earlier action has not recovered.
func (e *watchdogEpisode) rest() {
	if e.latched {
		e.move(watchdogHold)
		return
	}
	e.move(watchdogIdle)
}

// move is the only assignment of phase. It clears the counters that belong to
// the phases it leaves. An undeclared edge is a bug: the episode is dropped, so
// the next action needs a full debounce again.
func (e *watchdogEpisode) move(to watchdogPhase) {
	if !slices.Contains(watchdogEdges[e.phase], to) {
		log.Printf("aira daemon: watchdog episode: undeclared edge %s -> %s; episode reset", e.phase, to)
		*e = watchdogEpisode{}
		return
	}
	e.phase = to
	if to != watchdogArming {
		e.lowPolls = 0
	}
	if to != watchdogCritical {
		e.cooldown = 0
	}
	e.actAgain = false
}
