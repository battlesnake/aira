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
	"reflect"
	"sort"
	"strings"
	"time"

	"aira/internal/domain"
	"aira/internal/gitcontext"
	"aira/internal/gitremote"
	"aira/internal/store"
)

type Config struct {
	Schema  int                      `json:"schema"`
	Project ProjectConfig            `json:"project"`
	Store   *domain.EntryStoreConfig `json:"store,omitempty"` // covers: AIRA-393
	Lease   LeaseConfig              `json:"lease"`
	Run     json.RawMessage          `json:"run,omitempty"`
	Git     GitConfig                `json:"git,omitempty"`
	Intel   *IntelConfig             `json:"intel,omitempty"`
}

// schema2ConfigError tags any config read or validation error originating from
// a config file that declared "schema": 2.
// covers: AIRA-393
type schema2ConfigError struct {
	err error
}

func (e schema2ConfigError) Error() string { return e.err.Error() }
func (e schema2ConfigError) Unwrap() error { return e.err }

func wrapSchema2ConfigError(err error) error {
	if err == nil || IsSchema2ConfigError(err) {
		return err
	}
	return schema2ConfigError{err: err}
}

// IsSchema2ConfigError reports whether err came from reading or validating a
// .aira/config file that declared "schema": 2.
// covers: AIRA-393
func IsSchema2ConfigError(err error) bool {
	var target schema2ConfigError
	return errors.As(err, &target)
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
	Prefixes            []string          `json:"prefixes,omitempty"`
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

// parseGitRevParseLines splits git rev-parse output into exactly count paths,
// stripping a single trailing LF without calling TrimSpace on any path, and
// refusing any path that contains an embedded LF (O4).
// covers: AIRA-403
func parseGitRevParseLines(out string, count int) ([]string, bool) {
	if !strings.HasSuffix(out, "\n") {
		return nil, false
	}
	trimmed := strings.TrimSuffix(out, "\n")
	lines := strings.Split(trimmed, "\n")
	if len(lines) != count {
		return nil, false
	}
	for _, line := range lines {
		if line == "" {
			return nil, false
		}
	}
	return lines, true
}

func discoverGitRoot(ctx context.Context, cwd, notProject string) (string, error) {
	out, err := gitValue(ctx, cwd, "--show-toplevel")
	if err != nil {
		return "", errors.New("E_NOT_PROJECT: " + notProject)
	}
	lines, ok := parseGitRevParseLines(out, 1)
	if !ok {
		return "", errors.New("E_NOT_PROJECT: " + notProject)
	}
	return filepath.Abs(lines[0])
}

// covers: AIRA-393
func buildGitProjectWithoutState(root, common, gitDir string) Project {
	canonicalCommon, err := filepath.EvalSymlinks(common)
	if err != nil {
		canonicalCommon = common
	}
	canonicalGitDir, err := filepath.EvalSymlinks(gitDir)
	if err != nil {
		canonicalGitDir = gitDir
	}
	return Project{
		Root: root, CommonDir: common, GitDir: gitDir,
		ProjectID: hashID(canonicalCommon), WorktreeID: hashID(canonicalGitDir),
	}
}

func buildGitProject(root, common, gitDir string) (Project, error) {
	project := buildGitProjectWithoutState(root, common, gitDir)
	state, err := store.DefaultStateDir()
	if err != nil {
		return Project{}, err
	}
	project.StateDir = state
	return project, nil
}

// covers: AIRA-393, AIRA-403
func discoverGitIdentityWithoutState(ctx context.Context, cwd, notProject string) (Project, error) {
	out, err := gitValue(ctx, cwd, "--show-toplevel", "--git-common-dir", "--git-dir")
	if err != nil {
		return Project{}, errors.New("E_NOT_PROJECT: " + notProject)
	}
	lines, ok := parseGitRevParseLines(out, 3)
	if !ok {
		return Project{}, errors.New("E_NOT_PROJECT: " + notProject)
	}
	root, err := filepath.Abs(lines[0])
	if err != nil {
		return Project{}, err
	}
	cwdAbs, err := filepath.Abs(cwd)
	if err != nil {
		cwdAbs = root
	}
	common := absoluteGitPath(cwdAbs, lines[1])
	gitDir := absoluteGitPath(cwdAbs, lines[2])
	return buildGitProjectWithoutState(root, common, gitDir), nil
}

func discoverGitIdentity(ctx context.Context, cwd, notProject string) (Project, error) {
	project, err := discoverGitIdentityWithoutState(ctx, cwd, notProject)
	if err != nil {
		return Project{}, err
	}
	state, err := store.DefaultStateDir()
	if err != nil {
		return Project{}, err
	}
	project.StateDir = state
	return project, nil
}

func gitIdentity(ctx context.Context, root string) (Project, error) {
	if strings.ContainsRune(root, '\n') {
		return Project{}, errors.New("E_NOT_PROJECT: git directory is unavailable")
	}
	out, err := gitValue(ctx, root, "--git-common-dir", "--git-dir")
	if err != nil {
		return Project{}, errors.New("E_NOT_PROJECT: git directory is unavailable")
	}
	lines, ok := parseGitRevParseLines(out, 2)
	if !ok {
		return Project{}, errors.New("E_NOT_PROJECT: git directory is unavailable")
	}
	common := absoluteGitPath(root, lines[0])
	gitDir := absoluteGitPath(root, lines[1])
	return buildGitProject(root, common, gitDir)
}

// DiscoverConfig resolves git identity and reads .aira/config without calling
// store.DefaultStateDir, so stateless entry-v1 verbs work even when both HOME
// and XDG_STATE_HOME are unset.
// covers: AIRA-393
func DiscoverConfig(ctx context.Context, cwd string) (Project, error) {
	project, err := discoverGitIdentityWithoutState(ctx, cwd, "current directory is not a git worktree")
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

func Discover(ctx context.Context, cwd string) (Project, error) {
	project, err := DiscoverConfig(ctx, cwd)
	if err != nil {
		return Project{}, err
	}
	state, err := store.DefaultStateDir()
	if err != nil {
		return Project{}, err
	}
	project.StateDir = state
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
			// covers: AIRA-393
			if config.Schema == 2 {
				return InitPlan{}, errors.New("E_CONFIG_INVALID: --prefixes is not supported when adopting a schema 2 config (prefixes are declared in store.classes)")
			}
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

// configSchema1Wire omits Store so schema-1 decoding continues to refuse any
// "store" key via DisallowUnknownFields.
// covers: AIRA-393
type configSchema1Wire struct {
	Schema  int             `json:"schema"`
	Project ProjectConfig   `json:"project"`
	Lease   LeaseConfig     `json:"lease"`
	Run     json.RawMessage `json:"run,omitempty"`
	Git     GitConfig       `json:"git,omitempty"`
	Intel   *IntelConfig    `json:"intel,omitempty"`
}

// inspectDeclaredSchema extracts top-level "schema" from the single-decoded
// top-level map (or falls back to streaming tokens when JSON is truncated) so
// callers know the declared schema and whether to tag errors as schema-2.
// covers: AIRA-393, AIRA-403
func inspectDeclaredSchema(data []byte, top map[string]json.RawMessage, topErr error) (int, bool, bool) {
	if topErr == nil && top != nil {
		if raw, ok := top["schema"]; ok {
			var schema int
			if json.Unmarshal(raw, &schema) == nil {
				return schema, true, schema == 2
			}
			return 0, false, false
		}
		for _, k := range sortedKeys(top) {
			if strings.EqualFold(k, "schema") {
				var schema int
				if json.Unmarshal(top[k], &schema) == nil && schema == 2 {
					return 0, false, true
				}
			}
		}
		return 0, false, false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return 0, false, false
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return 0, false, false
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return 0, false, false
		}
		key, ok := keyTok.(string)
		if !ok {
			return 0, false, false
		}
		if key == "schema" {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return 0, false, false
			}
			var schema int
			if json.Unmarshal(raw, &schema) == nil {
				return schema, true, schema == 2
			}
			return 0, false, false
		}
		if strings.EqualFold(key, "schema") {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return 0, false, false
			}
			var schema int
			if json.Unmarshal(raw, &schema) == nil && schema == 2 {
				return 0, false, true
			}
			continue
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return 0, false, false
		}
	}
	return 0, false, false
}

