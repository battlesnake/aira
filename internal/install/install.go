package install

import (
	"bufio"
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/runner"
	"aira/internal/store"

	"golang.org/x/sys/unix"
)

const (
	CodeUnavailable     = "E_INSTALL_UNAVAILABLE"
	CodeArgumentInvalid = "E_INSTALL_ARGUMENT_INVALID"
	CodeOvercommit      = "E_INSTALL_OVERCOMMIT"

	defaultSliceUnit  = "aira.slice"
	defaultAnchorUnit = "aira-slice-keepalive.service"
	defaultDaemonUnit = daemon.DefaultServiceUnit
	gibPerKiB         = int64(1024 * 1024)
	cgroupRoot        = "/sys/fs/cgroup"
	defaultEtcRoot    = "/etc"

	// The mode a freshly-installed daemon unit declares for the memory WATCHDOG
	// when the operator gives no flag AND no managed unit already declares one.
	// Observe: it measures and reports without killing anything.
	defaultWatchdogMode = "observe"
	// AIRA-177. The same, for the slice ceiling — and deliberately NOT the same
	// value. See resolveDaemonModes for why the two diverged.
	//
	// Each constant is named for the one subsystem it decides. A single shared
	// "daemon subsystem mode" asserted a property — every subsystem defaults to
	// this — that stopped being true the instant the two diverged, and would have
	// silently handed a default nobody chose to the next subsystem that grows an
	// install flag. AIRA_DAEMON_OOM_STEER_MODE has none: a runtime install leaves it
	// unset, so the daemon's own default, enforce, applies (oomSteerModeFromEnv says
	// why); only the CI shim, which has no cgroup scopes, sets it off.
	defaultSliceCeilingMode = "enforce"
	defaultWatchdogInterval = 2 * time.Second
	// AIRA-324. The pinned-job charge discount ships INSTALLED as observe: it
	// changes no admission decision (every job is booked at its reserve) and logs
	// what enforce would book. Enforce is an explicit operator decision, gated on
	// AIRA-323 data and a counterfactual replay (spec section 6), and nothing in
	// install selects it. The daemon's own env default stays off.
	defaultPinChargeMode   = "observe"
	defaultPinChargeFactor = "0.8"
	// AIRA-350. The small-job lane ships INSTALLED on, 8G for jobs booking at
	// most 1G (runner.SmallLaneInstallDefault). The daemon's own env default is
	// off, and a CI (ci-shim) install renders off (shimDaemonEnvironment).
	defaultSmallLane       = runner.SmallLaneInstallDefault
	defaultSmallLaneJobMax = runner.SmallLaneJobMaxInstallDefault

	// minimumCeilingGiB is the MemoryMax floor validateSize enforces. Named so
	// that --ci, which must refuse a snapshot it cannot express, refers to the
	// same number rather than restating it.
	minimumCeilingGiB = 4

	// The two values the `# aira-ceiling-source:` marker can carry, recorded in
	// the rendered slice unit so `--status` can say WHERE the number came from.
	// The marker is a systemd COMMENT: it records provenance and can never
	// influence what systemd or the kernel does with the cap (AIRA-120).
	ceilingSourceStatic = "static"
	ceilingSourceCI     = "ci-memavailable"
)

var (
	memorySizeRE              = regexp.MustCompile(`^[0-9]+G$`)
	installedMemoryMaxRE      = regexp.MustCompile(`(?m)^MemoryMax=(.*)$`)
	installedMemoryHighRE     = regexp.MustCompile(`(?m)^MemoryHigh=(.*)$`)
	inotifyMaxUserInstancesRE = regexp.MustCompile(`(?m)^fs\.inotify\.max_user_instances\s*=\s*([0-9]+)\s*$`)
	// AIRA-120. The ceiling-source marker in the managed slice unit, read back so
	// that an install which does NOT re-decide the cap (no --ci, no --memory-max —
	// the cap is preserved by computeMemoryLimits) preserves its PROVENANCE too.
	// Without that, a bare `aira install` on a CI box would keep the --ci number
	// while relabelling it "static", which is exactly the indistinguishable bare
	// number the ticket asks --status to stop printing.
	installedCeilingSourceRE = regexp.MustCompile(`(?m)^# aira-ceiling-source: (.*)$`)
	// A recorded marker is echoed into a freshly rendered unit, so it is
	// constrained to a conservative single-line character set. A hand-edited or
	// newer-vocabulary value is IGNORED (falls back to "static") rather than
	// propagated — the same rule resolveDaemonModes applies to an unrecognised
	// installed mode.
	ceilingSourceSafeRE = regexp.MustCompile(`^[A-Za-z0-9 :=+._-]{1,200}$`)
	// AIRA-106. Read an installed daemon unit's own settings back, so an OMITTED
	// option preserves them instead of resetting them — the MemoryMax precedent
	// above, applied to the two daemon subsystem modes and the watchdog interval.
	//
	// Deliberately NOT the MemoryMax regexes' shape. systemd accepts a quoted
	// assignment (`Environment="NAME=value"`) and gives a LATER assignment of the
	// same name precedence over an earlier one, so a first-match, unquoted-only
	// reader would mis-read a hand-edited managed unit — and mis-reading means
	// falling back to the ship default, i.e. silently resetting the operator's
	// mode, the exact failure this whole mechanism exists to prevent.
	// installedEnvironmentValue handles both; see it for why the quote handling is
	// deliberately narrow.
	installedWatchdogModeRE     = installedEnvironmentRE("AIRA_DAEMON_WATCHDOG_MODE")
	installedWatchdogIntervalRE = installedEnvironmentRE("AIRA_DAEMON_WATCHDOG_INTERVAL")
	installedSliceCeilingModeRE = installedEnvironmentRE("AIRA_DAEMON_SLICE_CEILING_MODE")
	installedPinChargeModeRE    = installedEnvironmentRE("AIRA_DAEMON_PIN_CHARGE_MODE")
	installedPinChargeFactorRE  = installedEnvironmentRE("AIRA_DAEMON_PIN_CHARGE_FACTOR")
	installedSmallLaneRE        = installedEnvironmentRE("AIRA_DAEMON_SMALL_LANE")
	installedSmallLaneJobMaxRE  = installedEnvironmentRE("AIRA_DAEMON_SMALL_LANE_JOB_MAX")
)

const procInotifyMaxUserInstances = "/proc/sys/fs/inotify/max_user_instances"

func installedEnvironmentRE(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^Environment="?` + regexp.QuoteMeta(name) + `=([^"\n]*)"?\s*$`)
}

// installedEnvironmentValue returns the EFFECTIVE value of one Environment=
// assignment in a rendered unit: the LAST one wins, matching systemd. It handles
// only the single-assignment-per-line forms AIRA itself renders plus the quoted
// variant systemd accepts; a multi-assignment line or a `Environment=` reset is
// not parsed and reads as absent, which falls back to the ship default rather
// than to a wrong value.
//
// AIRA-177: "the ship default" is no longer uniformly the conservative answer.
// For the WATCHDOG it still is. For the SLICE CEILING the ship default is now
// `enforce`, so an unparseable line resolves to the ACTIVE mode; that is a
// decision recorded at resolveDaemonModes, and it is bounded there to a longer
// admission wait rather than any refusal. Callers must not read this comment as
// a guarantee of conservatism for both.
func installedEnvironmentValue(content string, expression *regexp.Regexp) string {
	matches := expression.FindAllStringSubmatch(content, -1)
	if len(matches) == 0 {
		return ""
	}
	return strings.TrimSpace(matches[len(matches)-1][1])
}

//go:embed assets
var assets embed.FS

type installOpts struct {
	memoryMax        string
	memoryHigh       string
	allowOvercommit  bool
	dryRun           bool
	status           bool
	watchdog         string
	watchdogInterval time.Duration
	sliceCeiling     string
	// AIRA-324. pinCharge is --pin-charge off|observe|enforce and pinChargeFactor
	// --pin-charge-factor (a decimal such as 0.8). "" means NOT GIVEN: keep what the
	// installed unit declares (the AIRA-106 rule), else the ship default.
	pinCharge       string
	pinChargeFactor string
	// AIRA-350. smallLane is --small-lane SIZE|off and smallLaneJobMax
	// --small-lane-job-max SIZE; "" means NOT GIVEN, on the pin-charge rule.
	smallLane       string
	smallLaneJobMax string

	// AIRA-120. --ci: size the slice's STATIC ceiling to MemAvailable as measured
	// once, right now, with ZERO headroom subtracted, for a box dedicated entirely
	// to AIRA-confined jobs. It is not a second ceiling mechanism and not a
	// dynamic one: resolveCIMemoryMax turns the snapshot into the very same `<N>G`
	// string an operator could have typed after --memory-max, and everything
	// downstream of that assignment is the existing static path unchanged. The two
	// flags are mutually exclusive (parseInstallArgs), so `ci` set means memoryMax
	// was NOT given by the operator.
	ci bool
	// ciBytes/ciAt are the snapshot itself, filled in by resolveCIMemoryMax and
	// carried only so the provenance marker and the operator-facing report can
	// state the measured value and when it was measured.
	ciBytes int64
	ciAt    time.Time

	// AIRA-121. ciValue is the OPTIONAL value on --ci: "" for the bare flag
	// (AIRA-120's unchanged meaning), "shim" to force the container shim, "auto"
	// to opt in to host-dependence. `ci` above stays the bare-flag boolean so
	// every AIRA-120 code path is untouched; resolveInstallMode is the one place
	// that reads ciValue.
	ciValue string
	// resolvedBy is how the mode was decided, carried onto the durable record so
	// `--status` can say WHY this box is in the mode it is in.
	resolvedBy string
	// stage is "" (build then start, i.e. today's behaviour), "build" (place
	// bytes only -- safe inside a `docker build` RUN layer: no network, no
	// systemd, no daemon contact, no /etc write, no linger) or "start".
	stage string
	// AIRA-283. cpuSlotsPerCore is --cpu-slots-per-core: the ratio R recorded in
	// the install-mode record (the daemon's CPU ceiling is R x NumCPU). Zero means
	// NOT GIVEN, which keeps whatever the existing record holds.
	cpuSlotsPerCore int
	// AIRA-284. claudeUsageMod is --claude-usage-mod: "" (not given: an installed
	// mod is left exactly as it is), claudeModOn (bare flag: install it) or
	// claudeModOff (=off: remove the files aira wrote).
	claudeUsageMod string
	// boardHooks is --board-hooks: "" (not given: preserve existing hooks),
	// boardHooksAuto (bare flag: auto-detect harnesses), boardHooksAll (=all),
	// boardHooksOff (=off: remove AIRA-managed hooks), or a normalized
	// comma-separated harness subset (claude,agy,codex,opencode).
	boardHooks string
	// boardWake is --board-wake: "", "on" or "off". It stands alone: it tells the
	// daemon and installs nothing.
	boardWake string
	// registerProject records a project root in $XDG_CONFIG_HOME/aira/installs.json.
	registerProject string
}

// AIRA-106. An ABSENT daemon-mode option is now the ZERO VALUE all the way from
// argv to the render, and means "keep whatever is installed" rather than "reset
// to the default" (resolveDaemonModes). It used to be defaulted at parse time,
// which produced a real, live defect: `aira install` with no --watchdog rewrote
// the unit with "observe", so any unrelated re-install silently reverted an
// operator's `enforce`. Measured on the development box while writing this: the
// project record says the watchdog was flipped to enforce on 2026-08-25, and the
// installed unit reads `observe` today with no drop-in overriding it.
//
// MemoryMax never had this problem because computeMemoryLimits reads the
// installed value back (parseInstalledValue); the mode options did not.
//
// The zero value must survive THREE hops or the fix is cosmetic: parseInstallArgs
// must not pre-fill it, runInstall/runUserInstall must not pre-fill it before the
// unit is read, and reexecRequestFor must not forward a flag that was not given —
// otherwise `sudo aira install`, the path install itself recommends, re-execs
// with an explicit flag and the preservation can never fire.
func (o installOpts) watchdogGiven() bool         { return o.watchdog != "" }
func (o installOpts) watchdogIntervalGiven() bool { return o.watchdogInterval != 0 }
func (o installOpts) sliceCeilingGiven() bool     { return o.sliceCeiling != "" }
func (o installOpts) pinChargeGiven() bool        { return o.pinCharge != "" }
func (o installOpts) pinChargeFactorGiven() bool  { return o.pinChargeFactor != "" }
func (o installOpts) smallLaneGiven() bool        { return o.smallLane != "" }
func (o installOpts) smallLaneJobMaxGiven() bool  { return o.smallLaneJobMax != "" }

type installTarget struct {
	uid      int
	gid      int
	groups   []uint32
	home     string
	username string
}

type reexecRequest struct {
	path       string
	args       []string
	env        []string
	credential *syscall.Credential
}

// installDeps is intentionally exhaustive: install-time identity, process,
// filesystem, descriptor, clock, and output effects all cross this seam.
type installDeps struct {
	geteuid    func() int
	getenv     func(string) string
	lookupUser func(string) (*user.User, error)
	lookupUID  func(string) (*user.User, error)
	groupIDs   func(*user.User) ([]string, error)
	executable func() (string, error)
	abs        func(string) (string, error)
	getpid     func() int
	now        func() time.Time
	run        func([]string, []byte) ([]byte, error)
	reexec     func(reexecRequest) error
	stat       func(string) (os.FileInfo, error)
	// lookPath establishes whether an EXECUTABLE EXISTS, before it is run
	// (AIRA-121 gate condition C7). It is a separate seam from `run` because the
	// probe wraps every command in `timeout 10s`, which converts a missing
	// systemctl into `timeout` exiting 127 and, in a distroless image, hides
	// itself as well -- neither of which is distinguishable from a systemd that
	// answered badly.
	lookPath func(string) (string, error)
	// spawnShimDaemon starts the ci-shim/direct-cgroup daemon detached. A seam
	// so a test can observe the launch without one.
	spawnShimDaemon func(shimDaemonSpec) error
	lstat           func(string) (os.FileInfo, error)
	readFile        func(string) ([]byte, error)
	accessWritable  func(string) error
	// sameFileContent reports whether two files hold the same bytes (AIRA-203):
	// the running daemon's /proc/<pid>/exe against the installed binary.
	sameFileContent func(a, b string) (bool, error)
	writeFile       func(string, []byte, os.FileMode) error
	mkdirAll        func(string, os.FileMode) error
	mkdirTemp       func(string, string) (string, error)
	remove          func(string) error
	rename          func(string, string) error
	openat          func(int, string, int, uint32) (int, error)
	fstat           func(int, *unix.Stat_t) error
	close           func(int) error
	readFD          func(int) ([]byte, error)
	writeFD         func(int, []byte) error
	fsync           func(int) error
	fchmod          func(int, uint32) error
	renameat        func(int, string, int, string) error
	unlinkat        func(int, string, int) error
	flock           func(int, int) error
	logf            func(string, ...any)
	daemonPaths     func() (daemon.Paths, error)
	daemonStatus    func(daemon.Paths) daemon.StatusInfo
	daemonStop      func(daemon.Paths) error
	verbUse         func(daemon.Paths, int) (store.VerbUseReport, error)
	boardWake       func(paths daemon.Paths, off bool) error
	boardAgents     func(daemon.Paths) (domain.ListAgentsResult, error)
	sleep           func(time.Duration)
	// readMemAvailable is THE MemAvailable reader (daemon.ReadMemAvailable, the
	// same one the watchdog and the AIRA-103/106 effective ceiling use), crossing
	// the seam so --ci's snapshot can be injected in tests instead of depending on
	// the real state of the machine running them.
	readMemAvailable func() (int64, bool, string)

	sliceUnit  string
	anchorUnit string
	daemonUnit string
	// daemonRuntimeDir is test-only: production inherits XDG_RUNTIME_DIR from
	// the user manager; real-systemd tests bake an isolated runtime explicitly.
	daemonRuntimeDir string
	cgroupRoot       string
	etcRoot          string
}

