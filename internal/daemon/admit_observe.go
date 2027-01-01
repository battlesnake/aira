package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"aira/internal/runner"
	"aira/internal/store"
)

// AIRA-413 (WP-30 stage 1). Records, beside every admission decision, what the
// measured-memory rule would have decided, and one memory sample per minute.
//
// It decides nothing. The one call in the evaluator (observeAdmitPassLocked)
// runs after the pass has made every decision, reads the queue, and hands a copy
// to a writer goroutine without ever blocking. Every file and database access is
// on that goroutine. Spec: docs/superpowers/specs/2026-12-24-admission-observe-design.md.

type measuredAdmitMode string

const (
	measuredAdmitOff     measuredAdmitMode = "off"
	measuredAdmitObserve measuredAdmitMode = "observe"
)

// The measured rule's constants, in this one place. Starting values from
// docs/plans/2026-12-24-plan-addendum-resources-board-harnesses.md; the recorded
// inputs let an analyst recompute the verdicts under any others.
const (
	measuredAdmitBand          = int64(8 << 30)
	measuredAdmitFloor         = int64(8 << 30)
	measuredAdmitDefaultPeak   = int64(1 << 30)
	measuredAdmitRecentWindow  = 60 * time.Second
	admitObserveQueuedInterval = 30 * time.Second
	admitObserveSampleInterval = time.Minute
	admitObserveBuffer         = 256
	admitObserveOutsideTop     = 8
)

const (
	measuredFits        = "fits"
	measuredRefuses     = "refuses"
	measuredUnevaluated = "unevaluated"
)

func measuredAdmitModeFromEnv() (measuredAdmitMode, error) {
	mode := measuredAdmitMode(strings.TrimSpace(os.Getenv("AIRA_DAEMON_MEASURED_ADMIT_MODE")))
	switch mode {
	case "":
		return measuredAdmitObserve, nil
	case measuredAdmitOff, measuredAdmitObserve:
		return mode, nil
	default:
		return "", fmt.Errorf("E_CONFIG_INVALID: AIRA_DAEMON_MEASURED_ADMIT_MODE must be off or observe")
	}
}

// admitHistoryKey names a waiting job's peak history, full length (the waiter's
// own signature is truncated for display). Dropped once the grant is observed.
type admitHistoryKey struct {
	repo, signature, commandKey string
}

type admitObserver struct {
	passes chan admitObservedPass
	lost   atomic.Int64
	// lastQueued is when each (waiter, reason) was last recorded as queued.
	// Guarded by queue.mu.
	lastQueued map[admitQueuedKey]time.Time

	readMeminfo func() ([]byte, error)

	// Writer goroutine only.
	predicted map[int64]admitPrediction
	failing   bool
}

type admitQueuedKey struct {
	seq    int64
	reason string
}

type admitPrediction struct {
	grantedAt time.Time
	bytes     *int64
}

// admitObservedPass is what one evaluator pass hands to the writer.
type admitObservedPass struct {
	slicePath string
	at        time.Time
	// recent is the live leases granted inside the window before this pass.
	recent    []int64
	decisions []admitObservedDecision
}

type admitObservedDecision struct {
	// row carries every field the pass itself knows; the writer adds the rest.
	row store.AdmitObservation
	key admitHistoryKey
}

func newAdmitObserver() *admitObserver {
	return &admitObserver{
		passes:      make(chan admitObservedPass, admitObserveBuffer),
		lastQueued:  map[admitQueuedKey]time.Time{},
		readMeminfo: func() ([]byte, error) { return os.ReadFile("/proc/meminfo") },
		predicted:   map[int64]admitPrediction{},
	}
}

// admitHistoryKeyOf is nil when nothing is being recorded, so that mode off
// retains nothing.
func (s *Server) admitHistoryKeyOf(request admitRequest) *admitHistoryKey {
	if s.admitObserver == nil {
		return nil
	}
	return &admitHistoryKey{repo: request.repo, signature: request.signature, commandKey: request.commandKey}
}

