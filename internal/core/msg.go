package core

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"aira/internal/domain"
	"aira/internal/runner"
)

// Daemon verb names for the AIRA global agent messageboard (`aira msg`).
const (
	VerbMsgPost          = "msg-post"
	VerbMsgReceipt       = "msg-receipt"
	VerbMsgPoll          = "msg-poll"
	VerbMsgWait          = "msg-wait"
	VerbMsgCommit        = "msg-commit"
	VerbMsgSubscribe     = "msg-subscribe"
	VerbMsgUnsubscribe   = "msg-unsubscribe"
	VerbMsgLs            = "msg-ls"
	VerbMsgShow          = "msg-show"
	VerbMsgClose         = "msg-close"
	VerbMsgRedact        = "msg-redact"
	VerbMsgTicketSummary = "msg-ticket-summary"
)

// MsgMCPToolName is the single folded projectless MCP tool name for the board.
const MsgMCPToolName = "aira_msg"

var msgDaemonVerbs = map[string]bool{
	VerbMsgPost:          true,
	VerbMsgReceipt:       true,
	VerbMsgPoll:          true,
	VerbMsgWait:          true,
	VerbMsgCommit:        true,
	VerbMsgSubscribe:     true,
	VerbMsgUnsubscribe:   true,
	VerbMsgLs:            true,
	VerbMsgShow:          true,
	VerbMsgClose:         true,
	VerbMsgRedact:        true,
	VerbMsgTicketSummary: true,
}

var msgSubverbs = []string{
	"post",
	"ack",
	"nack",
	"done",
	"seen",
	"poll",
	"wait",
	"subscribe",
	"unsubscribe",
	"ls",
	"show",
	"close",
	"redact",
	"commit",
	"hook-check",
}

var msgMCPOperations = []string{
	"post",
	"ack",
	"nack",
	"done",
	"seen",
	"poll",
	"subscribe",
	"unsubscribe",
	"ls",
	"show",
	"close",
	"redact",
	"commit",
}

// IsMsgDaemonVerb reports whether verb is one of the projectless board daemon verbs.
func IsMsgDaemonVerb(verb string) bool {
	return msgDaemonVerbs[strings.ToLower(strings.TrimSpace(verb))]
}

// MsgSubverbs returns all supported CLI `aira msg <subverb>` names.
func MsgSubverbs() []string {
	return append([]string(nil), msgSubverbs...)
}

// MsgMCPOperations returns all supported `aira_msg` MCP `operation` values.
func MsgMCPOperations() []string {
	return append([]string(nil), msgMCPOperations...)
}

// BoardIdentityInput supplies the candidate sources for unified board identity
// resolution across CLI, MCP, and `aira msg hook-check`.
type BoardIdentityInput struct {
	Explicit   string
	Env        func(string) string
	Harness    string
	StdinID    string
	WorktreeID string
	MCP        bool
}

