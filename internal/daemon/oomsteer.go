package daemon

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"aira/internal/runner"
)

// Dynamic per-scope oom_score_adj steering: biases the kernel OOM killer toward
// scopes whose live anonymous footprint (memory.stat anon + shmem +
// slab_unreclaimable) exceeds their ledger booking by more than overrunFloor
// while the slice is under memory pressure. Never lowers below the class
// baseline and short-circuits before locking admission state when the slice is
// not full and no raises are active. The raises it made are known only in
// memory, so in enforce mode the first pass on a slice writes the class baseline
// to every job scope there (oomSteerWriteBaseline).

type oomSteerMode string

const (
	oomSteerOff     oomSteerMode = "off"
	oomSteerObserve oomSteerMode = "observe"
	oomSteerEnforce oomSteerMode = "enforce"
)

const (
	defaultOOMSteerInterval        = 250 * time.Millisecond
	oomSteerEnterPctDefault        = int64(90)
	oomSteerExitPctDefault         = int64(80)
	oomSteerOverrunFloorDefault    = int64(64 << 20)
	oomSteerUnevaluatedLogInterval = time.Minute
)

type oomSteerDeps struct {
	resolveSlice     func() (string, bool, string)
	readSliceParts   func(string) (current, reclaimable, maximum int64, ok bool, reason string)
	readScopeCurrent func(string) (int64, bool)
	budgets          func(string) map[string]int64
	listScopes       func(string) ([]string, error)
	classAdj         func(string) (int, error)
	apply            func(string, int) (runner.OOMScoreSteerResult, error)

	enterPct     int64
	exitPct      int64
	overrunFloor int64
	steeredAdj   int

	now   func() time.Time
	logf  func(string, ...any)
	sleep func(context.Context, time.Duration) bool
}

type oomSteerState struct {
	path            string
	full            bool
	applied         map[string]int
	unevaluatedAt   time.Time
	unevaluatedLast string
}

func newOOMSteerState(path string) oomSteerState {
	return oomSteerState{path: path, applied: map[string]int{}}
}

type oomSteerTarget struct {
	scopeID string
	dir     string
	base    int
	want    int
	rss     int64
	budget  int64
}

func oomSteerFull(was bool, anon, maximum, enterPct, exitPct int64) bool {
	if maximum <= 0 || anon < 0 || enterPct <= 0 {
		return false
	}
	if anon >= pctClamp(maximum, enterPct) {
		return true
	}
	if !was {
		return false
	}
	return anon >= pctClamp(maximum, exitPct)
}

// readScopeMemoryAnon reads a scope's non-reclaimable footprint
// (anon + shmem + slab_unreclaimable) from memory.stat so file page cache never
// triggers false offender steering.
func readScopeMemoryAnon(dir string) (int64, bool) {
	data, err := os.ReadFile(filepath.Join(dir, "memory.stat"))
	if err != nil {
		return 0, false
	}
	return parseScopeMemoryAnon(data)
}

func parseScopeMemoryAnon(data []byte) (int64, bool) {
	var anon, shmem, slabUnreclaim int64
	var anonFound bool
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || value < 0 {
			continue
		}
		switch fields[0] {
		case "anon":
			anon, anonFound = value, true
		case "shmem":
			shmem = value
		case "slab_unreclaimable":
			slabUnreclaim = value
		}
	}
	if !anonFound {
		return 0, false
	}
	return addClamp(addClamp(anon, shmem), slabUnreclaim), true
}

