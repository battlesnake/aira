package daemon

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/runner"
)

func runAdmitRoundTrip(t *testing.T, server *Server, args map[string]any) (admitFrame, func()) {
	t.Helper()
	serverConn, clientConn := net.Pipe()
	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer serverConn.Close()
		server.admitConnection(serverConn, args)
	}()
	var hdr [4]byte
	if _, err := io.ReadFull(clientConn, hdr[:]); err != nil {
		clientConn.Close()
		<-done
		t.Fatalf("read admit frame header: %v", err)
	}
	payload := make([]byte, binary.BigEndian.Uint32(hdr[:]))
	if _, err := io.ReadFull(clientConn, payload); err != nil {
		clientConn.Close()
		<-done
		t.Fatalf("read admit frame payload: %v", err)
	}
	var reply admitFrame
	if err := json.Unmarshal(payload, &reply); err != nil {
		clientConn.Close()
		<-done
		t.Fatalf("decode admit reply: %v", err)
	}
	release := func() {
		_ = clientConn.Close()
		<-done
	}
	return reply, release
}

type admitFrame struct {
	OK    bool            `json:"ok"`
	Code  string          `json:"code"`
	Error string          `json:"error"`
	Data  json.RawMessage `json:"data"`
}

// verifies: AIRA-386 §5.1 — resolveAdmitCPU supports pinned --cpus 0..N, checks
// request.cpu > s.cpuCeiling() AFTER resolveAdmitCPU, auto-sizes I/O-wait jobs
// (CPUSampleCount >= 3 && P80WallMS >= 5000 && P80AvgCores < 0.10, including 0.0)
// to cpu=0, auto-sizes compute jobs to clamp(round(P80AvgCores), 1, cpuCores),
// defaults <3 samples to 1, and reads PeakRSSStats at most once per admitConnection.
func TestAIRA386ResolveAdmitCPUPinnedIOWaitAndAutoSizing(t *testing.T) {
	now := time.Unix(386100, 0)
	const numCores = 4 // cpuCeiling = 8
	server := cpuLedgerServer(&now, numCores)
	server.admitResolveSlice = func(string) (string, bool, string) {
		return "/slice", true, ""
	}
	evalStop := make(chan struct{})
	defer close(evalStop)
	// Start background evaluator via enqueue or drive queue via server's normal queue creation.
	var statsReads atomic.Int32
	var currentStats runner.PeakRSSStats
	server.admitPeakHistory = func(context.Context, string) (runner.PeakRSSStats, error) {
		statsReads.Add(1)
		return currentStats, nil
	}

	// 1. Pinned --cpus 0 -> granted Cpu == 0, and single stats read (only for unpinned RAM).
	statsReads.Store(0)
	currentStats = runner.PeakRSSStats{TotalCount: 5, SampleCount: 5, CPUSampleCount: 5, P80WallMS: 8000, P80AvgCores: 3.8}
	scope0 := queuedTestID("io-pin", 9601)
	reply, release := runAdmitRoundTrip(t, server, map[string]any{
		"slice":      runner.DefaultConfineSlice,
		"reserve":    int64(64 << 20),
		"cpu":        int64(0),
		"cpu_pinned": true,
		"signature":  "sig-pinned-zero",
		"scope_id":   scope0,
		"name":       "io-pin",
		"owner":      "session-a",
	})
	if !reply.OK {
		release()
		t.Fatalf("pinned --cpus 0 rejected: %+v", reply)
	}
	var grant0 AdmitResponse
	if err := json.Unmarshal(reply.Data, &grant0); err != nil {
		release()
		t.Fatalf("unmarshal grant0: %v", err)
	}
	if grant0.Cpu != 0 {
		release()
		t.Fatalf("pinned --cpus 0 granted Cpu=%d, want 0", grant0.Cpu)
	}
	if got := statsReads.Load(); got != 1 {
		release()
		t.Fatalf("statsReads=%d, want 1 single lookup", got)
	}
	release()

	// 2. Pinned --cpus 9 (> cpuCeiling=8) -> E_ADMIT_TOO_LARGE with Basis "reject:cpu-too-large".
	scopeTooBig := queuedTestID("cpu-big", 9602)
	replyBig, releaseBig := runAdmitRoundTrip(t, server, map[string]any{
		"slice":      runner.DefaultConfineSlice,
		"reserve":    int64(64 << 20),
		"pinned":     true,
		"cpu":        int64(9),
		"cpu_pinned": true,
		"signature":  "sig-pinned-9",
		"scope_id":   scopeTooBig,
		"name":       "cpu-big",
		"owner":      "session-a",
	})
	defer releaseBig()
	if replyBig.OK || replyBig.Code != CodeAdmitTooLarge {
		t.Fatalf("expected E_ADMIT_TOO_LARGE for --cpus 9 on 8-slot ceiling, got %+v", replyBig)
	}
	var rej admitRejection
	if err := json.Unmarshal(replyBig.Data, &rej); err != nil || rej.Basis != "reject:cpu-too-large" || rej.Required != 9 || rej.Ceiling != 8 {
		t.Fatalf("unexpected cpu rejection payload: %+v (err=%v)", rej, err)
	}

	// 3. Unpinned I/O-wait with P80AvgCores == 0.0 -> cpu = 0 (and fits even when all 8 CPU slots are full!).
	statsReads.Store(0)
	currentStats = runner.PeakRSSStats{
		TotalCount:     4,
		SampleCount:    4,
		CPUSampleCount: 4,
		P80WallMS:      6000,
		P80AvgCores:    0.0,
	}
	// Hold all 8 CPU slots first using a pinned 8-slot job!
	scopeFull := queuedTestID("cpu-full", 9603)
	replyFull, releaseFull := runAdmitRoundTrip(t, server, map[string]any{
		"slice":      runner.DefaultConfineSlice,
		"reserve":    int64(64 << 20),
		"pinned":     true,
		"cpu":        int64(8),
		"cpu_pinned": true,
		"signature":  "sig-hold-8",
		"scope_id":   scopeFull,
		"name":       "cpu-full",
		"owner":      "session-a",
	})
	if !replyFull.OK {
		releaseFull()
		t.Fatalf("hold 8 CPU slots failed: %+v", replyFull)
	}
	// Now launch an unpinned I/O-wait job (client sends default cpu: 1, cpu_pinned: false):
	// resolveAdmitCPU turns it into cpu = 0, so it grants IMMEDIATELY despite 8/8 CPU slots held!
	scopeIOWait := queuedTestID("io-auto", 9604)
	replyIO, releaseIO := runAdmitRoundTrip(t, server, map[string]any{
		"slice":     runner.DefaultConfineSlice,
		"reserve":   int64(64 << 20),
		"cpu":       int64(1),
		"signature": "sig-io-zero",
		"scope_id":  scopeIOWait,
		"name":      "io-auto",
		"owner":     "session-a",
	})
	if !replyIO.OK {
		releaseIO()
		releaseFull()
		t.Fatalf("I/O-wait job (P80AvgCores=0.0) must resolve to cpu=0 and pass full CPU ledger: %+v", replyIO)
	}
	var grantIO AdmitResponse
	_ = json.Unmarshal(replyIO.Data, &grantIO)
	if grantIO.Cpu != 0 {
		releaseIO()
		releaseFull()
		t.Fatalf("I/O-wait grant Cpu=%d, want 0", grantIO.Cpu)
	}
	if got := statsReads.Load(); got != 1 {
		releaseIO()
		releaseFull()
		t.Fatalf("I/O-wait statsReads=%d, want 1", got)
	}
	releaseIO()
	releaseFull()

	// 4. Unpinned compute job: P80AvgCores = 2.7 -> round = 3; P80AvgCores = 9.2 -> clamped to numCores = 4; <3 samples -> 1.
	for i, tc := range []struct {
		stats   runner.PeakRSSStats
		wantCPU int64
	}{
		{runner.PeakRSSStats{TotalCount: 4, SampleCount: 4, CPUSampleCount: 4, P80WallMS: 8000, P80AvgCores: 0.05}, 0},
		{runner.PeakRSSStats{TotalCount: 4, SampleCount: 4, CPUSampleCount: 4, P80WallMS: 3000, P80AvgCores: 0.05}, 1}, // < 5000ms -> not io-wait -> clamp(0, 1, 4) = 1
		{runner.PeakRSSStats{TotalCount: 4, SampleCount: 4, CPUSampleCount: 4, P80WallMS: 8000, P80AvgCores: 2.7}, 3},
		{runner.PeakRSSStats{TotalCount: 4, SampleCount: 4, CPUSampleCount: 4, P80WallMS: 8000, P80AvgCores: 9.2}, 4}, // clamped to numCores=4
		{runner.PeakRSSStats{TotalCount: 2, SampleCount: 2, CPUSampleCount: 2, P80WallMS: 8000, P80AvgCores: 3.9}, 1}, // < 3 CPU samples -> 1
	} {
		currentStats = tc.stats
		sc := queuedTestID("auto-cpu", 9610+i)
		rep, rel := runAdmitRoundTrip(t, server, map[string]any{
			"slice":     runner.DefaultConfineSlice,
			"reserve":   int64(64 << 20),
			"cpu":       int64(1),
			"signature": "sig-compute",
			"scope_id":  sc,
			"name":      "auto-cpu",
			"owner":     "session-a",
		})
		if !rep.OK {
			rel()
			t.Fatalf("case %d failed: %+v", i, rep)
		}
		var g AdmitResponse
		_ = json.Unmarshal(rep.Data, &g)
		rel()
		if g.Cpu != tc.wantCPU {
			t.Fatalf("case %d (stats=%+v): Cpu=%d, want %d", i, tc.stats, g.Cpu, tc.wantCPU)
		}
	}
}

