//go:build linux

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func parseEnvDump(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read env dump %s: %v", path, err)
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			out[k] = v
		}
	}
	return out
}

// verifies: AIRA-386 §5.2 — AppendConfineCPUEnvironment and confine launch wiring:
// (1) caller-set parallelism vars without AIRA_CONFINE_CPU_ENV_SHAPED are preserved;
// (2) nested confine (outer cpu=1 -> inner --cpus 8) resizes AIRA-shaped vars to 8
//
//	while keeping caller-set vars untouched;
//
// (3) cpu=0 shapes max(1, 0) = 1;
// (4) --no-cpu-env skips shaping;
// (5) --delegate-ram skips shaping unless --cpus is explicitly set.
func TestAIRA386ConfineCPUEnvironmentCallerOverrideAndNesting(t *testing.T) {
	t.Parallel()

	// Unit test on AppendConfineCPUEnvironment directly: caller override + nested resize + cpu=0.
	baseEnv := []string{"PATH=/usr/bin", "GOMAXPROCS=3"}
	outerEnv := AppendConfineCPUEnvironment(baseEnv, 0) // cpu=0 -> max(1, 0) = 1
	outerMap := map[string]string{}
	for _, entry := range outerEnv {
		if k, v, ok := strings.Cut(entry, "="); ok {
			outerMap[k] = v
		}
	}
	if outerMap["GOMAXPROCS"] != "3" {
		t.Fatalf("caller GOMAXPROCS=3 must be preserved, got %q", outerMap["GOMAXPROCS"])
	}
	for _, key := range []string{"CARGO_BUILD_JOBS", "RAYON_NUM_THREADS", "CMAKE_BUILD_PARALLEL_LEVEL", "NUMEXPR_MAX_THREADS"} {
		if outerMap[key] != "1" {
			t.Fatalf("outer %s=%q, want 1", key, outerMap[key])
		}
	}
	if strings.Contains(outerMap[ConfineCPUEnvShapedMarker], "GOMAXPROCS") {
		t.Fatalf("marker %q must not claim caller-owned GOMAXPROCS", outerMap[ConfineCPUEnvShapedMarker])
	}
	if !strings.Contains(outerMap[ConfineCPUEnvShapedMarker], "CARGO_BUILD_JOBS=1") {
		t.Fatalf("marker %q must encode KEY=VAL pairs such as CARGO_BUILD_JOBS=1", outerMap[ConfineCPUEnvShapedMarker])
	}

	// Inner nested confine with grantedCPU=8 resizes AIRA-shaped keys to 8 while preserving GOMAXPROCS=3.
	innerEnv := AppendConfineCPUEnvironment(outerEnv, 8)
	innerMap := map[string]string{}
	for _, entry := range innerEnv {
		if k, v, ok := strings.Cut(entry, "="); ok {
			innerMap[k] = v
		}
	}
	if innerMap["GOMAXPROCS"] != "3" {
		t.Fatalf("inner nested GOMAXPROCS=%q, want preserved 3", innerMap["GOMAXPROCS"])
	}
	for _, key := range []string{"CARGO_BUILD_JOBS", "RAYON_NUM_THREADS", "CMAKE_BUILD_PARALLEL_LEVEL", "NUMEXPR_MAX_THREADS"} {
		if innerMap[key] != "8" {
			t.Fatalf("inner nested %s=%q, want resized 8", key, innerMap[key])
		}
	}

	// [P1-2] Shell override inside outer confined job (`CARGO_BUILD_JOBS=12 aira confine ...`):
	// Outer shaped CARGO_BUILD_JOBS=1, then shell overrides CARGO_BUILD_JOBS=12 while marker still has CARGO_BUILD_JOBS=1.
	// Inner AppendConfineCPUEnvironment(..., 8) MUST preserve CARGO_BUILD_JOBS=12 while resizing RAYON_NUM_THREADS=8,
	// AND StripConfineCPUEnvironment MUST strip RAYON_NUM_THREADS=1 + marker while preserving CARGO_BUILD_JOBS=12!
	shellOverridden := append(append([]string(nil), outerEnv...), "CARGO_BUILD_JOBS=12")
	resizedAfterShellOverride := AppendConfineCPUEnvironment(shellOverridden, 8)
	resMap := map[string]string{}
	for _, entry := range resizedAfterShellOverride {
		if k, v, ok := strings.Cut(entry, "="); ok {
			resMap[k] = v
		}
	}
	if resMap["CARGO_BUILD_JOBS"] != "12" || resMap["RAYON_NUM_THREADS"] != "8" {
		t.Fatalf("shell override lost or unresized sibling: CARGO_BUILD_JOBS=%q (want 12) RAYON_NUM_THREADS=%q (want 8)",
			resMap["CARGO_BUILD_JOBS"], resMap["RAYON_NUM_THREADS"])
	}
	strippedEnv := StripConfineCPUEnvironment(shellOverridden)
	stripMap := map[string]string{}
	for _, entry := range strippedEnv {
		if k, v, ok := strings.Cut(entry, "="); ok {
			stripMap[k] = v
		}
	}
	if stripMap["CARGO_BUILD_JOBS"] != "12" || stripMap["GOMAXPROCS"] != "3" {
		t.Fatalf("StripConfineCPUEnvironment clobbered user vars: %v", stripMap)
	}
	if _, hasMarker := stripMap[ConfineCPUEnvShapedMarker]; hasMarker {
		t.Fatalf("StripConfineCPUEnvironment left marker behind: %v", stripMap)
	}
	if _, hasRayon := stripMap["RAYON_NUM_THREADS"]; hasRayon {
		t.Fatalf("StripConfineCPUEnvironment failed to strip AIRA-shaped RAYON_NUM_THREADS=1: %v", stripMap)
	}

	// End-to-end launch wiring through confineWithDeps (ci-shim):
	// Case A: outer cpu=1 shapes CARGO_BUILD_JOBS=1, then inner --cpus 8 resizes CARGO_BUILD_JOBS=8.
	dir := t.TempDir()
	outerDump := filepath.Join(dir, "outer.env")
	deps1 := shimUnitDeps()
	deps1.admit = func(context.Context, string, ConfineRequest, int64) (admissionResult, error) {
		return admissionResult{state: "immediate", reserve: 64 << 20, cpu: 1, basis: "test", release: io.NopCloser(strings.NewReader(""))}, nil
	}
	if _, err := confineWithDeps(context.Background(), ConfineRequest{
		Argv:     []string{"/bin/sh", "-c", "env > " + outerDump},
		SelfPath: os.Args[0], Stderr: io.Discard, Stdout: io.Discard,
		Env: []string{"PATH=/usr/bin:/bin", "CARGO_BUILD_JOBS=5"},
	}, deps1); err != nil {
		t.Fatalf("outer confine err=%v", err)
	}
	mOuter := parseEnvDump(t, outerDump)
	if mOuter["CARGO_BUILD_JOBS"] != "5" || mOuter["RAYON_NUM_THREADS"] != "1" {
		t.Fatalf("outer env mismatch: CARGO_BUILD_JOBS=%q RAYON_NUM_THREADS=%q", mOuter["CARGO_BUILD_JOBS"], mOuter["RAYON_NUM_THREADS"])
	}

	// Feed outer environment into inner --cpus 8 launch: RAYON_NUM_THREADS (AIRA-shaped) becomes 8, CARGO_BUILD_JOBS stays 5.
	var inherited []string
	for k, v := range mOuter {
		inherited = append(inherited, k+"="+v)
	}
	innerDump := filepath.Join(dir, "inner.env")
	deps8 := shimUnitDeps()
	deps8.admit = func(context.Context, string, ConfineRequest, int64) (admissionResult, error) {
		return admissionResult{state: "immediate", reserve: 64 << 20, cpu: 8, basis: "test", release: io.NopCloser(strings.NewReader(""))}, nil
	}
	if _, err := confineWithDeps(context.Background(), ConfineRequest{
		Argv:     []string{"/bin/sh", "-c", "env > " + innerDump},
		SelfPath: os.Args[0], Stderr: io.Discard, Stdout: io.Discard,
		CPUs: 8, CPUSet: true,
		Env: inherited,
	}, deps8); err != nil {
		t.Fatalf("inner confine err=%v", err)
	}
	mInner := parseEnvDump(t, innerDump)
	if mInner["CARGO_BUILD_JOBS"] != "5" || mInner["RAYON_NUM_THREADS"] != "8" {
		t.Fatalf("inner env mismatch: CARGO_BUILD_JOBS=%q (want 5) RAYON_NUM_THREADS=%q (want 8)", mInner["CARGO_BUILD_JOBS"], mInner["RAYON_NUM_THREADS"])
	}

	// Case B: --no-cpu-env skips shaping completely.
	noEnvDump := filepath.Join(dir, "no-cpu-env")
	if _, err := confineWithDeps(context.Background(), ConfineRequest{
		Argv:     []string{"/bin/sh", "-c", "env > " + noEnvDump},
		SelfPath: os.Args[0], Stderr: io.Discard, Stdout: io.Discard,
		NoCPUEnv: true, CPUs: 4, CPUSet: true,
		Env: []string{"PATH=/usr/bin:/bin"},
	}, deps8); err != nil {
		t.Fatalf("--no-cpu-env confine err=%v", err)
	}
	mNoEnv := parseEnvDump(t, noEnvDump)
	if _, exists := mNoEnv["RAYON_NUM_THREADS"]; exists {
		t.Fatalf("--no-cpu-env must not shape RAYON_NUM_THREADS, got %q", mNoEnv["RAYON_NUM_THREADS"])
	}

	// Case C: --delegate-ram without --cpus skips shaping, while --delegate-ram --cpus 4 shapes 4.
	delAutoDump := filepath.Join(dir, "del-auto.env")
	if _, err := confineWithDeps(context.Background(), ConfineRequest{
		Argv:     []string{"/bin/sh", "-c", "env > " + delAutoDump},
		SelfPath: os.Args[0], Stderr: io.Discard, Stdout: io.Discard,
		RuntimeDir:  t.TempDir(),
		DelegateRAM: true, MemoryReserve: 512 << 20, MemoryReservePinned: true,
		Env: []string{"PATH=/usr/bin:/bin"},
	}, deps1); err != nil {
		t.Fatalf("delegate auto confine err=%v", err)
	}
	if _, exists := parseEnvDump(t, delAutoDump)["CARGO_BUILD_JOBS"]; exists {
		t.Fatal("--delegate-ram without --cpus must skip CPU env shaping")
	}

	delPinnedDump := filepath.Join(dir, "del-pinned.env")
	deps4 := shimUnitDeps()
	deps4.admit = func(context.Context, string, ConfineRequest, int64) (admissionResult, error) {
		return admissionResult{state: "immediate", reserve: 512 << 20, cpu: 4, basis: "test", release: io.NopCloser(strings.NewReader(""))}, nil
	}
	if _, err := confineWithDeps(context.Background(), ConfineRequest{
		Argv:     []string{"/bin/sh", "-c", "env > " + delPinnedDump},
		SelfPath: os.Args[0], Stderr: io.Discard, Stdout: io.Discard,
		RuntimeDir:  t.TempDir(),
		DelegateRAM: true, CPUs: 4, CPUSet: true,
		MemoryReserve: 512 << 20, MemoryReservePinned: true,
		Env: []string{"PATH=/usr/bin:/bin"},
	}, deps4); err != nil {
		t.Fatalf("delegate pinned confine err=%v", err)
	}
	if got := parseEnvDump(t, delPinnedDump)["CARGO_BUILD_JOBS"]; got != "4" {
		t.Fatalf("--delegate-ram --cpus 4 must shape CARGO_BUILD_JOBS=4, got %q", got)
	}

	// Case D: Nested --no-cpu-env AND nested --delegate-ram (without --cpus) strip inherited
	// outer AIRA-shaped vars on BOTH ci-shim and real confine paths while preserving shell overrides!
	nestedInherited := append(append([]string(nil), inherited...), "RAYON_NUM_THREADS=1", "NUMEXPR_MAX_THREADS=99")
	// Note: in mOuter, RAYON_NUM_THREADS=1 and NUMEXPR_MAX_THREADS=1 were AIRA-shaped; overriding NUMEXPR_MAX_THREADS=99 makes it user-owned!
	shimNestedStripDump := filepath.Join(dir, "shim-nested-strip.env")
	if _, err := confineWithDeps(context.Background(), ConfineRequest{
		Argv:     []string{"/bin/sh", "-c", "env > " + shimNestedStripDump},
		SelfPath: os.Args[0], Stderr: io.Discard, Stdout: io.Discard,
		NoCPUEnv: true, Env: nestedInherited,
	}, deps8); err != nil {
		t.Fatalf("shim nested --no-cpu-env err=%v", err)
	}
	mShimNested := parseEnvDump(t, shimNestedStripDump)
	if _, exists := mShimNested["RAYON_NUM_THREADS"]; exists {
		t.Fatalf("shim nested --no-cpu-env leaked outer AIRA-shaped RAYON_NUM_THREADS=%q", mShimNested["RAYON_NUM_THREADS"])
	}
	if _, exists := mShimNested[ConfineCPUEnvShapedMarker]; exists {
		t.Fatalf("shim nested --no-cpu-env leaked marker")
	}
	if mShimNested["CARGO_BUILD_JOBS"] != "5" || mShimNested["NUMEXPR_MAX_THREADS"] != "99" {
		t.Fatalf("shim nested --no-cpu-env lost user overrides: %v", mShimNested)
	}

	realScope := &confineFakeScope{}
	realDeps := confineUnitDeps(realScope)
	realDeps.repoIdentity = func() (string, bool) { return "none", true }
	realDeps.reportPeak = func(context.Context, ConfineRequest, ConfinePeakReport) error { return nil }
	realNestedDelDump := filepath.Join(dir, "real-nested-del.env")
	if _, err := confineWithDeps(context.Background(), ConfineRequest{
		Slice:    "finite.slice",
		Argv:     []string{"/bin/sh", "-c", "env > " + realNestedDelDump},
		SelfPath: os.Args[0], Stderr: io.Discard, Stdout: io.Discard,
		RuntimeDir: t.TempDir(), DelegateRAM: true,
		Env: nestedInherited,
	}, realDeps); err != nil {
		t.Fatalf("real nested --delegate-ram err=%v", err)
	}
	mRealNested := parseEnvDump(t, realNestedDelDump)
	if _, exists := mRealNested["RAYON_NUM_THREADS"]; exists {
		t.Fatalf("real nested --delegate-ram leaked outer AIRA-shaped RAYON_NUM_THREADS=%q", mRealNested["RAYON_NUM_THREADS"])
	}
	if mRealNested["NUMEXPR_MAX_THREADS"] != "99" {
		t.Fatalf("real nested --delegate-ram lost shell override NUMEXPR_MAX_THREADS=99: %v", mRealNested)
	}
}

