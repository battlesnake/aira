package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"aira/internal/runner"

	"golang.org/x/sys/unix"
)

const (
	paneA = "/user.slice/user-1000.slice/user@1000.service/app.slice/app-tmux.slice/tmux-spawn-a.scope"
	paneB = "/user.slice/user-1000.slice/user@1000.service/app.slice/app-tmux.slice/tmux-spawn-b.scope"
	jobC  = "/user.slice/user-1000.slice/user@1000.service/aira.slice/.aira-CONFINE-job-60-dntbulld92vr@owner"
)

// procTable builds a snapshot from rows; startTime is the PID. A path below
// aira.slice is capped, everything else is not.
func procTable(rows ...watchdogProc) map[int]watchdogProc {
	procs := make(map[int]watchdogProc, len(rows))
	for _, row := range rows {
		row.startTime = uint64(row.pid)
		row.cgroup.uncapped = !strings.Contains(row.cgroup.path, "/aira.slice/")
		procs[row.pid] = row
	}
	return procs
}

func proc(pid, ppid int, comm string, rss int64, cgroup string) watchdogProc {
	return watchdogProc{pid: pid, ppid: ppid, comm: comm, rss: rss, cgroup: watchdogCgroup{path: cgroup}}
}

// codexFanOut is the shape of the finding: a job started by a harness other than
// Claude, whose workers are each below the per-process floor (100 here), beside
// an idle Claude session, a multiplexer that hosts both, and a confined job.
func codexFanOut() map[int]watchdogProc {
	return procTable(
		proc(1, 0, "systemd", 5, "/init.scope"),
		proc(5, 1, "tmux: server", 90, "/non-systemd"),
		proc(10, 5, "claude", 95, paneA),
		proc(30, 5, "bash", 1, paneB),
		proc(31, 30, "codex", 95, paneB),
		proc(32, 31, "bash", 1, paneB),
		proc(33, 32, "python", 20, paneB),
		proc(34, 33, "python", 60, paneB),
		proc(35, 33, "python", 60, paneB),
		proc(36, 33, "python", 60, paneB),
		proc(60, 31, "aira", 2, paneB),
		proc(61, 60, "cargo", 5000, jobC),
	)
}

func choicePIDs(c watchdogChoice) []int {
	var pids []int
	for _, target := range c.targets {
		pids = append(pids, target.pid)
	}
	return pids
}

func selectDeps(procs map[int]watchdogProc) watchdogDeps {
	d, _, _ := baseWatchdogDeps([]pressureSample{{20, 1, true, ""}}, 10, procs)
	return d
}

// verifies: AIRA-419 — a session of another harness is the biggest uncapped tree:
// the choice by cgroup ends its runaway job, and spares the harness, its shell,
// the multiplexer, the confine supervisor and the confined job. The original
// choice sees nothing at all.
func TestChooseByCgroupFindsARunawayUnderAnyHarness(t *testing.T) {
	procs := codexFanOut()
	markConfineSupervisors(procs, func(int, string) bool { return false })
	d := selectDeps(procs)
	if got := chooseByAncestor(procs, d); !got.none() {
		t.Fatalf("the original choice unexpectedly sees a Codex session: %+v", got)
	}
	got := chooseByCgroup(procs, d)
	if got.victim.pid != 33 || !slices.Equal(choicePIDs(got), []int{33, 34, 35, 36}) || got.treeRSS() != 200 {
		t.Fatalf("victim=%d targets=%v tree=%d", got.victim.pid, choicePIDs(got), got.treeRSS())
	}
	// Any harness in the session table, and one that is in no table: the runaway
	// job is still what goes, because it holds most of the session's memory.
	for _, harness := range append(runner.SessionHarnesses(), runner.SessionHarness{Name: "some-new-agent"}) {
		procs := codexFanOut()
		h := procs[31]
		h.comm = harness.Name
		procs[31] = h
		if got := chooseByCgroup(procs, selectDeps(procs)); got.victim.pid != 33 {
			t.Errorf("below %q: victim=%d want 33", harness.Name, got.victim.pid)
		}
	}
}

