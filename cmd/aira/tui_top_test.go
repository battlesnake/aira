package main

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/runner"
	"aira/internal/testdeadline"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// AIRA-127 viewmodel tests. Deliberately NOT terminal-rendering or
// golden-screenshot tests, matching how the rest of this TUI is tested: every
// assertion here is against the pure model that the renderer is a thin pass over.
//
// verifies: AIRA-127

const gib = int64(1) << 30

// topTestRecord is an ordinary non-delegate confine job: its memory.max was
// written from its own daemon grant, so its cap and the ledger's charge for it
// are the same number. AIRA-192 made the RESERVE the bar's source; carrying both
// here keeps every assertion in this file meaning exactly what it meant, and the
// delegate population — where the two diverge by design — has its own fixture in
// tui_top_reserve_test.go.
func topTestRecord(scopeID, name string, capBytes, rss int64) runner.ConfineRecord {
	capText := strconv.FormatInt(capBytes, 10)
	live := true
	pid := 4242
	reserve := capBytes
	return runner.ConfineRecord{
		Name: name, Owner: "session-a", ScopeID: scopeID, SupervisorPID: &pid,
		Cap: &capText, ReserveBytes: &reserve, RSSBytes: &rss, SubtreePopulated: &live,
	}
}

func topTestListing(reserve *runner.ConfineSliceReserve, records ...runner.ConfineRecord) runner.ConfineListResult {
	return runner.ConfineListResult{Verdict: "pass", Scopes: records, SliceReserve: reserve}
}

// topTestFrame is a system/slice frame big enough that nothing in the slot tests
// hits an edge of the bar. The bar arithmetic itself is pinned by (d).
func topTestFrame() *runner.ConfineSliceReserve {
	return &runner.ConfineSliceReserve{
		SystemMemTotalBytes: 64 * gib, SystemMemAvailableBytes: 48 * gib,
		SliceCurrentBytes: 4 * gib, SliceMaxBytes: 32 * gib,
		SliceHighState: runner.ConfineSliceHighNone,
	}
}

func topRowSlots(model panelModel) map[string]string {
	slots := make(map[string]string, len(model.Rows))
	for _, row := range model.Rows {
		slots[row.ID] = row.Cells[0]
	}
	return slots
}

func topRowColours(model panelModel) map[string]string {
	colours := make(map[string]string, len(model.Rows))
	for _, row := range model.Rows {
		colours[row.ID] = row.Colour
	}
	return colours
}

// (a) A reservation keeps the same slot AND the same colour across refresh
// ticks while it stays admitted.
//
// The fixture is built so a size-sorting or usage-sorting implementation cannot
// pass it: across the three ticks the caps and the RSS figures reorder
// completely (B overtakes A, then A overtakes B again), while the scope ids stay
// in the same daemon-sorted order. Anything that re-derives position from a
// changing metric moves a row here; only a held slot does not.
func TestTopViewModelHoldsSlotAndColourAcrossTicks(t *testing.T) {
	ticks := []runner.ConfineListResult{
		topTestListing(topTestFrame(),
			topTestRecord("CONFINE-alpha-101-aa", "alpha", 2*gib, 1*gib),
			topTestRecord("CONFINE-bravo-102-bb", "bravo", 8*gib, 7*gib)),
		topTestListing(topTestFrame(),
			topTestRecord("CONFINE-alpha-101-aa", "alpha", 9*gib, 8*gib),
			topTestRecord("CONFINE-bravo-102-bb", "bravo", 1*gib, 512*1024*1024)),
		topTestListing(topTestFrame(),
			topTestRecord("CONFINE-alpha-101-aa", "alpha", 3*gib, 2*gib),
			topTestRecord("CONFINE-bravo-102-bb", "bravo", 6*gib, 5*gib)),
	}
	var state topTick
	var firstSlots, firstColours map[string]string
	for index, tick := range ticks {
		var model panelModel
		model, state = topViewModel(state, tick)
		gotSlots, gotColours := topRowSlots(model), topRowColours(model)
		if index == 0 {
			firstSlots, firstColours = gotSlots, gotColours
			if gotSlots["CONFINE-alpha-101-aa"] != "0" || gotSlots["CONFINE-bravo-102-bb"] != "1" {
				t.Fatalf("first tick slots=%v, want alpha=0 bravo=1", gotSlots)
			}
			if firstColours["CONFINE-alpha-101-aa"] == firstColours["CONFINE-bravo-102-bb"] {
				t.Fatalf("two live reservations share colour %q", firstColours["CONFINE-alpha-101-aa"])
			}
			continue
		}
		if !reflect.DeepEqual(gotSlots, firstSlots) {
			t.Fatalf("tick %d slots=%v, want held %v", index, gotSlots, firstSlots)
		}
		if !reflect.DeepEqual(gotColours, firstColours) {
			t.Fatalf("tick %d colours=%v, want held %v", index, gotColours, firstColours)
		}
	}
}

// (a2) Requirement 6, stated as its own assertion: the colour of a row and the
// colour of that reservation's region in the bar are the same value. A view that
// coloured the bar by position in Regions and the rows by position in Rows would
// pass (a) and still be wrong the moment a scope's cap is unevaluated and it
// therefore has a row but no region.
func TestTopViewModelRowAndBarRegionShareAColour(t *testing.T) {
	uncapped := "max"
	frame := topTestFrame()
	model, _ := topViewModel(topTick{}, topTestListing(frame,
		topTestRecord("CONFINE-alpha-101-aa", "alpha", 2*gib, 1*gib),
		// A scope with no width: the daemon published no reserve for it, so it has a
		// row but no bar region, which shifts every later region's index away from
		// its row's index. Its memory.max is deliberately present and uncapped — a
		// cap is not a reserve, and AIRA-192 forbids reading one as the other.
		runner.ConfineRecord{Name: "bravo", ScopeID: "CONFINE-bravo-102-bb", Cap: &uncapped},
		topTestRecord("CONFINE-charlie-103-cc", "charlie", 3*gib, 2*gib)))
	colours := topRowColours(model)
	byName := map[string]string{}
	for _, region := range model.Bar.Regions {
		if region.Kind == topRegionScope {
			byName[region.Label] = region.Colour
		}
	}
	if got, want := byName["alpha"], colours["CONFINE-alpha-101-aa"]; got != want {
		t.Fatalf("alpha region colour=%q, row colour=%q", got, want)
	}
	if got, want := byName["charlie"], colours["CONFINE-charlie-103-cc"]; got != want {
		t.Fatalf("charlie region colour=%q, row colour=%q", got, want)
	}
	if _, drawn := byName["bravo"]; drawn {
		t.Fatal("a scope with no established reserve was drawn a bar region; its width would be a fabrication")
	}
	if len(model.Bar.Notes) == 0 {
		t.Fatal("an undrawn scope was not named in the bar's notes")
	}
}

// (b) A new admission is APPENDED. No existing entry's slot moves.
//
// The new scope's id sorts FIRST (CONFINE-aaron-...), which is what makes this
// non-porous: an implementation that rebuilds the table from the daemon's sorted
// listing each tick gives the newcomer slot 0 and pushes both incumbents down.
func TestTopViewModelAppendsANewAdmissionWithoutMovingExistingSlots(t *testing.T) {
	first, state := topViewModel(topTick{}, topTestListing(topTestFrame(),
		topTestRecord("CONFINE-mike-101-aa", "mike", 2*gib, 1*gib),
		topTestRecord("CONFINE-november-102-bb", "november", 3*gib, 2*gib)))
	before := topRowSlots(first)
	beforeColours := topRowColours(first)

	second, state := topViewModel(state, topTestListing(topTestFrame(),
		topTestRecord("CONFINE-aaron-103-cc", "aaron", 4*gib, 3*gib),
		topTestRecord("CONFINE-mike-101-aa", "mike", 2*gib, 1*gib),
		topTestRecord("CONFINE-november-102-bb", "november", 3*gib, 2*gib)))
	after := topRowSlots(second)
	afterColours := topRowColours(second)

	for id, slot := range before {
		if after[id] != slot {
			t.Fatalf("%s moved from slot %s to %s on a new admission", id, slot, after[id])
		}
		if afterColours[id] != beforeColours[id] {
			t.Fatalf("%s changed colour from %s to %s on a new admission", id, beforeColours[id], afterColours[id])
		}
	}
	if after["CONFINE-aaron-103-cc"] != "2" {
		t.Fatalf("new admission took slot %s, want the appended slot 2", after["CONFINE-aaron-103-cc"])
	}
	if want := []string{"CONFINE-mike-101-aa", "CONFINE-november-102-bb", "CONFINE-aaron-103-cc"}; !reflect.DeepEqual(state.Slots, want) {
		t.Fatalf("slot table=%v, want %v", state.Slots, want)
	}
}

// (c) An exit FREES its slot, leaving a hole. The survivors do not reflow, and
// the hole is filled only by a LATER new admission.
//
// Non-porous in both directions: a compacting implementation moves charlie from
// slot 2 to slot 1 at the exit tick, and an append-only implementation (one that
// never reuses a freed slot) gives delta slot 3 instead of the freed 1.
func TestTopViewModelFreesAnExitedSlotForALaterAdmissionOnly(t *testing.T) {
	alpha := topTestRecord("CONFINE-alpha-101-aa", "alpha", 2*gib, 1*gib)
	bravo := topTestRecord("CONFINE-bravo-102-bb", "bravo", 3*gib, 2*gib)
	charlie := topTestRecord("CONFINE-charlie-103-cc", "charlie", 4*gib, 3*gib)

	_, state := topViewModel(topTick{}, topTestListing(topTestFrame(), alpha, bravo, charlie))
	if want := []string{"CONFINE-alpha-101-aa", "CONFINE-bravo-102-bb", "CONFINE-charlie-103-cc"}; !reflect.DeepEqual(state.Slots, want) {
		t.Fatalf("initial slot table=%v, want %v", state.Slots, want)
	}

	exited, state := topViewModel(state, topTestListing(topTestFrame(), alpha, charlie))
	held := topRowSlots(exited)
	if held["CONFINE-alpha-101-aa"] != "0" || held["CONFINE-charlie-103-cc"] != "2" {
		t.Fatalf("after bravo exited slots=%v, want alpha=0 charlie=2 (no reflow)", held)
	}
	if want := []string{"CONFINE-alpha-101-aa", topSlotFree, "CONFINE-charlie-103-cc"}; !reflect.DeepEqual(state.Slots, want) {
		t.Fatalf("slot table after exit=%v, want a hole at 1: %v", state.Slots, want)
	}

	delta := topTestRecord("CONFINE-delta-104-dd", "delta", 5*gib, 4*gib)
	reused, state := topViewModel(state, topTestListing(topTestFrame(), alpha, charlie, delta))
	after := topRowSlots(reused)
	if after["CONFINE-alpha-101-aa"] != "0" || after["CONFINE-charlie-103-cc"] != "2" {
		t.Fatalf("survivors moved on the later admission: %v", after)
	}
	if after["CONFINE-delta-104-dd"] != "1" {
		t.Fatalf("later admission took slot %s, want the freed slot 1", after["CONFINE-delta-104-dd"])
	}
	if want := []string{"CONFINE-alpha-101-aa", "CONFINE-delta-104-dd", "CONFINE-charlie-103-cc"}; !reflect.DeepEqual(state.Slots, want) {
		t.Fatalf("slot table after reuse=%v, want %v", state.Slots, want)
	}
	// The rows are emitted in SLOT order, not in the daemon's id order, or the
	// bar's stack and the list would disagree about which region is which row.
	gotOrder := []string{reused.Rows[0].ID, reused.Rows[1].ID, reused.Rows[2].ID}
	if want := []string{"CONFINE-alpha-101-aa", "CONFINE-delta-104-dd", "CONFINE-charlie-103-cc"}; !reflect.DeepEqual(gotOrder, want) {
		t.Fatalf("row order=%v, want slot order %v", gotOrder, want)
	}
}