func realInstallDeps() installDeps {
	return installDeps{
		geteuid:    os.Geteuid,
		getenv:     os.Getenv,
		lookupUser: user.Lookup,
		lookupUID:  user.LookupId,
		groupIDs:   func(u *user.User) ([]string, error) { return u.GroupIds() },
		executable: os.Executable,
		abs:        filepath.Abs,
		getpid:     os.Getpid,
		now:        time.Now,
		run: func(argv []string, stdin []byte) ([]byte, error) {
			if len(argv) == 0 {
				return nil, errors.New("empty command")
			}
			cmd := exec.Command(argv[0], argv[1:]...)
			if stdin != nil {
				cmd.Stdin = bytes.NewReader(stdin)
			}
			cmd.Stderr = os.Stderr
			return cmd.Output()
		},
		reexec: func(request reexecRequest) error {
			if request.path == "" || request.credential == nil {
				return errors.New("invalid re-exec request")
			}
			cmd := exec.Command(request.path, request.args...)
			cmd.Env = append([]string(nil), request.env...)
			cmd.Stdin = os.Stdin
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: request.credential}
			// ExtraFiles is deliberately nil: only stdin/stdout/stderr cross the
			// privilege boundary; os/exec closes all other descriptors.
			return cmd.Run()
		},
		stat: os.Stat, lstat: os.Lstat, readFile: os.ReadFile, accessWritable: func(path string) error { return unix.Access(path, unix.W_OK) },
		sameFileContent: defaultSameFileContent, writeFile: os.WriteFile,
		lookPath: exec.LookPath, spawnShimDaemon: spawnShimDaemonProcess,
		mkdirAll: os.MkdirAll, mkdirTemp: os.MkdirTemp, remove: os.Remove, rename: os.Rename,
		openat: unix.Openat, fstat: unix.Fstat, close: unix.Close,
		readFD: func(fd int) ([]byte, error) {
			var out []byte
			buf := make([]byte, 4096)
			for {
				n, err := unix.Read(fd, buf)
				if n > 0 {
					out = append(out, buf[:n]...)
				}
				if err != nil {
					return nil, err
				}
				if n == 0 {
					return out, nil
				}
			}
		},
		writeFD: func(fd int, data []byte) error {
			for len(data) > 0 {
				n, err := unix.Write(fd, data)
				if err != nil {
					return err
				}
				if n == 0 {
					return io.ErrShortWrite
				}
				data = data[n:]
			}
			return nil
		},
		fsync: unix.Fsync, fchmod: unix.Fchmod, renameat: unix.Renameat,
		unlinkat: unix.Unlinkat, flock: unix.Flock,
		logf:        func(format string, args ...any) { fmt.Printf(format+"\n", args...) },
		daemonPaths: daemon.PathsFromEnv, daemonStatus: daemon.Status, daemonStop: daemon.Stop, sleep: time.Sleep,
		verbUse:          daemon.FetchVerbUse,
		boardWake:        daemon.SetBoardWake,
		boardAgents:      daemon.FetchBoardAgents,
		readMemAvailable: daemon.ReadMemAvailable,
		sliceUnit:        defaultSliceUnit, anchorUnit: defaultAnchorUnit, daemonUnit: defaultDaemonUnit,
		cgroupRoot: cgroupRoot, etcRoot: defaultEtcRoot,
	}
}

// Run is the standalone CLI face. It performs no project discovery and does
// not contact the AIRA daemon.
func Run(args []string, stdout io.Writer) error {
	opts, err := parseInstallArgs(args)
	if err != nil {
		return err
	}
	d := realInstallDeps()
	d.logf = func(format string, values ...any) { _, _ = fmt.Fprintf(stdout, format+"\n", values...) }
	if opts.status {
		return runStatus(d)
	}
	if opts.registerProject != "" {
		return runRegisterProject(d, opts)
	}
	if opts.boardWake != "" {
		return runBoardWake(d, opts.boardWake)
	}
	return runInstall(d, opts)
}

// RunSliceAnchor blocks until systemd asks the mandatory delegation anchor to
// stop. It deliberately owns no work beyond remaining a memory-accounted member.
func RunSliceAnchor() int {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	<-signals
	signal.Stop(signals)
	return 0
}

func parseInstallArgs(args []string) (installOpts, error) {
	// AIRA-106: no pre-filled defaults. An option not given stays the zero value
	// all the way to resolveDaemonModes, which is what makes "absent means keep
	// what is installed" possible at all.
	opts := installOpts{}
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, value, hasValue := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		if !strings.HasPrefix(arg, "--") || name == "" {
			return opts, argumentInvalid(fmt.Sprintf("unexpected argument %q", arg))
		}
		if seen[name] {
			return opts, argumentInvalid(fmt.Sprintf("option --%s may occur once", name))
		}
		seen[name] = true
		switch name {
		case "claude-usage-mod":
			// AIRA-284. Bare installs the mod; the only value is =off.
			switch {
			case !hasValue:
				opts.claudeUsageMod = claudeModOn
			case value == "off":
				opts.claudeUsageMod = claudeModOff
			default:
				return opts, argumentInvalid("--claude-usage-mod takes no value, or =off to remove the mod")
			}
		case "board-hooks":
			if !hasValue {
				opts.boardHooks = boardHooksAuto
			} else {
				parsed, parseErr := parseBoardHooksValue(value)
				if parseErr != nil {
					return opts, parseErr
				}
				opts.boardHooks = parsed
			}
		case "board-wake":
			if value != "on" && value != "off" {
				return opts, argumentInvalid("--board-wake takes =on or =off")
			}
			if len(args) > 1 {
				return opts, argumentInvalid("--board-wake is given alone: it tells the running daemon and installs nothing")
			}
			opts.boardWake = value
		case "allow-overcommit", "dry-run", "status":
			if hasValue {
				return opts, argumentInvalid(fmt.Sprintf("option --%s does not take a value", name))
			}
			switch name {
			case "allow-overcommit":
				opts.allowOvercommit = true
			case "dry-run":
				opts.dryRun = true
			case "status":
				opts.status = true
			}
		case "ci":
			// AIRA-121. --ci now takes an OPTIONAL value. Bare --ci keeps
			// AIRA-120's exact meaning (a real install sized from a MemAvailable
			// snapshot); the value is what selects the container shim, and it is
			// attached with `=` only -- `--ci shim` would be indistinguishable
			// from a bare --ci followed by a positional, which this parser does
			// not accept.
			opts.ci = !hasValue
			opts.ciValue = value
			if hasValue && value != "shim" && value != "direct" && value != "auto" {
				return opts, argumentInvalid("--ci must be given bare, or as --ci=shim, --ci=direct, or --ci=auto")
			}
		case "stage":
			// AIRA-121 requirement 9. Absent means build-then-start, i.e.
			// byte-for-byte today's behaviour, so no existing caller changes.
			if !hasValue {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "--") {
					return opts, argumentInvalid("option --stage requires a value")
				}
				i++
				value = args[i]
			}
			if value != installStageBuild && value != installStageStart {
				return opts, argumentInvalid("--stage must be build or start")
			}
			opts.stage = value
		case "memory-max", "memory-high", "watchdog", "watchdog-interval", "slice-ceiling", "cpu-slots-per-core", "pin-charge", "pin-charge-factor", "small-lane", "small-lane-job-max", "register-project":
			if !hasValue {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "--") {
					return opts, argumentInvalid(fmt.Sprintf("option --%s requires a value", name))
				}
				i++
				value = args[i]
			}
			// strings.TrimSpace: a whitespace-only value is no value. Several
			// parsers below trim, so " " would otherwise read as "not given".
			if strings.TrimSpace(value) == "" {
				return opts, argumentInvalid(fmt.Sprintf("option --%s requires a value", name))
			}
			switch name {
			case "pin-charge":
				if !validDaemonMode(value) {
					return opts, argumentInvalid("--pin-charge must be off, observe, or enforce")
				}
				opts.pinCharge = value
			case "pin-charge-factor":
				if _, ok := runner.ParsePinChargeFactor(value); !ok {
					return opts, argumentInvalid(fmt.Sprintf("--pin-charge-factor must be a decimal from 0.5 to 1 with at most two places, such as 0.8, got %q", value))
				}
				opts.pinChargeFactor = strings.TrimSpace(value)
			case "small-lane":
				// AIRA-350. The pair is checked together once both are resolved
				// (resolveDaemonModes); here, the value alone must be a lane.
				if _, _, problem := runner.ParseSmallLane(value, runner.SmallLaneJobMaxMinBytesText); problem != "" {
					return opts, argumentInvalid(fmt.Sprintf("--small-lane must be off or a size such as 8G, got %q", value))
				}
				opts.smallLane = strings.TrimSpace(value)
			case "small-lane-job-max":
				if _, _, problem := runner.ParseSmallLane(runner.SmallLaneMaxBytesText, value); problem != "" {
					return opts, argumentInvalid(fmt.Sprintf("--small-lane-job-max must be a size of at least 1M such as 1G, got %q", value))
				}
				opts.smallLaneJobMax = strings.TrimSpace(value)
			case "cpu-slots-per-core":
				// AIRA-283. R < 1 would make every CPU request E_ADMIT_TOO_LARGE
				// (invariant 3); 64 keeps R x NumCPU far below 2^31.
				ratio, parseErr := strconv.Atoi(value)
				if parseErr != nil || ratio < runner.MinCPUSlotsPerCore || ratio > runner.MaxCPUSlotsPerCore {
					return opts, argumentInvalid(fmt.Sprintf(
						"--cpu-slots-per-core must be a whole number from %d to %d (CPU admission slots per core; the daemon's CPU ceiling is R x NumCPU, default %d), got %q",
						runner.MinCPUSlotsPerCore, runner.MaxCPUSlotsPerCore, runner.DefaultCPUSlotsPerCore, value))
				}
				opts.cpuSlotsPerCore = ratio
			case "memory-max":
				opts.memoryMax = value
			case "memory-high":
				opts.memoryHigh = value
			case "watchdog":
				if !validDaemonMode(value) {
					return opts, argumentInvalid("--watchdog must be off, observe, or enforce")
				}
				opts.watchdog = value
			case "slice-ceiling":
				if !validDaemonMode(value) {
					return opts, argumentInvalid("--slice-ceiling must be off, observe, or enforce")
				}
				opts.sliceCeiling = value
			case "register-project":
				opts.registerProject = strings.TrimSpace(value)
			default:
				interval, parseErr := time.ParseDuration(value)
				if parseErr != nil || interval < time.Second || interval >= 30*time.Second {
					return opts, argumentInvalid("--watchdog-interval must be a Go duration in [1s,30s)")
				}
				opts.watchdogInterval = interval
			}
		default:
			return opts, argumentInvalid(fmt.Sprintf("unknown option --%s", name))
		}
	}
	// AIRA-120. --ci and --memory-max both DECIDE the static ceiling, so one of
	// them would have to silently win. Refuse instead: on a CI box the difference
	// between "everything free right now" and a number someone typed is the whole
	// point of the flag, and quietly discarding either one is the kind of
	// indistinguishable outcome this ticket exists to remove.
	if opts.ci && opts.memoryMax != "" {
		return opts, argumentInvalid("--ci and --memory-max are mutually exclusive: --ci sizes MemoryMax from a MemAvailable snapshot, so an explicit MemoryMax cannot also apply")
	}
	// AIRA-121 gate condition C8. --ci=shim ACCEPTS --memory-max, as the DECLARED
	// ledger budget. That is not a second meaning for the flag: on the real path
	// the slice's MemoryMax is precisely the admission ceiling the daemon reads,
	// so "the ledger ceiling" is the same meaning in both modes. A declared budget
	// is required in practice, because the MemTotal fallback over-books whenever a
	// node runs more than one container without a per-container memory.max.
	//
	// --ci=auto with --memory-max IS refused: auto may resolve to the real path,
	// where --memory-max and the MemAvailable snapshot genuinely conflict, and
	// which of the two applied would then depend on the host.
	if opts.ciValue == "auto" && opts.memoryMax != "" {
		return opts, argumentInvalid("--ci=auto and --memory-max are mutually exclusive: --ci=auto may resolve to the real-slice install, where --memory-max conflicts with the MemAvailable snapshot; use --ci=shim to declare a ledger budget explicitly")
	}
	if opts.status && (opts.memoryMax != "" || opts.memoryHigh != "" || opts.allowOvercommit || opts.dryRun || opts.ci ||
		opts.ciValue != "" || opts.stage != "" || opts.registerProject != "" ||
		seen["watchdog"] || seen["watchdog-interval"] || seen["slice-ceiling"] || seen["cpu-slots-per-core"] || seen["claude-usage-mod"] || seen["board-hooks"] ||
		seen["pin-charge"] || seen["pin-charge-factor"] || seen["small-lane"] || seen["small-lane-job-max"]) {
		return opts, argumentInvalid("--status cannot be combined with mutation options")
	}
	if opts.registerProject != "" && (opts.memoryMax != "" || opts.memoryHigh != "" || opts.allowOvercommit || opts.ci ||
		opts.ciValue != "" || opts.stage != "" ||
		seen["watchdog"] || seen["watchdog-interval"] || seen["slice-ceiling"] || seen["cpu-slots-per-core"] || seen["claude-usage-mod"] || seen["board-hooks"] ||
		seen["pin-charge"] || seen["pin-charge-factor"] || seen["small-lane"] || seen["small-lane-job-max"]) {
		return opts, argumentInvalid("--register-project cannot be combined with slice or daemon install options (only --dry-run is permitted)")
	}
	// AIRA-283 (E8). The start stage never rewrites the install-mode record, so a
	// ratio given there would be silently ignored: refuse it rather than lie.
	if opts.stage == installStageStart && seen["cpu-slots-per-core"] {
		return opts, argumentInvalid("--cpu-slots-per-core cannot be combined with --stage=start: the start stage does not rewrite the install record; pass it at --stage=build (or with no --stage)")
	}
	// AIRA-284. The start stage installs nothing a mod could ride on, so the flag
	// there would be silently ignored: refuse it rather than lie.
	if opts.stage == installStageStart && seen["claude-usage-mod"] {
		return opts, argumentInvalid("--claude-usage-mod cannot be combined with --stage=start: the start stage installs no files; pass it at --stage=build (or with no --stage)")
	}
	if opts.stage == installStageStart && seen["board-hooks"] {
		return opts, argumentInvalid("--board-hooks cannot be combined with --stage=start: the start stage installs no files; pass it at --stage=build (or with no --stage)")
	}
	return opts, nil
}

