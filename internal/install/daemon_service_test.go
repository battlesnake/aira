package install

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aira/internal/daemon"
)

// TestInstallDaemonNoChangeRunDoesNotBounceDaemon: a byte-identical convergence
// re-run must NOT stop or restart the live machine daemon (that would drop the
// admission queue + reset the watchdog latch on a no-op); only a watchdog change
// may restart it. RED against the pre-fix unconditional stop+restart.
func TestInstallDaemonNoChangeRunDoesNotBounceDaemon(t *testing.T) {
	d, state := newFakeInstall(t)
	stops := 0
	baseStop := d.daemonStop
	d.daemonStop = func(p daemon.Paths) error { stops++; return baseStop(p) }

	if err := runInstall(d, installOpts{memoryMax: "16G", watchdog: "observe", watchdogInterval: 2 * time.Second}); err != nil {
		t.Fatal(err)
	}

	// Byte-identical convergence — must leave the live daemon untouched.
	state.commands = nil
	stops = 0
	if err := runInstall(d, installOpts{memoryMax: "16G", watchdog: "observe", watchdogInterval: 2 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if stops != 0 {
		t.Fatalf("no-change convergence run stopped the live daemon %d time(s)", stops)
	}
	for _, argv := range state.commands {
		if strings.Join(argv, " ") == "systemctl --user restart "+defaultDaemonUnit {
			t.Fatalf("no-change convergence run restarted the live daemon; commands=%q", state.commands)
		}
	}

	// A watchdog change — only a changing run may restart.
	state.commands = nil
	if err := runInstall(d, installOpts{memoryMax: "16G", watchdog: "enforce", watchdogInterval: 2 * time.Second}); err != nil {
		t.Fatal(err)
	}
	foundRestart := false
	for _, argv := range state.commands {
		if strings.Join(argv, " ") == "systemctl --user restart "+defaultDaemonUnit {
			foundRestart = true
		}
	}
	if !foundRestart {
		t.Fatalf("watchdog change did not restart daemon; commands=%q", state.commands)
	}
}

// verifies (AIRA-106): an ABSENT daemon-mode option parses to the ZERO VALUE.
// That is load-bearing, not cosmetic: it is the only signal resolveDaemonModes
// has for "keep what is installed", and pre-filling "observe" here is precisely
// what made every re-install reset the watchdog's mode.
func TestParseInstallWatchdogFlags(t *testing.T) {
	opts, err := parseInstallArgs(nil)
	if err != nil || opts.watchdog != "" || opts.sliceCeiling != "" || opts.watchdogInterval != 0 {
		t.Fatalf("absent options must parse to the zero value, got %+v err=%v", opts, err)
	}
	opts, err = parseInstallArgs([]string{"--watchdog=enforce", "--watchdog-interval", "5s", "--slice-ceiling", "enforce"})
	if err != nil || opts.watchdog != "enforce" || opts.watchdogInterval != 5*time.Second || opts.sliceCeiling != "enforce" {
		t.Fatalf("explicit=%+v err=%v", opts, err)
	}
	for _, args := range [][]string{
		{"--watchdog=invalid"}, {"--watchdog-interval=999ms"}, {"--watchdog-interval=30s"},
		{"--slice-ceiling=invalid"}, {"--slice-ceiling"}, {"--status", "--slice-ceiling=off"},
	} {
		if _, err := parseInstallArgs(args); err == nil || !strings.Contains(err.Error(), CodeArgumentInvalid) {
			t.Fatalf("args=%q err=%v", args, err)
		}
	}
}

// verifies (AIRA-106): the PRESERVATION rule, at the seam that decides it.
//
// RED against the pre-AIRA-106 behaviour, in which an omitted flag rendered the
// ship default and so silently reverted an operator's enforce on the next
// unrelated deploy -- observed live on the development box.
func TestResolveDaemonModesPreservesInstalledModes(t *testing.T) {
	installed := "# aira-managed: aira-daemon.service\n[Service]\n" +
		"Environment=AIRA_DAEMON_WATCHDOG_MODE=enforce\n" +
		"Environment=AIRA_DAEMON_WATCHDOG_INTERVAL=5s\n" +
		"Environment=AIRA_DAEMON_SLICE_CEILING_MODE=enforce\n"
	resolved, err := resolveDaemonModes(installOpts{}, installed)
	if err != nil || resolved.watchdog != "enforce" || resolved.sliceCeiling != "enforce" || resolved.watchdogInterval != 5*time.Second {
		t.Fatalf("omitted options did not preserve the installed unit: %+v err=%v", resolved, err)
	}
	resolved, err = resolveDaemonModes(installOpts{watchdog: "off", sliceCeiling: "off", watchdogInterval: time.Second}, installed)
	if err != nil || resolved.watchdog != "off" || resolved.sliceCeiling != "off" || resolved.watchdogInterval != time.Second {
		t.Fatalf("an explicit option was overridden by the installed unit: %+v err=%v", resolved, err)
	}
	// AIRA-177: the two ship defaults are DELIBERATELY DIFFERENT and are asserted
	// TOGETHER, so a blanket flip of one shared constant -- in either direction --
	// cannot pass. The watchdog ships observe because enforce kills; the slice
	// ceiling ships enforce because enforce can only make a job WAIT.
	resolved, err = resolveDaemonModes(installOpts{}, "")
	if err != nil || resolved.watchdog != "observe" || resolved.sliceCeiling != "enforce" || resolved.watchdogInterval != 2*time.Second {
		t.Fatalf("first install did not take the ship defaults (watchdog observe, slice ceiling enforce -- deliberately different): %+v err=%v", resolved, err)
	}
	// A hand-edited or newer-vocabulary unit must neither be propagated nor make
	// a later install fail: it is IGNORED and the ship default applies. AIRA-177:
	// for the slice ceiling that fall-through now lands on the ACTIVE mode rather
	// than the conservative one, deliberately (see resolveDaemonModes, and
	// TestResolveDaemonModesFreshInstallDefaultsSliceCeilingToEnforce rows f/g/h,
	// which pin it); the watchdog's own default is still the conservative one,
	// which is what this row asserts.
	resolved, err = resolveDaemonModes(installOpts{}, "Environment=AIRA_DAEMON_WATCHDOG_MODE=paranoid\nEnvironment=AIRA_DAEMON_WATCHDOG_INTERVAL=17\n")
	if err != nil || resolved.watchdog != "observe" || resolved.watchdogInterval != 2*time.Second {
		t.Fatalf("an unrecognised installed value was propagated or refused: %+v err=%v", resolved, err)
	}
	// systemd accepts a QUOTED assignment and gives a LATER assignment of the
	// same name precedence. A first-match, unquoted-only reader mis-reads both --
	// and mis-reading means falling back to the ship default, i.e. silently
	// resetting the operator's mode, the exact failure this mechanism prevents.
	for _, test := range []struct{ name, unit, want string }{
		{"quoted", "[Service]\nEnvironment=\"AIRA_DAEMON_WATCHDOG_MODE=enforce\"\n", "enforce"},
		{"later-assignment-wins", "[Service]\nEnvironment=AIRA_DAEMON_WATCHDOG_MODE=observe\nEnvironment=AIRA_DAEMON_WATCHDOG_MODE=enforce\n", "enforce"},
		{"trailing-space", "[Service]\nEnvironment=AIRA_DAEMON_WATCHDOG_MODE=enforce  \n", "enforce"},
		// A multi-assignment line is NOT parsed: it reads as absent and falls back
		// to the ship default, which is the safe direction. Pinned so a later
		// "improvement" that guesses at it has to say so.
		{"multi-assignment-falls-back", "[Service]\nEnvironment=FOO=1 AIRA_DAEMON_WATCHDOG_MODE=enforce\n", "observe"},
	} {
		resolved, err = resolveDaemonModes(installOpts{}, test.unit)
		if err != nil || resolved.watchdog != test.want {
			t.Fatalf("%s: watchdog=%q err=%v, want %q -- a mis-read here silently resets the operator's mode", test.name, resolved.watchdog, err, test.want)
		}
	}
}

// verifies (AIRA-177): the ship default for the slice ceiling is `enforce` while
// the WATCHDOG's stays `observe`, decided at the seam that decides it.
//
// The table is the whole input space of that decision. Rows f, g and h are NOT
// "a fresh box": they are a managed unit that declares no slice-ceiling mode
// resolveDaemonModes can read, because installedEnvironmentValue returns "" --
// indistinguishable from "no unit" -- for an absent line (every unit rendered by
// a pre-AIRA-106 binary), an unrecognised value, and a multi-assignment or reset
// Environment= line. They therefore reach the ship default too. That is the
// AIRA-177 plan's §1.4 DECISION, accepted on the record rather than inherited:
// the consequence is bounded to a longer admission wait (the throttle never
// reaches the terminal E_ADMIT_TOO_LARGE or scope-sizing sites), and
// `--slice-ceiling observe|off` is a durable one-command opt-out. A future
// change that prefers to distinguish "no unit" from "unit present, unreadable"
// has to edit these three assertions and say why.
//
// RED against, measured rather than asserted: no change at all (rows a, f, g,
// h); a blanket flip of a shared constant (the want-watchdog column of every row
// EXCEPT f -- f's own installed unit declares a watchdog mode, so preservation
// supplies it and the ship default is never reached there); the default applied
// BEFORE preservation (rows b, c). Rows d and e discriminate none of those: they
// pin that an explicit flag wins, with and without an installed unit, which no
// wrong implementation in that list can break.
func TestResolveDaemonModesFreshInstallDefaultsSliceCeilingToEnforce(t *testing.T) {
	const managed = "# aira-managed: aira-daemon.service\n[Service]\n"
	for _, test := range []struct {
		name             string
		flag             string
		installed        string
		wantSliceCeiling string
		wantWatchdog     string
	}{
		{"a-fresh-install", "", "", "enforce", "observe"},
		// The critical non-regression: an existing observe install re-run with no
		// flag must STAY observe. observe is the one value the new ship default
		// cannot manufacture, which is what makes this row discriminate.
		{"b-installed-observe-is-preserved", "", managed + "Environment=AIRA_DAEMON_SLICE_CEILING_MODE=observe\n", "observe", "observe"},
		{"c-installed-off-is-preserved", "", managed + "Environment=AIRA_DAEMON_SLICE_CEILING_MODE=off\n", "off", "observe"},
		{"d-explicit-opt-out-on-a-fresh-box", "observe", "", "observe", "observe"},
		{"e-explicit-beats-installed", "off", managed + "Environment=AIRA_DAEMON_SLICE_CEILING_MODE=enforce\n", "off", "observe"},
		// §1.4, input 2: a unit rendered by a pre-AIRA-106 binary has watchdog
		// lines only -- @SLICE_CEILING_MODE@ first appears in AIRA-106's asset.
		{"f-pre-aira106-unit-has-no-slice-ceiling-line", "", managed + "Environment=AIRA_DAEMON_WATCHDOG_MODE=observe\nEnvironment=AIRA_DAEMON_WATCHDOG_INTERVAL=2s\n", "enforce", "observe"},
		// §1.4, input 3: an unrecognised value states no readable preference.
		{"g-unrecognised-installed-value", "", managed + "Environment=AIRA_DAEMON_SLICE_CEILING_MODE=paranoid\n", "enforce", "observe"},
		// §1.4, input 4: a multi-assignment line is not parsed and reads as absent
		// -- the slice-ceiling mirror of the watchdog row pinned above.
		{"h-multi-assignment-line", "", managed + "Environment=FOO=1 AIRA_DAEMON_SLICE_CEILING_MODE=observe\n", "enforce", "observe"},
	} {
		resolved, err := resolveDaemonModes(installOpts{sliceCeiling: test.flag}, test.installed)
		if err != nil {
			t.Fatalf("%s: err=%v", test.name, err)
		}
		if resolved.sliceCeiling != test.wantSliceCeiling {
			t.Errorf("%s: slice ceiling=%q, want %q", test.name, resolved.sliceCeiling, test.wantSliceCeiling)
		}
		if resolved.watchdog != test.wantWatchdog {
			t.Errorf("%s: watchdog=%q, want %q -- the watchdog's own default must not move with the slice ceiling's", test.name, resolved.watchdog, test.wantWatchdog)
		}
	}
}

// verifies (AIRA-177): the new ship default reaches the RENDERED unit on a fresh
// flagless install, through renderDaemonUnit's own validDaemonMode guard and the
// under-lock re-resolve -- not just the resolver in isolation.
func TestInstallFreshDaemonUnitEnforcesSliceCeilingByDefault(t *testing.T) {
	d, state := newFakeInstall(t)
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(state.unitDir(), defaultDaemonUnit))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"AIRA_DAEMON_SLICE_CEILING_MODE=enforce",
		"AIRA_DAEMON_WATCHDOG_MODE=observe",
	} {
		if !strings.Contains(string(content), want) {
			t.Fatalf("a fresh flagless install did not render %q:\n%s", want, content)
		}
	}
}

