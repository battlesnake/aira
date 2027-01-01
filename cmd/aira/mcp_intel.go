package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"aira/internal/intelclient"
)

var intelBudgetDescription = fmt.Sprintf("Size limit of the reply in tokens of 4 bytes (default %d, maximum %d); a cut reply has truncated: true",
	intelclient.DefaultBudgetTokens, intelclient.MaxBudgetTokens)

// registerIntelMCPTools adds the 5 read-only anticipatory code/repo
// intelligence MCP tools to server. Every tool carries ReadOnlyHint: true and
// declares the optional per-call `scope_dir` override (AIRA-82).
func registerIntelMCPTools(server *mcpServer) {
	bindings := []mcpToolBinding{
		makeIntelToolBinding(
			intelclient.ToolInspect,
			"Explain a symbol or file (doc comment, definition, implementors, where it is used, tests), list the uses of a name (matched by import and name, no compiler), find names and strings, and outline a file or directory in the caller's worktree. Up to 16 targets in one call.",
			mcpInputSchema{
				Type: "object",
				Properties: map[string]mcpProperty{
					"target":         {Type: "string", Description: "File, symbol name, an id from an outline (path::Type.name), or path:line and path:start-end, or a directory. For find: a regular expression over symbol names (part of a name is enough), or a string in quotes"},
					"targets":        {Type: "array", Items: map[string]string{"type": "string"}, Description: "Batch of up to 16 relative or absolute file paths, or symbol names to inspect in one call"},
					"operation":      {Type: "string", Enum: intelclient.InspectOperations, Description: "explain (default: doc, definition, implementors, uses, tests), refs (uses matched by import and name as path:line kind and source, then the other places with the name; each match on an enum and whether it has a wildcard arm), tests (the tests that call it, directly or by one helper, matched by import and name), symbol (the source), outline (the symbols of a file, or the files of a directory, with their docs), or find (symbols by name; quoted strings in source, such as keys)"},
					"names":          {Type: "array", Items: map[string]string{"type": "string"}, Description: "Symbol names to fetch when operation is symbol"},
					"kinds":          {Type: "array", Items: map[string]string{"type": "string"}, Description: "find: only these kinds of symbols, e.g. function, method, struct, class, const"},
					"path":           {Type: "string", Description: "find: only in this file, directory or glob"},
					"include_slices": {Type: "boolean", Description: "Include bounded source slices in output"},
					"budget_tokens":  {Type: "integer", Description: intelBudgetDescription},
					scopeDirArgument: {Type: "string", Description: scopeDirDescription},
				},
			},
			handleMCPInspect,
		),
		makeIntelToolBinding(
			intelclient.ToolDocs,
			"Read Markdown sections or ToC deterministically, query entry-v1 ledger IDs with citations/history, search docs, get index hints with retired warnings, or fetch a compact repo structural map.",
			mcpInputSchema{
				Type: "object",
				Properties: map[string]mcpProperty{
					"operation":      {Type: "string", Enum: []string{"section", "toc", "ledger", "search", "index_hint", "map"}, Description: "Operation: section, toc, ledger, search, index_hint, or map (compact cold-start repo structural overview)"},
					"path":           {Type: "string", Description: "Relative Markdown document path"},
					"section":        {Type: "string", Description: "Section selector (§N.M, #anchor, or heading match)"},
					"ids":            {Type: "array", Items: map[string]string{"type": "string"}, Description: "Ledger entry IDs (e.g. VR-207)"},
					"query":          {Type: "string", Description: "Search query string"},
					"budget_tokens":  {Type: "integer", Description: intelBudgetDescription},
					scopeDirArgument: {Type: "string", Description: scopeDirDescription},
				},
				Required: []string{"operation"},
			},
			handleMCPDocs,
		),
		makeIntelToolBinding(
			intelclient.ToolImpact,
			"Compute transitive blast radius and test targets (preflight), new-only base-vs-head lint/type diagnostics (diff_diagnostics), PR/conflict snapshot, or structured TOML/JSON/JSONL queries.",
			mcpInputSchema{
				Type: "object",
				Properties: map[string]mcpProperty{
					"operation":      {Type: "string", Enum: []string{"preflight", "diff_diagnostics", "pr_snapshot", "query_structured"}, Description: "Operation: preflight, diff_diagnostics, pr_snapshot, or query_structured"},
					"targets":        {Type: "array", Items: map[string]string{"type": "string"}, Description: "Target file paths or symbols"},
					"base":           {Type: "string", Description: "Base git ref or commit SHA (defaults to merge-base)"},
					"checkers":       {Type: "array", Items: map[string]string{"type": "string"}, Description: "Configured checker names for diff_diagnostics (e.g. ruff, pyright)"},
					"path":           {Type: "string", Description: "Structured file path (TOML/JSON/JSONL) for query_structured"},
					"selector":       {Type: "string", Description: "Key/table/filter selector for query_structured"},
					"budget_tokens":  {Type: "integer", Description: intelBudgetDescription},
					scopeDirArgument: {Type: "string", Description: scopeDirDescription},
				},
				Required: []string{"operation"},
			},
			handleMCPImpact,
		),
		makeIntelToolBinding(
			intelclient.ToolDiagnose,
			"Diagnose a failure log file, gate directory, or `aira confine` job handle: deduplicated failure clusters, worktree source slices for test and production callee, and rerun command.",
			mcpInputSchema{
				Type: "object",
				Properties: map[string]mcpProperty{
					"log_path":       {Type: "string", Description: "Path to a failure log file or gate output directory"},
					"job_name":       {Type: "string", Description: "`aira confine` job name or scope ID"},
					"include_slices": {Type: "boolean", Description: "Include source slices around failing test and production callee"},
					"exit_code":      {Type: "integer", Description: "Optional observed subprocess exit code so failed jobs with 0 matched failures report unevaluated"},
					"terminated_by":  {Type: "string", Description: "Optional confine termination reason (e.g. oom, sigkill, timeout)"},
					"budget_tokens":  {Type: "integer", Description: intelBudgetDescription},
					scopeDirArgument: {Type: "string", Description: scopeDirDescription},
				},
			},
			handleMCPDiagnose,
		),
		makeIntelToolBinding(
			intelclient.ToolScout,
			"Run hybrid retrieval and mechanically verified codebase orientation brief; degrades fail-closed to partial_facts_only with explicit gaps when GPU/LLM is unavailable.",
			mcpInputSchema{
				Type: "object",
				Properties: map[string]mcpProperty{
					"question":       {Type: "string", Description: "Natural-language question about the codebase or architecture"},
					"scope":          {Type: "string", Description: "Optional subtree or unit scope filter"},
					"max_tokens":     {Type: "integer", Description: "Size limit of the brief in tokens (default 600)"},
					scopeDirArgument: {Type: "string", Description: scopeDirDescription},
				},
				Required: []string{"question"},
			},
			handleMCPScout,
		),
	}

	for _, b := range bindings {
		server.tools = append(server.tools, b.tool)
		server.byName[b.tool.Name] = b
	}
	sort.Slice(server.tools, func(i, j int) bool { return server.tools[i].Name < server.tools[j].Name })
}

