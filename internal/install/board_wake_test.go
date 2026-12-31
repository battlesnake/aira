package install

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"aira/internal/daemon"
	"aira/internal/runner"
)

// verifies: AIRA-435
//
// The switch talks to the daemon and does nothing else, so it stands alone.
func TestBoardWakeSwitchStandsAlone(t *testing.T) {
	for _, args := range [][]string{
		{"--board-wake"}, {"--board-wake="}, {"--board-wake=yes"},
		{"--board-wake=off", "--board-hooks"}, {"--board-wake=on", "--status"}, {"--dry-run", "--board-wake=off"},
	} {
		if _, err := parseInstallArgs(args); err == nil || !strings.Contains(err.Error(), CodeArgumentInvalid) {
			t.Errorf("%q: err=%v, want %s", args, err, CodeArgumentInvalid)
		}
	}
	for value, wantOff := range map[string]bool{"off": true, "on": false} {
		opts, err := parseInstallArgs([]string{"--board-wake=" + value})
		if err != nil {
			t.Fatal(err)
		}
		d, state, _ := newBoardHooksTestDeps(t, nil)
		var asked []bool
		d.boardWake = func(_ daemon.Paths, off bool) error { asked = append(asked, off); return nil }
		if err := runBoardWake(d, opts.boardWake); err != nil || len(asked) != 1 || asked[0] != wantOff {
			t.Errorf("%s: asked %v, err %v", value, asked, err)
		}
		if out := strings.Join(state.logs, "\n"); !strings.Contains(out, "board wake: "+value) {
			t.Errorf("%s: output %q", value, out)
		}
		d.boardWake = func(daemon.Paths, bool) error { return errors.New("no daemon") }
		if err := runBoardWake(d, opts.boardWake); err == nil || !strings.Contains(err.Error(), "no daemon") {
			t.Errorf("%s: a daemon that does not answer gives %v", value, err)
		}
	}
}

// verifies: AIRA-435
//
// The daemon has neither PATH nor CODEX_HOME, so the installer records both, and
// takes the record away with the hooks.
func TestBoardHooksRecordCodexForTheWake(t *testing.T) {
	home := t.TempDir()
	d, state, _ := newBoardHooksTestDeps(t, map[string]string{"CODEX_HOME": home})
	paths := daemon.Paths{StateHome: t.TempDir()}
	d.daemonPaths = func() (daemon.Paths, error) { return paths, nil }
	d.lookPath = func(name string) (string, error) { return "/opt/bin/" + name, nil }
	record := func() (runner.CodexWake, bool) {
		return runner.ReadCodexWake(runner.CodexWakePathFor(paths.StateHome))
	}
	install := func(spec string) {
		t.Helper()
		if err := installBoardHooks(d, installOpts{boardHooks: spec}); err != nil {
			t.Fatal(err)
		}
	}
	install("claude")
	if rec, ok := record(); ok {
		t.Errorf("recorded without the codex hook: %+v", rec)
	}
	install("codex")
	if rec, ok := record(); !ok || rec != (runner.CodexWake{Binary: "/opt/bin/codex", Home: home}) {
		t.Errorf("record = %+v, %v", rec, ok)
	}
	install("off")
	if rec, ok := record(); ok {
		t.Errorf("the record outlives the hooks: %+v", rec)
	}

	install("codex")
	d.lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	state.logs = nil
	install("codex")
	if rec, ok := record(); ok || !strings.Contains(strings.Join(state.logs, "\n"), "codex: not found on PATH") {
		t.Errorf("codex is gone: record %+v, %v, logs %q", rec, ok, state.logs)
	}
}
