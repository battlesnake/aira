package store

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"aira/internal/domain"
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
			agents = append(agents, domain.BoardAgent{Agent: agent, Projects: []string{}, LastSeen: at})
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
		reader, err := loadBoardReader(ctx, conn, agent.Agent)
		if err != nil {
			return nil, nil, err
		}
		if reader.Receives(msg) {
			names = append(names, agent.Agent)
		}
	}
	return names, known, nil
}

// boardAudience counts the recently active agents that receive msg and, when
// there are none, says why.
//
// covers: AIRA-425
func (db *DB) boardAudience(ctx context.Context, msg domain.Message) (count int, warning string, err error) {
	err = db.withBoardRead(ctx, func(conn *sql.Conn) error {
		names, known, err := loadAudience(ctx, conn, msg, db.boardNowUTC())
		if count = len(names); err == nil && count == 0 {
			warning = domain.EmptyAudienceWarning(msg, known)
		}
		return err
	})
	return count, warning, err
}

// ListAgents returns the most recently seen agents, optionally only those that
// have worked in project.
//
// covers: AIRA-425
func (db *DB) ListAgents(ctx context.Context, project string) (domain.ListAgentsResult, error) {
	project = strings.TrimSpace(project)
	if err := domain.ValidateBoardLabel("project", project); err != nil {
		return domain.ListAgentsResult{}, err
	}
	var res domain.ListAgentsResult
	err := db.withBoardRead(ctx, func(conn *sql.Conn) error {
		agents, err := loadBoardAgents(ctx, conn)
		if err != nil {
			return err
		}
		if project != "" {
			agents = slices.DeleteFunc(agents, func(a domain.BoardAgent) bool { return !slices.Contains(a.Projects, project) })
		}
		res.Total, res.Agents = len(agents), agents[:min(len(agents), domain.DefaultMsgListLimit)]
		now := db.boardNowUTC()
		for i := range res.Agents {
			a := &res.Agents[i]
			u, err := loadUnreadBoard(ctx, conn, a.Agent, now)
			if err != nil {
				return err
			}
			counts, err := u.counts(ctx, conn, now)
			if err != nil {
				return err
			}
			a.Unread, a.UnreadDirect, a.UnreadMore = counts.Total(), counts.Direct, counts.AtLeast
			a.Harness, a.LastWake = u.session.harness, u.session.lastWake()
		}
		res.WakeOff, err = loadWakeOff(ctx, conn)
		return err
	})
	return res, err
}
