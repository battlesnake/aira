package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"aira/internal/app"
	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/store"
)

func runMsgCommand(ctx context.Context, argv []string, scopeDir string, renderJSON bool, stdin io.Reader, stdout, stderr io.Writer, injected Dispatcher) int {
	if len(argv) == 0 || argv[0] == "--help" || argv[0] == "-h" || argv[0] == "help" {
		return renderMsgHelp(renderJSON, stdout, stderr)
	}
	sub := strings.ToLower(strings.TrimSpace(argv[0]))
	rest := argv[1:]
	if len(rest) == 1 && (rest[0] == "--help" || rest[0] == "-h") {
		return renderMsgHelp(renderJSON, stdout, stderr)
	}
	if sub == "hook-check" {
		return runMsgHookCheck(ctx, rest, stdin, stdout, stderr)
	}

	switch sub {
	case "post":
		return runMsgPost(ctx, rest, scopeDir, renderJSON, stdin, stdout, stderr, injected)
	case "ack":
		return runMsgReceipt(ctx, domain.ReceiptStateAcked, rest, scopeDir, renderJSON, stdin, stdout, stderr, injected)
	case "nack":
		return runMsgReceipt(ctx, domain.ReceiptStateNacked, rest, scopeDir, renderJSON, stdin, stdout, stderr, injected)
	case "done":
		return runMsgReceipt(ctx, domain.ReceiptStateDone, rest, scopeDir, renderJSON, stdin, stdout, stderr, injected)
	case "poll":
		return runMsgPoll(ctx, rest, scopeDir, renderJSON, stdin, stdout, stderr, injected)
	case "wait":
		return runMsgWait(ctx, rest, scopeDir, renderJSON, stdout, stderr, injected)
	case "subscribe":
		return runMsgSubscribe(ctx, rest, scopeDir, renderJSON, stdin, stdout, stderr, injected)
	case "unsubscribe":
		return runMsgUnsubscribe(ctx, rest, scopeDir, renderJSON, stdin, stdout, stderr, injected)
	case "agents":
		return runMsgAgents(ctx, rest, renderJSON, stdin, stdout, stderr, injected)
	case "ls", "list":
		return runMsgLs(ctx, rest, renderJSON, stdin, stdout, stderr, injected)
	case "show", "get":
		return runMsgShow(ctx, rest, scopeDir, renderJSON, stdin, stdout, stderr, injected)
	case "close":
		return runMsgClose(ctx, rest, scopeDir, renderJSON, stdin, stdout, stderr, injected)
	case "redact":
		return runMsgRedact(ctx, rest, scopeDir, renderJSON, stdin, stdout, stderr, injected)
	default:
		resp := core.Response{
			Code:  domain.CodeMsgInvalid,
			Error: fmt.Sprintf("%s: unknown msg subverb %q (expected: %s)", domain.CodeMsgInvalid, sub, strings.Join(core.MsgSubverbs(), ", ")),
			Exit:  codes.ExitForCode(domain.CodeMsgInvalid),
		}
		return render(resp, renderJSON, stdout, stderr)
	}
}

func renderMsgHelp(renderJSON bool, stdout, stderr io.Writer) int {
	usage := []map[string]string{
		{"subverb": "post", "usage": "aira msg post <body> [--as A] [--to B | --project P | --all] [--channel C] [--ticket T] [--kind fyi|request|handoff|question|blocker] [--ref R]... [--ttl D] [--idempotency-key K] [--dry-run]; without --to it goes to every session working in project P (default: your own project), with --all to every session on the machine; --dry-run shows who would get it and posts nothing"},
		{"subverb": "ack", "usage": "aira msg ack <msg-id>... [--as A] [--reason R]"},
		{"subverb": "nack", "usage": "aira msg nack <msg-id>... --reason R [--as A]"},
		{"subverb": "done", "usage": "aira msg done <msg-id>... [--as A] [--reason R]"},
		{"subverb": "poll", "usage": "aira msg poll [--as A] [--peek] [--since N|auto] [--project P]... [--channel C]... [--ticket T]... [--kind K]... [--no-direct] [--no-receipts] [--receipts-for MSG-ID] [--limit N] [--full] [--quiet-empty]; returns what is unread and marks it read, except with --peek, --since, --receipts-for or a filter"},
		{"subverb": "wait", "usage": "aira msg wait [--as A] [--timeout D]; ends with a notice when a direct message, nack or done needs you: then run aira msg poll. Refused in a session that aira wakes itself (Codex, OpenCode with the board plugin). With [--since N] [--receipts-for MSG-ID] [--project P]... [--channel C]... [--ticket T]... [--kind K]... [--no-direct] [--no-receipts] [--limit N] [--full] it returns what matches instead"},
		{"subverb": "subscribe", "usage": "aira msg subscribe [--as A] [--project P]... [--channel C]... [--ticket T]... [--kind K]... [--no-direct] [--no-receipts]; replaces the broadcasts of your own projects, which you get by default; without a scope it brings them back"},
		{"subverb": "unsubscribe", "usage": "aira msg unsubscribe [--as A]; no project broadcasts, only direct messages, receipts and posts to every session"},
		{"subverb": "agents", "usage": "aira msg agents [--project P] [--harness claude|agy|codex|opencode|unknown]; the names to use with --to, with their unread messages"},
		{"subverb": "ls", "usage": "aira msg ls [--project P] [--channel C] [--ticket T] [--from A] [--to B] [--state open|closed|expired|redacted|all] [--since N] [--limit N] [--full]"},
		{"subverb": "show", "usage": "aira msg show <msg-id> [--as A] [--full]; also who received it and who answered"},
		{"subverb": "close", "usage": "aira msg close <msg-id> [--as A] [--force]"},
		{"subverb": "redact", "usage": "aira msg redact <msg-id> [--as A]"},
		{"subverb": "hook-check", "usage": "aira msg hook-check [--harness claude|agy|codex|opencode|plain] [--as A] [--cwd DIR] [--timeout D] [--debug-stderr]; for Claude Code also --wait (blocks until the session is woken: notice on stderr, exit 2) or --end, for the OpenCode plugin --due"},
	}
	if renderJSON {
		return render(core.Response{OK: true, Code: "OK", Data: usage}, true, stdout, stderr)
	}
	_, _ = fmt.Fprintln(stdout, "Usage: aira msg <subverb> [args] [--json]")
	for _, row := range usage {
		_, _ = fmt.Fprintf(stdout, "  %-12s %s\n", row["subverb"], row["usage"])
	}
	return 0
}

