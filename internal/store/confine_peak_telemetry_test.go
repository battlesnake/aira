package store

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// AIRA-323's four completion facts, in the order every assertion below reads them.
var telemetryColumns = []string{"wall_ms", "wait_ms", "started_at_ms", "repo"}

type telemetryRow struct {
	wallMS, waitMS, startedAtMS sql.NullInt64
	repo                        sql.NullString
}

func readTelemetryRows(t *testing.T, conn *sql.DB, signature string) []telemetryRow {
	t.Helper()
	rows, err := conn.Query(`SELECT wall_ms, wait_ms, started_at_ms, repo FROM confine_peak_history WHERE signature=? ORDER BY rowid`, signature)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []telemetryRow
	for rows.Next() {
		var row telemetryRow
		if err := rows.Scan(&row.wallMS, &row.waitMS, &row.startedAtMS, &row.repo); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func int64p(value int64) *int64 { return &value }

// TestRecordConfinePeakStoresTheTelemetryAsGiven: the writer stores the four
// facts exactly as given, a real 0 as 0, and nil/"" as NULL -- never 0 or "".
//
// verifies: AIRA-323
func TestRecordConfinePeakStoresTheTelemetryAsGiven(t *testing.T) {
	db := openConfineHistoryTestDB(t)
	ctx := context.Background()
	at := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
	if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
		Kind: ResourcePeakKindConfine, Signature: "present", At: at,
		WallMS: int64p(1234), WaitMS: int64p(0), StartedAtMS: int64p(1_763_078_400_000), Repo: "0123456789abcdef",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
		Kind: ResourcePeakKindConfine, Signature: "absent", At: at,
	}); err != nil {
		t.Fatal(err)
	}
	present := readTelemetryRows(t, db.confineDB, "present")
	if len(present) != 1 {
		t.Fatalf("rows=%+v", present)
	}
	row := present[0]
	if !row.wallMS.Valid || row.wallMS.Int64 != 1234 || !row.waitMS.Valid || row.waitMS.Int64 != 0 ||
		!row.startedAtMS.Valid || row.startedAtMS.Int64 != 1_763_078_400_000 || !row.repo.Valid || row.repo.String != "0123456789abcdef" {
		t.Fatalf("stored values differ from the given ones: %+v", row)
	}
	absent := readTelemetryRows(t, db.confineDB, "absent")
	if len(absent) != 1 || absent[0].wallMS.Valid || absent[0].waitMS.Valid || absent[0].startedAtMS.Valid || absent[0].repo.Valid {
		t.Fatalf("absent facts must be NULL, never 0 or \"\": %+v", absent)
	}
}

// TestConfinePeakHistoryTelemetryChangesNothingElse verifies repo-partitioned
// retention (AIRA-321 / AIRA-384: 20 rows per (kind, COALESCE(repo, ”), signature))
// and that RAM sizing fields agree whether or not telemetry columns are populated,
// while P80WallMS reflects positive wall_ms samples.
//
// verifies: AIRA-323, AIRA-321, AIRA-384
func TestConfinePeakHistoryTelemetryChangesNothingElse(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
	t.Run("retention keeps 20 rows per (kind, repo, signature)", func(t *testing.T) {
		db := openConfineHistoryTestDB(t)
		for i := 0; i < 25; i++ {
			for _, repo := range []string{"aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb"} {
				peak := int64(100 + i)
				if err := db.RecordConfinePeak(ctx, ResourcePeakObservation{
					Kind: ResourcePeakKindConfine, Signature: "make\x00test", Peak: &peak, At: base.Add(time.Duration(i) * time.Second),
					WallMS: int64p(10), WaitMS: int64p(1), StartedAtMS: int64p(1_763_078_400_000), Repo: repo,
				}); err != nil {
					t.Fatal(err)
				}
			}
		}
		rows := readTelemetryRows(t, db.confineDB, "make\x00test")
		if len(rows) != 40 {
			t.Fatalf("retained=%d, want 40 (20 per repo)", len(rows))
		}
		countByRepo := map[string]int{}
		for _, r := range rows {
			countByRepo[r.repo.String]++
		}
		if countByRepo["aaaaaaaaaaaaaaaa"] != 20 || countByRepo["bbbbbbbbbbbbbbbb"] != 20 {
			t.Fatalf("per-repo counts=%v, want 20 each", countByRepo)
		}
	})
	t.Run("the estimator RAM fields match with or without telemetry", func(t *testing.T) {
		populated := openConfineHistoryTestDB(t)
		bare := openConfineHistoryTestDB(t)
		for s := 0; s < 4; s++ {
			signature := fmt.Sprintf("cmd%d", s)
			for i := 0; i < 5; i++ {
				peak := int64(1000*(s+1) + i)
				observation := ResourcePeakObservation{
					Kind: ResourcePeakKindConfine, Signature: signature, Peak: &peak, OOM: i == 4 && s == 0,
					At: base.Add(time.Duration(i) * time.Second),
				}
				if err := bare.RecordConfinePeak(ctx, observation); err != nil {
					t.Fatal(err)
				}
				observation.WallMS, observation.WaitMS, observation.StartedAtMS, observation.Repo = int64p(int64(i)), int64p(0), int64p(1_763_078_400_000), "none"
				if err := populated.RecordConfinePeak(ctx, observation); err != nil {
					t.Fatal(err)
				}
			}
		}
		for s := 0; s < 4; s++ {
			signature := fmt.Sprintf("cmd%d", s)
			want, err := bare.ResourcePeakHistory(ctx, ResourcePeakKindConfine, signature)
			if err != nil {
				t.Fatal(err)
			}
			got, err := populated.ResourcePeakHistoryForRepo(ctx, ResourcePeakKindConfine, "none", signature)
			if err != nil {
				t.Fatal(err)
			}
			gotWithoutWall := got
			gotWithoutWall.P10RunMS, gotWithoutWall.P50RunMS, gotWithoutWall.P80WallMS, gotWithoutWall.P90RunMS = 0, 0, 0, 0
			gotWithoutWall.WallSampleCount, gotWithoutWall.TimedRuns = 0, 0
			if gotWithoutWall != want {
				t.Fatalf("%s: history RAM fields with telemetry %+v != without %+v", signature, got, want)
			}
			if got.P80WallMS <= 0 {
				t.Fatalf("%s: expected positive P80WallMS from wall_ms samples, got %+v", signature, got)
			}
		}
	})
}
