package daemon

import (
	"context"
	"fmt"
	"log"
	"time"

	"aira/internal/core"
	"aira/internal/domain"
	"aira/internal/runner"
)

// pluginListedFor is how long a session counts as reachable after an OpenCode
// plugin instance named it. The plugin asks every 30 seconds.
const pluginListedFor = 90 * time.Second

// pluginSession is one OpenCode session that a plugin instance names as its own.
type pluginSession struct {
	listed time.Time
	// given is the notice that the plugin was handed and has not reported on.
	given *domain.GivenNotice
}

func (s *Server) pluginListed(agent string) bool {
	s.boardWaitersMu.Lock()
	defer s.boardWaitersMu.Unlock()
	ses := s.pluginSessions[agent]
	return ses != nil && s.admitNowTime().Sub(ses.listed) < pluginListedFor
}

// listPluginSession notes that a plugin instance has agent's session. A waiter
// that connected before ends: see waiterRefusal.
func (s *Server) listPluginSession(agent string) {
	defer func() { dismissBoardWaiter(s.setBoardWaiter(agent, nil)) }() // runs unlocked
	s.boardWaitersMu.Lock()
	defer s.boardWaitersMu.Unlock()
	now := s.admitNowTime()
	for name, ses := range s.pluginSessions {
		if now.Sub(ses.listed) >= pluginListedFor {
			delete(s.pluginSessions, name)
		}
	}
	if s.pluginSessions[agent] == nil {
		s.pluginSessions[agent] = &pluginSession{}
	}
	s.pluginSessions[agent].listed = now
}

// swapGiven sets the notice that agent's plugin has yet to report on, nil for
// none, and returns the one before.
func (s *Server) swapGiven(agent string, n *domain.GivenNotice) *domain.GivenNotice {
	s.boardWaitersMu.Lock()
	defer s.boardWaitersMu.Unlock()
	ses := s.pluginSessions[agent]
	if ses == nil {
		return nil
	}
	old := ses.given
	ses.given = n
	return old
}

// boardWakeDue answers an OpenCode plugin instance, which asks every 30 seconds:
// it takes what became of the notices handed out before, and hands out those that
// are due for the sessions the instance names, and for no other.
//
// covers: AIRA-435
func (s *Server) boardWakeDue(ctx context.Context, args map[string]any) (core.Response, func(bool)) {
	none := func(bool) {}
	bs, ok := s.boardStore()
	if !ok {
		return boardErrorResponse(CodeUnavailable, CodeUnavailable+": board store is unavailable"), none
	}
	var in domain.PluginTickInput
	if err := decodeBoardArgs(args, &in); err != nil {
		return boardStoreErrorResponse(err), none
	}
	finish := func(agent string, n *domain.GivenNotice, out domain.WakeOutcome) {
		if n == nil {
			return
		}
		if err := bs.FinishWake(ctx, *n, out); err != nil {
			log.Printf("aira daemon: record board wake of %s: %v", agent, err)
		}
		s.countBoardWake(agent, out.Result)
	}
	for _, o := range in.Outcomes {
		agent, _ := runner.SessionName("opencode", o.SessionID)
		out := domain.WakeOutcome{Result: domain.WakeHanded}
		if o.Error != "" {
			out = domain.WakeOutcome{Result: domain.WakeNotWoken, Reason: fmt.Sprintf("opencode: %.200s", o.Error)}
		}
		finish(agent, s.swapGiven(agent, nil), out)
	}
	route := func(string) domain.WakeRoute { return domain.WakeRoute{Via: domain.WakeViaOpenCode} }
	res := domain.PluginTickResult{Notices: []domain.PluginNotice{}}
	given := map[string]domain.GivenNotice{}
	for _, id := range in.Sessions {
		agent, ok := runner.SessionName("opencode", id)
		if !ok {
			continue
		}
		s.listPluginSession(agent)
		d, err := bs.DecideWake(ctx, agent, true, route)
		if err != nil {
			log.Printf("aira daemon: board wake of %s: %v", agent, err)
			continue
		}
		if d.Attempt {
			s.swapGiven(agent, &d.Notice)
			given[agent] = d.Notice
			res.Notices = append(res.Notices, domain.PluginNotice{SessionID: id, Text: d.Notice.Text})
		}
	}
	return core.Response{OK: true, Code: "OK", Data: res}, func(wrote bool) {
		if wrote {
			return
		}
		for agent, n := range given {
			s.swapGiven(agent, nil)
			finish(agent, &n, domain.WakeOutcome{Result: domain.WakeNotWoken, Reason: "the OpenCode plugin did not take it"})
		}
	}
}
