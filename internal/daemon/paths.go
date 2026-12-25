package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"aira/internal/runner"
	"aira/internal/store"
)

type Paths struct {
	StateHome     string
	StateID       string
	DBPath        string
	ConfineDBPath string
	RegistryPath  string
	LeaseStateDir string
	// ConfineDetachDir holds one durable directory per detached confine job
	// (AIRA-22): its record plus its captured stdout/stderr. It is under the
	// STATE home rather than RuntimeDir on purpose — RuntimeDir resolves under
	// XDG_RUNTIME_DIR, which is tmpfs, and capturing an hour of a merge gate's
	// output into RAM inside the project whose whole purpose is bounding RAM
	// would be self-defeating. State home also survives a reboot, so a finished
	// job's result outlives more than the session that launched it.
	ConfineDetachDir string
	RuntimeDir       string
	SocketPath       string
	LockPath         string
	LegacyLockPath   string
}

const (
	defaultReapInterval         = 30 * time.Second
	defaultDiscoveryInterval    = 30 * time.Second
	defaultJournalFlushInterval = 60 * time.Second
	defaultWatchPollInterval    = 500 * time.Millisecond
	defaultAdmitPollInterval    = 250 * time.Millisecond
	// defaultAdmitFreezeMaxHold bounds how long the fairness freeze may block the
	// whole queue CONTINUOUSLY before the evaluator must make one backfilling pass
	// (AIRA-59; AIRA-307 replaced the maxHold-long yield window that used to follow
	// each hold with that single pass). Before AIRA-59 a freeze lasted until its
	// head waiter's own timeout, so one ordinary oversized request stalled every
	// session on the machine for up to 30 minutes on a visibly idle box.
	// Crucially the bound is INDEPENDENT of max_wait_ms, which is what makes
	// AIRA-58's far more generous wait ceiling safe rather than catastrophic.
	// 0/"disabled" makes the strict freeze (once a head's AIRA-307 budget is
	// spent) unbounded. It applies only to UNPUSHED heads: a pushed head (AIRA-309)
	// has no backstop.
	//
	// 5 minutes (AIRA-307; was 2): the hold now ends in ONE backfilling pass
	// rather than a 2-minute yield, so it must outlast the time releases take to
	// make room for a big head. The 2026-10-12 replay released about 3.6 GB per
	// minute, so a 12 GiB head starting from a full ledger needs about 3.6
	// minutes of strict hold; at 2 minutes every such head would still be refilled
	// once per hold.
	defaultAdmitFreezeMaxHold = 5 * time.Minute
	defaultWatchdogInterval   = 2 * time.Second
	// AIRA-103 samples on the SAME cadence as the watchdog so the daemon has one
	// notion of "sustained memory pressure", differing only in what it measures
	// and what it does about it.
	defaultSliceCeilingInterval = 2 * time.Second
	defaultScopeReapInterval    = 5 * time.Minute
	defaultScopeReapGrace       = 2 * time.Minute

	// defaultStaleLeaseReleaseGrace is a LEASE-TTL policy, not a liveness
	// proof: any admitGranted lease whose scope is STILL found empty this
	// long after grantedAt (the daemon's own in-memory record of the exact
	// grant moment -- never enqueue time, which conflates ordinary
	// admission-queue contention with launch abandonment, and never any
	// external PID/filesystem signal) is reclaimed, unconditionally, once the
	// kernel itself confirms the scope is empty at reclaim time. This is
	// deliberately NOT framed as "the owner is dead": Sol/Codex's round-4
	// review established that no signal available to this daemon can
	// actually prove that -- a live launcher can be legitimately SIGSTOPed,
	// cgroup-frozen, or stuck in an unbounded kernel/filesystem operation for
	// longer than any fixed bound, and THIS POLICY WILL RECLAIM ITS LEASE
	// ANYWAY if that exceeds 15 minutes, which could break a launch that was
	// never actually abandoned. This is an accepted, deliberate trade-off
	// (an ordinary lease has always had this shape: bounded lifetime,
	// reclaimed on non-use, regardless of whether the holder could in
	// principle still resume) chosen because the alternative -- a
	// renewal/heartbeat protocol so an in-progress launch can explicitly
	// extend its own lease -- is real new machinery this project's
	// architectural-simplicity preference weighs against for a scenario
	// (a launcher paused for over 15 minutes before ever populating its
	// scope) with no evidence of ever occurring in practice. 15 minutes is
	// chosen because ordinary grant-to-populated latency is a fraction of a
	// second (scope creation immediately followed by child placement,
	// internal/runner/confine_linux.go) -- two to three orders of magnitude
	// of margin over anything this project has observed, not because it
	// proves anything. See AIRA-49's plan changelog (v1 through v5) for the
	// four review rounds that shaped this.
	//
	// It is a NEW, dedicated constant: defaultScopeReapGrace (2 minutes) is a
	// different mechanism, protected by the unrelated and already-safe
	// !hasLiveLease gate, and must not be reused here.
	defaultStaleLeaseReleaseGrace = 15 * time.Minute
)

