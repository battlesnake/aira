package daemon

import (
	"fmt"
	"log"
	"os"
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
	return fmt.Sprintf("aira daemon: small-job lane %s, jobs booking at most %s",
		runner.FormatConfineBytes(s.smallLaneCap), runner.FormatConfineBytes(s.smallLaneJobMax))
}

func (s *Server) smallLaneOn() bool {
	return s.smallLaneCap > 0 && !s.shimMode()
}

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
		if !fit.all() {
			continue
		}
		nextOcc := occ.plus(waiter)
		if ref != nil && ref != waiter && !s.admitCouldFitBesideLocked(ref, effectiveMaximum, nextOcc) {
			waiter.laneWait = laneWaitKept
			continue
		}
		occ = nextOcc
		s.grantWaiterLocked(queue, waiter, liveAnon)
		waiter.viaLane = true
		inPassRAM = addClamp(inPassRAM, waiter.ledgerCharge())
		if waiter.vram > 0 {
			inPassVRAM = addClamp(inPassVRAM, waiter.vram)
		}
		s.logSmallLaneGrantLocked(waiter, occ, s.smallLaneCap, now)
		if s.smallLaneGrantObserver != nil {
			s.smallLaneGrantObserver(queue, waiter, ref, occ, effectiveMaximum)
		}
		if index == reference {
			reference = nextRef(index + 1)
		}
	}
	return inPassRAM, inPassVRAM
}

func (s *Server) logSmallLaneGrantLocked(waiter *admitWaiter, occ laneOccupancy, laneCap int64, now time.Time) {
	log.Printf("aira daemon: small-lane grant seq=%d reserve=%d booking=%d waited=%d lane=%d/%d jobs=%d",
		waiter.seq, waiter.reserve, waiter.ledgerCharge(), elapsedMilliseconds(waiter.enqueued, now),
		occ.booked, laneCap, occ.jobs)
}
