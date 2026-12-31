package main

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"aira/internal/runner"

	"github.com/rivo/tview"
)

const (
	topSlotFree           = ""
	topScopelessSlot      = -1
	topReserveSet         = "set"
	topReserveUnevaluated = "unevaluated"
	topMarkerSoft         = "soft"
	topMarkerHard         = "hard"
	topMarkerCeiling      = "ceiling"
	topCPUMicroCores      = 1_000_000
	topCPUMinSampleNanos  = int64(250 * time.Millisecond)
	topCPUMaxSampleNanos  = int64(30 * time.Second)
	topCellMaxRunes       = 512
	topKillCommandHead    = 60
)

// assignTopSlots preserves live slot indices, frees exited slots as holes,
// assigns new live scopes to the lowest free slot, and trims trailing empties.
func assignTopSlots(previous, live []string) []string {
	next := slices.Clone(previous)
	held := make(map[string]bool, len(next))
	for i, occupant := range next {
		if occupant == topSlotFree {
			continue
		}
		if slices.Contains(live, occupant) {
			held[occupant] = true
		} else {
			next[i] = topSlotFree
		}
	}
	for _, id := range live {
		if id == topSlotFree || held[id] {
			continue
		}
		held[id] = true
		if free := slices.Index(next, topSlotFree); free >= 0 {
			next[free] = id
		} else {
			next = append(next, id)
		}
	}
	for len(next) > 0 && next[len(next)-1] == topSlotFree {
		next = next[:len(next)-1]
	}
	return next
}

type topReserve struct {
	Bytes int64
	State string
}

// topReserveFor reads a scope's admission-ledger reserve (never falls back to Cap).
//
// covers: AIRA-192
func topReserveFor(record runner.ConfineRecord) topReserve {
	if record.ReserveBytes == nil || *record.ReserveBytes < 0 {
		return topReserve{State: topReserveUnevaluated}
	}
	return topReserve{Bytes: *record.ReserveBytes, State: topReserveSet}
}

func topReservationCell(record runner.ConfineRecord, reserve topReserve) string {
	cell := reserve.String()
	if reserve.State == topReserveSet && record.PinBytes != nil && *record.PinBytes > reserve.Bytes {
		cell += " (pin " + runner.FormatConfineMegabytes(*record.PinBytes) + ")"
	}
	if record.Small {
		cell += " lane"
	}
	return cell
}

func (r topReserve) String() string {
	if r.State == topReserveSet {
		return runner.FormatConfineMegabytes(r.Bytes)
	}
	return "unevaluated"
}

type topBarRegionKind uint8

const (
	topRegionScope topBarRegionKind = iota + 1
	topRegionScopeless
	topRegionFree
	topRegionOutside
)

type topBarRegion struct {
	Kind      topBarRegionKind
	Slot      int
	Label     string
	Colour    string
	Start     int64
	Size      int64
	Used      int64
	UsedKnown bool
	Peak      int64
	PeakKnown bool
}

type topBarMarker struct {
	Name  string
	Label string
	At    int64
}

type topBarKind string

const (
	topBarRAM  topBarKind = "ram"
	topBarCPU  topBarKind = "cpu"
	topBarVRAM topBarKind = "vram"
)

type topBar struct {
	Kind            topBarKind
	Evaluated       bool
	Reason          string
	Total           int64
	Regions         []topBarRegion
	Markers         []topBarMarker
	Claimed         int64
	Outside         int64
	OutsideKnown    bool
	SliceAnonBytes  int64
	SliceCacheBytes int64
	SliceUsageKnown bool
	TotalIsBudget   bool
	Free            int64
	Overcommitted   bool
	Notes           []string
	Lane            string
}

func topFormatQuantity(kind topBarKind, value int64) string {
	if kind == topBarCPU {
		return topFormatCores(value) + " cores"
	}
	return runner.FormatConfineMegabytes(value)
}

func topFormatCores(value int64) string {
	return strconv.FormatFloat(float64(max(value, 0))/float64(topCPUMicroCores), 'f', 2, 64)
}

type topSortMode string

const (
	topSortSlot   topSortMode = "slot"
	topSortRAM    topSortMode = "ram"
	topSortBooked topSortMode = "booked"
	topSortWaste  topSortMode = "waste"
	topSortCPU    topSortMode = "cpu"
	topSortAge    topSortMode = "age"
)

func nextTopSortMode(mode topSortMode) topSortMode {
	switch mode {
	case "", topSortSlot:
		return topSortRAM
	case topSortRAM:
		return topSortBooked
	case topSortBooked:
		return topSortWaste
	case topSortWaste:
		return topSortCPU
	case topSortCPU:
		return topSortAge
	default:
		return topSortSlot
	}
}

type topTick struct {
	Slots            []string
	CPU              topCPUSample
	prevCPU          topCPUSample
	ShowCwd          bool
	SortMode         topSortMode
	FilterText       string
	FilterInputOpen  bool
	Paused           bool
	PausedSnapshot   *runner.ConfineListResult
	lastSnapshot     *runner.ConfineListResult
	manualRefresh    bool
	ExpandAllWorkers bool
	ExpandedPools    map[string]bool
	InspectorOpen    bool
	LogTailOpen      bool
	LogTailScopeID   string
	LogTailText      string
	SessionRollup    bool
	// SelectionLost is set while the selected job has left the list and nothing
	// else has been selected; Notice is the one-line answer to the last key.
	SelectionLost bool
	Notice        string
	// SessionOnly limits the view to one session's jobs (AIRA-434): its full owner,
	// and the name it is shown by.
	SessionOnly, SessionOnlyName string
}

type topCPUSample struct {
	UnixNano    int64
	System      int64
	SystemKnown bool
	Slice       int64
	SliceKnown  bool
	Scopes      map[string]int64
}

func cloneTopTick(tick topTick) topTick {
	next := tick
	next.Slots = slices.Clone(tick.Slots)
	next.CPU.Scopes = maps.Clone(tick.CPU.Scopes)
	next.prevCPU.Scopes = maps.Clone(tick.prevCPU.Scopes)
	next.ExpandedPools = maps.Clone(tick.ExpandedPools)
	return next
}

type topCPUDelta struct {
	Nanos  int64
	OK     bool
	Reason string
}

func topCPUDeltaBetween(previous, current topCPUSample) topCPUDelta {
	if previous.UnixNano <= 0 || current.UnixNano <= 0 {
		return topCPUDelta{Reason: "CPU is a rate: it needs two samples, and this is the first"}
	}
	nanos := current.UnixNano - previous.UnixNano
	if nanos < topCPUMinSampleNanos {
		return topCPUDelta{Reason: "two samples arrived too close together to establish a rate"}
	}
	if nanos > topCPUMaxSampleNanos {
		return topCPUDelta{Reason: "the previous sample is too old to describe current load"}
	}
	return topCPUDelta{Nanos: nanos, OK: true}
}

func topCPURate(delta topCPUDelta, previous, current int64) (int64, bool) {
	if !delta.OK || current < previous {
		return 0, false
	}
	return int64((float64(current-previous) * 1000 / float64(delta.Nanos)) * topCPUMicroCores), true
}

func topCPUSampleFrom(result runner.ConfineListResult) topCPUSample {
	sample := topCPUSample{Scopes: make(map[string]int64, len(result.Scopes))}
	if reserve := result.SliceReserve; reserve != nil {
		sample.UnixNano = reserve.CPUSampleUnixNano
		sample.System, sample.SystemKnown = reserve.SystemCPUUsageUsec, reserve.SystemCPUKnown
		sample.Slice, sample.SliceKnown = reserve.SliceCPUUsageUsec, reserve.SliceCPUKnown
	}
	for _, record := range result.Scopes {
		if record.ScopeID != "" && record.CPUUsageUsec != nil {
			sample.Scopes[record.ScopeID] = *record.CPUUsageUsec
		}
	}
	return sample
}

func topScopeCPURate(previous, current topCPUSample, delta topCPUDelta, scopeID string) (int64, bool) {
	before, hadBefore := previous.Scopes[scopeID]
	now, hasNow := current.Scopes[scopeID]
	if !hadBefore || !hasNow {
		return 0, false
	}
	return topCPURate(delta, before, now)
}

