package runner

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// confineTerminatedNeverRan is the terminated_by of a run report for a job whose
// command never started. Such a report's exit_code is the launcher's own
// classification of the refusal, not an exit status of the job.
const confineTerminatedNeverRan = "never-ran"

// ConfineRunReport is one write-behind telemetry row sent via the project-less
// "confine-run" daemon verb to the machine-wide confine_runs ledger (AIRA-383).
type ConfineRunReport struct {
	ScopeID           string `json:"scope_id"`
	ParentScopeID     string `json:"parent_scope_id,omitempty"`
	Owner             string `json:"owner,omitempty"`
	Repo              string `json:"repo,omitempty"`
	RepoName          string `json:"repo_name,omitempty"`
	SessionName       string `json:"session_name,omitempty"`
	WorktreeID        string `json:"worktree_id,omitempty"`
	TicketID          string `json:"ticket_id,omitempty"`
	Phase             string `json:"phase,omitempty"`
	Label             string `json:"label,omitempty"`
	CommandKey        string `json:"command_key,omitempty"`
	ArgvPreview       string `json:"argv_preview,omitempty"`
	EnqueuedAtMS      int64  `json:"enqueued_at_ms"`
	StartedAtMS       int64  `json:"started_at_ms"`
	EndedAtMS         int64  `json:"ended_at_ms"`
	WaitMS            int64  `json:"wait_ms"`
	WallMS            int64  `json:"wall_ms"`
	AdmitOutcome      string `json:"admit_outcome"`
	WaitReason        string `json:"wait_reason,omitempty"`
	Containment       string `json:"containment"`
	ScopeIntegrity    string `json:"scope_integrity,omitempty"`
	ExitCode          int    `json:"exit_code"`
	OOMKilled         bool   `json:"oom_killed,omitempty"`
	TimedOut          bool   `json:"timed_out,omitempty"`
	TerminatedBy      string `json:"terminated_by,omitempty"`
	BookedBytes       int64  `json:"booked_bytes,omitempty"`
	CapBytes          int64  `json:"cap_bytes,omitempty"`
	CPUReserved       int64  `json:"cpu_reserved,omitempty"`
	ReserveBasis      string `json:"reserve_basis,omitempty"`
	AnonPeakBytes     *int64 `json:"anon_peak_bytes,omitempty"`
	CgroupPeakBytes   *int64 `json:"cgroup_peak_bytes,omitempty"`
	CPUUserUS         *int64 `json:"cpu_user_us,omitempty"`
	CPUSysUS          *int64 `json:"cpu_sys_us,omitempty"`
	RusageMaxRSSBytes *int64 `json:"rusage_maxrss_bytes,omitempty"`
}

const maxArgvPreviewRunes = 240

// FormatArgvPreview builds a compact, single-line, redacted preview of argv for
// confine_runs.
func FormatArgvPreview(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	joined := strings.Join(RedactArgv(argv), " ")
	var clean strings.Builder
	clean.Grow(min(len(joined), maxArgvPreviewRunes+8))
	count := 0
	for _, r := range joined {
		if count >= maxArgvPreviewRunes {
			clean.WriteString("...")
			break
		}
		if r == '\n' || r == '\r' || r == '\t' {
			r = ' '
		} else if unicode.IsControl(r) {
			continue
		}
		clean.WriteRune(r)
		count++
	}
	return strings.TrimSpace(clean.String())
}

// ConfineDeadlineDidFire reports whether a configured job deadline fired.
func ConfineDeadlineDidFire(state ConfineDeadlineState) bool {
	switch state {
	case "", ConfineDeadlineNotReached, ConfineDeadlineUnenforced, ConfineDeadlineFiredNotExecuted:
		return false
	default:
		return true
	}
}

