//go:build linux

package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aira/internal/testdeadline"
)

func TestClassifyLaunchScopeIntegrityDistinguishesSubtreeFromSiblingEscape(t *testing.T) {
	identity := PIDIdentity{PID: 42, StartTick: 100, BootID: "boot"}
	base := launchScopeFacts{
		ScopeVerified:       true,
		PlacementGuaranteed: true,
		IdentityValid:       true,
		WaitObserved:        true,
		ScopePath:           "/sys/fs/cgroup/work/.aira-RUN-1",
		Monitor: scopeMonitorResult{
			HadDescendants: true,
		},
		Teardown: scopeTeardownResult{Observed: true, Empty: true},
	}

	nested := base
	nested.Monitor.Escape = &processCgroupObservation{
		Identity: identity, Live: processAlive, Readable: true,
		StartTickBefore: 100, StartTickAfter: 100,
		Cgroup: "/sys/fs/cgroup/work/.aira-RUN-1/nested",
	}
	if got, _ := classifyLaunchScopeIntegrity(nested); got == ScopeDescendantEscaped || got != ScopeUnverified {
		t.Fatalf("nested member classified as %q, want unverified and never escaped", got)
	}

	sibling := base
	sibling.Monitor.Escape = &processCgroupObservation{
		Identity: identity, Live: processAlive, Readable: true,
		StartTickBefore: 100, StartTickAfter: 100,
		Cgroup: "/sys/fs/cgroup/work/sibling",
	}
	if got, _ := classifyLaunchScopeIntegrity(sibling); got != ScopeDescendantEscaped {
		t.Fatalf("sibling member classified as %q, want escaped migration evidence", got)
	}
}

func TestClassifyLaunchScopeIntegrityTeardownHonesty(t *testing.T) {
	base := launchScopeFacts{
		ScopeVerified: true, PlacementGuaranteed: true, IdentityValid: true, WaitObserved: true,
		ScopePath: "/sys/fs/cgroup/work/.aira-RUN-1",
		Teardown:  scopeTeardownResult{Observed: true, Empty: true},
	}
	if got, _ := classifyLaunchScopeIntegrity(base); got != ScopeContained {
		t.Fatalf("leader-only clean teardown=%q, want contained", got)
	}

	multi := base
	multi.Monitor.HadDescendants = true
	if got, _ := classifyLaunchScopeIntegrity(multi); got != ScopeUnverified {
		t.Fatalf("multi-process clean teardown=%q, want unverified", got)
	}

	killed := multi
	killed.Teardown = scopeTeardownResult{Observed: true, DescendantKilled: true}
	if got, _ := classifyLaunchScopeIntegrity(killed); got != ScopeDescendantKilled {
		t.Fatalf("reclaimed descendant=%q, want descendant-killed", got)
	}

	unreadable := base
	unreadable.Teardown = scopeTeardownResult{Gap: true}
	if got, _ := classifyLaunchScopeIntegrity(unreadable); got != ScopeUnverified {
		t.Fatalf("unreadable teardown=%q, want residual unverified", got)
	}
}

func TestClassifyLaunchScopeIntegrityRequiresRaceSafeEscapeProof(t *testing.T) {
	identity := PIDIdentity{PID: 42, StartTick: 100, BootID: "boot"}
	base := launchScopeFacts{
		ScopeVerified: true, PlacementGuaranteed: true, IdentityValid: true, WaitObserved: true,
		ScopePath: "/sys/fs/cgroup/work/.aira-RUN-1",
		Monitor:   scopeMonitorResult{HadDescendants: true},
		Teardown:  scopeTeardownResult{Observed: true, Empty: true},
	}
	base.Monitor.Escape = &processCgroupObservation{
		Identity: identity, Live: processAlive, Readable: true,
		StartTickBefore: 101, StartTickAfter: 101,
		Cgroup: "/sys/fs/cgroup/work/sibling",
	}
	if got, _ := classifyLaunchScopeIntegrity(base); got == ScopeDescendantEscaped || got != ScopeUnverified {
		t.Fatalf("PID-reuse observation classified as %q, want unverified and never escaped", got)
	}

	base.Monitor.Escape = &processCgroupObservation{
		Identity: identity, Live: processAlive, Readable: false,
		StartTickBefore: 100, StartTickAfter: 100,
	}
	if got, _ := classifyLaunchScopeIntegrity(base); got == ScopeDescendantEscaped || got != ScopeUnverified {
		t.Fatalf("unreadable cgroup observation classified as %q, want unverified and never escaped", got)
	}
}

