package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aira/internal/intelclient"
)

func TestMCPIntelToolsRegisteredReadOnlyAndRespectScopeDir(t *testing.T) {
	server := newMCPServer(nil)
	wantTools := []string{"aira_inspect", "aira_docs", "aira_impact", "aira_diagnose", "aira_scout"}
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
