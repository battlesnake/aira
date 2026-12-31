package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"aira/internal/core"
	"aira/internal/domain"
)

// audienceRepo makes a git repository called name without .aira/config.
func audienceRepo(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitInit(t, dir)
	return dir
}

// msgFrom runs one `aira msg` command as if from dir.
func msgFrom(t *testing.T, dir string, argv ...string) (core.Response, string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	runMsgCommand(context.Background(), argv, dir, true, strings.NewReader(""), &out, &errBuf, nil)
	var resp core.Response
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("%v: %v (stdout %q, stderr %q)", argv, err, out.String(), errBuf.String())
	}
	return resp, errBuf.String()
}

func mustMsgFrom(t *testing.T, dir string, argv ...string) core.Response {
	t.Helper()
	resp, _ := msgFrom(t, dir, argv...)
	if !resp.OK {
		t.Fatalf("%v: %+v", argv, resp)
	}
	return resp
}

func inboxIDs(t *testing.T, resp core.Response) string {
	t.Helper()
	if !resp.OK {
		t.Fatalf("poll: %+v", resp)
	}
	var ids []string
	for _, m := range decodeRespData[domain.PollResult](t, resp).Inbox {
		ids = append(ids, m.ID)
	}
	return strings.Join(ids, " ")
}

// agyStop runs the installed Antigravity Stop hook for one conversation. The
// hook process itself runs somewhere unrelated to the workspace.
func agyStop(t *testing.T, conversation string, payload map[string]any) string {
	t.Helper()
	payload["terminationReason"] = "NO_TOOL_CALL"
	payload["conversationId"] = conversation
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	argv := []string{"msg", "hook-check", "--harness", "agy", "--timeout", "10s", "--debug-stderr"}
	if exit := runWithInput(argv, &out, &errBuf, nonTTYReader{strings.NewReader(string(raw))}); exit != 0 || errBuf.Len() != 0 {
		t.Fatalf("hook-check exit=%d stderr=%q", exit, errBuf.String())
	}
	return strings.TrimSpace(out.String())
}

// verifies: AIRA-425
//
// The failure of 2026-12-28: a project broadcast with no --to, and a receiver
// that works in that project, has never subscribed, and whose repository has no
// .aira/config.
func TestBoardE2E_ProjectBroadcastReachesSessionWorkingThere(t *testing.T) {
	setupRealBoardDaemon(t)
	const outside = "/"
	t.Chdir(outside)
	clops, other := audienceRepo(t, "clops"), audienceRepo(t, "other")
	posted := mustMsgFrom(t, outside, "post", "fleet spend fix ready", "--as", "sender", "--project", "clops", "--channel", "handoff")
	id := decodeRespData[domain.PostResult](t, posted).Message.ID

	for name, payload := range map[string]map[string]any{
		"c-cwd":       {"cwd": clops},
		"c-workspace": {"cwd": outside, "workspacePaths": []string{other, clops}},
	} {
		if out := agyStop(t, name, payload); !strings.Contains(out, `"decision":"continue"`) || !strings.Contains(out, "session: 1 (direct 0, subscribed 1, receipts 0)") {
			t.Errorf("%s: hook output = %q, want a nudge for one broadcast", name, out)
		}
		// The nudge names this command. The agent may run it from anywhere.
		if got := inboxIDs(t, mustMsgFrom(t, outside, "poll", "--as", "agy-"+name)); got != id {
			t.Errorf("%s: poll returned %q, want %q", name, got, id)
		}
	}

	if out := agyStop(t, "c-other", map[string]any{"cwd": other}); out != "{}" {
		t.Errorf("a session in another project was nudged: %q", out)
	}
	if got := inboxIDs(t, mustMsgFrom(t, other, "poll", "--as", "agy-c-other")); got != "" {
		t.Errorf("a session in another project got %q", got)
	}

	// No hook at all: poll and wait from inside the project are enough.
	if got := inboxIDs(t, mustMsgFrom(t, clops, "poll", "--as", "no-hook")); got != id {
		t.Errorf("poll without a hook returned %q", got)
	}
	if got := inboxIDs(t, mustMsgFrom(t, clops, "wait", "--as", "waiter", "--since", "0", "--timeout", "5s")); got != id {
		t.Errorf("wait returned %q", got)
	}
}