func validDaemonMode(value string) bool {
	return value == "off" || value == "observe" || value == "enforce"
}

// reportDaemonMode prints one daemon subsystem's mode, preferring the LIVE
// process environment and falling back to what the unit file declares — marked
// as declared, because a unit edited since the daemon started declares something
// the running process is not doing. Neither available reports UNEVALUATED, never
// a mode, and the two ways of being unevaluated are distinguished: a systemctl
// failure is not the same fact as a unit that simply does not declare the
// variable (an older managed unit, in which the daemon takes its own default).
func reportDaemonMode(d installDeps, label, variable, liveEnvironment string, liveErr error, unitContent string) {
	mode := ""
	if liveErr == nil {
		for _, field := range strings.Fields(liveEnvironment) {
			if strings.HasPrefix(field, variable+"=") {
				mode = strings.TrimPrefix(field, variable+"=")
			}
		}
	}
	if mode == "" {
		for _, line := range strings.Split(unitContent, "\n") {
			if strings.HasPrefix(line, "Environment="+variable+"=") {
				mode = strings.TrimPrefix(line, "Environment="+variable+"=") + " (declared; live unevaluated)"
			}
		}
	}
	switch {
	case mode != "":
		d.logf("%s: %s", label, mode)
	case liveErr != nil:
		d.logf("%s: unevaluated (%v)", label, liveErr)
	default:
		d.logf("%s: unevaluated (%s is not set by the unit or the live process)", label, variable)
	}
}

// resolveDaemonModes decides the daemon subsystem settings the unit will be
// rendered with: an EXPLICIT flag wins; otherwise the value already declared in
// the installed unit is preserved; otherwise the ship default.
//
// The preservation half is the fix for a live defect (see installOpts): before
// it, every `aira install` that omitted --watchdog rewrote the mode to
// "observe", so an unrelated deploy silently reverted an operator's `enforce`.
// An installed value that is not a recognised mode is IGNORED rather than
// propagated or refused — a hand-edited or newer-vocabulary unit must not be
// able to make a later install fail.
//
// AIRA-177: that fall-through no longer lands on a conservative answer for BOTH
// subsystems. This function takes the installed unit's CONTENT, never its
// presence, and installedEnvironmentValue returns "" — indistinguishable from
// "no unit at all" — for an absent line, an unrecognised value, and a
// multi-assignment or reset Environment= line. All of those now resolve the
// slice ceiling to the ACTIVE mode, defaultSliceCeilingMode. That is a decision,
// not an oversight: the throttle is applied only where it can make a job WAIT
// (admit.go's capacity gate and the aggregate bound), never at the terminal
// E_ADMIT_TOO_LARGE or scope-sizing sites, so the worst outcome it can produce
// is a longer wait on an already fair, bounded, visible queue. A unit that
// declares no readable preference states none, and `--slice-ceiling observe|off`
// is a durable one-command opt-out. The WATCHDOG's fall-through is still the
// conservative one, which is why the two constants are separate.
func resolveDaemonModes(opts installOpts, installedDaemonUnit string) (installOpts, error) {
	if !opts.watchdogGiven() {
		if mode := installedEnvironmentValue(installedDaemonUnit, installedWatchdogModeRE); validDaemonMode(mode) {
			opts.watchdog = mode
		}
	}
	if !opts.sliceCeilingGiven() {
		if mode := installedEnvironmentValue(installedDaemonUnit, installedSliceCeilingModeRE); validDaemonMode(mode) {
			opts.sliceCeiling = mode
		}
	}
	if !opts.pinChargeGiven() {
		if mode := installedEnvironmentValue(installedDaemonUnit, installedPinChargeModeRE); validDaemonMode(mode) {
			opts.pinCharge = mode
		}
	}
	if !opts.pinChargeFactorGiven() {
		if value := installedEnvironmentValue(installedDaemonUnit, installedPinChargeFactorRE); value != "" {
			if _, ok := runner.ParsePinChargeFactor(value); ok {
				opts.pinChargeFactor = value
			}
		}
	}
	// AIRA-350. An installed lane value that is invalid alone is ignored, never
	// propagated (the rule above); a pair that is invalid only together is
	// handled after the defaults below. A CI install (--ci in any form) does not
	// inherit the lane: the owner's lane is default mode only, so CI renders
	// `off`, whatever --small-lane says (spec §2.5).
	laneGiven, jobMaxGiven := opts.smallLaneGiven(), opts.smallLaneJobMaxGiven()
	ciInstall := opts.ci || opts.ciValue != ""
	if !laneGiven && !ciInstall {
		if value := installedEnvironmentValue(installedDaemonUnit, installedSmallLaneRE); value != "" {
			if _, _, problem := runner.ParseSmallLane(value, runner.SmallLaneJobMaxMinBytesText); problem == "" {
				opts.smallLane = value
			}
		}
	}
	if !jobMaxGiven {
		if value := installedEnvironmentValue(installedDaemonUnit, installedSmallLaneJobMaxRE); value != "" {
			if _, _, problem := runner.ParseSmallLane(runner.SmallLaneMaxBytesText, value); problem == "" {
				opts.smallLaneJobMax = value
			}
		}
	}
	if !opts.watchdogIntervalGiven() {
		if value := installedEnvironmentValue(installedDaemonUnit, installedWatchdogIntervalRE); value != "" {
			if interval, err := time.ParseDuration(value); err == nil && interval >= time.Second && interval < 30*time.Second {
				opts.watchdogInterval = interval
			}
		}
	}
	// Ship defaults, reached only when the option was not given AND no managed
	// unit declares a usable value.
	if !opts.watchdogGiven() {
		opts.watchdog = defaultWatchdogMode
	}
	// AIRA-106 shipped the slice ceiling INSTALLED as observe, mirroring the
	// watchdog's own rollout: "observe applies nothing to admission (it samples,
	// publishes and reports the ceiling it WOULD apply), so this is the honest
	// flip out of dormancy AIRA-106 asks for, while `enforce` -- a real capacity
	// reduction on this box -- stays an explicit operator decision." That
	// reasoning is recorded here because it was a deliberate choice, and AIRA-106
	// explicitly left "how long to run in observe before flipping, and who
	// decides" open for the owner.
	//
	// AIRA-177 REVERSES it, on the owner's answer to exactly that question
	// (2026-09-08): "slice ceiling should be enforced by default (and admission
	// gated on available capacity), otherwise what's the point of it?" The
	// evidence was measured, not hypothetical: live confine scope caps summing to
	// ~81.6 GiB against 78 GiB of RAM while the throttle that would have reduced
	// the effective admission ceiling sat in observe, computing the number and
	// applying nothing. An admission gate that does not gate admission by default
	// is diagnostics, not protection.
	//
	// What did NOT change: the WATCHDOG's default above (it kills; enforce there
	// is a different kind of decision), and the DAEMON's own env default, which
	// stays `off` -- so a daemon started outside the installed unit, and every
	// test, is unchanged.
	if !opts.sliceCeilingGiven() {
		opts.sliceCeiling = defaultSliceCeilingMode
	}
	if !opts.watchdogIntervalGiven() {
		opts.watchdogInterval = defaultWatchdogInterval
	}
	// AIRA-324: observe unless an operator chose otherwise (an unreadable or
	// unrecognised installed line falls back here too: observe changes no
	// admission decision, so it is the conservative answer).
	if !opts.pinChargeGiven() {
		opts.pinCharge = defaultPinChargeMode
	}
	if !opts.pinChargeFactorGiven() {
		opts.pinChargeFactor = defaultPinChargeFactor
	}
	if !validDaemonMode(opts.pinCharge) {
		return opts, errors.New("pin charge mode must be off, observe, or enforce")
	}
	if _, ok := runner.ParsePinChargeFactor(opts.pinChargeFactor); !ok {
		return opts, errors.New("pin charge factor must be a decimal from 0.5 to 1 with at most two places")
	}
	// AIRA-350: on (8G, 1G) unless an operator chose otherwise; always off for
	// CI, a typed --small-lane included (spec §2.5: "CI renders off").
	if !opts.smallLaneGiven() {
		opts.smallLane = defaultSmallLane
	}
	if ciInstall {
		opts.smallLane = runner.SmallLaneOff
	}
	if !opts.smallLaneJobMaxGiven() {
		opts.smallLaneJobMax = defaultSmallLaneJobMax
	}
	// A pair that is invalid only together (a job maximum above the lane). With
	// no lane flag typed it can only come from the installed unit, so both fall
	// back to the defaults: a flagless re-install never fails on what an earlier
	// install left behind. With either flag typed it is refused, never repaired:
	// repairing would silently change the value the operator did not type.
	if _, _, problem := runner.ParseSmallLane(opts.smallLane, opts.smallLaneJobMax); problem != "" && !laneGiven && !jobMaxGiven {
		opts.smallLane, opts.smallLaneJobMax = defaultSmallLane, defaultSmallLaneJobMax
	}
	if _, _, problem := runner.ParseSmallLane(opts.smallLane, opts.smallLaneJobMax); problem != "" {
		return opts, fmt.Errorf("small-job lane %s with a job maximum of %s: the job maximum must not exceed the lane (an omitted --small-lane or --small-lane-job-max keeps the installed value; give both)", opts.smallLane, opts.smallLaneJobMax)
	}
	if !validDaemonMode(opts.watchdog) {
		return opts, errors.New("watchdog mode must be off, observe, or enforce")
	}
	if !validDaemonMode(opts.sliceCeiling) {
		return opts, errors.New("slice ceiling mode must be off, observe, or enforce")
	}
	return opts, nil
}

const sudoIdentityHint = "run 'sudo aira install' from an active login session as a non-root account; " +
	"in a container or on a host without systemd, run 'aira install --ci=direct' (with delegated cgroup v2) or 'aira install --ci=shim' instead " +
	"(or --ci=auto, which probes and chooses)"

func runRootInstall(d installDeps, opts installOpts) error {
	target, err := validateSudoIdentity(d)
	if err != nil {
		return err
	}
	runtimeDir := filepath.Join("/run/user", strconv.Itoa(target.uid))
	runtimeInfo, err := d.stat(runtimeDir)
	if err != nil {
		return unavailable(fmt.Errorf("no active login session for %s (%s): %w; %s", target.username, runtimeDir, err, sudoIdentityHint))
	}
	if !runtimeInfo.IsDir() {
		return unavailable(fmt.Errorf("active session path %s is not a directory; %s", runtimeDir, sudoIdentityHint))
	}
	if owner, ok := fileOwner(runtimeInfo); !ok || owner != target.uid {
		return unavailable(fmt.Errorf("active session path %s is not owned by uid %d; %s", runtimeDir, target.uid, sudoIdentityHint))
	}

	executable, err := d.executable()
	if err != nil {
		return unavailable(fmt.Errorf("resolve running binary for re-exec: %w", err))
	}
	executable, err = d.abs(executable)
	if err != nil {
		return unavailable(fmt.Errorf("make re-exec binary path absolute: %w", err))
	}
	executableInfo, err := d.stat(executable)
	if err != nil {
		return unavailable(fmt.Errorf("running binary %q is unavailable to the target user: %w", executable, err))
	}
	if !targetCanReadExec(executableInfo, target) {
		return unavailable(fmt.Errorf("target user %s cannot read and execute %q", target.username, executable))
	}

	// AIRA-121 gate condition C3: --stage=build places bytes and starts nothing,
	// IN EVERY MODE. installSystemDropins writes under /etc and restarts
	// systemd-oomd; enable-linger contacts logind. Both are start-time effects and
	// neither may run in a `docker build` layer.
	var activationErr error
	if opts.stage != installStageBuild {
		activationErr = installSystemDropins(d, target.uid, opts.dryRun)
		if !opts.dryRun {
			if _, lingerErr := d.run(timeoutArgv("loginctl", "enable-linger", strconv.Itoa(target.uid)), nil); lingerErr != nil {
				d.logf("warning: loginctl enable-linger %d failed; daemon persistence is limited to active login sessions: %v", target.uid, lingerErr)
			}
		}
	}
	request := reexecRequestFor(executable, target, opts)
	if err := d.reexec(request); err != nil {
		return unavailable(fmt.Errorf("re-exec user install as %s: %w", target.username, err))
	}
	if activationErr != nil {
		return unavailable(fmt.Errorf("partial /etc installation or activation failure: %w; the user-level install completed", activationErr))
	}
	return nil
}

func validateSudoIdentity(d installDeps) (installTarget, error) {
	uidText, username, gidText := d.getenv("SUDO_UID"), d.getenv("SUDO_USER"), d.getenv("SUDO_GID")
	if uidText == "" || username == "" || username == "root" || gidText == "" {
		return installTarget{}, unavailable(errors.New(sudoIdentityHint))
	}
	byUID, err := d.lookupUID(uidText)
	if err != nil {
		return installTarget{}, unavailable(errors.New(sudoIdentityHint))
	}
	byName, err := d.lookupUser(username)
	if err != nil || byUID.Username != username || byName.Uid != uidText || byName.Gid != gidText || byUID.Gid != gidText {
		return installTarget{}, unavailable(errors.New(sudoIdentityHint))
	}
	uid, uidErr := strconv.Atoi(uidText)
	gid, gidErr := strconv.Atoi(gidText)
	if uidErr != nil || gidErr != nil || uid <= 0 || gid <= 0 || byUID.HomeDir == "" {
		return installTarget{}, unavailable(errors.New(sudoIdentityHint))
	}
	groupTexts, err := d.groupIDs(byUID)
	if err != nil {
		return installTarget{}, unavailable(fmt.Errorf("resolve supplementary groups for %s: %w", username, err))
	}
	groups := make([]uint32, 0, len(groupTexts)+1)
	seen := map[uint32]bool{}
	for _, text := range append([]string{gidText}, groupTexts...) {
		value, parseErr := strconv.ParseUint(text, 10, 32)
		if parseErr != nil {
			return installTarget{}, unavailable(fmt.Errorf("resolve supplementary groups for %s: invalid gid %q", username, text))
		}
		group := uint32(value)
		if !seen[group] {
			seen[group] = true
			groups = append(groups, group)
		}
	}
	return installTarget{uid: uid, gid: gid, groups: groups, home: byUID.HomeDir, username: username}, nil
}

