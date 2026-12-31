package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/domain"
	"aira/internal/runner"
	"aira/internal/store"
)

// MsgListResponse is the wire response for `msg-ls`.
type MsgListResponse struct {
	Messages []domain.Message `json:"messages"`
}

// MsgReceiptBatchResponse is the wire response for batch `msg-receipt`.
type MsgReceiptBatchResponse struct {
	Results []domain.ReceiptResult `json:"results"`
}

func isBoardVerb(verb string) bool {
	return core.IsMsgDaemonVerb(verb)
}

func boardVerbNeedsPeerCancel(verb string, args map[string]any) bool {
	if verb == "msg-wait" {
		return true
	}
	if verb == "msg-poll" {
		if raw, ok := args["wait_ms"]; ok && raw != nil {
			return true
		}
	}
	return false
}

func (s *Server) boardStore() (domain.BoardStore, bool) {
	if s.BoardStore != nil {
		return s.BoardStore, true
	}
	if s.db != nil {
		return s.db, true
	}
	return nil, false
}

func (s *Server) resolvedMsgWaitSlots() chan struct{} {
	s.mu.Lock()
	if s.msgWaitSlots == nil {
		s.msgWaitSlots = make(chan struct{}, domain.MaxMsgWaitSlots)
	}
	slots := s.msgWaitSlots
	s.mu.Unlock()
	return slots
}

// serveBoard answers one board request. The returned function must be told
// whether the answer was written: what a session was told depends on it.
func (s *Server) serveBoard(ctx context.Context, verb string, args map[string]any) (core.Response, func(written bool)) {
	switch {
	case verb == core.VerbMsgHookCheck:
		return s.boardHookCheck(ctx, args)
	case verb == core.VerbMsgWakeDue:
		return s.boardWakeDue(ctx, args)
	case verb == core.VerbMsgWait && !scopedWait(args):
		return s.boardWait(ctx, args)
	}
	return s.handleBoardRequest(ctx, verb, args), func(bool) {}
}

// scopedWait reports whether the caller of msg-wait asks for a view of its own,
// which returns messages. Without one a wait only wakes.
func scopedWait(args map[string]any) bool {
	var in domain.PollInput
	return decodeBoardArgs(args, &in) == nil && in.Scoped()
}

// handleBoardRequest dispatches projectless `msg-*` verbs without calling
// storeForScope, so global messageboard operations work from any directory or
// repository.
func (s *Server) handleBoardRequest(ctx context.Context, verb string, args map[string]any) core.Response {
	bs, ok := s.boardStore()
	if !ok {
		return boardErrorResponse(CodeUnavailable, CodeUnavailable+": board store is unavailable")
	}
	switch verb {
	case "msg-post":
		return s.handleBoardPost(ctx, bs, args)
	case "msg-receipt":
		return s.handleBoardReceipt(ctx, bs, args)
	case "msg-poll":
		return s.handleBoardPoll(ctx, bs, args)
	case "msg-wait":
		return s.handleBoardWait(ctx, bs, args)
	case "msg-subscribe":
		return s.handleBoardSubscribe(ctx, bs, args)
	case "msg-unsubscribe":
		return s.handleBoardUnsubscribe(ctx, bs, args)
	case "msg-agents":
		return s.handleBoardAgents(ctx, bs, args)
	case "msg-ls":
		return s.handleBoardList(ctx, bs, args)
	case "msg-show":
		return s.handleBoardShow(ctx, bs, args)
	case "msg-close":
		return s.handleBoardClose(ctx, bs, args)
	case "msg-redact":
		return s.handleBoardRedact(ctx, bs, args)
	case core.VerbMsgWakeSwitch:
		return s.handleBoardWakeSwitch(ctx, bs, args)
	case "msg-ticket-summary":
		return s.handleBoardTicketSummary(ctx, bs, args)
	default:
		return boardErrorResponse(CodeProtocol, fmt.Sprintf("%s: unknown board verb %q", CodeProtocol, verb))
	}
}

