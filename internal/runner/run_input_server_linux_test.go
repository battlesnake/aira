//go:build linux

package runner

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/testdeadline"
)

func dialAndStreamRunInputForTest(ctx context.Context, owner string, steal bool, dialFn func(context.Context, string) (net.Conn, error), reader io.Reader, closeStdin bool) (int64, bool, error) {
	conn, err := dialRunInput(ctx, "/run-input-seam.sock", owner, steal, dialFn)
	if err != nil {
		return 0, false, err
	}
	defer conn.Close()
	return streamRunInput(conn, reader, closeStdin)
}

// TestRunInputClientRetriesTransientBusyOnceWithoutResending proves a transient
// BUSY (a racing slot release) is retried and succeeds WITHOUT resending data:
// the first HELLO is answered BUSY, the second is served fully (Sol build r1 P2).
func TestRunInputClientRetriesTransientBusyOnceWithoutResending(t *testing.T) {
	var attempts atomic.Int32
	var attempt1SawData atomic.Bool
	dialFn := func(context.Context, string) (net.Conn, error) {
		client, server := net.Pipe()
		attempt := attempts.Add(1)
		go func() {
			defer server.Close()
			if op, _, err := readRunInputFrame(server); err != nil || op != runInputOpHello {
				return
			}
			if attempt == 1 {
				_ = writeRunInputError(server, "E_RUN_INPUT_BUSY", 0, "busy")
				_ = server.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
				if op, _, err := readRunInputFrame(server); err == nil && op == runInputOpData {
					attempt1SawData.Store(true)
				}
				return
			}
			_ = writeRunInputFrame(server, runInputOpAck, encodeRunInputAck(0))
			var committed int64
			for {
				op, payload, err := readRunInputFrame(server)
				if err != nil {
					return
				}
				switch op {
				case runInputOpData:
					committed += int64(len(payload))
					_ = writeRunInputFrame(server, runInputOpAck, encodeRunInputAck(committed))
				case runInputOpClose:
					_ = writeRunInputFrame(server, runInputOpAck, encodeRunInputAck(committed))
					return
				}
			}
		}()
		return client, nil
	}
	accepted, closed, err := dialAndStreamRunInputForTest(context.Background(), "owner", false, dialFn, bytes.NewReader([]byte("hello")), true)
	if err != nil || accepted != 5 || !closed || attempts.Load() != 2 {
		t.Fatalf("accepted=%d closed=%v err=%v attempts=%d", accepted, closed, err, attempts.Load())
	}
	if attempt1SawData.Load() {
		t.Fatal("client sent DATA on the BUSY-refused first attempt (would duplicate on retry)")
	}
}

// TestRunInputClientGenuineBusyTerminatesAtBudget proves a persistently busy run
// is reported honestly after the bounded retry budget, not looped forever.
func TestRunInputClientGenuineBusyTerminatesAtBudget(t *testing.T) {
	start := time.Now()
	var lastDialNanos atomic.Int64
	dialFn := func(context.Context, string) (net.Conn, error) {
		lastDialNanos.Store(int64(time.Since(start)))
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			if op, _, err := readRunInputFrame(server); err != nil || op != runInputOpHello {
				return
			}
			_ = writeRunInputError(server, "E_RUN_INPUT_BUSY", 0, "busy")
		}()
		return client, nil
	}
	_, _, err := dialAndStreamRunInputForTest(context.Background(), "owner", false, dialFn, bytes.NewReader([]byte("x")), false)
	var inputErr *RunInputError
	if !errors.As(err, &inputErr) || inputErr.Code != "E_RUN_INPUT_BUSY" {
		t.Fatalf("genuine busy err=%v", err)
	}
	if elapsed := time.Since(start); elapsed < runInputBusyRetryBudget || testdeadline.Exceeded(elapsed, 3*time.Second) {
		t.Fatalf("busy budget elapsed=%v (want ~%v, bounded)", elapsed, runInputBusyRetryBudget)
	}
	if lastDial := time.Duration(lastDialNanos.Load()); lastDial >= runInputBusyRetryBudget+50*time.Millisecond {
		t.Fatalf("a dial began %v after start, past the %v budget", lastDial, runInputBusyRetryBudget)
	}
}

