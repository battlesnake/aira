//go:build linux

package runner

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"aira/internal/codes"
	"aira/internal/testdeadline"
)

// supervisorSignalFixture is one launch through the real supervisor code of
// either mode, with everything AIRA-415's outcomes are judged on counted.
type supervisorSignalFixture struct {
	deps    confineDeps
	request ConfineRequest
	scope   *confineFakeScope // nil in ci-shim mode
	signals chan os.Signal
	created int
	starts  int
	reports []ConfineRunReport
}

func newSupervisorSignalFixture(mode string) *supervisorSignalFixture {
	f := &supervisorSignalFixture{signals: make(chan os.Signal, 2)}
	f.request = ConfineRequest{
		Argv: []string{"/bin/true"}, Name: "sig", Owner: "session-test",
		SelfPath: os.Args[0], Stdout: io.Discard, Stderr: io.Discard,
	}
	if mode == ConfineModeShim {
		f.deps = shimUnitDeps()
	} else {
		f.request.Slice = "finite.slice"
		f.scope = &confineFakeScope{}
		f.deps = confineUnitDeps(f.scope)
		f.deps.newBackend = func(string) ScopeBackend { return confineHookBackend{f.scope, func() { f.created++ }} }
	}
	f.deps.signalSource = func(bool) (<-chan os.Signal, func()) { return f.signals, func() {} }
	start := f.deps.start
	f.deps.start = func(command *confineCommand) error { f.starts++; return start(command) }
	f.deps.reportRun = func(_ context.Context, _ ConfineRequest, report ConfineRunReport) error {
		f.reports = append(f.reports, report)
		return nil
	}
	return f
}

// run bounds a launch that ignores its signal, so a regression fails, not hangs.
func (f *supervisorSignalFixture) run(t *testing.T) (ConfineResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testdeadline.Wait(10*time.Second))
	defer cancel()
	result, err := confineWithDeps(ctx, f.request, f.deps)
	if ctx.Err() != nil {
		t.Fatalf("the signal did not end the launch: err=%v", err)
	}
	return result, err
}

// assertNeverRan checks the outcome every pre-release ending shares: the code and
// its exit status, and exactly one run report, which says the job never ran.
func (f *supervisorSignalFixture) assertNeverRan(t *testing.T, err error, code, admitOutcome string) {
	t.Helper()
	if confineErrorCode(err) != code {
		t.Fatalf("err=%v, want code %s", err, code)
	}
	if len(f.reports) != 1 {
		t.Fatalf("%d run reports, want exactly 1: %+v", len(f.reports), f.reports)
	}
	report := f.reports[0]
	if report.TerminatedBy != "never-ran" || report.StartedAtMS != 0 ||
		report.AdmitOutcome != admitOutcome || report.ExitCode != codes.ExitForCode(code) {
		t.Fatalf("run report %+v, want never-ran, admission %s, exit %d", report, admitOutcome, codes.ExitForCode(code))
	}
}

func (f *supervisorSignalFixture) assertCancelledBeforeLaunch(t *testing.T, result ConfineResult, err error) {
	t.Helper()
	f.assertNeverRan(t, err, "U_ADMIT_CANCELLED", "cancelled")
	if codes.ExitForCode(confineErrorCode(err)) != 3 || result.Status.AdmissionState != "cancelled" {
		t.Fatalf("status=%+v err=%v, want admission=cancelled and exit 3", result.Status, err)
	}
	if f.created != 0 || f.starts != 0 {
		t.Fatalf("a job cancelled while queued created %d scopes and started %d children", f.created, f.starts)
	}
}

type confineHookBackend struct {
	scope    Scope
	onCreate func()
}

func (confineHookBackend) Probe(context.Context) error { return nil }
func (b confineHookBackend) Create(context.Context, string) (Scope, error) {
	b.onCreate()
	return b.scope, nil
}
func (b confineHookBackend) Open(context.Context, string) (Scope, error) { return b.scope, nil }

// queueingAdmitDaemon never answers an admit request, i.e. the job stays queued.
// onQueued runs once the request has been read; released is closed when the client
// drops the connection, which is what makes the daemon dequeue the job.
func queueingAdmitDaemon(t *testing.T, onQueued func(scopeID string)) (socket string, released chan struct{}) {
	t.Helper()
	dir, err := os.MkdirTemp("", "aira-q")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket = filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	released = make(chan struct{})
	var once sync.Once
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				var frame runnerAdmitRequestFrame
				if readRunnerAdmitFrame(conn, &frame) != nil || frame.Request.Verb != "admit" {
					return
				}
				scopeID, _ := frame.Request.Args["scope_id"].(string)
				onQueued(scopeID)
				_, _ = conn.Read(make([]byte, 1))
				once.Do(func() { close(released) })
			}()
		}
	}()
	return socket, released
}

var supervisorModes = []string{ConfineModeReal, ConfineModeShim}