// ResolveBoardIdentity resolves the caller's board identity using the unified
// precedence chain:
//  1. Explicit `--as` / MCP `agent`
//  2. `AIRA_AGENT`
//  3. `AIRA_CONFINE_OWNER` (valid non-`@` value under ValidateConfineIdentity)
//  4. Attested harness session ID (`cc-<id>`, `agy-<id>`, `codex-<id>`, `oc-<id>`)
//  5. CLI-only unambiguous `project.WorktreeID`
//
// Over MCP, step 5 is forbidden and an unresolved caller fails closed with
// `E_MSG_AGENT_REQUIRED`.
func ResolveBoardIdentity(in BoardIdentityInput) (string, error) {
	getenv := in.Env
	if getenv == nil {
		getenv = os.Getenv
	}

	if explicit := strings.TrimSpace(in.Explicit); explicit != "" {
		if err := runner.ValidateConfineIdentity(explicit); err != nil {
			return "", &domain.BoardError{
				Code:    domain.CodeMsgInvalid,
				Message: fmt.Sprintf("agent %q: %v", explicit, err),
			}
		}
		return explicit, nil
	}

	if envAgent := strings.TrimSpace(getenv("AIRA_AGENT")); envAgent != "" {
		if err := runner.ValidateConfineIdentity(envAgent); err == nil {
			return envAgent, nil
		} else if !strings.HasPrefix(envAgent, runner.ConfineInferredOwnerPrefix) {
			return "", &domain.BoardError{
				Code:    domain.CodeMsgInvalid,
				Message: fmt.Sprintf("AIRA_AGENT %q: %v", envAgent, err),
			}
		}
	}

	// Spec §3: inferred `@...` owners fail ValidateConfineIdentity and fall through.
	if confineOwner := strings.TrimSpace(getenv("AIRA_CONFINE_OWNER")); confineOwner != "" {
		if err := runner.ValidateConfineIdentity(confineOwner); err == nil {
			return confineOwner, nil
		}
	}

	if sessionID, ok := resolveAttestedSessionIdentity(getenv, strings.ToLower(strings.TrimSpace(in.Harness)), in.StdinID); ok {
		return sessionID, nil
	}

	if !in.MCP {
		if wt := strings.TrimSpace(in.WorktreeID); wt != "" {
			if err := runner.ValidateConfineIdentity(wt); err == nil {
				return wt, nil
			}
		}
		return "", &domain.BoardError{
			Code:    domain.CodeMsgAgentRequired,
			Message: "agent identity could not be resolved; pass --as <agent> or set AIRA_AGENT / AIRA_CONFINE_OWNER",
		}
	}

	return "", &domain.BoardError{
		Code:    domain.CodeMsgAgentRequired,
		Message: "agent identity is required over MCP; pass agent or run with AIRA_AGENT, AIRA_CONFINE_OWNER, or an attested session env var",
	}
}

func resolveAttestedSessionIdentity(getenv func(string) string, harness, stdinID string) (string, bool) {
	type probe struct {
		harness string
		prefix  string
		envVars []string
	}
	probes := []probe{
		{harness: "claude", prefix: "cc-", envVars: []string{"CLAUDE_CODE_SESSION_ID"}},
		{harness: "agy", prefix: "agy-", envVars: []string{"ANTIGRAVITY_CONVERSATION_ID"}},
		{harness: "codex", prefix: "codex-", envVars: []string{"CODEX_THREAD_ID", "CODEX_SESSION_ID"}},
		{harness: "opencode", prefix: "oc-", envVars: []string{"OPENCODE_SESSION_ID"}},
	}

	checkProbe := func(p probe, useStdin bool) (string, bool) {
		for _, envVar := range p.envVars {
			if candidate, ok := FormatBoardSessionIdentity(p.prefix, getenv(envVar)); ok {
				return candidate, true
			}
		}
		if useStdin {
			if candidate, ok := FormatBoardSessionIdentity(p.prefix, stdinID); ok {
				return candidate, true
			}
		}
		return "", false
	}

	if harness != "" {
		for _, p := range probes {
			if p.harness == harness {
				if candidate, ok := checkProbe(p, true); ok {
					return candidate, true
				}
			}
		}
	}
	for _, p := range probes {
		if p.harness == harness {
			continue
		}
		if candidate, ok := checkProbe(p, false); ok {
			return candidate, true
		}
	}
	return "", false
}

// FormatBoardSessionIdentity formats an attested session ID into `<prefix><sanitized>`
// truncated to <= 100 bytes and validated with runner.ValidateConfineIdentity.
func FormatBoardSessionIdentity(prefix, raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if prefix == runner.ConfineSessionOwnerPrefix {
		if owner, ok := runner.ConfineSessionOwner(trimmed); ok {
			return owner, true
		}
	}
	var b strings.Builder
	hasAlphaNum := false
	for _, r := range trimmed {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			hasAlphaNum = true
			b.WriteRune(r)
			continue
		}
		if r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('-')
	}
	if !hasAlphaNum {
		return "", false
	}
	sanitized := strings.Trim(b.String(), "-.")
	if sanitized == "" {
		return "", false
	}
	candidate := prefix + sanitized
	if len(candidate) > domain.MaxMsgIdentityBytes {
		candidate = candidate[:domain.MaxMsgIdentityBytes]
	}
	if err := runner.ValidateConfineIdentity(candidate); err != nil {
		return "", false
	}
	return candidate, true
}

func structToRequestArgs(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var args map[string]any
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	if args == nil {
		args = map[string]any{}
	}
	return args, nil
}