type watchdogMode string

const (
	watchdogOff     watchdogMode = "off"
	watchdogObserve watchdogMode = "observe"
	watchdogEnforce watchdogMode = "enforce"
)

func watchdogModeFromEnv() (watchdogMode, error) {
	mode := watchdogMode(strings.TrimSpace(os.Getenv("AIRA_DAEMON_WATCHDOG_MODE")))
	if mode == "" {
		return watchdogOff, nil
	}
	switch mode {
	case watchdogOff, watchdogObserve, watchdogEnforce:
		return mode, nil
	default:
		return "", fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_WATCHDOG_MODE must be off, observe, or enforce")
	}
}

// watchdogSelectMode says which victim choice acts. observe keeps the original
// one (chooseByAncestor) and records beside it what choosing by cgroup would have
// done; enforce acts on the choice by cgroup and never runs the original.
type watchdogSelectMode string

const (
	watchdogSelectObserve watchdogSelectMode = "observe"
	watchdogSelectEnforce watchdogSelectMode = "enforce"
)

func watchdogSelectModeFromEnv() (watchdogSelectMode, error) {
	switch mode := watchdogSelectMode(strings.TrimSpace(os.Getenv("AIRA_DAEMON_WATCHDOG_SELECT_MODE"))); mode {
	case "", watchdogSelectObserve:
		return watchdogSelectObserve, nil
	case watchdogSelectEnforce:
		return mode, nil
	default:
		return "", fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_WATCHDOG_SELECT_MODE must be observe or enforce")
	}
}

func watchdogIntervalFromEnv() (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv("AIRA_DAEMON_WATCHDOG_INTERVAL"))
	if value == "" {
		return defaultWatchdogInterval, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil || interval < time.Second || interval >= 30*time.Second {
		return 0, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_WATCHDOG_INTERVAL must be a Go duration in [1s,30s)")
	}
	return interval, nil
}

// sliceCeilingModeFromEnv / sliceCeilingIntervalFromEnv deliberately mirror the
// watchdog's pair above, including defaulting to OFF: this subsystem reduces the
// capacity admission believes in, and on a machine whose configured slice
// ceiling already exceeds what the box can afford that is a real (if safe)
// capacity cut. AIRA-177: `aira install` now renders `enforce` into a freshly
// installed unit by default, so at the PRODUCT level this subsystem is on by
// default; what stays off by default is what this function decides -- the raw
// env-var default for a daemon started OUTSIDE the installed unit (`aira daemon
// serve` by hand, the /proc/self/exe fallback, every test), which is unchanged
// and independent because install always renders an explicit Environment= line.
// Its reserve is not a knob for the same reason the watchdog's thresholds are
// not -- the existing knob for "how much of this machine AIRA may have" is
// `aira install --memory-max`, which sets the bound this can never exceed.
func sliceCeilingModeFromEnv() (sliceCeilingMode, error) {
	mode := sliceCeilingMode(strings.TrimSpace(os.Getenv("AIRA_DAEMON_SLICE_CEILING_MODE")))
	if mode == "" {
		return sliceCeilingOff, nil
	}
	switch mode {
	case sliceCeilingOff, sliceCeilingObserve, sliceCeilingEnforce:
		return mode, nil
	default:
		return "", fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_SLICE_CEILING_MODE must be off, observe, or enforce")
	}
}

