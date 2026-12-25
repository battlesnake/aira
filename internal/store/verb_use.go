package store

import (
	"context"
	"database/sql"
	"time"
)

// VerbUseRow is how often one verb was invoked on one UTC day, through one face
// and by one harness kind.
type VerbUseRow struct {
	Day     string `json:"day"`
	Verb    string `json:"verb"`
	Face    string `json:"face"`
	Harness string `json:"harness"`
	Count   int64  `json:"count"`
}

// VerbUseReport is the counts of the last Days UTC days, today included.
// CountingSince is the first day anything was counted, and absent when nothing
// ever was: a verb with no row was unused only since then.
type VerbUseReport struct {
	CountingSince string       `json:"counting_since,omitempty"`
	Days          int          `json:"days"`
	Rows          []VerbUseRow `json:"rows"`
}

const verbUseDayFormat = "2006-01-02"

// RecordVerbUse adds one to a daily count. It lives in confine.db with the other
// telemetry, so it never waits behind a coordination write.
//
// covers: AIRA-418
func (db *DB) RecordVerbUse(ctx context.Context, at time.Time, verb, face, harness string) error {
	conn, err := db.getConfineDB(ctx)
	if err != nil {
		return translateDBError(err)
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO verb_use(day, verb, face, harness, count) VALUES(?,?,?,?,1)
		ON CONFLICT(day, verb, face, harness) DO UPDATE SET count = count + 1`,
		at.UTC().Format(verbUseDayFormat), verb, face, harness)
	return translateDBError(err)
}

// VerbUse reads the counts of the last days UTC days ending at now.
func (db *DB) VerbUse(ctx context.Context, now time.Time, days int) (VerbUseReport, error) {
	report := VerbUseReport{Days: days, Rows: []VerbUseRow{}}
	conn, err := db.getConfineReadDB(ctx)
	if err != nil {
		return report, translateDBError(err)
	}
	// One read transaction: the first-day line and the rows come from the same
	// snapshot, so a count landing between the two reads cannot produce rows
	// with no counting-since day.
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return report, translateDBError(err)
	}
	defer func() { _ = tx.Rollback() }()
	var since sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT MIN(day) FROM verb_use`).Scan(&since); err != nil {
		return report, translateDBError(err)
	}
	report.CountingSince = since.String
	rows, err := tx.QueryContext(ctx, `SELECT day, verb, face, harness, count FROM verb_use
		WHERE day >= ? ORDER BY day DESC, verb, face, harness`,
		now.UTC().AddDate(0, 0, 1-days).Format(verbUseDayFormat))
	if err != nil {
		return report, translateDBError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var row VerbUseRow
		if err := rows.Scan(&row.Day, &row.Verb, &row.Face, &row.Harness, &row.Count); err != nil {
			return report, translateDBError(err)
		}
		report.Rows = append(report.Rows, row)
	}
	return report, translateDBError(rows.Err())
}
