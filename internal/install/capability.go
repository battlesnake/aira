package install

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// CapabilityReport records the facts an install-mode decision is made from,
// SEPARATELY. Each field is an established fact or an explicit "unevaluated:
// <reason>"; none is a blended boolean, because the report is printed to an
// operator and recorded durably in install-mode.json, and a blob cannot be
// argued with later.
type CapabilityReport struct {
	// SystemdUserManager is "reachable" | "absent" | "unreachable: <reason>" |
	// "unevaluated: <reason>".
	SystemdUserManager   string
	CgroupV2Unified      string
	OwnCgroupPath        string
	OwnCgroupMemoryMax   string
	DirectSlicePath      string
	DirectSliceReady     string
	DirectSliceMemoryMax string
	MemTotalBytes        int64
}

// The four values SystemdUserManager can take, as prefixes.
const (
	systemdReachable   = "reachable"
	systemdAbsent      = "absent"
	systemdUnreachable = "unreachable: "
	systemdUnevaluated = "unevaluated: "

	directSliceReady  = "ready"
	directSliceAbsent = "absent"
	directUnusable    = "unusable: "
)

// systemdRunningStates are the answers `systemctl --user is-system-running`
// gives when a user manager ANSWERED as live and accepting unit operations.
// `degraded` exits 1 and `starting` exits 1, and both are a live manager; `offline`
// (returned inside containers/chroots or without a D-Bus user session) and
// `stopping` are NOT reachable managers and must resolve as unreachable.
//
// AIRA-121 gate condition C7: exit status cannot carry this distinction at all,
// because timeoutArgv wraps the probe as `timeout 10s systemctl ...`. A missing
// systemctl surfaces as `timeout` exiting 127, not as an exec lookup error, and
// in a distroless image `timeout` itself is missing. Absence is therefore
// established BEFORE the run, through the lookPath seam, and the run's own
// result only ever distinguishes reachable from unreachable.
var systemdRunningStates = map[string]bool{
	"running": true, "degraded": true, "starting": true, "initializing": true,
	"maintenance": true,
}

// ProbeCapability answers, without writing anything anywhere, whether this box
// can run the real install (via systemd or a pre-delegated direct cgroup v2
// slice).
//
// Deliberately NOT probed: an actual cgroup mkdir. A write probe would be the
// only conclusive test of delegation, but it is intrusive (it creates a
// directory in someone else's cgroup tree), and it would have to be undone on a
// path where the undo can fail. So cgroup.controllers, cgroup.subtree_control,
// memory.max, and write access bits are checked read-only; nothing is written.
func ProbeCapability(d installDeps) CapabilityReport {
	report := CapabilityReport{}
	report.SystemdUserManager = probeSystemdUserManager(d)
	report.CgroupV2Unified, report.OwnCgroupPath, report.OwnCgroupMemoryMax = probeOwnCgroup(d)
	report.DirectSlicePath, report.DirectSliceReady, report.DirectSliceMemoryMax = probeDirectSlice(d, report)
	if meminfo, err := d.readFile("/proc/meminfo"); err == nil {
		report.MemTotalBytes = parseMemTotalKB(meminfo) * 1024
	}
	return report
}

func probeSystemdUserManager(d installDeps) string {
	// The two lookups run BEFORE the command, and in this order, so each absence
	// is reported as itself rather than as whatever exit status the wrapper
	// happens to produce.
	if _, err := d.lookPath("timeout"); err != nil {
		return systemdUnevaluated + "timeout(1) is absent, so the systemd probe cannot be bounded and is not run (a hung D-Bus must never hang a docker build)"
	}
	if _, err := d.lookPath("systemctl"); err != nil {
		return systemdAbsent
	}
	output, err := d.run(timeoutArgv("systemctl", "--user", "is-system-running"), nil)
	answer := strings.TrimSpace(string(output))
	if systemdRunningStates[answer] {
		return systemdReachable
	}
	if err != nil {
		detail := err.Error()
		if answer != "" {
			detail = answer + " (" + detail + ")"
		}
		return systemdUnreachable + detail
	}
	if answer == "" {
		return systemdUnreachable + "systemctl --user is-system-running produced no answer"
	}
	return systemdUnreachable + "systemctl --user is-system-running answered " + strconv.Quote(answer)
}

// probeOwnCgroup reads this process's own cgroup and its memory.max. Read-only
// throughout. The memory.max value feeds the shim ledger budget (requirement 4);
// the controller list is evidence only.
func probeOwnCgroup(d installDeps) (unified, ownPath, ownMax string) {
	root := d.cgroupRoot
	if root == "" {
		root = cgroupRoot
	}
	controllers, err := d.readFile(filepath.Join(root, "cgroup.controllers"))
	switch {
	case err != nil:
		unified = "absent"
	case strings.TrimSpace(string(controllers)) == "":
		unified = "present"
	default:
		unified = "present"
	}
	self, err := d.readFile("/proc/self/cgroup")
	if err != nil {
		return unified, "", systemdUnevaluated + "read /proc/self/cgroup: " + err.Error()
	}
	relative := parseUnifiedCgroupLine(string(self))
	if relative == "" {
		return unified, "", systemdUnevaluated + "/proc/self/cgroup has no unified (0::) entry"
	}
	ownPath = relative
	data, err := d.readFile(filepath.Join(root, strings.TrimPrefix(relative, "/"), "memory.max"))
	if err != nil {
		return unified, ownPath, systemdUnevaluated + "read memory.max: " + err.Error()
	}
	return unified, ownPath, strings.TrimSpace(string(data))
}

