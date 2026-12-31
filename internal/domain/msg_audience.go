package domain

import (
	"fmt"
	"slices"
	"time"
)

const (
	// BoardBacklogWindow is how much older than an agent's first contact with a
	// project a broadcast may be and still reach it. 72 hours covers a weekend.
	BoardBacklogWindow = 72 * time.Hour
	// BoardActiveWindow is how recently an agent must have used the board to be
	// counted in a post's audience.
	BoardActiveWindow = 24 * time.Hour
	// BoardContactRefresh limits how often a poll rewrites last_seen.
	BoardContactRefresh = 10 * time.Minute
)

// BoardReader decides which messages one agent receives. Poll, wait, the hook
// nudge and a post's audience count all ask it, so they cannot disagree.
//
// covers: AIRA-425
type BoardReader struct {
	agent   string
	filters SubscriptionFilters
	// projects maps each project the agent has worked in to its first contact
	// there. It is nil when the agent chose its own scopes or unsubscribed.
	projects map[string]time.Time
}

// NewBoardReader builds the reader for sub's agent. adhoc, when set, replaces
// the saved filters for one call.
func NewBoardReader(sub SubscriptionSM, adhoc *SubscriptionFilters, projects map[string]time.Time) BoardReader {
	r := BoardReader{agent: sub.Agent(), filters: sub.Filters()}
	if sub.State() != SubscriptionStateOff && !r.filters.hasScope() {
		r.projects = projects
	}
	if adhoc != nil {
		r.filters = *adhoc
		if adhoc.hasScope() {
			r.projects = nil
		}
	}
	return r
}

// Receives reports whether msg belongs in the agent's inbox: it is direct, it
// matches the filters, or it is a broadcast to a project the agent works in.
func (r BoardReader) Receives(msg Message) bool {
	if MatchMessageWithFilters(r.filters, msg, r.agent) {
		return true
	}
	if msg.To != "" || msg.Project == "" || msg.From == r.agent {
		return false
	}
	first, worksThere := r.projects[msg.Project]
	return worksThere && openAtFirstContact(msg, first)
}

// Recipient reports whether msg is addressed to the agent: it is the direct
// target, or it receives this broadcast.
func (r BoardReader) Recipient(msg Message) bool {
	if msg.To != "" {
		return msg.To == r.agent && msg.From != r.agent
	}
	return r.Receives(msg)
}

// openAtFirstContact admits everything posted from first on and, before that,
// what was at most BoardBacklogWindow old and still open. It depends only on
// stored times, so a nudge and a later poll agree.
func openAtFirstContact(msg Message, first time.Time) bool {
	created, err := time.Parse(time.RFC3339Nano, msg.CreatedAt)
	if err != nil || created.Before(first.Add(-BoardBacklogWindow)) {
		return false
	}
	if !created.Before(first) {
		return true
	}
	endedBy := func(raw string) bool {
		at, err := time.Parse(time.RFC3339Nano, raw)
		return err == nil && !at.After(first)
	}
	return msg.State != MessageStateRedacted && !endedBy(msg.ClosedAt) && !endedBy(msg.ExpiresAt)
}

// BoardAgent is one identity the board has seen. LastSeen is its last contact
// with the board and does not say that the session is alive.
type BoardAgent struct {
	Agent    string   `json:"agent"`
	Projects []string `json:"projects"`
	LastSeen string   `json:"last_seen"`
	// Unread and UnreadDirect count what its next unscoped poll returns;
	// UnreadMore says that others follow.
	Unread       int  `json:"unread"`
	UnreadDirect int  `json:"unread_direct"`
	UnreadMore   bool `json:"unread_more,omitempty"`
	// Harness is set once a hook of that harness has checked the board.
	Harness string `json:"harness,omitempty"`
	// WakeVia is the route by which it can be woken now, empty when there is none.
	WakeVia string `json:"wake_via,omitempty"`
	// LastWake is its last wake attempt.
	LastWake *Wake `json:"last_wake,omitempty"`
}

// ListAgentsResult holds the most recently seen agents; Total counts them all.
type ListAgentsResult struct {
	Agents []BoardAgent `json:"agents"`
	Total  int          `json:"total"`
	// WakeOff is the owner's switch.
	WakeOff bool `json:"wake_off,omitempty"`
	// Connected counts, per harness, the sessions whose waiter or plugin is
	// connected now, of all agents.
	Connected map[string]int `json:"connected,omitempty"`
}

// EmptyAudienceWarning explains to a sender why nobody is told about msg and
// what to do about it. known lists every agent the board has seen.
func EmptyAudienceWarning(msg Message, known []BoardAgent) string {
	const find = "`aira msg agents` lists the names"
	if msg.To != "" && msg.To == msg.From {
		return fmt.Sprintf("%q is your own name, and a session does not receive its own posts; %s of other sessions.", msg.To, find)
	}
	if msg.To != "" {
		for _, a := range known {
			if a.Agent == msg.To {
				return fmt.Sprintf("%q last used the board at %s; its session may have ended, or it refuses direct messages (%s).", msg.To, a.LastSeen, find)
			}
		}
		return fmt.Sprintf("%q has never used the board; check the name (%s).", msg.To, find)
	}
	text := fmt.Sprintf("no session active in the last %d hours receives this message.", int(BoardActiveWindow.Hours()))
	if msg.Project == "" {
		return text + " Only sessions subscribed to its channel or ticket get it; add --project <P> to reach everyone working in a project, or --to <agent> to reach one (" + find + ")."
	}
	if !slices.ContainsFunc(known, func(a BoardAgent) bool { return slices.Contains(a.Projects, msg.Project) }) {
		text += fmt.Sprintf(" No session has worked in project %q yet; `aira msg agents` shows the project names in use.", msg.Project)
	}
	return text + fmt.Sprintf(" A session that starts in project %s within %d hours gets it while it is open. To reach one session now, use --to <agent> (%s).", msg.Project, int(BoardBacklogWindow.Hours()), find)
}
