package daemon

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	sysmonSchemaVersion = 1
	sysmonEnvOutputFile = "SYSMON_FILE"
	sysmonEnvMaxAge     = "AIRA_SYSMON_MAX_AGE"
	sysmonMaxFutureSkew = 2 * time.Second
	defaultSysmonMaxAge = 6 * time.Second
)

type sysmonSnapshot struct {
	SchemaVersion   int               `json:"schema_version"`
	WrittenAtUnixMs int64             `json:"written_at_unix_ms"`
	GPU             *sysmonGPUMetrics `json:"gpu"`
}

type sysmonGPUMetrics struct {
	CollectedAtUnixMs int64             `json:"collected_at_unix_ms"`
	IntervalMs        int64             `json:"interval_ms"`
	Error             string            `json:"error"`
	Devices           []sysmonGPUDevice `json:"devices"`
	TotalMemBytes     uint64            `json:"total_mem_bytes"`
	UsedMemBytes      uint64            `json:"used_mem_bytes"`
	FreeMemBytes      uint64            `json:"free_mem_bytes"`
}

type sysmonGPUDevice struct {
	MemTotalBytes uint64 `json:"mem_total_bytes"`
	MemFreeBytes  uint64 `json:"mem_free_bytes"`
	MemUsedBytes  uint64 `json:"mem_used_bytes"`
}

func sysmonMaxAgeFromEnv(capDur time.Duration) time.Duration {
	maxAge := defaultSysmonMaxAge
	if raw := strings.TrimSpace(os.Getenv(sysmonEnvMaxAge)); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
			maxAge = parsed
		}
	}
	if capDur > 0 && maxAge > capDur {
		maxAge = capDur
	}
	return maxAge
}

func sysmonCandidatePaths() []string {
	seen := make(map[string]struct{}, 3)
	var paths []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
	}
	add(os.Getenv(sysmonEnvOutputFile))
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
		add(filepath.Join(xdg, "sysmon", "metrics.json"))
	} else {
		add(filepath.Join("/", "run", "user", strconv.Itoa(os.Getuid()), "sysmon", "metrics.json"))
	}
	add("/run/sysmon/metrics.json")
	return paths
}

func sysmonTimestampFresh(unixMs int64, now time.Time, maxAge time.Duration) bool {
	if unixMs <= 0 || maxAge <= 0 {
		return false
	}
	age := now.Sub(time.UnixMilli(unixMs))
	return age >= -sysmonMaxFutureSkew && age <= maxAge
}

func parseSysmonVRAMFile(path string) (*sysmonSnapshot, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var snap sysmonSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, false
	}
	if snap.SchemaVersion != sysmonSchemaVersion {
		return nil, false
	}
	return &snap, true
}

func extractFreshSysmonVRAM(snap *sysmonSnapshot, now time.Time, maxAge time.Duration) (total, free int64, sampledAt time.Time, ok bool) {
	if snap == nil || !sysmonTimestampFresh(snap.WrittenAtUnixMs, now, maxAge) {
		return 0, 0, time.Time{}, false
	}
	gpu := snap.GPU
	if gpu == nil || gpu.Error != "" || len(gpu.Devices) == 0 {
		return 0, 0, time.Time{}, false
	}
	if !sysmonTimestampFresh(gpu.CollectedAtUnixMs, now, maxAge) {
		return 0, 0, time.Time{}, false
	}
	var sumTotal, sumFree uint64
	for _, dev := range gpu.Devices {
		if dev.MemTotalBytes > math.MaxInt64-sumTotal || dev.MemFreeBytes > math.MaxInt64-sumFree {
			return 0, 0, time.Time{}, false
		}
		sumTotal += dev.MemTotalBytes
		sumFree += dev.MemFreeBytes
	}
	if sumTotal == 0 {
		return 0, 0, time.Time{}, false
	}
	return int64(sumTotal), int64(sumFree), time.UnixMilli(gpu.CollectedAtUnixMs), true
}

func readSysmonVRAMFromPaths(paths []string, now time.Time, maxAge time.Duration) (total, free int64, sampledAt time.Time, ok bool) {
	var bestTotal, bestFree int64
	var bestSampledAt time.Time
	var bestWrittenAt int64
	var found bool
	for _, p := range paths {
		if p == "" {
			continue
		}
		snap, valid := parseSysmonVRAMFile(p)
		if !valid {
			continue
		}
		t, f, sat, validGPU := extractFreshSysmonVRAM(snap, now, maxAge)
		if !validGPU {
			continue
		}
		if !found || snap.WrittenAtUnixMs > bestWrittenAt || (snap.WrittenAtUnixMs == bestWrittenAt && sat.After(bestSampledAt)) {
			bestTotal, bestFree, bestSampledAt, bestWrittenAt, found = t, f, sat, snap.WrittenAtUnixMs, true
		}
	}
	if !found {
		return 0, 0, time.Time{}, false
	}
	return bestTotal, bestFree, bestSampledAt, true
}

func readSysmonVRAM(now time.Time, maxAge time.Duration) (total, free int64, sampledAt time.Time, ok bool) {
	return readSysmonVRAMFromPaths(sysmonCandidatePaths(), now, maxAge)
}

// newestSysmonReading is the latest GPU collection time in paths within maxAge. It
// only decides whether nvidia-smi may be launched, never what is admitted.
func newestSysmonReading(paths []string, now time.Time, maxAge time.Duration) (newest time.Time) {
	for _, p := range paths {
		snap, valid := parseSysmonVRAMFile(p)
		if !valid {
			continue
		}
		if _, _, at, ok := extractFreshSysmonVRAM(snap, now, maxAge); ok && at.After(newest) {
			newest = at
		}
	}
	return newest
}
