package daemon

import (
	"bufio"
	"bytes"
	"context"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"aira/internal/runner"
)

// VRAM admission-gating: third conjunctive resource dimension (RAM, CPU, VRAM).
// Accounting-only (no VRAM cgroup exists on NVIDIA); reads aggregate GPU memory
// off-lock via sysmon JSON, or via nvidia-smi where sysmon has no state (s.vramReader
// seam takes precedence in tests).

const (
	defaultVRAMHeadroom = int64(1) << 30 // 1 GiB
	// defaultVRAMStaleness bounds how old a reading may be and still admit work.
	defaultVRAMStaleness = 10 * time.Second
	vramSampleCadence    = 2 * time.Second
	// nvidia-smi normally answers in 30-80 ms. On WSL2 each launch leaks Windows
	// kernel memory, and one can block for minutes in an uninterruptible call
	// that no signal ends (AIRA-406). So it is launched only where sysmon has left
	// no state file at all, and not within nvidiaSmiBackoff of a bad launch.
	nvidiaSmiTimeout = 5 * time.Second
	nvidiaSmiSlow    = 2 * time.Second
	nvidiaSmiBackoff = 10 * time.Minute
	// vramRampWindow covers newly granted GPU leases whose allocation may not
	// yet appear in nvidia-smi free.
	vramRampWindow = 10 * time.Second
)

type vramSnapshot struct {
	total     int64
	free      int64
	evaluated bool
	sampledAt time.Time
}

// nvidiaSmiCall is one launch; done closes after its result fields are set.
type nvidiaSmiCall struct {
	done        chan struct{}
	total, free int64
	ok          bool
}

// nvidiaSmiGate allows one process at a time, and none soon after a bad launch.
type nvidiaSmiGate struct {
	mu           sync.Mutex
	call         *nvidiaSmiCall // non-nil while a launch has not returned
	blockedUntil time.Time
}

// vramAdmitAvailable computes signed VRAM availability without double-counting
// running jobs against nvidia-smi free:
//
//	min(effBudget - outstanding, free - headroom - ramp)
//
// Steady-state GPU leases are already deducted from nvidia-smi free, while
// newly granted leases within vramRampWindow are protected by ramp.
func vramAdmitAvailable(budget, total, free, headroom, outstanding, ramp int64) int64 {
	effBudget := budget
	if effBudget <= 0 || (total > 0 && effBudget > total) {
		effBudget = total
	}
	budgetAvail := effBudget - outstanding
	physAvail := free - headroom - ramp
	if physAvail < budgetAvail {
		return physAvail
	}
	return budgetAvail
}

func parseNvidiaSmiMemory(out []byte) (total, free int64, ok bool) {
	scanner := bufio.NewScanner(bytes.NewReader(out))
	rows := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) != 2 {
			continue
		}
		t, okT := parseMiBField(fields[0])
		f, okF := parseMiBField(fields[1])
		if !okT || !okF {
			continue
		}
		total += t
		free += f
		rows++
	}
	if rows == 0 {
		return 0, 0, false
	}
	return total, free, true
}

func parseMiBField(field string) (int64, bool) {
	f := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(field), "MiB"))
	mib, err := strconv.ParseInt(f, 10, 64)
	if err != nil || mib < 0 {
		return 0, false
	}
	return mib << 20, true
}

func readNvidiaSmiVRAM() (total, free int64, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), nvidiaSmiTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=memory.total,memory.free", "--format=csv,noheader,nounits")
	out, err := cmd.Output()
	if err != nil {
		return 0, 0, false
	}
	return parseNvidiaSmiMemory(out)
}

// readNvidiaSmiGated reads through the gate. Concurrent callers share one launch,
// which runs in its own goroutine because a process stuck in an uninterruptible
// call outlives its kill, and waiting for it would stop the sampler.
func (s *Server) readNvidiaSmiGated() (total, free int64, ok bool) {
	gate := &s.vramSmiGate
	gate.mu.Lock()
	if s.admitNowTime().Before(gate.blockedUntil) {
		gate.mu.Unlock()
		return 0, 0, false
	}
	call := gate.call
	if call == nil {
		call = &nvidiaSmiCall{done: make(chan struct{})}
		gate.call = call
		read := s.vramNvidiaSmiReader
		if read == nil {
			read = readNvidiaSmiVRAM
		}
		go func() {
			started := s.admitNowTime()
			call.total, call.free, call.ok = read()
			ended := s.admitNowTime()
			gate.mu.Lock()
			if !call.ok || ended.Sub(started) > nvidiaSmiSlow {
				gate.blockedUntil = ended.Add(nvidiaSmiBackoff)
			}
			gate.call = nil
			gate.mu.Unlock()
			close(call.done)
		}()
	}
	gate.mu.Unlock()

	timeout := s.vramSmiTimeout
	if timeout <= 0 {
		timeout = nvidiaSmiTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-call.done:
		return call.total, call.free, call.ok
	case <-timer.C:
		gate.mu.Lock()
		if gate.call == call {
			gate.blockedUntil = s.admitNowTime().Add(nvidiaSmiBackoff)
		}
		gate.mu.Unlock()
		return 0, 0, false
	}
}

