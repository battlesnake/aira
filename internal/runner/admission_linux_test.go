//go:build linux

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type chunkReader struct{ reader io.Reader }

func (r chunkReader) Read(p []byte) (int, error) {
	if len(p) > 1 {
		p = p[:1]
	}
	return r.reader.Read(p)
}

type deadlineReadError struct{}

func (deadlineReadError) Error() string   { return "deadline" }
func (deadlineReadError) Timeout() bool   { return true }
func (deadlineReadError) Temporary() bool { return true }

type deadlineFrameConn struct {
	mu     sync.Mutex
	reader *bytes.Reader
	closed atomic.Bool
}

func (c *deadlineFrameConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, err := c.reader.Read(p)
	if n > 0 && c.reader.Len() == 0 {
		return n, deadlineReadError{}
	}
	return n, err
}
func (c *deadlineFrameConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *deadlineFrameConn) Close() error                { c.closed.Store(true); return nil }
func (c *deadlineFrameConn) LocalAddr() net.Addr         { return testNetAddr("local") }
func (c *deadlineFrameConn) RemoteAddr() net.Addr        { return testNetAddr("remote") }
func (c *deadlineFrameConn) SetDeadline(time.Time) error { return nil }
func (c *deadlineFrameConn) SetReadDeadline(time.Time) error {
	return nil
}
func (c *deadlineFrameConn) SetWriteDeadline(time.Time) error {
	return nil
}

type testNetAddr string

func (a testNetAddr) Network() string { return "test" }
func (a testNetAddr) String() string  { return string(a) }

type instantClock struct {
	mu  sync.Mutex
	now time.Time
}

func newInstantClock() *instantClock { return &instantClock{now: time.Unix(100, 0)} }
func (c *instantClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}
func (c *instantClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	c.mu.Unlock()
	ch := make(chan time.Time, 1)
	ch <- now
	return ch
}

func currentSliceForTest(t *testing.T) string {
	t.Helper()
	mount, err := UnifiedCgroupMount()
	if err != nil {
		t.Fatal(err)
	}
	current, err := CurrentCgroupPath(mount)
	if err != nil {
		t.Fatal(err)
	}
	path, ok, reason := resolveSlicePathAt(current, mount, current)
	if !ok {
		t.Fatalf("resolve current slice: %s", reason)
	}
	return path
}

func gateOnlyRunner(t *testing.T, clock Clock, _ func(string) (int64, int64, bool, string)) (*Runner, string) {
	t.Helper()
	path := currentSliceForTest(t)
	return &Runner{memorySlice: path, memoryReserve: 40, admissionMaxWait: 100 * time.Millisecond, pollInterval: 10 * time.Millisecond, clock: clock}, path
}

func TestResolveSlicePathTable(t *testing.T) {
	mount := t.TempDir()
	ancestor := filepath.Join(mount, "user.slice", "whale.slice")
	current := filepath.Join(ancestor, "session.scope")
	if err := os.MkdirAll(current, 0o755); err != nil {
		t.Fatal(err)
	}
	relative := filepath.Join(mount, "machine.slice")
	if err := os.Mkdir(relative, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(mount, "escape.slice")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, value, want string
		ok                bool
	}{
		{name: "absolute", value: relative, want: relative, ok: true},
		{name: "mount relative", value: "machine.slice", want: relative, ok: true},
		{name: "bare ancestor", value: "whale.slice", want: ancestor, ok: true},
		{name: "nonexistent", value: "missing.slice"},
		{name: "dotdot escape", value: "../outside"},
		{name: "symlink escape", value: "escape.slice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, reason := resolveSlicePathAt(tc.value, mount, current)
			if ok != tc.ok || (!ok && reason != "slice-not-found") {
				t.Fatalf("resolve=(%q,%v,%q)", got, ok, reason)
			}
			if ok && filepath.Clean(got) != filepath.Clean(tc.want) {
				t.Fatalf("got=%q want=%q", got, tc.want)
			}
		})
	}
}

