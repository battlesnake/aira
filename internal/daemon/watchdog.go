package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"aira/internal/runner"
)

const (
	// The trip is a share of MemTotal (watchdogThresholdsFor); this is its upper
	// bound, reached at a MemTotal of 78.43 GiB. The slice ceiling's freeMin
	// default sits on it, so a trip that kept growing would put that default
	// inside the kill band on a larger host.
	watchdogLowMemAvailable = int64(8 << 30)
	// 102/1000 of MemTotal available is the trip.
	watchdogLowPermille    = int64(102)
	watchdogDebounce       = 3
	watchdogGrace          = 5 * time.Second
	watchdogPostKillSettle = time.Second
	watchdogEmitTimeout    = 250 * time.Millisecond
	// Approximately ceil(postKillSettle/interval). This is 1 because the
	// one-second settle is no longer than the minimum legal watchdog interval.
	watchdogReArmCooldown = max(1, int((watchdogPostKillSettle+defaultWatchdogInterval-1)/defaultWatchdogInterval))
)

// watchdogThresholds are the byte figures one daemon runs with, fixed at start.
type watchdogThresholds struct {
	lowMemAvailable     int64 // below this, consecutive samples arm the watchdog
	recoverMemAvailable int64 // at or above this, an episode that acted is over
	minVictimRSS        int64 // smaller victims would not relieve the machine
	debounce            int   // consecutive low samples before the first action
}

// watchdogThresholdsFor scales the thresholds with the machine: trip at 10.2% of
// MemTotal available, recover at twice that, victims of at least a quarter of it,
// never above 8, 16 and 2 GiB. An unestablished MemTotal yields zeros, which
// validWatchdogDeps refuses.
//
// covers: AIRA-419
func watchdogThresholdsFor(memTotal int64) watchdogThresholds {
	low := min(memTotal/1000*watchdogLowPermille, watchdogLowMemAvailable)
	return watchdogThresholds{lowMemAvailable: low, recoverMemAvailable: 2 * low, minVictimRSS: low / 4, debounce: watchdogDebounce}
}

type watchdogCgroup struct {
	path     string
	uncapped bool
}

type watchdogProc struct {
	pid       int
	ppid      int
	comm      string
	rss       int64
	startTime uint64
	cgroup    watchdogCgroup
	uid       int
	// confineSupervisor is set by markConfineSupervisors.
	confineSupervisor bool
}

// watchdogEvent is one audit record. PID, Comm, RSS and StartTime describe the
// victim, TreeRSS the whole tree that is signalled with it.
type watchdogEvent struct {
	At           time.Time              `json:"at"`
	Mode         watchdogMode           `json:"mode"`
	SelectMode   watchdogSelectMode     `json:"select_mode,omitempty"`
	Decision     string                 `json:"decision"`
	Reason       string                 `json:"reason,omitempty"`
	PSIAvg10     *float64               `json:"psi_full_avg10,omitempty"`
	PSITotal     *uint64                `json:"psi_full_total_us,omitempty"`
	MemAvailable int64                  `json:"mem_available_bytes,omitempty"`
	PID          int                    `json:"pid,omitempty"`
	Comm         string                 `json:"comm,omitempty"`
	RSS          int64                  `json:"rss_bytes,omitempty"`
	TreeRSS      int64                  `json:"tree_rss_bytes,omitempty"`
	StartTime    uint64                 `json:"start_time,omitempty"`
	Cgroup       string                 `json:"cgroup,omitempty"`
	Outcome      string                 `json:"outcome,omitempty"`
	Targets      []watchdogTargetResult `json:"targets,omitempty"`
}

type watchdogDeps struct {
	readPressure      func() (float64, uint64, bool, string)
	readMemAvailable  func() (int64, bool, string)
	snapshotProcs     func() (map[int]watchdogProc, error)
	pidfdOpen         func(int) (int, error)
	pidfdSignal       func(int, unix.Signal) error
	pidfdExited       func(int) (bool, error)
	closeFD           func(int) error
	startTime         func(int) (uint64, bool, string)
	cgroupOf          func(int) (watchdogCgroup, bool, string)
	confineSupervisor func(int) bool
	interlockOK       func() (release func(), ok bool, reason string)
	emitEvent         func(context.Context, watchdogEvent) error
	logf              func(format string, args ...any)
	sleep             func(context.Context, time.Duration) bool
	now               func() time.Time
	watchdogThresholds
	selectMode     watchdogSelectMode
	grace          time.Duration
	postKillSettle time.Duration
	uid            int
	daemonPID      int
	daemonCgroup   string
}

