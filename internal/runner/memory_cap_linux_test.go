//go:build linux

package runner

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"aira/internal/cgrouptest"
)

// covers: task-57 writer uses the scope FD and writes oom.group before a later
// memory.max failure.
func TestWriteScopeMemoryCapUsesScopeFDAndOOMGroupFirst(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "memory.oom.group"), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opened, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	scope := &memoryCapFDScope{confineFakeScope: confineFakeScope{}, fd: int(opened.Fd()), reference: filepath.Join(t.TempDir(), "wrong-reference")}
	if err := writeScopeMemoryCap(scope, 32<<20, 0, true); err == nil || !strings.Contains(err.Error(), "memory.max") {
		t.Fatalf("missing memory.max error=%v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "memory.oom.group"))
	if err != nil || strings.TrimSpace(string(data)) != "1" {
		t.Fatalf("oom.group data=%q err=%v", data, err)
	}
}

// verifies: task-57 max then high writes are read back through the scope FD.
func TestWriteScopeMemoryCapWritesAndVerifiesMaxAndHigh(t *testing.T) {
	dir := t.TempDir()
	for _, file := range []string{"memory.max", "memory.high"} {
		if err := os.WriteFile(filepath.Join(dir, file), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	opened, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	scope := &memoryCapFDScope{confineFakeScope: confineFakeScope{}, fd: int(opened.Fd()), reference: filepath.Join(t.TempDir(), "wrong-reference")}
	if err := writeScopeMemoryCap(scope, 32<<20, 16<<20, false); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{"memory.max": "33554432", "memory.high": "16777216"} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || strings.TrimSpace(string(data)) != want {
			t.Fatalf("%s=%q err=%v want %s", file, data, err, want)
		}
	}
}

// verifies: task-57 a non-page-aligned request verifies against the kernel's
// 4 KiB-floored read-back instead of false-failing strict textual equality.
func TestRealWriteScopeMemoryCapPageTruncation(t *testing.T) {
	parent := writableMemoryParent(t, strconv.FormatInt(512<<20, 10))
	backend := newDefaultBackend(parent)
	if err := backend.Probe(context.Background()); err != nil {
		cgrouptest.SkipOrFailRealCgroup(t, "page-floor backend unavailable: %v", err)
	}
	scope, err := backend.Create(context.Background(), "page-floor")
	if err != nil {
		cgrouptest.SkipOrFailRealCgroup(t, "page-floor scope unavailable: %v", err)
	}
	defer scope.Remove()
	request := int64(1025 << 10)
	if err := writeScopeMemoryCap(scope, request, 0, true); err != nil {
		t.Fatalf("non-page-aligned cap false-failed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(scope.Reference(), "memory.max"))
	if err != nil || strings.TrimSpace(string(data)) != strconv.FormatInt(floorMemoryPage(request), 10) {
		t.Fatalf("memory.max=%q err=%v want %d", data, err, floorMemoryPage(request))
	}
}

type memoryCapFDScope struct {
	confineFakeScope
	fd        int
	reference string
}

func (scope *memoryCapFDScope) FD() int           { return scope.fd }
func (scope *memoryCapFDScope) Reference() string { return scope.reference }

// verifies: task-57 confine reports ancestor-limited honestly when its verified
// scope cap is not below the effective parent cap.
func TestRealConfineScopeMemoryCapAncestorLimitedReporting(t *testing.T) {
	parent := confineMemoryParent(t, strconv.FormatInt(64<<20, 10))
	ancestor, finite := effectiveConfineCap(parent)
	if !finite {
		cgrouptest.SkipOrFailRealCgroup(t, "parent has no finite effective cap")
	}
	requestMax := ancestor + 16<<20
	result, err := Confine(context.Background(), ConfineRequest{
		Slice: parent, Argv: []string{"/bin/true"}, SelfPath: os.Args[0], Stderr: io.Discard,
		MemoryReserve: 1 << 20, ScopeMemoryMax: requestMax, AdmissionMaxWait: 10 * time.Millisecond,
	})
	if err != nil {
		cgrouptest.SkipOrFailRealCgroup(t, "ancestor-limited confine: %v", err)
	}
	if result.Status.ScopeMemoryBinding != "ancestor-limited" || result.Status.ScopeMemoryEffective != ancestor || result.Status.ScopeMemoryMax != floorMemoryPage(requestMax) {
		t.Fatalf("ancestor-limited status=%+v ancestor=%d", result.Status, ancestor)
	}
}

// verifies: task-57 missing +memory delegation is repaired by confine.
func TestRealScopeMemoryCapDelegationBehavior(t *testing.T) {
	newParent := func(t *testing.T) string {
		t.Helper()
		parent := cgrouptest.IsolatedScopeParent(t)
		if err := os.WriteFile(filepath.Join(parent, "memory.max"), []byte(strconv.FormatInt(512<<20, 10)), 0o644); err != nil {
			cgrouptest.SkipOrFailRealCgroup(t, "parent memory.max unavailable: %v", err)
		}
		return parent
	}
	t.Run("confine repairs delegation", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		result, err := Confine(context.Background(), ConfineRequest{
			Slice: newParent(t), MemoryReserve: 1, ScopeMemoryMax: 32 << 20,
			Argv: []string{"/bin/sh", "-c", `: > "$1"`, "sh", marker}, SelfPath: os.Args[0], Stderr: io.Discard,
		})
		if err != nil || result.Exit != 0 {
			t.Fatalf("result=%+v error=%v", result, err)
		}
		if _, statErr := os.Stat(marker); statErr != nil {
			t.Fatalf("target did not run: %v", statErr)
		}
	})
}