// (d) The bar's arithmetic and its column offsets, over representative
// RAM/limit configurations.
func TestTopViewModelBarGeometry(t *testing.T) {
	type wantRegion struct {
		kind       topBarRegionKind
		startBytes int64
		bytes      int64
		startCol   int
		endCol     int
	}
	cases := []struct {
		name    string
		reserve *runner.ConfineSliceReserve
		records []runner.ConfineRecord
		width   int

		wantClaimed      int64
		wantOutside      int64
		wantOutsideKnown bool
		wantFree         int64
		wantOvercommit   bool
		wantRegions      []wantRegion
		wantMarkers      map[string]int64
		wantMarkerCols   map[string]int
	}{
		{
			// 64 GiB machine, 1 GiB per column at width 64.
			name: "throttled-slice-with-scopeless-reservations",
			reserve: &runner.ConfineSliceReserve{
				SystemMemTotalBytes: 64 * gib, SystemMemAvailableBytes: 40 * gib,
				SliceCurrentBytes: 10 * gib, SliceReclaimableBytes: 2 * gib,
				SliceMaxBytes: 32 * gib, SliceHighBytes: 28 * gib, SliceHighState: runner.ConfineSliceHighSet,
				CeilingEffectiveBytes: 24 * gib,
				ReservationJobs:       3, ReservationBytes: 2 * gib,
			},
			records: []runner.ConfineRecord{
				topTestRecord("CONFINE-alpha-101-aa", "alpha", 4*gib, 3*gib),
				topTestRecord("CONFINE-bravo-102-bb", "bravo", 6*gib, 5*gib),
			},
			width: 64,
			// stacked reservations: 4 + 6 scope caps, plus the 2 GiB scope-less hold.
			wantClaimed: 12 * gib,
			// system used (64-40=24) minus the slice's non-reclaimable share (10-2=8).
			wantOutside: 16 * gib, wantOutsideKnown: true,
			wantFree: 36 * gib,
			wantRegions: []wantRegion{
				{topRegionScope, 0, 4 * gib, 0, 4},
				{topRegionScope, 4 * gib, 6 * gib, 4, 10},
				{topRegionScopeless, 10 * gib, 2 * gib, 10, 12},
				{topRegionFree, 12 * gib, 36 * gib, 12, 48},
				{topRegionOutside, 48 * gib, 16 * gib, 48, 64},
			},
			wantMarkers:    map[string]int64{topMarkerSoft: 28 * gib, topMarkerHard: 32 * gib, topMarkerCeiling: 24 * gib},
			wantMarkerCols: map[string]int{topMarkerSoft: 28, topMarkerHard: 32, topMarkerCeiling: 24},
		},
		{
			// 16 GiB machine at width 16: the caps handed out plus what the rest of
			// the system is holding exceed total RAM, which is a real state on a
			// slice with an over-subscription allowance and must be named.
			name: "over-subscribed-no-soft-limit-no-ceiling",
			reserve: &runner.ConfineSliceReserve{
				SystemMemTotalBytes: 16 * gib, SystemMemAvailableBytes: 2 * gib,
				SliceCurrentBytes: 6 * gib,
				SliceMaxBytes:     12 * gib, SliceHighState: runner.ConfineSliceHighNone,
			},
			records: []runner.ConfineRecord{
				topTestRecord("CONFINE-alpha-101-aa", "alpha", 8*gib, 7*gib),
				topTestRecord("CONFINE-bravo-102-bb", "bravo", 6*gib, 5*gib),
			},
			width:       16,
			wantClaimed: 14 * gib,
			wantOutside: 8 * gib, wantOutsideKnown: true,
			wantFree: 0, wantOvercommit: true,
			wantRegions: []wantRegion{
				{topRegionScope, 0, 8 * gib, 0, 8},
				{topRegionScope, 8 * gib, 6 * gib, 8, 14},
				{topRegionOutside, 8 * gib, 8 * gib, 8, 16},
			},
			// No soft limit is CONFIGURED (state "none"), and the ceiling subsystem
			// is off, so neither produces a marker. A tick at column 0 for either
			// would state a slice throttled to nothing.
			wantMarkers:    map[string]int64{topMarkerHard: 12 * gib},
			wantMarkerCols: map[string]int{topMarkerHard: 12},
		},
		{
			// MemAvailable could not be established. The stack is still real, the
			// grey is NOT drawn, and the gap must not silently absorb it.
			name: "mem-available-unevaluated",
			reserve: &runner.ConfineSliceReserve{
				SystemMemTotalBytes: 8 * gib,
				SliceCurrentBytes:   2 * gib,
				SliceMaxBytes:       4 * gib, SliceHighState: runner.ConfineSliceHighUnevaluated,
			},
			records:     []runner.ConfineRecord{topTestRecord("CONFINE-alpha-101-aa", "alpha", 2*gib, 1*gib)},
			width:       8,
			wantClaimed: 2 * gib,
			wantOutside: 0, wantOutsideKnown: false,
			wantFree: 6 * gib,
			wantRegions: []wantRegion{
				{topRegionScope, 0, 2 * gib, 0, 2},
				{topRegionFree, 2 * gib, 6 * gib, 2, 8},
			},
			wantMarkers:    map[string]int64{topMarkerHard: 4 * gib},
			wantMarkerCols: map[string]int{topMarkerHard: 4},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			model, _ := topViewModel(topTick{}, topTestListing(testCase.reserve, testCase.records...))
			bar := model.Bar
			if bar == nil || !bar.Evaluated {
				t.Fatalf("bar=%+v, want an evaluated bar", bar)
			}
			if bar.Total != testCase.reserve.SystemMemTotalBytes {
				t.Fatalf("total=%d, want %d", bar.Total, testCase.reserve.SystemMemTotalBytes)
			}
			if bar.Claimed != testCase.wantClaimed {
				t.Fatalf("claimed=%d, want %d", bar.Claimed, testCase.wantClaimed)
			}
			if bar.OutsideKnown != testCase.wantOutsideKnown || bar.Outside != testCase.wantOutside {
				t.Fatalf("outside=%d known=%v, want %d known=%v", bar.Outside, bar.OutsideKnown, testCase.wantOutside, testCase.wantOutsideKnown)
			}
			if bar.Free != testCase.wantFree {
				t.Fatalf("free=%d, want %d", bar.Free, testCase.wantFree)
			}
			if bar.Overcommitted != testCase.wantOvercommit {
				t.Fatalf("overcommitted=%v, want %v", bar.Overcommitted, testCase.wantOvercommit)
			}
			if len(bar.Regions) != len(testCase.wantRegions) {
				t.Fatalf("regions=%+v, want %d of them", bar.Regions, len(testCase.wantRegions))
			}
			for index, want := range testCase.wantRegions {
				got := bar.Regions[index]
				if got.Kind != want.kind || got.Start != want.startBytes || got.Size != want.bytes {
					t.Fatalf("region %d = %+v, want kind=%d start=%d bytes=%d", index, got, want.kind, want.startBytes, want.bytes)
				}
				startCol := topBarColumn(got.Start, bar.Total, testCase.width)
				endCol := topBarColumn(got.Start+got.Size, bar.Total, testCase.width)
				if startCol != want.startCol || endCol != want.endCol {
					t.Fatalf("region %d columns=[%d,%d), want [%d,%d)", index, startCol, endCol, want.startCol, want.endCol)
				}
			}
			gotMarkers := make(map[string]int64, len(bar.Markers))
			for _, marker := range bar.Markers {
				gotMarkers[marker.Name] = marker.At
			}
			if !reflect.DeepEqual(gotMarkers, testCase.wantMarkers) {
				t.Fatalf("markers=%v, want %v", gotMarkers, testCase.wantMarkers)
			}
			cells := topBarCells(bar, testCase.width)
			if len(cells) != testCase.width {
				t.Fatalf("cells=%d, want %d", len(cells), testCase.width)
			}
			gotCols := make(map[string]int, len(bar.Markers))
			for column, cell := range cells {
				if cell.Marker != "" {
					gotCols[cell.Marker] = column
				}
			}
			if !reflect.DeepEqual(gotCols, testCase.wantMarkerCols) {
				t.Fatalf("marker columns=%v, want %v", gotCols, testCase.wantMarkerCols)
			}
			// The grey region is anchored to the RIGHT EDGE, which is the property
			// that makes the visible gap readable as free RAM. Asserted on the
			// painted cells, because a right-anchored model painted left-to-right
			// from the stack would still satisfy the byte assertions above.
			if testCase.wantOutsideKnown && testCase.wantOutside > 0 {
				if last := cells[testCase.width-1]; last.Kind != topRegionOutside && last.Marker == "" {
					t.Fatalf("last column=%+v, want the out-of-slice region anchored to the right edge", last)
				}
			}
		})
	}
}

// A bar the model cannot evaluate is NOT drawn as an empty one: an empty bar
// states that the machine is idle, which is a fabricated fact.
func TestTopViewModelRefusesToDrawAnUnevaluatedBar(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		listing runner.ConfineListResult
	}{
		{"no-slice-reserve", topTestListing(nil, topTestRecord("CONFINE-alpha-101-aa", "alpha", gib, gib))},
		{"no-mem-total", topTestListing(&runner.ConfineSliceReserve{SliceMaxBytes: 4 * gib})},
		{"ci-shim", topTestListing(&runner.ConfineSliceReserve{
			SystemMemTotalBytes: 64 * gib, Containment: string(runner.ConfineContainmentAdvisory)})},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			model, _ := topViewModel(topTick{}, testCase.listing)
			if model.Bar == nil || model.Bar.Evaluated {
				t.Fatalf("bar=%+v, want an unevaluated bar", model.Bar)
			}
			if model.Bar.Reason == "" {
				t.Fatal("an unevaluated bar carried no reason")
			}
			if cells := topBarCells(model.Bar, 40); cells != nil {
				t.Fatalf("cells=%v, want none for an unevaluated bar", cells)
			}
		})
	}
}

// An unevaluated LISTING must not free every slot: a transient read failure is
// not evidence that anything exited, and freeing on it would recolour the whole
// view and then recolour it back.
func TestTopViewModelCarriesSlotsThroughAnUnevaluatedListing(t *testing.T) {
	_, state := topViewModel(topTick{}, topTestListing(topTestFrame(),
		topTestRecord("CONFINE-alpha-101-aa", "alpha", 2*gib, gib),
		topTestRecord("CONFINE-bravo-102-bb", "bravo", 3*gib, gib)))
	model, after := topViewModel(state, runner.ConfineListResult{Verdict: "unevaluated", Reason: "read-error"})
	if !reflect.DeepEqual(after, state) {
		t.Fatalf("state after an unevaluated listing=%+v, want it carried forward %+v", after, state)
	}
	if model.Bar == nil || model.Bar.Evaluated || model.Footer == "" {
		t.Fatalf("model=%+v, want an unevaluated bar and a stated footer", model)
	}
}

// assignTopSlots is the mechanism the three slot tests above exercise through
// the viewmodel. This pins its contract directly, including the append path once
// the table has no hole left.
func TestAssignTopSlots(t *testing.T) {
	cases := []struct {
		name     string
		previous []string
		live     []string
		want     []string
	}{
		{"first-fill", nil, []string{"a", "b"}, []string{"a", "b"}},
		{"hold", []string{"a", "b"}, []string{"b", "a"}, []string{"a", "b"}},
		{"free-leaves-a-hole", []string{"a", "b", "c"}, []string{"a", "c"}, []string{"a", topSlotFree, "c"}},
		{"lowest-hole-first", []string{topSlotFree, "b", topSlotFree, "d"}, []string{"b", "d", "x", "y"}, []string{"x", "b", "y", "d"}},
		{"append-when-full", []string{"a", "b"}, []string{"a", "b", "c"}, []string{"a", "b", "c"}},
		{"trailing-frees-trimmed", []string{"a", "b", "c"}, []string{"a"}, []string{"a"}},
		{"all-gone", []string{"a", "b"}, nil, nil},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := assignTopSlots(testCase.previous, testCase.live)
			if len(got) == 0 && len(testCase.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, testCase.want) {
				t.Fatalf("assignTopSlots(%v, %v)=%v, want %v", testCase.previous, testCase.live, got, testCase.want)
			}
		})
	}
}

// The reserve column reads the ledger's per-scope charge (AIRA-192), and keeps
// its two states apart: an established number, or nothing at all. A zero is a
// REAL charge and must not collapse into the absence beside it.
//
// The cap cases are here on purpose, as the false-pass guard: a scope carrying
// only a memory.max — the whole delegate-ram population, and every scope in a
// daemon-down listing — is UNEVALUATED, because a containment ceiling is not
// evidence of a grant. That is the AIRA-192 defect stated as a case.
func TestTopReserveKeepsItsTwoStatesApart(t *testing.T) {
	numeric, uncapped := "2147483648", "max"
	established, zero, negative := int64(2*gib), int64(0), int64(-1)
	for _, testCase := range []struct {
		name   string
		record runner.ConfineRecord
		want   topReserve
		text   string
	}{
		{"set", runner.ConfineRecord{ReserveBytes: &established}, topReserve{Bytes: 2 * gib, State: topReserveSet}, "2048M"},
		{"zero-is-a-real-charge", runner.ConfineRecord{ReserveBytes: &zero}, topReserve{State: topReserveSet}, "0M"},
		{"nil", runner.ConfineRecord{}, topReserve{State: topReserveUnevaluated}, "unevaluated"},
		{"negative-is-not-a-byte-count", runner.ConfineRecord{ReserveBytes: &negative}, topReserve{State: topReserveUnevaluated}, "unevaluated"},
		{"cap-alone-is-not-a-reserve", runner.ConfineRecord{Cap: &numeric}, topReserve{State: topReserveUnevaluated}, "unevaluated"},
		{"uncapped-with-no-grant", runner.ConfineRecord{Cap: &uncapped}, topReserve{State: topReserveUnevaluated}, "unevaluated"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			got := topReserveFor(testCase.record)
			if got != testCase.want {
				t.Fatalf("topReserveFor=%+v, want %+v", got, testCase.want)
			}
			if got.String() != testCase.text {
				t.Fatalf("rendered %q, want %q", got.String(), testCase.text)
			}
		})
	}
}

// The slot table survives the REDUCER, not just the viewmodel function: the top
// panel's model is rebuilt on every fetch result, and the slots have to come
// from state each time or requirement 7 holds only in the unit test.
func TestTopControllerHoldsSlotsAcrossFetchResults(t *testing.T) {
	state := newTUIStateForViews(8, topOnlyViews, nil)
	if state.Active != viewTop {
		t.Fatalf("active=%s, want the top view", state.Active)
	}
	// One turn of the REAL loop: the pending tick fires (or the first fetch is
	// requested), the reply lands, and the reducer decides whether to schedule the
	// next tick. Driving it any other way would leave the one-tick-in-flight rule
	// untested and let a build that queues a backlog of fetches pass.
	deliver := func(state tuiState, listing runner.ConfineListResult) (tuiState, []tuiCmd) {
		if state.PendingRefresh[viewTop] {
			state, _ = onTUIRefreshDue(state, viewTop)
		} else {
			state, _ = requestPanelRefresh(state, viewTop)
		}
		panel := state.Panels[viewTop]
		return onTUIFetchResult(state, fetchResult{View: viewTop, Generation: panel.InFlightGeneration, Top: &listing})
	}
	alpha := topTestRecord("CONFINE-alpha-101-aa", "alpha", 2*gib, gib)
	bravo := topTestRecord("CONFINE-bravo-102-bb", "bravo", 3*gib, gib)
	state, _ = deliver(state, topTestListing(topTestFrame(), alpha, bravo))
	first := topRowSlots(state.Panels[viewTop].Model)

	// bravo exits, then a NEW scope whose id sorts first arrives.
	state, _ = deliver(state, topTestListing(topTestFrame(), alpha))
	aaron := topTestRecord("CONFINE-aaron-103-cc", "aaron", 4*gib, gib)
	state, commands := deliver(state, topTestListing(topTestFrame(), aaron, alpha))
	after := topRowSlots(state.Panels[viewTop].Model)
	if after["CONFINE-alpha-101-aa"] != first["CONFINE-alpha-101-aa"] {
		t.Fatalf("alpha moved through the reducer: %v then %v", first, after)
	}
	if after["CONFINE-aaron-103-cc"] != "1" {
		t.Fatalf("the later admission took slot %s, want the freed slot 1", after["CONFINE-aaron-103-cc"])
	}
	// And the live tick keeps itself going while the view is on screen.
	if len(commands) != 1 || commands[0].Kind != cmdScheduleRefresh || commands[0].View != viewTop || commands[0].Backoff != topRefreshInterval {
		t.Fatalf("commands=%+v, want one %v tick for the top view", commands, topRefreshInterval)
	}
}