func topCPUCell(microCores int64, known bool) string {
	if !known {
		return "unevaluated"
	}
	return topFormatCores(microCores)
}

func topRAMCell(rss *int64) string {
	if rss == nil || *rss < 0 {
		return "unevaluated"
	}
	return runner.FormatConfineMegabytes(*rss)
}

func topVRAMCell(vram *int64) string {
	if vram == nil {
		return "unevaluated"
	}
	if *vram <= 0 {
		return "—"
	}
	return runner.FormatConfineMegabytes(*vram)
}

func topAgeCell(seconds *int64) string {
	if seconds == nil || *seconds < 0 {
		return "unevaluated"
	}
	return formatConfineAgeShort(*seconds)
}

func formatConfineAgeShort(seconds int64) string {
	units := [4]struct {
		value  int64
		symbol string
	}{
		{seconds / 86400, "d"},
		{(seconds % 86400) / 3600, "h"},
		{(seconds % 3600) / 60, "m"},
		{seconds % 60, "s"},
	}
	i := 0
	for i < len(units)-1 && units[i].value == 0 {
		i++
	}
	out := strconv.FormatInt(units[i].value, 10) + units[i].symbol
	if i+1 < len(units) && units[i+1].value > 0 {
		out += strconv.FormatInt(units[i+1].value, 10) + units[i+1].symbol
	}
	return out
}

