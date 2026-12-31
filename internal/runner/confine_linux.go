//go:build linux

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"aira/internal/pylib"

	"golang.org/x/sys/unix"
)

const (
	confineHandshakeSchema  = 1
	confineHandshakeMaxSize = 4096
	confineSetupFD          = 3
	confineReleaseFD        = 4
	confineNice             = 19
	confineIOPriorityClass  = 2 // best-effort / IOPRIO_CLASS_BE
	confineIOPriorityData   = 7 // Best-effort priority: 0 is highest, 7 is lowest.
	defaultCPUWeightStart   = int64(100)
	defaultCPUWeightFloor   = int64(10)
)

type confineDelegation struct {
	cpuWeight bool
}

// confineControllerOps keeps the cgroup controller files behind the smallest
// useful seam: delegation policy remains in ensureConfineDelegation, while its
// file protocol can be exercised without a privileged cgroup fixture.
type confineControllerOps struct {
	readFile  func(string) ([]byte, error)
	writeFile func(string, []byte) error
}

// cpuWeightStep is elapsed time from scope creation, rather than a delay from
// the preceding step. The default leaves a just-created scope at 100 and then
// decays it over the long-running contention window observed in AIRA-14.
type cpuWeightStep struct {
	After  time.Duration
	Weight int64
}

type cpuWeightConfig struct {
	Start int64
	Floor int64
	Steps []cpuWeightStep
	// ScheduleRejected is set when AIRA_CONFINE_CPUWEIGHT_SCHEDULE was non-empty
	// and did not parse. Steps are then the compiled default (never
	// inert-by-accident), and the trailer says so (AIRA-208).
	ScheduleRejected bool
}

// curve renders the schedule that is ARMED for the trailer, as
// START->FLOOR@WHEN[,schedule-rejected]. It is built from the post-clamp steps
// handed to the decay goroutine, so the last step's weight is the floor, and
// durations print as time.Duration does (the deadline facets' spelling). It
// states what was armed, not what was reached: later step writes are fail-open
// and unchecked.
func (c cpuWeightConfig) curve() string {
	if len(c.Steps) == 0 {
		// Unreachable from confineCPUWeightConfig (the default is non-empty and
		// a parsed schedule has at least one step); never panic on a zero value.
		return ""
	}
	last := c.Steps[len(c.Steps)-1]
	out := fmt.Sprintf("%d->%d@%s", c.Start, last.Weight, last.After)
	if c.ScheduleRejected {
		out += ",schedule-rejected"
	}
	return out
}

var defaultCPUWeightSteps = []cpuWeightStep{
	{After: 10 * time.Second, Weight: 100},
	{After: 30 * time.Second, Weight: 70},
	{After: time.Minute, Weight: 50},
	{After: 5 * time.Minute, Weight: 30},
	{After: 10 * time.Minute, Weight: 20},
	{After: 30 * time.Minute, Weight: 10},
}

type confineHandshake struct {
	Schema      int  `json:"schema"`
	OOMScoreAdj bool `json:"oom_score_adj"`
	Nice        bool `json:"nice"`
	IONice      bool `json:"ionice"`
}

func (result confineHandshake) applied() bool {
	return result.Schema == confineHandshakeSchema && result.OOMScoreAdj && result.Nice && result.IONice
}

func parseConfineHandshake(payload []byte) (confineHandshake, bool) {
	var result confineHandshake
	if len(payload) == 0 || len(payload) > confineHandshakeMaxSize || payload[len(payload)-1] != '\n' || bytes.Count(payload, []byte{'\n'}) != 1 {
		return result, false
	}
	decoder := json.NewDecoder(bytes.NewReader(payload[:len(payload)-1]))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil || result.Schema != confineHandshakeSchema {
		return result, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return confineHandshake{}, false
	}
	return result, true
}

type confineCommand struct {
	cmd     *exec.Cmd
	mu      sync.Mutex
	process *os.Process
	// AIRA-121. group is set only on the ci-shim launch path, where the child is
	// made the leader of its own process group (Setpgid) so a forwarded signal
	// can reach DESCENDANTS the real path reaches with cgroup.kill. reaped is the
	// pgid-recycling cut-off: once cmd.Wait() has returned, the leader has been
	// reaped and its pid may be reissued to an unrelated process, so no group
	// signal may EVER be sent past that point.
	group  bool
	reaped bool
}

func (command *confineCommand) Start() error {
	command.mu.Lock()
	defer command.mu.Unlock()
	err := command.cmd.Start()
	command.process = command.cmd.Process
	return err
}

func (command *confineCommand) Process() *os.Process {
	command.mu.Lock()
	defer command.mu.Unlock()
	return command.process
}

// markReaped closes the group-signal cut-off. Called exactly once, immediately
// after cmd.Wait() returns.
func (command *confineCommand) markReaped() {
	command.mu.Lock()
	defer command.mu.Unlock()
	command.reaped = true
}

// signal delivers sig to the confined job. On the real path that is the direct
// child, byte-identical to what confine has always done; the scope's own
// cgroup.kill is what reaches descendants there.
//
// On the ci-shim path there is no cgroup.kill, so delivery is to the child's
// process GROUP (requirement 8): kill(-pgid, sig) reaches every descendant that
// has not deliberately setsid'd or double-forked out of the group. A descendant
// that HAS is unreachable by any non-cgroup mechanism; that gap is documented
// rather than papered over, and asserted by a negative test.
func (command *confineCommand) signal(sig os.Signal) error {
	command.mu.Lock()
	defer command.mu.Unlock()
	if command.process == nil {
		return nil
	}
	if !command.group {
		return command.process.Signal(sig)
	}
	if command.reaped {
		// The leader has been reaped; its pid (and therefore this pgid) can have
		// been reissued. Signalling now could hit an unrelated process group.
		return nil
	}
	number, ok := sig.(syscall.Signal)
	if !ok {
		return command.process.Signal(sig)
	}
	return unix.Kill(-command.process.Pid, number)
}

func (command *confineCommand) signalGroup(sig syscall.Signal) (sent bool, err error) {
	command.mu.Lock()
	defer command.mu.Unlock()
	if command.process == nil || command.reaped {
		return false, nil
	}
	if !command.group {
		sigErr := command.process.Signal(sig)
		if sigErr == nil {
			return true, nil
		}
		if errors.Is(sigErr, os.ErrProcessDone) || errors.Is(sigErr, syscall.ESRCH) {
			return false, nil
		}
		return false, sigErr
	}
	killErr := unix.Kill(-command.process.Pid, sig)
	if killErr == nil {
		return true, nil
	}
	if errors.Is(killErr, syscall.ESRCH) {
		return false, nil
	}
	return false, killErr
}

type confineLockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (writer *confineLockedWriter) Write(payload []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.w.Write(payload)
}

type confineDeps struct {
	resolveSlicePath      func(string) (string, bool, string)
	resolveSlicePathExact func(string) (string, error)
	managedUnitPresent    func(string) (bool, error)
	ensureDelegation      func(string) (confineDelegation, error)
	newBackend            func(string) ScopeBackend
	admit                 func(context.Context, string, ConfineRequest, int64) (admissionResult, error)
	writeOOMGroup         func(Scope) error
	writeScopeSwapCap     func(Scope) (string, error)
	writeScopeMemoryCap   func(Scope, int64, int64, bool) error
	writeScopeCPUWeight   func(Scope, int64) bool
	start                 func(*confineCommand) error
	readHandshake         func(*os.File) ([]byte, error)
	readCap               func(string) (int64, bool)
	signalSource          func(withUSR1 bool) (<-chan os.Signal, func())
	readUsage             func(string) cgroupUsage
	readAnonBytes         func(string) *int64
	reportPeak            func(context.Context, ConfineRequest, ConfinePeakReport) error
	reportRun             func(context.Context, ConfineRequest, ConfineRunReport) error
	// AIRA-247. sendFailfastTrip notifies the daemon that this --fail-fast job has
	// failed. Production is SendFailfastTrip; tests substitute a recorder so the
	// trip's arguments (and the fact that a victim/passing/non-fail-fast job never
	// trips) are asserted without a live daemon.
	sendFailfastTrip func(ctx context.Context, socketPath, slice, scopeID string) error
	queuePosition    func(context.Context, ConfineRequest, string) (confineQueuePosition, bool)
	// resolveMode is the AIRA-121 confinement-mode seam. Production is
	// ResolveConfineMode, which reads the durable install-mode record; tests
	// substitute a constant so the shim path can be exercised without an
	// installed record. It is READ ONCE per launch, before any slice work.
	resolveMode           func() string
	admitWaitDiagInterval time.Duration
	// admitQueueProbeTimeout bounds ONE queue-position probe. Tests raise it
	// well above their own patience so that "the grant cancelled the probe" is
	// distinguishable from "the probe's own timeout expired"; production uses
	// confineQueueProbeTimeout.
	admitQueueProbeTimeout time.Duration
	// AIRA-323 completion-fact seams. wallNow is the WALL clock with no monotonic
	// reading (started_at_ms); monoNow is a monotonic offset (wall_ms and
	// wait_ms are differences of it). Two seams, so a test can step the wall
	// clock without moving the monotonic one. repoIdentity is the launch
	// directory's RepoIdentity, called once, before admission.
	wallNow      func() time.Time
	monoNow      func() time.Duration
	repoIdentity func() (id, name string, ok bool)
	// sessionName starts resolving the tmux window name in the background and
	// returns a reader that never waits ("" until it is known).
	sessionName        func() func() string
	worktreeIdentity   func(string) (string, string, bool)
	worktreeIDExplicit bool
}

// processEpoch anchors defaultMonoNow: time.Since of a reading that carries a
// monotonic clock is a monotonic difference.
var processEpoch = time.Now()

func defaultWallNow() time.Time { return time.Now().Round(0) }

func defaultMonoNow() time.Duration { return time.Since(processEpoch) }

// defaultRepoIdentity is RepoIdentityAndName of the process's working directory;
// a Getwd error is unevaluated, never "none".
func defaultRepoIdentity() (id, name string, ok bool) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", "", false
	}
	return RepoIdentityAndName(cwd)
}

// defaultAdmitWaitDiagInterval is how often a blocked admission prints a
// "waiting for memory admission" progress line. Admission can legitimately wait
// (a reserve-contended slice queues a job behind other sessions' in-flight jobs
// under the shared cap), and the client blocks on a single socket read for up to
// its maxWait; without a periodic line a bounded wait is indistinguishable from a
// hang. Tests override the interval.
const defaultAdmitWaitDiagInterval = 15 * time.Second

// confineFailfastTripTimeout bounds the best-effort fail-fast trip send (AIRA-247).
// The daemon dials, latches, and signals the sibling supervisors before replying,
// so this covers a connect plus a bounded sweep; a slow or dead daemon must not
// wedge a supervisor that has already finished its own job.
const confineFailfastTripTimeout = 3 * time.Second

func defaultWorktreeIdentity(cwd string) (string, string, bool) {
	if strings.TrimSpace(cwd) == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return "", "", false
		}
	}
	return RepoAndWorktreeIdentity(cwd)
}

func defaultConfineDeps() confineDeps {
	return confineDeps{
		resolveSlicePath:      resolveSlicePath,
		resolveSlicePathExact: resolveSlicePathExact,
		managedUnitPresent:    managedConfineUnitPresent,
		ensureDelegation:      ensureConfineDelegation,
		newBackend:            newDefaultBackend,
		admit:                 admitConfine,
		writeOOMGroup:         writeConfineOOMGroup,
		writeScopeSwapCap:     writeScopeSwapCap,
		writeScopeMemoryCap:   writeScopeMemoryCap,
		writeScopeCPUWeight:   writeScopeCPUWeightFailOpen,
		start:                 func(command *confineCommand) error { return command.Start() },
		readHandshake:         readConfineHandshake,
		readCap:               effectiveConfineCap,
		signalSource:          confineSignalSource,
		readUsage:             readCgroupUsage,
		readAnonBytes:         readMemoryAnonBytes,
		reportPeak:            reportConfinePeak,
		reportRun:             reportConfineRun,
		sendFailfastTrip:      SendFailfastTrip,
		queuePosition:         confineQueuePositionFromDaemon,
		resolveMode:           ResolveConfineMode,
		wallNow:               defaultWallNow,
		monoNow:               defaultMonoNow,
		repoIdentity:          defaultRepoIdentity,
		sessionName:           startConfineSessionName,
		worktreeIdentity:      defaultWorktreeIdentity,
	}
}

func fillConfineDeps(deps confineDeps) confineDeps {
	defaults := defaultConfineDeps()
	if deps.resolveSlicePath == nil {
		deps.resolveSlicePath = defaults.resolveSlicePath
	}
	if deps.resolveSlicePathExact == nil {
		deps.resolveSlicePathExact = defaults.resolveSlicePathExact
	}
	if deps.managedUnitPresent == nil {
		deps.managedUnitPresent = defaults.managedUnitPresent
	}
	if deps.ensureDelegation == nil {
		deps.ensureDelegation = defaults.ensureDelegation
	}
	if deps.newBackend == nil {
		deps.newBackend = defaults.newBackend
	}
	if deps.admit == nil {
		deps.admit = defaults.admit
	}
	if deps.writeOOMGroup == nil {
		deps.writeOOMGroup = defaults.writeOOMGroup
	}
	if deps.writeScopeSwapCap == nil {
		deps.writeScopeSwapCap = defaults.writeScopeSwapCap
	}
	if deps.writeScopeMemoryCap == nil {
		deps.writeScopeMemoryCap = defaults.writeScopeMemoryCap
	}
	if deps.writeScopeCPUWeight == nil {
		deps.writeScopeCPUWeight = defaults.writeScopeCPUWeight
	}
	if deps.start == nil {
		deps.start = defaults.start
	}
	if deps.readHandshake == nil {
		deps.readHandshake = defaults.readHandshake
	}
	if deps.readCap == nil {
		deps.readCap = defaults.readCap
	}
	if deps.signalSource == nil {
		deps.signalSource = defaults.signalSource
	}
	if deps.readUsage == nil {
		deps.readUsage = defaults.readUsage
	}
	if deps.readAnonBytes == nil {
		deps.readAnonBytes = defaults.readAnonBytes
	}
	if deps.reportPeak == nil {
		deps.reportPeak = defaults.reportPeak
	}
	if deps.reportRun == nil {
		deps.reportRun = defaults.reportRun
	}
	if deps.queuePosition == nil {
		deps.queuePosition = defaults.queuePosition
	}
	if deps.resolveMode == nil {
		deps.resolveMode = defaults.resolveMode
	}
	if deps.wallNow == nil {
		deps.wallNow = defaults.wallNow
	}
	if deps.monoNow == nil {
		deps.monoNow = defaults.monoNow
	}
	if deps.repoIdentity == nil {
		deps.repoIdentity = defaults.repoIdentity
	}
	if deps.sessionName == nil {
		deps.sessionName = defaults.sessionName
	}
	if deps.worktreeIdentity == nil {
		deps.worktreeIdentity = defaults.worktreeIdentity
	} else {
		deps.worktreeIDExplicit = true
	}
	return deps
}

func confine(ctx context.Context, request ConfineRequest) (ConfineResult, error) {
	return confineWithDeps(ctx, request, defaultConfineDeps())
}

func resolveDefaultConfineSlice(deps confineDeps) (string, string, error) {
	managed, unitErr := deps.managedUnitPresent(DefaultConfineSlice)
	if unitErr != nil {
		return DefaultConfineSlice, "", fmt.Errorf("cannot evaluate aira.slice unit: %w", unitErr)
	}
	airaPath, airaErr := deps.resolveSlicePathExact(DefaultConfineSlice)
	if airaErr == nil {
		if !managed {
			return DefaultConfineSlice, "", unitAbsentError(DefaultConfineSlice)
		}
		return DefaultConfineSlice, airaPath, nil
	}
	if managed {
		return DefaultConfineSlice, "", errors.New("aira.slice installed but not active — anchor dead? re-run aira install")
	}
	if !errors.Is(airaErr, fs.ErrNotExist) {
		return DefaultConfineSlice, "", fmt.Errorf("cannot evaluate aira.slice: %w", airaErr)
	}
	whalePath, whaleErr := deps.resolveSlicePathExact("whale.slice")
	if whaleErr == nil {
		return "whale.slice", whalePath, nil
	}
	if !errors.Is(whaleErr, fs.ErrNotExist) {
		return DefaultConfineSlice, "", fmt.Errorf("aira.slice is absent and whale.slice cannot be evaluated: %w", whaleErr)
	}
	return DefaultConfineSlice, "", errors.New("aira.slice not found (run 'aira install')")
}

// managedConfineUnitFile is the unit file managedConfineUnitPresent checks and
// the HOME it was resolved from.
func managedConfineUnitFile(unit string) (path, home string, err error) {
	home = strings.TrimSpace(os.Getenv("HOME"))
	if home == "" {
		home, err = os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
	}
	return filepath.Join(home, ".config", "systemd", "user", unit), home, nil
}

// unitAbsentError (AIRA-335) names the file checked and the HOME it came from:
// under an overridden HOME the advice to re-run aira install would install into
// the wrong HOME.
func unitAbsentError(unit string) error {
	path, home, err := managedConfineUnitFile(unit)
	if err != nil {
		path, home = "unevaluated", "unevaluated"
	}
	return fmt.Errorf("aira.slice cgroup is active but its aira-managed unit is absent: checked %s (HOME=%s); "+
		"if HOME is overridden for this command, run aira with your real HOME and set the override inside the job "+
		"(aira confine -- env HOME=... <cmd>); otherwise re-run aira install", path, home)
}

