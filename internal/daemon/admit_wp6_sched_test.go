package daemon

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/runner"
	"aira/internal/store"
	"aira/internal/testdeadline"
)

// WP-6a (RANT-202): LOW-tier jobs cannot starve indefinitely under continuous
// MEDIUM load, while short-term (<20m) tier priority and `--front` pushes stay
// strictly intact.
func TestWP6aLowTierPromotesUnderContinuousMediumLoad(t *testing.T) {
	now := time.Unix(900_000, 0)
	server := queueOrderServer(t, 64*qGiB, &now)
	tiers := map[string]runner.SessionTier{"lo": runner.SessionTierLow}

	lowJob := tierJob(1, "low1", "lo", 4*qGiB, false)
	lowJob.enqueued = now

	// Within < 20m (short-term): fresh MEDIUM jobs strictly beat LOW.
	now = now.Add(15 * time.Minute)
	med1 := tierJob(2, "med1", "me1", 4*qGiB, false)
	med1.enqueued = now
	queue := queueOf(server, lowJob, med1)
	if got := namesOf(admitOrderLocked(queue, tiers, now)); got != "med1,low1" {
		t.Fatalf("at 15m (<20m): order=%s, want med1,low1 (short-term tier priority intact)", got)
	}

	// At 20m (2 * admitAgeStep): LOW promotes to MEDIUM normal, and wins over
	// newly arriving MEDIUM normal jobs by earlier seq (even if another MEDIUM
	// session arrives continuously).
	now = lowJob.enqueued.Add(20 * time.Minute)
	med2 := tierJob(3, "med2", "me2", 4*qGiB, false)
	med2.enqueued = now
	queue.waiters = append(queue.waiters, med2)
	if got := namesOf(admitOrderLocked(queue, tiers, now)); got != "low1,med1,med2" {
		t.Fatalf("at 20m: order=%s, want low1,med1,med2 (LOW promoted to MEDIUM and wins by seq)", got)
	}

	// Even after 2 hours of aging, a `--front` pushed job still stays strictly
	// ahead of aged non-pushed jobs.
	now = lowJob.enqueued.Add(2 * time.Hour)
	pushed := tierJob(4, "pushed", "me3", 4*qGiB, false)
	pushed.enqueued = now
	queue.waiters = append(queue.waiters, pushed)
	mustPush(t, queue, pushed.scopeID)
	if got := namesOf(admitOrderLocked(queue, tiers, now)); !strings.HasPrefix(got, "pushed,low1,") {
		t.Fatalf("at 2h with push: order=%s, want pushed,low1,... (never above --front)", got)
	}
}

// WP-6a (RANT-203, RANT-204): an older queued job from an active session decays
// its fair-share effectiveRound by ageSteps so it reaches round 0 and wins by
// seq instead of oscillating backwards behind newer round=0 arrivals.
func TestWP6aActiveSessionJobAgesAheadOfNewRoundZeroArrivals(t *testing.T) {
	now := time.Unix(910_000, 0)
	server := queueOrderServer(t, 64*qGiB, &now)

	// Session A holds 2 active cores (activeWeight["sess-a"] = 2).
	activeA := tierJob(1, "active-a", "sess-a", 4*qGiB, false)
	activeA.cpu = 2
	activeA.state = admitGranted
	activeA.accounted = true
	activeA.grantedAt = now.Add(-time.Minute)

	// Session A enqueues job a-old at t0.
	aOld := tierJob(2, "a-old", "sess-a", 4*qGiB, false)
	aOld.enqueued = now

	// Immediately at t0, idle newcomer sess-b (round=0) beats sess-a (round=2).
	bFresh := tierJob(3, "b-fresh", "sess-b", 4*qGiB, false)
	bFresh.enqueued = now
	queue := queueOf(server, activeA, aOld, bFresh)
	if got := namesOf(admitOrderLocked(queue, nil, now)); got != "b-fresh,a-old" {
		t.Fatalf("at t0: order=%s, want b-fresh,a-old", got)
	}

	// After 20m (ageSteps = 2), a-old's effectiveRound decays from 2 -> 0.
	// A newly arriving idle session sess-c (round=0, seq=4) MUST NOT jump ahead
	// of a-old (round=0, seq=2).
	now = now.Add(20 * time.Minute)
	cNew := tierJob(4, "c-new", "sess-c", 4*qGiB, false)
	cNew.enqueued = now
	queue.waiters = append(queue.waiters, cNew)

	// b-fresh (seq=3) and a-old (seq=2) are both round 0 -> a-old (seq=2) wins!
	if got := namesOf(admitOrderLocked(queue, nil, now)); got != "a-old,b-fresh,c-new" {
		t.Fatalf("at +20m: order=%s, want a-old,b-fresh,c-new (decayed to round 0 and won by seq)", got)
	}
}

