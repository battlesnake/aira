package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func writeSysmonJSON(t *testing.T, dir, name string, payload any) string {
	t.Helper()
	path := filepath.Join(dir, name)
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal sysmon payload: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write sysmon file: %v", err)
	}
	return path
}

func makeSysmonPayload(schemaVersion int, writtenAt, collectedAt time.Time, gpuErr string, devices []sysmonGPUDevice) sysmonSnapshot {
	var total, free, used uint64
	for _, d := range devices {
		total += d.MemTotalBytes
		free += d.MemFreeBytes
		used += d.MemUsedBytes
	}
	return sysmonSnapshot{
		SchemaVersion:   schemaVersion,
		WrittenAtUnixMs: writtenAt.UnixMilli(),
		GPU: &sysmonGPUMetrics{
			CollectedAtUnixMs: collectedAt.UnixMilli(),
			IntervalMs:        1000,
			Error:             gpuErr,
			Devices:           devices,
			TotalMemBytes:     total,
			FreeMemBytes:      free,
			UsedMemBytes:      used,
		},
	}
}

func TestReadSysmonVRAMSingleAndMultiGPU(t *testing.T) {
	G := uint64(vramTestGiB)
	now := time.Unix(1_700_000_000, 0).UTC()
	collectedAt := now.Add(-1500 * time.Millisecond)
	writtenAt := now.Add(-500 * time.Millisecond)

	t.Run("fresh single GPU", func(t *testing.T) {
		dir := t.TempDir()
		p := writeSysmonJSON(t, dir, "metrics.json", makeSysmonPayload(
			1, writtenAt, collectedAt, "",
			[]sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 12 * G, MemUsedBytes: 4 * G}},
		))
		total, free, sampledAt, ok := readSysmonVRAMFromPaths([]string{p}, now, 6*time.Second)
		if !ok {
			t.Fatal("expected ok=true for fresh single-GPU snapshot")
		}
		if total != int64(16*G) || free != int64(12*G) {
			t.Fatalf("got total=%d free=%d, want total=%d free=%d", total, free, 16*G, 12*G)
		}
		if !sampledAt.Equal(time.UnixMilli(collectedAt.UnixMilli())) {
			t.Fatalf("got sampledAt=%v, want %v", sampledAt, time.UnixMilli(collectedAt.UnixMilli()))
		}
	})

	t.Run("fresh multi GPU sums devices", func(t *testing.T) {
		dir := t.TempDir()
		p := writeSysmonJSON(t, dir, "metrics.json", makeSysmonPayload(
			1, writtenAt, collectedAt, "",
			[]sysmonGPUDevice{
				{MemTotalBytes: 16 * G, MemFreeBytes: 10 * G, MemUsedBytes: 6 * G},
				{MemTotalBytes: 24 * G, MemFreeBytes: 20 * G, MemUsedBytes: 4 * G},
			},
		))
		total, free, sampledAt, ok := readSysmonVRAMFromPaths([]string{p}, now, 6*time.Second)
		if !ok {
			t.Fatal("expected ok=true for fresh multi-GPU snapshot")
		}
		if total != int64(40*G) || free != int64(30*G) {
			t.Fatalf("got total=%d free=%d, want total=%d free=%d", total, free, 40*G, 30*G)
		}
		if !sampledAt.Equal(time.UnixMilli(collectedAt.UnixMilli())) {
			t.Fatalf("got sampledAt=%v, want %v", sampledAt, time.UnixMilli(collectedAt.UnixMilli()))
		}
	})

	t.Run("small future clock skew within 2s accepted", func(t *testing.T) {
		dir := t.TempDir()
		future := now.Add(1500 * time.Millisecond)
		p := writeSysmonJSON(t, dir, "metrics.json", makeSysmonPayload(
			1, future, future, "",
			[]sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 8 * G}},
		))
		if _, _, _, ok := readSysmonVRAMFromPaths([]string{p}, now, 6*time.Second); !ok {
			t.Fatal("expected ok=true for timestamp within -2s clock skew tolerance")
		}
	})
}

