package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"aira/internal/domain"
)

// boardRowCounts counts the rows of every board table, and the sequence.
func boardRowCounts(t *testing.T, db *DB) string {
	t.Helper()
	var out strings.Builder
	for _, table := range []string{"board_messages", "board_events", "board_idempotency", "board_receipts", "board_cursors", "board_subscriptions", "board_contacts"} {
		var n int
		if err := db.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "%s=%d ", table, n)
	}
	var meta string
	if err := db.db.QueryRow(`SELECT group_concat(key || '=' || int_val) FROM (SELECT * FROM board_meta ORDER BY key)`).Scan(&meta); err != nil {
		t.Fatal(err)
	}
	return out.String() + meta
}

// everyoneBoard has sessions of every sort, all seen just now except "gone".
func everyoneBoard(t *testing.T) (*DB, *time.Time) {
	t.Helper()
	db := openBoardTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	db.SetBoardClock(func() time.Time { return now })
	contact := func(agent string, projects ...string) {
		t.Helper()
		if _, err := db.PollBoard(ctx, domain.PollInput{Agent: agent, Peek: true, Workspaces: projects}); err != nil {
			t.Fatal(err)
		}
	}
	contact("gone", "clops")
	now = now.Add(domain.BoardActiveWindow + time.Hour)
	contact("two-projects", "clops", "other")
	contact("outside")
	contact("sender", "clops")
	contact("off", "clops")
	if _, err := db.Unsubscribe(ctx, "off"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Subscribe(ctx, domain.SubscribeInput{Agent: "chooser", Filters: domain.SubscriptionFilters{Channels: []string{"x"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PostMessage(ctx, domain.PostInput{From: "only-posted", Ticket: "T-1", Body: "x"}); err != nil {
		t.Fatal(err)
	}
	return db, &now
}

// verifies: AIRA-436
//
// The audience a post reports is what the polls then deliver: one copy each.
func TestBoardPostAllReachesEverySessionOnce(t *testing.T) {
	db, now := everyoneBoard(t)
	ctx := context.Background()
	in := domain.PostInput{From: "sender", All: true, Body: "disk is low"}

	dry := in
	dry.DryRun = true
	preview, err := db.PostMessage(ctx, dry)
	if err != nil {
		t.Fatal(err)
	}
	res, err := db.PostMessage(ctx, in)
	if err != nil || res.Audience == nil {
		t.Fatalf("post = %+v, %v", res, err)
	}
	*now = now.Add(time.Minute)

	var got []string
	for _, agent := range []string{"two-projects", "outside", "sender", "off", "chooser", "only-posted"} {
		switch ids := pollIDs(t, db, domain.PollInput{Agent: agent, Workspaces: []string{"clops", "other"}}); ids {
		case res.Message.ID:
			got = append(got, agent)
		case "":
		default:
			t.Errorf("%s polled %q, want at most one copy of %s", agent, ids, res.Message.ID)
		}
	}
	want := []string{"chooser", "off", "only-posted", "outside", "two-projects"}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("delivered to %v, want %v", got, want)
	}
	for name, r := range map[string]domain.PostResult{"dry run": preview, "post": res} {
		names := slices.Sorted(slices.Values(r.Recipients))
		if r.Audience == nil || *r.Audience != len(want) || !slices.Equal(names, want) || r.Warning != "" {
			t.Errorf("%s reported %v %v %q, want %v", name, r.Audience, names, r.Warning, want)
		}
	}
	// Not in the count, but it gets the message when it comes back.
	if ids := pollIDs(t, db, domain.PollInput{Agent: "gone"}); !strings.Contains(ids, res.Message.ID) {
		t.Errorf("a returning session polled %q", ids)
	}
}

// verifies: AIRA-436
func TestBoardPostAllReachesALaterSessionWhileOpen(t *testing.T) {
	db, now := everyoneBoard(t)
	ctx := context.Background()
	posted, err := db.PostMessage(ctx, domain.PostInput{From: "sender", All: true, Body: "x", TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(30 * time.Minute)
	if got := pollIDs(t, db, domain.PollInput{Agent: "in-time"}); got != posted.Message.ID {
		t.Errorf("a session that starts before the expiry polled %q", got)
	}
	*now = now.Add(time.Hour)
	if got := pollIDs(t, db, domain.PollInput{Agent: "late"}); got != "" {
		t.Errorf("a session that starts after the expiry polled %q", got)
	}
}

// verifies: AIRA-436
func TestBoardDryRunStoresNothing(t *testing.T) {
	db, _ := everyoneBoard(t)
	ctx := context.Background()
	before := boardRowCounts(t, db)
	for name, tc := range map[string]struct {
		in   domain.PostInput
		want string
	}{
		"all":     {domain.PostInput{All: true, IdempotencyKey: "k"}, "chooser off only-posted outside two-projects"},
		"project": {domain.PostInput{Project: "other"}, "two-projects"},
		"to":      {domain.PostInput{To: "outside"}, "outside"},
		"channel": {domain.PostInput{Channel: "x"}, "chooser"},
		"nobody":  {domain.PostInput{Project: "empty"}, ""},
	} {
		tc.in.From, tc.in.Body, tc.in.DryRun = "sender", "x", true
		res, err := db.PostMessage(ctx, tc.in)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := strings.Join(slices.Sorted(slices.Values(res.Recipients)), " "); got != tc.want {
			t.Errorf("%s: recipients %q, want %q", name, got, tc.want)
		}
		if !res.DryRun || res.Message.ID != "" || res.Message.Seq != 0 {
			t.Errorf("%s: a dry run names a message: %+v", name, res)
		}
	}
	if after := boardRowCounts(t, db); after != before {
		t.Errorf("rows changed:\n before %s\n after  %s", before, after)
	}
	if res, err := db.PostMessage(ctx, domain.PostInput{From: "sender", Project: "other", Body: "x"}); err != nil || res.DryRun || res.Message.ID != "MSG-2" {
		t.Errorf("the next post = %+v, %v; want MSG-2", res, err)
	}
}

// verifies: AIRA-436
func TestBoardPostAllIsLimitedPerSender(t *testing.T) {
	db, now := everyoneBoard(t)
	ctx := context.Background()
	post := func(from, key string) (domain.PostResult, error) {
		return db.PostMessage(ctx, domain.PostInput{From: from, All: true, Body: "x", IdempotencyKey: key})
	}
	for i := range domain.BoardEveryoneLimit {
		if _, err := post("loop", fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
		*now = now.Add(time.Minute)
	}
	if _, err := post("loop", "new"); domain.BoardErrorCode(err) != domain.CodeMsgRateLimited {
		t.Fatalf("post %d = %v, want %s", domain.BoardEveryoneLimit+1, err, domain.CodeMsgRateLimited)
	}
	if res, err := post("loop", "0"); err != nil || !res.Idempotent {
		t.Errorf("a retry of a stored post was refused: %+v, %v", res, err)
	}
	if _, err := post("other", ""); err != nil {
		t.Errorf("another sender was refused: %v", err)
	}
	if _, err := db.PostMessage(ctx, domain.PostInput{From: "loop", Project: "clops", Body: "x"}); err != nil {
		t.Errorf("a project post was refused: %v", err)
	}
	*now = now.Add(domain.BoardEveryoneWindow - domain.BoardEveryoneLimit*time.Minute)
	if _, err := post("loop", "later"); err != nil {
		t.Errorf("refused after the window: %v", err)
	}
}

// verifies: AIRA-436
//
// unread is the number of messages the next poll returns.
func TestBoardAgentsReportUnreadAndHarness(t *testing.T) {
	db, _ := everyoneBoard(t)
	ctx := context.Background()
	contact := func(agent string, projects ...string) int {
		t.Helper()
		res, err := db.PollBoard(ctx, domain.PollInput{Agent: agent, Workspaces: projects, Peek: true})
		if err != nil {
			t.Fatal(err)
		}
		return len(res.Inbox)
	}
	contact("cc-1", "clops")
	contact("codex-1", "clops")
	for _, in := range []domain.PostInput{{Project: "clops"}, {To: "cc-1"}, {All: true}, {Project: "other"}} {
		in.From, in.Body = "sender", "x"
		if _, err := db.PostMessage(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.PollBoard(ctx, domain.PollInput{Agent: "codex-1", AutoCommit: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PostMessage(ctx, domain.PostInput{From: "sender", To: "codex-1", Body: "x"}); err != nil {
		t.Fatal(err)
	}

	before := boardRowCounts(t, db)
	res, err := db.ListAgents(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if after := boardRowCounts(t, db); after != before {
		t.Errorf("listing wrote rows:\n before %s\n after  %s", before, after)
	}
	unread := map[string]int{}
	for _, a := range res.Agents {
		unread[a.Agent] = a.Unread
		if want := contact(a.Agent); a.Unread != want {
			t.Errorf("%s: unread %d, its poll returns %d", a.Agent, a.Unread, want)
		}
	}
	if unread["cc-1"] != 3 || unread["codex-1"] != 1 || unread["outside"] != 1 {
		t.Errorf("unread = %v", unread)
	}

	for harness, want := range map[string]string{
		"claude": "cc-1", "codex": "codex-1", "agy": "",
		"unknown": "chooser gone off only-posted outside sender two-projects",
	} {
		res, err := db.ListAgents(ctx, "", harness)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, a := range res.Agents {
			if a.Harness != harness {
				t.Errorf("%s has harness %q, want %q", a.Agent, a.Harness, harness)
			}
			names = append(names, a.Agent)
		}
		slices.Sort(names)
		if got := strings.Join(names, " "); got != want || res.Total != len(names) {
			t.Errorf("--harness %s = %q total %d, want %q", harness, got, res.Total, want)
		}
	}
	if _, err := db.ListAgents(ctx, "", "cluade"); domain.BoardErrorCode(err) != domain.CodeMsgInvalid {
		t.Errorf("a misspelt harness = %v, want %s", err, domain.CodeMsgInvalid)
	}
}