func readHostPressureFull() (float64, uint64, bool, string) {
	data, err := os.ReadFile("/proc/pressure/memory")
	if err != nil {
		return 0, 0, false, "read-error"
	}
	return parseHostPressureFull(data)
}

// parseHostPressureFull is the `full` line of /proc/pressure/memory, through the
// one PSI parser the CPU frame (AIRA-370) also uses.
func parseHostPressureFull(data []byte) (float64, uint64, bool, string) {
	return runner.ParsePressureAvg10(data, "full")
}

func readMemAvailable() (int64, bool, string) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, false, "read-error"
	}
	return parseMemAvailable(data)
}

// ReadMemAvailable exposes THE MemAvailable reader — the same one the memory
// watchdog and AIRA-103/106's effective-ceiling computation already use — to the
// other packages that need the same "how much RAM can a new allocation actually
// get" fact. Today that is `aira install --ci` (AIRA-120), which snapshots it
// once at install time to size the static slice ceiling.
//
// It is deliberately a thin wrapper over readMemAvailable rather than a second
// reader: the /proc/meminfo parse, the kB-unit check, and the
// established/unevaluated contract (ok=false plus a reason, never a fabricated
// zero) all stay in exactly one place.
func ReadMemAvailable() (int64, bool, string) { return readMemAvailable() }

func parseMemAvailable(data []byte) (int64, bool, string) {
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "MemAvailable:" {
			continue
		}
		if len(fields) != 3 || fields[2] != "kB" {
			return 0, false, "parse-error"
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || kb < 0 || kb > (1<<63-1)/1024 {
			return 0, false, "parse-error"
		}
		return kb * 1024, true, ""
	}
	return 0, false, "memavailable-absent"
}

func runWatchdog(ctx context.Context, mode watchdogMode, interval time.Duration, deps watchdogDeps) {
	if mode == watchdogOff || interval == 0 {
		<-ctx.Done()
		return
	}
	if !validWatchdogDeps(deps) {
		log.Printf("aira daemon: watchdog disabled: invalid dependencies (low_mem=%d recover_mem=%d debounce=%d; the thresholds are zero when MemTotal could not be read); watchdog will not run", deps.lowMemAvailable, deps.recoverMemAvailable, deps.debounce)
		return
	}
	log.Printf("aira daemon: watchdog mode=%s select=%s trip=%.2fGiB recover=%.2fGiB min_victim=%.2fGiB", mode, deps.selectMode,
		bytesToGiB(deps.lowMemAvailable), bytesToGiB(deps.recoverMemAvailable), bytesToGiB(deps.minVictimRSS))
	episode := watchdogEpisode{}
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		evaluateWatchdog(ctx, mode, &episode, deps)
		if !deps.sleep(ctx, interval) {
			return
		}
	}
}

func validWatchdogDeps(deps watchdogDeps) bool {
	return deps.lowMemAvailable > 0 &&
		deps.recoverMemAvailable > deps.lowMemAvailable &&
		deps.debounce >= 1 &&
		deps.readMemAvailable != nil &&
		deps.readPressure != nil &&
		deps.snapshotProcs != nil &&
		deps.emitEvent != nil &&
		deps.pidfdOpen != nil &&
		deps.pidfdSignal != nil &&
		deps.pidfdExited != nil &&
		deps.closeFD != nil &&
		deps.startTime != nil &&
		deps.cgroupOf != nil &&
		deps.confineSupervisor != nil &&
		deps.interlockOK != nil &&
		deps.now != nil &&
		deps.sleep != nil
}

func (s *Server) runWatchdog(ctx context.Context, mode watchdogMode, interval time.Duration, deps watchdogDeps) {
	runWatchdog(ctx, mode, interval, deps)
}

// evaluateWatchdog takes one sample and does what the episode asks for.
func evaluateWatchdog(ctx context.Context, mode watchdogMode, episode *watchdogEpisode, deps watchdogDeps) {
	available, ok, reason := deps.readMemAvailable()
	report := &watchdogReport{deps: deps, mode: mode, available: available}
	defer report.audit(ctx)
	action := episode.Sample(available, ok, deps.watchdogThresholds)
	if !ok {
		report.add(watchdogEvent{Decision: "unevaluated", Reason: "memavailable:" + reason})
		return
	}
	switch action {
	case watchdogRecovered:
		report.add(watchdogEvent{Decision: "recovered"})
	case watchdogTrip, watchdogActAgain:
		report.trip = action == watchdogTrip
		episode.Settle(relieveMemory(ctx, mode, deps, report))
	}
}