// verifies: AIRA-385 & AIRA-386 — admitThroughDaemon sends cpu_pinned and timeout_ms,
// and cleanly re-asks once without them when an older daemon rejects unknown fields
// with E_DAEMON_PROTOCOL.
func TestAIRA386AdmitWireFieldsAndOldDaemonFallback(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var seenArgs []map[string]any
	r := &Runner{
		memorySlice:   "/slice",
		memoryReserve: 64 << 20,
		clock:         systemClock{},
		admitDialFn: func(context.Context, string) (net.Conn, error) {
			serverConn, clientConn := net.Pipe()
			go func() {
				var reqFrame runnerAdmitRequestFrame
				if err := readRunnerAdmitFrame(serverConn, &reqFrame); err != nil {
					_ = serverConn.Close()
					return
				}
				mu.Lock()
				seenArgs = append(seenArgs, reqFrame.Request.Args)
				mu.Unlock()
				if _, hasPinned := reqFrame.Request.Args["cpu_pinned"]; hasPinned {
					_ = writeRunnerAdmitFrame(serverConn, map[string]any{
						"ok":    false,
						"code":  "E_DAEMON_PROTOCOL",
						"error": `E_DAEMON_PROTOCOL: unexpected admit field "cpu_pinned"`,
					})
					_ = serverConn.Close()
					return
				}
				if _, hasTimeout := reqFrame.Request.Args["timeout_ms"]; hasTimeout {
					_ = writeRunnerAdmitFrame(serverConn, map[string]any{
						"ok":    false,
						"code":  "E_DAEMON_PROTOCOL",
						"error": `E_DAEMON_PROTOCOL: unexpected admit field "timeout_ms"`,
					})
					_ = serverConn.Close()
					return
				}
				grantPayload, _ := json.Marshal(map[string]any{
					"state":     "immediate",
					"waited_ms": 0,
					"reserve":   int64(64 << 20),
					"cpu":       int64(1),
					"basis":     "pinned:client",
				})
				_ = writeRunnerAdmitFrame(serverConn, runnerAdmitResponseFrame{
					OK:   true,
					Code: "OK",
					Data: grantPayload,
				})
				// Keep serverConn open until release closes clientConn.
				_, _ = io.Copy(io.Discard, serverConn)
				_ = serverConn.Close()
			}()
			return clientConn, nil
		},
	}

	res, granted, err := r.admitThroughDaemon(context.Background(), Request{
		CPUs:    4,
		CPUSet:  true,
		Timeout: 15 * time.Second,
	}, 64<<20)
	if err != nil || !granted {
		t.Fatalf("admitThroughDaemon granted=%v err=%v", granted, err)
	}
	defer func() {
		if res.release != nil {
			_ = res.release.Close()
		}
	}()

	mu.Lock()
	defer mu.Unlock()
	if len(seenArgs) != 3 {
		t.Fatalf("expected 3 attempts (initial -> strip cpu_pinned -> strip timeout_ms), got %d: %#v", len(seenArgs), seenArgs)
	}
	if seenArgs[0]["cpu_pinned"] != true || seenArgs[0]["cpu"] != float64(4) || seenArgs[0]["timeout_ms"] != float64(15000) {
		t.Fatalf("attempt 0 args=%#v, want cpu=4, cpu_pinned=true, timeout_ms=15000", seenArgs[0])
	}
	if _, has := seenArgs[1]["cpu_pinned"]; has {
		t.Fatalf("attempt 1 still sent cpu_pinned: %#v", seenArgs[1])
	}
	if seenArgs[1]["cpu"] != float64(4) {
		t.Fatalf("attempt 1 dropped cpu=4 on pre-AIRA-386 fallback: %#v", seenArgs[1])
	}
	if _, has := seenArgs[2]["timeout_ms"]; has {
		t.Fatalf("attempt 2 still sent timeout_ms: %#v", seenArgs[2])
	}
	if seenArgs[2]["cpu"] != float64(4) {
		t.Fatalf("attempt 2 dropped cpu=4 on pre-AIRA-386 fallback: %#v", seenArgs[2])
	}
}

