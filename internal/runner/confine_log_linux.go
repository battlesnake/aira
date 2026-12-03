//go:build linux

package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

const (
	confineLogDefaultFollowInterval = 200 * time.Millisecond
	confineLogPidfdPollTimeout      = 2 * time.Second
	confineLogFallbackMaxBackoff    = 1 * time.Second
)

// confinePidfdOpen is a test seam over unix.PidfdOpen so fallback polling can
// be exercised deterministically on kernels that support pidfd.
var confinePidfdOpen = unix.PidfdOpen

// ReadConfineLog answers `aira confine-log <selector>` against the real durable
// record store.
//
// It performs NO daemon round trip, deliberately and for AIRA-22's original
// reason: this is the read half of a survivability verb, and routing it through
// the component most likely to have been restarted during exactly the long pause
// the verb exists to survive would defeat it. `confine --status` reads the same
// store the same way; this reads one more file beside it.
//
// covers: AIRA-196
func ReadConfineLog(ctx context.Context, root string, request ConfineLogRequest) (*ConfineLogChunk, error) {
	grep, grepErr := compileCapturedGrep(request.Grep)
	if grepErr != nil {
		return nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --grep: %w", grepErr)
	}
	status, err := ConfineDetachStatusFor(root, request.Selector, request.Owner)
	if err != nil {
		return nil, err
	}
	// --follow waits for the job, then reads once, exactly as run-log does. The
	// MaxBytes gate is run-log's too: a capped (MCP) reader is answered
	// immediately rather than parked for the life of the job.
	if request.Follow && request.MaxBytes == 0 {
		status, err = followConfineLog(ctx, root, status)
		if err != nil {
			return nil, err
		}
	}
	path, stream, err := confineLogStreamPath(status.Record, request.Stream)
	if err != nil {
		return nil, err
	}
	// --full waives the FACE's observation cap for this one read, which is the
	// only reading under which the flag is true rather than decorative: on the
	// CLI there is no cap, so an unbounded read is already the default, and over
	// MCP the cap is exactly what --full asks to set aside. The caller opted in
	// explicitly and the response is one chunk, so nothing here is unbounded by
	// accident.
	//
	// Deliberately AFTER the follow gate above, which still reads
	// request.MaxBytes: `--follow --full` over a capped face must be answered
	// immediately rather than parking the request for the life of the job.
	//
	// run-log's identical --full is currently inert and AIRA-196 does NOT change
	// it: internal callers (core/run_wiring.go, store/gate_command.go) pass
	// Full: true ALONGSIDE a real cap they depend on, so giving Full this meaning
	// there would silently remove the run-report size bound. That gap is recorded,
	// not fixed here.
	maxBytes := request.MaxBytes
	if request.Full {
		maxBytes = 0
	}
	window, fault, readErr := readCapturedFile(capturedReadRequest{
		Path: path, From: request.From, Tail: request.Tail, MaxBytes: maxBytes, Grep: grep,
	})
	switch fault {
	case capturedFaultArgument:
		return nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: %w", readErr)
	case capturedFaultUnavailable:
		// Named, never silently empty: "the capture could not be read" and "the
		// job printed nothing" are different facts and only one of them is good
		// news.
		return nil, fmt.Errorf("%s: %s (%s): %w", CodeConfineLogUnavailable, status.Record.ScopeID, path, readErr)
	}
	return confineLogChunk(status, stream, path, request, window), nil
}

