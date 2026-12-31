package install

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
// takes the record away with the hooks. A shell without codex changes nothing.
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
	if rec, ok := record(); !ok || rec.Binary != "/opt/bin/codex" || !strings.Contains(strings.Join(state.logs, "\n"), "codex: not found on PATH") {
		t.Errorf("a shell without codex: record %+v, %v, logs %q", rec, ok, state.logs)
	}
}

// verifies: AIRA-435
//
// Claude Code gets a waiter at a session start and at each turn end, and the
// session's end closes it. An earlier aira's single entry is completed in place,
// and what the user has in the same events stays.
func TestClaudeBoardHooksIncludeTheWaiter(t *testing.T) {
	d, state, bin := newBoardHooksTestDeps(t, nil)
	path := claudeSettingsPath(state.home)
	command := bin + " msg hook-check --harness claude"
	type events map[string][]any
	write := func(hooks events) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"model": "x", "hooks": hooks})
		if err == nil {
			err = os.MkdirAll(filepath.Dir(path), 0o755)
		}
		if err == nil {
			err = os.WriteFile(path, raw, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func() events {
		t.Helper()
		var doc struct {
			Model string `json:"model"`
			Hooks events `json:"hooks"`
		}
		raw, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(raw, &doc)
		}
		if err != nil || doc.Model != "x" {
			t.Fatalf("settings: %v\n%s", err, raw)
		}
		return doc.Hooks
	}
	apply := func(spec string) {
		t.Helper()
		if err := installBoardHooks(d, installOpts{boardHooks: spec}); err != nil {
			t.Fatal(err)
		}
	}
	group := func(handler map[string]any) any { return map[string]any{"hooks": []any{handler}} }
	hook := func(cmd string, timeout float64) map[string]any {
		return map[string]any{"type": "command", "command": cmd, "timeout": timeout}
	}
	mine := func(event string) any { return group(hook("/usr/local/bin/my-"+event, 7)) }
	waiter := hook(command+" --wait", 604800)
	waiter["async"], waiter["asyncRewake"] = true, true

	write(events{"Stop": {group(hook(command, 5)), mine("stop")}, "SessionStart": {mine("start")}})
	manifest := boardHooksManifest{Schema: boardHooksManifestSchema, Harnesses: map[string]boardHookHarnessRecord{
		HarnessClaude: {Kind: "json_merge", Path: path, Command: command, Binary: bin, Installed: true},
	}}
	if err := saveBoardHooksManifest(d, state.home, manifest); err != nil {
		t.Fatal(err)
	}
	if status := boardHookStatusOutput(t, d, state); !strings.Contains(status, "claude=modified") {
		t.Errorf("without the waiter entries: %s", status)
	}
	want := events{
		"Stop":         {group(hook(command, 5)), mine("stop"), group(waiter)},
		"SessionStart": {mine("start"), group(waiter)},
		"SessionEnd":   {group(hook(command+" --end", 5))},
		// A turn end tells only what may continue it; the next prompt gets the rest.
		"UserPromptSubmit": {group(hook(command, 5))},
	}
	for _, when := range []string{"over the earlier entry", "again"} {
		apply(HarnessClaude)
		if got := read(); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s:\n got %v\nwant %v", when, got, want)
		}
	}
	if status := boardHookStatusOutput(t, d, state); !strings.Contains(status, "claude=ok") {
		t.Errorf("installed: %s", status)
	}

	double := maps.Clone(want)
	double["SessionStart"] = append(want["SessionStart"], group(waiter))
	noPrompt := maps.Clone(want)
	delete(noPrompt, "UserPromptSubmit")
	for why, hooks := range map[string]events{"a second waiter": double, "no check at a prompt": noPrompt} {
		write(hooks)
		if status := boardHookStatusOutput(t, d, state); !strings.Contains(status, "claude=modified") {
			t.Errorf("with %s: %s", why, status)
		}
	}
	write(want)
	apply(boardHooksOff)
	if got, left := read(), (events{"Stop": {mine("stop")}, "SessionStart": {mine("start")}}); !reflect.DeepEqual(got, left) {
		t.Errorf("after off:\n got %v\nwant %v", got, left)
	}
}