func (s *Server) handleBoardPost(ctx context.Context, bs domain.BoardStore, args map[string]any) core.Response {
	var input domain.PostInput
	if err := decodeBoardArgs(args, &input); err != nil {
		return boardStoreErrorResponse(err)
	}
	norm, err := input.Normalised()
	if err != nil {
		return boardStoreErrorResponse(err)
	}
	res, err := bs.PostMessage(ctx, norm)
	if err != nil {
		return boardStoreErrorResponse(err)
	}
	if !res.Idempotent && !res.DryRun {
		s.boardNotifier.Notify()
	}
	if to := res.Message.To; to != "" && !res.DryRun {
		wake := s.wakeBoardAgent(ctx, bs, to)
		res.Wake = &wake
		if wake.Result == domain.WakeNotWoken && wake.At == "" {
			s.countBoardWake(to, wake.Result) // refused without an attempt
		}
		// A name nobody has used says so already.
		if res.Warning == "" {
			res.Warning = domain.WakeWarning(to, wake)
		}
	}
	resp := core.Response{OK: true, Code: "OK", Data: res}
	if res.Warning != "" {
		resp.Warnings = []string{res.Warning}
	}
	return resp
}

func (s *Server) handleBoardReceipt(ctx context.Context, bs domain.BoardStore, args map[string]any) core.Response {
	if _, hasItems := args["items"]; hasItems {
		var batch struct {
			Items []domain.ReceiptInput `json:"items"`
		}
		if err := decodeBoardArgs(args, &batch); err != nil {
			return boardStoreErrorResponse(err)
		}
		return s.executeReceiptBatch(ctx, bs, batch.Items)
	}
	if _, hasMsgIDs := args["msg_ids"]; hasMsgIDs {
		var batch struct {
			MsgIDs []string            `json:"msg_ids"`
			By     string              `json:"by"`
			State  domain.ReceiptState `json:"state"`
			Reason string              `json:"reason,omitempty"`
		}
		if err := decodeBoardArgs(args, &batch); err != nil {
			return boardStoreErrorResponse(err)
		}
		items := make([]domain.ReceiptInput, 0, len(batch.MsgIDs))
		for _, id := range batch.MsgIDs {
			items = append(items, domain.ReceiptInput{
				MsgID:  id,
				By:     batch.By,
				State:  batch.State,
				Reason: batch.Reason,
			})
		}
		return s.executeReceiptBatch(ctx, bs, items)
	}

	var input domain.ReceiptInput
	if err := decodeBoardArgs(args, &input); err != nil {
		return boardStoreErrorResponse(err)
	}
	if err := input.Validate(); err != nil {
		return boardStoreErrorResponse(err)
	}
	res, err := bs.RecordReceipt(ctx, input)
	if err != nil {
		return boardStoreErrorResponse(err)
	}
	s.receiptsStored(ctx, bs, []domain.ReceiptResult{res})
	return core.Response{OK: true, Code: "OK", Data: res}
}

// receiptsStored tells the waits, and wakes the senders whose message was refused
// or finished: a stopped sender may wait for just that.
func (s *Server) receiptsStored(ctx context.Context, bs domain.BoardStore, results []domain.ReceiptResult) {
	news := false
	wake := map[string]bool{}
	for _, res := range results {
		if res.Idempotent {
			continue
		}
		news = true
		if res.Receipt.State != domain.ReceiptStateNacked && res.Receipt.State != domain.ReceiptStateDone {
			continue
		}
		if msg, err := bs.GetMessage(ctx, res.Receipt.MsgID, "", false); err == nil {
			wake[msg.From] = true
		}
	}
	if news {
		s.boardNotifier.Notify()
	}
	for sender := range wake {
		s.wakeBoardAgent(ctx, bs, sender)
	}
}

