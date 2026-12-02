package main

import (
	"context"
	"encoding/json"
	"testing"

	"aira/internal/core"
	"aira/internal/daemon"
)

type tuiFakeDispatcher struct {
	responses []core.Response
	requests  []core.Request
}

func (d *tuiFakeDispatcher) Dispatch(_ context.Context, _ daemon.WorktreeScope, request core.Request) core.Response {
	copyRequest := request
	copyRequest.Args = make(map[string]any, len(request.Args))
	for key, value := range request.Args {
		copyRequest.Args[key] = value
	}
	d.requests = append(d.requests, copyRequest)
	if len(d.responses) == 0 {
		return core.Response{Code: "E_FAKE_EMPTY"}
	}
	response := d.responses[0]
	d.responses = d.responses[1:]
	return response
}

func TestDecodeTUIResponseOKCodeAndMalformed(t *testing.T) {
	var target listEnvelope
	if code := decodeTUIResponse(core.Response{OK: true, Code: "OK", RawData: json.RawMessage(`{"total":1,"rows":[{"id":"AIRA-1"}]}`)}, &target); code != "" || target.Total != 1 {
		t.Fatalf("decoded target=%#v code=%q", target, code)
	}
	if code := decodeTUIResponse(core.Response{OK: false, Code: "E_NOT_FOUND", RawData: json.RawMessage(`{"total":1}`)}, &target); code != "E_NOT_FOUND" {
		t.Fatalf("non-OK code=%q", code)
	}
	if code := decodeTUIResponse(core.Response{OK: true, Code: "OK", RawData: json.RawMessage(`{"rows":`)}, &target); code != tuiDecodeError {
		t.Fatalf("malformed code=%q", code)
	}
	if code := decodeTUIResponse(core.Response{OK: true, Code: "OK", RawData: json.RawMessage(`null`)}, &target); code != tuiDecodeError {
		t.Fatalf("null data code=%q", code)
	}
}

func TestFetchReadyPanelAcceptsMissingOptionalEnvelopeKeys(t *testing.T) {
	// Rows with ready:true, ready:false, and NO ready field; distribution/truncated
	// keys absent (empty footer). Critically, an ABSENT ready field renders
	// UNEVALUATED, never a fabricated "no".
	dispatcher := &tuiFakeDispatcher{responses: []core.Response{{OK: true, Code: "OK", RawData: json.RawMessage(
		`{"total":3,"rows":[{"id":"AIRA-1","ready":true},{"id":"AIRA-2","ready":false},{"id":"AIRA-3"}]}`)}}}
	result := fetchTUIView(context.Background(), dispatcher, daemon.WorktreeScope{}, viewReady, 7)
	if result.Code != "" || result.Generation != 7 || len(result.Model.Rows) != 3 || result.Model.Footer != "" {
		t.Fatalf("fetch result=%#v", result)
	}
	if len(dispatcher.requests) != 1 || dispatcher.requests[0].Verb != "ready" {
		t.Fatalf("requests=%#v", dispatcher.requests)
	}
	// Ready column is index 4 (ID, Status, Kind, Severity, Ready, Verdict).
	want := []string{"yes", "no", "UNEVALUATED"}
	for i, expected := range want {
		if got := result.Model.Rows[i].Cells[4]; got != expected {
			t.Fatalf("row %d ready cell=%q want %q (absent ready must be UNEVALUATED, not a fabricated no)", i, got, expected)
		}
	}
	if result.Model.Rows[2].Style != "unevaluated" {
		t.Fatalf("absent-ready row must carry the unevaluated style: %#v", result.Model.Rows[2])
	}
}

func TestFetchInsightsKeepsPerTileErrorsInOneGeneration(t *testing.T) {
	dispatcher := &tuiFakeDispatcher{responses: []core.Response{
		{OK: true, Code: "OK", RawData: json.RawMessage(`[{"name":"wip"},{"name":"quota"}]`)},
		{OK: true, Code: "OK", RawData: json.RawMessage(`{"name":"wip","kind":"count","value":2,"unevaluated":false}`)},
		{OK: false, Code: "E_CONFIG_INVALID"},
	}}
	result := fetchTUIView(context.Background(), dispatcher, daemon.WorktreeScope{}, viewInsights, 11)
	if result.Code != "" || result.Generation != 11 || len(result.Model.Tiles) != 2 || result.Model.Tiles[1].ErrorCode != "E_CONFIG_INVALID" {
		t.Fatalf("fetch result=%#v", result)
	}
	for _, request := range dispatcher.requests[1:] {
		if request.Verb != "insights" || request.Args["subverb"] != "show" {
			t.Fatalf("request=%#v", request)
		}
	}
}

func TestFetchBoardDataUsesSingleListRPC(t *testing.T) {
	dispatcher := &tuiFakeDispatcher{responses: []core.Response{
		{OK: true, Code: "OK", Warnings: []string{"W_STALE_INDEX"}, RawData: json.RawMessage(`{
			"total": 60, "truncated": true,
			"distribution": {"planned": 2, "in-progress": 5, "done": 53},
			"rows": [
				{"id": "AIRA-1", "status": "planned", "title": "one"},
				{"id": "AIRA-2", "status": "planned", "title": "two"},
				{"id": "AIRA-3", "status": "in-progress", "title": "wip"}
			]
		}`)},
		{OK: true, Code: "OK", Warnings: []string{"W_STALE_INDEX"}, RawData: json.RawMessage(`{"total": 1, "rows": [{"id": "AIRA-1", "ready": true}]}`)},
		{OK: true, Code: "OK", RawData: json.RawMessage(`{"total": 0, "rows": []}`)},
		{OK: true, Code: "OK", RawData: json.RawMessage(`{"verdict": "ok", "scopes": []}`)},
	}}
	data := fetchBoardData(context.Background(), dispatcher, daemon.WorktreeScope{})
	if len(dispatcher.requests) != 4 {
		t.Fatalf("expected 4 RPCs (list, ready, lease, confine-list), got %d: %#v", len(dispatcher.requests), dispatcher.requests)
	}
	if dispatcher.requests[0].Verb != "list" || len(dispatcher.requests[0].Args) != 0 {
		t.Fatalf("first request must be unfiltered list, got %#v", dispatcher.requests[0])
	}
	if len(data.Warnings) != 1 || data.Warnings[0] != "W_STALE_INDEX" {
		t.Fatalf("expected deduped warnings, got %v", data.Warnings)
	}
	byStatus := map[string]boardColumnFetch{}
	for _, col := range data.Columns {
		byStatus[col.Status] = col
	}
	if col := byStatus["planned"]; col.Total != 2 || len(col.Rows) != 2 || col.Truncated {
		t.Fatalf("planned column = %#v, want total=2 len=2 truncated=false", col)
	}
	if col := byStatus["in-progress"]; col.Total != 5 || len(col.Rows) != 1 || !col.Truncated {
		t.Fatalf("in-progress column = %#v, want total=5 len=1 truncated=true", col)
	}
	if col := byStatus["done"]; col.Total != 53 || len(col.Rows) != 0 || !col.Truncated {
		t.Fatalf("done column = %#v, want total=53 len=0 truncated=true", col)
	}
	if col := byStatus["draft"]; col.Total != 0 || len(col.Rows) != 0 || col.Truncated {
		t.Fatalf("draft column = %#v, want total=0 len=0 truncated=false", col)
	}
}
