package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/runner"
	"aira/internal/testdeadline"
)

func socketSessions(t *testing.T, paths Paths, args map[string]any) (core.Response, runner.ConfineSessionsResult) {
	t.Helper()
	args["owner"] = "operator"
	response, err := Exchange(context.Background(), paths.SocketPath, RequestFrame{Proto: ProtocolVersion, Request: core.Request{Verb: "confine-sessions", Args: args}})
	if err != nil {
		t.Fatal(err)
	}
	reply := response.CoreResponse()
	var result runner.ConfineSessionsResult
	if reply.OK {
		if err := json.Unmarshal(reply.RawData, &result); err != nil {
			t.Fatalf("data %s: %v", reply.RawData, err)
		}
	}
	return reply, result
}

// verifies: AIRA-434 — over the real socket of a private daemon: a run report
// with names, a later one without, a restart; the session keeps its names. A
// marked session whose only run is older than the window is there with its
// repository, an unmarked one is not. A bad window is refused. Mutations: the
// two report fields missing from the allow-list; the marks not passed.
func TestConfineSessionsSurviveARestart(t *testing.T) {
	paths := testPaths(t)
	server := NewServer(paths)
	stop := serveTiers(t, server, t.TempDir())
	now := time.Now().UnixMilli()
	report := func(id, owner string, ended int64, names map[string]any) {
		t.Helper()
		args := map[string]any{"scope_id": id, "owner": owner, "repo": "aaaaaaaaaaaaaaaa", "enqueued_at_ms": ended - 5, "ended_at_ms": ended,
			"admit_outcome": "immediate", "containment": "enforced", "exit_code": 0, "started_at_ms": ended - 4, "wait_ms": 1, "wall_ms": 4}
		for name, value := range names {
			args[name] = value
		}
		if response := server.confineRun(args); !response.OK {
			t.Fatalf("report %s: %+v", id, response)
		}
	}
	report("r1", "cc-idle", now-3_600_000, map[string]any{"repo_name": "aira", "session_name": "deploy"})
	report("r2", "cc-idle", now-60_000, nil)
	const week = 7 * 24 * 3_600_000
	report("r3", "field", now-week, nil)
	report("r4", "forgotten", now-week, nil)
	if response := socketSet(t, paths, "field", "low"); !response.OK {
		t.Fatalf("set: %+v", response)
	}
	stop()
	serveTiers(t, NewServer(paths), t.TempDir())
	reply, got := socketSessions(t, paths, map[string]any{})
	if !reply.OK || got.Verdict != "pass" || len(got.Sessions) != 2 {
		t.Fatalf("reply %+v: %+v", reply, got)
	}
	idle, field := got.Sessions[0], got.Sessions[1]
	if idle.Owner != "cc-idle" || idle.SessionName != "deploy" || idle.LastEndedMS != now-60_000 || len(idle.Repos) != 1 || idle.Repos[0].RepoName != "aira" {
		t.Fatalf("idle session %+v", idle)
	}
	if field.Owner != "field" || field.LastEndedMS != now-week || field.Repos[0].Repo != "aaaaaaaaaaaaaaaa" {
		t.Fatalf("marked session %+v", field)
	}
	if reply, got := socketSessions(t, paths, map[string]any{"since": "8d"}); !reply.OK || len(got.Sessions) != 3 {
		t.Fatalf("since 8d: %+v %+v", reply, got)
	}
	if reply, _ := socketSessions(t, paths, map[string]any{"since": "soon"}); reply.OK || reply.Code != "E_CONFINE_ARGUMENT_INVALID" {
		t.Fatalf("bad since: %+v", reply)
	}
}

// verifies: AIRA-434 — a history that cannot be read is unevaluated, never an
// empty list that reads as "no session ran anything".
func TestConfineSessionsUnreadHistoryIsUnevaluated(t *testing.T) {
	response := NewServer(testPaths(t)).confineSessions(map[string]any{"owner": "operator"})
	result, ok := response.Data.(runner.ConfineSessionsResult)
	if !ok || response.Code != "UNEVALUATED" || response.Exit != 3 || result.Verdict != "unevaluated" || result.Reason == "" {
		t.Fatalf("%+v", response)
	}
}

