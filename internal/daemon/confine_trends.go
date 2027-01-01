package daemon

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"aira/internal/core"
	"aira/internal/runner"
)

// trendsCache keeps the last reply of each window, so however many screens are
// open the history is read once per cache period.
type trendsCache struct {
	mu      sync.Mutex
	replies map[string]trendsReply
}

type trendsReply struct {
	at     time.Time
	result runner.ConfineTrendsResult
}

type trendsReader func(context.Context, runner.ConfineTrendsWindow, time.Time) (runner.ConfineTrendsResult, error)

// get holds the lock over the read: a second caller wants the same reply.
func (c *trendsCache) get(window runner.ConfineTrendsWindow, now time.Time, timeout time.Duration, read trendsReader) (runner.ConfineTrendsResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if last, ok := c.replies[window.Name]; ok && !now.Before(last.at) && now.Sub(last.at) < window.Cache {
		return last.result, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	result, err := read(ctx, window, now)
	if err == nil {
		if c.replies == nil {
			c.replies = map[string]trendsReply{}
		}
		c.replies[window.Name] = trendsReply{at: now, result: result}
	}
	return result, err
}

// confineTrends handles the project-less "confine-trends" query verb (AIRA-442),
// for the Stats view of `aira top`. A read that fails or times out is unevaluated.
func (s *Server) confineTrends(args map[string]any) core.Response {
	if err := runner.ValidateConfineOwner(stringArg(args, "owner")); err != nil {
		return confineManagementError(fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: owner: %w", err))
	}
	window, err := runner.ParseConfineTrendsWindow(stringArg(args, "since"))
	if err != nil {
		return confineManagementError(err)
	}
	if s.db == nil {
		err = errors.New("the state database is unavailable")
	}
	var result runner.ConfineTrendsResult
	if err == nil {
		result, err = s.trends.get(window, time.Now(), dumpHistoryTimeout, s.db.ConfineTrends)
	}
	if err != nil {
		return core.Response{OK: true, Code: "UNEVALUATED", Exit: 3, Data: runner.ConfineTrendsResult{
			Verdict: "unevaluated", Reason: "the history was not read: " + err.Error(), Window: window.Name}}
	}
	return core.Response{OK: true, Code: "OK", Data: result}
}