func TestRunInputClientSilentServerHandshakeDeadlineFires(t *testing.T) {
	dialFn := func(context.Context, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			_, _, _ = readRunInputFrame(server)
			_, _, _ = readRunInputFrame(server)
		}()
		return client, nil
	}
	start := time.Now()
	_, _, err := dialAndStreamRunInputForTest(context.Background(), "owner", false, dialFn, bytes.NewReader([]byte("x")), false)
	var inputErr *RunInputError
	if !errors.As(err, &inputErr) || inputErr.Code != "E_RUN_INPUT_UNREACHABLE" || inputErr.Committed != 0 {
		t.Fatalf("silent server err=%v (want a bounded E_RUN_INPUT_UNREACHABLE committed=0)", err)
	}
	elapsed := time.Since(start)
	if elapsed < runInputHandshakeTimeout-200*time.Millisecond || testdeadline.Exceeded(elapsed, runInputHandshakeTimeout+2*time.Second) {
		t.Fatalf("handshake deadline elapsed=%v (want ~%v)", elapsed, runInputHandshakeTimeout)
	}
}

// TestRunInputClientNonBusyHelloErrorNotRetried proves ONLY BUSY is retried: a
// FOREIGN_OWNER HELLO refusal returns immediately after a single attempt.
func TestRunInputClientNonBusyHelloErrorNotRetried(t *testing.T) {
	var attempts atomic.Int32
	dialFn := func(context.Context, string) (net.Conn, error) {
		client, server := net.Pipe()
		attempts.Add(1)
		go func() {
			defer server.Close()
			if op, _, err := readRunInputFrame(server); err != nil || op != runInputOpHello {
				return
			}
			_ = writeRunInputError(server, "E_RUN_INPUT_FOREIGN_OWNER", 0, "foreign owner")
		}()
		return client, nil
	}
	_, _, err := dialAndStreamRunInputForTest(context.Background(), "owner", false, dialFn, bytes.NewReader([]byte("x")), false)
	var inputErr *RunInputError
	if !errors.As(err, &inputErr) || inputErr.Code != "E_RUN_INPUT_FOREIGN_OWNER" || attempts.Load() != 1 {
		t.Fatalf("non-BUSY HELLO error err=%v attempts=%d (want single attempt)", err, attempts.Load())
	}
}

func TestRunInputClientDroppedBeforeFinalACKIsOutcomeUnknownWithoutRetry(t *testing.T) {
	client, server := net.Pipe()
	dials := 0
	dialFn := func(context.Context, string) (net.Conn, error) {
		dials++
		return &closeAllWriteConn{Conn: client}, nil
	}
	received := make(chan []byte, 1)
	go func() {
		defer server.Close()
		_, _, _ = readRunInputFrame(server)
		_ = writeRunInputFrame(server, runInputOpAck, encodeRunInputAck(0))
		_, payload, _ := readRunInputFrame(server)
		received <- append([]byte(nil), payload...)
		_ = writeRunInputFrame(server, runInputOpAck, encodeRunInputAck(int64(len(payload))))
		_, _, _ = readRunInputFrame(server)
	}()
	accepted, _, err := dialAndStreamRunInputForTest(context.Background(), "owner", false, dialFn, bytes.NewReader([]byte("once")), false)
	var inputErr *RunInputError
	if accepted != 4 || !errors.As(err, &inputErr) || inputErr.Code != "E_RUN_INPUT_OUTCOME_UNKNOWN" || inputErr.Committed != 4 || dials != 1 {
		t.Fatalf("accepted=%d err=%v dials=%d", accepted, err, dials)
	}
	if got := <-received; !bytes.Equal(got, []byte("once")) {
		t.Fatalf("received=%q", got)
	}
}

func TestRunInputClientReportsDeterminatePartialCommittedCount(t *testing.T) {
	inputR, inputW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer inputR.Close()
	defer inputW.Close()
	plane := &runInputPlane{inputW: inputW, owner: "owner", peerUID: func(net.Conn) (int, error) { return os.Geteuid(), nil }}
	plane.state.Store(1)
	client, server := net.Pipe()
	dialFn := func(context.Context, string) (net.Conn, error) { return client, nil }
	go plane.handle(server)
	go func() {
		_, _ = io.CopyN(io.Discard, inputR, 4096)
		_ = inputR.Close()
	}()
	payload := make([]byte, MaxRunInputFrameBytes)
	_, _, err = dialAndStreamRunInputForTest(context.Background(), "owner", false, dialFn, bytes.NewReader(payload), false)
	var inputErr *RunInputError
	if !errors.As(err, &inputErr) || inputErr.Code != "E_RUN_INPUT_PARTIAL" || inputErr.Committed <= 0 || inputErr.Committed >= int64(len(payload)) {
		t.Fatalf("partial error=%v", err)
	}
}

type closeAllWriteConn struct{ net.Conn }

func (c *closeAllWriteConn) CloseWrite() error { return c.Close() }

