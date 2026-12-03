package daemon

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/runner"
)

func writeConfineDaemonScope(t *testing.T, slice, scopeID, events string) string {
	t.Helper()
	path := filepath.Join(slice, ".aira-"+scopeID)
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"cgroup.events": events, "cgroup.procs": "", "memory.current": "4096\n", "memory.max": "8192\n", "cgroup.kill": "",
	} {
		if err := os.WriteFile(filepath.Join(path, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// verifies: a confine-kill that returns a RETAINED-lease outcome
// (not-launched / kill-unconfirmed) does NOT release the reservation — only a
// confirmed "killed" reaches releaseActiveConfine. A handler that released
// unconditionally would free a still-running job's reservation and re-open the
// #67 over-admission this guards. The prior mid-launch test asserted this against
// the runner's own closer (which the killer never touches — architecturally
// vacuous); this drives the real daemon kill→release decision.
func TestConfineKillRetainedOutcomesDoNotReleaseReservation(t *testing.T) {
	setup := func(t *testing.T) (*Server, string, *sliceQueue, *admitWaiter) {
		slice := t.TempDir()
		server := NewServer(Paths{})
		server.admitResolveSlice = func(string) (string, bool, string) { return slice, true, "" }
		queue := &sliceQueue{path: slice, server: server, kick: make(chan struct{}, 1), stop: make(chan struct{})}
		// AIRA-52: ownership is carried by the scope id itself, so the fixture
		// must mint the owner-bearing form the launcher now produces.
		id := "CONFINE-held-5101-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "@session-a"
		waiter := &admitWaiter{seq: 1, reserve: 64, state: admitGranted, accounted: true, grantedCh: make(chan struct{}), enqueued: time.Now(), scopeID: id, name: "held", owner: "session-a"}
		queue.waiters = []*admitWaiter{waiter}
		queue.outstanding, queue.outstandingJobs = 64, 1
		registerAdmitQueue(server, queue)
		return server, id, queue, waiter
	}
	killReq := func(id string) core.Request {
		return core.Request{Verb: "confine-kill", Args: map[string]any{"slice": "test.slice", "selector": id, "owner": "session-a"}}
	}
	t.Run("not-launched-retains", func(t *testing.T) {
		server, id, queue, waiter := setup(t)
		writeConfineDaemonScope(t, queue.path, id, "populated 0\n") // empty → not-launched
		resp := server.confineManagement(context.Background(), killReq(id))
		if resp.Code != runner.CodeConfineNotLaunched {
			t.Fatalf("resp=%+v, want not-launched", resp)
		}
		if queue.outstanding != 64 || queue.outstandingJobs != 1 || waiter.state != admitGranted {
			t.Fatalf("retained outcome released reservation: outstanding=%d jobs=%d state=%v", queue.outstanding, queue.outstandingJobs, waiter.state)
		}
	})
	t.Run("unconfirmed-retains", func(t *testing.T) {
		server, id, queue, waiter := setup(t)
		path := writeConfineDaemonScope(t, queue.path, id, "populated 1\n")
		_ = os.Remove(filepath.Join(path, "cgroup.kill"))
		if err := os.Mkdir(filepath.Join(path, "cgroup.kill"), 0o755); err != nil { // write fails → unconfirmed
			t.Fatal(err)
		}
		resp := server.confineManagement(context.Background(), killReq(id))
		if resp.Code != runner.CodeConfineKillUnconfirmed {
			t.Fatalf("resp=%+v, want kill-unconfirmed", resp)
		}
		if queue.outstanding != 64 || waiter.state != admitGranted {
			t.Fatalf("unconfirmed released reservation: outstanding=%d state=%v", queue.outstanding, waiter.state)
		}
	})
}

func TestConfineRegistryLifetimeFreshLookupAndExactlyOnceRelease(t *testing.T) {
	server := NewServer(Paths{})
	path := "/slice"
	queue := &sliceQueue{path: path, server: server, kick: make(chan struct{}, 1), stop: make(chan struct{})}
	waiter := &admitWaiter{
		seq: 1, reserve: 64, state: admitGranted, accounted: true,
		grantedCh: make(chan struct{}), enqueued: time.Now(),
		scopeID: "CONFINE-job-123-abc", name: "job", owner: "session-a",
	}
	queue.waiters = []*admitWaiter{waiter}
	queue.outstanding, queue.outstandingJobs = 64, 1
	registerAdmitQueue(server, queue)

	entries := server.activeConfines(path)
	// AIRA-52: the registry now carries the scope id ALONE. Name and owner are
	// decoded from the id itself, which is on disk and survives a restart, so
	// there is no freshConfineOwner lookup into daemon memory to make any more.
	if len(entries) != 1 || entries[0] != (runner.ConfineRegistryEntry{ScopeID: waiter.scopeID}) {
		t.Fatalf("entries=%+v", entries)
	}

	server.releaseActiveConfine(path, waiter.scopeID) // daemon confirmed-kill path
	server.releaseAdmitWaiter(queue, waiter)          // later supervisor conn-close path
	if queue.outstanding != 0 || queue.outstandingJobs != 0 || waiter.state != admitReleased {
		t.Fatalf("outstanding=%d jobs=%d state=%v", queue.outstanding, queue.outstandingJobs, waiter.state)
	}
	if entries := server.activeConfines(path); len(entries) != 0 {
		t.Fatalf("registry retained released entry: %+v", entries)
	}
}

func TestConfineRegistryRejectsDuplicateScopeID(t *testing.T) {
	server := NewServer(Paths{})
	server.admitSliceHeadroomBase = 0
	server.admitSliceHeadroomSupervisor = 0
	request := admitRequest{scopeID: "CONFINE-job-123-abc", name: "job", owner: "session-a"}
	queue, _, code, err := server.enqueueResolvedConfineAdmit("/slice", 1, "pinned:client", 100, request)
	if err != nil || code != "" {
		t.Fatalf("first enqueue code=%q err=%v", code, err)
	}
	defer func() { queue.stopOnce.Do(func() { close(queue.stop) }) }()
	if _, _, code, err := server.enqueueResolvedConfineAdmit("/slice", 1, "pinned:client", 100, request); err == nil || code != CodeProtocol {
		t.Fatalf("duplicate code=%q err=%v", code, err)
	}
}

func TestConfineListSliceReserveSummary(t *testing.T) {
	const (
		maximum    = int64(16 << 30)
		granted    = int64(3 << 30)
		jobs       = 2
		base       = int64(2 << 30)
		supervisor = int64(64 << 20)
	)
	// AIRA-68: the two connection-held jobs are REAL waiters of the two real
	// populations — one scope-backed `aira confine` job and one scope-less
	// `aira confine-reserve` reservation — rather than hand-set counters with an
	// empty waiter list. That earlier fixture was itself internally inconsistent
	// (counters claiming two jobs the ledger's own waiter list did not contain),
	// which is precisely the defect ResidualJobs/ResidualBytes now detect; keeping
	// it would have baked a fabricated inconsistency into the expectation.
	const scopeBackedBytes, reservationBytes = int64(2 << 30), int64(1 << 30)
	// AIRA-127's system frame, and the slice reading it is drawn against. The
	// memory reader below returns a non-zero memory.current so that a build which
	// dropped the copy-out (publishing a fabricated zero) is caught.
	const (
		systemMemTotal     = int64(48 << 30)
		systemMemAvailable = int64(20 << 30)
		sliceCurrent       = int64(5 << 30)
		sliceReclaimable   = int64(1 << 30)
		sliceHigh          = int64(14 << 30)
	)
	// AIRA-137's CPU frame, pinned for exactly the reason the meminfo pair above
	// is: the real root-cgroup counters advance between any two statements, so an
	// expectation carrying them could never be asserted at all.
	const (
		systemCPUUsec = int64(9_000_000_000)
		sliceCPUUsec  = int64(2_500_000_000)
		cpuSampleNano = int64(1_700_000_000_000_000_000)
		cpuCores      = 12
		cpuPressure   = 70.5
	)
	// withSystemFrame stamps the AIRA-127 system/slice frame onto an arm's
	// expectation. One definition, so a new wire field cannot be added and then
	// silently left unasserted in two arms out of three.
	//
	// The ceiling subsystem is OFF in these fixtures, so CeilingEffectiveBytes is
	// an ABSENCE (zero) rather than the raw maximum: publishing the maximum there
	// would draw a throttle marker on an unthrottled slice.
	withSystemFrame := func(want runner.ConfineSliceReserve) runner.ConfineSliceReserve {
		want.SystemMemTotalBytes, want.SystemMemAvailableBytes = systemMemTotal, systemMemAvailable
		want.SliceCurrentBytes, want.SliceReclaimableBytes = sliceCurrent, sliceReclaimable
		want.SliceMaxBytes = maximum
		want.SliceHighBytes, want.SliceHighState = sliceHigh, runner.ConfineSliceHighSet
		// AIRA-137. Both counters carry their KNOWN bit, and the sample instant and
		// core count travel with them: a rate cannot be computed from any of these
		// alone, so a build that dropped one of the four would be publishing numbers
		// no consumer can use.
		want.SystemCPUUsageUsec, want.SystemCPUKnown = systemCPUUsec, true
		want.SliceCPUUsageUsec, want.SliceCPUKnown = sliceCPUUsec, true
		want.CPUSampleUnixNano, want.CPUCores = cpuSampleNano, cpuCores
		// AIRA-370. The box CPU pressure rides the same frame, and the slot
		// ledger is the evaluator's own: R x cores (3 x 12), none booked here.
		pressure := cpuPressure
		want.CPUPressureSomeAvg10 = &pressure
		want.CPUCeilingCores = 3 * cpuCores
		// AIRA-220. Every arm here registers a queue (an established ledger,
		// including the established-EMPTY arm), so the granted pair is established
		// in all of them. The absent-ledger case is TestConfineListReserveUnevaluatedWhenLedgerAbsent.
		want.GrantedEstablished = true
		// AIRA-269. These fixtures admit no --vram job, so the sampler is never armed
		// and the builder stamps VRAMState=no-gpu-work with zero card figures. Stamped
		// here in the ONE frame helper so the new VRAM frame cannot go silently
		// unasserted in an arm either.
		want.VRAMState = runner.VRAMStateNoGPUWork
		return want
	}
	setup := func(t *testing.T) (*Server, string) {
		t.Helper()
		path := t.TempDir()
		server := NewServer(Paths{})
		server.admitResolveSlice = func(string) (string, bool, string) { return path, true, "" }
		server.admitSliceHeadroomBase = base
		server.admitSliceHeadroomSupervisor = supervisor
		// AIRA-127: PIN the system frame. Without these seams the expectations below
		// would carry whatever this host's /proc/meminfo happens to say, so a correct
		// build would go red on a different machine — the same class of defect the
		// frozen clock below fixes for the reservation row's age.
		server.shimReadMemTotal = func() (int64, bool) { return systemMemTotal, true }
		server.shimReadMemAvailable = func() (int64, bool, string) { return systemMemAvailable, true, "" }
		// AIRA-137: PIN the CPU frame, for the same reason.
		server.SetCPUFrameForTest(
			func(gotPath string) runner.ConfineCPUFrame {
				if gotPath != path {
					t.Fatalf("CPU frame read for %q, want the resolved slice %q", gotPath, path)
				}
				return runner.ConfineCPUFrame{
					SystemUsageUsec: systemCPUUsec, SystemKnown: true,
					SliceUsageUsec: sliceCPUUsec, SliceKnown: true,
					SampleUnixNano:    cpuSampleNano,
					PressureSomeAvg10: cpuPressure, PressureKnown: true,
				}
			},
			func() int { return cpuCores })
		// AIRA-283: a NON-default CPU-slots-per-core ratio. The `aira top` CPU bar's
		// total is PHYSICAL cores, never the admission ceiling R x NumCPU, so the
		// CPUCores expectation below (cpuCores, not 3 x cpuCores) must hold with it.
		server.cpuSlotsPerCore = 3
		// A REAL memory.high in the fixture slice, so the default reader's parse is
		// what produces the "set" state below rather than an injected constant. The
		// aggregate arm deliberately leaves the file absent and pins "unevaluated",
		// which is the state a build that fabricated a zero soft limit would break.
		if err := os.WriteFile(filepath.Join(path, "memory.high"), []byte(strconv.FormatInt(sliceHigh, 10)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// AIRA-108: FREEZE the clock for this unit fixture. The reservation row's
		// age is `now - grantedAt`, so a real clock plus a fixed grantedAt makes
		// the expected HeldMS depend on how long the test took to reach the
		// snapshot — a correct build goes red on a 1ms scheduling delay (found by
		// Sol build-review). The integration tests keep real time, where the age
		// is asserted as a lower bound rather than an equality.
		frozen := time.Now()
		server.admitNow = func() time.Time { return frozen }
		queue := &sliceQueue{path: path, server: server, outstanding: granted, outstandingJobs: jobs}
		queue.waiters = []*admitWaiter{
			{seq: 1, reserve: scopeBackedBytes, state: admitGranted, accounted: true, grantedCh: make(chan struct{}), scopeID: "CONFINE-job-5101-abc", name: "job", owner: "session-a"},
			// AIRA-108: the scope-less waiter carries the signature and grant
			// instant `confine --list` now names it by, so this fixture exercises
			// the reservation ROW as well as the aggregate it used to be.
			{seq: 2, reserve: reservationBytes, state: admitGranted, accounted: true, grantedCh: make(chan struct{}),
				signature: "pytest:tools/test_x.py::test_y", grantedAt: frozen.Add(-90 * time.Second)},
		}
		registerAdmitQueue(server, queue)
		return server, path
	}
	request := core.Request{Verb: "confine-list", Args: map[string]any{"slice": "test.slice", "owner": "session-a"}}

	t.Run("established", func(t *testing.T) {
		server, _ := setup(t)
		server.admitReadMemory = func(string) (int64, int64, int64, bool, string) {
			return sliceCurrent, maximum, sliceReclaimable, true, ""
		}
		response := server.confineManagement(context.Background(), request)
		result, ok := response.Data.(runner.ConfineListResult)
		if !response.OK || !ok || result.SliceReserve == nil {
			t.Fatalf("response=%+v result=%+v", response, result)
		}
		wantJobs := jobs
		// Ceiling scales headroom by admitted jobs + 1.
		wantCeiling := maximum - base - int64(jobs+1)*supervisor
		// Queued/FreezePhase are the AIRA-59 diagnostics. This fixture has no
		// queued waiters, so a KNOWN zero and "idle" are the correct report —
		// never "unevaluated", which is reserved for state that cannot be read.
		want := withSystemFrame(runner.ConfineSliceReserve{
			GrantedBytes: granted, CeilingBytes: wantCeiling, Jobs: wantJobs, Queued: 0, FreezePhase: "idle",
			// The split names WHICH population each job belongs to, so the job
			// count can never again be read against the scope table above it.
			ScopeJobs: 1, ScopeBytes: scopeBackedBytes,
			ReservationJobs: 1, ReservationBytes: reservationBytes,
			// AIRA-108: the aggregate above is no longer the only report of this
			// population. The row NAMES it, and says `holding` rather than leaving
			// the reader to infer the state from the heading it sits under.
			Reservations: []runner.ConfineReservationHold{{
				State: runner.ConfineReservationStateHolding, Signature: "pytest:tools/test_x.py::test_y",
				Reserve: reservationBytes, HeldMS: 90000,
			}},
		})
		if got := *result.SliceReserve; !reflect.DeepEqual(got, want) {
			t.Fatalf("slice reserve=%+v, want %+v", got, want)
		}
	})

	// AIRA-370. A pressure the frame did not establish is unevaluated: off the
	// wire, never a 0 (nor the number beside a false bit). Mutation: publish it
	// whatever PressureKnown says (this arm goes red).
	t.Run("pressure-unread", func(t *testing.T) {
		server, _ := setup(t)
		server.admitReadMemory = func(string) (int64, int64, int64, bool, string) {
			return sliceCurrent, maximum, sliceReclaimable, true, ""
		}
		server.SetCPUFrameForTest(
			func(string) runner.ConfineCPUFrame {
				return runner.ConfineCPUFrame{
					SystemUsageUsec: systemCPUUsec, SystemKnown: true,
					SliceUsageUsec: sliceCPUUsec, SliceKnown: true,
					SampleUnixNano:    cpuSampleNano,
					PressureSomeAvg10: 42, PressureKnown: false,
				}
			},
			func() int { return cpuCores })
		response := server.confineManagement(context.Background(), request)
		result, ok := response.Data.(runner.ConfineListResult)
		if !response.OK || !ok || result.SliceReserve == nil {
			t.Fatalf("response=%+v result=%+v", response, result)
		}
		if !result.SliceReserve.SystemCPUKnown {
			t.Fatalf("fixture: the CPU frame was not published at all: %+v", result.SliceReserve)
		}
		if got := result.SliceReserve.CPUPressureSomeAvg10; got != nil {
			t.Fatalf("an unread pressure is on the wire as %v", *got)
		}
	})

	t.Run("memory-unavailable", func(t *testing.T) {
		server, _ := setup(t)
		server.admitReadMemory = func(string) (int64, int64, int64, bool, string) {
			return 0, 0, 0, false, "read-error"
		}
		response := server.confineManagement(context.Background(), request)
		result, ok := response.Data.(runner.ConfineListResult)
		if !response.OK || !ok {
			t.Fatalf("response=%+v", response)
		}
		if result.SliceReserve != nil {
			t.Fatalf("slice reserve=%+v, want nil", result.SliceReserve)
		}
	})
}

// AIRA-127. The real memory.high read, against real files. It keeps three
// outcomes apart, and the distinction is load-bearing on the operator surface:
// "none" says a slice has no soft limit configured, "unevaluated" says nobody
// could find out, and a renderer that collapsed them would draw a limit tick at
// the bar's origin — a slice throttled to nothing — for an unreadable file.
//
// verifies: AIRA-127
func TestReadSliceMemoryHigh(t *testing.T) {
	cases := []struct {
		name      string
		content   *string
		wantBytes int64
		wantState string
	}{
		{"set", strPtr("15032385536\n"), 14 << 30, runner.ConfineSliceHighSet},
		{"set-without-newline", strPtr("1048576"), 1 << 20, runner.ConfineSliceHighSet},
		{"none", strPtr("max\n"), 0, runner.ConfineSliceHighNone},
		{"unparsable", strPtr("fourteen gigs\n"), 0, runner.ConfineSliceHighUnevaluated},
		{"absent", nil, 0, runner.ConfineSliceHighUnevaluated},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			path := t.TempDir()
			if testCase.content != nil {
				if err := os.WriteFile(filepath.Join(path, "memory.high"), []byte(*testCase.content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			bytes, state := readSliceMemoryHigh(path)
			if bytes != testCase.wantBytes || state != testCase.wantState {
				t.Fatalf("readSliceMemoryHigh=%d/%q, want %d/%q", bytes, state, testCase.wantBytes, testCase.wantState)
			}
		})
	}
}

func strPtr(value string) *string { return &value }

// TestConfineListReserveUnevaluatedWhenLedgerAbsent is AIRA-220's regression: a
// daemon that holds NO queue object for the slice (a fresh or restarted daemon
// before its first admission, or a long-idle slice) has read no admission ledger
// at all, yet `confine --list` used to render the resulting fabricated zeros as a
// confident "0B granted / 0 admitted jobs" — on the very surface AIRA-178 tells
// operators and agents to trust over free/MemAvailable. The ceiling is an
// independent memory read and MUST still be reported; only the granted pair is
// unestablished.
//
// Pre-fix this failed: confineManagement built the summary from the snapshot
// without consulting snapshot.present, so GrantedEstablished did not exist and the
// pair read as an established zero.
func TestConfineListReserveUnevaluatedWhenLedgerAbsent(t *testing.T) {
	const maximum = int64(16 << 30)
	path := t.TempDir()
	server := NewServer(Paths{})
	server.admitResolveSlice = func(string) (string, bool, string) { return path, true, "" }
	server.admitSliceHeadroomBase = 0
	server.admitSliceHeadroomSupervisor = 0
	server.shimReadMemTotal = func() (int64, bool) { return 48 << 30, true }
	server.shimReadMemAvailable = func() (int64, bool, string) { return 20 << 30, true, "" }
	// A readable ceiling — the memory read succeeds — while NO queue is registered:
	// The server holds no admission queue, exactly the post-restart / idle state.
	server.admitReadMemory = func(string) (int64, int64, int64, bool, string) {
		return 5 << 30, maximum, 1 << 30, true, ""
	}
	request := core.Request{Verb: "confine-list", Args: map[string]any{"slice": "test.slice", "owner": "session-a"}}
	response := server.confineManagement(context.Background(), request)
	result, ok := response.Data.(runner.ConfineListResult)
	if !response.OK || !ok || result.SliceReserve == nil {
		t.Fatalf("response=%+v result=%+v (a readable ceiling must still yield a summary carrying it)", response, result)
	}
	if result.SliceReserve.GrantedEstablished {
		t.Fatalf("GrantedEstablished=true with no admission ledger present: the granted pair is a fabricated zero and must read unevaluated (reserve=%+v)", *result.SliceReserve)
	}
	if result.SliceReserve.CeilingBytes <= 0 {
		t.Fatalf("CeilingBytes=%d: the ceiling is an independent read and must survive an absent ledger", result.SliceReserve.CeilingBytes)
	}
}

func TestConfineListOutsideConsumersWireGating(t *testing.T) {
	const maximum = int64(64 << 30)
	const throttled = int64(20 << 30)
	sample := []runner.ConfineOutsideConsumer{
		{PID: 123, Comm: "rust-analyzer", RSSBytes: 14 << 30},
		{PID: 456, Comm: "node", RSSBytes: 6 << 30},
	}

	runWithSnapshot := func(t *testing.T, snap sliceCeilingSnapshot) *runner.ConfineSliceReserve {
		t.Helper()
		path := t.TempDir()
		server := NewServer(Paths{})
		server.admitSliceHeadroomBase = 0
		server.admitSliceHeadroomSupervisor = 0
		server.admitResolveSlice = func(string) (string, bool, string) { return path, true, "" }
		server.admitReadMemory = func(string) (int64, int64, int64, bool, string) { return 0, maximum, 0, true, "" }
		snap.SlicePath = path
		server.publishSliceCeilingSnapshot(snap)
		resp := server.confineManagement(context.Background(), core.Request{
			Verb: "confine-list", Args: map[string]any{"slice": "slice", "owner": "session-a"},
		})
		res, ok := resp.Data.(runner.ConfineListResult)
		if !resp.OK || !ok || res.SliceReserve == nil {
			t.Fatalf("resp=%+v", resp)
		}
		return res.SliceReserve
	}

	// Throttled under system-pressure carries OutsideConsumers.
	got := runWithSnapshot(t, sliceCeilingSnapshot{
		Mode: sliceCeilingEnforce, State: sliceCeilingThrottled, Basis: sliceCeilingBasisPressure,
		Ceiling: throttled, StaticMax: maximum, MemAvailable: 6 << 30, OutsideConsumers: sample,
	})
	if !reflect.DeepEqual(got.OutsideConsumers, sample) {
		t.Fatalf("OutsideConsumers=%+v, want %+v", got.OutsideConsumers, sample)
	}

	// Held throttled under system-pressure still carries OutsideConsumers.
	gotHeld := runWithSnapshot(t, sliceCeilingSnapshot{
		Mode: sliceCeilingEnforce, State: sliceCeilingThrottled, Basis: sliceCeilingBasisPressure,
		Held: true, Reason: "memavailable:read-error",
		Ceiling: throttled, StaticMax: maximum, MemAvailable: 6 << 30, OutsideConsumers: sample,
	})
	if !reflect.DeepEqual(gotHeld.OutsideConsumers, sample) {
		t.Fatalf("held OutsideConsumers=%+v, want %+v", gotHeld.OutsideConsumers, sample)
	}

	// Machine-reserve or unthrottled omits OutsideConsumers even if present on snapshot.
	for _, tc := range []struct {
		name  string
		state string
		basis string
	}{
		{"machine-reserve", sliceCeilingThrottled, sliceCeilingBasisMachine},
		{"unthrottled", sliceCeilingUnthrottled, ""},
		{"unevaluated", sliceCeilingUnevaluated, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runWithSnapshot(t, sliceCeilingSnapshot{
				Mode: sliceCeilingEnforce, State: tc.state, Basis: tc.basis,
				Ceiling: throttled, StaticMax: maximum, MemAvailable: 6 << 30, OutsideConsumers: sample,
			})
			if len(got.OutsideConsumers) != 0 {
				t.Fatalf("OutsideConsumers=%+v for %s, want empty", got.OutsideConsumers, tc.name)
			}
		})
	}
}

func TestConfineListStampsServiceAndAutoResizedFromSnapshot(t *testing.T) {
	const gi = int64(1) << 30
	slice := t.TempDir()
	server := NewServer(Paths{})
	server.admitResolveSlice = func(string) (string, bool, string) { return slice, true, "" }
	server.admitReadMemory = func(string) (int64, int64, int64, bool, string) { return 4 * gi, 64 * gi, 0, true, "" }

	svcID := "CONFINE-svc-101-aa@session-a"
	autoID := "CONFINE-auto-102-bb@session-a"
	plainID := "CONFINE-plain-103-cc@session-a"
	for _, id := range []string{svcID, autoID, plainID} {
		writeConfineDaemonScope(t, slice, id, "populated 1\n")
	}

	queue := &sliceQueue{path: slice, server: server, kick: make(chan struct{}, 1), stop: make(chan struct{})}
	queue.waiters = []*admitWaiter{
		{seq: 1, reserve: 2 * gi, state: admitGranted, accounted: true, grantedCh: make(chan struct{}), enqueued: time.Now(), scopeID: svcID, name: "svc", owner: "session-a", service: true},
		{seq: 2, reserve: 4 * gi, charge: bookingField(2*gi, 4*gi), state: admitGranted, accounted: true, grantedCh: make(chan struct{}), enqueued: time.Now(), scopeID: autoID, name: "auto", owner: "session-a", autoResized: true},
		{seq: 3, reserve: 2 * gi, state: admitGranted, accounted: true, grantedCh: make(chan struct{}), enqueued: time.Now(), scopeID: plainID, name: "plain", owner: "session-a"},
	}
	queue.outstanding = 6 * gi
	queue.outstandingJobs = 3
	registerAdmitQueue(server, queue)

	resp := server.confineManagement(context.Background(), core.Request{
		Verb: "confine-list", Args: map[string]any{"slice": "test.slice", "owner": "session-a"},
	})
	res, ok := resp.Data.(runner.ConfineListResult)
	if !resp.OK || !ok {
		t.Fatalf("resp=%+v", resp)
	}
	byID := make(map[string]runner.ConfineRecord, len(res.Scopes))
	for _, rec := range res.Scopes {
		byID[rec.ScopeID] = rec
	}
	if len(byID) != 3 {
		t.Fatalf("got %d scopes (%+v), want 3", len(byID), res.Scopes)
	}
	if rec := byID[svcID]; !rec.Service || rec.AutoResized {
		t.Fatalf("svc scope=%+v, want Service=true AutoResized=false", rec)
	}
	if rec := byID[autoID]; rec.Service || !rec.AutoResized {
		t.Fatalf("auto scope=%+v, want Service=false AutoResized=true", rec)
	}
	if rec := byID[plainID]; rec.Service || rec.AutoResized {
		t.Fatalf("plain scope=%+v, want Service=false AutoResized=false", rec)
	}
}
