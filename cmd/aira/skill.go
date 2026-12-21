package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"aira/internal/core"
	installpkg "aira/internal/install"
)

const skillUsage = "usage: aira skill guide [<topic>] | install <dir> [--force]"

const skillInstallUsage = "usage: aira skill install <dir> [--force] (<dir> is required; a directory really named like a flag can be written ./-name)"

func runSkill(argv []string, stdout, stderr io.Writer) int {
	if (len(argv) == 1 || len(argv) == 2) && strings.ToLower(argv[0]) == "guide" {
		artifacts, err := core.GenerateSkillArtifacts(core.DispatchDescriptors())
		if err != nil {
			return skillError(stderr, err)
		}
		if len(argv) == 1 {
			_, _ = stdout.Write(artifacts.Guide)
			return 0
		}
		// AIRA-387. One guide section, raw Markdown like the whole guide: the
		// MCP instructions name these topics instead of carrying their text.
		section, found := core.GuideTopicSection(artifacts.Guide, strings.ToLower(argv[1]))
		if !found {
			return skillError(stderr, fmt.Errorf("E_SELECTOR_INVALID: no guide topic %q; topics: %s", argv[1], strings.Join(core.GuideTopicNames(), ", ")))
		}
		_, _ = io.WriteString(stdout, section)
		return 0
	}
	if len(argv) >= 1 && strings.ToLower(argv[0]) == "install" {
		// --force is a flag wherever it appears, never the directory (AIRA-212).
		force := false
		var rest []string
		for _, arg := range argv[1:] {
			if arg == "--force" {
				force = true
				continue
			}
			rest = append(rest, arg)
		}
		if len(rest) != 1 || strings.HasPrefix(rest[0], "-") {
			_, _ = fmt.Fprintln(stderr, skillInstallUsage)
			return 2
		}
		return installSkill(rest[0], force, stdout, stderr)
	}
	return skillUsageError(stderr)
}

func installSkill(dir string, force bool, stdout, stderr io.Writer) int {
	if strings.TrimSpace(dir) == "" {
		return skillUsageError(stderr)
	}
	info, err := os.Stat(dir)
	if err == nil && !info.IsDir() {
		return skillError(stderr, fmt.Errorf("E_SKILL_INSTALL: target is not a directory"))
	}
	if err != nil && !os.IsNotExist(err) {
		return skillError(stderr, fmt.Errorf("E_SKILL_INSTALL: cannot inspect target: %w", err))
	}
	if os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return skillError(stderr, fmt.Errorf("E_SKILL_INSTALL: cannot create target: %w", err))
		}
	}
	artifacts, err := core.GenerateSkillArtifacts(core.DispatchDescriptors())
	if err != nil {
		return skillError(stderr, err)
	}
	targets := []struct {
		path string
		data []byte
	}{
		{path: filepath.Join(dir, "SKILL.md"), data: artifacts.SkillMD},
		{path: filepath.Join(dir, "aira.skill.json"), data: artifacts.ManifestJSON},
	}
	for _, target := range targets {
		old, readErr := os.ReadFile(target.path)
		if readErr == nil {
			if !bytes.Equal(old, target.data) && !force {
				return skillError(stderr, fmt.Errorf("E_SKILL_INSTALL: refusing to overwrite differing %s without --force", target.path))
			}
			continue
		}
		if !os.IsNotExist(readErr) {
			return skillError(stderr, fmt.Errorf("E_SKILL_INSTALL: cannot inspect %s: %w", target.path, readErr))
		}
	}
	for _, target := range targets {
		if err := os.WriteFile(target.path, target.data, 0o644); err != nil {
			return skillError(stderr, fmt.Errorf("E_SKILL_INSTALL: cannot write %s: %w", target.path, err))
		}
	}
	if _, err := installpkg.RecordSkillTarget(dir, artifacts.SkillMD); err != nil {
		_, _ = fmt.Fprintf(stderr, "warning: could not record skill target in installs.json: %v\n", err)
	}
	_, _ = fmt.Fprintf(stdout, "SKILL.md: %s\naira.skill.json: %s\nversion: %s\n", targets[0].path, targets[1].path, artifacts.Manifest.Version)
	return 0
}

func skillUsageError(stderr io.Writer) int {
	_, _ = fmt.Fprintln(stderr, skillUsage)
	return 2
}

func skillError(stderr io.Writer, err error) int {
	_, _ = fmt.Fprintln(stderr, err)
	return 2
}