// verifies: AIRA-419 — what decides the victim, and what is spared.
func TestChooseByCgroup(t *testing.T) {
	const svc = "/user.slice/user-1000.slice/user@1000.service/app.slice/tool.service"
	for _, tc := range []struct {
		name  string
		procs map[int]watchdogProc
		want  []int
	}{
		{"reparented job, no harness left above it", procTable(proc(1, 0, "systemd", 1, "/init.scope"), proc(40, 1, "python", 300, paneA)), []int{40}},
		{"heaviest tree wins over heaviest process", procTable(proc(40, 1, "a", 150, paneA), proc(50, 1, "b", 80, paneB), proc(51, 50, "b", 80, paneB)), []int{50, 51}},
		{"equal trees: lower pid", procTable(proc(41, 1, "a", 150, paneA), proc(40, 1, "b", 150, paneB)), []int{40}},
		{"below the floor", procTable(proc(40, 1, "a", 60, paneA), proc(41, 40, "a", 39, paneA)), nil},
		{"narrows to the command that holds the memory", procTable(proc(40, 1, "bash", 1, paneA), proc(41, 40, "make", 2, paneA), proc(42, 41, "cc", 300, paneA), proc(43, 41, "cc", 40, paneA)), []int{42}},
		{"a tree does not cross its cgroup", procTable(proc(40, 1, "server", 60, "/non-systemd"), proc(41, 40, "a", 90, paneA), proc(42, 40, "b", 90, paneB)), nil},
		{"harness itself and its hosts are spared however large", procTable(proc(5, 1, "tmux: server", 900, paneA), proc(6, 5, "bash", 900, paneA), proc(7, 6, "opencode", 900, paneA), proc(8, 7, "node", 101, paneA)), []int{8}},
		{"a job that launched an agent is not that agent's host", procTable(proc(7, 1, "claude", 90, paneA), proc(8, 7, "python", 500, paneA), proc(9, 8, "codex", 120, paneA), proc(11, 8, "python", 100, paneA)), []int{8, 11}},
		{"desktop services", procTable(proc(40, 1, "shell", 900, "/user.slice/user@1000.service/session.slice/x.service")), nil},
		{"system services", procTable(proc(40, 1, "db", 900, "/system.slice/db.service")), nil},
		{"daemon", procTable(proc(999, 1, "aira", 900, svc), proc(998, 1, "x", 900, "/user.slice/aira.service")), nil},
		{"confine slice, even without a cap", func() map[int]watchdogProc {
			procs := procTable(proc(40, 1, "cargo", 900, jobC))
			p := procs[40]
			p.cgroup.uncapped = true
			procs[40] = p
			return procs
		}(), nil},
		{"another user", func() map[int]watchdogProc {
			procs := procTable(proc(40, 1, "x", 900, svc), proc(41, 1, "y", 200, svc))
			p := procs[40]
			p.uid = 1234
			procs[40] = p
			return procs
		}(), []int{41}},
		{"cgroup not established", func() map[int]watchdogProc {
			procs := procTable(proc(40, 1, "x", 900, svc))
			p := procs[40]
			p.cgroup = watchdogCgroup{}
			procs[40] = p
			return procs
		}(), nil},
		{"ppid cycle in a torn snapshot", procTable(proc(40, 41, "x", 900, svc), proc(41, 40, "claude", 900, svc), proc(42, 43, "x", 900, svc), proc(43, 42, "x", 900, svc)), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := chooseByCgroup(tc.procs, selectDeps(tc.procs))
			if !slices.Equal(choicePIDs(got), tc.want) {
				t.Fatalf("targets=%v want %v", choicePIDs(got), tc.want)
			}
		})
	}
}

// verifies: AIRA-420 — narrowing measures against the winning tree, not the last
// subtree taken, and stops above the minimum victim size (100 here).
func TestChooseByCgroupNarrowingBounds(t *testing.T) {
	// Each tree is a chain: rss[0] is the root's own, the last is the leaf's own.
	chain := func(rss ...int64) map[int]watchdogProc {
		var procs []watchdogProc
		for i, own := range rss {
			parent := 1
			if i > 0 {
				parent = 39 + i
			}
			procs = append(procs, proc(40+i, parent, "p", own, paneA))
		}
		return procTable(procs...)
	}
	for _, tc := range []struct {
		name  string
		procs map[int]watchdogProc
		want  []int
	}{
		// 5 GiB tree, 3 GiB subtree, 1.6 GiB leaf, 2 GiB floor, scaled by 50.
		{"leaf holds over half of the subtree but not of the tree", chain(100, 70, 80), []int{41, 42}},
		{"the same shape well above the floor", chain(1000, 700, 800), []int{41, 42}},
		{"exactly half of the tree", chain(200, 200), []int{40, 41}},
		{"just over half of the tree", chain(199, 200), []int{41}},
		{"over half through two levels", chain(100, 100, 300), []int{42}},
		{"over half of the tree but below the floor", chain(20, 99), []int{40, 41}},
		{"over half of the tree and exactly at the floor", chain(20, 100), []int{41}},
		{"stops at the last level above the floor", chain(10, 10, 95), []int{41, 42}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := chooseByCgroup(tc.procs, selectDeps(tc.procs))
			if !slices.Equal(choicePIDs(got), tc.want) {
				t.Fatalf("targets=%v want %v", choicePIDs(got), tc.want)
			}
		})
	}
}

