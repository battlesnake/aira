package daemon

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"aira/internal/testdeadline"

	"golang.org/x/sys/unix"
)

// signalWorld is a fake process table with pidfds: fd = pid + 1000.
type signalWorld struct {
	procs   map[int]watchdogProc
	deps    watchdogDeps
	order   []string
	signals []string
}

func newSignalWorld() *signalWorld {
	w := &signalWorld{procs: eligibleTree()}
	delete(w.procs, 21)
	w.deps, _, _ = baseWatchdogDeps([]pressureSample{{20, 104, true, ""}}, 10, w.procs)
	w.deps.pidfdSignal = func(fd int, signal unix.Signal) error {
		w.record(fd, signal)
		return nil
	}
	return w
}

func (w *signalWorld) record(fd int, signal unix.Signal) {
	w.signals = append(w.signals, strings.TrimPrefix(unix.SignalName(signal), "SIG"))
}

func (w *signalWorld) run() watchdogTargetResult {
	return signalTree(context.Background(), w.deps, []watchdogProc{eligibleTree()[20]}, func() {})[0]
}

// verifies: AIRA-419 — the closed outcome set, one row per way a target can end.
// Before, a survivor, a zombie and an unreadable /proc entry were all
// "unresolved".
func TestSignalTreeOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*signalWorld)
		want    watchdogTargetResult
		sent    string
	}{
		{"survives SIGTERM and SIGKILL", func(*signalWorld) {}, watchdogTargetResult{Signals: "TERM,KILL", Outcome: "survived", Reason: "still present up to 1ms after SIGKILL"}, "TERM KILL"},
		{"exits on SIGTERM", func(w *signalWorld) {
			w.deps.sleep = func(context.Context, time.Duration) bool { delete(w.procs, 20); return true }
		}, watchdogTargetResult{Signals: "TERM", Outcome: "exited"}, "TERM"},
		{"survives SIGTERM, killed", func(w *signalWorld) {
			w.deps.pidfdSignal = func(fd int, signal unix.Signal) error {
				w.record(fd, signal)
				if signal == unix.SIGKILL {
					delete(w.procs, 20)
				}
				return nil
			}
		}, watchdogTargetResult{Signals: "TERM,KILL", Outcome: "killed"}, "TERM KILL"},
		{"memory recovered in the grace", func(w *signalWorld) {
			w.deps.readMemAvailable = func() (int64, bool, string) { return 1000, true, "" }
		}, watchdogTargetResult{Signals: "TERM", Outcome: "survived", Reason: "not escalated: memory is above the trip threshold, or unreadable"}, "TERM"},
		{"daemon stops in the grace", func(w *signalWorld) {
			w.deps.sleep = func(context.Context, time.Duration) bool { return false }
		}, watchdogTargetResult{Signals: "TERM", Outcome: "survived", Reason: "daemon stopping; not escalated"}, "TERM"},
		{"exits between choice and pidfd_open", func(w *signalWorld) {
			w.deps.pidfdOpen = func(int) (int, error) { return -1, unix.ESRCH }
		}, watchdogTargetResult{Outcome: "exited"}, ""},
		{"exits between pidfd_open and the signal", func(w *signalWorld) { delete(w.procs, 20) }, watchdogTargetResult{Outcome: "exited"}, ""},
		{"exits in the signal call", func(w *signalWorld) {
			w.deps.pidfdSignal = func(int, unix.Signal) error { return unix.ESRCH }
		}, watchdogTargetResult{Outcome: "exited"}, ""},
		{"pid reused before pidfd_open", func(w *signalWorld) {
			w.deps.startTime = func(int) (uint64, bool, string) { return 4711, true, "" }
		}, watchdogTargetResult{Outcome: "exited"}, ""},
		{"became capped", func(w *signalWorld) { w.setCgroup("/user.slice/session.scope", false) }, watchdogTargetResult{Outcome: "skipped", Reason: "cgroup-now-capped"}, ""},
		{"became protected", func(w *signalWorld) { w.setCgroup("/system.slice/db.service", true) }, watchdogTargetResult{Outcome: "skipped", Reason: "target-now-protected"}, ""},
		{"became a confine supervisor", func(w *signalWorld) {
			w.deps.confineSupervisor = func(int) bool { return true }
		}, watchdogTargetResult{Outcome: "skipped", Reason: "confine-supervisor"}, ""},
		{"became capped in the grace", func(w *signalWorld) {
			w.deps.sleep = func(context.Context, time.Duration) bool {
				w.setCgroup("/user.slice/session.scope", false)
				return true
			}
		}, watchdogTargetResult{Signals: "TERM", Outcome: "survived", Reason: "no SIGKILL: cgroup-now-capped"}, "TERM"},
		{"cgroup unreadable", func(w *signalWorld) {
			w.deps.cgroupOf = func(int) (watchdogCgroup, bool, string) { return watchdogCgroup{}, false, "read-error" }
		}, watchdogTargetResult{Outcome: "skipped", Reason: "cgroup:read-error"}, ""},
		{"signals refused", func(w *signalWorld) {
			w.deps.pidfdSignal = func(int, unix.Signal) error { return unix.EPERM }
		}, watchdogTargetResult{Outcome: "survived", Reason: "SIGKILL: operation not permitted"}, ""},
		{"no pidfd support", func(w *signalWorld) {
			w.deps.pidfdOpen = func(int) (int, error) { return -1, unix.ENOSYS }
		}, watchdogTargetResult{Outcome: "unresolved", Reason: "pidfd_open: function not implemented"}, ""},
		{"exit state unreadable", func(w *signalWorld) {
			w.deps.pidfdExited = func(int) (bool, error) { return false, errors.New("bad fd") }
		}, watchdogTargetResult{Signals: "TERM,KILL", Outcome: "unresolved", Reason: "pidfd poll: bad fd"}, "TERM KILL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSignalWorld()
			tc.arrange(w)
			got := w.run()
			tc.want.PID, tc.want.Comm, tc.want.RSS = 20, "worker", 500
			if got != tc.want {
				t.Errorf("result=%+v\n   want %+v", got, tc.want)
			}
			if sent := strings.Join(w.signals, " "); sent != tc.sent {
				t.Errorf("signals=%q want %q", sent, tc.sent)
			}
		})
	}
}

