package install

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"aira/internal/daemon"
	"aira/internal/runner"
)

func TestProbeCapabilityRejectsOfflineAndStopping(t *testing.T) {
	for _, answer := range []string{"offline", "stopping"} {
		t.Run(answer, func(t *testing.T) {
			d, state := newFakeInstall(t)
			d.lookPath = func(name string) (string, error) {
				if name == "timeout" || name == "systemctl" {
					return "/usr/bin/" + name, nil
				}
				return "", exec.ErrNotFound
			}
			d.run = func(argv []string, stdin []byte) ([]byte, error) {
				state.commands = append(state.commands, append([]string(nil), argv...))
				return []byte(answer + "\n"), errors.New("exit status 1")
			}
			d.readFile = func(path string) ([]byte, error) {
				switch path {
				case "/proc/meminfo":
					return []byte("MemTotal:       16777216 kB\nMemAvailable:    8388608 kB\n"), nil
				case "/proc/self/cgroup":
					return []byte("0::/\n"), nil
				}
				return nil, os.ErrNotExist
			}
			report := ProbeCapability(d)
			if !strings.HasPrefix(report.SystemdUserManager, systemdUnreachable) {
				t.Fatalf("answer=%q: SystemdUserManager=%q, want unreachable prefix", answer, report.SystemdUserManager)
			}
			if err := runInstall(d, installOpts{ciValue: "auto", dryRun: true}); err != nil {
				t.Fatalf("--ci=auto --dry-run failed: %v", err)
			}
			joined := strings.Join(state.logs, "\n")
			if !strings.Contains(joined, "install mode: ci-shim") {
				t.Fatalf("expected --ci=auto to resolve to ci-shim on %q, got logs:\n%s", answer, joined)
			}
		})
	}
}

func fakeDirectCgroupSetup(t *testing.T, root, ownRel, sliceRel string) (installDeps, map[string][]byte, map[string]error) {
	t.Helper()
	files := map[string][]byte{
		"/proc/meminfo":                           []byte("MemTotal:       33554432 kB\nMemAvailable:   25165824 kB\n"),
		"/proc/self/cgroup":                       []byte("0::" + ownRel + "\n"),
		filepath.Join(root, "cgroup.controllers"): []byte("cpu memory pids\n"),
	}
	unwritable := map[string]error{}
	dirs := map[string]bool{
		root: true,
	}
	addDirChain := func(rel string) {
		rel = strings.TrimPrefix(filepath.Clean("/"+rel), "/")
		cur := root
		for _, part := range strings.Split(rel, "/") {
			if part == "" || part == "." {
				continue
			}
			cur = filepath.Join(cur, part)
			dirs[cur] = true
		}
	}
	addDirChain(ownRel)
	addDirChain(sliceRel)

	sliceDir := filepath.Join(root, strings.TrimPrefix(filepath.Clean("/"+sliceRel), "/"))
	files[filepath.Join(sliceDir, "cgroup.subtree_control")] = []byte("memory cpu\n")
	files[filepath.Join(sliceDir, "memory.max")] = []byte(strconv.FormatInt(16<<30, 10) + "\n")
	files[filepath.Join(sliceDir, "memory.high")] = []byte(strconv.FormatInt(14<<30, 10) + "\n")

	d, _ := newFakeInstall(t)
	d.cgroupRoot = root
	d.lookPath = func(name string) (string, error) {
		if name == "timeout" || name == "systemctl" {
			return "/usr/bin/" + name, nil
		}
		return "", exec.ErrNotFound
	}
	d.run = func(argv []string, _ []byte) ([]byte, error) {
		if strings.Contains(strings.Join(argv, " "), "is-system-running") {
			return []byte("offline\n"), errors.New("exit status 1")
		}
		return nil, fmt.Errorf("unexpected command in direct test: %v", argv)
	}
	d.stat = func(path string) (os.FileInfo, error) {
		clean := filepath.Clean(path)
		if dirs[clean] {
			return fakeDirInfo{name: filepath.Base(clean)}, nil
		}
		return nil, os.ErrNotExist
	}
	d.readFile = func(path string) ([]byte, error) {
		if data, ok := files[filepath.Clean(path)]; ok {
			return append([]byte(nil), data...), nil
		}
		return nil, os.ErrNotExist
	}
	d.writeFile = func(path string, data []byte, _ os.FileMode) error {
		clean := filepath.Clean(path)
		if err := unwritable[clean]; err != nil {
			return err
		}
		files[clean] = append([]byte(nil), data...)
		return nil
	}
	d.accessWritable = func(path string) error {
		return unwritable[filepath.Clean(path)]
	}
	return d, files, unwritable
}

type fakeDirInfo struct {
	os.FileInfo
	name string
}

func (f fakeDirInfo) Name() string      { return f.name }
func (f fakeDirInfo) IsDir() bool       { return true }
func (f fakeDirInfo) Mode() os.FileMode { return os.ModeDir | 0o755 }

