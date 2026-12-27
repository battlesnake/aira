package install

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
)

// Earlier versions of `aira install` wrote two drop-ins that made systemd-oomd
// kill on memory pressure across the whole user slice, where agent sessions
// live. Nothing writes them any more; this file retires the ones already on
// disk and says truthfully whether they are gone (AIRA-414).

// retiredOomdSuffix takes a drop-in out of systemd's view (only *.conf is read)
// in one atomic rename, and leaves the evidence that lets status tell "removed"
// from "never installed".
const retiredOomdSuffix = ".retired-by-aira"

type oomdPolicyState string

const (
	oomdPolicyPresent     oomdPolicyState = "present-obsolete"
	oomdPolicyRemoved     oomdPolicyState = "removed"
	oomdPolicyNever       oomdPolicyState = "never-installed"
	oomdPolicyUnevaluated oomdPolicyState = "unevaluated"
)

func obsoleteOomdDropins(etcRoot string, uid int) []string {
	return []string{
		filepath.Join(etcRoot, "systemd/system/user@.service.d/50-aira-oomd.conf"),
		filepath.Join(etcRoot, "systemd/system", fmt.Sprintf("user-%d.slice.d", uid), "50-aira-oomd.conf"),
	}
}

// withObsoleteOomdDropin calls found with the open directory of path when path
// is a drop-in AIRA wrote: regular, root-owned, marker on the first line. An
// absent file or directory is not an error; a file that fails the test is.
func withObsoleteOomdDropin(d installDeps, path string, found func(dirFD int) error) error {
	dirFD, present, err := openExistingUnitDirectory(d, filepath.Dir(path), 0)
	if err != nil || !present {
		return err
	}
	defer d.close(dirFD)
	if _, present, err = readManagedUnitAt(d, dirFD, 0, filepath.Base(path)); err != nil || !present {
		return err
	}
	return found(dirFD)
}

// retireObsoleteOomdPolicy renames the old drop-ins away. changed reports that
// systemd must reread its units and systemd-oomd must be told: a file was
// retired now, or an earlier reload failed (or could not be ruled out) and
// systemd may still hold one.
func retireObsoleteOomdPolicy(d installDeps, uid int) (changed bool, failures []error) {
	for _, path := range obsoleteOomdDropins(d.etcRoot, uid) {
		err := withObsoleteOomdDropin(d, path, func(dirFD int) error {
			name := filepath.Base(path)
			if err := d.renameat(dirFD, name, dirFD, name+retiredOomdSuffix); err != nil {
				return err
			}
			changed = true
			d.logf("%s: obsolete systemd-oomd kill policy removed (kept as %s%s)", path, name, retiredOomdSuffix)
			return d.fsync(dirFD)
		})
		if err != nil {
			d.logf("partial /etc install: obsolete drop-in %s not removed: %v", path, err)
			failures = append(failures, fmt.Errorf("remove obsolete %s: %w", path, err))
		}
	}
	live, err := readLiveOomdPolicy(d, uid)
	return changed || live.holdsObsolete || err != nil, failures
}

// liveOomdPolicy is what systemd itself holds for the two units an agent session
// runs under, whoever configured it.
type liveOomdPolicy struct {
	summary       string // "user-1000.slice=auto user@1000.service=kill"
	kills         bool
	holdsObsolete bool
	service       string   // the value for user@<uid>.service alone
	serviceFiles  []string // the files systemd built that unit from, in the order it applied them
}

func readLiveOomdPolicy(d installDeps, uid int) (liveOomdPolicy, error) {
	units := []string{fmt.Sprintf("user-%d.slice", uid), fmt.Sprintf("user@%d.service", uid)}
	argv := append([]string{"systemctl", "show", "-p", "Id", "-p", "ManagedOOMMemoryPressure", "-p", "FragmentPath", "-p", "DropInPaths"}, units...)
	out, err := d.run(timeoutArgv(argv[0], argv[1:]...), nil)
	if err != nil {
		return liveOomdPolicy{}, fmt.Errorf("ask systemd for the live oomd policy: %w", err)
	}
	pressure := map[string]string{}
	var live liveOomdPolicy
	for _, block := range strings.Split(string(out), "\n\n") {
		properties := map[string]string{}
		for _, line := range strings.Split(block, "\n") {
			if key, value, ok := strings.Cut(line, "="); ok {
				properties[key] = strings.TrimSpace(value)
			}
		}
		pressure[properties["Id"]] = properties["ManagedOOMMemoryPressure"]
		if properties["Id"] == units[1] {
			live.service = properties["ManagedOOMMemoryPressure"]
			live.serviceFiles = strings.Fields(properties["FragmentPath"] + " " + properties["DropInPaths"])
		}
		for _, loaded := range strings.Fields(properties["DropInPaths"]) {
			for _, obsolete := range obsoleteOomdDropins(d.etcRoot, uid) {
				live.holdsObsolete = live.holdsObsolete || loaded == obsolete
			}
		}
	}
	values := make([]string, 0, len(units))
	for _, unit := range units {
		if pressure[unit] == "" {
			return liveOomdPolicy{}, fmt.Errorf("systemd reported no ManagedOOMMemoryPressure for %s", unit)
		}
		live.kills = live.kills || pressure[unit] == "kill"
		values = append(values, unit+"="+pressure[unit])
	}
	live.summary = strings.Join(values, " ")
	return live, nil
}

