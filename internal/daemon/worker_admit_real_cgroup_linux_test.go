//go:build linux

package daemon

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"aira/internal/cgrouptest"
	"aira/internal/runner"
	"aira/internal/store"
)

// realOuterParentPID is the parent supervisor pid embedded in realOuterScope's
// canonical confine id; Task 1 copies it into each worker scope NAME, so the
// tests assert the worker name carries THIS pid.
const realOuterParentPID = 111111

// realOuterScope builds a delegated, memory-controlled parent (the stand-in for
// aira.slice) holding a canonical-confine-id outer scope, and returns BOTH. The
// outer directory is a CANONICAL confine scope id (Task 1): the daemon parses the
// parent supervisor pid out of it to mint the worker scope name, and refuses a
// worker whose parent scope id does not parse. S2a §4: worker scopes are created as
// SIBLINGS under the parent (the resolved slice), not nested under outer, so the
// PARENT carries +memory (worker children expose memory.max/memory.oom.group there);
// the daemon must be pointed at `parent` as its slice.
func realOuterScope(t *testing.T) (outer, parent string) {
	t.Helper()
	parent = cgrouptest.IsolatedScopeParent(t)
	if err := os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte("+memory"), 0o644); err != nil {
		cgrouptest.SkipOrFailRealCgroup(t, "memory controller not delegated to %s: %v", parent, err)
	}
	outer = filepath.Join(parent, ".aira-CONFINE-outer-111111-1")
	if err := os.Mkdir(outer, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outer, "cgroup.subtree_control"), []byte("+memory"), 0o644); err != nil {
		cgrouptest.SkipOrFailRealCgroup(t, "cannot delegate memory into the outer scope: %v", err)
	}
	return outer, parent
}

// realWorkerAdmitServer builds a server that admits worker leases through the REAL
// runner.CreateWorkerScope, creating each worker scope as a SIBLING under slicePath
// (the resolved slice — pass the real `parent`), with only the slice memory reading
// stubbed so the admission arithmetic is deterministic. (S2a: worker ids are unique
// by construction, so there is no longer an id re-seed readdir; and S2a §4 places
// worker scopes under the slice, not the outer scope.)
func realWorkerAdmitServer(t *testing.T, slicePath string, sliceMax int64) *Server {
	t.Helper()
	server := NewServer(Paths{})
	server.stopping = make(chan struct{})
	server.admitPollInterval = 5 * time.Millisecond
	server.admitSliceHeadroomBase = 0
	server.admitSliceHeadroomSupervisor = 0
	server.admitResolveSlice = func(string) (string, bool, string) { return slicePath, true, "" }
	server.admitReadMemory = func(string) (int64, int64, int64, bool, string) { return 0, sliceMax, 0, true, "" }
	server.readCPUCores = func() int { return 64 }
	// workerScopeCreate stays at its production default: the worker scope is really
	// created under `outer` via runner.CreateWorkerScope.
	return server
}

// verifies: AIRA-39 — creating worker scopes must not leak file descriptors. The
// daemon (long-lived) calls runner.CreateWorkerScope once per aitest worker, so an
// unclosed directory FD accumulates until a finalizer happens to run.
func TestCreatingWorkerScopesDoesNotLeakFileDescriptors(t *testing.T) {
	outer, parent := realOuterScope(t)
	server := realWorkerAdmitServer(t, parent, 1<<40)
	openFDs := func() int {
		t.Helper()
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			cgrouptest.SkipOrFailRealCgroup(t, "cannot count open fds: %v", err)
		}
		return len(entries)
	}
	grantAndRelease := func() {
		t.Helper()
		resp, client, done := startWorkerAdmit(t, server, workerArgs(outer, 1<<20, false, 0))
		if resp.State != runner.WorkerAdmitStateGranted {
			t.Fatalf("resp=%+v", resp)
		}
		_ = client.Close()
		waitClosed(t, done, "worker handler to return on EOF")
	}

	// One warm-up create first: the very first call can legitimately open long-lived
	// things (the cgroup mount lookup), which is not the leak.
	grantAndRelease()

	// GC OFF for the measurement: a leaked *os.File is closed by its finalizer, which
	// only runs after a GC, so with GC enabled this would measure whether a
	// collection happened rather than whether the FD leaked.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))

	const creations = 30
	before := openFDs()
	for i := 0; i < creations; i++ {
		grantAndRelease()
	}
	if growth := openFDs() - before; growth > 5 {
		t.Fatalf("open fds grew by %d across %d worker-scope creations (before=%d): the cgroup directory FD is not being closed",
			growth, creations, before)
	}
}

