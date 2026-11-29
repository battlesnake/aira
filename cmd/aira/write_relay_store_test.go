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

func TestWriteRelayStoreOverridesAllCarvedWritersAndBackstopsOthers(t *testing.T) {
	ro, scope := relayStoreFixture(t)
	var frames []daemon.StoreOpFrame
	relay := newWriteRelayStore(ro, scope, func(_ context.Context, frame daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
		frames = append(frames, frame)
		var result any
		switch frame.Op {
		case "add-test-report":
			result = daemon.RelayedTestReportResult{
				Header: validRelayedTestReportHeader("TR-9"),
				Counts: daemon.TestReportCounts{Pass: 2}, Remaining: 1,
			}
		case "add-compute-event":
			result = validComputeEventAddResult("CE-9")
		case "reconcile", "rebuild":
			return daemon.ResponseFrame{OK: true, Code: "OK"}, nil
		case "check":
			result = validCheckReport()
		default:
			t.Fatalf("unexpected op %q", frame.Op)
		}
		data, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		return daemon.ResponseFrame{OK: true, Code: "OK", Data: data}, nil
	})
	raw := []byte("raw report bytes")
	report, err := relay.AddTestReport(context.Background(), domain.TestReportInput{Raw: raw, Format: "go-json"})
	if err != nil || report.ID != "TR-9" || len(report.Report.Results) != 2 || report.Report.Results[0].Outcome != domain.OutcomePass {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	if result, err := relay.AddComputeEvent(context.Background(), domain.ComputeEventInput{}); err != nil || result.ID != "CE-9" {
		t.Fatalf("compute=%+v err=%v", result, err)
	}
	if err := relay.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := relay.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	if report, err := relay.Check(context.Background()); err != nil || report.Verdict != "pass" {
		t.Fatalf("check=%+v err=%v", report, err)
	}
	wantOps := []string{"add-test-report", "add-compute-event", "reconcile", "rebuild", "check"}
	if len(frames) != len(wantOps) {
		t.Fatalf("frames=%+v", frames)
	}
	for index, want := range wantOps {
		if frames[index].Op != want || frames[index].Scope.WorktreeID != scope.WorktreeID {
			t.Fatalf("frame[%d]=%+v want op=%s", index, frames[index], want)
		}
	}
	if !strings.EqualFold(string(frames[0].Body), string(raw)) || frames[0].BodyLen != uint64(len(raw)) || strings.Contains(string(frames[0].Payload), "raw report bytes") {
		t.Fatalf("report envelope=%+v", frames[0])
	}
	if len(frames[2].Payload) != 0 || len(frames[3].Payload) != 0 || frames[2].BodyLen != 0 || frames[3].BodyLen != 0 {
		t.Fatalf("reconcile/rebuild must be bodyless and payloadless: %+v %+v", frames[2], frames[3])
	}
	if _, err := relay.AddQuotaSnapshot(context.Background(), domain.QuotaSnapshotInput{Provider: "openai", Source: "manual"}); err == nil {
		t.Fatal("unoverridden writer bypassed read-only embed backstop")
	}
}

func TestWriteRelayStoreOutcomeUnknownIsHonestAndNeverRetried(t *testing.T) {
	ro, scope := relayStoreFixture(t)
	calls := 0
	relay := newWriteRelayStore(ro, scope, func(context.Context, daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
		calls++
		return daemon.ResponseFrame{}, &daemon.StoreOpOutcomeUnknownError{Err: io.ErrUnexpectedEOF}
	})
	_, err := relay.AddComputeEvent(context.Background(), domain.ComputeEventInput{})
	if err == nil || store.ErrorCode(err) != "U_DAEMON_OUTCOME_UNKNOWN" || !strings.Contains(err.Error(), "not retried") || calls != 1 {
		t.Fatalf("append err=%v calls=%d", err, calls)
	}
	if err := relay.Reconcile(context.Background()); err == nil || store.ErrorCode(err) != "U_DAEMON_OUTCOME_UNKNOWN" || !strings.Contains(err.Error(), "safe to re-run") || calls != 2 {
		t.Fatalf("reconcile err=%v calls=%d", err, calls)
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
			_, err := relay.Check(context.Background())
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
		call func(*writeRelayStore) error
	}{
		{
			name: "valid JSON empty test report result",
			data: json.RawMessage(`{}`),
			call: func(relay *writeRelayStore) error {
				_, err := relay.AddTestReport(context.Background(), domain.TestReportInput{})
				return err
			},
		},
		{
			name: "valid JSON empty compute result",
			data: json.RawMessage(`{}`),
			call: func(relay *writeRelayStore) error {
				_, err := relay.AddComputeEvent(context.Background(), domain.ComputeEventInput{})
				return err
			},
		},
		{
			name: "valid JSON empty check result",
			data: json.RawMessage(`{}`),
			call: func(relay *writeRelayStore) error {
				_, err := relay.Check(context.Background())
				return err
			},
		},
		{
			name: "negative test result count",
			data: mustMarshalRelayResult(t, daemon.RelayedTestReportResult{
				Header: validRelayedTestReportHeader("TR-1"), Counts: daemon.TestReportCounts{Pass: -1}, Remaining: 1,
			}),
			call: func(relay *writeRelayStore) error {
				_, err := relay.AddTestReport(context.Background(), domain.TestReportInput{})
				return err
			},
		},
		{
			name: "huge test result count",
			data: mustMarshalRelayResult(t, daemon.RelayedTestReportResult{
				Header: validRelayedTestReportHeader("TR-1"), Counts: daemon.TestReportCounts{Pass: maxRelayedTestResults + 1}, Remaining: 1,
			}),
			call: func(relay *writeRelayStore) error {
				_, err := relay.AddTestReport(context.Background(), domain.TestReportInput{})
				return err
			},
		},
		{
			name: "negative compute retention count",
			data: func() json.RawMessage {
				result := validComputeEventAddResult("CE-1")
				result.EvictedCount = -1
				return mustMarshalRelayResult(t, result)
			}(),
			call: func(relay *writeRelayStore) error {
				_, err := relay.AddComputeEvent(context.Background(), domain.ComputeEventInput{})
				return err
			},
		},
		{
			name: "check finding lengths exceed bound",
			data: func() json.RawMessage {
				report := validCheckReport()
				report.Verdict = "fail"
				report.Dimensions["rebuild-integrity"] = "fail"
				report.Findings = make([]store.CheckFinding, daemon.MaxRelayedFindings+1)
				for index := range report.Findings {
					report.Findings[index] = store.CheckFinding{Code: "E_TEST", Kind: "fail"}
				}
				report.FindingCounts["findings"] = uint(len(report.Findings))
				return mustMarshalRelayResult(t, report)
			}(),
			call: func(relay *writeRelayStore) error {
				_, err := relay.Check(context.Background())
				return err
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			relay := newWriteRelayStore(ro, scope, func(context.Context, daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
				return daemon.ResponseFrame{OK: true, Code: "OK", Data: test.data}, nil
			})
			err := test.call(relay)
			if err == nil || store.ErrorCode(err) != daemon.CodeProtocol || !strings.Contains(err.Error(), "malformed store-op result") {
				t.Fatalf("err=%v, want %s malformed store-op result", err, daemon.CodeProtocol)
			}
		})
	}
}

func TestWriteRelayStoreAcceptsRemainingAboveConfiguredMax(t *testing.T) {
	ro, scope := relayStoreFixture(t)
	scope.MaxReports = 1
	data := mustMarshalRelayResult(t, daemon.RelayedTestReportResult{
		Header:    validRelayedTestReportHeader("TR-pinned"),
		Counts:    daemon.TestReportCounts{Pass: 1},
		Remaining: 2,
	})
	relay := newWriteRelayStore(ro, scope, func(context.Context, daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
		return daemon.ResponseFrame{OK: true, Code: "OK", Data: data}, nil
	})

	result, err := relay.AddTestReport(context.Background(), domain.TestReportInput{})
	if err != nil || result.Remaining != 2 {
		t.Fatalf("result=%+v err=%v", result, err)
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

func validRelayedTestReportHeader(id string) daemon.RelayedTestReportHeader {
	return daemon.NewRelayedTestReportHeader(domain.TestReport{
		ID: id, At: "2026-08-18T10:00:00Z", AtSeq: 1,
		Commit: "abc", SuiteID: "unit", Config: "cfg", EnvDigest: "env", Shard: "1/1",
		ParserComplete: true, Format: "go-json", SourceDigest: "sha256:test",
	})
}

func validComputeEventAddResult(id string) store.ComputeEventAddResult {
	event := domain.ComputeEvent{
		ID: id, Model: "gpt-test", Provider: "openai", At: "2026-08-18T10:00:00Z",
		Source: "manual", Conservation: domain.ConservationUnevaluated, AtSeq: 1,
	}
	return store.ComputeEventAddResult{ID: id, Event: event, Remaining: 1}
}

func validCheckReport() store.CheckReport {
	return store.CheckReport{
		Verdict: "pass", Dimensions: map[string]string{"rebuild-integrity": "pass"},
		FindingCounts: map[string]uint{"findings": 0, "warnings": 0, "unevaluated_findings": 0},
	}
}

func TestWriteRelayStoreMapsCheckFindingsOmitted(t *testing.T) {
	ro, scope := relayStoreFixture(t)
	want := store.CheckReport{
		Verdict: "fail", Dimensions: map[string]string{"traceability": "fail"},
		Findings:      []store.CheckFinding{{Code: "E_TRACE", Kind: "fail"}},
		FindingCounts: map[string]uint{"findings": 9, "warnings": 0, "unevaluated_findings": 0}, FindingsOmitted: 8,
	}
	relay := newWriteRelayStore(ro, scope, func(context.Context, daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
		data, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		return daemon.ResponseFrame{OK: true, Code: "OK", Data: data}, nil
	})
	got, err := relay.Check(context.Background())
	if err != nil || got.FindingsOmitted != want.FindingsOmitted || got.FindingCounts["findings"] != 9 || len(got.Findings) != 1 {
		t.Fatalf("mapped check=%+v err=%v", got, err)
	}
}

func TestStoreTouchingCarvedVerbCompletenessUsesExpectedRelayOps(t *testing.T) {
	ro, scope := relayStoreFixture(t)
	var frames []daemon.StoreOpFrame
	relay := newWriteRelayStore(ro, scope, func(_ context.Context, frame daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
		frames = append(frames, frame)
		var result any
		switch frame.Op {
		case "reconcile", "rebuild":
			return daemon.ResponseFrame{OK: true, Code: "OK"}, nil
		case "check":
			result = validCheckReport()
		default:
			t.Fatalf("unexpected op %q", frame.Op)
		}
		data, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		return daemon.ResponseFrame{OK: true, Code: "OK", Data: data}, nil
	})
	dispatch := core.New(relay)
	tests := []struct {
		name    string
		request core.Request
		ops     []string
	}{
		{name: "reconcile rebuild", request: core.Request{Verb: "reconcile", Args: map[string]any{"rebuild": true}}, ops: []string{"reconcile", "rebuild"}},
		{name: "check is write", request: core.Request{Verb: "check", Args: map[string]any{}}, ops: []string{"check"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			canonical, route := core.ClassifyRequest(test.request)
			if route != core.RouteClient || core.StoreFreeCarved(canonical, test.request.Args) {
				t.Fatalf("fixture classification canonical=%s route=%v", canonical, route)
			}
			before := len(frames)
			_ = dispatch.Do(context.Background(), test.request)
			got := frames[before:]
			if len(got) != len(test.ops) {
				t.Fatalf("ops=%v want=%v", opNames(got), test.ops)
			}
			for index, want := range test.ops {
				if got[index].Op != want {
					t.Fatalf("ops=%v want=%v", opNames(got), test.ops)
				}
			}
		})
	}
}

func TestWriteRelayStorePreservesDaemonCodesAtLiveBranchSites(t *testing.T) {
	ro, scope := relayStoreFixture(t)
	var ops []string
	relay := newWriteRelayStore(ro, scope, func(_ context.Context, frame daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
		ops = append(ops, frame.Op)
		if frame.Op == "rebuild" {
			return daemon.ResponseFrame{Code: "U_INDEX_UNESTABLISHED", Error: "projection changed during rebuild"}, nil
		}
		return daemon.ResponseFrame{OK: true, Code: "OK"}, nil
	})
	response := core.New(relay).Do(context.Background(), core.Request{
		Verb: "reconcile", Args: map[string]any{"rebuild": true},
	})
	if !response.OK || response.Code != "UNEVALUATED" || strings.Join(ops, ",") != "reconcile,rebuild" {
		t.Fatalf("response=%+v ops=%v", response, ops)
	}
}

func opNames(frames []daemon.StoreOpFrame) []string {
	result := make([]string, len(frames))
	for index := range frames {
		result[index] = frames[index].Op
	}
	return result
}
