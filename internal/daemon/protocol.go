// Package daemon implements the mandatory per-user coordination transport.
package daemon

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/store"
)

// ProtocolVersion 6 (was 5): AIRA-39 moved aitest worker-scope CREATION from
// the CLI into the daemon. The JSON shape of WorkerAdmitResponse is unchanged,
// but its SEMANTICS are not, and both mixed-version directions lose
// containment SILENTLY: an old client against a new daemon re-creates the
// already-created scope, gets EEXIST, prints "local-placement-failed", and
// supervisor.py's _disable_daemon then runs the whole suite UNCONFINED; a new
// client against an old daemon finds no scope at all and reaches the same
// fallback. A version mismatch instead answers E_DAEMON_PROTOCOL, which
// supervisor.py treats as terminal and reports unevaluated — loud, per this
// project's own honesty rule. Bumping this REQUIRES an atomic reinstall of the
// PATH binary alongside the daemon restart.
//
// ProtocolVersion 7 (was 6): AIRA-42/45/83(b) restructured WorkerAdmitResponse
// itself. It gained the `class` and `detail` fields, and its `reason` values
// lost their "reject:"/"fallback:" prose prefixes — the prefixes WERE the
// disposition, and `class` now is. A client compiled against 6 reads a 7
// response's reason, finds neither prefix, and falls through its cascade to
// "the daemon is unavailable", i.e. the whole suite unconfined: the same
// silent-containment-loss direction 6 was cut for. The version moves with the
// shape, and this bump carries the same atomic-reinstall requirement as 6.
// ProtocolVersion 8 (was 7): AIRA-35 changed WorkerAdmitResponse's SHAPE again.
// It lost the required `memory_high` and gained `swap_cap`, and aitest worker
// scopes stopped getting a memory.high write while gaining memory.swap.max=0.
// Both mixed-version directions are unsafe, which is the whole reason this
// number exists:
//
//   - An OLD daemon with a NEW supervisor: the grant carries memory_high and no
//     swap_cap. The new supervisor ACCEPTS it (memory_high is simply an unknown
//     key now, deliberately, so a stale field cannot kill a run) and
//     _note_swap_cap_state is silent on an ABSENT token, because absent means
//     "a daemon predating this field", not "unsafe". So the run would proceed
//     with workers that have the 420-second memory.high livelock AND no swap
//     cap at all -- i.e. no containment -- and nothing would say so. That is
//     precisely the silent-containment-loss direction versions 6 and 7 were cut
//     for, and neither the wire nor the supervisor can detect it: only the
//     version can.
//   - A NEW daemon with an OLD supervisor: the old _OUTCOME_GRANT_FIELDS still
//     requires memory_high, so every grant becomes a contract violation and the
//     whole suite is reported unevaluated with a diagnostic naming the wrong
//     problem and offering no remedy.
//
// A version mismatch instead answers E_DAEMON_PROTOCOL, which the worker-admit
// client classifies admission-unusable with the actual remedy ("reinstall with
// `aira install` and restart aira-daemon.service"). This bump carries the same
// atomic-reinstall requirement as 6 and 7 -- and it matters more here than
// usual, because aira-daemon.service is a PERSISTENT unit while the relay and
// the embedded pylib come from the PATH binary, so a rebuild without a restart
// is the normal way to end up mixed.
//
// ProtocolVersion 9 (was 8): AIRA-179 gave the `rant` request a target
// selector (`project`/`prefix` args) that the DAEMON interprets by swapping the
// store the request runs against. The frame shape is unchanged; the semantics
// of a rant request are not. core.Do does not refuse an argument a handler
// never reads, so an OLD daemon serving a NEW client accepts
// `aira rant --prefix AIRA ...`, ignores the selector, and files the rant in
// the CALLER's project -- a silent wrong-project write, the exact fabrication
// the feature refuses by name everywhere else (E_DAEMON_UNAVAILABLE in-core,
// E_RANT_INVALID for an unreadable selector, E_NOT_ADOPTED for an
// unresolvable one). Nothing below this layer can detect that direction: only
// the version can. The new-daemon/old-client direction is harmless (no
// selector, local rant). Same atomic reinstall+restart requirement as 6-8.
//
// ProtocolVersion 10 (was 9): the admission-counter rebuild (S5/S7). Two
// coupled wire changes, both silent below this layer:
//   - S5 added a `cpu` arg (integer cores) to the `admit` request — the second
//     ledger resource. Its bump was deferred to here (admission_linux.go).
//   - S7 froze the version-frozen re-declare frame (design §4). (The signed
//     `ceiling − Σleases` ledger it serves landed EARLIER — S2 introduced it, S4 made
//     it the admission gate — NOT at S7; S7 only froze the re-declare frame and carried
//     the S5 `cpu`-arg bump above.) An OLD (v0.5 / proto-9) client's NEW admission must
//     now be refused LOUDLY — a re-declare (the ARDR frame, sniffed BEFORE this check in
//     server.go) is the ONLY cross-version path, so an unbumped version would let a
//     proto-9 client's new admission negotiate against a signed-ledger daemon that no
//     longer speaks its shape.
//
// ProtocolVersion 11 (was 10): the admission-counter rebuild (S15) rebuilt the
// worker-admit path onto the same signed ledger, which changed the worker-admit
// wire's SHAPE and its SEMANTICS, both silent below this layer:
//   - WorkerAdmitResponse gained parent_scope_id (the suite scope-id a worker
//     lease sub-reserves under, echoed so the relay can re-declare it VERBATIM),
//     and available_bytes / available_cpu (the non-blocking probe's current
//     ledger headroom).
//   - max_wait_ms semantics inverted: PRESENT-and-zero is now a non-blocking
//     SNAPSHOT that takes no reservation (it used to be a speculative
//     try-acquire that could GRANT); ABSENT or PRESENT-and-positive is a
//     BLOCKING queue-lease claim. The old max-wait ceiling validation is gone.
//
// An OLD (proto-10) worker-admit client speaking the try-acquire contract must
// be refused LOUDLY rather than silently mis-served against the snapshot daemon.
// The re-declare (ARDR) frame remains sniffed BEFORE this check, so a suite's
// held worker leases still re-anchor across the upgrade.
//
// The re-declare frame is deliberately NOT gated by this number: it is sniffed
// by its magic ahead of the proto check precisely so an upgrade (OLD client ↔
// NEW daemon) can re-anchor its leases. Same atomic reinstall+restart
// requirement as 6-10.
//
// ProtocolVersion 12 (was 11): the aitest v0.7 S2a daemon-authoritative slice
// changed the worker-admit and confine-admit wire in three coupled ways, all
// silent below this layer:
//   - parent_scope_id became a REQUIRED worker-admit REQUEST field. Under S2a a
//     worker scope is a first-class SIBLING directly under the slice, no longer
//     NESTED under the suite's outer scope, so the daemon can no longer DERIVE
//     the parent from the worker's outer cgroup path — the request must declare
//     it explicitly, and an empty one is REFUSED (design §16d). An OLD proto-11
//     client omits the field and expects the daemon to derive it from a nested
//     placement; against a NEW daemon that neither derives nor accepts an empty
//     value, the worker's sub-reservation would silently fail to anchor.
//   - delegate_ram was REMOVED from the `admit` allowlist. S2a §4/§16 collapsed
//     `--delegate-ram` into an ordinary confine job, so the daemon no longer
//     reads a delegate flag; the allowlist narrowed and now REFUSES a stray
//     delegate_ram field rather than silently ignoring it.
//   - scope_ceiling was DROPPED from the grant (AdmitResponse). The AIRA-15
//     delegate scope ceiling — a containment cap sized many times the reserve —
//     was retired with the collapse: a delegate parent's memory.max is now its
//     ordinary reserve, so there is no separate ceiling for the grant to carry.
//
// An OLD proto-11 client speaking the pre-collapse worker-admit contract must be
// refused LOUDLY rather than silently mis-served against the sibling-topology
// daemon. The re-declare (ARDR) frame remains sniffed BEFORE this check, so a
// suite's held worker leases still re-anchor across the upgrade. Same atomic
// reinstall+restart requirement as 6-11.
//
// ProtocolVersion 13 (was 12): AIRA-261 added estimated_cpu to the worker-admit REQUEST —
// the per-test @aira_cpu reservation, charged against the daemon's existing per-slice
// R×NumCPU cpu ledger instead of the hardcoded DefaultConfineCPUCores. The field is
// OPTIONAL (absent ⇒ the floor), so the wire shape is purely additive; the bump exists so
// a NEW client that sends estimated_cpu is refused LOUDLY by an OLD proto-12 daemon rather
// than silently mis-served — an old daemon would ignore the field and charge one core,
// re-introducing exactly the CPU oversubscription the reservation prevents. Same atomic
// reinstall+restart requirement as 6-12; ARDR is sniffed BEFORE the version check, so a
// suite's held worker leases still re-anchor across the upgrade.
// ProtocolVersion 14 (was 13): AIRA-268 added `vram` to the confine-admit REQUEST
// (the declared GPU VRAM, a third conjunctive admission resource). The admit field
// is OPTIONAL (absent ⇒ 0, not a GPU job, ungated), so the wire shape is purely
// additive; the bump exists so a NEW client that declares vram is refused LOUDLY by
// an OLD proto-13 daemon rather than silently admitted ungated, re-introducing
// exactly the VRAM oversubscription the gate prevents. Same atomic reinstall+restart
// requirement as 6-13.
//
// ARDR (the daemon-restart re-declare frame) does NOT carry vram in this build — a
// deliberate deferral (AIRA-248). Across a daemon restart a surviving GPU lease
// re-anchors with vram=0, so the ledger term under-counts until the job would
// re-declare; the PHYSICAL-FREE-VRAM floor is the sole post-restart protection, and
// it holds for the common case: an already-running job's VRAM is reflected in
// nvidia-smi `free`, so the floor still gates new admissions. The narrow gap is a
// job admitted just before the restart whose VRAM has not yet ramped — accepted as a
// documented limitation within the reservation model's bounded-over-admit envelope,
// not silently. Adding VRAMBytes to the frozen ARDR codec closes it if it ever bites.
//
// ProtocolVersion 15 (was 14): AIRA-284 added `turn_id` and `resolve_ticket` to the
// add-compute-event store-op payload (domain.ComputeEventInput: TurnID, ResolveTicket)
// and `duplicate` to its result. The daemon decodes store-op payloads STRICTLY, so an
// OLD proto-14 daemon would reject a NEW client's spend-add outright; the bump makes
// that a loud E_DAEMON_PROTOCOL instead of an opaque decode failure, and stops an OLD
// client from silently writing mod rows with no idempotency key to a NEW daemon. Same
// atomic reinstall+restart requirement as 6-14; ARDR is sniffed BEFORE the version
// check, so a suite's held worker leases still re-anchor across the upgrade.
//
// AIRA-340 added the optional `priority` field to the confine-admit REQUEST WITHOUT
// a bump, deliberately. The vram entry above bumped so an old daemon would refuse a
// new field loudly; here validateAdmitArgs' allowlist already does that per request,
// so a bump would only add a refusal of EVERY confine during a client/daemon skew.
// Measured 2026-11-14 against the live proto-15 daemon that predates the field:
// `--priority high` -> `E_DAEMON_PROTOCOL: unexpected admit field "priority"`; a
// launch without --priority ran normally (the client omits the field unless high).
// The client answers exactly that refusal by re-asking once without the field and
// printing a notice that the job queues at NORMAL priority, so a hook or Makefile
// carrying `--priority high` keeps working until the daemon is restarted (queue
// order is never a safety property; contrast `exclusive`, which refuses). An old
// client never sends the field, and absent means normal.
//
// AIRA-324 added the optional `discountable` field to the confine-admit REQUEST and
// the optional `charge` field to its grant, WITHOUT a bump, on AIRA-340's pattern.
// The client sends `discountable` only when true (a scope-backed job capped at the
// operator's own --memory-reserve); a daemon that predates it refuses the frame in
// validateAdmitArgs' allowlist, before any enqueue, with `E_DAEMON_PROTOCOL:
// unexpected admit field "discountable"` (a discountable request carries at most
// 12 fields, under the old 15-field count guard, so the allowlist is the only
// path; measured against the live pre-324 daemon with
// docs/dev/aira-324-old-daemon-probe.py). The client re-asks once without the
// field, so the job is booked at its full pin, which is what that daemon books
// every job at. The grant's `charge` is sent only for a discounted grant, which
// only a request carrying `discountable` can get, so an old client (which never
// sends it) never receives one. Neither side needs the other installed first.
//
// AIRA-323 added four optional fields to the confine-report REQUEST (`wall_ms`,
// `wait_ms`, `started_at_ms`, `repo`: a finished job's run time, admission wait,
// start time and repository identity) WITHOUT a bump, following AIRA-340. A daemon
// that predates them refuses such a frame with E_DAEMON_PROTOCOL from its count
// guard or its field allowlist, before it writes anything; the client
// (runner.ReportPeakSample) answers that code by re-sending the report ONCE
// without the four fields, so the peak/OOM/budget sample is kept and only the four
// facts of that run are lost until the daemon restarts. An old client never sends
// them, and absent is stored NULL. Admission frames are unchanged, so a bump would
// only add refusals at the cutover.
//
// AIRA-381 added the confine-session-tier management verb and the optional
// `session_tiers` field of the confine-list REPLY WITHOUT a bump, following
// AIRA-340: no admit, re-declare or store-op frame changes. A daemon that predates
// the verb answers it from project dispatch with an unrelated code; measured
// 2026-11-27 against the live pre-381 daemon from outside any project:
// `E_CONFIG_INVALID: scope options are incomplete`, exit 2, which the client keeps
// and to which it appends the restart hint (withOldDaemonManagementHint). An old
// client decodes the list reply without DisallowUnknownFields, so it ignores the
// new field, and absent reads as unevaluated in a new client.
const (
	ProtocolVersion = 15
	MaxFrameBytes   = 16 << 20
	StoreOpBodyMax  = uint64(store.StoreOpBodyMax)
)

