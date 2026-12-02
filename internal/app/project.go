package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"aira/internal/domain"
	"aira/internal/gitcontext"
	"aira/internal/gitremote"
	"aira/internal/store"
)

type Config struct {
	Schema  int             `json:"schema"`
	Project ProjectConfig   `json:"project"`
	Lease   LeaseConfig     `json:"lease"`
	Run     json.RawMessage `json:"run,omitempty"`
	Git     GitConfig       `json:"git,omitempty"`
}

type GitConfig struct {
	GhFallback               *bool  `json:"gh_fallback,omitempty"`
	SSHConnectTimeoutSeconds int    `json:"ssh_connect_timeout_seconds,omitempty"`
	OpTimeoutSeconds         int    `json:"op_timeout_seconds,omitempty"`
	IntegrationRef           string `json:"integration_ref,omitempty"`
	sshTimeoutPresent        bool
	opTimeoutPresent         bool
}

// UnmarshalJSON preserves the distinction between an absent timeout (default)
// and an explicitly configured zero (invalid).
func (c *GitConfig) UnmarshalJSON(data []byte) error {
	type wire struct {
		GhFallback               *bool  `json:"gh_fallback,omitempty"`
		SSHConnectTimeoutSeconds *int   `json:"ssh_connect_timeout_seconds,omitempty"`
		OpTimeoutSeconds         *int   `json:"op_timeout_seconds,omitempty"`
		IntegrationRef           string `json:"integration_ref,omitempty"`
	}
	var value wire
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&value); err != nil {
		return err
	}
	c.GhFallback = value.GhFallback
	c.IntegrationRef = strings.TrimSpace(value.IntegrationRef)
	if value.SSHConnectTimeoutSeconds != nil {
		c.SSHConnectTimeoutSeconds, c.sshTimeoutPresent = *value.SSHConnectTimeoutSeconds, true
	}
	if value.OpTimeoutSeconds != nil {
		c.OpTimeoutSeconds, c.opTimeoutPresent = *value.OpTimeoutSeconds, true
	}
	return nil
}

type ProjectConfig struct {
	Slug                string            `json:"slug"`
	IDPrefix            string            `json:"id_prefix,omitempty"`
	Prefixes            []string          `json:"prefixes"`
	RequirementPrefixes []string          `json:"requirement_prefixes,omitempty"`
	Review              json.RawMessage   `json:"review,omitempty"`
	TestReports         TestReportsConfig `json:"test_reports,omitempty"`
	Compute             ComputeConfig     `json:"compute,omitempty"`
	Commands            json.RawMessage   `json:"commands,omitempty"`
}

type TestReportsConfig struct {
	MaxReports int `json:"max_reports,omitempty"`
	MaxAgeDays int `json:"max_age_days,omitempty"`
}

type ComputeConfig struct {
	MaxEvents         int `json:"max_events,omitempty"`
	MaxAgeDays        int `json:"max_age_days,omitempty"`
	MaxQuotaSnapshots int `json:"max_quota_snapshots,omitempty"`
}

type LeaseConfig struct {
	TTLSeconds       int `json:"ttl_seconds"`
	HeartbeatSeconds int `json:"heartbeat_seconds"`
}

type Project struct {
	Root       string
	CommonDir  string
	GitDir     string
	ProjectID  string
	WorktreeID string
	ConfigPath string
	Config     Config
	StateDir   string
	GitOps     *gitremote.Client `json:"-"`
}

type InitResult struct {
	Root     string   `json:"root"`
	Config   string   `json:"config"`
	Project  string   `json:"project"`
	Prefixes []string `json:"prefixes"`
	Created  bool     `json:"created"`
}

// InitPlan is a validated bootstrap descriptor. Preparing it performs git
// discovery but does not open the machine DB or write the config file, allowing
// the daemon to register it through its already-open shared DB first.
type InitPlan struct {
	Project Project
	Data    []byte
	Adopt   bool
}

func discoverGitRoot(ctx context.Context, cwd, notProject string) (string, error) {
	root, err := gitValue(ctx, cwd, "--show-toplevel")
	if err != nil {
		return "", errors.New("E_NOT_PROJECT: " + notProject)
	}
	return filepath.Abs(strings.TrimSpace(root))
}

