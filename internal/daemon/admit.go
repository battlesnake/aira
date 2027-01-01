package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"aira/internal/core"
	"aira/internal/runner"
	"aira/internal/store"

	"golang.org/x/sys/unix"
)

func unixPeerCredential(conn net.Conn) (uid, pid int, err error) {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, 0, errors.New("peer is not a Unix socket")
	}
	raw, err := unixConn.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	var cred *unix.Ucred
	var controlErr error
	if err := raw.Control(func(fd uintptr) {
		cred, controlErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, 0, err
	}
	if controlErr != nil || cred == nil {
		return 0, 0, controlErr
	}
	return int(cred.Uid), int(cred.Pid), nil
}

const (
	// admitWaitCeilingMs is runner.AdmitWaitCeiling expressed in milliseconds —
	// ONE shared ceiling across CLI, runner and daemon (AIRA-58). It replaced a
	// hardcoded 30-minute cap applied by SILENT SUBSTITUTION here and in two
	// other places; over-ceiling requests are now refused and told the bound.
	admitWaitCeilingMs = int64(runner.AdmitWaitCeiling / time.Millisecond)
	// S15 deleted workerAdmitWaitCeilingMs: a worker-admit CLAIM is a blocking
	// lease with no daemon-side timeout (design §4/§6), exactly like the confine
	// admit path, so there is no wait to ceiling-check.
	admitMaxWaiters         = 256
	admitGlobalMax          = 1024
	admitMaxReserve   int64 = 1 << 50
	admitWriteTimeout       = 5 * time.Second
	// admitHistoryTimeout bounds the ADMIT HOT PATH's per-signature history read
	// (the live evaluator consulting one subject's recent samples while a caller
	// is blocked waiting for a grant decision) and must stay tight for that
	// reason alone.
	admitHistoryTimeout = time.Second
	// dumpHistoryTimeout (AIRA-242) bounds the DIAGNOSTIC/BATCH history reads —
	// confineDump and confineBudget — which both call the identical
	// ResourceBudgetSubjects(ctx) as the hot path above, but read the WHOLE
	// machine-wide confine_peak_history table (every retained sample across every
	// subject, no per-signature filter) rather than one subject's window. That
	// table has no total-row cap (RecordConfinePeak retains only the newest 20
	// per (kind,signature), which bounds it per-subject, not in aggregate), so on
	// a long-lived daemon with many distinct signatures the read legitimately
	// exceeds 250ms — reusing admitHistoryTimeout for it made `aira confine
	// --dump` fail once the table grew: the daemon logs
	// "E_DAEMON_INTERNAL: read usage history: context deadline exceeded", and
	// the CLIENT reports "E_DAEMON_UNAVAILABLE: EOF" rather than that structured
	// error (measured on the live box). The deadline was real and is fixed here:
	// TestConfineDumpSucceedsOnHistoryThatWouldTripTheAdmitHotPathDeadline
	// reproduces the deadline-exceeded failure in-process at volume and shows
	// dumpHistoryTimeout below fixes it. The bare EOF was a SEPARATE defect
	// (AIRA-280): once the history grew past what one 16 MiB reply frame can
	// carry, the daemon refused to write the frame and dropped the connection, so
	// the client saw EOF with no structured error. That is fixed by naming an
	// oversized reply (CodeResponseTooLarge) and by paging these two verbs
	// (confine_history_page.go); a unit test per cause keeps them apart. Neither
	// confineDump nor confineBudget sits on any caller-blocking admission path, so
	// a generous deadline costs nothing there; it must NEVER be used for
	// admitHistoryTimeout's hot-path
	// callers.
	dumpHistoryTimeout                        = 90 * time.Second
	oomSteerIntervalCeiling                   = time.Second
	admitSliceHeadroomBaseDefault       int64 = 2 << 30
	admitSliceHeadroomSupervisorDefault int64 = 64 << 20
	// Unified two-horizon overcommit constants:
	// - admitRampWindow: newly granted leases are charged at 100% booking for
	//   their initial ramp window before live slice anon measures them.
	// - admitOvercommitAlphaPct: aggregate booking floor (75% => up to 1.33x
	//   overcommit when steady live anon is below bookings).
	admitRampWindow               = 20 * time.Second
	admitOvercommitAlphaPct int64 = 75

	// admitExclusiveWaitCeilingDefault bounds how long an EXCLUSIVE request may
	// drain the slice. It is deliberately far below the shared 24-hour
	// AdmitWaitCeiling: an exclusive request holds up every other session on this
	// machine while it drains, so an unbounded drain is an outage. Enforced as a
	// real daemon-side drain deadline on blocking exclusive requests (and as the
	// validation ceiling for explicit max_wait_ms), env-overridable via
	// AIRA_ADMIT_EXCLUSIVE_WAIT_CEILING.
	admitExclusiveWaitCeilingDefault = 5 * time.Minute
)

// admitExclusiveWaitCeiling is the effective exclusive ceiling. It can never
// exceed the shared ceiling: an override above it would be meaningless (the
// general validation refuses first) and would misreport the bound in its own
// refusal message.
func admitExclusiveWaitCeiling() time.Duration {
	ceiling := admitExclusiveWaitCeilingDefault
	if raw := strings.TrimSpace(os.Getenv("AIRA_ADMIT_EXCLUSIVE_WAIT_CEILING")); raw != "" {
		parsed, err := time.ParseDuration(raw)
		switch {
		case err != nil || parsed <= 0:
			// SAY SO rather than silently falling back. A silent substitution is
			// exactly the defect AIRA-58 removed from this path: an operator who set
			// a value and got a different one had no way to learn it.
			admitExclusiveCeilingWarnOnce.Do(func() {
				log.Printf("aira daemon: AIRA_ADMIT_EXCLUSIVE_WAIT_CEILING=%q is not a positive duration; using the %s default", raw, admitExclusiveWaitCeilingDefault)
			})
		case parsed > runner.AdmitWaitCeiling:
			admitExclusiveCeilingWarnOnce.Do(func() {
				log.Printf("aira daemon: AIRA_ADMIT_EXCLUSIVE_WAIT_CEILING=%s exceeds the shared admission ceiling %s; using the shared ceiling", parsed, runner.AdmitWaitCeiling)
			})
			ceiling = runner.AdmitWaitCeiling
		default:
			ceiling = parsed
		}
	}
	if ceiling > runner.AdmitWaitCeiling {
		return runner.AdmitWaitCeiling
	}
	return ceiling
}

var admitExclusiveCeilingWarnOnce sync.Once

// Exclusive-state vocabulary, shared by the rejection payload, the `--list`
// summary and the blocked launcher's progress line. Exact-match tokens.
const (
	admitExclusiveDraining = "draining"
	admitExclusiveHeld     = "held"
)

// exclusiveStateOf names which half of the exclusive lifecycle a waiter is in.
// Empty for a waiter that is not asserting exclusivity at all, so callers can
// treat "" as an honest absence rather than a third state.
func exclusiveStateOf(waiter *admitWaiter) string {
	if !waiter.exclusiveActive() {
		return ""
	}
	if waiter.state == admitGranted {
		return admitExclusiveHeld
	}
	return admitExclusiveDraining
}

type admitWaiterState uint8

const (
	admitQueued admitWaiterState = iota
	admitGranted
	admitReleased
	admitRejected
)

// admitOutcomeFailfast marks a waiter rejected because its slice tripped
// fail-fast (AIRA-247), the discriminator the render path reads to answer
// E_ADMIT_FAILFAST_TRIPPED rather than E_ADMIT_SATURATED. It is set on the same
// field ("saturated" uses) so the two rejection kinds stay parallel.
const admitOutcomeFailfast = "failfast"

// admitOutcomeCancelled marks a waiter an operator cancelled while it was still
// QUEUED (`aira confine --kill`, AIRA-328); the render path answers it
// U_ADMIT_CANCELLED. Same field, same parallel shape as admitOutcomeFailfast.
const admitOutcomeCancelled = "cancelled"

// CodeAdmitArgumentInvalid refuses invalid admit argument combinations such as
// allow_services=true without exclusive=true.
const CodeAdmitArgumentInvalid = "E_ADMIT_ARGUMENT_INVALID"

type admitWaiter struct {
	seq int64
	// reserve is the lease's GRANTED reserve: the figure the grant echoes, the
	// scope memory.max a confine client writes from it, the E_ADMIT_TOO_LARGE
	// subject and the head-feasibility subject. It is NOT the ledger booking
	// when charge says otherwise: every admission-arithmetic read of the booking
	// goes through ledgerCharge() (AIRA-324; the allow-list guard in
	// admit_pin_charge_guard_test.go fails on a new direct read).
	reserve int64
	// AIRA-324. charge is the ledger booking when it is BELOW reserve, and zero
	// when the booking is reserve itself (every waiter that is neither discounted
	// nor resized, and every hand-built test waiter). Two writers: the enqueue and
	// the re-anchoring SET (pinChargeFor, the discount), and `confine --resize`
	// (AIRA-312, a lowered booking). Read ONLY through ledgerCharge().
	charge                    int64
	grantCharge               int64
	discountable              bool
	cpu                       int64
	baseCPU                   int64
	maxObservedAnon           int64
	autoResized               bool
	service                   bool
	allowServices             bool
	exclusiveExcludedServices int
	vram                      int64
	ramGrantSet               bool
	ramGrantFloor             int64
	vramGrantSet              bool
	vramGrantFloor            int64
	vramConservative          bool
	state                     admitWaiterState
	grantedCh                 chan struct{}
	enqueued                  time.Time
	grantedAt                 time.Time
	waited                    bool
	accounted                 bool
	outcome                   string
	reason                    string
	waitedMS                  int64
	basis                     string
	scopeID                   string
	name                      string
	owner                     string

	// AIRA-108. A BOUNDED copy of the client's own resource signature, retained
	// purely so `confine --list` can NAME a scope-less reservation rather than
	// report it only as one more unit in an aggregate. It takes part in NO
	// admission decision — resolveAdmitReserve reads request.signature directly,
	// and always did — so a malformed or hostile value can only ever affect what
	// an operator is shown.
	//
	// BOUNDED is load-bearing, not tidiness (found by Sol build-review).
	// validateAdmitArgs accepts `signature` as any string, so its only real limit
	// is the 16 MiB admit frame. Retaining it verbatim would put an
	// attacker-chosen multi-megabyte string on a LONG-LIVED waiter (up to
	// admitMaxWaiters of them) and, worse, into every confine-list reply: a
	// handful of such rows exceeds MaxFrameBytes, writeFrame refuses the WHOLE
	// response, and `confine --list` stops working for every job on that slice —
	// an availability defect introduced by a diagnostic. Truncation happens HERE,
	// at the one place the value is retained, so the memory and the wire are
	// bounded together; the renderer's escaping is a second, narrower bound for
	// the terminal.
	signature string

	// AIRA-101. Exclusivity is a DERIVED property of this waiter, never a
	// standalone flag on the queue or the server. That is the whole crash-safety
	// argument: `draining` is "some waiter has exclusive && state == admitQueued",
	// `held` is "some waiter has exclusive && state == admitGranted", both
	// recomputed from queue.waiters on every pass. So exclusivity cannot outlive
	// the waiter; the waiter cannot outlive its admission connection
	// (admitConnection's deferred release runs on every return path) or its own
	// max_wait; and a daemon restart begins with no admission queue, so
	// nothing survives it — fail-OPEN. There is deliberately no state an operator
	// could ever need to clear, because a wedge of this machine-wide slice must be
	// UNREPRESENTABLE, not merely avoided by careful coding.
	//
	// exclusiveHolder is the nesting token: a scope id naming the exclusive holder
	// this request belongs to. It exempts the holder's OWN nested `aira confine`
	// calls from the hold they would otherwise deadlock against — CLAUDE.md
	// requires every heavy command be confined, and a nested call resolves to the
	// same slice, so without this a benchmark blocks on its own exclusivity.
	//
	// parentScopeID marks a SUB-RESERVATION (`aira confine-reserve`) as an
	// already-running job's internal progress. It is what keeps a drain
	// converging: without it a drain blocks every per-test reservation of every
	// running --delegate-ram suite, so those suites cannot finish and the drain
	// never completes. It cannot be replaced by "has no scope id" — `aira run` is
	// also scope-less and IS new job-level work that a drain must block.
	exclusive       bool
	exclusiveHolder string
	parentScopeID   string

	// AIRA-185. exclusiveReason is the holder's own free-text label for WHY the
	// slice is held ("deploy: slice-ceiling flip"), which the identity fields
	// cannot carry: `name` must be a valid confine identity and must match the
	// scope id. Set at construction under queue.mu, like every other waiter field,
	// and read only by the snapshot walk.
	//
	// It is DIAGNOSTIC ONLY, on exactly the terms `signature` above is: no
	// admission, gate, emptiness or reaping decision reads it, so a malformed or
	// hostile value can only change what an operator is shown. Bounded at the one
	// place it is retained (validateAdmitArgs -> boundedAdmitReason), so the
	// memory and the wire are bounded together and a multi-megabyte label cannot
	// push a `confine --list` reply past MaxFrameBytes.
	exclusiveReason string

	// AIRA-149. DIAGNOSIS ONLY: neither field is read by any admission or grant
	// decision, and both are written ONLY inside evaluateAdmitQueue's existing
	// refusal branches, under queue.mu -- the same single-writer discipline as
	// every other evaluator-maintained field on this struct.
	//
	// contention is LATCHED ACROSS THE WHOLE WAIT, never sampled at the instant
	// of rejection, and that is the point of it existing at all: a waiter blocked
	// behind a real job for 29 of its 30 seconds and alone when the timer fires
	// must still be told the truth. It holds the monotone lattice below, joined
	// with max() at every refusal, so `observed` is sticky, a single
	// unestablished pass forbids `none-observed` for the whole wait, and
	// `none-observed` survives only if EVERY pass positively established
	// solitude.
	//
	// lastGrantable is the checkedAvailable figure the capacity gate last
	// computed for THIS waiter -- the number that actually explains the refusal.
	// A pointer, so a waiter no pass ever evaluated reports nothing rather than a
	// fabricated zero.
	contention    int
	lastGrantable *int64

	// AIRA-309 / AIRA-307 (queue order). Both are properties of THIS waiter, on the
	// AIRA-101 pattern: neither can outlive it, a daemon restart begins with an
	// empty queue map so both are dropped (fail-OPEN: a re-enqueued job is unpushed
	// with a fresh budget), and no operator-clearable state exists. Written only
	// under queue.mu — pushSeq by the confine-front handler, bypassed by the
	// evaluator.
	//
	// pushSeq is zero for a waiter nobody pushed. A push sets it from queue.seq
	// (incremented first), so push order is a counter, never wall time, and
	// admitOrderLocked puts the LATEST push first. Re-pushing moves it to the front
	// again.
	//
	// bypassed is the AIRA-307 budget counter: the reserve bytes of job-level
	// grants admitted past this waiter while it was the head. The budget is
	// reserve/2. "Reset when the head is granted" needs no code: the next head is a
	// different waiter whose counter starts at zero. A head displaced by a push and
	// later head again resumes its counter (its whole time as head is counted).
	pushSeq  int64
	bypassed int64

	// AIRA-340. high is the launch-time `aira confine --priority high`: a property
	// of the REQUEST, copied here at enqueue and never written again. It changes
	// ONLY the evaluation order (admitOrderLocked: after every --front push, before
	// every normal waiter, FIFO among the high ones), never the head rule: a high
	// head that does not fit is an ordinary (unpushed) head with the AIRA-307
	// budget and backstop, so a misused `high` cannot wedge the slice the way a
	// pushed head can. Because the client sends it on every admit request, a
	// reconnect after a daemon restart re-enqueues the job still high (unlike a
	// push, which the restart drops).
	high bool

	// AIRA-350. laneKind is whether this job is the KIND of job the small-job lane
	// serves (small_lane.go): a signed request whose signature is not a
	// --delegate-ram suite parent's. A property of the REQUEST, frozen in the
	// enqueue literal and never written again. A re-established lease (ARDR, whose
	// record carries no signature) gets false; it is granted and never re-queued,
	// so no lane decision ever reads it there.
	laneKind bool
	// viaLane: the small-job lane granted this waiter. Read by the recorder only
	// (AIRA-442).
	viaLane   bool
	fastClass admitFastClass
	// AIRA-438. shortMeasured is set once at enqueue: the command line's own run
	// history says it is short (measuredShort). cpuOverbooked is set by the lane pass just
	// before the grant and never cleared: this lease's cpu is not charged to the
	// CPU slot ceiling. It is not in the re-declare frame, so a lease that survives
	// a daemon restart comes back as an ordinary one.
	shortMeasured bool
	cpuOverbooked bool

	// AIRA-350. DIAGNOSIS ONLY, on the AIRA-149 terms above: no admission or grant
	// decision reads either, both are written only by an evaluator pass under
	// queue.mu (cleared at its start, rewritten by the lane pre-pass and the head
	// rule), and the snapshot is their only reader (T27,
	// small_lane_guard_test.go). laneWait is why the lane did not grant this
	// waiter in the last pass ("", full, kept, pushed; a lane waiter that did not
	// fit is diagnosed by blocked instead); heldByHead is whether today's head
	// rule turned a fit into a refusal in that pass.
	laneWait   string
	heldByHead bool
	// AIRA-370. blocked is the last pass's wait diagnosis (admit_diagnosis.go),
	// on the same terms: diagnosis only, written by the evaluator, read by the
	// snapshot.
	blocked admitBlocked
	// AIRA-413. historyKey is what the admission recorder (admit_observe.go) looks
	// the job's peak history up by, nil when nothing is recorded. No admission
	// decision reads it.
	historyKey *admitHistoryKey
	// AIRA-434. run is the job's run-time estimate, taken once at enqueue from the
	// history admission had already read. Published by the listing only.
	run runner.ConfineRunInfo
	// repo is the launcher's repository identity, for the queued-by-session count.
	repo string

	// S8 (restart/anchor state — design §3 compare-and-release, §4 restart).
	//
	// anchor is the connection that CURRENTLY owns this lease (design §3 Inv 4): a
	// lease is released ONLY by the EOF of its current-anchor connection. Each
	// (re-)anchor through anchorLeaseLocked OVERWRITES it under queue.mu, so a
	// re-declare on a new connection makes a stale old connection's later EOF a
	// no-op — releaseAdmitWaiterLockedAnchored discharges only when the releasing
	// connection still IS the anchor. The compare is direct identity on the live
	// net.Conn the handler holds for the lease's whole lifetime: a handler never
	// releases a conn it is not still holding, so an equal-or-recycled value cannot
	// arise, and there is NO separate "which generation am I" value for the
	// releasing connection to capture in a second critical section. (A monotone
	// generation — bumped on re-anchor, captured by each connection for its later
	// release — was the builder's first cut; Fable found it reintroduced the very
	// lost-lease race it meant to close, because the capture and the bump were
	// separate critical sections. Conn identity is the plan's own wording,
	// "discharge only if anchor==thisConn", and has no capture window.)
	//
	// clientPID / processStartTick are the peer's pid and /proc start-tick, read
	// from the connection at anchor time (zero when the peer credential is unreadable,
	// e.g. a net.Pipe test connection with no injected credential seam). They are the
	// lease's holder: only the same pid and start tick may re-anchor it (AIRA-417).
	anchor           net.Conn
	clientPID        int
	processStartTick uint64

	// Cached parsed scope/parent metadata to avoid repeated ParseConfineScopeID
	// calls in hot admission loops (protected by queue.mu).
	parsedScopeID     string
	parsedName        string
	parsedPID         int
	parsedOwner       string
	parsedOK          bool
	parsedParentID    string
	parsedParentOwner string
}

func (w *admitWaiter) scopeMeta() (name string, pid int, owner string, ok bool) {
	if w == nil || w.scopeID == "" {
		return "", 0, "", false
	}
	if w.parsedScopeID != w.scopeID {
		w.parsedScopeID = w.scopeID
		w.parsedName, w.parsedPID, _, w.parsedOwner, w.parsedOK = runner.ParseConfineScopeID(w.scopeID)
	}
	return w.parsedName, w.parsedPID, w.parsedOwner, w.parsedOK
}

func (w *admitWaiter) parentOwner() string {
	if w == nil || w.parentScopeID == "" {
		return ""
	}
	if w.parsedParentID != w.parentScopeID {
		w.parsedParentID = w.parentScopeID
		_, _, _, owner, ok := runner.ParseConfineScopeID(w.parentScopeID)
		if ok {
			w.parsedParentOwner = owner
		} else {
			w.parsedParentOwner = ""
		}
	}
	return w.parsedParentOwner
}

// ledgerCharge is what this waiter contributes to queue.outstanding: its
// DECLARED reserve, for the whole lifetime of the lease. The admission model is
// declared-only (there is no live-usage tracking) -- over-declaring is a caller
// error, and the peak-RSS estimate sizes the declared reserve for a known
// command. queue.mu must be held.
//
// Every ledger site goes through this -- rederiveLedgerLocked's sum after each
// grant and release, and admitSliceSnapshotFor's sums -- so
// "outstanding == sum of ledgerCharge over granted && accounted waiters" is one
// statement about one function, not an agreement between call sites that must
// be maintained by hand.
//
// AIRA-324. The booking is charge when charge is set and below reserve (a
// discounted operator pin, or a --resize), else reserve. It can never exceed
// reserve, so a malformed charge can only fall back to today's booking.
func (w *admitWaiter) ledgerCharge() int64 {
	if w == nil {
		return 0
	}
	if w.charge > 0 && w.charge < w.reserve {
		return w.charge
	}
	return w.reserve
}

// discounted reports whether this waiter is booked below its reserve. For a
// QUEUED waiter that can only be the AIRA-324 discount (a resize needs a granted
// lease), which is what the physical-fit rule keys on. queue.mu must be held.
func (w *admitWaiter) discounted() bool {
	return w != nil && w.ledgerCharge() < w.reserve
}

// rederiveLedgerLocked recomputes the queue's ledger caches from its waiters.
// queue.mu must be held.
func rederiveLedgerLocked(queue *sliceQueue) (outstanding int64, cpu int64, vram int64, jobs int) {
	supervisorJobs := 0
	overbooked := int64(0)
	for _, waiter := range queue.waiters {
		if waiter == nil || waiter.state != admitGranted || !waiter.accounted {
			continue
		}
		outstanding += waiter.ledgerCharge()
		cpu = addClamp(cpu, waiter.cpu)
		if waiter.cpuOverbooked {
			overbooked = addClamp(overbooked, waiter.cpu)
		}
		vram = addClamp(vram, waiter.vram)
		jobs++
		if !waiter.isSubReservation() {
			supervisorJobs++
		}
	}
	queue.supervisorJobs = supervisorJobs
	queue.cpuOverbooked = overbooked
	return outstanding, cpu, vram, jobs
}

// exclusiveActive reports whether this waiter currently asserts exclusivity.
//
// The two states are named explicitly rather than spelled `!= admitReleased`,
// and that is load-bearing in both uses (the derived drain/hold predicates, and
// enqueueAdmitInternal's single-exclusive refusal). A REJECTED waiter — timed
// out, or aborted by the unestablished-emptiness rule — whose handler has not yet
// returned to run its deferred release would otherwise keep asserting
// exclusivity. In the refusal path that would reject every future exclusive
// request on the slice until a daemon restart: an unbounded feature-level wedge,
// reintroduced by the very guard meant to simplify things.
func (w *admitWaiter) exclusiveActive() bool {
	return w != nil && w.exclusive && (w.state == admitQueued || w.state == admitGranted)
}

// isSubReservation reports whether this waiter is an already-running job's
// internal sub-reservation rather than new job-level work. See parentScopeID.
func (w *admitWaiter) isSubReservation() bool {
	return w != nil && w.parentScopeID != ""
}

// fairShareOwner extracts the attested session owner from canonical scope IDs
// (w.scopeID or, for sub-reservations without an owner tail, w.parentScopeID),
// never reading unattested w.owner (preserving AIRA-381 I6).
func fairShareOwner(w *admitWaiter) string {
	if w == nil {
		return ""
	}
	if _, _, owner, ok := w.scopeMeta(); ok && owner != "" {
		return owner
	}
	if w.isSubReservation() {
		return w.parentOwner()
	}
	return ""
}

// admitAgeStep is the monotonic anti-starvation aging quantum: every
// admitAgeStep of wait time decays a waiter's fair-share round by 1, and every
// 2 steps (20m default) promotes a non-pushed waiter upward by one tier (never
// above `--front` pushed jobs). Var so tests can override or drive with a fake
// clock.
var admitAgeStep = 10 * time.Minute

func admitAgeSteps(enqueued, now time.Time) int {
	if admitAgeStep <= 0 || enqueued.IsZero() || enqueued.Equal(time.Unix(0, 0)) || now.IsZero() || !now.After(enqueued) {
		return 0
	}
	return int(now.Sub(enqueued) / admitAgeStep)
}

func waiterAgedPast(waiter *admitWaiter, now time.Time, threshold time.Duration) bool {
	if waiter == nil || threshold <= 0 || waiter.enqueued.IsZero() || waiter.enqueued.Equal(time.Unix(0, 0)) || now.IsZero() {
		return false
	}
	return now.Sub(waiter.enqueued) > threshold
}

// admitOrderLocked computes the admission evaluation order:
//  1. pushed waiters (`--front`), latest push first;
//  2. session tier (runner.SessionTiers, best first) x job priority (`--priority high` > normal),
//     with monotonic anti-starvation aging (1 tier promotion per 2*admitAgeStep,
//     never above pushed jobs) and fair-share ordering by active owner weight
//     decayed by ageSteps so older waiters cannot oscillate backwards behind
//     newer arrivals.
func admitOrderLocked(queue *sliceQueue, tiers map[string]runner.SessionTier, now time.Time) []*admitWaiter {
	var pushed []*admitWaiter
	buckets := make([][]*admitWaiter, 2*len(runner.SessionTiers()))
	activeWeight := map[string]int{}
	for _, waiter := range queue.waiters {
		if waiter == nil {
			continue
		}
		if waiter.state == admitGranted && waiter.accounted {
			if owner := fairShareOwner(waiter); owner != "" {
				weight := int(waiter.cpu)
				if weight < 1 {
					weight = 1
				}
				activeWeight[owner] += weight
			}
			continue
		}
		if waiter.state != admitQueued {
			continue
		}
		if waiter.pushSeq > 0 {
			pushed = append(pushed, waiter)
			continue
		}
		bucket := 2 * waiterTier(waiter, tiers).Rank()
		if !waiter.high {
			bucket++
		}
		if promote := 2 * (admitAgeSteps(waiter.enqueued, now) / 2); promote > 0 {
			bucket -= promote
			if bucket < 0 {
				bucket = 0
			}
		}
		buckets[bucket] = append(buckets[bucket], waiter)
	}
	sortPushedLatestFirst(pushed)
	for _, bucket := range buckets {
		sortBucketFairShare(bucket, activeWeight, now)
		pushed = append(pushed, bucket...)
	}
	return pushed
}

