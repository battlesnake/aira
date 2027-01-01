//go:build linux

package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type confineScanDeps struct {
	now       func() time.Time
	readField func(*linuxScope, string, int64) ([]byte, error)
	waitEmpty func(context.Context, Scope, time.Duration) error
	// readCmdline is the AIRA-135 seam for the supervisor's own argv. Nil falls
	// back to the real /proc reader, so an existing caller that builds this struct
	// field-by-field keeps the production behaviour rather than silently losing
	// the field.
	readCmdline func(pid int) ([]byte, error)
	// readCwd is the seam for the supervisor's working directory (AIRA-276),
	// with readCmdline's nil-falls-back-to-/proc contract.
	readCwd func(pid int) (string, error)
	// readEnviron and tmuxNames are the AIRA-277 seams for the launching tmux
	// window; nil falls back to /proc and the tmux binary respectively.
	readEnviron func(pid int) ([]byte, error)
	tmuxNames   func(ctx context.Context, socket string) (map[string]string, error)
	// supervisorLive is the AIRA-183 seam for the supervisor-liveness reading,
	// tri-state: alive, dead, or unestablished. Nil falls back to the real
	// kill(pid, 0) probe on exactly the same reasoning as readCmdline above.
	supervisorLive func(pid int) *bool
	// afterReapEmptyProof is a test seam for the phase-one/phase-two race.
	afterReapEmptyProof func()
}

const confineReapMaxDepth = 32

// confineReapOpenat is a seam for the O_NOFOLLOW flag unit test. Production
// always uses unix.Openat.
var confineReapOpenat = unix.Openat

func defaultConfineScanDeps() confineScanDeps {
	return confineScanDeps{now: time.Now, readField: readConfineScopeField, waitEmpty: waitEmpty, readCmdline: readProcCmdline, readCwd: readProcCwd, readEnviron: readProcEnviron, tmuxNames: tmuxWindowNames, supervisorLive: probeSupervisorLive}
}

func ResolveConfineManagementSlice(slice string) (string, string, error) {
	return resolveConfineManagementSlice(slice, fillConfineDeps(confineDeps{}))
}

// resolveConfineManagementSlice is ResolveConfineManagementSlice over injected
// deps. Every way the slice can be unusable is E_CONFINE_UNAVAILABLE, the default
// slice's as well as an explicit one's (AIRA-322): the raw default-slice error was
// reported by the daemon as E_INTERNAL, which callers that tolerate an unavailable
// slice read as a product failure.
func resolveConfineManagementSlice(slice string, deps confineDeps) (string, string, error) {
	explicit := ResolveConfineSlice(slice)
	if explicit == "" {
		name, path, err := resolveDefaultConfineSlice(deps)
		if err != nil {
			return name, "", confineUnavailable(name, err)
		}
		return name, path, nil
	}
	path, ok, reason := deps.resolveSlicePath(explicit)
	if !ok {
		if reason == "" {
			reason = "slice-not-found"
		}
		return explicit, "", confineUnavailable(explicit, errors.New(reason))
	}
	return explicit, path, nil
}

func readConfineScopeField(scope *linuxScope, name string, limit int64) ([]byte, error) {
	file, err := scope.openFile(name, unix.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, limit))
}

