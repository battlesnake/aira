package main

// AIRA-127. `aira top` — a live process/reservation view of aira.slice with a
// colour-coded system-RAM bar.
//
// Everything in this file is a PURE viewmodel over one `confine --list` reply
// (runner.ConfineListResult) plus the system/slice frame the same reply now
// carries. It reads no cgroup file, no /proc, and no clock: the daemon is the
// single source of truth for every number here, exactly as the ticket requires,
// and that is also what makes the whole view testable without a terminal.
//
// The one piece of STATE is the slot table, and it lives in the controller
// (tuiState.TopSlots) rather than here, because a slot must survive across
// refresh ticks. This file only computes the next table from the previous one.

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"aira/internal/runner"

	"github.com/rivo/tview"
)

// topSlotFree is the free marker in a slot table. A slot holds a scope id for
// the whole life of that reservation and this empty string in between.
const topSlotFree = ""

// topScopelessSlot is the pseudo-slot of the aggregate scope-less-reservation
// region. Negative on purpose: it can never collide with a real slot index, and
// topSlotColour maps it to its own colour rather than into the slot table.
const topScopelessSlot = -1

// assignTopSlots is requirement 7 in one function: STABLE ORDERING.
//
// Given the previous slot table and the scope ids that are live NOW, it returns
// the next table under three rules, in this order:
//
//  1. A scope that is still live KEEPS its slot. Nothing re-sorts by size, age,
//     or remaining time — the reshuffling the owner explicitly ruled out.
//  2. A scope that has gone FREES its slot, leaving a hole. The entries after it
//     do not move up: reflowing them would change the colour and position of
//     rows that did not change at all.
//  3. A scope that is NEW takes the LOWEST free slot, and appends only when the
//     table is full. So a freed slot is reused by a LATER admission, which is
//     the only thing that may ever reuse it.
//
// New ids are consumed in the order given. The daemon sorts Scopes by scope id,
// so two ids appearing in the same tick get slots deterministically rather than
// by map order.
//
// Trailing free slots are trimmed. That moves nothing — only empties past the
// last live entry go — and it keeps a long-running session's table from growing
// once per job for the life of the process.
func assignTopSlots(previous []string, live []string) []string {
	next := append([]string(nil), previous...)
	held := make(map[string]bool, len(next))
	for index, occupant := range next {
		if occupant == topSlotFree {
			continue
		}
		if containsString(live, occupant) {
			held[occupant] = true
			continue
		}
		next[index] = topSlotFree
	}
	for _, id := range live {
		if id == topSlotFree || held[id] {
			continue
		}
		held[id] = true
		placed := false
		for index := range next {
			if next[index] == topSlotFree {
				next[index] = id
				placed = true
				break
			}
		}
		if !placed {
			next = append(next, id)
		}
	}
	for len(next) > 0 && next[len(next)-1] == topSlotFree {
		next = next[:len(next)-1]
	}
	return next
}

// topReserve is one scope's claim on the slice, kept as a two-state value rather
// than a bare int64 so an unestablished reserve can never be drawn as a
// zero-width region beside a real one.
type topReserve struct {
	Bytes int64
	// State is "set" or "unevaluated".
	State string
}

const (
	topReserveSet         = "set"
	topReserveUnevaluated = "unevaluated"
)

// topReserveFor reads a scope's claim on the slice from the per-scope reserve the
// daemon's admission ledger publishes for it (AIRA-191/AIRA-192).
//
// It used to read the scope's memory.max instead, on the AIRA-67-era assumption
// that "the cap IS the granted reserve". That assumption is FALSE for the largest
// cap population on the machine: a --delegate-ram scope's memory.max is an
// AIRA-15 containment ceiling wide enough for a whole framework's workers, not
// the pinned framework reserve the ledger charges it. Summing caps therefore drew
// ~93 GiB of claims on an 80 GiB machine while `confine --list`'s own line read
// 40 GiB granted of a 53 GiB ceiling — and fed that inflated total to
// bar.Overcommitted, firing OVER-SUBSCRIBED on a half-empty slice.
//
// There is deliberately NO fallback to Cap. An absent reserve means the daemon
// holds no admission record for this scope — it is unreachable, or the job
// predates its knowledge — and a cap is not evidence of a grant. Drawing one
// would be the original defect with a narrower blast radius, so this reports
// unevaluated and the bar names it in a note rather than inventing a width.
//
// The same source serves EVERY scope, delegate or not, so the cap-versus-reserve
// distinction is no longer a rendering concern at all. Where the two coincide —
// an ordinary confine job whose memory.max was written from its own grant, and
// which no dynamic re-charge has moved — the drawn result is what the cap-sourced
// bar produced.
//
// A "max" cap no longer has a state of its own here, and that is a deliberate
// narrowing rather than lost information: an uncapped scope with a grant is now
// DRAWN at its real reserve (the cap-sourced bar could only ever discard it), and
// one without a grant is unevaluated for the same reason every other unknown
// scope is. The cap itself remains on every `confine --list` row for a reader who
// wants it.
//
// ONE reading subtlety, worth knowing before it is mistaken for a bug: a
// --delegate-ram suite that takes per-test `aira confine-reserve` holds is charged
// in TWO places by design. The parent scope keeps its small pinned framework
// reserve (the ledger stops re-charging a scope whose children are charged
// separately), and the workers' memory is in the scope-less region at the end of
// the stack. So such a job's region can be far narrower than its RAM column, and
// the bar still totals the truth — drawing the parent at its own memory.current
// instead would count its children twice.
//
// covers: AIRA-192
func topReserveFor(record runner.ConfineRecord) topReserve {
	if record.ReserveBytes == nil || *record.ReserveBytes < 0 {
		return topReserve{State: topReserveUnevaluated}
	}
	return topReserve{Bytes: *record.ReserveBytes, State: topReserveSet}
}

// topReservationCell is a live row's RESERVATION cell: the ledger booking, and,
// when the daemon published the scope's granted reserve because the booking is
// below it (AIRA-324: a discounted pin, or a --resize), that pin beside it, so a
// discounted job shows what it is booked at AND its cap and neither is labelled
// as the other. The bar keeps drawing the booking only (AIRA-192).
func topReservationCell(record runner.ConfineRecord, reserve topReserve) string {
	cell := reserve.String()
	if reserve.State == topReserveSet && record.PinBytes != nil && *record.PinBytes > reserve.Bytes {
		cell += " (pin " + runner.FormatConfineMegabytes(*record.PinBytes) + ")"
	}
	// AIRA-361: a lease the small-job lane counts (AIRA-350). The daemon sets Small
	// only while the lane is on, so a lane-off listing marks nothing.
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
	// topRegionScope is one slotted reservation, stacked from the LEFT.
	topRegionScope topBarRegionKind = iota + 1
	// topRegionScopeless is the slice's own claim that belongs to NO listed scope,
	// and so has no row of its own. On the RAM bar that is the aggregate of
	// admissions which create no cgroup scope (`aira confine-reserve` per-test
	// holds, `aira run`); on the CPU bar it is the slice's CPU time minus the sum
	// of the drawn scopes' — the daemon itself, and anything in the slice outside
	// a confine scope. Either way the bar carries it as one labelled region at the
	// end of the stack rather than silently omitting it and understating what the
	// slice has taken.
	topRegionScopeless
	// topRegionFree is the GAP: system RAM claimed by neither the slice nor the
	// rest of the machine. Requirement 5's whole point.
	topRegionFree
	// topRegionOutside is memory used by the rest of the system, anchored to the
	// bar's RIGHT edge.
	topRegionOutside
)

// topBarRegion is one painted span of the bar, in the bar's own QUANTITY unit.
// Columns are derived from these by topBarCells, so the model can be asserted
// without a terminal.
//
// AIRA-137 made the quantity abstract. It used to be named in bytes because RAM
// was the only bar; a CPU bar is the same stack-from-left / right-anchored-grey
// / total-capacity shape over a different unit, and the geometry, the z-order,
// the marker overlay and the rounding rules are unit-blind. The unit is carried
// once, on the bar (topBar.Kind), and every quantity below is in it: BYTES for a
// RAM bar, MICRO-CORES for a CPU bar (topCPUMicroCores — 1e6 is one core's worth
// of CPU time per unit wall-clock). Integers throughout, so the exact-offset
// arithmetic that keeps adjacent regions abutting is unchanged.
type topBarRegion struct {
	Kind   topBarRegionKind
	Slot   int
	Label  string
	Colour string
	Start  int64
	Size   int64

	// AIRA-135. A scope region is drawn in ONE slot colour throughout; the split
	// between the part of the reservation that is live-used right now and the
	// remainder, which is reserved and idle, is drawn by BLOCK CHARACTER rather
	// than by a second colour shade: a solid full block for the used part and a
	// lighter shaded block, in the SAME colour, for the idle remainder (the
	// glyphs live in tui.go's topBarGlyph). Size above is unchanged and still the
	// whole RESERVATION, so where the NEXT region starts cannot move: the split is
	// strictly internal to this span.
	//
	// A single colour is the whole point of the block-character scheme: two
	// shades of the same hue read as two separate bars, and an operator cannot
	// tell one job's dark half from the next job's bright half. One colour +
	// solid/shaded glyphs keeps each job unmistakably one span.
	//
	// UsedKnown is the honesty bit. RSSBytes is a nil-able live cgroup reading,
	// and a region whose usage was never established draws NEITHER a solid nor a
	// shaded fill — both now carry a definite meaning (used, idle) that would be a
	// fabricated 0%- or 100%-used claim — but a distinct "usage unevaluated" glyph
	// instead. Used is meaningless unless UsedKnown.
	//
	// Used is already CLAMPED to Size at construction. memory.current can
	// transiently exceed memory.max (the monitoring-lag overshoot just before an
	// OOM fires), and an unclamped used span would bleed its solid fill into the
	// neighbouring slot's region and mis-attribute it. Clamped over-use therefore
	// draws the whole span solid — an honest "using at least its whole charge".
	//
	// The CPU bar draws no split at all: a CPU rate has no "reserved but idle"
	// remainder, because there is no per-job CPU reservation to be idle against.
	// Its scope regions leave UsedKnown false, and topBarCells only reads the
	// used/idle/unknown split for a RAM bar, so every CPU span is painted solid.
	Used      int64
	UsedKnown bool

	// AIRA-241. Peak/PeakKnown carry the THIRD tier: the task's own high-water
	// mark, drawn as a mostly-solid band between Used and the region's own
	// quota (Size). Same honesty contract as Used/UsedKnown above -- a nil
	// PeakRSS reports PeakKnown=false and the region draws NO such band at
	// all, degrading exactly to the two-tier fill; a real reading is never
	// invented from Used, and is CLAMPED into [Used, Size] by topPeakWithin so
	// the band can never invert (read below current) or bleed past this
	// region's right edge into the next slot's colour.
	Peak      int64
	PeakKnown bool
}

