package daemon

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"aira/internal/runner"

	"golang.org/x/sys/unix"
)

// AIRA-121. ci-shim mode inside the daemon.
//
// The claim this file is built on, and the one to check in review: THE EXISTING
// sliceQueue ALREADY IS THE LEDGER THIS TICKET ASKS FOR. It touches a cgroup
// through exactly three seams -- the slice-path resolver, the slice-memory
// reader, and the confine scan -- and shim mode re-sources those three. No new
// ledger data structure is introduced, the AIRA-67 per-signature peak-RSS
// estimator is reused by NOT EDITING IT, and the queue, the fairness freeze, the
// headroom arithmetic and E_ADMIT_TOO_LARGE are all unchanged.

// shimBudget is the daemon's copy of the recorded container RAM budget. It is
// set once at start and never mutated: the durable record is written at
// image-build time and cannot change under a running container.
type shimBudget struct {
	Bytes  int64
	Source string
	// CgroupPath is the container's OWN cgroup, when one with a finite
	// memory.max was found at install time. It is read for LIVE usage
	// (memory.current + the memory.stat file-LRU discount) at every admission
	// pass -- the daemon never writes it and never creates anything under it.
	CgroupPath string
}

func (s *Server) shimMode() bool { return s.confineMode == runner.ConfineModeShim }

// confineModeName renders this daemon's mode for a diagnostic. A Server that
// never went through Serve (a unit test constructing one directly) has an empty
// mode; it is reported as `real-slice`, which is what NewServer sets and what
// every already-installed box is.
func (s *Server) confineModeName() string {
	if s.confineMode == "" {
		return runner.ConfineModeReal
	}
	return s.confineMode
}

// sliceResolver returns the slice-path resolver for this daemon's mode. Every
// caller goes through it rather than through `if s.admitResolveSlice == nil`, so
// there is exactly one place where "which resolver does this mode use" is
// decided and a new subsystem cannot silently get the real one.
func (s *Server) sliceResolver() func(string) (string, bool, string) {
	if s.admitResolveSlice != nil {
		return s.admitResolveSlice
	}
	if s.shimMode() {
		return resolveShimSlicePath
	}
	return resolveAdmitSlicePath
}

// memoryReader returns the slice-memory reader for this daemon's mode, on the
// same single-decision-point rule as sliceResolver.
func (s *Server) memoryReader() func(string) (int64, int64, int64, bool, string) {
	if s.admitReadMemory != nil {
		return s.admitReadMemory
	}
	if s.shimMode() {
		return s.readShimMemory
	}
	return readSliceMemory
}

// memoryHighReader returns the SOFT-limit reporting read (AIRA-127), on the same
// nil-checks-to-the-package-default rule as the readers around it. There is no
// shim branch: shim mode has no cgroup, and confineManagement never asks for a
// memory.high it cannot have.
func (s *Server) memoryHighReader() func(string) (int64, string) {
	if s.admitReadMemoryHigh != nil {
		return s.admitReadMemoryHigh
	}
	return readSliceMemoryHigh
}

// memTotalReader and memAvailableReader are the daemon's /proc/meminfo seams,
// on the same nil-checks-to-the-package-default rule as sliceResolver and
// memoryReader above. Production reaches the real /proc/meminfo readers;
// tests inject a synthetic pair (SetShimMeminfoForTest) so a reading's routing
// is exercised without depending on this host's actual memory state.
//
// Two callers, deliberately sharing one pair: readShimMemory's host-wide
// fallback (AIRA-121 F3), and AIRA-127's system frame for `aira top`. The
// `shim`-prefixed field names below predate the second caller and are kept
// rather than churned; neither reader is shim-specific.
func (s *Server) memTotalReader() func() (int64, bool) {
	if s.shimReadMemTotal != nil {
		return s.shimReadMemTotal
	}
	return readMemTotal
}

