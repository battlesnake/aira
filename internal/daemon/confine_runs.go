package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"aira/internal/core"
	"aira/internal/runner"
	"aira/internal/store"
)

var confineRunFields = map[string]bool{
	"scope_id": true, "parent_scope_id": true, "owner": true,
	"repo": true, "worktree_id": true, "ticket_id": true, "phase": true, "label": true,
	"command_key": true, "argv_preview": true,
	"enqueued_at_ms": true, "started_at_ms": true, "ended_at_ms": true,
	"wait_ms": true, "wall_ms": true,
	"admit_outcome": true, "wait_reason": true, "containment": true, "scope_integrity": true,
	"exit_code": true, "oom_killed": true, "timed_out": true, "terminated_by": true,
	"booked_bytes": true, "cap_bytes": true, "cpu_reserved": true, "reserve_basis": true,
	"anon_peak_bytes": true, "cgroup_peak_bytes": true,
	"cpu_user_us": true, "cpu_sys_us": true, "rusage_maxrss_bytes": true,
	"repo_name": true, "session_name": true,
}

func (s *Server) pruneConfineTables(ctx context.Context) {
	if s == nil || s.db == nil || ctx.Err() != nil {
		return
	}
	pruneCtx, cancel := context.WithTimeout(ctx, dumpHistoryTimeout)
	defer cancel()
	if err := s.db.PruneConfineTables(pruneCtx, time.Now().UTC()); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("aira daemon: prune confine tables: %v", err)
	}
}

// confineRun handles the dedicated project-less "confine-run" write-behind RPC
// (AIRA-383 §2.2).
func (s *Server) confineRun(args map[string]any) core.Response {
	if len(args) == 0 || len(args) > len(confineRunFields) {
		return core.Response{Code: CodeProtocol, Error: CodeProtocol + ": confine-run requires scope_id, enqueued_at_ms, ended_at_ms, admit_outcome and containment"}
	}
	for name := range args {
		if !confineRunFields[name] {
			return core.Response{Code: CodeProtocol, Error: fmt.Sprintf("%s: unexpected confine-run field %q", CodeProtocol, name)}
		}
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return core.Response{Code: CodeProtocol, Error: CodeProtocol + ": marshal confine-run payload: " + err.Error()}
	}
	var report runner.ConfineRunReport
	if err := json.Unmarshal(encoded, &report); err != nil {
		return core.Response{Code: CodeProtocol, Error: CodeProtocol + ": decode confine-run payload: " + err.Error()}
	}
	report.ScopeID = strings.TrimSpace(report.ScopeID)
	if report.ScopeID == "" || report.AdmitOutcome == "" || report.Containment == "" || report.EnqueuedAtMS <= 0 || report.EndedAtMS <= 0 {
		return core.Response{Code: CodeProtocol, Error: CodeProtocol + ": confine-run requires non-empty scope_id, admit_outcome, containment and positive timestamps"}
	}
	if report.Repo != "" && !validConfineReportRepo(report.Repo) {
		return core.Response{Code: CodeProtocol, Error: CodeProtocol + ": confine-run repo must be \"none\" or 16 lowercase hex digits"}
	}
	if report.Repo == "" {
		report.Repo = runner.RepoIdentityNone
	}
	if s.db == nil {
		return core.Response{Code: CodeUnavailable, Error: CodeUnavailable + ": state database is unavailable"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), admitHistoryTimeout)
	defer cancel()
	if report.TicketID == "" && report.Repo != runner.RepoIdentityNone && report.WorktreeID != "" {
		report.TicketID = s.db.ResolveUnambiguousWorktreeTicket(ctx, report.Repo, report.WorktreeID)
	}
	if err := s.db.RecordConfineRun(ctx, report); err != nil {
		return core.Response{Code: CodeInternal, Error: CodeInternal + ": record confine run: " + err.Error()}
	}
	s.notifyScopeRunCompleted(report)
	return core.Response{OK: true, Code: "OK", Data: map[string]any{"recorded": true}}
}

// confineStats handles the project-less "confine-stats" query verb (AIRA-383 §2.3).
func (s *Server) confineStats(args map[string]any) core.Response {
	callerOwner := stringArg(args, "owner")
	if err := runner.ValidateConfineOwner(callerOwner); err != nil {
		return confineManagementError(fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: owner: %w", err))
	}
	allFlag, _ := args["all"].(bool)
	filter, err := runner.ParseConfineStatsFilter(
		stringArg(args, "repo"),
		allFlag,
		stringArg(args, "session"),
		stringArg(args, "command"),
		stringArg(args, "ticket"),
		stringArg(args, "since"),
		stringArg(args, "by"),
		stringArg(args, "limit"),
		callerOwner,
		time.Now().UTC(),
	)
	if err != nil {
		return confineManagementError(err)
	}
	if s.db == nil {
		return core.Response{Code: CodeUnavailable, Error: CodeUnavailable + ": state database is unavailable"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), dumpHistoryTimeout)
	defer cancel()
	result, err := s.db.QueryConfineRunsStats(ctx, filter)
	if err != nil {
		code := store.ErrorCode(err)
		if code == "" || code == "E_INTERNAL" {
			code = CodeInternal
		}
		return core.Response{Code: code, Error: err.Error()}
	}
	if result.Verdict == "unevaluated" {
		return core.Response{OK: true, Code: "UNEVALUATED", Exit: 3, Data: result}
	}
	return core.Response{OK: true, Code: "OK", Data: result}
}

// confineSessions handles the project-less "confine-sessions" query verb
// (AIRA-434): the sessions the run history knows, for the Tiers screen of
// `aira top`. A read that fails or times out is unevaluated, never an empty list.
func (s *Server) confineSessions(args map[string]any) core.Response {
	if err := runner.ValidateConfineOwner(stringArg(args, "owner")); err != nil {
		return confineManagementError(fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: owner: %w", err))
	}
	sinceMS, err := runner.ParseConfineSessionsSince(stringArg(args, "since"), time.Now().UTC())
	if err != nil {
		return confineManagementError(err)
	}
	result := runner.ConfineSessionsResult{Verdict: "pass", SinceMS: sinceMS, Sessions: []runner.ConfineSession{}}
	if s.db == nil {
		err = errors.New("the state database is unavailable")
	} else {
		var marked []string
		if tiers := s.tiers.Load(); tiers != nil {
			marked = slices.Collect(maps.Keys(*tiers))
		}
		ctx, cancel := context.WithTimeout(context.Background(), dumpHistoryTimeout)
		defer cancel()
		result.Sessions, err = s.db.ConfineSessions(ctx, sinceMS, marked)
	}
	if err != nil {
		result.Verdict, result.Reason, result.Sessions = "unevaluated", "the run history was not read: "+err.Error(), []runner.ConfineSession{}
		return core.Response{OK: true, Code: "UNEVALUATED", Exit: 3, Data: result}
	}
	return core.Response{OK: true, Code: "OK", Data: result}
}