// topBarMarker is a limit tick drawn over the bar, positioned at At in the bar's
// own quantity unit.
type topBarMarker struct {
	Name  string
	Label string
	At    int64
}

const (
	topMarkerSoft    = "soft"
	topMarkerHard    = "hard"
	topMarkerCeiling = "ceiling"
)

// topBarKind names WHICH resource a bar measures, and with it the unit every
// quantity on that bar is in and the words the renderer puts under it.
//
// It is deliberately ONE discriminator rather than a formatter function plus a
// pile of booleans: the bar model stays a plain comparable value that a test can
// assert on whole, and the two bars cannot drift into two divergent rendering
// paths — which is exactly the duplication AIRA-137 exists to avoid.
type topBarKind string

const (
	topBarRAM  topBarKind = "ram"
	topBarCPU  topBarKind = "cpu"
	topBarVRAM topBarKind = "vram"
)

// topBar is the whole bar as a model: total capacity, the regions that fill it,
// and the limit markers over it. Quantities are in the unit Kind names — bytes
// for RAM, micro-cores for CPU.
//
// Evaluated is fail-closed. A bar whose total capacity could not be established
// is NOT drawn as an empty bar — an empty bar states that the machine is idle,
// which is a fabricated fact. It reports Reason instead.
type topBar struct {
	Kind      topBarKind
	Evaluated bool
	Reason    string
	// Total is the bar's full width as a quantity: total system RAM, or
	// core-count worth of CPU time.
	Total   int64
	Regions []topBarRegion
	Markers []topBarMarker
	// Claimed is the width of the left-hand stack: the sum of the drawn
	// per-job spans, scope-less aggregate included.
	Claimed int64
	// Outside is system-wide usage minus the slice's own, the right-anchored grey.
	Outside      int64
	OutsideKnown bool
	// TotalIsBudget marks a VRAM bar whose Total is the configured admission
	// budget rather than a measured card size (AIRA-274: no card reading), so the
	// legend calls the width a "budget" and never a "total".
	TotalIsBudget bool
	// Free is the gap between the two, floored at zero.
	Free int64
	// Overcommitted records that the claim and the outside usage together exceed
	// the total — a real state on a slice with an over-subscription allowance, and
	// one the bar must name rather than paper over by shrinking a region.
	Overcommitted bool
	// Notes name every scope the bar could NOT draw, so a stack that is narrower
	// than the slice's real claim is never read as an idle slice.
	Notes []string
	// Lane is the RAM bar's small-job lane gauge (AIRA-361, topLaneLine), drawn
	// in the panel title; empty while the lane is off.
	Lane string
}

// topFormatQuantity renders one of a bar's quantities in that bar's own unit. It
// is the single place the two units are spelled out, so a legend, a marker and a
// table cell describing the same bar can never disagree about what its numbers
// mean.
func topFormatQuantity(kind topBarKind, value int64) string {
	if kind == topBarCPU {
		return topFormatCores(value) + " cores"
	}
	return runner.FormatConfineMegabytes(value)
}

// topCPUMicroCores is one core's worth of CPU time per unit wall-clock, as an
// integer quantity. CPU rates are carried in micro-cores rather than as float64
// so the bar's geometry stays the same exact integer arithmetic the RAM bar
// uses: adjacent regions abut by construction and no rounding can make the stack
// drift wider or narrower than the quantity it stands for.
//
// Micro, not milli: a job pinned to a thousandth of a core is not interesting,
// but the SUM over many small jobs is, and truncating each to a milli-core would
// lose up to a milli-core per job out of the slice's total.
const topCPUMicroCores = 1_000_000

// topFormatCores renders a micro-core quantity as cores to two decimal places.
// Two, because one is not enough to tell an idle job from a lightly busy one and
// three is precision this sampling does not have.
func topFormatCores(value int64) string {
	if value < 0 {
		value = 0
	}
	return strconv.FormatFloat(float64(value)/float64(topCPUMicroCores), 'f', 2, 64)
}

// topTick is the whole of `aira top`'s cross-tick state, and the reason this
// file needs any state at all.
//
// Slots is AIRA-127's stable slot table. CPU is AIRA-137's previous CPU sample,
// and it is state for a structural reason rather than a convenience: cgroup
// cpu.stat publishes only CUMULATIVE counters, so there is no such thing as a
// live CPU percentage to read. A rate is a difference between two samples over
// the wall-clock between them — exactly what top(1) and htop do — and the only
// place two consecutive samples exist is here, between ticks.
//
// ShowCwd (AIRA-276) is which text the last column carries: false is the wrapped
// command (COMMAND), true is the directory it was launched from (DIRECTORY). It
// lives here because it is operator-chosen view state that must survive the tick
// that rebuilds the model, exactly as the slot table does.
type topTick struct {
	Slots   []string
	CPU     topCPUSample
	ShowCwd bool
}

// topCPUSample is one tick's CPU counters plus the SERVER's instant for them.
//
// Every counter carries its own known bit, or is simply absent from Scopes,
// because zero is a legal cumulative value: a scope that has genuinely burned no
// CPU publishes usage_usec 0, and folding "unreadable" into that would turn an
// unreadable job into an idle one on screen.
//
// UnixNano is the daemon's own read instant, not this client's tick time. The
// difference matters at the precision a rate needs: fetch, decode, slot and
// render latency skews a client-side clock by tens of milliseconds against a
// one-second tick, which is a percent-level error on every rate derived from it,
// and it varies with how busy the machine is — so the error would be largest
// exactly when the reading matters most.
type topCPUSample struct {
	UnixNano    int64
	System      int64
	SystemKnown bool
	Slice       int64
	SliceKnown  bool
	// Scopes holds only ESTABLISHED per-scope counters, keyed by scope id.
	// Absence is "not established", never zero.
	Scopes map[string]int64
}

// cloneTopTick deep-copies the cross-tick state for the reducer's
// copy-on-transition discipline. The Scopes map is the reason it exists: a
// shallow copy would leave two states sharing one map, and the reducer's whole
// contract is that a transition cannot mutate the state it was handed.
func cloneTopTick(tick topTick) topTick {
	next := topTick{Slots: append([]string(nil), tick.Slots...), CPU: tick.CPU, ShowCwd: tick.ShowCwd}
	if tick.CPU.Scopes == nil {
		return next
	}
	scopes := make(map[string]int64, len(tick.CPU.Scopes))
	for id, usec := range tick.CPU.Scopes {
		scopes[id] = usec
	}
	next.CPU.Scopes = scopes
	return next
}

// topCPUMinSampleNanos and topCPUMaxSampleNanos bound the wall-clock interval a
// rate may be computed over. Outside them the rate is UNEVALUATED — never
// clamped, never zero.
//
// The minimum guards the divide-by-near-zero. Two ticks can land back to back:
// the reducer's self-sustaining tick is only one-in-flight-at-a-time, but a
// manual `r` refresh, a mutation-driven invalidation, or a panel re-entry can
// each deliver a second result immediately after one. With a millisecond
// between samples, a single scheduler tick's worth of accounting (the kernel
// charges cpu.stat in ~4ms quanta) divides out to hundreds of cores. 250ms is
// comfortably above that quantisation and comfortably below the refresh
// interval, so no ordinary tick is ever rejected by it.
//
// The maximum guards STALENESS. The top tick stops when the operator leaves the
// view and resumes when they return, so a previous sample can be minutes old;
// the difference across it is a true average over those minutes, but it is
// labelled as current load, and a 10-minute average presented as "now" is a
// misreading this view would be inviting. Past the bound the honest answer is
// that there is no current rate yet — one refresh later there is.
const (
	topCPUMinSampleNanos = int64(250 * time.Millisecond)
	topCPUMaxSampleNanos = int64(30 * time.Second)
)

// topCPUDelta is the wall-clock interval between two samples, or the reason
// there is no usable one.
type topCPUDelta struct {
	Nanos  int64
	OK     bool
	Reason string
}

// topCPUDeltaBetween establishes the interval ONCE per tick, so every rate on
// the view — each job's, the slice's, the machine's — is divided by the same
// number and the parts cannot fail to add up to the whole.
func topCPUDeltaBetween(previous, current topCPUSample) topCPUDelta {
	if previous.UnixNano <= 0 || current.UnixNano <= 0 {
		return topCPUDelta{Reason: "CPU is a rate: it needs two samples, and this is the first"}
	}
	nanos := current.UnixNano - previous.UnixNano
	if nanos < topCPUMinSampleNanos {
		// Includes the negative case: a server clock that stepped backwards
		// between ticks establishes no interval at all.
		return topCPUDelta{Reason: "two samples arrived too close together to establish a rate"}
	}
	if nanos > topCPUMaxSampleNanos {
		return topCPUDelta{Reason: "the previous sample is too old to describe current load"}
	}
	return topCPUDelta{Nanos: nanos, OK: true}
}