func (s *Server) memAvailableReader() func() (int64, bool, string) {
	if s.shimReadMemAvailable != nil {
		return s.shimReadMemAvailable
	}
	return readMemAvailable
}

// cpuFrameReader and cpuCoreCounter are AIRA-137's CPU-frame seams, on the same
// nil-checks-to-the-package-default rule as every reader above. Production
// reaches the real root-cgroup/slice cpu.stat pair and runtime.NumCPU — the same
// PHYSICAL core count the admission ledger's CPU ceiling (R×NumCPU, AIRA-283)
// multiplies. The `aira top` bar's capacity is that physical count, never the
// ceiling: the two share a core count, not a unit, so they deliberately differ
// by R. Neither is shim-specific: shim mode publishes no CPU frame at all, and
// the withholding is done by confineManagement's own shim gate.
func (s *Server) cpuFrameReader() func(string) runner.ConfineCPUFrame {
	if s.readCPUFrame != nil {
		return s.readCPUFrame
	}
	return runner.ReadConfineCPUFrame
}

func (s *Server) cpuCoreCounter() func() int {
	if s.readCPUCores != nil {
		return s.readCPUCores
	}
	if s.shimMode() {
		return s.readShimCPUCores
	}
	return runtime.NumCPU
}

var shimCPUCoresCache struct {
	mu     sync.Mutex
	cached bool
	path   string
	cores  int
}

// readShimCPUCores derives the container's physical CPU core ceiling in ci-shim
// mode once per cgroup path and caches the result so the admission hot path
// never re-walks /proc/self/cgroup or /sys/fs/cgroup.
func (s *Server) readShimCPUCores() int {
	path := s.shimBudget.CgroupPath
	shimCPUCoresCache.mu.Lock()
	if shimCPUCoresCache.cached && shimCPUCoresCache.path == path {
		cores := shimCPUCoresCache.cores
		shimCPUCoresCache.mu.Unlock()
		return cores
	}
	shimCPUCoresCache.mu.Unlock()

	cores := probeShimCPUCores(
		"/sys/fs/cgroup",
		[]string{"/sys/fs/cgroup/cpu", "/sys/fs/cgroup/cpu,cpuacct"},
		path,
		"/proc/self/cgroup",
		readProcessAffinityCores,
		runtime.NumCPU(),
	)

	shimCPUCoresCache.mu.Lock()
	shimCPUCoresCache.cached = true
	shimCPUCoresCache.path = path
	shimCPUCoresCache.cores = cores
	shimCPUCoresCache.mu.Unlock()
	return cores
}

func readProcessAffinityCores() (int, bool) {
	var mask unix.CPUSet
	if err := unix.SchedGetaffinity(0, &mask); err != nil {
		return 0, false
	}
	count := mask.Count()
	if count <= 0 {
		return 0, false
	}
	return count, true
}

func sanitizeCgroupRelPath(rel string) string {
	if strings.TrimSpace(rel) == "" {
		return ""
	}
	return strings.TrimPrefix(filepath.Clean("/"+rel), "/")
}