// verifies: AIRA-419 — in every mode and with either choice, a confine
// supervisor inside the victim's tree gets no signal, nor does its capped job.
// Before, the supervisor got SIGTERM and SIGKILL, which took the job with it.
func TestConfineSupervisorsAreNeverSignalled(t *testing.T) {
	for _, selectMode := range []watchdogSelectMode{watchdogSelectObserve, watchdogSelectEnforce} {
		for _, queued := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s queued=%v", selectMode, queued), func(t *testing.T) {
				procs := procTable(
					proc(10, 1, "claude", 50, paneA),
					proc(20, 10, "python", 500, paneA),
					proc(60, 20, "aira", 400, paneA),
					proc(61, 60, "cargo", 900, jobC),
				)
				if queued {
					delete(procs, 61) // no scope yet: only the command line tells
				}
				markConfineSupervisors(procs, func(pid int, _ string) bool { return queued && pid == 60 })
				d, _, _ := baseWatchdogDeps([]pressureSample{{20, 1, true, ""}}, 10, procs)
				d.selectMode = selectMode
				var signalled []int
				d.pidfdSignal = func(fd int, _ unix.Signal) error {
					signalled = append(signalled, fd-1000)
					return nil
				}
				if result, events := relieve(watchdogEnforce, d); result != watchdogActed {
					t.Fatalf("result=%d events=%+v", result, events)
				}
				if !slices.Equal(signalled, []int{20, 20}) {
					t.Fatalf("signalled=%v want TERM+KILL for 20 only", signalled)
				}
				// Nor can a supervisor be the victim itself.
				delete(procs, 20)
				if got := chooseWatchdogVictim(selectMode, procs, d); !got.none() {
					t.Fatalf("supervisor chosen: %v", choicePIDs(got))
				}
			})
		}
	}
}

func TestIsConfineSupervisorCmdline(t *testing.T) {
	for cmdline, want := range map[string]bool{
		"aira confine --name x -- make ci":                                     true,
		"/home/u/.local/bin/aira --scope-dir /x confine -- make":               true,
		"/proc/self/exe " + runner.ConfineSupervisorVerb + " --control c -- x": true,
		"aira CONFINE -- x":        true, // the CLI lowercases its verb (AIRA-420)
		"aira run -- CONFINE":      false,
		"aira mcp":                 false,
		"aira run -- echo confine": false,
		"aira":                     false,
		"":                         false,
	} {
		if got := isConfineSupervisorCmdline([]byte(strings.ReplaceAll(cmdline, " ", "\x00") + "\x00")); got != want {
			t.Errorf("%q: got %v want %v", cmdline, got, want)
		}
	}
}

// Only a process whose name could be an aira binary has its command line opened,
// and one that cannot be read is spared.
func TestProcIsConfineSupervisorOnRealProcesses(t *testing.T) {
	if procIsConfineSupervisor(os.Getpid()) {
		t.Fatal("the test binary is not a supervisor")
	}
	if !procIsConfineSupervisor(1 << 30) {
		t.Fatal("an unreadable process must be spared")
	}
	cmd := exec.Command("sleep", "30")
	cmd.Path, _ = exec.LookPath("sleep")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if commIsConfineSupervisor(cmd.Process.Pid, "aira") {
		t.Fatal("a sleep command line is not a supervisor's")
	}
}