func TestObserveProcessCgroupUnreadableAndPIDReuseNeverProveEscape(t *testing.T) {
	oldBoot, oldStat, oldCgroup := readBootIDFn, readProcStatFn, readProcCgroupFn
	t.Cleanup(func() { readBootIDFn, readProcStatFn, readProcCgroupFn = oldBoot, oldStat, oldCgroup })
	readBootIDFn = func() (string, error) { return "boot", nil }
	identity := PIDIdentity{PID: 42, StartTick: 77, BootID: "boot"}
	scopePath := "/sys/fs/cgroup/work/.aira-RUN-1"

	readProcStatFn = func(int) ([]byte, error) { return procStatForTest('S', 77), nil }
	readProcCgroupFn = func(int) ([]byte, error) { return nil, errors.New("hidden") }
	unreadable := observeProcessCgroup(identity, scopePath)
	if unreadable.Readable || witnessedEscape(scopePath, &unreadable) {
		t.Fatalf("unreadable proc cgroup proved escape: %+v", unreadable)
	}

	reads := 0
	readProcStatFn = func(int) ([]byte, error) {
		reads++
		if reads >= 3 {
			return procStatForTest('S', 78), nil
		}
		return procStatForTest('S', 77), nil
	}
	readProcCgroupFn = func(int) ([]byte, error) { return []byte("0::/work/sibling\n"), nil }
	reused := observeProcessCgroup(identity, scopePath)
	if reused.StartTickAfter == identity.StartTick || witnessedEscape(scopePath, &reused) {
		t.Fatalf("reused PID proved escape: %+v", reused)
	}
}

func TestClassifyLaunchScopeIntegrityKeepsLeaderMigrationPrecedence(t *testing.T) {
	facts := launchScopeFacts{
		ScopeVerified: true, PlacementGuaranteed: true, IdentityValid: true, WaitObserved: true,
		ScopePath: "/sys/fs/cgroup/work/.aira-RUN-1",
		Monitor:   scopeMonitorResult{LeaderMigrated: true, Gap: true, HadDescendants: true},
		Teardown:  scopeTeardownResult{Observed: true, Empty: true},
	}
	if got, _ := classifyLaunchScopeIntegrity(facts); got != ScopeMigrated {
		t.Fatalf("leader migration classified as %q", got)
	}
}

func TestClassifyLaunchScopeIntegrityWithoutTeardownPreservesPTYLeaderVerdict(t *testing.T) {
	facts := launchScopeFacts{
		ScopeVerified: true, PlacementGuaranteed: true, IdentityValid: true, WaitObserved: true,
		ScopePath: "/sys/fs/cgroup/work/.aira-RUN-1",
		Monitor:   scopeMonitorResult{HadDescendants: true},
	}
	if got, _ := classifyLaunchScopeIntegrity(facts); got != ScopeContained {
		t.Fatalf("already-quiesced PTY leader verdict=%q, want unchanged contained", got)
	}
}

func TestClassifyLaunchScopeIntegrityMembershipReadFailureStillCannotClaimContained(t *testing.T) {
	facts := launchScopeFacts{
		PlacementGuaranteed: true, IdentityValid: true, WaitObserved: true,
		MemberErr: errors.New("cgroup.procs read failed"),
	}
	if got, unobserved := classifyLaunchScopeIntegrity(facts); got != ScopeHandoffUnverified || unobserved {
		t.Fatalf("membership failure=%q unobserved=%v", got, unobserved)
	}
}

type migratingTeardownScope struct {
	path   string
	pid    int
	killed bool
}

func (s *migratingTeardownScope) Reference() string { return s.path }
func (*migratingTeardownScope) FD() int             { return -1 }
func (s *migratingTeardownScope) Members() ([]int, error) {
	if s.killed {
		return nil, nil
	}
	return []int{s.pid}, nil
}
func (s *migratingTeardownScope) Empty() (bool, error) { return s.killed, nil }
func (*migratingTeardownScope) Terminate([]int) error  { return nil }
func (s *migratingTeardownScope) Kill() error          { s.killed = true; return nil }
func (*migratingTeardownScope) Remove() error          { return nil }

func TestTeardownMemberAliveOutsideAfterKillIsEscapeNotKilled(t *testing.T) {
	mount, err := UnifiedCgroupMount()
	if err != nil {
		t.Skip(err)
	}
	current, err := CurrentCgroupPath(mount)
	if err != nil {
		t.Skip(err)
	}
	scope := &migratingTeardownScope{path: filepath.Join(current, "not-the-current-scope"), pid: os.Getpid()}
	result := attestScopeTeardown(context.Background(), scope, 0, 100*time.Millisecond)
	if result.DescendantKilled || !witnessedEscape(scope.Reference(), result.Escape) {
		t.Fatalf("alive-outside teardown=%+v, want escape and never descendant-killed", result)
	}
}

