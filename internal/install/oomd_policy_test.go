package install

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// The two files earlier versions of AIRA wrote, byte for byte where it matters:
// the marker line and the directives.
const (
	oldUserServiceOomd = "# aira-managed: 50-aira-oomd.conf\n[Service]\nManagedOOMMemoryPressureLimit=40%\n"
	oldUserSliceOomd   = "# aira-managed: 50-aira-oomd.conf\n[Slice]\nManagedOOMMemoryPressure=kill\n"
)

// seedOldOomdPolicy puts an earlier version's kill policy under etcRoot and
// returns its two paths (user@.service.d, user-<uid>.slice.d).
func seedOldOomdPolicy(t *testing.T, etcRoot, uid string) []string {
	t.Helper()
	paths := []string{
		filepath.Join(etcRoot, "systemd/system/user@.service.d/50-aira-oomd.conf"),
		filepath.Join(etcRoot, "systemd/system/user-"+uid+".slice.d/50-aira-oomd.conf"),
	}
	for i, content := range []string{oldUserServiceOomd, oldUserSliceOomd} {
		if err := os.MkdirAll(filepath.Dir(paths[i]), 0o755); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, paths[i], content)
	}
	return paths
}

// oomdPolicyDirective matches an active (not commented) directive that gives
// systemd-oomd a pressure-based reason to kill.
var oomdPolicyDirective = regexp.MustCompile(`(?m)^\s*(ManagedOOMMemoryPressure\w*|ManagedOOMSwap|DefaultMemoryPressure\w+)\s*=`)

// verifies: AIRA-414 — no rendered drop-in gives systemd-oomd a pressure policy.
func TestNoRenderedDropinSetsAnOomdPressurePolicy(t *testing.T) {
	rendered, err := renderSystemDropins("/etc")
	if err != nil {
		t.Fatal(err)
	}
	for _, dropin := range rendered {
		if found := oomdPolicyDirective.Find(dropin.content); found != nil {
			t.Errorf("%s sets %q", dropin.dst, found)
		}
	}
}

// verifies: AIRA-414 — a root install over an earlier version takes the kill
// policy out of systemd's view and applies that, in the order that works:
// systemd rereads its units first, then systemd-oomd asks it for the policy.
func TestRootInstallRemovesTheOldOomdKillPolicy(t *testing.T) {
	d, state := newFakeRootInstall(t)
	old := seedOldOomdPolicy(t, d.etcRoot, "1234")
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
		t.Fatal(err)
	}
	for _, path := range old {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("old kill policy still in place: %s (err=%v)", path, err)
		}
	}
	commands := make([]string, 0, len(state.commands))
	for _, argv := range state.commands {
		commands = append(commands, strings.Join(argv, " "))
	}
	joined := strings.Join(commands, "\n")
	reload, restart := strings.Index(joined, "systemctl daemon-reload"), strings.Index(joined, "systemctl restart systemd-oomd")
	if reload < 0 || restart < reload {
		t.Fatalf("want daemon-reload, then a systemd-oomd restart; got:\n%s", joined)
	}
}

// loadedUserService is what the fake systemd holds for user@<uid>.service. The
// zero value is a machine on which nothing sets a pressure policy.
type loadedUserService struct {
	mode    string
	dropins []string
}

// loadUserService reads the unit as a daemon-reload does: the drop-ins of the
// distribution and of /etc together, in order of file name, last setting wins.
func loadUserService(etcRoot, vendorFile string) loadedUserService {
	files, _ := filepath.Glob(filepath.Join(etcRoot, "systemd/system/user@.service.d/*.conf"))
	if vendorFile != "" {
		files = append(files, vendorFile)
	}
	sort.Slice(files, func(i, j int) bool { return filepath.Base(files[i]) < filepath.Base(files[j]) })
	loaded := loadedUserService{dropins: files}
	for _, file := range files {
		content, _ := os.ReadFile(file)
		for _, line := range strings.Split(string(content), "\n") {
			if value, ok := strings.CutPrefix(line, "ManagedOOMMemoryPressure="); ok {
				loaded.mode = value
			}
		}
	}
	return loaded
}

