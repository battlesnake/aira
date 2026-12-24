package install

import (
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// AIRA-412. The slice's limits are DECLARED by the managed unit and take effect
// in the kernel, and the two may legitimately differ: an operator resizes in
// steps, and a `systemctl set-property` drop-in outranks the unit. Such an
// in-between configuration is a named state here, never an install failure:
//
//	applied      the live value equals the declared one
//	pending      both are known and they differ
//	unevaluated  either one could not be established
const (
	limitApplied     = "applied"
	limitPending     = "pending"
	limitUnevaluated = "unevaluated"

	limitInfinity = int64(math.MaxInt64)
)

// sliceLimitFiles maps each limit the slice unit declares to the cgroup file
// that holds its effective value.
var sliceLimitFiles = []struct{ property, file string }{
	{"MemoryMax", "memory.max"},
	{"MemoryHigh", "memory.high"},
	{"MemorySwapMax", "memory.swap.max"},
}

type sliceLimit struct {
	property string
	declared string // as the unit writes it; "" when no declaration was read
	want     int64  // declared in bytes, meaningful only when wantOK
	wantOK   bool
	live     int64 // meaningful only when liveErr is nil
	liveErr  error
}

func (l sliceLimit) state() string {
	switch {
	case l.liveErr != nil || !l.wantOK:
		return limitUnevaluated
	case l.live == l.want:
		return limitApplied
	default:
		return limitPending
	}
}

func (l sliceLimit) String() string {
	declared, live := l.declared, ""
	if declared == "" {
		declared = "unevaluated (no declaration read from the managed unit)"
	} else if !l.wantOK {
		declared += " (not comparable)"
	}
	if l.liveErr != nil {
		live = fmt.Sprintf("unevaluated (%v)", l.liveErr)
	} else {
		live = formatLimit(l.live)
	}
	return fmt.Sprintf("slice limit %s: %s declared %s, live %s", l.state(), l.property, declared, live)
}

// readSliceLimits compares every limit unitText declares with the value the
// kernel holds for the slice's cgroup.
func readSliceLimits(d installDeps, unitText string) []sliceLimit {
	cgroup, cgroupErr := controlGroupPath(d, d.sliceUnit)
	limits := make([]sliceLimit, 0, len(sliceLimitFiles))
	for _, item := range sliceLimitFiles {
		limit := sliceLimit{property: item.property, liveErr: cgroupErr}
		limit.declared, _ = lastAssignment(unitText, item.property)
		limit.want, limit.wantOK = parseLimit(limit.declared)
		if cgroupErr == nil {
			limit.live, limit.liveErr = readLiveLimit(d, filepath.Join(cgroup, item.file))
		}
		limits = append(limits, limit)
	}
	return limits
}

func readLiveLimit(d installDeps, path string) (int64, error) {
	data, err := d.readFile(path)
	if err != nil {
		return 0, err
	}
	value, ok := parseLimit(strings.TrimSpace(string(data)))
	if !ok {
		return 0, fmt.Errorf("%s holds %q", path, strings.TrimSpace(string(data)))
	}
	return value, nil
}

// reportSliceLimits logs the limits (all of them, or only those not applied),
// each pending one with where its live value comes from, then an inert soft
// limit. It changes nothing: reverting an override is the operator's decision.
func reportSliceLimits(d installDeps, limits []sliceLimit, all bool) {
	overall := limitApplied
	for _, limit := range limits {
		state := limit.state()
		switch {
		case state == limitPending:
			d.logf("%s; %s", limit, liveLimitSource(d, limit))
			overall = limitPending
		case state == limitUnevaluated:
			d.logf("%s", limit)
			if overall == limitApplied {
				overall = limitUnevaluated
			}
		case all:
			d.logf("%s", limit)
		}
	}
	byName := map[string]sliceLimit{}
	for _, limit := range limits {
		byName[limit.property] = limit
	}
	maximum, high := byName["MemoryMax"], byName["MemoryHigh"]
	if maximum.wantOK && high.wantOK {
		reportInertSoftLimit(d, "declared", high.want, maximum.want)
	}
	if maximum.liveErr == nil && high.liveErr == nil {
		reportInertSoftLimit(d, "live", high.live, maximum.live)
	}
	d.logf("%s live limits: %s", d.sliceUnit, overall)
}

// reportInertSoftLimit flags a soft limit that can never act before the hard
// one. An unlimited soft limit is simply none, not an inert one.
func reportInertSoftLimit(d installDeps, label string, high, maximum int64) {
	if high != limitInfinity && high >= maximum {
		d.logf("%s MemoryHigh is inert: %s is not below MemoryMax %s, so nothing throttles before the hard limit",
			label, formatLimit(high), formatLimit(maximum))
	}
}

// sliceDropIns lists the drop-ins systemd applies to the slice, in the order it
// applies them. AIRA writes no drop-in for the slice (its limits are in the
// managed unit), so every one listed came from somewhere else.
func sliceDropIns(d installDeps) ([]string, error) {
	out, err := d.run([]string{"systemctl", "--user", "show", "-p", "DropInPaths", "--value", d.sliceUnit}, nil)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

func reportSliceDropIns(d installDeps) {
	paths, err := sliceDropIns(d)
	if err != nil {
		d.logf("%s drop-ins: unevaluated (%v)", d.sliceUnit, err)
		return
	}
	for _, path := range paths {
		d.logf("%s drop-in not written by aira: %s", d.sliceUnit, path)
	}
}

// liveLimitSource says which drop-in a differing live value comes from. It
// names paths only, never file contents, and does not guess: a drop-in it
// cannot read, or one that asks for another value, is reported as such.
func liveLimitSource(d installDeps, limit sliceLimit) string {
	paths, err := sliceDropIns(d)
	if err != nil {
		return fmt.Sprintf("source unevaluated (%v)", err)
	}
	for i := len(paths) - 1; i >= 0; i-- { // the last assignment wins
		content, readErr := d.readFile(paths[i])
		if readErr != nil {
			return fmt.Sprintf("source unevaluated (cannot read drop-in %s)", paths[i])
		}
		value, set := lastAssignment(string(content), limit.property)
		if !set {
			continue
		}
		if parsed, ok := parseLimit(value); ok && parsed == limit.live {
			return "set by drop-in " + paths[i]
		}
		return fmt.Sprintf("drop-in %s sets it, but not to the live value", paths[i])
	}
	return "no drop-in sets it"
}

// lastAssignment returns the effective (last) value unit text assigns to a
// property, and whether it assigns one at all.
func lastAssignment(content, property string) (string, bool) {
	expression := regexp.MustCompile(`(?m)^[ \t]*` + regexp.QuoteMeta(property) + `[ \t]*=(.*)$`)
	matches := expression.FindAllStringSubmatch(content, -1)
	if len(matches) == 0 {
		return "", false
	}
	return strings.TrimSpace(matches[len(matches)-1][1]), true
}

// parseLimit reads a memory limit as systemd units and cgroup files write it: a
// byte count with an optional K, M, G or T suffix, or unlimited. Any other form
// (a percentage, a fraction) reports not-ok rather than an invented number.
func parseLimit(value string) (int64, bool) {
	if value == "infinity" || value == "max" {
		return limitInfinity, true
	}
	shift := 0
	if value != "" {
		if i := strings.IndexByte("KMGT", value[len(value)-1]); i >= 0 {
			shift, value = 10*(i+1), value[:len(value)-1]
		}
	}
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil || number < 0 || number > math.MaxInt64>>shift {
		return 0, false
	}
	return number << shift, true
}

func formatLimit(value int64) string {
	if value == limitInfinity {
		return "infinity"
	}
	return formatCeilingBytes(value)
}