func boardErrorResponse(err error) core.Response {
	if err == nil {
		return core.Response{OK: true, Code: "OK"}
	}
	code := domain.BoardErrorCode(err)
	if code == "" {
		code = store.ErrorCode(err)
	}
	if code == "E_INTERNAL" {
		code = domain.CodeMsgInvalid
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, code+":") && msg != code {
		msg = code + ": " + msg
	}
	return core.Response{Code: code, Error: msg, Exit: codes.ExitForCode(code)}
}

func resolveMsgDispatcher(stdin io.Reader, stdout, stderr io.Writer, renderJSON bool, injected Dispatcher) (Dispatcher, error) {
	if injected == nil {
		var err error
		if injected, err = newDaemonDispatcher(stdin, stdout, stderr, renderJSON); err != nil {
			return nil, err
		}
	}
	return peerTextMarker{injected}, nil
}

// peerTextMarker marks every board response that carries peer text, so no
// subcommand has to remember to.
type peerTextMarker struct{ Dispatcher }

func (d peerTextMarker) Dispatch(ctx context.Context, scope daemon.WorktreeScope, req core.Request) core.Response {
	return core.MarkPeerText(req.Verb, d.Dispatcher.Dispatch(ctx, scope, req))
}

func discoverBoardWorktreeID(ctx context.Context, dir string) string {
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	if !hasAiraConfigInAncestors(dir) {
		return ""
	}
	project, err := app.Discover(ctx, dir)
	if err != nil {
		return ""
	}
	wtID := strings.TrimSpace(project.WorktreeID)
	if wtID == "" {
		return ""
	}
	slug := strings.TrimSpace(project.Config.Project.Slug)
	if slug != "" {
		combined := slug + "." + wtID
		if domain.ValidateBoardIdentity(combined) == nil {
			return combined
		}
		return ""
	}
	if domain.ValidateBoardIdentity(wtID) == nil {
		return wtID
	}
	return ""
}

// boardWorkspaces names the projects that dirs belong to.
func boardWorkspaces(dirs ...string) []string {
	var projects []string
	for _, dir := range dirs {
		if project := app.BoardProject(dir); project != "" {
			projects = append(projects, project)
		}
	}
	return projects
}

func resolveCLIBoardAgent(ctx context.Context, explicit, scopeDir string) (string, error) {
	wtID := discoverBoardWorktreeID(ctx, scopeDir)
	return core.ResolveBoardIdentity(core.BoardIdentityInput{
		Explicit:   explicit,
		Env:        os.Getenv,
		WorktreeID: wtID,
	})
}

type msgParsedFlags struct {
	positional []string
	values     map[string]string
	lists      map[string][]string
	bools      map[string]bool
	present    map[string]bool
}

func parseMsgFlags(argv []string, valueFlags, listFlags, boolFlags map[string]bool) (msgParsedFlags, error) {
	out := msgParsedFlags{
		values:  map[string]string{},
		lists:   map[string][]string{},
		bools:   map[string]bool{},
		present: map[string]bool{},
	}
	afterDashDash := false
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if afterDashDash {
			out.positional = append(out.positional, arg)
			continue
		}
		if arg == "--" {
			afterDashDash = true
			continue
		}
		if !strings.HasPrefix(arg, "--") || arg == "--" {
			out.positional = append(out.positional, arg)
			continue
		}
		rawName, inline, hasInline := strings.Cut(arg[2:], "=")
		name := strings.ToLower(strings.TrimSpace(rawName))
		if boolFlags[name] {
			out.present[name] = true
			if hasInline {
				b, err := strconv.ParseBool(strings.TrimSpace(inline))
				if err != nil {
					return out, &domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("option --%s requires a boolean value", name)}
				}
				out.bools[name] = b
			} else {
				out.bools[name] = true
			}
			continue
		}
		if listFlags[name] {
			var val string
			if hasInline {
				val = inline
			} else {
				if i+1 >= len(argv) {
					return out, &domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("option --%s requires a value", name)}
				}
				i++
				val = argv[i]
			}
			out.present[name] = true
			out.lists[name] = append(out.lists[name], val)
			continue
		}
		if valueFlags[name] {
			if out.present[name] {
				return out, &domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("option --%s may occur once", name)}
			}
			var val string
			if hasInline {
				val = inline
			} else {
				if i+1 >= len(argv) {
					return out, &domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("option --%s requires a value", name)}
				}
				i++
				val = argv[i]
			}
			out.present[name] = true
			out.values[name] = val
			continue
		}
		return out, &domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("unknown option --%s", name)}
	}
	return out, nil
}

