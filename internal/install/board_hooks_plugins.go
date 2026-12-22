package install

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

//go:embed boardhooks/agy/plugin.json boardhooks/agy/hooks.json boardhooks/opencode/aira-board.js
var boardHooksFS embed.FS

const (
	agyBoardPluginDirName = "aira-board"
	agyBoardMarkerName    = ".aira-managed.json"
	agyBoardCommandToken  = `"@@AIRA_COMMAND@@"`

	opencodeBoardPluginFile   = "aira-board.js"
	opencodeBoardBinaryToken  = "'@@AIRA_BINARY@@'"
	opencodeBoardManageMarker = "// aira-managed: board-hook-opencode"
)

type agyBoardMarker struct {
	Schema int               `json:"schema"`
	Binary string            `json:"binary"`
	Files  map[string]string `json:"files"` // relative filename -> sha256 hex
}

func agyShippedTemplates() (map[string][]byte, error) {
	files := map[string][]byte{}
	for _, rel := range []string{"plugin.json", "hooks.json"} {
		data, err := boardHooksFS.ReadFile("boardhooks/agy/" + rel)
		if err != nil {
			return nil, fmt.Errorf("embedded agy board plugin is missing %s: %w", rel, err)
		}
		files[rel] = data
	}
	return files, nil
}

func renderAgyPluginFiles(executable string) (map[string][]byte, string, error) {
	files, err := agyShippedTemplates()
	if err != nil {
		return nil, "", err
	}
	cmd := boardHookCommand(executable, HarnessAgy)
	cmdLiteral, err := marshalCompactJSONNoEscape(cmd)
	if err != nil {
		return nil, "", err
	}
	if bytes.Count(files["hooks.json"], []byte(agyBoardCommandToken)) != 1 {
		return nil, "", errors.New("embedded agy board plugin: command token must appear exactly once in hooks.json")
	}
	files["hooks.json"] = bytes.Replace(files["hooks.json"], []byte(agyBoardCommandToken), cmdLiteral, 1)
	return files, cmd, nil
}

func readAgyBoardMarker(d installDeps, dir string) (agyBoardMarker, bool, error) {
	markerPath := filepath.Join(dir, agyBoardMarkerName)
	info, err := d.lstat(markerPath)
	if errors.Is(err, fs.ErrNotExist) {
		return agyBoardMarker{}, false, nil
	}
	if err != nil {
		return agyBoardMarker{}, true, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return agyBoardMarker{}, true, errors.New("marker is not a regular file")
	}
	data, err := d.readFile(markerPath)
	if err != nil {
		return agyBoardMarker{}, true, err
	}
	var marker agyBoardMarker
	if err := json.Unmarshal(data, &marker); err != nil {
		return agyBoardMarker{}, true, fmt.Errorf("marker is not valid JSON: %w", err)
	}
	if marker.Schema != 1 || marker.Files == nil {
		return agyBoardMarker{}, true, errors.New("marker has an unknown schema")
	}
	return marker, true, nil
}

func preflightAgyPluginInstall(d installDeps, home string) error {
	dir := agyPluginDir(home)
	if err := checkNoSymlinkChain(d, agyConfigRoot(home), dir, true); err != nil {
		return unavailable(fmt.Errorf("board hooks (agy): %w", err))
	}
	shipped, err := agyShippedTemplates()
	if err != nil {
		return unavailable(err)
	}
	_, err = checkAgyPluginTargets(d, dir, shipped)
	return err
}