const (
	CodeUnavailable    = "E_DAEMON_UNAVAILABLE"
	CodeTimeout        = "E_DAEMON_TIMEOUT"
	CodeProjectInvalid = "E_DAEMON_PROJECT_INVALID"
	CodeProtocol       = "E_DAEMON_PROTOCOL"
	// CodeResponseTooLarge (AIRA-280) answers a reply the daemon built but could
	// not send because it exceeds the frame limit. Sent INSTEAD of the reply, as
	// the only frame on the connection, so the client reads a named refusal rather
	// than EOF.
	CodeResponseTooLarge = "E_DAEMON_RESPONSE_TOO_LARGE"
	CodeInternal         = "E_DAEMON_INTERNAL"
	CodeBusy             = "E_DAEMON_BUSY"
	CodeAdmitTooLarge    = "E_ADMIT_TOO_LARGE"
	CodeAdmitSaturated   = "E_ADMIT_SATURATED"
	// AIRA-268. VRAM admission refusals, decided synchronously at enqueue (the
	// ceiling seam is there), never queued. VRAMTooLarge: declared VRAM > the
	// configured budget (can never fit). VRAMUnavailable: a job declared VRAM but
	// the GPU could not be read (no GPU / nvidia-smi absent), so admission could
	// not be evaluated. Both are in the runner's terminal handling (see the rule above).
	CodeAdmitVRAMTooLarge    = "E_ADMIT_VRAM_TOO_LARGE"
	CodeAdmitVRAMUnavailable = "E_ADMIT_VRAM_UNAVAILABLE"
	// CodeAdmitWaitTooLong refuses a requested admission wait above
	// runner.AdmitWaitCeiling (AIRA-58). It is a DEDICATED code, not CodeProtocol,
	// because the runner routes every code it does not explicitly recognise
	// through fail() into the flock fallback — which launches OUTSIDE the daemon
	// ledger. Refusing with an unrecognised code would therefore not refuse the
	// job at all: it would launch it unaccounted, the exact over-commit direction
	// admission exists to prevent. Any new admit-path refusal code MUST be added
	// to the runner's terminal handling in the same change.
	//
	// Deliberately NOT used on the worker-admit path: that client wraps every
	// non-OK response as E_CONFINE_UNAVAILABLE, which makes the aitest supervisor
	// disable daemon admission and run unconfined. Worker-admit refuses with
	// CodeProtocol, which the supervisor already classifies as permanent.
	CodeAdmitWaitTooLong = "E_ADMIT_WAIT_TOO_LONG"

	// CodeAdmitExclusiveActive refuses a second `--exclusive` request while one is
	// already draining or held on the same slice (AIRA-101). At most one exclusive
	// waiter per slice makes "fairness among simultaneous exclusive requesters"
	// unrepresentable instead of something to arbitrate, and stops a chain of
	// exclusive requesters from starving ordinary work indefinitely.
	//
	// Like CodeAdmitWaitTooLong above, it is a DEDICATED code precisely because
	// the runner routes unrecognised codes into the flock fallback. For an
	// exclusive request that would be doubly wrong: the job would launch not only
	// unaccounted but also NOT exclusive, while its operator believed otherwise.
	CodeAdmitExclusiveActive = "E_ADMIT_EXCLUSIVE_ACTIVE"

	// CodeAdmitFailfastTripped refuses a NEW admission (and rejects every queued
	// waiter) once a --fail-fast task has tripped this slice (AIRA-247). Like the
	// exclusive codes it is a DEDICATED code so the runner does not route it into
	// the flock fallback — a fail-fast trip means the gate is aborting, so a leg
	// must NOT launch unaccounted. Raised ONLY by a ci-shim daemon.
	CodeAdmitFailfastTripped = "E_ADMIT_FAILFAST_TRIPPED"

	// CodeAdmitCancelled answers a QUEUED admission an operator cancelled with
	// `aira confine --kill` before it was granted (AIRA-328). U_, exit 3, on the
	// U_RUN_DETACH_CANCELLED / U_CONFINE_DETACH_CANCELLED precedent: the job was
	// deliberately not run, so it has no verdict, and reporting it as failed would
	// fabricate one. A DEDICATED code, like the refusals above, so the runner
	// renders `ran=no code=U_ADMIT_CANCELLED admission=cancelled`; a runner that
	// did not recognise it would still refuse terminally, only anonymously, as
	// reject:daemon-refused. A reconnect carrying the cancelled scope id is
	// refused with this code again (the daemon's cancelled-scope record).
	CodeAdmitCancelled = "U_ADMIT_CANCELLED"

	// CodeReDeclareNotHolder refuses a re-anchor whose peer is not the process that
	// holds the lease, or whose identity could not be established (AIRA-417).
	CodeReDeclareNotHolder = "E_REDECLARE_NOT_HOLDER"

	// CodeAdmitExclusiveUnestablished refuses an --exclusive request UP FRONT when
	// the daemon cannot establish that the slice is empty (AIRA-101). After S14 it
	// is raised in exactly two places, both before the request is queued: ci-shim
	// mode (no cgroup scopes exist, so an empty slice cannot be asserted for an
	// unconfined job) and writeAdmitFailClosed (an unresolvable slice or unreadable
	// budget — Invariant 6). S14 removed the drain-abort that used to raise it after
	// a persistently failing confine scan, along with the scan itself.
	//
	// It is a U_ code because it is an UNEVALUATED verdict, not a failure of the
	// request: the daemon is not saying the slice is busy, it is saying it cannot
	// establish solitude. Reporting it as E_ADMIT_SATURATED would be a fabricated
	// diagnosis.
	CodeAdmitExclusiveUnestablished = "U_ADMIT_EXCLUSIVE_UNESTABLISHED"
)