func managedConfineUnitPresent(unit string) (bool, error) {
	path, _, err := managedConfineUnitFile(unit)
	if err != nil {
		return false, err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		if unit == DefaultConfineSlice && directConfineSliceInstalled() {
			return true, nil
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s is not a regular unit file", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return false, fmt.Errorf("%s is not owned by the invoking user", path)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	first := content
	if index := bytes.IndexByte(first, '\n'); index >= 0 {
		first = first[:index]
	}
	return string(first) == "# aira-managed: "+unit, nil
}

// directConfineSliceInstalled reports whether install-mode.json records an
// intentional direct cgroup v2 real-slice install (no systemd --user unit).
// Kept behind fs.ErrNotExist in managedConfineUnitPresent so symlink/uid errors
// and overridden-HOME systemd hosts (AIRA-335) never fall through.
func directConfineSliceInstalled() bool {
	record, ok := ReadInstallModeRecord(InstallModeRecordPath())
	if !ok || record.Mode != ConfineModeReal {
		return false
	}
	if record.Capability["direct_slice_ready"] != "ready" {
		return false
	}
	if strings.TrimSpace(record.Capability["direct_slice_path"]) == "" {
		return false
	}
	return record.Capability["systemd_user_manager"] != "reachable" || strings.Contains(record.ResolvedBy, "direct")
}

func ensureConfineDelegation(parent string) (confineDelegation, error) {
	return ensureConfineDelegationWithOps(parent, confineControllerOps{
		readFile:  os.ReadFile,
		writeFile: writeConfineSubtreeControl,
	})
}

func ensureConfineDelegationWithOps(parent string, ops confineControllerOps) (confineDelegation, error) {
	controllers, err := ops.readFile(filepath.Join(parent, "cgroup.controllers"))
	if err != nil {
		return confineDelegation{}, fmt.Errorf("read cgroup.controllers: %w", err)
	}
	if !confineHasToken(controllers, "memory") {
		return confineDelegation{}, errors.New("memory is absent from cgroup.controllers")
	}
	if err := enableConfineControllerWithOps(parent, "memory", ops); err != nil {
		return confineDelegation{}, err
	}
	// CPU aging is intentionally best effort. Some delegated parents do not
	// expose cpu, and systemd can reset subtree_control between launches; either
	// case means only that aging is unavailable, never that memory confinement
	// should refuse an otherwise safe job.
	delegation := confineDelegation{}
	if confineHasToken(controllers, "cpu") {
		delegation.cpuWeight = enableConfineControllerWithOps(parent, "cpu", ops) == nil
	}
	return delegation, nil
}

func writeConfineSubtreeControl(path string, value []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(value)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func enableConfineControllerWithOps(parent, controller string, ops confineControllerOps) error {
	subtree := filepath.Join(parent, "cgroup.subtree_control")
	current, err := ops.readFile(subtree)
	if err != nil {
		return fmt.Errorf("read cgroup.subtree_control: %w", err)
	}
	if !confineHasToken(current, controller) {
		if err := ops.writeFile(subtree, []byte("+"+controller+"\n")); err != nil {
			return fmt.Errorf("write +%s to cgroup.subtree_control: %w", controller, err)
		}
	}
	verified, err := ops.readFile(subtree)
	if err != nil {
		return fmt.Errorf("verify cgroup.subtree_control: %w", err)
	}
	if !confineHasToken(verified, controller) {
		return fmt.Errorf("%s missing from cgroup.subtree_control after enable", controller)
	}
	return nil
}

func confineHasToken(data []byte, wanted string) bool {
	for _, token := range strings.Fields(string(data)) {
		if token == wanted {
			return true
		}
	}
	return false
}

func confineWithDeps(ctx context.Context, request ConfineRequest, deps confineDeps) (ConfineResult, error) {
	deps = fillConfineDeps(deps)
	explicitSlice := ResolveConfineSlice(request.Slice)
	attemptedSlice := explicitSlice
	if attemptedSlice == "" {
		attemptedSlice = DefaultConfineSlice
	}
	result := ConfineResult{Status: ConfineStatus{
		Cap: ConfineCapUnevaluated, Admission: ConfineAdmissionUnevaluated,
		Scope: ConfineScopeUnverified, OOMGroup: ConfineOOMGroupUnverified,
		Priorities: ConfinePrioritiesUnverified, CPUWeight: ConfineCPUWeightUnavailable,
	}}
	if len(request.Argv) == 0 || request.Argv[0] == "" {
		result.Status.Slice = attemptedSlice
		return result, errors.New("E_CONFINE_ARGUMENT_INVALID: target argv is empty")
	}
	if request.AllowServices && !request.Exclusive {
		result.Status.Slice = attemptedSlice
		return result, errors.New("E_CONFINE_ARGUMENT_INVALID: --allow-services requires --exclusive")
	}
	if err := validateScopeMemoryCap(request.ScopeMemoryMax, request.ScopeMemoryHigh); err != nil {
		result.Status.Slice = attemptedSlice
		return result, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: %w", err)
	}
	// A DECLARED reserve below the minimum the CLI itself accepts is refused here
	// rather than silently launched uncapped. Both are enforced on this value —
	// the daemon-grant path makes a declared reserve the scope memory.max — so
	// quietly dropping the cap for a sub-minimum value would recreate the very
	// "same request, different containment" divergence this change closes, and
	// would be another silent substitution of the kind AIRA-58 exists to remove.
	// Symmetric with the CLI (main.go rejects below the same bound) and with the
	// daemon's own behaviour.
	if request.MemoryReservePinned && request.MemoryReserve > 0 && request.MemoryReserve < MinPinnedScopeCap {
		result.Status.Slice = attemptedSlice
		return result, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --memory-reserve: declared reserve %d is below the %d-byte minimum", request.MemoryReserve, MinPinnedScopeCap)
	}
	// One normaliser, shared with MintConfineScopeID (AIRA-22): a detached
	// supervisor mints its own scope id before calling this, and two independent
	// copies of "empty name means job, empty owner means unknown" would be free to
	// drift apart between the mint and the bind.
	normalizedName, normalizedOwner, identityErr := normalizeConfineIdentity(request)
	if identityErr != nil {
		result.Status.Slice = attemptedSlice
		return result, identityErr
	}
	request.Name, request.Owner = normalizedName, normalizedOwner
	// AIRA-267. Publish the normalized name onto the status so the trailer's
	// `name=` facet carries it — set BEFORE the ci-shim branch below (which
	// receives `result` by value), so both the shim and real paths render it. The
	// early-abort paths above return before identity is validated and so carry no
	// name (rendered as `name=unevaluated`), which is correct: nothing ran.
	result.Status.Name = normalizedName
	// AIRA-281. The owner travels beside the name for the --summary-file line, on
	// both the shim and real paths.
	result.Status.Owner = normalizedOwner
	if request.Label != "" {
		if err := ValidateConfineAttributionValue("label", request.Label); err != nil {
			result.Status.Slice = attemptedSlice
			return result, err
		}
		request.Label = strings.TrimSpace(request.Label)
	}
	if request.Ticket != "" {
		if err := ValidateConfineAttributionValue("ticket", request.Ticket); err != nil {
			result.Status.Slice = attemptedSlice
			return result, err
		}
		request.Ticket = strings.TrimSpace(request.Ticket)
	} else if envTicket := sanitizeAttributionEnv(lookupEnvInList(request.Env, "AIRA_TICKET")); envTicket != "" {
		request.Ticket = envTicket
	}
	if request.Phase != "" {
		if err := ValidateConfineAttributionValue("phase", request.Phase); err != nil {
			result.Status.Slice = attemptedSlice
			return result, err
		}
		request.Phase = strings.TrimSpace(request.Phase)
	} else if envPhase := sanitizeAttributionEnv(lookupEnvInList(request.Env, "AIRA_PHASE")); envPhase != "" {
		request.Phase = envPhase
	}
	request.Cwd = strings.TrimSpace(request.Cwd)
	if request.Cwd == "" {
		if cwd, cwdErr := os.Getwd(); cwdErr == nil {
			request.Cwd = cwd
		}
	}
	result.Status.CommandKey, result.Status.CommandKeySource = NormaliseCommandKey(request.Argv, request.Label)
	// AIRA-121. The ci-shim branch, taken HERE: after every argument, cap,
	// reserve-bound and identity check (all of which are mode-independent and
	// must refuse identically in both modes), and BEFORE the first line that
	// touches a cgroup. Requirement 2 asks for the cgroup work to be skipped
	// entirely rather than attempted and failed, and this placement is what makes
	// that structural -- there is no cgroup syscall above the branch to issue.
	if deps.resolveMode() == ConfineModeShim {
		return confineShim(ctx, request, deps, result)
	}
	sliceName, path := explicitSlice, ""
	if explicitSlice == "" {
		var resolveErr error
		sliceName, path, resolveErr = resolveDefaultConfineSlice(deps)
		result.Status.Slice = sliceName
		if resolveErr != nil {
			return result, confineUnavailable(sliceName, resolveErr)
		}
	} else {
		var ok bool
		var reason string
		path, ok, reason = deps.resolveSlicePath(sliceName)
		result.Status.Slice = sliceName
		if !ok {
			if reason == "" {
				reason = "slice-not-found"
			}
			return result, confineUnavailable(sliceName, errors.New(reason))
		}
	}
	backend := deps.newBackend(path)
	if err := backend.Probe(ctx); err != nil {
		return result, confineUnavailable(sliceName, fmt.Errorf("probe: %w", err))
	}

	// A finite effective cap is a precondition, not a facet: without one the only
	// backstop is a global (host) OOM, which is exactly what confinement must
	// prevent. Refuse before admitting or launching so an uncapped slice never runs
	// a heavy job that could starve the machine (the child self-check in
	// RunConfineSetup is the defence-in-depth mirror of this gate).
	maximum, finite := deps.readCap(path)
	if !finite {
		return result, confineUnavailable(sliceName, fmt.Errorf(
			"slice %s has no finite memory.max in its cgroup ancestry (uncapped); refusing to launch", sliceName))
	}
	result.Status.Cap = ConfineCapEnforced
	result.Status.CapBytes = maximum
	delegation, err := deps.ensureDelegation(path)
	if err != nil {
		return result, confineUnavailable(sliceName, fmt.Errorf("ensure memory delegation: %w", err))
	}

	// declaredReserve records PROVENANCE and must be read before ResolveConfineReserve
	// widens anything: `pinned` becomes true for ANY positive reserve, so
	// afterwards it can no longer distinguish "the caller declared this number" from
	// "the caller passed some number". Only a declared value may become a hard
	// scope memory.max on the non-daemon paths — a token reserve enforced as a cap
	// contains nothing and merely OOM-kills the job at launch (three real-cgroup
	// tests passing MemoryReserve: 1 caught exactly that during this build).
	// Both facts are read from the ORIGINAL request, before any resolution below:
	//   - provenance: MemoryReservePinned is about to be widened to true for ANY
	//     positive reserve, after which it can no longer distinguish "the caller
	//     declared this" from "the caller passed something". Callers that pass a
	//     token reserve without declaring it (several tests pass 1) must never
	//     have it enforced as a cap — that contains nothing and kills the job.
	//   - validity: a caller that pins WITHOUT a usable number has its reserve
	//     replaced by the 1GiB default inside ResolveConfineReserve, and capping at
	//     that default would be capping at a guess while calling it declared —
	//     exactly what the unpinned branch deliberately refuses to do.
	// A declared-but-too-small reserve was already refused above, so a positive
	// declared value here is usable. MemoryReserve is overwritten a few lines below,
	// so the byte count is captured now rather than re-read later.
	declaredReserve := request.MemoryReservePinned && request.MemoryReserve > 0
	declaredReserveBytes := request.MemoryReserve
	// AIRA-62: the ledger charge is decided HERE and only here — never upstream in a
	// face. Both request fields are overwritten with the result a few lines below,
	// and MemoryReservePinned is the one admitConfine puts on the admit wire, so
	// admission always sees the RESOLVED pair rather than what a caller typed.
	reserve, pinned := ResolveConfineReserve(request)
	// AIRA-102. A caller-declared CONTAINER limit may change what this job charges
	// the shared ledger, but only for docker and only when nothing was declared on
	// the confine side. Deliberately applied AFTER ResolveConfineReserve so the
	// declaredReserve/declaredReserveBytes provenance captured above is untouched:
	// those two decide the scope memory.max further down, and a container-derived
	// number must never masquerade as a caller-declared cap.
	//
	// Podman is skipped entirely. Its container is nested INSIDE this job's own
	// scope (--cgroups=split), so its memory is already inside whatever the job
	// reserved; raising would over-book past a binding cap or, unpinned, replace
	// the daemon's history estimate with a client-pinned guess.
	containerPlan := PlanContainerIntegration(request.Argv)
	var containerReserveSkip string
	reserve, pinned, containerReserveSkip = containerPlan.ResolveReserve(reserve, pinned, maximum)
	signature := request.ResourceSignature
	if signature == "" {
		if computed, signatureErr := ResourceSignature(nil, nil, request.Argv); signatureErr == nil {
			signature = computed
		}
	}
	// §16.1/P2-2: a --delegate-ram parent scope is admitted and recorded against a
	// namespaced signature so its small supervisor+framework footprint never
	// collides with the whole-job history of the same argv run without
	// --delegate-ram. Guarded on a non-empty signature: an unresolved argv has no
	// per-command history to namespace, and bare-prefixing "" would instead pool
	// every such run under one key.
	if request.DelegateRAM && signature != "" {
		signature = AitestParentSignaturePrefix + signature
	}
	commandKey := strings.TrimSpace(request.CommandKey)
	if commandKey == "" {
		commandKey = NormalizedResourceCommandKey(request.Argv, request.Label, request.DelegateRAM)
	} else if request.DelegateRAM && !strings.HasPrefix(commandKey, AitestParentSignaturePrefix) {
		commandKey = AitestParentSignaturePrefix + commandKey
	}
	request.ResourceSignature = signature
	request.CommandKey = commandKey
	request.MemoryReserve = reserve
	request.MemoryReservePinned = pinned
	// AIRA-324. Decided here, from the same provenance the cap branch below uses,
	// and transcribed onto the admit request by admitConfine.
	request.discountable = confineReserveDiscountable(request, declaredReserve, declaredReserveBytes, reserve, pinned,
		containerPlan.Detected() && !containerPlan.NestsInJobScope())

	baseStatus := result.Status
	attempt1, err := confineAttemptWithDeps(ctx, request, deps, baseStatus, maximum, delegation, sliceName, path, normalizedOwner, declaredReserve, declaredReserveBytes, reserve, pinned, signature, commandKey, containerPlan, containerReserveSkip, "", 0)
	if err != nil {
		return attempt1.result, err
	}
	remainingTimeout := request.Timeout - attempt1.wallElapsed
	remainingCPUTimeout := request.CPUTimeout - attempt1.cpuConsumed
	canRetry := request.RetryOnOOM &&
		attempt1.result.Status.TerminatedBy == ConfineTerminatedOOM &&
		attempt1.result.Status.ScopeMemoryCapSource == ConfineCapSourceDaemonReserve &&
		request.presetScopeID == "" &&
		attempt1.peakAcknowledged &&
		ctx.Err() == nil &&
		(request.Timeout <= 0 || remainingTimeout > 0) &&
		(request.CPUTimeout <= 0 || !attempt1.cpuEstablished || remainingCPUTimeout > 0)
	if !canRetry {
		emitConfinePostRunDiagnostics(request, attempt1, declaredReserve, declaredReserveBytes)
		return attempt1.result, nil
	}
	_, _ = fmt.Fprintf(attempt1.diagnostics, "\naira confine: attempt 1 OOM-killed under auto cap (%s); OOM recorded, retrying once with escalated cap...\n",
		FormatConfineBytes(attempt1.result.Status.ScopeMemoryMax))
	retryReq := request
	retryReq.ScopeID = ""
	if request.Timeout > 0 {
		retryReq.Timeout = remainingTimeout
	}
	if request.CPUTimeout > 0 && attempt1.cpuEstablished {
		retryReq.CPUTimeout = remainingCPUTimeout
	}
	attempt2, err := confineAttemptWithDeps(ctx, retryReq, deps, baseStatus, maximum, delegation, sliceName, path, normalizedOwner, declaredReserve, declaredReserveBytes, reserve, pinned, signature, commandKey, containerPlan, containerReserveSkip, attempt1.scopeID, 1)
	attempt2.result.Status.RetryCount = 1
	if err != nil {
		return attempt2.result, err
	}
	emitConfinePostRunDiagnostics(retryReq, attempt2, declaredReserve, declaredReserveBytes)
	return attempt2.result, nil
}

type confineAttemptOutcome struct {
	result           ConfineResult
	scopeID          string
	peakAcknowledged bool
	wallElapsed      time.Duration
	cpuConsumed      time.Duration
	cpuEstablished   bool
	diagnostics      io.Writer
	usage            cgroupUsage
	oom              bool
	oomAttribution   ConfineOOMAttribution
	exitCode         int
}

func emitConfinePostRunDiagnostics(request ConfineRequest, outcome confineAttemptOutcome, declaredReserve bool, declaredReserveBytes int64) {
	diagnostics := outcome.diagnostics
	if diagnostics == nil {
		diagnostics = os.Stderr
	}
	suppressQuiet := request.Quiet && ConfineQuietSuppressesTrailer(outcome.result.Status, outcome.exitCode, outcome.oom)
	if !suppressQuiet {
		_, _ = fmt.Fprintf(diagnostics, "\n%s\n", formatConfineTrailerLine(outcome.result.Status))
	}
	if advisory := formatConfineScopeEscapeAdvisory(outcome.result.Status.ScopeIntegrity, outcome.result.Status.DescendantEscape); advisory != "" {
		_, _ = fmt.Fprintln(diagnostics, advisory)
	}
	if advisory := formatConfineReserveAdvisory(outcome.result.Status.ScopeMemoryMax, outcome.result.Status.PeakRSS, confineOwnCapAdviceWarranted(outcome.usage), outcome.result.Status.ScopeMemoryCapSource, outcome.result.Status.CapBytes, outcome.peakAcknowledged); advisory != "" {
		_, _ = fmt.Fprintln(diagnostics, advisory)
	}
	if advisory := formatConfineOOMAttributionAdvisory(outcome.result.Status.TerminatedBy, outcome.oomAttribution, outcome.usage); advisory != "" {
		_, _ = fmt.Fprintln(diagnostics, advisory)
	}
	if advisory := formatConfineTerminationAdvisory(outcome.result.Status.TerminatedBy, outcome.usage); advisory != "" {
		_, _ = fmt.Fprintln(diagnostics, advisory)
	}
	if advisory := formatConfineOOMLimitAdvisory(outcome.result.Status.TerminatedBy, outcome.usage); advisory != "" {
		_, _ = fmt.Fprintln(diagnostics, advisory)
	}
	if !suppressQuiet {
		declaredHintBytes := int64(0)
		if declaredReserve && !request.MemoryReserveFromEnv {
			declaredHintBytes = declaredReserveBytes
		}
		if hint := formatConfineReserveHint(outcome.result.Status, outcome.exitCode, declaredHintBytes, os.Getenv(ConfineNoHintsEnv) == "1"); hint != "" {
			_, _ = fmt.Fprintln(diagnostics, hint)
		}
	}
}

func formatConfineTrailerLine(status ConfineStatus) string {
	line := FormatConfineStatus(status)
	if status.Exclusive == ConfineExclusiveGranted && status.ExclusiveExcludedServices > 0 {
		replacement := fmt.Sprintf(" exclusive=held(services-excluded=%d)", status.ExclusiveExcludedServices)
		if strings.Contains(line, " exclusive=granted") {
			line = strings.Replace(line, " exclusive=granted", replacement, 1)
		} else {
			line += replacement
		}
	}
	if status.RetryCount > 0 {
		line += " retried-after-oom=" + strconv.Itoa(status.RetryCount)
	}
	return line
}

func confineAttemptWithDeps(
	ctx context.Context,
	request ConfineRequest,
	deps confineDeps,
	baseStatus ConfineStatus,
	maximum int64,
	delegation confineDelegation,
	sliceName, path, normalizedOwner string,
	declaredReserve bool,
	declaredReserveBytes, reserve int64,
	pinned bool,
	signature, commandKey string,
	containerPlan ContainerPlan,
	containerReserveSkip, prevScopeID string,
	retryCount int,
) (_ confineAttemptOutcome, err error) {
	result := ConfineResult{Status: baseStatus}
	result.Status.RetryCount = retryCount
	backend := deps.newBackend(path)
	// AIRA-22: a DETACHED supervisor mints its own scope id before calling here,
	// because the pid embedded in the cgroup directory name is what
	// `confine --kill <pid>`, `--list`'s SupervisorPID column, and the orphan
	// reaper's liveness predicate all read back — and for a detached job the
	// process that must be named there is the supervisor, not the launcher that
	// exits seconds later. The field is unexported, so only package runner can
	// supply one, and bindConfineScopeID additionally refuses any id that does not
	// describe THIS process running THIS request: syntax alone accepts a foreign
	// pid, a foreign owner, or the wrong delegate class. Never silently re-mint —
	// that would run the job in a scope the durable record does not name.
	scopeID := request.presetScopeID
	if scopeID == "" {
		for {
			scopeID = confineScopeID(request.Name, request.Owner)
			if scopeID != prevScopeID {
				break
			}
			time.Sleep(time.Microsecond)
		}
	} else if bindErr := bindConfineScopeID(scopeID, request.Name, request.Owner); bindErr != nil {
		return confineAttemptOutcome{result: result}, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: %w", bindErr)
	}
	request.ScopeID = scopeID
	// AIRA-415. Installed before the launch gate and admission, the two waits that
	// can last: without it a signal in either kills the supervisor on the default
	// disposition, and the job leaves no outcome at all.
	// AIRA-247: the real-cgroup path never catches SIGUSR1 (fail-fast is ci-shim
	// only), so a stray SIGUSR1 on the shared box keeps its default action.
	signalEvents, stopSignalSource := deps.signalSource(false)
	defer stopSignalSource()
	admitCtx, stopAdmitSignals := cancelOnConfineSignal(ctx, signalEvents)
	defer stopAdmitSignals()
	// The launch gate (AIRA-22). Every precondition the foreground form reports
	// synchronously — argv, reserve bounds, owner, slice resolution, the backend
	// probe, the finite-cap refusal, memory delegation — has now passed, and the
	// only unbounded wait in this function is the admission immediately below. A
	// detached supervisor announces readiness from here, so `--detach` cannot turn
	// an exit-2/exit-4 launch failure into a premature exit 0. A non-nil return
	// aborts before admission: nothing is charged, no scope exists, no child ran.
	if retryCount == 0 && request.BeforeAdmit != nil {
		if gateErr := request.BeforeAdmit(confineLaunchInfo(scopeID, sliceName, maximum)); gateErr != nil {
			return confineAttemptOutcome{result: result}, gateErr
		}
	}
	// Admission can legitimately block: a reserve-contended slice queues this job
	// behind other sessions' in-flight jobs under the shared cap, and the client
	// waits on a single socket read for up to its maxWait. Emit a periodic progress
	// line so a bounded wait is never mistaken for a hang. Nothing prints when
	// admission returns promptly; the goroutine is stopped and joined first.
	//
	// AIRA-24: each line also carries this job's own place in the queue, which
	// is what turns "still alive" into a decision an operator can act on. The
	// position is fetched over a SEPARATE, short-lived daemon connection per
	// tick — the blocked admission socket is this job's lease and the daemon
	// reads its next byte as "the client went away", so it must never be
	// multiplexed. See confineQueuePositionFromDaemon.
	admitDiag := request.Stderr
	if admitDiag == nil {
		admitDiag = os.Stderr
	}
	diagInterval := deps.admitWaitDiagInterval
	if diagInterval <= 0 {
		diagInterval = defaultAdmitWaitDiagInterval
	}
	// AIRA-323/AIRA-383. Resolve repo identity via deps.repoIdentity (preserving
	// all unit-test seams) and resolve worktreeID when ticket resolution may need it.
	repoID, repoName, repoOK := deps.repoIdentity()
	if !repoOK {
		repoID, repoName = "", ""
	}
	request.repoName, request.sessionName = repoName, deps.sessionName()
	worktreeID := ""
	if repoID != "" && repoID != RepoIdentityNone && request.Ticket == "" && (request.AdmitSocketPath != "" || deps.worktreeIDExplicit) {
		if _, wtID, wtOK := deps.worktreeIdentity(request.Cwd); wtOK {
			worktreeID = wtID
		}
	}
	parentScopeID := inheritedConfineScopeIDFromEnv(request.Env)
	argvPreview := FormatArgvPreview(request.Argv)
	enqueuedAtMS := deps.wallNow().UnixMilli()
	var lastWaitReasonMu sync.Mutex
	lastWaitReason := ""
	admitWaitDone := make(chan struct{})
	admitWaitStopped := make(chan struct{})
	// AIRA-51: an unpinned request's `reserve` here is only the client's
	// no-history fallback hint (DefaultConfineMemoryReserve, or the delegate-ram
	// overhead) sent to the daemon as a starting point — resolveAdmitReserve
	// (internal/daemon/admit.go) resolves the real, admission-gating reserve from
	// peak-RSS history (or keeps this hint, fitted to the slice) before this job is even
	// queued, and that resolved figure is what the daemon actually grants. The
	// client learns it only on the single blocking admit response (deferred
	// AIRA-24: no mid-wait channel exists to poll it), so while unpinned this
	// progress line must not present the hint as the number the slice is
	// contending over; a pinned request (explicit --memory-reserve or an implied
	// pin) IS honored verbatim by the daemon, so that figure is accurate as-is.
	go func() {
		defer close(admitWaitStopped)
		start := time.Now()
		ticker := time.NewTicker(diagInterval)
		defer ticker.Stop()
		for {
			select {
			case <-admitWaitDone:
				return
			case <-ticker.C:
				// `reserve` is passed as the figure this line ALREADY prints, so
				// AIRA-186's clause can tell "the daemon resolved a different
				// number" from "it honoured the one you pinned". It is never
				// used as a stand-in for the resolved reserve itself.
				queueNote, queueWaitReason, queued := confineQueueNote(ctx, deps, request, path, reserve, admitWaitDone)
				if queueWaitReason != "" {
					lastWaitReasonMu.Lock()
					lastWaitReason = queueWaitReason
					lastWaitReasonMu.Unlock()
				}
				// Sampled AFTER the probe, which can take up to its own
				// timeout: reading the clock first would under-report the wait
				// by however long the daemon took to answer.
				waited := int64(time.Since(start).Seconds())
				// The probe can take up to its own timeout, and the grant can
				// arrive inside that window. Re-check before printing: a
				// "still waiting" line emitted after admission was granted
				// states something that stopped being true while the line was
				// being composed. Build review (DeepSeek) raised this; the
				// window is pre-existing but the probe widens it.
				select {
				case <-admitWaitDone:
					return
				default:
				}
				if request.Quiet {
					continue
				}
				// AIRA-268. When VRAM is declared, name it in the waiting line so an
				// operator does not misread a VRAM-contended hold as a RAM one. The
				// client knows its own declared VRAM locally — no wire field needed;
				// the precise daemon-side "held on: vram" attribution is deferred.
				vramNote := ""
				if request.VRAMBytes > 0 {
					vramNote = ", declared VRAM " + FormatConfineMegabytes(request.VRAMBytes)
				}
				fmt.Fprint(admitDiag, formatConfineWaitLine("waiting for memory admission", sliceName, request, reserve, pinned, waited, vramNote, queueNote, queued))
			}
		}
	}()
	admitEntered := deps.monoNow()
	admission, err := deps.admit(admitCtx, path, withRequestRepo(request, repoID), reserve)
	// AIRA-323. Both clocks are read at the admission return: wall_ms runs from
	// here to the report, and started_at_ms is this wall reading (never derived
	// later as `at - wall_ms`, which a clock step during the run would shift).
	admitReturned := deps.monoNow()
	startedAtMS := deps.wallNow().UnixMilli()
	if received := stopAdmitSignals(); received != nil {
		// The lease goes back even when the grant won the race with the signal.
		admission.releaseAdmission()
		admission, err = signalledAdmission(received, reserve, admitReturned-admitEntered)
	}
	// The client's own wait across the whole admission call, sent only for a
	// daemon grant: release is set exactly for a daemon lease (immediate, waited
	// and the daemon's own unevaluated grant), while a client-local result
	// (disabled, no-daemon unevaluated) carries a waitedMS that is a Go zero,
	// not a measurement. The grant's waitedMS is NOT this figure: it restarts on
	// a reconnect and excludes the transport.
	var waitMS *int64
	if admission.release != nil {
		waited := (admitReturned - admitEntered).Milliseconds()
		waitMS = &waited
	}
	close(admitWaitDone)
	<-admitWaitStopped
	lastWaitReasonMu.Lock()
	waitReason := lastWaitReason
	lastWaitReasonMu.Unlock()
	if waitReason == "" && admission.reason != "" {
		waitReason = admission.reason
	}
	resolvedReserve := reserve
	if admission.reserve > 0 {
		resolvedReserve = admission.reserve
	}
	result.Status.ReserveBytes = resolvedReserve
	// AIRA-324. A discounted grant's booking, only when the grant echoed a charge
	// below the reserve it granted (validRunnerAdmitCharge has already refused a
	// charge on a request that did not ask for one).
	if admission.charge > 0 && admission.charge < resolvedReserve {
		result.Status.BookedBytes = admission.charge
	}
	result.Status.ReserveBasis = admission.basis
	result.Status.AdmissionState = admission.state
	result.Status.AdmissionWaitedMS = admission.waitedMS
	result.Status.CPUOverbooked = admission.cpuOverbooked
	cpuReserved := DefaultConfineCPUCores
	if request.Service && !request.CPUSet {
		cpuReserved = 0
	}
	if request.CPUSet {
		cpuReserved = request.CPUs
	}
	if (admission.state == "immediate" || admission.state == "waited") && admission.release != nil {
		cpuReserved = admission.cpu
	} else if admission.cpu > 0 {
		cpuReserved = admission.cpu
	}
	reportNeverRan := func(outcomeErr error) {
		admitOutcome := admission.state
		if admitOutcome == "" {
			admitOutcome = "rejected"
		}
		waited := (deps.monoNow() - admitEntered).Milliseconds()
		if waited < 0 {
			waited = 0
		}
		booked := result.Status.BookedBytes
		if booked <= 0 {
			booked = result.Status.ReserveBytes
		}
		reportConfineRunBestEffort(deps, request, ConfineRunReport{
			ScopeID:       scopeID,
			ParentScopeID: parentScopeID,
			Owner:         normalizedOwner,
			Repo:          normalizeRunRepo(repoID),
			WorktreeID:    worktreeID,
			TicketID:      request.Ticket,
			Phase:         request.Phase,
			Label:         request.Label,
			CommandKey:    result.Status.CommandKey,
			ArgvPreview:   argvPreview,
			EnqueuedAtMS:  enqueuedAtMS,
			StartedAtMS:   0,
			EndedAtMS:     deps.wallNow().UnixMilli(),
			WaitMS:        waited,
			WallMS:        0,
			AdmitOutcome:  admitOutcome,
			WaitReason:    waitReason,
			Containment:   "none",
			ExitCode:      neverRanExitCode(outcomeErr),
			TerminatedBy:  confineTerminatedNeverRan,
			BookedBytes:   booked,
			CapBytes:      result.Status.ScopeMemoryMax,
			CPUReserved:   cpuReserved,
			ReserveBasis:  result.Status.ReserveBasis,
		})
	}
	// Every return from here to the release write is an error return, and every
	// one of them is a job that never ran: one run report, after the lease is back.
	defer func() {
		if err != nil {
			reportNeverRan(err)
		}
	}()
	if err != nil {
		return confineAttemptOutcome{result: result, scopeID: scopeID}, err
	}
	var releaseAdmissionOnce sync.Once
	// releaseAdmission closes the lease keeper (admission.release). The keeper's Close
	// sets its stopped flag BEFORE closing the connection, and the exclusivity watcher
	// (keeper.watchExclusive) treats a close-under-stopped as a clean teardown, not a
	// loss — the S13 generalisation of the old teardownStarted guard that stopped the
	// watcher reporting `exclusive=lost` on every clean run.
	releaseAdmission := func() {
		releaseAdmissionOnce.Do(admission.releaseAdmission)
	}
	defer releaseAdmission()
	switch admission.state {
	case "immediate", "waited":
		result.Status.Admission = ConfineAdmissionAdmitted
	default:
		result.Status.Admission = ConfineAdmissionUnevaluated
	}
	// AIRA-222. Fail closed BEFORE launch if the caller required admission and the
	// job was not admitted (state ∉ {immediate, waited}). defer releaseAdmission()
	// (above) still runs, releasing the (possibly nil) lease. S13 removed the flock
	// "timeout" state: admit()'s reachable non-admitted states are now bypassed,
	// disabled, unevaluated, refused, too_large/saturated, exclusive_unavailable and
	// wait_too_long — never "timeout".
	if refusal := requireAdmissionRefusal(request, sliceName, admission.state, admission.reason); refusal != nil {
		return confineAttemptOutcome{result: result, scopeID: scopeID}, refusal
	}
	// AIRA-101. Reaching here under --exclusive means a REAL grant: admit()
	// refuses rather than degrades (see exclusiveRefusal), so there is no path on
	// which this records exclusivity that was not actually obtained. The facet is
	// finalised on the completion path beside TerminatedBy, where a mid-run loss
	// can still downgrade it.
	var exclusiveKeeper *leaseKeeper
	if request.Exclusive {
		result.Status.Exclusive = ConfineExclusiveGranted
		result.Status.ExclusiveDrainedMS = admission.waitedMS
		if admission.exclusiveExcludedServices > 0 {
			result.Status.ExclusiveExcludedServices = admission.exclusiveExcludedServices
		}
	}

	// Resolved BEFORE the signal handler is installed below, not at the launch
	// site further down where it used to live: the handler now writes AIRA-70's
	// missing "received SIGTERM" line, and a handler that closed over a writer
	// assigned later would dereference nil on a path no ordinary test run
	// exercises. Content is unchanged, and no early return is crossed by the
	// move.
	diagnostics := request.Stderr
	if diagnostics == nil {
		diagnostics = os.Stderr
	}
	diagnostics = &confineLockedWriter{w: diagnostics}

	// AIRA-101. Watch the admission lease. Its closure BEFORE teardown means the
	// daemon restarted or stopped, so the exclusive hold is gone and the rest of
	// this run was contended. The job is deliberately NOT killed — killing a
	// benchmark because the daemon restarted is worse than reporting it honestly.
	//
	// Both sides already read one byte from this socket purely as a liveness
	// signal, and neither writes after the grant frame, so reading it here is
	// consistent with the existing protocol rather than a new use of the channel.
	//
	// TWO stated limits of this watcher, neither fixed:
	//   - It sees the lease CLOSING. A ledger-only release (the stale-lease sweep,
	//     or confine --kill's daemon-side discharge) leaves the socket open and the
	//     handler parked, so exclusivity can end without this firing. The honest
	//     claim is "never silently downgraded WHEN THE LEASE CLOSES".
	//   - A close in the last few milliseconds before teardown is masked by the
	//     guard below and reported as a clean run. The window is the teardown
	//     itself, and erring that way keeps a clean run from being libelled.
	//
	// The keeper's stopped flag is the S13 generalisation of the old teardownStarted
	// guard: releaseAdmission closes the keeper on the ordinary exit path (setting
	// stopped before closing the conn), so the watcher's read returning under stopped
	// is a clean teardown, not a loss — without it every clean run would report
	// exclusive=lost.
	if request.Exclusive {
		keeper, watchable := admission.release.(*leaseKeeper)
		if !watchable {
			// The grant is real (admit refuses anything else), but without a lease
			// keeper to watch, a mid-run loss could not be detected — so the run's
			// outcome is UNEVALUATED rather than granted. Claiming `granted` here
			// would assert something this process cannot observe, which is the exact
			// fabrication the facet exists to prevent, and it is also what made
			// `unevaluated` unreachable in an earlier revision: a value nothing can
			// emit is a reader trap (found by build review).
			result.Status.Exclusive = ConfineExclusiveUnevaluated
		} else {
			// An exclusive lease CANNOT be re-established across a daemon restart
			// (§15 P2-D), so the keeper's exclusive branch watches for the lease
			// closing and reports exclusive=lost — it never reconnects.
			exclusiveKeeper = keeper
			keeper.watchExclusive(diagnostics)
		}
	}

	scope, err := backend.Create(ctx, scopeID)
	if err != nil {
		return confineAttemptOutcome{result: result, scopeID: scopeID}, confineUnavailable(sliceName, fmt.Errorf("create scope: %w", err))
	}
	var started atomic.Bool
	var interrupted atomic.Bool
	var cleanupOnce sync.Once
	cpuWeightStop := func() {}
	cleanupConfirmed := false
	cleanupWithWait := func(wait time.Duration) bool {
		cleanupOnce.Do(func() {
			cpuWeightStop()
			cleanupConfirmed = cleanupConfineScopeWithWait(scope, started.Load() || interrupted.Load(), wait)
		})
		return cleanupConfirmed
	}
	cleanup := func() { cleanupWithWait(2 * time.Second) }
	defer cleanup()
	if delegation.cpuWeight {
		config := confineCPUWeightConfig()
		if deps.writeScopeCPUWeight(scope, config.Start) {
			result.Status.CPUWeight = ConfineCPUWeightAging
			result.Status.CPUWeightCurve = config.curve()
			cpuWeightStop = startCPUWeightDecay(scope, config.Steps, deps.writeScopeCPUWeight)
		}
	}

	var commandMu sync.RWMutex
	var command *confineCommand
	deliver := func(sig os.Signal) error {
		commandMu.RLock()
		defer commandMu.RUnlock()
		if command == nil {
			return nil
		}
		return command.signal(sig)
	}
	// AIRA-70 finding #1: a signal delivered to the supervisor itself used to
	// leave no trace anywhere -- no log line, and a trailer identical to a clean
	// run's. It is now witnessed here and named on the trailer.
	//
	// The witness is recorded, and the line written, BEFORE interrupted/cleanup.
	// Both orderings matter: cleanup() blocks for up to 2s in waitEmpty, and it
	// is the step that actually kills the job, so recording afterwards would
	// race the very wait this witness is read against. Recording first gives the
	// happens-before edge the trailer relies on -- supervisorSignalMu unlock ->
	// cleanup -> child dies -> cmd.Wait returns -> the snapshot's Lock. Only the
	// FIRST signal is kept: it is the one that caused the teardown, and a
	// follow-up Ctrl-C on an already-dying job is noise.
	//
	// runEnded is the CUT-OFF (build-review round 3, P1). The handler stays live
	// through readUsage, reportPeak and the teardown attestation -- seconds,
	// after the child is already dead. A signal arriving there terminated
	// nothing, so past the cut-off the handler records no witness and, crucially,
	// does NOT tear the scope down: doing so would remove the cgroup out from
	// under readUsage and silently degrade an honest verdict to `unevaluated`.
	// The deferred cleanup() still runs moments later, so the scope is torn down
	// either way; only the timing changes. The signal is still forwarded, and
	// still logged -- with wording that says what actually happened.
	var supervisorSignalMu sync.Mutex
	var supervisorSignal os.Signal
	runEnded := false
	stopSignalHandler := forwardConfineSignals(signalEvents, deliver, func(received os.Signal) {
		supervisorSignalMu.Lock()
		late := runEnded
		first := !late && supervisorSignal == nil
		if first {
			supervisorSignal = received
		}
		supervisorSignalMu.Unlock()
		if late {
			_, _ = fmt.Fprintf(diagnostics, "\nconfine: received %s after the job had already ended; scope %s is being torn down anyway\n",
				confineSignalName(received), scopeID)
			return
		}
		// TEARDOWN FIRST, log second (build-review round 4). `diagnostics` is the
		// confineLockedWriter shared with the child's stderr pump, so on a chatty
		// job writing to a flow-controlled terminal this Fprintf can block on the
		// mutex for as long as the reader is stalled. Gating the kill behind it
		// would make Ctrl-C responsiveness depend on whoever is reading the
		// output. The mutex-guarded witness above still precedes cleanup(), which
		// is what the trailer's happens-before argument actually needs; the log
		// line does not, and it still lands before the trailer either way.
		interrupted.Store(true)
		cleanup()
		if first {
			// "killed" is past tense because cleanup() has already run above;
			// "forwarding" is present tense because forwardConfineSignals does
			// that after this callback returns. Neither tense is decorative --
			// the line must not claim an action that has not happened.
			_, _ = fmt.Fprintf(diagnostics, "\nconfine: received %s; killed scope %s on %s, forwarding to the confined job\n",
				confineSignalName(received), scopeID, sliceName)
		}
	})
	defer func() {
		stopSignalSource()
		stopSignalHandler()
	}()
	if interrupted.Load() {
		return confineAttemptOutcome{result: result, scopeID: scopeID}, confineUnavailable(sliceName, errors.New("interrupted before confined target start"))
	}
	if err := deps.writeOOMGroup(scope); err != nil {
		return confineAttemptOutcome{result: result, scopeID: scopeID}, confineUnavailable(sliceName, fmt.Errorf("set memory.oom.group: %w", err))
	}
	result.Status.OOMGroup = ConfineOOMGroupSet
	// AIRA-121. Enforced containment is claimed HERE and nowhere earlier: the
	// finite-cap gate passed, the scope exists, and memory.oom.group is set, so
	// all three legs of the claim ("a bounded per-job cgroup with a group kill")
	// are established facts. A launch that failed before this point leaves the
	// facet unevaluated rather than asserting a containment it never obtained.
	result.Status.Containment = ConfineContainmentEnforced
	// AIRA-110. memory.swap.max=0, UNCONDITIONALLY and before any cap decision
	// below, because cgroup-v2's memory.max bounds memory and not memory+swap: a
	// scope with only a memory.max is reclaimed into swap instead of being killed
	// (measured: 512 MiB allocated inside a 32 MiB cap, exit status 0, ~520 MiB
	// paged out). AIRA's whole job is protecting a shared machine from
	// uncontrolled memory pressure, and letting a confined job swap defeats it --
	// swap thrash degrades the WHOLE box worse than a clean in-scope OOM-kill,
	// and it is invisible to the reserve ledger and to the peak-RSS history that
	// sizes future reserves. There is deliberately no opt-out flag: a swapping
	// confined job is never the behaviour this primitive promises.
	//
	// Unconditional, rather than paired with the memory.max write further down,
	// because the cap is conditional (an unpinned, non-daemon-admitted launch is
	// deliberately left uncapped) while the swap bound is policy for EVERY
	// confine scope -- an uncapped scope that swaps still evades the slice
	// accounting and still records a deflated peak.
	//
	// Placed immediately after the oom.group write for the ordering reason
	// writeScopeSwapCap documents: that successful memory.* write is the proof
	// that this cgroup HAS the memory controller, so a subsequent ENOENT can only
	// mean the kernel has no swap control rather than no controller at all.
	swapCap, err := deps.writeScopeSwapCap(scope)
	if err != nil {
		return confineAttemptOutcome{result: result, scopeID: scopeID}, confineUnavailable(sliceName, fmt.Errorf("set memory.swap.max: %w", err))
	}
	result.Status.ScopeSwapCap = swapCap
	scopeMemoryMax := request.ScopeMemoryMax
	// AIRA-133. capSource is written by the SAME branch that chooses the cap, so
	// the provenance and the number can never disagree: there is no second
	// derivation to keep in step, and nothing downstream re-infers the source by
	// decoding reserve-basis or by pattern-matching a byte count. Assigned here
	// (rather than left to a switch after the fact) precisely because the branch
	// order below encodes real precedence — --memory-max wins over a declared
	// reserve, which wins over the daemon grant. Since S2a collapsed `--delegate-ram`
	// into an ordinary confine job (spec §4/§16) there is no longer a delegate ceiling
	// branch below these.
	capSource := ""
	if scopeMemoryMax > 0 {
		capSource = ConfineCapSourceMemoryMax
	}
	admitted := admission.state == "immediate" || admission.state == "waited"
	// A PINNED reserve is the user's own declared number (--memory-reserve, or
	// --memory-max, which already set ScopeMemoryMax above) — not an estimate — so
	// it is enforced as the scope cap regardless of how admission resolved: daemon
	// grant, flock fallback, timeout, or unevaluated.
	//
	// This condition used to also require `admission.lock == nil`, which holds
	// ONLY for a daemon grant (admitWithFlock always returns a lock). So the very
	// same command produced a capped scope when the daemon answered and an
	// UNCAPPED one when it did not — daemon restart, transport failure, or the
	// client's own premature deadline. That divergence, not the fallback itself,
	// was the containment gap: an uncapped scope can consume the entire slice and
	// OOM well-behaved neighbours, bounded only by aira.slice's own cap.
	// Deliberately keyed on pinned-ness rather than on admission state, because
	// several launchable outcomes (fallback timeout/unevaluated, or a daemon
	// `unevaluated`) hold no lock yet still create the scope.
	// The MinPinnedScopeCap floor is load-bearing, not defensive padding: the
	// pinned flag is set for ANY positive reserve (see :447), so it does not by
	// itself prove a deliberate cap request, and a token reserve enforced as
	// memory.max contains nothing while killing the job at launch. The existing
	// runner suite caught exactly that — three real-cgroup tests pass
	// MemoryReserve: 1 to enable admission and were killed with "pid absent".
	// Keyed on declaredReserve — provenance AND validity captured from the
	// original request — never on request.MemoryReservePinned, which by here is
	// true for any positive reserve and cannot tell a deliberate cap from a token
	// value, and never on request.MemoryReserve, which by here may be a resolved
	// default rather than anything the caller said. A declared reserve too small
	// to be a real cap was refused up front, so there is no silently-uncapped
	// case left for this branch to hide.
	if capBytes, ok := confineOperatorReserveCap(scopeMemoryMax, declaredReserve, declaredReserveBytes); ok {
		scopeMemoryMax = capBytes
		capSource = ConfineCapSourceMemoryReserve
	}
	// An UNPINNED reserve stays restricted to an ADMITTED (accounted) daemon
	// grant: only that carries a history-derived estimate the daemon has itself
	// validated against Σ(reserve) ≤ cap-headroom. The client-side fallback
	// default is explicitly a guess (DefaultConfineMemoryReserve), and enforcing a
	// guess as a hard cap would OOM-kill jobs that succeed today — which is why
	// the unpinned fallback is deliberately left uncapped rather than
	// conservatively capped. S2a §4/§16: a `--delegate-ram` job is an ordinary
	// confine job and takes exactly these branches — its parent scope is sized for
	// the supervisor and whatever else runs directly in the job, while its pytest
	// workers reserve individually as sibling scopes via worker-admit.
	if scopeMemoryMax <= 0 && admitted && admission.release != nil && admission.reserve > 0 {
		scopeMemoryMax = admission.reserve
		capSource = ConfineCapSourceDaemonReserve
	}
	if scopeMemoryMax > 0 {
		if err := deps.writeScopeMemoryCap(scope, scopeMemoryMax, request.ScopeMemoryHigh, false); err != nil {
			return confineAttemptOutcome{result: result, scopeID: scopeID}, confineUnavailable(sliceName, fmt.Errorf("set scope memory cap: %w", err))
		}
		result.Status.ScopeMemoryMax = floorMemoryPage(scopeMemoryMax)
		result.Status.ScopeMemoryHigh = floorMemoryPage(request.ScopeMemoryHigh)
		// AIRA-133. Recorded only where a cap was actually WRITTEN, so the facet
		// can never describe a cap that does not exist. An enforced cap whose
		// source somehow went unrecorded renders as unevaluated rather than
		// defaulting to either party.
		result.Status.ScopeMemoryCapSource = capSource
		if result.Status.ScopeMemoryCapSource == "" {
			result.Status.ScopeMemoryCapSource = ConfineCapSourceUnevaluated
		}
		result.Status.ScopeMemoryBinding = "ancestor-limited"
		result.Status.ScopeMemoryEffective = maximum
		if result.Status.ScopeMemoryMax < maximum {
			result.Status.ScopeMemoryBinding = "scope-limited"
			result.Status.ScopeMemoryEffective = result.Status.ScopeMemoryMax
		}
	}
	if interrupted.Load() {
		return confineAttemptOutcome{result: result, scopeID: scopeID}, confineUnavailable(sliceName, errors.New("interrupted before confined target start"))
	}

	handshakeRead, handshakeWrite, err := os.Pipe()
	if err != nil {
		return confineAttemptOutcome{result: result, scopeID: scopeID}, confineUnavailable(sliceName, fmt.Errorf("create setup handshake: %w", err))
	}
	defer handshakeRead.Close()
	defer handshakeWrite.Close()
	releaseRead, releaseWrite, err := os.Pipe()
	if err != nil {
		return confineAttemptOutcome{result: result, scopeID: scopeID}, confineUnavailable(sliceName, fmt.Errorf("create setup release gate: %w", err))
	}
	defer releaseRead.Close()
	defer releaseWrite.Close()
	self := strings.TrimSpace(request.SelfPath)
	if self == "" {
		self = "/proc/self/exe"
	}
	// AIRA-102. Container integration happens HERE, at the launch site, for two
	// reasons: scopeMemoryMax is only final by this point (the daemon-estimate cap
	// is assigned above), and the ResourceSignature was already computed from the
	// ORIGINAL argv, so peak-RSS history keys do not fork the day AIRA starts
	// injecting a flag. request.Argv itself is never rewritten -- the durable
	// detached-job record keeps what the caller actually typed.
	// The DECLARED cap, never the resolved scope cap (build review, Fable P0).
	// On an unpinned daemon grant scopeMemoryMax is a peak-RSS estimate, and for
	// docker that estimate tracks the CLI, not the container -- injecting it caps
	// the user's container at tens of megabytes, forever and unrecoverably. Only
	// a number the caller chose may be imposed on their container.
	declaredContainerCap := request.ScopeMemoryMax
	// Mirrors the scope-cap assignment above: a declared --memory-reserve is the
	// scope cap, and so it is also the container cap. S2a collapsed --delegate-ram
	// into an ordinary confine job, so the old `!request.DelegateRAM` guard here
	// was removed with its (now-false) rationale that "under --delegate-ram the
	// scope's own memory.max is the much larger delegate ceiling": post-collapse
	// the scope's memory.max IS the declared reserve (set above at the same
	// `scopeMemoryMax <= 0 && declaredReserve` branch), so `--delegate-ram
	// --memory-reserve 512M -- podman run img` now injects `--memory=536870912`
	// exactly like its non-delegate twin, matching the scope it runs in rather
	// than diverging from it.
	if declaredContainerCap <= 0 && declaredReserve {
		declaredContainerCap = declaredReserveBytes
	}
	containerInjection := containerPlan.Inject(request.Argv, declaredContainerCap)
	if containerPlan.Detected() {
		result.Status.Container = containerInjection.Placement
		// The ledger charge is real only on a daemon grant, which is exactly what a
		// non-nil admission.release now witnesses: since S13 deleted the flock fallback,
		// the only admissionResult carrying a release is a real daemon grant (the keeper
		// lease). This is the SAME predicate the scope-cap assignment above uses.
		ledgerCharged := admitted && admission.release != nil
		result.Status.ContainerMemory = ContainerMemoryFacet(containerPlan, containerInjection, containerReserveSkip, ledgerCharged)
		for _, advisory := range ContainerAdvisories(containerPlan, containerInjection, scopeMemoryMax, result.Status.ReserveBasis) {
			_, _ = fmt.Fprintln(diagnostics, advisory)
		}
	}
	setupArgv, err := confineSetupArgv(containerInjection.Argv)
	if err != nil {
		return confineAttemptOutcome{result: result, scopeID: scopeID}, err
	}
	stdin, stdout := request.Stdin, request.Stdout
	if stdin == nil {
		stdin = os.Stdin
	}
	if stdout == nil {
		stdout = os.Stdout
	}
	cmd := exec.CommandContext(ctx, self, setupArgv...)
	// The one resolved self binary the child's AIRA verbs are invoked through:
	// worker-admit (and confine-reserve) are verbs on it. Never export
	// /proc/self/exe to a child process (RANT-147/149/185).
	reserveCommand := ""
	if request.DelegateRAM {
		reserveCommand = resolveAitestCommand(self)
		if reserveCommand == "" && diagnostics != nil {
			_, _ = fmt.Fprintln(diagnostics, "confine: aitest disabled: could not resolve aira executable path without /proc/self/exe")
		}
	}
	// AIRA-115. `path`, not `sliceName`: it is the RESOLVED slice cgroup path this
	// job was admitted against (admitConfine passes exactly this value as its
	// memorySlice), so a confine-reserve sub-reservation taken inside the job
	// lands in its parent's OWN daemon queue. A bare slice name would instead be
	// re-resolved from the DAEMON's cgroup ancestry, which for a slice that is not
	// on the daemon's own path resolves elsewhere or not at all.
	//
	// It is published under pylib.ConfineParentSliceEnv, NOT AIRA_CONFINE_SLICE:
	// this absolute path is an emitted coordinate, and putting it in the
	// operator's explicit-slice input would make every nested `aira confine` treat
	// it as a declared --slice. See pylib.ConfineParentSliceEnv.
	cmd.Env = pylib.AppendConfineChildEnvironment(confineEnvironment(request.Env), scopeID, path)
	if !request.NoCPUEnv && (!request.DelegateRAM || request.CPUSet) {
		cmd.Env = AppendConfineCPUEnvironment(cmd.Env, max(int64(1), cpuReserved))
	} else {
		cmd.Env = StripConfineCPUEnvironment(cmd.Env)
	}
	// AIRA-121 requirement 7, as AIRA-123 settled it: AitestBackendCanFunction is
	// THE one gate on publishing the AIRA_AITEST_* coordinates, and it now also
	// names the backend. It is trivially true on this (real) path -- the shim
	// path never reaches here -- and is called anyway so that the gate has
	// exactly one name and one home.
	if _, backendOK := AitestBackendCanFunction(ConfineModeReal); request.DelegateRAM && backendOK {
		// aitest is only meaningful for a delegate-RAM launch (worker-admit
		// grants first-class sibling worker scopes under THIS job's slice); every
		// other launch gets no aitest coordinates at all, mirroring the
		// delegate-RAM gate on reserveCommand immediately above (the SAME resolved
		// self binary the worker-admit verb is invoked through).
		// scope.Reference() is THIS job's real outer scope, handed down directly:
		// the supervisor consumes it from its environment (S2a), rather than an
		// `aitest-bootstrap` verb rediscovering it from the supervisor's own
		// current cgroup. AitestAdmissionSubScope names the per-worker admission
		// grade this real launch backs — enforced cgroup sub-scopes.
		// parentCapFinite: a finite scope memory.max was written (997) above, so
		// the daemon-down fallback pool must cap at one unconfined worker rather
		// than group-OOM the parent-sized scope.
		cmd.Env = pylib.AppendAitestChildEnvironment(cmd.Env, request.RuntimeDir, diagnostics, reserveCommand, scope.Reference(), AitestAdmissionSubScope, scopeMemoryMax > 0, repoID)
		cmd.Env = pylib.AppendAitestLearnedOverhead(cmd.Env, admission.learnedWorkerOverheadBytes)
	} else {
		// Strip unconditionally, not just skip appending (Fable build-review,
		// final gate): AppendAitestChildEnvironment was previously called
		// ONLY inside the branch above, so a non-delegate launch's cmd.Env
		// kept whatever AIRA_AITEST_* coordinates it inherited from ITS OWN
		// parent process untouched -- e.g. a shell or test inside a
		// delegate-RAM aitest job launching `aira confine -- ...` without
		// --delegate-ram would hand its child stale coordinates pointing at
		// the outer job's (possibly since-deleted) extraction dir and relay
		// binary. Mirrors StripCoordinationEnvironment's own unconditional
		// strip on every confine launch (runner_linux.go).
		cmd.Env = pylib.StripAitestEnvironment(cmd.Env)
	}
	// AIRA-101. An exclusive launch STAMPS its own scope id. A non-exclusive one
	// leaves whatever it inherited INTACT: the entire process tree below a holder
	// must carry the token.
	//
	// Set UNCONDITIONALLY here rather than through AppendConfineChildEnvironment:
	// exclusivity is a property of THIS launch, not of the coordination
	// coordinates that helper owns, and an attestation that silently vanished
	// under some configurations would be worse than none at all, because a
	// benchmark checking for it would then refuse to run for entirely the wrong
	// reason.
	//
	// An earlier revision STRIPPED an inherited token on a non-exclusive launch,
	// reasoning that the attestation would be "false" for such a job. That
	// deadlocked the holder against its own hold at depth three: H --exclusive →
	// N1 `aira confine -- make X` inherits the token and is admitted, but its
	// CHILD environment had the token removed, so N2 `aira confine -- pytest` from
	// that Makefile sent no token, was blocked by H's own hold, waited its full
	// max_wait, and H stalled on N2 while the slice stayed held against every
	// other session on the machine. CLAUDE.md's own "confine every heavy command"
	// rule makes that depth entirely ordinary (found by build review).
	//
	// The reasoning it replaces was also just wrong: a job running inside a live
	// hold IS running exclusively. And a STALE token is harmless by construction —
	// belongsToHolder matches only the LIVE holder's unique scope id, so a token
	// from a finished holder matches nothing and grants nothing.
	if request.Exclusive {
		cmd.Env = setEnvKeyValue(cmd.Env, ExclusiveHolderEnv, scopeID)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, diagnostics
	cmd.ExtraFiles = []*os.File{handshakeWrite, releaseRead}
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: scope.FD()}
	commandMu.Lock()
	command = &confineCommand{cmd: cmd}
	commandMu.Unlock()
	if interrupted.Load() {
		return confineAttemptOutcome{result: result, scopeID: scopeID}, confineUnavailable(sliceName, errors.New("interrupted before confined target start"))
	}
	if err := deps.start(command); err != nil {
		return confineAttemptOutcome{result: result, scopeID: scopeID}, confineUnavailable(sliceName, fmt.Errorf("start in scope: %w", err))
	}
	started.Store(true)
	_ = handshakeWrite.Close()
	_ = releaseRead.Close()

	abortStarted := func(cause error) (confineAttemptOutcome, error) {
		_ = releaseWrite.Close()
		_ = scope.Kill()
		if child := command.Process(); child != nil {
			_ = child.Kill()
		}
		_ = command.cmd.Wait()
		return confineAttemptOutcome{result: result, scopeID: scopeID}, confineUnavailable(sliceName, cause)
	}
	if interrupted.Load() {
		return abortStarted(errors.New("interrupted before confined target release"))
	}

	handshake, handshakeErr := awaitConfineHandshake(deps, handshakeRead)
	if handshakeErr != nil {
		if interrupted.Load() {
			handshakeErr = errors.New("interrupted before confined target release")
		}
		return abortStarted(handshakeErr)
	}
	if handshake.applied() {
		result.Status.Priorities = ConfinePrioritiesApplied
	}
	pid := command.Process().Pid
	members, memberErr := scope.Members()
	if memberErr != nil {
		return abortStarted(fmt.Errorf("verify scope membership: %w", memberErr))
	}
	if !containsPID(members, pid) {
		return abortStarted(fmt.Errorf("verify scope membership: pid %d absent", pid))
	}
	bootID, bootErr := currentBootID()
	identity := PIDIdentity{PID: pid, StartTick: processStartTick(pid), BootID: bootID}
	if bootErr != nil || identity.StartTick == 0 {
		if bootErr == nil {
			bootErr = errors.New("process start tick unavailable")
		}
		return abortStarted(fmt.Errorf("verify process identity: %w", bootErr))
	}
	result.Status.Scope = ConfineScopePlaced
	// Placement is PROVEN here — the child started and was verified to be a member
	// of the scope — so this is the first instant at which "running" is a fact
	// rather than a guess. AIRA-22's detached status distinguishes `admitting`
	// from `running` on exactly this observation, because a live supervisor can
	// legitimately sit in the admission queue for hours and reporting that as
	// "running" would tell an operator something false. No error return: nothing
	// remains to abort.
	if request.OnPlaced != nil {
		request.OnPlaced(confineLaunchInfo(scopeID, sliceName, maximum))
	}
	monitorStop := make(chan struct{})
	monitorResult := make(chan scopeMonitorResult, 1)
	go monitorScopeMembership(scope, identity, members, monitorStop, monitorResult)
	if interrupted.Load() {
		close(monitorStop)
		<-monitorResult
		return abortStarted(errors.New("interrupted before confined target release"))
	}
	// AIRA-138. The CPU baseline is read HERE: after the membership and identity
	// verification above, and BEFORE the release write below.
	//
	// Not earlier, and the reason is the one invariant AIRA-136 established —
	// every error is in the LATE direction, never the early one. confine re-execs
	// itself as `aira confine-setup` INSIDE the scope; that shim parses args,
	// verifies its cgroup, applies oom_score_adj/nice/ionice and writes the
	// handshake, all inside the scope and therefore charged to cpu.stat. A
	// baseline read before cmd.Start() would charge the shim's setup cost to the
	// job's budget, making the bound fire EARLY. Reading here, while the shim is
	// blocked on the release pipe, excludes it.
	//
	// The residual is stated rather than claimed absent: the shim's post-release
	// path — one read(2) return and an execve — is still charged. That is
	// microseconds against a budget measured in minutes, and it is the one
	// remaining early-direction term in this design.
	var cpuBaseline time.Duration
	var cpuBaselineOK bool
	if request.CPUTimeout > 0 {
		cpuBaseline, cpuBaselineOK = readCgroupCPUFn(scope.Reference())
	}
	if n, writeErr := releaseWrite.Write([]byte{1}); writeErr != nil || n != 1 {
		close(monitorStop)
		<-monitorResult
		if writeErr == nil {
			writeErr = io.ErrShortWrite
		}
		return abortStarted(fmt.Errorf("release confined target: %w", writeErr))
	}
	_ = releaseWrite.Close()
	stopAnonSampler := startMemoryAnonSampler(scope, deps.readAnonBytes)
	defer func() { _ = stopAnonSampler() }()
	// AIRA-281. Wall time starts at the successful release write: it excludes the
	// admission wait and the setup handshake, for the same reason the job bounds
	// do (a clock started at invocation would report time the job never had).
	releasedAt := time.Now()
	// AIRA-138. The wait moves behind a channel so ONE select can race it against
	// ONE deadline source. waitConfineCommand itself is unchanged and still shared
	// with the shim path.
	waitCh := make(chan confineWaitOutcome, 1)
	go func() {
		exit, term := waitConfineCommand(cmd)
		waitCh <- confineWaitOutcome{Exit: exit, Termination: term}
	}()
	var (
		fired               deadlineFire
		deadlineFired       bool
		deadlineAttempt     confineKillResult
		deadlineKillErr     error
		deadlineNotExecuted bool
		outcome             confineWaitOutcome
	)
	deadlines := startDeadlineSource(deadlineConfig{
		Wall: request.Timeout, CPU: request.CPUTimeout,
		CPUBase: cpuBaseline, CPUBaseOK: cpuBaselineOK,
		ScopePath: scope.Reference(), Interval: cpuBudgetSampleInterval,
		ReadCPU: readCgroupCPUFn,
	})
	if deadlines == nil {
		// No bound requested: a bare receive, byte-for-byte the behaviour this
		// path had before AIRA-138.
		outcome = <-waitCh
	} else {
		select {
		case outcome = <-waitCh:
		case fired = <-deadlines.C:
			deadlineFired = true
			deadlineAttempt, deadlineKillErr = killConfineScope(ctx, scope)
			// AIRA-126's half (b), transplanted: the deadline can fire against a
			// scope the leader has ALREADY left, with the child's own real exit
			// sitting unread in waitCh. When no signal was provably emitted and the
			// leader is proved dead at that instant, the established facts are the
			// child's own exit and the ABSENCE of any delivered kill, and this
			// launch reports those instead of a termination that did not happen.
			deadlineNotExecuted = decideConfineDeadlineNotExecuted(deadlineKillErr, deadlineAttempt, processLive(identity))
			// ACT FIRST, LOG SECOND, exactly as the supervisor-signal handler
			// documents: `diagnostics` is the confineLockedWriter shared with the
			// child's stderr pump and can block behind a stalled reader, so the kill
			// above must never be gated on this write.
			_, _ = fmt.Fprintf(diagnostics, "\n%s\n", formatConfineDeadlineAdvisory(fired, scopeID, sliceName,
				deadlineAttempt, deadlineKillErr, deadlineNotExecuted))
			if deadlineNotExecuted {
				select {
				case outcome = <-waitCh:
				case <-time.After(confineArbitrationWaitBound):
					// The bound expired. Degrade to `fired-unevaluated`, never to a
					// kill claim, and still drain: the child is this process's own
					// and cmd.Wait() is the only way to reap it.
					deadlineNotExecuted = false
					outcome = <-waitCh
				}
			} else {
				// Arms A and C drain unconditionally and without a bound. Not
				// draining would leak a zombie and lose the exit code.
				outcome = <-waitCh
			}
		}
		// halt joins the source goroutine so no sampler outlives this launch. After
		// a fire the goroutine has already returned; a fire that lost the select
		// sits in the buffered channel and is discarded with the source.
		deadlines.halt()
	}
	exitCode, termination := outcome.Exit, outcome.Termination
	attemptWallElapsed := time.Since(releasedAt)
	// AIRA-138 §5.4. The exit code stays a PASS-THROUGH of the job's own, on every
	// arm. confine's exit code is a hard contract every Makefile on this box
	// depends on, and confine reserves error returns for "the confinement could
	// not be established" — a job that WAS confined and then hit its bound is not
	// a confinement failure. The trailer facets carry "a bound fired" instead.
	result.Exit = exitCode
	// Snapshot on the very next statement, and close the cut-off in the same
	// critical section: from here on the handler records nothing and tears
	// nothing down, so neither the verdict nor the counters readUsage is about
	// to read can be changed by a signal that terminated nothing.
	supervisorSignalMu.Lock()
	terminatedBySignal := supervisorSignal
	runEnded = true
	supervisorSignalMu.Unlock()
	maxAnonBytes := stopAnonSampler()
	usage := deps.readUsage(scope.Reference())
	if usage.PeakRSS != nil && *usage.PeakRSS <= 0 {
		usage.PeakRSS = nil
	}
	result.Status.PeakRSS = usage.PeakRSS
	result.Status.CPUUser = usage.CPUUser
	result.Status.CPUSys = usage.CPUSys
	result.Status.CPUUserUsec = usage.CPUUser
	result.Status.CPUSystemUsec = usage.CPUSys
	oom := usage.OOMKill != nil && *usage.OOMKill > 0
	result.Status.OOMKilled = oom
	oomAttribution := classifyConfineOOM(usage)

	// AIRA-225 + AIRA-383: establish scope integrity, termination verdict, and
	// rusage BEFORE reportPeak so escaped/migrated scopes never poison
	// confine_peak_history and sub-5ms single-process runs have RusageMaxRSS ready.
	close(monitorStop)
	monitorSummary := <-monitorResult
	teardown := attestScopeTeardown(ctx, scope, pid, 2*time.Second)
	integrity, _ := classifyLaunchScopeIntegrity(launchScopeFacts{
		ScopeVerified: true, PlacementGuaranteed: true, IdentityValid: true, WaitObserved: true,
		ScopePath: scope.Reference(), Monitor: monitorSummary, Teardown: teardown,
	})
	result.Status.ScopeIntegrity = integrity
	if observation := escapedObservation(scope.Reference(), monitorSummary.Escape, teardown.Escape); observation != nil {
		result.Status.DescendantEscape = &DescendantEscapeEvidence{PIDIdentity: observation.Identity, Cgroup: observation.Cgroup}
	}
	deadlineKillKind := deadlineKindUnset
	if deadlineFired && deadlineAttempt.Started {
		deadlineKillKind = fired.Kind
	}
	result.Status.TerminatedBy = classifyConfineTermination(termination, usage, terminatedBySignal, deadlineKillKind)
	applyConfineRusage(&result.Status, releasedAt, termination)

	// Sub-5ms single-process fallback (P1-1): exit_mm() drops memory.stat anon to 0
	// before wait4() returns. When the sampler caught >0, use that high-water mark;
	// otherwise fall back to min(memory.peak, rusage_maxrss) ONLY when the scope had
	// no descendants; otherwise leave AnonPeakBytes nil (SQL NULL, never 0).
	if maxAnonBytes > 0 {
		anonVal := maxAnonBytes
		result.Status.AnonPeakBytes = &anonVal
	} else if !monitorSummary.HadDescendants &&
		usage.PeakRSS != nil && *usage.PeakRSS > 0 &&
		result.Status.RusageMaxRSS != nil && *result.Status.RusageMaxRSS > 0 {
		anonVal := min(*usage.PeakRSS, *result.Status.RusageMaxRSS)
		result.Status.AnonPeakBytes = &anonVal
	}

	finalEstablished := usage.CPUUser != nil && usage.CPUSys != nil
	var finalConsumed time.Duration
	var cpuTotalUS *int64
	if finalEstablished {
		sumUS := *usage.CPUUser + *usage.CPUSys
		cpuTotalUS = &sumUS
		total := time.Duration(sumUS) * time.Microsecond
		finalConsumed = decideFinalCPUConsumed(total, cpuBaseline, cpuBaselineOK)
	}
	killedByCPUBudget := deadlineFired && fired.Kind == deadlineKindCPU && deadlineAttempt.Started
	cpuUnenforced := decideCPUBudgetUnenforced(request.CPUTimeout, killedByCPUBudget, finalConsumed, finalEstablished)
	result.Status.TimeoutBudget = request.Timeout
	result.Status.Timeout = decideConfineDeadlineState(request.Timeout > 0,
		deadlineFired && fired.Kind == deadlineKindWall,
		deadlineAttempt, deadlineKillErr, deadlineNotExecuted, false)
	result.Status.CPUTimeoutBudget = request.CPUTimeout
	result.Status.CPUTimeout = decideConfineDeadlineState(request.CPUTimeout > 0,
		deadlineFired && fired.Kind == deadlineKindCPU,
		deadlineAttempt, deadlineKillErr, deadlineNotExecuted, cpuUnenforced)
	if request.Exclusive && exclusiveKeeper != nil && exclusiveKeeper.exclusiveWasLost() {
		result.Status.Exclusive = ConfineExclusiveLost
	}

	wallMS := (deps.monoNow() - admitReturned).Milliseconds()
	if wallMS < 0 {
		wallMS = 0
	}

	// Tear down the scope and release the admission lease immediately BEFORE
	// post-exit telemetry RPCs (reportPeak, reportConfineRun) and trailer writes
	// so queued peers wake as soon as the scope is empty and removed. Only skip
	// cleanup's wait when emptiness was already observed (or teardown waited
	// cleanly), and only release early once the scope is confirmed empty/removed.
	cleanupWait := 2 * time.Second
	if teardown.Empty || (teardown.Waited && !teardown.Gap) {
		cleanupWait = 0
	}
	if cleanupWithWait(cleanupWait) {
		releaseAdmission()
	}

	peakAcknowledged := false
	if signature != "" && shouldRecordConfinePeak(oom, termination, terminatedBySignal, exitCode, integrity, usage.PeakRSS) {
		reportCtx, cancelReport := context.WithTimeout(context.Background(), 250*time.Millisecond)
		budget, budgetBasis := ConfineBudgetTerm(result.Status)
		peakAcknowledged = deps.reportPeak(reportCtx, request, ConfinePeakReport{
			Signature: signature, CommandKey: commandKey, Peak: usage.PeakRSS, AnonPeak: result.Status.AnonPeakBytes,
			CPUUS: cpuTotalUS, OOM: oom,
			Budget: budget, BudgetBasis: budgetBasis,
			WallMS: &wallMS, WaitMS: waitMS, StartedAtMS: &startedAtMS, Repo: repoID,
		}) == nil
		cancelReport()
	}

	if scopeID != "" {
		waitedVal := admission.waitedMS
		if waitMS != nil {
			waitedVal = *waitMS
		}
		booked := result.Status.BookedBytes
		if booked <= 0 {
			booked = result.Status.ReserveBytes
		}
		timedOut := strings.HasPrefix(result.Status.TerminatedBy, ConfineTerminatedDeadlinePrefix) ||
			ConfineDeadlineDidFire(result.Status.Timeout) || ConfineDeadlineDidFire(result.Status.CPUTimeout)
		admitOutcome := result.Status.AdmissionState
		if admitOutcome == "" {
			admitOutcome = string(result.Status.Admission)
		}
		reportConfineRunBestEffort(deps, request, ConfineRunReport{
			ScopeID:           scopeID,
			ParentScopeID:     parentScopeID,
			Owner:             normalizedOwner,
			Repo:              normalizeRunRepo(repoID),
			WorktreeID:        worktreeID,
			TicketID:          request.Ticket,
			Phase:             request.Phase,
			Label:             request.Label,
			CommandKey:        result.Status.CommandKey,
			ArgvPreview:       argvPreview,
			EnqueuedAtMS:      enqueuedAtMS,
			StartedAtMS:       startedAtMS,
			EndedAtMS:         deps.wallNow().UnixMilli(),
			WaitMS:            waitedVal,
			WallMS:            wallMS,
			AdmitOutcome:      admitOutcome,
			WaitReason:        waitReason,
			Containment:       "enforced",
			ScopeIntegrity:    string(integrity),
			ExitCode:          exitCode,
			OOMKilled:         oom,
			TimedOut:          timedOut,
			TerminatedBy:      result.Status.TerminatedBy,
			BookedBytes:       booked,
			CapBytes:          result.Status.ScopeMemoryMax,
			CPUReserved:       cpuReserved,
			ReserveBasis:      result.Status.ReserveBasis,
			AnonPeakBytes:     result.Status.AnonPeakBytes,
			CgroupPeakBytes:   result.Status.PeakRSS,
			CPUUserUS:         result.Status.CPUUser,
			CPUSysUS:          result.Status.CPUSys,
			RusageMaxRSSBytes: result.Status.RusageMaxRSS,
		})
	}

	return confineAttemptOutcome{
		result:           result,
		scopeID:          scopeID,
		peakAcknowledged: peakAcknowledged,
		wallElapsed:      attemptWallElapsed,
		cpuConsumed:      finalConsumed,
		cpuEstablished:   finalEstablished,
		diagnostics:      diagnostics,
		usage:            usage,
		oom:              oom,
		oomAttribution:   oomAttribution,
		exitCode:         exitCode,
	}, nil
}

// maybeSendFailfastTrip fires the AIRA-247 fail-fast trip to the daemon when a
// --fail-fast task has FAILED. It is called ONLY from the ci-shim path
// (confineShim): fail-fast takes effect only in shim mode, where the daemon acts
// on the trip; a real-cgroup daemon gates it to a no-op, so the real path never
// sends one.
//
// Guards: the job opted in (FailFast), it FAILED (exitCode != 0), and it was NOT
// itself a fail-fast victim — a cancelled sibling must not re-trip (the daemon
// latch is idempotent, but this spares a redundant slice-wide re-sweep). Sent with
// a BACKGROUND context (the job's own ctx may already be cancelled) and
// best-effort: a transport error is logged to the job's diagnostics and nothing
// more, since the caller has no live job left to gate on it. It is safe against a
// late SIGUSR1 from the daemon's own sweep reaching this supervisor, because the
// caller invokes it strictly AFTER runEnded — past the witness cut-off — so the
// sweep can never restamp this job's own verdict.
func maybeSendFailfastTrip(deps confineDeps, request ConfineRequest, terminatedBy string, exitCode int, sliceName, scopeID string, diagnostics io.Writer) {
	if !request.FailFast || exitCode == 0 || deps.sendFailfastTrip == nil {
		return
	}
	// A job that did not FAIL on its own account never trips the cohort:
	//   - failfast-cancelled: it is a VICTIM of a trip, not a trigger (re-tripping
	//     would fire a redundant slice-wide re-sweep);
	//   - supervisor-signal:*: an operator/Batch SIGINT/SIGTERM tore it down — that
	//     is a teardown, not "a --fail-fast task failed" (the owner's spec), so it
	//     must not abort every sibling in the cohort.
	// A genuine failure (normal non-zero exit, an OOM, a crash, a deadline kill)
	// still trips.
	if terminatedBy == ConfineTerminatedFailfastCancelled ||
		strings.HasPrefix(terminatedBy, ConfineTerminatedSupervisorSignalPrefix) {
		return
	}
	tripCtx, cancel := context.WithTimeout(context.Background(), confineFailfastTripTimeout)
	defer cancel()
	if err := deps.sendFailfastTrip(tripCtx, request.AdmitSocketPath, sliceName, scopeID); err != nil {
		_, _ = fmt.Fprintf(diagnostics, "\nconfine: fail-fast trip not delivered to the daemon: %v\n", err)
	}
}

// confineOwnCapAdviceWarranted reports whether "job OOM-killed at its memory
// cap" is a claim this scope's counters actually support (AIRA-102).
//
// It fires only when the OOM killer demonstrably killed OUR processes, and is
// suppressed only when the counters POSITIVELY establish that an ancestor's
// limit fired instead (the AIRA-27 slice-collateral shape), where "raise your
// cap" is the wrong advice. An unreadable own-limit counter still warrants the
// advice: we know this job was OOM-killed, and withholding useful guidance over
// an unknown refinement would trade a false claim for an unhelpful silence.
//
// The case it newly EXCLUDES is the one this ticket is about: a DESCENDANT
// (a container at its own --memory) OOM-killed while nothing of ours died.
func confineOwnCapAdviceWarranted(usage cgroupUsage) bool {
	killed, evaluated := usage.LocalOOM()
	if !killed || !evaluated {
		return false
	}
	own, ownEvaluated := usage.OwnLimitOOM()
	// A POSITIVE own-limit declaration is required, not merely the absence of a
	// negative one (build review, Sol P1). An unreadable `memory.events.local`
	// `oom` counter cannot establish that OUR cap was the binding one, and the
	// phrase "OOM-killed at its memory cap <cap>" asserts exactly that. Such a
	// run is NOT left silent: formatConfineOOMAttributionAdvisory speaks for it
	// instead, with the same actionable advice minus the unsupported claim.
	return ownEvaluated && own
}

// formatConfineOOMAttributionAdvisory speaks for every OOM attribution EXCEPT
// own-limit, which formatConfineReserveAdvisory already owns and whose wording
// is unchanged. Each line states exactly what the counters establish and no
// more; none of them claims a cap value, so none is gated on having one.
//
// covers: AIRA-102
func formatConfineOOMAttributionAdvisory(verdict string, attribution ConfineOOMAttribution, usage cgroupUsage) string {
	// Deliberately silent where the existing advisories already speak, so an
	// operator never gets two overlapping explanations of one event:
	//   - the `oom` verdict is owned by formatConfineOOMLimitAdvisory, which
	//     already names own-limit versus ancestor and is already honestly silent
	//     when the local counter is unreadable;
	//   - the unattributed-SIGKILL verdict is owned by
	//     formatConfineTerminationAdvisory, which already notes a descendant OOM.
	// The gap they both leave -- and the one AIRA-102 makes routine -- is an OOM
	// BENEATH this scope on a job that ended any other way, which is exactly what a
	// container hitting its own --memory looks like: podman exits 0, so the job's
	// verdict is `normal` and every existing line stays quiet.
	// The `oom` verdict's own-limit and ancestor attributions are already owned
	// by formatConfineOOMLimitAdvisory, and the unattributed-SIGKILL verdict by
	// formatConfineTerminationAdvisory -- speaking here too would duplicate them.
	// The ONE exception is an `oom` verdict whose attribution is unestablished:
	// formatConfineOOMLimitAdvisory is deliberately silent there, and since
	// confineOwnCapAdviceWarranted now also declines that case, staying quiet
	// would leave a genuine OOM with no explanation at all.
	if verdict == ConfineTerminatedUnattributedSIGKILL {
		return ""
	}
	if verdict == ConfineTerminatedOOM && attribution != ConfineOOMUnestablished {
		return ""
	}
	kills := int64(0)
	if usage.OOMKill != nil {
		kills = *usage.OOMKill
	}
	switch attribution {
	case ConfineOOMDescendant:
		// Deliberately worded as what the counters establish. "this scope's own
		// limit did not fire" would be a stronger claim than the evidence
		// supports: a max-breach can be DECLARED while killing nothing.
		return fmt.Sprintf("confine: memory.events records %d OOM kill(s) beneath this scope (a descendant's own limit, e.g. a container's --memory); the OOM killer killed nothing belonging to this scope itself", kills)
	case ConfineOOMAncestor:
		return fmt.Sprintf("confine: %d OOM kill(s) took this job's processes, but this scope's own limit did not declare the breach — an ancestor's cap fired (e.g. the slice) and this job was the collateral; raising this job's own cap would not have prevented it", kills)
	case ConfineOOMUnestablished:
		return fmt.Sprintf("confine: %d OOM kill(s) occurred under this scope; whose limit fired could not be "+
			"established from this scope's local counters, so this was either this scope's own cap or an "+
			"ancestor's (the shared slice). If it was this job's own, raise --memory-max (or --memory-reserve); "+
			"if an ancestor's, the slice was over-committed and raising this job's cap will not help.", kills)
	default:
		return ""
	}
}

// formatConfineReserveAdvisory names the next step an OOM at this scope's own
// cap actually warrants. AIRA-133 made that step depend on capSource, because
// the generic "raise the cap" wording it used to emit was wrong for the common
// case: most confine jobs are killed at a cap AIRA ESTIMATED, and for those the
// correct action is to re-run the identical command — the OOM has by now been
// recorded against the command's own signature and the next admission is sized
// higher with no operator action at all. Telling an operator to raise a flag
// they never set sent a real session hunting a limit it could not find.
//
// The source is the recorded provenance of the cap that was written, never a
// guess: an unevaluated source gets the original source-agnostic wording, which
// names both possibilities rather than picking one.
//
// AIRA-184 sharpened the ESTIMATED-cap case, which cap-source could already
// name but only implicitly. The reported incident is a job killed ~12 KiB over
// a cap AIRA itself had estimated, on a slice with tens of GiB spare, whose only
// stated remedy was "re-run and it will be sized higher" — true, but it leaves
// the reader to work out both that the number was never theirs and what to pin
// instead. Three things are now said outright: that the cap was an AUTO-ESTIMATE
// rather than an operator pin, what the slice's own cap is, and a concrete
// --memory-reserve to pin now.
//
// sliceCapBytes is the slice's own finite cap (ConfineStatus.CapBytes, the
// figure deps.readCap established before the launch). What it supports is one
// precise claim — whether the enforced cap had room ABOVE it inside the slice —
// and the wording never goes past that. In particular it is NOT a claim that
// the slice was idle at kill time: what the slice's other jobs were holding is
// the daemon's ledger to know, is not established here, and a post-kill read
// would in any case measure a slice this job's own memory has already left. An
// unestablished slice cap (0) is reported as unevaluated rather than assumed
// roomy, so no run gets a fabricated headroom claim.
//
// The same bound governs what a slice cap TOO SMALL for the suggested pin may
// say, and the AIRA-184 build review found the first attempt over it. Every
// daemon-reserve outcome therefore KEEPS the re-run advice — it is the one
// remedy that needs no operator action, and this side of the branch is not
// entitled to withdraw it. What the comparison withdraws is the PIN, which is
// all it establishes: a pin the slice cannot hold is not one to hand over.
// Whether the identical re-run is itself refused is admission's to decide and
// not this client's to assert — see the branch's own comment for why the two
// conditions are not the same one.
func formatConfineReserveAdvisory(scopeMemoryMax int64, peakRSS *int64, oom bool, capSource string, sliceCapBytes int64, peakAcknowledged bool) string {
	if scopeMemoryMax <= 0 {
		return ""
	}
	peak := "unknown"
	if peakRSS != nil {
		peak = FormatConfineBytes(*peakRSS)
	}
	// recorded: the daemon acknowledged a report that carried a known, positive
	// peak -- the only record admission escalates from (RecordConfinePeak stores an
	// OOM with an unknown peak as NULL, and admit.go escalates only from
	// MaxOOMPeak > 0). Even then the next run is NOT promised a higher reserve: the
	// escalation can be clamped to the slice's fit or refused E_ADMIT_TOO_LARGE.
	recorded := peakAcknowledged && peakRSS != nil && *peakRSS > 0
	if oom {
		head := fmt.Sprintf("confine: job OOM-killed at its memory cap %s (peak RSS %s)", FormatConfineBytes(scopeMemoryMax), peak)
		switch capSource {
		case ConfineCapSourceMemoryMax:
			// The operator's own number. Re-running changes nothing here, and
			// saying so is the whole point: the auto case below tells the reader
			// to re-run, and an operator who applies that advice to a limit they
			// set themselves just repeats the kill.
			return head + "; cap-source=" + capSource + " — this cap is YOUR OWN --memory-max, not an AIRA estimate, " +
				"so re-running the identical command will not change it. Raise that flag, or split heavy work."
		case ConfineCapSourceMemoryReserve:
			return head + "; cap-source=" + capSource + " — this cap is YOUR OWN --memory-reserve, not an AIRA estimate, " +
				"so re-running the identical command will not change it. Raise that flag, or split heavy work."
		case ConfineCapSourceDaemonReserve:
			// AIRA-184. Deliberately NOT "from this command's peak-RSS history",
			// which the previous wording asserted unconditionally and which is false
			// for the commonest shape here: a cold start capped at a `fallback:`
			// prior, where this command has no history at all. The trailer's own reserve-basis field, printed
			// directly above this line, says which term produced the number; this
			// line claims only what every branch of that path has in common — AIRA
			// chose it, the caller did not.
			estimate := head + "; cap-source=" + capSource +
				" — this cap is AIRA's OWN AUTO-ESTIMATE of what this command needs, not a limit you set"
			suggested := confineSuggestedReserve(scopeMemoryMax, peakRSS)
			if sliceCapBytes > 0 && suggested >= sliceCapBytes {
				// What this condition establishes is EXACTLY one thing: the pin this
				// line would otherwise hand over is not a value the slice can hold, so
				// naming it would send the reader after a reserve admission cannot
				// grant. It does NOT establish that the identical re-run is refused,
				// and the wording must not say so (build review, confirmed BLOCK).
				//
				// skill.go's rule is narrower than this test: it is a job OOM-killed AT
				// what the slice can give. This branch fires from `1.5 x peak >= slice
				// cap`, i.e. every peak at or above TWO-THIRDS of the cap, and inside
				// that gap the daemon does admit the re-run: an unpinned over-ceiling
				// escalation is clamped DOWN to FIT(ceiling) ~= 0.87 x (cap - headroom)
				// and granted whenever the recorded OOM peak is under that fit
				// (AIRA-151/153, admit.go's `fit > 0 && stats.MaxOOMPeak < fit &&
				// reserve > ceiling`). The daemon's own fixture is inside the gap: a
				// 40G peak on a 56G slice is clamped and RUN.
				//
				// The client cannot decide between the two. It knows the slice's cap
				// and nothing else -- not the headroom term, not the fit, not what the
				// ledger has granted -- so it states the condition and leaves the
				// verdict to admission, which announces it in its own words and names
				// both numbers when it does refuse.
				overCeiling := estimate + ", but the pin AIRA would otherwise suggest — 1.5x this run's own figure, " +
					FormatConfineBytes(suggested) + " — is at or above this slice's own cap of " + FormatConfineBytes(sliceCapBytes) +
					", so no pin is offered. "
				if !recorded {
					// Never names a pin (the AIRA-184 BLOCK), and claims neither recorded nor not-recorded.
					return overCeiling + "AIRA could not confirm that this kill was recorded with its peak, so automatic resizing is " +
						"unevaluated: run aira confine --budget to see what was recorded; split heavy work, or run where the slice is larger."
				}
				return overCeiling + "The kill is now recorded against this command's signature: RE-RUN THE IDENTICAL " +
					"COMMAND — admission sizes the next run itself, fitting it under this slice's cap where the recorded peak " +
					"leaves room, and refusing it E_ADMIT_TOO_LARGE (naming both required and cap_minus_headroom) only where " +
					"that peak is already at what this slice can give. Split heavy work, or run where the slice is larger, " +
					"only if it is in fact refused."
			}
			// ACCEPTED GAP, written down rather than silently carried (build review,
			// AIRA-184, raised non-blocking): the pin offered here is only checked
			// against the slice's whole CAP, so a suggestion landing in
			// (cap - headroom, cap] is one admission refuses once it is PINNED —
			// a pin takes the `pinned:client` arm and gets no fitting. Narrowing it
			// would mean reproducing the daemon's headroom term client-side, which is
			// exactly the unestablished arithmetic this function refuses to do. The
			// reader is not stranded when it happens: the refusal is the daemon's own
			// E_ADMIT_TOO_LARGE, which names `required` and `cap_minus_headroom`, so
			// the correct pin is on the very next line they see.
			room := "; this slice's own cap could not be established, so whether the slice had room above the estimate is unevaluated"
			if sliceCapBytes > 0 {
				room = ", and this slice's own cap is " + FormatConfineBytes(sliceCapBytes) +
					", so what bound this job was the estimate and not the slice ceiling"
			}
			if !recorded {
				return estimate + room + ". AIRA could not confirm that this kill was recorded with its peak against the command's " +
					"signature, so do not rely on the next admission being sized from it: run aira confine --budget to see what was " +
					"recorded, or pin --memory-reserve " + FormatConfineBytes(suggested) + " to size the re-run yourself."
			}
			return estimate + room + ". The kill and its peak are recorded against this command's signature: RE-RUN THE IDENTICAL COMMAND " +
				"and admission sizes the next run from that record on its own, or pin --memory-reserve " + FormatConfineBytes(suggested) +
				" now to skip the cycle. If an identical re-run is admitted at the same cap and killed again, that is a genuine bug worth reporting."
		default:
			return head + "; cap-source=" + ConfineCapSourceUnevaluated + " — where this cap came from could not be established. " +
				"If you set --memory-max/--memory-reserve yourself, raise it; if AIRA estimated it, run aira confine --budget " +
				"to see whether this kill was recorded against the command, which is what lets admission size an identical " +
				"re-run from it. Either way, splitting heavy work also helps."
		}
	}
	// AIRA-334. A run that was not OOM-killed gets no advisory, however close its
	// peak came to the cap. peak-rss is the scope's memory.peak, which counts
	// reclaimable page cache (the kernel holds a file-heavy job at memory.max by
	// reclaiming it), and every scope has memory.swap.max=0, so a run that was not
	// OOM-killed never needed more anonymous memory than its cap. The old ">= 90%
	// of the reserved cap; consider a higher --memory-reserve" line was wrong advice
	// that pushed file-heavy jobs to over-reserve the shared slice.
	return ""
}

// confineSuggestedReserve is the concrete --memory-reserve the estimated-cap OOM
// advisory hands over (AIRA-184), so the reader is not left to derive a number
// from two byte counts on a trailer.
//
// It is AIRA's OWN escalation, not a second opinion: 1.5x, the same factor the
// daemon applies to a recorded OOM peak when it sizes the next admission
// (`estimate:oom-escalated`, admit.go). Pinning it therefore skips exactly one
// self-heal cycle rather than steering the job somewhere the estimator would
// not have gone by itself.
//
// The base is the LARGER of the enforced cap and the measured peak. A job can
// overshoot its cap before the kill lands — the reported incident overshot by
// ~12 KiB — and escalating the cap alone would suggest a reserve below the
// footprint this very run already demonstrated.
//
// The result is rounded UP to a whole MiB and floored at 1 MiB: below that
// `--memory-reserve` refuses the value outright, and a non-round figure renders
// as a raw byte count instead of a unit the reader can retype. Both the
// multiply and the round-up saturate rather than wrap.
func confineSuggestedReserve(scopeMemoryMax int64, peakRSS *int64) int64 {
	const mib = int64(1) << 20
	base := scopeMemoryMax
	if peakRSS != nil && *peakRSS > base {
		base = *peakRSS
	}
	if base < mib {
		return mib
	}
	escalated := base
	if escalated > math.MaxInt64-escalated/2 {
		escalated = math.MaxInt64
	} else {
		escalated += escalated / 2
	}
	if remainder := escalated % mib; remainder != 0 {
		if escalated > math.MaxInt64-(mib-remainder) {
			// int64 holds no whole MiB above this one, so the largest one below it
			// is the only representable suggestion left. It is under the saturated
			// value by less than 1 MiB, on a figure already at the top of the range.
			escalated -= remainder
		} else {
			escalated += mib - remainder
		}
	}
	return escalated
}

// confineOperatorReserveCap is the ONE predicate for "the scope cap is the
// operator's own --memory-reserve" (cap-source operator:--memory-reserve): no
// --memory-max, and a declared, usable reserve. The cap branch and
// confineReserveDiscountable both call it, so the discount can never be asked for
// a job whose cap came from anywhere else.
func confineOperatorReserveCap(scopeMemoryMax int64, declaredReserve bool, declaredReserveBytes int64) (int64, bool) {
	if scopeMemoryMax > 0 || !declaredReserve || declaredReserveBytes <= 0 {
		return 0, false
	}
	return declaredReserveBytes, true
}

// confineReserveDiscountable decides the AIRA-324 `discountable` admit field:
// the job's cap is the operator's --memory-reserve AND that same number is the
// reserve the ledger is asked to book, and it is neither a --delegate-ram parent,
// an --exclusive job, nor a job whose container runs outside its scope (spec
// section 5.2, "who is discounted"). Only called on the real-cgroup path:
// ci-shim never discounts.
//
// The reserve == cap conjunct is what makes the trailer's claim true (the grant
// echoes the reserve booked against, and the cap written is the pin). With
// today's ResolveConfineReserve and ContainerPlan.ResolveReserve a declared pin is
// never changed, so the conjunct cannot fail; it is kept so a future resolution
// that moved the reserve cannot silently discount a job whose cap is a different
// number. A container outside the scope (docker: the container lives under the
// docker daemon, not in this slice) disqualifies the job: its workload is not
// under the cap, and the slice's physical reading the fit rule uses cannot see it.
// A pin inherited only from AIRA_CONFINE_RESERVE (no --memory-reserve of the job's
// own) disqualifies it too: the spec discounts a pin "the operator gave with
// --memory-reserve", and the variable is shared by every nested confine, so it is
// not this job's operator choice (the AIRA-310 hint excludes it for the same
// reason). An explicit --memory-reserve beside the variable wins and is the job's.
func confineReserveDiscountable(request ConfineRequest, declaredReserve bool, declaredReserveBytes, reserve int64, pinned, containerOutsideScope bool) bool {
	capBytes, ok := confineOperatorReserveCap(request.ScopeMemoryMax, declaredReserve, declaredReserveBytes)
	if !ok || !pinned || capBytes != reserve || containerOutsideScope {
		return false
	}
	return !request.DelegateRAM && !request.Exclusive && !request.MemoryReserveFromEnv
}

func withRequestRepo(request ConfineRequest, repoID string) ConfineRequest {
	request.repoIdentityCached = repoID
	return request
}

func admitConfine(ctx context.Context, path string, request ConfineRequest, reserve int64) (admissionResult, error) {
	maxWait := request.AdmissionMaxWait
	if maxWait <= 0 {
		maxWait = DefaultConfineAdmissionWait
	}
	poll := request.PollInterval
	if poll <= 0 {
		poll = 2 * time.Second
	}
	admitter := &Runner{
		memorySlice: path, memoryReserve: reserve, admissionMaxWait: maxWait,
		pollInterval: poll, clock: systemClock{},
		diagnostics: request.Stderr, admitSocketPath: request.AdmitSocketPath,
	}
	repo := request.repoIdentityCached
	cwd := strings.TrimSpace(request.Cwd)
	if !request.DelegateRAM {
		cwd = ""
	}
	return admitter.admit(ctx, Request{
		ResourceSignature:    request.ResourceSignature,
		CommandKey:           request.CommandKey,
		MemoryReservePinned:  request.MemoryReservePinned,
		DaemonEstimateMemory: true,
		DelegateRAM:          request.DelegateRAM,
		ConfineScopeID:       request.ScopeID,
		ConfineName:          request.Name,
		ConfineOwner:         request.Owner,
		VRAMBytes:            request.VRAMBytes,    // AIRA-268
		HighPriority:         request.HighPriority, // AIRA-340
		Discountable:         request.discountable, // AIRA-324
		Exclusive:            request.Exclusive,
		Service:              request.Service,
		AllowServices:        request.AllowServices,
		// AIRA-185. TRANSCRIBED, never resolved here: admitThroughDaemon puts it on
		// the wire only alongside `exclusive`, which is the one place that guard
		// belongs.
		ExclusiveReason: request.ExclusiveReason,
		// AIRA-101. A confine launched from INSIDE an exclusive job inherits that
		// job's holder token through the environment and forwards it here, so the
		// daemon exempts it from the hold it would otherwise deadlock against. An
		// absent, stale or foreign token matches nothing and changes nothing.
		ExclusiveHolder: InheritedExclusiveHolder(),
		Repo:            repo,
		Cwd:             cwd,
		CPUs:            request.CPUs,
		CPUSet:          request.CPUSet,
		Timeout:         request.Timeout,
	})
}

// ExclusiveHolderEnv carries the scope id of the exclusive job a process is
// running inside (AIRA-101). It has two jobs, complementary rather than
// conflated:
//
//  1. The NESTING TOKEN. CLAUDE.md requires every heavy command be prefixed
//     `aira confine`, and a nested confine resolves to the SAME slice and creates
//     a SIBLING scope — which its own parent's exclusive hold would block,
//     deadlocking the benchmark against itself. The token exempts it.
//  2. The job-visible ATTESTATION, so a benchmark can confirm it really got
//     exclusivity before recording a number:
//     `[ -n "$AIRA_CONFINE_EXCLUSIVE" ] || exit 1`.
//
// Precisely: it attests ACQUISITION, not the whole run — an environment variable
// cannot be unset inside an already-running process if exclusivity is lost later.
// The confine trailer's `exclusive=` facet attests the run.
//
// It is deliberately NOT a member of pylib.coordinationEnvironmentKeys:
// StripCoordinationEnvironment runs on every nested launch, so listing it there
// would drop the token and make two-level nesting deadlock.
const ExclusiveHolderEnv = "AIRA_CONFINE_EXCLUSIVE"

// InheritedConfineScopeID reads the scope id of the confine job this process is
// running inside, as exported by AppendConfineChildEnvironment. It is what lets
// `aira confine-reserve` declare itself a sub-reservation of an already-running
// job rather than new work entering the slice.
//
// A malformed or absent value yields "": the daemon refuses a non-canonical
// scope id, and forwarding a stray one would fail an unrelated job's admission.
func InheritedConfineScopeID() string {
	scopeID := strings.TrimSpace(os.Getenv("AIRA_CONFINE_SCOPE_ID"))
	if scopeID == "" {
		return ""
	}
	if _, _, _, _, ok := parseConfineScopeID(scopeID); !ok {
		return ""
	}
	return scopeID
}

// InheritedConfineSlice reads the RESOLVED slice of the confine job this process
// is running inside, as exported by AppendConfineChildEnvironment under
// pylib.ConfineParentSliceEnv. It is the slice a reservation taken from inside
// the job must be charged to.
//
// AIRA-115: without it `aira confine-reserve` defaulted its slice to
// DefaultConfineSlice independently of the scope id it inherited, so a job
// confined to any other slice had its per-test sub-reservations charged against
// aira.slice — over-charging a slice that does not host the memory, while the
// slice that does host it under-counted.
//
// The key is pylib.ConfineParentSliceEnv and NOT AIRA_CONFINE_SLICE, which is
// load-bearing rather than cosmetic. AIRA_CONFINE_SLICE is the OPERATOR's
// explicit-slice input, consumed by ResolveConfineSlice under "an explicit value
// never falls back". A job that published its own resolved cgroup path there
// would hand every nested `aira confine` a forged operator override — bypassing
// default resolution's managed-unit guard and whale fallback, and reaching the
// daemon's management-slice resolution too. This function reads what AIRA
// EMITTED; ResolveConfineSlice reads what the operator DECLARED. Never the same
// variable.
//
// A value containing a ".." component yields "" rather than being forwarded:
// both slice resolvers reject one, so passing it on would only turn a stray
// environment variable into an unevaluated admission.
func InheritedConfineSlice() string {
	slice := strings.TrimSpace(os.Getenv(pylib.ConfineParentSliceEnv))
	if slice == "" || hasParentComponent(slice) {
		return ""
	}
	return slice
}

// InheritedExclusiveHolder reads the token this process inherited, if any.
//
// A malformed value is DISCARDED rather than forwarded: the daemon refuses a
// non-canonical scope id, which would turn somebody's stray environment variable
// into a launch failure for an unrelated job.
func InheritedExclusiveHolder() string {
	holder := strings.TrimSpace(os.Getenv(ExclusiveHolderEnv))
	if holder == "" {
		return ""
	}
	if _, _, _, _, ok := parseConfineScopeID(holder); !ok {
		return ""
	}
	return holder
}

// confineLaunchInfo carries RESOLVED facts to the AIRA-22 launch callbacks. The
// slice is the one actually resolved (which may be the whale.slice compatibility
// path rather than what the caller typed) and the cap is the effective ceiling
// read out of the cgroup ancestry, so a detached launcher reports what is true
// rather than what was requested.
func confineLaunchInfo(scopeID, sliceName string, capBytes int64) ConfineLaunchInfo {
	return ConfineLaunchInfo{ScopeID: scopeID, Slice: sliceName, CapBytes: capBytes, SupervisorPID: os.Getpid()}
}

func readConfineCap(path string) (int64, bool) {
	data, err := os.ReadFile(filepath.Join(path, "memory.max"))
	if err != nil || strings.TrimSpace(string(data)) == "max" {
		return 0, false
	}
	parsed := parseMemoryPeak(data)
	if parsed == nil {
		return 0, false
	}
	return *parsed, true
}

func confineEnvironment(env []string) []string {
	if env == nil {
		return os.Environ()
	}
	return append([]string(nil), env...)
}

// confineScopeID mints the scope directory name. The owner is appended after an
// '@' delimiter (AIRA-52) because the cgroup directory name is the ONLY carrier
// that survives a daemon restart. Owner used to live exclusively on the in-memory
// admitWaiter, and the daemon's restart-adoption scan rebuilds aggregate reserve
// scalars from a live cgroup scan without recreating per-job waiters — so a job
// whose lifetime spanned a restart lost its owner permanently and degraded to
// "unknown", forcing an unnecessary --steal to kill your own job.
//
// '@' is unambiguous: neither a --name nor a caller-supplied owner may contain
// it (validateConfineName / ValidateConfineIdentity). An INFERRED owner carries
// its own leading '@' (ConfineInferredOwnerPrefix) and survives verbatim, because
// the split takes everything after the first delimiter rather than splitting on
// every '@'.
func confineScopeID(name, owner string) string {
	// The grammar itself lives in the portable confineScopeIDWithPID, next to its
	// parser. A job scope names THIS process; only the daemon minting a worker
	// scope on behalf of another process (MintWorkerScopeID) passes a different pid.
	return confineScopeIDWithPID(name, owner, os.Getpid())
}

func confineUnavailable(slice string, err error) error {
	return fmt.Errorf("E_CONFINE_UNAVAILABLE: slice %s: %w", slice, err)
}

// requireAdmissionRefusal implements AIRA-222's --require-admission fail-closed
// gate, shared by the real and ci-shim launch paths. It returns a terminal
// E_CONFINE_UNAVAILABLE (the same "precondition not met, refuse to launch" class
// as the uncapped-slice refusal) when the caller opted in and the job was NOT
// admitted, so it would run UNGOVERNED.
//
// Keyed on the raw admission STATE, refusing ANYTHING that is not "immediate" or
// "waited" (the two admitted states) rather than on a specific list of bad states.
// This is fail-closed BY CONSTRUCTION: it refuses "unevaluated" (slice unreadable,
// a daemon-down ci-shim install, a daemon `unevaluated` grant, or the S13 no-daemon
// launch) and any other non-admitted state, where an earlier `== unevaluated` key
// let a different one through (Fable build-review P1). It allows only a real daemon
// grant's "immediate"/"waited". Returns nil whenever the flag is absent, so ordinary
// launches are never touched.
func requireAdmissionRefusal(request ConfineRequest, slice, state, reason string) error {
	if !request.RequireAdmission || state == "immediate" || state == "waited" {
		return nil
	}
	detail := "memory admission is " + state
	if state == "" {
		detail = "memory admission is unevaluated"
	}
	if reason != "" {
		detail += " (" + reason + ")"
	}
	return confineUnavailable(slice, fmt.Errorf(
		"%s and --require-admission was set, so this job would run ungoverned; refusing to launch. "+
			"Ensure the AIRA daemon is reachable and the slice has a finite memory.max "+
			"(in a container, a RUNTIME `aira install --ci=...`), or drop --require-admission to launch anyway",
		detail))
}

func writeConfineOOMGroup(scope Scope) error {
	fd, err := unix.Openat(scope.FD(), "memory.oom.group", unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), "memory.oom.group")
	if file == nil {
		_ = unix.Close(fd)
		return errors.New("open memory.oom.group")
	}
	if _, err := file.WriteString("1\n"); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	readFD, err := unix.Openat(scope.FD(), "memory.oom.group", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	readFile := os.NewFile(uintptr(readFD), "memory.oom.group")
	if readFile == nil {
		_ = unix.Close(readFD)
		return errors.New("open memory.oom.group for verification")
	}
	defer readFile.Close()
	data, err := io.ReadAll(io.LimitReader(readFile, 32))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(data)) != "1" {
		return errors.New("memory.oom.group did not read back as 1")
	}
	return nil
}

func writeScopeMemoryCap(scope Scope, maximum, high int64, setOOMGroup bool) error {
	if setOOMGroup {
		if err := writeConfineOOMGroup(scope); err != nil {
			return fmt.Errorf("set memory.oom.group: %w", err)
		}
	}
	if err := writeScopeMemoryValue(scope, "memory.max", maximum); err != nil {
		return err
	}
	if high > 0 {
		if err := writeScopeMemoryValue(scope, "memory.high", high); err != nil {
			return err
		}
	}
	if err := verifyScopeMemoryValue(scope, "memory.max", floorMemoryPage(maximum)); err != nil {
		return err
	}
	if high > 0 {
		if err := verifyScopeMemoryValue(scope, "memory.high", floorMemoryPage(high)); err != nil {
			return err
		}
	}
	return nil
}

func writeScopeMemoryValue(scope Scope, name string, value int64) error {
	fd, err := unix.Openat(scope.FD(), name, unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", name, err)
	}
	file := os.NewFile(uintptr(fd), name)
	if file == nil {
		_ = unix.Close(fd)
		return fmt.Errorf("open %s", name)
	}
	if _, err := file.WriteString(strconv.FormatInt(value, 10) + "\n"); err != nil {
		_ = file.Close()
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close %s: %w", name, err)
	}
	return nil
}

// writeScopeCPUWeightFailOpen is deliberately unlike writeScopeMemoryValue:
// CPU aging is an optional contention mitigation, so a vanished or
// undelegated controller must never abort the foreground launch. Openat keeps
// the write anchored to the already-open scope and cannot follow a recreated
// scope name after teardown.
func writeScopeCPUWeightFailOpen(scope Scope, weight int64) bool {
	fd, err := unix.Openat(scope.FD(), "cpu.weight", unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	file := os.NewFile(uintptr(fd), "cpu.weight")
	if file == nil {
		_ = unix.Close(fd)
		return false
	}
	_, writeErr := file.WriteString(strconv.FormatInt(weight, 10) + "\n")
	closeErr := file.Close()
	return writeErr == nil && closeErr == nil
}

func confineCPUWeightConfig() cpuWeightConfig {
	start := parseCPUWeightEnv("AIRA_CONFINE_CPUWEIGHT_START", defaultCPUWeightStart)
	floor := parseCPUWeightEnv("AIRA_CONFINE_CPUWEIGHT_FLOOR", defaultCPUWeightFloor)
	if floor > start {
		floor = start
	}
	steps := append([]cpuWeightStep(nil), defaultCPUWeightSteps...)
	scheduleRejected := false
	if raw := strings.TrimSpace(os.Getenv("AIRA_CONFINE_CPUWEIGHT_SCHEDULE")); raw != "" {
		if parsed, err := parseCPUWeightSchedule(raw); err == nil {
			steps = parsed
		} else {
			// Keep the compiled default (never inert-by-accident), but do not
			// drop the operator's typo silently: the trailer names it.
			scheduleRejected = true
		}
	}
	previous := start
	for index := range steps {
		steps[index].Weight = clampCPUWeight(steps[index].Weight)
		if steps[index].Weight < floor {
			steps[index].Weight = floor
		}
		if steps[index].Weight > previous {
			steps[index].Weight = previous
		}
		previous = steps[index].Weight
	}
	// Every valid schedule reaches the configured positive floor. This is a
	// proportional-share mitigation for a finite runnable set, not an
	// anti-starvation guarantee for an unbounded stream of fresh scopes.
	steps[len(steps)-1].Weight = floor
	return cpuWeightConfig{Start: start, Floor: floor, Steps: steps, ScheduleRejected: scheduleRejected}
}

func parseCPUWeightEnv(name string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fallback
	}
	return clampCPUWeight(value)
}

// parseCPUWeightSchedule accepts elapsed-time steps such as
// "10s:100,30s:70,1m:50,5m:30,10m:20,30m:10". '=' is also accepted so an
// environment value is convenient to write in shells and service files.
func parseCPUWeightSchedule(raw string) ([]cpuWeightStep, error) {
	parts := strings.Split(raw, ",")
	if len(parts) == 0 {
		return nil, errors.New("cpu weight schedule is empty")
	}
	steps := make([]cpuWeightStep, 0, len(parts))
	var previous time.Duration
	var previousWeight int64 = 10000
	for _, part := range parts {
		part = strings.TrimSpace(part)
		separator := ":"
		if !strings.Contains(part, separator) {
			separator = "="
		}
		delayText, weightText, ok := strings.Cut(part, separator)
		if !ok || strings.TrimSpace(delayText) == "" || strings.TrimSpace(weightText) == "" {
			return nil, errors.New("invalid cpu weight schedule step")
		}
		delay, err := time.ParseDuration(strings.TrimSpace(delayText))
		if err != nil || delay <= 0 || delay <= previous {
			return nil, errors.New("cpu weight schedule delays must increase")
		}
		weight, err := strconv.ParseInt(strings.TrimSpace(weightText), 10, 64)
		if err != nil {
			return nil, errors.New("invalid cpu weight schedule weight")
		}
		weight = clampCPUWeight(weight)
		if weight > previousWeight {
			return nil, errors.New("cpu weight schedule must be monotone")
		}
		steps = append(steps, cpuWeightStep{After: delay, Weight: weight})
		previous, previousWeight = delay, weight
	}
	return steps, nil
}

func clampCPUWeight(weight int64) int64 {
	if weight < 1 {
		return 1
	}
	if weight > 10000 {
		return 10000
	}
	return weight
}

// startCPUWeightDecay owns a single timer goroutine for this foreground
// supervisor. Its returned stopper closes and joins it before scope removal,
// preventing a late write to a deleted scope.
func startCPUWeightDecay(scope Scope, steps []cpuWeightStep, write func(Scope, int64) bool) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		defer close(done)
		started := time.Now()
		for _, step := range steps {
			delay := time.Until(started.Add(step.After))
			if delay < 0 {
				delay = 0
			}
			timer := time.NewTimer(delay)
			select {
			case <-stop:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			case <-timer.C:
				_ = write(scope, step.Weight)
			}
		}
	}()
	return func() {
		stopOnce.Do(func() { close(stop) })
		<-done
	}
}

