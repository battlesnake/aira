package daemon

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"aira/internal/runner"
)

// AIRA-356 + Idle CPU downgrade: background 30s pass that decays over-booked
// RAM charges toward observed anonymous working-set peaks (never changing
// memory.max / waiter.reserve), rebounds immediately if liveAnon exceeds the
// decayed booking, and downgrades idle CPU slots to 0 (preserving baseCPU for
// upward rebound). Uses strict two-phase lock discipline so cgroupfs reads
// never run under queue.mu.

type autoResizeMode string

const (
	autoResizeOff     autoResizeMode = "off"
	autoResizeObserve autoResizeMode = "observe"
	autoResizeEnforce autoResizeMode = "enforce"
)

const (
	defaultAutoResizeInterval  = 30 * time.Second
	autoResizeMinAge           = 3 * time.Minute
	autoResizeCPUIdleWindow    = 2 * time.Minute
	autoResizeCPUIdleThreshold = 0.05
	autoResizeCPUReboundCores  = 0.25
	autoResizeAlignBytes       = int64(64 << 20)
	autoResizeMinTargetBytes   = int64(256 << 20)
	autoResizeMinDeltaBytes    = int64(256 << 20)
	autoResizeDecayMaxRatioPct = int64(85)
	autoResizeSafetyMarginPct  = int64(135)
)

func autoResizeModeFromEnv() (autoResizeMode, error) {
	mode := autoResizeMode(strings.TrimSpace(os.Getenv("AIRA_DAEMON_AUTO_RESIZE")))
	if mode == "" {
		return autoResizeEnforce, nil
	}
	switch mode {
	case autoResizeOff, autoResizeObserve, autoResizeEnforce:
		return mode, nil
	default:
		return "", fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_AUTO_RESIZE must be off, observe, or enforce")
	}
}

type autoResizeCandidate struct {
	scopeID          string
	dir              string
	grantedAt        time.Time
	bookedBytes      int64
	pinBytes         int64
	cpu              int64
	baseCPU          int64
	exclusive        bool
	isSubReservation bool
	isWorker         bool
	autoResized      bool
	service          bool
}

type autoResizeSample struct {
	scopeID    string
	anonOK     bool
	liveAnon   int64
	cpuOK      bool
	usageUsec  int64
	hasCPURate bool
	cpuRate    float64
	idleFor    time.Duration
}

type autoResizeCPUSample struct {
	usageUsec int64
	at        time.Time
	idleSince time.Time
}

type autoResizeState struct {
	cpuSamples map[string]autoResizeCPUSample
	// cpuWeight is the AIRA-421 observer sharing this pass; nil when its mode is
	// off. It keeps its own per-scope state and never touches cpuSamples.
	cpuWeight *cpuWeightObserver
}

func newAutoResizeState() autoResizeState {
	return autoResizeState{cpuSamples: map[string]autoResizeCPUSample{}}
}

type autoResizeDeps struct {
	resolveSlice       func() (string, bool, string)
	snapshotCandidates func(slicePath string) []autoResizeCandidate
	readScopeAnon      func(dir string) (int64, bool)
	readScopeCPUUsec   func(dir string) (int64, bool)
	// The two AIRA-421 readers; called only when the observer is on.
	readScopeCPUWaitUsec func(dir string) (int64, bool)
	readScopeCPUWeight   func(dir string) (int64, bool)
	applyUpdates         func(slicePath string, mode autoResizeMode, samples []autoResizeSample, state *autoResizeState, now time.Time)
	now                  func() time.Time
	logf                 func(string, ...any)
	sleep                func(context.Context, time.Duration) bool
}

func readScopeCPUUsageUsec(dir string) (int64, bool) {
	data, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return 0, false
	}
	return parseScopeCPUUsageUsec(data)
}

func parseScopeCPUUsageUsec(data []byte) (int64, bool) {
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "usage_usec" {
			continue
		}
		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || value < 0 {
			return 0, false
		}
		return value, true
	}
	return 0, false
}

func roundUp64M(v int64) int64 {
	if v <= 0 {
		return 0
	}
	rem := v % autoResizeAlignBytes
	if rem == 0 {
		return v
	}
	add := autoResizeAlignBytes - rem
	if v > math.MaxInt64-add {
		return v
	}
	return v + add
}

func scalePctFloor(v, pct int64) int64 {
	if v <= 0 || pct <= 0 {
		return 0
	}
	if v > math.MaxInt64/pct {
		return v / 100 * pct
	}
	return v * pct / 100
}