// WorktreeScope is the serialisable, client-discovered projection needed to
// construct one Store scope. Machine-wide state paths are intentionally absent.
type WorktreeScope struct {
	Root                string   `json:"root"`
	CommonDir           string   `json:"common_dir"`
	GitDir              string   `json:"git_dir"`
	WorktreeID          string   `json:"worktree_id"`
	ProjectID           string   `json:"project_id"`
	Slug                string   `json:"slug"`
	Prefixes            []string `json:"prefixes"`
	RequirementPrefixes []string `json:"requirement_prefixes,omitempty"`
	// IDPrefix carries the per-project namespacing prefix through the daemon
	// scope path so composition happens inside NewScope on the LIVE path, not
	// only the test-only app layer (AIRA-237 Task 1). Intentional proto struct
	// change; free per no-compat, needs a coordinated same-proto daemon restart.
	IDPrefix          string             `json:"id_prefix,omitempty"`
	ReviewPolicy      store.ReviewPolicy `json:"review_policy"`
	ReviewConfigured  bool               `json:"review_configured,omitempty"`
	MaxReports        int                `json:"max_reports,omitempty"`
	MaxAgeDays        int                `json:"max_age_days,omitempty"`
	MaxComputeEvents  int                `json:"max_compute_events,omitempty"`
	MaxComputeAgeDays int                `json:"max_compute_age_days,omitempty"`
	MaxQuotaSnapshots int                `json:"max_quota_snapshots,omitempty"`
	LeaseTTLNS        uint64             `json:"lease_ttl_ns,omitempty"`
	ConfigDigest      string             `json:"config_digest"`
	StateID           string             `json:"state_id,omitempty"`
	Bootstrap         bool               `json:"bootstrap,omitempty"`
	// covers: AIRA-395, AIRA-403 — EntryStore records whether the discovered
	// project uses schema 2 (entry-v1), and EntryStoreDir carries its configured
	// store.dir for local guard diagnostics (O3). Both are excluded from the wire
	// format (json:"-"): the daemon protocol is unchanged and the client
	// dispatcher reads them locally before any state or daemon I/O.
	EntryStore    bool   `json:"-"`
	EntryStoreDir string `json:"-"`
}

