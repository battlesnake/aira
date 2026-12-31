package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Non-destructive JSON hook merge/remove/status for harnesses that share the
// `hooks.<event>[]` matcher-group array format:
//   - Claude Code: ~/.claude/settings.json
//   - Codex CLI:   $CODEX_HOME/hooks.json (default ~/.codex/hooks.json)

var (
	codexInlineHooksSectionRE = regexp.MustCompile(`^\s*\[{1,2}\s*hooks(\s*\]|\.)`)
	codexTOMLSectionHeaderRE  = regexp.MustCompile(`^\s*\[{1,2}\s*([^\]]+?)\s*\]{1,2}\s*$`)
	codexFeaturesHooksFalseRE = regexp.MustCompile(`^\s*hooks\s*=\s*false\b`)
)

func preflightJSONHookInstall(d installDeps, root, path, harness, prevCmd string) error {
	if err := checkNoSymlinkChain(d, root, path, false); err != nil {
		return unavailable(fmt.Errorf("board hooks (%s): %w", harness, err))
	}
	rootObj, exists, err := readJSONObject(d, path)
	if err != nil {
		return unavailable(fmt.Errorf("board hooks (%s): parse %s: %w", harness, path, err))
	}
	if !exists {
		return nil
	}
	if _, err := readHookEvents(rootObj, harness); err != nil {
		return unavailable(fmt.Errorf("board hooks (%s): invalid hooks structure in %s: %w", harness, path, err))
	}
	_ = prevCmd
	return nil
}

func installJSONBoardHook(d installDeps, root, path, harness, executable, prevCmd string) (boardHookHarnessRecord, error) {
	if err := checkNoSymlinkChain(d, root, path, false); err != nil {
		return boardHookHarnessRecord{}, unavailable(fmt.Errorf("board hooks (%s): %w", harness, err))
	}
	mode := os.FileMode(0o644)
	if info, err := d.lstat(path); err == nil {
		mode = info.Mode().Perm()
		if mode == 0 {
			mode = 0o644
		}
	}
	rootObj, _, err := readJSONObject(d, path)
	if err != nil {
		return boardHookHarnessRecord{}, unavailable(fmt.Errorf("board hooks (%s): parse %s: %w", harness, path, err))
	}
	desiredCmd := boardHookCommand(executable, harness)
	updated, err := mergeJSONBoardHooks(rootObj, harness, desiredCmd, prevCmd)
	if err != nil {
		return boardHookHarnessRecord{}, unavailable(fmt.Errorf("board hooks (%s): merge %s: %w", harness, path, err))
	}
	if err := d.mkdirAll(filepath.Dir(path), 0o755); err != nil {
		return boardHookHarnessRecord{}, unavailable(fmt.Errorf("board hooks (%s): create %s: %w", harness, filepath.Dir(path), err))
	}
	encoded, err := marshalJSONNoEscape(updated)
	if err != nil {
		return boardHookHarnessRecord{}, unavailable(err)
	}
	if err := atomicWriteFileMode(d, path, encoded, mode); err != nil {
		return boardHookHarnessRecord{}, unavailable(fmt.Errorf("board hooks (%s): %w", harness, err))
	}
	d.logf("installed: board hook (%s) in %s (%s)", harness, path, desiredCmd)
	return boardHookHarnessRecord{
		Kind:      "json_merge",
		Path:      path,
		Command:   desiredCmd,
		Binary:    executable,
		Installed: true,
	}, nil
}

func removeJSONBoardHook(d installDeps, root, path, harness, recordedCmd string, allowFallback, dryRun bool) error {
	if err := checkNoSymlinkChain(d, root, path, false); err != nil {
		d.logf("board hooks (%s): %s left alone (%v)", harness, path, err)
		return nil
	}
	info, err := d.lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return unavailable(fmt.Errorf("board hooks (%s): inspect %s: %w", harness, path, err))
	}
	rootObj, _, err := readJSONObject(d, path)
	if err != nil {
		d.logf("board hooks (%s): %s is not valid JSON (%v); left alone", harness, path, err)
		return nil
	}
	updated, removed, err := pruneJSONBoardHooks(rootObj, harness, recordedCmd, allowFallback)
	if err != nil {
		d.logf("board hooks (%s): %s has unexpected hooks structure (%v); left alone", harness, path, err)
		return nil
	}
	if !removed {
		return nil
	}
	if dryRun {
		d.logf("planned: board hooks (%s): remove AIRA hooks from %s", harness, path)
		return nil
	}
	encoded, err := marshalJSONNoEscape(updated)
	if err != nil {
		return unavailable(err)
	}
	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0o644
	}
	if err := atomicWriteFileMode(d, path, encoded, mode); err != nil {
		return unavailable(fmt.Errorf("board hooks (%s): %w", harness, err))
	}
	d.logf("removed: board hook (%s) from %s", harness, path)
	return nil
}

