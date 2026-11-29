package daemon

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"aira/internal/runner"
)

// verifies: AIRA-385 P1-8 — NewServer(Paths{}) and &Server{} keep smallLaneCap=0
// (smallLaneOn()==false) so raw-ceiling unit tests are untouched, while
// smallLaneConfigFromEnv() defaults unset AIRA_DAEMON_SMALL_LANE to 4 GiB / 1 GiB
// and "off" sets 0.
func TestAIRA385DefaultOnSmallLaneEnvAndZeroValueServer(t *testing.T) {
	if (&Server{}).smallLaneOn() {
		t.Fatal("zero-value &Server{} must keep smallLaneOn()==false")
	}
	if NewServer(Paths{}).smallLaneOn() {
		t.Fatal("NewServer(Paths{}) must keep smallLaneOn()==false")
	}

	t.Setenv("AIRA_DAEMON_SMALL_LANE", "")
	t.Setenv("AIRA_DAEMON_SMALL_LANE_JOB_MAX", "")
	capBytes, jobMax, err := smallLaneConfigFromEnv()
	if err != nil {
		t.Fatalf("unset env smallLaneConfigFromEnv: %v", err)
	}
	if capBytes != 4<<30 || jobMax != 1<<30 {
		t.Fatalf("unset env got (%d, %d), want (4 GiB, 1 GiB)", capBytes, jobMax)
	}

	t.Setenv("AIRA_DAEMON_SMALL_LANE", "off")
	capBytes, jobMax, err = smallLaneConfigFromEnv()
	if err != nil || capBytes != 0 || jobMax != 0 {
		t.Fatalf("off env got (%d, %d, %v), want (0, 0, nil)", capBytes, jobMax, err)
	}
}

// verifies: AIRA-385 §4.3 (a) — an idle session's 1st queued job beats a busy
// session's 2nd..Nth queued jobs (round = activeJobs[owner] + k).
func TestAIRA385FairShareIdleSessionBeatsBusySessionQueuedBacklog(t *testing.T) {
	now := time.Unix(385100, 0)
	server := queueOrderServer(t, 64*qGiB, &now)

	activeA := tierJob(1, "a1-running", "sess-a", 8*qGiB, false)
	activeA.state = admitGranted
	activeA.accounted = true
	activeA.grantedAt = now.Add(-10 * time.Second)

	a2 := tierJob(2, "a2", "sess-a", 8*qGiB, false)
	a3 := tierJob(3, "a3", "sess-a", 8*qGiB, false)
	b1 := tierJob(4, "b1", "sess-b", 8*qGiB, false)
	b2 := tierJob(5, "b2", "sess-b", 8*qGiB, false)

	queue := queueOf(server, activeA, a2, a3, b1, b2)
	// sess-a has activeJobs=1 -> a2 round=1, a3 round=2 (firstOwnerSeq=2)
	// sess-b has activeJobs=0 -> b1 round=0, b2 round=1 (firstOwnerSeq=4)
	// Order: b1 (round 0), a2 (round 1, firstSeq 2), b2 (round 1, firstSeq 4), a3 (round 2).
	if got := namesOf(admitOrderLocked(queue, nil)); got != "b1,a2,b2,a3" {
		t.Fatalf("order=%s, want b1,a2,b2,a3", got)
	}
}

// verifies: AIRA-385 §4.3 (b) — multi-session round-robin interleaving A1, B1, A2, B2
// within each (session_tier, job_priority) bucket while preserving tier precedence.
func TestAIRA385FairShareMultiSessionRoundRobinWithinBuckets(t *testing.T) {
	now := time.Unix(385200, 0)
	server := queueOrderServer(t, 64*qGiB, &now)

	a1 := tierJob(1, "A1", "alice", 4*qGiB, false)
	a2 := tierJob(2, "A2", "alice", 4*qGiB, false)
	a3 := tierJob(3, "A3", "alice", 4*qGiB, false)
	b1 := tierJob(4, "B1", "bob", 4*qGiB, false)
	b2 := tierJob(5, "B2", "bob", 4*qGiB, false)
	hi1 := tierJob(6, "H1", "vip1", 4*qGiB, false)
	hi2 := tierJob(7, "H2", "vip1", 4*qGiB, false)
	hiB1 := tierJob(8, "HB1", "vip2", 4*qGiB, false)

	queue := queueOf(server, a1, a2, a3, b1, b2, hi1, hi2, hiB1)
	tiers := map[string]sessionTier{"vip1": tierHigh, "vip2": tierHigh}
	if got := namesOf(admitOrderLocked(queue, tiers)); got != "H1,HB1,H2,A1,B1,A2,B2,A3" {
		t.Fatalf("order=%s, want H1,HB1,H2,A1,B1,A2,B2,A3", got)
	}
}

