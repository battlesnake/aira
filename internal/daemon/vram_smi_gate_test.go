package daemon

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type smiGateClock struct{ ns atomic.Int64 }

func (c *smiGateClock) now() time.Time          { return time.Unix(0, c.ns.Load()) }
func (c *smiGateClock) advance(d time.Duration) { c.ns.Add(int64(d)) }

// newSmiGateServer has no sysmon file until the test writes one.
func newSmiGateServer(t *testing.T) (*Server, *smiGateClock, string) {
	t.Helper()
	clock := &smiGateClock{}
	clock.ns.Store(time.Unix(1_700_000_000, 0).UnixNano())
	path := filepath.Join(t.TempDir(), "metrics.json")
	s := &Server{vramSysmonPaths: []string{path}}
	s.admitNow = clock.now
	return s, clock, path
}

// verifies: AIRA-406 — within 5 minutes of a sysmon reading nvidia-smi is not
// launched, even when sysmon then reports an error or its file goes. The reading
// admits work only as long as before these rules (6 seconds).
func TestSysmonReadingWithinFiveMinutesSuppressesNvidiaSmi(t *testing.T) {
	G := uint64(vramTestGiB)
	for _, tc := range []struct {
		name string
		then func(t *testing.T, path string, now time.Time)
	}{
		{"file goes stale", func(*testing.T, string, time.Time) {}},
		{"file removed", func(t *testing.T, path string, _ time.Time) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}},
		{"sysmon reports an error", func(t *testing.T, path string, now time.Time) {
			writeSysmonJSON(t, filepath.Dir(path), "metrics.json", makeSysmonPayload(1, now, now, "nvml failed", nil))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clock, path := newSmiGateServer(t)
			launches := 0
			s.vramNvidiaSmiReader = func() (int64, int64, bool) { launches++; return int64(16 * G), int64(7 * G), true }
			start := clock.now()
			writeSysmonJSON(t, filepath.Dir(path), "metrics.json", makeSysmonPayload(
				1, start, start, "", []sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 12 * G}}))
			clock.advance(6 * time.Second)
			s.vramSampleOnce()
			if snap := s.vramCurrent(); !snap.evaluated || snap.free != int64(12*G) {
				t.Fatalf("at 6s: snap=%+v, want the 12G sysmon reading", snap)
			}
			tc.then(t, path, start)
			for _, step := range []time.Duration{time.Millisecond, 5*time.Minute - 6*time.Second - time.Millisecond} {
				clock.advance(step)
				s.vramSampleOnce()
				if launches != 0 || s.vramCurrent().evaluated {
					t.Fatalf("at %v: launches=%d evaluated=%v, want no launch and no admission on an old reading",
						clock.now().Sub(start), launches, s.vramCurrent().evaluated)
				}
			}
			clock.advance(time.Millisecond)
			s.vramSampleOnce()
			if snap := s.vramCurrent(); launches != 1 || !snap.evaluated || snap.free != int64(7*G) {
				t.Fatalf("past 5m: launches=%d snap=%+v, want 1 and the 7G nvidia-smi reading", launches, snap)
			}
		})
	}
}

// verifies: AIRA-406 — a file that is already old at the first read also suppresses.
func TestOldSysmonFileSuppressesOnFirstRead(t *testing.T) {
	G := uint64(vramTestGiB)
	s, clock, path := newSmiGateServer(t)
	s.vramNvidiaSmiReader = func() (int64, int64, bool) { t.Error("nvidia-smi launched"); return 0, 0, false }
	at := clock.now().Add(-4 * time.Minute)
	writeSysmonJSON(t, filepath.Dir(path), "metrics.json", makeSysmonPayload(
		1, at, at, "", []sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 12 * G}}))
	s.vramSampleOnce()
	if s.vramCurrent().evaluated {
		t.Fatal("a 4-minute-old reading admits work")
	}
	if s.vramSnap.Load() == nil {
		t.Fatal("no unevaluated snapshot was published")
	}
	at = clock.now().Add(-7 * time.Second)
	writeSysmonJSON(t, filepath.Dir(path), "metrics.json", makeSysmonPayload(
		1, at, at, "", []sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 12 * G}}))
	s.vramSampleOnce()
	if s.vramCurrent().evaluated {
		t.Fatal("a 7-second-old sysmon reading admits work; the bound is 6 seconds")
	}
}