func statusJSONBoardHook(d installDeps, root, path, harness string, rec boardHookHarnessRecord, tracked bool) boardHookStatus {
	if err := checkNoSymlinkChain(d, root, path, false); err != nil {
		if tracked && rec.Installed {
			return boardHookStatus{state: "modified", detail: err.Error(), binary: rec.Binary}
		}
		return boardHookStatus{state: "absent"}
	}
	rootObj, exists, err := readJSONObject(d, path)
	if err != nil {
		if tracked && rec.Installed {
			return boardHookStatus{state: "modified", detail: fmt.Sprintf("%s is unreadable/invalid JSON (%v)", path, err), binary: rec.Binary}
		}
		return boardHookStatus{state: "absent"}
	}
	if !exists {
		if tracked && rec.Installed {
			return boardHookStatus{state: "modified", detail: fmt.Sprintf("%s is missing", path), binary: rec.Binary}
		}
		return boardHookStatus{state: "absent"}
	}
	events, err := readHookEvents(rootObj, harness)
	var counts []int
	if err == nil {
		counts, err = countJSONBoardHooks(events, harness, rec.Command)
	}
	if err != nil {
		if tracked && rec.Installed {
			return boardHookStatus{state: "modified", detail: fmt.Sprintf("%s has invalid hooks (%v)", path, err), binary: rec.Binary}
		}
		return boardHookStatus{state: "absent"}
	}
	if !tracked || !rec.Installed {
		if slices.Max(counts) > 0 {
			return boardHookStatus{state: "modified", detail: fmt.Sprintf("managed hook present in %s without manifest record", path)}
		}
		return boardHookStatus{state: "absent"}
	}
	for i, h := range jsonBoardHooks(harness) {
		detail := "is altered or missing"
		if counts[i] == 1 {
			continue
		} else if counts[i] > 1 {
			detail = "is there more than once"
		}
		return boardHookStatus{state: "modified", detail: fmt.Sprintf("the %s hook `hook-check --harness %s%s` %s in %s", h.event, harness, h.option, detail, path), binary: rec.Binary}
	}
	return boardHookStatus{state: "ok", binary: rec.Binary}
}

func readJSONObject(d installDeps, path string) (map[string]json.RawMessage, bool, error) {
	data, err := d.readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]json.RawMessage{}, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]json.RawMessage{}, true, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, true, err
	}
	if obj == nil {
		obj = map[string]json.RawMessage{}
	}
	return obj, true, nil
}

// jsonBoardHook is one entry that aira keeps in a harness's `hooks` object.
type jsonBoardHook struct {
	event   string
	option  string // follows the harness's hook command
	timeout int    // seconds
	// asyncRewake: Claude Code runs it beside the session, and its exit code 2
	// starts a turn.
	asyncRewake bool
}

// claudeWaiterTimeoutSeconds is how long a session can be idle and still be
// woken: 7 days. Each turn end starts a new waiter.
const claudeWaiterTimeoutSeconds = 7 * 24 * 3600

// jsonBoardHooks lists the entries of a harness. The end of a turn tells only
// what may continue it; the prompt that starts the next one takes the rest.
//
// covers: AIRA-435, AIRA-445
func jsonBoardHooks(harness string) []jsonBoardHook {
	checks := []jsonBoardHook{
		{event: "Stop", timeout: boardHookTimeoutSeconds},
		{event: "UserPromptSubmit", timeout: boardHookTimeoutSeconds},
	}
	if harness != HarnessClaude {
		return checks
	}
	return append(checks, []jsonBoardHook{
		{event: "Stop", option: " --wait", timeout: claudeWaiterTimeoutSeconds, asyncRewake: true},
		{event: "SessionStart", option: " --wait", timeout: claudeWaiterTimeoutSeconds, asyncRewake: true},
		{event: "SessionEnd", option: " --end", timeout: boardHookTimeoutSeconds},
	}...)
}