func (s *Server) readVRAMSnapshot() *vramSnapshot {
	now := s.admitNowTime()
	if s.vramReader != nil {
		total, free, ok := s.vramReader()
		return &vramSnapshot{total: total, free: free, evaluated: ok, sampledAt: now}
	}
	paths := s.vramSysmonPaths
	if paths == nil {
		paths = sysmonCandidatePaths()
	}
	total, free, sampledAt, ok := readSysmonVRAMFromPaths(paths, now, s.vramSysmonMaxAgeDur())
	if !ok && !sysmonStatePresent(paths) {
		total, free, ok = s.readNvidiaSmiGated()
		sampledAt = s.admitNowTime()
	}
	return &vramSnapshot{total: total, free: free, evaluated: ok, sampledAt: sampledAt}
}

func (s *Server) vramSysmonMaxAgeDur() time.Duration {
	return sysmonMaxAgeFromEnv(s.vramStalenessDur())
}

func (s *Server) vramHeadroomBytes() int64 {
	if s.vramHeadroom > 0 {
		return s.vramHeadroom
	}
	return defaultVRAMHeadroom
}

func (s *Server) vramStalenessDur() time.Duration {
	if s.vramStaleness > 0 {
		return s.vramStaleness
	}
	return defaultVRAMStaleness
}

func (s *Server) vramSampleOnce() {
	started := s.admitNowTime()
	if s.publishVRAMSnapshot(s.readVRAMSnapshot(), started) {
		s.kickAdmitQueue()
	}
}

// publishVRAMSnapshot publishes under the admission queue's lock, so a reading does
// not change between a job's fit check and its grant. A failed read keeps the last
// numbers, marked unevaluated: they admit nothing, but a grant already decided on
// them can still record its floor. It reports whether to look at waiting jobs again.
func (s *Server) publishVRAMSnapshot(next *vramSnapshot, started time.Time) bool {
	s.admitRegistryMu.Lock()
	queue := s.admitQueue
	s.admitRegistryMu.Unlock()
	if queue != nil {
		queue.mu.Lock()
		defer queue.mu.Unlock()
	}
	prev := s.vramSnap.Load()
	if !next.evaluated && prev != nil {
		if prev.evaluated && prev.sampledAt.After(started) {
			return false // a newer reading was published while this one was waited on
		}
		next = &vramSnapshot{total: prev.total, free: prev.free, sampledAt: prev.sampledAt}
	}
	s.vramSnap.Store(next)
	return prev == nil || prev.evaluated != next.evaluated || prev.free != next.free || prev.total != next.total ||
		(prev.evaluated && next.evaluated && s.admitNowTime().Sub(prev.sampledAt) > s.vramStalenessDur())
}

func (s *Server) vramCurrent() vramSnapshot {
	snap := s.vramSnap.Load()
	if snap == nil || !snap.evaluated {
		return vramSnapshot{}
	}
	if s.admitNowTime().Sub(snap.sampledAt) > s.vramStalenessDur() {
		return vramSnapshot{total: snap.total, free: snap.free, evaluated: false, sampledAt: snap.sampledAt}
	}
	return *snap
}

func (s *Server) vramEffectiveBudget(total int64) int64 {
	budget := s.vramBudgetBytes
	if budget <= 0 || (total > 0 && budget > total) {
		return total
	}
	return budget
}

func (s *Server) vramWaiterFitsLocked(vram, outstanding, ramp int64) bool {
	snap := s.vramCurrent()
	if !snap.evaluated {
		return false
	}
	return vram <= vramAdmitAvailable(s.vramBudgetBytes, snap.total, snap.free, s.vramHeadroomBytes(), outstanding, ramp)
}

func (s *Server) runVRAMSampler(ctx context.Context) {
	ticker := time.NewTicker(vramSampleCadence)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.vramEverRequested.Load() {
				s.vramSampleOnce()
			}
		}
	}
}

func (s *Server) fillVRAMFrame(reserve *runner.ConfineSliceReserve, outstanding int64) {
	if reserve == nil {
		return
	}
	reserve.VRAMOutstandingBytes = outstanding
	if s.vramBudgetBytes > 0 {
		reserve.VRAMBudgetBytes = s.vramBudgetBytes
	}
	raw := s.vramSnap.Load()
	switch {
	case raw == nil:
		reserve.VRAMState = runner.VRAMStateNoGPUWork
	case !raw.evaluated:
		reserve.VRAMState = runner.VRAMStateNoGPU
	case s.admitNowTime().Sub(raw.sampledAt) > s.vramStalenessDur():
		reserve.VRAMState = runner.VRAMStateStale
		reserve.VRAMTotalBytes = raw.total
		reserve.VRAMFreeBytes = raw.free
		reserve.VRAMBudgetBytes = s.vramEffectiveBudget(raw.total)
		reserve.VRAMHeadroomBytes = s.vramHeadroomBytes()
	default:
		reserve.VRAMState = runner.VRAMStateSet
		reserve.VRAMTotalBytes = raw.total
		reserve.VRAMFreeBytes = raw.free
		reserve.VRAMBudgetBytes = s.vramEffectiveBudget(raw.total)
		reserve.VRAMHeadroomBytes = s.vramHeadroomBytes()
	}
}