// verifies: AIRA-406 — the backoff outlives the daemon: after a failure, and when the
// daemon dies during a launch. A good launch leaves nothing behind.
func TestNvidiaSmiBackoffSurvivesRestart(t *testing.T) {
	const G = vramTestGiB
	for _, tc := range []struct {
		name string
		mode string
		want int32 // launches by the next daemon a minute later
	}{{"failed", "fail", 0}, {"died during a launch", "hang", 0}, {"good", "good", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			first, clock, path := newSmiGateServer(t)
			first.vramSmiTimeout = time.Minute
			file := filepath.Join(filepath.Dir(path), "nvidia-smi-backoff")
			first.vramSmiGate.backoffPath = file
			started, release := make(chan struct{}), make(chan struct{})
			first.vramNvidiaSmiReader = func() (int64, int64, bool) {
				close(started)
				if tc.mode == "hang" {
					<-release
				}
				return 16 * G, 7 * G, tc.mode == "good"
			}
			finished := make(chan struct{})
			go func() { defer close(finished); first.vramSampleOnce() }()
			<-started
			if tc.mode != "hang" {
				<-finished
			}

			clock.advance(time.Minute)
			var launches atomic.Int32
			next := &Server{vramSysmonPaths: first.vramSysmonPaths}
			next.admitNow = clock.now
			next.vramSmiGate.backoffPath = file
			next.vramNvidiaSmiReader = func() (int64, int64, bool) { launches.Add(1); return 16 * G, 7 * G, true }
			next.vramSampleOnce()
			if got := launches.Load(); got != tc.want {
				t.Fatalf("launches = %d after the restart, want %d", got, tc.want)
			}
			clock.advance(10 * time.Minute)
			next.vramSampleOnce()
			if got := launches.Load(); got != tc.want+1 {
				t.Fatalf("launches = %d once the backoff ended, want %d", got, tc.want+1)
			}
			close(release)
			<-finished
		})
	}
	if s := NewServer(Paths{DBPath: "/x/state.db"}); s.vramSmiGate.backoffPath != "/x/nvidia-smi-backoff" {
		t.Fatalf("NewServer keeps the backoff at %q", s.vramSmiGate.backoffPath)
	}
}

// verifies: AIRA-406 — failed and slow launches block the next for 10 minutes; a
// quick success does not. A slow launch's reading is still used.
func TestNvidiaSmiBackoff(t *testing.T) {
	const G = vramTestGiB
	for _, tc := range []struct {
		name    string
		took    time.Duration
		ok      bool
		blocked bool
	}{
		{"quick success", 80 * time.Millisecond, true, false},
		{"at the slow limit", 2 * time.Second, true, false},
		{"slow success", 2*time.Second + time.Millisecond, true, true},
		{"failure", 10 * time.Millisecond, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clock, _ := newSmiGateServer(t)
			launches := 0
			s.vramNvidiaSmiReader = func() (int64, int64, bool) {
				launches++
				clock.advance(tc.took)
				return 16 * G, 7 * G, tc.ok
			}
			s.vramSampleOnce()
			if got := s.vramCurrent().evaluated; got != tc.ok {
				t.Fatalf("evaluated = %v after the launch, want %v", got, tc.ok)
			}
			clock.advance(10*time.Minute - time.Millisecond)
			s.vramSampleOnce()
			want := 2
			if tc.blocked {
				want = 1
			}
			if launches != want {
				t.Fatalf("launches = %d just inside 10m, want %d", launches, want)
			}
			if tc.blocked {
				if s.vramCurrent().evaluated {
					t.Fatal("an old reading still admits during the backoff")
				}
				clock.advance(time.Millisecond)
				s.vramSampleOnce()
				if launches != 2 {
					t.Fatalf("launches = %d at 10m, want 2", launches)
				}
			}
		})
	}
}

// verifies: AIRA-406 — a launch that never returns neither blocks the sampler nor
// gets a second process beside it, even after the backoff; the 10 minutes restart
// when it finally ends.
func TestHungNvidiaSmiNeverStacks(t *testing.T) {
	const G = vramTestGiB
	s, clock, _ := newSmiGateServer(t)
	s.vramSmiTimeout = 20 * time.Millisecond
	release := make(chan struct{})
	var launches atomic.Int32
	s.vramNvidiaSmiReader = func() (int64, int64, bool) {
		if launches.Add(1) == 1 {
			<-release
		}
		return 16 * G, 7 * G, true
	}
	s.vramSampleOnce()
	if s.vramCurrent().evaluated {
		t.Fatal("a hung launch produced a reading")
	}
	s.vramSmiGate.mu.Lock()
	call := s.vramSmiGate.call
	s.vramSmiGate.mu.Unlock()
	if call == nil {
		t.Fatal("the hung launch is not tracked")
	}
	if _, _, _, launched := s.readNvidiaSmiGated(); launched {
		t.Fatal("a read right after the timeout waited on the hung launch again")
	}
	clock.advance(11 * time.Minute)
	s.vramSampleOnce()
	if got := launches.Load(); got != 1 {
		t.Fatalf("launches = %d with one still hung, want 1", got)
	}
	clock.advance(11 * time.Minute)
	close(release)
	<-call.done
	s.vramSampleOnce()
	if got := launches.Load(); got != 1 {
		t.Fatalf("launches = %d right after the hung one ended, want 1", got)
	}
	clock.advance(10 * time.Minute)
	s.vramSampleOnce()
	if got := launches.Load(); got != 2 || !s.vramCurrent().evaluated {
		t.Fatalf("launches = %d after the backoff, want 2 and a reading", got)
	}
}

