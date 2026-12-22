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
	// DefaultTimeout bounds a single RPC call when the caller's context has no
	// tighter deadline.
	DefaultTimeout = 15 * time.Second

	autoStartWaitBudget = 2 * time.Second
)

var requestSeq atomic.Uint64

// DefaultSocketPath resolves the `aira-intel` Unix domain socket path:
//  1. AIRA_INTEL_SOCKET env override (if non-empty)
//  2. $XDG_RUNTIME_DIR/aira/intel.sock (if XDG_RUNTIME_DIR is set)
//  3. $XDG_STATE_HOME/aira/intel.sock or ~/.local/state/aira/intel.sock
func DefaultSocketPath() string {
	if override := strings.TrimSpace(os.Getenv(EnvSocketPath)); override != "" {
		return override
	}
	if runtimeDir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); runtimeDir != "" {
		return filepath.Join(runtimeDir, "aira", "intel.sock")
	}
	if stateHome := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); stateHome != "" {
		return filepath.Join(stateHome, "aira", "intel.sock")
	}
	home, err := os.UserHomeDir()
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
}

// ResolveRepoScope resolves repo_common_dir and worktree_dir from:
//  1. explicit scopeDir (AIRA-82), if non-empty
//  2. targetPath's enclosing directory, if targetPath refers to an existing
//     filesystem path (file or dir)
//  3. the current working directory (".")
func ResolveRepoScope(ctx context.Context, scopeDir, targetPath string) (RepoScope, error) {
	dir := strings.TrimSpace(scopeDir)
	if dir != "" {
		info, err := os.Stat(dir)
		if err != nil {
			return RepoScope{}, fmt.Errorf("E_NOT_PROJECT: scope directory %q is unavailable: %v", dir, err)
		}
		if !info.IsDir() {
			return RepoScope{}, fmt.Errorf("E_NOT_PROJECT: scope directory %q is not a directory", dir)
		}
		return gitRepoScope(ctx, dir)
	}
	if candidate := enclosingDirIfExists(targetPath); candidate != "" {
		if scope, err := gitRepoScope(ctx, candidate); err == nil {
			return scope, nil
		}
	}
	return gitRepoScope(ctx, ".")
}

func enclosingDirIfExists(targetPath string) string {
	trimmed := strings.TrimSpace(targetPath)
	if trimmed == "" {
		return ""
	}
	info, err := os.Stat(trimmed)
	if err == nil {
		if info.IsDir() {
			return trimmed
		}
		return filepath.Dir(trimmed)
	}
	// If targetPath looks like a path inside an existing parent dir, try its parent.
	if strings.ContainsRune(trimmed, filepath.Separator) {
		parent := filepath.Dir(trimmed)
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
	absDir, err := filepath.Abs(dir)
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
	worktreeDir, err := filepath.Abs(lines[0])
	if err != nil {
		return RepoScope{}, err
	}
	commonDir := lines[1]
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(absDir, commonDir)
	}
	commonDir = filepath.Clean(commonDir)
	return RepoScope{
		RepoCommonDir: commonDir,
		WorktreeDir:   worktreeDir,
	}, nil
}

// Client speaks NDJSON-RPC v1 to `aira-intel` over a local Unix socket.
type Client struct {
	SocketPath  string
	Timeout     time.Duration
	AutoStart   bool
	StartServer func(ctx context.Context, socketPath string) error
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	Now         func() time.Time
}

// NewClient constructs a Client using DefaultSocketPath and DefaultTimeout.
func NewClient() *Client {
	return &Client{
		SocketPath: DefaultSocketPath(),
		Timeout:    DefaultTimeout,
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
		return strings.TrimSpace(c.SocketPath)
	}
	return DefaultSocketPath()
}

func (c *Client) timeout() time.Duration {
	if c != nil && c.Timeout > 0 {
		return c.Timeout
	}
	return DefaultTimeout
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
		callCtx, cancel = context.WithTimeout(ctx, c.timeout())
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

func (c *Client) Sync(ctx context.Context, scope RepoScope, params SyncParams) Response {
	tool := ToolSync
	if strings.TrimSpace(params.SCIPPath) != "" {
		tool = ToolIndex
	}
	return c.CallTool(ctx, scope, tool, params, nil)
}

func (c *Client) Index(ctx context.Context, scope RepoScope, params SyncParams) Response {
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
	return c.CallTool(ctx, scope, ToolInspect, params, params.BudgetTokens)
}

func (c *Client) Docs(ctx context.Context, scope RepoScope, params DocsParams) Response {
	return c.CallTool(ctx, scope, ToolDocs, params, params.BudgetTokens)
}

func (c *Client) Impact(ctx context.Context, scope RepoScope, params ImpactParams) Response {
	return c.CallTool(ctx, scope, ToolImpact, params, params.BudgetTokens)
}

func (c *Client) Diagnose(ctx context.Context, scope RepoScope, params DiagnoseParams) Response {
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
