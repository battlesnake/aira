package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInitCreatesRegisteredProjectAndRefusesOverwrite(t *testing.T) {
	root := t.TempDir()
	gitInit(t, root)
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	result, err := Init(context.Background(), root, map[string]any{"project": "demo", "prefixes": "DEMO"})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Created || result.Project != "demo" {
		t.Fatalf("init result = %#v", result)
	}
	data, err := os.ReadFile(filepath.Join(root, ".aira", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"commands"`) || strings.Contains(string(data), `"run"`) {
		t.Fatalf("PrepareInit emitted retired config blocks: %s", data)
	}
	if _, err := os.Stat(filepath.Join(root, ".aira", "tickets")); err != nil {
		t.Fatal(err)
	}
	opened, _, err := Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if _, err := Init(context.Background(), root, map[string]any{"project": "demo", "prefixes": "DEMO"}); !strings.Contains(err.Error(), "E_ALREADY_INITIALIZED") {
		t.Fatalf("second init error = %v", err)
	}
	if filepath.IsAbs(result.Root) || filepath.IsAbs(result.Config) || result.Root != "." || result.Config != ".aira/config" {
		t.Fatalf("init leaked absolute paths: %#v", result)
	}
}

func TestLegacyRunAndCommandsBlocksAreAcceptedUnderDisallowUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	legacy := `{"schema":1,"project":{"slug":"demo","prefixes":["DEMO"],"commands":{"max_events":100}},"lease":{"ttl_seconds":900,"heartbeat_seconds":30},"run":{"slice":"aira.slice","memory_headroom":"4G"}}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfig(path); err != nil {
		t.Fatalf("legacy config with commands/run blocks was rejected: %v", err)
	}
}

func TestInitPrefixConflictDoesNotLeaveConfigScaffold(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	first := t.TempDir()
	second := t.TempDir()
	for _, root := range []string{first, second} {
		gitInit(t, root)
	}
	if _, err := Init(context.Background(), first, map[string]any{"project": "first", "prefixes": "SHARED"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(context.Background(), second, map[string]any{"project": "second", "prefixes": "SHARED"}); !strings.Contains(err.Error(), "E_PREFIX_OWNERSHIP_CONFLICT") {
		t.Fatalf("prefix conflict = %v", err)
	}
	if _, err := os.Stat(filepath.Join(second, ".aira", "config")); !os.IsNotExist(err) {
		t.Fatalf("conflicting init left config: %v", err)
	}
}

func TestInitFromSubdirectoryReportsPathsRelativeToCWD(t *testing.T) {
	root := t.TempDir()
	gitInit(t, root)
	cwd := filepath.Join(root, "subdir")
	if err := os.Mkdir(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	result, err := Init(context.Background(), cwd, map[string]any{"project": "demo", "prefixes": "DEMO"})
	if err != nil {
		t.Fatal(err)
	}
	wantRoot, err := filepath.Rel(cwd, root)
	if err != nil {
		t.Fatal(err)
	}
	wantConfig, err := filepath.Rel(cwd, filepath.Join(root, ".aira", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if result.Root != filepath.ToSlash(wantRoot) || result.Config != filepath.ToSlash(wantConfig) {
		t.Fatalf("subdir init paths = %#v, want root=%q config=%q", result, wantRoot, wantConfig)
	}
}

func TestValidateConfigRejectsInvalidLeaseTiming(t *testing.T) {
	base := Config{
		Schema:  1,
		Project: ProjectConfig{Slug: "demo", Prefixes: []string{"DEMO"}},
		Lease:   LeaseConfig{TTLSeconds: 900, HeartbeatSeconds: 30},
	}
	for name, config := range map[string]Config{
		"negative heartbeat": func() Config {
			config := base
			config.Lease.HeartbeatSeconds = -1
			return config
		}(),
		"negative ttl": func() Config {
			config := base
			config.Lease.TTLSeconds = -1
			return config
		}(),
		"heartbeat exceeds effective default ttl": func() Config {
			config := base
			config.Lease.TTLSeconds = 0
			config.Lease.HeartbeatSeconds = 3600
			return config
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateConfig(config); err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") {
				t.Fatalf("validateConfig(%s) = %v", name, err)
			}
		})
	}
}

func TestIDPrefixConfigRoundTripAndValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	good := `{"schema":1,"project":{"slug":"fee","id_prefix":"FEE","prefixes":["BL","NF"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`
	if err := os.WriteFile(path, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	config, err := readConfig(path)
	if err != nil {
		t.Fatalf("readConfig with id_prefix: %v", err)
	}
	if config.Project.IDPrefix != "FEE" {
		t.Fatalf("id_prefix did not round-trip: %q", config.Project.IDPrefix)
	}

	for name, cfg := range map[string]string{
		"id_prefix is a project prefix":              `{"schema":1,"project":{"slug":"fee","id_prefix":"BL","prefixes":["BL"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`,
		"id_prefix is a requirement prefix":          `{"schema":1,"project":{"slug":"fee","id_prefix":"AR","prefixes":["BL"],"requirement_prefixes":["AR"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`,
		"id_prefix lowercase":                        `{"schema":1,"project":{"slug":"fee","id_prefix":"fee","prefixes":["BL"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`,
		"id_prefix too short":                        `{"schema":1,"project":{"slug":"fee","id_prefix":"F","prefixes":["BL"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`,
		"id_prefix has a hyphen (compound authored)": `{"schema":1,"project":{"slug":"fee","id_prefix":"FEE-BL","prefixes":["BL"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`,
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "config")
			if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := readConfig(p); err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") {
				t.Fatalf("readConfig(%s) = %v; want E_CONFIG_INVALID", name, err)
			}
		})
	}
}

func TestGitConfigPresenceDefaultsAndExplicitFalse(t *testing.T) {
	base := `{"schema":1,"project":{"slug":"demo","prefixes":["DEMO"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}`
	for _, tc := range []struct {
		name, suffix string
		fallback     bool
		ssh, op      time.Duration
	}{
		{name: "block absent", suffix: `}`, fallback: true, ssh: 10 * time.Second, op: 120 * time.Second},
		{name: "fields absent", suffix: `,"git":{}}`, fallback: true, ssh: 10 * time.Second, op: 120 * time.Second},
		{name: "explicit false", suffix: `,"git":{"gh_fallback":false,"ssh_connect_timeout_seconds":3,"op_timeout_seconds":9}}`, fallback: false, ssh: 3 * time.Second, op: 9 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			if err := os.WriteFile(path, []byte(base+tc.suffix), 0o600); err != nil {
				t.Fatal(err)
			}
			config, err := readConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			got := resolvedGitConfig(config.Git)
			if got.GhFallback != tc.fallback || got.SSHConnectTimeout != tc.ssh || got.OpTimeout != tc.op {
				t.Fatalf("resolved=%+v", got)
			}
		})
	}
}

