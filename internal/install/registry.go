package install

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"aira/internal/core"
)

// InstallsRegistryVersion is the schema version for $XDG_CONFIG_HOME/aira/installs.json.
const InstallsRegistryVersion = 1

// InstallsRegistry tracks machine-local skill targets and configured projects
// in $XDG_CONFIG_HOME/aira/installs.json (default ~/.config/aira/installs.json).
type InstallsRegistry struct {
	Version      int                 `json:"version"`
	SkillTargets []SkillTargetRecord `json:"skill_targets,omitempty"`
	Projects     []ProjectRecord     `json:"projects,omitempty"`
}

// SkillTargetRecord records one directory where `aira skill install` wrote
// SKILL.md so `aira install` keeps it updated automatically.
type SkillTargetRecord struct {
	Dir       string `json:"dir"`
	SHA256    string `json:"sha256"`
	UpdatedAt string `json:"updated_at"`
}

// ProjectRecord records one repository configured with AIRA on this machine.
type ProjectRecord struct {
	Root       string   `json:"root"`
	Components []string `json:"components,omitempty"`
	UpdatedAt  string   `json:"updated_at"`
}

// InstallsRegistryPath resolves $XDG_CONFIG_HOME/aira/installs.json, falling
// back to <home>/.config/aira/installs.json.
func InstallsRegistryPath(getenv func(string) string, home string) string {
	if getenv != nil {
		if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" {
			return filepath.Join(filepath.Clean(xdg), "aira", "installs.json")
		}
	}
	return filepath.Join(filepath.Clean(home), ".config", "aira", "installs.json")
}

// LoadInstallsRegistry reads installs.json if present. Missing files return an
// empty v1 registry with present=false and nil error.
func LoadInstallsRegistry(path string) (InstallsRegistry, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return InstallsRegistry{Version: InstallsRegistryVersion}, false, nil
	}
	if err != nil {
		return InstallsRegistry{}, false, fmt.Errorf("read %s: %w", path, err)
	}
	var reg InstallsRegistry
	if err := json.Unmarshal(data, &reg); err != nil {
		return InstallsRegistry{}, true, fmt.Errorf("parse %s: %w", path, err)
	}
	if reg.Version == 0 {
		reg.Version = InstallsRegistryVersion
	}
	if reg.Version != InstallsRegistryVersion {
		return InstallsRegistry{}, true, fmt.Errorf("unsupported installs registry version %d in %s", reg.Version, path)
	}
	return reg, true, nil
}

// SaveInstallsRegistry atomically persists installs.json with canonical sorting.
func SaveInstallsRegistry(path string, reg InstallsRegistry) error {
	reg.Version = InstallsRegistryVersion
	sort.Slice(reg.SkillTargets, func(i, j int) bool {
		return reg.SkillTargets[i].Dir < reg.SkillTargets[j].Dir
	})
	sort.Slice(reg.Projects, func(i, j int) bool {
		return reg.Projects[i].Root < reg.Projects[j].Root
	})
	encoded, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal installs registry: %w", err)
	}
	encoded = append(encoded, '\n')
	return writeFileAtomic(path, encoded, 0o644)
}

// RecordSkillTarget records a successfully installed skill directory and the
// SHA-256 of its installed SKILL.md in $XDG_CONFIG_HOME/aira/installs.json.
func RecordSkillTarget(dir string, skillMD []byte) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	regPath := InstallsRegistryPath(os.Getenv, home)
	if err := recordSkillTargetAt(regPath, dir, skillMD, time.Now()); err != nil {
		return regPath, err
	}
	return regPath, nil
}

func recordSkillTargetAt(regPath, dir string, skillMD []byte, now time.Time) error {
	canonicalDir, err := canonicalPath(dir)
	if err != nil {
		return fmt.Errorf("canonicalize skill dir %q: %w", dir, err)
	}
	reg, _, err := LoadInstallsRegistry(regPath)
	if err != nil {
		return err
	}
	rec := SkillTargetRecord{
		Dir:       canonicalDir,
		SHA256:    sha256Hex(skillMD),
		UpdatedAt: now.UTC().Format(time.RFC3339),
	}
	replaced := false
	for i := range reg.SkillTargets {
		if reg.SkillTargets[i].Dir == canonicalDir {
			reg.SkillTargets[i] = rec
			replaced = true
			break
		}
	}
	if !replaced {
		reg.SkillTargets = append(reg.SkillTargets, rec)
	}
	return SaveInstallsRegistry(regPath, reg)
}

// RecordProject records a repository root and its components in
// $XDG_CONFIG_HOME/aira/installs.json.
func RecordProject(root string, components []string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	regPath := InstallsRegistryPath(os.Getenv, home)
	if err := recordProjectAt(regPath, root, components, time.Now()); err != nil {
		return regPath, err
	}
	return regPath, nil
}

