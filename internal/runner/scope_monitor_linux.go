//go:build linux

package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type launchScopeFacts struct {
	ScopeVerified       bool
	PlacementGuaranteed bool
	IdentityValid       bool
	WaitObserved        bool
	MemberErr           error
	ScopePath           string
	Monitor             scopeMonitorResult
	Teardown            scopeTeardownResult
}

type scopeMonitorResult struct {
	LeaderMigrated bool
	HadDescendants bool
	Gap            bool
	Escape         *processCgroupObservation
}

type scopeTeardownResult struct {
	Observed         bool
	Empty            bool
	Waited           bool
	DescendantKilled bool
	Gap              bool
	Escape           *processCgroupObservation
}

type processCgroupObservation struct {
	Identity        PIDIdentity
	Live            processLiveness
	Readable        bool
	StartTickBefore uint64
	StartTickAfter  uint64
	Cgroup          string
}

// classifyLaunchScopeIntegrity folds the launch, monitor, and teardown evidence
// into a single scope-integrity verdict. ScopeContained is a SAMPLING-based,
// best-effort positive: it means the leader was positively verified in the scope
// and no descendant was observed across the samples taken. It is NOT a whole-tree
// proof — a descendant that forks and migrates out entirely within a single
// sampler period (scopeMembershipSampleInterval, 500ms) is never observed and such
// a run can still read Contained.
func classifyLaunchScopeIntegrity(facts launchScopeFacts) (ScopeIntegrity, bool) {
	if witnessedEscape(facts.ScopePath, facts.Monitor.Escape) || witnessedEscape(facts.ScopePath, facts.Teardown.Escape) {
		return ScopeDescendantEscaped, false
	}
	if facts.Monitor.LeaderMigrated {
		return ScopeMigrated, false
	}
	if facts.Teardown.DescendantKilled {
		return ScopeDescendantKilled, false
	}
	if facts.Teardown.Observed {
		if facts.Monitor.Gap || facts.Teardown.Gap || !facts.Teardown.Empty || facts.Monitor.HadDescendants {
			return ScopeUnverified, false
		}
		if facts.ScopeVerified {
			return ScopeContained, false
		}
	}
	if facts.Teardown.Gap && facts.PlacementGuaranteed && facts.IdentityValid && facts.WaitObserved {
		return ScopeUnverified, true
	}
	if facts.Monitor.Gap && facts.PlacementGuaranteed && facts.IdentityValid && facts.WaitObserved {
		return ScopeUnverified, true
	}
	if facts.ScopeVerified {
		return ScopeContained, false
	}
	if facts.PlacementGuaranteed && facts.IdentityValid && facts.MemberErr == nil && facts.WaitObserved {
		return ScopeUnverified, true
	}
	return ScopeHandoffUnverified, false
}

func witnessedEscape(scopePath string, observation *processCgroupObservation) bool {
	if observation == nil || observation.Live != processAlive || !observation.Readable || observation.Cgroup == "" {
		return false
	}
	identity := observation.Identity
	if identity.PID <= 0 || identity.StartTick == 0 || observation.StartTickBefore != identity.StartTick || observation.StartTickAfter != identity.StartTick {
		return false
	}
	if pathEqualOrUnder(scopePath, observation.Cgroup) {
		return false
	}
	if isOwnAitestWorkerScopePath(observation.Cgroup) {
		return false
	}
	return true
}

func isOwnAitestWorkerScopePath(cgroupPath string) bool {
	name, pid, _, _, ok := parseConfineScopeID(strings.TrimPrefix(filepath.Base(cgroupPath), ".aira-"))
	return ok && IsAitestWorkerScopeName(name) && pid == os.Getpid()
}

func escapedObservation(scopePath string, observations ...*processCgroupObservation) *processCgroupObservation {
	for _, observation := range observations {
		if witnessedEscape(scopePath, observation) {
			return observation
		}
	}
	return nil
}

func pathEqualOrUnder(root, candidate string) bool {
	root = filepath.Clean(root)
	candidate = filepath.Clean(candidate)
	if root == "." || candidate == "." || !filepath.IsAbs(root) || !filepath.IsAbs(candidate) {
		return false
	}
	return pathWithin(root, candidate)
}

