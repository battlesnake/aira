package daemon

import (
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"aira/internal/runner"
)

// AIRA-350. The small-job priority lane, inside the ONE slice ceiling (spec
// docs/superpowers/specs/2026-11-18-fixed-small-lane-design.md, round 6).
//
// Jobs booking at most y (smallLaneJobMax, default 1 GiB) are granted ahead of
// larger queued jobs, while the small leases' bookings stay within x
// (smallLaneCap). There is no second pool and no stored pool: the lane's
// occupancy S is DERIVED by a walk of the waiters (smallLeasesLocked), like the
// ledger itself, and every lane grant faces exactly the main walk's fit
// (admitFitLocked) against the one ceiling. The lane only reorders who gets the
// room that exists.
//
// Its one protection is guard G: a lane grant past the reference waiter (the
// waiter today's walk would make the head, or grant) needs the reference to fit
// a slice holding only the small leases and the new grant
// (admitCouldFitBesideLocked). G bounds the room small leases can take from a
// head; it does not make small-job turnover help the head (residual R1).
//
// Off (x = 0, the daemon's raw default) and in ci-shim mode the pre-pass does
// nothing, so every admission decision is today's (spec I8).

// laneWait tokens: why the lane did not grant a queued waiter in the last pass.
// Diagnosis only (AIRA-149 terms); "" means the lane did not refuse it. A lane
// waiter that does not fit carries no lane token: the main walk faces it with
// the same fit against a ledger at least as full (lane grants only add), so it
// is refused there too and admitWaiter.blocked names the resource (AIRA-370
// retired the conflated "no-room").
const (
	laneWaitFull   = "full"
	laneWaitKept   = "kept"
	laneWaitPushed = "pushed"

	// smallLaneLeaseMaxAgeMS bounds how long a granted job-level lease counts
	// toward fast-lane occupancy before aging into ordinary main occupancy
	// (AIRA-385 §4.1: long outliers cannot silt the fast lane).
	smallLaneLeaseMaxAgeMS int64 = 60_000

	// fastDurationBoundMS is the wall-clock ceiling (p80 or --timeout) for
	// proven-short fast classification (AIRA-385 §4.1).
	fastDurationBoundMS int64 = 60_000
	fastLaneMaxCPUCores int64 = 2
	fastFloorMaxCPU     int64 = 4
	fastSafetyFloorMin  int64 = 8 << 30
	fastSlackBorrowMax  int64 = 12 << 30
)

type admitFastClass uint8

const (
	// fastUnset is the zero value on hand-constructed unit-test admitWaiters
	// that did not pass through enqueueAdmitInternal; treated as fastProvisional
	// when size/kind gates hold.
	fastUnset admitFastClass = iota
	fastNone
	fastProvisional
	fastProven
)

// smallLaneConfigFromEnv reads AIRA_DAEMON_SMALL_LANE (x) and, only when the lane
// is on, AIRA_DAEMON_SMALL_LANE_JOB_MAX (y). Unset or empty defaults to 4G / 1G
// (runner.SmallLaneInstallDefault, AIRA-385); "off" sets 0; anything else that
// is not a valid pair (runner.ParseSmallLane) is E_CONFIG_INVALID.
func smallLaneConfigFromEnv() (capacity, jobMax int64, err error) {
	rawLane := strings.TrimSpace(os.Getenv("AIRA_DAEMON_SMALL_LANE"))
	if rawLane == "" {
		rawLane = runner.SmallLaneInstallDefault
	}
	capacity, jobMax, problem := runner.ParseSmallLane(rawLane, os.Getenv("AIRA_DAEMON_SMALL_LANE_JOB_MAX"))
	switch problem {
	case "":
		return capacity, jobMax, nil
	case "capacity":
		return 0, 0, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_SMALL_LANE must be off or a size from the job maximum to %s, such as 4G", runner.FormatConfineBytes(runner.SmallLaneMaxBytes))
	default:
		return 0, 0, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_SMALL_LANE_JOB_MAX must be a size from 1M to the lane size (AIRA_DAEMON_SMALL_LANE), such as 1G")
	}
}

// smallLaneStartupLine is the daemon's startup report of the lane: off whenever
// smallLaneOn is, so a lane configured in ci-shim mode reports off.
func (s *Server) smallLaneStartupLine() string {
	if !s.smallLaneOn() {
		return "aira daemon: small-job lane off"
	}
	return fmt.Sprintf("aira daemon: small-job lane %s, jobs booking at most %s",
		runner.FormatConfineBytes(s.smallLaneCap), runner.FormatConfineBytes(s.smallLaneJobMax))
}