// The tick is bounded by what the operator is looking at. A panel nobody is
// watching must not poll the daemon once a second for a cgroup scan.
func TestTopControllerTicksOnlyWhileTheViewIsActive(t *testing.T) {
	state := newTUIState(8)
	state.Active = viewTickets
	state, _ = requestPanelRefresh(state, viewTop)
	listing := topTestListing(topTestFrame(), topTestRecord("CONFINE-alpha-101-aa", "alpha", gib, gib))
	state, commands := onTUIFetchResult(state, fetchResult{
		View: viewTop, Generation: state.Panels[viewTop].InFlightGeneration, Top: &listing,
	})
	if len(commands) != 0 {
		t.Fatalf("commands=%+v, want no tick while another view is active", commands)
	}
	// Selecting it starts it.
	state, commands = onTUIKey(state, '7', nil)
	if state.Active != viewTop {
		t.Fatalf("active=%s, want the top view on key 7", state.Active)
	}
	if len(commands) != 1 || commands[0].Kind != cmdFetch || commands[0].View != viewTop {
		t.Fatalf("commands=%+v, want the top view's first fetch on activation", commands)
	}
}

// A viewTop result carrying no listing is a MALFORMED fetch, not an empty slice.
// Reporting it as an error and keeping the previous model and slots is the
// honest response; rendering an empty table would state that the slice is idle.
func TestTopControllerMalformedFetchKeepsTheLastModelAndSlots(t *testing.T) {
	state := newTUIStateForViews(8, topOnlyViews, nil)
	state, _ = requestPanelRefresh(state, viewTop)
	listing := topTestListing(topTestFrame(), topTestRecord("CONFINE-alpha-101-aa", "alpha", 2*gib, gib))
	state, _ = onTUIFetchResult(state, fetchResult{View: viewTop, Generation: state.Panels[viewTop].InFlightGeneration, Top: &listing})
	before, tick := state.Panels[viewTop].Model, cloneTopTick(state.Top)

	state, _ = requestPanelRefresh(state, viewTop)
	state, _ = onTUIFetchResult(state, fetchResult{View: viewTop, Generation: state.Panels[viewTop].InFlightGeneration})
	panel := state.Panels[viewTop]
	if panel.Status != panelError || panel.ErrorCode != tuiDecodeError {
		t.Fatalf("panel=%+v, want an error naming %s", panel, tuiDecodeError)
	}
	if !reflect.DeepEqual(panel.Model.Rows, before.Rows) || !reflect.DeepEqual(state.Top, tick) {
		t.Fatalf("a malformed fetch discarded the last model/state: rows=%+v state=%+v", panel.Model.Rows, state.Top)
	}
}

// `aira top` refuses --json and positional arguments BEFORE it touches a
// dispatcher or a project, so both refusals are reachable without a daemon.
func TestTopCLIRefusesJSONAndPositionals(t *testing.T) {
	for _, testCase := range []struct {
		name string
		argv []string
	}{
		{"json", []string{"top", "--json"}},
		{"positional", []string{"top", "extra"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if exit := runWithInput(testCase.argv, &stdout, &stderr, strings.NewReader("")); exit == 0 {
				t.Fatalf("exit=0 for %v; stdout=%q stderr=%q", testCase.argv, stdout.String(), stderr.String())
			}
		})
	}
}

// `top` resolves no project, so it must REFUSE --scope-dir rather than accept
// and discard it (AIRA-82's rule, applied to the new verb).
func TestTopCLIRefusesScopeDir(t *testing.T) {
	if verbAcceptsScopeDir("top") {
		t.Fatal("top accepts --scope-dir, but it resolves no project scope")
	}
}

// topSmokeDispatcher answers exactly what `aira top` asks for and refuses
// everything else, so a runtime that dispatched a project-scoped verb (or opened
// the event-watch loop it has no project for) fails here rather than silently
// spinning a reconnect backoff behind the view.
type topSmokeDispatcher struct {
	mu       sync.Mutex
	calls    int
	unwanted []string
}

func (d *topSmokeDispatcher) Dispatch(_ context.Context, scope daemon.WorktreeScope, request core.Request) core.Response {
	d.mu.Lock()
	defer d.mu.Unlock()
	if request.Verb != "confine-list" || scope.WorktreeID != "" || scope.Root != "" {
		d.unwanted = append(d.unwanted, request.Verb)
		return core.Response{Code: "E_UNKNOWN_VERB", Error: "unexpected " + request.Verb}
	}
	d.calls++
	raw, err := json.Marshal(topTestListing(&runner.ConfineSliceReserve{
		SystemMemTotalBytes: 64 * gib, SystemMemAvailableBytes: 40 * gib,
		SliceCurrentBytes: 8 * gib, SliceMaxBytes: 32 * gib,
		SliceHighBytes: 28 * gib, SliceHighState: runner.ConfineSliceHighSet,
		GrantedBytes: 10 * gib, CeilingBytes: 20 * gib, Jobs: 2, ScopeJobs: 2, FreezePhase: "idle",
		// AIRA-361: the small-job lane is on and holds bravo.
		GrantedEstablished: true, LaneCapacityBytes: 8 * gib, LaneJobMaxBytes: gib, LaneUsedBytes: gib, LaneJobs: 1,
	}, topTestRecord("CONFINE-alpha-101-aa", "alpha", 4*gib, 3*gib),
		topSmallRecord(topTestRecord("CONFINE-bravo-102-bb", "bravo", gib, gib/2))))
	if err != nil {
		return core.Response{Code: "E_INTERNAL", Error: err.Error()}
	}
	return core.Response{OK: true, Code: "OK", RawData: raw}
}

func topSmallRecord(record runner.ConfineRecord) runner.ConfineRecord {
	record.Small = true
	return record
}

func (d *topSmokeDispatcher) snapshot() (int, []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls, append([]string(nil), d.unwanted...)
}

// End-to-end over the REAL runtime on a simulation screen: `aira top` starts,
// fetches, paints a bar and a row table, and quits. It is the one test here that
// crosses the face boundary, and it exists because everything above it asserts a
// model that a broken widget wiring would never render.
func TestTopRuntimeRendersAndQuits(t *testing.T) {
	dispatcher := &topSmokeDispatcher{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	screen := tcell.NewSimulationScreen("UTF-8")
	screen.SetSize(120, 30)
	runtime := newTopRuntime(ctx, dispatcher, nil, nil, nil, screen)
	drawn := make(chan struct{})
	var once sync.Once
	runtime.app.SetAfterDrawFunc(func(tcell.Screen) { once.Do(func() { close(drawn) }) })
	done := make(chan error, 1)
	go func() { done <- runtime.run() }()
	select {
	case <-drawn:
	case <-testdeadline.After(2 * time.Second):
		t.Fatal("initial draw timed out")
	}
	var rendered string
	eventuallyOnUI(t, runtime, 2*time.Second, func() bool {
		rendered = runtime.topBar.GetText(true)
		return strings.Contains(rendered, "total ")
	}, "the top bar never rendered its totals")
	if !strings.Contains(rendered, "total 65536M") || !strings.Contains(rendered, "┊ soft 28672M") {
		t.Fatalf("bar text=%q, want the totals and the soft-limit legend", rendered)
	}
	if !strings.Contains(rendered, "█") {
		t.Fatalf("bar text=%q, want painted regions", rendered)
	}
	// The block-character split reaches the terminal, crossing the renderTopBar
	// boundary the model tests above cannot: alpha (slot 0) reserves 4 GiB and uses
	// 3, so its region carries BOTH a solid used block and a shaded idle block, and
	// its idle glyph must not be blank — a blank there would be indistinguishable
	// from the free-RAM gap. GetText(true) strips the colour tags, so this half is
	// the plain glyphs and the legend key.
	if !strings.Contains(rendered, topBarIdleGlyph) {
		t.Fatalf("bar text=%q, want a shaded idle block for the reserved-but-unused headroom", rendered)
	}
	if !strings.Contains(rendered, topBarSolidGlyph+" in use") || !strings.Contains(rendered, topBarIdleGlyph+" reserved and idle") {
		t.Fatalf("bar text=%q, want the block-character key on the legend", rendered)
	}
	// The single-colour rule, checked with the tags LEFT IN (GetText(false)): the
	// ONE slot colour must tag both alpha's used █ and its idle ▒, so the job reads
	// as one bar rather than the two the old bright/dark shades produced.
	markup := onUI(t, runtime, func() string { return runtime.topBar.GetText(false) })
	alpha := topSlotColour(0)
	if !strings.Contains(markup, "["+alpha+"]"+topBarSolidGlyph+"[-]") ||
		!strings.Contains(markup, "["+alpha+"]"+topBarIdleGlyph+"[-]") {
		t.Fatalf("tagged bar=%q, want alpha's used █ and idle ▒ BOTH in the one colour %s", markup, alpha)
	}
	if count := onUI(t, runtime, func() int { return runtime.tables[viewTop].GetRowCount() }); count != 3 { // one header plus two scopes
		t.Fatalf("table rows=%d, want a header and two scopes", count)
	}
	// AIRA-361: the lane gauge and the small-lease marker reach the terminal. The
	// gauge is read from the DRAWN cells (the panel title), not widget text.
	if want, drawnText := "System RAM · small-job lane 1024M/8192M, 1 job, max 1024M each",
		onUI(t, runtime, func() string { return simulationText(screen) }); !strings.Contains(drawnText, want) {
		t.Fatalf("screen=\n%s\nwant the lane gauge %q", drawnText, want)
	}
	if cell := onUI(t, runtime, func() string { return runtime.tables[viewTop].GetCell(2, 6).Text }); !strings.Contains(cell, "1024M lane") {
		t.Fatalf("bravo RESERVATION cell=%q, want the small-lease marker", cell)
	}
	screen.InjectKey(tcell.KeyRune, 'q', tcell.ModNone)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run=%v", err)
		}
	case <-testdeadline.After(5 * time.Second):
		t.Fatal("quit timed out")
	}
	calls, unwanted := dispatcher.snapshot()
	if calls == 0 {
		t.Fatal("the top view never dispatched confine-list")
	}
	if len(unwanted) != 0 {
		t.Fatalf("top dispatched %v with a project scope or an unexpected verb; it resolves no project", unwanted)
	}
}

