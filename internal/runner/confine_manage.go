package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"aira/internal/pylib"
)

// ErrConfineKillDelivered marks the one CodeConfineKillUnconfirmed outcome in
// which the kill itself happened (AIRA-339): the cgroup.kill write succeeded, so
// the kernel has already SIGKILLed every process in the scope, and only the
// emptiness confirmation that follows failed (it timed out, could not read the
// scope's population, or was cancelled). The code stays unconfirmed (the
// scope was not seen empty); the marker lets the daemon audit-log the kill with
// confirmed=false instead of leaving no record of it. A failed cgroup.kill write
// never carries it: that delivered nothing.
var ErrConfineKillDelivered = errors.New("SIGKILL delivered to every process")

const (
	CodeConfineOwnerUnverified = "E_CONFINE_OWNER_UNVERIFIED"
	CodeConfineNotFound        = "E_CONFINE_NOT_FOUND"
	CodeConfineNotLaunched     = "U_CONFINE_NOT_LAUNCHED"
	CodeConfineKillUnconfirmed = "U_CONFINE_KILL_UNCONFIRMED"
	// CodeConfineNotQueued refuses `aira confine --front` (AIRA-309) for a job
	// that is not waiting in the admission queue: it is already admitted, or it is
	// a sub-reservation, whose place follows its parent's.
	CodeConfineNotQueued = "E_CONFINE_NOT_QUEUED"
	// CodeConfineKillWorkerClaim refuses `aira confine --kill` (AIRA-328) of a
	// sub-reservation (an aitest worker's claim) still waiting for admission. It
	// IS queued, so E_CONFINE_NOT_QUEUED would misdescribe it; it cannot be
	// cancelled on its own because the claim follows its suite, which is what to
	// kill: the owning `aira confine` supervisor.
	CodeConfineKillWorkerClaim = "E_CONFINE_KILL_WORKER_CLAIM"
	// CodeConfineNotRunning refuses `aira confine --resize` (AIRA-312) for a job
	// that does not hold a job-level grant: it is still waiting in the admission
	// queue (use --front or --kill), or it is a sub-reservation or aitest worker,
	// whose charge follows its parent's.
	CodeConfineNotRunning = "E_CONFINE_NOT_RUNNING"
	// CodeConfineResizeNotReduction refuses a resize whose new reserve is not
	// strictly below the job's current one. A resize only ever hands capacity
	// back; asking for more is a queueing question, not an edit.
	CodeConfineResizeNotReduction = "E_CONFINE_RESIZE_NOT_REDUCTION"
	// CodeConfineResizeBelowUsage refuses a resize below the job's own live
	// memory use (its scope's memory.current, read by the daemon at the resize).
	CodeConfineResizeBelowUsage = "E_CONFINE_RESIZE_BELOW_USAGE"
	// CodeConfineResizeUsageUnevaluated refuses a resize whose floor — the job's
	// live memory use — could not be established: ci-shim mode (no per-job
	// cgroup), a scope that is not present yet or any more, or an unreadable or
	// malformed memory.current. Never a guessed floor.
	CodeConfineResizeUsageUnevaluated = "U_CONFINE_RESIZE_USAGE_UNEVALUATED"
)

// ConfineResizeMinimumReserve is the smallest reserve a resize may name. It is
// the launch form's own --memory-reserve floor (parseConfineArgs), so the two
// size languages are one.
const ConfineResizeMinimumReserve = int64(1) << 20

// ParseConfineResizeReserve is the ONE parser of `aira confine --resize`'s
// --memory-reserve value (AIRA-312), shared by the CLI's synchronous refusal and
// the daemon's handler: ParseMemorySize's grammar with the launch form's 1MiB
// floor. A zero, negative or sub-MiB value is an argument error.
func ParseConfineResizeReserve(raw string) (int64, error) {
	value, err := ParseMemorySize(strings.TrimSpace(raw))
	if err != nil {
		return 0, err
	}
	if value < ConfineResizeMinimumReserve {
		return 0, fmt.Errorf("must be at least 1MiB")
	}
	return value, nil
}

// CheckConfineOwner is the ONE ownership guard every owner-checked confine
// management action applies — `--kill` on the real and the ci-shim paths,
// `--front` (AIRA-309) and `--resize` (AIRA-312) — so the rule cannot drift
// between them.
//
// Both sides must be ATTESTED for the guard to open. An inferred owner
// (AIRA-23, '@'-prefixed) reads as unattested on purpose: two sessions in one
// directory infer the same value, so honouring it would let either act on the
// other's job without --steal — the exact weakening AIRA-23 forbids. An empty
// owner is ConfineUnknownOwner, which is unattested too.
//
// The refusal keeps its stable leading fields and appends WHY it refused and
// what to do (AIRA-313), checked in this order: the job's owner was inferred;
// the caller's identity was inferred; both are attested but differ. No reason
// ever suggests --owner: the printed owner is the victim's identity, and
// passing it back would be an override the daemon audits as steal=false under
// the victim's name. --steal does the same job and is recorded as a steal.
func CheckConfineOwner(scopeID, owner, callerOwner string, steal bool) error {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		owner = ConfineUnknownOwner
	}
	if steal {
		return nil
	}
	var reason string
	switch {
	case !ConfineOwnerIsAttested(owner):
		reason = confineOwnerReasonJobInferred
	case !ConfineOwnerIsAttested(callerOwner):
		reason = confineOwnerReasonCallerInferred
	case owner != callerOwner:
		reason = confineOwnerReasonDifferent
	default:
		return nil
	}
	return fmt.Errorf("%s: scope=%s owner=%s caller=%s; %s", CodeConfineOwnerUnverified, scopeID, owner, callerOwner, reason)
}

// The three refusal reasons CheckConfineOwner appends (AIRA-313). None names
// --owner (see CheckConfineOwner).
const (
	confineOwnerReasonJobInferred = "the job's owner was inferred from its launch directory (or is unknown), " +
		"which never proves ownership, even to a caller in the same directory; if it is your job, pass --steal. " +
		"Launch with AIRA_CONFINE_OWNER=<name> (or from an agent session whose harness gives commands its session id) to get an owner you can manage without --steal"
	confineOwnerReasonCallerInferred = "your own identity was inferred from this directory " +
		"(no AIRA_CONFINE_OWNER, agent session id or aira project worktree applies here), so it cannot match any owner; " +
		"run this from the agent session or worktree that launched the job, or with the AIRA_CONFINE_OWNER name " +
		"you launched it with, or pass --steal to act on it deliberately"
	confineOwnerReasonDifferent = "the job belongs to a different session or worktree. Unless AIRA_CONFINE_OWNER was set, " +
		"an owner defaults to the agent session that launched the job (shared by whatever inherits its session id), " +
		"else to the git worktree of the directory it was launched from. If you launched it, run this from that " +
		"session or worktree, or with the AIRA_CONFINE_OWNER name you launched it with. If it is another session's job, " +
		"--steal acts on it deliberately and is recorded as a steal"
)

// ConfineRegistryEntry names a scope with a held daemon admission lease. It
// never establishes filesystem existence — its only job is to surface a scope
// that is admitted but not yet on disk, as a Pending row.
//
// It used to carry Name and Owner too. Both are now decoded from the scope
// directory name instead (AIRA-52), which is authoritative and, unlike the
// daemon's in-memory waiter list, survives a daemon restart.
type ConfineRegistryEntry struct {
	ScopeID string `json:"scope_id"`
}

