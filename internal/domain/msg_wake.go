package domain

import (
	"fmt"
	"time"
)

// BoardNoticeRepeat is how long an unread direct message, nack or done rests
// before the session is told of it again.
const BoardNoticeRepeat = 10 * time.Minute

// UnreadCounts says what an unscoped poll would return now.
type UnreadCounts struct {
	Direct     int
	Subscribed int
	Receipts   int
	// AtLeast is set when that poll would leave more for the next one.
	AtLeast bool
}

// Total is the number of items the next poll returns.
func (c UnreadCounts) Total() int { return c.Direct + c.Subscribed + c.Receipts }

// BoardNotice is the one text that tells a session about unread items, by every
// route. A harness delivers it with its own authority, so it holds counts and
// the reader's own name only, never a byte that another session chose.
//
// covers: AIRA-411, AIRA-435
func BoardNotice(agent string, c UnreadCounts) string {
	atLeast := ""
	if c.AtLeast {
		atLeast = "at least "
	}
	return fmt.Sprintf("AIRA board: unread items for this session: %s%d (direct %d, subscribed %d, receipts %d). Read them with: aira msg poll --as %s",
		atLeast, c.Total(), c.Direct, c.Subscribed, c.Receipts, agent)
}

// HookCheckInput is what a harness hook knows when a turn starts or ends.
type HookCheckInput struct {
	Agent string `json:"agent"`
	// Workspaces names the projects the session has open.
	Workspaces []string `json:"workspaces,omitempty"`
}

// HookCheckResult answers a hook check. Notice is empty when there is nothing
// the session has not been told.
type HookCheckResult struct {
	Notice string `json:"notice,omitempty"`
}

// GivenNotice is one notice and what the board knew before it was given, so
// that a notice nobody got can be taken back.
type GivenNotice struct {
	Agent string
	Text  string
	// Seq is the board head at the notice, At its time; PrevSeq and PrevAt are
	// those of the notice before.
	Seq     int64
	At      time.Time
	PrevSeq int64
	PrevAt  time.Time
}