// ConfineQuietSuppressesTrailer reports whether --quiet suppresses post-run
// stderr status and over-reservation hints. Any non-zero exit, OOM, deadline
// event, non-normal termination, or scope escape/kill keeps full diagnostics.
func ConfineQuietSuppressesTrailer(status ConfineStatus, exitCode int, oom bool) bool {
	if exitCode != 0 || oom || status.OOMKilled {
		return false
	}
	if status.TerminatedBy != "" && status.TerminatedBy != ConfineTerminatedNormal {
		return false
	}
	if status.Timeout != "" && status.Timeout != ConfineDeadlineNotReached {
		return false
	}
	if status.CPUTimeout != "" && status.CPUTimeout != ConfineDeadlineNotReached {
		return false
	}
	switch status.ScopeIntegrity {
	case "", ScopeContained, ScopeUnverified:
		return true
	default:
		return false
	}
}

// ValidateConfineAttributionValue checks --label, --ticket, and --phase values.
func ValidateConfineAttributionValue(flag, value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return &LaunchError{Code: "E_CONFINE_ARGUMENT_INVALID", Err: stringError("option --" + flag + " requires a non-empty value")}
	}
	if len(trimmed) > 128 {
		return &LaunchError{Code: "E_CONFINE_ARGUMENT_INVALID", Err: stringError("option --" + flag + " exceeds 128 bytes")}
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return &LaunchError{Code: "E_CONFINE_ARGUMENT_INVALID", Err: stringError("option --" + flag + " cannot contain control characters")}
		}
	}
	return nil
}

// ConfineStatsByModes lists the valid --by dimensions for `aira confine --stats`.
var ConfineStatsByModes = []string{
	"command",
	"session",
	"outcome",
	"slowest",
	"wasted",
	"oom",
	"failed",
}

// ValidConfineStatsBy reports whether by is a known --by dimension.
func ValidConfineStatsBy(by string) bool {
	for _, candidate := range ConfineStatsByModes {
		if by == candidate {
			return true
		}
	}
	return false
}

// ConfineStatsFilter describes a query over confine_runs (`aira confine --stats`).
type ConfineStatsFilter struct {
	Repo    string
	All     bool
	Session string
	Command string
	Ticket  string
	SinceMS *int64
	By      string
	Limit   int
}

// ConfineStatsTotals summarises all matching confine_runs rows before --limit.
type ConfineStatsTotals struct {
	TotalRuns    int   `json:"total_runs"`
	LaunchedRuns int   `json:"launched_runs"`
	NeverRanRuns int   `json:"never_ran_runs"`
	CleanRuns    int   `json:"clean_runs"`
	FailedRuns   int   `json:"failed_runs"`
	OOMRuns      int   `json:"oom_runs"`
	TimedOutRuns int   `json:"timed_out_runs"`
	EscapedRuns  int   `json:"escaped_runs"`
	TotalWallMS  int64 `json:"total_wall_ms"`
	TotalWaitMS  int64 `json:"total_wait_ms"`
	// AIRA-449. CPU time (user + system) of the launched runs that recorded it; nil when
	// none did. CPUUnevaluatedRuns counts the launched runs that did not.
	TotalCPUMS         *int64 `json:"total_cpu_ms,omitempty"`
	CPUUnevaluatedRuns int    `json:"cpu_unevaluated_runs"`
}

// ConfineStatsGroupRow is one aggregated row for --by command|session|outcome.
type ConfineStatsGroupRow struct {
	Key                string `json:"key"`
	Runs               int    `json:"runs"`
	Launched           int    `json:"launched"`
	NeverRan           int    `json:"never_ran"`
	Failed             int    `json:"failed"`
	OOM                int    `json:"oom"`
	TimedOut           int    `json:"timed_out"`
	Escaped            int    `json:"escaped"`
	TotalWallMS        int64  `json:"total_wall_ms"`
	P50WallMS          *int64 `json:"p50_wall_ms,omitempty"`
	P95WallMS          *int64 `json:"p95_wall_ms,omitempty"`
	MaxWallMS          *int64 `json:"max_wall_ms,omitempty"`
	MeanWaitMS         *int64 `json:"mean_wait_ms,omitempty"`
	MaxAnonPeakBytes   *int64 `json:"max_anon_peak_bytes,omitempty"`
	MaxCgroupPeakBytes *int64 `json:"max_cgroup_peak_bytes,omitempty"`
	MaxBookedBytes     *int64 `json:"max_booked_bytes,omitempty"`
	// AIRA-449. TotalCPUMS and CPUUnevaluatedRuns as in ConfineStatsTotals, for the
	// group's own runs. Workers is the suite-worker leases recorded for the group's runs,
	// WorkerCPUMS their CPU time (nil when none was read), WorkerCPUUnevaluated those
	// whose CPU was not.
	TotalCPUMS           *int64 `json:"total_cpu_ms,omitempty"`
	CPUUnevaluatedRuns   int    `json:"cpu_unevaluated_runs,omitempty"`
	Workers              int    `json:"workers,omitempty"`
	WorkerCPUMS          *int64 `json:"worker_cpu_ms,omitempty"`
	WorkerCPUUnevaluated int    `json:"worker_cpu_unevaluated,omitempty"`
}

