package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/intelclient"
	"aira/internal/runner"
	"aira/internal/store"
)

var exchangeConfineWait = daemon.ExchangeLongWait

// runConfineWaitCommand answers `aira confine --wait <name|scope-id> [--timeout D] [--diagnose]`.
//
// Its exit status is the waited job's own, as a foreground confine passes it
// through; a result that establishes no exit code is unevaluated, never 0.
//
// covers: AIRA-416
//
// It blocks event-driven on daemon scope exit (no polling loop), handles
// already-exited scopes cleanly (including local detached-record fallback when
// the daemon is unreachable), and when --diagnose is set on a non-zero exit
// calls `aira_diagnose` via intelclient — returning an honest unevaluated
// notice inside `diagnosis` if `aira-intel` is not running rather than failing
// the wait itself.
func runConfineWaitCommand(ctx context.Context, options map[string]string, renderJSON bool, stdout, stderr io.Writer, injected Dispatcher) int {
	selector := strings.TrimSpace(options["wait"])
	if selector == "" {
		resp := core.Response{
			Code:  "E_CONFINE_ARGUMENT_INVALID",
			Error: "E_CONFINE_ARGUMENT_INVALID: --wait requires a selector (<name|scope-id>)",
			Exit:  codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID"),
		}
		return renderConfineManagement(resp, renderJSON, stdout, stderr)
	}
	owner, ownerErr := resolveConfineOwner(ctx, options["owner"])
	if ownerErr != nil {
		resp := core.Response{
			Code:  "E_CONFINE_ARGUMENT_INVALID",
			Error: "E_CONFINE_ARGUMENT_INVALID: --owner: " + ownerErr.Error(),
			Exit:  codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID"),
		}
		return renderConfineManagement(resp, renderJSON, stdout, stderr)
	}
	timeout, timeoutErr := runner.ParseConfineWaitTimeout(options["timeout"])
	if timeoutErr != nil {
		resp := core.Response{
			Code:  "E_CONFINE_ARGUMENT_INVALID",
			Error: timeoutErr.Error(),
			Exit:  codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID"),
		}
		return renderConfineManagement(resp, renderJSON, stdout, stderr)
	}

	reqArgs := map[string]any{
		"selector": selector,
		"owner":    owner,
	}
	if timeout > 0 {
		reqArgs["timeout_ms"] = timeout.Milliseconds()
	}
	request := core.Request{Verb: "confine-wait", Args: reqArgs}

	var coreResp core.Response
	if injected != nil {
		coreResp = injected.Dispatch(ctx, daemon.WorktreeScope{}, request)
	} else {
		paths, pathErr := daemon.PathsFromEnv()
		if pathErr != nil {
			resp := core.Response{
				Code:  daemon.CodeUnavailable,
				Error: fmt.Sprintf("%s: resolve daemon paths: %v", daemon.CodeUnavailable, pathErr),
				Exit:  codes.ExitForCode(daemon.CodeUnavailable),
			}
			return renderConfineManagement(resp, renderJSON, stdout, stderr)
		}
		waitCtx := ctx
		var cancel context.CancelFunc
		if timeout > 0 {
			// Give the daemon a small grace past timeout_ms so its own structured
			// timeout frame arrives before the client cancels the socket.
			waitCtx, cancel = context.WithTimeout(ctx, timeout+2*time.Second)
			defer cancel()
		}
		frame, err := exchangeConfineWait(waitCtx, paths.SocketPath, daemon.RequestFrame{
			Proto:   daemon.ProtocolVersion,
			Scope:   daemon.WorktreeScope{},
			Request: request,
		})
		if err != nil {
			// If the daemon is unreachable, check whether a durable detached record
			// for this selector is ALREADY terminal on disk; otherwise fail honestly.
			if daemon.IsRequestNotSent(err) || store.ErrorCode(err) == daemon.CodeUnavailable {
				if st, stErr := confineDetachStatusFor(paths.ConfineDetachDir, selector, owner); stErr == nil {
					if st.State == runner.ConfineDetachFinished || st.State == runner.ConfineDetachOutcomeUnknown {
						res := runner.BuildConfineWaitResultFromDetach(st)
						coreResp = core.Response{OK: true, Code: "OK", Data: res}
						if st.State == runner.ConfineDetachOutcomeUnknown {
							coreResp.Code = runner.CodeConfineOutcomeUnknown
							coreResp.Exit = codes.ExitForCode(runner.CodeConfineOutcomeUnknown)
						}
					} else {
						return renderConfineManagement(transportErrorResponse(err), renderJSON, stdout, stderr)
					}
				} else {
					return renderConfineManagement(transportErrorResponse(err), renderJSON, stdout, stderr)
				}
			} else {
				return renderConfineManagement(transportErrorResponse(err), renderJSON, stdout, stderr)
			}
		} else {
			coreResp = frame.CoreResponse()
		}
	}

	if !coreResp.OK {
		return renderConfineManagement(coreResp, renderJSON, stdout, stderr)
	}

	result, ok := decodeConfineWaitResult(coreResp)
	if !ok {
		_ = renderConfineManagement(coreResp, renderJSON, stdout, stderr)
		return codes.ExitForCode(runner.CodeConfineOutcomeUnknown)
	}

	if options["diagnose"] == "true" && shouldDiagnoseConfineWait(result) {
		result.Diagnosis = runConfineWaitDiagnose(ctx, result)
	}

	if renderJSON {
		encoded, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", runner.CodeConfineOutcomeUnknown, err)
			return codes.ExitForCode(runner.CodeConfineOutcomeUnknown)
		}
		_, _ = stdout.Write(append(encoded, '\n'))
	} else {
		_, _ = fmt.Fprintln(stdout, runner.FormatConfineWaitResult(result))
		if diag, ok := result.Diagnosis.(intelclient.Response); ok {
			_, _ = fmt.Fprint(stdout, formatConfineWaitDiagnosis(diag))
		}
	}

	if result.State != runner.ConfineDetachFinished || result.ExitCode == nil {
		return codes.ExitForCode(runner.CodeConfineOutcomeUnknown)
	}
	return *result.ExitCode
}

