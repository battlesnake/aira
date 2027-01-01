package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/runner"
	"aira/internal/store"
)

const (
	// Harness identifiers accepted by --board-hooks and RunBoardHooks.
	HarnessClaude   = "claude"
	HarnessAgy      = "agy"
	HarnessCodex    = "codex"
	HarnessOpenCode = "opencode"

	boardHooksAuto = "auto"
	boardHooksAll  = "all"
	boardHooksOff  = "off"

	boardHooksManifestSchema = 1
	boardHooksManifestName   = "board-hooks.json"
	boardHookTimeoutSeconds  = 5
)

var allBoardHookHarnesses = []string{
	HarnessClaude,
	HarnessAgy,
	HarnessCodex,
	HarnessOpenCode,
}

type boardHooksManifest struct {
	Schema    int                               `json:"schema"`
	Binary    string                            `json:"binary"`
	UpdatedAt string                            `json:"updated_at,omitempty"`
	Harnesses map[string]boardHookHarnessRecord `json:"harnesses"`
}

type boardHookHarnessRecord struct {
	Kind      string            `json:"kind"` // "json_merge" | "agy_plugin" | "opencode_plugin"
	Path      string            `json:"path"`
	Command   string            `json:"command,omitempty"`
	SHA256    string            `json:"sha256,omitempty"`
	Files     map[string]string `json:"files,omitempty"`
	Binary    string            `json:"binary"`
	Installed bool              `json:"installed"`
}

type boardHookStatus struct {
	state  string // "ok" | "modified" | "absent"
	detail string
	binary string
}

// RunBoardHooks installs or removes post-turn `aira msg` notification hooks for
// supported coding harnesses without touching systemd units or the AIRA daemon.
//
// target may be:
//   - "" (auto-detect harnesses whose config root exists)
//   - "all" (all supported harnesses: claude, agy, codex, opencode)
//   - "off" (remove all AIRA-managed board hooks cleanly)
//   - comma-separated subset of "claude,agy,codex,opencode"
func RunBoardHooks(target string, dryRun bool, stdout io.Writer) error {
	if stdout == nil {
		stdout = io.Discard
	}
	spec := boardHooksAuto
	if strings.TrimSpace(target) != "" {
		parsed, err := parseBoardHooksValue(target)
		if err != nil {
			return err
		}
		spec = parsed
	}
	d := realInstallDeps()
	d.logf = func(format string, values ...any) { _, _ = fmt.Fprintf(stdout, format+"\n", values...) }
	return installBoardHooks(d, installOpts{boardHooks: spec, dryRun: dryRun})
}

// parseBoardHooksValue validates the value passed to --board-hooks=<value>.
// Bare --board-hooks (no '=') is handled by the caller as boardHooksAuto.
func parseBoardHooksValue(raw string) (string, error) {
	if raw == "" {
		return "", argumentInvalid("--board-hooks takes no value (auto-detect), =all, =off, or a comma-separated list of claude,agy,codex,opencode")
	}
	if raw == boardHooksOff {
		return boardHooksOff, nil
	}
	if raw == boardHooksAll {
		return boardHooksAll, nil
	}
	parts := strings.Split(raw, ",")
	selected := map[string]bool{}
	for _, part := range parts {
		name := strings.TrimSpace(part)
		if name == "" {
			return "", argumentInvalid(fmt.Sprintf("--board-hooks=%q contains an empty harness name; expected all, off, or a comma-separated list of claude,agy,codex,opencode", raw))
		}
		if !slices.Contains(allBoardHookHarnesses, name) {
			return "", argumentInvalid(fmt.Sprintf("--board-hooks: unknown harness %q; expected all, off, or a comma-separated list of claude,agy,codex,opencode", name))
		}
		selected[name] = true
	}
	ordered := make([]string, 0, len(selected))
	for _, h := range allBoardHookHarnesses {
		if selected[h] {
			ordered = append(ordered, h)
		}
	}
	return strings.Join(ordered, ","), nil
}

