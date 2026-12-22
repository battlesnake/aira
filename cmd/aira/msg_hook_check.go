package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
)

const (
	hookCheckDefaultLimit     = 5
	hookCheckMaxLimit         = 20
	hookCheckPollPageLimit    = 20
	hookCheckMaxFollowUpPages = 5
	hookCheckDefaultTimeout   = 250 * time.Millisecond
	hookCheckMaxStdinBytes    = 64 * 1024
	hookCheckMaxNudgeBytes    = 1024
)

type hookCheckStdin struct {
	StopHookActive     bool   `json:"stop_hook_active"`
	ContinuationActive bool   `json:"continuationActive"`
	TerminationReason  string `json:"terminationReason"`
	SessionID          string `json:"session_id"`
	ConversationID     string `json:"conversationId"`
	OpenCodeSessionID  string `json:"sessionID"`
	CWD                string `json:"cwd"`
}

type hookWatermarkRecord struct {
	Agent         string `json:"agent"`
	LastNudgedSeq int64  `json:"last_nudged_seq"`
	NudgedAt      string `json:"nudged_at"`
}

type hookCheckDeps struct {
	getenv     func(string) string
	socketPath func() (string, error)
	statSocket func(string) error
	exchange   func(ctx context.Context, socket string, req daemon.RequestFrame) (daemon.ResponseFrame, error)
	discoverWT func(ctx context.Context, dir string) string
	now        func() time.Time
	stdinIsTTY func(io.Reader) bool
}