func buildGitProject(root, common, gitDir string) (Project, error) {
	canonicalCommon, err := filepath.EvalSymlinks(common)
	if err != nil {
		canonicalCommon = common
	}
	canonicalGitDir, err := filepath.EvalSymlinks(gitDir)
	if err != nil {
		canonicalGitDir = gitDir
	}
	state, err := store.DefaultStateDir()
	if err != nil {
		return Project{}, err
	}
	return Project{
		Root: root, CommonDir: common, GitDir: gitDir,
		ProjectID: hashID(canonicalCommon), WorktreeID: hashID(canonicalGitDir),
		StateDir: state,
	}, nil
}

func discoverGitIdentity(ctx context.Context, cwd, notProject string) (Project, error) {
	out, err := gitValue(ctx, cwd, "--show-toplevel", "--git-common-dir", "--git-dir")
	if err != nil {
		return Project{}, errors.New("E_NOT_PROJECT: " + notProject)
	}
	lines := strings.Split(strings.TrimRight(out, "\r\n"), "\n")
	if len(lines) != 3 {
		return Project{}, errors.New("E_NOT_PROJECT: " + notProject)
	}
	root, err := filepath.Abs(strings.TrimSpace(lines[0]))
	if err != nil {
		return Project{}, err
	}
	cwdAbs, err := filepath.Abs(cwd)
	if err != nil {
		cwdAbs = root
	}
	common := absoluteGitPath(cwdAbs, strings.TrimSpace(lines[1]))
	gitDir := absoluteGitPath(cwdAbs, strings.TrimSpace(lines[2]))
	return buildGitProject(root, common, gitDir)
}

func gitIdentity(ctx context.Context, root string) (Project, error) {
	out, err := gitValue(ctx, root, "--git-common-dir", "--git-dir")
	if err != nil {
		return Project{}, errors.New("E_NOT_PROJECT: git directory is unavailable")
	}
	lines := strings.Split(strings.TrimRight(out, "\r\n"), "\n")
	if len(lines) != 2 {
		return Project{}, errors.New("E_NOT_PROJECT: git directory is unavailable")
	}
	common := absoluteGitPath(root, strings.TrimSpace(lines[0]))
	gitDir := absoluteGitPath(root, strings.TrimSpace(lines[1]))
	return buildGitProject(root, common, gitDir)
}

func Discover(ctx context.Context, cwd string) (Project, error) {
	project, err := discoverGitIdentity(ctx, cwd, "current directory is not a git worktree")
	if err != nil {
		return Project{}, err
	}
	configPath, err := findConfig(project.Root)
	if err != nil {
		return Project{}, err
	}
	config, err := readConfig(configPath)
	if err != nil {
		return Project{}, err
	}
	project.ConfigPath, project.Config = configPath, config
	return project, nil
}

// DiscoverBootstrap returns git identity before .aira/config exists. It is
// read-only and is used by the client to describe a routed init request.
func DiscoverBootstrap(ctx context.Context, cwd string) (Project, error) {
	return discoverGitIdentity(ctx, cwd, "aira init requires a git repository")
}

func Open(ctx context.Context, cwd string) (*store.Store, Project, error) {
	return OpenWithDiagnostics(ctx, cwd, nil)
}

func OpenWithDiagnostics(ctx context.Context, cwd string, diagnostics io.Writer) (*store.Store, Project, error) {
	project, err := Discover(ctx, cwd)
	if err != nil {
		return nil, Project{}, err
	}
	reviewPolicy, err := store.LoadReviewPolicy(project.Config.Project.Review)
	if err != nil {
		return nil, Project{}, err
	}
	s, err := store.Open(ctx, store.Options{
		Root: project.Root, CommonDir: project.CommonDir, GitDir: project.GitDir,
		DBPath:       filepath.Join(project.StateDir, "state.db"),
		RegistryPath: filepath.Join(project.StateDir, "registry.jsonl"),
		ProjectID:    project.ProjectID, WorktreeID: project.WorktreeID,
		ProjectSlug: project.Config.Project.Slug, Prefixes: project.Config.Project.Prefixes,
		RequirementPrefixes: project.Config.Project.RequirementPrefixes,
		IDPrefix:            project.Config.Project.IDPrefix,
		ReviewPolicy:        reviewPolicy,
		MaxReports:          project.Config.Project.TestReports.MaxReports,
		MaxAgeDays:          project.Config.Project.TestReports.MaxAgeDays,
		MaxComputeEvents:    project.Config.Project.Compute.MaxEvents,
		MaxComputeAgeDays:   project.Config.Project.Compute.MaxAgeDays,
		MaxQuotaSnapshots:   project.Config.Project.Compute.MaxQuotaSnapshots,
		LeaseTTLNS:          leaseTTLNS(project.Config),
	})
	if err != nil {
		return nil, Project{}, err
	}
	project, err = BuildWithoutStore(project, diagnostics)
	if err != nil {
		_ = s.Close()
		return nil, Project{}, err
	}
	return s, project, nil
}

