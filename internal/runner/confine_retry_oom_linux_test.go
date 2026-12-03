//go:build linux

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func retryOOMTestDeps(t *testing.T, onUsage func(attempt int) cgroupUsage, onPeak func(attempt int, report ConfinePeakReport) error) (confineDeps, *[]string, *[]ConfineRunReport) {
	t.Helper()
	var mu sync.Mutex
	var scopes []string
	var reports []ConfineRunReport
	attempt := 0

	scope := &deadlineConfineScope{}
	deps := deadlineConfineDeps(t, scope)
	deps.resolveMode = func() string { return ConfineModeReal }
	deps.writeScopeMemoryCap = func(Scope, int64, int64, bool) error { return nil }
	deps.admit = func(_ context.Context, _ string, req ConfineRequest, reserve int64) (admissionResult, error) {
		mu.Lock()
		attempt++
		cur := attempt
		scopes = append(scopes, req.ScopeID)
		mu.Unlock()
		granted := int64(256 << 20)
		if cur > 1 {
			granted = 512 << 20
		}
		if req.MemoryReservePinned && reserve > 0 {
			granted = reserve
		}
		return admissionResult{
			state:   "immediate",
			reserve: granted,
			basis:   "estimate:max",
			release: io.NopCloser(nil),
		}, nil
	}
	deps.readUsage = func(string) cgroupUsage {
		mu.Lock()
		cur := attempt
		mu.Unlock()
		return onUsage(cur)
	}
	deps.reportPeak = func(_ context.Context, _ ConfineRequest, rep ConfinePeakReport) error {
		mu.Lock()
		cur := attempt
		mu.Unlock()
		if onPeak != nil {
			return onPeak(cur, rep)
		}
		return nil
	}
	deps.reportRun = func(_ context.Context, _ ConfineRequest, rep ConfineRunReport) error {
		mu.Lock()
		reports = append(reports, rep)
		mu.Unlock()
		return nil
	}
	return deps, &scopes, &reports
}

func oomUsage(peak int64) cgroupUsage {
	oom := int64(1)
	return cgroupUsage{
		PeakRSS:      &peak,
		OOMKill:      &oom,
		OOMKillLocal: &oom,
	}
}