func TestGitConfigExplicitNonpositiveTimeoutFailsEagerly(t *testing.T) {
	base := `{"schema":1,"project":{"slug":"demo","prefixes":["DEMO"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30},"git":`
	for _, block := range []string{
		`{"ssh_connect_timeout_seconds":0}}`, `{"ssh_connect_timeout_seconds":-1}}`,
		`{"op_timeout_seconds":0}}`, `{"op_timeout_seconds":-1}}`,
	} {
		path := filepath.Join(t.TempDir(), "config")
		if err := os.WriteFile(path, []byte(base+block), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readConfig(path); err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") {
			t.Fatalf("block=%s error=%v", block, err)
		}
	}
}

func TestOpenBuildsGitOpsFromProjectConfig(t *testing.T) {
	root := t.TempDir()
	gitInit(t, root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if _, err := Init(context.Background(), root, map[string]any{"project": "demo", "prefixes": "DEMO"}); err != nil {
		t.Fatal(err)
	}
	opened, project, err := Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if project.GitOps == nil {
		t.Fatal("Open left GitOps nil")
	}
}

func TestOpenWithoutStoreBuildsExecutionDependenciesWithoutStateDB(t *testing.T) {
	root := t.TempDir()
	gitInit(t, root)
	if err := os.MkdirAll(filepath.Join(root, ".aira"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := `{"schema":1,"project":{"slug":"demo","prefixes":["DEMO"]},"lease":{"ttl_seconds":900,"heartbeat_seconds":30}}`
	if err := os.WriteFile(filepath.Join(root, ".aira", "config"), []byte(config+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	project, err := OpenWithoutStore(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if project.GitOps == nil {
		t.Fatalf("store-free project dependencies = %+v", project)
	}
	for _, name := range []string{"state.db", "state.db-wal", "state.db-shm", "registry.jsonl"} {
		path := filepath.Join(stateHome, "aira", name)
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("OpenWithoutStore created %s: %v", path, err)
		}
	}
}

func TestInitWithoutPrefixesIsRefusedAndWritesNothing(t *testing.T) {
	root := t.TempDir()
	gitInit(t, root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for name, args := range map[string]map[string]any{
		"no args":         {},
		"slug only":       {"project": "demo"},
		"empty prefixes":  {"project": "demo", "prefixes": ""},
		"id_prefix alone": {"project": "demo", "id_prefix": "DEMO"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Init(context.Background(), root, args)
			if err == nil {
				t.Fatal("init without prefixes succeeded")
			}
			if !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID:") {
				t.Fatalf("code = %v, want E_CONFIG_INVALID", err)
			}
			for _, want := range []string{"--prefixes", "--prefix <P>", "exclusive"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error does not mention %q: %v", want, err)
				}
			}
			if _, statErr := os.Stat(filepath.Join(root, ".aira", "config")); !os.IsNotExist(statErr) {
				t.Fatalf("refused init left a config: %v", statErr)
			}
			if _, statErr := os.Stat(filepath.Join(root, ".aira")); !os.IsNotExist(statErr) {
				t.Fatalf("refused init left .aira: %v", statErr)
			}
		})
	}
}

func TestGitValueDoesNotRetryOutsideGitRepo(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	_, err := gitValue(context.Background(), dir, "--show-toplevel")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("gitValue succeeded outside a git repository")
	}
	if !isDeterministicGitRevParseError(err) {
		t.Fatalf("expected deterministic exit-128 error, got %v", err)
	}
	if elapsed >= 70*time.Millisecond {
		t.Fatalf("gitValue slept/retried on non-git dir: elapsed=%v", elapsed)
	}
}

func gitInit(t *testing.T, dir string) {
	t.Helper()
	if err := exec.Command("git", "-C", dir, "init", "-q").Run(); err != nil {
		t.Fatal(err)
	}
}