func verifyScopeMemoryValue(scope Scope, name string, want int64) error {
	fd, err := unix.Openat(scope.FD(), name, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s for verification: %w", name, err)
	}
	file := os.NewFile(uintptr(fd), name)
	if file == nil {
		_ = unix.Close(fd)
		return fmt.Errorf("open %s for verification", name)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 64))
	if err != nil {
		return fmt.Errorf("read %s for verification: %w", name, err)
	}
	got, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || got != want {
		return fmt.Errorf("%s read-back=%q, want %d", name, strings.TrimSpace(string(data)), want)
	}
	return nil
}

func confineSetupArgv(target []string) ([]string, error) {
	oomAdj, err := confineOOMScoreAdj()
	if err != nil {
		return nil, err
	}
	argv := []string{
		"__confine-setup", "--handshake-fd", strconv.Itoa(confineSetupFD),
		"--release-fd", strconv.Itoa(confineReleaseFD),
		"--oom-score-adj", strconv.Itoa(oomAdj), "--nice", strconv.Itoa(confineNice),
		"--ionice-class", strconv.Itoa(confineIOPriorityClass), "--",
	}
	return append(argv, target...), nil
}

// readConfineHandshake reads to EOF, with no timer (AIRA-415). The setup process
// holds the only write end, so EOF arrives when it has reported or when it is dead,
// and a signal, a cancelled ctx and `confine --kill` all end the wait by killing it.
// A slow start is not a failure: a starved box has taken 13 s to get here.
func readConfineHandshake(reader *os.File) ([]byte, error) {
	payload, err := io.ReadAll(io.LimitReader(reader, confineHandshakeMaxSize+1))
	if err != nil || len(payload) > confineHandshakeMaxSize {
		return nil, errors.New("invalid setup handshake")
	}
	return payload, nil
}