// fakeLiveOomdPolicy is `systemctl show` for the user slice and user manager:
// kill on the slice while the old file is loaded.
func fakeLiveOomdPolicy(uid int, loadedOld []string, service loadedUserService) []byte {
	slice, manager := "auto", "auto"
	for _, path := range loadedOld {
		if strings.Contains(path, ".slice.d/") {
			slice = "kill"
		}
	}
	if service.mode != "" {
		manager = service.mode
	}
	paths := strings.Join(loadedOld, " ")
	return []byte(fmt.Sprintf("ManagedOOMMemoryPressure=%s\nId=user-%d.slice\nDropInPaths=/usr/lib/a.conf %s\n\nManagedOOMMemoryPressure=%s\nId=user@%d.service\nDropInPaths=/usr/lib/b.conf %s %s\n", slice, uid, paths, manager, uid, paths, strings.Join(service.dropins, " ")))
}

func existingFiles(paths []string) []string {
	var found []string
	for _, path := range paths {
		if _, err := os.Stat(path); err == nil {
			found = append(found, path)
		}
	}
	return found
}

// verifies: AIRA-414 — only a file AIRA wrote is removed. Each refusal leaves the
// file exactly as it was, is a non-zero exit naming it, and does not stop the
// other old file from being removed.
func TestRootInstallLeavesFilesItDidNotWrite(t *testing.T) {
	const foreign = "[Slice]\nManagedOOMMemoryPressure=kill\n"
	tests := map[string]func(t *testing.T, d *installDeps, path string){
		"no marker": func(t *testing.T, _ *installDeps, path string) { mustWrite(t, path, foreign) },
		"marker not on the first line": func(t *testing.T, _ *installDeps, path string) {
			mustWrite(t, path, "# mine now\n"+oldUserSliceOomd)
		},
		"symlink to a marked file": func(t *testing.T, _ *installDeps, path string) {
			victim := filepath.Join(t.TempDir(), "victim")
			mustWrite(t, victim, oldUserSliceOomd)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(victim, path); err != nil {
				t.Fatal(err)
			}
		},
		"marked file not owned by root": func(t *testing.T, d *installDeps, path string) {
			prior := d.fstat
			d.fstat = func(fd int, stat *unix.Stat_t) error {
				err := prior(fd, stat)
				if name, _ := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd)); name == path {
					stat.Uid = 1234
				}
				return err
			}
		},
	}
	for name, plant := range tests {
		t.Run(name, func(t *testing.T) {
			d, state := newFakeRootInstall(t)
			old := seedOldOomdPolicy(t, d.etcRoot, "1234")
			plant(t, &d, old[1])
			before, err := os.ReadFile(old[1])
			if err != nil {
				t.Fatal(err)
			}
			err = runInstall(d, installOpts{memoryMax: "16G"})
			if err == nil || !strings.Contains(err.Error(), old[1]) {
				t.Fatalf("the file left in place was not reported: %v", err)
			}
			after, readErr := os.ReadFile(old[1])
			if readErr != nil || string(after) != string(before) {
				t.Fatalf("foreign file changed: err=%v content=%q", readErr, after)
			}
			if _, statErr := os.Lstat(old[0]); !os.IsNotExist(statErr) {
				t.Fatalf("aira's own old file was not removed: %v", statErr)
			}
			if state.reexec == nil {
				t.Fatal("user phase did not run")
			}
		})
	}
}

// verifies: AIRA-414 — a fresh machine gets no trace of the policy, not even the
// directory that only the old slice drop-in needed.
func TestRootInstallOnAFreshMachineCreatesNoPolicyTrace(t *testing.T) {
	d, _ := newFakeRootInstall(t)
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(d.etcRoot, "systemd/system/user-1234.slice.d")); !os.IsNotExist(err) {
		t.Fatalf("user slice drop-in directory exists: %v", err)
	}
	live, liveErr := readLiveOomdPolicy(d, 1234)
	if state, detail := evaluateOomdPolicy(d, 1234, live, liveErr); state != oomdPolicyNever {
		t.Fatalf("state=%s (%s), want %s", state, detail, oomdPolicyNever)
	}
}

