package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"aira/internal/app"
	"aira/internal/buildid"
	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/entry"
	"aira/internal/gitcontext"
	"aira/internal/runner"
	"aira/internal/store"

	"golang.org/x/sys/unix"
)

// Dispatcher is the one request seam shared by the CLI and MCP faces.
type Dispatcher interface {
	Dispatch(context.Context, daemon.WorktreeScope, core.Request) core.Response
}

type daemonDispatcher struct {
	stdin               io.Reader
	stdout              io.Writer
	diagnostics         io.Writer
	jsonOutput          bool
	outputCap           int64
	paths               daemon.Paths
	startWait           time.Duration
	lockWait            time.Duration
	exchange            func(context.Context, string, daemon.RequestFrame) (daemon.ResponseFrame, error)
	storeOpExchange     func(context.Context, string, daemon.StoreOpFrame) (daemon.ResponseFrame, error)
	spawn               func() (<-chan childResult, error) // injectable fork fallback
	systemctlRun        daemon.SystemctlRun
	readFile            func(string) ([]byte, error)
	getenv              func(string) string
	resolveConfineSlice func(string) (string, string, error)
	listConfines        func(context.Context, string, []runner.ConfineRegistryEntry) (runner.ConfineListResult, error)
	killConfine         func(context.Context, string, string, string, bool, []runner.ConfineRegistryEntry) (runner.ConfineKillResult, error)
	// AIRA-196 seams. Nil in production.
	readConfineLog func(context.Context, string, runner.ConfineLogRequest) (*runner.ConfineLogChunk, error)
	confineInput   func(context.Context, string, runner.ConfineInputRequest) (*runner.ConfineInputResult, error)
	// stdinCarriesJobInput says this dispatcher's stdin is a HUMAN/PIPE stream
	// that `confine-input` may forward into a job. It is false by default and
	// set only by the CLI path, because the MCP face hands this same field its
	// JSON-RPC PROTOCOL stream -- forwarding that into a confined job would feed
	// the job the transport and desynchronise the session.
	stdinCarriesJobInput bool
}

type childResult struct {
	err    error
	stderr string
}

func newDaemonDispatcher(stdin io.Reader, stdout, diagnostics io.Writer, jsonOutput bool) (*daemonDispatcher, error) {
	paths, err := daemon.PathsFromEnv()
	if err != nil {
		return nil, err
	}
	return &daemonDispatcher{
		stdin: stdin, stdout: stdout, diagnostics: diagnostics, jsonOutput: jsonOutput,
		paths: paths, startWait: 5 * time.Second, lockWait: 2 * time.Second,
	}, nil
}

func (d *daemonDispatcher) doExchange(ctx context.Context, frame daemon.RequestFrame) (daemon.ResponseFrame, error) {
	if d.exchange != nil {
		return d.exchange(ctx, d.paths.SocketPath, frame)
	}
	return daemon.Exchange(ctx, d.paths.SocketPath, frame)
}

func (d *daemonDispatcher) doStoreOpExchange(ctx context.Context, frame daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
	if d.storeOpExchange != nil {
		return d.storeOpExchange(ctx, d.paths.SocketPath, frame)
	}
	return daemon.ExchangeStoreOp(ctx, d.paths.SocketPath, frame)
}

func (d *daemonDispatcher) spawnDaemon() (<-chan childResult, error) {
	if service, managed := daemon.ManagedServiceForState(d.paths, daemon.DefaultServiceUnit, d.systemctl(), d.reader()); managed {
		if service.SocketPath != d.paths.SocketPath {
			// The enabled service owns this state.db and serves it where this
			// client cannot reach. A daemon forked here would win the state lock,
			// the service would lose it and be restarted every 2 s, and every
			// correctly configured client would be refused: refuse instead
			// (AIRA-289). The state lock only ever fences a RUNNING daemon.
			return nil, fmt.Errorf("aira-daemon.service serves this state at %s, which this process (looking at %s, XDG_RUNTIME_DIR %s) cannot reach; "+
				"start the service or run with its XDG_RUNTIME_DIR (a gate command that calls aira needs it in env_allow)",
				service.SocketPath, d.paths.SocketPath, d.runtimeDirForMessage())
		}
		done := make(chan childResult, 1)
		_, err := d.systemctl()([]string{"systemctl", "--user", "start", daemon.DefaultServiceUnit})
		if err != nil {
			done <- childResult{err: err}
		}
		return done, nil
	}
	if d.spawn != nil {
		return d.spawn()
	}
	child := exec.Command("/proc/self/exe", "daemon")
	var childStderr bytes.Buffer
	child.Stdout = io.Discard
	child.Stderr = &childStderr
	if err := child.Start(); err != nil {
		return nil, err
	}
	done := make(chan childResult, 1)
	go func() { done <- childResult{err: child.Wait(), stderr: childStderr.String()} }()
	return done, nil
}

func (d *daemonDispatcher) systemctl() daemon.SystemctlRun {
	if d.systemctlRun != nil {
		return d.systemctlRun
	}
	return daemon.RunSystemctl
}

func (d *daemonDispatcher) reader() func(string) ([]byte, error) {
	if d.readFile != nil {
		return d.readFile
	}
	return os.ReadFile
}

func (d *daemonDispatcher) environment() func(string) string {
	if d.getenv != nil {
		return d.getenv
	}
	return os.Getenv
}

