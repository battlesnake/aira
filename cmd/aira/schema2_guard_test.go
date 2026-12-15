package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aira/internal/app"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/entry"
)

// verifies: AIRA-395
func TestSchema2VerbClassificationIsComplete(t *testing.T) {
	entryVerbs, refusedVerbs, conditionalVerbs, machineVerbs := entry.Schema2VerbGroups()

	groups := []struct {
		name  string
		verbs []string
	}{
		{name: "entry", verbs: entryVerbs},
		{name: "refused", verbs: refusedVerbs},
		{name: "conditional", verbs: conditionalVerbs},
		{name: "machine", verbs: machineVerbs},
	}

	seen := make(map[string]string)
	for _, group := range groups {
		for _, verb := range group.verbs {
			if prev, dup := seen[verb]; dup {
				t.Errorf("verb %q classified in both %q and %q", verb, prev, group.name)
			}
			seen[verb] = group.name
		}
	}

	descriptors := core.DispatchDescriptors()
	dispatchSet := make(map[string]bool, len(descriptors))
	for _, d := range descriptors {
		dispatchSet[d.Name] = true
		if _, ok := seen[d.Name]; !ok {
			t.Errorf("dispatch-table verb %q is not classified in any schema-2 group", d.Name)
		}
	}

	for verb, group := range seen {
		if !dispatchSet[verb] {
			t.Errorf("classified verb %q (group %q) is not in core's dispatch table", verb, group)
		}
	}

	// Verify runtime Guard agrees with every classification group.
	for _, verb := range entryVerbs {
		if msg, refused := entry.Guard(verb, nil, ""); !refused || msg == "" {
			t.Errorf("entry verb %q: Guard=(%q, %v), want refused with message", verb, msg, refused)
		}
	}
	for _, verb := range refusedVerbs {
		if msg, refused := entry.Guard(verb, nil, ""); !refused || msg == "" {
			t.Errorf("refused verb %q: Guard=(%q, %v), want refused with message", verb, msg, refused)
		}
	}
	for _, verb := range machineVerbs {
		if msg, refused := entry.Guard(verb, nil, ""); refused {
			t.Errorf("machine verb %q: Guard unexpectedly refused: %q", verb, msg)
		}
	}

	conditionalProbes := map[string]struct {
		refusedArgs map[string]any
		allowedArgs map[string]any
	}{
		"grep": {
			refusedArgs: map[string]any{"query": "BL-683"},
			allowedArgs: map[string]any{"query": "slow", "kind": "rant"},
		},
		"import": {
			refusedArgs: map[string]any{"file": "t.jsonl", "tickets": true},
			allowedArgs: map[string]any{"file": "f.jsonl"},
		},
		"find": {
			refusedArgs: map[string]any{"subverb": "add", "ticket": "BL-683"},
			allowedArgs: map[string]any{"subverb": "ls"},
		},
		"rant": {
			refusedArgs: map[string]any{"subverb": "capture", "text": "x", "refs": []string{"ticket:BL-683"}},
			allowedArgs: map[string]any{"subverb": "capture", "text": "x", "prefix": "AIRA", "refs": []string{"ticket:AIRA-387"}},
		},
	}
	for _, verb := range conditionalVerbs {
		probe, ok := conditionalProbes[verb]
		if !ok {
			t.Errorf("conditional verb %q missing probe in TestSchema2VerbClassificationIsComplete", verb)
			continue
		}
		if msg, refused := entry.Guard(verb, probe.refusedArgs, ""); !refused || msg == "" {
			t.Errorf("conditional verb %q refusedArgs=%v: Guard=(%q, %v), want refused", verb, probe.refusedArgs, msg, refused)
		}
		if msg, refused := entry.Guard(verb, probe.allowedArgs, ""); refused {
			t.Errorf("conditional verb %q allowedArgs=%v: Guard unexpectedly refused: %q", verb, probe.allowedArgs, msg)
		}
	}
}