// verifies: AIRA-406 — a damaged, far-future or unwritable backoff record refuses the
// launch, for at most 10 minutes when the record can be replaced.
func TestNvidiaSmiBackoffRecordFailsClosed(t *testing.T) {
	const G = vramTestGiB
	for _, record := range []string{"", "2023-11-1", "2999-01-01T00:00:00Z"} {
		s, clock, path := newSmiGateServer(t)
		s.vramSmiGate.backoffPath = filepath.Join(filepath.Dir(path), "nvidia-smi-backoff")
		if err := os.WriteFile(s.vramSmiGate.backoffPath, []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}
		launches := 0
		s.vramNvidiaSmiReader = func() (int64, int64, bool) { launches++; return 16 * G, 7 * G, true }
		s.vramSampleOnce()
		if launches != 0 {
			t.Fatalf("record %q: launched", record)
		}
		clock.advance(10 * time.Minute)
		s.vramSampleOnce()
		if launches != 1 {
			t.Fatalf("record %q: launches = %d after 10m, want 1", record, launches)
		}
	}
	s, _, path := newSmiGateServer(t)
	s.vramSmiGate.backoffPath = filepath.Join(filepath.Dir(path), "missing-dir", "nvidia-smi-backoff")
	s.vramNvidiaSmiReader = func() (int64, int64, bool) { t.Error("launched without a record"); return 0, 0, false }
	s.vramSampleOnce()
}

// verifies: AIRA-406 — a launch that times out does not replace a sysmon reading
// published while it was waited on.
func TestTimedOutNvidiaSmiKeepsNewerReading(t *testing.T) {
	const G = vramTestGiB
	s, clock, _ := newSmiGateServer(t)
	s.vramSmiTimeout = 20 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	s.vramNvidiaSmiReader = func() (int64, int64, bool) {
		clock.advance(time.Second)
		s.vramSnap.Store(&vramSnapshot{total: 16 * G, free: 12 * G, evaluated: true, sampledAt: clock.now()})
		<-release
		return 0, 0, false
	}
	s.vramSampleOnce()
	if snap := s.vramCurrent(); !snap.evaluated || snap.free != 12*G {
		t.Fatalf("snap = %+v, want the newer 12G reading", snap)
	}
}

// verifies: AIRA-406 — callers racing on a hung nvidia-smi start it once.
func TestRacingReadersStartOneNvidiaSmi(t *testing.T) {
	s, _, _ := newSmiGateServer(t)
	s.vramSmiTimeout = 50 * time.Millisecond
	release, gun := make(chan struct{}), make(chan struct{})
	defer close(release)
	var launches atomic.Int32
	s.vramNvidiaSmiReader = func() (int64, int64, bool) { launches.Add(1); <-release; return 0, 0, false }
	done := make(chan struct{})
	for range 8 {
		go func() { <-gun; s.vramSampleOnce(); done <- struct{}{} }()
	}
	close(gun)
	for range 8 {
		<-done
	}
	if got := launches.Load(); got != 1 {
		t.Fatalf("launches = %d, want 1", got)
	}
}

// verifies: AIRA-406 — a lease granted just as the reading expires keeps its memory
// booked past the ramp window until a later reading shows it in use.
func TestGrantWithExpiredReadingKeepsVRAMBooked(t *testing.T) {
	const G = vramTestGiB
	s, clock, _ := newSmiGateServer(t)
	lease := &admitWaiter{seq: 1, vram: 8 * G, state: admitGranted, accounted: true, grantedAt: clock.now()}
	queue := &sliceQueue{path: "/slice", server: s}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	s.vramSnap.Store(&vramSnapshot{})
	s.recordVRAMGrantFloorLocked(queue, lease, clock.now())
	queue.waiters = []*admitWaiter{lease}
	ramp := func(free int64) int64 {
		s.vramSnap.Store(&vramSnapshot{total: 16 * G, free: free, evaluated: true, sampledAt: clock.now()})
		_, _, _, vramRamp := s.effectiveRampLocked(queue, clock.now(), 0)
		return vramRamp
	}
	clock.advance(vramRampWindow + time.Second)
	for range 2 {
		if got := ramp(14 * G); got != 8*G {
			t.Fatalf("ramp = %d with nothing allocated yet, want the full 8G", got)
		}
	}
	if got := ramp(6 * G); got != 0 {
		t.Fatalf("ramp = %d once the 8G is in use, want 0", got)
	}
}

// verifies: AIRA-406 — a reader that finds a launch in progress takes its result.
func TestReaderJoinsRunningNvidiaSmi(t *testing.T) {
	const G = vramTestGiB
	s, _, _ := newSmiGateServer(t)
	s.vramSmiTimeout = 30 * time.Second
	s.vramNvidiaSmiReader = func() (int64, int64, bool) { t.Error("launched a second nvidia-smi"); return 0, 0, false }
	call := &nvidiaSmiCall{done: make(chan struct{})}
	s.vramSmiGate.call = call
	results := make(chan int64)
	for range 4 {
		go func() {
			_, free, ok, launched := s.readNvidiaSmiGated()
			if !ok || !launched {
				t.Errorf("ok=%v launched=%v, want the shared reading", ok, launched)
			}
			results <- free
		}()
	}
	call.total, call.free, call.ok = 16*G, 7*G, true
	close(call.done)
	for range 4 {
		if free := <-results; free != 7*G {
			t.Errorf("free = %d, want the shared 7G reading", free)
		}
	}
}
