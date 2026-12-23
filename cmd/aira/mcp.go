package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"aira/internal/buildid"
	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/runner"
	"aira/internal/store"
)

// mcpServerInstructions is returned as the MCP `initialize` result's optional
// top-level `instructions` string, so it reaches every connected agent's
// context, including agent types that never call an aira tool. It carries only
// the rules that protect other sessions and must hold without a help lookup
// (AIRA-249, cut to these by owner decision 2026-12-12, AIRA-387; rule 4
// scoped to schema 1 vs schema 2 in AIRA-397), then names
// the guide topics that print everything else on demand. A test caps it at
// 1,536 bytes.
// covers: AIRA-397
var mcpServerInstructions = "AIRA rules for every agent here:\n\n" +
	"1. Run memory-heavy commands (builds, tests, data loads) as `aira confine --name <unique> -- <cmd>`: it is capped in its own scope (an escaped process is not: heed `" + runner.ConfineWarningPrefix + "`). This MCP server has no tool that launches a confined job. `docker run` containers are never contained (`sh -c`, compose, sudo and global-flag forms get no warning): use `aira confine -- podman run`.\n" +
	"2. SIGINT or SIGTERM to a job's supervisor kills its whole tree (no graceful shutdown). Name every job and stop it with `aira confine --kill <name>` or the `aira_confine_kill` tool (name, supervisor PID or scope id; ownership-checked, kills only that job's scope), not kill, pkill or killall. Plain kill only for a process not run under aira confine (save its PID at start). Never stop or restart `aira.slice`.\n" +
	"3. Read `confine:` stderr lines: `terminated-by=" + runner.ConfineTerminatedOOM + "` is a memory kill, not a test result; do what its advisory line says (re-run, raise your pin, or `aira confine --budget`). By default omit `--memory-reserve`; leave `--priority` unset.\n" +
	"4. Schema-1 project: start only tickets `aira ready` reports `ready:true`; backlog with `aira create <title> --hold`; clear a hold only on the owner's word. Schema 2: no readiness claim; follow project rules.\n" +
	"5. `unevaluated` (not established) is not a pass, not zero.\n\n" +
	"`aira skill guide <topic>`. Topics: " + strings.Join(core.GuideTopicNames(), ", ") + "."

type mcpProvider func(context.Context, core.Request) (*core.Core, func(), error)

type mcpServer struct {
	provider mcpProvider
	// dispatch takes the decoded request plus the call's own scope-directory
	// override (empty = the face process's working directory), which is a face
	// concern and deliberately never part of core.Request (AIRA-82).
	dispatch  func(context.Context, core.Request, string) core.Response
	tools     []mcpTool
	toolsJSON json.RawMessage
	byName    map[string]mcpToolBinding
}

type mcpTool struct {
	Name        string             `json:"name"`
	Description string             `json:"description"`
	InputSchema any                `json:"inputSchema"`
	Annotations mcpToolAnnotations `json:"annotations"`
}

type mcpToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
}

type mcpToolBinding struct {
	tool        mcpTool
	byOperation map[string]mcpOperation
	// defaultOperation is the operation a call without an `operation`
	// argument runs; empty means the argument is required whenever the tool
	// has more than one operation. Only aira_rant sets it (capture).
	defaultOperation string
	// acceptsScopeDir mirrors what the schema advertises: a project-less tool
	// neither declares nor accepts the per-call scope override (AIRA-82).
	acceptsScopeDir bool
	// intelHandler handles the 5 read-only code/repo intelligence tools routed
	// to the companion `aira-intel` Unix-socket daemon.
	intelHandler intelMCPHandler
	// msgHandler handles the single folded projectless `aira_msg` board tool.
	msgHandler msgMCPHandler
}

type mcpOperation struct {
	descriptor   core.DispatchDescriptor
	operation    string
	declaredArgs []core.ArgSpec
}

type mcpInputSchema struct {
	Type       string                 `json:"type"`
	Properties map[string]mcpProperty `json:"properties"`
	Required   []string               `json:"required,omitempty"`
}