// followConfineLog waits for the resolved scope until no more bytes can arrive.
//
// Once the initial lookup resolves scopeID, follow pins to that single scope
// directory (O(1), never re-scanning root). It opens a pidfd for the supervisor
// and blocks in unix.Poll on {pidfd, cancelPipe} so waiting consumes ~0% CPU
// and wakes within <1ms of supervisor exit or ctx.Done(). Immediately after
// PidfdOpen it re-reads and re-classifies the scope (verifying StartTick and
// BootID while holding pidfd) so a reused PID cannot pin to an unrelated
// process. If PidfdOpen is unavailable (ENOSYS/EPERM/ESRCH), it falls back to
// single-file polling with bounded backoff (200ms -> 1s).
func followConfineLog(ctx context.Context, root string, status ConfineDetachStatus) (ConfineDetachStatus, error) {
	if confineLogFollowDone(status.State) {
		return status, nil
	}
	scopeID := status.Record.ScopeID
	refresh := func() (ConfineDetachStatus, error) {
		next, found, err := readAndClassifyConfineDetachScope(root, scopeID)
		if err != nil {
			return status, fmt.Errorf("%s: %w", CodeConfineOutcomeUnknown, err)
		}
		if !found {
			return status, fmt.Errorf("%s: selector %q matched no detached confine record", CodeConfineNotFound, scopeID)
		}
		return next, nil
	}

	pidfd := -1
	if pid := status.Record.Supervisor.PID; pid > 0 {
		fd, err := confinePidfdOpen(pid, 0)
		if err == nil {
			pidfd = fd
			defer func() {
				if pidfd >= 0 {
					_ = unix.Close(pidfd)
				}
			}()
			next, err := refresh()
			if err != nil {
				return status, err
			}
			status = next
			if confineLogFollowDone(status.State) {
				return status, nil
			}
		} else if errors.Is(err, unix.ESRCH) {
			next, err := refresh()
			if err != nil {
				return status, err
			}
			status = next
			if confineLogFollowDone(status.State) {
				return status, nil
			}
		}
	}

	if pidfd >= 0 {
		cancelR, cancelW, err := os.Pipe()
		if err == nil {
			stopCancel := make(chan struct{})
			cancelDone := make(chan struct{})
			go func() {
				defer close(cancelDone)
				select {
				case <-ctx.Done():
				case <-stopCancel:
				}
				_ = cancelW.Close()
			}()
			defer func() {
				close(stopCancel)
				<-cancelDone
				_ = cancelR.Close()
			}()

			pollTimeout := confineLogPidfdPollTimeout
			if confineLogFollowInterval > 0 && confineLogFollowInterval < confineLogDefaultFollowInterval {
				pollTimeout = confineLogFollowInterval
			}
			fds := []unix.PollFd{
				{Fd: int32(pidfd), Events: unix.POLLIN},
				{Fd: int32(cancelR.Fd()), Events: unix.POLLIN},
			}
			for !confineLogFollowDone(status.State) && pidfd >= 0 {
				if err := ctx.Err(); err != nil {
					return status, err
				}
				pidfdReady := false
				deadline := time.Now().Add(pollTimeout)
				for {
					rem := time.Until(deadline)
					if rem <= 0 {
						break
					}
					ms := int(rem / time.Millisecond)
					if ms <= 0 {
						ms = 1
					}
					fds[0].Revents = 0
					fds[1].Revents = 0
					n, pollErr := unix.Poll(fds, ms)
					if pollErr != nil {
						if errors.Is(pollErr, unix.EINTR) {
							if err := ctx.Err(); err != nil {
								return status, err
							}
							continue
						}
						_ = unix.Close(pidfd)
						pidfd = -1
						break
					}
					if n > 0 {
						if fds[1].Revents != 0 {
							if err := ctx.Err(); err != nil {
								return status, err
							}
						}
						if fds[0].Revents != 0 {
							pidfdReady = true
						}
						break
					}
				}
				if err := ctx.Err(); err != nil {
					return status, err
				}
				next, err := refresh()
				if err != nil {
					return status, err
				}
				status = next
				if confineLogFollowDone(status.State) {
					return status, nil
				}
				if pidfdReady {
					// pidfd already signaled exit/error while status remained non-terminal;
					// drop pidfd so poll() cannot busy-spin and fall back to bounded polling.
					_ = unix.Close(pidfd)
					pidfd = -1
				}
			}
			if confineLogFollowDone(status.State) {
				return status, nil
			}
		} else {
			_ = unix.Close(pidfd)
			pidfd = -1
		}
	}

	backoff := confineLogFollowInterval
	if backoff <= 0 {
		backoff = time.Millisecond
	}
	maxBackoff := confineLogFallbackMaxBackoff
	if backoff < confineLogDefaultFollowInterval {
		maxBackoff = backoff
	}
	for !confineLogFollowDone(status.State) {
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return status, ctx.Err()
		case <-timer.C:
		}
		next, err := refresh()
		if err != nil {
			return status, err
		}
		status = next
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
	return status, nil
}
