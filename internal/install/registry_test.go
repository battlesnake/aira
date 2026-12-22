package install

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"aira/internal/core"
)

func TestInstallsRegistryLifecycleAndProjectSync(t *testing.T) {
	shipped, err := core.GenerateSkillArtifacts(core.DispatchDescriptors())
	if err != nil {
		t.Fatal(err)
	}
	oldSkill := []byte("# Old AIRA Skill v0\n")
	fixedNow := time.Date(2026, 12, 22, 1, 20, 0, 0, time.UTC)

	newTestDeps := func(xdg string, logs *[]string, synced *[][]string) installDeps {
		d := realInstallDeps()
		d.getenv = func(k string) string {
			if k == "XDG_CONFIG_HOME" || k == "HOME" {
				return xdg
			}
			return ""
		}
		d.now = func() time.Time { return fixedNow.Add(time.Minute) }
		d.logf = func(format string, args ...any) {
			*logs = append(*logs, fmt.Sprintf(format, args...))
		}
		d.lookPath = func(bin string) (string, error) {
			if bin == "aira-intel" {
				return "/mock/bin/aira-intel", nil
			}
			return "", errors.New("not found")
		}
		d.run = func(argv []string, _ []byte) ([]byte, error) {
			if synced != nil {
				*synced = append(*synced, append([]string(nil), argv...))
			}
			return nil, nil
		}
		return d
	}

	t.Run("unconditional-skill-refresh-and-project-sync-with-dry-run", func(t *testing.T) {
		xdg := t.TempDir()
		regPath := InstallsRegistryPath(func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return xdg
			}
			return ""
		}, xdg)

		targetDir := filepath.Join(t.TempDir(), "skill-target")
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(targetDir, "SKILL.md"), []byte("stale or edited\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := recordSkillTargetAt(regPath, targetDir, oldSkill, fixedNow); err != nil {
			t.Fatalf("recordSkillTargetAt: %v", err)
		}

		projDir := t.TempDir()
		if err := recordProjectAt(regPath, projDir, []string{"aira-config", "intel"}, fixedNow); err != nil {
			t.Fatalf("recordProjectAt: %v", err)
		}

		// Dry-run plans both skill update and intel sync without mutating disk or invoking aira-intel.
		var dryLogs []string
		var drySynced [][]string
		dDry := newTestDeps(xdg, &dryLogs, &drySynced)
		if err := refreshRegisteredInstalls(dDry, installOpts{dryRun: true}); err != nil {
			t.Fatalf("dry-run refresh: %v", err)
		}
		if len(drySynced) != 0 {
			t.Fatalf("dry-run unexpectedly invoked commands: %v", drySynced)
		}
		dryJoined := strings.Join(dryLogs, "\n")
		if !strings.Contains(dryJoined, "planned: update skill target "+targetDir) ||
			!strings.Contains(dryJoined, "planned: /mock/bin/aira-intel sync --repo "+projDir) {
			t.Fatalf("unexpected dry-run logs:\n%s", dryJoined)
		}
		gotAfterDry, _ := os.ReadFile(filepath.Join(targetDir, "SKILL.md"))
		if string(gotAfterDry) != "stale or edited\n" {
			t.Fatalf("dry-run modified SKILL.md")
		}

		// Live refresh overwrites AIRA-owned skill files unconditionally and syncs tracked projects.
		var liveLogs []string
		var liveSynced [][]string
		dLive := newTestDeps(xdg, &liveLogs, &liveSynced)
		if err := refreshRegisteredInstalls(dLive, installOpts{}); err != nil {
			t.Fatalf("live refresh: %v", err)
		}
		gotSkill, err := os.ReadFile(filepath.Join(targetDir, "SKILL.md"))
		if err != nil || !bytes.Equal(gotSkill, shipped.SkillMD) {
			t.Fatalf("refreshed SKILL.md mismatch (err=%v)", err)
		}
		gotManifest, err := os.ReadFile(filepath.Join(targetDir, "aira.skill.json"))
		if err != nil || !bytes.Equal(gotManifest, shipped.ManifestJSON) {
			t.Fatalf("refreshed aira.skill.json mismatch (err=%v)", err)
		}
		wantCmds := [][]string{{"/mock/bin/aira-intel", "sync", "--repo", projDir}}
		if !reflect.DeepEqual(liveSynced, wantCmds) {
			t.Fatalf("synced=%v want %v", liveSynced, wantCmds)
		}
		regAfter, _, err := LoadInstallsRegistry(regPath)
		if err != nil {
			t.Fatal(err)
		}
		if regAfter.SkillTargets[0].SHA256 != sha256Hex(shipped.SkillMD) {
			t.Fatalf("registry sha256 not updated: %+v", regAfter.SkillTargets[0])
		}
	})

	t.Run("missing-paths-and-absent-intel-warn-non-fatally", func(t *testing.T) {
		xdg := t.TempDir()
		regPath := InstallsRegistryPath(func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return xdg
			}
			return ""
		}, xdg)

		missingSkill := filepath.Join(t.TempDir(), "skill-deleted")
		if err := recordSkillTargetAt(regPath, missingSkill, oldSkill, fixedNow); err != nil {
			t.Fatal(err)
		}
		missingProj := filepath.Join(t.TempDir(), "repo-deleted")
		if err := recordProjectAt(regPath, missingProj, []string{"intel"}, fixedNow); err != nil {
			t.Fatal(err)
		}

		var logs []string
		var synced [][]string
		d := newTestDeps(xdg, &logs, &synced)
		if err := refreshRegisteredInstalls(d, installOpts{}); err != nil {
			t.Fatalf("refresh: %v", err)
		}
		if len(synced) != 0 {
			t.Fatalf("expected no sync for missing project, got %v", synced)
		}
		joined := strings.Join(logs, "\n")
		if !strings.Contains(joined, "skill target "+missingSkill+" missing, skipping (not recreated)") {
			t.Fatalf("missing skill warning absent:\n%s", joined)
		}
		if !strings.Contains(joined, "tracked project "+missingProj+" missing, skipping intel sync") {
			t.Fatalf("missing project warning absent:\n%s", joined)
		}
		if _, err := os.Stat(missingSkill); !os.IsNotExist(err) {
			t.Fatalf("missing skill directory was unexpectedly recreated")
		}
	})

	t.Run("register-project-records-components-and-honors-dry-run", func(t *testing.T) {
		xdg := t.TempDir()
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
		d := newTestDeps(xdg, &logs, nil)
		if err := runRegisterProject(d, installOpts{registerProject: projDir, dryRun: true}); err != nil {
			t.Fatalf("dry-run register project: %v", err)
		}
		regPath := InstallsRegistryPath(d.getenv, xdg)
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
		if got.Root != filepath.Clean(projDir) || strings.Join(got.Components, ",") != "aira-config,docs,intel" {
			t.Fatalf("unexpected project record: %+v", got)
		}
	})

	t.Run("incremental-embed-refresh-skipped-when-unset-and-best-effort-when-configured", func(t *testing.T) {
		xdg := t.TempDir()
		regPath := InstallsRegistryPath(func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return xdg
			}
			return ""
		}, xdg)

		// Project A: embed_url unset -> only sync runs, embed is skipped.
		projNoEmbed := t.TempDir()
		if err := os.MkdirAll(filepath.Join(projNoEmbed, ".aira"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projNoEmbed, ".aira", "config"), []byte(`{"schema":1,"intel":{"languages":["go"],"gpu":{}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := recordProjectAt(regPath, projNoEmbed, []string{"aira-config", "intel"}, fixedNow); err != nil {
			t.Fatal(err)
		}

		// Project B: embed_url configured -> sync + embed run.
		projWithEmbed := t.TempDir()
		if err := os.MkdirAll(filepath.Join(projWithEmbed, ".aira"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projWithEmbed, ".aira", "config"), []byte(`{"schema":1,"intel":{"languages":["go"],"gpu":{"embed_url":"http://127.0.0.1:18422"}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := recordProjectAt(regPath, projWithEmbed, []string{"aira-config", "intel"}, fixedNow); err != nil {
			t.Fatal(err)
		}

		// Dry-run plans embed only for configured project and invokes nothing.
		var dryLogs []string
		var dryCmds [][]string
		dDry := newTestDeps(xdg, &dryLogs, &dryCmds)
		if err := refreshRegisteredInstalls(dDry, installOpts{dryRun: true}); err != nil {
			t.Fatalf("dry-run refresh: %v", err)
		}
		if len(dryCmds) != 0 {
			t.Fatalf("dry-run invoked commands: %v", dryCmds)
		}
		dryJoined := strings.Join(dryLogs, "\n")
		if strings.Contains(dryJoined, "embed --repo "+projNoEmbed) {
			t.Fatalf("dry-run unexpectedly planned embed for unset project:\n%s", dryJoined)
		}
		if !strings.Contains(dryJoined, "planned: /mock/bin/aira-intel embed --repo "+projWithEmbed) {
			t.Fatalf("dry-run missing planned embed for configured project:\n%s", dryJoined)
		}

		// Live refresh with working embedder invokes embed only for configured project.
		var okLogs []string
		var okCmds [][]string
		dOK := newTestDeps(xdg, &okLogs, &okCmds)
		if err := refreshRegisteredInstalls(dOK, installOpts{}); err != nil {
			t.Fatalf("live refresh: %v", err)
		}
		embedInvoked := map[string]bool{}
		syncInvoked := map[string]bool{}
		for _, argv := range okCmds {
			if len(argv) == 4 && argv[1] == "sync" && argv[2] == "--repo" {
				syncInvoked[argv[3]] = true
			}
			if len(argv) == 4 && argv[1] == "embed" && argv[2] == "--repo" {
				embedInvoked[argv[3]] = true
			}
		}
		if !syncInvoked[projNoEmbed] || !syncInvoked[projWithEmbed] {
			t.Fatalf("expected sync for both projects, got cmds=%v", okCmds)
		}
		if embedInvoked[projNoEmbed] {
			t.Fatalf("embed should be skipped when embed_url is unset, got cmds=%v", okCmds)
		}
		if !embedInvoked[projWithEmbed] {
			t.Fatalf("embed should run when embed_url is configured, got cmds=%v", okCmds)
		}

		// Live refresh when embedder sidecar is down/times out warns non-fatally.
		var failLogs []string
		var failCmds [][]string
		dFail := newTestDeps(xdg, &failLogs, &failCmds)
		dFail.run = func(argv []string, _ []byte) ([]byte, error) {
			failCmds = append(failCmds, append([]string(nil), argv...))
			if len(argv) >= 2 && argv[1] == "embed" {
				return nil, errors.New("connection refused: sidecar down")
			}
			return nil, nil
		}
		if err := refreshRegisteredInstalls(dFail, installOpts{}); err != nil {
			t.Fatalf("embed failure must be non-fatal, got error: %v", err)
		}
		failJoined := strings.Join(failLogs, "\n")
		if !strings.Contains(failJoined, "warning: aira-intel embed --repo "+projWithEmbed+" failed (non-fatal)") {
			t.Fatalf("expected non-fatal embed warning, got logs:\n%s", failJoined)
		}
	})
}
