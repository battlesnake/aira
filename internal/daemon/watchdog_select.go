package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"aira/internal/runner"
)

// watchdogChoice is one victim tree: the process it is named after, and every
// process that would be signalled (victim first). The zero value is "no victim".
type watchdogChoice struct {
	victim  watchdogProc
	targets []watchdogProc
}

func (c watchdogChoice) none() bool { return len(c.targets) == 0 }

func (c watchdogChoice) treeRSS() int64 {
	var total int64
	for _, target := range c.targets {
		total += target.rss
	}
	return total
}

// chooseWatchdogVictim is the choice that acts in the given select mode.
func chooseWatchdogVictim(mode watchdogSelectMode, procs map[int]watchdogProc, deps watchdogDeps) watchdogChoice {
	if mode == watchdogSelectEnforce {
		return chooseByCgroup(procs, deps)
	}
	return chooseByAncestor(procs, deps)
}

// chooseByCgroup picks the heaviest uncapped process tree on the machine that may
// be ended, whoever started it. No harness has to be known for its runaway to be
// found: the harness session table only names processes to spare.
//
//   - A candidate is uncapped, owned by the daemon's user, and outside the
//     protected set (see watchdogProtected) and session.slice (desktop services).
//   - An agent harness process is not a candidate, and neither is what hosts it
//     (its terminal, shell and multiplexer): ending those ends the session, not
//     the runaway. A harness's children each start a tree of their own.
//   - A tree stays inside one cgroup and is ranked by the sum of its RSS, so a
//     fan-out of small workers counts as one runaway.
//   - The victim is then the innermost process whose subtree still holds more than
//     half of that whole tree and is not below the minimum victim size, so an outer
//     shell does not go down with one heavy command.
//
// covers: AIRA-419, AIRA-420
func chooseByCgroup(procs map[int]watchdogProc, deps watchdogDeps) watchdogChoice {
	hosts := watchdogSessionHosts(procs)
	candidate := func(pid int) bool {
		proc, ok := procs[pid]
		return ok && proc.cgroup.uncapped && proc.uid == deps.uid && !hosts[pid] &&
			!isHarnessProcess(proc) && !proc.confineSupervisor &&
			!watchdogProtected(pid, proc.cgroup.path, deps.daemonPID, deps.daemonCgroup) &&
			!inCgroupUnit(proc.cgroup.path, "session.slice")
	}
	children := make(map[int][]int)
	var roots []int
	for pid, proc := range procs {
		switch {
		case !candidate(pid):
		case candidate(proc.ppid) && procs[proc.ppid].cgroup.path == proc.cgroup.path:
			children[proc.ppid] = append(children[proc.ppid], pid)
		default:
			roots = append(roots, pid)
		}
	}
	tree := make(map[int]int64)
	var sum func(pid int) int64
	sum = func(pid int) int64 {
		sort.Ints(children[pid])
		tree[pid] = procs[pid].rss
		for _, child := range children[pid] {
			tree[pid] += sum(child)
		}
		return tree[pid]
	}
	sort.Ints(roots)
	heaviest := 0
	for _, pid := range roots {
		if sum(pid) >= deps.minVictimRSS && (heaviest == 0 || tree[pid] > tree[heaviest]) {
			heaviest = pid
		}
	}
	if heaviest == 0 {
		return watchdogChoice{}
	}
	winning := tree[heaviest]
	for narrowed := true; narrowed; {
		narrowed = false
		for _, child := range children[heaviest] {
			if tree[child] > winning/2 && tree[child] >= deps.minVictimRSS {
				heaviest, narrowed = child, true
				break
			}
		}
	}
	choice := watchdogChoice{victim: procs[heaviest]}
	for queue := []int{heaviest}; len(queue) > 0; queue = queue[1:] {
		choice.targets = append(choice.targets, procs[queue[0]])
		queue = append(queue, children[queue[0]]...)
	}
	return choice
}

// isHarnessProcess matches the process name (comm) against the one harness
// session table, whose Name column is each harness's executable name.
func isHarnessProcess(proc watchdogProc) bool {
	return slices.ContainsFunc(runner.SessionHarnesses(), func(h runner.SessionHarness) bool { return h.Name == proc.comm })
}

