package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"aira/internal/domain"
	"aira/internal/gitremote"
	"aira/internal/store"
)

func TestCanonicalVerbAliasParity(t *testing.T) {
	cases := map[string]string{"get": "show", "GET": "show", "new": "create", "ls": "list", " show ": "show"}
	for input, want := range cases {
		if got := CanonicalVerb(input); got != want {
			t.Errorf("CanonicalVerb(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestClassifyExecutionAndGitOpsCarveOuts(t *testing.T) {
	cases := []struct {
		verb      string
		selector  string
		wantVerb  string
		wantRoute Route
	}{
		{"confine", "", "confine", RouteClient},
		{"confine-list", "", "confine-list", RouteClient},
		{"confine-kill", "", "confine-kill", RouteClient},
		{"confine-log", "", "confine-log", RouteClient},
		{"confine-input", "", "confine-input", RouteClient},
		{"drain", "", "drain", RouteClient},
		{"install", "", "install", RouteClient},
		{"eject", "", "eject", RouteClient},
		{"worktree-register", "", "worktree-register", RouteClient},
		{"worktree-audit", "", "worktree-audit", RouteClient},
		{"show", "AIRA-1", "show", RouteDaemon},
		{"get", "AIRA-2", "show", RouteDaemon},
		{"reconcile", "", "reconcile", RouteDaemon},
		{"check", "", "check", RouteDaemon},
		{"git", "", "git", RouteClient},
		{"create", "", "create", RouteDaemon},
		{"watch", "", "watch", RouteDaemon},
	}
	for _, test := range cases {
		gotVerb, gotRoute := Classify(test.verb, test.selector)
		if gotVerb != test.wantVerb || gotRoute != test.wantRoute {
			t.Errorf("Classify(%q, %q) = (%q, %v), want (%q, %v)", test.verb, test.selector, gotVerb, gotRoute, test.wantVerb, test.wantRoute)
		}
	}
}

func TestClassifyRequestUsesCanonicalVerb(t *testing.T) {
	canonical, route := ClassifyRequest(Request{Verb: "get", Args: map[string]any{"selector": "AIRA-9"}})
	if canonical != "show" || route != RouteDaemon {
		t.Fatalf("get AIRA-* = (%q, %v), want (show, daemon)", canonical, route)
	}
	canonical, route = ClassifyRequest(Request{Verb: "git", Args: map[string]any{"subverb": "fetch"}})
	if canonical != "git" || route != RouteClient {
		t.Fatalf("git fetch = (%q, %v), want (git, client)", canonical, route)
	}
}

func TestStoreFreeCarvedPredicateIsComplete(t *testing.T) {
	storeFree := []Request{
		{Verb: "git", Args: map[string]any{"subverb": "fetch"}},
		{Verb: "confine", Args: map[string]any{"argv": []string{"true"}}},
		{Verb: "confine-list", Args: map[string]any{}},
		{Verb: "confine-kill", Args: map[string]any{"selector": "job"}},
		{Verb: "confine-log", Args: map[string]any{"selector": "job"}},
		{Verb: "confine-input", Args: map[string]any{"selector": "job"}},
		{Verb: "drain", Args: map[string]any{"subverb": "wait"}},
		{Verb: "eject", Args: map[string]any{"prefix": "AIRA"}},
	}
	for _, request := range storeFree {
		if !StoreFreeCarved(request.Verb, request.Args) {
			t.Errorf("request %+v classified store-touching", request)
		}
	}
	storeTouching := []Request{
		{Verb: "reconcile"},
		{Verb: "check"},
		{Verb: "show", Args: map[string]any{"selector": "AIRA-1"}},
		{Verb: "create", Args: map[string]any{"title": "t"}},
	}
	for _, request := range storeTouching {
		if StoreFreeCarved(request.Verb, request.Args) {
			t.Errorf("request %+v classified store-free", request)
		}
	}
}

func TestStoreFreeCarvedHandlersNeverInvokeStore(t *testing.T) {
	gitops := &fakeGitOps{result: &gitremote.Result{Op: "fetch", ExitCode: 0}}
	recorder := &recordingStore{}
	dispatcher := New(recorder).WithGitOps(gitops)
	requests := []Request{
		{Verb: "git", Args: map[string]any{"subverb": "fetch"}},
	}
	for _, request := range requests {
		if !StoreFreeCarved(request.Verb, request.Args) {
			t.Fatalf("fixture %+v is not store-free", request)
		}
		response := dispatcher.Do(context.Background(), request)
		if response.AfterWrite != nil {
			if err := response.AfterWrite(true); err != nil {
				t.Fatalf("complete response: %v", err)
			}
		}
	}
	count, calls := recorder.calls()
	if count != 0 || len(calls) != 0 {
		t.Fatalf("store-free handlers invoked store %d times: %+v", count, calls)
	}
}

type routingGitRecorder struct{ calls int }

func (r *routingGitRecorder) Run(context.Context, gitremote.Request) (*gitremote.Result, error) {
	r.calls++
	return nil, errors.New("E_GIT_FAILED: recording sentinel")
}

// verifies: routed operations cannot reach Core.gitops; every dependency touch
// implies a client carve-out and routed operations cannot produce AfterWrite.
func TestRoutingCompletenessWithRecordingSentinels(t *testing.T) {
	s, root := routingTestStore(t)
	seed := New(s)
	for _, title := range []string{"routing source", "routing target"} {
		mustRoutingOK(t, seed.Do(context.Background(), Request{Verb: "create", Args: map[string]any{
			"title": title, "kind": "feature", "severity": "P2", "body": "", "labels": []string{},
		}}), "seed ticket")
	}
	mustRoutingOK(t, seed.Do(context.Background(), Request{Verb: "req", Args: map[string]any{
		"subverb": "add", "text": "The routing fixture must complete.", "status": "designed",
	}}), "seed requirement")
	findingResponse := seed.Do(context.Background(), Request{Verb: "find", Args: map[string]any{
		"subverb": "add", "ticket": "AIRA-1", "category": "correctness", "severity": "P1",
		"verdict": "confirmed", "source": "routing-seed", "message": "seed finding", "file": "seed.go", "line": 1,
	}})
	mustRoutingOK(t, findingResponse, "seed finding")
	findingData, ok := findingResponse.Data.(map[string]any)
	if !ok {
		t.Fatalf("seed finding data type = %T", findingResponse.Data)
	}
	findingID, _ := findingData["id"].(string)
	if findingID == "" {
		t.Fatalf("seed finding data = %#v", findingData)
	}
	seedRoutingTestReport(t, s)

	gitops := &routingGitRecorder{}
	dispatcher := NewWithInitializer(s, func(context.Context, map[string]any) (any, error) {
		return map[string]any{"initialised": true}, nil
	}).WithGitOps(gitops)

	fixtures := routingFixtures(dispatcher.DispatchDescriptors(), findingID)
	for _, request := range fixtures {
		request = prepareRoutingFixture(t, seed, s, root, request)
		gitops.calls = 0
		response := dispatcher.Do(context.Background(), request)
		_, route := ClassifyRequest(request)
		touched := gitops.calls > 0
		if route == RouteDaemon && touched {
			t.Fatalf("routed request %+v touched gitops=%d", request, gitops.calls)
		}
		if touched && route != RouteClient {
			t.Fatalf("dependency-touching request %+v classified %v", request, route)
		}
		if routingFixtureMustTouch(request) && !touched {
			t.Fatalf("gitops-bearing request %+v did not reach a recording sentinel", request)
		}
		if route == RouteDaemon && response.AfterWrite != nil {
			t.Fatalf("routed request %+v returned AfterWrite", request)
		}
		if route == RouteDaemon {
			if !response.OK || response.Code == "" {
				t.Fatalf("routed request %+v did not complete its handler: %+v", request, response)
			}
			assertRoutingEffect(t, s, request, findingID)
		}
	}
}

func routingTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	base := t.TempDir()
	s := openCoreTestStore(t, base, func(options *store.Options) {
		options.ProjectID, options.WorktreeID, options.ProjectSlug = "routing-project", "routing-worktree", "routing"
		options.Prefixes, options.RequirementPrefixes = []string{"AIRA"}, []string{"AR"}
		options.LeaseTTLNS = uint64(15 * time.Minute)
	})
	return s, base
}

func mustRoutingOK(t *testing.T, response Response, operation string) {
	t.Helper()
	if !response.OK {
		t.Fatalf("%s response = %+v", operation, response)
	}
}

const routingGoJSON = `{"Action":"start","Package":"example/pkg"}
{"Action":"run","Package":"example/pkg","Test":"TestPass"}
{"Action":"pass","Package":"example/pkg","Test":"TestPass","Elapsed":0.001}
{"Action":"pass","Package":"example/pkg"}
`

func seedRoutingTestReport(t *testing.T, s *store.Store) {
	t.Helper()
	result, err := s.AddTestReport(context.Background(), domain.TestReportInput{
		Format: "go-json", Commit: "commit-a", SuiteID: "unit", Config: "default", EnvDigest: "env", Shard: "1/1", Raw: []byte(routingGoJSON),
	})
	if err != nil || result.ID != "TR-1" {
		t.Fatalf("seed test report = %+v, err=%v", result, err)
	}
}

func prepareRoutingFixture(t *testing.T, seed *Core, s *store.Store, root string, request Request) Request {
	t.Helper()
	canonical := CanonicalVerb(request.Verb)
	switch {
	case canonical == "touch":
		mustRoutingOK(t, seed.Do(context.Background(), Request{Verb: "claim", Args: map[string]any{"selector": "AIRA-1", "actor": "touch-seed"}}), "seed touch lease")
	case canonical == "intent-retire":
		request.Args["selector"] = seedConflictedRoutingIntent(t, seed, s, root)
	}
	return request
}

func seedConflictedRoutingIntent(t *testing.T, seed *Core, s *store.Store, root string) string {
	t.Helper()
	_ = s
	first := seed.Do(context.Background(), Request{Verb: "create", Args: map[string]any{
		"title": "routing retire fixture", "kind": "feature", "severity": "P2", "body": "", "labels": []string{},
	}})
	mustRoutingOK(t, first, "seed retire ticket")
	data, ok := first.Data.(map[string]any)
	if !ok {
		t.Fatalf("seed retire ticket data type = %T", first.Data)
	}
	id, _ := data["id"].(string)
	prefix, numberText, found := strings.Cut(id, "-")
	number, convErr := strconv.Atoi(numberText)
	if !found || convErr != nil {
		t.Fatalf("seed retire ticket id = %q", id)
	}
	path := filepath.Join(root, ".aira", "tickets", fmt.Sprintf("%s-%d.md", prefix, number+1))
	if err := os.WriteFile(path, []byte("--- a third party got here first ---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	conflicted := seed.Do(context.Background(), Request{Verb: "create", Args: map[string]any{
		"title": "never written", "kind": "feature", "severity": "P2", "body": "", "labels": []string{},
	}})
	if conflicted.OK || !strings.Contains(conflicted.Error, "E_WRITE_CONFLICT") {
		t.Fatalf("seeding a conflicted intent: ok=%v code=%q err=%q, want E_WRITE_CONFLICT", conflicted.OK, conflicted.Code, conflicted.Error)
	}
	return path
}

func assertRoutingEffect(t *testing.T, s *store.Store, request Request, findingID string) {
	t.Helper()
	canonical := CanonicalVerb(request.Verb)
	operation, _ := request.Args["subverb"].(string)
	switch canonical {
	case "create":
		if _, err := s.Get("AIRA-3"); err != nil {
			t.Fatalf("create effect: %v", err)
		}
	case "set":
		record, err := s.Get("AIRA-1")
		if err != nil || record.Ticket.Title != "updated title" {
			t.Fatalf("set effect record=%+v err=%v", record, err)
		}
	case "mv":
		record, err := s.Get("AIRA-1")
		if err != nil || record.Ticket.Status != domain.StatusInProgress {
			t.Fatalf("mv effect record=%+v err=%v", record, err)
		}
	case "claim", "heartbeat":
		if _, err := s.LeaseToken("AIRA-1"); err != nil {
			t.Fatalf("%s effect: %v", canonical, err)
		}
	case "release":
		if _, err := s.LeaseToken("AIRA-1"); err == nil {
			t.Fatal("release left a lease token")
		}
	case "link":
		relations, err := s.Relations("AIRA-1")
		if err != nil || len(relations) == 0 {
			t.Fatalf("link/%s effect relations=%+v err=%v", operation, relations, err)
		}
	case "unlink":
		relations, err := s.Relations("AIRA-1")
		if err != nil || len(relations) != 0 {
			t.Fatalf("unlink effect relations=%+v err=%v", relations, err)
		}
	case "intent-retire":
		selector, _ := request.Args["selector"].(string)
		if _, err := s.RetireIntent(context.Background(), selector); err == nil || store.ErrorCode(err) != "E_NOT_FOUND" {
			t.Fatalf("intent-retire effect: second retire err=%v, want E_NOT_FOUND", err)
		}
	case "import":
		rows, err := s.ListFindings("source:routing-import")
		if err != nil || len(rows) != 1 {
			t.Fatalf("finding import effect rows=%+v err=%v", rows, err)
		}
	case "find":
		if operation == "add" {
			rows, err := s.ListFindings("")
			if err != nil || len(rows) < 2 {
				t.Fatalf("finding add effect rows=%+v err=%v", rows, err)
			}
		} else if operation == "set" {
			record, err := s.GetFinding(findingID)
			if err != nil || record.Finding.Disposition != domain.DispositionFixed {
				t.Fatalf("finding set effect record=%+v err=%v", record, err)
			}
		}
	case "req":
		if operation == "add" {
			if _, err := s.GetRequirement("AR-2"); err != nil {
				t.Fatalf("requirement add effect: %v", err)
			}
		} else if operation == "set" {
			record, err := s.GetRequirement("AR-1")
			if err != nil || record.Requirement.Status != domain.RequirementBuilt {
				t.Fatalf("requirement set effect record=%+v err=%v", record, err)
			}
		} else if operation == "import" {
			if _, err := s.GetRequirement("AR-99"); err != nil {
				t.Fatalf("requirement import effect: %v", err)
			}
		}
	case "spend":
		if operation == "add" {
			rows, err := s.ListComputeEvents("")
			if err != nil || len(rows) == 0 {
				t.Fatalf("spend effect rows=%+v err=%v", rows, err)
			}
		}
	case "quota":
		if operation == "add" {
			rows, err := s.ListQuotaSnapshots("")
			if err != nil || len(rows) == 0 {
				t.Fatalf("quota effect rows=%+v err=%v", rows, err)
			}
		}
	case "test-report":
		if operation == "add" {
			reports, err := s.ListTestReports("")
			if err != nil || len(reports) < 2 {
				t.Fatalf("test-report effect reports=%+v err=%v", reports, err)
			}
		}
	}
}

func routingFixtureMustTouch(request Request) bool {
	return CanonicalVerb(request.Verb) == "git"
}

func routingFixtures(descriptors []DispatchDescriptor, findingID string) []Request {
	fixtures := make([]Request, 0, len(descriptors))
	for _, descriptor := range descriptors {
		base := metadataProbeInputs(descriptor.Name)[0]
		base["selector"] = "AIRA-1"
		base["query"] = ""
		base["token"] = ""
		switch descriptor.Name {
		case "rant":
			base["project"] = ""
			base["prefix"] = ""
			base["selector"] = "RANT-1"
			base["severity"] = "annoyance"
			base["text"] = "routing friction"
			base["tags"] = []string{"routing"}
			base["refs"] = []string{}
			base["idempotency_key"] = ""
			base["by"] = ""
			base["since"] = "0"
			base["status"] = "all"
		case "find":
			base["selector"] = findingID
			base["by"] = "source"
			base["requirement"] = "AR-1"
		case "req":
			base["selector"] = "AR-1"
			base["status"] = "built"
		case "link", "unlink":
			base["from"] = "AIRA-1"
			base["to"] = "AIRA-2"
			base["kind"] = "relates"
		case "set":
			base["selector"] = "AIRA-1"
			base["field"] = "title"
			base["value"] = "updated title"
		case "mv":
			base["selector"] = "AIRA-1"
			base["status"] = "in-progress"
		case "review":
			base["selector"] = "AIRA-1"
			base["paths"] = []string{"**/*.go"}
		case "grep":
			base["query"] = "routing"
			base["kind"] = "ticket"
		case "spend":
			delete(base, "raw")
			base["bucket"] = []string{"fresh_input=1", "output=1"}
			base["total"] = "2"
			base["by"] = "phase"
		case "test-report":
			base["raw"] = []byte(routingGoJSON)
			base["selector"] = "TR-1"
			base["commit"] = "commit-b"
			base["branch"] = "main"
			base["config"] = "default"
			base["env_digest"] = "env"
		case "confine":
			base["priority"] = "normal"
		case "confine-log":
			base["stream"] = "out"
		case "confine-budget":
			base["direction"] = "actionable"
		case "confine-session-tier":
			base["tier"] = "high"
		case "drain":
			base["subverb"] = "wait"
		case "install":
			base["watchdog"] = "observe"
			base["slice_ceiling"] = "enforce"
			base["pin_charge"] = "observe"
		}
		if len(descriptor.Operations) == 0 {
			request := Request{Verb: descriptor.Name, Args: base}
			if descriptor.Name == "import" {
				request.Content = []byte(`{"ticket":"AIRA-1","category":"correctness","severity":"P1","verdict":"confirmed","source":"routing-import","message":"import branch","file":"import.go","line":99}` + "\n")
				request.HasContent = true
			}
			fixtures = append(fixtures, request)
			continue
		}
		for _, operation := range descriptor.Operations {
			args := cloneMetadataInputs(base, descriptor.MCPOperation, operation.Name)
			if descriptor.Name == "link" {
				delete(args, "")
				args["list"] = operation.Name == "list"
			}
			request := Request{Verb: descriptor.Name, Args: args}
			switch descriptor.Name {
			case "find":
				if operation.Name == "set" {
					args["reason"] = ""
					args["actor"] = ""
				}
			case "req":
				if operation.Name == "import" {
					request.Content = []byte("| ID | Requirement | Status | Implemented-by | Verified-by |\n|---|---|---|---|---|\n| AR-99 | Imported routing requirement. | planned | — | — |\n")
					request.HasContent = true
				}
			}
			fixtures = append(fixtures, request)
		}
	}
	return fixtures
}

// verifies: routed imports consume caller-read request content and never try to
// resolve the original relative path in the daemon's working directory.
func TestImportUsesRequestContentInsteadOfDaemonRelativePath(t *testing.T) {
	s := coreTestStore(t)
	dispatcher := New(s)
	created := dispatcher.Do(context.Background(), Request{Verb: "create", Args: map[string]any{
		"title": "import target", "kind": "feature", "severity": "P2", "body": "", "labels": []string{},
	}})
	if !created.OK {
		t.Fatalf("create response = %+v", created)
	}
	content := []byte(`{"ticket":"AIRA-1","category":"correctness","severity":"P1","verdict":"confirmed","source":"codex","message":"routed bytes"}` + "\n")
	response := dispatcher.Do(context.Background(), Request{
		Verb: "import", Args: map[string]any{"file": "definitely-not-in-daemon-cwd.jsonl", "strict": true}, Content: content, HasContent: true,
	})
	if !response.OK || response.Code != "PASS" {
		t.Fatalf("content import response = %+v", response)
	}
}

func TestEmptyImportsUseExplicitlyPresentRequestContent(t *testing.T) {
	dispatcher := New(coreTestStore(t))
	requests := []Request{
		{Verb: "import", Args: map[string]any{"file": "missing-findings.jsonl", "strict": true}, Content: []byte{}, HasContent: true},
		{Verb: "req", Args: map[string]any{"subverb": "import", "file": "missing-requirements.jsonl"}, Content: []byte{}, HasContent: true},
	}
	for _, request := range requests {
		response := dispatcher.Do(context.Background(), request)
		if !response.OK {
			t.Fatalf("%s empty import reopened its path: %+v", request.Verb, response)
		}
	}
}

// verifies: AIRA-73 — intent-retire is a pure-store mutation and must stay
// daemon-routed, so the DB-owning daemon remains the single writer. A
// client-routed retire would delete durable outbox rows from whichever process
// happened to run the CLI.
func TestIntentRetireIsDaemonRouted(t *testing.T) {
	canonical, route := Classify("intent-retire", "")
	if canonical != "intent-retire" || route != RouteDaemon {
		t.Fatalf("Classify(intent-retire) = %q/%v, want intent-retire/RouteDaemon", canonical, route)
	}
	if StoreFreeCarved("intent-retire", map[string]any{}) {
		t.Fatal("intent-retire was carved as store-free; it is a store mutation")
	}
	descriptor, ok := descriptorByName(New(nil).DispatchDescriptors(), "intent-retire")
	if !ok {
		t.Fatal("intent-retire descriptor missing")
	}
	if descriptor.MCPTool != "aira_intent_retire" || !descriptor.Include ||
		descriptor.Safety != SafetyReconcile || !descriptor.Destructive {
		t.Fatalf("intent-retire descriptor = %+v, want an included destructive reconcile-class aira_intent_retire", descriptor)
	}
	if len(descriptor.Args) != 1 || descriptor.Args[0].Name != "selector" ||
		!descriptor.Args[0].Required || !descriptor.Args[0].Positional {
		t.Fatalf("intent-retire args = %+v, want exactly one required positional selector", descriptor.Args)
	}
}