// verifies: AIRA-415 -- a signal to the supervisor of a QUEUED job cancels it.
// Driven through the real admission client and the real signal.Notify source: a
// supervisor that has not installed its handler yet is killed by this SIGTERM, and
// here that kills the test binary, which is the finding itself.
func TestConfineSignalWhileQueuedCancelsTheRequest(t *testing.T) {
	for _, mode := range supervisorModes {
		t.Run(mode, func(t *testing.T) {
			f := newSupervisorSignalFixture(mode)
			f.deps.signalSource = nil
			f.deps.admit = nil
			var released chan struct{}
			f.request.AdmitSocketPath, released = queueingAdmitDaemon(t, func(string) {
				_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
			})
			result, err := f.run(t)
			f.assertCancelledBeforeLaunch(t, result, err)
			if !strings.Contains(err.Error(), "SIGTERM") {
				t.Fatalf("err=%v does not name the signal", err)
			}
			select {
			case <-released:
			case <-testdeadline.After(5 * time.Second):
				t.Fatal("the queued admission connection was never dropped, so the job stays in the daemon's queue")
			}
		})
	}
}

// verifies: AIRA-415 -- a signal that lands before the admit request is sent (for a
// detached job, while the launch gate waits for its launcher) never reaches the queue.
func TestConfineSignalBeforeTheAdmitRequestIsSent(t *testing.T) {
	for _, mode := range supervisorModes {
		t.Run(mode, func(t *testing.T) {
			f := newSupervisorSignalFixture(mode)
			f.request.BeforeAdmit = func(ConfineLaunchInfo) error { f.signals <- syscall.SIGINT; return nil }
			f.deps.admit = func(ctx context.Context, _ string, _ ConfineRequest, _ int64) (admissionResult, error) {
				<-ctx.Done()
				return admissionResult{}, ctx.Err()
			}
			result, err := f.run(t)
			f.assertCancelledBeforeLaunch(t, result, err)
		})
	}
}

// verifies: AIRA-415 -- a signal racing the grant: the lease was won, nothing was
// launched under it, and it is given back.
func TestConfineSignalBetweenGrantAndLaunchReleasesTheLease(t *testing.T) {
	for _, mode := range supervisorModes {
		t.Run(mode, func(t *testing.T) {
			f := newSupervisorSignalFixture(mode)
			lease := &confineCountingCloser{}
			f.deps.admit = func(context.Context, string, ConfineRequest, int64) (admissionResult, error) {
				f.signals <- syscall.SIGTERM
				return admissionResult{state: "waited", reserve: 1 << 20, basis: "test", release: lease}, nil
			}
			result, err := f.run(t)
			f.assertCancelledBeforeLaunch(t, result, err)
			if lease.count != 1 {
				t.Fatalf("lease closed %d times, want 1", lease.count)
			}
		})
	}
}

// verifies: AIRA-415 -- a signal already received when the watch stops is always
// reported by it, whichever of the two the watcher's select happens to pick. Left in
// the channel it would let the launch go on to create a scope and start a child.
func TestCancelOnConfineSignalReportsASignalThatRacesStop(t *testing.T) {
	for i := 0; i < 1000; i++ {
		signals := make(chan os.Signal, 1)
		_, stop := cancelOnConfineSignal(context.Background(), signals)
		signals <- syscall.SIGTERM
		if received := stop(); received != syscall.SIGTERM {
			t.Fatalf("iteration %d: stop reported %v with a SIGTERM pending", i, received)
		}
	}
}

// verifies: AIRA-415 -- the hand-over from the queued watcher to the running
// handler loses no signal: one that arrives while the scope is being created still
// tears that scope down, and the launch leaves its one run report.
func TestConfineSignalDuringScopeCreateRemovesTheScope(t *testing.T) {
	f := newSupervisorSignalFixture(ConfineModeReal)
	lease := &confineCountingCloser{}
	f.deps.admit = func(context.Context, string, ConfineRequest, int64) (admissionResult, error) {
		return admissionResult{state: "immediate", basis: "test", release: lease}, nil
	}
	f.deps.newBackend = func(string) ScopeBackend {
		return confineHookBackend{f.scope, func() { f.signals <- syscall.SIGTERM }}
	}
	f.deps.writeOOMGroup = func(Scope) error {
		testdeadline.Eventually(t, time.Second, func() bool {
			f.scope.mu.Lock()
			defer f.scope.mu.Unlock()
			return f.scope.removed
		}, "the signal received during scope creation was lost")
		return nil
	}
	_, err := f.run(t)
	f.assertNeverRan(t, err, "E_CONFINE_UNAVAILABLE", "immediate")
	if f.starts != 0 || lease.count != 1 {
		t.Fatalf("starts=%d lease closes=%d, want 0 and 1", f.starts, lease.count)
	}
}