// topCPURate turns two cumulative microsecond counters into micro-cores over the
// interval, and is the one place the three honesty rules live.
//
// A counter LOWER than its own previous sample is unevaluated, never clamped to
// zero. It means something happened that this view cannot account for — a cgroup
// counter reset, a scope id reused by a different cgroup, a clock or accounting
// anomaly — and clamping would render every one of those as a peacefully idle
// job, which is the one reading that hides the anomaly instead of showing it.
//
// An unusable interval (see topCPUDelta) is unevaluated for the same reason.
//
// The arithmetic goes through float64 deliberately: delta-usec × 1e9 overflows
// int64 for a long interval on a wide machine, and float64 has 53 bits of
// mantissa against counters that would need ~285 years of one core to reach it.
func topCPURate(delta topCPUDelta, previous, current int64) (int64, bool) {
	if !delta.OK || current < previous {
		return 0, false
	}
	// usec of CPU time × 1000 = nanoseconds of CPU time; over nanoseconds of wall
	// clock that is cores, and × topCPUMicroCores that is micro-cores.
	cores := float64(current-previous) * 1000 / float64(delta.Nanos)
	return int64(cores * topCPUMicroCores), true
}

// topCPUSampleFrom extracts this tick's counters from the reply. Absent or
// unknown readings simply do not appear, which is what makes the next tick's
// rate for them unevaluated rather than fabricated.
func topCPUSampleFrom(result runner.ConfineListResult) topCPUSample {
	sample := topCPUSample{Scopes: make(map[string]int64, len(result.Scopes))}
	if reserve := result.SliceReserve; reserve != nil {
		sample.UnixNano = reserve.CPUSampleUnixNano
		sample.System, sample.SystemKnown = reserve.SystemCPUUsageUsec, reserve.SystemCPUKnown
		sample.Slice, sample.SliceKnown = reserve.SliceCPUUsageUsec, reserve.SliceCPUKnown
	}
	for _, record := range result.Scopes {
		if record.ScopeID == "" || record.CPUUsageUsec == nil {
			continue
		}
		sample.Scopes[record.ScopeID] = *record.CPUUsageUsec
	}
	return sample
}

// topScopeCPURate is one job's rate across the two samples. A scope missing from
// EITHER sample has no rate: the first tick it is ever seen, and any tick whose
// reading failed, both report unevaluated rather than a fabricated zero.
func topScopeCPURate(previous, current topCPUSample, delta topCPUDelta, scopeID string) (int64, bool) {
	before, hadBefore := previous.Scopes[scopeID]
	now, hasNow := current.Scopes[scopeID]
	if !hadBefore || !hasNow {
		return 0, false
	}
	return topCPURate(delta, before, now)
}

// topCPUCell renders a job's rate for the table, in the SAME unit the CPU bar's
// legend prints so the two views read as one measurement.
func topCPUCell(microCores int64, known bool) string {
	if !known {
		return "unevaluated"
	}
	return topFormatCores(microCores)
}

// topRAMCell renders a job's live memory.current for the table. AIRA-135 moved
// this reading into the bar's used/idle split and dropped the column; AIRA-137
// puts the column back beside RESERVATION, because the split answers "what
// fraction of its grant is it using" and the number answers "how much is that",
// and an operator sizing a cap needs the second one too.
//
// nil is "unevaluated", never a blank or a zero: a scope whose memory.current
// could not be read is not a scope using no memory.
func topRAMCell(rss *int64) string {
	if rss == nil || *rss < 0 {
		return "unevaluated"
	}
	return runner.FormatConfineMegabytes(*rss)
}

// topVRAMCell renders a scope's declared VRAM reservation for the table (AIRA-269).
// nil is "unevaluated" — the daemon holds no admission record for this scope. 0 is
// the POSITIVE fact "declared no VRAM / not a GPU job" and renders "—", never a
// drawn zero and never conflated with unevaluated.
func topVRAMCell(vram *int64) string {
	if vram == nil {
		return "unevaluated"
	}
	if *vram <= 0 {
		return "—"
	}
	return runner.FormatConfineMegabytes(*vram)
}

// topAgeCell renders a job's age for the table. AIRA-135 dropped this column in
// the same trim that removed the OWNER/SCOPE-ID hex; the owner asked for it back,
// so it returns in the COMPACT form below rather than the wide Go-duration string
// `confine --list` still prints (confineAge, main.go) — a narrow age column is
// what the width trim was actually protecting.
//
// nil (or a negative reading) is "unevaluated", never "0s": a scope whose age
// could not be read (confine_manage marks it in UnevaluatedFields) is not a
// zero-second-old scope.
func topAgeCell(seconds *int64) string {
	if seconds == nil || *seconds < 0 {
		return "unevaluated"
	}
	return formatConfineAgeShort(*seconds)
}

