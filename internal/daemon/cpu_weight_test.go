package daemon

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"aira/internal/runner"
	"aira/internal/testdeadline"
)

const cpuWeightTestInterval = 30 * time.Second

// cpuWeightRig drives the shared pass over a tree of real files with the real
// readers, so a case exercises the path the daemon runs. Auto-resize is off
// unless a test sets mode.
type cpuWeightRig struct {
	t          *testing.T
	slice      string
	now        time.Time
	mode       autoResizeMode
	candidates []autoResizeCandidate
	counters   map[string]*[2]int64 // scope id -> usage_usec, some total
	logs       []string
	state      autoResizeState
	deps       autoResizeDeps
}

func newCPUWeightRig(t *testing.T) *cpuWeightRig {
	t.Helper()
	r := &cpuWeightRig{t: t, slice: t.TempDir(), now: time.Unix(400000, 0), mode: autoResizeOff, counters: map[string]*[2]int64{}, state: newAutoResizeState()}
	r.state.cpuWeight = &cpuWeightObserver{}
	r.deps = autoResizeDeps{
		resolveSlice:         func() (string, bool, string) { return r.slice, true, "" },
		snapshotCandidates:   func(string) []autoResizeCandidate { return r.candidates },
		readScopeAnon:        readScopeMemoryAnon,
		readScopeCPUUsec:     readScopeCPUUsageUsec,
		readScopeCPUWaitUsec: readScopeCPUWaitUsec,
		readScopeCPUWeight:   readScopeCPUWeight,
		applyUpdates: func(string, autoResizeMode, []autoResizeSample, *autoResizeState, time.Time) {
			t.Error("applyUpdates called with auto-resize off")
		},
		now:   func() time.Time { return r.now },
		logf:  func(f string, args ...any) { r.logs = append(r.logs, fmt.Sprintf(f, args...)) },
		sleep: watchdogSleep,
	}
	return r
}

// add creates a scope with a long CPU history behind it, granted one minute ago.
func (r *cpuWeightRig) add(id string, edit func(*autoResizeCandidate)) {
	r.t.Helper()
	c := autoResizeCandidate{scopeID: id, dir: filepath.Join(r.slice, confineScopeDirName(id)), grantedAt: r.now.Add(-time.Minute)}
	if edit != nil {
		edit(&c)
	}
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		r.t.Fatal(err)
	}
	r.candidates = append(r.candidates, c)
	r.counters[id] = &[2]int64{5_000_000_000, 9_000_000_000}
	r.write(id, "cpu.weight", "100\n")
	r.load(id, 0, 0)
}

func (r *cpuWeightRig) path(id, name string) string {
	return filepath.Join(r.slice, confineScopeDirName(id), name)
}