// verifies: AIRA-385 §4.3 (c) / AIRA-381 I6 — fairShareOwner reads exclusively
// the attested @owner suffix in scopeID; a spoofed w.owner without @owner in
// scopeID cannot poison a victim's activeJobs count or game fair-share rounds.
func TestAIRA385FairShareIgnoresSpoofedUnattestedOwner(t *testing.T) {
	now := time.Unix(385300, 0)
	server := queueOrderServer(t, 64*qGiB, &now)

	// Granted lease with ownerless scopeID but spoofed w.owner = "victim".
	spoofedGranted := tierJob(1, "spoof-active", "", 4*qGiB, false)
	spoofedGranted.owner = "victim"
	spoofedGranted.state = admitGranted
	spoofedGranted.accounted = true

	// victim's real first job (seq 2) vs attacker's real first job (seq 3).
	// If spoofedGranted poisoned activeJobs["victim"]=1, attacker (round 0) would
	// jump ahead of victim (round 1). With attested scopeID parsing, both are round 0
	// and victim (seq 2) stays ahead of attacker (seq 3).
	victim1 := tierJob(2, "victim1", "victim", 4*qGiB, false)
	attacker1 := tierJob(3, "attacker1", "attacker", 4*qGiB, false)

	// Spoofed queued waiter claiming w.owner = "fresh" without @fresh in scopeID:
	// treated as owner=="" -> (round 0, firstOwnerSeq=seq=4), after seq 2 and seq 3.
	spoofedQueued := tierJob(4, "spoof-queued", "", 4*qGiB, false)
	spoofedQueued.owner = "fresh"

	queue := queueOf(server, spoofedGranted, victim1, attacker1, spoofedQueued)
	if got := namesOf(admitOrderLocked(queue, nil)); got != "victim1,attacker1,spoof-queued" {
		t.Fatalf("order=%s, want victim1,attacker1,spoof-queued", got)
	}
}

// verifies: AIRA-385 §4.2 & §4.3 (d) — worker-admit / confine-reserve sub-reservations
// are exempt from fair-share (round=0 ahead of busy sessions' queued jobs, and
// granted workers do not increment activeJobs[owner]) AND exempt from the standing floor.
func TestAIRA385SubReservationsExemptFromFairShareAndStandingFloor(t *testing.T) {
	now := time.Unix(385400, 0)
	current := int64(0)
	const maximum = 32 * gib // fastRAMFloor = min(4 GiB, 32/8 GiB) = 4 GiB
	server := laneServer(t, maximum, &current, &now)
	server.smallLaneCap = 4 * gib
	server.smallLaneJobMax = 1 * gib
	server.admitSliceHeadroomBase = 0
	server.admitSliceHeadroomSupervisor = 0

	// Parent suite for sess-a is running (activeJobs["sess-a"] = 1), plus 3 running
	// worker sub-reservations (must NOT inflate activeJobs["sess-a"] beyond 1).
	parent := tierJob(1, "parent", "sess-a", 1*gib, false)
	parent.state = admitGranted
	parent.accounted = true
	parent.grantedAt = now.Add(-2 * time.Minute) // aged into non-fast occupancy

	w1 := tierJob(2, "w1", "sess-a", 9*gib, false)
	w1.parentScopeID = parent.scopeID
	w1.state = admitGranted
	w1.accounted = true
	w1.grantedAt = now.Add(-10 * time.Second)

	w2 := tierJob(3, "w2", "sess-a", 9*gib, false)
	w2.parentScopeID = parent.scopeID
	w2.state = admitGranted
	w2.accounted = true
	w2.grantedAt = now.Add(-10 * time.Second)

	w3 := tierJob(4, "w3", "sess-a", 9*gib, false)
	w3.parentScopeID = parent.scopeID
	w3.state = admitGranted
	w3.accounted = true
	w3.grantedAt = now.Add(-10 * time.Second)

	// Total held = 1 + 9 + 9 + 9 = 28 GiB on a 32 GiB slice (remaining = 4 GiB == fastRAMFloor).
	// Queued: sess-a's 2nd job (round=1) and a worker sub-reservation of 4 GiB (round=0, exempt from floor).
	a2 := tierJob(5, "a2", "sess-a", 4*gib, false)
	subQueued := tierJob(6, "w4-sub", "sess-a", 4*gib, false)
	subQueued.parentScopeID = parent.scopeID

	queue := queueOf(server, parent, w1, w2, w3, a2, subQueued)
	if got := namesOf(admitOrderLocked(queue, nil)); got != "w4-sub,a2" {
		t.Fatalf("sub-reservation must stay round=0 ahead of busy session's round=1 job: got %s", got)
	}

	server.evaluateAdmitQueue(queue)
	if subQueued.state != admitGranted {
		t.Fatalf("sub-reservation must be exempt from standing floor and fit remaining 4 GiB; state=%v blocked=%v", subQueued.state, subQueued.blocked)
	}
	if a2.state != admitQueued {
		t.Fatalf("a2 must remain queued; state=%v", a2.state)
	}
}