// installBoardHooks applies --board-hooks[=all|off|<list>]. Omitted flag is a
// no-op so ordinary re-installs preserve existing hooks untouched.
func installBoardHooks(d installDeps, opts installOpts) error {
	if opts.boardHooks == "" {
		return nil
	}
	d = fillInstallDeps(d)
	home, err := installHome(d)
	if err != nil {
		return err
	}
	if opts.boardHooks == boardHooksOff {
		return removeBoardHooks(d, home, opts.dryRun)
	}
	return writeBoardHooks(d, home, opts.boardHooks, opts.dryRun)
}

// runBoardWake switches off or on all wakes of stopped sessions. The installed
// hooks stay, and turn notices go on.
//
// covers: AIRA-435
func runBoardWake(d installDeps, value string) error {
	paths, err := d.daemonPaths()
	if err == nil {
		err = d.boardWake(paths, value == "off")
	}
	if err != nil {
		return unavailable(fmt.Errorf("the daemon did not take --board-wake=%s: %w", value, err))
	}
	d.logf("board wake: %s", value)
	return nil
}

func resolveBoardHookTargets(d installDeps, home, spec string) ([]string, error) {
	switch spec {
	case boardHooksAll:
		return append([]string(nil), allBoardHookHarnesses...), nil
	case boardHooksAuto:
		var detected []string
		for _, h := range allBoardHookHarnesses {
			root := harnessConfigRoot(d, home, h)
			info, err := d.stat(root)
			if err == nil && info.IsDir() {
				detected = append(detected, h)
			}
		}
		return detected, nil
	default:
		normalized, err := parseBoardHooksValue(spec)
		if err != nil {
			return nil, err
		}
		if normalized == boardHooksAll {
			return append([]string(nil), allBoardHookHarnesses...), nil
		}
		return strings.Split(normalized, ","), nil
	}
}

func writeBoardHooks(d installDeps, home, spec string, dryRun bool) error {
	executable, err := resolveInstallExecutable(d)
	if err != nil {
		return err
	}
	targets, err := resolveBoardHookTargets(d, home, spec)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		d.logf("board hooks: no supported harness config roots found (~/.claude, ~/.gemini, ~/.codex, ~/.config/opencode); pass --board-hooks=all or --board-hooks=claude,agy,codex,opencode to install explicitly")
		return nil
	}

	manifest, manifestPresent, manifestErr := loadBoardHooksManifest(d, home)
	if manifestErr != nil {
		if !dryRun {
			return unavailable(fmt.Errorf("board hooks manifest %s cannot be trusted: %w", boardHooksManifestPath(d, home), manifestErr))
		}
		d.logf("warning: board hooks manifest %s is unreadable: %v", boardHooksManifestPath(d, home), manifestErr)
	}
	if !manifestPresent || manifest.Harnesses == nil {
		manifest = boardHooksManifest{
			Schema:    boardHooksManifestSchema,
			Harnesses: map[string]boardHookHarnessRecord{},
		}
	}

	if dryRun {
		for _, h := range targets {
			planBoardHookInstall(d, home, h, executable)
		}
		return nil
	}

	// Pre-flight check manifest path and every selected target before writing
	// any file, so a symlink or foreign/corrupt config aborts cleanly with zero
	// partial writes.
	if err := checkNoSymlinkChain(d, xdgConfigHome(d, home), boardHooksManifestPath(d, home), false); err != nil {
		return unavailable(err)
	}
	for _, h := range targets {
		if err := preflightBoardHookInstall(d, home, h, manifest.Harnesses[h]); err != nil {
			return err
		}
	}

	for _, h := range targets {
		rec, err := installSingleBoardHook(d, home, h, executable, manifest.Harnesses[h])
		if err != nil {
			return err
		}
		manifest.Harnesses[h] = rec
	}

	manifest.Schema = boardHooksManifestSchema
	manifest.Binary = executable
	manifest.UpdatedAt = d.now().UTC().Format(time.RFC3339)
	if err := saveBoardHooksManifest(d, home, manifest); err != nil {
		return unavailable(fmt.Errorf("save board hooks manifest: %w", err))
	}
	return nil
}

