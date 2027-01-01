package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// harnessPrints matches the option that makes Claude Code or Antigravity run one
// prompt and exit, alone (-p, --print, --prompt) or joined with others (-cp).
var harnessPrints = regexp.MustCompile(`^(-[a-zA-Z]*p.*|--(print|prompt)(=.*)?)$`)

// harnessIsInteractive reports whether the harness that runs this hook is a
// session at a terminal. A run of a single prompt waits for its hooks and its
// background commands before it exits, so a message watcher would keep it open
// for ever (measured with `claude -p` 2.1.358 and `agy -p` 1.6.6). What cannot be
// established counts as such a run.
//
// covers: AIRA-435
func harnessIsInteractive() bool { return interactiveHarnessAbove(os.Getppid()) }

// interactiveHarnessAbove looks at the nearest process from pid upwards that is
// not a shell: a harness runs a hook through one.
func interactiveHarnessAbove(pid int) bool {
	for range 8 {
		proc := filepath.Join("/proc", strconv.Itoa(pid))
		raw, err := os.ReadFile(filepath.Join(proc, "cmdline"))
		if err != nil || len(raw) == 0 {
			return false
		}
		argv := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
		switch filepath.Base(argv[0]) {
		case "sh", "bash", "dash", "zsh":
			if pid = parentPID(proc); pid <= 1 {
				return false
			}
			continue
		}
		stdin, err := os.Readlink(filepath.Join(proc, "fd", "0"))
		return err == nil && strings.HasPrefix(stdin, "/dev/pts/") && !printsAndExits(argv[1:])
	}
	return false
}

func printsAndExits(args []string) bool {
	for _, arg := range args {
		if harnessPrints.MatchString(arg) {
			return true
		}
	}
	return false
}

// parentPID reads the parent of the process at proc, 0 when it is gone.
func parentPID(proc string) int {
	stat, _ := os.ReadFile(filepath.Join(proc, "stat"))
	_, after, _ := strings.Cut(string(stat), ") ") // the name before it may hold anything but this
	fields := strings.Fields(after)
	if len(fields) < 2 {
		return 0
	}
	pid, _ := strconv.Atoi(fields[1])
	return pid
}
