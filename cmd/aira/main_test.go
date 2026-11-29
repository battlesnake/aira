package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"aira/internal/core"
)

// verifies (AIRA-237 Task 4): --allocated-max is repeatable on `import` and
// reaches the request as a bare-entry string slice for the core handler to
// parse and the store to compose.
func TestImportAllocatedMaxCLIParsing(t *testing.T) {
	positional, options, err := parseArgs("import", []string{"tickets.jsonl", "--tickets", "--allocated-max", "BL=1217", "--allocated-max", "NF=90"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	request, err := buildRequest("import", positional, options)
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	got, ok := request.Args["allocated_max"].([]string)
	if !ok || !reflect.DeepEqual(got, []string{"BL=1217", "NF=90"}) {
		t.Fatalf("allocated_max = %#v (ok=%v); want []string{BL=1217, NF=90}", request.Args["allocated_max"], ok)
	}
	if request.Args["tickets"] != true {
		t.Fatalf("tickets = %v; want true", request.Args["tickets"])
	}
}

// AIRA-249. The CLI face has hand-maintained arg tables (bare-boolean clause +
// per-verb allow-map + the create arm) separate from the dispatch ArgSpecs, so
// create --hold/--milestone must be wired in all three or the headline command
// the skill teaches errors on the CLI. Store tests bypass this parse entirely.
func TestCreateHoldAndMilestoneCLIParsing(t *testing.T) {
	build := func(argv []string) core.Request {
		t.Helper()
		positional, options, err := parseArgs("create", argv)
		if err != nil {
			t.Fatalf("parseArgs(%v): %v", argv, err)
		}
		request, err := buildRequest("create", positional, options)
		if err != nil {
			t.Fatalf("buildRequest(%v): %v", argv, err)
		}
		return request
	}

	// --hold is a bare boolean, so it does not swallow the title regardless of order.
	trailing := build([]string{"My title", "--hold", "--milestone", "v0.9"})
	if trailing.Args["title"] != "My title" || trailing.Args["hold"] != true || trailing.Args["milestone"] != "v0.9" {
		t.Fatalf("trailing flags: title=%v hold=%v milestone=%v", trailing.Args["title"], trailing.Args["hold"], trailing.Args["milestone"])
	}
	leading := build([]string{"--hold", "My title"})
	if leading.Args["title"] != "My title" || leading.Args["hold"] != true {
		t.Fatalf("leading --hold: title=%v hold=%v", leading.Args["title"], leading.Args["hold"])
	}
	// Default create is unheld with no milestone.
	plain := build([]string{"Plain title"})
	if plain.Args["hold"] != false || plain.Args["milestone"] != "" {
		t.Fatalf("plain create: hold=%v milestone=%v", plain.Args["hold"], plain.Args["milestone"])
	}
}

func TestRantCLIRepeatedTagsRefsAndReviewFaces(t *testing.T) {
	positional, options, err := parseArgs("rant", []string{"raw friction", "--tag", "Slow_Tests", "--tag", "infra", "--severity", "annoyance", "--ref", "ticket:AIRA-1", "--ref", "ticket:AIRA-2", "--idem", "retry-1"})
	if err != nil {
		t.Fatal(err)
	}
	request, err := buildRequest("rant", positional, options)
	if err != nil {
		t.Fatal(err)
	}
	wantTags := []string{"Slow_Tests", "infra"}
	wantRefs := []string{"ticket:AIRA-1", "ticket:AIRA-2"}
	if request.Args["subverb"] != "capture" || request.Args["text"] != "raw friction" || !reflect.DeepEqual(request.Args["tags"], wantTags) || !reflect.DeepEqual(request.Args["refs"], wantRefs) || request.Args["idempotency_key"] != "retry-1" {
		t.Fatalf("capture request = %#v", request)
	}
	review, err := buildRequest("rant", []string{"review", "RANT-1"}, map[string]string{"outcome": "planned", "note": "examined", "resolved-by": "ticket:AIRA-1"})
	if err != nil || review.Args["subverb"] != "review" || review.Args["resolved_by"] != "ticket:AIRA-1" {
		t.Fatalf("review request=%#v err=%v", review, err)
	}
}

func TestCheckInvalidInvocationUsesExitTwoWithoutOpeningStore(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if exit := Run([]string{"check", "unexpected", "--json"}, &stdout, &stderr); exit != 2 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `"code":"E_SELECTOR_INVALID"`) {
		t.Fatalf("invalid invocation response = %q", stdout.String())
	}
}

func TestParseArgsErrorCarriesExitInJSONResponse(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if exit := Run([]string{"list", "--badopt", "x", "--json"}, &stdout, &stderr); exit != 2 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `"exit":2`) {
		t.Fatalf("parse error response missing exit: %q", stdout.String())
	}
}

