package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// The closed set of ways a watchdog target can end.
const (
	watchdogExited     = "exited"     // gone without a delivered SIGKILL
	watchdogKilled     = "killed"     // gone after a delivered SIGKILL
	watchdogSurvived   = "survived"   // established to be still alive when signalTree returned
	watchdogSkipped    = "skipped"    // alive and never signalled: it stopped being a legitimate target
	watchdogUnresolved = "unresolved" // could not be established; reason says why
)

// watchdogTargetResult is what happened to one process of a signalled tree.
type watchdogTargetResult struct {
	PID     int    `json:"pid"`
	Comm    string `json:"comm"`
	RSS     int64  `json:"rss_bytes"`
	Signals string `json:"signals,omitempty"` // delivered: "TERM", "KILL" or "TERM,KILL"
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
}

// signalTree is the watchdog's one termination procedure: SIGTERM to every
// target, one grace, SIGKILL to those still alive while memory is still low, one
// settle, then a result per target (in the order given).
//
// Each target is held by pidfd from before the first signal to the last check, so
// neither a signal nor a verdict can reach a process that reused the PID.
// afterTerm runs once the SIGTERM round is out, with the number of targets it was
// delivered to, and not at all when that is none. It must not write audit rows:
// SIGKILL is still to come.
//
// covers: AIRA-419
func signalTree(ctx context.Context, deps watchdogDeps, targets []watchdogProc, afterTerm func(delivered int)) []watchdogTargetResult {
	results := make([]watchdogTargetResult, len(targets))
	fds := make([]int, len(targets))
	pending := make([]int, 0, len(targets)) // indexes with no outcome yet
	for i, target := range targets {
		results[i] = watchdogTargetResult{PID: target.pid, Comm: target.comm, RSS: target.rss}
		fd, err := deps.pidfdOpen(target.pid)
		switch {
		case err == nil:
			fds[i] = fd
			defer func() { _ = deps.closeFD(fd) }()
			pending = append(pending, i)
		case errors.Is(err, unix.ESRCH):
			results[i].Outcome = watchdogExited
		default:
			results[i].Outcome, results[i].Reason = watchdogUnresolved, "pidfd_open: "+err.Error()
		}
	}
	// round signals every pending target that is still the process that was chosen
	// and still a legitimate victim, and drops those that reached an outcome.
	round := func(signal unix.Signal, name string) {
		alive := pending[:0]
		for _, i := range pending {
			result := &results[i]
			exited, valid, reason := revalidateWatchdogTarget(targets[i], fds[i], deps)
			switch {
			case exited:
				result.Outcome = watchdogExited
				continue
			case !valid && result.Signals == "":
				result.Outcome, result.Reason = watchdogSkipped, reason
				continue
			case !valid:
				result.Reason = "no SIG" + name + ": " + reason
			default:
				err := deps.pidfdSignal(fds[i], signal)
				if errors.Is(err, unix.ESRCH) {
					result.Outcome = watchdogExited
					continue
				}
				if err != nil {
					result.Reason = "SIG" + name + ": " + err.Error()
				} else {
					result.Reason = ""
					result.Signals = strings.TrimPrefix(result.Signals+","+name, ",")
				}
			}
			alive = append(alive, i)
		}
		pending = alive
	}

	round(unix.SIGTERM, "TERM")
	if delivered := countWatchdogSignal(results, "TERM"); delivered > 0 {
		afterTerm(delivered)
	}
	if len(pending) > 0 {
		switch {
		case !deps.sleep(ctx, deps.grace):
			noteWatchdogTargets(results, pending, "daemon stopping; not escalated")
		case !pressureStillTripped(deps):
			noteWatchdogTargets(results, pending, "not escalated: memory is above the trip threshold, or unreadable")
		default:
			round(unix.SIGKILL, "KILL")
			if len(pending) > 0 {
				_ = deps.sleep(ctx, deps.postKillSettle)
				noteWatchdogTargets(results, pending, fmt.Sprintf("still present up to %s after SIGKILL", deps.postKillSettle))
			}
		}
	}
	for _, i := range pending {
		result := &results[i]
		exited, err := deps.pidfdExited(fds[i])
		switch {
		case err != nil:
			result.Outcome, result.Reason = watchdogUnresolved, "pidfd poll: "+err.Error()
		case !exited:
			result.Outcome = watchdogSurvived
		default:
			result.Outcome, result.Reason = watchdogExited, ""
			if strings.HasSuffix(result.Signals, "KILL") {
				result.Outcome = watchdogKilled
			}
		}
	}
	return results
}

// countWatchdogSignal is the number of targets that signal was delivered to.
func countWatchdogSignal(results []watchdogTargetResult, signal string) int {
	count := 0
	for _, result := range results {
		if slices.Contains(strings.Split(result.Signals, ","), signal) {
			count++
		}
	}
	return count
}

// noteWatchdogTargets records why a target that turns out to be alive was left
// so. A reason that is already there (a failed or withheld signal) says more.
func noteWatchdogTargets(results []watchdogTargetResult, pending []int, reason string) {
	for _, i := range pending {
		if results[i].Reason == "" {
			results[i].Reason = reason
		}
	}
}

// watchdogTreeActed reports whether signalTree achieved anything: a signal was
// delivered, or every target was already gone. Otherwise the episode must
// debounce and choose again rather than count this as an action.
func watchdogTreeActed(results []watchdogTargetResult) bool {
	gone := true
	for _, result := range results {
		if result.Signals != "" {
			return true
		}
		gone = gone && result.Outcome == watchdogExited
	}
	return gone
}

func pressureStillTripped(deps watchdogDeps) bool {
	available, ok, _ := deps.readMemAvailable()
	return ok && available < deps.lowMemAvailable
}

// revalidateWatchdogTarget re-reads, immediately before each signal, everything
// that made proc a legitimate target. The pidfd pins whichever process held the
// PID when it was opened; the start time proves that it is the chosen one. The
// remaining gap between these reads and the signal is unavoidable.
func revalidateWatchdogTarget(proc watchdogProc, fd int, deps watchdogDeps) (exited, valid bool, reason string) {
	if gone, err := deps.pidfdExited(fd); err == nil && gone {
		return true, false, ""
	}
	start, ok, reason := deps.startTime(proc.pid)
	if !ok {
		return reason == "exited", false, "start-time:" + reason
	}
	if start != proc.startTime {
		return true, false, "pid-reused"
	}
	cgroup, ok, reason := deps.cgroupOf(proc.pid)
	if !ok {
		return reason == "exited", false, "cgroup:" + reason
	}
	if !cgroup.uncapped {
		return false, false, "cgroup-now-capped"
	}
	if watchdogProtected(proc.pid, cgroup.path, deps.daemonPID, deps.daemonCgroup) {
		return false, false, "target-now-protected"
	}
	if deps.confineSupervisor(proc.pid) {
		return false, false, "confine-supervisor"
	}
	return false, true, ""
}

// pidfdExited reports whether the process behind a pidfd has terminated. A pidfd
// becomes readable at that moment, a not yet reaped (zombie) process included:
// its memory is already released.
func pidfdExited(fd int) (bool, error) {
	for {
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, err := unix.Poll(poll, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return false, err
		}
		if n > 0 && poll[0].Revents&unix.POLLIN == 0 {
			return false, fmt.Errorf("unexpected poll events %#x", poll[0].Revents)
		}
		return n > 0, nil
	}
}