// evaluateAutoResize runs one two-phase auto-resize pass:
//   - Phase 1: snapshot candidate granted scopes under queue.mu, then unlock.
//   - Phase 2: read memory.stat and cpu.stat off-lock, compute CPU rate/idle.
//   - Phase 3: reacquire queue.mu to apply RAM/CPU adjustments and rederive ledger;
//     call queue.signal() only AFTER releasing queue.mu.
//
// The AIRA-421 CPU-weight observer rides on the pass: its reads belong to Phase 2,
// and it judges and logs last, holding no lock. The two modes are independent, so
// with auto-resize off the pass still runs for the observer but skips Phase 3.
func evaluateAutoResize(mode autoResizeMode, state *autoResizeState, deps autoResizeDeps) {
	resizing := mode != autoResizeOff && mode != ""
	observer := state.cpuWeight
	if !resizing && observer == nil {
		return
	}
	slicePath, ok, _ := deps.resolveSlice()
	if !ok {
		return
	}
	if state.cpuSamples == nil {
		state.cpuSamples = map[string]autoResizeCPUSample{}
	}

	// Phase 1: snapshot candidates under queue.mu.
	candidates := deps.snapshotCandidates(slicePath)
	if len(candidates) == 0 {
		clear(state.cpuSamples)
		if observer != nil {
			observer.pass(nil, deps.now(), 0, deps.logf)
		}
		return
	}

	// Prune CPU samples for scopes that have exited since the previous tick.
	liveIDs := make(map[string]struct{}, len(candidates))
	for _, c := range candidates {
		liveIDs[c.scopeID] = struct{}{}
	}
	for id := range state.cpuSamples {
		if _, alive := liveIDs[id]; !alive {
			delete(state.cpuSamples, id)
		}
	}

	// Phase 2: read cgroup stats off-lock.
	now := deps.now()
	samples := make([]autoResizeSample, 0, len(candidates))
	var readings []cpuWeightReading
	for _, c := range candidates {
		liveAnon, anonOK := deps.readScopeAnon(c.dir)
		usageUsec, cpuOK := deps.readScopeCPUUsec(c.dir)

		sample := autoResizeSample{
			scopeID:   c.scopeID,
			anonOK:    anonOK,
			liveAnon:  liveAnon,
			cpuOK:     cpuOK,
			usageUsec: usageUsec,
		}
		if cpuOK {
			prev, havePrev := state.cpuSamples[c.scopeID]
			nextSample := autoResizeCPUSample{usageUsec: usageUsec, at: now}
			if havePrev && now.After(prev.at) && usageUsec >= prev.usageUsec {
				dt := now.Sub(prev.at).Seconds()
				if dt > 0 {
					rate := (float64(usageUsec-prev.usageUsec) / 1e6) / dt
					sample.hasCPURate = true
					sample.cpuRate = rate
					if c.cpu > 0 && !c.exclusive && rate < autoResizeCPUIdleThreshold {
						if prev.idleSince.IsZero() {
							nextSample.idleSince = now
						} else {
							nextSample.idleSince = prev.idleSince
						}
						sample.idleFor = now.Sub(nextSample.idleSince)
					}
				}
			}
			state.cpuSamples[c.scopeID] = nextSample
		} else {
			delete(state.cpuSamples, c.scopeID)
		}
		samples = append(samples, sample)
		if observer != nil {
			if reading, live := readCPUWeightScope(c, usageUsec, cpuOK, deps); live {
				readings = append(readings, reading)
			}
		}
	}
	var readPhase time.Duration
	if observer != nil {
		readPhase = deps.now().Sub(now)
	}

	// Phase 3: apply updates under queue.mu, signal after unlock.
	if resizing {
		deps.applyUpdates(slicePath, mode, samples, state, now)
	}
	if observer != nil {
		observer.pass(readings, now, readPhase, deps.logf)
	}
}

