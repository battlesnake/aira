package daemon

import (
	"context"
	"net"
	"strings"
	"testing"

	"aira/internal/core"
	"aira/internal/domain"
)

// boardCall runs one board request over a connection; with a false read the
// caller hangs up before the answer.
func boardCall(t *testing.T, s *Server, verb string, args map[string]any, read bool) core.Response {
	t.Helper()
	server, client := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.serveConnection(context.Background(), server)
	}()
	if err := writeFrame(client, RequestFrame{Proto: ProtocolVersion, Request: core.Request{Verb: verb, Args: args}}); err != nil {
		t.Fatal(err)
	}
	var frame ResponseFrame
	if read {
		if err := readFrame(client, &frame); err != nil {
			t.Fatal(err)
		}
	}
	_ = client.Close()
	<-done
	return frame.CoreResponse()
}

func newBoardServer(t *testing.T) (*Server, *hookedBoardStore) {
	t.Helper()
	s, bs := NewServer(testPaths(t)), newBoardStore(t)
	s.BoardStore, s.stopping = bs, make(chan struct{})
	return s, bs
}

func hookNotice(t *testing.T, s *Server, agent string, read bool) string {
	t.Helper()
	resp := boardCall(t, s, core.VerbMsgHookCheck, map[string]any{"agent": agent}, read)
	if !read {
		return ""
	}
	if !resp.OK {
		t.Fatalf("hook check: %+v", resp)
	}
	var res domain.HookCheckResult
	if err := decodeBoardArgs(resp.Data.(map[string]any), &res); err != nil {
		t.Fatal(err)
	}
	return res.Notice
}

// verifies: AIRA-435
//
// A hook that is killed before it reads the answer has told its session nothing.
func TestBoardHookCheckCountsOnlyAnAnswerThatWasWritten(t *testing.T) {
	s, bs := newBoardServer(t)
	if _, err := bs.PostMessage(context.Background(), domain.PostInput{From: "a", To: "me", Body: "x"}); err != nil {
		t.Fatal(err)
	}
	hookNotice(t, s, "me", false)
	if got := hookNotice(t, s, "me", true); !strings.Contains(got, "direct 1") {
		t.Fatalf("after a lost answer: %q", got)
	}
	if got := hookNotice(t, s, "me", true); got != "" {
		t.Fatalf("told twice: %q", got)
	}
}
