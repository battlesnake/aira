package daemon

import (
	"context"
	"log"
	"time"

	"aira/internal/core"
	"aira/internal/domain"
)

// boardHookCheck answers a turn hook. The notice it returns is already recorded
// as given; noticeReplied takes it back if the hook never got it.
//
// covers: AIRA-435
func (s *Server) boardHookCheck(ctx context.Context, args map[string]any) (core.Response, domain.GivenNotice) {
	bs, ok := s.boardStore()
	if !ok {
		return boardErrorResponse(CodeUnavailable, CodeUnavailable+": board store is unavailable"), domain.GivenNotice{}
	}
	var in domain.HookCheckInput
	if err := decodeBoardArgs(args, &in); err != nil {
		return boardStoreErrorResponse(err), domain.GivenNotice{}
	}
	notice, err := bs.TakeNotice(ctx, in)
	if err != nil {
		return boardStoreErrorResponse(err), domain.GivenNotice{}
	}
	return core.Response{OK: true, Code: "OK", Data: domain.HookCheckResult{Notice: notice.Text}}, notice
}

// noticeReplied withdraws a notice whose answer could not be written, so that
// the session hears it at its next check.
func (s *Server) noticeReplied(notice domain.GivenNotice, wrote bool) {
	bs, ok := s.boardStore()
	if wrote || notice.Text == "" || !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := bs.WithdrawNotice(ctx, notice); err != nil {
		log.Printf("aira daemon: withdraw board notice: %v", err)
	}
}
