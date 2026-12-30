package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"aira/internal/core"
	"aira/internal/domain"
)

type msgMCPHandler func(ctx context.Context, values map[string]json.RawMessage, dispatch func(context.Context, core.Request) core.Response) (core.Response, error)

// registerMsgMCPTool registers the single folded projectless MCP tool `aira_msg`.
// It declares no `scope_dir` override (acceptsScopeDir: false) and refuses
// unattested callers without an explicit `agent` with `E_MSG_AGENT_REQUIRED`.
func registerMsgMCPTool(server *mcpServer) {
	ops := core.MsgMCPOperations()
	sort.Strings(ops)

	schema := mcpInputSchema{
		Type: "object",
		Properties: map[string]mcpProperty{
			"operation": {
				Type:        "string",
				Enum:        ops,
				Description: "Board operation: post, ack, nack, done, seen, poll, subscribe, unsubscribe, agents, ls, show, close, redact, or commit",
			},
			"agent": {
				Type:        "string",
				Description: "Caller agent identity ([A-Za-z0-9._-]{1,100}); required over MCP unless AIRA_AGENT, AIRA_CONFINE_OWNER, or an attested session env var is set",
			},
			"msg_id": {
				Type:        "string",
				Description: "Target message ID (MSG-<n>) for show, close, redact, or single receipt",
			},
			"msg_ids": {
				Type:        "array",
				Items:       map[string]string{"type": "string"},
				Description: "Batch target message IDs for ack, nack, done, or seen",
			},
			"body": {
				Type:        "string",
				Description: "Message body for post (UTF-8, <= 8192 bytes)",
			},
			"to": {
				Type:        "string",
				Description: "Recipient agent for post (operation agents lists the names), or ls filter",
			},
			"from": {
				Type:        "string",
				Description: "Sender agent filter for ls",
			},
			"all": {
				Type:        "boolean",
				Description: "On post: send to every session on this machine, once each, instead of to or project. Only for machine-wide conditions (disk, memory, an outage), not project talk",
			},
			"dry_run": {
				Type:        "boolean",
				Description: "On post: report who would receive it and store nothing",
			},
			"harness": {
				Type:        "string",
				Description: "On agents: only sessions of this harness (claude, agy, codex, opencode, or unknown for a chosen name)",
			},
			"project": {
				Type:        "string",
				Description: "Project label for post, ls or agents; a post with no to reaches the sessions working in this project",
			},
			"projects": {
				Type:        "array",
				Items:       map[string]string{"type": "string"},
				Description: "Project filter list for subscribe or poll",
			},
			"channel": {
				Type:        "string",
				Description: "Channel label for post or ls",
			},
			"channels": {
				Type:        "array",
				Items:       map[string]string{"type": "string"},
				Description: "Channel filter list for subscribe or poll",
			},
			"ticket": {
				Type:        "string",
				Description: "Ticket label for post or ls",
			},
			"tickets": {
				Type:        "array",
				Items:       map[string]string{"type": "string"},
				Description: "Ticket filter list for subscribe or poll",
			},
			"kind": {
				Type:        "string",
				Enum:        domain.AllowedMessageKindStrings(),
				Description: "Message kind for post (default: fyi)",
			},
			"kinds": {
				Type:        "array",
				Items:       map[string]string{"type": "string"},
				Description: "Message kind filter list for subscribe or poll",
			},
			"refs": {
				Type:        "array",
				Items:       map[string]string{"type": "string"},
				Description: "Optional reference tokens for post (<= 16 items)",
			},
			"ttl_seconds": {
				Type:        "integer",
				Description: "Optional relative expiry TTL in seconds for post",
			},
			"expires_at": {
				Type:        "string",
				Description: "Optional RFC 3339 UTC expiry timestamp for post",
			},
			"idempotency_key": {
				Type:        "string",
				Description: "Optional idempotency key for post (<= 256 bytes)",
			},
			"reason": {
				Type:        "string",
				Description: "Receipt reason (required for nack, optional for ack/done, forbidden for seen)",
			},
			"since": {
				Type:        "integer",
				Description: "Explicit starting sequence number for poll or ls",
			},
			"commit_seq": {
				Type:        "integer",
				Description: "Commit previous cursor sequence atomically on poll",
			},
			"auto_commit": {
				Type:        "boolean",
				Description: "Commit delivered cursor atomically on poll",
			},
			"peek": {
				Type:        "boolean",
				Description: "Inspect inbox/receipts without mutating cursor on poll",
			},
			"receipts_for": {
				Type:        "string",
				Description: "Filter poll receipts to one MSG-<n>",
			},
			"wait_ms": {
				Type:        "integer",
				Description: "Optional bounded wait duration in milliseconds on poll (0..25000); use CLI `aira msg wait` for longer waits",
			},
			"limit": {
				Type:        "integer",
				Description: "Page size limit for poll or ls (1..200)",
			},
			"full": {
				Type:        "boolean",
				Description: "Include full un-truncated message bodies on poll, ls, or show",
			},
			"include_direct": {
				Type:        "boolean",
				Description: "Include direct messages in subscribe or poll ad-hoc filters (default true)",
			},
			"include_receipts": {
				Type:        "boolean",
				Description: "Include receipts on own posts in subscribe or poll ad-hoc filters (default true)",
			},
			"state": {
				Type:        "string",
				Enum:        []string{"open", "closed", "expired", "redacted", "all"},
				Description: "State filter for ls (default open)",
			},
			"force": {
				Type:        "boolean",
				Description: "Force closing another agent's message on close",
			},
			"seq": {
				Type:        "integer",
				Description: "Sequence number to commit on commit",
			},
			"reset": {
				Type:        "boolean",
				Description: "Allow rewinding committed cursor on commit",
			},
		},
		Required: []string{"operation"},
	}

	binding := mcpToolBinding{
		tool: mcpTool{
			Name:        core.MsgMCPToolName,
			Description: "Machine-wide, out-of-git agent messageboard (post, receipts ack/nack/done/seen, poll with optional bounded wait_ms 0..25000, subscribe/unsubscribe, agents, ls, show, close, redact, commit). Projectless; requires explicit agent or attested session env.",
			InputSchema: schema,
			Annotations: mcpToolAnnotations{
				ReadOnlyHint:    false,
				DestructiveHint: false,
			},
		},
		acceptsScopeDir: false,
		msgHandler:      handleMCPMsg,
	}

	server.tools = append(server.tools, binding.tool)
	server.byName[binding.tool.Name] = binding
	sort.Slice(server.tools, func(i, j int) bool { return server.tools[i].Name < server.tools[j].Name })
}