type fairShareKey struct {
	waiter        *admitWaiter
	round         int
	firstOwnerSeq int64
}

func sortBucketFairShare(bucket []*admitWaiter, activeWeight map[string]int, now time.Time) {
	if len(bucket) <= 1 {
		return
	}
	keys := make([]fairShareKey, len(bucket))
	firstSeqByOwner := map[string]int64{}
	queuedByOwner := map[string]int{}
	for i, waiter := range bucket {
		owner := fairShareOwner(waiter)
		if owner == "" {
			keys[i] = fairShareKey{waiter: waiter, round: 0, firstOwnerSeq: waiter.seq}
			continue
		}
		firstSeq, seen := firstSeqByOwner[owner]
		if !seen {
			firstSeq = waiter.seq
			firstSeqByOwner[owner] = firstSeq
		}
		k := queuedByOwner[owner]
		queuedByOwner[owner] = k + 1
		effectiveRound := activeWeight[owner] + k - admitAgeSteps(waiter.enqueued, now)
		if effectiveRound < 0 {
			effectiveRound = 0
		}
		keys[i] = fairShareKey{
			waiter:        waiter,
			round:         effectiveRound,
			firstOwnerSeq: firstSeq,
		}
	}
	slices.SortFunc(keys, func(a, b fairShareKey) int {
		if a.round != b.round {
			if a.round < b.round {
				return -1
			}
			return 1
		}
		if a.firstOwnerSeq != b.firstOwnerSeq {
			if a.firstOwnerSeq < b.firstOwnerSeq {
				return -1
			}
			return 1
		}
		if a.waiter.seq < b.waiter.seq {
			return -1
		}
		if a.waiter.seq > b.waiter.seq {
			return 1
		}
		return 0
	})
	for i, key := range keys {
		bucket[i] = key.waiter
	}
}

func sortPushedLatestFirst(pushed []*admitWaiter) {
	if len(pushed) <= 1 {
		return
	}
	slices.SortFunc(pushed, func(a, b *admitWaiter) int {
		if a.pushSeq > b.pushSeq {
			return -1
		}
		if a.pushSeq < b.pushSeq {
			return 1
		}
		return 0
	})
}

// admitBypassBudget is the AIRA-307 budget of a head: half its own requested
// reserve, the owner's decision of 2026-10-13. Counted in RAM bytes for every
// head, including one refused on CPU or VRAM — a documented proxy, the same
// RAM-only simplification lastGrantable already makes.
//
// AIRA-324: in LEDGER (charge) bytes, as head.bypassed is accumulated, so a
// discounted head's budget is half its booking, not half its pin.
func admitBypassBudget(head *admitWaiter) int64 {
	if head == nil || head.ledgerCharge() <= 0 {
		return 0
	}
	return head.ledgerCharge() / 2
}

// exclusiveGate is the derived drain/hold state of one queue, recomputed under
// queue.mu on every evaluator pass and never stored between passes.
type exclusiveGate struct {
	holder   *admitWaiter
	draining *admitWaiter
}

// exclusiveGateLocked derives the gate. queue.mu must be held.
//
// At most one waiter can match either slot, because enqueueAdmitInternal refuses
// a second exclusive request while one is active — so this cannot silently pick
// an arbitrary one of several.
func exclusiveGateLocked(queue *sliceQueue) exclusiveGate {
	var gate exclusiveGate
	for _, waiter := range queue.waiters {
		if !waiter.exclusiveActive() {
			continue
		}
		if waiter.state == admitGranted {
			if gate.holder == nil {
				gate.holder = waiter
			}
			continue
		}
		if gate.draining == nil {
			gate.draining = waiter
		}
	}
	return gate
}

// belongsToHolder reports whether waiter W is the exclusive holder or was
// launched from inside it (carrying its token). Used both for the admission gate
// and, via the scope-id, for the worker-admit gate. queue.mu must be held.
func (g exclusiveGate) belongsToHolder(waiter *admitWaiter) bool {
	if g.holder == nil || waiter == nil {
		return false
	}
	return waiter == g.holder || (waiter.exclusiveHolder != "" && waiter.exclusiveHolder == g.holder.scopeID)
}

// holderScopeIDs is the set of scope ids that count as the holder's own work:
// the holder itself plus every granted waiter carrying its token (a nested `aira
// confine` launched from inside the benchmark). queue.mu must be held.
func (g exclusiveGate) holderScopeIDs(queue *sliceQueue) map[string]struct{} {
	ids := make(map[string]struct{}, 2)
	if g.holder == nil {
		return ids
	}
	if g.holder.scopeID != "" {
		ids[g.holder.scopeID] = struct{}{}
	}
	for _, waiter := range queue.waiters {
		if waiter == nil || waiter.state != admitGranted || waiter.scopeID == "" {
			continue
		}
		if waiter.exclusiveHolder != "" && waiter.exclusiveHolder == g.holder.scopeID {
			ids[waiter.scopeID] = struct{}{}
		}
	}
	return ids
}

// sliceProvablyEmpty reports whether the slice holds no other admitted job:
// Σleases == 0, i.e. no granted && accounted waiter. queue.mu must be held.
//
// S14 rewired this from a cgroup-scan reading (the deleted subtree-population
// counters) to the signed ledger. Emptiness is now exactly "the daemon
// holds no lease for this slice", derived from the same connection-held ledger
// `available = ceiling − Σleases` is (design §2/§3). outstandingJobs is
// rederiveLedgerLocked's count of granted && accounted waiters, so this equals
// Σleases == 0 verbatim: a grant sets state == admitGranted and accounted == true
// together (nothing ever sets accounted false on a granted waiter), so the count
// can never lag the leases it describes.
//
// ACCEPTED COVERAGE GAP (D5 — owner 2026-09-11, accepted rather than engineered
// around). Emptiness is a claim about LEASES, never about resident RAM:
//
//   - An orphaned RAM holder that lost its lease — a SIGKILLed supervisor whose
//     worker reparents and survives (design §3) — reads as empty here, so
//     `--exclusive` could be granted beside it. Bounded, not airtight: oom.group
//     fires on memory pressure, not supervisor death, so the MemAvailable
//     watchdog and per-scope OOM backstop are the only net, bounded by the
//     orphan's lifetime (design §3, §11).
//   - Anything not admitted through AIRA at all — a process placed in the slice
//     by hand, or a Docker container under /system.slice/docker-<id>.scope — is
//     outside the ledger by construction. `--exclusive`'s own help text says so;
//     exclusivity is never a claim about those.
//
// This is a deliberate LOOSENING from the pre-S14 scan reading, which could see a
// running scope that held no lease (a post-restart survivor before it
// re-declared) and refuse exclusivity beside it. Under the socket-liveness model
// a survivor re-declares and re-anchors its lease inside the restart freeze
// (design §4), so the ledger counts it; the only residue is the orphan gap above.
func sliceProvablyEmpty(queue *sliceQueue) bool {
	return queue.outstandingJobs == 0
}

// AIRA-149. The contention lattice, and the ONE reading that writes it.
// Diagnosis only: nothing here takes part in any admission or grant decision,
// and this file's readings are consumed, never computed or altered.
//
// The lattice is MONOTONE and joined with max(), which is the whole transition
// rule:
//
//	observed > none-observed > unset (renders `unevaluated`)
//
// so `observed` is sticky (a wait spent behind a real job is reported as such
// even if the slice is empty when the timer fires), and `none-observed`
// survives only when no pass observed another job.
const (
	contentionUnset        = 0
	contentionNoneObserved = 1
	contentionObserved     = 3
)

// admitContentionToken renders a latched reading as its wire token. An
// UNSET latch -- a waiter no pass ever evaluated -- is `unevaluated`, never
// "nothing was in the way": absence of a reading is not a reading.
func admitContentionToken(contention int) string {
	switch contention {
	case contentionObserved:
		return "observed"
	case contentionNoneObserved:
		return "none-observed"
	default:
		return "unevaluated"
	}
}

// joinContentionLocked raises this waiter's latch to at most the given reading.
// queue.mu must be held.
func (w *admitWaiter) joinContentionLocked(reading int) {
	if w != nil && reading > w.contention {
		w.contention = reading
	}
}

// noteGrantableLocked records the capacity the gate just computed for this
// waiter. queue.mu must be held. Written only where `available` was actually
// computed, so an absent value means "no pass ever measured this".
func (w *admitWaiter) noteGrantableLocked(available int64) {
	if w == nil {
		return
	}
	value := available
	w.lastGrantable = &value
}

// soloReadingLocked is the emptiness reading for ONE refusal pass, feeding the
// AIRA-149 contention diagnosis. queue.mu must be held.
//
// It reads the same ledger emptiness (sliceProvablyEmpty == Σleases == 0) the
// exclusive gate does. S14 removed the cgroup scan, so there is no longer an
// "emptiness the daemon could not establish" case: the ledger is always readable
// under queue.mu, so this returns observed or none-observed and never
// unevaluated. (A waiter no pass ever evaluated still renders `unevaluated`
// through its UNSET latch — a different absence, upstream of this reading.)
//
// Job counts, not bytes: a residual page in the slice is NOT another job, which
// is exactly the misdiagnosis AIRA-149 is about (the measured case had
// current=4096 with zero jobs).
func soloReadingLocked(queue *sliceQueue, queuedAhead int) int {
	if !sliceProvablyEmpty(queue) {
		return contentionObserved
	}
	// AHEAD is the load-bearing word. queuedAhead counts still-queued waiters
	// already examined in THIS pass, i.e. genuinely ahead of this request; a
	// waiter granted earlier in the same pass has already incremented
	// outstandingJobs, so sliceProvablyEmpty catches it.
	if queuedAhead > 0 {
		return contentionObserved
	}
	return contentionNoneObserved
}

// exclusiveGateStateLocked renders the queue's exclusive state as its wire
// token, or "" when no exclusivity is active. queue.mu must be held. The empty
// string is an honest absence — derived from the same waiter list as everything
// else — never "unknown".
func exclusiveGateStateLocked(queue *sliceQueue) string {
	gate := exclusiveGateLocked(queue)
	if gate.holder != nil {
		return admitExclusiveHeld
	}
	if gate.draining != nil {
		return admitExclusiveDraining
	}
	return ""
}

// confineScopeDirName maps a scope id to its cgroup directory name. Defined once
// so the worker-admit gate and the scanner cannot disagree about the mapping.
func confineScopeDirName(scopeID string) string {
	return ".aira-" + scopeID
}

// S15 deleted the bespoke exclusiveDeniesWorkerAdmit gate. A worker is now an
// ordinary sub-reservation lease on the unified ledger (parentScopeID = the suite
// scope-id, from the explicit parent_scope_id wire field), so the shared exclusivity
// gate handles it:
// exclusiveGate.blocks exempts a sub-reservation from a DRAIN unconditionally and
// from a HOLD when its parent is the holder's own work — the exact behaviour this
// gate provided, now expressed once for every lease rather than duplicated.

// blocks reports whether the exclusivity gate requires this queued waiter to
// stay queued. queue.mu must be held.
//
// It never grants anything: a false return only means exclusivity has no
// objection, after which the waiter still faces every pre-existing check.
func (g exclusiveGate) blocks(queue *sliceQueue, waiter *admitWaiter) bool {
	if g.holder == nil && g.draining == nil {
		return false
	}
	// A SUB-RESERVATION is an already-running job's internal progress, not new
	// work entering the slice. Blocking these is what would stop a drain from
	// ever converging: every per-test reservation of every running --delegate-ram
	// suite would stall for its full wait and then run UNCHARGED, so those suites
	// could not finish, so the slice could not drain.
	if waiter.isSubReservation() {
		if g.holder == nil {
			// Draining only: exempt unconditionally.
			return false
		}
		// Held: only the holder's own sub-reservations pass, which is what lets
		// `--exclusive --delegate-ram -- pytest` reserve for its own tests.
		_, own := g.holderScopeIDs(queue)[waiter.parentScopeID]
		return !own
	}
	if g.holder != nil {
		return !g.belongsToHolder(waiter)
	}
	// Draining. Only the drain head may proceed, and only onto a slice whose
	// emptiness the daemon can positively establish (excluding service scopes
	// when the drainer opted into allow_services).
	if waiter != g.draining {
		return true
	}
	ready, _ := exclusiveDrainCheckLocked(queue, waiter.allowServices)
	return !ready
}

// exclusiveDrainCheckLocked reports whether the slice is drained for an
// exclusive waiter (ignoring service scopes when allowServices is true) and how
// many active service scopes were excluded. queue.mu must be held.
func exclusiveDrainCheckLocked(queue *sliceQueue, allowServices bool) (ready bool, excludedServices int) {
	if !allowServices {
		return sliceProvablyEmpty(queue), 0
	}
	for _, w := range queue.waiters {
		if w == nil || w.state != admitGranted || !w.accounted {
			continue
		}
		if w.service {
			excludedServices++
			continue
		}
		return false, 0
	}
	return true, excludedServices
}

type sliceQueue struct {
	mu      sync.Mutex
	path    string
	waiters []*admitWaiter
	// outstanding / cpuOutstanding / outstandingJobs are a DERIVED CACHE of the
	// ledger, not a running total: their only writer is rederiveLedgerLocked, called
	// after every grant and release to re-sum over the granted && accounted waiters
	// (design §2, `available = ceiling - Σleases`). Never mutate them directly;
	// change the waiter set and re-derive.
	//
	// S5. cpuOutstanding is the PER-SLICE CPU sum (Σ lease cores), the second ledger
	// resource beside RAM's `outstanding`, maintained and consulted exactly as RAM
	// is. CPU is treated PER SLICE — this asserts ONE slice (aira.slice) in practice
	// (D1, resolved to per-slice). Cores are a machine-wide resource; if multiple
	// concurrent slices are ever introduced, CPU accounting must become machine-wide
	// (sum across slices) — revisit then. Per-slice keeps it parallel to RAM and
	// makes cross-slice ledger-clobber unrepresentable.
	outstanding     int64
	cpuOutstanding  int64
	vramOutstanding int64
	outstandingJobs int
	supervisorJobs  int
	// AIRA-438. cpuOverbooked is the part of cpuOutstanding held by leases the
	// small-job lane granted beyond the CPU slot ceiling. Same single writer. Every
	// ordinary CPU decision reads cpuOrdinary(), never cpuOutstanding.
	cpuOverbooked int64
	seq           int64
	kick          chan struct{}
	stop          chan struct{}
	stopOnce      sync.Once
	// stopped is closed by runEvaluator as it exits, so a caller can establish
	// that the goroutine is GONE rather than merely asked to stop.
	//
	// It exists for the tests, and the reason is a real invariant rather than
	// convenience: in production this queue's own goroutine is the sole caller of
	// evaluateAdmitQueue (the single-writer property its state relies on). A test
	// that drove passes directly while that goroutine was still live would race
	// that writer, so it must be able to retire the goroutine and know when.
	stopped chan struct{}
	poll    time.Duration
	server  *Server

	// AIRA-247. failfastTripped latches once a --fail-fast task in this slice has
	// failed: while set, evaluateAdmitQueue rejects every QUEUED waiter with
	// E_ADMIT_FAILFAST_TRIPPED and grants nothing (the "no new tasks admitted"
	// half; running jobs are torn down separately by the SIGUSR1 sweep). Written
	// under queue.mu. It is the durable latch (AIRA-228): the one queue outlives
	// the population the sweep empties, so a late leg is still refused. Only ever
	// SET; a ci-shim daemon is ephemeral per CI run, so it is never cleared.
	failfastTripped bool

	// AIRA-59 fairness-freeze duty cycle, held as a SINGLE anchor instant so the
	// phase is DERIVED, never stored: idle while zero, hold for maxHold after it,
	// idle again after.
	//
	// AIRA-307 changed WHAT the hold does and WHEN it arms, not its
	// representation. A head's AIRA-307 budget (half its reserve) is what lets
	// smaller jobs past it; the hold is the STRICT protection once that budget is
	// spent. The arm fires when the budget first withholds a grant that fits
	// (before AIRA-307: when a head past the 1-minute backfill grace was first
	// refused; that grace is deleted, the budget replaces it in bytes). The
	// maxHold-long YIELD window is deleted too: the completed-cycle clear below
	// makes the first pass after a hold exactly ONE backfilling pass, which is now
	// the whole time backstop. Replaying the 2026-10-12 incident showed a 2-minute
	// unrestricted yield refilled the slice from the backlog and starved the
	// 12 GiB heads it was meant to protect.
	//
	// There are exactly THREE writes, and none can lengthen a hold:
	//   1. the arm, guarded by derived phase == idle;
	//   2. the completed-cycle clear, taken ONLY when the derived phase is already
	//      idle (the hold is over), which forces one backfilling pass before the
	//      next arm. Because it fires only from derived-idle it can shorten the
	//      gap between cycles, never extend a freeze;
	//   3. the drain reset in afterAdmitRelease (AIRA-228), taken ONLY once the
	//      last waiter has left, so it can end a hold early but only when there
	//      is nobody left for the hold to protect.
	//
	// A PUSHED head (AIRA-309) never arms and is never covered by the backstop:
	// nothing but another push goes ahead of it.
	//
	// That representation is load-bearing, not stylistic. With a stored phase plus
	// a mutable deadline, three separate defects were expressible and had to be
	// forbidden in prose: renewing an active hold every pass (freeze becomes
	// permanent one tick at a time), clearing the phase when the head happens to
	// fit, and re-anchoring on holder change — each of which silently restores the
	// ~100% freeze this bounds. Derived from one anchor, none of them can be
	// written. The phase is QUEUE-LEVEL and independent of which waiter is
	// protected: anchoring to a holder let a stream of unfittable heads (staggered
	// merge-gates, or the retry loop AIRA-58 forced on callers) each claim a fresh
	// full hold.
	//
	// Lifetime note: this anchor lives only as long as the queue's POPULATION:
	// afterAdmitRelease clears it (with freezeHolderSeq and freezeLogged) once the
	// last waiter has left. A hold cut short by quiescence is not a
	// fairness leak — an empty queue has nobody to starve.
	freezeArmedAt   time.Time
	freezeHolderSeq int64            // diagnostics only; never affects timing
	freezeLogged    admitFreezePhase // last phase logged, so logs are transitions
}

// admitFreezePhaseAt derives the duty-cycle phase from the anchor instant: hold
// for [armed, armed+maxHold), idle otherwise. Held separate and pure so it is
// directly testable and so no caller can invent another state. maxHold <= 0
// means the duty cycle is disabled entirely.
//
// It never returns admitFreezeYield (AIRA-307 deleted the maxHold-long yield
// window). Yield survives only as the evaluator's PASS-LOCAL value for the one
// backfilling pass the completed-cycle clear forces.
func admitFreezePhaseAt(armedAt, now time.Time, maxHold time.Duration) admitFreezePhase {
	if maxHold <= 0 || armedAt.IsZero() {
		return admitFreezeIdle
	}
	if now.Sub(armedAt) < maxHold {
		// Includes a negative elapsed (clock moved backwards): treat as
		// just-armed rather than silently skipping the protective hold.
		return admitFreezeHold
	}
	return admitFreezeIdle
}

type admitFreezePhase uint8

const (
	admitFreezeIdle admitFreezePhase = iota
	admitFreezeHold
	admitFreezeYield
)

func (p admitFreezePhase) String() string {
	switch p {
	case admitFreezeHold:
		return "hold"
	case admitFreezeYield:
		return "yield"
	default:
		return "idle"
	}
}

var sliceMemoryStatDegradeOnce sync.Once

// AdmitResponse is the one grant payload sent before the daemon holds the
// connection as the reservation lease.
type AdmitResponse struct {
	State    string `json:"state"`
	Reason   string `json:"reason,omitempty"`
	WaitedMS int64  `json:"waited_ms"`
	Reserve  int64  `json:"reserve"`
	// S5. Cpu echoes the granted CPU-core reservation the ledger charged. Purely
	// informational (the client applies no cpu.max); it keeps the grant wire
	// symmetric with the {ram, cpu} request vector. omitempty, so a 0-core grant
	// carries no field and older readers are unaffected.
	Cpu   int64  `json:"cpu,omitempty"`
	Basis string `json:"basis"`
	// AIRA-324. Charge is the ledger booking when it is below Reserve (a
	// discounted operator pin in enforce mode), and ABSENT otherwise, so every
	// grant that is not discounted is byte-identical to before. Reserve stays the
	// pin, which the client writes as the scope memory.max: the cap is unchanged.
	// An older client ignores the field (json.Unmarshal drops unknown keys).
	Charge int64 `json:"charge,omitempty"`
	// AIRA-384. LearnedWorkerOverheadBytes is clamp(1.25 * max_clean_anon_peak, 256 MiB, 2 GiB)
	// from pytest-worker history for (repo, cwd) on --delegate-ram parent grants.
	LearnedWorkerOverheadBytes int64 `json:"learned_worker_overhead_bytes,omitempty"`
	// ExclusiveExcludedServices records how many active --service scopes were
	// running on the slice when an --exclusive --allow-services drain was granted.
	ExclusiveExcludedServices int `json:"exclusive_excluded_services,omitempty"`
	// AIRA-438. CPUOverbooked is true for a job the small-job lane started beyond
	// the CPU slot ceiling; the client prints it in the trailer (`slot=overbooked`).
	CPUOverbooked bool `json:"cpu_overbooked,omitempty"`
}

type admitRequest struct {
	slice   string
	reserve int64
	// S5. cpu is the declared CPU-core reservation, the second ledger resource. It
	// is optional on the wire (absent → 0; a lease that declares no cores is charged
	// none — the confine client sends DefaultConfineCPUCores). A value that exceeds
	// R×NumCPU is impossible on this box and is refused fail-fast in admitConnection
	// before any enqueue (design §7 "RequestInvalid").
	cpu       int64
	hasCPU    bool
	cpuPinned bool
	// AIRA-449. baseCPU is what a lease admitted at 0 slots because its history says
	// idle may book again when auto-resize measures it busy; 0 for every other lease.
	// resolveAdmitCPU sets it.
	baseCPU   int64
	timeoutMS int64
	// AIRA-268. vram is the declared GPU-VRAM reservation, the third ledger
	// resource. OPTIONAL on the wire (absent → 0, not a GPU job, ungated). Only
	// STRUCTURAL validation at parse (non-negative); the "exceeds the configured
	// budget" and "GPU unreadable" refusals are decided at enqueue where the
	// ceiling seam is, exactly as cpu's ceiling is checked in admitConnection.
	vram    int64
	maxWait int64
	// nonBlocking is set when max_wait_ms is present on the wire AND equals 0 (design
	// §6 non-blocking mode): the request does not wait — a zero deadline returns the
	// current snapshot at once. Ordinary blocking waits have no daemon-side timeout
	// (only grant, daemon stop, or client disconnect ends them); `--exclusive`
	// drains enforce admitExclusiveWaitCeiling() so long-lived scopes cannot wedge
	// queued sessions indefinitely.
	nonBlocking bool
	signature   string
	commandKey  string
	repo        string
	cwd         string
	pinned      bool
	scopeID     string
	name        string
	owner       string
	exclusive   bool
	// AIRA-185. The holder's own free-text label for why the slice is held.
	// DIAGNOSTIC ONLY and already bounded by validateAdmitArgs.
	exclusiveReason string
	exclusiveHolder string
	parentScopeID   string
	// AIRA-340. high is the optional `priority` admit field: "high" sets it,
	// "normal" or absence leaves it false. Queue order only (see admitWaiter.high).
	high bool
	// AIRA-324. discountable is the optional `discountable` admit field (see
	// admitWaiter.discountable). The daemon never infers it from `pinned`, which
	// is also true for `aira run`, confine-reserve and container-raised reserves.
	discountable  bool
	service       bool
	allowServices bool

	// S8 (anchor). conn / clientPID / processStartTick / peerSameUID are resolved by
	// admitConnection from the connection BEFORE the enqueue lock and carried here so
	// enqueueAdmitInternal can anchor the lease (anchorLeaseLocked) atomically with the
	// idempotent SET. None is a wire field.
	//
	// peerSameUID is a BOOL, not a uid, and that is deliberate: its zero value (false)
	// fails the re-declare same-uid gate closed, so a build or test that never resolves
	// it cannot accidentally authorise a re-anchor — whereas a zero uid int equals
	// root's euid and would fail OPEN if anything ever ran as root. It is true only when
	// the SO_PEERCRED read succeeded AND the peer uid equals the daemon's euid.
	//
	// peerInParentJob fails closed the same way. serveReDeclare sets it, for a worker
	// scope only (redeclare_holder.go).
	conn             net.Conn
	clientPID        int
	processStartTick uint64
	peerSameUID      bool
	peerInParentJob  bool

	// S9. reDeclare marks the request as an ARDR re-declare (serveReDeclare), NOT a
	// fresh admit. It changes exactly ONE thing in enqueueAdmitInternal: when the lease
	// is ABSENT it ESTABLISHES it granted (the crash-restart-no-dump case, design §4)
	// instead of inserting a fresh QUEUED waiter. The present-lease SET/re-anchor is
	// identical either way, so a plain dup-scope admit (reDeclare false) stays
	// absent→queued — a genuine fresh admission — which is what keeps establish-granted
	// scoped to the re-declare entrypoint alone. Set only by enqueueReDeclare; no wire
	// field.
	reDeclare      bool
	statsLoaded    bool
	statsAttempted bool
	statsErr       error
	stats          runner.PeakRSSStats
	familyStats    runner.PeakRSSStats
}