// WP-6b (RANT-150 hole 2): admitFreezeYield is capped at most 1 job /
// admitBypassBudget(head) per yield pass instead of refilling the entire slice
// with arbitrary queued jobs.
func TestWP6bFreezeYieldCappedAtBypassBudgetPerPass(t *testing.T) {
	var maximum atomic.Int64
	maximum.Store(20 * qGiB)
	current := int64(9 * qGiB) // available = 11 GiB (< 12G head)
	now := time.Unix(920_000, 0)
	server := freezeTestServer(t, &maximum, &current, &now)
	server.admitFreezeMaxHold = time.Minute

	head := queuedWaiter(1, 12*qGiB, now.Add(-10*time.Second)) // needs 12G > 11G, budget = 6G
	head.bypassed = admitBypassBudget(head)                    // budget already spent
	// Three 4G jobs (12G total, 2 of them would fit in 11G): only 1 job (4G) fits
	// inside the 6G yield cap; j2 (4G+4G=8G > 6G) and j3 MUST stay held.
	j1 := queuedWaiter(2, 4*qGiB, now)
	j2 := queuedWaiter(3, 4*qGiB, now)
	j3 := queuedWaiter(4, 4*qGiB, now)
	queue := &sliceQueue{path: "/slice", server: server, waiters: []*admitWaiter{head, j1, j2, j3}}

	// Arm freeze.
	server.evaluateAdmitQueue(queue)
	requireAdmitQueued(t, head)
	requireAdmitQueued(t, j1)
	requireAdmitQueued(t, j2)
	requireAdmitQueued(t, j3)

	// Expire hold -> yield pass: MUST grant only j1 (4G <= 6G), holding j2 & j3!
	now = now.Add(61 * time.Second)
	server.evaluateAdmitQueue(queue)
	waitAdmitGrant(t, j1)
	requireAdmitQueued(t, j2)
	requireAdmitQueued(t, j3)
	requireAdmitQueued(t, head)
	if !j2.heldByHead || !j3.heldByHead {
		t.Fatalf("j2.heldByHead=%v j3.heldByHead=%v, want both true after yield cap", j2.heldByHead, j3.heldByHead)
	}
}