func runMsgPost(ctx context.Context, argv []string, scopeDir string, renderJSON bool, stdin io.Reader, stdout, stderr io.Writer, injected Dispatcher) int {
	parsed, err := parseMsgFlags(argv,
		map[string]bool{
			"as": true, "to": true, "project": true, "channel": true, "ticket": true,
			"kind": true, "ttl": true, "expires-at": true, "idempotency-key": true, "idem": true,
		},
		map[string]bool{"ref": true},
		map[string]bool{"all": true, "dry-run": true},
	)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	if len(parsed.positional) != 1 {
		return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: "msg post requires <body> as one argument (or '-' for stdin)"}), renderJSON, stdout, stderr)
	}
	body := parsed.positional[0]
	if body == "-" {
		if stdin == nil {
			return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: "stdin is unavailable for body '-'"}), renderJSON, stdout, stderr)
		}
		raw, readErr := io.ReadAll(io.LimitReader(stdin, domain.MaxMsgBodyBytes+1))
		if readErr != nil {
			return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("read stdin: %v", readErr)}), renderJSON, stdout, stderr)
		}
		body = string(raw)
	}
	agent, err := resolveCLIBoardAgent(ctx, parsed.values["as"], scopeDir)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	project := parsed.values["project"]
	if !parsed.present["project"] && !parsed.bools["all"] {
		project = app.BoardProject(scopeDir)
	}
	var ttlSeconds int64
	if rawTTL := strings.TrimSpace(parsed.values["ttl"]); rawTTL != "" {
		dur, durErr := time.ParseDuration(rawTTL)
		if durErr != nil || dur <= 0 {
			return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("invalid --ttl %q; expected positive duration like 30m or 24h", rawTTL)}), renderJSON, stdout, stderr)
		}
		ttlSeconds = int64(dur / time.Second)
		if dur%time.Second != 0 {
			ttlSeconds++
		}
	}
	idemKey := parsed.values["idempotency-key"]
	if idemKey == "" {
		idemKey = parsed.values["idem"]
	}
	req, err := core.BuildMsgPostRequest(domain.PostInput{
		From:           agent,
		To:             parsed.values["to"],
		Project:        project,
		Channel:        parsed.values["channel"],
		Ticket:         parsed.values["ticket"],
		Kind:           domain.MessageKind(parsed.values["kind"]),
		Refs:           parsed.lists["ref"],
		Body:           body,
		TTLSeconds:     ttlSeconds,
		ExpiresAt:      parsed.values["expires-at"],
		IdempotencyKey: idemKey,
		All:            parsed.bools["all"],
		DryRun:         parsed.bools["dry-run"],
	})
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	dispatcher, err := resolveMsgDispatcher(stdin, stdout, stderr, renderJSON, injected)
	if err != nil {
		return render(transportErrorResponse(err), renderJSON, stdout, stderr)
	}
	resp := dispatcher.Dispatch(ctx, daemon.WorktreeScope{}, req)
	if parsed.bools["dry-run"] {
		resp = requireDryRun(resp)
	}
	if renderJSON || !resp.OK {
		return render(resp, renderJSON, stdout, stderr)
	}
	result, decErr := decodeResponseData[domain.PostResult](resp)
	if decErr != nil {
		return render(resp, false, stdout, stderr)
	}
	suffix := ""
	if result.Idempotent {
		suffix = " (idempotent)"
	}
	if result.Audience != nil {
		suffix += fmt.Sprintf(" audience=%d (sessions seen in the last %d h; some may have ended)", *result.Audience, int(domain.BoardActiveWindow.Hours()))
	}
	if result.Wake != nil {
		suffix += " wake=" + wakeText(*result.Wake)
	}
	if result.DryRun {
		if result.Idempotent {
			suffix = " (idempotent: already stored as " + result.Message.ID + ")" + strings.TrimPrefix(suffix, " (idempotent)")
		}
		_, _ = fmt.Fprintf(stdout, "dry run: nothing posted%s\n", suffix)
	} else {
		_, _ = fmt.Fprintf(stdout, "%s seq=%d from=%s kind=%s state=%s%s\n",
			result.Message.ID, result.Message.Seq, result.Message.From, result.Message.Kind, result.Message.State, suffix)
	}
	if names := result.Recipients; len(names) > 0 {
		more := ""
		if n := *result.Audience - len(names); n > 0 {
			more = fmt.Sprintf(" and %d more", n)
		}
		_, _ = fmt.Fprintf(stdout, "  recipients: %s%s\n", strings.Join(names, " "), more)
	}
	for _, warning := range resp.Warnings {
		_, _ = fmt.Fprintln(stderr, "warning: "+warning)
	}
	return 0
}

// requireDryRun refuses the reply to a dry run that does not say it was one: a
// daemon that does not know the option has posted the message.
//
// covers: AIRA-444
func requireDryRun(resp core.Response) core.Response {
	if !resp.OK {
		return resp
	}
	result, err := decodeResponseData[domain.PostResult](resp)
	if err == nil && result.DryRun {
		return resp
	}
	stored := "it may have posted the message"
	if err == nil && result.Message.ID != "" {
		stored = "it answered with " + result.Message.ID + ", so the message was probably posted"
	}
	return core.Response{
		Code:  daemon.CodeProtocol,
		Error: daemon.CodeProtocol + ": the daemon did not confirm the dry run; " + stored + ". Is the running daemon older than this aira?",
		Exit:  codes.ExitForCode(daemon.CodeProtocol),
	}
}

