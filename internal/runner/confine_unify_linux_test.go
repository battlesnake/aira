//go:build linux

package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestReadMemoryAnonBytesSumsNonReclaimableKeys(t *testing.T) {
	dir := t.TempDir()
	stat := "anon 10485760\nfile 99999999\nshmem 2097152\nslab_unreclaimable 524288\nslab_reclaimable 4194304\n"
	if err := os.WriteFile(filepath.Join(dir, "memory.stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	got := readMemoryAnonBytes(dir)
	want := int64(10485760 + 2097152 + 524288)
	if got == nil || *got != want {
		t.Fatalf("readMemoryAnonBytes = %v, want %d", got, want)
	}
	if missing := parseMemoryAnonBytes([]byte("file 1024\n")); missing != nil {
		t.Fatalf("missing anon fabricated %v", *missing)
	}
}

func TestAnonSamplerIgnoresPostExitZeroAndSub5msFallbackRespectsDescendants(t *testing.T) {
	t.Run("sampler keeps high-water mark across post-exit zero and skips t=0 pre-execve sample", func(t *testing.T) {
		var calls atomic.Int32
		var preReleaseCalls int32
		scope := &confineFakeScope{}
		deps := confineUnitDeps(scope)
		deps.readHandshake = func(f *os.File) ([]byte, error) {
			data, err := readConfineHandshake(f)
			preReleaseCalls = calls.Load()
			return data, err
		}
		deps.repoIdentity = func() (string, string, bool) { return "0123456789abcdef", "", true }
		deps.readAnonBytes = func(string) *int64 {
			switch calls.Add(1) {
			case 1:
				return int64ptr(48 << 20)
			default:
				return int64ptr(0)
			}
		}
		deps.readUsage = func(string) cgroupUsage {
			return cgroupUsage{
				PeakRSS: int64ptr(200 << 20), CPUUser: int64ptr(1500), CPUSys: int64ptr(500),
				OOMKill: int64ptr(0), OOMKillLocal: int64ptr(0), OOMGroupKillLocal: int64ptr(0),
			}
		}
		var gotPeak ConfinePeakReport
		var gotRun ConfineRunReport
		// AIRA-447: the request handed to admission carries the command line's keys, not
		// the label, with the label still set on it (so nothing cleared it to pass).
		var admitted ConfineRequest
		innerAdmit := deps.admit
		deps.admit = func(ctx context.Context, path string, request ConfineRequest, reserve int64) (admissionResult, error) {
			admitted = request
			return innerAdmit(ctx, path, request, reserve)
		}
		deps.reportPeak = func(_ context.Context, _ ConfineRequest, r ConfinePeakReport) error {
			gotPeak = r
			return nil
		}
		deps.reportRun = func(_ context.Context, _ ConfineRequest, r ConfineRunReport) error {
			gotRun = r
			return nil
		}
		res, err := confineWithDeps(context.Background(), ConfineRequest{
			Slice: "finite.slice", Argv: []string{"/bin/sleep", "0.02"}, SelfPath: os.Args[0],
			Label: "unit-check", Stderr: io.Discard, Stdout: io.Discard,
		}, deps)
		if err != nil {
			t.Fatal(err)
		}
		if preReleaseCalls != 0 {
			t.Fatalf("preReleaseCalls = %d, want 0 (sampler must not start before releaseWrite.Close)", preReleaseCalls)
		}
		if res.Status.AnonPeakBytes == nil || *res.Status.AnonPeakBytes != 48<<20 {
			t.Fatalf("AnonPeakBytes = %v, want 48 MiB", res.Status.AnonPeakBytes)
		}
		if gotPeak.AnonPeak == nil || *gotPeak.AnonPeak != 48<<20 || gotPeak.CPUUS == nil || *gotPeak.CPUUS != 2000 {
			t.Fatalf("peak report = %+v", gotPeak)
		}
		if admitted.Label != "unit-check" || admitted.CommandKey != "sleep" || admitted.ResourceSignature != "/bin/sleep\x000.02" {
			t.Fatalf("admit request label=%q key=%q signature=%q, want label unit-check keyed by the command line (sleep, /bin/sleep 0.02)",
				admitted.Label, admitted.CommandKey, admitted.ResourceSignature)
		}
		if gotRun.Containment != "enforced" || gotRun.Label != "unit-check" || gotRun.CommandKey != "sleep" || gotPeak.CommandKey != "sleep" || gotRun.AnonPeakBytes == nil || *gotRun.AnonPeakBytes != 48<<20 {
			t.Fatalf("run report = %+v", gotRun)
		}
	})

	t.Run("sub-5ms single-process falls back to min(memory.peak, rusage_maxrss)", func(t *testing.T) {
		scope := &confineFakeScope{}
		deps := confineUnitDeps(scope)
		deps.repoIdentity = func() (string, string, bool) { return "none", "", true }
		deps.readAnonBytes = func(string) *int64 { return int64ptr(0) }
		deps.readUsage = func(string) cgroupUsage {
			return cgroupUsage{
				PeakRSS: int64ptr(4 << 20),
				OOMKill: int64ptr(0), OOMKillLocal: int64ptr(0), OOMGroupKillLocal: int64ptr(0),
			}
		}
		deps.reportPeak = func(context.Context, ConfineRequest, ConfinePeakReport) error { return nil }
		res, err := confineWithDeps(context.Background(), ConfineRequest{
			Slice: "finite.slice", Argv: []string{"/bin/true"}, SelfPath: os.Args[0],
			Stderr: io.Discard, Stdout: io.Discard,
		}, deps)
		if err != nil {
			t.Fatal(err)
		}
		if res.Status.AnonPeakBytes == nil || *res.Status.AnonPeakBytes <= 0 || *res.Status.AnonPeakBytes > 4<<20 {
			t.Fatalf("single-process fallback AnonPeakBytes = %v, want in (0, 4 MiB]", res.Status.AnonPeakBytes)
		}
	})

	t.Run("sub-5ms multi-process exit with HadDescendants leaves AnonPeakBytes nil", func(t *testing.T) {
		mount, err := UnifiedCgroupMount()
		if err != nil {
			t.Skip(err)
		}
		current, err := CurrentCgroupPath(mount)
		if err != nil {
			t.Skip(err)
		}
		// Place os.Getpid() alongside the leader inside current so monitorScopeMembership
		// records HadDescendants == true WITHOUT triggering ScopeDescendantEscaped.
		baseScope := &escapingTeardownFakeScope{path: current}
		deps := confineUnitDeps(&baseScope.confineFakeScope)
		deps.newBackend = func(string) ScopeBackend { return confineFakeBackend{scope: baseScope} }
		deps.repoIdentity = func() (string, string, bool) { return "0123456789abcdef", "", true }
		origStart := deps.start
		deps.start = func(command *confineCommand) error {
			if err := origStart(command); err != nil {
				return err
			}
			baseScope.mu.Lock()
			baseScope.escapedPID = os.Getpid()
			baseScope.mu.Unlock()
			return nil
		}
		deps.readAnonBytes = func(string) *int64 { return int64ptr(0) }
		deps.readUsage = func(string) cgroupUsage {
			return cgroupUsage{
				PeakRSS: int64ptr(4 << 20),
				OOMKill: int64ptr(0), OOMKillLocal: int64ptr(0), OOMGroupKillLocal: int64ptr(0),
			}
		}
		var gotPeak ConfinePeakReport
		peakCalled := false
		deps.reportPeak = func(_ context.Context, _ ConfineRequest, r ConfinePeakReport) error {
			peakCalled = true
			gotPeak = r
			return nil
		}
		var gotRun ConfineRunReport
		deps.reportRun = func(_ context.Context, _ ConfineRequest, r ConfineRunReport) error {
			gotRun = r
			return nil
		}
		res, err := confineWithDeps(context.Background(), ConfineRequest{
			Slice: "finite.slice", Argv: []string{"/bin/true"}, SelfPath: os.Args[0],
			Stderr: io.Discard, Stdout: io.Discard,
		}, deps)
		if err != nil {
			t.Fatal(err)
		}
		if res.Status.ScopeIntegrity == ScopeDescendantEscaped {
			t.Fatalf("unexpected ScopeDescendantEscaped in non-escaping descendant fixture")
		}
		if !peakCalled {
			t.Fatal("expected reportPeak to be called for non-escaped scope")
		}
		if res.Status.AnonPeakBytes != nil || gotPeak.AnonPeak != nil || gotRun.AnonPeakBytes != nil {
			t.Fatalf("sub-5ms multi-process fabricated AnonPeakBytes: status=%v peak=%v run=%v, want all nil",
				res.Status.AnonPeakBytes, gotPeak.AnonPeak, gotRun.AnonPeakBytes)
		}
	})
}

type escapingTeardownFakeScope struct {
	confineFakeScope
	path       string
	escapedPID int
	killed     bool
}

func (s *escapingTeardownFakeScope) Reference() string {
	return s.path
}
func (s *escapingTeardownFakeScope) Members() ([]int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.killed {
		return nil, nil
	}
	out := append([]int(nil), s.members...)
	if s.escapedPID != 0 {
		out = append(out, s.escapedPID)
	}
	return out, nil
}
func (s *escapingTeardownFakeScope) Empty() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.killed {
		return len(s.members) == 0, nil
	}
	return len(s.members) == 0 && s.escapedPID == 0, nil
}
func (s *escapingTeardownFakeScope) Kill() error {
	s.mu.Lock()
	s.killed = true
	s.mu.Unlock()
	return s.confineFakeScope.Kill()
}

// verifies: AIRA-225 -- escaped scopes NEVER call reportPeak (confine_peak_history)
// even on exit 0 or OOM, while they DO call reportRun (confine_runs) with
// scope_integrity = "descendant-escaped".
func TestEscapedScopeNeverReportsPeakButRecordsConfineRun(t *testing.T) {
	mount, err := UnifiedCgroupMount()
	if err != nil {
		t.Skip(err)
	}
	current, err := CurrentCgroupPath(mount)
	if err != nil {
		t.Skip(err)
	}
	baseScope := &escapingTeardownFakeScope{
		path: filepath.Join(current, "not-the-current-scope"),
	}
	deps := confineUnitDeps(&baseScope.confineFakeScope)
	deps.newBackend = func(string) ScopeBackend { return confineFakeBackend{scope: baseScope} }
	deps.repoIdentity = func() (string, string, bool) { return "0123456789abcdef", "", true }
	origStart := deps.start
	deps.start = func(command *confineCommand) error {
		if err := origStart(command); err != nil {
			return err
		}
		// Inject os.Getpid() (alive outside baseScope.Reference()) so monitor/teardown
		// witnesses a genuine foreign-cgroup escape!
		baseScope.mu.Lock()
		baseScope.escapedPID = os.Getpid()
		baseScope.mu.Unlock()
		return nil
	}
	deps.readUsage = func(string) cgroupUsage {
		return cgroupUsage{
			PeakRSS: int64ptr(64 << 20),
			OOMKill: int64ptr(1), OOMKillLocal: int64ptr(1), OOMGroupKillLocal: int64ptr(0),
		}
	}
	peakCalls := 0
	deps.reportPeak = func(context.Context, ConfineRequest, ConfinePeakReport) error {
		peakCalls++
		return nil
	}
	var gotRun ConfineRunReport
	runCalls := 0
	deps.reportRun = func(_ context.Context, _ ConfineRequest, r ConfineRunReport) error {
		runCalls++
		gotRun = r
		return nil
	}
	res, err := confineWithDeps(context.Background(), ConfineRequest{
		Slice: "finite.slice", Argv: []string{"/bin/true"}, SelfPath: os.Args[0],
		Stderr: io.Discard, Stdout: io.Discard,
	}, deps)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status.ScopeIntegrity != ScopeDescendantEscaped {
		t.Fatalf("ScopeIntegrity = %q, want %q", res.Status.ScopeIntegrity, ScopeDescendantEscaped)
	}
	if peakCalls != 0 {
		t.Fatalf("escaped scope called reportPeak %d times, want 0 (AIRA-225)", peakCalls)
	}
	if runCalls != 1 || gotRun.ScopeIntegrity != string(ScopeDescendantEscaped) {
		t.Fatalf("runCalls=%d gotRun=%+v, want 1 call with descendant-escaped", runCalls, gotRun)
	}
}

func TestConfineQuietSuppressesCleanTrailerOnly(t *testing.T) {
	t.Run("clean exit 0 suppresses trailer and over-reserve hint", func(t *testing.T) {
		scope := &confineFakeScope{}
		deps := confineUnitDeps(scope)
		deps.repoIdentity = func() (string, string, bool) { return "none", "", true }
		deps.writeScopeMemoryCap = func(Scope, int64, int64, bool) error { return nil }
		deps.admit = func(_ context.Context, _ string, _ ConfineRequest, reserve int64) (admissionResult, error) {
			return admissionResult{state: "immediate", reserve: reserve, basis: "pinned:client"}, nil
		}
		deps.readUsage = func(string) cgroupUsage {
			return cgroupUsage{PeakRSS: int64ptr(64 << 20), OOMKill: int64ptr(0), OOMKillLocal: int64ptr(0), OOMGroupKillLocal: int64ptr(0)}
		}
		deps.reportPeak = func(context.Context, ConfineRequest, ConfinePeakReport) error { return nil }
		var stderr bytes.Buffer
		res, err := confineWithDeps(context.Background(), ConfineRequest{
			Slice: "finite.slice", Argv: []string{"/bin/true"}, SelfPath: os.Args[0],
			MemoryReserve: 4 << 30, MemoryReservePinned: true, Quiet: true,
			Stderr: &stderr, Stdout: io.Discard,
		}, deps)
		if err != nil || res.Exit != 0 {
			t.Fatalf("res=%+v err=%v", res, err)
		}
		if stderr.String() != "" {
			t.Fatalf("clean --quiet leaked stderr: %q", stderr.String())
		}
	})

	t.Run("non-zero exit keeps trailer even with --quiet", func(t *testing.T) {
		scope := &confineFakeScope{}
		deps := confineUnitDeps(scope)
		deps.repoIdentity = func() (string, string, bool) { return "none", "", true }
		deps.readUsage = func(string) cgroupUsage {
			return cgroupUsage{PeakRSS: int64ptr(64 << 20), OOMKill: int64ptr(0), OOMKillLocal: int64ptr(0), OOMGroupKillLocal: int64ptr(0)}
		}
		deps.reportPeak = func(context.Context, ConfineRequest, ConfinePeakReport) error { return nil }
		var stderr bytes.Buffer
		res, err := confineWithDeps(context.Background(), ConfineRequest{
			Slice: "finite.slice", Argv: []string{"/bin/false"}, SelfPath: os.Args[0],
			Quiet: true, Stderr: &stderr, Stdout: io.Discard,
		}, deps)
		if err != nil || res.Exit == 0 {
			t.Fatalf("res=%+v err=%v", res, err)
		}
		if !strings.Contains(stderr.String(), "confine:") {
			t.Fatalf("non-zero exit with --quiet suppressed trailer: %q", stderr.String())
		}
	})
}

func TestShimAndNeverRanReportConfineRuns(t *testing.T) {
	deps := shimUnitDeps()
	deps.repoIdentity = func() (string, string, bool) { return "none", "", true }
	var gotAdvisory ConfineRunReport
	deps.reportRun = func(_ context.Context, _ ConfineRequest, r ConfineRunReport) error {
		gotAdvisory = r
		return nil
	}
	res, err := confineWithDeps(context.Background(), ConfineRequest{
		Argv: []string{"/bin/true"}, SelfPath: os.Args[0],
		Env:    append(os.Environ(), "AIRA_TICKET=AIRA-383", "AIRA_PHASE=build"),
		Stderr: io.Discard, Stdout: io.Discard,
	}, deps)
	if err != nil || res.Exit != 0 {
		t.Fatalf("shim res=%+v err=%v", res, err)
	}
	if gotAdvisory.Containment != "advisory" || gotAdvisory.TicketID != "AIRA-383" || gotAdvisory.Phase != "build" || gotAdvisory.RusageMaxRSSBytes == nil {
		t.Fatalf("shim run report = %+v", gotAdvisory)
	}

	rejectDeps := shimUnitDeps()
	rejectDeps.repoIdentity = func() (string, string, bool) { return "none", "", true }
	rejectDeps.admit = func(context.Context, string, ConfineRequest, int64) (admissionResult, error) {
		return admissionResult{state: "cancelled", basis: "reject:cancelled"}, errors.New("U_ADMIT_CANCELLED: cancelled")
	}
	var gotRejected ConfineRunReport
	rejectDeps.reportRun = func(_ context.Context, _ ConfineRequest, r ConfineRunReport) error {
		gotRejected = r
		return nil
	}
	_, err = confineWithDeps(context.Background(), ConfineRequest{
		Argv: []string{"/bin/true"}, SelfPath: os.Args[0], Stderr: io.Discard, Stdout: io.Discard,
	}, rejectDeps)
	if err == nil {
		t.Fatal("expected rejection error")
	}
	if gotRejected.Containment != "none" || gotRejected.StartedAtMS != 0 || gotRejected.AdmitOutcome != "cancelled" || gotRejected.ExitCode != 3 {
		t.Fatalf("rejected run report = %+v", gotRejected)
	}
}
