//go:build linux

package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"syscall"
	"testing"
	"time"

	"aira/internal/cgrouptest"
)

func childCgroupNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Errorf("cannot list %s: %v", dir, err)
		return nil
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names
}

// verifies: AIRA-144
func TestAIRA144RemoveChildCgroupsIsPostOrderAndLeavesInterfaceFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "b", "c"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "flat"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cgroup.procs", "cgroup.events"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("populated 0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	fd, err := os.OpenFile(root, os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	scope := &linuxScope{path: root, fd: fd}

	if err := scope.removeChildCgroups(); err != nil {
		t.Fatalf("removeChildCgroups failed on a nested tree: %v — a single-level sweep cannot rmdir a child that has children of its own", err)
	}

	if names := childCgroupNames(t, root); len(names) != 0 {
		t.Fatalf("child cgroup directories survived: %v", names)
	}
	for _, name := range []string{"cgroup.procs", "cgroup.events"} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Errorf("the walk removed a non-directory entry %s: %v", name, err)
		}
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("removeChildCgroups removed the scope itself: %v", err)
	}
	if _, err := fd.Stat(); err != nil {
		t.Fatalf("removeChildCgroups closed the scope's own directory fd: %v", err)
	}
}

// verifies: AIRA-144
func TestAIRA144RemoveRefusesALiveScopeAndStripsNoChildCgroup(t *testing.T) {
	parent := cgrouptest.IsolatedScopeParent(t)
	backend := newDefaultBackend(parent)
	if err := backend.Probe(context.Background()); err != nil {
		cgrouptest.SkipOrFailRealCgroup(t, "real cgroup backend unavailable: %v", err)
	}
	scopeID := fmt.Sprintf("AIRA144-live-%d-%d", os.Getpid(), time.Now().UnixNano())
	scope, err := backend.Create(context.Background(), scopeID)
	if err != nil {
		cgrouptest.SkipOrFailRealCgroup(t, "real scope unavailable: %v", err)
	}
	defer func() { _ = scope.Kill(); _ = waitEmpty(context.Background(), scope, time.Second); _ = scope.Remove() }()

	scopeFD, err := syscall.Open(scope.Reference(), syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		cgrouptest.SkipOrFailRealCgroup(t, "scope fd unavailable: %v", err)
	}
	defer syscall.Close(scopeFD)
	command := exec.Command("/bin/sh", "-c", "sleep 60")
	command.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: scopeFD}
	if err := command.Start(); err != nil {
		cgrouptest.SkipOrFailRealCgroup(t, "start workload in scope: %v", err)
	}
	defer func() { _ = command.Process.Kill(); _, _ = command.Process.Wait() }()

	worker := filepath.Join(scope.Reference(), ".aira-worker-1")
	if err := os.Mkdir(worker, 0o755); err != nil {
		cgrouptest.SkipOrFailRealCgroup(t, "nested cgroup unavailable: %v", err)
	}

	if err := scope.Remove(); err == nil {
		t.Fatal("Remove() reported success against a scope holding a live process")
	}
	if _, err := os.Stat(worker); err != nil {
		t.Fatalf("Remove() stripped a LIVE job's empty child cgroup %s instead of refusing at its gate: %v", worker, err)
	}
	if _, err := os.Stat(scope.Reference()); err != nil {
		t.Fatalf("Remove() removed a populated scope: %v", err)
	}
	if _, err := scope.Members(); err != nil {
		t.Fatalf("a refused Remove() left the scope unusable: %v", err)
	}
}