// verifies (AIRA-177): a flagless re-install must NOT upgrade an installed
// `observe` to the new `enforce` ship default -- the retroactive-flip failure
// this ticket must not introduce.
//
// It seeds `observe` deliberately: that is the one value defaulting cannot
// produce, so unlike TestInstallDaemonReinstallPreservesModes's enforce seed
// (see the note there) this assertion still discriminates a broken preservation.
// Assertions 2 and 3 are what make it a non-regression rather than a string
// coincidence: a silent upgrade would rewrite the unit AND bounce the live
// daemon into the new mode.
func TestInstallReinstallDoesNotUpgradeObserveSliceCeiling(t *testing.T) {
	d, state := newFakeInstall(t)
	if err := runInstall(d, installOpts{memoryMax: "16G", sliceCeiling: "observe"}); err != nil {
		t.Fatal(err)
	}
	writes := state.writes
	state.commands = nil
	// The deploy case: memory sizing given, modes omitted entirely.
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(state.unitDir(), defaultDaemonUnit))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "AIRA_DAEMON_SLICE_CEILING_MODE=observe") {
		t.Fatalf("a flagless re-install silently upgraded an installed observe to the new enforce default:\n%s", content)
	}
	if state.writes != writes {
		t.Fatalf("a preserving re-install rewrote files: %d -> %d", writes, state.writes)
	}
	for _, argv := range state.commands {
		if strings.Join(argv, " ") == "systemctl --user restart "+defaultDaemonUnit {
			t.Fatalf("a preserving re-install restarted the live daemon into the new default; commands=%q", state.commands)
		}
	}
}

