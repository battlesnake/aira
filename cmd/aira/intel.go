package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/intelclient"
	"aira/internal/store"
)

// newIntelClient is an injectable seam for tests to redirect intel CLI, MCP,
// and `confine --wait --diagnose` calls to a local test socket without
// mutating process-wide environment variables.
var newIntelClient = func() *intelclient.Client {
	return intelclient.NewClient()
}

// runIntelCommand runs one intel subcommand. jsonAsked is an explicit --json: `inspect` prints text
// without it, also into a pipe, because its reader is an agent.
func runIntelCommand(ctx context.Context, argv []string, scopeDirOption string, jsonAsked, renderJSON bool, stdout, stderr io.Writer) int {
	if len(argv) == 0 || argv[0] == "--help" || argv[0] == "-h" || argv[0] == "help" {
		return renderIntelHelp(renderJSON, stdout, stderr)
	}
	sub := strings.ToLower(strings.TrimSpace(argv[0]))
	rest := argv[1:]
	if len(rest) == 1 && (rest[0] == "--help" || rest[0] == "-h") {
		return renderIntelHelp(renderJSON, stdout, stderr)
	}

	switch sub {
	case "inspect":
		return runIntelInspect(ctx, rest, scopeDirOption, jsonAsked, stdout, stderr)
	case "docs":
		return runIntelDocs(ctx, rest, scopeDirOption, renderJSON, stdout, stderr)
	case "impact":
		return runIntelImpact(ctx, rest, scopeDirOption, renderJSON, stdout, stderr)
	case "diagnose":
		return runIntelDiagnose(ctx, rest, scopeDirOption, renderJSON, stdout, stderr)
	case "scout":
		return runIntelScout(ctx, rest, scopeDirOption, renderJSON, stdout, stderr)
	case "status":
		return runIntelStatus(ctx, rest, scopeDirOption, renderJSON, stdout, stderr)
	case "sync":
		return runIntelSync(ctx, rest, scopeDirOption, renderJSON, stdout, stderr)
	case "embed":
		return runIntelEmbed(ctx, rest, scopeDirOption, renderJSON, stdout, stderr)
	case "metrics":
		return runIntelMetrics(ctx, rest, scopeDirOption, renderJSON, stdout, stderr)
	case "doctor":
		return runIntelDoctor(ctx, rest, scopeDirOption, renderJSON, stdout, stderr)
	default:
		return renderIntelArgError(fmt.Errorf("%s: unknown intel subcommand %q (expected: inspect, docs, impact, diagnose, scout, status, sync, embed, metrics, doctor)",
			intelclient.CodeIntelArgumentInvalid, sub), renderJSON, stdout, stderr)
	}
}

func renderIntelHelp(renderJSON bool, stdout, stderr io.Writer) int {
	// The size limit of the whole reply, in tokens of 4 bytes.
	budget := fmt.Sprintf("[--budget N (default %d, maximum %d)]", intelclient.DefaultBudgetTokens, intelclient.MaxBudgetTokens)
	usage := []map[string]string{
		{"subcommand": "inspect", "usage": "aira intel inspect [<target>] [--targets a,b,c] [--op " + strings.Join(intelclient.InspectOperations, "|") + "] [--names a,b] [--kind K,K] [--path P] [--slices] " + budget},
		{"subcommand": "docs", "usage": "aira intel docs [--op section|toc|ledger|search|index_hint|map] [--path P] [--section S] [--ids a,b] [--query Q] " + budget},
		{"subcommand": "impact", "usage": "aira intel impact [--op preflight|diff_diagnostics|pr_snapshot|query_structured] [--targets a,b] [--base REF] [--checkers a,b] [--path P] [--selector S] " + budget},
		{"subcommand": "diagnose", "usage": "aira intel diagnose [<log-path|job-name>] [--log-path P] [--job-name N] [--exit-code CODE] [--terminated-by REASON] [--slices] " + budget},
		{"subcommand": "scout", "usage": "aira intel scout <question> [--scope S] [--max-tokens N]"},
		{"subcommand": "status", "usage": "aira intel status"},
		{"subcommand": "sync", "usage": "aira intel sync [--force] [--scip PATH]"},
		{"subcommand": "embed", "usage": "aira intel embed [--scope docs|code|all] [--force] [--batch-size N]"},
		{"subcommand": "metrics", "usage": "aira intel metrics [--since-hours N]"},
		{"subcommand": "doctor", "usage": "aira intel doctor"},
	}
	if renderJSON {
		return render(core.Response{OK: true, Code: "OK", Data: usage}, true, stdout, stderr)
	}
	_, _ = fmt.Fprintln(stdout, "Usage: aira [--scope-dir DIR] intel <subcommand> [flags] [--json]")
	_, _ = fmt.Fprintln(stdout, "inspect prints text; --json gives its lists.")
	for _, row := range usage {
		_, _ = fmt.Fprintf(stdout, "  %-10s %s\n", row["subcommand"], row["usage"])
	}
	_, _ = fmt.Fprintln(stdout, "Only impact --op diff_diagnostics waits for aira confine admission (up to 5 minutes); no other subcommand does.")
	return 0
}