// StoreOptions maps the scope onto store.ScopeOptions, carrying
// ReviewConfigured into ReviewPolicy.Configured. LeaseStateDir is left empty
// for the caller to set where it owns lease state.
func (s WorktreeScope) StoreOptions() store.ScopeOptions {
	policy := s.ReviewPolicy
	policy.Configured = s.ReviewConfigured
	return store.ScopeOptions{
		Root: s.Root, CommonDir: s.CommonDir, GitDir: s.GitDir,
		ProjectID: s.ProjectID, WorktreeID: s.WorktreeID, ProjectSlug: s.Slug,
		Prefixes: s.Prefixes, RequirementPrefixes: s.RequirementPrefixes, IDPrefix: s.IDPrefix,
		ReviewPolicy: policy, LeaseTTLNS: s.LeaseTTLNS,
		MaxReports: s.MaxReports, MaxAgeDays: s.MaxAgeDays,
		MaxComputeEvents: s.MaxComputeEvents, MaxComputeAgeDays: s.MaxComputeAgeDays,
		MaxQuotaSnapshots: s.MaxQuotaSnapshots, ConfigDigest: s.ConfigDigest,
	}
}

type RequestFrame struct {
	Proto   int           `json:"proto"`
	Scope   WorktreeScope `json:"scope"`
	Request core.Request  `json:"request"`
}