// verifies (AIRA-106): the ROOT RE-EXEC does not forge an explicit flag.
//
// This is the half that makes the preservation real on `sudo aira install` --
// the path install itself recommends. reexecRequestFor used to append --watchdog
// unconditionally, so the re-exec'd unprivileged install always saw an explicit
// flag and "absent means preserve" could never fire. RED against that.
func TestReexecDoesNotForwardUngivenDaemonModes(t *testing.T) {
	target := installTarget{uid: 1000, gid: 1000, home: "/home/someone", username: "someone"}
	args := strings.Join(reexecRequestFor("/usr/bin/aira", target, installOpts{memoryMax: "16G"}).args, " ")
	for _, forbidden := range []string{"--watchdog", "--watchdog-interval", "--slice-ceiling"} {
		if strings.Contains(args, forbidden) {
			t.Fatalf("re-exec argv %q forwards %s though it was never given: the unprivileged install would read it as explicit and reset the installed mode", args, forbidden)
		}
	}
	given := installOpts{watchdog: "enforce", sliceCeiling: "off", watchdogInterval: 5 * time.Second}
	args = strings.Join(reexecRequestFor("/usr/bin/aira", target, given).args, " ")
	for _, want := range []string{"--watchdog enforce", "--slice-ceiling off", "--watchdog-interval 5s"} {
		if !strings.Contains(args, want) {
			t.Fatalf("re-exec argv %q drops the explicit %q", args, want)
		}
	}
}

