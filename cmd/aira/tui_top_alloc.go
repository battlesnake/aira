package main

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"aira/internal/core"
	"aira/internal/runner"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// The Alloc view of `aira top` (AIRA-442): who holds the slice's RAM, CPU slots
// and VRAM now, by repository and session, with one bar per group. It is built
// from the list the Jobs view already has.

const allocBarColumn = 3

type allocState struct {
	BySession  bool // sessions, then their repositories; else the other way round
	Resource   int  // the one of allocResources that has the bar
	Log        bool
	FilterText string
}

// allocFigure is a sum over jobs, of which some may have no known value.
type allocFigure struct {
	sum            int64
	known, unknown int
}

// add takes a value below 0 as unknown, like the Jobs view (topReserveFor).
func (f *allocFigure) add(value *int64) {
	if value == nil || *value < 0 {
		f.unknown++
		return
	}
	f.known++
	f.sum += *value
}

// text says "at least" when a job's value is missing from the sum.
func (f allocFigure) text(format func(int64) string) string {
	switch {
	case f.known+f.unknown == 0:
		return "-"
	case f.known == 0:
		return "?"
	case f.unknown > 0:
		return "≥" + format(f.sum)
	}
	return format(f.sum)
}

// allocSums is one group's jobs added up. CPU is in millionths of a core.
type allocSums struct {
	run, queued                      int
	ram, ramUsed, cpu, cpuUsed, vram allocFigure
}

func (s *allocSums) merge(other allocSums) {
	s.run += other.run
	s.queued += other.queued
	for _, pair := range [][2]*allocFigure{{&s.ram, &other.ram}, {&s.ramUsed, &other.ramUsed}, {&s.cpu, &other.cpu}, {&s.cpuUsed, &other.cpuUsed}, {&s.vram, &other.vram}} {
		pair[0].sum += pair[1].sum
		pair[0].known += pair[1].known
		pair[0].unknown += pair[1].unknown
	}
}

// allocResource is a resource the bar can show: what is reserved, what is in use
// (nil: nothing records it), the most that can be reserved, 0 when not known, and
// the value at which a logarithmic bar starts.
type allocResource struct {
	name     string
	reserved func(*allocSums) allocFigure
	used     func(*allocSums) allocFigure
	limit    func(*runner.ConfineSliceReserve) int64
	floor    int64
	format   func(int64) string
}

var allocResources = []allocResource{
	{"RAM", func(s *allocSums) allocFigure { return s.ram }, func(s *allocSums) allocFigure { return s.ramUsed },
		func(r *runner.ConfineSliceReserve) int64 { return cmp.Or(r.CeilingEffectiveBytes, r.SliceMaxBytes) }, 16 << 20, allocBytes},
	{"CPU slots", func(s *allocSums) allocFigure { return s.cpu }, func(s *allocSums) allocFigure { return s.cpuUsed },
		func(r *runner.ConfineSliceReserve) int64 { return r.CPUCeilingCores * topCPUMicroCores }, topCPUMicroCores / 10, allocCores},
	{"VRAM", func(s *allocSums) allocFigure { return s.vram }, nil,
		func(r *runner.ConfineSliceReserve) int64 { return cmp.Or(r.VRAMBudgetBytes, r.VRAMTotalBytes) }, 16 << 20, allocBytes},
}

func allocBytes(bytes int64) string {
	if bytes < 1<<30 {
		return strconv.FormatInt((bytes+1<<19)>>20, 10) + "M"
	}
	return strconv.FormatFloat(float64(bytes)/(1<<30), 'f', 1, 64) + "G"
}

func allocCores(micro int64) string {
	if micro%topCPUMicroCores == 0 {
		return strconv.FormatInt(micro/topCPUMicroCores, 10)
	}
	return strconv.FormatFloat(float64(micro)/topCPUMicroCores, 'f', 1, 64)
}

// allocBar is the bar of one row.
type allocBar struct {
	reserved, used int64
	limit, floor   int64
	log            bool
}