func isAitestWorkerLease(w *admitWaiter) bool {
	name, _, _, ok := w.scopeMeta()
	return ok && runner.IsAitestWorkerScopeName(name)
}

func tallyLease(tally *store.LeaseTally, w *admitWaiter) {
	tally.Count++
	tally.BookedBytes = addClamp(tally.BookedBytes, w.ledgerCharge())
	tally.BookedCPU = addClamp(tally.BookedCPU, w.cpu)
}

// observeAdmitPassLocked copies out one finished pass's decisions: its grants, in
// the order they were made, and the head it left queued. The head is the first waiter in
// evaluation order still queued, and it sees the ledger as the pass left it.
// tiers is the table the pass ordered by, nil when unevaluated. queue.mu must be
// held.
func (s *Server) observeAdmitPassLocked(queue *sliceQueue, order []*admitWaiter, tiers map[string]runner.SessionTier, now time.Time) {
	o := s.admitObserver
	if o == nil {
		return
	}
	var granted []*admitWaiter
	var head *admitWaiter
	for _, w := range order {
		if w.state == admitGranted {
			granted = append(granted, w)
		} else if w.state == admitQueued && head == nil {
			head = w
		}
	}
	// The small-job lane grants before the main walk, so evaluation order is not
	// grant order.
	sort.SliceStable(granted, func(i, j int) bool { return granted[i].grantedAt.Before(granted[j].grantedAt) })
	reason := ""
	if head != nil {
		if reason = strings.Join(admitBlockedTokens(head.blocked, head.heldByHead), ","); reason == "" {
			// The pass could not evaluate it: the slice was unreadable.
			reason = measuredUnevaluated
		}
		if !o.queuedDueLocked(admitQueuedKey{head.seq, reason}, now) {
			head = nil
		}
	}
	if head == nil && len(granted) == 0 {
		return
	}

	inPass := make(map[int64]bool, len(granted))
	for _, w := range granted {
		inPass[w.seq] = true
	}
	pass := admitObservedPass{slicePath: queue.path, at: now}
	var workers, all store.LeaseTally
	for _, w := range queue.waiters {
		if w == nil || w.state != admitGranted || !w.accounted || inPass[w.seq] {
			continue
		}
		tallyLease(&all, w)
		if isAitestWorkerLease(w) {
			tallyLease(&workers, w)
		}
		if now.Sub(w.grantedAt) < measuredAdmitRecentWindow {
			pass.recent = append(pass.recent, w.seq)
		}
	}
	add := func(w *admitWaiter, decision, reason string, at time.Time) {
		worker := isAitestWorkerLease(w)
		observed := admitObservedDecision{row: store.AdmitObservation{
			DecidedAt: at, WaiterSeq: w.seq, ScopeID: w.scopeID, IsWorker: worker,
			Decision: decision, Reason: reason, WaitedMS: elapsedMilliseconds(w.enqueued, at),
			BookedBytes: w.ledgerCharge(), CapBytes: w.reserve, BookedCPU: w.cpu,
			Workers: workers, Leases: all,
		}}
		if w.historyKey != nil {
			observed.key = *w.historyKey
		}
		if decision == "granted" && !w.isSubReservation() {
			job := store.GrantedJob{Priority: runner.ConfinePriorityNormal, Pushed: w.pushSeq > 0, Lane: w.viaLane}
			if w.high {
				job.Priority = runner.ConfinePriorityHigh
			}
			if tiers != nil {
				job.Tier = waiterTier(w, tiers).String()
			}
			observed.row.Job = &job
		}
		pass.decisions = append(pass.decisions, observed)
	}
	for _, w := range granted {
		add(w, "granted", "", w.grantedAt)
		w.historyKey = nil
		tallyLease(&all, w)
		if isAitestWorkerLease(w) {
			tallyLease(&workers, w)
		}
	}
	if head != nil {
		add(head, "queued", reason, now)
	}
	select {
	case o.passes <- pass:
	default:
		o.lost.Add(int64(len(pass.decisions)))
	}
}