func TestProbeDirectSliceCases(t *testing.T) {
	root := "/fake-cgroup"
	sliceDir := filepath.Join(root, "aira-root", "aira.slice")
	commonProcs := filepath.Join(root, "aira-root", "cgroup.procs")

	t.Run("ready finite", func(t *testing.T) {
		d, _, _ := fakeDirectCgroupSetup(t, root, "/aira-root/parent.scope", "/aira-root/aira.slice")
		rep := ProbeCapability(d)
		if rep.DirectSliceReady != directSliceReady || rep.DirectSlicePath != sliceDir {
			t.Fatalf("got ready=%q path=%q, want ready/%s", rep.DirectSliceReady, rep.DirectSlicePath, sliceDir)
		}
	})

	t.Run("ready writable max", func(t *testing.T) {
		d, files, _ := fakeDirectCgroupSetup(t, root, "/aira-root/parent.scope", "/aira-root/aira.slice")
		files[filepath.Join(sliceDir, "memory.max")] = []byte("max\n")
		rep := ProbeCapability(d)
		if rep.DirectSliceReady != directSliceReady || rep.DirectSliceMemoryMax != "max" {
			t.Fatalf("got ready=%q memMax=%q", rep.DirectSliceReady, rep.DirectSliceMemoryMax)
		}
	})

	t.Run("missing +memory", func(t *testing.T) {
		d, files, _ := fakeDirectCgroupSetup(t, root, "/aira-root/parent.scope", "/aira-root/aira.slice")
		files[filepath.Join(sliceDir, "cgroup.subtree_control")] = []byte("cpu pids\n")
		rep := ProbeCapability(d)
		if !strings.Contains(rep.DirectSliceReady, "lacks +memory") {
			t.Fatalf("got %q, want lacks +memory", rep.DirectSliceReady)
		}
	})

	t.Run("unbounded max unwritable", func(t *testing.T) {
		d, files, unwritable := fakeDirectCgroupSetup(t, root, "/aira-root/parent.scope", "/aira-root/aira.slice")
		files[filepath.Join(sliceDir, "memory.max")] = []byte("max\n")
		unwritable[filepath.Join(sliceDir, "memory.max")] = os.ErrPermission
		rep := ProbeCapability(d)
		if !strings.Contains(rep.DirectSliceReady, "unbounded") {
			t.Fatalf("got %q, want unbounded", rep.DirectSliceReady)
		}
	})

	t.Run("below floor", func(t *testing.T) {
		d, files, _ := fakeDirectCgroupSetup(t, root, "/aira-root/parent.scope", "/aira-root/aira.slice")
		files[filepath.Join(sliceDir, "memory.max")] = []byte(strconv.FormatInt(2<<30, 10) + "\n")
		rep := ProbeCapability(d)
		if !strings.Contains(rep.DirectSliceReady, "below 4G floor") {
			t.Fatalf("got %q, want below 4G floor", rep.DirectSliceReady)
		}
	})

	t.Run("unwritable slice dir", func(t *testing.T) {
		d, _, unwritable := fakeDirectCgroupSetup(t, root, "/aira-root/parent.scope", "/aira-root/aira.slice")
		unwritable[sliceDir] = os.ErrPermission
		rep := ProbeCapability(d)
		if !strings.Contains(rep.DirectSliceReady, "is not writable") {
			t.Fatalf("got %q, want not writable", rep.DirectSliceReady)
		}
	})

	t.Run("unwritable common ancestor cgroup.procs", func(t *testing.T) {
		d, _, unwritable := fakeDirectCgroupSetup(t, root, "/aira-root/parent.scope", "/aira-root/aira.slice")
		unwritable[commonProcs] = os.ErrPermission
		rep := ProbeCapability(d)
		if !strings.Contains(rep.DirectSliceReady, "common ancestor") {
			t.Fatalf("got %q, want common ancestor", rep.DirectSliceReady)
		}
	})

	t.Run("absent cgroup v2", func(t *testing.T) {
		d, files, _ := fakeDirectCgroupSetup(t, root, "/aira-root/parent.scope", "/aira-root/aira.slice")
		delete(files, filepath.Join(root, "cgroup.controllers"))
		delete(files, "/proc/self/cgroup")
		rep := ProbeCapability(d)
		if rep.DirectSliceReady != directSliceAbsent {
			t.Fatalf("got %q, want absent", rep.DirectSliceReady)
		}
	})
}