// awaitConfineHandshake returns the setup process's report. An error means setup
// did not complete: the target cannot have run, so the caller ends the launch
// rather than passing setup's exit status off as the target's.
func awaitConfineHandshake(deps confineDeps, reader *os.File) (confineHandshake, error) {
	payload, err := deps.readHandshake(reader)
	if err != nil {
		return confineHandshake{}, err
	}
	handshake, valid := parseConfineHandshake(payload)
	if !valid {
		return confineHandshake{}, errors.New("the setup process ended without a valid handshake")
	}
	return handshake, nil
}

// confineSignalSource installs the supervisor's signal forwarder. SIGINT and
// SIGTERM are always caught (operator / Batch teardown). AIRA-247: SIGUSR1 is
// caught ONLY when withUSR1 is set, which is ci-shim mode — there it is the
// daemon's fail-fast teardown signal and the supervisor forwards it to the job's
// process group. A REAL-cgroup supervisor must NOT catch it: real mode never
// trips (the daemon gates fail-fast to shim mode), so a stray SIGUSR1 on the
// shared box keeps its default action and is never misattributed as a fail-fast
// cancellation.
func confineSignalSource(withUSR1 bool) (<-chan os.Signal, func()) {
	forward := make(chan os.Signal, 2)
	catch := []os.Signal{syscall.SIGINT, syscall.SIGTERM}
	if withUSR1 {
		catch = append(catch, syscall.SIGUSR1)
	}
	signal.Notify(forward, catch...)
	return forward, func() { signal.Stop(forward) }
}

