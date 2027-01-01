package main

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"aira/internal/runner"

	"github.com/gdamore/tcell/v2"
)

// allocTestList is synthetic: two sessions in two repositories, one session in
// both, a suite with two workers, a scope with no admission record, a VRAM job, and
// 200 queued jobs of which 64 are listed.
func allocTestList() runner.ConfineListResult {
	aira, clops, deploy, speed := "aira", "clops", "deploy-main", "speed-sweep"
	id, other := repoAira, repoClops
	size := func(gib float64) *int64 { v := int64(gib * (1 << 30)); return &v }
	job := func(name, owner string, pane, repo, repoName *string, reserve, used *int64, slots int64) runner.ConfineRecord {
		record := tierRecord(name, owner, pane, repo, repoName)
		record.ReserveBytes, record.RSSBytes, record.CPUReserved, record.VRAMBytes = reserve, used, &slots, new(int64)
		return record
	}
	suite := job("suite", ownerDeploy, &deploy, &id, &aira, size(1), size(0.5), 1)
	worker := func(n int) runner.ConfineRecord {
		record := job(fmt.Sprintf("worker-%d", n), ownerDeploy, &deploy, &id, &aira, size(2), size(1), 1)
		record.Worker = true
		return record
	}
	train := job("train", ownerSpeed, &speed, &other, &clops, size(20), size(2), 8)
	train.VRAMBytes = size(6)
	lost := job("lost", ownerSpeed, &speed, &id, &aira, nil, size(3), 0)
	lost.CPUReserved, lost.VRAMBytes = nil, nil
	list := tierList(nil, []runner.ConfineRecord{suite, worker(1), worker(2), train, lost, job("lint", ownerDeploy, &deploy, &other, &clops, size(0.2), size(0.1), 1)}, nil)
	list.SliceReserve.ScopeBytes = *size(1) + 2**size(2) + *size(20) + *size(0.2)
	list.SliceReserve.CeilingEffectiveBytes, list.SliceReserve.CPUCeilingCores, list.SliceReserve.VRAMBudgetBytes = 40<<30, 32, 12<<30
	owners, repos := []string{ownerDeploy, ownerSpeed, ownerOld, ownerIdle, ""}, []string{repoAira, repoClops, ""}
	for index := range 15 {
		list.QueuedByOwner = append(list.QueuedByOwner, runner.ConfineOwnerQueue{Owner: owners[index%5], Repo: repos[index%3], Queued: 200/15 + min(1, max(0, 5-index))})
	}
	for index := range 64 {
		list.Queued = append(list.Queued, tierRecord(fmt.Sprintf("queued-%d", index), ownerOld, nil, &id, &aira))
	}
	return list
}

// verifies: AIRA-442 — in both groupings: the groups' reserved RAM is the ledger's
// charge, a parent is the sum of its parts, a scope with no admission record is
// counted and not summed, a suite's workers add their reservations and no jobs, and
// the queue is all 200 jobs and not the 64 listed. Per-job VRAM use is nowhere.
// Mutations: the cap summed for the charge; an unknown reservation added as 0; the
// listed rows counted; workers left out.
func TestAllocSumsAreTheLedgers(t *testing.T) {
	list := allocTestList()
	want := map[bool]string{
		false: "clops 2 67 20.2G 2.1G 9 / 6.0G; aira 2 67 ≥5.0G 5.5G ≥3 / ?; ",
		true:  "speed-sweep 2 40 ≥20.0G 5.0G ≥8 / ≥6.0G; deploy-main 2 40 5.2G 2.6G 4 / -; ",
	}
	for _, bySession := range []bool{false, true} {
		var all allocSums
		groups := allocGroups(allocLeaves(list, topTick{}), tierSessions(list, nil, nil, tiersNow), allocState{BySession: bySession})
		for _, group := range groups {
			all.merge(group.sums)
			var parts allocSums
			for _, part := range group.parts {
				parts.merge(part.sums)
			}
			if parts != group.sums {
				t.Errorf("%s: parts %+v, group %+v", group.label, parts, group.sums)
			}
		}
		if all.ram.sum != list.SliceReserve.ScopeBytes || all.ram.unknown != 1 || all.run != 4 || all.queued != 200 {
			t.Errorf("by session %v: %+v, ledger %d", bySession, all, list.SliceReserve.ScopeBytes)
		}
		model := allocViewModel(list, topTick{}, tierSessions(list, nil, nil, tiersNow), allocState{BySession: bySession})
		var text strings.Builder
		for _, row := range model.Rows {
			if !strings.HasPrefix(row.Cells[0], " ") && row.Cells[1] != "0" {
				fmt.Fprintf(&text, "%s %s %s %s %s %s%s; ", row.Cells[0], row.Cells[1], row.Cells[2], row.Cells[4], row.Cells[5], row.Cells[6], row.Cells[7])
			}
		}
		if text.String() != want[bySession] {
			t.Errorf("by session %v:\n%s\nwant\n%s", bySession, text.String(), want[bySession])
		}
		if model.Headers[7] != "VRAM DECLARED" || !strings.Contains(model.Footer, "1 scope with no admission record") {
			t.Errorf("header %q, footer %q", model.Headers[7], model.Footer)
		}
	}
}