func targetCanReadExec(info os.FileInfo, target installTarget) bool {
	mode := info.Mode()
	if !mode.IsRegular() {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	perm := mode.Perm()
	if int(stat.Uid) == target.uid {
		return perm&0o500 == 0o500
	}
	for _, group := range target.groups {
		if stat.Gid == group {
			return perm&0o050 == 0o050
		}
	}
	return perm&0o005 == 0o005
}

func reexecRequestFor(executable string, target installTarget, opts installOpts) reexecRequest {
	runtimeDir := filepath.Join("/run/user", strconv.Itoa(target.uid))
	args := []string{"install"}
	if opts.memoryMax != "" {
		args = append(args, "--memory-max", opts.memoryMax)
	}
	if opts.memoryHigh != "" {
		args = append(args, "--memory-high", opts.memoryHigh)
	}
	// AIRA-120. Forward the FLAG, never a resolved value: the root leg does no
	// sizing at all, and the unprivileged re-exec — the leg that actually renders
	// and publishes the unit — takes the one snapshot. Resolving here as well
	// would measure MemAvailable twice and record a value the unit was not
	// rendered from.
	if opts.ci && opts.ciValue == "" {
		args = append(args, "--ci")
	}
	// AIRA-121 gate condition C3. The VALUE must travel: forwarding a bare --ci
	// for a `--ci=auto` invocation would make the unprivileged leg -- the leg that
	// actually renders and publishes -- take a different decision path from the
	// one the root leg took, and forwarding nothing for --stage would make
	// `sudo aira install --stage=build` run a full start under the covers.
	if opts.ciValue != "" {
		args = append(args, "--ci="+opts.ciValue)
	}
	if opts.stage != "" {
		args = append(args, "--stage="+opts.stage)
	}
	// AIRA-283. Forwarded ONLY when given: an absent ratio means "keep the
	// recorded one", and the unprivileged leg is the one that writes the record.
	if opts.cpuSlotsPerCore != 0 {
		args = append(args, "--cpu-slots-per-core="+strconv.Itoa(opts.cpuSlotsPerCore))
	}
	// AIRA-284. The unprivileged leg owns the user's HOME, so it is the one that
	// writes (or removes) the mod; forwarded ONLY when given.
	switch opts.claudeUsageMod {
	case claudeModOn:
		args = append(args, "--claude-usage-mod")
	case claudeModOff:
		args = append(args, "--claude-usage-mod=off")
	}
	switch opts.boardHooks {
	case "":
	case boardHooksAuto:
		args = append(args, "--board-hooks")
	default:
		args = append(args, "--board-hooks="+opts.boardHooks)
	}
	// AIRA-106. Each daemon-mode option is forwarded ONLY when it was given
	// explicitly. Forwarding them unconditionally (as this did) meant the
	// re-exec'd unprivileged process always saw an explicit flag, so the
	// keep-what-is-installed rule below could never fire under `sudo aira
	// install` — the exact path a deploy takes.
	if opts.watchdogGiven() {
		args = append(args, "--watchdog", opts.watchdog)
	}
	if opts.watchdogIntervalGiven() {
		args = append(args, "--watchdog-interval", opts.watchdogInterval.String())
	}
	if opts.sliceCeilingGiven() {
		args = append(args, "--slice-ceiling", opts.sliceCeiling)
	}
	if opts.pinChargeGiven() {
		args = append(args, "--pin-charge", opts.pinCharge)
	}
	if opts.pinChargeFactorGiven() {
		args = append(args, "--pin-charge-factor", opts.pinChargeFactor)
	}
	if opts.smallLaneGiven() {
		args = append(args, "--small-lane", opts.smallLane)
	}
	if opts.smallLaneJobMaxGiven() {
		args = append(args, "--small-lane-job-max", opts.smallLaneJobMax)
	}
	if opts.allowOvercommit {
		args = append(args, "--allow-overcommit")
	}
	if opts.dryRun {
		args = append(args, "--dry-run")
	}
	return reexecRequest{
		path: executable,
		args: args,
		env: []string{
			"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
			"HOME=" + target.home,
			"XDG_RUNTIME_DIR=" + runtimeDir,
			"DBUS_SESSION_BUS_ADDRESS=unix:path=" + runtimeDir + "/bus",
			"AIRA_INSTALL_REEXEC=1",
		},
		credential: &syscall.Credential{Uid: uint32(target.uid), Gid: uint32(target.gid), Groups: append([]uint32(nil), target.groups...)},
	}
}

func timeoutArgv(command string, args ...string) []string {
	return append([]string{"timeout", "10s", command}, args...)
}

func runInstall(d installDeps, opts installOpts) error {
	d = fillInstallDeps(d)
	// AIRA-121. The mode decision comes FIRST, before the euid branch below.
	// That order is gate condition C3: `docker build` runs as root by default and
	// a root-running Batch container is ordinary, and runRootInstall requires a
	// SUDO_USER identity, an owned /run/user/<uid> session directory, /etc
	// drop-ins and loginctl enable-linger -- none of which exists there. A shim
	// install needs none of them and installs for the current user's own HOME.
	mode, direct, report, resolvedBy, err := resolveInstallMode(d, opts)
	if err != nil {
		return err
	}
	if mode == runner.ConfineModeShim {
		if err := runShimInstall(d, opts, report, resolvedBy); err != nil {
			return err
		}
		if err := installClaudeUsageMod(d, opts); err != nil {
			return err
		}
		return installBoardHooks(d, opts)
	}
	if direct {
		if err := runDirectInstall(d, opts, report, resolvedBy); err != nil {
			return err
		}
		if err := installClaudeUsageMod(d, opts); err != nil {
			return err
		}
		return installBoardHooks(d, opts)
	}
	// --ci=auto that resolved to the real path IS the --ci path from here on: one
	// code path, one MemAvailable snapshot, and the resolution is reported either
	// way so the two boxes are never silently different.
	if opts.ciValue == "auto" {
		opts.ci = true
	}
	opts.resolvedBy = resolvedBy
	// AIRA-106: the ""-means-absent defaults are resolved in resolveDaemonModes,
	// AFTER the installed unit has been read, not here. Filling them in at this
	// point is exactly what made every re-install reset the watchdog's mode.
	if d.geteuid() == 0 {
		return runRootInstall(d, opts)
	}
	if err := runUserInstall(d, opts); err != nil {
		return err
	}
	if err := installClaudeUsageMod(d, opts); err != nil {
		return err
	}
	return installBoardHooks(d, opts)
}

func runUserInstall(d installDeps, opts installOpts) error {
	d = fillInstallDeps(d)
	// AIRA-106: the ""-means-absent defaults are resolved in resolveDaemonModes,
	// AFTER the installed unit has been read, not here. Filling them in at this
	// point is exactly what made every re-install reset the watchdog's mode.
	home, err := installHome(d)
	if err != nil {
		return err
	}
	uid := d.geteuid()
	unitDir := filepath.Join(home, ".config", "systemd", "user")
	installed, whaleContent, installedDaemon := []byte(nil), []byte(nil), []byte(nil)
	daemonPresent := false
	if existingFD, present, openErr := openExistingUnitDirectory(d, unitDir, uid); openErr != nil {
		return unavailable(openErr)
	} else if present {
		var readErr error
		installed, _, readErr = readRegularUnitAt(d, existingFD, uid, d.sliceUnit, true)
		if readErr == nil {
			_, _, readErr = readRegularUnitAt(d, existingFD, uid, d.anchorUnit, true)
		}
		if readErr == nil {
			// AIRA-106: the daemon unit's CONTENT, not just its presence — an
			// omitted mode option preserves what is installed there.
			installedDaemon, daemonPresent, readErr = readRegularUnitAt(d, existingFD, uid, d.daemonUnit, true)
		}
		if readErr == nil {
			whaleContent, _, readErr = readRegularUnitAt(d, existingFD, uid, "whale.slice", false)
		}
		_ = d.close(existingFD)
		if readErr != nil {
			return unavailable(readErr)
		}
	}

	// AIRA-120. --ci resolves ONCE, here, into opts.memoryMax — i.e. into the
	// argument an operator would otherwise have typed. It is placed before the
	// meminfo/default block deliberately: from this line on, a --ci install and an
	// `aira install --memory-max <that value>` install are the same code path with
	// the same inputs, which is what makes "no --ci-specific branching" a
	// structural fact rather than a promise. --ci also OVERRIDES an installed
	// MemoryMax, exactly as an explicit --memory-max does.
	if opts.ci {
		var ciErr error
		if opts.memoryMax, opts.ciBytes, opts.ciAt, ciErr = resolveCIMemoryMax(d); ciErr != nil {
			return ciErr
		}
	}

	meminfo, memErr := d.readFile("/proc/meminfo")
	// The ⅔-MemTotal default is only consulted when no --memory-max was given and
	// no value is already on disk. In that case an unreadable OR malformed
	// (MemTotal-less) meminfo is an environment failure, not a bad user argument:
	// surface it as E_INSTALL_UNAVAILABLE rather than letting a 0 MemTotal fall
	// through to a "0G" cap that fails the floor and is misreported as argument-invalid.
	if opts.memoryMax == "" && parseInstalledValue(string(installed), installedMemoryMaxRE) == "" {
		if memErr != nil {
			return unavailable(fmt.Errorf("read /proc/meminfo for default memory limit: %w", memErr))
		}
		if parseMemTotalKB(meminfo) == 0 {
			return unavailable(errors.New("/proc/meminfo has no usable MemTotal for the default memory limit"))
		}
	}
	maximum, high, err := computeMemoryLimits(opts.memoryMax, opts.memoryHigh, string(installed), parseMemTotalKB(meminfo))
	if err != nil {
		return argumentInvalid(err.Error())
	}
	if declared := parseInstalledValue(string(installed), installedMemoryHighRE); declared != "" && declared != high && opts.memoryHigh == "" {
		d.logf("MemoryHigh re-derived from --memory-max or --ci: was %s, now %s (--memory-high sets it)", declared, high)
	}
	// AIRA-106. Resolve the daemon subsystem modes: an EXPLICIT flag wins, else
	// whatever the installed unit already declares, else the ship default. Doing
	// this after the unit read and before the render is what stops an unrelated
	// re-install from silently reverting an operator's `enforce`.
	//
	// preResolve keeps the caller's EXPLICIT options, so the re-resolve beneath
	// the install lock below starts from the same input rather than from an
	// already-resolved value (which would make every preserved mode look explicit
	// and defeat the second pass).
	preResolve := opts
	if opts, err = resolveDaemonModes(opts, string(installedDaemon)); err != nil {
		return argumentInvalid(err.Error())
	}

	delegated := userMemoryControllerDelegated(d, uid)
	executable, err := d.executable()
	if err != nil {
		return unavailable(fmt.Errorf("resolve running executable: %w", err))
	}
	executable, err = d.abs(executable)
	if err != nil {
		return unavailable(fmt.Errorf("make executable path absolute: %w", err))
	}

	whaleCapped := cappedWhaleContent(whaleContent)
	recorded := overcommitRecorded(installed)
	if whaleCapped && !opts.allowOvercommit && !recorded {
		return overcommitError()
	}
	accepted := opts.allowOvercommit || recorded
	ceilingSource := ceilingSourceFor(opts, string(installed))
	slice, anchor, err := renderUnits(d.sliceUnit, d.anchorUnit, executable, maximum, high, accepted, ceilingSource)
	if err != nil {
		return argumentInvalid(err.Error())
	}
	paths, err := d.daemonPaths()
	if err != nil {
		return unavailable(fmt.Errorf("resolve daemon paths: %w", err))
	}
	daemonUnit, err := renderDaemonUnit(d.daemonUnit, executable, paths.StateHome, opts.watchdog, opts.watchdogInterval, opts.sliceCeiling, opts.pinCharge, opts.pinChargeFactor, opts.smallLane, opts.smallLaneJobMax, d.daemonRuntimeDir)
	if err != nil {
		return argumentInvalid(err.Error())
	}

	if opts.dryRun {
		d.logf("--- %s ---\n%s", d.sliceUnit, strings.TrimSuffix(slice, "\n"))
		d.logf("--- %s ---\n%s", d.anchorUnit, strings.TrimSuffix(anchor, "\n"))
		d.logf("--- %s ---\n%s", d.daemonUnit, strings.TrimSuffix(daemonUnit, "\n"))
		// AIRA-120: say where the number came from, not just what it is. A bare
		// MemoryMax is indistinguishable between a --ci free-RAM snapshot and a
		// hand-chosen cap, and on a CI box that distinction is the whole flag.
		d.logf("planned: %s MemoryMax=%s MemoryHigh=%s; ceiling source: %s", d.sliceUnit, maximum, high, describeCeilingSource(ceilingSource))
		d.logf("planned: create %s; atomically update managed units", unitDir)
		d.logf("planned: systemctl --user daemon-reload")
		d.logf("planned: systemctl --user enable --now %s", d.anchorUnit)
		if delegated {
			d.logf("planned: enable and verify +memory delegation in %s", d.sliceUnit)
		} else {
			d.logf("planned: install units with memory enforcement pending re-login")
		}
		d.logf("planned: stop incumbent daemon and wait; publish and enable --now %s", d.daemonUnit)
		d.logf("planned: loginctl enable-linger %d; verify active/running MainPID equals daemon lock PID", uid)
		planned, _ := runner.InstallModeRecord{CPUSlotsPerCore: installCPUSlotsPerCore(opts, runner.InstallModePathFor(paths.StateHome))}.EffectiveCPUSlotsPerCore()
		d.logf("planned: record cpu slots per core %d; restart a present daemon running another ratio", planned)
		d.logf("planned: restart a present daemon whose running binary differs from %s", executable)
		return refreshRegisteredInstalls(d, opts)
	}

	if err := d.mkdirAll(unitDir, 0o755); err != nil {
		return unavailable(fmt.Errorf("create user unit directory: %w", err))
	}
	dirfd, err := d.openat(unix.AT_FDCWD, unitDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return unavailable(fmt.Errorf("open user unit directory: %w", err))
	}
	defer d.close(dirfd)
	if err := validateDirectoryFD(d, dirfd, uid); err != nil {
		return unavailable(err)
	}
	lockfd, err := d.openat(dirfd, ".aira-install.lock", unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return unavailable(fmt.Errorf("open install lock: %w", err))
	}
	defer d.close(lockfd)
	if err := validateRegularFD(d, lockfd, uid, ".aira-install.lock"); err != nil {
		return unavailable(err)
	}
	if err := d.flock(lockfd, unix.LOCK_EX); err != nil {
		return unavailable(fmt.Errorf("lock install: %w", err))
	}

	// AIRA-106. Re-resolve the daemon modes BENEATH THE LOCK and re-render.
	//
	// The unit content that seeded resolveDaemonModes above was read before the
	// lock, so a concurrent `aira install --watchdog enforce` could have landed in
	// between; publishing the pre-lock render would then quietly undo it and
	// restart the daemon into the reverted mode. publishManagedUnit's own locked
	// re-read cannot catch that: it compares CONTENT and has no way to recompute a
	// preserved setting.
	//
	// This closes the window for the two mode options only. The equivalent window
	// on MemoryMax and MemoryHigh (computeMemoryLimits reads the same pre-lock
	// content) is pre-existing and untouched; closing it means moving the whole
	// read-compute-render block under the lock, which is a restructure of this
	// function rather than a fix, and is recorded as an accepted gap.
	// (The pre-lock resolve above cannot simply be deleted in favour of this one:
	// --dry-run renders the unit and returns BEFORE any lock is taken, so a render
	// has to exist by then. This pass exists to correct it, and re-renders only
	// when the locked resolution actually differs.)
	if lockedDaemon, _, readErr := readRegularUnitAt(d, dirfd, uid, d.daemonUnit, true); readErr == nil {
		lockedOpts, resolveErr := resolveDaemonModes(preResolve, string(lockedDaemon))
		if resolveErr != nil {
			return argumentInvalid(resolveErr.Error())
		}
		if lockedOpts.watchdog != opts.watchdog || lockedOpts.sliceCeiling != opts.sliceCeiling ||
			lockedOpts.watchdogInterval != opts.watchdogInterval ||
			lockedOpts.pinCharge != opts.pinCharge || lockedOpts.pinChargeFactor != opts.pinChargeFactor ||
			lockedOpts.smallLane != opts.smallLane || lockedOpts.smallLaneJobMax != opts.smallLaneJobMax {
			opts = lockedOpts
			daemonUnit, err = renderDaemonUnit(d.daemonUnit, executable, paths.StateHome,
				opts.watchdog, opts.watchdogInterval, opts.sliceCeiling, opts.pinCharge, opts.pinChargeFactor,
				opts.smallLane, opts.smallLaneJobMax, d.daemonRuntimeDir)
			if err != nil {
				return argumentInvalid(err.Error())
			}
		}
	}

	// Re-read beneath the lock, through O_NOFOLLOW descriptors, before replacing.
	sliceChanged, err := publishManagedUnit(d, dirfd, uid, d.sliceUnit, []byte(slice))
	if err != nil {
		return unavailable(err)
	}
	anchorChanged, err := publishManagedUnit(d, dirfd, uid, d.anchorUnit, []byte(anchor))
	if err != nil {
		return unavailable(err)
	}
	if sliceChanged {
		d.logf("%s: updated", d.sliceUnit)
	} else {
		d.logf("%s: up to date", d.sliceUnit)
	}
	if anchorChanged {
		d.logf("%s: updated", d.anchorUnit)
	} else {
		d.logf("%s: up to date", d.anchorUnit)
	}

	// AIRA-121. The durable install-mode record is written on BOTH modes and on
	// every stage that places bytes, so "which mode is this box in" has exactly
	// one answer and one file to read it from -- which is what stops a client and
	// the daemon from ever disagreeing.
	resolvedBy := opts.resolvedBy
	if resolvedBy == "" {
		resolvedBy = "default"
	}
	record, err := writeRealInstallModeRecord(d, opts, paths, home, uid, resolvedBy)
	if err != nil {
		return err
	}
	d.logf("install mode: real-slice (resolved by %s)", resolvedBy)
	d.logf("containment: enforced — per-job cgroup scope under %s", d.sliceUnit)
	reportRecordedCPUSlotsPerCore(d, opts, record)

	// AIRA-121 requirement 9. The BUILD stage stops here: everything above places
	// bytes on disk (unit files and one record) and nothing above contacts
	// systemd, the network, or a daemon, so it is safe inside a `docker build`
	// RUN layer. Everything below starts or contacts something.
	//
	// The daemon unit is published here too rather than at its usual place lower
	// down, because in a build layer there is no incumbent daemon to stop first --
	// which is the only reason its publication is sequenced after the stop on the
	// combined path. The combined and start paths keep that original ordering
	// exactly; this publish is a no-op for them (publishManagedUnit compares
	// content), and re-running it below is idempotent by the same property.
	if opts.stage == installStageBuild {
		if _, err := publishManagedUnit(d, dirfd, uid, d.daemonUnit, []byte(daemonUnit)); err != nil {
			return unavailable(err)
		}
		d.logf("%s: placed", d.daemonUnit)
		d.logf("build stage complete: units placed, nothing started, no systemd contacted, no /etc file written")
		return nil
	}

	// Always reload. Content equality must never make a prior failed reload permanent.
	if _, err := d.run([]string{"systemctl", "--user", "daemon-reload"}, nil); err != nil {
		return unavailable(fmt.Errorf("systemctl --user daemon-reload: %w", err))
	}
	if _, err := d.run([]string{"systemctl", "--user", "enable", "--now", d.anchorUnit}, nil); err != nil {
		return unavailable(fmt.Errorf("start mandatory anchor %s: %w", d.anchorUnit, err))
	}
	if err := verifyActive(d, d.sliceUnit); err != nil {
		return unavailable(err)
	}
	if err := verifyActive(d, d.anchorUnit); err != nil {
		return unavailable(err)
	}
	if delegated {
		sliceCgroup, err := controlGroupPath(d, d.sliceUnit)
		if err != nil {
			return unavailable(err)
		}
		if err := enableMemoryDelegation(d, sliceCgroup); err != nil {
			return unavailable(fmt.Errorf("delegate memory in %s: %w", d.sliceUnit, err))
		}
		anchorCgroup, err := controlGroupPath(d, d.anchorUnit)
		if err != nil {
			return unavailable(err)
		}
		if _, err := d.readFile(filepath.Join(anchorCgroup, "memory.max")); err != nil {
			return unavailable(fmt.Errorf("anchor child lacks delegated memory controller: %w", err))
		}
	}
	if err := verifyDaemonSocketIdentity(d, paths); err != nil {
		return unavailable(err)
	}
	// Displace an incumbent ONLY on a first install (no managed unit yet): the only
	// daemon to displace predates the install (a client-forked, watchdog-off stray).
	// On a re-install the managed unit already exists and — because clients defer to
	// the service — any running daemon IS the managed service; stopping it would
	// bounce the live machine daemon (drop the admission queue, reset the watchdog
	// latch, interrupt the reconciler) on a no-op convergence run. So skip the whole
	// stop+wait when daemonPresent.
	if !daemonPresent {
		if status := d.daemonStatus(paths); status.Running {
			if err := d.daemonStop(paths); err != nil {
				// A racing shutdown can make Status say running immediately before
				// Stop observes no holder. That is the intended end state; only fail
				// if a holder remains after the stop error.
				if d.daemonStatus(paths).Running {
					return unavailable(fmt.Errorf("stop incumbent daemon: %w", err))
				}
			}
		}
		stopDeadline := d.now().Add(12 * time.Second)
		for d.daemonStatus(paths).Running {
			if !d.now().Before(stopDeadline) {
				return unavailable(errors.New("incumbent daemon did not stop before deadline"))
			}
			d.sleep(25 * time.Millisecond)
		}
	}
	daemonChanged, err := publishManagedUnit(d, dirfd, uid, d.daemonUnit, []byte(daemonUnit))
	if err != nil {
		return unavailable(err)
	}
	if daemonChanged {
		d.logf("%s: updated", d.daemonUnit)
	} else {
		d.logf("%s: up to date", d.daemonUnit)
	}
	if _, err := d.run([]string{"systemctl", "--user", "daemon-reload"}, nil); err != nil {
		return unavailable(fmt.Errorf("reload daemon unit: %w", err))
	}
	if _, err := d.run([]string{"systemctl", "--user", "enable", "--now", d.daemonUnit}, nil); err != nil {
		return unavailable(fmt.Errorf("enable and start %s: %w", d.daemonUnit, err))
	}
	// Restart only when a pre-existing managed service's unit content actually
	// changed (e.g. a changed --watchdog mode) — `enable --now` above does NOT pick
	// up a changed Environment on an already-running service, but a byte-identical
	// convergence re-run must NOT bounce the live daemon. On a first install
	// (!daemonPresent) `enable --now` already started it fresh with the new content.
	if daemonPresent && daemonChanged {
		if _, err := d.run([]string{"systemctl", "--user", "restart", d.daemonUnit}, nil); err != nil {
			return unavailable(fmt.Errorf("restart %s to apply changed unit: %w", d.daemonUnit, err))
		}
	} else if daemonPresent {
		// Two reasons a present daemon with an UNCHANGED unit is still stale, both
		// invisible to the unit bytes; collected so a single restart serves both.
		var reasons []string
		// AIRA-203. It is running a binary other than the one just installed (or
		// that cannot be compared, which counts: unevaluated means restart).
		if stale, reason := liveDaemonBinaryStale(d, executable); stale {
			reasons = append(reasons, reason)
		}
		// AIRA-283 (E2). The CPU-slots-per-core ratio lives in the install record,
		// not in the unit, so a changed ratio leaves the unit bytes identical and
		// the branch above never fires; the live daemon would keep its OLD ratio
		// behind a green install. Restart exactly when the ratio it reports (read
		// once, at its start) differs from the one just recorded.
		if recorded, live, stale := liveCPUSlotsPerCoreStale(d, paths, record); stale {
			reasons = append(reasons, fmt.Sprintf("cpu slots per core %d (the live daemon was on %d)", recorded, live))
		}
		// A byte-identical convergence run with neither reason never bounces it.
		if len(reasons) > 0 {
			why := strings.Join(reasons, "; ")
			if _, err := d.run([]string{"systemctl", "--user", "restart", d.daemonUnit}, nil); err != nil {
				return unavailable(fmt.Errorf("restart %s (%s): %w", d.daemonUnit, why, err))
			}
			d.logf("%s: restarted: %s", d.daemonUnit, why)
		}
	}
	if d.getenv("AIRA_INSTALL_REEXEC") == "1" {
		lingerReport(d, uid)
	} else if _, err := d.run(timeoutArgv("loginctl", "enable-linger", strconv.Itoa(uid)), nil); err != nil {
		d.logf("warning: loginctl enable-linger %d failed; daemon persistence is limited to active login sessions: %v", uid, err)
	}
	if err := waitDaemonReachable(d, paths); err != nil {
		return unavailable(err)
	}
	if accepted && whaleCapped {
		d.logf("overcommit: accepted and recorded (capped whale.slice coexists)")
	} else if accepted {
		d.logf("overcommit opt-in: recorded (no capped whale.slice detected)")
	}
	// AIRA-412. Compared only now, with the daemon already upgraded and running: a
	// live limit that differs from the declared one is a state to report, never a
	// reason to leave a new client talking to an old daemon.
	reportSliceLimits(d, readSliceLimits(d, slice), false)
	enforcement := memoryEnforcementState(d, uid)
	switch {
	case enforcement != enforcementActive:
		// Re-login (or reboot) is genuinely required here: Delegate= only
		// applies at the next user@.service (re)start.
		d.logf("warning: run 'sudo aira install' to apply the /etc oomd + delegation + sysctl drop-ins, then re-login")
	case !systemDropinsCurrent(d):
		// oomd/sysctl activation takes effect immediately (systemctl
		// restart/sysctl --system); no re-login is needed for this case alone.
		d.logf("warning: run 'sudo aira install' to apply the /etc oomd + delegation + sysctl drop-ins")
	}
	reportOomdPolicy(d, uid)
	d.logf("installed: %s declares MemoryMax=%s MemoryHigh=%s; anchor active; memory delegation: %s; %s active, running, and MainPID-tied", d.sliceUnit, maximum, high, enforcement, d.daemonUnit)
	d.logf("slice ceiling source: %s", describeCeilingSource(ceilingSource))
	return refreshRegisteredInstalls(d, opts)
}

func fillInstallDeps(d installDeps) installDeps {
	defaults := realInstallDeps()
	dv, sv := reflectInstallDeps(&d), reflectInstallDeps(&defaults)
	for i := 0; i < dv.NumField(); i++ {
		if dv.Field(i).Kind() == reflect.Func && dv.Field(i).IsNil() {
			dv.Field(i).Set(sv.Field(i))
		}
	}
	if d.sliceUnit == "" {
		d.sliceUnit = defaultSliceUnit
	}
	if d.anchorUnit == "" {
		d.anchorUnit = defaultAnchorUnit
	}
	if d.daemonUnit == "" {
		d.daemonUnit = defaultDaemonUnit
	}
	if d.cgroupRoot == "" {
		d.cgroupRoot = cgroupRoot
	}
	if d.etcRoot == "" {
		d.etcRoot = defaultEtcRoot
	}
	return d
}

func reflectInstallDeps(d *installDeps) reflect.Value { return reflect.ValueOf(d).Elem() }

func installHome(d installDeps) (string, error) {
	home := strings.TrimSpace(d.getenv("HOME"))
	if home == "" {
		return "", unavailable(errors.New("HOME is unset; cannot locate the user unit directory"))
	}
	absolute, err := d.abs(home)
	if err != nil {
		return "", unavailable(fmt.Errorf("resolve HOME: %w", err))
	}
	return absolute, nil
}

// resolveCIMemoryMax takes AIRA-120's one-time free-RAM snapshot and turns it
// into exactly the `<N>G` string an operator could have typed after
// --memory-max. Everything past the returned value is the existing static
// ceiling path, untouched: there is no --ci ceiling mechanism, no continuously
// tracked value, and nothing downstream that can tell the two apart.
//
// ZERO headroom is subtracted, deliberately (the box is dedicated to confined
// jobs, so the desktop-protection margin the default cap leaves has nothing to
// protect). The one reduction is the floor to whole GiB, which is FORMAT
// quantisation — the managed unit's MemoryMax is `^[0-9]+G$` and always has
// been — not a headroom policy; it costs at most 1 GiB and cannot round UP into
// memory the machine does not have.
//
// Two failures are refusals, never a guess. An unestablished MemAvailable is an
// environment fact this install cannot measure (E_INSTALL_UNAVAILABLE, the same
// class as the unreadable-meminfo default path), and a snapshot below the 4G
// MemoryMax floor cannot be expressed as a legal cap at all — reporting the
// measured value beats emitting a cap that fails validateSize with a message
// that never mentions the machine's free RAM.
func resolveCIMemoryMax(d installDeps) (string, int64, time.Time, error) {
	available, ok, reason := d.readMemAvailable()
	if !ok {
		return "", 0, time.Time{}, unavailable(fmt.Errorf("--ci: MemAvailable is unevaluated (%s); cannot size the slice ceiling from free RAM", reason))
	}
	at := d.now().UTC()
	gib := available >> 30
	if gib < minimumCeilingGiB {
		return "", 0, time.Time{}, unavailable(fmt.Errorf(
			"--ci: MemAvailable is %s, below the %dG MemoryMax floor; free memory on this host or pass an explicit --memory-max",
			formatCeilingBytes(available), minimumCeilingGiB))
	}
	return fmt.Sprintf("%dG", gib), available, at, nil
}

// ceilingSourceFor decides the provenance marker the rendered slice unit
// carries. It mirrors computeMemoryLimits' own precedence exactly, which is what
// keeps the marker HONEST rather than merely present: --ci decides the cap and
// records the snapshot; an explicit --memory-max decides it and records
// "static"; and when neither is given the cap is whatever the installed unit
// already declares, so the installed provenance is preserved with it.
func ceilingSourceFor(opts installOpts, installed string) string {
	switch {
	case opts.ci:
		return fmt.Sprintf("%s bytes=%d at=%s", ceilingSourceCI, opts.ciBytes, opts.ciAt.UTC().Format(time.RFC3339))
	case opts.memoryMax != "":
		return ceilingSourceStatic
	}
	recorded := strings.TrimSpace(parseInstalledValue(installed, installedCeilingSourceRE))
	if recorded == "" || !ceilingSourceSafeRE.MatchString(recorded) {
		return ceilingSourceStatic
	}
	return recorded
}

// describeCeilingSource renders a recorded marker for an operator. An absent
// marker is UNEVALUATED (a unit written before AIRA-120 records nothing, and
// claiming "static" for it would be a fabricated fact), and an unrecognised one
// says so rather than being paraphrased.
func describeCeilingSource(recorded string) string {
	recorded = strings.TrimSpace(recorded)
	kind, rest, _ := strings.Cut(recorded, " ")
	switch {
	case recorded == "":
		return "unevaluated (the installed unit records no ceiling source)"
	case recorded == ceilingSourceStatic:
		return "static (--memory-max, the previously installed value, or the MemTotal-derived default)"
	case kind == ceilingSourceCI:
		measured, at, ok := parseCISource(rest)
		if !ok {
			return "--ci MemAvailable snapshot (recorded value unevaluated: " + recorded + ")"
		}
		return fmt.Sprintf("--ci MemAvailable snapshot: %s measured at %s, zero headroom subtracted", formatCeilingBytes(measured), at)
	default:
		return "unrecognised (" + recorded + ")"
	}
}

// parseCISource reads back the `bytes=<N> at=<RFC3339>` tail this file writes.
// It is strict: a marker it cannot parse reports unevaluated rather than a
// partially-invented measurement.
func parseCISource(rest string) (int64, string, bool) {
	fields := strings.Fields(rest)
	if len(fields) != 2 || !strings.HasPrefix(fields[0], "bytes=") || !strings.HasPrefix(fields[1], "at=") {
		return 0, "", false
	}
	measured, err := strconv.ParseInt(strings.TrimPrefix(fields[0], "bytes="), 10, 64)
	if err != nil || measured <= 0 {
		return 0, "", false
	}
	at := strings.TrimPrefix(fields[1], "at=")
	if _, err := time.Parse(time.RFC3339, at); err != nil {
		return 0, "", false
	}
	return measured, at, true
}

// formatCeilingBytes prints a measured byte count the way the rest of AIRA
// prints memory facts: exact enough to check against /proc/meminfo, readable
// enough to compare with the cap beside it.
func formatCeilingBytes(value int64) string {
	return fmt.Sprintf("%.2fGiB (%d bytes)", float64(value)/float64(int64(1)<<30), value)
}

func computeMemoryLimits(maximumArg, highArg, installed string, memTotalKB int64) (string, string, error) {
	totalGiB := float64(memTotalKB) / float64(gibPerKiB)
	maximum := maximumArg
	if maximum == "" {
		maximum = parseInstalledValue(installed, installedMemoryMaxRE)
	}
	if maximum == "" {
		// Default cap: leave the host min(total/4, 16 GiB) of headroom — a
		// share on small boxes, a flat 16 GiB desktop margin on large ones.
		// Floored to whole GiB (conservative: a smaller cap = more headroom).
		reserveGiB := math.Min(totalGiB/4, 16)
		maximum = fmt.Sprintf("%dG", int64(math.Floor(totalGiB-reserveGiB)))
	}
	maxN, err := validateSize(maximum, "MemoryMax", true)
	if err != nil {
		return "", "", err
	}
	high := highArg
	if high == "" && maximumArg == "" {
		// AIRA-412. Nothing was asked to change, so what is declared stays, verbatim
		// and unjudged: a soft limit above the hard one is reported as inert
		// (reportSliceLimits), and must not stop the install.
		if declared := parseInstalledValue(installed, installedMemoryHighRE); declared != "" {
			return maximum, declared, nil
		}
	}
	if high == "" {
		// Default soft brake: throttle/reclaim min(total/16, 4 GiB) below the
		// cap. Floored to whole GiB; guarded so a tiny cap can never drive the
		// high watermark to 0 (which would throttle every allocation).
		softGiB := int64(math.Floor(math.Min(totalGiB/16, 4)))
		highN := maxN - softGiB
		if highN < 1 {
			highN = maxN
		}
		high = fmt.Sprintf("%dG", highN)
	}
	highN, err := validateSize(high, "MemoryHigh", false)
	if err != nil {
		return "", "", err
	}
	if highN > maxN {
		return "", "", fmt.Errorf("MemoryHigh %s exceeds MemoryMax %s", high, maximum)
	}
	return maximum, high, nil
}

func validateSize(value, label string, floor bool) (int64, error) {
	if !memorySizeRE.MatchString(value) {
		return 0, fmt.Errorf("%s must match ^[0-9]+G$, got %q", label, value)
	}
	n, err := strconv.ParseInt(strings.TrimSuffix(value, "G"), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s %q: %w", label, value, err)
	}
	if floor && n < minimumCeilingGiB {
		return 0, fmt.Errorf("%s %s is below the %dG floor", label, value, minimumCeilingGiB)
	}
	return n, nil
}

func sizeBytes(value string) (int64, error) {
	n, err := validateSize(value, "memory size", false)
	if err != nil {
		return 0, err
	}
	if n > math.MaxInt64>>30 {
		return 0, errors.New("memory size overflows int64")
	}
	return n << 30, nil
}

func parseInstalledValue(content string, expression *regexp.Regexp) string {
	match := expression.FindStringSubmatch(content)
	if match == nil {
		return ""
	}
	return strings.TrimSpace(match[1])
}

func parseMemTotalKB(data []byte) int64 {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			value, _ := strconv.ParseInt(fields[1], 10, 64)
			return value
		}
	}
	return 0
}

