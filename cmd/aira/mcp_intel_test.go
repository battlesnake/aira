package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"aira/internal/intelclient"
)

func TestMCPIntelToolsRegisteredReadOnlyAndRespectScopeDir(t *testing.T) {
	server := newMCPServer(nil)
	wantTools := []string{"aira_inspect", "aira_docs", "aira_impact", "aira_diagnose", "aira_scout"}
	intelCount := 0
	for _, b := range server.byName {
		if b.intelHandler != nil {
			intelCount++
		}
	}
	if intelCount != 5 {
		t.Fatalf("registered %d intel MCP tools, want exactly 5", intelCount)
	}
	for _, name := range wantTools {
		binding, ok := server.byName[name]
		if !ok {
			t.Fatalf("missing MCP intel tool %q", name)
		}
		if !binding.tool.Annotations.ReadOnlyHint || binding.tool.Annotations.DestructiveHint {
			t.Fatalf("%s annotations = %+v, want readOnly=true destructive=false", name, binding.tool.Annotations)
		}
		schema, ok := binding.tool.InputSchema.(mcpInputSchema)
		if !ok {
			t.Fatalf("%s schema type = %T", name, binding.tool.InputSchema)
		}
		if prop, exists := schema.Properties[scopeDirArgument]; !exists || prop.Type != "string" {
			t.Fatalf("%s missing scope_dir schema property: %+v", name, prop)
		}
	}

	// Verify v2 additive schema updates on aira_inspect and aira_docs.
	inspectSchema := server.byName["aira_inspect"].tool.InputSchema.(mcpInputSchema)
	if prop, ok := inspectSchema.Properties["targets"]; !ok || prop.Type != "array" {
		t.Fatalf("aira_inspect missing array targets property: %+v", prop)
	}
	for _, req := range inspectSchema.Required {
		if req == "target" {
			t.Fatalf("aira_inspect must keep target optional when targets[] is supported, required=%v", inspectSchema.Required)
		}
	}
	docsSchema := server.byName["aira_docs"].tool.InputSchema.(mcpInputSchema)
	hasMap := false
	for _, op := range docsSchema.Properties["operation"].Enum {
		if op == "map" {
			hasMap = true
		}
	}
	if !hasMap {
		t.Fatalf("aira_docs operation enum missing map: %v", docsSchema.Properties["operation"].Enum)
	}
}

