package daemon

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/runner"
	"aira/internal/store"
)

func TestTwoHorizonOvercommitAndBookingDecoupling(t *testing.T) {
	const G = int64(1) << 30

	// 1. Ramp protection without fast-ramp double-counting:
	// 20G booked (all ramping), 20G liveAnon on 64G (headroom 2G -> ceiling 62G):
	// used = min(20+20, max(20,20)) = 20G -> 42G available (NOT 62 - 40 = 22G).
	if got := twoHorizonAvailable(20*G, 64*G, 0, 20*G, 20*G, 2*G); got != 42*G {
		t.Fatalf("fast-ramp available=%d, want 42 GiB", got)
	}

	// 2. Steady-state overcommit bounded by alpha (75%):
	// 60G steady booked (ramp=0), 15G liveAnon on 64G (ceiling 62G):
	// used = max(15G, 0.75*60G=45G) = 45G -> 17G available.
	if got := twoHorizonAvailable(15*G, 64*G, 0, 60*G, 0, 2*G); got != 17*G {
		t.Fatalf("steady overcommit available=%d, want 17 GiB", got)
	}

	// 3. Steady-state physical safety floor:
	// 50G steady booked (ramp=0), 58G liveAnon (burst!) -> used = 58G -> 4G available.
	if got := twoHorizonAvailable(58*G, 64*G, 0, 50*G, 0, 2*G); got != 4*G {
		t.Fatalf("burst safety floor available=%d, want 4 GiB", got)
	}

	// 4. History-estimated clean anon decouples booking (charge) from hard cap (reserve).
	server := NewServer(Paths{})
	req := admitRequest{
		stats: runner.PeakRSSStats{
			CleanAnonSampleCount: 5,
			MaxCleanAnonPeak:     4 * G,
		},
	}
	if booking := server.admitBookingFor(req, 5*G); booking != 4*G {
		t.Fatalf("admitBookingFor=%d, want 4 GiB anon working set (decoupled from 5 GiB cap)", booking)
	}
}

func TestResourceSpecificHeadOfLineProtection(t *testing.T) {
	const G = int64(1) << 30
	now := time.Unix(700_000, 0)

	// CPU-only head does NOT hold a cpu==0 I/O waiter, while holding a cpu>0 waiter.
	server := cpuLedgerServer(&now, 2) // 4 CPU slots
	server.admitFreezeMaxHold = time.Minute
	holder := &admitWaiter{seq: 1, reserve: 1 * G, cpu: 3, state: admitGranted, accounted: true, grantedCh: make(chan struct{}), grantedAt: now}
	cpuHead := &admitWaiter{seq: 2, reserve: 1 * G, cpu: 2, state: admitQueued, grantedCh: make(chan struct{}), enqueued: now}
	cpuHead.bypassed = admitBypassBudget(cpuHead) // budget spent -> strict HoL for contending waiters
	ioWaiter := &admitWaiter{seq: 3, reserve: 1 * G, cpu: 0, state: admitQueued, grantedCh: make(chan struct{}), enqueued: now}
	cpuWaiter := &admitWaiter{seq: 4, reserve: 1 * G, cpu: 1, state: admitQueued, grantedCh: make(chan struct{}), enqueued: now}
	q := &sliceQueue{path: "/slice", server: server, waiters: []*admitWaiter{holder, cpuHead, ioWaiter, cpuWaiter}}
	q.outstanding, q.cpuOutstanding, q.vramOutstanding, q.outstandingJobs = rederiveLedgerLocked(q)

	server.evaluateAdmitQueue(q)
	if cpuHead.state != admitQueued {
		t.Fatalf("cpuHead state=%v, want queued", cpuHead.state)
	}
	if ioWaiter.state != admitGranted {
		t.Fatalf("cpu==0 I/O waiter must pass CPU-only head; state=%v heldByHead=%v", ioWaiter.state, ioWaiter.heldByHead)
	}
	if cpuWaiter.state != admitQueued || !cpuWaiter.heldByHead {
		t.Fatalf("cpu>0 waiter must be held behind CPU-only head; state=%v heldByHead=%v", cpuWaiter.state, cpuWaiter.heldByHead)
	}
}

