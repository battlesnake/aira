package domain

import "slices"

// SubscriptionState is the durable state of SubscriptionSM.
type SubscriptionState string

const (
	SubscriptionStateAbsent SubscriptionState = "absent"
	SubscriptionStateActive SubscriptionState = "active"
	// SubscriptionStateOff records an explicit unsubscribe. Absent means the
	// agent never chose and gets the broadcasts of the projects it works in.
	SubscriptionStateOff SubscriptionState = "off"
)

// SubscriptionSM owns one agent's optional declarative filter preset (1:1 under
// SubscriberRootSM). It holds zero liveness or presence state, and ad-hoc
// poll/wait filters evaluate via MatchMessageWithFilters without mutating it.
type SubscriptionSM struct {
	agent   string
	state   SubscriptionState
	filters SubscriptionFilters
}

// NewSubscriptionSM constructs an Absent SubscriptionSM for agent.
func NewSubscriptionSM(agent string) (SubscriptionSM, error) {
	if err := RequireBoardAgent(agent); err != nil {
		return SubscriptionSM{}, err
	}
	return SubscriptionSM{
		agent:   agent,
		state:   SubscriptionStateAbsent,
		filters: DefaultSubscriptionFilters(),
	}, nil
}

// RestoreSubscriptionSM rehydrates an Active SubscriptionSM from a persisted
// board_subscriptions row.
func RestoreSubscriptionSM(agent string, filters SubscriptionFilters) (SubscriptionSM, error) {
	if err := RequireBoardAgent(agent); err != nil {
		return SubscriptionSM{}, err
	}
	norm, err := filters.Normalised()
	if err != nil {
		return SubscriptionSM{}, err
	}
	return SubscriptionSM{
		agent:   agent,
		state:   SubscriptionStateActive,
		filters: norm,
	}, nil
}

// Read-only accessors.
func (sm *SubscriptionSM) Agent() string            { return sm.agent }
func (sm *SubscriptionSM) State() SubscriptionState { return sm.state }
func (sm *SubscriptionSM) Active() bool             { return sm != nil && sm.state == SubscriptionStateActive }

// Filters returns a defensive copy of the saved filters (or default filters
// when Absent or Off).
func (sm *SubscriptionSM) Filters() SubscriptionFilters {
	if sm == nil || sm.state != SubscriptionStateActive {
		return DefaultSubscriptionFilters()
	}
	return sm.filters.Clone()
}

// Subscribe transitions Absent | Active | Off -> Active(normalised filters).
// Returns (false, nil) if already Active with identical normalized filters.
func (sm *SubscriptionSM) Subscribe(filters SubscriptionFilters) (bool, error) {
	if sm == nil {
		return false, newBoardError(CodeMsgInvalid, "subscription state machine is nil")
	}
	norm, err := filters.Normalised()
	if err != nil {
		return false, err
	}
	if sm.state == SubscriptionStateActive && subscriptionFiltersEqual(sm.filters, norm) {
		return false, nil
	}
	sm.state = SubscriptionStateActive
	sm.filters = norm
	return true, nil
}

// Unsubscribe transitions Absent | Active -> Off. Unsubscribing when already
// Off is an idempotent no-op returning false.
func (sm *SubscriptionSM) Unsubscribe() bool {
	if sm == nil || sm.state == SubscriptionStateOff {
		return false
	}
	sm.state = SubscriptionStateOff
	sm.filters = DefaultSubscriptionFilters()
	return true
}

// Matches evaluates whether msg belongs in agent's inbox under this
// SubscriptionSM's effective declarative filters. Pure predicate: never mutates sm.
func (sm *SubscriptionSM) Matches(msg Message, agent string) bool {
	return MatchMessageWithFilters(sm.Filters(), msg, agent)
}

// MatchesReceipt evaluates whether a receipt routed to targetAgent belongs in
// agent's receipts bucket under this SubscriptionSM's effective filters.
func (sm *SubscriptionSM) MatchesReceipt(targetAgent, agent string) bool {
	return MatchReceiptWithFilters(sm.Filters(), targetAgent, agent)
}

// MatchMessageWithFilters evaluates msg against an explicit SubscriptionFilters
// value (used both by SubscriptionSM.Matches and ad-hoc poll/wait overrides).
//
// Rules:
//  1. Empty agent or self-authored message (msg.From == agent) never matches.
//  2. Direct messages (msg.To != "") match iff msg.To == agent && filters.IncludeDirect.
//  3. Broadcast messages (msg.To == "") match iff at least one scope slice
//     (Projects, Channels, Tickets, Kinds) is non-empty AND every non-empty
//     slice contains msg's corresponding field.
func MatchMessageWithFilters(filters SubscriptionFilters, msg Message, agent string) bool {
	if agent == "" || msg.From == agent {
		return false
	}
	if msg.To != "" {
		return msg.To == agent && filters.IncludeDirect
	}
	if !filters.hasScope() {
		return false
	}
	if len(filters.Projects) > 0 && !slices.Contains(filters.Projects, msg.Project) {
		return false
	}
	if len(filters.Channels) > 0 && !slices.Contains(filters.Channels, msg.Channel) {
		return false
	}
	if len(filters.Tickets) > 0 && !slices.Contains(filters.Tickets, msg.Ticket) {
		return false
	}
	if len(filters.Kinds) > 0 && !slices.Contains(filters.Kinds, msg.Kind) {
		return false
	}
	return true
}

// MatchReceiptWithFilters evaluates whether a receipt routed to targetAgent
// belongs in agent's receipts bucket.
func MatchReceiptWithFilters(filters SubscriptionFilters, targetAgent, agent string) bool {
	if agent == "" || targetAgent != agent {
		return false
	}
	return filters.IncludeReceipts
}

func subscriptionFiltersEqual(a, b SubscriptionFilters) bool {
	return a.IncludeDirect == b.IncludeDirect &&
		a.IncludeReceipts == b.IncludeReceipts &&
		slices.Equal(a.Projects, b.Projects) &&
		slices.Equal(a.Channels, b.Channels) &&
		slices.Equal(a.Tickets, b.Tickets) &&
		slices.Equal(a.Kinds, b.Kinds)
}