const procRoot = "/proc"

var (
	readBootIDFn     = currentBootID
	readProcStatFn   = func(pid int) ([]byte, error) { return os.ReadFile(fmt.Sprintf("%s/%d/stat", procRoot, pid)) }
	readProcCgroupFn = func(pid int) ([]byte, error) { return os.ReadFile(fmt.Sprintf("%s/%d/cgroup", procRoot, pid)) }
)

func currentBootID() (string, error) {
	data, err := os.ReadFile(procRoot + "/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	bootID := strings.TrimSpace(string(data))
	if bootID == "" {
		return "", errors.New("kernel boot_id is empty")
	}
	return bootID, nil
}

func currentPIDIdentity() (PIDIdentity, error) {
	bootID, err := readBootIDFn()
	if err != nil || strings.TrimSpace(bootID) == "" {
		if err == nil {
			err = errors.New("kernel boot_id is empty")
		}
		return PIDIdentity{}, err
	}
	identity := PIDIdentity{PID: os.Getpid(), StartTick: processStartTick(os.Getpid()), BootID: bootID}
	if identity.StartTick == 0 {
		return PIDIdentity{}, errors.New("process start tick is unavailable")
	}
	return identity, nil
}

func processStartTick(pid int) uint64 {
	data, err := readProcStatFn(pid)
	if err != nil {
		return 0
	}
	tick, ok := processStartTickFromStat(data)
	if !ok {
		return 0
	}
	return tick
}

// scopeMembershipFastSampleInterval is used for the first second of job life
// (10 ticks) to witness short-lived sibling escapes deterministically before
// backing off to scopeMembershipSampleInterval (500ms) for steady-state jobs.
const (
	scopeMembershipFastSampleInterval = 100 * time.Millisecond
	scopeMembershipSampleInterval     = 500 * time.Millisecond
	scopeMembershipFastSampleTicks    = 10
)

func monitorScopeMembership(scope Scope, leader PIDIdentity, initialMembers []int, stop <-chan struct{}, result chan<- scopeMonitorResult) {
	ticker := time.NewTicker(scopeMembershipFastSampleInterval)
	defer ticker.Stop()
	fastTicks := 0
	events := scopeMembershipEvents(scope, stop)
	summary := scopeMonitorResult{}
	everMembers := make(map[PIDIdentity]struct{})
	bootID := leader.BootID
	if bootID == "" {
		var err error
		bootID, err = readBootIDFn()
		if err != nil || bootID == "" {
			summary.Gap = true
		}
	}

	sample := func(seed []int) {
		members := seed
		var err error
		if members == nil {
			members, err = scope.Members()
		}
		if err != nil {
			summary.Gap = true
			return
		}
		memberNow := make(map[int]struct{}, len(members))
		observedNow := make(map[PIDIdentity]struct{}, len(members))
		for _, pid := range members {
			memberNow[pid] = struct{}{}
			var observed PIDIdentity
			if pid == leader.PID && leader.StartTick != 0 && leader.BootID != "" {
				observed = leader
			} else {
				observed = PIDIdentity{PID: pid, StartTick: processStartTick(pid), BootID: bootID}
			}
			if observed.StartTick == 0 || observed.BootID == "" {
				summary.Gap = true
				continue
			}
			if _, known := everMembers[observed]; !known && pid != leader.PID {
				confirmed, confirmErr := scope.Members()
				if confirmErr != nil || !containsPID(confirmed, pid) || processStartTick(pid) != observed.StartTick {
					summary.Gap = true
					continue
				}
			}
			everMembers[observed] = struct{}{}
			observedNow[observed] = struct{}{}
			if pid != leader.PID {
				summary.HadDescendants = true
			}
		}

		if _, present := memberNow[leader.PID]; !present && processLive(leader) == processAlive {
			observation := observeProcessCgroup(leader, scope.Reference())
			if !observation.Readable {
				summary.Gap = true
			} else if witnessedEscape(scope.Reference(), &observation) {
				summary.LeaderMigrated = true
			}
		}
		for observed := range everMembers {
			if _, stillInScope := observedNow[observed]; stillInScope {
				continue
			}
			live := processLive(observed)
			if live == processDead {
				delete(everMembers, observed)
				continue
			}
			if live == processUnknown {
				summary.Gap = true
				continue
			}
			if observed.PID == leader.PID {
				continue
			}
			if _, directMember := memberNow[observed.PID]; directMember {
				continue
			}
			observation := observeProcessCgroup(observed, scope.Reference())
			if !observation.Readable {
				summary.Gap = true
				continue
			}
			if witnessedEscape(scope.Reference(), &observation) && summary.Escape == nil {
				copy := observation
				summary.Escape = &copy
			}
		}
	}

	sample(initialMembers)
	for {
		select {
		case <-stop:
			sample(nil)
			result <- summary
			return
		case <-ticker.C:
			sample(nil)
			if fastTicks < scopeMembershipFastSampleTicks {
				fastTicks++
				if fastTicks == scopeMembershipFastSampleTicks {
					ticker.Reset(scopeMembershipSampleInterval)
				}
			}
		case <-events:
			sample(nil)
		}
	}
}

func observeProcessCgroup(identity PIDIdentity, scopePath string) processCgroupObservation {
	observation := processCgroupObservation{Identity: identity, Live: processLive(identity)}
	if observation.Live != processAlive {
		return observation
	}
	before, err := readProcStatFn(identity.PID)
	if err != nil {
		return observation
	}
	observation.StartTickBefore, _ = processStartTickFromStat(before)
	cgroupData, err := readProcCgroupFn(identity.PID)
	if err != nil {
		return observation
	}
	after, err := readProcStatFn(identity.PID)
	if err != nil {
		return observation
	}
	observation.StartTickAfter, _ = processStartTickFromStat(after)
	observation.Live = processLivenessFromStat(after)
	mount, err := UnifiedCgroupMount()
	if err != nil {
		return observation
	}
	observation.Cgroup, err = processUnifiedCgroupPath(cgroupData, mount)
	observation.Readable = err == nil
	return observation
}

func processLivenessFromStat(data []byte) processLiveness {
	i := strings.LastIndexByte(string(data), ')')
	if i < 0 || i+2 >= len(data) {
		return processUnknown
	}
	switch data[i+2] {
	case 'Z', 'X', 'x':
		return processDead
	default:
		return processAlive
	}
}

func processUnifiedCgroupPath(data []byte, mount string) (string, error) {
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "0::") {
			relative := strings.TrimPrefix(line, "0::")
			if relative == "" {
				return "", errors.New("empty unified cgroup membership")
			}
			return filepath.Join(mount, strings.TrimPrefix(relative, "/")), nil
		}
	}
	return "", errors.New("unified cgroup membership not found")
}

