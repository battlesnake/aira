package daemon

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"aira/internal/runner"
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

// verifies: AIRA-406 — while any sysmon state file exists, however old or damaged,
// nvidia-smi is not launched and GPU work is not admitted without a fresh reading.
func TestAnySysmonStateSuppressesNvidiaSmi(t *testing.T) {
	G := uint64(vramTestGiB)
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, path string, now time.Time)
	}{
		{"7 seconds old", func(t *testing.T, path string, now time.Time) {
			at := now.Add(-7 * time.Second)
			writeSysmonJSON(t, filepath.Dir(path), "metrics.json", makeSysmonPayload(
				1, at, at, "", []sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 12 * G}}))
		}},
		{"a year old", func(t *testing.T, path string, now time.Time) {
			at := now.AddDate(-1, 0, 0)
			writeSysmonJSON(t, filepath.Dir(path), "metrics.json", makeSysmonPayload(
				1, at, at, "", []sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 12 * G}}))
		}},
		{"GPU error", func(t *testing.T, path string, now time.Time) {
			writeSysmonJSON(t, filepath.Dir(path), "metrics.json", makeSysmonPayload(1, now, now, "nvml failed", nil))
		}},
		{"damaged", func(t *testing.T, path string, _ time.Time) {
			if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"not readable as a file", func(t *testing.T, path string, _ time.Time) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clock, path := newSmiGateServer(t)
			launches := 0
			s.vramNvidiaSmiReader = func() (int64, int64, bool) { launches++; return int64(16 * G), int64(7 * G), true }
			tc.write(t, path, clock.now())
			s.vramSysmonPaths = []string{filepath.Join(t.TempDir(), "absent.json"), path}
			s.vramSampleOnce()
			if launches != 0 || s.vramCurrent().evaluated {
				t.Fatalf("launches=%d evaluated=%v, want neither", launches, s.vramCurrent().evaluated)
			}
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			s.vramSampleOnce()
			if snap := s.vramCurrent(); launches != 1 || !snap.evaluated || snap.free != int64(7*G) {
				t.Fatalf("with no sysmon state: launches=%d snap=%+v, want 1 and the 7G reading", launches, snap)
			}
		})
	}
}

// verifies: AIRA-406 — when sysmon stalls, its last numbers admit nothing and are not
// shown as current.
func TestStalledSysmonAdmitsNothing(t *testing.T) {
	G := uint64(vramTestGiB)
	s, clock, path := newSmiGateServer(t)
	s.vramNvidiaSmiReader = func() (int64, int64, bool) { t.Error("nvidia-smi launched"); return 0, 0, false }
	at := clock.now()
	writeSysmonJSON(t, filepath.Dir(path), "metrics.json", makeSysmonPayload(
		1, at, at, "", []sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 12 * G}}))
	s.vramSampleOnce()
	if !s.vramWaiterFitsLocked(int64(G), 0, 0) {
		t.Fatal("a fresh reading must admit")
	}
	clock.advance(7 * time.Second)
	s.vramSampleOnce()
	if s.vramWaiterFitsLocked(int64(G), 0, 0) {
		t.Fatal("a 7-second-old sysmon reading admits; the bound is 6 seconds")
	}
	var frame runner.ConfineSliceReserve
	s.fillVRAMFrame(&frame, 0)
	if frame.VRAMState != runner.VRAMStateNoGPU || frame.VRAMFreeBytes != 0 {
		t.Fatalf("frame = %q free=%d, want no-gpu and no figure", frame.VRAMState, frame.VRAMFreeBytes)
	}
}

// verifies: AIRA-406 — a lease whose reading expires between its fit check and its
// grant, by the clock or by a failed read, still records its floor, so it stays in
// the ramp once it is older than vramRampWindow.
func TestGrantKeepsFloorWhenReadingExpires(t *testing.T) {
	const G = vramTestGiB
	for _, tc := range []struct {
		name   string
		expire func(s *Server, clock *smiGateClock)
	}{
		{"clock", func(_ *Server, clock *smiGateClock) { clock.advance(11 * time.Second) }},
		{"failed read", func(s *Server, _ *smiGateClock) {
			s.vramReader = func() (int64, int64, bool) { return 0, 0, false }
			s.vramSampleOnce() // no queue is registered, so this does not wait for its lock
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clock, _ := newSmiGateServer(t)
			s.vramReader = func() (int64, int64, bool) { return 16 * G, 12 * G, true }
			s.vramSampleOnce()
			w := &admitWaiter{seq: 1, reserve: 1 << 20, cpu: 1, vram: 5 * G, state: admitQueued, grantedCh: make(chan struct{})}
			queue := &sliceQueue{path: "/slice", server: s, waiters: []*admitWaiter{w}}
			if !s.vramWaiterFitsLocked(w.vram, 0, 0) {
				t.Fatal("the job must fit")
			}
			tc.expire(s, clock)
			if s.vramCurrent().evaluated {
				t.Fatal("the reading did not expire")
			}
			s.grantWaiterLocked(queue, w, 0)
			if !w.vramGrantSet || w.vramGrantFloor != 4*G {
				t.Fatalf("floor = (%v, %d), want 4G", w.vramGrantSet, w.vramGrantFloor)
			}
			clock.advance(20 * time.Second)
			s.vramReader = func() (int64, int64, bool) { return 16 * G, 12 * G, true }
			s.vramSampleOnce()
			if _, _, _, ramp := s.effectiveRampLocked(queue, clock.now(), 0); ramp != 5*G {
				t.Fatalf("ramp = %d for a lease that has allocated nothing, want 5G", ramp)
			}
		})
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
	s.vramSmiTimeout = time.Hour // a read that waits again hangs the test
	s.vramSampleOnce()
	s.vramSmiTimeout = 20 * time.Millisecond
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

// verifies: AIRA-406 — a reading cannot change while the admission queue is locked,
// that is between a job's fit check and its grant.
func TestVRAMReadingIsPublishedUnderQueueLock(t *testing.T) {
	const G = vramTestGiB
	s, clock, _ := newSmiGateServer(t)
	before := &vramSnapshot{total: 16 * G, free: 12 * G, evaluated: true, sampledAt: clock.now()}
	s.vramSnap.Store(before)
	s.admitQueue = &sliceQueue{path: "/slice", server: s, kick: make(chan struct{}, 1)}
	read, done := make(chan struct{}), make(chan struct{})
	s.vramReader = func() (int64, int64, bool) { close(read); return 0, 0, false }
	s.admitQueue.mu.Lock()
	go func() { defer close(done); s.vramSampleOnce() }()
	<-read
	time.Sleep(20 * time.Millisecond) // lets a publication that skips the lock land
	during := s.vramSnap.Load()
	s.admitQueue.mu.Unlock()
	<-done
	if during != before {
		t.Fatal("the reading changed while the admission queue was locked")
	}
	if s.vramCurrent().evaluated {
		t.Fatal("the failed reading was not published after the unlock")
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
			_, free, ok := s.readNvidiaSmiGated()
			if !ok {
				t.Error("no reading, want the shared one")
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