// cancelOnConfineSignal covers the part of a launch that has nothing to tear down
// yet: the first signal cancels the returned context, which is what drops a queued
// admission request. stop ends the watch and reports that signal, or nil. A signal
// is never lost at the hand-over: one that arrived before stop returned is reported,
// and a later one stays in the channel for forwardConfineSignals.
func cancelOnConfineSignal(ctx context.Context, signals <-chan os.Signal) (context.Context, func() os.Signal) {
	ctx, cancel := context.WithCancel(ctx)
	done, finished := make(chan struct{}), make(chan struct{})
	var received os.Signal
	go func() {
		defer close(finished)
		select {
		case received = <-signals:
			cancel()
		case <-done:
		}
	}()
	return ctx, sync.OnceValue(func() os.Signal {
		close(done)
		<-finished
		cancel()
		if received == nil {
			select {
			case received = <-signals:
			default:
			}
		}
		return received
	})
}

// signalledAdmission is the outcome of a job whose supervisor was signalled before
// its admission completed: the same U_ADMIT_CANCELLED a queued `confine --kill`
// gives, because the same thing happened. SIGUSR1 (caught in ci-shim mode only) is
// the daemon's fail-fast sweep, so it keeps the fail-fast refusal's own code.
func signalledAdmission(received os.Signal, reserve int64, waited time.Duration) (admissionResult, error) {
	result := admissionResult{state: "cancelled", basis: "reject:cancelled", reserve: reserve, waitedMS: waited.Milliseconds()}
	if received == syscall.SIGUSR1 {
		result.state, result.basis = "failfast_tripped", "reject:failfast"
		return result, errors.New("E_ADMIT_FAILFAST_TRIPPED: a --fail-fast task in this slice failed before this job was launched; the command was not started")
	}
	return result, fmt.Errorf("U_ADMIT_CANCELLED: received %s before the job was launched; the command was not started", confineSignalName(received))
}