// relieveMemory chooses one victim tree and, in enforce mode, ends it. Nothing is
// logged or audited before the first round of signals.
//
// A victim that is still being torn down can be chosen again by the next action.
// That is benign: every signal revalidates its target, and the episode paces them.
func relieveMemory(ctx context.Context, mode watchdogMode, deps watchdogDeps, report *watchdogReport) watchdogActResult {
	procs, err := deps.snapshotProcs()
	if err != nil {
		report.add(watchdogEvent{Decision: "unevaluated", Reason: "process-snapshot:" + err.Error()})
		return watchdogUnevaluated
	}
	choice := chooseWatchdogVictim(deps.selectMode, procs, deps)
	if deps.selectMode == watchdogSelectObserve {
		// Last, so that the comparison delays nothing.
		defer func() { report.compare(choice, chooseByCgroup(procs, deps)) }()
	}
	if choice.none() {
		report.add(watchdogEvent{Decision: "defer", Reason: "no eligible victim; deferring to the kernel"})
		return watchdogNoVictim
	}
	event := choice.event()
	wouldSignal := fmt.Sprintf("would_signal: SIGTERM; SIGKILL after grace if still alive and MemAvailable remains < %.2f GiB", bytesToGiB(deps.lowMemAvailable))
	if mode != watchdogEnforce {
		event.Decision, event.Outcome = "would_signal", wouldSignal
		report.add(event)
		return watchdogActed
	}
	release, allowed, reason := deps.interlockOK()
	if !allowed || release == nil {
		event.Decision, event.Reason, event.Outcome = "would_signal", "interlock: "+reason, "degraded_to_observe; "+wouldSignal
		report.add(event)
		return watchdogActed
	}
	defer release()
	event.Decision = "outcome"
	event.Targets = signalTree(ctx, deps, choice.targets, func(delivered int) {
		signalled := choice.event()
		signalled.Decision, signalled.Reason = "signalled", fmt.Sprintf("SIGTERM delivered to %d of %d processes; SIGKILL follows after %s if memory is still low", delivered, len(choice.targets), deps.grace)
		report.add(signalled)
	})
	event.Outcome, event.Reason = event.Targets[0].Outcome, event.Targets[0].Reason
	report.add(event)
	if !watchdogTreeActed(event.Targets) {
		return watchdogNoVictim
	}
	return watchdogActed
}

// event describes a choice; the caller sets the decision.
func (c watchdogChoice) event() watchdogEvent {
	return watchdogEvent{PID: c.victim.pid, Comm: c.victim.comm, RSS: c.victim.rss, TreeRSS: c.treeRSS(),
		StartTime: c.victim.startTime, Cgroup: c.victim.cgroup.path}
}

// watchdogReport collects the events of one evaluation. Each is written to the
// daemon log as it happens. The audit rows go out together when the evaluation
// ends, because writing one takes the server's lock and a database transaction
// per project, and no signal may wait for that.
type watchdogReport struct {
	deps      watchdogDeps
	mode      watchdogMode
	available int64
	trip      bool // the first event is preceded by one "trip"
	psi       *watchdogEvent
	events    []watchdogEvent
}

func (r *watchdogReport) add(event watchdogEvent) {
	if r.trip {
		r.trip = false
		r.add(watchdogEvent{Decision: "trip"})
	}
	if r.psi == nil {
		// Read once, and only here: after the first signals, never before them.
		r.psi = &watchdogEvent{}
		if avg, total, ok, _ := r.deps.readPressure(); ok {
			r.psi.PSIAvg10, r.psi.PSITotal = &avg, &total
		}
	}
	event.At, event.Mode, event.SelectMode, event.MemAvailable = r.deps.now(), r.mode, r.deps.selectMode, r.available
	event.PSIAvg10, event.PSITotal = r.psi.PSIAvg10, r.psi.PSITotal
	r.events = append(r.events, event)
	if r.deps.logf != nil {
		r.deps.logf("aira daemon: watchdog %s", event.logLine())
	}
}