func probeShimCPUCores(cgroupRoot string, cgroupV1Roots []string, containerCgroupPath, procSelfCgroupPath string, affinity func() (int, bool), hostCores int) int {
	cores := hostCores
	if cores < 1 {
		cores = 1
	}
	if affinity != nil {
		if aff, ok := affinity(); ok && aff > 0 && aff < cores {
			cores = aff
		}
	}
	v2Rel, v1Rel := parseProcCgroupCPURelPaths(procSelfCgroupPath)
	cleanContainerPath := strings.TrimSpace(containerCgroupPath)

	var v2Candidates []string
	if cleanContainerPath != "" {
		v2Candidates = append(v2Candidates, cleanContainerPath)
	}
	if strings.TrimSpace(v2Rel) != "" && strings.TrimSpace(cgroupRoot) != "" {
		cleanV2Rel := sanitizeCgroupRelPath(v2Rel)
		v2Candidates = append(v2Candidates, filepath.Join(cgroupRoot, cleanV2Rel))
	}
	v2Found := false
	for _, candidate := range v2Candidates {
		if v2Cores, ok := minAncestorCgroupV2CPUCores(candidate, cgroupRoot); ok {
			v2Found = true
			if v2Cores < cores {
				cores = v2Cores
			}
		}
	}
	if !v2Found {
		var v1Candidates []string
		if cleanContainerPath != "" {
			v1Candidates = append(v1Candidates, cleanContainerPath)
		}
		if strings.TrimSpace(v1Rel) != "" {
			cleanV1Rel := sanitizeCgroupRelPath(v1Rel)
			for _, v1Root := range cgroupV1Roots {
				if strings.TrimSpace(v1Root) == "" {
					continue
				}
				v1Candidates = append(v1Candidates, filepath.Join(v1Root, cleanV1Rel))
			}
		}
		for _, candidate := range v1Candidates {
			if v1Cores, ok := minAncestorCgroupV1CPUCores(candidate, cgroupRoot, cgroupV1Roots); ok && v1Cores < cores {
				cores = v1Cores
			}
		}
	}
	if cores < 1 {
		return 1
	}
	return cores
}

func parseProcCgroupCPURelPaths(procSelfCgroupPath string) (v2Rel, v1Rel string) {
	if strings.TrimSpace(procSelfCgroupPath) == "" {
		return "", ""
	}
	data, err := os.ReadFile(procSelfCgroupPath)
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" {
			v2Rel = parts[2]
			continue
		}
		for _, ctrl := range strings.Split(parts[1], ",") {
			if ctrl == "cpu" {
				v1Rel = parts[2]
				break
			}
		}
	}
	return v2Rel, v1Rel
}