// readProcCmdline is AIRA-135's live argv read, shaped exactly like
// readConfineScopeField above: an open that may simply fail (the process exited,
// or /proc is not visible from here), and a BOUNDED read. The bound is one byte
// past ConfineCommandWireLimit so the parser can tell a cmdline that merely
// filled the budget from one that overran it and must be marked elided.
func readProcCmdline(pid int) ([]byte, error) {
	if pid <= 0 {
		return nil, errors.New("no supervisor pid")
	}
	file, err := os.Open("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, ConfineCommandWireLimit+1))
}

// readProcCwd is AIRA-276's live working-directory read: the target of the
// /proc/<pid>/cwd link. An error (the process exited, or the link is unreadable
// from here) is the caller's "unevaluated", never an empty directory.
func readProcCwd(pid int) (string, error) {
	if pid <= 0 {
		return "", errors.New("no supervisor pid")
	}
	return os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
}

// confineCPUStatReadLimit bounds every cpu.stat read. cpu.stat is at most a
// dozen short key/value lines, so this is generous by two orders of magnitude
// and exists for the same availability reason every other bounded read here
// does: the file belongs to the kernel, not to us, and an unbounded ReadAll of
// one per scope is a shape this reply must not be able to grow into.
const confineCPUStatReadLimit = 4096

// readConfineCPUFrame samples the ROOT cgroup's and the SLICE's cumulative CPU
// counters as one timestamped pair (AIRA-137).
//
// The root cgroup is the cgroup2 mount itself, resolved through the SAME
// UnifiedCgroupMount() every other cgroup path in this package resolves through — not
// a hard-coded /sys/fs/cgroup, which is right on this box and wrong in a
// container or on a host that mounted the hierarchy elsewhere.
//
// Nothing here is fatal. Each side carries its own Known bit, an unresolvable
// mount leaves the system side unknown while the slice side still reports, and a
// frame with no established sample instant simply yields no rate downstream. The
// one thing it never does is publish a zero as a reading.
func readConfineCPUFrame(slicePath string) ConfineCPUFrame {
	return readConfineCPUFrameWith(slicePath, confineCPUPressurePath)
}

// readConfineCPUFrameWith is readConfineCPUFrame with the PSI file named, so a
// test can reach the pressure read (AIRA-370).
func readConfineCPUFrameWith(slicePath, pressurePath string) ConfineCPUFrame {
	// Stamped BEFORE the reads and shared by both. The two ReadFiles are
	// microseconds apart against a refresh interval measured in seconds, so the
	// skew they introduce into a Δusec/Δwall rate is far below the width of one
	// terminal column; a per-read timestamp would be a precision this display
	// cannot show and the counters themselves (kernel accounting, updated on
	// scheduler ticks) do not have.
	frame := ConfineCPUFrame{SampleUnixNano: time.Now().UnixNano()}
	if mount, err := UnifiedCgroupMount(); err == nil {
		if value := readCgroupCPUUsageUsec(filepath.Join(mount, "cpu.stat")); value != nil {
			frame.SystemUsageUsec, frame.SystemKnown = *value, true
		}
	}
	if slicePath != "" {
		if value := readCgroupCPUUsageUsec(filepath.Join(slicePath, "cpu.stat")); value != nil {
			frame.SliceUsageUsec, frame.SliceKnown = *value, true
		}
	}
	// AIRA-370. The machine's CPU load beside the counters: PSI `some avg10`.
	// Unreadable (no PSI, an old kernel) leaves it unknown, never 0.
	if data, err := readBoundedFile(pressurePath, confineCPUStatReadLimit); err == nil {
		frame.PressureSomeAvg10, frame.PressureKnown = parseCPUPressureSome(data)
	}
	return frame
}

// confineCPUPressurePath is the host's CPU pressure file (AIRA-370).
const confineCPUPressurePath = "/proc/pressure/cpu"

func readBoundedFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, limit))
}

func readCgroupCPUUsageUsec(path string) *int64 {
	data, err := readBoundedFile(path, confineCPUStatReadLimit)
	if err != nil {
		return nil
	}
	return parseCPUUsageUsec(data)
}

func listConfines(ctx context.Context, slicePath string, registry []ConfineRegistryEntry) (ConfineListResult, error) {
	return listConfinesWithDeps(ctx, slicePath, registry, defaultConfineScanDeps())
}