type intelMCPHandler func(ctx context.Context, values map[string]json.RawMessage, scopeDir string) (intelclient.Response, error)

// intelAdmissionNote says whether a tool's calls wait for admission. covers: AIRA-439
func intelAdmissionNote(name string) string {
	if name == intelclient.ToolImpact {
		return " Only diff_diagnostics queues: it runs checkers under `aira confine` and can block for up to 5 minutes."
	}
	return " Never waits for `aira confine` admission."
}

func makeIntelToolBinding(name, description string, schema mcpInputSchema, handler intelMCPHandler) mcpToolBinding {
	return mcpToolBinding{
		tool: mcpTool{
			Name:        name,
			Description: description + intelAdmissionNote(name),
			InputSchema: schema,
			Annotations: mcpToolAnnotations{
				ReadOnlyHint:    true,
				DestructiveHint: false,
			},
		},
		acceptsScopeDir: true,
		intelHandler:    handler,
	}
}

func validateIntelMCPArguments(schema mcpInputSchema, values map[string]json.RawMessage) (string, error) {
	scopeDir := ""
	if raw, present := values[scopeDirArgument]; present {
		if err := json.Unmarshal(raw, &scopeDir); err != nil {
			return "", fmt.Errorf("E_ARGUMENT_INVALID: argument %q must be a string", scopeDirArgument)
		}
		if strings.TrimSpace(scopeDir) == "" {
			return "", fmt.Errorf("E_ARGUMENT_INVALID: argument %q must not be empty", scopeDirArgument)
		}
		if !filepath.IsAbs(strings.TrimSpace(scopeDir)) {
			return "", fmt.Errorf("E_ARGUMENT_INVALID: argument %q must be an absolute path; an MCP call has no working directory of its own to resolve %q against", scopeDirArgument, scopeDir)
		}
	}
	for name := range values {
		if _, ok := schema.Properties[name]; !ok {
			return "", fmt.Errorf("E_ARGUMENT_INVALID: unknown argument %q", name)
		}
	}
	for _, req := range schema.Required {
		raw, present := values[req]
		if !present || string(raw) == "null" {
			return "", fmt.Errorf("E_ARGUMENT_INVALID: argument %q is required", req)
		}
	}
	return scopeDir, nil
}

