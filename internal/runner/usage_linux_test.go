//go:build linux

package runner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseMemoryPeakFixtureAndAbsentIsUnevaluated(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "cgroup", "memory.peak"))
	if err != nil {
		t.Fatal(err)
	}
	got := parseMemoryPeak(data)
	if got == nil || *got != 7340032 {
		t.Fatalf("memory.peak=%v, want 7340032", got)
	}
	if got := parseMemoryPeak(nil); got != nil {
		t.Fatalf("absent memory.peak fabricated %v", *got)
	}
}

func TestParseCPUStatFixtureAndMissingKeyIsIndependent(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "cgroup", "cpu.stat"))
	if err != nil {
		t.Fatal(err)
	}
	user, sys := parseCPUStat(data)
	if user != nil && *user != 1200 || user == nil || sys == nil || *sys != 340 {
		t.Fatalf("cpu.stat user=%v sys=%v", user, sys)
	}
	user, sys = parseCPUStat([]byte("system_usec 9\n"))
	if user != nil || sys == nil || *sys != 9 {
		t.Fatalf("missing user_usec fabricated user=%v sys=%v", user, sys)
	}
}

func TestParseMemoryEventsFixturePositiveOnly(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "cgroup", "memory.events"))
	if err != nil {
		t.Fatal(err)
	}
	got := parseMemoryEvents(data)
	if got == nil || *got != 2 {
		t.Fatalf("oom_kill=%v, want 2", got)
	}
	if got := parseMemoryEvents([]byte("oom_kill 0\n")); got == nil || *got != 0 {
		t.Fatalf("zero oom_kill=%v, want a positively read zero", got)
	}
	if got := parseMemoryEvents([]byte("memory 1\n")); got != nil {
		t.Fatalf("missing oom_kill fabricated %v", *got)
	}
}

func TestReadCgroupUsageIsolatesOneFileFailure(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "memory.peak"), []byte("99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte("user_usec 7\nsystem_usec 8\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "memory.events"), 0o755); err != nil {
		t.Fatal(err)
	}
	usage := readCgroupUsage(dir)
	if usage.PeakRSS == nil || *usage.PeakRSS != 99 || usage.CPUUser == nil || *usage.CPUUser != 7 || usage.CPUSys == nil || *usage.CPUSys != 8 {
		t.Fatalf("unrelated usage was lost: %+v", usage)
	}
	if usage.OOMKill != nil {
		t.Fatalf("read failure fabricated oom evidence: %v", *usage.OOMKill)
	}
}

func int64Ptr(value int64) *int64 { return &value }