func checkAgyPluginTargets(d installDeps, dir string, shipped map[string][]byte) (*agyBoardMarker, error) {
	info, err := d.lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, unavailable(fmt.Errorf("board hooks (agy): inspect %s: %w", dir, err))
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, unavailable(fmt.Errorf("board hooks (agy): %s is a symlink; refusing to install through it", dir))
	}
	if !info.IsDir() {
		return nil, unavailable(fmt.Errorf("board hooks (agy): %s exists and is not a directory", dir))
	}
	marker, present, markerErr := readAgyBoardMarker(d, dir)
	var previous *agyBoardMarker
	switch {
	case markerErr != nil:
		return nil, unavailable(fmt.Errorf("board hooks (agy): %s has a marker aira cannot trust (%v); remove the directory by hand to reinstall", dir, markerErr))
	case present:
		previous = &marker
	default:
		entries, readErr := os.ReadDir(dir)
		if readErr != nil {
			return nil, unavailable(fmt.Errorf("board hooks (agy): inspect %s: %w", dir, readErr))
		}
		if len(entries) != 0 {
			return nil, unavailable(fmt.Errorf("board hooks (agy): %s exists, is not empty and has no aira marker; refusing to overwrite a directory aira did not write", dir))
		}
	}
	for rel := range shipped {
		target := filepath.Join(dir, rel)
		fileInfo, fileErr := d.lstat(target)
		if errors.Is(fileErr, fs.ErrNotExist) {
			continue
		}
		if fileErr != nil {
			return nil, unavailable(fmt.Errorf("board hooks (agy): inspect %s: %w", target, fileErr))
		}
		if fileInfo.Mode()&os.ModeSymlink != 0 || !fileInfo.Mode().IsRegular() {
			return nil, unavailable(fmt.Errorf("board hooks (agy): %s is not a regular file (a symlink?); refusing to write through it", target))
		}
		if previous == nil || previous.Files[rel] == "" {
			return nil, unavailable(fmt.Errorf("board hooks (agy): %s exists and aira did not write it (marker does not list it); refusing to overwrite", target))
		}
		data, readErr := d.readFile(target)
		if readErr != nil {
			return nil, unavailable(fmt.Errorf("board hooks (agy): read %s: %w", target, readErr))
		}
		if sha256Hex(data) != previous.Files[rel] {
			return nil, unavailable(fmt.Errorf("board hooks (agy): %s was modified since aira wrote it (sha256 mismatch); refusing to overwrite", target))
		}
	}
	return previous, nil
}

func installAgyBoardPlugin(d installDeps, home, executable string) (boardHookHarnessRecord, error) {
	dir := agyPluginDir(home)
	if err := checkNoSymlinkChain(d, agyConfigRoot(home), dir, true); err != nil {
		return boardHookHarnessRecord{}, unavailable(fmt.Errorf("board hooks (agy): %w", err))
	}
	shipped, cmd, err := renderAgyPluginFiles(executable)
	if err != nil {
		return boardHookHarnessRecord{}, unavailable(err)
	}
	if _, err := checkAgyPluginTargets(d, dir, shipped); err != nil {
		return boardHookHarnessRecord{}, err
	}
	if err := d.mkdirAll(dir, 0o755); err != nil {
		return boardHookHarnessRecord{}, unavailable(fmt.Errorf("board hooks (agy): create %s: %w", dir, err))
	}
	marker := agyBoardMarker{Schema: 1, Binary: executable, Files: map[string]string{}}
	for rel, data := range shipped {
		marker.Files[rel] = sha256Hex(data)
	}
	markerBytes, err := marshalJSONNoEscape(marker)
	if err != nil {
		return boardHookHarnessRecord{}, unavailable(err)
	}
	// Write the ownership marker first so an interrupted install remains
	// provably AIRA-owned and repairable on retry.
	if err := atomicWriteFileMode(d, filepath.Join(dir, agyBoardMarkerName), markerBytes, 0o644); err != nil {
		return boardHookHarnessRecord{}, unavailable(fmt.Errorf("board hooks (agy): %w", err))
	}
	for _, rel := range sortedKeys(shipped) {
		target := filepath.Join(dir, rel)
		if err := atomicWriteFileMode(d, target, shipped[rel], 0o644); err != nil {
			return boardHookHarnessRecord{}, unavailable(fmt.Errorf("board hooks (agy): %w", err))
		}
	}
	d.logf("installed: board hook (agy) plugin in %s (%s)", dir, cmd)
	return boardHookHarnessRecord{
		Kind:      "agy_plugin",
		Path:      dir,
		Command:   cmd,
		Files:     marker.Files,
		Binary:    executable,
		Installed: true,
	}, nil
}