// compare records, beside the choice that was acted on, what choosing by cgroup
// would have done with the same process table. This is the evidence for moving
// AIRA_DAEMON_WATCHDOG_SELECT_MODE to enforce.
func (r *watchdogReport) compare(acted, byCgroup watchdogChoice) {
	event := byCgroup.event()
	event.Decision = "choice"
	switch {
	case acted.none() && byCgroup.none():
		event.Outcome = "agree: no victim"
	case acted.none():
		event.Outcome = "only by-cgroup finds a victim"
	case byCgroup.none():
		event.Outcome = "only the existing choice finds a victim"
	case acted.victim.pid == byCgroup.victim.pid:
		event.Outcome = "agree"
	default:
		event.Outcome = "differ"
	}
	existing := "none"
	if !acted.none() {
		existing = describeWatchdogVictim(acted.event()) + fmt.Sprintf(" processes=%d", len(acted.targets))
	}
	event.Reason = fmt.Sprintf("existing: %s; by-cgroup processes=%d", existing, len(byCgroup.targets))
	r.add(event)
}

// audit outlives ctx: a daemon stopping during an action must still record the
// signals it delivered. Shutdown waits for the watchdog before the store closes.
func (r *watchdogReport) audit(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	for _, event := range r.events {
		emitCtx, cancel := context.WithTimeout(ctx, watchdogEmitTimeout)
		if err := r.deps.emitEvent(emitCtx, event); err != nil {
			log.Printf("aira daemon: watchdog audit: %v", err)
		}
		cancel()
	}
}

// logLine renders an event for the daemon log. A figure that was not established
// prints as "?", never as a zero.
func (e watchdogEvent) logLine() string {
	detail := strings.Trim(e.Outcome+"; "+e.Reason, "; ")
	if detail == "" {
		detail = "-"
	}
	psi, mem, victim := "?", "?", ""
	if e.PSIAvg10 != nil {
		psi = strconv.FormatFloat(*e.PSIAvg10, 'f', -1, 64)
	}
	if e.MemAvailable != 0 {
		mem = fmt.Sprintf("%.2fGiB", bytesToGiB(e.MemAvailable))
	}
	if e.PID != 0 {
		victim = " victim " + describeWatchdogVictim(e)
	}
	if len(e.Targets) > 0 {
		counts := map[string]int{}
		for _, target := range e.Targets {
			counts[target.Outcome]++
		}
		victim += " targets="
		for i, outcome := range []string{watchdogExited, watchdogKilled, watchdogSurvived, watchdogSkipped, watchdogUnresolved} {
			if i > 0 {
				victim += ","
			}
			victim += fmt.Sprintf("%s:%d", outcome, counts[outcome])
		}
		// Delivered signals: "exited" alone does not say that the watchdog did it.
		victim += fmt.Sprintf(" signals=term:%d,kill:%d", countWatchdogSignal(e.Targets, "TERM"), countWatchdogSignal(e.Targets, "KILL"))
	}
	return fmt.Sprintf("%s: %s mem_avail=%s psi_avg10=%s%s", e.Decision, detail, mem, psi, victim)
}

func describeWatchdogVictim(e watchdogEvent) string {
	return fmt.Sprintf("pid=%d comm=%s rss=%.2fGiB tree_rss=%.2fGiB cgroup=%s", e.PID, e.Comm, bytesToGiB(e.RSS), bytesToGiB(e.TreeRSS), e.Cgroup)
}

func bytesToGiB(bytes int64) float64 { return float64(bytes) / (1 << 30) }

func realWatchdogDeps(s *Server, selectMode watchdogSelectMode) watchdogDeps {
	mount, mountErr := runner.UnifiedCgroupMount()
	memTotal, _ := readMemTotal()
	daemonGroup, _, _ := watchdogCgroupForPID(os.Getpid(), mount, mountErr)
	return watchdogDeps{
		readPressure:       readHostPressureFull,
		readMemAvailable:   readMemAvailable,
		snapshotProcs:      func() (map[int]watchdogProc, error) { return snapshotWatchdogProcs(mount, mountErr) },
		pidfdOpen:          func(pid int) (int, error) { return unix.PidfdOpen(pid, 0) },
		pidfdSignal:        func(fd int, signal unix.Signal) error { return unix.PidfdSendSignal(fd, signal, nil, 0) },
		pidfdExited:        pidfdExited,
		closeFD:            unix.Close,
		startTime:          readProcStartTime,
		cgroupOf:           func(pid int) (watchdogCgroup, bool, string) { return watchdogCgroupForPID(pid, mount, mountErr) },
		confineSupervisor:  procIsConfineSupervisor,
		interlockOK:        realWatchdogInterlock,
		emitEvent:          s.emitWatchdogEvent,
		logf:               log.Printf,
		sleep:              watchdogSleep,
		now:                time.Now,
		watchdogThresholds: watchdogThresholdsFor(memTotal),
		selectMode:         selectMode,
		grace:              watchdogGrace,
		postKillSettle:     watchdogPostKillSettle,
		uid:                os.Geteuid(),
		daemonPID:          os.Getpid(),
		daemonCgroup:       daemonGroup.path,
	}
}

