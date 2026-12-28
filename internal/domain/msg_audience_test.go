package domain

import (
	"testing"
	"time"
)

// verifies: AIRA-425
//
// The bound on what a first contact with a project delivers. Every row differs
// from a delivered one in a single field.
func TestBoardReaderFirstContactBound(t *testing.T) {
	first := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return first.Add(d).Format(time.RFC3339Nano) }
	msg := func(edit func(*Message)) Message {
		m := Message{From: "peer", Project: "clops", Channel: "handoff", State: MessageStateOpen, CreatedAt: at(-time.Hour)}
		if edit != nil {
			edit(&m)
		}
		return m
	}
	sub, err := NewSubscriptionSM("me")
	if err != nil {
		t.Fatal(err)
	}
	reader := NewBoardReader(sub, nil, map[string]time.Time{"clops": first, "": first})

	for name, tc := range map[string]struct {
		msg  Message
		want bool
	}{
		"an hour before":              {msg(nil), true},
		"at the bound":                {msg(func(m *Message) { m.CreatedAt = at(-BoardBacklogWindow) }), true},
		"past the bound":              {msg(func(m *Message) { m.CreatedAt = at(-BoardBacklogWindow - time.Second) }), false},
		"closed before contact":       {msg(func(m *Message) { m.State, m.ClosedAt = MessageStateClosed, at(-time.Minute) }), false},
		"closed after contact":        {msg(func(m *Message) { m.State, m.ClosedAt = MessageStateClosed, at(time.Minute) }), true},
		"expired before contact":      {msg(func(m *Message) { m.State, m.ExpiresAt = MessageStateExpired, at(-time.Minute) }), false},
		"expires later":               {msg(func(m *Message) { m.ExpiresAt = at(time.Hour) }), true},
		"redacted, posted before":     {msg(func(m *Message) { m.State = MessageStateRedacted }), false},
		"posted long after contact":   {msg(func(m *Message) { m.CreatedAt = at(1000 * time.Hour) }), true},
		"another project":             {msg(func(m *Message) { m.Project = "other" }), false},
		"no project, channel only":    {msg(func(m *Message) { m.Project = "" }), false},
		"own post":                    {msg(func(m *Message) { m.From = "me" }), false},
		"direct to someone else":      {msg(func(m *Message) { m.To = "other" }), false},
		"direct, however old":         {msg(func(m *Message) { m.To, m.CreatedAt = "me", at(-1000*time.Hour) }), true},
		"timestamp that cannot parse": {msg(func(m *Message) { m.CreatedAt = "yesterday" }), false},
	} {
		if got := reader.Receives(tc.msg); got != tc.want {
			t.Errorf("%s: Receives = %v, want %v", name, got, tc.want)
		}
	}
}

// verifies: AIRA-425
func TestBoardReaderDefaultYieldsToAChoice(t *testing.T) {
	first := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	projects := map[string]time.Time{"clops": first}
	msg := Message{From: "peer", Project: "clops", State: MessageStateOpen, CreatedAt: first.Format(time.RFC3339Nano)}
	noReceipts := SubscriptionFilters{IncludeDirect: true}
	elsewhere := SubscriptionFilters{Projects: []string{"elsewhere"}, IncludeDirect: true}

	for name, tc := range map[string]struct {
		saved func(*SubscriptionSM)
		adhoc *SubscriptionFilters
		want  bool
	}{
		"no choice":                               {func(*SubscriptionSM) {}, nil, true},
		"subscribe without a scope":               {func(sm *SubscriptionSM) { _, _ = sm.Subscribe(noReceipts) }, nil, true},
		"subscribe with a scope":                  {func(sm *SubscriptionSM) { _, _ = sm.Subscribe(elsewhere) }, nil, false},
		"unsubscribe":                             {func(sm *SubscriptionSM) { sm.Unsubscribe() }, nil, false},
		"one call without a scope":                {func(*SubscriptionSM) {}, &noReceipts, true},
		"one call with a scope":                   {func(*SubscriptionSM) {}, &elsewhere, false},
		"unsubscribed, one call without a scope":  {func(sm *SubscriptionSM) { sm.Unsubscribe() }, &noReceipts, false},
		"scope saved, one call without a scope":   {func(sm *SubscriptionSM) { _, _ = sm.Subscribe(elsewhere) }, &noReceipts, false},
		"unsubscribed, then subscribed by choice": {func(sm *SubscriptionSM) { sm.Unsubscribe(); _, _ = sm.Subscribe(noReceipts) }, nil, true},
	} {
		sm, err := NewSubscriptionSM("me")
		if err != nil {
			t.Fatal(err)
		}
		tc.saved(&sm)
		if got := NewBoardReader(sm, tc.adhoc, projects).Receives(msg); got != tc.want {
			t.Errorf("%s: Receives = %v, want %v", name, got, tc.want)
		}
	}
}

// verifies: AIRA-425
func TestPostInputRequiresAnAudience(t *testing.T) {
	_, err := PostInput{From: "a", Body: "hi", Kind: MessageKindHandoff}.Normalised()
	assertBoardErrCode(t, err, CodeMsgAudienceRequired)
	for _, in := range []PostInput{{To: "b"}, {Project: "p"}, {Channel: "c"}, {Ticket: "T-1"}} {
		in.From, in.Body = "a", "hi"
		if _, err := in.Normalised(); err != nil {
			t.Errorf("%+v: %v", in, err)
		}
	}
}
