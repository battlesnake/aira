package main

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"aira/internal/runner"
)

// The Jobs view's columns (AIRA-442). topColumns is the one table of them: a
// column gives a cell's text, its style and what it sorts by in one place, so the
// header, the rows and the sort cannot disagree.

const (
	cellPlain = ""
	cellDim   = "dim"
	cellWarn  = "warn"
)

// topCell is one cell. It sorts by number, then by word; a cell with no value is
// last in both directions.
type topCell struct {
	text, style string
	number      int64
	word        string
	missing     bool
}

func wordCell(text string) topCell {
	return topCell{text: text, word: strings.ToLower(text)}
}

func numberCell(text string, value *int64) topCell {
	if value == nil || *value < 0 {
		return topCell{text: text, missing: true}
	}
	return topCell{text: text, number: *value}
}

// topLook is what a job's cells need beside the job: the sessions' tiers (nil
// when unevaluated) and last recorded names, and which text the last column shows.
type topLook struct {
	marks, names map[string]string
	cwd          bool
}

func (look topLook) lastText(record runner.ConfineRecord) *string {
	if look.cwd {
		return record.Cwd
	}
	return record.Command
}

// topJob is one job as a row shows it: a running one in a slot, a queued one at a
// position (from 1), a pool with its workers' figures added, or a pool's worker,
// which has no slot (topScopelessSlot).
type topJob struct {
	record         runner.ConfineRecord
	name           string
	slot, position int
	colour         string
	pool           string // the pool's scope id, on its header and its workers
	workers        int    // of a pool's header row, else 0
	reserve        topReserve
	pin, rss, peak *int64
	vram           *int64
	rate           int64
	rateKnown      bool
}

func (job topJob) queued() bool { return job.position > 0 }

// topQueuedSlot is where queued jobs start in SLOT order: after every slot.
const topQueuedSlot = int64(1) << 32

type topColumn struct {
	header       string
	largestFirst bool // the first direction of a quantity
	cell         func(topJob, topLook) topCell
}

var topColumns = []topColumn{
	{"SLOT", false, func(job topJob, _ topLook) topCell {
		switch {
		case job.queued():
			return topCell{text: "q" + strconv.Itoa(job.position), number: topQueuedSlot + int64(job.position)}
		case job.slot < 0:
			return topCell{missing: true}
		}
		return topCell{text: strconv.Itoa(job.slot), number: int64(job.slot)}
	}},
	{"NAME", false, func(job topJob, _ topLook) topCell {
		return topCell{text: job.name, word: strings.ToLower(job.record.Name)}
	}},
	{"PID", false, func(job topJob, _ topLook) topCell {
		cell := topCell{text: confineNum(job.record.SupervisorPID), missing: job.record.SupervisorPID == nil}
		if !cell.missing {
			cell.number = int64(*job.record.SupervisorPID)
		}
		return cell
	}},
	{"LIVE", false, func(job topJob, _ topLook) topCell {
		if job.queued() {
			return wordCell(topQueuedState(job.record))
		}
		cell := wordCell(topLiveCell(job.record))
		cell.missing = !job.record.Pending && job.record.SubtreePopulated == nil
		return cell
	}},
	{"AGE", true, func(job topJob, _ topLook) topCell {
		return numberCell(topAgeCell(job.record.AgeSeconds), job.record.AgeSeconds)
	}},
	{"EST", true, func(job topJob, _ topLook) topCell { return topEstimate(job.record, job.queued()) }},
	{"RESERVATION", true, func(job topJob, _ topLook) topCell {
		if job.queued() {
			return numberCell(topQueuedBytesCell(job.record.ReserveBytes, "0M req"), job.record.ReserveBytes)
		}
		record := job.record
		record.PinBytes = job.pin
		cell := topCell{text: topReservationCell(record, job.reserve), number: job.reserve.Bytes, missing: job.reserve.State != topReserveSet}
		if topWasteHighlight(job.record, job.reserve, job.rss) {
			cell.style = cellWarn
		}
		return cell
	}},
	{"RAM", true, func(job topJob, _ topLook) topCell {
		if job.queued() {
			return topCell{text: "-", missing: true}
		}
		return numberCell(topRAMCell(job.rss), job.rss)
	}},
	{"CPU CORES", true, func(job topJob, _ topLook) topCell {
		if job.queued() {
			return topCell{text: "-", missing: true}
		}
		return topCell{text: topCPUCell(job.rate, job.rateKnown), number: job.rate, missing: !job.rateKnown}
	}},
	{"VRAM", true, func(job topJob, _ topLook) topCell {
		if job.queued() {
			return numberCell(topQueuedBytesCell(job.record.VRAMBytes, topVRAMCell(new(int64))), job.record.VRAMBytes)
		}
		return numberCell(topVRAMCell(job.vram), job.vram)
	}},
	{"SESSION", false, func(job topJob, look topLook) topCell {
		text, stored := topSessionCell(job.record, look.names)
		cell := wordCell(text + topTierSuffix(job.record.ScopeID, look.marks))
		if stored {
			cell.style = cellDim
		}
		cell.missing = text == "unevaluated"
		return cell
	}},
	{"COMMAND", false, func(job topJob, look topLook) topCell {
		text := look.lastText(job.record)
		cell := wordCell(topUntrustedCell(text))
		cell.missing = text == nil
		return cell
	}},
}