func (s *Server) executeReceiptBatch(ctx context.Context, bs domain.BoardStore, items []domain.ReceiptInput) core.Response {
	if len(items) == 0 {
		return boardErrorResponse(domain.CodeMsgInvalid, "receipt batch must contain at least one item")
	}
	for _, item := range items {
		if err := item.Validate(); err != nil {
			return boardStoreErrorResponse(err)
		}
	}
	results, err := bs.RecordReceiptBatch(ctx, items)
	if err != nil {
		return boardStoreErrorResponse(err)
	}
	s.receiptsStored(ctx, bs, results)
	return core.Response{OK: true, Code: "OK", Data: MsgReceiptBatchResponse{Results: results}}
}

func (s *Server) handleBoardPoll(ctx context.Context, bs domain.BoardStore, args map[string]any) core.Response {
	var req struct {
		domain.PollInput
		WaitMS int64 `json:"wait_ms,omitempty"`
	}
	if err := decodeBoardArgs(args, &req); err != nil {
		return boardStoreErrorResponse(err)
	}
	if req.WaitMS < 0 || req.WaitMS > domain.MaxMCPMsgWaitMS {
		return boardErrorResponse(domain.CodeMsgInvalid, fmt.Sprintf("poll wait_ms %d is out of range; allowed: 0..%d", req.WaitMS, domain.MaxMCPMsgWaitMS))
	}
	if err := req.PollInput.Validate(); err != nil {
		return boardStoreErrorResponse(err)
	}
	if req.WaitMS > 0 {
		return s.runBoardWait(ctx, bs, req.PollInput, time.Duration(req.WaitMS)*time.Millisecond, WaitTimeoutEmptyOK)
	}
	res, err := bs.PollBoard(ctx, req.PollInput)
	if err != nil {
		return boardStoreErrorResponse(err)
	}
	return core.Response{OK: true, Code: "OK", Data: normalizePollResult(res)}
}

func (s *Server) handleBoardWait(ctx context.Context, bs domain.BoardStore, args map[string]any) core.Response {
	var req struct {
		domain.PollInput
		TimeoutMS *int64 `json:"timeout_ms,omitempty"`
		WaitMS    *int64 `json:"wait_ms,omitempty"`
	}
	if err := decodeBoardArgs(args, &req); err != nil {
		return boardStoreErrorResponse(err)
	}
	var timeoutMS int64
	if req.TimeoutMS != nil {
		timeoutMS = *req.TimeoutMS
	} else if req.WaitMS != nil {
		timeoutMS = *req.WaitMS
	}
	if timeoutMS < 0 {
		return boardErrorResponse(domain.CodeMsgInvalid, fmt.Sprintf("wait timeout_ms %d must be non-negative", timeoutMS))
	}
	if timeoutMS > math.MaxInt64/int64(time.Millisecond) {
		return boardErrorResponse(domain.CodeMsgInvalid, fmt.Sprintf("wait timeout_ms %d overflows duration", timeoutMS))
	}
	if err := req.PollInput.Validate(); err != nil {
		return boardStoreErrorResponse(err)
	}
	return s.runBoardWait(ctx, bs, req.PollInput, time.Duration(timeoutMS)*time.Millisecond, WaitTimeoutError)
}

func (s *Server) handleBoardSubscribe(ctx context.Context, bs domain.BoardStore, args map[string]any) core.Response {
	input := domain.SubscribeInput{
		Filters: domain.DefaultSubscriptionFilters(),
	}
	if _, hasFilters := args["filters"]; hasFilters {
		if err := decodeBoardArgs(args, &input); err != nil {
			return boardStoreErrorResponse(err)
		}
	} else {
		flat := struct {
			Agent string `json:"agent"`
			domain.SubscriptionFilters
		}{
			SubscriptionFilters: domain.DefaultSubscriptionFilters(),
		}
		if err := decodeBoardArgs(args, &flat); err != nil {
			return boardStoreErrorResponse(err)
		}
		input = domain.SubscribeInput{
			Agent:   flat.Agent,
			Filters: flat.SubscriptionFilters,
		}
	}
	if err := input.Validate(); err != nil {
		return boardStoreErrorResponse(err)
	}
	res, err := bs.Subscribe(ctx, input)
	if err != nil {
		return boardStoreErrorResponse(err)
	}
	s.boardNotifier.Notify()
	return core.Response{OK: true, Code: "OK", Data: res}
}

