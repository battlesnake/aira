package daemon

import (
	"database/sql"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aira/internal/runner"
	"aira/internal/store"
	"aira/internal/testdeadline"
)

const observeTestGiB = int64(1) << 30

func writeObserveFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// observeSliceFixture is a user manager's cgroup directory as plain files, with
// aira.slice at 20 GiB used, 5 GiB of it reclaimable file cache, under a 50 GiB
// limit. It returns the slice's path.
func observeSliceFixture(t *testing.T) string {
	t.Helper()
	slice := filepath.Join(t.TempDir(), "user@1000.service", "aira.slice")
	writeObserveFixture(t, filepath.Join(slice, "memory.current"), "21474836480\n")
	writeObserveFixture(t, filepath.Join(slice, "memory.max"), "53687091200\n")
	writeObserveFixture(t, filepath.Join(slice, "memory.stat"),
		"anon 16106127360\nfile 5368709120\ninactive_file 4294967296\nactive_file 1073741824\nslab_reclaimable 0\n")
	return slice
}

// verifies: AIRA-413 — a served daemon with no setting at all leaves a queryable
// row for a grant, beside what the measured rule would have decided.
func TestServedGrantLeavesAnObservationRow(t *testing.T) {
	slice := observeSliceFixture(t)
	paths := testPaths(t)
	server := NewServer(paths)
	server.SetRestartFreezeForTest(0)
	server.admitResolveSlice = func(string) (string, bool, string) { return slice, true, "" }
	_, _ = startServer(t, server)

	_, waiter, code, err := server.enqueueResolvedConfineAdmit(slice, observeTestGiB, "pinned", 50*observeTestGiB,
		admitRequest{scopeID: "CONFINE-job-101-a", cpu: 2})
	if err != nil {
		t.Fatalf("enqueue: %s %v", code, err)
	}
	waitAdmitGrant(t, waiter)

	conn, err := sql.Open("sqlite", store.ConfineDBPathFor(paths.DBPath)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var decision, sliceVerdict string
	var sliceAnon, limit, predicted int64
	var last error
	defer func() {
		if t.Failed() {
			t.Logf("last query: %v", last)
		}
	}()
	testdeadline.Eventually(t, 5*time.Second, func() bool {
		last = conn.QueryRow(`SELECT decision, slice_anon_bytes, slice_limit_bytes, predicted_bytes, slice_verdict
			FROM confine_admit_observations WHERE scope_id='CONFINE-job-101-a'`).Scan(&decision, &sliceAnon, &limit, &predicted, &sliceVerdict)
		return last == nil
	}, "no observation row for the grant")
	if decision != "granted" || sliceAnon != 15*observeTestGiB || limit != 50*observeTestGiB || predicted != observeTestGiB || sliceVerdict != "fits" {
		t.Fatalf("row = %s anon=%d limit=%d predicted=%d slice=%s", decision, sliceAnon, limit, predicted, sliceVerdict)
	}
}

func observeTestServer(t *testing.T, slice string) *Server {
	t.Helper()
	server := admitTestServer(nil)
	server.admitManualEvaluation = true
	server.admitResolveSlice = func(string) (string, bool, string) { return slice, true, "" }
	server.readCPUCores = func() int { return 16 }
	server.admitObserver = newAdmitObserver()
	server.admitObserver.readMeminfo = func() ([]byte, error) {
		return []byte("MemTotal: 83886080 kB\nMemAvailable: 41943040 kB\nSwapTotal: 20971520 kB\nSwapFree: 10485760 kB\n"), nil
	}
	base := t.TempDir()
	db, err := store.OpenDB(filepath.Join(base, "state.db"), filepath.Join(base, "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	server.db = db
	return server
}

func observeTestConn(t *testing.T, server *Server) *sql.DB {
	t.Helper()
	conn, err := sql.Open("sqlite", server.db.ConfineDBPath()+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func requirePass(t *testing.T, server *Server) admitObservedPass {
	t.Helper()
	select {
	case pass := <-server.admitObserver.passes:
		return pass
	default:
		t.Fatal("the evaluator pass handed nothing to the recorder")
		return admitObservedPass{}
	}
}

func requireNoPass(t *testing.T, server *Server) {
	t.Helper()
	select {
	case pass := <-server.admitObserver.passes:
		t.Fatalf("unexpected record: %+v", pass)
	default:
	}
}

// admitDecisionState renders everything the evaluator decides or diagnoses.
func admitDecisionState(queue *sliceQueue) string {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "out=%d cpu=%d jobs=%d sup=%d armed=%s holder=%d logged=%s\n", queue.outstanding, queue.cpuOutstanding,
		queue.outstandingJobs, queue.supervisorJobs, queue.freezeArmedAt, queue.freezeHolderSeq, queue.freezeLogged)
	for _, w := range queue.waiters {
		grantable := int64(-1)
		if w.lastGrantable != nil {
			grantable = *w.lastGrantable
		}
		fmt.Fprintf(&b, "%d state=%d reserve=%d charge=%d cpu=%d at=%s waited=%v/%d outcome=%s bypassed=%d push=%d blocked=%d held=%v lane=%s contention=%d grantable=%d floor=%d\n",
			w.seq, w.state, w.reserve, w.charge, w.cpu, w.grantedAt, w.waited, w.waitedMS, w.outcome, w.bypassed, w.pushSeq,
			w.blocked, w.heldByHead, w.laneWait, w.contention, grantable, w.ramGrantFloor)
	}
	return b.String()
}

// verifies: AIRA-413 invariant 1 — recording changes no admission decision. The
// same random load is driven through three daemons in lockstep: recording off,
// recording with every write stored, and recording with a full buffer that
// nothing drains. After every step the whole decision state must be identical.
// Mutations: grant, reorder, re-book or block in observeAdmitPassLocked -> red.
func TestRecordingChangesNoAdmissionDecision(t *testing.T) {
	grants, queued, recorded, lost := 0, 0, 0, int64(0)
	for seed := int64(1); seed <= 8; seed++ {
		rng := rand.New(rand.NewSource(seed))
		now := time.Unix(100_000, 0)
		current := 5 * observeTestGiB
		readable := true
		var servers []*Server
		for i := 0; i < 3; i++ {
			server := observeTestServer(t, observeSliceFixture(t))
			server.admitNow = func() time.Time { return now }
			server.admitResolveSlice = func(string) (string, bool, string) { return "/slice", true, "" }
			server.admitReadMemory = func(string) (int64, int64, int64, bool, string) {
				return current, 50 * observeTestGiB, observeTestGiB, readable, ""
			}
			server.admitSliceHeadroomBase = 2 << 30
			server.smallLaneCap, server.smallLaneJobMax = 8<<30, 1<<30
			server.admitFreezeMaxHold = time.Minute
			servers = append(servers, server)
		}
		servers[0].admitObserver = nil
		servers[2].admitObserver.passes = make(chan admitObservedPass)

		var queues []*sliceQueue
		waiters := make([][]*admitWaiter, len(servers))
		for step := 0; step < 120; step++ {
			now = now.Add(time.Duration(rng.Intn(20_000)) * time.Millisecond)
			current = int64(rng.Intn(45)) * observeTestGiB
			readable = rng.Intn(15) != 0
			reserve := int64(1+rng.Intn(96)) * (256 << 20)
			request := admitRequest{
				scopeID: fmt.Sprintf("CONFINE-job-%d-a", 1000+step), signature: fmt.Sprintf("cmd%d", rng.Intn(6)),
				cpu: int64(rng.Intn(5)), high: rng.Intn(6) == 0,
			}
			if rng.Intn(3) == 0 {
				request.scopeID = fmt.Sprintf("CONFINE-aitest-w%d-1000-a", step)
				request.parentScopeID = "CONFINE-job-1000-a"
			}
			arrive, release, push := rng.Intn(4) != 0, rng.Intn(3) == 0, rng.Intn(12) == 0
			victim := rng.Intn(1 << 20)
			want := ""
			for i, server := range servers {
				if arrive {
					queue, waiter, code, err := server.enqueueResolvedConfineAdmit("/slice", reserve, "test", 50*observeTestGiB, request)
					if err != nil {
						t.Fatalf("enqueue: %s %v", code, err)
					}
					if len(queues) <= i {
						queues = append(queues, queue)
					}
					waiters[i] = append(waiters[i], waiter)
				}
				if len(waiters[i]) == 0 {
					continue
				}
				chosen := waiters[i][victim%len(waiters[i])]
				if push && chosen.state == admitQueued {
					queues[i].seq++
					chosen.pushSeq = queues[i].seq
				}
				if release {
					server.releaseAdmitWaiter(queues[i], chosen)
				}
				server.evaluateAdmitQueue(queues[i])
				if i == 1 {
					for len(server.admitObserver.passes) > 0 {
						pass := <-server.admitObserver.passes
						recorded += len(pass.decisions)
						for _, decision := range pass.decisions {
							if decision.row.Decision == "granted" {
								grants++
							} else {
								queued++
							}
						}
						server.recordAdmitPass(t.Context(), pass)
					}
				}
				got := admitDecisionState(queues[i])
				if i == 0 {
					want = got
				} else if got != want {
					t.Fatalf("seed %d step %d: decisions differ with recording on (daemon %d)\noff:\n%s\non:\n%s", seed, step, i, want, got)
				}
			}
		}
		if n := servers[1].admitObserver.lost.Load(); n != 0 {
			t.Fatalf("seed %d: the drained recorder lost %d decisions", seed, n)
		}
		lost += servers[2].admitObserver.lost.Load()
	}
	if grants < 50 || queued < 50 || lost != int64(recorded) {
		t.Fatalf("the comparison is vacuous or the loss count wrong: grants=%d queued=%d recorded=%d lost=%d", grants, queued, recorded, lost)
	}
}

// verifies: AIRA-413 — each grant of a pass is recorded against the leases before
// it, workers are tallied apart, only live leases of the last 60 s are recent,
// and the head carries today's reason once per 30 s per distinct reason.
func TestObservedPassContent(t *testing.T) {
	now := time.Unix(100_000, 0)
	readable := true
	server := observeTestServer(t, observeSliceFixture(t))
	server.admitNow = func() time.Time { return now }
	server.admitReadMemory = func(string) (int64, int64, int64, bool, string) { return 0, 20 * observeTestGiB, 0, readable, "" }

	old := heldLease(1, 4*observeTestGiB)
	old.scopeID, old.cpu, old.grantedAt = "CONFINE-old-1-a", 2, now.Add(-measuredAdmitRecentWindow)
	fresh := heldLease(2, 6*observeTestGiB)
	fresh.scopeID, fresh.cpu, fresh.charge = "CONFINE-aitest-w1-1-a", 3, 5*observeTestGiB
	fresh.grantedAt = now.Add(-measuredAdmitRecentWindow + time.Millisecond)
	worker := queuedWaiter(3, observeTestGiB, now.Add(-2*time.Second))
	worker.scopeID, worker.parentScopeID, worker.cpu = "CONFINE-aitest-w2-1-a", "CONFINE-old-1-a", 1
	job := queuedWaiter(4, 2*observeTestGiB, now)
	job.scopeID, job.cpu = "CONFINE-job-4-a", 4
	job.historyKey = &admitHistoryKey{repo: "none", signature: "sig", commandKey: "key"}
	head := queuedWaiter(5, 15*observeTestGiB, now.Add(-time.Second))
	head.scopeID, head.cpu = "CONFINE-head-5-a", 1
	behind := queuedWaiter(6, 16*observeTestGiB, now)
	queue := queueOf(server, old, fresh, worker, job, head, behind)

	server.evaluateAdmitQueue(queue)
	pass := requirePass(t, server)
	if len(pass.recent) != 1 || pass.recent[0] != 2 {
		t.Fatalf("recent = %v, want the one lease granted inside the window", pass.recent)
	}
	if len(pass.decisions) != 3 {
		t.Fatalf("decisions = %+v, want two grants and the head", pass.decisions)
	}
	first, second, third := pass.decisions[0].row, pass.decisions[1].row, pass.decisions[2].row
	if first.WaiterSeq != 3 || !first.IsWorker || first.Decision != "granted" || first.WaitedMS != 2000 ||
		first.Leases != (store.LeaseTally{Count: 2, BookedBytes: 9 * observeTestGiB, BookedCPU: 5}) ||
		first.Workers != (store.LeaseTally{Count: 1, BookedBytes: 5 * observeTestGiB, BookedCPU: 3}) {
		t.Fatalf("worker grant = %+v", first)
	}
	if second.WaiterSeq != 4 || second.IsWorker || second.CapBytes != 2*observeTestGiB || second.BookedCPU != 4 ||
		second.Leases.Count != 3 || second.Workers != (store.LeaseTally{Count: 2, BookedBytes: 6 * observeTestGiB, BookedCPU: 4}) {
		t.Fatalf("job grant = %+v", second)
	}
	if pass.decisions[1].key.signature != "sig" || job.historyKey != nil {
		t.Fatalf("history key = %+v, retained %v; want it handed over and dropped", pass.decisions[1].key, job.historyKey)
	}
	if third.WaiterSeq != 5 || third.Decision != "queued" || third.Reason != "ram" || third.Leases.Count != 4 ||
		third.Leases.BookedBytes != 12*observeTestGiB || third.ScopeID != "CONFINE-head-5-a" {
		t.Fatalf("head = %+v", third)
	}

	now = now.Add(admitObserveQueuedInterval - time.Millisecond)
	server.evaluateAdmitQueue(queue)
	requireNoPass(t, server)
	readable = false // a different reason is due at once
	server.evaluateAdmitQueue(queue)
	if got := requirePass(t, server).decisions[0].row; got.WaiterSeq != 5 || got.Reason != measuredUnevaluated {
		t.Fatalf("unreadable slice recorded as %+v", got)
	}
	readable = true
	now = now.Add(time.Millisecond)
	server.evaluateAdmitQueue(queue)
	if got := requirePass(t, server).decisions[0].row; got.WaiterSeq != 5 || got.Reason != "ram" || got.WaitedMS != 31_000 {
		t.Fatalf("repeat after the interval recorded as %+v", got)
	}
}

// verifies: AIRA-413 — grants are tallied in the order they were made: a lane
// grant precedes a main-walk grant that is ahead of it in the queue.
func TestObservedGrantsAreInGrantOrder(t *testing.T) {
	now := time.Unix(100_000, 0)
	server := observeTestServer(t, observeSliceFixture(t))
	server.admitNow = func() time.Time { now = now.Add(time.Millisecond); return now }
	server.admitReadMemory = func(string) (int64, int64, int64, bool, string) { return 0, 50 * observeTestGiB, 0, true, "" }
	server.smallLaneCap, server.smallLaneJobMax = 8<<30, 1<<30
	big := queuedWaiter(1, 4*observeTestGiB, now)
	small := queuedWaiter(2, observeTestGiB/2, now)
	small.scopeID, small.laneKind = "CONFINE-small-2-a", true
	server.evaluateAdmitQueue(queueOf(server, big, small))
	decisions := requirePass(t, server).decisions
	if len(decisions) != 2 || decisions[0].row.WaiterSeq != 2 || decisions[0].row.Leases.Count != 0 ||
		decisions[1].row.WaiterSeq != 1 || decisions[1].row.Leases.BookedBytes != observeTestGiB/2 {
		t.Fatalf("decisions = %+v, want the lane grant first", decisions)
	}
}

// verifies: AIRA-413 — off records nothing: no recorder, no retained history key.
func TestServedOffRecordsNothing(t *testing.T) {
	t.Setenv("AIRA_DAEMON_MEASURED_ADMIT_MODE", "off")
	server := NewServer(testPaths(t))
	_, _ = startServer(t, server)
	if server.admitObserver != nil || server.admitHistoryKeyOf(admitRequest{signature: "sig"}) != nil {
		t.Fatal("mode off still records")
	}
}

func seedObservePeak(t *testing.T, server *Server, signature, commandKey string, anon int64, oom bool) {
	t.Helper()
	if err := server.db.RecordConfinePeak(t.Context(), store.ResourcePeakObservation{
		Kind: store.ResourcePeakKindConfine, Signature: signature, CommandKey: commandKey, Repo: "none",
		Peak: &anon, AnonPeak: &anon, OOM: oom, At: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

// verifies: AIRA-413 — the prediction is the highest clean anon peak of the same
// command, else of its family, else 1 GiB, never above the cap; a failed history
// read is unevaluated, not the default.
func TestPredictAdmitPeak(t *testing.T) {
	server := observeTestServer(t, observeSliceFixture(t))
	seedObservePeak(t, server, "own", "family", 3*observeTestGiB, false)
	seedObservePeak(t, server, "own", "family", 2*observeTestGiB, false)
	seedObservePeak(t, server, "own", "family", 9*observeTestGiB, true) // killed: not clean
	seedObservePeak(t, server, "killed", "family", 9*observeTestGiB, true)
	for _, tc := range []struct {
		name  string
		key   admitHistoryKey
		limit int64
		want  int64
		basis string
	}{
		{"own history", admitHistoryKey{"none", "own", "family"}, 40 * observeTestGiB, 3 * observeTestGiB, "command"},
		{"capped", admitHistoryKey{"none", "own", "family"}, 2 * observeTestGiB, 2 * observeTestGiB, "command"},
		{"family", admitHistoryKey{"none", "new", "family"}, 40 * observeTestGiB, 3 * observeTestGiB, "family"},
		{"only killed runs of its own", admitHistoryKey{"none", "killed", "family"}, 40 * observeTestGiB, 3 * observeTestGiB, "family"},
		{"another repository", admitHistoryKey{"0123456789abcdef", "own", "family"}, 40 * observeTestGiB, observeTestGiB, "default"},
		{"unsigned", admitHistoryKey{}, 40 * observeTestGiB, observeTestGiB, "default"},
		{"unsigned under a small cap", admitHistoryKey{}, 5, 5, "default"},
	} {
		got, basis := server.predictAdmitPeak(t.Context(), tc.key, tc.limit)
		if got == nil || *got != tc.want || basis != tc.basis {
			t.Errorf("%s: %v %q, want %d %q", tc.name, got, basis, tc.want, tc.basis)
		}
	}
	server.db = nil
	if got, basis := server.predictAdmitPeak(t.Context(), admitHistoryKey{"none", "own", ""}, observeTestGiB); got != nil || basis != measuredUnevaluated {
		t.Errorf("unreadable history: %v %q, want unevaluated", got, basis)
	}
}

// verifies: AIRA-413 — both conditions at their exact boundary, and unevaluated
// when an input is missing.
func TestMeasuredAdmitVerdicts(t *testing.T) {
	b := func(v int64) *int64 { return &v }
	gib := func(v int64) *int64 { return b(v * observeTestGiB) }
	for _, tc := range []struct {
		name                                 string
		anon, limit, free, recent, predicted *int64
		slice, floor                         string
	}{
		{"both exactly fit", gib(38), gib(50), gib(12), gib(3), gib(1), "fits", "fits"},
		{"one byte over each", b(38*observeTestGiB + 1), gib(50), b(12*observeTestGiB - 1), gib(3), gib(1), "refuses", "refuses"},
		{"free memory only refuses", gib(0), gib(50), gib(11), gib(3), gib(1), "fits", "refuses"},
		{"limit below the band", gib(0), gib(4), gib(40), gib(0), gib(1), "refuses", "fits"},
		{"slice unreadable", nil, nil, gib(40), gib(0), gib(1), "unevaluated", "fits"},
		{"meminfo unreadable", gib(0), gib(50), nil, gib(0), gib(1), "fits", "unevaluated"},
		{"no prediction", gib(0), gib(50), gib(40), gib(0), nil, "unevaluated", "unevaluated"},
		{"recent sum unknown", gib(0), gib(50), gib(40), nil, gib(1), "unevaluated", "unevaluated"},
	} {
		slice, floor := measuredAdmitVerdicts(tc.anon, tc.limit, tc.free, tc.recent, tc.predicted)
		if slice != tc.slice || floor != tc.floor {
			t.Errorf("%s: %s/%s, want %s/%s", tc.name, slice, floor, tc.slice, tc.floor)
		}
	}
}

// verifies: AIRA-413 — recent predictions accumulate within and across passes, an
// unknown recent lease makes them unevaluated, and the measurements are taken
// with the admission lock free.
func TestRecordedRecentPredictions(t *testing.T) {
	now := time.Unix(100_000, 0)
	slice := observeSliceFixture(t)
	server := observeTestServer(t, slice)
	queue := queueOf(server)
	read := server.admitObserver.readMeminfo
	server.admitObserver.readMeminfo = func() ([]byte, error) {
		if !queue.mu.TryLock() {
			t.Error("queue.mu held while measuring")
		} else {
			queue.mu.Unlock()
		}
		return read()
	}
	grant := func(seq int64, at time.Time) admitObservedDecision {
		return admitObservedDecision{row: store.AdmitObservation{DecidedAt: at, WaiterSeq: seq, Decision: "granted", CapBytes: seq * observeTestGiB / 4}}
	}
	conn := observeTestConn(t, server)
	recentOf := func(seq int64) (recent sql.NullInt64, verdict string) {
		t.Helper()
		if err := conn.QueryRow(`SELECT recent_predicted_bytes, free_verdict FROM confine_admit_observations WHERE waiter_seq=?`, seq).Scan(&recent, &verdict); err != nil {
			t.Fatal(err)
		}
		return recent, verdict
	}
	server.recordAdmitPass(t.Context(), admitObservedPass{slicePath: slice, at: now, decisions: []admitObservedDecision{grant(1, now), grant(2, now)}})
	if got, verdict := recentOf(2); got.Int64 != observeTestGiB/4 || verdict != "fits" {
		t.Fatalf("second grant of a pass: recent %v %s", got, verdict)
	}
	now = now.Add(30 * time.Second)
	server.recordAdmitPass(t.Context(), admitObservedPass{slicePath: slice, at: now, recent: []int64{1, 2}, decisions: []admitObservedDecision{grant(3, now)}})
	if got, _ := recentOf(3); got.Int64 != 3*observeTestGiB/4 {
		t.Fatalf("next pass: recent %v, want 0.75 GiB", got)
	}
	server.recordAdmitPass(t.Context(), admitObservedPass{slicePath: slice, at: now, recent: []int64{2, 99}, decisions: []admitObservedDecision{grant(4, now)}})
	if got, verdict := recentOf(4); got.Valid || verdict != measuredUnevaluated {
		t.Fatalf("unknown recent lease: recent %v %s, want NULL and unevaluated", got, verdict)
	}
	now = now.Add(measuredAdmitRecentWindow)
	server.recordAdmitPass(t.Context(), admitObservedPass{slicePath: slice, at: now})
	if len(server.admitObserver.predicted) != 0 {
		t.Fatalf("predictions kept past the window: %v", server.admitObserver.predicted)
	}
}

// verifies: AIRA-413 — unreadable inputs are stored as NULL with an unevaluated
// verdict, and a failed write is counted, never raised.
func TestRecorderFailuresAreRecordedOrCounted(t *testing.T) {
	server := observeTestServer(t, observeSliceFixture(t))
	server.admitObserver.readMeminfo = func() ([]byte, error) { return nil, os.ErrPermission }
	pass := admitObservedPass{slicePath: "/nonexistent", at: time.Now(), decisions: []admitObservedDecision{
		{row: store.AdmitObservation{WaiterSeq: 1, Decision: "granted", CapBytes: 1, DecidedAt: time.Now()}}}}
	server.recordAdmitPass(t.Context(), pass)
	var anon, limit, free, swap sql.NullInt64
	var sliceVerdict, freeVerdict string
	if err := observeTestConn(t, server).QueryRow(`SELECT slice_anon_bytes, slice_limit_bytes, mem_available_bytes, swap_used_bytes, slice_verdict, free_verdict
		FROM confine_admit_observations`).Scan(&anon, &limit, &free, &swap, &sliceVerdict, &freeVerdict); err != nil {
		t.Fatal(err)
	}
	if anon.Valid || limit.Valid || free.Valid || swap.Valid || sliceVerdict != measuredUnevaluated || freeVerdict != measuredUnevaluated {
		t.Fatalf("unreadable inputs stored as %v %v %v %v %s %s", anon, limit, free, swap, sliceVerdict, freeVerdict)
	}
	server.db = nil
	server.recordAdmitPass(t.Context(), pass)
	server.recordMemorySample(t.Context())
	if got := server.admitObserver.lost.Load(); got != 1 {
		t.Fatalf("lost = %d, want the one unwritten decision", got)
	}
}

// verifies: AIRA-413 — the minute sample, with everything outside the slice named
// by cgroup, the smallest summed as other.
func TestRecordMemorySample(t *testing.T) {
	slice := observeSliceFixture(t)
	manager := filepath.Dir(slice)
	stat := func(name string, anon int) {
		writeObserveFixture(t, filepath.Join(manager, name, "memory.stat"), fmt.Sprintf("anon %d\nshmem 0\nslab_unreclaimable 0\n", anon))
	}
	stat("init.scope", 7)
	stat("app.slice", 9999) // replaced by its children
	stat("app.slice/app-tmux.slice", 1000)
	for i := 1; i <= 8; i++ {
		stat(fmt.Sprintf("app.slice/s%d.service", i), i*100)
	}
	server := observeTestServer(t, slice)
	held := heldLease(1, 3*observeTestGiB)
	held.cpu = 2
	registerAdmitQueue(server, queueOf(server, held, queuedWaiter(2, 1, time.Now()), queuedWaiter(3, 1, time.Now())))
	server.admitObserver.lost.Store(4)

	server.recordMemorySample(t.Context())
	var free, total, swap, anon, file, leases, booked, cpu, cpuTotal, queued, lost int64
	var outside string
	if err := observeTestConn(t, server).QueryRow(`SELECT mem_available_bytes, mem_total_bytes, swap_used_bytes, slice_anon_bytes, slice_file_bytes,
		outside_anon, leases, booked_bytes, cpu_booked, cpu_total, queued, lost_observations FROM confine_memory_samples`).
		Scan(&free, &total, &swap, &anon, &file, &outside, &leases, &booked, &cpu, &cpuTotal, &queued, &lost); err != nil {
		t.Fatal(err)
	}
	if free != 40*observeTestGiB || total != 80*observeTestGiB || swap != 10*observeTestGiB || anon != 15*observeTestGiB || file != 5*observeTestGiB ||
		leases != 1 || booked != 3*observeTestGiB || cpu != 2 || cpuTotal != 32 || queued != 2 || lost != 4 {
		t.Fatalf("sample = %d %d %d %d %d | %d %d %d %d %d %d", free, total, swap, anon, file, leases, booked, cpu, cpuTotal, queued, lost)
	}
	want := `{"app.slice/app-tmux.slice":1000,"app.slice/s2.service":200,"app.slice/s3.service":300,"app.slice/s4.service":400,` +
		`"app.slice/s5.service":500,"app.slice/s6.service":600,"app.slice/s7.service":700,"app.slice/s8.service":800,"other":107}`
	if outside != want {
		t.Fatalf("outside = %s\nwant %s", outside, want)
	}

	// A cgroup that is there but cannot be read makes the reading unevaluated.
	if err := os.Remove(filepath.Join(manager, "init.scope", "memory.stat")); err != nil {
		t.Fatal(err)
	}
	if got, ok := readOutsideAnon(slice); ok {
		t.Fatalf("partial reading reported as established: %v", got)
	}
}

func TestParseSwapUsed(t *testing.T) {
	for text, want := range map[string]int64{
		"SwapTotal:  10 kB\nSwapFree:  4 kB\n": 6 * 1024, "SwapTotal: 0 kB\nSwapFree: 0 kB\n": 0,
		"SwapTotal: 10 kB\n": -1, "SwapTotal: 1 kB\nSwapFree: 2 kB\n": -1, "SwapTotal: x kB\nSwapFree: 2 kB\n": -1,
	} {
		got, ok := parseSwapUsed([]byte(text))
		if ok != (want >= 0) || ok && got != want {
			t.Errorf("parseSwapUsed(%q) = %d, %v; want %d", text, got, ok, want)
		}
	}
}

// verifies: AIRA-413 — recording is on unless switched off, and there is no
// enforce to ask for yet.
func TestMeasuredAdmitModeFromEnv(t *testing.T) {
	for value, want := range map[string]measuredAdmitMode{"": measuredAdmitObserve, " observe ": measuredAdmitObserve, "off": measuredAdmitOff} {
		t.Setenv("AIRA_DAEMON_MEASURED_ADMIT_MODE", value)
		if mode, err := measuredAdmitModeFromEnv(); err != nil || mode != want {
			t.Errorf("%q = %q, %v; want %q", value, mode, err, want)
		}
	}
	for _, value := range []string{"enforce", "on"} {
		t.Setenv("AIRA_DAEMON_MEASURED_ADMIT_MODE", value)
		if _, err := measuredAdmitModeFromEnv(); err == nil || !strings.Contains(err.Error(), "E_CONFIG_INVALID") {
			t.Errorf("%q: err = %v, want E_CONFIG_INVALID", value, err)
		}
	}
}

// BenchmarkObserveAdmitPassLocked is the time added under the admission lock by a
// pass that records one grant and one head, with 40 leases held.
func BenchmarkObserveAdmitPassLocked(b *testing.B) {
	now := time.Unix(100_000, 0)
	server := &Server{admitObserver: newAdmitObserver()}
	queue := &sliceQueue{path: "/slice", server: server}
	for i := int64(1); i <= 40; i++ {
		lease := heldLease(i, observeTestGiB)
		lease.scopeID, lease.grantedAt = fmt.Sprintf("CONFINE-job-%d-a", i), now
		queue.waiters = append(queue.waiters, lease)
	}
	head := queuedWaiter(41, observeTestGiB, now)
	head.blocked = admitBlockedRAM
	order := []*admitWaiter{queue.waiters[39], head}
	queue.waiters = append(queue.waiters, head)
	b.ReportAllocs()
	for b.Loop() {
		now = now.Add(admitObserveQueuedInterval)
		server.observeAdmitPassLocked(queue, order, nil, now)
		<-server.admitObserver.passes
	}
}

// BenchmarkRecordAdmitPass and BenchmarkRecordMemorySample are the writer's cost,
// off the lock, against this machine's real cgroups when it has an aira.slice.
func BenchmarkRecordAdmitPass(b *testing.B) {
	server, slice := observeBenchServer(b)
	pass := admitObservedPass{slicePath: slice, at: time.Now(), decisions: []admitObservedDecision{
		{row: store.AdmitObservation{WaiterSeq: 1, Decision: "granted", CapBytes: observeTestGiB}, key: admitHistoryKey{"none", "sig", "key"}}}}
	for b.Loop() {
		server.recordAdmitPass(b.Context(), pass)
	}
	if n := server.admitObserver.lost.Load(); n != 0 {
		b.Fatalf("%d writes failed", n)
	}
}

func BenchmarkRecordMemorySample(b *testing.B) {
	server, _ := observeBenchServer(b)
	for b.Loop() {
		server.recordMemorySample(b.Context())
	}
}

func observeBenchServer(b *testing.B) (*Server, string) {
	b.Helper()
	server := NewServer(Paths{})
	server.admitObserver = newAdmitObserver()
	db, err := store.OpenDB(filepath.Join(b.TempDir(), "state.db"), filepath.Join(b.TempDir(), "registry.jsonl"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	server.db = db
	slice, ok, reason := server.sliceResolver()("aira.slice")
	if !ok {
		b.Skipf("no aira.slice on this machine: %s", reason)
	}
	return server, slice
}

// verifies: AIRA-442 — a grant row carries what ordered it: one lowest-tier job,
// pushed and granted by the small-job lane, and one plain job of an unmarked
// session. A suite's worker carries none of the four, nor does the queued head;
// an unevaluated tier table leaves the tier unknown, not medium. Mutations: the
// tier taken from waiter.owner; lane set for every grant; medium for no table.
func TestGrantRowsRecordTierPriorityPushAndLane(t *testing.T) {
	now := time.Unix(100_000, 0)
	server := observeTestServer(t, observeSliceFixture(t))
	server.admitNow = func() time.Time { return now }
	server.admitReadMemory = func(string) (int64, int64, int64, bool, string) { return 0, 20 * observeTestGiB, 0, true, "" }
	server.smallLaneCap, server.smallLaneJobMax = 8<<30, 1<<30
	marks := map[string]runner.SessionTier{"cc-low": runner.SessionTierLowest}
	server.tiers.Store(&marks)

	small := queuedWaiter(1, observeTestGiB/2, now)
	small.scopeID, small.owner, small.laneKind, small.pushSeq = "CONFINE-small-1-a@cc-low", "someone-else", true, 9
	plain := queuedWaiter(2, 2*observeTestGiB, now)
	plain.scopeID, plain.high = "CONFINE-plain-2-a@cc-new", true
	worker := queuedWaiter(3, observeTestGiB, now)
	worker.scopeID, worker.parentScopeID = "CONFINE-aitest-w1-3-a@cc-low", "CONFINE-suite-9-a@cc-low"
	head := queuedWaiter(4, 19*observeTestGiB, now)
	head.scopeID = "CONFINE-head-4-a@cc-low"
	server.evaluateAdmitQueue(queueOf(server, small, plain, head))
	server.recordAdmitPass(t.Context(), requirePass(t, server))
	server.evaluateAdmitQueue(queueOf(server, worker)) // the lane waits while a worker would fit
	server.recordAdmitPass(t.Context(), requirePass(t, server))

	server.tiers.Store(nil)
	untiered := queuedWaiter(5, observeTestGiB, now)
	untiered.scopeID = "CONFINE-untiered-5-a@cc-low"
	server.evaluateAdmitQueue(queueOf(server, untiered))
	server.recordAdmitPass(t.Context(), requirePass(t, server))

	rows, err := observeTestConn(t, server).Query(`SELECT waiter_seq, COALESCE(tier,'-'), COALESCE(job_priority,'-'), COALESCE(pushed,'-'), COALESCE(lane,'-')
		FROM confine_admit_observations ORDER BY waiter_seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var seq int64
		var tier, priority, pushed, lane string
		if err := rows.Scan(&seq, &tier, &priority, &pushed, &lane); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %s %s %s %s", seq, tier, priority, pushed, lane))
	}
	want := []string{"1 lowest normal 1 1", "2 medium high 0 0", "3 - - - -", "4 - - - -", "5 - normal 0 0"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("rows\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// verifies: AIRA-442 — a minute sample holds the cap, CPU time, CPU pressure and
// VRAM figures the list reply shows, and NULL for each one that is not known.
// Mutations: the static limit stored for the ceiling; a stale GPU reading stored;
// zero for an unread counter.
func TestMemorySampleRecordsTheListFigures(t *testing.T) {
	now := time.Unix(100_000, 0)
	slice := observeSliceFixture(t)
	server := observeTestServer(t, slice)
	server.admitNow = func() time.Time { return now }
	read := func() string {
		t.Helper()
		now = now.Add(time.Millisecond)
		server.recordMemorySample(t.Context())
		var limit, cpu, pressure, reserved, free string
		if err := observeTestConn(t, server).QueryRow(`SELECT COALESCE(slice_cap_bytes,'-'), COALESCE(slice_cpu_usage_usec,'-'), COALESCE(cpu_pressure_some_avg10,'-'),
			COALESCE(vram_reserved_bytes,'-'), COALESCE(vram_free_bytes,'-') FROM confine_memory_samples ORDER BY at_ms DESC LIMIT 1`).Scan(&limit, &cpu, &pressure, &reserved, &free); err != nil {
			t.Fatal(err)
		}
		return strings.Join([]string{limit, cpu, pressure, reserved, free}, " ")
	}
	server.readCPUFrame = func(string) runner.ConfineCPUFrame { return runner.ConfineCPUFrame{} }
	if got := read(); got != fmt.Sprintf("%d - - - -", 50*observeTestGiB) {
		t.Fatalf("nothing known but the limit: %s", got)
	}
	server.readCPUFrame = func(string) runner.ConfineCPUFrame {
		return runner.ConfineCPUFrame{SliceUsageUsec: 77, SliceKnown: true, PressureSomeAvg10: 12.5, PressureKnown: true}
	}
	gpuJob := heldLease(1, observeTestGiB)
	gpuJob.vram = 6 * observeTestGiB
	server.admitQueue = queueOf(server, gpuJob)
	server.vramSnap.Store(&vramSnapshot{total: 16 * observeTestGiB, free: 3 * observeTestGiB, evaluated: true, sampledAt: now})
	if got := read(); got != fmt.Sprintf("%d 77 12.5 %d %d", 50*observeTestGiB, 6*observeTestGiB, 3*observeTestGiB) {
		t.Fatalf("all known: %s", got)
	}
	server.vramSnap.Store(&vramSnapshot{total: 16 * observeTestGiB, free: 3 * observeTestGiB, evaluated: true, sampledAt: now.Add(-24 * time.Hour)})
	if got := read(); !strings.HasSuffix(got, " -") {
		t.Fatalf("a stale GPU reading was recorded: %s", got)
	}
}