// queuedDueLocked rate-limits queued records per waiter and reason, and marks
// this one as taken.
func (o *admitObserver) queuedDueLocked(key admitQueuedKey, now time.Time) bool {
	recent := func(at time.Time) bool {
		elapsed := now.Sub(at)
		return elapsed >= 0 && elapsed < admitObserveQueuedInterval
	}
	if at, seen := o.lastQueued[key]; seen && recent(at) {
		return false
	}
	for other, at := range o.lastQueued {
		if !recent(at) {
			delete(o.lastQueued, other)
		}
	}
	o.lastQueued[key] = now
	return true
}

func (s *Server) runAdmitObserver(ctx context.Context) {
	if s.admitObserver == nil {
		<-ctx.Done()
		return
	}
	ticker := time.NewTicker(admitObserveSampleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case pass := <-s.admitObserver.passes:
			s.recordAdmitPass(ctx, pass)
		case <-ticker.C:
			s.recordMemorySample(ctx)
		}
	}
}

// recordAdmitPass measures, predicts, judges and stores one pass.
func (s *Server) recordAdmitPass(ctx context.Context, pass admitObservedPass) {
	o := s.admitObserver
	measuredAt := time.Now()
	sliceAnon, sliceLimit := readObservedSlice(pass.slicePath)
	memAvailable, _, swapUsed := o.readMachineMemory()

	for seq, prediction := range o.predicted {
		if pass.at.Sub(prediction.grantedAt) >= measuredAdmitRecentWindow {
			delete(o.predicted, seq)
		}
	}
	// A recent lease without a known prediction (re-declared after a restart, or
	// lost by this recorder) leaves the sum unevaluated rather than too small.
	recent := new(int64)
	for _, seq := range pass.recent {
		recent = addObserved(recent, o.predicted[seq].bytes)
	}

	rows := make([]store.AdmitObservation, 0, len(pass.decisions))
	for _, decision := range pass.decisions {
		row := decision.row
		row.MeasuredAt = measuredAt
		row.SliceAnonBytes, row.SliceLimitBytes = sliceAnon, sliceLimit
		row.MemAvailableBytes, row.SwapUsedBytes = memAvailable, swapUsed
		row.PredictedBytes, row.PredictedBasis = s.predictAdmitPeak(ctx, decision.key, row.CapBytes)
		row.RecentPredictedBytes = recent
		row.SliceVerdict, row.FreeVerdict = measuredAdmitVerdicts(sliceAnon, sliceLimit, memAvailable, recent, row.PredictedBytes)
		rows = append(rows, row)
		if row.Decision == "granted" {
			o.predicted[row.WaiterSeq] = admitPrediction{grantedAt: row.DecidedAt, bytes: row.PredictedBytes}
			recent = addObserved(recent, row.PredictedBytes)
		}
	}
	writeCtx, cancel := context.WithTimeout(ctx, admitHistoryTimeout)
	defer cancel()
	err := s.db.RecordAdmitObservations(writeCtx, rows)
	if err != nil {
		o.lost.Add(int64(len(rows)))
	}
	o.reportWrite(ctx, err)
}

// measuredAdmitVerdicts is the measured rule: the slice's own memory must stay a
// band below its limit, and the machine must keep a floor of free memory. A
// missing input leaves its condition unevaluated.
func measuredAdmitVerdicts(sliceAnon, sliceLimit, memAvailable, recent, predicted *int64) (slice, free string) {
	slice, free = measuredUnevaluated, measuredUnevaluated
	demand := addObserved(recent, predicted)
	if demand == nil {
		return slice, free
	}
	verdict := func(fits bool) string {
		if fits {
			return measuredFits
		}
		return measuredRefuses
	}
	if sliceAnon != nil && sliceLimit != nil {
		slice = verdict(addClamp(*sliceAnon, *demand) <= *sliceLimit-measuredAdmitBand)
	}
	if memAvailable != nil {
		free = verdict(*memAvailable-*demand >= measuredAdmitFloor)
	}
	return slice, free
}