func TestAdmissionT1DisabledAndNoDaemonUnevaluated(t *testing.T) {
	if result, err := (&Runner{}).admit(context.Background(), Request{}); err != nil || result.state != "disabled" {
		t.Fatalf("disabled result=%+v err=%v", result, err)
	}
	override := int64(70)
	if result, err := (&Runner{}).admit(context.Background(), Request{MemoryReserveOverride: &override}); err != nil || result.state != "disabled" {
		t.Fatalf("override enabled statically-disabled admission: result=%+v err=%v", result, err)
	}
	// S13: with a slice and reserve configured but NO admission daemon socket, admit()
	// no longer flock-gates (the fallback is deleted). A non-exclusive launch is
	// `unevaluated` with reason "no-daemon" and a stderr warning; it runs ungoverned
	// (and `--require-admission` refuses it). The injected sliceMemory fn is never
	// consulted — there is no self-gating loop left to read it.
	var diagnostics bytes.Buffer
	r, _ := gateOnlyRunner(t, newInstantClock(), func(string) (int64, int64, bool, string) { return 0, 100, true, "" })
	r.diagnostics = &diagnostics
	result, err := r.admit(context.Background(), Request{})
	if err != nil || result.state != "unevaluated" || result.reason != "no-daemon" || !strings.Contains(diagnostics.String(), "warning") {
		t.Fatalf("no-daemon result=%+v err=%v diagnostics=%q", result, err, diagnostics.String())
	}
}

func TestRunnerNewDefaultsAndValidatesAdmissionTiming(t *testing.T) {
	r, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if r.admissionMaxWait != 30*time.Minute || r.pollInterval != 2*time.Second {
		t.Fatalf("maxWait=%s poll=%s", r.admissionMaxWait, r.pollInterval)
	}
	for _, cfg := range []Config{
		{AdmissionMaxWait: -time.Second},
		{PollInterval: -time.Second},
	} {
		if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "E_CONFIG_INVALID") {
			t.Fatalf("New(%+v) err=%v", cfg, err)
		}
	}
}

