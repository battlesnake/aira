package daemon

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/runner"
	"aira/internal/store"
	"aira/internal/testdeadline"
)

// AIRA-438. The small-job lane may start a job measured short beyond the CPU slot
// ceiling: docs/plans/2026-12-31-lane-cpu-overbook.md section 8. Letters follow it:
// C the ceiling, T every granted slot, P the overbooked part of T, N the bound.
//
// The seam is small_lane_test.go's (one evaluateAdmitQueue call per pass, no evaluator
// goroutine, a fake clock and memory reader). C is 32 (16 cores) and N is 4.

func overbookServer(t *testing.T, now *time.Time) *Server {
	t.Helper()
	current := int64(0)
	server := laneServer(t, laneE, &current, now)
	server.readCPUCores = func() int { return 16 }
	server.smallLaneCPUOverbook = 4
	return server
}

// slotLeases is n ordinary one-slot leases, seq 1..n, each booking 1100M: above the
// lane's job maximum, so they hold slots and no lane capacity. 32 of them leave
// 45056 − H(33) − 35200 = 5696M of RAM room.
func slotLeases(n int) []*admitWaiter {
	var leases []*admitWaiter
	for seq := int64(1); seq <= int64(n); seq++ {
		leases = append(leases, laneLease(seq, 1100*mib))
	}
	return leases
}

// shortJob is a queued lane job (256M, one slot) whose own history says it is short.
func shortJob(seq int64, now time.Time) *admitWaiter {
	waiter := laneJob(seq, 256*mib, now)
	waiter.fastClass, waiter.shortMeasured = fastProven, true
	return waiter
}

func shortJobs(first int64, n int, now time.Time) []*admitWaiter {
	var jobs []*admitWaiter
	for seq := first; seq < first+int64(n); seq++ {
		jobs = append(jobs, shortJob(seq, now))
	}
	return jobs
}

func grantedCount(waiters []*admitWaiter) int {
	n := 0
	for _, waiter := range waiters {
		if waiter.state == admitGranted {
			n++
		}
	}
	return n
}

// walkSlots re-derives T and P without the code under test.
func walkSlots(queue *sliceQueue) (total, overbooked int64) {
	for _, waiter := range queue.waiters {
		if waiter.state == admitGranted && waiter.accounted {
			total += waiter.cpu
			if waiter.cpuOverbooked {
				overbooked += waiter.cpu
			}
		}
	}
	return total, overbooked
}

func requireSlots(t *testing.T, queue *sliceQueue, total, overbooked int64) {
	t.Helper()
	if queue.cpuOutstanding != total || queue.cpuOverbooked != overbooked {
		t.Fatalf("slots T=%d P=%d, want T=%d P=%d", queue.cpuOutstanding, queue.cpuOverbooked, total, overbooked)
	}
	if walkT, walkP := walkSlots(queue); walkT != total || walkP != overbooked {
		t.Fatalf("an independent walk reads T=%d P=%d, want T=%d P=%d", walkT, walkP, total, overbooked)
	}
}

// verifies: AIRA-438 I1 — at 32 of 32 exactly N slots of measured-short jobs start, in
// slots and not in jobs, and each one that ends lets exactly one more slot start.
func TestLaneOverbookPoolIsBoundedInSlots(t *testing.T) {
	now := time.Unix(438000, 0)
	server := overbookServer(t, &now)
	queue := queueOf(server, slotLeases(32)...)
	jobs := shortJobs(40, 6, now)
	addWaiters(queue, jobs...)
	server.evaluateAdmitQueue(queue)
	for i, job := range jobs {
		requireLaneGranted(t, job, i < 4)
	}
	requireBlocked(t, jobs[4], "cpu")
	requireSlots(t, queue, 36, 4)

	server.evaluateAdmitQueue(queue)
	requireSlots(t, queue, 36, 4) // a second pass adds nothing

	endLease(queue, jobs[0])
	server.evaluateAdmitQueue(queue)
	requireLaneGranted(t, jobs[4], true)
	requireLaneGranted(t, jobs[5], false)
	requireSlots(t, queue, 36, 4)

	t.Run("two-slot jobs", func(t *testing.T) {
		server := overbookServer(t, &now)
		queue := queueOf(server, slotLeases(32)...)
		jobs := shortJobs(40, 3, now)
		for _, job := range jobs {
			job.cpu = 2
		}
		addWaiters(queue, jobs...)
		server.evaluateAdmitQueue(queue)
		if got := grantedCount(jobs); got != 2 {
			t.Fatalf("%d two-slot jobs granted, want 2", got)
		}
		requireSlots(t, queue, 36, 4)
	})
	t.Run("a two-slot job beside one free ordinary slot", func(t *testing.T) {
		// T = 34 is only 2 over C, but P is 3: a 2-slot grant would make P 5, and the next
		// ordinary grant would take T to C + N + 1.
		server := overbookServer(t, &now)
		leases := slotLeases(32)
		queue := queueOf(server, leases...)
		jobs := shortJobs(40, 3, now)
		addWaiters(queue, jobs...)
		server.evaluateAdmitQueue(queue)
		endLease(queue, leases[0])
		requireSlots(t, queue, 34, 3)
		pair := shortJob(50, now)
		pair.cpu = 2
		addWaiters(queue, pair)
		server.evaluateAdmitQueue(queue)
		requireLaneGranted(t, pair, false)
		endLease(queue, jobs[0])
		server.evaluateAdmitQueue(queue)
		requireLaneGranted(t, pair, true)
		requireSlots(t, queue, 35, 4)
	})
}

// verifies: AIRA-438 I2 — an overbooked job is used only when the ceiling refuses it: with
// a free ordinary slot a measured-short job takes that, and is not marked.
func TestLaneOverbookUsesAnOrdinarySlotFirst(t *testing.T) {
	now := time.Unix(438050, 0)
	server := overbookServer(t, &now)
	queue := queueOf(server, slotLeases(31)...)
	jobs := shortJobs(40, 2, now)
	addWaiters(queue, jobs...)
	server.evaluateAdmitQueue(queue)
	requireLaneGranted(t, jobs[0], true)
	requireLaneGranted(t, jobs[1], true)
	if jobs[0].cpuOverbooked || !jobs[1].cpuOverbooked {
		t.Fatalf("overbooked marks %v %v, want false true", jobs[0].cpuOverbooked, jobs[1].cpuOverbooked)
	}
	requireSlots(t, queue, 33, 1)
}

