package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// verifies: AIRA-435
//
// A run of one prompt would wait for a message watcher for ever, so only a
// harness at a terminal without a print option counts as a session.
func TestOnlyASessionAtATerminalIsInteractive(t *testing.T) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminal: %v", err)
	}
	defer master.Close()
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err == nil {
		err = unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	silent, hold, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	defer hold.Close()

	for _, tc := range []struct {
		stdin *os.File
		args  string
		want  bool
	}{
		{terminal, "", true},
		{terminal, "--model x 'fix -p in the parser' --prompt-interactive --project p", true},
		{terminal, "-p", false},
		{terminal, "'a prompt' --print", false},
		{terminal, "-cp hello", false},
		{terminal, "--prompt=hello", false},
		{silent, "", false},
	} {
		// The harness is a bash called "claude"; it runs its hook through a shell.
		cmd := exec.Command("bash", "-c", `exec -a claude bash -c 'sh -c "echo \$\$; read x"; :' `+tc.args)
		cmd.Stdin = tc.stdin
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(out).ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		shell, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil {
			t.Fatal(err)
		}
		if got := interactiveHarnessAbove(shell); got != tc.want {
			t.Errorf("claude %s, stdin %s: interactive = %v, want %v", tc.args, tc.stdin.Name(), got, tc.want)
		}
		_ = unix.Kill(shell, unix.SIGKILL)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	if interactiveHarnessAbove(1<<30) || interactiveHarnessAbove(0) {
		t.Error("a process that is gone counts as a session")
	}
}
