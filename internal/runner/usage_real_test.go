//go:build linux

package runner

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"aira/internal/cgrouptest"
)

func skipOrFailRealCgroup(t *testing.T, format string, args ...any) {
	t.Helper()
	cgrouptest.SkipOrFailRealCgroup(t, format, args...)
}

func TestRealCgroupOOMUsageClassifiesPositiveOOM(t *testing.T) {
	parent := writableMemoryParent(t, "16777216")
	if _, err := exec.LookPath("python3"); err != nil {
		skipOrFailRealCgroup(t, "python3 is unavailable for the OOM fixture")
	}
	result, err := Confine(context.Background(), ConfineRequest{
		Slice: parent, MemoryReserve: 1,
		Argv:     []string{"python3", "-c", "x=bytearray(64*1024*1024); x[0]=1"},
		SelfPath: os.Args[0], Stderr: io.Discard,
	})
	if err != nil {
		skipOrFailRealCgroup(t, "real writable cgroup-v2 delegation unavailable: %v", err)
	}
	if result.Status.TerminatedBy != ConfineTerminatedOOM || result.Status.PeakRSS == nil || *result.Status.PeakRSS <= 0 {
		t.Fatalf("OOM discriminator result=%+v", result)
	}
}

func TestRealCgroupPeakRSSUsageIsPositive(t *testing.T) {
	// peak_rss requires the memory controller enabled on the confine cgroup. The
	// default ambient parent (e.g. an aira confine scope) may not delegate +memory
	// to its children, in which case memory.peak is absent and PeakRSS is honestly
	// unset. Here we run under a finite memory-enabled parent so the reading
	// itself is exercised.
	parent := writableMemoryParent(t, "134217728")
	if _, err := exec.LookPath("python3"); err != nil {
		skipOrFailRealCgroup(t, "python3 is unavailable for the memory fixture")
	}
	result, err := Confine(context.Background(), ConfineRequest{
		Slice: parent, MemoryReserve: 1,
		Argv:     []string{"python3", "-c", "x=bytearray(8*1024*1024); x[-1]=1"},
		SelfPath: os.Args[0], Stderr: io.Discard,
	})
	if err != nil {
		skipOrFailRealCgroup(t, "real writable cgroup-v2 delegation unavailable: %v", err)
	}
	if result.Status.PeakRSS == nil || *result.Status.PeakRSS <= 0 {
		t.Fatalf("peak RSS was not recorded: %+v", result)
	}
}

// writableMemoryParent creates a memory-controller-enabled parent cgroup so a
// child scope gets memory.peak/memory.events. memMax is the memory.max value
// ("max" = unbounded, just enables the controller for peak measurement; a low
// byte count constrains a child into a kernel OOM). The parent name is unique
// per test so concurrent/adjacent tests never collide on a fixed dir.
func writableMemoryParent(t *testing.T, memMax string) string {
	t.Helper()
	mount, err := UnifiedCgroupMount()
	if err != nil {
		skipOrFailRealCgroup(t, "cgroup-v2 unavailable: %v", err)
	}
	current, err := CurrentCgroupPath(mount)
	if err != nil {
		skipOrFailRealCgroup(t, "current cgroup unavailable: %v", err)
	}
	// The test process lives in `current`, so cgroup-v2's no-internal-process rule
	// forbids enabling +memory in current's OWN subtree_control. Create the parent
	// under current's parent (e.g. aira.slice), which already delegates +memory to
	// its children and holds no direct processes; then delegate +memory from the
	// parent to the child cgroup.
	host := filepath.Dir(current)
	name := ".aira-m16-" + strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	parent := filepath.Join(host, name)
	if err := os.Mkdir(parent, 0o755); err != nil {
		skipOrFailRealCgroup(t, "cannot create memory parent under %s: %v", host, err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(parent, "cgroup.kill"), []byte("1"), 0o644)
		_ = os.Remove(parent)
	})
	if err := os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte("+memory"), 0o644); err != nil {
		skipOrFailRealCgroup(t, "memory controller not available under %s: %v", host, err)
	}
	// Disable swap so a constrained child that exceeds memory.max is OOM-killed
	// rather than silently swapping (WSL2 has swap). Best-effort and harmless for
	// the unbounded ("max") peak case.
	_ = os.WriteFile(filepath.Join(parent, "memory.swap.max"), []byte("0"), 0o644)
	if err := os.WriteFile(filepath.Join(parent, "memory.max"), []byte(memMax), 0o644); err != nil {
		skipOrFailRealCgroup(t, "memory.max is not writable: %v", err)
	}
	return parent
}