// ConfineRecord preserves per-field uncertainty with nil values. A nil facet
// is rendered as "unevaluated" by human faces and as JSON null.
type ConfineRecord struct {
	Name          string `json:"name"`
	Owner         string `json:"owner"`
	SupervisorPID *int   `json:"supervisor_pid"`
	ScopeID       string `json:"scope_id"`
	Populated     *int   `json:"populated"`
	RSSBytes      *int64 `json:"rss_bytes"`
	// PeakRSS is the scope's live cgroup-v2 memory.peak -- the maximum
	// memory.current has reached since the scope's cgroup was created -- read
	// at listing time from the SAME already-open scope directory RSSBytes and
	// Cap beside it come from (AIRA-241). It is a DISPLAY facet only: nothing
	// in this package decides on it, exactly the same trust class as Command.
	//
	// nil is "could not be established" -- memory.peak is absent on a kernel
	// too old for it, the scope vanished mid-scan, or the file was unreadable
	// -- and is NEVER a fabricated peak of 0 or of RSSBytes' own value.
	// Collapsing "unevaluated" into "no higher than current usage" is exactly
	// the honesty violation AIRA-135's RSSBytes/UsedKnown split exists to
	// prevent for the two-tier fill; PeakRSS inherits the same rule for the
	// three-tier one.
	PeakRSS *int64 `json:"peak_rss"`
	// SubtreePopulated is liveness read from cgroup.events `populated`, which is
	// SUBTREE-aware, unlike Populated above (leaf cgroup.procs only). AIRA-101
	// needs the distinction and it is not cosmetic: a job that creates child
	// cgroups inside its own scope (podman --cgroups=split, or any nested-cgroup
	// workload) puts its processes there, so a fully busy job reads Populated == 0
	// while SubtreePopulated is true. Reading a running job as empty is how an
	// exclusive benchmark would be handed a fabricated "you are alone".
	//
	// nil means the reading could not be established (the scope vanished mid-scan,
	// or cgroup.events could not be opened) and must never be rendered as empty.
	// killConfine already used this same source for the same reason; this only
	// makes it available to the scan.
	SubtreePopulated *bool `json:"subtree_populated"`
	// SupervisorLive is whether the process that LAUNCHED this scope still
	// exists — a different question from SubtreePopulated above, and the one that
	// separates the two states an empty subtree used to conflate (AIRA-183):
	//
	//   - true with an empty subtree: the supervisor is alive and the scope is
	//     merely between processes (mid fork/exec, or a legitimately idle moment).
	//     Nothing is wrong and nothing is going to be reaped.
	//   - false with an empty subtree: the supervisor is GONE. The scope is
	//     orphaned and the daemon's reaper removes it once it is past the reap
	//     grace. This is the state an operator was reading as "the kill did not
	//     work" or "something leaked".
	//
	// It comes from the same kill(pid, 0) signal the orphan reaper's own
	// supervisorDead predicate uses (orphanedConfineScopeCandidates), so the
	// listing and the reaper cannot disagree about who is dead.
	//
	// nil is "could not be established", never "dead": an unreadable or
	// ambiguous supervisor reading must not be rendered as an orphan, because
	// that is precisely the reading an operator acts on by killing something.
	// Two things produce nil deliberately: a signal error that is neither ESRCH
	// nor EPERM, and — the load-bearing one — a scope whose supervisor probes
	// dead while the daemon still holds a live admit lease for it. That
	// disagreement is exactly what a PID-namespace-local supervisor PID looks
	// like from outside its namespace, and the reaper already refuses to reap on
	// it; the listing correspondingly refuses to call it orphaned.
	SupervisorLive *bool   `json:"supervisor_live"`
	AgeSeconds     *int64  `json:"age_seconds"`
	Cap            *string `json:"cap"`
	// Command is the WRAPPED invocation this scope was created for — the argv
	// after `aira confine`'s own `--` separator — read live from
	// /proc/<SupervisorPID>/cmdline at listing time, exactly as RSSBytes and Cap
	// above are read live from the scope's cgroup files (AIRA-135).
	//
	// nil is "could not be established", never "no command": the supervisor may
	// have exited between the directory scan and this read, /proc may be
	// unreadable, or the platform may have no /proc at all. It is never filled in
	// with a placeholder.
	//
	// KNOWN GAP, documented rather than papered over: SupervisorPID is decoded
	// from the scope DIRECTORY NAME, so between a supervisor's death and the
	// orphan reaper's sweep a reused PID could carry an unrelated process's argv.
	// That is exactly the trust level the PID field beside it already has (and
	// that killConfine's pid selector already accepts); this field inherits it and
	// widens nothing, and it participates in no decision — it is a display facet.
	Command *string `json:"command"`
	// Cwd is the SUPERVISOR's working directory — the directory `aira confine`
	// was launched from, which is where the wrapped command starts — read live
	// from the /proc/<SupervisorPID>/cwd link at listing time, beside Command. A
	// job that later chdirs is still reported at its launch directory, because the
	// supervisor (whose link this is) does not follow it.
	//
	// nil is "could not be established", never "no directory": the supervisor may
	// have exited, /proc may be unreadable, or the link may belong to another
	// user. It is a display facet with exactly Command's trust level (the SupervisorPID
	// it is read through is decoded from the scope directory name, so a reused
	// PID can carry an unrelated process's directory), and it participates in
	// no decision. The kernel appends " (deleted)" to a removed directory and
	// that is kept: it is true.
	Cwd *string `json:"cwd"`
	// Repo and RepoName are RepoIdentityAndName of Cwd (AIRA-434), filled in by the
	// daemon from a cache: Repo nil (named "repo" in UnevaluatedFields) is not
	// resolved yet or not resolvable; RepoIdentityNone is established, no
	// repository, and has no name.
	Repo     *string `json:"repo"`
	RepoName *string `json:"repo_name"`
	// Pane is the label of the tmux window the job's supervisor was launched from
	// (AIRA-277), read live like Cwd: the TMUX / TMUX_PANE variables from
	// /proc/<SupervisorPID>/environ, resolved against that tmux server.
	//
	// Three states, not two. nil is "could not be established" (environ
	// unreadable, tmux gone or too slow, the pane no longer exists) and is named
	// "pane" in UnevaluatedFields. A non-nil EMPTY string is an established
	// "not launched from tmux". Anything else is the window's name with a trailing
	// status glyph removed. A display facet only; it participates in no decision, and
	// it inherits Command's known gap: SupervisorPID comes from the scope directory
	// name, so a reused PID could carry another process's environment.
	Pane *string `json:"pane"`
	// PaneError is why this job's tmux server gave no window names (AIRA-442): the
	// socket is missing, tmux is not installed, or the command failed. "" when Pane
	// is nil for another reason.
	PaneError string `json:"pane_error,omitempty"`
	// CPUUsageUsec is the scope's CUMULATIVE cpu.stat `usage_usec` — total CPU
	// time charged to this cgroup and its descendants since the cgroup was
	// created, in microseconds — read live at listing time exactly as RSSBytes
	// (memory.current) and Cap (memory.max) beside it are (AIRA-137).
	//
	// It is a COUNTER, not a rate. There is no live "% CPU" anywhere in a cgroup;
	// a rate needs two of these and the wall-clock interval between them, which is
	// why ConfineSliceReserve.CPUSampleUnixNano travels with it. A consumer that
	// renders this number directly is rendering "CPU-seconds since boot", not
	// load, and no face in this repo does.
	//
	// nil is "could not be established" (the scope vanished mid-scan, cpu.stat was
	// unreadable, or the kernel published no usage_usec key), never a measured
	// zero — a scope that has genuinely used no CPU publishes usage_usec 0, and
	// collapsing the two would draw an unreadable scope as an idle one.
	CPUUsageUsec *int64 `json:"cpu_usage_usec"`
	// CPUReserved is the CPU slots the admission ledger holds for the scope
	// (AIRA-442); nil when the daemon holds no admission record of it, and on a
	// queued row, which holds none yet.
	CPUReserved *int64 `json:"cpu_reserved"`
	// ReserveBytes is what the daemon's admission ledger CHARGES this scope right
	// now — its share of the `slice reserve: <granted>` total the same reply
	// carries (AIRA-191, AIRA-192). It is established only by
	// ApplyConfineScopeReserves, from the daemon's own locked admission snapshot,
	// and never by the cgroupfs scan that fills every field above it.
	//
	// It is NOT Cap, and that distinction is the whole reason this field exists. A
	// `--delegate-ram` scope's memory.max is an AIRA-15 containment CEILING sized
	// to give a whole framework's workers room, deliberately far wider than the
	// pinned framework reserve the ledger charges it (admit.go's own words: "a
	// delegate scope's memory.max is its scope ceiling, not its pinned framework
	// reserve, and that is the largest cap population on the machine"). Summing
	// caps to answer "how much of the slice is reserved" therefore over-states the
	// claim by tens of gigabytes on a machine running a delegate suite, which is
	// exactly what `aira top` did until AIRA-192: it drew ~93 GiB of claims on an
	// 80 GiB machine while the ledger's own line read 40 GiB granted of a 53 GiB
	// ceiling. Nor is it the frozen grant payload: since AIRA-29 a scope's charge
	// is re-derived from live usage, and it is the CHARGE, not the grant, that
	// occupies the slice and gates the next admission.
	//
	// nil is "the daemon holds no admission record for this scope" — a job it lost
	// track of across a restart, one whose reserve could not be reconstructed, or
	// any listing built without the daemon at all — and every renderer must say
	// unevaluated. Falling back to Cap is forbidden: it IS the defect. Zero, by
	// contrast, is a REAL established charge and must not collapse into absence,
	// which is why this is a pointer rather than an int64 with a sentinel.
	//
	// Summed over one listing's rows it reconciles with that listing's own
	// ScopeBytes.
	ReserveBytes *int64 `json:"reserve_bytes"`
	// PinBytes (AIRA-324) is this scope's GRANTED reserve — the pin its grant
	// echoed and a confine client wrote as its memory.max — present ONLY when the
	// ledger books less than it (ReserveBytes): an operator pin booked at the
	// discounted charge, or a job lowered with `confine --resize`. Absent means
	// ReserveBytes is the granted reserve; it never stands in for ReserveBytes.
	// Stamped only by ApplyConfineScopePins from the same locked snapshot.
	PinBytes *int64 `json:"pin_bytes,omitempty"`
	// VRAMBytes is this scope's declared GPU VRAM reservation (AIRA-269), stamped
	// only by ApplyConfineScopeVRAM from the daemon's locked admission snapshot,
	// exactly like ReserveBytes. nil is "the daemon holds no admission record for
	// this scope" (unevaluated — every renderer must say so). A pointer, not an
	// int64 with a sentinel, because 0 is a REAL established value meaning "declared
	// no VRAM — NOT a GPU job", which renderers show as "—" and must never collapse
	// into absence.
	VRAMBytes *int64 `json:"vram_bytes"`
	Pending   bool   `json:"pending,omitempty"`
	// Worker marks an aitest worker sub-scope (S2a §16.1): a first-class sibling
	// confine scope whose NAME is aitest-w<seq> and whose pid slot is its PARENT
	// supervisor's pid. It is a display/selector label — the default `--kill`/`--list`
	// pid/name selector filters these rows out (a worker is reachable only by its
	// explicit scope-id, or by killing its parent), so `--kill <supervisor-pid>`
	// resolves to the parent job rather than matching every one of its siblings.
	Worker bool `json:"worker,omitempty"`
	// Pushed marks a QUEUED row (ConfineListResult.Queued) that an operator pushed
	// to the front of the admission queue with `aira confine --front` (AIRA-309).
	// Queued rows are already in evaluation order, so a pushed row is listed
	// first; the flag says WHY, since a pushed head freezes the jobs behind it.
	// Never set on a live (Scopes) row. Additive: an old client ignores it.
	Pushed bool `json:"pushed,omitempty"`
	// Priority is a QUEUED row's launch priority (AIRA-340): ConfinePriorityHigh
	// for a job launched with `aira confine --priority high`, ConfinePriorityNormal
	// otherwise. Every queued row from a daemon that knows priority carries it, so
	// misuse of `high` is observable; empty on a live (Scopes) row, where queue
	// order no longer means anything, and on a row from an older daemon.
	Priority string `json:"priority,omitempty"`
	// AIRA-350, only while the small-job lane is on. Small marks a LIVE (Scopes)
	// row the lane counts as a small lease (a job-level lease booking at most the
	// lane's job maximum, however it was granted). LaneWait and HeldByHead are a
	// QUEUED row's last-pass diagnoses: why the lane did not grant it ("full",
	// "kept", "pushed"; empty when the lane did not refuse it, and AIRA-370's
	// BlockedBy then says why the main walk did not), and whether today's head
	// rule held back a job that fits. Diagnosis only.
	Small bool `json:"small,omitempty"`
	// CPUOverbooked marks a LIVE row the small-job lane started on a CPU slot
	// beyond the ceiling (AIRA-438). It keeps that slot until it ends.
	CPUOverbooked bool   `json:"cpu_overbooked,omitempty"`
	LaneWait      string `json:"lane_wait,omitempty"`
	HeldByHead    bool   `json:"held_by_head,omitempty"`
	// BlockedBy is a QUEUED row's AIRA-370 diagnosis: which gate held it in the
	// daemon's last admission pass, as ConfineBlocked* tokens in precedence
	// order (see ConfineBlockedRestartFreeze). Absent when that pass did not
	// evaluate the job (it arrived since, or the pass could not read the slice)
	// or the daemon predates the field: unevaluated, never "not blocked".
	// Diagnosis only, lane on or off.
	BlockedBy   []string `json:"blocked_by,omitempty"`
	Service     bool     `json:"service,omitempty"`
	AutoResized bool     `json:"auto_resized,omitempty"`
	// RunEstimate (AIRA-434) is how long past runs of this command took. When it
	// is null RunEstimateUnknown says why (RunEstimate* reasons); both are empty
	// for a job the daemon holds no admission record of. RunStartedMS is when a
	// live job was admitted, absent when the daemon did not see it.
	RunEstimate        *RunEstimate `json:"run_estimate"`
	RunEstimateUnknown string       `json:"run_estimate_unknown,omitempty"`
	RunStartedMS       *int64       `json:"run_started_ms,omitempty"`
	// UnevaluatedFields is the ConfineMarkerFields names of what was not evaluated.
	UnevaluatedFields []string `json:"unevaluated_fields,omitempty"`
}