// covers: AIRA-393, AIRA-403
func readConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("E_CONFIG_INVALID: %w", err)
	}
	var top map[string]json.RawMessage
	topErr := json.NewDecoder(bytes.NewReader(data)).Decode(&top)
	_, _, isSchema2 := inspectDeclaredSchema(data, top, topErr)
	wrapErr := func(err error) error {
		if isSchema2 {
			return wrapSchema2ConfigError(err)
		}
		return err
	}

	if topErr == nil && top != nil && isSchema2 {
		if err := rejectUnknownJSONFields(top, "", map[string]bool{
			"schema":  true,
			"project": true,
			"store":   true,
			"lease":   true,
			"run":     true,
			"git":     true,
			"intel":   true,
		}); err != nil {
			return Config{}, wrapErr(err)
		}
		if err := validateSchema2RawTop(top); err != nil {
			return Config{}, wrapErr(err)
		}
	}

	var config Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if !isSchema2 {
		var wire configSchema1Wire
		if err := dec.Decode(&wire); err != nil {
			var typeErr *json.UnmarshalTypeError
			if errors.As(err, &typeErr) {
				switch {
				case typeErr.Struct == "configSchema1Wire":
					typeErr.Struct = "Config"
				case typeErr.Struct == "" && typeErr.Type == reflect.TypeFor[configSchema1Wire]():
					typeErr.Type = reflect.TypeFor[Config]()
				}
			}
			return Config{}, fmt.Errorf("E_CONFIG_INVALID: %w", err)
		}
		config = Config{
			Schema:  wire.Schema,
			Project: wire.Project,
			Lease:   wire.Lease,
			Run:     wire.Run,
			Git:     wire.Git,
			Intel:   wire.Intel,
		}
	} else {
		if err := dec.Decode(&config); err != nil {
			return Config{}, wrapErr(fmt.Errorf("E_CONFIG_INVALID: %w", err))
		}
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return Config{}, wrapErr(errors.New("E_CONFIG_INVALID: config contains multiple JSON values"))
		}
		return Config{}, wrapErr(fmt.Errorf("E_CONFIG_INVALID: %w", err))
	}
	if !isSchema2 {
		if err := rejectNonCanonicalSchema1TopFields(data); err != nil {
			return Config{}, err
		}
	}
	if err := validateConfig(config); err != nil {
		return Config{}, wrapErr(err)
	}
	return config, nil
}

