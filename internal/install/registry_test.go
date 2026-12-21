package install

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aira/internal/core"
)

func TestInstallsRegistrySkillTargetLifecycle(t *testing.T) {
	xdg := t.TempDir()
	regPath := InstallsRegistryPath(func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdg
		}
		return ""
	}, t.TempDir())

	shipped, err := core.GenerateSkillArtifacts(core.DispatchDescriptors())
	if err != nil {
		t.Fatal(err)
	}
	oldSkill := []byte("# Old AIRA Skill v0\n")
	fixedNow := time.Date(2026, 12, 22, 1, 20, 0, 0, time.UTC)

	t.Run("fresh-record-and-unmodified-auto-refresh", func(t *testing.T) {
		targetDir := filepath.Join(t.TempDir(), "skill-clean")
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(targetDir, "SKILL.md"), oldSkill, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := recordSkillTargetAt(regPath, targetDir, oldSkill, fixedNow); err != nil {
			t.Fatalf("recordSkillTargetAt: %v", err)
		}

		reg, present, err := LoadInstallsRegistry(regPath)
		if err != nil || !present || len(reg.SkillTargets) != 1 {
			t.Fatalf("load registry: present=%v len=%d err=%v", present, len(reg.SkillTargets), err)
		}
		if reg.Version != 1 || reg.SkillTargets[0].SHA256 != sha256Hex(oldSkill) {
			t.Fatalf("unexpected record: %+v", reg)
		}

		// Dry-run must plan without mutating disk or registry.
		var dryLogs []string
		dDry := realInstallDeps()
		dDry.getenv = func(k string) string {
			if k == "XDG_CONFIG_HOME" || k == "HOME" {
				return xdg
			}
			return ""
		}
		dDry.now = func() time.Time { return fixedNow.Add(time.Minute) }
		dDry.logf = func(format string, args ...any) { dryLogs = append(dryLogs, fmt.Sprintf(format, args...)) }
		if err := refreshRegisteredSkillTargets(dDry, installOpts{dryRun: true}); err != nil {
			t.Fatalf("dry-run refresh: %v", err)
		}
		if !strings.Contains(strings.Join(dryLogs, "\n"), "planned: refresh unmodified skill target") {
			t.Fatalf("dry-run logs = %v", dryLogs)
		}
		gotAfterDry, _ := os.ReadFile(filepath.Join(targetDir, "SKILL.md"))
		if !bytes.Equal(gotAfterDry, oldSkill) {
			t.Fatalf("dry-run modified SKILL.md")
		}

		// Live refresh updates SKILL.md, aira.skill.json, and registry sha256.
		var liveLogs []string
		dLive := dDry
		dLive.logf = func(format string, args ...any) { liveLogs = append(liveLogs, fmt.Sprintf(format, args...)) }
		if err := refreshRegisteredSkillTargets(dLive, installOpts{}); err != nil {
			t.Fatalf("live refresh: %v", err)
		}
		if !strings.Contains(strings.Join(liveLogs, "\n"), "refreshed") {
			t.Fatalf("live logs = %v", liveLogs)
		}
		gotSkill, err := os.ReadFile(filepath.Join(targetDir, "SKILL.md"))
		if err != nil || !bytes.Equal(gotSkill, shipped.SkillMD) {
			t.Fatalf("refreshed SKILL.md mismatch (err=%v)", err)
		}
		gotManifest, err := os.ReadFile(filepath.Join(targetDir, "aira.skill.json"))
		if err != nil || !bytes.Equal(gotManifest, shipped.ManifestJSON) {
			t.Fatalf("refreshed aira.skill.json mismatch (err=%v)", err)
		}
		regAfter, _, err := LoadInstallsRegistry(regPath)
		if err != nil {
			t.Fatal(err)
		}
		if regAfter.SkillTargets[0].SHA256 != sha256Hex(shipped.SkillMD) {
			t.Fatalf("registry sha256 not updated: %+v", regAfter.SkillTargets[0])
		}
	})

	t.Run("locally-modified-not-clobbered-and-missing-dir-skipped", func(t *testing.T) {
		isolatedXDG := t.TempDir()
		isolatedReg := InstallsRegistryPath(func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return isolatedXDG
			}
			return ""
		}, isolatedXDG)

		editedDir := filepath.Join(t.TempDir(), "skill-edited")
		if err := os.MkdirAll(editedDir, 0o755); err != nil {
			t.Fatal(err)
		}
		userEdit := []byte("# Custom user notes\n")
		if err := os.WriteFile(filepath.Join(editedDir, "SKILL.md"), userEdit, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := recordSkillTargetAt(isolatedReg, editedDir, oldSkill, fixedNow); err != nil {
			t.Fatal(err)
		}

		missingDir := filepath.Join(t.TempDir(), "skill-deleted")
		if err := recordSkillTargetAt(isolatedReg, missingDir, oldSkill, fixedNow); err != nil {
			t.Fatal(err)
		}

		var logs []string
		d := realInstallDeps()
		d.getenv = func(k string) string {
			if k == "XDG_CONFIG_HOME" || k == "HOME" {
				return isolatedXDG
			}
			return ""
		}
		d.now = func() time.Time { return fixedNow.Add(time.Minute) }
		d.logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
		if err := refreshRegisteredSkillTargets(d, installOpts{}); err != nil {
			t.Fatalf("refresh: %v", err)
		}
		joined := strings.Join(logs, "\n")
		if !strings.Contains(joined, "locally modified, skipping") || !strings.Contains(joined, "aira skill install "+editedDir+" --force") {
			t.Fatalf("expected locally-modified notice with --force hint, got:\n%s", joined)
		}
		if !strings.Contains(joined, "missing directory, skipping (not recreated)") {
			t.Fatalf("expected missing directory skip notice, got:\n%s", joined)
		}
		stillEdited, err := os.ReadFile(filepath.Join(editedDir, "SKILL.md"))
		if err != nil || !bytes.Equal(stillEdited, userEdit) {
			t.Fatalf("locally edited SKILL.md was clobbered: %q (err=%v)", stillEdited, err)
		}
		if _, err := os.Stat(missingDir); !os.IsNotExist(err) {
			t.Fatalf("missing directory was unexpectedly recreated (err=%v)", err)
		}
	})

	t.Run("register-project-records-components-and-honors-dry-run", func(t *testing.T) {
		isolatedXDG := t.TempDir()
		projDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(projDir, ".aira"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projDir, ".aira", "config"), []byte(`{"schema":1,"intel":{"languages":["go"]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projDir, "CLAUDE.md"), []byte("# guide\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		var logs []string
		d := realInstallDeps()
		d.getenv = func(k string) string {
			if k == "XDG_CONFIG_HOME" || k == "HOME" {
				return isolatedXDG
			}
			return ""
		}
		d.now = func() time.Time { return fixedNow }
		d.logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

		if err := runRegisterProject(d, installOpts{registerProject: projDir, dryRun: true}); err != nil {
			t.Fatalf("dry-run register project: %v", err)
		}
		regPath := InstallsRegistryPath(d.getenv, isolatedXDG)
		if _, present, err := LoadInstallsRegistry(regPath); err != nil || present {
			t.Fatalf("dry-run should not write installs.json (present=%v err=%v)", present, err)
		}

		if err := runRegisterProject(d, installOpts{registerProject: projDir}); err != nil {
			t.Fatalf("register project: %v", err)
		}
		reg, present, err := LoadInstallsRegistry(regPath)
		if err != nil || !present || len(reg.Projects) != 1 {
			t.Fatalf("loaded projects: present=%v len=%d err=%v", present, len(reg.Projects), err)
		}
		got := reg.Projects[0]
		if got.Root != filepath.Clean(projDir) {
			t.Fatalf("root=%q want %q", got.Root, projDir)
		}
		if strings.Join(got.Components, ",") != "aira-config,docs,intel" {
			t.Fatalf("components=%v want [aira-config docs intel]", got.Components)
		}
	})
}
