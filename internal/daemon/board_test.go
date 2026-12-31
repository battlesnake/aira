package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/domain"
	"aira/internal/testdeadline"
)

// memBoardStore is a thread-safe in-memory implementation of domain.BoardStore
// backed by Wave 0's encapsulated domain state machines. It supports optional
// test hooks for deterministic race-window and fault injection.
type memBoardStore struct {
	mu          sync.Mutex
	log         domain.BoardLogSM
	nextMsgNum  int64
	messages    map[string]*memBoardMessage
	msgOrder    []string
	idempotency map[string]*domain.IdempotencyGateSM
	receipts    map[string]map[string]*domain.ReceiptSM // msgID -> byAgent -> SM
	cursors     map[string]*domain.CursorSM
	subs        map[string]*domain.SubscriptionSM
	subUpdated  map[string]string
	events      []domain.BoardEvent

	// Optional test hooks (guarded by hookMu so PollBoard can invoke them
	// outside mu without deadlocking concurrent writers).
	hookMu    sync.Mutex
	onPoll    func(ctx context.Context, input domain.PollInput, next func(context.Context, domain.PollInput) (domain.PollResult, error)) (domain.PollResult, error)
	afterPoll func(ctx context.Context, input domain.PollInput, res domain.PollResult, err error)
}

type memBoardMessage struct {
	sm        domain.MessageSM
	seq       int64
	createdAt string
	project   string
	channel   string
	ticket    string
	kind      domain.MessageKind
	refs      []string
	body      string
}

var _ domain.BoardStore = (*memBoardStore)(nil)

func newMemBoardStore() *memBoardStore {
	return &memBoardStore{
		log:         domain.NewBoardLogSM(),
		nextMsgNum:  1,
		messages:    map[string]*memBoardMessage{},
		idempotency: map[string]*domain.IdempotencyGateSM{},
		receipts:    map[string]map[string]*domain.ReceiptSM{},
		cursors:     map[string]*domain.CursorSM{},
		subs:        map[string]*domain.SubscriptionSM{},
		subUpdated:  map[string]string{},
	}
}

func (m *memBoardStore) setOnPoll(fn func(ctx context.Context, input domain.PollInput, next func(context.Context, domain.PollInput) (domain.PollResult, error)) (domain.PollResult, error)) {
	m.hookMu.Lock()
	m.onPoll = fn
	m.hookMu.Unlock()
}

func (m *memBoardStore) setAfterPoll(fn func(ctx context.Context, input domain.PollInput, res domain.PollResult, err error)) {
	m.hookMu.Lock()
	m.afterPoll = fn
	m.hookMu.Unlock()
}

func (m *memBoardStore) compact(newFloor int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := m.log.Compact(newFloor)
	return err
}

func (m *memBoardStore) buildMessageLocked(rec *memBoardMessage, now time.Time, full bool, includeReceipts bool) domain.Message {
	state := rec.sm.Resolve(now)
	msg := domain.Message{
		ID:        rec.sm.ID(),
		Seq:       rec.seq,
		CreatedAt: rec.createdAt,
		From:      rec.sm.From(),
		To:        rec.sm.To(),
		Project:   rec.project,
		Channel:   rec.channel,
		Ticket:    rec.ticket,
		Kind:      rec.kind,
		Refs:      append([]string(nil), rec.refs...),
		Body:      rec.body,
		State:     state,
	}
	if exp := rec.sm.ExpiresAt(); exp != nil {
		msg.ExpiresAt = exp.UTC().Format(time.RFC3339Nano)
	}
	if closedAt := rec.sm.ClosedAt(); closedAt != nil {
		msg.ClosedAt = closedAt.UTC().Format(time.RFC3339Nano)
		msg.ClosedBy = rec.sm.ClosedBy()
	}
	var items []domain.Receipt
	for _, rsm := range m.receipts[rec.sm.ID()] {
		items = append(items, rsm.Receipt())
	}
	sum := domain.SummarizeReceipts(items)
	msg.Receipts = &sum
	if includeReceipts && len(items) > 0 {
		msg.ReceiptItems = items
	}
	if !full {
		msg = msg.Preview(domain.MsgBodyPreviewBytes)
	}
	return msg
}