func watchdogSleep(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func snapshotWatchdogProcs(mount string, mountErr error) (map[int]watchdogProc, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	procs := make(map[int]watchdogProc)
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || !entry.IsDir() {
			continue
		}
		status, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "status"))
		if err != nil {
			continue
		}
		comm, ppid, uid, rss, ok := parseProcStatus(status)
		if !ok {
			continue
		}
		start, ok, _ := readProcStartTime(pid)
		if !ok {
			continue
		}
		// The ok flag is deliberately discarded: an unresolved cgroup must not
		// drop the process from the snapshot (it is still an ancestor others are
		// attributed through). Discarding it is safe ONLY because every not-ok
		// return path in watchdogCgroupForPID and classifyWatchdogCgroup leaves
		// `uncapped` at its zero value, so an unresolved cgroup can never satisfy
		// the Uncapped predicate. That invariant is load-bearing — a killer fails
		// closed — and is pinned by the classifier's own unevaluated tests.
		cgroup, _, _ := watchdogCgroupForPID(pid, mount, mountErr)
		procs[pid] = watchdogProc{pid: pid, ppid: ppid, comm: comm, rss: rss, startTime: start, cgroup: cgroup, uid: uid}
	}
	markConfineSupervisors(procs, commIsConfineSupervisor)
	return procs, nil
}

func parseProcStatus(data []byte) (comm string, ppid, uid int, rss int64, ok bool) {
	haveName, havePPID, haveUID, haveRSS := false, false, false, false
	for _, line := range strings.Split(string(data), "\n") {
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		switch key {
		case "Name":
			comm, haveName = strings.TrimSpace(value), true
		case "PPid":
			parsed, err := strconv.Atoi(strings.TrimSpace(value))
			if err == nil && parsed >= 0 {
				ppid, havePPID = parsed, true
			}
		case "Uid": // real, effective, saved, filesystem
			if fields := strings.Fields(value); len(fields) == 4 {
				parsed, err := strconv.Atoi(fields[0])
				if err == nil && parsed >= 0 {
					uid, haveUID = parsed, true
				}
			}
		case "VmRSS":
			fields := strings.Fields(value)
			if len(fields) == 2 && fields[1] == "kB" {
				parsed, err := strconv.ParseInt(fields[0], 10, 64)
				if err == nil && parsed >= 0 && parsed <= (1<<63-1)/1024 {
					rss, haveRSS = parsed*1024, true
				}
			}
		}
	}
	return comm, ppid, uid, rss, haveName && havePPID && haveUID && haveRSS
}

func readProcStartTime(pid int) (uint64, bool, string) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, "exited"
	}
	if err != nil {
		return 0, false, "read-error"
	}
	value, ok := parseProcStartTime(data)
	if !ok {
		return 0, false, "parse-error"
	}
	return value, true, ""
}

func parseProcStartTime(data []byte) (uint64, bool) {
	line := strings.TrimSpace(string(data))
	close := strings.LastIndexByte(line, ')')
	if close < 0 || close+1 >= len(line) {
		return 0, false
	}
	// Fields after comm begin at field 3 (state); starttime is field 22,
	// therefore index 19 in this suffix.
	fields := strings.Fields(line[close+1:])
	if len(fields) <= 19 {
		return 0, false
	}
	value, err := strconv.ParseUint(fields[19], 10, 64)
	return value, err == nil
}