func TestVRAMSteadyNoDoubleCountAndFreshSnapSkipsFork(t *testing.T) {
	const G = int64(1) << 30
	now := time.Unix(710_000, 0)
	s := cpuLedgerServer(&now, 4)
	s.vramBudgetBytes = 14 * G
	s.vramHeadroom = G
	// Running 6G GPU job started 30s ago (past vramRampWindow); nvidia-smi already
	// reflects its 6G allocation (free = 10G on 16G card). A second 6G job must FIT:
	// min(14-6=8, 10-1-0=9) = 8G >= 6G.
	s.vramSnap.Store(&vramSnapshot{total: 16 * G, free: 10 * G, evaluated: true, sampledAt: now})
	running := &admitWaiter{seq: 1, reserve: 1 << 20, cpu: 1, vram: 6 * G, state: admitGranted, accounted: true, grantedCh: make(chan struct{}), grantedAt: now.Add(-30 * time.Second)}
	second := &admitWaiter{seq: 2, reserve: 1 << 20, cpu: 1, vram: 6 * G, state: admitQueued, grantedCh: make(chan struct{}), enqueued: now}
	q := &sliceQueue{path: "/slice", server: s, waiters: []*admitWaiter{running, second}}
	q.outstanding, q.cpuOutstanding, q.vramOutstanding, q.outstandingJobs = rederiveLedgerLocked(q)

	s.evaluateAdmitQueue(q)
	if second.state != admitGranted {
		t.Fatalf("second 6G GPU job must fit beside steady 6G job (no double-count against nvidia-smi free); state=%v", second.state)
	}

	// Fresh snapshot skips synchronous nvidia-smi fork on admitConnection enqueue.
	var forks atomic.Int32
	s.vramReader = func() (int64, int64, bool) {
		forks.Add(1)
		return 16 * G, 15 * G, true
	}
	s.vramSnap.Store(&vramSnapshot{total: 16 * G, free: 15 * G, evaluated: true, sampledAt: now})
	s.admitManualEvaluation = true
	sConn, cConn := net.Pipe()
	args := validAdmitArgs(1<<20, 0)
	args["vram"] = 4 * G
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer sConn.Close()
		s.admitConnection(sConn, args)
	}()
	var resp ResponseFrame
	_ = readFrame(cConn, &resp)
	_ = cConn.Close()
	<-done
	if forks.Load() != 0 {
		t.Fatalf("admitConnection forked nvidia-smi %d times despite fresh vramSnap, want 0", forks.Load())
	}
}

func TestEmptySliceTooLargeAndCOWWorkerHeadroomExemption(t *testing.T) {
	const G = int64(1) << 30
	const M = int64(1) << 20
	now := time.Unix(720_000, 0)
	var maximum atomic.Int64
	maximum.Store(10 * G) // headroom(1) = 2G + 64M -> empty-slice ceiling = 8G - 64M
	server := admitTestServer(&maximum)
	server.admitNow = func() time.Time { return now }
	server.admitSliceHeadroomBase = 2 * G
	server.admitSliceHeadroomSupervisor = 64 * M
	server.admitManualEvaluation = true

	// Seed 1 parent supervisor + 30 COW worker sub-reservations (each 100 MiB).
	parent := &admitWaiter{seq: 1, reserve: 100 * M, state: admitGranted, accounted: true, grantedCh: make(chan struct{}), grantedAt: now, scopeID: "CONFINE-suite-100-a"}
	waiters := []*admitWaiter{parent}
	for i := 0; i < 30; i++ {
		waiters = append(waiters, &admitWaiter{
			seq: int64(i + 2), reserve: 100 * M, state: admitGranted, accounted: true,
			grantedCh: make(chan struct{}), grantedAt: now, parentScopeID: parent.scopeID,
		})
	}
	q := &sliceQueue{path: "/slice", server: server, kick: make(chan struct{}, 1), stop: make(chan struct{}), stopped: make(chan struct{}), waiters: waiters}
	close(q.stopped)
	q.outstanding, q.cpuOutstanding, q.vramOutstanding, q.outstandingJobs = rederiveLedgerLocked(q)
	registerAdmitQueue(server, q)

	// 1. COW worker sub-reservations do NOT inflate supervisorJobs or headroom!
	if q.supervisorJobs != 1 {
		t.Fatalf("supervisorJobs=%d, want 1 (30 COW workers exempt)", q.supervisorJobs)
	}
	worker := &admitWaiter{seq: 99, reserve: 100 * M, parentScopeID: parent.scopeID}
	if h := server.admitHeadroomForWaiterLocked(q, worker); h != 2*G+64*M {
		t.Fatalf("COW worker headroom=%d, want %d (no 30x64M tax)", h, 2*G+64*M)
	}

	// 2. A 7.5 GiB job fits empty-slice headroom(1) = 7.9375 GiB, even though
	// 31 leases are active (old headroom(32) = 4 GiB would terminally fail it with E_ADMIT_TOO_LARGE!).
	_, _, code, err := server.enqueueResolvedConfineAdmit("/slice", 7*G+512*M, "pinned:client", 10*G, admitRequest{
		slice: runner.DefaultConfineSlice, reserve: 7*G + 512*M, pinned: true,
	})
	if err != nil {
		t.Fatalf("job fitting empty-slice headroom(1) was rejected: code=%s err=%v", code, err)
	}
}