type mcpProperty struct {
	Type        string   `json:"type"`
	Items       any      `json:"items,omitempty"`
	Enum        []string `json:"enum,omitempty"`
	Description string   `json:"description,omitempty"`
	MaxLength   int      `json:"maxLength,omitempty"`
}

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type mcpResponse struct {
	JSONRPC    string          `json:"jsonrpc"`
	ID         any             `json:"id"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      *mcpRPCError    `json:"error,omitempty"`
	afterWrite func(bool) error
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func newMCPServer(provider mcpProvider) *mcpServer {
	descriptors := core.DispatchDescriptors()
	grouped := map[string][]core.DispatchDescriptor{}
	for _, descriptor := range descriptors {
		if !descriptor.Include {
			continue
		}
		if descriptor.MCPTool != "" {
			grouped[descriptor.MCPTool] = append(grouped[descriptor.MCPTool], descriptor)
		}
	}
	toolNames := make([]string, 0, len(grouped))
	for name := range grouped {
		toolNames = append(toolNames, name)
	}
	sort.Strings(toolNames)
	server := &mcpServer{provider: provider, byName: make(map[string]mcpToolBinding, len(toolNames))}
	for _, name := range toolNames {
		binding := makeToolBinding(name, grouped[name])
		server.tools = append(server.tools, binding.tool)
		server.byName[name] = binding
	}
	registerIntelMCPTools(server)
	registerMsgMCPTool(server)
	server.toolsJSON, _ = json.Marshal(map[string]any{"tools": server.tools})
	return server
}

func makeToolBinding(name string, descriptors []core.DispatchDescriptor) mcpToolBinding {
	sort.Slice(descriptors, func(i, j int) bool { return descriptors[i].Name < descriptors[j].Name })
	operations := map[string]mcpOperation{}
	allArgs := map[string]core.ArgSpec{}
	multiple := len(descriptors) > 1
	for _, descriptor := range descriptors {
		operation := descriptor.MCPOperation
		for _, arg := range descriptor.Args {
			if arg.Name == "subverb" {
				if descriptor.Name == "rant" {
					continue
				}
				if operation == "" || operation == "subverb" {
					for _, value := range arg.Enum {
						operations[value] = makeMCPOperation(descriptor, value)
					}
				}
				multiple = true
				continue
			}
			if descriptor.Name == "link" && arg.Name == "list" {
				continue
			}
			allArgs[arg.Name] = arg
		}
		if operation != "" && operation != "subverb" {
			operations[operation] = makeMCPOperation(descriptor, operation)
		}
	}
	// aira_rant keeps capture zero-ceremony: a call without `operation` is a
	// capture under the approved advertisement. The one other operation it
	// exposes is the read-only ls listing (AIRA-327); get, review and redact
	// stay CLI-only.
	defaultOperation := ""
	if len(descriptors) == 1 && descriptors[0].Name == "rant" {
		capture := makeMCPOperation(descriptors[0], "capture")
		list := makeMCPOperation(descriptors[0], "ls")
		operations = map[string]mcpOperation{"capture": capture, "ls": list}
		allArgs = map[string]core.ArgSpec{}
		for _, operation := range []mcpOperation{capture, list} {
			for _, arg := range operation.declaredArgs {
				allArgs[arg.Name] = arg
			}
		}
		defaultOperation = "capture"
	}
	// `link ls <id>` is the third operation of the grouped link tool.
	if link, ok := descriptorNamed(descriptors, "link"); ok {
		if _, exists := operations["list"]; !exists {
			operations["list"] = makeMCPOperation(link, "list")
		}
	}
	if !multiple && len(operations) == 0 {
		operations[""] = makeMCPOperation(descriptors[0], "")
	}
	// A grouped descriptor with one operation needs no operation discriminator
	// in the wire schema. Address that sole operation through the empty key while
	// retaining its declared operation value for request construction.
	if len(operations) == 1 {
		for key, operation := range operations {
			if key != "" {
				delete(operations, key)
				operations[""] = operation
			}
		}
	}
	if len(operations) > 1 {
		allArgs["operation"] = core.ArgSpec{Name: "operation", Kind: core.ArgKindString, Required: true, Enum: sortedOperationNames(operations), Description: "Operation"}
		if defaultOperation != "" {
			allArgs["operation"] = core.ArgSpec{Name: "operation", Kind: core.ArgKindString, Enum: sortedOperationNames(operations), Description: "Operation; omit it to capture. ls lists one page of this project's rants (default: unreviewed, oldest first, 50 compact rows) with total, truncated and next_since"}
		}
	}
	propertyNames := make([]string, 0, len(allArgs))
	for arg := range allArgs {
		propertyNames = append(propertyNames, arg)
	}
	sort.Strings(propertyNames)
	properties := make(map[string]mcpProperty, len(propertyNames))
	for _, argName := range propertyNames {
		arg := allArgs[argName]
		property := mcpProperty{Enum: append([]string(nil), arg.Enum...), Description: arg.Description}
		switch arg.Kind {
		case core.ArgKindBool:
			property.Type = "boolean"
		case core.ArgKindStringList:
			property.Type = "array"
			property.Items = map[string]string{"type": "string"}
		default:
			property.Type = "string"
		}
		properties[arg.Name] = property
	}
	// The scope override is a FACE argument, not a dispatch-table one: it names
	// the directory this call's project/worktree is discovered from, which the
	// core never sees. It is injected here rather than declared in core so it
	// cannot reach a core.Request and break CLI/MCP request parity (AIRA-82).
	acceptsScopeDir := toolAcceptsScopeDir(name)
	if acceptsScopeDir {
		properties[scopeDirArgument] = mcpProperty{Type: "string", Description: scopeDirDescription}
	}
	schema := mcpInputSchema{Type: "object", Properties: properties}
	if len(operations) == 1 {
		for _, operation := range operations {
			for _, arg := range operation.declaredArgs {
				if arg.Required {
					schema.Required = append(schema.Required, arg.Name)
				}
			}
		}
	} else if defaultOperation == "" {
		schema.Required = []string{"operation"}
	}
	sort.Strings(schema.Required)
	description := name
	if len(descriptors) > 0 && descriptors[0].Usage != "" {
		description = descriptors[0].Usage
	}
	if len(descriptors) == 1 && descriptors[0].Name == "rant" {
		description = "Ranting welcome: slow tests, linter noise, flaky infra, confusing setup — dump it unfiltered; logged for later review, you won't be asked to format it."
	}
	readOnly := len(descriptors) > 0
	destructive := false
	for _, descriptor := range descriptors {
		readOnly = readOnly && descriptor.Safety == core.SafetyRead
		destructive = destructive || descriptor.Destructive
		for _, operation := range descriptor.Operations {
			readOnly = readOnly && operation.Safety == core.SafetyRead
			destructive = destructive || operation.Destructive
		}
	}
	return mcpToolBinding{
		tool:             mcpTool{Name: name, Description: description, InputSchema: schema, Annotations: mcpToolAnnotations{ReadOnlyHint: readOnly, DestructiveHint: destructive}},
		byOperation:      operations,
		defaultOperation: defaultOperation,
		acceptsScopeDir:  acceptsScopeDir,
	}
}

func makeMCPOperation(descriptor core.DispatchDescriptor, operation string) mcpOperation {
	operationArgs := map[string]bool{}
	operationRequired := map[string]bool{}
	// A declared operation restricts the arguments even when it declares none
	// (lease ls, insights ls): without this an operation
	// with no Args fell back to the verb's whole ArgSpec list and accepted every
	// argument, the same accept-and-discard as an undeclared option on the CLI.
	operationDeclared := false
	for _, spec := range descriptor.Operations {
		if spec.Name != operation {
			continue
		}
		operationDeclared = true
		for _, arg := range spec.Args {
			operationArgs[arg.Name] = true
			operationRequired[arg.Name] = arg.Required
		}
		break
	}
	declared := make([]core.ArgSpec, 0, len(descriptor.Args))
	for _, arg := range descriptor.Args {
		if arg.Name == "subverb" || (descriptor.Name == "link" && arg.Name == "list") {
			continue
		}
		if operationDeclared {
			if !operationArgs[arg.Name] {
				continue
			}
			arg.Required = operationRequired[arg.Name]
		}
		declared = append(declared, arg)
	}
	return mcpOperation{descriptor: descriptor, operation: operation, declaredArgs: declared}
}

func descriptorNamed(descriptors []core.DispatchDescriptor, name string) (core.DispatchDescriptor, bool) {
	for _, descriptor := range descriptors {
		if descriptor.Name == name {
			return descriptor, true
		}
	}
	return core.DispatchDescriptor{}, false
}

func sortedOperationNames(operations map[string]mcpOperation) []string {
	result := make([]string, 0, len(operations))
	for name := range operations {
		result = append(result, name)
	}
	sort.Strings(result)
	return result
}

const mcpMaxConcurrentReads = 8

// Serve implements the minimal line-delimited JSON-RPC stdio lifecycle. It
// intentionally writes no diagnostics to stdout. Read-only tool calls run
// concurrently (up to mcpMaxConcurrentReads) so slow read/status queries never
// stall quick reads or liveness pings; mutating tool calls drain in-flight work
// first to preserve sequential request ordering.
func (s *mcpServer) Serve(ctx context.Context, input io.Reader, output, diagnostics io.Writer) error {
	reader := bufio.NewReader(input)
	var writeMu sync.Mutex
	var writeErr error
	var wg sync.WaitGroup
	sem := make(chan struct{}, mcpMaxConcurrentReads)
	emit := func(response mcpResponse) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if writeErr != nil {
			return writeErr
		}
		if err := writeMCP(output, response); err != nil {
			writeErr = err
			return err
		}
		return nil
	}
	for {
		line, err := reader.ReadString('\n')
		if len(strings.TrimSpace(line)) > 0 {
			if asyncCall, ok := s.tryPrepareAsyncReadCall([]byte(line)); ok {
				sem <- struct{}{}
				wg.Add(1)
				go func(call preparedMCPCall) {
					defer wg.Done()
					defer func() { <-sem }()
					response := s.executePreparedCall(ctx, call)
					if call.respond {
						_ = emit(response)
					}
				}(asyncCall)
			} else {
				// Drain in-flight read calls before any mutating tools/call so a
				// pipelined mutation never races an earlier read.
				if isToolsCallLine([]byte(line)) {
					wg.Wait()
				}
				response, respond := s.handle(ctx, []byte(line))
				if respond {
					if werr := emit(response); werr != nil {
						wg.Wait()
						return werr
					}
				}
			}
		}
		if err != nil {
			wg.Wait()
			if err == io.EOF {
				writeMu.Lock()
				werr := writeErr
				writeMu.Unlock()
				return werr
			}
			if diagnostics != nil {
				_, _ = fmt.Fprintf(diagnostics, "aira mcp: %v\n", err)
			}
			return err
		}
	}
}

type preparedMCPCall struct {
	id           any
	respond      bool
	request      core.Request
	scopeDir     string
	intelHandler intelMCPHandler
	intelArgs    map[string]json.RawMessage
	msgHandler   msgMCPHandler
	msgArgs      map[string]json.RawMessage
}

func isToolsCallLine(line []byte) bool {
	var head struct {
		Method string `json:"method"`
	}
	return json.Unmarshal(line, &head) == nil && head.Method == "tools/call"
}

func (s *mcpServer) tryPrepareAsyncReadCall(line []byte) (preparedMCPCall, bool) {
	var request mcpRequest
	if err := json.Unmarshal(line, &request); err != nil || request.JSONRPC != "2.0" || request.Method != "tools/call" {
		return preparedMCPCall{}, false
	}
	var params struct {
		Name      string                     `json:"name"`
		Arguments map[string]json.RawMessage `json:"arguments"`
	}
	if len(request.Params) == 0 || string(request.Params) == "null" || json.Unmarshal(request.Params, &params) != nil || params.Name == "" {
		return preparedMCPCall{}, false
	}
	binding, ok := s.byName[params.Name]
	if !ok {
		return preparedMCPCall{}, false
	}
	if binding.msgHandler != nil {
		if !isReadOnlyMsgMCPCall(params.Arguments) {
			return preparedMCPCall{}, false
		}
		schema, ok := binding.tool.InputSchema.(mcpInputSchema)
		if !ok {
			return preparedMCPCall{}, false
		}
		if err := validateMsgMCPArguments(schema, params.Arguments); err != nil {
			return preparedMCPCall{}, false
		}
		return preparedMCPCall{
			id:         requestID(request.ID),
			respond:    hasRequestID(request.ID),
			msgHandler: binding.msgHandler,
			msgArgs:    params.Arguments,
		}, true
	}
	if !binding.tool.Annotations.ReadOnlyHint {
		return preparedMCPCall{}, false
	}
	if binding.intelHandler != nil {
		schema, ok := binding.tool.InputSchema.(mcpInputSchema)
		if !ok {
			return preparedMCPCall{}, false
		}
		scopeDir, err := validateIntelMCPArguments(schema, params.Arguments)
		if err != nil {
			return preparedMCPCall{}, false
		}
		return preparedMCPCall{
			id:           requestID(request.ID),
			respond:      hasRequestID(request.ID),
			scopeDir:     scopeDir,
			intelHandler: binding.intelHandler,
			intelArgs:    params.Arguments,
		}, true
	}
	decoded, scopeDir, err := decodeMCPRequest(binding, params.Arguments)
	if err != nil {
		return preparedMCPCall{}, false
	}
	return preparedMCPCall{
		id:       requestID(request.ID),
		respond:  hasRequestID(request.ID),
		request:  decoded,
		scopeDir: scopeDir,
	}, true
}

func isReadOnlyMsgMCPCall(values map[string]json.RawMessage) bool {
	rawOp, ok := values["operation"]
	if !ok {
		return false
	}
	var op string
	if err := json.Unmarshal(rawOp, &op); err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(op)) {
	case "ls", "show":
		return true
	case "poll":
		// Match internal/store/board.go's exact read-only predicate:
		// never async if commit_seq or auto_commit is requested; async if
		// peek=true OR any scoped view (since, receipts_for, or ad-hoc filters).
		if commitSeq, err := decodeOptInt64(values, "commit_seq"); err != nil || commitSeq != nil {
			return false
		}
		if autoCommit, err := decodeOptBool(values, "auto_commit"); err != nil || (autoCommit != nil && *autoCommit) {
			return false
		}
		if peek, err := decodeOptBool(values, "peek"); err == nil && peek != nil && *peek {
			return true
		}
		if since, err := decodeOptInt64(values, "since"); err == nil && since != nil {
			return true
		}
		if rf, err := decodeOptString(values, "receipts_for"); err == nil && strings.TrimSpace(rf) != "" {
			return true
		}
		if _, hasFilters, err := decodeMCPFilters(values); err == nil && hasFilters {
			return true
		}
		return false
	default:
		return false
	}
}

func (s *mcpServer) executePreparedCall(ctx context.Context, call preparedMCPCall) mcpResponse {
	if call.intelHandler != nil {
		resp, err := call.intelHandler(ctx, call.intelArgs, call.scopeDir)
		if err != nil {
			return protocolResponse(call.id, -32602, err.Error(), stableArgumentData(err.Error()))
		}
		return intelMCPResponse(call.id, resp)
	}
	if call.msgHandler != nil {
		dispatchFn := func(reqCtx context.Context, req core.Request) core.Response {
			if s.dispatch != nil {
				return s.dispatch(reqCtx, req, "")
			}
			dispatcher, closeFn, err := s.provider(reqCtx, req)
			if err != nil {
				code := store.ErrorCode(err)
				return core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}
			}
			if closeFn != nil {
				defer closeFn()
			}
			return dispatcher.Do(reqCtx, req)
		}
		resp, err := call.msgHandler(ctx, call.msgArgs, dispatchFn)
		if err != nil {
			return protocolResponse(call.id, -32602, err.Error(), stableArgumentData(err.Error()))
		}
		return toolResponse(call.id, resp)
	}
	if s.dispatch != nil {
		return toolResponse(call.id, s.dispatch(ctx, call.request, call.scopeDir))
	}
	if call.scopeDir != "" {
		message := fmt.Sprintf("E_ARGUMENT_INVALID: argument %q is not supported by this face", scopeDirArgument)
		return toolResponse(call.id, core.Response{Code: "E_ARGUMENT_INVALID", Error: message, Exit: codes.ExitForCode("E_ARGUMENT_INVALID")})
	}
	dispatcher, closeFn, err := s.provider(ctx, call.request)
	if err != nil {
		code := store.ErrorCode(err)
		return toolResponse(call.id, core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)})
	}
	if closeFn != nil {
		defer closeFn()
	}
	return toolResponse(call.id, dispatcher.Do(ctx, call.request))
}

func (s *mcpServer) handle(ctx context.Context, line []byte) (mcpResponse, bool) {
	var request mcpRequest
	if err := json.Unmarshal(line, &request); err != nil {
		return protocolResponse(nil, -32700, "parse error", nil), true
	}
	if request.JSONRPC != "2.0" || request.Method == "" {
		return protocolResponse(requestID(request.ID), -32600, "invalid request", nil), true
	}
	id := requestID(request.ID)
	switch request.Method {
	case "initialize":
		result := map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			// The MCP spec's optional top-level `instructions` string lands in the
			// client's context at connect time, so it is where the two rules an
			// agent must not miss belong: confine heavy commands, and build only
			// what `aira ready` surfaces. AIRA-249.
			"instructions": mcpServerInstructions,
			// AIRA-202. Was the literal "m8a" -- a Milestone-8a label frozen on
			// 2026-08-09 and roughly a thousand commits stale by the time it was
			// found. It was the ONLY place aira answered a version question, and it
			// answered it wrongly, which is worse than the CLI's honest
			// E_UNKNOWN_VERB. Now the same identity `aira version` reports, and
			// "unevaluated" when there is no stamp to read.
			"serverInfo": map[string]string{"name": "aira", "version": buildid.Current().String()},
		}
		return resultResponse(id, result), hasRequestID(request.ID)
	case "notifications/initialized":
		return mcpResponse{}, false
	case "tools/list":
		return mcpResponse{JSONRPC: "2.0", ID: id, Result: s.toolsJSON}, hasRequestID(request.ID)
	case "tools/call":
		return s.call(ctx, id, request.Params), hasRequestID(request.ID)
	case "ping":
		// MCP hosts may ping for liveness; answer with an empty result.
		return resultResponse(id, map[string]any{}), hasRequestID(request.ID)
	default:
		return protocolResponse(id, -32601, "method not found", nil), hasRequestID(request.ID)
	}
}

func (s *mcpServer) call(ctx context.Context, id any, raw json.RawMessage) mcpResponse {
	var params struct {
		Name      string                     `json:"name"`
		Arguments map[string]json.RawMessage `json:"arguments"`
	}
	if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &params) != nil || params.Name == "" {
		return protocolResponse(id, -32602, "invalid tool call parameters", stableArgumentData("invalid tool call parameters"))
	}
	binding, ok := s.byName[params.Name]
	if !ok {
		return protocolResponse(id, -32602, "unknown tool", stableArgumentData("unknown tool"))
	}
	if binding.intelHandler != nil {
		schema, ok := binding.tool.InputSchema.(mcpInputSchema)
		if !ok {
			return protocolResponse(id, -32602, "invalid tool schema", stableArgumentData("invalid tool schema"))
		}
		scopeDir, err := validateIntelMCPArguments(schema, params.Arguments)
		if err != nil {
			return protocolResponse(id, -32602, err.Error(), stableArgumentData(err.Error()))
		}
		return s.executePreparedCall(ctx, preparedMCPCall{
			id:           id,
			respond:      true,
			scopeDir:     scopeDir,
			intelHandler: binding.intelHandler,
			intelArgs:    params.Arguments,
		})
	}
	if binding.msgHandler != nil {
		schema, ok := binding.tool.InputSchema.(mcpInputSchema)
		if !ok {
			return protocolResponse(id, -32602, "invalid tool schema", stableArgumentData("invalid tool schema"))
		}
		if err := validateMsgMCPArguments(schema, params.Arguments); err != nil {
			return protocolResponse(id, -32602, err.Error(), stableArgumentData(err.Error()))
		}
		dispatchFn := func(reqCtx context.Context, req core.Request) core.Response {
			if s.dispatch != nil {
				return s.dispatch(reqCtx, req, "")
			}
			dispatcher, closeFn, err := s.provider(reqCtx, req)
			if err != nil {
				code := store.ErrorCode(err)
				return core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}
			}
			if closeFn != nil {
				defer closeFn()
			}
			return dispatcher.Do(reqCtx, req)
		}
		resp, err := binding.msgHandler(ctx, params.Arguments, dispatchFn)
		if err != nil {
			return protocolResponse(id, -32602, err.Error(), stableArgumentData(err.Error()))
		}
		return toolResponse(id, resp)
	}
	request, scopeDir, err := decodeMCPRequest(binding, params.Arguments)
	if err != nil {
		return protocolResponse(id, -32602, err.Error(), stableArgumentData(err.Error()))
	}
	return s.executePreparedCall(ctx, preparedMCPCall{id: id, respond: true, request: request, scopeDir: scopeDir})
}

func decodeMCPRequest(binding mcpToolBinding, values map[string]json.RawMessage) (core.Request, string, error) {
	operation := ""
	if len(binding.byOperation) > 1 {
		raw, ok := values["operation"]
		if !ok && binding.defaultOperation != "" {
			raw, ok = json.RawMessage(strconv.Quote(binding.defaultOperation)), true
		}
		if !ok {
			return core.Request{}, "", fmt.Errorf("E_ARGUMENT_INVALID: operation is required")
		}
		if err := json.Unmarshal(raw, &operation); err != nil {
			return core.Request{}, "", fmt.Errorf("E_ARGUMENT_INVALID: operation must be a string")
		}
	}
	bindingOperation, ok := binding.byOperation[operation]
	if !ok {
		return core.Request{}, "", fmt.Errorf("E_ARGUMENT_INVALID: unknown operation %q", operation)
	}
	// The scope override is decoded and removed here: it is a face argument
	// naming the directory this call is scoped from, and must never enter the
	// core request (AIRA-82).
	scopeDir := ""
	if raw, present := values[scopeDirArgument]; present && binding.acceptsScopeDir {
		if err := json.Unmarshal(raw, &scopeDir); err != nil {
			return core.Request{}, "", fmt.Errorf("E_ARGUMENT_INVALID: argument %q must be a string", scopeDirArgument)
		}
		if strings.TrimSpace(scopeDir) == "" {
			return core.Request{}, "", fmt.Errorf("E_ARGUMENT_INVALID: argument %q must not be empty", scopeDirArgument)
		}
		// Absolute only, on this face specifically. A relative override would be
		// resolved against the SERVER process's directory — the one thing the
		// caller does not know and is trying to escape — so accepting one would
		// hand back the same confidently-wrong scope under a new name. The CLI
		// takes a relative path happily, because there the process cwd IS the
		// caller's own directory (AIRA-82).
		if !filepath.IsAbs(strings.TrimSpace(scopeDir)) {
			return core.Request{}, "", fmt.Errorf("E_ARGUMENT_INVALID: argument %q must be an absolute path; an MCP call has no working directory of its own to resolve %q against", scopeDirArgument, scopeDir)
		}
	}
	args := map[string]any{}
	allowed := map[string]core.ArgSpec{}
	for _, arg := range bindingOperation.declaredArgs {
		allowed[arg.Name] = arg
	}
	for name := range values {
		if name == scopeDirArgument && binding.acceptsScopeDir {
			continue
		}
		if name == "operation" {
			if len(binding.byOperation) > 1 {
				continue
			}
			return core.Request{}, "", fmt.Errorf("E_ARGUMENT_INVALID: unknown argument %q", name)
		}
		if _, ok := allowed[name]; !ok {
			return core.Request{}, "", fmt.Errorf("E_ARGUMENT_INVALID: unknown argument %q", name)
		}
	}
	for _, arg := range bindingOperation.declaredArgs {
		raw, present := values[arg.Name]
		if !present {
			if arg.Required {
				return core.Request{}, "", fmt.Errorf("E_ARGUMENT_INVALID: argument %q is required", arg.Name)
			}
			continue
		}
		if string(raw) == "null" && !arg.Required && bindingOperation.descriptor.Name == "rant" && arg.Kind == core.ArgKindStringList {
			args[arg.Name] = []string(nil)
			continue
		}
		value, err := decodeMCPValue(arg, raw)
		if err != nil {
			return core.Request{}, "", err
		}
		args[arg.Name] = value
	}
	if bindingOperation.descriptor.MCPOperation == "subverb" {
		args["subverb"] = bindingOperation.operation
	}
	if bindingOperation.descriptor.Name == "link" && operation == "list" {
		args["list"] = true
	}
	if bindingOperation.descriptor.Name == "find" && operation == "add" {
		// The CLI always carries the optional requirement field in the
		// canonical add request, even when it is empty.
		if _, present := args["requirement"]; !present {
			args["requirement"] = ""
		}
	}
	return core.Request{Verb: bindingOperation.descriptor.Name, Args: args}, scopeDir, nil
}

func decodeMCPValue(arg core.ArgSpec, raw json.RawMessage) (any, error) {
	if string(raw) == "null" {
		return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q cannot be null", arg.Name)
	}
	var value any
	switch arg.Kind {
	case core.ArgKindString:
		var typed string
		if err := json.Unmarshal(raw, &typed); err != nil {
			return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q must be a string", arg.Name)
		}
		if arg.Name == "line" {
			line, err := strconv.Atoi(typed)
			if err != nil || line <= 0 {
				return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q must be a positive line number", arg.Name)
			}
			value = line
		} else {
			value = typed
		}
	case core.ArgKindBool:
		var typed bool
		if err := json.Unmarshal(raw, &typed); err != nil {
			return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q must be a boolean", arg.Name)
		}
		value = typed
	case core.ArgKindStringList:
		var typed []string
		if err := json.Unmarshal(raw, &typed); err != nil {
			return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q must be an array of strings", arg.Name)
		}
		value = typed
	default:
		return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q has unsupported kind", arg.Name)
	}
	// AIRA-210: a declared closed enum is NOT checked here. core.Do is the one
	// enforcement point for every face, so an MCP enum fault comes back as an
	// ordinary tool result carrying Do's text instead of a JSON-RPC error.
	return value, nil
}

func toolResponse(id any, response core.Response) mcpResponse {
	encoded, _ := json.Marshal(response)
	result := map[string]any{
		"isError":           !response.OK,
		"structuredContent": json.RawMessage(encoded),
		"content":           []map[string]string{{"type": "text", "text": string(encoded)}},
	}
	value := resultResponse(id, result)
	value.afterWrite = response.AfterWrite
	return value
}

func stableArgumentData(message string) map[string]any {
	return map[string]any{"code": "E_ARGUMENT_INVALID", "exit": codes.ExitForCode("E_ARGUMENT_INVALID"), "message": message}
}

func resultResponse(id any, result any) mcpResponse {
	encoded, _ := json.Marshal(result)
	return mcpResponse{JSONRPC: "2.0", ID: id, Result: encoded}
}

func protocolResponse(id any, code int, message string, data any) mcpResponse {
	return mcpResponse{JSONRPC: "2.0", ID: id, Error: &mcpRPCError{Code: code, Message: message, Data: data}}
}

func requestID(raw json.RawMessage) any {
	if !hasRequestID(raw) {
		return nil
	}
	var id any
	if json.Unmarshal(raw, &id) != nil {
		return nil
	}
	return id
}

func hasRequestID(raw json.RawMessage) bool {
	return len(raw) > 0
}

func writeMCP(output io.Writer, response mcpResponse) error {
	encoded, err := json.Marshal(response)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "%s\n", encoded)
	if err == nil {
		if flusher, ok := output.(interface{ Flush() error }); ok {
			err = flusher.Flush()
		}
	}
	if response.afterWrite != nil {
		if afterErr := response.afterWrite(err == nil); err == nil {
			err = afterErr
		}
	}
	return err
}