// verifies: AIRA-425
//
// A session that was told everything enters another project. Poll returns that
// project's recent broadcasts, so the hook must announce them, once. Every notice
// counts exactly what the poll it asks for would return.
func TestBoardE2E_NudgeCoversTheBacklogOfANewProject(t *testing.T) {
	setupRealBoardDaemon(t)
	first, second, quiet, early := audienceRepo(t, "first"), audienceRepo(t, "second"), audienceRepo(t, "quiet"), audienceRepo(t, "early")
	post := func(project string) string {
		return decodeRespData[domain.PostResult](t, mustMsgFrom(t, "/", "post", "hi", "--as", "sender", "--project", project)).Message.ID
	}
	notice := func(agent, dir, why string) {
		t.Helper()
		out := agyStop(t, agent, map[string]any{"cwd": dir})
		next := decodeRespData[domain.PollResult](t, mustMsgFrom(t, "/", "poll", "--as", "agy-"+agent, "--peek"))
		want := fmt.Sprintf("session: %d (direct 0, subscribed %[1]d,", len(next.Inbox))
		if next.HasMore {
			want = strings.Replace(want, "session: ", "session: at least ", 1)
		}
		if !strings.Contains(out, want) {
			t.Errorf("%s: %q, want %q", why, out, want)
		}
	}
	quietFrom := func(agent string, dirs ...string) {
		t.Helper()
		for _, dir := range dirs {
			if out := agyStop(t, agent, map[string]any{"cwd": dir}); out != "{}" {
				t.Errorf("announced again from %s: %q", filepath.Base(dir), out)
			}
		}
	}

	post("early")
	post("first")
	post("second")
	post("first")
	notice("c", first, "two broadcasts")
	quietFrom("c", first)
	notice("c", second, "first check in a new project")
	quietFrom("c", second, first, quiet, second)
	post("quiet")
	notice("c", first, "broadcast to a checked project")
	quietFrom("c", quiet)
	notice("c", early, "backlog before everything announced")
	quietFrom("c", first)
	for range domain.DefaultMsgPollLimit {
		post("first")
	}
	notice("c", second, "more than one page")
	quietFrom("c", first)

	// A first check that finds nothing counts as the first check too.
	empty := audienceRepo(t, "empty")
	quietFrom("d", empty)
	post("empty")
	notice("d", "/", "broadcast to a project left behind")
	quietFrom("d", empty)
}

