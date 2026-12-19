package daemon

import (
	"bufio"
	"bytes"
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"aira/internal/runner"
)

// VRAM admission-gating: third conjunctive resource dimension (RAM, CPU, VRAM).
// Accounting-only (no VRAM cgroup exists on NVIDIA); reads aggregate GPU memory
// off-lock via sysmon JSON with automatic fallback to nvidia-smi (s.vramReader
// seam takes precedence in tests).

const (
	defaultVRAMHeadroom  = int64(1) << 30 // 1 GiB
	defaultVRAMStaleness = 10 * time.Second
	vramSampleCadence    = 2 * time.Second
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
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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

func (s *Server) readVRAMWithTime() (total, free int64, sampledAt time.Time, ok bool) {
	if s.vramReader != nil {
		total, free, ok = s.vramReader()
		return total, free, s.admitNowTime(), ok
	}
	now := s.admitNowTime()
	maxAge := s.vramSysmonMaxAgeDur()
	if s.vramSysmonPaths != nil {
		total, free, sampledAt, ok = readSysmonVRAMFromPaths(s.vramSysmonPaths, now, maxAge)
	} else {
		total, free, sampledAt, ok = readSysmonVRAM(now, maxAge)
	}
	if ok {
		return total, free, sampledAt, true
	}
	if s.vramNvidiaSmiReader != nil {
		total, free, ok = s.vramNvidiaSmiReader()
	} else {
		total, free, ok = readNvidiaSmiVRAM()
	}
	return total, free, s.admitNowTime(), ok
}

func (s *Server) readVRAM() (total, free int64, ok bool) {
	total, free, _, ok = s.readVRAMWithTime()
	return total, free, ok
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
	total, free, sampledAt, ok := s.readVRAMWithTime()
	now := s.admitNowTime()
	prev := s.vramSnap.Swap(&vramSnapshot{total: total, free: free, evaluated: ok, sampledAt: sampledAt})
	if prev == nil || prev.evaluated != ok || prev.free != free || prev.total != total ||
		(prev.evaluated && ok && now.Sub(prev.sampledAt) > s.vramStalenessDur()) {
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
