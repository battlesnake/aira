//go:build linux

package daemon

import (
	"context"
	"database/sql"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aira/internal/runner"
	"aira/internal/store"
)

// AIRA-449 worker-lease recording on both paths that end a worker lease (the fresh
// admission and the re-declare), through endWorkerLease. A temp slice directory with a
// written cpu.stat stands in for the cgroup, so none of these needs cgroup delegation;
// TestWorkerLeaseEndRecordsTheRealScopeCPU checks the real interface.

type workerRunRow struct {
	scope, parent string
	wall, cpu     sql.NullInt64
}

// workerRunServer is a worker-admit server with a state DB, and a scope kill that
// removes the scope's directory as the real cgroup.kill + rmdir does, so a CPU read
// after the teardown finds nothing.
func workerRunServer(t *testing.T) (*Server, string, func() []workerRunRow, *killRecorder) {
	t.Helper()
	slice := t.TempDir()
	server := workerAdmitServer(t, slice, 64*workerTestMiB)
	server.peerCredential = func(net.Conn) (int, int, error) { return os.Geteuid(), os.Getpid(), nil }
	server.peerInScope = func(int, string) bool { return true }
	rec := &killRecorder{}
	record := rec.fn()
	server.workerScopeKill = func(ctx context.Context, slicePath, scopeID string) error {
		if dir := runner.WorkerScopeChildPath(slicePath, scopeID); dir != "" {
			_ = os.RemoveAll(dir)
		}
		return record(ctx, slicePath, scopeID)
	}
	dbPath := filepath.Join(t.TempDir(), "state.db")
	db, err := store.OpenDB(dbPath, filepath.Join(t.TempDir(), "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	server.db = db
	rows := func() []workerRunRow {
		t.Helper()
		conn, err := sql.Open("sqlite", store.ConfineDBPathFor(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		res, err := conn.Query(`SELECT scope_id, parent_scope_id, wall_ms, cpu_usec FROM confine_worker_runs ORDER BY scope_id`)
		if err != nil {
			if strings.Contains(err.Error(), "no such table") {
				return nil
			}
			t.Fatal(err)
		}
		defer res.Close()
		var out []workerRunRow
		for res.Next() {
			var r workerRunRow
			if err := res.Scan(&r.scope, &r.parent, &r.wall, &r.cpu); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		if err := res.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	return server, slice, rows, rec
}

func writeWorkerCPUStat(t *testing.T, slice, scopeID, body string) {
	t.Helper()
	dir := runner.WorkerScopeChildPath(slice, scopeID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func grantRecordedWorker(t *testing.T, server *Server, slice string) (string, net.Conn, chan struct{}) {
	t.Helper()
	outer := filepath.Join(slice, ".aira-"+workerTestParentScopeID)
	resp, client, done := startWorkerAdmit(t, server, workerArgs(outer, workerTestMiB, false, 0))
	if resp.State != runner.WorkerAdmitStateGranted {
		t.Fatalf("resp=%+v", resp)
	}
	return strings.TrimPrefix(filepath.Base(resp.ScopePath), ".aira-"), client, done
}

func reDeclareWorker(t *testing.T, server *Server, scopeID string, cores uint32) (net.Conn, chan struct{}) {
	t.Helper()
	frame, err := encodeReDeclareFrame(reDeclareRecord{ScopeID: scopeID, RAMBytes: uint64(workerTestMiB), CPUCores: cores, ParentScopeID: workerTestParentScopeID})
	if err != nil {
		t.Fatal(err)
	}
	conn, done := driveReDeclare(t, server, frame)
	readReDeclareAck(t, conn)
	return conn, done
}

// verifies: AIRA-449 — the fresh path records the scope's usage_usec exactly, read
// before the teardown (the kill here removes the directory), with the parent scope id
// and a wall; a true 0 is stored as 0.
func TestWorkerRunFreshPathRecordsTheScopeCPU(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want int64
	}{
		"usage":     {"usage_usec 1234567\nuser_usec 1000000\nsystem_usec 234567\n", 1234567},
		"true zero": {"usage_usec 0\n", 0},
	} {
		t.Run(name, func(t *testing.T) {
			server, slice, rows, rec := workerRunServer(t)
			scopeID, client, done := grantRecordedWorker(t, server, slice)
			writeWorkerCPUStat(t, slice, scopeID, tc.body)
			_ = client.Close()
			awaitReturn(t, done, "handler")
			got := rows()
			if len(got) != 1 || got[0].scope != scopeID || got[0].parent != workerTestParentScopeID ||
				!got[0].cpu.Valid || got[0].cpu.Int64 != tc.want || !got[0].wall.Valid || rec.count() != 1 {
				t.Fatalf("rows=%+v kills=%d, want one row with cpu %d, a wall, one kill", got, rec.count(), tc.want)
			}
		})
	}
}

// verifies: AIRA-449 — a cpu.stat that cannot be read (the scope removed first, or no
// usable usage_usec line) is stored as NULL (unevaluated), never 0; the wall is still
// recorded.
func TestWorkerRunUnreadCPUIsNullNotZero(t *testing.T) {
	for name, body := range map[string]string{
		"no scope dir":  "",
		"garbage":       "usage_usec nope\n",
		"negative":      "usage_usec -5\n",
		"no usage line": "user_usec 5\n",
	} {
		t.Run(name, func(t *testing.T) {
			server, slice, rows, _ := workerRunServer(t)
			scopeID, client, done := grantRecordedWorker(t, server, slice)
			if body != "" {
				writeWorkerCPUStat(t, slice, scopeID, body)
			}
			_ = client.Close()
			awaitReturn(t, done, "handler")
			got := rows()
			if len(got) != 1 || got[0].cpu.Valid || !got[0].wall.Valid {
				t.Fatalf("rows=%+v, want one row with NULL cpu and a wall", got)
			}
		})
	}
}

// verifies: AIRA-449 — a daemon stop neither kills nor records a worker, on the fresh
// path and on a lease established by a re-declare after a restart.
func TestWorkerRunStoppingRecordsNothing(t *testing.T) {
	t.Run("fresh", func(t *testing.T) {
		server, slice, rows, rec := workerRunServer(t)
		scopeID, client, done := grantRecordedWorker(t, server, slice)
		defer client.Close()
		writeWorkerCPUStat(t, slice, scopeID, "usage_usec 777\n")
		close(server.stopping)
		awaitReturn(t, done, "handler")
		if got := rows(); len(got) != 0 || rec.count() != 0 {
			t.Fatalf("rows=%+v kills=%d, want none on stopping", got, rec.count())
		}
	})
	t.Run("re-declared", func(t *testing.T) {
		server, slice, rows, rec := workerRunServer(t)
		scopeID := runner.MintWorkerScopeID(8, workerTestParentPID, "")
		writeWorkerCPUStat(t, slice, scopeID, "usage_usec 31337\n")
		conn, done := reDeclareWorker(t, server, scopeID, 1)
		defer conn.Close()
		close(server.stopping)
		awaitReturn(t, done, "handler")
		if got := rows(); len(got) != 0 || rec.count() != 0 {
			t.Fatalf("rows=%+v kills=%d, want none on stopping", got, rec.count())
		}
	})
}

// verifies: AIRA-449 — after a live re-anchor, the stale connection's EOF records
// nothing (it discharged nothing); the anchor's EOF, on the re-declare path, records the
// scope's CPU read before the teardown, and an unevaluated (NULL) wall.
func TestWorkerRunReanchorRecordsOnlyTheAnchor(t *testing.T) {
	server, slice, rows, rec := workerRunServer(t)
	scopeID, conn1, done1 := grantRecordedWorker(t, server, slice)
	writeWorkerCPUStat(t, slice, scopeID, "usage_usec 4242\n")
	conn2, done2 := reDeclareWorker(t, server, scopeID, 1)
	_ = conn1.Close()
	awaitReturn(t, done1, "stale handler")
	if got := rows(); len(got) != 0 || rec.count() != 0 {
		t.Fatalf("stale EOF recorded %+v with %d kills, want nothing", got, rec.count())
	}
	writeWorkerCPUStat(t, slice, scopeID, "usage_usec 9000\n")
	_ = conn2.Close()
	awaitReturn(t, done2, "anchor handler")
	got := rows()
	if len(got) != 1 || got[0].scope != scopeID || got[0].parent != workerTestParentScopeID ||
		!got[0].cpu.Valid || got[0].cpu.Int64 != 9000 || got[0].wall.Valid || rec.count() != 1 {
		t.Fatalf("rows=%+v kills=%d, want cpu 9000, NULL wall, one kill", got, rec.count())
	}
}

// verifies: AIRA-449 — a worker lease established by a re-declare after a restart
// (no live lease) records its CPU, read before the teardown, and a NULL wall on EOF.
func TestWorkerRunEstablishedAfterRestartRecords(t *testing.T) {
	server, slice, rows, rec := workerRunServer(t)
	scopeID := runner.MintWorkerScopeID(7, workerTestParentPID, "")
	writeWorkerCPUStat(t, slice, scopeID, "usage_usec 31337\n")
	conn, done := reDeclareWorker(t, server, scopeID, 2)
	if ids := grantedWaiterScopeIDs(t, server, slice); len(ids) != 1 {
		t.Fatalf("granted=%v, want the re-declared lease", ids)
	}
	_ = conn.Close()
	awaitReturn(t, done, "handler")
	got := rows()
	if len(got) != 1 || got[0].scope != scopeID || got[0].parent != workerTestParentScopeID ||
		!got[0].cpu.Valid || got[0].cpu.Int64 != 31337 || got[0].wall.Valid || rec.count() != 1 {
		t.Fatalf("rows=%+v kills=%d, want cpu 31337, NULL wall, one kill", got, rec.count())
	}
}

// verifies: AIRA-449 — endWorkerLease, the one end of a worker lease on both paths,
// neither kills nor records when the daemon is stopping as the holder's EOF arrives (the
// outer select may take the EOF first), nor when the release discharged nothing; it still
// releases in both cases.
func TestEndWorkerLeaseStoppingOrStaleKillsAndRecordsNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		stopping, discharged bool
	}{
		"stopping":       {stopping: true, discharged: true},
		"stale":          {discharged: false},
		"anchor, normal": {discharged: true},
	} {
		t.Run(name, func(t *testing.T) {
			server, slice, rows, rec := workerRunServer(t)
			scopeID := runner.MintWorkerScopeID(9, workerTestParentPID, "")
			writeWorkerCPUStat(t, slice, scopeID, "usage_usec 555\n")
			if tc.stopping {
				close(server.stopping)
			}
			released := 0
			server.endWorkerLease(slice, scopeID, workerTestParentScopeID, time.Time{}, func() bool { released++; return tc.discharged })
			want := 0
			if tc.discharged && !tc.stopping {
				want = 1
			}
			if got := rows(); len(got) != want || rec.count() != want || released != 1 {
				t.Fatalf("rows=%+v kills=%d releases=%d, want %d row(s), %d kill(s), 1 release", got, rec.count(), released, want, want)
			}
		})
	}
}