// verifies: AIRA-414 — after a failed daemon-reload the files are gone but
// systemd still enforces them. That is not "removed", and the next run reloads
// although it finds no file to remove.
func TestFailedReloadIsNotReportedAsRemovedAndIsRetried(t *testing.T) {
	d, state := newFakeRootInstall(t)
	state.loadedOld = seedOldOomdPolicy(t, d.etcRoot, "1234")
	state.failCommand = "systemctl daemon-reload"
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err == nil {
		t.Fatal("failed daemon-reload was masked")
	}
	evaluate := func() oomdPolicyState {
		live, liveErr := readLiveOomdPolicy(d, 1234)
		got, _ := evaluateOomdPolicy(d, 1234, live, liveErr)
		return got
	}
	if got := evaluate(); got != oomdPolicyPresent {
		t.Fatalf("state=%s while systemd still holds the policy, want %s", got, oomdPolicyPresent)
	}
	state.failCommand, state.commands = "", nil
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
		t.Fatal(err)
	}
	if !containsArgv(state.commands, []string{"systemctl", "daemon-reload"}) || !containsArgv(state.commands, []string{"systemctl", "restart", "systemd-oomd"}) {
		t.Fatalf("second run did not apply the removal: %q", state.commands)
	}
	if got := evaluate(); got != oomdPolicyRemoved {
		t.Fatalf("state=%s, want %s", got, oomdPolicyRemoved)
	}
}

// verifies: AIRA-414 — AIRA does not need systemd-oomd: absent or stopped, it is
// neither a failure nor started.
func TestRootInstallDoesNotStartAnInactiveSystemdOomd(t *testing.T) {
	d, state := newFakeRootInstall(t)
	seedOldOomdPolicy(t, d.etcRoot, "1234")
	state.oomdState = "inactive"
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
		t.Fatal(err)
	}
	if containsArgv(state.commands, []string{"systemctl", "restart", "systemd-oomd"}) {
		t.Fatalf("started a systemd-oomd that was not running: %q", state.commands)
	}
}

// verifies: AIRA-414 — a dry run names the old files on disk and leaves them.
func TestRootDryRunPlansTheRemovalAndChangesNothing(t *testing.T) {
	d, state := newFakeRootInstall(t)
	old := seedOldOomdPolicy(t, d.etcRoot, "1234")
	if err := runInstall(d, installOpts{memoryMax: "16G", dryRun: true}); err != nil {
		t.Fatal(err)
	}
	logs := strings.Join(state.logs, "\n")
	for _, path := range old {
		if !strings.Contains(logs, "planned: remove obsolete "+path) {
			t.Errorf("removal of %s not planned: %s", path, logs)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("dry run touched %s: %v", path, err)
		}
	}
	if len(state.commands) != 0 {
		t.Fatalf("dry run ran commands: %q", state.commands)
	}
}