func TestAdmissionT6NoAdmitBypassesPressure(t *testing.T) {
	r, _ := gateOnlyRunner(t, newInstantClock(), func(string) (int64, int64, bool, string) { panic("must not read") })
	result, err := r.admit(context.Background(), Request{NoAdmit: true})
	if err != nil || result.state != "bypassed" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestAdmissionDiagnosticsErrorsAreIgnored(t *testing.T) {
	r, _ := gateOnlyRunner(t, newInstantClock(), func(string) (int64, int64, bool, string) { return 0, 0, false, "read-error" })
	r.diagnostics = failingWriter{}
	if result, err := r.admit(context.Background(), Request{}); err != nil || result.state != "unevaluated" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestDaemonAdmitReadFullFraming(t *testing.T) {
	want := runnerAdmitResponseFrame{OK: true, Code: "OK", Data: json.RawMessage(`{"state":"waited","waited_ms":17}`)}
	var encoded bytes.Buffer
	if err := writeRunnerAdmitFrame(&encoded, want); err != nil {
		t.Fatal(err)
	}
	var got runnerAdmitResponseFrame
	if err := readRunnerAdmitFrame(chunkReader{reader: bytes.NewReader(encoded.Bytes())}, &got); err != nil {
		t.Fatalf("one-byte framing failed: %v", err)
	}
	if !got.OK || got.Code != "OK" || !bytes.Equal(got.Data, want.Data) {
		t.Fatalf("frame=%+v", got)
	}
	for name, cut := range map[string]int{"partial header": 2, "partial payload": len(encoded.Bytes()) - 1} {
		t.Run(name, func(t *testing.T) {
			var frame runnerAdmitResponseFrame
			if err := readRunnerAdmitFrame(bytes.NewReader(encoded.Bytes()[:cut]), &frame); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("error=%v, want io.ErrUnexpectedEOF", err)
			}
		})
	}
}

func TestDaemonAdmitGrantStatesRemainByteIdentical(t *testing.T) {
	for _, state := range []string{"immediate", "waited", "unevaluated"} {
		t.Run(state, func(t *testing.T) {
			clock := newInstantClock()
			runner, _ := gateOnlyRunner(t, clock, func(string) (int64, int64, bool, string) { return 0, 100, true, "" })
			client, server := net.Pipe()
			runner.admitDialFn = func(context.Context, string) (net.Conn, error) { return client, nil }
			go func() {
				defer server.Close()
				var request runnerAdmitRequestFrame
				if readRunnerAdmitFrame(server, &request) != nil {
					return
				}
				data, _ := json.Marshal(runnerAdmitGrant{State: state, Reason: "reason", WaitedMS: 7, Reserve: 40, Basis: "pinned:client"})
				_ = writeRunnerAdmitFrame(server, runnerAdmitResponseFrame{OK: true, Code: "OK", Data: data})
				var one [1]byte
				_, _ = server.Read(one[:])
			}()
			result, err := runner.admit(context.Background(), Request{})
			if err != nil || result.state != state || result.reason != "reason" || result.waitedMS != 7 {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			result.releaseAdmission()
		})
	}
	for _, state := range []string{"disabled", "bypassed"} {
		runner := &Runner{clock: newInstantClock()}
		request := Request{NoAdmit: state == "bypassed"}
		if state == "bypassed" {
			runner.memorySlice, runner.memoryReserve = "/unused", 1
		}
		result, err := runner.admit(context.Background(), request)
		if err != nil || result.state != state {
			t.Fatalf("%s result=%+v err=%v", state, result, err)
		}
	}
}

func TestConfineAdmitFrameCarriesScopeNameAndOwner(t *testing.T) {
	r, _ := gateOnlyRunner(t, newInstantClock(), func(string) (int64, int64, bool, string) { return 0, 100, true, "" })
	client, server := net.Pipe()
	r.admitDialFn = func(context.Context, string) (net.Conn, error) { return client, nil }
	seen := make(chan map[string]any, 1)
	go func() {
		defer server.Close()
		var request runnerAdmitRequestFrame
		if err := readRunnerAdmitFrame(server, &request); err != nil {
			return
		}
		seen <- request.Request.Args
		data, _ := json.Marshal(runnerAdmitGrant{State: "immediate", Reserve: 40, Basis: "pinned:client"})
		_ = writeRunnerAdmitFrame(server, runnerAdmitResponseFrame{OK: true, Code: "OK", Data: data})
		var one [1]byte
		_, _ = server.Read(one[:])
	}()
	result, err := r.admit(context.Background(), Request{ConfineScopeID: "CONFINE-job-123-abc", ConfineName: "job", ConfineOwner: "session-a"})
	if err != nil {
		t.Fatal(err)
	}
	args := <-seen
	if args["scope_id"] != "CONFINE-job-123-abc" || args["name"] != "job" || args["owner"] != "session-a" {
		t.Fatalf("admit args=%v", args)
	}
	result.releaseAdmission()
}

func TestDaemonAdmitFrameUsesOverrideReserve(t *testing.T) {
	positive, zero, negative := int64(70), int64(0), int64(-1)
	for _, test := range []struct {
		name     string
		override *int64
		want     int64
	}{
		{name: "nil preserves static", want: 40},
		{name: "positive replaces static", override: &positive, want: positive},
		{name: "zero preserves static", override: &zero, want: 40},
		{name: "negative preserves static", override: &negative, want: 40},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, _ := gateOnlyRunner(t, newInstantClock(), func(string) (int64, int64, bool, string) { return 0, 100, true, "" })
			client, server := net.Pipe()
			r.admitDialFn = func(context.Context, string) (net.Conn, error) { return client, nil }
			reserveCh := make(chan int64, 1)
			go func() {
				defer server.Close()
				var request runnerAdmitRequestFrame
				if err := readRunnerAdmitFrame(server, &request); err != nil {
					return
				}
				reserve, _ := request.Request.Args["reserve"].(float64)
				reserveCh <- int64(reserve)
				data, _ := json.Marshal(runnerAdmitGrant{State: "immediate", Reserve: test.want, Basis: "pinned:client"})
				_ = writeRunnerAdmitFrame(server, runnerAdmitResponseFrame{OK: true, Code: "OK", Data: data})
				var one [1]byte
				_, _ = server.Read(one[:])
			}()
			result, err := r.admit(context.Background(), Request{MemoryReserveOverride: test.override})
			if err != nil {
				t.Fatal(err)
			}
			defer result.releaseAdmission()
			if got := <-reserveCh; got != test.want {
				t.Fatalf("daemon reserve=%d want %d", got, test.want)
			}
		})
	}
}