func TestMaxQueuedDecoupledFromGrantedAndAdmitSlotReleasedOnGrant(t *testing.T) {
	now := time.Unix(730_000, 0)
	var maximum atomic.Int64
	maximum.Store(1 << 40)
	server := admitTestServer(&maximum)
	server.admitNow = func() time.Time { return now }
	server.admitManualEvaluation = true
	server.admitSlots = make(chan struct{}, 1) // 1 slot total to prove release-on-grant!

	// Seed admitMaxWaiters (256) already-granted leases.
	waiters := make([]*admitWaiter, 0, admitMaxWaiters)
	for i := 0; i < admitMaxWaiters; i++ {
		waiters = append(waiters, &admitWaiter{
			seq: int64(i + 1), reserve: 1 << 20, state: admitGranted, accounted: true,
			grantedCh: make(chan struct{}), grantedAt: now,
		})
	}
	q := &sliceQueue{path: "/slice", server: server, seq: admitMaxWaiters, kick: make(chan struct{}, 1), stop: make(chan struct{}), stopped: make(chan struct{}), waiters: waiters}
	close(q.stopped)
	q.outstanding, q.cpuOutstanding, q.vramOutstanding, q.outstandingJobs = rederiveLedgerLocked(q)
	registerAdmitQueue(server, q)

	// Enqueuing a new waiter MUST succeed because queuedCount == 0 < admitMaxWaiters.
	_, w, code, err := server.enqueueResolvedConfineAdmit("/slice", 1<<20, "pinned:client", maximum.Load(), admitRequest{reserve: 1 << 20})
	if err != nil {
		t.Fatalf("enqueue failed with 256 granted leases and 0 queued: code=%s err=%v", code, err)
	}
	server.releaseAdmitWaiter(q, w)

	// Verify admitConnection releases its admitSlot upon grant so a 2nd concurrent
	// admitConnection succeeds even with cap(admitSlots)==1!
	server.admitManualEvaluation = false
	server.admitQueue = nil
	s1, c1 := net.Pipe()
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		defer s1.Close()
		server.admitConnection(s1, validAdmitArgs(1<<20, 1000))
	}()
	var f1 ResponseFrame
	if err := readFrame(c1, &f1); err != nil || !f1.OK {
		t.Fatalf("first admit failed: err=%v frame=%+v", err, f1)
	}
	// First lease is STILL HELD (c1 open), yet admitSlots (cap 1) must be free!
	s2, c2 := net.Pipe()
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		defer s2.Close()
		server.admitConnection(s2, validAdmitArgs(1<<20, 1000))
	}()
	var f2 ResponseFrame
	if err := readFrame(c2, &f2); err != nil || !f2.OK {
		t.Fatalf("second admit failed while first lease held (admitSlot not released on grant): err=%v frame=%+v", err, f2)
	}
	_ = c1.Close()
	_ = c2.Close()
	<-done1
	<-done2
	server.retireAdmitQueue()
}