func decodeConfineWaitResult(resp core.Response) (runner.ConfineWaitResult, bool) {
	if direct, ok := resp.Data.(runner.ConfineWaitResult); ok {
		return direct, true
	}
	if ptr, ok := resp.Data.(*runner.ConfineWaitResult); ok && ptr != nil {
		return *ptr, true
	}
	if len(resp.RawData) > 0 {
		var parsed runner.ConfineWaitResult
		if err := json.Unmarshal(resp.RawData, &parsed); err == nil {
			return parsed, true
		}
	}
	if resp.Data != nil {
		if raw, err := json.Marshal(resp.Data); err == nil {
			var parsed runner.ConfineWaitResult
			if err := json.Unmarshal(raw, &parsed); err == nil {
				return parsed, true
			}
		}
	}
	return runner.ConfineWaitResult{}, false
}

func shouldDiagnoseConfineWait(result runner.ConfineWaitResult) bool {
	if result.ExitCode != nil && *result.ExitCode != 0 {
		return true
	}
	term := strings.TrimSpace(strings.ToLower(result.TerminatedBy))
	return term != "" && term != "normal" && term != "never-ran"
}

func runConfineWaitDiagnose(ctx context.Context, result runner.ConfineWaitResult) intelclient.Response {
	jobName := result.ScopeID
	if jobName == "" {
		jobName = result.Name
	}
	// Do NOT pass a single log_path when job_name is available; Rust's job
	// resolver reads BOTH stdout and stderr streams from the confine record.
	logPath := ""
	if jobName == "" {
		logPath = result.LogPath
	}
	scope, err := intelclient.ResolveRepoScope(ctx, "", result.LogPath)
	if err != nil {
		scope = intelclient.RepoScope{}
	}
	includeSlices := true
	return callIntelDiagnose(ctx, scope, intelclient.DiagnoseParams{
		JobName:       jobName,
		LogPath:       logPath,
		IncludeSlices: &includeSlices,
		ExitCode:      result.ExitCode,
		TerminatedBy:  result.TerminatedBy,
	})
}