// verifies: AIRA-438 I1 — after a daemon restart the formerly overbooked leases are
// ordinary ones, so T − C holds the excess of every lease that is back when a grant is
// decided. For one that comes back later see the next test.
func TestLaneOverbookBoundSurvivesARestart(t *testing.T) {
	for _, test := range []struct{ held, granted int }{{32, 4}, {34, 2}, {36, 0}, {38, 0}} {
		t.Run(fmt.Sprintf("%d of 32", test.held), func(t *testing.T) {
			now := time.Unix(438100, 0)
			server := overbookServer(t, &now)
			var leases []*admitWaiter
			for seq := 1; seq <= test.held; seq++ {
				request := asHolder(admitRequest{scopeID: fmt.Sprintf("CONFINE-kept%d-%d-a", seq, 7000+seq), cpu: 1, vram: 0})
				leases = append(leases, newEstablishedWaiter(int64(seq), 1050*mib, 1, "redeclared", request, now))
			}
			queue := queueOf(server, leases...)
			jobs := shortJobs(60, 6, now)
			addWaiters(queue, jobs...)
			server.evaluateAdmitQueue(queue)
			if got := grantedCount(jobs); got != test.granted {
				t.Fatalf("%d granted, want %d", got, test.granted)
			}
			requireSlots(t, queue, int64(test.held+test.granted), int64(test.granted))
		})
	}
}

// verifies: AIRA-438 I1 — formerly overbooked leases that re-declare only after the pool
// has refilled are accepted on top of it (40 of 32, an excess of 2N: spec section 5), and
// nothing more is overbooked until the excess is back under N.
func TestLaneOverbookWaitsOutLateSurvivors(t *testing.T) {
	now := time.Unix(438125, 0)
	server := overbookServer(t, &now)
	server.admitManualEvaluation = true
	queue := queueOf(server, slotLeases(32)...)
	registerAdmitQueue(server, queue)
	jobs := shortJobs(60, 4, now)
	addWaiters(queue, jobs...)
	server.evaluateAdmitQueue(queue)
	requireSlots(t, queue, 36, 4)
	var late []*admitWaiter
	for n := 0; n < 4; n++ {
		request := asHolder(admitRequest{scopeID: reserveScopeID(t, "late", 4300+n), name: "late", owner: "session-a", cpu: 1, peerSameUID: true, reDeclare: true})
		_, lease, _, err := server.enqueueResolvedConfineAdmit("/slice", 256*mib, "redeclared", laneE, request)
		if err != nil {
			t.Fatal(err)
		}
		late = append(late, lease)
	}
	requireSlots(t, queue, 40, 4)

	next := shortJob(90, now)
	addWaiters(queue, next)
	for _, lease := range append(append([]*admitWaiter(nil), jobs...), late[0]) {
		server.evaluateAdmitQueue(queue)
		requireLaneGranted(t, next, false)
		endLease(queue, lease)
	}
	server.evaluateAdmitQueue(queue) // 35 of 32 and an empty pool
	requireLaneGranted(t, next, true)
	requireSlots(t, queue, 36, 1)
}

// verifies: AIRA-438 — a re-declare over a live daemon keeps the mark (the lease is still
// here); over a restarted one it is accepted past the ceiling as an ordinary lease.
func TestLaneOverbookedLeaseReDeclare(t *testing.T) {
	now := time.Unix(438150, 0)
	server := overbookServer(t, &now)
	server.admitManualEvaluation = true
	registerAdmitQueue(server, queueOf(server, slotLeases(32)...))
	request := asHolder(admitRequest{scopeID: reserveScopeID(t, "short", 4242), name: "short", owner: "session-a", signature: "sig", cpu: 1, peerSameUID: true,
		stats: runner.PeakRSSStats{TotalCount: 1, WallSampleCount: 1, P80WallMS: 1000}})
	queue, job, _, err := server.enqueueResolvedConfineAdmit("/slice", 256*mib, "pinned:client", laneE, request)
	if err != nil {
		t.Fatal(err)
	}
	server.evaluateAdmitQueue(queue)
	requireLaneGranted(t, job, true)
	requireSlots(t, queue, 33, 1)

	// The frame's cpu is a client's word and nothing checks it: 9 must not lift P over N.
	request.reDeclare, request.cpu = true, 9
	_, again, _, err := server.enqueueResolvedConfineAdmit("/slice", 256*mib, "redeclared", laneE, request)
	if err != nil || again != job || !job.cpuOverbooked {
		t.Fatalf("live re-declare: err=%v same=%v overbooked=%v", err, again == job, job.cpuOverbooked)
	}
	requireSlots(t, queue, 33, 1)
	request.cpu = 1

	restarted := overbookServer(t, &now)
	restarted.admitManualEvaluation = true
	registerAdmitQueue(restarted, queueOf(restarted, slotLeases(32)...))
	queue, kept, _, err := restarted.enqueueResolvedConfineAdmit("/slice", 256*mib, "redeclared", laneE, request)
	if err != nil || kept.state != admitGranted || kept.cpuOverbooked {
		t.Fatalf("restart re-declare: err=%v state=%v overbooked=%v", err, kept.state, kept.cpuOverbooked)
	}
	requireSlots(t, queue, 33, 0)
}