// evaluateOOMSteer runs one steering pass. Short-circuits before acquiring any
// admission lock when the slice is not full and nothing is currently steered.
func evaluateOOMSteer(mode oomSteerMode, state *oomSteerState, deps oomSteerDeps) {
	path, ok, reason := deps.resolveSlice()
	if !ok {
		oomSteerReportUnevaluated(state, deps, "slice unresolvable: "+reason)
		return
	}
	if state.path != path {
		*state = newOOMSteerState(path)
		if mode == oomSteerEnforce {
			oomSteerWriteBaseline(path, deps)
		}
	}
	current, reclaimable, maximum, ok, reason := deps.readSliceParts(path)
	if !ok {
		oomSteerReportUnevaluated(state, deps, "slice memory unevaluated: "+reason)
		return
	}
	anon := sliceCeilingAnon(current, reclaimable)
	state.full = oomSteerFull(state.full, anon, maximum, deps.enterPct, deps.exitPct)
	if !state.full && len(state.applied) == 0 {
		return
	}

	budgets := deps.budgets(path)
	live := make(map[string]struct{}, len(budgets))
	targets := make([]oomSteerTarget, 0, len(budgets))
	for scopeID, budget := range budgets {
		dir, childOK := directChildScopeDir(path, scopeID)
		if !childOK {
			continue
		}
		base, err := deps.classAdj(scopeID)
		if err != nil {
			continue
		}
		live[scopeID] = struct{}{}
		if !state.full {
			targets = append(targets, oomSteerTarget{scopeID: scopeID, dir: dir, base: base, want: base, budget: budget})
			continue
		}
		rss, readOK := deps.readScopeCurrent(dir)
		if !readOK {
			continue
		}
		if budget < 0 {
			budget = 0
		}
		want := base
		if rss-budget > deps.overrunFloor {
			want = deps.steeredAdj
		}
		if want < base {
			want = base
		}
		if want > runner.ConfineMaxOOMScoreAdj {
			want = runner.ConfineMaxOOMScoreAdj
		}
		targets = append(targets, oomSteerTarget{scopeID: scopeID, dir: dir, base: base, want: want, rss: rss, budget: budget})
	}
	for scopeID, applied := range state.applied {
		if _, stillLive := live[scopeID]; stillLive {
			continue
		}
		base, err := deps.classAdj(scopeID)
		if err != nil {
			continue
		}
		if applied == base {
			delete(state.applied, scopeID)
			continue
		}
		dir, childOK := directChildScopeDir(path, scopeID)
		if !childOK {
			delete(state.applied, scopeID)
			continue
		}
		targets = append(targets, oomSteerTarget{
			scopeID: scopeID, dir: dir, base: base, want: base,
		})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].scopeID < targets[j].scopeID })
	for _, target := range targets {
		applied, known := state.applied[target.scopeID]
		if !known {
			applied = target.base
		}
		if applied == target.want {
			if !known || target.want == target.base {
				delete(state.applied, target.scopeID)
			}
			continue
		}
		verb := "steering"
		if target.want == target.base {
			verb = "restoring"
		}
		if mode != oomSteerEnforce {
			deps.logf("aira daemon: oom-steer (%s): would be %s %s to oom_score_adj %d (class baseline %d, anon=%d ledger-charge=%d slice=%s)",
				mode, verb, target.scopeID, target.want, target.base, target.rss, target.budget, state.path)
			state.applied[target.scopeID] = target.want
			continue
		}
		result, err := deps.apply(target.dir, target.want)
		if err != nil {
			delete(state.applied, target.scopeID)
			deps.logf("aira daemon: oom-steer: cannot %s %s: %v", verb, target.scopeID, err)
			continue
		}
		if target.want == target.base {
			delete(state.applied, target.scopeID)
		} else {
			state.applied[target.scopeID] = target.want
		}
		deps.logf("aira daemon: oom-steer: %s %s to oom_score_adj %d (class baseline %d, anon=%d ledger-charge=%d, %d/%d pids written across %d cgroups, %d failed, %d skipped)",
			verb, target.scopeID, target.want, target.base, target.rss, target.budget,
			result.Written, result.PIDs, result.Cgroups, result.Failed, result.Skipped)
	}
}

// oomSteerWriteBaseline puts every job scope on the slice back to its class
// baseline, once, before the first steering decision. A scope that an earlier
// daemon left raised would otherwise stay the preferred OOM victim for the rest
// of its life. The scopes come from the slice directory, not the ledger: right
// after a restart the ledger is empty until the supervisors re-declare. A failure
// is logged and leaves that scope as it was.
//
// covers: AIRA-420
func oomSteerWriteBaseline(path string, deps oomSteerDeps) {
	scopeIDs, err := deps.listScopes(path)
	if err != nil {
		deps.logf("aira daemon: oom-steer: cannot list scopes to write the class baseline at start: %v", err)
		return
	}
	var scopes, written, failed int
	for _, scopeID := range scopeIDs {
		dir, ok := directChildScopeDir(path, scopeID)
		if !ok {
			continue
		}
		base, err := deps.classAdj(scopeID)
		if err != nil {
			deps.logf("aira daemon: oom-steer: no class baseline for %s at start: %v", scopeID, err)
			continue
		}
		result, err := deps.apply(dir, base)
		if err != nil {
			deps.logf("aira daemon: oom-steer: cannot write the class baseline to %s at start: %v", scopeID, err)
			continue
		}
		scopes++
		written += result.Written
		failed += result.Failed
	}
	if scopes > 0 {
		deps.logf("aira daemon: oom-steer: wrote the class baseline to %d scopes at start (%d pids written, %d failed)", scopes, written, failed)
	}
}

// listSteerableScopes names the job scopes in the slice directory. Aitest worker
// scopes are left out, as admitScopeBudgets leaves them out: they are never raised.
func listSteerableScopes(slicePath string) ([]string, error) {
	entries, err := os.ReadDir(slicePath)
	if err != nil {
		return nil, err
	}
	var scopeIDs []string
	for _, entry := range entries {
		scopeID, ok := strings.CutPrefix(entry.Name(), confineScopeDirName(""))
		if !ok || !entry.IsDir() {
			continue
		}
		if name, _, _, _, ok := runner.ParseConfineScopeID(scopeID); ok && !runner.IsAitestWorkerScopeName(name) {
			scopeIDs = append(scopeIDs, scopeID)
		}
	}
	return scopeIDs, nil
}