func TestReadSysmonVRAMRejectsStaleErroredAndInvalid(t *testing.T) {
	G := uint64(vramTestGiB)
	now := time.Unix(1_700_000_000, 0).UTC()
	maxAge := 6 * time.Second
	oneDev := []sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 10 * G}}

	cases := []struct {
		name  string
		setup func(t *testing.T, dir string) string
	}{
		{
			name: "stale gpu.collected_at_unix_ms",
			setup: func(t *testing.T, dir string) string {
				return writeSysmonJSON(t, dir, "metrics.json", makeSysmonPayload(
					1, now.Add(-1*time.Second), now.Add(-7*time.Second), "", oneDev,
				))
			},
		},
		{
			name: "stale written_at_unix_ms",
			setup: func(t *testing.T, dir string) string {
				return writeSysmonJSON(t, dir, "metrics.json", makeSysmonPayload(
					1, now.Add(-7*time.Second), now.Add(-1*time.Second), "", oneDev,
				))
			},
		},
		{
			name: "future skew beyond 2s on written_at_unix_ms",
			setup: func(t *testing.T, dir string) string {
				return writeSysmonJSON(t, dir, "metrics.json", makeSysmonPayload(
					1, now.Add(3*time.Second), now, "", oneDev,
				))
			},
		},
		{
			name: "future skew beyond 2s on gpu.collected_at_unix_ms",
			setup: func(t *testing.T, dir string) string {
				return writeSysmonJSON(t, dir, "metrics.json", makeSysmonPayload(
					1, now, now.Add(3*time.Second), "", oneDev,
				))
			},
		},
		{
			name: "gpu.error non-empty",
			setup: func(t *testing.T, dir string) string {
				return writeSysmonJSON(t, dir, "metrics.json", makeSysmonPayload(
					1, now, now, "nvml: driver not loaded", oneDev,
				))
			},
		},
		{
			name: "missing gpu section",
			setup: func(t *testing.T, dir string) string {
				return writeSysmonJSON(t, dir, "metrics.json", sysmonSnapshot{
					SchemaVersion:   1,
					WrittenAtUnixMs: now.UnixMilli(),
				})
			},
		},
		{
			name: "empty gpu.devices",
			setup: func(t *testing.T, dir string) string {
				return writeSysmonJSON(t, dir, "metrics.json", makeSysmonPayload(
					1, now, now, "", nil,
				))
			},
		},
		{
			name: "zero total memory",
			setup: func(t *testing.T, dir string) string {
				return writeSysmonJSON(t, dir, "metrics.json", makeSysmonPayload(
					1, now, now, "", []sysmonGPUDevice{{MemTotalBytes: 0, MemFreeBytes: 0}},
				))
			},
		},
		{
			name: "missing file",
			setup: func(t *testing.T, dir string) string {
				return filepath.Join(dir, "does-not-exist.json")
			},
		},
		{
			name: "corrupt JSON",
			setup: func(t *testing.T, dir string) string {
				p := filepath.Join(dir, "corrupt.json")
				if err := os.WriteFile(p, []byte("{not valid json"), 0o600); err != nil {
					t.Fatal(err)
				}
				return p
			},
		},
		{
			name: "wrong schema_version",
			setup: func(t *testing.T, dir string) string {
				return writeSysmonJSON(t, dir, "metrics.json", makeSysmonPayload(
					2, now, now, "", oneDev,
				))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.setup(t, t.TempDir())
			total, free, sampledAt, ok := readSysmonVRAMFromPaths([]string{p}, now, maxAge)
			if ok || total != 0 || free != 0 || !sampledAt.IsZero() {
				t.Fatalf("got (%d,%d,%v,%v), want (0,0,zero,false)", total, free, sampledAt, ok)
			}
		})
	}
}