// renderUnits renders the managed slice and anchor units. ceilingSource is the
// AIRA-120 provenance marker: a systemd COMMENT line, so it records where
// MemoryMax came from without being able to change anything systemd or the
// kernel does with it. That is why a --ci install and the equivalent explicit
// --memory-max install render byte-identical units apart from this one comment,
// and why admission — which reads the live cgroup memory.max — cannot branch on
// the difference.
func renderUnits(sliceUnit, anchorUnit, executable, maximum, high string, accepted bool, ceilingSource string) (string, string, error) {
	if strings.ContainsAny(sliceUnit+anchorUnit, "\r\n/") {
		return "", "", errors.New("unit names contain an invalid character")
	}
	if !strings.HasSuffix(sliceUnit, ".slice") || !strings.HasSuffix(anchorUnit, ".service") {
		return "", "", errors.New("unit names must end in .slice and .service")
	}
	if strings.ContainsAny(executable, "\r\n") || !filepath.IsAbs(executable) {
		return "", "", errors.New("anchor executable must be an absolute single-line path")
	}
	sliceTemplate, err := assets.ReadFile("assets/aira.slice.in")
	if err != nil {
		return "", "", err
	}
	anchorTemplate, err := assets.ReadFile("assets/aira-slice-keepalive.service.in")
	if err != nil {
		return "", "", err
	}
	acceptance := "no"
	if accepted {
		acceptance = "yes"
	}
	if ceilingSource == "" {
		ceilingSource = ceilingSourceStatic
	}
	if !ceilingSourceSafeRE.MatchString(ceilingSource) {
		return "", "", fmt.Errorf("ceiling source %q is not a single safe marker line", ceilingSource)
	}
	slice := string(sliceTemplate)
	slice = strings.ReplaceAll(slice, "@SLICEUNIT@", sliceUnit)
	slice = strings.ReplaceAll(slice, "@MEMMAX@", maximum)
	slice = strings.ReplaceAll(slice, "@MEMHIGH@", high)
	slice = strings.ReplaceAll(slice, "@OVERCOMMIT@", acceptance)
	slice = strings.ReplaceAll(slice, "@CEILINGSOURCE@", ceilingSource)
	anchor := string(anchorTemplate)
	anchor = strings.ReplaceAll(anchor, "@ANCHORUNIT@", anchorUnit)
	anchor = strings.ReplaceAll(anchor, "@SLICEUNIT@", sliceUnit)
	anchor = strings.ReplaceAll(anchor, "@AIRABIN@", systemdExecPath(executable))
	return slice, anchor, nil
}

