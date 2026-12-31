package daemon

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/runner"
	"aira/internal/store"
)

// confineReservationRows turns the snapshot's copied-out reservation values into
// the wire rows, LONGEST-HELD FIRST and capped.
//
// The ordering is the whole point (AIRA-108): the row an operator needs is the
// oldest hold, so a cap that dropped it would defeat the field. Ties break on
// the larger reserve, then on signature, so the order is total and the output is
// deterministic — a list that reshuffles between two runs of `confine --list`
// reads as churn that is not happening.
//
// The signature is NOT escaped here. It travels the wire as the client sent it,
// because a JSON consumer wants the real value; escaping is the RENDERER's job,
// at the one boundary that actually reaches a terminal.
func confineReservationRows(rows []admitReservationRow) []runner.ConfineReservationHold {
	if len(rows) == 0 {
		return nil
	}
	sorted := make([]admitReservationRow, len(rows))
	copy(sorted, rows)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].heldMS != sorted[j].heldMS {
			return sorted[i].heldMS > sorted[j].heldMS
		}
		if sorted[i].reserve != sorted[j].reserve {
			return sorted[i].reserve > sorted[j].reserve
		}
		return sorted[i].signature < sorted[j].signature
	})
	if len(sorted) > runner.ConfineReservationRowLimit {
		sorted = sorted[:runner.ConfineReservationRowLimit]
	}
	out := make([]runner.ConfineReservationHold, 0, len(sorted))
	for _, row := range sorted {
		out = append(out, runner.ConfineReservationHold{
			// Every row emitted here is a granted, accounted, scope-less waiter —
			// admitSliceSnapshotFor's own guard — so the state is a fact about the
			// waiter it was copied from, not a default.
			State: runner.ConfineReservationStateHolding,
			// A reservation may legitimately carry no signature (`signature` is
			// optional on the admit wire). Left empty and rendered as an explicit
			// "(unnamed)", never invented.
			Signature: row.signature, Reserve: row.reserve, HeldMS: row.heldMS,
		})
	}
	return out
}

func (s *Server) activeConfines(path string) []runner.ConfineRegistryEntry {
	s.admitRegistryMu.Lock()
	queue := s.admitQueueEntryLocked(path)
	if queue == nil {
		s.admitRegistryMu.Unlock()
		return []runner.ConfineRegistryEntry{}
	}
	queue.mu.Lock()
	result := make([]runner.ConfineRegistryEntry, 0, len(queue.waiters))
	for _, waiter := range queue.waiters {
		if waiter != nil && waiter.state == admitGranted && waiter.scopeID != "" {
			result = append(result, runner.ConfineRegistryEntry{ScopeID: waiter.scopeID})
		}
	}
	queue.mu.Unlock()
	s.admitRegistryMu.Unlock()
	return result
}

// hasLiveLease reports whether scopeID has a granted lease on path's queue
// without allocating a registry slice (used per-directory by the orphan reaper).
func (s *Server) hasLiveLease(path, scopeID string) bool {
	if scopeID == "" {
		return false
	}
	s.admitRegistryMu.Lock()
	queue := s.admitQueueEntryLocked(path)
	if queue == nil {
		s.admitRegistryMu.Unlock()
		return false
	}
	queue.mu.Lock()
	found := false
	for _, waiter := range queue.waiters {
		if waiter != nil && waiter.state == admitGranted && waiter.scopeID == scopeID {
			found = true
			break
		}
	}
	queue.mu.Unlock()
	s.admitRegistryMu.Unlock()
	return found
}

func (s *Server) releaseActiveConfine(path, scopeID string) {
	s.admitRegistryMu.Lock()
	queue := s.admitQueueEntryLocked(path)
	if queue == nil {
		s.admitRegistryMu.Unlock()
		return
	}
	queue.mu.Lock()
	var waiter *admitWaiter
	for _, candidate := range queue.waiters {
		if candidate != nil && candidate.state == admitGranted && candidate.scopeID == scopeID {
			waiter = candidate
			break
		}
	}
	queue.mu.Unlock()
	s.admitRegistryMu.Unlock()
	if waiter != nil {
		s.releaseAdmitWaiter(queue, waiter)
	}
}

