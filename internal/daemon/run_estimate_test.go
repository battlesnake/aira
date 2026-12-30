package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"aira/internal/runner"
	"aira/internal/store"
)

// estimateServer is a daemon over a real history database and a slice directory.
func estimateServer(t *testing.T, now *time.Time) (*Server, string) {
	t.Helper()
	server, path := queuedTestServer(t, nil)
	db, err := store.OpenDB(filepath.Join(t.TempDir(), "state.db"), filepath.Join(t.TempDir(), "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	server.db = db
	server.admitNow = func() time.Time { return *now }
	return server, path
}

func seedRuns(t *testing.T, server *Server, signature, commandKey string, walls ...int64) {
	t.Helper()
	for i, wall := range walls {
		peak := int64(100 << 20)
		if err := server.db.RecordConfinePeak(context.Background(), store.ResourcePeakObservation{
			Kind: store.ResourcePeakKindConfine, Signature: signature, CommandKey: commandKey, Peak: &peak, WallMS: &wall,
			Repo: "aaaaaaaaaaaaaaaa", At: time.Unix(int64(1000+i), 0),
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func estimateRequest(name string, pid int, signature, commandKey string) admitRequest {
	return admitRequest{
		slice: runner.DefaultConfineSlice, reserve: gib, cpu: 1, hasCPU: true, signature: signature, commandKey: commandKey,
		repo: "aaaaaaaaaaaaaaaa", scopeID: queuedTestID(name, pid), name: name, owner: "session-a",
	}
}

// verifies: AIRA-434 — the estimate a job is listed with, from a real history:
// the exact figures however wide, never the family in their place; three exact
// runs give none although the family has twenty; no key and an unread history
// say so. Then the listing serves it with a history that fails every read, a
// queued row has no start time and a running one has its grant time. Mutations:
// a history read added for the family; the read moved to the list reply.
func TestListingCarriesTheAdmissionTimeEstimate(t *testing.T) {
	now := time.Unix(434500, 0)
	server, path := estimateServer(t, &now)
	seedRuns(t, server, "wide", "fam-a", 1000, 5000, 9000, 40000, 90000)
	twenty := make([]int64, 20)
	for i := range twenty {
		twenty[i] = 60000
	}
	seedRuns(t, server, "other", "fam-a", twenty...)
	seedRuns(t, server, "three", "fam-b", 1000, 1000, 1000)
	seedRuns(t, server, "other-b", "fam-b", twenty...)
	seedRuns(t, server, "other-c", "fam-c", twenty...)

	want := map[string]struct {
		request admitRequest
		basis   string
		unknown string
		p50     int64
	}{
		"wide":   {estimateRequest("wide", 9101, "wide", "fam-a"), runner.RunEstimateExact, "", 9000},
		"three":  {estimateRequest("three", 9102, "three", "fam-b"), "", runner.RunEstimateTooFewRuns, 0},
		"family": {estimateRequest("family", 9103, "never-ran", "fam-c"), runner.RunEstimateFamily, "", 60000},
		"nokey":  {estimateRequest("nokey", 9104, "", ""), "", runner.RunEstimateNoKey, 0},
	}
	pinned := estimateRequest("pinned", 9105, "wide", "fam-a")
	pinned.pinned, pinned.cpuPinned, pinned.timeoutMS = true, true, 1
	want["pinned"] = struct {
		request admitRequest
		basis   string
		unknown string
		p50     int64
	}{pinned, "", runner.RunEstimateNotRead, 0}

	for name, test := range want {
		request := test.request
		server.populateAdmitPeakStats(&request)
		if _, _, _, err := server.enqueueResolvedConfineAdmit(path, gib, "test", 64*gib, request); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// Admission is over: from here on any history read fails.
	reads := 0
	server.admitPeakHistory = func(context.Context, string) (runner.PeakRSSStats, error) {
		reads++
		return runner.PeakRSSStats{}, errors.New("no reads")
	}
	server.db = nil

	queue := admitQueueAtLocked(server, path)
	queue.mu.Lock()
	for _, waiter := range queue.waiters {
		if waiter.name == "wide" {
			waiter.state, waiter.accounted, waiter.grantedAt = admitGranted, true, now.Add(30*time.Second)
			reserveScopeDir(t, path, waiter.scopeID, gib, gib)
		} else if waiter.state != admitQueued {
			waiter.state, waiter.accounted, waiter.grantedAt = admitQueued, false, time.Time{}
		}
	}
	queue.mu.Unlock()

	result := reserveListing(t, server)
	rows := map[string]runner.ConfineRecord{}
	for _, row := range append(result.Scopes, result.Queued...) {
		rows[row.Name] = row
	}
	for name, test := range want {
		row, ok := rows[name]
		if !ok {
			t.Fatalf("%s is not listed: %+v", name, rows)
		}
		if row.RunEstimateUnknown != test.unknown || (row.RunEstimate == nil) != (test.basis == "") {
			t.Fatalf("%s: estimate %+v unknown %q, want basis %q unknown %q", name, row.RunEstimate, row.RunEstimateUnknown, test.basis, test.unknown)
		}
		if row.RunEstimate != nil && (row.RunEstimate.Basis != test.basis || row.RunEstimate.P50MS != test.p50) {
			t.Fatalf("%s: %+v, want %s p50 %d", name, *row.RunEstimate, test.basis, test.p50)
		}
		if name == "wide" {
			if row.RunStartedMS == nil || *row.RunStartedMS != now.Add(30*time.Second).UnixMilli() {
				t.Fatalf("running row started %v, want its grant time", row.RunStartedMS)
			}
		} else if row.RunStartedMS != nil {
			t.Fatalf("queued row %s has a start time %d", name, *row.RunStartedMS)
		}
	}
	if reads != 0 {
		t.Fatalf("the listing read history %d times", reads)
	}
}

// verifies: AIRA-434 I-A1 — a job with no known repository has no estimate and
// says so: every directory outside a repository, and every one git did not answer
// for, shares one history key, so six runs of this command line there may be runs
// of unrelated projects. The same runs in a real repository do give one.
// Mutations: the check dropped; only "none", or only "", refused.
func TestNoEstimateWithoutAKnownRepository(t *testing.T) {
	now := time.Unix(434700, 0)
	server, _ := estimateServer(t, &now)
	for _, tc := range []struct{ repo, unknown string }{
		{runner.RepoIdentityNone, runner.RunEstimateNoRepo}, {"", runner.RunEstimateNoRepo}, {"aaaaaaaaaaaaaaaa", ""},
	} {
		for i := range 6 {
			peak, wall := int64(100<<20), int64(60000)
			if err := server.db.RecordConfinePeak(context.Background(), store.ResourcePeakObservation{
				Kind: store.ResourcePeakKindConfine, Signature: "elsewhere", CommandKey: "fam", Peak: &peak, WallMS: &wall,
				Repo: tc.repo, At: time.Unix(int64(2000+i), 0),
			}); err != nil {
				t.Fatal(err)
			}
		}
		request := estimateRequest("elsewhere", 9301, "elsewhere", "fam")
		request.repo = tc.repo
		server.populateAdmitPeakStats(&request)
		if request.stats.WallSampleCount != 6 {
			t.Fatalf("repo %q: admission read %d runs, want its own history unchanged", tc.repo, request.stats.WallSampleCount)
		}
		estimate, unknown := estimateRunFor(request)
		if unknown != tc.unknown || (estimate == nil) != (tc.unknown != "") {
			t.Errorf("repo %q: estimate %+v unknown %q, want unknown %q", tc.repo, estimate, unknown, tc.unknown)
		}
	}
}

// verifies: AIRA-434 — a lease re-declared after a daemon restart has neither an
// estimate nor a start time, and says why. Mutation: grantedAt, which is the
// re-declare time, published as the start.
func TestRedeclaredLeaseHasNoEstimateAndNoStart(t *testing.T) {
	now := time.Unix(434600, 0)
	server, path := queuedTestServer(t, nil)
	request := estimateRequest("job", 9201, "wide", "")
	waiter := newEstablishedWaiter(1, gib, 1, "test", request, now)
	queue := admitQueueAtLocked(server, path)
	queue.mu.Lock()
	queue.waiters = append(queue.waiters, waiter)
	queue.mu.Unlock()
	reserveScopeDir(t, path, waiter.scopeID, gib, gib)
	row := reserveScopeByID(t, reserveListing(t, server), waiter.scopeID)
	if row.RunEstimate != nil || row.RunEstimateUnknown != runner.RunEstimateRedeclared || row.RunStartedMS != nil {
		t.Fatalf("estimate %+v unknown %q started %v", row.RunEstimate, row.RunEstimateUnknown, row.RunStartedMS)
	}
}