// verifies: AIRA-385 §4.1 — laneKindOf allows aitest-parent signatures, and
// enqueueResolvedConfineAdmit classifies fastProven, fastProvisional, and fastNone
// from timeoutMS and PeakRSSStats.
func TestAIRA385DurationBoundedFastClassificationAndAitestParent(t *testing.T) {
	if !laneKindOf("aitest-parent:0123456789abcdef") {
		t.Fatal("laneKindOf must allow short aitest-parent signatures")
	}
	if laneKindOf("") {
		t.Fatal("laneKindOf must reject empty signatures")
	}

	now := time.Unix(385500, 0)
	current := int64(0)
	server := laneServer(t, 32*gib, &current, &now)
	server.smallLaneCap = 4 * gib
	server.smallLaneJobMax = 1 * gib

	cases := []struct {
		name      string
		sig       string
		cpu       int64
		timeoutMS int64
		stats     runner.PeakRSSStats
		want      admitFastClass
	}{
		{
			name:  "no_history_no_timeout_is_provisional",
			sig:   "sig-fresh",
			cpu:   1,
			stats: runner.PeakRSSStats{TotalCount: 0},
			want:  fastProvisional,
		},
		{
			name:      "short_timeout_overrides_slow_history_to_proven",
			sig:       "sig-slow-capped",
			cpu:       2,
			timeoutMS: 45_000,
			stats:     runner.PeakRSSStats{TotalCount: 5, SampleCount: 5, P80WallMS: 180_000},
			want:      fastProven,
		},
		{
			name:  "short_p80_history_is_proven",
			sig:   "aitest-parent:short-suite",
			cpu:   1,
			stats: runner.PeakRSSStats{TotalCount: 4, SampleCount: 4, P80WallMS: 12_000},
			want:  fastProven,
		},
		{
			name:  "slow_p80_without_short_timeout_is_none",
			sig:   "sig-slow",
			cpu:   1,
			stats: runner.PeakRSSStats{TotalCount: 4, SampleCount: 4, P80WallMS: 90_000},
			want:  fastNone,
		},
		{
			name:      "long_timeout_without_short_history_is_none",
			sig:       "sig-long-timeout",
			cpu:       1,
			timeoutMS: 120_000,
			stats:     runner.PeakRSSStats{TotalCount: 0},
			want:      fastNone,
		},
		{
			name:      "cpu_above_2_is_none",
			sig:       "sig-wide-cpu",
			cpu:       3,
			timeoutMS: 10_000,
			stats:     runner.PeakRSSStats{TotalCount: 4, SampleCount: 4, P80WallMS: 5_000},
			want:      fastNone,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scopeID := queuedTestID("job", 9500+i)
			req := admitRequest{
				slice:       runner.DefaultConfineSlice,
				reserve:     512 * mib,
				cpu:         tc.cpu,
				hasCPU:      true,
				cpuPinned:   true,
				timeoutMS:   tc.timeoutMS,
				signature:   tc.sig,
				scopeID:     scopeID,
				name:        "job",
				owner:       "session-a",
				statsLoaded: true,
				stats:       tc.stats,
			}
			_, waiter, _, err := server.enqueueResolvedConfineAdmit("/slice", 512*mib, "pinned:client", 32*gib, req)
			if err != nil {
				t.Fatalf("enqueue: %v", err)
			}
			if got := waiter.effectiveFastClass(server.smallLaneJobMax); got != tc.want {
				t.Fatalf("effectiveFastClass=%v (raw=%v), want %v", got, waiter.fastClass, tc.want)
			}
		})
	}
}

