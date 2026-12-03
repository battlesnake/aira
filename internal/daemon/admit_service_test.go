package daemon

import (
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/runner"
	"aira/internal/testdeadline"
)

func TestValidateAdmitArgsServiceAndAllowServices(t *testing.T) {
	// allow_services=true without exclusive=true -> refused E_ADMIT_ARGUMENT_INVALID.
	_, err := validateAdmitArgs(map[string]any{
		"slice":          "aira.slice",
		"reserve":        int64(1 << 30),
		"allow_services": true,
	}, admitWaitCeilingMs)
	if err == nil || admitErrorCode(err) != CodeAdmitArgumentInvalid || !strings.Contains(err.Error(), "E_ADMIT_ARGUMENT_INVALID") {
		t.Fatalf("allow_services without exclusive: err=%v code=%q", err, admitErrorCode(err))
	}

	// service=true with exclusive=true -> refused E_ADMIT_ARGUMENT_INVALID.
	_, err = validateAdmitArgs(map[string]any{
		"slice":     "aira.slice",
		"reserve":   int64(1 << 30),
		"service":   true,
		"exclusive": true,
		"scope_id":  "CONFINE-svc-1-a",
		"name":      "svc",
		"owner":     runner.ConfineUnknownOwner,
	}, admitWaitCeilingMs)
	if err == nil || admitErrorCode(err) != CodeAdmitArgumentInvalid {
		t.Fatalf("service with exclusive: err=%v code=%q", err, admitErrorCode(err))
	}

	// service=true without pinned (daemon-estimated) -> accepted, forces cpu=0 and discountable=true.
	req, err := validateAdmitArgs(map[string]any{
		"slice":    "aira.slice",
		"reserve":  int64(1 << 30),
		"cpu":      int64(2),
		"pinned":   false,
		"service":  true,
		"scope_id": "CONFINE-svc-1-a",
		"name":     "svc",
		"owner":    runner.ConfineUnknownOwner,
	}, admitWaitCeilingMs)
	if err != nil {
		t.Fatalf("service without pinned failed: %v", err)
	}
	if !req.service || !req.discountable || req.cpu != 0 {
		t.Fatalf("service req=%+v, want service=true discountable=true cpu=0", req)
	}

	// service=true with explicit cpu_pinned=true preserves cpu.
	reqPinnedCPU, err := validateAdmitArgs(map[string]any{
		"slice":      "aira.slice",
		"reserve":    int64(1 << 30),
		"cpu":        int64(4),
		"cpu_pinned": true,
		"service":    true,
		"scope_id":   "CONFINE-svc-2-a",
		"name":       "svc",
		"owner":      runner.ConfineUnknownOwner,
	}, admitWaitCeilingMs)
	if err != nil {
		t.Fatalf("service with cpu_pinned failed: %v", err)
	}
	if reqPinnedCPU.cpu != 4 {
		t.Fatalf("service with cpu_pinned=true got cpu=%d, want 4", reqPinnedCPU.cpu)
	}

	// exclusive=true + allow_services=true -> accepted.
	reqExcl, err := validateAdmitArgs(map[string]any{
		"slice":          "aira.slice",
		"reserve":        int64(1 << 30),
		"exclusive":      true,
		"allow_services": true,
		"scope_id":       "CONFINE-bench-3-a",
		"name":           "bench",
		"owner":          runner.ConfineUnknownOwner,
	}, admitWaitCeilingMs)
	if err != nil || !reqExcl.exclusive || !reqExcl.allowServices {
		t.Fatalf("exclusive+allow_services: req=%+v err=%v", reqExcl, err)
	}
}