// smallLaneOn is laneOn: a configured lane, never in ci-shim mode (an advisory
// CI ledger gets no priority lane). The one off switch: every reader of the
// configured pair goes through it.
func (s *Server) smallLaneOn() bool {
	return s.smallLaneCap > 0 && !s.shimMode()
}

// laneKindOf is the enqueue-time signature check (AIRA-385 §4.1): any signed
// confine launch is eligible, including short --delegate-ram (`aitest-parent`)
// jobs; only unsigned requests are excluded.
func laneKindOf(signature string) bool {
	return signature != ""
}

func classifyFastWaiter(waiter *admitWaiter, jobMax, timeoutMS int64, stats runner.PeakRSSStats) admitFastClass {
	if waiter == nil || waiter.exclusive || waiter.isSubReservation() || waiter.scopeID == "" ||
		waiter.vram != 0 || (jobMax > 0 && waiter.ledgerCharge() > jobMax) ||
		waiter.cpu > fastLaneMaxCPUCores || !waiter.laneKind {
		return fastNone
	}
	hasProvenWall := (stats.WallSampleCount >= 1 && stats.P80WallMS >= 0 && stats.P80WallMS <= fastDurationBoundMS) ||
		(stats.SampleCount >= 1 && stats.P80WallMS > 0 && stats.P80WallMS <= fastDurationBoundMS)
	if (timeoutMS > 0 && timeoutMS <= fastDurationBoundMS) || hasProvenWall {
		return fastProven
	}
	if stats.TotalCount == 0 && timeoutMS == 0 {
		return fastProvisional
	}
	return fastNone
}

func (w *admitWaiter) effectiveFastClass(jobMax int64) admitFastClass {
	if w == nil || w.exclusive || w.isSubReservation() || w.scopeID == "" ||
		w.vram != 0 || w.ledgerCharge() > jobMax || w.cpu > fastLaneMaxCPUCores || !w.laneKind {
		return fastNone
	}
	if w.fastClass == fastUnset {
		return fastProvisional
	}
	return w.fastClass
}

// laneOccupancy is the small leases' footprint, derived by a walk, never stored:
// booked (S, their ledger bookings), pins (S_pin, their granted reserves), cpu,
// vram and jobs (J_s).
type laneOccupancy struct {
	booked int64
	pins   int64
	cpu    int64
	vram   int64
	jobs   int
}

// plus is this occupancy with one more lease, the waiter the lane is about to
// grant.
func (o laneOccupancy) plus(waiter *admitWaiter) laneOccupancy {
	o.booked = addClamp(o.booked, waiter.ledgerCharge())
	o.pins = addClamp(o.pins, waiter.reserve)
	o.cpu = addClamp(o.cpu, waiter.cpu)
	o.vram = addClamp(o.vram, waiter.vram)
	o.jobs = addJobCountClamp(o.jobs, 1)
	return o
}

// smallLease is the derived classification: a granted, accounted, job-level
// lease booking at most jobMax and granted within the 60s fast-lane age bound
// (unset grantedAt on synthetic test leases never ages out). Sub-reservations
// are never small.
func smallLease(waiter *admitWaiter, jobMax int64, now time.Time) bool {
	if waiter == nil || waiter.state != admitGranted || !waiter.accounted ||
		waiter.isSubReservation() || waiter.ledgerCharge() > jobMax ||
		waiter.cpu > fastLaneMaxCPUCores || waiter.vram != 0 || waiter.fastClass == fastNone {
		return false
	}
	return waiter.grantedAt.IsZero() || elapsedMilliseconds(waiter.grantedAt, now) <= smallLaneLeaseMaxAgeMS
}

// smallLeasesLocked walks the waiters for the small leases' occupancy. Cached
// nowhere: "derived, never incremented", like rederiveLedgerLocked. queue.mu must
// be held.
func smallLeasesLocked(queue *sliceQueue, jobMax int64, now time.Time) laneOccupancy {
	var occ laneOccupancy
	for _, waiter := range queue.waiters {
		if smallLease(waiter, jobMax, now) {
			occ = occ.plus(waiter)
		}
	}
	return occ
}

