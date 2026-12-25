package daemon

import (
	"bytes"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"aira/internal/runner"
)

// AIRA-417 (WP-05): a re-declare is accepted only from the lease's own holder, and
// the peer-EOF kill follows the stored lease, never the frame.

// jobScopeOf is a canonical JOB scope id whose embedded supervisor is pid.
func jobScopeOf(name string, pid int) string {
	return "CONFINE-" + name + "-" + strconv.Itoa(pid) + "-abc"
}

// holderTestServer is reDeclareTestServer with a settable peer pid and a recorded
// worker-scope kill. The peer starts as this test process.
func holderTestServer() (*Server, *atomic.Int64, *killRecorder) {
	server := reDeclareTestServer()
	var peer atomic.Int64
	peer.Store(int64(os.Getpid()))
	server.peerCredential = func(net.Conn) (int, int, error) { return os.Geteuid(), int(peer.Load()), nil }
	rec := &killRecorder{}
	server.workerScopeKill = rec.fn()
	return server, &peer, rec
}

func mustReDeclareFrame(t *testing.T, rec reDeclareRecord) []byte {
	t.Helper()
	frame, err := encodeReDeclareFrame(rec)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

// expectReDeclareRefused asserts the peer reads EOF with no ack and the handler ended.
func expectReDeclareRefused(t *testing.T, conn net.Conn, done chan struct{}) {
	t.Helper()
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err == nil {
		_ = conn.Close()
		waitClosed(t, done, "wrongly accepted handler")
		t.Fatal("the re-declare was ACCEPTED (acked), want it refused with no ack")
	}
	_ = conn.Close()
	waitClosed(t, done, "refused handler")
}

// The finding as reported: another same-user process reads a job's scope id from
// `aira confine --list`, sends one frame for it with ram 0 and any parent, and
// closes. Before the fix that zeroed the job's booking and killed the job.
//
// verifies: AIRA-417
func TestReDeclareTakeoverByAnotherProcessRefused(t *testing.T) {
	server, peer, rec := holderTestServer()
	scope := jobScopeOf("victim", os.Getpid())
	holder, holderDone := driveReDeclare(t, server, mustReDeclareFrame(t, reDeclareRecord{ScopeID: scope, RAMBytes: 2 << 30, CPUCores: 3}))
	readReDeclareAck(t, holder)

	peer.Store(int64(os.Getppid())) // a live process of the same user, not the holder
	thief, thiefDone := driveReDeclare(t, server, mustReDeclareFrame(t, reDeclareRecord{ScopeID: scope, ParentScopeID: jobScopeOf("x", os.Getppid())}))
	expectReDeclareRefused(t, thief, thiefDone)

	if rec.count() != 0 {
		t.Fatalf("the thief's disconnect killed %+v", rec.last())
	}
	withReDeclareLease(t, server, scope, func(w *admitWaiter) {
		if w.reserve != 2<<30 || w.cpu != 3 || w.clientPID != os.Getpid() {
			t.Fatalf("the refused frame changed the lease: reserve=%d cpu=%d holder=%d", w.reserve, w.cpu, w.clientPID)
		}
	})
	_ = holder.Close()
	waitClosed(t, holderDone, "holder handler")
}

// The kill half on its own: the holder itself sends a frame that lies about the
// parent. Its disconnect must not kill a job scope.
//
// verifies: AIRA-417
func TestReDeclareJobFrameClaimingAParentIsNotKilledOnEOF(t *testing.T) {
	server, _, rec := holderTestServer()
	scope := jobScopeOf("ordinary", os.Getpid())
	conn, done := driveReDeclare(t, server, mustReDeclareFrame(t, reDeclareRecord{
		ScopeID: scope, RAMBytes: 1 << 30, CPUCores: 1, ParentScopeID: jobScopeOf("parent", os.Getpid()),
	}))
	readReDeclareAck(t, conn)
	withReDeclareLease(t, server, scope, func(w *admitWaiter) {
		if w.parentScopeID != "" {
			t.Errorf("a job lease stored the frame's parent %q", w.parentScopeID)
		}
	})
	_ = conn.Close()
	waitClosed(t, done, "job handler")
	if rec.count() != 0 {
		t.Fatalf("a job scope was killed on its holder's EOF: %+v", rec.last())
	}
}

// The same pid with another start tick is another process: the holder died and its pid
// was reused.
//
// verifies: AIRA-417
func TestReDeclareReusedPIDRefused(t *testing.T) {
	server, _, rec := holderTestServer()
	scope := jobScopeOf("reused", os.Getpid())
	frame := mustReDeclareFrame(t, reDeclareRecord{ScopeID: scope, RAMBytes: 1 << 30, CPUCores: 1})
	holder, holderDone := driveReDeclare(t, server, frame)
	readReDeclareAck(t, holder)
	withReDeclareLease(t, server, scope, func(w *admitWaiter) { w.processStartTick-- })

	conn, done := driveReDeclare(t, server, frame)
	expectReDeclareRefused(t, conn, done)

	_ = holder.Close()
	waitClosed(t, holderDone, "holder handler")
	if rec.count() != 0 {
		t.Fatalf("a job scope was killed: %+v", rec.last())
	}
}

// A restarted daemon has an empty ledger, so the holder is read from the scope id: the
// supervisor it names re-establishes a job, and nobody else does.
//
// verifies: AIRA-417
func TestReDeclareJobAfterRestart(t *testing.T) {
	for name, tc := range map[string]struct {
		peer   int
		scope  string
		accept bool
	}{
		"its own supervisor":       {os.Getpid(), jobScopeOf("job", os.Getpid()), true},
		"another process":          {os.Getppid(), jobScopeOf("job", os.Getpid()), false},
		"a scope naming no holder": {os.Getpid(), "child", false},
		"a peer that has exited":   {1 << 30, jobScopeOf("job", 1<<30), false},
	} {
		t.Run(name, func(t *testing.T) {
			server, peer, rec := holderTestServer()
			peer.Store(int64(tc.peer))
			conn, done := driveReDeclare(t, server, mustReDeclareFrame(t, reDeclareRecord{ScopeID: tc.scope, RAMBytes: 1 << 30, CPUCores: 1}))
			if !tc.accept {
				expectReDeclareRefused(t, conn, done)
				if _, _, jobs := queueLedger(reDeclareQueue(server)); jobs != 0 {
					t.Fatalf("a refused re-declare booked %d lease(s)", jobs)
				}
				return
			}
			readReDeclareAck(t, conn)
			_ = conn.Close()
			waitClosed(t, done, "handler")
			if rec.count() != 0 {
				t.Fatalf("a job scope was killed: %+v", rec.last())
			}
		})
	}
}

// A worker's id names its suite's supervisor, but the broker holds the socket. The
// broker is accepted because the kernel places it in the parent job's scope.
//
// verifies: AIRA-417
func TestReDeclareWorkerAfterRestart(t *testing.T) {
	const supervisor = 111111 // not the peer: the supervisor lives outside the scope
	worker := runner.MintWorkerScopeID(3, supervisor, "s-1")
	parent := jobScopeOf("suite", supervisor)
	for name, tc := range map[string]struct {
		in, claimed string
		accept      bool
	}{
		"broker in the parent job":                     {parent, parent, true},
		"peer outside every scope":                     {"", parent, false},
		"peer in another job":                          {jobScopeOf("other", 222222), jobScopeOf("other", 222222), false},
		"peer in the worker's own scope":               {worker, worker, false},
		"broker, but the frame names no parent":        {parent, "", false},
		"broker, but the frame names some other scope": {parent, jobScopeOf("other", supervisor), false},
	} {
		t.Run(name, func(t *testing.T) {
			server, _, rec := holderTestServer()
			server.peerInScope = func(pid int, scope string) bool { return pid == os.Getpid() && scope == tc.in }
			conn, done := driveReDeclare(t, server, mustReDeclareFrame(t, reDeclareRecord{
				ScopeID: worker, RAMBytes: 1 << 30, CPUCores: 1, ParentScopeID: tc.claimed,
			}))
			if !tc.accept {
				expectReDeclareRefused(t, conn, done)
				if rec.count() != 0 {
					t.Fatalf("a refused peer's EOF killed %+v", rec.last())
				}
				return
			}
			readReDeclareAck(t, conn)
			_ = conn.Close()
			waitClosed(t, done, "worker handler")
			if rec.count() != 1 || rec.last().scopeID != worker {
				t.Fatalf("the worker's scope must be killed once on its broker's EOF, got %d kill(s)", rec.count())
			}
		})
	}
}

// A worker-shaped key means "the daemon minted this, or a process in the parent job
// re-declared it", so a plain admit cannot create one. If it could, its sender would be
// the recorded holder of another job's worker, and its disconnect would kill that worker.
//
// verifies: AIRA-417
func TestPlainAdmitCannotClaimAWorkerScope(t *testing.T) {
	server, _, rec := holderTestServer()
	server.admitReadMemory = func(string) (int64, int64, int64, bool, string) { return 0, 64 * gib, 0, true, "" }
	worker := runner.MintWorkerScopeID(5, 111111, "")
	name, _, _, _, _ := runner.ParseConfineScopeID(worker)
	args := validAdmitArgs(gib, 1000)
	args["scope_id"], args["name"], args["owner"] = worker, name, "session-x"

	admitServer, admitClient := net.Pipe()
	admitDone := make(chan struct{})
	go func() {
		defer close(admitDone)
		defer admitServer.Close()
		server.admitConnection(admitServer, args)
	}()
	var frame ResponseFrame
	if err := readFrame(admitClient, &frame); err != nil {
		t.Fatal(err)
	}
	if frame.OK || frame.Code != CodeProtocol {
		t.Errorf("plain admit of a worker scope: ok=%v code=%q, want refused with %s", frame.OK, frame.Code, CodeProtocol)
	}

	conn, done := driveReDeclare(t, server, mustReDeclareFrame(t, reDeclareRecord{ScopeID: worker, RAMBytes: 1 << 30, CPUCores: 1}))
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err == nil {
		t.Error("the plain admit's sender re-declared the worker as its holder")
	}
	_ = conn.Close()
	waitClosed(t, done, "re-declare handler")
	_ = admitClient.Close()
	waitClosed(t, admitDone, "admit handler")
	if rec.count() != 0 {
		t.Errorf("a process outside the parent job had the worker's scope killed: %+v", rec.last())
	}
}

// The production cgroup reader, with no seam: this process is not in the scope the frame
// names, so the kernel's answer refuses it.
//
// verifies: AIRA-417
func TestReDeclareWorkerDefaultCgroupReaderRefusesAnOutsider(t *testing.T) {
	const supervisor = 111111
	server, _, rec := holderTestServer()
	server.peerInScope = nil
	conn, done := driveReDeclare(t, server, mustReDeclareFrame(t, reDeclareRecord{
		ScopeID: runner.MintWorkerScopeID(6, supervisor, ""), RAMBytes: 1 << 30, CPUCores: 1, ParentScopeID: jobScopeOf("suite", supervisor),
	}))
	expectReDeclareRefused(t, conn, done)
	if rec.count() != 0 {
		t.Fatalf("a refused peer's EOF killed %+v", rec.last())
	}
}

// The mirror of the lying job frame: a live worker lease re-anchored by its holder with
// a frame that leaves the parent out is still a worker, so its EOF still kills.
//
// verifies: AIRA-417
func TestReDeclareLiveWorkerFrameWithoutParentIsStillKilledOnEOF(t *testing.T) {
	server, _, rec := holderTestServer()
	const supervisor = 111111
	worker, parent := runner.MintWorkerScopeID(4, supervisor, ""), jobScopeOf("suite", supervisor)
	server.peerInScope = func(_ int, scope string) bool { return scope == parent }
	first, firstDone := driveReDeclare(t, server, mustReDeclareFrame(t, reDeclareRecord{ScopeID: worker, RAMBytes: 1 << 30, CPUCores: 1, ParentScopeID: parent}))
	readReDeclareAck(t, first)
	second, secondDone := driveReDeclare(t, server, mustReDeclareFrame(t, reDeclareRecord{ScopeID: worker, RAMBytes: 1 << 30, CPUCores: 1}))
	readReDeclareAck(t, second)

	_ = first.Close()
	waitClosed(t, firstDone, "stale handler")
	if rec.count() != 0 {
		t.Fatalf("the stale connection's EOF killed the re-anchored worker")
	}
	_ = second.Close()
	waitClosed(t, secondDone, "current handler")
	if rec.count() != 1 || rec.last().scopeID != worker {
		t.Fatalf("a worker lease must be killed on its holder's EOF whatever the frame says, got %d kill(s)", rec.count())
	}
}

// Every decision leaves exactly one log line with a stable code.
//
// verifies: AIRA-417
func TestReDeclareDecisionsAreLogged(t *testing.T) {
	var out bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&out)
	defer log.SetOutput(previous)

	server := reDeclareTestServer()
	scope := jobScopeOf("logged", os.Getpid())
	request := admitRequest{scopeID: scope, peerSameUID: true, clientPID: os.Getpid(), processStartTick: 7}
	other, twin := request, request
	other.processStartTick = 8
	twin.clientPID++ // another process started in the same tick
	for _, step := range []struct {
		request admitRequest
		plain   bool // a duplicate-scope admit instead of a re-declare frame
		want    string
	}{
		{other, true, ""}, // no lease yet: a fresh admission is not a re-anchor
		{request, false, "result=established code=OK"},
		{request, false, "result=re-anchored code=OK"},
		{other, false, "result=refused code=E_REDECLARE_NOT_HOLDER"},
		{twin, false, "result=refused code=E_REDECLARE_NOT_HOLDER"},
		{request, true, "result=re-anchored code=OK"},
		{other, true, "result=refused code=E_REDECLARE_NOT_HOLDER"},
	} {
		out.Reset()
		if step.want == "" {
			fresh := step.request
			fresh.scopeID = jobScopeOf("fresh", 1)
			_, _, _, _ = server.enqueueResolvedConfineAdmit("/slice", gib, "pinned:client", 64*gib, fresh)
		} else if step.plain {
			_, _, _, _ = server.enqueueResolvedConfineAdmit("/slice", gib, "pinned:client", 64*gib, step.request)
		} else {
			_, _, _, _ = server.enqueueReDeclare("/slice", gib, "redeclare", step.request)
		}
		got := out.String()
		if step.want == "" {
			if strings.Contains(got, "re-declare:") {
				t.Fatalf("a fresh admission logged a re-declare: %s", got)
			}
			continue
		}
		if strings.Count(got, "re-declare:") != 1 || !strings.Contains(got, step.want) || !strings.Contains(got, strconv.Quote(scope)) {
			t.Fatalf("log = %q, want one re-declare line with %q", got, step.want)
		}
	}
}