func TestServiceAdmitConnectionForcesZeroCPUAndDiscountableAndSnapshot(t *testing.T) {
	const gi = int64(1) << 30
	now := time.Unix(400000, 0)
	current := int64(0)
	server := pinServer(t, pinChargeEnforce, 64*gi, &current, &now)
	server.SetRestartFreezeForTest(0)
	server.admitPollInterval = 5 * time.Millisecond

	// Test admitConnection refusal when allow_services=true without exclusive=true.
	sConn, cConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer sConn.Close()
		server.admitConnection(sConn, map[string]any{
			"slice":          "aira.slice",
			"reserve":        gi,
			"allow_services": true,
		})
	}()
	var errFrame ResponseFrame
	if err := readFrame(cConn, &errFrame); err != nil {
		t.Fatal(err)
	}
	_ = cConn.Close()
	<-done
	if errFrame.OK || errFrame.Code != CodeAdmitArgumentInvalid {
		t.Fatalf("allow_services without exclusive frame=%+v, want %s", errFrame, CodeAdmitArgumentInvalid)
	}

	// Grant a service scope with pinned=true, reserve=10GiB, no cpu_pinned -> cpu=0, charge=8GiB.
	data, queue := pinGrantFrame(t, server, map[string]any{
		"slice":    "aira.slice",
		"reserve":  10 * gi,
		"pinned":   true,
		"service":  true,
		"scope_id": "CONFINE-devsrv-501-a",
		"name":     "devsrv",
		"owner":    runner.ConfineUnknownOwner,
	})
	var grant AdmitResponse
	if err := json.Unmarshal(data, &grant); err != nil {
		t.Fatal(err)
	}
	if grant.Cpu != 0 {
		t.Fatalf("service grant.Cpu = %d, want 0", grant.Cpu)
	}
	if grant.Reserve != 10*gi || grant.Charge != 8*gi {
		t.Fatalf("service grant reserve=%d charge=%d, want 10GiB / 8GiB", grant.Reserve, grant.Charge)
	}
	queue.mu.Lock()
	if queue.cpuOutstanding != 0 {
		t.Fatalf("queue.cpuOutstanding = %d, want 0", queue.cpuOutstanding)
	}
	queue.mu.Unlock()

	snap := server.admitSliceSnapshotFor("/slice", "", nil)
	if !snap.scopeService["CONFINE-devsrv-501-a"] {
		t.Fatalf("snapshot.scopeService = %v, want CONFINE-devsrv-501-a true", snap.scopeService)
	}
}