// laneEligibleLocked is whether the lane may consider this queued waiter: the
// lane is on, and the waiter passes size, kind, and duration-bounded fast
// classification (fastProvisional or fastProven). queue.mu must be held.
func (s *Server) laneEligibleLocked(waiter *admitWaiter) bool {
	return s.smallLaneOn() && waiter != nil && waiter.state == admitQueued &&
		waiter.effectiveFastClass(s.smallLaneJobMax) != fastNone
}

// refWaitsSolelyOnFastLocked reports whether reference waiter `ref` would fit
// the slice's non-fast occupancy if all fast occupancy (`occ`) drained to zero
// (AIRA-385 §4.2 Dynamic Guard G).
func (s *Server) refWaitsSolelyOnFastLocked(queue *sliceQueue, ref *admitWaiter, effectiveMaximum int64, occ laneOccupancy) bool {
	nonFastBooked := subtractFloor(queue.outstanding, occ.booked)
	nonFastCPU := subtractFloor(queue.cpuOutstanding, occ.cpu)
	nonFastVRAM := subtractFloor(queue.vramOutstanding, occ.vram)
	nonFastJobs := subtractJobCount(queue.outstandingJobs, occ.jobs)
	walkMax := effectiveMaximum
	walkCPU := s.cpuCeiling()
	if nonFastJobs > 0 && !ref.isSubReservation() && !s.laneEligibleLocked(ref) {
		fastRAMFloor := min(s.smallLaneCap, effectiveMaximum/8)
		fastCPUFloor := min(fastFloorMaxCPU, walkCPU/4)
		walkMax = subtractFloor(effectiveMaximum, fastRAMFloor)
		walkCPU = subtractFloor(walkCPU, fastCPUFloor)
	}
	refHeadroom := s.admitSliceHeadroom(addJobCountClamp(nonFastJobs, 1))
	if addClamp(nonFastBooked, ref.ledgerCharge()) > subtractFloor(walkMax, refHeadroom) {
		return false
	}
	if addClamp(nonFastCPU, ref.cpu) > walkCPU {
		return false
	}
	if ref.vram == 0 {
		return true
	}
	snap := s.vramCurrent()
	if !snap.evaluated {
		return false
	}
	return ref.vram <= vramAdmitAvailable(s.vramBudgetBytes, snap.total, snap.total-nonFastVRAM, s.vramHeadroomBytes(), nonFastVRAM)
}

func (s *Server) liveFastLaneEffectiveCapLocked(queue *sliceQueue, current, effectiveMaximum, reclaimable int64, occ laneOccupancy, tiers map[string]sessionTier) int64 {
	if !s.smallLaneOn() || queue == nil || effectiveMaximum <= 0 {
		return 0
	}
	gate := exclusiveGateLocked(queue)
	order := admitOrderLocked(queue, tiers)
	var ref *admitWaiter
	for _, waiter := range order {
		if waiter.state == admitQueued && !waiter.isSubReservation() && !gate.blocks(queue, waiter) &&
			s.admitCouldFitBesideLocked(waiter, effectiveMaximum, laneOccupancy{}) {
			ref = waiter
			break
		}
	}
	if ref != nil && (ref.pushSeq > 0 || s.refWaitsSolelyOnFastLocked(queue, ref, effectiveMaximum, occ)) {
		return 0
	}
	headroom := s.admitSliceHeadroom(addJobCountClamp(queue.outstandingJobs, 1))
	physicalFree := checkedAvailable(current, effectiveMaximum, reclaimable, 0, headroom)
	discountSpent := subtractFloor(queue.pinnedTotal, queue.outstanding)
	unclaimedPhysical := subtractFloor(physicalFree, discountSpent)
	safetyFloor := max(fastSafetyFloorMin, effectiveMaximum/5)
	slackBorrow := min(fastSlackBorrowMax, subtractFloor(unclaimedPhysical, safetyFloor)/2)
	fastCap := addClamp(s.smallLaneCap, slackBorrow)
	if fastCap > s.smallLaneCap {
		return fastCap
	}
	return 0
}