// verifies: S15 end to end against a real cgroup — a worker-admit CLAIM makes the
// daemon create the worker scope itself, the grant names the scope it created, the
// kernel really carries the granted memory.max and memory.oom.group, the unified
// ledger charges the reserve, and the holder's EOF both frees the ledger IMMEDIATELY
// AND makes the daemon cgroup.kill+rmdir the sibling worker scope (S2a §16b — with the
// worker a sibling under the slice, nothing above it kills it on relay death, so the
// daemon tears the scope down itself on the relay's peer-EOF).
func TestWorkerAdmitCreatesARealWorkerScopeAndEOFFreesTheLedger(t *testing.T) {
	outer, parent := realOuterScope(t)
	const sliceMax = 128 << 20
	const request = 32 << 20
	server := realWorkerAdmitServer(t, parent, sliceMax)

	resp, client, done := startWorkerAdmit(t, server, workerArgs(outer, request, false, 0))
	if resp.State != runner.WorkerAdmitStateGranted {
		t.Fatalf("resp=%+v", resp)
	}
	// S2a §4: the granted scope is a first-class confine SIBLING under the parent
	// (the resolved slice), whose name embeds the PARENT supervisor pid (Task 1),
	// not a `.aira-worker-N` child nested under outer.
	if dir := filepath.Dir(resp.ScopePath); dir != parent {
		t.Fatalf("ScopePath=%q is a child of %q, want the resolved slice %q", resp.ScopePath, dir, parent)
	}
	base := strings.TrimPrefix(filepath.Base(resp.ScopePath), ".aira-")
	if nm, pid, _, _, ok := runner.ParseConfineScopeID(base); !ok || !strings.HasPrefix(nm, "aitest-w") || pid != realOuterParentPID {
		t.Fatalf("worker scope name %q (from %q) is not a parseable aitest-w id with parent pid %d", base, resp.ScopePath, realOuterParentPID)
	}
	if info, err := os.Stat(resp.ScopePath); err != nil || !info.IsDir() {
		t.Fatalf("the granted scope does not exist on the real tree: stat %q: %v", resp.ScopePath, err)
	}
	for _, check := range []struct{ file, want string }{
		{file: "memory.max", want: "33554432"},
		{file: "memory.oom.group", want: "1"},
	} {
		data, err := os.ReadFile(filepath.Join(resp.ScopePath, check.file))
		if err != nil || strings.TrimSpace(string(data)) != check.want {
			t.Fatalf("%s=%q err=%v, want %q", check.file, data, err, check.want)
		}
	}
	// The unified ledger charges the reserve while the lease is held.
	if out, _, jobs := sliceLedger(t, server, parent); out != request || jobs != 1 {
		t.Fatalf("ledger outstanding=%d jobs=%d, want (%d, 1)", out, jobs, request)
	}

	// The holder's EOF frees the ledger IMMEDIATELY...
	_ = client.Close()
	waitClosed(t, done, "worker handler to return on EOF")
	if out, _, jobs := sliceLedger(t, server, parent); out != 0 || jobs != 0 {
		t.Fatalf("ledger outstanding=%d jobs=%d after EOF, want released (0, 0)", out, jobs)
	}
	// ...AND the daemon TEARS DOWN the worker's sibling scope on that same EOF (S2a
	// §16b — an intended behaviour change from v0.5). With workers as SIBLINGS under
	// the slice, nothing above a worker kills it on relay death, so the daemon
	// cgroup.kills + rmdirs the scope itself. The rmdir runs in the handler right after
	// the release (before `done` closes, which waitClosed already awaited), so the
	// directory must be GONE.
	if _, err := os.Stat(resp.ScopePath); !os.IsNotExist(err) {
		t.Fatalf("the worker scope still exists after EOF (stat err=%v); the daemon must cgroup.kill+rmdir the sibling scope on the relay's peer-EOF (§16b)", err)
	}
}

// verifies: AIRA-449 — against a real cgroup, the daemon records a worker lease's CPU
// and wall when the lease ends: a process moved into the granted worker scope burns CPU,
// the relay's EOF releases the lease and removes the scope, and the recorded usage is
// the scope's own (at least most of what the burner's rusage says, read before the
// rmdir, since the scope is gone afterwards), with the parent scope id it was admitted
// under and its grant-time slot. No client field carries any of it.
func TestWorkerLeaseEndRecordsTheRealScopeCPU(t *testing.T) {
	outer, parent := realOuterScope(t)
	server := realWorkerAdmitServer(t, parent, 1<<40)
	dbPath := filepath.Join(t.TempDir(), "state.db")
	db, err := store.OpenDB(dbPath, filepath.Join(t.TempDir(), "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	server.db = db

	resp, client, done := startWorkerAdmit(t, server, workerArgs(outer, 32<<20, false, 0))
	if resp.State != runner.WorkerAdmitStateGranted {
		t.Fatalf("resp=%+v", resp)
	}
	burn := exec.Command("sh", "-c", `echo $$ > "$1/cgroup.procs" || exit 9
i=0; while [ $i -lt 300000 ]; do i=$((i+1)); done`, "sh", resp.ScopePath)
	if err := burn.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 9 {
			cgrouptest.SkipOrFailRealCgroup(t, "cannot move a process into the worker scope %s", resp.ScopePath)
		}
		t.Fatalf("burner: %v", err)
	}
	burned := (burn.ProcessState.UserTime() + burn.ProcessState.SystemTime()).Microseconds()
	if burned < 50_000 {
		t.Fatalf("test premise: the burner used %d µs of CPU, want at least 50 ms", burned)
	}
	_ = client.Close()
	waitClosed(t, done, "worker handler to return on EOF")
	if _, err := os.Stat(resp.ScopePath); !os.IsNotExist(err) {
		t.Fatalf("the worker scope still exists after EOF (stat err=%v)", err)
	}

	conn, err := sql.Open("sqlite", store.ConfineDBPathFor(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var scopeID, parentID string
	var wall, cpu sql.NullInt64
	var booked int64
	if err := conn.QueryRow(`SELECT scope_id, parent_scope_id, wall_ms, booked_cpu, cpu_usec FROM confine_worker_runs`).Scan(&scopeID, &parentID, &wall, &booked, &cpu); err != nil {
		t.Fatalf("no worker run recorded: %v", err)
	}
	if want := strings.TrimPrefix(filepath.Base(resp.ScopePath), ".aira-"); scopeID != want || parentID != resp.ParentScopeID || booked != 1 {
		t.Fatalf("recorded scope=%q parent=%q booked=%d, want %q, %q, 1", scopeID, parentID, booked, want, resp.ParentScopeID)
	}
	if !cpu.Valid || cpu.Int64 < burned/2 || !wall.Valid || wall.Int64 <= 0 {
		t.Fatalf("recorded cpu=%v wall=%v, want the scope's usage (the burner used %d µs) and a positive wall", cpu, wall, burned)
	}
}
