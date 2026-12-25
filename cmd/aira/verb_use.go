package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/runner"
	"aira/internal/store"
)

// The per-verb use counter (AIRA-418). Every face counts at its own entry, once
// per invocation, rather than at the daemon's request switch or in core.Do: many
// verbs reach neither, one invocation can send several requests, and a TUI
// refresh or a hook's own board query is a request nobody invoked.

// countVerbUse sends one count. It does nothing until main sets it to
// sendVerbUse, so tests never count themselves in a live daemon.
var countVerbUse = func(verb, face, harness string) {}

func sendVerbUse(verb, face, harness string) {
	if paths, err := daemon.PathsFromEnv(); err == nil {
		daemon.SendVerbUse(paths.SocketPath, verb, face, harness)
	}
}

func countCLIVerbUse(argv []string) {
	verb, args := cliVerb(argv)
	if verb == "" {
		return
	}
	face, harness := daemon.VerbUseFaceCLI, runner.SessionHarnessKindFromEnv()
	if verb == "msg-hook-check" {
		face = daemon.VerbUseFaceHook
		if named := optionValue(args, "--harness"); runner.IsSessionHarness(named) {
			harness = named
		}
	}
	countVerbUse(verb, face, harness)
}

func countMCPVerbUse(call preparedMCPCall) {
	verb := core.CanonicalVerb(call.request.Verb)
	switch {
	case call.intelHandler != nil:
		verb = "intel"
	case call.msgHandler != nil:
		var operation string
		_ = json.Unmarshal(call.msgArgs["operation"], &operation)
		verb = msgVerb(operation)
	}
	if verb != "" {
		countVerbUse(verb, daemon.VerbUseFaceMCP, runner.SessionHarnessKindFromEnv())
	}
}

func countTUIVerbUse(verb string) {
	countVerbUse(core.CanonicalVerb(verb), daemon.VerbUseFaceTUI, runner.SessionHarnessKindFromEnv())
}

// cliVerb names the verb argv invokes, in the spelling the MCP face uses for the
// same operation (`confine --list` is confine-list, `msg post` is msg-post), and
// returns the arguments after it. It returns "" for anything that is not a known
// verb, so no text a user typed can reach the counter, and for the processes aira
// starts itself (`__...`, `aira daemon`).
func cliVerb(argv []string) (string, []string) {
	if helpVerb, _, ok := preParseHelpVerb(argv); ok && knownVerb(helpVerb) {
		return "help", nil
	}
	args, _, _ := removeScopeDir(argv)
	args, _ = removeJSON(args)
	if len(args) == 0 {
		return "help", nil
	}
	if isVersionSpelling(args[0]) {
		return "version", nil
	}
	verb, rest := strings.ToLower(args[0]), args[1:]
	switch verb {
	case "help", "--help", "-h":
		return "help", nil
	case "daemon":
		if len(rest) == 0 || rest[0] == "serve" {
			return "", nil
		}
	case "msg":
		if len(rest) == 0 {
			return "help", nil
		}
		return msgVerb(rest[0]), rest[1:]
	case "worktree":
		if len(rest) == 0 {
			return "", nil
		}
		verb = "worktree-" + strings.ToLower(rest[0])
	case "confine":
		for _, arg := range rest {
			if arg == "--" {
				break
			}
			if name, _, _ := strings.Cut(arg, "="); confineManagementFlags[name] {
				return "confine-" + strings.TrimPrefix(name, "--"), nil
			}
		}
	}
	verb = core.CanonicalVerb(verb)
	if !knownVerb(verb) {
		return "", nil
	}
	return verb, rest
}

// msgVerb names one board operation, or "" when there is no such operation.
func msgVerb(operation string) string {
	operation = strings.ToLower(strings.TrimSpace(operation))
	switch operation {
	case "help", "--help", "-h":
		return "help"
	case "list":
		operation = "ls"
	case "get":
		operation = "show"
	}
	if !slices.Contains(core.MsgSubverbs(), operation) {
		return ""
	}
	return "msg-" + operation
}

func knownVerb(verb string) bool {
	if verbExistsWithoutHelpEntry(verb) {
		return true
	}
	_, found := verbHelpResponse(verb)
	return found
}

// optionValue returns the value of a `--name value` or `--name=value` option.
func optionValue(args []string, name string) string {
	for index, arg := range args {
		if value, ok := strings.CutPrefix(arg, name+"="); ok {
			return value
		}
		if arg == name && index+1 < len(args) {
			return args[index+1]
		}
	}
	return ""
}

const defaultVerbUseDays = 14

// runDaemonVerbUse prints the counts: `aira daemon verb-use [--days N] [--json]`.
func runDaemonVerbUse(paths daemon.Paths, args []string, stdout, stderr io.Writer) int {
	args, jsonOutput := removeJSON(args)
	renderJSON := jsonOutput || !stdoutIsTerminal(stdout)
	days := strconv.Itoa(defaultVerbUseDays)
	switch {
	case len(args) == 0:
	case len(args) == 2 && args[0] == "--days":
		days = args[1]
	case len(args) == 1 && strings.HasPrefix(args[0], "--days="):
		days = strings.TrimPrefix(args[0], "--days=")
	default:
		return render(core.Response{Code: "E_SELECTOR_INVALID", Error: "E_SELECTOR_INVALID: usage: aira daemon verb-use [--days N] [--json]", Exit: codes.ExitForCode("E_SELECTOR_INVALID")}, renderJSON, stdout, stderr)
	}
	if value, err := strconv.Atoi(days); err != nil || value < 1 || value > daemon.VerbUseMaxDays {
		return render(core.Response{Code: "E_ARGUMENT_INVALID", Error: fmt.Sprintf("E_ARGUMENT_INVALID: --days must be 1 to %d", daemon.VerbUseMaxDays), Exit: codes.ExitForCode("E_ARGUMENT_INVALID")}, renderJSON, stdout, stderr)
	}
	frame, err := daemon.Exchange(context.Background(), paths.SocketPath, daemon.RequestFrame{
		Proto: daemon.ProtocolVersion, Request: core.Request{Verb: daemon.VerbUseRead, Args: map[string]any{"days": days}},
	})
	if err != nil {
		return render(transportErrorResponse(err), renderJSON, stdout, stderr)
	}
	response := withOldDaemonManagementHint(daemon.VerbUseRead, frame.CoreResponse())
	if renderJSON || !response.OK {
		return render(response, renderJSON, stdout, stderr)
	}
	report, err := decodeResponseData[store.VerbUseReport](response)
	if err != nil {
		return render(transportErrorResponse(err), renderJSON, stdout, stderr)
	}
	renderVerbUse(report, stdout)
	return 0
}

func renderVerbUse(report store.VerbUseReport, stdout io.Writer) {
	if report.CountingSince == "" {
		_, _ = fmt.Fprintln(stdout, "no verb use counted yet")
		return
	}
	_, _ = fmt.Fprintf(stdout, "counting since %s; last %d days (UTC)\n", report.CountingSince, report.Days)
	table := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "DAY\tVERB\tFACE\tHARNESS\tCOUNT")
	for _, row := range report.Rows {
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%d\n", row.Day, row.Verb, row.Face, row.Harness, row.Count)
	}
	_ = table.Flush()
}