func addObserved(a, b *int64) *int64 {
	if a == nil || b == nil {
		return nil
	}
	return observed(addClamp(*a, *b), true)
}

func observed(value int64, ok bool) *int64 {
	if !ok {
		return nil
	}
	return &value
}

// predictAdmitPeak is the highest clean anonymous peak in the last 20 runs of the
// same command, else of its command family, else 1 GiB, never above the cap.
func (s *Server) predictAdmitPeak(ctx context.Context, key admitHistoryKey, limit int64) (*int64, string) {
	peak, basis := measuredAdmitDefaultPeak, "default"
	if key.signature != "" {
		readCtx, cancel := context.WithTimeout(ctx, admitHistoryTimeout)
		defer cancel()
		stats, err := s.db.ConfinePeakHistoryForRepo(readCtx, key.repo, key.signature)
		found := "command"
		if err == nil && stats.MaxCleanAnonPeak <= 0 && key.commandKey != "" {
			stats, err = s.db.ConfinePeakHistoryForCommandKey(readCtx, key.repo, key.commandKey)
			found = "family"
		}
		if err != nil {
			return nil, measuredUnevaluated
		}
		if stats.MaxCleanAnonPeak > 0 {
			peak, basis = stats.MaxCleanAnonPeak, found
		}
	}
	return observed(min(peak, limit), true), basis
}

// readObservedSlice reads the slice's non-reclaimable memory, as the slice
// ceiling measures it, and its configured limit.
func readObservedSlice(path string) (anon, limit *int64) {
	current, reclaimable, maximum, ok, _ := readSliceCeilingParts(path)
	return observed(sliceCeilingAnon(current, reclaimable), ok), observed(maximum, ok)
}

func (o *admitObserver) readMachineMemory() (available, total, swapUsed *int64) {
	data, err := o.readMeminfo()
	if err != nil {
		return nil, nil, nil
	}
	availableBytes, ok, _ := parseMemAvailable(data)
	available = observed(availableBytes, ok)
	totalBytes, ok := parseMemTotal(data)
	total = observed(totalBytes, ok)
	return available, total, observed(parseSwapUsed(data))
}

func parseSwapUsed(data []byte) (int64, bool) {
	kb := map[string]int64{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[2] != "kB" {
			continue
		}
		if value, err := strconv.ParseInt(fields[1], 10, 64); err == nil && value >= 0 && value <= math.MaxInt64/1024 {
			kb[fields[0]] = value
		}
	}
	total, haveTotal := kb["SwapTotal:"]
	free, haveFree := kb["SwapFree:"]
	if !haveTotal || !haveFree || free > total {
		return 0, false
	}
	return (total - free) * 1024, true
}

func (s *Server) recordMemorySample(ctx context.Context) {
	o := s.admitObserver
	sample := store.MemorySample{At: time.Now(), CPUTotal: s.cpuCeiling(), LostObservations: o.lost.Load()}
	sample.MemAvailableBytes, sample.MemTotalBytes, sample.SwapUsedBytes = o.readMachineMemory()
	if path, ok, _ := s.sliceResolver()(runner.DefaultConfineSlice); ok {
		var limit *int64
		sample.SliceAnonBytes, limit = readObservedSlice(path)
		s.sampleListFigures(&sample, path, limit)
		if data, err := os.ReadFile(filepath.Join(path, "memory.stat")); err == nil {
			file, _, ok := parseSliceMemoryStat(data)
			sample.SliceFileBytes = observed(file, ok)
		}
		if outside, ok := readOutsideAnon(path); ok {
			encoded, _ := json.Marshal(outside)
			sample.OutsideAnonJSON = string(encoded)
		}
	}
	s.admitRegistryMu.Lock()
	queue := s.admitQueue
	s.admitRegistryMu.Unlock()
	if queue != nil {
		queue.mu.Lock()
		// BookedCPU is every granted slot, the lane's overbooked ones included (AIRA-438):
		// at or above CPUTotal it does not mean the ordinary slots are full. The journal's
		// `small-lane grant ... overbook=1` lines name the overbooked leases.
		sample.Leases = store.LeaseTally{Count: int64(queue.outstandingJobs), BookedBytes: queue.outstanding, BookedCPU: queue.cpuOutstanding}
		sample.Queued = int64(queuedCountLocked(queue))
		sample.VRAMReservedBytes = observed(queue.vramOutstanding, !s.shimMode())
		queue.mu.Unlock()
	}
	writeCtx, cancel := context.WithTimeout(ctx, admitHistoryTimeout)
	defer cancel()
	o.reportWrite(ctx, s.db.RecordMemorySample(writeCtx, sample))
}