func planBoardHookInstall(d installDeps, home, harness, executable string) {
	switch harness {
	case HarnessClaude:
		path := claudeSettingsPath(home)
		d.logf("planned: board hooks (%s): merge Stop, UserPromptSubmit, SessionStart and SessionEnd hooks into %s (%s)", harness, path, boardHookCommand(executable, harness))
	case HarnessCodex:
		codexRoot := codexConfigRoot(d, home)
		path := codexHooksPath(d, home)
		checkCodexConfigTOML(d, codexRoot)
		d.logf("planned: board hooks (%s): merge Stop and UserPromptSubmit hooks into %s (%s)", harness, path, boardHookCommand(executable, harness))
		d.logf("codex: trust %s via /hooks in Codex CLI (and ensure [features] hooks = true if disabled)", path)
	case HarnessAgy:
		dir := agyPluginDir(home)
		d.logf("planned: board hooks (%s): install plugin in %s (%s)", harness, dir, boardHookCommand(executable, harness))
	case HarnessOpenCode:
		path := opencodePluginPath(d, home)
		d.logf("planned: board hooks (%s): install plugin %s (aira binary %s)", harness, path, executable)
	}
}

func preflightBoardHookInstall(d installDeps, home, harness string, prev boardHookHarnessRecord) error {
	switch harness {
	case HarnessClaude:
		return preflightJSONHookInstall(d, claudeConfigRoot(home), claudeSettingsPath(home), HarnessClaude, prev.Command)
	case HarnessCodex:
		return preflightJSONHookInstall(d, codexConfigRoot(d, home), codexHooksPath(d, home), HarnessCodex, prev.Command)
	case HarnessAgy:
		return preflightAgyPluginInstall(d, home)
	case HarnessOpenCode:
		return preflightOpenCodePluginInstall(d, home, prev)
	default:
		return argumentInvalid(fmt.Sprintf("unknown board hook harness %q", harness))
	}
}

func installSingleBoardHook(d installDeps, home, harness, executable string, prev boardHookHarnessRecord) (boardHookHarnessRecord, error) {
	recordedCmd := ""
	if prev.Installed {
		recordedCmd = prev.Command
	}
	switch harness {
	case HarnessClaude:
		return installJSONBoardHook(d, claudeConfigRoot(home), claudeSettingsPath(home), HarnessClaude, executable, recordedCmd)
	case HarnessCodex:
		codexRoot := codexConfigRoot(d, home)
		checkCodexConfigTOML(d, codexRoot)
		rec, err := installJSONBoardHook(d, codexRoot, codexHooksPath(d, home), HarnessCodex, executable, recordedCmd)
		if err != nil {
			return boardHookHarnessRecord{}, err
		}
		d.logf("codex: trust %s via /hooks in Codex CLI (and ensure [features] hooks = true if disabled)", rec.Path)
		return rec, recordCodexWake(d)
	case HarnessAgy:
		return installAgyBoardPlugin(d, home, executable)
	case HarnessOpenCode:
		return installOpenCodeBoardPlugin(d, home, executable, prev)
	default:
		return boardHookHarnessRecord{}, argumentInvalid(fmt.Sprintf("unknown board hook harness %q", harness))
	}
}

// recordCodexWake tells the daemon where codex is, so that it can wake a Codex
// session. Without codex on PATH it records nothing and does not fail.
//
// covers: AIRA-435
func recordCodexWake(d installDeps) error {
	paths, err := d.daemonPaths()
	if err != nil {
		return unavailable(err)
	}
	binary, err := d.lookPath("codex")
	if err == nil {
		binary, err = d.abs(binary)
	}
	if err != nil {
		// This one shell may lack it, so an earlier record stays.
		d.logf("warning: codex: not found on PATH (%v); a stopped Codex session is woken only through a codex recorded earlier (see `aira install --status`); `aira install --board-hooks=codex` records it", err)
		return nil
	}
	rec := runner.CodexWake{Binary: binary}
	if d.getenv != nil {
		rec.Home = strings.TrimSpace(d.getenv("CODEX_HOME"))
	}
	encoded, err := marshalJSONNoEscape(rec)
	if err != nil {
		return unavailable(err)
	}
	path := runner.CodexWakePathFor(paths.StateHome)
	if err := d.mkdirAll(filepath.Dir(path), 0o700); err != nil {
		return unavailable(err)
	}
	if err := atomicWriteFileMode(d, path, encoded, 0o600); err != nil {
		return unavailable(err)
	}
	d.logf("codex: the daemon wakes a stopped session with %s queue", binary)
	return nil
}