// ConfineStatsWorkers is suite-worker admission over the query's window (AIRA-449).
// Admissions and their waits are the daemon's admission records; Recorded, CPUMS and
// WallMS are the ended worker leases. Verdict is "unevaluated", with Reason, when the
// query narrows by repo, session, ticket or command: those records name no such thing.
type ConfineStatsWorkers struct {
	Verdict         string `json:"verdict"`
	Reason          string `json:"reason,omitempty"`
	Admissions      int    `json:"admissions"`
	TotalWaitMS     int64  `json:"total_wait_ms"`
	P50WaitMS       *int64 `json:"p50_wait_ms,omitempty"`
	P95WaitMS       *int64 `json:"p95_wait_ms,omitempty"`
	Recorded        int    `json:"recorded"`
	CPUMS           *int64 `json:"cpu_ms,omitempty"`
	CPUUnevaluated  int    `json:"cpu_unevaluated"`
	WallMS          *int64 `json:"wall_ms,omitempty"`
	WallUnevaluated int    `json:"wall_unevaluated"`
}

// ConfineStatsRunRow is one individual run row for --by slowest|wasted|oom|failed.
type ConfineStatsRunRow struct {
	ScopeID         string `json:"scope_id"`
	Owner           string `json:"owner,omitempty"`
	Repo            string `json:"repo"`
	TicketID        string `json:"ticket_id,omitempty"`
	Phase           string `json:"phase,omitempty"`
	Label           string `json:"label,omitempty"`
	CommandKey      string `json:"command_key,omitempty"`
	ArgvPreview     string `json:"argv_preview,omitempty"`
	StartedAtMS     int64  `json:"started_at_ms"`
	EndedAtMS       int64  `json:"ended_at_ms"`
	WaitMS          int64  `json:"wait_ms"`
	WallMS          int64  `json:"wall_ms"`
	AdmitOutcome    string `json:"admit_outcome"`
	Containment     string `json:"containment"`
	ScopeIntegrity  string `json:"scope_integrity,omitempty"`
	ExitCode        int    `json:"exit_code"`
	OOMKilled       bool   `json:"oom_killed,omitempty"`
	TimedOut        bool   `json:"timed_out,omitempty"`
	TerminatedBy    string `json:"terminated_by,omitempty"`
	BookedBytes     int64  `json:"booked_bytes,omitempty"`
	CapBytes        int64  `json:"cap_bytes,omitempty"`
	CPUReserved     int64  `json:"cpu_reserved,omitempty"`
	ReserveBasis    string `json:"reserve_basis,omitempty"`
	AnonPeakBytes   *int64 `json:"anon_peak_bytes,omitempty"`
	CgroupPeakBytes *int64 `json:"cgroup_peak_bytes,omitempty"`
	WastedByteMS    *int64 `json:"wasted_byte_ms,omitempty"`
}

// ConfineStatsResult is the wire reply of `confine-stats`.
type ConfineStatsResult struct {
	Verdict   string                 `json:"verdict"`
	Reason    string                 `json:"reason,omitempty"`
	Scope     string                 `json:"scope"`
	By        string                 `json:"by"`
	Totals    ConfineStatsTotals     `json:"totals"`
	Workers   *ConfineStatsWorkers   `json:"workers,omitempty"`
	Groups    []ConfineStatsGroupRow `json:"groups,omitempty"`
	Runs      []ConfineStatsRunRow   `json:"runs,omitempty"`
	TotalRows int                    `json:"total_rows"`
	Returned  int                    `json:"returned"`
	Truncated bool                   `json:"truncated"`
}

