// Package codes is the leaf home of AIRA's stable error-code catalogue.
//
// The catalogue is the exit contract every face publishes: the CLI exit status,
// the daemon and MCP response envelopes, and the generated Skill contract all
// derive from it. It therefore belongs below every layer that needs it, with no
// dependencies of its own, rather than inside internal/store beside the check
// verb that happened to introduce it (AIRA-87).
//
// A code the tree can actually emit must be catalogued, and a catalogued code
// must be emittable. produced_test.go enforces both directions against a static
// scan of the source tree, and every accepted divergence is written down there
// with its reason.
//
// The exit buckets are:
//
//	0  warning only; the operation succeeded (every W_ code)
//	1  the operation genuinely failed
//	2  the request was bad: argument, selector, or a named target that cannot
//	   serve it
//	3  the result is unevaluated — not a pass and not a fail (every U_ code)
//	4  internal or infrastructure failure: the machine, store, or daemon could
//	   not carry the request out
//
// The 1-versus-2 line is the one the catalogue gets asked about most, so it is
// written down rather than left to per-code taste: a refusal is 1 when the
// request is well formed and some durable state refuses it *now* (already
// exists, held, conflicted, not in the state the operation needs — change the
// state and the same request succeeds), and 2 when no change of state would let
// that request through as written (a malformed argument, or a named target that
// can never serve it). E_RELATION_EXISTS, E_LEASE_HELD, E_WRITE_CONFLICT,
// E_PREFIX_OWNERSHIP_CONFLICT, E_TRANSITION_INVALID and E_INTENT_NOT_PENDING are
// the 1 side; E_NOT_FOUND, E_SELECTOR_INVALID and the E_*_ARGUMENT_INVALID
// family are the 2 side. Two entries predated the rule and sat on the other side
// of it — E_ALREADY_INITIALIZED and E_RANT_IDEMPOTENCY_CONFLICT, both catalogued
// at 2 before the rule was written down, and both state conflicts by it.
// AIRA-125 moved both to 1 rather than record an exception at either, because an
// exception is what the next author would cite: two entries pointing away from
// the stated rule is exactly the ambiguity that left AIRA-87's eleven undecided.
// The catalogue now has no 1-versus-2 counter-example in either direction, and
// TestStateConflictCodesExitOne in produced_test.go pins that.
//
// A code's bucket is a published contract, so choosing one is a decision to be
// made deliberately rather than by falling through ExitForCode's default.
// AIRA-107 decided a bucket for the eleven E_ codes AIRA-87 had catalogued at
// that default; each of those entries carries its reasoning inline below, and
// TestRebucketedCodesFollowTheKindConvention pins every one of them. Four of the
// eleven are decided AT 1, which is a decision and not a non-answer: the defect
// AIRA-107 exists to fix is a bucket nobody chose, not the number 1.
//
// One rule constrains that choice from outside the catalogue. A code that only
// ever travels as a CheckFinding — never raised as an error, never assigned to
// Response.Code — cannot pick its bucket freely, because `aira check` derives
// its exit from the report verdict (core.exitCode), not from the finding's code.
// Its catalogued exit must therefore be the exit the verdict actually produces,
// or the generated Skill/agent-guide contract publishes a number no face emits.
// core.TestFindingOnlyCodesExitAsTheirCheckVerdictDoes enforces that.
package codes

