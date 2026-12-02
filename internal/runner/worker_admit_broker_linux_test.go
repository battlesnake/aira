//go:build linux

package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/redeclare"
)

func readBrokerLine(t *testing.T, lines <-chan string) map[string]any {
	t.Helper()
	select {
	case line, ok := <-lines:
		if !ok {
			t.Fatal("broker stdout closed unexpectedly")
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(line), &out); err != nil {
			t.Fatalf("invalid broker json %q: %v", line, err)
		}
		return out
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for broker stdout line")
		return nil
	}
}

func startTestBroker(t *testing.T, cfg WorkerAdmitBrokerConfig) (*io.PipeWriter, <-chan string, <-chan error) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	lines := make(chan string, 32)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	done := make(chan error, 1)
	go func() {
		err := RunWorkerAdmitBroker(context.Background(), cfg, inR, outW)
		_ = outW.Close()
		done <- err
	}()
	ready := readBrokerLine(t, lines)
	if ready["op"] != "ready" || ready["version"] != float64(1) {
		t.Fatalf("unexpected startup banner: %#v", ready)
	}
	return inW, lines, done
}

func sendBrokerJSON(t *testing.T, w io.Writer, req map[string]any) {
	t.Helper()
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(append(data, '\n')); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerAdmitBrokerProbeClaimReleaseCancelAndEOF(t *testing.T) {
	dir, err := os.MkdirTemp("", "wbroker")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "daemon.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	var (
		mu             sync.Mutex
		workerSeq      int
		activeConns    = map[string]chan struct{}{}
		blockSignature = "block-me"
		blockStarted   = make(chan struct{}, 4)
		zeroSnapshot   atomic.Bool
	)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var req runnerAdmitRequestFrame
				if err := readRunnerAdmitFrame(c, &req); err != nil {
					return
				}
				if _, isProbe := req.Request.Args["max_wait_ms"]; isProbe {
					availBytes := int64(2 << 30)
					availCPU := int64(4)
					if zeroSnapshot.Load() {
						availBytes, availCPU = 0, 0
					}
					data, _ := json.Marshal(workerAdmitGrant{
						State: WorkerAdmitStateDenied, Class: WorkerAdmitClassContended,
						Reason: WorkerAdmitReasonSnapshot, AvailableBytes: availBytes, AvailableCPU: availCPU,
					})
					_ = writeRunnerAdmitFrame(c, runnerAdmitResponseFrame{OK: true, Code: "OK", Data: data})
					return
				}
				if sig, _ := req.Request.Args["signature"].(string); sig == blockSignature {
					blockStarted <- struct{}{}
					var one [1]byte
					_, _ = c.Read(one[:])
					return
				}
				mu.Lock()
				workerSeq++
				wid := "w-" + string(rune('0'+workerSeq))
				closedCh := make(chan struct{})
				activeConns[wid] = closedCh
				mu.Unlock()

				parentID, _ := req.Request.Args["parent_scope_id"].(string)
				data, _ := json.Marshal(workerAdmitGrant{
					State: WorkerAdmitStateGranted, Class: WorkerAdmitClassGranted,
					WorkerID:      wid,
					ScopePath:     "/sys/fs/cgroup/aira.slice/.aira-" + wid,
					MemoryMax:     256 << 20,
					Containment:   WorkerAdmitContainmentEnforced,
					SwapCap:       WorkerAdmitSwapCapEnforced,
					ParentScopeID: parentID,
				})
				if err := writeRunnerAdmitFrame(c, runnerAdmitResponseFrame{OK: true, Code: "OK", Data: data}); err != nil {
					return
				}
				var one [1]byte
				_, _ = c.Read(one[:])
				close(closedCh)
			}(conn)
		}
	}()

	inW, lines, done := startTestBroker(t, WorkerAdmitBrokerConfig{
		SocketPath:    socket,
		JobID:         "1234",
		OuterScope:    "/sys/fs/cgroup/aira.slice/.aira-parent",
		ParentScopeID: "CONFINE-job-1234-a",
	})

	// 1. Probe with non-zero and zero headroom (0 must be explicitly serialized).
	sendBrokerJSON(t, inW, map[string]any{"id": "p1", "op": "probe"})
	p1 := readBrokerLine(t, lines)
	if p1["id"] != "p1" || p1["reason"] != WorkerAdmitReasonSnapshot || p1["available_bytes"] != float64(2<<30) || p1["available_cpu"] != float64(4) {
		t.Fatalf("unexpected probe p1: %#v", p1)
	}
	zeroSnapshot.Store(true)
	sendBrokerJSON(t, inW, map[string]any{"id": "p2", "op": "probe"})
	p2 := readBrokerLine(t, lines)
	if _, hasBytes := p2["available_bytes"]; !hasBytes || p2["available_bytes"] != float64(0) {
		t.Fatalf("zero snapshot must explicitly include available_bytes=0: %#v", p2)
	}
	if _, hasCPU := p2["available_cpu"]; !hasCPU || p2["available_cpu"] != float64(0) {
		t.Fatalf("zero snapshot must explicitly include available_cpu=0: %#v", p2)
	}

	// 2. Claim two concurrent workers and verify both leases stay open.
	sendBrokerJSON(t, inW, map[string]any{"id": "c1", "op": "claim", "estimated_bytes": 256 << 20, "estimated_cpu": 2})
	sendBrokerJSON(t, inW, map[string]any{"id": "c2", "op": "claim", "estimated_bytes": 256 << 20})
	grants := map[string]map[string]any{}
	for range 2 {
		msg := readBrokerLine(t, lines)
		id, _ := msg["id"].(string)
		grants[id] = msg
	}
	for _, id := range []string{"c1", "c2"} {
		g := grants[id]
		if g["state"] != WorkerAdmitStateGranted || g["class"] != WorkerAdmitClassGranted || g["lease_id"] != id {
			t.Fatalf("unexpected grant %s: %#v", id, g)
		}
		if g["containment"] != WorkerAdmitContainmentEnforced || g["swap_cap"] != WorkerAdmitSwapCapEnforced || g["parent_scope_id"] != "CONFINE-job-1234-a" {
			t.Fatalf("missing grant coordinates %s: %#v", id, g)
		}
	}

	// 3. Release c1 and confirm ONLY c1's daemon lease socket closes.
	w1, _ := grants["c1"]["worker_id"].(string)
	w2, _ := grants["c2"]["worker_id"].(string)
	mu.Lock()
	ch1, ch2 := activeConns[w1], activeConns[w2]
	mu.Unlock()

	sendBrokerJSON(t, inW, map[string]any{"id": "r1", "op": "release", "lease_id": "c1"})
	r1 := readBrokerLine(t, lines)
	if r1["op"] != "release" || r1["ok"] != true || r1["released"] != true {
		t.Fatalf("unexpected release reply: %#v", r1)
	}
	select {
	case <-ch1:
	case <-time.After(2 * time.Second):
		t.Fatal("c1 daemon lease connection was not closed on release")
	}
	select {
	case <-ch2:
		t.Fatal("c2 daemon lease connection closed prematurely")
	default:
	}

	// 4. Blocking claim with max_wait_ms expires cleanly with response-timeout.
	sendBrokerJSON(t, inW, map[string]any{"id": "t1", "op": "claim", "estimated_bytes": 256 << 20, "max_wait_ms": 40, "signature": blockSignature})
	<-blockStarted
	t1 := readBrokerLine(t, lines)
	if t1["id"] != "t1" || t1["state"] != WorkerAdmitStateTimeout || t1["class"] != WorkerAdmitClassContended || t1["reason"] != WorkerAdmitReasonResponseTimeout {
		t.Fatalf("unexpected timeout reply: %#v", t1)
	}

	// 5. Blocking claim cancelled explicitly via cancel op.
	sendBrokerJSON(t, inW, map[string]any{"id": "x1", "op": "claim", "estimated_bytes": 256 << 20, "signature": blockSignature})
	<-blockStarted
	sendBrokerJSON(t, inW, map[string]any{"id": "can1", "op": "cancel", "target_id": "x1"})
	seen := map[string]map[string]any{}
	for range 2 {
		msg := readBrokerLine(t, lines)
		seen[msg["id"].(string)] = msg
	}
	if seen["can1"]["cancelled"] != true {
		t.Fatalf("unexpected cancel reply: %#v", seen["can1"])
	}
	if seen["x1"]["state"] != WorkerAdmitStateDenied || seen["x1"]["class"] != WorkerAdmitClassContended || seen["x1"]["reason"] != "cancelled" {
		t.Fatalf("unexpected cancelled claim reply: %#v", seen["x1"])
	}

	// 6. Malformed JSON and invalid args keep broker alive.
	if _, err := inW.Write([]byte("{not json\n")); err != nil {
		t.Fatal(err)
	}
	bad := readBrokerLine(t, lines)
	if bad["state"] != WorkerAdmitStateArgumentInvalid || bad["class"] != WorkerAdmitClassRequestInvalid {
		t.Fatalf("unexpected invalid json reply: %#v", bad)
	}

	// 7. Stdin EOF immediately releases remaining lease c2 and exits cleanly.
	_ = inW.Close()
	select {
	case <-ch2:
	case <-time.After(2 * time.Second):
		t.Fatal("c2 daemon lease connection was not released on stdin EOF")
	}
	if err := <-done; err != nil {
		t.Fatalf("broker exited with error on EOF: %v", err)
	}
}