func snapshotScopeMemberIdentities(scope Scope, excludePID int) ([]PIDIdentity, bool) {
	members, err := scope.Members()
	if err != nil {
		return nil, false
	}
	bootID, err := readBootIDFn()
	if err != nil || bootID == "" {
		return nil, false
	}
	identities := make([]PIDIdentity, 0, len(members))
	for _, pid := range members {
		if pid == excludePID {
			continue
		}
		startTick := processStartTick(pid)
		confirmed, confirmErr := scope.Members()
		if startTick == 0 || confirmErr != nil || !containsPID(confirmed, pid) || processStartTick(pid) != startTick {
			return nil, false
		}
		identities = append(identities, PIDIdentity{PID: pid, StartTick: startTick, BootID: bootID})
	}
	if len(identities) == 0 {
		return nil, false
	}
	return identities, true
}

func attestScopeTeardown(ctx context.Context, scope Scope, excludePID int, wait time.Duration) scopeTeardownResult {
	empty, err := scope.Empty()
	if err != nil {
		return scopeTeardownResult{Gap: true}
	}
	result := scopeTeardownResult{Observed: true, Empty: empty}
	if empty {
		return result
	}
	identities, complete := snapshotScopeMemberIdentities(scope, excludePID)
	if !complete {
		result.Gap = true
	}
	if err := scope.Kill(); err != nil {
		result.Gap = true
		return result
	}
	if err := waitEmpty(ctx, scope, wait); err != nil {
		result.Gap = true
	}
	result.Waited = true
	postEmpty, postErr := scope.Empty()
	if postErr != nil || !postEmpty {
		result.Gap = true
	} else {
		result.Empty = true
	}
	allDead := complete && len(identities) > 0
	for _, identity := range identities {
		switch processLive(identity) {
		case processDead:
			continue
		case processAlive:
			observation := observeProcessCgroup(identity, scope.Reference())
			if witnessedEscape(scope.Reference(), &observation) {
				if result.Escape == nil {
					copy := observation
					result.Escape = &copy
				}
			} else {
				result.Gap = true
			}
			allDead = false
		default:
			result.Gap = true
			allDead = false
		}
	}
	result.DescendantKilled = allDead && result.Empty && !result.Gap && result.Escape == nil
	return result
}

