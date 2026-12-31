package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"aira/internal/domain"
	"aira/internal/runner"
)

// loadBoardContacts returns each project agent has polled from with the time of
// its first poll there, and its most recent contact with each.
func loadBoardContacts(ctx context.Context, conn *sql.Conn, agent string) (first, last map[string]time.Time, err error) {
	rows, err := conn.QueryContext(ctx, `SELECT project, first_seen, last_seen FROM board_contacts WHERE agent = ?`, agent)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	first, last = map[string]time.Time{}, map[string]time.Time{}
	for rows.Next() {
		var project, firstRaw, lastRaw string
		if err := rows.Scan(&project, &firstRaw, &lastRaw); err != nil {
			return nil, nil, err
		}
		if first[project], err = time.Parse(time.RFC3339Nano, firstRaw); err != nil {
			return nil, nil, err
		}
		if last[project], err = time.Parse(time.RFC3339Nano, lastRaw); err != nil {
			return nil, nil, err
		}
	}
	return first, last, rows.Err()
}

// TouchBoardContact remembers that agent polled from the named projects, or
// from outside any. It writes only for a new pair or a last_seen older than
// domain.BoardContactRefresh, so most polls stay read-only here.
//
// covers: AIRA-425
func (db *DB) TouchBoardContact(ctx context.Context, agent string, projects []string) error {
	if len(projects) == 0 {
		projects = []string{""}
	}
	now := db.boardNowUTC()
	var due []string
	err := db.withBoardRead(ctx, func(conn *sql.Conn) error {
		_, last, err := loadBoardContacts(ctx, conn, agent)
		for _, project := range projects {
			project = strings.TrimSpace(project)
			if at, seen := last[project]; !seen || now.Sub(at) >= domain.BoardContactRefresh {
				due = append(due, project)
			}
		}
		return err
	})
	if err != nil || len(due) == 0 {
		return err
	}
	return db.withBoardImmediate(ctx, func(conn *sql.Conn) error {
		for _, project := range due {
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO board_contacts(agent, project, first_seen, last_seen) VALUES(?1, ?2, ?3, ?3)
				ON CONFLICT(agent, project) DO UPDATE SET last_seen = excluded.last_seen`,
				agent, project, formatBoardTime(now)); err != nil {
				return err
			}
		}
		return nil
	})
}

// loadBoardAgents returns every agent the board has seen do anything, most
// recent first. Being named in --to does not count: that is how a misspelt
// recipient would come to look known.
func loadBoardAgents(ctx context.Context, conn *sql.Conn) ([]domain.BoardAgent, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT agent, project, at FROM (
			SELECT agent, project, last_seen AS at FROM board_contacts
			UNION ALL SELECT agent, '', updated_at FROM board_cursors
			UNION ALL SELECT agent, '', updated_at FROM board_subscriptions
			UNION ALL SELECT from_agent, '', MAX(created_at) FROM board_messages GROUP BY from_agent
			UNION ALL SELECT by_agent, '', MAX(updated_at) FROM board_receipts GROUP BY by_agent
		) ORDER BY at DESC, agent, project`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	agents := []domain.BoardAgent{}
	index := map[string]int{}
	for rows.Next() {
		var agent, project, at string
		if err := rows.Scan(&agent, &project, &at); err != nil {
			return nil, err
		}
		i, seen := index[agent]
		if !seen {
			i = len(agents)
			index[agent] = i
			agents = append(agents, domain.BoardAgent{Agent: agent, Harness: runner.SessionHarnessOf(agent), Projects: []string{}, LastSeen: at})
		}
		if project != "" {
			agents[i].Projects = append(agents[i].Projects, project)
		}
	}
	for i := range agents {
		slices.Sort(agents[i].Projects)
	}
	return agents, rows.Err()
}

// loadBoardReader builds agent's reader. An agent that has never polled is read
// as if its first poll came now.
func loadBoardReader(ctx context.Context, conn *sql.Conn, agent string, now time.Time) (domain.BoardReader, error) {
	sub, _, err := loadSubscriptionSM(ctx, conn, agent)
	if err != nil {
		return domain.BoardReader{}, err
	}
	contacts, _, err := loadBoardContacts(ctx, conn, agent)
	if err != nil {
		return domain.BoardReader{}, err
	}
	if len(contacts) == 0 {
		contacts[""] = now
	}
	return domain.NewBoardReader(sub, nil, contacts), nil
}

// loadAudience names the recently active agents that receive msg, most recent
// first, and returns every agent the board knows.
func loadAudience(ctx context.Context, conn *sql.Conn, msg domain.Message, now time.Time) (names []string, known []domain.BoardAgent, err error) {
	if known, err = loadBoardAgents(ctx, conn); err != nil {
		return nil, nil, err
	}
	cutoff := now.Add(-domain.BoardActiveWindow)
	for _, agent := range known {
		if at, err := time.Parse(time.RFC3339Nano, agent.LastSeen); err != nil || at.Before(cutoff) {
			continue
		}
		reader, err := loadBoardReader(ctx, conn, agent.Agent, now)
		if err != nil {
			return nil, nil, err
		}
		if reader.Receives(msg) {
			names = append(names, agent.Agent)
		}
	}
	return names, known, nil
}

// boardAudience names the recently active agents that receive msg and, when
// there are none, says why.
//
// covers: AIRA-425
func (db *DB) boardAudience(ctx context.Context, msg domain.Message) (names []string, warning string, err error) {
	err = db.withBoardRead(ctx, func(conn *sql.Conn) error {
		var known []domain.BoardAgent
		names, known, err = loadAudience(ctx, conn, msg, db.boardNowUTC())
		if err == nil && len(names) == 0 {
			warning = domain.EmptyAudienceWarning(msg, known)
		}
		return err
	})
	return names, warning, err
}

// checkEveryoneRate refuses a post to every session when from has already sent
// domain.BoardEveryoneLimit of them within domain.BoardEveryoneWindow.
//
// covers: AIRA-436
func checkEveryoneRate(ctx context.Context, conn *sql.Conn, from string, now time.Time) error {
	var raw string
	err := conn.QueryRowContext(ctx, `
		SELECT created_at FROM board_messages WHERE from_agent = ? AND project = ?
		ORDER BY seq DESC LIMIT 1 OFFSET ?`, from, domain.BoardEveryProject, domain.BoardEveryoneLimit-1).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	oldest, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return err
	}
	if next := oldest.Add(domain.BoardEveryoneWindow); now.Before(next) {
		return &domain.BoardError{Code: domain.CodeMsgRateLimited, Message: fmt.Sprintf(
			"%q has posted to every session %d times in the last hour; the next one is accepted at %s, and a post to one project or one session now",
			from, domain.BoardEveryoneLimit, formatBoardTime(next))}
	}
	return nil
}

// countUnread sets on each of agents its unread messages, those after its read
// position that its reader receives, and what is stored about waking it.
//
// covers: AIRA-436
func countUnread(ctx context.Context, conn *sql.Conn, agents []domain.BoardAgent, now time.Time) error {
	if len(agents) == 0 {
		return nil
	}
	readers := make([]domain.BoardReader, len(agents))
	since := make([]int64, len(agents))
	for i := range agents {
		session, err := loadBoardSession(ctx, conn, agents[i].Agent)
		if err != nil {
			return err
		}
		since[i], agents[i].LastWake = session.readSeq, session.lastWake()
		if session.harness == "codex" {
			agents[i].WakeVia = domain.WakeViaCodex
		}
		if readers[i], err = loadBoardReader(ctx, conn, agents[i].Agent, now); err != nil {
			return err
		}
	}
	rows, err := conn.QueryContext(ctx, `
		SELECT seq, created_at, from_agent, to_agent, project, channel, ticket, kind, state, expires_at, closed_at
		FROM board_messages WHERE seq > ?`, slices.Min(since))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var m domain.Message
		if err := rows.Scan(&m.Seq, &m.CreatedAt, &m.From, &m.To, &m.Project, &m.Channel, &m.Ticket, &m.Kind, &m.State, &m.ExpiresAt, &m.ClosedAt); err != nil {
			return err
		}
		for i := range agents {
			if m.Seq > since[i] && readers[i].Receives(m) {
				agents[i].Unread++
				if m.To != "" {
					agents[i].UnreadDirect++
				}
			}
		}
	}
	return rows.Err()
}

// ListAgents returns the most recently seen agents, optionally only those that
// have worked in project or whose name carries harness's session prefix.
//
// covers: AIRA-425, AIRA-436
func (db *DB) ListAgents(ctx context.Context, project, harness string) (domain.ListAgentsResult, error) {
	project, harness = strings.TrimSpace(project), strings.TrimSpace(harness)
	if err := domain.ValidateBoardLabel("project", project); err != nil {
		return domain.ListAgentsResult{}, err
	}
	if harness != "" && harness != runner.UnknownHarness && !runner.IsSessionHarness(harness) {
		return domain.ListAgentsResult{}, &domain.BoardError{Code: domain.CodeMsgInvalid, Message: fmt.Sprintf("harness %q is not one that aira knows; `aira msg agents` shows each session's harness", harness)}
	}
	var result domain.ListAgentsResult
	err := db.withBoardRead(ctx, func(conn *sql.Conn) error {
		agents, err := loadBoardAgents(ctx, conn)
		if err != nil {
			return err
		}
		agents = slices.DeleteFunc(agents, func(a domain.BoardAgent) bool {
			return project != "" && !slices.Contains(a.Projects, project) || harness != "" && a.Harness != harness
		})
		result = domain.ListAgentsResult{Agents: agents[:min(len(agents), domain.DefaultMsgListLimit)], Total: len(agents)}
		if result.WakeOff, err = loadWakeOff(ctx, conn); err != nil {
			return err
		}
		return countUnread(ctx, conn, result.Agents, db.boardNowUTC())
	})
	return result, err
}