// sliceCeilingConfigFromEnv reads EVERY slice-ceiling setting, and reads all but
// the mode only when the subsystem is actually wanted.
//
// That ordering is the whole point. This ships default-OFF, and the safety claim
// made for it is that off is EXACTLY today's behaviour. Validating the interval
// unconditionally broke that claim: a typo in AIRA_DAEMON_SLICE_CEILING_INTERVAL
// would refuse to start the daemon even with the mode off. A deliberate
// divergence from the watchdog's own pair, which parses both unconditionally.
// AIRA-106's two sizing variables follow the same rule.
//
// The returned policy carries MemTotal=0: only the caller can read MemTotal, and
// it is the caller that decides whether the resulting policy is usable on this
// machine (sliceCeilingPolicy.refusal).
func sliceCeilingConfigFromEnv() (sliceCeilingMode, time.Duration, sliceCeilingPolicy, error) {
	policy := sliceCeilingPolicy{reserveMax: sliceCeilingReserveMaxDefault, freeMin: sliceCeilingFreeMinDefault}
	mode, err := sliceCeilingModeFromEnv()
	if err != nil {
		return "", 0, policy, err
	}
	if mode == sliceCeilingOff {
		return mode, defaultSliceCeilingInterval, policy, nil
	}
	interval, err := sliceCeilingIntervalFromEnv()
	if err != nil {
		return "", 0, policy, err
	}
	if policy.reserveMax, err = sliceCeilingSizeFromEnv(
		"AIRA_DAEMON_SLICE_CEILING_RESERVE_MAX", sliceCeilingReserveMaxDefault); err != nil {
		return "", 0, policy, err
	}
	if policy.freeMin, err = sliceCeilingSizeFromEnv(
		"AIRA_DAEMON_SLICE_CEILING_FREE_MIN", sliceCeilingFreeMinDefault); err != nil {
		return "", 0, policy, err
	}
	return mode, interval, policy, nil
}

// sliceCeilingSizeFromEnv parses one of AIRA-106's two sizing parameters through
// the SHARED portable size parser (runner.ParseMemorySize), so "16G", "16GB",
// "16GiB" and a bare byte count all mean the same thing here as they do on
// `aira confine --memory-max`. A negative value is impossible through that parser
// (it accepts no sign) but is rejected anyway rather than trusted.
func sliceCeilingSizeFromEnv(name string, fallback int64) (int64, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	size, err := runner.ParseMemorySize(value)
	if err != nil || size < 0 {
		return 0, fmt.Errorf("E_CONFIG_INVALID: %s must be a non-negative byte size such as 16G", name)
	}
	return size, nil
}

func sliceCeilingIntervalFromEnv() (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv("AIRA_DAEMON_SLICE_CEILING_INTERVAL"))
	if value == "" {
		return defaultSliceCeilingInterval, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil || interval < time.Second || interval >= 30*time.Second {
		return 0, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_SLICE_CEILING_INTERVAL must be a Go duration in [1s,30s)")
	}
	return interval, nil
}

// AIRA-113. The oom-steer subsystem's two settings, in the same
// mode-then-the-rest shape as the slice ceiling's pair above. The default is
// ENFORCE (owner decision, AIRA-420): job caps may add up to more than the slice
// limit, and docs/superpowers/specs/2026-11-15-cap-headroom-design.md makes
// steering a precondition for that. Without it an OOM at the slice limit kills
// the largest job rather than the one over its booking. Only an explicit "off"
// skips the interval check.
func oomSteerModeFromEnv() (oomSteerMode, error) {
	mode := oomSteerMode(strings.TrimSpace(os.Getenv("AIRA_DAEMON_OOM_STEER_MODE")))
	if mode == "" {
		return oomSteerEnforce, nil
	}
	switch mode {
	case oomSteerOff, oomSteerObserve, oomSteerEnforce:
		return mode, nil
	default:
		return "", fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_OOM_STEER_MODE must be off, observe, or enforce")
	}
}