// WP-6b (RANT-150 holes 1 & 3): a 12G RAM-blocked head aged > 10m pauses
// small-lane refills and stops exempting additional worker sub-reservations
// from parents already holding >= 1 active worker (while keeping the 1st
// worker/parent exempt so running --delegate-ram suites always drain without
// deadlocking).
func TestWP6bAged12GHeadAdmitsAgainstContinuousAitestWorkersAndFastLane(t *testing.T) {
	const G = int64(1) << 30
	now := time.Unix(930_000, 0)
	current := int64(0)
	// 16 GiB slice with small lane enabled (4G cap, 1G job max).
	server := laneServer(t, 16*G, &current, &now)
	server.admitSliceHeadroomBase = 0
	server.admitSliceHeadroomSupervisor = 0
	server.admitFreezeMaxHold = defaultAdmitFreezeMaxHold

	// Parent P is a running --delegate-ram suite holding 2 active 3G workers (6G)
	// plus its own 1G parent lease (total 7G booked -> available = 9G < 12G).
	parent := tierJob(1, "parent-a", "sess-a", 1*G, false)
	parent.state = admitGranted
	parent.accounted = true
	parent.grantedAt = now.Add(-15 * time.Minute)

	w1 := tierJob(2, "w1", "sess-a", 3*G, false)
	w1.parentScopeID = parent.scopeID
	w1.state = admitGranted
	w1.accounted = true
	w1.grantedAt = now.Add(-2 * time.Minute)

	w2 := tierJob(3, "w2", "sess-a", 3*G, false)
	w2.parentScopeID = parent.scopeID
	w2.state = admitGranted
	w2.accounted = true
	w2.grantedAt = now.Add(-2 * time.Minute)

	// 12G head enqueued 11m ago (> 2*defaultAdmitFreezeMaxHold = 10m) with
	// bypass budget already exhausted.
	head := tierJob(4, "big12g", "sess-b", 12*G, false)
	head.enqueued = now.Add(-(2*defaultAdmitFreezeMaxHold + time.Minute))
	head.bypassed = admitBypassBudget(head)

	// Continuous fast-lane job (512M, proven fast) and 2 new 3G worker claims
	// from parent P arrive while head is RAM-blocked.
	fast := laneJob(5, 512<<20, now)
	w3 := tierJob(6, "w3", "sess-a", 3*G, false)
	w3.parentScopeID = parent.scopeID
	w3.enqueued = now
	w4 := tierJob(7, "w4", "sess-a", 3*G, false)
	w4.parentScopeID = parent.scopeID
	w4.enqueued = now

	queue := queueOf(server, parent, w1, w2, head, fast, w3, w4)
	queue.outstanding, queue.cpuOutstanding, queue.vramOutstanding, queue.outstandingJobs = rederiveLedgerLocked(queue)

	// Pass 1: head is RAM-blocked (9G < 12G) and aged > 10m.
	// - smallLanePassLocked MUST pause (fast stays queued).
	// - parent P already holds 2 active workers (>=1), so w3 and w4 are NOT exempt
	//   and are held by head's spent bypass budget!
	server.evaluateAdmitQueue(queue)
	requireAdmitQueued(t, head)
	requireAdmitQueued(t, fast)
	requireAdmitQueued(t, w3)
	requireAdmitQueued(t, w4)
	if !w3.heldByHead || !w4.heldByHead {
		t.Fatalf("extra workers w3.heldByHead=%v w4.heldByHead=%v, want true when parent holds >=1 worker behind aged RAM-blocked head", w3.heldByHead, w4.heldByHead)
	}

	// Verify 1-worker/parent deadlock-freedom: suppose a second running parent Q
	// holds 0 active workers and needs 1 worker to finish while another unrelated
	// lease (not parent Q) keeps available = 9G < 12G. Q's FIRST worker MUST stay
	// exempt, while Q's SECOND worker in the same pass MUST be held!
	parentQ := tierJob(8, "parent-q", "sess-q", 1*G, false)
	parentQ.state = admitGranted
	parentQ.accounted = true
	parentQ.grantedAt = now.Add(-15 * time.Minute)
	qw1 := tierJob(9, "qw1", "sess-q", 2*G, false)
	qw1.parentScopeID = parentQ.scopeID
	qw1.enqueued = now
	qw2 := tierJob(10, "qw2", "sess-q", 2*G, false)
	qw2.parentScopeID = parentQ.scopeID
	qw2.enqueued = now
	queue.waiters = append(queue.waiters, parentQ, qw1, qw2)
	queue.outstanding, queue.cpuOutstanding, queue.vramOutstanding, queue.outstandingJobs = rederiveLedgerLocked(queue)

	server.evaluateAdmitQueue(queue)
	waitAdmitGrant(t, qw1)     // 1st worker for parentQ is exempt so suite drains without deadlock
	requireAdmitQueued(t, qw2) // 2nd worker for parentQ is NOT exempt!
	requireAdmitQueued(t, fast)
	requireAdmitQueued(t, w3)

	// Now running workers drain (w1, w2, qw1 finish -> only parents 2G remain,
	// available = 14G >= 12G). Even with fast-lane job still queued, aged head
	// MUST be admitted immediately!
	endLease(queue, w1)
	endLease(queue, w2)
	endLease(queue, qw1)
	server.evaluateAdmitQueue(queue)
	waitAdmitGrant(t, head)
}

