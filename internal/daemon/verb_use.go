package daemon

import (
	"context"
	"fmt"
	"log"
	"net"
	"regexp"
	"strconv"
	"time"

	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/runner"
)

// The faces a verb invocation is counted under.
const (
	VerbUseFaceCLI  = "cli"
	VerbUseFaceMCP  = "mcp"
	VerbUseFaceHook = "hook"
	VerbUseFaceTUI  = "tui"
)

// The two project-less wire verbs of the use counter. Neither is an `aira` verb.
const (
	verbUseRecord = "verb-use-record"
	VerbUseRead   = "verb-use"
)

// VerbUseMaxDays bounds one read of the counts.
const VerbUseMaxDays = 366

// verbUseSendTimeout bounds the connect and the write of one count.
const verbUseSendTimeout = 100 * time.Millisecond

var verbUseVerb = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

// SendVerbUse tells the daemon that one verb was invoked. It is one-way: it does
// not wait for the count to be stored, never starts a daemon and reports nothing,
// so it can neither fail nor delay the verb. With no daemon listening the
// invocation is not counted. A daemon that predates the frame refuses it like any
// unknown verb, so no protocol bump is needed.
//
// covers: AIRA-418
func SendVerbUse(socket, verb, face, harness string) {
	conn, err := net.DialTimeout("unix", socket, verbUseSendTimeout)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetWriteDeadline(time.Now().Add(verbUseSendTimeout))
	_ = writeFrame(conn, RequestFrame{Proto: ProtocolVersion, Request: core.Request{
		Verb: verbUseRecord, Args: map[string]any{"verb": verb, "face": face, "harness": harness},
	}})
}

// recordVerbUse stores one count on the connection's own goroutine. The sender
// does not read a reply, so a failure is logged.
func (s *Server) recordVerbUse(args map[string]any) {
	verb, face, harness := stringArg(args, "verb"), stringArg(args, "face"), stringArg(args, "harness")
	if s.db == nil || !verbUseVerb.MatchString(verb) || !validVerbUseFace(face) || !validVerbUseHarness(harness) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), admitHistoryTimeout)
	defer cancel()
	if err := s.db.RecordVerbUse(ctx, time.Now(), verb, face, harness); err != nil {
		log.Printf("aira daemon: count verb use: %v", err)
	}
}

func validVerbUseFace(face string) bool {
	switch face {
	case VerbUseFaceCLI, VerbUseFaceMCP, VerbUseFaceHook, VerbUseFaceTUI:
		return true
	}
	return false
}

func validVerbUseHarness(name string) bool {
	return name == runner.UnknownHarness || runner.IsSessionHarness(name)
}

// readVerbUse answers `aira daemon verb-use`.
func (s *Server) readVerbUse(args map[string]any) core.Response {
	days, err := strconv.Atoi(stringArg(args, "days"))
	if err != nil || days < 1 || days > VerbUseMaxDays {
		return core.Response{Code: "E_ARGUMENT_INVALID", Error: fmt.Sprintf("E_ARGUMENT_INVALID: days must be 1 to %d", VerbUseMaxDays), Exit: codes.ExitForCode("E_ARGUMENT_INVALID")}
	}
	if s.db == nil {
		return core.Response{Code: CodeUnavailable, Error: CodeUnavailable + ": state database is unavailable", Exit: codes.ExitForCode(CodeUnavailable)}
	}
	ctx, cancel := context.WithTimeout(context.Background(), dumpHistoryTimeout)
	defer cancel()
	report, err := s.db.VerbUse(ctx, time.Now(), days)
	if err != nil {
		return core.Response{Code: CodeInternal, Error: CodeInternal + ": read verb use: " + err.Error(), Exit: codes.ExitForCode(CodeInternal)}
	}
	return core.Response{OK: true, Code: "OK", Data: report}
}