func (d *daemonDispatcher) Dispatch(ctx context.Context, scope daemon.WorktreeScope, request core.Request) core.Response {
	canonical, route := core.ClassifyRequest(request)
	request.Verb = canonical
	// covers: AIRA-395, AIRA-403 — refuse unsupported schema-2 verbs/args before
	// any state directory creation, prepareClientProject, or daemon exchange.
	if scope.EntryStore {
		if message, refused := entry.Guard(canonical, request.Args, scope.EntryStoreDir); refused {
			return core.Response{
				Code:  entry.CodeUnsupported,
				Error: entry.CodeUnsupported + ": " + message,
				Exit:  codes.ExitForCode(entry.CodeUnsupported),
			}
		}
	}
	// AIRA-201. confine-budget belongs here with its two siblings. It is
	// RouteClient like the rest of the confine family, and every confine-management
	// caller hands this method an EMPTY WorktreeScope because these verbs resolve
	// no project by design -- so omitting it did not select some slower path, it
	// fell through to the client arm, which opened a project store with that empty
	// scope and refused `E_CONFIG_INVALID: scope options are incomplete` on every
	// invocation in every directory. Both shipped spellings (`confine --budget`
	// and `confine-budget`) converge here, so the verb was wholly unreachable and
	// the daemon's own handler at internal/daemon/server.go:785 was dead code.
	if canonical == "confine-list" || canonical == "confine-kill" || canonical == "confine-front" || canonical == "confine-resize" || canonical == "confine-budget" || canonical == "confine-stats" || canonical == "confine-dump" || canonical == "confine-session-tier" || canonical == "confine-sessions" || canonical == "confine-trends" {
		if canonical == "confine-budget" || canonical == "confine-dump" {
			return d.dispatchConfineHistory(ctx, request)
		}
		return d.dispatchConfineManagementOnce(ctx, request)
	}
	// AIRA-202. `version` asks the daemon what IT is, so it must reach the daemon
	// without resolving a project -- the same shape as the confine family above,
	// and for the same reason. Routing it as an ordinary verb reproduces AIRA-201
	// exactly: the client arm opens a project store with the empty scope every
	// caller passes and refuses `E_CONFIG_INVALID: scope options are incomplete`,
	// which was observed here before this arm existed.
	if canonical == "version" {
		return d.dispatchVersion(ctx, request)
	}
	// AIRA-196. Answered entirely in THIS process, with no daemon exchange at
	// all. confine-log reads the durable record store plus one captured file --
	// the same store `confine --status` reads, and for the same AIRA-22 reason: a
	// survivability verb must not depend on the component most likely to have
	// been restarted during the long pause it exists to survive. confine-input
	// dials the job's own supervisor, so the daemon is not on that path either.
	if canonical == "confine-log" {
		return d.dispatchConfineLog(ctx, request)
	}
	if canonical == "confine-input" {
		return d.dispatchConfineInput(ctx, request)
	}
	if canonical == "eject" {
		frame := daemon.RequestFrame{Proto: daemon.ProtocolVersion, Scope: daemon.WorktreeScope{}, Request: request}
		response, err := d.exchangeWithReplacement(ctx, func(ctx context.Context) (daemon.ResponseFrame, error) {
			return d.exchangeOrStart(ctx, frame)
		})
		if err != nil {
			return transportErrorResponse(err)
		}
		return response.CoreResponse()
	}
	stampRantCaller(&request)
	stampGitContext(scope, &request)
	if route == core.RouteClient {
		return d.dispatchClient(ctx, scope, request)
	}
	prepareRoutedRequest(&request)
	frame := daemon.RequestFrame{Proto: daemon.ProtocolVersion, Scope: scope, Request: request}
	response, err := d.exchangeWithReplacement(ctx, func(ctx context.Context) (daemon.ResponseFrame, error) {
		return d.exchangeOrStart(ctx, frame)
	})
	if err != nil {
		return transportErrorResponse(err)
	}
	return response.CoreResponse()
}