func TestWorkerAdmitBrokerARDRReconnectAndShutdown(t *testing.T) {
	dir, err := os.MkdirTemp("", "wbroker-ardr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "daemon.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	redeclared := make(chan redeclare.Record, 1)
	redeclareClosed := make(chan struct{})
	var connNum atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			n := connNum.Add(1)
			go func(c net.Conn, idx int32) {
				defer c.Close()
				if idx == 1 {
					var req runnerAdmitRequestFrame
					if err := readRunnerAdmitFrame(c, &req); err != nil {
						return
					}
					data, _ := json.Marshal(workerAdmitGrant{
						State: WorkerAdmitStateGranted, Class: WorkerAdmitClassGranted,
						WorkerID:      "w-ardr",
						ScopePath:     "/sys/fs/cgroup/aira.slice/.aira-worker-ardr-1",
						MemoryMax:     128 << 20,
						Containment:   WorkerAdmitContainmentEnforced,
						SwapCap:       WorkerAdmitSwapCapEnforced,
						ParentScopeID: "CONFINE-job-99-a",
					})
					_ = writeRunnerAdmitFrame(c, runnerAdmitResponseFrame{OK: true, Code: "OK", Data: data})
					// Simulate daemon restart by closing the initial grant connection immediately.
					return
				}
				rec, err := redeclare.DecodeFrame(c)
				if err != nil {
					return
				}
				_, _ = c.Write([]byte{redeclare.AckByte})
				redeclared <- rec
				var one [1]byte
				_, _ = c.Read(one[:])
				close(redeclareClosed)
			}(conn, n)
		}
	}()

	inW, lines, done := startTestBroker(t, WorkerAdmitBrokerConfig{SocketPath: socket})
	sendBrokerJSON(t, inW, map[string]any{
		"id":              "c-ardr",
		"op":              "claim",
		"job_id":          "99",
		"outer_scope":     "/sys/fs/cgroup/aira.slice/.aira-parent",
		"parent_scope_id": "CONFINE-job-99-a",
		"estimated_bytes": 128 << 20,
		"estimated_cpu":   3,
	})
	grant := readBrokerLine(t, lines)
	if grant["state"] != WorkerAdmitStateGranted {
		t.Fatalf("unexpected grant: %#v", grant)
	}

	select {
	case rec := <-redeclared:
		if rec.ScopeID != "worker-ardr-1" || rec.RAMBytes != 128<<20 || rec.CPUCores != 3 || rec.ParentScopeID != "CONFINE-job-99-a" {
			t.Fatalf("unexpected ARDR redeclare record: %+v", rec)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("broker leaseKeeper did not reconnect and re-declare after simulated daemon restart")
	}

	// Shutdown closes the re-anchored ARDR connection and exits cleanly.
	sendBrokerJSON(t, inW, map[string]any{"id": "bye", "op": "shutdown"})
	bye := readBrokerLine(t, lines)
	if bye["op"] != "shutdown" || bye["ok"] != true {
		t.Fatalf("unexpected shutdown reply: %#v", bye)
	}
	select {
	case <-redeclareClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("re-anchored ARDR lease connection was not closed on shutdown")
	}
	if err := <-done; err != nil {
		t.Fatalf("broker exited with error on shutdown: %v", err)
	}
}

func TestWorkerAdmitBrokerContextCancelExitsWithOpenStdin(t *testing.T) {
	inR, inW := io.Pipe()
	defer inW.Close()
	defer inR.Close()
	outR, outW := io.Pipe()
	defer outR.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		err := RunWorkerAdmitBroker(ctx, WorkerAdmitBrokerConfig{}, inR, outW)
		_ = outW.Close()
		done <- err
	}()
	sc := bufio.NewScanner(outR)
	if !sc.Scan() {
		t.Fatalf("failed reading ready banner: %v", sc.Err())
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("broker returned err=%v on ctx cancel", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("broker remained blocked on open stdin after ctx cancel")
	}
	if sc.Scan() {
		t.Fatalf("expected closed stdout after ctx cancel, got %q", sc.Text())
	}
}