// ConfineMarkerFields gives, for each name that can stand in
// ConfineRecord.UnevaluatedFields, the JSON fields it says were not evaluated: all
// of them, and no others. A name that is not here marks nothing.
var ConfineMarkerFields = map[string][]string{
	"populated":             {"populated"},
	"rss":                   {"rss_bytes"},
	"peak":                  {"peak_rss"},
	"subtree_populated":     {"subtree_populated"},
	"supervisor_live":       {"supervisor_live"},
	"age":                   {"age_seconds"},
	"cap":                   {"cap"},
	"command":               {"command"},
	"cwd":                   {"cwd"},
	"repo":                  {"repo", "repo_name"},
	"pane":                  {"pane"},
	"cpu":                   {"cpu_usage_usec"},
	ConfineCPUReservedFacet: {"cpu_reserved"},
	ConfineReserveFacet:     {"reserve_bytes"},
	ConfineVRAMFacet:        {"vram_bytes"},
}

// The `aira confine --priority` vocabulary (AIRA-340), spelled once: the CLI
// accepts exactly these, the daemon's admit field takes the same words, and a
// queued row reports one of them.
const (
	ConfinePriorityHigh   = "high"
	ConfinePriorityNormal = "normal"
	// ConfinePriorityEnv (AIRA-348) takes the same two words when --priority is
	// absent; the confined command never inherits it (pylib strips it).
	ConfinePriorityEnv = pylib.ConfinePriorityEnv
)

// ResolveConfinePriority is the launch priority chain (AIRA-348): the
// --priority flag (the CLI parser has refused every value but high and
// normal), else AIRA_CONFINE_PRIORITY, else normal; the same shape as --owner /
// AIRA_CONFINE_OWNER, and like it the variable is not read when the flag is
// given. An UNSET or whitespace-only variable is absent. Any other value,
// set-but-empty included, must be exactly high or normal and is otherwise
// refused: a typo, or an empty expansion such as `AIRA_CONFINE_PRIORITY=$P`
// with P unset, must neither quietly demote a hook's `high` nor promote
// anything. lookupEnv is os.LookupEnv in production; it must tell unset from
// empty, which a getenv cannot.
func ResolveConfinePriority(flag string, lookupEnv func(string) (string, bool)) (bool, error) {
	if flag != "" {
		return flag == ConfinePriorityHigh, nil
	}
	environment, set := lookupEnv(ConfinePriorityEnv)
	switch {
	case !set:
		return false, nil
	case environment == ConfinePriorityHigh:
		return true, nil
	case environment == ConfinePriorityNormal:
		return false, nil
	case environment != "" && strings.TrimSpace(environment) == "":
		return false, nil
	}
	return false, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: %s must be %s or %s, not %q (unset it, or pass --priority, which wins over it)",
		ConfinePriorityEnv, ConfinePriorityHigh, ConfinePriorityNormal, environment)
}

// ConfineReserveFacet is the UnevaluatedFields name for an unestablished
// per-scope reserve, spelled once so the producer and every consumer cannot
// drift.
const ConfineReserveFacet = "reserve"

// ApplyConfineScopeReserves stamps the daemon's per-scope ledger charges onto a
// listing's records, matched by scope id.
//
// It is the ONE place ConfineRecord.ReserveBytes is ever set, and it is called on
// EVERY path that produces a listing — including the daemon-down client fallback,
// which passes a nil map. That uniformity is the point: a record that has been
// through this function either carries a reserve the daemon established or names
// `reserve` as unevaluated, so no consumer is left to infer which of the two it
// is holding, and none of them has any reason to invent a fallback.
//
// reserves is a snapshot the caller has already copied out from under the
// daemon's queue lock; this function takes no lock and makes no decision.
//
// covers: AIRA-191
// covers: AIRA-192
func ApplyConfineScopeReserves(scopes []ConfineRecord, reserves map[string]int64) {
	applyConfineScopeCharge(scopes, reserves, ConfineReserveFacet, func(record *ConfineRecord) **int64 { return &record.ReserveBytes })
}

// ApplyConfineScopeSmall marks Small (AIRA-350) on the scopes the daemon's
// locked snapshot classed as small leases, matched by scope id.
func ApplyConfineScopeSmall(scopes []ConfineRecord, small map[string]bool) {
	applyConfineScopeFlag(scopes, small, func(record *ConfineRecord) *bool { return &record.Small })
}

// ApplyConfineScopeCPUOverbooked marks CPUOverbooked (AIRA-438) on the scopes the
// daemon's locked snapshot holds beyond the CPU slot ceiling, matched by scope id.
func ApplyConfineScopeCPUOverbooked(scopes []ConfineRecord, overbooked map[string]bool) {
	applyConfineScopeFlag(scopes, overbooked, func(record *ConfineRecord) *bool { return &record.CPUOverbooked })
}

// ApplyConfineScopeService marks Service on the scopes the daemon's locked
// snapshot classed as --service leases, matched by scope id.
func ApplyConfineScopeService(scopes []ConfineRecord, service map[string]bool) {
	applyConfineScopeFlag(scopes, service, func(record *ConfineRecord) *bool { return &record.Service })
}

// ApplyConfineScopeAutoResized marks AutoResized (AIRA-356) on the scopes whose
// ledger booking was adjusted by daemon auto-resize, matched by scope id.
func ApplyConfineScopeAutoResized(scopes []ConfineRecord, autoResized map[string]bool) {
	applyConfineScopeFlag(scopes, autoResized, func(record *ConfineRecord) *bool { return &record.AutoResized })
}