func minAncestorCgroupV2CPUCores(startDir, stopRoot string) (int, bool) {
	if strings.TrimSpace(startDir) == "" {
		return 0, false
	}
	cleanStop := ""
	if strings.TrimSpace(stopRoot) != "" {
		cleanStop = filepath.Clean(stopRoot)
	}
	dir := filepath.Clean(startDir)
	found := false
	minCores := 0
	for depth := 0; depth < 64; depth++ {
		if data, err := os.ReadFile(filepath.Join(dir, "cpu.max")); err == nil {
			if c, ok := parseCgroupV2CPUMaxCores(string(data)); ok {
				if !found || c < minCores {
					minCores = c
					found = true
				}
			}
		}
		if cleanStop != "" && dir == cleanStop {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		if cleanStop != "" && strings.HasPrefix(startDir, cleanStop+"/") && !strings.HasPrefix(parent, cleanStop) {
			break
		}
		dir = parent
	}
	return minCores, found
}

func parseCgroupV2CPUMaxCores(raw string) (int, bool) {
	fields := strings.Fields(raw)
	if len(fields) < 2 || fields[0] == "max" {
		return 0, false
	}
	quota, errQ := strconv.ParseInt(fields[0], 10, 64)
	period, errP := strconv.ParseInt(fields[1], 10, 64)
	if errQ != nil || errP != nil || quota <= 0 || period <= 0 {
		return 0, false
	}
	ceil := (quota + period - 1) / period
	if ceil < 1 {
		ceil = 1
	}
	return int(ceil), true
}

func minAncestorCgroupV1CPUCores(startDir, stopRoot string, v1Roots []string) (int, bool) {
	if strings.TrimSpace(startDir) == "" {
		return 0, false
	}
	stopSet := map[string]bool{}
	if strings.TrimSpace(stopRoot) != "" {
		stopSet[filepath.Clean(stopRoot)] = true
	}
	for _, r := range v1Roots {
		if strings.TrimSpace(r) != "" {
			stopSet[filepath.Clean(r)] = true
		}
	}
	dir := filepath.Clean(startDir)
	found := false
	minCores := 0
	for depth := 0; depth < 64; depth++ {
		quotaBytes, errQ := os.ReadFile(filepath.Join(dir, "cpu.cfs_quota_us"))
		periodBytes, errP := os.ReadFile(filepath.Join(dir, "cpu.cfs_period_us"))
		if errQ == nil && errP == nil {
			quota, qErr := strconv.ParseInt(strings.TrimSpace(string(quotaBytes)), 10, 64)
			period, pErr := strconv.ParseInt(strings.TrimSpace(string(periodBytes)), 10, 64)
			if qErr == nil && pErr == nil && quota > 0 && period > 0 {
				ceil := int((quota + period - 1) / period)
				if ceil < 1 {
					ceil = 1
				}
				if !found || ceil < minCores {
					minCores = ceil
					found = true
				}
			}
		}
		if stopSet[dir] {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return minCores, found
}

// resolveShimSlicePath answers with the sentinel for ANY requested slice name.
// A shim container has one budget and one queue; a caller naming aira.slice, a
// cgroup path, or nothing at all is asking about the same thing.
func resolveShimSlicePath(string) (string, bool, string) {
	return runner.ShimConfineSlice, true, ""
}

// readShimMemory is the ledger's live reading in shim mode. The path argument is
// the sentinel and is ignored.
//
// S4 (D4) note: CI (ci-shim) admission is now LEDGER-ONLY — the fit-check derives
// availability from ceiling − Σleases and NO LONGER consults `current`
// (ledgerAvailable, admit.go). So the "host-wide current dwarfs the budget ->
// checkedAvailable's charge=max(current,outstanding) collapses available to 0"
// failure the F1/F3 cases below reason about can no longer gate admission at all;
// the `current` this function returns is retained for honesty/telemetry, and
// `maximum` (the container budget = the ceiling) is the value the ledger uses.
// The cases are kept as written because the reasoning still documents WHY each
// reading is the honest one to report.
//
// Preference order, and why (requirement 4's documented choice):
//
//  1. The container's OWN cgroup, whenever install recorded one whose
//     memory.current is readable. That delegates to readSliceMemoryUsage, so
//     memory.current and the AIRA-21 memory.stat file-LRU discount are real
//     kernel numbers and nothing is reimplemented. `max` is then min(live
//     memory.max, recorded budget): the recorded budget is a BOUND, never a
//     raise, so a runtime that widened the container's limit after install
//     cannot silently widen the ledger, and a declared --memory-max cannot be
//     exceeded by a bigger cgroup limit.
//
//     A cgroup whose memory.max is `max` is USED here, not refused (AIRA-121
//     F1). That combination — a declared --memory-max budget over a container
//     with no per-container memory.max — is the headline case the flag exists
//     for (several tasks on one node, as GCP Batch with taskCountPerNode > 1),
//     and the cgroup's memory.current is a real, namespaced reading regardless
//     of whether a limit is set on it. Refusing it dropped every such container
//     to the host-wide meminfo fall-back below, where an unnamespaced
//     MemTotal-MemAvailable dwarfs the declared budget and every job in the
//     container answers E_ADMIT_TOO_LARGE with cap_minus_headroom=0 for the
//     container's whole life: fail-closed, but inoperable.
//
//  2. /proc/meminfo, as MemTotal - MemAvailable for current usage with max set
//     to the recorded budget. Reached only when there is NO own-cgroup reading,
//     AND the budget's own source is ITSELF host-wide
//     (ShimBudgetSourceMemTotal): a host-wide budget paired with a host-wide
//     live reading is the same scope on both sides of checkedAvailable, which
//     is the AIRA-120 shape and already works end to end. reclaimable is
//     deliberately ZERO here: MemAvailable already credits reclaimable page
//     cache, so applying the AIRA-21 discount on top would double-count it in
//     the permissive direction.
//
//  3. current=0, reclaimable=0 (booked-reserve-only), when there is no
//     own-cgroup reading AND the budget is CONTAINER-scoped (declared or the
//     container's own cgroup memory.max — ShimBudgetSourceDeclared or
//     ShimBudgetSourceCgroupMemoryMax). This is AIRA-121 F3: with no cgroup of
//     its own (CgroupPath=="" from the probe, or a path with no readable
//     memory.current -- a cgroup-v1-only host), the OLD code fell all the way
//     through to case 2 regardless of source, pairing a container-scoped
//     `maximum` with a HOST-WIDE `current` (MemTotal-MemAvailable is not
//     namespaced). On the normal multi-tenant node this host-wide current
//     dwarfs a small declared/container budget, checkedAvailable's
//     charge=max(current,outstanding) pins to it, available collapses to 0,
//     and every job in the container answers E_ADMIT_TOO_LARGE
//     cap_minus_headroom=0 for the container's ENTIRE LIFE -- fail-closed, but
//     silently and permanently inoperable rather than a transient contention
//     wait. Reporting current=0 here instead makes admission booked-reserve-
//     only: checkedAvailable's own outstanding-charge logic (untouched) still
//     correctly gates on whatever THIS ledger has actually granted; it is
//     simply blind to usage outside what this ledger itself booked, which is
//     the honest fact when there is no readable own-cgroup number to see it
//     with. The alternative considered and rejected here was refusing install
//     outright whenever a declared budget has no own-cgroup usage to pair
//     with; booked-reserve-only was preferred because it still lets the
//     documented cgroup-v1-only targets (Amazon Linux 2 / legacy Fargate for
//     AWS Batch) admit at all, which a hard install-time refusal would not.
//
// Any failure reports ok=false, which the existing code turns into a fail-CLOSED
// outcome: waiters stay queued and each one's own maxWait still fires
// E_ADMIT_SATURATED. Identical honesty to the real path, with no new code.
func (s *Server) readShimMemory(string) (int64, int64, int64, bool, string) {
	budget := s.shimBudget
	if budget.Bytes <= 0 {
		return 0, 0, 0, false, "ci-shim budget unestablished"
	}
	if strings.TrimSpace(budget.CgroupPath) != "" {
		if current, liveMax, reclaimable, ok, _ := readSliceMemoryUsage(budget.CgroupPath); ok {
			maximum := budget.Bytes
			if liveMax > 0 && liveMax < maximum {
				maximum = liveMax
			}
			return current, maximum, reclaimable, true, ""
		}
	}
	if budget.Source != runner.ShimBudgetSourceMemTotal {
		// F3: a container-scoped budget with no own-cgroup reading to pair it
		// with. See case 3 above -- host-wide meminfo must never stand in for
		// this container's usage.
		return 0, budget.Bytes, 0, true, ""
	}
	total, totalOK := s.memTotalReader()()
	available, availableOK, reason := s.memAvailableReader()()
	if !totalOK || !availableOK {
		if reason == "" {
			reason = "meminfo-unreadable"
		}
		return 0, 0, 0, false, reason
	}
	current := total - available
	if current < 0 {
		current = 0
	}
	return current, budget.Bytes, 0, true, ""
}

// resolveDaemonConfineMode decides THIS daemon process's mode.
//
// AIRA-121 gate condition C5: the mode may not come from the environment the
// install's start stage happened to transcribe, because two other launch paths
// exist -- cmd/aira's dispatcher spawns `/proc/self/exe daemon` whenever a
// daemon-routed verb finds no socket, and an operator can run `aira daemon
// serve` by hand. Either would produce a REAL-mode daemon in a shim-installed
// home, against which a shim client's sentinel slice fails to resolve, the
// client falls to its flock fallback, and the job LAUNCHES UNGATED.
//
// So the durable record is authoritative and is read by the daemon ITSELF. The
// AIRA_DAEMON_CONFINE_MODE / _SHIM_BUDGET_* variables are retained purely as the
// test and override seam, and are validated with the established E_CONFIG_INVALID
// idiom rather than silently ignored when malformed.
func resolveDaemonConfineMode(paths Paths) (string, shimBudget, error) {
	mode := strings.TrimSpace(os.Getenv("AIRA_DAEMON_CONFINE_MODE"))
	if mode != "" {
		switch mode {
		case runner.ConfineModeReal:
			return runner.ConfineModeReal, shimBudget{}, nil
		case runner.ConfineModeShim:
			budget, err := shimBudgetFromEnv()
			if err != nil {
				return "", shimBudget{}, err
			}
			return runner.ConfineModeShim, budget, nil
		default:
			return "", shimBudget{}, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_CONFINE_MODE must be %s or %s", runner.ConfineModeReal, runner.ConfineModeShim)
		}
	}
	record, ok := runner.ReadInstallModeRecord(runner.InstallModePathFor(paths.StateHome))
	if !ok || record.Mode != runner.ConfineModeShim {
		// Absent, unreadable, malformed, or real: the real path, which is what
		// every already-installed box has today.
		return runner.ConfineModeReal, shimBudget{}, nil
	}
	// ReadInstallModeRecord already refuses a shim record without a positive
	// budget and a catalogued source, so these are established here.
	return runner.ConfineModeShim, shimBudget{
		Bytes: record.ShimBudgetBytes, Source: record.ShimBudgetSource, CgroupPath: record.ShimCgroupPath,
	}, nil
}

// resolveCPUSlotsPerCore reads AIRA-283's CPU-slots-per-core ratio for THIS
// daemon process from the durable install-mode record.
//
// It is its OWN, unconditional read, deliberately NOT part of
// resolveDaemonConfineMode (plan E1): that function returns early whenever
// AIRA_DAEMON_CONFINE_MODE is set, and spawnShimDaemon ALWAYS sets it, so a
// ratio read there would leave the feature inert in exactly the ci-shim case
// that asked for it.
//
// An absent or unreadable record is the default. A recorded value outside
// 1..64, or not an integer at all, is ALSO the default, with one log line; it is
// never allowed to wedge admission (R < 1 would make every request
// E_ADMIT_TOO_LARGE), and the record itself is left untouched.
func resolveCPUSlotsPerCore(paths Paths) int {
	record, ok := runner.ReadInstallModeRecord(runner.InstallModePathFor(paths.StateHome))
	if !ok {
		return runner.DefaultCPUSlotsPerCore
	}
	ratio, problem := record.EffectiveCPUSlotsPerCore()
	if problem != "" {
		log.Printf("aira daemon: %s; using the default of %d CPU slots per core (fix it with `aira install --cpu-slots-per-core=R`)",
			problem, ratio)
	}
	return ratio
}

func shimBudgetFromEnv() (shimBudget, error) {
	raw := strings.TrimSpace(os.Getenv("AIRA_DAEMON_SHIM_BUDGET_BYTES"))
	bytes, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || bytes <= 0 {
		return shimBudget{}, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_SHIM_BUDGET_BYTES must be a positive byte count")
	}
	source := strings.TrimSpace(os.Getenv("AIRA_DAEMON_SHIM_BUDGET_SOURCE"))
	if !runner.ValidShimBudgetSource(source) {
		return shimBudget{}, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_SHIM_BUDGET_SOURCE must be %s, %s, or %s",
			runner.ShimBudgetSourceDeclared, runner.ShimBudgetSourceCgroupMemoryMax, runner.ShimBudgetSourceMemTotal)
	}
	return shimBudget{
		Bytes: bytes, Source: source,
		CgroupPath: strings.TrimSpace(os.Getenv("AIRA_DAEMON_SHIM_CGROUP_PATH")),
	}, nil
}