func (d *daemonDispatcher) dispatchConfineManagementOnce(ctx context.Context, request core.Request) core.Response {
	owner, _ := request.Args["owner"].(string)
	if err := runner.ValidateConfineOwner(owner); err != nil {
		return confineClientError(fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: owner: %w", err))
	}
	if request.Verb == "confine-stats" {
		if _, err := runner.ParseConfineStatsFilter(
			stringRequestArg(request.Args, "repo"),
			boolRequestArg(request.Args, "all"),
			stringRequestArg(request.Args, "session"),
			stringRequestArg(request.Args, "command"),
			stringRequestArg(request.Args, "ticket"),
			stringRequestArg(request.Args, "since"),
			stringRequestArg(request.Args, "by"),
			stringRequestArg(request.Args, "limit"),
			owner,
			time.Now().UTC(),
		); err != nil {
			return confineClientError(err)
		}
	}
	frame := daemon.RequestFrame{Proto: daemon.ProtocolVersion, Scope: daemon.WorktreeScope{}, Request: request}
	response, err := d.doExchange(ctx, frame)
	if err == nil {
		if request.Verb == "confine-front" || request.Verb == "confine-resize" || request.Verb == "confine-session-tier" || request.Verb == "confine-sessions" || request.Verb == "confine-trends" || request.Verb == "confine-stats" {
			return withOldDaemonManagementHint(request.Verb, response.CoreResponse())
		}
		return response.CoreResponse()
	}
	if daemon.IsRequestOutcomeUnknown(err) || !daemon.IsRequestNotSent(err) && store.ErrorCode(err) != daemon.CodeUnavailable {
		return transportErrorResponse(err)
	}
	if request.Verb == "confine-stats" {
		return core.Response{OK: true, Code: "UNEVALUATED", Exit: 3, Data: runner.ConfineStatsResult{
			Verdict: "unevaluated",
			Reason:  "the daemon is unreachable, and it is the only holder of the confine_runs ledger",
		}}
	}
	if request.Verb == "confine-sessions" {
		return core.Response{OK: true, Code: "UNEVALUATED", Exit: 3, Data: runner.ConfineSessionsResult{
			Verdict:  "unevaluated",
			Reason:   "the daemon is unreachable, and it is the only reader of the run history",
			Sessions: []runner.ConfineSession{},
		}}
	}
	if request.Verb == "confine-trends" {
		return core.Response{OK: true, Code: "UNEVALUATED", Exit: 3, Data: runner.ConfineTrendsResult{
			Verdict: "unevaluated", Reason: "the daemon is unreachable, and it is the only reader of the history"}}
	}
	// AIRA-201. confine-budget has no daemon-down fallback and must not acquire
	// one by omission: the fallbacks below enumerate the cgroup directory, which
	// carries no peak-RSS history at all, and the budget report is a comparison
	// against exactly that history. Answering from cgroupfs could only fabricate.
	//
	// This branch is placed BEFORE the ci-shim block because the answer does not
	// depend on the mode -- the daemon owns the history in both -- and, more
	// importantly, because everything past this point that is not confine-list
	// falls through to KillConfine. Without this return, routing a read-only
	// report into the management arm would turn it into a kill attempt carrying
	// an empty selector.
	if request.Verb == "confine-budget" {
		return core.Response{OK: true, Code: "UNEVALUATED", Exit: 3, Data: runner.ConfineBudgetResult{
			Verdict: "unevaluated",
			Reason: "the daemon is unreachable, and it is the only holder of the peak-RSS history a budget is compared against; " +
				"no budget can be established from the cgroup directory alone",
			Subjects: []runner.ConfineBudgetRow{},
		}}
	}
	// AIRA (admission-counter rebuild) S18. confine-dump has no daemon-down
	// fallback either, and for the identical reason confine-budget above has
	// none, plus the same fall-through-to-KillConfine hazard this must be
	// placed before: the dump reads the daemon's own peak-history table AND
	// its live admission-queue registry, neither of which exists outside the
	// daemon process.
	if request.Verb == "confine-dump" {
		return core.Response{OK: true, Code: "UNEVALUATED", Exit: 3, Data: runner.ConfineDumpResult{
			Verdict: "unevaluated",
			Reason: "the daemon is unreachable, and it is the only holder of both the peak-RSS history and the live admission " +
				"queues this dump reads; nothing here can be established from the cgroup directory alone",
		}}
	}
	// Default-deny: only confine-list and confine-kill have a daemon-down
	// fallback. Everything past this point that is not confine-list falls through
	// to KillConfine, so any other management verb is refused HERE, before the
	// ci-shim and slice-resolution steps, never silently turned into a kill.
	// AIRA-309 found confine-front heading there: without this return an
	// operator's "push this job to the front" would KILL that job whenever the
	// daemon was unreachable. The queue a push reorders exists only inside the
	// daemon, so with the daemon down there is nothing to push; the transport
	// error says so. AIRA-312's confine-resize is refused here by the same rule:
	// the ledger it edits exists only inside the daemon.
	if request.Verb != "confine-list" && request.Verb != "confine-kill" {
		return transportErrorResponse(err)
	}
	// AIRA-121. The daemon-down fallback below enumerates the REAL slice cgroup
	// directory. In ci-shim mode there is no such directory and no cgroup record
	// of anything, and the daemon's granted-waiter registry is the ONLY place a
	// job is known -- so with the daemon unreachable there is nothing that can be
	// established here.
	//
	// Reporting an empty list would be a fabrication: shim jobs launched while the
	// daemon was down run with admission=unevaluated and are genuinely invisible
	// to this process. So both verbs answer UNEVALUATED / refuse, and say why.
	if runner.ResolveConfineMode() == runner.ConfineModeShim {
		if request.Verb == "confine-list" {
			return core.Response{OK: true, Code: "UNEVALUATED", Exit: 3, Data: runner.ConfineListResult{
				Verdict: "unevaluated",
				Reason: "ci-shim: the daemon is unreachable, and ci-shim mode has no cgroup directory to enumerate jobs from; " +
					"start it with `aira install --ci=shim --stage=start`",
				Scopes: []runner.ConfineRecord{},
			}}
		}
		return confineClientError(fmt.Errorf(
			"%s: ci-shim mode has no cgroup.kill backstop and the daemon is unreachable, so no job can be identified or killed; signal the confine supervisor's pid directly",
			runner.CodeConfineKillUnconfirmed))
	}
	slice, _ := request.Args["slice"].(string)
	resolve := d.resolveConfineSlice
	if resolve == nil {
		resolve = runner.ResolveConfineManagementSlice
	}
	_, path, resolveErr := resolve(slice)
	if resolveErr != nil {
		return confineClientError(resolveErr)
	}
	registry := []runner.ConfineRegistryEntry{}
	if request.Verb == "confine-list" {
		list := d.listConfines
		if list == nil {
			list = runner.ListConfines
		}
		result, listErr := list(ctx, path, registry)
		if listErr != nil {
			return confineClientError(listErr)
		}
		if result.Verdict == "unevaluated" {
			return core.Response{OK: true, Code: "UNEVALUATED", Data: result, Exit: 3}
		}
		// AIRA-191/AIRA-192. This is the DAEMON-DOWN listing: a pure cgroupfs scan
		// with no admission ledger behind it, so no scope's reserve can be
		// established here at all. Naming that absence explicitly — rather than
		// leaving the field silently unset — is what keeps every consumer on the
		// same rule and stops one of them reaching for the cap instead. It is also
		// the only honest answer: with the daemon unreachable nobody knows what is
		// charged to whom.
		runner.ApplyConfineScopeReserves(result.Scopes, nil)
		runner.ApplyConfineScopeCPU(result.Scopes, nil)
		runner.ApplyConfineScopeVRAM(result.Scopes, nil)
		for i := range result.Scopes { // the daemon's cache names a job's repository
			result.Scopes[i].UnevaluatedFields = append(result.Scopes[i].UnevaluatedFields, "repo")
		}
		return core.Response{OK: true, Code: "OK", Data: result}
	}
	selector, _ := request.Args["selector"].(string)
	steal, _ := request.Args["steal"].(bool)
	kill := d.killConfine
	if kill == nil {
		kill = runner.KillConfine
	}
	result, killErr := kill(ctx, path, selector, owner, steal, registry)
	if killErr != nil {
		return confineClientError(killErr)
	}
	return core.Response{OK: true, Code: "OK", Data: result}
}

// dispatchConfineLog answers `aira confine-log` (AIRA-196) with NO daemon
// exchange: see Dispatch's comment. The observation cap is the face's own
// (mcpOutputCap for MCP, unbounded for the CLI), which is also what stops a
// --follow from parking an MCP request for the life of the job.
func (d *daemonDispatcher) dispatchConfineLog(ctx context.Context, request core.Request) core.Response {
	owner, _ := request.Args["owner"].(string)
	if err := runner.ValidateConfineOwner(owner); err != nil {
		return confineClientError(fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: owner: %w", err))
	}
	from, fromErr := nonNegativeRequestInt(request.Args, "from")
	if fromErr != nil {
		return confineClientError(fromErr)
	}
	tail, tailErr := nonNegativeRequestInt(request.Args, "tail")
	if tailErr != nil {
		return confineClientError(tailErr)
	}
	read := d.readConfineLog
	if read == nil {
		read = runner.ReadConfineLog
	}
	chunk, readErr := read(ctx, d.paths.ConfineDetachDir, runner.ConfineLogRequest{
		Selector: stringRequestArg(request.Args, "selector"),
		Owner:    owner,
		Stream:   stringRequestArg(request.Args, "stream"),
		From:     from,
		Tail:     tail,
		Full:     boolRequestArg(request.Args, "full"),
		Follow:   boolRequestArg(request.Args, "follow"),
		Grep:     stringRequestArg(request.Args, "grep"),
		MaxBytes: d.outputCap,
	})
	if readErr != nil {
		return confineClientError(readErr)
	}
	return core.Response{OK: true, Code: "OK", Data: chunk}
}

// dispatchConfineInput answers `aira confine-input` (AIRA-196).
//
// A refusal still carries what was ACCEPTED. A partial delivery is the one
// outcome an operator must not have to guess at, so the byte count travels with
// the error rather than being discarded with it -- exactly as `run-input`'s own
// handler does.
func (d *daemonDispatcher) dispatchConfineInput(ctx context.Context, request core.Request) core.Response {
	owner, _ := request.Args["owner"].(string)
	if err := runner.ValidateConfineOwner(owner); err != nil {
		return confineClientError(fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: owner: %w", err))
	}
	selector := stringRequestArg(request.Args, "selector")
	inputRequest := runner.ConfineInputRequest{
		Selector: selector,
		Owner:    owner,
		Close:    boolRequestArg(request.Args, "close"),
		Steal:    boolRequestArg(request.Args, "steal"),
	}
	if encoded, present := request.Args["data"]; present {
		text, _ := encoded.(string)
		if text != "" {
			data, decodeErr := decodeRunInputPayload(text)
			if decodeErr != nil {
				return confineClientError(decodeErr)
			}
			inputRequest.Reader = bytes.NewReader(data)
		}
	} else if d.stdinCarriesJobInput {
		// ONLY the CLI face's stdin is a job-input source. This dispatcher's stdin
		// is also the MCP face's JSON-RPC PROTOCOL stream, and streaming that into
		// a confined job's stdin would feed it the transport and desynchronise the
		// session -- so an MCP caller that names no `data` gets the refusal below
		// rather than a silent, catastrophic read of the wrong pipe.
		inputRequest.Reader = d.stdin
	}
	if inputRequest.Reader == nil && !inputRequest.Close {
		return confineClientError(errors.New(
			"E_CONFINE_ARGUMENT_INVALID: confine-input requires bytes to send or --close (over MCP, pass base64 `data`; on the CLI, pipe them in)"))
	}
	inject := d.confineInput
	if inject == nil {
		inject = runner.ConfineInput
	}
	result, inputErr := inject(ctx, d.paths.ConfineDetachDir, inputRequest)
	if inputErr != nil {
		response := confineClientError(inputErr)
		// Before the selector resolves there is no scope id, and echoing the
		// SELECTOR into that field would be a fabrication -- a name is not a scope
		// id. It stays empty; the error text carries the selector.
		accepted, closed, scopeID := int64(0), false, ""
		if result != nil {
			accepted, closed, scopeID = result.Accepted, result.Closed, result.ScopeID
		}
		response.Data = map[string]any{"scope_id": scopeID, "accepted": accepted, "closed": closed}
		return response
	}
	return core.Response{OK: true, Code: "OK", Data: result}
}

// decodeRunInputPayload decodes an MCP `data` argument for either input verb.
// The size is checked on BOTH the encoded and decoded forms so an oversized
// payload is refused before it is materialised.
func decodeRunInputPayload(encoded string) ([]byte, error) {
	if len(encoded) > base64.StdEncoding.EncodedLen(runner.MaxRunInputFrameBytes) {
		return nil, errors.New("E_CONFINE_ARGUMENT_INVALID: confine-input data exceeds the maximum frame size")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, errors.New("E_CONFINE_ARGUMENT_INVALID: confine-input data must be valid base64")
	}
	if len(data) > runner.MaxRunInputFrameBytes {
		return nil, errors.New("E_CONFINE_ARGUMENT_INVALID: confine-input data exceeds the maximum frame size")
	}
	return data, nil
}

func boolRequestArg(args map[string]any, name string) bool {
	value, _ := args[name].(bool)
	return value
}

// nonNegativeRequestInt reads a --from/--tail argument. The CLI carries them as
// strings and MCP may carry a JSON number, so both are accepted; anything else,
// and anything negative, is an argument error rather than a silent zero (which
// would quietly read from the start of a file the caller meant to page).
func nonNegativeRequestInt(args map[string]any, name string) (int64, error) {
	switch value := args[name].(type) {
	case nil:
		return 0, nil
	case string:
		if strings.TrimSpace(value) == "" {
			return 0, nil
		}
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil || parsed < 0 {
			return 0, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --%s must be a non-negative integer", name)
		}
		return parsed, nil
	case float64:
		if value < 0 || value != float64(int64(value)) {
			return 0, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --%s must be a non-negative integer", name)
		}
		return int64(value), nil
	case int64:
		if value < 0 {
			return 0, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --%s must be a non-negative integer", name)
		}
		return value, nil
	case int:
		if value < 0 {
			return 0, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --%s must be a non-negative integer", name)
		}
		return int64(value), nil
	default:
		return 0, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --%s must be a non-negative integer", name)
	}
}

func confineClientError(err error) core.Response {
	code := store.ErrorCode(err)
	return core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}
}

// TUILeaseToken snapshots the caller worktree's local bearer token without
// adding it to the daemon's lease-list wire response. The paired generation
// comes from that response; a race can only produce a mismatched pair, which
// the daemon rejects, never authority over a newer lease.
func (d *daemonDispatcher) TUILeaseToken(scope daemon.WorktreeScope, ticketID string) (string, error) {
	path := filepath.Join(d.paths.LeaseStateDir, scope.WorktreeID, "leases", scope.ProjectID, scope.WorktreeID, ticketID+".token")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// DispatchPalette preserves transport evidence that the ordinary Dispatcher
// response intentionally flattens for legacy faces. The TUI uses it to avoid
// reporting a possibly committed mutation as rejected.
func (d *daemonDispatcher) DispatchPalette(ctx context.Context, scope daemon.WorktreeScope, request core.Request) paletteDispatchAttempt {
	canonical, route := core.ClassifyRequest(request)
	request.Verb = canonical
	// covers: AIRA-395, AIRA-403 — refuse unsupported schema-2 verbs/args before
	// any state directory creation or daemon exchange, preserving pre-send evidence.
	if scope.EntryStore {
		if message, refused := entry.Guard(canonical, request.Args, scope.EntryStoreDir); refused {
			errText := entry.CodeUnsupported + ": " + message
			return paletteDispatchAttempt{
				Response: core.Response{
					Code:  entry.CodeUnsupported,
					Error: errText,
					Exit:  codes.ExitForCode(entry.CodeUnsupported),
				},
				Err:  errors.New(errText),
				Send: paletteSendNotSent,
			}
		}
	}
	if canonical == "confine-front" || canonical == "confine-resize" || canonical == "confine-kill" || canonical == "confine-session-tier" {
		// AIRA-309 / AIRA-402. `aira top`'s `f` (topFrontDispatch), `e`
		// (topResizeDispatch), `t` (topTierDispatch) and AIRA-271's confirmed
		// KK (topKillConfirm) are the top row actions that are client-routed:
		// both verbs are project-less confine management and go through the same
		// management exchange as the CLI's `confine --front` / `--resize`
		// (dispatchConfineManagementOnce), never through a project store. The
		// verbs are named exactly, so no other client-routed verb is admitted by
		// this arm. Neither has a daemon-down fallback (the queue and the ledger
		// exist only in the daemon; the CLI's daemon-down kill fallback, a local
		// cgroup.kill, is deliberately not reached from here: the TUI says the
		// request was not sent), so it is one exchange, classified exactly like
		// the routed path below: a transport failure keeps its send evidence, and
		// only a daemon-answered error code is a rejection.
		owner, _ := request.Args["owner"].(string)
		if err := runner.ValidateConfineOwner(owner); err != nil {
			return paletteDispatchAttempt{Err: fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: owner: %w", err), Send: paletteSendNotSent}
		}
		frame := daemon.RequestFrame{Proto: daemon.ProtocolVersion, Scope: daemon.WorktreeScope{}, Request: request}
		attempt := paletteAttemptFrom(d.doExchange(ctx, frame))
		// confine-kill predates every daemon this client can talk to, so the
		// old-daemon hint (which names --front or --resize) is not for it.
		if attempt.Err == nil && canonical != "confine-kill" {
			attempt.Response = withOldDaemonManagementHint(canonical, attempt.Response)
		}
		return attempt
	}
	if route != core.RouteDaemon {
		// The palette is a routed-only, read-only-store face: it must NEVER execute
		// a client-routed verb locally (Sol build-review P0). A client route here can
		// only come from a stale entry/adapter/parser regression; reject it as a
		// provable pre-send failure so nothing is applied and no client handler or
		// store is touched.
		return paletteDispatchAttempt{
			Err:  fmt.Errorf("%s: %s is not daemon-routed and cannot run from the palette", "E_SELECTOR_INVALID", canonical),
			Send: paletteSendNotSent,
		}
	}
	stampRantCaller(&request)
	stampGitContext(scope, &request)
	prepareRoutedRequest(&request)
	frame := daemon.RequestFrame{Proto: daemon.ProtocolVersion, Scope: scope, Request: request}
	return paletteAttemptFrom(d.exchangeWithReplacement(ctx, func(ctx context.Context) (daemon.ResponseFrame, error) {
		return d.exchangeOrStart(ctx, frame)
	}))
}

// paletteAttemptFrom classifies one palette exchange: a transport failure
// keeps whatever send evidence it carries, and a reply is checked for shape.
func paletteAttemptFrom(response daemon.ResponseFrame, err error) paletteDispatchAttempt {
	if err != nil {
		send := paletteSendUnprovable
		if daemon.IsRequestNotSent(err) {
			send = paletteSendNotSent
		} else if daemon.IsRequestOutcomeUnknown(err) {
			send = paletteSendMayHaveBeenSent
		}
		return paletteDispatchAttempt{Err: err, Send: send}
	}
	malformed := response.OK && (response.Code != "OK" || len(response.Data) > 0 && !json.Valid(response.Data)) ||
		!response.OK && (response.Code == "" || response.Code == "OK")
	return paletteDispatchAttempt{Response: response.CoreResponse(), Send: paletteSendMayHaveBeenSent, Malformed: malformed}
}

func (d *daemonDispatcher) dispatchClient(ctx context.Context, scope daemon.WorktreeScope, request core.Request) core.Response {
	// Both dispatch shapes need the same prologue: ensure the daemon knows this
	// scope, rebuild the project, and prove it did not move underneath the scope
	// already resolved. Only the store handed to dispatchCarved differs — a
	// carved request gets the guard, everything else gets a read-only store
	// fronted by the daemon write relay.
	built, failure := d.prepareClientProject(ctx, scope)
	if failure != nil {
		return *failure
	}
	project := *built
	if core.StoreFreeCarved(request.Verb, request.Args) {
		return d.dispatchCarved(ctx, request, core.StoreGuard(), project)
	}
	readOnly, err := store.OpenReadOnly(filepath.Join(project.StateDir, "state.db"), scope.StoreOptions())
	if err != nil {
		code := store.ErrorCode(err)
		return core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}
	}
	defer readOnly.Close()
	relay := newWriteRelayStore(readOnly, scope, func(ctx context.Context, frame daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
		return d.exchangeWithReplacement(ctx, func(ctx context.Context) (daemon.ResponseFrame, error) {
			return d.exchangeOrStartStoreOp(ctx, frame)
		})
	})
	return d.dispatchCarved(ctx, request, relay, project)
}

// prepareClientProject runs the ensure-scope exchange and rebuilds the project
// for a client-side dispatch. On any failure it returns a ready-to-return
// response, so callers do not repeat the error mapping.
func (d *daemonDispatcher) prepareClientProject(ctx context.Context, scope daemon.WorktreeScope) (*app.Project, *core.Response) {
	fail := func(err error) *core.Response {
		code := store.ErrorCode(err)
		return &core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}
	}
	frame := daemon.StoreOpFrame{Proto: daemon.ProtocolVersion, Scope: scope, Op: "ensure-scope"}
	response, err := d.exchangeWithReplacement(ctx, func(ctx context.Context) (daemon.ResponseFrame, error) {
		return d.exchangeOrStartStoreOp(ctx, frame)
	})
	if err != nil {
		transport := transportErrorResponse(err)
		return nil, &transport
	}
	if !response.OK {
		refused := response.CoreResponse()
		return nil, &refused
	}
	project, err := app.Discover(ctx, scope.Root)
	if err != nil {
		return nil, fail(err)
	}
	if err := validateProjectSnapshot(project, scope, d.paths); err != nil {
		return nil, fail(err)
	}
	project, err = app.BuildWithoutStore(project, d.diagnostics)
	if err != nil {
		return nil, fail(err)
	}
	return &project, nil
}

func validateProjectSnapshot(project app.Project, scope daemon.WorktreeScope, paths daemon.Paths) error {
	discovered, err := daemon.ScopeFromProject(project, paths)
	if err != nil {
		return err
	}
	for _, pair := range [][2]string{
		{discovered.Root, scope.Root},
		{discovered.CommonDir, scope.CommonDir},
		{discovered.GitDir, scope.GitDir},
	} {
		left, leftErr := canonicalProjectPath(pair[0])
		right, rightErr := canonicalProjectPath(pair[1])
		if leftErr != nil || rightErr != nil || left != right {
			return errors.New(daemon.CodeProjectInvalid + ": project paths changed after scope discovery")
		}
	}
	if discovered.ProjectID != scope.ProjectID || discovered.WorktreeID != scope.WorktreeID {
		return errors.New(daemon.CodeProjectInvalid + ": project identity changed after scope discovery")
	}
	if discovered.ConfigDigest != scope.ConfigDigest {
		return errors.New(daemon.CodeProjectInvalid + ": project configuration changed after scope discovery")
	}
	return nil
}

func canonicalProjectPath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(absolute)
}

func (d *daemonDispatcher) dispatchCarved(ctx context.Context, request core.Request, s core.Store, project app.Project) core.Response {
	face := core.FaceOutput{Stdout: d.stdout, Stderr: d.diagnostics, Live: request.Verb == "git" && !d.jsonOutput}
	dispatcher := core.NewWithFace(s, d.stdin, face)
	// AIRA-176 adds the integration ref alongside the other project-config values
	// injected here; core never reads .aira/config itself.
	return dispatcher.WithGitOps(project.GitOps).
		WithIntegrationRef(project.Config.Git.IntegrationRef).Do(ctx, request)
}

func (d *daemonDispatcher) exchangeWithReplacement(ctx context.Context, exchange func(context.Context) (daemon.ResponseFrame, error)) (daemon.ResponseFrame, error) {
	response, err := exchange(ctx)
	if err != nil {
		return daemon.ResponseFrame{}, err
	}
	if response.Proto != 0 && response.Proto != daemon.ProtocolVersion && response.Code != daemon.CodeProtocol {
		return daemon.ResponseFrame{}, fmt.Errorf("%s: unexpected daemon protocol %d", daemon.CodeProtocol, response.Proto)
	}
	if response.Code != daemon.CodeProtocol || response.Proto == 0 || response.Proto == daemon.ProtocolVersion {
		return response, nil
	}
	if daemon.ProtocolVersion <= response.Proto {
		// AIRA-227. The daemon is NEWER than this process, so this process is the stale
		// part (a long-lived `aira mcp` server keeps the binary it started with). Say so
		// and name the remedy; the code, exit and Proto stay as the daemon sent them.
		response.Error += staleClientProtocolHint()
		return response, nil
	}
	if err := d.replaceOlderDaemon(ctx); err != nil {
		return daemon.ResponseFrame{}, err
	}
	retry, err := exchange(ctx)
	if err != nil {
		return daemon.ResponseFrame{}, err
	}
	return retry, nil
}

// staleClientProtocolHint is appended to a newer daemon's E_DAEMON_PROTOCOL: it
// names this process, its binary, its build and its protocol, and the remedy.
func staleClientProtocolHint() string {
	executable, err := os.Executable()
	if err != nil {
		executable = "unevaluated"
	}
	return fmt.Sprintf("; this aira process (pid %d, %s, build %s) speaks protocol %d, older than the daemon: "+
		"it is running an older aira than the daemon. Restart this process (an `aira mcp` server keeps the binary it "+
		"started with until it is restarted), or put the installed aira first on PATH; `aira version` compares the two.",
		os.Getpid(), executable, buildid.Current().String(), daemon.ProtocolVersion)
}

func prepareRoutedRequest(request *core.Request) {
	if request == nil || request.Args == nil {
		return
	}
	// []byte inside an interface marshals as base64. Routed payloads are textual
	// protocols, so preserve their actual bytes as a JSON string instead.
	if raw, ok := request.Args["raw"].([]byte); ok {
		request.Args["raw"] = string(raw)
	}
}

// withOldDaemonManagementHint (AIRA-309, extended to confine-resize by AIRA-312
// and to confine-session-tier by AIRA-381)
// explains a confine-front or confine-resize refusal whose code is outside the
// verb's own vocabulary. The protocol version did not change, so a daemon that
// predates the verb accepts the frame and answers with an unrelated code (an
// empty-scope project lookup's, most likely), which on its own reads as nonsense
// for "push this job to the front" or "lower this job's reserve". The daemon's
// code and words are kept; only the likely cause is appended. Every code the
// verbs themselves can produce (E_CONFINE_*, U_CONFINE_*, E_SELECTOR_AMBIGUOUS)
// passes through untouched.
func withOldDaemonManagementHint(verb string, response core.Response) core.Response {
	if response.OK || strings.HasPrefix(response.Code, "E_CONFINE_") || strings.HasPrefix(response.Code, "U_CONFINE_") || response.Code == "E_SELECTOR_AMBIGUOUS" {
		return response
	}
	command := "aira confine --front"
	switch verb {
	case "confine-resize":
		command = "aira confine --resize"
	case "confine-session-tier":
		command = "aira confine-session-tier"
	case "confine-sessions":
		command = "aira confine --sessions"
	case "confine-trends":
		command = "aira confine --trends"
	case daemon.VerbUseRead:
		command = "aira daemon verb-use"
	}
	response.Error += " (the running aira daemon may predate `" + command + "`; restart it with `systemctl --user restart aira-daemon.service`)"
	return response
}

func transportErrorResponse(err error) core.Response {
	code := store.ErrorCode(err)
	if code == "E_INTERNAL" {
		code = daemon.CodeUnavailable
	}
	return core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}
}