func TestHumanRenderingIncludesWarnings(t *testing.T) {
	var stdout bytes.Buffer
	renderHuman(core.Response{OK: true, Data: map[string]any{"id": "AIRA-1"}, Warnings: []string{"W_STALE_INDEX"}}, &stdout)
	if !strings.Contains(stdout.String(), "warning: W_STALE_INDEX") {
		t.Fatalf("human warning output = %q", stdout.String())
	}
}

// verifies: AIRA-286 -- a verdict-coded reply prints its envelope warnings too.
func TestHumanRenderingOfAVerdictIncludesWarnings(t *testing.T) {
	var stdout bytes.Buffer
	if err := renderHuman(core.Response{OK: true, Code: "PASS", Data: map[string]any{"verdict": "pass"}, Warnings: []string{"W_STALE_INDEX"}}, &stdout); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "verdict") || !strings.Contains(stdout.String(), "warning: W_STALE_INDEX") {
		t.Fatalf("human verdict output = %q", stdout.String())
	}
}

func TestRemoveJSONPreservesConfineChildTokens(t *testing.T) {
	stripped, jsonOutput := removeJSON([]string{"confine", "--json", "--", "go", "test", "--json"})
	if !jsonOutput || !reflect.DeepEqual(stripped, []string{"confine", "--", "go", "test", "--json"}) {
		t.Fatalf("removeJSON=%#v json=%v", stripped, jsonOutput)
	}
	if s, j := removeJSON([]string{"confine", "--", "gh", "pr", "list", "--json"}); j || !reflect.DeepEqual(s, []string{"confine", "--", "gh", "pr", "list", "--json"}) {
		t.Fatalf("confine target --json flipped the outer face: stripped=%#v json=%v", s, j)
	}
}

func TestReadyListFlagParsesAsBoolean(t *testing.T) {
	positional, options, err := parseArgs("ready", []string{"--list"})
	if err != nil {
		t.Fatalf("ready --list parse: %v", err)
	}
	if len(positional) != 0 || options["list"] != "true" {
		t.Fatalf("ready --list args = positional=%#v options=%#v", positional, options)
	}
	request, err := buildRequest("ready", positional, options)
	if err != nil || request.Args["selector"] != nil {
		t.Fatalf("ready --list request = %#v err=%v", request, err)
	}
}

func TestLeaseAndTUIRequestConstruction(t *testing.T) {
	for _, tc := range []struct {
		verb string
		argv []string
		want core.Request
	}{
		{verb: "lease", argv: []string{"ls"}, want: core.Request{Verb: "lease", Args: map[string]any{"subverb": "ls"}}},
		{verb: "tui", want: core.Request{Verb: "tui"}},
	} {
		positional, options, err := parseArgs(tc.verb, tc.argv)
		if err != nil {
			t.Fatalf("parseArgs(%s): %v", tc.verb, err)
		}
		got, err := buildRequest(tc.verb, positional, options)
		if err != nil {
			t.Fatalf("buildRequest(%s): %v", tc.verb, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("buildRequest(%s)=%#v, want %#v", tc.verb, got, tc.want)
		}
	}
	for _, tc := range []struct {
		verb string
		argv []string
	}{
		{verb: "lease", argv: nil},
		{verb: "lease", argv: []string{"show"}},
		{verb: "tui", argv: []string{"extra"}},
		{verb: "tui", argv: []string{"--unexpected", "value"}},
	} {
		positional, options, err := parseArgs(tc.verb, tc.argv)
		if err == nil {
			_, err = buildRequest(tc.verb, positional, options)
		}
		if err == nil {
			t.Fatalf("%s %v unexpectedly accepted", tc.verb, tc.argv)
		}
	}
}

func TestTUIRejectsJSONFaceOption(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if exit := Run([]string{"tui", "--json"}, &stdout, &stderr); exit == 0 || !strings.Contains(stdout.String()+stderr.String(), "--json is not valid for tui") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}
}