// BuildMsgPostRequest validates and builds a `msg-post` daemon request.
func BuildMsgPostRequest(in domain.PostInput) (Request, error) {
	norm, err := in.Normalised()
	if err != nil {
		return Request{}, err
	}
	args, err := structToRequestArgs(norm)
	if err != nil {
		return Request{}, err
	}
	return Request{Verb: VerbMsgPost, Args: args}, nil
}

// BuildMsgReceiptRequest validates and builds a single `msg-receipt` daemon request.
func BuildMsgReceiptRequest(in domain.ReceiptInput) (Request, error) {
	in.MsgID = strings.TrimSpace(in.MsgID)
	in.By = strings.TrimSpace(in.By)
	in.Reason = strings.TrimSpace(in.Reason)
	if err := in.Validate(); err != nil {
		return Request{}, err
	}
	if in.State == domain.ReceiptStateNacked && in.Reason == "" {
		return Request{}, &domain.BoardError{
			Code:    domain.CodeMsgReasonRequired,
			Message: "nack requires a non-empty --reason",
		}
	}
	if in.State == domain.ReceiptStateSeen && in.Reason != "" {
		return Request{}, &domain.BoardError{
			Code:    domain.CodeMsgInvalid,
			Message: "seen does not accept --reason",
		}
	}
	args, err := structToRequestArgs(in)
	if err != nil {
		return Request{}, err
	}
	return Request{Verb: VerbMsgReceipt, Args: args}, nil
}

// BuildMsgBatchReceiptRequest validates and builds a single or batched `msg-receipt`
// daemon request. A 1-element slice produces a standard single-receipt request;
// >1 elements encode `{"items": [...]}`.
func BuildMsgBatchReceiptRequest(items []domain.ReceiptInput) (Request, error) {
	if len(items) == 0 {
		return Request{}, &domain.BoardError{
			Code:    domain.CodeMsgInvalid,
			Message: "at least one message ID is required",
		}
	}
	if len(items) == 1 {
		return BuildMsgReceiptRequest(items[0])
	}
	normalised := make([]domain.ReceiptInput, len(items))
	for i, item := range items {
		item.MsgID = strings.TrimSpace(item.MsgID)
		item.By = strings.TrimSpace(item.By)
		item.Reason = strings.TrimSpace(item.Reason)
		if err := item.Validate(); err != nil {
			return Request{}, err
		}
		if item.State == domain.ReceiptStateNacked && item.Reason == "" {
			return Request{}, &domain.BoardError{
				Code:    domain.CodeMsgReasonRequired,
				Message: "nack requires a non-empty --reason",
			}
		}
		if item.State == domain.ReceiptStateSeen && item.Reason != "" {
			return Request{}, &domain.BoardError{
				Code:    domain.CodeMsgInvalid,
				Message: "seen does not accept --reason",
			}
		}
		normalised[i] = item
	}
	args, err := structToRequestArgs(struct {
		Items []domain.ReceiptInput `json:"items"`
	}{Items: normalised})
	if err != nil {
		return Request{}, err
	}
	return Request{Verb: VerbMsgReceipt, Args: args}, nil
}

// BuildMsgPollRequest validates and builds a `msg-poll` daemon request.
func BuildMsgPollRequest(in domain.PollInput) (Request, error) {
	in.Agent = strings.TrimSpace(in.Agent)
	in.ReceiptsFor = strings.TrimSpace(in.ReceiptsFor)
	if err := in.Validate(); err != nil {
		return Request{}, err
	}
	args, err := structToRequestArgs(in)
	if err != nil {
		return Request{}, err
	}
	return Request{Verb: VerbMsgPoll, Args: args}, nil
}

// BuildMsgWaitRequest validates and builds a `msg-wait` daemon request.
func BuildMsgWaitRequest(in domain.PollInput, timeoutMS int64) (Request, error) {
	if timeoutMS < 0 {
		return Request{}, &domain.BoardError{
			Code:    domain.CodeMsgInvalid,
			Message: fmt.Sprintf("wait timeout_ms %d must be non-negative", timeoutMS),
		}
	}
	req, err := BuildMsgPollRequest(in)
	if err != nil {
		return Request{}, err
	}
	req.Verb = VerbMsgWait
	if timeoutMS > 0 {
		req.Args["timeout_ms"] = timeoutMS
	}
	return req, nil
}