type scopeEvents interface{ EventsPath() string }

func scopeMembershipEvents(scope Scope, stop <-chan struct{}) <-chan struct{} {
	result := make(chan struct{}, 1)
	source, ok := scope.(scopeEvents)
	if !ok {
		return result
	}
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		return result
	}
	if _, err := unix.InotifyAddWatch(fd, source.EventsPath(), unix.IN_MODIFY|unix.IN_CLOSE_WRITE|unix.IN_ATTRIB); err != nil {
		_ = unix.Close(fd)
		return result
	}
	file := os.NewFile(uintptr(fd), source.EventsPath())
	if file == nil {
		_ = unix.Close(fd)
		return result
	}
	readerDone := make(chan struct{})
	go func() {
		select {
		case <-stop:
		case <-readerDone:
		}
		_ = file.Close()
	}()
	go func() {
		defer close(readerDone)
		buffer := make([]byte, 4096)
		for {
			n, readErr := file.Read(buffer)
			if n > 0 {
				select {
				case result <- struct{}{}:
				default:
				}
			}
			if readErr == nil {
				continue
			}
			if errors.Is(readErr, unix.EAGAIN) {
				select {
				case <-stop:
					return
				case <-time.After(10 * time.Millisecond):
				}
				continue
			}
			return
		}
	}()
	return result
}

type processLiveness uint8

const (
	processUnknown processLiveness = iota
	processAlive
	processDead
)

func procAbsenceProof(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

func processLive(identity PIDIdentity) processLiveness {
	bootID, err := readBootIDFn()
	if err != nil || bootID == "" || identity.BootID == "" {
		return processUnknown
	}
	if identity.PID <= 0 || identity.StartTick == 0 {
		return processUnknown
	}
	if bootID != identity.BootID {
		return processDead
	}
	data, err := readProcStatFn(identity.PID)
	if err != nil {
		if procAbsenceProof(err) {
			return processDead
		}
		return processUnknown
	}
	startTick, ok := processStartTickFromStat(data)
	if !ok {
		return processUnknown
	}
	if startTick != identity.StartTick {
		return processDead
	}
	return processLivenessFromStat(data)
}

func processIdentityMatches(identity PIDIdentity) bool {
	if identity.PID <= 0 || identity.StartTick == 0 {
		return false
	}
	if processLive(identity) != processAlive {
		return false
	}
	data, err := readProcStatFn(identity.PID)
	if err != nil {
		return false
	}
	startTick, ok := processStartTickFromStat(data)
	return ok && startTick == identity.StartTick
}

func processStartTickFromStat(data []byte) (uint64, bool) {
	text := string(data)
	closeParen := strings.LastIndexByte(text, ')')
	if closeParen < 0 {
		return 0, false
	}
	fields := strings.Fields(text[closeParen+2:])
	if len(fields) < 20 {
		return 0, false
	}
	tick, err := strconv.ParseUint(fields[19], 10, 64)
	return tick, err == nil
}

func containsPID(pids []int, pid int) bool {
	for _, p := range pids {
		if p == pid {
			return true
		}
	}
	return false
}