func TestTouchRequestAcceptsZeroOrMoreGlobsAndTokenOption(t *testing.T) {
	positional, options, err := parseArgs("touch", []string{"AIRA-1", "src/**", "--token", "token"})
	if err != nil {
		t.Fatal(err)
	}
	request, err := buildRequest("touch", positional, options)
	if err != nil {
		t.Fatal(err)
	}
	if request.Args["selector"] != "AIRA-1" || request.Args["token"] != "token" {
		t.Fatalf("touch request identity/token=%#v", request.Args)
	}
	globs, ok := request.Args["globs"].([]string)
	if !ok || len(globs) != 1 || globs[0] != "src/**" {
		t.Fatalf("touch request globs=%#v", request.Args["globs"])
	}
	clearRequest, err := buildRequest("touch", []string{"AIRA-1"}, map[string]string{})
	if err != nil || len(clearRequest.Args["globs"].([]string)) != 0 {
		t.Fatalf("touch clear request=%#v err=%v", clearRequest, err)
	}
}

func TestFindingRequestsMirrorSubverbSurface(t *testing.T) {
	request, err := buildRequest("find", []string{"add", "AIRA-7"}, map[string]string{"category": "bug", "severity": "P1", "verdict": "confirmed", "source": "codex", "message": "bad", "file": "x.go:12"})
	if err != nil {
		t.Fatal(err)
	}
	if request.Args["subverb"] != "add" || request.Args["ticket"] != "AIRA-7" || request.Args["line"] != 12 {
		t.Fatalf("find add request=%#v", request)
	}
	ls, err := buildRequest("find", []string{"ls", "subtype:any"}, map[string]string{"by": "source"})
	if err != nil {
		t.Fatal(err)
	}
	if ls.Args["subverb"] != "ls" || ls.Args["query"] != "subtype:any" || ls.Args["by"] != "source" {
		t.Fatalf("find ls request=%#v", ls)
	}
	set, err := buildRequest("find", []string{"set", "f-id"}, map[string]string{"disposition": "waived", "reason": "accepted", "actor": "human"})
	if err != nil {
		t.Fatal(err)
	}
	if set.Args["selector"] != "f-id" || set.Args["disposition"] != "waived" {
		t.Fatalf("find set request=%#v", set)
	}
}

func TestSpendRequestPreservesRepeatedBuckets(t *testing.T) {
	positional, options, err := parseArgs("spend", []string{"add", "--provider", "openai", "--model", "gpt", "--source", "manual", "--bucket", "fresh_input=1", "--bucket", "output=0"})
	if err != nil {
		t.Fatal(err)
	}
	request, err := buildRequest("spend", positional, options)
	if err != nil {
		t.Fatal(err)
	}
	buckets, ok := request.Args["bucket"].([]string)
	if !ok || len(buckets) != 2 || buckets[0] != "fresh_input=1" || buckets[1] != "output=0" {
		t.Fatalf("bucket request = %#v", request.Args)
	}
}

