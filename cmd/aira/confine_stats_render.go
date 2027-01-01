package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/runner"
)

func buildConfineStatsArgs(args map[string]any, options map[string]string) {
	if options["all"] == "true" {
		args["all"] = true
	}
	for _, key := range []string{"repo", "session", "command", "ticket", "since", "by", "limit", "owner"} {
		if v := options[key]; v != "" {
			args[key] = v
		}
	}
}

func applyDefaultConfineStatsRepo(args map[string]any, options map[string]string) {
	if options["all"] == "true" || options["repo"] != "" {
		return
	}
	if allVal, ok := args["all"].(bool); ok && allVal {
		return
	}
	if repoVal, ok := args["repo"].(string); ok && repoVal != "" {
		return
	}
	if cwd, err := os.Getwd(); err == nil {
		if repo, ok := runner.RepoIdentity(cwd); ok && repo != runner.RepoIdentityNone {
			args["repo"] = repo
		}
	}
}

func renderConfineStatsResponse(response core.Response, stdout, stderr io.Writer) int {
	var result runner.ConfineStatsResult
	data, _ := responsePayload(response)
	if err := json.Unmarshal(data, &result); err != nil {
		return render(core.Response{Code: daemon.CodeProtocol, Error: daemon.CodeProtocol + ": invalid confine-stats response", Exit: codes.ExitForCode(daemon.CodeProtocol)}, false, stdout, stderr)
	}
	if result.Verdict == "unevaluated" {
		reason := result.Reason
		if reason == "" {
			reason = "no matching confine runs recorded"
		}
		_, _ = fmt.Fprintf(stdout, "confine stats: unevaluated: %s\n", reason)
		if response.Exit != 0 {
			return response.Exit
		}
		return 3
	}
	_, _ = fmt.Fprintf(stdout, "scope: %s  by: %s  runs: %d (launched=%d ran=no=%d clean=%d failed=%d oom=%d timeout=%d escaped=%d)\n",
		result.Scope, result.By,
		result.Totals.TotalRuns, result.Totals.LaunchedRuns, result.Totals.NeverRanRuns,
		result.Totals.CleanRuns, result.Totals.FailedRuns, result.Totals.OOMRuns,
		result.Totals.TimedOutRuns, result.Totals.EscapedRuns,
	)
	for _, g := range result.Groups {
		p50 := "-"
		if g.P50WallMS != nil {
			p50 = (time.Duration(*g.P50WallMS) * time.Millisecond).String()
		}
		p95 := "-"
		if g.P95WallMS != nil {
			p95 = (time.Duration(*g.P95WallMS) * time.Millisecond).String()
		}
		anon := "-"
		if g.MaxAnonPeakBytes != nil {
			anon = runner.FormatConfineBytes(*g.MaxAnonPeakBytes)
		}
		booked := "-"
		if g.MaxBookedBytes != nil {
			booked = runner.FormatConfineBytes(*g.MaxBookedBytes)
		}
		_, _ = fmt.Fprintf(stdout, "  %-36s runs=%-4d fail=%-3d oom=%-2d p50=%-9s p95=%-9s anon-max=%-9s booked-max=%s\n",
			g.Key, g.Runs, g.Failed, g.OOM, p50, p95, anon, booked)
	}
	for _, r := range result.Runs {
		anon := "-"
		if r.AnonPeakBytes != nil {
			anon = runner.FormatConfineBytes(*r.AnonPeakBytes)
		} else if r.CgroupPeakBytes != nil {
			anon = runner.FormatConfineBytes(*r.CgroupPeakBytes)
		}
		booked := "-"
		if r.BookedBytes > 0 {
			booked = runner.FormatConfineBytes(r.BookedBytes)
		}
		key := r.CommandKey
		if key == "" {
			key = r.ArgvPreview
		}
		_, _ = fmt.Fprintf(stdout, "  %-28s exit=%-3d wall=%-9s wait=%-8s peak=%-9s booked=%-9s owner=%s (%s)\n",
			key, r.ExitCode,
			(time.Duration(r.WallMS) * time.Millisecond).String(),
			(time.Duration(r.WaitMS) * time.Millisecond).String(),
			anon, booked, r.Owner, r.TerminatedBy,
		)
	}
	if result.Truncated {
		_, _ = fmt.Fprintf(stdout, "showing %d of %d rows (use --limit to see more)\n", result.Returned, result.TotalRows)
	}
	return 0
}

// renderConfineSessionsResponse prints `aira confine --sessions` (AIRA-434).
func renderConfineSessionsResponse(response core.Response, now time.Time, stdout, stderr io.Writer) int {
	var result runner.ConfineSessionsResult
	data, _ := responsePayload(response)
	if err := json.Unmarshal(data, &result); err != nil {
		return render(core.Response{Code: daemon.CodeProtocol, Error: daemon.CodeProtocol + ": invalid confine-sessions response", Exit: codes.ExitForCode(daemon.CodeProtocol)}, false, stdout, stderr)
	}
	if result.Verdict == "unevaluated" {
		_, _ = fmt.Fprintf(stdout, "confine sessions: unevaluated: %s\n", result.Reason)
		return response.Exit
	}
	table := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	for _, line := range confineSessionLines(result, now.UnixMilli()) {
		_, _ = fmt.Fprintln(table, strings.Join(line, "\t"))
	}
	_ = table.Flush()
	return response.Exit
}

// renderConfineTrendsResponse prints `aira confine --trends` (AIRA-442): the
// lines of the Stats view.
func renderConfineTrendsResponse(response core.Response, stdout, stderr io.Writer) int {
	var result runner.ConfineTrendsResult
	data, _ := responsePayload(response)
	if err := json.Unmarshal(data, &result); err != nil {
		return render(core.Response{Code: daemon.CodeProtocol, Error: daemon.CodeProtocol + ": invalid confine-trends response", Exit: codes.ExitForCode(daemon.CodeProtocol)}, false, stdout, stderr)
	}
	if result.Verdict == "unevaluated" {
		_, _ = fmt.Fprintf(stdout, "confine trends: unevaluated: %s\n", result.Reason)
		return response.Exit
	}
	table := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	for _, line := range trendsLines(result) {
		_, _ = fmt.Fprintln(table, strings.TrimRight(strings.Join(line, "\t"), "\t"))
	}
	_ = table.Flush()
	return response.Exit
}