// cells is how many of width cells the reserved part takes, and how many of those
// are solid. Any value above 0 is visible, and a larger one is never shorter. Only
// the length is logarithmic: the solid share is linear in both scales.
func (b allocBar) cells(width int) (length, solid int) {
	if b.reserved <= 0 || width <= 0 || b.limit <= b.floor {
		return 0, 0
	}
	share := float64(b.reserved) / float64(b.limit)
	if b.log {
		share = math.Log(float64(max(b.reserved, b.floor))/float64(b.floor)) / math.Log(float64(b.limit)/float64(b.floor))
	}
	length = min(max(int(math.Round(share*float64(width))), 1), width)
	if b.used > 0 {
		solid = min(max(int(math.Round(float64(b.used)/float64(b.reserved)*float64(length))), 1), length)
	}
	return length, solid
}

// allocKey is a session in a repository; "" is an unknown one.
type allocKey struct{ repo, owner string }

// allocLeaves adds up the listed jobs of each session in each repository. A
// suite's workers hold their own reservations, so they count in the figures and
// not in the number of jobs; the queue is the daemon's count of all of it, not the
// listed rows.
func allocLeaves(list runner.ConfineListResult, tick topTick) map[allocKey]*allocSums {
	leaves := map[allocKey]*allocSums{}
	leaf := func(repo, owner string) *allocSums {
		key := allocKey{repo: repo, owner: owner}
		if leaves[key] == nil {
			leaves[key] = &allocSums{}
		}
		return leaves[key]
	}
	delta := topCPUDeltaBetween(tick.prevCPU, tick.CPU)
	for _, record := range list.Scopes {
		sums := leaf(topRepoKey(record.Repo), topRowSessionOwner(record.ScopeID))
		if !record.Worker {
			sums.run++
		}
		sums.ram.add(record.ReserveBytes)
		sums.ramUsed.add(record.RSSBytes)
		sums.vram.add(record.VRAMBytes)
		if record.CPUReserved == nil {
			sums.cpu.add(nil)
		} else {
			reserved := *record.CPUReserved * topCPUMicroCores
			sums.cpu.add(&reserved)
		}
		if rate, known := topScopeCPURate(tick.prevCPU, tick.CPU, delta, record.ScopeID); known {
			sums.cpuUsed.add(&rate)
		} else if delta.OK {
			sums.cpuUsed.add(nil)
		}
	}
	for _, queued := range list.QueuedByOwner {
		owner := queued.Owner
		if owner == runner.ConfineUnknownOwner {
			owner = ""
		}
		leaf(queued.Repo, owner).queued += queued.Queued
	}
	return leaves
}

// allocGroup is a repository or a session, with the other as its parts.
type allocGroup struct {
	id, label string
	stored    bool // the label is a recorded name, not a live one
	limit     topLimit
	sums      allocSums
	parts     []*allocGroup
}

// allocGroups nests the leaves, both levels sorted by the chosen resource.
func allocGroups(leaves map[allocKey]*allocSums, sessions []tierSession, view allocState) []*allocGroup {
	labels := repoLabels(sessions)
	named := map[string]tierSession{}
	for _, session := range sessions {
		named[session.Owner] = session
	}
	repository := func(repo string) allocGroup {
		label := cmp.Or(labels[repo], "repo "+repo[:min(len(repo), 8)])
		if repo == "" {
			label = "(repository unknown)"
		}
		return allocGroup{id: "repository " + cmp.Or(repo, "unknown"), label: label, limit: topLimit{Label: label, Repo: repo, ByRepo: true}}
	}
	session := func(owner string) allocGroup {
		found := named[owner]
		found.Owner = owner
		label := found.label()
		if owner == "" {
			label = "(session unknown)"
		}
		return allocGroup{id: "session " + cmp.Or(owner, "unknown"), label: label, stored: found.StoredName, limit: topLimit{Label: label, Owner: owner, ByOwner: true}}
	}
	groups := map[string]*allocGroup{}
	for key, sums := range leaves {
		outer, inner := repository(key.repo), session(key.owner)
		if view.BySession {
			outer, inner = inner, outer
		}
		group := groups[outer.id]
		if group == nil {
			group = &outer
			groups[outer.id] = group
		}
		inner.id = outer.id + ", " + inner.id
		inner.limit = topLimit{Label: inner.label + " in " + outer.label, Owner: key.owner, Repo: key.repo, ByOwner: true, ByRepo: true}
		inner.sums = *sums
		group.sums.merge(*sums)
		group.parts = append(group.parts, &inner)
	}
	reserved := allocResources[view.Resource].reserved
	order := func(a, b *allocGroup) int {
		return cmp.Or(cmp.Compare(reserved(&b.sums).sum, reserved(&a.sums).sum), cmp.Compare(b.sums.run, a.sums.run), cmp.Compare(b.sums.queued, a.sums.queued),
			cmp.Compare(a.label, b.label), cmp.Compare(a.id, b.id))
	}
	sorted := make([]*allocGroup, 0, len(groups))
	for _, group := range groups {
		slices.SortFunc(group.parts, order)
		sorted = append(sorted, group)
	}
	slices.SortFunc(sorted, order)
	return sorted
}

