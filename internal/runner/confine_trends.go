package runner

import (
	"fmt"
	"strings"
	"time"
)

// ConfineTrendsWindow is one span the Stats view of `aira top` can show
// (AIRA-442): its buckets hold at least two of the minute samples, so one a second
// late leaves no gap, and a reply is served again for Cache.
type ConfineTrendsWindow struct {
	Name                string
	Span, Bucket, Cache time.Duration
}

var confineTrendsWindows = []ConfineTrendsWindow{
	{Name: "1h", Span: time.Hour, Bucket: 2 * time.Minute, Cache: 10 * time.Second},
	{Name: "24h", Span: 24 * time.Hour, Bucket: 30 * time.Minute, Cache: time.Minute},
	{Name: "7d", Span: 7 * 24 * time.Hour, Bucket: 3 * time.Hour, Cache: 5 * time.Minute},
}

// ParseConfineTrendsWindow finds a window by name; empty is 24h.
func ParseConfineTrendsWindow(name string) (ConfineTrendsWindow, error) {
	if name = strings.TrimSpace(name); name == "" {
		name = "24h"
	}
	for _, window := range confineTrendsWindows {
		if window.Name == name {
			return window, nil
		}
	}
	return ConfineTrendsWindow{}, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: the window %q is not 1h, 24h or 7d", name)
}

// The units of a ConfineTrend.
const (
	ConfineTrendBytes   = "bytes"
	ConfineTrendCores   = "cores"
	ConfineTrendPercent = "percent"
	ConfineTrendCount   = "count"
)

// ConfineTrend is one recorded figure over the window. A point is the mean of its
// bucket's samples, null when none holds the figure; Mean and Max are over the
// samples, null when none does.
type ConfineTrend struct {
	Name   string     `json:"name"`
	Unit   string     `json:"unit"`
	Points []*float64 `json:"points"`
	Mean   *float64   `json:"mean"`
	Max    *float64   `json:"max"`
}

// ConfineWaits is how long some jobs waited for admission, by nearest rank.
type ConfineWaits struct {
	Name  string `json:"name,omitempty"`
	Jobs  int    `json:"jobs"`
	P50MS int64  `json:"p50_ms"`
	P90MS int64  `json:"p90_ms"`
	MaxMS int64  `json:"max_ms"`
}

// ConfineTrendRuns is the jobs that ended in the window; a suite's workers and a
// job's own nested jobs are left out. AtOnce, Waited, Unrecorded (any other
// admission outcome) and NeverRan add up to Ended. Reasons counts a job once for
// each thing it waited for.
type ConfineTrendRuns struct {
	Ended      int            `json:"ended"`
	NeverRan   int            `json:"never_ran"`
	AtOnce     int            `json:"at_once"`
	Waited     int            `json:"waited"`
	Unrecorded int            `json:"unrecorded"`
	Waits      ConfineWaits   `json:"waits"`
	Reasons    []ConfineWaits `json:"reasons"`
	Ends       map[string]int `json:"ends"`
}

// The keys of ConfineTrendRuns.Ends.
const (
	ConfineEndNormal       = "normal"
	ConfineEndFailed       = "failed"
	ConfineEndOOM          = "out of memory"
	ConfineEndTimeout      = "wall timeout"
	ConfineEndSignalled    = "signalled"
	ConfineEndUnattributed = "unattributed kill"
	ConfineEndUnknown      = "not known"
)

// ConfineTrendGrants is the grants in the window whose row holds the session tier,
// the priority, the push and the lane; Unrecorded is the job grants made before
// those were stored.
type ConfineTrendGrants struct {
	Jobs       int            `json:"jobs"`
	Unrecorded int            `json:"unrecorded"`
	High       int            `json:"high"`
	Pushed     int            `json:"pushed"`
	Lane       int            `json:"lane"`
	Tiers      []ConfineWaits `json:"tiers"`
}

// ConfineTrendsResult is the reply to `confine-trends`: recorded figures and plain
// aggregates of them. It holds no command text of any kind.
type ConfineTrendsResult struct {
	Verdict string `json:"verdict"`
	Reason  string `json:"reason,omitempty"`
	Window  string `json:"window"`
	SinceMS int64  `json:"since_ms"`
	UntilMS int64  `json:"until_ms"`
	// FirstSampleMS is the oldest sample kept and FirstRunMS the end of the oldest
	// job kept, 0 when there is none.
	FirstSampleMS int64              `json:"first_sample_ms"`
	FirstRunMS    int64              `json:"first_run_ms"`
	Samples       int                `json:"samples"`
	BucketMS      int64              `json:"bucket_ms"`
	Series        []ConfineTrend     `json:"series"`
	Runs          ConfineTrendRuns   `json:"runs"`
	Grants        ConfineTrendGrants `json:"grants"`
}