// verifies: AIRA-438 I10 — the footer's slot total says how many of its slots are extra
// ones, and says nothing when none is. Mutation: the clause dropped.
func TestAllocFooterNamesTheExtraSlots(t *testing.T) {
	list := allocTestList()
	const clause = "4 of the CPU slots are extra ones beyond the ceiling, held by short jobs"
	if footer := allocViewModel(list, topTick{}, nil, allocState{}).Footer; strings.Contains(footer, "extra") {
		t.Errorf("no job is overbooked: %q", footer)
	}
	list.SliceReserve.CPUOverbookedCores = 4
	if footer := allocViewModel(list, topTick{}, nil, allocState{}).Footer; !strings.Contains(footer, clause) {
		t.Errorf("footer %q does not say %q", footer, clause)
	}
}

// verifies: AIRA-442 — a reservation below 0 is not known, as in the Jobs view, and
// a reservation of 0 is. Mutation: the negative one counted as 0.
func TestAllocNegativeReservationIsNotKnown(t *testing.T) {
	var figure allocFigure
	for _, value := range []int64{-1, 0, 2 << 30} {
		figure.add(&value)
		if known := topReserveFor(runner.ConfineRecord{ReserveBytes: &value}).State == topReserveSet; known != (value >= 0) {
			t.Errorf("the Jobs view: %d is known: %v", value, known)
		}
	}
	if want := (allocFigure{sum: 2 << 30, known: 2, unknown: 1}); figure != want {
		t.Errorf("%+v, want %+v", figure, want)
	}
}

// verifies: AIRA-442 — a bar's length: any value above 0 is seen, a larger one is
// never shorter, none is longer than the column; linear is linear within a cell and
// in both scales the solid part is the used share of the bar within a cell.
// Mutations: rounding to no cell; the solid part on the logarithmic scale.
func TestAllocBarLengths(t *testing.T) {
	const limit, floor = int64(80 << 30), int64(16 << 20)
	random := rand.New(rand.NewPCG(1, 2))
	for range 20_000 {
		width := 1 + random.IntN(120)
		a, b := 1+random.Int64N(limit), 1+random.Int64N(limit)
		if random.IntN(2) == 0 {
			a = 1 + random.Int64N(64<<20)
		}
		for _, log := range []bool{false, true} {
			bar := allocBar{reserved: a, used: 1 + random.Int64N(a), limit: limit, floor: floor, log: log}
			length, solid := bar.cells(width)
			other, _ := allocBar{reserved: b, limit: limit, floor: floor, log: log}.cells(width)
			if length < 1 || length > width || solid < 1 || solid > length || (a > b) && length < other || (a < b) && length > other {
				t.Fatalf("log %v width %d: %d is %d (%d solid), %d is %d", log, width, a, length, solid, b, other)
			}
			if off := float64(solid) - float64(bar.used)/float64(a)*float64(length); off > 1 || off < -1 {
				t.Fatalf("log %v: %d of %d is %d of %d cells", log, bar.used, a, solid, length)
			}
			if off := float64(length) - float64(a)/float64(limit)*float64(width); !log && (off > 1 || off < -1) {
				t.Fatalf("linear: %d of %d is %d of %d cells", a, limit, length, width)
			}
		}
	}
	for _, bar := range []allocBar{{limit: limit, floor: floor}, {reserved: 5}} {
		if length, _ := bar.cells(40); length != 0 {
			t.Errorf("%+v drew %d cells", bar, length)
		}
	}
	small, _ := allocBar{reserved: 200 << 20, limit: limit, floor: floor, log: true}.cells(40)
	large, _ := allocBar{reserved: limit, limit: limit, floor: floor, log: true}.cells(40)
	if small < 8 || large != 40 {
		t.Errorf("log scale: 200 MB is %d cells, the cap %d", small, large)
	}
}

