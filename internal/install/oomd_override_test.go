package install

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	distroOomdPolicy = "[Service]\nManagedOOMMemoryPressure=kill\nManagedOOMMemoryPressureLimit=50%\n"
	oomdOverrideName = "systemd/system/user@.service.d/90-aira-no-oomd-kill.conf"
	wantOomdOverride = `# aira-managed: 90-aira-no-oomd-kill.conf
# Installed by ` + "`aira install`" + ` (sudo) because this machine's systemd-oomd
# package sets ManagedOOMMemoryPressure=kill here, which lets systemd-oomd kill
# the whole user manager, agent sessions included, on memory pressure. Pressure
# is stall time, not shortage. AIRA's watchdog and the kernel remain.
# To undo: delete this file, then systemctl daemon-reload.
[Service]
ManagedOOMMemoryPressure=auto
`
)

// loadDistroPolicy gives the fake machine a distribution drop-in for user@.service
// and has the fake systemd load it with whatever is already under /etc.
func loadDistroPolicy(t *testing.T, d installDeps, state *fakeRootInstallState, content string) {
	t.Helper()
	state.vendorFile = filepath.Join(t.TempDir(), "10-oomd-user-service-defaults.conf")
	mustWrite(t, state.vendorFile, content)
	state.loadedOld = existingFiles(obsoleteOomdDropins(d.etcRoot, 1234))
	state.userService = loadUserService(d.etcRoot, state.vendorFile)
}

func indexOfCommand(commands [][]string, want string) int {
	for i, argv := range commands {
		if strings.Join(argv, " ") == want {
			return i
		}
	}
	return -1
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists (err=%v)", path, err)
	}
}

// verifies: AIRA-424 — the distribution's kill is overridden by exactly the
// documented file, under a name systemd applies after the distribution's, and
// is live after one run: systemd rereads first, then systemd-oomd asks it. The
// second run changes and restarts nothing.
func TestRootInstallOverridesTheDistributionsOomdKill(t *testing.T) {
	d, state := newFakeRootInstall(t)
	loadDistroPolicy(t, d, state, distroOomdPolicy)
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(d.etcRoot, oomdOverrideName))
	if err != nil || string(got) != wantOomdOverride {
		t.Fatalf("override: err=%v content=%q", err, got)
	}
	if state.userService.mode != "auto" {
		t.Fatalf("live policy is %q after the install", state.userService.mode)
	}
	reload, restart := indexOfCommand(state.commands, "systemctl daemon-reload"), indexOfCommand(state.commands, "systemctl restart systemd-oomd")
	if reload < 0 || restart < reload {
		t.Fatalf("want daemon-reload, then a systemd-oomd restart; got %q", state.commands)
	}

	state.commands, state.writes = nil, 0
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(d.etcRoot, oomdOverrideName)); err != nil || string(got) != wantOomdOverride {
		t.Fatalf("second run did not keep the override: err=%v content=%q", err, got)
	}
	if state.writes != 0 || indexOfCommand(state.commands, "systemctl daemon-reload") >= 0 || indexOfCommand(state.commands, "systemctl restart systemd-oomd") >= 0 {
		t.Fatalf("second run was not a no-op: writes=%d commands=%q", state.writes, state.commands)
	}
}

// verifies: AIRA-424 — no override unless systemd says kill and a file AIRA did
// not write is the reason.
func TestRootInstallWritesNoOomdOverrideWithoutAForeignKill(t *testing.T) {
	tests := map[string]func(t *testing.T, d *installDeps, state *fakeRootInstallState){
		"no policy": func(*testing.T, *installDeps, *fakeRootInstallState) {},
		"distribution sets auto": func(t *testing.T, d *installDeps, state *fakeRootInstallState) {
			loadDistroPolicy(t, *d, state, "[Service]\nManagedOOMMemoryPressure=auto\n")
		},
		"the kill is aira's own old file": func(t *testing.T, d *installDeps, state *fakeRootInstallState) {
			old := seedOldOomdPolicy(t, d.etcRoot, "1234")
			mustWrite(t, old[0], "# aira-managed: 50-aira-oomd.conf\n[Service]\nManagedOOMMemoryPressure=kill\n")
			loadDistroPolicy(t, *d, state, "[Service]\n")
			if state.userService.mode != "kill" {
				t.Fatal("fixture does not kill")
			}
		},
		"systemd does not answer": func(t *testing.T, d *installDeps, state *fakeRootInstallState) {
			loadDistroPolicy(t, *d, state, distroOomdPolicy)
			prior := d.run
			d.run = func(argv []string, stdin []byte) ([]byte, error) {
				if strings.Contains(strings.Join(argv, " "), "systemctl show") {
					return nil, errors.New("System has not been booted with systemd")
				}
				return prior(argv, stdin)
			}
		},
	}
	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			d, state := newFakeRootInstall(t)
			setup(t, &d, state)
			if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
				t.Fatal(err)
			}
			mustNotExist(t, filepath.Join(d.etcRoot, oomdOverrideName))
			for _, old := range obsoleteOomdDropins(d.etcRoot, 1234) {
				mustNotExist(t, old)
			}
		})
	}
}

