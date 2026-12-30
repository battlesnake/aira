package domain

import (
	"testing"
	"time"
)

// verifies: AIRA-436
//
// A post to every session ignores what a session chose about broadcasts, and is
// bounded by the session's first contact with the board, wherever that was.
func TestBoardReaderEveryProject(t *testing.T) {
	first := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return first.Add(d).Format(time.RFC3339Nano) }
	msg := func(edit func(*Message)) Message {
		m := Message{From: "peer", Project: BoardEveryProject, State: MessageStateOpen, CreatedAt: at(time.Hour)}
		if edit != nil {
			edit(&m)
		}
		return m
	}
	outside := map[string]time.Time{"": first}
	twoProjects := map[string]time.Time{"late": first.Add(1000 * time.Hour), "early": first}
	choose := func(f SubscriptionFilters) func(*SubscriptionSM) {
		return func(sm *SubscriptionSM) { _, _ = sm.Subscribe(f) }
	}

	for name, tc := range map[string]struct {
		saved    func(*SubscriptionSM)
		adhoc    *SubscriptionFilters
		contacts map[string]time.Time
		msg      Message
		want     bool
	}{
		"outside any project":          {contacts: outside, msg: msg(nil), want: true},
		"own post":                     {contacts: outside, msg: msg(func(m *Message) { m.From = "me" })},
		"subscribed elsewhere":         {saved: choose(SubscriptionFilters{Projects: []string{"p"}}), contacts: outside, msg: msg(nil), want: true},
		"unsubscribed":                 {saved: func(sm *SubscriptionSM) { sm.Unsubscribe() }, contacts: outside, msg: msg(nil), want: true},
		"one call that names a scope":  {adhoc: &SubscriptionFilters{Channels: []string{"c"}}, contacts: outside, msg: msg(nil)},
		"one call without a scope":     {adhoc: &SubscriptionFilters{}, contacts: outside, msg: msg(nil), want: true},
		"first seen later, open":       {contacts: outside, msg: msg(func(m *Message) { m.CreatedAt = at(-time.Hour) }), want: true},
		"first seen later, expired":    {contacts: outside, msg: msg(func(m *Message) { m.CreatedAt, m.ExpiresAt = at(-time.Hour), at(-time.Minute) })},
		"first seen later, closed":     {contacts: outside, msg: msg(func(m *Message) { m.CreatedAt, m.ClosedAt = at(-time.Hour), at(-time.Minute) })},
		"first seen too much later":    {contacts: outside, msg: msg(func(m *Message) { m.CreatedAt = at(-BoardBacklogWindow - time.Second) })},
		"the earliest contact decides": {contacts: twoProjects, msg: msg(func(m *Message) { m.ExpiresAt = at(2 * time.Hour) }), want: true},
	} {
		sm, err := NewSubscriptionSM("me")
		if err != nil {
			t.Fatal(err)
		}
		if tc.saved != nil {
			tc.saved(&sm)
		}
		if got := NewBoardReader(sm, tc.adhoc, tc.contacts).Receives(tc.msg); got != tc.want {
			t.Errorf("%s: Receives = %v, want %v", name, got, tc.want)
		}
	}
}

// verifies: AIRA-436
func TestPostInputAll(t *testing.T) {
	base := PostInput{From: "a", Body: "hi"}
	all := base
	all.All = true
	norm, err := all.Normalised()
	if err != nil {
		t.Fatal(err)
	}
	// The client, the daemon and the store each normalise.
	if _, err := norm.Normalised(); err != nil {
		t.Errorf("second Normalised: %v", err)
	}
	for _, edit := range []func(*PostInput){
		func(in *PostInput) { in.To = "b" },
		func(in *PostInput) { in.Project = "p" },
	} {
		in := all
		edit(&in)
		_, err := in.Normalised()
		assertBoardErrCode(t, err, CodeMsgInvalid)
	}
	// Only All reaches everyone: the stored value is not a label.
	star := base
	star.Project = BoardEveryProject
	_, err = star.Normalised()
	assertBoardErrCode(t, err, CodeMsgInvalid)

	// A retry key must not confuse a channel post with a post to everyone.
	channel := base
	channel.Channel = "c"
	both := channel
	both.All = true
	if channel.CanonicalDigest() == both.CanonicalDigest() {
		t.Error("All is not in the digest")
	}
}