func validateMsgMCPArguments(schema mcpInputSchema, values map[string]json.RawMessage) error {
	for name := range values {
		if _, ok := schema.Properties[name]; !ok {
			return fmt.Errorf("E_ARGUMENT_INVALID: unknown argument %q", name)
		}
	}
	for _, req := range schema.Required {
		raw, present := values[req]
		if !present || string(raw) == "null" {
			return fmt.Errorf("E_ARGUMENT_INVALID: argument %q is required", req)
		}
	}
	return nil
}

func decodeOptInt64(values map[string]json.RawMessage, name string) (*int64, error) {
	raw, ok := values[name]
	if !ok {
		return nil, nil
	}
	if string(raw) == "null" {
		return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q cannot be null", name)
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("E_ARGUMENT_INVALID: argument %q must be an integer", name)
	}
	return &v, nil
}

func resolveMCPBoardAgent(values map[string]json.RawMessage) (string, error) {
	explicit, err := decodeOptString(values, "agent")
	if err != nil {
		return "", err
	}
	return core.ResolveBoardIdentity(core.BoardIdentityInput{
		Explicit: explicit,
		Env:      os.Getenv,
		MCP:      true,
	})
}

// mcpBoardWorkspaces names the project of the server's directory, but only when
// the server's own environment identifies the session: then the server belongs
// to that session. With a caller-supplied agent it may be shared, and its
// directory says nothing about the caller.
//
// covers: AIRA-425
func mcpBoardWorkspaces(agent string) []string {
	own, err := core.ResolveBoardIdentity(core.BoardIdentityInput{Env: os.Getenv, MCP: true})
	if err != nil || own != agent {
		return nil
	}
	return boardWorkspaces(".")
}