// verifies: AIRA-385 §4.2 — standing floor withholds only UNCLAIMED fast RAM/CPU
// from non-fast jobs when non-fast occupancy is non-zero, while exempting the
// first ungated job-level waiter on an empty non-fast slice.
func TestAIRA385StandingFloorUnclaimedDeductionAndEmptyNonFastExemption(t *testing.T) {
	now := time.Unix(385600, 0)
	current := int64(0)
	const maximum = 32 * gib // fastRAMFloor = min(4 GiB, 32/8 GiB) = 4 GiB
	server := laneServer(t, maximum, &current, &now)
	server.smallLaneCap = 4 * gib
	server.smallLaneJobMax = 1 * gib
	server.admitSliceHeadroomBase = 0
	server.admitSliceHeadroomSupervisor = 0

	// 1. Empty non-fast slice (only a 1 GiB fast lease running): a single 30 GiB
	// non-fast job needs part of the 4 GiB floor (30 + 1 = 31 <= 32) and is EXEMPT
	// as the first ungated job-level waiter while nonFastEmpty == true.
	fastHeld := laneLease(1, 1*gib)
	fastHeld.grantedAt = now.Add(-5 * time.Second)
	soloBig := laneJob(2, 30*gib, now)
	q1 := queueOf(server, fastHeld, soloBig)
	server.evaluateAdmitQueue(q1)
	if soloBig.state != admitGranted {
		t.Fatalf("first ungated job on empty non-fast slice must be exempt from standing floor; state=%v", soloBig.state)
	}

	// 2. Non-empty non-fast slice: 20 GiB non-fast lease + 1 GiB fast lease (total=21 GiB).
	// Unclaimed fast floor = 4 GiB - 1 GiB = 3 GiB (NOT 4 GiB — no double subtraction!).
	// Effective walk ceiling = 32 - 3 = 29 GiB -> available for non-fast = 29 - 21 = 8 GiB.
	// An 8 GiB non-fast job FITS (proving unclaimedFastRAM=3 GiB, whereas double-subtracting 4 GiB would leave 7 GiB and fail!),
	// while a 9 GiB non-fast job is withheld so 3 GiB stays open for incoming fast jobs.
	mainHeld := laneLease(10, 20*gib)
	mainHeld.grantedAt = now.Add(-10 * time.Second)
	fastHeld2 := laneLease(11, 1*gib)
	fastHeld2.grantedAt = now.Add(-5 * time.Second)
	nonFastTooBigForFloor := laneJob(12, 9*gib, now)
	q2 := queueOf(server, mainHeld, fastHeld2, nonFastTooBigForFloor)
	server.evaluateAdmitQueue(q2)
	if nonFastTooBigForFloor.state != admitQueued {
		t.Fatalf("9 GiB non-fast job must be withheld to preserve 3 GiB unclaimed fast floor; state=%v", nonFastTooBigForFloor.state)
	}

	nonFastExactFit := laneJob(13, 8*gib, now)
	q3 := queueOf(server, mainHeld, fastHeld2, nonFastExactFit)
	server.evaluateAdmitQueue(q3)
	if nonFastExactFit.state != admitGranted {
		t.Fatalf("8 GiB non-fast job must fit when 1 GiB of the 4 GiB floor is already claimed (no double subtraction); state=%v", nonFastExactFit.state)
	}
}