func (s *Server) smallLanePassLocked(queue *sliceQueue, gate exclusiveGate, current, effectiveMaximum, reclaimable int64, now time.Time, tiers map[string]sessionTier) {
	if !s.smallLaneOn() {
		return
	}
	order := admitOrderLocked(queue, tiers)
	// While any queued, ungated sub-reservation (a suite worker, a confine-reserve
	// hold) fits now, wherever it is in the order, only today's walk runs: the
	// lane never takes room a sub-reservation would get today (R6, T26).
	for _, waiter := range order {
		if waiter.isSubReservation() && !gate.blocks(queue, waiter) &&
			s.admitFitLocked(queue, waiter, current, effectiveMaximum, reclaimable).all() {
			return
		}
	}
	nextRef := func(k int) int {
		for index := k; index < len(order); index++ {
			waiter := order[index]
			if waiter.state == admitQueued && !waiter.isSubReservation() && !gate.blocks(queue, waiter) &&
				s.admitCouldFitBesideLocked(waiter, effectiveMaximum, laneOccupancy{}) {
				return index
			}
		}
		return len(order)
	}
	reference := nextRef(0)
	var passGrantedPins int64
	for index, waiter := range order {
		if !s.laneEligibleLocked(waiter) || gate.blocks(queue, waiter) {
			continue
		}
		var ref *admitWaiter
		if reference < len(order) {
			ref = order[reference]
		}
		// AIRA-309: behind a pushed reference the lane is closed; only another
		// push passes a pushed head. A pushed reference may itself use the lane.
		if ref != nil && ref != waiter && ref.pushSeq > 0 {
			waiter.laneWait = laneWaitPushed
			continue
		}
		occ := smallLeasesLocked(queue, s.smallLaneJobMax, now)
		fclass := waiter.effectiveFastClass(s.smallLaneJobMax)
		var slackBorrow, unclaimedPhysical, safetyFloor int64
		guardGActive := ref != nil && ref != waiter
		if fclass == fastProven && !s.shimMode() {
			if guardGActive && !s.refWaitsSolelyOnFastLocked(queue, ref, effectiveMaximum, occ) {
				// Dynamic Guard G: ref still cannot fit even if fast occupancy
				// were 0, so proven-short jobs may expand into unclaimed physical
				// free RAM up to fastCap.
				guardGActive = false
			}
			if !guardGActive {
				headroom := s.admitSliceHeadroom(addJobCountClamp(queue.outstandingJobs, 1))
				physicalFree := checkedAvailable(current, effectiveMaximum, reclaimable, 0, headroom)
				discountSpent := subtractFloor(queue.pinnedTotal, queue.outstanding)
				unclaimedPhysical = subtractFloor(physicalFree, discountSpent)
				safetyFloor = max(fastSafetyFloorMin, effectiveMaximum/5)
				slackBorrow = min(fastSlackBorrowMax, subtractFloor(unclaimedPhysical, safetyFloor)/2)
			}
		}
		fastCap := addClamp(s.smallLaneCap, slackBorrow)
		if addClamp(occ.booked, waiter.ledgerCharge()) > fastCap {
			waiter.laneWait = laneWaitFull
			continue
		}
		fit := s.admitFitWithSlackLocked(queue, waiter, current, effectiveMaximum, reclaimable, slackBorrow, unclaimedPhysical, safetyFloor, passGrantedPins)
		if !fit.all() {
			continue // the main walk's blocked names the resource (AIRA-370)
		}
		occ = occ.plus(waiter)
		if guardGActive && !s.admitCouldFitBesideLocked(ref, effectiveMaximum, occ) {
			waiter.laneWait = laneWaitKept
			continue
		}
		beforePins := queue.pinnedTotal
		s.grantWaiterLocked(queue, waiter, fit.physicalFree)
		passGrantedPins = addClamp(passGrantedPins, subtractFloor(queue.pinnedTotal, beforePins))
		s.logSmallLaneGrantLocked(waiter, occ, fastCap, now)
		if s.smallLaneGrantObserver != nil {
			s.smallLaneGrantObserver(queue, waiter, ref, occ, effectiveMaximum)
		}
		if index == reference {
			reference = nextRef(index + 1)
		}
	}
}

// logSmallLaneGrantLocked is the journal line of one lane grant. queue.mu must
// be held.
func (s *Server) logSmallLaneGrantLocked(waiter *admitWaiter, occ laneOccupancy, laneCap int64, now time.Time) {
	log.Printf("aira daemon: small-lane grant seq=%d reserve=%d booking=%d waited=%d lane=%d/%d jobs=%d",
		waiter.seq, waiter.reserve, waiter.ledgerCharge(), elapsedMilliseconds(waiter.enqueued, now),
		occ.booked, laneCap, occ.jobs)
}
