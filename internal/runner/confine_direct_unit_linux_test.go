//go:build linux

package runner

import (
	"os"
	"path/filepath"
	"testing"
)

func writeInstallModeTestRecord(t *testing.T, record InstallModeRecord) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "install-mode.json")
	if err := WriteInstallModeRecord(path, record); err != nil {
		t.Fatal(err)
	}
	t.Setenv(InstallModeFileEnv, path)
	return path
}

func TestManagedConfineUnitPresentDirectCgroupV2(t *testing.T) {
	t.Run("a_direct_real_slice_with_absent_systemd_unit", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		writeInstallModeTestRecord(t, InstallModeRecord{
			Schema:     1,
			Mode:       ConfineModeReal,
			ResolvedBy: "auto:direct-cgroup-v2",
			Capability: map[string]string{
				"systemd_user_manager": "offline",
				"direct_slice_ready":   "ready",
				"direct_slice_path":    "/sys/fs/cgroup/aira-root/aira.slice",
			},
		})
		present, err := managedConfineUnitPresent(DefaultConfineSlice)
		if err != nil || !present {
			t.Fatalf("got (%v, %v), want (true, nil)", present, err)
		}
	})

	t.Run("b_explicit_ci_direct_even_if_systemd_reachable", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		writeInstallModeTestRecord(t, InstallModeRecord{
			Schema:     1,
			Mode:       ConfineModeReal,
			ResolvedBy: "explicit:direct-cgroup-v2",
			Capability: map[string]string{
				"systemd_user_manager": "reachable",
				"direct_slice_ready":   "ready",
				"direct_slice_path":    "/sys/fs/cgroup/aira-root/aira.slice",
			},
		})
		present, err := managedConfineUnitPresent(DefaultConfineSlice)
		if err != nil || !present {
			t.Fatalf("got (%v, %v), want (true, nil)", present, err)
		}
	})

	t.Run("c_systemd_real_slice_preserves_AIRA335_overridden_HOME", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		writeInstallModeTestRecord(t, InstallModeRecord{
			Schema:     1,
			Mode:       ConfineModeReal,
			ResolvedBy: "auto:systemd-user",
			Capability: map[string]string{
				"systemd_user_manager": "reachable",
				"direct_slice_ready":   "ready",
				"direct_slice_path":    "/sys/fs/cgroup/user.slice/aira.slice",
			},
		})
		present, err := managedConfineUnitPresent(DefaultConfineSlice)
		if err != nil || present {
			t.Fatalf("got (%v, %v), want (false, nil)", present, err)
		}
	})

	t.Run("d_shim_or_unready_or_empty_path_returns_false", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rec  InstallModeRecord
		}{
			{
				name: "ci-shim",
				rec: InstallModeRecord{
					Schema: 1, Mode: ConfineModeShim, ResolvedBy: "direct",
					ShimBudgetBytes: 1 << 30, ShimBudgetSource: ShimBudgetSourceDeclared,
					Capability: map[string]string{
						"systemd_user_manager": "offline",
						"direct_slice_ready":   "ready",
						"direct_slice_path":    "/sys/fs/cgroup/aira.slice",
					},
				},
			},
			{
				name: "not-ready",
				rec: InstallModeRecord{
					Schema: 1, Mode: ConfineModeReal, ResolvedBy: "direct",
					Capability: map[string]string{
						"systemd_user_manager": "offline",
						"direct_slice_ready":   "missing",
						"direct_slice_path":    "/sys/fs/cgroup/aira.slice",
					},
				},
			},
			{
				name: "empty-path",
				rec: InstallModeRecord{
					Schema: 1, Mode: ConfineModeReal, ResolvedBy: "direct",
					Capability: map[string]string{
						"systemd_user_manager": "offline",
						"direct_slice_ready":   "ready",
						"direct_slice_path":    "   ",
					},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("HOME", t.TempDir())
				writeInstallModeTestRecord(t, tc.rec)
				present, err := managedConfineUnitPresent(DefaultConfineSlice)
				if err != nil || present {
					t.Fatalf("got (%v, %v), want (false, nil)", present, err)
				}
			})
		}
	})

	t.Run("e_non_default_slice_never_falls_back_to_direct_record", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		writeInstallModeTestRecord(t, InstallModeRecord{
			Schema:     1,
			Mode:       ConfineModeReal,
			ResolvedBy: "direct",
			Capability: map[string]string{
				"systemd_user_manager": "offline",
				"direct_slice_ready":   "ready",
				"direct_slice_path":    "/sys/fs/cgroup/aira.slice",
			},
		})
		present, err := managedConfineUnitPresent("other.slice")
		if err != nil || present {
			t.Fatalf("got (%v, %v), want (false, nil)", present, err)
		}
	})

	t.Run("f_symlink_at_systemd_unit_path_returns_error_never_falls_through", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeInstallModeTestRecord(t, InstallModeRecord{
			Schema:     1,
			Mode:       ConfineModeReal,
			ResolvedBy: "direct",
			Capability: map[string]string{
				"systemd_user_manager": "offline",
				"direct_slice_ready":   "ready",
				"direct_slice_path":    "/sys/fs/cgroup/aira.slice",
			},
		})
		unitDir := filepath.Join(home, ".config", "systemd", "user")
		if err := os.MkdirAll(unitDir, 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "real.slice")
		if err := os.WriteFile(target, []byte("# aira-managed: aira.slice\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(unitDir, DefaultConfineSlice)); err != nil {
			t.Fatal(err)
		}
		present, err := managedConfineUnitPresent(DefaultConfineSlice)
		if err == nil || present {
			t.Fatalf("got (%v, %v), want (false, non-nil symlink error)", present, err)
		}
	})
}
