package install

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aira/internal/runner"
)

// installThenUpgrade installs 50G/46G, applies setup, then re-runs a flag-less
// install from a changed binary: the owner's "upgrade aira" while a resize is
// half applied. It returns the second run's log and fails unless that run
// succeeded AND restarted the daemon onto the new binary.
func installThenUpgrade(t *testing.T, setup func(*fakeInstallState)) (installDeps, *fakeInstallState, string) {
	t.Helper()
	d, state := newFakeInstall(t)
	if err := runInstall(d, installOpts{memoryMax: "50G", memoryHigh: "46G"}); err != nil {
		t.Fatalf("seed install: %v", err)
	}
	setup(state)
	state.binaryDiffers = true
	state.logs, state.commands = nil, nil
	if err := runInstall(d, installOpts{}); err != nil {
		t.Fatalf("install with differing live limits failed: %v\n%s", err, strings.Join(state.logs, "\n"))
	}
	if !state.restartSeen {
		t.Fatalf("daemon was not restarted onto the new binary: %q", state.commands)
	}
	return d, state, strings.Join(state.logs, "\n")
}

func statusText(t *testing.T, d installDeps, state *fakeInstallState) string {
	t.Helper()
	state.logs = nil
	if err := runStatus(d); err != nil {
		t.Fatalf("status: %v", err)
	}
	return strings.Join(state.logs, "\n")
}