// AIRA-135 (e). The column SET, and its values, against data that would have been
// truncated or meaningless under AIRA-127's columns.
//
// The record is deliberately built to blow every old hard-sized column: a 42 GiB
// reservation whose M-suffixed value does not fit a narrow RESERVE column, a long
// hex-looking scope id and owner, and a real wrapped command. What is asserted is
// the exact header list and the exact cell list -- not "contains" -- because the
// whole ticket is that the OLD columns had to GO, and a widening-only change
// would satisfy any weaker assertion.
//
// AIRA-137 adds RAM and CPU CORES between RESERVATION and COMMAND, so the exact
// list is asserted with them in place; COMMAND stays LAST, which is the property
// the width behaviour above depends on.
//
// AIRA-265 adds a SESSION column just before COMMAND. This record's owner is a
// 64-hex worktree id -- exactly the value AIRA-135 dropped for crowding -- so the
// SESSION cell must render its 8-char PREFIX, and the FULL hex must stay off
// screen: the column brings the identity back without bringing the hex back.
//
// verifies: AIRA-135
// verifies: AIRA-137
// verifies: AIRA-233 — AGE re-added (compact) after LIVE; dropped set is now OWNER/SCOPE-ID/RSS
// verifies: AIRA-265 — SESSION column before COMMAND; a 64-hex worktree owner shows only its prefix
func TestTopViewModelColumnsAreSlotNamePIDLiveReservationCommand(t *testing.T) {
	command := "go test ./... -count=1"
	record := topTestRecord("CONFINE-heavy-suite-31415-9f3ac1de@session-9f3ac1de", "heavy-suite", 42160*(1<<20), 9*gib)
	record.Command = &command
	// A discovered worktree owner: app.hashID's 64 lowercase hex characters. This
	// is the crowding case AIRA-135 removed; AIRA-265 shows only the 8-char prefix.
	// The owner is deliberately DECOUPLED from the scope id (which ends in a
	// different "9f3ac1de" motif) so the expected prefix pins topSessionCell(owner)
	// specifically — not a coincidence with the scope id's own last 8 bytes.
	record.Owner = strings.Repeat("4f9ec70c", 8)
	age := int64(93784) // 1d2h3m4s -> compact "1d2h"
	record.AgeSeconds = &age
	model, _ := topViewModel(topTick{}, topTestListing(topTestFrame(), record))

	wantHeaders := []string{"SLOT", "NAME", "PID", "LIVE", "AGE", "EST", "RESERVATION", "RAM", "CPU CORES", "VRAM", "SESSION", "COMMAND"}
	if !reflect.DeepEqual(model.Headers, wantHeaders) {
		t.Fatalf("headers=%v, want %v", model.Headers, wantHeaders)
	}
	if model.Headers[len(model.Headers)-1] != "COMMAND" {
		t.Fatalf("COMMAND is not the last column: %v", model.Headers)
	}
	if len(model.Rows) != 1 {
		t.Fatalf("rows=%+v, want one", model.Rows)
	}
	// AGE is the record's age rendered in the compact two-unit form. RAM is the
	// record's live memory.current (9 GiB), CPU is unevaluated on this single tick
	// because a rate needs two samples, VRAM is unevaluated because this fixture
	// record carries no daemon-stamped VRAM reservation (AIRA-269: a real listing
	// stamps it via ApplyConfineScopeVRAM), and SESSION is the worktree owner's
	// 8-char prefix (never the full hex).
	wantCells := []string{"0", "heavy-suite", "4242", "yes", "1d2h", "?", "42160M", "9216M", "unevaluated", "unevaluated", "4f9ec70c", command}
	if !reflect.DeepEqual(model.Rows[0].Cells, wantCells) {
		t.Fatalf("cells=%v, want %v", model.Rows[0].Cells, wantCells)
	}
	// Every cell is present in full: nothing in the viewmodel may pre-truncate a
	// value, because the table is the only thing that knows the terminal's width.
	// (The SESSION prefix is a deliberate AIRA-265 identity handle, not a
	// width-truncation of a value the table would otherwise clamp.)
	for index, cell := range model.Rows[0].Cells {
		if cell != wantCells[index] {
			t.Fatalf("cell %d=%q, want the untruncated %q", index, cell, wantCells[index])
		}
	}
	// The dropped columns must be gone from the header row AND from the data, or
	// the hex is still on screen under a different name. (AGE was re-added
	// 2026-09-13 in a compact form and is no longer in this list.) The FULL 64-hex
	// owner and the full scope id must both be absent: SESSION shows only a prefix.
	for _, gone := range []string{"OWNER", "SCOPE-ID", "RSS"} {
		if containsString(model.Headers, gone) {
			t.Fatalf("headers still carry the dropped column %s: %v", gone, model.Headers)
		}
	}
	for _, gone := range []string{record.Owner, record.ScopeID} {
		if containsString(model.Rows[0].Cells, gone) {
			t.Fatalf("row still renders the dropped value %q: %v", gone, model.Rows[0].Cells)
		}
	}
}

// A command that could not be established renders as "unevaluated", never as a
// blank cell -- a blank would read as a job running nothing at all.
//
// verifies: AIRA-135
func TestTopCommandCellSaysUnevaluatedAndIsTerminalSafe(t *testing.T) {
	if got := topCommandCell(nil); got != "unevaluated" {
		t.Fatalf("topCommandCell(nil)=%q, want unevaluated", got)
	}
	plain := "go build ./..."
	if got := topCommandCell(&plain); got != plain {
		t.Fatalf("topCommandCell=%q, want %q unchanged", got, plain)
	}
	// The value is another process's argv reaching a terminal. A control
	// character that could rewrite the line, and tview's own colour-tag syntax,
	// must both survive as VISIBLE TEXT rather than being executed or swallowed.
	hostile := "sh -c \x1b[2Kwiped\ttab [red]not-a-tag"
	got := topCommandCell(&hostile)
	if strings.ContainsAny(got, "\x1b\t") {
		t.Fatalf("topCommandCell=%q, want the control characters escaped", got)
	}
	// tview parses colour tags in a table cell, so an ARGUMENT that looks like one
	// must arrive in tview's escaped form (`[red[]`) and never as a live tag.
	if strings.Contains(got, "[red]") {
		t.Fatalf("topCommandCell=%q, want tview's tag syntax neutralised", got)
	}
	if !strings.Contains(got, "[red[]") {
		t.Fatalf("topCommandCell=%q, want the argument preserved as escaped text", got)
	}
	if !strings.Contains(got, "not-a-tag") {
		t.Fatalf("topCommandCell=%q, want the rest of the argv intact", got)
	}
}

// topSessionCell surfaces the confining session (AIRA-265). Each arm is pinned:
// an attested name and an inferred "@cwd-" hint show verbatim; a 64-hex worktree
// owner collapses to its 8-char prefix (the AIRA-135 hex must not return); and a
// missing/"unknown" owner falls back to the supervisor PID rather than a blank or
// a fabricated name.
//
// verifies: AIRA-265
func TestTopSessionCellSurfacesTheSessionWithoutTheHex(t *testing.T) {
	pid := 4242
	worktree := strings.Repeat("4f9ec70c", 8) // 64 lowercase hex: app.hashID's shape

	cases := []struct {
		name  string
		owner string
		want  string
	}{
		{"attested human name shows verbatim", "claude-stoner", "claude-stoner"},
		{"a short name is not mistaken for a hash", "deploy", "deploy"},
		{"inferred @cwd hint shows verbatim, @ kept", "@cwd-aira-265", "@cwd-aira-265"},
		{"64-hex worktree owner collapses to its prefix", worktree, "4f9ec70c"},
		{"literal unknown falls back to the PID", "unknown", "#4242"},
		{"an empty owner falls back to the PID", "", "#4242"},
		{"surrounding whitespace is trimmed", "  claude-stoner  ", "claude-stoner"},
		// Precision of the hash test: it is EXACTLY 64 lowercase hex, so neither a
		// 63-char near-miss nor a 64-char value carrying a non-hex rune is collapsed.
		{"63 hex chars is not a worktree hash", strings.Repeat("a", 63), strings.Repeat("a", 63)},
		{"64 chars with a non-hex rune is not a hash", "g" + strings.Repeat("a", 63), "g" + strings.Repeat("a", 63)},
		{"uppercase 64-hex is not app.hashID's output", strings.Repeat("4F9EC70C", 8), strings.Repeat("4F9EC70C", 8)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := topSessionCell(runner.ConfineRecord{Owner: tc.owner, SupervisorPID: &pid}, nil)
			if got != tc.want {
				t.Fatalf("topSessionCell(%q)=%q, want %q", tc.owner, got, tc.want)
			}
		})
	}

	// The PID fallback is honest about an unestablished PID rather than printing
	// "#unevaluated": with no owner AND no supervisor PID the cell is "unevaluated".
	if got, _ := topSessionCell(runner.ConfineRecord{Owner: "unknown"}, nil); got != "unevaluated" {
		t.Fatalf("topSessionCell(unknown, nil pid)=%q, want unevaluated", got)
	}
}

// The whole point of AIRA-265: a session that exports AIRA_CONFINE_OWNER (which
// reaches ConfineRecord.Owner) is now visible in `aira top`. Resolve the SESSION
// cell by HEADER NAME, not a fixed index, so the assertion survives column moves.
//
// verifies: AIRA-265
func TestTopViewModelSessionColumnShowsAnAttestedOwner(t *testing.T) {
	record := topTestRecord("CONFINE-suite-4242-abc@claude-stoner", "suite", 4*gib, 1*gib)
	record.Owner = "claude-stoner"
	model, _ := topViewModel(topTick{}, topTestListing(topTestFrame(), record))

	session := -1
	for i, header := range model.Headers {
		if header == "SESSION" {
			session = i
		}
	}
	if session < 0 {
		t.Fatalf("no SESSION column in headers: %v", model.Headers)
	}
	if len(model.Rows) != 1 {
		t.Fatalf("rows=%+v, want one", model.Rows)
	}
	if got := model.Rows[0].Cells[session]; got != "claude-stoner" {
		t.Fatalf("SESSION cell=%q, want the attested owner claude-stoner", got)
	}
}

// AIRA-135 (c)+(d). The used/idle split INSIDE one reservation's region, now
// drawn by BLOCK CHARACTER within ONE colour rather than by a second colour
// shade.
//
// Every case shares one frame so the byte-to-column mapping is a constant 1 GiB
// per column, and each asserts: the region's total width is still the
// RESERVATION (the next region must not move); the solid-fill span is exactly the
// live usage; the shaded-idle span is the rest; every column of the region is the
// SAME slot colour (the single-colour rule — the split is glyph, not hue); and an
// unevaluated usage draws the "usage unevaluated" mark across the whole span
// rather than a fabricated all-solid (100% used) or all-shaded (0% used) fill.
//
// verifies: AIRA-135
func TestTopBarRegionSplitsUsedFromReservedButUnused(t *testing.T) {
	const width = 64
	frame := &runner.ConfineSliceReserve{
		SystemMemTotalBytes: 64 * gib, SystemMemAvailableBytes: 64 * gib,
		SliceMaxBytes: 32 * gib, SliceHighState: runner.ConfineSliceHighNone,
	}
	for _, testCase := range []struct {
		name        string
		reserved    int64
		rss         *int64
		wantUsed    int64
		wantKnown   bool
		wantSolid   int
		wantIdle    int
		wantUnknown int
	}{
		{"half-used", 8 * gib, i64(4 * gib), 4 * gib, true, 4, 4, 0},
		{"fully-used", 8 * gib, i64(8 * gib), 8 * gib, true, 8, 0, 0},
		// A monitoring-lag overshoot right before an OOM. The used span is CLAMPED
		// to this region; it must never bleed into the next slot's. Clamped over-use
		// draws the whole span solid — honest "using at least its whole charge".
		{"used-exceeds-the-reservation", 8 * gib, i64(11 * gib), 8 * gib, true, 8, 0, 0},
		// An established zero is not an absence: the whole region is shaded idle.
		{"used-is-zero", 8 * gib, i64(0), 0, true, 0, 8, 0},
		// Unevaluated usage draws the unevaluated mark across the whole span, never
		// the all-solid or all-shaded fill a nil-means-zero build would paint.
		{"usage-unevaluated", 8 * gib, nil, 0, false, 0, 0, 8},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			record := topTestRecord("CONFINE-alpha-101-aa", "alpha", testCase.reserved, 0)
			record.RSSBytes = testCase.rss
			// A second scope AFTER it, to pin that the split cannot move the next
			// region's start or steal its columns.
			next := topTestRecord("CONFINE-bravo-102-bb", "bravo", 4*gib, 1*gib)
			model, _ := topViewModel(topTick{}, topTestListing(frame, record, next))
			region := model.Bar.Regions[0]
			if region.Size != testCase.reserved || region.Start != 0 {
				t.Fatalf("region=%+v, want the whole reservation from 0", region)
			}
			if region.UsedKnown != testCase.wantKnown || region.Used != testCase.wantUsed {
				t.Fatalf("region used=%d known=%v, want %d known=%v",
					region.Used, region.UsedKnown, testCase.wantUsed, testCase.wantKnown)
			}
			if after := model.Bar.Regions[1]; after.Start != testCase.reserved {
				t.Fatalf("next region starts at %d, want %d; the split moved it", after.Start, testCase.reserved)
			}

			cells := topBarCells(model.Bar, width)
			solid, idle, unknown := 0, 0, 0
			for column := 0; column < int(testCase.reserved/gib); column++ {
				cell := cells[column]
				if cell.Kind != topRegionScope || cell.Slot != 0 {
					t.Fatalf("column %d=%+v, want slot 0's own region", column, cell)
				}
				// Single colour throughout: the split is by glyph, so EVERY column of
				// the region — solid, idle or unevaluated — carries the one slot colour.
				if cell.Colour != region.Colour {
					t.Fatalf("column %d colour=%q, want the one slot colour %q", column, cell.Colour, region.Colour)
				}
				switch cell.Fill {
				case topFillIdle:
					idle++
				case topFillUnknown:
					unknown++
				default:
					solid++
				}
			}
			if solid != testCase.wantSolid || idle != testCase.wantIdle || unknown != testCase.wantUnknown {
				t.Fatalf("solid=%d idle=%d unknown=%d, want %d/%d/%d",
					solid, idle, unknown, testCase.wantSolid, testCase.wantIdle, testCase.wantUnknown)
			}
			// The NEXT region is untouched by this one's split.
			for column := int(testCase.reserved / gib); column < int(testCase.reserved/gib)+4; column++ {
				if cells[column].Slot != 1 {
					t.Fatalf("column %d=%+v, want the next slot's region", column, cells[column])
				}
			}
		})
	}
}