func removeCodexWake(d installDeps) error {
	paths, err := d.daemonPaths()
	if err == nil {
		err = d.remove(runner.CodexWakePathFor(paths.StateHome))
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return unavailable(fmt.Errorf("remove the codex wake record: %w", err))
	}
	return nil
}

func removeBoardHooks(d installDeps, home string, dryRun bool) error {
	manifest, manifestPresent, manifestErr := loadBoardHooksManifest(d, home)
	if manifestErr != nil {
		d.logf("warning: board hooks manifest %s is unreadable (%v); proceeding with safe per-harness cleanup", boardHooksManifestPath(d, home), manifestErr)
	}
	trustManifest := manifestPresent && manifestErr == nil
	retained := map[string]boardHookHarnessRecord{}
	for _, h := range allBoardHookHarnesses {
		prev := manifest.Harnesses[h]
		if trustManifest && !prev.Installed {
			continue
		}
		switch h {
		case HarnessClaude:
			if err := removeJSONBoardHook(d, claudeConfigRoot(home), claudeSettingsPath(home), HarnessClaude, prev.Command, !trustManifest, dryRun); err != nil {
				return err
			}
		case HarnessCodex:
			if err := removeJSONBoardHook(d, codexConfigRoot(d, home), codexHooksPath(d, home), HarnessCodex, prev.Command, !trustManifest, dryRun); err != nil {
				return err
			}
			if !dryRun {
				if err := removeCodexWake(d); err != nil {
					return err
				}
			}
		case HarnessAgy:
			preserved, err := removeAgyBoardPlugin(d, home, dryRun)
			if err != nil {
				return err
			}
			if preserved && prev.Installed {
				retained[HarnessAgy] = prev
			}
		case HarnessOpenCode:
			preserved, err := removeOpenCodeBoardPlugin(d, home, prev, dryRun)
			if err != nil {
				return err
			}
			if preserved && prev.Installed {
				retained[HarnessOpenCode] = prev
			}
		}
	}
	if dryRun {
		if len(retained) == 0 {
			if _, err := d.lstat(boardHooksManifestPath(d, home)); err == nil {
				d.logf("planned: remove board hooks manifest %s", boardHooksManifestPath(d, home))
			}
		}
		return nil
	}
	if len(retained) > 0 {
		updated := boardHooksManifest{
			Schema:    boardHooksManifestSchema,
			Harnesses: retained,
		}
		return saveBoardHooksManifest(d, home, updated)
	}
	return removeBoardHooksManifest(d, home)
}

// reportBoardHooksStatus prints the `board hooks:` facet for `aira install --status`.
func reportBoardHooksStatus(d installDeps) {
	home, err := installHome(d)
	if err != nil {
		d.logf("board hooks: unevaluated (%v)", err)
		return
	}
	manifest, manifestPresent, manifestErr := loadBoardHooksManifest(d, home)
	if manifestErr != nil {
		d.logf("board hooks: claude=modified, agy=modified, codex=modified, opencode=modified")
		d.logf("board hooks detail: manifest %s is unreadable: %v", boardHooksManifestPath(d, home), manifestErr)
		return
	}
	statuses := map[string]boardHookStatus{}
	for _, h := range allBoardHookHarnesses {
		rec, tracked := manifest.Harnesses[h]
		if !manifestPresent {
			tracked = false
		}
		switch h {
		case HarnessClaude:
			statuses[h] = statusJSONBoardHook(d, claudeConfigRoot(home), claudeSettingsPath(home), HarnessClaude, rec, tracked)
		case HarnessCodex:
			statuses[h] = statusJSONBoardHook(d, codexConfigRoot(d, home), codexHooksPath(d, home), HarnessCodex, rec, tracked)
		case HarnessAgy:
			statuses[h] = statusAgyBoardPlugin(d, home, rec, tracked)
		case HarnessOpenCode:
			statuses[h] = statusOpenCodeBoardPlugin(d, home, rec, tracked)
		}
	}
	d.logf("board hooks: claude=%s, agy=%s, codex=%s, opencode=%s",
		statuses[HarnessClaude].state,
		statuses[HarnessAgy].state,
		statuses[HarnessCodex].state,
		statuses[HarnessOpenCode].state,
	)

	reportBoardHookChecks(d, statuses)
	reportBoardWake(d)

	seenBinaries := map[string]bool{}
	var binaries []string
	anyActive := false
	for _, h := range allBoardHookHarnesses {
		st := statuses[h]
		if st.state != "absent" {
			anyActive = true
		}
		if st.detail != "" {
			d.logf("board hooks detail: %s: %s", h, st.detail)
		}
		if st.binary != "" && !seenBinaries[st.binary] {
			seenBinaries[st.binary] = true
			binaries = append(binaries, st.binary)
		}
	}
	if anyActive && len(binaries) == 0 && manifestPresent && manifest.Binary != "" {
		binaries = append(binaries, manifest.Binary)
	}
	sort.Strings(binaries)
	for _, bin := range binaries {
		if _, statErr := d.stat(bin); statErr == nil {
			d.logf("board hooks binary: ok (%s)", bin)
		} else {
			d.logf("board hooks binary: absent (%s); re-run `aira install --board-hooks` from the aira you want hooks to call", bin)
		}
	}
}