// verifies: AIRA-385 §4.2 (e) — dynamic fast-cushion expansion into physicalFree
// for fastProven jobs (respecting discountSpent and safetyFloor), Dynamic Guard G
// when ref waits solely on fast occupancy, rapid contraction to 4 GiB floor when
// current grows, and 60s aging out of laneOccupancy without compounding overcommit.
func TestAIRA385ElasticFastExpansionGuardGContractionAnd60sAging(t *testing.T) {
	now := time.Unix(385700, 0)
	current := int64(4 * gib) // real anonymous/cgroup usage is only 4 GiB!
	const maximum = 40 * gib  // safetyFloor = max(8 GiB, 40/5 GiB) = 8 GiB
	server := laneServer(t, maximum, &current, &now)
	server.smallLaneCap = 4 * gib
	server.smallLaneJobMax = 1 * gib
	server.admitSliceHeadroomBase = 0
	server.admitSliceHeadroomSupervisor = 0

	// Phase 1: Two 18 GiB non-fast leases book 36 GiB on a 40 GiB slice, using only
	// 4 GiB physical RAM -> physicalFree = 36 GiB, unclaimedPhysical = 36 GiB,
	// slackBorrow = min(12 GiB, (36 - 8)/2 = 14 GiB) = 12 GiB -> fastCap = 16 GiB!
	// A 16 GiB queued head `ref` does NOT wait solely on fast occupancy (36 + 16 = 52 > 40).
	// Queue 6 fastProvisional jobs (1 GiB each) and 6 fastProven jobs (1 GiB each):
	// - First 4 fastProvisional fill smallLaneCap (4 GiB); 5th & 6th fastProvisional get laneWait="full" (provisional slackBorrow=0).
	// - Next 6 fastProven expand into slackBorrow up to 10 GiB total fast occupancy (outstanding = 36 + 10 = 46 <= 40 + 12 = 52)!
	m1 := laneLease(1, 18*gib)
	m1.grantedAt = now.Add(-5 * time.Minute)
	m2 := laneLease(2, 18*gib)
	m2.grantedAt = now.Add(-5 * time.Minute)
	ref := laneJob(3, 16*gib, now)

	var provJobs, provenJobs []*admitWaiter
	seq := int64(3)
	for i := 0; i < 6; i++ {
		seq++
		w := laneJob(seq, 1*gib, now)
		w.fastClass = fastProvisional
		provJobs = append(provJobs, w)
	}
	for i := 0; i < 6; i++ {
		seq++
		w := laneJob(seq, 1*gib, now)
		w.fastClass = fastProven
		provenJobs = append(provenJobs, w)
	}

	all := append([]*admitWaiter{m1, m2, ref}, provJobs...)
	all = append(all, provenJobs...)
	queue := queueOf(server, all...)
	server.evaluateAdmitQueue(queue)

	for i, w := range provJobs {
		if i < 4 {
			requireLaneGranted(t, w, true)
		} else {
			requireLaneGranted(t, w, false)
			requireLaneWait(t, w, laneWaitFull)
		}
	}
	for _, w := range provenJobs {
		requireLaneGranted(t, w, true)
	}
	requireS(t, server, queue, 10*gib)

	// Phase 2: Contraction when `current` grows! Suppose live memory jumps to 32 GiB
	// -> physicalFree = 8 GiB == safetyFloor -> slackBorrow drops immediately to 0 -> fastCap = 4 GiB.
	// Another fastProven 1 GiB job arrives and is immediately stopped at fastCap ("full").
	current = 32 * gib
	seq++
	blockedByContraction := laneJob(seq, 1*gib, now)
	blockedByContraction.fastClass = fastProven
	addWaiters(queue, blockedByContraction)
	server.evaluateAdmitQueue(queue)
	requireLaneGranted(t, blockedByContraction, false)
	requireLaneWait(t, blockedByContraction, laneWaitFull)

	// Phase 3: 60s aging WITHOUT compounding overcommit!
	// Restore current = 4 GiB (slackBorrow = 12 GiB, max total outstanding = 40 + 12 = 52 GiB).
	// Advance clock by 61s so all 10 GiB of earlier fast leases age out of `smallLease`
	// (laneOccupancy drops to 0, non-fast/aged + main = 46 GiB outstanding).
	// Queue 8 new 1 GiB fastProven jobs:
	// Even though fastCap is 16 GiB and laneOccupancy is 0, total ledger outstanding is
	// ALREADY 46 GiB and bounded by 40 + 12 = 52 GiB, so AT MOST 6 GiB (46 + 6 = 52 GiB)
	// may be granted — aging waves NEVER compound overcommit past ceiling + slackBorrow!
	current = 4 * gib
	endLease(queue, blockedByContraction)
	now = now.Add(61 * time.Second)
	requireS(t, server, queue, 0)

	var wave2 []*admitWaiter
	for i := 0; i < 8; i++ {
		seq++
		w := laneJob(seq, 1*gib, now)
		w.fastClass = fastProven
		wave2 = append(wave2, w)
	}
	addWaiters(queue, wave2...)
	server.evaluateAdmitQueue(queue)

	grantedWave2 := 0
	for _, w := range wave2 {
		if w.state == admitGranted {
			grantedWave2++
		}
	}
	if grantedWave2 != 6 {
		t.Fatalf("wave2 granted=%d, want exactly 6 (total outstanding %d GiB capped at ceiling+slackBorrow=52 GiB)",
			grantedWave2, queue.outstanding/gib)
	}
	if queue.outstanding != 52*gib {
		t.Fatalf("queue.outstanding=%d GiB, want 52 GiB", queue.outstanding/gib)
	}

	// Phase 4: Dynamic Guard G!
	// On a fresh 40 GiB slice with 20 GiB non-fast held (current=4 GiB) and a 20 GiB
	// head `refSolelyOnFast`, `ref` WOULD fit if fastOcc were 0 (20 + 20 <= 40).
	// Therefore Guard G stays engaged (slackBorrow=0) and refuses any fastProven grant
	// that would push occ.pins + ref.reserve > 40 GiB (`laneWait="kept"`).
	qGuard := queueOf(server)
	mSolo := laneLease(100, 20*gib)
	mSolo.grantedAt = now.Add(-5 * time.Minute)
	fast1 := laneLease(101, 1*gib)
	fast1.grantedAt = now.Add(-5 * time.Second)
	refSolely := laneJob(102, 20*gib, now) // 20 (mSolo) + 20 (ref) == 40 -> waits SOLELY on fast1!
	fastBlockedByG := laneJob(103, 1*gib, now)
	fastBlockedByG.fastClass = fastProven
	addWaiters(qGuard, mSolo, fast1, refSolely, fastBlockedByG)

	// Note: admitCouldFitBesideLocked checks ref.reserve (20 GiB) + occ.pins (1 + 1 = 2 GiB) <= 40 -> 22 <= 40 fits!
	// Wait: make refSolely = 39 GiB on a fresh slice where nonFastBooked = 0 and fast1 = 2 GiB!
	// Let's verify: nonFastBooked=0 + refSolely(39 GiB) <= 40 GiB -> refSolely waits SOLELY on fast occupancy!
	// With fast1 = 1 GiB + fast2 = 1 GiB (occ = 2 GiB), a 3rd fastProven 1 GiB job makes occ.pins = 3 GiB,
	// so 39 + 3 = 42 > 40 -> Guard G blocks with laneWaitKept!
	qGuard2 := queueOf(server)
	f1 := laneLease(201, 1*gib)
	f1.grantedAt = now.Add(-5 * time.Second)
	f2 := laneLease(202, 1*gib)
	f2.grantedAt = now.Add(-5 * time.Second)
	ref39 := laneJob(203, 39*gib, now)
	f3Proven := laneJob(204, 1*gib, now)
	f3Proven.fastClass = fastProven
	addWaiters(qGuard2, f1, f2, ref39, f3Proven)
	spendBudget(qGuard2, ref39, now)
	server.evaluateAdmitQueue(qGuard2)
	requireLaneGranted(t, f3Proven, false)
	requireLaneWait(t, f3Proven, laneWaitKept)
}