func decodeOptString(values map[string]json.RawMessage, name string) (string, error) {
	raw, ok := values[name]
	if !ok {
		return "", nil
	}
	if string(raw) == "null" {
		return "", fmt.Errorf("E_ARGUMENT_INVALID: argument %q cannot be null", name)
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("E_ARGUMENT_INVALID: argument %q must be a string", name)
	}
	return v, nil
}

func decodeOptBool(values map[string]json.RawMessage, name string) (*bool, error) {
	raw, ok := values[name]
	if !ok {
		return nil, nil
	}
	if string(raw) == "null" {
		return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q cannot be null", name)
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q must be a boolean", name)
	}
	return &v, nil
}

func decodeOptStringList(values map[string]json.RawMessage, name string) ([]string, error) {
	raw, ok := values[name]
	if !ok {
		return nil, nil
	}
	if string(raw) == "null" {
		return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q cannot be null", name)
	}
	var v []string
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q must be an array of strings", name)
	}
	return v, nil
}

func decodeOptUint32(values map[string]json.RawMessage, name string) (*uint32, error) {
	raw, ok := values[name]
	if !ok {
		return nil, nil
	}
	if string(raw) == "null" {
		return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q cannot be null", name)
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil || n <= 0 || n > int64(^uint32(0)) {
		return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q must be a positive integer", name)
	}
	v := uint32(n)
	return &v, nil
}

func decodeOptInt(values map[string]json.RawMessage, name string) (*int, error) {
	raw, ok := values[name]
	if !ok {
		return nil, nil
	}
	if string(raw) == "null" {
		return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q cannot be null", name)
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q must be an integer", name)
	}
	return &n, nil
}

func checkEnumValue(name, val string, allowed []string) error {
	for _, a := range allowed {
		if val == a {
			return nil
		}
	}
	return fmt.Errorf("E_ARGUMENT_INVALID: argument %q value %q is invalid (allowed: %s)", name, val, strings.Join(allowed, ", "))
}

func intelMCPResponse(id any, resp intelclient.Response) mcpResponse {
	var encoded bytes.Buffer
	_ = writeIntelJSON(&encoded, resp, "")
	text := bytes.TrimSpace(encoded.Bytes())
	result := map[string]any{
		"isError":           !resp.OK,
		"structuredContent": json.RawMessage(text),
		"content":           []map[string]string{{"type": "text", "text": string(text)}},
	}
	return resultResponse(id, result)
}

func resolveMCPIntelScope(ctx context.Context, scopeDir, targetHint string, allowOutsideGit bool) (intelclient.RepoScope, *intelclient.Response) {
	scope, err := intelclient.ResolveRepoScope(ctx, scopeDir, targetHint)
	if err != nil {
		if allowOutsideGit && strings.TrimSpace(scopeDir) == "" {
			return intelclient.RepoScope{}, nil
		}
		return intelclient.RepoScope{}, &intelclient.Response{
			ProtocolVersion: intelclient.ProtocolVersion,
			OK:              false,
			Status:          intelclient.StatusError,
			Code:            "E_NOT_PROJECT",
			Message:         err.Error(),
		}
	}
	return scope, nil
}

func handleMCPInspect(ctx context.Context, values map[string]json.RawMessage, scopeDir string) (intelclient.Response, error) {
	target, err := decodeOptString(values, "target")
	if err != nil {
		return intelclient.Response{}, err
	}
	target = strings.TrimSpace(target)
	rawTargets, err := decodeOptStringList(values, "targets")
	if err != nil {
		return intelclient.Response{}, err
	}
	var targets []string
	for _, item := range rawTargets {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			return intelclient.Response{}, fmt.Errorf("E_ARGUMENT_INVALID: argument %q must not contain empty items", "targets")
		}
		targets = append(targets, trimmed)
	}
	if target == "" && len(targets) == 0 {
		return intelclient.Response{}, fmt.Errorf("E_ARGUMENT_INVALID: aira_inspect requires either target or non-empty targets")
	}
	totalTargets := len(targets)
	if target != "" {
		totalTargets++
	}
	if totalTargets > intelclient.MaxInspectBatch {
		return intelclient.Response{}, fmt.Errorf("E_ARGUMENT_INVALID: aira_inspect supports at most %d targets, got %d", intelclient.MaxInspectBatch, totalTargets)
	}
	op, err := decodeOptString(values, "operation")
	if err != nil {
		return intelclient.Response{}, err
	}
	names, err := decodeOptStringList(values, "names")
	if err != nil {
		return intelclient.Response{}, err
	}
	op = intelclient.InspectOperation(op, names)
	if err := checkEnumValue("operation", op, intelclient.InspectOperations); err != nil {
		return intelclient.Response{}, err
	}
	kinds, err := decodeOptStringList(values, "kinds")
	if err != nil {
		return intelclient.Response{}, err
	}
	path, err := decodeOptString(values, "path")
	if err != nil {
		return intelclient.Response{}, err
	}
	includeSlices, err := decodeOptBool(values, "include_slices")
	if err != nil {
		return intelclient.Response{}, err
	}
	budget, err := decodeOptUint32(values, "budget_tokens")
	if err != nil {
		return intelclient.Response{}, err
	}
	hint := target
	if op == "find" {
		hint = path
	} else if hint == "" && len(targets) > 0 {
		hint = targets[0]
	}
	scope, errResp := resolveMCPIntelScope(ctx, scopeDir, hint, false)
	if errResp != nil {
		return *errResp, nil
	}
	return newIntelClient().Inspect(ctx, scope, intelclient.InspectParams{
		Target:        target,
		Targets:       targets,
		Operation:     op,
		Names:         names,
		Kinds:         kinds,
		Path:          strings.TrimSpace(path),
		IncludeSlices: includeSlices,
		AsText:        true,
		BudgetTokens:  budget,
	}), nil
}