func requireLines(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

func writeDropIn(t *testing.T, state *fakeInstallState, name, content string) string {
	t.Helper()
	path := filepath.Join(state.home, "user.control", "aira.slice.d", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, content)
	state.dropIns = append(state.dropIns, path)
	return path
}

const (
	bytes40G = "42949672960"
	bytes44G = "47244640256"
	bytes60G = "64424509440"
)

// verifies: AIRA-412 (a live limit that differs from its declaration is a named
// pending state; the install succeeds and the daemon is upgraded).
func TestInstallUpgradesDaemonWhileLiveLimitsDiffer(t *testing.T) {
	for _, test := range []struct {
		name string
		live map[string]string
		want []string
	}{
		{"live maximum above declared", map[string]string{"memory.max": bytes60G},
			[]string{"slice limit pending: MemoryMax declared 50G, live 60.00GiB (" + bytes60G + " bytes)"}},
		{"live maximum below declared", map[string]string{"memory.max": bytes44G},
			[]string{"slice limit pending: MemoryMax declared 50G, live 44.00GiB (" + bytes44G + " bytes)"}},
		{"live maximum unlimited", map[string]string{"memory.max": "max"},
			[]string{"slice limit pending: MemoryMax declared 50G, live infinity"}},
		{"live high above declared and above maximum", map[string]string{"memory.high": bytes60G},
			[]string{"slice limit pending: MemoryHigh declared 46G, live 60.00GiB (" + bytes60G + " bytes)", "live MemoryHigh is inert"}},
		{"live high below declared", map[string]string{"memory.high": bytes40G},
			[]string{"slice limit pending: MemoryHigh declared 46G, live 40.00GiB (" + bytes40G + " bytes)"}},
		{"live swap differs", map[string]string{"memory.swap.max": "0"},
			[]string{"slice limit pending: MemorySwapMax declared 8G, live 0.00GiB (0 bytes)"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, logs := installThenUpgrade(t, func(s *fakeInstallState) { s.liveOverride = test.live })
			requireLines(t, logs, append(test.want, "no drop-in sets it", "aira.slice live limits: pending")...)
			// A resize in progress is not a missing delegation: re-login cannot fix it.
			if strings.Contains(logs, "re-login") || !strings.Contains(logs, "memory delegation: active") {
				t.Errorf("a limit mismatch was reported as a delegation fault:\n%s", logs)
			}
		})
	}
}

// verifies: AIRA-412 (a value that cannot be read is unevaluated, never applied).
func TestInstallUpgradesDaemonWhenLiveLimitIsUnreadable(t *testing.T) {
	for _, file := range []string{"memory.max", "memory.high"} {
		t.Run(file, func(t *testing.T) {
			_, _, logs := installThenUpgrade(t, func(s *fakeInstallState) { s.liveUnreadable = map[string]bool{file: true} })
			requireLines(t, logs, "slice limit unevaluated: ", "live value unreadable", "aira.slice live limits: unevaluated")
			if strings.Contains(logs, "live limits: applied") {
				t.Errorf("unreadable limit was reported as applied:\n%s", logs)
			}
		})
	}
}

func TestInstallReportsAppliedWhenLiveMatches(t *testing.T) {
	d, state, logs := installThenUpgrade(t, func(*fakeInstallState) {})
	requireLines(t, logs, "aira.slice live limits: applied")
	for _, text := range []string{logs, statusText(t, d, state)} {
		if strings.Contains(text, "pending") || strings.Contains(text, "inert") || strings.Contains(text, "not written by aira") {
			t.Errorf("a converged slice reported a problem:\n%s", text)
		}
	}
}

// The box state of 2026-12-24: a set-property drop-in holds the soft limit at
// 60 GiB over a 50 GiB hard limit, a second one repeats the declared swap limit.
// verifies: AIRA-412
func TestForeignDropInIsNamedAsSourceAndNeverChangedOrPrinted(t *testing.T) {
	const highBody = "# SECRET-MARKER\n[Slice]\nMemoryHigh=" + bytes60G + "\n"
	var high, swap string
	d, state, logs := installThenUpgrade(t, func(s *fakeInstallState) {
		s.liveOverride = map[string]string{"memory.high": bytes60G}
		high = writeDropIn(t, s, "50-MemoryHigh.conf", highBody)
		swap = writeDropIn(t, s, "50-MemorySwapMax.conf", "[Slice]\nMemorySwapMax=8589934592\n")
	})
	requireLines(t, logs, "slice limit pending: MemoryHigh declared 46G, live 60.00GiB ("+bytes60G+" bytes); set by drop-in "+high)
	status := statusText(t, d, state)
	requireLines(t, status,
		"slice limit applied: MemoryMax declared 50G, live 50.00GiB (53687091200 bytes)",
		"slice limit pending: MemoryHigh declared 46G, live 60.00GiB ("+bytes60G+" bytes); set by drop-in "+high,
		"slice limit applied: MemorySwapMax declared 8G, live 8.00GiB (8589934592 bytes)",
		"live MemoryHigh is inert",
		"drop-in not written by aira: "+high,
		"drop-in not written by aira: "+swap,
		"memory delegation: active")
	if strings.Contains(logs+status, "SECRET-MARKER") {
		t.Error("drop-in contents were printed")
	}
	if got, err := os.ReadFile(high); err != nil || string(got) != highBody {
		t.Errorf("foreign drop-in changed: %v %q", err, got)
	}
	for _, argv := range state.commands {
		if joined := strings.Join(argv, " "); strings.Contains(joined, "revert") || strings.Contains(joined, "set-property") {
			t.Errorf("install touched the live override: %q", joined)
		}
	}
}

func TestLimitSourceIsNotGuessed(t *testing.T) {
	live60 := map[string]string{"memory.high": bytes60G}
	t.Run("drop-in unreadable", func(t *testing.T) {
		_, _, logs := installThenUpgrade(t, func(s *fakeInstallState) {
			s.liveOverride = live60
			s.dropIns = []string{filepath.Join(s.home, "gone.conf")}
		})
		requireLines(t, logs, "live 60.00GiB", "source unevaluated (cannot read drop-in ")
	})
	t.Run("drop-in list unreadable", func(t *testing.T) {
		d, state, logs := installThenUpgrade(t, func(s *fakeInstallState) {
			s.liveOverride = live60
			s.dropInsErr = errors.New("bus down")
		})
		requireLines(t, logs, "source unevaluated (")
		requireLines(t, statusText(t, d, state), "aira.slice drop-ins: unevaluated (")
	})
	t.Run("last setting drop-in wins", func(t *testing.T) {
		var last string
		_, _, logs := installThenUpgrade(t, func(s *fakeInstallState) {
			s.liveOverride = live60
			writeDropIn(t, s, "10-a.conf", "[Slice]\nMemoryHigh=30G\n")
			last = writeDropIn(t, s, "20-b.conf", "[Slice]\nMemoryHigh = 60G\n")
			writeDropIn(t, s, "30-c.conf", "[Slice]\nCPUWeight=10\n")
		})
		requireLines(t, logs, "set by drop-in "+last)
	})
	t.Run("drop-in names another value", func(t *testing.T) {
		var path string
		_, _, logs := installThenUpgrade(t, func(s *fakeInstallState) {
			s.liveOverride = live60
			path = writeDropIn(t, s, "10-a.conf", "[Slice]\nMemoryHigh=30G\n")
		})
		requireLines(t, logs, "drop-in "+path+" sets it, but not to the live value")
	})
}

func TestStatusLimitsUnevaluated(t *testing.T) {
	d, state := newFakeInstall(t)
	if err := runInstall(d, installOpts{memoryMax: "50G", memoryHigh: "46G"}); err != nil {
		t.Fatal(err)
	}
	state.liveUnreadable = map[string]bool{"memory.high": true}
	status := statusText(t, d, state)
	requireLines(t, status, "slice limit unevaluated: MemoryHigh declared 46G, live unevaluated (")
	if strings.Contains(status, "inert") {
		t.Errorf("an unread soft limit was judged:\n%s", status)
	}
	if err := os.Remove(filepath.Join(state.unitDir(), "aira.slice")); err != nil {
		t.Fatal(err)
	}
	requireLines(t, statusText(t, d, state), "slice limit unevaluated: MemoryMax declared unevaluated (", "live 50.00GiB")
}

// verifies: AIRA-412 (a flag-less reinstall keeps the declared MemoryHigh).
func TestFlaglessReinstallKeepsDeclaredMemoryHigh(t *testing.T) {
	d, state := newFakeInstall(t)
	if err := runInstall(d, installOpts{memoryMax: "50G", memoryHigh: "40G"}); err != nil {
		t.Fatal(err)
	}
	before := sliceUnitContent(t, state)
	if err := runInstall(d, installOpts{}); err != nil {
		t.Fatal(err)
	}
	if after := sliceUnitContent(t, state); after != before {
		t.Fatalf("flag-less reinstall rewrote the slice unit:\nbefore %q\nafter %q", before, after)
	}
	// A new maximum re-derives the soft limit, and says so.
	state.logs = nil
	if err := runInstall(d, installOpts{memoryMax: "60G"}); err != nil {
		t.Fatal(err)
	}
	requireLines(t, strings.Join(state.logs, "\n"), "MemoryHigh re-derived from --memory-max or --ci: was 40G, now ")

	// A hand-edited declaration with soft above hard installs, and is flagged.
	path := filepath.Join(state.unitDir(), "aira.slice")
	mustWrite(t, path, strings.Replace(before, "MemoryHigh=40G", "MemoryHigh=60G", 1))
	if err := runInstall(d, installOpts{}); err != nil {
		t.Fatalf("declared soft-above-hard blocked the install: %v", err)
	}
	requireLines(t, statusText(t, d, state), "declared MemoryHigh is inert", "live MemoryHigh is inert")
}

// Direct mode has no unit, so only the live pair can be judged.
func TestDirectStatusFlagsInertSoftLimit(t *testing.T) {
	for _, test := range []struct {
		high  string
		inert bool
	}{{bytes60G, true}, {bytes40G, false}, {"max", false}, {"garbage", false}} {
		d, state := newFakeInstall(t)
		const slice = "/sys/fs/cgroup/direct/aira.slice"
		state.cgroup[slice+"/memory.max"] = []byte("53687091200\n")
		state.cgroup[slice+"/memory.high"] = []byte(test.high + "\n")
		paths, err := d.daemonPaths()
		if err != nil {
			t.Fatal(err)
		}
		reportDirectStatus(d, paths, runner.InstallModeRecord{Capability: map[string]string{"direct_slice_path": slice}})
		if got := strings.Contains(strings.Join(state.logs, "\n"), "live MemoryHigh is inert"); got != test.inert {
			t.Errorf("memory.high=%s: inert reported=%v, want %v: %q", test.high, got, test.inert, state.logs)
		}
	}
}