// verifies: AIRA-386 §5.3 — readShimCPUCores / probeShimCPUCores walks ancestor
// cgroup v2 cpu.max files (fractional ceil, "max" skip, tighter parent over looser
// child), falls back to cgroup v1 cpu.cfs_quota_us/cpu.cfs_period_us, combines via
// min with sched_getaffinity and NumCPU, clamps >= 1, and drives cpuCeiling() in ci-shim mode.
func TestAIRA386ShimCPUCoresAncestorsFractionalV1AndAffinity(t *testing.T) {
	t.Parallel()

	// 1. Fractional cpu.max (150000/100000 -> ceil 2; 50000/100000 -> ceil 1) & multi-level tighter parent.
	v2Root := t.TempDir()
	parentDir := filepath.Join(v2Root, "kubepods.slice", "pod123")
	childDir := filepath.Join(parentDir, "container")
	if err := os.MkdirAll(childDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v2Root, "cpu.max"), []byte("max 100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Parent restricts pod to 1.5 cores -> ceil = 2; child says 6 cores -> ancestor walk must pick 2!
	if err := os.WriteFile(filepath.Join(parentDir, "cpu.max"), []byte("150000 100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childDir, "cpu.max"), []byte("600000 100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	procCgroup := filepath.Join(t.TempDir(), "cgroup")
	if err := os.WriteFile(procCgroup, []byte("0::/kubepods.slice/pod123/container\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := probeShimCPUCores(v2Root, nil, "", procCgroup, func() (int, bool) { return 8, true }, 16)
	if got != 2 {
		t.Fatalf("multi-level v2 fractional cpu.max cores=%d, want 2", got)
	}

	// Sub-1-core quota (50000 100000 = 0.5 core) clamps to 1.
	if err := os.WriteFile(filepath.Join(childDir, "cpu.max"), []byte("50000 100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if gotSub := probeShimCPUCores(v2Root, nil, childDir, procCgroup, func() (int, bool) { return 8, true }, 16); gotSub != 1 {
		t.Fatalf("sub-1-core cpu.max cores=%d, want 1", gotSub)
	}

	// Affinity tighter than cgroup quota wins via min.
	if err := os.WriteFile(filepath.Join(parentDir, "cpu.max"), []byte("800000 100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childDir, "cpu.max"), []byte("max 100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if gotAff := probeShimCPUCores(v2Root, nil, childDir, procCgroup, func() (int, bool) { return 3, true }, 16); gotAff != 3 {
		t.Fatalf("affinity min cores=%d, want 3", gotAff)
	}

	// 2. Cgroup v1 fallback when no finite v2 cpu.max exists.
	v1Root := t.TempDir()
	v1Leaf := filepath.Join(v1Root, "docker", "ctr1")
	if err := os.MkdirAll(v1Leaf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v1Leaf, "cpu.cfs_quota_us"), []byte("250000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v1Leaf, "cpu.cfs_period_us"), []byte("100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	procV1 := filepath.Join(t.TempDir(), "cgroup-v1")
	if err := os.WriteFile(procV1, []byte("4:cpu,cpuacct:/docker/ctr1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if gotV1 := probeShimCPUCores(t.TempDir(), []string{v1Root}, "", procV1, func() (int, bool) { return 16, true }, 16); gotV1 != 3 {
		t.Fatalf("cgroup v1 250000/100000 cores=%d, want 3", gotV1)
	}

	// 3. Two-stage cgroup v2 probe: stale build-time containerCgroupPath ("max 100000" or missing)
	// combined with live /proc/self/cgroup 2-core cpu.max -> picks live 2-core bound!
	staleBuildDir := filepath.Join(v2Root, "stale-build-cgroup")
	if err := os.MkdirAll(staleBuildDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleBuildDir, "cpu.max"), []byte("max 100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childDir, "cpu.max"), []byte("200000 100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if gotTwoStage := probeShimCPUCores(v2Root, nil, staleBuildDir, procCgroup, func() (int, bool) { return 16, true }, 16); gotTwoStage != 2 {
		t.Fatalf("two-stage stale containerCgroupPath + live procCgroup cores=%d, want 2", gotTwoStage)
	}
	if gotMissingStale := probeShimCPUCores(v2Root, nil, filepath.Join(v2Root, "nonexistent"), procCgroup, func() (int, bool) { return 16, true }, 16); gotMissingStale != 2 {
		t.Fatalf("missing containerCgroupPath + live procCgroup cores=%d, want 2", gotMissingStale)
	}

	// 4. Sanitize ".." in /proc/self/cgroup relative paths AND skip v1Root when v1Rel is empty!
	outsideEscape := filepath.Join(filepath.Dir(v2Root), "cpu.max")
	_ = os.Remove(outsideEscape)
	procEscape := filepath.Join(t.TempDir(), "cgroup-escape")
	if err := os.WriteFile(procEscape, []byte("0::/../../../../kubepods.slice/pod123/container\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v1RootPoison := t.TempDir()
	if err := os.WriteFile(filepath.Join(v1RootPoison, "cpu.cfs_quota_us"), []byte("100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v1RootPoison, "cpu.cfs_period_us"), []byte("100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// With procEscape having no v1 cpu line (v1Rel == ""), v1RootPoison (1 core) MUST NOT be probed!
	if gotSanitized := probeShimCPUCores(v2Root, []string{v1RootPoison}, "", procEscape, func() (int, bool) { return 16, true }, 16); gotSanitized != 2 {
		t.Fatalf("sanitized v2Rel with empty v1Rel cores=%d, want 2 (v1RootPoison must be skipped)", gotSanitized)
	}

	// 5. Server in ci-shim mode routes cpuCoreCounter() -> readShimCPUCores -> cpuCeiling().
	shimSrv := NewServer(Paths{})
	shimSrv.confineMode = runner.ConfineModeShim
	shimSrv.shimBudget = shimBudget{Bytes: 8 << 30, Source: runner.ShimBudgetSourceCgroupMemoryMax, CgroupPath: childDir}
	if cores := shimSrv.cpuCoreCounter()(); cores < 1 || cores > 2 {
		t.Fatalf("shimSrv.cpuCoreCounter()()=%d, want in [1..2] bounded by childDir cpu.max=2", cores)
	}
}