// S13 replaced the daemon-failure→flock fallback with reconnect (transport
// failure) or a terminal refuse (well-formed refusal). The former
// TestDaemonAdmitWedgedDaemonDeadlineFallsToFlock and
// TestDaemonAdmitPartialFrameFallsToFlock pinned the removed behavior (a wedged
// daemon tripping a transport deadline into flock; a partial frame into flock).
// The new behavior — block/reconnect on transport failure, never fall open — is
// pinned by TestAdmitTransportFailureReconnectsAndNeverFlocks,
// TestAdmitWellFormedRefusalIsTerminalNeverFlocks, and
// TestAdmitWedgedDaemonBlocksUntilContextCancel below.

func TestDaemonAdmitFullFrameWinsWithoutFlock(t *testing.T) {
	data, err := json.Marshal(runnerAdmitGrant{State: "waited", WaitedMS: 9, Reserve: 40, Basis: "pinned:client"})
	if err != nil {
		t.Fatal(err)
	}
	var encoded bytes.Buffer
	if err := writeRunnerAdmitFrame(&encoded, runnerAdmitResponseFrame{OK: true, Code: "OK", Data: data}); err != nil {
		t.Fatal(err)
	}
	conn := &deadlineFrameConn{reader: bytes.NewReader(encoded.Bytes())}
	path := currentSliceForTest(t)
	runner := &Runner{
		memorySlice: path, memoryReserve: 40, admissionMaxWait: time.Millisecond,
		pollInterval: time.Millisecond, clock: newInstantClock(),
		admitDialFn: func(context.Context, string) (net.Conn, error) { return conn, nil },
	}
	// S13: there is no flock fallback to probe — "never flocks" is now structural.
	// A full validated grant wins and its connection becomes the lease.
	result, err := runner.admit(context.Background(), Request{})
	if err != nil || result.state != "waited" || result.waitedMS != 9 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if conn.closed.Load() {
		t.Fatal("winning grant connection closed before launch release")
	}
	result.releaseAdmission()
	if !conn.closed.Load() {
		t.Fatal("winning grant connection was not released")
	}
}

func TestAdmitTransportFailureReconnectsAndNeverFlocks(t *testing.T) {
	// S13: a TRANSPORT failure (dial refused/ENOENT, or the daemon EOF'd mid-exchange)
	// RECONNECTS at 2/sec until the daemon answers — it NEVER falls open to the flock
	// fallback (the AIRA-222 class this slice closes). Here two dials fail (the daemon is
	// restarting) and the third is answered with a grant.
	path := currentSliceForTest(t)
	var dials atomic.Int64
	dial := func(context.Context, string) (net.Conn, error) {
		if dials.Add(1) <= 2 {
			return nil, os.ErrNotExist
		}
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var request runnerAdmitRequestFrame
			if readRunnerAdmitFrame(server, &request) != nil {
				return
			}
			data, _ := json.Marshal(runnerAdmitGrant{State: "waited", WaitedMS: 3, Reserve: 40, Basis: "pinned:client"})
			_ = writeRunnerAdmitFrame(server, runnerAdmitResponseFrame{OK: true, Code: "OK", Data: data})
			var one [1]byte
			_, _ = server.Read(one[:]) // hold the lease until the client closes
		}()
		return client, nil
	}
	runner := &Runner{
		memorySlice: path, memoryReserve: 40, admissionMaxWait: time.Second,
		pollInterval: time.Millisecond, clock: newInstantClock(), admitDialFn: dial,
	}
	result, err := runner.admit(context.Background(), Request{})
	if err != nil || result.state != "waited" {
		t.Fatalf("result=%+v err=%v (want a reconnect grant)", result, err)
	}
	if dials.Load() != 3 {
		t.Fatalf("dials=%d, want 3 (two transport failures, then a grant)", dials.Load())
	}
	result.releaseAdmission()
}