const boardHookChecksDays = 14

// reportBoardHookChecks says how often each harness ran its hook and what came of
// it. A state of "ok" is only about the installed file: a harness can refuse to
// load it, and a hook can give up every time.
//
// covers: AIRA-428
func reportBoardHookChecks(d installDeps, statuses map[string]boardHookStatus) {
	paths, err := d.daemonPaths()
	var report store.VerbUseReport
	if err == nil {
		report, err = d.verbUse(paths, boardHookChecksDays)
	}
	if err != nil {
		d.logf("board hook checks: unevaluated (%v)", err)
		return
	}
	if report.CountingSince == "" {
		d.logf("board hook checks: none counted yet for any harness")
		return
	}
	line, totals := countsPerHarness(report, daemon.VerbUseHookCheck)
	var unseen []string
	for _, h := range allBoardHookHarnesses {
		if totals[h] == 0 && statuses[h].state != "absent" {
			unseen = append(unseen, h)
		}
	}
	d.logf("board hook checks, last %d days (counting since %s): %s", boardHookChecksDays, report.CountingSince, line)
	for _, h := range unseen {
		d.logf("board hooks detail: %s: installed, but no check was counted: either %s has not finished a turn since, or it does not load or run the hook", h, h)
	}
	line, _ = countsPerHarness(report, daemon.VerbUseBoardWake)
	d.logf("board wakes, last %d days: %s", boardHookChecksDays, line)
}

// reportBoardWake says whether stopped sessions are woken and which could be now.
//
// covers: AIRA-435
func reportBoardWake(d installDeps) {
	paths, err := d.daemonPaths()
	var board domain.ListAgentsResult
	if err == nil {
		board, err = d.boardAgents(paths)
	}
	if err != nil {
		d.logf("board wake: unevaluated (%v)", err)
		return
	}
	state, codex := "on", "no program recorded"
	if board.WakeOff {
		state = "off"
	}
	if rec, ok := runner.ReadCodexWake(runner.CodexWakePathFor(paths.StateHome)); ok {
		codex = rec.Binary + " queue"
	}
	d.logf("board wake: %s; sessions connected now: claude=%d, agy=%d, opencode=%d; codex: %s",
		state, board.Connected[HarnessClaude], board.Connected[HarnessAgy], board.Connected[HarnessOpenCode], codex)
}

// countsPerHarness sums the counted verbs prefix and prefix-<outcome> of each
// harness, as text and as totals.
func countsPerHarness(report store.VerbUseReport, prefix string) (string, map[string]int64) {
	totals, outcomes := map[string]int64{}, map[string]map[string]int64{}
	for _, row := range report.Rows {
		suffix, counted := strings.CutPrefix(row.Verb, prefix)
		if !counted {
			continue
		}
		totals[row.Harness] += row.Count
		if outcome := strings.TrimPrefix(suffix, "-"); outcome != "" {
			if outcomes[row.Harness] == nil {
				outcomes[row.Harness] = map[string]int64{}
			}
			outcomes[row.Harness][outcome] += row.Count
		}
	}
	var line []string
	for _, h := range allBoardHookHarnesses {
		text := fmt.Sprintf("%s=%d", h, totals[h])
		if len(outcomes[h]) > 0 {
			var parts []string
			for _, outcome := range sortedKeys(outcomes[h]) {
				parts = append(parts, fmt.Sprintf("%s %d", outcome, outcomes[h][outcome]))
			}
			text += " (" + strings.Join(parts, ", ") + ")"
		}
		line = append(line, text)
	}
	return strings.Join(line, ", "), totals
}