func topViewModel(previous topTick, result runner.ConfineListResult) (panelModel, topTick) {
	var headers []string
	if previous.SessionRollup {
		headers = []string{"SESSION", "TIER", "RUNNING", "QUEUED", "BOOKED", "RSS", "WASTE", "CPU CORES"}
	} else {
		lastHeader := "COMMAND"
		if previous.ShowCwd {
			lastHeader = "DIRECTORY"
		}
		headers = []string{"SLOT", "NAME", "PID", "LIVE", "AGE", "EST", "RESERVATION", "RAM", "CPU CORES", "VRAM", "SESSION", lastHeader}
	}
	model := panelModel{Headers: headers}
	if result.Verdict == "unevaluated" {
		reason := strings.TrimSpace(result.Reason)
		if reason == "" {
			reason = "the daemon could not enumerate the slice"
		}
		model.Bar = &topBar{Kind: topBarRAM, Reason: "confine list unevaluated: " + reason}
		model.CPUBar = &topBar{Kind: topBarCPU, Reason: "confine list unevaluated: " + reason}
		model.VRAMBar = &topBar{Kind: topBarVRAM, Reason: "confine list unevaluated: " + reason}
		model.Footer = "UNEVALUATED: " + reason
		return model, previous
	}
	marks := topSessionTierMarks(result.SessionTiers)
	byID := make(map[string]runner.ConfineRecord, len(result.Scopes))
	parentByPID := make(map[int]string, len(result.Scopes))
	for _, record := range result.Scopes {
		if record.ScopeID == "" {
			continue
		}
		byID[record.ScopeID] = record
		if !record.Worker && record.SupervisorPID != nil {
			if _, exists := parentByPID[*record.SupervisorPID]; !exists {
				parentByPID[*record.SupervisorPID] = record.ScopeID
			}
		}
	}
	workersByParent := make(map[string][]runner.ConfineRecord)
	live := make([]string, 0, len(result.Scopes))
	for _, record := range result.Scopes {
		if record.ScopeID == "" {
			continue
		}
		if record.Worker && record.SupervisorPID != nil {
			if parentID, ok := parentByPID[*record.SupervisorPID]; ok {
				workersByParent[parentID] = append(workersByParent[parentID], record)
				continue
			}
		}
		live = append(live, record.ScopeID)
	}

	next := cloneTopTick(previous)
	next.Slots = assignTopSlots(previous.Slots, live)
	currentCPU := topCPUSampleFrom(result)
	prevCPU := previous.CPU
	if currentCPU.UnixNano > 0 && currentCPU.UnixNano == previous.CPU.UnixNano && previous.prevCPU.UnixNano > 0 {
		prevCPU = previous.prevCPU
	} else {
		next.prevCPU = previous.CPU
	}
	next.CPU = currentCPU
	snap := result
	next.lastSnapshot = &snap

	delta := topCPUDeltaBetween(prevCPU, next.CPU)
	drawn := make([]topBarRegion, 0, len(next.Slots))
	cpuDrawn := make([]topBarRegion, 0, len(next.Slots))
	vramDrawn := make([]topBarRegion, 0, len(next.Slots))
	var notes []string
	var unevaluated, cpuUnevaluated int
	var cpuClaimed, offset, vramOffset int64

	type topPoolEntry struct {
		slot            int
		parent          runner.ConfineRecord
		workers         []runner.ConfineRecord
		expanded        bool
		colour          string
		reserve         topReserve
		rss             *int64
		rate            int64
		rateKnown       bool
		waste           int64
		wasteKnown      bool
		headerRow       tableRow
		childRows       []tableRow
		matchingWorkers []runner.ConfineRecord
	}

	entries := make([]topPoolEntry, 0, len(next.Slots))
	for slot, scopeID := range next.Slots {
		record, ok := byID[scopeID]
		if scopeID == topSlotFree || !ok {
			continue
		}
		colour := topSlotColour(slot)
		workers := workersByParent[scopeID]
		if len(workers) == 0 {
			reserve := topReserveFor(record)
			rate, rateKnown := topScopeCPURate(prevCPU, next.CPU, delta, scopeID)
			row := topLiveRow(slot, colour, record, reserve, rate, rateKnown, previous.ShowCwd, marks)
			if reserve.State == topReserveSet {
				region := topBarRegion{Kind: topRegionScope, Slot: slot, Label: record.Name, Colour: colour, Start: offset, Size: reserve.Bytes}
				region.Used, region.UsedKnown = topUsedWithin(record.RSSBytes, reserve.Bytes)
				region.Peak, region.PeakKnown = topPeakWithin(record.PeakRSS, region.Used, reserve.Bytes)
				drawn = append(drawn, region)
				offset += reserve.Bytes
			} else {
				unevaluated++
			}
			if record.VRAMBytes != nil && *record.VRAMBytes > 0 {
				vramDrawn = append(vramDrawn, topBarRegion{
					Kind: topRegionScope, Slot: slot, Label: record.Name, Colour: colour, Start: vramOffset, Size: *record.VRAMBytes,
				})
				vramOffset += *record.VRAMBytes
			}
			if !rateKnown {
				cpuUnevaluated++
			} else {
				cpuDrawn = append(cpuDrawn, topBarRegion{
					Kind: topRegionScope, Slot: slot, Label: record.Name, Colour: colour, Start: cpuClaimed, Size: rate,
				})
				cpuClaimed += rate
			}
			var waste int64
			var wasteKnown bool
			if reserve.State == topReserveSet && record.RSSBytes != nil && *record.RSSBytes >= 0 {
				waste = max(reserve.Bytes-*record.RSSBytes, 0)
				wasteKnown = true
			}
			entries = append(entries, topPoolEntry{
				slot: slot, parent: record, colour: colour, reserve: reserve,
				rss: record.RSSBytes, rate: rate, rateKnown: rateKnown,
				waste: waste, wasteKnown: wasteKnown, headerRow: row,
			})
			continue
		}

		members := make([]runner.ConfineRecord, 0, 1+len(workers))
		members = append(members, record)
		members = append(members, workers...)

		poolReserve, poolPin, poolUneval := topSumPoolReserve(members)
		unevaluated += poolUneval
		poolRSS := topSumPoolMemory(members, func(r runner.ConfineRecord) *int64 { return r.RSSBytes })
		poolPeak := topSumPoolMemory(members, func(r runner.ConfineRecord) *int64 { return r.PeakRSS })
		poolVRAM := topSumPoolVRAM(members)
		poolRate, poolRateKnown := topSumPoolCPU(members, prevCPU, next.CPU, delta)

		if poolReserve.State == topReserveSet {
			region := topBarRegion{Kind: topRegionScope, Slot: slot, Label: record.Name, Colour: colour, Start: offset, Size: poolReserve.Bytes}
			region.Used, region.UsedKnown = topUsedWithin(poolRSS, poolReserve.Bytes)
			region.Peak, region.PeakKnown = topPeakWithin(poolPeak, region.Used, poolReserve.Bytes)
			drawn = append(drawn, region)
			offset += poolReserve.Bytes
		}
		if poolVRAM != nil && *poolVRAM > 0 {
			vramDrawn = append(vramDrawn, topBarRegion{
				Kind: topRegionScope, Slot: slot, Label: record.Name, Colour: colour, Start: vramOffset, Size: *poolVRAM,
			})
			vramOffset += *poolVRAM
		}
		if !poolRateKnown {
			cpuUnevaluated += len(members)
		} else {
			cpuDrawn = append(cpuDrawn, topBarRegion{
				Kind: topRegionScope, Slot: slot, Label: record.Name, Colour: colour, Start: cpuClaimed, Size: poolRate,
			})
			cpuClaimed += poolRate
		}

		expanded := previous.ExpandAllWorkers || previous.ExpandedPools[record.ScopeID]
		headerRow := topPoolHeaderRow(slot, colour, record, workers, expanded, poolReserve, poolPin, poolRSS, poolPeak, poolVRAM, poolRate, poolRateKnown, previous.ShowCwd, marks)
		childRows := make([]tableRow, 0, len(workers))
		if expanded {
			for _, worker := range workers {
				wRate, wRateKnown := topScopeCPURate(prevCPU, next.CPU, delta, worker.ScopeID)
				childRows = append(childRows, topWorkerChildRow(record.ScopeID, colour, worker, wRate, wRateKnown, previous.ShowCwd, marks))
			}
		}
		var waste int64
		var wasteKnown bool
		if poolReserve.State == topReserveSet && poolRSS != nil && *poolRSS >= 0 {
			waste = max(poolReserve.Bytes-*poolRSS, 0)
			wasteKnown = true
		}
		entries = append(entries, topPoolEntry{
			slot: slot, parent: record, workers: workers, expanded: expanded,
			colour: colour, reserve: poolReserve, rss: poolRSS, rate: poolRate, rateKnown: poolRateKnown,
			waste: waste, wasteKnown: wasteKnown, headerRow: headerRow, childRows: childRows,
		})
	}

	if unevaluated > 0 {
		notes = append(notes, fmt.Sprintf("%d %s with an unevaluated reservation not drawn (the daemon holds no admission record for %s)",
			unevaluated, confinePlural(unevaluated, "scope", "scopes"), confinePlural(unevaluated, "it", "them")))
	}
	model.Bar = topBarFor(result.SliceReserve, drawn, offset, notes)
	model.Bar.Lane = topLaneLine(result.SliceReserve)
	model.CPUBar = topCPUBarFor(result.SliceReserve, prevCPU, next.CPU, delta, cpuDrawn, cpuClaimed, cpuUnevaluated)
	model.VRAMBar = topVRAMBarFor(result.SliceReserve, vramDrawn, vramOffset)

	needle := strings.ToLower(previous.FilterText)
	var totalBeforeFilter int
	if previous.SessionRollup {
		allRollup := topSessionRollupRows(result, prevCPU, next.CPU, delta, marks)
		totalBeforeFilter = len(allRollup)
		if needle != "" {
			for _, item := range allRollup {
				if item.matches(needle) {
					model.Rows = append(model.Rows, item.row)
				}
			}
		} else {
			for _, item := range allRollup {
				model.Rows = append(model.Rows, item.row)
			}
		}
	} else {
		if previous.SortMode != "" && previous.SortMode != topSortSlot {
			slices.SortStableFunc(entries, func(a, b topPoolEntry) int {
				switch previous.SortMode {
				case topSortRAM:
					if cmp := topCompareOptionalInt64Desc(a.rss, b.rss); cmp != 0 {
						return cmp
					}
				case topSortBooked:
					if cmp := topCompareReserveDesc(a.reserve, b.reserve); cmp != 0 {
						return cmp
					}
				case topSortWaste:
					if cmp := topCompareFlagInt64Desc(a.wasteKnown, a.waste, b.wasteKnown, b.waste); cmp != 0 {
						return cmp
					}
				case topSortCPU:
					if cmp := topCompareFlagInt64Desc(a.rateKnown, a.rate, b.rateKnown, b.rate); cmp != 0 {
						return cmp
					}
				case topSortAge:
					if cmp := topCompareOptionalInt64Desc(a.parent.AgeSeconds, b.parent.AgeSeconds); cmp != 0 {
						return cmp
					}
				}
				return a.slot - b.slot
			})
		}
		for _, entry := range entries {
			totalBeforeFilter += 1 + len(entry.childRows)
		}
		totalBeforeFilter += len(result.Queued)

		if needle == "" {
			for _, entry := range entries {
				model.Rows = append(model.Rows, entry.headerRow)
				model.Rows = append(model.Rows, entry.childRows...)
			}
			for index, record := range result.Queued {
				model.Rows = append(model.Rows, topQueuedRow(record, previous.ShowCwd, index+1, marks))
			}
		} else {
			for _, entry := range entries {
				parentMatches := topRecordMatchesFilter(entry.parent, needle)
				if len(entry.workers) == 0 {
					if parentMatches {
						model.Rows = append(model.Rows, entry.headerRow)
					}
					continue
				}
				if parentMatches {
					model.Rows = append(model.Rows, entry.headerRow)
					model.Rows = append(model.Rows, entry.childRows...)
					continue
				}
				anyWorkerMatches := false
				for i, worker := range entry.workers {
					if topRecordMatchesFilter(worker, needle) {
						if !anyWorkerMatches {
							model.Rows = append(model.Rows, entry.headerRow)
							anyWorkerMatches = true
						}
						if entry.expanded && i < len(entry.childRows) {
							model.Rows = append(model.Rows, entry.childRows[i])
						}
					}
				}
			}
			for index, record := range result.Queued {
				if topRecordMatchesFilter(record, needle) {
					model.Rows = append(model.Rows, topQueuedRow(record, previous.ShowCwd, index+1, marks))
				}
			}
		}
	}

	if previous.SessionOnly != "" {
		model.Rows = slices.DeleteFunc(model.Rows, func(row tableRow) bool {
			return row.SessionOwner != previous.SessionOnly && topRowSessionOwner(row.ID) != previous.SessionOnly
		})
	}
	model.Footer = topFooterWithState(result, previous, len(model.Rows), totalBeforeFilter)
	return model, next
}

func topQueuedRow(record runner.ConfineRecord, showCwd bool, position int, marks map[string]string) tableRow {
	lastText := record.Command
	if showCwd {
		lastText = record.Cwd
	}
	estimate, estimateStyle := topEstimate(record, true)
	return tableRow{
		EstimateStyle: estimateStyle,
		ID:            record.ScopeID, Queued: true, KillText: topKillText(record),
		ConfirmText: fmt.Sprintf("push %s (owner %s, requested %s, listed queue position %d) to the front of the admission queue",
			record.Name, record.Owner, topQueuedBytesCell(record.ReserveBytes, "0M req"), position),
		InspectorText: topInspectorText(record, topReserveFor(record), marks, 0, true),
		Colour:        topColourQueued,
		Cells: []string{
			"q" + strconv.Itoa(position), record.Name, confineNum(record.SupervisorPID),
			topQueuedState(record), topAgeCell(record.AgeSeconds), estimate, topQueuedBytesCell(record.ReserveBytes, "0M req"),
			"-", "-", topQueuedBytesCell(record.VRAMBytes, topVRAMCell(new(int64))),
			topSessionCell(record) + topTierSuffix(record.ScopeID, marks), topUntrustedCell(lastText),
		},
	}
}