func TestMCPIntelToolsRoundTripAndRelativeScopeDirRefused(t *testing.T) {
	repo := makeTempGitRepo(t)
	var mu sync.Mutex
	var gotReqs []intelclient.Request
	sock := startTestIntelServer(t, func(req intelclient.Request) intelclient.Response {
		mu.Lock()
		gotReqs = append(gotReqs, req)
		mu.Unlock()
		data, _ := json.Marshal(map[string]any{"tool": req.Tool, "worktree": req.WorktreeDir})
		return intelclient.Response{
			ProtocolVersion: intelclient.ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              true,
			Status:          intelclient.StatusOK,
			IndexState:      &intelclient.IndexState{Complete: true, Status: intelclient.IndexStatusReady},
			Data:            data,
			ElapsedMS:       3,
		}
	})
	origClient := newIntelClient
	newIntelClient = func() *intelclient.Client {
		return &intelclient.Client{SocketPath: sock, Timeout: 5 * time.Second}
	}
	defer func() { newIntelClient = origClient }()

	// 1. Relative scope_dir is refused on MCP (AIRA-82).
	server := newMCPServer(nil)
	var relOut bytes.Buffer
	relMsg := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"aira_inspect","arguments":{"target":"a.go","operation":"outline","scope_dir":"relative/path"}}}` + "\n"
	if err := server.Serve(context.Background(), strings.NewReader(relMsg), &relOut, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(relOut.String(), "must be an absolute path") {
		t.Fatalf("MCP accepted relative scope_dir: %q", relOut.String())
	}

	// 2. Concurrent read-only calls to all 5 tools with absolute scope_dir succeed.
	calls := []string{
		fmt.Sprintf(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"aira_inspect","arguments":{"target":"a.go","operation":"outline","budget_tokens":400,"scope_dir":%q}}}`, repo),
		fmt.Sprintf(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"aira_docs","arguments":{"operation":"toc","path":"README.md","scope_dir":%q}}}`, repo),
		fmt.Sprintf(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"aira_impact","arguments":{"operation":"preflight","targets":["a.go"],"scope_dir":%q}}}`, repo),
		fmt.Sprintf(`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"aira_diagnose","arguments":{"job_name":"gate","include_slices":true,"scope_dir":%q}}}`, repo),
		fmt.Sprintf(`{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"aira_scout","arguments":{"question":"where is routing?","max_tokens":500,"scope_dir":%q}}}`, repo),
	}
	var out bytes.Buffer
	if err := server.Serve(context.Background(), strings.NewReader(strings.Join(calls, "\n")+"\n"), &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != len(calls) {
		t.Fatalf("got %d MCP response lines, want %d:\n%s", len(lines), len(calls), out.String())
	}
	for _, line := range lines {
		var resp mcpResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("unmarshal response %q: %v", line, err)
		}
		if resp.Error != nil {
			t.Fatalf("unexpected RPC error: %+v", resp.Error)
		}
		var result struct {
			IsError           bool                 `json:"isError"`
			StructuredContent intelclient.Response `json:"structuredContent"`
		}
		if err := json.Unmarshal(resp.Result, &result); err != nil {
			t.Fatalf("unmarshal result: %v", err)
		}
		if result.IsError || !result.StructuredContent.OK || result.StructuredContent.Status != intelclient.StatusOK {
			t.Fatalf("unexpected tool result: %+v", result)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotReqs) != 5 {
		t.Fatalf("got %d intel requests, want 5", len(gotReqs))
	}
	for _, req := range gotReqs {
		wt, _ := filepath.EvalSymlinks(req.WorktreeDir)
		if wt != repo {
			t.Fatalf("req %s worktree = %q, want %q", req.Tool, wt, repo)
		}
	}
}

func TestMCPIntelToolUnavailableReturnsUnevaluated(t *testing.T) {
	repo := makeTempGitRepo(t)
	origClient := newIntelClient
	newIntelClient = func() *intelclient.Client {
		return &intelclient.Client{SocketPath: filepath.Join(t.TempDir(), "absent.sock"), Timeout: time.Second}
	}
	defer func() { newIntelClient = origClient }()

	server := newMCPServer(nil)
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"aira_scout","arguments":{"question":"test","scope_dir":%q}}}`, repo) + "\n"
	var out bytes.Buffer
	if err := server.Serve(context.Background(), strings.NewReader(msg), &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var resp mcpResponse
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	var result struct {
		IsError           bool                 `json:"isError"`
		StructuredContent intelclient.Response `json:"structuredContent"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatal(err)
	}
	if !result.IsError || result.StructuredContent.Status != intelclient.StatusUnevaluated || result.StructuredContent.Code != intelclient.CodeIntelUnavailable {
		t.Fatalf("expected unevaluated result, got %+v", result)
	}
}