// AIRA-241 (owner, informed override of AIRA-135): a scope region's fill now
// splits into THREE tiers -- solid current, mostly-solid peak band, shaded
// quota remainder -- and each honesty edge case degrades independently rather
// than fabricating a peak that was never read.
//
// verifies: AIRA-241
func TestTopBarRegionSplitsCurrentPeakAndQuota(t *testing.T) {
	const width = 64
	// SystemMemTotalBytes 64 GiB over 64 columns puts exactly 1 GiB per column,
	// matching TestTopBarRegionSplitsUsedFromReservedButUnused's convention so
	// column boundaries can be asserted as plain GiB counts.
	frame := &runner.ConfineSliceReserve{
		SystemMemTotalBytes: 64 * gib, SystemMemAvailableBytes: 64 * gib,
		SliceMaxBytes: 32 * gib, SliceHighState: runner.ConfineSliceHighNone,
	}
	const reserved = 8 * gib
	for _, testCase := range []struct {
		name          string
		rss           *int64
		peak          *int64
		wantPeak      int64
		wantPeakKnown bool
		wantSolid     int
		wantPeakCols  int
		wantIdle      int
		wantUnknown   int
	}{
		// (a) current < peak < quota: solid...peak-band...idle-remainder at the
		// exact GiB boundaries.
		{"current-lt-peak-lt-quota", i64(3 * gib), i64(6 * gib), 6 * gib, true, 3, 3, 2, 0},
		// An equal-width peak and idle band. A mutation that swapped which
		// boundary comparison feeds which fill (peakEnd/idle vs usedEnd/peak)
		// would still produce solid=2/peak=3/idle=3 here -- the SAME per-tier
		// counts as the correct output -- so only the sequence-order check
		// below, not the counts above, can catch that particular mutation.
		{"peak-and-idle-bands-equal-width", i64(2 * gib), i64(5 * gib), 5 * gib, true, 2, 3, 3, 0},
		// (b) peak unevaluated: NO peak band at all -- byte-identical to the old
		// two-tier fill (solid to current, idle for the rest). The pre-existing
		// TestTopBarRegionSplitsUsedFromReservedButUnused, run unmodified against
		// this same implementation, is the stronger version of this proof: it
		// asserts the exact two-tier output with no knowledge of Peak at all.
		{"peak-nil-is-byte-identical-to-two-tier", i64(4 * gib), nil, 0, false, 4, 0, 4, 0},
		// (c) peak == current: zero-width band, so no peak glyph is drawn, but
		// Peak/PeakKnown still carry the real reading (PeakKnown=true).
		{"peak-equals-current-no-band", i64(5 * gib), i64(5 * gib), 5 * gib, true, 5, 0, 3, 0},
		// A stale/skewed peak reading BELOW current is raised to it (the max()
		// half of the clamp): the MODEL's Peak is pinned to `used`, not the raw
		// reading, which is what stops a swapped-back clamp from reading as
		// "no band" for the wrong reason.
		{"peak-below-current-clamped-up-to-it", i64(6 * gib), i64(2 * gib), 6 * gib, true, 6, 0, 2, 0},
		// (d) peak >= quota: the band runs to the region's right edge and there
		// is no idle remainder at all -- both an exact-match and an over-shoot.
		// The MODEL's Peak is pinned to `reserved` (not the raw over-shoot
		// reading) so a removed upper clamp is caught even though the cell
		// output alone cannot distinguish it (the column loop is itself bounded
		// by the region's own width).
		{"peak-exactly-quota-no-idle-remainder", i64(2 * gib), i64(8 * gib), 8 * gib, true, 2, 6, 0, 0},
		{"peak-exceeds-quota-clamped-to-it", i64(2 * gib), i64(11 * gib), 8 * gib, true, 2, 6, 0, 0},
		// (e) current unevaluated: the WHOLE region is the unknown glyph, even
		// though the MODEL still carries a real, known Peak (computed from
		// Used=0 since UsedKnown is false) -- current gates the RENDERED split,
		// not whether Peak itself gets computed.
		{"current-unevaluated-ignores-peak", nil, i64(6 * gib), 6 * gib, true, 0, 0, 0, 8},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			record := topTestRecord("CONFINE-alpha-101-aa", "alpha", reserved, 0)
			record.RSSBytes = testCase.rss
			record.PeakRSS = testCase.peak
			// A second scope AFTER it, exactly as the two-tier test does, so the
			// 3-way split cannot move the next region's start or steal its
			// columns.
			next := topTestRecord("CONFINE-bravo-102-bb", "bravo", 4*gib, 1*gib)
			model, _ := topViewModel(topTick{}, topTestListing(frame, record, next))
			region := model.Bar.Regions[0]
			if after := model.Bar.Regions[1]; after.Start != reserved {
				t.Fatalf("next region starts at %d, want %d; the split moved it", after.Start, reserved)
			}
			// Pin the MODEL's own Peak/PeakKnown, not just the rendered cells:
			// topBarCells' loop is bounded by the region's own width, so an
			// unclamped Peak that overshoots the quota can still render the
			// right number of ▓ columns by accident. Asserting the model value
			// directly is what actually pins topPeakWithin's clamp.
			if region.PeakKnown != testCase.wantPeakKnown || region.Peak != testCase.wantPeak {
				t.Fatalf("region peak=%d known=%v, want %d known=%v",
					region.Peak, region.PeakKnown, testCase.wantPeak, testCase.wantPeakKnown)
			}

			cells := topBarCells(model.Bar, width)
			solid, peak, idle, unknown := 0, 0, 0, 0
			for column := 0; column < int(reserved/gib); column++ {
				cell := cells[column]
				if cell.Kind != topRegionScope || cell.Slot != 0 {
					t.Fatalf("column %d=%+v, want slot 0's own region", column, cell)
				}
				if cell.Colour != region.Colour {
					t.Fatalf("column %d colour=%q, want the one slot colour %q (AIRA-135 single colour)", column, cell.Colour, region.Colour)
				}
				switch cell.Fill {
				case topFillPeak:
					peak++
				case topFillIdle:
					idle++
				case topFillUnknown:
					unknown++
				default:
					solid++
				}
			}
			if solid != testCase.wantSolid || peak != testCase.wantPeakCols || idle != testCase.wantIdle || unknown != testCase.wantUnknown {
				t.Fatalf("solid=%d peak=%d idle=%d unknown=%d, want %d/%d/%d/%d",
					solid, peak, idle, unknown, testCase.wantSolid, testCase.wantPeakCols, testCase.wantIdle, testCase.wantUnknown)
			}
			// The tiers must appear in the fixed left-to-right ORDER solid, peak,
			// idle. The per-tier counts above cannot tell a correct bar from one
			// whose peak/idle boundary comparisons were swapped whenever the two
			// bands happen to be the same width (the "equal-width" case above is
			// exactly that); this sequence check can.
			if testCase.wantPeakCols > 0 || testCase.wantIdle > 0 {
				var sawPeak, sawIdle bool
				for column := 0; column < int(reserved/gib); column++ {
					switch cells[column].Fill {
					case topFillSolid:
						if sawPeak || sawIdle {
							t.Fatalf("column %d is solid after a peak/idle column; want solid before peak before idle", column)
						}
					case topFillPeak:
						sawPeak = true
						if sawIdle {
							t.Fatalf("column %d is peak after an idle column; want peak before idle", column)
						}
					case topFillIdle:
						sawIdle = true
					}
				}
			}
		})
	}
}

// The scope-less aggregate, the free gap and the out-of-slice grey carry no
// per-scope usage reading, so none of them is ever split.
//
// verifies: AIRA-135
func TestTopBarNonScopeRegionsAreNeverSplit(t *testing.T) {
	frame := &runner.ConfineSliceReserve{
		SystemMemTotalBytes: 64 * gib, SystemMemAvailableBytes: 40 * gib,
		SliceCurrentBytes: 10 * gib, SliceReclaimableBytes: 2 * gib,
		SliceMaxBytes: 32 * gib, SliceHighState: runner.ConfineSliceHighNone,
		ReservationJobs: 3, ReservationBytes: 2 * gib,
	}
	model, _ := topViewModel(topTick{}, topTestListing(frame,
		topTestRecord("CONFINE-alpha-101-aa", "alpha", 4*gib, 1*gib)))
	for _, region := range model.Bar.Regions {
		if region.Kind == topRegionScope {
			continue
		}
		if region.UsedKnown {
			t.Fatalf("region %+v carries a used/unused split it has no reading for", region)
		}
	}
	for _, cell := range topBarCells(model.Bar, 64) {
		if cell.Fill != topFillSolid && cell.Kind != topRegionScope {
			t.Fatalf("cell %+v is not solid but belongs to no scope region", cell)
		}
	}
}

// topBarGlyph maps each fill state to its block character. This is the whole of
// AIRA-135's single-colour scheme: used, idle and unevaluated are told apart by
// GLYPH, not by colour, so the three must be three distinct characters and the
// zero-value fill (every non-split column) must be the solid block.
//
// verifies: AIRA-135
func TestTopBarGlyphIsOneCharacterPerFillState(t *testing.T) {
	solid := topBarGlyph(topBarCell{Fill: topFillSolid})
	peak := topBarGlyph(topBarCell{Fill: topFillPeak})
	idle := topBarGlyph(topBarCell{Fill: topFillIdle})
	unknown := topBarGlyph(topBarCell{Fill: topFillUnknown})
	if topBarSolidGlyph != "█" {
		t.Fatalf("the solid glyph constant is %q, want the full block █", topBarSolidGlyph)
	}
	if solid != topBarSolidGlyph {
		t.Fatalf("solid glyph=%q, want the full block %q", solid, topBarSolidGlyph)
	}
	// AIRA-241 (owner, informed override of AIRA-135): the peak band reuses ▓,
	// the glyph AIRA-135 rejected for the idle tier on cell-size-legibility
	// grounds. It must still be a DISTINCT character from solid and idle so a
	// mutation collapsing it into either neighbour fails here. The literal
	// pins, like the pre-existing solid one above, catch a mutation that
	// swapped the peak and idle constants' VALUES (▓ for ▒ or vice versa),
	// which the distinctness checks alone would not.
	if topBarPeakGlyph != "▓" {
		t.Fatalf("the peak glyph constant is %q, want the mostly-solid block ▓", topBarPeakGlyph)
	}
	if topBarIdleGlyph != "▒" {
		t.Fatalf("the idle glyph constant is %q, want the medium-shaded block ▒", topBarIdleGlyph)
	}
	if peak != topBarPeakGlyph || peak == solid {
		t.Fatalf("peak glyph=%q, want the mostly-solid block %q distinct from solid %q", peak, topBarPeakGlyph, solid)
	}
	if idle != topBarIdleGlyph || idle == solid || idle == peak {
		t.Fatalf("idle glyph=%q, want a shaded block distinct from solid %q and peak %q", idle, solid, peak)
	}
	if unknown != topBarUnknownGlyph || unknown == solid || unknown == idle || unknown == peak {
		t.Fatalf("unknown glyph=%q, want a mark distinct from solid %q, peak %q and idle %q", unknown, solid, peak, idle)
	}
	// The zero value is solid, so an untouched cell (a used column, and every CPU
	// column) draws the full block with no special-casing.
	if got := topBarGlyph(topBarCell{}); got != topBarSolidGlyph {
		t.Fatalf("zero-value cell glyph=%q, want the solid block %q", got, topBarSolidGlyph)
	}
}

// The block-character scheme gets a key on the summary line, and each clause of
// it appears only when the glyph it names can be on screen: the solid/idle pair
// for an established-usage scope, and the "usage unevaluated" mark for one whose
// usage could not be read.
//
// This is a DELIBERATE behaviour change from the two-shade scheme, which showed
// no key at all for an all-unknown bar: under the block-character scheme the ?
// mark is on screen and needs explaining, so an all-unknown bar now DOES carry a
// key — the ? clause only.
//
// verifies: AIRA-135
func TestTopShadeLegendKeysTheGlyphsActuallyDrawn(t *testing.T) {
	frame := topTestFrame()
	split, _ := topViewModel(topTick{}, topTestListing(frame,
		topTestRecord("CONFINE-alpha-101-aa", "alpha", 4*gib, 1*gib)))
	got := topShadeLegend(split.Bar)
	if !strings.Contains(got, topBarSolidGlyph) || !strings.Contains(got, topBarIdleGlyph) {
		t.Fatalf("an established-usage bar's key=%q, want the solid and idle glyphs named", got)
	}
	if strings.Contains(got, topBarUnknownGlyph) {
		t.Fatalf("an established-usage bar's key=%q named the unevaluated mark it does not draw", got)
	}
	// AIRA-241. No PeakRSS was set on this fixture, so no peak band is drawn --
	// the key must not name a glyph that is not on screen.
	if strings.Contains(got, topBarPeakGlyph) {
		t.Fatalf("a bar with no peak band's key=%q named the peak glyph it does not draw", got)
	}
	peaked := topTestRecord("CONFINE-alpha-101-aa", "alpha", 4*gib, 1*gib)
	peaked.PeakRSS = i64(3 * gib)
	withPeak, _ := topViewModel(topTick{}, topTestListing(frame, peaked))
	if got := topShadeLegend(withPeak.Bar); !strings.Contains(got, topBarPeakGlyph) {
		t.Fatalf("a bar with a real peak band's key=%q, want the peak glyph named", got)
	}
	// PeakRSS == RSSBytes (a real reading, but no higher than current usage) is
	// PeakKnown=true with a ZERO-WIDTH band: no ▓ column is drawn, so the key
	// must not name it either. This pins the legend's gate as
	// "PeakKnown AND Peak > Used", not "PeakKnown" alone.
	reached := topTestRecord("CONFINE-alpha-101-aa", "alpha", 4*gib, 1*gib)
	reached.PeakRSS = reached.RSSBytes
	atPeak, _ := topViewModel(topTick{}, topTestListing(frame, reached))
	if got := topShadeLegend(atPeak.Bar); strings.Contains(got, topBarPeakGlyph) {
		t.Fatalf("a bar whose peak equals current (zero-width band)'s key=%q named the peak glyph it does not draw", got)
	}
	// Usage unevaluated for every drawn scope: the ? clause ONLY, not the
	// solid/idle pair, which describes a split that is not on this bar.
	unknown := topTestRecord("CONFINE-alpha-101-aa", "alpha", 4*gib, 0)
	unknown.RSSBytes = nil
	undivided, _ := topViewModel(topTick{}, topTestListing(frame, unknown))
	got = topShadeLegend(undivided.Bar)
	if !strings.Contains(got, topBarUnknownGlyph) {
		t.Fatalf("an all-unknown bar's key=%q, want the unevaluated mark named", got)
	}
	if strings.Contains(got, topBarIdleGlyph) {
		t.Fatalf("an all-unknown bar's key=%q named the idle glyph it does not draw", got)
	}
	// The CPU bar has scope regions but no used/idle split, so it carries no key —
	// and its UsedKnown-false scopes must not be mistaken for unevaluated-usage.
	if got := topShadeLegend(&topBar{Kind: topBarCPU, Regions: []topBarRegion{{Kind: topRegionScope}}}); got != "" {
		t.Fatalf("a CPU bar carried a block-character key %q", got)
	}
	if got := topShadeLegend(nil); got != "" {
		t.Fatalf("a nil bar carried the key %q", got)
	}
}