// handler encodes the entry for a harness's hook command.
func (h jsonBoardHook) handler(command string) (json.RawMessage, error) {
	fields := map[string]any{"type": "command", "command": command + h.option, "timeout": h.timeout}
	if h.asyncRewake {
		// asyncRewake implies async; a Claude Code that does not know it must still
		// not wait for the waiter.
		fields["async"], fields["asyncRewake"] = true, true
	}
	return marshalCompactJSONNoEscape(fields)
}

// matches reports whether raw is this entry as aira writes it, for the recorded
// command or, when none is recorded and allowFallback is set, for any aira.
func (h jsonBoardHook) matches(raw json.RawMessage, harness, recordedCmd string, allowFallback bool) bool {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return false
	}
	full, _ := fields["command"].(string)
	command, ok := strings.CutSuffix(strings.TrimSpace(full), h.option)
	if !ok || (recordedCmd == "" && !allowFallback) || !isManagedBoardHookCommand(command, harness, recordedCmd) {
		return false
	}
	fields["command"] = command + h.option
	got, err := marshalCompactJSONNoEscape(fields)
	want, wantErr := h.handler(command)
	return err == nil && wantErr == nil && bytes.Equal(got, want)
}

// readHookEvents returns the `hooks` object, empty when there is none, after
// checking that each event aira writes to is an array.
func readHookEvents(rootObj map[string]json.RawMessage, harness string) (map[string]json.RawMessage, error) {
	events := map[string]json.RawMessage{}
	if raw, ok := rootObj["hooks"]; ok && !isJSONNull(raw) {
		if err := json.Unmarshal(raw, &events); err != nil {
			return nil, fmt.Errorf("hooks field is not a JSON object: %w", err)
		}
	}
	for _, h := range jsonBoardHooks(harness) {
		if _, err := hookGroups(events, h.event); err != nil {
			return nil, err
		}
	}
	return events, nil
}

func hookGroups(events map[string]json.RawMessage, event string) ([]json.RawMessage, error) {
	var groups []json.RawMessage
	if raw, ok := events[event]; ok && !isJSONNull(raw) {
		if err := json.Unmarshal(raw, &groups); err != nil {
			return nil, fmt.Errorf("hooks.%s field is not a JSON array: %w", event, err)
		}
	}
	return groups, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func marshalCompactJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// mapHandlers returns groups with each handler replaced by what edit returns, nil
// to drop it. A group that edit emptied goes with it; one that edit left alone,
// or that is not in the known form, is returned byte for byte.
func mapHandlers(groups []json.RawMessage, edit func(json.RawMessage) json.RawMessage) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(groups)+1)
	for _, raw := range groups {
		var group map[string]json.RawMessage
		var handlers []json.RawMessage
		if json.Unmarshal(raw, &group) != nil || json.Unmarshal(group["hooks"], &handlers) != nil {
			out = append(out, raw)
			continue
		}
		kept, edited := make([]json.RawMessage, 0, len(handlers)), false
		for _, handler := range handlers {
			replacement := edit(handler)
			edited = edited || !bytes.Equal(replacement, handler)
			if replacement != nil {
				kept = append(kept, replacement)
			}
		}
		if edited && len(kept) == 0 {
			continue
		}
		if edited {
			var err error
			if group["hooks"], err = marshalCompactJSONNoEscape(kept); err != nil {
				return nil, err
			}
			if raw, err = marshalCompactJSONNoEscape(group); err != nil {
				return nil, err
			}
		}
		out = append(out, raw)
	}
	return out, nil
}

// withHookEvents returns a copy of rootObj with events as its `hooks`; an event
// without groups, and an object without events, is left out.
func withHookEvents(rootObj, events map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	out := maps.Clone(rootObj)
	if len(events) == 0 {
		delete(out, "hooks")
		return out, nil
	}
	encoded, err := marshalCompactJSONNoEscape(events)
	out["hooks"] = encoded
	return out, err
}

func setHookGroups(events map[string]json.RawMessage, event string, groups []json.RawMessage) error {
	if len(groups) == 0 {
		delete(events, event)
		return nil
	}
	encoded, err := marshalCompactJSONNoEscape(groups)
	events[event] = encoded
	return err
}