// sampleListFigures adds what the list reply shows of the slice's cap, CPU and
// free VRAM (AIRA-442), each nil when it could not be read. A ci-shim daemon has
// no machine frame, there or here.
func (s *Server) sampleListFigures(sample *store.MemorySample, path string, limit *int64) {
	if s.shimMode() {
		return
	}
	if limit != nil {
		sample.SliceCapBytes = observed(sliceCeilingEffectiveMaximum(s.sliceCeilingSnapshotFor(path), *limit), true)
	}
	cpu := s.cpuFrameReader()(path)
	sample.SliceCPUUsageUsec = observed(cpu.SliceUsageUsec, cpu.SliceKnown)
	if cpu.PressureKnown {
		sample.CPUPressure = &cpu.PressureSomeAvg10
	}
	var gpu runner.ConfineSliceReserve
	s.fillVRAMFrame(&gpu, 0)
	sample.VRAMFreeBytes = observed(gpu.VRAMFreeBytes, gpu.VRAMState == runner.VRAMStateSet)
}

// reportWrite logs the first failure of a run of failures.
func (o *admitObserver) reportWrite(ctx context.Context, err error) {
	if err != nil && !o.failing && ctx.Err() == nil {
		log.Printf("aira daemon: admission record not written (admission is unaffected): %v", err)
	}
	o.failing = err != nil
}

// readOutsideAnon measures the slice's sibling cgroups under the user manager:
// the largest admitObserveOutsideTop by name, and the rest summed as "other". A
// sibling slice is replaced by its children, because app.slice alone holds nearly
// everything outside. One that vanishes mid-read holds nothing; any other failure
// leaves the whole reading unevaluated.
func readOutsideAnon(slicePath string) (map[string]int64, bool) {
	manager := filepath.Dir(slicePath)
	siblings, err := childCgroups(manager)
	if err != nil {
		return nil, false
	}
	var names []string
	for _, name := range siblings {
		if name == filepath.Base(slicePath) {
			continue
		}
		if !strings.HasSuffix(name, ".slice") {
			names = append(names, name)
			continue
		}
		children, err := childCgroups(filepath.Join(manager, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, false
		}
		for _, child := range children {
			names = append(names, name+"/"+child)
		}
	}
	type usage struct {
		name  string
		bytes int64
	}
	var usages []usage
	for _, name := range names {
		dir := filepath.Join(manager, name)
		bytes, ok := readScopeMemoryAnon(dir)
		if !ok {
			if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, false
		}
		usages = append(usages, usage{name, bytes})
	}
	sort.Slice(usages, func(i, j int) bool {
		if usages[i].bytes != usages[j].bytes {
			return usages[i].bytes > usages[j].bytes
		}
		return usages[i].name < usages[j].name
	})
	outside := map[string]int64{"other": 0}
	for i, u := range usages {
		if i >= admitObserveOutsideTop {
			u.name = "other"
		}
		outside[u.name] = addClamp(outside[u.name], u.bytes)
	}
	return outside, true
}

func childCgroups(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}
