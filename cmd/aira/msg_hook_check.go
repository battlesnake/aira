package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/runner"
)

const (
	hookCheckDefaultTimeout = 250 * time.Millisecond
	// An Antigravity payload carries the user's whole last prompt.
	hookCheckMaxStdinBytes = 1024 * 1024
)

// What one hook check came to. The daemon counts each per harness, so a hook that
// always gives up is visible (`aira install --status`, `aira daemon verb-use`).
const (
	hookOutcomeNudged     = "nudged"
	hookOutcomeNothingNew = "nothing-new"
	hookOutcomeWatcher    = "watcher-asked" // no notice, but a request to start a message watcher
	hookOutcomeSkipped    = "skipped"       // a turn end that a notice must not continue
	hookOutcomeSubagent   = "subagent"      // the board speaks to top-level sessions
	hookOutcomeFailed     = "failed"
)

type hookCheckStdin struct {
	// Event is the Claude Code and Codex hook event, and AgentID names the
	// subagent that it is about, if any.
	Event              string `json:"hook_event_name"`
	AgentID            string `json:"agent_id"`
	StopHookActive     bool   `json:"stop_hook_active"`
	ContinuationActive bool   `json:"continuationActive"`
	TerminationReason  string `json:"terminationReason"`
	SessionID          string `json:"session_id"`
	ConversationID     string `json:"conversationId"`
	// RootConversationID is the top-level Antigravity conversation: another one
	// than ConversationID in a subagent.
	RootConversationID string `json:"rootConversationId"`
	HookEventName      string `json:"hookEventName"`
	// InvocationNum counts the model calls of an Antigravity turn from 0.
	InvocationNum     int    `json:"invocationNum"`
	OpenCodeSessionID string `json:"sessionID"`
	// TurnStart is set by the OpenCode plugin before a prompt.
	TurnStart bool   `json:"turnStart"`
	CWD       string `json:"cwd"`
	// WorkspacePaths is every folder an Antigravity session has open.
	WorkspacePaths []string `json:"workspacePaths"`
}

type hookCheckDeps struct {
	getenv     func(string) string
	socketPath func() (string, error)
	statSocket func(string) error
	exchange   func(ctx context.Context, socket string, req daemon.RequestFrame) (daemon.ResponseFrame, error)
	discoverWT func(ctx context.Context, dir string) string
	stdinIsTTY func(io.Reader) bool
	count      func(harness, outcome string)
	// interactive reports whether the harness above this hook is a session at a
	// terminal.
	interactive func() bool
	// recheck is how often a waiter looks whether its session is still there.
	recheck time.Duration
}

func defaultHookCheckDeps() hookCheckDeps {
	return hookCheckDeps{
		getenv: os.Getenv,
		socketPath: func() (string, error) {
			paths, err := daemon.PathsFromEnv()
			if err != nil {
				return "", err
			}
			return paths.SocketPath, nil
		},
		statSocket: func(path string) error {
			_, err := os.Stat(path)
			return err
		},
		exchange:    daemon.Exchange,
		discoverWT:  discoverBoardWorktreeID,
		stdinIsTTY:  readerIsTerminal,
		count:       countHookCheck,
		interactive: harnessIsInteractive,
		recheck:     time.Minute,
	}
}

