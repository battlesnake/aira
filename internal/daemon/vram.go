package daemon

import (
	"bufio"
	"bytes"
	"context"
	"os"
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
	// defaultVRAMStaleness bounds how old a reading may be and still admit work.
	defaultVRAMStaleness = 10 * time.Second
	vramSampleCadence    = 2 * time.Second
	// nvidia-smi normally answers in 30-80 ms. On WSL2 each launch leaks Windows
	// kernel memory, and one can block for minutes in an uninterruptible call
	// that no signal ends (AIRA-406). So it is not launched within
	// sysmonSuppressesSmi of a sysmon reading, nor within nvidiaSmiBackoff of a
	// failed or slow launch. Neither rule makes an old reading admit work.
	sysmonSuppressesSmi = 5 * time.Minute
	nvidiaSmiTimeout    = 5 * time.Second
	nvidiaSmiSlow       = 2 * time.Second
	nvidiaSmiBackoff    = 10 * time.Minute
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

// nvidiaSmiGate decides every launch: one process at a time, none soon after a
// sysmon reading or a bad launch. The backoff is kept in backoffPath, written
// before a launch and removed after a good one, so that it outlives a daemon that
// restarts or dies during a hung launch.
type nvidiaSmiGate struct {
	mu           sync.Mutex
	call         *nvidiaSmiCall // non-nil while a launch has not returned
	sysmonAt     time.Time      // newest sysmon reading seen
	blockedUntil time.Time
	backoffPath  string // empty: memory only
	loaded       bool
}

func (g *nvidiaSmiGate) noteSysmon(at time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if at.After(g.sysmonAt) {
		g.sysmonAt = at
	}
}

func (g *nvidiaSmiGate) loadLocked(now time.Time) {
	if g.loaded {
		return
	}
	g.loaded = true
	if g.backoffPath == "" {
		return
	}
	raw, err := os.ReadFile(g.backoffPath)
	if os.IsNotExist(err) {
		return
	}
	// An unreadable, torn or far-future record still means a launch went wrong.
	limit := now.Add(nvidiaSmiBackoff)
	until, parseErr := time.Parse(time.RFC3339Nano, string(raw))
	if err != nil || parseErr != nil || until.After(limit) {
		until = limit
	}
	g.blockedUntil = until
}

func (g *nvidiaSmiGate) saveLocked(until time.Time) error {
	if g.backoffPath == "" {
		return nil
	}
	return os.WriteFile(g.backoffPath, []byte(until.Format(time.RFC3339Nano)), 0o600)
}

func (g *nvidiaSmiGate) blockLocked(now time.Time) {
	g.blockedUntil = now.Add(nvidiaSmiBackoff)
	_ = g.saveLocked(g.blockedUntil) // the pre-launch record stands if this fails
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

// readNvidiaSmiGated reads through the gate. launched=false means a rule
// refused the launch, so the caller learned nothing new. Concurrent callers share
// one launch. The launch runs in its own goroutine because a process stuck in an
// uninterruptible call outlives its kill, and waiting for it would stop the sampler.
func (s *Server) readNvidiaSmiGated() (total, free int64, ok, launched bool) {
	gate := &s.vramSmiGate
	gate.mu.Lock()
	now := s.admitNowTime()
	gate.loadLocked(now)
	if now.Before(gate.blockedUntil) || (!gate.sysmonAt.IsZero() && now.Sub(gate.sysmonAt) <= sysmonSuppressesSmi) {
		gate.mu.Unlock()
		return 0, 0, false, false
	}
	call := gate.call
	if call == nil {
		if gate.saveLocked(now.Add(nvidiaSmiBackoff)) != nil {
			gate.mu.Unlock()
			return 0, 0, false, false // a launch that cannot be recorded is not made
		}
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
				gate.blockLocked(ended)
			} else if gate.backoffPath != "" {
				_ = os.Remove(gate.backoffPath)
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
			gate.blockLocked(s.admitNowTime())
		}
		gate.mu.Unlock()
		return 0, 0, false, true
	}
}

// readVRAMSnapshot returns the next reading. learned=false means that sysmon had no
// admissible reading and nvidia-smi was not launched.
func (s *Server) readVRAMSnapshot(now time.Time) (next *vramSnapshot, learned bool) {
	if s.vramReader != nil {
		total, free, ok := s.vramReader()
		return &vramSnapshot{total: total, free: free, evaluated: ok, sampledAt: s.admitNowTime()}, true
	}
	paths := s.vramSysmonPaths
	if paths == nil {
		paths = sysmonCandidatePaths()
	}
	if total, free, sampledAt, ok := readSysmonVRAMFromPaths(paths, now, s.vramSysmonMaxAgeDur()); ok {
		s.vramSmiGate.noteSysmon(sampledAt)
		return &vramSnapshot{total: total, free: free, evaluated: true, sampledAt: sampledAt}, true
	}
	s.vramSmiGate.noteSysmon(newestSysmonReading(paths, now, sysmonSuppressesSmi))
	total, free, ok, launched := s.readNvidiaSmiGated()
	return &vramSnapshot{total: total, free: free, evaluated: ok, sampledAt: s.admitNowTime()}, launched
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
	next, learned := s.readVRAMSnapshot(started)
	if s.publishVRAMSnapshot(next, learned, started) {
		s.kickAdmitQueue()
	}
}

// publishVRAMSnapshot publishes under the admission queue's lock, so a reading never
// changes between a job's fit check and its grant (AIRA-406). It reports whether
// waiting jobs should be looked at again.
func (s *Server) publishVRAMSnapshot(next *vramSnapshot, learned bool, started time.Time) bool {
	s.admitRegistryMu.Lock()
	queue := s.admitQueue
	s.admitRegistryMu.Unlock()
	if queue != nil {
		queue.mu.Lock()
		defer queue.mu.Unlock()
	}
	prev := s.vramSnap.Load()
	if !next.evaluated && prev != nil && prev.evaluated {
		age := started.Sub(prev.sampledAt)
		if age < 0 || (!learned && age <= s.vramSysmonMaxAgeDur()) {
			return false // a newer reading was published meanwhile, or this one still counts
		}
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