var ExitCodes = map[string]int{
	"E_CONFIG_MISSING": 2, "E_CONFIG_INVALID": 2, "E_NOT_PROJECT": 2,
	"E_ID_INVALID": 2, "E_SELECTOR_INVALID": 2, "E_NOT_FOUND": 2,
	"E_SELECTOR_AMBIGUOUS": 2, "E_UNKNOWN_VERB": 2,
	"E_NOT_ADOPTED": 2, "E_NO_PROJECT": 2,
	// AIRA-125 moved this from 2 to 1. Both emitters refuse a well-formed request
	// because durable state already holds the record `init` would create:
	// app.Init finds .aira/config on disk (app/project.go:422) and
	// store.PreflightAdoption finds a projects row for this project
	// (store/lifecycle.go:162). Remove the config, or eject the project, and the
	// identical request succeeds — which is the 1 side of the rule in the package
	// comment, and the same already-exists shape as E_RELATION_EXISTS and
	// E_PREFIX_OWNERSHIP_CONFLICT (all 1).
	"E_ALREADY_INITIALIZED": 1,
	"E_GLOB_INVALID":        2,
	"E_DAEMON_UNAVAILABLE":  4, "E_DAEMON_BUSY": 4, "E_DAEMON_TIMEOUT": 3,
	"E_DAEMON_PROJECT_INVALID": 2, "E_DAEMON_PROTOCOL": 2, "E_DAEMON_INTERNAL": 4,
	// AIRA-280. A reply the daemon built but could not send (over the frame limit),
	// answered in its place. A transport-class failure like its neighbours.
	"E_DAEMON_RESPONSE_TOO_LARGE": 4,
	"U_DAEMON_OUTCOME_UNKNOWN":    3,
	"E_DB_BUSY":                   4, "E_DB_CORRUPT": 4, "E_RECEIPT_IO": 4,
	"E_RECONCILE_REQUIRED": 4, "E_GIT_SCAN": 4, "E_INTERNAL": 4,
	"E_JOURNAL_CORRUPT": 4,
	"E_SCHEMA_INVALID":  4, "E_EJECT_LIVE_STATE": 1, "E_EJECT_UNVERIFIED": 3, "E_PURGE_DIRTY": 1,
	"E_FINDING_INVALID": 2, "E_WAIVER_REASON_REQUIRED": 2, "E_QUERY_INVALID": 2,
	"E_REQUIREMENT_INVALID": 2,
	// AIRA-170. The ticket-shaped member of the entity-integrity family above:
	// a ticket's OWN field (schema, title, status, kind, severity, labels) is
	// invalid. Every one of those refusals used to be raised as
	// E_CONFIG_INVALID, which names the wrong artefact — it tells an agent that
	// `.aira/config` is broken when the config is fine and one ticket file is
	// not. It takes 2, the exit E_CONFIG_INVALID already carried, so the move is
	// a naming fix with no exit-contract change for the population that moved:
	// every face still exits exactly as it did. The frontmatter-SHAPE errors in
	// domain.ParseTicket (missing/malformed/trailing frontmatter, a body that
	// does not end in a newline) deliberately keep E_CONFIG_INVALID — those are
	// refusals of the file's serialised form before any field exists to be
	// judged — and every store site that classifies on E_CONFIG_INVALID accepts
	// both codes, so a ticket file's classification is identical either way.
	"E_TICKET_INVALID": 2,
	// AIRA-270. The `aira get <id>` verb raises this in place of a bare E_NOT_FOUND
	// when no ticket file is present in the current worktree BUT the machine-wide
	// ledger holds a ticket allocation (allocated or materialised) for the id — the
	// id was minted in this project, it is just not checked out here (it may be
	// committed on another branch/worktree, or its uncommitted file was lost when a
	// worktree was removed — the reporter's case). It does NOT assert the ticket is
	// lost: the store cannot cheaply know that (a git-tracked file's presence is
	// per-checkout), so the code means only "allocated, not present here", which is
	// true in every branch. It is a 2 like the E_NOT_FOUND it refines: the request
	// is well formed and no state reachable from THIS worktree serves it. It is
	// raised ONLY by the get verb, never by store.Get itself, so the many other
	// exactRecord/Get callers (list, import-link, relation) keep bare E_NOT_FOUND.
	"E_TICKET_NOT_IN_WORKTREE": 2,
	"E_COMPUTE_INVALID":        2, "E_COMPUTE_PROVIDER_UNKNOWN": 2, "E_COMPUTE_CONSERVATION": 0,
	// AIRA-284. `spend add --turn-id` found a retained row holding the same
	// (source, session, agent, turn-id) key but a different payload (counters, model, provider, reported total,
	// cost_usd, reasoning subset, declared ticket or phase).
	// The request is well formed and the stored row is observable state that
	// refuses it now, so this is the 1 side of the rule above, like
	// E_RANT_IDEMPOTENCY_CONFLICT: the first payload stands, nothing is merged.
	"E_COMPUTE_TURN_CONFLICT": 1,
	"E_IMPORT_INVALID":        2, "E_ARGUMENT_INVALID": 2,
	"E_TESTREPORT_INVALID": 2, "E_TESTREPORT_FLAKY": 1,
	"E_RANT_INVALID": 2, "E_RANT_TOO_LARGE": 2, "E_RANT_REF_INVALID": 2,
	// AIRA-125 moved this from 2 to 1, splitting it off the E_RANT_* bad-request
	// family above. Its neighbours there reject what the caller wrote — a body that
	// fails validation, one over the size bound, a malformed ref — and no state
	// change makes any of those requests succeed as written. This one is different
	// in kind: the request is well formed, and it is refused only because a stored
	// rant already claims that idempotency key with different input
	// (store/rant.go:66). The key is the caller's to choose, so a replay against
	// fresh input succeeds and the stored row is observable state. That is the
	// 1 side of the rule in the package comment, and the same shape as
	// E_WRITE_CONFLICT.
	"E_RANT_IDEMPOTENCY_CONFLICT": 1,
	// AIRA-107 split the redaction pair, which AIRA-87 had left together at the
	// default. E_RANT_REDACTED refuses an operation on a rant whose body is gone:
	// the caller named a target that cannot serve the request, which is the same
	// bad-request shape as the E_RANT_* family above and E_NOT_FOUND, so 2.
	// E_RANT_REDACTION_INCOMPLETE is the opposite kind of answer entirely — the
	// store could not complete the physical erasure (a held WAL keeps the old
	// bytes reachable) — which is a storage-infrastructure failure, not anything
	// the caller wrote, so it joins E_DB_BUSY / E_RECEIPT_IO at 4.
	"E_RANT_REDACTED": 2, "E_RANT_REDACTION_INCOMPLETE": 4,
	// E_SKILL_INSTALL is registered at 2 because that is what the skill
	// installer actually returns: cmd/aira/skill.go writes the error and
	// returns 2 directly rather than routing through ExitForCode.
	"E_SKILL_INSTALL":              2,
	"E_INDEX_UNEVALUATED":          3,
	"U_INDEX_UNESTABLISHED":        3,
	"U_CHECK_UNEVALUATED":          3,
	"U_COMPUTE_UNEVALUATED":        3,
	"U_INSIGHT_UNEVALUATED":        3,
	"U_TESTREPORT_INCOMPARABLE":    3,
	"U_REVIEW_SECTION_UNEVALUATED": 3,
	// Check-report vocabulary. These codes travel in the response payload —
	// CheckFinding.Code and TicketRecord.Warnings — rather than in Response.Code,
	// but they are part of the same published contract every face renders, and
	// U_RELATION_GRAPH_UNESTABLISHED is additionally raised as an error by
	// scan_read.go exactly like its catalogued twin U_INDEX_UNESTABLISHED, so it
	// must exit 3 rather than falling through to the default (AIRA-87).
	// Both divergence codes report that a derived index disagrees with the
	// canonical git-file truth it is projected from. AIRA-107 decided them at 1,
	// and the reason is the finding-only rule in the package comment rather than
	// a family resemblance: neither code is ever raised as an error. Every
	// emission is a CheckFinding{Kind:"fail"} (store/finding.go:624-645,
	// store/relation_ready.go:402/408), and `aira check` takes its exit from the
	// report verdict, not from a finding's code — core.exitCode maps verdict
	// "fail" to 1. Phase-1 spec §8 agrees: exit 1 is "at least one selected check
	// is fail or a fail-closed integrity error exists", while 4 is reserved for
	// "store/reconciliation failed BEFORE the requested checks could be
	// evaluated". A detected divergence is an evaluated failing check, so 4 would
	// publish, through the generated Skill and agent-guide contract, an exit no
	// face can produce. They sit at 1 with their fellow check-report failure
	// codes E_RELATION_TARGET_MISSING and E_DUPLICATE_ID below.
	//
	// The store-integrity family (E_JOURNAL_CORRUPT, E_RECONCILE_REQUIRED,
	// E_DB_CORRUPT) is a different kind of thing despite the similar subject
	// matter: those are raised as errors and abort the request, which is what
	// earns them 4.
	"E_FINDING_INDEX_DIVERGENCE": 1, "E_RELATION_INDEX_DIVERGENCE": 1,
	"U_RELATION_GRAPH_UNESTABLISHED": 3, "U_RELATION_OWNER_UNREADABLE": 3,
	"W_STALE_INDEX": 0, "W_ORPHAN_WORKTREE": 0, "W_WORKTREE_DIVERGENCE": 0,
	"W_AREA_OVERLAP": 0, "W_RELATION_TARGET_MISSING": 0, "W_RELATION_INVALID": 0,
	"W_CROSS_PROJECT_RELATION": 0, "W_RELATION_UNOBSERVABLE": 0,
	// Run-input transport codes (used by `confine-input` over the run-input socket).
	"E_RUN_INPUT_UNAVAILABLE": 1, "E_RUN_INPUT_NOT_READY": 3, "E_RUN_INPUT_UNREACHABLE": 4,
	"E_RUN_INPUT_CLOSED": 1, "E_RUN_INPUT_BUSY": 1, "E_RUN_INPUT_FOREIGN_OWNER": 1,
	"E_RUN_INPUT_PARTIAL": 1, "E_RUN_INPUT_OUTCOME_UNKNOWN": 3, "E_RUN_INPUT_PROTOCOL": 2,
	"E_RUN_INPUT_PATH_TOO_LONG":  2,
	"E_CONFINE_ARGUMENT_INVALID": 2, "E_CONFINE_UNAVAILABLE": 4,
	// A refused over-ceiling admission wait is a bad request, like any other
	// argument error, so it exits 2 rather than falling through to a default.
	"E_ADMIT_WAIT_TOO_LONG": 2,
	// The other two terminal admission rejections the daemon can answer with
	// (daemon.CodeAdmitTooLarge / CodeAdmitSaturated). AIRA-87 catalogued them at
	// the default without deciding a bucket; AIRA-107 made that decision, and it
	// splits them because they are not the same kind of "no". E_ADMIT_TOO_LARGE
	// says the request can never be satisfied on this slice at any time — the
	// reserve exceeds the ceiling itself — which is a bad request exactly like
	// E_ADMIT_WAIT_TOO_LONG above, so 2. E_ADMIT_SATURATED says the request is
	// well-formed and the machine ran out of capacity for it within the wait: a
	// resource-exhaustion condition about the host, not about the argv, so it
	// joins E_DAEMON_BUSY and E_DB_BUSY at 4. The distinction is the one an agent
	// actually needs from an exit status alone: 2 means fix the request, 4 means
	// retry when the box is free.
	"E_ADMIT_TOO_LARGE": 2, "E_ADMIT_SATURATED": 4,
	// AIRA-268's two VRAM-admission refusals, on the same 2-vs-4 split.
	// E_ADMIT_VRAM_TOO_LARGE: the declared VRAM exceeds the configured budget —
	// it can never fit on this box, a bad request like E_ADMIT_TOO_LARGE, so 2.
	// E_ADMIT_VRAM_UNAVAILABLE: a job DECLARED VRAM but the GPU could not be read
	// (no GPU, nvidia-smi absent, or a transient read failure), so admission could
	// not be evaluated — a host condition that may recover, cured by retrying on a
	// GPU-capable box rather than by editing the request, so it joins E_ADMIT_SATURATED at 4.
	"E_ADMIT_VRAM_TOO_LARGE": 2, "E_ADMIT_VRAM_UNAVAILABLE": 4,
	// AIRA-101's two exclusive-admission refusals. AIRA-101 catalogued
	// E_ADMIT_EXCLUSIVE_ACTIVE at 1 as "an ordinary refusal — another benchmark
	// holds the slice, retry later". AIRA-124 moved it to 4, because that reading
	// splits ONE machine condition across two exit statuses. The condition is
	// "an exclusive job holds this slice"; it reaches a caller down two paths:
	// a second `--exclusive` request is refused with E_ADMIT_EXCLUSIVE_ACTIVE,
	// while an ordinary job that waits out its admission budget behind the same
	// holder is refused with E_ADMIT_SATURATED, whose message says literally
	// "the slice is held exclusively by another job for benchmarking; retry when
	// it finishes" (runner/admission_linux.go, rejection.Exclusive == "held").
	// E_ADMIT_SATURATED is 4 by AIRA-107 as host capacity exhaustion, and that is
	// what this is too: temporary capacity exhaustion of the whole slice, cured
	// by waiting rather than by editing the request or the project's durable
	// state. An agent branching on the exit status alone — the thing the buckets
	// exist for — must see one number for one condition, and 4 already means
	// "retry when the box is free". The confine face agrees: the runner wraps
	// this refusal as E_CONFINE_UNAVAILABLE, which is 4, so 1 here was also out
	// of line with the exit the CLI actually produces for the same event.
	//
	// U_ADMIT_EXCLUSIVE_UNESTABLISHED exits 3 with the rest of the U_ vocabulary
	// because it is genuinely UNEVALUATED: the daemon could not read the slice to
	// establish emptiness, which is not the same claim as "the slice is busy" and
	// must never be reported as one. AIRA-124 did not touch it.
	"E_ADMIT_EXCLUSIVE_ACTIVE": 4, "U_ADMIT_EXCLUSIVE_UNESTABLISHED": 3,
	// AIRA-247's fail-fast trip refusal. It is deliberately NOT 4, even though it
	// is an admission refusal like E_ADMIT_SATURATED / E_ADMIT_EXCLUSIVE_ACTIVE,
	// because those two are 4 for a reason that does not hold here: they are
	// temporary capacity exhaustion cured by WAITING — the exclusive job finishes,
	// the contended reserve frees — with no external action. A fail-fast trip is a
	// LATCHED durable state: a sibling --fail-fast task failed, so this slice
	// refuses every further admission until the trip is reset (a new CI gate / a
	// fresh daemon). Waiting does nothing; the box being idle changes nothing. That
	// is exactly the 1 side of the package-comment rule — "not in the state the
	// operation needs; change the state and the same request succeeds" — the same
	// shape as E_LEASE_HELD and E_TRANSITION_INVALID, not the host-capacity shape
	// of the 4s. Raised ONLY by a ci-shim daemon (the box daemon never trips), so
	// it never reaches an interactive operator on the shared slice.
	"E_ADMIT_FAILFAST_TRIPPED": 1,
	// E_REDECLARE_NOT_HOLDER refuses a re-anchor of an admission lease that another
	// process holds. Well formed, refused by the ledger's present state: the shape of
	// E_LEASE_HELD, so 1. Mostly seen in the daemon log; a re-declaring client reads EOF.
	"E_REDECLARE_NOT_HOLDER": 1,
	// Invalid admit arguments (e.g., allow_services=true without exclusive=true,
	// or service=true with exclusive=true) — malformed request, exit 2 with the
	// E_*_ARGUMENT_INVALID family.
	"E_ADMIT_ARGUMENT_INVALID": 2,
	// AIRA-328. A queued job an operator cancelled with `aira confine --kill`, or
	// (AIRA-415) by signalling its supervisor, before it was launched. U_ and 3,
	// mirroring U_RUN_DETACH_CANCELLED and U_CONFINE_DETACH_CANCELLED, the other
	// "deliberately not run" verdicts: the command never executed, so it neither
	// passed nor failed, and 1 would assert a failure that never happened.
	"U_ADMIT_CANCELLED":          3,
	"E_CONFINE_OWNER_UNVERIFIED": 1, "E_CONFINE_NOT_FOUND": 2,
	// AIRA-309. `confine --front` names a job that exists but is not waiting in
	// the admission queue (already admitted, or a sub-reservation that follows
	// its parent): the state is wrong, not the selector, so 1 — the same side of
	// the rule as E_CONFINE_OWNER_UNVERIFIED.
	"E_CONFINE_NOT_QUEUED": 1,
	// AIRA-381. `aira confine-session-tier` would add a mark past the 64 the
	// daemon keeps: a state condition (the table is full), not a bad request, so
	// 1 like E_CONFINE_NOT_QUEUED. Re-setting or removing a mark always passes.
	"E_CONFINE_SESSION_TIERS_FULL": 1,
	// AIRA-328. `confine --kill` names a queued aitest worker claim (a
	// sub-reservation), which follows its suite and is not cancellable on its
	// own: the target is wrong for the state, not malformed, so 1 like
	// E_CONFINE_NOT_QUEUED. The remedy is to kill the owning suite's supervisor.
	"E_CONFINE_KILL_WORKER_CLAIM": 1,
	// AIRA-312. `confine --resize` names a job that is not a running job-level
	// grant (still queued, or a sub-reservation/worker that follows its parent):
	// the state is wrong, not the request, so 1 like E_CONFINE_NOT_QUEUED. A
	// size that is not a reduction, or that is below the job's live memory use,
	// is a request to fix (pick another size), so 2. A floor the daemon could not
	// read is unevaluated, so 3 with the rest of the U_ vocabulary.
	"E_CONFINE_NOT_RUNNING":          1,
	"E_CONFINE_RESIZE_NOT_REDUCTION": 2, "E_CONFINE_RESIZE_BELOW_USAGE": 2,
	"U_CONFINE_RESIZE_USAGE_UNEVALUATED": 3,
	"U_CONFINE_NOT_LAUNCHED":             3, "U_CONFINE_KILL_UNCONFIRMED": 3,
	// AIRA-22's detached confine surface, mirroring the run-detach pair
	// (E_RUN_DETACH_FAILED: 4, U_RUN_DETACH_CANCELLED: 3) so a caller that knows
	// one knows the other. U_CONFINE_OUTCOME_UNKNOWN is the unevaluated verdict
	// `confine --status` reports for a job whose supervisor is gone without
	// having written an outcome; it is never a claim that the job failed.
	"E_CONFINE_DETACH_FAILED": 4, "U_CONFINE_DETACH_CANCELLED": 3,
	"U_CONFINE_OUTCOME_UNKNOWN": 3,
	// AIRA-196. `confine-log`'s "I could not read the capture", exit 3 with the
	// rest of the U_ vocabulary because it is exactly an UNEVALUATED read and
	// never a claim about the job. An empty capture is a successful read (exit 0)
	// and must not be confused with it.
	//
	// `confine-input` deliberately introduces no codes of its own: it speaks
	// run-input's protocol to run-input's server, so it answers in the
	// E_RUN_INPUT_* vocabulary already mapped above.
	"U_CONFINE_LOG_UNAVAILABLE": 3,
	// AIRA (admission-counter rebuild) S18. `confine --dump`'s atomic JSONL
	// write failed (a bad target directory, a full disk, ...) after the
	// daemon round trip already succeeded -- a local I/O condition about the
	// invoking process, not about the request or the daemon, so it joins
	// E_ADMIT_SATURATED/E_CONFINE_DETACH_FAILED at 4 ("retry/fix the
	// environment") rather than 2 ("fix the request").
	"E_CONFINE_DUMP_WRITE":       4,
	"E_INSTALL_ARGUMENT_INVALID": 2, "E_INSTALL_UNAVAILABLE": 4,
	"E_INSTALL_OVERCOMMIT": 1,
	// Bounded git network/auth operations.
	"E_GIT_SSH_UNAVAILABLE": 1, "E_GIT_GH_UNAVAILABLE": 1, "E_GIT_AUTH_FAILED": 1,
	"E_GIT_FALLBACK_BLOCKED": 1, "E_GIT_REMOTE_UNSUPPORTED": 1, "E_GIT_REMOTE_UNRESOLVED": 1,
	"E_GIT_TIMEOUT": 3, "E_GIT_FAILED": 1, "E_GIT_ARG_INVALID": 2,
	// Domain-operation failure codes. These already exited 1 via the default
	// below; registering them here documents them so generated response
	// contracts (e.g. the Skill face) do not present an incomplete vocabulary.
	"E_LEASE_TOKEN": 1, "E_LEASE_HELD": 1, "E_LEASE_EXPIRED": 1, "E_TOKEN_WORKTREE": 1,
	"E_TRANSITION_INVALID": 1,
	"E_RELATION_INVALID":   1, "E_RELATION_EXISTS": 1, "E_CROSS_PROJECT_RELATION": 1,
	"E_RELATION_TARGET_MISSING": 1, "E_RELATION_UNOBSERVABLE": 1,
	"E_WRITE_CONFLICT": 1, "E_PROJECT_MISMATCH": 1,
	"E_ID_UNRESOLVED": 1, "E_DUPLICATE_ID": 1, "E_PREFIX_OWNERSHIP_CONFLICT": 1,
	// AIRA-301. <common>/aira/owner.json names another AIRA state, or cannot be
	// read, so this state may not register in the repository or write its shared
	// audit log. A well-formed request refused by durable state that succeeds
	// once the state changes (the owner marker is moved on purpose), so 1 by the
	// rule in the package comment, beside E_PREFIX_OWNERSHIP_CONFLICT.
	"E_STATE_NOT_OWNER": 1,
	// E_PATH_INTENT_UNRESOLVED is deliberately absent (AIRA-73): it meant "this
	// intent needs explicit materialise/retire resolution", the vocabulary of
	// the deleted outbox.resolution mechanism. Nothing ever produced it, and
	// after the deletion nothing can, so cataloguing it would advertise a
	// vocabulary item to the Skill face that cannot occur.
	"E_PATH_INTENT_BUSY": 1,
	// The explicit-retire vocabulary that closes AIRA-73's other half. Both
	// refusals sit in the same family as E_WRITE_CONFLICT and E_PATH_INTENT_BUSY
	// above — a durable-state refusal, not a usage error — so both exit 1.
	// U_INTENT_UNEVALUATED is the third answer the honesty rule requires: when
	// the on-disk state cannot be read, the intent's disposition is not
	// established, and reporting that as a conflict (a fake fail) or as a
	// successful retire (a fake pass) is exactly what AIRA refuses to do.
	"E_INTENT_NOT_PENDING": 1, "E_INTENT_REPLAYABLE": 1,
	"U_INTENT_UNEVALUATED": 3,
	"E_CLOCK_UNAVAILABLE":  1,
	// AIRA-176's worktree vocabulary.
	//
	// E_WORKTREE_BINDING_INVALID is a malformed declaration — no ticket, or an
	// attested claim with no owner to attest — so it is a usage error, exit 2,
	// beside E_FINDING_INVALID and E_REQUIREMENT_INVALID.
	//
	// E_WORKTREE_AUDIT exits 4 beside E_GIT_SCAN, which it is the same kind of
	// thing as: the repository's own checkouts could not be enumerated, so the
	// audit produced no answer at all. Note the narrow scope — anything the audit
	// CAN scope to one checkout is reported as an unevaluated fact inside a
	// successful report rather than failing the command, so this code means the
	// sweep never started, never that some fact came back unestablished.
	//
	// E_WORKTREE_UNAVAILABLE exits 3, the unevaluated family: the store handed to
	// the verb cannot answer binding queries, so the audit's result is UNKNOWN.
	// Exiting 0 with an empty report would be a fabricated all-clear for a
	// feature whose whole job is to say what would be lost.
	"E_WORKTREE_BINDING_INVALID": 2,
	"E_WORKTREE_AUDIT":           4,
	"E_WORKTREE_UNAVAILABLE":     3,
	"E_TRACE_DANGLING":           1,
	"W_TRACE_UNCOVERED":          0, "W_TRACE_UNVERIFIED": 0,
	"U_TRACE_UNSCANNED": 3, "U_TRACE_EMPTY": 3,
	// AIRA-392: Entry-v1 codec problem codes (section 2.11, W1).
	// E_ENTRY_NAME only travels as a store-check finding (writes always use
	// canonical names), so by the finding-only rule it exits at the FAIL verdict (1).
	// The remaining eight are refused writes caused by supplied text or edits, so 2.
	"E_ENTRY_NAME":       1,
	"E_ENTRY_PREFIX":     2,
	"E_ENTRY_TEXT":       2,
	"E_ENTRY_FRAME":      2,
	"E_ENTRY_LINE":       2,
	"E_ENTRY_KEY":        2,
	"E_ENTRY_VALUE":      2,
	"E_ENTRY_STATUS":     2,
	"E_ENTRY_SUPERSEDED": 2,
	// covers: AIRA-395 — schema-2 (entry-v1) verb guard refusal. The request
	// names a verb or ticket-bearing argument that an entry store does not
	// support (or an entry verb reached through a non-CLI face); no change of
	// state lets the request through as written, so it takes 2 by the rule in
	// the package comment.
	"E_ENTRY_UNSUPPORTED": 2,
	// AIRA-394 (W3): store.dir does not exist in the current worktree.
	// Well-formed request refused by durable state (create/restore the store
	// directory and the identical request succeeds), so 1 by the package rule.
	"E_STORE_MISSING": 1,
	// AIRA-396 (W4) / AIRA-399 (W5): row-returning entry verb cut output at
	// --limit; warning only, leaves exit at 0.
	"W_TRUNCATED": 0,
	// AIRA-401 (W6): entry-v1 write verbs (create, set, mv, note).
	// All four refuse a well-formed request because durable state refuses it now
	// (existing file fails stages 1-2, shallow/incomplete repo makes allocation
	// unsafe, lock timed out, or allocated ID file already exists), so all four
	// take exit 1 by the rule in the package comment.
	"E_ENTRY_INVALID":     1,
	"E_ALLOCATION_UNSAFE": 1,
	"E_LOCK_TIMEOUT":      1,
	"E_ID_EXISTS":         1,
	// AIRA Code & Repo Intelligence (`aira` <-> `aira-intel` bridge).
	// Unreachable, timed-out, or fail-closed intel operations report unevaluated
	// (exit 3), never a silent pass; partial deterministic facts exit 0 as a
	// warning; protocol and argument errors exit 2 alongside their daemon/confine peers.
	"U_INTEL_UNAVAILABLE":   3,
	"U_INTEL_TIMEOUT":       3,
	"U_INTEL_UNEVALUATED":   3,
	"W_INTEL_PARTIAL_FACTS": 0,
	"E_INTEL_PROTOCOL":      2,
	// A doctor check failed: fix what it names and the same command succeeds.
	"E_INTEL_DOCTOR_FAILED": 1,
	// AIRA Global Agent Messageboard (`aira msg` / `aira_msg`, protocol v1).
	// State conflicts exit 1 (change durable state and the same well-formed request
	// succeeds); bad requests, malformed inputs, and invalid targets exit 2; quiet
	// long-poll timeout reports unevaluated at exit 3.
	"E_MSG_IDEMPOTENCY_CONFLICT": 1,
	"E_MSG_TRANSITION_INVALID":   1,
	"E_MSG_RECEIPT_CONFLICT":     1,
	"E_MSG_CLOSED":               1,
	"E_MSG_EXPIRED":              1,
	"E_MSG_REDACTED":             1,
	"E_MSG_CURSOR_REGRESSION":    1,
	"E_MSG_RATE_LIMITED":         1,
	"E_MSG_INVALID":              2,
	"E_MSG_NOT_FOUND":            2,
	"E_MSG_TOO_LARGE":            2,
	"E_MSG_AGENT_REQUIRED":       2,
	"E_MSG_AUDIENCE_REQUIRED":    2,
	"E_MSG_SELF_RECEIPT":         2,
	"E_MSG_NOT_RECIPIENT":        2,
	"E_MSG_REASON_REQUIRED":      2,
	"E_MSG_CURSOR_AHEAD":         2,
	"U_MSG_WAIT_TIMEOUT":         3,
}

// ExitForCode maps a stable code to its documented process exit status. A code
// that is not catalogued falls back to 1, so an unlisted failure still exits
// non-zero rather than being reported as success.
func ExitForCode(code string) int {
	if exit, ok := ExitCodes[code]; ok {
		return exit
	}
	return 1
}