// OpenWithoutStore builds the local execution dependencies for a carved verb
// without opening state.db or registering the client worktree.
func OpenWithoutStore(ctx context.Context, cwd string, diagnostics io.Writer) (Project, error) {
	project, err := Discover(ctx, cwd)
	if err != nil {
		return Project{}, err
	}
	return BuildWithoutStore(project, diagnostics)
}

// BuildWithoutStore constructs local execution dependencies from one already
// discovered project snapshot. It does not rediscover or open state.db.
func BuildWithoutStore(project Project, _ io.Writer) (Project, error) {
	project.GitOps = gitremote.New(resolvedGitConfig(project.Config.Git))
	return project, nil
}

func Init(ctx context.Context, cwd string, args map[string]any) (InitResult, error) {
	plan, err := PrepareInit(ctx, cwd, args)
	if err != nil {
		return InitResult{}, err
	}
	project := plan.Project
	reviewPolicy, err := store.LoadReviewPolicy(project.Config.Project.Review)
	if err != nil {
		return InitResult{}, err
	}
	dbPath := filepath.Join(project.StateDir, "state.db")
	registryPath := filepath.Join(project.StateDir, "registry.jsonl")
	db, err := store.OpenDB(dbPath, registryPath)
	if err != nil {
		return InitResult{}, err
	}
	defer func() {
		if db != nil {
			_ = db.Close()
		}
	}()
	tombstoned, err := db.ProjectEjected(ctx, project.ProjectID)
	if err != nil {
		return InitResult{}, err
	}
	if plan.Adopt || tombstoned {
		configBytes, err := json.Marshal(project.Config)
		if err != nil {
			return InitResult{}, err
		}
		digest := sha256.Sum256(configBytes)
		view, err := store.NewUnregisteredScope(db, store.ScopeOptions{
			Root: project.Root, CommonDir: project.CommonDir, GitDir: project.GitDir,
			ProjectID: project.ProjectID, WorktreeID: project.WorktreeID,
			ProjectSlug: project.Config.Project.Slug, Prefixes: project.Config.Project.Prefixes,
			RequirementPrefixes: project.Config.Project.RequirementPrefixes, IDPrefix: project.Config.Project.IDPrefix, ReviewPolicy: reviewPolicy,
			LeaseTTLNS: leaseTTLNS(project.Config), ConfigDigest: hex.EncodeToString(digest[:]), Bootstrap: true,
		})
		if err != nil {
			return InitResult{}, err
		}
		if err := view.PreflightAdoption(ctx); err != nil {
			return InitResult{}, err
		}
		if err := view.StageAdoption(ctx); err != nil {
			return InitResult{}, err
		}
		staged := true
		defer func() {
			if staged {
				_ = view.RollbackStagedAdoption(context.Background())
			}
		}()
		if plan.Adopt {
			if err := view.Rebuild(ctx); err != nil {
				return InitResult{}, err
			}
		} else if err := CommitInit(plan); err != nil {
			return InitResult{}, err
		}
		if err := view.Register(ctx); err != nil {
			return InitResult{}, err
		}
		staged = false
		return plan.Result(cwd)
	}
	if err := db.Close(); err != nil {
		return InitResult{}, err
	}
	db = nil
	s, err := store.Open(ctx, store.Options{
		Root: project.Root, CommonDir: project.CommonDir, GitDir: project.GitDir,
		DBPath: dbPath, RegistryPath: registryPath,
		ProjectID: project.ProjectID, WorktreeID: project.WorktreeID,
		ProjectSlug: project.Config.Project.Slug, Prefixes: project.Config.Project.Prefixes,
		RequirementPrefixes: project.Config.Project.RequirementPrefixes,
		IDPrefix:            project.Config.Project.IDPrefix,
		ReviewPolicy:        reviewPolicy, LeaseTTLNS: leaseTTLNS(project.Config),
	})
	if err != nil {
		return InitResult{}, err
	}
	if err := CommitInit(plan); err != nil {
		_ = s.Close()
		return InitResult{}, err
	}
	if err := s.Close(); err != nil {
		return InitResult{}, err
	}
	return plan.Result(cwd)
}