// verifies: AIRA-395
func TestSchema2GuardRefusesBeforeAnyExchange(t *testing.T) {
	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	runtimeDir := filepath.Join(base, "runtime")
	paths := daemon.Paths{
		StateHome:        stateDir,
		RuntimeDir:       runtimeDir,
		DBPath:           filepath.Join(stateDir, "state.db"),
		ConfineDBPath:    filepath.Join(stateDir, "confine.db"),
		RegistryPath:     filepath.Join(stateDir, "registry.jsonl"),
		LeaseStateDir:    filepath.Join(stateDir, "leases"),
		ConfineDetachDir: filepath.Join(stateDir, "confine"),
		SocketPath:       filepath.Join(runtimeDir, "daemon.sock"),
		LockPath:         filepath.Join(runtimeDir, "daemon.lock"),
		LegacyLockPath:   filepath.Join(stateDir, "daemon.lock"),
		StateID:          "schema2-guard-test",
	}

	// Verify ScopeFromProject sets EntryStore and EntryStoreDir only for schema 2 and omits both on the wire.
	schema2Project := app.Project{
		Root:       filepath.Join(base, "repo"),
		CommonDir:  filepath.Join(base, "repo", ".git"),
		GitDir:     filepath.Join(base, "repo", ".git"),
		ProjectID:  "proj-schema2",
		WorktreeID: "wt-schema2",
		Config: app.Config{
			Schema: 2,
			Project: app.ProjectConfig{
				Slug:     "conformance",
				IDPrefix: "FEE",
			},
			Store: &domain.EntryStoreConfig{
				Dir: "docs/ledger",
			},
		},
	}
	scope, err := daemon.ScopeFromProject(schema2Project, paths)
	if err != nil {
		t.Fatalf("ScopeFromProject(schema 2): %v", err)
	}
	if !scope.EntryStore {
		t.Fatal("ScopeFromProject(schema 2): EntryStore=false, want true")
	}
	if scope.EntryStoreDir != "docs/ledger" {
		t.Fatalf("ScopeFromProject(schema 2): EntryStoreDir=%q, want docs/ledger", scope.EntryStoreDir)
	}

	schema1Project := schema2Project
	schema1Project.Config.Schema = 1
	schema1Project.Config.Store = nil
	schema1Project.Config.Project.Prefixes = []string{"BL"}
	schema1Scope, err := daemon.ScopeFromProject(schema1Project, paths)
	if err != nil {
		t.Fatalf("ScopeFromProject(schema 1): %v", err)
	}
	if schema1Scope.EntryStore || schema1Scope.EntryStoreDir != "" {
		t.Fatalf("ScopeFromProject(schema 1): EntryStore=%v EntryStoreDir=%q, want false and empty", schema1Scope.EntryStore, schema1Scope.EntryStoreDir)
	}

	wireTrue, err := json.Marshal(scope)
	if err != nil {
		t.Fatalf("marshal schema-2 scope: %v", err)
	}
	scopeCopy := scope
	scopeCopy.EntryStore = false
	scopeCopy.EntryStoreDir = ""
	wireFalse, err := json.Marshal(scopeCopy)
	if err != nil {
		t.Fatalf("marshal schema-2 scope copy: %v", err)
	}
	if string(wireTrue) != string(wireFalse) {
		t.Fatalf("EntryStore leaked onto wire JSON:\n with true: %s\nwith false: %s", wireTrue, wireFalse)
	}
	if strings.Contains(strings.ToLower(string(wireTrue)), "entry") {
		t.Fatalf("wire JSON unexpectedly contains entry field: %s", wireTrue)
	}

	dispatcher := &daemonDispatcher{
		paths: paths,
		exchange: func(_ context.Context, _ string, frame daemon.RequestFrame) (daemon.ResponseFrame, error) {
			t.Fatalf("exchange called for refused verb %q", frame.Request.Verb)
			return daemon.ResponseFrame{}, errors.New("unreachable")
		},
		storeOpExchange: func(_ context.Context, _ string, frame daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
			t.Fatalf("storeOpExchange called for op %q", frame.Op)
			return daemon.ResponseFrame{}, errors.New("unreachable")
		},
		spawn: func() (<-chan childResult, error) {
			t.Fatal("spawn called for refused schema-2 request")
			return nil, errors.New("unreachable")
		},
	}

	entryVerbs, refusedVerbs, _, _ := entry.Schema2VerbGroups()
	requests := make([]core.Request, 0, len(entryVerbs)+len(refusedVerbs)+10)
	for _, verb := range entryVerbs {
		requests = append(requests, core.Request{Verb: verb})
	}
	for _, verb := range refusedVerbs {
		requests = append(requests, core.Request{Verb: verb})
	}
	// Typed aliases mapped by core.CanonicalVerb via ClassifyRequest.
	requests = append(requests,
		core.Request{Verb: "new", Args: map[string]any{"title": "test"}},
		core.Request{Verb: "get", Args: map[string]any{"selector": "BL-683"}},
		core.Request{Verb: "ls"},
		// Conditional refusals.
		core.Request{Verb: "grep", Args: map[string]any{"query": "BL-683"}},
		core.Request{Verb: "grep", Args: map[string]any{"query": "BL-683", "kind": "ticket"}},
		core.Request{Verb: "import", Args: map[string]any{"file": "t.jsonl", "tickets": true}},
		core.Request{Verb: "find", Args: map[string]any{"subverb": "add", "ticket": "BL-683"}},
		core.Request{Verb: "rant", Args: map[string]any{"subverb": "capture", "text": "x", "refs": []string{"ticket:BL-683"}}},
		core.Request{Verb: "rant", Args: map[string]any{"subverb": "review", "selector": "RANT-1", "outcome": "planned", "resolved_by": "ticket:BL-683"}},
	)

	ctx := context.Background()
	for _, req := range requests {
		resp := dispatcher.Dispatch(ctx, scope, req)
		if resp.OK || resp.Code != entry.CodeUnsupported || resp.Exit != 2 {
			t.Errorf("Dispatch(%q, %v) = {OK:%v Code:%q Exit:%d Error:%q}, want E_ENTRY_UNSUPPORTED exit 2",
				req.Verb, req.Args, resp.OK, resp.Code, resp.Exit, resp.Error)
		}
		if !strings.Contains(resp.Error, entry.CodeUnsupported) {
			t.Errorf("Dispatch(%q) error %q missing code %s", req.Verb, resp.Error, entry.CodeUnsupported)
		}
		if req.Verb == "ready" && !strings.Contains(resp.Error, "readiness") {
			t.Errorf("Dispatch(ready) error %q missing 'readiness'", resp.Error)
		}
		if req.Verb == "grep" && !strings.Contains(resp.Error, "-- docs/ledger") {
			t.Errorf("Dispatch(grep) error %q missing configured store.dir '-- docs/ledger'", resp.Error)
		}

		attempt := dispatcher.DispatchPalette(ctx, scope, req)
		if attempt.Send != paletteSendNotSent {
			t.Errorf("DispatchPalette(%q, %v) Send=%v, want paletteSendNotSent", req.Verb, req.Args, attempt.Send)
		}
		if attempt.Err == nil || !strings.Contains(attempt.Err.Error(), entry.CodeUnsupported) {
			t.Errorf("DispatchPalette(%q, %v) Err=%v, want %s", req.Verb, req.Args, attempt.Err, entry.CodeUnsupported)
		}
		if attempt.Response.OK || attempt.Response.Code != entry.CodeUnsupported || attempt.Response.Exit != 2 {
			t.Errorf("DispatchPalette(%q, %v) Response=%#v, want E_ENTRY_UNSUPPORTED exit 2", req.Verb, req.Args, attempt.Response)
		}
		if classified := classifyPaletteDispatch(attempt); classified.Outcome != paletteRejected {
			t.Errorf("classifyPaletteDispatch(%q) outcome=%v, want paletteRejected (text=%q)", req.Verb, classified.Outcome, classified.Text)
		}
	}

	// Assert nothing was created under stateDir or runtimeDir.
	for _, dir := range []string{stateDir, runtimeDir} {
		if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
			t.Fatalf("path %q unexpectedly exists after refused schema-2 requests (err=%v)", dir, statErr)
		}
	}

	// False-fail check: schema-1 scope and allowed schema-2 machine verbs still reach exchange.
	var exchanged []string
	passDispatcher := &daemonDispatcher{
		paths: paths,
		exchange: func(_ context.Context, _ string, frame daemon.RequestFrame) (daemon.ResponseFrame, error) {
			exchanged = append(exchanged, frame.Request.Verb)
			return daemon.ResponseFrame{OK: true, Code: "OK", Data: json.RawMessage(`{}`)}, nil
		},
	}
	if resp := passDispatcher.Dispatch(ctx, schema1Scope, core.Request{Verb: "ready"}); !resp.OK {
		t.Fatalf("schema-1 ready unexpectedly refused: %#v", resp)
	}
	if resp := passDispatcher.Dispatch(ctx, scope, core.Request{Verb: "rant", Args: map[string]any{"subverb": "ls"}}); !resp.OK {
		t.Fatalf("schema-2 rant ls unexpectedly refused: %#v", resp)
	}
	if resp := passDispatcher.Dispatch(ctx, scope, core.Request{Verb: "rant", Args: map[string]any{"subverb": "capture", "text": "x", "prefix": "AIRA", "refs": []string{"ticket:AIRA-387"}}}); !resp.OK {
		t.Fatalf("schema-2 targeted rant unexpectedly refused: %#v", resp)
	}
	if resp := passDispatcher.Dispatch(ctx, scope, core.Request{Verb: "grep", Args: map[string]any{"query": "x", "kind": "rant"}}); !resp.OK {
		t.Fatalf("schema-2 grep --kind rant unexpectedly refused: %#v", resp)
	}
	if len(exchanged) != 4 {
		t.Fatalf("exchanged=%v (len %d), want 4 allowed dispatches", exchanged, len(exchanged))
	}
}
