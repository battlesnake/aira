package intelclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"aira/internal/gitcontext"
)

const (
	// DefaultTimeout bounds a single fast RPC call when the caller's context
	// has no tighter deadline.
	DefaultTimeout = 15 * time.Second

	// DefaultLongJobTimeout bounds explicit long-running background RPCs
	// (`sync`, `index`, `embed`, impact `diff_diagnostics`) executed on the
	// daemon's dedicated background job pools when the caller's context has no
	// tighter deadline.
	DefaultLongJobTimeout = 5 * time.Minute

	autoStartWaitBudget = 2 * time.Second
)

var requestSeq atomic.Uint64

func expandTilde(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "~" && !strings.HasPrefix(trimmed, "~/") {
		return trimmed, nil
	}
	home := strings.TrimSpace(os.Getenv("HOME"))
	if home == "" {
		resolvedHome, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(resolvedHome) == "" {
			return "", fmt.Errorf("%s: cannot expand ~ in %q: home directory unavailable", CodeIntelArgumentInvalid, raw)
		}
		home = strings.TrimSpace(resolvedHome)
	}
	if !filepath.IsAbs(home) {
		absHome, err := filepath.Abs(home)
		if err != nil {
			return "", fmt.Errorf("%s: resolve home directory %q: %w", CodeIntelArgumentInvalid, home, err)
		}
		home = absHome
	}
	if trimmed == "~" {
		return filepath.Clean(home), nil
	}
	return filepath.Join(home, trimmed[2:]), nil
}

func evalExistingAncestorSymlinks(cleanedAbs string) string {
	if resolved, err := filepath.EvalSymlinks(cleanedAbs); err == nil {
		return filepath.Clean(resolved)
	}
	var tail []string
	cur := cleanedAbs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleanedAbs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
	}
}

// CanonicalizePath expands leading `~` / `~/`, resolves relative paths against
// baseDir (falling back to the caller's working directory when baseDir is
// empty), cleans `.` / `..` segments, and resolves symlinks on existing
// directory ancestors so the `aira-intel` daemon never resolves relative paths
// against the wrong working directory.
func CanonicalizePath(raw, baseDir string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%s: path must not be empty", CodeIntelArgumentInvalid)
	}
	expanded, err := expandTilde(trimmed)
	if err != nil {
		return "", err
	}
	var abs string
	if filepath.IsAbs(expanded) {
		abs = filepath.Clean(expanded)
	} else if trimmedBase := strings.TrimSpace(baseDir); trimmedBase != "" {
		expandedBase, err := expandTilde(trimmedBase)
		if err != nil {
			return "", err
		}
		absBase, err := filepath.Abs(expandedBase)
		if err != nil {
			return "", fmt.Errorf("%s: resolve base directory %q: %w", CodeIntelArgumentInvalid, baseDir, err)
		}
		abs = filepath.Join(absBase, expanded)
	} else {
		resolvedAbs, err := filepath.Abs(expanded)
		if err != nil {
			return "", fmt.Errorf("%s: resolve path %q: %w", CodeIntelArgumentInvalid, raw, err)
		}
		abs = resolvedAbs
	}
	return evalExistingAncestorSymlinks(filepath.Clean(abs)), nil
}

// DefaultSocketPath resolves the `aira-intel` Unix domain socket path:
//  1. AIRA_INTEL_SOCKET env override (if non-empty)
//  2. $XDG_RUNTIME_DIR/aira/intel.sock (if XDG_RUNTIME_DIR is set)
//  3. $XDG_STATE_HOME/aira/intel.sock or ~/.local/state/aira/intel.sock
func DefaultSocketPath() string {
	if override := strings.TrimSpace(os.Getenv(EnvSocketPath)); override != "" {
		if canon, err := CanonicalizePath(override, ""); err == nil {
			return canon
		}
		return filepath.Clean(override)
	}
	if runtimeDir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); runtimeDir != "" {
		if canon, err := CanonicalizePath(filepath.Join(runtimeDir, "aira", "intel.sock"), ""); err == nil {
			return canon
		}
		return filepath.Join(runtimeDir, "aira", "intel.sock")
	}
	if stateHome := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); stateHome != "" {
		if canon, err := CanonicalizePath(filepath.Join(stateHome, "aira", "intel.sock"), ""); err == nil {
			return canon
		}
		return filepath.Join(stateHome, "aira", "intel.sock")
	}
	home, err := expandTilde("~")
	if err != nil || strings.TrimSpace(home) == "" {
		return filepath.Join(".local", "state", "aira", "intel.sock")
	}
	return filepath.Join(home, ".local", "state", "aira", "intel.sock")
}