func removeAgyBoardPlugin(d installDeps, home string, dryRun bool) (bool, error) {
	dir := agyPluginDir(home)
	if err := checkNoSymlinkChain(d, agyConfigRoot(home), dir, true); err != nil {
		d.logf("board hooks (agy): %s left alone (%v)", dir, err)
		return false, nil
	}
	info, err := d.lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, unavailable(fmt.Errorf("board hooks (agy): inspect %s: %w", dir, err))
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		d.logf("board hooks (agy): %s is not a plain directory aira wrote; left alone", dir)
		return false, nil
	}
	marker, present, markerErr := readAgyBoardMarker(d, dir)
	if markerErr != nil || !present {
		d.logf("board hooks (agy): %s has no aira marker I can trust; left alone", dir)
		return false, nil
	}
	shipped, err := agyShippedTemplates()
	if err != nil {
		return false, unavailable(err)
	}
	preserved := false
	for _, rel := range sortedKeys(shipped) {
		wantHash := marker.Files[rel]
		if wantHash == "" {
			continue
		}
		target := filepath.Join(dir, rel)
		fileInfo, fileErr := d.lstat(target)
		if errors.Is(fileErr, fs.ErrNotExist) {
			continue
		}
		if fileErr != nil || fileInfo.Mode()&os.ModeSymlink != 0 || !fileInfo.Mode().IsRegular() {
			d.logf("board hooks (agy): left %s (no longer a regular file aira wrote)", target)
			preserved = true
			continue
		}
		data, readErr := d.readFile(target)
		if readErr != nil {
			return false, unavailable(fmt.Errorf("board hooks (agy): read %s: %w", target, readErr))
		}
		if sha256Hex(data) != wantHash {
			d.logf("board hooks (agy): left %s untouched (modified since aira wrote it)", target)
			preserved = true
			continue
		}
		if dryRun {
			d.logf("planned: board hooks (agy): remove %s", target)
			continue
		}
		if err := d.remove(target); err != nil {
			return false, unavailable(fmt.Errorf("board hooks (agy): remove %s: %w", target, err))
		}
	}
	if dryRun {
		if !preserved {
			d.logf("planned: board hooks (agy): remove managed plugin files from %s", dir)
		}
		return preserved, nil
	}
	if preserved {
		d.logf("board hooks (agy): kept marker %s because modified file(s) were preserved", filepath.Join(dir, agyBoardMarkerName))
		return true, nil
	}
	if err := d.remove(filepath.Join(dir, agyBoardMarkerName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, unavailable(fmt.Errorf("board hooks (agy): remove marker: %w", err))
	}
	_ = d.remove(dir)
	var left []string
	if _, statErr := d.lstat(dir); statErr == nil {
		_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr == nil && !entry.IsDir() {
				rel, _ := filepath.Rel(dir, path)
				left = append(left, rel)
			}
			return nil
		})
	}
	if len(left) > 0 {
		sort.Strings(left)
		d.logf("removed: board hook (agy) managed files; left untouched: %s", strings.Join(left, ", "))
	} else {
		d.logf("removed: board hook (agy) plugin %s", dir)
	}
	return false, nil
}

func statusAgyBoardPlugin(d installDeps, home string, rec boardHookHarnessRecord, tracked bool) boardHookStatus {
	dir := agyPluginDir(home)
	if err := checkNoSymlinkChain(d, agyConfigRoot(home), dir, true); err != nil {
		if tracked && rec.Installed {
			return boardHookStatus{state: "modified", detail: err.Error(), binary: rec.Binary}
		}
		return boardHookStatus{state: "absent"}
	}
	info, err := d.lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if tracked && rec.Installed {
			return boardHookStatus{state: "modified", detail: fmt.Sprintf("%s is missing", dir), binary: rec.Binary}
		}
		return boardHookStatus{state: "absent"}
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		if tracked && rec.Installed {
			return boardHookStatus{state: "modified", detail: fmt.Sprintf("%s is not a plain directory", dir), binary: rec.Binary}
		}
		return boardHookStatus{state: "absent"}
	}
	marker, present, markerErr := readAgyBoardMarker(d, dir)
	if !present {
		if tracked && rec.Installed {
			return boardHookStatus{state: "modified", detail: fmt.Sprintf("%s is missing %s", dir, agyBoardMarkerName), binary: rec.Binary}
		}
		return boardHookStatus{state: "absent"}
	}
	if markerErr != nil {
		return boardHookStatus{state: "modified", detail: fmt.Sprintf("unreadable marker in %s: %v", dir, markerErr), binary: rec.Binary}
	}
	bin := marker.Binary
	if bin == "" {
		bin = rec.Binary
	}
	shipped, err := agyShippedTemplates()
	if err != nil {
		return boardHookStatus{state: "modified", detail: err.Error(), binary: bin}
	}
	var problems []string
	for _, rel := range sortedKeys(shipped) {
		want := marker.Files[rel]
		target := filepath.Join(dir, rel)
		fileInfo, fileErr := d.lstat(target)
		switch {
		case want == "":
			problems = append(problems, rel+" missing from marker")
		case errors.Is(fileErr, fs.ErrNotExist):
			problems = append(problems, rel+" is missing")
		case fileErr != nil:
			problems = append(problems, fmt.Sprintf("%s cannot be inspected (%v)", rel, fileErr))
		case fileInfo.Mode()&os.ModeSymlink != 0 || !fileInfo.Mode().IsRegular():
			problems = append(problems, rel+" is not a regular file")
		default:
			data, readErr := d.readFile(target)
			if readErr != nil {
				problems = append(problems, fmt.Sprintf("%s cannot be read (%v)", rel, readErr))
			} else if got := sha256Hex(data); got != want {
				problems = append(problems, rel+" changed")
			} else if tracked && rec.Installed && rec.Files != nil && rec.Files[rel] != "" && got != rec.Files[rel] {
				problems = append(problems, rel+" differs from manifest")
			}
		}
	}
	if len(problems) > 0 {
		return boardHookStatus{state: "modified", detail: strings.Join(problems, "; "), binary: bin}
	}
	return boardHookStatus{state: "ok", binary: bin}
}

