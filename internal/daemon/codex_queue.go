package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"syscall"
	"time"

	"aira/internal/domain"
	"aira/internal/runner"
)

// codexQueueLimit bounds one run. A post waits for it.
const codexQueueLimit = 5 * time.Second

// runCodexQueue puts notice into a Codex thread with the documented `codex queue`
// command: an idle session starts a turn, a busy one takes it as its next turn.
// The arguments are a vector, never a shell line, and thread is a UUID (see
// runner.IsSessionName).
//
// covers: AIRA-435
func runCodexQueue(ctx context.Context, codex runner.CodexWake, thread, notice string, limit time.Duration) domain.WakeOutcome {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, codex.Binary, "queue", "--thread", thread, "--message", notice)
	cmd.Dir = "/" // no project's settings
	cmd.Env = os.Environ()
	if codex.Home != "" {
		cmd.Env = append(cmd.Env, "CODEX_HOME="+codex.Home)
	}
	// Its own process group, so that the limit also ends what it started.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	err := cmd.Run()
	switch {
	case err == nil:
		return domain.WakeOutcome{Result: domain.WakeHanded}
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return domain.WakeOutcome{Result: domain.WakeUnknown, Reason: fmt.Sprintf("codex queue was stopped after %v", limit)}
	}
	log.Printf("aira daemon: codex queue: %v: %.300s", err, output.String())
	return domain.WakeOutcome{Result: domain.WakeNotWoken, Reason: fmt.Sprintf("codex queue: %v", err)}
}