func listConfinesWithDeps(ctx context.Context, slicePath string, registry []ConfineRegistryEntry, deps confineScanDeps) (ConfineListResult, error) {
	if err := ctx.Err(); err != nil {
		return ConfineListResult{}, err
	}
	entries, err := os.ReadDir(slicePath)
	if err != nil {
		return ConfineListResult{Verdict: "unevaluated", Reason: err.Error(), Scopes: []ConfineRecord{}}, nil
	}
	panes := newConfinePaneSets()
	supervisorLive := deps.supervisorLive
	if supervisorLive == nil {
		supervisorLive = probeSupervisorLive
	}
	// AIRA-183. The daemon's own live admit-lease set, as a lookup. It is used
	// for ONE thing here, and deliberately only for that: to VETO an "orphaned"
	// reading, never to assert a live one. A granted lease can outlive its holder
	// (that is why the AIRA-49 stale-lease sweep exists at all), so its presence
	// is not proof the supervisor is alive — but a supervisor that probes dead
	// while its lease is still held is exactly what a PID-namespace-local
	// supervisor PID looks like from outside the namespace, and the orphan reaper
	// already refuses to reap on that disagreement. The listing refuses to name
	// it, on the same grounds.
	leased := make(map[string]struct{}, len(registry))
	for _, entry := range registry {
		leased[entry.ScopeID] = struct{}{}
	}
	byID := make(map[string]ConfineRecord)
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() || !strings.HasPrefix(entry.Name(), ".aira-CONFINE-") {
			continue
		}
		scopeID := strings.TrimPrefix(entry.Name(), ".aira-")
		name, pid, stamp, owner, ok := parseConfineScopeID(scopeID)
		if !ok {
			continue
		}
		// Owner comes from the scope DIRECTORY NAME, so it survives a daemon
		// restart (AIRA-52). Absent means genuinely unowned, never "we forgot".
		if owner == "" {
			owner = ConfineUnknownOwner
		}
		record := ConfineRecord{Name: name, Owner: owner, ScopeID: scopeID, SupervisorPID: &pid, Worker: IsAitestWorkerScopeName(name)}
		// AIRA-135 / AIRA-276 / AIRA-277. The supervisor's argv, working directory
		// and launching tmux window, read live from /proc. Read HERE, before the
		// scope-directory open, because the readings are independent: a scope whose
		// directory has become unopenable can still have a live, readable
		// supervisor, and vice versa. Shared with the queued-row builder
		// (readConfineSupervisorFacets), which reads the same facets for a job that
		// has no scope yet.
		readConfineSupervisorFacets(&record, scopeID, pid, deps, panes)
		// AIRA-183. Whether the SUPERVISOR still exists, read beside its argv from
		// the same PID and, like it, independently of whether the scope directory
		// can be opened at all.
		if state := supervisorLive(pid); state != nil {
			if _, held := leased[scopeID]; held && !*state {
				record.UnevaluatedFields = append(record.UnevaluatedFields, "supervisor_live")
			} else {
				record.SupervisorLive = state
			}
		} else {
			record.UnevaluatedFields = append(record.UnevaluatedFields, "supervisor_live")
		}
		if age := deps.now().Sub(time.Unix(0, stamp)); age >= 0 {
			seconds := int64(age / time.Second)
			record.AgeSeconds = &seconds
		} else {
			record.UnevaluatedFields = append(record.UnevaluatedFields, "age")
		}
		path := filepath.Join(slicePath, entry.Name())
		fd, openErr := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if openErr != nil {
			record.UnevaluatedFields = append(record.UnevaluatedFields, "populated", "rss", "peak", "subtree_populated", "cap", "cpu")
			byID[scopeID] = record
			continue
		}
		scope := &linuxScope{path: path, fd: os.NewFile(uintptr(fd), entry.Name())}
		members, memberErr := scope.Members()
		if memberErr == nil {
			count := len(members)
			record.Populated = &count
		} else {
			record.UnevaluatedFields = append(record.UnevaluatedFields, "populated")
		}
		// AIRA-101. SUBTREE-aware liveness, from the same cgroup.events source
		// killConfine already trusts for exactly this reason: Members() above reads
		// LEAF cgroup.procs, so a job whose processes live in child cgroups it
		// created — a podman --cgroups=split container, or any nested-cgroup
		// workload — reads leaf-empty while fully busy.
		// Left nil (never false) when it cannot be established, so an unreadable
		// scope is never mistaken for an empty one.
		if events, eventsErr := scope.openFile("cgroup.events", unix.O_RDONLY); eventsErr == nil {
			scope.events = events
			if empty, emptyErr := scope.Empty(); emptyErr == nil {
				populated := !empty
				record.SubtreePopulated = &populated
			} else {
				record.UnevaluatedFields = append(record.UnevaluatedFields, "subtree_populated")
			}
			_ = events.Close()
			scope.events = nil
		} else {
			record.UnevaluatedFields = append(record.UnevaluatedFields, "subtree_populated")
		}
		if data, readErr := deps.readField(scope, "memory.current", 64); readErr == nil {
			if value, parseErr := parseConfineInt(data); parseErr == nil {
				record.RSSBytes = &value
			} else {
				record.UnevaluatedFields = append(record.UnevaluatedFields, "rss")
			}
		} else {
			record.UnevaluatedFields = append(record.UnevaluatedFields, "rss")
		}
		// AIRA-241. memory.peak, read live through the SAME seam as
		// memory.current above, from the same already-open scope directory. A
		// kernel too old to publish it, or any other read/parse failure, leaves
		// PeakRSS nil and names "peak" unevaluated -- never a fallback to
		// RSSBytes and never a fabricated 0.
		if data, readErr := deps.readField(scope, "memory.peak", 64); readErr == nil {
			if value, parseErr := parseConfineInt(data); parseErr == nil {
				record.PeakRSS = &value
			} else {
				record.UnevaluatedFields = append(record.UnevaluatedFields, "peak")
			}
		} else {
			record.UnevaluatedFields = append(record.UnevaluatedFields, "peak")
		}
		// AIRA-137. The scope's cumulative CPU counter, read live from the SAME
		// already-open scope directory and through the SAME seam as memory.current
		// above. cpu.stat is a multi-line key/value file (usage/user/system/nice,
		// plus throttling keys on a cgroup with cpu.max set), so it takes a wider
		// bound than the single-integer memory files beside it — still bounded,
		// because the read is of a kernel file this process does not control.
		if data, readErr := deps.readField(scope, "cpu.stat", confineCPUStatReadLimit); readErr == nil {
			if value := parseCPUUsageUsec(data); value != nil {
				record.CPUUsageUsec = value
			} else {
				record.UnevaluatedFields = append(record.UnevaluatedFields, "cpu")
			}
		} else {
			record.UnevaluatedFields = append(record.UnevaluatedFields, "cpu")
		}
		if data, readErr := deps.readField(scope, "memory.max", 64); readErr == nil {
			value := strings.TrimSpace(string(data))
			if value == "max" {
				record.Cap = &value
			} else if parsed, parseErr := strconv.ParseInt(value, 10, 64); parseErr == nil && parsed >= 0 {
				value = strconv.FormatInt(parsed, 10)
				record.Cap = &value
			} else {
				record.UnevaluatedFields = append(record.UnevaluatedFields, "cap")
			}
		} else {
			record.UnevaluatedFields = append(record.UnevaluatedFields, "cap")
		}
		_ = scope.fd.Close()
		byID[scopeID] = record
	}
	resolveConfinePanes(ctx, byID, panes.refs, panes.none, panes.unknown, deps.tmuxNames)
	mergeConfineRegistry(byID, registry)
	result := ConfineListResult{Verdict: "pass", Scopes: make([]ConfineRecord, 0, len(byID))}
	for _, record := range byID {
		result.Scopes = append(result.Scopes, record)
	}
	sort.Slice(result.Scopes, func(i, j int) bool { return result.Scopes[i].ScopeID < result.Scopes[j].ScopeID })
	return result, nil
}

