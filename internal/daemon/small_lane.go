package daemon

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"aira/internal/runner"
)

// Short-job priority lane inside the ONE slice ceiling. Reorders small,
// duration-bounded jobs ahead of larger blocked heads while keeping fast
// occupancy within smallLaneCap and protecting the reference waiter with Guard
// G — without permanently reserving idle RAM/CPU when no fast jobs are queued.

const (
	laneWaitFull   = "full"
	laneWaitKept   = "kept"
	laneWaitPushed = "pushed"

	smallLaneLeaseMaxAgeMS int64 = 60_000
	fastDurationBoundMS    int64 = 60_000
	fastLaneMaxCPUCores    int64 = 2

	// laneCPUOverbookMax only catches a mistyped setting (a byte size, say).
	laneCPUOverbookMax int64 = 64
)

type admitFastClass uint8

const (
	fastUnset admitFastClass = iota
	fastNone
	fastProvisional
	fastProven
)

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

func (s *Server) smallLaneStartupLine() string {
	if !s.smallLaneOn() {
		return "aira daemon: small-job lane off"
	}
	overbook := "off"
	if limit := s.laneCPUOverbookLimit(); limit > 0 {
		overbook = strconv.FormatInt(limit, 10)
	}
	return fmt.Sprintf("aira daemon: small-job lane %s, jobs booking at most %s, cpu overbook %s",
		runner.FormatConfineBytes(s.smallLaneCap), runner.FormatConfineBytes(s.smallLaneJobMax), overbook)
}

func (s *Server) smallLaneOn() bool {
	return s.smallLaneCap > 0 && !s.shimMode()
}

// laneCPUOverbookFromEnv is AIRA-438's bound N: how many CPU slots beyond the ceiling
// the lane may hand to jobs measured short. Unset is an eighth of the ceiling (4 on 16
// cores at 2 slots per core), at least 1.
func laneCPUOverbookFromEnv(cpuCeiling int64) (int64, error) {
	switch raw := strings.TrimSpace(os.Getenv("AIRA_DAEMON_SMALL_LANE_CPU_OVERBOOK")); raw {
	case "":
		return max(1, cpuCeiling/8), nil
	case "off":
		return 0, nil
	default:
		limit, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || limit < 1 || limit > laneCPUOverbookMax {
			return 0, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_SMALL_LANE_CPU_OVERBOOK must be off or a whole number of CPU slots from 1 to %d", laneCPUOverbookMax)
		}
		return limit, nil
	}
}

// laneCPUOverbookLimit is N, or 0 while the lane is off (ci-shim mode included).
func (s *Server) laneCPUOverbookLimit() int64 {
	if !s.smallLaneOn() {
		return 0
	}
	return s.smallLaneCPUOverbook
}

// cpuOrdinary is the slots the ceiling binds: every granted slot but the overbooked
// ones. queue.mu must be held.
func (q *sliceQueue) cpuOrdinary() int64 {
	return q.cpuOutstanding - q.cpuOverbooked
}

// laneCPUOverbookFitsLocked reports whether a lane waiter that only the CPU slot
// ceiling refuses may start beyond it. Such a grant never leaves more than N slots booked
// beyond the ceiling: P bounds the pool, and T − C counts an excess the pool does not own
// (leases that outlived a daemon restart, which come back unmarked, or that resumed from
// idle). A lease that comes back after the grant is accepted on top of it, as any
// re-declare is. Only a job whose own command line is measured
// short qualifies: a declared --timeout, the command-key family (other command lines of the
// same program) and a history shared through a redacted value do not. queue.mu must be held.
func (s *Server) laneCPUOverbookFitsLocked(queue *sliceQueue, waiter *admitWaiter, cpuCeiling int64) bool {
	return waiter.shortMeasured &&
		waiter.cpu <= s.laneCPUOverbookLimit()-max(queue.cpuOverbooked, queue.cpuOutstanding-cpuCeiling)
}

func laneKindOf(signature string) bool {
	return signature != ""
}

// measuredShort is whether the recent runs in stats were short: P80 wall at most 60 s.
func measuredShort(stats runner.PeakRSSStats) bool {
	return stats.WallSampleCount >= 1 && stats.P80WallMS <= fastDurationBoundMS
}