// watchdogSessionHosts is every ancestor of an outermost uncapped harness
// process. A harness that itself runs below another one (a job that launched an
// agent) has no hosts: its ancestors up to the outer harness are ordinary work.
func watchdogSessionHosts(procs map[int]watchdogProc) map[int]bool {
	hosts := make(map[int]bool)
	for _, proc := range procs {
		if !isHarnessProcess(proc) || !proc.cgroup.uncapped {
			continue
		}
		seen := map[int]bool{proc.pid: true}
		var ancestors []int
		for ancestor, ok := procs[proc.ppid]; ok && !seen[ancestor.pid]; ancestor, ok = procs[ancestor.ppid] {
			if isHarnessProcess(ancestor) {
				ancestors = nil
				break
			}
			seen[ancestor.pid] = true
			ancestors = append(ancestors, ancestor.pid)
		}
		for _, pid := range ancestors {
			hosts[pid] = true
		}
	}
	return hosts
}

// watchdogProtected is the set no choice may touch in any mode: init, the daemon
// and its cgroup, system services, and everything in the confine slice, whose own
// limits already bound it. Confine supervisors sit outside the slice and are
// recognised separately (markConfineSupervisors).
func watchdogProtected(pid int, cgroup string, daemonPID int, daemonCgroup string) bool {
	return pid == 1 || pid == daemonPID ||
		(daemonCgroup != "" && filepath.Clean(cgroup) == filepath.Clean(daemonCgroup)) ||
		inCgroupUnit(cgroup, "system.slice") || inCgroupUnit(cgroup, "init.scope") ||
		inCgroupUnit(cgroup, runner.DefaultConfineSlice)
}

func inCgroupUnit(cgroup, unit string) bool {
	return slices.Contains(strings.Split(filepath.Clean(cgroup), "/"), unit)
}

// markConfineSupervisors flags the `aira confine` supervisors in a snapshot. A
// supervisor lives in its launcher's uncapped cgroup, so nothing else tells it
// from a runaway, and SIGTERM to it kills the capped job it supervises. A running
// job's scope is named after its supervisor's PID; one that is still queued has no
// scope and is recognised by its command line (isSupervisor).
func markConfineSupervisors(procs map[int]watchdogProc, isSupervisor func(pid int, comm string) bool) {
	mark := func(pid int) {
		if proc, ok := procs[pid]; ok {
			proc.confineSupervisor = true
			procs[pid] = proc
		}
	}
	for pid, proc := range procs {
		for _, unit := range strings.Split(proc.cgroup.path, "/") {
			if scopeID, ok := strings.CutPrefix(unit, ".aira-"); ok {
				if _, supervisor, _, _, ok := runner.ParseConfineScopeID(scopeID); ok {
					mark(supervisor)
				}
			}
		}
		if proc.cgroup.uncapped && isSupervisor(pid, proc.comm) {
			mark(pid)
		}
	}
}

// procIsConfineSupervisor reads whether pid is, right now, a confine supervisor.
func procIsConfineSupervisor(pid int) bool {
	comm, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm"))
	return err != nil || commIsConfineSupervisor(pid, strings.TrimSpace(string(comm)))
}

// commIsConfineSupervisor opens a command line only when comm could be an aira
// binary ("exe" is one started through /proc/self/exe, as a detached supervisor
// is): /proc/<pid>/cmdline waits on the process's memory-map lock, which a
// thrashing process can hold for long. An unreadable command line counts as a
// supervisor, because the answer spares the process.
func commIsConfineSupervisor(pid int, comm string) bool {
	if comm != "exe" && !strings.HasPrefix(comm, "aira") {
		return false
	}
	cmdline, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	return err != nil || isConfineSupervisorCmdline(cmdline)
}

// isConfineSupervisorCmdline looks for the confine verb before the job's own
// argv, lowercased as the CLI lowercases it (cmd/aira/main.go). Management forms
// (`confine --list`) match too; they hold no memory.
func isConfineSupervisorCmdline(cmdline []byte) bool {
	args := strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")
	for _, arg := range args[1:] {
		switch strings.ToLower(arg) {
		case "--":
			return false
		case "confine", runner.ConfineSupervisorVerb:
			return true
		}
	}
	return false
}