// evaluateOomdPolicy says whether the policy an earlier AIRA installed is still
// there. Anything that could hide it is unevaluated, never "removed".
func evaluateOomdPolicy(d installDeps, uid int, live liveOomdPolicy, liveErr error) (oomdPolicyState, string) {
	present, retired := []string(nil), false
	unknown := []error(nil)
	if liveErr != nil {
		unknown = append(unknown, liveErr)
	}
	for _, path := range obsoleteOomdDropins(d.etcRoot, uid) {
		if err := withObsoleteOomdDropin(d, path, func(int) error {
			present = append(present, path)
			return nil
		}); err != nil {
			unknown = append(unknown, fmt.Errorf("%s: %w", path, err))
		}
		if _, err := d.lstat(path + retiredOomdSuffix); err == nil {
			retired = true
		} else if !errors.Is(err, fs.ErrNotExist) {
			unknown = append(unknown, err)
		}
	}
	switch {
	case len(present) > 0:
		return oomdPolicyPresent, strings.Join(present, ", ")
	case live.holdsObsolete:
		return oomdPolicyPresent, "the file is gone but systemd still has it loaded"
	case len(unknown) > 0:
		return oomdPolicyUnevaluated, strings.ReplaceAll(errors.Join(unknown...).Error(), "\n", "; ")
	case retired:
		return oomdPolicyRemoved, ""
	default:
		return oomdPolicyNever, ""
	}
}

// reportOomdPolicy prints whether systemd-oomd can kill agent sessions, and on
// whose instruction. Shared by the install summary and --status.
func reportOomdPolicy(d installDeps, uid int) {
	live, liveErr := readLiveOomdPolicy(d, uid)
	state, detail := evaluateOomdPolicy(d, uid, live, liveErr)
	switch state {
	case oomdPolicyPresent:
		d.logf("aira oomd kill policy: %s (%s): it can kill whole agent sessions; run 'sudo aira install' to remove it", state, detail)
	case oomdPolicyUnevaluated:
		d.logf("aira oomd kill policy: %s (%s)", state, detail)
	default:
		d.logf("aira oomd kill policy: %s", state)
	}
	reportOomdOverride(d, live)
	if liveErr != nil {
		d.logf("live oomd pressure policy: unevaluated (%v)", liveErr)
		return
	}
	oomd := systemdOomdState(d)
	d.logf("live oomd pressure policy: %s; systemd-oomd: %s", live.summary, valueOrUnevaluated(oomd))
	if live.kills && (state == oomdPolicyRemoved || state == oomdPolicyNever) {
		d.logf("note: the live 'kill' above was not set by aira; while systemd-oomd runs it can kill agent sessions on memory pressure; 'sudo aira install' overrides it for user@.service")
	}
}

// oomdOverrideDropin turns off the distribution's own pressure kill (AIRA-424).
// It is not in systemDropins because a machine without such a policy does not
// get it. systemd applies drop-ins in order of file name, wherever they are, so
// the name must sort after the distribution's 10-oomd-user-service-defaults.conf.
func oomdOverrideDropin(etcRoot string) systemDropin {
	return systemDropin{
		asset: "assets/oomd/user-service-no-oomd-kill.conf",
		dst:   filepath.Join(etcRoot, "systemd/system/user@.service.d/90-aira-no-oomd-kill.conf"),
		oomd:  true, unit: true,
	}
}

var oomdPressureModeRE = regexp.MustCompile(`(?m)^[ \t]*ManagedOOMMemoryPressure[ \t]*=[ \t]*(\S*)`)