// verifies: AIRA-424 — an upgrade from the version that wrote its own policy
// retires that (AIRA-414) and overrides the distribution's in the same run.
func TestRootInstallRetiresTheOldPolicyAndOverridesInOneRun(t *testing.T) {
	d, state := newFakeRootInstall(t)
	old := seedOldOomdPolicy(t, d.etcRoot, "1234")
	loadDistroPolicy(t, d, state, distroOomdPolicy)
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
		t.Fatal(err)
	}
	for _, path := range old {
		mustNotExist(t, path)
		if _, err := os.Stat(path + retiredOomdSuffix); err != nil {
			t.Errorf("no retired copy: %v", err)
		}
	}
	if state.userService.mode != "auto" || len(state.loadedOld) != 0 {
		t.Fatalf("live after one run: %+v old=%q", state.userService, state.loadedOld)
	}
}

// verifies: AIRA-424 — a written file is not an applied one. After a failed
// daemon-reload the next run finds the file current and still applies it.
func TestRootInstallAppliesAnOverrideSystemdHasNotLoaded(t *testing.T) {
	d, state := newFakeRootInstall(t)
	loadDistroPolicy(t, d, state, distroOomdPolicy)
	state.failCommand = "systemctl daemon-reload"
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err == nil {
		t.Fatal("failed daemon-reload was masked")
	}
	if state.userService.mode != "kill" {
		t.Fatal("fixture applied the override without a reload")
	}
	state.failCommand, state.commands = "", nil
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
		t.Fatal(err)
	}
	if state.userService.mode != "auto" || indexOfCommand(state.commands, "systemctl restart systemd-oomd") < 0 {
		t.Fatalf("second run did not apply the override: live=%q commands=%q", state.userService.mode, state.commands)
	}
}

// verifies: AIRA-424 — an override written by another version is brought up to
// date although, being in effect, it leaves no kill to react to.
func TestRootInstallRefreshesAnInstalledOverride(t *testing.T) {
	d, state := newFakeRootInstall(t)
	path := filepath.Join(d.etcRoot, oomdOverrideName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, "# aira-managed: 90-aira-no-oomd-kill.conf\n[Service]\nManagedOOMMemoryPressure=auto\n")
	loadDistroPolicy(t, d, state, distroOomdPolicy)
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != wantOomdOverride {
		t.Fatalf("override not refreshed: err=%v content=%q", err, got)
	}
}

// verifies: AIRA-424 — a file that systemd applies after AIRA's wins, and the
// install says so instead of reporting success.
func TestRootInstallReportsAKillThatBeatsTheOverride(t *testing.T) {
	d, state := newFakeRootInstall(t)
	later := filepath.Join(d.etcRoot, "systemd/system/user@.service.d/95-admin.conf")
	if err := os.MkdirAll(filepath.Dir(later), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, later, distroOomdPolicy)
	loadDistroPolicy(t, d, state, distroOomdPolicy)
	err := runInstall(d, installOpts{memoryMax: "16G"})
	if err == nil || !strings.Contains(err.Error(), later) {
		t.Fatalf("the file that still kills was not named: %v", err)
	}
	if got, readErr := os.ReadFile(later); readErr != nil || string(got) != distroOomdPolicy {
		t.Fatalf("foreign file changed: err=%v content=%q", readErr, got)
	}
}