type admitRejection struct {
	Required int64  `json:"required,omitempty"`
	Ceiling  int64  `json:"cap_minus_headroom"`
	Basis    string `json:"basis"`
	// AIRA-101. Set when the rejection happened while this slice was draining for
	// or held by an exclusive job, so a blocked operator can tell "a benchmark has
	// the slice" from ordinary saturation. Additive: Basis keeps its exact
	// "reject:saturated" spelling, which validRunnerAdmitRejection pins.
	Exclusive string `json:"exclusive,omitempty"`
	// BlockingScopes names the oldest running leases that prevented an
	// `--exclusive` drain from completing before its deadline (e.g.
	// "caddy-demo (102h)"). Additive, set on exclusive drain timeout.
	BlockingScopes []string `json:"blocking_scopes,omitempty"`

	// AIRA-149. DIAGNOSIS ONLY: neither field is consulted by any admission or
	// grant decision, and both are additive beside the pinned Basis spelling.
	//
	// Contention is the LATCHED three-valued reading of "was anything else ever
	// in the way", as one of "observed" / "none-observed" / "unevaluated". The
	// daemon always sets one of the three on this path, so an EMPTY value at the
	// client strictly means "not reported by this build" and lands on the
	// unchanged pre-AIRA-149 wording.
	//
	// Grantable is the checkedAvailable figure the capacity gate last computed
	// for THIS waiter. The pointer is load-bearing: `charge >= ceiling` yields a
	// genuine zero — "not one byte was grantable at the last evaluation" — and an
	// omitempty scalar would erase that real reading into "the daemon did not
	// report this", which is the exact conflation this change exists to remove.
	Contention string `json:"contention,omitempty"`
	Grantable  *int64 `json:"grantable_bytes,omitempty"`
}

func subtractFloor(value, subtract int64) int64 {
	if value <= 0 || subtract < 0 || subtract >= value {
		return 0
	}
	return value - subtract
}