// AIRA-137 viewmodel tests. Same convention as AIRA-127/135 above: pure model
// assertions, no terminal, no golden screenshot.
//
// verifies: AIRA-137

// topTestCPUBase is an arbitrary but fixed sample instant. Tests move forward
// from it by an explicit interval, so no assertion here depends on a real clock.
const topTestCPUBase = int64(1_700_000_000_000_000_000)

// topTestCPUFrame is topTestFrame plus an established CPU frame.
func topTestCPUFrame(sampleNano, systemUsec, sliceUsec int64, cores int) *runner.ConfineSliceReserve {
	frame := topTestFrame()
	frame.CPUSampleUnixNano = sampleNano
	frame.SystemCPUUsageUsec, frame.SystemCPUKnown = systemUsec, true
	frame.SliceCPUUsageUsec, frame.SliceCPUKnown = sliceUsec, true
	frame.CPUCores = cores
	return frame
}

func topTestCPURecord(scopeID, name string, capBytes, rss, cpuUsec int64) runner.ConfineRecord {
	record := topTestRecord(scopeID, name, capBytes, rss)
	usec := cpuUsec
	record.CPUUsageUsec = &usec
	return record
}

// topRowCells maps scope id to one column's cell, by header name, so a test does
// not have to encode the column ORDER a different test already owns.
func topRowCells(t *testing.T, model panelModel, header string) map[string]string {
	t.Helper()
	column := -1
	for index, name := range model.Headers {
		if name == header {
			column = index
		}
	}
	if column < 0 {
		t.Fatalf("no %s column in %v", header, model.Headers)
	}
	cells := make(map[string]string, len(model.Rows))
	for _, row := range model.Rows {
		cells[row.ID] = row.Cells[column]
	}
	return cells
}

// (a) CPU is a RATE. The tick a scope first appears has no previous counter to
// difference against, so it has NO rate — not a zero, and not a full core. The
// next tick, given two real (counter, timestamp) samples, has a real number.
//
// Non-porous in both directions: an implementation that fabricated zero on the
// first tick fails the "unevaluated" assertion, and one that never established a
// rate at all fails the second tick's exact value. The value itself is chosen so
// a wrong denominator cannot coincide with it: 0.5 core over one second is
// 500000 usec, which differs from the raw counter, from the counter difference,
// and from any percent-of-machine reading (16 cores here).
func TestTopViewModelCPURateIsUnevaluatedOnTheFirstTickAndRealOnTheNext(t *testing.T) {
	first, state := topViewModel(topTick{}, topTestListing(
		topTestCPUFrame(topTestCPUBase, 10_000_000, 4_000_000, 16),
		topTestCPURecord("CONFINE-alpha-101-aa", "alpha", 4*gib, gib, 1_000_000)))
	if got := topRowCells(t, first, "CPU CORES")["CONFINE-alpha-101-aa"]; got != "unevaluated" {
		t.Fatalf("first-tick CPU cell=%q, want unevaluated", got)
	}
	if first.CPUBar == nil || first.CPUBar.Evaluated || first.CPUBar.Reason == "" {
		t.Fatalf("first-tick CPU bar=%+v, want unevaluated with a stated reason", first.CPUBar)
	}

	second, _ := topViewModel(state, topTestListing(
		topTestCPUFrame(topTestCPUBase+int64(time.Second), 12_000_000, 5_000_000, 16),
		topTestCPURecord("CONFINE-alpha-101-aa", "alpha", 4*gib, gib, 1_500_000)))
	if got := topRowCells(t, second, "CPU CORES")["CONFINE-alpha-101-aa"]; got != "0.50" {
		t.Fatalf("second-tick CPU cell=%q, want 0.50 cores", got)
	}
	bar := second.CPUBar
	if bar == nil || !bar.Evaluated {
		t.Fatalf("second-tick CPU bar=%+v, want an evaluated bar", bar)
	}
	if bar.Total != 16*topCPUMicroCores {
		t.Fatalf("CPU bar total=%d, want core count x one core", bar.Total)
	}
	// slice 1.0 core, of which 0.5 is alpha's: the unscoped remainder is the rest.
	if bar.Claimed != topCPUMicroCores {
		t.Fatalf("CPU bar claimed=%d, want the slice's whole 1.00 cores", bar.Claimed)
	}
	// system 2.0 cores minus the slice's 1.0.
	if !bar.OutsideKnown || bar.Outside != topCPUMicroCores {
		t.Fatalf("CPU bar outside=%d known=%v, want 1.00 cores established", bar.Outside, bar.OutsideKnown)
	}
}

// (b) A counter that reads LOWER than its own previous sample is UNEVALUATED.
// Not a negative rate, and — the direction that actually matters — not clamped
// to zero: clamping renders a cgroup counter reset, a reused scope id, or an
// accounting anomaly as a peacefully idle job, which hides the very thing the
// reading exists to surface.
func TestTopViewModelCPUCounterRegressionIsUnevaluatedNotClampedToZero(t *testing.T) {
	_, state := topViewModel(topTick{}, topTestListing(
		topTestCPUFrame(topTestCPUBase, 10_000_000, 4_000_000, 16),
		topTestCPURecord("CONFINE-alpha-101-aa", "alpha", 4*gib, gib, 9_000_000)))
	// Every counter goes BACKWARDS: the scope's, the slice's and the machine's.
	regressed, _ := topViewModel(state, topTestListing(
		topTestCPUFrame(topTestCPUBase+int64(time.Second), 9_000_000, 3_000_000, 16),
		topTestCPURecord("CONFINE-alpha-101-aa", "alpha", 4*gib, gib, 8_000_000)))
	got := topRowCells(t, regressed, "CPU CORES")["CONFINE-alpha-101-aa"]
	if got != "unevaluated" {
		t.Fatalf("CPU cell after a counter regression=%q, want unevaluated (0.00 would read as idle)", got)
	}
	bar := regressed.CPUBar
	if bar == nil || !bar.Evaluated {
		t.Fatalf("CPU bar=%+v, want it still evaluated: the interval and core count are fine", bar)
	}
	// The regressed scope is not drawn, is COUNTED as undrawn, and the regressed
	// system counter leaves the grey unestablished rather than a fabricated zero.
	for _, region := range bar.Regions {
		if region.Kind == topRegionScope {
			t.Fatalf("a regressed counter was drawn as a region: %+v", region)
		}
	}
	if bar.OutsideKnown {
		t.Fatalf("outside=%d known, want unevaluated from a regressed system counter", bar.Outside)
	}
	if len(bar.Notes) == 0 {
		t.Fatalf("bar notes=%v, want the undrawn scope named", bar.Notes)
	}
}

// (c) An interval that is implausibly small, or stale, yields NO rate anywhere —
// never a divide-by-near-zero spike, and never a minutes-long average presented
// as current load.
//
// The small-interval case is non-porous by construction: 4000 usec of CPU over
// 1 ms of wall clock is FOUR cores if divided naively, a perfectly plausible
// number on this 16-core fixture, so nothing but the guard rejects it.
func TestTopViewModelCPURateIsUnevaluatedForAnUnusableInterval(t *testing.T) {
	cases := []struct {
		name    string
		elapsed time.Duration
	}{
		{"back-to-back-ticks", time.Millisecond},
		{"clock-stepped-backwards", -time.Second},
		{"sample-too-stale-to-be-current", 10 * time.Minute},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, state := topViewModel(topTick{}, topTestListing(
				topTestCPUFrame(topTestCPUBase, 10_000_000, 4_000_000, 16),
				topTestCPURecord("CONFINE-alpha-101-aa", "alpha", 4*gib, gib, 1_000_000)))
			next, _ := topViewModel(state, topTestListing(
				topTestCPUFrame(topTestCPUBase+int64(testCase.elapsed), 10_004_000, 4_004_000, 16),
				topTestCPURecord("CONFINE-alpha-101-aa", "alpha", 4*gib, gib, 1_004_000)))
			if got := topRowCells(t, next, "CPU CORES")["CONFINE-alpha-101-aa"]; got != "unevaluated" {
				t.Fatalf("CPU cell over a %s interval=%q, want unevaluated", testCase.elapsed, got)
			}
			bar := next.CPUBar
			if bar == nil || bar.Evaluated || bar.Reason == "" {
				t.Fatalf("CPU bar=%+v, want unevaluated with a stated reason", bar)
			}
			if cells := topBarCells(bar, 40); cells != nil {
				t.Fatalf("cells=%v, want none for an unevaluated bar", cells)
			}
		})
	}
	// The guard is a MINIMUM, not a rejection of every short interval: an ordinary
	// refresh tick must still produce a rate, or the whole view would be blank.
	if delta := topCPUDeltaBetween(
		topCPUSample{UnixNano: topTestCPUBase},
		topCPUSample{UnixNano: topTestCPUBase + int64(topRefreshInterval)}); !delta.OK {
		t.Fatalf("the ordinary refresh interval %s was rejected: %+v", topRefreshInterval, delta)
	}
}

// (d) CPU bar geometry: the region widths, their absolute offsets, and the
// columns they map to, across representative core-count and usage scenarios.
// Mirrors the RAM bar's own (d)-style test, over the SAME shared bar model and
// the SAME topBarColumn mapping.
func TestTopViewModelCPUBarRegionGeometry(t *testing.T) {
	type wantCPURegion struct {
		kind     topBarRegionKind
		start    int64
		size     int64
		startCol int
		endCol   int
	}
	const second = int64(time.Second)
	cases := []struct {
		name  string
		cores int
		width int
		// usec counters at tick two; tick one is all zeroes one second earlier, so
		// each counter IS its rate in microseconds of CPU per second.
		system, slice int64
		scopes        []int64

		wantClaimed    int64
		wantOutside    int64
		wantFree       int64
		wantOvercommit bool
		wantRegions    []wantCPURegion
	}{
		{
			// 4 cores at width 40: 0.1 core per column.
			name:  "four-cores-two-jobs-plus-unscoped-and-outside",
			cores: 4, width: 40,
			system: 3_000_000, slice: 2_000_000,
			scopes:      []int64{1_000_000, 500_000},
			wantClaimed: 2 * topCPUMicroCores,
			wantOutside: topCPUMicroCores,
			wantFree:    topCPUMicroCores,
			wantRegions: []wantCPURegion{
				{topRegionScope, 0, topCPUMicroCores, 0, 10},
				{topRegionScope, topCPUMicroCores, topCPUMicroCores / 2, 10, 15},
				// the slice's own 2.0 cores minus the 1.5 the two jobs account for.
				{topRegionScopeless, 3 * topCPUMicroCores / 2, topCPUMicroCores / 2, 15, 20},
				{topRegionFree, 2 * topCPUMicroCores, topCPUMicroCores, 20, 30},
				{topRegionOutside, 3 * topCPUMicroCores, topCPUMicroCores, 30, 40},
			},
		},
		{
			// A machine with nothing left: the job and the rest of the system
			// together exceed both cores. Free is zero and the state is NAMED.
			name:  "two-cores-saturated-and-over",
			cores: 2, width: 20,
			system: 2_500_000, slice: 1_500_000,
			scopes:         []int64{1_500_000},
			wantClaimed:    3 * topCPUMicroCores / 2,
			wantOutside:    topCPUMicroCores,
			wantFree:       0,
			wantOvercommit: true,
			wantRegions: []wantCPURegion{
				{topRegionScope, 0, 3 * topCPUMicroCores / 2, 0, 15},
				{topRegionOutside, topCPUMicroCores, topCPUMicroCores, 10, 20},
			},
		},
		{
			// One job whose rate exactly equals the slice's: no unscoped remainder
			// to draw, and the free gap absorbs the rest.
			name:  "eight-cores-single-job-accounts-for-the-whole-slice",
			cores: 8, width: 32,
			system: 4_000_000, slice: 2_000_000,
			scopes:      []int64{2_000_000},
			wantClaimed: 2 * topCPUMicroCores,
			wantOutside: 2 * topCPUMicroCores,
			wantFree:    4 * topCPUMicroCores,
			wantRegions: []wantCPURegion{
				{topRegionScope, 0, 2 * topCPUMicroCores, 0, 8},
				{topRegionFree, 2 * topCPUMicroCores, 4 * topCPUMicroCores, 8, 24},
				{topRegionOutside, 6 * topCPUMicroCores, 2 * topCPUMicroCores, 24, 32},
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			zero := make([]runner.ConfineRecord, 0, len(testCase.scopes))
			now := make([]runner.ConfineRecord, 0, len(testCase.scopes))
			for index, usec := range testCase.scopes {
				id := "CONFINE-job" + strconv.Itoa(index) + "-10" + strconv.Itoa(index) + "-aa"
				zero = append(zero, topTestCPURecord(id, "job"+strconv.Itoa(index), 4*gib, gib, 0))
				now = append(now, topTestCPURecord(id, "job"+strconv.Itoa(index), 4*gib, gib, usec))
			}
			_, state := topViewModel(topTick{}, topTestListing(
				topTestCPUFrame(topTestCPUBase, 0, 0, testCase.cores), zero...))
			model, _ := topViewModel(state, topTestListing(
				topTestCPUFrame(topTestCPUBase+second, testCase.system, testCase.slice, testCase.cores), now...))
			bar := model.CPUBar
			if bar == nil || !bar.Evaluated {
				t.Fatalf("CPU bar=%+v, want an evaluated bar", bar)
			}
			if bar.Total != int64(testCase.cores)*topCPUMicroCores {
				t.Fatalf("total=%d, want %d cores", bar.Total, testCase.cores)
			}
			if bar.Claimed != testCase.wantClaimed {
				t.Fatalf("claimed=%d, want %d", bar.Claimed, testCase.wantClaimed)
			}
			if !bar.OutsideKnown || bar.Outside != testCase.wantOutside {
				t.Fatalf("outside=%d known=%v, want %d established", bar.Outside, bar.OutsideKnown, testCase.wantOutside)
			}
			if bar.Free != testCase.wantFree {
				t.Fatalf("free=%d, want %d", bar.Free, testCase.wantFree)
			}
			if bar.Overcommitted != testCase.wantOvercommit {
				t.Fatalf("overcommitted=%v, want %v", bar.Overcommitted, testCase.wantOvercommit)
			}
			if len(bar.Regions) != len(testCase.wantRegions) {
				t.Fatalf("regions=%+v, want %d of them", bar.Regions, len(testCase.wantRegions))
			}
			for index, want := range testCase.wantRegions {
				got := bar.Regions[index]
				if got.Kind != want.kind || got.Start != want.start || got.Size != want.size {
					t.Fatalf("region %d = %+v, want kind=%d start=%d size=%d", index, got, want.kind, want.start, want.size)
				}
				startCol := topBarColumn(got.Start, bar.Total, testCase.width)
				endCol := topBarColumn(got.Start+got.Size, bar.Total, testCase.width)
				if startCol != want.startCol || endCol != want.endCol {
					t.Fatalf("region %d columns=[%d,%d), want [%d,%d)", index, startCol, endCol, want.startCol, want.endCol)
				}
			}
			// The grey is anchored to the RIGHT EDGE on this bar too, and every CPU
			// column is SOLID: a CPU rate has no reserved-and-idle remainder and no
			// unevaluated-usage split, so no CPU column is ever shaded or marked
			// unevaluated — including the scope spans, whose UsedKnown is false but
			// which topBarCells must not mistake for RAM's unevaluated-usage case.
			cells := topBarCells(bar, testCase.width)
			if len(cells) != testCase.width {
				t.Fatalf("cells=%d, want %d", len(cells), testCase.width)
			}
			if last := cells[testCase.width-1]; last.Kind != topRegionOutside {
				t.Fatalf("last column=%+v, want the out-of-slice region anchored right", last)
			}
			for _, cell := range cells {
				if cell.Fill != topFillSolid {
					t.Fatalf("a CPU bar column is not solid: %+v", cell)
				}
			}
		})
	}
}