// slowSetup is a setup process that runs `prelude` before the real one.
func slowSetup(t *testing.T, prelude string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "setup.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+prelude+"\nexec '"+os.Args[0]+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// verifies: AIRA-415 -- a signal after the child started but before it was released
// means the target never runs, on both paths, with one run report.
func TestConfineSignalAfterStartBeforeReleaseNeverRunsTheTarget(t *testing.T) {
	for _, mode := range supervisorModes {
		t.Run(mode, func(t *testing.T) {
			f := newSupervisorSignalFixture(mode)
			marker := filepath.Join(t.TempDir(), "ran")
			f.request.Argv = []string{"/bin/sh", "-c", `: > "$1"`, "sh", marker}
			f.request.SelfPath = slowSetup(t, "sleep 0.5")
			start := f.deps.start
			f.deps.start = func(command *confineCommand) error {
				err := start(command)
				f.signals <- syscall.SIGTERM
				return err
			}
			_, err := f.run(t)
			f.assertNeverRan(t, err, "E_CONFINE_UNAVAILABLE", "immediate")
			if !strings.Contains(err.Error(), "interrupted") {
				t.Fatalf("err=%v does not say the launch was interrupted", err)
			}
			if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("the target ran: %v", statErr)
			}
		})
	}
}

// verifies: AIRA-415 -- the daemon's fail-fast SIGUSR1 can reach a ci-shim
// supervisor whose grant is still in flight. It is the fail-fast verdict, not an
// operator's cancel.
func TestShimFailfastSignalBeforeLaunchIsTheFailfastRefusal(t *testing.T) {
	f := newSupervisorSignalFixture(ConfineModeShim)
	f.deps.admit = func(context.Context, string, ConfineRequest, int64) (admissionResult, error) {
		f.signals <- syscall.SIGUSR1
		return admissionResult{state: "immediate", basis: "test"}, nil
	}
	_, err := f.run(t)
	f.assertNeverRan(t, err, "E_ADMIT_FAILFAST_TRIPPED", "failfast_tripped")
	if f.starts != 0 {
		t.Fatal("a fail-fast victim was launched")
	}
}

// verifies: AIRA-415 -- a setup process that is slow to start (a CPU-starved box) is
// waited for. The old 1 s timer closed the pipe under it, and the setup's own exit
// 127 was then reported as the job's.
func TestConfineSlowSetupHandshakeStillRunsTheTarget(t *testing.T) {
	for _, mode := range supervisorModes {
		t.Run(mode, func(t *testing.T) {
			f := newSupervisorSignalFixture(mode)
			f.request.Argv = []string{"/bin/sh", "-c", "exit 23"}
			f.request.SelfPath = slowSetup(t, "sleep 1.3")
			result, err := f.run(t)
			if err != nil || result.Exit != 23 || result.Status.Priorities != ConfinePrioritiesApplied {
				t.Fatalf("exit=%d priorities=%s err=%v, want the target's own 23 with priorities applied",
					result.Exit, result.Status.Priorities, err)
			}
		})
	}
}

// verifies: AIRA-415 -- a setup process that ends without a handshake is a launch
// failure (ran=no), never an exit code attributed to the target.
func TestConfineSetupEndingWithoutAHandshakeIsNotTheTargetsExit(t *testing.T) {
	for _, mode := range supervisorModes {
		t.Run(mode, func(t *testing.T) {
			f := newSupervisorSignalFixture(mode)
			// Holding the release pipe open is what let the old code write the
			// release byte successfully and then read this 127 as the job's.
			f.request.SelfPath = slowSetup(t, "exec 3>&-; sleep 0.3; exit 127")
			result, err := f.run(t)
			if err == nil {
				t.Fatalf("a setup failure was reported as the target's exit %d", result.Exit)
			}
			f.assertNeverRan(t, err, "E_CONFINE_UNAVAILABLE", "immediate")
		})
	}
}

// verifies: AIRA-415 -- the detached form of the finding, end to end: the real
// supervisor process, queued, gets SIGTERM and leaves a terminal record that says
// the job was cancelled, instead of one that reads outcome-unknown forever.
func TestDetachedSupervisorSignalledWhileQueuedRecordsTheCancel(t *testing.T) {
	state := t.TempDir()
	mode := filepath.Join(state, "install-mode.json")
	if err := WriteInstallModeRecord(mode, InstallModeRecord{
		Schema: 1, Mode: ConfineModeShim, ShimBudgetBytes: 1 << 30, ShimBudgetSource: ShimBudgetSourceMemTotal,
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(InstallModeFileEnv, mode)
	socket, _ := queueingAdmitDaemon(t, func(scopeID string) {
		if _, pid, _, _, ok := ParseConfineScopeID(scopeID); ok && pid != os.Getpid() {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
	})
	records := filepath.Join(state, "records")
	if err := os.Mkdir(records, 0o700); err != nil {
		t.Fatal(err)
	}
	runSuperviseSubprocess(t, ConfineRequest{
		Name: "queued", Owner: "session-test", Argv: []string{"/bin/true"},
		DetachStateDir: records, SelfPath: os.Args[0], AdmitSocketPath: socket,
	}, true)
	record := soleDetachRecord(t, records)
	if !record.Terminal || record.ErrorCode != "U_ADMIT_CANCELLED" || record.Exit != nil {
		t.Fatalf("record=%+v, want a terminal U_ADMIT_CANCELLED with no exit code", record)
	}
	if status := classifyConfineDetachRecord(record, confineSupervisorAlive); status.State != ConfineDetachFinished {
		t.Fatalf("state=%q, want finished", status.State)
	}
}