// confinePaneSets collects, per scope id, what the environ read established about
// the launching tmux pane; resolveConfinePanes turns it into labels once per tmux
// server after the scan loop.
type confinePaneSets struct {
	refs    map[string]confineTmuxRef
	none    map[string]bool
	unknown map[string]bool
}

func newConfinePaneSets() confinePaneSets {
	return confinePaneSets{refs: make(map[string]confineTmuxRef), none: make(map[string]bool), unknown: make(map[string]bool)}
}

// readConfineSupervisorFacets reads the three live facets that belong to a
// confine SUPERVISOR process rather than to its cgroup scope: the wrapped command
// (AIRA-135), the launch directory (AIRA-276) and, via its environment, the
// launching tmux window (AIRA-277). It is the ONE place those reads and their
// "unevaluated rather than fabricated" rules live, shared by the live scan and the
// queued-row builder so the two cannot drift.
//
// A nil seam falls back to the real /proc reader. Each unreadable facet is named
// in UnevaluatedFields; the pane is recorded in panes and named only once
// resolveConfinePanes has tried to resolve it.
func readConfineSupervisorFacets(record *ConfineRecord, scopeID string, pid int, deps confineScanDeps, panes confinePaneSets) {
	readCmdline := deps.readCmdline
	if readCmdline == nil {
		readCmdline = readProcCmdline
	}
	readCwd := deps.readCwd
	if readCwd == nil {
		readCwd = readProcCwd
	}
	readEnviron := deps.readEnviron
	if readEnviron == nil {
		readEnviron = readProcEnviron
	}
	if data, cmdErr := readCmdline(pid); cmdErr == nil {
		if text, ok := confineCommandFromCmdline(data); ok {
			record.Command = &text
		} else {
			record.UnevaluatedFields = append(record.UnevaluatedFields, "command")
		}
	} else {
		record.UnevaluatedFields = append(record.UnevaluatedFields, "command")
	}
	if dir, cwdErr := readCwd(pid); cwdErr == nil && dir != "" {
		record.Cwd = &dir
	} else {
		record.UnevaluatedFields = append(record.UnevaluatedFields, "cwd")
	}
	// Only the two tmux variables are kept; resolving them to a name happens once
	// per server after the loop.
	if environ, envErr := readEnviron(pid); envErr != nil {
		panes.unknown[scopeID] = true
	} else {
		switch ref, state := parseConfineTmuxRef(environ); state {
		case paneInTmux:
			panes.refs[scopeID] = ref
		case paneNotInTmux:
			panes.none[scopeID] = true
		default:
			panes.unknown[scopeID] = true
		}
	}
}

func listQueuedConfines(ctx context.Context, entries []ConfineQueuedEntry) []ConfineRecord {
	return listQueuedConfinesWithDeps(ctx, entries, defaultConfineScanDeps())
}

// listQueuedConfinesWithDeps reads each queued job's supervisor facets through the
// SAME helper and seams the live scan uses (AIRA-308), so a queued row's command,
// cwd and pane carry exactly a live row's trust level and honesty rules. There is
// no scope directory, so none of the cgroup reads happen.
//
// entries carry no repeated scope id: they come from one slice queue, and
// enqueueAdmitInternal refuses a second queued (or rejected) waiter for a scope id
// it already holds (leaseByScopeIDLocked), so no dedupe is done here.
func listQueuedConfinesWithDeps(ctx context.Context, entries []ConfineQueuedEntry, deps confineScanDeps) []ConfineRecord {
	now := time.Now
	if deps.now != nil {
		now = deps.now
	}
	panes := newConfinePaneSets()
	byID := make(map[string]ConfineRecord, len(entries))
	order := make([]string, 0, len(entries))
	for _, entry := range entries {
		record, pid, ok := queuedConfineRecord(entry, now())
		if !ok {
			continue
		}
		readConfineSupervisorFacets(&record, entry.ScopeID, pid, deps, panes)
		byID[entry.ScopeID] = record
		order = append(order, entry.ScopeID)
	}
	resolveConfinePanes(ctx, byID, panes.refs, panes.none, panes.unknown, deps.tmuxNames)
	var rows []ConfineRecord
	for _, scopeID := range order {
		rows = append(rows, byID[scopeID])
	}
	return rows
}