func classifyFastWaiter(waiter *admitWaiter, jobMax, timeoutMS int64, stats runner.PeakRSSStats) admitFastClass {
	if waiter == nil || waiter.exclusive || waiter.isSubReservation() || waiter.scopeID == "" ||
		waiter.vram != 0 || (jobMax > 0 && waiter.ledgerCharge() > jobMax) ||
		waiter.cpu > fastLaneMaxCPUCores || !waiter.laneKind {
		return fastNone
	}
	if (timeoutMS > 0 && timeoutMS <= fastDurationBoundMS) || measuredShort(stats) {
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

type laneOccupancy struct {
	booked int64
	pins   int64
	cpu    int64
	vram   int64
	jobs   int
}

func (o laneOccupancy) plus(waiter *admitWaiter) laneOccupancy {
	o.booked = addClamp(o.booked, waiter.ledgerCharge())
	o.pins = addClamp(o.pins, waiter.reserve)
	o.cpu = addClamp(o.cpu, waiter.cpu)
	o.vram = addClamp(o.vram, waiter.vram)
	o.jobs = addJobCountClamp(o.jobs, 1)
	return o
}

func smallLease(waiter *admitWaiter, jobMax int64, now time.Time) bool {
	if waiter == nil || waiter.state != admitGranted || !waiter.accounted ||
		waiter.isSubReservation() || waiter.ledgerCharge() > jobMax ||
		waiter.cpu > fastLaneMaxCPUCores || waiter.vram != 0 || waiter.fastClass == fastNone {
		return false
	}
	return waiter.grantedAt.IsZero() || elapsedMilliseconds(waiter.grantedAt, now) <= smallLaneLeaseMaxAgeMS
}

func smallLeasesLocked(queue *sliceQueue, jobMax int64, now time.Time) laneOccupancy {
	var occ laneOccupancy
	for _, waiter := range queue.waiters {
		if smallLease(waiter, jobMax, now) {
			occ = occ.plus(waiter)
		}
	}
	return occ
}

func (s *Server) laneEligibleLocked(waiter *admitWaiter) bool {
	return s.smallLaneOn() && waiter != nil && waiter.state == admitQueued &&
		waiter.effectiveFastClass(s.smallLaneJobMax) != fastNone
}

// smallLanePassLocked runs the fast-job priority pre-pass using the already-
// computed evaluation order and maintaining fast occupancy incrementally in
// O(Q + W) instead of re-sorting or rescanning waiters per candidate.
func (s *Server) smallLanePassLocked(queue *sliceQueue, order []*admitWaiter, gate exclusiveGate, current, effectiveMaximum, reclaimable, unallocatedRAM, uncertainRAM, fixtureRAM, vramRamp, cpuCeiling int64, now time.Time) (inPassRAM, inPassVRAM int64) {
	if !s.smallLaneOn() || len(order) == 0 {
		return 0, 0
	}
	liveAnon := subtractFloor(current, reclaimable)
	// Never take room a queued, ungated sub-reservation would fit right now.
	for _, waiter := range order {
		if waiter.isSubReservation() && !gate.blocks(queue, waiter) &&
			s.admitFitWithRampLocked(queue, waiter, current, effectiveMaximum, reclaimable, unallocatedRAM, uncertainRAM, fixtureRAM, vramRamp, 0, 0, cpuCeiling).all() {
			return 0, 0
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
	if reference < len(order) {
		if ref := order[reference]; ref.pushSeq == 0 && waiterAgedPast(ref, now, 2*defaultAdmitFreezeMaxHold) {
			refFit := s.admitFitWithRampLocked(queue, ref, current, effectiveMaximum, reclaimable, unallocatedRAM, uncertainRAM, fixtureRAM, vramRamp, 0, 0, cpuCeiling)
			if !refFit.ramFits || refFit.all() {
				return 0, 0
			}
		}
	}
	occ := smallLeasesLocked(queue, s.smallLaneJobMax, now)
	for index, waiter := range order {
		if !s.laneEligibleLocked(waiter) || gate.blocks(queue, waiter) {
			continue
		}
		var ref *admitWaiter
		if reference < len(order) {
			ref = order[reference]
		}
		if ref != nil && ref != waiter && ref.pushSeq > 0 {
			waiter.laneWait = laneWaitPushed
			continue
		}
		if addClamp(occ.booked, waiter.ledgerCharge()) > s.smallLaneCap {
			waiter.laneWait = laneWaitFull
			continue
		}
		fit := s.admitFitWithRampLocked(queue, waiter, current, effectiveMaximum, reclaimable, unallocatedRAM, uncertainRAM, fixtureRAM, vramRamp, inPassRAM, inPassVRAM, cpuCeiling)
		overbook := fit.ramFits && !fit.cpuFits && s.laneCPUOverbookFitsLocked(queue, waiter, cpuCeiling)
		if !fit.all() && !overbook {
			continue
		}
		nextOcc := occ.plus(waiter)
		if ref != nil && ref != waiter && !s.admitCouldFitBesideLocked(ref, effectiveMaximum, nextOcc) {
			waiter.laneWait = laneWaitKept
			continue
		}
		occ = nextOcc
		waiter.cpuOverbooked = overbook // before the grant, whose re-derive counts it
		s.grantWaiterLocked(queue, waiter, liveAnon)
		waiter.viaLane = true
		inPassRAM = addClamp(inPassRAM, waiter.ledgerCharge())
		if waiter.vram > 0 {
			inPassVRAM = addClamp(inPassVRAM, waiter.vram)
		}
		s.logSmallLaneGrantLocked(queue, waiter, occ, cpuCeiling, now)
		if s.smallLaneGrantObserver != nil {
			s.smallLaneGrantObserver(queue, waiter, ref, occ, effectiveMaximum)
		}
		if index == reference {
			reference = nextRef(index + 1)
		}
	}
	return inPassRAM, inPassVRAM
}

func (s *Server) logSmallLaneGrantLocked(queue *sliceQueue, waiter *admitWaiter, occ laneOccupancy, cpuCeiling int64, now time.Time) {
	overbook := 0
	if waiter.cpuOverbooked {
		overbook = 1
	}
	log.Printf("aira daemon: small-lane grant seq=%d reserve=%d booking=%d waited=%d lane=%d/%d jobs=%d overbook=%d pool=%d/%d cpu=%d/%d scope=%s",
		waiter.seq, waiter.reserve, waiter.ledgerCharge(), elapsedMilliseconds(waiter.enqueued, now),
		occ.booked, s.smallLaneCap, occ.jobs, overbook, queue.cpuOverbooked, s.laneCPUOverbookLimit(),
		queue.cpuOutstanding, cpuCeiling, waiter.scopeID)
}
