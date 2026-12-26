package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAutoResizeModeFromEnv(t *testing.T) {
	t.Setenv("AIRA_DAEMON_AUTO_RESIZE", "")
	if mode, err := autoResizeModeFromEnv(); err != nil || mode != autoResizeEnforce {
		t.Fatalf("default mode = %q, %v; want %q, nil", mode, err, autoResizeEnforce)
	}
	for _, want := range []autoResizeMode{autoResizeOff, autoResizeObserve, autoResizeEnforce} {
		t.Setenv("AIRA_DAEMON_AUTO_RESIZE", " "+string(want)+" ")
		if mode, err := autoResizeModeFromEnv(); err != nil || mode != want {
			t.Fatalf("mode(%q) = %q, %v; want %q, nil", want, mode, err, want)
		}
	}
	t.Setenv("AIRA_DAEMON_AUTO_RESIZE", "bogus")
	if _, err := autoResizeModeFromEnv(); err == nil || !strings.Contains(err.Error(), "E_CONFIG_INVALID") {
		t.Fatalf("invalid mode err = %v, want E_CONFIG_INVALID", err)
	}
}

func TestAutoResizeTwoPhaseLockDisciplineAndSignalOffLock(t *testing.T) {
	const gi = int64(1) << 30
	now := time.Unix(100000, 0)
	var current atomic.Int64
	server := admitTestServer(nil)
	server.admitNow = func() time.Time { return now }
	server.admitReadMemory = func(string) (int64, int64, int64, bool, string) {
		return current.Load(), 16 * gi, 0, true, ""
	}
	server.admitManualEvaluation = true

	// Running job booked at 8 GiB on a 16 GiB slice, granted 5m ago.
	running := heldLease(1, 8*gi)
	running.scopeID = "CONFINE-job-101-a"
	running.grantedAt = now.Add(-5 * time.Minute)
	running.cpu = 2

	// Queued job needing 10 GiB (cannot fit while running holds 8 GiB, fits once decayed).
	queued := queuedWaiter(2, 10*gi, now)
	queued.scopeID = "CONFINE-wait-102-a"
	queued.cpu = 1

	queue := queueOf(server, running, queued)
	registerAdmitQueue(server, queue)

	state := newAutoResizeState()
	// verifies: AIRA-421 test 13 — the observer's two reads are off-lock too.
	state.cpuWeight = &cpuWeightObserver{}
	observerReads := 0
	observerRead := func(string) (int64, bool) {
		observerReads++
		if !queue.mu.TryLock() {
			t.Error("queue.mu held during a cpu-weight observer read")
		} else {
			queue.mu.Unlock()
		}
		return 100, true
	}
	var logs []string
	deps := autoResizeDeps{
		resolveSlice:       func() (string, bool, string) { return "/slice", true, "" },
		snapshotCandidates: server.snapshotAutoResizeCandidates,
		readScopeAnon: func(dir string) (int64, bool) {
			// Prove queue.mu is NOT held during Phase 2 cgroup reads.
			if !queue.mu.TryLock() {
				t.Error("queue.mu held during Phase 2 readScopeAnon")
			} else {
				queue.mu.Unlock()
			}
			return 200 << 20, true
		},
		readScopeCPUUsec: func(dir string) (int64, bool) {
			if !queue.mu.TryLock() {
				t.Error("queue.mu held during Phase 2 readScopeCPUUsec")
			} else {
				queue.mu.Unlock()
			}
			return 1000, true
		},
		readScopeCPUWaitUsec: observerRead,
		readScopeCPUWeight:   observerRead,
		applyUpdates: func(slicePath string, mode autoResizeMode, samples []autoResizeSample, st *autoResizeState, ts time.Time) {
			server.applyAutoResizeUpdates(slicePath, mode, samples, st, ts, func(f string, args ...any) {
				logs = append(logs, fmt.Sprintf(f, args...))
			})
		},
		now:   func() time.Time { return now },
		logf:  func(f string, args ...any) { logs = append(logs, fmt.Sprintf(f, args...)) },
		sleep: watchdogSleep,
	}

	// Drain any existing kick first.
	select {
	case <-queue.kick:
	default:
	}

	evaluateAutoResize(autoResizeEnforce, &state, deps)

	if observerReads != 2 {
		t.Fatalf("observer reads = %d, want 2 for the one granted scope", observerReads)
	}
	if running.ledgerCharge() != 320<<20 {
		t.Fatalf("decayed charge = %d, want 320 MiB", running.ledgerCharge())
	}
	if running.reserve != 8*gi {
		t.Fatalf("pin reserve = %d, want unchanged 8 GiB", running.reserve)
	}
	if !running.autoResized {
		t.Fatal("autoResized = false, want true")
	}
	if queue.outstanding != 320<<20 {
		t.Fatalf("queue.outstanding = %d, want 320 MiB", queue.outstanding)
	}
	// Verify queue.signal() fired after unlock.
	select {
	case <-queue.kick:
	default:
		t.Fatal("expected queue.signal() kick after RAM decay")
	}
	// Now evaluate queue -> queued 10 GiB job fits and is granted.
	server.evaluateAdmitQueue(queue)
	waitAdmitGrant(t, queued)

	if len(logs) == 0 || !strings.Contains(logs[0], "aira daemon: auto-resize: ram-decay") {
		t.Fatalf("expected structured auto-resize log, got %v", logs)
	}
	snap := server.admitSliceSnapshotFor("/slice", "", nil)
	if !snap.scopeAutoResized[running.scopeID] {
		t.Fatalf("snapshot.scopeAutoResized = %v, want %s true", snap.scopeAutoResized, running.scopeID)
	}
}