// wakeText says in one line whether a session is woken.
//
// covers: AIRA-435
func wakeText(w domain.Wake) string {
	text := string(w.Result)
	switch {
	case w.Result == domain.WakeWaiting && w.At != "":
		text += ": " + w.Reason + " " + w.At + ", next attempt " + w.NextAt
	case w.Reason != "":
		text += ": " + w.Reason
	}
	if w.Via != "" {
		text += " via " + w.Via
		if w.At != "" {
			text += " " + w.At
		}
	}
	return text
}

func runMsgReceipt(ctx context.Context, state domain.ReceiptState, argv []string, scopeDir string, renderJSON bool, stdin io.Reader, stdout, stderr io.Writer, injected Dispatcher) int {
	parsed, err := parseMsgFlags(argv, map[string]bool{"as": true, "reason": true}, nil, nil)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	if len(parsed.positional) == 0 {
		return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("msg %s requires at least one <msg-id>", state)}), renderJSON, stdout, stderr)
	}
	agent, err := resolveCLIBoardAgent(ctx, parsed.values["as"], scopeDir)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	items := make([]domain.ReceiptInput, len(parsed.positional))
	for i, id := range parsed.positional {
		items[i] = domain.ReceiptInput{
			MsgID:  id,
			By:     agent,
			State:  state,
			Reason: parsed.values["reason"],
		}
	}
	req, err := core.BuildMsgBatchReceiptRequest(items)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	dispatcher, err := resolveMsgDispatcher(stdin, stdout, stderr, renderJSON, injected)
	if err != nil {
		return render(transportErrorResponse(err), renderJSON, stdout, stderr)
	}
	resp := dispatcher.Dispatch(ctx, daemon.WorktreeScope{}, req)
	if renderJSON || !resp.OK {
		return render(resp, renderJSON, stdout, stderr)
	}
	if len(items) == 1 {
		result, decErr := decodeResponseData[domain.ReceiptResult](resp)
		if decErr != nil {
			return render(resp, false, stdout, stderr)
		}
		renderMsgReceiptHuman(result, stdout)
		return 0
	}
	var batch struct {
		Results []domain.ReceiptResult `json:"results"`
	}
	if raw, err := responsePayload(resp); err == nil && json.Unmarshal(raw, &batch) == nil && len(batch.Results) > 0 {
		for _, item := range batch.Results {
			renderMsgReceiptHuman(item, stdout)
		}
		return 0
	}
	return render(resp, false, stdout, stderr)
}

func renderMsgReceiptHuman(r domain.ReceiptResult, stdout io.Writer) {
	extra := ""
	if r.Receipt.Reason != "" {
		extra += " reason=" + strconv.Quote(r.Receipt.Reason)
	}
	if r.Idempotent {
		extra += " (idempotent)"
	}
	_, _ = fmt.Fprintf(stdout, "%s %s by=%s seq=%d%s\n", r.Receipt.MsgID, r.Receipt.State, r.Receipt.By, r.Receipt.Seq, extra)
}

func parsePollOrWaitInput(ctx context.Context, parsed msgParsedFlags, scopeDir string) (domain.PollInput, error) {
	agent, err := resolveCLIBoardAgent(ctx, parsed.values["as"], scopeDir)
	if err != nil {
		return domain.PollInput{}, err
	}
	in := domain.PollInput{
		Agent:       agent,
		Peek:        parsed.bools["peek"],
		ReceiptsFor: parsed.values["receipts-for"],
		Full:        parsed.bools["full"],
		Workspaces:  boardWorkspaces(scopeDir),
	}
	if rawSince := strings.TrimSpace(parsed.values["since"]); rawSince != "" && !strings.EqualFold(rawSince, "auto") {
		n, convErr := strconv.ParseInt(rawSince, 10, 64)
		if convErr != nil || n < 0 {
			return domain.PollInput{}, &domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("invalid --since %q; expected non-negative integer or 'auto'", rawSince)}
		}
		in.Since = &n
	}
	if rawLimit := strings.TrimSpace(parsed.values["limit"]); rawLimit != "" {
		n, convErr := strconv.Atoi(rawLimit)
		if convErr != nil || n <= 0 {
			return domain.PollInput{}, &domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("invalid --limit %q", rawLimit)}
		}
		in.Limit = n
	}
	if parsed.present["project"] || parsed.present["channel"] || parsed.present["ticket"] ||
		parsed.present["kind"] || parsed.present["no-direct"] || parsed.present["no-receipts"] {
		kinds := make([]domain.MessageKind, 0, len(parsed.lists["kind"]))
		for _, k := range parsed.lists["kind"] {
			kinds = append(kinds, domain.MessageKind(k))
		}
		f := domain.SubscriptionFilters{
			Projects:        parsed.lists["project"],
			Channels:        parsed.lists["channel"],
			Tickets:         parsed.lists["ticket"],
			Kinds:           kinds,
			IncludeDirect:   !parsed.bools["no-direct"],
			IncludeReceipts: !parsed.bools["no-receipts"],
		}
		in.Filters = &f
	}
	return in, nil
}