func handleMCPMsg(ctx context.Context, values map[string]json.RawMessage, dispatch func(context.Context, core.Request) core.Response) (core.Response, error) {
	op, err := decodeOptString(values, "operation")
	if err != nil {
		return core.Response{}, err
	}
	op = strings.ToLower(strings.TrimSpace(op))
	if err := checkEnumValue("operation", op, core.MsgMCPOperations()); err != nil {
		return core.Response{}, err
	}

	send := dispatch
	dispatch = func(ctx context.Context, req core.Request) core.Response {
		return core.MarkPeerText(req.Verb, send(ctx, req))
	}

	switch op {
	case "post":
		agent, idErr := resolveMCPBoardAgent(values)
		if idErr != nil {
			return boardErrorResponse(idErr), nil
		}
		body, err := decodeOptString(values, "body")
		if err != nil {
			return core.Response{}, err
		}
		to, err := decodeOptString(values, "to")
		if err != nil {
			return core.Response{}, err
		}
		project, err := decodeOptString(values, "project")
		if err != nil {
			return core.Response{}, err
		}
		channel, err := decodeOptString(values, "channel")
		if err != nil {
			return core.Response{}, err
		}
		ticket, err := decodeOptString(values, "ticket")
		if err != nil {
			return core.Response{}, err
		}
		kind, err := decodeOptString(values, "kind")
		if err != nil {
			return core.Response{}, err
		}
		refs, err := decodeOptStringList(values, "refs")
		if err != nil {
			return core.Response{}, err
		}
		ttl, err := decodeOptInt64(values, "ttl_seconds")
		if err != nil {
			return core.Response{}, err
		}
		expiresAt, err := decodeOptString(values, "expires_at")
		if err != nil {
			return core.Response{}, err
		}
		idemKey, err := decodeOptString(values, "idempotency_key")
		if err != nil {
			return core.Response{}, err
		}
		all, err := decodeOptBool(values, "all")
		if err != nil {
			return core.Response{}, err
		}
		dryRun, err := decodeOptBool(values, "dry_run")
		if err != nil {
			return core.Response{}, err
		}
		var ttlVal int64
		if ttl != nil {
			ttlVal = *ttl
		}
		req, reqErr := core.BuildMsgPostRequest(domain.PostInput{
			From:           agent,
			To:             to,
			Project:        project,
			Channel:        channel,
			Ticket:         ticket,
			Kind:           domain.MessageKind(kind),
			Refs:           refs,
			Body:           body,
			TTLSeconds:     ttlVal,
			ExpiresAt:      expiresAt,
			IdempotencyKey: idemKey,
			All:            all != nil && *all,
			DryRun:         dryRun != nil && *dryRun,
		})
		if reqErr != nil {
			return boardErrorResponse(reqErr), nil
		}
		return dispatch(ctx, req), nil

	case "ack", "nack", "done", "seen":
		agent, idErr := resolveMCPBoardAgent(values)
		if idErr != nil {
			return boardErrorResponse(idErr), nil
		}
		msgID, err := decodeOptString(values, "msg_id")
		if err != nil {
			return core.Response{}, err
		}
		msgIDs, err := decodeOptStringList(values, "msg_ids")
		if err != nil {
			return core.Response{}, err
		}
		reason, err := decodeOptString(values, "reason")
		if err != nil {
			return core.Response{}, err
		}
		var targets []string
		if strings.TrimSpace(msgID) != "" {
			targets = append(targets, msgID)
		}
		targets = append(targets, msgIDs...)
		if len(targets) == 0 {
			return boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("operation %q requires msg_id or msg_ids", op)}), nil
		}
		items := make([]domain.ReceiptInput, len(targets))
		for i, id := range targets {
			items[i] = domain.ReceiptInput{
				MsgID:  id,
				By:     agent,
				State:  domain.ReceiptState(op),
				Reason: reason,
			}
		}
		req, reqErr := core.BuildMsgBatchReceiptRequest(items)
		if reqErr != nil {
			return boardErrorResponse(reqErr), nil
		}
		return dispatch(ctx, req), nil

	case "poll":
		agent, idErr := resolveMCPBoardAgent(values)
		if idErr != nil {
			return boardErrorResponse(idErr), nil
		}
		since, err := decodeOptInt64(values, "since")
		if err != nil {
			return core.Response{}, err
		}
		commitSeq, err := decodeOptInt64(values, "commit_seq")
		if err != nil {
			return core.Response{}, err
		}
		autoCommit, err := decodeOptBool(values, "auto_commit")
		if err != nil {
			return core.Response{}, err
		}
		peek, err := decodeOptBool(values, "peek")
		if err != nil {
			return core.Response{}, err
		}
		receiptsFor, err := decodeOptString(values, "receipts_for")
		if err != nil {
			return core.Response{}, err
		}
		limit, err := decodeOptInt64(values, "limit")
		if err != nil {
			return core.Response{}, err
		}
		full, err := decodeOptBool(values, "full")
		if err != nil {
			return core.Response{}, err
		}
		waitMS, err := decodeOptInt64(values, "wait_ms")
		if err != nil {
			return core.Response{}, err
		}
		if waitMS != nil && (*waitMS < 0 || *waitMS > domain.MaxMCPMsgWaitMS) {
			return boardErrorResponse(&domain.BoardError{
				Code:    domain.CodeMsgInvalid,
				Message: fmt.Sprintf("wait_ms %d is out of range; allowed: 0..%d (use CLI `aira msg wait` for longer waits)", *waitMS, domain.MaxMCPMsgWaitMS),
			}), nil
		}
		filters, hasFilters, err := decodeMCPFilters(values)
		if err != nil {
			return core.Response{}, err
		}
		in := domain.PollInput{
			Agent:       agent,
			Since:       since,
			CommitSeq:   commitSeq,
			AutoCommit:  autoCommit != nil && *autoCommit,
			Peek:        peek != nil && *peek,
			ReceiptsFor: receiptsFor,
			Full:        full != nil && *full,
			Workspaces:  mcpBoardWorkspaces(agent),
		}
		if limit != nil {
			in.Limit = int(*limit)
		}
		if hasFilters {
			in.Filters = &filters
		}
		req, reqErr := core.BuildMsgPollRequest(in)
		if reqErr != nil {
			return boardErrorResponse(reqErr), nil
		}
		dispatchCtx := ctx
		var cancel context.CancelFunc
		if waitMS != nil && *waitMS > 0 {
			req.Args["wait_ms"] = *waitMS
			dispatchCtx, cancel = context.WithTimeout(ctx, time.Duration(*waitMS)*time.Millisecond+3*time.Second)
			defer cancel()
		}
		return dispatch(dispatchCtx, req), nil

	case "subscribe":
		agent, idErr := resolveMCPBoardAgent(values)
		if idErr != nil {
			return boardErrorResponse(idErr), nil
		}
		filters, _, err := decodeMCPFilters(values)
		if err != nil {
			return core.Response{}, err
		}
		req, reqErr := core.BuildMsgSubscribeRequest(domain.SubscribeInput{
			Agent:   agent,
			Filters: filters,
		})
		if reqErr != nil {
			return boardErrorResponse(reqErr), nil
		}
		return dispatch(ctx, req), nil

	case "unsubscribe":
		agent, idErr := resolveMCPBoardAgent(values)
		if idErr != nil {
			return boardErrorResponse(idErr), nil
		}
		req, reqErr := core.BuildMsgUnsubscribeRequest(agent)
		if reqErr != nil {
			return boardErrorResponse(reqErr), nil
		}
		return dispatch(ctx, req), nil

	case "agents":
		project, err := decodeOptString(values, "project")
		if err != nil {
			return core.Response{}, err
		}
		harness, err := decodeOptString(values, "harness")
		if err != nil {
			return core.Response{}, err
		}
		req, reqErr := core.BuildMsgAgentsRequest(project, harness)
		if reqErr != nil {
			return boardErrorResponse(reqErr), nil
		}
		return dispatch(ctx, req), nil

	case "ls":
		project, err := decodeOptString(values, "project")
		if err != nil {
			return core.Response{}, err
		}
		channel, err := decodeOptString(values, "channel")
		if err != nil {
			return core.Response{}, err
		}
		ticket, err := decodeOptString(values, "ticket")
		if err != nil {
			return core.Response{}, err
		}
		from, err := decodeOptString(values, "from")
		if err != nil {
			return core.Response{}, err
		}
		to, err := decodeOptString(values, "to")
		if err != nil {
			return core.Response{}, err
		}
		state, err := decodeOptString(values, "state")
		if err != nil {
			return core.Response{}, err
		}
		since, err := decodeOptInt64(values, "since")
		if err != nil {
			return core.Response{}, err
		}
		limit, err := decodeOptInt64(values, "limit")
		if err != nil {
			return core.Response{}, err
		}
		full, err := decodeOptBool(values, "full")
		if err != nil {
			return core.Response{}, err
		}
		in := domain.ListMessagesInput{
			Project: project,
			Channel: channel,
			Ticket:  ticket,
			From:    from,
			To:      to,
			State:   state,
			Full:    full != nil && *full,
		}
		if since != nil {
			in.Since = *since
		}
		if limit != nil {
			in.Limit = int(*limit)
		}
		req, reqErr := core.BuildMsgLsRequest(in)
		if reqErr != nil {
			return boardErrorResponse(reqErr), nil
		}
		return dispatch(ctx, req), nil

	case "show":
		msgID, err := decodeOptString(values, "msg_id")
		if err != nil {
			return core.Response{}, err
		}
		full, err := decodeOptBool(values, "full")
		if err != nil {
			return core.Response{}, err
		}
		fullVal := true
		if full != nil {
			fullVal = *full
		}
		req, reqErr := core.BuildMsgShowRequest(msgID, fullVal)
		if reqErr != nil {
			return boardErrorResponse(reqErr), nil
		}
		return dispatch(ctx, req), nil

	case "close":
		agent, idErr := resolveMCPBoardAgent(values)
		if idErr != nil {
			return boardErrorResponse(idErr), nil
		}
		msgID, err := decodeOptString(values, "msg_id")
		if err != nil {
			return core.Response{}, err
		}
		force, err := decodeOptBool(values, "force")
		if err != nil {
			return core.Response{}, err
		}
		req, reqErr := core.BuildMsgCloseRequest(domain.CloseInput{
			MsgID: msgID,
			By:    agent,
			Force: force != nil && *force,
		})
		if reqErr != nil {
			return boardErrorResponse(reqErr), nil
		}
		return dispatch(ctx, req), nil

	case "redact":
		agent, idErr := resolveMCPBoardAgent(values)
		if idErr != nil {
			return boardErrorResponse(idErr), nil
		}
		msgID, err := decodeOptString(values, "msg_id")
		if err != nil {
			return core.Response{}, err
		}
		req, reqErr := core.BuildMsgRedactRequest(domain.RedactInput{
			MsgID: msgID,
			By:    agent,
		})
		if reqErr != nil {
			return boardErrorResponse(reqErr), nil
		}
		return dispatch(ctx, req), nil

	case "commit":
		agent, idErr := resolveMCPBoardAgent(values)
		if idErr != nil {
			return boardErrorResponse(idErr), nil
		}
		seq, err := decodeOptInt64(values, "seq")
		if err != nil {
			return core.Response{}, err
		}
		if seq == nil {
			return boardErrorResponse(&domain.BoardError{Code: domain.CodeMsgInvalid, Message: "operation \"commit\" requires seq"}), nil
		}
		reset, err := decodeOptBool(values, "reset")
		if err != nil {
			return core.Response{}, err
		}
		req, reqErr := core.BuildMsgCommitRequest(domain.CommitCursorInput{
			Agent: agent,
			Seq:   *seq,
			Reset: reset != nil && *reset,
		})
		if reqErr != nil {
			return boardErrorResponse(reqErr), nil
		}
		return dispatch(ctx, req), nil
	}

	return core.Response{}, fmt.Errorf("E_ARGUMENT_INVALID: unknown operation %q", op)
}