// RepoScope identifies the git common directory (shared index key) and active
// worktree directory (live overlay key) for an intel request.
type RepoScope struct {
	RepoCommonDir string
	WorktreeDir   string
	// inWorktreeDir is the caller's base directory when (and only when) it lies
	// inside WorktreeDir (e.g. CLI cwd inside a subdir of WorktreeDir, or an
	// explicit scope_dir inside WorktreeDir). Never points into a different repo.
	inWorktreeDir string
	// callerDir is the caller's explicit scope_dir or cwd for host-anywhere
	// paths (such as standalone Diagnose.LogPath or Sync.SCIPPath).
	callerDir string
}

func isWithinOrEqualDir(candidate, root string) bool {
	c := strings.TrimSpace(candidate)
	r := strings.TrimSpace(root)
	if c == "" || r == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(r), filepath.Clean(c))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (s RepoScope) inWorktreeBase() string {
	if strings.TrimSpace(s.inWorktreeDir) != "" {
		return s.inWorktreeDir
	}
	if strings.TrimSpace(s.WorktreeDir) != "" {
		return s.WorktreeDir
	}
	if strings.TrimSpace(s.callerDir) != "" {
		return s.callerDir
	}
	return ""
}

func (s RepoScope) hostPathBase() string {
	if strings.TrimSpace(s.callerDir) != "" {
		return s.callerDir
	}
	if strings.TrimSpace(s.inWorktreeDir) != "" {
		return s.inWorktreeDir
	}
	if strings.TrimSpace(s.WorktreeDir) != "" {
		return s.WorktreeDir
	}
	return ""
}

// ResolveRepoScope resolves repo_common_dir and worktree_dir from:
//  1. explicit scopeDir (AIRA-82), if non-empty
//  2. targetPath's enclosing directory, if targetPath refers to an existing
//     filesystem path (file or dir)
//  3. the current working directory (".")
func ResolveRepoScope(ctx context.Context, scopeDir, targetPath string) (RepoScope, error) {
	dir := strings.TrimSpace(scopeDir)
	if dir != "" {
		canonDir, err := CanonicalizePath(dir, "")
		if err != nil {
			return RepoScope{}, fmt.Errorf("E_NOT_PROJECT: scope directory %q is invalid: %w", dir, err)
		}
		info, err := os.Stat(canonDir)
		if err != nil {
			return RepoScope{}, fmt.Errorf("E_NOT_PROJECT: scope directory %q is unavailable: %v", dir, err)
		}
		if !info.IsDir() {
			return RepoScope{}, fmt.Errorf("E_NOT_PROJECT: scope directory %q is not a directory", dir)
		}
		scope, err := gitRepoScope(ctx, canonDir)
		if err != nil {
			return RepoScope{}, err
		}
		scope.callerDir = canonDir
		if isWithinOrEqualDir(canonDir, scope.WorktreeDir) {
			scope.inWorktreeDir = canonDir
		} else {
			scope.inWorktreeDir = scope.WorktreeDir
		}
		return scope, nil
	}
	cwdCanon, _ := CanonicalizePath(".", "")
	if candidate := enclosingDirIfExists(targetPath, cwdCanon); candidate != "" {
		if scope, err := gitRepoScope(ctx, candidate); err == nil {
			scope.callerDir = cwdCanon
			if isWithinOrEqualDir(cwdCanon, scope.WorktreeDir) {
				scope.inWorktreeDir = cwdCanon
			} else {
				scope.inWorktreeDir = scope.WorktreeDir
			}
			return scope, nil
		}
	}
	scope, err := gitRepoScope(ctx, ".")
	if err != nil {
		return RepoScope{}, err
	}
	scope.callerDir = cwdCanon
	if isWithinOrEqualDir(cwdCanon, scope.WorktreeDir) {
		scope.inWorktreeDir = cwdCanon
	} else {
		scope.inWorktreeDir = scope.WorktreeDir
	}
	return scope, nil
}

