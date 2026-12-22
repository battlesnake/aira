package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Non-destructive JSON hook merge/remove/status for harnesses that share the
// `hooks.Stop[]` matcher-group array format:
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
	if _, _, err := extractHooksStop(rootObj); err != nil {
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
	updated, err := mergeJSONStopHook(rootObj, harness, desiredCmd, prevCmd)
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
	updated, removed, err := pruneJSONStopHook(rootObj, harness, recordedCmd, allowFallback)
	if err != nil {
		d.logf("board hooks (%s): %s has unexpected hooks structure (%v); left alone", harness, path, err)
		return nil
	}
	if !removed {
		return nil
	}
	if dryRun {
		d.logf("planned: board hooks (%s): remove AIRA Stop hook from %s", harness, path)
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
	_, stopArr, err := extractHooksStop(rootObj)
	if err != nil {
		if tracked && rec.Installed {
			return boardHookStatus{state: "modified", detail: fmt.Sprintf("%s has invalid hooks.Stop (%v)", path, err), binary: rec.Binary}
		}
		return boardHookStatus{state: "absent"}
	}

	exactCount, managedCount := inspectJSONStopHooks(stopArr, harness, rec.Command)
	if tracked && rec.Installed {
		if exactCount == 1 && managedCount == 1 {
			return boardHookStatus{state: "ok", binary: rec.Binary}
		}
		if managedCount == 0 {
			return boardHookStatus{state: "modified", detail: fmt.Sprintf("managed Stop hook missing from %s", path), binary: rec.Binary}
		}
		return boardHookStatus{state: "modified", detail: fmt.Sprintf("managed Stop hook altered or duplicated in %s", path), binary: rec.Binary}
	}
	if managedCount > 0 {
		return boardHookStatus{state: "modified", detail: fmt.Sprintf("managed Stop hook present in %s without manifest record", path)}
	}
	return boardHookStatus{state: "absent"}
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

func extractHooksStop(rootObj map[string]json.RawMessage) (map[string]json.RawMessage, []json.RawMessage, error) {
	hooksMap := map[string]json.RawMessage{}
	if rawHooks, ok := rootObj["hooks"]; ok && !isJSONNull(rawHooks) {
		if err := json.Unmarshal(rawHooks, &hooksMap); err != nil {
			return nil, nil, fmt.Errorf("hooks field is not a JSON object: %w", err)
		}
		if hooksMap == nil {
			hooksMap = map[string]json.RawMessage{}
		}
	}
	var stopArr []json.RawMessage
	if rawStop, ok := hooksMap["Stop"]; ok && !isJSONNull(rawStop) {
		if err := json.Unmarshal(rawStop, &stopArr); err != nil {
			return nil, nil, fmt.Errorf("hooks.Stop field is not a JSON array: %w", err)
		}
	}
	return hooksMap, stopArr, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func canonicalStopHandler(cmd string) map[string]any {
	return map[string]any{
		"type":    "command",
		"command": cmd,
		"timeout": boardHookTimeoutSeconds,
	}
}

func canonicalStopGroupRaw(cmd string) (json.RawMessage, error) {
	group := map[string]any{
		"hooks": []any{canonicalStopHandler(cmd)},
	}
	raw, err := marshalCompactJSONNoEscape(group)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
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

// mergeJSONStopHook inserts or updates the AIRA-managed Stop hook in-place
// while preserving all unrelated top-level keys, other hook events, and user
// Stop hooks untouched.
func mergeJSONStopHook(rootObj map[string]json.RawMessage, harness, desiredCmd, prevCmd string) (map[string]json.RawMessage, error) {
	hooksMap, stopArr, err := extractHooksStop(rootObj)
	if err != nil {
		return nil, err
	}
	desiredHandlerRaw, err := marshalCompactJSONNoEscape(canonicalStopHandler(desiredCmd))
	if err != nil {
		return nil, err
	}

	outStop := make([]json.RawMessage, 0, len(stopArr)+1)
	replaced := false

	for _, entryRaw := range stopArr {
		var group map[string]json.RawMessage
		if err := json.Unmarshal(entryRaw, &group); err != nil || group == nil {
			outStop = append(outStop, entryRaw)
			continue
		}
		rawHandlers, hasHandlers := group["hooks"]
		if !hasHandlers || isJSONNull(rawHandlers) {
			outStop = append(outStop, entryRaw)
			continue
		}
		var handlers []json.RawMessage
		if err := json.Unmarshal(rawHandlers, &handlers); err != nil {
			outStop = append(outStop, entryRaw)
			continue
		}

		newHandlers := make([]json.RawMessage, 0, len(handlers))
		groupTouched := false
		for _, hRaw := range handlers {
			if prevCmd != "" && handlerMatchesManaged(hRaw, harness, prevCmd, false) {
				groupTouched = true
				if !replaced {
					newHandlers = append(newHandlers, json.RawMessage(desiredHandlerRaw))
					replaced = true
				}
				continue
			}
			newHandlers = append(newHandlers, hRaw)
		}
		if !groupTouched {
			outStop = append(outStop, entryRaw)
			continue
		}
		if len(newHandlers) == 0 {
			// Drop duplicate empty AIRA group.
			continue
		}
		encodedHandlers, err := marshalCompactJSONNoEscape(newHandlers)
		if err != nil {
			return nil, err
		}
		group["hooks"] = json.RawMessage(encodedHandlers)
		encodedGroup, err := marshalCompactJSONNoEscape(group)
		if err != nil {
			return nil, err
		}
		outStop = append(outStop, json.RawMessage(encodedGroup))
	}

	if !replaced {
		groupRaw, err := canonicalStopGroupRaw(desiredCmd)
		if err != nil {
			return nil, err
		}
		outStop = append(outStop, groupRaw)
	}

	encodedStop, err := marshalCompactJSONNoEscape(outStop)
	if err != nil {
		return nil, err
	}
	hooksMap["Stop"] = json.RawMessage(encodedStop)
	encodedHooks, err := marshalCompactJSONNoEscape(hooksMap)
	if err != nil {
		return nil, err
	}
	outRoot := make(map[string]json.RawMessage, len(rootObj)+1)
	for k, v := range rootObj {
		outRoot[k] = v
	}
	outRoot["hooks"] = json.RawMessage(encodedHooks)
	return outRoot, nil
}

// pruneJSONStopHook surgically removes AIRA-managed Stop hook handler(s) for
// harness, preserving all other handlers, hook events, and top-level keys.
func pruneJSONStopHook(rootObj map[string]json.RawMessage, harness, recordedCmd string, allowFallback bool) (map[string]json.RawMessage, bool, error) {
	hooksMap, stopArr, err := extractHooksStop(rootObj)
	if err != nil {
		return nil, false, err
	}
	if len(stopArr) == 0 {
		return rootObj, false, nil
	}

	outStop := make([]json.RawMessage, 0, len(stopArr))
	removedAny := false
	for _, entryRaw := range stopArr {
		var group map[string]json.RawMessage
		if err := json.Unmarshal(entryRaw, &group); err != nil || group == nil {
			outStop = append(outStop, entryRaw)
			continue
		}
		rawHandlers, hasHandlers := group["hooks"]
		if !hasHandlers || isJSONNull(rawHandlers) {
			outStop = append(outStop, entryRaw)
			continue
		}
		var handlers []json.RawMessage
		if err := json.Unmarshal(rawHandlers, &handlers); err != nil {
			outStop = append(outStop, entryRaw)
			continue
		}
		newHandlers := make([]json.RawMessage, 0, len(handlers))
		groupRemoved := false
		for _, hRaw := range handlers {
			if handlerMatchesManaged(hRaw, harness, recordedCmd, allowFallback) {
				groupRemoved = true
				removedAny = true
				continue
			}
			newHandlers = append(newHandlers, hRaw)
		}
		if !groupRemoved {
			outStop = append(outStop, entryRaw)
			continue
		}
		if len(newHandlers) == 0 {
			// Entire group contained only AIRA-managed handler(s); drop it.
			continue
		}
		encodedHandlers, err := marshalCompactJSONNoEscape(newHandlers)
		if err != nil {
			return nil, false, err
		}
		group["hooks"] = json.RawMessage(encodedHandlers)
		encodedGroup, err := marshalCompactJSONNoEscape(group)
		if err != nil {
			return nil, false, err
		}
		outStop = append(outStop, json.RawMessage(encodedGroup))
	}
	if !removedAny {
		return rootObj, false, nil
	}

	outRoot := make(map[string]json.RawMessage, len(rootObj))
	for k, v := range rootObj {
		outRoot[k] = v
	}
	if len(outStop) == 0 {
		delete(hooksMap, "Stop")
	} else {
		encodedStop, err := marshalCompactJSONNoEscape(outStop)
		if err != nil {
			return nil, false, err
		}
		hooksMap["Stop"] = json.RawMessage(encodedStop)
	}
	if len(hooksMap) == 0 {
		delete(outRoot, "hooks")
	} else {
		encodedHooks, err := marshalCompactJSONNoEscape(hooksMap)
		if err != nil {
			return nil, false, err
		}
		outRoot["hooks"] = json.RawMessage(encodedHooks)
	}
	return outRoot, true, nil
}

func handlerMatchesManaged(raw json.RawMessage, harness, recordedCmd string, allowFallback bool) bool {
	var h struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		return false
	}
	if h.Type != "" && h.Type != "command" {
		return false
	}
	if recordedCmd != "" {
		return strings.TrimSpace(h.Command) == strings.TrimSpace(recordedCmd)
	}
	if !allowFallback {
		return false
	}
	// Manifest-absent fallback: require exact canonical command shape AND
	// canonical AIRA timeout so user-authored manual hooks are left intact.
	if h.Type != "command" || h.Timeout != boardHookTimeoutSeconds {
		return false
	}
	return isManagedBoardHookCommand(h.Command, harness, "")
}

func inspectJSONStopHooks(stopArr []json.RawMessage, harness, expectedCmd string) (exactCount, managedCount int) {
	for _, entryRaw := range stopArr {
		var group struct {
			Hooks []json.RawMessage `json:"hooks"`
		}
		if err := json.Unmarshal(entryRaw, &group); err != nil {
			continue
		}
		for _, hRaw := range group.Hooks {
			if !handlerMatchesManaged(hRaw, harness, expectedCmd, expectedCmd == "") {
				continue
			}
			managedCount++
			var h struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			}
			if err := json.Unmarshal(hRaw, &h); err == nil {
				if h.Type == "command" && expectedCmd != "" && h.Command == expectedCmd && h.Timeout == boardHookTimeoutSeconds {
					exactCount++
				}
			}
		}
	}
	return exactCount, managedCount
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