func TestRunInputServerACKReconnectAppendAndExplicitClose(t *testing.T) {
	plane := newTestRunInputPlane(t, "owner")
	plane.serve()

	first := dialRunInputHello(t, plane.path, runInputHello{Owner: "owner"})
	if err := writeRunInputFrame(first, runInputOpData, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if committed := mustRunInputACK(t, first); committed != 5 {
		t.Fatalf("first ACK=%d", committed)
	}
	if err := first.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if committed := mustRunInputACK(t, first); committed != 5 {
		t.Fatalf("final first ACK=%d", committed)
	}
	_ = first.Close()

	second := dialRunInputHello(t, plane.path, runInputHello{Owner: "owner"})
	if err := writeRunInputFrame(second, runInputOpData, []byte("second")); err != nil {
		t.Fatal(err)
	}
	if committed := mustRunInputACK(t, second); committed != 6 {
		t.Fatalf("second ACK=%d", committed)
	}
	if err := writeRunInputFrame(second, runInputOpClose, nil); err != nil {
		t.Fatal(err)
	}
	if committed := mustRunInputACK(t, second); committed != 6 {
		t.Fatalf("close ACK=%d", committed)
	}
	_ = second.Close()

	data, err := io.ReadAll(plane.inputR)
	if err != nil || !bytes.Equal(data, []byte("firstsecond")) {
		t.Fatalf("stdin=%q err=%v", data, err)
	}
}

func TestRunInputServerContinuousAcceptBusyWithNonReadingPeer(t *testing.T) {
	plane := newTestRunInputPlane(t, "owner")
	plane.serve()
	active := dialRunInputHello(t, plane.path, runInputHello{Owner: "owner"})
	defer active.Close()

	nonReading, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: plane.path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer nonReading.Close()

	third, err := net.DialTimeout("unix", plane.path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer third.Close()
	_ = third.SetReadDeadline(time.Now().Add(testdeadline.Wait(time.Second)))
	op, payload, err := readRunInputFrame(third)
	if err != nil || op != runInputOpError {
		t.Fatalf("third op=%d payload=%q err=%v", op, payload, err)
	}
	var inputErr *RunInputError
	if err := decodeRunInputWireError(payload); !errors.As(err, &inputErr) || inputErr.Code != "E_RUN_INPUT_BUSY" {
		t.Fatalf("third refusal=%v", err)
	}
}

func TestRunInputServerAuthStealAndFraming(t *testing.T) {
	t.Run("peer uid", func(t *testing.T) {
		plane := newTestRunInputPlane(t, "owner")
		plane.peerUID = func(net.Conn) (int, error) { return os.Geteuid() + 1, nil }
		plane.serve()
		conn, err := net.Dial("unix", plane.path)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		hello, _ := encodeRunInputJSON(runInputHello{Owner: "owner"})
		_ = writeRunInputFrame(conn, runInputOpHello, hello)
		assertRunInputErrorCode(t, conn, "E_RUN_INPUT_PROTOCOL")
	})

	t.Run("foreign and steal", func(t *testing.T) {
		plane := newTestRunInputPlane(t, "owner-a")
		plane.serve()
		foreign := mustDialRunInputRawHello(t, plane.path, runInputHello{Owner: "owner-b"})
		assertRunInputErrorCode(t, foreign, "E_RUN_INPUT_FOREIGN_OWNER")
		_ = foreign.Close()
		steal := dialRunInputHello(t, plane.path, runInputHello{Owner: "owner-b", Steal: true})
		_ = writeRunInputFrame(steal, runInputOpClose, nil)
		_ = mustRunInputACK(t, steal)
		_ = steal.Close()
	})

	t.Run("oversize leaves pipe untouched", func(t *testing.T) {
		plane := newTestRunInputPlane(t, "owner")
		plane.serve()
		conn := dialRunInputHello(t, plane.path, runInputHello{Owner: "owner"})
		var header [5]byte
		header[0] = runInputOpData
		binary.BigEndian.PutUint32(header[1:], uint32(MaxRunInputFrameBytes+1))
		if _, err := conn.Write(header[:]); err != nil {
			t.Fatal(err)
		}
		assertRunInputErrorCode(t, conn, "E_RUN_INPUT_PROTOCOL")
		_ = conn.Close()
		closer := dialRunInputHello(t, plane.path, runInputHello{Owner: "owner"})
		_ = writeRunInputFrame(closer, runInputOpClose, nil)
		_ = mustRunInputACK(t, closer)
		data, err := io.ReadAll(plane.inputR)
		if err != nil || len(data) != 0 {
			t.Fatalf("pipe changed: %x err=%v", data, err)
		}
	})
}

func newTestRunInputPlane(t *testing.T, owner string) *runInputPlane {
	t.Helper()
	base := newRunInputRuntimeDir(t)
	plane, err := prepareRunInputPlane(base, "RUN-1", owner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(plane.closeTerminal)
	info, err := os.Stat(plane.path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode=%v err=%v", info, err)
	}
	return plane
}

func newRunInputRuntimeDir(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, "tmp", "aira-d6-run-input-tests")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	base, err := os.MkdirTemp(root, "case-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	absolute, err := filepath.Abs(base)
	if err != nil {
		t.Fatal(err)
	}
	return absolute
}

// dialRunInputRawHello dials and sends HELLO without reading the reply. The
// server closes a refused connection right after writing its error frame, so this
// write can lose that race and fail with a broken pipe (AIRA-173); the refusal it
// already queued is read back and RETURNED, so the caller can tell a transient
// BUSY from a genuine early close instead of failing on the bare write error.
func dialRunInputRawHello(t *testing.T, path string, hello runInputHello) (*net.UnixConn, error) {
	t.Helper()
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := encodeRunInputJSON(hello)
	// Bound the classifying read; cleared again on the success path so the caller
	// keeps the undeadlined connection it had before.
	_ = conn.SetDeadline(time.Now().Add(testdeadline.Wait(2 * time.Second)))
	if writeErr := writeRunInputFrame(conn, runInputOpHello, payload); writeErr != nil {
		refusal := classifyRunInputHelloWriteError(conn, writeErr)
		_ = conn.Close()
		return nil, refusal
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func mustDialRunInputRawHello(t *testing.T, path string, hello runInputHello) *net.UnixConn {
	t.Helper()
	conn, err := dialRunInputRawHello(t, path, hello)
	if err != nil {
		t.Fatalf("HELLO write refused: %v", err)
	}
	return conn
}

// transientRunInputBusy reports whether a refusal is the sequential-reconnect race
// with the prior handler's single-writer-slot release: a ZERO-committed BUSY, safe
// to retry because no DATA has been sent. Every other refusal — and a peer that
// closed without one — is a real early close and is never retried away.
func transientRunInputBusy(err error) bool {
	var inputErr *RunInputError
	return errors.As(err, &inputErr) && inputErr.Code == "E_RUN_INPUT_BUSY" && inputErr.Committed == 0
}

func dialRunInputHello(t *testing.T, path string, hello runInputHello) *net.UnixConn {
	t.Helper()
	deadline := time.Now().Add(testdeadline.Wait(2 * time.Second))
	for {
		// The same transient BUSY can surface on either side of the HELLO write,
		// depending on whether the refuse-and-close beat it (AIRA-173): both are
		// retried within one bounded budget, and nothing else is.
		conn, refusal := dialRunInputRawHello(t, path, hello)
		if refusal != nil {
			if transientRunInputBusy(refusal) && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
				continue
			}
			t.Fatalf("HELLO write refused: %v", refusal)
		}
		_ = conn.SetReadDeadline(time.Now().Add(testdeadline.Wait(2 * time.Second))) // a silent server can't hang the helper
		op, payload, err := readRunInputFrame(conn)
		if err != nil {
			t.Fatalf("HELLO response op=%d err=%v", op, err)
		}
		if op == runInputOpAck {
			committed, decErr := decodeRunInputAck(payload)
			if decErr != nil || committed != 0 {
				t.Fatalf("HELLO ACK=%d err=%v", committed, decErr)
			}
			_ = conn.SetReadDeadline(time.Time{})
			return conn
		}
		if op == runInputOpError {
			wireErr := decodeRunInputWireError(payload)
			// A sequential reconnect can transiently race the prior handler's
			// single-writer-slot release; a ZERO-committed BUSY is safe to retry
			// within a bounded budget (raw prompt-BUSY tests connect directly).
			if transientRunInputBusy(wireErr) && time.Now().Before(deadline) {
				_ = conn.Close()
				time.Sleep(5 * time.Millisecond)
				continue
			}
			t.Fatalf("HELLO error: %v", wireErr)
		}
		t.Fatalf("unexpected HELLO response op=%d", op)
	}
}

func mustRunInputACK(t *testing.T, reader io.Reader) int64 {
	t.Helper()
	op, payload, err := readRunInputFrame(reader)
	if err != nil || op != runInputOpAck {
		t.Fatalf("ACK op=%d payload=%x err=%v", op, payload, err)
	}
	committed, err := decodeRunInputAck(payload)
	if err != nil {
		t.Fatal(err)
	}
	return committed
}

func assertRunInputErrorCode(t *testing.T, reader io.Reader, code string) {
	t.Helper()
	op, payload, err := readRunInputFrame(reader)
	if err != nil || op != runInputOpError {
		t.Fatalf("error frame op=%d payload=%q err=%v", op, payload, err)
	}
	var inputErr *RunInputError
	decoded := decodeRunInputWireError(payload)
	if !errors.As(decoded, &inputErr) || inputErr.Code != code {
		t.Fatalf("error=%v want=%s", decoded, code)
	}
}