func TestRenderDaemonUnitIsManagedBoundedAndIndependent(t *testing.T) {
	unit, err := renderDaemonUnit("test-daemon.service", "/opt/aira bin", "/var/lib/aira state", "observe", 2*time.Second, "observe", "observe", "0.8", "8G", "1G", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"# aira-managed: test-daemon.service", `ExecStart="/opt/aira bin" daemon serve`,
		"Environment=AIRA_DAEMON_MANAGED=1", "Environment=AIRA_DAEMON_WATCHDOG_MODE=observe",
		"Environment=AIRA_DAEMON_WATCHDOG_INTERVAL=2s",
		"Environment=AIRA_DAEMON_SLICE_CEILING_MODE=observe", `Environment=XDG_STATE_HOME="/var/lib/aira state"`,
		"Environment=AIRA_DAEMON_PIN_CHARGE_MODE=observe", "Environment=AIRA_DAEMON_PIN_CHARGE_FACTOR=0.8",
		"MemoryAccounting=yes", "MemoryMax=1G", "MemoryHigh=768M", "TasksMax=2048",
		"StartLimitIntervalSec=0", "Restart=always", "WantedBy=default.target",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "Slice=") || strings.Contains(unit, "@") {
		t.Fatalf("daemon unit is copied into a slice or has placeholders:\n%s", unit)
	}
}