func runMsgPoll(ctx context.Context, argv []string, scopeDir string, renderJSON bool, stdin io.Reader, stdout, stderr io.Writer, injected Dispatcher) int {
	parsed, err := parseMsgFlags(argv,
		map[string]bool{"as": true, "since": true, "receipts-for": true, "limit": true},
		map[string]bool{"project": true, "channel": true, "ticket": true, "kind": true},
		map[string]bool{"peek": true, "full": true, "quiet-empty": true, "no-direct": true, "no-receipts": true},
	)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	if len(parsed.positional) != 0 {
		return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: "msg poll accepts no positional arguments"}), renderJSON, stdout, stderr)
	}
	in, err := parsePollOrWaitInput(ctx, parsed, scopeDir)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	req, err := core.BuildMsgPollRequest(in)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	dispatcher, err := resolveMsgDispatcher(stdin, stdout, stderr, renderJSON, injected)
	if err != nil {
		return render(transportErrorResponse(err), renderJSON, stdout, stderr)
	}
	resp := dispatcher.Dispatch(ctx, daemon.WorktreeScope{}, req)
	if !resp.OK {
		return render(resp, renderJSON, stdout, stderr)
	}
	result, decErr := decodePollResult(resp)
	if decErr == nil && parsed.bools["quiet-empty"] && len(result.Inbox) == 0 && len(result.Receipts) == 0 && !result.Gap {
		return 0
	}
	if renderJSON {
		return render(resp, true, stdout, stderr)
	}
	if decErr != nil {
		return render(resp, false, stdout, stderr)
	}
	printNotice(resp, stdout)
	renderMsgPollHuman(result, stdout)
	return 0
}

func decodePollResult(resp core.Response) (domain.PollResult, error) {
	res, err := decodeResponseData[domain.PollResult](resp)
	if err != nil {
		return domain.PollResult{}, err
	}
	if res.Inbox == nil {
		res.Inbox = []domain.Message{}
	}
	if res.Receipts == nil {
		res.Receipts = []domain.Receipt{}
	}
	return res, nil
}

func renderMsgPollHuman(res domain.PollResult, stdout io.Writer) {
	header := fmt.Sprintf("cursor=%d inbox=%d receipts=%d", res.Cursor, len(res.Inbox), len(res.Receipts))
	if res.Gap {
		header += fmt.Sprintf(" gap=true floor_seq=%d", res.FloorSeq)
	}
	if res.HasMore {
		header += " has_more=true"
	}
	_, _ = fmt.Fprintln(stdout, header)
	for _, m := range res.Inbox {
		renderMsgLineHuman(m, stdout)
	}
	for _, r := range res.Receipts {
		extra := ""
		if r.Reason != "" {
			extra = " reason=" + strconv.Quote(r.Reason)
		}
		_, _ = fmt.Fprintf(stdout, "  receipt seq=%d %s %s by=%s%s\n", r.Seq, r.MsgID, r.State, r.By, extra)
	}
}

func renderMsgLineHuman(m domain.Message, stdout io.Writer) {
	meta := fmt.Sprintf("[%s seq=%d %s from=%s", m.ID, m.Seq, m.Kind, m.From)
	if m.To != "" {
		meta += " to=" + m.To
	}
	if m.Project != "" {
		meta += " project=" + m.Project
	}
	if m.Channel != "" {
		meta += " channel=" + m.Channel
	}
	if m.Ticket != "" {
		meta += " ticket=" + m.Ticket
	}
	if m.State != "" && m.State != domain.MessageStateOpen {
		meta += " state=" + string(m.State)
	}
	meta += "]"
	body := m.Body
	if m.BodyTruncated {
		body += fmt.Sprintf(" ... (%d bytes)", m.BodyBytes)
	}
	_, _ = fmt.Fprintf(stdout, "  %s %s\n", meta, body)
}

func runMsgWait(ctx context.Context, argv []string, scopeDir string, renderJSON bool, stdout, stderr io.Writer, injected Dispatcher) int {
	parsed, err := parseMsgFlags(argv,
		map[string]bool{"as": true, "since": true, "timeout": true, "receipts-for": true, "limit": true},
		map[string]bool{"project": true, "channel": true, "ticket": true, "kind": true},
		map[string]bool{"peek": true, "full": true, "no-direct": true, "no-receipts": true},
	)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	if len(parsed.positional) != 0 {
		return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: "msg wait accepts no positional arguments"}), renderJSON, stdout, stderr)
	}
	in, err := parsePollOrWaitInput(ctx, parsed, scopeDir)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	var totalTimeout time.Duration
	if rawTimeout := strings.TrimSpace(parsed.values["timeout"]); rawTimeout != "" {
		d, durErr := time.ParseDuration(rawTimeout)
		if durErr != nil || d <= 0 {
			return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("invalid --timeout %q; expected positive duration like 30s or 10m", rawTimeout)}), renderJSON, stdout, stderr)
		}
		totalTimeout = d
	}
	waitCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return runMsgWaitLoop(waitCtx, in, totalTimeout, renderJSON, stdout, stderr, injected, msgWaitDeps{})
}