// forwardConfineSignals returns a stop function that closes the handler down
// and then JOINS its goroutine. The join is load-bearing since AIRA-70 gave the
// handler an observable side effect -- it writes the "received SIGTERM" line to
// the shared diagnostics writer and records the witness the trailer classifies
// from. Without the join, a signal landing at the moment of return could write
// that line after confineWithDeps had already returned, i.e. after its caller
// (or a test) had read the diagnostics it produced.
//
// The join cannot deadlock and adds no new worst case: the loop either sits in
// the select (and returns the instant done closes) or is inside onSignal, whose
// cleanup() the caller's own `defer cleanup()` already waits on through its
// sync.Once. Callers stop the signal SOURCE before calling this, so no further
// signal can be delivered while the join is in progress.
//
// AIRA-121: the delivery step is a `deliver` FUNCTION rather than a
// `func() *os.Process` the forwarder signals itself. Shim mode signals the
// child's process GROUP (requirement 8), and expressing that as a mode branch
// INSIDE this loop would put the real path one careless edit away from
// regressing. One seam, two implementations (confineCommand.signal), no branch
// here at all.
func forwardConfineSignals(forward <-chan os.Signal, deliver func(os.Signal) error, onSignal func(os.Signal)) func() {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			select {
			case received, ok := <-forward:
				if !ok {
					return
				}
				// Go's select picks at random among ready cases, so a still-hot
				// signal channel could otherwise keep winning over a closed
				// `done` and stretch the join out indefinitely. Checking `done`
				// first bounds it: once stop has been called, at most this one
				// already-dequeued signal is handled.
				select {
				case <-done:
					return
				default:
				}
				if onSignal != nil {
					onSignal(received)
				}
				if deliver != nil {
					_ = deliver(received)
				}
			case <-done:
				return
			}
		}
	}()
	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() { close(done) })
		<-finished
	}
}