func TestResolveInstallModePrecedenceAndFlags(t *testing.T) {
	if _, err := parseInstallArgs([]string{"--ci=direct", "--memory-max", "16G"}); err != nil {
		t.Fatalf("--ci=direct with --memory-max should be allowed: %v", err)
	}
	if _, err := parseInstallArgs([]string{"--ci=auto", "--memory-max", "16G"}); err == nil {
		t.Fatal("--ci=auto with --memory-max must remain refused")
	}

	root := "/fake-cgroup"
	d, _, _ := fakeDirectCgroupSetup(t, root, "/aira-root/parent.scope", "/aira-root/aira.slice")

	// 1. systemd offline + direct ready -> auto chooses direct real-slice
	mode, direct, _, by, err := resolveInstallMode(d, installOpts{ciValue: "auto"})
	if err != nil || mode != runner.ConfineModeReal || !direct || !strings.Contains(by, "direct cgroup v2 slice ready") {
		t.Fatalf("auto(direct): mode=%q direct=%v by=%q err=%v", mode, direct, by, err)
	}

	// 2. systemd reachable + direct ready -> auto prefers systemd real-slice
	dSys := d
	dSys.run = func([]string, []byte) ([]byte, error) { return []byte("running\n"), nil }
	mode, direct, _, by, err = resolveInstallMode(dSys, installOpts{ciValue: "auto"})
	if err != nil || mode != runner.ConfineModeReal || direct || !strings.Contains(by, "systemd user manager reachable") {
		t.Fatalf("auto(systemd): mode=%q direct=%v by=%q err=%v", mode, direct, by, err)
	}
}

func TestRunDirectInstallTwoStageRootAndStatus(t *testing.T) {
	root := "/fake-cgroup"
	sliceDir := filepath.Join(root, "aira-root", "aira.slice")

	for _, euid := range []int{1000, 0} {
		t.Run(fmt.Sprintf("euid-%d-two-stage", euid), func(t *testing.T) {
			d, files, _ := fakeDirectCgroupSetup(t, root, "/aira-root/parent.scope", "/aira-root/aira.slice")
			files[filepath.Join(sliceDir, "memory.max")] = []byte("max\n")
			files[filepath.Join(root, "aira-root", "parent.scope", "memory.max")] = []byte(strconv.FormatInt(20<<30, 10) + "\n")
			d.geteuid = func() int { return euid }
			d.executable = func() (string, error) { return "/usr/local/bin/aira", nil }

			var logs []string
			d.logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

			var spawned *shimDaemonSpec
			running := false
			d.daemonStatus = func(paths daemon.Paths) daemon.StatusInfo {
				return daemon.StatusInfo{Running: running, Ready: running, Lock: daemon.LockInfo{PID: 555, CPUSlotsPerCore: 2}}
			}
			d.spawnShimDaemon = func(spec shimDaemonSpec) error {
				cp := spec
				spawned = &cp
				running = true
				return nil
			}

			// Stage 1: build
			if err := runInstall(d, installOpts{ciValue: "direct", stage: installStageBuild, watchdog: "enforce"}); err != nil {
				t.Fatalf("build stage failed: %v", err)
			}
			if spawned != nil {
				t.Fatal("build stage must not spawn daemon")
			}
			if got := string(files[filepath.Join(sliceDir, "memory.max")]); got != strconv.FormatInt(20<<30, 10) {
				t.Fatalf("slice memory.max=%q, want 20G bytes", got)
			}
			if got := string(files[filepath.Join(sliceDir, "memory.high")]); got == "" {
				t.Fatal("slice memory.high was not written")
			}
			rec := readShimRecord(t, d)
			if rec.Mode != runner.ConfineModeReal || rec.Capability["direct_slice_path"] != sliceDir {
				t.Fatalf("bad install record: %+v", rec)
			}

			// Stage 2: start
			if err := runInstall(d, installOpts{ciValue: "direct", stage: installStageStart, watchdog: "enforce"}); err != nil {
				t.Fatalf("start stage failed: %v", err)
			}
			if spawned == nil {
				t.Fatal("start stage did not spawn daemon")
			}
			envJoined := strings.Join(spawned.environ, "\n")
			for _, want := range []string{
				"AIRA_DAEMON_MANAGED=1",
				"AIRA_DAEMON_CONFINE_MODE=real-slice",
				"AIRA_DAEMON_WATCHDOG_MODE=enforce",
				"AIRA_DAEMON_SMALL_LANE=off",
			} {
				if !strings.Contains(envJoined, want) {
					t.Fatalf("daemon env missing %q:\n%s", want, envJoined)
				}
			}

			// Status check (must not call systemctl/loginctl!)
			logs = nil
			if err := runStatus(d); err != nil {
				t.Fatalf("runStatus failed: %v", err)
			}
			statusOut := strings.Join(logs, "\n")
			for _, want := range []string{
				"install mode: real-slice (direct cgroup v2",
				"slice path: " + sliceDir,
				"live MemoryMax:",
				"memory delegation: active (+memory)",
				"daemon reachable: yes",
			} {
				if !strings.Contains(statusOut, want) {
					t.Fatalf("status missing %q:\n%s", want, statusOut)
				}
			}
		})
	}

	t.Run("direct fails loudly when slice absent", func(t *testing.T) {
		d, files, _ := fakeDirectCgroupSetup(t, root, "/aira-root/parent.scope", "/aira-root/aira.slice")
		delete(files, filepath.Join(root, "cgroup.controllers"))
		err := runInstall(d, installOpts{ciValue: "direct"})
		if err == nil || !strings.Contains(err.Error(), CodeUnavailable) {
			t.Fatalf("expected E_INSTALL_UNAVAILABLE, got %v", err)
		}
	})
}