func runMsgSubscribe(ctx context.Context, argv []string, scopeDir string, renderJSON bool, stdin io.Reader, stdout, stderr io.Writer, injected Dispatcher) int {
	parsed, err := parseMsgFlags(argv,
		map[string]bool{"as": true},
		map[string]bool{"project": true, "channel": true, "ticket": true, "kind": true},
		map[string]bool{"no-direct": true, "no-receipts": true},
	)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	if len(parsed.positional) != 0 {
		return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: "msg subscribe accepts no positional arguments"}), renderJSON, stdout, stderr)
	}
	agent, err := resolveCLIBoardAgent(ctx, parsed.values["as"], scopeDir)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	kinds := make([]domain.MessageKind, 0, len(parsed.lists["kind"]))
	for _, k := range parsed.lists["kind"] {
		kinds = append(kinds, domain.MessageKind(k))
	}
	req, err := core.BuildMsgSubscribeRequest(domain.SubscribeInput{
		Agent: agent,
		Filters: domain.SubscriptionFilters{
			Projects:        parsed.lists["project"],
			Channels:        parsed.lists["channel"],
			Tickets:         parsed.lists["ticket"],
			Kinds:           kinds,
			IncludeDirect:   !parsed.bools["no-direct"],
			IncludeReceipts: !parsed.bools["no-receipts"],
		},
	})
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	dispatcher, err := resolveMsgDispatcher(stdin, stdout, stderr, renderJSON, injected)
	if err != nil {
		return render(transportErrorResponse(err), renderJSON, stdout, stderr)
	}
	resp := dispatcher.Dispatch(ctx, daemon.WorktreeScope{}, req)
	if renderJSON || !resp.OK {
		return render(resp, renderJSON, stdout, stderr)
	}
	rec, decErr := decodeResponseData[domain.SubscriptionRecord](resp)
	if decErr != nil {
		return render(resp, false, stdout, stderr)
	}
	_, _ = fmt.Fprintf(stdout, "subscribed agent=%s direct=%v receipts=%v projects=%v channels=%v tickets=%v kinds=%v\n",
		rec.Agent, rec.Filters.IncludeDirect, rec.Filters.IncludeReceipts, rec.Filters.Projects, rec.Filters.Channels, rec.Filters.Tickets, rec.Filters.Kinds)
	return 0
}

func runMsgUnsubscribe(ctx context.Context, argv []string, scopeDir string, renderJSON bool, stdin io.Reader, stdout, stderr io.Writer, injected Dispatcher) int {
	parsed, err := parseMsgFlags(argv, map[string]bool{"as": true}, nil, nil)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	if len(parsed.positional) != 0 {
		return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: "msg unsubscribe accepts no positional arguments"}), renderJSON, stdout, stderr)
	}
	agent, err := resolveCLIBoardAgent(ctx, parsed.values["as"], scopeDir)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	req, err := core.BuildMsgUnsubscribeRequest(agent)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	dispatcher, err := resolveMsgDispatcher(stdin, stdout, stderr, renderJSON, injected)
	if err != nil {
		return render(transportErrorResponse(err), renderJSON, stdout, stderr)
	}
	resp := dispatcher.Dispatch(ctx, daemon.WorktreeScope{}, req)
	if renderJSON || !resp.OK {
		return render(resp, renderJSON, stdout, stderr)
	}
	rec, decErr := decodeResponseData[domain.SubscriptionRecord](resp)
	if decErr != nil {
		return render(resp, false, stdout, stderr)
	}
	_, _ = fmt.Fprintf(stdout, "unsubscribed agent=%s active=%v\n", rec.Agent, rec.Active)
	return 0
}

func runMsgAgents(ctx context.Context, argv []string, renderJSON bool, stdin io.Reader, stdout, stderr io.Writer, injected Dispatcher) int {
	parsed, err := parseMsgFlags(argv, map[string]bool{"project": true, "harness": true}, nil, nil)
	if err == nil && len(parsed.positional) != 0 {
		err = &domain.BoardError{Code: domain.CodeMsgInvalid, Message: "msg agents accepts no positional arguments"}
	}
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	req, err := core.BuildMsgAgentsRequest(parsed.values["project"], parsed.values["harness"])
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	dispatcher, err := resolveMsgDispatcher(stdin, stdout, stderr, renderJSON, injected)
	if err != nil {
		return render(transportErrorResponse(err), renderJSON, stdout, stderr)
	}
	resp := dispatcher.Dispatch(ctx, daemon.WorktreeScope{}, req)
	result, decErr := decodeResponseData[domain.ListAgentsResult](resp)
	if renderJSON || !resp.OK || decErr != nil {
		return render(resp, renderJSON, stdout, stderr)
	}
	switched := "on"
	if result.WakeOff {
		switched = "off"
	}
	_, _ = fmt.Fprintf(stdout, "agents=%d shown=%d wake=%s\n", result.Total, len(result.Agents), switched)
	for _, a := range result.Agents {
		lastWake := "never"
		if a.LastWake != nil {
			lastWake = wakeText(*a.LastWake)
		}
		_, _ = fmt.Fprintf(stdout, "  %s harness=%s unread=%d (direct %d) wake_via=%s last_wake=%s projects=%s last_seen=%s\n",
			a.Agent, a.Harness, a.Unread, a.UnreadDirect, cmp.Or(a.WakeVia, "none"), lastWake, strings.Join(a.Projects, ","), a.LastSeen)
	}
	return 0
}