func TestAdmitWellFormedRefusalIsTerminalNeverFlocks(t *testing.T) {
	// S13: a WELL-FORMED refusal frame — a fail-closed E_DAEMON_UNAVAILABLE, a
	// transiently-overloaded E_DAEMON_BUSY, or a version-skew E_DAEMON_PROTOCOL — is a
	// genuine daemon "no", not a transport failure. The client refuses to launch
	// (terminal error) rather than reconnecting on it or falling open to the flock
	// fallback. This is exactly the ungoverned-launch class the removed fallback caused.
	for _, code := range []string{"E_DAEMON_BUSY", "E_DAEMON_PROTOCOL", "E_DAEMON_UNAVAILABLE"} {
		t.Run(code, func(t *testing.T) {
			path := currentSliceForTest(t)
			dial := func(context.Context, string) (net.Conn, error) {
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					var request runnerAdmitRequestFrame
					_ = readRunnerAdmitFrame(server, &request)
					_ = writeRunnerAdmitFrame(server, runnerAdmitResponseFrame{Code: code, Error: "refused"})
				}()
				return client, nil
			}
			runner := &Runner{
				memorySlice: path, memoryReserve: 40, admissionMaxWait: time.Second,
				pollInterval: time.Millisecond, clock: newInstantClock(), admitDialFn: dial,
			}
			result, err := runner.admit(context.Background(), Request{})
			if err == nil {
				t.Fatalf("result=%+v err=nil; a well-formed %s refusal must be a terminal error, never a launch", result, code)
			}
		})
	}
}

func TestAdmitWedgedDaemonBlocksUntilContextCancel(t *testing.T) {
	// S13: a wedged daemon (dial succeeds, no reply) has NO client transport deadline —
	// the client blocks until the caller cancels (design §6: close the connection to
	// cancel). It never self-times-out into the flock fallback.
	path := currentSliceForTest(t)
	dial := func(context.Context, string) (net.Conn, error) {
		client, server := net.Pipe()
		t.Cleanup(func() { _ = server.Close() })
		go func() {
			var request runnerAdmitRequestFrame
			_ = readRunnerAdmitFrame(server, &request) // read the request, then never reply
			var one [1]byte
			_, _ = server.Read(one[:])
		}()
		return client, nil
	}
	runner := &Runner{
		memorySlice: path, memoryReserve: 40, admissionMaxWait: time.Second,
		pollInterval: time.Millisecond, clock: systemClock{}, admitDialFn: dial,
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	_, err := runner.admit(ctx, Request{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled (the client blocks on a wedged daemon until cancelled)", err)
	}
}

// verifies: AIRA-335 -- the daemon-wait line names the socket it dials, so a
// wait on a socket no daemon serves diagnoses itself.
func TestWarnDaemonWaitNamesTheSocket(t *testing.T) {
	var buffer bytes.Buffer
	runner := &Runner{diagnostics: &buffer, admitSocketPath: "/run/user/1000/aira/0123abcd/daemon.sock"}
	runner.warnDaemonWait(30*time.Second, nil)
	if !strings.Contains(buffer.String(), "reachable at /run/user/1000/aira/0123abcd/daemon.sock (waited 30s)") {
		t.Fatalf("wait line %q does not name the socket", buffer.String())
	}
}

// verifies: RANT-185, RANT-186 -- warnDaemonWait includes the underlying
// transport error (ENOENT / ECONNREFUSED / dial timeout / EOF) so operators
// immediately see why the daemon is unreachable.
func TestWarnDaemonWaitIncludesTransportError(t *testing.T) {
	socket := "/run/user/1000/aira/0123abcd/daemon.sock"
	for _, tc := range []struct {
		name  string
		cause error
		want  string
	}{
		{name: "enoent", cause: os.ErrNotExist, want: os.ErrNotExist.Error()},
		{name: "econnrefused", cause: errors.New("connect: connection refused"), want: "connection refused"},
		{name: "dial timeout", cause: errors.New("dial timeout: context deadline exceeded"), want: "dial timeout: context deadline exceeded"},
		{name: "eof", cause: errors.New("read: EOF"), want: "read: EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buffer bytes.Buffer
			runner := &Runner{diagnostics: &buffer, admitSocketPath: socket}
			runner.warnDaemonWait(15*time.Second, tc.cause)
			got := buffer.String()
			if !strings.Contains(got, "reachable at "+socket+" (waited 15s)") {
				t.Fatalf("wait line %q lost socket/duration header", got)
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("wait line %q missing cause %q", got, tc.want)
			}
		})
	}

	t.Run("end-to-end admitThroughDaemon surfaces dial error", func(t *testing.T) {
		var buffer bytes.Buffer
		ctx, cancel := context.WithCancel(context.Background())
		var attempts atomic.Int32
		dial := func(context.Context, string) (net.Conn, error) {
			if attempts.Add(1) >= 2 {
				cancel()
			}
			return nil, errors.New("dial unix " + socket + ": connect: connection refused")
		}
		runner := &Runner{
			diagnostics:     &buffer,
			admitSocketPath: socket,
			clock:           systemClock{},
			admitDialFn:     dial,
		}
		_, _, err := runner.admitThroughDaemon(ctx, Request{}, DefaultConfineMemoryReserve)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want context.Canceled", err)
		}
		if !strings.Contains(buffer.String(), "connection refused") {
			t.Fatalf("diagnostics %q missing underlying dial error", buffer.String())
		}
	})

	t.Run("end-to-end admitThroughDaemon surfaces mid-wait EOF", func(t *testing.T) {
		var buffer bytes.Buffer
		ctx, cancel := context.WithCancel(context.Background())
		var attempts atomic.Int32
		dial := func(context.Context, string) (net.Conn, error) {
			if attempts.Add(1) >= 2 {
				cancel()
			}
			client, server := net.Pipe()
			go func() {
				// Read the full request frame and close immediately to trigger EOF on read.
				var req map[string]any
				_ = readRunnerAdmitFrame(server, &req)
				_ = server.Close()
			}()
			return client, nil
		}
		runner := &Runner{
			diagnostics:     &buffer,
			admitSocketPath: socket,
			clock:           systemClock{},
			admitDialFn:     dial,
		}
		_, _, err := runner.admitThroughDaemon(ctx, Request{}, DefaultConfineMemoryReserve)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want context.Canceled", err)
		}
		if !strings.Contains(buffer.String(), "EOF") {
			t.Fatalf("diagnostics %q missing EOF cause", buffer.String())
		}
	})
}

