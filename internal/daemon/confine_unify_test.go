package daemon

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aira/internal/domain"
	"aira/internal/runner"
	"aira/internal/store"
)

func TestConfineRunRPCWorktreeTicketResolutionAndStats(t *testing.T) {
	dir := t.TempDir()
	db, err := store.OpenDB(filepath.Join(dir, "state.db"), filepath.Join(dir, "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonicalGit, err := store.CanonicalPath(gitDir)
	if err != nil {
		t.Fatal(err)
	}
	projectID, worktreeID, err := store.CanonicalScopeIdentity(canonicalGit, canonicalGit)
	if err != nil {
		t.Fatal(err)
	}
	repoID := projectID[:16]
	scopeOpts := store.ScopeOptions{
		Root:        dir,
		CommonDir:   canonicalGit,
		GitDir:      canonicalGit,
		ProjectID:   projectID,
		WorktreeID:  worktreeID,
		ProjectSlug: "demo",
		Prefixes:    []string{"AIRA"},
		Bootstrap:   true,
	}
	scope, err := store.NewScope(db, scopeOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scope.RegisterWorktreeBinding(context.Background(), domain.WorktreeBindingInput{
		TicketID: "AIRA-383",
		Owner:    "sess-1",
	}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(Paths{})
	server.stopping = make(chan struct{})
	server.db = db

	nowMS := time.Now().UTC().UnixMilli()
	resp := server.confineRun(map[string]any{
		"scope_id":        "aira-job-123-abc.scope",
		"owner":           "sess-1",
		"repo":            repoID,
		"worktree_id":     worktreeID,
		"command_key":     "label:test",
		"argv_preview":    "go test ./...",
		"enqueued_at_ms":  nowMS - 1000,
		"started_at_ms":   nowMS - 900,
		"ended_at_ms":     nowMS,
		"wait_ms":         100,
		"wall_ms":         900,
		"admit_outcome":   "admitted",
		"containment":     "enforced",
		"scope_integrity": "contained",
		"exit_code":       0,
		"terminated_by":   "normal",
		"booked_bytes":    int64(1 << 30),
		"cap_bytes":       int64(1 << 30),
		"anon_peak_bytes": int64(256 << 20),
	})
	if !resp.OK {
		t.Fatalf("confineRun failed: %+v", resp)
	}

	statsResp := server.confineStats(map[string]any{
		"owner":  "sess-1",
		"repo":   repoID,
		"ticket": "AIRA-383",
		"by":     "command",
	})
	if !statsResp.OK {
		t.Fatalf("confineStats failed: %+v", statsResp)
	}
	encoded, _ := json.Marshal(statsResp.Data)
	var stats runner.ConfineStatsResult
	if err := json.Unmarshal(encoded, &stats); err != nil {
		t.Fatal(err)
	}
	if stats.Totals.TotalRuns != 1 || len(stats.Groups) != 1 || stats.Groups[0].Key != "label:test" {
		t.Fatalf("expected post-run ticket resolution to attribute AIRA-383: %+v", stats)
	}
}

func TestAdmitRepoIsolationNoCleanCapRatchetAndLearnedWorkerOverhead(t *testing.T) {
	dir := t.TempDir()
	db, err := store.OpenDB(filepath.Join(dir, "state.db"), filepath.Join(dir, "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	now := time.Now().UTC()

	repoA := "0123456789abcdef"
	repoB := "fedcba9876543210"

	// Seed repoA with 3 clean cap-filled runs (1 GiB peak_rss at 1 GiB cap, 300 MiB anon).
	// Seed repoB with 3 clean 4 GiB anon runs.
	for i := 0; i < 3; i++ {
		peakA, anonA, capA := int64(1<<30), int64(300<<20), int64(1<<30)
		if err := db.RecordConfinePeak(ctx, store.ResourcePeakObservation{
			Kind: store.ResourcePeakKindConfine, Repo: repoA, Signature: "pytest",
			Peak: &peakA, AnonPeak: &anonA, Budget: &capA, BudgetBasis: "cap:daemon:reserve",
			At: now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
		peakB, anonB, capB := int64(5<<30), int64(4<<30), int64(6<<30)
		if err := db.RecordConfinePeak(ctx, store.ResourcePeakObservation{
			Kind: store.ResourcePeakKindConfine, Repo: repoB, Signature: "pytest",
			Peak: &peakB, AnonPeak: &anonB, Budget: &capB, BudgetBasis: "cap:daemon:reserve",
			At: now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}

	server := NewServer(Paths{})
	server.stopping = make(chan struct{})
	server.db = db

	reqA := admitRequest{reserve: 1 << 30, signature: "pytest", repo: repoA}
	server.populateAdmitPeakStats(&reqA)
	resA, basisA := server.resolveAdmitReserve(reqA, 16<<30)
	wantCapA := runner.AutoMemoryCap(300<<20, 1<<30)
	if resA != wantCapA {
		t.Fatalf("repoA reserve=%d (%s), want %d (AutoMemoryCap, unaffected by repoB)", resA, basisA, wantCapA)
	}
	if bookedA := server.admitBookingFor(reqA, resA); bookedA != 300<<20 {
		t.Fatalf("repoA booking=%d, want %d (anon-sized, unaffected by page cache)", bookedA, int64(300<<20))
	}
	reqB := admitRequest{reserve: 1 << 30, signature: "pytest", repo: repoB}
	server.populateAdmitPeakStats(&reqB)
	resB, basisB := server.resolveAdmitReserve(reqB, 16<<30)
	wantCapB := runner.AutoMemoryCap(4<<30, 5<<30)
	if resB != wantCapB {
		t.Fatalf("repoB reserve=%d (%s), want %d", resB, basisB, wantCapB)
	}
	if bookedB := server.admitBookingFor(reqB, resB); bookedB != 4<<30 {
		t.Fatalf("repoB booking=%d, want %d", bookedB, int64(4<<30))
	}

	// AIRA-318: even with n=1 clean legacy row (anon_peak=nil) at cap=2 GiB, own floor clamps at 2 GiB (never 2.3 GiB).
	peak2G, cap2G := int64(2<<30), int64(2<<30)
	if err := db.RecordConfinePeak(ctx, store.ResourcePeakObservation{
		Kind: store.ResourcePeakKindConfine, Repo: repoA, Signature: "io-build",
		Peak: &peak2G, Budget: &cap2G, BudgetBasis: "cap:daemon:reserve", At: now,
	}); err != nil {
		t.Fatal(err)
	}
	resCap, basisCap := server.resolveAdmitReserve(admitRequest{reserve: 1 << 30, signature: "io-build", repo: repoA}, 16<<30)
	if resCap != 2<<30 {
		t.Fatalf("clean at-cap n=1 run ratcheted to %d (%s), want clamped 2 GiB (%d)", resCap, basisCap, int64(2<<30))
	}

	// AIRA-384 §3.3: learned worker overhead from pytest-worker anon_peak.
	workerAnon := int64(600 << 20)
	if err := db.RecordConfinePeak(ctx, store.ResourcePeakObservation{
		Kind: store.ResourcePeakKindPytestWorker, Repo: repoA, Signature: "/repo/a",
		Peak: &peak2G, AnonPeak: &workerAnon, At: now,
	}); err != nil {
		t.Fatal(err)
	}
	learned := server.resolveLearnedWorkerOverhead(repoA, "/repo/a")
	wantLearned := workerAnon + workerAnon/4 // 750 MiB
	if learned != wantLearned {
		t.Fatalf("resolveLearnedWorkerOverhead = %d, want %d", learned, wantLearned)
	}
}

func TestLearnedWorkerOverheadSymlinkParentWalkAndMixedOwnFloor(t *testing.T) {
	dir := t.TempDir()
	db, err := store.OpenDB(filepath.Join(dir, "state.db"), filepath.Join(dir, "registry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	now := time.Now().UTC()

	// Create a real git repository at realRepo, a nested subdir tests/unit, a symlink linkRepo -> realRepo,
	// and a nested independent git repo realRepo/submod to verify RepoIdentity boundary stop!
	realRepo := filepath.Join(dir, "real-repo")
	subDir := filepath.Join(realRepo, "tests", "unit")
	submodDir := filepath.Join(realRepo, "submod")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(submodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", realRepo, "init").CombinedOutput(); err != nil {
		t.Fatalf("git init realRepo: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", submodDir, "init").CombinedOutput(); err != nil {
		t.Fatalf("git init submodDir: %v (%s)", err, out)
	}
	canonRepo, err := filepath.EvalSymlinks(realRepo)
	if err != nil {
		t.Fatal(err)
	}
	repoID, ok := runner.RepoIdentity(canonRepo)
	if !ok || repoID == runner.RepoIdentityNone {
		t.Fatalf("RepoIdentity(%s) = (%q, %v)", canonRepo, repoID, ok)
	}
	submodID, ok := runner.RepoIdentity(submodDir)
	if !ok || submodID == repoID {
		t.Fatalf("submod RepoIdentity = (%q, %v), want distinct from %q", submodID, ok, repoID)
	}

	linkRepo := filepath.Join(dir, "link-repo")
	if err := os.Symlink(realRepo, linkRepo); err != nil {
		t.Fatal(err)
	}

	// Record pytest-worker anon_peak=400 MiB at canonical repo root.
	peak := int64(800 << 20)
	anon := int64(400 << 20)
	if err := db.RecordConfinePeak(ctx, store.ResourcePeakObservation{
		Kind: store.ResourcePeakKindPytestWorker, Repo: repoID, Signature: canonRepo,
		Peak: &peak, AnonPeak: &anon, At: now,
	}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(Paths{})
	server.stopping = make(chan struct{})
	server.db = db

	// Running pytest from symlinked subdirectory link-repo/tests/unit canonicalizes and walks up to canonRepo!
	gotSub := server.resolveLearnedWorkerOverhead(repoID, filepath.Join(linkRepo, "tests", "unit"))
	wantSub := anon + anon/4 // 500 MiB
	if gotSub != wantSub {
		t.Fatalf("resolveLearnedWorkerOverhead(link-repo/tests/unit) = %d, want %d", gotSub, wantSub)
	}

	// Running from submodDir/nested must stop at submodDir's RepoIdentity boundary and NOT inherit realRepo's overhead!
	submodNested := filepath.Join(submodDir, "nested")
	if err := os.MkdirAll(submodNested, 0o755); err != nil {
		t.Fatal(err)
	}
	if gotCross := server.resolveLearnedWorkerOverhead(submodID, submodNested); gotCross != 0 {
		t.Fatalf("resolveLearnedWorkerOverhead crossed RepoIdentity boundary: got %d, want 0", gotCross)
	}

	// Verify resolveAdmitReserve n<3 own-floor provenance in a mixed window where legacy row wins over anon row:
	// - sample 1: anon=200 MiB (cap-clamped tiny row 20 MiB at 50 MiB cap)
	// - sample 2: legacy anon=nil, peak_rss=1000 MiB at 2048 MiB cap -> 1150 MiB wins!
	pClamp, aClamp, cClamp := int64(45<<20), int64(20<<20), int64(50<<20)
	pLeg, cLeg := int64(1000<<20), int64(2048<<20)
	if err := db.RecordConfinePeak(ctx, store.ResourcePeakObservation{
		Kind: store.ResourcePeakKindConfine, Repo: repoID, Signature: "mixed-own-2",
		Peak: &pClamp, AnonPeak: &aClamp, Budget: &cClamp, BudgetBasis: "cap:daemon:reserve", At: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordConfinePeak(ctx, store.ResourcePeakObservation{
		Kind: store.ResourcePeakKindConfine, Repo: repoID, Signature: "mixed-own-2",
		Peak: &pLeg, Budget: &cLeg, BudgetBasis: "cap:daemon:reserve", At: now.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	ownRes, ownBasis := server.resolveAdmitReserve(admitRequest{reserve: 256 << 20, signature: "mixed-own-2", repo: repoID}, 16<<30)
	if ownRes != runner.GrowByEstimatorMargin(1000<<20) || strings.Contains(ownBasis, "anon") || !strings.Contains(ownBasis, "f=115") || strings.Contains(ownBasis, "cap-clamped") {
		t.Fatalf("mixed n=2 own floor = (%d, %q), want legacy 1150 MiB with f=115 and no anon/cap-clamped", ownRes, ownBasis)
	}
}