func runMsgLs(ctx context.Context, argv []string, renderJSON bool, stdin io.Reader, stdout, stderr io.Writer, injected Dispatcher) int {
	parsed, err := parseMsgFlags(argv,
		map[string]bool{"project": true, "channel": true, "ticket": true, "from": true, "to": true, "state": true, "since": true, "limit": true},
		nil,
		map[string]bool{"full": true},
	)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	if len(parsed.positional) != 0 {
		return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: "msg ls accepts no positional arguments"}), renderJSON, stdout, stderr)
	}
	in := domain.ListMessagesInput{
		Project: parsed.values["project"],
		Channel: parsed.values["channel"],
		Ticket:  parsed.values["ticket"],
		From:    parsed.values["from"],
		To:      parsed.values["to"],
		State:   parsed.values["state"],
		Full:    parsed.bools["full"],
	}
	if rawSince := strings.TrimSpace(parsed.values["since"]); rawSince != "" {
		n, convErr := strconv.ParseInt(rawSince, 10, 64)
		if convErr != nil || n < 0 {
			return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("invalid --since %q", rawSince)}), renderJSON, stdout, stderr)
		}
		in.Since = n
	}
	if rawLimit := strings.TrimSpace(parsed.values["limit"]); rawLimit != "" {
		n, convErr := strconv.Atoi(rawLimit)
		if convErr != nil || n <= 0 {
			return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("invalid --limit %q", rawLimit)}), renderJSON, stdout, stderr)
		}
		in.Limit = n
	}
	req, err := core.BuildMsgLsRequest(in)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	dispatcher, err := resolveMsgDispatcher(stdin, stdout, stderr, renderJSON, injected)
	if err != nil {
		return render(transportErrorResponse(err), renderJSON, stdout, stderr)
	}
	resp := dispatcher.Dispatch(ctx, daemon.WorktreeScope{}, req)
	if renderJSON || !resp.OK {
		return render(resp, renderJSON, stdout, stderr)
	}
	var payload struct {
		Messages []domain.Message `json:"messages"`
	}
	if raw, err := responsePayload(resp); err == nil && json.Unmarshal(raw, &payload) == nil {
		if len(payload.Messages) == 0 {
			_, _ = fmt.Fprintln(stdout, "(no messages)")
			return 0
		}
		printNotice(resp, stdout)
		for _, m := range payload.Messages {
			renderMsgLineHuman(m, stdout)
		}
		return 0
	}
	return render(resp, false, stdout, stderr)
}

func runMsgShow(ctx context.Context, argv []string, scopeDir string, renderJSON bool, stdin io.Reader, stdout, stderr io.Writer, injected Dispatcher) int {
	parsed, err := parseMsgFlags(argv, map[string]bool{"as": true}, nil, map[string]bool{"full": true})
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	if len(parsed.positional) != 1 {
		return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: "msg show requires <msg-id>"}), renderJSON, stdout, stderr)
	}
	full := true
	if parsed.present["full"] {
		full = parsed.bools["full"]
	}
	reader, err := resolveCLIBoardAgent(ctx, parsed.values["as"], scopeDir)
	if err != nil && domain.BoardErrorCode(err) != domain.CodeMsgAgentRequired {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	req, err := core.BuildMsgShowRequest(parsed.positional[0], reader, full)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	dispatcher, err := resolveMsgDispatcher(stdin, stdout, stderr, renderJSON, injected)
	if err != nil {
		return render(transportErrorResponse(err), renderJSON, stdout, stderr)
	}
	resp := dispatcher.Dispatch(ctx, daemon.WorktreeScope{}, req)
	if renderJSON || !resp.OK {
		return render(resp, renderJSON, stdout, stderr)
	}
	m, decErr := decodeResponseData[domain.Message](resp)
	if decErr != nil {
		return render(resp, false, stdout, stderr)
	}
	printNotice(resp, stdout)
	_, _ = fmt.Fprintf(stdout, "%s seq=%d state=%s kind=%s from=%s", m.ID, m.Seq, m.State, m.Kind, m.From)
	if m.To != "" {
		_, _ = fmt.Fprintf(stdout, " to=%s", m.To)
	}
	if m.Project != "" {
		_, _ = fmt.Fprintf(stdout, " project=%s", m.Project)
	}
	if m.Channel != "" {
		_, _ = fmt.Fprintf(stdout, " channel=%s", m.Channel)
	}
	if m.Ticket != "" {
		_, _ = fmt.Fprintf(stdout, " ticket=%s", m.Ticket)
	}
	_, _ = fmt.Fprintln(stdout)
	_, _ = fmt.Fprintln(stdout, m.Body)
	for _, r := range m.ReceiptItems {
		extra := ""
		if r.Reason != "" {
			extra = " reason=" + strconv.Quote(r.Reason)
		}
		_, _ = fmt.Fprintf(stdout, "  receipt %s by=%s seq=%d%s\n", r.State, r.By, r.Seq, extra)
	}
	renderMsgReceivedHuman(m, stdout)
	return 0
}

// renderMsgReceivedHuman says who was given the message and, for a broadcast,
// who of its audience was not.
//
// covers: AIRA-435
func renderMsgReceivedHuman(m domain.Message, stdout io.Writer) {
	minute := func(at string) string { return at[:min(len(at), len("2006-01-02T15:04"))] + "Z" }
	if m.To != "" {
		at := "not yet"
		if len(m.Deliveries) > 0 {
			at = minute(m.Deliveries[0].ReceivedAt)
		}
		_, _ = fmt.Fprintf(stdout, "  received: %s\n", at)
		if m.Wake != nil {
			_, _ = fmt.Fprintf(stdout, "  wake: %s\n", wakeText(*m.Wake))
		}
		return
	}
	_, _ = fmt.Fprintf(stdout, "  audience now: %d (sessions that receive it and used the board in the last %d hours)\n", len(m.Audience), int(domain.BoardActiveWindow.Hours()))
	missing := slices.Clone(m.Audience)
	received := make([]string, len(m.Deliveries))
	for i, d := range m.Deliveries {
		received[i] = d.Agent + " " + minute(d.ReceivedAt)
		missing = slices.DeleteFunc(missing, func(agent string) bool { return agent == d.Agent })
	}
	if len(received) > 0 {
		_, _ = fmt.Fprintf(stdout, "  received by %d: %s\n", len(received), strings.Join(received, ", "))
	}
	if len(missing) > 0 {
		_, _ = fmt.Fprintf(stdout, "  not yet: %s\n", strings.Join(missing, ", "))
	}
}