// verifies: AIRA-438 I2 — pool full, the queued head and a suite worker are granted from
// the first ordinary slots that free, however long the overbooked jobs have run; and the
// worker probe reports the ordinary slots, never the pool as a deficit.
func TestLaneOverbookDoesNotStarveOrdinaryWaiters(t *testing.T) {
	now := time.Unix(438200, 0)
	server := overbookServer(t, &now)
	leases := slotLeases(32)
	queue := queueOf(server, leases...)
	registerAdmitQueue(server, queue)
	long := shortJobs(40, 4, now) // measured short, and they will turn out long
	addWaiters(queue, long...)
	server.evaluateAdmitQueue(queue)
	requireSlots(t, queue, 36, 4)

	head := laneJob(50, 2048*mib, now)
	worker := laneJob(51, 1024*mib, now)
	worker.parentScopeID = leases[0].scopeID
	addWaiters(queue, head, worker)
	now = now.Add(time.Minute) // the misclassified jobs run on, past the lane's 60 s
	late := shortJob(52, now)
	addWaiters(queue, late)
	server.evaluateAdmitQueue(queue)
	for _, waiter := range []*admitWaiter{head, worker, late} {
		requireLaneGranted(t, waiter, false)
		requireBlocked(t, waiter, "cpu")
	}
	if got := server.workerAdmitSnapshot("/slice", 0, laneE, 0).AvailableCPU; got != 0 {
		t.Fatalf("probe available_cpu=%d, want 0", got)
	}

	endLease(queue, leases[30])
	endLease(queue, leases[31])
	if got := server.workerAdmitSnapshot("/slice", 0, laneE, 0).AvailableCPU; got != 2 {
		t.Fatalf("probe available_cpu=%d, want 2", got)
	}
	server.evaluateAdmitQueue(queue)
	requireLaneGranted(t, head, true)
	requireLaneGranted(t, worker, true)
	if head.cpuOverbooked || worker.cpuOverbooked {
		t.Fatal("an ordinary grant is marked overbooked")
	}
	requireSlots(t, queue, 36, 4)

	// A misclassified job gives its place back when it ends, and not before.
	requireLaneGranted(t, late, false)
	endLease(queue, long[0])
	server.evaluateAdmitQueue(queue)
	requireLaneGranted(t, late, true)
	requireSlots(t, queue, 36, 4)
}

// verifies: AIRA-438 I2 — an overbooked job that ends frees no ordinary slot.
func TestLaneOverbookReleaseFreesNoOrdinarySlot(t *testing.T) {
	now := time.Unix(438250, 0)
	server := overbookServer(t, &now)
	queue := queueOf(server, slotLeases(32)...)
	jobs := shortJobs(40, 4, now)
	addWaiters(queue, jobs...)
	server.evaluateAdmitQueue(queue)
	head := laneJob(50, 2048*mib, now)
	addWaiters(queue, head)
	endLease(queue, jobs[0])
	server.evaluateAdmitQueue(queue)
	requireLaneGranted(t, head, false)
	requireBlocked(t, head, "cpu")
	requireSlots(t, queue, 35, 3)
}

// verifies: AIRA-438 I3 — a job that needs no slot is never refused by the CPU ledger, even
// while that ledger is over its ceiling. With the lane off too: this one is a repair of the
// ordinary fit, not part of the switch.
func TestZeroSlotJobIsNeverBlockedByCPU(t *testing.T) {
	for _, lane := range []bool{true, false} {
		now := time.Unix(438300, 0)
		server := overbookServer(t, &now)
		if !lane {
			server.smallLaneCap, server.smallLaneCPUOverbook = 0, 0
		}
		leases := slotLeases(32)
		leases[0].cpu = 3 // 34 of 32
		service := laneJob(50, 2048*mib, now)
		service.cpu, service.service = 0, true
		queue := queueOf(server, append(leases, service)...)
		server.evaluateAdmitQueue(queue)
		requireLaneGranted(t, service, true)
		requireSlots(t, queue, 34, 0)
	}
}

// verifies: AIRA-438 I4 — only a job's measured history makes it eligible, through the
// real enqueue. A declared --timeout, a missing history and an unreadable one do not.
func TestLaneOverbookEligibilityIsMeasured(t *testing.T) {
	short := runner.PeakRSSStats{TotalCount: 1, SampleCount: 1, WallSampleCount: 1, P80WallMS: 60_000}
	long := short
	long.P80WallMS = 60_001
	for _, test := range []struct {
		name          string
		stats, family runner.PeakRSSStats
		timeoutMS     int64
		readErr       error
		want          bool
	}{
		{name: "no history"},
		{name: "no history, --timeout 30s", timeoutMS: 30_000},
		{name: "P80 60 s", stats: short, want: true},
		{name: "P80 60 s and --timeout 30s", stats: short, timeoutMS: 30_000, want: true},
		{name: "P80 just over 60 s", stats: long},
		{name: "P80 just over 60 s, --timeout 30s", stats: long, timeoutMS: 30_000},
		{name: "command key short, no runs of its own", family: short},
		{name: "command key short, its own runs long", stats: long, family: short},
		{name: "history unreadable", readErr: errors.New("unreadable")},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(438350, 0)
			server := overbookServer(t, &now)
			server.admitManualEvaluation = true
			registerAdmitQueue(server, queueOf(server, slotLeases(32)...))
			request := asHolder(admitRequest{scopeID: reserveScopeID(t, "short", 4242), name: "short", owner: "session-a", signature: "sig",
				cpu: 1, timeoutMS: test.timeoutMS, stats: test.stats, familyStats: test.family})
			if test.readErr != nil {
				server.admitPeakHistory = func(context.Context, string) (runner.PeakRSSStats, error) { return short, test.readErr }
				server.populateAdmitPeakStats(&request)
			}
			queue, job, _, err := server.enqueueResolvedConfineAdmit("/slice", 256*mib, "pinned:client", laneE, request)
			if err != nil {
				t.Fatal(err)
			}
			server.evaluateAdmitQueue(queue)
			requireLaneGranted(t, job, test.want)
			if job.cpuOverbooked != test.want {
				t.Fatalf("cpuOverbooked=%v, want %v", job.cpuOverbooked, test.want)
			}
		})
	}
}

// verifies: AIRA-438 I4 — through the real history store, a command line is judged by its
// own runs only. The family its command key names (another command line of the same
// program and subcommand) never counts; a label never names a family at all
// (TestALabelDecidesNothingAtAdmission). The same command line with its own short runs is
// overbooked. Mutation: judge by the family.
func TestLaneOverbookReadsItsOwnRunsOnly(t *testing.T) {
	now := time.Unix(438360, 0)
	history, _ := estimateServer(t, &now)
	seeded, argv := []string{"git", "status"}, []string{"git", "status", "--ignored"}
	key := runner.NormalizedResourceCommandKey(argv, false)
	seedRuns(t, history, overbookSignature(t, seeded), runner.NormalizedResourceCommandKey(seeded, false), 1000, 1000, 1000)
	admit := func() *admitWaiter {
		job, request := admitFromHistory(t, history, &now, overbookSignature(t, argv), key)
		if request.familyStats.WallSampleCount != 3 {
			t.Fatalf("the family's 3 runs were not read: %+v", request.familyStats)
		}
		return job
	}
	if job := admit(); job.cpuOverbooked || job.state != admitQueued {
		t.Fatalf("a command line with no runs of its own: overbooked=%v state=%v, want it queued", job.cpuOverbooked, job.state)
	}
	seedRuns(t, history, overbookSignature(t, argv), "own", 1000)
	if job := admit(); !job.cpuOverbooked || job.state != admitGranted {
		t.Fatalf("a command line with a short run of its own: overbooked=%v state=%v, want it granted on an extra slot", job.cpuOverbooked, job.state)
	}
}

