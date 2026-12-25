package daemon

import "sort"

// This file is the ORIGINAL victim choice: the single heaviest process below one
// named `claude`. It still acts while AIRA_DAEMON_WATCHDOG_SELECT_MODE is not
// enforce, and enforce never calls it. Once enforce is the only mode, delete this
// file, its test file, chooseWatchdogVictim and the select mode together.

// chooseByAncestor names the heaviest eligible process and takes every
// descendant that may be signalled with it.
func chooseByAncestor(procs map[int]watchdogProc, deps watchdogDeps) watchdogChoice {
	victim, _ := selectOffender(procs, deps.minVictimRSS, deps.daemonPID, deps.daemonCgroup)
	if victim == nil {
		return watchdogChoice{}
	}
	choice := watchdogChoice{victim: *victim}
	for _, proc := range offenderSubtree(procs, victim.pid) {
		if proc.cgroup.uncapped && !proc.confineSupervisor && !watchdogProtected(proc.pid, proc.cgroup.path, deps.daemonPID, deps.daemonCgroup) {
			choice.targets = append(choice.targets, proc)
		}
	}
	return choice
}

// watchdogPredicates is the four-predicate guard of selectOffender.
type watchdogPredicates struct {
	Uncapped          bool `json:"uncapped"`
	AgentAttributable bool `json:"agent_attributable"`
	Heavy             bool `json:"heavy"`
	NotProtected      bool `json:"not_protected"`
}

func claudeDescendants(procs map[int]watchdogProc) map[int]bool {
	children := make(map[int][]int)
	queue := make([]int, 0)
	for pid, proc := range procs {
		children[proc.ppid] = append(children[proc.ppid], pid)
		if proc.comm == "claude" {
			queue = append(queue, pid)
		}
	}
	for ppid := range children {
		sort.Ints(children[ppid])
	}
	seen := make(map[int]bool)
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		for _, child := range children[pid] {
			if seen[child] {
				continue
			}
			seen[child] = true
			queue = append(queue, child)
		}
	}
	for pid, proc := range procs {
		if proc.comm == "claude" {
			delete(seen, pid)
		}
	}
	return seen
}

// selectOffender applies the four-predicate false-positive guard. Uncapped is
// decided solely by classifyWatchdogCgroup's ancestry walk: an AIRA-created
// scope used to be force-exempted here on the assumption that every such scope
// is self-capped, which is not true (AIRA-16) — a genuinely uncapped one is the
// offender, not an exception.
func selectOffender(procs map[int]watchdogProc, minRSS int64, daemonPID int, daemonCgroup string) (*watchdogProc, map[int]watchdogPredicates) {
	descendants := claudeDescendants(procs)
	verdicts := make(map[int]watchdogPredicates, len(procs))
	var selected *watchdogProc
	for pid, proc := range procs {
		verdict := watchdogPredicates{
			Uncapped:          proc.cgroup.uncapped,
			AgentAttributable: descendants[pid],
			Heavy:             proc.rss >= minRSS,
			NotProtected:      !proc.confineSupervisor && !watchdogProtected(pid, proc.cgroup.path, daemonPID, daemonCgroup),
		}
		verdicts[pid] = verdict
		if !verdict.Uncapped || !verdict.AgentAttributable || !verdict.Heavy || !verdict.NotProtected {
			continue
		}
		if selected == nil || proc.rss > selected.rss || (proc.rss == selected.rss && pid < selected.pid) {
			copy := proc
			selected = &copy
		}
	}
	return selected, verdicts
}

func offenderSubtree(procs map[int]watchdogProc, root int) []watchdogProc {
	children := make(map[int][]int)
	for pid, proc := range procs {
		children[proc.ppid] = append(children[proc.ppid], pid)
	}
	for ppid := range children {
		sort.Ints(children[ppid])
	}
	queue := []int{root}
	result := make([]watchdogProc, 0)
	seen := make(map[int]bool)
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		if proc, ok := procs[pid]; ok {
			result = append(result, proc)
			queue = append(queue, children[pid]...)
		}
	}
	return result
}