// verifies: AIRA-385 [P1-1] — passGrantedPins tracks granted pins across a burst
// in smallLanePassLocked so a burst of five 1 GiB fastProven jobs at current=30 GiB,
// safetyFloor=8 GiB on a 40 GiB slice (unclaimedPhysical=10 GiB) grants at most 2 GiB
// (never breaching safetyFloor), and admitFitWithSlackLocked checks effectiveCurrent.
func TestAIRA385BurstPassGrantedPinsEnforcesSafetyFloorAndEffectiveCurrent(t *testing.T) {
	now := time.Unix(385800, 0)
	current := int64(30 * gib)
	const maximum = 40 * gib // safetyFloor = max(8 GiB, 40/5 GiB) = 8 GiB -> unclaimedPhysical = 10 GiB
	server := laneServer(t, maximum, &current, &now)
	server.smallLaneCap = 4 * gib
	server.smallLaneJobMax = 1 * gib
	server.admitSliceHeadroomBase = 0
	server.admitSliceHeadroomSupervisor = 0

	// Hold 38 GiB in non-fast leases (using 30 GiB physical RAM -> unclaimedPhysical = 10 GiB,
	// slackBorrow = min(12 GiB, (10 - 8)/2) = 1 GiB -> fastCap = 5 GiB, max ledger = 41 GiB).
	// Without passGrantedPins, 3 jobs (38 + 3 = 41 GiB <= 41 GiB) would be granted because each
	// individual 1 GiB reserve <= 2 GiB (unclaimedPhysical - safetyFloor = 10 - 8 = 2 GiB),
	// breaching safetyFloor! With passGrantedPins, AT MOST 2 (2 GiB) are granted!
	m1 := laneLease(1, 38*gib)
	m1.grantedAt = now.Add(-5 * time.Minute)
	var burst []*admitWaiter
	for i := 0; i < 5; i++ {
		w := laneJob(int64(10+i), 1*gib, now)
		w.fastClass = fastProven
		burst = append(burst, w)
	}
	queue := queueOf(server, append([]*admitWaiter{m1}, burst...)...)
	server.evaluateAdmitQueue(queue)

	granted := 0
	for _, w := range burst {
		if w.state == admitGranted {
			granted++
		}
	}
	if granted != 2 {
		t.Fatalf("burst granted=%d (pins=%d GiB), want exactly 2 (2 GiB <= unclaimedPhysical(10G)-safetyFloor(8G))", granted, granted)
	}

	// Also verify admitFitWithSlackLocked enforces effectiveCurrent when effectiveCurrent > queue.outstanding:
	// current = 39.5 GiB, reclaimable = 0, queue.outstanding = 10 GiB, maximum = 40 GiB, slackBorrow = 1 GiB (limit 41 GiB):
	// a 2 GiB waiter has effectiveCurrent(39.5G) + 2G = 41.5G > 41G -> ramFits MUST be false!
	wCheck := laneJob(99, 2*gib, now)
	fitOver := server.admitFitWithSlackLocked(queueOf(server, laneLease(50, 10*gib)), wCheck, 39*gib+512*mib, 40*gib, 0, 1*gib, 20*gib, 8*gib, 0)
	if fitOver.ramFits {
		t.Fatalf("admitFitWithSlackLocked ignored effectiveCurrent > queue.outstanding: %+v", fitOver)
	}
}