func (g *allocGroup) matches(needle string) bool {
	return strings.Contains(strings.ToLower(g.label), needle) || g.limit.ByOwner && strings.HasPrefix(strings.ToLower(g.limit.Owner), needle)
}

func (g *allocGroup) row(indent string, bar allocBar, resource allocResource) tableRow {
	bar.reserved = resource.reserved(&g.sums).sum
	if resource.used != nil {
		bar.used = resource.used(&g.sums).sum
	}
	s := g.sums
	vram := s.vram.text(allocBytes)
	if s.vram.sum == 0 { // most jobs declare none
		vram = "-"
		if s.vram.unknown > 0 {
			vram = "?"
		}
	}
	cpuUsed := ""
	if s.cpuUsed.known+s.cpuUsed.unknown > 0 {
		cpuUsed = s.cpuUsed.text(allocCores)
	}
	row := tableRow{ID: g.id, Label: g.label, Limit: g.limit, Bar: &bar, Cells: []string{
		indent + tview.Escape(g.label), strconv.Itoa(s.run), strconv.Itoa(s.queued), "",
		s.ram.text(allocBytes), s.ramUsed.text(allocBytes), s.cpu.text(allocCores) + " / " + cpuUsed, vram,
	}}
	if g.stored {
		row.Styles = []string{cellDim}
	}
	row.InspectorText = fmt.Sprintf("jobs: %d running, %d queued\nRAM: %s reserved, %s used\nCPU: %s slots reserved, %s cores used\nVRAM: %s declared; use per job is not recorded",
		s.run, s.queued, row.Cells[4], row.Cells[5], s.cpu.text(allocCores), cmp.Or(cpuUsed, "not yet known"), vram)
	return row
}

// allocViewModel is the view's table.
func allocViewModel(list runner.ConfineListResult, tick topTick, sessions []tierSession, view allocState) panelModel {
	resource := allocResources[view.Resource]
	bar := allocBar{floor: resource.floor, log: view.Log}
	header := resource.name + " (cap unevaluated: no bars)"
	if list.SliceReserve != nil {
		bar.limit = resource.limit(list.SliceReserve)
	}
	if bar.limit > 0 {
		header = resource.name + " of " + resource.format(bar.limit)
	}
	model := panelModel{Headers: []string{"GROUP", "RUN", "QUEUED", header, "RAM RSVD", "USED", "CPU RSVD / USED", "VRAM DECLARED"}}
	needle := strings.ToLower(view.FilterText)
	var all allocSums
	for _, group := range allocGroups(allocLeaves(list, tick), sessions, view) {
		all.merge(group.sums)
		model.Total += 1 + len(group.parts)
		parts := group.parts
		if !group.matches(needle) {
			parts = slices.DeleteFunc(slices.Clone(parts), func(part *allocGroup) bool { return !part.matches(needle) })
			if len(parts) == 0 {
				continue
			}
		}
		model.Rows = append(model.Rows, group.row("", bar, resource))
		for _, part := range parts {
			model.Rows = append(model.Rows, part.row("  ", bar, resource))
		}
	}
	model.Shown = len(model.Rows)
	model.Footer = fmt.Sprintf("in all: RAM %s reserved, %s used; CPU %s slots; VRAM %s", all.ram.text(allocBytes), all.ramUsed.text(allocBytes), all.cpu.text(allocCores), all.vram.text(allocBytes))
	if reserve := list.SliceReserve; reserve != nil && reserve.CPUOverbookedCores > 0 {
		model.Footer += fmt.Sprintf("; %d of the CPU slots are extra ones beyond the ceiling, held by short jobs", reserve.CPUOverbookedCores)
	}
	if all.ram.unknown > 0 {
		model.Footer += fmt.Sprintf("; %d %s with no admission record, not in the sums (≥)", all.ram.unknown, confinePlural(all.ram.unknown, "scope", "scopes"))
	}
	return model
}