// verifies: AIRA-434 — the queue is counted whole: 200 jobs of 5 sessions, one
// of them in two repositories, while 64 are listed. Mutations: counted inside
// the row limit; a suite's workers counted.
func TestQueuedByOwnerCountsTheWholeQueue(t *testing.T) {
	var waiters []*admitWaiter
	want := map[runner.ConfineOwnerQueue]int{}
	for i := range 200 {
		owner := fmt.Sprintf("session-%d", i*(i+1)/2%5)
		scopeID := strings.TrimSuffix(queuedTestID(fmt.Sprintf("job-%d", i), 8000+i), "@session-a") + "@" + owner
		waiter := queuedRowWaiter(int64(i+1), admitQueued, scopeID, gib, 0)
		waiter.repo = "aaaaaaaaaaaaaaaa"
		if i%7 == 0 {
			waiter.repo = "bbbbbbbbbbbbbbbb"
		}
		want[runner.ConfineOwnerQueue{Owner: owner, Repo: waiter.repo}]++
		waiters = append(waiters, waiter)
	}
	// A suite's waiting worker is not a job.
	worker := queuedRowWaiter(201, admitQueued, strings.TrimSuffix(queuedTestID("worker", 9000), "@session-a")+"@session-0", gib, 0)
	worker.repo, worker.parentScopeID = "aaaaaaaaaaaaaaaa", queuedTestID("suite", 9001)
	waiters = append(waiters, worker)
	server, _ := queuedTestServer(t, waiters)
	result := reserveListing(t, server)
	if len(result.Queued) != runner.ConfineQueuedRowLimit {
		t.Fatalf("%d rows listed", len(result.Queued))
	}
	if len(result.QueuedByOwner) != len(want) {
		t.Fatalf("%d counts, want %d", len(result.QueuedByOwner), len(want))
	}
	for _, row := range result.QueuedByOwner {
		count := row.Queued
		row.Queued = 0
		if want[row] != count {
			t.Fatalf("%+v counted %d, want %d", row, count, want[row])
		}
	}
}

// verifies: AIRA-434 — the listing never waits for git: while the first answer
// is held back, the row is null and named unevaluated; once it is in, the next
// listing has the hash and the name, and the directory was asked once for two
// jobs. An established "no repository" is a fact; a git that failed is not.
// Mutations: resolve in the listing; a failure stored as an answer.
func TestListingRepositoryComesFromTheBackgroundWorker(t *testing.T) {
	release, calls := make(chan struct{}), make(chan string, 10)
	cache := &repoNameCache{resolve: func(cwd string) (string, string, bool) {
		calls <- cwd
		<-release
		switch cwd {
		case "/w/aira":
			return "aaaaaaaaaaaaaaaa", "aira", true
		case "/w/plain":
			return runner.RepoIdentityNone, "", true
		}
		return "", "", false
	}}
	rows := func() []runner.ConfineRecord {
		var records []runner.ConfineRecord
		for _, cwd := range []string{"/w/aira", "/w/aira", "/w/plain", "/w/broken"} {
			records = append(records, runner.ConfineRecord{Cwd: &cwd})
		}
		return append(records, runner.ConfineRecord{})
	}
	first := rows()
	listed := make(chan struct{})
	go func() { cache.apply(first); close(listed) }()
	select {
	case <-listed:
	case <-testdeadline.After(5 * time.Second):
		t.Fatal("the listing waited for git")
	}
	for i, record := range first {
		if record.Repo != nil || record.RepoName != nil || strings.Join(record.UnevaluatedFields, ",") != "repo" {
			t.Fatalf("row %d before any answer: %+v", i, record)
		}
	}
	close(release)
	for deadline := testdeadline.After(5 * time.Second); ; time.Sleep(time.Millisecond) {
		cache.mu.Lock()
		working := cache.working
		cache.mu.Unlock()
		if !working {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the worker did not finish")
		default:
		}
	}
	second := rows()
	cache.apply(second)
	for i, want := range []string{"aaaaaaaaaaaaaaaa aira", "aaaaaaaaaaaaaaaa aira", "none ", "", ""} {
		got := ""
		if second[i].Repo != nil {
			got = *second[i].Repo + " " + *second[i].RepoName
		}
		if got != want || (want == "") != (len(second[i].UnevaluatedFields) == 1) {
			t.Fatalf("row %d: %q (%v), want %q", i, got, second[i].UnevaluatedFields, want)
		}
	}
	if len(calls) != 3 {
		t.Fatalf("%d git calls, want 3", len(calls))
	}
}

// verifies: AIRA-434 — the listing fills the fields for a real process's
// directory, for a queued job too: this test process, whose directory is the
// aira checkout. Mutation: only running rows resolved.
func TestListingNamesTheRepositoryOfAQueuedJob(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	wantID, wantName, ok := runner.RepoIdentityAndName(cwd)
	if !ok || wantID == runner.RepoIdentityNone {
		t.Skipf("the test does not run inside a git checkout (%s)", filepath.Base(cwd))
	}
	server, _ := queuedTestServer(t, []*admitWaiter{queuedRowWaiter(1, admitQueued, queuedTestID("waiting", os.Getpid()), gib, 0)})
	for deadline := testdeadline.After(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		row := reserveListing(t, server).Queued[0]
		if row.Repo != nil {
			if *row.Repo != wantID || row.RepoName == nil || *row.RepoName != wantName {
				t.Fatalf("repo %q name %v, want %q %q", *row.Repo, row.RepoName, wantID, wantName)
			}
			return
		}
		select {
		case <-deadline:
			t.Fatal("the repository was never resolved")
		default:
		}
	}
}
