package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// AIRA-421 stage 1: an observer on the 30s auto-resize pass. It logs, for every
// job scope, the CPU it used, the time it waited for a CPU and its cpu.weight,
// plus the class (light or heavy) each of two candidate signals would give it.
// It writes no cgroup file: the log is the evidence the stage 2 rule is chosen
// from. Spec: docs/plans/2026-12-26-cpu-weight-from-measurement.md, section 4.
//
// covers: AIRA-421

type cpuWeightMode string

const (
	cpuWeightOff     cpuWeightMode = "off"
	cpuWeightObserve cpuWeightMode = "observe"
)

const (
	cpuWeightUseBar        = 0.20 // light -> heavy, signal "use"
	cpuWeightDemandBar     = 0.40 // light -> heavy, signal "demand" (use + wait)
	cpuWeightServiceFactor = 2    // both bars, for a --service job
	cpuWeightQuietUse      = 0.15 // a heavy pass below this is quiet
	cpuWeightQuietPasses   = 4    // consecutive quiet passes: heavy -> light
	cpuWeightSummaryPasses = 20
)

func cpuWeightModeFromEnv() (cpuWeightMode, error) {
	switch mode := cpuWeightMode(strings.TrimSpace(os.Getenv("AIRA_DAEMON_CPU_WEIGHT"))); mode {
	case "":
		return cpuWeightObserve, nil
	case cpuWeightOff, cpuWeightObserve:
		return mode, nil
	default:
		return "", fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_CPU_WEIGHT must be off or observe")
	}
}

// readScopeCPUWaitUsec reads the time in which at least one task of the scope was
// ready to run but had no CPU: the "some" line's total in cpu.pressure.
func readScopeCPUWaitUsec(dir string) (int64, bool) {
	data, err := os.ReadFile(filepath.Join(dir, "cpu.pressure"))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "some" {
			continue
		}
		for _, field := range fields[1:] {
			if total, found := strings.CutPrefix(field, "total="); found {
				value, err := strconv.ParseInt(total, 10, 64)
				return value, err == nil && value >= 0
			}
		}
	}
	return 0, false
}

func readScopeCPUWeight(dir string) (int64, bool) {
	data, err := os.ReadFile(filepath.Join(dir, "cpu.weight"))
	if err != nil {
		return 0, false
	}
	value, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	return value, err == nil && value >= 0
}

// cpuWeightCounter is one cumulative microsecond counter as read in one pass.
type cpuWeightCounter struct {
	usec int64
	ok   bool
}

// since is the growth over the previous pass; not established when either read
// failed or the counter went backwards.
func (c cpuWeightCounter) since(prev cpuWeightCounter) (int64, bool) {
	return c.usec - prev.usec, c.ok && prev.ok && c.usec >= prev.usec
}

type cpuWeightReading struct {
	scope       autoResizeCandidate
	usage, wait cpuWeightCounter
	weight      int64
	weightOK    bool
}

// readCPUWeightScope completes one scope's reading in Phase 2 of the pass. live is
// false when the scope directory has gone: the job ended, so nothing is unevaluated.
func readCPUWeightScope(c autoResizeCandidate, usageUsec int64, usageOK bool, deps autoResizeDeps) (reading cpuWeightReading, live bool) {
	r := cpuWeightReading{scope: c, usage: cpuWeightCounter{usageUsec, usageOK}}
	r.wait.usec, r.wait.ok = deps.readScopeCPUWaitUsec(c.dir)
	r.weight, r.weightOK = deps.readScopeCPUWeight(c.dir)
	if !r.usage.ok || !r.wait.ok || !r.weightOK {
		if _, err := os.Stat(c.dir); errors.Is(err, fs.ErrNotExist) {
			return cpuWeightReading{}, false
		}
	}
	return r, true
}

// cpuWeightClass is one signal's class for one scope. quiet counts consecutive
// quiet passes and is zero while light. The zero value is a job at first sight.
type cpuWeightClass struct {
	heavy bool
	quiet int
}

func (c cpuWeightClass) String() string {
	if c.heavy {
		return "heavy"
	}
	return "light"
}

// weight is what enforcing the class would write.
func (c cpuWeightClass) weight() int {
	if c.heavy {
		return 10
	}
	return 100
}

// step is the rule for one judged pass. Demotion reads the signal; promotion reads
// CPU used alone, because waiting is itself inflated by a low weight.
func (c cpuWeightClass) step(signal, bar, use float64) (next cpuWeightClass, changed bool) {
	switch {
	case !c.heavy:
		next.heavy = signal >= bar
	case use >= cpuWeightQuietUse:
		next.heavy = true
	case c.quiet+1 < cpuWeightQuietPasses:
		next = cpuWeightClass{heavy: true, quiet: c.quiet + 1}
	}
	return next, next.heavy != c.heavy
}