func TestInstallDaemonIdempotentAndWatchdogChangeRestarts(t *testing.T) {
	d, state := newFakeInstall(t)
	if err := runInstall(d, installOpts{memoryMax: "16G", watchdog: "observe", watchdogInterval: 2 * time.Second}); err != nil {
		t.Fatal(err)
	}
	writes := state.writes
	if err := runInstall(d, installOpts{memoryMax: "16G", watchdog: "observe", watchdogInterval: 2 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if state.writes != writes {
		t.Fatalf("idempotent daemon install rewrote files: %d -> %d", writes, state.writes)
	}
	if err := runInstall(d, installOpts{memoryMax: "16G", watchdog: "enforce", watchdogInterval: 2 * time.Second}); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(state.unitDir(), defaultDaemonUnit))
	if err != nil || !strings.Contains(string(content), "AIRA_DAEMON_WATCHDOG_MODE=enforce") {
		t.Fatalf("daemon content=%q err=%v", content, err)
	}
	foundRestart := false
	for _, argv := range state.commands {
		if strings.Join(argv, " ") == "systemctl --user restart "+defaultDaemonUnit {
			foundRestart = true
		}
	}
	if !foundRestart {
		t.Fatalf("watchdog change did not restart daemon; commands=%q", state.commands)
	}
}

// verifies (AIRA-106): END TO END, a re-install with NO mode flags preserves
// both installed modes and does not bounce the daemon.
//
// This is the integration form of the live defect: the operator flips a mode
// once, some later unrelated deploy runs `aira install` with no flags, and before
// this fix the unit was rewritten to observe and the daemon restarted into it.
// Both memory subsystems are covered because AIRA-106's own rollout depends on
// the slice-ceiling mode surviving exactly this sequence.
//
// AIRA-177, RECORDED COVERAGE LOSS: this test seeds sliceCeiling "enforce", and
// `enforce` is now also the ship default -- so its SLICE-CEILING half passes
// whether preservation works or not, and no longer discriminates a broken
// preservation. The watchdog and interval halves still do. The replacement pin
// is TestInstallReinstallDoesNotUpgradeObserveSliceCeiling, which seeds
// `observe`: the one value defaulting cannot manufacture. The seed is left as
// `enforce` here rather than "fixed", so the loss stays written down instead of
// being rediscovered.
func TestInstallDaemonReinstallPreservesModes(t *testing.T) {
	d, state := newFakeInstall(t)
	if err := runInstall(d, installOpts{memoryMax: "16G", watchdog: "enforce", sliceCeiling: "enforce", watchdogInterval: 5 * time.Second}); err != nil {
		t.Fatal(err)
	}
	writes := state.writes
	state.commands = nil
	// The deploy case: memory sizing given, modes omitted entirely.
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(state.unitDir(), defaultDaemonUnit))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"AIRA_DAEMON_WATCHDOG_MODE=enforce",
		"AIRA_DAEMON_SLICE_CEILING_MODE=enforce",
		"AIRA_DAEMON_WATCHDOG_INTERVAL=5s",
	} {
		if !strings.Contains(string(content), want) {
			t.Fatalf("a flagless re-install silently reset the daemon unit; want %q in:\n%s", want, content)
		}
	}
	if state.writes != writes {
		t.Fatalf("a preserving re-install rewrote files: %d -> %d", writes, state.writes)
	}
	for _, argv := range state.commands {
		if strings.Join(argv, " ") == "systemctl --user restart "+defaultDaemonUnit {
			t.Fatalf("a preserving re-install restarted the live daemon; commands=%q", state.commands)
		}
	}
}