func (m *memBoardStore) PostMessage(_ context.Context, input domain.PostInput) (domain.PostResult, error) {
	norm, err := input.Normalised()
	if err != nil {
		return domain.PostResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	var gate *domain.IdempotencyGateSM
	var digest string
	if norm.IdempotencyKey != "" {
		digest = norm.CanonicalDigest()
		gate = m.idempotency[norm.IdempotencyKey]
		if gate == nil {
			fresh := domain.NewIdempotencyGateSM()
			gate = &fresh
		}
		eval, err := gate.Evaluate(norm.IdempotencyKey, digest)
		if err != nil {
			return domain.PostResult{}, err
		}
		if eval.Decision == domain.IdempotencyReplay {
			existing := m.messages[eval.MsgID]
			return domain.PostResult{
				Message:    m.buildMessageLocked(existing, now, true, false),
				Idempotent: true,
			}, nil
		}
	}

	exp, err := norm.ResolveExpiresAt(now)
	if err != nil {
		return domain.PostResult{}, err
	}
	id := fmt.Sprintf("MSG-%d", m.nextMsgNum)
	m.nextMsgNum++
	sm, err := domain.NewMessageSM(id, norm.From, norm.To, exp)
	if err != nil {
		return domain.PostResult{}, err
	}
	seq := m.log.AllocateSeq()
	rec := &memBoardMessage{
		sm:        sm,
		seq:       seq,
		createdAt: now.Format(time.RFC3339Nano),
		project:   norm.Project,
		channel:   norm.Channel,
		ticket:    norm.Ticket,
		kind:      norm.Kind,
		refs:      append([]string(nil), norm.Refs...),
		body:      norm.Body,
	}
	m.messages[id] = rec
	m.msgOrder = append(m.msgOrder, id)
	if gate != nil {
		if _, err := gate.Commit(norm.IdempotencyKey, digest, id); err != nil {
			return domain.PostResult{}, err
		}
		m.idempotency[norm.IdempotencyKey] = gate
	}
	m.events = append(m.events, domain.BoardEvent{
		Seq:         seq,
		EventKind:   domain.BoardEventMsgPosted,
		MsgID:       id,
		By:          norm.From,
		TargetAgent: norm.To,
		CreatedAt:   rec.createdAt,
	})
	return domain.PostResult{
		Message: m.buildMessageLocked(rec, now, true, false),
	}, nil
}

func (m *memBoardStore) RecordReceipt(_ context.Context, input domain.ReceiptInput) (domain.ReceiptResult, error) {
	if err := input.Validate(); err != nil {
		return domain.ReceiptResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	rec, ok := m.messages[input.MsgID]
	if !ok {
		return domain.ReceiptResult{}, &domain.BoardError{
			Code:    domain.CodeMsgNotFound,
			Message: fmt.Sprintf("message %s not found", input.MsgID),
		}
	}
	now := time.Now().UTC()
	rec.sm.MaterializeExpiry(now)

	evKind, err := domain.ReceiptEventKindFromState(input.State)
	if err != nil {
		return domain.ReceiptResult{}, err
	}
	byMap := m.receipts[input.MsgID]
	if byMap == nil {
		byMap = map[string]*domain.ReceiptSM{}
		m.receipts[input.MsgID] = byMap
	}
	rsm := byMap[input.By]
	if rsm == nil {
		fresh, err := domain.NewReceiptSM(input.MsgID, input.By)
		if err != nil {
			return domain.ReceiptResult{}, err
		}
		rsm = &fresh
	}
	res, err := rsm.Transition(&rec.sm, domain.ReceiptEvent{
		Kind:   evKind,
		By:     input.By,
		Reason: input.Reason,
		Now:    now,
	})
	if err != nil {
		return domain.ReceiptResult{}, err
	}
	if res.Changed {
		seq := m.log.AllocateSeq()
		if err := rsm.AttachSeq(seq); err != nil {
			return domain.ReceiptResult{}, err
		}
		byMap[input.By] = rsm
		m.events = append(m.events, domain.BoardEvent{
			Seq:         seq,
			EventKind:   domain.BoardEventReceipt,
			MsgID:       input.MsgID,
			By:          input.By,
			TargetAgent: res.Target,
			CreatedAt:   now.Format(time.RFC3339Nano),
		})
	}
	return domain.ReceiptResult{
		Receipt:    rsm.Receipt(),
		Idempotent: !res.Changed,
	}, nil
}

func (m *memBoardStore) RecordReceiptBatch(_ context.Context, items []domain.ReceiptInput) ([]domain.ReceiptResult, error) {
	if len(items) == 0 {
		return nil, &domain.BoardError{Code: domain.CodeMsgInvalid, Message: "receipt batch must contain at least one item"}
	}
	for _, input := range items {
		if err := input.Validate(); err != nil {
			return nil, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	// Two-phase validate/stage against cloned SMs so failure leaves mock state untouched (atomic).
	type staged struct {
		msgID  string
		by     string
		rsm    domain.ReceiptSM
		target string
		change bool
	}
	stagedList := make([]staged, len(items))
	working := map[string]*domain.ReceiptSM{}
	for i, input := range items {
		rec, ok := m.messages[input.MsgID]
		if !ok {
			return nil, &domain.BoardError{Code: domain.CodeMsgNotFound, Message: fmt.Sprintf("message %s not found", input.MsgID)}
		}
		evKind, err := domain.ReceiptEventKindFromState(input.State)
		if err != nil {
			return nil, err
		}
		key := input.MsgID + "\x00" + input.By
		rsmPtr := working[key]
		if rsmPtr == nil {
			if byMap := m.receipts[input.MsgID]; byMap != nil && byMap[input.By] != nil {
				cp := *byMap[input.By]
				rsmPtr = &cp
			} else {
				fresh, err := domain.NewReceiptSM(input.MsgID, input.By)
				if err != nil {
					return nil, err
				}
				rsmPtr = &fresh
			}
			working[key] = rsmPtr
		}
		parentCopy := rec.sm
		parentCopy.MaterializeExpiry(now)
		res, err := rsmPtr.Transition(&parentCopy, domain.ReceiptEvent{
			Kind:   evKind,
			By:     input.By,
			Reason: input.Reason,
			Now:    now,
		})
		if err != nil {
			return nil, err
		}
		stagedList[i] = staged{
			msgID:  input.MsgID,
			by:     input.By,
			rsm:    *rsmPtr,
			target: res.Target,
			change: res.Changed,
		}
	}
	results := make([]domain.ReceiptResult, len(stagedList))
	for i, st := range stagedList {
		rsm := st.rsm
		if st.change {
			seq := m.log.AllocateSeq()
			if err := rsm.AttachSeq(seq); err != nil {
				return nil, err
			}
			if m.receipts[st.msgID] == nil {
				m.receipts[st.msgID] = map[string]*domain.ReceiptSM{}
			}
			cp := rsm
			m.receipts[st.msgID][st.by] = &cp
			m.events = append(m.events, domain.BoardEvent{
				Seq:         seq,
				EventKind:   domain.BoardEventReceipt,
				MsgID:       st.msgID,
				By:          st.by,
				TargetAgent: st.target,
				CreatedAt:   now.Format(time.RFC3339Nano),
			})
		}
		results[i] = domain.ReceiptResult{
			Receipt:    rsm.Receipt(),
			Idempotent: !st.change,
		}
	}
	return results, nil
}

func (m *memBoardStore) PollBoard(ctx context.Context, input domain.PollInput) (domain.PollResult, error) {
	m.hookMu.Lock()
	onPoll := m.onPoll
	afterPoll := m.afterPoll
	m.hookMu.Unlock()

	var res domain.PollResult
	var err error
	if onPoll != nil {
		res, err = onPoll(ctx, input, m.pollBoardCore)
	} else {
		res, err = m.pollBoardCore(ctx, input)
	}
	if afterPoll != nil {
		afterPoll(ctx, input, res, err)
	}
	return res, err
}

func (m *memBoardStore) pollBoardCore(ctx context.Context, input domain.PollInput) (domain.PollResult, error) {
	if err := ctx.Err(); err != nil {
		return domain.PollResult{}, err
	}
	if err := input.Validate(); err != nil {
		return domain.PollResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	cursor := m.cursors[input.Agent]
	if cursor == nil {
		fresh, err := domain.NewCursorSM(input.Agent)
		if err != nil {
			return domain.PollResult{}, err
		}
		cursor = &fresh
		m.cursors[input.Agent] = cursor
	}

	if input.CommitSeq != nil {
		if _, err := cursor.Commit(*input.CommitSeq, &m.log); err != nil {
			return domain.PollResult{}, err
		}
	}

	since := cursor.EffectiveSince()
	if input.Since != nil {
		since = *input.Since
	}
	win, err := m.log.CheckCursor(since)
	if err != nil {
		return domain.PollResult{}, err
	}

	filters := domain.DefaultSubscriptionFilters()
	if input.Filters != nil {
		filters, err = input.Filters.Normalised()
		if err != nil {
			return domain.PollResult{}, err
		}
	} else if sub := m.subs[input.Agent]; sub != nil {
		filters = sub.Filters()
	}

	limit := input.Limit
	if limit <= 0 {
		limit = domain.DefaultMsgPollLimit
	}

	inbox := []domain.Message{}
	receipts := []domain.Receipt{}
	scannedSeq := since
	hasMore := false

	for _, ev := range m.events {
		if ev.Seq <= since {
			continue
		}
		if len(inbox)+len(receipts) >= limit {
			hasMore = true
			break
		}
		scannedSeq = ev.Seq
		switch ev.EventKind {
		case domain.BoardEventMsgPosted:
			if input.ReceiptsFor != "" {
				continue
			}
			rec := m.messages[ev.MsgID]
			if rec == nil {
				continue
			}
			msg := m.buildMessageLocked(rec, now, input.Full, false)
			if domain.MatchMessageWithFilters(filters, msg, input.Agent) {
				inbox = append(inbox, msg)
			}
		case domain.BoardEventReceipt:
			if input.ReceiptsFor != "" && ev.MsgID != input.ReceiptsFor {
				continue
			}
			if !domain.MatchReceiptWithFilters(filters, ev.TargetAgent, input.Agent) {
				continue
			}
			if byMap := m.receipts[ev.MsgID]; byMap != nil {
				if rsm := byMap[ev.By]; rsm != nil && rsm.Seq() == ev.Seq {
					receipts = append(receipts, rsm.Receipt())
				}
			}
		}
	}

	if !hasMore && m.log.NextSeq() > scannedSeq {
		scannedSeq = m.log.NextSeq()
	}

	if !input.Peek && input.Since == nil {
		if input.AutoCommit {
			if _, err := cursor.DeliverAndCommit(scannedSeq, &m.log); err != nil {
				return domain.PollResult{}, err
			}
		} else if len(inbox) > 0 || len(receipts) > 0 {
			if _, err := cursor.Deliver(scannedSeq, &m.log); err != nil {
				return domain.PollResult{}, err
			}
		}
	}

	out := domain.PollResult{
		Cursor:       scannedSeq,
		CommittedSeq: cursor.CommittedSeq(),
		DeliveredSeq: cursor.DeliveredSeq(),
		CursorState:  cursor.State(),
		NextSeq:      m.log.NextSeq(),
		Inbox:        inbox,
		Receipts:     receipts,
		HasMore:      hasMore,
	}
	if win.Status == domain.CursorWindowRetentionGap {
		out.Gap = true
		out.FloorSeq = win.FloorSeq
	}
	return out, nil
}

func (m *memBoardStore) CommitCursor(_ context.Context, input domain.CommitCursorInput) (domain.CommitCursorResult, error) {
	if err := input.Validate(); err != nil {
		return domain.CommitCursorResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	cursor := m.cursors[input.Agent]
	if cursor == nil {
		fresh, err := domain.NewCursorSM(input.Agent)
		if err != nil {
			return domain.CommitCursorResult{}, err
		}
		cursor = &fresh
		m.cursors[input.Agent] = cursor
	}
	if input.Reset {
		if _, err := cursor.Reset(input.Seq, &m.log); err != nil {
			return domain.CommitCursorResult{}, err
		}
	} else {
		if _, err := cursor.Commit(input.Seq, &m.log); err != nil {
			return domain.CommitCursorResult{}, err
		}
	}
	return domain.CommitCursorResult{
		Agent:        input.Agent,
		State:        cursor.State(),
		CommittedSeq: cursor.CommittedSeq(),
		DeliveredSeq: cursor.DeliveredSeq(),
	}, nil
}

func (m *memBoardStore) Subscribe(_ context.Context, input domain.SubscribeInput) (domain.SubscriptionRecord, error) {
	if err := input.Validate(); err != nil {
		return domain.SubscriptionRecord{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	sub := m.subs[input.Agent]
	if sub == nil {
		fresh, err := domain.NewSubscriptionSM(input.Agent)
		if err != nil {
			return domain.SubscriptionRecord{}, err
		}
		sub = &fresh
		m.subs[input.Agent] = sub
	}
	if _, err := sub.Subscribe(input.Filters); err != nil {
		return domain.SubscriptionRecord{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	m.subUpdated[input.Agent] = now
	return domain.SubscriptionRecord{
		Agent:     input.Agent,
		Active:    sub.Active(),
		Filters:   sub.Filters(),
		UpdatedAt: now,
	}, nil
}

func (m *memBoardStore) Unsubscribe(_ context.Context, agent string) (domain.SubscriptionRecord, error) {
	if err := domain.RequireBoardAgent(agent); err != nil {
		return domain.SubscriptionRecord{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	sub := m.subs[agent]
	if sub == nil {
		fresh, err := domain.NewSubscriptionSM(agent)
		if err != nil {
			return domain.SubscriptionRecord{}, err
		}
		sub = &fresh
		m.subs[agent] = sub
	}
	sub.Unsubscribe()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	m.subUpdated[agent] = now
	return domain.SubscriptionRecord{
		Agent:     agent,
		Active:    sub.Active(),
		Filters:   sub.Filters(),
		UpdatedAt: now,
	}, nil
}

func (m *memBoardStore) GetSubscription(_ context.Context, agent string) (domain.SubscriptionRecord, error) {
	if err := domain.RequireBoardAgent(agent); err != nil {
		return domain.SubscriptionRecord{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	sub := m.subs[agent]
	if sub == nil {
		return domain.SubscriptionRecord{
			Agent:   agent,
			Active:  false,
			Filters: domain.DefaultSubscriptionFilters(),
		}, nil
	}
	return domain.SubscriptionRecord{
		Agent:     agent,
		Active:    sub.Active(),
		Filters:   sub.Filters(),
		UpdatedAt: m.subUpdated[agent],
	}, nil
}

func (m *memBoardStore) ListAgents(context.Context, string, string) (domain.ListAgentsResult, error) {
	return domain.ListAgentsResult{Agents: []domain.BoardAgent{}}, nil
}

func (m *memBoardStore) ListMessages(_ context.Context, input domain.ListMessagesInput) ([]domain.Message, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	stateFilter := strings.ToLower(strings.TrimSpace(input.State))
	if stateFilter == "" {
		stateFilter = string(domain.MessageStateOpen)
	}
	limit := input.Limit
	if limit <= 0 {
		limit = domain.DefaultMsgListLimit
	}
	out := []domain.Message{}
	for _, id := range m.msgOrder {
		rec := m.messages[id]
		if rec.seq <= input.Since {
			continue
		}
		if input.Project != "" && rec.project != input.Project {
			continue
		}
		if input.Channel != "" && rec.channel != input.Channel {
			continue
		}
		if input.Ticket != "" && rec.ticket != input.Ticket {
			continue
		}
		if input.From != "" && rec.sm.From() != input.From {
			continue
		}
		if input.To != "" && rec.sm.To() != input.To {
			continue
		}
		msg := m.buildMessageLocked(rec, now, input.Full, false)
		if stateFilter != "all" && string(msg.State) != stateFilter {
			continue
		}
		out = append(out, msg)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (m *memBoardStore) GetMessage(_ context.Context, msgID string, full bool) (domain.Message, error) {
	if err := domain.ValidateMessageID(msgID); err != nil {
		return domain.Message{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	rec, ok := m.messages[msgID]
	if !ok {
		return domain.Message{}, &domain.BoardError{
			Code:    domain.CodeMsgNotFound,
			Message: fmt.Sprintf("message %s not found", msgID),
		}
	}
	return m.buildMessageLocked(rec, time.Now().UTC(), full, true), nil
}

func (m *memBoardStore) CloseMessage(_ context.Context, input domain.CloseInput) (domain.CloseResult, error) {
	if err := input.Validate(); err != nil {
		return domain.CloseResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	rec, ok := m.messages[input.MsgID]
	if !ok {
		return domain.CloseResult{}, &domain.BoardError{
			Code:    domain.CodeMsgNotFound,
			Message: fmt.Sprintf("message %s not found", input.MsgID),
		}
	}
	now := time.Now().UTC()
	res, err := rec.sm.Transition(domain.MessageEvent{
		Kind:  domain.MessageEventClose,
		By:    input.By,
		Force: input.Force,
		Now:   now,
	})
	if err != nil {
		return domain.CloseResult{}, err
	}
	if res.Changed && res.EmitEvent {
		seq := m.log.AllocateSeq()
		m.events = append(m.events, domain.BoardEvent{
			Seq:       seq,
			EventKind: res.EventKind,
			MsgID:     input.MsgID,
			By:        input.By,
			CreatedAt: now.Format(time.RFC3339Nano),
		})
	}
	return domain.CloseResult{
		Message:    m.buildMessageLocked(rec, now, true, false),
		Idempotent: !res.Changed,
	}, nil
}

func (m *memBoardStore) RedactMessage(_ context.Context, input domain.RedactInput) (domain.RedactResult, error) {
	if err := input.Validate(); err != nil {
		return domain.RedactResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	rec, ok := m.messages[input.MsgID]
	if !ok {
		return domain.RedactResult{}, &domain.BoardError{
			Code:    domain.CodeMsgNotFound,
			Message: fmt.Sprintf("message %s not found", input.MsgID),
		}
	}
	now := time.Now().UTC()
	res, err := rec.sm.Transition(domain.MessageEvent{
		Kind: domain.MessageEventRedact,
		By:   input.By,
		Now:  now,
	})
	if err != nil {
		return domain.RedactResult{}, err
	}
	if res.BodyRedacted {
		rec.body = domain.RedactedMsgBody
	}
	if res.Changed && res.EmitEvent {
		seq := m.log.AllocateSeq()
		m.events = append(m.events, domain.BoardEvent{
			Seq:       seq,
			EventKind: res.EventKind,
			MsgID:     input.MsgID,
			By:        input.By,
			CreatedAt: now.Format(time.RFC3339Nano),
		})
	}
	return domain.RedactResult{
		Message:    m.buildMessageLocked(rec, now, true, false),
		Idempotent: !res.Changed,
	}, nil
}

func (m *memBoardStore) TicketThreadSummary(_ context.Context, ticketID string) (domain.TicketThreadSummary, error) {
	if err := domain.ValidateBoardLabel("ticket", ticketID); err != nil {
		return domain.TicketThreadSummary{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	sum := domain.TicketThreadSummary{Ticket: ticketID}
	for _, id := range m.msgOrder {
		rec := m.messages[id]
		if rec.ticket != ticketID {
			continue
		}
		sum.Total++
		if rec.sm.Resolve(now) == domain.MessageStateOpen {
			sum.Open++
			hasAction := false
			for _, rsm := range m.receipts[id] {
				switch rsm.State() {
				case domain.ReceiptStateAcked, domain.ReceiptStateNacked, domain.ReceiptStateDone:
					hasAction = true
				}
			}
			if !hasAction {
				sum.Unacked++
			}
		}
	}
	return sum, nil
}

// --- Unit Tests ---

func TestBoardNotifierBasicAndConcurrent(t *testing.T) {
	// Zero-value boardNotifier works safely without explicit constructor.
	var zero boardNotifier
	ch1 := zero.Current()
	select {
	case <-ch1:
		t.Fatal("fresh notifier channel should be open")
	default:
	}
	zero.Notify()
	select {
	case <-ch1:
	default:
		t.Fatal("Notify must close prior Current channel")
	}
	ch2 := zero.Current()
	select {
	case <-ch2:
		t.Fatal("Notify must install a new open channel")
	default:
	}

	// Concurrent readers + writers under -race.
	n := newBoardNotifier()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = n.Current()
			}
		}()
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				n.Notify()
			}
		}()
	}
	wg.Wait()
}

func TestWaitExchangeSMTransitions(t *testing.T) {
	t.Run("admit busy transitions to replying then closed", func(t *testing.T) {
		sm := NewWaitExchangeSM(WaitTimeoutError)
		if sm.State() != WaitStateAdmitting || sm.SlotHeld() {
			t.Fatalf("initial state=%s slotHeld=%v", sm.State(), sm.SlotHeld())
		}
		if err := sm.TransitionAdmit(false); err != nil {
			t.Fatal(err)
		}
		if sm.State() != WaitStateReplying || sm.SlotHeld() {
			t.Fatalf("after busy state=%s slotHeld=%v", sm.State(), sm.SlotHeld())
		}
		resp, ok := sm.Response()
		if !ok || resp.OK || resp.Code != CodeBusy || resp.Exit != 4 {
			t.Fatalf("busy resp=%+v ok=%v", resp, ok)
		}
		if err := sm.TransitionClose(); err != nil {
			t.Fatal(err)
		}
		if sm.State() != WaitStateClosed {
			t.Fatalf("state=%s want closed", sm.State())
		}
		// Idempotent second close.
		if err := sm.TransitionClose(); err != nil {
			t.Fatalf("idempotent close failed: %v", err)
		}
	})

	t.Run("initial scan with data replies OK immediately", func(t *testing.T) {
		sm := NewWaitExchangeSM(WaitTimeoutError)
		if err := sm.TransitionAdmit(true); err != nil {
			t.Fatal(err)
		}
		if sm.State() != WaitStateInitialScan || !sm.SlotHeld() {
			t.Fatalf("state=%s slotHeld=%v", sm.State(), sm.SlotHeld())
		}
		ready, err := sm.TransitionScanResult(domain.PollResult{
			Cursor: 5,
			Inbox:  []domain.Message{{ID: "MSG-1", Seq: 5}},
		}, nil)
		if err != nil || !ready {
			t.Fatalf("ready=%v err=%v", ready, err)
		}
		if sm.State() != WaitStateReplying || sm.Scans() != 1 {
			t.Fatalf("state=%s scans=%d", sm.State(), sm.Scans())
		}
		resp, ok := sm.Response()
		if !ok || !resp.OK || resp.Code != "OK" {
			t.Fatalf("resp=%+v", resp)
		}
		data, ok := resp.Data.(MsgWaitResponse)
		if !ok || data.EOF || len(data.Inbox) != 1 || data.Receipts == nil {
			t.Fatalf("data=%+v", resp.Data)
		}
		if err := sm.TransitionClose(); err != nil {
			t.Fatal(err)
		}
		if sm.SlotHeld() {
			t.Fatal("slot must be released on Close")
		}
	})

	t.Run("initial scan with retention gap replies immediately", func(t *testing.T) {
		sm := NewWaitExchangeSM(WaitTimeoutError)
		_ = sm.TransitionAdmit(true)
		ready, err := sm.TransitionScanResult(domain.PollResult{
			Cursor:   10,
			Gap:      true,
			FloorSeq: 8,
		}, nil)
		if err != nil || !ready || sm.State() != WaitStateReplying {
			t.Fatalf("gap ready=%v err=%v state=%s", ready, err, sm.State())
		}
	})

	t.Run("waiting -> notify -> empty rescan -> notify -> data -> close", func(t *testing.T) {
		sm := NewWaitExchangeSM(WaitTimeoutError)
		_ = sm.TransitionAdmit(true)
		ready, err := sm.TransitionScanResult(domain.PollResult{Cursor: 1}, nil)
		if err != nil || ready || sm.State() != WaitStateWaiting {
			t.Fatalf("after empty initial scan ready=%v err=%v state=%s", ready, err, sm.State())
		}
		if err := sm.TransitionBoardNotified(); err != nil {
			t.Fatal(err)
		}
		if sm.State() != WaitStateScanLoop {
			t.Fatalf("state=%s want scan_loop", sm.State())
		}
		// Spurious/non-matching wake returns to Waiting.
		ready, err = sm.TransitionScanResult(domain.PollResult{Cursor: 2}, nil)
		if err != nil || ready || sm.State() != WaitStateWaiting {
			t.Fatalf("after empty rescan ready=%v err=%v state=%s", ready, err, sm.State())
		}
		if err := sm.TransitionBoardNotified(); err != nil {
			t.Fatal(err)
		}
		ready, err = sm.TransitionScanResult(domain.PollResult{
			Cursor:   3,
			Receipts: []domain.Receipt{{MsgID: "MSG-1", Seq: 3, By: "b", State: domain.ReceiptStateAcked}},
		}, nil)
		if err != nil || !ready || sm.State() != WaitStateReplying || sm.Scans() != 3 {
			t.Fatalf("ready=%v err=%v state=%s scans=%d", ready, err, sm.State(), sm.Scans())
		}
	})

	t.Run("timeout modes: msg-wait error vs msg-poll empty OK", func(t *testing.T) {
		smWait := NewWaitExchangeSM(WaitTimeoutError)
		_ = smWait.TransitionAdmit(true)
		_, _ = smWait.TransitionScanResult(domain.PollResult{Cursor: 9}, nil)
		if err := smWait.TransitionTimeout(); err != nil {
			t.Fatal(err)
		}
		resp, _ := smWait.Response()
		if resp.OK || resp.Code != domain.CodeMsgWaitTimeout || resp.Exit != 3 {
			t.Fatalf("wait timeout resp=%+v", resp)
		}

		smPoll := NewWaitExchangeSM(WaitTimeoutEmptyOK)
		_ = smPoll.TransitionAdmit(true)
		_, _ = smPoll.TransitionScanResult(domain.PollResult{Cursor: 9}, nil)
		if err := smPoll.TransitionTimeout(); err != nil {
			t.Fatal(err)
		}
		resp, _ = smPoll.Response()
		if !resp.OK || resp.Code != "OK" {
			t.Fatalf("poll short-wait timeout resp=%+v", resp)
		}
		data, ok := resp.Data.(domain.PollResult)
		if !ok || data.Cursor != 9 || data.Inbox == nil || data.Receipts == nil || len(data.Inbox) != 0 {
			t.Fatalf("poll timeout data=%+v", resp.Data)
		}
	})

	t.Run("daemon stopping terminal drain OK and error", func(t *testing.T) {
		sm := NewWaitExchangeSM(WaitTimeoutError)
		_ = sm.TransitionAdmit(true)
		_, _ = sm.TransitionScanResult(domain.PollResult{Cursor: 4}, nil)
		if err := sm.TransitionDaemonStopping(); err != nil {
			t.Fatal(err)
		}
		if sm.State() != WaitStateTerminalDrain {
			t.Fatalf("state=%s want terminal_drain", sm.State())
		}
		if err := sm.TransitionTerminalDrainResult(domain.PollResult{
			Cursor: 5,
			Inbox:  []domain.Message{{ID: "MSG-2", Seq: 5}},
		}, nil); err != nil {
			t.Fatal(err)
		}
		if sm.State() != WaitStateReplying || !sm.EOF() {
			t.Fatalf("state=%s eof=%v", sm.State(), sm.EOF())
		}
		resp, _ := sm.Response()
		data := resp.Data.(MsgWaitResponse)
		if !data.EOF || len(data.Inbox) != 1 {
			t.Fatalf("drain data=%+v", data)
		}

		// Drain failure must NOT claim EOF.
		smFail := NewWaitExchangeSM(WaitTimeoutError)
		_ = smFail.TransitionAdmit(true)
		if err := smFail.TransitionDaemonStopping(); err != nil {
			t.Fatal(err)
		}
		if err := smFail.TransitionTerminalDrainResult(domain.PollResult{}, context.DeadlineExceeded); err != nil {
			t.Fatal(err)
		}
		if smFail.EOF() {
			t.Fatal("failed terminal drain must not set EOF")
		}
		failResp, _ := smFail.Response()
		if failResp.OK || failResp.Code != CodeTimeout {
			t.Fatalf("failResp=%+v", failResp)
		}
	})

	t.Run("peer EOF from every active state", func(t *testing.T) {
		setup := []struct {
			name string
			make func() *WaitExchangeSM
		}{
			{"admitting", func() *WaitExchangeSM { return NewWaitExchangeSM(WaitTimeoutError) }},
			{"initial_scan", func() *WaitExchangeSM {
				sm := NewWaitExchangeSM(WaitTimeoutError)
				_ = sm.TransitionAdmit(true)
				return sm
			}},
			{"waiting", func() *WaitExchangeSM {
				sm := NewWaitExchangeSM(WaitTimeoutError)
				_ = sm.TransitionAdmit(true)
				_, _ = sm.TransitionScanResult(domain.PollResult{}, nil)
				return sm
			}},
			{"scan_loop", func() *WaitExchangeSM {
				sm := NewWaitExchangeSM(WaitTimeoutError)
				_ = sm.TransitionAdmit(true)
				_, _ = sm.TransitionScanResult(domain.PollResult{}, nil)
				_ = sm.TransitionBoardNotified()
				return sm
			}},
			{"terminal_drain", func() *WaitExchangeSM {
				sm := NewWaitExchangeSM(WaitTimeoutError)
				_ = sm.TransitionAdmit(true)
				_ = sm.TransitionDaemonStopping()
				return sm
			}},
		}
		for _, tc := range setup {
			t.Run(tc.name, func(t *testing.T) {
				sm := tc.make()
				if err := sm.TransitionPeerEOF(); err != nil {
					t.Fatalf("PeerEOF from %s failed: %v", tc.name, err)
				}
				if sm.State() != WaitStateClosed || sm.SlotHeld() {
					t.Fatalf("state=%s slotHeld=%v", sm.State(), sm.SlotHeld())
				}
			})
		}
	})

	t.Run("illegal transitions fail with E_MSG_TRANSITION_INVALID naming legal next states", func(t *testing.T) {
		assertIllegal := func(t *testing.T, sm *WaitExchangeSM, err error, wantState WaitExchangeState) {
			t.Helper()
			if err == nil {
				t.Fatal("expected transition error, got nil")
			}
			if got := domain.BoardErrorCode(err); got != domain.CodeMsgTransitionInvalid {
				t.Fatalf("code=%q want %q (%v)", got, domain.CodeMsgTransitionInvalid, err)
			}
			if !strings.Contains(err.Error(), "legal next states:") {
				t.Fatalf("error missing legal next states: %v", err)
			}
			if sm.State() != wantState {
				t.Fatalf("illegal transition mutated state to %s, want %s", sm.State(), wantState)
			}
		}

		// From Admitting: cannot scan, notify, timeout, stopping, drain, close.
		sm := NewWaitExchangeSM(WaitTimeoutError)
		_, err := sm.TransitionScanResult(domain.PollResult{}, nil)
		assertIllegal(t, sm, err, WaitStateAdmitting)
		assertIllegal(t, sm, sm.TransitionBoardNotified(), WaitStateAdmitting)
		assertIllegal(t, sm, sm.TransitionTimeout(), WaitStateAdmitting)
		assertIllegal(t, sm, sm.TransitionDaemonStopping(), WaitStateAdmitting)
		assertIllegal(t, sm, sm.TransitionTerminalDrainResult(domain.PollResult{}, nil), WaitStateAdmitting)
		assertIllegal(t, sm, sm.TransitionClose(), WaitStateAdmitting)

		// From InitialScan: cannot admit, notify, timeout, drain, close.
		_ = sm.TransitionAdmit(true)
		assertIllegal(t, sm, sm.TransitionAdmit(true), WaitStateInitialScan)
		assertIllegal(t, sm, sm.TransitionBoardNotified(), WaitStateInitialScan)
		assertIllegal(t, sm, sm.TransitionTimeout(), WaitStateInitialScan)
		assertIllegal(t, sm, sm.TransitionTerminalDrainResult(domain.PollResult{}, nil), WaitStateInitialScan)
		assertIllegal(t, sm, sm.TransitionClose(), WaitStateInitialScan)

		// From Waiting: cannot admit, scan directly, drain result, close.
		_, _ = sm.TransitionScanResult(domain.PollResult{}, nil)
		assertIllegal(t, sm, sm.TransitionAdmit(true), WaitStateWaiting)
		_, err = sm.TransitionScanResult(domain.PollResult{}, nil)
		assertIllegal(t, sm, err, WaitStateWaiting)
		assertIllegal(t, sm, sm.TransitionTerminalDrainResult(domain.PollResult{}, nil), WaitStateWaiting)
		assertIllegal(t, sm, sm.TransitionClose(), WaitStateWaiting)

		// From Closed: all non-Close transitions are illegal and mention terminal.
		_ = sm.TransitionPeerEOF()
		err = sm.TransitionBoardNotified()
		assertIllegal(t, sm, err, WaitStateClosed)
		if !strings.Contains(err.Error(), "terminal") {
			t.Fatalf("closed transition error should mention terminal: %v", err)
		}
		assertIllegal(t, sm, sm.TransitionPeerEOF(), WaitStateClosed)
	})
}

func TestBoardErrorExitMapping(t *testing.T) {
	want := map[string]int{
		domain.CodeMsgIdempotencyConflict: 1,
		domain.CodeMsgTransitionInvalid:   1,
		domain.CodeMsgReceiptConflict:     1,
		domain.CodeMsgClosed:              1,
		domain.CodeMsgExpired:             1,
		domain.CodeMsgRedacted:            1,
		domain.CodeMsgCursorRegression:    1,
		domain.CodeMsgInvalid:             2,
		domain.CodeMsgNotFound:            2,
		domain.CodeMsgTooLarge:            2,
		domain.CodeMsgAgentRequired:       2,
		domain.CodeMsgSelfReceipt:         2,
		domain.CodeMsgNotRecipient:        2,
		domain.CodeMsgReasonRequired:      2,
		domain.CodeMsgCursorAhead:         2,
		domain.CodeMsgWaitTimeout:         3,
		CodeBusy:                          4,
		CodeUnavailable:                   4,
		CodeProtocol:                      2,
	}
	for code, exit := range want {
		if got := boardExitForCode(code); got != exit {
			t.Errorf("boardExitForCode(%q) = %d, want %d", code, got, exit)
		}
	}
}

func TestBoardLostWakeupDeterministicWindow(t *testing.T) {
	// Proves that a write committing + notifying strictly AFTER InitialScan
	// snapshots empty state and BEFORE runBoardWait enters select is NEVER lost,
	// because Current() was captured BEFORE PollBoard.
	paths := testPaths(t)
	s := NewServer(paths)
	ms := newMemBoardStore()
	s.BoardStore = ms
	s.stopping = make(chan struct{})

	var injected atomic.Bool
	ms.setAfterPoll(func(ctx context.Context, input domain.PollInput, res domain.PollResult, err error) {
		if injected.CompareAndSwap(false, true) {
			// Simulate concurrent msg-post committing right after PollBoard
			// returns empty, before WaitExchangeSM enters select.
			resp := s.handleBoardRequest(context.Background(), "msg-post", map[string]any{
				"from": "sender",
				"to":   "waiter",
				"body": "raced between scan and select",
			})
			if !resp.OK {
				t.Errorf("concurrent msg-post failed: %+v", resp)
			}
		}
	})

	start := time.Now()
	resp := s.handleBoardRequest(context.Background(), "msg-wait", map[string]any{
		"agent":      "waiter",
		"timeout_ms": int64(10000),
	})
	elapsed := time.Since(start)
	if !resp.OK {
		t.Fatalf("wait failed (lost wakeup!): %+v", resp)
	}
	if testdeadline.Exceeded(elapsed, 2*time.Second) {
		t.Fatalf("wait took %v; expected immediate wakeup from pre-captured channel", elapsed)
	}
	data, ok := resp.Data.(MsgWaitResponse)
	if !ok || len(data.Inbox) != 1 || data.Inbox[0].Body != "raced between scan and select" {
		t.Fatalf("unexpected wait data: %+v", resp.Data)
	}
	if len(s.msgWaitSlots) != 0 {
		t.Fatalf("wait slot leaked: %d", len(s.msgWaitSlots))
	}
}

func TestBoardLostWakeupRaceStress(t *testing.T) {
	// 100 concurrent writers + waiters (using 50 concurrent waiters so we stay
	// comfortably below MaxMsgWaitSlots=64, each waiting for 2 writers = 100
	// concurrent writers total). Every waiter must receive both of its messages
	// with zero lost wakeups and zero data races under -race.
	const (
		numWaiters       = 50
		writersPerWaiter = 2
		totalWriters     = numWaiters * writersPerWaiter
	)
	paths := testPaths(t)
	s := NewServer(paths)
	ms := newMemBoardStore()
	s.BoardStore = ms
	s.stopping = make(chan struct{})

	startGate := make(chan struct{})
	var waiterWG sync.WaitGroup
	waiterErrs := make(chan error, numWaiters)

	for w := 0; w < numWaiters; w++ {
		agent := fmt.Sprintf("waiter-%02d", w)
		waiterWG.Add(1)
		go func() {
			defer waiterWG.Done()
			<-startGate
			got := map[string]struct{}{}
			for len(got) < writersPerWaiter {
				resp := s.handleBoardRequest(context.Background(), "msg-wait", map[string]any{
					"agent":       agent,
					"auto_commit": true,
					"timeout_ms":  int64(testdeadline.Wait(8*time.Second) / time.Millisecond),
				})
				if !resp.OK {
					waiterErrs <- fmt.Errorf("%s wait failed (got %d/%d): %+v", agent, len(got), writersPerWaiter, resp)
					return
				}
				data, ok := resp.Data.(MsgWaitResponse)
				if !ok {
					waiterErrs <- fmt.Errorf("%s unexpected data type %T", agent, resp.Data)
					return
				}
				for _, msg := range data.Inbox {
					got[msg.ID] = struct{}{}
				}
			}
		}()
	}

	var writerWG sync.WaitGroup
	writerErrs := make(chan error, totalWriters)
	for i := 0; i < totalWriters; i++ {
		target := fmt.Sprintf("waiter-%02d", i%numWaiters)
		idx := i
		writerWG.Add(1)
		go func() {
			defer writerWG.Done()
			<-startGate
			resp := s.handleBoardRequest(context.Background(), "msg-post", map[string]any{
				"from": fmt.Sprintf("writer-%03d", idx),
				"to":   target,
				"body": fmt.Sprintf("payload-%d", idx),
			})
			if !resp.OK {
				writerErrs <- fmt.Errorf("writer-%03d post failed: %+v", idx, resp)
			}
		}()
	}

	close(startGate)
	writerWG.Wait()
	waiterWG.Wait()
	close(writerErrs)
	close(waiterErrs)

	for err := range writerErrs {
		t.Error(err)
	}
	for err := range waiterErrs {
		t.Error(err)
	}
	if len(s.msgWaitSlots) != 0 {
		t.Fatalf("msgWaitSlots leaked after stress test: %d", len(s.msgWaitSlots))
	}
}

func TestBoardWaitTimeoutAndPollShortWait(t *testing.T) {
	paths := testPaths(t)
	s := NewServer(paths)
	ms := newMemBoardStore()
	s.BoardStore = ms
	s.stopping = make(chan struct{})

	// 1. msg-wait timeout returns U_MSG_WAIT_TIMEOUT (exit 3), even if a
	// non-matching message arrives mid-wait (deadline must not reset).
	scanned := make(chan struct{}, 1)
	ms.setAfterPoll(func(_ context.Context, _ domain.PollInput, _ domain.PollResult, _ error) {
		select {
		case scanned <- struct{}{}:
		default:
		}
	})
	done := make(chan core.Response, 1)
	start := time.Now()
	go func() {
		done <- s.handleBoardRequest(context.Background(), "msg-wait", map[string]any{
			"agent":      "alice",
			"timeout_ms": int64(80),
		})
	}()
	<-scanned
	// Post unrelated message to trigger a spurious wakeup for alice.
	postResp := s.handleBoardRequest(context.Background(), "msg-post", map[string]any{
		"from": "bob",
		"to":   "charlie",
		"body": "not for alice",
	})
	if !postResp.OK {
		t.Fatalf("unrelated post failed: %+v", postResp)
	}
	resp := <-done
	elapsed := time.Since(start)
	if resp.OK || resp.Code != domain.CodeMsgWaitTimeout || resp.Exit != 3 {
		t.Fatalf("expected U_MSG_WAIT_TIMEOUT exit 3, got %+v", resp)
	}
	if elapsed < 70*time.Millisecond {
		t.Fatalf("timed out too early: %v", elapsed)
	}
	ms.setAfterPoll(nil)

	// 2. msg-poll with wait_ms > 0 returns OK empty on timeout (NOT U_MSG_WAIT_TIMEOUT).
	pollResp := s.handleBoardRequest(context.Background(), "msg-poll", map[string]any{
		"agent":   "alice",
		"wait_ms": int64(40),
	})
	if !pollResp.OK || pollResp.Code != "OK" {
		t.Fatalf("msg-poll short-wait timeout should be OK, got %+v", pollResp)
	}
	pollData, ok := pollResp.Data.(domain.PollResult)
	if !ok || len(pollData.Inbox) != 0 || len(pollData.Receipts) != 0 || pollData.Inbox == nil || pollData.Receipts == nil {
		t.Fatalf("unexpected msg-poll short-wait data: %+v", pollResp.Data)
	}

	// 3. msg-poll with wait_ms out of bounds refuses with E_MSG_INVALID (exit 2).
	for _, bad := range []int64{-1, domain.MaxMCPMsgWaitMS + 1} {
		badResp := s.handleBoardRequest(context.Background(), "msg-poll", map[string]any{
			"agent":   "alice",
			"wait_ms": bad,
		})
		if badResp.OK || badResp.Code != domain.CodeMsgInvalid || badResp.Exit != 2 {
			t.Fatalf("wait_ms=%d got %+v, want E_MSG_INVALID exit 2", bad, badResp)
		}
	}

	// 4. msg-wait with CommitSeq clears CommitSeq after InitialScan so re-scan
	// on wake does not trigger E_MSG_CURSOR_REGRESSION.
	p1 := s.handleBoardRequest(context.Background(), "msg-post", map[string]any{
		"from": "bob", "to": "dave", "body": "first",
	})
	if !p1.OK {
		t.Fatalf("p1 failed: %+v", p1)
	}
	seq1 := p1.Data.(domain.PostResult).Message.Seq
	// Deliver seq1 without committing, then post an unrelated seq2.
	_ = s.handleBoardRequest(context.Background(), "msg-poll", map[string]any{"agent": "dave"})
	_ = s.handleBoardRequest(context.Background(), "msg-post", map[string]any{
		"from": "bob", "to": "charlie", "body": "unrelated",
	})
	firstScanDone := make(chan struct{}, 1)
	ms.setAfterPoll(func(_ context.Context, _ domain.PollInput, _ domain.PollResult, _ error) {
		select {
		case firstScanDone <- struct{}{}:
		default:
		}
	})
	waitDone := make(chan core.Response, 1)
	go func() {
		waitDone <- s.handleBoardRequest(context.Background(), "msg-wait", map[string]any{
			"agent":       "dave",
			"commit_seq":  seq1,
			"auto_commit": true,
			"timeout_ms":  int64(5000),
		})
	}()
	<-firstScanDone
	ms.setAfterPoll(nil)
	// InitialScan committed seq1 and auto-committed past seq2; now post seq3 for dave.
	p3 := s.handleBoardRequest(context.Background(), "msg-post", map[string]any{
		"from": "bob", "to": "dave", "body": "third",
	})
	if !p3.OK {
		t.Fatalf("p3 failed: %+v", p3)
	}
	wResp := <-waitDone
	if !wResp.OK {
		t.Fatalf("wait with CommitSeq failed on re-scan: %+v", wResp)
	}
	wData := wResp.Data.(MsgWaitResponse)
	if len(wData.Inbox) != 1 || wData.Inbox[0].Body != "third" {
		t.Fatalf("unexpected dave inbox: %+v", wData.Inbox)
	}
}

func TestBoardWaitDaemonStoppingTerminalDrain(t *testing.T) {
	t.Run("drains pending event with eof true on stopping", func(t *testing.T) {
		paths := testPaths(t)
		s := NewServer(paths)
		ms := newMemBoardStore()
		s.BoardStore = ms
		s.stopping = make(chan struct{})

		enteredWait := make(chan struct{}, 1)
		ms.setAfterPoll(func(_ context.Context, _ domain.PollInput, _ domain.PollResult, _ error) {
			select {
			case enteredWait <- struct{}{}:
			default:
			}
		})

		done := make(chan core.Response, 1)
		go func() {
			done <- s.handleBoardRequest(context.Background(), "msg-wait", map[string]any{
				"agent":      "alice",
				"timeout_ms": int64(30000),
			})
		}()

		select {
		case <-enteredWait:
		case <-testdeadline.After(2 * time.Second):
			t.Fatal("waiter never completed initial scan")
		}
		ms.setAfterPoll(nil)

		// Write directly into store (bypassing Notify so only s.stopping wakes the waiter),
		// proving TerminalDrain runs a final PollBoard before replying with eof:true.
		if _, err := ms.PostMessage(context.Background(), domain.PostInput{
			From: "bob", To: "alice", Body: "last message before shutdown",
		}); err != nil {
			t.Fatal(err)
		}
		close(s.stopping)

		select {
		case resp := <-done:
			if !resp.OK || resp.Code != "OK" {
				t.Fatalf("stopping drain resp=%+v", resp)
			}
			data, ok := resp.Data.(MsgWaitResponse)
			if !ok || !data.EOF || len(data.Inbox) != 1 || data.Inbox[0].Body != "last message before shutdown" {
				t.Fatalf("expected eof:true with drained message, got %+v", resp.Data)
			}
		case <-testdeadline.After(2 * time.Second):
			t.Fatal("waiter did not drain on daemon stopping")
		}
		if len(s.msgWaitSlots) != 0 {
			t.Fatalf("msgWaitSlots leaked: %d", len(s.msgWaitSlots))
		}
	})

	t.Run("terminal drain error never claims eof true", func(t *testing.T) {
		paths := testPaths(t)
		s := NewServer(paths)
		ms := newMemBoardStore()
		s.BoardStore = ms
		s.stopping = make(chan struct{})
		close(s.stopping)

		ms.setOnPoll(func(_ context.Context, _ domain.PollInput, _ func(context.Context, domain.PollInput) (domain.PollResult, error)) (domain.PollResult, error) {
			return domain.PollResult{}, errors.New("E_DB_BUSY: simulated busy")
		})
		resp := s.handleBoardRequest(context.Background(), "msg-wait", map[string]any{
			"agent":      "alice",
			"timeout_ms": int64(5000),
		})
		if resp.OK || resp.Code != "E_DB_BUSY" || resp.Exit != 4 || resp.Data != nil {
			t.Fatalf("expected E_DB_BUSY without EOF, got %+v", resp)
		}
		if len(s.msgWaitSlots) != 0 {
			t.Fatalf("msgWaitSlots leaked: %d", len(s.msgWaitSlots))
		}
	})
}

func TestBoardWaitPeerDisconnectReleasesSlotImmediately(t *testing.T) {
	paths := testPaths(t)
	s := NewServer(paths)
	ms := newMemBoardStore()
	s.BoardStore = ms
	s.stopping = make(chan struct{})

	scanned := make(chan struct{}, 1)
	ms.setAfterPoll(func(_ context.Context, _ domain.PollInput, _ domain.PollResult, _ error) {
		select {
		case scanned <- struct{}{}:
		default:
		}
	})

	serverConn, clientConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		s.serveConnection(context.Background(), serverConn)
		close(done)
	}()

	if err := writeFrame(clientConn, RequestFrame{
		Proto: ProtocolVersion,
		Request: core.Request{
			Verb: "msg-wait",
			Args: map[string]any{
				"agent":      "alice",
				"timeout_ms": int64(30000),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-scanned:
	case <-testdeadline.After(2 * time.Second):
		t.Fatal("waiter never reached initial scan")
	}
	if got := len(s.msgWaitSlots); got != 1 {
		t.Fatalf("expected 1 occupied wait slot while parked, got %d", got)
	}

	// Peer disconnects abruptly -> must cancel wait and release slot immediately.
	_ = clientConn.Close()
	select {
	case <-done:
	case <-testdeadline.After(2 * time.Second):
		t.Fatal("peer disconnect did not promptly terminate msg-wait")
	}
	if got := len(s.msgWaitSlots); got != 0 {
		t.Fatalf("peer disconnect leaked wait slot: %d", got)
	}

	// Panic during PollBoard must also release its wait slot.
	ms.setAfterPoll(nil)
	ms.setOnPoll(func(_ context.Context, _ domain.PollInput, _ func(context.Context, domain.PollInput) (domain.PollResult, error)) (domain.PollResult, error) {
		panic("boom")
	})
	func() {
		defer func() { _ = recover() }()
		_ = s.handleBoardRequest(context.Background(), "msg-wait", map[string]any{
			"agent":      "alice",
			"timeout_ms": int64(100),
		})
	}()
	if got := len(s.msgWaitSlots); got != 0 {
		t.Fatalf("panic leaked wait slot: %d", got)
	}
}

func TestBoardWaitSlotExhaustionReturnsBusy(t *testing.T) {
	paths := testPaths(t)
	s := NewServer(paths)
	ms := newMemBoardStore()
	s.BoardStore = ms
	s.stopping = make(chan struct{})

	if cap(s.msgWaitSlots) != domain.MaxMsgWaitSlots {
		t.Fatalf("msgWaitSlots cap=%d want %d", cap(s.msgWaitSlots), domain.MaxMsgWaitSlots)
	}
	for i := 0; i < domain.MaxMsgWaitSlots; i++ {
		s.msgWaitSlots <- struct{}{}
	}

	busyWait := s.handleBoardRequest(context.Background(), "msg-wait", map[string]any{
		"agent":      "alice",
		"timeout_ms": int64(50),
	})
	if busyWait.OK || busyWait.Code != CodeBusy || busyWait.Exit != 4 {
		t.Fatalf("busy msg-wait resp=%+v want E_DAEMON_BUSY exit 4", busyWait)
	}

	busyPoll := s.handleBoardRequest(context.Background(), "msg-poll", map[string]any{
		"agent":   "alice",
		"wait_ms": int64(50),
	})
	if busyPoll.OK || busyPoll.Code != CodeBusy || busyPoll.Exit != 4 {
		t.Fatalf("busy waiting msg-poll resp=%+v want E_DAEMON_BUSY exit 4", busyPoll)
	}

	// Instant msg-poll (wait_ms == 0) must still succeed without needing a wait slot.
	instantPoll := s.handleBoardRequest(context.Background(), "msg-poll", map[string]any{
		"agent": "alice",
	})
	if !instantPoll.OK {
		t.Fatalf("instant msg-poll should succeed when wait slots are full: %+v", instantPoll)
	}

	for i := 0; i < domain.MaxMsgWaitSlots; i++ {
		<-s.msgWaitSlots
	}
	// After slots drain, msg-wait works again and leaves slots clean.
	okTimeout := s.handleBoardRequest(context.Background(), "msg-wait", map[string]any{
		"agent":      "alice",
		"timeout_ms": int64(15),
	})
	if okTimeout.Code != domain.CodeMsgWaitTimeout || len(s.msgWaitSlots) != 0 {
		t.Fatalf("after drain resp=%+v slots=%d", okTimeout, len(s.msgWaitSlots))
	}
}

func TestBoardProjectlessUnixSocketAllVerbsRoundTrip(t *testing.T) {
	paths := testPaths(t)
	s := NewServer(paths)
	ms := newMemBoardStore()
	s.BoardStore = ms
	_, _ = startServer(t, s)

	// Completely empty WorktreeScope proves projectless routing works outside any repo.
	emptyScope := WorktreeScope{}
	call := func(t *testing.T, verb string, args map[string]any) ResponseFrame {
		t.Helper()
		resp, err := Exchange(context.Background(), paths.SocketPath, RequestFrame{
			Proto:   ProtocolVersion,
			Scope:   emptyScope,
			Request: core.Request{Verb: verb, Args: args},
		})
		if err != nil {
			t.Fatalf("%s exchange error: %v", verb, err)
		}
		return resp
	}

	// 1. msg-post (direct + ticket + idempotency).
	postFrame := call(t, "msg-post", map[string]any{
		"from":            "gemini.aira",
		"to":              "claude.fee",
		"project":         "aira",
		"channel":         "handoff",
		"ticket":          "FAST-42",
		"kind":            "handoff",
		"refs":            []string{"PR-99"},
		"body":            strings.Repeat("a", 600), // > 512 bytes to test preview vs full
		"idempotency_key": "k-1",
	})
	if !postFrame.OK {
		t.Fatalf("msg-post failed: %+v", postFrame)
	}
	var postRes domain.PostResult
	if err := json.Unmarshal(postFrame.Data, &postRes); err != nil {
		t.Fatal(err)
	}
	if postRes.Message.ID != "MSG-1" || postRes.Idempotent {
		t.Fatalf("postRes=%+v", postRes)
	}

	// Idempotent replay succeeds without notifying waiters.
	chBeforeReplay := s.boardNotifier.Current()
	replayFrame := call(t, "msg-post", map[string]any{
		"from":            "gemini.aira",
		"to":              "claude.fee",
		"project":         "aira",
		"channel":         "handoff",
		"ticket":          "FAST-42",
		"kind":            "handoff",
		"refs":            []string{"PR-99"},
		"body":            strings.Repeat("a", 600),
		"idempotency_key": "k-1",
	})
	if !replayFrame.OK {
		t.Fatalf("idempotent replay failed: %+v", replayFrame)
	}
	var replayRes domain.PostResult
	if err := json.Unmarshal(replayFrame.Data, &replayRes); err != nil {
		t.Fatal(err)
	}
	if !replayRes.Idempotent || replayRes.Message.ID != "MSG-1" {
		t.Fatalf("replayRes=%+v", replayRes)
	}
	select {
	case <-chBeforeReplay:
		t.Fatal("idempotent replay must not notify boardNotifier")
	default:
	}

	// Idempotency conflict returns exit 1.
	conflictFrame := call(t, "msg-post", map[string]any{
		"from":            "gemini.aira",
		"to":              "claude.fee",
		"body":            "different payload",
		"idempotency_key": "k-1",
	})
	if conflictFrame.OK || conflictFrame.Code != domain.CodeMsgIdempotencyConflict || conflictFrame.Exit != 1 {
		t.Fatalf("conflictFrame=%+v", conflictFrame)
	}

	// 2. msg-show (default full=true, explicit full=false preview, missing -> E_MSG_NOT_FOUND exit 2).
	showFull := call(t, "msg-show", map[string]any{"msg_id": "MSG-1"})
	if !showFull.OK {
		t.Fatalf("msg-show failed: %+v", showFull)
	}
	var shown domain.Message
	if err := json.Unmarshal(showFull.Data, &shown); err != nil {
		t.Fatal(err)
	}
	if len(shown.Body) != 600 || shown.BodyTruncated {
		t.Fatalf("expected full body, got len=%d truncated=%v", len(shown.Body), shown.BodyTruncated)
	}
	showPreview := call(t, "msg-show", map[string]any{"msg_id": "MSG-1", "full": false})
	if !showPreview.OK {
		t.Fatalf("msg-show preview failed: %+v", showPreview)
	}
	var shownPreview domain.Message
	if err := json.Unmarshal(showPreview.Data, &shownPreview); err != nil {
		t.Fatal(err)
	}
	if !shownPreview.BodyTruncated || len(shownPreview.Body) > domain.MsgBodyPreviewBytes {
		t.Fatalf("expected truncated preview, got len=%d truncated=%v", len(shownPreview.Body), shownPreview.BodyTruncated)
	}
	showMissing := call(t, "msg-show", map[string]any{"msg_id": "MSG-999"})
	if showMissing.OK || showMissing.Code != domain.CodeMsgNotFound || showMissing.Exit != 2 {
		t.Fatalf("showMissing=%+v", showMissing)
	}

	// 3. msg-ls returns {messages: [...]}.
	lsFrame := call(t, "msg-ls", map[string]any{"ticket": "FAST-42"})
	if !lsFrame.OK {
		t.Fatalf("msg-ls failed: %+v", lsFrame)
	}
	var lsRes MsgListResponse
	if err := json.Unmarshal(lsFrame.Data, &lsRes); err != nil {
		t.Fatal(err)
	}
	if len(lsRes.Messages) != 1 || lsRes.Messages[0].ID != "MSG-1" {
		t.Fatalf("lsRes=%+v", lsRes)
	}

	// 4. msg-ticket-summary before receipt: open=1, unacked=1, total=1.
	sumFrame := call(t, "msg-ticket-summary", map[string]any{"ticket": "FAST-42"})
	if !sumFrame.OK {
		t.Fatalf("msg-ticket-summary failed: %+v", sumFrame)
	}
	var sum domain.TicketThreadSummary
	if err := json.Unmarshal(sumFrame.Data, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Open != 1 || sum.Unacked != 1 || sum.Total != 1 {
		t.Fatalf("summary=%+v", sum)
	}

	// 5. msg-subscribe & msg-unsubscribe.
	subFrame := call(t, "msg-subscribe", map[string]any{
		"agent": "claude.fee",
		"filters": domain.SubscriptionFilters{
			Projects:        []string{"aira"},
			Channels:        []string{"handoff"},
			IncludeDirect:   true,
			IncludeReceipts: true,
		},
	})
	if !subFrame.OK {
		t.Fatalf("msg-subscribe failed: %+v", subFrame)
	}
	var subRec domain.SubscriptionRecord
	if err := json.Unmarshal(subFrame.Data, &subRec); err != nil {
		t.Fatal(err)
	}
	if !subRec.Active || len(subRec.Filters.Projects) != 1 {
		t.Fatalf("subRec=%+v", subRec)
	}

	// 6. msg-poll (instant).
	pollFrame := call(t, "msg-poll", map[string]any{"agent": "claude.fee"})
	if !pollFrame.OK {
		t.Fatalf("msg-poll failed: %+v", pollFrame)
	}
	var pollRes domain.PollResult
	if err := json.Unmarshal(pollFrame.Data, &pollRes); err != nil {
		t.Fatal(err)
	}
	if len(pollRes.Inbox) != 1 || pollRes.Inbox[0].ID != "MSG-1" || pollRes.CursorState != domain.CursorStatePending {
		t.Fatalf("pollRes=%+v", pollRes)
	}

	// 7. msg-commit (advance to clean, regression -> exit 1, ahead -> exit 2).
	commitFrame := call(t, "msg-commit", map[string]any{"agent": "claude.fee", "seq": pollRes.Cursor})
	if !commitFrame.OK {
		t.Fatalf("msg-commit failed: %+v", commitFrame)
	}
	var commitRes domain.CommitCursorResult
	if err := json.Unmarshal(commitFrame.Data, &commitRes); err != nil {
		t.Fatal(err)
	}
	if commitRes.State != domain.CursorStateClean || commitRes.CommittedSeq != pollRes.Cursor {
		t.Fatalf("commitRes=%+v", commitRes)
	}
	aheadFrame := call(t, "msg-commit", map[string]any{"agent": "claude.fee", "seq": pollRes.Cursor + 50})
	if aheadFrame.OK || aheadFrame.Code != domain.CodeMsgCursorAhead || aheadFrame.Exit != 2 {
		t.Fatalf("aheadFrame=%+v", aheadFrame)
	}

	// 8. msg-wait over ExchangeLongWait woken by msg-receipt from claude.fee.
	waitDone := make(chan ResponseFrame, 1)
	waitErr := make(chan error, 1)
	go func() {
		rf, err := ExchangeLongWait(context.Background(), paths.SocketPath, RequestFrame{
			Proto: ProtocolVersion,
			Scope: emptyScope,
			Request: core.Request{
				Verb: "msg-wait",
				Args: map[string]any{
					"agent":       "gemini.aira",
					"auto_commit": true,
					"timeout_ms":  int64(5000),
				},
			},
		})
		if err != nil {
			waitErr <- err
			return
		}
		waitDone <- rf
	}()
	// Small yield so waiter dials & scans; even if receipt lands first, lost-wakeup/scan handles it!
	time.Sleep(15 * time.Millisecond)

	// Single msg-receipt: ack MSG-1.
	rcptFrame := call(t, "msg-receipt", map[string]any{
		"msg_id": "MSG-1",
		"by":     "claude.fee",
		"state":  "ack",
		"reason": "on it",
	})
	if !rcptFrame.OK {
		t.Fatalf("msg-receipt failed: %+v", rcptFrame)
	}
	var rcptRes domain.ReceiptResult
	if err := json.Unmarshal(rcptFrame.Data, &rcptRes); err != nil {
		t.Fatal(err)
	}
	if rcptRes.Receipt.State != domain.ReceiptStateAcked || rcptRes.Idempotent {
		t.Fatalf("rcptRes=%+v", rcptRes)
	}

	select {
	case err := <-waitErr:
		t.Fatalf("ExchangeLongWait error: %v", err)
	case wf := <-waitDone:
		if !wf.OK {
			t.Fatalf("msg-wait failed: %+v", wf)
		}
		var wr MsgWaitResponse
		if err := json.Unmarshal(wf.Data, &wr); err != nil {
			t.Fatal(err)
		}
		if len(wr.Receipts) != 1 || wr.Receipts[0].MsgID != "MSG-1" || wr.Receipts[0].State != domain.ReceiptStateAcked || wr.EOF {
			t.Fatalf("unexpected wait receipt payload: %+v", wr)
		}
	case <-testdeadline.After(3 * time.Second):
		t.Fatal("msg-wait did not wake on msg-receipt")
	}

	// Self-receipt refused with exit 2.
	selfFrame := call(t, "msg-receipt", map[string]any{
		"msg_id": "MSG-1",
		"by":     "gemini.aira",
		"state":  "ack",
	})
	if selfFrame.OK || selfFrame.Code != domain.CodeMsgSelfReceipt || selfFrame.Exit != 2 {
		t.Fatalf("selfFrame=%+v", selfFrame)
	}

	// Batch msg-receipt via items -> {results: [...]}.
	post2 := call(t, "msg-post", map[string]any{
		"from": "gemini.aira", "to": "claude.fee", "ticket": "FAST-42", "body": "second",
	})
	if !post2.OK {
		t.Fatalf("post2 failed: %+v", post2)
	}
	batchFrame := call(t, "msg-receipt", map[string]any{
		"items": []domain.ReceiptInput{
			{MsgID: "MSG-1", By: "claude.fee", State: domain.ReceiptStateDone, Reason: "merged"},
			{MsgID: "MSG-2", By: "claude.fee", State: domain.ReceiptStateAcked},
		},
	})
	if !batchFrame.OK {
		t.Fatalf("batch msg-receipt failed: %+v", batchFrame)
	}
	var batchRes MsgReceiptBatchResponse
	if err := json.Unmarshal(batchFrame.Data, &batchRes); err != nil {
		t.Fatal(err)
	}
	if len(batchRes.Results) != 2 || batchRes.Results[0].Receipt.State != domain.ReceiptStateDone || batchRes.Results[1].Receipt.State != domain.ReceiptStateAcked {
		t.Fatalf("batchRes=%+v", batchRes)
	}

	// Ticket summary now has open=2, unacked=0, total=2.
	sumFrame2 := call(t, "msg-ticket-summary", map[string]any{"ticket": "FAST-42"})
	var sum2 domain.TicketThreadSummary
	if err := json.Unmarshal(sumFrame2.Data, &sum2); err != nil {
		t.Fatal(err)
	}
	if sum2.Open != 2 || sum2.Unacked != 0 || sum2.Total != 2 {
		t.Fatalf("sum2=%+v", sum2)
	}

	// 9. msg-close notifies on non-idempotent close, silent on idempotent repeat.
	chBeforeClose := s.boardNotifier.Current()
	closeFrame := call(t, "msg-close", map[string]any{"msg_id": "MSG-1", "by": "gemini.aira"})
	if !closeFrame.OK {
		t.Fatalf("msg-close failed: %+v", closeFrame)
	}
	select {
	case <-chBeforeClose:
	default:
		t.Fatal("non-idempotent msg-close must notify boardNotifier")
	}
	chBeforeIdempClose := s.boardNotifier.Current()
	closeRepeat := call(t, "msg-close", map[string]any{"msg_id": "MSG-1", "by": "gemini.aira"})
	if !closeRepeat.OK {
		t.Fatalf("idempotent msg-close failed: %+v", closeRepeat)
	}
	select {
	case <-chBeforeIdempClose:
		t.Fatal("idempotent msg-close must not notify boardNotifier")
	default:
	}

	// 10. msg-redact notifies on non-idempotent redact, overwrites body, silent on repeat.
	chBeforeRedact := s.boardNotifier.Current()
	redactFrame := call(t, "msg-redact", map[string]any{"msg_id": "MSG-2", "by": "gemini.aira"})
	if !redactFrame.OK {
		t.Fatalf("msg-redact failed: %+v", redactFrame)
	}
	var redactRes domain.RedactResult
	if err := json.Unmarshal(redactFrame.Data, &redactRes); err != nil {
		t.Fatal(err)
	}
	if redactRes.Message.Body != domain.RedactedMsgBody || redactRes.Message.State != domain.MessageStateRedacted {
		t.Fatalf("redactRes=%+v", redactRes)
	}
	select {
	case <-chBeforeRedact:
	default:
		t.Fatal("non-idempotent msg-redact must notify boardNotifier")
	}
	chBeforeIdempRedact := s.boardNotifier.Current()
	redactRepeat := call(t, "msg-redact", map[string]any{"msg_id": "MSG-2", "by": "gemini.aira"})
	if !redactRepeat.OK {
		t.Fatalf("idempotent msg-redact failed: %+v", redactRepeat)
	}
	select {
	case <-chBeforeIdempRedact:
		t.Fatal("idempotent msg-redact must not notify boardNotifier")
	default:
	}

	// 11. msg-unsubscribe.
	unsubFrame := call(t, "msg-unsubscribe", map[string]any{"agent": "claude.fee"})
	if !unsubFrame.OK {
		t.Fatalf("msg-unsubscribe failed: %+v", unsubFrame)
	}
	var unsubRec domain.SubscriptionRecord
	if err := json.Unmarshal(unsubFrame.Data, &unsubRec); err != nil {
		t.Fatal(err)
	}
	if unsubRec.Active {
		t.Fatalf("expected inactive subscription after unsubscribe: %+v", unsubRec)
	}
}

func TestBoardUnavailableWhenBoardStoreNil(t *testing.T) {
	paths := testPaths(t)
	s := NewServer(paths)
	// Do NOT set s.BoardStore; in Wave 1 *store.DB does not yet implement domain.BoardStore.
	_, _ = startServer(t, s)

	resp, err := Exchange(context.Background(), paths.SocketPath, RequestFrame{
		Proto:   ProtocolVersion,
		Request: core.Request{Verb: "msg-ls"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// If Wave 2 has already wired *store.DB as domain.BoardStore, skip the nil check.
	if _, implemented := any(s.db).(domain.BoardStore); implemented {
		if !resp.OK {
			t.Fatalf("wired store.DB BoardStore failed msg-ls: %+v", resp)
		}
		return
	}
	if resp.OK || resp.Code != CodeUnavailable || resp.Exit != 4 {
		t.Fatalf("expected E_DAEMON_UNAVAILABLE exit 4 when BoardStore is nil, got %+v", resp)
	}
}

// Round-2 adversarial regression tests for P2-7, P2-8, P2-9, P2-10, and P3.
func TestDaemonBoardRound2Regressions(t *testing.T) {
	t.Run("P2-7 InitialScan bounded by wait timeout", func(t *testing.T) {
		ms := newMemBoardStore()
		ms.setOnPoll(func(ctx context.Context, input domain.PollInput, next func(context.Context, domain.PollInput) (domain.PollResult, error)) (domain.PollResult, error) {
			<-ctx.Done()
			return domain.PollResult{}, ctx.Err()
		})
		s := NewServer(testPaths(t))
		s.BoardStore = ms
		start := time.Now()
		resp := s.handleBoardWait(context.Background(), ms, map[string]any{
			"agent":      "agent-a",
			"timeout_ms": 60,
		})
		elapsed := time.Since(start)
		if resp.OK || resp.Code != domain.CodeMsgWaitTimeout || resp.Exit != 3 {
			t.Fatalf("slow InitialScan resp=%+v, want U_MSG_WAIT_TIMEOUT exit 3", resp)
		}
		if elapsed > time.Second {
			t.Fatalf("InitialScan wait exceeded timeout: %v", elapsed)
		}
	})

	t.Run("P2-8 commit reset, subscribe, and unsubscribe notify boardNotifier", func(t *testing.T) {
		ms := newMemBoardStore()
		s := NewServer(testPaths(t))
		s.BoardStore = ms
		_, _ = ms.PostMessage(context.Background(), domain.PostInput{From: "a", To: "b", Body: "hi"})

		ch := s.boardNotifier.Current()
		if resp := s.handleBoardCommit(context.Background(), ms, map[string]any{"agent": "b", "seq": 0, "reset": true}); !resp.OK {
			t.Fatalf("reset commit failed: %+v", resp)
		}
		select {
		case <-ch:
		default:
			t.Fatal("reset commit did not notify boardNotifier")
		}

		ch = s.boardNotifier.Current()
		if resp := s.handleBoardSubscribe(context.Background(), ms, map[string]any{"agent": "b", "projects": []string{"aira"}}); !resp.OK {
			t.Fatalf("subscribe failed: %+v", resp)
		}
		select {
		case <-ch:
		default:
			t.Fatal("subscribe did not notify boardNotifier")
		}

		ch = s.boardNotifier.Current()
		if resp := s.handleBoardUnsubscribe(context.Background(), ms, map[string]any{"agent": "b"}); !resp.OK {
			t.Fatalf("unsubscribe failed: %+v", resp)
		}
		select {
		case <-ch:
		default:
			t.Fatal("unsubscribe did not notify boardNotifier")
		}
	})

	t.Run("P2-9 daemon receipt batch is atomic", func(t *testing.T) {
		ms := newMemBoardStore()
		s := NewServer(testPaths(t))
		s.BoardStore = ms
		m1, _ := ms.PostMessage(context.Background(), domain.PostInput{From: "a", To: "b", Body: "ok"})
		m2, _ := ms.PostMessage(context.Background(), domain.PostInput{From: "a", To: "c", Body: "other"})
		resp := s.handleBoardReceipt(context.Background(), ms, map[string]any{
			"items": []domain.ReceiptInput{
				{MsgID: m1.Message.ID, By: "b", State: domain.ReceiptStateAcked},
				{MsgID: m2.Message.ID, By: "b", State: domain.ReceiptStateAcked},
			},
		})
		if resp.OK || resp.Code != domain.CodeMsgNotRecipient {
			t.Fatalf("atomic batch resp=%+v, want E_MSG_NOT_RECIPIENT", resp)
		}
		got, _ := ms.GetMessage(context.Background(), m1.Message.ID, true)
		if len(got.ReceiptItems) != 0 {
			t.Fatalf("partial receipt committed on %s: %+v", m1.Message.ID, got.ReceiptItems)
		}
	})

	t.Run("P2-10 nested subscribe filters preserve true defaults", func(t *testing.T) {
		ms := newMemBoardStore()
		s := NewServer(testPaths(t))
		s.BoardStore = ms
		resp := s.handleBoardSubscribe(context.Background(), ms, map[string]any{
			"agent": "b",
			"filters": map[string]any{
				"projects": []string{"aira"},
			},
		})
		if !resp.OK {
			t.Fatalf("nested subscribe failed: %+v", resp)
		}
		rec := resp.Data.(domain.SubscriptionRecord)
		if !rec.Filters.IncludeDirect || !rec.Filters.IncludeReceipts {
			t.Fatalf("nested subscribe zeroed defaults: %+v", rec.Filters)
		}
	})

	t.Run("P3 wait timeout_ms overflow refused", func(t *testing.T) {
		ms := newMemBoardStore()
		s := NewServer(testPaths(t))
		s.BoardStore = ms
		resp := s.handleBoardWait(context.Background(), ms, map[string]any{
			"agent":      "b",
			"timeout_ms": int64(1 << 60),
		})
		if resp.OK || resp.Code != domain.CodeMsgInvalid || resp.Exit != 2 {
			t.Fatalf("overflow wait resp=%+v, want E_MSG_INVALID exit 2", resp)
		}
	})

	t.Run("P2-8 TransitionScanTimeout preserves real cursor and never fabricates cursor 0", func(t *testing.T) {
		// Case 1: InitialScan times out before any scan completes (scans == 0) -> E_DAEMON_TIMEOUT (never cursor: 0 OK).
		sm0 := NewWaitExchangeSM(WaitTimeoutEmptyOK)
		if err := sm0.TransitionAdmit(true); err != nil {
			t.Fatal(err)
		}
		if err := sm0.TransitionScanTimeout(); err != nil {
			t.Fatal(err)
		}
		resp0, ok := sm0.Response()
		if !ok || resp0.OK || resp0.Code != CodeTimeout {
			t.Fatalf("initial scan timeout resp=%+v, want E_DAEMON_TIMEOUT (not fabricated cursor 0)", resp0)
		}

		// Case 2: ScanLoop times out after InitialScan established cursor=42 (scans == 1) -> OK preserving cursor=42!
		sm1 := NewWaitExchangeSM(WaitTimeoutEmptyOK)
		_ = sm1.TransitionAdmit(true)
		_, _ = sm1.TransitionScanResult(domain.PollResult{Cursor: 42, Inbox: []domain.Message{}, Receipts: []domain.Receipt{}}, nil)
		_ = sm1.TransitionBoardNotified()
		if err := sm1.TransitionScanTimeout(); err != nil {
			t.Fatal(err)
		}
		resp1, ok := sm1.Response()
		if !ok || !resp1.OK {
			t.Fatalf("scanloop timeout resp=%+v, want OK with preserved cursor", resp1)
		}
		pr, ok := resp1.Data.(domain.PollResult)
		if !ok || pr.Cursor != 42 {
			t.Fatalf("preserved poll result = %#v, want cursor=42", resp1.Data)
		}
	})
}