func enclosingDirIfExists(targetPath, baseDir string) string {
	trimmed := strings.TrimSpace(targetPath)
	if trimmed == "" {
		return ""
	}
	resolved, err := CanonicalizePath(trimmed, baseDir)
	if err != nil {
		return ""
	}
	info, err := os.Stat(resolved)
	if err == nil {
		if info.IsDir() {
			return resolved
		}
		return filepath.Dir(resolved)
	}
	// If targetPath looks like a path inside an existing parent dir, try its parent.
	if strings.ContainsRune(trimmed, filepath.Separator) || strings.HasPrefix(trimmed, "~") {
		parent := filepath.Dir(resolved)
		if pInfo, pErr := os.Stat(parent); pErr == nil && pInfo.IsDir() {
			return parent
		}
	}
	return ""
}

func readOnlyGitEnv() []string {
	return append(gitcontext.ScrubbedEnvironment(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
}

func gitRepoScope(ctx context.Context, dir string) (RepoScope, error) {
	absDir, err := CanonicalizePath(dir, "")
	if err != nil {
		return RepoScope{}, fmt.Errorf("E_NOT_PROJECT: resolve directory %q: %w", dir, err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", "-C", absDir, "rev-parse", "--show-toplevel", "--git-common-dir")
	cmd.Env = readOnlyGitEnv()
	cmd.WaitDelay = 3 * time.Second
	out, err := cmd.Output()
	if err != nil {
		return RepoScope{}, fmt.Errorf("E_NOT_PROJECT: %q is not a git worktree", absDir)
	}
	text := string(out)
	if !strings.HasSuffix(text, "\n") {
		return RepoScope{}, fmt.Errorf("E_NOT_PROJECT: malformed git rev-parse output for %q", absDir)
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) != 2 || lines[0] == "" || lines[1] == "" {
		return RepoScope{}, fmt.Errorf("E_NOT_PROJECT: unexpected git rev-parse output for %q", absDir)
	}
	worktreeDir, err := CanonicalizePath(lines[0], absDir)
	if err != nil {
		return RepoScope{}, err
	}
	commonDir, err := CanonicalizePath(lines[1], absDir)
	if err != nil {
		return RepoScope{}, err
	}
	return RepoScope{
		RepoCommonDir: commonDir,
		WorktreeDir:   worktreeDir,
	}, nil
}

// Client speaks NDJSON-RPC v1 to `aira-intel` over a local Unix socket.
type Client struct {
	SocketPath     string
	Timeout        time.Duration
	LongJobTimeout time.Duration
	AutoStart      bool
	StartServer    func(ctx context.Context, socketPath string) error
	DialContext    func(ctx context.Context, network, addr string) (net.Conn, error)
	Now            func() time.Time
}

// NewClient constructs a Client using DefaultSocketPath, DefaultTimeout, and
// DefaultLongJobTimeout.
func NewClient() *Client {
	return &Client{
		SocketPath:     DefaultSocketPath(),
		Timeout:        DefaultTimeout,
		LongJobTimeout: DefaultLongJobTimeout,
	}
}

func (c *Client) now() time.Time {
	if c != nil && c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) socketPath() string {
	if c != nil && strings.TrimSpace(c.SocketPath) != "" {
		raw := strings.TrimSpace(c.SocketPath)
		if canon, err := CanonicalizePath(raw, ""); err == nil {
			return canon
		}
		return raw
	}
	return DefaultSocketPath()
}

func (c *Client) timeout() time.Duration {
	if c != nil && c.Timeout > 0 {
		return c.Timeout
	}
	return DefaultTimeout
}

func (c *Client) timeoutFor(req Request) time.Duration {
	switch {
	case req.Tool == ToolSync, req.Tool == ToolIndex, req.Tool == ToolEmbed, isDiffDiagnostics(req):
		if c != nil && c.LongJobTimeout > 0 {
			return c.LongJobTimeout
		}
		if c != nil && c.Timeout > 0 && c.Timeout != DefaultTimeout {
			return c.Timeout
		}
		return DefaultLongJobTimeout
	default:
		return c.timeout()
	}
}

// isDiffDiagnostics reports an impact call that runs the repository's checkers under
// `aira confine`, where the wait for admission can take minutes. covers: AIRA-423
func isDiffDiagnostics(req Request) bool {
	var params ImpactParams
	return req.Tool == ToolImpact && json.Unmarshal(req.Params, &params) == nil && params.Operation == "diff_diagnostics"
}

func (c *Client) dial(ctx context.Context, addr string) (net.Conn, error) {
	if c != nil && c.DialContext != nil {
		return c.DialContext(ctx, "unix", addr)
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", addr)
}

func nextRequestID() string {
	seq := requestSeq.Add(1)
	return fmt.Sprintf("req-%d-%d", os.Getpid(), seq)
}

// Call executes one NDJSON-RPC v1 request against `aira-intel`.
//
// Tri-state honesty: if `aira-intel` is missing, refused, or times out, Call
// returns a structured Response with OK=false, Status="unevaluated", and a
// stable code (U_INTEL_UNAVAILABLE or U_INTEL_TIMEOUT) — never a silent empty
// pass.
func (c *Client) Call(ctx context.Context, req Request) Response {
	start := c.now()
	elapsedMS := func() uint64 {
		d := c.now().Sub(start)
		if d < 0 {
			return 0
		}
		return uint64(d / time.Millisecond)
	}
	if req.ProtocolVersion == 0 {
		req.ProtocolVersion = ProtocolVersion
	}
	if strings.TrimSpace(req.RequestID) == "" {
		req.RequestID = nextRequestID()
	}
	if len(bytes.TrimSpace(req.Params)) == 0 {
		req.Params = json.RawMessage(`{}`)
	}

	callCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		callCtx, cancel = context.WithTimeout(ctx, c.timeoutFor(req))
		defer cancel()
	}

	sock := c.socketPath()
	conn, err := c.dial(callCtx, sock)
	if err != nil && c != nil && c.AutoStart && isConnectRefusedOrMissing(err) {
		starter := c.StartServer
		if starter == nil {
			starter = DefaultAutoStart
		}
		if startErr := starter(callCtx, sock); startErr == nil {
			conn, err = c.dial(callCtx, sock)
		} else {
			return Response{
				ProtocolVersion: ProtocolVersion,
				RequestID:       req.RequestID,
				OK:              false,
				Status:          StatusUnevaluated,
				Code:            CodeIntelUnavailable,
				Message:         fmt.Sprintf("aira-intel unavailable at %s (auto-start failed: %v); start it with `aira-intel serve --socket %s`", sock, startErr, sock),
				IndexState:      &IndexState{Status: IndexStatusMissing},
				ElapsedMS:       elapsedMS(),
			}
		}
	}
	if err != nil {
		if isTimeoutErr(callCtx, err) {
			return Response{
				ProtocolVersion: ProtocolVersion,
				RequestID:       req.RequestID,
				OK:              false,
				Status:          StatusUnevaluated,
				Code:            CodeIntelTimeout,
				Message:         fmt.Sprintf("aira-intel timed out connecting to %s: %v", sock, err),
				IndexState:      &IndexState{Status: IndexStatusMissing},
				ElapsedMS:       elapsedMS(),
			}
		}
		return Response{
			ProtocolVersion: ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              false,
			Status:          StatusUnevaluated,
			Code:            CodeIntelUnavailable,
			Message:         unavailableHint(sock, err),
			IndexState:      &IndexState{Status: IndexStatusMissing},
			ElapsedMS:       elapsedMS(),
		}
	}
	defer conn.Close()

	if deadline, ok := callCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	// Close conn early if context cancels while blocked in Read/Write.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-callCtx.Done():
			_ = conn.SetDeadline(time.Now())
		case <-done:
		}
	}()

	encoded, err := json.Marshal(req)
	if err != nil {
		return Response{
			ProtocolVersion: ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              false,
			Status:          StatusError,
			Code:            CodeIntelProtocol,
			Message:         fmt.Sprintf("marshal intel request: %v", err),
			IndexState:      &IndexState{Status: IndexStatusError},
			ElapsedMS:       elapsedMS(),
		}
	}
	encoded = append(encoded, '\n')
	if _, err := conn.Write(encoded); err != nil {
		if isTimeoutErr(callCtx, err) {
			return Response{
				ProtocolVersion: ProtocolVersion,
				RequestID:       req.RequestID,
				OK:              false,
				Status:          StatusUnevaluated,
				Code:            CodeIntelTimeout,
				Message:         fmt.Sprintf("aira-intel write timed out: %v", err),
				IndexState:      &IndexState{Status: IndexStatusMissing},
				ElapsedMS:       elapsedMS(),
			}
		}
		return Response{
			ProtocolVersion: ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              false,
			Status:          StatusUnevaluated,
			Code:            CodeIntelUnavailable,
			Message:         fmt.Sprintf("aira-intel write failed at %s: %v", sock, err),
			IndexState:      &IndexState{Status: IndexStatusMissing},
			ElapsedMS:       elapsedMS(),
		}
	}

	limited := io.LimitReader(conn, MaxResponseBytes+1)
	reader := bufio.NewReader(limited)
	line, readErr := reader.ReadBytes('\n')
	if readErr != nil && !(errors.Is(readErr, io.EOF) && len(bytes.TrimSpace(line)) > 0) {
		if isTimeoutErr(callCtx, readErr) {
			return Response{
				ProtocolVersion: ProtocolVersion,
				RequestID:       req.RequestID,
				OK:              false,
				Status:          StatusUnevaluated,
				Code:            CodeIntelTimeout,
				Message:         fmt.Sprintf("aira-intel read timed out: %v", readErr),
				IndexState:      &IndexState{Status: IndexStatusMissing},
				ElapsedMS:       elapsedMS(),
			}
		}
		return Response{
			ProtocolVersion: ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              false,
			Status:          StatusUnevaluated,
			Code:            CodeIntelUnavailable,
			Message:         fmt.Sprintf("aira-intel closed connection without a response: %v", readErr),
			IndexState:      &IndexState{Status: IndexStatusMissing},
			ElapsedMS:       elapsedMS(),
		}
	}
	if len(line) > MaxResponseBytes {
		return Response{
			ProtocolVersion: ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              false,
			Status:          StatusError,
			Code:            CodeIntelProtocol,
			Message:         fmt.Sprintf("aira-intel response exceeded %d-byte limit", MaxResponseBytes),
			IndexState:      &IndexState{Status: IndexStatusError},
			ElapsedMS:       elapsedMS(),
		}
	}

	var resp Response
	if err := json.Unmarshal(bytes.TrimSpace(line), &resp); err != nil {
		return Response{
			ProtocolVersion: ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              false,
			Status:          StatusError,
			Code:            CodeIntelProtocol,
			Message:         fmt.Sprintf("aira-intel returned invalid JSON: %v", err),
			IndexState:      &IndexState{Status: IndexStatusError},
			ElapsedMS:       elapsedMS(),
		}
	}
	if resp.ProtocolVersion != ProtocolVersion {
		return Response{
			ProtocolVersion: ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              false,
			Status:          StatusError,
			Code:            CodeIntelProtocol,
			Message:         fmt.Sprintf("aira-intel protocol version mismatch: got %d, want %d", resp.ProtocolVersion, ProtocolVersion),
			IndexState:      &IndexState{Status: IndexStatusError},
			ElapsedMS:       elapsedMS(),
		}
	}
	if resp.RequestID != "" && resp.RequestID != req.RequestID {
		return Response{
			ProtocolVersion: ProtocolVersion,
			RequestID:       req.RequestID,
			OK:              false,
			Status:          StatusError,
			Code:            CodeIntelProtocol,
			Message:         fmt.Sprintf("aira-intel request_id mismatch: got %q, want %q", resp.RequestID, req.RequestID),
			IndexState:      &IndexState{Status: IndexStatusError},
			ElapsedMS:       elapsedMS(),
		}
	}
	if resp.Status == "" {
		if resp.OK {
			resp.Status = StatusOK
		} else {
			resp.Status = StatusError
		}
	}
	if resp.ElapsedMS == 0 {
		resp.ElapsedMS = elapsedMS()
	}
	return resp
}

// CallTool marshals params and invokes Call for the given tool and scope.
func (c *Client) CallTool(ctx context.Context, scope RepoScope, tool string, params any, budgetTokens *uint32) Response {
	raw := json.RawMessage(`{}`)
	if params != nil {
		encoded, err := json.Marshal(params)
		if err != nil {
			return Response{
				ProtocolVersion: ProtocolVersion,
				RequestID:       nextRequestID(),
				OK:              false,
				Status:          StatusError,
				Code:            CodeIntelArgumentInvalid,
				Message:         fmt.Sprintf("encode %s params: %v", tool, err),
			}
		}
		raw = encoded
	}
	return c.Call(ctx, Request{
		ProtocolVersion: ProtocolVersion,
		RepoCommonDir:   scope.RepoCommonDir,
		WorktreeDir:     scope.WorktreeDir,
		Tool:            tool,
		Params:          raw,
		BudgetTokens:    budgetTokens,
	})
}

func (c *Client) Health(ctx context.Context, scope RepoScope) Response {
	return c.CallTool(ctx, scope, ToolHealth, nil, nil)
}

func (c *Client) Ping(ctx context.Context, scope RepoScope) Response {
	return c.CallTool(ctx, scope, ToolPing, nil, nil)
}

func isExplicitRelativeOrHomePath(p string) bool {
	return p == "~" ||
		strings.HasPrefix(p, "~/") ||
		strings.HasPrefix(p, "./") ||
		strings.HasPrefix(p, "../") ||
		p == "." ||
		p == ".." ||
		filepath.IsAbs(p)
}

// resolveRepoScopedPath resolves a file path parameter intended to refer to a
// file inside scope.WorktreeDir (`Docs.Path`, `Impact.Path`, or path-shaped
// `Inspect`/`Impact` targets):
//   - Explicit `./`, `../`, `~/`, or absolute paths resolve against the
//     caller's in-worktree base directory (`inWorktreeBase`).
//   - Bare relative paths from a subdirectory (`inWorktreeBase != WorktreeDir`)
//     prefer `<inWorktreeBase>/<raw>` when an existing regular file (not a
//     directory) lives there, and otherwise fall back to `<WorktreeDir>/<raw>`
//     so repo-root-relative paths (`docs/GUIDE.md`, `.aira/config`) continue to
//     work from any subdirectory.
func resolveRepoScopedPath(raw string, scope RepoScope) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%s: path must not be empty", CodeIntelArgumentInvalid)
	}
	inWT := scope.inWorktreeBase()
	wt := strings.TrimSpace(scope.WorktreeDir)
	if isExplicitRelativeOrHomePath(trimmed) {
		return CanonicalizePath(trimmed, inWT)
	}
	if inWT != "" && wt != "" && filepath.Clean(inWT) != filepath.Clean(wt) {
		if cand, err := CanonicalizePath(trimmed, inWT); err == nil {
			if info, statErr := os.Stat(cand); statErr == nil && !info.IsDir() {
				return cand, nil
			}
		}
		return CanonicalizePath(trimmed, wt)
	}
	return CanonicalizePath(trimmed, inWT)
}

