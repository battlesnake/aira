package daemon

import (
	"fmt"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/runner"
)

// AIRA-449. A lease admitted at 0 CPU slots because its history says idle books again
// when auto-resize measures it busy. Spec: docs/plans/2027-01-01-zero-slot-rebook.md.
// I1 slots booked never exceed the base; I2 a 0-slot lease re-books only on a measured
// reading; I3 a restart returns the admission state.

// idleHistory is three runs of 30 s wall at 0.01 cores: resolveAdmitCPU's idle rule.
var idleHistory = runner.PeakRSSStats{TotalCount: 3, CPUSampleCount: 3, WallSampleCount: 3, P80WallMS: 30_000, P80AvgCores: 0.01}

// rebookDeps is an auto-resize pass over server's queue with one fake cpu.stat counter
// per scope id.
func rebookDeps(server *Server, now *time.Time, usage map[string]int64) autoResizeDeps {
	return autoResizeDeps{
		resolveSlice:       func() (string, bool, string) { return "/slice", true, "" },
		snapshotCandidates: server.snapshotAutoResizeCandidates,
		readScopeAnon:      func(string) (int64, bool) { return 0, false },
		readScopeCPUUsec: func(dir string) (int64, bool) {
			for id, value := range usage {
				if strings.HasSuffix(dir, confineScopeDirName(id)) {
					return value, true
				}
			}
			return 0, false
		},
		applyUpdates: func(slicePath string, mode autoResizeMode, samples []autoResizeSample, state *autoResizeState, at time.Time) {
			server.applyAutoResizeUpdates(slicePath, mode, samples, state, at, func(string, ...any) {})
		},
		now:   func() time.Time { return *now },
		logf:  func(string, ...any) {},
		sleep: watchdogSleep,
	}
}