func overbookSignature(t *testing.T, argv []string) string {
	t.Helper()
	signature, err := runner.ResourceSignature(nil, nil, argv)
	if err != nil {
		t.Fatal(err)
	}
	return signature
}

// admitFromHistory sends one job through the real history read and the real enqueue, with
// every ordinary slot booked, and runs one pass.
func admitFromHistory(t *testing.T, history *Server, now *time.Time, signature, key string) (*admitWaiter, admitRequest) {
	t.Helper()
	server := overbookServer(t, now)
	server.db = history.db
	server.admitManualEvaluation = true
	registerAdmitQueue(server, queueOf(server, slotLeases(32)...))
	request := asHolder(estimateRequest("fresh", 4243, signature, key))
	server.populateAdmitPeakStats(&request)
	if !request.statsAttempted || request.statsErr != nil {
		t.Fatalf("the history was not read: %v", request.statsErr)
	}
	queue, job, _, err := server.enqueueResolvedConfineAdmit("/slice", 256*mib, "pinned:client", laneE, request)
	if err != nil {
		t.Fatal(err)
	}
	server.evaluateAdmitQueue(queue)
	return job, request
}

// verifies: AIRA-438 I4 — through the real history store, one short run counts only for the
// command line that made it. A signature with a redacted value stands for every command
// line that differs only there, so it never qualifies, not even for the same value: which
// one ran is not recorded. Nor does a run in another repository, or one that ended in OOM.
// Each redacted row checks that the two command lines do share the history, so it cannot
// pass for want of one; three runs of one redacted signature are no better than one, and
// the mark is read from the request's whole signature, not the waiter's bounded copy.
// Mutation: drop the redaction condition, or either mark, or read waiter.signature.
func TestLaneOverbookIgnoresAHistoryOthersShare(t *testing.T) {
	const here = "aaaaaaaaaaaaaaaa" // estimateRequest's
	check := []string{"./check", "--all"}
	// The waiter keeps a bounded copy of the signature (512 runes); this redaction lies
	// beyond it, so only the request's own signature shows it.
	longRedacted := []string{"./check", strings.Repeat("x", 600), "--token", "a"}
	if full := overbookSignature(t, longRedacted); !runner.SignatureHidesAValue(full) || runner.SignatureHidesAValue(boundedAdmitSignature(full)) {
		t.Fatal("the long row's redaction is not past the bounded signature")
	}
	for _, test := range []struct {
		name        string
		ran, argv   []string
		repo        string
		oom         bool
		runs        int
		wallSamples int64
		want        bool
	}{
		{name: "its own short run", ran: check, argv: check, repo: here, wallSamples: 1, want: true},
		{name: "option value", ran: []string{"git", "log", "--author", "a"}, argv: []string{"git", "log", "--author", "b"}, repo: here, wallSamples: 1},
		{name: "assignment", ran: []string{"make", "test", "TEST_KEYS=fast"}, argv: []string{"make", "test", "TEST_KEYS=slow"}, repo: here, wallSamples: 1},
		{name: "a command as the value", ran: []string{"sh", "-c", `eval "$1"`, "--token", "true"}, argv: []string{"sh", "-c", `eval "$1"`, "--token", "make all"}, repo: here, wallSamples: 1},
		{name: "inside a shell string", ran: []string{"sh", "-c", "run --key a"}, argv: []string{"sh", "-c", "run --key b"}, repo: here, wallSamples: 1},
		{name: "login in a URL", ran: []string{"get", "https://a@host/x"}, argv: []string{"get", "https://b@host/x"}, repo: here, wallSamples: 1},
		{name: "the same redacted value again", ran: []string{"git", "log", "--author", "a"}, argv: []string{"git", "log", "--author", "a"}, repo: here, wallSamples: 1},
		{name: "three runs of the same redacted value", ran: []string{"git", "log", "--author", "a"}, argv: []string{"git", "log", "--author", "a"}, repo: here, runs: 3, wallSamples: 3},
		{name: "a redacted value past rune 512", ran: longRedacted, argv: longRedacted, repo: here, wallSamples: 1},
		{name: "another repository", ran: check, argv: check, repo: "bbbbbbbbbbbbbbbb"},
		{name: "ended in OOM", ran: check, argv: check, repo: here, oom: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(438370, 0)
			history, _ := estimateServer(t, &now)
			peak, wall := int64(100*mib), int64(1000)
			for run := 0; run < max(test.runs, 1); run++ {
				if err := history.db.RecordConfinePeak(context.Background(), store.ResourcePeakObservation{
					Kind: store.ResourcePeakKindConfine, Signature: overbookSignature(t, test.ran), CommandKey: "other", Peak: &peak, WallMS: &wall,
					Repo: test.repo, OOM: test.oom, At: time.Unix(int64(1000+run), 0),
				}); err != nil {
					t.Fatal(err)
				}
			}
			job, request := admitFromHistory(t, history, &now, overbookSignature(t, test.argv), "key")
			if int64(request.stats.WallSampleCount) != test.wallSamples {
				t.Fatalf("read %d timed runs, want %d", request.stats.WallSampleCount, test.wallSamples)
			}
			if job.cpuOverbooked != test.want || (job.state == admitGranted) != test.want {
				t.Fatalf("overbooked=%v state=%v, want overbooked %v", job.cpuOverbooked, job.state, test.want)
			}
		})
	}
}