// formatConfineAgeShort renders a non-negative second count as at most TWO
// unit-fields: the most-significant NON-ZERO unit and the next unit BELOW it,
// where the second field is omitted when it is zero (owner rule, 2026-09-13):
//
//	93784s (1d2h3m4s) -> "1d2h"      86700s (1d0h5m)  -> "1d"   (next unit zero)
//	  7204s (2h0m4s)  -> "2h"          7384s (2h3m4s)  -> "2h3m"
//	   184s (3m4s)    -> "3m4s"          45s            -> "45s"
//	     0s           -> "0s"
//
// Days are computed here because time.Duration.String() has no day unit (it caps
// at hours), so it could not produce the owner's "1d2h" example on its own.
func formatConfineAgeShort(seconds int64) string {
	const (
		perDay    = 24 * 60 * 60
		perHour   = 60 * 60
		perMinute = 60
	)
	units := []struct {
		value  int64
		symbol string
	}{
		{seconds / perDay, "d"},
		{(seconds % perDay) / perHour, "h"},
		{(seconds % perHour) / perMinute, "m"},
		{seconds % perMinute, "s"},
	}
	// The most-significant non-zero unit; falls through to seconds (the last
	// index) when every unit is zero, so a brand-new scope reads "0s".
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

// topViewModel builds the whole view: the cross-tick state for the next tick,
// the process rows in slot order, and both bars.
//
// previous is the state from the last tick; the returned value replaces it.
func topViewModel(previous topTick, result runner.ConfineListResult) (panelModel, topTick) {
	// AIRA-135's column set plus AIRA-137's two live-usage columns. The raw OWNER
	// and SCOPE-ID columns stay gone because they rendered as long meaningless hex
	// that crowded every useful column off a normal terminal — tview sizes columns
	// greedily left to right and clamps whatever no longer fits, which is why
	// RESERVE was arriving truncated. AIRA-265 adds a narrow SESSION column that
	// brings the identity back WITHOUT the hex (topSessionCell): a human-friendly
	// AIRA_CONFINE_OWNER is shown as-is, else the tmux window the job was launched
	// from (AIRA-277), else a worktree hash or a Claude Code session id (AIRA-313)
	// as a short prefix. RAM sits
	// beside RESERVATION because the pair is one question ("how much of its grant is
	// it using, and how much is that"), and CPU beside it because the two live
	// readings belong together. COMMAND is last on purpose: it is the one cell with
	// no bound on its natural width, so it absorbs the clamp instead of imposing it;
	// SESSION goes just before it. AIRA-276: that last column is COMMAND or, when
	// the operator has toggled it, DIRECTORY — the two are the same kind of cell
	// (an unbounded untrusted string from the supervisor), so the swap keeps the
	// column last and changes nothing about the layout.
	lastHeader := "COMMAND"
	if previous.ShowCwd {
		lastHeader = "DIRECTORY"
	}
	model := panelModel{Headers: []string{"SLOT", "NAME", "PID", "LIVE", "AGE", "RESERVATION", "RAM", "CPU CORES", "VRAM", "SESSION", lastHeader}}
	if result.Verdict == "unevaluated" {
		reason := strings.TrimSpace(result.Reason)
		if reason == "" {
			reason = "the daemon could not enumerate the slice"
		}
		model.Bar = &topBar{Kind: topBarRAM, Reason: "confine list unevaluated: " + reason}
		model.CPUBar = &topBar{Kind: topBarCPU, Reason: "confine list unevaluated: " + reason}
		model.VRAMBar = &topBar{Kind: topBarVRAM, Reason: "confine list unevaluated: " + reason}
		model.Footer = "UNEVALUATED: " + reason
		// The cross-tick state is carried FORWARD unchanged. An unevaluated listing
		// is not evidence that anything exited, so freeing every slot on it would
		// recolour the whole view on a transient read failure — and dropping the CPU
		// sample would throw away a baseline the next good tick can still use, so
		// one failed read would cost two ticks of CPU rates instead of none.
		return model, previous
	}
	// AIRA-381. The session marks, keyed by full owner, for the SESSION cells.
	marks := topSessionTierMarks(result.SessionTiers)
	byID := make(map[string]runner.ConfineRecord, len(result.Scopes))
	live := make([]string, 0, len(result.Scopes))
	for _, record := range result.Scopes {
		if record.ScopeID == "" {
			continue
		}
		byID[record.ScopeID] = record
		live = append(live, record.ScopeID)
	}
	next := topTick{Slots: assignTopSlots(previous.Slots, live), CPU: topCPUSampleFrom(result), ShowCwd: previous.ShowCwd}
	// ONE interval for the whole tick, so a job's rate, the slice's and the
	// machine's are all divided by the same number and the parts add up to the
	// whole by construction rather than by coincidence.
	delta := topCPUDeltaBetween(previous.CPU, next.CPU)
	drawn := make([]topBarRegion, 0, len(next.Slots))
	cpuDrawn := make([]topBarRegion, 0, len(next.Slots))
	vramDrawn := make([]topBarRegion, 0, len(next.Slots))
	notes := make([]string, 0, 2)
	unevaluated := 0
	cpuUnevaluated := 0
	cpuClaimed := int64(0)
	offset := int64(0)
	vramOffset := int64(0)
	for slot, scopeID := range next.Slots {
		if scopeID == topSlotFree {
			continue
		}
		record, ok := byID[scopeID]
		if !ok {
			continue
		}
		reserve := topReserveFor(record)
		colour := topSlotColour(slot)
		rate, rateKnown := topScopeCPURate(previous.CPU, next.CPU, delta, scopeID)
		lastText := record.Command
		if previous.ShowCwd {
			lastText = record.Cwd
		}
		owner := record.Owner
		if owner == "" {
			owner = runner.ConfineUnknownOwner
		}
		model.Rows = append(model.Rows, tableRow{
			ID: scopeID, Colour: colour,
			// AIRA-312: what `e` (lower reserve) names on its mini-form and
			// confirmation, as of this tick.
			ConfirmText: fmt.Sprintf("%s (owner %s, current reserve %s, live usage %s)", record.Name, owner, reserve.String(), topRAMCell(record.RSSBytes)),
			KillText:    topKillText(record),
			Cells: []string{
				fmt.Sprint(slot), record.Name, confineNum(record.SupervisorPID),
				topLiveCell(record), topAgeCell(record.AgeSeconds), topReservationCell(record, reserve),
				topRAMCell(record.RSSBytes),
				topCPUCell(rate, rateKnown), topVRAMCell(record.VRAMBytes), topSessionCell(record) + topTierSuffix(record.ScopeID, marks), topUntrustedCell(lastText),
			},
		})
		if reserve.State == topReserveSet {
			region := topBarRegion{
				Kind: topRegionScope, Slot: slot, Label: record.Name, Colour: colour,
				Start: offset, Size: reserve.Bytes,
			}
			// AIRA-192. Size is the ledger's real charge for this job, so the solid
			// used sub-span is "how much of its reservation it is using" — the owner's
			// own statement of what this bar is for. topUsedWithin is unchanged: it
			// divides whatever Size it is handed, and only the source of Size moved.
			region.Used, region.UsedKnown = topUsedWithin(record.RSSBytes, reserve.Bytes)
			// AIRA-241. Mirrors the Used/UsedKnown line above, one reading later:
			// topPeakWithin is the ONE place the peak band's own edge cases live,
			// exactly as topUsedWithin is for the used/idle split.
			region.Peak, region.PeakKnown = topPeakWithin(record.PeakRSS, region.Used, reserve.Bytes)
			drawn = append(drawn, region)
			offset += reserve.Bytes
		} else {
			unevaluated++
		}
		// AIRA-269. The VRAM stack, from the SAME slot/colour, independent of the RAM
		// and CPU gates: only a scope with a positive declared --vram draws a span
		// (0 = "not a GPU job" and nil = unevaluated both draw nothing, so the stack
		// is exactly the GPU jobs). Painted solid, like CPU — a reservation has no
		// live-used sub-split here.
		if record.VRAMBytes != nil && *record.VRAMBytes > 0 {
			vramDrawn = append(vramDrawn, topBarRegion{
				Kind: topRegionScope, Slot: slot, Label: record.Name, Colour: colour,
				Start: vramOffset, Size: *record.VRAMBytes,
			})
			vramOffset += *record.VRAMBytes
		}
		// The CPU stack is built from the SAME slot in the SAME order with the SAME
		// colour, and is deliberately independent of the RAM stack's own gates: a
		// scope whose reserve the ledger cannot name has no RAM width to draw but a
		// perfectly real CPU rate, and dropping it from this bar because the other
		// bar could not place it would understate the slice's CPU.
		if !rateKnown {
			cpuUnevaluated++
			continue
		}
		cpuDrawn = append(cpuDrawn, topBarRegion{
			Kind: topRegionScope, Slot: slot, Label: record.Name, Colour: colour,
			Start: cpuClaimed, Size: rate,
		})
		cpuClaimed += rate
	}
	// AIRA-308. Queued jobs, AFTER every live row. They are appended here, after
	// the slot loop and with no bar contribution of any kind: a waiting job holds
	// no memory, CPU or VRAM, so drawing it in a bar would state a claim nothing
	// has. Nor do they pass through assignTopSlots, so a queued job taking a place
	// in the queue (or leaving it) cannot move a live row's slot or colour.
	for index, record := range result.Queued {
		model.Rows = append(model.Rows, topQueuedRow(record, previous.ShowCwd, index+1, marks))
	}
	// AIRA-192. ONE undrawn category now, because there is one reason: the daemon
	// published no reserve for that scope. The note says so rather than leaving an
	// operator to read a shorter stack as a quieter machine — the stack understates
	// the slice by exactly these jobs, and that is a fact to state, not to hide.
	if unevaluated > 0 {
		notes = append(notes, fmt.Sprintf("%d %s with an unevaluated reservation not drawn (the daemon holds no admission record for %s)",
			unevaluated, confinePlural(unevaluated, "scope", "scopes"), confinePlural(unevaluated, "it", "them")))
	}
	model.Bar = topBarFor(result.SliceReserve, drawn, offset, notes)
	model.Bar.Lane = topLaneLine(result.SliceReserve)
	model.CPUBar = topCPUBarFor(result.SliceReserve, previous.CPU, next.CPU, delta, cpuDrawn, cpuClaimed, cpuUnevaluated)
	model.VRAMBar = topVRAMBarFor(result.SliceReserve, vramDrawn, vramOffset)
	model.Footer = topFooter(result)
	return model, next
}

// topQueuedRow renders one job that is still waiting in the admission queue
// (AIRA-308). The column set is the live rows' own so the table stays one table;
// every cell a waiting job cannot have is "-" — a positive "holds nothing", which
// is neither the live rows' "unevaluated" (could not be read) nor a drawn zero.
//
// RESERVATION and VRAM show what the job ASKED for, marked "req" so a request is
// never read as a held charge. The LIVE column reads "pushed" for a job an
// operator pushed to the front (AIRA-309), which then holds every job behind it,
// and "high" for a job launched with `--priority high` (AIRA-340).
//
// ID is the scope id, the same id the row keeps once admitted, so a queued row is
// selectable (AIRA-309). It is marked Queued, and that ROW KIND is what keeps it
// from being any other action's target: an inline action targets live rows only
// unless it opts in to queued rows (inlineAction.QueuedRow), and `f` (push to
// front) is the only one that does. position is the row's 1-based place among
// the LISTED queued rows, which are in evaluation order; it undercounts the true
// queue position when scope-less reservations are queued ahead, so it is worded
// as the listed position.
func topQueuedRow(record runner.ConfineRecord, showCwd bool, position int, marks map[string]string) tableRow {
	lastText := record.Command
	if showCwd {
		lastText = record.Cwd
	}
	state := topQueuedState(record)
	return tableRow{
		ID: record.ScopeID, Queued: true, KillText: topKillText(record),
		ConfirmText: fmt.Sprintf("push %s (owner %s, requested %s, listed queue position %d) to the front of the admission queue",
			record.Name, record.Owner, topQueuedBytesCell(record.ReserveBytes, "0M req"), position),
		Colour: topColourQueued, Cells: []string{
			"-", record.Name, confineNum(record.SupervisorPID),
			state, topAgeCell(record.AgeSeconds), topQueuedBytesCell(record.ReserveBytes, "0M req"),
			"-", "-", topQueuedBytesCell(record.VRAMBytes, topVRAMCell(new(int64))), topSessionCell(record) + topTierSuffix(record.ScopeID, marks), topUntrustedCell(lastText),
		},
	}
}

// topQueuedState is a queued row's LIVE cell. "pushed" wins: a pushed job is
// ahead of every high one, and its freeze is the stronger fact. "high"
// (AIRA-340) marks a `--priority high` launch, so misuse of the flag is visible
// to every session watching the queue. The reason follows either, never
// instead of it ("high, ram"): AIRA-361's small-job lane verdict, then
// AIRA-370's wait diagnosis (topBlockedReason), the gate that finally held the
// job ("lane full, ram": the lane did not take it, then the walk found no
// RAM). An older daemon sends no diagnosis and gets AIRA-361's lane reason
// alone (topLaneReason, which also says "behind head"). A row with neither
// reads as plain "queued".
func topQueuedState(record runner.ConfineRecord) string {
	head := ""
	switch {
	case record.Pushed:
		head = "pushed"
	case record.Priority == runner.ConfinePriorityHigh:
		head = "high"
	}
	reason := topBlockedReason(record)
	switch lane := topLaneWord(record.LaneWait); {
	case reason == "":
		reason = topLaneReason(record)
	case lane != "":
		reason = lane + ", " + reason
	}
	switch {
	case head != "" && reason != "":
		return head + ", " + reason
	case head != "":
		return head
	case reason != "":
		return reason
	}
	return "queued"
}

// topBlockedWords is the LIVE cell's word for each AIRA-370 diagnosis token.
// "cpu slots", never "cpu": the token is the admission slot ledger, not load.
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

// topBlockedReason is which gate held a queued job in the daemon's last pass,
// in the daemon's own token order ("ram, ceiling cut, cpu slots"). A token
// this binary does not know names nothing rather than a guess; "" when the
// daemon sent none.
func topBlockedReason(record runner.ConfineRecord) string {
	var words []string
	for _, token := range record.BlockedBy {
		if word, ok := topBlockedWords[token]; ok {
			words = append(words, word)
		}
	}
	return strings.Join(words, ", ")
}

// topLaneReason is why the small-job lane did not take a queued job, in plain
// words, only when the daemon gave one: held behind the head first (a fit the
// head rule refused), as the confine wait line orders them (confineLaneNote),
// then the lane's own verdict. A token this binary does not know names nothing
// rather than a guess.
func topLaneReason(record runner.ConfineRecord) string {
	if record.HeldByHead {
		return "behind head"
	}
	return topLaneWord(record.LaneWait)
}

// topLaneWord is the lane's own verdict in plain words ("" for none or an
// unknown token). "no-room" comes only from a daemon older than AIRA-370.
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

// topLaneLine is the small-job lane's gauge (AIRA-350, shown by AIRA-361): used
// over capacity, how many small leases, and the per-job maximum. It rides in the
// RAM panel's TITLE (topRAMPanelTitle), so it costs none of the panel's interior
// rows and no honesty line can push it off. Empty while the lane is off (the
// daemon then sends no lane field at all), so a lane-off slice shows nothing
// rather than a fabricated "0M/0M". Used and the job count come from the same
// locked pass as GrantedBytes, so they are stated only when that is
// established; the capacity is configuration and stands regardless. Used can
// exceed the capacity, and the lane is then shut until it falls: both real
// figures are printed and the state named, never a clamp. The state comes
// FIRST and the static job maximum last, so a title clipped at a narrow width
// loses the least important part.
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
	effectiveCap := max(reserve.LaneCapacityBytes, reserve.LaneEffectiveCapacityBytes)
	state := ""
	if reserve.LaneUsedBytes > effectiveCap {
		state = "OVER, shut: "
	}
	return fmt.Sprintf("small-job lane %s%s/%s, %d %s%s", state,
		runner.FormatConfineMegabytes(reserve.LaneUsedBytes), runner.FormatConfineMegabytes(shownCap),
		reserve.LaneJobs, confinePlural(reserve.LaneJobs, "job", "jobs"), each)
}