// --- OpenCode zero-dep ESM plugin ---

func opencodeShippedTemplate() ([]byte, error) {
	data, err := boardHooksFS.ReadFile("boardhooks/opencode/" + opencodeBoardPluginFile)
	if err != nil {
		return nil, fmt.Errorf("embedded opencode board plugin is missing: %w", err)
	}
	return data, nil
}

func renderOpenCodePlugin(executable string) ([]byte, error) {
	tmpl, err := opencodeShippedTemplate()
	if err != nil {
		return nil, err
	}
	if bytes.Count(tmpl, []byte(opencodeBoardBinaryToken)) != 1 {
		return nil, errors.New("embedded opencode board plugin: binary token must appear exactly once")
	}
	literal, err := marshalCompactJSONNoEscape(executable)
	if err != nil {
		return nil, err
	}
	return bytes.Replace(tmpl, []byte(opencodeBoardBinaryToken), literal, 1), nil
}

func isManagedOpenCodeBytes(data []byte) bool {
	if !bytes.Contains(data, []byte(opencodeBoardManageMarker)) {
		return false
	}
	// Without a manifest SHA-256, verify full-file equality against the rendered
	// template for the embedded AIRA_BIN literal so any user modification is
	// preserved rather than overwritten or deleted.
	const prefix = "const AIRA_BIN = "
	idx := bytes.Index(data, []byte(prefix))
	if idx < 0 {
		return false
	}
	rest := data[idx+len(prefix):]
	semi := bytes.IndexByte(rest, ';')
	if semi <= 0 {
		return false
	}
	var extractedBin string
	if err := json.Unmarshal(bytes.TrimSpace(rest[:semi]), &extractedBin); err != nil || extractedBin == "" {
		return false
	}
	rendered, err := renderOpenCodePlugin(extractedBin)
	if err != nil {
		return false
	}
	return bytes.Equal(data, rendered)
}

func preflightOpenCodePluginInstall(d installDeps, home string, prev boardHookHarnessRecord) error {
	path := opencodePluginPath(d, home)
	if err := checkNoSymlinkChain(d, opencodeConfigRoot(d, home), path, false); err != nil {
		return unavailable(fmt.Errorf("board hooks (opencode): %w", err))
	}
	data, err := d.readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return unavailable(fmt.Errorf("board hooks (opencode): inspect %s: %w", path, err))
	}
	if prev.Installed {
		if prev.SHA256 == "" || sha256Hex(data) != prev.SHA256 {
			return unavailable(fmt.Errorf("board hooks (opencode): %s was modified since aira wrote it (sha256 mismatch); refusing to overwrite", path))
		}
		return nil
	}
	if !isManagedOpenCodeBytes(data) {
		return unavailable(fmt.Errorf("board hooks (opencode): %s exists and aira did not write it; refusing to overwrite", path))
	}
	return nil
}