// verifies: AIRA-438 I5, I6, I7 — every gate and every memory rule that stops a lane grant
// stops an overbooked one. Each row's control is the same fixture without the gate, where
// the job is overbooked: a row cannot pass because its fixture could never grant.
func TestLaneOverbookPassesNoGate(t *testing.T) {
	type fixture struct {
		server *Server
		queue  *sliceQueue
		job    *admitWaiter
		now    *time.Time
	}
	for _, test := range []struct {
		name     string
		gate     func(f fixture)
		laneWait string
		blocked  []string
	}{
		{"pushed reference", func(f fixture) {
			head := laneJob(50, 2048*mib, *f.now)
			addWaiters(f.queue, head)
			pushWaiter(f.queue, head)
		}, laneWaitPushed, []string{"cpu"}},
		{"exclusive drain", func(f fixture) {
			drain := laneJob(50, 2048*mib, *f.now)
			drain.exclusive = true
			addWaiters(f.queue, drain)
		}, "", []string{"exclusive"}},
		{"exclusive hold", func(f fixture) { f.queue.waiters[0].exclusive = true }, "", []string{"exclusive"}},
		{"restart freeze", func(f fixture) {
			f.server.restartFreezeUntilNanos.Store(f.now.Add(time.Hour).UnixNano())
		}, "", []string{"restart-freeze"}},
		{"fitting sub-reservation", func(f fixture) {
			worker := laneJob(50, 512*mib, *f.now)
			worker.cpu, worker.parentScopeID = 0, f.queue.waiters[0].scopeID
			addWaiters(f.queue, worker)
		}, "", []string{"cpu"}},
		{"aged RAM-blocked reference", func(f fixture) {
			addWaiters(f.queue, laneJob(35, 20000*mib, f.now.Add(-11*time.Minute))) // ahead of the job
		}, "", []string{"cpu"}},
		{"no RAM room", func(f fixture) {
			f.server.admitReadMemory = func(string) (int64, int64, int64, bool, string) { return 43000 * mib, laneE, 0, true, "" }
		}, "", []string{"ram", "cpu"}},
		{"lane capacity full", func(f fixture) { f.server.smallLaneCap = 100 * mib }, laneWaitFull, []string{"cpu"}},
		{"kept back for the reference", func(f fixture) {
			// 45056 − H(1) = 42944 holds it alone; 45056 − H(2) − 256 = 42624 does not.
			head := laneJob(35, 42900*mib, *f.now)
			addWaiters(f.queue, head)
		}, laneWaitKept, []string{"cpu"}},
		{"a suite worker", func(f fixture) { f.job.parentScopeID = f.queue.waiters[0].scopeID }, "", []string{"cpu"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, gated := range []bool{false, true} {
				now := time.Unix(438400, 0)
				server := overbookServer(t, &now)
				f := fixture{server, queueOf(server, slotLeases(32)...), shortJob(40, now), &now}
				addWaiters(f.queue, f.job)
				if gated {
					test.gate(f)
				}
				server.evaluateAdmitQueue(f.queue)
				requireLaneGranted(t, f.job, !gated)
				if f.job.cpuOverbooked == gated {
					t.Fatalf("gated=%v cpuOverbooked=%v", gated, f.job.cpuOverbooked)
				}
				if gated {
					requireLaneWait(t, f.job, test.laneWait)
					requireBlocked(t, f.job, test.blocked...)
				}
			}
		})
	}
}

// verifies: AIRA-438 I5 — the last place goes to the first eligible waiter in the one
// ordering function's own output, whatever tiers that holds.
func TestLaneOverbookFollowsTheQueueOrder(t *testing.T) {
	now := time.Unix(438450, 0)
	server := overbookServer(t, &now)
	server.smallLaneCPUOverbook = 1
	queue := queueOf(server, slotLeases(32)...)
	first, second := shortJob(40, now), shortJob(41, now)
	second.high = true
	addWaiters(queue, first, second)
	order := admitOrderLocked(queue, nil, now)
	if order[0] == first {
		t.Fatal("fixture: arrival order and queue order agree, so the test could not tell them apart")
	}
	server.evaluateAdmitQueue(queue)
	requireLaneGranted(t, order[0], true)
	requireLaneGranted(t, order[1], false)
	requireSlots(t, queue, 33, 1)
}

// verifies: AIRA-438 I1 — auto-resize leaves an overbooked lease alone (a downgrade would
// open a place that the unchecked rebound then takes back), and an ordinary lease's rebound
// past the ceiling takes room from the pool.
func TestLaneOverbookAndAutoResize(t *testing.T) {
	now := time.Unix(438500, 0)
	server := overbookServer(t, &now)
	leases := slotLeases(32)
	queue := queueOf(server, leases...)
	registerAdmitQueue(server, queue)
	jobs := shortJobs(40, 6, now)
	addWaiters(queue, jobs...)
	server.evaluateAdmitQueue(queue)
	requireSlots(t, queue, 36, 4)

	now = now.Add(10 * time.Minute)
	resize := func(rate float64, waiters ...*admitWaiter) {
		var samples []autoResizeSample
		for _, waiter := range waiters {
			samples = append(samples, autoResizeSample{scopeID: waiter.scopeID, hasCPURate: true, cpuRate: rate, idleFor: autoResizeCPUIdleWindow})
		}
		state := newAutoResizeState()
		server.applyAutoResizeUpdates("/slice", autoResizeEnforce, samples, &state, now, func(string, ...any) {})
	}
	for _, lease := range leases[:3] {
		lease.grantedAt = now.Add(-10 * time.Minute)
	}
	resize(0, append(append([]*admitWaiter(nil), jobs[:4]...), leases[:3]...)...)
	if jobs[0].cpu != 1 || leases[0].cpu != 0 {
		t.Fatalf("after an idle pass: overbooked cpu=%d ordinary cpu=%d, want 1 and 0", jobs[0].cpu, leases[0].cpu)
	}
	requireSlots(t, queue, 33, 4)

	// Three ordinary jobs take the freed slots; the idle leases then resume: 35 ordinary.
	addWaiters(queue, laneJob(50, 1100*mib, now), laneJob(51, 1100*mib, now), laneJob(52, 1100*mib, now))
	for _, job := range jobs[4:] {
		job.state = admitReleased
	}
	server.evaluateAdmitQueue(queue)
	requireSlots(t, queue, 36, 4)
	resize(1, leases[:3]...)
	requireSlots(t, queue, 39, 4)

	// Three overbooked jobs end: P is 1, but T − C is 4, so nothing more starts beyond C.
	for _, job := range jobs[:3] {
		endLease(queue, job)
	}
	late := shortJob(60, now)
	addWaiters(queue, late)
	server.evaluateAdmitQueue(queue)
	requireLaneGranted(t, late, false)
	endLease(queue, leases[0])
	server.evaluateAdmitQueue(queue)
	requireLaneGranted(t, late, true)
	requireSlots(t, queue, 36, 2)
}