func directChildScopeDir(slicePath, scopeID string) (string, bool) {
	if scopeID == "" || strings.ContainsAny(scopeID, "/\\\x00") || scopeID == "." || scopeID == ".." {
		return "", false
	}
	cleanSlice := filepath.Clean(slicePath)
	name := confineScopeDirName(scopeID)
	dir := filepath.Join(cleanSlice, name)
	if filepath.Dir(dir) != cleanSlice || filepath.Base(dir) != name {
		return "", false
	}
	return dir, true
}

func oomSteerReportUnevaluated(state *oomSteerState, deps oomSteerDeps, reason string) {
	now := deps.now()
	if state.unevaluatedLast == reason && now.Sub(state.unevaluatedAt) < oomSteerUnevaluatedLogInterval {
		return
	}
	state.unevaluatedLast, state.unevaluatedAt = reason, now
	deps.logf("aira daemon: oom-steer unevaluated: %s", reason)
}

func runOOMSteer(ctx context.Context, mode oomSteerMode, interval time.Duration, deps oomSteerDeps) {
	if mode == oomSteerOff || mode == "" {
		<-ctx.Done()
		return
	}
	if interval <= 0 || !validOOMSteerDeps(deps) {
		log.Printf("aira daemon: oom-steer disabled: invalid configuration (interval=%s enterPct=%d exitPct=%d overrunFloor=%d steeredAdj=%d)",
			interval, deps.enterPct, deps.exitPct, deps.overrunFloor, deps.steeredAdj)
		<-ctx.Done()
		return
	}
	state := newOOMSteerState("")
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		evaluateOOMSteer(mode, &state, deps)
		if !deps.sleep(ctx, interval) {
			return
		}
	}
}

func validOOMSteerDeps(deps oomSteerDeps) bool {
	return deps.enterPct > 0 && deps.enterPct <= 100 && deps.exitPct >= 0 && deps.exitPct <= deps.enterPct &&
		deps.overrunFloor >= 0 && deps.steeredAdj >= runner.ConfineOOMScoreAdj && deps.steeredAdj <= runner.ConfineMaxOOMScoreAdj &&
		deps.resolveSlice != nil && deps.readSliceParts != nil && deps.readScopeCurrent != nil &&
		deps.budgets != nil && deps.listScopes != nil && deps.classAdj != nil && deps.apply != nil &&
		deps.now != nil && deps.logf != nil && deps.sleep != nil
}

func (s *Server) runOOMSteer(ctx context.Context, mode oomSteerMode, interval time.Duration, deps oomSteerDeps) {
	runOOMSteer(ctx, mode, interval, deps)
}

func realOOMSteerDeps(s *Server) oomSteerDeps {
	return oomSteerDeps{
		resolveSlice: func() (string, bool, string) {
			return s.sliceResolver()(runner.DefaultConfineSlice)
		},
		readSliceParts:   readSliceCeilingParts,
		readScopeCurrent: readScopeMemoryAnon,
		budgets:          s.admitScopeBudgets,
		listScopes:       listSteerableScopes,
		classAdj:         runner.ConfineClassOOMScoreAdj,
		apply:            runner.SetSubtreeOOMScoreAdj,
		enterPct:         oomSteerEnterPctDefault,
		exitPct:          oomSteerExitPctDefault,
		overrunFloor:     oomSteerOverrunFloorDefault,
		steeredAdj:       runner.ConfineMaxOOMScoreAdj,
		now:              time.Now,
		logf:             log.Printf,
		sleep:            watchdogSleep,
	}
}

// admitScopeBudgets reports the ledger booking for each granted scope-backed
// job on this slice. Aitest worker scopes are left out, so they are never
// steered: they are sub-reservations of a job, in sibling scopes of their own,
// and their bookings are not added to the parent job's either.
func (s *Server) admitScopeBudgets(path string) map[string]int64 {
	s.admitRegistryMu.Lock()
	queue := s.admitQueueEntryLocked(path)
	s.admitRegistryMu.Unlock()
	if queue == nil {
		return nil
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	if len(queue.waiters) == 0 {
		return nil
	}
	budgets := map[string]int64{}
	for _, waiter := range queue.waiters {
		if waiter == nil || waiter.state != admitGranted || !waiter.accounted || waiter.scopeID == "" {
			continue
		}
		if waiter.isSubReservation() {
			continue
		}
		budgets[waiter.scopeID] = addClamp(budgets[waiter.scopeID], waiter.ledgerCharge())
	}
	return budgets
}