func TestReadSysmonVRAMCandidatePriorityPicksFreshest(t *testing.T) {
	G := uint64(vramTestGiB)
	now := time.Unix(1_700_000_000, 0).UTC()
	dir := t.TempDir()

	older := writeSysmonJSON(t, dir, "older.json", makeSysmonPayload(
		1, now.Add(-3*time.Second), now.Add(-3*time.Second), "",
		[]sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 4 * G}},
	))
	fresher := writeSysmonJSON(t, dir, "fresher.json", makeSysmonPayload(
		1, now.Add(-500*time.Millisecond), now.Add(-500*time.Millisecond), "",
		[]sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 11 * G}},
	))
	corrupt := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corrupt, []byte("{{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := writeSysmonJSON(t, dir, "stale.json", makeSysmonPayload(
		1, now.Add(-20*time.Second), now.Add(-20*time.Second), "",
		[]sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 1 * G}},
	))

	// Fresher second candidate beats older first candidate.
	total, free, sampledAt, ok := readSysmonVRAMFromPaths([]string{corrupt, stale, older, fresher}, now, 6*time.Second)
	if !ok {
		t.Fatal("expected ok=true")
	}
	if total != int64(16*G) || free != int64(11*G) {
		t.Fatalf("got total=%d free=%d, want 16G/11G from fresher file", total, free)
	}
	wantSampled := time.UnixMilli(now.Add(-500 * time.Millisecond).UnixMilli())
	if !sampledAt.Equal(wantSampled) {
		t.Fatalf("got sampledAt=%v, want %v", sampledAt, wantSampled)
	}

	// Equal timestamps preserve candidate priority order (earlier path wins).
	tieA := writeSysmonJSON(t, dir, "tieA.json", makeSysmonPayload(
		1, now.Add(-1*time.Second), now.Add(-1*time.Second), "",
		[]sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 9 * G}},
	))
	tieB := writeSysmonJSON(t, dir, "tieB.json", makeSysmonPayload(
		1, now.Add(-1*time.Second), now.Add(-1*time.Second), "",
		[]sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 2 * G}},
	))
	_, free, _, ok = readSysmonVRAMFromPaths([]string{tieA, tieB}, now, 6*time.Second)
	if !ok || free != int64(9*G) {
		t.Fatalf("on equal timestamps, expected first candidate (free=9G), got free=%d ok=%v", free, ok)
	}
}

func TestSysmonCandidatePathsOrderAndEnv(t *testing.T) {
	t.Run("with SYSMON_FILE and XDG_RUNTIME_DIR", func(t *testing.T) {
		t.Setenv(sysmonEnvOutputFile, "/tmp/custom-sysmon.json")
		t.Setenv("XDG_RUNTIME_DIR", "/run/user/9999")
		got := sysmonCandidatePaths()
		want := []string{
			"/tmp/custom-sysmon.json",
			"/run/user/9999/sysmon/metrics.json",
			"/run/sysmon/metrics.json",
		}
		if len(got) != len(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("path[%d] = %q, want %q", i, got[i], want[i])
			}
		}
	})

	t.Run("fallback to /run/user/<uid> when XDG_RUNTIME_DIR unset and deduplicates", func(t *testing.T) {
		t.Setenv(sysmonEnvOutputFile, "/run/sysmon/metrics.json")
		t.Setenv("XDG_RUNTIME_DIR", "")
		got := sysmonCandidatePaths()
		want := []string{
			"/run/sysmon/metrics.json",
			filepath.Join("/", "run", "user", strconv.Itoa(os.Getuid()), "sysmon", "metrics.json"),
		}
		if len(got) != len(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("path[%d] = %q, want %q", i, got[i], want[i])
			}
		}
	})
}

func TestSysmonMaxAgeFromEnvAndCap(t *testing.T) {
	t.Run("default 6s under 10s staleness", func(t *testing.T) {
		t.Setenv(sysmonEnvMaxAge, "")
		s := &Server{vramStaleness: 10 * time.Second}
		if got := s.vramSysmonMaxAgeDur(); got != 6*time.Second {
			t.Fatalf("got %v, want 6s", got)
		}
	})

	t.Run("capped at vramStalenessDur", func(t *testing.T) {
		t.Setenv(sysmonEnvMaxAge, "30s")
		s := &Server{vramStaleness: 10 * time.Second}
		if got := s.vramSysmonMaxAgeDur(); got != 10*time.Second {
			t.Fatalf("got %v, want 10s cap", got)
		}
	})

	t.Run("default capped when vramStaleness smaller than 6s", func(t *testing.T) {
		t.Setenv(sysmonEnvMaxAge, "")
		s := &Server{vramStaleness: 4 * time.Second}
		if got := s.vramSysmonMaxAgeDur(); got != 4*time.Second {
			t.Fatalf("got %v, want 4s cap", got)
		}
	})

	t.Run("valid env override below cap", func(t *testing.T) {
		t.Setenv(sysmonEnvMaxAge, "3s")
		s := &Server{vramStaleness: 10 * time.Second}
		if got := s.vramSysmonMaxAgeDur(); got != 3*time.Second {
			t.Fatalf("got %v, want 3s", got)
		}
	})

	t.Run("invalid env falls back to default", func(t *testing.T) {
		t.Setenv(sysmonEnvMaxAge, "not-a-duration")
		s := &Server{vramStaleness: 10 * time.Second}
		if got := s.vramSysmonMaxAgeDur(); got != 6*time.Second {
			t.Fatalf("got %v, want 6s default", got)
		}
	})
}