func rebuildAlloc(state tuiState) tuiState {
	list := topSnapshot(state)
	if state.Active != viewAlloc || list == nil {
		return state
	}
	panel := state.Panels[viewAlloc]
	before := panel.Model.Rows
	panel.Model = allocViewModel(*list, state.Top, tierSessions(*list, state.Tiers.Recent, state.Tiers.History, time.Now().UnixMilli()), state.Alloc)
	panel.SelectedID = followTierSelection(before, panel.Model.Rows, panel.SelectedID)
	state.Panels[viewAlloc] = panel
	return state
}

func allocKeys() []topKey {
	change := func(do func(*allocState)) func(tuiState, []core.DispatchDescriptor) (tuiState, []tuiCmd) {
		return func(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
			state = cloneTUIState(state)
			do(&state.Alloc)
			return rebuildAlloc(state), nil
		}
	}
	return []topKey{
		{Key: 'g', Hint: "g group by", Do: change(func(view *allocState) { view.BySession = !view.BySession })},
		{Key: 'b', Hint: "b bar", Do: change(func(view *allocState) { view.Resource = (view.Resource + 1) % len(allocResources) })},
		{Key: 'L', Hint: "L log/linear", Do: change(func(view *allocState) { view.Log = !view.Log })},
		{Key: keyEnter, Hint: "Enter jobs", Drop: 1, Do: func(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
			row, ok := inlineSelectedRow(state.Panels[viewAlloc], state.Panels[viewAlloc].SelectedID)
			if !ok {
				return state, nil
			}
			return showJobsOf(state, row.Limit)
		}},
		{Key: keyEscape, Do: escapeKey(func(state tuiState) (tuiState, []tuiCmd) { return state, nil })},
	}
}

func allocTitle(view allocState) string {
	grouping, scale := "repository > session", "linear"
	if view.BySession {
		grouping = "session > repository"
	}
	if view.Log {
		scale = "log scale: lengths compare by order only, the figures are exact"
	}
	return " Allocation · " + grouping + " · " + scale + " · solid = in use "
}

// barTable is a table that draws each row's bar in allocBarColumn, which takes
// the width the other columns leave.
type barTable struct {
	*tview.Table
	rows func() []tableRow
}

func (b barTable) Draw(screen tcell.Screen) {
	b.Table.Draw(screen)
	_, y, _, height := b.GetInnerRect()
	offset, _ := b.GetOffset()
	x, _, width := b.GetCell(0, allocBarColumn).GetLastPosition()
	rows := b.rows()
	for line := 1; line < height && offset+line <= len(rows); line++ {
		row := rows[offset+line-1]
		if row.Bar == nil {
			continue
		}
		style := tcell.StyleDefault.Foreground(tcell.ColorAqua)
		if !row.Limit.ByOwner || !row.Limit.ByRepo {
			style = style.Bold(true)
		}
		length, solid := row.Bar.cells(width)
		for column := range length {
			shade := '▒'
			if column < solid {
				shade = '█'
			}
			screen.SetContent(x+column, y+line, shade, nil, style)
		}
	}
}