// StoreOpFrame is a mutually exclusive daemon frame kind for store lifecycle
// operations which do not dispatch a Core request.
type StoreOpFrame struct {
	Proto   int             `json:"proto"`
	Scope   WorktreeScope   `json:"scope"`
	Op      string          `json:"op"`
	BodyLen uint64          `json:"body_len,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Body    []byte          `json:"-"`
}

// ResponseFrame is the wire projection of core.Response. AfterWrite cannot be
// produced by a routed operation and is deliberately absent.
type ResponseFrame struct {
	Proto    int             `json:"proto,omitempty"`
	OK       bool            `json:"ok"`
	Code     string          `json:"code"`
	Data     json.RawMessage `json:"data,omitempty"`
	Error    string          `json:"error,omitempty"`
	Warnings []string        `json:"warnings,omitempty"`
	Exit     int             `json:"exit,omitempty"`
	BodyLen  uint64          `json:"body_len,omitempty"`
	Body     []byte          `json:"-"`
}

func responseFrame(response core.Response) ResponseFrame {
	frame := ResponseFrame{OK: response.OK, Code: response.Code, Error: response.Error, Warnings: response.Warnings, Exit: response.Exit}
	if len(response.RawData) > 0 {
		frame.Data = append(json.RawMessage(nil), response.RawData...)
	} else if response.Data != nil {
		frame.Data, _ = core.MarshalNoEscape(response.Data)
	}
	return frame
}

func errorFrame(code, message string) ResponseFrame {
	return ResponseFrame{Code: code, Error: message, Exit: codes.ExitForCode(code)}
}

func protocolMismatchFrame(message string) ResponseFrame {
	frame := errorFrame(CodeProtocol, message)
	frame.Proto = ProtocolVersion
	return frame
}

// CoreResponse reconstructs the transport-neutral response without inventing
// an AfterWrite callback.
func (frame ResponseFrame) CoreResponse() core.Response {
	response := core.Response{OK: frame.OK, Code: frame.Code, Error: frame.Error, Warnings: frame.Warnings, Exit: frame.Exit}
	if len(frame.Data) > 0 && string(frame.Data) != "null" {
		var value any
		decoder := json.NewDecoder(bytes.NewReader(frame.Data))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			return core.Response{Code: CodeProtocol, Error: CodeProtocol + ": invalid response data", Exit: codes.ExitForCode(CodeProtocol)}
		}
		response.Data = value
		response.RawData = append(json.RawMessage(nil), frame.Data...)
	}
	return response
}

func readFrame(r io.Reader, value any) error {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size == 0 || size > MaxFrameBytes {
		return fmt.Errorf("%s: frame size %d is invalid", CodeProtocol, size)
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return err
	}
	if err := json.Unmarshal(payload, value); err != nil {
		return fmt.Errorf("%s: invalid JSON: %w", CodeProtocol, err)
	}
	return nil
}

// frameTooLargeError is what writeFrame and writeResponse return when they
// REFUSE for size. Both refuse before writing any byte, so a caller that gets one
// knows nothing was sent and the connection is still clean for a replacement
// frame (AIRA-280). Every other write failure is a plain error.
type frameTooLargeError struct {
	What        string
	Size, Limit uint64
}

func (e *frameTooLargeError) Error() string {
	return fmt.Sprintf("%s: %s is too large", CodeProtocol, e.What)
}

func writeFrame(w io.Writer, value any) error {
	payload, err := core.MarshalNoEscape(value)
	if err != nil {
		return err
	}
	if len(payload) > MaxFrameBytes {
		return &frameTooLargeError{What: "frame", Size: uint64(len(payload)), Limit: MaxFrameBytes}
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(payload)))
	if err := writeFrameBytes(w, header[:]); err != nil {
		return err
	}
	return writeFrameBytes(w, payload)
}

func writeFrameBytes(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func writeStoreOp(w io.Writer, frame StoreOpFrame) error {
	if frame.BodyLen != uint64(len(frame.Body)) {
		return fmt.Errorf("%s: declared request body length %d does not match %d bytes", CodeProtocol, frame.BodyLen, len(frame.Body))
	}
	if frame.BodyLen > StoreOpBodyMax {
		return fmt.Errorf("%s: request body is too large", CodeProtocol)
	}
	if err := writeFrame(w, frame); err != nil {
		return err
	}
	return writeFrameBytes(w, frame.Body)
}

func writeResponse(w io.Writer, frame ResponseFrame) error {
	if frame.BodyLen != uint64(len(frame.Body)) {
		return fmt.Errorf("%s: declared response body length %d does not match %d bytes", CodeProtocol, frame.BodyLen, len(frame.Body))
	}
	if frame.BodyLen > StoreOpBodyMax {
		return &frameTooLargeError{What: "response body", Size: frame.BodyLen, Limit: StoreOpBodyMax}
	}
	if err := writeFrame(w, frame); err != nil {
		return err
	}
	return writeFrameBytes(w, frame.Body)
}

func readResponse(r io.Reader, frame *ResponseFrame) error {
	if err := readFrame(r, frame); err != nil {
		return err
	}
	if frame.BodyLen > StoreOpBodyMax {
		return fmt.Errorf("%s: response body is too large", CodeProtocol)
	}
	if frame.BodyLen == 0 {
		frame.Body = nil
		return nil
	}
	frame.Body = make([]byte, int(frame.BodyLen))
	if _, err := io.ReadFull(r, frame.Body); err != nil {
		return fmt.Errorf("%s: short response body: %w", CodeProtocol, err)
	}
	return nil
}

// Exchange sends one request and receives one response over a fresh Unix
// connection.
func Exchange(ctx context.Context, socket string, request RequestFrame) (ResponseFrame, error) {
	return exchange(ctx, socket, request, defaultDeadlines)
}

// ExchangeStoreOp sends one store operation and receives its ownership result.
func ExchangeStoreOp(ctx context.Context, socket string, request StoreOpFrame) (ResponseFrame, error) {
	return exchange(ctx, socket, request, defaultDeadlines)
}

// StoreOpOutcomeUnknownError means the complete request was written but no
// acknowledgement was established. Callers must not retry append operations.
type StoreOpOutcomeUnknownError struct{ Err error }

func (e *StoreOpOutcomeUnknownError) Error() string {
	return "OUTCOME_UNKNOWN: relayed store operation may have been applied: " + e.Err.Error()
}

func (e *StoreOpOutcomeUnknownError) Unwrap() error { return e.Err }

func IsStoreOpOutcomeUnknown(err error) bool {
	var target *StoreOpOutcomeUnknownError
	return errors.As(err, &target)
}

// RequestNotSentError proves that zero request-frame bytes reached the socket.
// A mutation wrapped by this error cannot have been evaluated by the daemon.
type RequestNotSentError struct{ Err error }

func (e *RequestNotSentError) Error() string { return e.Err.Error() }
func (e *RequestNotSentError) Unwrap() error { return e.Err }

func IsRequestNotSent(err error) bool {
	var target *RequestNotSentError
	return errors.As(err, &target)
}

// RequestOutcomeUnknownError means some request bytes may have reached the
// daemon but no valid terminal response was established.
type RequestOutcomeUnknownError struct{ Err error }

// Error delegates to the wrapped error so existing string-prefix code extraction
// (store.ErrorCode) still recovers E_TIMEOUT/E_UNAVAILABLE for non-TUI callers.
// The outcome-unknown meaning is carried by the TYPE (IsRequestOutcomeUnknown),
// not the message; prepending a non-code marker here regressed ErrorCode to
// E_INTERNAL for every shared-path caller (Sol build-review P1).
func (e *RequestOutcomeUnknownError) Error() string { return e.Err.Error() }
func (e *RequestOutcomeUnknownError) Unwrap() error { return e.Err }

func IsRequestOutcomeUnknown(err error) bool {
	var target *RequestOutcomeUnknownError
	return errors.As(err, &target)
}

type countingWriter struct {
	io.Writer
	written int64
}

func (w *countingWriter) Write(data []byte) (int, error) {
	n, err := w.Writer.Write(data)
	w.written += int64(n)
	return n, err
}

// exchange is the client half of the deadline convention in deadlines.go. The
// policy is a parameter rather than a package constant so tests can drive the
// two phases at millisecond scale without mutating shared global state.
func exchange(ctx context.Context, socket string, request any, policy deadlinePolicy) (ResponseFrame, error) {
	_, isStoreOp := request.(StoreOpFrame)
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("%s: %w", CodeTimeout, err)
		} else {
			err = fmt.Errorf("%s: %w", CodeUnavailable, err)
		}
		if !isStoreOp {
			err = &RequestNotSentError{Err: err}
		}
		return ResponseFrame{}, err
	}
	defer conn.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()
	// Rule (1): the request phase is the handshake, and gets the connect budget
	// (or the caller's own deadline when that is sooner) — NOT one deadline
	// covering the response wait too, which is the AIRA-84 defect from the
	// client end.
	_ = conn.SetWriteDeadline(requestPhaseDeadline(ctx, time.Now(), policy))
	storeOp, _ := request.(StoreOpFrame)
	writer := &countingWriter{Writer: conn}
	var writeErr error
	if isStoreOp {
		writeErr = writeStoreOp(writer, storeOp)
	} else {
		writeErr = writeFrame(writer, request)
	}
	if writeErr != nil {
		wrapped := wrapTransportError(ctx, writeErr)
		if !isStoreOp {
			if writer.written == 0 {
				wrapped = &RequestNotSentError{Err: wrapped}
			} else {
				wrapped = &RequestOutcomeUnknownError{Err: wrapped}
			}
		}
		return ResponseFrame{}, wrapped
	}
	// Rule (2): the response wait is the caller's own deadline when it declares
	// one, else the declared budget — never the handshake budget. The daemon is
	// entitled to take as long as its own verb-declared work budget allows, and
	// abandoning it early fabricates OUTCOME_UNKNOWN for work that committed.
	// ctx cancellation still interrupts this read: the AfterFunc above closes
	// the connection.
	_ = conn.SetReadDeadline(responsePhaseDeadline(ctx, time.Now(), policy))
	var response ResponseFrame
	if err := readResponse(conn, &response); err != nil {
		wrapped := wrapTransportError(ctx, err)
		if isStoreOp {
			return ResponseFrame{}, &StoreOpOutcomeUnknownError{Err: wrapped}
		}
		return ResponseFrame{}, &RequestOutcomeUnknownError{Err: wrapped}
	}
	return response, nil
}

func wrapTransportError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if strings.HasPrefix(err.Error(), CodeProtocol+":") {
		return err
	}
	var netErr net.Error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Errorf("%s: %w", CodeTimeout, err)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%s: %w", CodeUnavailable, err)
	}
	return fmt.Errorf("%s: %w", CodeProtocol, err)
}