// PrepareInit validates and discovers an init bootstrap without opening state.db
// or writing .aira/config.
func PrepareInit(ctx context.Context, cwd string, args map[string]any) (InitPlan, error) {
	root, err := discoverGitRoot(ctx, cwd, "aira init requires a git repository")
	if err != nil {
		return InitPlan{}, err
	}
	configPath := filepath.Join(root, ".aira", "config")
	adopt := false
	var config Config
	var data []byte
	if existing, statErr := os.ReadFile(configPath); statErr == nil {
		configCommand := exec.CommandContext(ctx, "git", "-C", root, "show", "HEAD:.aira/config")
		configCommand.Env = gitcontext.ScrubbedEnvironment()
		committed, err := configCommand.Output()
		if err != nil {
			return InitPlan{}, errors.New("E_ALREADY_INITIALIZED: .aira/config already exists")
		}
		if !bytes.Equal(existing, committed) {
			return InitPlan{}, errors.New("E_CONFIG_INVALID: working .aira/config diverges from committed config")
		}
		config, err = readConfig(configPath)
		if err != nil {
			return InitPlan{}, err
		}
		if requested := stringArg(args, "project"); requested != "" && requested != config.Project.Slug {
			return InitPlan{}, fmt.Errorf("E_CONFIG_INVALID: committed project slug mismatch: config=%s requested=%s", config.Project.Slug, requested)
		}
		if requested := stringSlice(args, "prefixes"); len(requested) > 0 {
			for i := range requested {
				requested[i] = strings.ToUpper(requested[i])
			}
			if strings.Join(requested, "\x00") != strings.Join(config.Project.Prefixes, "\x00") {
				return InitPlan{}, fmt.Errorf("E_CONFIG_INVALID: committed project prefixes mismatch: config=%v requested=%v", config.Project.Prefixes, requested)
			}
		}
		if requested := strings.ToUpper(strings.TrimSpace(stringArg(args, "id_prefix"))); requested != "" && requested != strings.ToUpper(config.Project.IDPrefix) {
			return InitPlan{}, fmt.Errorf("E_CONFIG_INVALID: committed project id_prefix mismatch: config=%s requested=%s", config.Project.IDPrefix, requested)
		}
		data = committed
		adopt = true
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return InitPlan{}, statErr
	}
	if !adopt {
		slug := stringArg(args, "project")
		if slug == "" {
			slug = strings.ToLower(filepath.Base(root))
		}
		prefixes := stringSlice(args, "prefixes")
		if len(prefixes) == 0 {
			return InitPlan{}, errors.New("E_CONFIG_INVALID: a new project needs at least one ID prefix: pass --prefixes <P,...> or --prefix <P> (repeatable), for example --prefix DEMO. Prefixes are exclusive across every project on this machine, so AIRA does not choose one for you")
		}
		for i := range prefixes {
			prefixes[i] = strings.ToUpper(prefixes[i])
		}
		idPrefix := strings.ToUpper(strings.TrimSpace(stringArg(args, "id_prefix")))
		config = Config{Schema: 1, Project: ProjectConfig{Slug: slug, IDPrefix: idPrefix, Prefixes: prefixes}, Lease: LeaseConfig{TTLSeconds: 900, HeartbeatSeconds: 30}}
		if err := validateConfig(config); err != nil {
			return InitPlan{}, err
		}
		var err error
		data, err = json.MarshalIndent(config, "", "  ")
		if err != nil {
			return InitPlan{}, err
		}
		data = append(data, '\n')
	}
	project, err := gitIdentity(ctx, root)
	if err != nil {
		return InitPlan{}, err
	}
	project.ConfigPath, project.Config = configPath, config
	return InitPlan{Project: project, Data: data, Adopt: adopt}, nil
}

