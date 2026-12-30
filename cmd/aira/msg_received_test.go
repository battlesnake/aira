package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"aira/internal/domain"
)

// showAs runs `aira msg show`; an empty reader leaves the identity unresolved.
func showAs(t *testing.T, id, reader string) domain.Message {
	t.Helper()
	argv := []string{"show", id}
	if reader != "" {
		argv = append(argv, "--as", reader)
	}
	resp, exit := runMsgCLIJSON(t, argv...)
	if exit != 0 {
		t.Fatalf("%v: exit=%d resp=%+v", argv, exit, resp)
	}
	return decodeRespData[domain.Message](t, resp)
}

// receivedBy lists who a message's sender sees as having received it.
func receivedBy(t *testing.T, id string) string {
	t.Helper()
	m := showAs(t, id, "bystander")
	names := []string{}
	for _, d := range m.Deliveries {
		names = append(names, d.Agent)
	}
	if m.Receipts == nil || m.Receipts.Received != len(names) {
		t.Fatalf("%s: summary %+v does not match deliveries %v", id, m.Receipts, names)
	}
	return strings.Join(names, ",")
}

// verifies: AIRA-435
func TestWhichCommandsRecordAReceivedMessage(t *testing.T) {
	setupRealBoardDaemon(t)
	t.Chdir(t.TempDir()) // no worktree identity: a show without --as has no name
	const reader = "reader"
	if resp, exit := runMsgCLIJSON(t, "subscribe", "--as", reader, "--channel", "dev"); exit != 0 {
		t.Fatalf("subscribe: %+v", resp)
	}
	for _, tc := range []struct {
		name string
		argv []string // MSG stands for the message
		want string
	}{
		{"unscoped poll", []string{"poll", "--as", reader}, reader},
		{"poll --since", []string{"poll", "--as", reader, "--since", "0"}, reader},
		{"poll --channel", []string{"poll", "--as", reader, "--channel", "dev"}, reader},
		{"scoped wait", []string{"wait", "--as", reader, "--since", "0", "--timeout", "5s"}, reader},
		{"show by the recipient", []string{"show", "MSG", "--as", reader}, reader},
		{"ack without reading", []string{"ack", "MSG", "--as", reader}, reader},

		{"poll --peek", []string{"poll", "--as", reader, "--peek"}, ""},
		{"scoped peek", []string{"poll", "--as", reader, "--peek", "--since", "0"}, ""},
		{"hook check", nil, ""},
		{"unscoped wait", []string{"wait", "--as", reader, "--timeout", "5s"}, ""},
		{"ls", []string{"ls"}, ""},
		{"show by the sender", []string{"show", "MSG", "--as", "sender"}, ""},
		{"show with no name", []string{"show", "MSG"}, ""},
	} {
		for _, target := range [][]string{{"--to", reader}, {"--channel", "dev", "--project", ""}} {
			resp, exit := runMsgCLIJSON(t, append([]string{"post", "text", "--as", "sender"}, target...)...)
			if exit != 0 {
				t.Fatalf("post: %+v", resp)
			}
			id := decodeRespData[domain.PostResult](t, resp).Message.ID
			if tc.argv == nil {
				if hookNotice(t, reader) == "" {
					t.Fatal("the hook check found nothing to tell")
				}
			} else {
				argv := strings.Split(strings.ReplaceAll(strings.Join(tc.argv, " "), "MSG", id), " ")
				if resp, exit := runMsgCLIJSON(t, argv...); exit != 0 {
					t.Fatalf("%s: exit=%d resp=%+v", tc.name, exit, resp)
				}
			}
			if got := receivedBy(t, id); got != tc.want {
				t.Errorf("%s (%s): received by %q, want %q", tc.name, target[0], got, tc.want)
			}
		}
		pollAs(t, reader) // leave nothing unread for the next case
	}

	// A view of a broadcast that the reader does not receive is not a receipt.
	resp, _ := runMsgCLIJSON(t, "post", "text", "--as", "sender", "--channel", "other", "--project", "")
	id := decodeRespData[domain.PostResult](t, resp).Message.ID
	if got := pollAs(t, reader, "--channel", "other", "--since", "0"); !strings.HasSuffix(got, id) {
		t.Fatalf("poll --channel other = %q", got)
	}
	showAs(t, id, reader)
	if got := receivedBy(t, id); got != "" {
		t.Errorf("a non-recipient is listed: %q", got)
	}
}

