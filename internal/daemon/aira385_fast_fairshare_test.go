package daemon

import (
	"context"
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
	if got := namesOf(admitOrderLocked(queue, nil, now)); got != "b1,a2,b2,a3" {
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
	tiers := map[string]runner.SessionTier{"vip1": runner.SessionTierHigh, "vip2": runner.SessionTierHigh}
	if got := namesOf(admitOrderLocked(queue, tiers, now)); got != "H1,HB1,H2,A1,B1,A2,B2,A3" {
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
	if got := namesOf(admitOrderLocked(queue, nil, now)); got != "victim1,attacker1,spoof-queued" {
		t.Fatalf("order=%s, want victim1,attacker1,spoof-queued", got)
	}
}

// Worker-aware fair-share: running worker sub-reservations count toward their
// owning session's activeWeight so an incumbent aitest suite cannot starve a
// newcomer session.
func TestFairShareCountsWorkerSubReservationsTowardOwnerWeight(t *testing.T) {
	now := time.Unix(385400, 0)
	current := int64(0)
	const maximum = 32 * gib
	server := laneServer(t, maximum, &current, &now)
	server.admitSliceHeadroomBase = 0
	server.admitSliceHeadroomSupervisor = 0

	parent := tierJob(1, "parent", "sess-a", 1*gib, false)
	parent.state = admitGranted
	parent.accounted = true
	parent.grantedAt = now.Add(-2 * time.Minute)

	w1 := tierJob(2, "w1", "sess-a", 4*gib, false)
	w1.parentScopeID = parent.scopeID
	w1.cpu = 2
	w1.state = admitGranted
	w1.accounted = true
	w1.grantedAt = now.Add(-10 * time.Second)

	w2 := tierJob(3, "w2", "sess-a", 4*gib, false)
	w2.parentScopeID = parent.scopeID
	w2.cpu = 2
	w2.state = admitGranted
	w2.accounted = true
	w2.grantedAt = now.Add(-10 * time.Second)

	// sess-a holds parent (1) + w1 (2 CPU) + w2 (2 CPU) = activeWeight 5.
	// sess-b holds 0 active leases = activeWeight 0.
	// Even though sess-a's worker w3 and job a2 enqueued before sess-b's b1,
	// newcomer b1 (round 0) must be ordered ahead of sess-a's queued work (round 5+).
	aSub := tierJob(4, "w3-sub", "sess-a", 2*gib, false)
	aSub.parentScopeID = parent.scopeID
	a2 := tierJob(5, "a2", "sess-a", 2*gib, false)
	b1 := tierJob(6, "b1", "sess-b", 2*gib, false)

	queue := queueOf(server, parent, w1, w2, aSub, a2, b1)
	if got := namesOf(admitOrderLocked(queue, nil, now)); got != "b1,w3-sub,a2" {
		t.Fatalf("order=%s, want b1,w3-sub,a2 (newcomer beats incumbent aitest session)", got)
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
			stats:     runner.PeakRSSStats{TotalCount: 5, SampleCount: 5, WallSampleCount: 5, P80WallMS: 180_000},
			want:      fastProven,
		},
		{
			name:  "short_p80_history_is_proven",
			sig:   "aitest-parent:short-suite",
			cpu:   1,
			stats: runner.PeakRSSStats{TotalCount: 4, SampleCount: 4, WallSampleCount: 4, P80WallMS: 12_000},
			want:  fastProven,
		},
		{
			name:  "slow_p80_without_short_timeout_is_none",
			sig:   "sig-slow",
			cpu:   1,
			stats: runner.PeakRSSStats{TotalCount: 4, SampleCount: 4, WallSampleCount: 4, P80WallMS: 90_000},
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
			stats:     runner.PeakRSSStats{TotalCount: 4, SampleCount: 4, WallSampleCount: 4, P80WallMS: 5_000},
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

// Verify no permanent idle RAM/CPU carve-out when 0 fast jobs are queued,
// smallLease filters (cpu<=2, vram==0, fastClass!=fastNone), and 0ms wall
// history classification.
func TestFastLaneNoIdleCarveOutAndClassificationEdgeCases(t *testing.T) {
	now := time.Unix(385900, 0)
	current := int64(0)
	const maximum = 32 * gib
	server := laneServer(t, maximum, &current, &now)
	server.smallLaneCap = 4 * gib
	server.smallLaneJobMax = 1 * gib
	server.admitSliceHeadroomBase = 0
	server.admitSliceHeadroomSupervisor = 0

	// With 20 GiB non-fast held (ramping) and 0 fast jobs queued, a 12 GiB
	// non-fast job uses the full remaining 12 GiB without any permanent 4 GiB
	// idle fast-floor carve-out.
	nf := laneLease(1, 20*gib)
	nf.grantedAt = now.Add(-5 * time.Second)
	nonFast12 := laneJob(2, 12*gib, now)
	q := queueOf(server, nf, nonFast12)
	server.evaluateAdmitQueue(q)
	requireLaneGranted(t, nonFast12, true)

	// smallLease excludes cpu > 2, vram > 0, and fastClass == fastNone.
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

	// 0ms WallSampleCount >= 1 qualifies as fastProven even when timeoutMS > 60s.
	historyCalled := 0
	server.admitPeakHistory = func(context.Context, string) (runner.PeakRSSStats, error) {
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
		timeoutMS: 120_000,
		signature: "bin-true",
		scopeID:   queuedTestID("truejob", 9901),
		name:      "truejob",
		owner:     "sess-a",
	}
	server.populateAdmitPeakStats(&reqLongTimeout)
	if historyCalled != 1 {
		t.Fatalf("populateAdmitPeakStats historyCalled=%d, want 1 when timeoutMS > 60s", historyCalled)
	}
	_, waiterZeroWall, _, err := server.enqueueResolvedConfineAdmit("/slice", 512*mib, "pinned:client", 32*gib, reqLongTimeout)
	if err != nil {
		t.Fatal(err)
	}
	if waiterZeroWall.effectiveFastClass(1*gib) != fastProven {
		t.Fatalf("0ms WallSampleCount=3 with --timeout 120s got class=%v, want fastProven", waiterZeroWall.effectiveFastClass(1*gib))
	}
}