// verifies (AIRA-106): a mode change that lands BETWEEN the pre-lock unit read
// and the install lock is preserved, not overwritten.
//
// The unit content that seeds resolveDaemonModes is read before the lock (it has
// to be: --dry-run renders and returns before ever taking one). A concurrent
// `aira install --watchdog enforce` in that window would otherwise be undone by
// this run's stale-preserved "observe", AND the daemon restarted into the
// reverted mode -- exactly the defect class the preservation exists to stop,
// through a narrower door. publishManagedUnit's own locked re-read cannot catch
// it: it compares CONTENT and has no way to recompute a preserved setting.
//
// The concurrent install is simulated at the only instant that matters, by
// rewriting the unit inside d.flock -- which is called once, immediately before
// the locked re-read. RED against resolving only before the lock.
//
// AIRA-177: the two subsystems are deliberately swapped in OPPOSITE directions
// and this asymmetry must not be "tidied" back. With the slice ceiling's ship
// default now `enforce`, a concurrent observe->enforce swap would be satisfied
// by the ship default alone, so that half would pass even against a default
// hoisted above preservation. Inverting it (enforce->observe) restores both
// discriminations at once: resolving only before the lock yields the pre-swap
// `enforce` and goes RED, and defaulting above preservation yields `enforce`
// and goes RED too. The watchdog half keeps its original observe->enforce
// direction, whose default is unchanged.
func TestInstallDaemonConcurrentModeChangeSurvivesTheLock(t *testing.T) {
	d, state := newFakeInstall(t)
	if err := runInstall(d, installOpts{memoryMax: "16G", watchdog: "observe", sliceCeiling: "enforce", watchdogInterval: 2 * time.Second}); err != nil {
		t.Fatal(err)
	}
	unitPath := filepath.Join(state.unitDir(), defaultDaemonUnit)
	installed, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	concurrent := strings.NewReplacer(
		"AIRA_DAEMON_WATCHDOG_MODE=observe", "AIRA_DAEMON_WATCHDOG_MODE=enforce",
		"AIRA_DAEMON_SLICE_CEILING_MODE=enforce", "AIRA_DAEMON_SLICE_CEILING_MODE=observe",
	).Replace(string(installed))
	if concurrent == string(installed) {
		t.Fatalf("the seeded unit did not carry watchdog observe and slice ceiling enforce:\n%s", installed)
	}
	baseFlock := d.flock
	swapped := false
	d.flock = func(fd, how int) error {
		if !swapped {
			swapped = true
			if writeErr := os.WriteFile(unitPath, []byte(concurrent), 0o644); writeErr != nil {
				t.Fatalf("simulate the concurrent install: %v", writeErr)
			}
		}
		return baseFlock(fd, how)
	}
	// The deploy case: memory sizing given, both modes omitted.
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
		t.Fatal(err)
	}
	if !swapped {
		t.Fatal("the install never took the lock; this test proved nothing")
	}
	final, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"AIRA_DAEMON_WATCHDOG_MODE=enforce", "AIRA_DAEMON_SLICE_CEILING_MODE=observe"} {
		if !strings.Contains(string(final), want) {
			t.Fatalf("a concurrent mode change was reverted by a flagless install; want %q in:\n%s", want, final)
		}
	}
}