// verifies: AIRA-385 [P1-3] — on an empty non-fast slice, a non-head-eligible
// waiter W1 ahead of W2 leaves head == nil and does NOT consume the empty-non-fast
// standing-floor exemption, so W2 is granted instead of starving.
func TestAIRA385EmptyNonFastExemptionNotConsumedByNonHeadWaiter(t *testing.T) {
	now := time.Unix(385850, 0)
	current := int64(0)
	const maximum = 32 * gib
	server := laneServer(t, maximum, &current, &now)
	server.smallLaneCap = 4 * gib
	server.smallLaneJobMax = 1 * gib
	server.admitSliceHeadroomBase = 0
	server.admitSliceHeadroomSupervisor = 0

	// Throttle effectiveMaximum to 30 GiB while static maximum is 32 GiB.
	// fastRAMFloor = min(4 GiB, 30/8 GiB = 3840 MiB) = 3840 MiB.
	server.publishSliceCeilingSnapshot(sliceCeilingSnapshot{
		Mode: sliceCeilingEnforce, SlicePath: "/slice",
		State: sliceCeilingThrottled, Ceiling: 30 * gib, StaticMax: maximum,
	})

	// 1 GiB fast lease running -> nonFastEmpty == true!
	// W1 = 31 GiB (cannot fit even empty 30 GiB throttled slice -> admitCouldFitBesideLocked == false -> head stays nil!).
	// W2 = 28 GiB (fits 30 - 1 = 29 GiB ONLY with the empty-non-fast exemption; would fail 30 - 2.75 - 1 = 26.25 GiB without it!).
	fastHeld := laneLease(1, 1*gib)
	fastHeld.grantedAt = now.Add(-5 * time.Second)
	w1Unfittable := laneJob(2, 31*gib, now)
	w2Fits := laneJob(3, 28*gib, now)

	q := queueOf(server, fastHeld, w1Unfittable, w2Fits)
	server.evaluateAdmitQueue(q)

	requireLaneGranted(t, w1Unfittable, false)
	requireLaneGranted(t, w2Fits, true)
}