// CommitInit writes the config prepared by PrepareInit.
func CommitInit(plan InitPlan) error {
	if plan.Adopt {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(plan.Project.Root, ".aira", "tickets"), 0o755); err != nil {
		return err
	}
	return writeConfig(plan.Project.ConfigPath, plan.Data)
}

// Result presents a prepared init relative to the caller, preserving the
// existing CLI contract.
func (plan InitPlan) Result(cwd string) (InitResult, error) {
	project := plan.Project
	cwdAbs, err := filepath.Abs(cwd)
	if err != nil {
		return InitResult{}, err
	}
	relRoot, err := filepath.Rel(cwdAbs, project.Root)
	if err != nil {
		return InitResult{}, err
	}
	relConfig, err := filepath.Rel(cwdAbs, project.ConfigPath)
	if err != nil {
		return InitResult{}, err
	}
	return InitResult{Root: filepath.ToSlash(relRoot), Config: filepath.ToSlash(relConfig), Project: project.Config.Project.Slug, Prefixes: project.Config.Project.Prefixes, Created: true}, nil
}

func leaseTTLNS(config Config) uint64 {
	if config.Lease.TTLSeconds <= 0 {
		return 0
	}
	return uint64(config.Lease.TTLSeconds) * 1000 * 1000 * 1000
}

func findConfig(root string) (string, error) {
	current := root
	for {
		path := filepath.Join(current, ".aira", "config")
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", errors.New("E_CONFIG_MISSING: no .aira/config was found")
		}
		current = parent
	}
}

func readConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("E_CONFIG_INVALID: %w", err)
	}
	var config Config
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&config); err != nil {
		return Config{}, fmt.Errorf("E_CONFIG_INVALID: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return Config{}, errors.New("E_CONFIG_INVALID: config contains multiple JSON values")
		}
		return Config{}, fmt.Errorf("E_CONFIG_INVALID: %w", err)
	}
	if err := validateConfig(config); err != nil {
		return Config{}, err
	}
	return config, nil
}

func validateConfig(config Config) error {
	if config.Schema != 1 {
		return errors.New("E_CONFIG_INVALID: unsupported config schema")
	}
	if err := domain.ValidateProjectSlug(config.Project.Slug); err != nil {
		return err
	}
	if _, err := store.LoadReviewPolicy(config.Project.Review); err != nil {
		return err
	}
	if len(config.Project.Prefixes) == 0 {
		return errors.New("E_CONFIG_INVALID: config has no prefixes")
	}
	if config.Project.TestReports.MaxReports < 0 || config.Project.TestReports.MaxAgeDays < 0 || config.Project.Compute.MaxEvents < 0 || config.Project.Compute.MaxAgeDays < 0 || config.Project.Compute.MaxQuotaSnapshots < 0 {
		return errors.New("E_CONFIG_INVALID: telemetry retention values must be non-negative")
	}
	seen := map[string]bool{}
	for _, prefix := range config.Project.Prefixes {
		if len(prefix) < 2 || prefix != strings.ToUpper(prefix) {
			return fmt.Errorf("E_CONFIG_INVALID: invalid prefix %q", prefix)
		}
		for _, r := range prefix {
			if r < 'A' || r > 'Z' {
				return fmt.Errorf("E_CONFIG_INVALID: invalid prefix %q", prefix)
			}
		}
		if seen[prefix] {
			return fmt.Errorf("E_CONFIG_INVALID: duplicate prefix %q", prefix)
		}
		seen[prefix] = true
	}
	if idp := strings.TrimSpace(config.Project.IDPrefix); idp != "" {
		if len(idp) < 2 || idp != strings.ToUpper(idp) {
			return fmt.Errorf("E_CONFIG_INVALID: invalid id_prefix %q", config.Project.IDPrefix)
		}
		for _, r := range idp {
			if r < 'A' || r > 'Z' {
				return fmt.Errorf("E_CONFIG_INVALID: invalid id_prefix %q", config.Project.IDPrefix)
			}
		}
		for _, prefix := range append(append([]string(nil), config.Project.Prefixes...), config.Project.RequirementPrefixes...) {
			if strings.ToUpper(prefix) == idp {
				return fmt.Errorf("E_CONFIG_INVALID: id_prefix %q must not also be a project prefix", config.Project.IDPrefix)
			}
		}
	}
	ttlSeconds := config.Lease.TTLSeconds
	if ttlSeconds == 0 {
		ttlSeconds = 900
	}
	if ttlSeconds <= 0 || ttlSeconds < 60 || ttlSeconds > 86400 {
		return errors.New("E_CONFIG_INVALID: lease ttl is outside the permitted range")
	}
	heartbeatSeconds := config.Lease.HeartbeatSeconds
	if heartbeatSeconds == 0 {
		heartbeatSeconds = 30
	}
	if heartbeatSeconds <= 0 {
		return errors.New("E_CONFIG_INVALID: heartbeat must be positive")
	}
	if heartbeatSeconds >= ttlSeconds {
		return errors.New("E_CONFIG_INVALID: heartbeat must be shorter than ttl")
	}
	if (config.Git.sshTimeoutPresent && config.Git.SSHConnectTimeoutSeconds <= 0) || (!config.Git.sshTimeoutPresent && config.Git.SSHConnectTimeoutSeconds < 0) {
		return errors.New("E_CONFIG_INVALID: git.ssh_connect_timeout_seconds must be positive when configured")
	}
	if (config.Git.opTimeoutPresent && config.Git.OpTimeoutSeconds <= 0) || (!config.Git.opTimeoutPresent && config.Git.OpTimeoutSeconds < 0) {
		return errors.New("E_CONFIG_INVALID: git.op_timeout_seconds must be positive when configured")
	}
	maxDurationSeconds := int64((1<<63 - 1) / time.Second)
	if int64(config.Git.SSHConnectTimeoutSeconds) > maxDurationSeconds || int64(config.Git.OpTimeoutSeconds) > maxDurationSeconds {
		return errors.New("E_CONFIG_INVALID: git timeout exceeds time.Duration")
	}
	return nil
}