func (s *Server) handleBoardUnsubscribe(ctx context.Context, bs domain.BoardStore, args map[string]any) core.Response {
	var req struct {
		Agent string `json:"agent"`
	}
	if err := decodeBoardArgs(args, &req); err != nil {
		return boardStoreErrorResponse(err)
	}
	agent := strings.TrimSpace(req.Agent)
	if err := domain.RequireBoardAgent(agent); err != nil {
		return boardStoreErrorResponse(err)
	}
	res, err := bs.Unsubscribe(ctx, agent)
	if err != nil {
		return boardStoreErrorResponse(err)
	}
	s.boardNotifier.Notify()
	return core.Response{OK: true, Code: "OK", Data: res}
}

func (s *Server) handleBoardAgents(ctx context.Context, bs domain.BoardStore, args map[string]any) core.Response {
	var req struct {
		Project string `json:"project"`
		Harness string `json:"harness"`
	}
	if err := decodeBoardArgs(args, &req); err != nil {
		return boardStoreErrorResponse(err)
	}
	res, err := bs.ListAgents(ctx, req.Project, req.Harness)
	if err != nil {
		return boardStoreErrorResponse(err)
	}
	_, codexKnown := runner.ReadCodexWake(runner.CodexWakePathFor(s.Paths.StateHome))
	for i := range res.Agents {
		switch a := &res.Agents[i]; {
		case s.boardWaiterConnected(a.Agent):
			a.WakeVia = domain.WakeViaWaiter
		case s.pluginListed(a.Agent):
			a.WakeVia = domain.WakeViaOpenCode
		case !codexKnown: // the store knows of no other route
			a.WakeVia = ""
		}
	}
	res.Connected = s.connectedSessions()
	return core.Response{OK: true, Code: "OK", Data: res}
}

func (s *Server) handleBoardList(ctx context.Context, bs domain.BoardStore, args map[string]any) core.Response {
	var input domain.ListMessagesInput
	if err := decodeBoardArgs(args, &input); err != nil {
		return boardStoreErrorResponse(err)
	}
	if err := input.Validate(); err != nil {
		return boardStoreErrorResponse(err)
	}
	msgs, err := bs.ListMessages(ctx, input)
	if err != nil {
		return boardStoreErrorResponse(err)
	}
	if msgs == nil {
		msgs = []domain.Message{}
	}
	return core.Response{OK: true, Code: "OK", Data: MsgListResponse{Messages: msgs}}
}

func (s *Server) handleBoardShow(ctx context.Context, bs domain.BoardStore, args map[string]any) core.Response {
	var req struct {
		MsgID string `json:"msg_id"`
		ID    string `json:"id"`
		Agent string `json:"agent"`
		Full  *bool  `json:"full"`
	}
	if err := decodeBoardArgs(args, &req); err != nil {
		return boardStoreErrorResponse(err)
	}
	msgID := strings.TrimSpace(req.MsgID)
	if msgID == "" {
		msgID = strings.TrimSpace(req.ID)
	}
	if err := domain.ValidateMessageID(msgID); err != nil {
		return boardStoreErrorResponse(err)
	}
	full := true
	if req.Full != nil {
		full = *req.Full
	}
	msg, err := bs.GetMessage(ctx, msgID, req.Agent, full)
	if err != nil {
		return boardStoreErrorResponse(err)
	}
	if msg.To != "" {
		msg.Wake = s.showWake(ctx, bs, msg)
	}
	return core.Response{OK: true, Code: "OK", Data: msg}
}