func TestInstallDaemonMainPIDMismatchIsUnavailable(t *testing.T) {
	d, state := newFakeInstall(t)
	paths, err := d.daemonPaths()
	if err != nil {
		t.Fatal(err)
	}
	state.daemonRunning = true
	d.daemonStatus = func(daemon.Paths) daemon.StatusInfo {
		return daemon.StatusInfo{Running: true, Ready: true, Lock: daemon.LockInfo{PID: 42}}
	}
	prior := d.run
	d.run = func(argv []string, stdin []byte) ([]byte, error) {
		if strings.Join(argv, " ") == "systemctl --user show -p MainPID --value "+defaultDaemonUnit {
			return []byte("41\n"), nil
		}
		return prior(argv, stdin)
	}
	err = unavailable(verifyDaemonReachable(d, paths))
	if err == nil || !strings.Contains(err.Error(), CodeUnavailable) || !strings.Contains(err.Error(), "MainPID") {
		t.Fatalf("err=%v", err)
	}
}

func TestInstallRefusesSocketIdentityDivergence(t *testing.T) {
	d, state := newFakeInstall(t)
	priorGetenv := d.getenv
	d.getenv = func(name string) string {
		if name == "XDG_RUNTIME_DIR" {
			return filepath.Join(state.home, "client-runtime")
		}
		return priorGetenv(name)
	}
	priorRun := d.run
	d.run = func(argv []string, stdin []byte) ([]byte, error) {
		if strings.Join(argv, " ") == "systemctl --user show-environment" {
			return []byte("XDG_RUNTIME_DIR=" + filepath.Join(state.home, "manager-runtime") + "\n"), nil
		}
		return priorRun(argv, stdin)
	}
	err := runInstall(d, installOpts{memoryMax: "16G", watchdog: "observe", watchdogInterval: 2 * time.Second})
	if err == nil || !strings.Contains(err.Error(), CodeUnavailable) || !strings.Contains(err.Error(), "SocketPath") {
		t.Fatalf("err=%v", err)
	}
	if _, statErr := os.Stat(filepath.Join(state.unitDir(), defaultDaemonUnit)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("divergent install published daemon unit: %v", statErr)
	}
}