func resolvedGitConfig(config GitConfig) gitremote.Config {
	fallback := true
	if config.GhFallback != nil {
		fallback = *config.GhFallback
	}
	sshSeconds := config.SSHConnectTimeoutSeconds
	if sshSeconds == 0 && !config.sshTimeoutPresent {
		sshSeconds = 10
	}
	opSeconds := config.OpTimeoutSeconds
	if opSeconds == 0 && !config.opTimeoutPresent {
		opSeconds = 120
	}
	return gitremote.Config{
		GhFallback: fallback, SSHConnectTimeout: time.Duration(sshSeconds) * time.Second,
		OpTimeout: time.Duration(opSeconds) * time.Second,
	}
}

func writeConfig(path string, data []byte) error {
	tmp := path + ".aira-tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func isDeterministicGitRevParseError(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 128 {
		return false
	}
	stderr := strings.ToLower(string(exitErr.Stderr))
	return strings.Contains(stderr, "not a git repository") ||
		strings.Contains(stderr, "cannot change to") ||
		strings.Contains(stderr, "dubious ownership")
}

func gitValue(ctx context.Context, dir string, args ...string) (string, error) {
	commandArgs := append([]string{"-C", dir, "rev-parse"}, args...)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		out, err := runGitRevParse(ctx, commandArgs)
		if err == nil {
			return out, nil
		}
		lastErr = err
		if ctx.Err() != nil || isDeterministicGitRevParseError(err) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	return "", lastErr
}

func runGitRevParse(ctx context.Context, commandArgs []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "git", commandArgs...)
	command.Env = gitcontext.ScrubbedEnvironment()
	command.WaitDelay = 3 * time.Second
	output, err := command.Output()
	if err != nil {
		if errors.Is(err, exec.ErrWaitDelay) && command.ProcessState != nil && command.ProcessState.Success() && len(output) > 0 {
			return string(output), nil
		}
		return "", err
	}
	return string(output), nil
}

func absoluteGitPath(root, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Clean(filepath.Join(root, path))
}

func hashID(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func stringArg(args map[string]any, key string) string {
	value, _ := args[key].(string)
	return value
}

func stringSlice(args map[string]any, key string) []string {
	value := args[key]
	switch values := value.(type) {
	case []string:
		return values
	case []any:
		result := make([]string, 0, len(values))
		for _, item := range values {
			if value, ok := item.(string); ok {
				result = append(result, value)
			}
		}
		return result
	case string:
		if values == "" {
			return nil
		}
		return strings.Split(values, ",")
	default:
		return nil
	}
}