// mergeJSONBoardHooks inserts or updates the AIRA-managed hooks in place and
// leaves everything else as it is.
func mergeJSONBoardHooks(rootObj map[string]json.RawMessage, harness, desiredCmd, prevCmd string) (map[string]json.RawMessage, error) {
	events, err := readHookEvents(rootObj, harness)
	if err != nil {
		return nil, err
	}
	for _, h := range jsonBoardHooks(harness) {
		desired, err := h.handler(desiredCmd)
		if err != nil {
			return nil, err
		}
		groups, err := hookGroups(events, h.event)
		if err != nil {
			return nil, err
		}
		replaced := false
		groups, err = mapHandlers(groups, func(raw json.RawMessage) json.RawMessage {
			if !replaced && h.matches(raw, harness, prevCmd, false) {
				replaced = true
				return desired
			}
			return raw
		})
		if err != nil {
			return nil, err
		}
		if !replaced {
			group, err := marshalCompactJSONNoEscape(map[string]any{"hooks": []json.RawMessage{desired}})
			if err != nil {
				return nil, err
			}
			groups = append(groups, group)
		}
		if err := setHookGroups(events, h.event, groups); err != nil {
			return nil, err
		}
	}
	return withHookEvents(rootObj, events)
}

// pruneJSONBoardHooks removes the AIRA-managed hooks of a harness and leaves
// everything else as it is.
func pruneJSONBoardHooks(rootObj map[string]json.RawMessage, harness, recordedCmd string, allowFallback bool) (map[string]json.RawMessage, bool, error) {
	events, err := readHookEvents(rootObj, harness)
	if err != nil {
		return nil, false, err
	}
	removedAny := false
	for _, h := range jsonBoardHooks(harness) {
		groups, err := hookGroups(events, h.event)
		if err != nil {
			return nil, false, err
		}
		removed := false
		groups, err = mapHandlers(groups, func(raw json.RawMessage) json.RawMessage {
			if !removed && h.matches(raw, harness, recordedCmd, allowFallback) {
				removed = true
				return nil
			}
			return raw
		})
		if err != nil {
			return nil, false, err
		}
		if !removed {
			continue
		}
		removedAny = true
		if err := setHookGroups(events, h.event, groups); err != nil {
			return nil, false, err
		}
	}
	if !removedAny {
		return rootObj, false, nil
	}
	out, err := withHookEvents(rootObj, events)
	return out, true, err
}

// countJSONBoardHooks counts each AIRA-managed hook of a harness in rootObj.
func countJSONBoardHooks(events map[string]json.RawMessage, harness, recordedCmd string) ([]int, error) {
	var counts []int
	for _, h := range jsonBoardHooks(harness) {
		groups, err := hookGroups(events, h.event)
		if err != nil {
			return nil, err
		}
		n := 0
		_, err = mapHandlers(groups, func(raw json.RawMessage) json.RawMessage {
			if h.matches(raw, harness, recordedCmd, recordedCmd == "") {
				n++
			}
			return raw
		})
		if err != nil {
			return nil, err
		}
		counts = append(counts, n)
	}
	return counts, nil
}

// checkCodexConfigTOML inspects $CODEX_HOME/config.toml (if present as a plain
// regular file) and warns if inline [hooks]/[[hooks.*]] tables or disabled
// [features] hooks = false are detected.
func checkCodexConfigTOML(d installDeps, codexRoot string) {
	tomlPath := filepath.Join(codexRoot, "config.toml")
	info, err := d.lstat(tomlPath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return
	}
	data, err := d.readFile(tomlPath)
	if err != nil {
		return
	}
	inlineHooks, featuresDisabled := inspectCodexConfigTOML(string(data))
	if inlineHooks {
		d.logf("warning: codex: %s defines inline [hooks]/[[hooks.*]]; Codex CLI warns when both config.toml hooks and hooks.json are present", tomlPath)
	}
	if featuresDisabled {
		d.logf("warning: codex: %s sets [features] hooks = false; enable hooks = true so Codex CLI runs hooks.json", tomlPath)
	}
}

func inspectCodexConfigTOML(content string) (hasInlineHooks, featuresHooksDisabled bool) {
	currentSection := ""
	for _, rawLine := range strings.Split(content, "\n") {
		line := stripTOMLComment(rawLine)
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if codexInlineHooksSectionRE.MatchString(trimmed) {
			hasInlineHooks = true
		}
		if matches := codexTOMLSectionHeaderRE.FindStringSubmatch(trimmed); len(matches) == 2 {
			currentSection = strings.TrimSpace(matches[1])
			continue
		}
		if currentSection == "features" && codexFeaturesHooksFalseRE.MatchString(trimmed) {
			featuresHooksDisabled = true
		}
	}
	return hasInlineHooks, featuresHooksDisabled
}

func stripTOMLComment(line string) string {
	inSingle, inDouble, escaped := false, false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return line[:i]
		}
	}
	return line
}
