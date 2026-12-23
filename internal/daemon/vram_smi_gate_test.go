package daemon

import (
	"os"
	"path/filepath"
	"sync"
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
	t.Setenv(sysmonEnvMaxAge, "")
	clock := &smiGateClock{}
	clock.ns.Store(time.Unix(1_700_000_000, 0).UnixNano())
	path := filepath.Join(t.TempDir(), "metrics.json")
	s := &Server{vramSysmonPaths: []string{path}}
	s.admitNow = clock.now
	return s, clock, path
}

// verifies: AIRA-406 — a sysmon reading up to 5 minutes old is used and keeps
// nvidia-smi from launching, including after sysmon reports an error or its file goes.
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
			s.vramSampleOnce()
			tc.then(t, path, start)

			clock.advance(5 * time.Minute)
			s.vramSampleOnce()
			if snap := s.vramCurrent(); launches != 0 || !snap.evaluated || snap.free != int64(12*G) {
				t.Fatalf("at 5m: launches=%d snap=%+v, want 0 and the 12G sysmon reading", launches, snap)
			}
			clock.advance(time.Second)
			s.vramSampleOnce()
			if snap := s.vramCurrent(); launches != 1 || !snap.evaluated || snap.free != int64(7*G) {
				t.Fatalf("past 5m: launches=%d snap=%+v, want 1 and the 7G nvidia-smi reading", launches, snap)
			}
		})
	}
}

// verifies: AIRA-406 — a fresh start with an already old (under 5 minutes) file.
func TestOldSysmonFileIsUsedOnFirstRead(t *testing.T) {
	G := uint64(vramTestGiB)
	s, clock, path := newSmiGateServer(t)
	s.vramNvidiaSmiReader = func() (int64, int64, bool) { t.Error("nvidia-smi launched"); return 0, 0, false }
	at := clock.now().Add(-4 * time.Minute)
	writeSysmonJSON(t, filepath.Dir(path), "metrics.json", makeSysmonPayload(
		1, at, at, "", []sysmonGPUDevice{{MemTotalBytes: 16 * G, MemFreeBytes: 12 * G}}))
	s.vramSampleOnce()
	if !s.vramCurrent().evaluated {
		t.Fatal("a 4-minute-old sysmon reading was not used")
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
					t.Fatal("a reading older than 5m still admits during the backoff")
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

// verifies: AIRA-406 — concurrent readers never run two processes at once and all get a
// result. A reader that arrives after the release may launch again; it must not overlap.
func TestConcurrentReadersShareOneNvidiaSmi(t *testing.T) {
	const G = vramTestGiB
	s, _, _ := newSmiGateServer(t)
	s.vramSmiTimeout = 30 * time.Second
	started, release := make(chan struct{}), make(chan struct{})
	var running, overlaps atomic.Int32
	var once sync.Once
	s.vramNvidiaSmiReader = func() (int64, int64, bool) {
		if running.Add(1) > 1 {
			overlaps.Add(1)
		}
		defer running.Add(-1)
		once.Do(func() { close(started) })
		<-release
		return 16 * G, 7 * G, true
	}
	var readers sync.WaitGroup
	read := func() {
		defer readers.Done()
		if _, free, ok, launched := s.readNvidiaSmiGated(); !ok || !launched || free != 7*G {
			t.Errorf("free=%d ok=%v launched=%v, want the shared 7G reading", free, ok, launched)
		}
	}
	readers.Add(1)
	go read()
	<-started
	for range 7 {
		readers.Add(1)
		go read()
	}
	time.Sleep(50 * time.Millisecond) // let the joiners reach the wait
	close(release)
	readers.Wait()
	if got := overlaps.Load(); got != 0 {
		t.Fatalf("%d launches overlapped another, want 0", got)
	}
}