// verifies: AIRA-442 — on a real `aira top`: `S` in the Jobs view opens the view by
// session, `3` keeps it, `g`, `b` and `L` change the grouping, the resource and the
// scale and the title says so; bars are drawn in the bar column; the highlight
// follows its group over a change of resource; Enter on a session in a repository
// limits the Jobs view to it, and Esc there shows every job again. Mutations: the
// bars drawn over the figures; Enter using the group's outer key only.
func TestAllocViewOnScreen(t *testing.T) {
	dispatcher := newTiersDispatcher()
	dispatcher.list = allocTestList()
	runtime, screen, keys := startSwapTop(t, dispatcher, 150, 34, "3:Alloc")
	waitForSimulationText(t, runtime, screen, "deploy-main")
	keys.press(t, runeKey('S'))
	waitForSimulationText(t, runtime, screen, "session > repository · linear")
	text := simulationTextOnUI(t, runtime, screen)
	t.Logf("the Alloc view:\n%s", text)
	bars := func(group string) (solid, light int) {
		t.Helper()
		for _, line := range strings.Split(simulationTextOnUI(t, runtime, screen), "\n") {
			if strings.HasPrefix(strings.Trim(line, "│║ "), group) {
				return strings.Count(line, "█"), strings.Count(line, "▒")
			}
		}
		t.Fatalf("no group %q:\n%s", group, simulationTextOnUI(t, runtime, screen))
		return 0, 0
	}
	solid, light := bars("speed-sweep")
	if length := solid + light; length < 5 || solid*4 < length-4 || solid*4 > length+4 {
		t.Errorf("20G reserved, 5G used: %d solid and %d light cells", solid, light)
	}
	if !strings.Contains(text, "20.0G") {
		t.Error("no figure beside the bar")
	}
	linear, _ := bars("deploy-main")
	keys.press(t, runeKey('L'))
	keys.barrier(t)
	if log, _ := bars("deploy-main"); log <= linear {
		t.Errorf("deploy-main has %d solid cells on the log scale, %d on the linear one", log, linear)
	}
	keys.press(t, runeKey('b'))
	keys.press(t, runeKey('b'))
	keys.barrier(t)
	if solid, light := bars("speed-sweep"); solid != 0 || light == 0 {
		t.Errorf("VRAM, whose use nothing records: %d solid and %d light cells", solid, light)
	}
	keys.press(t, runeKey('b'))
	keys.press(t, runeKey('g'))
	keys.barrier(t)
	text = simulationTextOnUI(t, runtime, screen)
	t.Logf("by repository, log scale:\n%s", text)
	if !strings.Contains(text, "repository > session · log scale") {
		t.Fatalf("title:\n%s", text)
	}
	keys.press(t, specialKey(tcell.KeyHome))
	keys.press(t, specialKey(tcell.KeyDown))
	keys.press(t, specialKey(tcell.KeyDown))
	keys.barrier(t)
	if got := stateOf(t, runtime).Panels[viewAlloc].SelectedID; got != "repository "+repoClops+", session "+ownerDeploy {
		t.Fatalf("highlight on %q", got)
	}
	keys.press(t, specialKey(tcell.KeyEnter))
	waitForSimulationText(t, runtime, screen, "deploy-main in clops")
	jobs := func() string {
		var names []string
		for _, row := range stateOf(t, runtime).Panels[viewTop].Model.Rows {
			if !strings.Contains(row.ID, "queued-") {
				names = append(names, strings.Split(row.ID, "-")[1])
			}
		}
		return strings.Join(names, " ")
	}
	if got := jobs(); got != "lint" {
		t.Fatalf("jobs of the group: %q", got)
	}
	keys.press(t, specialKey(tcell.KeyEscape))
	keys.barrier(t)
	if got := jobs(); !strings.Contains(got, "train") || !strings.Contains(got, "suite") {
		t.Fatalf("after Esc: %q", got)
	}
}