func canonicalizeTargetIfPath(raw string, scope RepoScope) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n") {
		return trimmed
	}
	pathPart := trimmed
	symSuffix := ""
	if idx := strings.Index(trimmed, "::"); idx > 0 {
		left := trimmed[:idx]
		// Only treat `left::right` as `file_path::symbol` when `left` looks like a
		// file path (`/` or `.` or `~`), never a Rust module path (`crate::Type`).
		if strings.ContainsAny(left, "/\\.~") {
			pathPart = left
			symSuffix = trimmed[idx:]
		} else {
			return trimmed
		}
	}

	inWT := scope.inWorktreeBase()
	wt := strings.TrimSpace(scope.WorktreeDir)

	if isExplicitRelativeOrHomePath(pathPart) {
		if canon, err := CanonicalizePath(pathPart, inWT); err == nil {
			return canon + symSuffix
		}
		return trimmed
	}

	// Multi-segment path containing `/` or `\`: always canonicalize (collapsing
	// mid-path `..` and symlinks, and resolving subdir vs repo-root paths). If
	// pathPart is already an exact clean worktree-relative path with no `..` or
	// symlink indirection (`rel == pathPart`), keep it compact; otherwise send
	// the canonical absolute path so Rust sees the true resolved path.
	if strings.ContainsAny(pathPart, "/\\") {
		if canon, err := resolveRepoScopedPath(pathPart, scope); err == nil {
			if wt != "" {
				if rel, relErr := filepath.Rel(filepath.Clean(wt), canon); relErr == nil && filepath.ToSlash(rel) == filepath.ToSlash(pathPart) {
					return trimmed
				}
			}
			return canon + symSuffix
		}
		return trimmed
	}

	// Bare single-segment token (could be a local filename like `handler.go`, a
	// root symlink, or a symbol like `store` / `Foo.Bar`): only rewrite to a
	// canonical path when it resolves to an existing *non-directory* file whose
	// canonical worktree-relative path differs from `pathPart` (subdirectory
	// file or symlink), never when a same-named directory exists!
	if inWT != "" && wt != "" && filepath.Clean(inWT) != filepath.Clean(wt) {
		if canon, err := CanonicalizePath(pathPart, inWT); err == nil {
			if info, statErr := os.Stat(canon); statErr == nil && !info.IsDir() {
				return canon + symSuffix
			}
		}
	} else if wt != "" {
		if canon, err := CanonicalizePath(pathPart, wt); err == nil {
			if info, statErr := os.Stat(canon); statErr == nil && !info.IsDir() {
				if rel, relErr := filepath.Rel(filepath.Clean(wt), canon); relErr != nil || filepath.ToSlash(rel) != pathPart {
					return canon + symSuffix
				}
			}
		}
	}
	return trimmed
}