func handleMCPDocs(ctx context.Context, values map[string]json.RawMessage, scopeDir string) (intelclient.Response, error) {
	op, err := decodeOptString(values, "operation")
	if err != nil {
		return intelclient.Response{}, err
	}
	if err := checkEnumValue("operation", op, []string{"section", "toc", "ledger", "search", "index_hint", "map"}); err != nil {
		return intelclient.Response{}, err
	}
	path, err := decodeOptString(values, "path")
	if err != nil {
		return intelclient.Response{}, err
	}
	section, err := decodeOptString(values, "section")
	if err != nil {
		return intelclient.Response{}, err
	}
	ids, err := decodeOptStringList(values, "ids")
	if err != nil {
		return intelclient.Response{}, err
	}
	query, err := decodeOptString(values, "query")
	if err != nil {
		return intelclient.Response{}, err
	}
	budget, err := decodeOptUint32(values, "budget_tokens")
	if err != nil {
		return intelclient.Response{}, err
	}
	scope, errResp := resolveMCPIntelScope(ctx, scopeDir, path, false)
	if errResp != nil {
		return *errResp, nil
	}
	return newIntelClient().Docs(ctx, scope, intelclient.DocsParams{
		Operation:    op,
		Path:         path,
		Section:      section,
		IDs:          ids,
		Query:        query,
		BudgetTokens: budget,
	}), nil
}