func watchdogCgroupForPID(pid int, mount string, mountErr error) (watchdogCgroup, bool, string) {
	if mountErr != nil {
		return watchdogCgroup{}, false, "cgroup-mount-unavailable"
	}
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cgroup"))
	if errors.Is(err, os.ErrNotExist) {
		return watchdogCgroup{}, false, "exited"
	}
	if err != nil {
		return watchdogCgroup{}, false, "read-error"
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "0::") {
			continue
		}
		rel := strings.TrimSpace(strings.TrimPrefix(line, "0::"))
		if rel == "" || !strings.HasPrefix(rel, "/") {
			return watchdogCgroup{}, false, "parse-error"
		}
		return classifyWatchdogCgroup(mount, rel)
	}
	return watchdogCgroup{}, false, "unified-cgroup-absent"
}

// classifyWatchdogCgroup decides the one load-bearing safety fact about a
// cgroup relpath: whether it is UNCAPPED, i.e. has no finite `memory.max`
// anywhere in its ancestry up to the cgroup2 mount root. Capping is the only
// exemption. Bounded work — whatever slice or scope bounds it — cannot drive
// the host to OOM, so it is never this watchdog's victim; unbounded work is,
// whoever created the cgroup.
func classifyWatchdogCgroup(mount, rel string) (watchdogCgroup, bool, string) {
	path := filepath.Join(mount, strings.TrimPrefix(rel, "/"))
	_, finite, evaluated := effectiveWatchdogCapEvaluated(mount, path)
	if !evaluated {
		return watchdogCgroup{path: rel}, false, "memory-max-unevaluated"
	}
	return watchdogCgroup{path: rel, uncapped: !finite}, true, ""
}

func effectiveWatchdogCapEvaluated(mount, path string) (int64, bool, bool) {
	current, root := filepath.Clean(path), filepath.Clean(mount)
	if current != root && !strings.HasPrefix(current, root+string(filepath.Separator)) {
		return 0, false, false
	}
	var best int64
	found := false
	for {
		data, err := os.ReadFile(filepath.Join(current, "memory.max"))
		if err != nil {
			if !os.IsNotExist(err) {
				// A genuine read error (permission/IO) — cannot establish the
				// cap. For a KILLER, fail conservative: unevaluated, so the
				// process is never classified uncapped and never killed.
				return 0, false, false
			}
			// memory.max ABSENT at this level: the cgroup2 mount root NEVER has
			// a memory.max (kernel invariant), and a controllerless cgroup
			// likewise — "no cap here", so CONTINUE the ancestry walk. Aborting
			// on this ENOENT made the classifier inert on every real host
			// (build-review P1); confine's readConfineCap tolerates it too.
		} else if value := strings.TrimSpace(string(data)); value != "max" {
			parsed, perr := strconv.ParseInt(value, 10, 64)
			if perr != nil || parsed <= 0 {
				return 0, false, false
			}
			if !found || parsed < best {
				best, found = parsed, true
			}
		}
		if current == root {
			break
		}
		parent := filepath.Dir(current)
		if parent == current {
			return 0, false, false
		}
		current = parent
	}
	return best, found, true
}

// realWatchdogInterlock keeps two daemons (each state directory may have its own)
// from ending two victims for one shortage: a held lock degrades the action to
// observe. It is taken per action, and released when the tree is done.
func realWatchdogInterlock() (func(), bool, string) {
	runtimeDir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR"))
	if runtimeDir == "" {
		return nil, false, "XDG_RUNTIME_DIR unset"
	}
	return machineInterlock(runtimeDir)
}

func machineInterlock(runtimeDir string) (func(), bool, string) {
	lock, err := os.OpenFile(filepath.Join(runtimeDir, "aira-memory-watchdog.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, "lock open: " + err.Error()
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lock.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, false, "watchdog authority lock held"
		}
		return nil, false, "lock acquire: " + err.Error()
	}
	return func() {
		_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
		_ = lock.Close()
	}, true, ""
}

func (s *Server) emitWatchdogEvent(ctx context.Context, event watchdogEvent) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	byProject := s.readyProjectViewsForUse()
	if len(byProject) == 0 {
		log.Printf("aira daemon: watchdog audit unrouted: no ready scope: %s", payload)
		return nil
	}
	var errs []error
	for projectID, view := range byProject {
		func() {
			defer s.endProjectUse(projectID)
			if err := view.AppendWatchdogEvent(ctx, "watchdog."+event.Decision, string(payload)); err != nil {
				errs = append(errs, fmt.Errorf("project %s: %w", projectID, err))
			}
		}()
	}
	return errors.Join(errs...)
}
