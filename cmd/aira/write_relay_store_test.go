package main

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/store"
)

func relayStoreFixture(t *testing.T) (*store.Store, daemon.WorktreeScope) {
	t.Helper()
	dispatcher, scope, _ := storeFreeDispatcherFixture(t)
	db, err := store.OpenDB(dispatcher.paths.DBPath, dispatcher.paths.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	opts := store.ScopeOptions{
		Root: scope.Root, CommonDir: scope.CommonDir, GitDir: scope.GitDir,
		ProjectID: scope.ProjectID, WorktreeID: scope.WorktreeID, ProjectSlug: scope.Slug,
		Prefixes: scope.Prefixes, ConfigDigest: scope.ConfigDigest,
	}
	if _, err := store.NewScope(db, opts); err != nil {
		t.Fatal(err)
	}
	ro, err := store.OpenReadOnly(dispatcher.paths.DBPath, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ro.Close() })
	return ro, scope
}

func validRelayedWorktreeBinding(scope daemon.WorktreeScope, ticketID string) domain.WorktreeBinding {
	return domain.WorktreeBinding{
		TicketID:     ticketID,
		WorktreeID:   scope.WorktreeID,
		RegisteredAt: "2026-12-02T10:00:00Z",
		Owner:        "session-a",
	}
}

func TestWriteRelayStoreOverridesWorktreeWriterAndBackstopsOthers(t *testing.T) {
	ro, scope := relayStoreFixture(t)
	var frames []daemon.StoreOpFrame
	relay := newWriteRelayStore(ro, scope, func(_ context.Context, frame daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
		frames = append(frames, frame)
		if frame.Op != "register-worktree-binding" {
			t.Fatalf("unexpected op %q", frame.Op)
		}
		data, err := json.Marshal(validRelayedWorktreeBinding(scope, "DEMO-1"))
		if err != nil {
			t.Fatal(err)
		}
		return daemon.ResponseFrame{OK: true, Code: "OK", Data: data}, nil
	})
	binding, err := relay.RegisterWorktreeBinding(context.Background(), domain.WorktreeBindingInput{
		TicketID: "DEMO-1", Owner: "session-a",
	})
	if err != nil || binding.TicketID != "DEMO-1" || binding.WorktreeID != scope.WorktreeID {
		t.Fatalf("binding=%+v err=%v", binding, err)
	}
	if len(frames) != 1 || frames[0].Op != "register-worktree-binding" || frames[0].Scope.WorktreeID != scope.WorktreeID {
		t.Fatalf("frames=%+v", frames)
	}
	if _, err := relay.AddQuotaSnapshot(context.Background(), domain.QuotaSnapshotInput{Provider: "openai", Source: "manual"}); err == nil {
		t.Fatal("unoverridden writer bypassed read-only embed backstop")
	}
	if _, err := relay.AddComputeEvent(context.Background(), domain.ComputeEventInput{Model: "m", Provider: "p", Source: "manual"}); err == nil {
		t.Fatal("AddComputeEvent bypassed read-only embed backstop")
	}
	if _, err := relay.AddTestReport(context.Background(), domain.TestReportInput{Format: "go-json"}); err == nil {
		t.Fatal("AddTestReport bypassed read-only embed backstop")
	}
}

func TestWriteRelayStoreOutcomeUnknownIsHonestAndNeverRetried(t *testing.T) {
	ro, scope := relayStoreFixture(t)
	calls := 0
	relay := newWriteRelayStore(ro, scope, func(context.Context, daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
		calls++
		return daemon.ResponseFrame{}, &daemon.StoreOpOutcomeUnknownError{Err: io.ErrUnexpectedEOF}
	})
	_, err := relay.RegisterWorktreeBinding(context.Background(), domain.WorktreeBindingInput{TicketID: "DEMO-1"})
	if err == nil || store.ErrorCode(err) != "U_DAEMON_OUTCOME_UNKNOWN" || !strings.Contains(err.Error(), "not retried") || calls != 1 {
		t.Fatalf("register err=%v calls=%d", err, calls)
	}
}

func TestWriteRelayStoreRejectsFailedOrMalformedResponses(t *testing.T) {
	ro, scope := relayStoreFixture(t)
	tests := []struct {
		name  string
		frame daemon.ResponseFrame
		code  string
	}{
		{name: "daemon failure", frame: daemon.ResponseFrame{Code: daemon.CodeTimeout, Error: daemon.CodeTimeout + ": unevaluated"}, code: daemon.CodeTimeout},
		{name: "missing data", frame: daemon.ResponseFrame{OK: true, Code: "OK"}, code: daemon.CodeProtocol},
		{name: "invalid data", frame: daemon.ResponseFrame{OK: true, Code: "OK", Data: json.RawMessage(`{`)}, code: daemon.CodeProtocol},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			relay := newWriteRelayStore(ro, scope, func(context.Context, daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
				return test.frame, nil
			})
			_, err := relay.RegisterWorktreeBinding(context.Background(), domain.WorktreeBindingInput{TicketID: "DEMO-1"})
			if err == nil || store.ErrorCode(err) != test.code {
				t.Fatalf("err=%v want code=%s", err, test.code)
			}
		})
	}
}

func TestWriteRelayStoreRejectsStructurallyMalformedSuccessDTOs(t *testing.T) {
	ro, scope := relayStoreFixture(t)
	tests := []struct {
		name string
		data json.RawMessage
	}{
		{name: "valid JSON empty binding", data: json.RawMessage(`{}`)},
		{name: "mismatched ticket id", data: mustMarshalRelayResult(t, validRelayedWorktreeBinding(scope, "DEMO-999"))},
		{name: "mismatched worktree id", data: mustMarshalRelayResult(t, domain.WorktreeBinding{TicketID: "DEMO-1", WorktreeID: "other", RegisteredAt: "2026-12-02T10:00:00Z"})},
		{name: "missing registered_at", data: mustMarshalRelayResult(t, domain.WorktreeBinding{TicketID: "DEMO-1", WorktreeID: scope.WorktreeID})},
		{name: "attested with empty owner", data: mustMarshalRelayResult(t, domain.WorktreeBinding{TicketID: "DEMO-1", WorktreeID: scope.WorktreeID, RegisteredAt: "2026-12-02T10:00:00Z", OwnerAttested: true})},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			relay := newWriteRelayStore(ro, scope, func(context.Context, daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
				return daemon.ResponseFrame{OK: true, Code: "OK", Data: test.data}, nil
			})
			_, err := relay.RegisterWorktreeBinding(context.Background(), domain.WorktreeBindingInput{TicketID: "DEMO-1"})
			if err == nil || store.ErrorCode(err) != daemon.CodeProtocol || !strings.Contains(err.Error(), "malformed store-op result") {
				t.Fatalf("err=%v, want %s malformed store-op result", err, daemon.CodeProtocol)
			}
		})
	}
}

func TestReconcileAndCheckRouteToDaemon(t *testing.T) {
	for _, verb := range []string{"reconcile", "check"} {
		canonical, route := core.Classify(verb, "")
		if canonical != verb || route != core.RouteDaemon {
			t.Fatalf("Classify(%q) = (%q, %v), want (%q, RouteDaemon)", verb, canonical, route, verb)
		}
	}
}

func mustMarshalRelayResult(t *testing.T, value any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