func decodeMCPFilters(values map[string]json.RawMessage) (domain.SubscriptionFilters, bool, error) {
	filters := domain.DefaultSubscriptionFilters()
	hasAny := false

	if _, ok := values["projects"]; ok {
		hasAny = true
		v, err := decodeOptStringList(values, "projects")
		if err != nil {
			return filters, false, err
		}
		filters.Projects = v
	}
	if _, ok := values["project"]; ok {
		hasAny = true
		v, err := decodeOptString(values, "project")
		if err != nil {
			return filters, false, err
		}
		if strings.TrimSpace(v) != "" {
			filters.Projects = append(filters.Projects, v)
		}
	}
	if _, ok := values["channels"]; ok {
		hasAny = true
		v, err := decodeOptStringList(values, "channels")
		if err != nil {
			return filters, false, err
		}
		filters.Channels = v
	}
	if _, ok := values["channel"]; ok {
		hasAny = true
		v, err := decodeOptString(values, "channel")
		if err != nil {
			return filters, false, err
		}
		if strings.TrimSpace(v) != "" {
			filters.Channels = append(filters.Channels, v)
		}
	}
	if _, ok := values["tickets"]; ok {
		hasAny = true
		v, err := decodeOptStringList(values, "tickets")
		if err != nil {
			return filters, false, err
		}
		filters.Tickets = v
	}
	if _, ok := values["ticket"]; ok {
		hasAny = true
		v, err := decodeOptString(values, "ticket")
		if err != nil {
			return filters, false, err
		}
		if strings.TrimSpace(v) != "" {
			filters.Tickets = append(filters.Tickets, v)
		}
	}
	if _, ok := values["kinds"]; ok {
		hasAny = true
		v, err := decodeOptStringList(values, "kinds")
		if err != nil {
			return filters, false, err
		}
		for _, k := range v {
			filters.Kinds = append(filters.Kinds, domain.MessageKind(k))
		}
	}
	if _, ok := values["kind"]; ok {
		hasAny = true
		v, err := decodeOptString(values, "kind")
		if err != nil {
			return filters, false, err
		}
		if strings.TrimSpace(v) != "" {
			filters.Kinds = append(filters.Kinds, domain.MessageKind(v))
		}
	}
	if b, err := decodeOptBool(values, "include_direct"); err != nil {
		return filters, false, err
	} else if b != nil {
		hasAny = true
		filters.IncludeDirect = *b
	}
	if b, err := decodeOptBool(values, "include_receipts"); err != nil {
		return filters, false, err
	} else if b != nil {
		hasAny = true
		filters.IncludeReceipts = *b
	}
	return filters, hasAny, nil
}
