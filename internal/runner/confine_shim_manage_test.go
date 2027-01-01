package runner

import (
	"os"
	"slices"
	"strconv"
	"testing"
	"time"
)

// verifies: AIRA-446
//
// A registry row whose scope id was stamped in the future (a clock step back)
// has no age to report, so the row names "age" unevaluated instead of leaving
// age_seconds null with no marker; a row stamped in the past reports its age.
func TestRegistryRowMarksAnAgeItCannotEstablish(t *testing.T) {
	stamp := func(at time.Time) string {
		return "CONFINE-gate-" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(at.UnixNano(), 36) + "@session-a"
	}
	future, past := stamp(time.Now().Add(time.Hour)), stamp(time.Now().Add(-time.Minute))
	byID := map[string]ConfineRecord{}
	mergeConfineRegistry(byID, []ConfineRegistryEntry{{ScopeID: future}, {ScopeID: past}})

	ahead := byID[future]
	if ahead.AgeSeconds != nil || !slices.Contains(ahead.UnevaluatedFields, "age") {
		t.Fatalf("future stamp: age=%v markers=%q, want no age and an age marker", ahead.AgeSeconds, ahead.UnevaluatedFields)
	}
	if fields := ConfineMarkerFields["age"]; len(fields) == 0 {
		t.Fatalf("ConfineMarkerFields has no entry for the age marker")
	}
	behind := byID[past]
	if behind.AgeSeconds == nil || *behind.AgeSeconds < 60 || slices.Contains(behind.UnevaluatedFields, "age") {
		t.Fatalf("past stamp: age=%v markers=%q, want an age of at least 60s and no age marker", behind.AgeSeconds, behind.UnevaluatedFields)
	}
}