func TestVRAMSampleOnceSysmonWithNvidiaSmiFallback(t *testing.T) {
	G := uint64(vramTestGiB)
	dir := t.TempDir()
	now := time.Unix(1_700_000_000, 0).UTC()
	collectedAt := now.Add(-2 * time.Second)
	sysmonPath := writeSysmonJSON(t, dir, "metrics.json", makeSysmonPayload(
		1, now.Add(-500*time.Millisecond), collectedAt, "",
		[]sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 12 * G}},
	))

	fallbackCalls := 0
	s := &Server{
		vramStaleness:   10 * time.Second,
		vramSysmonPaths: []string{sysmonPath},
		vramNvidiaSmiReader: func() (int64, int64, bool) {
			fallbackCalls++
			return int64(16 * G), int64(7 * G), true
		},
	}
	s.admitNow = func() time.Time { return now }

	// 1. Fresh sysmon snapshot: fallback must NOT be invoked, and sampledAt must
	// reflect sysmon's gpu.collected_at_unix_ms (not now).
	s.vramSampleOnce()
	if fallbackCalls != 0 {
		t.Fatalf("fallback was called %d times when sysmon was fresh, want 0", fallbackCalls)
	}
	snap := s.vramCurrent()
	if !snap.evaluated || snap.total != int64(16*G) || snap.free != int64(12*G) {
		t.Fatalf("got snap=%+v, want evaluated 16G/12G", snap)
	}
	wantSampledAt := time.UnixMilli(collectedAt.UnixMilli())
	if !snap.sampledAt.Equal(wantSampledAt) {
		t.Fatalf("snap.sampledAt = %v, want sysmon gpu.collected_at_unix_ms %v", snap.sampledAt, wantSampledAt)
	}

	// Verify aira's staleness check uses sysmon's real collection timestamp:
	// collectedAt was now-2s, so advancing by 9s makes age 11s > 10s staleness.
	s.admitNow = func() time.Time { return now.Add(9 * time.Second) }
	if s.vramCurrent().evaluated {
		t.Fatal("snapshot should be stale when now - sysmon.collected_at > vramStaleness")
	}

	// 2. Stale sysmon snapshot: vramSampleOnce must fall back to nvidia-smi and
	// stamp sampledAt = admitNowTime().
	staleNow := now.Add(5 * time.Minute)
	s.admitNow = func() time.Time { return staleNow }
	s.vramSampleOnce()
	if fallbackCalls != 1 {
		t.Fatalf("fallback calls = %d after stale sysmon, want 1", fallbackCalls)
	}
	snap = s.vramCurrent()
	if !snap.evaluated || snap.total != int64(16*G) || snap.free != int64(7*G) {
		t.Fatalf("fallback snap=%+v, want evaluated 16G/7G", snap)
	}
	if !snap.sampledAt.Equal(staleNow) {
		t.Fatalf("fallback snap.sampledAt = %v, want %v", snap.sampledAt, staleNow)
	}

	// 3. Missing sysmon file: fallback must be invoked.
	s.vramSysmonPaths = []string{filepath.Join(dir, "missing.json")}
	s.vramSampleOnce()
	if fallbackCalls != 2 {
		t.Fatalf("fallback calls = %d after missing sysmon, want 2", fallbackCalls)
	}

	// 4. Existing vramReader test seam takes precedence over both sysmon and fallback.
	seamCalls := 0
	s.vramSysmonPaths = []string{sysmonPath}
	s.admitNow = func() time.Time { return now }
	s.vramReader = func() (int64, int64, bool) {
		seamCalls++
		return int64(24 * G), int64(20 * G), true
	}
	s.vramSampleOnce()
	if seamCalls != 1 {
		t.Fatalf("vramReader seam calls = %d, want 1", seamCalls)
	}
	if fallbackCalls != 2 {
		t.Fatalf("fallback calls = %d, want still 2 when vramReader is set", fallbackCalls)
	}
	snap = s.vramCurrent()
	if !snap.evaluated || snap.total != int64(24*G) || snap.free != int64(20*G) || !snap.sampledAt.Equal(now) {
		t.Fatalf("vramReader seam snap=%+v, want 24G/20G at %v", snap, now)
	}
}