func readerIsTerminal(r io.Reader) bool {
	if r == nil {
		return true
	}
	if known, ok := r.(interface{ IsTerminal() bool }); ok {
		return known.IsTerminal()
	}
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

func runMsgHookCheck(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runMsgHookCheckWithDeps(ctx, argv, stdin, stdout, stderr, defaultHookCheckDeps())
}

func runMsgHookCheckWithDeps(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer, deps hookCheckDeps) int {
	if deps.getenv == nil {
		deps.getenv = os.Getenv
	}
	if deps.stdinIsTTY == nil {
		deps.stdinIsTTY = readerIsTerminal
	}
	if deps.interactive == nil {
		deps.interactive = harnessIsInteractive
	}
	if deps.count == nil {
		deps.count = func(string, string) {}
	}
	if deps.statSocket == nil {
		deps.statSocket = func(path string) error { _, err := os.Stat(path); return err }
	}
	if deps.exchange == nil {
		deps.exchange = daemon.Exchange
	}
	if deps.discoverWT == nil {
		deps.discoverWT = discoverBoardWorktreeID
	}
	if deps.socketPath == nil {
		deps.socketPath = func() (string, error) {
			paths, err := daemon.PathsFromEnv()
			if err != nil {
				return "", err
			}
			return paths.SocketPath, nil
		}
	}

	opts, err := parseHookCheckArgs(argv)
	debugLog := func(format string, args ...any) {
		if opts.debugStderr && stderr != nil {
			_, _ = fmt.Fprintf(stderr, "aira msg hook-check: "+format+"\n", args...)
		}
	}
	silent := func(outcome, format string, args ...any) int {
		if format != "" {
			debugLog(format, args...)
		}
		writeHookCheckEmpty(opts.harness, stdout)
		if outcome != "" {
			deps.count(opts.harness, outcome)
		}
		return 0
	}
	failOpen := func(format string, args ...any) int {
		return silent(hookOutcomeFailed, format, args...)
	}
	if err != nil {
		// Fail-open exit 0 on any hook invocation error; print stderr only when --debug-stderr.
		return failOpen("arg parse: %v", err)
	}

	// Start the end-to-end hook timeout immediately so slow stdin reads,
	// worktree discovery, and daemon polls are all strictly bounded.
	hookCtx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()

	if opts.due {
		if err := fetchDueWakes(hookCtx, stdin, stdout, deps); err != nil {
			debugLog("due wakes: %v", err)
		}
		return 0
	}

	// Read optional stdin JSON (bounded in size, and by hookCtx when not a tty).
	var payload hookCheckStdin
	var hasStdinPayload bool
	if stdin != nil && !deps.stdinIsTTY(stdin) {
		raw, readErr := readBoundedWithContext(hookCtx, stdin, hookCheckMaxStdinBytes+1)
		if readErr != nil {
			return failOpen("read stdin: %v", readErr)
		}
		if len(raw) > hookCheckMaxStdinBytes {
			return failOpen("stdin exceeds %d bytes", hookCheckMaxStdinBytes)
		}
		trimmed := strings.TrimSpace(string(raw))
		if trimmed != "" {
			if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
				return failOpen("parse stdin JSON: %v", err)
			}
			hasStdinPayload = true
		}
	}

	if opts.wait {
		return waitForClaudeWake(ctx, payload, opts.cwd, stderr, deps)
	}

	// Harness stdin guards (loop prevention).
	switch opts.harness {
	case "claude", "codex":
		if payload.StopHookActive {
			return silent(hookOutcomeSkipped, "skip: stop_hook_active=true")
		}
		if payload.AgentID != "" {
			return silent(hookOutcomeSubagent, "skip: subagent %q", payload.AgentID)
		}
	case "agy":
		if !hasStdinPayload {
			return failOpen("agy hook without a payload")
		}
		if due, outcome := agyCheckDue(payload); !due {
			return silent(outcome, "skip: agy guard (event=%q invocationNum=%d continuationActive=%v terminationReason=%q rootConversationId=%q)",
				payload.HookEventName, payload.InvocationNum, payload.ContinuationActive, payload.TerminationReason, payload.RootConversationID)
		}
	}

	// Fast fail-open: stat daemon socket first (<1 ms exit if daemon down; NEVER auto-spawn).
	sockPath, err := deps.socketPath()
	if err != nil || strings.TrimSpace(sockPath) == "" {
		return failOpen("resolve daemon socket: %v", err)
	}
	if err := deps.statSocket(sockPath); err != nil {
		return failOpen("daemon socket unavailable: %v", err)
	}

	// Unified identity resolution (never guesses @cwd-...). Defer git worktree
	// discovery until higher-priority explicit/env/stdin sources are exhausted.
	stdinSessionID := ""
	switch opts.harness {
	case "claude", "codex":
		stdinSessionID = payload.SessionID
	case "agy":
		stdinSessionID = payload.ConversationID
	case "opencode":
		stdinSessionID = payload.OpenCodeSessionID
	}
	agent, err := core.ResolveBoardIdentity(core.BoardIdentityInput{
		Explicit: opts.as,
		Env:      deps.getenv,
		Harness:  opts.harness,
		StdinID:  stdinSessionID,
	})
	cwdDir := strings.TrimSpace(payload.CWD)
	if cwdDir == "" {
		cwdDir = strings.TrimSpace(opts.cwd)
	}
	if cwdDir == "" {
		cwdDir = "."
	}
	if err != nil && domain.BoardErrorCode(err) == domain.CodeMsgAgentRequired {
		wtID := deps.discoverWT(hookCtx, cwdDir)
		agent, err = core.ResolveBoardIdentity(core.BoardIdentityInput{
			Explicit:   opts.as,
			Env:        deps.getenv,
			Harness:    opts.harness,
			StdinID:    stdinSessionID,
			WorktreeID: wtID,
		})
	}
	if err != nil {
		return failOpen("identity unresolved: %v", err)
	}

	in := domain.HookCheckInput{
		Agent: agent, Harness: opts.harness, SessionID: stdinSessionID,
		Workspaces: boardWorkspaces(append(payload.WorkspacePaths, cwdDir)...), Ended: opts.end,
		TurnEnd: payload.endsTurn(opts.harness), Watcher: opts.harness == "agy" && deps.interactive(),
	}
	req, err := core.BuildMsgHookCheckRequest(in)
	if err != nil {
		return failOpen("build request: %v", err)
	}
	frame, err := deps.exchange(hookCtx, sockPath, daemon.RequestFrame{Proto: daemon.ProtocolVersion, Request: req})
	if err != nil {
		return failOpen("daemon: %v", err)
	}
	resp := frame.CoreResponse()
	if !resp.OK {
		return failOpen("daemon: %s", resp.Error)
	}
	result, err := decodeResponseData[domain.HookCheckResult](resp)
	if err != nil {
		return failOpen("daemon reply: %v", err)
	}
	notice, outcome := result.Notice, hookOutcomeNudged
	switch {
	case opts.end:
		return silent("", "")
	case notice == "" && !result.Watcher:
		return silent(hookOutcomeNothingNew, "")
	case notice == "":
		notice, outcome = agyWatcherRequest(agent), hookOutcomeWatcher
	case opts.harness == "agy":
		notice += agySandboxHint
		if result.Watcher {
			notice += "\n" + agyWatcherRequest(agent)
		}
	}
	writeHookCheckNudge(opts.harness, in.TurnEnd, notice, stdout)
	deps.count(opts.harness, outcome)
	return 0
}