func topQueuedState(record runner.ConfineRecord) string {
	head := ""
	if record.Pushed {
		head = "pushed"
	} else if record.Priority == runner.ConfinePriorityHigh {
		head = "high"
	}
	reason := topBlockedReason(record)
	if lane := topLaneWord(record.LaneWait); reason == "" {
		reason = topLaneReason(record)
	} else if lane != "" {
		reason = lane + ", " + reason
	}
	if s := joinNonEmpty(", ", head, reason); s != "" {
		return s
	}
	return "queued"
}

var topBlockedWords = map[string]string{
	runner.ConfineBlockedRestartFreeze: "daemon restart",
	runner.ConfineBlockedExclusive:     "exclusive",
	runner.ConfineBlockedHead:          "behind head",
	runner.ConfineBlockedRAM:           "ram",
	runner.ConfineBlockedCeilingCut:    "ceiling cut",
	runner.ConfineBlockedCPU:           "cpu slots",
	runner.ConfineBlockedFastFloor:     "fast floor",
	runner.ConfineBlockedVRAM:          "vram",
}

func topBlockedReason(record runner.ConfineRecord) string {
	var words []string
	for _, token := range record.BlockedBy {
		if word, ok := topBlockedWords[token]; ok {
			words = append(words, word)
		}
	}
	return strings.Join(words, ", ")
}

func topLaneReason(record runner.ConfineRecord) string {
	if record.HeldByHead {
		return "behind head"
	}
	return topLaneWord(record.LaneWait)
}

func topLaneWord(laneWait string) string {
	switch laneWait {
	case "full":
		return "lane full"
	case "kept":
		return "kept back"
	case "pushed":
		return "behind push"
	case "no-room":
		return "no room"
	}
	return ""
}

func topLaneLine(reserve *runner.ConfineSliceReserve) string {
	if reserve == nil || reserve.LaneCapacityBytes <= 0 {
		return ""
	}
	each := ""
	if reserve.LaneJobMaxBytes > 0 {
		each = ", max " + runner.FormatConfineMegabytes(reserve.LaneJobMaxBytes) + " each"
	}
	if !reserve.GrantedEstablished {
		return "small-job lane use unevaluated, " + runner.FormatConfineMegabytes(reserve.LaneCapacityBytes) + each
	}
	shownCap := reserve.LaneCapacityBytes
	if reserve.LaneUsedBytes > reserve.LaneCapacityBytes && reserve.LaneEffectiveCapacityBytes >= reserve.LaneUsedBytes {
		shownCap = reserve.LaneEffectiveCapacityBytes
	}
	state := ""
	if reserve.LaneUsedBytes > max(reserve.LaneCapacityBytes, reserve.LaneEffectiveCapacityBytes) {
		state = "OVER, shut: "
	}
	return fmt.Sprintf("small-job lane %s%s/%s, %d %s%s", state,
		runner.FormatConfineMegabytes(reserve.LaneUsedBytes), runner.FormatConfineMegabytes(shownCap),
		reserve.LaneJobs, confinePlural(reserve.LaneJobs, "job", "jobs"), each)
}

func topQueuedBytesCell(value *int64, zeroText string) string {
	if value == nil || *value < 0 {
		return "unevaluated"
	}
	if *value == 0 {
		return zeroText
	}
	return runner.FormatConfineMegabytes(*value) + " req"
}

func topCPUBarFor(reserve *runner.ConfineSliceReserve, previous, current topCPUSample, delta topCPUDelta,
	scopes []topBarRegion, claimed int64, unevaluatedScopes int) *topBar {
	bar := &topBar{Kind: topBarCPU, Regions: scopes, Claimed: claimed}
	switch {
	case reserve == nil:
		bar.Reason = "no slice reserve in the confine listing (the daemon was unreachable, or the slice's CPU could not be read)"
		return bar
	case reserve.Containment != "":
		bar.Reason = "ci-shim mode: the host's root-cgroup CPU accounting is not namespaced to the container, so there is no machine-wide CPU frame to draw"
		return bar
	case reserve.CPUCores <= 0:
		bar.Reason = "the machine's core count is unevaluated"
		return bar
	case !delta.OK:
		bar.Reason = delta.Reason
		return bar
	}
	bar.Evaluated = true
	bar.Total = int64(reserve.CPUCores) * topCPUMicroCores
	if unevaluatedScopes > 0 {
		bar.Notes = append(bar.Notes, fmt.Sprintf("%d %s with an unevaluated CPU rate not drawn; their time is inside the unscoped span",
			unevaluatedScopes, confinePlural(unevaluatedScopes, "scope", "scopes")))
	}
	sliceRate, sliceKnown := topCPURate(delta, previous.Slice, current.Slice)
	if previous.SliceKnown && current.SliceKnown && sliceKnown {
		if unscoped := max(sliceRate-bar.Claimed, 0); unscoped > 0 {
			bar.Regions = append(bar.Regions, topBarRegion{
				Kind: topRegionScopeless, Slot: topScopelessSlot, Colour: topColourScopeless,
				Label: "slice, unscoped", Start: bar.Claimed, Size: unscoped,
			})
			bar.Claimed += unscoped
		}
	} else {
		bar.Notes = append(bar.Notes, "the slice's own CPU total is unevaluated, so the unscoped remainder is not drawn")
		sliceKnown = false
	}
	systemRate, systemKnown := topCPURate(delta, previous.System, current.System)
	switch {
	case !previous.SystemKnown || !current.SystemKnown || !systemKnown:
		bar.Notes = append(bar.Notes, "the machine's total CPU is unevaluated, so out-of-slice usage is not drawn")
	case !sliceKnown:
		bar.Notes = append(bar.Notes, "out-of-slice CPU needs the slice's own total, which is unevaluated")
	default:
		bar.Outside, bar.OutsideKnown = max(systemRate-sliceRate, 0), true
	}
	bar.closeStack("idle", "rest of system")
	return bar
}

func (bar *topBar) closeStack(freeLabel, outsideLabel string) {
	bar.Free = max(bar.Total-bar.Claimed-bar.Outside, 0)
	bar.Overcommitted = bar.Claimed+bar.Outside > bar.Total
	if bar.Free > 0 {
		bar.Regions = append(bar.Regions, topBarRegion{
			Kind: topRegionFree, Slot: topScopelessSlot, Label: freeLabel, Start: bar.Claimed, Size: bar.Free,
		})
	}
	if bar.OutsideKnown && bar.Outside > 0 {
		start := max(bar.Total-bar.Outside, 0)
		bar.Regions = append(bar.Regions, topBarRegion{
			Kind: topRegionOutside, Slot: topScopelessSlot, Colour: topColourOutside,
			Label: outsideLabel, Start: start, Size: bar.Total - start,
		})
	}
}

func topUsedWithin(rss *int64, reserved int64) (int64, bool) {
	if rss == nil || *rss < 0 || reserved < 0 {
		return 0, false
	}
	return min(*rss, reserved), true
}

func topPeakWithin(peak *int64, used, reserved int64) (int64, bool) {
	if peak == nil || *peak < 0 || reserved < 0 {
		return 0, false
	}
	return min(max(*peak, used), reserved), true
}

func topCommandCell(command *string) string { return topUntrustedCell(command) }

func topUntrustedCell(text *string) string {
	if text == nil {
		return "unevaluated"
	}
	value, cut := *text, ""
	if utf8.RuneCountInString(value) > topCellMaxRunes {
		value, cut = string([]rune(value)[:topCellMaxRunes]), "…"
	}
	return tview.Escape(topPrintable(value)) + cut
}

func topPrintable(text string) string {
	var builder strings.Builder
	for _, r := range text {
		if r == unicode.ReplacementChar || !unicode.IsPrint(r) {
			builder.WriteString(strconv.QuoteRune(r))
		} else {
			builder.WriteRune(r)
		}
	}
	return builder.String()
}

func topKillText(record runner.ConfineRecord) string {
	owner := record.Owner
	if owner == "" {
		owner = runner.ConfineUnknownOwner
	}
	command := "unevaluated"
	if record.Command != nil {
		command = topPrintable(*record.Command)
		if runes := []rune(command); len(runes) > topKillCommandHead {
			command = string(runes[:topKillCommandHead]) + "…"
		}
	}
	return fmt.Sprintf("%s (owner %s, command %s)", topPrintable(record.Name), topPrintable(owner), command)
}