// verifies: AIRA-386 §5.3 — ci-shim supports --timeout via -pgid (SIGTERM -> 2s grace -> SIGKILL),
// passes through child exitCode, sets TimeoutBudget, ConfineDeadlineFiredKillUnconfirmed /
// ConfineDeadlineNotReached, TerminatedBy="deadline:wall", and TimedOut in ConfineRunReport,
// while continuing to refuse --cpu-timeout with E_CONFINE_ARGUMENT_INVALID.
func TestAIRA386ShimConfineWallTimeoutFiringEscalationAndCleanRun(t *testing.T) {
	t.Parallel()

	// 1. --cpu-timeout remains refused fail-closed in ci-shim mode.
	_, cpuErr := confineWithDeps(context.Background(), ConfineRequest{
		Argv:       []string{"/bin/true"},
		SelfPath:   os.Args[0],
		CPUTimeout: 5 * time.Second,
		Stderr:     io.Discard,
		Stdout:     io.Discard,
	}, shimUnitDeps())
	if cpuErr == nil || !strings.HasPrefix(cpuErr.Error(), "E_CONFINE_ARGUMENT_INVALID:") {
		t.Fatalf("ci-shim --cpu-timeout err=%v, want E_CONFINE_ARGUMENT_INVALID", cpuErr)
	}

	// 2. Clean run with --timeout 5s that finishes before deadline.
	var cleanReport ConfineRunReport
	cleanDeps := shimUnitDeps()
	cleanDeps.reportRun = func(_ context.Context, _ ConfineRequest, rep ConfineRunReport) error {
		cleanReport = rep
		return nil
	}
	cleanRes, err := confineWithDeps(context.Background(), ConfineRequest{
		Argv:     []string{"/bin/true"},
		SelfPath: os.Args[0],
		Timeout:  5 * time.Second,
		Stderr:   io.Discard,
		Stdout:   io.Discard,
	}, cleanDeps)
	if err != nil || cleanRes.Exit != 0 {
		t.Fatalf("clean shim --timeout run: res=%+v err=%v", cleanRes, err)
	}
	if cleanRes.Status.TimeoutBudget != 5*time.Second ||
		cleanRes.Status.Timeout != ConfineDeadlineNotReached ||
		cleanRes.Status.TerminatedBy != ConfineTerminatedNormal ||
		cleanReport.TimedOut {
		t.Fatalf("clean shim status=%+v report=%+v", cleanRes.Status, cleanReport)
	}

	// 3. Firing on SIGTERM-responsive process group (`sleep 30`).
	var firedReport ConfineRunReport
	var firedStderr bytes.Buffer
	firedDeps := shimUnitDeps()
	firedDeps.reportRun = func(_ context.Context, _ ConfineRequest, rep ConfineRunReport) error {
		firedReport = rep
		return nil
	}
	firedRes, err := confineWithDeps(context.Background(), ConfineRequest{
		Argv:     []string{"/bin/sleep", "30"},
		SelfPath: os.Args[0],
		Timeout:  80 * time.Millisecond,
		Stderr:   &firedStderr,
		Stdout:   io.Discard,
	}, firedDeps)
	if err != nil {
		t.Fatalf("fired shim --timeout err=%v", err)
	}
	if firedRes.Exit == 0 {
		t.Fatalf("fired shim --timeout must pass through non-zero child exit, got 0")
	}
	if firedRes.Status.TimeoutBudget != 80*time.Millisecond ||
		firedRes.Status.Timeout != ConfineDeadlineFiredKillUnconfirmed ||
		firedRes.Status.TerminatedBy != "deadline:wall" ||
		!firedReport.TimedOut ||
		firedReport.TerminatedBy != "deadline:wall" {
		t.Fatalf("fired shim status=%+v report=%+v stderr=%s", firedRes.Status, firedReport, firedStderr.String())
	}

	// 4. Firing on SIGTERM-ignoring process group (`trap '' TERM; sleep 30`) -> SIGKILL after 2s grace.
	escRes, err := confineWithDeps(context.Background(), ConfineRequest{
		Argv:     []string{"/bin/sh", "-c", "trap '' TERM; sleep 30"},
		SelfPath: os.Args[0],
		Timeout:  50 * time.Millisecond,
		Stderr:   io.Discard,
		Stdout:   io.Discard,
	}, shimUnitDeps())
	if err != nil {
		t.Fatalf("escalated shim --timeout err=%v", err)
	}
	if escRes.Exit == 0 ||
		escRes.Status.Timeout != ConfineDeadlineFiredKillUnconfirmed ||
		escRes.Status.TerminatedBy != "deadline:wall" {
		t.Fatalf("escalated shim res=%+v", escRes)
	}

	// 5. [P1-6] Race-safe signalGroup & deadline firing after reap / ESRCH:
	//    (a) Direct signalGroup checks for nil process, reaped flag, and ESRCH on exited process group.
	var emptyCmd confineCommand
	if sent, sigErr := emptyCmd.signalGroup(syscall.SIGTERM); sent || sigErr != nil {
		t.Fatalf("nil process signalGroup = (%v, %v), want (false, nil)", sent, sigErr)
	}
	shortProc := exec.Command("/bin/true")
	shortProc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := shortProc.Start(); err != nil {
		t.Fatal(err)
	}
	_ = shortProc.Wait()
	esrchCmd := confineCommand{process: shortProc.Process, group: true, reaped: false}
	if sent, sigErr := esrchCmd.signalGroup(syscall.SIGTERM); sent || sigErr != nil {
		t.Fatalf("ESRCH exited group signalGroup = (%v, %v), want (false, nil)", sent, sigErr)
	}
	esrchCmd.markReaped()
	if sent, sigErr := esrchCmd.signalGroup(syscall.SIGTERM); sent || sigErr != nil {
		t.Fatalf("reaped group signalGroup = (%v, %v), want (false, nil)", sent, sigErr)
	}

	//    (b) confineShim --timeout firing when signalGroup returns (false, nil) (child already reaped):
	//        sets Timeout = ConfineDeadlineFiredNotExecuted, skips escalation, leaves TimedOut = false
	//        and TerminatedBy = "normal"!
	var raceReport ConfineRunReport
	raceDeps := shimUnitDeps()
	origRaceStart := raceDeps.start
	raceDeps.start = func(c *confineCommand) error {
		if err := origRaceStart(c); err != nil {
			return err
		}
		// Simulate the narrow window where Wait() reaped the child just as the timer fires.
		c.markReaped()
		return nil
	}
	raceDeps.reportRun = func(_ context.Context, _ ConfineRequest, rep ConfineRunReport) error {
		raceReport = rep
		return nil
	}
	raceRes, err := confineWithDeps(context.Background(), ConfineRequest{
		Argv:     []string{"/bin/sleep", "0.05"},
		SelfPath: os.Args[0],
		Timeout:  10 * time.Millisecond,
		Stderr:   io.Discard,
		Stdout:   io.Discard,
	}, raceDeps)
	if err != nil {
		t.Fatalf("race shim --timeout err=%v", err)
	}
	if raceRes.Exit != 0 ||
		raceRes.Status.Timeout != ConfineDeadlineFiredNotExecuted ||
		raceRes.Status.TerminatedBy != ConfineTerminatedNormal ||
		raceReport.TimedOut ||
		raceReport.TerminatedBy != ConfineTerminatedNormal {
		t.Fatalf("race shim --timeout res=%+v report=%+v, want exit=0, FiredNotExecuted, normal, TimedOut=false", raceRes, raceReport)
	}
}