func TestExclusiveAllowServicesAndServiceDrainTimeoutDiagnostics(t *testing.T) {
	const gi = int64(1) << 30
	t.Run("exclusive without allow_services waits for service and names it on timeout", func(t *testing.T) {
		now := time.Unix(500000, 0)
		var max atomic.Int64
		max.Store(32 * gi)
		server := admitTestServer(&max)
		server.admitNow = func() time.Time { return now }
		server.admitManualEvaluation = true
		server.admitPollInterval = 5 * time.Millisecond

		svc := heldLease(1, 2*gi)
		svc.scopeID = "CONFINE-caddy-1001-a"
		svc.name = "caddy"
		svc.service = true
		svc.grantedAt = now.Add(-12 * time.Minute)
		queue := queueOf(server, svc)
		registerAdmitQueue(server, queue)

		fire := make(chan time.Time, 1)
		server.admitAfter = func(time.Duration) <-chan time.Time { return fire }

		sConn, cConn := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer sConn.Close()
			server.admitConnection(sConn, map[string]any{
				"slice":     "aira.slice",
				"reserve":   2 * gi,
				"pinned":    true,
				"exclusive": true,
				"scope_id":  "CONFINE-bench-1002-a",
				"name":      "bench",
				"owner":     runner.ConfineUnknownOwner,
			})
		}()
		t.Cleanup(func() {
			_ = cConn.Close()
			select {
			case <-done:
			case <-testdeadline.After(5 * time.Second):
			}
		})

		// Wait until exclusive waiter is enqueued.
		deadline := time.Now().Add(testdeadline.Wait(5 * time.Second))
		for time.Now().Before(deadline) {
			queue.mu.Lock()
			n := len(queue.waiters)
			queue.mu.Unlock()
			if n >= 2 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		server.evaluateAdmitQueue(queue)
		queue.mu.Lock()
		if queue.waiters[1].state != admitQueued {
			t.Fatalf("exclusive without allow_services was granted beside service scope")
		}
		queue.mu.Unlock()

		fire <- now.Add(5 * time.Minute)

		var frame ResponseFrame
		if err := readFrame(cConn, &frame); err != nil {
			t.Fatal(err)
		}
		var rej admitRejection
		if err := json.Unmarshal(frame.Data, &rej); err != nil {
			t.Fatal(err)
		}
		if len(rej.BlockingScopes) != 1 || rej.BlockingScopes[0] != "caddy (12m, service)" {
			t.Fatalf("BlockingScopes = %v, want [caddy (12m, service)]", rej.BlockingScopes)
		}
		if !strings.Contains(frame.Error, "caddy (12m, service)") {
			t.Fatalf("frame.Error = %q, want blocking service scope name and age", frame.Error)
		}
	})

	t.Run("exclusive with allow_services grants beside services, records count, and blocks new services while held", func(t *testing.T) {
		now := time.Unix(600000, 0)
		var max atomic.Int64
		max.Store(32 * gi)
		server := admitTestServer(&max)
		server.admitNow = func() time.Time { return now }
		server.SetRestartFreezeForTest(0)
		server.admitManualEvaluation = true
		server.admitPollInterval = 5 * time.Millisecond

		svc1 := heldLease(1, 2*gi)
		svc1.scopeID = "CONFINE-svc1-2001-a"
		svc1.service = true
		svc2 := heldLease(2, 2*gi)
		svc2.scopeID = "CONFINE-svc2-2002-a"
		svc2.service = true
		nonSvc := heldLease(3, 2*gi)
		nonSvc.scopeID = "CONFINE-batch-2003-a"
		nonSvc.service = false
		queue := queueOf(server, svc1, svc2, nonSvc)
		registerAdmitQueue(server, queue)

		sConn, cConn := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer sConn.Close()
			server.admitConnection(sConn, map[string]any{
				"slice":          "aira.slice",
				"reserve":        4 * gi,
				"pinned":         true,
				"exclusive":      true,
				"allow_services": true,
				"scope_id":       "CONFINE-bench-2004-a",
				"name":           "bench",
				"owner":          runner.ConfineUnknownOwner,
			})
		}()
		t.Cleanup(func() {
			_ = cConn.Close()
			select {
			case <-done:
			case <-testdeadline.After(5 * time.Second):
			}
		})

		// Wait for enqueue, verify non-service scope blocks drain initially.
		deadline := time.Now().Add(testdeadline.Wait(5 * time.Second))
		for time.Now().Before(deadline) {
			queue.mu.Lock()
			n := len(queue.waiters)
			queue.mu.Unlock()
			if n >= 4 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		server.evaluateAdmitQueue(queue)
		queue.mu.Lock()
		if len(queue.waiters) != 4 || queue.waiters[3].state != admitQueued {
			t.Fatalf("expected exclusive waiter still draining while non-service scope lives")
		}
		// Release only the non-service scope; both service scopes remain alive!
		releaseAdmitWaiterLocked(queue, nonSvc)
		queue.mu.Unlock()
		server.evaluateAdmitQueue(queue)

		var frame ResponseFrame
		if err := readFrame(cConn, &frame); err != nil {
			t.Fatal(err)
		}
		if !frame.OK {
			t.Fatalf("grant failed: %+v", frame)
		}
		var grant AdmitResponse
		if err := json.Unmarshal(frame.Data, &grant); err != nil {
			t.Fatal(err)
		}
		if grant.ExclusiveExcludedServices != 2 {
			t.Fatalf("ExclusiveExcludedServices = %d, want 2", grant.ExclusiveExcludedServices)
		}

		// While exclusive+allow_services holds the slice, a NEW service job must still be blocked by the hold.
		queue.mu.Lock()
		gate := exclusiveGateLocked(queue)
		newSvc := queuedWaiter(99, 1*gi, now)
		newSvc.scopeID = "CONFINE-newsvc-2099-a"
		newSvc.service = true
		blocked := gate.blocks(queue, newSvc)
		queue.mu.Unlock()
		if !blocked {
			t.Fatal("new service waiter was NOT blocked while exclusive holder held the slice")
		}
	})

	t.Run("blockingScopesSummaryLocked appends service blockers past top 5 and omits them when allowServices=true", func(t *testing.T) {
		now := time.Unix(700000, 0)
		server := admitTestServer(nil)
		var waiters []*admitWaiter
		for i := 1; i <= 6; i++ {
			w := heldLease(int64(i), 1*gi)
			w.scopeID = fmt.Sprintf("CONFINE-old%d-%d-a", i, 3000+i)
			w.name = fmt.Sprintf("old%d", i)
			w.grantedAt = now.Add(-time.Duration(100-i) * time.Minute)
			waiters = append(waiters, w)
		}
		svc := heldLease(7, 1*gi)
		svc.scopeID = "CONFINE-youngsvc-3007-a"
		svc.name = "youngsvc"
		svc.service = true
		svc.grantedAt = now.Add(-5 * time.Minute)
		waiters = append(waiters, svc)
		queue := queueOf(server, waiters...)

		queue.mu.Lock()
		allBlockers := blockingScopesSummaryLocked(queue, now, false)
		nonSvcBlockers := blockingScopesSummaryLocked(queue, now, true)
		queue.mu.Unlock()

		joined := strings.Join(allBlockers, ", ")
		if !strings.Contains(joined, "youngsvc (5m, service)") {
			t.Fatalf("allBlockers=%v, expected youngsvc (5m, service) even when >5 older non-service scopes exist", allBlockers)
		}
		if strings.Contains(strings.Join(nonSvcBlockers, ", "), "youngsvc") {
			t.Fatalf("nonSvcBlockers=%v, expected service scope excluded when allowServices=true", nonSvcBlockers)
		}
	})
}