// topQueuedBytesCell renders a REQUESTED byte count. nil is unevaluated (the
// daemon did not say); a request of zero renders as zeroText — "0M req" for a
// reserve, but for VRAM the live rows' own non-GPU glyph (topVRAMCell of 0), where
// "asked for no VRAM" is a fact about a non-GPU job and not something to print as
// a request.
func topQueuedBytesCell(value *int64, zeroText string) string {
	if value == nil || *value < 0 {
		return "unevaluated"
	}
	if *value == 0 {
		return zeroText
	}
	return runner.FormatConfineMegabytes(*value) + " req"
}

// topCPUBarFor assembles the CPU bar. It is the RAM bar's exact shape over a
// different unit — a left-hand stack of per-job spans, the slice's own unscoped
// remainder, the idle gap, and a right-anchored grey for the rest of the machine
// — and it fails closed the same way: without an established core count and a
// usable sample interval there is no bar, only a reason.
//
// The rest-of-system span is a ROOT-cgroup reading minus the SLICE's own, never
// a sum over the listed scopes, exactly as the RAM bar derives its grey from
// system-used minus slice-used.
func topCPUBarFor(reserve *runner.ConfineSliceReserve, previous, current topCPUSample, delta topCPUDelta,
	scopes []topBarRegion, claimed int64, unevaluatedScopes int) *topBar {
	bar := &topBar{Kind: topBarCPU, Regions: scopes, Claimed: claimed}
	if reserve == nil {
		bar.Reason = "no slice reserve in the confine listing (the daemon was unreachable, or the slice's CPU could not be read)"
		return bar
	}
	if reserve.Containment != "" {
		bar.Reason = "ci-shim mode: the host's root-cgroup CPU accounting is not namespaced to the container, so there is no machine-wide CPU frame to draw"
		return bar
	}
	if reserve.CPUCores <= 0 {
		bar.Reason = "the machine's core count is unevaluated"
		return bar
	}
	if !delta.OK {
		bar.Reason = delta.Reason
		return bar
	}
	bar.Evaluated = true
	// TOTAL CAPACITY is core count × one core, which is the maximum CPU time this
	// machine can produce per unit wall-clock. It is a HARD ceiling, unlike the RAM
	// bar's total, so a stack that fills this bar is a machine with nothing left.
	bar.Total = int64(reserve.CPUCores) * topCPUMicroCores
	if unevaluatedScopes > 0 {
		bar.Notes = append(bar.Notes, fmt.Sprintf("%d %s with an unevaluated CPU rate not drawn; their time is inside the unscoped span",
			unevaluatedScopes, confinePlural(unevaluatedScopes, "scope", "scopes")))
	}
	sliceRate, sliceKnown := topCPURate(delta, previous.Slice, current.Slice)
	if previous.SliceKnown && current.SliceKnown && sliceKnown {
		// The slice's OWN CPU that belongs to no listed scope: the daemon itself,
		// `aira run` jobs, and — when a scope's rate could not be established — that
		// scope's time too, which the note above says out loud rather than letting
		// it read as idle machine.
		if unscoped := topFloor(sliceRate - bar.Claimed); unscoped > 0 {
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
		bar.Outside = topFloor(systemRate - sliceRate)
		bar.OutsideKnown = true
	}
	bar.closeStack("idle")
	return bar
}

// closeStack finishes a CPU or RAM bar after its claimed regions: the free
// remainder (labelled freeLabel) and, when out-of-slice usage is known, the
// "rest of system" region. That region is anchored to the right edge by
// construction: its start is the total minus its own width, never "wherever
// the stack happened to end".
func (bar *topBar) closeStack(freeLabel string) {
	bar.Free = topFloor(bar.Total - bar.Claimed - bar.Outside)
	bar.Overcommitted = bar.Claimed+bar.Outside > bar.Total
	if bar.Free > 0 {
		bar.Regions = append(bar.Regions, topBarRegion{
			Kind: topRegionFree, Slot: topScopelessSlot, Label: freeLabel, Start: bar.Claimed, Size: bar.Free,
		})
	}
	if bar.OutsideKnown && bar.Outside > 0 {
		start := topFloor(bar.Total - bar.Outside)
		bar.Regions = append(bar.Regions, topBarRegion{
			Kind: topRegionOutside, Slot: topScopelessSlot, Colour: topColourOutside,
			Label: "rest of system", Start: start, Size: bar.Total - start,
		})
	}
}

// topUsedWithin turns a scope's optional live usage reading into the bar
// region's used sub-span, and is the ONE place the three edge cases live.
//
// A nil (or negative — a reading that cannot be a byte count) RSS is NOT usable:
// it reports known=false, and the region is then drawn in the "usage
// unevaluated" glyph rather than split. Zero is a different thing entirely — an
// established "using nothing", drawn as a wholly shaded-idle region — and the two
// must never collapse into each other.
//
// A usage larger than the reservation is CLAMPED to it. memory.current really can
// exceed memory.max for a moment before the kernel reclaims or OOM-kills, and the
// alternative to clamping is a solid used span that runs past this region's right
// edge into the next slot's colour.
func topUsedWithin(rss *int64, reserved int64) (int64, bool) {
	if rss == nil || *rss < 0 || reserved < 0 {
		return 0, false
	}
	used := *rss
	if used > reserved {
		used = reserved
	}
	return used, true
}

// topPeakWithin turns a scope's optional live memory.peak reading into the bar
// region's peak sub-span boundary, and is the ONE place ITS OWN edge cases
// live -- mirroring topUsedWithin above for the used/idle split (AIRA-241).
//
// A nil (or negative) peak is NOT usable: it reports known=false, and the
// region then draws NO middle peak band at all -- degrading to exactly
// today's two-tier solid/idle split. A measured peak is never invented from
// used, and an unevaluated one must never silently collapse to "no higher
// than current usage", which would be a fabricated equality rather than an
// honest unknown.
//
// A usable peak is CLAMPED into [used, reserved]: memory.current can only
// rise to reach its own recorded peak, so a stale or skewed reading below
// `used` is raised to it -- giving a zero-width (invisible) band rather than
// one that would read as running backwards -- and, exactly like
// topUsedWithin's own reservation clamp, a peak above the reservation is
// capped to it so the band never bleeds into the next region's slot.
func topPeakWithin(peak *int64, used int64, reserved int64) (int64, bool) {
	if peak == nil || *peak < 0 || reserved < 0 {
		return 0, false
	}
	value := *peak
	if value < used {
		value = used
	}
	if value > reserved {
		value = reserved
	}
	return value, true
}

// topCommandCell renders the wrapped command, and says "unevaluated" for one that
// could not be established — never a blank cell, which reads as a job running
// nothing.
//
// The value is ARBITRARY BYTES from another process's argv and it is printed
// straight into a terminal, so it gets the same treatment the equally untrusted
// reservation signature already gets at its own render boundary: non-printing
// runes are escaped so they cannot rewrite the line or hide rows, and tview's
// colour-tag syntax is neutralised so an argument like `[red]` is displayed
// rather than swallowed as markup. Truncation for WIDTH is not done here — the
// table already clamps a cell that does not fit, and a second scheme layered on
// top of it would only disagree with it. The one bound applied here,
// topCellMaxRunes, is for draw cost, not width.
func topCommandCell(command *string) string {
	return topUntrustedCell(command)
}

// topUntrustedCell is the render boundary for a cell of untrusted text: the last
// column's (AIRA-276: the command, or the launch directory — both arbitrary bytes
// from another process) and the SESSION column's tmux pane label (AIRA-277). It
// applies topCommandCell's rules: "unevaluated" when unknown, and non-printing
// runes and tview colour tags neutralised. It also bounds the text to
// topCellMaxRunes input runes (AIRA-374).
func topUntrustedCell(text *string) string {
	if text == nil {
		return "unevaluated"
	}
	// Cut BEFORE escaping, so the cut can never split an escape sequence.
	value, cut := *text, ""
	if utf8.RuneCountInString(value) > topCellMaxRunes {
		value, cut = string([]rune(value)[:topCellMaxRunes]), "…"
	}
	return tview.Escape(topPrintable(value)) + cut
}

// topCellMaxRunes bounds an untrusted cell's text (AIRA-374), for cost rather
// than width. tview measures the full grapheme width of every visible cell on
// every draw (three passes: column sizing, printing, the ellipsis check), and it
// draws after every keypress, so long supervisor argvs (nine of ~4 KB on the
// owner's box) made every arrow key pay for text no terminal shows. Measured
// (BenchmarkTopKeypress / BenchmarkTopTick, CPU per op, 200x50, the recorded
// listing) from unbounded to this bound: a keypress ~23 ms to ~10 ms, a refresh
// tick ~25 ms to ~14 ms.
//
// What an operator sees: on terminals up to a few hundred columns the screen is
// identical, the table clamping the cell at the edge as before. From roughly 600
// columns the cut itself can be on screen, marked by its trailing "…". On a
// bounded cell of double-width runes the table's own edge ellipsis can be lost
// (the text shown is unchanged, only that mark).
//
// The bound counts INPUT runes, before escaping. topPrintable expands each
// control character into a 6-12 character escape, so for an argv of control
// characters the cell can still be several times this long: cost is bounded
// tightly only for printable text, which is the case that occurs.
const topCellMaxRunes = 512

// topPrintable escapes text's non-printing runes, so another process's bytes
// cannot rewrite the line they are shown on. Colour tags are left alone: a
// dialog body shows text verbatim, and a tag-parsing surface escapes them.
func topPrintable(text string) string {
	var builder strings.Builder
	for _, r := range text {
		if r == unicode.ReplacementChar || !unicode.IsPrint(r) {
			builder.WriteString(strconv.QuoteRune(r))
			continue
		}
		builder.WriteRune(r)
	}
	return builder.String()
}

// topKillCommandHead is how many runes of the command a kill names.
const topKillCommandHead = 60

// topKillText names a job for the KK kill (AIRA-271): its name, owner and the
// head of its command, printable, in the listing's own words ("unevaluated"
// for a command the daemon could not read).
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

// topSessionCell renders the SESSION column: the session that launched the job,
// so `aira top` reflects an AIRA_CONFINE_OWNER (or --owner) the way
// `aira confine --list` already does (AIRA-265).
//
// AIRA-135 dropped the raw OWNER column because a discovered worktree owner is a
// 64-character sha256 hex (app.hashID) that crowded every useful column off a
// normal terminal. This column brings the identity back WITHOUT that hex:
//   - an attested session name (AIRA_CONFINE_OWNER / --owner), or the inferred
//     "@cwd-<dir>" launch-site hint (runner.InferConfineOwner): shown VERBATIM.
//     Both are short and human-readable, and the leading "@" is kept on screen so
//     an inferred owner is not mistaken for a claimed session
//     (runner.ConfineOwnerIsAttested). No width-truncation happens here — the
//     table clamps a cell to the terminal, and topViewModel's tests pin that the
//     viewmodel does not shorten a value a terminal could show. (Only text past
//     topCellMaxRunes runes is cut, for draw cost: see topUntrustedCell.)
//   - a 64-hex worktree owner: shown as its 8-character PREFIX, enough to GROUP a
//     worktree's un-annotated jobs (two jobs from one worktree share it, which the
//     PID column cannot show) without the hex re-crowding the table.
//   - a Claude Code session owner "cc-<uuid>" (AIRA-313, the default owner of a
//     job launched from a Claude session): shown as "cc-" plus the first 8 hex
//     digits, for the same reason as the hash prefix, and visibly not a hash.
//   - no owner, or the literal "unknown": the supervisor PID as "#<pid>" (or
//     "unevaluated" when even that is unknown), so the cell attributes the job
//     honestly rather than blanking or inventing a name.
//
// AIRA-277: when the job was launched from a tmux pane, the pane's window name
// replaces the last four (hash prefix, session prefix, "@cwd-" hint, PID) — see
// the body.
func topSessionCell(record runner.ConfineRecord) string {
	owner := strings.TrimSpace(record.Owner)
	// AIRA-277. A name the operator chose beats everything below it, and the tmux
	// window the job was launched from beats the identifiers that carry no name:
	// the worktree hash, the Claude Code session id (AIRA-313), the inferred
	// "@cwd-<dir>" hint, and the bare PID. Only a non-empty label counts — empty
	// is an established "not launched from tmux" and nil an unestablished one, and
	// both fall through to the owner-based cell exactly as before.
	chosen := runner.ConfineOwnerIsAttested(owner) && !isWorktreeHash(owner) && !runner.IsConfineSessionOwner(owner)
	if !chosen && record.Pane != nil && *record.Pane != "" {
		return topUntrustedCell(record.Pane)
	}
	switch {
	case isWorktreeHash(owner):
		return owner[:8]
	case runner.IsConfineSessionOwner(owner):
		return owner[:len(runner.ConfineSessionOwnerPrefix)+8]
	case owner == "" || owner == runner.ConfineUnknownOwner:
		if record.SupervisorPID != nil {
			return "#" + strconv.Itoa(*record.SupervisorPID)
		}
		return "unevaluated"
	default:
		return owner
	}
}

// topSessionTierMarks is the list reply's session marks by full owner
// (AIRA-381); nil when the reply carries none.
func topSessionTierMarks(tiers *[]runner.ConfineSessionTier) map[string]string {
	if tiers == nil || len(*tiers) == 0 {
		return nil
	}
	marks := make(map[string]string, len(*tiers))
	for _, mark := range *tiers {
		marks[mark.Owner] = mark.Tier
	}
	return marks
}

// topTierSuffix is the SESSION cell's mark (AIRA-381): " (high)" or " (low)"
// when the owner parsed from the row's scope id (the daemon's tier key, never
// the cell text) is marked. It marks the SESSION, not the row's order: a suite
// worker's row carries its parent's owner and shows the mark while it is
// ordered medium (L2), and a `--priority high` job is marked in LIVE, not here.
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

// isWorktreeHash reports whether owner is a discovered worktree id: EXACTLY the
// 64 lowercase hex characters that app.hashID (hex.EncodeToString of a sha256
// sum) produces. The exact-length, lowercase-hex test is a precise match for that
// one shape, not a heuristic — a human session name is short and carries letters
// or punctuation outside [0-9a-f], so it is never mistaken for a hash.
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

// topLiveCell renders liveness from the SUBTREE-aware signal, and says so when
// it could not be established. A nil is never "no": AIRA-102's whole point is
// that an unreadable population is not evidence of a dead job.
//
// AIRA-183 deliberately did NOT bring its idle/orphaned split here. That split
// exists to stop an operator MISREADING one static listing and acting on it —
// `confine --list` is a snapshot, so a momentarily empty scope and a dead one
// look identical in it. `top` redraws every second: an EMPTY scope whose
// supervisor has died simply stops changing and then disappears when the reaper
// takes it, which is the distinction the split has to spell out in a snapshot.
//
// The POPULATED arm is different (AIRA-195). A running scope whose supervisor
// is gone keeps changing and is never reaped, so waiting for it to disappear
// would wait forever, and the row reads exactly like a healthy job. That state
// gets its own word here, shared with `confine --list`.
func topLiveCell(record runner.ConfineRecord) string {
	if record.Pending {
		return "pending"
	}
	if record.SubtreePopulated != nil && *record.SubtreePopulated && record.SupervisorLive != nil && !*record.SupervisorLive {
		return confineLiveUnsupervised
	}
	return confineBoolYesNo(record.SubtreePopulated)
}

// topBarFor assembles the bar from the drawn scope regions and the slice/system
// frame. It fails closed: without an established total system RAM there is no
// bar, only a reason.
func topBarFor(reserve *runner.ConfineSliceReserve, scopes []topBarRegion, claimed int64, notes []string) *topBar {
	bar := &topBar{Kind: topBarRAM, Regions: scopes, Claimed: claimed, Notes: notes}
	if reserve == nil {
		bar.Reason = "no slice reserve in the confine listing (the daemon was unreachable, or the slice's memory could not be read)"
		return bar
	}
	if reserve.Containment != "" {
		bar.Reason = "ci-shim mode: the container's budget is advisory and the host's /proc/meminfo is not namespaced to it, so there is no system-RAM frame to draw"
		return bar
	}
	if reserve.SystemMemTotalBytes <= 0 {
		bar.Reason = "total system RAM is unevaluated"
		return bar
	}
	bar.Evaluated = true
	bar.Total = reserve.SystemMemTotalBytes
	if reserve.ReservationBytes > 0 {
		bar.Regions = append(bar.Regions, topBarRegion{
			Kind: topRegionScopeless, Slot: topScopelessSlot, Colour: topColourScopeless,
			Label: fmt.Sprintf("%d scope-less", reserve.ReservationJobs),
			Start: bar.Claimed, Size: reserve.ReservationBytes,
		})
		bar.Claimed += reserve.ReservationBytes
	}
	// Requirement 5. The rest of the system, anchored RIGHT.
	//
	// "Used" is MemTotal - MemAvailable on both sides of the subtraction, which is
	// the same definition the watchdog and the AIRA-103 ceiling act on. The
	// slice's own share is its NON-RECLAIMABLE footprint (memory.current minus the
	// file LRU MemAvailable already credits), not raw memory.current: subtracting
	// the raw figure would double-count the slice's page cache and understate what
	// the rest of the machine is holding.
	if reserve.SystemMemAvailableBytes > 0 {
		systemUsed := topFloor(reserve.SystemMemTotalBytes - reserve.SystemMemAvailableBytes)
		sliceUsed := topFloor(reserve.SliceCurrentBytes - reserve.SliceReclaimableBytes)
		bar.Outside = topFloor(systemUsed - sliceUsed)
		bar.OutsideKnown = true
	} else {
		bar.Notes = append(bar.Notes, "system MemAvailable is unevaluated, so out-of-slice usage is not drawn")
	}
	bar.closeStack("free")
	bar.Markers = topMarkersFor(reserve)
	return bar
}

// topVRAMBarFor builds the System VRAM bar (AIRA-269): the physical-card total,
// aira's reserved VRAM stacked from the left (the scope regions the caller built
// from each job's declared --vram, plus any scope-less --vram reservation), the
// rest of the card used OUTSIDE aira (the desktop/compositor) anchored right, and
// the free gap — with markers for the admission budget and the admit-fit ceiling.
//
// It mirrors the RAM ledger bar (topBarFor), NOT the CPU rate bar: VRAM is a real
// admission ledger. Fail-closed on the four-way VRAMState discriminator — a bar it
// cannot honestly draw reports a Reason NAMING which state (no GPU work requested,
// GPU unreadable, or a stale sample), never a fabricated width.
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
		// drawable — a real card reading exists.
	case runner.VRAMStateNoGPUWork:
		return topVRAMReservationsBar(bar, reserve, "no GPU work: no --vram job has run yet")
	case runner.VRAMStateNoGPU:
		return topVRAMReservationsBar(bar, reserve, "GPU unreadable: nvidia-smi is absent or reported no device")
	default:
		bar.Reason = "GPU VRAM is unevaluated"
		return bar
	}
	if reserve.VRAMTotalBytes <= 0 {
		bar.Reason = "total GPU VRAM is unevaluated"
		return bar
	}
	bar.Evaluated = true
	bar.Total = reserve.VRAMTotalBytes
	if reserve.VRAMState == runner.VRAMStateStale {
		bar.Notes = append(bar.Notes, "GPU reading is stale (the sampler stopped or hung); the card figures may be out of date")
	}
	// INVARIANT: every --vram reservation carries a scope (`aira confine --vram` is
	// the only path that sets VRAMBytes, and it always mints a scope id), so
	// VRAMOutstandingBytes == Σ scoped VRAMBytes == bar.Claimed. Unlike the RAM bar
	// there is NO scope-less VRAM fold — a scope-less GPU reservation is unreachable.
	// Used OUTSIDE aira (the desktop/compositor holds most of the card here),
	// anchored RIGHT: physical used − aira's reserved claim. Clamped ≥0 (aira may
	// have reserved VRAM its jobs have not yet allocated).
	physicalUsed := topFloor(reserve.VRAMTotalBytes - reserve.VRAMFreeBytes)
	bar.Outside = topFloor(physicalUsed - reserve.VRAMOutstandingBytes)
	if physicalUsed < reserve.VRAMOutstandingBytes {
		// The clamp fired: aira's reservation exceeds the card's physically-used
		// bytes, so out-of-aira (desktop) usage is hidden INSIDE aira's reservation
		// (jobs may not have allocated their full --vram yet). Say so, rather than
		// let a "rest of system 0M" legend imply the card is otherwise idle.
		bar.Notes = append(bar.Notes, "out-of-aira GPU usage is hidden inside aira's reservation (jobs may not have allocated their full --vram yet)")
	}
	bar.OutsideKnown = true
	bar.Free = topFloor(bar.Total - bar.Claimed - bar.Outside)
	bar.Overcommitted = bar.Claimed+bar.Outside > bar.Total
	if bar.Free > 0 {
		bar.Regions = append(bar.Regions, topBarRegion{
			Kind: topRegionFree, Slot: topScopelessSlot, Label: "free", Start: bar.Claimed, Size: bar.Free,
		})
	}
	if bar.Outside > 0 {
		start := topFloor(bar.Total - bar.Outside)
		bar.Regions = append(bar.Regions, topBarRegion{
			Kind: topRegionOutside, Slot: topScopelessSlot, Colour: topColourOutside,
			Label: "used outside aira", Start: start, Size: bar.Total - start,
		})
	}
	bar.Markers = topVRAMMarkersFor(reserve)
	return bar
}