func (r *cpuWeightRig) write(id, name, text string) {
	r.t.Helper()
	if err := os.WriteFile(r.path(id, name), []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *cpuWeightRig) remove(id, name string) {
	r.t.Helper()
	if err := os.Remove(r.path(id, name)); err != nil {
		r.t.Fatal(err)
	}
}

// load moves a scope's counters on by one interval at the given rates.
func (r *cpuWeightRig) load(id string, use, wait float64) {
	r.t.Helper()
	c := r.counters[id]
	usec := float64(cpuWeightTestInterval / time.Microsecond)
	c[0] += int64(use*usec + 0.5)
	c[1] += int64(wait*usec + 0.5)
	r.write(id, "cpu.stat", fmt.Sprintf("usage_usec %d\nuser_usec 1\nsystem_usec 2\n", c[0]))
	r.write(id, "cpu.pressure", fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=7\n", c[1]))
}

// pass runs one pass an interval after the last and returns the lines it logged.
func (r *cpuWeightRig) pass() []string {
	r.t.Helper()
	r.now = r.now.Add(cpuWeightTestInterval)
	from := len(r.logs)
	evaluateAutoResize(r.mode, &r.state, r.deps)
	return r.logs[from:]
}

// step loads one scope, runs a pass and returns that pass's lines.
func (r *cpuWeightRig) step(id string, use, wait float64) []string {
	r.t.Helper()
	r.load(id, use, wait)
	return r.pass()
}

var cpuWeightFieldRE = regexp.MustCompile(`(\w+)=(\S+)`)

func cpuWeightFields(line string) map[string]string {
	fields := map[string]string{}
	for _, m := range cpuWeightFieldRE.FindAllStringSubmatch(line, -1) {
		fields[m[1]] = m[2]
	}
	return fields
}

func cpuWeightLines(lines []string, kind string) []string {
	var out []string
	for _, line := range lines {
		if strings.HasPrefix(line, "aira daemon: cpu-weight (observe): "+kind+" ") {
			out = append(out, line)
		}
	}
	return out
}

// wantClasses checks the one sample line of the pass for the scope.
func wantClasses(t *testing.T, lines []string, id, byUse, byDemand string) {
	t.Helper()
	var found []map[string]string
	for _, line := range cpuWeightLines(lines, "sample") {
		if f := cpuWeightFields(line); f["scope"] == id {
			found = append(found, f)
		}
	}
	if len(found) != 1 {
		t.Fatalf("sample lines for %s = %d, want 1; pass logged %q", id, len(found), lines)
	}
	if found[0]["by_use"] != byUse || found[0]["by_demand"] != byDemand {
		t.Fatalf("%s by_use=%s by_demand=%s, want %s, %s", id, found[0]["by_use"], found[0]["by_demand"], byUse, byDemand)
	}
}

func wantNoChange(t *testing.T, lines []string) {
	t.Helper()
	if changes := cpuWeightLines(lines, "would set"); len(changes) != 0 {
		t.Fatalf("change lines = %q, want none", changes)
	}
}

// verifies: AIRA-421 test 1 — the two signals are judged separately. Fails one
// class printed twice.
func TestCPUWeightSignalsDiffer(t *testing.T) {
	r := newCPUWeightRig(t)
	r.add("demand", nil)
	r.add("use", nil)
	r.pass()
	r.load("demand", 0.16, 0.30)
	r.load("use", 0.21, 0.05)
	lines := r.pass()
	wantClasses(t, lines, "demand", "light", "heavy")
	wantClasses(t, lines, "use", "heavy", "light")
	if n := len(cpuWeightLines(lines, "would set")); n != 2 {
		t.Fatalf("change lines = %d, want one per scope: %q", n, lines)
	}
}

// verifies: AIRA-421 test 2 — recovery is judged on CPU used, after 4 judged
// passes. Fails promotion on demand, promotion without a hold, and an
// elapsed-time window that needs 5.
func TestCPUWeightPromotesOnFourthQuietPassWhileStillWaiting(t *testing.T) {
	r := newCPUWeightRig(t)
	r.add("job", nil)
	r.pass()
	wantClasses(t, r.step("job", 0.7, 0), "job", "heavy", "heavy")
	for pass := 1; pass <= 3; pass++ {
		wantClasses(t, r.step("job", 0.10, 0.40), "job", "heavy", "heavy")
	}
	wantClasses(t, r.step("job", 0.10, 0.40), "job", "light", "light")
}

// verifies: AIRA-421 test 3 — the quiet count restarts on a busy pass and does
// not run while light. Fails a count that does not restart, and a count kept
// while light.
func TestCPUWeightQuietCountRestarts(t *testing.T) {
	r := newCPUWeightRig(t)
	r.add("job", nil)
	r.pass()
	for range 3 { // quiet while light
		wantClasses(t, r.step("job", 0.01, 0), "job", "light", "light")
	}
	wantClasses(t, r.step("job", 0.7, 0), "job", "heavy", "heavy")
	for range 3 {
		wantClasses(t, r.step("job", 0.01, 0), "job", "heavy", "heavy")
	}
	wantClasses(t, r.step("job", 0.20, 0), "job", "heavy", "heavy")
	for range 3 {
		wantClasses(t, r.step("job", 0.01, 0), "job", "heavy", "heavy")
	}
	wantClasses(t, r.step("job", 0.01, 0), "job", "light", "light")
}

// verifies: AIRA-421 test 4 — age is not an input. Fails any age input.
func TestCPUWeightIgnoresAge(t *testing.T) {
	for _, ages := range [][2]time.Duration{{240 * time.Hour, 40 * time.Second}, {40 * time.Second, 240 * time.Hour}} {
		r := newCPUWeightRig(t)
		r.add("idle", func(c *autoResizeCandidate) { c.grantedAt = r.now.Add(-ages[0]) })
		r.add("busy", func(c *autoResizeCandidate) { c.grantedAt = r.now.Add(-ages[1]) })
		r.pass()
		for range 6 {
			r.load("idle", 0.01, 0)
			r.load("busy", 0.7, 0)
			lines := r.pass()
			wantClasses(t, lines, "idle", "light", "light")
			wantClasses(t, lines, "busy", "heavy", "heavy")
		}
		if changes := cpuWeightLines(r.logs, "would set scope=idle"); len(changes) != 0 {
			t.Fatalf("idle change lines = %q, want none", changes)
		}
	}
	// The youngest a scope can be when first judged: granted just before its first
	// sight. Fails a grace that delays a new job's first judgement.
	r := newCPUWeightRig(t)
	r.add("new", func(c *autoResizeCandidate) { c.grantedAt = r.now.Add(29 * time.Second) })
	r.pass()
	lines := r.step("new", 0.7, 0)
	if f := cpuWeightFields(lines[0]); f["age"] != "31s" {
		t.Fatalf("age=%s at the first judged pass, want 31s", f["age"])
	}
	wantClasses(t, lines, "new", "heavy", "heavy")
}

// verifies: AIRA-421 test 17 — a rate divides by the time that passed, not by the
// interval. Fails a fixed 30 s divisor, which doubles every rate of a late pass.
func TestCPUWeightLatePassDividesByElapsedTime(t *testing.T) {
	r := newCPUWeightRig(t)
	r.add("job", nil)
	r.pass()
	r.load("job", 0.30, 0.20)
	r.now = r.now.Add(cpuWeightTestInterval) // a pass was missed
	lines := r.pass()
	if f := cpuWeightFields(lines[0]); f["use"] != "0.15" || f["wait"] != "0.10" {
		t.Fatalf("use=%s wait=%s 60 s after the last pass, want 0.15, 0.10", f["use"], f["wait"])
	}
	wantClasses(t, lines, "job", "light", "light")
	wantNoChange(t, lines)
}

// verifies: AIRA-421 test 5 — the bars are inclusive and the quiet line is not;
// --service doubles both bars exactly.
func TestCPUWeightBoundaries(t *testing.T) {
	for _, tc := range []struct {
		service         bool
		use, wait       float64
		byUse, byDemand string
	}{
		{false, 0.100, 0.299, "light", "light"},
		{false, 0.100, 0.300, "light", "heavy"},
		{false, 0.160, 0.240, "light", "heavy"},
		{false, 0.199, 0, "light", "light"},
		{false, 0.200, 0, "heavy", "light"},
		{true, 0.399, 0, "light", "light"},
		{true, 0.400, 0, "heavy", "light"},
		{true, 0.300, 0.499, "light", "light"},
		{true, 0.300, 0.500, "light", "heavy"},
	} {
		r := newCPUWeightRig(t)
		r.add("job", func(c *autoResizeCandidate) { c.service = tc.service })
		r.pass()
		wantClasses(t, r.step("job", tc.use, tc.wait), "job", tc.byUse, tc.byDemand)
	}
	for use, want := range map[float64]string{0.150: "heavy", 0.149: "light"} {
		r := newCPUWeightRig(t)
		r.add("job", nil)
		r.pass()
		r.step("job", 0.7, 0)
		var lines []string
		for range 4 {
			lines = r.step("job", use, 0)
		}
		wantClasses(t, lines, "job", want, want)
	}
}

// verifies: AIRA-421 test 6 — first sight is light and unjudged whatever weight
// the age timer set. Fails charging lifetime CPU as one interval, reading a
// missing rate as zero, and taking the class from the weight file.
func TestCPUWeightFirstSight(t *testing.T) {
	for _, weight := range []string{"10", "70", "100"} {
		r := newCPUWeightRig(t)
		r.add("job", nil)
		r.write("job", "cpu.weight", weight+"\n")
		lines := r.pass()
		wantClasses(t, lines, "job", "light", "light")
		wantNoChange(t, lines)
		f := cpuWeightFields(cpuWeightLines(lines, "sample")[0])
		if f["use"] != "unevaluated" || f["wait"] != "unevaluated" || f["actual"] != weight {
			t.Fatalf("first sight use=%s wait=%s actual=%s, want unevaluated, unevaluated, %s", f["use"], f["wait"], f["actual"], weight)
		}
		wantClasses(t, r.step("job", 0.7, 0), "job", "heavy", "heavy")
	}
}

// verifies: AIRA-421 test 7 — a rate that is not established is unevaluated, per
// signal. Fails a missing counter read as zero, and a dropped class.
func TestCPUWeightUnevaluated(t *testing.T) {
	heavy := func(t *testing.T) *cpuWeightRig {
		r := newCPUWeightRig(t)
		r.add("job", nil)
		r.pass()
		wantClasses(t, r.step("job", 0.7, 0), "job", "heavy", "heavy")
		return r
	}
	wantUnevaluated := func(t *testing.T, r *cpuWeightRig, want int) {
		t.Helper()
		if got := r.state.cpuWeight.unevaluated; got != want {
			t.Fatalf("unevaluated = %d, want %d", got, want)
		}
	}
	for name, breakPressure := range map[string]func(*cpuWeightRig){
		"pressure missing":    func(r *cpuWeightRig) { r.remove("job", "cpu.pressure") },
		"pressure unparsable": func(r *cpuWeightRig) { r.write("job", "cpu.pressure", "some avg10=0.00 total=x\n") },
	} {
		t.Run(name, func(t *testing.T) {
			r := heavy(t)
			for range 3 {
				r.step("job", 0.01, 0)
			}
			// The 4th quiet pass has no wait: only the use signal recovers.
			r.load("job", 0.01, 0)
			breakPressure(r)
			lines := r.pass()
			wantClasses(t, lines, "job", "light", "heavy")
			if f := cpuWeightFields(lines[0]); f["use"] != "0.01" || f["wait"] != "unevaluated" {
				t.Fatalf("use=%s wait=%s, want 0.01, unevaluated", f["use"], f["wait"])
			}
			wantUnevaluated(t, r, 1)
			// The next pass has no earlier wait to subtract; then the zeroed
			// count needs 4 judged passes again.
			for range 4 {
				wantClasses(t, r.step("job", 0.01, 0), "job", "light", "heavy")
			}
			wantUnevaluated(t, r, 2)
			wantClasses(t, r.step("job", 0.01, 0), "job", "light", "light")
		})
	}
	t.Run("usage went backwards", func(t *testing.T) {
		r := heavy(t)
		for range 3 {
			r.step("job", 0.01, 0)
		}
		r.counters["job"][0] = 0
		lines := r.step("job", 0.01, 0.1)
		wantClasses(t, lines, "job", "heavy", "heavy")
		if f := cpuWeightFields(lines[0]); f["use"] != "unevaluated" {
			t.Fatalf("use=%s, want unevaluated", f["use"])
		}
		wantUnevaluated(t, r, 1)
		for range 3 {
			wantClasses(t, r.step("job", 0.01, 0), "job", "heavy", "heavy")
		}
		wantClasses(t, r.step("job", 0.01, 0), "job", "light", "light")
	})
	t.Run("cpu.stat good, unreadable, good, good", func(t *testing.T) {
		r := newCPUWeightRig(t)
		r.add("job", nil)
		r.pass()
		r.load("job", 0.7, 0)
		r.remove("job", "cpu.stat")
		wantClasses(t, r.pass(), "job", "light", "light")
		wantClasses(t, r.step("job", 0.7, 0), "job", "light", "light")
		wantUnevaluated(t, r, 2)
		wantClasses(t, r.step("job", 0.7, 0), "job", "heavy", "heavy")
		wantUnevaluated(t, r, 2)
	})
	t.Run("no time passed", func(t *testing.T) {
		r := newCPUWeightRig(t)
		r.add("job", nil)
		r.pass()
		r.load("job", 0.7, 0)
		r.now = r.now.Add(-cpuWeightTestInterval)
		lines := r.pass()
		wantClasses(t, lines, "job", "light", "light")
		if f := cpuWeightFields(lines[0]); f["use"] != "unevaluated" || f["wait"] != "unevaluated" {
			t.Fatalf("use=%s wait=%s, want unevaluated", f["use"], f["wait"])
		}
		wantUnevaluated(t, r, 1)
	})
	t.Run("weight unreadable", func(t *testing.T) {
		r := newCPUWeightRig(t)
		r.add("job", nil)
		r.remove("job", "cpu.weight")
		if f := cpuWeightFields(r.pass()[0]); f["actual"] != "unevaluated" {
			t.Fatalf("actual=%s, want unevaluated", f["actual"])
		}
	})
	t.Run("directory gone", func(t *testing.T) {
		r := heavy(t)
		if err := os.RemoveAll(filepath.Join(r.slice, confineScopeDirName("job"))); err != nil {
			t.Fatal(err)
		}
		before := r.state.cpuWeight.scopePasses
		if lines := r.pass(); len(lines) != 0 {
			t.Fatalf("lines = %q, want none", lines)
		}
		wantUnevaluated(t, r, 0)
		if got := r.state.cpuWeight.scopePasses; got != before {
			t.Fatalf("scope_passes moved from %d to %d on a gone scope", before, got)
		}
	})
}

// verifies: AIRA-421 test 8 — an aitest worker is sampled, never judged, and in
// no scope counter of the summary.
func TestCPUWeightWorkerIsSampledOnly(t *testing.T) {
	r := newCPUWeightRig(t)
	r.add("worker", func(c *autoResizeCandidate) { c.isWorker = true })
	r.pass()
	for range 9 {
		lines := r.step("worker", 0.9, 0.1)
		wantClasses(t, lines, "worker", "-", "-")
		wantNoChange(t, lines)
		if f := cpuWeightFields(lines[0]); f["worker"] != "1" || f["use"] != "0.90" || f["wait"] != "0.10" {
			t.Fatalf("worker sample = %q", lines[0])
		}
	}
	r.remove("worker", "cpu.pressure")
	r.pass()
	if o := r.state.cpuWeight; o.scopePasses != 0 || o.firstSight != 0 || o.unevaluated != 0 {
		t.Fatalf("worker counted: scope_passes=%d first_sight=%d unevaluated=%d", o.scopePasses, o.firstSight, o.unevaluated)
	}
}

// verifies: AIRA-421 test 9 — --service doubles the bar, and both doubled bars
// stay within one thread's reach.
func TestCPUWeightServiceBar(t *testing.T) {
	for _, tc := range []struct {
		service   bool
		use, wait float64
		want      string
	}{
		{true, 0.30, 0.40, "light"},
		{false, 0.30, 0.40, "heavy"},
		{true, 0.55, 0.45, "heavy"},
	} {
		r := newCPUWeightRig(t)
		r.add("job", func(c *autoResizeCandidate) { c.service = tc.service })
		r.pass()
		lines := r.step("job", tc.use, tc.wait)
		wantClasses(t, lines, "job", tc.want, tc.want)
		if f := cpuWeightFields(lines[0]); (f["service"] == "1") != tc.service {
			t.Fatalf("service=%s, want mark %v", f["service"], tc.service)
		}
	}
}

// verifies: AIRA-421 test 9 — the mark comes from the ledger entry.
func TestCPUWeightCandidateCarriesServiceMark(t *testing.T) {
	server := admitTestServer(nil)
	marked, plain := heldLease(1, 1<<30), heldLease(2, 1<<30)
	marked.scopeID, marked.service = "CONFINE-svc-1-a", true
	plain.scopeID = "CONFINE-job-2-a"
	registerAdmitQueue(server, queueOf(server, marked, plain))
	got := map[string]bool{}
	for _, c := range server.snapshotAutoResizeCandidates("/slice") {
		got[c.scopeID] = c.service
	}
	if want := map[string]bool{marked.scopeID: true, plain.scopeID: false}; !maps.Equal(got, want) {
		t.Fatalf("service marks = %v, want %v", got, want)
	}
}

// verifies: AIRA-421 test 10 — the observer writes no file, whatever it would
// have changed.
func TestCPUWeightWritesNothing(t *testing.T) {
	r := newCPUWeightRig(t)
	r.add("flips", nil)
	r.add("svc", func(c *autoResizeCandidate) { c.service = true })
	r.add("worker", func(c *autoResizeCandidate) { c.isWorker = true })
	tree := func() map[string]string {
		files := map[string]string{}
		if err := filepath.WalkDir(r.slice, func(path string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := os.Stat(path)
			if err != nil {
				return err
			}
			text := ""
			if !info.IsDir() {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				text = string(data)
			}
			files[path] = info.ModTime().String() + "\n" + text
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return files
	}
	for pass := range 10 {
		use := 0.01
		if pass%5 == 1 {
			use = 0.9
		}
		for _, id := range []string{"flips", "svc", "worker"} {
			r.load(id, use, 0)
		}
		before := tree()
		r.pass()
		if after := tree(); !maps.Equal(before, after) {
			t.Fatalf("pass %d changed the scope tree:\nbefore %q\nafter  %q", pass, before, after)
		}
	}
	// Demoted at pass 1, promoted at 5, demoted at 6, for two scopes, two signals.
	if n := len(cpuWeightLines(r.logs, "would set")); n != 12 {
		t.Fatalf("would-be changes = %d, want 12: %q", n, r.logs)
	}
}

// verifies: AIRA-421 test 10 — observe is the default and enforce does not exist.
func TestCPUWeightModeFromEnv(t *testing.T) {
	for value, want := range map[string]cpuWeightMode{"": cpuWeightObserve, " observe ": cpuWeightObserve, "off": cpuWeightOff} {
		t.Setenv("AIRA_DAEMON_CPU_WEIGHT", value)
		if mode, err := cpuWeightModeFromEnv(); err != nil || mode != want {
			t.Fatalf("mode(%q) = %q, %v; want %q, nil", value, mode, err, want)
		}
	}
	for _, value := range []string{"enforce", "bogus"} {
		t.Setenv("AIRA_DAEMON_CPU_WEIGHT", value)
		if _, err := cpuWeightModeFromEnv(); err == nil || !strings.Contains(err.Error(), "E_CONFIG_INVALID") {
			t.Fatalf("mode(%q) err = %v, want E_CONFIG_INVALID", value, err)
		}
	}
}

// verifies: AIRA-421 test 11 — the modes are independent. Fails a pass tied to
// the auto-resize mode, and an observer that switches on auto-resize's own
// observe logging (the rig fails on any applyUpdates call).
func TestCPUWeightRunsWithAutoResizeOff(t *testing.T) {
	r := newCPUWeightRig(t)
	r.add("job", nil)
	passes := 0
	r.deps.sleep = func(context.Context, time.Duration) bool {
		passes++
		r.now = r.now.Add(cpuWeightTestInterval)
		r.load("job", 0.7, 0)
		return passes < 3
	}
	// The wrong implementation parks until ctx ends; the timeout turns that into a
	// failure below. sleep, not the timeout, ends the right one.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runAutoResize(ctx, autoResizeOff, cpuWeightObserve, time.Second, r.deps)
	if samples, changes := len(cpuWeightLines(r.logs, "sample")), len(cpuWeightLines(r.logs, "would set")); samples != 3 || changes != 2 || len(r.logs) != 5 {
		t.Fatalf("samples=%d changes=%d lines=%d, want 3, 2, 5: %q", samples, changes, len(r.logs), r.logs)
	}
}

// verifies: AIRA-421 test 11 — with the observer off its readers are never called
// and nothing is logged, while auto-resize runs.
func TestCPUWeightOffReadsNothing(t *testing.T) {
	r := newCPUWeightRig(t)
	r.add("job", nil)
	applied := 0
	r.deps.applyUpdates = func(string, autoResizeMode, []autoResizeSample, *autoResizeState, time.Time) { applied++ }
	forbidden := func(string) (int64, bool) { t.Error("observer reader called with the observer off"); return 0, false }
	r.deps.readScopeCPUWaitUsec, r.deps.readScopeCPUWeight = forbidden, forbidden
	passes := 0
	r.deps.sleep = func(context.Context, time.Duration) bool { passes++; return passes < 3 }
	runAutoResize(context.Background(), autoResizeEnforce, cpuWeightOff, time.Second, r.deps)
	if applied != 3 || len(r.logs) != 0 {
		t.Fatalf("applied=%d logs=%q, want 3 and none", applied, r.logs)
	}
}

// cpuWeightServer is a server with one granted job whose scope directory exists,
// and the log it writes to.
func cpuWeightServer(t *testing.T, id string) (*Server, *lockedBuffer) {
	t.Helper()
	logs := captureLog(t)
	r := newCPUWeightRig(t)
	r.add(id, nil)
	server := NewServer(testPaths(t))
	server.admitManualEvaluation = true
	server.admitResolveSlice = func(string) (string, bool, string) { return r.slice, true, "" }
	server.admitRegistryMu.Lock()
	queue, err := server.admitQueueLocked(r.slice)
	server.admitRegistryMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	job := heldLease(1, 1<<30)
	job.scopeID, job.grantedAt = id, time.Now()
	queue.waiters = append(queue.waiters, job)
	return server, logs
}

// verifies: AIRA-421 test 11 — Serve wires the observer up when auto-resize is
// off, and refuses a mode it does not know. Fails dependencies built only for
// auto-resize.
func TestCPUWeightServeRunsObserverWithAutoResizeOff(t *testing.T) {
	t.Setenv("AIRA_DAEMON_AUTO_RESIZE", "off")
	t.Setenv("AIRA_DAEMON_CPU_WEIGHT", "enforce")
	if err := NewServer(testPaths(t)).Serve(context.Background()); err == nil || !strings.Contains(err.Error(), "E_CONFIG_INVALID: AIRA_DAEMON_CPU_WEIGHT") {
		t.Fatalf("Serve with enforce = %v, want E_CONFIG_INVALID", err)
	}

	t.Setenv("AIRA_DAEMON_CPU_WEIGHT", "observe")
	const id = "CONFINE-job-1-a"
	server, logs := cpuWeightServer(t, id)
	cancel, done, _ := serveForDiscoveryTest(t, server)
	want := "cpu-weight (observe): sample scope=" + id + " worker=0 "
	deadline := testdeadline.After(10 * time.Second)
	for !strings.Contains(logs.String(), want) {
		select {
		case <-deadline:
			cancel()
			t.Fatalf("no sample line; log:\n%s", logs.String())
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve = %v", err)
	}
	if strings.Contains(logs.String(), "auto-resize") {
		t.Fatalf("auto-resize logged while off:\n%s", logs.String())
	}
}

// verifies: AIRA-421 test 11 — a ci-shim daemon does not observe, even a job whose
// scope directory exists. The test above shows the line this one must not see.
func TestCPUWeightShimModeIsNotObserved(t *testing.T) {
	t.Setenv("AIRA_DAEMON_CPU_WEIGHT", "observe")
	t.Setenv("AIRA_DAEMON_CONFINE_MODE", runner.ConfineModeShim)
	t.Setenv("AIRA_DAEMON_SHIM_BUDGET_BYTES", "8589934592")
	t.Setenv("AIRA_DAEMON_SHIM_BUDGET_SOURCE", runner.ShimBudgetSourceDeclared)
	server, logs := cpuWeightServer(t, "CONFINE-job-1-a")
	startServer(t, server)
	if !server.shimMode() {
		t.Fatal("daemon is not in ci-shim mode; this test would prove nothing")
	}
	// The first pass runs at start-up, so an observer left on logs within moments.
	for range 50 {
		if text := logs.String(); strings.Contains(text, "cpu-weight") {
			t.Fatalf("observer ran in ci-shim mode:\n%s", text)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// verifies: AIRA-421 test 12 — auto-resize behaves the same with the observer on
// and no cpu.pressure file. Fails rule state kept in autoResizeCPUSample, and a
// pressure failure that drops the shared sample.
func TestCPUWeightLeavesAutoResizeUndisturbed(t *testing.T) {
	type passState struct {
		samples map[string]autoResizeCPUSample
		cpu     int64
		charge  int64
	}
	run := func(observe bool) (states []passState, logs []string) {
		const id = "CONFINE-idle-1-a"
		r := newCPUWeightRig(t)
		r.mode = autoResizeEnforce
		if !observe {
			r.state.cpuWeight = nil
		}
		r.add(id, nil)
		r.write(id, "memory.stat", "anon 209715200\n")
		server := admitTestServer(nil)
		job := heldLease(1, 4<<30)
		job.scopeID, job.cpu, job.grantedAt = id, 4, r.now
		queue := queueOf(server, job)
		queue.path = r.slice
		registerAdmitQueue(server, queue)
		r.deps.snapshotCandidates = server.snapshotAutoResizeCandidates
		r.deps.applyUpdates = func(path string, mode autoResizeMode, samples []autoResizeSample, state *autoResizeState, now time.Time) {
			server.applyAutoResizeUpdates(path, mode, samples, state, now, r.deps.logf)
		}
		for range 10 {
			r.load(id, 0.01, 0)
			r.remove(id, "cpu.pressure")
			for _, line := range r.pass() {
				if !strings.Contains(line, "cpu-weight") {
					logs = append(logs, line)
				}
			}
			states = append(states, passState{maps.Clone(r.state.cpuSamples), job.cpu, job.ledgerCharge()})
		}
		if observe && len(cpuWeightLines(r.logs, "sample")) != 10 {
			t.Fatalf("observer logged %q, want 10 samples", r.logs)
		}
		return states, logs
	}
	off, offLogs := run(false)
	on, onLogs := run(true)
	for i := range off {
		if off[i].cpu != on[i].cpu || off[i].charge != on[i].charge || !maps.Equal(off[i].samples, on[i].samples) {
			t.Fatalf("pass %d: observer off %+v, on %+v", i+1, off[i], on[i])
		}
	}
	if off[4].cpu != 4 || off[5].cpu != 0 {
		t.Fatalf("idle release at pass 6 expected, cpu by pass: %+v", off)
	}
	if strings.Join(offLogs, "\n") != strings.Join(onLogs, "\n") {
		t.Fatalf("auto-resize logs differ:\noff %q\non  %q", offLogs, onLogs)
	}
}

// verifies: AIRA-421 test 14 — the exact lines of a scripted sequence. Fails a
// change line that disagrees with the sample lines, and a window that does not
// start from zero.
func TestCPUWeightScriptedWindow(t *testing.T) {
	r := newCPUWeightRig(t)
	readTime := 5 * time.Millisecond
	r.deps.readScopeAnon = func(dir string) (int64, bool) {
		if strings.HasSuffix(dir, "job") {
			r.now = r.now.Add(readTime)
		}
		return 0, false
	}
	start := r.now
	r.add("job", func(c *autoResizeCandidate) { c.grantedAt = start.Add(-15 * time.Second) })
	r.write("job", "cpu.weight", "70\n")
	r.add("worker", func(c *autoResizeCandidate) { c.isWorker = true; c.grantedAt = start })

	type row struct {
		use, wait               float64
		useText, waitText       string
		byUse, byDemand         string
		useChange, demandChange string // the class changed to on this pass
	}
	quiet := row{0.01, 0, "0.01", "0.00", "light", "light", "", ""}
	job := []row{
		{0, 0, "unevaluated", "unevaluated", "light", "light", "", ""},
		{0.52, 0.31, "0.52", "0.31", "heavy", "heavy", "heavy", "heavy"},
		{0.10, 0.40, "0.10", "0.40", "heavy", "heavy", "", ""},
		{0.10, 0.40, "0.10", "0.40", "heavy", "heavy", "", ""},
		{0.10, 0.40, "0.10", "0.40", "heavy", "heavy", "", ""},
		{0.10, 0.40, "0.10", "0.40", "light", "light", "light", "light"},
		{0.16, 0.30, "0.16", "0.30", "light", "heavy", "", "heavy"},
		{0.21, 0.05, "0.21", "0.05", "heavy", "heavy", "heavy", ""},
		{0.01, 0, "0.01", "0.00", "heavy", "heavy", "", ""},
		{0.01, 0, "0.01", "0.00", "heavy", "heavy", "", ""},
		{0.01, 0, "0.01", "0.00", "heavy", "heavy", "", ""},
		{0.01, 0, "0.01", "0.00", "light", "light", "light", "light"},
	}
	const prefix = "aira daemon: cpu-weight (observe): "
	for pass := 1; pass <= 40; pass++ {
		r.now = start.Add(time.Duration(pass-1) * cpuWeightTestInterval) // drop the read time
		readTime = 5 * time.Millisecond
		if pass == 11 {
			readTime = 37 * time.Millisecond
		}
		want := quiet
		if pass <= len(job) {
			want = job[pass-1]
		}
		if pass > 1 {
			r.load("job", want.use, want.wait)
			r.load("worker", 0.9, 0.1)
		}
		if pass == 5 {
			// Arrives with 0.05 core from then on; its pressure file is missing
			// at pass 8, so passes 8 and 9 are unevaluated.
			r.add("late", func(c *autoResizeCandidate) { c.grantedAt = r.now.Add(cpuWeightTestInterval) })
		} else if pass > 5 {
			r.load("late", 0.05, 0)
			if pass == 8 {
				r.remove("late", "cpu.pressure")
			}
		}

		age := 15 + 30*pass
		expect := []string{fmt.Sprintf(prefix+"sample scope=job worker=0 service=0 age=%ds actual=70 use=%s wait=%s by_use=%s by_demand=%s", age, want.useText, want.waitText, want.byUse, want.byDemand)}
		weight := map[string]int{"light": 100, "heavy": 10}
		if to := want.useChange; to != "" {
			expect = append(expect, fmt.Sprintf(prefix+"would set scope=job signal=use to=%s weight=%d actual=70 use=%s wait=%s age=%ds service=0", to, weight[to], want.useText, want.waitText, age))
		}
		if to := want.demandChange; to != "" {
			expect = append(expect, fmt.Sprintf(prefix+"would set scope=job signal=demand to=%s weight=%d actual=70 use=%s wait=%s age=%ds service=0", to, weight[to], want.useText, want.waitText, age))
		}
		workerRates := "use=0.90 wait=0.10"
		if pass == 1 {
			workerRates = "use=unevaluated wait=unevaluated"
		}
		expect = append(expect, fmt.Sprintf(prefix+"sample scope=worker worker=1 service=0 age=%ds actual=100 %s by_use=- by_demand=-", 30*pass, workerRates))
		if pass >= 5 {
			lateRates := "use=0.05 wait=0.00"
			switch pass {
			case 5:
				lateRates = "use=unevaluated wait=unevaluated"
			case 8, 9:
				lateRates = "use=0.05 wait=unevaluated"
			}
			expect = append(expect, fmt.Sprintf(prefix+"sample scope=late worker=0 service=0 age=%ds actual=100 %s by_use=light by_demand=light", 30*(pass-5), lateRates))
		}
		switch pass {
		case 20: // job 20 passes, late 16
			expect = append(expect, prefix+"summary passes=20 scope_passes=36 first_sight=2 unevaluated=2 max_pass_ms=37")
		case 40:
			expect = append(expect, prefix+"summary passes=20 scope_passes=40 first_sight=0 unevaluated=0 max_pass_ms=5")
		}
		if got := r.pass(); strings.Join(got, "\n") != strings.Join(expect, "\n") {
			t.Fatalf("pass %d logged\n%s\nwant\n%s", pass, strings.Join(got, "\n"), strings.Join(expect, "\n"))
		}
	}
}

// verifies: AIRA-421 test 15 — state goes with the ledger entry.
func TestCPUWeightStateIsPruned(t *testing.T) {
	r := newCPUWeightRig(t)
	r.add("stays", nil)
	r.add("leaves", nil)
	r.pass()
	wantClasses(t, r.step("leaves", 0.7, 0), "leaves", "heavy", "heavy")
	both := r.candidates
	r.candidates = both[:1]
	r.pass()
	if _, kept := r.state.cpuWeight.scopes["leaves"]; kept || len(r.state.cpuWeight.scopes) != 1 {
		t.Fatalf("state = %v, want only the live scope", r.state.cpuWeight.scopes)
	}
	r.candidates = both
	lines := r.step("leaves", 0.7, 0)
	wantClasses(t, lines, "leaves", "light", "light")
	wantNoChange(t, lines)
	r.candidates = nil
	r.pass()
	if n := len(r.state.cpuWeight.scopes); n != 0 {
		t.Fatalf("state entries with no candidate = %d, want 0", n)
	}
}

// verifies: AIRA-421 test 16 — testdata/cpu.pressure was captured from
// aira.slice on kernel 6.18 (WSL2).
func TestReadScopeCPUWaitUsecAndWeight(t *testing.T) {
	if got, ok := readScopeCPUWaitUsec("testdata"); !ok || got != 682481553797 {
		t.Fatalf("captured sample = %d, %v; want 682481553797, true", got, ok)
	}
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := readScopeCPUWaitUsec(dir); ok {
		t.Fatal("missing cpu.pressure read as ok")
	}
	for _, text := range []string{"", "full avg10=0.00 avg60=0.00 avg300=0.00 total=5\n", "some avg10=0.00\n", "some total=-1\n", "some total=\n"} {
		write("cpu.pressure", text)
		if got, ok := readScopeCPUWaitUsec(dir); ok {
			t.Fatalf("cpu.pressure %q read as %d", text, got)
		}
	}
	if _, ok := readScopeCPUWeight(dir); ok {
		t.Fatal("missing cpu.weight read as ok")
	}
	for text, want := range map[string]int64{"70\n": 70, "0\n": 0, "": -1, "x\n": -1, "-3\n": -1} {
		write("cpu.weight", text)
		if got, ok := readScopeCPUWeight(dir); ok != (want >= 0) || ok && got != want {
			t.Fatalf("cpu.weight %s = %d, %v; want %d", strconv.Quote(text), got, ok, want)
		}
	}
}