func TestRetryOnOOMRetriesOnceUnderAutoDaemonReserveWhenEligible(t *testing.T) {
	deps, scopes, reports := retryOOMTestDeps(t,
		func(attempt int) cgroupUsage {
			if attempt == 1 {
				return oomUsage(256 << 20)
			}
			peak := int64(300 << 20)
			return cgroupUsage{PeakRSS: &peak}
		},
		nil,
	)
	marker := filepath.Join(t.TempDir(), "attempt1.marker")
	var stderr bytes.Buffer
	res, err := confineWithDeps(context.Background(), ConfineRequest{
		Name: "oom-retry", Owner: "s1", Slice: "/fake/finite.slice",
		Argv:       []string{"/bin/sh", "-c", "if [ ! -f '" + marker + "' ]; then : > '" + marker + "'; kill -9 $$; fi"},
		RetryOnOOM: true, Stderr: &stderr,
	}, deps)
	if err != nil {
		t.Fatalf("confineWithDeps err=%v", err)
	}
	if len(*scopes) != 2 {
		t.Fatalf("attempts=%d (%v), want exactly 2 attempts", len(*scopes), *scopes)
	}
	if (*scopes)[0] == (*scopes)[1] {
		t.Fatalf("retry reused the same scope ID %q; must mint a fresh scope ID", (*scopes)[0])
	}
	if res.Status.RetryCount != 1 {
		t.Fatalf("RetryCount=%d, want 1", res.Status.RetryCount)
	}
	if res.Status.TerminatedBy != ConfineTerminatedNormal {
		t.Fatalf("TerminatedBy=%q, want normal", res.Status.TerminatedBy)
	}
	if !strings.Contains(stderr.String(), "aira confine: attempt 1 OOM-killed under auto cap (256M); OOM recorded, retrying once with escalated cap...") {
		t.Fatalf("missing explicit retry notice in stderr:\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "retried-after-oom=1") {
		t.Fatalf("missing retried-after-oom=1 in trailer:\n%s", stderr.String())
	}
	if len(*reports) != 2 || !(*reports)[0].OOMKilled || (*reports)[1].OOMKilled {
		t.Fatalf("expected 2 run reports (attempt 1 OOM, attempt 2 clean), got %+v", *reports)
	}
}

func TestRetryOnOOMNeverRetriesMoreThanOnce(t *testing.T) {
	deps, scopes, _ := retryOOMTestDeps(t,
		func(int) cgroupUsage { return oomUsage(256 << 20) },
		nil,
	)
	var stderr bytes.Buffer
	res, err := confineWithDeps(context.Background(), ConfineRequest{
		Name: "oom-twice", Owner: "s1", Slice: "/fake/finite.slice",
		Argv: []string{"/bin/sh", "-c", "kill -9 $$"}, RetryOnOOM: true, Stderr: &stderr,
	}, deps)
	if err != nil {
		t.Fatalf("confineWithDeps err=%v", err)
	}
	if len(*scopes) != 2 {
		t.Fatalf("attempts=%d, must never retry more than once", len(*scopes))
	}
	if res.Status.RetryCount != 1 || res.Status.TerminatedBy != ConfineTerminatedOOM {
		t.Fatalf("status=%+v, want RetryCount=1 and TerminatedBy=oom", res.Status)
	}
	if !strings.Contains(stderr.String(), "retried-after-oom=1") {
		t.Fatalf("missing retried-after-oom=1 on failed retry trailer:\n%s", stderr.String())
	}
}

func TestRetryOnOOMRefusesRetryWhenAnyEligibilityConditionFails(t *testing.T) {
	t.Run("default-off", func(t *testing.T) {
		deps, scopes, _ := retryOOMTestDeps(t, func(int) cgroupUsage { return oomUsage(256 << 20) }, nil)
		var stderr bytes.Buffer
		res, err := confineWithDeps(context.Background(), ConfineRequest{
			Name: "no-opt-in", Owner: "s1", Slice: "/fake/finite.slice",
			Argv: []string{"/bin/sh", "-c", "kill -9 $$"}, RetryOnOOM: false, Stderr: &stderr,
		}, deps)
		if err != nil || len(*scopes) != 1 || res.Status.RetryCount != 0 || res.Status.TerminatedBy != ConfineTerminatedOOM {
			t.Fatalf("err=%v scopes=%v retry=%d terminated=%q", err, *scopes, res.Status.RetryCount, res.Status.TerminatedBy)
		}
		if strings.Contains(stderr.String(), "retried-after-oom=") {
			t.Fatalf("unexpected retry trailer: %s", stderr.String())
		}
	})

	t.Run("operator-memory-reserve-pin", func(t *testing.T) {
		deps, scopes, _ := retryOOMTestDeps(t, func(int) cgroupUsage { return oomUsage(256 << 20) }, nil)
		res, err := confineWithDeps(context.Background(), ConfineRequest{
			Name: "pinned-reserve", Owner: "s1", Slice: "/fake/finite.slice",
			MemoryReserve: 256 << 20, MemoryReservePinned: true,
			Argv: []string{"/bin/sh", "-c", "kill -9 $$"}, RetryOnOOM: true, Stderr: &bytes.Buffer{},
		}, deps)
		if err != nil || len(*scopes) != 1 || res.Status.ScopeMemoryCapSource != ConfineCapSourceMemoryReserve || res.Status.TerminatedBy != ConfineTerminatedOOM {
			t.Fatalf("pinned --memory-reserve must not retry: err=%v scopes=%v capSource=%q terminated=%q", err, *scopes, res.Status.ScopeMemoryCapSource, res.Status.TerminatedBy)
		}
	})

	t.Run("operator-memory-max-pin", func(t *testing.T) {
		deps, scopes, _ := retryOOMTestDeps(t, func(int) cgroupUsage { return oomUsage(256 << 20) }, nil)
		res, err := confineWithDeps(context.Background(), ConfineRequest{
			Name: "pinned-max", Owner: "s1", Slice: "/fake/finite.slice",
			ScopeMemoryMax: 256 << 20,
			Argv:           []string{"/bin/sh", "-c", "kill -9 $$"}, RetryOnOOM: true, Stderr: &bytes.Buffer{},
		}, deps)
		if err != nil || len(*scopes) != 1 || res.Status.ScopeMemoryCapSource != ConfineCapSourceMemoryMax || res.Status.TerminatedBy != ConfineTerminatedOOM {
			t.Fatalf("pinned --memory-max must not retry: err=%v scopes=%v capSource=%q terminated=%q", err, *scopes, res.Status.ScopeMemoryCapSource, res.Status.TerminatedBy)
		}
	})

	t.Run("peak-not-acknowledged", func(t *testing.T) {
		deps, scopes, _ := retryOOMTestDeps(t,
			func(int) cgroupUsage { return oomUsage(256 << 20) },
			func(int, ConfinePeakReport) error { return errors.New("daemon report failed") },
		)
		res, err := confineWithDeps(context.Background(), ConfineRequest{
			Name: "unack-peak", Owner: "s1", Slice: "/fake/finite.slice",
			Argv: []string{"/bin/sh", "-c", "kill -9 $$"}, RetryOnOOM: true, Stderr: &bytes.Buffer{},
		}, deps)
		if err != nil || len(*scopes) != 1 || res.Status.RetryCount != 0 || res.Status.TerminatedBy != ConfineTerminatedOOM {
			t.Fatalf("unacknowledged OOM peak must not retry: err=%v scopes=%v retry=%d terminated=%q", err, *scopes, res.Status.RetryCount, res.Status.TerminatedBy)
		}
	})

	t.Run("detached-preset-scope-id", func(t *testing.T) {
		deps, scopes, _ := retryOOMTestDeps(t, func(int) cgroupUsage { return oomUsage(256 << 20) }, nil)
		preset, err := MintConfineScopeID(ConfineRequest{Name: "detached", Owner: "s1"})
		if err != nil {
			t.Fatal(err)
		}
		res, err := confineWithDeps(context.Background(), ConfineRequest{
			Name: "detached", Owner: "s1", Slice: "/fake/finite.slice",
			presetScopeID: preset,
			Argv:          []string{"/bin/sh", "-c", "kill -9 $$"}, RetryOnOOM: true, Stderr: &bytes.Buffer{},
		}, deps)
		if err != nil || len(*scopes) != 1 || res.Status.RetryCount != 0 || res.Status.TerminatedBy != ConfineTerminatedOOM {
			t.Fatalf("detached run must not retry: err=%v scopes=%v retry=%d terminated=%q", err, *scopes, res.Status.RetryCount, res.Status.TerminatedBy)
		}
	})

	t.Run("wall-timeout-exhausted", func(t *testing.T) {
		deps, scopes, _ := retryOOMTestDeps(t, func(int) cgroupUsage { return oomUsage(256 << 20) }, nil)
		res, err := confineWithDeps(context.Background(), ConfineRequest{
			Name: "timeout-expired", Owner: "s1", Slice: "/fake/finite.slice",
			Timeout: 1 * time.Millisecond,
			Argv:    []string{"/bin/sh", "-c", "sleep 0.05; kill -9 $$"}, RetryOnOOM: true, Stderr: &bytes.Buffer{},
		}, deps)
		if err != nil || len(*scopes) != 1 || res.Status.RetryCount != 0 {
			t.Fatalf("expired wall timeout must not retry: err=%v scopes=%v retry=%d", err, *scopes, res.Status.RetryCount)
		}
	})

	t.Run("normal-exit-does-not-retry", func(t *testing.T) {
		peak := int64(64 << 20)
		deps, scopes, _ := retryOOMTestDeps(t, func(int) cgroupUsage { return cgroupUsage{PeakRSS: &peak} }, nil)
		res, err := confineWithDeps(context.Background(), ConfineRequest{
			Name: "clean-run", Owner: "s1", Slice: "/fake/finite.slice",
			Argv: []string{"true"}, RetryOnOOM: true, Stderr: &bytes.Buffer{},
		}, deps)
		if err != nil || len(*scopes) != 1 || res.Status.RetryCount != 0 {
			t.Fatalf("clean run must not retry: err=%v scopes=%v retry=%d", err, *scopes, res.Status.RetryCount)
		}
	})
}

func TestAllowServicesWithoutExclusiveRefusedInConfineWithDeps(t *testing.T) {
	_, err := confineWithDeps(context.Background(), ConfineRequest{
		Argv:          []string{"true"},
		AllowServices: true,
	}, confineDeps{})
	if err == nil || !strings.HasPrefix(err.Error(), "E_CONFINE_ARGUMENT_INVALID") {
		t.Fatalf("err=%v, want E_CONFINE_ARGUMENT_INVALID", err)
	}
}

func TestServiceAndAllowServicesWireAndExcludedServicesTrailer(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "admit.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	var seenArgs map[string]any
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		var req runnerAdmitRequestFrame
		if readErr := readRunnerAdmitFrame(conn, &req); readErr != nil {
			return
		}
		seenArgs = req.Request.Args
		grantData, _ := json.Marshal(runnerAdmitGrant{
			State:                     "waited",
			WaitedMS:                  2000,
			Reserve:                   64 << 20,
			Cpu:                       0,
			Basis:                     "estimate:max",
			ExclusiveExcludedServices: 3,
		})
		_ = writeRunnerAdmitFrame(conn, runnerAdmitResponseFrame{OK: true, Code: "OK", Data: grantData})
		var drain [1]byte
		_, _ = conn.Read(drain[:])
	}()

	r := &Runner{memorySlice: "/sys/fs/cgroup/aira.slice", memoryReserve: 64 << 20, admitSocketPath: socket, clock: systemClock{}}
	res, err := r.admit(context.Background(), Request{
		Argv:          []string{"true"},
		Exclusive:     true,
		Service:       true,
		AllowServices: true,
	})
	if err != nil {
		t.Fatalf("admit err=%v", err)
	}
	res.releaseAdmission()
	<-accepted

	if seenArgs["service"] != true || seenArgs["allow_services"] != true {
		t.Fatalf("expected service & allow_services on wire, got %#v", seenArgs)
	}
	if seenArgs["cpu"] != float64(0) {
		t.Fatalf("expected cpu=0 for --service without --cpus, got %#v", seenArgs["cpu"])
	}
	if res.exclusiveExcludedServices != 3 {
		t.Fatalf("exclusiveExcludedServices=%d, want 3", res.exclusiveExcludedServices)
	}

	// Trailer rendering: >0 surfaces exclusive=held(services-excluded=3) without duplicate exclusive=granted; 0 keeps exclusive=granted.
	excludedTrailer := formatConfineTrailerLine(ConfineStatus{
		Slice: "aira.slice", Exclusive: ConfineExclusiveGranted, ExclusiveExcludedServices: 3, TerminatedBy: ConfineTerminatedNormal,
	})
	if !strings.Contains(excludedTrailer, "exclusive=held(services-excluded=3)") || strings.Contains(excludedTrailer, "exclusive=granted") {
		t.Fatalf("excludedTrailer=%q", excludedTrailer)
	}
	plainExclusive := formatConfineTrailerLine(ConfineStatus{
		Slice: "aira.slice", Exclusive: ConfineExclusiveGranted, TerminatedBy: ConfineTerminatedNormal,
	})
	if !strings.Contains(plainExclusive, "exclusive=granted") || strings.Contains(plainExclusive, "services-excluded") {
		t.Fatalf("plainExclusive=%q", plainExclusive)
	}
}