// verifies: AIRA-284 — --turn-id and --resolve-ticket (a value-less boolean flag) reach
// the request, and spend ls takes --session.
func TestSpendRequestCarriesTurnIDResolveTicketAndSession(t *testing.T) {
	positional, options, err := parseArgs("spend", []string{"add", "--provider", "anthropic", "--model", "m", "--source", "claude-mod", "--session", "s1", "--turn-id", "t1", "--resolve-ticket", "--bucket", "output=1"})
	if err != nil {
		t.Fatal(err)
	}
	request, err := buildRequest("spend", positional, options)
	if err != nil {
		t.Fatal(err)
	}
	if request.Args["turn-id"] != "t1" || request.Args["resolve-ticket"] != true || request.Args["session"] != "s1" {
		t.Fatalf("spend add request = %#v", request.Args)
	}
	positional, options, err = parseArgs("spend", []string{"add", "--provider", "anthropic", "--model", "m", "--source", "x", "--bucket", "output=1"})
	if err != nil {
		t.Fatal(err)
	}
	request, err = buildRequest("spend", positional, options)
	if err != nil || request.Args["resolve-ticket"] != false {
		t.Fatalf("unflagged add request = %#v err=%v, want resolve-ticket false", request.Args, err)
	}
	positional, options, err = parseArgs("spend", []string{"ls", "--session", "s1", "--by", "session"})
	if err != nil {
		t.Fatal(err)
	}
	request, err = buildRequest("spend", positional, options)
	if err != nil || request.Args["session"] != "s1" || request.Args["by"] != "session" {
		t.Fatalf("spend ls request = %#v err=%v", request.Args, err)
	}
}

func TestGrepRequestParsesQueryAndOptions(t *testing.T) {
	positional, options, err := parseArgs("grep", []string{`alpha AND beta`, "--kind", "finding", "--by", "kind", "--fields", "id,snippet"})
	if err != nil {
		t.Fatal(err)
	}
	request, err := buildRequest("grep", positional, options)
	if err != nil {
		t.Fatal(err)
	}
	if request.Args["query"] != `alpha AND beta` || request.Args["kind"] != "finding" || request.Args["by"] != "kind" {
		t.Fatalf("grep request = %#v", request)
	}
	fields, ok := request.Args["fields"].([]string)
	if !ok || len(fields) != 2 || fields[1] != "snippet" {
		t.Fatalf("grep fields = %#v", request.Args["fields"])
	}
}

func TestShowRequestAcceptsFieldsConsumedByCore(t *testing.T) {
	positional, options, err := parseArgs("show", []string{"AIRA-1", "--fields", "id,title"})
	if err != nil {
		t.Fatal(err)
	}
	request, err := buildRequest("show", positional, options)
	if err != nil {
		t.Fatal(err)
	}
	fields, ok := request.Args["fields"].([]string)
	if !ok || len(fields) != 2 || fields[1] != "title" {
		t.Fatalf("show fields=%#v", request.Args["fields"])
	}
}

func TestGitCLIRequestGrammarIsClosed(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		want map[string]any
	}{
		{argv: []string{"clone", "git@github.com:o/r.git", "dst"}, want: map[string]any{"subverb": "clone", "url": "git@github.com:o/r.git", "dir": "dst"}},
		{argv: []string{"fetch"}, want: map[string]any{"subverb": "fetch"}},
		{argv: []string{"push", "origin", "--", "HEAD:main"}, want: map[string]any{"subverb": "push", "remote": "origin", "refspecs": []string{"HEAD:main"}}},
	} {
		positional, options, err := parseArgs("git", tc.argv)
		if err != nil {
			t.Fatal(err)
		}
		request, err := buildRequest("git", positional, options)
		if err != nil || !reflect.DeepEqual(request.Args, tc.want) {
			t.Fatalf("argv=%v request=%+v error=%v", tc.argv, request, err)
		}
	}
	for _, argv := range [][]string{{"pull"}, {"clone"}, {"clone", "a", "b", "c"}, {"push", "origin", "--force"}} {
		positional, options, err := parseArgs("git", argv)
		if err == nil {
			_, err = buildRequest("git", positional, options)
		}
		if err == nil {
			t.Fatalf("argv=%v was accepted", argv)
		}
	}
}

