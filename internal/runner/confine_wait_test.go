package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseConfineWaitTimeout(t *testing.T) {
	if d, err := ParseConfineWaitTimeout(""); err != nil || d != 0 {
		t.Fatalf("empty timeout = (%v, %v), want (0, nil)", d, err)
	}
	if d, err := ParseConfineWaitTimeout("2m30s"); err != nil || d != 150*time.Second {
		t.Fatalf("2m30s = (%v, %v)", d, err)
	}
	for _, bad := range []string{"0s", "-5s", "notaduration"} {
		if _, err := ParseConfineWaitTimeout(bad); err == nil || !strings.Contains(err.Error(), "E_CONFINE_ARGUMENT_INVALID") {
			t.Fatalf("ParseConfineWaitTimeout(%q) err = %v, want E_CONFINE_ARGUMENT_INVALID", bad, err)
		}
	}
}

func TestBuildConfineWaitResultFromDetachAndRun(t *testing.T) {
	dir := t.TempDir()
	stdoutFile := filepath.Join(dir, "stdout")
	stderrFile := filepath.Join(dir, "stderr")
	if err := os.WriteFile(stdoutFile, []byte("out line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stderrFile, []byte("boom error\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	exitFail := 2
	peak := int64(64 << 20)
	wallUS := int64(1_250_000)
	detachStatus := ConfineDetachStatus{
		State: ConfineDetachFinished,
		Record: ConfineDetachRecord{
			Schema:     ConfineDetachSchema,
			ScopeID:    "CONFINE-gate-42-100@sess",
			Name:       "gate",
			Owner:      "sess",
			Terminal:   true,
			Exit:       &exitFail,
			StdoutPath: stdoutFile,
			StderrPath: stderrFile,
			Status: &ConfineStatus{
				TerminatedBy: ConfineTerminatedNormal,
				PeakRSS:      &peak,
				WallUS:       &wallUS,
			},
		},
	}

	got := BuildConfineWaitResultFromDetach(detachStatus)
	if got.ScopeID != "CONFINE-gate-42-100@sess" || got.Name != "gate" || got.Owner != "sess" {
		t.Fatalf("identity mismatch: %+v", got)
	}
	if got.ExitCode == nil || *got.ExitCode != 2 {
		t.Fatalf("exit_code = %v, want 2", got.ExitCode)
	}
	if got.TerminatedBy != string(ConfineTerminatedNormal) {
		t.Fatalf("terminated_by = %q", got.TerminatedBy)
	}
	if got.PeakRSSBytes == nil || *got.PeakRSSBytes != peak {
		t.Fatalf("peak_rss = %v", got.PeakRSSBytes)
	}
	if got.ElapsedMS != 1250 {
		t.Fatalf("elapsed_ms = %d, want 1250", got.ElapsedMS)
	}
	if got.LogPath != stderrFile {
		t.Fatalf("log_path on failure = %q, want stderr %q", got.LogPath, stderrFile)
	}

	formatted := FormatConfineWaitResult(got)
	for _, want := range []string{"scope=CONFINE-gate-42-100@sess", "exit=2", "terminated-by=normal", "elapsed=1250ms", "log=" + stderrFile} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("formatted wait missing %q:\n%s", want, formatted)
		}
	}

	runPeak := int64(128 << 20)
	fromRun := BuildConfineWaitResultFromRun(ConfineRunReport{
		ScopeID:         "CONFINE-build-99-200@sess",
		Owner:           "sess",
		ExitCode:        0,
		TerminatedBy:    "normal",
		WallMS:          450,
		CgroupPeakBytes: &runPeak,
	}, nil)
	if fromRun.Name != "build" || fromRun.ExitCode == nil || *fromRun.ExitCode != 0 || fromRun.ElapsedMS != 450 {
		t.Fatalf("fromRun = %+v", fromRun)
	}
	if fromRun.PeakRSSBytes == nil || *fromRun.PeakRSSBytes != runPeak {
		t.Fatalf("fromRun peak = %v", fromRun.PeakRSSBytes)
	}
}

// A run report for a job that never ran carries a launcher classification in
// exit_code, not an exit status of the job. The wait result must not present it
// as one.
//
// verifies: AIRA-416
func TestBuildConfineWaitResultFromRunNeverRanHasNoExitCode(t *testing.T) {
	got := BuildConfineWaitResultFromRun(ConfineRunReport{
		ScopeID:      "CONFINE-gate-55-100@sess-a",
		ExitCode:     2,
		TerminatedBy: "never-ran",
	}, nil)
	if got.ExitCode != nil {
		t.Fatalf("never-ran job reported exit code %d, want unevaluated", *got.ExitCode)
	}
	if line := FormatConfineWaitResult(got); !strings.Contains(line, "exit=unevaluated terminated-by=never-ran") {
		t.Fatalf("text = %q", line)
	}
}