func handleMCPImpact(ctx context.Context, values map[string]json.RawMessage, scopeDir string) (intelclient.Response, error) {
	op, err := decodeOptString(values, "operation")
	if err != nil {
		return intelclient.Response{}, err
	}
	if err := checkEnumValue("operation", op, []string{"preflight", "diff_diagnostics", "pr_snapshot", "query_structured"}); err != nil {
		return intelclient.Response{}, err
	}
	targets, err := decodeOptStringList(values, "targets")
	if err != nil {
		return intelclient.Response{}, err
	}
	base, err := decodeOptString(values, "base")
	if err != nil {
		return intelclient.Response{}, err
	}
	checkers, err := decodeOptStringList(values, "checkers")
	if err != nil {
		return intelclient.Response{}, err
	}
	path, err := decodeOptString(values, "path")
	if err != nil {
		return intelclient.Response{}, err
	}
	selector, err := decodeOptString(values, "selector")
	if err != nil {
		return intelclient.Response{}, err
	}
	budget, err := decodeOptUint32(values, "budget_tokens")
	if err != nil {
		return intelclient.Response{}, err
	}
	hint := path
	if hint == "" && len(targets) > 0 {
		hint = targets[0]
	}
	scope, errResp := resolveMCPIntelScope(ctx, scopeDir, hint, false)
	if errResp != nil {
		return *errResp, nil
	}
	return normalizeIntelImpactResponse(newIntelClient().Impact(ctx, scope, intelclient.ImpactParams{
		Operation:    op,
		Targets:      targets,
		Base:         base,
		Checkers:     checkers,
		Path:         path,
		Selector:     selector,
		BudgetTokens: budget,
	})), nil
}

func handleMCPDiagnose(ctx context.Context, values map[string]json.RawMessage, scopeDir string) (intelclient.Response, error) {
	logPath, err := decodeOptString(values, "log_path")
	if err != nil {
		return intelclient.Response{}, err
	}
	jobName, err := decodeOptString(values, "job_name")
	if err != nil {
		return intelclient.Response{}, err
	}
	if strings.TrimSpace(logPath) == "" && strings.TrimSpace(jobName) == "" {
		return intelclient.Response{}, fmt.Errorf("E_ARGUMENT_INVALID: aira_diagnose requires at least one of log_path or job_name")
	}
	includeSlices, err := decodeOptBool(values, "include_slices")
	if err != nil {
		return intelclient.Response{}, err
	}
	exitCode, err := decodeOptInt(values, "exit_code")
	if err != nil {
		return intelclient.Response{}, err
	}
	terminatedBy, err := decodeOptString(values, "terminated_by")
	if err != nil {
		return intelclient.Response{}, err
	}
	budget, err := decodeOptUint32(values, "budget_tokens")
	if err != nil {
		return intelclient.Response{}, err
	}
	scope, errResp := resolveMCPIntelScope(ctx, scopeDir, logPath, true)
	if errResp != nil {
		return *errResp, nil
	}
	return callIntelDiagnose(ctx, scope, intelclient.DiagnoseParams{
		LogPath:       logPath,
		JobName:       jobName,
		IncludeSlices: includeSlices,
		ExitCode:      exitCode,
		TerminatedBy:  terminatedBy,
		BudgetTokens:  budget,
	}), nil
}

func handleMCPScout(ctx context.Context, values map[string]json.RawMessage, scopeDir string) (intelclient.Response, error) {
	question, err := decodeOptString(values, "question")
	if err != nil {
		return intelclient.Response{}, err
	}
	if strings.TrimSpace(question) == "" {
		return intelclient.Response{}, fmt.Errorf("E_ARGUMENT_INVALID: argument %q must not be empty", "question")
	}
	scopeFilter, err := decodeOptString(values, "scope")
	if err != nil {
		return intelclient.Response{}, err
	}
	maxTokens, err := decodeOptUint32(values, "max_tokens")
	if err != nil {
		return intelclient.Response{}, err
	}
	scope, errResp := resolveMCPIntelScope(ctx, scopeDir, "", false)
	if errResp != nil {
		return *errResp, nil
	}
	return newIntelClient().Scout(ctx, scope, intelclient.ScoutParams{
		Question:  question,
		Scope:     scopeFilter,
		MaxTokens: maxTokens,
	}), nil
}