// (e) One colour identity per job across every surface: the table row, the RAM
// bar's region, and the CPU bar's region are the same value.
//
// The fixture exists to break POSITION-based colouring, which is the plausible
// wrong implementation and the one a naive fixture cannot catch. The first slot
// is held by a scope that appears in NEITHER bar — an unevaluated reservation
// gives it no RAM region, and an unreadable CPU counter gives it no CPU region —
// so every later job's index within each Regions slice is one LESS than its slot.
// Colouring a region by its position therefore assigns each of them the previous
// job's colour, which this asserts against; colouring by the shared slot cannot.
func TestTopViewModelRAMAndCPURegionsShareTheRowColour(t *testing.T) {
	uncapped := "max"
	// alpha: slot 0, no RAM region (AIRA-192 — the daemon published no reserve for
	// it, and its uncapped memory.max is not a substitute), no CPU region (no
	// counter at all).
	alpha := topTestRecord("CONFINE-alpha-101-aa", "alpha", 2*gib, gib)
	alpha.Cap, alpha.ReserveBytes = &uncapped, nil
	bravo := topTestCPURecord("CONFINE-bravo-102-bb", "bravo", 4*gib, gib, 0)
	charlie := topTestCPURecord("CONFINE-charlie-103-cc", "charlie", 6*gib, gib, 0)
	_, state := topViewModel(topTick{}, topTestListing(
		topTestCPUFrame(topTestCPUBase, 0, 0, 16), alpha, bravo, charlie))

	bravoNow := topTestCPURecord("CONFINE-bravo-102-bb", "bravo", 4*gib, gib, 250_000)
	charlieNow := topTestCPURecord("CONFINE-charlie-103-cc", "charlie", 6*gib, gib, 750_000)
	model, _ := topViewModel(state, topTestListing(
		topTestCPUFrame(topTestCPUBase+int64(time.Second), 2_000_000, 1_000_000, 16),
		alpha, bravoNow, charlieNow))

	rows := topRowColours(model)
	if len(rows) != 3 {
		t.Fatalf("row colours=%v, want three rows", rows)
	}
	seen := map[string]bool{}
	for _, colour := range rows {
		if seen[colour] {
			t.Fatalf("two live jobs share a colour: %v", rows)
		}
		seen[colour] = true
	}
	byName := func(bar *topBar) map[string]string {
		colours := map[string]string{}
		for _, region := range bar.Regions {
			if region.Kind == topRegionScope {
				colours[region.Label] = region.Colour
			}
		}
		return colours
	}
	ram, cpu := byName(model.Bar), byName(model.CPUBar)
	// The slot-holder that appears in neither bar is what makes the indices shift.
	if _, drawn := ram["alpha"]; drawn {
		t.Fatalf("alpha has a RAM region despite an uncapped memory.max: %+v", model.Bar.Regions)
	}
	if _, drawn := cpu["alpha"]; drawn {
		t.Fatalf("alpha has a CPU region despite an unevaluated counter: %+v", model.CPUBar.Regions)
	}
	if len(ram) != 2 || len(cpu) != 2 {
		t.Fatalf("ram=%v cpu=%v, want bravo and charlie in each", ram, cpu)
	}
	for id, name := range map[string]string{"CONFINE-bravo-102-bb": "bravo", "CONFINE-charlie-103-cc": "charlie"} {
		if ram[name] != rows[id] {
			t.Fatalf("%s RAM region colour=%q, row colour=%q", name, ram[name], rows[id])
		}
		if cpu[name] != rows[id] {
			t.Fatalf("%s CPU region colour=%q, row colour=%q", name, cpu[name], rows[id])
		}
	}
}

// A scope whose CPU counter could not be read is NAMED, and its time is not
// silently redistributed: the unscoped span still reconciles the slice's own
// total against what the drawn jobs account for, and the note says so.
func TestTopViewModelCPUBarNamesScopesItCouldNotDraw(t *testing.T) {
	known := topTestCPURecord("CONFINE-alpha-101-aa", "alpha", 2*gib, gib, 0)
	blind := topTestRecord("CONFINE-bravo-102-bb", "bravo", 2*gib, gib) // no CPUUsageUsec at all
	_, state := topViewModel(topTick{}, topTestListing(
		topTestCPUFrame(topTestCPUBase, 0, 0, 4), known, blind))
	model, _ := topViewModel(state, topTestListing(
		topTestCPUFrame(topTestCPUBase+int64(time.Second), 2_000_000, 1_500_000, 4),
		topTestCPURecord("CONFINE-alpha-101-aa", "alpha", 2*gib, gib, 500_000), blind))

	if got := topRowCells(t, model, "CPU CORES")["CONFINE-bravo-102-bb"]; got != "unevaluated" {
		t.Fatalf("blind scope CPU cell=%q, want unevaluated", got)
	}
	bar := model.CPUBar
	scopes := 0
	for _, region := range bar.Regions {
		if region.Kind == topRegionScope {
			scopes++
		}
	}
	if scopes != 1 {
		t.Fatalf("CPU bar drew %d scope regions, want only the one with an established rate", scopes)
	}
	// slice 1.50 cores, of which the one drawn job accounts for 0.50.
	if bar.Claimed != 3*topCPUMicroCores/2 {
		t.Fatalf("claimed=%d, want the slice's whole 1.50 cores", bar.Claimed)
	}
	found := false
	for _, note := range bar.Notes {
		if strings.Contains(note, "unevaluated CPU rate") {
			found = true
		}
	}
	if !found {
		t.Fatalf("notes=%v, want the undrawn scope named", bar.Notes)
	}
}

// The RAM column is the live memory.current reading, and an unreadable one is
// named rather than shown as a job using nothing.
func TestTopViewModelRAMColumnNamesAnUnreadableReading(t *testing.T) {
	blind := topTestRecord("CONFINE-alpha-101-aa", "alpha", 2*gib, gib)
	blind.RSSBytes = nil
	used := topTestRecord("CONFINE-bravo-102-bb", "bravo", 4*gib, 1536*(1<<20))
	model, _ := topViewModel(topTick{}, topTestListing(topTestFrame(), blind, used))
	cells := topRowCells(t, model, "RAM")
	if cells["CONFINE-alpha-101-aa"] != "unevaluated" {
		t.Fatalf("unreadable RAM cell=%q, want unevaluated", cells["CONFINE-alpha-101-aa"])
	}
	if cells["CONFINE-bravo-102-bb"] != "1536M" {
		t.Fatalf("RAM cell=%q, want the live 1536M reading", cells["CONFINE-bravo-102-bb"])
	}
}

// AIRA-137 fix. topBarLegend must not end in its own newline: renderTopBar
// joins every following line (the marker legend, OVER-SUBSCRIBED, each note)
// with its OWN leading "\n", so a trailing one here doubles up into a blank
// line. At a panel's real fixed height that blank line pushes the last line
// off-panel rather than leaving a gap on screen — which is exactly what
// silently dropped the CPU panel's notes and OVER-SUBSCRIBED line.
func TestTopBarLegendHasNoTrailingNewline(t *testing.T) {
	bar := &topBar{Kind: topBarCPU, Total: topCPUMicroCores, Free: topCPUMicroCores}
	if legend := topBarLegend(bar); strings.HasSuffix(legend, "\n") {
		t.Fatalf("topBarLegend=%q, want no trailing newline", legend)
	}
}

// AIRA-137 fix. Drives renderTopBar exactly as it is really called — a
// *tview.TextView with a real rect, so GetInnerRect's width check takes the
// drawn path — and inspects the assembled text it hands to SetText. This is
// NOT a screenshot test (no screen, no Draw): it is the model-to-text
// assembly the smoke test's real screen would otherwise have to render to
// notice was broken. A worst-realistic-case bar (one note, OVER-SUBSCRIBED)
// must produce no blank line, and every line must fit inside the panel
// height each bar is actually given in buildWidgets.
func TestTopBarFitsItsPanelHeight(t *testing.T) {
	cases := []struct {
		kind   topBarKind
		height int
	}{
		{topBarRAM, topRAMBarHeight},
		{topBarCPU, topCPUBarHeight},
		{topBarVRAM, topVRAMBarHeight},
	}
	for _, testCase := range cases {
		t.Run(string(testCase.kind), func(t *testing.T) {
			bar := &topBar{
				Kind: testCase.kind, Evaluated: true,
				Total: 10 * topCPUMicroCores, Claimed: 9 * topCPUMicroCores,
				Outside: 2 * topCPUMicroCores, OutsideKnown: true, Overcommitted: true,
				Notes: []string{"one scope with an unevaluated rate not drawn"},
			}
			target := tview.NewTextView().SetDynamicColors(true).SetWrap(false)
			target.SetBorder(true)
			target.SetRect(0, 0, 80, testCase.height)
			r := &tuiRuntime{}
			r.renderTopBar(target, bar, panelState{Status: panelReady})
			text := target.GetText(true)
			lines := strings.Split(text, "\n")
			for _, line := range lines {
				if line == "" {
					t.Fatalf("rendered bar has a blank line, text=%q", text)
				}
			}
			if inner := testCase.height - 2; len(lines) > inner {
				t.Fatalf("rendered bar has %d lines, want <= %d (panel height %d minus its border), text=%q",
					len(lines), inner, testCase.height, text)
			}
			if !strings.Contains(text, "OVER-SUBSCRIBED") {
				t.Fatalf("rendered bar missing OVER-SUBSCRIBED, text=%q", text)
			}
			if !strings.Contains(text, "one scope with an unevaluated rate not drawn") {
				t.Fatalf("rendered bar missing its note, text=%q", text)
			}
		})
	}
}

// AIRA-276. The last column is COMMAND by default and DIRECTORY once the flag is
// set, header AND cells together, and nothing else about the row changes. The
// directory carries a newline and a tview colour tag: it is untrusted bytes with
// the same render-boundary treatment as the command.
//
// verifies: AIRA-276
func TestTopViewModelLastColumnSwapsBetweenCommandAndDirectory(t *testing.T) {
	command := "go test ./..."
	cwd := "/work/[red]proj\nx"
	record := topTestRecord("CONFINE-alpha-101-aa", "alpha", 2*gib, gib)
	record.Command = &command
	record.Cwd = &cwd
	listing := topTestListing(topTestFrame(), record)

	byCommand, tick := topViewModel(topTick{}, listing)
	if got := byCommand.Headers[len(byCommand.Headers)-1]; got != "COMMAND" {
		t.Fatalf("default last header=%q, want COMMAND", got)
	}
	cells := byCommand.Rows[0].Cells
	if cells[len(cells)-1] != command {
		t.Fatalf("default last cell=%q, want the command", cells[len(cells)-1])
	}
	if tick.ShowCwd {
		t.Fatalf("a tick built with the default flag turned it on")
	}

	byDir, tick := topViewModel(topTick{ShowCwd: true}, listing)
	if got := byDir.Headers[len(byDir.Headers)-1]; got != "DIRECTORY" {
		t.Fatalf("toggled last header=%q, want DIRECTORY", got)
	}
	dirCells := byDir.Rows[0].Cells
	if want := tview.Escape("/work/[red]proj" + `'\n'` + "x"); dirCells[len(dirCells)-1] != want {
		t.Fatalf("toggled last cell=%q, want %q", dirCells[len(dirCells)-1], want)
	}
	if !reflect.DeepEqual(dirCells[:len(dirCells)-1], cells[:len(cells)-1]) {
		t.Fatalf("toggling the column changed another cell: %v vs %v", dirCells, cells)
	}
	if !tick.ShowCwd {
		t.Fatalf("the next tick dropped the flag, so the column would flip back on the following refresh")
	}

	// An unknown directory is named, never blank, and the flag survives an
	// UNEVALUATED listing (which returns the previous tick unchanged).
	record.Cwd = nil
	unknown, _ := topViewModel(topTick{ShowCwd: true}, topTestListing(topTestFrame(), record))
	if got := unknown.Rows[0].Cells[len(unknown.Rows[0].Cells)-1]; got != "unevaluated" {
		t.Fatalf("unknown directory cell=%q, want unevaluated", got)
	}
	bad, kept := topViewModel(topTick{ShowCwd: true}, runner.ConfineListResult{Verdict: "unevaluated", Reason: "x"})
	if !kept.ShowCwd || bad.Headers[len(bad.Headers)-1] != "DIRECTORY" {
		t.Fatalf("an unevaluated listing lost the toggle: tick=%+v headers=%v", kept, bad.Headers)
	}
}

