package main

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"aira/internal/core"
	"aira/internal/domain"
)

// mcpMsg calls the aira_msg tool with JSON arguments.
func mcpMsg(t *testing.T, args string) core.Response {
	t.Helper()
	line := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"aira_msg","arguments":` + args + `}}` + "\n"
	var out, diag bytes.Buffer
	if exit := runMCPWithDispatcher(context.Background(), strings.NewReader(line), &out, &diag, nil); exit != 0 {
		t.Fatalf("exit=%d %q", exit, diag.String())
	}
	var rpc struct {
		Result struct {
			StructuredContent core.Response `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out.Bytes(), &rpc); err != nil {
		t.Fatal(err)
	}
	return rpc.Result.StructuredContent
}

// verifies: AIRA-436
func TestBoardE2E_PostAll(t *testing.T) {
	setupRealBoardDaemon(t)
	const outside = "/"
	clops, other := audienceRepo(t, "clops"), audienceRepo(t, "other")
	mustMsgFrom(t, clops, "poll", "--as", "both")
	mustMsgFrom(t, other, "poll", "--as", "both")
	mustMsgFrom(t, outside, "poll", "--as", "nowhere")
	want := []string{"both", "nowhere"}

	stored := func() int {
		return len(decodeRespData[struct {
			Messages []domain.Message `json:"messages"`
		}](t, mustMsgFrom(t, outside, "ls", "--state", "all")).Messages)
	}
	reports := func(name string, resp core.Response) domain.PostResult {
		t.Helper()
		if !resp.OK {
			t.Fatalf("%s: %+v", name, resp)
		}
		res := decodeRespData[domain.PostResult](t, resp)
		if names := slices.Sorted(slices.Values(res.Recipients)); res.Audience == nil || *res.Audience != len(want) || !slices.Equal(names, want) {
			t.Errorf("%s reported %v %v, want %v", name, res.Audience, names, want)
		}
		return res
	}

	// The sender's directory is a project, and that must not narrow the audience.
	reports("CLI dry run", mustMsgFrom(t, clops, "post", "--all", "--dry-run", "disk is low", "--as", "sender"))
	reports("MCP dry run", mcpMsg(t, `{"operation":"post","agent":"sender","all":true,"dry_run":true,"body":"disk is low"}`))
	if n := stored(); n != 0 {
		t.Fatalf("a dry run stored %d messages", n)
	}
	cli := reports("CLI", mustMsgFrom(t, clops, "post", "--all", "disk is low", "--as", "sender")).Message
	mcp := reports("MCP", mcpMsg(t, `{"operation":"post","agent":"sender","all":true,"body":"disk is low"}`)).Message
	if cli.Project != domain.BoardEveryProject || mcp.Project != cli.Project || cli.To != "" {
		t.Errorf("stored as project %q and %q", cli.Project, mcp.Project)
	}

	ids := cli.ID + " " + mcp.ID
	if out := agyStop(t, "new", map[string]any{"cwd": outside}); !strings.Contains(out, "session: 2 (direct 0, subscribed 2, receipts 0)") {
		t.Errorf("a new session's hook = %q", out)
	}
	for agent, wantIDs := range map[string]string{"both": ids, "nowhere": ids, "agy-new": ids, "sender": ""} {
		if got := inboxIDs(t, mustMsgFrom(t, other, "poll", "--as", agent)); got != wantIDs {
			t.Errorf("%s polled %q, want %q", agent, got, wantIDs)
		}
	}
	// covers the receipts of AIRA-435: the sender sees who has it.
	if got := decodeRespData[domain.Message](t, mustMsgFrom(t, clops, "show", cli.ID, "--as", "sender")); len(got.Deliveries) != 3 || got.To != "" {
		t.Errorf("received by %+v, want both, nowhere and agy-new", got.Deliveries)
	}

	for name, resp := range map[string]core.Response{
		"CLI --to":      first(msgFrom(t, clops, "post", "--all", "x", "--as", "sender", "--to", "both")),
		"CLI --project": first(msgFrom(t, clops, "post", "--all", "x", "--as", "sender", "--project", "clops")),
		"MCP to":        mcpMsg(t, `{"operation":"post","agent":"sender","all":true,"body":"x","to":"both"}`),
		"MCP project":   mcpMsg(t, `{"operation":"post","agent":"sender","all":true,"body":"x","project":"clops"}`),
	} {
		if resp.OK || resp.Code != domain.CodeMsgInvalid || !strings.Contains(resp.Error, "every session") {
			t.Errorf("%s with all = %+v", name, resp)
		}
	}
	if n := stored(); n != 2 {
		t.Errorf("%d messages stored, want 2", n)
	}
}

func first[A, B any](a A, _ B) A { return a }

// verifies: AIRA-436
func TestBoardE2E_PostAllText(t *testing.T) {
	setupRealBoardDaemon(t)
	run := func(argv ...string) (string, string) {
		t.Helper()
		var out ttyBuffer
		var errBuf bytes.Buffer
		if exit := runMsgCommand(context.Background(), argv, "/", false, strings.NewReader(""), &out, &errBuf, nil); exit != 0 {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", argv, exit, out.String(), errBuf.String())
		}
		return out.String(), errBuf.String()
	}
	if out, warning := run("post", "--all", "--dry-run", "x", "--as", "sender"); !strings.HasPrefix(out, "dry run: nothing posted audience=0 ") || strings.Contains(out, "MSG-") || !strings.Contains(warning, "no session") || strings.Contains(warning, `"*"`) {
		t.Errorf("nobody: stdout=%q stderr=%q", out, warning)
	}
	run("poll", "--as", "cc-reader")
	if out, _ := run("post", "--all", "--dry-run", "x", "--as", "sender"); !strings.HasPrefix(out, "dry run: nothing posted audience=1 ") || !strings.HasSuffix(out, "\n  recipients: cc-reader\n") {
		t.Errorf("dry run: %q", out)
	}
	if out, _ := run("post", "--all", "x", "--as", "sender"); !strings.HasPrefix(out, "MSG-1 seq=1 ") || !strings.HasSuffix(out, "\n  recipients: cc-reader\n") {
		t.Errorf("post: %q", out)
	}
	if out, _ := run("agents", "--harness", "claude"); !strings.HasPrefix(out, "agents=1 shown=1 wake=on\n  cc-reader harness=claude unread=1 (direct 0) wake_via=none last_wake=never projects= last_seen=") {
		t.Errorf("agents: %q", out)
	}
	if got := mcpMsg(t, `{"operation":"agents","harness":"claude"}`); !got.OK || decodeRespData[domain.ListAgentsResult](t, got).Total != 1 {
		t.Errorf("MCP agents = %+v", got)
	}
}