func installOpenCodeBoardPlugin(d installDeps, home, executable string, prev boardHookHarnessRecord) (boardHookHarnessRecord, error) {
	if err := preflightOpenCodePluginInstall(d, home, prev); err != nil {
		return boardHookHarnessRecord{}, err
	}
	rendered, err := renderOpenCodePlugin(executable)
	if err != nil {
		return boardHookHarnessRecord{}, unavailable(err)
	}
	path := opencodePluginPath(d, home)
	if err := d.mkdirAll(filepath.Dir(path), 0o755); err != nil {
		return boardHookHarnessRecord{}, unavailable(fmt.Errorf("board hooks (opencode): create %s: %w", filepath.Dir(path), err))
	}
	if err := atomicWriteFileMode(d, path, rendered, 0o644); err != nil {
		return boardHookHarnessRecord{}, unavailable(fmt.Errorf("board hooks (opencode): %w", err))
	}
	d.logf("installed: board hook (opencode) plugin %s (aira binary %s)", path, executable)
	return boardHookHarnessRecord{
		Kind:      "opencode_plugin",
		Path:      path,
		SHA256:    sha256Hex(rendered),
		Binary:    executable,
		Installed: true,
	}, nil
}

func removeOpenCodeBoardPlugin(d installDeps, home string, prev boardHookHarnessRecord, dryRun bool) (bool, error) {
	path := opencodePluginPath(d, home)
	if err := checkNoSymlinkChain(d, opencodeConfigRoot(d, home), path, false); err != nil {
		d.logf("board hooks (opencode): %s left alone (%v)", path, err)
		return prev.Installed, nil
	}
	info, err := d.lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, unavailable(fmt.Errorf("board hooks (opencode): inspect %s: %w", path, err))
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		d.logf("board hooks (opencode): %s is not a regular file aira wrote; left alone", path)
		return prev.Installed, nil
	}
	data, err := d.readFile(path)
	if err != nil {
		return false, unavailable(fmt.Errorf("board hooks (opencode): read %s: %w", path, err))
	}
	if prev.Installed {
		if prev.SHA256 == "" || sha256Hex(data) != prev.SHA256 {
			d.logf("board hooks (opencode): left %s untouched (modified since aira wrote it)", path)
			return true, nil
		}
	} else if !isManagedOpenCodeBytes(data) {
		d.logf("board hooks (opencode): %s is not aira-managed; left alone", path)
		return false, nil
	}
	if dryRun {
		d.logf("planned: board hooks (opencode): remove %s", path)
		return false, nil
	}
	if err := d.remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, unavailable(fmt.Errorf("board hooks (opencode): remove %s: %w", path, err))
	}
	d.logf("removed: board hook (opencode) plugin %s", path)
	return false, nil
}

func statusOpenCodeBoardPlugin(d installDeps, home string, rec boardHookHarnessRecord, tracked bool) boardHookStatus {
	path := opencodePluginPath(d, home)
	if err := checkNoSymlinkChain(d, opencodeConfigRoot(d, home), path, false); err != nil {
		if tracked && rec.Installed {
			return boardHookStatus{state: "modified", detail: err.Error(), binary: rec.Binary}
		}
		return boardHookStatus{state: "absent"}
	}
	info, err := d.lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		if tracked && rec.Installed {
			return boardHookStatus{state: "modified", detail: fmt.Sprintf("%s is missing", path), binary: rec.Binary}
		}
		return boardHookStatus{state: "absent"}
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		if tracked && rec.Installed {
			return boardHookStatus{state: "modified", detail: fmt.Sprintf("%s is not a regular file", path), binary: rec.Binary}
		}
		return boardHookStatus{state: "absent"}
	}
	data, err := d.readFile(path)
	if err != nil {
		if tracked && rec.Installed {
			return boardHookStatus{state: "modified", detail: fmt.Sprintf("%s cannot be read (%v)", path, err), binary: rec.Binary}
		}
		return boardHookStatus{state: "absent"}
	}
	if tracked && rec.Installed {
		if rec.SHA256 != "" && sha256Hex(data) == rec.SHA256 {
			return boardHookStatus{state: "ok", binary: rec.Binary}
		}
		return boardHookStatus{state: "modified", detail: fmt.Sprintf("%s changed", path), binary: rec.Binary}
	}
	if isManagedOpenCodeBytes(data) {
		return boardHookStatus{state: "modified", detail: fmt.Sprintf("%s exists without manifest record", path)}
	}
	return boardHookStatus{state: "absent"}
}
