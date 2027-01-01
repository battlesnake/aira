package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/runner"
)

// verifies: AIRA-442 — a window is read once in its cache period and again after
// it, each window by itself; a read that outlasts the timeout is an error that is
// not kept. Mutations: one cached reply for all windows; a failure cached.
func TestTrendsCacheReadsOncePerPeriod(t *testing.T) {
	var cache trendsCache
	reads := 0
	read := func(_ context.Context, window runner.ConfineTrendsWindow, _ time.Time) (runner.ConfineTrendsResult, error) {
		reads++
		return runner.ConfineTrendsResult{Window: window.Name}, nil
	}
	hour, _ := runner.ParseConfineTrendsWindow("1h")
	day, _ := runner.ParseConfineTrendsWindow("")
	start := time.Unix(1000, 0)
	for _, step := range []struct {
		window runner.ConfineTrendsWindow
		after  time.Duration
		reads  int
	}{{hour, 0, 1}, {hour, 9 * time.Second, 1}, {day, 9 * time.Second, 2}, {hour, 10 * time.Second, 3}, {day, 60 * time.Second, 3}, {day, 69 * time.Second, 4}} {
		got, err := cache.get(step.window, start.Add(step.after), time.Minute, read)
		if err != nil || got.Window != step.window.Name || reads != step.reads {
			t.Fatalf("%s after %v: %+v %v, %d reads, want %d", step.window.Name, step.after, got, err, reads, step.reads)
		}
	}
	slow := func(ctx context.Context, _ runner.ConfineTrendsWindow, _ time.Time) (runner.ConfineTrendsResult, error) {
		<-ctx.Done()
		return runner.ConfineTrendsResult{}, ctx.Err()
	}
	later := start.Add(time.Hour)
	if _, err := cache.get(hour, later, time.Millisecond, slow); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a slow read: %v", err)
	}
	if _, err := cache.get(hour, later, time.Minute, read); err != nil || reads != 5 {
		t.Fatalf("after a failure: %v, %d reads", err, reads)
	}
}

// verifies: AIRA-442 — over the real socket: a run is in the reply, its command
// text is not; a bad window is refused; without a database the reply is
// unevaluated. Mutation: the verb missing from the server's table.
func TestConfineTrendsOverTheSocket(t *testing.T) {
	const canary = "canary-7f3a"
	paths := testPaths(t)
	server := NewServer(paths)
	if response := server.confineTrends(map[string]any{"owner": "operator"}); response.Code != "UNEVALUATED" || response.Exit != 3 {
		t.Fatalf("no database: %+v", response)
	}
	serveTiers(t, server, t.TempDir())
	now := time.Now().UnixMilli()
	if response := server.confineRun(map[string]any{"scope_id": "r1", "owner": "s", "enqueued_at_ms": now - 9000, "started_at_ms": now - 4000, "ended_at_ms": now - 1000,
		"wait_ms": 5000, "wall_ms": 3000, "admit_outcome": "waited", "wait_reason": "ram", "containment": "enforced", "terminated_by": "normal",
		"argv_preview": canary, "command_key": canary, "label": canary}); !response.OK {
		t.Fatalf("report: %+v", response)
	}
	ask := func(since string) core.Response {
		t.Helper()
		response, err := Exchange(context.Background(), paths.SocketPath, RequestFrame{Proto: ProtocolVersion, Request: core.Request{Verb: "confine-trends", Args: map[string]any{"owner": "operator", "since": since}}})
		if err != nil {
			t.Fatal(err)
		}
		return response.CoreResponse()
	}
	reply := ask("1h")
	var result runner.ConfineTrendsResult
	if err := json.Unmarshal(reply.RawData, &result); err != nil || result.Runs.Waited != 1 || result.Runs.Waits.P50MS != 5000 || strings.Contains(string(reply.RawData), canary) {
		t.Fatalf("%v: %s", err, reply.RawData)
	}
	if reply := ask("2h"); reply.OK || reply.Code != "E_CONFINE_ARGUMENT_INVALID" {
		t.Fatalf("a window that is none of the three: %+v", reply)
	}
}