// verifies: AIRA-385 [P1-4, P2-2, P2-3, P2-4] —
// (1) LaneEffectiveCapacityBytes is published in snapshot & confine-list and logged on elastic expansion;
// (2) refWaitsSolelyOnFastLocked deducts standing floor when nonFastJobs > 0, and smallLease excludes cpu>2 / vram>0 / fastNone;
// (3) 0ms WallSampleCount >= 1 qualifies as fastProven, and populateAdmitPeakStats reads history when timeoutMS > 60s;
// (4) non-fast waiter withheld solely by the standing fast floor reports blocked_by=["ram","fast-floor"].
func TestAIRA385EffectiveCapacityGuardGZeroWallAndFastFloorDiagnosis(t *testing.T) {
	now := time.Unix(385900, 0)
	current := int64(4 * gib)
	const maximum = 40 * gib // safetyFloor = 8 GiB
	server := laneServer(t, maximum, &current, &now)
	server.smallLaneCap = 4 * gib
	server.smallLaneJobMax = 1 * gib
	server.admitSliceHeadroomBase = 0
	server.admitSliceHeadroomSupervisor = 0

	// (1) Elastic expansion snapshot + grant log: 36 GiB non-fast held at current=4 GiB ->
	// physicalFree = 36 GiB, slackBorrow = min(12 GiB, (36-8)/2=14 GiB) = 12 GiB -> fastCap = 16 GiB!
	m1 := laneLease(1, 36*gib)
	m1.grantedAt = now.Add(-5 * time.Minute)
	proven := laneJob(2, 1*gib, now)
	proven.fastClass = fastProven
	q := queueOf(server, m1, proven)
	server.admitQueue = q

	lines := captureLaneLog(t, func() { server.evaluateAdmitQueue(q) })
	requireLaneGranted(t, proven, true)
	if !strings.Contains(strings.Join(lines, "\n"), "/17179869184 ") { // 16 GiB = 17179869184
		t.Fatalf("expected logSmallLaneGrantLocked to log 16 GiB effective fastCap, got %v", lines)
	}
	snap := server.admitSliceSnapshotFor("/slice", "", nil)
	if snap.laneEffectiveCapacity != 16*gib {
		t.Fatalf("snapshot.laneEffectiveCapacity=%d, want 16 GiB", snap.laneEffectiveCapacity)
	}

	// (2a) refWaitsSolelyOnFastLocked deducts standing floor when nonFastJobs > 0:
	// On a 32 GiB slice (fastRAMFloor = 4 GiB), with 10 GiB non-fast held (nonFastJobs=1)
	// and 1 GiB fast held, a 20 GiB non-fast ref has 10 + 20 = 30 > 32 - 4 = 28 -> does NOT wait solely on fast!
	server32 := laneServer(t, 32*gib, &current, &now)
	server32.smallLaneCap = 4 * gib
	server32.smallLaneJobMax = 1 * gib
	server32.admitSliceHeadroomBase = 0
	server32.admitSliceHeadroomSupervisor = 0
	nf := laneLease(10, 10*gib)
	nf.grantedAt = now.Add(-5 * time.Minute)
	fl := laneLease(11, 1*gib)
	fl.grantedAt = now.Add(-5 * time.Second)
	ref20 := laneJob(12, 20*gib, now)
	qFloor := queueOf(server32, nf, fl, ref20)
	occ := smallLeasesLocked(qFloor, server32.smallLaneJobMax, now)
	if server32.refWaitsSolelyOnFastLocked(qFloor, ref20, 32*gib, occ) {
		t.Fatal("refWaitsSolelyOnFastLocked must deduct standing floor when nonFastJobs > 0")
	}

	// (2b) smallLease excludes cpu > 2, vram > 0, and fastClass == fastNone.
	wideLease := laneLease(20, 512*mib)
	wideLease.cpu = 3
	wideLease.grantedAt = now
	gpuLease := laneLease(21, 512*mib)
	gpuLease.vram = 512 * mib
	gpuLease.grantedAt = now
	slowLease := laneLease(22, 512*mib)
	slowLease.fastClass = fastNone
	slowLease.grantedAt = now
	if smallLease(wideLease, 1*gib, now) || smallLease(gpuLease, 1*gib, now) || smallLease(slowLease, 1*gib, now) {
		t.Fatal("smallLease must reject cpu>2, vram>0, and fastNone")
	}

	// (3) 0ms WallSampleCount >= 1 qualifies as fastProven, and populateAdmitPeakStats reads history when timeoutMS > 60s!
	historyCalled := 0
	server32.admitPeakHistory = func(context.Context, string) (runner.PeakRSSStats, error) {
		historyCalled++
		return runner.PeakRSSStats{TotalCount: 3, SampleCount: 3, WallSampleCount: 3, P80WallMS: 0}, nil
	}
	reqLongTimeout := admitRequest{
		slice:     runner.DefaultConfineSlice,
		reserve:   512 * mib,
		pinned:    true,
		cpu:       1,
		hasCPU:    true,
		cpuPinned: true,
		timeoutMS: 120_000, // > 60s!
		signature: "bin-true",
		scopeID:   queuedTestID("truejob", 9901),
		name:      "truejob",
		owner:     "sess-a",
	}
	server32.populateAdmitPeakStats(&reqLongTimeout)
	if historyCalled != 1 {
		t.Fatalf("populateAdmitPeakStats historyCalled=%d, want 1 when timeoutMS > 60s", historyCalled)
	}
	_, waiterZeroWall, _, err := server32.enqueueResolvedConfineAdmit("/slice", 512*mib, "pinned:client", 32*gib, reqLongTimeout)
	if err != nil {
		t.Fatal(err)
	}
	if waiterZeroWall.effectiveFastClass(1*gib) != fastProven {
		t.Fatalf("0ms WallSampleCount=3 with --timeout 120s got class=%v, want fastProven", waiterZeroWall.effectiveFastClass(1*gib))
	}

	// (4) Non-fast waiter withheld solely by the standing fast floor reports ["ram", "fast-floor"].
	nf20 := laneLease(30, 20*gib)
	nf20.grantedAt = now.Add(-5 * time.Minute)
	fl1 := laneLease(31, 1*gib)
	fl1.grantedAt = now.Add(-5 * time.Second)
	withheldByFloor := laneJob(32, 9*gib, now) // 9 GiB > walkMax(29)-21=8 GiB, but <= fullMax(32)-21=11 GiB!
	qDiag := queueOf(server32, nf20, fl1, withheldByFloor)
	server32.evaluateAdmitQueue(qDiag)
	if got := admitBlockedTokens(withheldByFloor.blocked, withheldByFloor.heldByHead); !reflect.DeepEqual(got, []string{"ram", "fast-floor"}) {
		t.Fatalf("blocked_by=%v, want [ram fast-floor]", got)
	}
}
