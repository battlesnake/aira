package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/store"
)

func newBoardHooksTestDeps(t *testing.T, extraEnv map[string]string) (installDeps, *fakeInstallState, string) {
	t.Helper()
	d, state := newFakeInstall(t)
	xdg := filepath.Join(state.home, "xdg-config")
	fakeBin := filepath.Join(state.home, "bin", "aira")
	if err := os.MkdirAll(filepath.Dir(fakeBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	baseGetenv := d.getenv
	d.getenv = func(key string) string {
		if v, ok := extraEnv[key]; ok {
			return v
		}
		if key == "XDG_CONFIG_HOME" {
			return xdg
		}
		return baseGetenv(key)
	}
	d.executable = func() (string, error) { return fakeBin, nil }
	d.logf = func(format string, args ...any) {
		state.logs = append(state.logs, fmt.Sprintf(format, args...))
	}
	return d, state, fakeBin
}

func boardHookStatusOutput(t *testing.T, d installDeps, state *fakeInstallState) string {
	t.Helper()
	state.logs = nil
	reportBoardHooksStatus(d)
	return strings.Join(state.logs, "\n")
}

func TestParseBoardHooksFlag(t *testing.T) {
	cases := []struct {
		arg  string
		want string
	}{
		{"--board-hooks", boardHooksAuto},
		{"--board-hooks=all", boardHooksAll},
		{"--board-hooks=off", boardHooksOff},
		{"--board-hooks=claude", "claude"},
		{"--board-hooks=opencode,claude", "claude,opencode"},
		{"--board-hooks=claude,agy,codex,opencode", "claude,agy,codex,opencode"},
		{"--board-hooks=claude, claude, agy", "claude,agy"},
	}
	for _, tc := range cases {
		opts, err := parseInstallArgs([]string{tc.arg})
		if err != nil {
			t.Fatalf("%s: unexpected err: %v", tc.arg, err)
		}
		if opts.boardHooks != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.arg, opts.boardHooks, tc.want)
		}
	}

	if opts, err := parseInstallArgs(nil); err != nil || opts.boardHooks != "" {
		t.Fatalf("omitted flag: boardHooks=%q err=%v", opts.boardHooks, err)
	}

	badArgs := []string{
		"--board-hooks=",
		"--board-hooks=unknown",
		"--board-hooks=claude,unknown",
		"--board-hooks=claude,",
		"--board-hooks=,claude",
		"--board-hooks=off,claude",
		"--board-hooks=all,claude",
		"--board-hooks=OFF",
		"--board-hooks=auto",
	}
	for _, bad := range badArgs {
		if _, err := parseInstallArgs([]string{bad}); err == nil || !strings.Contains(err.Error(), CodeArgumentInvalid) {
			t.Fatalf("%s: err=%v, want %s", bad, err, CodeArgumentInvalid)
		}
	}
}

func TestBoardHooksFlagRefusedWhereInvalid(t *testing.T) {
	refused := [][]string{
		{"--status", "--board-hooks"},
		{"--status", "--board-hooks=off"},
		{"--status", "--board-hooks=all"},
		{"--register-project=/tmp", "--board-hooks"},
		{"--register-project=/tmp", "--board-hooks=claude"},
		{"--stage=start", "--board-hooks"},
		{"--ci=shim", "--stage=start", "--board-hooks=off"},
	}
	for _, args := range refused {
		if _, err := parseInstallArgs(args); err == nil || !strings.Contains(err.Error(), CodeArgumentInvalid) {
			t.Fatalf("%q: err=%v, want %s", args, err, CodeArgumentInvalid)
		}
	}

	accepted := [][]string{
		{"--board-hooks"},
		{"--board-hooks=all"},
		{"--board-hooks=claude,codex"},
		{"--board-hooks=off"},
		{"--memory-max=16G", "--board-hooks"},
		{"--stage=build", "--board-hooks=all"},
		{"--ci=shim", "--stage=build", "--board-hooks=claude"},
		{"--dry-run", "--board-hooks=all"},
	}
	for _, args := range accepted {
		if _, err := parseInstallArgs(args); err != nil {
			t.Fatalf("%q: unexpectedly refused: %v", args, err)
		}
	}
}

func TestBoardHooksFlagSurvivesReexec(t *testing.T) {
	target := installTarget{uid: 1000, gid: 1000, home: "/home/u", username: "u"}
	cases := map[string]string{
		boardHooksAuto: "--board-hooks",
		boardHooksAll:  "--board-hooks=all",
		boardHooksOff:  "--board-hooks=off",
		"claude,codex": "--board-hooks=claude,codex",
	}
	for val, want := range cases {
		got := reexecRequestFor("/opt/aira", target, installOpts{boardHooks: val}).args
		if !slices.Contains(got, want) {
			t.Fatalf("boardHooks=%q: reexec args %q lack %q", val, got, want)
		}
	}
	for _, arg := range reexecRequestFor("/opt/aira", target, installOpts{}).args {
		if strings.Contains(arg, "board-hooks") {
			t.Fatalf("omitted --board-hooks was forwarded: %q", arg)
		}
	}
}