// confineTermination is the decoded wait status, kept separate from the exit
// code because 128+signal is lossy in exactly the direction this fix cares
// about: it cannot distinguish a signalled child from one that chose to exit
// 137. Decoded is false when the wait status could not be established at all,
// which is unevaluated evidence, not evidence of a clean exit.
type confineTermination struct {
	Decoded  bool
	Signaled bool
	Signal   syscall.Signal
	// AIRA-281. WaitReturnedAt is stamped on the statement after cmd.Wait()
	// returns (so wall time is release to wait completion, not to the reap), and
	// Rusage is the wait4 rusage of the job's process and the descendants it
	// waited for. Both are filled on EVERY return arm, the undecoded one included,
	// because cmd.ProcessState is still set when Wait returns an output-copy error.
	WaitReturnedAt time.Time
	Rusage         *syscall.Rusage
}

// confineWaitOutcome carries waitConfineCommand's two return values across the
// channel the deadline select races. waitConfineCommand itself is UNCHANGED and
// still shared with the shim path; only the call site moved behind a goroutine.
type confineWaitOutcome struct {
	Exit        int
	Termination confineTermination
}

// confineKillResult is what one deadline kill attempt established (AIRA-138).
// Every field is a positive observation, never an inference:
//
//	Empty     : BOTH reads agreed the scope was empty — leaf cgroup.procs AND the
//	            subtree-aware cgroup.events `populated`. Also set after a
//	            confirmed kill, where emptiness was re-established.
//	Started   : cgroup.kill was written and the write returned nil, i.e. SIGKILL
//	            was delivered to every member of the whole subtree.
//	Completed : waitEmpty then CONFIRMED the scope empty after that write.
type confineKillResult struct {
	Empty     bool
	Started   bool
	Completed bool
}

const (
	// confineDeadlineKillGrace bounds waitEmpty's emptiness CONFIRMATION after the
	// recursive cgroup.kill write. It is the value cleanupConfineScope already
	// uses for the identical confirmation on confine's own teardown path, and
	// waitEmpty's own default. Not a new number; the existing one, named.
	confineDeadlineKillGrace = 2 * time.Second

	// confineArbitrationWaitBound bounds arm B's drain of the child's real
	// outcome. `aira run` uses arbitrationWaitBound(r.grace) = max(grace, 250ms);
	// confine has no r.grace at all, so the FLOOR is the whole bound and the
	// constant is REUSED rather than re-derived. Run's cost argument carries over
	// unchanged: on this arm the leader is PROVED dead, so cmd.Wait() is already
	// blocked in wait4 on our own child and only the reap plus one scheduler
	// wakeup remain. On expiry the arm degrades to `fired-unevaluated`, never to a
	// kill claim — an expired bound can only produce an honest "unevaluated".
	confineArbitrationWaitBound = arbitrationWaitFloor
)

// killConfineScope is the deadline's ONE kill site (AIRA-138).
//
// It follows killScope's REFUSAL DISCIPLINE — never claim a win on an empty
// scope — and shares its two-read gate. (Historical note, AIRA-140: killScope
// gated on the LEAF read alone when this was written, which is why the paragraphs
// below argue the divergence at length; that same defect was then fixed in
// killScope itself, so the two gates now agree. What still diverges is the
// SIGTERM grace, described at the end.)
//
// A leaf-only gate refuses to write cgroup.kill whenever LEAF cgroup.procs is
// empty. That gate is INERT against the exact job this bound exists for.
// Scope.Members() reads leaf cgroup.procs; Scope.Empty() reads cgroup.events
// `populated`, which
// is SUBTREE-aware. They are two independent sources and they legitimately
// disagree, in one direction, for one very common shape: a job whose processes
// live in child cgroups it created inside its own scope.
// `podman --cgroups=split` does exactly this, as does any nested-cgroup
// workload. Such a job reads leaf-empty WHILE FULLY BUSY — ConfineRecord.
// SubtreePopulated's own doc comment says so. With a leaf-only gate the deadline
// would fire, signal nothing, report `fired-unevaluated`, and then wait for the
// job it was supposed to end.
//
// The repository already solved this once and said why, in confine --kill
// (confine_manage_linux.go): "Leaf-only cgroup.procs would miss a workload that
// migrated into a child cgroup it created inside its own scope ... cgroup.kill is
// itself recursive, so the whole subtree is the correct unit for both the gate
// and the confirmation." This follows that precedent rather than inventing a
// second answer.
//
// The correction does NOT weaken the no-signal refusal, which is the thing that
// must not move: it still returns before any write, and its Empty flag now means
// verified empty by BOTH reads agreeing rather than by one read alone — strictly
// stronger proof, not a relaxed one.
//
// An Empty() error is `unevaluated`, returned as an error with a zero result
// rather than folded into a half-populated one: a failed population read means
// AIRA cannot establish whether there was anything to kill.
//
// NO SIGTERM GRACE, deliberately. killScope's LEAF-POPULATED arm does
// Terminate -> grace -> Kill (its nested arm, like this one, goes straight to
// the recursive kill because Terminate takes leaf pids and there are none);
// confine's own teardown (cleanupConfineScope) goes straight to scope.Kill(), and
// CLAUDE.md documents confine's contract as "a confined job has NO graceful
// shutdown — Ctrl-C / SIGTERM hard-kills the whole job tree instantly". A
// deadline kill that behaved more gently than a Ctrl-C would contradict the
// documented contract and would add a third outcome shape for no honesty gain.
//
// covers: AIRA-138
func killConfineScope(ctx context.Context, scope Scope) (confineKillResult, error) {
	pids, err := scope.Members()
	if err != nil {
		return confineKillResult{}, err
	}
	if len(pids) == 0 {
		// LEAF cgroup.procs is empty. That is NOT emptiness: consult the
		// subtree-aware source before concluding there is nothing to kill.
		empty, emptyErr := scope.Empty()
		if emptyErr != nil {
			return confineKillResult{}, emptyErr
		}
		if empty {
			// BOTH reads agree. Return BEFORE any write: no signal was emitted,
			// provably. This is the sole input to decideConfineDeadlineNotExecuted.
			return confineKillResult{Empty: true}, nil
		}
		// Leaf-empty, subtree-POPULATED: a busy job living in child cgroups. Fall
		// through to the kill — cgroup.kill is recursive, so one write is the
		// correct and sufficient action for the whole subtree.
	}
	if err := scope.Kill(); err != nil {
		// The WRITE failed, so nothing establishes that any signal was delivered.
		// Started stays false — unlike killScope, which returns Started:true here
		// because it has already sent SIGTERM by that point and this path has sent
		// nothing at all. Reporting Started on a failed write would put a
		// never-delivered kill on the `deadline:` termination verdict.
		return confineKillResult{}, err
	}
	if err := waitEmpty(ctx, scope, confineDeadlineKillGrace); err != nil {
		return confineKillResult{Started: true}, err
	}
	return confineKillResult{Started: true, Completed: true, Empty: true}, nil
}

// confineDeadlineLabel names the FLAG a fire belongs to, for the fire-time
// diagnostic and the trailer field. An unset kind renders the neutral "deadline"
// rather than guessing at either bound.
func confineDeadlineLabel(kind deadlineKind) string {
	switch kind {
	case deadlineKindWall:
		return ConfineDeadlineLabelWall
	case deadlineKindCPU:
		return ConfineDeadlineLabelCPU
	default:
		return "deadline"
	}
}

// confineDeadlineBound names the QUANTITY a fire exceeded, for the
// `terminated-by=deadline:<bound>` verdict. It is a separate vocabulary from the
// flag names above on purpose (see ConfineDeadlineBoundWall): terminated-by
// states a cause, not a knob. An unset kind is never rendered — the caller gates
// on deadlineKindUnset before reaching here — but it degrades to "unevaluated"
// rather than to either bound, because guessing which clock ran out is exactly
// the fabrication this facet exists to prevent.
func confineDeadlineBound(kind deadlineKind) string {
	switch kind {
	case deadlineKindWall:
		return ConfineDeadlineBoundWall
	case deadlineKindCPU:
		return ConfineDeadlineBoundCPU
	default:
		return ConfineTerminatedUnevaluated
	}
}

// formatConfineDeadlineAdvisory is the ONE stderr line the deadline writes at
// the instant it fires (AIRA-138).
//
// It exists because the supervisor-signal handler tells the operator what it did
// the moment it acts, and a deadline that said nothing until the trailer would
// leave an operator watching a still-running job — on arm A's unconfirmed
// emptiness, or on arm C, potentially for hours — believing the bound was live
// and silent.
//
// Tense discipline is the signal handler's: past tense ONLY for what has already
// happened. The caller writes this AFTER the kill attempt and never gates the
// kill on the write, because `diagnostics` is the confineLockedWriter shared with
// the child's stderr pump and can block behind a stalled reader.
//
// The label is the flag name and the budget is the operator's own number, so the
// line names the knob to change, exactly as the trailer field does.
func formatConfineDeadlineAdvisory(fired deadlineFire, scopeID, sliceName string, attempt confineKillResult, killErr error, notExecuted bool) string {
	head := "confine: " + confineDeadlineLabel(fired.Kind) + " " + fired.Budget.String() + " fired; "
	switch {
	case notExecuted:
		return head + "sent no signal — scope " + scopeID + " was already empty and the job's leader already dead; " +
			"reporting the job's own exit"
	case attempt.Started && attempt.Completed && killErr == nil:
		return head + "killed scope " + scopeID + " on " + sliceName
	case attempt.Started:
		return head + "wrote cgroup.kill for scope " + scopeID + ", emptiness unconfirmed: " + confineDeadlineReason(killErr,
			"waitEmpty returned without confirming the scope empty")
	default:
		return head + "kill unevaluated: " + confineDeadlineReason(killErr,
			"the scope read empty by both reads but the job's leader could not be proved dead")
	}
}

// confineDeadlineReason renders an error, or the stated fallback when there is
// none. It never renders an empty clause: a diagnostic that trails off after a
// colon reads as a truncated failure rather than as the state it describes.
func confineDeadlineReason(err error, fallback string) string {
	if err != nil {
		return err.Error()
	}
	return fallback
}

func waitConfineCommand(cmd *exec.Cmd) (int, confineTermination) {
	err := cmd.Wait()
	// AIRA-281. Stamped on the statement after Wait returns and BEFORE anything
	// else, so wall time never includes the decoding below.
	term := confineTermination{WaitReturnedAt: time.Now()}
	if cmd.ProcessState != nil {
		if usage, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok {
			term.Rusage = usage
		}
	}
	if err == nil {
		term.Decoded = true
		return 0, term
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if wait, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			term.Decoded = true
			if wait.Signaled() {
				term.Signaled, term.Signal = true, wait.Signal()
				return 128 + int(wait.Signal()), term
			}
			return wait.ExitStatus(), term
		}
	}
	return 3, term
}

// applyConfineRusage records the wait4 rusage and the wall time onto the status
// (AIRA-281). The values live in their OWN fields and never touch PeakRSS,
// CPUUser or CPUSys: those are the whole-subtree cgroup counters and ru_maxrss
// is only the largest single process (AIRA-121 gate C10). Nil means not
// established; a wall time or a maxrss that is <= 0 is also left nil, matching
// the PeakRSS clamp, while an observed CPU of 0 stays 0.
func applyConfineRusage(status *ConfineStatus, releasedAt time.Time, term confineTermination) {
	if !releasedAt.IsZero() && !term.WaitReturnedAt.IsZero() {
		if wall := term.WaitReturnedAt.Sub(releasedAt).Microseconds(); wall > 0 {
			status.WallUS = &wall
		}
	}
	if term.Rusage == nil {
		return
	}
	user := term.Rusage.Utime.Sec*1_000_000 + int64(term.Rusage.Utime.Usec)
	sys := term.Rusage.Stime.Sec*1_000_000 + int64(term.Rusage.Stime.Usec)
	status.RusageUserUS, status.RusageSysUS = &user, &sys
	if maxrss := int64(term.Rusage.Maxrss) * 1024; maxrss > 0 {
		status.RusageMaxRSS = &maxrss
	}
}

// classifyConfineTermination answers AIRA-70's question -- what killed this job?
// -- from the three pieces of evidence the supervisor actually holds, and
// refuses to answer further than they reach. The order is load-bearing and each
// step is justified in
// docs/superpowers/plans/2026-09-05-aira70-91a-terminated-by-trailer-plan.md
// section 3.2; the short form:
//
//  1. no decoded wait status                        -> unevaluated
//  2. SIGKILLed and LOCAL oom_kill readable and >0   -> oom
//  3. this supervisor was signalled                  -> supervisor-signal:<NAME>
//  4. not signalled                                  -> normal
//  5. signal is not SIGKILL                          -> child-signal:<NAME>
//  6. local oom_kill not readable                    -> unevaluated
//  7. a deadline kill was STARTED                    -> deadline:wall | deadline:cpu
//  8. SIGKILL with local oom_kill == 0               -> unattributed-sigkill
//
// Step 7 is AIRA-138's, and its placement is PROVED from the existing code
// rather than chosen by taste. formatConfineTerminationAdvisory tells the
// operator, for the `unattributed-sigkill` verdict, that this supervisor "sent no
// signal itself" — a sentence that becomes FALSE the instant a deadline kill
// wrote cgroup.kill. Leaving a deadline kill in step 8 would make a shipped
// advisory lie, so step 7 is where it must go.
//
// The gate is deadlineKill != deadlineKindUnset, which the caller sets only when
// the cgroup.kill write RETURNED NIL — i.e. SIGKILL was delivered to every
// member, which is already enough to falsify the advisory. Whether waitEmpty then
// confirmed emptiness is a separate fact, reported separately on the trailer's
// fired-kill-unconfirmed state.
//
// It sits BELOW supervisor-signal (step 3), not above: an operator's Ctrl-C
// independently tears the scope down (the handler calls cleanup() -> scope.Kill()),
// so a Ctrl-C racing a deadline makes both true and the true cause is not
// decidable. AIRA-70 exists so an operator's signal is never invisible, and
// ordering the deadline above would re-hide it. Nothing is lost by preferring the
// operator here, because the deadline gets its own always-rendered-when-requested
// trailer field. It sits below `oom` (step 2) for the same reason step 3 does:
// cgroup.kill never increments oom_kill, so a positive LOCAL counter is never our
// doing, and a job that genuinely OOMed at its cap while the deadline was firing
// really was OOM-killed.
//
// Step 2 rests on TWO independent guards, both added by build review, because
// memcg events propagate UPWARD and this project's own aitest worker scopes are
// exactly the descendant cgroups that exploit that:
//
//   - It reads memory.events.LOCAL, not the hierarchical memory.events, via
//     usage.LocalOOM(). A worker sub-cgroup OOM-killed at its own cap raises the
//     hierarchical counter on this scope while this scope's own processes are
//     untouched; the local counters stay at zero for that. They rise when the
//     OOM killer actually killed something OF OURS -- including when the leader
//     has relocated into a child cgroup it created (podman --cgroups=split), which is why
//     LocalOOM is a disjunction over oom_kill and oom_group_kill rather than a
//     single counter. Measured, not assumed --
//     TestMemoryEventsLocalDistinguishesOwnLimitFromDescendantOOM pins every
//     shape against real cgroups.
//
//     Note the exact claim, which is narrower than it first reads: the verdict
//     says THE OOM KILLER KILLED THIS JOB. It deliberately does NOT say whose
//     limit fired. An aira.slice-level OOM caused by a NEIGHBOUR's usage reaches
//     this branch the same way our own cap would, because our memory.oom.group
//     is honoured for it and raises our local oom_group_kill (measured: our
//     local reads oom 0, oom_kill 0, oom_group_kill 1). That is still an honest
//     `oom` -- the kernel really did OOM-kill this job -- but "raise your cap"
//     would be the wrong conclusion to draw from it. Separating the two needs
//     the local `oom` declaration counter, which IS keyed on the cgroup whose
//     limit fired; it is a fidelity improvement rather than an honesty fix and
//     is deferred (plan section 6), not built here.
//
//   - It requires SIGKILL specifically. The OOM killer, and memory.oom.group
//     with it, deliver SIGKILL and nothing else, so a leader that died of
//     SIGTERM was not OOM-killed whatever any counter says.
//
// Step 2 precedes step 3 because cgroup.kill -- which is how our own cleanup()
// tears a job down -- never increments oom_kill, so a positive counter can
// never be our doing. Step 3 precedes step 4 because a child may CATCH the
// forwarded SIGTERM and exit non-signalled; the operator's Ctrl-C still ended
// it. Steps 5 and 6 precede step 7 so that a crashing child and an unreadable
// counter are never swept into AIRA-91's bucket.
//
// The HIERARCHICAL counter is deliberately left to formatConfineReserveAdvisory
// and the peak-RSS report, which ask a different question -- "did anything
// under this scope hit a memory wall" -- and are unchanged by this fix.
//
// supervisorSignal must be a snapshot taken immediately after the wait returned
// (see confineWithDeps): the handler stays live through the post-run teardown,
// and a signal arriving there terminated nothing.
//
// covers: AIRA-70, AIRA-91 Part A, AIRA-138
func classifyConfineTermination(term confineTermination, usage cgroupUsage, supervisorSignal os.Signal, deadlineKill deadlineKind) string {
	if !term.Decoded {
		return ConfineTerminatedUnevaluated
	}
	localOOM, oomEvaluated := usage.LocalOOM()
	killed := term.Signaled && term.Signal == syscall.SIGKILL
	if killed && localOOM {
		return ConfineTerminatedOOM
	}
	if supervisorSignal == syscall.SIGUSR1 {
		// AIRA-247: the daemon's --fail-fast trip signals this supervisor with
		// SIGUSR1. Classify it distinctly (above the generic supervisor-signal
		// branch) so a fail-fast VICTIM is not confused with an operator SIGTERM.
		return ConfineTerminatedFailfastCancelled
	}
	if supervisorSignal != nil {
		return ConfineTerminatedSupervisorSignalPrefix + confineSignalName(supervisorSignal)
	}
	if !term.Signaled {
		return ConfineTerminatedNormal
	}
	if !killed {
		return ConfineTerminatedChildSignalPrefix + confineSignalName(term.Signal)
	}
	if !oomEvaluated {
		return ConfineTerminatedUnevaluated
	}
	if deadlineKill != deadlineKindUnset {
		return ConfineTerminatedDeadlinePrefix + confineDeadlineBound(deadlineKill)
	}
	return ConfineTerminatedUnattributedSIGKILL
}