// oomdPressureSetter returns the last of files that sets the pressure mode, and
// the mode. A file deleted since systemd read it sets nothing.
func oomdPressureSetter(d installDeps, files []string) (path, mode string, err error) {
	for _, file := range files {
		content, readErr := d.readFile(file)
		if errors.Is(readErr, fs.ErrNotExist) {
			continue
		}
		if readErr != nil {
			return "", "", readErr
		}
		for _, match := range oomdPressureModeRE.FindAllSubmatch(content, -1) {
			path, mode = file, cmp.Or(string(match[1]), "auto") // empty resets to auto
		}
	}
	return path, mode, nil
}

// oomdOverrideNeeded: wanted means the root install must hold the override,
// because it already does or because systemd says kill and AIRA is not the
// reason; pending means systemd still says kill, so it must be told even if the
// file is current. What cannot be established adds no file.
func oomdOverrideNeeded(d installDeps, uid int) (wanted, pending bool) {
	override := oomdOverrideDropin(d.etcRoot).dst
	_, statErr := d.lstat(override)
	installed := !errors.Is(statErr, fs.ErrNotExist)
	live, err := readLiveOomdPolicy(d, uid)
	setter := ""
	if err == nil && live.service == "kill" {
		setter, _, err = oomdPressureSetter(d, live.serviceFiles)
	}
	if err != nil {
		d.logf("%s: need unevaluated: %v", override, err)
		return installed, false
	}
	for _, obsolete := range obsoleteOomdDropins(d.etcRoot, uid) {
		if setter == obsolete {
			return installed, false
		}
	}
	return installed || live.service == "kill", live.service == "kill"
}

// verifyOomdOverride reads the policy back after the reload: another file that
// systemd applies later still wins.
func verifyOomdOverride(d installDeps, uid int) error {
	live, err := readLiveOomdPolicy(d, uid)
	if err != nil {
		return fmt.Errorf("oomd kill override not verified: %w", err)
	}
	if live.service == "kill" {
		return fmt.Errorf("user@%d.service is still ManagedOOMMemoryPressure=kill (%s)", uid, describeOomdSetter(d, live))
	}
	return nil
}

// describeOomdSetter names the file behind the live mode. systemd holds what it
// read at the last reload, so a file that says something else now is not named
// as the source.
func describeOomdSetter(d installDeps, live liveOomdPolicy) string {
	path, mode, err := oomdPressureSetter(d, live.serviceFiles)
	switch {
	case err != nil:
		return fmt.Sprintf("source unevaluated: %v", err)
	case mode == live.service:
		return "set by " + path
	case path != "":
		return fmt.Sprintf("source unevaluated: %s now says %s", path, mode)
	case live.service == "auto":
		return "no file sets it"
	default:
		return "source unevaluated: no file on disk sets it"
	}
}

func reportOomdOverride(d installDeps, live liveOomdPolicy) {
	override, err := renderSystemDropin(oomdOverrideDropin(d.etcRoot))
	if err != nil {
		d.logf("oomd kill override: unevaluated (%v)", err)
		return
	}
	_, declared, err := oomdPressureSetter(d, []string{override.dst})
	if err != nil {
		declared = "unevaluated"
	}
	liveText := "unevaluated"
	if live.service != "" {
		liveText = fmt.Sprintf("%s (%s)", live.service, describeOomdSetter(d, live))
	}
	d.logf("oomd kill override %s: %s; declared: %s; live: %s", override.dst, systemDropinState(d, override), cmp.Or(declared, "nothing"), liveText)
}

// systemdOomdState is the unit's ActiveState as `is-active` prints it. A machine
// without systemd-oomd answers "inactive"; "" means systemd did not answer.
func systemdOomdState(d installDeps) string {
	out, _ := d.run([]string{"systemctl", "is-active", "systemd-oomd"}, nil)
	return strings.TrimSpace(string(out))
}

// oomdRestartNeeded: a stopped or absent systemd-oomd holds no policy and must
// not be started, because AIRA does not need it. "failed" is what a restart that
// AIRA itself attempted leaves behind, so that one is retried.
func oomdRestartNeeded(d installDeps, changed bool) bool {
	switch systemdOomdState(d) {
	case "inactive":
		return false
	case "failed":
		return true
	default:
		return changed
	}
}

// planObsoleteOomdRemoval is the --dry-run line for each old drop-in on disk.
func planObsoleteOomdRemoval(d installDeps, uid int) {
	for _, path := range obsoleteOomdDropins(d.etcRoot, uid) {
		if err := withObsoleteOomdDropin(d, path, func(int) error {
			d.logf("planned: remove obsolete %s", path)
			return nil
		}); err != nil {
			d.logf("planned: leave %s alone and fail: %v", path, err)
		}
	}
}