func (s *Server) handleBoardClose(ctx context.Context, bs domain.BoardStore, args map[string]any) core.Response {
	var input domain.CloseInput
	if err := decodeBoardArgs(args, &input); err != nil {
		return boardStoreErrorResponse(err)
	}
	if err := input.Validate(); err != nil {
		return boardStoreErrorResponse(err)
	}
	res, err := bs.CloseMessage(ctx, input)
	if err != nil {
		return boardStoreErrorResponse(err)
	}
	if !res.Idempotent {
		s.boardNotifier.Notify()
	}
	return core.Response{OK: true, Code: "OK", Data: res}
}

func (s *Server) handleBoardRedact(ctx context.Context, bs domain.BoardStore, args map[string]any) core.Response {
	var input domain.RedactInput
	if err := decodeBoardArgs(args, &input); err != nil {
		return boardStoreErrorResponse(err)
	}
	if err := input.Validate(); err != nil {
		return boardStoreErrorResponse(err)
	}
	res, err := bs.RedactMessage(ctx, input)
	if err != nil {
		return boardStoreErrorResponse(err)
	}
	if !res.Idempotent {
		s.boardNotifier.Notify()
	}
	return core.Response{OK: true, Code: "OK", Data: res}
}

func (s *Server) handleBoardTicketSummary(ctx context.Context, bs domain.BoardStore, args map[string]any) core.Response {
	var req struct {
		Ticket   string `json:"ticket"`
		TicketID string `json:"ticket_id"`
		ID       string `json:"id"`
	}
	if err := decodeBoardArgs(args, &req); err != nil {
		return boardStoreErrorResponse(err)
	}
	ticket := strings.TrimSpace(req.Ticket)
	if ticket == "" {
		ticket = strings.TrimSpace(req.TicketID)
	}
	if ticket == "" {
		ticket = strings.TrimSpace(req.ID)
	}
	if ticket == "" {
		return boardErrorResponse(domain.CodeMsgInvalid, "ticket is required")
	}
	if err := domain.ValidateBoardLabel("ticket", ticket); err != nil {
		return boardStoreErrorResponse(err)
	}
	sum, err := bs.TicketThreadSummary(ctx, ticket)
	if err != nil {
		return boardStoreErrorResponse(err)
	}
	return core.Response{OK: true, Code: "OK", Data: sum}
}

func decodeBoardArgs(args map[string]any, target any) error {
	if args == nil {
		args = map[string]any{}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return &domain.BoardError{
			Code:    domain.CodeMsgInvalid,
			Message: fmt.Sprintf("invalid board arguments: %v", err),
		}
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return &domain.BoardError{
			Code:    domain.CodeMsgInvalid,
			Message: fmt.Sprintf("invalid board arguments: %v", err),
		}
	}
	return nil
}

// boardExitForCode maps a stable error code to its process exit bucket via the
// authoritative codes.ExitForCode catalogue.
func boardExitForCode(code string) int {
	return codes.ExitForCode(code)
}

func boardErrorResponse(code, message string) core.Response {
	if message == "" {
		message = code
	} else if message != code && !strings.HasPrefix(message, code+":") {
		message = code + ": " + message
	}
	return core.Response{
		OK:    false,
		Code:  code,
		Error: message,
		Exit:  boardExitForCode(code),
	}
}

func boardStoreErrorResponse(err error) core.Response {
	if err == nil {
		return core.Response{OK: true, Code: "OK"}
	}
	if code := domain.BoardErrorCode(err); code != "" {
		return boardErrorResponse(code, err.Error())
	}
	if code := store.ErrorCode(err); code != "" && code != "E_INTERNAL" {
		return boardErrorResponse(code, err.Error())
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return boardErrorResponse(CodeTimeout, fmt.Sprintf("%s: %v", CodeTimeout, err))
	}
	if errors.Is(err, context.Canceled) {
		return boardErrorResponse(CodeUnavailable, fmt.Sprintf("%s: %v", CodeUnavailable, err))
	}
	return boardErrorResponse(CodeUnavailable, fmt.Sprintf("%s: %v", CodeUnavailable, err))
}
