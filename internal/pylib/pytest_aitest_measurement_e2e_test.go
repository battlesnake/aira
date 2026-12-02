// AIRA-230 v0.7 S1 slice v7-4: the measurement harness's real-cgroup leg.
//
// This is a BRANCH-EXIT GATE test (it cannot run in ci-shim CI, exactly like the
// v7-1 outer-cap guard e2e): it stands up a real private protocol-11 daemon and a
// real delegated outer cgroup via newRealDaemonAndCgroupTestHarness, runs a real
// confined aitest pool with the measurement report ENABLED
// (AIRA_AITEST_MEASURE_DIR), and verifies the report channel surfaces real,
// HONEST numbers end to end -- a real value where the kernel exposes one, and
// "unevaluated" (never a fabricated 0) where it does not.
//
// It is the executable reproduction the operator harness
// (docs/dev/aira-230-v74-measurement-repro.sh) drives; the numbers it logs are
// what set v0.7's tunables (the 256 MiB default, the per-worker headroom, the
// outer-cap allowance base/per_relay + margin, the watermark fraction, the
// MAX_TESTS fork). It reuses the reads the pool already makes (no new sampler).
package pylib_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"aira/internal/testdeadline"
)

// measureWorkers is the --aitest-workers value, from AIRA_AITEST_MEASURE_WORKERS
// (default "1"), so the operator harness can run a FULL-POOL sub-run: the
// supervisor_peak_rss read is specified "at full pool" for the allowance
// base + per_relay terms (v7-1/§8), and the relays (plain Popen children that
// never leave the parent confine scope) are charged there too -- so peak@N-workers
// minus peak@1-worker isolates the per-relay term. The window knobs
// (AIRA_AITEST_WORKER_MAX_SECONDS etc.) need no forwarding: they ride through on
// os.Environ() below, and exec dedups to the last value for a key, so the
// harness-set value wins with nothing special here.
func measureWorkers() string {
	if value := strings.TrimSpace(os.Getenv("AIRA_AITEST_MEASURE_WORKERS")); value != "" {
		return value
	}
	return "1"
}

// assertHonestByteValue fails only if a report field is present as a fabricated
// non-positive number: it must be either a positive byte count (a real reading)
// or the string "unevaluated" (the kernel exposed nothing). This is the AIRA
// honesty rule, checked on the real run rather than only on the unit doubles.
func assertHonestByteValue(t *testing.T, name string, value interface{}) {
	t.Helper()
	switch v := value.(type) {
	case string:
		if v != "unevaluated" {
			t.Fatalf("%s: a string value must be exactly \"unevaluated\", got %q", name, v)
		}
	case float64:
		if v <= 0 {
			t.Fatalf("%s: a numeric value must be a positive byte count, got %v (a fabricated 0 is forbidden)", name, v)
		}
	default:
		t.Fatalf("%s: unexpected JSON type %T (%v)", name, value, value)
	}
}