// The 'c' key flips the flag on the top view only, fetches afresh so the model
// is rebuilt, and the flag survives the reducer's state clone and the landing
// fetch (the two places a new field is most easily dropped).
//
// verifies: AIRA-276
func TestTopControllerCKeyTogglesTheLastColumn(t *testing.T) {
	state := newTUIStateForViews(8, topOnlyViews, nil)
	state, _ = requestPanelRefresh(state, viewTop)
	command, cwd := "make ci", "/work/proj"
	record := topTestRecord("CONFINE-alpha-101-aa", "alpha", 2*gib, gib)
	record.Command, record.Cwd = &command, &cwd
	listing := topTestListing(topTestFrame(), record)
	state, _ = onTUIFetchResult(state, fetchResult{View: viewTop, Generation: state.Panels[viewTop].InFlightGeneration, Top: &listing})

	state, commands := onTUIKey(state, 'c', nil)
	if !state.Top.ShowCwd {
		t.Fatalf("'c' on the top view did not set the flag")
	}
	// AIRA-434: the snapshot on screen is shown again at once, without a request.
	if model := state.Panels[viewTop].Model; len(commands) != 0 || model.Headers[len(model.Headers)-1] != "DIRECTORY" {
		t.Fatalf("commands=%+v headers=%v, want the model rebuilt at once", commands, model.Headers)
	}
	state, _ = requestPanelRefresh(state, viewTop)
	state, _ = onTUIFetchResult(state, fetchResult{View: viewTop, Generation: state.Panels[viewTop].InFlightGeneration, Top: &listing})
	model := state.Panels[viewTop].Model
	if model.Headers[len(model.Headers)-1] != "DIRECTORY" || model.Rows[0].Cells[len(model.Rows[0].Cells)-1] != cwd {
		t.Fatalf("after 'c' + fetch: headers=%v cells=%v, want the DIRECTORY column", model.Headers, model.Rows[0].Cells)
	}

	state, _ = onTUIKey(state, 'c', nil)
	if state.Top.ShowCwd {
		t.Fatalf("a second 'c' did not toggle back")
	}

	// Off the top view the key is inert.
	other := newTUIState(8)
	other.Active = viewTickets
	other, commands = onTUIKey(other, 'c', nil)
	if other.Top.ShowCwd || len(commands) != 0 {
		t.Fatalf("'c' off the top view changed state: flag=%v commands=%+v", other.Top.ShowCwd, commands)
	}
}

// AIRA-277. SESSION prefers a name the operator chose, then the tmux window the
// job was launched from, over the identifiers that carry no name (worktree hash,
// inferred "@cwd-" hint, bare PID). An empty or absent pane changes nothing.
//
// verifies: AIRA-277
func TestTopSessionCellPrefersPaneOverNamelessIdentifiers(t *testing.T) {
	pid := 4242
	hash := strings.Repeat("4f9ec70c", 8)
	pane := func(s string) *string { return &s }
	for _, tc := range []struct {
		name  string
		owner string
		pane  *string
		want  string
	}{
		{"hash owner, pane", hash, pane("deploy"), "deploy"},
		{"inferred owner, pane", "@cwd-proj", pane("deploy"), "deploy"},
		{"unknown owner, pane", runner.ConfineUnknownOwner, pane("deploy"), "deploy"},
		{"attested owner beats pane", "claude-stoner", pane("deploy"), "claude-stoner"},
		{"hash owner, not in tmux", hash, pane(""), "4f9ec70c"},
		{"hash owner, pane unestablished", hash, nil, "4f9ec70c"},
		{"unknown owner, no pane", runner.ConfineUnknownOwner, nil, "#4242"},
		{"hostile pane label is escaped", hash, pane("a[red]b\x1b"), tview.Escape("a[red]b'\\x1b'")},
	} {
		got, _ := topSessionCell(runner.ConfineRecord{Owner: tc.owner, SupervisorPID: &pid, Pane: tc.pane}, nil)
		if got != tc.want {
			t.Errorf("%s: topSessionCell=%q, want %q", tc.name, got, tc.want)
		}
	}
}

// AIRA-313. A Claude Code session owner (cc-<uuid>) is a long, nameless
// identifier like a worktree hash: SESSION shows the tmux window the job was
// launched from when there is one, else "cc-" plus the first 8 hex digits (short,
// groups one session's jobs, visibly not a worktree hash). A human-chosen owner
// that merely starts with "cc-" is still a chosen name and beats the pane.
//
// verifies: AIRA-313
func TestTopSessionCellClaudeSessionOwner(t *testing.T) {
	pid := 4242
	session := "cc-b6b9daa7-4e9b-4de2-b1be-fff8ea5fb6d2"
	pane := func(s string) *string { return &s }
	for _, tc := range []struct {
		name  string
		owner string
		pane  *string
		want  string
	}{
		{"session owner, pane", session, pane("deploy"), "deploy"},
		{"session owner, not in tmux", session, pane(""), "cc-b6b9daa7"},
		{"session owner, pane unestablished", session, nil, "cc-b6b9daa7"},
		{"chosen cc- name beats pane", "cc-deploy", pane("deploy-pane"), "cc-deploy"},
		{"chosen cc- name, no pane", "cc-deploy", nil, "cc-deploy"},
		{"codex session, pane", "codex-01890a5d-ac96-774b-bcce-b302099a8057", pane("deploy"), "deploy"},
		{"codex session, no pane", "codex-01890a5d-ac96-774b-bcce-b302099a8057", nil, "codex-099a8057"},
		{"chosen codex- name beats pane", "codex-review", pane("deploy"), "codex-review"},
	} {
		got, _ := topSessionCell(runner.ConfineRecord{Owner: tc.owner, SupervisorPID: &pid, Pane: tc.pane}, nil)
		if got != tc.want {
			t.Errorf("%s: topSessionCell=%q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestTopBarSliceAnonCacheAndOutsideConsumers(t *testing.T) {
	frame := topTestFrame()
	frame.SliceCurrentBytes = 16 * gib
	frame.SliceReclaimableBytes = 11 * gib
	frame.CeilingBasis = "system-pressure"
	frame.OutsideConsumers = []runner.ConfineOutsideConsumer{
		{PID: 123, Comm: "rust-analyzer", RSSBytes: 14 * gib},
		{PID: 456, Comm: "node[red]", RSSBytes: 6 * gib},
	}

	bar := topBarFor(frame, nil, 0, nil)
	if !bar.SliceUsageKnown || bar.SliceAnonBytes != 5*gib || bar.SliceCacheBytes != 11*gib {
		t.Fatalf("bar slice split=%+v, want SliceUsageKnown=true anon=5G cache=11G", bar)
	}
	joined := strings.Join(bar.Notes, "\n")
	if !strings.Contains(joined, "outside aira.slice: rust-analyzer 14336M, node[red[] 6144M") {
		t.Fatalf("bar notes=%v, want outside aira.slice with escaped comm", bar.Notes)
	}

	// False-pass guard: machine-reserve basis MUST NOT emit outside aira.slice note.
	frame.CeilingBasis = "machine-reserve"
	noNoteBar := topBarFor(frame, nil, 0, nil)
	if strings.Contains(strings.Join(noNoteBar.Notes, "\n"), "outside aira.slice") {
		t.Fatalf("machine-reserve basis unexpectedly emitted outside consumer note: %v", noNoteBar.Notes)
	}

	// False-pass guard: zero SliceCurrentBytes must leave SliceUsageKnown=false.
	frame.SliceCurrentBytes = 0
	frame.SliceReclaimableBytes = 0
	unknownUsageBar := topBarFor(frame, nil, 0, nil)
	if unknownUsageBar.SliceUsageKnown {
		t.Fatalf("zero SliceCurrentBytes fabricated SliceUsageKnown=true")
	}
}

func TestTopWasteHighlightBoundaries(t *testing.T) {
	makeRec := func(id string, pid int, age, reserve, rss int64, worker bool) runner.ConfineRecord {
		r := topTestRecord(id, id, reserve, rss)
		r.SupervisorPID = &pid
		r.AgeSeconds = &age
		r.Worker = worker
		return r
	}
	// The warning requires: !Worker, AgeSeconds >= 120, ReserveBytes >= 512M, RSSBytes < ReserveBytes/4.
	recs := []runner.ConfineRecord{
		makeRec("CONFINE-hit-101-aa", 4101, 120, 512<<20, (512<<20)/4-1, false), // hit: exact min age & reserve, rss < 1/4
		makeRec("CONFINE-young-102-bb", 4102, 119, 512<<20, 1<<20, false),       // miss: age 119 < 120
		makeRec("CONFINE-small-103-cc", 4103, 300, (512<<20)-1, 1<<20, false),   // miss: reserve < 512M
		makeRec("CONFINE-busy-104-dd", 4104, 300, 512<<20, (512<<20)/4, false),  // miss: rss == 1/4 (not strictly less)
		makeRec("CONFINE-worker-105-ee", 4105, 300, 1*gib, 10<<20, true),        // miss: orphan worker
	}
	queued := topQueuedTestRecord("CONFINE-queued-201-ff", "queued", 4*gib)
	qAge := int64(500)
	queued.AgeSeconds = &qAge

	listing := topTestListing(topTestFrame(), recs...)
	listing.Queued = []runner.ConfineRecord{queued}
	model, _ := topViewModel(topTick{}, listing)

	want := map[string]bool{
		"CONFINE-hit-101-aa":    true,
		"CONFINE-young-102-bb":  false,
		"CONFINE-small-103-cc":  false,
		"CONFINE-busy-104-dd":   false,
		"CONFINE-worker-105-ee": false,
		"CONFINE-queued-201-ff": false,
	}
	if len(model.Rows) != len(want) {
		t.Fatalf("rows=%d, want %d", len(model.Rows), len(want))
	}
	for _, row := range model.Rows {
		if marked := row.Styles[6] == cellWarn; marked != want[row.ID] {
			t.Errorf("row %s: reservation marked %v, want %v", row.ID, marked, want[row.ID])
		}
	}
}

func TestTopInspectorTextContainsFullMetadata(t *testing.T) {
	pin := 8 * gib
	peak := 3 * gib
	age := int64(245)
	longCmd := "pytest -v " + strings.Repeat("/some/very/long/test/path/test_mod.py ", 25)
	cwd := "/home/mark/worktree/project"
	rec := topTestRecord("CONFINE-insp-101-aa@session-a", "insp", 4*gib, 1536<<20)
	rec.PinBytes = &pin
	rec.PeakRSS = &peak
	rec.AgeSeconds = &age
	rec.Service = true
	rec.Small = true
	rec.AutoResized = true
	rec.BlockedBy = []string{"ram", "cpu"}
	rec.LaneWait = "kept"
	rec.Command = &longCmd
	rec.Cwd = &cwd

	tiers := []runner.ConfineSessionTier{{Owner: "session-a", Tier: "high"}}
	listing := topTestListing(topTestFrame(), rec)
	listing.SessionTiers = &tiers
	model, _ := topViewModel(topTick{}, listing)

	text := model.Rows[0].InspectorText
	for _, want := range []string{
		"scope_id: CONFINE-insp-101-aa@session-a",
		"owner: session-a",
		"tier: high",
		"booked: 4096M",
		"pin: 8192M",
		"cap: 4096M",
		"rss: 1536M",
		"peak: 3072M",
		"pid: 4242",
		"age: 4m5s",
		"service=true",
		"small=true",
		"auto_resized=true",
		"blocked_by=ram,cpu",
		"lane_wait=kept",
		"cwd: " + cwd,
		"command: " + longCmd,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("InspectorText missing %q:\n%s", want, text)
		}
	}
}

func TestTopSuggestedResizeCalculation(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	for _, tc := range []struct {
		name    string
		rss     *int64
		reserve *int64
		want    string
	}{
		{"floors at 256M", i64(50 << 20), i64(1024 << 20), "256M"},
		{"rounds up to 64M boundary", i64(200 << 20), i64(1024 << 20), "320M"},
		{"1.5x RSS when above 256M", i64(1024 << 20), i64(8192 << 20), "1536M"},
		{"empty when equal to reserve", i64(256 << 20), i64(384 << 20), ""},
		{"empty when above reserve", i64(900 << 20), i64(1024 << 20), ""},
		{"empty when rss nil", nil, i64(1024 << 20), ""},
		{"empty when reserve nil", i64(100 << 20), nil, ""},
	} {
		if got := topSuggestedResize(tc.rss, tc.reserve); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