func TestAutoResizeRAMDecayGuardsHysteresisObserveAndRebound(t *testing.T) {
	const mi = int64(1) << 20
	const gi = int64(1) << 30
	now := time.Unix(200000, 0)
	server := admitTestServer(nil)
	server.admitNow = func() time.Time { return now }

	// Scope 1: too young (age 2m < 3m) -> must NOT decay.
	young := heldLease(1, 4*gi)
	young.scopeID = "CONFINE-young-1-a"
	young.grantedAt = now.Add(-2 * time.Minute)
	// Scope 2: exclusive -> must NOT decay.
	excl := heldLease(2, 4*gi)
	excl.scopeID = "CONFINE-excl-2-a"
	excl.exclusive = true
	excl.grantedAt = now.Add(-5 * time.Minute)
	// Scope 3: worker -> must NOT decay.
	worker := heldLease(3, 4*gi)
	worker.scopeID = "CONFINE-aitest-w1-3-a"
	worker.grantedAt = now.Add(-5 * time.Minute)
	// Scope 4: sub-reservation -> must NOT decay.
	sub := heldLease(4, 4*gi)
	sub.scopeID = "CONFINE-sub-4-a"
	sub.parentScopeID = "CONFINE-parent-1-a"
	sub.grantedAt = now.Add(-5 * time.Minute)
	// Scope 5: hysteresis delta < 256M (old=512M, maxAnon=240M -> target=roundUp64M(324M)=384M, delta=128M < 256M) -> no decay.
	smallDelta := heldLease(5, 512*mi)
	smallDelta.scopeID = "CONFINE-smalldelta-5-a"
	smallDelta.grantedAt = now.Add(-5 * time.Minute)
	// Scope 6: hysteresis ratio > 85% (old=4G, maxAnon=2700M -> target=roundUp64M(3645M)=3648M > 3481M (85%)) -> no decay.
	smallRatio := heldLease(6, 4*gi)
	smallRatio.scopeID = "CONFINE-smallratio-6-a"
	smallRatio.grantedAt = now.Add(-5 * time.Minute)
	// Scope 7: eligible for decay (old=4G, anon=500M -> 500*1.35=675M -> roundUp64M=704M).
	eligible := heldLease(7, 4*gi)
	eligible.scopeID = "CONFINE-eligible-7-a"
	eligible.grantedAt = now.Add(-5 * time.Minute)

	queue := queueOf(server, young, excl, worker, sub, smallDelta, smallRatio, eligible)
	registerAdmitQueue(server, queue)

	anonByScope := map[string]int64{
		"CONFINE-young-1-a":      100 * mi,
		"CONFINE-excl-2-a":       100 * mi,
		"CONFINE-aitest-w1-3-a":  100 * mi,
		"CONFINE-sub-4-a":        100 * mi,
		"CONFINE-smalldelta-5-a": 240 * mi,
		"CONFINE-smallratio-6-a": 2700 * mi,
		"CONFINE-eligible-7-a":   500 * mi,
	}
	state := newAutoResizeState()
	var logs []string
	deps := autoResizeDeps{
		resolveSlice:       func() (string, bool, string) { return "/slice", true, "" },
		snapshotCandidates: server.snapshotAutoResizeCandidates,
		readScopeAnon: func(dir string) (int64, bool) {
			for id, val := range anonByScope {
				if strings.HasSuffix(dir, confineScopeDirName(id)) {
					return val, true
				}
			}
			return 0, false
		},
		readScopeCPUUsec: func(string) (int64, bool) { return 0, false },
		applyUpdates: func(slicePath string, mode autoResizeMode, samples []autoResizeSample, st *autoResizeState, ts time.Time) {
			server.applyAutoResizeUpdates(slicePath, mode, samples, st, ts, func(f string, args ...any) {
				logs = append(logs, fmt.Sprintf(f, args...))
			})
		},
		now:   func() time.Time { return now },
		logf:  func(f string, args ...any) { logs = append(logs, fmt.Sprintf(f, args...)) },
		sleep: watchdogSleep,
	}

	// Observe mode logs but MUST NOT mutate any waiter charge.
	evaluateAutoResize(autoResizeObserve, &state, deps)
	if eligible.ledgerCharge() != 4*gi || eligible.autoResized {
		t.Fatalf("observe mutated eligible: charge=%d autoResized=%v", eligible.ledgerCharge(), eligible.autoResized)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "(observe): would ram-decay") {
		t.Fatalf("observe logs = %v, want single eligible would ram-decay", logs)
	}

	// Enforce mode decays ONLY eligible.
	logs = nil
	evaluateAutoResize(autoResizeEnforce, &state, deps)
	for _, untouched := range []*admitWaiter{young, excl, worker, sub, smallDelta, smallRatio} {
		if untouched.autoResized || untouched.ledgerCharge() != untouched.reserve {
			t.Fatalf("untouched %s mutated: charge=%d reserve=%d autoResized=%v",
				untouched.scopeID, untouched.ledgerCharge(), untouched.reserve, untouched.autoResized)
		}
	}
	wantTarget := roundUp64M(500 * mi * 135 / 100) // 704 MiB
	if eligible.ledgerCharge() != wantTarget || !eligible.autoResized {
		t.Fatalf("eligible charge=%d autoResized=%v, want %d true", eligible.ledgerCharge(), eligible.autoResized, wantTarget)
	}

	// If liveAnon drops to 100 MiB, maxObservedAnon watermark (500 MiB) still guards decay target!
	anonByScope["CONFINE-eligible-7-a"] = 100 * mi
	now = now.Add(30 * time.Second)
	evaluateAutoResize(autoResizeEnforce, &state, deps)
	if eligible.ledgerCharge() != wantTarget {
		t.Fatalf("watermark violated: charge=%d, want %d", eligible.ledgerCharge(), wantTarget)
	}

	// RAM rebound (regret guard): liveAnon spikes to 2 GiB (> 704 MiB) -> rebounds to roundUp64M(2G * 1.35) = roundUp64M(2764.8M) = 2816 MiB.
	anonByScope["CONFINE-eligible-7-a"] = 2 * gi
	now = now.Add(30 * time.Second)
	evaluateAutoResize(autoResizeEnforce, &state, deps)
	wantRebound := roundUp64M(2 * gi * 135 / 100)
	if eligible.ledgerCharge() != wantRebound {
		t.Fatalf("rebound charge=%d, want %d", eligible.ledgerCharge(), wantRebound)
	}

	// RAM rebound capped at waiter.reserve: liveAnon spikes to 5 GiB (> 4 GiB pin) -> rebounds to 4 GiB (charge=0).
	anonByScope["CONFINE-eligible-7-a"] = 5 * gi
	now = now.Add(30 * time.Second)
	evaluateAutoResize(autoResizeEnforce, &state, deps)
	if eligible.ledgerCharge() != 4*gi || eligible.charge != 0 || eligible.reserve != 4*gi {
		t.Fatalf("capped rebound: ledgerCharge=%d charge=%d reserve=%d, want 4GiB / 0 / 4GiB",
			eligible.ledgerCharge(), eligible.charge, eligible.reserve)
	}
}