func renderIntelArgError(err error, renderJSON bool, stdout, stderr io.Writer) int {
	code := store.ErrorCode(err)
	if code == "E_INTERNAL" {
		code = intelclient.CodeIntelArgumentInvalid
	}
	resp := core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}
	return renderConfineManagement(resp, renderJSON, stdout, stderr)
}

func renderIntelResponse(resp intelclient.Response, renderJSON bool, stdout, stderr io.Writer) int {
	return renderIntel(resp, "  ", renderJSON, stdout, stderr)
}

// renderIntelRead prints a reply that has a token budget as the service sent it: indentation,
// `<` as `\u003c` and sorted keys would add bytes the budget did not count and hide its order.
// covers: AIRA-429
func renderIntelRead(resp intelclient.Response, renderJSON bool, stdout, stderr io.Writer) int {
	return renderIntel(resp, "", renderJSON, stdout, stderr)
}

func renderIntel(resp intelclient.Response, indent string, renderJSON bool, stdout, stderr io.Writer) int {
	exit := intelResponseExit(resp)
	if renderJSON {
		if err := writeIntelJSON(stdout, resp, indent); err != nil {
			_, _ = fmt.Fprintf(stderr, "E_INTERNAL: %v\n", err)
			return 4
		}
		if !resp.OK && resp.Message != "" {
			if resp.Code != "" {
				_, _ = fmt.Fprintf(stderr, "%s: %s\n", resp.Code, resp.Message)
			} else {
				_, _ = fmt.Fprintln(stderr, resp.Message)
			}
		}
		return exit
	}
	var head strings.Builder
	head.WriteString("intel: status=" + resp.Status)
	if resp.Code != "" {
		head.WriteString(" code=" + resp.Code)
	}
	if resp.IndexState != nil {
		if resp.IndexState.Status != "" {
			head.WriteString(" index=" + resp.IndexState.Status)
		}
		if resp.IndexState.Syncing {
			head.WriteString(" syncing=true")
		}
	}
	head.WriteString(fmt.Sprintf(" elapsed=%dms", resp.ElapsedMS))
	if resp.Truncated {
		head.WriteString(" truncated=true")
	}
	_, _ = fmt.Fprintln(stdout, head.String())
	if resp.IndexState != nil {
		if lastErr := strings.TrimSpace(resp.IndexState.LastSyncError); lastErr != "" {
			_, _ = fmt.Fprintf(stdout, "last_sync_error: %s\n", lastErr)
		}
	}
	if resp.Message != "" {
		if resp.OK {
			_, _ = fmt.Fprintln(stdout, resp.Message)
		} else {
			_, _ = fmt.Fprintln(stderr, resp.Message)
		}
	}
	if len(resp.Data) > 0 && string(resp.Data) != "null" {
		_ = writeIntelJSON(stdout, resp.Data, indent)
	}
	return exit
}

// renderInspectText prints the text of the reply and nothing around it. A reply that is no full
// answer begins with its code, and the text says itself what is cut. covers: AIRA-433
func renderInspectText(resp intelclient.Response, stdout, stderr io.Writer) int {
	exit := intelResponseExit(resp)
	head := stdout
	if !resp.OK {
		head = stderr
	}
	if resp.Code != "" {
		_, _ = fmt.Fprintf(head, "%s: %s\n", resp.Code, resp.Message)
	} else if resp.Message != "" {
		_, _ = fmt.Fprintln(head, resp.Message)
	}
	if state := resp.IndexState; state != nil && strings.TrimSpace(state.LastSyncError) != "" {
		_, _ = fmt.Fprintf(stdout, "note: the last sync of the index failed: %s\n", strings.TrimSpace(state.LastSyncError))
	}
	if len(resp.Data) == 0 || string(resp.Data) == "null" {
		return exit
	}
	var data struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil || data.Text == "" {
		_, _ = fmt.Fprintln(stderr, "E_INTEL_PROTOCOL: the reply has no text; use --json, or restart aira-intel with the version of this aira")
		return max(exit, 4)
	}
	_, _ = io.WriteString(stdout, data.Text)
	return exit
}

func writeIntelJSON(w io.Writer, value any, indent string) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", indent)
	return encoder.Encode(value)
}

func intelResponseExit(resp intelclient.Response) int {
	switch resp.Status {
	case intelclient.StatusOK, intelclient.StatusPartialFactsOnly:
		if resp.OK {
			return 0
		}
	case intelclient.StatusUnevaluated:
		return 3
	}
	if resp.OK {
		return 0
	}
	if strings.HasPrefix(resp.Code, "W_") {
		return 0
	}
	if strings.HasPrefix(resp.Code, "U_") {
		return 3
	}
	if resp.Code == "E_INTEL_INTERNAL" || resp.Code == "E_INTEL_PLUGIN_FAILED" {
		return 4
	}
	if resp.Code != "" {
		return codes.ExitForCode(resp.Code)
	}
	return 1
}

type parsedIntelFlags struct {
	positionals []string
	values      map[string][]string
	bools       map[string]bool
}