func (c *Client) Sync(ctx context.Context, scope RepoScope, params SyncParams) Response {
	tool := ToolSync
	if strings.TrimSpace(params.SCIPPath) != "" {
		tool = ToolIndex
		if canon, err := CanonicalizePath(params.SCIPPath, scope.hostPathBase()); err == nil {
			params.SCIPPath = canon
		}
	}
	return c.CallTool(ctx, scope, tool, params, nil)
}

func (c *Client) Index(ctx context.Context, scope RepoScope, params SyncParams) Response {
	if strings.TrimSpace(params.SCIPPath) != "" {
		if canon, err := CanonicalizePath(params.SCIPPath, scope.hostPathBase()); err == nil {
			params.SCIPPath = canon
		}
	}
	return c.CallTool(ctx, scope, ToolIndex, params, nil)
}

func (c *Client) Embed(ctx context.Context, scope RepoScope, params EmbedParams) Response {
	return c.CallTool(ctx, scope, ToolEmbed, params, nil)
}

func (c *Client) Metrics(ctx context.Context, scope RepoScope, params MetricsParams) Response {
	return c.CallTool(ctx, scope, ToolMetrics, params, nil)
}

func (c *Client) Doctor(ctx context.Context, scope RepoScope) Response {
	return c.CallTool(ctx, scope, ToolDoctor, DoctorParams{}, nil)
}

