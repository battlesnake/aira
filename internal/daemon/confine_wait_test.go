package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/runner"
)

func TestConfineWaitBlocksOnLiveScopeAndWakesOnCompletion(t *testing.T) {
	paths := testPaths(t)
	server := NewServer(paths)
	server.scopeWaitSettleGrace = 40 * time.Millisecond
	_, _ = startServer(t, server)

	scopeID := "CONFINE-build-1234-100@sess-a"
	// Seed a live granted waiter on the daemon's admission queue.
	server.admitRegistryMu.Lock()
	q, _ := server.admitQueueLocked("/sys/fs/cgroup/aira.slice")
	q.mu.Lock()
	waiter := &admitWaiter{
		scopeID:   scopeID,
		state:     admitGranted,
		accounted: true,
	}
	q.waiters = append(q.waiters, waiter)
	q.mu.Unlock()
	server.admitRegistryMu.Unlock()

	type exchangeResult struct {
		frame ResponseFrame
		err   error
	}
	done := make(chan exchangeResult, 1)
	go func() {
		frame, err := Exchange(context.Background(), paths.SocketPath, RequestFrame{
			Proto: ProtocolVersion,
			Scope: WorktreeScope{},
			Request: core.Request{
				Verb: "confine-wait",
				Args: map[string]any{
					"selector":   "build",
					"owner":      "sess-a",
					"timeout_ms": int64(5000),
				},
			},
		})
		done <- exchangeResult{frame: frame, err: err}
	}()

	// Wait briefly to ensure the waiter is subscribed and parked (not immediately failing).
	select {
	case res := <-done:
		t.Fatalf("confine-wait returned prematurely before scope exit: %+v err=%v", res.frame, res.err)
	case <-time.After(60 * time.Millisecond):
	}

	// Simulate scope release + confine-run completion event.
	server.releaseAdmitWaiter(q, waiter)
	peak := int64(96 << 20)
	server.notifyScopeRunCompleted(runner.ConfineRunReport{
		ScopeID:         scopeID,
		Owner:           "sess-a",
		Label:           "build",
		EnqueuedAtMS:    1000,
		StartedAtMS:     1010,
		EndedAtMS:       2510,
		WallMS:          1500,
		AdmitOutcome:    "immediate",
		Containment:     "enforced",
		ExitCode:        1,
		TerminatedBy:    "normal",
		CgroupPeakBytes: &peak,
	})

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("confine-wait exchange error: %v", res.err)
		}
		if !res.frame.OK || res.frame.Code != "OK" {
			t.Fatalf("confine-wait frame = %+v", res.frame)
		}
		var waitRes runner.ConfineWaitResult
		if err := json.Unmarshal(res.frame.Data, &waitRes); err != nil {
			t.Fatalf("unmarshal ConfineWaitResult: %v", err)
		}
		if waitRes.ScopeID != scopeID || waitRes.State != runner.ConfineDetachFinished {
			t.Fatalf("unexpected wait result: %+v", waitRes)
		}
		if waitRes.ExitCode == nil || *waitRes.ExitCode != 1 {
			t.Fatalf("exit_code = %v, want 1", waitRes.ExitCode)
		}
		if waitRes.PeakRSSBytes == nil || *waitRes.PeakRSSBytes != peak {
			t.Fatalf("peak_rss = %v, want %d", waitRes.PeakRSSBytes, peak)
		}
		if waitRes.ElapsedMS != 1500 {
			t.Fatalf("elapsed_ms = %d, want 1500", waitRes.ElapsedMS)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for confine-wait to wake after scope exit")
	}
}

func TestConfineWaitAlreadyExitedDetachedScopeReturnsImmediately(t *testing.T) {
	paths := testPaths(t)
	scopeID := "CONFINE-gate-777-200@sess-a"
	scopeDir := filepath.Join(paths.ConfineDetachDir, scopeID)
	if err := os.MkdirAll(scopeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stdoutPath := filepath.Join(scopeDir, "stdout")
	if err := os.WriteFile(stdoutPath, []byte("all tests passed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	exitZero := 0
	peak := int64(32 << 20)
	wallUS := int64(800_000)
	rec := runner.ConfineDetachRecord{
		Schema:     runner.ConfineDetachSchema,
		ScopeID:    scopeID,
		Name:       "gate",
		Owner:      "sess-a",
		Supervisor: runner.PIDIdentity{PID: 777},
		Phase:      runner.ConfineDetachPhaseFinished,
		Terminal:   true,
		Exit:       &exitZero,
		StdoutPath: stdoutPath,
		Status: &runner.ConfineStatus{
			TerminatedBy: runner.ConfineTerminatedNormal,
			PeakRSS:      &peak,
			WallUS:       &wallUS,
		},
	}
	encoded, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scopeDir, "record.json"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}

	server := NewServer(paths)
	_, _ = startServer(t, server)

	frame, err := Exchange(context.Background(), paths.SocketPath, RequestFrame{
		Proto: ProtocolVersion,
		Scope: WorktreeScope{},
		Request: core.Request{
			Verb: "confine-wait",
			Args: map[string]any{
				"selector": "gate",
				"owner":    "sess-a",
			},
		},
	})
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if !frame.OK {
		t.Fatalf("unexpected non-OK frame: %+v", frame)
	}
	var waitRes runner.ConfineWaitResult
	if err := json.Unmarshal(frame.Data, &waitRes); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if waitRes.ScopeID != scopeID || waitRes.ExitCode == nil || *waitRes.ExitCode != 0 || waitRes.LogPath != stdoutPath {
		t.Fatalf("unexpected already-exited result: %+v", waitRes)
	}
}

func TestConfineWaitTimeoutAndNotFound(t *testing.T) {
	paths := testPaths(t)
	server := NewServer(paths)
	_, _ = startServer(t, server)

	// Not found returns E_CONFINE_NOT_FOUND.
	nfFrame, err := Exchange(context.Background(), paths.SocketPath, RequestFrame{
		Proto: ProtocolVersion,
		Scope: WorktreeScope{},
		Request: core.Request{
			Verb: "confine-wait",
			Args: map[string]any{"selector": "missing", "owner": "sess-a"},
		},
	})
	if err != nil {
		t.Fatalf("exchange not found: %v", err)
	}
	if nfFrame.OK || nfFrame.Code != runner.CodeConfineNotFound {
		t.Fatalf("not found frame = %+v, want %s", nfFrame, runner.CodeConfineNotFound)
	}

	// Live waiter times out with E_DAEMON_TIMEOUT.
	scopeID := "CONFINE-slow-888-300@sess-a"
	server.admitRegistryMu.Lock()
	q, _ := server.admitQueueLocked("/sys/fs/cgroup/aira.slice")
	q.mu.Lock()
	q.waiters = append(q.waiters, &admitWaiter{scopeID: scopeID, state: admitGranted})
	q.mu.Unlock()
	server.admitRegistryMu.Unlock()

	toFrame, err := Exchange(context.Background(), paths.SocketPath, RequestFrame{
		Proto: ProtocolVersion,
		Scope: WorktreeScope{},
		Request: core.Request{
			Verb: "confine-wait",
			Args: map[string]any{"selector": "slow", "owner": "sess-a", "timeout_ms": int64(50)},
		},
	})
	if err != nil {
		t.Fatalf("exchange timeout: %v", err)
	}
	if toFrame.OK || toFrame.Code != CodeTimeout {
		t.Fatalf("timeout frame = %+v, want %s", toFrame, CodeTimeout)
	}
}