func topSessionCell(record runner.ConfineRecord) string {
	owner := strings.TrimSpace(record.Owner)
	short, session := runner.ShortConfineSessionOwner(owner)
	chosen := runner.ConfineOwnerIsAttested(owner) && !isWorktreeHash(owner) && !session
	if !chosen && record.Pane != nil && *record.Pane != "" {
		return topUntrustedCell(record.Pane)
	}
	switch {
	case isWorktreeHash(owner):
		return owner[:8]
	case session:
		return short
	case owner == "" || owner == runner.ConfineUnknownOwner:
		if record.SupervisorPID != nil {
			return "#" + strconv.Itoa(*record.SupervisorPID)
		}
		return "unevaluated"
	default:
		return owner
	}
}

// topSessionTierMarks is nil only for an unevaluated table: a loaded empty one
// is an empty map, so an unmarked session reads as the default tier.
func topSessionTierMarks(tiers *[]runner.ConfineSessionTier) map[string]string {
	if tiers == nil {
		return nil
	}
	marks := make(map[string]string, len(*tiers))
	for _, mark := range *tiers {
		marks[mark.Owner] = mark.Tier
	}
	return marks
}

func topTierSuffix(scopeID string, marks map[string]string) string {
	if len(marks) == 0 {
		return ""
	}
	_, _, _, owner, ok := runner.ParseConfineScopeID(scopeID)
	if !ok || owner == "" {
		return ""
	}
	if tier := marks[owner]; tier != "" {
		return " (" + tier + ")"
	}
	return ""
}