// shouldRecordConfinePeak is AIRA-264: the send-gate for a peak-RSS learning
// sample. AIRA sizes a signature's future memory reserve from the peaks of PAST
// runs (ConfinePeakHistory -> EstimateMemoryReserve), so a run whose WORKLOAD failed must not move
// a subsequent run's limit: a crash, a non-zero exit, a deadline kill or an
// operator Ctrl-C says nothing trustworthy about how much memory the command
// legitimately needs. Exactly two outcomes are trustworthy, and only two:
//
//   - oom: an OOM anywhere under the scope (the HIERARCHICAL counter, the same
//     bit reportPeak sends). Kept DELIBERATELY -- an OOM is the strongest signal
//     that the estimate was too LOW, and self-heal is built on it:
//     EstimateMemoryReserve's headroom bump when OOMCount>0 and admit.go's
//     1.5xMaxOOMPeak escalation. Excluding OOM would break the self-heal chain
//     the real-cgroup fixture asserts, which the owner ruled must stay
//     (AIRA-264: "keep OOM, exclude the rest").
//   - a CLEAN success: decoded, exited by itself (not signalled), not ended by a
//     supervisor signal, and exit code 0.
//   - a NORMAL non-signaled non-zero exit (e.g. `cargo test` exit 101) whose
//     observed peak exceeds DefaultConfineMemoryReserve (1 GiB): such a run can
//     never shrink an estimate below the 1 GiB cold-start default (preserving
//     AIRA-264's anti-shrinkage invariant) while preventing heavy failing tests
//     from being dropped from peak history (RANT-151, RANT-200).
//
// The clean arm is EXACTLY classifyConfineTermination(...) ==
// ConfineTerminatedNormal AND exitCode == 0. When a job is not signalled,
// `killed` is false, so the OOM / deadline / unattributed-SIGKILL arms (all
// guarded by `killed`) cannot fire, leaving Normal iff decoded, not signalled,
// and no supervisor signal -- the three terms below, all of which are in scope
// at the report site (whereas the deadline classification is computed later).
// TestShouldRecordConfinePeakTracksTheClassifier pins this to the classifier as
// an oracle so the two cannot drift.
func shouldRecordConfinePeak(oom bool, term confineTermination, supervisorSignal os.Signal, exitCode int, integrity ScopeIntegrity, peak ...*int64) bool {
	if integrity.EscapedOrUnplaced() {
		return false
	}
	if oom {
		return true
	}
	if !term.Decoded || term.Signaled || supervisorSignal != nil {
		return false
	}
	if exitCode == 0 {
		return true
	}
	return len(peak) > 0 && peak[0] != nil && *peak[0] > DefaultConfineMemoryReserve
}

// resolveAitestCommand resolves the aira executable path exported to children
// via AIRA_AITEST_WORKER_ADMIT_CMD (RANT-147, RANT-149, RANT-185).
//
// Re-execing `/proc/self/exe` inside Go is fine, but exporting `/proc/self/exe`
// to a child (Python/pytest) makes the child exec ITSELF instead of aira. When
// the running aira binary has been replaced on disk, `filepath.EvalSymlinks`
// returns ENOENT because the kernel symlink target ends in ` (deleted)`. We
// resolve through `os.Readlink`, trim ` (deleted)`, verify the replacement path
// exists on disk, and fall back to `exec.LookPath(os.Args[0])`. This helper
// NEVER returns `/proc/self/exe`; returning `""` cleanly disables aitest
// coordinates rather than poisoning the child.
func resolveAitestCommand(self string) string {
	return resolveAitestCommandWith(self, filepath.EvalSymlinks, os.Readlink, os.Stat, exec.LookPath, func() string {
		if len(os.Args) > 0 {
			return os.Args[0]
		}
		return ""
	})
}

func resolveAitestCommandWith(
	self string,
	evalSymlinks func(string) (string, error),
	readlink func(string) (string, error),
	stat func(string) (os.FileInfo, error),
	lookPath func(string) (string, error),
	arg0 func() string,
) string {
	trimmed := strings.TrimSpace(self)
	if trimmed == "" {
		return ""
	}
	isProcSelfExe := func(p string) bool {
		return filepath.Clean(p) == "/proc/self/exe"
	}
	verifyRegularFile := func(candidate string) string {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || isProcSelfExe(candidate) {
			return ""
		}
		if resolved, err := evalSymlinks(candidate); err == nil {
			candidate = strings.TrimSpace(resolved)
		}
		if candidate == "" || isProcSelfExe(candidate) {
			return ""
		}
		if !filepath.IsAbs(candidate) {
			if abs, err := filepath.Abs(candidate); err == nil {
				candidate = abs
			}
		}
		if isProcSelfExe(candidate) {
			return ""
		}
		info, err := stat(candidate)
		if err != nil || info.IsDir() {
			return ""
		}
		return candidate
	}
	if !isProcSelfExe(trimmed) {
		if resolved, err := evalSymlinks(trimmed); err == nil {
			resolved = strings.TrimSpace(resolved)
			if resolved != "" && !isProcSelfExe(resolved) {
				return resolved
			}
		}
		return trimmed
	}
	if resolved, err := evalSymlinks(trimmed); err == nil {
		resolved = strings.TrimSpace(resolved)
		if resolved != "" && !isProcSelfExe(resolved) {
			return resolved
		}
	}
	if target, err := readlink(trimmed); err == nil {
		cleaned := strings.TrimSuffix(strings.TrimSpace(target), " (deleted)")
		if valid := verifyRegularFile(cleaned); valid != "" {
			return valid
		}
	}
	if argv0 := strings.TrimSpace(arg0()); argv0 != "" && !isProcSelfExe(argv0) {
		if found, err := lookPath(argv0); err == nil {
			if valid := verifyRegularFile(found); valid != "" {
				return valid
			}
		}
	}
	return ""
}

// formatConfineScopeEscapeAdvisory is AIRA-225 part (a): emits one prominent
// standalone stderr warning line whenever a confined process escaped or
// migrated out of its scope (or initial placement could not be verified), so
// the caller is told plainly that memory caps and cgroup.kill did not bind the
// escaped process.
func formatConfineScopeEscapeAdvisory(integrity ScopeIntegrity, escape *DescendantEscapeEvidence) string {
	if !integrity.EscapedOrUnplaced() {
		return ""
	}
	detail := ""
	if escape != nil && escape.PIDIdentity.PID > 0 && strings.TrimSpace(escape.Cgroup) != "" {
		detail = fmt.Sprintf(" (pid %d seen in %s)", escape.PIDIdentity.PID, strings.TrimSpace(escape.Cgroup))
	}
	if integrity == ScopeHandoffUnverified {
		return fmt.Sprintf(ConfineWarningPrefix+": scope-integrity=%s — initial cgroup scope placement could not be verified; memory caps and cgroup.kill may not have bound the job, and peak-rss was not recorded", integrity)
	}
	return fmt.Sprintf(ConfineWarningPrefix+": scope-integrity=%s%s — a process left this confine scope; memory caps and cgroup.kill did not bind the escaped process, and peak-rss was not recorded", integrity, detail)
}

func anonSampleInterval(elapsed time.Duration) time.Duration {
	switch {
	case elapsed < 2*time.Second:
		return 20 * time.Millisecond
	case elapsed < 10*time.Second:
		return 100 * time.Millisecond
	default:
		return 250 * time.Millisecond
	}
}

func startMemoryAnonSampler(scope Scope, fallbackRead func(string) *int64) func() int64 {
	var (
		mu      sync.Mutex
		maxAnon int64
		stopCh  = make(chan struct{})
		doneCh  = make(chan struct{})
		once    sync.Once
	)
	statFD := -1
	if scope != nil && scope.FD() >= 0 {
		if fd, err := unix.Openat(scope.FD(), "memory.stat", unix.O_RDONLY|unix.O_CLOEXEC, 0); err == nil {
			statFD = fd
		}
	}
	var buf [8192]byte
	sampleOnce := func() {
		var sample *int64
		if statFD >= 0 {
			sample = readMemoryAnonBytesFD(statFD, buf[:])
		} else if scope != nil && fallbackRead != nil {
			sample = fallbackRead(scope.Reference())
		}
		if sample != nil && *sample > 0 {
			mu.Lock()
			if *sample > maxAnon {
				maxAnon = *sample
			}
			mu.Unlock()
		}
	}
	go func() {
		defer close(doneCh)
		started := time.Now()
		timer := time.NewTimer(5 * time.Millisecond)
		defer timer.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-timer.C:
				sampleOnce()
				timer.Reset(anonSampleInterval(time.Since(started)))
			}
		}
	}()
	return func() int64 {
		once.Do(func() {
			close(stopCh)
			<-doneCh
			sampleOnce()
			if statFD >= 0 {
				_ = unix.Close(statFD)
				statFD = -1
			}
		})
		mu.Lock()
		defer mu.Unlock()
		return maxAnon
	}
}

func reportConfineRunBestEffort(deps confineDeps, request ConfineRequest, report ConfineRunReport) {
	if deps.reportRun == nil || report.ScopeID == "" {
		return
	}
	report.RepoName = request.repoName
	if request.sessionName != nil {
		report.SessionName = request.sessionName()
	}
	runCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	_ = deps.reportRun(runCtx, request, report)
}

func normalizeRunRepo(repo string) string {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return RepoIdentityNone
	}
	return repo
}

func neverRanExitCode(err error) int {
	if err == nil {
		return 1
	}
	text := strings.TrimSpace(err.Error())
	switch {
	case strings.HasPrefix(text, "U_"):
		return 3
	case strings.HasPrefix(text, "E_CONFINE_ARGUMENT_INVALID"),
		strings.HasPrefix(text, "E_ADMIT_TOO_LARGE"),
		strings.HasPrefix(text, "E_ADMIT_VRAM_TOO_LARGE"),
		strings.HasPrefix(text, "E_ADMIT_WAIT_TOO_LONG"):
		return 2
	case strings.HasPrefix(text, "E_ADMIT_FAILFAST_TRIPPED"):
		return 1
	default:
		return 4
	}
}

func lookupEnvInList(env []string, key string) string {
	if env == nil {
		return os.Getenv(key)
	}
	prefix := key + "="
	found := ""
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			found = strings.TrimPrefix(entry, prefix)
		}
	}
	return found
}

func sanitizeAttributionEnv(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 128 {
		return ""
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	return trimmed
}

func inheritedConfineScopeIDFromEnv(env []string) string {
	scopeID := strings.TrimSpace(lookupEnvInList(env, "AIRA_CONFINE_SCOPE_ID"))
	if scopeID == "" {
		return ""
	}
	if _, _, _, _, ok := parseConfineScopeID(scopeID); !ok {
		return ""
	}
	return scopeID
}

// confineSignalName renders the kernel's own mnemonic ("SIGTERM"). Note that
// syscall.Signal.String() gives the human phrase ("terminated"), not the
// mnemonic, which is why unix.SignalName is used instead. A signal number the
// table does not know falls back to its number rather than to an empty or
// invented label -- the facet must never read as though no signal was involved.
func confineSignalName(sig os.Signal) string {
	if sig == nil {
		return "unknown"
	}
	unixSignal, ok := sig.(syscall.Signal)
	if !ok {
		return sig.String()
	}
	if name := unix.SignalName(unixSignal); name != "" {
		return name
	}
	return "signal-" + strconv.Itoa(int(unixSignal))
}

// formatConfineTerminationAdvisory is the "name the realistic sources" half of
// AIRA-91 Part A. It fires only for the unattributed verdict, and it lists the
// candidate mechanisms AS candidates: the classifier positively established
// that the kill was a SIGKILL this supervisor did not send and that this scope's
// OWN memory.events.local records no OOM, and nothing beyond that.
//
// It names the LOCAL counter explicitly, and adds a clause when the hierarchical
// counter disagrees (build-review round 3, P1). Saying "this scope's
// memory.events records no OOM kill" would be false in exactly the shape this
// verdict exists to serve -- a worker sub-cgroup OOM raises the hierarchical
// counter -- and would contradict formatConfineReserveAdvisory, which reads that
// same hierarchical counter and may be printing an OOM line directly above.
func formatConfineTerminationAdvisory(verdict string, usage cgroupUsage) string {
	if verdict != ConfineTerminatedUnattributedSIGKILL {
		return ""
	}
	// The ancestor-cgroup OOM that earlier revisions listed here has been REMOVED
	// (build-review round 4): oom_kill is keyed on the VICTIM's cgroup, so an
	// ancestor OOM that killed our processes raises OUR local counter and lands
	// on the `oom` verdict, never here. Listing it sent the operator after a
	// cause this verdict has already ruled out.
	line := "confine: the job was SIGKILLed by something this supervisor cannot attribute: it sent no signal itself, " +
		"and this scope's own memory.events.local records no OOM kill. Candidates: an external whole-cgroup kill " +
		"(systemd-oomd under PSI pressure, an `aira confine --kill` -- your own or another session's, a direct cgroup.kill write), " +
		"an external kill -9, or the job killing itself. A `--kill` is not reported to this supervisor, so it cannot tell which."
	if usage.OOMKill != nil && *usage.OOMKill > 0 {
		line += " Note that memory.events (which counts this scope AND everything below it) does record " +
			strconv.FormatInt(*usage.OOMKill, 10) + " OOM kill(s): something in a cgroup BENEATH this scope was " +
			"OOM-killed at its own limit, which is a separate event from whatever killed this job."
	}
	return line
}

// formatConfineOOMLimitAdvisory names WHOSE limit fired, for the `oom` verdict
// only. The facet itself deliberately claims no more than "the OOM killer killed
// this job" (see classifyConfineTermination), because `oom_kill` is keyed on the
// VICTIM's cgroup: a slice-level OOM caused by a NEIGHBOUR's usage looks
// identical there. The local `oom` declaration counter is keyed on the cgroup
// whose limit actually fired, so it separates the two -- and the distinction is
// the difference between "raise your own cap" and "you were AIRA-27 collateral,
// your own cap was never the problem". Returns "" when the counter is
// unreadable: silence, not a guess.
func formatConfineOOMLimitAdvisory(verdict string, usage cgroupUsage) string {
	if verdict != ConfineTerminatedOOM {
		return ""
	}
	own, evaluated := usage.OwnLimitOOM()
	if !evaluated {
		return ""
	}
	if own {
		return "confine: the OOM fired at this scope's OWN memory limit."
	}
	return "confine: the OOM did NOT fire at this scope's own limit — an ancestor cgroup's limit " +
		"(the shared slice) was breached and this job's processes were the collateral. Raising this job's " +
		"own cap will not help; the slice was over-committed."
}

func cleanupConfineScope(scope Scope, started bool) {
	cleanupConfineScopeWithWait(scope, started, 2*time.Second)
}

func cleanupConfineScopeWithWait(scope Scope, started bool, wait time.Duration) bool {
	if scope == nil {
		return true
	}
	if started {
		_ = scope.Kill()
	}
	if wait > 0 {
		if empty, err := scope.Empty(); err != nil || !empty {
			ctx, cancel := context.WithTimeout(context.Background(), wait)
			defer cancel()
			_ = waitEmpty(ctx, scope, wait)
		}
	}
	if rmErr := scope.Remove(); rmErr == nil || confineScopeGone(rmErr) {
		return true
	}
	empty, err := scope.Empty()
	return err == nil && empty
}

// RunConfineSetup verifies its own cgroup, applies child-local priority knobs,
// reports them to the parent, and waits for the parent's release before exec.
func RunConfineSetup(argv []string, diagnostics io.Writer) int {
	handshakeFD, releaseFD, oomAdj, niceValue, ioClass, target, err := parseConfineSetupArgs(argv)
	if err != nil {
		if diagnostics != nil {
			_, _ = fmt.Fprintln(diagnostics, err)
		}
		return 127
	}
	handshake := os.NewFile(uintptr(handshakeFD), "confine-handshake")
	release := os.NewFile(uintptr(releaseFD), "confine-release")
	if handshake == nil || release == nil {
		return 127
	}
	unix.CloseOnExec(handshakeFD)
	unix.CloseOnExec(releaseFD)
	defer handshake.Close()
	defer release.Close()
	// AIRA-121. In ci-shim mode there is no scope to verify: no memory.oom.group
	// was written and no finite memory.max exists anywhere in the ancestry, by
	// design. Gated on the durable install-mode RECORD, not on a flag the parent
	// could pass, so a forged-fd standalone invocation cannot use this to run a
	// heavy job in an oom.group-but-uncapped cgroup on a REAL install -- the check
	// this branch skips is the defence-in-depth mirror of confineWithDeps' own
	// finite-cap refusal, and it stays armed wherever that refusal is armed.
	//
	// Everything AFTER this point still runs: oom_score_adj, nice and ionice are
	// real kernel facts that work without cgroups, so the priorities facet stays a
	// genuine observation rather than being degraded along with the scope.
	shimSetup := ResolveConfineMode() == ConfineModeShim
	if verifyErr := verifyConfineSetupScope(); verifyErr != nil && !shimSetup {
		// No handshake: its absence is what tells the supervisor setup failed.
		if diagnostics != nil {
			_, _ = fmt.Fprintf(diagnostics, "confine setup: verify scope: %v\n", verifyErr)
		}
		return 127
	}
	result := confineHandshake{Schema: confineHandshakeSchema}
	result.OOMScoreAdj = os.WriteFile("/proc/self/oom_score_adj", []byte(strconv.Itoa(oomAdj)+"\n"), 0o644) == nil
	result.Nice = unix.Setpriority(unix.PRIO_PROCESS, 0, niceValue) == nil
	_, _, errno := unix.Syscall(unix.SYS_IOPRIO_SET, uintptr(1), 0, uintptr(confineIOPriority(ioClass)))
	result.IONice = errno == 0
	if err := writeConfineHandshake(handshake, result); err != nil {
		if diagnostics != nil {
			_, _ = fmt.Fprintf(diagnostics, "confine setup: write handshake: %v\n", err)
		}
		return 127
	}
	if err := handshake.Close(); err != nil {
		return 127
	}
	var releaseByte [1]byte
	if _, err := io.ReadFull(release, releaseByte[:]); err != nil {
		if diagnostics != nil {
			_, _ = fmt.Fprintf(diagnostics, "confine setup: wait for release: %v\n", err)
		}
		return 127
	}
	path, lookErr := exec.LookPath(target[0])
	if lookErr != nil {
		if diagnostics != nil {
			_, _ = fmt.Fprintf(diagnostics, "confine setup: %v\n", lookErr)
		}
		return 127
	}
	if err := syscall.Exec(path, target, os.Environ()); err != nil {
		if diagnostics != nil {
			_, _ = fmt.Fprintf(diagnostics, "confine setup: exec: %v\n", err)
		}
		return 127
	}
	return 127
}

func verifyConfineSetupScope() error {
	mount, err := UnifiedCgroupMount()
	if err != nil {
		return err
	}
	path, err := CurrentCgroupPath(mount)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(path, "memory.oom.group"))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(data)) != "1" {
		return errors.New("memory.oom.group is not 1")
	}
	// oom.group alone does not bound growth — it only groups the kill once an OOM
	// occurs. A heavy job must never exec in an UNCAPPED cgroup, or it can still
	// drive the host to a global OOM. Require a finite memory.max somewhere in the
	// ancestry (the effective cap), so a standalone/forged-fd invocation cannot run
	// the target in an oom.group-but-uncapped cgroup (Sol confirm P0-a).
	if !hasFiniteCapAncestor(mount, path) {
		return errors.New("no finite memory.max in cgroup ancestry (uncapped)")
	}
	return nil
}

// hasFiniteCapAncestor reports whether the cgroup at path, or any ancestor up to
// the cgroup2 mount root, has a finite memory.max (memory.max is hierarchical, so
// any finite ancestor bounds the subtree).
func hasFiniteCapAncestor(mount, path string) bool {
	_, ok := effectiveCapFrom(mount, path)
	return ok
}

// effectiveConfineCap returns the effective memory ceiling for a slice path: the
// smallest finite memory.max across the path and its ancestors up to the cgroup2
// mount root, and whether any finite cap bounds the subtree. memory.max is
// hierarchical, so the effective ceiling is the minimum finite value in the
// ancestry — an uncapped slice under a capped parent is still bounded.
func effectiveConfineCap(path string) (int64, bool) {
	mount, err := UnifiedCgroupMount()
	if err != nil {
		return 0, false
	}
	return effectiveCapFrom(mount, path)
}

func effectiveCapFrom(mount, path string) (int64, bool) {
	current := filepath.Clean(path)
	root := filepath.Clean(mount)
	var best int64
	found := false
	for {
		if maximum, finite := readConfineCap(current); finite && maximum > 0 {
			if !found || maximum < best {
				best, found = maximum, true
			}
		}
		if current == root {
			break
		}
		parent := filepath.Dir(current)
		if parent == current || len(parent) < len(root) {
			break
		}
		current = parent
	}
	return best, found
}

func writeConfineHandshake(writer io.Writer, result confineHandshake) error {
	payload, err := json.Marshal(result)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeAll(writer, payload)
}

// confineIOPriority encodes the ioprio_set value: the I/O class in the high bits
// with the pinned lowest best-effort priority (confineIOPriorityData). The child
// syscall and its test both call this, so the test pins the real callsite rather
// than recomputing the expression.
func confineIOPriority(ioClass int) int {
	return ioClass<<13 | confineIOPriorityData
}

func parseConfineSetupArgs(argv []string) (handshakeFD, releaseFD, oomAdj, niceValue, ioClass int, target []string, err error) {
	if len(argv) < 11 || argv[0] != "--handshake-fd" || argv[2] != "--release-fd" || argv[4] != "--oom-score-adj" || argv[6] != "--nice" || argv[8] != "--ionice-class" || argv[10] != "--" || len(argv) == 11 || argv[11] == "" {
		return 0, 0, 0, 0, 0, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: malformed confine setup arguments")
	}
	values := []*int{&handshakeFD, &releaseFD, &oomAdj, &niceValue, &ioClass}
	for i, text := range []string{argv[1], argv[3], argv[5], argv[7], argv[9]} {
		value, parseErr := strconv.Atoi(text)
		if parseErr != nil {
			return 0, 0, 0, 0, 0, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: malformed confine setup arguments")
		}
		*values[i] = value
	}
	if handshakeFD < 3 || releaseFD < 3 || handshakeFD == releaseFD || oomAdj < -1000 || oomAdj > 1000 || niceValue < -20 || niceValue > 19 || ioClass != 2 {
		return 0, 0, 0, 0, 0, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: malformed confine setup arguments")
	}
	return handshakeFD, releaseFD, oomAdj, niceValue, ioClass, append([]string(nil), argv[11:]...), nil
}