// verifies: AIRA-424 — a file at the override's path that AIRA did not write is
// left alone and reported.
func TestRootInstallLeavesAForeignFileAtTheOverridePath(t *testing.T) {
	const foreign = "[Service]\nTimeoutStopSec=7\n"
	d, state := newFakeRootInstall(t)
	path := filepath.Join(d.etcRoot, oomdOverrideName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, foreign)
	loadDistroPolicy(t, d, state, distroOomdPolicy)
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err == nil {
		t.Fatal("foreign file was not reported")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != foreign {
		t.Fatalf("foreign file changed: err=%v content=%q", err, got)
	}
}

// verifies: AIRA-424 — restarting user@<uid>.service or the user manager would
// kill every agent session. The root leg may run these commands and no others.
func TestRootInstallNeverRestartsTheUserManager(t *testing.T) {
	allowed := map[string]bool{
		"systemctl daemon-reload":                 true,
		"systemctl restart systemd-oomd":          true,
		"systemctl is-active systemd-oomd":        true,
		"sysctl --system":                         true,
		"timeout 10s loginctl enable-linger 1234": true,
	}
	for name, setup := range map[string]func(t *testing.T, d installDeps, state *fakeRootInstallState){
		"distribution kills": func(t *testing.T, d installDeps, state *fakeRootInstallState) {
			loadDistroPolicy(t, d, state, distroOomdPolicy)
		},
		"old aira policy too": func(t *testing.T, d installDeps, state *fakeRootInstallState) {
			seedOldOomdPolicy(t, d.etcRoot, "1234")
			loadDistroPolicy(t, d, state, distroOomdPolicy)
		},
		"oomd failed": func(t *testing.T, d installDeps, state *fakeRootInstallState) {
			state.oomdState = "failed"
			loadDistroPolicy(t, d, state, distroOomdPolicy)
		},
		"reload fails": func(t *testing.T, d installDeps, state *fakeRootInstallState) {
			state.failCommand = "systemctl daemon-reload"
			loadDistroPolicy(t, d, state, distroOomdPolicy)
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, state := newFakeRootInstall(t)
			setup(t, d, state)
			for run := 0; run < 2; run++ {
				_ = runInstall(d, installOpts{memoryMax: "16G"})
			}
			if _, err := os.Stat(filepath.Join(d.etcRoot, oomdOverrideName)); err != nil {
				t.Fatalf("the override path was not exercised: %v", err)
			}
			for _, argv := range state.commands {
				command := strings.Join(argv, " ")
				if !allowed[command] && !strings.HasPrefix(command, "timeout 10s systemctl show -p ") {
					t.Errorf("unexpected command %q", command)
				}
			}
		})
	}
}