// parseUnifiedCgroupLine returns the cgroup-v2 relative path from
// /proc/self/cgroup, i.e. the part after "0::". Empty when there is no unified
// entry (a cgroup-v1-only host).
func parseUnifiedCgroupLine(content string) string {
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, "0::") {
			path := strings.TrimSpace(strings.TrimPrefix(line, "0::"))
			if path == "" {
				return "/"
			}
			return path
		}
	}
	return ""
}

// ownCgroupDir turns a recorded /proc/self/cgroup relative path into the
// absolute cgroupfs directory to read. Under cgroupns=private -- the normal
// container case -- the relative path is "/", which IS the mount root and is the
// container's own cgroup as seen from inside the namespace.
//
// An EMPTY relative path is different in kind: it means probeOwnCgroup could not
// establish this process's cgroup at all (no /proc/self/cgroup, or no unified
// 0:: entry on a cgroup-v1-only host). That is answered with "" -- no recorded
// path -- rather than with the mount root, so the daemon reads no cgroup at all
// instead of a guessed one that is not known to be ours.
func ownCgroupDir(root, relative string) string {
	relative = strings.TrimSpace(relative)
	if relative == "" {
		return ""
	}
	if root == "" {
		root = cgroupRoot
	}
	if relative == "/" {
		return root
	}
	return filepath.Join(root, strings.TrimPrefix(relative, "/"))
}

// probeDirectSlice checks read-only whether a writable, delegated cgroup v2
// `aira.slice` already exists along this process's cgroup ancestry (e.g. inside
// a container whose root entrypoint set up cgroup v2 delegation before dropping
// to an unprivileged user).
func probeDirectSlice(d installDeps, report CapabilityReport) (slicePath, ready, memMax string) {
	if report.CgroupV2Unified != "present" || report.OwnCgroupPath == "" || strings.HasPrefix(report.OwnCgroupPath, systemdUnevaluated) {
		return "", directSliceAbsent, ""
	}
	root := d.cgroupRoot
	if root == "" {
		root = cgroupRoot
	}
	rootClean := filepath.Clean(root)
	ownDir := filepath.Clean(ownCgroupDir(rootClean, report.OwnCgroupPath))
	if ownDir == "" || !pathWithinBase(rootClean, ownDir) {
		return "", directSliceAbsent, ""
	}
	for cursor := ownDir; pathWithinBase(rootClean, cursor); cursor = filepath.Dir(cursor) {
		var candidates []string
		if filepath.Base(cursor) == defaultSliceUnit {
			candidates = append(candidates, cursor)
		}
		candidates = append(candidates, filepath.Join(cursor, defaultSliceUnit))
		for _, candidate := range candidates {
			info, err := d.stat(candidate)
			if err == nil && info.IsDir() {
				slicePath = filepath.Clean(candidate)
				break
			}
		}
		if slicePath != "" || cursor == rootClean {
			break
		}
	}
	if slicePath == "" {
		return "", directSliceAbsent, ""
	}
	subtreeData, err := d.readFile(filepath.Join(slicePath, "cgroup.subtree_control"))
	if err != nil {
		return slicePath, directUnusable + "read cgroup.subtree_control: " + err.Error(), ""
	}
	if !hasToken(subtreeData, "memory") {
		return slicePath, directUnusable + "cgroup.subtree_control lacks +memory", ""
	}
	memData, err := d.readFile(filepath.Join(slicePath, "memory.max"))
	if err != nil {
		return slicePath, directUnusable + "read memory.max: " + err.Error(), ""
	}
	memMax = strings.TrimSpace(string(memData))
	if memMax == "max" {
		if err := d.accessWritable(filepath.Join(slicePath, "memory.max")); err != nil {
			return slicePath, directUnusable + `memory.max is unbounded ("max") and not writable: ` + err.Error(), memMax
		}
	} else {
		bytes, parseErr := strconv.ParseInt(memMax, 10, 64)
		if parseErr != nil || bytes <= 0 {
			return slicePath, directUnusable + "invalid memory.max " + strconv.Quote(memMax), memMax
		}
		if bytes < int64(minimumCeilingGiB)<<30 {
			return slicePath, fmt.Sprintf("%smemory.max is %s, below %dG floor", directUnusable, formatCeilingBytes(bytes), minimumCeilingGiB), memMax
		}
	}
	if err := d.accessWritable(slicePath); err != nil {
		return slicePath, directUnusable + slicePath + " is not writable: " + err.Error(), memMax
	}
	sliceProcs := filepath.Join(slicePath, "cgroup.procs")
	if err := d.accessWritable(sliceProcs); err != nil {
		return slicePath, directUnusable + sliceProcs + " is not writable: " + err.Error(), memMax
	}
	if ownDir != slicePath {
		common := commonAncestorDir(ownDir, slicePath, rootClean)
		commonProcs := filepath.Join(common, "cgroup.procs")
		if err := d.accessWritable(commonProcs); err != nil {
			return slicePath, directUnusable + "common ancestor " + commonProcs + " is not writable: " + err.Error(), memMax
		}
	}
	return slicePath, directSliceReady, memMax
}

func pathWithinBase(base, candidate string) bool {
	base = filepath.Clean(base)
	candidate = filepath.Clean(candidate)
	if base == candidate {
		return true
	}
	prefix := strings.TrimRight(base, string(filepath.Separator)) + string(filepath.Separator)
	return strings.HasPrefix(candidate, prefix)
}

func commonAncestorDir(a, b, root string) string {
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	root = filepath.Clean(root)
	for cursor := a; pathWithinBase(root, cursor); cursor = filepath.Dir(cursor) {
		if pathWithinBase(cursor, b) {
			return cursor
		}
		if cursor == root {
			break
		}
	}
	return root
}