func leaseOf(t *testing.T, server *Server, scopeID string) *admitWaiter {
	t.Helper()
	server.admitRegistryMu.Lock()
	queue := server.admitQueue
	server.admitRegistryMu.Unlock()
	if queue == nil {
		t.Fatal("no admission queue")
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	lease := leaseByScopeIDLocked(queue, scopeID)
	if lease == nil {
		t.Fatalf("no lease %q", scopeID)
	}
	return lease
}

func leaseSlots(server *Server, lease *admitWaiter) (cpu, base, outstanding int64) {
	server.admitRegistryMu.Lock()
	queue := server.admitQueue
	server.admitRegistryMu.Unlock()
	queue.mu.Lock()
	defer queue.mu.Unlock()
	return lease.cpu, lease.baseCPU, queue.cpuOutstanding
}

// verifies: AIRA-449 I1, I2 — over a real connection, a job whose history says idle is
// granted at 0 slots with base 1; the first pass (one cpu.stat reading, no rate) and a
// 0.10-core reading leave it at 0; an 8-core reading books exactly its base, 1. Before
// AIRA-449 the base was 0 and no reading ever booked it. Mutation: drop the base in
// resolveAdmitCPU (stays at 0), or book the measured rate (8).
func TestIdleAdmittedLeaseRebooksOnAMeasuredReading(t *testing.T) {
	var maximum atomic.Int64
	maximum.Store(1 << 40)
	server := admitTestServer(&maximum)
	server.admitPollInterval = 5 * time.Millisecond
	server.readCPUCores = func() int { return 16 }
	server.peerCredential = func(net.Conn) (int, int, error) { return os.Geteuid(), os.Getpid(), nil }
	server.admitPeakHistory = staticPeakHistory(idleHistory)

	serverConn, client := net.Pipe()
	defer client.Close()
	args := e2eConfineAdmitArgs(1<<20, "CONFINE-idle-5201-a", "idle")
	args["signature"], args["cpu"] = "sig-idle", int64(1)
	go func() { defer serverConn.Close(); server.admitConnection(serverConn, args) }()
	var frame ResponseFrame
	if err := readFrame(client, &frame); err != nil || !frame.OK {
		t.Fatalf("grant: err=%v frame=%+v", err, frame)
	}
	lease := leaseOf(t, server, "CONFINE-idle-5201-a@session-e2e")
	if cpu, base, outstanding := leaseSlots(server, lease); cpu != 0 || base != 1 || outstanding != 0 {
		t.Fatalf("granted cpu=%d base=%d T=%d, want 0, 1, 0", cpu, base, outstanding)
	}

	now := time.Unix(449000, 0)
	usage := map[string]int64{lease.scopeID: 50_000_000}
	deps := rebookDeps(server, &now, usage)
	state := newAutoResizeState()
	step := func(cores float64) {
		now = now.Add(30 * time.Second)
		usage[lease.scopeID] += int64(cores * 30e6)
		evaluateAutoResize(autoResizeEnforce, &state, deps)
	}
	evaluateAutoResize(autoResizeEnforce, &state, deps) // one reading, 50 s used: no rate
	if cpu, _, _ := leaseSlots(server, lease); cpu != 0 {
		t.Fatalf("booked %d on a single reading, want 0 (a rate needs two)", cpu)
	}
	step(0.10)
	if cpu, _, _ := leaseSlots(server, lease); cpu != 0 {
		t.Fatalf("booked %d at 0.10 cores, want 0 (the rebound is 0.25)", cpu)
	}
	step(8)
	if cpu, base, outstanding := leaseSlots(server, lease); cpu != 1 || base != 1 || outstanding != 1 {
		t.Fatalf("after 8 cores: cpu=%d base=%d T=%d, want 1, 1, 1", cpu, base, outstanding)
	}
}

// verifies: AIRA-449 I1 — the base only an idle-history admit gets: 1, or a larger count
// the client asked for unpinned, never above the ceiling. A pin (`--cpus 0` included), a
// service, a keyless request with no cores and every lease admitted above 0 get none.
func TestIdleAdmitBaseFollowsTheRequest(t *testing.T) {
	server := admitTestServer(nil)
	server.readCPUCores = func() int { return 4 } // ceiling 8
	busy := idleHistory
	busy.P80AvgCores = 0.5
	for _, test := range []struct {
		name      string
		request   admitRequest
		stats     runner.PeakRSSStats
		cpu, base int64
	}{
		{name: "idle history", request: admitRequest{signature: "s", cpu: 1, hasCPU: true}, stats: idleHistory, cpu: 0, base: 1},
		{name: "idle history, no cores sent", request: admitRequest{signature: "s"}, stats: idleHistory, cpu: 0, base: 1},
		{name: "idle history, 3 unpinned", request: admitRequest{signature: "s", cpu: 3, hasCPU: true}, stats: idleHistory, cpu: 0, base: 3},
		{name: "idle history, 99 unpinned", request: admitRequest{signature: "s", cpu: 99, hasCPU: true}, stats: idleHistory, cpu: 0, base: 8},
		{name: "idle family history", request: admitRequest{signature: "s", cpu: 1, hasCPU: true, familyStats: idleHistory}, cpu: 0, base: 1},
		{name: "busy history", request: admitRequest{signature: "s", cpu: 1, hasCPU: true}, stats: busy, cpu: 1, base: 0},
		{name: "no history", request: admitRequest{signature: "s", cpu: 1, hasCPU: true}, cpu: 1, base: 0},
		{name: "--cpus 0", request: admitRequest{signature: "s", cpu: 0, hasCPU: true, cpuPinned: true}, stats: idleHistory, cpu: 0, base: 0},
		{name: "--cpus 2", request: admitRequest{signature: "s", cpu: 2, hasCPU: true, cpuPinned: true}, stats: idleHistory, cpu: 2, base: 0},
		{name: "service", request: admitRequest{signature: "s", hasCPU: true, service: true}, stats: idleHistory, cpu: 0, base: 0},
		{name: "no key, no cores", request: admitRequest{}, stats: idleHistory, cpu: 0, base: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			if cpu, base := server.resolveAdmitCPU(test.request, test.stats); cpu != test.cpu || base != test.base {
				t.Fatalf("resolveAdmitCPU = (%d, %d), want (%d, %d)", cpu, base, test.cpu, test.base)
			}
		})
	}
}