func (s *Server) resolveConfineManagementPath(slice string) (string, error) {
	slice = strings.TrimSpace(slice)
	// AIRA-121 gate condition C2. In shim mode BOTH branches below are wrong:
	// ResolveConfineManagementSlice resolves the REAL aira.slice cgroup (it does
	// not go through the admitResolveSlice seam at all), so `--list` would key its
	// registry lookup and its reserve summary on a queue nothing writes to. The
	// sentinel is the one queue there is.
	if s.shimMode() {
		return runner.ShimConfineSlice, nil
	}
	if slice == "" {
		_, path, err := runner.ResolveConfineManagementSlice("")
		return path, err
	}
	resolve := s.sliceResolver()
	path, ok, reason := resolve(slice)
	if !ok {
		if reason == "" {
			reason = "slice-not-found"
		}
		return "", fmt.Errorf("E_CONFINE_UNAVAILABLE: slice %s: %s", slice, reason)
	}
	return path, nil
}

// queuedConfineRows turns the snapshot's queued waiters into listing rows.
//
// A scope id already present in live is dropped: the scan and the snapshot are two
// instants, and a job granted between them must not be drawn both as running and
// as waiting. Shim mode builds the rows with no live reads, exactly as it builds
// its Scopes rows (ShimConfineList).
func (s *Server) queuedConfineRows(ctx context.Context, entries []runner.ConfineQueuedEntry, live []runner.ConfineRecord) []runner.ConfineRecord {
	if len(entries) == 0 {
		return nil
	}
	liveIDs := make(map[string]struct{}, len(live))
	for _, record := range live {
		liveIDs[record.ScopeID] = struct{}{}
	}
	waiting := make([]runner.ConfineQueuedEntry, 0, len(entries))
	for _, entry := range entries {
		if _, running := liveIDs[entry.ScopeID]; !running {
			waiting = append(waiting, entry)
		}
	}
	if s.shimMode() {
		return runner.ShimQueuedConfines(waiting)
	}
	return runner.ListQueuedConfines(ctx, waiting)
}