// verifies: AIRA-419 — observe acts on the original choice and logs the other one
// beside it; enforce acts on the choice by cgroup and never uses the original.
func TestSelectModes(t *testing.T) {
	both := func() map[int]watchdogProc {
		procs := codexFanOut()
		procs[11] = watchdogProc{pid: 11, ppid: 10, comm: "node", rss: 150, startTime: 11, cgroup: watchdogCgroup{path: paneA, uncapped: true}}
		return procs
	}
	for _, tc := range []struct {
		name       string
		mode       watchdogSelectMode
		procs      map[int]watchdogProc
		wantActed  int // victim of would_signal; 0 is a defer
		wantChoice int // victim in the choice row; -1 is no row
		wantOut    string
	}{
		{"observe, both find one", watchdogSelectObserve, both(), 11, 33, "differ"},
		{"observe, original blind", watchdogSelectObserve, codexFanOut(), 0, 33, "only by-cgroup finds a victim"},
		{"observe, agree", watchdogSelectObserve, func() map[int]watchdogProc { p := eligibleTree(); delete(p, 21); return p }(), 20, 20, "agree"},
		{"observe, nothing", watchdogSelectObserve, nil, 0, 0, "agree: no victim"},
		{"enforce", watchdogSelectEnforce, both(), 33, -1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, events, _ := baseWatchdogDeps([]pressureSample{{20, 1, true, ""}}, 10, tc.procs)
			d.selectMode = tc.mode
			var logs []string
			d.logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
			episode := watchdogEpisode{}
			for range d.debounce {
				evaluateWatchdog(context.Background(), watchdogObserve, &episode, d)
			}
			acted, choice, outcome := 0, -1, ""
			for _, event := range *events {
				switch event.Decision {
				case "would_signal":
					acted = event.PID
				case "choice":
					choice, outcome = event.PID, event.Outcome
				}
			}
			if acted != tc.wantActed || choice != tc.wantChoice || outcome != tc.wantOut {
				t.Fatalf("acted=%d choice=%d %q; want %d %d %q\n%s", acted, choice, outcome, tc.wantActed, tc.wantChoice, tc.wantOut, strings.Join(logs, "\n"))
			}
		})
	}
}

func TestWatchdogSelectModeFromEnv(t *testing.T) {
	for value, want := range map[string]watchdogSelectMode{"": watchdogSelectObserve, "observe": watchdogSelectObserve, " enforce ": watchdogSelectEnforce} {
		t.Setenv("AIRA_DAEMON_WATCHDOG_SELECT_MODE", value)
		if got, err := watchdogSelectModeFromEnv(); err != nil || got != want {
			t.Errorf("%q: got %q err=%v", value, got, err)
		}
	}
	t.Setenv("AIRA_DAEMON_WATCHDOG_SELECT_MODE", "on")
	if _, err := watchdogSelectModeFromEnv(); err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") {
		t.Errorf("err=%v", err)
	}
}

// verifies: AIRA-419 — the thresholds are shares of MemTotal and equal the former
// constants (8, 16, 2 GiB) on the machine they were chosen for.
func TestWatchdogThresholdsFollowMemTotal(t *testing.T) {
	const gibibyte = int64(1 << 30)
	near := func(got int64, wantGiB float64) bool {
		diff := float64(got)/float64(gibibyte) - wantGiB
		return diff < 0.001 && diff > -0.001
	}
	for _, tc := range []struct {
		name                 string
		memTotal             int64
		low, recover, victim float64
	}{
		{"this machine, 82362168 kB", 82362168 << 10, 8, 16, 2},
		{"80 GiB", 80 * gibibyte, 8, 16, 2},
		{"72 GiB", 72 * gibibyte, 7.344, 14.688, 1.836},
		{"16 GiB", 16 * gibibyte, 1.632, 3.264, 0.408},
		{"256 GiB", 256 * gibibyte, 8, 16, 2},
	} {
		got := watchdogThresholdsFor(tc.memTotal)
		if !near(got.lowMemAvailable, tc.low) || !near(got.recoverMemAvailable, tc.recover) || !near(got.minVictimRSS, tc.victim) || got.debounce != 3 {
			t.Errorf("%s: %+v want %v/%v/%v GiB", tc.name, got, tc.low, tc.recover, tc.victim)
		}
	}
	if exact := watchdogThresholdsFor(82362168 << 10); exact.lowMemAvailable != 8*gibibyte || exact.recoverMemAvailable != 16*gibibyte || exact.minVictimRSS != 2*gibibyte {
		t.Errorf("present machine: %+v, want exactly the former constants", exact)
	}
	// MemTotal unknown: the watchdog refuses to run instead of inventing figures.
	d := selectDeps(nil)
	d.watchdogThresholds = watchdogThresholdsFor(0)
	if validWatchdogDeps(d) {
		t.Error("an unestablished MemTotal was accepted")
	}
}

func TestRealWatchdogDepsAreValid(t *testing.T) {
	d := realWatchdogDeps(&Server{}, watchdogSelectObserve)
	memTotal, ok := readMemTotal()
	if !ok {
		t.Fatal("MemTotal unreadable")
	}
	if !validWatchdogDeps(d) || d.watchdogThresholds != watchdogThresholdsFor(memTotal) || d.logf == nil || d.uid != os.Geteuid() {
		t.Fatalf("invalid production watchdog deps: %+v", d)
	}
	if watchdogReArmCooldown != 1 {
		t.Fatalf("re-arm cooldown=%d want one settle poll", watchdogReArmCooldown)
	}
}