type diagnoseClusterView struct {
	ID         string `json:"id"`
	Count      int    `json:"count"`
	Summary    string `json:"summary"`
	File       string `json:"file"`
	Line       uint32 `json:"line"`
	CalleeFile string `json:"callee_file"`
	CalleeLine uint32 `json:"callee_line"`
	RerunCmd   string `json:"rerun_cmd"`
	RawExcerpt string `json:"raw_excerpt"`
}

type diagnoseDataView struct {
	Source        string                `json:"source"`
	Tool          string                `json:"tool"`
	TotalFailures int                   `json:"total_failures"`
	Clusters      []diagnoseClusterView `json:"clusters"`
	Warnings      []string              `json:"warnings"`
}

func formatConfineWaitDiagnosis(diag intelclient.Response) string {
	var out strings.Builder
	var parsed diagnoseDataView
	hasStructured := len(diag.Data) > 0 && json.Unmarshal(diag.Data, &parsed) == nil &&
		(parsed.Source != "" || len(parsed.Clusters) > 0 || len(parsed.Warnings) > 0)

	status := strings.TrimSpace(diag.Status)
	if status == "" {
		if diag.OK {
			status = intelclient.StatusOK
		} else {
			status = intelclient.StatusError
		}
	}

	if !diag.OK || status == intelclient.StatusUnevaluated || status == intelclient.StatusError {
		fmt.Fprintf(&out, "confine: diagnose=%s", status)
		if code := strings.TrimSpace(diag.Code); code != "" {
			fmt.Fprintf(&out, " code=%s", code)
		}
		if msg := strings.TrimSpace(diag.Message); msg != "" {
			fmt.Fprintf(&out, " (%s)", msg)
		}
		out.WriteByte('\n')
	} else if hasStructured {
		fmt.Fprintf(&out, "confine: diagnose=%s", status)
		if parsed.Tool != "" {
			fmt.Fprintf(&out, " tool=%s", parsed.Tool)
		}
		fmt.Fprintf(&out, " failures=%d clusters=%d elapsed=%dms\n", parsed.TotalFailures, len(parsed.Clusters), diag.ElapsedMS)
	} else {
		fmt.Fprintf(&out, "confine: diagnose=%s elapsed=%dms\n", status, diag.ElapsedMS)
	}

	if !hasStructured {
		return out.String()
	}

	for idx, c := range parsed.Clusters {
		id := c.ID
		if id == "" {
			id = fmt.Sprintf("c%d", idx+1)
		}
		countTag := ""
		if c.Count > 1 {
			countTag = fmt.Sprintf(" (x%d)", c.Count)
		}
		var locParts []string
		if c.File != "" {
			if c.Line > 0 {
				locParts = append(locParts, fmt.Sprintf("%s:%d", c.File, c.Line))
			} else {
				locParts = append(locParts, c.File)
			}
		}
		if c.CalleeFile != "" {
			if c.CalleeLine > 0 {
				locParts = append(locParts, fmt.Sprintf("%s:%d", c.CalleeFile, c.CalleeLine))
			} else {
				locParts = append(locParts, c.CalleeFile)
			}
		}
		locTag := ""
		if len(locParts) > 0 {
			locTag = " [" + strings.Join(locParts, " -> ") + "]"
		}
		fmt.Fprintf(&out, "confine:   [%s]%s %s%s\n", id, countTag, c.Summary, locTag)
		if c.RerunCmd != "" {
			fmt.Fprintf(&out, "confine:     rerun: %s\n", c.RerunCmd)
		}
	}

	for _, w := range parsed.Warnings {
		lines := strings.Split(strings.TrimRight(w, "\n"), "\n")
		for i, line := range lines {
			if i == 0 {
				fmt.Fprintf(&out, "confine:   warning: %s\n", line)
			} else {
				fmt.Fprintf(&out, "confine:     %s\n", line)
			}
		}
	}

	return out.String()
}