func renderDaemonUnit(unit, executable, stateHome, watchdog string, interval time.Duration, sliceCeiling, pinCharge, pinChargeFactor, smallLane, smallLaneJobMax, runtimeDir string) (string, error) {
	if strings.ContainsAny(unit, "\r\n/") || !strings.HasSuffix(unit, ".service") {
		return "", errors.New("daemon unit name must end in .service and contain no path separators")
	}
	if strings.ContainsAny(executable+stateHome+runtimeDir, "\r\n") || !filepath.IsAbs(executable) || !filepath.IsAbs(stateHome) {
		return "", errors.New("daemon executable and state home must be absolute single-line paths")
	}
	if !validDaemonMode(watchdog) {
		return "", errors.New("watchdog mode must be off, observe, or enforce")
	}
	if !validDaemonMode(sliceCeiling) {
		return "", errors.New("slice ceiling mode must be off, observe, or enforce")
	}
	if interval < time.Second || interval >= 30*time.Second {
		return "", errors.New("watchdog interval must be in [1s,30s)")
	}
	if !validDaemonMode(pinCharge) {
		return "", errors.New("pin charge mode must be off, observe, or enforce")
	}
	if _, ok := runner.ParsePinChargeFactor(pinChargeFactor); !ok {
		return "", errors.New("pin charge factor must be a decimal from 0.5 to 1 with at most two places")
	}
	if _, _, problem := runner.ParseSmallLane(smallLane, smallLaneJobMax); problem != "" || strings.TrimSpace(smallLaneJobMax) == "" {
		return "", errors.New("small-job lane must be off or a size, with a job maximum from 1M to it")
	}
	template, err := assets.ReadFile("assets/aira-daemon.service.in")
	if err != nil {
		return "", err
	}
	runtimeEnvironment := ""
	if runtimeDir != "" {
		if !filepath.IsAbs(runtimeDir) {
			return "", errors.New("daemon runtime directory must be absolute")
		}
		runtimeEnvironment = "Environment=" + systemdEnvironmentAssignment("XDG_RUNTIME_DIR", runtimeDir) + "\n"
	}
	unitContent := string(template)
	replacements := map[string]string{
		"@DAEMONUNIT@": unit, "@AIRABIN@": systemdExecPath(executable), "@STATEHOME@": systemdExecPath(stateHome),
		"@WATCHDOG_MODE@": watchdog, "@WATCHDOG_INTERVAL@": interval.String(),
		"@SLICE_CEILING_MODE@": sliceCeiling, "@RUNTIME_ENV@": runtimeEnvironment,
		"@PIN_CHARGE_MODE@": pinCharge, "@PIN_CHARGE_FACTOR@": strings.TrimSpace(pinChargeFactor),
		"@SMALL_LANE@": strings.TrimSpace(smallLane), "@SMALL_LANE_JOB_MAX@": strings.TrimSpace(smallLaneJobMax),
	}
	for placeholder, value := range replacements {
		unitContent = strings.ReplaceAll(unitContent, placeholder, value)
	}
	return unitContent, nil
}

func systemdEnvironmentAssignment(name, value string) string {
	assignment := name + "=" + value
	if !strings.ContainsAny(assignment, " \t\\\"") {
		return assignment
	}
	return strconv.Quote(assignment)
}

func systemdExecPath(path string) string {
	if !strings.ContainsAny(path, " \t\\\"") {
		return path
	}
	return strconv.Quote(path)
}

func marker(unit string) string { return "# aira-managed: " + unit }

func hasMarker(content []byte, unit string) bool {
	line := content
	if index := bytes.IndexByte(line, '\n'); index >= 0 {
		line = line[:index]
	}
	return string(line) == marker(unit)
}

func overcommitRecorded(content []byte) bool {
	return bytes.Contains(content, []byte("\n# aira-overcommit-accepted: yes\n"))
}

func cappedWhaleContent(content []byte) bool {
	value := strings.TrimSpace(parseInstalledValue(string(content), installedMemoryMaxRE))
	return value != "" && value != "max" && value != "infinity"
}

func userMemoryControllerDelegated(d installDeps, uid int) bool {
	path := filepath.Join(d.cgroupRoot, "user.slice", fmt.Sprintf("user-%d.slice", uid), fmt.Sprintf("user@%d.service", uid), "cgroup.controllers")
	data, err := d.readFile(path)
	if err != nil {
		return false
	}
	return hasToken(data, "memory")
}

func hasToken(data []byte, wanted string) bool {
	for _, token := range strings.Fields(string(data)) {
		if token == wanted {
			return true
		}
	}
	return false
}

type systemDropin struct {
	asset  string
	dst    string
	oomd   bool
	unit   bool
	sysctl bool
}

type renderedSystemDropin struct {
	systemDropin
	content []byte
}

func systemDropins(etcRoot string) []systemDropin {
	return []systemDropin{
		{asset: "assets/oomd/oomd-overrides.conf", dst: filepath.Join(etcRoot, "systemd/oomd.conf.d/aira-oomd.conf"), oomd: true},
		{asset: "assets/oomd/session-slice-oomd-protect.conf", dst: filepath.Join(etcRoot, "systemd/user/session.slice.d/50-aira-oomd-protect.conf"), oomd: true, unit: true},
		{asset: "assets/oomd/user-service-delegate.conf", dst: filepath.Join(etcRoot, "systemd/system/user@.service.d/10-aira-delegate.conf"), unit: true},
		{asset: "assets/sysctl/60-inotify-aira.conf", dst: filepath.Join(etcRoot, "sysctl.d/60-inotify-aira.conf"), sysctl: true},
	}
}

func renderSystemDropins(etcRoot string) ([]renderedSystemDropin, error) {
	dropins := systemDropins(etcRoot)
	rendered := make([]renderedSystemDropin, 0, len(dropins))
	for _, dropin := range dropins {
		one, err := renderSystemDropin(dropin)
		if err != nil {
			return nil, err
		}
		rendered = append(rendered, one)
	}
	return rendered, nil
}

func renderSystemDropin(dropin systemDropin) (renderedSystemDropin, error) {
	content, err := assets.ReadFile(dropin.asset)
	if err != nil {
		return renderedSystemDropin{}, fmt.Errorf("read embedded drop-in %s: %w", dropin.asset, err)
	}
	name := filepath.Base(dropin.dst)
	if !hasMarker(content, name) {
		return renderedSystemDropin{}, fmt.Errorf("embedded drop-in %s lacks first-line marker %q", dropin.asset, marker(name))
	}
	if bytes.Contains(content, []byte{'\r'}) || bytes.Contains(content, []byte{'\x00'}) || bytes.Contains(content, []byte("@UID@")) {
		return renderedSystemDropin{}, fmt.Errorf("embedded drop-in %s contains invalid or unsubstituted content", dropin.asset)
	}
	return renderedSystemDropin{systemDropin: dropin, content: content}, nil
}