func (s *Server) confineManagement(ctx context.Context, request core.Request) core.Response {
	callerOwner := stringArg(request.Args, "owner")
	if err := runner.ValidateConfineOwner(callerOwner); err != nil {
		return confineManagementError(fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: owner: %w", err))
	}
	// AIRA-381. Machine-wide, so before slice resolution: the setter refuses a
	// slice key rather than resolving one it would ignore.
	if core.CanonicalVerb(request.Verb) == "confine-session-tier" {
		result, setErr := s.setSessionTier(ctx, callerOwner, request.Args)
		if setErr != nil {
			return confineManagementError(setErr)
		}
		return core.Response{OK: true, Code: "OK", Data: result}
	}
	path, err := s.resolveConfineManagementPath(stringArg(request.Args, "slice"))
	if err != nil {
		return confineManagementError(err)
	}
	registry := s.activeConfines(path)
	switch core.CanonicalVerb(request.Verb) {
	case "confine-list":
		// AIRA-121 gate condition C2. Shim mode renders its rows from the daemon's
		// own granted-waiter registry and NEVER calls ListConfines: that function
		// os.ReadDir's the slice cgroup directory, so against the sentinel every
		// `--list` would answer UNEVALUATED / E_CONFINE_UNAVAILABLE -- an operator
		// surface that never works at all.
		//
		// AIRA-381. The session tiers are loaded ONCE, here, and the same table
		// orders the snapshot below and fills SessionTiers on every
		// ConfineListResult this case returns, the UNEVALUATED one included: from
		// the Server's table, never the queue, so a mark with no job is listed.
		published := s.tiers.Load()
		var result runner.ConfineListResult
		if s.shimMode() {
			result = runner.ShimConfineList(registry)
		} else {
			listed, listErr := runner.ListConfines(ctx, path, registry)
			if listErr != nil {
				return confineManagementError(listErr)
			}
			result = listed
		}
		result.SessionTiers = sessionTierRows(published)
		if result.Verdict == "unevaluated" {
			return core.Response{OK: true, Code: "UNEVALUATED", Data: result, Exit: 3}
		}
		// ONE locked snapshot for the WHOLE reply: the per-scope reserves stamped
		// onto the rows below and the slice totals built from it further down are
		// the same reading, so a reader can reconcile the rows against the total
		// (they sum to ScopeBytes) instead of comparing two instants.
		//
		// AIRA-24: a caller that is ITSELF queued names its own scope id and gets
		// its position out of this same pass. `aira confine --list` never passes one
		// (buildRequest does not accept the option), so that is the blocked
		// launcher's own progress-line probe and nothing else.
		//
		// Taken OUTSIDE the memory-read gate below, unlike the summary it also
		// feeds: an unreadable slice memory.current says nothing about which job
		// holds what, and withholding the attribution with it would blank
		// `aira top`'s bar on a failed cgroup read the ledger was unaffected by.
		snapshot := s.admitSliceSnapshotFor(path, stringArg(request.Args, "scope_id"), tierTable(published))
		// AIRA-191/AIRA-192. The per-scope reserve, merged by scope id onto the
		// records the cgroupfs scan produced. This is the ONLY place a listing's
		// ReserveBytes is established, and a scope the ledger holds no charge for
		// is left unevaluated here rather than falling back to its memory.max —
		// which for a --delegate-ram scope is a containment ceiling many times its
		// real reserve, and is exactly the number AIRA-192 was raised for.
		runner.ApplyConfineScopeReserves(result.Scopes, snapshot.scopeReserves)
		// AIRA-324. The pin beside a booking below it, from the same snapshot.
		runner.ApplyConfineScopePins(result.Scopes, snapshot.scopePins)
		// AIRA-350. The small-lease mark, from the same snapshot (lane on only).
		runner.ApplyConfineScopeSmall(result.Scopes, snapshot.scopeSmall)
		runner.ApplyConfineScopeCPUOverbooked(result.Scopes, snapshot.scopeCPUOverbooked)
		// AIRA-269. The VRAM twin, from the SAME locked snapshot: each granted
		// scope's declared --vram (0 = "not a GPU job") onto its row, a scope the
		// ledger holds no record for left unevaluated.
		runner.ApplyConfineScopeVRAM(result.Scopes, snapshot.scopeVRAM)
		runner.ApplyConfineScopeCPU(result.Scopes, snapshot.scopeCPU)
		// Stamp service class and AIRA-356 auto-resize state from the same snapshot.
		runner.ApplyConfineScopeService(result.Scopes, snapshot.scopeService)
		runner.ApplyConfineScopeAutoResized(result.Scopes, snapshot.scopeAutoResized)
		runner.ApplyConfineScopeRuns(result.Scopes, snapshot.scopeRuns)
		// AIRA-308. The queued jobs as rows, from the same snapshot. A caller that
		// names its own scope id is the blocked launcher's position probe, which
		// reads SliceReserve and nothing else, so it is not made to pay for a
		// /proc read per queued job on every diagnostic tick (the cost
		// confine_queue_position_linux.go sized without them).
		if stringArg(request.Args, "scope_id") == "" {
			result.Queued = s.queuedConfineRows(ctx, snapshot.queuedEntries, result.Scopes)
			result.QueuedByOwner = snapshot.queuedByOwner
			s.repoNames.apply(result.Scopes)
			s.repoNames.apply(result.Queued)
		}
		readMemory := s.memoryReader()
		sliceCurrent, maximum, sliceReclaimable, ok, _ := readMemory(path)
		if ok {
			// AIRA-103. A CAPACITY question -- "what would one more job face" --
			// so it takes the pressure-throttled maximum, exactly like the
			// evaluator's own check. Reporting the static value here would tell an
			// operator a job fits when the daemon will not admit it.
			//
			// ONE ceiling snapshot for the whole reply. Taking the effective
			// maximum and the ceiling state in two separate locked reads let a
			// publication land between them, so CeilingBytes could describe the
			// old ceiling while the mode/state/MemAvailable beside it described
			// the new one -- the same self-inconsistency admitSliceSnapshot exists
			// to prevent.
			ceiling := s.sliceCeilingSnapshotFor(path)
			ceilingMaximum := sliceCeilingEffectiveMaximum(ceiling, maximum)
			// The granted totals and the queued/freeze state come from the SAME
			// snapshot taken above, so the summary cannot contradict itself, nor
			// the per-scope rows it was also stamped onto.
			outstanding := snapshot.outstanding
			queued, freezePhase := snapshot.queued, snapshot.phase
			result.SliceReserve = &runner.ConfineSliceReserve{
				GrantedBytes: outstanding,
				// AIRA-220. present is false when the daemon holds no live admission
				// queue for the slice, i.e. no admission ledger: a fresh/restarted
				// daemon before its first admission, OR any slice with nothing
				// connection-held right now (admitQueueForLocked reads a drained
				// queue as absent). The granted total, job count and
				// population split below are then fabricated zeros and must be
				// reported unevaluated, not as a confident empty slice.
				//
				// S13 (design §4). ALSO unevaluated while the restart new-admission freeze
				// is active: the granted total is not yet trustworthy (survivors may still
				// re-declare to re-anchor their leases), so reporting a confident figure
				// would be the same fabrication AIRA-220 forbids. DERIVED from the freeze
				// (NOT hardcoded true): S12 deleted the cgroup-scan adoption and S13 the
				// dump/unanchored layer, and the bit stays correct because snapshot.present
				// ("a queue exists") survived both.
				GrantedEstablished: snapshot.present && !snapshot.restartFrozen,
				// Ceiling is what one MORE job would face; COW worker sub-reservations
				// are exempt from the per-supervisor headroom multiplier.
				CeilingBytes: subtractFloor(ceilingMaximum, s.admitSliceHeadroom(addJobCountClamp(snapshot.supervisorJobs, 1))),
				CeilingWouldBeBytes: sliceCeilingWouldBeBytes(ceiling, ceilingMaximum,
					s.admitSliceHeadroom(addJobCountClamp(snapshot.supervisorJobs, 1))),
				Jobs:        snapshot.outstandingJobs,
				Queued:      queued,
				FreezePhase: freezePhase,
				// Zero unless the caller named a scope id that is queued right
				// now: absence of a position, never "position zero".
				QueuePosition:    snapshot.queuePosition,
				QueuedAheadBytes: snapshot.queuedAheadBytes,
				// AIRA-186: the same matched waiter's own resolved reserve, so a
				// blocked launcher can weigh what IT is asking for against the
				// ceiling beside it. Absent for every caller that named no queued
				// scope id, `aira confine --list` included.
				ResolvedReserveBytes: snapshot.queuedReserveBytes,
				// AIRA-350. The lane's figures and the probe's own diagnoses, from
				// the same snapshot; all zero (omitted) while the lane is off.
				LaneCapacityBytes:          snapshot.laneCapacity,
				LaneEffectiveCapacityBytes: snapshot.laneEffectiveCapacity,
				LaneJobMaxBytes:            snapshot.laneJobMax,
				LaneUsedBytes:              snapshot.laneUsed,
				LaneJobs:                   snapshot.laneJobs,
				LaneWait:                   snapshot.queuedLaneWait,
				HeldByHead:                 snapshot.queuedHeldByHead,
				// AIRA-370. The probe's own waiter's wait diagnosis, and the CPU
				// SLOT ledger it may name, from the same snapshot. The ceiling is
				// the evaluator's own cpuCeiling(), so the figures the wait line
				// prints are the ones the fit was judged against.
				BlockedBy:            snapshot.queuedBlockedBy,
				CPUOutstandingCores:  snapshot.cpuOutstanding,
				CPUOverbookedCores:   snapshot.cpuOverbooked,
				LaneCPUOverbookLimit: s.laneCPUOverbookLimit(),
				CPUCeilingCores:      s.cpuCeiling(),
				// AIRA-68: the same snapshot's population split, so the summary can
				// never again be read against the Scopes table above it as though
				// they counted the same thing.
				ScopeJobs:        snapshot.scopeJobs,
				ScopeBytes:       snapshot.scopeBytes,
				ReservationJobs:  snapshot.reservationJobs,
				ReservationBytes: snapshot.reservationBytes,
				// AIRA-108. The same population, NAMED rather than only counted.
				// Sorted and capped OUTSIDE the queue lock — the snapshot already
				// copied the values out under it.
				Reservations:  confineReservationRows(snapshot.reservations),
				ResidualJobs:  snapshot.residualJobs(),
				ResidualBytes: snapshot.residualBytes(),
				// AIRA-103. Absent (all zero/empty) when the subsystem is off, so
				// the renderer prints nothing rather than a fabricated state.
				CeilingMode:        string(ceiling.Mode),
				CeilingState:       ceiling.State,
				CeilingBasis:       ceiling.Basis,
				CeilingReason:      ceiling.Reason,
				CeilingHeld:        ceiling.Held,
				CeilingStaticBytes: ceiling.StaticMax,
				MemAvailableBytes:  ceiling.MemAvailable,
				OutsideConsumers:   outsideConsumersForWire(ceiling, s.shimMode()),
			}
			// AIRA-127. The system-and-slice frame `aira top` draws its RAM bar
			// in, from the SAME reading whose `ok` gates this whole struct plus
			// one memory.high read and the same /proc/meminfo pair the ceiling
			// subsystem samples. Nothing here feeds an admission decision.
			//
			// Withheld ENTIRELY in shim mode: the host's /proc/meminfo is not
			// namespaced to the container (readShimMemory documents the same
			// trap), so publishing host MemTotal beside an advisory container
			// budget would present a frame nobody measured. Its absence is what
			// makes the renderer say "unevaluated" instead of drawing a bar.
			if !s.shimMode() {
				sliceHigh, sliceHighState := s.memoryHighReader()(path)
				memTotal, memTotalOK := s.memTotalReader()()
				memAvailable, memAvailableOK, _ := s.memAvailableReader()()
				result.SliceReserve.SliceCurrentBytes = sliceCurrent
				result.SliceReserve.SliceReclaimableBytes = sliceReclaimable
				result.SliceReserve.SliceMaxBytes = maximum
				result.SliceReserve.SliceHighBytes = sliceHigh
				result.SliceReserve.SliceHighState = sliceHighState
				result.SliceReserve.CeilingEffectiveBytes = sliceCeilingReportedEffective(ceiling, ceilingMaximum)
				// Each meminfo figure is published only if IT was established:
				// a failed MemAvailable read must not also erase a MemTotal the
				// same pass did establish, and a zero here is an absence the
				// renderer refuses to draw rather than a machine with no RAM.
				if memTotalOK {
					result.SliceReserve.SystemMemTotalBytes = memTotal
				}
				if memAvailableOK {
					result.SliceReserve.SystemMemAvailableBytes = memAvailable
				}
				// AIRA-137. The CPU frame, on exactly the same terms as the RAM
				// frame above: two live cgroup readings and a clock, published only
				// where each side was established, feeding no admission decision,
				// and withheld whole in shim mode by the same `if` that withholds
				// the RAM frame.
				//
				// Core count comes from runtime.NumCPU(): PHYSICAL cores, the
				// bar's real capacity. It is deliberately NOT the admission
				// ledger's CPU ceiling (R×NumCPU slots, AIRA-283), which shares the
				// core count but multiplies it by the install-time ratio R; the
				// bar must not be scaled by R.
				cpu := s.cpuFrameReader()(path)
				result.SliceReserve.SystemCPUUsageUsec = cpu.SystemUsageUsec
				result.SliceReserve.SystemCPUKnown = cpu.SystemKnown
				result.SliceReserve.SliceCPUUsageUsec = cpu.SliceUsageUsec
				result.SliceReserve.SliceCPUKnown = cpu.SliceKnown
				result.SliceReserve.CPUSampleUnixNano = cpu.SampleUnixNano
				result.SliceReserve.CPUCores = s.cpuCoreCounter()()
				// AIRA-370. The machine's CPU load (PSI), context beside the slot
				// ledger, published only when it was read.
				if cpu.PressureKnown {
					pressure := cpu.PressureSomeAvg10
					result.SliceReserve.CPUPressureSomeAvg10 = &pressure
				}
				// AIRA-269. The VRAM frame — same terms as RAM/CPU: a LOCK-FREE read
				// of the sampler's atomic snapshot (NEVER a fork here; nvidia-smi on
				// every `aira top` tick is exactly what the off-lock sampler exists to
				// avoid), the ledger total + job count from the same locked snapshot,
				// feeding no admission decision, withheld whole in shim mode by this
				// same `if`.
				s.fillVRAMFrame(result.SliceReserve, snapshot.vramOutstanding)
			}
			// AIRA-121. The advisory wording travels on the SAME line as the
			// numbers it qualifies. Without it a shim reserve summary is
			// byte-identical to a real slice's and presents an advisory budget as
			// an enforced ceiling.
			if s.shimMode() {
				result.SliceReserve.Containment = string(runner.ConfineContainmentAdvisory)
				result.SliceReserve.BudgetSource = s.shimBudget.Source
			}
			// AIRA-101, from the SAME snapshot, so the exclusive holder and the
			// counts above can never describe different instants. Left nil when
			// nothing is exclusive: a positive "none", never an unevaluated reading.
			if snapshot.exclusiveState != "" {
				result.SliceReserve.Exclusive = &runner.ConfineExclusiveState{
					State:       snapshot.exclusiveState,
					Name:        snapshot.exclusiveName,
					Owner:       snapshot.exclusiveOwner,
					ScopeID:     snapshot.exclusiveScopeID,
					WaitingJobs: snapshot.exclusiveWaiting,
					// AIRA-119, from that same pass: the age belongs to the identity
					// beside it, never to a later reading of a state that may have
					// changed hands in between.
					SinceMS: snapshot.exclusiveSinceMS,
					// AIRA-185, from that same pass and the same waiter, so the label
					// and the hold it explains can never describe different instants.
					// Empty when the holder supplied none — every `aira confine
					// --exclusive` does — which every renderer omits rather than
					// filling in.
					Reason: snapshot.exclusiveReason,
				}
			}
		}
		return core.Response{OK: true, Code: "OK", Data: result}
	case "confine-kill":
		selector := stringArg(request.Args, "selector")
		steal, _ := request.Args["steal"].(bool)
		// AIRA-328. A QUEUED job first: it has no cgroup scope for the kill below
		// to find, so before this every `--kill` of a job `--list` showed as queued
		// answered E_CONFINE_NOT_FOUND. Queue state, so it runs before the shim
		// branch and works the same in ci-shim mode (the shim queue is keyed on the
		// sentinel path resolved above). Not handled = no queued match: the
		// running-job kill below runs unchanged, including for a job granted
		// between the operator's `--list` and this kill. Ambiguity counts the
		// daemon's granted waiters only; nothing is read from disk.
		if cancelled, handled, cancelErr := s.cancelQueuedConfine(path, selector, callerOwner, steal); handled {
			if cancelErr != nil {
				return confineManagementError(cancelErr)
			}
			logConfineKill(callerOwner, steal, cancelled, path, true)
			return core.Response{OK: true, Code: "OK", Data: cancelled}
		}
		if s.shimMode() {
			// Never a fabricated "killed". cgroup.kill is the only mechanism that
			// reaches a job's whole subtree atomically, and shim mode has no cgroup
			// at all, so the honest answer is a refusal that names the supervisor PID
			// to signal -- that supervisor forwards to the job's process GROUP.
			_, killErr := runner.ShimConfineKill(selector, callerOwner, steal, registry)
			return confineManagementError(killErr)
		}
		result, killErr := runner.KillConfine(ctx, path, selector, callerOwner, steal, registry)
		if killErr != nil {
			// AIRA-328. A job the daemon holds as granted whose scope does not exist
			// yet (its launcher has not created it; or it was granted after the
			// registry snapshot, the queued cancel falling through) finds nothing to
			// kill: say "no running scope; retry", never "no such job".
			if store.ErrorCode(killErr) == runner.CodeConfineNotFound {
				if scopeID := s.grantedConfineMatch(path, selector); scopeID != "" {
					return confineManagementError(fmt.Errorf("%s: selector %q names %s, which is admitted but has no running scope to kill; retry", runner.CodeConfineNotLaunched, selector, scopeID))
				}
			}
			// AIRA-339: cgroup.kill was written (SIGKILL delivered) but emptiness
			// was not confirmed in time. That kill happened, so it gets an audit
			// line, marked confirmed=false; the reply and the retained reservation
			// are unchanged.
			if errors.Is(killErr, runner.ErrConfineKillDelivered) {
				logConfineKill(callerOwner, steal, result, path, false)
			}
			return confineManagementError(killErr)
		}
		// AIRA-70 finding #2: a cross-session `aira confine --kill` used to kill
		// a job with no record anywhere of who did it -- this file had no log
		// call at all. Here the kill is confirmed. A refused (owner unverified),
		// not-launched, or failed-cgroup.kill-write kill killed nothing and leaves
		// no line; the one unconfirmed kill that DID deliver SIGKILL is logged
		// above with confirmed=false.
		logConfineKill(callerOwner, steal, result, path, true)
		// This is the daemon kill-drop release. The admit connection's later
		// close reaches the same state-guarded releaseAdmitWaiter path.
		s.releaseActiveConfine(path, result.ScopeID)
		return core.Response{OK: true, Code: "OK", Data: result}
	case "confine-front":
		// AIRA-309. Pure queue state, so it works the same in ci-shim mode: the
		// shim's queue is the one keyed on the sentinel path resolved above.
		selector := stringArg(request.Args, "selector")
		steal, _ := request.Args["steal"].(bool)
		result, frontErr := s.pushQueuedConfine(path, selector, callerOwner, steal)
		if frontErr != nil {
			return confineManagementError(frontErr)
		}
		logConfineFront(callerOwner, steal, result, path)
		return core.Response{OK: true, Code: "OK", Data: result}
	case "confine-resize":
		// AIRA-312. Ledger-only: lowers one running job's reserve and re-derives
		// the ledger; the job's memory.max is never written. ci-shim mode reaches
		// the same handler and is refused at the floor read (no per-job cgroup).
		selector := stringArg(request.Args, "selector")
		steal, _ := request.Args["steal"].(bool)
		result, usage, resizeErr := s.resizeRunningConfine(path, selector, stringArg(request.Args, "memory_reserve"), callerOwner, steal)
		if resizeErr != nil {
			return confineManagementError(resizeErr)
		}
		logConfineResize(callerOwner, steal, result, usage, path)
		return core.Response{OK: true, Code: "OK", Data: result}
	default:
		return confineManagementError(errors.New("E_UNKNOWN_VERB: unknown confine management verb"))
	}
}

func outsideConsumersForWire(ceiling sliceCeilingSnapshot, shim bool) []runner.ConfineOutsideConsumer {
	if shim || ceiling.State != sliceCeilingThrottled || ceiling.Basis != sliceCeilingBasisPressure || len(ceiling.OutsideConsumers) == 0 {
		return nil
	}
	out := make([]runner.ConfineOutsideConsumer, len(ceiling.OutsideConsumers))
	copy(out, ceiling.OutsideConsumers)
	return out
}

func stringArg(args map[string]any, name string) string {
	value, _ := args[name].(string)
	return strings.TrimSpace(value)
}

func confineManagementError(err error) core.Response {
	code := store.ErrorCode(err)
	return core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}
}