// BuildMsgCommitRequest validates and builds a `msg-commit` daemon request.
func BuildMsgCommitRequest(in domain.CommitCursorInput) (Request, error) {
	in.Agent = strings.TrimSpace(in.Agent)
	if err := in.Validate(); err != nil {
		return Request{}, err
	}
	args, err := structToRequestArgs(in)
	if err != nil {
		return Request{}, err
	}
	return Request{Verb: VerbMsgCommit, Args: args}, nil
}

// BuildMsgSubscribeRequest validates and builds a `msg-subscribe` daemon request.
func BuildMsgSubscribeRequest(in domain.SubscribeInput) (Request, error) {
	in.Agent = strings.TrimSpace(in.Agent)
	if err := in.Validate(); err != nil {
		return Request{}, err
	}
	normFilters, err := in.Filters.Normalised()
	if err != nil {
		return Request{}, err
	}
	in.Filters = normFilters
	args, err := structToRequestArgs(in)
	if err != nil {
		return Request{}, err
	}
	return Request{Verb: VerbMsgSubscribe, Args: args}, nil
}

// BuildMsgUnsubscribeRequest validates and builds a `msg-unsubscribe` daemon request.
func BuildMsgUnsubscribeRequest(agent string) (Request, error) {
	agent = strings.TrimSpace(agent)
	if err := domain.RequireBoardAgent(agent); err != nil {
		return Request{}, err
	}
	return Request{Verb: VerbMsgUnsubscribe, Args: map[string]any{"agent": agent}}, nil
}

// BuildMsgLsRequest validates and builds a `msg-ls` daemon request.
func BuildMsgLsRequest(in domain.ListMessagesInput) (Request, error) {
	in.Project = strings.TrimSpace(in.Project)
	in.Channel = strings.TrimSpace(in.Channel)
	in.Ticket = strings.TrimSpace(in.Ticket)
	in.From = strings.TrimSpace(in.From)
	in.To = strings.TrimSpace(in.To)
	in.State = strings.ToLower(strings.TrimSpace(in.State))
	if err := in.Validate(); err != nil {
		return Request{}, err
	}
	args, err := structToRequestArgs(in)
	if err != nil {
		return Request{}, err
	}
	return Request{Verb: VerbMsgLs, Args: args}, nil
}

// BuildMsgShowRequest validates and builds a `msg-show` daemon request.
func BuildMsgShowRequest(msgID string, full bool) (Request, error) {
	msgID = strings.TrimSpace(msgID)
	if err := domain.ValidateMessageID(msgID); err != nil {
		return Request{}, err
	}
	args := map[string]any{"msg_id": msgID}
	if full {
		args["full"] = true
	}
	return Request{Verb: VerbMsgShow, Args: args}, nil
}

// BuildMsgCloseRequest validates and builds a `msg-close` daemon request.
func BuildMsgCloseRequest(in domain.CloseInput) (Request, error) {
	in.MsgID = strings.TrimSpace(in.MsgID)
	in.By = strings.TrimSpace(in.By)
	if err := in.Validate(); err != nil {
		return Request{}, err
	}
	args, err := structToRequestArgs(in)
	if err != nil {
		return Request{}, err
	}
	return Request{Verb: VerbMsgClose, Args: args}, nil
}

// BuildMsgRedactRequest validates and builds a `msg-redact` daemon request.
func BuildMsgRedactRequest(in domain.RedactInput) (Request, error) {
	in.MsgID = strings.TrimSpace(in.MsgID)
	in.By = strings.TrimSpace(in.By)
	if err := in.Validate(); err != nil {
		return Request{}, err
	}
	args, err := structToRequestArgs(in)
	if err != nil {
		return Request{}, err
	}
	return Request{Verb: VerbMsgRedact, Args: args}, nil
}

// BuildMsgTicketSummaryRequest validates and builds a `msg-ticket-summary` daemon request.
func BuildMsgTicketSummaryRequest(ticketID string) (Request, error) {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return Request{}, &domain.BoardError{
			Code:    domain.CodeMsgInvalid,
			Message: "ticket ID is required",
		}
	}
	if err := domain.ValidateBoardLabel("ticket", ticketID); err != nil {
		return Request{}, err
	}
	return Request{Verb: VerbMsgTicketSummary, Args: map[string]any{"ticket": ticketID}}, nil
}