func isWorktreeHash(owner string) bool {
	if len(owner) != 64 {
		return false
	}
	for _, r := range owner {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

func topLiveCell(record runner.ConfineRecord) string {
	if record.Pending {
		return "pending"
	}
	if record.SubtreePopulated != nil && *record.SubtreePopulated && record.SupervisorLive != nil && !*record.SupervisorLive {
		return confineLiveUnsupervised
	}
	return confineBoolYesNo(record.SubtreePopulated)
}

func topBarFor(reserve *runner.ConfineSliceReserve, scopes []topBarRegion, claimed int64, notes []string) *topBar {
	bar := &topBar{Kind: topBarRAM, Regions: scopes, Claimed: claimed, Notes: notes}
	switch {
	case reserve == nil:
		bar.Reason = "no slice reserve in the confine listing (the daemon was unreachable, or the slice's memory could not be read)"
		return bar
	case reserve.Containment != "":
		bar.Reason = "ci-shim mode: the container's budget is advisory and the host's /proc/meminfo is not namespaced to it, so there is no system-RAM frame to draw"
		return bar
	case reserve.SystemMemTotalBytes <= 0:
		bar.Reason = "total system RAM is unevaluated"
		return bar
	}
	bar.Evaluated, bar.Total = true, reserve.SystemMemTotalBytes
	if reserve.SliceCurrentBytes > 0 && reserve.SliceReclaimableBytes >= 0 {
		bar.SliceAnonBytes = max(reserve.SliceCurrentBytes-reserve.SliceReclaimableBytes, 0)
		bar.SliceCacheBytes = max(reserve.SliceCurrentBytes-bar.SliceAnonBytes, 0)
		bar.SliceUsageKnown = true
	}
	if reserve.ReservationBytes > 0 {
		bar.Regions = append(bar.Regions, topBarRegion{
			Kind: topRegionScopeless, Slot: topScopelessSlot, Colour: topColourScopeless,
			Label: fmt.Sprintf("%d scope-less", reserve.ReservationJobs),
			Start: bar.Claimed, Size: reserve.ReservationBytes,
		})
		bar.Claimed += reserve.ReservationBytes
	}
	if reserve.SystemMemAvailableBytes > 0 {
		systemUsed := max(reserve.SystemMemTotalBytes-reserve.SystemMemAvailableBytes, 0)
		sliceUsed := max(reserve.SliceCurrentBytes-reserve.SliceReclaimableBytes, 0)
		bar.Outside, bar.OutsideKnown = max(systemUsed-sliceUsed, 0), true
	} else {
		bar.Notes = append(bar.Notes, "system MemAvailable is unevaluated, so out-of-slice usage is not drawn")
	}
	if len(reserve.OutsideConsumers) > 0 && reserve.CeilingBasis == "system-pressure" {
		items := make([]string, 0, len(reserve.OutsideConsumers))
		for _, consumer := range reserve.OutsideConsumers {
			name := tview.Escape(topPrintable(consumer.Comm))
			if name == "" {
				name = "pid " + strconv.Itoa(consumer.PID)
			}
			items = append(items, fmt.Sprintf("%s %s", name, runner.FormatConfineMegabytes(consumer.RSSBytes)))
		}
		bar.Notes = append(bar.Notes, "outside aira.slice: "+strings.Join(items, ", "))
	}
	bar.closeStack("free", "rest of system")
	bar.Markers = topMarkersFor(reserve)
	return bar
}

func topVRAMBarFor(reserve *runner.ConfineSliceReserve, scopes []topBarRegion, claimed int64) *topBar {
	bar := &topBar{Kind: topBarVRAM, Regions: scopes, Claimed: claimed}
	if reserve == nil {
		bar.Reason = "no slice reserve in the confine listing (the daemon was unreachable)"
		return bar
	}
	if reserve.Containment != "" {
		bar.Reason = "ci-shim mode: the GPU is not part of a container's measured frame, so no VRAM bar is drawn"
		return bar
	}
	switch reserve.VRAMState {
	case runner.VRAMStateSet, runner.VRAMStateStale:
	case runner.VRAMStateNoGPUWork:
		return topVRAMReservationsBar(bar, reserve, "no GPU work: no --vram job has run yet")
	case runner.VRAMStateNoGPU:
		return topVRAMReservationsBar(bar, reserve, "GPU unreadable: sysmon has no current reading, or without sysmon nvidia-smi failed or found no device")
	default:
		bar.Reason = "GPU VRAM is unevaluated"
		return bar
	}
	if reserve.VRAMTotalBytes <= 0 {
		bar.Reason = "total GPU VRAM is unevaluated"
		return bar
	}
	bar.Evaluated, bar.Total = true, reserve.VRAMTotalBytes
	if reserve.VRAMState == runner.VRAMStateStale {
		bar.Notes = append(bar.Notes, "GPU reading is stale (the sampler stopped or hung); the card figures may be out of date")
	}
	physicalUsed := max(reserve.VRAMTotalBytes-reserve.VRAMFreeBytes, 0)
	bar.Outside, bar.OutsideKnown = max(physicalUsed-reserve.VRAMOutstandingBytes, 0), true
	if physicalUsed < reserve.VRAMOutstandingBytes {
		bar.Notes = append(bar.Notes, "out-of-aira GPU usage is hidden inside aira's reservation (jobs may not have allocated their full --vram yet)")
	}
	bar.closeStack("free", "used outside aira")
	bar.Markers = topVRAMMarkersFor(reserve)
	return bar
}

func topVRAMReservationsBar(bar *topBar, reserve *runner.ConfineSliceReserve, why string) *topBar {
	if reserve.VRAMBudgetBytes <= 0 {
		bar.Reason = "no GPU reading (" + why + ") and no VRAM budget is configured, so there is no width to draw"
		if reserve.VRAMOutstandingBytes > 0 {
			bar.Reason += "; aira has reserved " + topFormatQuantity(bar.Kind, reserve.VRAMOutstandingBytes)
		}
		return bar
	}
	bar.Evaluated, bar.TotalIsBudget, bar.Total = true, true, reserve.VRAMBudgetBytes
	bar.closeStack("unreserved", "used outside aira")
	bar.Notes = append(bar.Notes, why+"; reservations are drawn against the configured budget, not the card")
	if reserve.VRAMOutstandingBytes != bar.Claimed {
		bar.Notes = append(bar.Notes, "the admission ledger reserves "+topFormatQuantity(bar.Kind, reserve.VRAMOutstandingBytes)+
			", more or less than the jobs drawn above account for")
	}
	return bar
}

func topVRAMMarkersFor(reserve *runner.ConfineSliceReserve) []topBarMarker {
	markers := make([]topBarMarker, 0, 2)
	if reserve.VRAMBudgetBytes > 0 {
		markers = append(markers, topBarMarker{Name: topMarkerCeiling, Label: "budget", At: reserve.VRAMBudgetBytes})
	}
	if fit := min(reserve.VRAMBudgetBytes, reserve.VRAMFreeBytes-reserve.VRAMHeadroomBytes); fit > 0 {
		markers = append(markers, topBarMarker{Name: topMarkerSoft, Label: "fit", At: fit})
	}
	return markers
}

func topMarkersFor(reserve *runner.ConfineSliceReserve) []topBarMarker {
	markers := make([]topBarMarker, 0, 3)
	if reserve.SliceHighState == runner.ConfineSliceHighSet && reserve.SliceHighBytes > 0 {
		markers = append(markers, topBarMarker{Name: topMarkerSoft, Label: "soft", At: reserve.SliceHighBytes})
	}
	if reserve.SliceMaxBytes > 0 {
		markers = append(markers, topBarMarker{Name: topMarkerHard, Label: "hard", At: reserve.SliceMaxBytes})
	}
	if reserve.CeilingEffectiveBytes > 0 && reserve.SliceMaxBytes > 0 && reserve.CeilingEffectiveBytes < reserve.SliceMaxBytes {
		markers = append(markers, topBarMarker{Name: topMarkerCeiling, Label: "ceiling" + topCeilingCause(reserve), At: reserve.CeilingEffectiveBytes})
	}
	return markers
}

func topCeilingCause(reserve *runner.ConfineSliceReserve) string {
	parts := make([]string, 0, 2)
	if reserve.CeilingMode == "enforce" && reserve.CeilingState == "throttled" {
		switch reserve.CeilingBasis {
		case "system-pressure":
			parts = append(parts, "pressure")
		case "machine-reserve":
			parts = append(parts, "machine reserve")
		}
	}
	if reserve.CeilingHeld {
		parts = append(parts, "last known")
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

type topBarFill uint8

const (
	topFillSolid topBarFill = iota
	topFillPeak
	topFillIdle
	topFillUnknown
)

type topBarCell struct {
	Colour string
	Marker string
	Slot   int
	Kind   topBarRegionKind
	Fill   topBarFill
}

func topBarCells(bar *topBar, width int) []topBarCell {
	if bar == nil || !bar.Evaluated || width <= 0 || bar.Total <= 0 {
		return nil
	}
	cells := make([]topBarCell, width)
	for _, kind := range []topBarRegionKind{topRegionOutside, topRegionFree, topRegionScopeless, topRegionScope} {
		for _, region := range bar.Regions {
			if region.Kind != kind {
				continue
			}
			start := topBarColumn(region.Start, bar.Total, width)
			end := topBarColumn(region.Start+region.Size, bar.Total, width)
			usedEnd, peakEnd, unknown := end, end, false
			if bar.Kind == topBarRAM && region.Kind == topRegionScope {
				if region.UsedKnown {
					usedEnd = topBarColumn(region.Start+region.Used, bar.Total, width)
					peakEnd = usedEnd
					if region.PeakKnown {
						peakEnd = topBarColumn(region.Start+region.Peak, bar.Total, width)
					}
				} else {
					unknown = true
				}
			}
			for column := start; column < end && column < width; column++ {
				cell := topBarCell{Colour: region.Colour, Slot: region.Slot, Kind: region.Kind}
				switch {
				case unknown:
					cell.Fill = topFillUnknown
				case column >= peakEnd:
					cell.Fill = topFillIdle
				case column >= usedEnd:
					cell.Fill = topFillPeak
				}
				cells[column] = cell
			}
		}
	}
	for _, marker := range bar.Markers {
		if column := topBarColumn(marker.At, bar.Total, width); column >= 0 {
			cells[min(column, width-1)].Marker = marker.Name
		}
	}
	return cells
}

func topBarColumn(value, total int64, width int) int {
	if total <= 0 || width <= 0 || value <= 0 {
		return 0
	}
	if value >= total {
		return width
	}
	return int(value * int64(width) / total)
}

func topFooter(result runner.ConfineListResult) string {
	tiersUnevaluated := ""
	if result.SessionTiers == nil {
		tiersUnevaluated = "tiers unevaluated | "
	}
	reserve := result.SliceReserve
	if reserve == nil {
		return fmt.Sprintf("%s%d %s; slice reserve unevaluated", tiersUnevaluated,
			len(result.Scopes), confinePlural(len(result.Scopes), "scope", "scopes"))
	}
	grantedClause := fmt.Sprintf("granted %s / ceiling %s across %d admitted %s",
		runner.FormatConfineMegabytes(reserve.GrantedBytes), runner.FormatConfineMegabytes(reserve.CeilingBytes),
		reserve.Jobs, confinePlural(reserve.Jobs, "job", "jobs"))
	populationClause := fmt.Sprintf("%d %s, %d scope-less %s",
		reserve.ScopeJobs, confinePlural(reserve.ScopeJobs, "scope", "scopes"),
		reserve.ReservationJobs, confinePlural(reserve.ReservationJobs, "reservation", "reservations"))
	if !reserve.GrantedEstablished {
		grantedClause = fmt.Sprintf("granted unevaluated / ceiling %s", runner.FormatConfineMegabytes(reserve.CeilingBytes))
		populationClause = "populations unevaluated"
	}
	if reserve.CeilingHeld {
		grantedClause += " (ceiling last known)"
	}
	var parts []string
	if tiersUnevaluated != "" {
		parts = append(parts, "tiers unevaluated")
	}
	truncated := len(result.Queued) < reserve.Queued
	if truncated {
		parts = append(parts, fmt.Sprintf("showing %d of %d queued", len(result.Queued), reserve.Queued))
	}
	if pressure, busy := runner.ConfineBoxCPUBusy(reserve); busy {
		parts = append(parts, fmt.Sprintf("box CPU busy %.0f%%", pressure))
	}
	parts = append(parts, grantedClause, populationClause)
	if reserve.FreezePhase != "" {
		parts = append(parts, fmt.Sprintf("%d queued, freeze %s", reserve.Queued, reserve.FreezePhase))
	}
	if reserve.Exclusive != nil {
		exclusive := "EXCLUSIVE " + reserve.Exclusive.State
		if reason := strings.TrimSpace(reserve.Exclusive.Reason); reason != "" {
			exclusive += " " + strconv.Quote(confineReasonForDisplay(reason))
		}
		parts = append(parts, exclusive)
	}
	if truncated {
		parts = append(parts, fmt.Sprintf("some queued jobs have no row, e.g. per-test reservations; at most %d are listed", runner.ConfineQueuedRowLimit))
	}
	return strings.Join(parts, " | ")
}

func topLiveRow(slot int, colour string, record runner.ConfineRecord, reserve topReserve, rate int64, rateKnown, showCwd bool, marks map[string]string) tableRow {
	return topBuildLiveRow(
		fmt.Sprint(slot), record.Name, "", false, 0, colour,
		record, reserve, record.PinBytes, record.RSSBytes, record.PeakRSS, record.VRAMBytes,
		rate, rateKnown, showCwd, marks,
	)
}

func topPoolHeaderRow(slot int, colour string, parent runner.ConfineRecord, workers []runner.ConfineRecord, expanded bool,
	poolReserve topReserve, poolPin, poolRSS, poolPeak, poolVRAM *int64, poolRate int64, poolRateKnown, showCwd bool, marks map[string]string) tableRow {
	prefix := "▸ "
	if expanded {
		prefix = "▾ "
	}
	nameCell := fmt.Sprintf("%s%s [%dw]", prefix, parent.Name, len(workers))
	return topBuildLiveRow(
		fmt.Sprint(slot), nameCell, parent.ScopeID, true, len(workers), colour,
		parent, poolReserve, poolPin, poolRSS, poolPeak, poolVRAM,
		poolRate, poolRateKnown, showCwd, marks,
	)
}

func topWorkerChildRow(parentScopeID, colour string, worker runner.ConfineRecord, rate int64, rateKnown, showCwd bool, marks map[string]string) tableRow {
	return topBuildLiveRow(
		"", "  └ "+worker.Name, parentScopeID, false, 0, colour,
		worker, topReserveFor(worker), worker.PinBytes, worker.RSSBytes, worker.PeakRSS, worker.VRAMBytes,
		rate, rateKnown, showCwd, marks,
	)
}

func topBuildLiveRow(slotCell, nameCell, poolParentID string, isPoolHeader bool, workerCount int, colour string,
	record runner.ConfineRecord, reserve topReserve, pinBytes, rssBytes, peakBytes, vramBytes *int64,
	rate int64, rateKnown, showCwd bool, marks map[string]string) tableRow {
	lastText := record.Command
	if showCwd {
		lastText = record.Cwd
	}
	owner := record.Owner
	if owner == "" {
		owner = runner.ConfineUnknownOwner
	}
	resRecord := record
	resRecord.PinBytes = pinBytes
	confirmReserve := reserve
	confirmRSS := rssBytes
	if isPoolHeader {
		confirmReserve = topReserveFor(record)
		confirmRSS = record.RSSBytes
	}
	inspRecord := record
	inspRecord.PinBytes = pinBytes
	inspRecord.RSSBytes = rssBytes
	inspRecord.PeakRSS = peakBytes
	estimate, estimateStyle := topEstimate(record, false)
	return tableRow{
		EstimateStyle:   estimateStyle,
		ID:              record.ScopeID,
		Colour:          colour,
		PoolParentID:    poolParentID,
		IsPoolHeader:    isPoolHeader,
		WorkerCount:     workerCount,
		SuggestedResize: topSuggestedResize(record.RSSBytes, record.ReserveBytes),
		InspectorText:   topInspectorText(inspRecord, reserve, marks, workerCount, false),
		WasteHighlight:  topWasteHighlight(record, reserve, rssBytes),
		ConfirmText:     fmt.Sprintf("%s (owner %s, current reserve %s, live usage %s)", record.Name, owner, confirmReserve.String(), topRAMCell(confirmRSS)),
		KillText:        topKillText(record),
		Cells: []string{
			slotCell, nameCell, confineNum(record.SupervisorPID),
			topLiveCell(record), topAgeCell(record.AgeSeconds), estimate, topReservationCell(resRecord, reserve),
			topRAMCell(rssBytes), topCPUCell(rate, rateKnown), topVRAMCell(vramBytes),
			topSessionCell(record) + topTierSuffix(record.ScopeID, marks), topUntrustedCell(lastText),
		},
	}
}

func topSumPoolReserve(members []runner.ConfineRecord) (topReserve, *int64, int) {
	parentReserve := topReserveFor(members[0])
	if parentReserve.State != topReserveSet {
		return topReserve{State: topReserveUnevaluated}, nil, 1
	}
	var sumReserve, sumPin int64
	var anyPin bool
	var uneval int
	for _, member := range members {
		res := topReserveFor(member)
		if res.State != topReserveSet {
			uneval++
			continue
		}
		sumReserve += res.Bytes
		if member.PinBytes != nil {
			anyPin = true
			sumPin += *member.PinBytes
		} else {
			sumPin += res.Bytes
		}
	}
	var pinPtr *int64
	if anyPin && sumPin > sumReserve {
		pinPtr = &sumPin
	}
	return topReserve{Bytes: sumReserve, State: topReserveSet}, pinPtr, uneval
}

func topSumPoolMemory(members []runner.ConfineRecord, pick func(runner.ConfineRecord) *int64) *int64 {
	var total int64
	var anyValue bool
	for _, member := range members {
		value := pick(member)
		if value == nil {
			if !member.Pending {
				return nil
			}
			continue
		}
		if *value < 0 {
			return nil
		}
		total += *value
		anyValue = true
	}
	if !anyValue {
		return nil
	}
	return &total
}

func topSumPoolVRAM(members []runner.ConfineRecord) *int64 {
	if members[0].VRAMBytes == nil {
		return nil
	}
	var total int64
	for _, member := range members {
		if member.VRAMBytes == nil {
			if !member.Pending {
				return nil
			}
			continue
		}
		total += *member.VRAMBytes
	}
	return &total
}

func topSumPoolCPU(members []runner.ConfineRecord, previous, current topCPUSample, delta topCPUDelta) (int64, bool) {
	if !delta.OK {
		return 0, false
	}
	var total int64
	for _, member := range members {
		rate, ok := topScopeCPURate(previous, current, delta, member.ScopeID)
		if !ok {
			return 0, false
		}
		total += rate
	}
	return total, true
}

func topSuggestedResize(rssBytes, reserveBytes *int64) string {
	if rssBytes == nil || *rssBytes < 0 || reserveBytes == nil || *reserveBytes <= 0 {
		return ""
	}
	const mib64 = int64(64) << 20
	const floor256M = int64(256) << 20
	raw := max(*rssBytes*3/2, floor256M)
	suggested := ((raw + mib64 - 1) / mib64) * mib64
	if suggested >= *reserveBytes {
		return ""
	}
	return runner.FormatConfineMegabytes(suggested)
}

func topWasteHighlight(record runner.ConfineRecord, reserve topReserve, rss *int64) bool {
	if record.Worker || reserve.State != topReserveSet || reserve.Bytes < 512<<20 {
		return false
	}
	if record.AgeSeconds == nil || *record.AgeSeconds < 120 {
		return false
	}
	if rss == nil || *rss < 0 {
		return false
	}
	return *rss < reserve.Bytes/4
}

func topInspectorText(record runner.ConfineRecord, reserve topReserve, marks map[string]string, workerCount int, queued bool) string {
	owner := strings.TrimSpace(record.Owner)
	if owner == "" {
		owner = runner.ConfineUnknownOwner
	}
	tier := "unevaluated"
	if marks != nil {
		tier = runner.SessionTierMedium.String()
		if _, _, _, parsedOwner, ok := runner.ParseConfineScopeID(record.ScopeID); ok && parsedOwner != "" {
			if marked := marks[parsedOwner]; marked != "" {
				tier = marked
			}
		} else if marked := marks[owner]; marked != "" {
			tier = marked
		}
	}
	pinText := "same"
	if record.PinBytes != nil {
		pinText = runner.FormatConfineMegabytes(*record.PinBytes)
	}
	capText := "unevaluated"
	if record.Cap != nil {
		if capBytes, err := strconv.ParseInt(strings.TrimSpace(*record.Cap), 10, 64); err == nil && capBytes >= 0 {
			capText = runner.FormatConfineMegabytes(capBytes)
		} else {
			capText = topPrintable(*record.Cap)
		}
	}
	blocked := "none"
	if len(record.BlockedBy) > 0 {
		blocked = strings.Join(record.BlockedBy, ",")
	}
	laneWait := "none"
	if record.LaneWait != "" {
		laneWait = record.LaneWait
	}
	cwdText := "unevaluated"
	if record.Cwd != nil {
		cwdText = topPrintable(*record.Cwd)
	}
	cmdText := "unevaluated"
	if record.Command != nil {
		cmdText = topPrintable(*record.Command)
	}
	flags := fmt.Sprintf("service=%t small=%t auto_resized=%t", record.Service, record.Small, record.AutoResized)
	if workerCount > 0 {
		flags += fmt.Sprintf(" workers=%d", workerCount)
	}
	queueLine := fmt.Sprintf("blocked_by=%s lane_wait=%s", blocked, laneWait)
	if record.HeldByHead {
		queueLine += " held_by_head=true"
	}
	return strings.Join([]string{
		"scope_id: " + topPrintable(record.ScopeID),
		fmt.Sprintf("owner: %s  tier: %s  pid: %s  age: %s", topPrintable(owner), tier, confineNum(record.SupervisorPID), topAgeCell(record.AgeSeconds)),
		topEstimateText(record, queued),
		fmt.Sprintf("booked: %s  pin: %s  cap: %s  rss: %s  peak: %s", reserve.String(), pinText, capText, topRAMCell(record.RSSBytes), topRAMCell(record.PeakRSS)),
		"flags: " + flags,
		"queue: " + queueLine,
		"cwd: " + cwdText,
		"command: " + cmdText,
	}, "\n")
}

func topRecordMatchesFilter(record runner.ConfineRecord, needleLower string) bool {
	if needleLower == "" {
		return true
	}
	for _, field := range []string{record.Name, record.Owner, record.ScopeID} {
		if strings.Contains(strings.ToLower(field), needleLower) {
			return true
		}
	}
	if record.Command != nil && strings.Contains(strings.ToLower(*record.Command), needleLower) {
		return true
	}
	if record.Cwd != nil && strings.Contains(strings.ToLower(*record.Cwd), needleLower) {
		return true
	}
	return false
}

func topCompareOptionalInt64Desc(a, b *int64) int {
	aOK := a != nil && *a >= 0
	bOK := b != nil && *b >= 0
	var av, bv int64
	if aOK {
		av = *a
	}
	if bOK {
		bv = *b
	}
	return topCompareFlagInt64Desc(aOK, av, bOK, bv)
}

func topCompareReserveDesc(a, b topReserve) int {
	return topCompareFlagInt64Desc(a.State == topReserveSet, a.Bytes, b.State == topReserveSet, b.Bytes)
}

func topCompareFlagInt64Desc(aOK bool, a int64, bOK bool, b int64) int {
	if aOK != bOK {
		if aOK {
			return -1
		}
		return 1
	}
	if !aOK {
		return 0
	}
	if a > b {
		return -1
	}
	if a < b {
		return 1
	}
	return 0
}

type topSessionRollupItem struct {
	row     tableRow
	records []runner.ConfineRecord
}

func (item topSessionRollupItem) matches(needleLower string) bool {
	if strings.Contains(strings.ToLower(item.row.SessionOwner), needleLower) ||
		strings.Contains(strings.ToLower(item.row.Cells[0]), needleLower) {
		return true
	}
	for _, record := range item.records {
		if topRecordMatchesFilter(record, needleLower) {
			return true
		}
	}
	return false
}

func topSessionOwnerKey(record runner.ConfineRecord) string {
	if _, _, _, parsed, ok := runner.ParseConfineScopeID(record.ScopeID); ok && parsed != "" && parsed != runner.ConfineUnknownOwner {
		return parsed
	}
	owner := strings.TrimSpace(record.Owner)
	if owner != "" && owner != runner.ConfineUnknownOwner {
		return owner
	}
	return ""
}

func topSessionOwnerDisplay(owner string) string {
	short, session := runner.ShortConfineSessionOwner(owner)
	switch {
	case owner == "":
		return "unknown"
	case isWorktreeHash(owner):
		return owner[:8]
	case session:
		return short
	default:
		return owner
	}
}

func topSessionRollupRows(result runner.ConfineListResult, previous, current topCPUSample, delta topCPUDelta, marks map[string]string) []topSessionRollupItem {
	type acc struct {
		owner       string
		running     int
		queued      int
		booked      int64
		bookedKnown bool
		rss         int64
		rssKnown    bool
		waste       int64
		wasteKnown  bool
		cpu         int64
		cpuKnown    bool
		records     []runner.ConfineRecord
	}
	byOwner := make(map[string]*acc)
	ensure := func(owner string) *acc {
		entry, ok := byOwner[owner]
		if !ok {
			entry = &acc{owner: owner}
			byOwner[owner] = entry
		}
		return entry
	}
	for _, record := range result.Scopes {
		entry := ensure(topSessionOwnerKey(record))
		entry.running++
		entry.records = append(entry.records, record)
		if record.ReserveBytes != nil && *record.ReserveBytes >= 0 {
			entry.booked += *record.ReserveBytes
			entry.bookedKnown = true
		}
		if record.RSSBytes != nil && *record.RSSBytes >= 0 {
			entry.rss += *record.RSSBytes
			entry.rssKnown = true
		}
		if record.ReserveBytes != nil && *record.ReserveBytes >= 0 && record.RSSBytes != nil && *record.RSSBytes >= 0 {
			entry.waste += max(*record.ReserveBytes-*record.RSSBytes, 0)
			entry.wasteKnown = true
		}
		if rate, ok := topScopeCPURate(previous, current, delta, record.ScopeID); ok {
			entry.cpu += rate
			entry.cpuKnown = true
		}
	}
	for _, record := range result.Queued {
		entry := ensure(topSessionOwnerKey(record))
		entry.queued++
		entry.records = append(entry.records, record)
	}

	entries := make([]*acc, 0, len(byOwner))
	for _, entry := range byOwner {
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b *acc) int {
		if cmp := topCompareFlagInt64Desc(a.bookedKnown || a.running == 0, a.booked, b.bookedKnown || b.running == 0, b.booked); cmp != 0 {
			return cmp
		}
		if a.running != b.running {
			return b.running - a.running
		}
		if a.queued != b.queued {
			return b.queued - a.queued
		}
		return strings.Compare(topSessionOwnerDisplay(a.owner), topSessionOwnerDisplay(b.owner))
	})

	items := make([]topSessionRollupItem, 0, len(entries))
	for _, entry := range entries {
		display := topSessionOwnerDisplay(entry.owner)
		tier := "unevaluated"
		if result.SessionTiers != nil {
			if entry.owner == "" {
				tier = "—"
			} else if t := marks[entry.owner]; t != "" {
				tier = t
			} else {
				tier = runner.SessionTierMedium.String()
			}
		}
		bookedCell := "unevaluated"
		if entry.bookedKnown || entry.running == 0 {
			bookedCell = runner.FormatConfineMegabytes(entry.booked)
		}
		rssCell := "unevaluated"
		if entry.rssKnown || entry.running == 0 {
			rssCell = runner.FormatConfineMegabytes(entry.rss)
		}
		wasteCell := "unevaluated"
		if entry.wasteKnown || entry.running == 0 {
			wasteCell = runner.FormatConfineMegabytes(entry.waste)
		}
		cpuCell := "unevaluated"
		if delta.OK && (entry.cpuKnown || entry.running == 0) {
			cpuCell = topFormatCores(entry.cpu)
		}
		id := "session:unknown"
		if entry.owner != "" {
			id = "session:" + entry.owner
		}
		inspector := strings.Join([]string{
			"session: " + display,
			"owner: " + entry.owner + "  tier: " + tier,
			fmt.Sprintf("running: %d  queued: %d", entry.running, entry.queued),
			fmt.Sprintf("booked: %s  rss: %s  waste: %s  cpu: %s", bookedCell, rssCell, wasteCell, cpuCell),
		}, "\n")
		items = append(items, topSessionRollupItem{
			records: entry.records,
			row: tableRow{
				ID:            id,
				SessionOwner:  entry.owner,
				InspectorText: inspector,
				Cells: []string{
					display, tier, strconv.Itoa(entry.running), strconv.Itoa(entry.queued),
					bookedCell, rssCell, wasteCell, cpuCell,
				},
			},
		})
	}
	return items
}

func topFooterWithState(result runner.ConfineListResult, tick topTick, shown, total int) string {
	var badges []string
	if tick.Paused {
		badges = append(badges, "[PAUSED]")
	}
	if tick.SessionRollup {
		badges = append(badges, "sessions")
	} else if tick.SortMode != "" && tick.SortMode != topSortSlot {
		badges = append(badges, "sort:"+string(tick.SortMode))
	}
	if tick.SessionOnly != "" {
		badges = append(badges, "only the jobs of "+tick.SessionOnlyName)
	}
	if tick.FilterText != "" {
		badges = append(badges, fmt.Sprintf("filter:%q showing %d of %d", tick.FilterText, shown, total))
	}
	base := topFooter(result)
	if len(badges) == 0 {
		return base
	}
	if base == "" {
		return strings.Join(badges, " | ")
	}
	return strings.Join(badges, " | ") + " | " + base
}
