package main

import (
	"strconv"
	"strings"

	"aira/internal/domain"
	"aira/internal/runner"
	"aira/internal/store"

	"github.com/rivo/tview"
)

const (
	boardHoldBadge         = "⏸"
	boardReadyBadge        = "● ready"
	boardReadyUnevalBadge  = "? ready"
	boardBlockedUnevalGlyf = "⛔?"
	boardTitleMax          = 72
)

type boardColumnFetch struct {
	Status    string
	Total     int
	Truncated bool
	Rows      []map[string]any
	Code      string
}

type boardData struct {
	Columns          []boardColumnFetch
	Ready            listEnvelope
	ReadyCode        string
	ReadyUnevaluated bool
	Leases           []store.HeldLeaseRow
	LeaseCode        string
	Confine          *runner.ConfineListResult
	ConfineCode      string
	Warnings         []string
}

type boardCard struct {
	ID           string
	Title        string
	Severity     string
	Kind         string
	Status       string
	Hold         bool
	ReadyBadge   string
	BlockedBadge string
}

type boardColumn struct {
	Status    string
	Total     int
	Truncated bool
	Code      string
	Cards     []boardCard
}

type boardSessionRow struct {
	Text  string
	Style string
}

type boardModel struct {
	Columns  []boardColumn
	Sessions []boardSessionRow
	Warnings []string
}

func boardSatisfied(status string) bool {
	switch domain.Status(status) {
	case domain.StatusDone, domain.StatusRetired, domain.StatusSuperseded:
		return true
	}
	return false
}

func boardWorkable(status string) bool {
	switch domain.Status(status) {
	case domain.StatusPlanned, domain.StatusInProgress:
		return true
	}
	return false
}

func boardNonTerminalStatus(status string) bool {
	switch domain.Status(status) {
	case domain.StatusDraft, domain.StatusPlanned, domain.StatusInProgress, domain.StatusInReview:
		return true
	}
	return false
}

func boardEscapeTruncate(text string) string {
	if runes := []rune(text); len(runes) > boardTitleMax {
		text = string(runes[:boardTitleMax]) + "…"
	}
	return tview.Escape(text)
}

func boardReadySets(env listEnvelope) (present, ready, unevaluated map[string]bool) {
	present, ready, unevaluated = make(map[string]bool), make(map[string]bool), make(map[string]bool)
	for _, row := range env.Rows {
		id := textCell(row["id"])
		if id == "" {
			continue
		}
		present[id] = true
		if value, ok := row["ready"].(bool); ok && value {
			ready[id] = true
		}
		if textCell(row["verdict"]) == "unevaluated" {
			unevaluated[id] = true
		}
	}
	return present, ready, unevaluated
}

type boardBlocksEdge struct {
	From string
	To   string
}

func boardBlocksEdges(data boardData) (edges []boardBlocksEdge, statusByID map[string]string) {
	statusByID = make(map[string]string)
	for _, column := range data.Columns {
		for _, row := range column.Rows {
			if id := textCell(row["id"]); id != "" {
				statusByID[id] = textCell(row["status"])
			}
			relations, _ := row["relations"].([]any)
			for _, raw := range relations {
				relation, ok := raw.(map[string]any)
				if ok && textCell(relation["kind"]) == string(domain.RelationBlocks) {
					edges = append(edges, boardBlocksEdge{From: textCell(relation["from"]), To: textCell(relation["to"])})
				}
			}
		}
	}
	return edges, statusByID
}

func boardBlockedExact(data boardData) bool {
	for _, column := range data.Columns {
		if boardNonTerminalStatus(column.Status) && (column.Truncated || column.Code != "") {
			return false
		}
	}
	return true
}

func boardBlockedBadge(cardID, cardStatus string, exact bool, edges []boardBlocksEdge, statusByID map[string]string) string {
	if boardSatisfied(cardStatus) {
		return ""
	}
	if !exact {
		return boardBlockedUnevalGlyf
	}
	count := 0
	for _, edge := range edges {
		if edge.To == cardID {
			if status, ok := statusByID[edge.From]; ok && !boardSatisfied(status) {
				count++
			}
		}
	}
	if count == 0 {
		return ""
	}
	return "⛔" + strconv.Itoa(count)
}

func boardReadyBadgeFor(cardID, cardStatus string, readyUnknown bool, present, ready, unevaluated map[string]bool) string {
	if ready[cardID] {
		return boardReadyBadge
	}
	if unevaluated[cardID] || (boardWorkable(cardStatus) && !present[cardID] && readyUnknown) {
		return boardReadyUnevalBadge
	}
	return ""
}

func buildBoardModel(data boardData) boardModel {
	model := boardModel{}
	present, ready, unevaluated := boardReadySets(data.Ready)
	readyUnknown := data.Ready.Truncated || data.ReadyCode != "" || data.ReadyUnevaluated
	edges, statusByID := boardBlocksEdges(data)
	exact := boardBlockedExact(data)

	seenWarning := map[string]bool{}
	for _, warning := range data.Warnings {
		if warning != "" && !seenWarning[warning] {
			seenWarning[warning] = true
			model.Warnings = append(model.Warnings, warning)
		}
	}

	for _, columnData := range data.Columns {
		column := boardColumn{
			Status: columnData.Status, Total: columnData.Total,
			Truncated: columnData.Truncated, Code: columnData.Code,
		}
		for _, row := range columnData.Rows {
			id := textCell(row["id"])
			status := textCell(row["status"])
			hold, _ := row["hold"].(bool)
			column.Cards = append(column.Cards, boardCard{
				ID:           id,
				Title:        textCell(row["title"]),
				Severity:     textCell(row["severity"]),
				Kind:         textCell(row["kind"]),
				Status:       status,
				Hold:         hold,
				ReadyBadge:   boardReadyBadgeFor(id, status, readyUnknown, present, ready, unevaluated),
				BlockedBadge: boardBlockedBadge(id, status, exact, edges, statusByID),
			})
		}
		model.Columns = append(model.Columns, column)
	}
	model.Sessions = boardSessionRows(data)
	return model
}