// validateSchema2RawTop checks schema-2 structural constraints and rejects
// unknown fields with their exact JSON path (e.g. store.classes[0].keys[0].extra)
// before strict struct decoding runs.
// covers: AIRA-393, AIRA-403
func validateSchema2RawTop(top map[string]json.RawMessage) error {

	if projRaw, ok := top["project"]; ok {
		if isJSONNull(projRaw) {
			return errors.New("E_CONFIG_INVALID: project must be a JSON object")
		}
		var projMap map[string]json.RawMessage
		if err := json.Unmarshal(projRaw, &projMap); err != nil {
			return errors.New("E_CONFIG_INVALID: project must be a JSON object")
		}
		if _, has := projMap["prefixes"]; has {
			return errors.New("E_CONFIG_INVALID: project.prefixes is not allowed in schema 2 (use store.classes[].prefixes)")
		}
		if _, has := projMap["requirement_prefixes"]; has {
			return errors.New("E_CONFIG_INVALID: project.requirement_prefixes is not allowed in schema 2 (use store.classes[].prefixes)")
		}
		if err := rejectUnknownJSONFields(projMap, "project", map[string]bool{
			"slug":         true,
			"id_prefix":    true,
			"review":       true,
			"test_reports": true,
			"compute":      true,
			"commands":     true,
		}); err != nil {
			return err
		}
		if v, has := projMap["slug"]; has {
			if err := checkJSONString(v, "project.slug"); err != nil {
				return err
			}
		}
		if v, has := projMap["id_prefix"]; has {
			if err := checkJSONString(v, "project.id_prefix"); err != nil {
				return err
			}
		}
	}

	storeRaw, hasStore := top["store"]
	if !hasStore || isJSONNull(storeRaw) {
		return errors.New("E_CONFIG_INVALID: store is required for schema 2")
	}
	var storeMap map[string]json.RawMessage
	if err := json.Unmarshal(storeRaw, &storeMap); err != nil {
		return errors.New("E_CONFIG_INVALID: store must be a JSON object")
	}
	if err := rejectUnknownJSONFields(storeMap, "store", map[string]bool{
		"format":  true,
		"dir":     true,
		"floors":  true,
		"classes": true,
	}); err != nil {
		return err
	}
	if v, has := storeMap["format"]; has {
		if err := checkJSONString(v, "store.format"); err != nil {
			return err
		}
	}
	if v, has := storeMap["dir"]; has {
		if err := checkJSONString(v, "store.dir"); err != nil {
			return err
		}
	}
	if floorsRaw, has := storeMap["floors"]; has && !isJSONNull(floorsRaw) {
		var floorsMap map[string]json.RawMessage
		if err := json.Unmarshal(floorsRaw, &floorsMap); err != nil {
			return errors.New("E_CONFIG_INVALID: store.floors must be a JSON object")
		}
		floorKeys := sortedKeys(floorsMap)
		for _, k := range floorKeys {
			var n int
			if isJSONNull(floorsMap[k]) || json.Unmarshal(floorsMap[k], &n) != nil {
				return fmt.Errorf("E_CONFIG_INVALID: store.floors.%s must be an integer", k)
			}
		}
	}
	if classesRaw, has := storeMap["classes"]; has && !isJSONNull(classesRaw) {
		var classes []json.RawMessage
		if err := json.Unmarshal(classesRaw, &classes); err != nil {
			return errors.New("E_CONFIG_INVALID: store.classes must be an array")
		}
		for i, clsRaw := range classes {
			clsPath := fmt.Sprintf("store.classes[%d]", i)
			if isJSONNull(clsRaw) {
				return fmt.Errorf("E_CONFIG_INVALID: %s must be a JSON object", clsPath)
			}
			var clsMap map[string]json.RawMessage
			if err := json.Unmarshal(clsRaw, &clsMap); err != nil {
				return fmt.Errorf("E_CONFIG_INVALID: %s must be a JSON object", clsPath)
			}
			if err := rejectUnknownJSONFields(clsMap, clsPath, map[string]bool{
				"name":           true,
				"prefixes":       true,
				"statuses":       true,
				"dead":           true,
				"default_status": true,
				"keys":           true,
			}); err != nil {
				return err
			}
			if v, ok := clsMap["name"]; ok {
				if err := checkJSONString(v, clsPath+".name"); err != nil {
					return err
				}
			}
			if v, ok := clsMap["default_status"]; ok {
				if err := checkJSONString(v, clsPath+".default_status"); err != nil {
					return err
				}
			}
			if v, ok := clsMap["prefixes"]; ok {
				if err := checkJSONStringSlice(v, clsPath+".prefixes"); err != nil {
					return err
				}
			}
			if v, ok := clsMap["statuses"]; ok {
				if err := checkJSONStringSlice(v, clsPath+".statuses"); err != nil {
					return err
				}
			}
			if v, ok := clsMap["dead"]; ok {
				if err := checkJSONStringSlice(v, clsPath+".dead"); err != nil {
					return err
				}
			}
			if keysRaw, ok := clsMap["keys"]; ok && !isJSONNull(keysRaw) {
				var keys []json.RawMessage
				if err := json.Unmarshal(keysRaw, &keys); err != nil {
					return fmt.Errorf("E_CONFIG_INVALID: %s.keys must be an array", clsPath)
				}
				for j, keyRaw := range keys {
					keyPath := fmt.Sprintf("%s.keys[%d]", clsPath, j)
					if isJSONNull(keyRaw) {
						return fmt.Errorf("E_CONFIG_INVALID: %s must be a JSON object", keyPath)
					}
					var keyMap map[string]json.RawMessage
					if err := json.Unmarshal(keyRaw, &keyMap); err != nil {
						return fmt.Errorf("E_CONFIG_INVALID: %s must be a JSON object", keyPath)
					}
					if err := rejectUnknownJSONFields(keyMap, keyPath, map[string]bool{
						"name":   true,
						"type":   true,
						"values": true,
					}); err != nil {
						return err
					}
					if v, ok := keyMap["name"]; ok {
						if err := checkJSONString(v, keyPath+".name"); err != nil {
							return err
						}
					}
					if v, ok := keyMap["type"]; ok {
						if err := checkJSONString(v, keyPath+".type"); err != nil {
							return err
						}
					}
					if v, ok := keyMap["values"]; ok {
						if err := checkJSONStringSlice(v, keyPath+".values"); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	if intelRaw, ok := top["intel"]; ok {
		if err := validateIntelRaw(intelRaw); err != nil {
			return err
		}
	}
	return nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func sortedKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// rejectNonCanonicalSchema1TopFields scans top-level JSON keys in document
// order after strict schema-1 decoding succeeds and refuses case-mismatched
// keys such as "Schema" or "Project" using the base `json: unknown field`
// wording (O3).
// covers: AIRA-403
func rejectNonCanonicalSchema1TopFields(data []byte) error {
	allowed := map[string]bool{
		"schema":  true,
		"project": true,
		"lease":   true,
		"run":     true,
		"git":     true,
		"intel":   true,
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil
		}
		if !allowed[key] {
			return fmt.Errorf("E_CONFIG_INVALID: json: unknown field %q", key)
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil
		}
	}
	return nil
}

func rejectUnknownJSONFields(m map[string]json.RawMessage, prefix string, allowed map[string]bool) error {
	for _, k := range sortedKeys(m) {
		if !allowed[k] {
			path := k
			if prefix != "" {
				path = prefix + "." + k
			}
			return fmt.Errorf("E_CONFIG_INVALID: %s: unknown field %q", path, k)
		}
	}
	return nil
}

func checkJSONString(raw json.RawMessage, path string) error {
	if isJSONNull(raw) {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("E_CONFIG_INVALID: %s must be a string", path)
	}
	return nil
}

func checkJSONStringSlice(raw json.RawMessage, path string) error {
	if isJSONNull(raw) {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return fmt.Errorf("E_CONFIG_INVALID: %s must be an array of strings", path)
	}
	for i, item := range items {
		var s string
		if isJSONNull(item) || json.Unmarshal(item, &s) != nil {
			return fmt.Errorf("E_CONFIG_INVALID: %s[%d] must be a string", path, i)
		}
	}
	return nil
}

// covers: AIRA-393, AIRA-403
func validateConfig(config Config) error {
	switch config.Schema {
	case 1:
		if config.Store != nil {
			return errors.New("E_CONFIG_INVALID: store is not allowed in schema 1")
		}
		return validateSchema1Config(config)
	case 2:
		return wrapSchema2ConfigError(validateSchema2Config(config))
	default:
		return errors.New("E_CONFIG_INVALID: unsupported config schema")
	}
}

func validateSchema1Config(config Config) error {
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
	if err := validateIntelConfig(config.Intel); err != nil {
		return err
	}
	return validateLeaseAndGitConfig(config, false)
}

// covers: AIRA-393, AIRA-403
func validateSchema2Config(config Config) error {
	if err := domain.ValidateProjectSlug(config.Project.Slug); err != nil {
		return fmt.Errorf("E_CONFIG_INVALID: project.slug %q is invalid", config.Project.Slug)
	}
	if _, err := store.LoadReviewPolicy(config.Project.Review); err != nil {
		detail := strings.TrimPrefix(err.Error(), "E_CONFIG_INVALID: ")
		return fmt.Errorf("E_CONFIG_INVALID: project.review: %s", detail)
	}
	if len(config.Project.Prefixes) > 0 {
		return errors.New("E_CONFIG_INVALID: project.prefixes is not allowed in schema 2 (use store.classes[].prefixes)")
	}
	if len(config.Project.RequirementPrefixes) > 0 {
		return errors.New("E_CONFIG_INVALID: project.requirement_prefixes is not allowed in schema 2 (use store.classes[].prefixes)")
	}
	if config.Project.TestReports.MaxReports < 0 {
		return errors.New("E_CONFIG_INVALID: project.test_reports.max_reports must be non-negative")
	}
	if config.Project.TestReports.MaxAgeDays < 0 {
		return errors.New("E_CONFIG_INVALID: project.test_reports.max_age_days must be non-negative")
	}
	if config.Project.Compute.MaxEvents < 0 {
		return errors.New("E_CONFIG_INVALID: project.compute.max_events must be non-negative")
	}
	if config.Project.Compute.MaxAgeDays < 0 {
		return errors.New("E_CONFIG_INVALID: project.compute.max_age_days must be non-negative")
	}
	if config.Project.Compute.MaxQuotaSnapshots < 0 {
		return errors.New("E_CONFIG_INVALID: project.compute.max_quota_snapshots must be non-negative")
	}
	if config.Store == nil {
		return errors.New("E_CONFIG_INVALID: store is required for schema 2")
	}
	if err := domain.ValidateEntryStoreConfig(*config.Store); err != nil {
		return err
	}
	if config.Project.IDPrefix != "" {
		idp := config.Project.IDPrefix
		if len(idp) < 2 || idp != strings.ToUpper(idp) {
			return fmt.Errorf("E_CONFIG_INVALID: project.id_prefix %q must match ^[A-Z]{2,}$", idp)
		}
		for _, r := range idp {
			if r < 'A' || r > 'Z' {
				return fmt.Errorf("E_CONFIG_INVALID: project.id_prefix %q must match ^[A-Z]{2,}$", idp)
			}
		}
		for _, prefix := range config.Store.AllPrefixes() {
			if prefix == idp {
				return fmt.Errorf("E_CONFIG_INVALID: project.id_prefix %q must not equal declared store prefix %q", idp, prefix)
			}
		}
	}
	if err := validateIntelConfig(config.Intel); err != nil {
		return err
	}
	return validateLeaseAndGitConfig(config, true)
}

// covers: AIRA-403
func validateLeaseAndGitConfig(config Config, isSchema2 bool) error {
	ttlSeconds := config.Lease.TTLSeconds
	if ttlSeconds == 0 {
		ttlSeconds = 900
	}
	if ttlSeconds <= 0 || ttlSeconds < 60 || ttlSeconds > 86400 {
		if isSchema2 {
			return errors.New("E_CONFIG_INVALID: lease.ttl_seconds is outside the permitted range")
		}
		return errors.New("E_CONFIG_INVALID: lease ttl is outside the permitted range")
	}
	heartbeatSeconds := config.Lease.HeartbeatSeconds
	if heartbeatSeconds == 0 {
		heartbeatSeconds = 30
	}
	if heartbeatSeconds <= 0 {
		if isSchema2 {
			return errors.New("E_CONFIG_INVALID: lease.heartbeat_seconds must be positive")
		}
		return errors.New("E_CONFIG_INVALID: heartbeat must be positive")
	}
	if heartbeatSeconds >= ttlSeconds {
		if isSchema2 {
			return errors.New("E_CONFIG_INVALID: lease.heartbeat_seconds must be shorter than lease.ttl_seconds")
		}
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