func ReapOrphanedConfineScopes(ctx context.Context, slicePath string, grace time.Duration, supervisorDead func(pid int) bool, hasLiveLease func(scopeID string) bool) (ConfineReapResult, error) {
	return reapOrphanedConfineScopesWithDeps(ctx, slicePath, grace, supervisorDead, hasLiveLease, defaultConfineScanDeps())
}

func reapOrphanedConfineScopesWithDeps(ctx context.Context, slicePath string, grace time.Duration, supervisorDead func(pid int) bool, hasLiveLease func(scopeID string) bool, deps confineScanDeps) (ConfineReapResult, error) {
	listed, err := listConfinesWithDeps(ctx, slicePath, nil, withoutPaneLookup(deps))
	if err != nil {
		return ConfineReapResult{}, err
	}
	if listed.Verdict == "unevaluated" {
		return ConfineReapResult{Verdict: "unevaluated", Reason: listed.Reason, Reaped: []string{}}, nil
	}
	if supervisorDead == nil {
		supervisorDead = pidIsDead
	}
	candidates := orphanedConfineScopeCandidates(listed.Scopes, grace, supervisorDead, hasLiveLease)
	result := ConfineReapResult{Verdict: "pass", Reaped: []string{}}
	parentFD, err := unix.Open(slicePath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return result, fmt.Errorf("open confine slice for orphan reap: %w", err)
	}
	defer unix.Close(parentFD)
	for _, record := range candidates {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if !validConfineScopeID(record.ScopeID) {
			result.Skipped++
			continue
		}
		childName := ".aira-" + record.ScopeID
		reaped, reapErr := reapEmptyConfineScopeTree(parentFD, childName, deps.afterReapEmptyProof)
		if reapErr != nil || !reaped {
			result.Skipped++
			continue
		}
		result.Reaped = append(result.Reaped, record.ScopeID)
	}
	return result, nil
}

// ReapScopeIfEmpty attempts to physically remove ONE named scope's
// directory tree via the exact fd-anchored, kernel-enforced removal every
// other reap path in this file uses (reapEmptyConfineScopeTree). Success
// is authoritative, fresh, subtree-aware, TOCTOU-immune proof the scope
// was genuinely, fully empty at removal time -- the kernel itself refuses
// Unlinkat(AT_REMOVEDIR) on anything non-empty, anywhere in the subtree,
// even if it was proven empty a moment earlier (see
// TestReapScopeIfEmptyDoesNotRemoveAScopeRepopulatedAfterTheEmptyProof).
// Failure means "not empty (yet)"; callers must never treat it as an
// error to escalate, only as "try again later, if at all."
//
// This proves ONLY that the scope was empty at removal time -- it does
// NOT prove the scope's owner will never populate it later (a scope can
// be genuinely, temporarily empty mid-launch, before its process is
// placed into it). Callers making an irreversible decision (releasing an
// admission lease, e.g.) from a successful reap MUST additionally gate on
// an age signal immune to queueing/launch delay -- see AIRA-49's
// admitWaiter.grantedAt for why enqueue time and directory-mtime-derived
// age were both found unsafe for this across three review rounds.
func ReapScopeIfEmpty(slicePath, scopeID string, afterEmptyProof func()) (bool, error) {
	if !validConfineScopeID(scopeID) {
		return false, fmt.Errorf("invalid scope id")
	}
	parentFD, err := unix.Open(slicePath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return false, fmt.Errorf("open confine slice: %w", err)
	}
	defer unix.Close(parentFD)
	return reapEmptyConfineScopeTree(parentFD, ".aira-"+scopeID, afterEmptyProof)
}

// confineScopeGone reports the errno family that means "this worker scope is already
// gone" — the supervisor's own _forget_worker_scope (which itself swallows
// FileNotFoundError, supervisor.py) may have rmdir'd it, or the kernel removed a
// killed-empty cgroup out from under a held fd (Pread → ENODEV). Every such error is
// SUCCESS for the daemon's teardown, not a fault to escalate.
func confineScopeGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENODEV)
}