// fetchDueWakes passes an OpenCode plugin's tick to the daemon and prints the
// notices to give. Without an answer it prints nothing.
//
// covers: AIRA-435
func fetchDueWakes(ctx context.Context, stdin io.Reader, stdout io.Writer, deps hookCheckDeps) error {
	raw, err := readBoundedWithContext(ctx, stdin, hookCheckMaxStdinBytes)
	if err != nil {
		return err
	}
	var args map[string]any
	if err := json.Unmarshal(raw, &args); err != nil {
		return err
	}
	socket, err := deps.socketPath()
	if err != nil {
		return err
	}
	frame, err := deps.exchange(ctx, socket, daemon.RequestFrame{Proto: daemon.ProtocolVersion, Request: core.Request{Verb: core.VerbMsgWakeDue, Args: args}})
	if err != nil {
		return err
	}
	if !frame.OK {
		return errors.New(frame.Error)
	}
	_, err = stdout.Write(append(frame.Data, '\n'))
	return err
}

// claudeWakeExit makes Claude Code start a turn with the hook's stderr, when the
// hook is one that runs beside the session (asyncRewake).
const claudeWakeExit = 2

// waitForClaudeWake blocks beside a Claude Code session until the daemon wakes
// it. It is started again at each turn end, also one that a hook continued, and
// never holds up the turn. It does not start a daemon.
//
// covers: AIRA-435
func waitForClaudeWake(ctx context.Context, payload hookCheckStdin, cwd string, stderr io.Writer, deps hookCheckDeps) int {
	if !deps.interactive() {
		return 0
	}
	agent, err := core.ResolveBoardIdentity(core.BoardIdentityInput{Env: deps.getenv, Harness: "claude", StdinID: payload.SessionID})
	if err != nil || !runner.IsSessionName("claude", payload.SessionID, agent) {
		return 0
	}
	if payload.CWD != "" {
		cwd = payload.CWD
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// A Claude Code that was killed ends neither its waiter nor its session, and a
	// message would be handed to nobody.
	go func() {
		for ctx.Err() == nil {
			if defaultMsgWaitSleep(ctx, deps.recheck) && !deps.interactive() {
				stop()
			}
		}
	}()
	in := domain.PollInput{Agent: agent, Workspaces: boardWorkspaces(cwd)}
	result, _, _ := waitForBoard(ctx, in, 0, nil, msgWaitDeps{ensureDaemon: func(context.Context) error { return nil }})
	if result == nil || result.Notice == "" {
		return 0
	}
	_, _ = fmt.Fprintln(stderr, result.Notice)
	return claudeWakeExit
}

const (
	// promptSubmitted is the Claude Code and Codex hook event before a prompt goes
	// to the model.
	promptSubmitted = "UserPromptSubmit"
	// agyTurnStart is the Antigravity hook event before each model call.
	agyTurnStart = "PreInvocation"
	// Antigravity runs shell commands in a sandbox where ~/.local/state is
	// read-only, so the aira client cannot use its state directory there.
	agySandboxHint = " (run_command needs BypassSandbox: true)"
)

// endsTurn reports whether the harness makes a turn that has ended go on with what
// the hook prints. Otherwise it is added to a turn that starts anyway; "plain"
// only prints it.
//
// covers: AIRA-445
func (p hookCheckStdin) endsTurn(harness string) bool {
	switch harness {
	case "claude", "codex":
		return p.Event != promptSubmitted
	case "agy":
		return p.HookEventName != agyTurnStart
	case "opencode":
		return !p.TurnStart
	}
	return false
}

// agyWatcherRequest asks an Antigravity agent for the one thing that wakes its
// conversation: the end of a background command that it started itself.
//
// covers: AIRA-435
func agyWatcherRequest(agent string) string {
	return domain.BoardWatcherMissing + " Before you end your turn, start a watcher and leave it running: " +
		"run_command: aira msg wait --as " + agent + " (WaitMsBeforeAsync: 500, BypassSandbox: true)"
}

// agyCheckDue decides whether one Antigravity hook event is a board check, and
// what to count when it is not ("" for nothing: a model call in the middle of a
// turn is not a check). Turn ends are skipped by name, not accepted by name: a
// session parked in a tool such as swarm_wait ends with TERMINAL_CUSTOM_HOOK, and
// an end nobody foresaw must not silence the board.
//
// covers: AIRA-428
func agyCheckDue(p hookCheckStdin) (bool, string) {
	if p.HookEventName == agyTurnStart && p.InvocationNum != 0 {
		return false, ""
	}
	if p.RootConversationID != "" && p.RootConversationID != p.ConversationID {
		return false, hookOutcomeSubagent
	}
	if p.HookEventName == agyTurnStart {
		return true, ""
	}
	if p.ContinuationActive {
		return false, hookOutcomeSkipped
	}
	switch p.TerminationReason {
	case "", "ERROR", "USER_CANCELED", "MAX_INVOCATIONS", "MAX_FORCED_INVOCATIONS", "MAX_TOKEN_BUDGET_EXCEEDED":
		return false, hookOutcomeSkipped
	}
	return true, ""
}

func readBoundedWithContext(ctx context.Context, r io.Reader, limit int64) ([]byte, error) {
	type readResult struct {
		data []byte
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(r, limit))
		ch <- readResult{data: data, err: err}
	}()
	select {
	case res := <-ch:
		return res.data, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type hookCheckOpts struct {
	harness     string
	as          string
	cwd         string
	timeout     time.Duration
	debugStderr bool
	wait        bool // Claude Code: block until the session is woken
	end         bool // Claude Code: the session is over
	due         bool // OpenCode: print the notices due for the plugin's sessions
}

func parseHookCheckArgs(argv []string) (hookCheckOpts, error) {
	opts := hookCheckOpts{
		harness: "plain",
	}
	mode := ""
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		name, inline, hasInline := strings.Cut(arg, "=")
		nextVal := func() (string, error) {
			if hasInline {
				return inline, nil
			}
			if i+1 >= len(argv) {
				return "", fmt.Errorf("option %s requires a value", name)
			}
			i++
			return argv[i], nil
		}
		switch name {
		case "--harness":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			v = strings.ToLower(strings.TrimSpace(v))
			switch v {
			case "claude", "agy", "codex", "opencode", "plain":
				opts.harness = v
			default:
				return opts, fmt.Errorf("unsupported --harness %q", v)
			}
		case "--as":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.as = v
		case "--cwd":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.cwd = v
		case "--timeout":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			d, durErr := time.ParseDuration(strings.TrimSpace(v))
			if durErr != nil || d <= 0 {
				return opts, fmt.Errorf("invalid --timeout %q", v)
			}
			opts.timeout = d
		case "--wait", "--end", "--due":
			if hasInline || mode != "" {
				return opts, fmt.Errorf("option %s takes no value and stands without another mode", name)
			}
			mode = name
		case "--debug-stderr":
			if hasInline {
				b, bErr := strconv.ParseBool(strings.TrimSpace(inline))
				if bErr != nil {
					return opts, fmt.Errorf("invalid --debug-stderr %q", inline)
				}
				opts.debugStderr = b
			} else {
				opts.debugStderr = true
			}
		default:
			return opts, fmt.Errorf("unknown hook-check option %q", arg)
		}
	}
	opts.wait, opts.end, opts.due = mode == "--wait", mode == "--end", mode == "--due"
	if need := map[string]string{"--wait": "claude", "--end": "claude", "--due": "opencode"}[mode]; mode != "" && opts.harness != need {
		return opts, fmt.Errorf("option %s needs --harness %s", mode, need)
	}
	if opts.timeout == 0 {
		if opts.timeout = hookCheckDefaultTimeout; mode != "" {
			opts.timeout = 5 * time.Second // no turn waits for these
		}
	}
	return opts, nil
}

func writeHookCheckEmpty(harness string, stdout io.Writer) {
	if stdout == nil {
		return
	}
	if harness == "agy" {
		_, _ = io.WriteString(stdout, "{}")
	}
}

// writeHookCheckNudge prints the notice in the form that the harness takes at a
// turn's start or end. Codex refuses fields that it does not know.
func writeHookCheckNudge(harness string, turnEnd bool, nudge string, stdout io.Writer) {
	if stdout == nil {
		return
	}
	type decision struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	type added struct {
		HookEventName     string `json:"hookEventName"`
		AdditionalContext string `json:"additionalContext"`
	}
	type message struct {
		SystemMessage string `json:"systemMessage"`
	}
	type step struct {
		SystemMessage message `json:"systemMessage"`
	}
	var payload any
	switch {
	case harness == "opencode":
		payload = struct {
			Nudge string `json:"nudge"`
		}{nudge}
	case harness == "agy" && turnEnd:
		payload = decision{"continue", nudge}
	case harness == "agy":
		payload = struct {
			InjectSteps []step `json:"injectSteps"`
		}{[]step{{message{nudge}}}}
	case harness == "plain":
		_, _ = fmt.Fprintln(stdout, nudge)
		return
	case turnEnd:
		payload = decision{"block", nudge}
	default:
		payload = struct {
			HookSpecificOutput added `json:"hookSpecificOutput"`
		}{added{promptSubmitted, nudge}}
	}
	raw, _ := core.MarshalNoEscape(payload)
	_, _ = stdout.Write(append(raw, '\n'))
}
