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

	if options["diagnose"] == "true" && result.ExitCode != nil && *result.ExitCode != 0 {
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
			if diag.Status == intelclient.StatusUnevaluated {
				_, _ = fmt.Fprintf(stdout, "confine: diagnose=unevaluated code=%s (%s)\n", diag.Code, diag.Message)
			} else {
				_, _ = fmt.Fprintf(stdout, "confine: diagnose=%s elapsed=%dms\n", diag.Status, diag.ElapsedMS)
			}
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

func runConfineWaitDiagnose(ctx context.Context, result runner.ConfineWaitResult) intelclient.Response {
	jobName := result.Name
	if jobName == "" {
		jobName = result.ScopeID
	}
	scope, err := intelclient.ResolveRepoScope(ctx, "", result.LogPath)
	if err != nil {
		scope = intelclient.RepoScope{}
	}
	includeSlices := true
	return newIntelClient().Diagnose(ctx, scope, intelclient.DiagnoseParams{
		JobName:       jobName,
		LogPath:       result.LogPath,
		IncludeSlices: &includeSlices,
	})
}