func (c *Client) Inspect(ctx context.Context, scope RepoScope, params InspectParams) Response {
	if params.Target != "" {
		params.Target = canonicalizeTargetIfPath(params.Target, scope)
	}
	if len(params.Targets) > 0 {
		out := make([]string, len(params.Targets))
		for i, t := range params.Targets {
			out[i] = canonicalizeTargetIfPath(t, scope)
		}
		params.Targets = out
	}
	return c.CallTool(ctx, scope, ToolInspect, params, params.BudgetTokens)
}

func (c *Client) Docs(ctx context.Context, scope RepoScope, params DocsParams) Response {
	if strings.TrimSpace(params.Path) != "" {
		if canon, err := resolveRepoScopedPath(params.Path, scope); err == nil {
			params.Path = canon
		}
	}
	return c.CallTool(ctx, scope, ToolDocs, params, params.BudgetTokens)
}

func (c *Client) Impact(ctx context.Context, scope RepoScope, params ImpactParams) Response {
	if strings.TrimSpace(params.Path) != "" {
		if canon, err := resolveRepoScopedPath(params.Path, scope); err == nil {
			params.Path = canon
		}
	}
	if len(params.Targets) > 0 {
		out := make([]string, len(params.Targets))
		for i, t := range params.Targets {
			out[i] = canonicalizeTargetIfPath(t, scope)
		}
		params.Targets = out
	}
	return c.CallTool(ctx, scope, ToolImpact, params, params.BudgetTokens)
}