func recordProjectAt(regPath, root string, components []string, now time.Time) error {
	canonicalRoot, err := canonicalPath(root)
	if err != nil {
		return fmt.Errorf("canonicalize project root %q: %w", root, err)
	}
	if len(components) == 0 {
		components = detectProjectComponents(canonicalRoot)
	} else {
		components = uniqueSortedStrings(components)
	}
	reg, _, err := LoadInstallsRegistry(regPath)
	if err != nil {
		return err
	}
	rec := ProjectRecord{
		Root:       canonicalRoot,
		Components: components,
		UpdatedAt:  now.UTC().Format(time.RFC3339),
	}
	replaced := false
	for i := range reg.Projects {
		if reg.Projects[i].Root == canonicalRoot {
			reg.Projects[i] = rec
			replaced = true
			break
		}
	}
	if !replaced {
		reg.Projects = append(reg.Projects, rec)
	}
	return SaveInstallsRegistry(regPath, reg)
}

func runRegisterProject(d installDeps, opts installOpts) error {
	canonicalRoot, err := canonicalPath(opts.registerProject)
	if err != nil {
		return argumentInvalid(fmt.Sprintf("--register-project %q: %v", opts.registerProject, err))
	}
	info, err := os.Stat(canonicalRoot)
	if err != nil || !info.IsDir() {
		return argumentInvalid(fmt.Sprintf("--register-project %q must be an existing directory", opts.registerProject))
	}
	home, err := installHome(d)
	if err != nil {
		return err
	}
	regPath := InstallsRegistryPath(d.getenv, home)
	components := detectProjectComponents(canonicalRoot)
	if opts.dryRun {
		d.logf("planned: register project %s (components: %s) in %s", canonicalRoot, formatComponentList(components), regPath)
		return nil
	}
	if err := recordProjectAt(regPath, canonicalRoot, components, d.now()); err != nil {
		return unavailable(fmt.Errorf("record project in %s: %w", regPath, err))
	}
	d.logf("registered project %s (components: %s) in %s", canonicalRoot, formatComponentList(components), regPath)
	return nil
}

// refreshRegisteredInstalls brings all tracked skill targets and tracked
// projects in $XDG_CONFIG_HOME/aira/installs.json up to date during
// `aira install`: AIRA-owned skill files are overwritten unconditionally for
// existing target directories (missing directories are skipped without
// recreating them), and each existing tracked project runs `aira-intel sync`
// when `aira-intel` is available.
func refreshRegisteredInstalls(d installDeps, opts installOpts) error {
	home, err := installHome(d)
	if err != nil {
		return err
	}
	regPath := InstallsRegistryPath(d.getenv, home)
	reg, present, err := LoadInstallsRegistry(regPath)
	if err != nil {
		d.logf("warning: could not load install registry %s: %v", regPath, err)
		return nil
	}
	if !present {
		return nil
	}
	if len(reg.SkillTargets) > 0 {
		artifacts, err := core.GenerateSkillArtifacts(core.DispatchDescriptors())
		if err != nil {
			return unavailable(fmt.Errorf("generate shipped skill artifacts: %w", err))
		}
		if err := refreshSkillTargetsWithArtifacts(d, regPath, &reg, artifacts, opts.dryRun); err != nil {
			return err
		}
	}
	if len(reg.Projects) > 0 {
		syncRegisteredProjects(d, reg.Projects, opts.dryRun)
	}
	return nil
}

func refreshSkillTargetsWithArtifacts(d installDeps, regPath string, reg *InstallsRegistry, artifacts core.SkillArtifacts, dryRun bool) error {
	shippedSHA := sha256Hex(artifacts.SkillMD)
	changed := false
	for i := range reg.SkillTargets {
		target := &reg.SkillTargets[i]
		info, statErr := os.Stat(target.Dir)
		if errors.Is(statErr, fs.ErrNotExist) {
			d.logf("warning: skill target %s missing, skipping (not recreated)", target.Dir)
			continue
		}
		if statErr != nil || !info.IsDir() {
			d.logf("warning: skill target %s is not a directory, skipping", target.Dir)
			continue
		}
		if dryRun {
			d.logf("planned: update skill target %s", target.Dir)
			continue
		}
		skillPath := filepath.Join(target.Dir, "SKILL.md")
		if err := writeFileAtomic(skillPath, artifacts.SkillMD, 0o644); err != nil {
			return unavailable(fmt.Errorf("refresh %s: %w", skillPath, err))
		}
		manifestPath := filepath.Join(target.Dir, "aira.skill.json")
		if err := writeFileAtomic(manifestPath, artifacts.ManifestJSON, 0o644); err != nil {
			return unavailable(fmt.Errorf("refresh %s: %w", manifestPath, err))
		}
		target.SHA256 = shippedSHA
		target.UpdatedAt = d.now().UTC().Format(time.RFC3339)
		changed = true
		d.logf("skill target %s: updated", target.Dir)
	}
	if changed && !dryRun {
		if err := SaveInstallsRegistry(regPath, *reg); err != nil {
			return unavailable(fmt.Errorf("update installs registry %s: %w", regPath, err))
		}
	}
	return nil
}