func (d *daemonDispatcher) exchangeOrStart(ctx context.Context, frame daemon.RequestFrame) (daemon.ResponseFrame, error) {
	return d.exchangeOrStartUsing(ctx, func(ctx context.Context) (daemon.ResponseFrame, error) {
		return d.doExchange(ctx, frame)
	})
}

func (d *daemonDispatcher) exchangeOrStartStoreOp(ctx context.Context, frame daemon.StoreOpFrame) (daemon.ResponseFrame, error) {
	return d.exchangeOrStartUsing(ctx, func(ctx context.Context) (daemon.ResponseFrame, error) {
		return d.doStoreOpExchange(ctx, frame)
	})
}

func (d *daemonDispatcher) exchangeOrStartUsing(ctx context.Context, exchange func(context.Context) (daemon.ResponseFrame, error)) (daemon.ResponseFrame, error) {
	response, err := exchange(ctx)
	if err == nil {
		return response, nil
	}
	if daemon.IsRequestOutcomeUnknown(err) {
		return daemon.ResponseFrame{}, err
	}
	requestNotSent := daemon.IsRequestNotSent(err)
	markNotSent := func(err error) error {
		if requestNotSent {
			return &daemon.RequestNotSentError{Err: err}
		}
		return err
	}
	if store.ErrorCode(err) != daemon.CodeUnavailable {
		return daemon.ResponseFrame{}, err
	}
	deadline := time.Now().Add(d.startWait)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	if err := os.MkdirAll(d.paths.RuntimeDir, 0o700); err != nil {
		return daemon.ResponseFrame{}, markNotSent(fmt.Errorf("%s: %w", daemon.CodeUnavailable, err))
	}
	// The daemon lock lives beside state.db (AIRA-289), whose directory a fresh
	// machine may not have yet.
	if err := os.MkdirAll(filepath.Dir(d.paths.LockPath), 0o700); err != nil {
		return daemon.ResponseFrame{}, markNotSent(fmt.Errorf("%s: %w", daemon.CodeUnavailable, err))
	}
	// One loop interleaves two ways to succeed: (a) connect to a daemon a racing
	// client already started, or (b) win the startup lock and start one ourselves.
	// A client that cannot win the lock — because a bound daemon (or another
	// starter) holds it — keeps polling the socket; it never fails on lock
	// contention, only on the overall deadline (Sol r2 #3, generalised to the lock).
	var childDone <-chan childResult
	var childErr error
	childStderr := ""
	spawned := false // spawn at most once; a child exit must not re-trigger a fork.
	for {
		// Honour cancellation BEFORE any mutation (remove stale socket / spawn), so
		// an already-cancelled request never unlinks or launches a daemon.
		if ctx.Err() != nil {
			return daemon.ResponseFrame{}, markNotSent(fmt.Errorf("%s: %w", daemon.CodeTimeout, ctx.Err()))
		}
		if response, err := exchange(ctx); err == nil {
			return response, nil
		} else if daemon.IsRequestOutcomeUnknown(err) {
			return daemon.ResponseFrame{}, err
		} else if !daemon.IsRequestNotSent(err) {
			requestNotSent = false
		}
		if !spawned {
			if lock, ok := d.tryStartupLock(); ok {
				// We own the lock. Re-check for a socket a prior starter just bound,
				// clear a stale one, then release BEFORE forking (never fork holding
				// the lock — the child must acquire it to bind).
				if response, err := exchange(ctx); err == nil {
					releaseStartupLock(lock)
					return response, nil
				} else if daemon.IsRequestOutcomeUnknown(err) {
					releaseStartupLock(lock)
					return daemon.ResponseFrame{}, err
				} else if !daemon.IsRequestNotSent(err) {
					requestNotSent = false
				}
				if removeErr := os.Remove(d.paths.SocketPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
					releaseStartupLock(lock)
					return daemon.ResponseFrame{}, markNotSent(fmt.Errorf("%s: remove stale socket: %w", daemon.CodeUnavailable, removeErr))
				}
				releaseStartupLock(lock)
				started, spawnErr := d.spawnDaemon()
				if spawnErr != nil {
					return daemon.ResponseFrame{}, markNotSent(fmt.Errorf("%s: start daemon: %w", daemon.CodeUnavailable, spawnErr))
				}
				childDone = started
				spawned = true
			}
			// Lock held by another starter / a bound daemon → keep polling the socket.
		} else if childDone != nil {
			// Our spawned child exiting 0 is the normal losing-child outcome in the
			// race; non-zero is retained as diagnostics. Neither ends polling nor
			// re-spawns (spawned stays true).
			select {
			case exited := <-childDone:
				if exited.err != nil {
					childErr = exited.err
					childStderr = exited.stderr
				}
				childDone = nil
			default:
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			err := fmt.Errorf("%s: %w", daemon.CodeTimeout, ctx.Err())
			if requestNotSent {
				err = &daemon.RequestNotSentError{Err: err}
			}
			return daemon.ResponseFrame{}, err
		case <-time.After(20 * time.Millisecond):
		}
	}
	if childErr != nil {
		detail := childErr.Error()
		if strings.TrimSpace(childStderr) != "" {
			detail += ": " + strings.TrimSpace(childStderr)
		}
		err := fmt.Errorf("%s: daemon did not accept before deadline: %s", daemon.CodeTimeout, detail)
		if requestNotSent {
			err = &daemon.RequestNotSentError{Err: err}
		}
		return daemon.ResponseFrame{}, err
	}
	err = errors.New(daemon.CodeTimeout + ": daemon did not accept before deadline")
	if !spawned {
		// This client never won the lock, so someone else holds it: say who, and
		// whether that holder listens where this client looked.
		err = d.lockHolderError(err)
	}
	if requestNotSent {
		err = &daemon.RequestNotSentError{Err: err}
	}
	return daemon.ResponseFrame{}, err
}

// lockHolderError words the start-wait failure of a client that never won the
// daemon lock (AIRA-289). The lock is per state directory, so its holder serves
// this state's database; the daemon records the socket it serves in the lock
// file. A holder whose recorded socket is not this client's is a daemon the
// client can never reach from here (a different XDG_RUNTIME_DIR): that is
// E_DAEMON_UNAVAILABLE and it names both sockets. Anything else, a holder that
// listens where this client looked but has not bound yet (a restart, a slow
// database open) or one that recorded nothing, stays the plain timeout with the
// holder's PID added. Only this client's own socket is dialled, never the recorded path.
func (d *daemonDispatcher) lockHolderError(timeout error) error {
	// A FILE at the client's socket path is not a daemon: a stray killed
	// uncleanly leaves its socket file behind, under the state directory when
	// XDG_RUNTIME_DIR is unset, across reboots. Only a socket that answers
	// (Ready) means this client can reach something.
	status := daemon.Status(d.paths)
	if status.Ready || !status.Running || status.Lock.PID <= 0 {
		return timeout
	}
	holder := status.Lock.Socket
	if holder != "" && holder != d.paths.SocketPath {
		return mismatchedRuntimeError(d.paths, status.Lock.PID, holder, d.runtimeDirForMessage())
	}
	return fmt.Errorf("%w; the daemon lock is held by pid %d, which has not bound %s yet", timeout, status.Lock.PID, d.paths.SocketPath)
}

// mismatchedRuntimeError is the one wording for "this state's daemon listens
// somewhere this process cannot reach" (AIRA-289).
func mismatchedRuntimeError(paths daemon.Paths, pid int, holderSocket, runtimeDir string) error {
	return fmt.Errorf("%s: no daemon is listening at %s; this state's daemon (pid %d) listens at %s, so this process's "+
		"XDG_RUNTIME_DIR (%s) differs from the daemon's; run with the daemon's XDG_RUNTIME_DIR "+
		"(a gate command that calls aira needs it in env_allow)",
		daemon.CodeUnavailable, paths.SocketPath, pid, holderSocket, runtimeDir)
}

// unreachableDaemonError reports, dialling only this process's own socket, that
// this process's daemon socket can never be served: this state's running daemon (or
// its enabled aira-daemon.service) is bound to a different socket, because this
// process's XDG_RUNTIME_DIR differs from the daemon's; or no daemon answers or holds
// this state's lock while the enabled service serves a different state, because
// this process's XDG_STATE_HOME or HOME differs from the service's (AIRA-335). It
// returns nil whenever it cannot establish that, so a daemon that is merely
// starting or restarting stays a wait. `aira confine` admission dials the socket itself and reconnects
// without a deadline, so without this check such a launch is held forever
// (AIRA-289b).
func unreachableDaemonError(paths daemon.Paths, systemctl daemon.SystemctlRun, readFile func(string) ([]byte, error), getenv func(string) string) error {
	// Fast path: dial only this process's own socket before inspecting lock
	// files or systemd. A socket that answers is reachable, avoiding the
	// redundant daemon.Status lock/flock/boot_id probe on healthy confine launches.
	if conn, err := net.DialTimeout("unix", paths.SocketPath, 100*time.Millisecond); err == nil {
		_ = conn.Close()
		return nil
	}
	status := daemon.Status(paths)
	if status.Ready {
		return nil
	}
	runtimeDir := "unset"
	if value := strings.TrimSpace(getenv("XDG_RUNTIME_DIR")); value != "" {
		runtimeDir = value
	}
	if status.Running && status.Lock.PID > 0 && status.Lock.Socket != "" && status.Lock.Socket != paths.SocketPath {
		return mismatchedRuntimeError(paths, status.Lock.PID, status.Lock.Socket, runtimeDir)
	}
	service, managed := daemon.ManagedServicePaths(daemon.DefaultServiceUnit, systemctl, readFile)
	if !managed {
		return nil
	}
	if service.StateID == paths.StateID {
		if service.SocketPath != paths.SocketPath {
			return fmt.Errorf("%s: no daemon is listening at %s; aira-daemon.service serves this state at %s, so this process's "+
				"XDG_RUNTIME_DIR (%s) differs from the daemon's; run with the daemon's XDG_RUNTIME_DIR "+
				"(a gate command that calls aira needs it in env_allow)",
				daemon.CodeUnavailable, paths.SocketPath, service.SocketPath, runtimeDir)
		}
		// The service serves this very socket. If no daemon holds the lock, kick
		// systemd best-effort so a stopped/failed unit comes back up instead of
		// leaving confine waiting indefinitely (RANT-186).
		if !status.Running {
			run := systemctl
			if run == nil {
				run = daemon.RunSystemctl
			}
			_, _ = run([]string{"systemctl", "--user", "start", daemon.DefaultServiceUnit})
		}
		return nil
	}
	// AIRA-335. No daemon answers for this state and none is established as running for it
	// (its lock is not held with a live, same-boot record), while the
	// installed service serves ANOTHER state: this process's XDG_STATE_HOME (or the
	// HOME it defaults from) points away from the installed aira, so no daemon will
	// ever serve this socket. An override with a reachable daemon never gets here
	// (Ready returned above), and one whose daemon holds the lock is Running.
	if !status.Running {
		envOrUnset := func(name string) string {
			if value := strings.TrimSpace(getenv(name)); value != "" {
				return value
			}
			return "unset"
		}
		return fmt.Errorf("%s: no daemon serves this process's state %s (socket %s); aira-daemon.service serves the state %s, "+
			"so this process's XDG_STATE_HOME (%s) or HOME (%s) points away from the installed aira; run aira with the daemon's "+
			"XDG_STATE_HOME and HOME, and set an override the job needs inside it (aira confine -- env XDG_STATE_HOME=... <cmd>)",
			daemon.CodeUnavailable, paths.StateHome, paths.SocketPath, service.StateHome, envOrUnset("XDG_STATE_HOME"), envOrUnset("HOME"))
	}
	return nil
}

// runtimeDirForMessage is this process's XDG_RUNTIME_DIR for an error message:
// the value, or the word "unset".
func (d *daemonDispatcher) runtimeDirForMessage() string {
	if value := strings.TrimSpace(d.environment()("XDG_RUNTIME_DIR")); value != "" {
		return value
	}
	return "unset"
}

// tryStartupLock makes a single non-blocking attempt to take the shared daemon
// lock. A holder means another client is starting the daemon or a daemon is bound;
// either way the caller keeps polling the socket rather than blocking on the lock.
func (d *daemonDispatcher) tryStartupLock() (*os.File, bool) {
	file, err := os.OpenFile(d.paths.LockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, false
	}
	return file, true
}

func releaseStartupLock(file *os.File) {
	if file == nil {
		return
	}
	_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
	_ = file.Close()
}

// replaceOlderDaemon stops a daemon whose protocol is older than this client's,
// so the next exchange can start a current one.
//
// It never issues `systemctl --user restart aira-daemon.service` (AIRA-83). That
// daemon is shared by every session on the machine: an implicit restart taken
// automatically, on any verb, with no prompt and no ownership check kills
// in-flight work belonging to agents who never ran anything — the same
// blast-radius class as `systemctl --user stop aira.slice`. A client newer than
// an identity-matched managed daemon refuses and names the remedy instead,
// leaving the shared, machine-wide action to the human or the deploying
// coordinator. The `daemon.Stop` branch below is a different case: that daemon is
// this client's own ad-hoc one.
//
// KNOWN, ACCEPTED GAP (recorded on AIRA-83, not silently held): the branch is
// chosen by ServiceIdentityMatches, which reports plain false both for "this is
// not the managed service" and for "the probe could not be evaluated" (a
// transient `systemctl is-enabled`/`show`/`show-environment` failure, an
// unreadable unit file — daemon.ManagedServicePaths). In the unevaluable
// case this falls through to `daemon.Stop`, and the managed unit's Restart=always
// then brings the shared daemon back — a bounce, not the deliberate restart
// deleted here, but still collateral. It is left as-is deliberately: refusing
// whenever the unit is merely `is-enabled` would break the legitimate case this
// branch exists for (a developer's own daemon on a divergent XDG_STATE_HOME while
// the real service is enabled), and a positive "is the running PID inside the
// unit's cgroup" proof is new machinery this mechanical fix does not add.
func (d *daemonDispatcher) replaceOlderDaemon(ctx context.Context) error {
	if daemon.ServiceIdentityMatches(d.paths, daemon.DefaultServiceUnit, d.systemctl(), d.reader()) {
		// The remedy names BOTH steps on purpose. `aira install` publishes this
		// binary but restarts the unit only when the unit's own content changed
		// (internal/install/install.go:670-675) — and swapping the ExecStart
		// binary underneath an unchanged unit does not change it. So a reinstall
		// alone leaves the old daemon running and this refusal repeating.
		return errors.New("installed aira-daemon.service binary is older than this client — re-run 'aira install' to publish this binary, then load it with an explicit, coordinated 'systemctl --user restart aira-daemon.service' (shared: it interrupts every session's daemon work)")
	}
	if err := daemon.Stop(d.paths); err != nil {
		return err
	}
	deadline := time.Now().Add(d.startWait)
	for time.Now().Before(deadline) {
		status := daemon.Status(d.paths)
		if !status.Running && !status.Ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", daemon.CodeTimeout, ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	return errors.New(daemon.CodeTimeout + ": older daemon did not stop")
}

// inProcessDispatcher is injected by tests. It is a substrate, never a
// production fallback for daemon transport failures.
type inProcessDispatcher struct {
	stdin       io.Reader
	stdout      io.Writer
	diagnostics io.Writer
	jsonOutput  bool
}

func (d *inProcessDispatcher) Dispatch(ctx context.Context, scope daemon.WorktreeScope, request core.Request) core.Response {
	stampRantCaller(&request)
	stampGitContext(scope, &request)
	if core.CanonicalVerb(request.Verb) == "init" {
		result, err := app.Init(ctx, scope.Root, request.Args)
		if err != nil {
			code := store.ErrorCode(err)
			return core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}
		}
		return core.Response{OK: true, Code: "OK", Data: result}
	}
	// This test-only substrate has no daemon transport to relay through. Keep its
	// private in-process store so parity tests can compare against production;
	// no production fallback reaches this dispatcher.
	s, project, err := app.OpenWithDiagnostics(ctx, scope.Root, d.diagnostics)
	if err != nil {
		code := store.ErrorCode(err)
		return core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}
	}
	defer s.Close()
	canonical := core.CanonicalVerb(request.Verb)
	face := core.FaceOutput{Stdout: d.stdout, Stderr: d.diagnostics, Live: canonical == "git" && !d.jsonOutput}
	dispatcher := core.NewWithFace(s, d.stdin, face)
	// AIRA-176 adds the integration ref alongside the other project-config values
	// injected here; core never reads .aira/config itself.
	return dispatcher.WithGitOps(project.GitOps).
		WithIntegrationRef(project.Config.Git.IntegrationRef).Do(ctx, request)
}