func installSystemDropins(d installDeps, uid int, dryRun bool) error {
	rendered, err := renderSystemDropins(d.etcRoot)
	if err != nil {
		return err
	}
	override, err := renderSystemDropin(oomdOverrideDropin(d.etcRoot))
	if err != nil {
		return err
	}
	if dryRun {
		for _, dropin := range rendered {
			d.logf("planned: write %s", dropin.dst)
		}
		planObsoleteOomdRemoval(d, uid)
		d.logf("planned: write %s only if systemd reports ManagedOOMMemoryPressure=kill for user@%d.service and aira did not set it (see 'aira install --status')", override.dst, uid)
		d.logf("planned: systemctl daemon-reload for changed unit drop-ins")
		d.logf("planned: systemctl restart systemd-oomd for changed oomd drop-ins, if it is running")
		d.logf("planned: sysctl --system for changed sysctl drop-ins")
		return nil
	}

	lockDir := filepath.Join(d.etcRoot, "systemd")
	if err := d.mkdirAll(lockDir, 0o755); err != nil {
		return fmt.Errorf("create systemd configuration directory: %w", err)
	}
	lockDirFD, err := d.openat(unix.AT_FDCWD, lockDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open systemd configuration directory: %w", err)
	}
	defer d.close(lockDirFD)
	if err := validateDirectoryFD(d, lockDirFD, 0); err != nil {
		return err
	}
	lockFD, err := d.openat(lockDirFD, ".aira-install.lock", unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("open root install lock: %w", err)
	}
	defer d.close(lockFD)
	if err := validateRegularFD(d, lockFD, 0, ".aira-install.lock"); err != nil {
		return err
	}
	if err := d.flock(lockFD, unix.LOCK_EX); err != nil {
		return fmt.Errorf("lock root install: %w", err)
	}

	overrideWanted, overridePending := oomdOverrideNeeded(d, uid)
	if overrideWanted {
		rendered = append(rendered, override)
	}

	type openedDropin struct {
		renderedSystemDropin
		dirFD int
		stale bool
	}
	opened := make([]openedDropin, 0, len(rendered))
	defer func() {
		for _, dropin := range opened {
			_ = d.close(dropin.dirFD)
		}
	}()
	// Validate every destination and existing target before publishing any of
	// them. A foreign/symlinked target therefore cannot cause a half-write.
	for _, dropin := range rendered {
		dir := filepath.Dir(dropin.dst)
		if err := d.mkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create drop-in directory %s: %w", dir, err)
		}
		dirFD, openErr := d.openat(unix.AT_FDCWD, dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if openErr != nil {
			return fmt.Errorf("open drop-in directory %s: %w", dir, openErr)
		}
		if validateErr := validateDirectoryFD(d, dirFD, 0); validateErr != nil {
			_ = d.close(dirFD)
			return validateErr
		}
		name := filepath.Base(dropin.dst)
		existing, present, readErr := readManagedUnitAt(d, dirFD, 0, name)
		if readErr != nil {
			_ = d.close(dirFD)
			return readErr
		}
		modeCurrent := false
		if present {
			mode, modePresent, modeErr := managedUnitModeAt(d, dirFD, 0, name)
			if modeErr != nil {
				_ = d.close(dirFD)
				return modeErr
			}
			modeCurrent = modePresent && mode == 0o644
		}
		opened = append(opened, openedDropin{renderedSystemDropin: dropin, dirFD: dirFD, stale: !present || !bytes.Equal(existing, dropin.content) || !modeCurrent})
	}

	var failures []error
	unitChanged, oomdChanged, sysctlChanged := false, false, false
	for _, dropin := range opened {
		if !dropin.stale {
			d.logf("%s: up to date", dropin.dst)
			continue
		}
		changed, publishErr := publishManagedUnit(d, dropin.dirFD, 0, filepath.Base(dropin.dst), dropin.content)
		if publishErr != nil {
			d.logf("partial /etc install: %s failed: %v", dropin.dst, publishErr)
			failures = append(failures, fmt.Errorf("publish %s: %w", dropin.dst, publishErr))
			continue
		}
		if changed {
			d.logf("%s: updated", dropin.dst)
			unitChanged = unitChanged || dropin.unit
			oomdChanged = oomdChanged || dropin.oomd
			sysctlChanged = sysctlChanged || dropin.sysctl
		}
	}
	policyChanged, policyFailures := retireObsoleteOomdPolicy(d, uid)
	unitChanged = unitChanged || policyChanged || overridePending
	oomdChanged = oomdChanged || policyChanged || overridePending
	failures = append(failures, policyFailures...)
	// The reload comes before the systemd-oomd restart below: oomd takes its
	// per-unit policy from systemd when it starts.
	if unitChanged {
		if _, reloadErr := d.run([]string{"systemctl", "daemon-reload"}, nil); reloadErr != nil {
			d.logf("partial /etc install: systemctl daemon-reload failed: %v", reloadErr)
			failures = append(failures, fmt.Errorf("systemctl daemon-reload: %w", reloadErr))
		}
	}
	if overridePending {
		if err := verifyOomdOverride(d, uid); err != nil {
			d.logf("partial /etc install: %v", err)
			failures = append(failures, err)
		}
	}
	// A byte-identical file is not enough to skip activation: unlike
	// daemon-reload, a sysctl.d file only takes effect at boot or by an
	// explicit apply, so a prior `sysctl --system` failure (or a value later
	// changed out from under the file, e.g. by a reboot before this file
	// existed) must keep being retried on every run until the kernel's live
	// value actually matches.
	sysctlLive := true
	for _, dropin := range opened {
		if dropin.sysctl && !sysctlValueLive(d, dropin.content) {
			sysctlLive = false
			break
		}
	}
	if sysctlChanged || !sysctlLive {
		if _, sysctlErr := d.run([]string{"sysctl", "--system"}, nil); sysctlErr != nil {
			d.logf("partial /etc install: sysctl --system failed: %v", sysctlErr)
			failures = append(failures, fmt.Errorf("sysctl --system: %w", sysctlErr))
		} else {
			// The command exiting 0 is not proof the value we asked for is what
			// actually took effect: sysctl.d merge order lets a lexically-later
			// file (or /etc/sysctl.conf, applied last of all) silently override
			// ours. Read the kernel back so an override is reported as a real
			// activation failure instead of a fake pass.
			for _, dropin := range opened {
				if dropin.sysctl && !sysctlValueLive(d, dropin.content) {
					d.logf("partial /etc install: sysctl --system exited 0 but %s is still not live (likely overridden by a later sysctl.d file or /etc/sysctl.conf)", dropin.dst)
					failures = append(failures, fmt.Errorf("sysctl --system: %s not live after activation", dropin.dst))
				}
			}
		}
	}
	if oomdRestartNeeded(d, oomdChanged) {
		if _, restartErr := d.run([]string{"systemctl", "restart", "systemd-oomd"}, nil); restartErr != nil {
			d.logf("partial /etc install: systemctl restart systemd-oomd failed: %v", restartErr)
			failures = append(failures, fmt.Errorf("systemctl restart systemd-oomd: %w", restartErr))
		}
	}
	return errors.Join(failures...)
}

const dropinCurrent = "up to date"

// systemDropinState classifies one installed drop-in, including, for a sysctl
// file, whether the kernel has the value. It is the only such classification.
func systemDropinState(d installDeps, dropin renderedSystemDropin) string {
	info, err := d.lstat(dropin.dst)
	if errors.Is(err, fs.ErrNotExist) {
		return "missing"
	}
	if err != nil {
		return fmt.Sprintf("unevaluated (%v)", err)
	}
	if owner, ok := fileOwner(info); !ok || owner != 0 || !info.Mode().IsRegular() {
		return "foreign (not a regular root-owned file)"
	}
	content, err := d.readFile(dropin.dst)
	switch {
	case err != nil:
		return fmt.Sprintf("unevaluated (%v)", err)
	case !hasMarker(content, filepath.Base(dropin.dst)):
		return "foreign (not written by aira)"
	case !bytes.Equal(content, dropin.content) || !isCanonicalManagedMode(info.Mode()):
		return "stale"
	case dropin.sysctl && !sysctlValueLive(d, dropin.content):
		return "not applied (the kernel value differs or cannot be read)"
	}
	return dropinCurrent
}

func systemDropinsCurrent(d installDeps) bool {
	rendered, err := renderSystemDropins(d.etcRoot)
	if err != nil {
		return false
	}
	for _, dropin := range rendered {
		if systemDropinState(d, dropin) != dropinCurrent {
			return false
		}
	}
	return true
}

// sysctlValueLive reports whether the kernel's live value for the key a
// sysctl.d drop-in sets actually matches what the drop-in asks for. A written
// file alone proves nothing: sysctl.d is only applied at boot or by an
// explicit `sysctl --system`/`systemctl restart systemd-sysctl`, so a file
// that matches on disk can still be inert against the running kernel.
func sysctlValueLive(d installDeps, content []byte) bool {
	match := inotifyMaxUserInstancesRE.FindSubmatch(content)
	if match == nil {
		return false
	}
	live, err := d.readFile(procInotifyMaxUserInstances)
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(live)) == string(match[1])
}

// reportSystemDropins prints one line per drop-in, so that delegation, the
// inotify limit and the oomd settings are never judged as one.
func reportSystemDropins(d installDeps) {
	rendered, err := renderSystemDropins(d.etcRoot)
	if err != nil {
		d.logf("system drop-ins: unevaluated (%v)", err)
		return
	}
	for _, dropin := range rendered {
		d.logf("system drop-in %s: %s", dropin.dst, systemDropinState(d, dropin))
	}
}

const delegationDropinAsset = "assets/oomd/user-service-delegate.conf"

func delegationDropinCurrent(d installDeps) bool {
	rendered, err := renderSystemDropins(d.etcRoot)
	if err != nil {
		return false
	}
	for _, dropin := range rendered {
		if dropin.asset == delegationDropinAsset {
			return systemDropinState(d, dropin) == dropinCurrent
		}
	}
	// The delegation drop-in is a fixed, always-present entry in
	// systemDropins(); its absence here means that list was edited without
	// updating this lookup — treat as not current rather than panic/false.
	return false
}

const (
	enforcementActive       = "active"
	enforcementPending      = "pending re-login"
	enforcementNotInstalled = "not installed"
)

// memoryEnforcementState answers only whether the slice has the memory
// controller. Whether its live cap equals the declared one is a separate fact
// (readSliceLimits), and one that a re-login would not change.
func memoryEnforcementState(d installDeps, uid int) string {
	if userMemoryControllerDelegated(d, uid) {
		if cgroup, err := controlGroupPath(d, d.sliceUnit); err == nil {
			if _, readErr := readLiveLimit(d, filepath.Join(cgroup, "memory.max")); readErr == nil {
				return enforcementActive
			}
		}
	}
	if delegationDropinCurrent(d) {
		return enforcementPending
	}
	return enforcementNotInstalled
}

func lingerReport(d installDeps, uid int) string {
	out, err := d.run(timeoutArgv("loginctl", "show-user", strconv.Itoa(uid), "-p", "Linger", "--value"), nil)
	value := strings.TrimSpace(string(out))
	if err != nil || (value != "yes" && value != "no") {
		d.logf("linger: unevaluated (%v)", err)
		return "unevaluated"
	}
	status := map[bool]string{true: "on", false: "off"}[value == "yes"]
	d.logf("linger: %s", status)
	return status
}

func fileOwner(info os.FileInfo) (int, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(stat.Uid), true
}

func validateDirectoryFD(d installDeps, fd, uid int) error {
	var stat unix.Stat_t
	if err := d.fstat(fd, &stat); err != nil {
		return fmt.Errorf("stat user unit directory: %w", err)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errors.New("user unit path is not a directory")
	}
	if int(stat.Uid) != uid {
		return fmt.Errorf("user unit directory is owned by uid %d, want %d", stat.Uid, uid)
	}
	return nil
}

func validateRegularFD(d installDeps, fd, uid int, name string) error {
	var stat unix.Stat_t
	if err := d.fstat(fd, &stat); err != nil {
		return fmt.Errorf("stat %s: %w", name, err)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("refusing non-regular %s", name)
	}
	if int(stat.Uid) != uid {
		return fmt.Errorf("refusing %s owned by uid %d, want %d", name, stat.Uid, uid)
	}
	return nil
}

func openExistingUnitDirectory(d installDeps, unitDir string, uid int) (int, bool, error) {
	fd, err := d.openat(unix.AT_FDCWD, unitDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return -1, false, nil
	}
	if err != nil {
		return -1, false, fmt.Errorf("open user unit directory: %w", err)
	}
	if err := validateDirectoryFD(d, fd, uid); err != nil {
		_ = d.close(fd)
		return -1, false, err
	}
	return fd, true, nil
}

func readRegularUnitAt(d installDeps, dirfd, uid int, unit string, requireMarker bool) ([]byte, bool, error) {
	// O_NONBLOCK so a planted FIFO/device at a unit name returns a fd immediately
	// (then rejected by validateRegularFD) instead of blocking open() forever;
	// O_NOFOLLOW rejects symlinks but not FIFOs. Harmless on a regular file.
	fd, err := d.openat(dirfd, unit, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open %s without following links: %w", unit, err)
	}
	defer d.close(fd)
	if err := validateRegularFD(d, fd, uid, unit); err != nil {
		return nil, false, err
	}
	content, err := d.readFD(fd)
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", unit, err)
	}
	if requireMarker && !hasMarker(content, unit) {
		return nil, false, fmt.Errorf("refusing foreign marker-less unit %s", unit)
	}
	return content, true, nil
}

func readManagedUnitAt(d installDeps, dirfd, uid int, unit string) ([]byte, bool, error) {
	return readRegularUnitAt(d, dirfd, uid, unit, true)
}

func isCanonicalManagedMode(mode os.FileMode) bool {
	return mode.Perm() == 0o644 && mode&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0
}

func managedUnitModeAt(d installDeps, dirfd, uid int, unit string) (os.FileMode, bool, error) {
	fd, err := d.openat(dirfd, unit, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("open %s to verify mode: %w", unit, err)
	}
	defer d.close(fd)
	if err := validateRegularFD(d, fd, uid, unit); err != nil {
		return 0, false, err
	}
	var stat unix.Stat_t
	if err := d.fstat(fd, &stat); err != nil {
		return 0, false, fmt.Errorf("stat %s mode: %w", unit, err)
	}
	return os.FileMode(stat.Mode & 0o7777), true, nil
}

func publishManagedUnit(d installDeps, dirfd, uid int, unit string, wanted []byte) (bool, error) {
	existing, present, err := readManagedUnitAt(d, dirfd, uid, unit)
	if err != nil {
		return false, err
	}
	if present && bytes.Equal(existing, wanted) {
		mode, modePresent, modeErr := managedUnitModeAt(d, dirfd, uid, unit)
		if modeErr != nil {
			return false, modeErr
		}
		if modePresent && mode == 0o644 {
			return false, nil
		}
	}
	temp := fmt.Sprintf(".%s.tmp-%d-%d", unit, d.getpid(), d.now().UnixNano())
	fd, err := d.openat(dirfd, temp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return false, fmt.Errorf("create temporary %s: %w", unit, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = d.unlinkat(dirfd, temp, 0)
		}
	}()
	closed := false
	defer func() {
		if !closed {
			_ = d.close(fd)
		}
	}()
	if err := validateRegularFD(d, fd, uid, temp); err != nil {
		return false, err
	}
	if err := d.fchmod(fd, 0o644); err != nil {
		return false, fmt.Errorf("chmod temporary %s: %w", unit, err)
	}
	if err := d.writeFD(fd, wanted); err != nil {
		return false, fmt.Errorf("write temporary %s: %w", unit, err)
	}
	if err := d.fsync(fd); err != nil {
		return false, fmt.Errorf("fsync temporary %s: %w", unit, err)
	}
	if err := d.close(fd); err != nil {
		return false, fmt.Errorf("close temporary %s: %w", unit, err)
	}
	closed = true
	if err := d.renameat(dirfd, temp, dirfd, unit); err != nil {
		return false, fmt.Errorf("atomically publish %s: %w", unit, err)
	}
	cleanup = false
	if err := d.fsync(dirfd); err != nil {
		return false, fmt.Errorf("fsync user unit directory after %s: %w", unit, err)
	}
	return true, nil
}

func verifyActive(d installDeps, unit string) error {
	out, err := d.run([]string{"systemctl", "--user", "is-active", unit}, nil)
	if err != nil || strings.TrimSpace(string(out)) != "active" {
		if err == nil {
			err = fmt.Errorf("state is %q", strings.TrimSpace(string(out)))
		}
		return fmt.Errorf("%s is not active: %w", unit, err)
	}
	return nil
}