// Being received tells the sender nothing unasked: no event, no notice, no end
// of a wait.
//
// verifies: AIRA-435
func TestAReceivedMessageIsNotAnEvent(t *testing.T) {
	setupRealBoardDaemon(t)
	id := postTo(t, "sender", "reader", "text").Message.ID
	if got := hookNotice(t, "sender"); got != "" {
		t.Fatalf("notice before = %q", got)
	}
	waited := make(chan string, 1)
	go func() {
		var out, errBuf bytes.Buffer
		exit := runWithInput([]string{"msg", "wait", "--as", "sender", "--receipts-for", id, "--timeout", "1500ms"}, &out, &errBuf, strings.NewReader(""))
		waited <- fmt.Sprintf("exit=%d %s%s", exit, out.String(), errBuf.String())
	}()
	if got := pollAs(t, "reader"); got != id {
		t.Fatalf("poll = %q", got)
	}
	if got := receivedBy(t, id); got != "reader" {
		t.Fatalf("received by %q", got)
	}
	if got := hookNotice(t, "sender"); got != "" {
		t.Errorf("notice after = %q", got)
	}
	if got := pollAs(t, "sender"); got != "" {
		t.Errorf("sender's inbox = %q", got)
	}
	if got := <-waited; !strings.Contains(got, "exit=3") || !strings.Contains(got, domain.CodeMsgWaitTimeout) {
		t.Errorf("the wait for a receipt ended with %q", got)
	}
}

// verifies: AIRA-435
func TestTheSenderSeesWhoReceivedABroadcast(t *testing.T) {
	setupRealBoardDaemon(t)
	readers := []string{"reader-a", "reader-b", "reader-c", "reader-d"}
	for _, r := range readers {
		if resp, exit := runMsgCLIJSON(t, "subscribe", "--as", r, "--channel", "dev"); exit != 0 {
			t.Fatalf("subscribe: %+v", resp)
		}
	}
	resp, _ := runMsgCLIJSON(t, "post", "text", "--as", "sender", "--channel", "dev", "--project", "")
	id := decodeRespData[domain.PostResult](t, resp).Message.ID
	for _, r := range readers[:3] {
		pollAs(t, r)
	}
	first := showAs(t, id, "sender")
	if len(first.Deliveries) != 3 || len(first.Audience) != 4 {
		t.Fatalf("show = %+v", first)
	}
	pollAs(t, "reader-a", "--since", "0")
	if again := showAs(t, id, "sender"); fmt.Sprint(again.Deliveries) != fmt.Sprint(first.Deliveries) {
		t.Fatalf("a second read changed %v to %v", first.Deliveries, again.Deliveries)
	}
	if resp, exit := runMsgCLIJSON(t, "ack", id, "--as", "reader-a"); exit != 0 {
		t.Fatalf("ack: %+v", resp)
	}

	var out ttyBuffer
	var errBuf bytes.Buffer
	if exit := runWithInput([]string{"msg", "show", id, "--as", "sender"}, &out, &errBuf, strings.NewReader("")); exit != 0 {
		t.Fatalf("show exit=%d %s", exit, errBuf.String())
	}
	for _, want := range []string{
		"audience now: 4 (sessions that receive it and used the board in the last 24 hours)",
		"received by 3: reader-a " + first.Deliveries[0].ReceivedAt[:16],
		"not yet: reader-d\n",
		"receipt ack by=reader-a",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("show lacks %q:\n%s", want, out.String())
		}
	}

	// A direct message has one line.
	direct := postTo(t, "sender", "reader-a", "text").Message.ID
	show := func() string {
		out.Reset()
		runWithInput([]string{"msg", "show", direct, "--as", "sender"}, &out, &errBuf, strings.NewReader(""))
		return out.String()
	}
	if got := show(); !strings.Contains(got, "received: not yet\n") || strings.Contains(got, "audience") {
		t.Errorf("show before the read:\n%s", got)
	}
	pollAs(t, "reader-a")
	if got := show(); !strings.Contains(got, "received: 20") {
		t.Errorf("show after the read:\n%s", got)
	}
}

// The state `seen` is gone: a read message is received without anyone saying so.
//
// verifies: AIRA-435
func TestTheSeenReceiptIsGone(t *testing.T) {
	setupRealBoardDaemon(t)
	id := postTo(t, "sender", "reader", "text").Message.ID
	if resp, exit := runMsgCLIJSON(t, "seen", id, "--as", "reader"); exit != 2 || !strings.Contains(resp.Error, "unknown") {
		t.Errorf("seen: exit=%d resp=%+v", exit, resp)
	}
	if err := domain.ValidateReceiptState("seen"); err == nil {
		t.Error("the daemon still accepts the state seen")
	}
}