// topVRAMReservationsBar is the AIRA-274 degraded bar for a card that has not been
// read (no GPU work yet, or nvidia-smi unreadable). aira's reservations are a
// LEDGER fact, known without the card, so they are still drawn — against the
// configured admission budget, labelled as such, with the card-side figures (usage
// outside aira, the admit-fit marker) left unevaluated and a note naming why. With
// no configured budget there is no honest width: a Reason, which still reports what
// is reserved.
func topVRAMReservationsBar(bar *topBar, reserve *runner.ConfineSliceReserve, why string) *topBar {
	if reserve.VRAMBudgetBytes <= 0 {
		bar.Reason = "no GPU reading (" + why + ") and no VRAM budget is configured, so there is no width to draw"
		if reserve.VRAMOutstandingBytes > 0 {
			// The LEDGER's figure, not the per-row sum: it is what gates admission.
			bar.Reason += "; aira has reserved " + topFormatQuantity(bar.Kind, reserve.VRAMOutstandingBytes)
		}
		return bar
	}
	bar.Evaluated = true
	bar.TotalIsBudget = true
	bar.Total = reserve.VRAMBudgetBytes
	bar.Free = topFloor(bar.Total - bar.Claimed)
	bar.Overcommitted = bar.Claimed > bar.Total // e.g. the budget was lowered under running jobs
	if bar.Free > 0 {
		bar.Regions = append(bar.Regions, topBarRegion{
			Kind: topRegionFree, Slot: topScopelessSlot, Label: "unreserved", Start: bar.Claimed, Size: bar.Free,
		})
	}
	bar.Notes = append(bar.Notes, why+"; reservations are drawn against the configured budget, not the card")
	if reserve.VRAMOutstandingBytes != bar.Claimed {
		// The ledger holds a charge the per-job rows do not account for (a scope with
		// no VRAM figure on its record): the drawn stack understates the reservation.
		bar.Notes = append(bar.Notes, "the admission ledger reserves "+topFormatQuantity(bar.Kind, reserve.VRAMOutstandingBytes)+
			", more or less than the jobs drawn above account for")
	}
	return bar
}