func topHeaders(look topLook) []string {
	headers := make([]string, 0, len(topColumns))
	for _, column := range topColumns {
		headers = append(headers, column.header)
	}
	if look.cwd {
		headers[len(headers)-1] = "DIRECTORY"
	}
	return headers
}

// topSort is the column the Jobs view is sorted by; the zero value is the
// leftmost, in its first direction.
type topSort struct {
	Column   int
	Reversed bool
}

func (by topSort) descending() bool { return topColumns[by.Column].largestFirst != by.Reversed }

func (by topSort) marker() string {
	if by.descending() {
		return " ▼"
	}
	return " ▲"
}

// step moves the sort a column left or right; at an end it reverses instead.
func (by topSort) step(delta int) topSort {
	return by.to(min(max(by.Column+delta, 0), len(topColumns)-1))
}

// to sorts by a column, or reverses the one already sorted by.
func (by topSort) to(column int) topSort {
	if column == by.Column {
		return topSort{Column: column, Reversed: !by.Reversed}
	}
	return topSort{Column: column}
}

// sortTopJobs sorts items by their jobs' cells in the column; equal ones keep
// their order.
func sortTopJobs[T any](items []T, by topSort, look topLook, job func(T) topJob) {
	type keyed struct {
		item T
		cell topCell
	}
	sorted := make([]keyed, 0, len(items))
	for _, item := range items {
		sorted = append(sorted, keyed{item, topColumns[by.Column].cell(job(item), look)})
	}
	descending := by.descending()
	slices.SortStableFunc(sorted, func(a, b keyed) int {
		switch {
		case a.cell.missing != b.cell.missing:
			if a.cell.missing {
				return 1
			}
			return -1
		case a.cell.missing:
			return 0
		}
		order := cmp.Or(cmp.Compare(a.cell.number, b.cell.number), strings.Compare(a.cell.word, b.cell.word))
		if descending {
			return -order
		}
		return order
	})
	for index := range sorted {
		items[index] = sorted[index].item
	}
}

// topRow is a job's table row: its cells, and what the keys that act on it need.
func topRow(job topJob, look topLook) tableRow {
	record := job.record
	row := tableRow{ID: record.ScopeID, Queued: job.queued(), Colour: job.colour, KillText: topKillText(record), Repo: topRepoKey(record.Repo)}
	for _, column := range topColumns {
		cell := column.cell(job, look)
		row.Cells = append(row.Cells, cell.text)
		row.Styles = append(row.Styles, cell.style)
	}
	if job.queued() {
		row.ConfirmText = fmt.Sprintf("push %s (owner %s, requested %s, listed queue position %d) to the front of the admission queue",
			record.Name, record.Owner, topQueuedBytesCell(record.ReserveBytes, "0M req"), job.position)
		row.InspectorText = topInspectorText(record, topReserveFor(record), look.marks, 0, true)
		return row
	}
	row.PoolParentID, row.IsPoolHeader, row.WorkerCount = job.pool, job.workers > 0, job.workers
	row.SuggestedResize = topSuggestedResize(record.RSSBytes, record.ReserveBytes)
	row.ConfirmText = fmt.Sprintf("%s (owner %s, current reserve %s, live usage %s)", record.Name,
		cmp.Or(record.Owner, runner.ConfineUnknownOwner), topReserveFor(record).String(), topRAMCell(record.RSSBytes))
	shown := record
	shown.PinBytes, shown.RSSBytes, shown.PeakRSS = job.pin, job.rss, job.peak
	row.InspectorText = topInspectorText(shown, job.reserve, look.marks, job.workers, false)
	return row
}

// topRepoKey is a listed job's repository: its hash, "" while it is not known.
func topRepoKey(repo *string) string {
	if repo == nil {
		return ""
	}
	return *repo
}

// topRecordMatchesFilter reports whether a job matches by what its row shows, or
// by the start of its full scope or session id.
func topRecordMatchesFilter(record runner.ConfineRecord, look topLook, needleLower string) bool {
	owner := topSessionOwnerKey(record)
	shown := []string{record.Name, topSessionOwnerDisplay(owner)}
	if session, _ := topSessionCell(record, look.names); session != "unevaluated" {
		shown = append(shown, session)
	}
	if tier := look.marks[owner]; tier != "" {
		shown = append(shown, tier)
	}
	if record.SupervisorPID != nil {
		shown = append(shown, strconv.Itoa(*record.SupervisorPID))
	}
	for _, text := range []*string{record.RepoName, record.Command, record.Cwd} {
		if text != nil {
			shown = append(shown, *text)
		}
	}
	return slices.ContainsFunc(shown, func(text string) bool { return strings.Contains(strings.ToLower(text), needleLower) }) ||
		slices.ContainsFunc([]string{record.ScopeID, record.Owner}, func(id string) bool { return strings.HasPrefix(strings.ToLower(id), needleLower) })
}