type hookCheckEvent struct {
	seq     int64
	summary string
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
		exchange:   daemon.Exchange,
		discoverWT: discoverBoardWorktreeID,
		now:        time.Now,
		stdinIsTTY: readerIsTerminal,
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
	if deps.now == nil {
		deps.now = time.Now
	}
	if deps.stdinIsTTY == nil {
		deps.stdinIsTTY = readerIsTerminal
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
	failOpen := func(format string, args ...any) int {
		if format != "" {
			debugLog(format, args...)
		}
		writeHookCheckEmpty(opts.harness, stdout)
		return 0
	}
	if err != nil {
		// Fail-open exit 0 on any hook invocation error; print stderr only when --debug-stderr.
		return failOpen("arg parse: %v", err)
	}

	// Start the end-to-end hook timeout immediately so slow stdin reads,
	// worktree discovery, and daemon polls are all strictly bounded.
	hookCtx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()

	// Read optional stdin JSON (bounded <= 64 KiB and bounded by hookCtx when not a tty).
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

	// Layer-1 harness stdin guards (loop prevention).
	switch opts.harness {
	case "claude", "codex":
		if payload.StopHookActive {
			return failOpen("skip: stop_hook_active=true")
		}
	case "agy":
		if !hasStdinPayload || payload.ContinuationActive || payload.TerminationReason != "NO_TOOL_CALL" {
			return failOpen("skip: agy guard (hasPayload=%v continuationActive=%v terminationReason=%q)",
				hasStdinPayload, payload.ContinuationActive, payload.TerminationReason)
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
	if err != nil && domain.BoardErrorCode(err) == domain.CodeMsgAgentRequired {
		cwdDir := strings.TrimSpace(payload.CWD)
		if cwdDir == "" {
			cwdDir = strings.TrimSpace(opts.cwd)
		}
		if cwdDir == "" {
			cwdDir = "."
		}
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

	// Layer-2 watermark file, guarded by a non-blocking per-agent flock so
	// concurrent hook-check invocations never race or emit duplicate nudges.
	wmDir := opts.watermarkDir
	if wmDir == "" {
		wmDir = defaultHookWatermarkDir(deps.getenv)
	}
	if wmDir == "" {
		return failOpen("watermark dir unavailable")
	}
	wmPath := hookWatermarkPath(wmDir, agent)
	unlock, lockErr := tryLockHookWatermark(wmPath)
	if lockErr != nil {
		return failOpen("watermark lock busy/unavailable: %v", lockErr)
	}
	defer unlock()

	wm, _ := readHookWatermark(wmPath)

	pollOnce := func(since *int64, limit int) (domain.PollResult, string, error) {
		req, reqErr := core.BuildMsgPollRequest(domain.PollInput{
			Agent: agent,
			Since: since,
			Peek:  true,
			Limit: limit,
		})
		if reqErr != nil {
			return domain.PollResult{}, domain.BoardErrorCode(reqErr), reqErr
		}
		frame, exErr := deps.exchange(hookCtx, sockPath, daemon.RequestFrame{
			Proto:   daemon.ProtocolVersion,
			Scope:   daemon.WorktreeScope{},
			Request: req,
		})
		if exErr != nil {
			return domain.PollResult{}, "", exErr
		}
		resp := frame.CoreResponse()
		if !resp.OK {
			return domain.PollResult{}, resp.Code, errors.New(resp.Error)
		}
		res, decErr := decodePollResult(resp)
		if decErr != nil {
			return domain.PollResult{}, "", decErr
		}
		return res, "", nil
	}

	resetWatermark := func() {
		wm.LastNudgedSeq = 0
		_ = writeHookWatermarkAtomic(wmPath, hookWatermarkRecord{
			Agent:         agent,
			LastNudgedSeq: 0,
			NudgedAt:      deps.now().UTC().Format(time.RFC3339Nano),
		})
	}

	// Step 1: msg-poll(since: "auto", peek: true, limit: 20).
	res, code, err := pollOnce(nil, hookCheckPollPageLimit)
	if err != nil {
		if code == domain.CodeMsgCursorAhead {
			resetWatermark()
		}
		return failOpen("poll error (%s): %v", code, err)
	}

	// Detect stale watermark after DB reset (watermark > board head seq).
	headSeq := res.NextSeq
	if headSeq == 0 && !res.HasMore {
		headSeq = res.Cursor
	}
	if wm.LastNudgedSeq > 0 && (res.NextSeq > 0 || !res.HasMore) && wm.LastNudgedSeq > headSeq {
		resetWatermark()
	}

	if len(res.Inbox) == 0 && len(res.Receipts) == 0 && !res.HasMore {
		return failOpen("")
	}

	filtered := collectHookEventsAbove(res, wm.LastNudgedSeq)
	advanceCursor := res.Cursor

	// Bounded follow-up pagination when earlier pages only carried already-nudged
	// items or non-inbox events (e.g. >=20 deferred items or close/redact updates).
	if len(filtered) == 0 && (res.HasMore || len(res.Inbox)+len(res.Receipts) >= hookCheckPollPageLimit) {
		nextSince := advanceCursor
		if wm.LastNudgedSeq > nextSince && (headSeq == 0 || wm.LastNudgedSeq <= headSeq) {
			nextSince = wm.LastNudgedSeq
		}
		for page := 0; page < hookCheckMaxFollowUpPages; page++ {
			sinceArg := nextSince
			res2, code2, err2 := pollOnce(&sinceArg, hookCheckPollPageLimit)
			if err2 != nil {
				if code2 == domain.CodeMsgCursorAhead {
					resetWatermark()
				} else if advanceCursor > wm.LastNudgedSeq {
					// Preserve forward scan progress made by earlier completed pages.
					_ = writeHookWatermarkAtomic(wmPath, hookWatermarkRecord{
						Agent:         agent,
						LastNudgedSeq: advanceCursor,
						NudgedAt:      deps.now().UTC().Format(time.RFC3339Nano),
					})
				}
				return failOpen("follow-up poll error (%s): %v", code2, err2)
			}
			if res2.NextSeq > 0 && wm.LastNudgedSeq > res2.NextSeq {
				resetWatermark()
			}
			filtered = collectHookEventsAbove(res2, wm.LastNudgedSeq)
			if res2.Cursor > advanceCursor {
				advanceCursor = res2.Cursor
			}
			if len(filtered) > 0 || !res2.HasMore || res2.Cursor <= nextSince {
				break
			}
			nextSince = res2.Cursor
		}
	}

	if len(filtered) == 0 {
		// Persist scan progress past non-inbox/already-nudged lifecycle events
		// so >100 close/redact events never starve future invocations.
		if advanceCursor > wm.LastNudgedSeq {
			_ = writeHookWatermarkAtomic(wmPath, hookWatermarkRecord{
				Agent:         agent,
				LastNudgedSeq: advanceCursor,
				NudgedAt:      deps.now().UTC().Format(time.RFC3339Nano),
			})
		}
		return failOpen("")
	}

	newWatermark := filtered[len(filtered)-1].seq
	if advanceCursor > newWatermark {
		newWatermark = advanceCursor
	}
	// Atomically write last_nudged_seq BEFORE printing nudge!
	if err := writeHookWatermarkAtomic(wmPath, hookWatermarkRecord{
		Agent:         agent,
		LastNudgedSeq: newWatermark,
		NudgedAt:      deps.now().UTC().Format(time.RFC3339Nano),
	}); err != nil {
		return failOpen("write watermark: %v", err)
	}

	nudge := formatHookCheckNudge(agent, filtered, opts.limit, hookCheckMaxNudgeBytes)
	writeHookCheckNudge(opts.harness, nudge, stdout)
	return 0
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

func tryLockHookWatermark(wmPath string) (func(), error) {
	dir := filepath.Dir(wmPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lockPath := wmPath + ".lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}

type hookCheckOpts struct {
	harness      string
	as           string
	cwd          string
	limit        int
	timeout      time.Duration
	watermarkDir string
	debugStderr  bool
}

func parseHookCheckArgs(argv []string) (hookCheckOpts, error) {
	opts := hookCheckOpts{
		harness: "plain",
		limit:   hookCheckDefaultLimit,
		timeout: hookCheckDefaultTimeout,
	}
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
		case "--limit":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			n, convErr := strconv.Atoi(strings.TrimSpace(v))
			if convErr != nil || n <= 0 {
				return opts, fmt.Errorf("invalid --limit %q", v)
			}
			if n > hookCheckMaxLimit {
				n = hookCheckMaxLimit
			}
			opts.limit = n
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
		case "--watermark-dir":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.watermarkDir = strings.TrimSpace(v)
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
	return opts, nil
}

func defaultHookWatermarkDir(getenv func(string) string) string {
	if runtimeDir := strings.TrimSpace(getenv("XDG_RUNTIME_DIR")); runtimeDir != "" {
		return filepath.Join(runtimeDir, "aira", "board-hook-watermarks")
	}
	if stateHome := strings.TrimSpace(getenv("XDG_STATE_HOME")); stateHome != "" {
		return filepath.Join(stateHome, "aira", "board-hook-watermarks")
	}
	if home := strings.TrimSpace(getenv("HOME")); home != "" {
		return filepath.Join(home, ".local", "state", "aira", "board-hook-watermarks")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "state", "aira", "board-hook-watermarks")
	}
	return ""
}

func hookWatermarkPath(dir, agent string) string {
	sum := sha256.Sum256([]byte(agent))
	return filepath.Join(dir, hex.EncodeToString(sum[:])+".json")
}

func readHookWatermark(path string) (hookWatermarkRecord, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return hookWatermarkRecord{}, err
	}
	var rec hookWatermarkRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return hookWatermarkRecord{}, err
	}
	return rec, nil
}

func writeHookWatermarkAtomic(path string, rec hookWatermarkRecord) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(dir, ".wm-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func collectHookEventsAbove(res domain.PollResult, watermark int64) []hookCheckEvent {
	var events []hookCheckEvent
	for _, m := range res.Inbox {
		if m.Seq <= watermark {
			continue
		}
		snippet := compactOneLine(m.Body, 120)
		tag := string(m.Kind)
		if m.Ticket != "" {
			tag += " " + m.Ticket
		}
		events = append(events, hookCheckEvent{
			seq:     m.Seq,
			summary: fmt.Sprintf("%s (%s) from %s: %s", m.ID, tag, m.From, snippet),
		})
	}
	for _, r := range res.Receipts {
		if r.Seq <= watermark {
			continue
		}
		line := fmt.Sprintf("receipt %s %s by %s", r.MsgID, r.State, r.By)
		if r.Reason != "" {
			line += ": " + compactOneLine(r.Reason, 80)
		}
		events = append(events, hookCheckEvent{
			seq:     r.Seq,
			summary: line,
		})
	}
	sort.Slice(events, func(i, j int) bool { return events[i].seq < events[j].seq })
	return events
}

func compactOneLine(s string, maxBytes int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := 0
	for i := range s {
		if i > maxBytes-3 {
			break
		}
		cut = i
	}
	return s[:cut] + "..."
}

func formatHookCheckNudge(agent string, events []hookCheckEvent, limit, maxBytes int) string {
	if limit <= 0 {
		limit = hookCheckDefaultLimit
	}
	if maxBytes <= 0 {
		maxBytes = hookCheckMaxNudgeBytes
	}
	hint := fmt.Sprintf("Run: aira msg poll --as %s", agent)
	header := fmt.Sprintf("AIRA board (%d new): ", len(events))

	shown := events
	extra := 0
	if len(shown) > limit {
		extra = len(shown) - limit
		shown = shown[:limit]
	}

	build := func(items []hookCheckEvent, more int) string {
		parts := make([]string, 0, len(items))
		for _, item := range items {
			parts = append(parts, item.summary)
		}
		body := strings.Join(parts, "; ")
		if more > 0 {
			if body != "" {
				body += fmt.Sprintf(" (+%d more)", more)
			} else {
				body = fmt.Sprintf("+%d more", more)
			}
		}
		if body == "" {
			return header + hint
		}
		return header + body + ". " + hint
	}

	out := build(shown, extra)
	for len(out) > maxBytes && len(shown) > 1 {
		shown = shown[:len(shown)-1]
		extra++
		out = build(shown, extra)
	}
	if len(out) > maxBytes {
		// Last-resort hard UTF-8 byte cap while keeping the poll hint intact.
		avail := maxBytes - len(header) - len(". ") - len(hint) - 3
		if avail <= 0 {
			trimmed := header + hint
			if len(trimmed) > maxBytes {
				return truncateUTF8(trimmed, maxBytes)
			}
			return trimmed
		}
		first := compactOneLine(shown[0].summary, avail)
		out = header + first + ". " + hint
		if len(out) > maxBytes {
			out = truncateUTF8(out, maxBytes)
		}
	}
	return out
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		cut = i
	}
	return s[:cut]
}

func writeHookCheckEmpty(harness string, stdout io.Writer) {
	if stdout == nil {
		return
	}
	if harness == "agy" {
		_, _ = io.WriteString(stdout, "{}")
	}
}

func writeHookCheckNudge(harness, nudge string, stdout io.Writer) {
	if stdout == nil {
		return
	}
	switch harness {
	case "claude", "codex":
		// Codex uses #[serde(deny_unknown_fields)] — emit strictly decision + reason.
		payload := struct {
			Decision string `json:"decision"`
			Reason   string `json:"reason"`
		}{Decision: "block", Reason: nudge}
		raw, _ := core.MarshalNoEscape(payload)
		_, _ = stdout.Write(append(raw, '\n'))
	case "agy":
		payload := struct {
			Decision string `json:"decision"`
			Reason   string `json:"reason"`
		}{Decision: "continue", Reason: nudge}
		raw, _ := core.MarshalNoEscape(payload)
		_, _ = stdout.Write(append(raw, '\n'))
	case "opencode":
		payload := struct {
			Nudge string `json:"nudge"`
		}{Nudge: nudge}
		raw, _ := core.MarshalNoEscape(payload)
		_, _ = stdout.Write(append(raw, '\n'))
	default:
		_, _ = fmt.Fprintln(stdout, nudge)
	}
}