// verifies: AIRA-425
func TestBoardE2E_LinkedWorktreeUsesTheMainRepositoryName(t *testing.T) {
	setupRealBoardDaemon(t)
	clops := audienceRepo(t, "clops")
	linked := filepath.Join(t.TempDir(), "some-branch")
	for _, args := range [][]string{
		{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "x"},
		{"worktree", "add", "-q", linked},
	} {
		if out, err := exec.Command("git", append([]string{"-C", clops}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	mustMsgFrom(t, clops, "poll", "--as", "reader")
	posted := decodeRespData[domain.PostResult](t, mustMsgFrom(t, linked, "post", "hi", "--as", "sender"))
	if posted.Message.Project != "clops" {
		t.Fatalf("post from a linked worktree used project %q", posted.Message.Project)
	}
	if got := inboxIDs(t, mustMsgFrom(t, linked, "poll", "--as", "reader")); got != posted.Message.ID {
		t.Fatalf("poll returned %q", got)
	}
}

// verifies: AIRA-425
func TestBoardE2E_ExplicitChoiceBeatsTheDefault(t *testing.T) {
	setupRealBoardDaemon(t)
	clops := audienceRepo(t, "clops")
	mustMsgFrom(t, clops, "subscribe", "--as", "narrow", "--project", "elsewhere")
	mustMsgFrom(t, clops, "unsubscribe", "--as", "off")
	post := func(body string, args ...string) string {
		return decodeRespData[domain.PostResult](t, mustMsgFrom(t, clops, append([]string{"post", body, "--as", "sender"}, args...)...)).Message.ID
	}
	broadcast := post("to the project")
	direct := post("to one", "--to", "off")
	elsewhere := post("away", "--project", "elsewhere")

	if got := inboxIDs(t, mustMsgFrom(t, clops, "poll", "--as", "narrow")); got != elsewhere {
		t.Errorf("explicit subscription delivered %q, want %q", got, elsewhere)
	}
	if out := agyStop(t, "x", map[string]any{"cwd": clops}); !strings.Contains(out, "subscribed 1") {
		t.Errorf("control: a default session was not nudged: %q", out)
	}
	if got := inboxIDs(t, mustMsgFrom(t, clops, "poll", "--as", "off", "--peek")); got != direct {
		t.Errorf("after unsubscribe poll delivered %q, want only the direct message %q", got, direct)
	}
	// A subscribe that names no scope goes back to the default.
	mustMsgFrom(t, clops, "subscribe", "--as", "off")
	if got := inboxIDs(t, mustMsgFrom(t, clops, "poll", "--as", "off")); got != broadcast+" "+direct {
		t.Errorf("after a bare subscribe poll delivered %q, want %q", got, broadcast+" "+direct)
	}
}

// verifies: AIRA-425
func TestBoardE2E_PostTellsTheSenderWhoIsReached(t *testing.T) {
	setupRealBoardDaemon(t)
	const outside = "/"
	clops := audienceRepo(t, "clops")
	post := func(args ...string) (int, string) {
		t.Helper()
		var res struct {
			Audience *int `json:"audience"`
		}
		resp, _ := msgFrom(t, outside, append([]string{"post", "hello", "--as", "sender"}, args...)...)
		raw, _ := json.Marshal(resp.Data)
		if err := json.Unmarshal(raw, &res); err != nil || !resp.OK || res.Audience == nil {
			t.Fatalf("post %v: %+v (%v)", args, resp, err)
		}
		return *res.Audience, strings.Join(resp.Warnings, "\n")
	}

	n, warning := post("--project", "clops", "--channel", "handoff")
	for _, want := range []string{"no session", "clops", "--to", "aira msg agents"} {
		if n != 0 || !strings.Contains(warning, want) {
			t.Errorf("zero audience: n=%d warning %q lacks %q", n, warning, want)
		}
	}
	mustMsgFrom(t, clops, "poll", "--as", "reader", "--peek")
	if n, warning := post("--project", "clops", "--channel", "handoff"); n != 1 || warning != "" {
		t.Errorf("one reader: n=%d warning=%q", n, warning)
	}
	if n, warning := post("--project", "clobs"); n != 0 || !strings.Contains(warning, `"clobs"`) || !strings.Contains(warning, "`aira msg agents`") || strings.Contains(warning, "clops") {
		t.Errorf("misspelt project: n=%d warning=%q", n, warning)
	}
	if n, warning := post("--channel", "handoff"); n != 0 || !strings.Contains(warning, "--project") {
		t.Errorf("channel only: n=%d warning=%q", n, warning)
	}
	if n, warning := post("--to", "reader"); n != 1 || !strings.HasPrefix(warning, "reader is not woken: assigned name. ") {
		t.Errorf("known recipient: n=%d warning=%q", n, warning)
	}
	if n, warning := post("--to", "raeder"); n != 0 || !strings.Contains(warning, `"raeder"`) || !strings.Contains(warning, "never") {
		t.Errorf("unknown recipient: n=%d warning=%q", n, warning)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{{nil, "clops"}, {[]string{"--project", ""}, ""}} {
		argv := append([]string{"post", "hello", "--as", "other-sender", "--channel", "typed-in-a-repo"}, tc.args...)
		if got := decodeRespData[domain.PostResult](t, mustMsgFrom(t, clops, argv...)).Message.Project; got != tc.want {
			t.Errorf("channel post inside a repository, %q: project %q, want %q", tc.args, got, tc.want)
		}
	}
	if n, warning := post("--to", "sender"); n != 0 || !strings.Contains(warning, "your own name") || strings.Contains(warning, "ended") {
		t.Errorf("post to oneself: n=%d warning=%q", n, warning)
	}

	var out ttyBuffer
	var errBuf bytes.Buffer
	exit := runMsgCommand(context.Background(), []string{"post", "x", "--as", "sender", "--to", "raeder"}, outside, false, strings.NewReader(""), &out, &errBuf, nil)
	if exit != 0 || !strings.Contains(errBuf.String(), "warning: ") || strings.Contains(out.String(), "warning") || !strings.Contains(out.String(), "audience=0 (sessions seen in the last 24 h; some may have ended)") {
		t.Errorf("text output: exit=%d stdout=%q stderr=%q", exit, out.String(), errBuf.String())
	}

	resp, _ := msgFrom(t, outside, "post", "hello", "--as", "sender")
	if resp.OK || resp.Code != "E_MSG_AUDIENCE_REQUIRED" || resp.Exit != 2 || !strings.Contains(resp.Error, "--project") || !strings.Contains(resp.Error, "--to") {
		t.Errorf("unaddressed post = %+v", resp)
	}
	if listed := mustMsgFrom(t, outside, "ls", "--state", "all"); strings.Count(fmt.Sprint(listed.Data), "MSG-") != 10 {
		t.Errorf("the refused post was stored: %v", listed.Data)
	}
}

// verifies: AIRA-425
func TestBoardE2E_AgentsListsIdentitiesWithTheirProjects(t *testing.T) {
	setupRealBoardDaemon(t)
	const outside = "/"
	clops, other := audienceRepo(t, "clops"), audienceRepo(t, "other")
	mustMsgFrom(t, clops, "poll", "--as", "in-clops")
	mustMsgFrom(t, other, "poll", "--as", "in-both")
	mustMsgFrom(t, clops, "poll", "--as", "in-both")
	mustMsgFrom(t, outside, "post", "x", "--as", "only-posted", "--to", "never-seen")

	list := func(args ...string) string {
		var data struct {
			Agents []struct {
				Agent    string   `json:"agent"`
				Projects []string `json:"projects"`
				LastSeen string   `json:"last_seen"`
			} `json:"agents"`
		}
		raw, _ := json.Marshal(mustMsgFrom(t, outside, append([]string{"agents"}, args...)...).Data)
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatal(err)
		}
		var rows []string
		for _, a := range data.Agents {
			if a.LastSeen == "" {
				t.Errorf("%s has no last_seen", a.Agent)
			}
			rows = append(rows, a.Agent+"="+strings.Join(a.Projects, ","))
		}
		return strings.Join(rows, " ")
	}
	if got, want := list(), "only-posted= in-both=clops,other in-clops=clops"; got != want {
		t.Errorf("agents = %q, want %q", got, want)
	}
	if got, want := list("--project", "other"), "in-both=clops,other"; got != want {
		t.Errorf("agents --project other = %q, want %q", got, want)
	}
}

// verifies: AIRA-425
//
// The MCP server's directory counts only when the server's own environment
// names the session: with a caller-supplied agent the server may be shared.
func TestBoardE2E_MCPUsesItsDirectoryOnlyForItsOwnSession(t *testing.T) {
	setupRealBoardDaemon(t)
	clops := audienceRepo(t, "clops")
	id := decodeRespData[domain.PostResult](t, mustMsgFrom(t, clops, "post", "hi", "--as", "sender")).Message.ID
	t.Chdir(clops)
	poll := func(args string) core.Response {
		t.Helper()
		line := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"aira_msg","arguments":{"operation":"poll"` + args + `}}}` + "\n"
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
	if got := inboxIDs(t, poll(`,"agent":"named-by-caller"`)); got != "" {
		t.Errorf("a caller-supplied agent took the server's directory: %q", got)
	}
	t.Setenv("CODEX_THREAD_ID", "t1")
	if got := inboxIDs(t, poll("")); got != id {
		t.Errorf("poll as the attested session returned %q, want %q", got, id)
	}
	if got := inboxIDs(t, poll(`,"agent":"still-named-by-caller"`)); got != "" {
		t.Errorf("a caller-supplied agent took the server's directory: %q", got)
	}
}