func verifyDaemonSocketIdentity(d installDeps, invoking daemon.Paths) error {
	runtimeDir := d.daemonRuntimeDir
	if runtimeDir == "" {
		out, err := d.run([]string{"systemctl", "--user", "show-environment"}, nil)
		if err != nil {
			return fmt.Errorf("read user-manager environment for daemon SocketPath: %w", err)
		}
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "XDG_RUNTIME_DIR=") {
				runtimeDir = strings.TrimPrefix(line, "XDG_RUNTIME_DIR=")
				break
			}
		}
	}
	if runtimeDir == "" {
		return errors.New("user-manager XDG_RUNTIME_DIR is unavailable; cannot verify daemon SocketPath identity")
	}
	home, err := installHome(d)
	if err != nil {
		return err
	}
	servicePaths, err := daemon.PathsFromEnvironment(invoking.StateHome, runtimeDir, home)
	if err != nil {
		return fmt.Errorf("resolve baked daemon SocketPath: %w", err)
	}
	if servicePaths.SocketPath != invoking.SocketPath {
		return fmt.Errorf("daemon SocketPath divergence: invoking client resolves %s but the user service resolves %s", invoking.SocketPath, servicePaths.SocketPath)
	}
	return nil
}

func verifyDaemonReachable(d installDeps, paths daemon.Paths) error {
	property := func(name string) (string, error) {
		out, err := d.run([]string{"systemctl", "--user", "show", "-p", name, "--value", d.daemonUnit}, nil)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(out)), nil
	}
	active, err := property("ActiveState")
	if err != nil || active != "active" {
		return fmt.Errorf("%s ActiveState=%q (want active): %v", d.daemonUnit, active, err)
	}
	sub, err := property("SubState")
	if err != nil || sub != "running" {
		return fmt.Errorf("%s SubState=%q (want running): %v", d.daemonUnit, sub, err)
	}
	mainValue, err := property("MainPID")
	mainPID, parseErr := strconv.Atoi(mainValue)
	if err != nil || parseErr != nil || mainPID <= 0 {
		return fmt.Errorf("%s MainPID=%q is unreadable: command=%v parse=%v", d.daemonUnit, mainValue, err, parseErr)
	}
	status := d.daemonStatus(paths)
	if !status.Running || !status.Ready || status.Lock.PID <= 0 {
		return fmt.Errorf("%s MainPID=%d but daemon status is not running and ready (lock PID=%d)", d.daemonUnit, mainPID, status.Lock.PID)
	}
	if mainPID != status.Lock.PID {
		return fmt.Errorf("%s MainPID=%d does not match daemon lock-holder PID=%d", d.daemonUnit, mainPID, status.Lock.PID)
	}
	return nil
}

func waitDaemonReachable(d installDeps, paths daemon.Paths) error {
	deadline := d.now().Add(5 * time.Second)
	var last error
	for {
		last = verifyDaemonReachable(d, paths)
		if last == nil {
			return nil
		}
		if !d.now().Before(deadline) {
			return last
		}
		d.sleep(25 * time.Millisecond)
	}
}

func controlGroupPath(d installDeps, unit string) (string, error) {
	out, err := d.run([]string{"systemctl", "--user", "show", "-p", "ControlGroup", "--value", unit}, nil)
	if err != nil {
		return "", fmt.Errorf("read %s ControlGroup: %w", unit, err)
	}
	relative := strings.TrimSpace(string(out))
	if relative == "" || !filepath.IsAbs(relative) || strings.Contains(relative, "..") {
		return "", fmt.Errorf("%s has invalid ControlGroup %q", unit, relative)
	}
	return filepath.Join(d.cgroupRoot, filepath.Clean(relative)), nil
}

func enableMemoryDelegation(d installDeps, parent string) error {
	controllers, err := d.readFile(filepath.Join(parent, "cgroup.controllers"))
	if err != nil {
		return fmt.Errorf("read cgroup.controllers: %w", err)
	}
	if !hasToken(controllers, "memory") {
		return errors.New("memory is absent from cgroup.controllers")
	}
	subtreePath := filepath.Join(parent, "cgroup.subtree_control")
	before, err := d.readFile(subtreePath)
	if err != nil {
		return fmt.Errorf("read cgroup.subtree_control: %w", err)
	}
	if !hasToken(before, "memory") {
		if err := d.writeFile(subtreePath, []byte("+memory\n"), 0); err != nil {
			return fmt.Errorf("write +memory to cgroup.subtree_control: %w", err)
		}
	}
	after, err := d.readFile(subtreePath)
	if err != nil {
		return fmt.Errorf("verify cgroup.subtree_control: %w", err)
	}
	if !hasToken(after, "memory") {
		return errors.New("memory missing from cgroup.subtree_control after enable")
	}
	return nil
}

func runStatus(d installDeps) error {
	d = fillInstallDeps(d)
	home, err := installHome(d)
	if err != nil {
		return err
	}
	uid := d.geteuid()
	// AIRA-121. The recorded mode comes FIRST, because every line below it
	// describes systemd units that ci-shim mode deliberately does not have -- so
	// an operator reading a shim box's status without this line would see a
	// screenful of absences and conclude the install had failed.
	reportInstallMode(d)
	reportCPUSlotsPerCoreStatus(d)
	reportClaudeUsageModStatus(d)
	reportBoardHooksStatus(d)
	if paths, pErr := d.daemonPaths(); pErr == nil {
		if record, ok := runner.ReadInstallModeRecord(runner.InstallModePathFor(paths.StateHome)); ok &&
			record.Mode != runner.ConfineModeShim && record.Capability["direct_slice_path"] != "" {
			reportDirectStatus(d, paths, record)
			return nil
		}
	}
	unitDir := filepath.Join(home, ".config", "systemd", "user")
	var content, anchorContent, daemonContent, whaleContent []byte
	var unitErr, anchorErr, daemonErr, whaleErr error
	if dirfd, present, openErr := openExistingUnitDirectory(d, unitDir, uid); openErr != nil {
		unitErr, anchorErr, daemonErr, whaleErr = openErr, openErr, openErr, openErr
	} else if !present {
		unitErr, anchorErr, daemonErr, whaleErr = fs.ErrNotExist, fs.ErrNotExist, fs.ErrNotExist, fs.ErrNotExist
	} else {
		var slicePresent, anchorPresent, daemonPresent, whalePresent bool
		content, slicePresent, unitErr = readRegularUnitAt(d, dirfd, uid, d.sliceUnit, true)
		anchorContent, anchorPresent, anchorErr = readRegularUnitAt(d, dirfd, uid, d.anchorUnit, true)
		daemonContent, daemonPresent, daemonErr = readRegularUnitAt(d, dirfd, uid, d.daemonUnit, true)
		whaleContent, whalePresent, whaleErr = readRegularUnitAt(d, dirfd, uid, "whale.slice", false)
		if unitErr == nil && !slicePresent {
			unitErr = fs.ErrNotExist
		}
		if anchorErr == nil && !anchorPresent {
			anchorErr = fs.ErrNotExist
		}
		if daemonErr == nil && !daemonPresent {
			daemonErr = fs.ErrNotExist
		}
		if whaleErr == nil && !whalePresent {
			whaleErr = fs.ErrNotExist
		}
		_ = d.close(dirfd)
	}
	unitPresent := unitErr == nil
	switch {
	case unitErr == nil:
		d.logf("unit: present (managed marker ok)")
	case errors.Is(unitErr, fs.ErrNotExist):
		d.logf("unit: absent")
	case strings.Contains(unitErr.Error(), "marker-less"):
		d.logf("unit: present (foreign/marker invalid)")
	default:
		d.logf("unit: unevaluated (%v)", unitErr)
	}

	sliceActive := statusActive(d, d.sliceUnit, "slice")
	_ = sliceActive
	// AIRA-412. Declared beside effective, for every limit the unit declares.
	reportSliceLimits(d, readSliceLimits(d, string(content)), true)
	reportSliceDropIns(d)
	// AIRA-120. Where the ceiling came from, beside what it is. Read only from the
	// managed unit that actually declares the cap, so a unit AIRA did not write
	// (or one written before this marker existed) reports unevaluated rather than
	// an invented "static".
	d.logf("slice ceiling source: %s", describeCeilingSource(parseInstalledValue(string(content), installedCeilingSourceRE)))
	d.logf("memory delegation: %s", memoryEnforcementState(d, uid))
	reportSystemDropins(d)
	reportOomdPolicy(d, uid)

	anchorBinary, binaryOK := parseAnchorBinary(anchorContent)
	if errors.Is(anchorErr, fs.ErrNotExist) {
		d.logf("anchor: absent")
	} else if anchorErr != nil {
		d.logf("anchor: unevaluated (%v)", anchorErr)
	} else {
		statusActive(d, d.anchorUnit, "anchor")
		switch {
		case !binaryOK:
			d.logf("anchor binary: unevaluated (ExecStart cannot be parsed)")
		default:
			if _, statErr := d.stat(anchorBinary); errors.Is(statErr, fs.ErrNotExist) {
				d.logf("anchor: points at a missing binary (re-run aira install)")
			} else if statErr != nil {
				d.logf("anchor binary: unevaluated (%v)", statErr)
			} else {
				d.logf("anchor binary: present (%s)", anchorBinary)
			}
		}
	}
	statusDaemonFacet(d, uid, daemonContent, daemonErr)

	whaleCapped := cappedWhaleContent(whaleContent)
	switch {
	case whaleErr != nil && !errors.Is(whaleErr, fs.ErrNotExist):
		d.logf("whale.slice coexistence: unevaluated (%v)", whaleErr)
	case whaleCapped && unitPresent && overcommitRecorded(content):
		d.logf("coexisting capped slices present; overcommit opt-in recorded")
	case whaleCapped && unitPresent:
		d.logf("coexisting capped slices present; overcommit opt-in not recorded")
	case whaleCapped:
		d.logf("whale.slice: capped; aira.slice not established; overcommit opt-in not recorded")
	default:
		if unitPresent && overcommitRecorded(content) {
			d.logf("whale.slice coexistence: none detected; overcommit opt-in recorded")
		} else {
			d.logf("whale.slice coexistence: none detected; overcommit opt-in not recorded")
		}
	}
	return nil
}

func statusActive(d installDeps, unit, label string) bool {
	out, err := d.run([]string{"systemctl", "--user", "is-active", unit}, nil)
	state := strings.TrimSpace(string(out))
	if state == "active" {
		d.logf("%s: active", label)
		return true
	}
	if state != "" {
		d.logf("%s: %s", label, state)
		return false
	}
	d.logf("%s: unevaluated (%v)", label, err)
	return false
}

func statusDaemonFacet(d installDeps, uid int, content []byte, unitErr error) {
	switch {
	case unitErr == nil:
		d.logf("daemon unit: present (managed marker ok)")
	case errors.Is(unitErr, fs.ErrNotExist):
		d.logf("daemon unit: absent")
	case strings.Contains(unitErr.Error(), "marker-less"):
		d.logf("daemon unit: present (foreign/marker invalid)")
	default:
		d.logf("daemon unit: unevaluated (%v)", unitErr)
	}
	active := statusProperty(d, d.daemonUnit, "ActiveState")
	sub := statusProperty(d, d.daemonUnit, "SubState")
	if active == "active" && sub == "running" {
		d.logf("daemon: active+running")
	} else {
		d.logf("daemon: ActiveState=%s SubState=%s", valueOrUnevaluated(active), valueOrUnevaluated(sub))
	}
	liveEnvironment, liveErr := d.run([]string{"systemctl", "--user", "show", "-p", "Environment", "--value", d.daemonUnit}, nil)
	reportDaemonMode(d, "daemon watchdog", "AIRA_DAEMON_WATCHDOG_MODE", string(liveEnvironment), liveErr, string(content))
	// AIRA-106. Reported beside the watchdog because an operator checking "is the
	// machine protected" must be able to see BOTH memory subsystems' modes, and
	// because an absent line here is what an older daemon unit looks like.
	reportDaemonMode(d, "daemon slice ceiling", "AIRA_DAEMON_SLICE_CEILING_MODE", string(liveEnvironment), liveErr, string(content))
	// AIRA-324. The pinned-job charge discount, mode and factor: an operator
	// checking whether enforce is on reads it here.
	reportDaemonMode(d, "daemon pin charge", "AIRA_DAEMON_PIN_CHARGE_MODE", string(liveEnvironment), liveErr, string(content))
	reportDaemonMode(d, "daemon pin charge factor", "AIRA_DAEMON_PIN_CHARGE_FACTOR", string(liveEnvironment), liveErr, string(content))
	// AIRA-350. The small-job lane: size and job maximum.
	reportDaemonMode(d, "daemon small-job lane", "AIRA_DAEMON_SMALL_LANE", string(liveEnvironment), liveErr, string(content))
	reportDaemonMode(d, "daemon small-job lane job max", "AIRA_DAEMON_SMALL_LANE_JOB_MAX", string(liveEnvironment), liveErr, string(content))
	paths, pathsErr := d.daemonPaths()
	if pathsErr != nil {
		d.logf("daemon reachable: unevaluated (%v)", pathsErr)
	} else if err := verifyDaemonReachable(d, paths); err != nil {
		d.logf("daemon reachable: no (%v)", err)
	} else {
		d.logf("daemon reachable: yes (MainPID matches lock-holder PID)")
	}
	lingerOut, lingerErr := d.run(timeoutArgv("loginctl", "show-user", strconv.Itoa(uid), "-p", "Linger", "--value"), nil)
	linger := strings.TrimSpace(string(lingerOut))
	if lingerErr != nil || (linger != "yes" && linger != "no") {
		d.logf("linger: unevaluated (%v)", lingerErr)
	} else {
		d.logf("linger: %s", map[bool]string{true: "on", false: "off"}[linger == "yes"])
	}
}

func statusProperty(d installDeps, unit, property string) string {
	out, err := d.run([]string{"systemctl", "--user", "show", "-p", property, "--value", unit}, nil)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func valueOrUnevaluated(value string) string {
	if value == "" {
		return "unevaluated"
	}
	return value
}

func parseAnchorBinary(content []byte) (string, bool) {
	for _, line := range strings.Split(string(content), "\n") {
		if !strings.HasPrefix(line, "ExecStart=") {
			continue
		}
		value := strings.TrimPrefix(line, "ExecStart=")
		if strings.HasPrefix(value, "\"") {
			end := strings.Index(value[1:], "\"")
			if end < 0 {
				return "", false
			}
			decoded, err := strconv.Unquote(value[:end+2])
			return decoded, err == nil && filepath.IsAbs(decoded)
		}
		path := strings.Fields(value)
		return first(path), len(path) > 0 && filepath.IsAbs(path[0])
	}
	return "", false
}

func first(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func argumentInvalid(message string) error { return fmt.Errorf("%s: %s", CodeArgumentInvalid, message) }
func unavailable(err error) error          { return fmt.Errorf("%s: %w", CodeUnavailable, err) }
func overcommitError() error {
	return fmt.Errorf("%s: capped whale.slice already exists; two independent caps can sum past physical RAM. Migrate legacy commands to aira confine for the safe end-state, or re-run with --allow-overcommit to acknowledge the interim risk", CodeOvercommit)
}
