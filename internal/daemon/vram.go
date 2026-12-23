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
// off-lock via sysmon JSON with automatic fallback to nvidia-smi (s.vramReader
// seam takes precedence in tests).

const (
	defaultVRAMHeadroom = int64(1) << 30 // 1 GiB
	// defaultVRAMStaleness is how old a reading may be and still admit work
	// (AIRA-406). An old reading cannot hide AIRA's own leases: the budget term
	// books every one, and a lease granted after the reading stays in the ramp
	// (vramGrantFloor) until a newer reading shows its memory in use. Only
	// undeclared use that started since the reading can be missed.
	defaultVRAMStaleness = 5 * time.Minute
	vramSampleCadence    = 2 * time.Second
	// nvidia-smi normally answers in 30-80 ms. On WSL2 each launch leaks Windows
	// kernel memory, and one can block for minutes in an uninterruptible call
	// that no signal ends, so a failed or slow launch stops further launches for
	// nvidiaSmiBackoff.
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
	// fromSysmon marks a sysmon reading. While it is fresh, nvidia-smi is not
	// launched even if the sysmon file has since gone missing or reports an error.
	fromSysmon bool
}

// nvidiaSmiCall is one launch; done closes after its result fields are set.
type nvidiaSmiCall struct {
	done        chan struct{}
	total, free int64
	ok          bool
}

// nvidiaSmiGate allows one nvidia-smi process at a time and holds the backoff.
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

func (s *Server) vramSysmonMaxAgeDur() time.Duration {
	return sysmonMaxAgeFromEnv(s.vramStalenessDur())
}

// readNvidiaSmiGated reads through the gate. launched=false means the backoff
// refused the read, so the caller learned nothing new. Concurrent callers share
// one launch. The launch runs in its own goroutine because a process stuck in an
// uninterruptible call outlives its kill, and waiting for it would stop the sampler.
func (s *Server) readNvidiaSmiGated() (total, free int64, ok, launched bool) {
	gate := &s.vramSmiGate
	gate.mu.Lock()
	if s.admitNowTime().Before(gate.blockedUntil) {
		gate.mu.Unlock()
		return 0, 0, false, false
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
			t, f, good := read()
			ended := s.admitNowTime()
			gate.mu.Lock()
			call.total, call.free, call.ok = t, f, good
			if !good || ended.Sub(started) > nvidiaSmiSlow {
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
		return call.total, call.free, call.ok, true
	case <-timer.C:
		gate.mu.Lock()
		if gate.call == call {
			gate.blockedUntil = s.admitNowTime().Add(nvidiaSmiBackoff)
		}
		gate.mu.Unlock()
		return 0, 0, false, true
	}
}

// readVRAMSnapshot returns the next snapshot to publish, or nil to keep the
// current one, which then ages out on its own.
func (s *Server) readVRAMSnapshot() *vramSnapshot {
	if s.vramReader != nil {
		total, free, ok := s.vramReader()
		return &vramSnapshot{total: total, free: free, evaluated: ok, sampledAt: s.admitNowTime()}
	}
	now := s.admitNowTime()
	paths := s.vramSysmonPaths
	if paths == nil {
		paths = sysmonCandidatePaths()
	}
	maxAge := s.vramSysmonMaxAgeDur()
	if total, free, sampledAt, ok := readSysmonVRAMFromPaths(paths, now, maxAge); ok {
		return &vramSnapshot{total: total, free: free, evaluated: true, sampledAt: sampledAt, fromSysmon: true}
	}
	prev := s.vramSnap.Load()
	if prev != nil && prev.evaluated && prev.fromSysmon && now.Sub(prev.sampledAt) <= maxAge {
		return nil
	}
	total, free, ok, launched := s.readNvidiaSmiGated()
	if !launched && prev != nil {
		return nil
	}
	return &vramSnapshot{total: total, free: free, evaluated: ok, sampledAt: s.admitNowTime()}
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
	next := s.readVRAMSnapshot()
	if next == nil {
		return
	}
	now := s.admitNowTime()
	prev := s.vramSnap.Swap(next)
	if prev == nil || prev.evaluated != next.evaluated || prev.free != next.free || prev.total != next.total ||
		(prev.evaluated && next.evaluated && now.Sub(prev.sampledAt) > s.vramStalenessDur()) {
		s.kickAdmitQueue()
	}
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