func addClamp(a, b int64) int64 {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// pctClamp returns value*pct/100 without ever overflowing. It is a shared
// percentage helper (the oomsteer fullness band uses it).
//
// pct is capped at 100: a margin larger than the job's whole size is not a
// meaningful setting, and that cap is also what BOUNDS the overflow branch's
// error instead of leaving it merely non-negative. With pct <= 100,
// value/100*pct <= value, so the fallback cannot overflow either, and it
// under-reports the exact answer by a remainder strictly smaller than pct --
// tens of bytes on a gigabyte figure. Not exact, and the tests assert that
// bound rather than exactness. An earlier version returned MaxInt64/100*pct
// here, which is non-negative but roughly twelve times LARGER than the true
// answer: safe in direction, wrong as arithmetic, and invisible to a test that
// only checked the sign.
func pctClamp(value, pct int64) int64 {
	if value <= 0 || pct <= 0 {
		return 0
	}
	if pct > 100 {
		pct = 100
	}
	if value > math.MaxInt64/pct {
		return value / 100 * pct
	}
	return value * pct / 100
}

func addJobCountClamp(a, b int) int {
	maxInt := int(^uint(0) >> 1)
	if a < 0 || b < 0 || a > maxInt-b {
		return maxInt
	}
	return a + b
}

func (s *Server) admitSliceHeadroom(jobs int) int64 {
	if jobs < 0 {
		jobs = 0
	}
	base := s.admitSliceHeadroomBase
	perJob := s.admitSliceHeadroomSupervisor
	if base < 0 || perJob < 0 || jobs > 0 && perJob > (math.MaxInt64-base)/int64(jobs) {
		return math.MaxInt64
	}
	return base + int64(jobs)*perJob
}

func (s *Server) admitOutstandingJobs(path string) int {
	s.admitRegistryMu.Lock()
	queue := s.admitQueueEntryLocked(path)
	if queue == nil {
		s.admitRegistryMu.Unlock()
		return 0
	}
	queue.mu.Lock()
	jobs := queue.outstandingJobs
	queue.mu.Unlock()
	s.admitRegistryMu.Unlock()
	return jobs
}

// admitSliceSnapshot reads the ledger AND the queue diagnostics in ONE locked
// pass. Taking them in two rounds would let `confine --list` report a granted
// total and a queued count from different moments — a self-inconsistent picture
// in exactly the situation an operator reaches for it.
type admitSnapshot struct {
	outstanding     int64
	outstandingJobs int
	supervisorJobs  int
	queued          int
	phase           string
	present         bool

	// S13 (design §4 / AIRA-220 honesty). restartFrozen is whether the restart
	// new-admission freeze is active at the snapshot instant, taken in the same locked,
	// single-clock walk as `present`, so the GrantedEstablished honesty bit can read
	// FALSE while the granted total is still settling (survivors may still re-declare)
	// without a second, possibly-inconsistent read. (S13 removed the unanchoredLeases
	// count with the dump layer: no granted lease is ever unanchored now.)
	restartFrozen bool

	// AIRA-24. One waiter's own place in the queue, answered only when a
	// caller named its own scope id. queuePosition is 1-based and counts ONLY
	// queued waiters, in evaluation order (admitOrderLocked: pushed jobs first,
	// then enqueue order — AIRA-309); queuedAheadBytes
	// is the sum of the ledger BOOKINGS (ledgerCharge; AIRA-324: below the pin for
	// a discounted waiter) of the queued waiters ahead of it. Zero is
	// "no position established" — the scope id is not a queued waiter here
	// (granted, released, unknown, or never asked) — never "position zero".
	//
	// Derived in the same locked walk as `queued` so the pair cannot describe
	// two different instants, which is the whole reason admitSnapshot exists.
	queuePosition    int
	queuedAheadBytes int64
	// AIRA-308. The QUEUED waiters themselves, copied out in the same locked walk
	// that counts them, in evaluation order (AIRA-309) and bounded by
	// runner.ConfineQueuedRowLimit.
	// Scope-less waiters (per-test `confine-reserve` holds) carry no scope id to
	// decode a name and supervisor from, so they are counted in `queued` and
	// listed nowhere: len(queuedEntries) < queued is how a renderer sees that.
	queuedEntries []runner.ConfineQueuedEntry
	// queuedByOwner counts the whole queue, in evaluation order of first sight.
	queuedByOwner []runner.ConfineOwnerQueue
	// AIRA-186. That same waiter's OWN resolved reserve — `waiter.reserve`, the
	// figure its admission is gated on (AIRA-324: the PIN, which head feasibility
	// and the physical-fit rule test, even where its booking is discounted). Taken
	// at the SAME match, so "how much is ahead of me" and "how much am I asking
	// for" cannot come from two different instants.
	//
	// Zero is "not established", on the same discipline as the position.
	queuedReserveBytes int64

	// AIRA-68. outstandingJobs fuses TWO structurally different populations, while
	// `confine --list`'s table above the summary lists only SCOPES:
	//
	//   scopeJobs        connection-held `aira confine` jobs   -> a table row
	//   reservationJobs  connection-held `aira confine-reserve` reservations,
	//                    which create no cgroup scope at all   -> NO table row
	//
	// (A third population, S12-deleted: scan-adopted scopes. S11's reload +
	// re-declare re-seeds post-restart survivors as connection-held leases, so
	// they now count under scopeJobs.)
	//
	// So "N admitted jobs" is not comparable with the row count, and reading it
	// that way is precisely what produced AIRA-68's P0 misdiagnosis: 20 of 23
	// "admitted jobs" were healthy per-test reservations from a running
	// --delegate-ram pytest suite. The split is derived in the SAME locked pass as
	// the totals so the two can never describe different instants.
	scopeJobs        int
	scopeBytes       int64
	reservationJobs  int
	reservationBytes int64

	// AIRA-269. The VRAM ledger, captured in the SAME locked walk as the RAM/CPU
	// figures. vramOutstanding is queue.vramOutstanding (the re-derived Σ declared
	// --vram over granted+accounted leases). scopeVRAM maps each granted+accounted
	// SCOPED waiter's declared --vram (INCLUDING 0 = "declared no VRAM / not a GPU
	// job"), so every scope row gets an established VRAMBytes; scope-less
	// reservations fold into vramOutstanding only. Reconciliation: Σ scopeVRAM +
	// Σ(scope-less vram) == vramOutstanding, under the same admitGranted && accounted guard.
	vramOutstanding int64
	scopeVRAM       map[string]int64
	scopeCPU        map[string]int64

	// AIRA-101. The slice's exclusive state, derived in the SAME locked walk as
	// everything above so `confine --list` and a blocked launcher's progress line
	// can never render an exclusive holder alongside counts from another instant.
	//
	// exclusiveState is "" when nothing is exclusive. That is a POSITIVE fact —
	// the walk established it — not an unevaluated reading, and consumers must
	// render it as "none" rather than as unknown.
	exclusiveState   string
	exclusiveName    string
	exclusiveOwner   string
	exclusiveScopeID string
	// AIRA-185. The holder's own free-text reason, taken from the SAME waiter the
	// identity above came from so the label and the job it qualifies can never
	// come from different instants. Empty is a positive "none supplied".
	exclusiveReason string
	// exclusiveWaiting counts the queued waiters actually held up behind the
	// exclusive job. It excludes the exclusive waiter itself.
	exclusiveWaiting int
	// AIRA-119. How long the reported state has been in effect, taken from the
	// SAME waiter the identity above came from and the SAME clock reading as every
	// other age in this snapshot. Zero is an unestablished age, never "0s" — see
	// runner.ConfineExclusiveState.SinceMS for why the age is load-bearing rather
	// than decorative.
	exclusiveSinceMS int64

	// AIRA-108. One row per GRANTED, accounted, scope-less waiter — the population
	// reservationJobs/reservationBytes above can only count. Gathered in the same
	// pass and under the same lock as everything else here, so an operator can
	// never be shown rows from one instant beside totals from another.
	//
	// Held as VALUES copied out under the lock, never as *admitWaiter pointers:
	// sorting, capping and rendering all happen after the lock is dropped, and a
	// pointer would let a released waiter's fields be read unsynchronised.
	reservations []admitReservationRow

	// AIRA-191/AIRA-192. scope id -> the reserve this ledger charges that scope
	// RIGHT NOW: the connection-held waiters' ledgerCharge, the same quantity
	// scopeBytes sums. (Before S12 a second source, scan-adopted scopes'
	// reconstructed reserve, also fed this map; S12 deleted adoption, so the map
	// now carries only connection-held scopes.) Gathered in the same locked pass
	// as every total above, so rows and totals always describe one instant, and
	// reconciling: over one snapshot the values sum to scopeBytes.
	//
	// It is deliberately NOT the scope's memory.max. The AIRA-15 delegate
	// containment ceiling, sized many times the reserve, was retired when
	// `--delegate-ram` became an ordinary confine job (protocol.go, the dropped
	// scope_ceiling): a scope's memory.max is now its granted reserve, the pin
	// (confine_linux.go writes it from --memory-reserve or the grant). But the
	// ledger books a discounted pin (AIRA-324) or a resized lease (AIRA-312)
	// BELOW that pin, so memory.max can still exceed what this map carries;
	// scopePins below publishes the pin beside such a booking. (Publishing the old
	// containment ceiling is how `aira top` once drew 93 GiB of claims against a
	// 40 GiB ledger.)
	//
	// A scope ABSENT from the map is one this ledger charges nothing for and knows
	// nothing about; the wire renders that as unevaluated, never as a cap.
	//
	// Copied out as a fresh map, never a reference to queue state, for exactly the
	// reason reservations above are copied by value.
	scopeReserves map[string]int64
	// AIRA-324. scope id -> the lease's granted reserve, only for a lease the
	// ledger books BELOW it (see the snapshot walk). Same guard and same locked
	// walk as scopeReserves.
	scopePins map[string]int64

	// AIRA-350. The small-job lane, in the SAME locked walk, and only while the
	// lane is on (laneOn false leaves every field below zero, and the wire omits
	// them). laneUsed and laneJobs are S and J_s (smallLeasesLocked); scopeSmall
	// marks each granted scope that is a small lease; queuedLaneWait and
	// queuedHeldByHead are the matched queued waiter's last-pass diagnoses (the
	// AIRA-24 probe), taken at the same match as queuedReserveBytes.
	laneOn                bool
	laneCapacity          int64
	laneEffectiveCapacity int64
	laneJobMax            int64
	laneUsed              int64
	laneJobs              int
	scopeSmall            map[string]bool
	scopeService          map[string]bool
	scopeAutoResized      map[string]bool
	scopeRuns             map[string]runner.ConfineRunInfo
	queuedLaneWait        string
	queuedHeldByHead      bool
	// AIRA-370. The matched queued waiter's last-pass wait diagnosis (lane on or
	// off), taken at the same match; and the CPU slot ledger's booked total
	// (queue.cpuOutstanding) from the same locked walk as outstanding.
	queuedBlockedBy []string
	cpuOutstanding  int64
	// AIRA-438. The overbooked part of cpuOutstanding, and the scopes that hold it.
	cpuOverbooked      int64
	scopeCPUOverbooked map[string]bool
}

// boundedAdmitSignature bounds the DIAGNOSTIC copy of a client-supplied
// signature. See admitWaiter.signature for why this is required rather than
// cosmetic.
//
// The bound is on RUNES, and truncation is MARKED with an ellipsis, so a reader
// can always tell a real short signature from a clipped long one. Cutting on a
// rune boundary keeps the value valid UTF-8, which a byte slice would not: a
// JSON encoder turns a split rune into U+FFFD, so the wire would carry a
// corrupted string the operator could not match against a real test id.
//
// The ORIGINAL is untouched — admission reads request.signature — so nothing
// about which jobs are admitted, or at what reserve, changes here.
func boundedAdmitSignature(signature string) string {
	const limit = runner.ConfineReservationSignatureWireLimit
	count := 0
	for index := range signature {
		if count == limit {
			return signature[:index] + "…"
		}
		count++
	}
	return signature
}

// boundedAdmitReason bounds the DIAGNOSTIC copy of a client-supplied exclusive
// hold reason (AIRA-185), on exactly the terms boundedAdmitSignature bounds a
// signature and for the same availability reason: the admit protocol accepts a
// string of any length up to the 16 MiB frame, and an unbounded copy retained on
// a long-lived waiter would ride into every `confine --list` reply until the
// response exceeded MaxFrameBytes and the verb stopped working for every job on
// the slice.
//
// Surrounding whitespace is trimmed first, so a label that is only whitespace
// becomes the empty string — an ABSENT reason, which every renderer omits —
// rather than a blank clause claiming a purpose was given.
func boundedAdmitReason(reason string) string {
	trimmed := strings.TrimSpace(reason)
	const limit = runner.ConfineExclusiveReasonWireLimit
	count := 0
	for index := range trimmed {
		if count == limit {
			return trimmed[:index] + "…"
		}
		count++
	}
	return trimmed
}

// admitReservationRow is one scope-less reservation, copied out of a waiter
// under queue.mu.
type admitReservationRow struct {
	signature string
	reserve   int64
	heldMS    int64
}

// residualJobs and residualBytes cross-check the re-derived ledger cache
// (queue.outstanding / outstandingJobs, recomputed by rederiveLedgerLocked at
// the last grant or release) against an INDEPENDENT walk of queue.waiters taken
// in this snapshot (scopeJobs+reservationJobs, scopeBytes+reservationBytes).
// They are equal by construction: both count `admitGranted && accounted`
// waiters and sum the same ledgerCharge(), so a non-zero residual is a real
// defect — a grant or release that changed the waiter set without re-deriving,
// or a second hand-maintained mutation site added beside the one accessor — not
// noise.
//
// The two are reported INDEPENDENTLY and SIGNED. The single most plausible
// regression — a release path that removes a waiter but skips the re-derive, so
// outstanding keeps a discharged lease's bytes — is byte-only, and a job-only
// residual would report a perfectly consistent ledger while the slice silently
// filled. A negative residual (more discharged than was ever charged) is just
// as real a defect as a positive one and must never be floored away.
//
// What they do NOT detect: a stuck waiter that is consistently present in BOTH
// accountings — a lease held while its job has gone. S14 deleted the cgroup scan
// that used to surface that population as `vanished`; the socket-EOF release
// (design §3) and the physical-reap stale-lease backstop are the reclaim paths now.
func (snapshot admitSnapshot) residualJobs() int {
	return snapshot.outstandingJobs - (snapshot.scopeJobs + snapshot.reservationJobs)
}

func (snapshot admitSnapshot) residualBytes() int64 {
	return snapshot.outstanding - (snapshot.scopeBytes + snapshot.reservationBytes)
}

// admitSliceSnapshot is the aggregate read: no caller identity, so no
// per-waiter position is computed. Every existing caller wants exactly this.
//
// AIRA-381: it passes no session tiers. Its one production caller,
// admitQueueDiagnostics, reads the queued count and phase, both
// order-independent.
func (s *Server) admitSliceSnapshot(path string) admitSnapshot {
	return s.admitSliceSnapshotFor(path, "", nil)
}

// admitSliceSnapshotFor additionally locates ONE queued waiter by scope id
// (AIRA-24). queuedScopeID is only ever compared for equality against the
// scope ids the daemon itself minted into its waiter list, so an unknown or
// malformed value simply matches nothing and leaves the position unestablished.
// tiers is the session table the caller loaded (AIRA-381), so the rows,
// position and queued-ahead total follow the order the evaluator runs.
func (s *Server) admitSliceSnapshotFor(path, queuedScopeID string, tiers map[string]runner.SessionTier) admitSnapshot {
	phase := admitFreezeIdle.String()
	if s.admitFreezeMaxHold <= 0 {
		phase = "disabled"
	}
	s.admitRegistryMu.Lock()
	queue := s.admitQueueEntryLocked(path)
	if queue == nil {
		s.admitRegistryMu.Unlock()
		snapshot := admitSnapshot{phase: phase}
		if s.smallLaneOn() {
			snapshot.laneOn, snapshot.laneCapacity, snapshot.laneJobMax = true, s.smallLaneCap, s.smallLaneJobMax
		}
		return snapshot
	}
	queue.mu.Lock()
	if len(queue.waiters) == 0 {
		queue.mu.Unlock()
		s.admitRegistryMu.Unlock()
		snapshot := admitSnapshot{phase: phase}
		if s.smallLaneOn() {
			snapshot.laneOn, snapshot.laneCapacity, snapshot.laneJobMax = true, s.smallLaneCap, s.smallLaneJobMax
		}
		return snapshot
	}
	snapshot := admitSnapshot{
		outstanding: queue.outstanding, outstandingJobs: queue.outstandingJobs,
		cpuOutstanding: queue.cpuOutstanding, cpuOverbooked: queue.cpuOverbooked,
		phase: phase, present: true,
		scopeReserves:    make(map[string]int64, len(queue.waiters)),
		scopePins:        map[string]int64{},
		vramOutstanding:  queue.vramOutstanding,
		scopeVRAM:        make(map[string]int64, len(queue.waiters)),
		scopeCPU:         make(map[string]int64, len(queue.waiters)),
		scopeSmall:       map[string]bool{},
		scopeService:     map[string]bool{},
		scopeAutoResized: map[string]bool{},
		scopeRuns:        make(map[string]runner.ConfineRunInfo, len(queue.waiters)),

		scopeCPUOverbooked: map[string]bool{},
	}
	now := s.admitNowTime()
	snapshot.restartFrozen = s.restartFrozenAt(now)
	if s.smallLaneOn() {
		occ := smallLeasesLocked(queue, s.smallLaneJobMax, now)
		snapshot.laneOn, snapshot.laneCapacity, snapshot.laneJobMax = true, s.smallLaneCap, s.smallLaneJobMax
		snapshot.laneUsed, snapshot.laneJobs = occ.booked, occ.jobs
	}
	queuedBytes := int64(0)
	queuedByOwner := map[runner.ConfineOwnerQueue]int{}
	// AIRA-309. The QUEUED half is walked in EVALUATION order (admitOrderLocked),
	// so the position, the queued-ahead total and the AIRA-308 rows describe the
	// queue the evaluator actually runs — a pushed job is position 1.
	for _, waiter := range admitOrderLocked(queue, tiers, now) {
		snapshot.queued++
		// AIRA-24. The position is an index among QUEUED waiters only, so it
		// is taken here and nowhere else: counting granted or released
		// waiters would report a place in a line that no longer exists. The
		// first match wins — enqueueAdmitInternal refuses a second queued (or
		// rejected) waiter for a scope id (CodeProtocol) and re-anchors a granted
		// one in place rather than adding a waiter, so a second match is not
		// reachable.
		if queuedScopeID != "" && snapshot.queuePosition == 0 && waiter.scopeID == queuedScopeID {
			snapshot.queuePosition = snapshot.queued
			snapshot.queuedAheadBytes = queuedBytes
			// AIRA-186. Taken BEFORE queuedBytes absorbs this waiter's own
			// reserve, from the matched waiter and not from the running sum:
			// this is what THIS job is asking for, never what is ahead of it.
			//
			// AIRA-324: the RESERVE (the pin), not the booking. Its consumer
			// compares it with the ceiling (can this job ever be granted?) and with
			// the reserve the client sent (did the daemon resolve a different
			// number?), and both questions are about the pin.
			snapshot.queuedReserveBytes = waiter.reserve
			if snapshot.laneOn {
				snapshot.queuedLaneWait, snapshot.queuedHeldByHead = waiter.laneWait, waiter.heldByHead
			}
			snapshot.queuedBlockedBy = admitBlockedTokens(waiter.blocked, waiter.heldByHead)
		}
		// AIRA-324: what is AHEAD is counted in booking bytes, the quantity that
		// will occupy the ledger when those waiters are granted.
		queuedBytes = addClamp(queuedBytes, waiter.ledgerCharge())
		if _, _, owner, ok := waiter.scopeMeta(); ok && !waiter.isSubReservation() {
			key := runner.ConfineOwnerQueue{Owner: owner, Repo: waiter.repo}
			index, seen := queuedByOwner[key]
			if !seen {
				index = len(snapshot.queuedByOwner)
				queuedByOwner[key] = index
				snapshot.queuedByOwner = append(snapshot.queuedByOwner, key)
			}
			snapshot.queuedByOwner[index].Queued++
		}
		if waiter.scopeID != "" && len(snapshot.queuedEntries) < runner.ConfineQueuedRowLimit {
			// Values, never the waiter: the entry outlives queue.mu.
			entry := runner.ConfineQueuedEntry{
				ScopeID: waiter.scopeID, ReserveBytes: waiter.reserve, VRAMBytes: waiter.vram,
				Pushed: waiter.pushSeq > 0, High: waiter.high, Run: waiter.run,
			}
			if snapshot.laneOn {
				entry.LaneWait, entry.HeldByHead = waiter.laneWait, waiter.heldByHead
			}
			entry.BlockedBy = admitBlockedTokens(waiter.blocked, waiter.heldByHead)
			snapshot.queuedEntries = append(snapshot.queuedEntries, entry)
		}
	}
	for _, waiter := range queue.waiters {
		if waiter == nil || waiter.state == admitQueued {
			continue
		}
		// The classifier is scopeID and nothing else. name/owner cannot be used:
		// validateAdmitArgs requires the scope_id/name/owner tuple to be supplied
		// together, so they co-occur and would make the split look right while
		// classifying on the wrong fact.
		if waiter.state != admitGranted || !waiter.accounted {
			continue
		}
		if !waiter.isSubReservation() {
			snapshot.supervisorJobs++
		}
		// These three sum ledgerCharge(), the same quantity the ledger itself
		// carries. They must move with queue.outstanding or residualBytes() -- a
		// real lost/double-decrement detector surfaced by `confine --list` --
		// would report a fabricated ledger defect.
		if waiter.scopeID == "" {
			snapshot.reservationJobs++
			// Goes through ledgerCharge() rather than reading waiter.reserve
			// directly, so this stays equal to what queue.outstanding carries and
			// residualBytes() keeps meaning what it says -- every ledger site uses
			// the one accessor, keeping that a property of the code rather than a
			// coincidence to be rediscovered.
			snapshot.reservationBytes = addClamp(snapshot.reservationBytes, waiter.ledgerCharge())
			// AIRA-108. Name it, in the same pass. heldMS is derived from grantedAt
			// — the daemon's own record of the exact grant moment — and NOT from
			// `enqueued`, which would conflate ordinary admission-queue contention
			// with the hold this row exists to describe. A grantedAt that is somehow
			// unset or in the future reports 0 rather than a negative or fabricated
			// duration: an unestablished age, never a wrong one.
			held := int64(0)
			if !waiter.grantedAt.IsZero() {
				if elapsed := now.Sub(waiter.grantedAt); elapsed > 0 {
					held = elapsed.Milliseconds()
				}
			}
			snapshot.reservations = append(snapshot.reservations, admitReservationRow{
				signature: waiter.signature, reserve: waiter.ledgerCharge(), heldMS: held,
			})
			continue
		}
		snapshot.scopeJobs++
		snapshot.scopeBytes = addClamp(snapshot.scopeBytes, waiter.ledgerCharge())
		// AIRA-191/AIRA-192. The same charge, NAMED, from the same accessor and
		// under the same `admitGranted && accounted` guard the sum above uses — so
		// a waiter that contributes to scopeBytes contributes a row and one that
		// does not contributes neither, and the two can never drift apart.
		snapshot.scopeReserves[waiter.scopeID] = waiter.ledgerCharge()
		// AIRA-324. The granted reserve (the pin, which a confine client writes as
		// the scope memory.max) is published ONLY for a lease booked below it — a
		// discounted pin, or a --resize — so a renderer can show the booking AND
		// the pin without ever labelling one as the other. Absent means the
		// booking is the granted reserve.
		if waiter.discounted() {
			snapshot.scopePins[waiter.scopeID] = waiter.reserve
		}
		// AIRA-269. The scope's declared --vram, INCLUDING 0 (= "declared no VRAM /
		// not a GPU job"), so every scope row gets an established VRAMBytes rather
		// than an unevaluated one. Same match, same guard as scopeReserves.
		snapshot.scopeVRAM[waiter.scopeID] = waiter.vram
		snapshot.scopeCPU[waiter.scopeID] = waiter.cpu
		if snapshot.laneOn && smallLease(waiter, s.smallLaneJobMax, now) {
			snapshot.scopeSmall[waiter.scopeID] = true
		}
		if waiter.cpuOverbooked {
			snapshot.scopeCPUOverbooked[waiter.scopeID] = true
		}
		if waiter.service {
			snapshot.scopeService[waiter.scopeID] = true
		}
		run := waiter.run
		if run.Unknown != runner.RunEstimateRedeclared {
			run.Started = waiter.grantedAt
		}
		snapshot.scopeRuns[waiter.scopeID] = run
		if waiter.autoResized {
			snapshot.scopeAutoResized[waiter.scopeID] = true
		}
	}
	snapshot.phase = s.admitReportedPhaseLocked(queue, now)
	// AIRA-101, in the same locked pass as the counts above.
	if gate := exclusiveGateLocked(queue); gate.holder != nil || gate.draining != nil {
		exclusive := gate.holder
		snapshot.exclusiveState = admitExclusiveHeld
		if exclusive == nil {
			exclusive, snapshot.exclusiveState = gate.draining, admitExclusiveDraining
		}
		snapshot.exclusiveName = exclusive.name
		snapshot.exclusiveOwner = exclusive.owner
		snapshot.exclusiveScopeID = exclusive.scopeID
		// AIRA-185, from the same waiter as the identity above.
		snapshot.exclusiveReason = exclusive.exclusiveReason
		// Only waiters actually held up behind it: the exclusive waiter is never
		// counted as waiting for itself.
		snapshot.exclusiveWaiting = subtractJobCount(snapshot.queued, 1)
		if exclusive.state != admitQueued {
			snapshot.exclusiveWaiting = snapshot.queued
		}
		// AIRA-119. The age of THIS state, from THIS waiter, against the one clock
		// reading `now` already took for the whole walk.
		//
		// The anchor is per-state and that is load-bearing, not tidiness. A HELD
		// job's age must run from its grant — the daemon's own record of the moment
		// it was let in — because a benchmark that queued twenty minutes and has now
		// been running alone for five seconds has held the slice for five seconds,
		// and reporting twenty minutes would libel it as the wedge. A DRAINING job
		// has no grant yet, so its age necessarily runs from its enqueue, which is
		// exactly the quantity an operator wants: how long this drain has been
		// failing to converge. This is the AIRA-49 v3 conflation (enqueued read as
		// grantedAt) in the one place it would say the opposite of the truth.
		//
		// elapsedMilliseconds floors a backwards clock at zero, and a zero anchor is
		// left at zero, so an age is either established or absent — never negative
		// and never fabricated.
		anchor := exclusive.grantedAt
		if snapshot.exclusiveState == admitExclusiveDraining {
			anchor = exclusive.enqueued
		}
		if !anchor.IsZero() {
			snapshot.exclusiveSinceMS = elapsedMilliseconds(anchor, now)
		}
	}
	queue.mu.Unlock()
	s.admitRegistryMu.Unlock()
	return snapshot
}

// admitQueueDiagnostics is the diagnostics half of admitSliceSnapshot.
func (s *Server) admitQueueDiagnostics(path string) (queued int, phase string) {
	snapshot := s.admitSliceSnapshot(path)
	return snapshot.queued, snapshot.phase
}

func (s *Server) admitCeiling(_ string, maximum int64) int64 {
	return subtractFloor(maximum, s.admitSliceHeadroom(1))
}

func (s *Server) readAdmitPeakStats(request admitRequest) (runner.PeakRSSStats, runner.PeakRSSStats, bool, error) {
	if request.signature == "" {
		return runner.PeakRSSStats{}, runner.PeakRSSStats{}, false, nil
	}
	readCtx, cancel := context.WithTimeout(context.Background(), admitHistoryTimeout)
	defer cancel()
	readStart := time.Now()
	if s.admitPeakHistory != nil {
		stats, err := s.admitPeakHistory(readCtx, request.signature)
		if err != nil {
			logAdmitHistoryReadFailure(request.signature, time.Since(readStart), readCtx.Err(), err)
			return runner.PeakRSSStats{}, runner.PeakRSSStats{}, true, err
		}
		return stats, runner.PeakRSSStats{}, true, nil
	}
	if s.db == nil {
		return runner.PeakRSSStats{}, runner.PeakRSSStats{}, false, nil
	}
	exact, err := s.db.ConfinePeakHistoryForRepo(readCtx, request.repo, request.signature)
	if err != nil {
		logAdmitHistoryReadFailure(request.signature, time.Since(readStart), readCtx.Err(), err)
		return runner.PeakRSSStats{}, runner.PeakRSSStats{}, true, err
	}
	var family runner.PeakRSSStats
	if exact.SampleCount < 3 && exact.OOMCount == 0 && request.commandKey != "" {
		family, err = s.db.ConfinePeakHistoryForCommandKey(readCtx, request.repo, request.commandKey)
		if err != nil {
			logAdmitHistoryReadFailure(request.signature, time.Since(readStart), readCtx.Err(), err)
			return runner.PeakRSSStats{}, runner.PeakRSSStats{}, true, err
		}
	}
	return exact, family, true, nil
}

func (s *Server) populateAdmitPeakStats(request *admitRequest) {
	if request == nil || request.statsLoaded {
		return
	}
	request.statsLoaded = true
	if request.signature == "" {
		return
	}
	needRAM := !request.pinned || (request.discountable && s.pinChargeMode == pinChargeEnforce && !s.shimMode())
	needCPU := !request.cpuPinned && !request.service
	needFast := s.smallLaneOn() && (request.timeoutMS == 0 || request.timeoutMS > fastDurationBoundMS)
	if !needRAM && !needCPU && !needFast {
		return
	}
	request.stats, request.familyStats, request.statsAttempted, request.statsErr = s.readAdmitPeakStats(*request)
}

// estimateRunFor is the run-time estimate from the statistics the request
// already carries. It never reads history itself.
func estimateRunFor(request admitRequest) (*runner.RunEstimate, string) {
	switch {
	case request.signature == "":
		return nil, runner.RunEstimateNoKey
	case request.repo == "" || request.repo == runner.RepoIdentityNone:
		// Every directory outside a repository, and every one git did not answer
		// for, shares this value: its history mixes unrelated projects.
		return nil, runner.RunEstimateNoRepo
	case !request.statsAttempted || request.statsErr != nil:
		return nil, runner.RunEstimateNotRead
	}
	return runner.EstimateRun(request.stats, request.familyStats)
}

// resolveAdmitCPU returns the slots a lease is admitted with and, for one admitted at 0
// because its history says idle, the base auto-resize may book it back to on a measured
// rebound (AIRA-449): 1, or the client's larger unpinned count, at most the ceiling. Every
// other lease gets base 0 here (a downgrade records its own). A pin, a service and a
// request with no cores and no key stay at 0 for good.
func (s *Server) resolveAdmitCPU(request admitRequest, stats runner.PeakRSSStats) (cpu, base int64) {
	if request.cpuPinned {
		return request.cpu, 0
	}
	if request.service {
		return 0, 0
	}
	if !request.hasCPU && request.signature == "" {
		return 0, 0
	}
	if stats.CPUSampleCount < 3 && stats.OOMCount == 0 && request.familyStats.CPUSampleCount >= 3 {
		stats = request.familyStats
	}
	if request.hasCPU && request.cpu != runner.DefaultConfineCPUCores && stats.CPUSampleCount < 3 {
		return request.cpu, 0
	}
	if stats.CPUSampleCount >= 3 && stats.P80WallMS >= 5000 && stats.P80AvgCores < 0.10 {
		return 0, min(max(runner.DefaultConfineCPUCores, request.cpu), s.cpuCeiling())
	}
	if stats.CPUSampleCount >= 3 {
		cores := int64(s.cpuCoreCounter()())
		if cores < 1 {
			cores = 1
		}
		rounded := int64(math.Round(stats.P80AvgCores))
		if rounded < 1 {
			return 1, 0
		}
		if rounded > cores {
			return cores, 0
		}
		return rounded, 0
	}
	return 1, 0
}

func (s *Server) resolveAdmitReserve(request admitRequest, ceiling int64) (int64, string) {
	if request.pinned {
		return request.reserve, "pinned:client"
	}
	fit := runner.SliceFittedReserve(ceiling)
	var own runner.PeakRSSStats
	var usedStats runner.PeakRSSStats
	reserve, basis := func() (int64, string) {
		fitted := ""
		if fit > 0 && request.reserve >= ceiling {
			request.reserve, fitted = fit, ",ceiling-fitted"
		}
		historyUnavailable := false
		insufficientSamples := false
		if request.signature != "" {
			var (
				stats       runner.PeakRSSStats
				familyStats runner.PeakRSSStats
				attempted   bool
				err         error
			)
			if request.statsLoaded {
				stats, familyStats, attempted, err = request.stats, request.familyStats, request.statsAttempted, request.statsErr
			} else {
				stats, familyStats, attempted, err = s.readAdmitPeakStats(request)
			}
			if attempted {
				if err != nil {
					historyUnavailable = true
				} else {
					own = stats
					usedStats = stats
					reserve := request.reserve
					ordinary := stats
					ordinary.OOMCount = 0
					var fallbackStats runner.PeakRSSStats
					if stats.SampleCount < 3 && stats.OOMCount == 0 {
						fallbackStats = familyStats
					}
					estimated, estimateUsable, basis := runner.EstimateMemoryReserveWithFallback(ordinary, fallbackStats, 0)
					suffix := fitted
					if estimateUsable {
						reserve, suffix = estimated, ""
						if strings.HasPrefix(basis, "estimate:family:") {
							usedStats = fallbackStats
						}
					}
					if stats.TotalCount > 0 {
						insufficientSamples = true
					}
					if stats.OOMCount > 0 && stats.MaxOOMPeak > 0 {
						escalated := stats.MaxOOMPeak
						if escalated > math.MaxInt64-escalated/2 {
							escalated = math.MaxInt64
						} else {
							escalated += escalated / 2
						}
						oomBasis := basis + ",oom-on-record"
						if escalated > reserve {
							reserve = escalated
							oomBasis = "estimate:oom-escalated"
							if fit > 0 && stats.MaxOOMPeak < fit && reserve > ceiling {
								reserve = fit
								oomBasis += ",ceiling-clamped"
							}
							return reserve, oomBasis
						}
						return reserve, oomBasis + suffix
					}
					if (estimateUsable || stats.SampleCount >= 3) && reserve > 0 {
						return reserve, basis + suffix
					}
				}
			}
		}
		// The four post-block fallbacks each return the client's own hint verbatim,
		// so each inherits SITE 1's fit and must name it (AIRA-153 §3.5).
		if request.signature == "" {
			return request.reserve, "fallback:no-signature" + fitted
		}
		if historyUnavailable {
			return request.reserve, "fallback:history-unavailable" + fitted
		}
		if insufficientSamples {
			return request.reserve, "fallback:insufficient-samples" + fitted
		}
		return request.reserve, "fallback:no-history" + fitted
	}()
	clampAnonCap := func(res int64, b string, st runner.PeakRSSStats) (int64, string) {
		// WP-2: when EffectiveCleanReserve includes file-backed/page-cache headroom
		// above GrowByAnonMargin(anonPeak), clamp the cap to SliceFittedReserve(ceiling)
		// if the anon working set + margin still fits inside this slice's ceiling.
		if fit > 0 && res > ceiling && strings.HasPrefix(b, "estimate:") &&
			st.OOMCount == 0 && st.EffectiveCleanReserve > 0 &&
			st.CleanAnonSampleCount > 0 && st.MaxCleanAnonPeak > 0 &&
			runner.GrowByAnonMargin(st.MaxCleanAnonPeak) <= ceiling {
			if !strings.Contains(b, ",ceiling-clamped") {
				b += ",ceiling-clamped"
			}
			return fit, b
		}
		return res, b
	}
	if own.EffectiveCleanReserve > 0 && (own.CleanAnonSampleCount > 0 || own.CleanCapClamped || own.EffectiveCleanUsedAnon) {
		floor := own.EffectiveCleanReserve
		if floor <= reserve {
			return clampAnonCap(reserve, basis, usedStats)
		}
		var floorBasis string
		if own.EffectiveCleanUsedAnon {
			peak := own.EffectiveCleanPeak
			if peak <= 0 {
				peak = own.MaxCleanAnonPeak
			}
			floorBasis = fmt.Sprintf("estimate:own-anon-max=%d,n=%d,f=120", peak, own.SampleCount)
		} else {
			peak := own.EffectiveCleanPeak
			if peak <= 0 {
				peak = own.MaxCleanPeak
			}
			floorBasis = fmt.Sprintf("estimate:own-max=%d,n=%d,f=115", peak, own.SampleCount)
		}
		if own.CleanCapClamped {
			floorBasis += ",cap-clamped"
		}
		if own.OOMCount > 0 && own.MaxOOMPeak > 0 {
			floorBasis += ",oom-on-record"
		}
		return clampAnonCap(floor, floorBasis, own)
	}
	if own.MaxCleanPeak <= 0 {
		return clampAnonCap(reserve, basis, usedStats)
	}
	floor := runner.GrowByEstimatorMargin(own.MaxCleanPeak)
	if floor <= reserve {
		return clampAnonCap(reserve, basis, usedStats)
	}
	floorBasis := fmt.Sprintf("estimate:own-max=%d,n=%d,f=115", own.MaxCleanPeak, own.SampleCount)
	if own.OOMCount > 0 && own.MaxOOMPeak > 0 {
		floorBasis += ",oom-on-record"
	}
	return floor, floorBasis
}

func (s *Server) resolveLearnedWorkerOverhead(repo, cwd string) int64 {
	if s == nil || s.db == nil || strings.TrimSpace(cwd) == "" {
		return 0
	}
	canonCWD := filepath.Clean(cwd)
	if resolved, err := filepath.EvalSymlinks(canonCWD); err == nil {
		canonCWD = filepath.Clean(resolved)
	}

	queryDir := func(dir string) (runner.PeakRSSStats, bool) {
		readCtx, cancel := context.WithTimeout(context.Background(), admitHistoryTimeout)
		defer cancel()
		candidate, err := s.db.ResourcePeakHistoryForRepo(readCtx, store.ResourcePeakKindPytestWorker, repo, dir)
		if err != nil {
			return runner.PeakRSSStats{}, false
		}
		if (candidate.CleanAnonSampleCount == 0 || candidate.MaxCleanAnonPeak <= 0) && repo != "" {
			if legacy, legacyErr := s.db.ResourcePeakHistoryForRepo(readCtx, store.ResourcePeakKindPytestWorker, "", dir); legacyErr == nil && legacy.CleanAnonSampleCount > 0 && legacy.MaxCleanAnonPeak > 0 {
				candidate = legacy
			}
		}
		if candidate.CleanAnonSampleCount > 0 && candidate.MaxCleanAnonPeak > 0 {
			return candidate, true
		}
		return runner.PeakRSSStats{}, false
	}

	var (
		startDev  uint64
		hasDev    bool
		startRepo = repo
		stats     runner.PeakRSSStats
	)
	for dir := canonCWD; ; {
		if candidate, ok := queryDir(dir); ok {
			stats = candidate
			break
		}
		if startRepo == runner.RepoIdentityNone {
			break
		}
		// Any directory containing `.git` (dir or gitfile) is a repo, linked-worktree,
		// or submodule root; stepping above it would cross a RepoIdentity boundary.
		if _, gitErr := os.Lstat(filepath.Join(dir, ".git")); gitErr == nil {
			break
		}
		if dir == canonCWD {
			var st unix.Stat_t
			if statErr := unix.Stat(canonCWD, &st); statErr != nil || (st.Mode&unix.S_IFMT) != unix.S_IFDIR {
				break
			}
			startDev, hasDev = st.Dev, true
			if startRepo == "" {
				resolvedRepo, ok := runner.RepoIdentity(canonCWD)
				if !ok || resolvedRepo == runner.RepoIdentityNone {
					break
				}
				startRepo = resolvedRepo
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		// Respect filesystem mount boundaries just like git discovery does.
		if hasDev {
			var pst unix.Stat_t
			if pErr := unix.Stat(parent, &pst); pErr != nil || (pst.Mode&unix.S_IFMT) != unix.S_IFDIR || pst.Dev != startDev {
				break
			}
		}
		dir = parent
	}
	if stats.CleanAnonSampleCount == 0 || stats.MaxCleanAnonPeak <= 0 {
		return 0
	}
	const (
		minOverhead int64 = 256 << 20
		maxOverhead int64 = 2 << 30
	)
	overhead := stats.MaxCleanAnonPeak + stats.MaxCleanAnonPeak/4
	if overhead < minOverhead {
		overhead = minOverhead
	}
	if overhead > maxOverhead {
		overhead = maxOverhead
	}
	return overhead
}

// acquireAdmitSlot takes one of the admitGlobalMax concurrency slots, or
// reports false when they are all held. Shared by admitConnection and (since
// AIRA-63) workerAdmitConnection, which previously had no bound at all —
// factored out rather than duplicated so the two paths can never drift on
// which of them is bounded. Each caller renders saturation in ITS OWN client's
// vocabulary: admit answers CodeBusy, worker-admit answers a retriable
// "denied" (see workerAdmitConnection for why an error frame is unsafe there).
func (s *Server) acquireAdmitSlot() bool {
	if s.admitSlots == nil {
		s.admitRegistryMu.Lock()
		if s.admitSlots == nil {
			s.admitSlots = make(chan struct{}, admitGlobalMax)
		}
		s.admitRegistryMu.Unlock()
	}
	select {
	case s.admitSlots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *Server) releaseAdmitSlot() { <-s.admitSlots }

func (s *Server) admitConnection(conn net.Conn, args map[string]any) {
	if !s.acquireAdmitSlot() {
		s.writeAdmitError(conn, CodeBusy, CodeBusy+": too many concurrent admission requests")
		return
	}
	slotReleased := false
	releaseSlot := func() {
		if !slotReleased {
			slotReleased = true
			s.releaseAdmitSlot()
		}
	}
	defer releaseSlot()

	request, err := validateAdmitArgs(args, admitWaitCeilingMs)
	if err != nil {
		s.writeAdmitError(conn, admitErrorCode(err), err.Error())
		return
	}
	s.populateAdmitPeakStats(&request)
	request.cpu, request.baseCPU = s.resolveAdmitCPU(request, request.stats)
	if request.cpu > s.cpuCeiling() {
		s.writeAdmitRejection(conn, CodeAdmitTooLarge, admitRejection{
			Required: request.cpu, Ceiling: s.cpuCeiling(), Basis: "reject:cpu-too-large",
		})
		return
	}
	if request.vram > 0 {
		s.vramEverRequested.Store(true)
		snap := s.vramCurrent()
		if !snap.evaluated {
			// Bootstrap once synchronously only when no fresh snapshot exists.
			s.vramSampleOnce()
			snap = s.vramCurrent()
		}
		if !snap.evaluated {
			s.writeAdmitRejection(conn, CodeAdmitVRAMUnavailable, admitRejection{Basis: "reject:vram-unavailable"})
			return
		}
		if budget := s.vramEffectiveBudget(snap.total); request.vram > budget {
			s.writeAdmitRejection(conn, CodeAdmitVRAMTooLarge, admitRejection{
				Required: request.vram, Ceiling: budget, Basis: "reject:vram-too-large",
			})
			return
		}
	}
	// AIRA-121 gate condition C6. --exclusive is refused HERE, before the request
	// is ever queued, and that placement is the whole mechanism.
	//
	// In shim mode the ledger holds no lease for an unconfined job, so
	// sliceProvablyEmpty (Σleases == 0) would read the slice as empty and grant
	// exclusivity on the strength of an emptiness that says nothing about what else
	// is running in this container — there are no cgroup scopes here at all.
	// Refusing --exclusive up front is the whole mechanism: a benchmark demanding
	// solitude must run on a real-slice install where the ledger actually accounts
	// for its neighbours.
	//
	// CodeAdmitExclusiveUnestablished is reused rather than a new code minted: its
	// established meaning -- "an empty slice could not be established" -- is
	// exactly, literally true here.
	if s.shimMode() && request.exclusive {
		s.writeAdmitError(conn, CodeAdmitExclusiveUnestablished,
			CodeAdmitExclusiveUnestablished+": ci-shim mode has no cgroup scopes, so an empty slice cannot be established and exclusivity cannot be granted; run the benchmark on a real-slice install")
		return
	}
	resolve := s.sliceResolver()
	path, ok, reason := resolve(request.slice)
	if !ok {
		// S4 (D4 / Invariant 6): an unresolvable slice is "no readable budget" too —
		// fail CLOSED, symmetric with the unreadable-memory path below, rather than
		// the pre-S4 grant-shaped `unevaluated`.
		s.writeAdmitFailClosed(conn, request.exclusive, reason)
		return
	}
	// AIRA-228, the one-slice guard. The one ledger is for the slice
	// runner.DefaultConfineSlice resolves to, which a re-declare and a worker
	// admission also charge. A request resolving anywhere else (`--slice`,
	// $AIRA_CONFINE_SLICE, whale.slice, a child of aira.slice) is refused
	// fail-closed before anything is queued; so is any request when the daemon
	// cannot resolve its own slice.
	if served, servedOK, servedReason := resolve(runner.DefaultConfineSlice); !servedOK || served != path {
		if !servedOK {
			served = "unresolved (" + servedReason + ")"
		}
		s.writeAdmitFailClosed(conn, request.exclusive, fmt.Sprintf("%s: this daemon admits only into %s, %s; the request named %q, which resolves to %s",
			admitSliceNotServed, runner.DefaultConfineSlice, served, request.slice, path))
		return
	}
	readMemory := s.memoryReader()
	_, maximum, _, ok, reason := readMemory(path)
	if !ok {
		// S4 (D4 / Invariant 6): FAIL CLOSED. With no readable slice/container
		// budget the ceiling cannot be established, so a NEW admission must be
		// REFUSED, never granted — matching evaluateAdmitQueue's own !ok branch,
		// which leaves waiters queued and grants nothing. The pre-S4 code returned a
		// grant-shaped `unevaluated` here, which the runner treated as a real grant
		// and LAUNCHED THE JOB UNCAPPED (admission_linux.go: "an ordinary job
		// proceeds on it uncapped-but-launched").
		//
		// INTERIM GAP (recorded, not fixed here — the S13 client-flock-fallback
		// delete owns it): an ORDINARY refusal without --require-admission still
		// routes through the runner's fail() to the flock fallback and launches
		// ungoverned until S13; --require-admission already fails closed (it refuses
		// any non-admitted state). Post-S13 fail() becomes reconnect + re-request.
		s.writeAdmitFailClosed(conn, request.exclusive, reason)
		return
	}
	// Gate terminal CodeAdmitTooLarge and SliceFittedReserve on empty-slice
	// headroom(1), never headroom(outstandingJobs+1), so concurrency cannot turn
	// a valid job into a terminal refusal.
	ceiling := subtractFloor(maximum, s.admitSliceHeadroom(1))
	reserve, basis := s.resolveAdmitReserve(request, ceiling)
	if reserve > ceiling {
		s.writeAdmitRejection(conn, CodeAdmitTooLarge, admitRejection{Required: reserve, Ceiling: ceiling, Basis: basis})
		return
	}
	// S8 anchor identity: read the peer credential BEFORE the enqueue lock (mirrors the
	// supervisor-lease handler — no getsockopt/proc read under queue.mu) and carry it on
	// the request so enqueueAdmitInternal can anchor the lease atomically with the SET.
	// A fresh admit does NOT gate on uid (behaviour preserved; net.Pipe test connections
	// with no injected credential seam simply anchor with pid 0). peerSameUID is set true
	// only for a same-uid peer and is part of the holder gate the idempotent re-declare SET checks.
	request.conn = conn
	if uid, pid, credErr := s.peerCredentialOf(conn); credErr == nil {
		request.peerSameUID = uid == os.Geteuid()
		if pid > 0 {
			request.clientPID = pid
			if tick, ok, _ := readProcStartTime(pid); ok {
				request.processStartTick = tick
			}
		}
	}
	queue, waiter, code, enqueueErr := s.enqueueResolvedConfineAdmit(path, reserve, basis, maximum, request)
	if enqueueErr != nil {
		if code == CodeAdmitTooLarge {
			s.writeAdmitRejection(conn, code, admitRejection{Required: reserve, Ceiling: s.admitCeiling(path, maximum), Basis: basis})
		} else if code == CodeAdmitCancelled {
			// AIRA-328. A reconnect of a job already cancelled while queued (its
			// first cancel reply was lost): the same terminal refusal, so the
			// client stops instead of queueing afresh.
			s.writeAdmitRejection(conn, code, admitRejection{Required: reserve, Ceiling: s.admitCeiling(path, maximum), Basis: "reject:cancelled"})
		} else {
			s.writeAdmitError(conn, code, enqueueErr.Error())
		}
		return
	}
	peerCtx, cancelPeer := watchPeerEOF(conn)
	defer cancelPeer()

	// alreadyGranted is true when the enqueue re-anchored an existing granted lease
	// (the idempotent SET): its grantedCh is already closed, so there is no wait and
	// the deadline/grantedCh select below is skipped rather than resolved by the
	// runtime's random ready-case choice. This read is in a critical section separate
	// from the enqueue, which is benign: if the evaluator granted in the gap, grantedCh
	// is already closed and the select returns immediately. The RELEASE below captures
	// NO such value — it compares this handler's own conn against the live anchor, so
	// the reconnect race has no capture window (unlike a per-connection generation).
	queue.mu.Lock()
	alreadyGranted := waiter.state == admitGranted
	queue.mu.Unlock()

	released := false
	release := func() {
		if released {
			return
		}
		released = true
		s.releaseAdmitWaiterAnchored(queue, waiter, conn)
	}
	defer release()

	if !alreadyGranted {
		// Ordinary blocking waits have no daemon-side timeout (only a grant,
		// daemon stop, or client disconnect ends them). Non-blocking requests
		// (max_wait_ms==0) install a zero deadline, and `--exclusive` requests
		// enforce admitExclusiveWaitCeiling() so long-lived running scopes
		// cannot wedge queued sessions indefinitely.
		var timer *time.Timer
		var deadline <-chan time.Time
		if request.nonBlocking {
			if s.admitAfter != nil {
				deadline = s.admitAfter(0)
			} else {
				timer = time.NewTimer(0)
				deadline = timer.C
			}
		} else if request.exclusive {
			waitBudget := admitExclusiveWaitCeiling()
			if request.maxWait > 0 && time.Duration(request.maxWait)*time.Millisecond < waitBudget {
				waitBudget = time.Duration(request.maxWait) * time.Millisecond
			}
			if s.admitAfter != nil {
				deadline = s.admitAfter(waitBudget)
			} else {
				timer = time.NewTimer(waitBudget)
				deadline = timer.C
			}
		}
		defer stopTimer(timer)
		select {
		case <-waiter.grantedCh:
		case <-deadline:
			s.timeoutAdmitWaiter(queue, waiter)
		case <-s.stopping:
			return
		case <-peerCtx.Done():
			return
		}
	}

	queue.mu.Lock()
	if waiter.state == admitRejected {
		// AIRA-247. A fail-fast trip wins the wording outright — it is neither
		// saturation nor an exclusive drain but a latched slice abort — and carries
		// its OWN basis "reject:failfast", never "reject:saturated", so the runner
		// routes it to the dedicated terminal-refusal block (a distinct code the CI
		// classifier reads) rather than the saturated one. Placed first so neither
		// the exclusive nor the saturated arm below can claim a tripped waiter.
		if waiter.outcome == admitOutcomeFailfast {
			rejection := admitRejection{Required: reserve, Ceiling: ceiling, Basis: "reject:failfast"}
			queue.mu.Unlock()
			s.writeAdmitRejection(conn, CodeAdmitFailfastTripped, rejection)
			return
		}
		// AIRA-328. An operator's `aira confine --kill` cancelled this waiter while
		// it was queued. Placed before the exclusive arm, so a cancelled drainer is
		// told it was cancelled rather than that its drain timed out.
		if waiter.outcome == admitOutcomeCancelled {
			rejection := admitRejection{Required: reserve, Ceiling: ceiling, Basis: "reject:cancelled"}
			queue.mu.Unlock()
			s.writeAdmitRejection(conn, CodeAdmitCancelled, rejection)
			return
		}
		// The EXCLUSIVE requester's own expiry. Its state is already admitRejected
		// by the time the gate is re-derived, so it no longer matches the drain
		// predicate and would otherwise be reported as plain saturation — "the slice
		// was contended" — when what actually happened is "my drain did not complete
		// in the budget I set". Naming it keeps the two apart for the one caller who
		// most needs the difference (found by build review).
		if waiter.exclusive {
			diagnosis := saturatedDiagnosisLocked(waiter, reserve, ceiling)
			diagnosis.Exclusive = admitExclusiveDraining
			diagnosis.BlockingScopes = blockingScopesSummaryLocked(queue, s.admitNowTime(), waiter.allowServices)
			queue.mu.Unlock()
			release()
			s.writeAdmitRejection(conn, CodeAdmitSaturated, diagnosis)
			return
		}
		// Report WHETHER the wait expired under an exclusive drain or hold, so a
		// blocked operator can tell "a benchmark has the slice" from ordinary
		// saturation. Basis keeps its exact "reject:saturated" spelling, which
		// validRunnerAdmitRejection pins, so this is purely additive.
		exclusiveState := exclusiveGateStateLocked(queue)
		diagnosis := saturatedDiagnosisLocked(waiter, reserve, ceiling)
		diagnosis.Exclusive = exclusiveState
		queue.mu.Unlock()
		s.writeAdmitRejection(conn, CodeAdmitSaturated, diagnosis)
		return
	}
	if waiter.state != admitGranted {
		queue.mu.Unlock()
		return
	}
	grant := AdmitResponse{
		State:                     waiter.outcome,
		Reason:                    waiter.reason,
		WaitedMS:                  waiter.waitedMS,
		Reserve:                   waiter.reserve,
		Cpu:                       waiter.cpu,
		Basis:                     waiter.basis,
		ExclusiveExcludedServices: waiter.exclusiveExcludedServices,
		CPUOverbooked:             waiter.cpuOverbooked,
	}
	grant.Charge = admitGrantCharge(waiter)
	queue.mu.Unlock()

	// Release the admission-negotiation slot immediately upon grant (matching
	// workerAdmitConnection) so long-running leases never consume admitSlots.
	releaseSlot()

	if strings.HasPrefix(request.signature, runner.AitestParentSignaturePrefix) && request.cwd != "" {
		grant.LearnedWorkerOverheadBytes = s.resolveLearnedWorkerOverhead(request.repo, request.cwd)
	}

	if s.admitBeforeWrite != nil {
		s.admitBeforeWrite(waiter)
	}
	if err := s.writeAdmitFrame(conn, responseFrame(core.Response{OK: true, Code: "OK", Data: grant})); err != nil {
		return
	}

	// A successfully delivered grant remains reserved until the client closes
	// its lease (confine does so after scope teardown), or shutdown cancels it.
	select {
	case <-peerCtx.Done():
	case <-s.stopping:
	}
}

// leaseByScopeIDLocked returns the one live waiter currently anchoring scopeID
// on this queue, or nil. queue.mu must be held.
//
// It is the lookup half of the idempotent SET-by-scope-id the signed ledger is
// keyed on (design §2): because enqueueAdmitInternal refuses a second queued/rejected
// waiter for a scope id and re-anchors a granted one in place, at most one
// non-released waiter can carry any scope id, so this is a point read of that scope's
// lease. enqueueAdmitInternal uses it both to REFUSE a queued/rejected duplicate and
// to find the granted lease its re-anchoring SET updates. An empty scopeID keys
// nothing (scope-less `confine-reserve` waiters) and matches no lease.
//
// CAUTION: this lookup matches on `!= admitReleased` (any live-or-dying waiter is a
// duplicate to refuse), but enqueueAdmitInternal's re-anchoring SET narrows to
// state == admitGranted. A waiter that has been REJECTED (timed out, or aborted by the
// unestablished-emptiness rule) but whose deferred release has not yet run is still
// `!= admitReleased`; re-anchoring onto it would SET a dead lease that is about to be
// discharged. The broad predicate is correct for the refusal and wrong for the SET.
func leaseByScopeIDLocked(queue *sliceQueue, scopeID string) *admitWaiter {
	if scopeID == "" {
		return nil
	}
	for _, existing := range queue.waiters {
		if existing != nil && existing.state != admitReleased && existing.scopeID == scopeID {
			return existing
		}
	}
	return nil
}

// anchorLeaseLocked (re-)anchors w to conn (design §3, Inv 4). It is the ONE place a
// lease is anchored, called identically for a fresh insert and for a re-declare
// re-anchor, so the anchor identity is established uniformly. It overwrites the anchor
// connection and records the peer pid and process start-tick, the holder identity a
// later re-anchor must match (reDeclareRefusal).
//
// It MUST run inside enqueueAdmitInternal's queue.mu critical section, atomically with
// the idempotent SET: the overwrite and the SET being one critical section is what makes
// compare-and-release correct under the reconnect race. A stale old connection's EOF
// then either already ran (and the SET finds no lease, inserting a fresh one) or finds
// the anchor now points at the re-declaring connection and no-ops — never discharges a
// lease the re-declare holds. queue.mu must be held.
func anchorLeaseLocked(w *admitWaiter, conn net.Conn, pid int, startTick uint64) {
	w.anchor = conn
	w.clientPID = pid
	w.processStartTick = startTick
}

// newEstablishedWaiter builds a GRANTED + accounted lease (grantedCh already
// closed, outcome "immediate") for the establish-granted path: S9's absent-lease
// ARDR re-declare (the sole caller since S13 deleted the restart-dump reload). The
// caller appends it to queue.waiters, anchors it to the live connection via
// anchorLeaseLocked, and re-derives the ledger, under queue.mu.
//
// grantedCh is closed immediately so the "granted ⇒ grantedCh closed" invariant
// every other granted waiter holds is preserved (nothing waits on it on these
// paths, but a later reader must not block). outcome is "immediate", NOT a novel
// spelling: validRunnerAdmitGrant accepts only {immediate,waited,unevaluated}, so a
// later plain dup-scope admit that re-anchors and frames this lease stays valid.
//
// AIRA-449. A lease re-declared at 0 slots comes back with base 1, as an idle-history
// admit has, so a restart does not make its 0 permanent. The frame does not say why the
// lease was at 0, so a service or `--cpus 0` lease comes back re-bookable too: it books 1
// slot only when measured busy (the frame already drops the service mark itself).
func newEstablishedWaiter(seq, reserve, cpu int64, basis string, request admitRequest, now time.Time) *admitWaiter {
	grantedCh := make(chan struct{})
	close(grantedCh)
	base := int64(0)
	if cpu == 0 {
		base = runner.DefaultConfineCPUCores
	}
	return &admitWaiter{
		seq: seq, reserve: reserve, cpu: cpu, baseCPU: base, vram: request.vram, basis: basis,
		state: admitGranted, accounted: true, grantedCh: grantedCh,
		enqueued: now, grantedAt: now, outcome: "immediate",
		scopeID: request.scopeID, name: request.name, owner: request.owner,
		signature:     boundedAdmitSignature(request.signature),
		parentScopeID: request.parentScopeID,
		service:       request.service,
		fastClass:     fastNone,
		run:           runner.ConfineRunInfo{Unknown: runner.RunEstimateRedeclared},
	}
}

// watchPeerEOF starts the peer-EOF liveness watcher shared by every lease-bearing
// connection (design §3): a goroutine blocks reading one byte from conn and cancels
// the returned context the instant the read returns — peer close, or any error. The
// holder needs this connection anyway; holder death ⇒ connection EOF ⇒ the context
// fires, which the caller keys its release on. Extracted from the byte-identical
// inline goroutines in admitConnection and workerAdmitConnection so both establish
// liveness the same way; S9's re-declare handler and S15's worker lease reuse it.
func watchPeerEOF(conn net.Conn) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		var one [1]byte
		_, _ = conn.Read(one[:])
		cancel()
	}()
	return ctx, cancel
}

// peerCredentialOf reads the connecting peer's uid and pid through the SO_PEERCRED
// seam (s.peerCredential, defaulting to unixPeerCredential), the same mechanism the
// supervisor-lease handler uses. Read BEFORE taking queue.mu (no getsockopt under the
// hot lock). A failure (e.g. a net.Pipe test connection with no injected seam) returns
// an error the caller tolerates on the fresh-admit path; only the re-declare holder
// gate depends on it, and an unreadable credential there fails closed (peerSameUID
// stays false).
func (s *Server) peerCredentialOf(conn net.Conn) (uid, pid int, err error) {
	credential := s.peerCredential
	if credential == nil {
		credential = unixPeerCredential
	}
	return credential(conn)
}

// admitSliceNotServed is the reason token carried by the fail-closed refusal of
// a request for a slice this daemon does not admit into (AIRA-228).
const admitSliceNotServed = "slice-not-served"

// admitQueueLocked returns the daemon's ONE admission queue (AIRA-228),
// creating it and starting its evaluator on first use. admitRegistryMu must be
// held. The queue serves the slice runner.DefaultConfineSlice resolves to, lives
// until Serve retires it, and is never pruned and rebuilt. A path that is not
// the queue's own is REFUSED, never queued and never a panic: admitConnection
// refuses such a request first, and this is the backstop for every other entry.
// If a second concurrent slice is ever needed, per-slice queues come back here,
// and CPU and VRAM must then become machine-wide sums (see cpuCeiling).
func (s *Server) admitQueueLocked(path string) (*sliceQueue, error) {
	if queue := s.admitQueue; queue != nil {
		if queue.path != path {
			return nil, fmt.Errorf("%s: %s: this daemon admits into one slice, %s; the request resolved to %s", CodeUnavailable, admitSliceNotServed, queue.path, path)
		}
		return queue, nil
	}
	poll := s.admitPollInterval
	if poll <= 0 {
		poll = defaultAdmitPollInterval
	}
	queue := &sliceQueue{path: path, kick: make(chan struct{}, 1), stop: make(chan struct{}), stopped: make(chan struct{}), poll: poll, server: s}
	s.admitQueue = queue
	if s.admitManualEvaluation {
		// Test seam (unset in production): no evaluator goroutine, and stopped is
		// closed so a caller's "the evaluator is gone" wait returns at once.
		close(queue.stopped)
	} else {
		go queue.runEvaluator()
	}
	return queue, nil
}

// admitQueueEntryLocked returns the admission queue serving path without
// taking queue.mu, avoiding double-locking when the caller will lock queue.mu
// itself. admitRegistryMu must be held.
func (s *Server) admitQueueEntryLocked(path string) *sliceQueue {
	queue := s.admitQueue
	if queue == nil || queue.path != path {
		return nil
	}
	return queue
}

// kickAdmitQueue wakes the admission evaluator if a queue exists. Safe to call
// from off-lock samplers (sliceceiling, vram, session_tiers).
func (s *Server) kickAdmitQueue() {
	s.admitRegistryMu.Lock()
	queue := s.admitQueue
	s.admitRegistryMu.Unlock()
	if queue != nil {
		queue.signal()
	}
}

func (s *Server) liveAdmitQueueLocked() *sliceQueue {
	queue := s.admitQueue
	if queue == nil {
		return nil
	}
	queue.mu.Lock()
	live := len(queue.waiters) != 0
	queue.mu.Unlock()
	if !live {
		return nil
	}
	return queue
}

func (s *Server) admitQueueForLocked(path string) *sliceQueue {
	queue := s.liveAdmitQueueLocked()
	if queue == nil || queue.path != path {
		return nil
	}
	return queue
}

func queuedCountLocked(queue *sliceQueue) int {
	n := 0
	for _, w := range queue.waiters {
		if w != nil && w.state == admitQueued {
			n++
		}
	}
	return n
}

func hasQueuedWaitersLocked(queue *sliceQueue) bool {
	for _, w := range queue.waiters {
		if w != nil && w.state == admitQueued {
			return true
		}
	}
	return false
}

func (s *Server) enqueueResolvedConfineAdmit(path string, reserve int64, basis string, maximum int64, request admitRequest) (*sliceQueue, *admitWaiter, string, error) {
	return s.enqueueAdmitInternal(path, reserve, basis, maximum, true, request)
}

// enqueueReDeclare is the S9 ARDR re-declare entrypoint into the idempotent SET. It
// re-anchors a PRESENT granted lease (the S8 SET — identical to a dup-scope admit) or,
// when the lease is ABSENT (the crash-restart-no-dump case), ESTABLISHES it granted
// directly under queue.mu, SKIPPING the ceiling gates (design §4 re-declare window;
// `available` may go negative). request.reDeclare is set HERE, so this is the only path
// that establishes-granted on absence — a plain admit's enqueueResolvedConfineAdmit
// leaves it false and an absent lease stays a fresh QUEUED insert.
//
// enforceCeiling is FALSE, not `maximum` with true: both re-declare branches return
// before the ceiling check, so `maximum` is dead — false documents "a re-declare never
// enforces the ceiling" rather than relying on a latent 0 that a future fall-through
// could read as a wrong refusal.
func (s *Server) enqueueReDeclare(path string, reserve int64, basis string, request admitRequest) (*sliceQueue, *admitWaiter, string, error) {
	request.reDeclare = true
	return s.enqueueAdmitInternal(path, reserve, basis, 0, false, request)
}

func (s *Server) enqueueAdmitInternal(path string, reserve int64, basis string, maximum int64, enforceCeiling bool, request admitRequest) (queue *sliceQueue, waiter *admitWaiter, code string, err error) {
	// Every re-anchor decision is logged once, after the locks below are released
	// (this defer is registered first, so it runs last).
	reAnchor := ""
	if request.reDeclare {
		reAnchor = reDeclareRefused
	}
	defer func() {
		if reAnchor != "" {
			logReDeclare(reAnchor, code, request, err)
		}
	}()
	if request.discountable && s.pinChargeMode == pinChargeEnforce && !s.shimMode() && !request.statsLoaded && request.signature != "" {
		s.populateAdmitPeakStats(&request)
	}
	s.admitRegistryMu.Lock()
	// AIRA-328. FIRST, before the idempotent SET and its duplicate-scope refusal:
	// an operator cancelled this scope while it was queued, and the cancel is
	// terminal for the scope id. Without this a client whose cancel reply was
	// lost would reconnect (same scope id) into a fresh queue position and run.
	if s.scopeCancelledLocked(request.scopeID, s.admitNowTime()) {
		s.admitRegistryMu.Unlock()
		return nil, nil, CodeAdmitCancelled, fmt.Errorf("%s: scope %s was cancelled by `aira confine --kill` while queued", CodeAdmitCancelled, request.scopeID)
	}
	queue, err = s.admitQueueLocked(path)
	if err != nil {
		s.admitRegistryMu.Unlock()
		return nil, nil, CodeUnavailable, err
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	defer s.admitRegistryMu.Unlock()
	// S8 idempotent SET-by-scope-id (design §2/§4) — FIRST, before the maxWaiters,
	// too-large, single-exclusive and seq guards below. A re-declare of an existing
	// GRANTED lease re-anchors it in place: it adds no waiter (so maxWaiters must not
	// refuse it) and Inv 6 says a re-declare is always accepted even if it pushes
	// available negative (so the too-large ceiling check must not refuse it). S9's
	// ARDR re-declare handler routes to this same SET, so the early return here is what
	// keeps S9 free of those fresh-admission gates.
	if request.scopeID != "" {
		if existing := leaseByScopeIDLocked(queue, request.scopeID); existing != nil {
			if existing.state == admitGranted {
				// Gate on admitGranted, NOT leaseByScopeIDLocked's `!= admitReleased`
				// (see its CAUTION): a REJECTED-but-not-yet-removed lease is still
				// `!= admitReleased`, and re-anchoring onto it would SET a dead lease
				// whose deferred release is about to discharge it. A granted lease is
				// always accounted (both set together at the grant), so the SET
				// preserves granted && accounted and the re-derive below keeps counting
				// it.
				//
				// Holder gate (AIRA-417): only the process recorded at the last anchor
				// may re-anchor. A plain dup-scope admit takes the same gate.
				reAnchor = reDeclareRefused
				if refusal := reDeclareRefusal(existing, request); refusal != "" {
					return nil, nil, CodeReDeclareNotHolder, fmt.Errorf("%s: %s", CodeReDeclareNotHolder, refusal)
				}
				// P2-D: an exclusive lease is LOST on reconnect — the client reports
				// exclusive=lost and does NOT re-declare it. Refuse the re-declare if
				// EITHER side is exclusive: `request.exclusive` (a request that claims it)
				// OR `existing.exclusive` (the live lease IS exclusive). The lease-side
				// check is the REACHABLE one on the S9 ARDR path — the frame has no
				// exclusive field, so request.exclusive is always false there; without the
				// existing.exclusive guard a non-exclusive re-declare would silently
				// re-anchor a live exclusive holder, transferring the slice-wide HOLD to a
				// connection that never asked for it (and slipping past the
				// single-exclusive-per-slice guard below, since the SET returns first).
				if request.exclusive || existing.exclusive {
					return nil, nil, CodeProtocol, fmt.Errorf("%s: an exclusive lease is never re-declared (exclusive=lost on reconnect)", CodeProtocol)
				}
				// The established parentScopeID is left alone: it is a property of the
				// original establish, and the frame's value decides nothing here.
				//
				// Idempotent SET of the resource vector + re-anchor to the new
				// connection. reserve and cpu are the two ledger resources (§2); the
				// re-derive folds the refreshed vector back into the per-slice ledger.
				// enqueued is NOT reset (it is the FIFO position, and the lease is
				// already granted), and exclusive is left untouched (refused above).
				// anchorLeaseLocked overwrites the anchor atomically with this SET, which
				// is what makes a concurrent stale old-connection EOF a no-op.
				existing.reserve = reserve
				// Preserve grant-time history-derived bookings across ARDR re-anchor to
				// a live daemon; discountable operator pins re-derive via pinChargeFor.
				existing.charge = s.reAnchorBooking(existing, reserve)
				if !existing.cpuOverbooked { // no gate checks this SET, and the pool is bounded (AIRA-438)
					existing.cpu = request.cpu
				}
				existing.vram = request.vram // AIRA-268
				anchorLeaseLocked(existing, request.conn, request.clientPID, request.processStartTick)
				queue.outstanding, queue.cpuOutstanding, queue.vramOutstanding, queue.outstandingJobs = rederiveLedgerLocked(queue)
				// A re-declare that SHRINKS the vector frees capacity; wake the queue so
				// a waiter that now fits is not stalled to the next poll tick (the
				// fresh-insert path signals for the same reason).
				queue.signal()
				reAnchor = reDeclareReanchored
				return queue, existing, "", nil
			}
			// A queued lease means the original connection is still establishing this
			// scope's lease, and a rejected-dying one is about to be torn down: both are
			// genuine duplicates, refused exactly as before (CodeProtocol, behaviour
			// preserved — TestConfineRegistryRejectsDuplicateScopeID pins this). Only a
			// live GRANTED lease re-anchors.
			return nil, nil, CodeProtocol, fmt.Errorf("%s: confine scope_id is already registered", CodeProtocol)
		} else if request.reDeclare {
			// ESTABLISH-GRANTED (design §4, the load-bearing addition). The lease is
			// ABSENT and this is an ARDR re-declare (S9). It establishes the lease GRANTED
			// directly here, accounted and anchored to the live connection, SKIPPING the
			// ceiling AND maxWaiters gates below: Invariant 6 says a re-declare is always
			// accepted, even past the ceiling — `reserve > ceiling` just establishes with
			// `available` NEGATIVE (§4's re-declare window), which the signed ledger
			// absorbs and the next NEW admission waits on.
			//
			// The driver is ANY restart (crash or graceful): S13 deleted the dump, so the
			// new daemon always opens an EMPTY ledger and EVERY live client's keeper
			// re-declare is absent-lease. They MUST re-establish GRANTED — queuing them
			// behind the new-admission freeze would time them out and drop live leases.
			// HOLDER gated (AIRA-417, fail-closed): the peer must be the supervisor the
			// scope id names, or for a worker a process inside the parent job's scope.
			//
			// A plain dup-scope admit (reDeclare false) falls through to the fresh QUEUED
			// insert, a genuine new admission.
			if refusal := reDeclareRefusal(nil, request); refusal != "" {
				return nil, nil, CodeReDeclareNotHolder, fmt.Errorf("%s: %s", CodeReDeclareNotHolder, refusal)
			}
			if queue.seq == math.MaxInt64 {
				return nil, nil, CodeProtocol, fmt.Errorf("%s: admission arrival sequence overflow", CodeProtocol)
			}
			queue.seq++
			now := s.admitNowTime()
			waiter := newEstablishedWaiter(queue.seq, reserve, request.cpu, basis, request, now)
			if waiter.vram > 0 {
				s.recordVRAMGrantFloorLocked(queue, waiter, now, s.vramCurrent())
				if !waiter.vramGrantSet {
					waiter.vramConservative = true
				}
			}
			anchorLeaseLocked(waiter, request.conn, request.clientPID, request.processStartTick)
			queue.waiters = append(queue.waiters, waiter)
			// DERIVED, not incremented (the one ledger writer): folds in this lease's RAM
			// and cores.
			queue.outstanding, queue.cpuOutstanding, queue.vramOutstanding, queue.outstandingJobs = rederiveLedgerLocked(queue)
			// An establish CONSUMES capacity, so it frees room for nobody; the signal
			// is for the evaluator's poll ticker, which is stopped while the queue is
			// empty (AIRA-228, runEvaluator) and resumes only on a kick. Without it a
			// queue populated only by establishes would go unpolled.
			queue.signal()
			reAnchor = reDeclareEstablished
			return queue, waiter, "", nil
		}
	}
	// Separate maxQueued from maxGranted: admitMaxWaiters bounds only queued
	// waiters so active granted leases/workers never block new jobs from queuing.
	if queuedCountLocked(queue) >= admitMaxWaiters {
		return nil, nil, CodeBusy, fmt.Errorf("%s: too many admission waiters for slice", CodeBusy)
	}
	if enforceCeiling && reserve > subtractFloor(maximum, s.admitSliceHeadroom(1)) {
		return nil, nil, CodeAdmitTooLarge, fmt.Errorf("%s: required reserve exceeds cap minus headroom", CodeAdmitTooLarge)
	}
	if request.exclusive {
		for _, existing := range queue.waiters {
			if existing.exclusiveActive() {
				return nil, nil, CodeAdmitExclusiveActive, fmt.Errorf(
					"%s: another exclusive request is already active on this slice (%s); retry when it completes",
					CodeAdmitExclusiveActive, exclusiveStateOf(existing))
			}
		}
	}
	if queue.seq == math.MaxInt64 {
		return nil, nil, CodeProtocol, fmt.Errorf("%s: admission arrival sequence overflow", CodeProtocol)
	}
	queue.seq++
	charge := bookingField(s.admitBookingFor(request, reserve), reserve)
	waiter = &admitWaiter{seq: queue.seq, reserve: reserve, charge: charge, grantCharge: charge, discountable: request.discountable, cpu: request.cpu, baseCPU: request.baseCPU, vram: request.vram, basis: basis, state: admitQueued, grantedCh: make(chan struct{}), enqueued: s.admitNowTime(), scopeID: request.scopeID, name: request.name, owner: request.owner, signature: boundedAdmitSignature(request.signature), exclusive: request.exclusive, exclusiveReason: request.exclusiveReason, exclusiveHolder: request.exclusiveHolder, parentScopeID: request.parentScopeID, high: request.high, service: request.service, allowServices: request.allowServices, laneKind: laneKindOf(request.signature), repo: request.repo, historyKey: s.admitHistoryKeyOf(request)}
	fastStats := request.stats
	if fastStats.TotalCount == 0 && request.familyStats.TotalCount > 0 {
		fastStats = request.familyStats
	}
	waiter.run.Estimate, waiter.run.Unknown = estimateRunFor(request)
	waiter.fastClass = classifyFastWaiter(waiter, s.smallLaneJobMax, request.timeoutMS, fastStats)
	// Its own runs only: never the family (other command lines of its program), nor a history that
	// other command lines share because a value in the signature is redacted.
	waiter.shortMeasured = measuredShort(request.stats) && !runner.SignatureHidesAValue(request.signature)
	anchorLeaseLocked(waiter, request.conn, request.clientPID, request.processStartTick)
	queue.waiters = append(queue.waiters, waiter)
	queue.signal()
	return queue, waiter, "", nil
}

func (q *sliceQueue) runEvaluator() {
	defer func() {
		if q.stopped != nil {
			close(q.stopped)
		}
	}()
	ticker := time.NewTicker(q.poll)
	defer ticker.Stop()
	for {
		// Park the 250ms ticker whenever 0 waiters are queued (even while
		// leases are actively granted); re-evaluation wakes immediately on
		// enqueue, release, sliceceiling, vram, or session_tiers signals.
		var tick <-chan time.Time
		q.mu.Lock()
		if hasQueuedWaitersLocked(q) {
			tick = ticker.C
		}
		q.mu.Unlock()
		if parking := q.server.admitEvaluatorParking; parking != nil {
			parking(tick != nil)
		}
		select {
		case <-q.kick:
			q.server.evaluateAdmitQueue(q)
		case <-tick:
			q.server.evaluateAdmitQueue(q)
		case <-q.stop:
			return
		}
	}
}

func (q *sliceQueue) signal() {
	select {
	case q.kick <- struct{}{}:
	default:
	}
}

func rejectFailfastQueuedLocked(queue *sliceQueue, now time.Time) {
	for _, waiter := range queue.waiters {
		if waiter == nil || waiter.state != admitQueued {
			continue
		}
		waiter.state = admitRejected
		waiter.outcome = admitOutcomeFailfast
		waiter.waitedMS = elapsedMilliseconds(waiter.enqueued, now)
		close(waiter.grantedCh)
	}
}

// waiterContendsWithHead reports whether a waiter behind `head` actually
// competes for any resource blocking `head`: a VRAM-only head only holds VRAM
// waiters, and a CPU-only head does not hold cpu==0 I/O waiters.
func waiterContendsWithHead(waiter *admitWaiter, headNeedsRAM, headNeedsCPU, headNeedsVRAM bool) bool {
	if headNeedsRAM && waiter.ledgerCharge() > 0 {
		return true
	}
	if headNeedsCPU && waiter.cpu > 0 {
		return true
	}
	if headNeedsVRAM && waiter.vram > 0 {
		return true
	}
	return false
}

func (s *Server) evaluateAdmitQueue(queue *sliceQueue) {
	// Fast pre-check under lock: handle failfast without cgroupfs I/O and skip
	// reading slice memory altogether when 0 waiters are queued.
	queue.mu.Lock()
	if queue.failfastTripped {
		rejectFailfastQueuedLocked(queue, s.admitNowTime())
		queue.mu.Unlock()
		return
	}
	if !hasQueuedWaitersLocked(queue) {
		_ = s.admitNowTime()
		queue.freezeHolderSeq = 0
		queue.mu.Unlock()
		return
	}
	queuePath := queue.path
	queue.mu.Unlock()

	// Read slice memory OUTSIDE queue.mu so cgroupfs syscalls never stall
	// concurrent enqueue/release/snapshot operations.
	current, maximum, reclaimable, memOK, _ := s.memoryReader()(queuePath)

	queue.mu.Lock()
	defer queue.mu.Unlock()
	tiers := tierTable(s.tiers.Load())
	now := s.admitNowTime()
	if queue.failfastTripped {
		rejectFailfastQueuedLocked(queue, now)
		return
	}
	for _, waiter := range queue.waiters {
		if waiter != nil && waiter.state == admitQueued {
			waiter.laneWait, waiter.heldByHead, waiter.blocked = "", false, 0
		}
	}
	if !memOK {
		if s.admitObserver != nil {
			s.observeAdmitPassLocked(queue, admitOrderLocked(queue, tiers, now), tiers, now)
		}
		return
	}
	maxHold := s.admitFreezeMaxHold
	phase := admitFreezePhaseAt(queue.freezeArmedAt, now, maxHold)
	if maxHold > 0 && phase == admitFreezeIdle && !queue.freezeArmedAt.IsZero() {
		queue.freezeArmedAt = time.Time{}
		phase = admitFreezeYield
	}
	gate := exclusiveGateLocked(queue)
	effectiveMaximum := maximum
	if !s.shimMode() {
		effectiveMaximum = s.admitEffectiveMaximum(queue.path, maximum)
	}
	restartFrozen := s.restartFrozenAt(now)
	ceilingCut := effectiveMaximum < maximum

	// Compute the evaluation order ONCE per pass and share it between the fast
	// pre-pass and the main walk.
	order := admitOrderLocked(queue, tiers, now)
	liveAnon := subtractFloor(current, reclaimable)
	unallocatedRAM, uncertainRAM, fixtureRAM, vramRamp := s.effectiveRampLocked(queue, now, liveAnon)
	cpuCeiling := s.cpuCeiling()
	var inPassRAM, inPassVRAM int64
	if !restartFrozen {
		inPassRAM, inPassVRAM = s.smallLanePassLocked(queue, order, gate, current, effectiveMaximum, reclaimable, unallocatedRAM, uncertainRAM, fixtureRAM, vramRamp, cpuCeiling, now)
	}

	var activeWorkersByParent map[string]int
	for _, w := range queue.waiters {
		if w != nil && w.state == admitGranted && w.accounted && w.isSubReservation() {
			if activeWorkersByParent == nil {
				activeWorkersByParent = map[string]int{}
			}
			activeWorkersByParent[w.parentScopeID]++
		}
	}

	var head *admitWaiter
	var headNeedsRAM, headNeedsCPU, headNeedsVRAM bool
	yieldGrantedCount := 0
	yieldGrantedBytes := int64(0)
	queuedAhead := 0
	for _, waiter := range order {
		if waiter.state != admitQueued {
			continue
		}
		if restartFrozen {
			waiter.waited = true
			waiter.blocked = admitBlockedRestartFreeze
			continue
		}
		if gate.blocks(queue, waiter) {
			waiter.waited = true
			waiter.blocked = admitBlockedExclusive
			if gate.draining != nil && waiter == gate.draining {
				waiter.joinContentionLocked(soloReadingLocked(queue, queuedAhead))
			} else {
				waiter.joinContentionLocked(contentionObserved)
			}
			queuedAhead++
			continue
		}
		fit := s.admitFitWithRampLocked(queue, waiter, current, effectiveMaximum, reclaimable, unallocatedRAM, uncertainRAM, fixtureRAM, vramRamp, inPassRAM, inPassVRAM, cpuCeiling)
		available, ramFits := fit.available, fit.ramFits
		fits := fit.all()
		waiter.blocked = fit.refused(ceilingCut)

		budgetWithheld := false
		headAgedRAM := head != nil && headNeedsRAM && waiterAgedPast(head, now, 2*defaultAdmitFreezeMaxHold)
		subExempt := waiter.isSubReservation() && !(headAgedRAM && activeWorkersByParent[waiter.parentScopeID] >= 1)
		protected := head != nil && !subExempt && waiterContendsWithHead(waiter, headNeedsRAM, headNeedsCPU, headNeedsVRAM)
		if protected && fits {
			switch {
			case head.pushSeq > 0:
				fits = false
				waiter.heldByHead = true
			case phase == admitFreezeYield:
				if yieldGrantedCount > 0 && addClamp(yieldGrantedBytes, waiter.ledgerCharge()) > admitBypassBudget(head) {
					fits = false
					waiter.heldByHead = true
				}
			case addClamp(head.bypassed, waiter.ledgerCharge()) > admitBypassBudget(head):
				fits = false
				budgetWithheld = true
				waiter.heldByHead = true
			}
		}
		if fits {
			s.grantWaiterLocked(queue, waiter, liveAnon)
			inPassRAM = addClamp(inPassRAM, waiter.ledgerCharge())
			if waiter.vram > 0 {
				inPassVRAM = addClamp(inPassVRAM, waiter.vram)
			}
			if waiter.isSubReservation() {
				if activeWorkersByParent == nil {
					activeWorkersByParent = map[string]int{}
				}
				activeWorkersByParent[waiter.parentScopeID]++
			}
			if protected {
				head.bypassed = addClamp(head.bypassed, waiter.ledgerCharge())
				if phase == admitFreezeYield {
					yieldGrantedCount++
					yieldGrantedBytes = addClamp(yieldGrantedBytes, waiter.ledgerCharge())
				}
			}
			continue
		}
		waiter.waited = true
		if ramFits {
			waiter.joinContentionLocked(contentionObserved)
		} else {
			waiter.joinContentionLocked(soloReadingLocked(queue, queuedAhead))
		}
		waiter.noteGrantableLocked(available)
		queuedAhead++
		if budgetWithheld && maxHold > 0 && phase == admitFreezeIdle {
			queue.freezeArmedAt = now
			phase = admitFreezeHold
		}
		if head == nil && !waiter.isSubReservation() && s.admitCouldFitBesideLocked(waiter, effectiveMaximum, laneOccupancy{}) {
			head = waiter
			headNeedsRAM, headNeedsCPU, headNeedsVRAM = !fit.ramFits, !fit.cpuFits, !fit.vramFits
			queue.freezeHolderSeq = waiter.seq
		}
	}
	if maxHold > 0 && phase != queue.freezeLogged {
		s.logAdmitFreezeTransition(queue, phase, now)
		queue.freezeLogged = phase
	}
	if head == nil {
		queue.freezeHolderSeq = 0
	}
	s.observeAdmitPassLocked(queue, order, tiers, now)
}

// admitFreezePhasePushed is the reported phase while a PUSHED head (AIRA-309) is
// holding every job-level waiter behind it. A pushed head never arms the duty
// cycle's anchor, so the derived phase alone would read "idle" — the opposite of
// the truth, on exactly the surfaces (`confine --list`, `aira top`'s footer,
// `--dump`) an operator reads to learn why the slice is frozen.
const admitFreezePhasePushed = "pushed"

// admitReportedPhaseLocked is the freeze phase every diagnostic surface reports:
// "pushed" while the last pass's protected head (freezeHolderSeq) is a pushed,
// still-queued waiter; otherwise "disabled" with the duty cycle off (a freeze may
// be blocking, so "idle" would state the opposite), else the derived phase.
// Diagnosis only; queue.mu must be held.
func (s *Server) admitReportedPhaseLocked(queue *sliceQueue, now time.Time) string {
	if queue.freezeHolderSeq != 0 {
		for _, waiter := range queue.waiters {
			if waiter != nil && waiter.seq == queue.freezeHolderSeq && waiter.state == admitQueued && waiter.pushSeq > 0 {
				return admitFreezePhasePushed
			}
		}
	}
	if s.admitFreezeMaxHold <= 0 {
		return "disabled"
	}
	return admitFreezePhaseAt(queue.freezeArmedAt, now, s.admitFreezeMaxHold).String()
}

type admitFit struct {
	available int64
	ramFits   bool
	cpuFits   bool
	vramFits  bool
}

func (f admitFit) all() bool { return f.ramFits && f.cpuFits && f.vramFits }

// queueRampLocked sums bookings of granted leases still within their initial
// RAM/VRAM ramp windows. Leases with zero grantedAt (synthetic test fixtures)
// count as ramping conservatively. queue.mu must be held.
func queueRampLocked(queue *sliceQueue, now time.Time) (ramRamp, vramRamp int64) {
	for _, w := range queue.waiters {
		if w == nil || w.state != admitGranted || !w.accounted {
			continue
		}
		if w.grantedAt.IsZero() || now.Sub(w.grantedAt) < admitRampWindow {
			ramRamp = addClamp(ramRamp, w.ledgerCharge())
		}
		if w.vram > 0 && (w.grantedAt.IsZero() || now.Sub(w.grantedAt) < vramRampWindow) {
			vramRamp = addClamp(vramRamp, w.vram)
		}
	}
	return ramRamp, vramRamp
}

// effectiveRampLocked separates grant-floor-tracked unallocated RAM ramp,
// legacy/synthetic uncertain RAM ramp, zero-grantedAt test fixtures, and
// VRAM ramp (including slow-allocating and ARDR-redeclared GPU leases past
// vramRampWindow). queue.mu must be held.
func (s *Server) effectiveRampLocked(queue *sliceQueue, now time.Time, liveAnon int64) (unallocatedRAM, uncertainRAM, fixtureRAM, vramRamp int64) {
	return s.effectiveRampForReadingLocked(queue, now, liveAnon, s.vramCurrent())
}

func (s *Server) effectiveRampForReadingLocked(queue *sliceQueue, now time.Time, liveAnon int64, snap vramSnapshot) (unallocatedRAM, uncertainRAM, fixtureRAM, vramRamp int64) {
	usedNow := int64(0)
	if snap.evaluated {
		usedNow = subtractFloor(snap.total, snap.free)
	}
	var coldVRAM []*admitWaiter
	for _, w := range queue.waiters {
		if w == nil || w.state != admitGranted || !w.accounted {
			continue
		}
		charge := w.ledgerCharge()
		if w.grantedAt.IsZero() {
			fixtureRAM = addClamp(fixtureRAM, charge)
		} else if now.Sub(w.grantedAt) < admitRampWindow {
			if w.ramGrantSet {
				expectedUsed := addClamp(w.ramGrantFloor, charge)
				if liveAnon < expectedUsed {
					rem := expectedUsed - liveAnon
					if rem > charge {
						rem = charge
					}
					unallocatedRAM = addClamp(unallocatedRAM, rem)
				}
			} else {
				uncertainRAM = addClamp(uncertainRAM, charge)
			}
		}
		if w.vram > 0 {
			if !w.vramGrantSet && w.vramConservative {
				if snap.evaluated {
					coldVRAM = append(coldVRAM, w)
				} else {
					vramRamp = addClamp(vramRamp, w.vram)
				}
				continue
			}
			if w.grantedAt.IsZero() || now.Sub(w.grantedAt) < vramRampWindow {
				vramRamp = addClamp(vramRamp, w.vram)
			} else if w.vramGrantSet && snap.evaluated {
				expectedUsed := addClamp(w.vramGrantFloor, w.vram)
				if usedNow < expectedUsed {
					rem := expectedUsed - usedNow
					if rem > w.vram {
						rem = w.vram
					}
					vramRamp = addClamp(vramRamp, rem)
				}
			}
		}
	}
	for _, w := range coldVRAM {
		w.vramGrantSet = true
		w.vramGrantFloor = addClamp(usedNow, vramRamp)
		vramRamp = addClamp(vramRamp, w.vram)
	}
	return unallocatedRAM, uncertainRAM, fixtureRAM, vramRamp
}

func (s *Server) recordVRAMGrantFloorLocked(queue *sliceQueue, waiter *admitWaiter, now time.Time, snap vramSnapshot) {
	if waiter.vram <= 0 {
		return
	}
	if snap.evaluated {
		_, _, _, priorVRAMRamp := s.effectiveRampForReadingLocked(queue, now, 0, snap)
		waiter.vramGrantSet = true
		waiter.vramGrantFloor = addClamp(subtractFloor(snap.total, snap.free), priorVRAMRamp)
	}
}

func (s *Server) reAnchorBooking(existing *admitWaiter, reserve int64) int64 {
	if existing.grantCharge > 0 && existing.grantCharge < reserve {
		return existing.grantCharge
	}
	if existing.discountable {
		return bookingField(s.pinChargeFor(true, reserve), reserve)
	}
	return bookingField(s.pinChargeFor(false, reserve), reserve)
}

// supervisorJobsLocked returns the count of non-sub-reservation granted leases.
// Falls back to scanning waiters if a test constructed sliceQueue directly
// without calling rederiveLedgerLocked. queue.mu must be held.
func supervisorJobsLocked(queue *sliceQueue) int {
	if queue.supervisorJobs > 0 || queue.outstandingJobs == 0 {
		return queue.supervisorJobs
	}
	count := 0
	found := false
	for _, w := range queue.waiters {
		if w != nil && w.state == admitGranted && w.accounted {
			found = true
			if !w.isSubReservation() {
				count++
			}
		}
	}
	if !found {
		return queue.outstandingJobs
	}
	return count
}

// admitHeadroomForWaiterLocked returns the slice headroom for one candidate
// waiter. COW worker sub-reservations are exempt from the 64 MiB per-supervisor
// multiplier. queue.mu must be held.
func (s *Server) admitHeadroomForWaiterLocked(queue *sliceQueue, waiter *admitWaiter) int64 {
	sup := supervisorJobsLocked(queue)
	if waiter != nil && waiter.isSubReservation() {
		if sup < 1 {
			sup = 1
		}
		return s.admitSliceHeadroom(sup)
	}
	return s.admitSliceHeadroom(addJobCountClamp(sup, 1))
}

func twoHorizonFitAvailable(current, effectiveMaximum, reclaimable, priorBookings, totalBookings, unallocatedRAM, uncertainRAM, fixtureRAM, headroom int64) int64 {
	liveAnon := subtractFloor(current, reclaimable)
	effectiveUncertain := uncertainRAM
	if fixtureRAM > 0 && liveAnon < priorBookings {
		room := priorBookings - liveAnon
		if fixtureRAM < room {
			room = fixtureRAM
		}
		effectiveUncertain = addClamp(effectiveUncertain, room)
	}
	return twoHorizonAvailableWithUnallocated(current, effectiveMaximum, reclaimable, priorBookings, totalBookings, effectiveUncertain, unallocatedRAM, headroom)
}

func (s *Server) admitFitWithRampLocked(queue *sliceQueue, waiter *admitWaiter, current, effectiveMaximum, reclaimable, unallocatedRAM, uncertainRAM, fixtureRAM, vramRamp, inPassRAM, inPassVRAM, cpuCeiling int64) admitFit {
	headroom := s.admitHeadroomForWaiterLocked(queue, waiter)
	var available int64
	if s.shimMode() {
		available = ledgerAvailable(effectiveMaximum, queue.outstanding, headroom)
	} else {
		priorBookings := subtractFloor(queue.outstanding, inPassRAM)
		available = twoHorizonFitAvailable(current, effectiveMaximum, reclaimable, priorBookings, queue.outstanding, addClamp(unallocatedRAM, inPassRAM), uncertainRAM, fixtureRAM, headroom)
	}
	ramFits := waiter.ledgerCharge() <= available
	// A job that needs no slot fits whatever the CPU ledger says (AIRA-438).
	cpuFits := waiter.cpu == 0 || waiter.cpu <= cpuAvailable(cpuCeiling, queue.cpuOrdinary())
	vramFits := waiter.vram == 0 || s.vramWaiterFitsLocked(waiter.vram, queue.vramOutstanding, addClamp(vramRamp, inPassVRAM))
	return admitFit{available: available, ramFits: ramFits, cpuFits: cpuFits, vramFits: vramFits}
}

func (s *Server) grantWaiterLocked(queue *sliceQueue, waiter *admitWaiter, liveAnon int64) {
	now := s.admitNowTime()
	if waiter.exclusive && waiter.allowServices {
		_, excluded := exclusiveDrainCheckLocked(queue, true)
		waiter.exclusiveExcludedServices = excluded
	}
	if !s.shimMode() || waiter.vram > 0 {
		unallocatedPrior, uncertainPrior, _, _ := s.effectiveRampLocked(queue, now, liveAnon)
		if !s.shimMode() {
			waiter.ramGrantSet = true
			waiter.ramGrantFloor = addClamp(liveAnon, addClamp(unallocatedPrior, uncertainPrior))
		}
		// The fit check has just passed on this reading. If it has expired since, it
		// still gives the floor; without one the lease would drop out of the ramp.
		var snap vramSnapshot
		if last := s.vramSnap.Load(); last != nil {
			snap = *last
			snap.evaluated = snap.total > 0
		}
		s.recordVRAMGrantFloorLocked(queue, waiter, now, snap)
	}
	waiter.state = admitGranted
	waiter.grantedAt = now
	waiter.accounted = true
	queue.outstanding, queue.cpuOutstanding, queue.vramOutstanding, queue.outstandingJobs = rederiveLedgerLocked(queue)
	if waiter.waited {
		waiter.outcome = "waited"
		waiter.waitedMS = elapsedMilliseconds(waiter.enqueued, now)
	} else {
		waiter.outcome = "immediate"
	}
	close(waiter.grantedCh)
}

func (s *Server) admitCouldFitBesideLocked(waiter *admitWaiter, effectiveMaximum int64, occ laneOccupancy) bool {
	if waiter.reserve > subtractFloor(effectiveMaximum, s.admitSliceHeadroom(addJobCountClamp(occ.jobs, 1)))-occ.pins {
		return false
	}
	if waiter.cpu > s.cpuCeiling()-occ.cpu {
		return false
	}
	if waiter.vram == 0 {
		return true
	}
	snap := s.vramCurrent()
	if !snap.evaluated {
		return false
	}
	return waiter.vram <= vramAdmitAvailable(s.vramBudgetBytes, snap.total, snap.total-occ.vram, s.vramHeadroomBytes(), occ.vram, 0)
}

// logAdmitFreezeTransition reports ONLY phase transitions, never a steady state:
// evaluator passes run at up to 4/s, so logging an ongoing freeze every pass
// would itself be a regression on a busy box. Called with queue.mu held.
func (s *Server) logAdmitFreezeTransition(queue *sliceQueue, phase admitFreezePhase, now time.Time) {
	queued := 0
	var holder *admitWaiter
	for _, waiter := range queue.waiters {
		if waiter == nil {
			continue
		}
		if waiter.state == admitQueued {
			queued++
		}
		if queue.freezeHolderSeq != 0 && waiter.seq == queue.freezeHolderSeq {
			holder = waiter
		}
	}
	if holder == nil {
		log.Printf("aira daemon: admission fairness-freeze %s on %s (%d queued)", phase, queue.path, queued)
		return
	}
	log.Printf("aira daemon: admission fairness-freeze %s on %s: head seq=%d reserve=%d queued-for=%s (%d also queued)",
		phase, queue.path, holder.seq, holder.reserve,
		now.Sub(holder.enqueued).Round(time.Second), subtractJobCount(queued, 1))
}

func subtractJobCount(value, subtract int) int {
	if value <= subtract {
		return 0
	}
	return value - subtract
}

// twoHorizonAvailable computes signed RAM availability under the unified
// booking-vs-cap + live-anon/ramp overcommit model:
//
//	liveAndRamp = min(liveAnon + rampBookings, max(liveAnon, totalBookings))
//	used        = max(liveAndRamp, alpha * totalBookings)
//	available   = (maximum - headroom) - used
//
// Ramping leases (< admitRampWindow) are protected at 100% of booking without
// double-counting fast-ramping liveAnon; steady leases are measured by liveAnon
// while alpha bounds aggregate overcommit.
func twoHorizonAvailable(current, maximum, reclaimable, totalBookings, rampBookings, headroom int64) int64 {
	return twoHorizonAvailableWithUnallocated(current, maximum, reclaimable, totalBookings, totalBookings, rampBookings, 0, headroom)
}

func twoHorizonAvailableWithUnallocated(current, maximum, reclaimable, priorBookings, totalBookings, uncertainRamp, unallocatedRamp, headroom int64) int64 {
	if current < 0 || maximum < 0 || priorBookings < 0 || totalBookings < 0 || uncertainRamp < 0 || unallocatedRamp < 0 || headroom < 0 || maximum <= headroom {
		return 0
	}
	if reclaimable < 0 {
		reclaimable = 0
	}
	liveAnon := subtractFloor(current, reclaimable)
	ceiling := maximum - headroom
	// Only uncertain (pre-existing/untracked) ramp may already overlap liveAnon;
	// tracked unallocated ramp and in-pass grants are strictly outside liveAnon
	// and are never clamped below liveAnon + unallocatedRamp.
	priorLiveAndRamp := addClamp(liveAnon, uncertainRamp)
	if liveAnon <= priorBookings && priorBookings < priorLiveAndRamp {
		priorLiveAndRamp = priorBookings
	}
	liveAndRamp := addClamp(priorLiveAndRamp, unallocatedRamp)
	alphaFloor := pctClamp(totalBookings, admitOvercommitAlphaPct)
	used := liveAndRamp
	if alphaFloor > used {
		used = alphaFloor
	}
	return ceiling - used
}

// checkedAvailable is the conservative 100%-booking physical-floor availability
// (retained for ci_dump and direct tests): ceiling - max(effectiveCurrent, outstanding).
func checkedAvailable(current, maximum, reclaimable, outstanding, headroom int64) int64 {
	if current < 0 || maximum < 0 || outstanding < 0 || headroom < 0 || maximum <= headroom {
		return 0
	}
	if reclaimable < 0 {
		reclaimable = 0
	}
	effectiveCurrent := subtractFloor(current, reclaimable)
	ceiling := maximum - headroom
	charge := outstanding
	if effectiveCurrent > charge {
		charge = effectiveCurrent
	}
	// SIGNED: ceiling and charge are both non-negative, so ceiling − charge cannot
	// overflow, and a charge past the ceiling is a legitimate negative available.
	return ceiling - charge
}

// ledgerAvailable is the CI (ci-shim / advisory) mode availability: the signed
// ledger ceiling − Σleases, with NO physical floor. In ci-shim mode nothing runs
// outside the container, so declared reserves + the container memory.max (the
// ceiling) are the whole truth (D4, design §7) — a large host-wide memory.current
// says nothing about this container and must not gate it. It reuses
// checkedAvailable with a zero physical reading, so the ceiling/headroom guards
// and the signed result are identical to the dev path's ledger term.
func ledgerAvailable(maximum, outstanding, headroom int64) int64 {
	return checkedAvailable(0, maximum, 0, outstanding, headroom)
}

// cpuCeiling is the CPU ceiling: R × NumCPU slots (design §7; AIRA-283), where R
// is the CPU-slots-per-core ratio recorded at install (`aira install
// --cpu-slots-per-core=R`, default 2) and read once in Serve. It is THE one
// ceiling function: every consumer (the up-front cpu-too-large refusal, the fit,
// worker-admit's probe and refusal, the CI dump) follows it. It is an INTEGER
// derived purely from the core count — no cgroup read, and no cpu.max is ever
// written; the R× over-provision caps admission busyness while the kernel
// time-shares on cpu.weight. The core count comes through the cpuCoreCounter seam
// so a test can pin a deterministic ceiling. This is the ONLY per-resource code
// CPU adds — admit/available/fit/release/wake are otherwise resource-agnostic.
//
// The ceiling is applied PER SLICE against queue.cpuOutstanding (D1, resolved to
// per-slice on the one-slice aira.slice assertion). Cores are a machine-wide
// resource; a second concurrent slice would let Σ across slices exceed R×NumCPU,
// so if concurrent slices are ever introduced this must become machine-wide.
func (s *Server) cpuCeiling() int64 {
	ratio := s.cpuSlotsPerCore
	if ratio < runner.MinCPUSlotsPerCore || ratio > runner.MaxCPUSlotsPerCore {
		// Only a Server literal built without NewServer reaches this; Serve
		// normalises the recorded ratio before storing it.
		ratio = runner.DefaultCPUSlotsPerCore
	}
	return int64(ratio) * int64(s.cpuCoreCounter()())
}

// cpuAvailable is the signed CPU-ledger availability, the sibling of
// checkedAvailable/ledgerAvailable for the CPU resource: ceiling − Σ(this slice's
// live lease cores). Signed like the RAM ledger — a slice momentarily over its CPU
// ceiling simply makes the next new admission wait. Cores are small integers, so
// the subtraction cannot overflow.
func cpuAvailable(ceiling, outstanding int64) int64 {
	return ceiling - outstanding
}

func (s *Server) timeoutAdmitWaiter(queue *sliceQueue, waiter *admitWaiter) {
	queue.mu.Lock()
	if waiter.state != admitQueued {
		queue.mu.Unlock()
		return
	}
	waiter.state = admitRejected
	waiter.outcome = "saturated"
	waiter.waitedMS = elapsedMilliseconds(waiter.enqueued, s.admitNowTime())
	close(waiter.grantedCh)
	queue.mu.Unlock()
	queue.signal()
}

func (s *Server) releaseAdmitWaiter(queue *sliceQueue, waiter *admitWaiter) {
	queue.mu.Lock()
	scopeID := waiter.scopeID
	released := releaseAdmitWaiterLocked(queue, waiter)
	queue.mu.Unlock()
	if released {
		s.notifyScopeLeaseReleased(scopeID)
		s.afterAdmitRelease(queue)
	}
}

// releaseAdmitWaiterAnchored is the socket-EOF release: the connection that anchored
// the lease discharges it on its own EOF, via the compare-and-release gate. conn is the
// releasing handler's own connection. See releaseAdmitWaiterLockedAnchored. It runs
// afterAdmitRelease only when it performed the discharge, and RETURNS whether it did.
//
// The returned bool is the S2a §16.2 (P1-B) anchor gate: a worker relay's peer-EOF
// kills+rmdirs its sibling scope ONLY when its own anchored release actually
// discharged — a stale connection whose lease was re-anchored to a live redial gets
// false here, so it never kills a mid-test worker (a release is idempotent; a kill
// is not).
func (s *Server) releaseAdmitWaiterAnchored(queue *sliceQueue, waiter *admitWaiter, conn net.Conn) bool {
	queue.mu.Lock()
	scopeID := waiter.scopeID
	released := releaseAdmitWaiterLockedAnchored(queue, waiter, conn)
	queue.mu.Unlock()
	if released {
		s.notifyScopeLeaseReleased(scopeID)
		s.afterAdmitRelease(queue)
	}
	return released
}

// releaseAdmitWaiterLockedAnchored is compare-and-release (design §3, Inv 4), with
// queue.mu ALREADY HELD: it discharges the lease ONLY if the EOF is from the connection
// that is CURRENTLY the anchor — i.e. waiter.anchor still IS conn. A re-declare on a new
// connection overwrote the anchor (anchorLeaseLocked), so this stale connection's later
// EOF releases nothing. The compare is direct identity on the live net.Conn the handler
// holds for the lease's lifetime — NO generation value is captured, so none can be
// captured in a critical section separate from the SET that set it (the reconnect-race
// lost-lease bug this avoids by construction).
//
// This is the primary release path: every lease is released by its current-anchor
// connection's EOF (S15's worker-lease EOF reuses THIS variant). The unconditional
// releaseAdmitWaiterLocked is retained for the remaining reclaim paths that are NOT
// keyed on a releasing connection — the operator `confine --kill`, the exclusive
// unwedge, the physical-reap stale-lease backstop (S14 deleted the scan-derived
// vanished branch), and the tests. A socket-EOF release must NOT route through the
// unconditional form, or the anchor gate is bypassed.
//
// The caller runs afterAdmitRelease once it has dropped queue.mu, and only when this
// returned true.
func releaseAdmitWaiterLockedAnchored(queue *sliceQueue, waiter *admitWaiter, conn net.Conn) bool {
	if waiter.state == admitReleased {
		return false
	}
	// conn == nil is refused defensively: an anchored compare-and-release must match a
	// REAL connection, never release on a nil==nil coincidence. Since S13 deleted the
	// dump/reload layer every granted lease is anchored to a live connection (no nil
	// anchors exist), so this is belt-and-braces rather than a reachable guard, but it
	// keeps the illegal nil match unrepresentable.
	if conn == nil || waiter.anchor != conn {
		return false
	}
	return releaseAdmitWaiterLocked(queue, waiter)
}

// releaseAdmitWaiterLocked is the ledger discharge itself, with queue.mu ALREADY
// HELD by the caller. It reports whether THIS call performed the transition, so
// a caller can never log or count a reclaim that a concurrent release had
// already done.
//
// AIRA-68 split this out of releaseAdmitWaiter so the stale-lease sweep can make
// its final validation and its discharge ONE critical section: validating under
// the lock, dropping it, and then discharging would leave a window in which the
// facts the reclaim proof rests on change under the sweep. The physical-reap
// backstop (the only stale-lease reclaim path left after S14 deleted the scan)
// still relies on that single-critical-section discharge.
//
// The caller must run afterAdmitRelease once it has dropped queue.mu, and only
// when this returned true.
func releaseAdmitWaiterLocked(queue *sliceQueue, waiter *admitWaiter) bool {
	if waiter.state == admitReleased {
		return false
	}
	if waiter.state == admitGranted && waiter.accounted && waiter.vram > 0 {
		for _, other := range queue.waiters {
			if other == nil || other == waiter || !other.vramGrantSet {
				continue
			}
			if other.seq > waiter.seq || !other.grantedAt.Before(waiter.grantedAt) {
				other.vramGrantFloor = subtractFloor(other.vramGrantFloor, waiter.vram)
			}
		}
	}
	for index, candidate := range queue.waiters {
		if candidate == waiter {
			copy(queue.waiters[index:], queue.waiters[index+1:])
			queue.waiters[len(queue.waiters)-1] = nil
			queue.waiters = queue.waiters[:len(queue.waiters)-1]
			break
		}
	}
	waiter.state = admitReleased
	// Discharge is a re-derive, not a subtraction: this waiter is now removed
	// from queue.waiters AND marked admitReleased, so re-deriving over the
	// survivors drops its ledgerCharge() exactly when it drops any granted &&
	// accounted lease -- which is what makes "outstanding returns to exactly zero"
	// true rather than approximate. The grant and this release are the ledger's
	// only two mutation points, both re-deriving through the one accessor under
	// this lock.
	// S5. Re-derives BOTH resources: the released lease's RAM (outstanding) and its
	// cores (cpuOutstanding) drop together, so the per-slice CPU sum the fit-check
	// reads returns the freed cores immediately on the next pass.
	queue.outstanding, queue.cpuOutstanding, queue.vramOutstanding, queue.outstandingJobs = rederiveLedgerLocked(queue)
	return true
}

// afterAdmitRelease runs the post-discharge work, after the caller has dropped
// queue.mu.
func (s *Server) afterAdmitRelease(queue *sliceQueue) {
	// This is only the coalescing, lock-free signal: evaluateAdmitQueue must
	// never be called synchronously from this release path, which has just held
	// queue.mu. It is also the ONLY thing making a freed reserve visible to a
	// waiter immediately rather than at the next 250ms poll, so it is pinned by
	// TestAfterAdmitReleaseKicksTheQueue (AIRA-33 deleted the test that used to
	// carry that assertion alongside a governor one).
	//
	// S5: a CPU release is per-slice (D1, resolved to per-slice), exactly like a RAM
	// release — it frees cores only in THIS slice's ledger, so kicking this queue is
	// sufficient to wake its own CPU-blocked waiters. No cross-queue signal: there is
	// no machine-wide CPU ledger for another slice to be waiting on.
	queue.signal()
	// AIRA-228. A population that has drained takes its fairness-freeze state
	// with it, so the next one starts idle. This is the exact decision point the
	// deleted pruneAdmitQueue used (registry lock, then queue lock, then "is it
	// still empty?"), so a request that slipped in between the release and this
	// check keeps the anchor, exactly as it kept the old queue.
	s.admitRegistryMu.Lock()
	if s.admitQueue == queue {
		queue.mu.Lock()
		if len(queue.waiters) == 0 {
			queue.freezeArmedAt, queue.freezeHolderSeq, queue.freezeLogged = time.Time{}, 0, admitFreezeIdle
		}
		queue.mu.Unlock()
	}
	s.admitRegistryMu.Unlock()
}

// retireAdmitQueue stops the admission queue's evaluator and forgets the queue.
// Serve calls it once at shutdown, after every connection (and so every lease
// and waiter) has drained.
func (s *Server) retireAdmitQueue() {
	s.admitRegistryMu.Lock()
	queue := s.admitQueue
	s.admitQueue = nil
	s.admitRegistryMu.Unlock()
	if queue != nil {
		queue.stopOnce.Do(func() { close(queue.stop) })
	}
}

// writeAdmitFrame writes one admit reply under admitWriteTimeout, through the
// admitWriteFrame test seam when one is installed.
func (s *Server) writeAdmitFrame(conn net.Conn, frame any) error {
	_ = conn.SetWriteDeadline(time.Now().Add(admitWriteTimeout))
	if s.admitWriteFrame != nil {
		return s.admitWriteFrame(conn, frame)
	}
	return writeFrame(conn, frame)
}

// writeAdmitFailClosed refuses a NEW admission the daemon cannot evaluate
// (Invariant 6): an unresolvable slice or an unreadable slice/container budget.
// It NEVER emits a grant — a grant-shaped `unevaluated` here is launched UNCAPPED
// by the runner.
//
// An exclusive request gets the specific U_ADMIT_EXCLUSIVE_UNESTABLISHED (the
// same code the ci-shim exclusive refusal and the drain-abort use) purely for
// HONESTY: the runner's fail() already refuses ANY exclusive request before the
// flock fallback (admission_linux.go), so both codes refuse exclusivity — this
// one just carries the precise reason to the client instead of the generic
// "exchange did not complete". An ordinary refusal routes through the runner's
// fail() to the flock fallback in the interim (S13 replaces that with reconnect +
// re-request); --require-admission already fails closed on any non-admitted state.
func (s *Server) writeAdmitFailClosed(conn net.Conn, exclusive bool, reason string) {
	if strings.TrimSpace(reason) == "" {
		reason = "slice budget unreadable"
	}
	if exclusive {
		s.writeAdmitError(conn, CodeAdmitExclusiveUnestablished,
			CodeAdmitExclusiveUnestablished+": "+reason+" — an empty slice could not be established for an exclusive request")
		return
	}
	s.writeAdmitError(conn, CodeUnavailable, CodeUnavailable+": "+reason)
}

func (s *Server) writeAdmitError(conn net.Conn, code, message string) {
	_ = s.writeAdmitFrame(conn, errorFrame(code, message))
}

// saturatedDiagnosisLocked builds the AIRA-149 diagnosis half of a saturated
// rejection. queue.mu must be held, which is where the latch fields are written.
//
// Every value is one this request already established: the DAEMON-RESOLVED
// reserve (not the client's own unresolved request, which is what the message
// used to print under the word "reserve"), the request-entry ceiling, the
// latched contention reading, and the capacity the gate last computed for this
// waiter. Nothing here is consulted by any decision, and Basis keeps its exact
// "reject:saturated" spelling -- validRunnerAdmitRejection pins it, and a
// mismatch would drop the client into the unaccounted flock fallback.
//
// The grantable figure is COPIED out of the waiter rather than aliased, so the
// payload cannot observe a later write once queue.mu is released.
func saturatedDiagnosisLocked(waiter *admitWaiter, reserve, ceiling int64) admitRejection {
	rejection := admitRejection{
		Required: reserve,
		Ceiling:  ceiling,
		Basis:    "reject:saturated",
	}
	if waiter == nil {
		rejection.Contention = admitContentionToken(contentionUnset)
		return rejection
	}
	rejection.Contention = admitContentionToken(waiter.contention)
	if waiter.lastGrantable != nil {
		grantable := *waiter.lastGrantable
		rejection.Grantable = &grantable
	}
	return rejection
}

const maxExclusiveBlockingScopes = 5

func formatExclusiveBlockerAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	default:
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
}

// blockingScopesSummaryLocked returns up to maxExclusiveBlockingScopes oldest
// active leases blocking an `--exclusive` drain, formatted as "<name> (<age>)"
// (or "<name> (<age>, service)" for service scopes). When allowServices is
// true, service scopes are excluded because they did not block the drain.
// Any blocking service scopes beyond the top maxExclusiveBlockingScopes are
// also appended so drain-timeout diagnostics always name them.
// queue.mu must be held.
func blockingScopesSummaryLocked(queue *sliceQueue, now time.Time, allowServices bool) []string {
	type blocker struct {
		label   string
		started time.Time
		seq     int64
		service bool
	}
	var running []blocker
	for _, w := range queue.waiters {
		if w == nil || w.state != admitGranted || !w.accounted {
			continue
		}
		if allowServices && w.service {
			continue
		}
		label := ""
		if name, _, _, ok := w.scopeMeta(); ok && name != "" {
			label = name
		} else if w.name != "" {
			label = w.name
		} else if w.scopeID != "" {
			label = w.scopeID
		} else {
			label = fmt.Sprintf("lease-%d", w.seq)
		}
		started := w.grantedAt
		if started.IsZero() {
			started = w.enqueued
		}
		running = append(running, blocker{label: label, started: started, seq: w.seq, service: w.service})
	}
	if len(running) == 0 {
		return nil
	}
	slices.SortFunc(running, func(a, b blocker) int {
		if !a.started.Equal(b.started) {
			if a.started.IsZero() {
				return 1
			}
			if b.started.IsZero() {
				return -1
			}
			if a.started.Before(b.started) {
				return -1
			}
			return 1
		}
		if a.seq < b.seq {
			return -1
		}
		if a.seq > b.seq {
			return 1
		}
		return 0
	})
	formatBlocker := func(item blocker) string {
		hasAge := !item.started.IsZero() && !now.IsZero()
		switch {
		case hasAge && item.service:
			return fmt.Sprintf("%s (%s, service)", item.label, formatExclusiveBlockerAge(now.Sub(item.started)))
		case hasAge:
			return fmt.Sprintf("%s (%s)", item.label, formatExclusiveBlockerAge(now.Sub(item.started)))
		case item.service:
			return fmt.Sprintf("%s (service)", item.label)
		default:
			return item.label
		}
	}
	limit := len(running)
	if limit > maxExclusiveBlockingScopes {
		limit = maxExclusiveBlockingScopes
	}
	out := make([]string, 0, limit+1)
	for _, item := range running[:limit] {
		out = append(out, formatBlocker(item))
	}
	if len(running) > limit {
		extraServices := 0
		for _, item := range running[limit:] {
			if item.service {
				out = append(out, formatBlocker(item))
				extraServices++
			}
		}
		if remaining := len(running) - limit - extraServices; remaining > 0 {
			out = append(out, fmt.Sprintf("+%d more", remaining))
		}
	}
	return out
}

// tooLargeRefusalAdvice is the case-specific half of the E_ADMIT_TOO_LARGE
// message (AIRA-165, carried from AIRA-151 G3 / AIRA-153 G6). The numbers half
// is unchanged and unconditional: `required`, `cap_minus_headroom` and `basis`
// are printed in EVERY case, and this only says what to DO about them.
//
// This line named no escape hatch at all, and the one place that did -- the
// generated agent guide -- gives a SINGLE instruction for the whole population:
// "pin --memory-reserve at or below the printed cap_minus_headroom". That is
// exactly the wrong thing to tell an operator whose request arrived with the
// reserve already pinned. AIRA-153 narrowed the population enough for the split
// to be tractable: after it, a terminal refusal is an over-ceiling per-signature
// ESTIMATE, an OOM ESCALATION at or above FIT(ceiling), or a CLIENT-PINNED
// reserve over the ceiling.
//
// A fourth arm exists because AIRA-153 §3.2 routes one more population here
// deliberately -- a PRIOR on a slice too small for any viable fitted reserve
// (fit == 0), and the same prior refused at the enqueue re-check when the
// ceiling tightened behind it -- and telling that operator that "this command's
// own measurement" is too large would be a fabricated cause: a prior is a guess,
// and this function must never claim it measured anything.
//
// The case is decided by the basis TERM, never by comparing numbers, on the
// AIRA-149 rule that a label names the term that ACTED: `pinned:client` is
// returned at resolveAdmitReserve's first line and nowhere else,
// and `estimate:oom-escalated` only where the escalation strictly set the value.
// Every other `estimate:` term is this command's own history (AIRA-341 deleted
// the one machine-wide `estimate:` prior). Trailing tokens (`,oom-on-record`,
// `,ceiling-fitted`, `,ceiling-clamped`) qualify the term, they do not replace
// it, so they are trimmed before the match rather than pattern-matched around.
//
// An UNRECOGNISED basis gets no advice at all rather than a plausible-looking
// guess: the refusal still names both numbers and the basis, and AIRA does not
// invent a cause it cannot establish.
//
// That same rule bounds what the `pinned:client` arm may SAY, and it is the one
// arm whose cause the daemon genuinely cannot establish (build review, Fable
// BLOCK). The only fact at this call site is the wire flag, and `pinned=true`
// arrives on live paths where the operator passed no flag at all:
//
//   - `aira confine -- docker run --memory=X` on an UNPINNED job.
//     runner.ContainerPlan.ResolveReserve charges the container's own limit and
//     re-marks the request pinned, so an operator who passed nothing can be
//     refused here.
//   - `aira confine-reserve`, which pins the pytest governor's default-sized
//     per-test reservation.
//   - Any non-estimating client request (`!req.DaemonEstimateMemory`), which
//     internal/runner/admission_linux.go sends with `pinned=true`.
//
// So the arm asserts only what the wire establishes -- the reserve was pinned
// CLIENT-SIDE, so AIRA neither sized it nor fitted it to this slice -- and names
// the possible origins AS possibilities. Naming a confine flag as the cause
// would be exactly the fabrication the default arm's empty return exists to
// avoid. What survives unchanged is the ACTION (a --memory-reserve of at most
// cap_minus_headroom, or a larger slice) and the property that this arm never
// tells the operator to pin, which is the instruction the whole ticket exists to
// stop giving to a request that is already pinned.
//
// covers: AIRA-165
func tooLargeRefusalAdvice(basis string) string {
	term := basis
	if comma := strings.IndexByte(term, ','); comma >= 0 {
		term = term[:comma]
	}
	switch {
	case term == "pinned:client":
		return "this reserve was PINNED on the client side, so AIRA neither sized it nor fitted it to this slice, and it is larger than this slice can grant; which pin is not established here -- it may be a --memory-reserve, --memory-max or --delegate-ram passed to confine, a `docker run --memory` limit AIRA charged for an otherwise unpinned job, or an `aira confine-reserve` worker reservation; give it a --memory-reserve of at most cap_minus_headroom -- lower the one you passed, or set one -- or run where the slice is larger"
	case term == "estimate:oom-escalated":
		return "this command was OOM-killed here, and the reserve its own recorded peak justifies is larger than this slice can grant; it does not fit on this slice -- run where the slice is larger rather than retrying it unchanged"
	case strings.HasPrefix(term, "estimate:"):
		return "this is AIRA's estimate from this command's OWN measured peak history, and it exceeds what this slice can grant; pin a smaller --memory-reserve only if you know the real need is smaller, otherwise this command cannot run on this slice"
	case strings.HasPrefix(term, "fallback:"):
		return "this number is AIRA's blind default for a command it has not measured, not a measurement of this one, and this slice cannot grant even that; pin a --memory-reserve you know this command fits in, or run where the slice is larger"
	default:
		return ""
	}
}

func (s *Server) writeAdmitRejection(conn net.Conn, code string, rejection admitRejection) {
	message := code + ": " + rejection.Basis
	if code == CodeAdmitTooLarge {
		message = fmt.Sprintf("%s: required=%d cap_minus_headroom=%d basis=%s", code, rejection.Required, rejection.Ceiling, rejection.Basis)
		// Appended, never substituted: the numbers and the basis keep their exact
		// spelling and position, so every existing reader of this line is unaffected
		// and the advice is additive.
		if advice := tooLargeRefusalAdvice(rejection.Basis); advice != "" {
			message += " -- " + advice
		}
	}
	// AIRA-268. Readable VRAM refusal messages (code-prefixed, so confineErrorCode
	// extracts the code for the exit-status map exactly as for the RAM refusals).
	if code == CodeAdmitVRAMTooLarge {
		message = fmt.Sprintf("%s: declared VRAM %d exceeds the GPU budget %d (basis=%s)", code, rejection.Required, rejection.Ceiling, rejection.Basis)
	}
	if code == CodeAdmitVRAMUnavailable {
		message = fmt.Sprintf("%s: a job declared VRAM but there is no up-to-date GPU reading — sysmon is stopped or failing, or without sysmon there is no GPU or nvidia-smi failed (basis=%s)", code, rejection.Basis)
	}
	// AIRA-247. Code-prefixed like the refusals above, so confineErrorCode extracts
	// E_ADMIT_FAILFAST_TRIPPED for the exit-status map (bucket 1). It names the
	// cause rather than any RAM figure — a trip is not a capacity condition.
	if code == CodeAdmitFailfastTripped {
		message = fmt.Sprintf("%s: a --fail-fast task in this slice failed; the CI gate is aborting, so no further jobs are admitted (basis=%s)", code, rejection.Basis)
	}
	// AIRA-328. Code-prefixed for the same extraction; names what happened and
	// that nothing ran.
	if code == CodeAdmitCancelled {
		message = fmt.Sprintf("%s: this job was cancelled by `aira confine --kill` while it was still waiting for admission; nothing ran (basis=%s)", code, rejection.Basis)
	}
	if code == CodeAdmitSaturated && rejection.Exclusive == admitExclusiveDraining && len(rejection.BlockingScopes) > 0 {
		message = fmt.Sprintf("%s: %s -- exclusive drain timed out; blocking scopes: %s", code, rejection.Basis, strings.Join(rejection.BlockingScopes, ", "))
	}
	frame := errorFrame(code, message)
	frame.Data, _ = json.Marshal(rejection)
	_ = s.writeAdmitFrame(conn, frame)
}

func (s *Server) admitNowTime() time.Time {
	if s.admitNow != nil {
		return s.admitNow()
	}
	return time.Now()
}

func elapsedMilliseconds(start, end time.Time) int64 {
	if end.Before(start) {
		return 0
	}
	return end.Sub(start).Milliseconds()
}

// admitCodedError carries the wire code a validation failure must be reported
// with. Callers hardcoded CodeProtocol before AIRA-58; that is wrong for a
// wait-ceiling refusal, which the runner only treats as terminal when it arrives
// as CodeAdmitWaitTooLong. Anything without an explicit code stays CodeProtocol.
type admitCodedError struct {
	code string
	err  error
}

func (e admitCodedError) Error() string { return e.err.Error() }

func (e admitCodedError) Unwrap() error { return e.err }

func admitErrorCode(err error) string {
	var coded admitCodedError
	if errors.As(err, &coded) {
		return coded.code
	}
	return CodeProtocol
}

func validateAdmitArgs(args map[string]any, waitCeilingMs int64) (admitRequest, error) {
	// AIRA-185 widened the count and added `reason` to the allowlist below.
	// S5 added `cpu`. S2a §4/§16 REMOVED `delegate_ram` (a delegate job is now an
	// ordinary confine job; the daemon no longer reads a delegate flag), narrowing
	// the count to 13. All prior additions were ADDITIVE: no existing field changed
	// meaning, and (bar cpu, the second ledger resource) no admission, gate or
	// emptiness decision reads the others.
	// AIRA-340 added the optional `priority` field (widening the count to 15).
	// Additive and absent-means-normal; see the parse below for why an OLDER
	// daemon's refusal of it is the wire-compatibility story.
	// AIRA-324 added the optional `discountable` field (16), on the same no-bump
	// pattern: the client sends it only when true, and an older daemon's
	// allow-list refusal of it is re-asked once without it (the job is then
	// booked at its full pin, today's behaviour).
	if len(args) < 3 || len(args) > 23 {
		return admitRequest{}, fmt.Errorf("%s: admit requires slice, reserve, optional max_wait_ms/cpu/cpu_pinned/timeout_ms/vram/signature/command_key/repo/cwd/pinned/exclusive/exclusive_holder/parent_scope_id/reason/priority/discountable/service/allow_services, and an optional complete scope_id/name/owner tuple", CodeProtocol)
	}
	for name := range args {
		if name != "slice" && name != "reserve" && name != "cpu" && name != "cpu_pinned" && name != "timeout_ms" && name != "vram" && name != "max_wait_ms" && name != "signature" && name != "command_key" && name != "repo" && name != "cwd" && name != "pinned" && name != "scope_id" && name != "name" && name != "owner" && name != "exclusive" && name != "exclusive_holder" && name != "parent_scope_id" && name != "reason" && name != "priority" && name != "discountable" && name != "service" && name != "allow_services" {
			return admitRequest{}, fmt.Errorf("%s: unexpected admit field %q", CodeProtocol, name)
		}
	}
	slice, ok := args["slice"].(string)
	slice = strings.TrimSpace(slice)
	if !ok || slice == "" {
		return admitRequest{}, fmt.Errorf("%s: admit slice must be a non-empty string", CodeProtocol)
	}
	reserve, ok := exactAdmitInt64(args["reserve"])
	if !ok || reserve < 0 || reserve > admitMaxReserve {
		return admitRequest{}, fmt.Errorf("%s: admit reserve must be in [0,%d]", CodeProtocol, admitMaxReserve)
	}
	cpu := int64(0)
	hasCPU := false
	if raw, exists := args["cpu"]; exists {
		hasCPU = true
		cpu, ok = exactAdmitInt64(raw)
		if !ok || cpu < 0 {
			return admitRequest{}, fmt.Errorf("%s: admit cpu must be a non-negative integer", CodeProtocol)
		}
	}
	cpuPinned := false
	if raw, exists := args["cpu_pinned"]; exists {
		var valid bool
		cpuPinned, valid = raw.(bool)
		if !valid {
			return admitRequest{}, fmt.Errorf("%s: admit cpu_pinned must be boolean", CodeProtocol)
		}
	}
	timeoutMS := int64(0)
	if raw, exists := args["timeout_ms"]; exists {
		timeoutMS, ok = exactAdmitInt64(raw)
		if !ok || timeoutMS < 0 {
			return admitRequest{}, fmt.Errorf("%s: admit timeout_ms must be a non-negative integer", CodeProtocol)
		}
	}
	// AIRA-268. vram is OPTIONAL (absent → 0, ungated). STRUCTURAL validation only:
	// non-negative. The budget/ceiling refusals are decided at enqueue.
	vram := int64(0)
	if raw, exists := args["vram"]; exists {
		vram, ok = exactAdmitInt64(raw)
		if !ok || vram < 0 {
			return admitRequest{}, fmt.Errorf("%s: admit vram must be a non-negative integer", CodeProtocol)
		}
	}
	// S13: max_wait_ms is OPTIONAL. The confine client no longer sends it (a launch
	// blocks until granted or reconnects on a daemon restart, never self-expiring —
	// design §4/§6). Present-and-zero selects NON-BLOCKING mode. Absent → a blocking
	// wait with no timeout.
	maxWait := int64(0)
	nonBlocking := false
	if raw, exists := args["max_wait_ms"]; exists {
		parsed, ok := exactAdmitInt64(raw)
		if !ok {
			return admitRequest{}, fmt.Errorf("%s: admit max_wait_ms must be an integer", CodeProtocol)
		}
		if parsed < 0 {
			parsed = 0
		}
		nonBlocking = parsed == 0
		maxWait = parsed
	}
	// AIRA-58: REFUSE, never silently substitute. The old behaviour clamped to a
	// hardcoded 30 minutes with no error, no warning, and no field in
	// AdmitResponse in which an effective value could have been reported — and
	// because the response is only written at GRANT time, a clamped caller could
	// not have learned the truth until after waiting the wrong duration. Refusing
	// here tells them synchronously, before anything is enqueued.
	if maxWait > waitCeilingMs {
		return admitRequest{}, admitCodedError{
			code: CodeAdmitWaitTooLong,
			err: fmt.Errorf("%s: admit max_wait_ms %d exceeds the ceiling of %d ms (%s)",
				CodeAdmitWaitTooLong, maxWait, waitCeilingMs, time.Duration(waitCeilingMs)*time.Millisecond),
		}
	}
	signature := ""
	if raw, exists := args["signature"]; exists {
		var valid bool
		signature, valid = raw.(string)
		if !valid {
			return admitRequest{}, fmt.Errorf("%s: admit signature must be a string", CodeProtocol)
		}
	}
	commandKey := ""
	if raw, exists := args["command_key"]; exists {
		var valid bool
		commandKey, valid = raw.(string)
		if !valid {
			return admitRequest{}, fmt.Errorf("%s: admit command_key must be a string", CodeProtocol)
		}
	}
	repo := ""
	if raw, exists := args["repo"]; exists {
		text, valid := raw.(string)
		if !valid || (text != "" && !validConfineReportRepo(text)) {
			return admitRequest{}, fmt.Errorf("%s: admit repo must be \"none\" or 16 lowercase hex digits", CodeProtocol)
		}
		repo = text
	}
	cwd := ""
	if raw, exists := args["cwd"]; exists {
		text, valid := raw.(string)
		if !valid || strings.ContainsRune(text, 0) || len(text) > 4096 {
			return admitRequest{}, fmt.Errorf("%s: admit cwd must be a valid path string", CodeProtocol)
		}
		cwd = text
	}
	pinned := false
	if raw, exists := args["pinned"]; exists {
		var valid bool
		pinned, valid = raw.(bool)
		if !valid {
			return admitRequest{}, fmt.Errorf("%s: admit pinned must be boolean", CodeProtocol)
		}
	}
	// AIRA-101.
	exclusive := false
	if raw, exists := args["exclusive"]; exists {
		var valid bool
		exclusive, valid = raw.(bool)
		if !valid {
			return admitRequest{}, fmt.Errorf("%s: admit exclusive must be boolean", CodeProtocol)
		}
	}
	// AIRA-185. A free-text label for WHY this slice is being held, which the
	// identity fields cannot carry: `name` must be a valid confine identity (no
	// spaces, no colons) and must match the scope id, so "deploy: slice-ceiling
	// flip" satisfies neither constraint.
	//
	// DIAGNOSTIC ONLY. It is retained on the waiter, reported in the snapshot, and
	// read by nothing that decides anything — not sliceProvablyEmpty, not the
	// exclusive gate, not the reaper — so a malformed or hostile value can only
	// change what an operator is shown. Bounded here for the same availability
	// reason `signature` is (see boundedAdmitSignature).
	exclusiveReason := ""
	if raw, exists := args["reason"]; exists {
		text, valid := raw.(string)
		if !valid {
			return admitRequest{}, fmt.Errorf("%s: admit reason must be a string", CodeProtocol)
		}
		exclusiveReason = boundedAdmitReason(text)
	}
	exclusiveHolder := ""
	if raw, exists := args["exclusive_holder"]; exists {
		text, valid := raw.(string)
		if !valid {
			return admitRequest{}, fmt.Errorf("%s: admit exclusive_holder must be a string", CodeProtocol)
		}
		exclusiveHolder = strings.TrimSpace(text)
		// ONE scope-id grammar and ONE parser. The value is only ever compared for
		// equality, so a malformed one would be harmless in practice — but this
		// codebase already had a second, looser acceptance path admit ids the
		// scanner could then not see, and the fix was to stop having two.
		if exclusiveHolder != "" {
			if _, _, _, _, parsed := runner.ParseConfineScopeID(exclusiveHolder); !parsed {
				return admitRequest{}, fmt.Errorf("%s: admit exclusive_holder is not a canonical scope id", CodeProtocol)
			}
		}
	}
	parentScopeID := ""
	if raw, exists := args["parent_scope_id"]; exists {
		text, valid := raw.(string)
		if !valid {
			return admitRequest{}, fmt.Errorf("%s: admit parent_scope_id must be a string", CodeProtocol)
		}
		parentScopeID = strings.TrimSpace(text)
		if parentScopeID != "" {
			if _, _, _, _, parsed := runner.ParseConfineScopeID(parentScopeID); !parsed {
				return admitRequest{}, fmt.Errorf("%s: admit parent_scope_id is not a canonical scope id", CodeProtocol)
			}
		}
	}
	// AIRA-340. `priority` is "high" or "normal"; anything else (another word, a
	// non-string) is refused, never read as normal: a priority the caller asked
	// for and silently did not get is a fake pass. The client sends it ONLY when
	// high, so a normal launch's wire is byte-identical to before. No protocol
	// bump: this allowlist already REFUSES an unknown field, so an OLDER daemon
	// answers a high request E_DAEMON_PROTOCOL ("unexpected admit field"); the
	// client re-asks once without the field and prints a notice that the job runs
	// at NORMAL priority — visible, never a silent normal.
	high := false
	if raw, exists := args["priority"]; exists {
		text, valid := raw.(string)
		switch {
		case !valid:
			return admitRequest{}, fmt.Errorf("%s: admit priority must be a string", CodeProtocol)
		case text == runner.ConfinePriorityHigh:
			high = true
		case text == runner.ConfinePriorityNormal:
		default:
			return admitRequest{}, fmt.Errorf("%s: admit priority must be %q or %q", CodeProtocol, runner.ConfinePriorityHigh, runner.ConfinePriorityNormal)
		}
	}
	// AIRA-324. `discountable` is a boolean, sent by the client only when true.
	// It is refused, never ignored, on every request that is not a scope-backed,
	// pinned, non-exclusive job-level launch: those are exactly the requests the
	// discount must never reach (spec section 5.2, "who is discounted"), and a
	// field accepted and then silently dropped would hide a client bug.
	discountable := false
	if raw, exists := args["discountable"]; exists {
		value, valid := raw.(bool)
		if !valid {
			return admitRequest{}, fmt.Errorf("%s: admit discountable must be boolean", CodeProtocol)
		}
		discountable = value
	}
	service := false
	if raw, exists := args["service"]; exists {
		value, valid := raw.(bool)
		if !valid {
			return admitRequest{}, fmt.Errorf("%s: admit service must be boolean", CodeProtocol)
		}
		service = value
	}
	allowServices := false
	if raw, exists := args["allow_services"]; exists {
		value, valid := raw.(bool)
		if !valid {
			return admitRequest{}, fmt.Errorf("%s: admit allow_services must be boolean", CodeProtocol)
		}
		allowServices = value
	}
	if allowServices && !exclusive {
		return admitRequest{}, admitCodedError{
			code: CodeAdmitArgumentInvalid,
			err:  fmt.Errorf("%s: admit allow_services requires exclusive", CodeAdmitArgumentInvalid),
		}
	}
	if service {
		if exclusive {
			return admitRequest{}, admitCodedError{
				code: CodeAdmitArgumentInvalid,
				err:  fmt.Errorf("%s: admit service cannot be combined with exclusive", CodeAdmitArgumentInvalid),
			}
		}
		if parentScopeID != "" {
			return admitRequest{}, admitCodedError{
				code: CodeAdmitArgumentInvalid,
				err:  fmt.Errorf("%s: admit service cannot be combined with parent_scope_id", CodeAdmitArgumentInvalid),
			}
		}
	}
	if discountable {
		switch {
		case !pinned:
			return admitRequest{}, fmt.Errorf("%s: admit discountable requires pinned: only an operator's own pin may be discounted", CodeProtocol)
		case exclusive:
			return admitRequest{}, fmt.Errorf("%s: admit discountable cannot be combined with exclusive", CodeProtocol)
		case parentScopeID != "":
			return admitRequest{}, fmt.Errorf("%s: admit discountable cannot be combined with parent_scope_id", CodeProtocol)
		}
		if _, hasScope := args["scope_id"]; !hasScope {
			return admitRequest{}, fmt.Errorf("%s: admit discountable requires the scope_id, name and owner tuple: a scope-less reservation has no cap", CodeProtocol)
		}
	}
	if service {
		discountable = true
		if !cpuPinned {
			cpu = 0
		}
	}
	// A sub-reservation (`confine-reserve`, an aitest claim) has no launch flag
	// and is already exempt from every freeze; a hand-crafted one may not claim
	// the high tier either.
	if high && parentScopeID != "" {
		return admitRequest{}, fmt.Errorf("%s: admit priority high is for job-level launches and cannot accompany parent_scope_id", CodeProtocol)
	}
	// A SCOPED request is job-level work by definition, so it may not also declare
	// itself somebody's sub-reservation: that combination would let a hand-crafted
	// request claim the drain exemption while being exactly the new job-level work
	// a drain exists to hold back. The blast radius is only a degraded
	// measurement, like the holder token, but the refusal is one line.
	if parentScopeID != "" {
		if _, hasScope := args["scope_id"]; hasScope {
			return admitRequest{}, fmt.Errorf("%s: admit parent_scope_id is for sub-reservations and cannot accompany scope_id", CodeProtocol)
		}
	}
	// AIRA-185. `reason` is reported ONLY through the exclusive state, so on a
	// non-exclusive request there is nowhere to attribute it and nothing would
	// ever render it. REFUSED rather than accepted-and-discarded, on the AIRA-82
	// discipline: a field the caller asked for and silently did not get is the
	// confidently-wrong reporting this codebase exists to refuse. Every real
	// producer (`aira drain wait`) always sets exclusive, and the runner drops a
	// stray reason before it reaches the wire, so this refusal is reachable only
	// by a hand-crafted request.
	if exclusiveReason != "" && !exclusive {
		return admitRequest{}, fmt.Errorf("%s: admit reason describes an exclusive hold and requires exclusive", CodeProtocol)
	}
	if exclusive {
		// A nested exclusive inside a hold could never satisfy the emptiness rule
		// (its own holder keeps outstandingJobs >= 1), so it would sit blocked until
		// its ceiling. Refuse synchronously instead of accepting a request that
		// cannot succeed.
		if exclusiveHolder != "" {
			return admitRequest{}, fmt.Errorf("%s: admit exclusive cannot be combined with exclusive_holder", CodeProtocol)
		}
		if parentScopeID != "" {
			return admitRequest{}, fmt.Errorf("%s: admit exclusive cannot be combined with parent_scope_id", CodeProtocol)
		}
		// An exclusive request gets its own, much lower ceiling than the shared one:
		// it holds up every other session on this machine while it drains. REFUSED,
		// never clamped (AIRA-58), and with the terminal code the client already
		// handles before the structured-payload branch, so it can never degrade into
		// the unaccounted flock fallback.
		if exclusiveCeiling := admitExclusiveWaitCeiling(); maxWait > exclusiveCeiling.Milliseconds() {
			return admitRequest{}, admitCodedError{
				code: CodeAdmitWaitTooLong,
				err: fmt.Errorf("%s: admit max_wait_ms %d exceeds the exclusive-request ceiling of %d ms (%s)",
					CodeAdmitWaitTooLong, maxWait, exclusiveCeiling.Milliseconds(), exclusiveCeiling),
			}
		}
	}
	scopeID, hasScope := args["scope_id"]
	name, hasName := args["name"]
	owner, hasOwner := args["owner"]
	if hasScope || hasName || hasOwner {
		if !hasScope || !hasName || !hasOwner {
			return admitRequest{}, fmt.Errorf("%s: admit scope_id, name, and owner must be supplied together", CodeProtocol)
		}
		scopeText, scopeOK := scopeID.(string)
		nameText, nameOK := name.(string)
		ownerText, ownerOK := owner.(string)
		// ONE parser, runner's own, rather than a regex restating the grammar
		// beside it: the two drifted apart (build-review, Sol) and a scope id the
		// regex admitted but the scanner's parser rejected was admitted and then
		// invisible to every scan and reaper.
		embeddedName, _, _, embeddedOwner, parsed := runner.ParseConfineScopeID(scopeText)
		if !scopeOK || !parsed {
			return admitRequest{}, fmt.Errorf("%s: admit scope_id is not canonical", CodeProtocol)
		}
		if !nameOK || runner.ValidateConfineIdentity(nameText) != nil {
			return admitRequest{}, fmt.Errorf("%s: admit name is invalid", CodeProtocol)
		}
		if embeddedName != nameText {
			return admitRequest{}, fmt.Errorf("%s: admit name does not match scope_id", CodeProtocol)
		}
		// The key is the lease's kind (isWorkerScopeID), and a worker lease's scope is
		// killed when its holder disconnects. Only worker-admit mints such an id.
		if runner.IsAitestWorkerScopeName(embeddedName) {
			return admitRequest{}, fmt.Errorf("%s: admit scope_id %q is reserved for aitest workers", CodeProtocol, scopeText)
		}
		if !ownerOK || runner.ValidateConfineOwner(ownerText) != nil {
			return admitRequest{}, fmt.Errorf("%s: admit owner is invalid", CodeProtocol)
		}
		// BIND a persisted owner to the claimed one (AIRA-52 hardening,
		// build-review, Sol). The scope id is the durable ownership record, so an
		// unbound pair would let a client persist one owner while the daemon
		// accounted another — "scope_id=...@victim" with "owner=me" — and after a
		// restart the scan would read victim as an ATTESTED owner nobody claimed.
		//
		// ASYMMETRIC on purpose. A tail that DISAGREES with the claim is
		// impersonation and is refused. A MISSING tail is not: it means the client
		// persisted no claim at all, which is exactly the pre-AIRA-52 behaviour —
		// the daemon accounts the owner in memory and the job reads as unowned
		// after a restart, so the kill guard demands --steal. Refusing that case
		// too would buy no safety and would hard-break every session whose
		// installed binary predates this change the moment the daemon restarts,
		// with no protocol-version bump to signal it.
		expectedOwner := ownerText
		if expectedOwner == runner.ConfineUnknownOwner {
			expectedOwner = ""
		}
		if embeddedOwner != "" && embeddedOwner != expectedOwner {
			return admitRequest{}, fmt.Errorf("%s: admit owner does not match scope_id", CodeProtocol)
		}
		return admitRequest{slice: slice, reserve: reserve, cpu: cpu, hasCPU: hasCPU, cpuPinned: cpuPinned, timeoutMS: timeoutMS, vram: vram, maxWait: maxWait, nonBlocking: nonBlocking, signature: signature, commandKey: commandKey, repo: repo, cwd: cwd, pinned: pinned, scopeID: scopeText, name: nameText, owner: ownerText, exclusive: exclusive, exclusiveReason: exclusiveReason, exclusiveHolder: exclusiveHolder, parentScopeID: parentScopeID, high: high, discountable: discountable, service: service, allowServices: allowServices}, nil
	}
	if exclusive {
		return admitRequest{}, fmt.Errorf("%s: admit exclusive requires the scope_id, name and owner tuple", CodeProtocol)
	}
	return admitRequest{slice: slice, reserve: reserve, cpu: cpu, hasCPU: hasCPU, cpuPinned: cpuPinned, timeoutMS: timeoutMS, vram: vram, maxWait: maxWait, nonBlocking: nonBlocking, signature: signature, commandKey: commandKey, repo: repo, cwd: cwd, pinned: pinned, exclusiveReason: exclusiveReason, exclusiveHolder: exclusiveHolder, parentScopeID: parentScopeID, high: high, discountable: discountable, service: service, allowServices: allowServices}, nil
}

func exactAdmitInt64(value any) (int64, bool) {
	switch value := value.(type) {
	case int:
		return int64(value), true
	case int64:
		return value, true
	case float64:
		if value < math.MinInt64 || value > math.MaxInt64 || value != math.Trunc(value) {
			return 0, false
		}
		return int64(value), true
	case json.Number:
		parsed, err := value.Int64()
		return parsed, err == nil
	case string:
		parsed, err := strconv.ParseInt(value, 10, 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

// readSliceMemory is the REAL path's reading: a slice whose memory.max is `max`
// has no ceiling to book against, so it is refused as unevaluated. Unchanged
// behaviour, now expressed as the refusal it is on top of the usage read.
func readSliceMemory(path string) (cur, max, reclaimable int64, ok bool, reason string) {
	current, limit, reclaim, ok, reason := readSliceMemoryUsage(path)
	if !ok {
		return 0, 0, 0, false, reason
	}
	if limit <= 0 {
		return 0, 0, 0, false, "unbounded"
	}
	return current, limit, reclaim, true, ""
}

// readSliceMemoryUsage reads a cgroup's LIVE usage and, separately, whatever
// limit it declares — reporting limit==0 for `max` rather than refusing.
//
// The split exists because the two callers legitimately disagree about what an
// unbounded memory.max means (AIRA-121 F1). On the real path a slice with no
// limit has no ceiling and admission must refuse. In ci-shim mode the ceiling is
// the RECORDED BUDGET, not the cgroup's own limit, so an unbounded memory.max is
// not a refusal at all — it is precisely the multi-container-per-node case
// --memory-max exists to serve (GCP Batch with taskCountPerNode > 1), where the
// container's own cgroup still has a perfectly real memory.current to book
// against. Refusing there sent readShimMemory to host-wide meminfo, whose
// MemTotal-MemAvailable is not namespaced, and every job in the container then
// answered E_ADMIT_TOO_LARGE for its whole life.
func readSliceMemoryUsage(path string) (cur, max, reclaimable int64, ok bool, reason string) {
	currentData, err := os.ReadFile(filepath.Join(path, "memory.current"))
	if err != nil {
		return 0, 0, 0, false, "read-error"
	}
	maxData, err := os.ReadFile(filepath.Join(path, "memory.max"))
	if err != nil {
		return 0, 0, 0, false, "read-error"
	}
	current, valid := parseAdmitMemory(currentData)
	if !valid {
		return 0, 0, 0, false, "parse-error"
	}
	var limit int64
	if strings.TrimSpace(string(maxData)) != "max" {
		limit, valid = parseAdmitMemory(maxData)
		if !valid {
			return 0, 0, 0, false, "parse-error"
		}
	}
	// current and limit are already guaranteed >= 0 by parseAdmitMemory (valid
	// implies non-negative), and checkedAvailable independently guards current<0
	// before the reclaimable discount — so no further negative check is needed here.
	statData, err := os.ReadFile(filepath.Join(path, "memory.stat"))
	if err == nil {
		// The slab figure is deliberately DISCARDED here: this is AIRA-21's
		// reclaimable page-cache discount and its meaning must not change.
		// AIRA-103's ceiling signal is the only consumer of slab_reclaimable.
		reclaimable, _, valid = parseSliceMemoryStat(statData)
	}
	if err != nil || !valid {
		sliceMemoryStatDegradeOnce.Do(func() {
			log.Printf("aira daemon: slice memory.stat unavailable or incomplete; using raw memory.current")
		})
		reclaimable = 0
	}
	return current, limit, reclaimable, true, ""
}

// readSliceMemoryHigh reads a cgroup's memory.high SOFT limit for AIRA-127's
// operator surface. It is a REPORTING read and nothing else: no admission
// decision consults memory.high, which is reclaim pressure rather than a bound.
//
// It returns three distinguishable outcomes and never collapses them, because
// they call for different words on the bar. A parsed number is "set". The
// literal `max` is "none" — a POSITIVE fact that no soft limit is configured,
// which is the normal state of an aira.slice installed without --memory-high.
// An unreadable or unparsable file is "unevaluated", and its zero must never be
// drawn as a limit sitting at the bar's origin.
func readSliceMemoryHigh(path string) (int64, string) {
	data, err := os.ReadFile(filepath.Join(path, "memory.high"))
	if err != nil {
		return 0, runner.ConfineSliceHighUnevaluated
	}
	text := strings.TrimSpace(string(data))
	if text == "max" {
		return 0, runner.ConfineSliceHighNone
	}
	value, valid := parseAdmitMemory([]byte(text))
	if !valid {
		return 0, runner.ConfineSliceHighUnevaluated
	}
	return value, runner.ConfineSliceHighSet
}

// parseSliceMemoryStat returns the file-LRU reclaimable total — AIRA-21's
// admission discount, whose meaning is unchanged — and, SEPARATELY,
// slab_reclaimable.
//
// The split is load-bearing rather than tidy. AIRA-103's ceiling signal must
// subtract slab as well (MemAvailable credits most of GLOBAL reclaimable slab,
// so leaving the slice's share inside its "non-reclaimable footprint"
// double-counts it, permissively), while admission's own discount must keep
// counting exactly what it counted before. Returning slab as a third value
// rather than folding it into the first keeps both true without a second parser
// over the same file. An absent slab_reclaimable line reports zero rather than a
// failed parse: it is optional for the signal and required by neither caller.
func parseSliceMemoryStat(data []byte) (reclaimable, slabReclaimable int64, ok bool) {
	var inactiveFile, activeFile int64
	var inactiveFound, activeFound bool
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || value < 0 {
			continue
		}
		switch fields[0] {
		case "inactive_file":
			inactiveFile, inactiveFound = value, true
		case "active_file":
			activeFile, activeFound = value, true
		case "slab_reclaimable":
			slabReclaimable = value
		}
	}
	if !inactiveFound || !activeFound {
		return 0, 0, false
	}
	return addClamp(inactiveFile, activeFile), slabReclaimable, true
}

func parseAdmitMemory(data []byte) (int64, bool) {
	text := strings.TrimSpace(string(data))
	if text == "" || len(strings.Fields(text)) != 1 {
		return 0, false
	}
	value, err := strconv.ParseInt(text, 10, 64)
	return value, err == nil && value >= 0
}

func resolveAdmitSlicePath(slice string) (string, bool, string) {
	mount, err := runner.UnifiedCgroupMount()
	if err != nil {
		return "", false, "slice-not-found"
	}
	current, err := runner.CurrentCgroupPath(mount)
	if err != nil {
		return "", false, "slice-not-found"
	}
	return resolveAdmitSlicePathAt(slice, mount, current)
}

func resolveAdmitSlicePathAt(slice, mount, current string) (string, bool, string) {
	slice = strings.TrimSpace(slice)
	if slice == "" || admitHasParentComponent(slice) {
		return "", false, "slice-not-found"
	}
	mountAbs, err := filepath.Abs(mount)
	if err != nil {
		return "", false, "slice-not-found"
	}
	mountCanonical, err := filepath.EvalSymlinks(mountAbs)
	if err != nil {
		return "", false, "slice-not-found"
	}
	var candidates []string
	if filepath.IsAbs(slice) {
		candidates = []string{slice}
	} else if !strings.ContainsRune(slice, filepath.Separator) && strings.HasSuffix(slice, ".slice") {
		for cursor := filepath.Clean(current); admitPathWithin(mountCanonical, cursor); cursor = filepath.Dir(cursor) {
			if filepath.Base(cursor) == slice {
				candidates = append(candidates, cursor)
			}
			candidates = append(candidates, filepath.Join(cursor, slice))
			if filepath.Clean(cursor) == filepath.Clean(mountCanonical) {
				break
			}
		}
	} else {
		candidates = []string{filepath.Join(mountCanonical, slice)}
	}
	for _, candidate := range candidates {
		candidateAbs, absErr := filepath.Abs(candidate)
		if absErr != nil || !admitPathWithin(mountCanonical, candidateAbs) {
			continue
		}
		canonical, evalErr := filepath.EvalSymlinks(candidateAbs)
		if evalErr != nil || !admitPathWithin(mountCanonical, canonical) {
			continue
		}
		if stat, statErr := os.Stat(canonical); statErr == nil && stat.IsDir() {
			return canonical, true, ""
		}
	}
	return "", false, "slice-not-found"
}

func admitHasParentComponent(path string) bool {
	for _, component := range strings.FieldsFunc(filepath.ToSlash(path), func(r rune) bool { return r == '/' }) {
		if component == ".." {
			return true
		}
	}
	return false
}

func admitPathWithin(root, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