func TestARDRFastNoneCommandKeyHasLiveLeaseAndKicks(t *testing.T) {
	now := time.Unix(740_000, 0)
	// 1. newEstablishedWaiter sets fastClass = fastNone.
	w := newEstablishedWaiter(1, 512<<20, 1, "redeclare", admitRequest{scopeID: "CONFINE-x-1-a"}, now)
	if w.fastClass != fastNone {
		t.Fatalf("newEstablishedWaiter fastClass=%v, want fastNone", w.fastClass)
	}

	// 2. validateAdmitArgs accepts optional command_key.
	req, err := validateAdmitArgs(map[string]any{
		"slice": "aira.slice", "reserve": int64(1 << 20), "command_key": "go test ./...",
	}, admitWaitCeilingMs)
	if err != nil || req.commandKey != "go test ./..." {
		t.Fatalf("validateAdmitArgs command_key: req=%q err=%v", req.commandKey, err)
	}

	// 3. hasLiveLease + sliceceiling / session_tiers / vram kick the queue.
	server := NewServer(Paths{})
	q := &sliceQueue{
		path: "/slice", server: server, kick: make(chan struct{}, 1), stop: make(chan struct{}), stopped: make(chan struct{}),
		waiters: []*admitWaiter{w},
	}
	close(q.stopped)
	registerAdmitQueue(server, q)

	if !server.hasLiveLease("/slice", "CONFINE-x-1-a") || server.hasLiveLease("/slice", "CONFINE-missing-2-a") {
		t.Fatal("hasLiveLease returned wrong answer")
	}

	drainKick := func() bool {
		select {
		case <-q.kick:
			return true
		default:
			return false
		}
	}
	drainKick()
	server.publishSliceCeilingSnapshot(sliceCeilingSnapshot{Mode: sliceCeilingEnforce, SlicePath: "/slice", State: sliceCeilingThrottled, Ceiling: 32 << 30})
	if !drainKick() {
		t.Fatal("publishSliceCeilingSnapshot did not kick queue on ceiling change")
	}

	server.vramReader = func() (int64, int64, bool) { return 16 << 30, 12 << 30, true }
	server.vramSampleOnce()
	if !drainKick() {
		t.Fatal("vramSampleOnce did not kick queue on snapshot change")
	}

	empty := map[string]runner.SessionTier{}
	server.tiers.Store(&empty)
	server.replaceSessionTiersFn = func(context.Context, map[string]string) error { return nil }
	if _, err := server.setSessionTier(context.Background(), "owner-a", map[string]any{"session": "sess-1", "tier": "high"}); err != nil {
		t.Fatalf("setSessionTier: %v", err)
	}
	if !drainKick() {
		t.Fatal("setSessionTier did not kick queue on tier change")
	}
}