// verifies: AIRA-414 — the four states, as status prints them, plus the
// distribution's own kill policy, which "removed" must not hide.
func TestStatusReportsTheOomdKillPolicyTruthfully(t *testing.T) {
	const line, note = "aira oomd kill policy: ", "was not set by aira"
	retire := func(t *testing.T, path string) {
		if err := os.Rename(path, path+retiredOomdSuffix); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name  string
		setup func(t *testing.T, d *installDeps, state *fakeInstallState)
		want  oomdPolicyState
		note  bool
	}{
		{name: "never installed", setup: func(*testing.T, *installDeps, *fakeInstallState) {}, want: oomdPolicyNever},
		{name: "old files in place", want: oomdPolicyPresent, setup: func(t *testing.T, d *installDeps, s *fakeInstallState) {
			s.loadedOld = seedOldOomdPolicy(t, d.etcRoot, fmt.Sprint(s.uid))
		}},
		{name: "one of two left", want: oomdPolicyPresent, setup: func(t *testing.T, d *installDeps, s *fakeInstallState) {
			retire(t, seedOldOomdPolicy(t, d.etcRoot, fmt.Sprint(s.uid))[0])
		}},
		{name: "deleted by hand but still loaded", want: oomdPolicyPresent, setup: func(t *testing.T, d *installDeps, s *fakeInstallState) {
			s.loadedOld = obsoleteOomdDropins(d.etcRoot, s.uid)
		}},
		{name: "removed", want: oomdPolicyRemoved, setup: func(t *testing.T, d *installDeps, s *fakeInstallState) {
			for _, path := range seedOldOomdPolicy(t, d.etcRoot, fmt.Sprint(s.uid)) {
				retire(t, path)
			}
		}},
		{name: "removed, distribution still kills", want: oomdPolicyRemoved, note: true, setup: func(t *testing.T, d *installDeps, s *fakeInstallState) {
			s.userService.mode = "kill"
			for _, path := range seedOldOomdPolicy(t, d.etcRoot, fmt.Sprint(s.uid)) {
				retire(t, path)
			}
		}},
		{name: "systemd does not answer", want: oomdPolicyUnevaluated, setup: func(t *testing.T, d *installDeps, s *fakeInstallState) {
			s.livePolicyErr = errors.New("no bus")
			for _, path := range seedOldOomdPolicy(t, d.etcRoot, fmt.Sprint(s.uid)) {
				retire(t, path)
			}
		}},
		{name: "file at the path that is not aira's", want: oomdPolicyUnevaluated, setup: func(t *testing.T, d *installDeps, s *fakeInstallState) {
			old := seedOldOomdPolicy(t, d.etcRoot, fmt.Sprint(s.uid))
			retire(t, old[0])
			mustWrite(t, old[1], "[Slice]\n")
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d, state := newFakeInstall(t)
			test.setup(t, &d, state)
			if err := runStatus(d); err != nil {
				t.Fatal(err)
			}
			logs := strings.Join(state.logs, "\n")
			if !regexp.MustCompile(`(?m)^` + line + string(test.want) + `($| \()`).MatchString(logs) {
				t.Errorf("want %q%s in:\n%s", line, test.want, logs)
			}
			if got := strings.Contains(logs, note); got != test.note {
				t.Errorf("distribution note printed=%v, want %v:\n%s", got, test.note, logs)
			}
		})
	}
}

// verifies: AIRA-414 — status judges each drop-in alone, so one stale file no
// longer hides that delegation is in place.
func TestStatusReportsEachSystemDropinSeparately(t *testing.T) {
	d, state := newFakeInstall(t)
	installFakeSystemDropins(t, &d, state.home)
	path := func(suffix string) string { return filepath.Join(d.etcRoot, suffix) }
	mustWrite(t, path("systemd/oomd.conf.d/aira-oomd.conf"), "# aira-managed: aira-oomd.conf\n[OOM]\nDefaultMemoryPressureLimit=40%\n")
	mustWrite(t, path("systemd/user/session.slice.d/50-aira-oomd-protect.conf"), "[Slice]\n")
	prior := d.readFile
	d.readFile = func(name string) ([]byte, error) {
		if name == procInotifyMaxUserInstances {
			return []byte("128\n"), nil
		}
		return prior(name)
	}
	if err := runStatus(d); err != nil {
		t.Fatal(err)
	}
	logs := strings.Join(state.logs, "\n")
	for suffix, want := range map[string]string{
		"systemd/system/user@.service.d/10-aira-delegate.conf":   "up to date",
		"systemd/oomd.conf.d/aira-oomd.conf":                     "stale",
		"systemd/user/session.slice.d/50-aira-oomd-protect.conf": "foreign",
		"sysctl.d/60-inotify-aira.conf":                          "not applied",
	} {
		if !strings.Contains(logs, "system drop-in "+path(suffix)+": "+want) {
			t.Errorf("want %s %q in:\n%s", suffix, want, logs)
		}
	}
}