func resolveIntelBinary(d installDeps) (string, bool) {
	if d.lookPath != nil {
		if path, err := d.lookPath("aira-intel"); err == nil && strings.TrimSpace(path) != "" {
			return path, true
		}
	}
	if d.executable != nil {
		if exe, err := d.executable(); err == nil && strings.TrimSpace(exe) != "" {
			sibling := filepath.Join(filepath.Dir(exe), "aira-intel")
			if info, statErr := os.Stat(sibling); statErr == nil && !info.IsDir() {
				return sibling, true
			}
		}
	}
	return "", false
}

func syncRegisteredProjects(d installDeps, projects []ProjectRecord, dryRun bool) {
	intelBin, found := resolveIntelBinary(d)
	if !found {
		d.logf("intel sync: aira-intel not installed, skipping %d tracked project(s)", len(projects))
		return
	}
	for _, proj := range projects {
		info, err := os.Stat(proj.Root)
		if errors.Is(err, fs.ErrNotExist) {
			d.logf("warning: tracked project %s missing, skipping intel sync", proj.Root)
			continue
		}
		if err != nil || !info.IsDir() {
			d.logf("warning: tracked project %s is not a directory, skipping intel sync", proj.Root)
			continue
		}
		hasEmbed := projectHasEmbedURL(proj.Root)
		if dryRun {
			d.logf("planned: %s sync --repo %s", intelBin, proj.Root)
			if hasEmbed {
				d.logf("planned: %s embed --repo %s", intelBin, proj.Root)
			}
			continue
		}
		if _, err := d.run([]string{intelBin, "sync", "--repo", proj.Root}, nil); err != nil {
			d.logf("warning: aira-intel sync --repo %s failed: %v", proj.Root, err)
			continue
		}
		d.logf("intel sync %s: ok", proj.Root)
		if hasEmbed {
			if _, err := d.run([]string{intelBin, "embed", "--repo", proj.Root}, nil); err != nil {
				d.logf("warning: aira-intel embed --repo %s failed (non-fatal): %v", proj.Root, err)
				continue
			}
			d.logf("intel embed %s: ok", proj.Root)
		}
	}
}

func projectHasEmbedURL(root string) bool {
	cfgPath := filepath.Join(root, ".aira", "config")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return false
	}
	var cfg struct {
		Intel struct {
			GPU struct {
				EmbedURL string `json:"embed_url"`
			} `json:"gpu"`
		} `json:"intel"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return false
	}
	return strings.TrimSpace(cfg.Intel.GPU.EmbedURL) != ""
}

func detectProjectComponents(root string) []string {
	var components []string
	cfgPath := filepath.Join(root, ".aira", "config")
	if raw, err := os.ReadFile(cfgPath); err == nil {
		components = append(components, "aira-config")
		var doc map[string]json.RawMessage
		if json.Unmarshal(raw, &doc) == nil {
			if _, ok := doc["intel"]; ok {
				components = append(components, "intel")
			}
		}
	}
	for _, docName := range []string{"CLAUDE.md", "AGENTS.md"} {
		if info, err := os.Stat(filepath.Join(root, docName)); err == nil && !info.IsDir() {
			components = append(components, "docs")
			break
		}
	}
	if info, err := os.Stat(filepath.Join(root, ".githooks")); err == nil && info.IsDir() {
		components = append(components, "hooks")
	}
	for _, plugin := range []string{
		"scripts/intel_edges_plugin.py",
		"scripts/intel_impact_plugin.py",
		"scripts/intel_logs_plugin.py",
	} {
		if info, err := os.Stat(filepath.Join(root, plugin)); err == nil && !info.IsDir() {
			components = append(components, "plugins")
			break
		}
	}
	return uniqueSortedStrings(components)
}

func formatComponentList(components []string) string {
	if len(components) == 0 {
		return "none"
	}
	return strings.Join(components, ",")
}

func canonicalPath(p string) (string, error) {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return "", errors.New("path must not be empty")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func uniqueSortedStrings(items []string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	sort.Strings(out)
	return out
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".aira-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
