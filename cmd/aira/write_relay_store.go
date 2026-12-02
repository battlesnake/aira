package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/store"
)

type storeOpRelay func(context.Context, daemon.StoreOpFrame) (daemon.ResponseFrame, error)

// writeRelayStore delegates the complete read surface to a query-only Store
// while overriding every state.db writer used by carved client-routed verbs.
// Any unoverridden writer reaches SQLite query_only and fails loudly.
type writeRelayStore struct {
	*store.Store
	scope daemon.WorktreeScope
	relay storeOpRelay
}

func newWriteRelayStore(readOnly *store.Store, scope daemon.WorktreeScope, relay storeOpRelay) *writeRelayStore {
	return &writeRelayStore{Store: readOnly, scope: scope, relay: relay}
}

// RegisterWorktreeBinding is the one state.db write performed by a
// client-routed verb (`worktree-register`). Without this override the embedded
// read-only Store would reach SQLite query_only and fail loudly.
func (s *writeRelayStore) RegisterWorktreeBinding(ctx context.Context, input domain.WorktreeBindingInput) (domain.WorktreeBinding, error) {
	frame, err := daemon.NewJSONStoreOp(s.scope, "register-worktree-binding", input)
	if err != nil {
		return domain.WorktreeBinding{}, err
	}
	var binding domain.WorktreeBinding
	if err := s.exchange(ctx, frame, &binding, false); err != nil {
		return domain.WorktreeBinding{}, err
	}
	if err := validateRelayedWorktreeBinding(binding, input, s.scope.WorktreeID); err != nil {
		return domain.WorktreeBinding{}, malformedStoreOpResult(frame.Op, err)
	}
	return binding, nil
}

// validateRelayedWorktreeBinding refuses a relayed result that does not
// describe the write that was actually requested, for this scope's checkout.
func validateRelayedWorktreeBinding(binding domain.WorktreeBinding, input domain.WorktreeBindingInput, worktreeID string) error {
	if strings.TrimSpace(binding.TicketID) == "" {
		return errors.New("binding names no ticket")
	}
	if binding.TicketID != strings.TrimSpace(input.TicketID) {
		return fmt.Errorf("binding names ticket %q, requested %q", binding.TicketID, input.TicketID)
	}
	if worktreeID != "" && binding.WorktreeID != worktreeID {
		return fmt.Errorf("binding names worktree %q, requested %q", binding.WorktreeID, worktreeID)
	}
	if strings.TrimSpace(binding.RegisteredAt) == "" {
		return errors.New("binding carries no registration time")
	}
	if binding.OwnerAttested && strings.TrimSpace(binding.Owner) == "" {
		return errors.New("binding is attested with no owner")
	}
	return nil
}

func malformedStoreOpResult(op string, err error) error {
	return fmt.Errorf("%s: malformed store-op result for %s: %v", daemon.CodeProtocol, op, err)
}

func (s *writeRelayStore) exchange(ctx context.Context, frame daemon.StoreOpFrame, result any, safeToRerun bool) error {
	if s == nil || s.relay == nil {
		return errors.New(daemon.CodeUnavailable + ": store relay is unavailable")
	}
	response, err := s.relay(ctx, frame)
	if err != nil {
		if daemon.IsStoreOpOutcomeUnknown(err) {
			hint := "operation was not retried"
			if safeToRerun {
				hint = "operation is safe to re-run"
			}
			return fmt.Errorf("U_DAEMON_OUTCOME_UNKNOWN: %s; %s", err, hint)
		}
		return err
	}
	if !response.OK {
		code := response.Code
		if code == "" {
			code = daemon.CodeInternal
		}
		message := strings.TrimSpace(response.Error)
		if message == "" {
			message = "relayed store operation failed"
		}
		if !strings.HasPrefix(message, code+":") {
			message = code + ": " + message
		}
		return errors.New(message)
	}
	if result == nil {
		return nil
	}
	if len(response.Data) == 0 {
		return errors.New(daemon.CodeProtocol + ": store operation response has no data")
	}
	if err := json.Unmarshal(response.Data, result); err != nil {
		return fmt.Errorf("%s: invalid store operation response: %w", daemon.CodeProtocol, err)
	}
	return nil
}

var _ core.Store = (*writeRelayStore)(nil)