// verifies: AIRA-424 — a dry run asks systemd nothing, so it states the
// condition rather than a verdict, and changes nothing.
func TestRootDryRunPlansTheOomdOverrideConditionally(t *testing.T) {
	d, state := newFakeRootInstall(t)
	loadDistroPolicy(t, d, state, distroOomdPolicy)
	if err := runInstall(d, installOpts{memoryMax: "16G", dryRun: true}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(d.etcRoot, oomdOverrideName)
	if want := "planned: write " + path + " only if systemd reports ManagedOOMMemoryPressure=kill for user@1234.service"; !strings.Contains(strings.Join(state.logs, "\n"), want) {
		t.Errorf("want %q in %q", want, state.logs)
	}
	mustNotExist(t, path)
	if len(state.commands) != 0 {
		t.Fatalf("dry run ran commands: %q", state.commands)
	}
}

// verifies: AIRA-424 — status prints what the override declares beside what
// systemd holds and the file that decides it.
func TestStatusReportsTheOomdOverrideDeclaredAndLive(t *testing.T) {
	type machine struct {
		d                       *installDeps
		state                   *fakeInstallState
		vendor, override, later string
	}
	load := func(m machine) { m.state.userService = loadUserService(m.d.etcRoot, m.vendor) }
	tests := []struct {
		name  string
		setup func(t *testing.T, m machine)
		want  func(m machine) string
	}{
		{name: "not needed", setup: func(t *testing.T, m machine) {
			mustWrite(t, m.vendor, "[Service]\n")
			load(m)
		}, want: func(m machine) string { return "missing; declared: nothing; live: auto (no file sets it)" }},
		{name: "distribution kills", setup: func(_ *testing.T, m machine) { load(m) },
			want: func(m machine) string { return "missing; declared: nothing; live: kill (set by " + m.vendor + ")" }},
		{name: "in effect", setup: func(t *testing.T, m machine) {
			mustWrite(t, m.override, wantOomdOverride)
			load(m)
		}, want: func(m machine) string {
			return "up to date; declared: auto; live: auto (set by " + m.override + ")"
		}},
		{name: "written, not loaded", setup: func(t *testing.T, m machine) {
			load(m)
			mustWrite(t, m.override, wantOomdOverride)
		}, want: func(m machine) string {
			return "up to date; declared: auto; live: kill (set by " + m.vendor + ")"
		}},
		{name: "beaten by a later file", setup: func(t *testing.T, m machine) {
			mustWrite(t, m.override, wantOomdOverride)
			mustWrite(t, m.later, distroOomdPolicy)
			load(m)
		}, want: func(m machine) string {
			return "up to date; declared: auto; live: kill (set by " + m.later + ")"
		}},
		{name: "edited by hand", setup: func(t *testing.T, m machine) {
			mustWrite(t, m.override, strings.Replace(wantOomdOverride, "=auto", "=kill", 1))
			load(m)
		}, want: func(m machine) string { return "stale; declared: kill; live: kill (set by " + m.override + ")" }},
		{name: "file changed since systemd read it", setup: func(t *testing.T, m machine) {
			load(m)
			mustWrite(t, m.vendor, "[Service]\nManagedOOMMemoryPressure=auto\n")
		}, want: func(m machine) string {
			return "missing; declared: nothing; live: kill (source unevaluated: " + m.vendor + " now says auto)"
		}},
		{name: "systemd does not answer", setup: func(t *testing.T, m machine) {
			mustWrite(t, m.override, wantOomdOverride)
			m.state.livePolicyErr = errors.New("no bus")
		}, want: func(m machine) string { return "up to date; declared: auto; live: unevaluated" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d, state := newFakeInstall(t)
			prior := d.lstat
			d.lstat = func(path string) (os.FileInfo, error) {
				info, err := prior(path)
				if err == nil && strings.HasPrefix(path, d.etcRoot) {
					info = ownedFileInfo{FileInfo: info}
				}
				return info, err
			}
			m := machine{d: &d, state: state, vendor: filepath.Join(t.TempDir(), "10-oomd-user-service-defaults.conf"), override: filepath.Join(d.etcRoot, oomdOverrideName)}
			m.later = filepath.Join(filepath.Dir(m.override), "95-admin.conf")
			if err := os.MkdirAll(filepath.Dir(m.override), 0o755); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, m.vendor, distroOomdPolicy)
			test.setup(t, m)
			if err := runStatus(d); err != nil {
				t.Fatal(err)
			}
			want := "oomd kill override " + m.override + ": " + test.want(m)
			for _, line := range state.logs {
				if line == want {
					return
				}
			}
			t.Errorf("want line %q in:\n%s", want, strings.Join(state.logs, "\n"))
		})
	}
}

// verifies: AIRA-424 — the install modes for a machine without systemd never
// touch /etc, root or not, whatever the distribution's files say.
func TestContainerInstallModesWriteNoOomdOverride(t *testing.T) {
	t.Run("shim as root", func(t *testing.T) {
		d, state := newFakeInstall(t)
		state.userService.mode = "kill"
		d = shimProbeDeps(t, d, state, map[string]bool{"timeout": true})
		d.geteuid = func() int { return 0 }
		d.readFile = shimProcReader(nil)
		if err := runInstall(d, installOpts{ciValue: "shim", memoryMax: "8G", stage: installStageBuild}); err != nil {
			t.Fatal(err)
		}
		mustNotExist(t, d.etcRoot)
	})
	t.Run("direct as root", func(t *testing.T) {
		d, _, _ := fakeDirectCgroupSetup(t, "/fake-cgroup", "/aira-root/parent.scope", "/aira-root/aira.slice")
		d.geteuid = func() int { return 0 }
		if err := runInstall(d, installOpts{ciValue: "direct", stage: installStageBuild, watchdog: "enforce"}); err != nil {
			t.Fatal(err)
		}
		mustNotExist(t, d.etcRoot)
	})
	t.Run("sudo, build stage", func(t *testing.T) {
		d, state := newFakeRootInstall(t)
		loadDistroPolicy(t, d, state, distroOomdPolicy)
		if err := runInstall(d, installOpts{memoryMax: "16G", stage: installStageBuild}); err != nil {
			t.Fatal(err)
		}
		mustNotExist(t, d.etcRoot)
	})
}