func (c *Client) Diagnose(ctx context.Context, scope RepoScope, params DiagnoseParams) Response {
	if strings.TrimSpace(params.LogPath) != "" {
		if canon, err := CanonicalizePath(params.LogPath, scope.hostPathBase()); err == nil {
			params.LogPath = canon
		}
	}
	return c.CallTool(ctx, scope, ToolDiagnose, params, params.BudgetTokens)
}

func (c *Client) Scout(ctx context.Context, scope RepoScope, params ScoutParams) Response {
	return c.CallTool(ctx, scope, ToolScout, params, params.MaxTokens)
}

// FindIntelBinary searches for the `aira-intel` executable beside the current
// `aira` binary first, then on PATH.
func FindIntelBinary() (string, bool) {
	if exe, err := os.Executable(); err == nil && exe != "" {
		sibling := filepath.Join(filepath.Dir(exe), "aira-intel")
		if info, statErr := os.Stat(sibling); statErr == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return sibling, true
		}
	}
	if path, err := exec.LookPath("aira-intel"); err == nil && path != "" {
		return path, true
	}
	return "", false
}

// DefaultAutoStart launches `aira-intel serve --socket <socketPath>` detached
// and waits briefly for the Unix socket to accept connections.
func DefaultAutoStart(ctx context.Context, socketPath string) error {
	bin, ok := FindIntelBinary()
	if !ok {
		return errors.New("aira-intel binary not found beside aira or on PATH")
	}
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		return fmt.Errorf("create socket directory: %w", err)
	}
	devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer devnull.Close()
	cmd := exec.Command(bin, "serve", "--socket", socketPath)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, devnull, devnull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()

	deadline := time.Now().Add(autoStartWaitBudget)
	if ctxDeadline, has := ctx.Deadline(); has && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	backoff := 20 * time.Millisecond
	for {
		var d net.Dialer
		d.Timeout = 100 * time.Millisecond
		conn, dialErr := d.DialContext(ctx, "unix", socketPath)
		if dialErr == nil {
			_ = conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("aira-intel started (pid %d) but socket %s did not become ready", cmd.Process.Pid, socketPath)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 100*time.Millisecond {
			backoff *= 2
		}
	}
}

func isConnectRefusedOrMissing(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
}

func isTimeoutErr(ctx context.Context, err error) bool {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func unavailableHint(sock string, err error) string {
	if _, found := FindIntelBinary(); found {
		return fmt.Sprintf("aira-intel daemon is not running at %s (%v); start it with `aira-intel serve --socket %s`", sock, err, sock)
	}
	return fmt.Sprintf("aira-intel daemon is unavailable at %s (%v); install or build `aira-intel` and start `aira-intel serve --socket %s`", sock, err, sock)
}