func runMsgClose(ctx context.Context, argv []string, scopeDir string, renderJSON bool, stdin io.Reader, stdout, stderr io.Writer, injected Dispatcher) int {
	parsed, err := parseMsgFlags(argv, map[string]bool{"as": true}, nil, map[string]bool{"force": true})
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	if len(parsed.positional) != 1 {
		return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: "msg close requires <msg-id>"}), renderJSON, stdout, stderr)
	}
	agent, err := resolveCLIBoardAgent(ctx, parsed.values["as"], scopeDir)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	req, err := core.BuildMsgCloseRequest(domain.CloseInput{
		MsgID: parsed.positional[0],
		By:    agent,
		Force: parsed.bools["force"],
	})
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	dispatcher, err := resolveMsgDispatcher(stdin, stdout, stderr, renderJSON, injected)
	if err != nil {
		return render(transportErrorResponse(err), renderJSON, stdout, stderr)
	}
	resp := dispatcher.Dispatch(ctx, daemon.WorktreeScope{}, req)
	if renderJSON || !resp.OK {
		return render(resp, renderJSON, stdout, stderr)
	}
	res, decErr := decodeResponseData[domain.CloseResult](resp)
	if decErr != nil {
		return render(resp, false, stdout, stderr)
	}
	_, _ = fmt.Fprintf(stdout, "%s state=%s closed_by=%s\n", res.Message.ID, res.Message.State, res.Message.ClosedBy)
	return 0
}

func runMsgRedact(ctx context.Context, argv []string, scopeDir string, renderJSON bool, stdin io.Reader, stdout, stderr io.Writer, injected Dispatcher) int {
	parsed, err := parseMsgFlags(argv, map[string]bool{"as": true}, nil, nil)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	if len(parsed.positional) != 1 {
		return render(boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: "msg redact requires <msg-id>"}), renderJSON, stdout, stderr)
	}
	agent, err := resolveCLIBoardAgent(ctx, parsed.values["as"], scopeDir)
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	req, err := core.BuildMsgRedactRequest(domain.RedactInput{
		MsgID: parsed.positional[0],
		By:    agent,
	})
	if err != nil {
		return render(boardErrorResponse(err), renderJSON, stdout, stderr)
	}
	dispatcher, err := resolveMsgDispatcher(stdin, stdout, stderr, renderJSON, injected)
	if err != nil {
		return render(transportErrorResponse(err), renderJSON, stdout, stderr)
	}
	resp := dispatcher.Dispatch(ctx, daemon.WorktreeScope{}, req)
	if renderJSON || !resp.OK {
		return render(resp, renderJSON, stdout, stderr)
	}
	res, decErr := decodeResponseData[domain.RedactResult](resp)
	if decErr != nil {
		return render(resp, false, stdout, stderr)
	}
	_, _ = fmt.Fprintf(stdout, "%s state=%s\n", res.Message.ID, res.Message.State)
	return 0
}

// attachShowBoardMessages enriches an `aira show <ticket>` response with a
// compact `messages: {open, unacked, total}` badge when total > 0 (omitted when
// 0 or when the daemon does not serve board verbs), plus `message_items` when
// `--messages` was explicitly requested.
func attachShowBoardMessages(ctx context.Context, dispatcher Dispatcher, response *core.Response, includeThread bool, fieldsOption string) {
	if response == nil || !response.OK || dispatcher == nil {
		return
	}
	if !includeThread && strings.TrimSpace(fieldsOption) != "" {
		wantField := false
		for _, f := range splitComma(fieldsOption) {
			if f == "messages" {
				wantField = true
				break
			}
		}
		if !wantField {
			return
		}
	}
	raw, err := responsePayload(*response)
	if err != nil || len(raw) == 0 {
		return
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return
	}
	ticketID, _ := obj["id"].(string)
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return
	}

	changed := false
	if summaryReq, err := core.BuildMsgTicketSummaryRequest(ticketID); err == nil {
		summaryResp := dispatcher.Dispatch(ctx, daemon.WorktreeScope{}, summaryReq)
		if summaryResp.OK {
			if summary, decErr := decodeResponseData[domain.TicketThreadSummary](summaryResp); decErr == nil && summary.Total > 0 {
				obj["messages"] = domain.TicketThreadSummary{
					Open:    summary.Open,
					Unacked: summary.Unacked,
					Total:   summary.Total,
				}
				changed = true
			}
		}
	}

	if includeThread {
		if lsReq, err := core.BuildMsgLsRequest(domain.ListMessagesInput{
			Ticket: ticketID,
			State:  "all",
		}); err == nil {
			lsResp := core.MarkPeerText(lsReq.Verb, dispatcher.Dispatch(ctx, daemon.WorktreeScope{}, lsReq))
			if lsResp.OK {
				var payload struct {
					Messages []domain.Message `json:"messages"`
				}
				if lsRaw, pErr := responsePayload(lsResp); pErr == nil && json.Unmarshal(lsRaw, &payload) == nil {
					if payload.Messages == nil {
						payload.Messages = []domain.Message{}
					}
					obj["message_items"] = payload.Messages
					response.Notice = lsResp.Notice
					changed = true
				}
			}
		}
	}

	if changed {
		response.Data = obj
		response.RawData = nil
	}
}