// WP-6c (RANT-143): blocking `--exclusive` requests enforce a real daemon-side
// drain deadline (`admitExclusiveWaitCeiling()` default 5m, env-overridable),
// returning E_ADMIT_SATURATED naming the oldest blocking running scopes and
// immediately unblocking queued peer sessions.
func TestWP6cExclusiveDrainDeadlineNamesBlockersAndUnblocksPeers(t *testing.T) {
	if admitExclusiveWaitCeilingDefault != 5*time.Minute {
		t.Fatalf("admitExclusiveWaitCeilingDefault=%v, want 5m", admitExclusiveWaitCeilingDefault)
	}
	t.Setenv("AIRA_ADMIT_EXCLUSIVE_WAIT_CEILING", "2m")
	if got := admitExclusiveWaitCeiling(); got != 2*time.Minute {
		t.Fatalf("admitExclusiveWaitCeiling()=%v, want 2m from env override", got)
	}

	const maximum = int64(32) << 30
	now := time.Unix(940_000, 0)
	server := NewServer(Paths{})
	server.stopping = make(chan struct{})
	server.admitNow = func() time.Time { return now }
	server.admitSliceHeadroomBase = 0
	server.admitSliceHeadroomSupervisor = 0
	server.admitReadMemory = func(string) (int64, int64, int64, bool, string) {
		return 0, maximum, 0, true, ""
	}
	server.admitResolveSlice = func(string) (string, bool, string) { return "/slice", true, "" }

	// Two long-lived blocking scopes: caddy-demo (102h) and la-vite10 (50h).
	caddy := &admitWaiter{
		seq: 1, reserve: 1 << 30, state: admitGranted, accounted: true,
		scopeID: exclusiveScopeID(t, "caddy-demo", 1001), name: "caddy-demo", owner: "mark",
		grantedAt: now.Add(-102 * time.Hour), grantedCh: make(chan struct{}),
	}
	vite := &admitWaiter{
		seq: 2, reserve: 1 << 30, state: admitGranted, accounted: true,
		scopeID: exclusiveScopeID(t, "la-vite10", 1002), name: "la-vite10", owner: "mark",
		grantedAt: now.Add(-50 * time.Hour), grantedCh: make(chan struct{}),
	}
	// A peer session waiting behind the exclusive drain.
	peer := &admitWaiter{
		seq: 3, reserve: 1 << 30, state: admitQueued,
		scopeID: exclusiveScopeID(t, "peer-job", 1003), name: "peer-job", owner: "other",
		enqueued: now, grantedCh: make(chan struct{}),
	}

	queue := &sliceQueue{
		path: "/slice", kick: make(chan struct{}, 1), stop: make(chan struct{}),
		stopped: make(chan struct{}), poll: time.Hour, server: server,
		waiters: []*admitWaiter{caddy, vite, peer}, seq: 3,
	}
	queue.outstanding, queue.cpuOutstanding, queue.vramOutstanding, queue.outstandingJobs = rederiveLedgerLocked(queue)
	registerAdmitQueue(server, queue)

	var seenBudget atomic.Int64
	fire := make(chan time.Time, 1)
	server.admitAfter = func(d time.Duration) <-chan time.Time {
		seenBudget.Store(int64(d))
		return fire
	}

	serverConn, clientConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer serverConn.Close()
		// Blocking exclusive request (no max_wait_ms sent, matching S13 client).
		server.admitConnection(serverConn, map[string]any{
			"slice":     "aira.slice",
			"reserve":   int64(2 << 30),
			"pinned":    true,
			"exclusive": true,
			"scope_id":  exclusiveScopeID(t, "bench", 1004),
			"name":      "bench",
			"owner":     "mark",
		})
	}()
	t.Cleanup(func() {
		_ = clientConn.Close()
		select {
		case <-done:
		case <-testdeadline.After(5 * time.Second):
			t.Error("admitConnection did not exit")
		}
	})

	// Wait for the exclusive waiter to enqueue and install its deadline.
	waitDeadline := time.Now().Add(testdeadline.Wait(5 * time.Second))
	for time.Now().Before(waitDeadline) {
		if seenBudget.Load() > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if got := time.Duration(seenBudget.Load()); got != 2*time.Minute {
		t.Fatalf("exclusive drain deadline=%v, want 2m (from admitExclusiveWaitCeiling)", got)
	}

	// While draining, peer MUST be blocked by the exclusive gate.
	server.evaluateAdmitQueue(queue)
	requireStillQueued(t, queue, peer, "peer during active exclusive drain")

	// Fire the exclusive drain deadline!
	fire <- now.Add(2 * time.Minute)

	var frame ResponseFrame
	if err := readFrame(clientConn, &frame); err != nil {
		t.Fatalf("readFrame: %v", err)
	}
	if frame.OK || frame.Code != CodeAdmitSaturated {
		t.Fatalf("frame=%+v, want E_ADMIT_SATURATED", frame)
	}
	var rej admitRejection
	if err := json.Unmarshal(frame.Data, &rej); err != nil {
		t.Fatalf("unmarshal rejection: %v", err)
	}
	if rej.Exclusive != admitExclusiveDraining {
		t.Fatalf("rejection.Exclusive=%q, want %q", rej.Exclusive, admitExclusiveDraining)
	}
	wantBlockers := "caddy-demo (102h), la-vite10 (50h)"
	if got := strings.Join(rej.BlockingScopes, ", "); got != wantBlockers {
		t.Fatalf("BlockingScopes=%q, want %q", got, wantBlockers)
	}
	if !strings.Contains(frame.Error, "caddy-demo (102h)") || !strings.Contains(frame.Error, "la-vite10 (50h)") {
		t.Fatalf("frame.Error=%q does not name blocking scopes", frame.Error)
	}

	// Exclusive waiter is removed immediately -> peer is now unblocked and
	// granted on the very next pass!
	server.evaluateAdmitQueue(queue)
	requireGranted(t, queue, peer, "peer after exclusive drain deadline expired")
}