func TestTeardownAliveMemberUnreadableCgroupIsGapNotContained(t *testing.T) {
	oldBoot, oldStat, oldCgroup := readBootIDFn, readProcStatFn, readProcCgroupFn
	t.Cleanup(func() { readBootIDFn, readProcStatFn, readProcCgroupFn = oldBoot, oldStat, oldCgroup })
	readBootIDFn = func() (string, error) { return "boot", nil }
	readProcStatFn = func(int) ([]byte, error) { return procStatForTest('S', 55), nil }
	readProcCgroupFn = func(int) ([]byte, error) { return nil, errors.New("hidepid") }

	scope := &migratingTeardownScope{path: "/sys/fs/cgroup/work/.aira-RUN-1", pid: 4242}
	result := attestScopeTeardown(context.Background(), scope, 0, 50*time.Millisecond)
	if !result.Gap {
		t.Fatalf("alive member with an unreadable cgroup must be a residual gap: %+v", result)
	}
	if result.Escape != nil {
		t.Fatalf("an unreadable cgroup must not be treated as a witnessed escape: %+v", result)
	}
	got, _ := classifyLaunchScopeIntegrity(launchScopeFacts{
		ScopeVerified: true, PlacementGuaranteed: true, IdentityValid: true, WaitObserved: true,
		ScopePath: scope.Reference(),
		Monitor:   scopeMonitorResult{HadDescendants: false},
		Teardown:  result,
	})
	if got == ScopeContained {
		t.Fatalf("an unattested live former member must not be classified contained (got %q)", got)
	}
}

func TestConfineStatusReportsTeardownIntegrityFacet(t *testing.T) {
	line := FormatConfineStatus(ConfineStatus{
		Slice: "finite.slice", Scope: ConfineScopePlaced, ScopeIntegrity: ScopeDescendantEscaped,
		DescendantEscape: &DescendantEscapeEvidence{PIDIdentity: PIDIdentity{PID: 42, StartTick: 100}, Cgroup: "/sys/fs/cgroup/sibling"},
	})
	for _, want := range []string{"scope-integrity=descendant-escaped", "escaped-pid=42", "escaped-cgroup=/sys/fs/cgroup/sibling"} {
		if !strings.Contains(line, want) {
			t.Fatalf("confine status %q lacks %q", line, want)
		}
	}
}

func TestConfineSingleProcessTeardownRemainsContained(t *testing.T) {
	scope := &confineFakeScope{}
	result, err := confineWithDeps(context.Background(), ConfineRequest{
		Slice: "finite.slice", Argv: []string{"/bin/true"}, SelfPath: os.Args[0], Stderr: io.Discard,
	}, confineUnitDeps(scope))
	if err != nil {
		t.Fatal(err)
	}
	if result.Status.ScopeIntegrity != ScopeContained {
		t.Fatalf("single-process confine integrity=%q result=%+v", result.Status.ScopeIntegrity, result)
	}
}

func TestRealCgroupConfineOutlivingDescendantIsKilled(t *testing.T) {
	parent := confineMemoryParent(t, "67108864")
	proof := t.TempDir()
	script := `set -eu
sh -c 'echo $$ > "$1/pid"; exec 1>&- 2>&-; exec sleep 30' sh "$1" &
while [ ! -s "$1/pid" ]; do sleep 0.001; done
sleep 0.05
exit 0`
	result, err := Confine(context.Background(), ConfineRequest{
		Slice: parent, MemoryReserve: 1, Argv: []string{"/bin/sh", "-c", script, "sh", proof},
		SelfPath: os.Args[0], Stderr: io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Exit != 0 || result.Status.ScopeIntegrity != ScopeDescendantKilled {
		t.Fatalf("confine lingering descendant result=%+v, want descendant-killed", result)
	}
}

func TestRealCgroupConfineWitnessesSiblingEscape(t *testing.T) {
	parent := confineMemoryParent(t, "67108864")
	target, err := os.MkdirTemp(parent, ".aira-confine-escape-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(target, "cgroup.kill"), []byte("1"), 0o644)
		deadline := time.Now().Add(testdeadline.Wait(time.Second))
		for time.Now().Before(deadline) {
			if os.Remove(target) == nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	proof := t.TempDir()
	script := `set -eu
sh -c 'sleep 0.25; echo $$ > "$1/cgroup.procs"; printf moved > "$2/moved"; exec 1>&- 2>&-; exec sleep 30' sh "$1" "$2" &
while [ ! -s "$2/moved" ]; do sleep 0.001; done
sleep 0.25
exit 0`
	result, err := Confine(context.Background(), ConfineRequest{
		Slice: parent, MemoryReserve: 1, Argv: []string{"/bin/sh", "-c", script, "sh", target, proof},
		SelfPath: os.Args[0], Stderr: io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Exit != 0 || result.Status.ScopeIntegrity != ScopeDescendantEscaped || result.Status.DescendantEscape == nil {
		t.Fatalf("confine sibling escape result=%+v", result)
	}
	if result.Status.DescendantEscape.Cgroup != target {
		t.Fatalf("confine escape evidence=%+v want cgroup=%q", result.Status.DescendantEscape, target)
	}
}