// verifies: AIRA-438 I1, I2, I6, I11 — a random walk of arrivals, releases, idle downgrades,
// rebounds and restarts: after every step T and P equal an independent walk; at every
// overbook grant P <= N, T <= C + N and the two-horizon memory ceiling holds; and no pass
// takes the ordinary slots over the ceiling.
func TestLaneOverbookDerivedProperty(t *testing.T) {
	const slots, limit = int64(8), int64(3)
	for _, on := range []bool{true, false} {
		now := time.Unix(438600, 0)
		current := int64(0)
		server := laneServer(t, laneE, &current, &now)
		server.readCPUCores = func() int { return 4 }
		server.smallLaneCPUOverbook = 0
		if on {
			server.smallLaneCPUOverbook = limit
		}
		overbooked := 0
		server.smallLaneGrantObserver = func(queue *sliceQueue, granted, _ *admitWaiter, _ laneOccupancy, effectiveMaximum int64) {
			if !granted.cpuOverbooked {
				return
			}
			overbooked++
			if total, pool := walkSlots(queue); pool > limit || total > slots+limit {
				t.Fatalf("grant %d left T=%d P=%d over C=%d N=%d", granted.seq, total, pool, slots, limit)
			}
			if !granted.shortMeasured || granted.isSubReservation() || granted.ledgerCharge() > server.smallLaneJobMax {
				t.Fatalf("grant %d was not eligible", granted.seq)
			}
			ramRamp, _ := queueRampLocked(queue, now)
			if avail := twoHorizonAvailable(current, effectiveMaximum, 0, queue.outstanding, ramRamp, server.admitSliceHeadroom(queue.supervisorJobs)); avail < 0 {
				t.Fatalf("grant %d broke the memory ceiling by %d", granted.seq, -avail)
			}
		}
		rng := rand.New(rand.NewSource(438))
		queue := queueOf(server)
		seq := int64(0)
		pick := func() *admitWaiter {
			var granted []*admitWaiter
			for _, waiter := range queue.waiters {
				if waiter.state == admitGranted {
					granted = append(granted, waiter)
				}
			}
			if len(granted) == 0 {
				return nil
			}
			return granted[rng.Intn(len(granted))]
		}
		for step := 0; step < 6000; step++ {
			switch op := rng.Intn(20); {
			case op < 8:
				seq++
				waiter := laneJob(seq, []int64{128, 256, 1024, 2048, 9000}[rng.Intn(5)]*mib, now)
				waiter.cpu = int64(rng.Intn(4))
				if rng.Intn(2) == 0 {
					waiter.fastClass, waiter.shortMeasured = fastProven, true
				}
				if parent := pick(); parent != nil && rng.Intn(6) == 0 {
					waiter.parentScopeID = parent.scopeID
				}
				addWaiters(queue, waiter)
			case op < 13:
				if lease := pick(); lease != nil {
					endLease(queue, lease)
				}
			case op < 15:
				if lease := pick(); lease != nil {
					rate, state := float64(rng.Intn(2)), newAutoResizeState()
					applyAutoResizeCPULocked(autoResizeEnforce, lease, rate, time.Hour, time.Hour, &state, func(string, ...any) {})
					addWaiters(queue)
				}
			case op < 16 && rng.Intn(20) == 0: // a restart: every lease comes back ordinary
				for _, lease := range queue.waiters {
					lease.cpuOverbooked, lease.shortMeasured, lease.fastClass = false, false, fastNone
				}
				addWaiters(queue)
			default:
				before := queue.cpuOrdinary()
				server.evaluateAdmitQueue(queue)
				if after := queue.cpuOrdinary(); after > slots && after > before {
					t.Fatalf("step %d: a pass took the ordinary slots from %d to %d of %d", step, before, after, slots)
				}
				now = now.Add(5 * time.Second)
			}
			total, pool := walkSlots(queue)
			if queue.cpuOutstanding != total || queue.cpuOverbooked != pool {
				t.Fatalf("step %d: cached T=%d P=%d, walk T=%d P=%d", step, queue.cpuOutstanding, queue.cpuOverbooked, total, pool)
			}
		}
		if on != (overbooked > 0) {
			t.Fatalf("switch on=%v made %d overbook grants", on, overbooked)
		}
	}
}

// verifies: AIRA-438 I8 — with the switch off, with the lane off, and in CI mode, nothing is
// overbooked and the published limit is 0.
func TestLaneOverbookOff(t *testing.T) {
	for name, off := range map[string]func(*Server){
		"switch off": func(s *Server) { s.smallLaneCPUOverbook = 0 },
		"lane off":   func(s *Server) { s.smallLaneCap = 0 },
		"ci-shim":    func(s *Server) { s.confineMode = runner.ConfineModeShim },
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(438700, 0)
			server := overbookServer(t, &now)
			if server.laneCPUOverbookLimit() != 4 {
				t.Fatalf("fixture limit=%d, want 4", server.laneCPUOverbookLimit())
			}
			off(server)
			if server.laneCPUOverbookLimit() != 0 {
				t.Fatalf("limit=%d, want 0", server.laneCPUOverbookLimit())
			}
			queue := queueOf(server, slotLeases(32)...)
			jobs := shortJobs(40, 3, now)
			addWaiters(queue, jobs...)
			server.evaluateAdmitQueue(queue)
			if grantedCount(jobs) != 0 {
				t.Fatalf("%d granted beyond the ceiling", grantedCount(jobs))
			}
			requireSlots(t, queue, 32, 0)
		})
	}
}

