package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"

	"aira/internal/runner"
)

// ConfineSessions reads which sessions have run a confined job (AIRA-434): each
// owner with a run that ended at or after sinceMS, with its repositories in that
// window, and for each marked owner without one its latest run. A name is the
// latest one recorded: a session's in its own runs, a repository's in any
// session's. Runs of no known owner are left out. Latest session first.
func (db *DB) ConfineSessions(ctx context.Context, sinceMS int64, marked []string) ([]runner.ConfineSession, error) {
	conn, err := db.getConfineReadDB(ctx)
	if err != nil {
		return nil, translateDBError(err)
	}
	byOwner := map[string]*runner.ConfineSession{}
	add := func(owner, repo string, endedMS int64) {
		session := byOwner[owner]
		if session == nil {
			session = &runner.ConfineSession{Owner: owner}
			byOwner[owner] = session
		}
		session.LastEndedMS = max(session.LastEndedMS, endedMS)
		session.Repos = append(session.Repos, runner.ConfineSessionRepo{Repo: repo, LastEndedMS: endedMS})
	}
	rows, err := conn.QueryContext(ctx, `SELECT owner, repo, MAX(ended_at_ms) FROM confine_runs
		WHERE ended_at_ms >= ? AND owner NOT IN ('', ?) GROUP BY owner, repo`, sinceMS, runner.ConfineUnknownOwner)
	if err != nil {
		return nil, translateDBError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var owner, repo string
		var ended int64
		if err := rows.Scan(&owner, &repo, &ended); err != nil {
			return nil, translateDBError(err)
		}
		add(owner, repo, ended)
	}
	if err := rows.Err(); err != nil {
		return nil, translateDBError(err)
	}
	for _, owner := range marked {
		if byOwner[owner] != nil {
			continue
		}
		var repo string
		var ended int64
		err := conn.QueryRowContext(ctx, `SELECT repo, ended_at_ms FROM confine_runs
			WHERE owner = ? ORDER BY ended_at_ms DESC LIMIT 1`, owner).Scan(&repo, &ended)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, translateDBError(err)
		}
		add(owner, repo, ended)
	}
	sessions := make([]runner.ConfineSession, 0, len(byOwner))
	for _, session := range byOwner {
		if session.SessionName, err = latestConfineName(ctx, conn, "owner", "session_name", session.Owner); err != nil {
			return nil, err
		}
		for i, seen := range session.Repos {
			if session.Repos[i].RepoName, err = latestConfineName(ctx, conn, "repo", "repo_name", seen.Repo); err != nil {
				return nil, err
			}
		}
		slices.SortFunc(session.Repos, func(a, b runner.ConfineSessionRepo) int {
			return cmp.Or(cmp.Compare(b.LastEndedMS, a.LastEndedMS), cmp.Compare(a.Repo, b.Repo))
		})
		sessions = append(sessions, *session)
	}
	slices.SortFunc(sessions, func(a, b runner.ConfineSession) int {
		return cmp.Or(cmp.Compare(b.LastEndedMS, a.LastEndedMS), cmp.Compare(a.Owner, b.Owner))
	})
	return sessions, nil
}

// latestConfineName is the latest name recorded for value, "" when there is none:
// a later run that recorded no name hides nothing. Each name column has an index
// of the rows that hold one, so this is one probe.
func latestConfineName(ctx context.Context, conn *sql.DB, key, name, value string) (string, error) {
	var latest string
	err := conn.QueryRowContext(ctx, `SELECT `+name+` FROM confine_runs
		WHERE `+key+` = ? AND `+name+` IS NOT NULL ORDER BY ended_at_ms DESC LIMIT 1`, value).Scan(&latest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", translateDBError(err)
	}
	return latest, nil
}