func (s *Server) snapshotAutoResizeCandidates(slicePath string) []autoResizeCandidate {
	s.admitRegistryMu.Lock()
	queue := s.admitQueueEntryLocked(slicePath)
	s.admitRegistryMu.Unlock()
	if queue == nil {
		return nil
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	if len(queue.waiters) == 0 {
		return nil
	}
	candidates := make([]autoResizeCandidate, 0, len(queue.waiters))
	for _, waiter := range queue.waiters {
		if waiter == nil || waiter.state != admitGranted || !waiter.accounted || waiter.scopeID == "" {
			continue
		}
		dir, ok := directChildScopeDir(queue.path, waiter.scopeID)
		if !ok {
			continue
		}
		name, _, _, parsed := waiter.scopeMeta()
		isWorker := parsed && runner.IsAitestWorkerScopeName(name)
		candidates = append(candidates, autoResizeCandidate{
			scopeID:          waiter.scopeID,
			dir:              dir,
			grantedAt:        waiter.grantedAt,
			bookedBytes:      waiter.ledgerCharge(),
			pinBytes:         waiter.reserve,
			cpu:              waiter.cpu,
			baseCPU:          waiter.baseCPU,
			exclusive:        waiter.exclusive,
			isSubReservation: waiter.isSubReservation(),
			isWorker:         isWorker,
			autoResized:      waiter.autoResized,
			service:          waiter.service,
		})
	}
	return candidates
}

func (s *Server) applyAutoResizeUpdates(slicePath string, mode autoResizeMode, samples []autoResizeSample, state *autoResizeState, now time.Time, logf func(string, ...any)) {
	if len(samples) == 0 {
		return
	}
	s.admitRegistryMu.Lock()
	queue := s.admitQueueEntryLocked(slicePath)
	s.admitRegistryMu.Unlock()
	if queue == nil {
		return
	}

	changed := false
	queue.mu.Lock()
	if len(queue.waiters) > 0 {
		byScopeID := make(map[string]*admitWaiter, len(queue.waiters))
		for _, waiter := range queue.waiters {
			if waiter != nil && waiter.state == admitGranted && waiter.accounted && waiter.scopeID != "" {
				byScopeID[waiter.scopeID] = waiter
			}
		}
		for _, sample := range samples {
			waiter := byScopeID[sample.scopeID]
			if waiter == nil {
				continue
			}
			name, _, _, parsed := waiter.scopeMeta()
			isWorker := parsed && runner.IsAitestWorkerScopeName(name)
			age := time.Duration(0)
			if !waiter.grantedAt.IsZero() && now.After(waiter.grantedAt) {
				age = now.Sub(waiter.grantedAt)
			}
			if sample.anonOK {
				if sample.liveAnon > waiter.maxObservedAnon {
					waiter.maxObservedAnon = sample.liveAnon
				}
				if applyAutoResizeRAMLocked(mode, waiter, sample.liveAnon, age, isWorker, logf) {
					changed = true
				}
			}
			if sample.hasCPURate {
				if applyAutoResizeCPULocked(mode, waiter, sample.cpuRate, sample.idleFor, age, state, logf) {
					changed = true
				}
			}
		}
		if changed {
			queue.outstanding, queue.cpuOutstanding, queue.vramOutstanding, queue.outstandingJobs = rederiveLedgerLocked(queue)
		}
	}
	queue.mu.Unlock()

	if changed {
		queue.signal()
	}
}

func applyAutoResizeRAMLocked(mode autoResizeMode, waiter *admitWaiter, liveAnon int64, age time.Duration, isWorker bool, logf func(string, ...any)) bool {
	old := waiter.ledgerCharge()
	pin := waiter.reserve

	// Upward regret guard (rebound): applies whenever an auto-resized scope's
	// live anonymous usage exceeds its decayed ledger booking.
	if waiter.autoResized && liveAnon > old {
		rebound := roundUp64M(scalePctFloor(liveAnon, autoResizeSafetyMarginPct))
		if rebound > pin {
			rebound = pin
		}
		if rebound > old {
			if mode == autoResizeEnforce {
				waiter.charge = bookingField(rebound, pin)
				logf("aira daemon: auto-resize: ram-rebound scope=%s old=%d new=%d live_anon=%d reserve=%d",
					waiter.scopeID, old, rebound, liveAnon, pin)
				return true
			}
			logf("aira daemon: auto-resize (observe): would ram-rebound scope=%s old=%d new=%d live_anon=%d reserve=%d",
				waiter.scopeID, old, rebound, liveAnon, pin)
		}
		return false
	}

	// Conservative post-ramp decay: non-exclusive, non-worker, non-sub-reservation, age >= 3m.
	if waiter.exclusive || isWorker || waiter.isSubReservation() || age < autoResizeMinAge {
		return false
	}
	scaled := scalePctFloor(waiter.maxObservedAnon, autoResizeSafetyMarginPct)
	if scaled < autoResizeMinTargetBytes {
		scaled = autoResizeMinTargetBytes
	}
	target := roundUp64M(scaled)
	if target < old && old-target >= autoResizeMinDeltaBytes && target <= scalePctFloor(old, autoResizeDecayMaxRatioPct) {
		if mode == autoResizeEnforce {
			waiter.charge = bookingField(target, pin)
			waiter.autoResized = true
			logf("aira daemon: auto-resize: ram-decay scope=%s old=%d new=%d max_anon=%d reserve=%d",
				waiter.scopeID, old, target, waiter.maxObservedAnon, pin)
			return true
		}
		logf("aira daemon: auto-resize (observe): would ram-decay scope=%s old=%d new=%d max_anon=%d reserve=%d",
			waiter.scopeID, old, target, waiter.maxObservedAnon, pin)
	}
	return false
}

func applyAutoResizeCPULocked(mode autoResizeMode, waiter *admitWaiter, cpuRate float64, idleFor, age time.Duration, state *autoResizeState, logf func(string, ...any)) bool {
	// An overbooked lease (AIRA-438) holds no ordinary slot to give back, and a rebound
	// checks no ceiling: a downgrade would let the pool refill and then pass its bound.
	if waiter.exclusive || waiter.cpuOverbooked {
		return false
	}
	if waiter.baseCPU > 0 && waiter.cpu == 0 && cpuRate >= autoResizeCPUReboundCores {
		if mode == autoResizeEnforce {
			oldCPU := waiter.cpu
			waiter.cpu = waiter.baseCPU
			if state != nil {
				if sample, ok := state.cpuSamples[waiter.scopeID]; ok {
					sample.idleSince = time.Time{}
					state.cpuSamples[waiter.scopeID] = sample
				}
			}
			logf("aira daemon: auto-resize: cpu-rebound scope=%s old_cpu=%d new_cpu=%d cpu_rate=%.3f",
				waiter.scopeID, oldCPU, waiter.cpu, cpuRate)
			return true
		}
		logf("aira daemon: auto-resize (observe): would cpu-rebound scope=%s old_cpu=%d new_cpu=%d cpu_rate=%.3f",
			waiter.scopeID, waiter.cpu, waiter.baseCPU, cpuRate)
		return false
	}
	if age >= autoResizeMinAge && waiter.cpu > 0 && cpuRate < autoResizeCPUIdleThreshold && idleFor >= autoResizeCPUIdleWindow {
		if mode == autoResizeEnforce {
			oldCPU := waiter.cpu
			if waiter.baseCPU == 0 {
				waiter.baseCPU = waiter.cpu
			}
			waiter.cpu = 0
			logf("aira daemon: auto-resize: cpu-downgrade scope=%s old_cpu=%d new_cpu=0 cpu_rate=%.3f idle_for=%s",
				waiter.scopeID, oldCPU, cpuRate, idleFor.Round(time.Second))
			return true
		}
		logf("aira daemon: auto-resize (observe): would cpu-downgrade scope=%s old_cpu=%d new_cpu=0 cpu_rate=%.3f idle_for=%s",
			waiter.scopeID, waiter.cpu, cpuRate, idleFor.Round(time.Second))
	}
	return false
}

func validAutoResizeDeps(deps autoResizeDeps) bool {
	return deps.resolveSlice != nil && deps.snapshotCandidates != nil &&
		deps.readScopeAnon != nil && deps.readScopeCPUUsec != nil &&
		deps.readScopeCPUWaitUsec != nil && deps.readScopeCPUWeight != nil &&
		deps.applyUpdates != nil && deps.now != nil && deps.logf != nil && deps.sleep != nil
}

func runAutoResize(ctx context.Context, mode autoResizeMode, weightMode cpuWeightMode, interval time.Duration, deps autoResizeDeps) {
	observing := weightMode == cpuWeightObserve
	if (mode == autoResizeOff || mode == "") && !observing {
		<-ctx.Done()
		return
	}
	if interval <= 0 || !validAutoResizeDeps(deps) {
		log.Printf("aira daemon: auto-resize disabled: invalid configuration (interval=%s)", interval)
		<-ctx.Done()
		return
	}
	state := newAutoResizeState()
	if observing {
		state.cpuWeight = &cpuWeightObserver{}
	}
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		evaluateAutoResize(mode, &state, deps)
		if !deps.sleep(ctx, interval) {
			return
		}
	}
}

func (s *Server) runAutoResize(ctx context.Context, mode autoResizeMode, weightMode cpuWeightMode, interval time.Duration, deps autoResizeDeps) {
	runAutoResize(ctx, mode, weightMode, interval, deps)
}

func realAutoResizeDeps(s *Server) autoResizeDeps {
	return autoResizeDeps{
		resolveSlice: func() (string, bool, string) {
			return s.sliceResolver()(runner.DefaultConfineSlice)
		},
		snapshotCandidates: s.snapshotAutoResizeCandidates,
		readScopeAnon:      readScopeMemoryAnon,
		readScopeCPUUsec:   readScopeCPUUsageUsec,

		readScopeCPUWaitUsec: readScopeCPUWaitUsec,
		readScopeCPUWeight:   readScopeCPUWeight,

		applyUpdates: func(slicePath string, mode autoResizeMode, samples []autoResizeSample, state *autoResizeState, now time.Time) {
			s.applyAutoResizeUpdates(slicePath, mode, samples, state, now, log.Printf)
		},
		now:   time.Now,
		logf:  log.Printf,
		sleep: watchdogSleep,
	}
}