// KillAndRemoveWorkerScope is the daemon's peer-EOF teardown for ONE aitest worker's
// SIBLING scope (S2a §16b): cgroup.kill stops the worker process and any test
// subprocess subtree-recursively, then the emptied directory is removed via the same
// fd-anchored, kernel-enforced reaper the orphan sweep uses (ReapScopeIfEmpty).
//
// This exists because cgroup.kill is subtree-recursive only WITHIN one subtree: with
// workers now siblings under the slice (not nested under the outer scope), a
// supervisor kill / Ctrl-C / the parent's own oom.group reaches the relays but leaves
// the worker PROCESSES running in their sibling scopes while relay-EOF has already
// freed the ledger lease. So the daemon must kill the worker on that relay's peer-EOF.
//
// Fully ENOENT/ENODEV-tolerant: the supervisor's own _forget_worker_scope may have
// removed the scope first (a benign race, both sides swallow it), so a scope already
// gone is SUCCESS. A release is idempotent and a kill is NOT, so the caller fires this
// only when the anchored ledger release actually discharged (§16.2 P1-B); this
// function does not re-establish that gate.
func KillAndRemoveWorkerScope(ctx context.Context, slicePath, scopeID string, timeout time.Duration) error {
	if !validConfineScopeID(scopeID) {
		return fmt.Errorf("invalid worker scope id %q", scopeID)
	}
	parentFD, err := unix.Open(slicePath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		if confineScopeGone(err) {
			return nil
		}
		return fmt.Errorf("open confine slice: %w", err)
	}
	childName := ".aira-" + scopeID
	fd, err := unix.Openat(parentFD, childName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	_ = unix.Close(parentFD)
	if err != nil {
		if confineScopeGone(err) {
			return nil // the supervisor's own rmdir won the race
		}
		return fmt.Errorf("open worker scope %s: %w", scopeID, err)
	}
	scope := &linuxScope{path: filepath.Join(slicePath, childName), fd: os.NewFile(uintptr(fd), childName)}
	defer scope.fd.Close()
	// Hold the cgroup.events fd ACROSS the kill so waitEmpty's removed-means-empty
	// inference works on a concurrently-rmdir'd scope (Pread on the held fd → ENODEV →
	// empty), the channel killConfine uses. Failing to open it (already gone) is fine:
	// Empty() falls back to a per-poll open whose ENOENT waitEmpty surfaces, tolerated.
	if events, eerr := scope.openFile("cgroup.events", unix.O_RDONLY); eerr == nil {
		scope.events = events
		defer scope.events.Close()
	}
	scope.removedMeansEmpty = true
	if err := scope.Kill(); err != nil && !confineScopeGone(err) {
		return fmt.Errorf("cgroup.kill worker scope %s: %w", scopeID, err)
	}
	// Wait for the kernel to reap the killed processes so the rmdir does not EBUSY.
	if err := waitEmpty(ctx, scope, timeout); err != nil && !confineScopeGone(err) {
		return fmt.Errorf("worker scope %s did not drain after kill: %w", scopeID, err)
	}
	if _, err := ReapScopeIfEmpty(slicePath, scopeID, nil); err != nil && !confineScopeGone(err) {
		return fmt.Errorf("remove worker scope %s: %w", scopeID, err)
	}
	return nil
}

type confineReapTree struct {
	name     string
	dir      *os.File
	children []*confineReapTree
}

// reapEmptyConfineScopeTree performs the two reaper phases for one candidate.
// Its tree walk never rebuilds a child path: every Openat and Unlinkat is
// anchored to the parent cgroup's already-open O_NOFOLLOW directory fd.
func reapEmptyConfineScopeTree(parentFD int, childName string, afterEmptyProof func()) (bool, error) {
	root, err := openConfineReapDirectory(parentFD, childName)
	if err != nil {
		return false, err
	}
	empty, err := (&linuxScope{fd: root}).Empty()
	if err != nil || !empty {
		_ = root.Close()
		return false, err
	}
	if afterEmptyProof != nil {
		afterEmptyProof()
	}
	tree, err := readConfineReapTree(root, childName, 0)
	if err != nil {
		return false, err // readConfineReapTree closed every owned fd.
	}
	defer tree.close()
	if err := removeConfineReapTree(parentFD, tree); err != nil {
		return false, err
	}
	return true, nil
}

func openConfineReapDirectory(parentFD int, name string) (*os.File, error) {
	fd, err := confineReapOpenat(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	if file == nil {
		_ = unix.Close(fd)
		return nil, errors.New("open confine reap directory")
	}
	return file, nil
}

// readConfineReapTree builds the complete post-order plan before the first
// Unlinkat. An unreadable or unexpectedly deep subtree is therefore skipped as
// a whole scope without stripping any empty sibling beforehand.
func readConfineReapTree(dir *os.File, name string, depth int) (*confineReapTree, error) {
	tree := &confineReapTree{name: name, dir: dir}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		tree.close()
		return nil, err
	}
	for _, entry := range entries {
		// A cgroup directory contains many regular interface files. Directories
		// are the only child cgroups; a symlink is never followed.
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		if depth >= confineReapMaxDepth {
			tree.close()
			return nil, errors.New("confine reap subtree exceeds maximum depth")
		}
		child, err := openConfineReapDirectory(int(dir.Fd()), entry.Name())
		if err != nil {
			tree.close()
			return nil, err
		}
		childTree, err := readConfineReapTree(child, entry.Name(), depth+1)
		if err != nil {
			tree.close()
			return nil, err
		}
		tree.children = append(tree.children, childTree)
	}
	return tree, nil
}

func (tree *confineReapTree) close() {
	for _, child := range tree.children {
		child.close()
	}
	_ = tree.dir.Close()
}

func removeConfineReapTree(parentFD int, tree *confineReapTree) error {
	for _, child := range tree.children {
		if err := removeConfineReapTree(int(tree.dir.Fd()), child); err != nil {
			return err
		}
	}
	return unix.Unlinkat(parentFD, tree.name, unix.AT_REMOVEDIR)
}

// probeSupervisorLive answers "does the process that launched this scope still
// exist" from the same kill(pid, 0) signal pidIsDead below uses for the orphan
// reaper — but as a TRI-STATE, because the listing renders its answer to an
// operator who may act on it (AIRA-183).
//
// A non-positive PID is not probed at all: kill(0, 0) signals the caller's own
// PROCESS GROUP, which would answer "alive" about something that is not the
// supervisor, and a negative PID addresses a group too.
func probeSupervisorLive(pid int) *bool {
	if pid <= 0 {
		return nil
	}
	return supervisorLiveFromSignalError(unix.Kill(pid, 0))
}

// supervisorLiveFromSignalError is the whole decision, separated from the
// syscall so it can be tested exhaustively rather than against whichever PIDs a
// test host happens to have.
//
//   - no error: the PID exists and is signallable — alive.
//   - EPERM: the PID exists and belongs to someone else — still alive. A PID the
//     caller may not signal is a PID that is taken.
//   - ESRCH: no process holds this PID — dead. This is the ONLY reading that can
//     produce an orphaned row, and it is the one an operator acts on.
//   - anything else (EINVAL, or an error class this kernel invents later):
//     unestablished. Never dead by default.
func supervisorLiveFromSignalError(err error) *bool {
	live := true
	switch {
	case err == nil, errors.Is(err, unix.EPERM):
		return &live
	case errors.Is(err, unix.ESRCH):
		live = false
		return &live
	default:
		return nil
	}
}

func pidIsDead(pid int) bool {
	return errors.Is(unix.Kill(pid, 0), unix.ESRCH)
}

func parseConfineInt(data []byte) (int64, error) {
	text := strings.TrimSpace(string(data))
	if text == "" || len(strings.Fields(text)) != 1 {
		return 0, errors.New("not one integer")
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil || value < 0 {
		return 0, errors.New("invalid non-negative integer")
	}
	return value, nil
}

func killConfine(ctx context.Context, slicePath, selector, callerOwner string, steal bool, registry []ConfineRegistryEntry, timeout time.Duration) (ConfineKillResult, error) {
	return killConfineWithDeps(ctx, slicePath, selector, callerOwner, steal, registry, timeout, defaultConfineScanDeps())
}

func killConfineWithDeps(ctx context.Context, slicePath, selector, callerOwner string, steal bool, registry []ConfineRegistryEntry, timeout time.Duration, deps confineScanDeps) (ConfineKillResult, error) {
	listed, err := listConfinesWithDeps(ctx, slicePath, registry, withoutPaneLookup(deps))
	if err != nil {
		return ConfineKillResult{}, err
	}
	if listed.Verdict == "unevaluated" {
		return ConfineKillResult{}, fmt.Errorf("%s: confine slice discovery is unevaluated: %s", CodeConfineKillUnconfirmed, listed.Reason)
	}
	selector = strings.TrimSpace(selector)
	var matches []ConfineRecord
	for _, record := range listed.Scopes {
		// An explicit scope-id always matches — the ONLY way to select a worker row
		// (S2a Task 10 Step 1).
		if selector == record.ScopeID {
			matches = append(matches, record)
			continue
		}
		// A worker scope embeds its PARENT supervisor's pid and a non-unique
		// aitest-w<seq> name, so a job's sibling workers all match `<supervisor-pid>`
		// and two suites both mint `aitest-w1`. Filtering worker rows out of the
		// pid/name selector keeps `--kill <supervisor-pid>` resolving to the parent
		// (unambiguous) while a worker stays reachable by its explicit scope-id above.
		if IsAitestWorkerScopeName(record.Name) {
			continue
		}
		pid := ""
		if record.SupervisorPID != nil {
			pid = strconv.Itoa(*record.SupervisorPID)
		}
		if selector == record.Name || selector == pid {
			matches = append(matches, record)
		}
	}
	if len(matches) == 0 {
		return ConfineKillResult{}, fmt.Errorf("%s: selector %q matched no confine scope", CodeConfineNotFound, selector)
	}
	if len(matches) > 1 {
		ids := make([]string, len(matches))
		for i := range matches {
			ids[i] = matches[i].ScopeID
		}
		sort.Strings(ids)
		return ConfineKillResult{}, fmt.Errorf("E_SELECTOR_AMBIGUOUS: selector %q matched %s", selector, strings.Join(ids, ", "))
	}
	record := matches[0]
	// Ownership comes from the scope id decoded a few lines above, not from a
	// daemon-memory lookup (AIRA-52): the id is on disk, so it is as fresh as the
	// scope itself and, unlike the waiter list, it survives a daemon restart.
	//
	// Both sides must be ATTESTED for the guard to open. An inferred owner
	// (AIRA-23, '@'-prefixed) reads as unattested on purpose: two sessions in one
	// directory infer the same value, so honouring it would let either kill the
	// other's job without --steal — the exact weakening AIRA-23 forbids. It is
	// published for --list's benefit, not the guard's.
	owner := strings.TrimSpace(record.Owner)
	if owner == "" {
		owner = ConfineUnknownOwner
	}
	if err := CheckConfineOwner(record.ScopeID, owner, callerOwner, steal); err != nil {
		return ConfineKillResult{}, err
	}
	if !validConfineScopeID(record.ScopeID) {
		return ConfineKillResult{}, fmt.Errorf("%s: invalid resolved scope id", CodeConfineNotFound)
	}
	parentFD, err := unix.Open(slicePath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOENT) {
			return ConfineKillResult{}, fmt.Errorf("%s: confine slice disappeared: %w", CodeConfineNotFound, err)
		}
		return ConfineKillResult{}, fmt.Errorf("%s: open slice: %w", CodeConfineKillUnconfirmed, err)
	}
	defer unix.Close(parentFD)
	childName := ".aira-" + record.ScopeID
	fd, err := unix.Openat(parentFD, childName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOENT) {
			return ConfineKillResult{}, fmt.Errorf("%s: scope %s is mid-launch or already gone; retry", CodeConfineNotFound, record.ScopeID)
		}
		return ConfineKillResult{}, fmt.Errorf("%s: open scope %s: %w", CodeConfineKillUnconfirmed, record.ScopeID, err)
	}
	scope := &linuxScope{path: filepath.Join(slicePath, childName), fd: os.NewFile(uintptr(fd), childName)}
	defer scope.fd.Close()
	// Observe population SUBTREE-aware via cgroup.events `populated`, the same
	// source the empty-confirmation uses (cgroup_linux.go Empty). Leaf-only
	// cgroup.procs would miss a workload that migrated into a child cgroup it
	// created inside its own scope, reporting a running job as not-launched and
	// leaving it uncancellable; cgroup.kill is itself recursive, so the whole
	// subtree is the correct unit for both the gate and the confirmation.
	scope.events, err = scope.openFile("cgroup.events", unix.O_RDONLY)
	if err != nil {
		return ConfineKillResult{}, fmt.Errorf("%s: scope %s confirmation channel unavailable: %w", CodeConfineKillUnconfirmed, record.ScopeID, err)
	}
	defer scope.events.Close()
	empty, err := scope.Empty()
	if err != nil {
		return ConfineKillResult{}, fmt.Errorf("%s: scope %s population could not be established: %w", CodeConfineKillUnconfirmed, record.ScopeID, err)
	}
	if empty {
		// AIRA-339 (from AIRA-319): wording only, the decision is unchanged. An
		// empty scope whose supervisor is established DEAD will not fill again, so
		// "retry" would send the operator after nothing. It does NOT establish that
		// the job ended: a workload that migrated out of the scope can outlive its
		// supervisor, so the reply claims only what the scope shows. No cleanup is
		// promised: the orphan reaper covers only the default slice and can be
		// disabled. Liveness the listing could not
		// establish (nil, including a dead probe vetoed by a held lease) keeps the
		// retry reply: unestablished is never read as dead.
		if record.SupervisorLive != nil && !*record.SupervisorLive {
			return ConfineKillResult{}, fmt.Errorf("%s: scope %s is empty and its supervisor is gone: nothing remains in this scope to kill", CodeConfineNotLaunched, record.ScopeID)
		}
		return ConfineKillResult{}, fmt.Errorf("%s: scope %s has nothing to kill yet; retry", CodeConfineNotLaunched, record.ScopeID)
	}
	// AIRA-339: once the cgroup.kill write succeeded, SIGKILL is already
	// delivered; an unconfirmed outcome after that says so rather than read as a
	// failed kill. The code and the decision are unchanged (never "killed",
	// nothing released). The result carries only the target's identity, for the
	// daemon's confirmed=false audit line. No elapsed time is claimed: waitEmpty
	// also returns at once on a read error, and early on cancellation.
	deliveredUnconfirmed := func(cause error) (ConfineKillResult, error) {
		target := ConfineKillResult{Phase: ConfineKillPhaseRunning, ScopeID: record.ScopeID, Name: record.Name, Owner: owner}
		return target, fmt.Errorf("%s: %w in scope %s (cgroup.kill succeeded), but the scope could not be confirmed empty (%w), so processes may still be exiting; check `aira confine --list`",
			CodeConfineKillUnconfirmed, ErrConfineKillDelivered, record.ScopeID, cause)
	}
	if err := scope.Kill(); err != nil {
		// A sync failure after a successful write still delivered the kill; it
		// returns at once exactly as before, only the wording differs.
		var syncErr cgroupKillSyncError
		if errors.As(err, &syncErr) {
			return deliveredUnconfirmed(err)
		}
		return ConfineKillResult{}, fmt.Errorf("%s: cgroup.kill for %s: %w", CodeConfineKillUnconfirmed, record.ScopeID, err)
	}
	scope.removedMeansEmpty = true
	if err := deps.waitEmpty(ctx, scope, timeout); err != nil {
		return deliveredUnconfirmed(err)
	}
	return ConfineKillResult{Status: ConfineKillStatusKilled, Phase: ConfineKillPhaseRunning, ScopeID: record.ScopeID, Name: record.Name, Owner: owner}, nil
}