func parseIntelFlags(argv []string, valueless map[string]bool, valueFlags map[string]bool) (parsedIntelFlags, error) {
	out := parsedIntelFlags{
		values: map[string][]string{},
		bools:  map[string]bool{},
	}
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			out.positionals = append(out.positionals, argv[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "--") {
			out.positionals = append(out.positionals, arg)
			continue
		}
		name, inline, hasInline := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		if valueless[name] {
			if hasInline {
				parsed, err := strconv.ParseBool(inline)
				if err != nil {
					return out, fmt.Errorf("%s: option --%s expects a boolean value", intelclient.CodeIntelArgumentInvalid, name)
				}
				out.bools[name] = parsed
			} else {
				out.bools[name] = true
			}
			continue
		}
		if valueFlags[name] {
			val := inline
			if !hasInline {
				if i+1 >= len(argv) {
					return out, fmt.Errorf("%s: option --%s requires a value", intelclient.CodeIntelArgumentInvalid, name)
				}
				i++
				val = argv[i]
			}
			out.values[name] = append(out.values[name], val)
			continue
		}
		return out, fmt.Errorf("%s: unknown option --%s", intelclient.CodeIntelArgumentInvalid, name)
	}
	return out, nil
}

func splitCSVFlags(vals []string) []string {
	var out []string
	for _, v := range vals {
		for _, part := range strings.Split(v, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func lastFlagValue(vals []string) string {
	if len(vals) == 0 {
		return ""
	}
	return strings.TrimSpace(vals[len(vals)-1])
}

func parseUint32Flag(vals []string, flagName string) (*uint32, error) {
	raw := lastFlagValue(vals)
	if raw == "" {
		return nil, nil
	}
	n, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || n == 0 {
		return nil, fmt.Errorf("%s: --%s must be a positive integer, got %q", intelclient.CodeIntelArgumentInvalid, flagName, raw)
	}
	v := uint32(n)
	return &v, nil
}

func parseUint64Flag(vals []string, flagName string) (*uint64, error) {
	raw := lastFlagValue(vals)
	if raw == "" {
		return nil, nil
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || n == 0 {
		return nil, fmt.Errorf("%s: --%s must be a positive integer, got %q", intelclient.CodeIntelArgumentInvalid, flagName, raw)
	}
	return &n, nil
}

func runIntelInspect(ctx context.Context, argv []string, scopeDirOption string, renderJSON bool, stdout, stderr io.Writer) int {
	flags, err := parseIntelFlags(argv,
		map[string]bool{"slices": true, "include-slices": true},
		map[string]bool{"target": true, "targets": true, "op": true, "operation": true, "names": true, "name": true, "kind": true, "path": true, "budget": true, "budget-tokens": true},
	)
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	target := lastFlagValue(flags.values["target"])
	targets := splitCSVFlags(flags.values["targets"])
	if target == "" && len(targets) == 0 && len(flags.positionals) > 0 {
		target = strings.TrimSpace(flags.positionals[0])
		flags.positionals = flags.positionals[1:]
	}
	if len(flags.positionals) > 0 {
		return renderIntelArgError(fmt.Errorf("%s: unexpected positional arguments %v", intelclient.CodeIntelArgumentInvalid, flags.positionals), renderJSON, stdout, stderr)
	}
	if target == "" && len(targets) == 0 {
		return renderIntelArgError(fmt.Errorf("%s: intel inspect requires a <target> path/symbol or --targets", intelclient.CodeIntelArgumentInvalid), renderJSON, stdout, stderr)
	}
	totalTargets := len(targets)
	if target != "" {
		totalTargets++
	}
	if totalTargets > intelclient.MaxInspectBatch {
		return renderIntelArgError(fmt.Errorf("%s: intel inspect supports at most %d targets, got %d", intelclient.CodeIntelArgumentInvalid, intelclient.MaxInspectBatch, totalTargets), renderJSON, stdout, stderr)
	}
	names := append(splitCSVFlags(flags.values["names"]), splitCSVFlags(flags.values["name"])...)
	op := lastFlagValue(flags.values["operation"])
	if op == "" {
		op = lastFlagValue(flags.values["op"])
	}
	op = intelclient.InspectOperation(op, names)
	if !slices.Contains(intelclient.InspectOperations, op) {
		return renderIntelArgError(fmt.Errorf("%s: invalid inspect operation %q (allowed: %s)", intelclient.CodeIntelArgumentInvalid, op, strings.Join(intelclient.InspectOperations, ", ")), renderJSON, stdout, stderr)
	}
	budget, err := parseUint32Flag(append(flags.values["budget"], flags.values["budget-tokens"]...), "budget")
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	var includeSlices *bool
	if v, ok := flags.bools["slices"]; ok {
		includeSlices = &v
	} else if v, ok := flags.bools["include-slices"]; ok {
		includeSlices = &v
	}
	path := lastFlagValue(flags.values["path"])
	targetHint := target
	if op == "find" {
		targetHint = path
	} else if targetHint == "" && len(targets) > 0 {
		targetHint = targets[0]
	}
	scope, err := intelclient.ResolveRepoScope(ctx, scopeDirOption, targetHint)
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	resp := newIntelClient().Inspect(ctx, scope, intelclient.InspectParams{
		Target:        target,
		Targets:       targets,
		Operation:     op,
		Names:         names,
		Kinds:         splitCSVFlags(flags.values["kind"]),
		Path:          path,
		IncludeSlices: includeSlices,
		AsText:        !renderJSON,
		BudgetTokens:  budget,
	})
	if !renderJSON {
		return renderInspectText(resp, stdout, stderr)
	}
	return renderIntelRead(resp, renderJSON, stdout, stderr)
}

func runIntelDocs(ctx context.Context, argv []string, scopeDirOption string, renderJSON bool, stdout, stderr io.Writer) int {
	flags, err := parseIntelFlags(argv,
		map[string]bool{},
		map[string]bool{"op": true, "operation": true, "path": true, "section": true, "ids": true, "id": true, "query": true, "budget": true, "budget-tokens": true},
	)
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	op := lastFlagValue(flags.values["operation"])
	if op == "" {
		op = lastFlagValue(flags.values["op"])
	}
	path := lastFlagValue(flags.values["path"])
	section := lastFlagValue(flags.values["section"])
	ids := append(splitCSVFlags(flags.values["ids"]), splitCSVFlags(flags.values["id"])...)
	query := lastFlagValue(flags.values["query"])

	if len(flags.positionals) > 0 {
		switch op {
		case "ledger":
			ids = append(ids, splitCSVFlags(flags.positionals)...)
		case "search":
			if query == "" {
				query = strings.Join(flags.positionals, " ")
			}
		default:
			if path == "" {
				path = flags.positionals[0]
				if len(flags.positionals) > 1 && section == "" {
					section = strings.Join(flags.positionals[1:], " ")
				}
			}
		}
	}
	if op == "" {
		switch {
		case len(ids) > 0:
			op = "ledger"
		case query != "":
			op = "search"
		case section != "":
			op = "section"
		case path != "":
			op = "toc"
		default:
			op = "index_hint"
		}
	}
	switch op {
	case "section", "toc", "ledger", "search", "index_hint", "map":
	default:
		return renderIntelArgError(fmt.Errorf("%s: invalid docs operation %q (allowed: section, toc, ledger, search, index_hint, map)", intelclient.CodeIntelArgumentInvalid, op), renderJSON, stdout, stderr)
	}
	budget, err := parseUint32Flag(append(flags.values["budget"], flags.values["budget-tokens"]...), "budget")
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	scope, err := intelclient.ResolveRepoScope(ctx, scopeDirOption, path)
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	resp := newIntelClient().Docs(ctx, scope, intelclient.DocsParams{
		Operation:    op,
		Path:         path,
		Section:      section,
		IDs:          ids,
		Query:        query,
		BudgetTokens: budget,
	})
	return renderIntelRead(resp, renderJSON, stdout, stderr)
}

func runIntelImpact(ctx context.Context, argv []string, scopeDirOption string, renderJSON bool, stdout, stderr io.Writer) int {
	flags, err := parseIntelFlags(argv,
		map[string]bool{},
		map[string]bool{"op": true, "operation": true, "targets": true, "target": true, "base": true, "checkers": true, "checker": true, "path": true, "selector": true, "budget": true, "budget-tokens": true},
	)
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	op := lastFlagValue(flags.values["operation"])
	if op == "" {
		op = lastFlagValue(flags.values["op"])
	}
	targets := append(splitCSVFlags(flags.values["targets"]), splitCSVFlags(flags.values["target"])...)
	checkers := append(splitCSVFlags(flags.values["checkers"]), splitCSVFlags(flags.values["checker"])...)
	base := lastFlagValue(flags.values["base"])
	path := lastFlagValue(flags.values["path"])
	selector := lastFlagValue(flags.values["selector"])

	if len(flags.positionals) > 0 {
		if op == "query_structured" && path == "" {
			path = flags.positionals[0]
			if len(flags.positionals) > 1 && selector == "" {
				selector = flags.positionals[1]
			}
		} else {
			targets = append(targets, splitCSVFlags(flags.positionals)...)
		}
	}
	if op == "" {
		switch {
		case selector != "" || path != "":
			op = "query_structured"
		case len(checkers) > 0:
			op = "diff_diagnostics"
		default:
			op = "preflight"
		}
	}
	switch op {
	case "preflight", "diff_diagnostics", "pr_snapshot", "query_structured":
	default:
		return renderIntelArgError(fmt.Errorf("%s: invalid impact operation %q (allowed: preflight, diff_diagnostics, pr_snapshot, query_structured)", intelclient.CodeIntelArgumentInvalid, op), renderJSON, stdout, stderr)
	}
	budget, err := parseUint32Flag(append(flags.values["budget"], flags.values["budget-tokens"]...), "budget")
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	targetHint := path
	if targetHint == "" && len(targets) > 0 {
		targetHint = targets[0]
	}
	scope, err := intelclient.ResolveRepoScope(ctx, scopeDirOption, targetHint)
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	resp := normalizeIntelImpactResponse(newIntelClient().Impact(ctx, scope, intelclient.ImpactParams{
		Operation:    op,
		Targets:      targets,
		Base:         base,
		Checkers:     checkers,
		Path:         path,
		Selector:     selector,
		BudgetTokens: budget,
	}))
	return renderIntelRead(resp, renderJSON, stdout, stderr)
}

func callIntelDiagnose(ctx context.Context, scope intelclient.RepoScope, params intelclient.DiagnoseParams) intelclient.Response {
	resp := newIntelClient().Diagnose(ctx, scope, params)
	return normalizeIntelDiagnoseResponse(resp, params)
}

func normalizeIntelDiagnoseResponse(resp intelclient.Response, params intelclient.DiagnoseParams) intelclient.Response {
	if !resp.OK || len(resp.Data) == 0 {
		return resp
	}
	var view struct {
		Source        string            `json:"source"`
		TotalFailures int               `json:"total_failures"`
		Clusters      []json.RawMessage `json:"clusters"`
		Warnings      []string          `json:"warnings"`
	}
	if err := json.Unmarshal(resp.Data, &view); err != nil {
		return resp
	}
	for _, w := range view.Warnings {
		if strings.Contains(w, "U_INTEL_UNEVALUATED") {
			resp.OK = false
			resp.Status = intelclient.StatusUnevaluated
			resp.Code = "U_INTEL_UNEVALUATED"
			if resp.Message == "" {
				resp.Message = w
			}
			return resp
		}
	}
	if view.Source != "" && params.ExitCode != nil && *params.ExitCode != 0 && view.TotalFailures == 0 && len(view.Clusters) == 0 {
		resp.OK = false
		resp.Status = intelclient.StatusUnevaluated
		resp.Code = "U_INTEL_UNEVALUATED"
		if resp.Message == "" {
			resp.Message = fmt.Sprintf("job exited with code %d but 0 failure clusters matched", *params.ExitCode)
		}
	}
	return resp
}

func normalizeIntelImpactResponse(resp intelclient.Response) intelclient.Response {
	if !resp.OK || resp.Status != intelclient.StatusOK || len(resp.Data) == 0 {
		return resp
	}
	var view struct {
		Diagnostics *struct {
			CheckersRun []string `json:"checkers_run"`
			Checkers    []struct {
				Name    string `json:"name"`
				Outcome string `json:"outcome"`
				Detail  string `json:"detail"`
			} `json:"checkers"`
		} `json:"diagnostics"`
	}
	if err := json.Unmarshal(resp.Data, &view); err != nil || view.Diagnostics == nil || len(view.Diagnostics.Checkers) == 0 {
		return resp
	}
	var badDetails []string
	var degradedDetails []string
	hasTimeout := false
	for _, c := range view.Diagnostics.Checkers {
		switch c.Outcome {
		case "timed_out":
			hasTimeout = true
			if c.Detail != "" {
				badDetails = append(badDetails, c.Detail)
			} else {
				badDetails = append(badDetails, fmt.Sprintf("checker %q timed out", c.Name))
			}
		case "failed", "unevaluated":
			if c.Detail != "" {
				badDetails = append(badDetails, c.Detail)
			} else {
				badDetails = append(badDetails, fmt.Sprintf("checker %q %s", c.Name, c.Outcome))
			}
		case "ran":
			if strings.Contains(c.Detail, "base comparison warning") || strings.Contains(c.Detail, "failed to stage merge-base") {
				degradedDetails = append(degradedDetails, c.Detail)
			}
		}
	}
	if len(badDetails) == 0 && len(degradedDetails) == 0 {
		return resp
	}
	msg := strings.Join(append(badDetails, degradedDetails...), "; ")
	if len(view.Diagnostics.CheckersRun) == 0 {
		resp.OK = false
		resp.Status = intelclient.StatusUnevaluated
		if hasTimeout {
			resp.Code = intelclient.CodeIntelTimeout
		} else {
			resp.Code = "U_INTEL_UNEVALUATED"
		}
		if resp.Message == "" {
			resp.Message = msg
		}
		return resp
	}
	resp.OK = true
	resp.Status = intelclient.StatusPartialFactsOnly
	resp.Code = "W_INTEL_PARTIAL_FACTS"
	if resp.Message == "" {
		resp.Message = msg
	}
	return resp
}

func parseIntFlag(vals []string, flagName string) (*int, error) {
	raw := lastFlagValue(vals)
	if raw == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: --%s must be an integer, got %q", intelclient.CodeIntelArgumentInvalid, flagName, raw)
	}
	return &n, nil
}

func runIntelDiagnose(ctx context.Context, argv []string, scopeDirOption string, renderJSON bool, stdout, stderr io.Writer) int {
	flags, err := parseIntelFlags(argv,
		map[string]bool{"slices": true, "include-slices": true},
		map[string]bool{"log-path": true, "job-name": true, "job": true, "exit-code": true, "terminated-by": true, "budget": true, "budget-tokens": true},
	)
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	logPath := lastFlagValue(flags.values["log-path"])
	jobName := lastFlagValue(flags.values["job-name"])
	if jobName == "" {
		jobName = lastFlagValue(flags.values["job"])
	}
	if len(flags.positionals) > 1 {
		return renderIntelArgError(fmt.Errorf("%s: intel diagnose accepts at most one positional <log-path|job-name>", intelclient.CodeIntelArgumentInvalid), renderJSON, stdout, stderr)
	}
	if len(flags.positionals) == 1 && logPath == "" && jobName == "" {
		candidate := strings.TrimSpace(flags.positionals[0])
		if resolved, ok := resolveExistingDiagnosePath(candidate, scopeDirOption); ok {
			logPath = resolved
		} else {
			jobName = candidate
		}
	}
	if logPath != "" && strings.TrimSpace(scopeDirOption) != "" && !filepath.IsAbs(logPath) && !strings.HasPrefix(strings.TrimSpace(logPath), "~") {
		if resolved, ok := resolveExistingDiagnosePath(logPath, scopeDirOption); ok {
			logPath = resolved
		}
	}
	if logPath == "" && jobName == "" {
		return renderIntelArgError(fmt.Errorf("%s: intel diagnose requires --log-path, --job-name, or a positional <log-path|job-name>", intelclient.CodeIntelArgumentInvalid), renderJSON, stdout, stderr)
	}
	exitCode, err := parseIntFlag(flags.values["exit-code"], "exit-code")
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	terminatedBy := lastFlagValue(flags.values["terminated-by"])
	// When diagnosing a confined job by name/scope, NEVER overwrite logPath with
	// StderrPath — send job_name so Rust's job resolver loads BOTH stdout and
	// stderr streams, while forwarding exit_code and terminated_by from the
	// local detach record when terminal.
	if jobName != "" && logPath == "" {
		if paths, err := daemon.PathsFromEnv(); err == nil {
			owner, _ := resolveConfineOwner(ctx, "")
			obsExit, obsTerm := lookupConfineDetachExitMeta(paths.ConfineDetachDir, jobName, owner)
			if exitCode == nil && obsExit != nil {
				exitCode = obsExit
			}
			if terminatedBy == "" && obsTerm != "" {
				terminatedBy = obsTerm
			}
		}
	}
	budget, err := parseUint32Flag(append(flags.values["budget"], flags.values["budget-tokens"]...), "budget")
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	var includeSlices *bool
	if v, ok := flags.bools["slices"]; ok {
		includeSlices = &v
	} else if v, ok := flags.bools["include-slices"]; ok {
		includeSlices = &v
	}
	scope, err := intelclient.ResolveRepoScope(ctx, scopeDirOption, logPath)
	if err != nil {
		if strings.TrimSpace(scopeDirOption) != "" {
			return renderIntelArgError(err, renderJSON, stdout, stderr)
		}
		// Log diagnosis can still work against a standalone log path outside git.
		scope = intelclient.RepoScope{}
	}
	resp := callIntelDiagnose(ctx, scope, intelclient.DiagnoseParams{
		LogPath:       logPath,
		JobName:       jobName,
		IncludeSlices: includeSlices,
		ExitCode:      exitCode,
		TerminatedBy:  terminatedBy,
		BudgetTokens:  budget,
	})
	return renderIntelRead(resp, renderJSON, stdout, stderr)
}

func resolveExistingDiagnosePath(candidate, scopeDirOption string) (string, bool) {
	trimmed := strings.TrimSpace(candidate)
	if trimmed == "" {
		return "", false
	}
	if strings.TrimSpace(scopeDirOption) == "" {
		if canonCwd, err := intelclient.CanonicalizePath(trimmed, ""); err == nil {
			if _, statErr := os.Stat(canonCwd); statErr == nil {
				return trimmed, true
			}
		}
		return "", false
	}
	// When --scope-dir is set on the CLI, prefer a file existing in the caller's
	// cwd (returning its canonical path so Client.Diagnose does not re-anchor it
	// to scope_dir), falling back to a path relative to scope_dir.
	if canonCwd, err := intelclient.CanonicalizePath(trimmed, ""); err == nil {
		if _, statErr := os.Stat(canonCwd); statErr == nil {
			return canonCwd, true
		}
	}
	if canonScope, err := intelclient.CanonicalizePath(trimmed, scopeDirOption); err == nil {
		if _, statErr := os.Stat(canonScope); statErr == nil {
			return trimmed, true
		}
	}
	return "", false
}

func lookupConfineDetachExitMeta(detachDir, jobName, preferredOwner string) (*int, string) {
	if strings.TrimSpace(detachDir) == "" || strings.TrimSpace(jobName) == "" {
		return nil, ""
	}
	if preferredOwner != "" {
		if st, err := confineDetachStatusFor(detachDir, jobName, preferredOwner); err == nil {
			var code *int
			if st.Record.Exit != nil {
				v := *st.Record.Exit
				code = &v
			}
			term := ""
			if st.Record.Status != nil {
				term = string(st.Record.Status.TerminatedBy)
			}
			if code != nil || term != "" {
				return code, term
			}
		}
	}
	entries, err := os.ReadDir(detachDir)
	if err != nil {
		return nil, ""
	}
	type recMeta struct {
		ScopeID   string `json:"scope_id"`
		Name      string `json:"name"`
		StartedAt string `json:"started_at"`
		Exit      *int   `json:"exit"`
		Status    *struct {
			TerminatedBy string `json:"terminated_by"`
		} `json:"status"`
	}
	var best *recMeta
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(detachDir, entry.Name(), "record.json"))
		if err != nil {
			continue
		}
		var rec recMeta
		if json.Unmarshal(raw, &rec) != nil {
			continue
		}
		if rec.ScopeID == jobName {
			best = &rec
			break
		}
		if rec.Name == jobName {
			if best == nil || rec.StartedAt > best.StartedAt || (rec.StartedAt == best.StartedAt && rec.ScopeID > best.ScopeID) {
				r := rec
				best = &r
			}
		}
	}
	if best == nil {
		return nil, ""
	}
	term := ""
	if best.Status != nil {
		term = strings.TrimSpace(best.Status.TerminatedBy)
	}
	return best.Exit, term
}

func runIntelScout(ctx context.Context, argv []string, scopeDirOption string, renderJSON bool, stdout, stderr io.Writer) int {
	flags, err := parseIntelFlags(argv,
		map[string]bool{},
		map[string]bool{"question": true, "scope": true, "max-tokens": true, "budget": true},
	)
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	question := lastFlagValue(flags.values["question"])
	if question == "" && len(flags.positionals) > 0 {
		question = strings.TrimSpace(strings.Join(flags.positionals, " "))
	}
	if question == "" {
		return renderIntelArgError(fmt.Errorf("%s: intel scout requires a <question>", intelclient.CodeIntelArgumentInvalid), renderJSON, stdout, stderr)
	}
	maxTokens, err := parseUint32Flag(append(flags.values["max-tokens"], flags.values["budget"]...), "max-tokens")
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	scope, err := intelclient.ResolveRepoScope(ctx, scopeDirOption, "")
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	resp := newIntelClient().Scout(ctx, scope, intelclient.ScoutParams{
		Question:  question,
		Scope:     lastFlagValue(flags.values["scope"]),
		MaxTokens: maxTokens,
	})
	return renderIntelRead(resp, renderJSON, stdout, stderr)
}

func runIntelStatus(ctx context.Context, argv []string, scopeDirOption string, renderJSON bool, stdout, stderr io.Writer) int {
	if len(argv) > 0 {
		return renderIntelArgError(fmt.Errorf("%s: intel status accepts no arguments", intelclient.CodeIntelArgumentInvalid), renderJSON, stdout, stderr)
	}
	scope, err := intelclient.ResolveRepoScope(ctx, scopeDirOption, "")
	if err != nil {
		if strings.TrimSpace(scopeDirOption) != "" {
			return renderIntelArgError(err, renderJSON, stdout, stderr)
		}
		scope = intelclient.RepoScope{}
	}
	resp := newIntelClient().Health(ctx, scope)
	return renderIntelResponse(resp, renderJSON, stdout, stderr)
}

func runIntelSync(ctx context.Context, argv []string, scopeDirOption string, renderJSON bool, stdout, stderr io.Writer) int {
	flags, err := parseIntelFlags(argv,
		map[string]bool{"force": true},
		map[string]bool{"scip": true},
	)
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	if len(flags.positionals) > 0 {
		return renderIntelArgError(fmt.Errorf("%s: unexpected positional arguments %v", intelclient.CodeIntelArgumentInvalid, flags.positionals), renderJSON, stdout, stderr)
	}
	scope, err := intelclient.ResolveRepoScope(ctx, scopeDirOption, "")
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	resp := newIntelClient().Sync(ctx, scope, intelclient.SyncParams{
		Force:    flags.bools["force"],
		SCIPPath: lastFlagValue(flags.values["scip"]),
	})
	return renderIntelResponse(resp, renderJSON, stdout, stderr)
}

func runIntelEmbed(ctx context.Context, argv []string, scopeDirOption string, renderJSON bool, stdout, stderr io.Writer) int {
	flags, err := parseIntelFlags(argv,
		map[string]bool{"force": true},
		map[string]bool{"scope": true, "batch-size": true},
	)
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	if len(flags.positionals) > 0 {
		return renderIntelArgError(fmt.Errorf("%s: unexpected positional arguments %v", intelclient.CodeIntelArgumentInvalid, flags.positionals), renderJSON, stdout, stderr)
	}
	embedScope := strings.ToLower(lastFlagValue(flags.values["scope"]))
	switch embedScope {
	case "", "docs", "code", "all":
	default:
		return renderIntelArgError(fmt.Errorf("%s: invalid embed scope %q (allowed: docs, code, all)", intelclient.CodeIntelArgumentInvalid, embedScope), renderJSON, stdout, stderr)
	}
	batchSize, err := parseUint32Flag(flags.values["batch-size"], "batch-size")
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	scope, err := intelclient.ResolveRepoScope(ctx, scopeDirOption, "")
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	resp := newIntelClient().Embed(ctx, scope, intelclient.EmbedParams{
		Scope:     embedScope,
		Force:     flags.bools["force"],
		BatchSize: batchSize,
	})
	return renderIntelResponse(resp, renderJSON, stdout, stderr)
}

func runIntelMetrics(ctx context.Context, argv []string, scopeDirOption string, renderJSON bool, stdout, stderr io.Writer) int {
	flags, err := parseIntelFlags(argv,
		map[string]bool{},
		map[string]bool{"since-hours": true},
	)
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	if len(flags.positionals) > 0 {
		return renderIntelArgError(fmt.Errorf("%s: unexpected positional arguments %v", intelclient.CodeIntelArgumentInvalid, flags.positionals), renderJSON, stdout, stderr)
	}
	sinceHours, err := parseUint64Flag(flags.values["since-hours"], "since-hours")
	if err != nil {
		return renderIntelArgError(err, renderJSON, stdout, stderr)
	}
	scope, err := intelclient.ResolveRepoScope(ctx, scopeDirOption, "")
	if err != nil {
		if strings.TrimSpace(scopeDirOption) != "" {
			return renderIntelArgError(err, renderJSON, stdout, stderr)
		}
		scope = intelclient.RepoScope{}
	}
	resp := newIntelClient().Metrics(ctx, scope, intelclient.MetricsParams{
		SinceHours: sinceHours,
	})
	return renderIntelResponse(resp, renderJSON, stdout, stderr)
}

func runIntelDoctor(ctx context.Context, argv []string, scopeDirOption string, renderJSON bool, stdout, stderr io.Writer) int {
	if len(argv) > 0 {
		return renderIntelArgError(fmt.Errorf("%s: intel doctor accepts no arguments", intelclient.CodeIntelArgumentInvalid), renderJSON, stdout, stderr)
	}
	scope, err := intelclient.ResolveRepoScope(ctx, scopeDirOption, "")
	if err != nil {
		if strings.TrimSpace(scopeDirOption) != "" {
			return renderIntelArgError(err, renderJSON, stdout, stderr)
		}
		scope = intelclient.RepoScope{}
	}
	resp := newIntelClient().Doctor(ctx, scope)
	return renderIntelDoctorResponse(resp, renderJSON, stdout, stderr)
}

// normalizeIntelDoctorResponse derives the verdict from the checks. A check passes only with a
// status that is listed as passing here, so a status added later is not a pass by default. The
// `project:` checks report the other registered projects and decide nothing. covers: AIRA-426
func normalizeIntelDoctorResponse(resp intelclient.Response) intelclient.Response {
	if !resp.OK {
		return resp
	}
	var doc intelclient.DoctorResult
	if err := json.Unmarshal(resp.Data, &doc); err != nil || len(doc.Checks) == 0 {
		return failIntelDoctor(resp, intelclient.StatusUnevaluated, intelclient.CodeIntelUnevaluated, "doctor returned no readable checks")
	}
	var failed, unknown []string
	for _, chk := range doc.Checks {
		if strings.HasPrefix(chk.Name, "project:") {
			continue
		}
		label := strings.TrimSuffix(chk.Name+": "+strings.TrimSpace(chk.Detail), ": ")
		switch chk.Status {
		case "ok", "ready":
		case "missing", "not_configured": // nothing there to check
		case "building": // the first build is running
		case "warning": // the index is usable, its last sync failed
		case "error", "unreachable":
			failed = append(failed, label)
		default:
			unknown = append(unknown, fmt.Sprintf("%s (status %q)", label, chk.Status))
		}
	}
	switch {
	case len(failed) > 0:
		return failIntelDoctor(resp, intelclient.StatusError, intelclient.CodeIntelDoctorFailed,
			fmt.Sprintf("%d doctor check(s) failed: %s", len(failed), strings.Join(failed, "; ")))
	case len(unknown) > 0:
		return failIntelDoctor(resp, intelclient.StatusUnevaluated, intelclient.CodeIntelUnevaluated,
			fmt.Sprintf("%d doctor check(s) have a status this aira does not know: %s", len(unknown), strings.Join(unknown, "; ")))
	}
	return resp
}

func failIntelDoctor(resp intelclient.Response, status, code, message string) intelclient.Response {
	resp.OK, resp.Status, resp.Code, resp.Message = false, status, code, message
	return resp
}

func renderIntelDoctorResponse(resp intelclient.Response, renderJSON bool, stdout, stderr io.Writer) int {
	resp = normalizeIntelDoctorResponse(resp)
	if renderJSON {
		return renderIntelResponse(resp, true, stdout, stderr)
	}
	exit := intelResponseExit(resp)
	var head strings.Builder
	head.WriteString("intel doctor: status=" + resp.Status)
	if resp.Code != "" {
		head.WriteString(" code=" + resp.Code)
	}
	head.WriteString(fmt.Sprintf(" elapsed=%dms", resp.ElapsedMS))
	_, _ = fmt.Fprintln(stdout, head.String())
	if resp.Message != "" {
		if resp.OK {
			_, _ = fmt.Fprintln(stdout, resp.Message)
		} else {
			_, _ = fmt.Fprintln(stderr, resp.Message)
		}
	}
	if len(resp.Data) == 0 || string(resp.Data) == "null" {
		return exit
	}
	var doc intelclient.DoctorResult
	if err := json.Unmarshal(resp.Data, &doc); err == nil && (doc.DaemonPID > 0 || doc.Version != "" || doc.SocketPath != "" || len(doc.Checks) > 0) {
		var meta []string
		if doc.DaemonPID > 0 {
			meta = append(meta, fmt.Sprintf("pid=%d", doc.DaemonPID))
		}
		if doc.Version != "" {
			meta = append(meta, "version="+doc.Version)
		}
		if doc.SocketPath != "" {
			meta = append(meta, "socket="+doc.SocketPath)
		}
		if len(meta) > 0 {
			_, _ = fmt.Fprintln(stdout, "daemon: "+strings.Join(meta, " "))
		}
		for _, chk := range doc.Checks {
			status := chk.Status
			if status == "" {
				status = "unknown"
			}
			_, _ = fmt.Fprintf(stdout, "  [%s] %s: %s\n", status, chk.Name, chk.Detail)
		}
		return exit
	}
	var pretty any
	if json.Unmarshal(resp.Data, &pretty) == nil {
		if encoded, err := json.MarshalIndent(pretty, "", "  "); err == nil {
			_, _ = stdout.Write(append(encoded, '\n'))
		}
	}
	return exit
}