// oomSteerIntervalFromEnv bounds the cadence BELOW the admission charge refresh
// (oomSteerIntervalCeiling, 1s). A slower loop would only ever see RSS
// readings the ledger had already absorbed into the charge, which is precisely
// the inertness AIRA-29 §3.6 refused to ship — so an interval at or above one
// second is a configuration error, not a slow but working setting.
func oomSteerIntervalFromEnv() (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv("AIRA_DAEMON_OOM_STEER_INTERVAL"))
	if value == "" {
		return defaultOOMSteerInterval, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil || interval < 50*time.Millisecond || interval >= oomSteerIntervalCeiling {
		return 0, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_OOM_STEER_INTERVAL must be a Go duration in [50ms,%s)", oomSteerIntervalCeiling)
	}
	return interval, nil
}

func oomSteerConfigFromEnv() (oomSteerMode, time.Duration, error) {
	mode, err := oomSteerModeFromEnv()
	if err != nil {
		return "", 0, err
	}
	if mode == oomSteerOff {
		return mode, defaultOOMSteerInterval, nil
	}
	interval, err := oomSteerIntervalFromEnv()
	if err != nil {
		return "", 0, err
	}
	return mode, interval, nil
}

func admitPollIntervalFromEnv() (time.Duration, error) {
	value, set := os.LookupEnv("AIRA_DAEMON_ADMIT_POLL_INTERVAL")
	if !set || value == "" {
		return defaultAdmitPollInterval, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil || interval < 250*time.Millisecond || interval >= 10*time.Second {
		return 0, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_ADMIT_POLL_INTERVAL must be a Go duration in [250ms,10s)")
	}
	return interval, nil
}

// admitFreezeMaxHoldFromEnv accepts a Go duration of at least 1s, or
// "disabled"/"0". Disabled means the strict fairness freeze is UNBOUNDED again —
// the pre-AIRA-59 behaviour once a head's AIRA-307 budget is spent — and the
// evaluator then leaves the phase anchor untouched rather than writing state
// nothing reads. (AIRA-307 deleted the AIRA_DAEMON_ADMIT_BACKFILL_GRACE setting
// whose convention this followed: the head's byte budget replaced that
// time-based backfill window.)
func admitFreezeMaxHoldFromEnv() (time.Duration, error) {
	value, set := os.LookupEnv("AIRA_DAEMON_ADMIT_FREEZE_MAX_HOLD")
	if !set || value == "" {
		return defaultAdmitFreezeMaxHold, nil
	}
	if value == "disabled" || value == "0" {
		return 0, nil
	}
	hold, err := time.ParseDuration(value)
	// Floor at one second, comfortably above any permitted poll interval
	// (admitPollIntervalFromEnv caps at 10s but defaults to 250ms). A hold shorter
	// than a poll interval is refused rather than merely tolerated: the evaluator
	// would then routinely leap a whole hold between passes, which the duty cycle
	// handles but which makes the setting meaningless.
	if err != nil || hold < time.Second {
		return 0, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_ADMIT_FREEZE_MAX_HOLD must be a Go duration of at least 1s, disabled, or 0")
	}
	return hold, nil
}

func watchPollIntervalFromEnv() (time.Duration, error) {
	value, set := os.LookupEnv("AIRA_DAEMON_WATCH_POLL_INTERVAL")
	if !set || value == "" {
		return defaultWatchPollInterval, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil || interval < 250*time.Millisecond || interval >= 10*time.Second {
		return 0, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_WATCH_POLL_INTERVAL must be a Go duration in [250ms,10s)")
	}
	return interval, nil
}

func reapIntervalFromEnv() (time.Duration, error) {
	value, set := os.LookupEnv("AIRA_DAEMON_REAP_INTERVAL")
	if !set || value == "" {
		return defaultReapInterval, nil
	}
	if value == "disabled" || value == "0" {
		return 0, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil || interval <= 0 {
		return 0, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_REAP_INTERVAL must be a positive Go duration, disabled, or 0")
	}
	return interval, nil
}

func journalFlushIntervalFromEnv() (time.Duration, error) {
	value, set := os.LookupEnv("AIRA_DAEMON_JOURNAL_FLUSH_INTERVAL")
	if !set || value == "" {
		return defaultJournalFlushInterval, nil
	}
	if value == "disabled" || value == "0" {
		return 0, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil || interval < time.Second {
		return 0, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_JOURNAL_FLUSH_INTERVAL must be a Go duration of at least 1s, disabled, or 0")
	}
	return interval, nil
}

func registryDiscoveryIntervalFromEnv() (time.Duration, error) {
	value, set := os.LookupEnv("AIRA_DAEMON_DISCOVERY_INTERVAL")
	if !set || value == "" {
		return defaultDiscoveryInterval, nil
	}
	if value == "disabled" || value == "0" {
		return 0, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil || interval < time.Second {
		return 0, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_DISCOVERY_INTERVAL must be a Go duration of at least 1s, disabled, or 0")
	}
	return interval, nil
}

func scopeReapIntervalFromEnv() (time.Duration, error) {
	value, set := os.LookupEnv("AIRA_DAEMON_SCOPE_REAP_INTERVAL")
	if !set || value == "" {
		return defaultScopeReapInterval, nil
	}
	if value == "disabled" || value == "0" {
		return 0, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil || interval < time.Second {
		return 0, fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_SCOPE_REAP_INTERVAL must be a Go duration of at least 1s, disabled, or 0")
	}
	return interval, nil
}

// PathsFromEnv pins the state identity from the daemon's own environment.
func PathsFromEnv() (Paths, error) {
	stateHome := strings.TrimSpace(os.Getenv("XDG_STATE_HOME"))
	home := ""
	if stateHome == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return Paths{}, err
		}
	}
	return PathsFromEnvironment(stateHome, strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")), home)
}

// PathsFromEnvironment resolves the same daemon identity as PathsFromEnv from
// explicit environment values. It lets service-aware callers compare identities
// without mutating process-global environment variables.
func PathsFromEnvironment(stateHome, runtimeDir, home string) (Paths, error) {
	stateHome = strings.TrimSpace(stateHome)
	if stateHome == "" {
		if strings.TrimSpace(home) == "" {
			return Paths{}, errors.New("HOME is unset; cannot resolve XDG_STATE_HOME")
		}
		stateHome = filepath.Join(home, ".local", "state")
	}
	stateHome, err := store.CanonicalPath(stateHome)
	if err != nil {
		return Paths{}, err
	}
	runtime := strings.TrimSpace(runtimeDir)
	if runtime == "" {
		runtime = filepath.Join(stateHome, "aira", "run")
	}
	runtime, err = filepath.Abs(runtime)
	if err != nil {
		return Paths{}, err
	}
	sum := sha256.Sum256([]byte(stateHome))
	stateID := hex.EncodeToString(sum[:16])
	daemonDir := filepath.Join(runtime, "aira", stateID)
	stateDir := filepath.Join(stateHome, "aira")
	return Paths{
		StateHome: stateHome, StateID: stateID,
		DBPath: filepath.Join(stateDir, "state.db"), ConfineDBPath: filepath.Join(stateDir, "confine.db"),
		RegistryPath:     filepath.Join(stateDir, "registry.jsonl"),
		LeaseStateDir:    filepath.Join(stateDir, "leases"),
		ConfineDetachDir: filepath.Join(stateDir, "confine"), RuntimeDir: daemonDir,
		SocketPath: filepath.Join(daemonDir, "daemon.sock"),
		// One daemon per state.db (AIRA-289): the single-instance lock lives with
		// the database, not beside the socket, so processes that disagree about
		// XDG_RUNTIME_DIR still contend for the same lock.
		LockPath: filepath.Join(stateDir, "daemon.lock"),
		// Until pre-v0.34 binaries are gone, a running daemon also holds the old
		// runtime-directory lock, so an older client sharing its runtime directory
		// cannot win that lock and start a second daemon on this state.
		LegacyLockPath: filepath.Join(daemonDir, "daemon.lock"),
	}, nil
}

type LockInfo struct {
	PID    int    `json:"pid"`
	BootID string `json:"boot_id"`
	// CPUSlotsPerCore is the ratio the LIVE daemon adopted at start (AIRA-283),
	// so `aira install` can tell a recorded ratio from the one actually in force
	// and say "restart required" instead of leaving a silently stale daemon. Zero
	// is an absence (a daemon that predates AIRA-283), never a ratio.
	CPUSlotsPerCore int `json:"cpu_slots_per_core,omitempty"`
	// Socket is the socket path the holder serves (AIRA-289). It is read only to
	// choose and word a client's error when it cannot reach the lock holder;
	// nothing dials it.
	Socket string `json:"socket,omitempty"`
}

type StatusInfo struct {
	Running bool     `json:"running"`
	Ready   bool     `json:"ready"`
	Lock    LockInfo `json:"lock"`
}

func currentBootID() string {
	data, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(data))
}

func writeLockInfo(file *os.File, cpuSlotsPerCore int, socket string) error {
	if err := file.Truncate(0); err != nil {
		return err
	}
	if _, err := file.Seek(0, 0); err != nil {
		return err
	}
	if err := json.NewEncoder(file).Encode(LockInfo{PID: os.Getpid(), BootID: currentBootID(), CPUSlotsPerCore: cpuSlotsPerCore, Socket: socket}); err != nil {
		return err
	}
	return file.Sync()
}

func readLockInfo(path string) LockInfo {
	data, err := os.ReadFile(path)
	if err != nil {
		return LockInfo{}
	}
	var info LockInfo
	_ = json.Unmarshal(data, &info)
	return info
}

// lockHeldElsewhere reports whether another open file description holds the
// flock on path. A missing or unopenable lock file reads as not held.
func lockHeldElsewhere(path string) bool {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer file.Close()
	lockErr := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if lockErr == nil {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		return false
	}
	return errors.Is(lockErr, unix.EWOULDBLOCK) || errors.Is(lockErr, unix.EAGAIN)
}

// Status checks both the lock holder identity and socket acceptability. The
// state lock (beside state.db) is the daemon's identity; a pre-v0.34 daemon
// holds only the legacy runtime-directory lock, so it is consulted too, which
// keeps `aira daemon status|stop` and `aira install` truthful across the
// upgrade window (a v0.34 daemon holds both, with the same record).
func Status(paths Paths) StatusInfo {
	info := StatusInfo{Lock: readLockInfo(paths.LockPath)}
	held := lockHeldElsewhere(paths.LockPath)
	if !held && paths.LegacyLockPath != "" && paths.LegacyLockPath != paths.LockPath && lockHeldElsewhere(paths.LegacyLockPath) {
		held = true
		info.Lock = readLockInfo(paths.LegacyLockPath)
	}
	if held {
		info.Running = info.Lock.PID > 0 && info.Lock.BootID != "" && info.Lock.BootID == currentBootID()
	}
	conn, err := net.DialTimeout("unix", paths.SocketPath, 100*time.Millisecond)
	if err == nil {
		info.Ready = true
		_ = conn.Close()
	}
	return info
}

// Stop performs the explicit operator-authorised SIGTERM action, guarded
// against pid reuse by the recorded kernel boot identity.
func Stop(paths Paths) error {
	status := Status(paths)
	if !status.Running || status.Lock.PID <= 0 {
		return fmt.Errorf("%s: daemon is not running", CodeUnavailable)
	}
	if status.Lock.BootID != currentBootID() {
		return fmt.Errorf("%s: daemon lock belongs to another boot", CodeUnavailable)
	}
	process, err := os.FindProcess(status.Lock.PID)
	if err != nil {
		return fmt.Errorf("%s: %w", CodeUnavailable, err)
	}
	if err := process.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("%s: %w", CodeUnavailable, err)
	}
	return nil
}