func (w *signalWorld) setCgroup(path string, uncapped bool) {
	proc := w.procs[20]
	proc.cgroup = watchdogCgroup{path: path, uncapped: uncapped}
	w.procs[20] = proc
}

// Every pidfd that was opened is closed, and one bad target does not stop the
// others.
func TestSignalTreeClosesEveryPidfdAndKeepsGoing(t *testing.T) {
	procs := eligibleTree()
	d, _, signals := baseWatchdogDeps([]pressureSample{{20, 104, true, ""}}, 10, procs)
	open := map[int]bool{}
	d.pidfdOpen = func(pid int) (int, error) {
		if pid == 20 {
			return -1, unix.EMFILE
		}
		open[pid+1000] = true
		return pid + 1000, nil
	}
	d.closeFD = func(fd int) error { delete(open, fd); return nil }
	results := signalTree(context.Background(), d, []watchdogProc{procs[20], procs[21]}, func() {})
	if results[0].Outcome != "unresolved" || results[1].Signals != "TERM,KILL" || len(*signals) != 2 {
		t.Fatalf("results=%+v signals=%v", results, *signals)
	}
	if len(open) != 0 {
		t.Fatalf("pidfds left open: %v", open)
	}
}

// An action counts only if it did something: otherwise the episode must debounce
// and choose again.
func TestWatchdogTreeActed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results []watchdogTargetResult
		want    bool
	}{
		{"delivered", []watchdogTargetResult{{Outcome: "skipped"}, {Signals: "TERM", Outcome: "survived"}}, true},
		{"all gone already", []watchdogTargetResult{{Outcome: "exited"}}, true},
		{"nothing sent, one alive", []watchdogTargetResult{{Outcome: "exited"}, {Outcome: "survived"}}, false},
		{"unresolved", []watchdogTargetResult{{Outcome: "unresolved"}}, false},
	} {
		if got := watchdogTreeActed(tc.results); got != tc.want {
			t.Errorf("%s: acted=%v want %v", tc.name, got, tc.want)
		}
	}
}

// verifies: AIRA-419 — no audit row and no PSI read precedes any signal, SIGKILL
// included, and the one outcome row carries what really happened.
func TestEnforceAuditsAfterTheSignalsWithTheRealOutcome(t *testing.T) {
	w := newSignalWorld()
	var rows []watchdogEvent
	w.deps.emitEvent = func(_ context.Context, event watchdogEvent) error {
		w.order = append(w.order, "audit:"+event.Decision)
		rows = append(rows, event)
		return nil
	}
	w.deps.readPressure = func() (float64, uint64, bool, string) {
		w.order = append(w.order, "psi")
		return 20, 104, true, ""
	}
	w.deps.pidfdSignal = func(fd int, signal unix.Signal) error {
		w.record(fd, signal)
		w.order = append(w.order, unix.SignalName(signal))
		return nil
	}
	episode := watchdogEpisode{}
	for range w.deps.debounce {
		evaluateWatchdog(context.Background(), watchdogEnforce, &episode, w.deps)
	}
	want := []string{"SIGTERM", "psi", "SIGKILL", "audit:trip", "audit:signalled", "audit:outcome", "audit:choice"}
	if !reflect.DeepEqual(w.order, want) {
		t.Fatalf("order=%v want %v", w.order, want)
	}
	outcome := rows[2]
	if outcome.PID != 20 || outcome.Outcome != "survived" || len(outcome.Targets) != 1 || outcome.Targets[0].Signals != "TERM,KILL" || outcome.PSIAvg10 == nil {
		t.Fatalf("outcome row=%+v", outcome)
	}
	if !strings.Contains(outcome.logLine(), "survived:1") {
		t.Fatalf("log line %q does not name the survivor", outcome.logLine())
	}
}

// The real pidfd check, on a real child: alive, then a zombie, which counts as
// exited because its memory is released.
func TestPidfdExitedOnARealProcess(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	fd, err := unix.PidfdOpen(cmd.Process.Pid, 0)
	if err != nil {
		t.Skipf("pidfd_open: %v", err)
	}
	defer unix.Close(fd)
	if exited, err := pidfdExited(fd); err != nil || exited {
		t.Fatalf("running child: exited=%v err=%v", exited, err)
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(testdeadline.Wait(5 * time.Second))
	for {
		exited, err := pidfdExited(fd)
		if err != nil {
			t.Fatal(err)
		}
		if exited {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("killed child never reported as exited")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestMachineInterlockHeldLockRefuses(t *testing.T) {
	runtime := t.TempDir()
	release, ok, reason := machineInterlock(runtime)
	if !ok {
		t.Fatalf("free lock refused: %s", reason)
	}
	if second, ok, reason := machineInterlock(runtime); ok || second != nil || reason != "watchdog authority lock held" {
		t.Fatalf("second holder: ok=%v reason=%q", ok, reason)
	}
	release()
	release, ok, reason = machineInterlock(runtime)
	if !ok {
		t.Fatalf("released lock refused: %s", reason)
	}
	release()
	if _, ok, reason := machineInterlock(runtime + "/absent"); ok || !strings.Contains(reason, "lock open") {
		t.Fatalf("missing runtime directory: ok=%v reason=%q", ok, reason)
	}
}