func TestRealPytestAitestMeasurementReport(t *testing.T) {
	harness := newRealDaemonAndCgroupTestHarness(t)

	measureDir := filepath.Join(t.TempDir(), "measure")
	if err := os.MkdirAll(measureDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// test_slow_passing.py: 8 tests that each sleep ~1.5 s. With --aitest-workers=1
	// one worker runs them in sequence, so its per-test memory.current sidecar is a
	// multi-sample RESIDUE curve and its retirement peak is a real per-worker datapoint.
	// Under the short-window sub-run (AIRA_AITEST_WORKER_MAX_SECONDS=10 from the
	// operator harness) the worker recycles mid-suite, exercising turnover too.
	//
	// Only the operator harness needs that curve (it sets AIRA_AITEST_MEASURE_FULL=1).
	// Every assertion below needs one worker sample, one sidecar row and one trace
	// span, which one fixture test gives, so the suite runs test_s0 alone.
	runCtx, cancelRun := context.WithTimeout(context.Background(), testdeadline.Wait(90*time.Second))
	defer cancelRun()
	workers := measureWorkers()
	t.Logf("measurement run: --aitest-workers=%s (AIRA_AITEST_MEASURE_WORKERS)", workers)
	selection := "test_slow_passing.py::test_s0"
	if os.Getenv("AIRA_AITEST_MEASURE_FULL") == "1" {
		selection = "test_slow_passing.py"
	}
	t.Logf("measurement run: pytest selection %s (AIRA_AITEST_MEASURE_FULL=1 runs the whole fixture)", selection)
	command := exec.CommandContext(runCtx, harness.pytest, "-q", "--aitest-workers="+workers, selection)
	command.Dir = filepath.Join(harness.aitestDir, "testdata")
	command.WaitDelay = 15 * time.Second // load-bearing on a real-cgroup run (see the pass/fail e2e).
	command.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(harness.outerFile.Fd())}
	command.Env = append(environForRealDaemonAitest(),
		"PYTHONPATH="+filepath.Dir(harness.aitestDir),
		"PYTHONDONTWRITEBYTECODE=1",
		"AIRA_AITEST_LIB="+harness.pythonDir,
		// S2a: outer scope + admission grade published in the environment.
		"AIRA_AITEST_OUTER_SCOPE="+harness.outerFile.Name(),
		"AIRA_AITEST_ADMISSION=cgroup-sub-scope",
		"AIRA_AITEST_WORKER_ADMIT_CMD="+harness.binary,
		"AIRA_AITEST_ESTIMATED_BYTES="+strconv.Itoa(32<<20),
		"AIRA_AITEST_MEASURE_DIR="+measureDir,
		"AIRA_REAL_CGROUP=1",
	)

	output, runErr := command.CombinedOutput()
	text := string(output)
	// A non-zero exit is not itself a measurement failure (the report-written
	// assertions below are the real check), but it is logged so a flake is
	// attributable.
	t.Logf("pytest measurement run (exit err=%v) output:\n%s", runErr, text)

	// Positive proof the run was CONFINED, not a silent fallback (a fallback pool
	// has no cgroup scopes, so every value would be unevaluated and the run would
	// measure nothing). Same disposition as the pass/fail e2e.
	if strings.Contains(text, "falling back to") || strings.Contains(text, "UNCONFINED") {
		t.Fatalf("measurement run unexpectedly fell back to unconfined execution (nothing to measure):\n%s", text)
	}

	// AIRA-259: the report is namespaced by supervisor pid so concurrent legs do
	// not clobber; this single-pool run writes exactly one.
	reportMatches, _ := filepath.Glob(filepath.Join(measureDir, "pool-report-*.json"))
	if len(reportMatches) != 1 {
		t.Fatalf("expected exactly one pool-report-<pid>.json under %s, got %v\nrun output:\n%s", measureDir, reportMatches, text)
	}
	reportPath := reportMatches[0]
	raw, readErr := os.ReadFile(reportPath)
	if readErr != nil {
		t.Fatalf("measurement report was not written to %s: %v\nrun output:\n%s", reportPath, readErr, text)
	}
	var report map[string]interface{}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("measurement report is not valid JSON: %v\n%s", err, raw)
	}
	t.Logf("pool-report.json:\n%s", raw)

	// The ONE new read, and the per-worker peak the pool already made: both must be
	// HONEST (a positive byte count, or "unevaluated" -- never a fabricated 0).
	for _, field := range []string{"supervisor_peak_rss", "worker_peak_rss_max", "worker_budget"} {
		value, ok := report[field]
		if !ok {
			t.Fatalf("measurement report is missing %q: %s", field, raw)
		}
		assertHonestByteValue(t, field, value)
	}

	// P1 regression gate (S2a/T4). The honest-value check above ACCEPTS
	// worker_peak_rss_max == "unevaluated", so it cannot see a silently-zeroed
	// pool-peak channel. Post-T4 the daemon kill+rmdirs the worker scope on the
	// relay-EOF that _retire_worker's stdin.close() triggers; if the supervisor's
	// memory.peak read is placed after that close it races the sub-ms rmdir and
	// loses (measured: sample_count 1 -> 0). A confined run MUST fold at least one
	// real per-worker retirement peak, so require it -- this reds against that
	// read-ordering regression and greens with the fixed ordering.
	sampleCount, ok := report["worker_peak_rss_sample_count"]
	if !ok {
		t.Fatalf("measurement report is missing %q: %s", "worker_peak_rss_sample_count", raw)
	}
	if n, isNum := sampleCount.(float64); !isNum || n < 1 {
		t.Fatalf("worker_peak_rss_sample_count = %v on a confined run; want >= 1 "+
			"(the pool-peak channel was silently zeroed -- see _retire_worker's peak-read ordering vs the relay close):\n%s",
			sampleCount, raw)
	}

	// S2a/T8 (P2-5). The supervisor now runs DIRECTLY in the parent confine scope
	// (post-T7 there is no .aira-supervisor sub-scope), so its peak read is the
	// parent scope's memory.peak -- a REAL positive value on a confined run. The
	// honest-value loop above ACCEPTS "unevaluated" (the shim/no-cgroup contract),
	// so it cannot see a supervisor-peak channel left dead by the removed sub-scope.
	// This reds against that dead read (which reports "unevaluated" on a confined
	// run) and greens once the read is redirected at the parent leaf.
	supPeak, ok := report["supervisor_peak_rss"]
	if !ok {
		t.Fatalf("measurement report is missing %q: %s", "supervisor_peak_rss", raw)
	}
	if n, isNum := supPeak.(float64); !isNum || n <= 0 {
		t.Fatalf("supervisor_peak_rss = %v on a confined run; want a positive byte count "+
			"(the supervisor runs in the parent confine scope -- its memory.peak must be read there, "+
			"not from the removed .aira-supervisor sub-scope):\n%s", supPeak, raw)
	}

	// S2a/T8 (P2-A). Each per-worker sample carries its granted scope_path -- the
	// DETERMINISTIC anchor Task 9's Gate A asserts sibling placement against (no
	// "walk the tree while a worker is live" race). Assert it is a direct child of
	// the harness SLICE (filepath.Dir == the outer scope's own parent), which reds
	// if nesting returns: a nested worker at <outer>/.aira-worker-* has the slice
	// as a grandparent, not a parent, so this catches the exact regression.
	sliceDir := filepath.Dir(harness.outerFile.Name())
	samples, ok := report["worker_peak_rss_samples"].([]interface{})
	if !ok || len(samples) == 0 {
		t.Fatalf("worker_peak_rss_samples is missing/empty on a confined run: %s", raw)
	}
	for i, entry := range samples {
		sample, ok := entry.(map[string]interface{})
		if !ok {
			t.Fatalf("worker_peak_rss_samples[%d] is not an object: %v", i, entry)
		}
		scopePath, ok := sample["scope_path"].(string)
		if !ok || scopePath == "" {
			t.Fatalf("worker_peak_rss_samples[%d] has no non-empty scope_path (Gate A's anchor): %v\n%s", i, sample, raw)
		}
		if got := filepath.Dir(scopePath); got != sliceDir {
			t.Fatalf("worker_peak_rss_samples[%d].scope_path %q is not a direct child of the slice %q "+
				"(parent dir %q) -- worker scopes must be siblings under the slice, not nested:\n%s",
				i, scopePath, sliceDir, got, raw)
		}
	}

	// The per-test memory.current sidecar(s): log every line so the residue curve
	// is visible in the run output, and confirm a confined run produced at least
	// one real (non-"unevaluated") reading somewhere (else the report is vacuous).
	tsvs, _ := filepath.Glob(filepath.Join(measureDir, "worker-*.tsv"))
	if len(tsvs) == 0 {
		t.Fatalf("no per-worker memory.current sidecar was written under %s", measureDir)
	}
	// AIRA-372: four columns, nodeid / memory.current / completed count / private
	// memory (smaps_rollup Private_Clean+Private_Dirty bytes).
	sawRealCurrent := false
	sawRealPrivate := false
	for _, tsv := range tsvs {
		body, _ := os.ReadFile(tsv)
		t.Logf("%s:\n%s", filepath.Base(tsv), body)
		for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
			fields := strings.Split(line, "\t")
			if len(fields) != 4 {
				t.Fatalf("worker TSV row has %d fields, want 4: %q", len(fields), line)
			}
			if fields[1] != "unevaluated" {
				sawRealCurrent = true
			}
			if fields[3] != "unevaluated" {
				sawRealPrivate = true
			}
		}
	}
	if !sawRealCurrent {
		t.Fatalf("every per-test memory.current was 'unevaluated' on a confined run -- "+
			"the read or the scope path is wrong (sidecars: %v)", tsvs)
	}
	if !sawRealPrivate {
		t.Fatalf("every per-test private-memory reading was 'unevaluated' -- "+
			"the /proc/self/smaps_rollup read is wrong (sidecars: %v)", tsvs)
	}

	// AIRA-259: the per-worker Gantt trace must be written (pid-namespaced), and on
	// a CONFINED run at least one worker span must carry a REAL peak_rss_bytes (from
	// os.wait4's rusage) AND a real cgroup_peak_bytes (the scope's memory.peak) --
	// this pins the whole retire→wait4→record→emit path with real forks, the thing
	// the isolated Python unit tests alone leave porous.
	traceMatches, _ := filepath.Glob(filepath.Join(measureDir, "aitest-trace-*.json"))
	if len(traceMatches) != 1 {
		t.Fatalf("expected exactly one aitest-trace-<pid>.json under %s, got %v", measureDir, traceMatches)
	}
	traceRaw, err := os.ReadFile(traceMatches[0])
	if err != nil {
		t.Fatalf("worker trace was not readable: %v", err)
	}
	var trace struct {
		TraceEvents []struct {
			Name string                 `json:"name"`
			Args map[string]interface{} `json:"args"`
		} `json:"traceEvents"`
	}
	if err := json.Unmarshal(traceRaw, &trace); err != nil {
		t.Fatalf("worker trace is not valid JSON: %v\n%s", err, traceRaw)
	}
	sawRealPeak, sawRealCgroup := false, false
	for _, ev := range trace.TraceEvents {
		if ev.Name != "worker" {
			continue
		}
		if v, isNum := ev.Args["peak_rss_bytes"].(float64); isNum && v > 0 {
			sawRealPeak = true
		}
		if v, isNum := ev.Args["cgroup_peak_bytes"].(float64); isNum && v > 0 {
			sawRealCgroup = true
		}
	}
	if !sawRealPeak {
		t.Fatalf("no worker span carried a real peak_rss_bytes on a confined run "+
			"(the rusage from os.wait4 was not folded into the trace):\n%s", traceRaw)
	}
	if !sawRealCgroup {
		t.Fatalf("no worker span carried a real cgroup_peak_bytes on a confined run "+
			"(the scope memory.peak read is wrong):\n%s", traceRaw)
	}
}