// topVRAMMarkersFor draws two ticks: the admission BUDGET the ledger honours, and
// the admit-FIT ceiling a new GPU job actually faces, min(budget, free − headroom)
// — the reason a job is refused even below the budget when the desktop is hogging
// the card. Each is emitted only from an established positive reading.
func topVRAMMarkersFor(reserve *runner.ConfineSliceReserve) []topBarMarker {
	markers := make([]topBarMarker, 0, 2)
	if reserve.VRAMBudgetBytes > 0 {
		markers = append(markers, topBarMarker{Name: topMarkerCeiling, Label: "budget", At: reserve.VRAMBudgetBytes})
	}
	fit := reserve.VRAMBudgetBytes
	if physFit := reserve.VRAMFreeBytes - reserve.VRAMHeadroomBytes; physFit < fit {
		fit = physFit
	}
	if fit > 0 {
		markers = append(markers, topBarMarker{Name: topMarkerSoft, Label: "fit", At: fit})
	}
	return markers
}

// topMarkersFor is requirement 4: the soft limit, the hard limit, and — when the
// AIRA-103/106 subsystem has actually reduced capacity — the ceiling admission
// is really working to.
//
// Each is emitted only from an ESTABLISHED reading. A soft limit that is unset
// ("none") or unreadable ("unevaluated") produces no marker rather than a tick
// at the bar's origin, which would read as a slice throttled to nothing.
func topMarkersFor(reserve *runner.ConfineSliceReserve) []topBarMarker {
	markers := make([]topBarMarker, 0, 3)
	if reserve.SliceHighState == runner.ConfineSliceHighSet && reserve.SliceHighBytes > 0 {
		markers = append(markers, topBarMarker{
			Name: topMarkerSoft, Label: "soft", At: reserve.SliceHighBytes,
		})
	}
	if reserve.SliceMaxBytes > 0 {
		markers = append(markers, topBarMarker{
			Name: topMarkerHard, Label: "hard", At: reserve.SliceMaxBytes,
		})
	}
	// Only when it genuinely sits BELOW memory.max. An unthrottled ceiling equals
	// the hard limit, and two ticks in one column would suggest a throttle that is
	// not in effect.
	if reserve.CeilingEffectiveBytes > 0 && reserve.SliceMaxBytes > 0 && reserve.CeilingEffectiveBytes < reserve.SliceMaxBytes {
		markers = append(markers, topBarMarker{
			Name: topMarkerCeiling, Label: "ceiling" + topCeilingCause(reserve), At: reserve.CeilingEffectiveBytes,
		})
	}
	return markers
}

// topCeilingCause qualifies the admission-ceiling marker (AIRA-361): what cut it
// (the AIRA-106 basis), only for an ENFORCED, throttled ceiling, because observe
// mode applies nothing and its marker must not claim a cut; and "last known"
// when the daemon is HOLDING the last established ceiling because the newest
// reading failed (CeilingHeld), so a stale figure never reads as current. A
// basis this binary does not know names no cause rather than a guessed one.
//
// The marker labels are short ("soft", "hard", "ceiling") so the whole legend,
// cause included, fits an 80-column terminal: the long forms clipped the
// ceiling's own figure there.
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