// ValidConfineRepoID reports whether repo is "none" or 16 lowercase hex chars.
func ValidConfineRepoID(repo string) bool {
	if repo == RepoIdentityNone {
		return true
	}
	if len(repo) != 16 {
		return false
	}
	for _, r := range repo {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// ParseConfineStatsSince parses --since as a duration relative to now (supporting
// Go units plus 'd' days and 'w' weeks, e.g. "24h", "7d", "2w") or an RFC3339
// timestamp, returning the inclusive Unix-millisecond cutoff.
func ParseConfineStatsSince(raw string, now time.Time) (*int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if ts, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		ms := ts.UTC().UnixMilli()
		return &ms, nil
	}
	if ts, err := time.Parse(time.RFC3339, trimmed); err == nil {
		ms := ts.UTC().UnixMilli()
		return &ms, nil
	}
	if strings.HasSuffix(trimmed, "d") || strings.HasSuffix(trimmed, "w") {
		unit := trimmed[len(trimmed)-1]
		numStr := trimmed[:len(trimmed)-1]
		n, err := strconv.ParseFloat(numStr, 64)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --since %q is not a positive duration or RFC3339 timestamp", raw)
		}
		mult := 24 * time.Hour
		if unit == 'w' {
			mult = 7 * 24 * time.Hour
		}
		dur := time.Duration(n * float64(mult))
		if dur <= 0 {
			return nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --since %q must be positive", raw)
		}
		ms := now.UTC().Add(-dur).UnixMilli()
		return &ms, nil
	}
	if dur, err := time.ParseDuration(trimmed); err == nil {
		if dur <= 0 {
			return nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --since %q must be positive", raw)
		}
		ms := now.UTC().Add(-dur).UnixMilli()
		return &ms, nil
	}
	if unixMS, err := strconv.ParseInt(trimmed, 10, 64); err == nil && unixMS >= 0 {
		return &unixMS, nil
	}
	return nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --since %q must be a positive duration (e.g. 24h, 7d) or RFC3339 timestamp", raw)
}

// ParseConfineStatsFilter build-validates the shared confine-stats filter fields.
func ParseConfineStatsFilter(repo string, all bool, session, command, ticket, since, by, limitRaw, callerOwner string, now time.Time) (ConfineStatsFilter, error) {
	repo = strings.TrimSpace(repo)
	if all && repo != "" {
		return ConfineStatsFilter{}, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --repo and --all cannot be combined")
	}
	if repo != "" && !ValidConfineRepoID(repo) {
		return ConfineStatsFilter{}, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --repo must be %q or 16 lowercase hex digits, got %q", RepoIdentityNone, repo)
	}
	by = strings.TrimSpace(by)
	if by == "" {
		by = "command"
	} else if !ValidConfineStatsBy(by) {
		return ConfineStatsFilter{}, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --by must be one of %s, not %q", strings.Join(ConfineStatsByModes, "|"), by)
	}
	limit := 20
	if trimmed := strings.TrimSpace(limitRaw); trimmed != "" {
		parsed, err := strconv.Atoi(trimmed)
		if err != nil || parsed <= 0 || parsed > 1000 {
			return ConfineStatsFilter{}, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --limit must be an integer in [1, 1000], got %q", limitRaw)
		}
		limit = parsed
	}
	sinceMS, err := ParseConfineStatsSince(since, now)
	if err != nil {
		return ConfineStatsFilter{}, err
	}
	session = strings.TrimSpace(session)
	if session == "self" && callerOwner != "" {
		session = callerOwner
	}
	return ConfineStatsFilter{
		Repo:    repo,
		All:     all,
		Session: session,
		Command: strings.TrimSpace(command),
		Ticket:  strings.TrimSpace(ticket),
		SinceMS: sinceMS,
		By:      by,
		Limit:   limit,
	}, nil
}

type stringError string

func (e stringError) Error() string { return string(e) }