func applyConfineScopeFlag(scopes []ConfineRecord, flags map[string]bool, field func(*ConfineRecord) *bool) {
	for index := range scopes {
		if scopes[index].ScopeID != "" {
			*field(&scopes[index]) = flags[scopes[index].ScopeID]
		}
	}
}

// ApplyConfineScopePins stamps PinBytes (AIRA-324) for the scopes the daemon's
// ledger books below their granted reserve. Unlike the reserve, an absent pin is
// not unevaluated: it states that the booking IS the granted reserve, so no
// facet is added for it.
func ApplyConfineScopePins(scopes []ConfineRecord, pins map[string]int64) {
	for index := range scopes {
		record := &scopes[index]
		if value, ok := pins[record.ScopeID]; ok && record.ScopeID != "" {
			pin := value
			record.PinBytes = &pin
		}
	}
}

// applyConfineScopeCharge sets the field selected by field on each record from
// values, matched by scope id: an established value for a scope in the map, else
// nil plus facet in UnevaluatedFields.
func applyConfineScopeCharge(scopes []ConfineRecord, values map[string]int64, facet string, field func(*ConfineRecord) **int64) {
	for index := range scopes {
		record := &scopes[index]
		if value, ok := values[record.ScopeID]; ok && record.ScopeID != "" {
			// An established reading also clears any earlier "unevaluated" mark, so a
			// second pass over the same records cannot leave a record contradicting
			// itself.
			charge := value
			*field(record) = &charge
			record.UnevaluatedFields = withoutConfineFacet(record.UnevaluatedFields, facet)
			continue
		}
		*field(record) = nil
		record.UnevaluatedFields = appendUnique(record.UnevaluatedFields, facet)
	}
}

func appendUnique(values []string, additions ...string) []string {
	for _, addition := range additions {
		if addition == "" {
			continue
		}
		found := false
		for _, existing := range values {
			if existing == addition {
				found = true
				break
			}
		}
		if !found {
			values = append(values, addition)
		}
	}
	return values
}

// ConfineVRAMFacet is the UnevaluatedFields name for an unestablished per-scope
// VRAM reservation (AIRA-269), spelled once so producer and consumers cannot drift.
const ConfineVRAMFacet = "vram"

// VRAMState discriminator values for ConfineSliceReserve.VRAMState (AIRA-269): the
// four situations vramCurrent() collapses into one "unevaluated" that the System
// VRAM bar must tell apart.
const (
	VRAMStateSet       = "set"
	VRAMStateNoGPUWork = "no-gpu-work"
	VRAMStateNoGPU     = "no-gpu"
	VRAMStateStale     = "stale"
)

// ApplyConfineScopeVRAM stamps each scope's declared VRAM reservation onto a
// listing's records, matched by scope id — the VRAM twin of
// ApplyConfineScopeReserves and the ONE place ConfineRecord.VRAMBytes is set. A
// scope present in the map (INCLUDING a value of 0, "declared no VRAM") gets an
// established VRAMBytes; a scope absent from the map gets nil (unevaluated), so no
// consumer must infer which of the two it holds.
func ApplyConfineScopeVRAM(scopes []ConfineRecord, vram map[string]int64) {
	applyConfineScopeCharge(scopes, vram, ConfineVRAMFacet, func(record *ConfineRecord) **int64 { return &record.VRAMBytes })
}

// ConfineCPUReservedFacet names an unestablished CPUReserved in UnevaluatedFields.
const ConfineCPUReservedFacet = "cpu_reserved"

// ApplyConfineScopeCPU stamps the CPU slots the ledger holds for each scope
// (AIRA-442), matched by scope id, on the terms of ApplyConfineScopeVRAM.
func ApplyConfineScopeCPU(scopes []ConfineRecord, cores map[string]int64) {
	applyConfineScopeCharge(scopes, cores, ConfineCPUReservedFacet, func(record *ConfineRecord) **int64 { return &record.CPUReserved })
}