// verifies: AIRA-438 I8 — the lane's own tests hold with the switch off and on: laneServer
// ships it on, and this runs the ones that decide a grant again with it off.
func TestSmallLaneTestsHoldWithOverbookOff(t *testing.T) {
	previous := laneServerCPUOverbook
	laneServerCPUOverbook = 0
	defer func() { laneServerCPUOverbook = previous }()
	for name, test := range map[string]func(*testing.T){
		"T1": TestSmallLaneT1Incident, "T1b": TestSmallLaneT1bNoCPUSlot, "T2": TestSmallLaneT2LedgerFull,
		"T3": TestSmallLaneT3LaneFull, "T4": TestSmallLaneT4GuardSilt, "T5": TestSmallLaneT5GuardCPU,
		"T6": TestSmallLaneT6GuardVRAM, "T7": TestSmallLaneT7Pushed, "T8": TestSmallLaneT8High,
		"T9": TestSmallLaneT9Exclusivity, "T10": TestSmallLaneT10RestartFreeze, "T11": TestSmallLaneT11FreezeAndBackstop,
		"T12": TestSmallLaneT12PinCharge, "T13": TestSmallLaneT13RestartReconnect, "T13c": TestSmallLaneT13cRestartRaisesS,
		"T14": TestSmallLaneT14Resize, "T15": TestSmallLaneT15Parents, "T16": TestSmallLaneT16ScopeLess,
		"T18": TestSmallLaneT18OffIsToday, "T19": TestSmallLaneT19DerivedProperty, "T20": TestSmallLaneT20Boundaries,
		"T21": TestSmallLaneT21Priority, "T22": TestSmallLaneT22FirstFit, "T23": TestSmallLaneT23OneRoom,
		"T24": TestSmallLaneT24GuardMasked, "T25": TestSmallLaneT25Reference, "T25e": TestSmallLaneT25eNoGuardAgainstItself,
		"T26": TestSmallLaneT26SubReservation, "real path": TestSmallLaneRealPathMultiPass,
	} {
		t.Run(name, test)
	}
}

// verifies: AIRA-438 section 4.4 — unset is an eighth of the ceiling and at least 1, off is
// 0, 1 to 64 is itself, and everything else refuses to start the daemon.
func TestLaneCPUOverbookFromEnv(t *testing.T) {
	for _, test := range []struct {
		raw     string
		ceiling int64
		want    int64
		invalid bool
	}{
		{raw: "", ceiling: 32, want: 4}, {raw: "", ceiling: 8, want: 1}, {raw: "", ceiling: 4, want: 1}, {raw: "", ceiling: 256, want: 32},
		{raw: "off", ceiling: 32}, {raw: "1", ceiling: 32, want: 1}, {raw: " 2 ", ceiling: 32, want: 2}, {raw: "64", ceiling: 32, want: 64},
		{raw: "0", ceiling: 32, invalid: true}, {raw: "65", ceiling: 32, invalid: true}, {raw: "-1", ceiling: 32, invalid: true},
		{raw: "4G", ceiling: 32, invalid: true}, {raw: "on", ceiling: 32, invalid: true},
	} {
		t.Setenv("AIRA_DAEMON_SMALL_LANE_CPU_OVERBOOK", test.raw)
		got, err := laneCPUOverbookFromEnv(test.ceiling)
		if test.invalid {
			if err == nil || !containsCode(err.Error(), "E_CONFIG_INVALID") {
				t.Errorf("%q: %d %v, want E_CONFIG_INVALID", test.raw, got, err)
			}
		} else if err != nil || got != test.want {
			t.Errorf("%q at %d slots: %d %v, want %d", test.raw, test.ceiling, got, err, test.want)
		}
	}
}

// verifies: AIRA-438 I10 — the journal, the snapshot, the listing and the dump name exactly
// the overbooked jobs, and state P beside T.
func TestLaneOverbookIsReported(t *testing.T) {
	now := time.Now()
	server := overbookServer(t, &now)
	slice := t.TempDir()
	server.admitResolveSlice = func(string) (string, bool, string) { return slice, true, "" }
	queue := queueOf(server, slotLeases(31)...)
	queue.path = slice
	registerAdmitQueue(server, queue)
	ordinary, over := shortJob(40, now), shortJob(41, now)
	ordinary.scopeID, over.scopeID = reserveScopeID(t, "ordinary", 5301), reserveScopeID(t, "over", 5302)
	addWaiters(queue, ordinary, over)
	reserveScopeDir(t, slice, ordinary.scopeID, 256*mib, mib)
	reserveScopeDir(t, slice, over.scopeID, 256*mib, mib)

	lines := captureLaneLog(t, func() { server.evaluateAdmitQueue(queue) })
	for _, want := range []string{
		"overbook=0 pool=0/4 cpu=32/32 scope=" + ordinary.scopeID,
		"overbook=1 pool=1/4 cpu=33/32 scope=" + over.scopeID,
	} {
		if !strings.Contains(strings.Join(lines, "\n"), want) {
			t.Errorf("journal lacks %q:\n%s", want, strings.Join(lines, "\n"))
		}
	}

	listing := reserveListing(t, server)
	if reserveScopeByID(t, listing, ordinary.scopeID).CPUOverbooked || !reserveScopeByID(t, listing, over.scopeID).CPUOverbooked {
		t.Error("the listing marks the wrong rows")
	}
	if r := listing.SliceReserve; r.CPUOutstandingCores != 33 || r.CPUOverbookedCores != 1 || r.CPUCeilingCores != 32 || r.LaneCPUOverbookLimit != 4 {
		t.Errorf("reply T=%d P=%d C=%d N=%d, want 33 1 32 4", r.CPUOutstandingCores, r.CPUOverbookedCores, r.CPUCeilingCores, r.LaneCPUOverbookLimit)
	}
	queues, waiters := server.buildConfineDumpQueuesAndWaiters()
	if len(queues) != 1 || queues[0].CPUOutstandingCores != 33 || queues[0].CPUOverbookedCores != 1 {
		t.Errorf("dump queue rows %+v", queues)
	}
	for _, row := range waiters {
		if row.CPUOverbooked != (row.ScopeID == over.scopeID) {
			t.Errorf("dump row %s cpu_overbooked=%v", row.ScopeID, row.CPUOverbooked)
		}
	}
	if line := server.smallLaneStartupLine(); !strings.HasSuffix(line, ", cpu overbook 4") {
		t.Errorf("startup line %q", line)
	}
	server.smallLaneCPUOverbook = 0
	if line := server.smallLaneStartupLine(); !strings.HasSuffix(line, ", cpu overbook off") {
		t.Errorf("startup line %q", line)
	}
}