// verifies: AIRA-449 I3 — an idle-admitted lease that rebounded, re-declared to a
// restarted daemon with the 0 slots it was granted, comes back at 0 with base 1, as it
// was admitted, and rebounds again on a reading; a re-anchor to the live daemon keeps
// its base. A lease granted 1 slot comes back at 1 with no base (unchanged). Mutation:
// drop the base in newEstablishedWaiter (the restarted lease never rebounds).
func TestZeroSlotLeaseSurvivesARestartRebookable(t *testing.T) {
	now := time.Unix(449100, 0)
	idleID, busyID := reserveScopeID(t, "idle", 4901), reserveScopeID(t, "busy", 4902)
	redeclare := func(server *Server, scopeID, name string, cpu int64) *admitWaiter {
		t.Helper()
		request := asHolder(admitRequest{scopeID: scopeID, name: name, owner: "session-a", cpu: cpu, peerSameUID: true, reDeclare: true})
		_, lease, _, err := server.enqueueResolvedConfineAdmit("/slice", 256*mib, "redeclared", laneE, request)
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	restarted := overbookServer(t, &now)
	restarted.admitManualEvaluation = true
	queue := queueOf(restarted)
	registerAdmitQueue(restarted, queue)
	idle := redeclare(restarted, idleID, "idle", 0)
	busy := redeclare(restarted, busyID, "busy", 1)
	if idle.state != admitGranted || idle.cpu != 0 || idle.baseCPU != 1 {
		t.Fatalf("0-slot re-declare: state=%v cpu=%d base=%d, want granted, 0, 1", idle.state, idle.cpu, idle.baseCPU)
	}
	if busy.cpu != 1 || busy.baseCPU != 0 {
		t.Fatalf("1-slot re-declare: cpu=%d base=%d, want 1, 0", busy.cpu, busy.baseCPU)
	}
	requireSlots(t, queue, 1, 0)

	usage := map[string]int64{idle.scopeID: 0}
	deps := rebookDeps(restarted, &now, usage)
	state := newAutoResizeState()
	evaluateAutoResize(autoResizeEnforce, &state, deps)
	now = now.Add(30 * time.Second)
	usage[idle.scopeID] += 15_000_000 // 0.5 cores
	evaluateAutoResize(autoResizeEnforce, &state, deps)
	if idle.cpu != 1 {
		t.Fatalf("restarted 0-slot lease at 0.5 cores: cpu=%d, want 1", idle.cpu)
	}
	requireSlots(t, queue, 2, 0)

	// The client re-declares what it was granted (0) to the live daemon: back to the
	// admission state, the base kept.
	again := redeclare(restarted, idleID, "idle", 0)
	if again != idle || idle.cpu != 0 || idle.baseCPU != 1 {
		t.Fatalf("live re-anchor: same=%v cpu=%d base=%d, want the same lease at 0, 1", again == idle, idle.cpu, idle.baseCPU)
	}
	requireSlots(t, queue, 1, 0)
}

// verifies: AIRA-449, the worst case the spec states — a rebound books without the
// ceiling check, so each rebound above C takes one place from the small-lane pool until
// the ledger drains: T reaches C + N + R, R the rebounded bases. Here the pool is full
// (T = 36, P = 4 of N = 4), three idle-admitted leases rebound (T = 39), and no short
// job starts beyond C until T − C is back under N. With the pool empty, two rebounds
// leave it 2 places, not 4.
func TestRebookTakesFromTheLanePool(t *testing.T) {
	idleLeases := func(first int64, n int) []*admitWaiter {
		var leases []*admitWaiter
		for seq := first; seq < first+int64(n); seq++ {
			lease := laneLease(seq, 256*mib)
			lease.scopeID = fmt.Sprintf("CONFINE-idle%d-%d-a", seq, 7000+seq)
			lease.cpu, lease.baseCPU = 0, 1
			leases = append(leases, lease)
		}
		return leases
	}
	rebound := func(server *Server, now time.Time, leases ...*admitWaiter) {
		var samples []autoResizeSample
		for _, lease := range leases {
			samples = append(samples, autoResizeSample{scopeID: lease.scopeID, hasCPURate: true, cpuRate: 1})
		}
		state := newAutoResizeState()
		server.applyAutoResizeUpdates("/slice", autoResizeEnforce, samples, &state, now, func(string, ...any) {})
	}

	t.Run("pool full", func(t *testing.T) {
		now := time.Unix(449200, 0)
		server := overbookServer(t, &now)
		idle := idleLeases(33, 3)
		queue := queueOf(server, append(slotLeases(32), idle...)...)
		registerAdmitQueue(server, queue)
		jobs := shortJobs(40, 4, now)
		addWaiters(queue, jobs...)
		server.evaluateAdmitQueue(queue)
		requireSlots(t, queue, 36, 4)

		rebound(server, now, idle...)
		requireSlots(t, queue, 39, 4) // C + N + R

		for _, job := range jobs[:3] {
			endLease(queue, job)
		}
		late := shortJob(60, now)
		addWaiters(queue, late)
		server.evaluateAdmitQueue(queue)
		requireLaneGranted(t, late, false) // T − C = 4 = N
		endLease(queue, jobs[3])
		server.evaluateAdmitQueue(queue)
		requireLaneGranted(t, late, true) // T − C = 3
		requireSlots(t, queue, 36, 1)
	})
	t.Run("pool empty", func(t *testing.T) {
		now := time.Unix(449300, 0)
		server := overbookServer(t, &now)
		idle := idleLeases(33, 2)
		queue := queueOf(server, append(slotLeases(32), idle...)...)
		registerAdmitQueue(server, queue)
		rebound(server, now, idle...)
		requireSlots(t, queue, 34, 0)
		jobs := shortJobs(40, 4, now)
		addWaiters(queue, jobs...)
		server.evaluateAdmitQueue(queue)
		if got := grantedCount(jobs); got != 2 {
			t.Fatalf("%d short jobs started beyond C after two rebounds, want 2", got)
		}
		requireSlots(t, queue, 36, 2)
	})
}