func TestMCPIntelBatchInspectAndDocsMap(t *testing.T) {
	repo := makeTempGitRepo(t)
	var mu sync.Mutex
	var gotReqs []intelclient.Request
	sock := startTestIntelServer(t, func(req intelclient.Request) intelclient.Response {
		mu.Lock()
		gotReqs = append(gotReqs, req)
		mu.Unlock()
		return intelclient.Response{
			ProtocolVersion: intelclient.ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              true,
			Status:          intelclient.StatusOK,
			IndexState:      &intelclient.IndexState{Complete: true, Status: intelclient.IndexStatusReady},
			ElapsedMS:       2,
		}
	})
	origClient := newIntelClient
	newIntelClient = func() *intelclient.Client {
		return &intelclient.Client{SocketPath: sock, Timeout: 5 * time.Second}
	}
	defer func() { newIntelClient = origClient }()

	server := newMCPServer(nil)
	callOne := func(msg string) mcpResponse {
		t.Helper()
		var out bytes.Buffer
		if err := server.Serve(context.Background(), strings.NewReader(msg+"\n"), &out, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		var resp mcpResponse
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatalf("decode %q: %v", out.String(), err)
		}
		return resp
	}

	// Empty target and empty targets rejected with E_ARGUMENT_INVALID.
	resp := callOne(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"aira_inspect","arguments":{"operation":"outline","scope_dir":%q}}}`, repo))
	if resp.Error == nil || !strings.Contains(resp.Error.Message, "E_ARGUMENT_INVALID") {
		t.Fatalf("expected E_ARGUMENT_INVALID when target and targets omitted, got %+v", resp)
	}

	// Empty item inside targets[] rejected.
	resp = callOne(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"aira_inspect","arguments":{"operation":"outline","targets":["a.go",""],"scope_dir":%q}}}`, repo))
	if resp.Error == nil || !strings.Contains(resp.Error.Message, "E_ARGUMENT_INVALID") {
		t.Fatalf("expected E_ARGUMENT_INVALID for blank item in targets, got %+v", resp)
	}

	// More than 16 targets rejected with E_ARGUMENT_INVALID.
	tooMany := make([]string, intelclient.MaxInspectBatch+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("f%d.go", i)
	}
	tooManyJSON, _ := json.Marshal(tooMany)
	resp = callOne(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"aira_inspect","arguments":{"operation":"outline","targets":%s,"scope_dir":%q}}}`, tooManyJSON, repo))
	if resp.Error == nil || !strings.Contains(resp.Error.Message, "E_ARGUMENT_INVALID") {
		t.Fatalf("expected E_ARGUMENT_INVALID for >16 targets, got %+v", resp)
	}

	// Exactly 16 targets succeeds.
	exactMaxJSON, _ := json.Marshal(tooMany[:intelclient.MaxInspectBatch])
	resp = callOne(fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"aira_inspect","arguments":{"operation":"outline","targets":%s,"scope_dir":%q}}}`, exactMaxJSON, repo))
	if resp.Error != nil {
		t.Fatalf("expected 16 targets to succeed, got error %+v", resp.Error)
	}

	// Valid batch targets[] without target succeeds and forwards exact wire JSON.
	resp = callOne(fmt.Sprintf(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"aira_inspect","arguments":{"targets":["cmd/aira/intel.go","cmd/aira/mcp_intel.go"],"scope_dir":%q}}}`, repo))
	if resp.Error != nil {
		t.Fatalf("batch inspect error: %+v", resp.Error)
	}

	// aira_docs with operation "map" succeeds.
	resp = callOne(fmt.Sprintf(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"aira_docs","arguments":{"operation":"map","scope_dir":%q}}}`, repo))
	if resp.Error != nil {
		t.Fatalf("docs map error: %+v", resp.Error)
	}

	// The pattern of find is sent as it is, also when a file has that name.
	if err := os.WriteFile(filepath.Join(repo, "hook"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	resp = callOne(fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"aira_inspect","arguments":{"operation":"find","target":"../hook","kinds":["method"],"path":"*.go","scope_dir":%q}}}`, repo))
	if resp.Error != nil {
		t.Fatalf("find error: %+v", resp.Error)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotReqs) != 4 {
		t.Fatalf("got %d requests, want 4", len(gotReqs))
	}
	var find intelclient.InspectParams
	if err := json.Unmarshal(gotReqs[3].Params, &find); err != nil {
		t.Fatal(err)
	}
	if find.Operation != "find" || find.Target != "../hook" || find.Path != "*.go" || !slices.Equal(find.Kinds, []string{"method"}) {
		t.Fatalf("unexpected find params: %+v", find)
	}
	var p intelclient.InspectParams
	if err := json.Unmarshal(gotReqs[1].Params, &p); err != nil {
		t.Fatal(err)
	}
	if !p.AsText || p.Operation != "explain" || p.Target != "" || len(p.Targets) != 2 || p.Targets[0] != "cmd/aira/intel.go" || p.Targets[1] != "cmd/aira/mcp_intel.go" {
		t.Fatalf("unexpected batch InspectParams: %+v", p)
	}
	var dp intelclient.DocsParams
	if err := json.Unmarshal(gotReqs[2].Params, &dp); err != nil {
		t.Fatal(err)
	}
	if dp.Operation != "map" {
		t.Fatalf("unexpected DocsParams: %+v", dp)
	}
}
