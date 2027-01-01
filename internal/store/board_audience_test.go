package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aira/internal/domain"
)

func pollIDs(t *testing.T, db *DB, in domain.PollInput) string {
	t.Helper()
	res, err := db.PollBoard(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range res.Inbox {
		ids = append(ids, m.ID)
	}
	return strings.Join(ids, " ")
}

// verifies: AIRA-425
//
// The first contact fixes the bound. A peek (the nudge) and a poll much later
// must give the same answer, and a message posted in between must not age out.
func TestBoardFirstContactIsFixedByTheFirstPeek(t *testing.T) {
	db := openBoardTestDB(t)
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	db.SetBoardClock(func() time.Time { return now })
	post := func(body string) string {
		t.Helper()
		res, err := db.PostMessage(context.Background(), domain.PostInput{From: "sender", Project: "clops", Channel: "handoff", Body: body})
		if err != nil {
			t.Fatal(err)
		}
		return res.Message.ID
	}
	in := domain.PollInput{Agent: "reader", Workspaces: []string{"clops"}}
	peek := in
	peek.Peek = true

	post("too old")
	now = now.Add(2 * time.Hour)
	recent := post("within the bound")
	now = now.Add(domain.BoardBacklogWindow - time.Hour)
	if got := pollIDs(t, db, peek); got != recent {
		t.Fatalf("first peek = %q, want %q", got, recent)
	}
	now = now.Add(time.Hour)
	after := post("after the first contact")
	now = now.Add(2 * domain.BoardBacklogWindow)
	want := recent + " " + after
	if got := pollIDs(t, db, peek); got != want {
		t.Fatalf("later peek = %q, want %q", got, want)
	}
	// The row carries the project: this poll does not know the directory.
	if got := pollIDs(t, db, domain.PollInput{Agent: "reader"}); got != want {
		t.Fatalf("later poll = %q, want %q", got, want)
	}
}

// verifies: AIRA-425
func TestBoardUnsubscribeSurvivesReload(t *testing.T) {
	dir := t.TempDir()
	open := func() *DB {
		t.Helper()
		db, err := OpenDB(filepath.Join(dir, "state.db"), filepath.Join(dir, "registry.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	ctx := context.Background()
	db := open()
	if rec, err := db.Unsubscribe(ctx, "reader"); err != nil || rec.Active {
		t.Fatalf("Unsubscribe = %+v, %v", rec, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	res, err := db.PostMessage(ctx, domain.PostInput{From: "sender", To: "reader", Body: "direct"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.PostMessage(ctx, domain.PostInput{From: "sender", Project: "clops", Body: "broadcast"}); err != nil {
		t.Fatal(err)
	}
	if got := pollIDs(t, db, domain.PollInput{Agent: "reader", Workspaces: []string{"clops"}}); got != res.Message.ID {
		t.Fatalf("poll = %q, want only the direct message", got)
	}
}

// verifies: AIRA-425
func TestBoardAudienceCountsRecentReaders(t *testing.T) {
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
	post := func(in domain.PostInput) (int, string) {
		t.Helper()
		in.From, in.Body = "sender", "x"
		res, err := db.PostMessage(ctx, in)
		if err != nil || res.Audience == nil {
			t.Fatalf("post = %+v, %v", res, err)
		}
		return *res.Audience, res.Warning
	}
	clops := domain.PostInput{Project: "clops", Channel: "handoff"}

	contact("one", "clops")
	contact("two", "clops", "other")
	contact("sender", "clops")
	contact("elsewhere", "other")
	contact("off", "clops")
	if _, err := db.Unsubscribe(ctx, "off"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Subscribe(ctx, domain.SubscribeInput{Agent: "chooser", Filters: domain.SubscriptionFilters{Channels: []string{"handoff"}}}); err != nil {
		t.Fatal(err)
	}
	if n, warning := post(clops); n != 3 || warning != "" {
		t.Errorf("audience = %d %q, want 3 (one, two, chooser)", n, warning)
	}

	// Only "one" comes back, so a day later only "one" still counts.
	now = now.Add(domain.BoardActiveWindow - time.Hour)
	contact("one")
	now = now.Add(2 * time.Hour)
	if n, _ := post(clops); n != 1 {
		t.Errorf("audience after a day = %d, want 1", n)
	}
	n, warning := post(domain.PostInput{To: "two"})
	if n != 0 || !strings.Contains(warning, "2026-12-28T09:00:00Z") {
		t.Errorf("quiet recipient: %d %q", n, warning)
	}
	// Having been written to does not make a name known.
	for range 2 {
		if n, warning := post(domain.PostInput{To: "tow"}); n != 0 || !strings.Contains(warning, "never") {
			t.Errorf("unknown recipient: %d %q", n, warning)
		}
	}
}

// twoPhaseCursors puts back the cursor table of schema versions 3 and 4, with one
// agent that had polled MSG-1 and never committed.
var twoPhaseCursors = []string{
	`DROP TABLE board_cursors`,
	`CREATE TABLE board_cursors (agent TEXT PRIMARY KEY, state TEXT NOT NULL, committed_seq INTEGER NOT NULL, delivered_seq INTEGER NOT NULL, updated_at TEXT NOT NULL)`,
	`INSERT INTO board_cursors VALUES('polled', 'pending', 0, 1, '2026-12-30T00:00:00Z')`,
	`DROP TABLE board_deliveries`,
}

// verifies: AIRA-435
func TestTheReadPositionSurvivesTheVersion5Upgrade(t *testing.T) {
	dir := t.TempDir()
	dbPath, registry := filepath.Join(dir, "state.db"), filepath.Join(dir, "registry.jsonl")
	db, err := OpenDB(dbPath, registry)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"old", "new"} {
		if _, err := db.PostMessage(context.Background(), domain.PostInput{From: "sender", To: "polled", Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range append(twoPhaseCursors, `PRAGMA user_version = 4`,
		// The removed state `seen`, which no reader of a receipt accepts any more.
		`INSERT INTO board_receipts(msg_id, by_agent, state, seq, updated_at) VALUES('MSG-1', 'polled', 'seen', 3, '2026-12-30T00:00:00Z')`,
		`INSERT INTO board_events(seq, event_kind, msg_id, by_agent, target_agent, created_at) VALUES(3, 'receipt', 'MSG-1', 'polled', 'sender', '2026-12-30T00:00:00Z')`,
		`UPDATE board_meta SET int_val = 3 WHERE key = 'next_seq'`) {
		if _, err := db.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = OpenDB(dbPath, registry); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := pollIDs(t, db, domain.PollInput{Agent: "polled"}); got != "MSG-2" {
		t.Fatalf("poll after the upgrade = %q, want only the message no poll returned", got)
	}
	if res, err := db.PollBoard(context.Background(), domain.PollInput{Agent: "sender"}); err != nil || len(res.Receipts) != 0 {
		t.Fatalf("sender's poll = %+v (%v)", res, err)
	}
	if m, err := db.GetMessage(context.Background(), "MSG-1", "", true); err != nil || len(m.Deliveries) != 1 || m.Deliveries[0].Agent != "polled" {
		t.Fatalf("MSG-1 = %+v (%v)", m, err)
	}
}

// verifies: AIRA-425
func TestBoardContactsAreAddedToAVersion3Database(t *testing.T) {
	dir := t.TempDir()
	dbPath, registry := filepath.Join(dir, "state.db"), filepath.Join(dir, "registry.jsonl")
	db, err := OpenDB(dbPath, registry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.PostMessage(context.Background(), domain.PostInput{From: "sender", Project: "clops", Body: "kept"}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range append(twoPhaseCursors, `DROP TABLE board_contacts`, `PRAGMA user_version = 3`) {
		if _, err := db.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = OpenDB(dbPath, registry); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := pollIDs(t, db, domain.PollInput{Agent: "reader", Workspaces: []string{"clops"}}); got != "MSG-1" {
		t.Fatalf("poll after the upgrade = %q", got)
	}
}