// verifies: AIRA-324 install-record pattern for the pinned-job charge discount:
// absent flags parse to the zero value; an omitted flag keeps what the installed
// unit declares; with nothing installed the ship default is OBSERVE at 0.8
// (never enforce: nothing in install turns the discount on); an unreadable or
// invalid installed value falls back to that default; explicit flags win and are
// forwarded by the sudo re-exec only when given; invalid values are refused.
// Mutations: default mode enforce (or off); the omitted flag resets an installed
// enforce; an invalid installed factor propagated; the re-exec forwards an
// ungiven flag; a three-place factor accepted.
func TestInstallPinChargeModeAndFactor(t *testing.T) {
	opts, err := parseInstallArgs(nil)
	if err != nil || opts.pinCharge != "" || opts.pinChargeFactor != "" {
		t.Fatalf("absent options must parse to the zero value: %+v %v", opts, err)
	}
	opts, err = parseInstallArgs([]string{"--pin-charge", "enforce", "--pin-charge-factor=0.9"})
	if err != nil || opts.pinCharge != "enforce" || opts.pinChargeFactor != "0.9" {
		t.Fatalf("explicit=%+v err=%v", opts, err)
	}
	for _, args := range [][]string{
		{"--pin-charge=on"}, {"--pin-charge"}, {"--pin-charge-factor=0.855"}, {"--pin-charge-factor=0.4"},
		{"--pin-charge-factor=1.5"}, {"--status", "--pin-charge=off"}, {"--status", "--pin-charge-factor=0.8"},
	} {
		if _, err := parseInstallArgs(args); err == nil || !strings.Contains(err.Error(), CodeArgumentInvalid) {
			t.Fatalf("args=%q err=%v", args, err)
		}
	}

	resolved, err := resolveDaemonModes(installOpts{}, "")
	if err != nil || resolved.pinCharge != "observe" || resolved.pinChargeFactor != "0.8" {
		t.Fatalf("first install: pin charge %q factor %q, want observe 0.8: %v", resolved.pinCharge, resolved.pinChargeFactor, err)
	}
	installed := "# aira-managed: aira-daemon.service\n[Service]\n" +
		"Environment=AIRA_DAEMON_PIN_CHARGE_MODE=enforce\n" +
		"Environment=AIRA_DAEMON_PIN_CHARGE_FACTOR=0.9\n"
	resolved, err = resolveDaemonModes(installOpts{}, installed)
	if err != nil || resolved.pinCharge != "enforce" || resolved.pinChargeFactor != "0.9" {
		t.Fatalf("omitted flags did not keep the installed enforce 0.9: %q %q %v", resolved.pinCharge, resolved.pinChargeFactor, err)
	}
	resolved, err = resolveDaemonModes(installOpts{pinCharge: "observe", pinChargeFactor: "0.8"}, installed)
	if err != nil || resolved.pinCharge != "observe" || resolved.pinChargeFactor != "0.8" {
		t.Fatalf("explicit flags lost to the installed unit: %q %q %v", resolved.pinCharge, resolved.pinChargeFactor, err)
	}
	garbled := "Environment=AIRA_DAEMON_PIN_CHARGE_MODE=turbo\nEnvironment=AIRA_DAEMON_PIN_CHARGE_FACTOR=0.1\n"
	resolved, err = resolveDaemonModes(installOpts{}, garbled)
	if err != nil || resolved.pinCharge != "observe" || resolved.pinChargeFactor != "0.8" {
		t.Fatalf("an unrecognised installed value was propagated: %q %q %v", resolved.pinCharge, resolved.pinChargeFactor, err)
	}

	target := installTarget{uid: 1000, gid: 1000, home: "/home/someone", username: "someone"}
	args := strings.Join(reexecRequestFor("/usr/bin/aira", target, installOpts{memoryMax: "16G"}).args, " ")
	if strings.Contains(args, "--pin-charge") {
		t.Fatalf("re-exec forwards an ungiven --pin-charge flag: %q", args)
	}
	args = strings.Join(reexecRequestFor("/usr/bin/aira", target, installOpts{pinCharge: "enforce", pinChargeFactor: "0.9"}).args, " ")
	for _, want := range []string{"--pin-charge enforce", "--pin-charge-factor 0.9"} {
		if !strings.Contains(args, want) {
			t.Fatalf("re-exec argv %q drops %q", args, want)
		}
	}
	if _, err := renderDaemonUnit("d.service", "/opt/aira", "/var/lib/aira", "observe", 2*time.Second, "observe", "observe", "0.855", "8G", "1G", ""); err == nil {
		t.Fatal("rendered a unit with an invalid factor")
	}
}