type cpuWeightScope struct {
	at              time.Time
	usage, wait     cpuWeightCounter
	byUse, byDemand cpuWeightClass
}

// cpuWeightObserver holds the rule state per scope, and the health counters of the
// current summary window. Its zero value is ready to use.
type cpuWeightObserver struct {
	scopes map[string]cpuWeightScope

	passes, scopePasses, firstSight, unevaluated int
	maxReadPhase                                 time.Duration
}

// pass judges and logs one pass. A scope absent from readings loses its state.
func (o *cpuWeightObserver) pass(readings []cpuWeightReading, now time.Time, readPhase time.Duration, logf func(string, ...any)) {
	scopes := make(map[string]cpuWeightScope, len(readings))
	for _, r := range readings {
		prev, seen := o.scopes[r.scope.scopeID]
		scopes[r.scope.scopeID] = o.observe(r, prev, seen, now, logf)
	}
	o.scopes = scopes

	o.passes++
	o.maxReadPhase = max(o.maxReadPhase, readPhase)
	if o.passes == cpuWeightSummaryPasses {
		logf("aira daemon: cpu-weight (observe): summary passes=%d scope_passes=%d first_sight=%d unevaluated=%d max_pass_ms=%d",
			o.passes, o.scopePasses, o.firstSight, o.unevaluated, o.maxReadPhase.Milliseconds())
		*o = cpuWeightObserver{scopes: scopes}
	}
}

func (o *cpuWeightObserver) observe(r cpuWeightReading, prev cpuWeightScope, seen bool, now time.Time, logf func(string, ...any)) cpuWeightScope {
	next := cpuWeightScope{at: now, usage: r.usage, wait: r.wait, byUse: prev.byUse, byDemand: prev.byDemand}
	seconds := now.Sub(prev.at).Seconds()
	usedUsec, useOK := r.usage.since(prev.usage)
	waitedUsec, waitOK := r.wait.since(prev.wait)
	useOK, waitOK = useOK && seconds > 0, waitOK && seconds > 0
	rate := func(usec int64) float64 { return float64(usec) / 1e6 / seconds }
	use := rate(usedUsec)

	var useChanged, demandChanged bool
	useClass, demandClass := "-", "-"
	if !r.scope.isWorker {
		o.scopePasses++
		if !seen {
			o.firstSight++
		} else if !useOK || !waitOK {
			o.unevaluated++
		}
		factor := 1.0
		if r.scope.service {
			factor = cpuWeightServiceFactor
		}
		// An unevaluated pass keeps the class and restarts the quiet count.
		next.byUse.quiet, next.byDemand.quiet = 0, 0
		if useOK {
			next.byUse, useChanged = prev.byUse.step(use, factor*cpuWeightUseBar, use)
		}
		if useOK && waitOK {
			next.byDemand, demandChanged = prev.byDemand.step(rate(usedUsec+waitedUsec), factor*cpuWeightDemandBar, use)
		}
		useClass, demandClass = next.byUse.String(), next.byDemand.String()
	}

	text := func(value string, ok bool) string {
		if !ok {
			return "unevaluated"
		}
		return value
	}
	actual := text(strconv.FormatInt(r.weight, 10), r.weightOK)
	rates := fmt.Sprintf("use=%s wait=%s", text(fmt.Sprintf("%.2f", use), useOK), text(fmt.Sprintf("%.2f", rate(waitedUsec)), waitOK))
	age := int64(now.Sub(r.scope.grantedAt).Seconds())
	service := 0
	if r.scope.service {
		service = 1
	}
	worker := 0
	if r.scope.isWorker {
		worker = 1
	}
	logf("aira daemon: cpu-weight (observe): sample scope=%s worker=%d service=%d age=%ds actual=%s %s by_use=%s by_demand=%s",
		r.scope.scopeID, worker, service, age, actual, rates, useClass, demandClass)
	for _, change := range []struct {
		signal  string
		class   cpuWeightClass
		changed bool
	}{{"use", next.byUse, useChanged}, {"demand", next.byDemand, demandChanged}} {
		if change.changed {
			logf("aira daemon: cpu-weight (observe): would set scope=%s signal=%s to=%s weight=%d actual=%s %s age=%ds service=%d",
				r.scope.scopeID, change.signal, change.class, change.class.weight(), actual, rates, age, service)
		}
	}
	return next
}