// formatConfineJobRows formats the machine-wide confine jobs strip shared by the
// single-project board and the all-projects overview.
func formatConfineJobRows(confine *runner.ConfineListResult, confineCode string, ownerLabel func(string) string) []boardSessionRow {
	switch {
	case confineCode != "":
		return []boardSessionRow{{Style: "unevaluated", Text: "jobs unevaluated (ERROR " + confineCode + ")"}}
	case confine == nil:
		return []boardSessionRow{{Style: "unevaluated", Text: "jobs unevaluated"}}
	case confine.Verdict == "unevaluated":
		reason := strings.TrimSpace(confine.Reason)
		if reason == "" {
			reason = "the daemon could not enumerate the slice"
		}
		return []boardSessionRow{{Style: "unevaluated", Text: "jobs unevaluated: " + tview.Escape(reason)}}
	}
	rows := make([]boardSessionRow, 0, len(confine.Scopes))
	for _, record := range confine.Scopes {
		rows = append(rows, boardSessionRow{
			Text: "job " + tview.Escape(record.Name) + " · owner " + tview.Escape(record.Owner) + " · " + ownerLabel(record.Owner) +
				" · ram " + topRAMCell(record.RSSBytes) + " · age " + topAgeCell(record.AgeSeconds) +
				" · live " + confineBoolYesNo(record.SupervisorLive) + " · " + topCommandCell(record.Command),
		})
	}
	return rows
}

func boardSessionRows(data boardData) []boardSessionRow {
	ticketByWorktree := map[string]string{}
	rows := make([]boardSessionRow, 0)
	if data.LeaseCode != "" {
		rows = append(rows, boardSessionRow{Style: "unevaluated", Text: "leases unevaluated (ERROR " + data.LeaseCode + ")"})
	} else {
		for _, lease := range data.Leases {
			if lease.WorktreeID != "" && lease.TicketID != "" {
				ticketByWorktree[lease.WorktreeID] = lease.TicketID
			}
			style, state := "", "held"
			if lease.AgeNote == "stale (prior boot)" {
				style, state = "stale", "STALE"
			} else if lease.Expired {
				style, state = "expired", "EXPIRED"
			}
			actor := lease.Actor
			if actor == "" {
				actor = "aira"
			}
			age := lease.AgeNote
			if age == "" {
				age = "unevaluated"
			}
			rows = append(rows, boardSessionRow{
				Style: style,
				Text:  "lease " + lease.TicketID + " · " + state + " · " + tview.Escape(actor) + " · " + age,
			})
		}
	}
	rows = append(rows, formatConfineJobRows(data.Confine, data.ConfineCode, func(owner string) string {
		if runner.ConfineOwnerIsAttested(owner) {
			if id, ok := ticketByWorktree[owner]; ok {
				return "ticket " + id
			}
		}
		return "ticket unknown"
	})...)
	if len(rows) == 0 {
		rows = append(rows, boardSessionRow{Text: "no active claims"})
	}
	return rows
}

func boardColumnHeader(column boardColumn) string {
	if column.Code != "" {
		return column.Status + " · ERROR " + column.Code
	}
	if column.Truncated {
		return column.Status + " · " + strconv.Itoa(len(column.Cards)) + "/" + strconv.Itoa(column.Total) + " (lowest ids)"
	}
	return column.Status + " · " + strconv.Itoa(column.Total)
}

func boardCardLine(card boardCard) string {
	line := card.ID
	if card.Severity != "" {
		line += " " + card.Severity
	}
	badges := make([]string, 0, 3)
	if card.Hold {
		badges = append(badges, boardHoldBadge)
	}
	if card.ReadyBadge != "" {
		badges = append(badges, card.ReadyBadge)
	}
	if card.BlockedBadge != "" {
		badges = append(badges, card.BlockedBadge)
	}
	if len(badges) > 0 {
		line += " " + strings.Join(badges, " ")
	}
	if card.Kind != "" {
		line += "  " + card.Kind
	}
	if card.Title != "" {
		line += "  " + boardEscapeTruncate(card.Title)
	}
	return line
}

func boardSessionsText(rows []boardSessionRow) string {
	lines := make([]string, 0, len(rows))
	for _, row := range rows {
		switch row.Style {
		case "expired":
			lines = append(lines, "[red]"+row.Text+"[-]")
		case "stale":
			lines = append(lines, "[orange]"+row.Text+"[-]")
		case "unevaluated":
			lines = append(lines, "[yellow]"+row.Text+"[-]")
		default:
			lines = append(lines, row.Text)
		}
	}
	return strings.Join(lines, "\n")
}

func boardColumnTitle(status string, column boardColumn, hasData, stale bool, errorCode string) string {
	if !hasData {
		if stale && errorCode != "" {
			return status + " · unevaluated (ERROR " + errorCode + ")"
		}
		return status + " · loading…"
	}
	title := boardColumnHeader(column)
	if stale {
		title += " · stale"
	}
	return title
}

func boardHasTransportBanner(data boardData) string {
	codes := make([]string, 0, len(data.Columns)+2)
	for _, column := range data.Columns {
		codes = append(codes, column.Code)
	}
	codes = append(codes, data.ReadyCode, data.LeaseCode)
	shared := ""
	for i, code := range codes {
		if code == "" {
			return ""
		}
		if i == 0 {
			shared = code
		} else if code != shared {
			return ""
		}
	}
	return shared
}
