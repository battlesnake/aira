package runner

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// ConfineWaitResult is the structured outcome returned by
// `aira confine --wait <name|scope-id> [--timeout D] [--diagnose]`.
type ConfineWaitResult struct {
	ScopeID           string             `json:"scope_id"`
	Name              string             `json:"name,omitempty"`
	Owner             string             `json:"owner,omitempty"`
	State             ConfineDetachState `json:"state"`
	ExitCode          *int               `json:"exit_code,omitempty"`
	TerminatedBy      string             `json:"terminated_by,omitempty"`
	PeakRSSBytes      *int64             `json:"peak_rss_bytes,omitempty"`
	ElapsedMS         int64              `json:"elapsed_ms"`
	StdoutPath        string             `json:"stdout_path,omitempty"`
	StderrPath        string             `json:"stderr_path,omitempty"`
	SupervisorLogPath string             `json:"supervisor_log_path,omitempty"`
	LogPath           string             `json:"log_path,omitempty"`
	ErrorCode         string             `json:"error_code,omitempty"`
	Error             string             `json:"error,omitempty"`
	Reason            string             `json:"reason,omitempty"`
	Diagnosis         any                `json:"diagnosis,omitempty"`
}

// ParseConfineWaitTimeout parses `--timeout` for `aira confine --wait`.
// An empty string means no timeout (wait until the job exits).
func ParseConfineWaitTimeout(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		return 0, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --timeout %q: %w", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --timeout must be positive, got %q", raw)
	}
	return d, nil
}

// SelectConfineWaitLogPath chooses the most useful log path for a completed
// confine job: on non-zero exit prefer a non-empty stderr file, otherwise
// stdout, falling back to stderr or supervisor log.
func SelectConfineWaitLogPath(exitCode *int, stdoutPath, stderrPath, supervisorLogPath string) string {
	failed := exitCode != nil && *exitCode != 0
	if failed && stderrPath != "" && fileHasContent(stderrPath) {
		return stderrPath
	}
	if stdoutPath != "" && fileHasContent(stdoutPath) {
		return stdoutPath
	}
	if failed && stderrPath != "" {
		return stderrPath
	}
	if stdoutPath != "" {
		return stdoutPath
	}
	if stderrPath != "" {
		return stderrPath
	}
	return supervisorLogPath
}

func fileHasContent(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Size() > 0
}

// BuildConfineWaitResultFromDetach projects a terminal (or outcome-unknown)
// detached confine record into a structured ConfineWaitResult.
func BuildConfineWaitResultFromDetach(status ConfineDetachStatus) ConfineWaitResult {
	rec := status.Record
	res := ConfineWaitResult{
		ScopeID:           rec.ScopeID,
		Name:              rec.Name,
		Owner:             rec.Owner,
		State:             status.State,
		ErrorCode:         rec.ErrorCode,
		Error:             rec.Error,
		Reason:            status.Reason,
		StdoutPath:        rec.StdoutPath,
		StderrPath:        rec.StderrPath,
		SupervisorLogPath: rec.SupervisorLogPath,
	}
	if rec.Exit != nil {
		exitCopy := *rec.Exit
		res.ExitCode = &exitCopy
	}
	if rec.Status != nil {
		res.TerminatedBy = string(rec.Status.TerminatedBy)
		if rec.Status.PeakRSS != nil {
			peak := *rec.Status.PeakRSS
			res.PeakRSSBytes = &peak
		}
		if rec.Status.WallUS != nil && *rec.Status.WallUS >= 0 {
			res.ElapsedMS = *rec.Status.WallUS / 1000
		}
	}
	if res.ElapsedMS == 0 && rec.StartedAt != "" && rec.EndedAt != "" {
		if start, err1 := time.Parse(time.RFC3339Nano, rec.StartedAt); err1 == nil {
			if end, err2 := time.Parse(time.RFC3339Nano, rec.EndedAt); err2 == nil && !end.Before(start) {
				res.ElapsedMS = end.Sub(start).Milliseconds()
			}
		}
	}
	res.LogPath = SelectConfineWaitLogPath(res.ExitCode, res.StdoutPath, res.StderrPath, res.SupervisorLogPath)
	return res
}