// verifies: RANT-143 -- E_ADMIT_SATURATED with exclusive="draining" renders
// blocking_scopes so operators see which long-lived scopes held up the drain.
func TestAdmitExclusiveDrainingIncludesBlockingScopes(t *testing.T) {
	dial := func(blocking []string) func(context.Context, string) (net.Conn, error) {
		return func(context.Context, string) (net.Conn, error) {
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				var req map[string]any
				_ = readRunnerAdmitFrame(server, &req)
				payload, _ := json.Marshal(runnerAdmitRejection{
					Required:       DefaultConfineMemoryReserve,
					Ceiling:        8 << 30,
					Basis:          "reject:saturated",
					Exclusive:      "draining",
					BlockingScopes: blocking,
				})
				_ = writeRunnerAdmitFrame(server, runnerAdmitResponseFrame{
					OK:    false,
					Code:  "E_ADMIT_SATURATED",
					Data:  payload,
					Error: "saturated",
				})
			}()
			return client, nil
		}
	}

	t.Run("non-empty blocking scopes", func(t *testing.T) {
		r := &Runner{clock: systemClock{}, admitDialFn: dial([]string{"caddy-demo (102h)", "la-vite10 (48h)"})}
		_, _, err := r.admitThroughDaemon(context.Background(), Request{Exclusive: true}, DefaultConfineMemoryReserve)
		if err == nil {
			t.Fatal("expected refusal error")
		}
		want := " — blocking scopes: caddy-demo (102h), la-vite10 (48h)"
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err=%q missing %q", err.Error(), want)
		}
	})

	t.Run("empty blocking scopes omits suffix", func(t *testing.T) {
		r := &Runner{clock: systemClock{}, admitDialFn: dial(nil)}
		_, _, err := r.admitThroughDaemon(context.Background(), Request{Exclusive: true}, DefaultConfineMemoryReserve)
		if err == nil {
			t.Fatal("expected refusal error")
		}
		if strings.Contains(err.Error(), "blocking scopes") {
			t.Fatalf("err=%q unexpectedly mentions blocking scopes", err.Error())
		}
	})
}