// overbookLiveServer is a daemon with its real evaluator goroutine, C = 4 and N = 2, all
// four ordinary slots held by one connected job, and a history that calls every command
// short. max is the most slots ever held beyond the ceiling.
func overbookLiveServer(t *testing.T) (server *Server, max *atomic.Int64, closeHolder func()) {
	t.Helper()
	var maximum atomic.Int64
	maximum.Store(1 << 40)
	server = admitTestServer(&maximum)
	server.admitPollInterval = 5 * time.Millisecond
	server.readCPUCores = func() int { return 2 }
	server.smallLaneCap, server.smallLaneJobMax, server.smallLaneCPUOverbook = 1<<40, 1<<30, 2
	server.peerCredential = func(net.Conn) (int, int, error) { return os.Geteuid(), os.Getpid(), nil }
	server.admitPeakHistory = staticPeakHistory(runner.PeakRSSStats{TotalCount: 1, WallSampleCount: 1, P80WallMS: 1000})
	max = new(atomic.Int64)
	server.smallLaneGrantObserver = func(queue *sliceQueue, _, _ *admitWaiter, _ laneOccupancy, _ int64) {
		total, pool := walkSlots(queue)
		if excess := total - 4; excess > max.Load() {
			max.Store(excess)
		}
		if pool > 2 || total > 6 {
			t.Errorf("T=%d P=%d over C=4 N=2", total, pool)
		}
	}
	holder, client := net.Pipe()
	args := e2eConfineAdmitArgs(1<<31, "CONFINE-holder-5101-zz", "holder")
	args["cpu"], args["cpu_pinned"], args["signature"] = int64(4), true, "sig-holder"
	go func() { defer holder.Close(); server.admitConnection(holder, args) }()
	e2eDrainGrant(client)
	return server, max, func() { _ = client.Close() }
}

func overbookArgs(name string, n int) map[string]any {
	args := e2eConfineAdmitArgs(1<<20, fmt.Sprintf("CONFINE-%s-5101-%d", name, n), name)
	args["signature"], args["cpu"] = "sig-"+name, int64(1)
	return args
}

func waitPool(t *testing.T, server *Server, total, pool int64) {
	t.Helper()
	deadline := time.Now().Add(testdeadline.Wait(5 * time.Second))
	var snapshot admitSnapshot
	for time.Now().Before(deadline) {
		if snapshot = server.admitSliceSnapshot("/slice"); snapshot.cpuOutstanding == total && snapshot.cpuOverbooked == pool {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("slots settled at T=%d P=%d, want T=%d P=%d", snapshot.cpuOutstanding, snapshot.cpuOverbooked, total, pool)
}

// verifies: AIRA-438 I1 — over real connections with concurrent arrivals, 40 short jobs all
// finish through a pool of 2 while the four ordinary slots stay held, and the pool empties.
// Run with -race.
func TestLaneOverbookConcurrentAdmits(t *testing.T) {
	server, most, closeHolder := overbookLiveServer(t)
	defer closeHolder()
	const jobs = 40
	done := make(chan error, jobs)
	for n := 0; n < jobs; n++ {
		go func() {
			serverConn, clientConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				server.admitConnection(serverConn, overbookArgs(fmt.Sprintf("job%d", n), n+1))
			}()
			var frame ResponseFrame
			err := readFrame(clientConn, &frame)
			if err == nil && !strings.Contains(string(frame.Data), `"cpu_overbooked":true`) {
				err = fmt.Errorf("job %d: grant %s carries no cpu_overbooked", n, frame.Data)
			}
			time.Sleep(time.Millisecond)
			_ = clientConn.Close()
			done <- err
		}()
	}
	for n := 0; n < jobs; n++ {
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(testdeadline.Wait(20 * time.Second)):
			t.Fatal("the short jobs stopped finishing: a pool place was not returned")
		}
	}
	waitPool(t, server, 4, 0)
	if most.Load() != 2 {
		t.Fatalf("most slots beyond the ceiling = %d, want 2", most.Load())
	}
}

// verifies: AIRA-438 — a pool place comes back on every way out. A job's normal end, crash,
// OOM kill, `confine --kill` and a lost client all reach the daemon as the end of the
// lease's connection; the other two ways are a grant that could not be written and the
// stale-lease reaper's discharge.
func TestLaneOverbookPlaceIsReturnedOnEveryExit(t *testing.T) {
	admit := func(t *testing.T, server *Server) net.Conn {
		t.Helper()
		serverConn, clientConn := net.Pipe()
		go func() { defer serverConn.Close(); server.admitConnection(serverConn, overbookArgs("job", 1)) }()
		return clientConn
	}
	t.Run("connection ends", func(t *testing.T) {
		server, _, closeHolder := overbookLiveServer(t)
		defer closeHolder()
		client := admit(t, server)
		go e2eDrainGrant(client)
		waitPool(t, server, 5, 1)
		_ = client.Close()
		waitPool(t, server, 4, 0)
	})
	t.Run("grant not written", func(t *testing.T) {
		server, _, closeHolder := overbookLiveServer(t)
		defer closeHolder()
		reached := make(chan struct{})
		server.admitBeforeWrite = func(waiter *admitWaiter) {
			if waiter.cpuOverbooked {
				close(reached)
			}
		}
		server.admitWriteFrame = func(net.Conn, any) error { return errors.New("client gone") }
		client := admit(t, server)
		defer client.Close()
		waitClosed(t, reached, "an overbooked grant")
		waitPool(t, server, 4, 0)
	})
	t.Run("reaped as stale", func(t *testing.T) {
		now := time.Unix(438800, 0)
		server := overbookServer(t, &now)
		queue := queueOf(server, slotLeases(32)...)
		registerAdmitQueue(server, queue)
		job := shortJob(40, now)
		addWaiters(queue, job)
		server.evaluateAdmitQueue(queue)
		requireSlots(t, queue, 33, 1)
		now = now.Add(time.Hour)
		if !server.dischargeReapedStaleLease(staleLeaseCandidate{queue: queue, waiter: job, scopeID: job.scopeID}, time.Minute) {
			t.Fatal("the reaper did not discharge the lease")
		}
		requireSlots(t, queue, 32, 0)
	})
}

// verifies: AIRA-438 I9 — the pool never widens the up-front refusal: a request for more
// slots than the ceiling is refused at once, with pool room.
func TestLaneOverbookNeverWidensTheCeilingRefusal(t *testing.T) {
	server, _, closeHolder := overbookLiveServer(t)
	defer closeHolder()
	args := overbookArgs("wide", 1)
	args["cpu"], args["cpu_pinned"] = int64(5), true
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	go func() { defer serverConn.Close(); server.admitConnection(serverConn, args) }()
	var frame ResponseFrame
	if err := readFrame(clientConn, &frame); err != nil {
		t.Fatal(err)
	}
	if frame.OK || frame.Code != CodeAdmitTooLarge {
		t.Fatalf("frame=%+v, want %s", frame, CodeAdmitTooLarge)
	}
}