func xdgConfigHome(d installDeps, home string) string {
	if d.getenv != nil {
		if xdg := strings.TrimSpace(d.getenv("XDG_CONFIG_HOME")); xdg != "" {
			return filepath.Clean(xdg)
		}
	}
	return filepath.Join(filepath.Clean(home), ".config")
}

func boardHooksManifestPath(d installDeps, home string) string {
	return filepath.Join(xdgConfigHome(d, home), "aira", boardHooksManifestName)
}

func harnessConfigRoot(d installDeps, home, harness string) string {
	switch harness {
	case HarnessClaude:
		return claudeConfigRoot(home)
	case HarnessAgy:
		return agyConfigRoot(home)
	case HarnessCodex:
		return codexConfigRoot(d, home)
	case HarnessOpenCode:
		return opencodeConfigRoot(d, home)
	default:
		return ""
	}
}

func claudeConfigRoot(home string) string {
	return filepath.Join(filepath.Clean(home), ".claude")
}

func claudeSettingsPath(home string) string {
	return filepath.Join(claudeConfigRoot(home), "settings.json")
}

func agyConfigRoot(home string) string {
	return filepath.Join(filepath.Clean(home), ".gemini")
}

func agyPluginDir(home string) string {
	return filepath.Join(agyConfigRoot(home), "config", "plugins", agyBoardPluginDirName)
}

func codexConfigRoot(d installDeps, home string) string {
	if d.getenv != nil {
		if codexHome := strings.TrimSpace(d.getenv("CODEX_HOME")); codexHome != "" {
			return filepath.Clean(codexHome)
		}
	}
	return filepath.Join(filepath.Clean(home), ".codex")
}

func codexHooksPath(d installDeps, home string) string {
	return filepath.Join(codexConfigRoot(d, home), "hooks.json")
}

func opencodeConfigRoot(d installDeps, home string) string {
	return filepath.Join(xdgConfigHome(d, home), "opencode")
}

func opencodePluginPath(d installDeps, home string) string {
	return filepath.Join(opencodeConfigRoot(d, home), "plugins", opencodeBoardPluginFile)
}

func resolveInstallExecutable(d installDeps) (string, error) {
	executable, err := d.executable()
	if err != nil {
		return "", unavailable(fmt.Errorf("resolve running executable for board hooks: %w", err))
	}
	if executable, err = d.abs(executable); err != nil {
		return "", unavailable(fmt.Errorf("make board hooks aira binary path absolute: %w", err))
	}
	if !filepath.IsAbs(executable) {
		return "", unavailable(fmt.Errorf("board hooks must invoke aira by an absolute path, got %q", executable))
	}
	return executable, nil
}

func boardHookCommand(executable, harness string) string {
	return shellQuotePOSIX(executable) + " msg hook-check --harness " + harness
}

func shellQuotePOSIX(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '/' || c == '.' || c == '_' || c == '-' || c == ':' || c == '@' || c == '+') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// isManagedBoardHookCommand returns true when cmd is an AIRA-managed board
// hook invocation for harness. When recordedCmd is present in the manifest,
// only an exact match is accepted so user-supplied commands with the same
// suffix are never clobbered. Without a manifest, only an unchained invocation
// whose executable basename is literally "aira" matches.
func isManagedBoardHookCommand(cmd, harness, recordedCmd string) bool {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return false
	}
	if recordedCmd != "" {
		return trimmed == strings.TrimSpace(recordedCmd)
	}
	suffix := " msg hook-check --harness " + harness
	if !strings.HasSuffix(trimmed, suffix) {
		return false
	}
	prefix := strings.TrimSpace(strings.TrimSuffix(trimmed, suffix))
	if prefix == "" {
		return false
	}
	var execPath string
	if strings.HasPrefix(prefix, "'") && strings.HasSuffix(prefix, "'") && len(prefix) >= 2 {
		// Validate POSIX single-quoted token: only `'\''` may appear between quotes.
		inner := prefix[1 : len(prefix)-1]
		cleaned := strings.ReplaceAll(inner, `'\''`, "")
		if strings.Contains(cleaned, "'") {
			return false
		}
		execPath = strings.ReplaceAll(inner, `'\''`, "'")
	} else {
		// Unquoted single binary path: must contain no whitespace or shell operators.
		if strings.ContainsAny(prefix, " \t\r\n;|&$`()<>\"'\\") {
			return false
		}
		execPath = prefix
	}
	return filepath.IsAbs(execPath) && filepath.Base(execPath) == "aira"
}