func TestBoardHooksAutoDetectOnlyExistingRoots(t *testing.T) {
	d, state, fakeBin := newBoardHooksTestDeps(t, nil)

	// No config roots exist: auto-detect installs nothing and creates no manifest.
	if err := installBoardHooks(d, installOpts{boardHooks: boardHooksAuto}); err != nil {
		t.Fatalf("auto-detect empty: %v", err)
	}
	if _, err := os.Stat(boardHooksManifestPath(d, state.home)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("manifest should not exist when no harnesses detected: %v", err)
	}

	// Create ~/.claude and ~/.gemini only.
	if err := os.MkdirAll(filepath.Join(state.home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state.home, ".gemini"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installBoardHooks(d, installOpts{boardHooks: boardHooksAuto}); err != nil {
		t.Fatalf("auto-detect claude+agy: %v", err)
	}

	if _, err := os.Stat(claudeSettingsPath(state.home)); err != nil {
		t.Fatalf("claude settings missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(agyPluginDir(state.home), "hooks.json")); err != nil {
		t.Fatalf("agy hooks.json missing: %v", err)
	}
	if _, err := os.Stat(codexHooksPath(d, state.home)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("codex hooks.json should not be created: %v", err)
	}
	if _, err := os.Stat(opencodePluginPath(d, state.home)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("opencode plugin should not be created: %v", err)
	}

	status := boardHookStatusOutput(t, d, state)
	wantSummary := "board hooks: claude=ok, agy=ok, codex=absent, opencode=absent"
	if !strings.Contains(status, wantSummary) {
		t.Fatalf("status=%q, want %q", status, wantSummary)
	}
	if !strings.Contains(status, "board hooks binary: ok ("+fakeBin+")") {
		t.Fatalf("status lacks binary ok line:\n%s", status)
	}
}

func TestBoardHooksExplicitAllIdempotentAndOff(t *testing.T) {
	codexCustom := t.TempDir()
	d, state, fakeBin := newBoardHooksTestDeps(t, map[string]string{
		"CODEX_HOME": codexCustom,
	})

	// Install all four harnesses.
	if err := installBoardHooks(d, installOpts{boardHooks: boardHooksAll}); err != nil {
		t.Fatalf("install all: %v", err)
	}

	// Verify Claude settings.json shape.
	claudeBytes, err := os.ReadFile(claudeSettingsPath(state.home))
	if err != nil {
		t.Fatal(err)
	}
	var claudeDoc struct {
		Hooks struct {
			Stop []struct {
				Hooks []struct {
					Type    string `json:"type"`
					Command string `json:"command"`
					Timeout int    `json:"timeout"`
				} `json:"hooks"`
			} `json:"Stop"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(claudeBytes, &claudeDoc); err != nil {
		t.Fatal(err)
	}
	if len(claudeDoc.Hooks.Stop) != 2 || len(claudeDoc.Hooks.Stop[0].Hooks) != 1 {
		t.Fatalf("unexpected claude Stop hooks: %s", claudeBytes)
	}
	h := claudeDoc.Hooks.Stop[0].Hooks[0]
	wantClaudeCmd := fakeBin + " msg hook-check --harness claude"
	if h.Type != "command" || h.Command != wantClaudeCmd || h.Timeout != 5 {
		t.Fatalf("claude handler=%+v, want cmd=%q timeout=5", h, wantClaudeCmd)
	}

	// Verify Codex hooks.json in $CODEX_HOME.
	codexBytes, err := os.ReadFile(filepath.Join(codexCustom, "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var codexDoc struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(codexBytes, &codexDoc); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"Stop", "UserPromptSubmit"} {
		if g := codexDoc.Hooks[event]; len(codexDoc.Hooks) != 2 || len(g) != 1 || len(g[0].Hooks) != 1 || g[0].Hooks[0].Command != fakeBin+" msg hook-check --harness codex" {
			t.Fatalf("codex %s hook: %s", event, codexBytes)
		}
	}
	if !strings.Contains(strings.Join(state.logs, "\n"), "/hooks") {
		t.Fatalf("expected Codex /hooks trust reminder in logs:\n%s", strings.Join(state.logs, "\n"))
	}

	// Verify Agy plugin layout: root hooks.json, plugin.json, .aira-managed.json (no hooks/ subdir).
	agyDir := agyPluginDir(state.home)
	if got := strings.Join(listTree(t, agyDir), ","); got != ".aira-managed.json,hooks.json,plugin.json" {
		t.Fatalf("agy plugin tree=%s", got)
	}
	agyHooksBytes, err := os.ReadFile(filepath.Join(agyDir, "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	type agyHandler struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
	}
	var agyHooks map[string]map[string][]agyHandler
	if err := json.Unmarshal(agyHooksBytes, &agyHooks); err != nil {
		t.Fatalf("invalid agy hooks.json: %v\n%s", err, agyHooksBytes)
	}
	handlers := []agyHandler{{"command", fakeBin + " msg hook-check --harness agy", 5}}
	if want := map[string]map[string][]agyHandler{
		"aira-board-turn-start": {"PreInvocation": handlers},
		"aira-board-stop":       {"Stop": handlers},
	}; !reflect.DeepEqual(agyHooks, want) {
		t.Fatalf("unexpected agy hooks.json: %s", agyHooksBytes)
	}

	// Verify OpenCode plugin.
	ocBytes, err := os.ReadFile(opencodePluginPath(d, state.home))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(ocBytes), "@@AIRA_BINARY@@") || !strings.Contains(string(ocBytes), fakeBin) {
		t.Fatalf("opencode plugin binary substitution failed:\n%s", ocBytes)
	}

	// Verify status all ok.
	status := boardHookStatusOutput(t, d, state)
	if !strings.Contains(status, "board hooks: claude=ok, agy=ok, codex=ok, opencode=ok") {
		t.Fatalf("status=%s", status)
	}

	// Idempotent re-install: no duplicates, bytes unchanged.
	if err := installBoardHooks(d, installOpts{boardHooks: boardHooksAll}); err != nil {
		t.Fatalf("re-install all: %v", err)
	}
	claudeBytes2, _ := os.ReadFile(claudeSettingsPath(state.home))
	if !bytes.Equal(claudeBytes, claudeBytes2) {
		t.Fatalf("claude settings changed on idempotent re-install:\nbefore:\n%s\nafter:\n%s", claudeBytes, claudeBytes2)
	}
	codexBytes2, _ := os.ReadFile(filepath.Join(codexCustom, "hooks.json"))
	if !bytes.Equal(codexBytes, codexBytes2) {
		t.Fatalf("codex hooks.json changed on idempotent re-install:\nbefore:\n%s\nafter:\n%s", codexBytes, codexBytes2)
	}

	// Omitted flag preserves everything untouched.
	if err := installBoardHooks(d, installOpts{boardHooks: ""}); err != nil {
		t.Fatalf("omitted flag: %v", err)
	}
	if status := boardHookStatusOutput(t, d, state); !strings.Contains(status, "board hooks: claude=ok, agy=ok, codex=ok, opencode=ok") {
		t.Fatalf("omitted flag altered status:\n%s", status)
	}

	// Uninstall with =off.
	if err := installBoardHooks(d, installOpts{boardHooks: boardHooksOff}); err != nil {
		t.Fatalf("uninstall off: %v", err)
	}
	if _, err := os.Stat(agyDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("agy plugin dir still exists after off: %v", err)
	}
	if _, err := os.Stat(opencodePluginPath(d, state.home)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("opencode plugin still exists after off: %v", err)
	}
	if _, err := os.Stat(boardHooksManifestPath(d, state.home)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("manifest still exists after off: %v", err)
	}
	claudeAfterOff, err := os.ReadFile(claudeSettingsPath(state.home))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(claudeAfterOff), "hook-check") {
		t.Fatalf("claude settings still contains hook-check after off:\n%s", claudeAfterOff)
	}
	codexAfterOff, err := os.ReadFile(filepath.Join(codexCustom, "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(codexAfterOff), "hook-check") {
		t.Fatalf("codex hooks.json still contains hook-check after off:\n%s", codexAfterOff)
	}

	statusAfterOff := boardHookStatusOutput(t, d, state)
	if !strings.Contains(statusAfterOff, "board hooks: claude=absent, agy=absent, codex=absent, opencode=absent") {
		t.Fatalf("status after off:\n%s", statusAfterOff)
	}
	if strings.Contains(statusAfterOff, "board hooks binary:") {
		t.Fatalf("absent status should not print binary line:\n%s", statusAfterOff)
	}
}

func TestBoardHooksPreservesUnrelatedUserHooksAndKeys(t *testing.T) {
	d, state, fakeBin := newBoardHooksTestDeps(t, nil)

	// Seed Claude settings.json with unrelated keys, PreToolUse, and user Stop hook.
	if err := os.MkdirAll(claudeConfigRoot(state.home), 0o755); err != nil {
		t.Fatal(err)
	}
	initialClaude := `{
  "model": "claude-opus-4-6",
  "permissions": {
    "allow": ["Read"]
  },
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "Bash",
        "hooks": [{"type": "command", "command": "/usr/local/bin/my-pre-hook"}]
      }
    ],
    "Stop": [
      {
        "hooks": [{"type": "command", "command": "/usr/local/bin/my-stop-hook", "timeout": 12}]
      }
    ]
  }
}
`
	if err := os.WriteFile(claudeSettingsPath(state.home), []byte(initialClaude), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed Codex hooks.json with a user Stop hook.
	if err := os.MkdirAll(codexConfigRoot(d, state.home), 0o755); err != nil {
		t.Fatal(err)
	}
	initialCodex := `{
  "hooks": {
    "Stop": [
      {
        "hooks": [{"type": "command", "command": "/usr/local/bin/codex-user-stop"}]
      }
    ]
  }
}
`
	if err := os.WriteFile(codexHooksPath(d, state.home), []byte(initialCodex), 0o644); err != nil {
		t.Fatal(err)
	}

	// Install claude + codex.
	if err := installBoardHooks(d, installOpts{boardHooks: "claude,codex"}); err != nil {
		t.Fatalf("install: %v", err)
	}

	// Permissions on settings.json should be preserved (0600).
	info, err := os.Stat(claudeSettingsPath(state.home))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("claude settings.json mode=%o, want 600", info.Mode().Perm())
	}

	claudeAfter, _ := os.ReadFile(claudeSettingsPath(state.home))
	for _, mustKeep := range []string{"claude-opus-4-6", "my-pre-hook", "my-stop-hook", fakeBin + " msg hook-check --harness claude"} {
		if !strings.Contains(string(claudeAfter), mustKeep) {
			t.Fatalf("claude settings missing %q:\n%s", mustKeep, claudeAfter)
		}
	}

	// Re-install with a new binary path containing spaces; verify in-place update without duplicating.
	spacedBin := filepath.Join(state.home, "my tools", "aira")
	if err := os.MkdirAll(filepath.Dir(spacedBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(spacedBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d.executable = func() (string, error) { return spacedBin, nil }
	if err := installBoardHooks(d, installOpts{boardHooks: "claude,codex"}); err != nil {
		t.Fatalf("re-install with spaced binary: %v", err)
	}
	claudeUpdated, _ := os.ReadFile(claudeSettingsPath(state.home))
	if strings.Contains(string(claudeUpdated), fakeBin) {
		t.Fatalf("old binary path still present after update:\n%s", claudeUpdated)
	}
	wantQuoted := "'" + spacedBin + "' msg hook-check --harness claude"
	if !strings.Contains(string(claudeUpdated), wantQuoted) {
		t.Fatalf("updated claude settings missing quoted cmd %q:\n%s", wantQuoted, claudeUpdated)
	}

	// Remove with =off; verify ALL user settings and user hooks remain intact!
	if err := installBoardHooks(d, installOpts{boardHooks: boardHooksOff}); err != nil {
		t.Fatalf("off: %v", err)
	}
	claudeOff, _ := os.ReadFile(claudeSettingsPath(state.home))
	for _, mustKeep := range []string{"claude-opus-4-6", "my-pre-hook", "my-stop-hook"} {
		if !strings.Contains(string(claudeOff), mustKeep) {
			t.Fatalf("user config lost after off (%q):\n%s", mustKeep, claudeOff)
		}
	}
	if strings.Contains(string(claudeOff), "hook-check") {
		t.Fatalf("aira hook left behind in claude settings:\n%s", claudeOff)
	}
	codexOff, _ := os.ReadFile(codexHooksPath(d, state.home))
	if !strings.Contains(string(codexOff), "codex-user-stop") || strings.Contains(string(codexOff), "hook-check") {
		t.Fatalf("codex hooks.json unexpected after off:\n%s", codexOff)
	}
}

func TestBoardHooksStatusDetectsTamperingAndMissingBinary(t *testing.T) {
	d, state, fakeBin := newBoardHooksTestDeps(t, nil)
	if err := installBoardHooks(d, installOpts{boardHooks: boardHooksAll}); err != nil {
		t.Fatalf("install all: %v", err)
	}

	// Tamper with each harness one by one.
	// 1. Modify claude timeout.
	claudePath := claudeSettingsPath(state.home)
	raw, _ := os.ReadFile(claudePath)
	if err := os.WriteFile(claudePath, bytes.ReplaceAll(raw, []byte(`"timeout": 5`), []byte(`"timeout": 99`)), 0o644); err != nil {
		t.Fatal(err)
	}
	// 2. Modify agy hooks.json.
	agyHooks := filepath.Join(agyPluginDir(state.home), "hooks.json")
	if err := os.WriteFile(agyHooks, []byte(`{"aira-board-stop":{"Stop":[]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// 3. Delete codex hooks.json.
	if err := os.Remove(codexHooksPath(d, state.home)); err != nil {
		t.Fatal(err)
	}
	// 4. Append comment to opencode plugin.
	ocPath := opencodePluginPath(d, state.home)
	ocRaw, _ := os.ReadFile(ocPath)
	if err := os.WriteFile(ocPath, append(ocRaw, []byte("\n// tampered\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	// 5. Remove recorded aira binary.
	if err := os.Remove(fakeBin); err != nil {
		t.Fatal(err)
	}

	status := boardHookStatusOutput(t, d, state)
	if !strings.Contains(status, "board hooks: claude=modified, agy=modified, codex=modified, opencode=modified") {
		t.Fatalf("expected all 4 modified:\n%s", status)
	}
	if !strings.Contains(status, "board hooks binary: absent ("+fakeBin+")") {
		t.Fatalf("expected missing binary warning:\n%s", status)
	}

	// Verify runStatus integrates board hooks output.
	state.logs = nil
	if err := runStatus(d); err != nil {
		t.Fatalf("runStatus: %v", err)
	}
	fullStatus := strings.Join(state.logs, "\n")
	if !strings.Contains(fullStatus, "board hooks: claude=modified, agy=modified, codex=modified, opencode=modified") {
		t.Fatalf("runStatus missing board hooks line:\n%s", fullStatus)
	}
}

func TestBoardHooksRefusesSymlinksAndForeignFiles(t *testing.T) {
	t.Run("claude settings symlink refused", func(t *testing.T) {
		d, state, _ := newBoardHooksTestDeps(t, nil)
		victim := filepath.Join(state.home, "victim.json")
		if err := os.WriteFile(victim, []byte(`{"secret":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(claudeConfigRoot(state.home), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, claudeSettingsPath(state.home)); err != nil {
			t.Fatal(err)
		}
		err := installBoardHooks(d, installOpts{boardHooks: "claude"})
		if err == nil || !strings.Contains(err.Error(), CodeUnavailable) || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("err=%v, want symlink refusal", err)
		}
		got, _ := os.ReadFile(victim)
		if string(got) != `{"secret":true}` {
			t.Fatalf("victim was modified: %s", got)
		}
	})

	t.Run("codex hooks symlink refused", func(t *testing.T) {
		d, state, _ := newBoardHooksTestDeps(t, nil)
		victim := filepath.Join(state.home, "victim-codex.json")
		_ = os.WriteFile(victim, []byte(`{}`), 0o644)
		_ = os.MkdirAll(codexConfigRoot(d, state.home), 0o755)
		_ = os.Symlink(victim, codexHooksPath(d, state.home))
		err := installBoardHooks(d, installOpts{boardHooks: "codex"})
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("err=%v, want symlink refusal", err)
		}
	})

	t.Run("agy plugin dir symlink refused", func(t *testing.T) {
		d, state, _ := newBoardHooksTestDeps(t, nil)
		victimDir := filepath.Join(state.home, "victim-dir")
		_ = os.MkdirAll(victimDir, 0o755)
		_ = os.MkdirAll(filepath.Dir(agyPluginDir(state.home)), 0o755)
		_ = os.Symlink(victimDir, agyPluginDir(state.home))
		err := installBoardHooks(d, installOpts{boardHooks: "agy"})
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("err=%v, want symlink refusal", err)
		}
	})

	t.Run("agy foreign non-empty dir without marker refused", func(t *testing.T) {
		d, state, _ := newBoardHooksTestDeps(t, nil)
		dir := agyPluginDir(state.home)
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "custom.txt"), []byte("mine"), 0o644)
		err := installBoardHooks(d, installOpts{boardHooks: "agy"})
		if err == nil || !strings.Contains(err.Error(), CodeUnavailable) {
			t.Fatalf("err=%v, want refusal on foreign agy dir", err)
		}
	})

	t.Run("opencode symlink and foreign file refused", func(t *testing.T) {
		d, state, _ := newBoardHooksTestDeps(t, nil)
		victim := filepath.Join(state.home, "victim.js")
		_ = os.WriteFile(victim, []byte("console.log('user');\n"), 0o644)
		ocPath := opencodePluginPath(d, state.home)
		_ = os.MkdirAll(filepath.Dir(ocPath), 0o755)
		_ = os.Symlink(victim, ocPath)
		if err := installBoardHooks(d, installOpts{boardHooks: "opencode"}); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("symlink err=%v, want symlink refusal", err)
		}
		_ = os.Remove(ocPath)
		_ = os.WriteFile(ocPath, []byte("// user custom plugin\n"), 0o644)
		if err := installBoardHooks(d, installOpts{boardHooks: "opencode"}); err == nil || !strings.Contains(err.Error(), CodeUnavailable) {
			t.Fatalf("foreign file err=%v, want refusal", err)
		}
		// =off must also leave foreign file untouched.
		if err := installBoardHooks(d, installOpts{boardHooks: boardHooksOff}); err != nil {
			t.Fatalf("off on foreign opencode file: %v", err)
		}
		got, err := os.ReadFile(ocPath)
		if err != nil || string(got) != "// user custom plugin\n" {
			t.Fatalf("foreign opencode file was altered: err=%v content=%q", err, got)
		}
	})

	t.Run("corrupt claude settings json refused without clobbering", func(t *testing.T) {
		d, state, _ := newBoardHooksTestDeps(t, nil)
		_ = os.MkdirAll(claudeConfigRoot(state.home), 0o755)
		corrupt := []byte("{not valid json")
		_ = os.WriteFile(claudeSettingsPath(state.home), corrupt, 0o644)
		if err := installBoardHooks(d, installOpts{boardHooks: "claude"}); err == nil || !strings.Contains(err.Error(), CodeUnavailable) {
			t.Fatalf("err=%v, want refusal on corrupt JSON", err)
		}
		got, _ := os.ReadFile(claudeSettingsPath(state.home))
		if !bytes.Equal(got, corrupt) {
			t.Fatalf("corrupt file was clobbered: %q", got)
		}
	})
}

func TestCodexConfigTOMLInlineHooksWarning(t *testing.T) {
	d, state, _ := newBoardHooksTestDeps(t, nil)
	codexDir := codexConfigRoot(d, state.home)
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tomlContent := `model = "gpt-5.3-codex"

[features]
hooks = false # disabled

[[hooks.Stop]]
command = "echo legacy"
`
	if err := os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte(tomlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := installBoardHooks(d, installOpts{boardHooks: "codex"}); err != nil {
		t.Fatalf("install codex: %v", err)
	}
	logs := strings.Join(state.logs, "\n")
	if !strings.Contains(logs, "inline [hooks]/[[hooks.*]]") {
		t.Fatalf("missing inline hooks warning:\n%s", logs)
	}
	if !strings.Contains(logs, "[features] hooks = false") {
		t.Fatalf("missing features hooks=false warning:\n%s", logs)
	}
	if !strings.Contains(logs, "/hooks") {
		t.Fatalf("missing /hooks trust reminder:\n%s", logs)
	}

	// Commented-out [hooks] should NOT trigger warning.
	inline, disabled := inspectCodexConfigTOML("# [hooks]\n# [[hooks.Stop]]\n[features]\n# hooks = false\nhooks = true\n")
	if inline || disabled {
		t.Fatalf("commented TOML triggered false positive: inline=%v disabled=%v", inline, disabled)
	}
}

func TestBoardHooksDryRunWritesNothing(t *testing.T) {
	d, state, _ := newBoardHooksTestDeps(t, nil)
	if err := installBoardHooks(d, installOpts{boardHooks: boardHooksAll, dryRun: true}); err != nil {
		t.Fatalf("dry-run install: %v", err)
	}
	if state.writes != 0 {
		t.Fatalf("dry-run performed %d writes", state.writes)
	}
	for _, p := range []string{
		claudeSettingsPath(state.home),
		codexHooksPath(d, state.home),
		agyPluginDir(state.home),
		opencodePluginPath(d, state.home),
		boardHooksManifestPath(d, state.home),
	} {
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("dry-run created %s: %v", p, err)
		}
	}
	logs := strings.Join(state.logs, "\n")
	for _, want := range []string{"planned: board hooks (claude)", "planned: board hooks (agy)", "planned: board hooks (codex)", "planned: board hooks (opencode)", "/hooks"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("dry-run logs missing %q:\n%s", want, logs)
		}
	}
}

func TestOpenCodePluginTemplateSanity(t *testing.T) {
	rendered, err := renderOpenCodePlugin("/opt/my tools/aira")
	if err != nil {
		t.Fatal(err)
	}
	src := string(rendered)
	for _, mustHave := range []string{
		opencodeBoardManageMarker,
		`import { execFile } from "node:child_process";`,
		`const AIRA_BIN = "/opt/my tools/aira";`,
	} {
		if !strings.Contains(src, mustHave) {
			t.Fatalf("rendered opencode plugin missing %q:\n%s", mustHave, src)
		}
	}
	if strings.Contains(src, "@@AIRA_BINARY@@") {
		t.Fatalf("unsubstituted placeholder remains:\n%s", src)
	}
	// Ensure zero third-party imports (only node: built-ins).
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "import ") && !strings.Contains(trimmed, `"node:`) {
			t.Fatalf("non-builtin import found: %q", trimmed)
		}
	}

	// If node is available in PATH, verify the rendered ESM parses cleanly.
	if nodeBin, err := exec.LookPath("node"); err == nil {
		tmp := filepath.Join(t.TempDir(), "aira-board.mjs")
		if err := os.WriteFile(tmp, rendered, 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(nodeBin, "--check", tmp).CombinedOutput(); err != nil {
			t.Fatalf("node --check failed: %v\n%s", err, out)
		}
	}
}

func TestRunBoardHooksExportedEntrypoint(t *testing.T) {
	home := t.TempDir()
	xdg := filepath.Join(home, "xdg")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))

	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunBoardHooks("", false, &out); err != nil {
		t.Fatalf("RunBoardHooks auto: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "settings.json")); err != nil {
		t.Fatalf("claude settings missing after RunBoardHooks: %v", err)
	}
	if err := RunBoardHooks("invalid", false, &out); err == nil || !strings.Contains(err.Error(), CodeArgumentInvalid) {
		t.Fatalf("RunBoardHooks invalid: err=%v, want %s", err, CodeArgumentInvalid)
	}
	if err := RunBoardHooks("off", false, &out); err != nil {
		t.Fatalf("RunBoardHooks off: %v", err)
	}
	if _, err := os.Stat(filepath.Join(xdg, "aira", "board-hooks.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("manifest still exists after RunBoardHooks off: %v", err)
	}
}

func TestBoardHooksPartialInstallPreservesEarlierHarnessAndRunInstallIntegration(t *testing.T) {
	d, state, _ := newBoardHooksTestDeps(t, nil)
	d.logf = func(format string, args ...any) {
		state.logs = append(state.logs, fmt.Sprintf(format, args...))
	}

	// Install claude via runInstall.
	if err := runInstall(d, installOpts{memoryMax: "16G", boardHooks: "claude"}); err != nil {
		t.Fatalf("runInstall claude: %v", err)
	}
	// Install agy separately; claude must stay tracked and ok.
	if err := runInstall(d, installOpts{memoryMax: "16G", boardHooks: "agy"}); err != nil {
		t.Fatalf("runInstall agy: %v", err)
	}
	// Ordinary runInstall with boardHooks omitted preserves both untouched.
	if err := runInstall(d, installOpts{memoryMax: "16G"}); err != nil {
		t.Fatalf("runInstall omitted: %v", err)
	}
	status := boardHookStatusOutput(t, d, state)
	if !strings.Contains(status, "board hooks: claude=ok, agy=ok, codex=absent, opencode=absent") {
		t.Fatalf("status after partial installs + omitted reinstall:\n%s", status)
	}

	// Add a user file in agy plugin dir, then uninstall via runInstall --board-hooks=off.
	userFile := filepath.Join(agyPluginDir(state.home), "user-notes.txt")
	if err := os.WriteFile(userFile, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runInstall(d, installOpts{memoryMax: "16G", boardHooks: boardHooksOff}); err != nil {
		t.Fatalf("runInstall off: %v", err)
	}
	if got, err := os.ReadFile(userFile); err != nil || string(got) != "keep me" {
		t.Fatalf("user file in agy dir lost: err=%v got=%q", err, got)
	}
	if _, err := os.Stat(filepath.Join(agyPluginDir(state.home), "hooks.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("agy hooks.json still present after off: %v", err)
	}
}

func TestBoardHooksSharedMatcherGroupPreservesUserHandler(t *testing.T) {
	d, state, fakeBin := newBoardHooksTestDeps(t, nil)
	_ = os.MkdirAll(claudeConfigRoot(state.home), 0o755)
	shared := fmt.Sprintf(`{
  "hooks": {
    "Stop": [
      {
        "matcher": "custom",
        "hooks": [
          {"type": "command", "command": "/usr/local/bin/keep-me"},
          {"type": "command", "command": "%s msg hook-check --harness claude", "timeout": 5}
        ]
      }
    ]
  }
}
`, fakeBin)
	if err := os.WriteFile(claudeSettingsPath(state.home), []byte(shared), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := installBoardHooks(d, installOpts{boardHooks: boardHooksOff}); err != nil {
		t.Fatalf("off: %v", err)
	}
	after, err := os.ReadFile(claudeSettingsPath(state.home))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(after), "/usr/local/bin/keep-me") || !strings.Contains(string(after), `"matcher": "custom"`) {
		t.Fatalf("user handler or matcher lost:\n%s", after)
	}
	if strings.Contains(string(after), "hook-check") {
		t.Fatalf("aira handler not removed:\n%s", after)
	}
}

// verifies: AIRA-428
//
// The plugin is driven through the OpenCode 2 plugin API with a turn-end event and
// a session recorded from OpenCode 2.6.7. The V1 plugin had no default export, so
// OpenCode 2 refused to load it, and waited for events that OpenCode 2 never sends.
func TestOpenCodePluginRuntimeBehaviorWithNode(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	recorded, err := filepath.Abs("testdata/opencode-2.6.7-events.json")
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	checksLog := filepath.Join(tmp, "checks.log")
	fakeAira := filepath.Join(tmp, "fake-aira.sh")
	script := `#!/bin/sh
input=$(cat)
printf '%s %s %s\n' "$*" "$OPENCODE_SESSION_ID" "$input" >> ` + checksLog + `
case "$*" in *--due)
	n=$(grep -c -e --due ` + checksLog + `)
	[ "$n" = 2 ] && exit 0 # the daemon does not answer
	[ "$n" = 1 ] && echo '{"notices":[{"session_id":"ses_quiet","text":"wake"},{"session_id":"ses_gone","text":"wake"}]}' || echo '{"notices":[]}'
	exit ;;
esac
case "$OPENCODE_SESSION_ID" in
ses_quiet) ;;
ses_broken) echo 'not json'; exit 3 ;;
*) printf '{"nudge":"unread for %s"}\n' "$OPENCODE_SESSION_ID" ;;
esac
`
	if err := os.WriteFile(fakeAira, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rendered, err := renderOpenCodePlugin(fakeAira)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "aira-board.mjs"), rendered, 0o644); err != nil {
		t.Fatal(err)
	}
	const harness = `
import { readFileSync } from "node:fs";
import plugin from "./aira-board.mjs";

const [, , recordedPath, checksLog] = process.argv;
const { event, session } = JSON.parse(readFileSync(recordedPath, "utf8"));
const sessions = {
  [session.id]: session,
  ses_quiet: { ...session, id: "ses_quiet" },
  ses_broken: { ...session, id: "ses_broken" },
  ses_running: { ...session, id: "ses_running" },
  ses_child: { ...session, id: "ses_child", parentID: session.id },
  ses_elsewhere: { ...session, id: "ses_elsewhere", location: { directory: "/workspace/other" } },
};
const ended = (id) => ({ ...event, data: { sessionID: id } });
const sent = [
  { ...event, type: "session.execution.started", data: { sessionID: "ses_running" } },
  ended("ses_unknown"), // session.get rejects
  ended("ses_child"),
  ended("ses_elsewhere"),
  ended("ses_quiet"),
  ended("ses_broken"),
  event,
];

const synthetic = [];
let onPrompt, disposed = false;
const timers = [];
globalThis.setInterval = (run, ms) => {
  timers.push({ run, ms, cleared: false });
  return timers.length - 1;
};
globalThis.clearInterval = (id) => (timers[id].cleared = true);
let signal;
const checks = () => {
  try {
    return readFileSync(checksLog, "utf8").trim().split("\n");
  } catch {
    return [];
  }
};
const cleanup = plugin.setup({
  location: session.location,
  event: {
    async *subscribe(options) {
      signal = options.signal;
      for (const e of sent) if (options.types.includes(e.type)) yield e;
      await new Promise((resolve) => signal.addEventListener("abort", resolve));
    },
  },
  session: {
    async hook(name, run) {
      if (name === "prompt") onPrompt = run;
      return { dispose: async () => (disposed = true) };
    },
    async get({ sessionID }) {
      if (!sessions[sessionID]) throw new Error("no such session");
      return sessions[sessionID];
    },
    async synthetic(input) {
      if (input.sessionID === "ses_gone") throw new Error("no such session");
      synthetic.push(input);
    },
  },
});
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
while (synthetic.length < 1 || checks().length < 3) await sleep(10);
await sleep(200); // anything that should not have been sent
for (let ticks = 1; ticks <= 4; ticks++) {
  timers[0].run();
  while (checks().filter((c) => c.includes("--due")).length < ticks) await sleep(10);
  await sleep(100);
}
// A prompt waits for its check, and is not refused when that fails.
for (const id of Object.keys(sessions).concat("ses_unknown")) if (id !== "ses_running") await onPrompt({ sessionID: id });
const due = checks().filter((c) => c.includes("--due"));
cleanup();
await sleep(10);
console.log(JSON.stringify({
  id: plugin.id, synthetic, checks: checks().filter((c) => !c.includes("--due")).sort(), aborted: signal.aborted, disposed,
  timers: timers.map(({ ms, cleared }) => ({ ms, cleared })), due: due.map((c) => JSON.parse(c.slice(c.indexOf("{")))),
}));
`
	if err := os.WriteFile(filepath.Join(tmp, "run.mjs"), []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, nodeBin, filepath.Join(tmp, "run.mjs"), recorded, checksLog).CombinedOutput()
	if err != nil {
		t.Fatalf("node runtime test failed: %v\n%s", err, out)
	}
	const id = "ses_d41356f42ffelt6sSEuXwRpVsN"
	check := func(session string, start bool) string {
		return fmt.Sprintf(`"msg hook-check --harness opencode %s {\"sessionID\":\"%[1]s\",\"cwd\":\"/workspace/project\",\"turnStart\":%v}"`, session, start)
	}
	// A tick names this directory's top-level sessions that ran a turn, and reports
	// each notice of the tick before until a tick is answered.
	tick := func(outcomes string) string {
		return `{"sessions":["ses_running","ses_quiet","ses_broken","` + id + `"],"outcomes":[` + outcomes + `]}`
	}
	reported := `{"session_id":"ses_quiet"},{"session_id":"ses_gone","error":"Error: no such session"}`
	want := `{"id":"aira-board",` +
		`"synthetic":[{"sessionID":"` + id + `","text":"unread for ` + id + `","description":"AIRA board"},{"sessionID":"ses_quiet","text":"wake","description":"AIRA board"},` +
		`{"sessionID":"` + id + `","text":"unread for ` + id + `","description":"AIRA board","resume":false}],` +
		`"checks":[` + strings.Join([]string{check("ses_broken", false), check("ses_broken", true), check(id, false), check(id, true), check("ses_quiet", false), check("ses_quiet", true)}, ",") + `],"aborted":true,"disposed":true,` +
		`"timers":[{"ms":30000,"cleared":true}],"due":[` + strings.Join([]string{tick(""), tick(reported), tick(reported), tick("")}, ",") + `]}`
	if got := strings.TrimSpace(string(out)); got != want {
		t.Fatalf("plugin run:\n got %s\nwant %s", got, want)
	}
}

// verifies: AIRA-428
//
// An unmodified plugin from an older aira is replaced in place by a reinstall.
func TestBoardHooksUpgradeOlderPluginsInPlace(t *testing.T) {
	d, state, _ := newBoardHooksTestDeps(t, nil)
	if err := installBoardHooks(d, installOpts{boardHooks: "agy,opencode"}); err != nil {
		t.Fatal(err)
	}
	agyHooks, ocPath := filepath.Join(agyPluginDir(state.home), "hooks.json"), opencodePluginPath(d, state.home)
	marker, manifest := filepath.Join(agyPluginDir(state.home), agyBoardMarkerName), boardHooksManifestPath(d, state.home)
	read := func(path string) string {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	current := map[string]string{agyHooks: read(agyHooks), ocPath: read(ocPath)}
	// What an older aira left behind: other contents, with their own checksums recorded.
	for path, data := range current {
		old := "older " + filepath.Base(path) + "\n"
		for _, file := range []string{marker, manifest} {
			text := strings.ReplaceAll(read(file), sha256Hex([]byte(data)), sha256Hex([]byte(old)))
			if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := installBoardHooks(d, installOpts{boardHooks: "agy,opencode"}); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	for path, data := range current {
		if read(path) != data {
			t.Errorf("%s was not upgraded:\n%s", path, read(path))
		}
	}
	if status := boardHookStatusOutput(t, d, state); !strings.Contains(status, "agy=ok, codex=absent, opencode=ok") {
		t.Fatalf("status after upgrade:\n%s", status)
	}
}

// verifies: AIRA-428
//
// "ok" says the file is as aira wrote it. OpenCode refused that file for days, so
// the status also says whether the harness ever ran a check, and to what end.
func TestBoardHooksStatusReportsChecksPerHarness(t *testing.T) {
	d, state, _ := newBoardHooksTestDeps(t, nil)
	if err := installBoardHooks(d, installOpts{boardHooks: "agy,opencode"}); err != nil {
		t.Fatal(err)
	}
	row := func(verb, harness string, count int64) store.VerbUseRow {
		return store.VerbUseRow{Day: "2026-12-28", Verb: verb, Face: "hook", Harness: harness, Count: count}
	}
	d.verbUse = func(daemon.Paths, int) (store.VerbUseReport, error) {
		return store.VerbUseReport{CountingSince: "2026-12-24", Rows: []store.VerbUseRow{
			row("msg-hook-check", "claude", 40), // counted by an aira without outcomes
			row("msg-hook-check-nudged", "agy", 2),
			row("msg-hook-check-skipped", "agy", 100),
			row("msg-hook-check-skipped", "agy", 24),
			row("msg-poll", "opencode", 9),
			row("board-wake-handed", "codex", 7),
			row("board-wake-not-woken", "codex", 2),
			row("board-wake-not-woken", "agy", 1),
		}}, nil
	}
	d.boardAgents = func(daemon.Paths) (domain.ListAgentsResult, error) {
		return domain.ListAgentsResult{WakeOff: true, Connected: map[string]int{"claude": 3, "unknown": 1}}, nil
	}
	status := boardHookStatusOutput(t, d, state)
	for _, want := range []string{
		"board hook checks, last 14 days (counting since 2026-12-24): claude=40, agy=126 (nudged 2, skipped 124), codex=0, opencode=0\n",
		"board wakes, last 14 days: claude=0, agy=1 (not-woken 1), codex=9 (handed 7, not-woken 2), opencode=0\n",
		"board wake: off; sessions connected now: claude=3, agy=0, opencode=0; codex: no program recorded\n",
		"board hooks detail: opencode: installed, but no check was counted: ",
	} {
		if !strings.Contains(status+"\n", want) {
			t.Errorf("status lacks %q:\n%s", want, status)
		}
	}
	for _, harness := range []string{"agy", "codex"} { // checked; not installed
		if strings.Contains(status, "detail: "+harness) {
			t.Errorf("status complains about %s:\n%s", harness, status)
		}
	}
	d.verbUse = func(daemon.Paths, int) (store.VerbUseReport, error) {
		return store.VerbUseReport{}, errors.New("daemon down")
	}
	status = boardHookStatusOutput(t, d, state)
	if !strings.Contains(status, "board hook checks: unevaluated (daemon down)") || strings.Contains(status, "no check was counted") {
		t.Errorf("status without a daemon:\n%s", status)
	}
}

// Round-2 P1-3 regression: user-modified Agy and OpenCode plugin files are
// refused on reinstall (SHA-256 mismatch) and preserved (with metadata kept) on
// --board-hooks=off.
func TestBoardHooksPreserveUserModifiedPlugins(t *testing.T) {
	d, state, _ := newBoardHooksTestDeps(t, nil)
	if err := installBoardHooks(d, installOpts{boardHooks: "agy,opencode"}); err != nil {
		t.Fatalf("initial install: %v", err)
	}

	agyHooksPath := filepath.Join(agyPluginDir(state.home), "hooks.json")
	customAgy := []byte(`{"user-edit": true}` + "\n")
	if err := os.WriteFile(agyHooksPath, customAgy, 0o644); err != nil {
		t.Fatal(err)
	}
	ocPath := opencodePluginPath(d, state.home)
	customOC := []byte("// user replaced plugin\nexport const UserPlugin = () => ({});\n")
	if err := os.WriteFile(ocPath, customOC, 0o644); err != nil {
		t.Fatal(err)
	}

	// Reinstall must refuse to overwrite modified files.
	if err := installBoardHooks(d, installOpts{boardHooks: "agy"}); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("reinstall modified agy err=%v, want sha256 refusal", err)
	}
	if err := installBoardHooks(d, installOpts{boardHooks: "opencode"}); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("reinstall modified opencode err=%v, want sha256 refusal", err)
	}

	// Uninstall (--board-hooks=off) must preserve modified files AND retain metadata/manifest.
	if err := installBoardHooks(d, installOpts{boardHooks: boardHooksOff}); err != nil {
		t.Fatalf("uninstall with modified plugins: %v", err)
	}
	if got, err := os.ReadFile(agyHooksPath); err != nil || string(got) != string(customAgy) {
		t.Fatalf("modified agy hooks.json was not preserved: got=%q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(agyPluginDir(state.home), agyBoardMarkerName)); err != nil {
		t.Fatalf("agy ownership marker should be preserved when modified file remains: %v", err)
	}
	if got, err := os.ReadFile(ocPath); err != nil || string(got) != string(customOC) {
		t.Fatalf("modified opencode plugin was not preserved: got=%q err=%v", got, err)
	}
	if _, err := os.Stat(boardHooksManifestPath(d, state.home)); err != nil {
		t.Fatalf("central manifest should retain preserved modified harnesses: %v", err)
	}
}

// Round-2 P1-4 regression: Claude/Codex hook matching must never match,
// overwrite, or delete arbitrary user executables sharing the hook-check suffix.
func TestBoardHooksIgnoreArbitraryUserExecutable(t *testing.T) {
	d, state, fakeBin := newBoardHooksTestDeps(t, nil)
	userCmd := "/home/mark/bin/custom-notifier msg hook-check --harness claude"
	if isManagedBoardHookCommand(userCmd, HarnessClaude, "") {
		t.Fatalf("isManagedBoardHookCommand matched arbitrary executable %q without manifest", userCmd)
	}
	if isManagedBoardHookCommand(userCmd, HarnessClaude, "/opt/aira/bin/aira msg hook-check --harness claude") {
		t.Fatalf("isManagedBoardHookCommand matched non-recorded executable %q with manifest", userCmd)
	}
	if !isManagedBoardHookCommand("/opt/aira/bin/aira msg hook-check --harness claude", HarnessClaude, "") {
		t.Fatalf("expected exact basename aira to match without manifest")
	}

	// Seed Claude settings.json with user's custom-notifier hook.
	if err := os.MkdirAll(claudeConfigRoot(state.home), 0o755); err != nil {
		t.Fatal(err)
	}
	initial := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + userCmd + `","timeout":5}]}]}}` + "\n"
	if err := os.WriteFile(claudeSettingsPath(state.home), []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	// Install AIRA board hook alongside user's custom hook -> user hook stays intact.
	if err := installBoardHooks(d, installOpts{boardHooks: "claude"}); err != nil {
		t.Fatalf("install claude: %v", err)
	}
	afterInstall, err := os.ReadFile(claudeSettingsPath(state.home))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(afterInstall), userCmd) {
		t.Fatalf("install clobbered user custom-notifier hook: %s", afterInstall)
	}

	// Uninstall (--board-hooks=off) removes ONLY AIRA's hook, leaving user's intact.
	if err := installBoardHooks(d, installOpts{boardHooks: boardHooksOff}); err != nil {
		t.Fatalf("uninstall claude: %v", err)
	}
	afterOff, err := os.ReadFile(claudeSettingsPath(state.home))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(afterOff), userCmd) {
		t.Fatalf("uninstall deleted user custom-notifier hook: %s", afterOff)
	}
	if strings.Contains(string(afterOff), fakeBin) {
		t.Fatalf("uninstall left AIRA hook behind: %s", afterOff)
	}
}

// Round-3 P1-2 & P1-3 regressions:
//   - Installing only Agy then running --board-hooks=off does not delete a manual
//     `aira msg hook-check --harness claude` handler in ~/.claude/settings.json.
//   - First-time Claude install preserves a user's manual aira hook rather than overwriting it.
//   - Without a manifest, a user-edited OpenCode plugin keeping the marker header
//     is refused on install and preserved on --board-hooks=off.
func TestBoardHooksRound3ManifestAndOpenCodeIntegrity(t *testing.T) {
	t.Run("P1-2 manual aira hook untouched by unrelated harness uninstall and first-time install", func(t *testing.T) {
		d, state, fakeBin := newBoardHooksTestDeps(t, nil)
		manualCmd := "/usr/local/bin/aira msg hook-check --harness claude"
		if err := os.MkdirAll(claudeConfigRoot(state.home), 0o755); err != nil {
			t.Fatal(err)
		}
		initial := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + manualCmd + `","timeout":10}]}]}}` + "\n"
		if err := os.WriteFile(claudeSettingsPath(state.home), []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}

		// Install ONLY agy, then run --board-hooks=off -> Claude must remain untouched!
		if err := installBoardHooks(d, installOpts{boardHooks: "agy"}); err != nil {
			t.Fatalf("install agy: %v", err)
		}
		if err := installBoardHooks(d, installOpts{boardHooks: boardHooksOff}); err != nil {
			t.Fatalf("uninstall after agy-only: %v", err)
		}
		got, err := os.ReadFile(claudeSettingsPath(state.home))
		if err != nil || !strings.Contains(string(got), manualCmd) {
			t.Fatalf("agy-only uninstall deleted user manual claude hook: %s (err=%v)", got, err)
		}

		// First-time Claude install appends AIRA's hook without overwriting manualCmd.
		if err := installBoardHooks(d, installOpts{boardHooks: "claude"}); err != nil {
			t.Fatalf("install claude: %v", err)
		}
		got, err = os.ReadFile(claudeSettingsPath(state.home))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(got), manualCmd) || !strings.Contains(string(got), fakeBin) {
			t.Fatalf("first-time install should preserve manual hook and append AIRA hook: %s", got)
		}
	})

	t.Run("P1-3 modified opencode plugin with marker preserved even when manifest is absent", func(t *testing.T) {
		d, state, fakeBin := newBoardHooksTestDeps(t, nil)
		rendered, err := renderOpenCodePlugin(fakeBin)
		if err != nil {
			t.Fatal(err)
		}
		edited := append(append([]byte(nil), rendered...), []byte("\n// user custom extension\n")...)
		ocPath := opencodePluginPath(d, state.home)
		if err := os.MkdirAll(filepath.Dir(ocPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ocPath, edited, 0o644); err != nil {
			t.Fatal(err)
		}

		// No manifest exists: install must refuse overwrite, --board-hooks=off must preserve it!
		if err := installBoardHooks(d, installOpts{boardHooks: "opencode"}); err == nil {
			t.Fatal("expected install to refuse overwriting user-edited opencode plugin when manifest is absent")
		}
		if err := installBoardHooks(d, installOpts{boardHooks: boardHooksOff}); err != nil {
			t.Fatalf("uninstall opencode: %v", err)
		}
		got, err := os.ReadFile(ocPath)
		if err != nil || string(got) != string(edited) {
			t.Fatalf("modified opencode plugin was not preserved without manifest: got=%q err=%v", got, err)
		}
	})

	t.Run("Round-4 P1 canonical 3-key handler matching and absolute path requirement", func(t *testing.T) {
		// Relative `aira` path must never match fallback.
		if isManagedBoardHookCommand("aira msg hook-check --harness claude", HarnessClaude, "") {
			t.Fatal("relative aira command must not match managed fallback")
		}
		if !isManagedBoardHookCommand("/usr/local/bin/aira msg hook-check --harness claude", HarnessClaude, "") {
			t.Fatal("absolute aira command should match managed fallback")
		}

		d, state, fakeBin := newBoardHooksTestDeps(t, nil)
		if err := installBoardHooks(d, installOpts{boardHooks: "claude"}); err != nil {
			t.Fatalf("install claude: %v", err)
		}
		// Add a user-customized handler with the exact same command but custom timeout:10 and extra key,
		// plus a relative `aira` handler with timeout:5.
		sameCmd := boardHookCommand(fakeBin, HarnessClaude)
		rawSettings := `{"hooks":{"Stop":[` +
			`{"hooks":[{"type":"command","command":"` + sameCmd + `","timeout":5}]},` +
			`{"hooks":[{"type":"command","command":"` + sameCmd + `","timeout":10,"custom":true}]},` +
			`{"hooks":[{"type":"command","command":"aira msg hook-check --harness claude","timeout":5}]}` +
			`]}}` + "\n"
		if err := os.WriteFile(claudeSettingsPath(state.home), []byte(rawSettings), 0o644); err != nil {
			t.Fatal(err)
		}

		// Uninstall removes ONLY the single canonical AIRA-owned handler; both user handlers stay intact!
		if err := installBoardHooks(d, installOpts{boardHooks: boardHooksOff}); err != nil {
			t.Fatalf("uninstall claude: %v", err)
		}
		after, err := os.ReadFile(claudeSettingsPath(state.home))
		if err != nil {
			t.Fatal(err)
		}
		var parsed struct {
			Hooks struct {
				Stop []struct {
					Hooks []map[string]any `json:"hooks"`
				} `json:"Stop"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(after, &parsed); err != nil {
			t.Fatalf("parse after settings: %v\n%s", err, after)
		}
		if len(parsed.Hooks.Stop) != 2 {
			t.Fatalf("expected 2 preserved Stop hook groups, got %d:\n%s", len(parsed.Hooks.Stop), after)
		}
		if parsed.Hooks.Stop[0].Hooks[0]["timeout"] != float64(10) || parsed.Hooks.Stop[0].Hooks[0]["custom"] != true {
			t.Fatalf("customized handler not preserved: %#v", parsed.Hooks.Stop[0].Hooks[0])
		}
		if parsed.Hooks.Stop[1].Hooks[0]["command"] != "aira msg hook-check --harness claude" {
			t.Fatalf("relative aira handler not preserved: %#v", parsed.Hooks.Stop[1].Hooks[0])
		}
	})
}