// topBarFill is how a bar column is painted WITHIN its colour: which block
// character stands in for the column. The colour is the job identity and never
// varies within a region (AIRA-135's single-colour rule); the fill is the
// used/idle/unknown distinction, drawn by glyph.
//
// The zero value is topFillSolid on purpose, so every column that is not part of
// a RAM scope's used/idle split — a used column, the scope-less aggregate, the
// right-anchored grey, and every CPU column — is a solid full block with no
// special-casing.
type topBarFill uint8

const (
	// topFillSolid is the full block █: memory a reservation is using right now,
	// and every non-split region (scope-less, out-of-slice, and all CPU spans).
	topFillSolid topBarFill = iota
	// topFillPeak is the mostly-solid block: the band between current usage and
	// the task's own peak-RSS high-water mark (AIRA-241, an owner override of
	// AIRA-135's original two-tier fill). Drawn only when a real peak reading
	// exists AND sits above current usage; otherwise the region has no such band
	// and degrades to exactly the two-tier solid/idle split below.
	topFillPeak
	// topFillIdle is the shaded block: memory a reservation holds but is NOT using,
	// drawn in the SAME colour as the used part so the whole span reads as one job.
	topFillIdle
	// topFillUnknown is the "usage unevaluated" glyph: a RAM scope whose live usage
	// could not be read. It is neither solid (which would claim 100% used) nor
	// shaded (which would claim 0% used) — an unreadable usage is not evidence of
	// either, so it gets a mark of its own off the used/idle axis.
	topFillUnknown
)

// topBarCell is one rendered column of the bar.
type topBarCell struct {
	Colour string
	Marker string
	Slot   int
	Kind   topBarRegionKind
	// Fill is which block character this column is drawn with — solid (used),
	// shaded (reserved and idle), or the unevaluated mark — always in Colour.
	// Carried explicitly rather than inferred from Colour because the whole point
	// of the block-character scheme is that one colour serves all three (AIRA-135).
	Fill topBarFill
}

// topBarCells maps the quantity model onto `width` terminal columns. Its
// GEOMETRY is unit-blind: RAM and CPU go through this same function, because the
// question — where does each span start and stop on a bar of this many columns —
// has nothing to do with what the quantity measures (AIRA-137). The one part
// that is NOT unit-blind is the per-column fill: only a RAM scope region carries
// a used/idle/unknown split, so the fill decision below gates on bar.Kind.
//
// Offsets are computed from the ABSOLUTE offset of each region boundary, so the
// columns of adjacent regions abut exactly and rounding can never make the stack
// drift wider or narrower than the quantity it represents. A region narrower
// than one column is rendered as no columns rather than as a whole one: widening
// it would overstate a claim.
func topBarCells(bar *topBar, width int) []topBarCell {
	if bar == nil || !bar.Evaluated || width <= 0 || bar.Total <= 0 {
		return nil
	}
	cells := make([]topBarCell, width)
	// Painted in a fixed Z-ORDER, not in model order: the right-anchored grey and
	// the free gap go down first and the reservation stack goes on top. In the
	// ordinary case the three are disjoint and the order is invisible. When the
	// slice is OVER-SUBSCRIBED they overlap, and then the stack must be the thing
	// that survives — an operator looking at why nothing will admit needs to see
	// the claim that fills the bar, and the clipped grey is itself the honest
	// signal that there is no gap left.
	for _, kind := range []topBarRegionKind{topRegionOutside, topRegionFree, topRegionScopeless, topRegionScope} {
		for _, region := range bar.Regions {
			if region.Kind != kind {
				continue
			}
			start := topBarColumn(region.Start, bar.Total, width)
			end := topBarColumn(region.Start+region.Size, bar.Total, width)
			// AIRA-135/AIRA-241. The used/peak/idle/unknown split is a RAM-scope
			// concern only: a CPU rate has no reserved-but-idle remainder, and no
			// non-scope region carries a per-job usage reading. Everything else is
			// left solid, which is what the topFillSolid zero value already gives
			// every cell below.
			//
			// usedEnd is where the solid used span stops and the peak band begins;
			// peakEnd is where the peak band stops and the shaded idle span
			// begins. Both are derived from the SAME absolute-offset mapping as the
			// region's own edges so a boundary can never round outside them.
			// peakEnd defaults to usedEnd (zero-width peak band) whenever there is
			// no established peak ABOVE current usage, which is what makes an
			// unevaluated or already-reached peak degrade to exactly the old
			// two-tier solid/idle split with no separate code path. A scope whose
			// usage itself was never established has no split at all -- it is
			// drawn in the "unevaluated" glyph across its whole width rather than
			// as a fabricated full-or-empty split, and the peak reading is ignored
			// entirely in that case (current gates the split, not peak).
			split := bar.Kind == topBarRAM && region.Kind == topRegionScope
			usedEnd, peakEnd := end, end
			unknown := false
			if split {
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
		column := topBarColumn(marker.At, bar.Total, width)
		if column >= width {
			column = width - 1
		}
		if column < 0 {
			continue
		}
		cells[column].Marker = marker.Name
	}
	return cells
}

// topBarColumn is the single quantity→column mapping, shared by both bars. It
// floors, and clamps into [0, width]: an offset of exactly Total lands one past
// the last column, which is what makes it a valid exclusive end for the final
// region.
func topBarColumn(value, total int64, width int) int {
	if total <= 0 || width <= 0 || value <= 0 {
		return 0
	}
	if value >= total {
		return width
	}
	return int(value * int64(width) / total)
}

func topFloor(value int64) int64 {
	if value < 0 {
		return 0
	}
	return value
}

// topFooter states the queue and the population split, because the rows above it
// are scopes only: a slice can legitimately hold far more admitted jobs than it
// has scopes, and reading the two against each other is what produced two false
// P0s (AIRA-68, AIRA-108).
//
// AIRA-381. A reply with no session_tiers (an old daemon, ci-shim, or marks
// that did not load) puts "tiers unevaluated" FIRST on both paths, the
// nil-SliceReserve one included (the daemon-down fallback always takes it):
// the footer is one unwrapped line, clipped at 80 columns. A loaded table adds
// nothing here; the marks are on the rows and in `confine --list`.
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
	// AIRA-220. Granted/jobs are unestablished when the daemon holds no ledger
	// for the slice; show the ceiling (an independent read) but never a
	// fabricated "granted 0 across 0 jobs".
	grantedClause := fmt.Sprintf("granted %s / ceiling %s across %d admitted %s",
		runner.FormatConfineMegabytes(reserve.GrantedBytes), runner.FormatConfineMegabytes(reserve.CeilingBytes),
		reserve.Jobs, confinePlural(reserve.Jobs, "job", "jobs"))
	if !reserve.GrantedEstablished {
		grantedClause = fmt.Sprintf("granted unevaluated / ceiling %s",
			runner.FormatConfineMegabytes(reserve.CeilingBytes))
	}
	// AIRA-361. The ceiling marker is drawn only when the ceiling sits below the
	// hard limit, so the held (last known) qualifier must also live in the footer,
	// which is always drawn: a held ceiling equal to the hard limit still says so.
	if reserve.CeilingHeld {
		grantedClause += " (ceiling last known)"
	}
	populationClause := fmt.Sprintf("%d %s, %d scope-less %s",
		reserve.ScopeJobs, confinePlural(reserve.ScopeJobs, "scope", "scopes"),
		reserve.ReservationJobs, confinePlural(reserve.ReservationJobs, "reservation", "reservations"))
	if !reserve.GrantedEstablished {
		// AIRA-220. Same absent snapshot as the granted pair, so the population
		// split is the same fabricated zeros; report it unevaluated in lockstep.
		populationClause = "populations unevaluated"
	}
	var parts []string
	if tiersUnevaluated != "" {
		parts = append(parts, "tiers unevaluated")
	}
	// AIRA-370. The machine's CPU load, said once and only when it is high:
	// context for long waits, never an admission reason (the rows name those).
	// First: the footer is one unwrapped line and the granted clause alone can
	// fill 80 columns, so anywhere later is clipped off a real terminal.
	if pressure, busy := runner.ConfineBoxCPUBusy(reserve); busy {
		parts = append(parts, fmt.Sprintf("box CPU busy %.0f%%", pressure))
	}
	parts = append(parts, grantedClause, populationClause)
	if reserve.FreezePhase != "" {
		parts = append(parts, fmt.Sprintf("%d queued, freeze %s", reserve.Queued, reserve.FreezePhase))
	}
	// AIRA-308. Fewer queued ROWS than the queue's own count is stated, never left
	// to read as "that is everything waiting". It is independent of FreezePhase: the
	// count is what it is checked against. The reason is deliberately not a closed
	// list (scope-less per-test reservations, the row cap, a supervisor whose id did
	// not decode, an old daemon that sends no rows): it says only that some have none.
	if len(result.Queued) < reserve.Queued {
		parts = append(parts, fmt.Sprintf("showing %d of %d queued (some queued jobs have no row, e.g. per-test reservations; at most %d are listed)",
			len(result.Queued), reserve.Queued, runner.ConfineQueuedRowLimit))
	}
	if reserve.Exclusive != nil {
		exclusive := "EXCLUSIVE " + reserve.Exclusive.State
		// AIRA-185. One conditional append, matching the pattern already here: the
		// state says the slice is exclusive, the reason says what for. Only `aira
		// drain wait` supplies one — every `aira confine --exclusive` leaves it
		// empty and this footer stays byte-identical to before.
		//
		// Escaped and bounded because it is another session's free text arriving in
		// this operator's terminal. The footer TextView has no dynamic colours, so
		// escaping non-printables and bounding the length is the whole requirement.
		if reason := strings.TrimSpace(reserve.Exclusive.Reason); reason != "" {
			exclusive += " " + strconv.Quote(confineReasonForDisplay(reason))
		}
		parts = append(parts, exclusive)
	}
	return strings.Join(parts, " | ")
}