// withoutConfineFacet returns a NEW slice when it has to drop something, and the
// original untouched when it does not. Compacting in place would be shorter and
// would quietly rewrite whatever else shares that backing array — a hazard with
// no upside on a list of at most a handful of short strings.
func withoutConfineFacet(facets []string, facet string) []string {
	kept := make([]string, 0, len(facets))
	for _, existing := range facets {
		if existing != facet {
			kept = append(kept, existing)
		}
	}
	if len(kept) == len(facets) {
		return facets
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

// ConfineCPUFrame is the SYSTEM-and-SLICE CPU counter pair, read as one sample
// with one timestamp (AIRA-137). It is the exact CPU analogue of the
// SystemMemTotal/SliceCurrent pair the RAM bar's "rest of system" region is
// derived from: rest-of-system CPU is a ROOT-cgroup aggregate minus the SLICE's
// own aggregate, never a sum over the individually listed scopes.
//
// Every counter is cumulative microseconds. Each has its own `Known` bit because
// the two reads fail independently — an unreadable slice cpu.stat must not also
// erase a root reading the same pass did establish — and because zero is a legal
// counter value that must never stand in for "unreadable".
//
// SampleUnixNano is the instant of the sample, taken by the SERVER between the
// two reads. It is on the wire because the client cannot substitute its own tick
// time: fetch, decode and render latency skew a client-side clock by tens of
// milliseconds against a one-second tick, which is a percent-level error on
// every rate derived from it. Zero means no sample instant was established, and
// then no rate may be computed from these counters at all.
type ConfineCPUFrame struct {
	SystemUsageUsec int64
	SystemKnown     bool
	SliceUsageUsec  int64
	SliceKnown      bool
	SampleUnixNano  int64
	// AIRA-370. /proc/pressure/cpu `some avg10` (percent); PressureKnown is
	// required to read it, since 0.00 is a real idle reading.
	PressureSomeAvg10 float64
	PressureKnown     bool
}

// ConfineCommandWireLimit bounds the bytes of /proc/<pid>/cmdline the scan reads
// and retains. It exists for AVAILABILITY, not neatness, on the same reasoning as
// ConfineReservationSignatureWireLimit below: a process's argv area can run to
// megabytes, and an unbounded copy of one per scope could push a `confine --list`
// reply past MaxFrameBytes — at which point `--list` fails for every job on the
// slice. Elision is MARKED (see confineCommandFromCmdline), never silent.
const ConfineCommandWireLimit = 4096

// confineCommandFromCmdline extracts the wrapped command from an `aira confine`
// supervisor's NUL-separated /proc/<pid>/cmdline.
//
// `aira confine`'s CLI syntax is always `confine [flags] -- <argv...>`, so the
// displayed command is everything AFTER the first bare `--`: aira's own flags are
// not what an operator scanning the table is looking for. When there is no `--`
// at all — which a real supervisor should never produce — the WHOLE argv is
// returned rather than the field being silently dropped.
//
// ok=false means nothing could be established: an empty cmdline (the process
// exited under the read, or is a kernel thread), or a `--` with nothing after it.
// Neither is ever rendered as an empty command.
//
// The argv is joined with single spaces. That is a RENDERING, not a shell-quoted
// round trip: an argument containing whitespace is not re-quoted, so the result
// is a faithful list of the real arguments and not something to paste back into a
// shell. Terminal-safety escaping belongs to the renderer, at the one boundary
// that actually reaches a terminal, exactly as it does for a reservation
// signature.
func confineCommandFromCmdline(data []byte) (string, bool) {
	elided := false
	if len(data) > ConfineCommandWireLimit {
		data = data[:ConfineCommandWireLimit]
		elided = true
	}
	argv := strings.Split(string(data), "\x00")
	// A cmdline is NUL-TERMINATED, so the split yields exactly ONE artefactual
	// trailing empty element. Exactly one is dropped: an empty ARGUMENT is legal
	// (`sh -c ""`), and trimming every trailing empty would delete a real one.
	if len(argv) > 0 && argv[len(argv)-1] == "" {
		argv = argv[:len(argv)-1]
	}
	if len(argv) == 0 {
		return "", false
	}
	for index, arg := range argv {
		if arg != "--" {
			continue
		}
		argv = argv[index+1:]
		if len(argv) == 0 {
			// `aira confine ... --` with nothing after it launches nothing. An
			// empty string here would render as a job running no command.
			return "", false
		}
		break
	}
	text := strings.Join(argv, " ")
	if strings.TrimSpace(text) == "" {
		// Nothing but empty arguments establishes no command to show.
		return "", false
	}
	if elided {
		// The bound above can cut mid-rune. Dropping the invalid tail keeps a
		// terminal-bound string well-formed; the ellipsis states that it happened.
		text = strings.ToValidUTF8(text, "") + " …"
	}
	return text, true
}

type ConfineListResult struct {
	Verdict string          `json:"verdict"`
	Reason  string          `json:"reason,omitempty"`
	Scopes  []ConfineRecord `json:"scopes"`
	// Queued are the jobs still waiting in the admission queue (AIRA-308), in the
	// daemon's evaluation order (pushed jobs first, AIRA-309) and bounded by ConfineQueuedRowLimit. A queued job
	// holds no scope, so it is NEVER in Scopes and every consumer of Scopes is
	// unaffected. Absent (omitted) when none are queued, when the caller was the
	// blocked launcher's own position probe, or when the daemon predates the field;
	// ConfineSliceReserve.Queued remains the true total waiting, so Queued shorter
	// than that is a truncation (or a scope-less per-test reservation, which has no
	// row) and a renderer must say so rather than present the list as complete.
	Queued []ConfineRecord `json:"queued,omitempty"`
	// QueuedByOwner counts every queued job, those beyond Queued's row limit
	// included, by session and repository (AIRA-434). A suite's workers are not jobs
	// and are not counted.
	QueuedByOwner []ConfineOwnerQueue  `json:"queued_by_owner,omitempty"`
	SliceReserve  *ConfineSliceReserve `json:"slice_reserve,omitempty"`
	// SessionTiers is the daemon's table of session priority marks (AIRA-381),
	// sorted by owner, from the daemon's own table, never the queue: a mark with
	// no waiting or running job is listed. ABSENT (nil) means unevaluated: an old
	// daemon, ci-shim mode, or stored marks that did not load at daemon start;
	// `[]` is a loaded, empty table ("none set"). Never rendered as one another.
	SessionTiers *[]ConfineSessionTier `json:"session_tiers,omitempty"`
}

// ConfineOwnerQueue is how many of one session's jobs from one repository are
// queued. Repo is the identity received at admission; "" when the launcher sent
// none.
type ConfineOwnerQueue struct {
	Owner  string `json:"owner"`
	Repo   string `json:"repo,omitempty"`
	Queued int    `json:"queued"`
}

// ConfineSessionTier is one session priority mark (AIRA-381): the FULL owner
// string a job's scope id carries, and a tier name other than the default (medium
// is no mark; session_tier.go).
type ConfineSessionTier struct {
	Owner string `json:"owner"`
	Tier  string `json:"tier"`
}

// ConfineSessionTierCap bounds the stored marks: a set that would add a 65th
// mark is refused E_CONFINE_SESSION_TIERS_FULL (re-set and remove pass).
const ConfineSessionTierCap = 64

// ConfineSessionTierResult is the reply to `aira confine-session-tier`: the
// session (owner string) set, its new tier and the tier it had before.
type ConfineSessionTierResult struct {
	Session  string `json:"session"`
	Tier     string `json:"tier"`
	Previous string `json:"previous"`
}

// ValidateConfineSessionTierArgs is the ONE validator of a session-tier set,
// applied by the CLI before sending and by the daemon on receipt (AIRA-381).
// The session is an owner string as a scope id carries it (an attested name, a
// cc-<id>, a worktree id or an inferred "@cwd-<dir>"), matched exactly; empty
// and "unknown" are refused, since neither names a session. The tier is one of
// SessionTierNames.
func ValidateConfineSessionTierArgs(session, tier string) error {
	if session == "" || session == ConfineUnknownOwner {
		return fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: session %q names no session; give the owner string a job's scope id carries (see `aira confine --list`)", session)
	}
	if err := ValidateConfineOwner(session); err != nil {
		return fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: session: %w", err)
	}
	if _, ok := ParseSessionTier(tier); !ok {
		return fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: tier %q must be one of %s", tier, strings.Join(SessionTierNames(), ", "))
	}
	return nil
}

type ConfineSliceReserve struct {
	GrantedBytes int64 `json:"granted_bytes"`
	CeilingBytes int64 `json:"ceiling_bytes"`
	Jobs         int   `json:"jobs"`
	// GrantedEstablished is the honesty bit for the ledger-derived numbers on
	// this struct (AIRA-220): GrantedBytes, Jobs, and the population split
	// (ScopeJobs/ScopeBytes, ReservationJobs/ReservationBytes) are meaningful ONLY
	// when it is true. Its precise meaning: the slice's queue (ledger) holds a
	// waiter or lease. It is false whenever the daemon holds none, which is NOT
	// only a fresh/restarted daemon before its first admission: the daemon reads
	// its queue as absent from the moment the last waiter releases (AIRA-228; the
	// queue object itself lives on, drained). A false bit must render as
	// `unevaluated`, never as a `0B granted / 0 admitted jobs` that reads "the
	// slice is empty, launch freely" while jobs are in fact live.
	//
	// S11 (design §4) also makes it false while the restart new-admission freeze
	// is active or any reloaded lease is still unanchored — the granted total is
	// not yet settled. (Before S12 a scan-adoption reserve was also folded in
	// here, with a scan-failure staleness gap; S12 deleted that reserve, so the
	// only ledger now is the connection-held one and the gap is gone. S11's reload
	// + re-declare is the post-restart guard in its place.) CeilingBytes is an
	// independent memory read and stays valid regardless of this bit.
	GrantedEstablished bool `json:"granted_established"`
	// Queued and FreezePhase answer "what is stuck, and why" for the admission
	// queue. Root-causing AIRA-59 required source reading precisely because
	// `confine --list` reported only ADMITTED jobs: nothing surfaced waiters that
	// were queued but ungranted, nor that a fairness freeze was holding them.
	// A queue with no waiters reports a known zero and phase "idle" — never
	// "unevaluated", which is reserved for state that could not be established.
	Queued      int    `json:"queued"`
	FreezePhase string `json:"freeze_phase,omitempty"`

	// AIRA-24. QueuePosition and QueuedAheadBytes answer ONE waiter's own
	// question — "where am I in that queue?" — which Queued above cannot: a
	// job blocked in admission for half an hour could see how many were
	// waiting but never whether it was next or last. They are populated ONLY
	// when the caller named its own scope id (the `scope_id` argument), and
	// only while that scope is still a QUEUED waiter; a granted, released, or
	// unknown scope id leaves both zero. `aira confine --list` never passes a
	// scope id, so its output is unchanged.
	//
	// Both are derived in the SAME locked pass as Queued, so position, total,
	// and bytes-ahead can never describe different instants.
	//
	// Position is an index in the daemon's EVALUATION order (pushed jobs
	// first, latest push first, then enqueue sequence — AIRA-309), not a
	// promise of grant order: a later, smaller waiter that fits can be admitted
	// past a head that is still too large, within that head's AIRA-307 budget
	// or in the backstop's backfilling pass. QueuedAheadBytes is the sum of the ledger
	// bookings of the queued waiters ahead (AIRA-324: a discounted pin counts at its
	// discounted booking, the bytes it will hold once granted) — a fact about the
	// queue, never an ETA, which the daemon cannot establish.
	//
	// Zero means "no position established", never "position zero": a reader
	// must render its absence as an absence and print nothing.
	QueuePosition    int   `json:"queue_position,omitempty"`
	QueuedAheadBytes int64 `json:"queued_ahead_bytes,omitempty"`

	// AIRA-186. The RESOLVED reserve of that SAME named waiter — the figure the
	// daemon is actually gating this job's admission on — taken from the same
	// locked pass and the same waiter as the two fields above.
	//
	// It exists because a blocked launcher cannot otherwise know it. An UNPINNED
	// request sends the daemon a compiled-in prior as a hint; resolveAdmitReserve
	// replaces it with a history-derived estimate before the job is ever queued,
	// and the client learns that number only on the single blocking admit
	// response. So while it waits, the figure its own progress line prints
	// ("requested reserve 2G, unpinned") is NOT the number the slice is
	// contending over, and a 35.7G estimate against a 61.6G ceiling is
	// indistinguishable at the wait site from ordinary contention — the exact
	// misreading AIRA-186 was filed for. It rides the AIRA-24 probe that already
	// asks for the position, so it costs no extra round trip and no new verb.
	//
	// Zero is an ABSENCE — the scope id is not a queued waiter here, or the
	// daemon does not report it — never a reserve of zero; a renderer must print
	// nothing rather than a fabricated figure. `aira confine --list` passes no
	// scope id, so its output is unchanged.
	ResolvedReserveBytes int64 `json:"resolved_reserve_bytes,omitempty"`

	// AIRA-350. The small-job lane, present only while it is on (every field
	// omitted otherwise, so a daemon with the lane off adds nothing to the wire).
	// LaneCapacityBytes is x, LaneJobMaxBytes y; LaneUsedBytes is S, the small
	// leases' summed bookings, and LaneJobs their count, from the same locked
	// pass as GrantedBytes and meaningful only when GrantedEstablished is.
	// LaneUsedBytes can exceed LaneCapacityBytes (main grants of small jobs, a
	// resize, a daemon restart re-booking pins); the lane is then shut until it
	// falls. LaneWait and HeldByHead are the AIRA-24 probe's own waiter's
	// last-pass diagnoses (see ConfineRecord). Diagnosis only.
	LaneCapacityBytes          int64  `json:"lane_capacity_bytes,omitempty"`
	LaneEffectiveCapacityBytes int64  `json:"lane_effective_capacity_bytes,omitempty"`
	LaneJobMaxBytes            int64  `json:"lane_job_max_bytes,omitempty"`
	LaneUsedBytes              int64  `json:"lane_used_bytes,omitempty"`
	LaneJobs                   int    `json:"lane_jobs,omitempty"`
	LaneWait                   string `json:"lane_wait,omitempty"`
	HeldByHead                 bool   `json:"held_by_head,omitempty"`
	// AIRA-370. BlockedBy is the AIRA-24 probe's own waiter's diagnosis (see
	// ConfineRecord.BlockedBy), lane on or off; absent for every caller that
	// named no queued scope id.
	BlockedBy []string `json:"blocked_by,omitempty"`
	// AIRA-370. The admission CPU SLOT ledger (AIRA-283), from the same locked
	// pass: CPUOutstandingCores is the cores the granted leases declared (meaningful
	// only when GrantedEstablished is), CPUCeilingCores the slots admission
	// allows (slots per core x cores). A BOOKING count, not CPU load: a slice
	// can be out of slots on an idle machine. Zero ceiling is an absence.
	CPUOutstandingCores int64 `json:"cpu_outstanding_cores,omitempty"`
	CPUCeilingCores     int64 `json:"cpu_ceiling_cores,omitempty"`
	// AIRA-438. CPUOverbookedCores is the part of CPUOutstandingCores held by short
	// jobs the small-job lane started beyond the ceiling, so CPUOutstandingCores can
	// exceed CPUCeilingCores by it; the ceiling binds only the rest.
	// LaneCPUOverbookLimit is the most the lane may hold so, absent while that is off.
	CPUOverbookedCores   int64 `json:"cpu_overbooked_cores,omitempty"`
	LaneCPUOverbookLimit int64 `json:"lane_cpu_overbook_limit,omitempty"`

	// AIRA-68. Jobs and GrantedBytes above are TOTALS over two structurally
	// different populations, and only one of them can ever appear as a row in the
	// Scopes table:
	//
	//   ScopeJobs        connection-held `aira confine` jobs        -> a row
	//   ReservationJobs  connection-held `aira confine-reserve`
	//                    per-test reservations, which create NO
	//                    cgroup scope at all                        -> NO row
	//
	// (A third population, S12-deleted: scopes the daemon's scan ADOPTED after a
	// restart. S11's reload + re-declare re-seeds survivors as connection-held
	// leases instead, so they now count under ScopeJobs.)
	//
	// Comparing Jobs against len(Scopes) is therefore invalid, and doing so is
	// what produced AIRA-68's P0 "23 admitted jobs, only 3 live scopes" report:
	// 20 of those were healthy per-test reservations from a running
	// --delegate-ram pytest suite. Jobs > len(Scopes) is the EXPECTED shape while
	// such a suite runs. Consumers wanting "how much is charged to something with
	// a scope" want ScopeBytes, never GrantedBytes.
	ScopeJobs        int   `json:"scope_jobs"`
	ScopeBytes       int64 `json:"scope_bytes"`
	ReservationJobs  int   `json:"reservation_jobs"`
	ReservationBytes int64 `json:"reservation_bytes"`

	// AIRA-103. WHY the ceiling is what it is. CeilingBytes above already derives
	// from the EFFECTIVE maximum, so it is honest without these; they exist so an
	// operator waiting on admission can tell external system memory pressure from
	// "the slice is simply full of AIRA's own jobs", which the numbers above
	// cannot distinguish.
	//
	// CeilingMode is "" when the subsystem is off, and then every other field
	// here is meaningless and must not be rendered. CeilingState is
	// "unthrottled" | "throttled" | "unevaluated" -- the last reserved for a
	// ceiling that could NOT be established and which must never render as a
	// number. A zero CeilingStaticBytes or MemAvailableBytes is likewise an
	// absence, never a measured zero.
	// CeilingHeld marks a ceiling whose numbers are the LAST ESTABLISHED ones,
	// not current readings: the newest sample failed and the hold TTL has not yet
	// expired. Every surface must say so rather than presenting a stale
	// MemAvailable as the current one.
	//
	// CeilingWouldBeBytes is what the ceiling WOULD be if applied. In enforce
	// mode it equals CeilingBytes; in observe mode it is the counterfactual,
	// because observe applies nothing and CeilingBytes there is the untouched
	// static capacity.
	// CeilingBasis (AIRA-106) names WHICH policy term reduced a THROTTLED ceiling:
	// "machine-reserve" (the static "leave this much of the machine outside the
	// slice" bound) or "system-pressure" (memory used outside the slice right
	// now). Empty in every other state. It exists because the two causes call for
	// opposite operator responses, and because the pre-AIRA-106 wording asserted
	// the pressure cause unconditionally — which the static term makes false on an
	// otherwise idle machine.
	CeilingMode         string                   `json:"ceiling_mode,omitempty"`
	CeilingState        string                   `json:"ceiling_state,omitempty"`
	CeilingBasis        string                   `json:"ceiling_basis,omitempty"`
	CeilingReason       string                   `json:"ceiling_reason,omitempty"`
	CeilingHeld         bool                     `json:"ceiling_held,omitempty"`
	CeilingStaticBytes  int64                    `json:"ceiling_static_bytes,omitempty"`
	CeilingWouldBeBytes int64                    `json:"ceiling_would_be_bytes,omitempty"`
	MemAvailableBytes   int64                    `json:"mem_available_bytes,omitempty"`
	OutsideConsumers    []ConfineOutsideConsumer `json:"outside_consumers,omitempty"`

	// ResidualJobs/ResidualBytes cross-check the derived split against the
	// daemon's incremental counters. They are equal by construction, so a
	// non-zero value here is a real lost or double ledger discharge. Signed:
	// negative means more was discharged than was ever charged, which is just as
	// real a defect as the positive direction.
	ResidualJobs  int   `json:"residual_jobs"`
	ResidualBytes int64 `json:"residual_bytes"`

	// AIRA-127. The system-and-slice frame `aira top` draws its RAM bar in. Every
	// one of these is a READING the confine-list pass already had in its hands or
	// takes from the same /proc/meminfo the ceiling subsystem samples; none of
	// them is a new admission signal, and nothing here participates in an
	// admission decision.
	//
	// ZERO IS AN ABSENCE in every field below, never a measured zero, and a
	// renderer must say "unevaluated" rather than draw a bar from it. Two
	// structural cases produce that absence deliberately:
	//
	//   - ci-shim mode, where the host's /proc/meminfo is NOT namespaced to the
	//     container (the same trap readShimMemory documents). Presenting host
	//     MemTotal as "total system RAM" beside an advisory container budget
	//     would be a fabricated frame, so shim mode publishes none of it.
	//   - a daemon-down client fallback, which builds no SliceReserve at all.
	//
	// SliceCurrentBytes/SliceReclaimableBytes come from the SAME memory reader
	// call whose `ok` gates this whole struct, so they describe the same instant
	// as GrantedBytes beside them. Reclaimable is carried separately rather than
	// pre-subtracted because the two are different facts: the slice's
	// non-reclaimable footprint is what MemAvailable does NOT already credit, and
	// that subtraction is a rendering judgement, not a reading.
	SystemMemTotalBytes     int64 `json:"system_mem_total_bytes,omitempty"`
	SystemMemAvailableBytes int64 `json:"system_mem_available_bytes,omitempty"`
	SliceCurrentBytes       int64 `json:"slice_current_bytes,omitempty"`
	SliceReclaimableBytes   int64 `json:"slice_reclaimable_bytes,omitempty"`
	// SliceMaxBytes is the slice's own live memory.max: the HARD limit, and the
	// figure every ceiling term below is a reduction of. Distinct from
	// CeilingStaticBytes, which carries the same reading only while the AIRA-103
	// ceiling subsystem is running and is absent when it is off.
	SliceMaxBytes int64 `json:"slice_max_bytes,omitempty"`
	// SliceHighBytes is the slice's memory.high SOFT limit -- reclaim pressure,
	// not a bound. SliceHighState is required to read it, and is the honesty bit:
	// "set" (a number), "none" (memory.high is `max` -- a POSITIVE fact that no
	// soft limit is configured), or "unevaluated" (the file could not be read or
	// parsed). A zero SliceHighBytes under state "set" cannot occur; under the
	// other two states the number is meaningless and must not be drawn.
	SliceHighBytes int64  `json:"slice_high_bytes,omitempty"`
	SliceHighState string `json:"slice_high_state,omitempty"`
	// CeilingEffectiveBytes is the AIRA-103/106 effective ceiling BEFORE the
	// per-job admission headroom CeilingBytes above subtracts. It is the figure
	// an operator sees a throttle in: when it sits below SliceMaxBytes, capacity
	// has been reduced by system pressure or the machine reserve, and the gap
	// between the two is the reduction. Zero when the subsystem is off.
	CeilingEffectiveBytes int64 `json:"ceiling_effective_bytes,omitempty"`

	// AIRA-137. The CPU frame `aira top` draws its CPU bar in — the exact
	// structural mirror of the RAM frame above, and published under the same
	// rules: withheld ENTIRELY in shim mode (a container's host-visible root
	// cgroup cpu.stat is not namespaced to it, so it is not a frame anybody
	// measured), and feeding no admission decision anywhere.
	//
	// System/Slice are CUMULATIVE cpu.stat `usage_usec` counters for the ROOT
	// cgroup and for this slice. CPUSampleUnixNano is the server-side instant
	// they were read at. A rate is (Δusec / Δwall-clock) across two ticks and is
	// computed by the CONSUMER, never here: the daemon holds no per-client tick
	// history and inventing one would make two clients on different refresh
	// intervals disagree about the same machine.
	//
	// SystemCPUKnown/SliceCPUKnown are required to read the counters. Unlike the
	// byte fields above, ZERO IS A LEGAL VALUE here — an idle cgroup really does
	// publish usage_usec 0 — so the absence bit cannot be folded into the number.
	//
	// CPUCores is runtime.NumCPU() on the daemon's host: the bar's TOTAL CAPACITY
	// is core-count × one core of CPU time per unit wall-clock. Zero is an
	// absence, and a bar with no established core count is not drawn.
	SystemCPUUsageUsec int64 `json:"system_cpu_usage_usec,omitempty"`
	SystemCPUKnown     bool  `json:"system_cpu_known,omitempty"`
	SliceCPUUsageUsec  int64 `json:"slice_cpu_usage_usec,omitempty"`
	SliceCPUKnown      bool  `json:"slice_cpu_known,omitempty"`
	CPUSampleUnixNano  int64 `json:"cpu_sample_unix_nano,omitempty"`
	CPUCores           int   `json:"cpu_cores,omitempty"`
	// AIRA-370. The machine's CPU LOAD, as distinct from the slot ledger above:
	// /proc/pressure/cpu `some avg10`, the percent of the last 10 s in which some
	// task was runnable but waiting for a CPU. Context only, never an admission
	// input. nil is unevaluated (unreadable, no PSI, or shim mode), never 0.
	CPUPressureSomeAvg10 *float64 `json:"cpu_pressure_some_avg10,omitempty"`

	// AIRA-269. The VRAM frame `aira top` draws its System VRAM bar in — the
	// structural mirror of the RAM/CPU frames, published under the same rules
	// (withheld in shim mode; feeds no admission decision). Unlike CPU (a live
	// rate) it is a real admission LEDGER, so it mirrors the RAM frame's
	// granted-vs-total shape: VRAMOutstandingBytes is Σ declared --vram over
	// granted+accounted leases (the ledger charge), VRAMBudgetBytes the effective
	// budget (already clamped to the card by vramEffectiveBudget),
	// VRAMTotalBytes/VRAMFreeBytes the physical card reading from the daemon's
	// off-lock nvidia-smi snapshot, VRAMHeadroomBytes the admission headroom. The
	// admit-fit ceiling the operator cares about is
	// min(VRAMBudgetBytes, VRAMFreeBytes − VRAMHeadroomBytes), computed by the
	// consumer (never drawn wider than that).
	//
	// VRAMState is the honesty discriminator the two-state RAM/reserve bit cannot
	// express, because the daemon's vramCurrent() collapses FOUR situations the
	// operator must tell apart. The byte fields are meaningful ONLY under "set"
	// (VRAMTotalBytes/VRAMFreeBytes also under "stale", carried from the last good
	// sample); every other state renders a Reason, never a fabricated width:
	//   VRAMStateSet        a fresh evaluated snapshot.
	//   VRAMStateNoGPUWork  no --vram job has ever been admitted, so the sampler
	//                       was never armed. A POSITIVE fact ("no GPU work"), not a
	//                       read failure.
	//   VRAMStateNoGPU      the sampler ran and could not read a GPU (absent /
	//                       nvidia-smi errored) — a genuine unreadable.
	//   VRAMStateStale      the newest good sample is older than the staleness
	//                       bound (the sampler stopped/hung).
	VRAMOutstandingBytes int64  `json:"vram_outstanding_bytes,omitempty"`
	VRAMBudgetBytes      int64  `json:"vram_budget_bytes,omitempty"`
	VRAMTotalBytes       int64  `json:"vram_total_bytes,omitempty"`
	VRAMFreeBytes        int64  `json:"vram_free_bytes,omitempty"`
	VRAMHeadroomBytes    int64  `json:"vram_headroom_bytes,omitempty"`
	VRAMState            string `json:"vram_state,omitempty"`

	// AIRA-121. Containment/BudgetSource carry the ci-shim disposition on the
	// SAME summary line the granted/ceiling numbers are printed on. Without them
	// the reserve line in shim mode is byte-identical to a real slice's, which
	// would present an ADVISORY budget as an enforced ceiling -- the one place an
	// operator is most likely to read the number as a guarantee.
	//
	// Both empty in real mode, so every existing summary line is unchanged.
	Containment  string `json:"containment,omitempty"`
	BudgetSource string `json:"budget_source,omitempty"`

	// Exclusive is AIRA-101's slice-exclusivity state, derived in the SAME locked
	// pass as every count above so an operator can never be shown an exclusive
	// holder alongside figures from a different instant.
	//
	// nil means NO exclusivity is active. That is a POSITIVE fact established by
	// the same walk, never an unevaluated reading, and consumers must render it as
	// "none" rather than as unknown — an operator whose job is blocked needs to be
	// able to rule a benchmark out, not merely fail to see one.
	Exclusive *ConfineExclusiveState `json:"exclusive,omitempty"`

	// AIRA-108. The scope-less population, NAMED. ReservationJobs/ReservationBytes
	// above are an aggregate, and an aggregate is exactly what could not settle
	// AIRA-108: 5.5 GB of a shared 62 GB machine-wide ceiling was pinned by
	// "5 scope-less reservations" and no AIRA surface could say by WHAT.
	//
	// That mattered because a GRANTED `aira confine-reserve` helper and one still
	// WAITING for admission are byte-identical in `ps` — same argv, same
	// `--max-wait 300s` — so an operator who saw a long-lived helper could not
	// establish which of the two states it was in, and the only inference left was
	// the wrong one: that it had blown its declared bound. (It had not: a granted
	// reservation is held until its stdin closes, by design, for the whole life of
	// the test it was granted for.) Two sessions spent hours at /proc level and
	// filed a P0 that was not there. AIRA-68's comment above records the FIRST
	// false P0 from this same blind spot; the aggregate line it added is
	// demonstrably not sufficient on its own.
	//
	// Every row is a GRANTED, accounted, scope-less waiter — EXACTLY the
	// population ReservationJobs/ReservationBytes already count, no wider and no
	// narrower — derived in the same locked pass as every count above, so rows and
	// totals always describe one instant. Truncated to the longest-held few (the
	// renderer says how many were elided); an empty slice is a real "none", never
	// an unevaluated read, for the same reason Exclusive's nil is.
	//
	// "Scope-less" is a structural fact, not a verb: `aira confine-reserve` is
	// overwhelmingly what lands here, but any admission that creates no cgroup
	// scope does — `aira run` among them. The rows therefore say what the daemon
	// KNOWS (granted, this big, held this long, under this signature) and never
	// name a verb it did not observe. This is the pre-existing shape of the
	// aggregate above; the rows make it visible rather than change it.
	Reservations []ConfineReservationHold `json:"reservations,omitempty"`
}

// ConfineOutsideConsumer describes a non-slice process consuming significant
// RSS while the slice ceiling is throttled by system memory pressure.
type ConfineOutsideConsumer struct {
	PID      int    `json:"pid"`
	Comm     string `json:"comm"`
	RSSBytes int64  `json:"rss_bytes"`
}

// ConfineReservationHold is one scope-less admission the daemon is holding right
// now — typically an `aira confine-reserve --pinned` per-test RAM lease.
type ConfineReservationHold struct {
	// State is always "holding" today, and is nevertheless carried on the wire
	// rather than left implicit. A row that does not SAY what it is leaves the
	// reader to infer it from the section it was printed under, and inferring
	// state from context is the exact failure this whole field exists to end.
	State string `json:"state"`
	// Signature is client-supplied text (`pytest:<nodeid>` for the per-test
	// governor). It is UNTRUSTED and must be escaped and length-limited by every
	// renderer — it reaches a terminal.
	Signature string `json:"signature,omitempty"`
	Reserve   int64  `json:"reserve"`
	// HeldMS is milliseconds since the grant was delivered — the number that
	// answers "is this stuck?". A duration, never a wall-clock instant, so a
	// reader never has to reconcile the daemon's clock against its own.
	HeldMS int64 `json:"held_ms"`
}

// The three states ConfineSliceReserve.SliceHighState may carry. "none" is a
// POSITIVE fact (memory.high reads `max`, so no soft limit is configured) and is
// deliberately distinct from "unevaluated" (the file could not be read); a
// renderer that collapsed the two would present an unreadable cgroup as an
// unlimited one.
const (
	ConfineSliceHighSet         = "set"
	ConfineSliceHighNone        = "none"
	ConfineSliceHighUnevaluated = "unevaluated"
)

// ConfineReservationStateHolding is the only state a reservation row carries
// today: the daemon has granted this reserve and is holding it until the client
// drops its connection. It is spelled out on the wire rather than implied so a
// later state cannot silently inherit this one's meaning.
const ConfineReservationStateHolding = "holding"

// ConfineReservationSignatureLimit bounds a rendered signature. A pytest nodeid
// is already long and is entirely client-supplied, so the terminal boundary
// truncates rather than trusting it to be reasonable.
const ConfineReservationSignatureLimit = 96

// ConfineReservationSignatureWireLimit bounds the signature the DAEMON retains
// and puts on the wire, and it exists for availability, not neatness: the admit
// protocol accepts a signature of any length up to the 16 MiB frame, so an
// unbounded diagnostic copy would let a few hostile (or merely absurd)
// reservations push the whole confine-list response past MaxFrameBytes — at
// which point `confine --list` fails for every job on that slice. It is wider
// than the render limit on purpose: a JSON consumer should get the full nodeid
// of any realistic caller, while the terminal gets a line it can display.
const ConfineReservationSignatureWireLimit = 512

// ConfineReservationRowLimit is how many reservation rows a renderer prints. The
// rest are reported as a count, never dropped silently: a suite with 40 workers
// must not turn `confine --list` into a wall of text, and must not be able to
// hide the oldest hold either — which is why the rows kept are the LONGEST-HELD.
const ConfineReservationRowLimit = 10

// ConfineExclusiveState names which job holds (or is draining toward) exclusive
// use of a slice, so a blocked operator learns a benchmark is running rather
// than concluding the slice is merely full.
type ConfineExclusiveState struct {
	// State is "draining" (stopping new admissions, waiting for running jobs to
	// finish) or "held" (the exclusive job is running alone).
	State   string `json:"state"`
	Name    string `json:"name,omitempty"`
	Owner   string `json:"owner,omitempty"`
	ScopeID string `json:"scope_id,omitempty"`
	// WaitingJobs counts the queued waiters actually held up behind it. It never
	// counts the exclusive job as waiting for itself.
	WaitingJobs int `json:"waiting_jobs"`

	// AIRA-119. SinceMS is how long THIS state has been in effect — measured from
	// the exclusive waiter's own grant for "held", and from its enqueue for
	// "draining" — derived in the SAME locked pass as the identity above, so the
	// age and the job it describes can never come from different instants.
	//
	// It exists because the identity alone is not enough to act on, which is the
	// defect AIRA-119 records. Name defaults to "job" for every unnamed confine,
	// Owner may come from AIRA_CONFINE_OWNER and so appears in no argv, and in the
	// "draining" state the named job HAS NOT LAUNCHED YET: it owns no process and
	// no cgroup scope, by construction (`aira confine` creates its scope only
	// after admission is granted), so it has no row in the Scopes table either. An
	// operator who greps for the named job therefore finds nothing and reasonably
	// concludes the daemon is naming a job that already released. The age is what
	// separates a healthy drain from a stuck one, and ScopeID above is the handle
	// that makes the named job findable at all — the daemon has always sent it and
	// no face has ever rendered it.
	//
	// Zero is an UNESTABLISHED age (an anchor the daemon never set, or a clock
	// that went backwards), never "zero seconds": a renderer must omit the clause
	// rather than print a fabricated 0s.
	SinceMS int64 `json:"since_ms,omitempty"`

	// AIRA-185. Reason is the holder's own free-text label for WHY the slice is
	// exclusive ("deploy: slice-ceiling flip"), supplied by `aira drain wait
	// --reason`. It exists because Name cannot carry it: Name must be a valid
	// confine identity (no spaces, no colons) and must match the scope id, so a
	// human-readable purpose has nowhere to live in the identity fields.
	//
	// It is DIAGNOSTIC ONLY and takes part in no admission, gate or reaping
	// decision anywhere: an absent, malformed or hostile value can only change
	// what an operator is shown.
	//
	// Empty means the holder supplied none — every `aira confine --exclusive` does
	// — and a renderer must omit the clause rather than invent one. It is
	// UNTRUSTED terminal-bound text: bounded on the wire by
	// ConfineExclusiveReasonWireLimit and escaped plus re-bounded by every
	// renderer.
	Reason string `json:"reason,omitempty"`
}

// ConfineExclusiveReasonWireLimit bounds the reason the DAEMON retains and puts
// on the wire, for the same availability reason
// ConfineReservationSignatureWireLimit exists: the admit protocol would
// otherwise accept a reason of any size up to the 16 MiB frame, and an
// unbounded diagnostic copy on a long-lived waiter would ride into every
// `confine --list` reply until the response exceeded MaxFrameBytes and the verb
// stopped working for every job on the slice.
const ConfineExclusiveReasonWireLimit = 512

// ConfineExclusiveReasonLimit bounds what a RENDERER prints. Narrower than the
// wire limit on purpose: a JSON consumer should get the whole label, while the
// terminal gets a line it can display beside the identity it qualifies.
const ConfineExclusiveReasonLimit = 96

// ConfineKillResult is the reply to `aira confine --kill`. Phase says which job
// the selector reached (AIRA-328): a RUNNING job's scope was cgroup.kill'ed and
// confirmed empty (status "killed"), or a QUEUED job's admission wait was
// cancelled before it ran (status "cancelled"; nothing of it ever executed, and
// its launcher exits with `ran=no code=U_ADMIT_CANCELLED`).
type ConfineKillResult struct {
	Status  string `json:"status"`
	Phase   string `json:"phase"`
	ScopeID string `json:"scope_id"`
	Name    string `json:"name"`
	Owner   string `json:"owner"`
}

// The --kill result vocabulary (AIRA-328). Exact-match tokens.
const (
	ConfineKillStatusKilled    = "killed"
	ConfineKillStatusCancelled = "cancelled"
	ConfineKillPhaseRunning    = "running"
	ConfineKillPhaseQueued     = "queued"
)

// ConfineFrontResult is the reply to `aira confine --front` (AIRA-309): the job
// pushed to the head of the admission queue. It carries no position: a push
// always takes the fresh maximum pushSeq under the same lock as the reply, so the
// pushed job is always first in the evaluation order.
type ConfineFrontResult struct {
	Status  string `json:"status"`
	ScopeID string `json:"scope_id"`
	Name    string `json:"name"`
	Owner   string `json:"owner"`
}

// ConfineResizeResult is the reply to `aira confine --resize` (AIRA-312): the
// running job whose admission-ledger reserve was lowered, and the reserve before
// and after. It describes the LEDGER only: the job's memory.max cap is not
// touched, and any later re-declare of the lease restores OldReserveBytes.
type ConfineResizeResult struct {
	Status          string `json:"status"`
	ScopeID         string `json:"scope_id"`
	Name            string `json:"name"`
	Owner           string `json:"owner"`
	OldReserveBytes int64  `json:"old_reserve_bytes"`
	NewReserveBytes int64  `json:"new_reserve_bytes"`
}

type ConfineReapResult struct {
	Verdict string   `json:"verdict"`
	Reason  string   `json:"reason,omitempty"`
	Reaped  []string `json:"reaped"`
	Skipped int      `json:"skipped"`
}

// FailfastTripResult is the daemon's answer to a confine-failfast trip (AIRA-247).
// Applied is false with a real-cgroup daemon — a trip has NO effect there, and
// this states that explicitly rather than returning a silent success (a fake pass
// by the honesty discipline). Signalled is a COUNT of best-effort SIGUSR1s sent to
// victim supervisors, never a claim of confirmed kills: a ci-shim daemon has no
// cgroup to read empty, so it cannot confirm a death and never asserts one.
type FailfastTripResult struct {
	Applied   bool   `json:"applied"`
	Mode      string `json:"mode"`
	Signalled int    `json:"signalled"`
	Reason    string `json:"reason,omitempty"`
}

// orphanedConfineScopeCandidates requires positive proof for every orphan
// facet. Unknown population, supervisor, or age state is never a candidate. A
// scope with a live daemon admit lease (hasLiveLease) is NEVER a candidate: that
// is the authoritative, PID-namespace-independent liveness signal — kill(pid,0)
// alone can misjudge a supervisor whose scope-id PID is namespace-local.
func orphanedConfineScopeCandidates(records []ConfineRecord, grace time.Duration, supervisorDead func(pid int) bool, hasLiveLease func(scopeID string) bool) []ConfineRecord {
	graceSeconds := int64(grace / time.Second)
	candidates := make([]ConfineRecord, 0)
	if supervisorDead == nil {
		return candidates
	}
	for _, record := range records {
		if record.Populated == nil || *record.Populated != 0 ||
			record.SupervisorPID == nil || !supervisorDead(*record.SupervisorPID) ||
			record.AgeSeconds == nil || *record.AgeSeconds < graceSeconds ||
			record.Pending ||
			(hasLiveLease != nil && hasLiveLease(record.ScopeID)) {
			continue
		}
		candidates = append(candidates, record)
	}
	return candidates
}

func ListConfines(ctx context.Context, slicePath string, registry []ConfineRegistryEntry) (ConfineListResult, error) {
	return listConfines(ctx, slicePath, registry)
}

// ReadConfineCPUFrame samples the root-cgroup and slice CPU counters for
// `aira top`'s CPU bar (AIRA-137). It reads two cgroup files and a clock; it
// takes no lock, makes no decision, and returns an all-unknown frame rather than
// an error on any platform or host where the counters are not available.
func ReadConfineCPUFrame(slicePath string) ConfineCPUFrame {
	return readConfineCPUFrame(slicePath)
}

func KillConfine(ctx context.Context, slicePath, selector, callerOwner string, steal bool, registry []ConfineRegistryEntry) (ConfineKillResult, error) {
	return killConfine(ctx, slicePath, selector, callerOwner, steal, registry, 2*time.Second)
}