// BuildConfineWaitResultFromRun projects a daemon-recorded ConfineRunReport
// (optionally enriched with a matching detached record's log paths) into a
// structured ConfineWaitResult.
func BuildConfineWaitResultFromRun(report ConfineRunReport, detach *ConfineDetachRecord) ConfineWaitResult {
	name := report.Label
	owner := report.Owner
	if parsedName, _, _, parsedOwner, ok := ParseConfineScopeID(report.ScopeID); ok {
		if name == "" {
			name = parsedName
		}
		if owner == "" {
			owner = parsedOwner
		}
	}
	exitCopy := report.ExitCode
	res := ConfineWaitResult{
		ScopeID:      report.ScopeID,
		Name:         name,
		Owner:        owner,
		State:        ConfineDetachFinished,
		ExitCode:     &exitCopy,
		TerminatedBy: report.TerminatedBy,
		ElapsedMS:    report.WallMS,
	}
	if report.CgroupPeakBytes != nil {
		peak := *report.CgroupPeakBytes
		res.PeakRSSBytes = &peak
	} else if report.RusageMaxRSSBytes != nil {
		peak := *report.RusageMaxRSSBytes
		res.PeakRSSBytes = &peak
	}
	if res.ElapsedMS == 0 && report.StartedAtMS > 0 && report.EndedAtMS >= report.StartedAtMS {
		res.ElapsedMS = report.EndedAtMS - report.StartedAtMS
	} else if res.ElapsedMS == 0 && report.EnqueuedAtMS > 0 && report.EndedAtMS >= report.EnqueuedAtMS {
		res.ElapsedMS = report.EndedAtMS - report.EnqueuedAtMS
	}
	if detach != nil {
		if res.Name == "" {
			res.Name = detach.Name
		}
		if res.Owner == "" {
			res.Owner = detach.Owner
		}
		res.StdoutPath = detach.StdoutPath
		res.StderrPath = detach.StderrPath
		res.SupervisorLogPath = detach.SupervisorLogPath
		if detach.ErrorCode != "" {
			res.ErrorCode = detach.ErrorCode
		}
		if detach.Error != "" {
			res.Error = detach.Error
		}
		if detach.Exit != nil {
			dExit := *detach.Exit
			res.ExitCode = &dExit
		}
		if res.TerminatedBy == "" && detach.Status != nil {
			res.TerminatedBy = string(detach.Status.TerminatedBy)
		}
		if res.PeakRSSBytes == nil && detach.Status != nil && detach.Status.PeakRSS != nil {
			peak := *detach.Status.PeakRSS
			res.PeakRSSBytes = &peak
		}
	}
	res.LogPath = SelectConfineWaitLogPath(res.ExitCode, res.StdoutPath, res.StderrPath, res.SupervisorLogPath)
	// Dropped after the log selection: a refused launch still explains itself on
	// stderr, but it has no exit code of its own to report.
	if report.TerminatedBy == confineTerminatedNeverRan {
		res.ExitCode = nil
	}
	return res
}

// FormatConfineWaitResult renders a human-readable summary of a completed wait.
func FormatConfineWaitResult(result ConfineWaitResult) string {
	var head strings.Builder
	head.WriteString("confine: wait")
	if result.ScopeID != "" {
		head.WriteString(" scope=" + result.ScopeID)
	}
	if result.Name != "" {
		head.WriteString(" name=" + result.Name)
	}
	if result.Owner != "" {
		head.WriteString(" owner=" + result.Owner)
	}
	if result.State != "" {
		head.WriteString(" state=" + string(result.State))
	}
	if result.ExitCode != nil {
		head.WriteString(" exit=" + strconv.Itoa(*result.ExitCode))
	} else {
		head.WriteString(" exit=unevaluated")
	}
	if result.TerminatedBy != "" {
		head.WriteString(" terminated-by=" + result.TerminatedBy)
	} else {
		head.WriteString(" terminated-by=unevaluated")
	}
	if result.PeakRSSBytes != nil {
		head.WriteString(" peak-rss=" + FormatConfineBytes(*result.PeakRSSBytes))
	} else {
		head.WriteString(" peak-rss=unevaluated")
	}
	head.WriteString(fmt.Sprintf(" elapsed=%dms", result.ElapsedMS))

	lines := []string{head.String()}
	if result.Reason != "" {
		lines = append(lines, "confine: "+result.Reason)
	}
	if result.Error != "" {
		lines = append(lines, "confine: error: "+result.Error)
	}
	if result.LogPath != "" {
		lines = append(lines, "confine:   log="+result.LogPath)
	}
	if result.StdoutPath != "" && result.StdoutPath != result.LogPath {
		lines = append(lines, "confine:   stdout="+result.StdoutPath)
	}
	if result.StderrPath != "" && result.StderrPath != result.LogPath {
		lines = append(lines, "confine:   stderr="+result.StderrPath)
	}
	return strings.Join(lines, "\n")
}