func TestReviewConfiguredPolicyRealCLIIntegration(t *testing.T) {
	dir := t.TempDir()
	gitInit(t, dir)
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(oldWD)
	oldState := os.Getenv("XDG_STATE_HOME")
	if err := os.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state")); err != nil {
		t.Fatal(err)
	}
	defer os.Setenv("XDG_STATE_HOME", oldState)

	var stdout, stderr bytes.Buffer
	if exit := runInProcess([]string{"init", "--project", "demo", "--prefix", "AIRA"}, &stdout, &stderr); exit != 0 {
		t.Fatalf("init exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}
	policy := `{"schema":1,"project":{"slug":"demo","prefixes":["AIRA"],"review":{"default_tier":3,"path_tiers":[{"glob":"docs/**","tier":0},{"glob":"internal/store/**","tier":3}],"kind_floor":{"bug":2},"severity_floor":{"P0":3}}},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`
	if err := os.WriteFile(filepath.Join(dir, ".aira", "config"), []byte(policy+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if exit := runInProcess([]string{"create", "Configured review", "--kind", "feature", "--severity", "P2"}, &stdout, &stderr); exit != 0 {
		t.Fatalf("create exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}

	review := func(paths string) map[string]any {
		stdout.Reset()
		stderr.Reset()
		argv := []string{"review", "AIRA-1"}
		if paths != "" {
			argv = append(argv, "--paths", paths)
		}
		argv = append(argv, "--json")
		if exit := runInProcess(argv, &stdout, &stderr); exit != 0 {
			t.Fatalf("review %q exit=%d stdout=%q stderr=%q", paths, exit, stdout.String(), stderr.String())
		}
		var response core.Response
		if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
			t.Fatalf("review %q response=%q err=%v", paths, stdout.String(), err)
		}
		if response.Code != "OK" {
			t.Fatalf("review %q response=%#v", paths, response)
		}
		data, ok := response.Data.(map[string]any)
		if !ok {
			t.Fatalf("review %q data=%#v", paths, response.Data)
		}
		return data
	}
	assertTier := func(paths string, want float64) map[string]any {
		data := review(paths)
		tier := data["tier"].(map[string]any)["recommended"]
		if tier != want {
			t.Fatalf("review %q tier=%v, want %v", paths, tier, want)
		}
		return data
	}

	storeData := assertTier("internal/store/store.go", 3)
	if got := storeData["routing"]; !reflect.DeepEqual(got, []any{"codex", "fable-final", "additional-lineage"}) {
		t.Fatalf("routing=%#v", got)
	}
	if instruction, ok := storeData["report_instruction"].(string); !ok || !strings.Contains(instruction, "aira find add") {
		t.Fatalf("report_instruction=%#v", storeData["report_instruction"])
	}
	assertTier("docs/x.md", 0)
	assertTier("unmatched/file.go", 3)

	stdout.Reset()
	stderr.Reset()
	if exit := runInProcess([]string{"review", "NOPE-9", "--paths", "docs/x.md", "--json"}, &stdout, &stderr); exit != 2 {
		t.Fatalf("missing selector exit=%d stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}
	var missing core.Response
	if err := json.Unmarshal(stdout.Bytes(), &missing); err != nil {
		t.Fatalf("missing selector response=%q err=%v", stdout.String(), err)
	}
	if missing.Code != "E_NOT_FOUND" || missing.Data != nil {
		t.Fatalf("missing selector response=%#v", missing)
	}
}

func TestRantCLIListTagFilterAndSeverityDistribution(t *testing.T) {
	// `rant ls --tag "Slow Tests"` wires the filter through the tags arg.
	req, err := buildRequest("rant", []string{"ls"}, map[string]string{"tag": "Slow Tests"})
	if err != nil {
		t.Fatal(err)
	}
	if req.Args["subverb"] != "ls" || !reflect.DeepEqual(req.Args["tags"], []string{"Slow Tests"}) {
		t.Fatalf("ls --tag request = %#v", req.Args)
	}
	// `rant ls --by severity` passes the distribution field through.
	bySev, err := buildRequest("rant", []string{"ls"}, map[string]string{"by": "severity"})
	if err != nil || bySev.Args["by"] != "severity" {
		t.Fatalf("ls --by severity request = %#v err=%v", bySev.Args, err)
	}
}