func TestAutoResizeIdleCPUDowngradeAndRebound(t *testing.T) {
	now := time.Unix(300000, 0)
	server := admitTestServer(nil)
	server.admitNow = func() time.Time { return now }

	idleJob := heldLease(1, 2<<30)
	idleJob.scopeID = "CONFINE-idlecpu-1-a"
	idleJob.grantedAt = now.Add(-3 * time.Minute)
	idleJob.cpu = 4

	exclJob := heldLease(2, 2<<30)
	exclJob.scopeID = "CONFINE-exclcpu-2-a"
	exclJob.grantedAt = now.Add(-5 * time.Minute)
	exclJob.cpu = 4
	exclJob.exclusive = true

	youngJob := heldLease(3, 2<<30)
	youngJob.scopeID = "CONFINE-youngcpu-3-a"
	youngJob.grantedAt = now
	youngJob.cpu = 4

	queue := queueOf(server, idleJob, exclJob, youngJob)
	registerAdmitQueue(server, queue)

	cpuUsec := map[string]int64{
		"CONFINE-idlecpu-1-a":  1_000_000,
		"CONFINE-exclcpu-2-a":  1_000_000,
		"CONFINE-youngcpu-3-a": 1_000_000,
	}
	state := newAutoResizeState()
	deps := autoResizeDeps{
		resolveSlice:       func() (string, bool, string) { return "/slice", true, "" },
		snapshotCandidates: server.snapshotAutoResizeCandidates,
		readScopeAnon:      func(string) (int64, bool) { return 0, false },
		readScopeCPUUsec: func(dir string) (int64, bool) {
			for id, val := range cpuUsec {
				if strings.HasSuffix(dir, confineScopeDirName(id)) {
					return val, true
				}
			}
			return 0, false
		},
		applyUpdates: func(slicePath string, mode autoResizeMode, samples []autoResizeSample, st *autoResizeState, ts time.Time) {
			server.applyAutoResizeUpdates(slicePath, mode, samples, st, ts, func(string, ...any) {})
		},
		now:   func() time.Time { return now },
		logf:  func(string, ...any) {},
		sleep: watchdogSleep,
	}

	// Pass 0: baseline sample at t=0.
	evaluateAutoResize(autoResizeEnforce, &state, deps)

	// Pass 1 (+30s): 0.01 cores (<0.05) -> starts idle window. Not downgraded yet.
	now = now.Add(30 * time.Second)
	for id := range cpuUsec {
		cpuUsec[id] += 300_000 // 0.3s over 30s = 0.01 cores
	}
	evaluateAutoResize(autoResizeEnforce, &state, deps)
	if idleJob.cpu != 4 {
		t.Fatalf("after 30s idle cpu=%d, want 4", idleJob.cpu)
	}

	// Pass 2 (+1m): burst 0.10 cores (>= 0.05) -> resets idle window!
	now = now.Add(30 * time.Second)
	cpuUsec["CONFINE-idlecpu-1-a"] += 3_000_000 // 3s / 30s = 0.10 cores
	evaluateAutoResize(autoResizeEnforce, &state, deps)

	// Pass 3..7: continuous <0.05 cores for 2m starting at Pass 3 (idleSince set at Pass 3, triggers at Pass 7 = +2m).
	// At Pass 5 (t0+2m30s), youngJob has idleFor=2m but age=2m30s (<3m) so it must stay at cpu=4.
	// At Pass 6 (t0+3m00s), youngJob reaches age=3m and downgrades; at Pass 7 (t0+3m30s), idleJob downgrades.
	for step := 0; step < 5; step++ {
		now = now.Add(30 * time.Second)
		for id := range cpuUsec {
			cpuUsec[id] += 100_000 // ~0.0033 cores
		}
		evaluateAutoResize(autoResizeEnforce, &state, deps)
		if step <= 2 && youngJob.cpu != 4 {
			t.Fatalf("step %d (age < 3m): youngJob.cpu=%d, want 4", step, youngJob.cpu)
		}
		if step < 4 && idleJob.cpu != 4 {
			t.Fatalf("step %d (<2m continuous idle): cpu=%d, want 4", step, idleJob.cpu)
		}
	}
	if idleJob.cpu != 0 || idleJob.baseCPU != 4 || queue.cpuOutstanding != 4 {
		t.Fatalf("after >=2m continuous idle: cpu=%d baseCPU=%d cpuOutstanding=%d, want 0, 4, 4",
			idleJob.cpu, idleJob.baseCPU, queue.cpuOutstanding)
	}
	if exclJob.cpu != 4 {
		t.Fatalf("excl=%d, exclusive job must never downgrade", exclJob.cpu)
	}

	// Moderate activity (0.15 cores < 0.25) -> stays at cpu=0.
	now = now.Add(30 * time.Second)
	cpuUsec["CONFINE-idlecpu-1-a"] += 4_500_000
	evaluateAutoResize(autoResizeEnforce, &state, deps)
	if idleJob.cpu != 0 {
		t.Fatalf("0.15 cores rebounded prematurely: cpu=%d", idleJob.cpu)
	}

	// Activity >= 0.25 cores -> rebounds to baseCPU=4!
	now = now.Add(30 * time.Second)
	cpuUsec["CONFINE-idlecpu-1-a"] += 9_000_000 // 0.30 cores
	evaluateAutoResize(autoResizeEnforce, &state, deps)
	if idleJob.cpu != 4 || queue.cpuOutstanding != 8 {
		t.Fatalf("CPU rebound failed: cpu=%d cpuOutstanding=%d, want 4, 8", idleJob.cpu, queue.cpuOutstanding)
	}
}

func TestReadScopeCPUUsageUsec(t *testing.T) {
	dir := t.TempDir()
	if _, ok := readScopeCPUUsageUsec(dir); ok {
		t.Fatal("missing cpu.stat read as ok")
	}
	if err := os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte("user_usec 10\nsystem_usec 20\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := readScopeCPUUsageUsec(dir); ok {
		t.Fatal("cpu.stat without usage_usec read as ok")
	}
	if err := os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte("usage_usec 987654\nuser_usec 10\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok := readScopeCPUUsageUsec(dir)
	if !ok || got != 987654 {
		t.Fatalf("readScopeCPUUsageUsec = %d, %v; want 987654, true", got, ok)
	}
}