// WP-4 (daemon wiring): EstimateMemoryReserveWithFallback fires when exact
// SampleCount < 3 (including 1 or 2 exact samples!) && OOMCount == 0, emitting
// an `estimate:family:` basis, and admitHistoryTimeout is 1s.
func TestWP4EstimateMemoryReserveWithFallbackOnInsufficientExactSamples(t *testing.T) {
	if admitHistoryTimeout != time.Second {
		t.Fatalf("admitHistoryTimeout=%v, want 1s", admitHistoryTimeout)
	}
	dir := t.TempDir()
	db, err := store.OpenDB(filepath.Join(dir, "state.db"), filepath.Join(dir, "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	repo := "fedcba9876543210"
	now := time.Now().UTC()

	// Seed 3 clean samples under command_key="codex" in worktree A.
	peakFam := int64(2 << 30)
	anonFam := int64(1500 << 20)
	for i := 0; i < 3; i++ {
		if err := db.RecordConfinePeak(ctx, store.ResourcePeakObservation{
			Kind: store.ResourcePeakKindConfine, Repo: repo,
			Signature:  "/wt/a/codex\x00-o\x00/tmp/a.txt",
			CommandKey: "codex",
			Peak:       &peakFam, AnonPeak: &anonFam,
			At: now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Seed 1 clean exact sample in worktree B (SampleCount=1 < 3, OOMCount=0)
	// with a smaller peak (500M) so family history MUST win instead of hitting
	// `fallback:insufficient-samples`.
	peakExact := int64(500 << 20)
	anonExact := int64(400 << 20)
	if err := db.RecordConfinePeak(ctx, store.ResourcePeakObservation{
		Kind: store.ResourcePeakKindConfine, Repo: repo,
		Signature:  "/wt/b/codex\x00-o\x00/tmp/b.txt",
		CommandKey: "codex",
		Peak:       &peakExact, AnonPeak: &anonExact,
		At: now.Add(10 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(Paths{})
	server.db = db

	req := admitRequest{
		reserve:    1 << 30,
		repo:       repo,
		signature:  "/wt/b/codex\x00-o\x00/tmp/b.txt",
		commandKey: "codex",
	}
	server.populateAdmitPeakStats(&req)
	reserve, basis := server.resolveAdmitReserve(req, 64<<30)
	if !strings.HasPrefix(basis, "estimate:family:") {
		t.Fatalf("basis=%q (reserve=%d), want estimate:family:... when exact SampleCount=1 < 3", basis, reserve)
	}
	wantReserve := runner.GrowByAnonMargin(anonFam)
	if reserve < wantReserve {
		t.Fatalf("reserve=%d (%s), want >= %d from family history", reserve, basis, wantReserve)
	}
	// Booking stays derived from clean anon peak (decoupled from cap).
	if booking := server.admitBookingFor(req, reserve); booking != anonFam {
		t.Fatalf("admitBookingFor=%d, want %d (family MaxCleanAnonPeak)", booking, anonFam)
	}
}

// WP-2 (daemon wiring): admitBookingFor keeps booked_bytes derived from
// MaxCleanAnonPeak while resolveAdmitReserve returns EffectiveCleanReserve,
// clamped to SliceFittedReserve(ceiling) when GrowByAnonMargin(anonPeak) <= ceiling,
// and left unclamped (honestly over ceiling) when GrowByAnonMargin(anonPeak) > ceiling.
func TestWP2DecoupledCapVsBookingAndSliceCeilingClamp(t *testing.T) {
	const MiB = int64(1) << 20
	const GiB = int64(1) << 30

	// Shape 1 (RANT-207): 54M anon, 277M file-backed cap -> 277M cap, 54M booking.
	stats207 := runner.PeakRSSStats{
		TotalCount: 4, SampleCount: 4,
		PeakMax: 277 * MiB, MaxCleanPeak: 277 * MiB,
		CleanAnonSampleCount: 4, MaxCleanAnonPeak: 54 * MiB,
		EffectiveCleanReserve: 277 * MiB, EffectiveCleanUsedAnon: true, EffectiveCleanPeak: 54 * MiB,
	}
	server := fittedServer(t, staticHistory(stats207))
	req := admitRequest{reserve: GiB, signature: "psy2-golden1"}
	server.populateAdmitPeakStats(&req)
	capBytes, basis := server.resolveAdmitReserve(req, 16*GiB)
	if capBytes != 277*MiB {
		t.Fatalf("cap=%d (%s), want 277 MiB", capBytes, basis)
	}
	if booked := server.admitBookingFor(req, capBytes); booked != 54*MiB {
		t.Fatalf("booked=%d, want 54 MiB (MaxCleanAnonPeak decoupled from 277 MiB cap)", booked)
	}

	// Shape 2: EffectiveCleanReserve (1.5G) > ceiling (1G), but
	// GrowByAnonMargin(500M) = 600M <= 1G -> clamp cap to SliceFittedReserve(1G),
	// keep booking at 500M.
	statsClampable := runner.PeakRSSStats{
		TotalCount: 4, SampleCount: 4,
		PeakMax: 1536 * MiB, MaxCleanPeak: 1536 * MiB,
		CleanAnonSampleCount: 4, MaxCleanAnonPeak: 500 * MiB,
		EffectiveCleanReserve: 1536 * MiB, EffectiveCleanUsedAnon: true, EffectiveCleanPeak: 500 * MiB,
	}
	serverClamp := fittedServer(t, staticHistory(statsClampable))
	reqClamp := admitRequest{reserve: GiB, signature: "clampable"}
	serverClamp.populateAdmitPeakStats(&reqClamp)
	clampedCap, clampedBasis := serverClamp.resolveAdmitReserve(reqClamp, GiB)
	wantFit := runner.SliceFittedReserve(GiB)
	if clampedCap != wantFit || !strings.Contains(clampedBasis, ",ceiling-clamped") {
		t.Fatalf("clamped cap=%d basis=%q, want %d with ,ceiling-clamped", clampedCap, clampedBasis, wantFit)
	}
	if booked := serverClamp.admitBookingFor(reqClamp, clampedCap); booked != 500*MiB {
		t.Fatalf("clamped booked=%d, want 500 MiB", booked)
	}

	// Shape 3: GrowByAnonMargin(900M) = 1080M > ceiling (1G) -> MUST NOT clamp,
	// stays > ceiling so admission honestly refuses E_ADMIT_TOO_LARGE.
	statsTooBig := runner.PeakRSSStats{
		TotalCount: 4, SampleCount: 4,
		PeakMax: 1536 * MiB, MaxCleanPeak: 1536 * MiB,
		CleanAnonSampleCount: 4, MaxCleanAnonPeak: 900 * MiB,
		EffectiveCleanReserve: 1536 * MiB, EffectiveCleanUsedAnon: true, EffectiveCleanPeak: 900 * MiB,
	}
	serverBig := fittedServer(t, staticHistory(statsTooBig))
	reqBig := admitRequest{reserve: GiB, signature: "too-big"}
	serverBig.populateAdmitPeakStats(&reqBig)
	bigCap, bigBasis := serverBig.resolveAdmitReserve(reqBig, GiB)
	if bigCap != 1536*MiB || strings.Contains(bigBasis, "ceiling-clamped") {
		t.Fatalf("unclampable cap=%d basis=%q, want 1536 MiB without ceiling-clamped", bigCap, bigBasis)
	}
}
