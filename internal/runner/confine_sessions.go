package runner

import (
	"fmt"
	"strings"
	"time"
)

// DefaultConfineSessionsSince is how far back `aira confine --sessions` and the
// Tiers screen of `aira top` look for a session's last job (AIRA-434).
const DefaultConfineSessionsSince = "24h"

// ConfineSession is one session the run history knows: the FULL owner string its
// jobs carry, the tmux window name its latest named run recorded ("" when none
// did), and its repositories, latest first.
type ConfineSession struct {
	Owner       string               `json:"owner"`
	SessionName string               `json:"session_name,omitempty"`
	LastEndedMS int64                `json:"last_ended_ms"`
	Repos       []ConfineSessionRepo `json:"repos"`
}

// ConfineSessionRepo is one repository a session ran a job in: the RepoIdentity
// hash ("none" outside any repository), the name when some run recorded one, and
// the end of the session's latest run there.
type ConfineSessionRepo struct {
	Repo        string `json:"repo"`
	RepoName    string `json:"repo_name,omitempty"`
	LastEndedMS int64  `json:"last_ended_ms"`
}

// ConfineSessionsResult is the reply to `confine-sessions`: every session with a
// run that ended at or after SinceMS, and the latest run of each marked session
// (confine-session-tier) that has none in that window.
type ConfineSessionsResult struct {
	Verdict  string           `json:"verdict"`
	Reason   string           `json:"reason,omitempty"`
	SinceMS  int64            `json:"since_ms"`
	Sessions []ConfineSession `json:"sessions"`
}

// ParseConfineSessionsSince is the start of the window, by --stats's --since
// grammar; empty is DefaultConfineSessionsSince.
func ParseConfineSessionsSince(raw string, now time.Time) (int64, error) {
	if strings.TrimSpace(raw) == "" {
		raw = DefaultConfineSessionsSince
	}
	since, err := ParseConfineStatsSince(raw, now)
	if err != nil {
		return 0, err
	}
	if since == nil {
		return 0, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --since %q is not a window", raw)
	}
	return *since, nil
}
