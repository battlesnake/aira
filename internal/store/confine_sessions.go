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
// latest one recorded in the runs read: a session's from its own runs, a
// repository's from any session's. Latest session first.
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
		WHERE ended_at_ms >= ? AND owner <> '' GROUP BY owner, repo`, sinceMS)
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
	sessionNames, err := latestConfineNames(ctx, conn, "owner", "session_name", sinceMS)
	if err != nil {
		return nil, err
	}
	repoNames, err := latestConfineNames(ctx, conn, "repo", "repo_name", sinceMS)
	if err != nil {
		return nil, err
	}
	for _, owner := range marked {
		if byOwner[owner] != nil {
			continue
		}
		var repo string
		var repoName, sessionName sql.NullString
		var ended int64
		err := conn.QueryRowContext(ctx, `SELECT repo, repo_name, session_name, ended_at_ms FROM confine_runs
			WHERE owner = ? ORDER BY ended_at_ms DESC LIMIT 1`, owner).Scan(&repo, &repoName, &sessionName, &ended)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, translateDBError(err)
		}
		add(owner, repo, ended)
		sessionNames[owner] = sessionName.String
		if repoNames[repo] == "" {
			repoNames[repo] = repoName.String
		}
	}
	sessions := make([]runner.ConfineSession, 0, len(byOwner))
	for _, session := range byOwner {
		session.SessionName = sessionNames[session.Owner]
		for i := range session.Repos {
			session.Repos[i].RepoName = repoNames[session.Repos[i].Repo]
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

// latestConfineNames maps each value of key to the latest name recorded since
// sinceMS. With a lone MAX, SQLite takes the bare column from the row that holds
// the maximum.
func latestConfineNames(ctx context.Context, conn *sql.DB, key, name string, sinceMS int64) (map[string]string, error) {
	rows, err := conn.QueryContext(ctx, `SELECT `+key+`, `+name+`, MAX(ended_at_ms) FROM confine_runs
		WHERE ended_at_ms >= ? AND `+name+` IS NOT NULL GROUP BY `+key, sinceMS)
	if err != nil {
		return nil, translateDBError(err)
	}
	defer rows.Close()
	names := map[string]string{}
	for rows.Next() {
		var of, latest string
		var ended int64
		if err := rows.Scan(&of, &latest, &ended); err != nil {
			return nil, translateDBError(err)
		}
		names[of] = latest
	}
	return names, translateDBError(rows.Err())
}