func stampRantCaller(request *core.Request) {
	if request == nil || core.CanonicalVerb(request.Verb) != "rant" {
		return
	}
	if request.Actor == "" {
		request.Actor = os.Getenv("AIRA_ACTOR")
	}
	if request.Session == "" {
		request.Session = os.Getenv("AIRA_SESSION")
	}
	if request.Model == "" {
		request.Model = os.Getenv("AIRA_MODEL")
	}
}

func stampGitContext(scope daemon.WorktreeScope, request *core.Request) {
	if request == nil || request.GitContext != nil || !core.RequiresGitContext(*request) {
		return
	}
	repoRoot := scope.Root
	if filepath.Base(filepath.Clean(scope.CommonDir)) == ".git" {
		repoRoot = filepath.Dir(filepath.Clean(scope.CommonDir))
	}
	resolved := gitcontext.NewResolver().Resolve(gitcontext.Options{
		RepoRoot: repoRoot, WorktreePath: scope.Root, CommonDir: scope.CommonDir,
		GitDir: scope.GitDir, WorktreeID: scope.WorktreeID,
	})
	request.GitContext = &resolved
}

func scopeForCWD(ctx context.Context, cwd string, paths daemon.Paths) (daemon.WorktreeScope, error) {
	project, err := app.Discover(ctx, cwd)
	if err != nil {
		return daemon.WorktreeScope{}, err
	}
	return daemon.ScopeFromProject(project, paths)
}

// dispatchVersion asks the daemon for its own build identity (AIRA-202).
//
// It deliberately does NOT start a daemon that is not already running. The
// question is "what is running right now"; spawning one to answer it would
// change the thing being measured, and the honest answer when nothing is
// running is that there is no daemon identity to report.
func (d *daemonDispatcher) dispatchVersion(ctx context.Context, request core.Request) core.Response {
	frame := daemon.RequestFrame{Proto: daemon.ProtocolVersion, Scope: daemon.WorktreeScope{}, Request: request}
	response, err := d.doExchange(ctx, frame)
	if err != nil {
		return transportErrorResponse(err)
	}
	return response.CoreResponse()
}