func TestResolveAdmitReserveCommandKeyColdStartFallback(t *testing.T) {
	dir := t.TempDir()
	db, err := store.OpenDB(filepath.Join(dir, "state.db"), filepath.Join(dir, "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	repo := "0123456789abcdef"
	peak := int64(2 << 30)
	anon := int64(2 << 30)
	for i := 0; i < 3; i++ {
		if err := db.RecordConfinePeak(ctx, store.ResourcePeakObservation{
			Kind:       store.ResourcePeakKindConfine,
			Repo:       repo,
			Signature:  "/wt/a/pytest\x00-k\x00test_one",
			CommandKey: "pytest",
			Peak:       &peak,
			AnonPeak:   &anon,
			At:         time.Now().UTC().Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}

	server := NewServer(Paths{})
	server.db = db

	req := admitRequest{
		reserve:    1 << 30,
		repo:       repo,
		signature:  "/wt/b/pytest\x00-k\x00test_two",
		commandKey: "pytest",
	}
	server.populateAdmitPeakStats(&req)
	reserve, basis := server.resolveAdmitReserve(req, 64<<30)
	if reserve <= 2<<30 {
		t.Fatalf("cold-start fallback reserve=%d basis=%q, want > 2 GiB from commandKey history", reserve, basis)
	}
}

func TestTwoHorizonBurstAndInPassDoubleSpendGuard(t *testing.T) {
	const G = int64(1) << 30
	// P1 #3: liveAnon=58G > totalBookings=54G with ramRamp=4G must report 0G available, not 4G.
	if got := twoHorizonAvailable(58*G, 64*G, 0, 54*G, 4*G, 2*G); got != 0 {
		t.Fatalf("twoHorizonAvailable burst+ramp = %d, want 0", got)
	}
	now := time.Unix(750_000, 0)
	s := cpuLedgerServer(&now, 4)
	s.admitSliceHeadroomBase = 2 * G
	s.admitReadMemory = func(string) (int64, int64, int64, bool, string) { return 58 * G, 64 * G, 0, true, "" }
	steady := &admitWaiter{seq: 1, reserve: 50 * G, cpu: 1, state: admitGranted, accounted: true, grantedCh: make(chan struct{}), grantedAt: now.Add(-time.Minute)}
	w1 := &admitWaiter{seq: 2, reserve: 4 * G, cpu: 1, state: admitQueued, grantedCh: make(chan struct{}), enqueued: now}
	w2 := &admitWaiter{seq: 3, reserve: 4 * G, cpu: 1, state: admitQueued, grantedCh: make(chan struct{}), enqueued: now}
	q := &sliceQueue{path: "/slice", server: s, waiters: []*admitWaiter{steady, w1, w2}}
	q.outstanding, q.cpuOutstanding, q.vramOutstanding, q.outstandingJobs = rederiveLedgerLocked(q)

	s.evaluateAdmitQueue(q)
	if w1.state != admitGranted || w2.state != admitQueued {
		t.Fatalf("same-pass double spend: w1=%v w2=%v, want only w1 granted", w1.state, w2.state)
	}
	// Next pass before w1 allocates: liveAnon still 58G -> w2 must stay queued.
	s.evaluateAdmitQueue(q)
	if w2.state != admitQueued {
		t.Fatalf("next-pass double spend: w2=%v, want queued while w1 still ramping", w2.state)
	}
}

func TestSlowGPUJobPastRampWindowNotOverbookedAndHistoryBookingPreserved(t *testing.T) {
	const G = int64(1) << 30
	now := time.Unix(760_000, 0)
	s := cpuLedgerServer(&now, 4)
	s.vramHeadroom = G
	s.vramBudgetBytes = 16 * G
	s.vramSnap.Store(&vramSnapshot{total: 16 * G, free: 10 * G, evaluated: true, sampledAt: now}) // 6G external
	j1 := &admitWaiter{seq: 1, reserve: 1 << 20, cpu: 1, vram: 6 * G, state: admitQueued, grantedCh: make(chan struct{}), enqueued: now}
	j2 := &admitWaiter{seq: 2, reserve: 1 << 20, cpu: 1, vram: 6 * G, state: admitQueued, grantedCh: make(chan struct{}), enqueued: now}
	q := &sliceQueue{path: "/slice", server: s, waiters: []*admitWaiter{j1, j2}}
	s.evaluateAdmitQueue(q)
	if j1.state != admitGranted || j2.state != admitQueued {
		t.Fatalf("initial VRAM pass: j1=%v j2=%v", j1.state, j2.state)
	}
	// Advance past vramRampWindow (10s) with j1 STILL unallocated (free still 10G): j2 must stay queued.
	now = now.Add(20 * time.Second)
	s.vramSnap.Store(&vramSnapshot{total: 16 * G, free: 10 * G, evaluated: true, sampledAt: now})
	s.evaluateAdmitQueue(q)
	if j2.state != admitQueued {
		t.Fatalf("slow-allocating GPU job overbooked physical VRAM: j2=%v", j2.state)
	}

	// History-derived booking preserved on admitGrantCharge and ARDR re-anchor.
	w := &admitWaiter{reserve: 5 * G, charge: 4 * G, grantCharge: 4 * G, discountable: false}
	if got := admitGrantCharge(w); got != 4*G {
		t.Fatalf("admitGrantCharge(history) = %d, want 4 GiB", got)
	}
	if got := s.reAnchorBooking(w, 5*G); got != 4*G {
		t.Fatalf("reAnchorBooking(history) = %d, want 4 GiB", got)
	}
}

func TestServeReDeclareSetsVRAMEverRequested(t *testing.T) {
	server := reDeclareTestServer()
	server.vramReader = func() (int64, int64, bool) { return 16 << 30, 12 << 30, true }
	frame, err := encodeReDeclareFrame(reDeclareRecord{ScopeID: jobScopeOf("gpu-ardr", os.Getpid()), RAMBytes: 2 << 30, CPUCores: 1, VRAMBytes: 4 << 30})
	if err != nil {
		t.Fatal(err)
	}
	conn, done := driveReDeclare(t, server, frame)
	readReDeclareAck(t, conn)
	if !server.vramEverRequested.Load() {
		t.Fatal("serveReDeclare with VRAMBytes > 0 did not set vramEverRequested")
	}
	if snap := server.vramCurrent(); !snap.evaluated || snap.total != 16<<30 {
		t.Fatalf("serveReDeclare did not sample VRAM snapshot: %+v", snap)
	}
	_ = conn.Close()
	waitClosed(t, done, "vram redeclare")
}

func TestTwoHorizonBoundaryLiveAnon58Bookings55Ceiling62(t *testing.T) {
	const G = int64(1) << 30
	now := time.Unix(770_000, 0)
	s := cpuLedgerServer(&now, 4)
	s.admitSliceHeadroomBase = 2 * G
	s.admitReadMemory = func(string) (int64, int64, int64, bool, string) { return 58 * G, 64 * G, 0, true, "" }
	// steady=50G + idle=5G (=55G) bursting to liveAnon=58G (headroom=2G -> ceiling=62G).
	idle := &admitWaiter{seq: 1, reserve: 5 * G, cpu: 1, state: admitGranted, accounted: true, grantedCh: make(chan struct{}), grantedAt: now.Add(-time.Minute)}
	steady := &admitWaiter{seq: 2, reserve: 50 * G, cpu: 1, state: admitGranted, accounted: true, grantedCh: make(chan struct{}), grantedAt: now.Add(-time.Minute)}
	w1 := &admitWaiter{seq: 3, reserve: 3 * G, cpu: 1, state: admitQueued, grantedCh: make(chan struct{}), enqueued: now}
	w2 := &admitWaiter{seq: 4, reserve: 3 * G, cpu: 1, state: admitQueued, grantedCh: make(chan struct{}), enqueued: now}
	q := &sliceQueue{path: "/slice", server: s, waiters: []*admitWaiter{idle, steady, w1, w2}}
	q.outstanding, q.cpuOutstanding, q.vramOutstanding, q.outstandingJobs = rederiveLedgerLocked(q)
	s.admitQueue = q

	// Pass 1: w1 (3G) fits (58 + 3 = 61 <= 62), w2 (3G) must queue (61 + 3 = 64 > 62).
	s.evaluateAdmitQueue(q)
	if w1.state != admitGranted || w2.state != admitQueued {
		t.Fatalf("same-pass boundary double-spend: w1=%v w2=%v, want only w1 granted", w1.state, w2.state)
	}
	// workerAdmitSnapshot must agree with claim (1 GiB available, not 4 GiB).
	if snap := s.workerAdmitSnapshot("/slice", 58*G, 64*G, 0); snap.AvailableBytes != G {
		t.Fatalf("workerAdmitSnapshot AvailableBytes = %d, want 1 GiB", snap.AvailableBytes)
	}
	// Pass 2 before w1 allocates: liveAnon still 58G, totalBookings=58G, priorRamp=3G -> w2 MUST stay queued.
	s.evaluateAdmitQueue(q)
	if w2.state != admitQueued {
		t.Fatalf("next-pass boundary double-spend: w2=%v, want queued while w1 still unallocated", w2.state)
	}
	// Release the older 5G idle lease while liveAnon remains 58G -> w1's unallocated 3G floor must NOT drop.
	q.mu.Lock()
	releaseAdmitWaiterLocked(q, idle)
	q.mu.Unlock()
	s.evaluateAdmitQueue(q)
	if w2.state != admitQueued {
		t.Fatalf("older idle release erased w1 ramp floor: w2=%v, want queued", w2.state)
	}
}

func TestEstablishedARDRGPUWaiterProtectsVRAMAndEjectHandlesPendingScope(t *testing.T) {
	const G = int64(1) << 30
	now := time.Unix(780_000, 0)
	s := cpuLedgerServer(&now, 4)
	s.admitManualEvaluation = true
	s.vramHeadroom = G
	s.vramBudgetBytes = 16 * G
	s.vramSnap.Store(&vramSnapshot{total: 16 * G, free: 10 * G, evaluated: true, sampledAt: now}) // 6G external
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	q, w1, code, err := s.enqueueReDeclare("/slice", 1<<20, "redeclare", asHolder(admitRequest{
		reDeclare: true, peerSameUID: true, scopeID: "CONFINE-ardr-gpu-1-a", cpu: 1, vram: 6 * G, conn: c1,
	}))
	if err != nil {
		t.Fatalf("enqueueReDeclare: code=%s err=%v", code, err)
	}
	if !w1.vramGrantSet || w1.vramGrantFloor != 6*G {
		t.Fatalf("redeclare vramGrant=(%v, %d), want (true, 6G)", w1.vramGrantSet, w1.vramGrantFloor)
	}
	j2 := &admitWaiter{seq: 2, reserve: 1 << 20, cpu: 1, vram: 6 * G, state: admitQueued, grantedCh: make(chan struct{}), enqueued: now}
	q.mu.Lock()
	q.waiters = append(q.waiters, j2)
	q.mu.Unlock()

	now = now.Add(20 * time.Second)
	s.vramSnap.Store(&vramSnapshot{total: 16 * G, free: 10 * G, evaluated: true, sampledAt: now})
	s.evaluateAdmitQueue(q)
	if j2.state != admitQueued {
		t.Fatalf("ARDR GPU lease lost VRAM protection past vramRampWindow: j2=%v", j2.state)
	}

	// Multiple cold ARDR GPU leases (including alongside an already-initialized GPU lease)
	// get disjoint floors across sampling passes.
	qCold := &sliceQueue{path: "/cold", server: s}
	cInit := &admitWaiter{seq: 9, reserve: 1 << 20, cpu: 1, vram: 4 * G, vramGrantSet: true, vramGrantFloor: 6 * G, state: admitGranted, accounted: true, grantedCh: make(chan struct{}), grantedAt: now.Add(-20 * time.Second)}
	cA := &admitWaiter{seq: 10, reserve: 1 << 20, cpu: 1, vram: 4 * G, vramConservative: true, state: admitGranted, accounted: true, grantedCh: make(chan struct{}), grantedAt: now}
	cB := &admitWaiter{seq: 11, reserve: 1 << 20, cpu: 1, vram: 4 * G, vramConservative: true, state: admitGranted, accounted: true, grantedCh: make(chan struct{}), grantedAt: now}
	qCold.waiters = []*admitWaiter{cA, cInit, cB}
	qCold.mu.Lock()
	_, _, _, vramRamp := s.effectiveRampLocked(qCold, now, 0)
	qCold.mu.Unlock()
	if cA.vramGrantFloor != 10*G || cB.vramGrantFloor != 14*G || vramRamp != 12*G {
		t.Fatalf("cold ARDR floors=(%d, %d) ramp=%d, want (10G, 14G, 12G)", cA.vramGrantFloor, cB.vramGrantFloor, vramRamp)
	}

	// Concurrent beginEject must not nil-deref a pending cold scopeEntry (view == nil).
	s.scopes["pending-key"] = &scopeEntry{projectID: "proj-1", worktreeID: "wt-1", ready: make(chan struct{})}
	if err := s.beginEject(store.ProjectRegistration{ProjectID: "proj-1"}); err != nil {
		t.Fatalf("beginEject with pending scopeEntry: %v", err)
	}
	if _, ok := s.scopes["pending-key"]; ok {
		t.Fatal("beginEject did not remove pending scopeEntry for matching projectID")
	}
	s.endEject("proj-1")
}