// checkNoSymlinkChain inspects every existing path component from root
// (inclusive) down to target (inclusive) using lstat. Intermediate components
// must be real directories (not symlinks); the final component, if it exists,
// must not be a symlink and must be a directory iff expectDir is true (else a
// regular file).
func checkNoSymlinkChain(d installDeps, root, target string, expectDir bool) error {
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("target %s is outside root %s", cleanTarget, cleanRoot)
	}
	parts := []string{cleanRoot}
	if rel != "." {
		cur := cleanRoot
		for _, seg := range strings.Split(rel, string(filepath.Separator)) {
			if seg == "" || seg == "." {
				continue
			}
			cur = filepath.Join(cur, seg)
			parts = append(parts, cur)
		}
	}
	for idx, p := range parts {
		isLast := idx == len(parts)-1
		info, lstatErr := d.lstat(p)
		if errors.Is(lstatErr, fs.ErrNotExist) {
			return nil
		}
		if lstatErr != nil {
			return fmt.Errorf("inspect %s: %w", p, lstatErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink; refusing to write through it", p)
		}
		if !isLast || expectDir {
			if !info.IsDir() {
				return fmt.Errorf("%s exists and is not a directory", p)
			}
		} else {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("%s exists and is not a regular file", p)
			}
		}
	}
	return nil
}

func atomicWriteFileMode(d installDeps, path string, data []byte, mode os.FileMode) error {
	if mode == 0 {
		mode = 0o644
	}
	tmpDir, err := d.mkdirTemp(filepath.Dir(path), ".aira-tmp-")
	if err != nil {
		return fmt.Errorf("create a temp directory beside %s: %w", path, err)
	}
	defer os.RemoveAll(tmpDir)
	tmp := filepath.Join(tmpDir, "file")
	if err := d.writeFile(tmp, data, mode); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if err := d.rename(tmp, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}

func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func loadBoardHooksManifest(d installDeps, home string) (boardHooksManifest, bool, error) {
	path := boardHooksManifestPath(d, home)
	if err := checkNoSymlinkChain(d, xdgConfigHome(d, home), path, false); err != nil {
		return boardHooksManifest{}, true, err
	}
	data, err := d.readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return boardHooksManifest{Schema: boardHooksManifestSchema, Harnesses: map[string]boardHookHarnessRecord{}}, false, nil
	}
	if err != nil {
		return boardHooksManifest{}, true, err
	}
	var m boardHooksManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return boardHooksManifest{}, true, fmt.Errorf("invalid JSON: %w", err)
	}
	if m.Schema != boardHooksManifestSchema || m.Harnesses == nil {
		return boardHooksManifest{}, true, fmt.Errorf("unsupported schema %d", m.Schema)
	}
	return m, true, nil
}

func saveBoardHooksManifest(d installDeps, home string, m boardHooksManifest) error {
	path := boardHooksManifestPath(d, home)
	if err := checkNoSymlinkChain(d, xdgConfigHome(d, home), path, false); err != nil {
		return err
	}
	if err := d.mkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	encoded, err := marshalJSONNoEscape(m)
	if err != nil {
		return err
	}
	return atomicWriteFileMode(d, path, encoded, 0o644)
}

func removeBoardHooksManifest(d installDeps, home string) error {
	path := boardHooksManifestPath(d, home)
	info, err := d.lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return unavailable(fmt.Errorf("inspect %s: %w", path, err))
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		d.logf("board hooks: %s is not a regular file aira wrote; left alone", path)
		return nil
	}
	if err := d.remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return unavailable(fmt.Errorf("remove %s: %w", path, err))
	}
	return nil
}
