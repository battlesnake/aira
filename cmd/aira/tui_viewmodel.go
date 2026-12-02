package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"aira/internal/store"
)

type listEnvelope struct {
	Total        int              `json:"total"`
	Rows         []map[string]any `json:"rows"`
	Distribution map[string]int   `json:"distribution,omitempty"`
	Truncated    bool             `json:"truncated,omitempty"`
}

type gaugeFetch struct {
	Name      string
	Result    store.GaugeResult
	ErrorCode string
}

func ticketListViewModel(data listEnvelope) panelModel {
	model := panelModel{Headers: []string{"ID", "Status", "Kind", "Severity", "Assignee", "Milestone"}}
	for _, item := range data.Rows {
		hold, _ := item["hold"].(bool)
		model.Rows = append(model.Rows, tableRow{ID: textCell(item["id"]), Hold: hold, Cells: []string{
			textCell(item["id"]), textCell(item["status"]), textCell(item["kind"]), textCell(item["severity"]),
			textCell(item["assignee"]), textCell(item["milestone"]),
		}})
	}
	model.Footer = envelopeFooter(data)
	return model
}

func readyListViewModel(data listEnvelope) panelModel {
	model := panelModel{Headers: []string{"ID", "Status", "Kind", "Severity", "Ready", "Verdict"}}
	for _, item := range data.Rows {
		ready, style := "UNEVALUATED", "unevaluated"
		if value, ok := item["ready"].(bool); ok {
			style = ""
			if value {
				ready = "yes"
			} else {
				ready = "no"
			}
		}
		model.Rows = append(model.Rows, tableRow{ID: textCell(item["id"]), Style: style, Cells: []string{
			textCell(item["id"]), textCell(item["status"]), textCell(item["kind"]), textCell(item["severity"]), ready, textCell(item["verdict"]),
		}})
	}
	model.Footer = envelopeFooter(data)
	return model
}

func findingListViewModel(data listEnvelope) panelModel {
	model := panelModel{Headers: []string{"ID", "Ticket", "Severity", "Status", "Evaluation"}}
	for _, item := range data.Rows {
		status := textCell(item["disposition"])
		if status == "" {
			status = textCell(item["verdict"])
		}
		evaluation, style := "evaluated", ""
		if value, _ := item["unevaluated"].(bool); value {
			evaluation, style = "UNEVALUATED", "unevaluated"
			if reason := textCell(item["error"]); reason != "" {
				evaluation += ": " + reason
			}
		}
		model.Rows = append(model.Rows, tableRow{ID: textCell(item["id"]), Style: style, Cells: []string{
			textCell(item["id"]), textCell(item["ticket"]), textCell(item["severity"]), status, evaluation,
		}})
	}
	model.Footer = envelopeFooter(data)
	return model
}

func leaseListViewModel(rows []store.HeldLeaseRow, tokenSnapshots ...map[string]string) panelModel {
	model := panelModel{Headers: []string{"Ticket", "Actor", "Worktree", "Generation", "TTL", "State", "Age"}}
	var tokens map[string]string
	if len(tokenSnapshots) > 0 {
		tokens = tokenSnapshots[0]
	}
	for _, lease := range rows {
		state, style := "HELD", ""
		if lease.AgeNote == "stale (prior boot)" {
			state, style = "STALE", "stale"
		} else if lease.Expired {
			state, style = "EXPIRED", "expired"
		}
		age := lease.AgeNote
		if age != "" {
			age += " — as of last refresh"
		}
		model.Rows = append(model.Rows, tableRow{ID: lease.TicketID, Style: style, LeaseToken: tokens[lease.TicketID], LeaseVersion: lease.Generation, Cells: []string{
			lease.TicketID, lease.Actor, lease.WorktreeID, fmt.Sprint(lease.Generation), time.Duration(lease.TTLNanos).String(), state, age,
		}})
	}
	return model
}

func insightViewModel(fetches []gaugeFetch) panelModel {
	model := panelModel{}
	for _, fetch := range fetches {
		name := fetch.Name
		if name == "" {
			name = fetch.Result.Name
		}
		tile := gaugeTile{Name: name}
		switch {
		case fetch.ErrorCode != "":
			tile.Value, tile.ErrorCode = "ERROR", fetch.ErrorCode
		case fetch.Result.Unevaluated:
			tile.Value, tile.Unevaluated, tile.Reason = "UNEVALUATED", true, fetch.Result.UnevaluatedReason
		default:
			tile.Value, tile.Direction = gaugeValue(fetch.Result), fetch.Result.Direction
			if fetch.Result.Baseline != nil {
				tile.Baseline = honestJSONValue(fetch.Result.Baseline)
			}
		}
		model.Tiles = append(model.Tiles, tile)
	}
	return model
}

func gaugeValue(result store.GaugeResult) string {
	for _, candidate := range []any{result.Value, result.Breakdown, result.Fields, result.Distributions} {
		if candidate != nil {
			return strings.TrimSpace(honestJSONValue(candidate) + " " + string(result.Kind))
		}
	}
	return "(no observed value)"
}

func honestJSONValue(value any) string {
	if raw, err := json.Marshal(value); err == nil {
		return strings.Trim(string(raw), `"`)
	}
	return fmt.Sprint(value)
}

func eventViewModel(events []store.WatchEvent) panelModel {
	model := panelModel{Headers: []string{"Seq", "At", "Actor", "Verb", "Target"}}
	for _, event := range events {
		model.Rows = append(model.Rows, tableRow{Cells: []string{
			fmt.Sprint(event.Seq), event.At, event.Actor, event.Verb, event.Target,
		}})
	}
	return model
}

func envelopeFooter(data listEnvelope) string {
	parts := make([]string, 0, 2)
	if data.Truncated {
		parts = append(parts, fmt.Sprintf("TRUNCATED: showing %d of %d", len(data.Rows), data.Total))
	}
	if data.Distribution != nil {
		keys := make([]string, 0, len(data.Distribution))
		for key := range data.Distribution {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		cells := make([]string, 0, len(keys))
		for _, key := range keys {
			cells = append(cells, fmt.Sprintf("%s=%d", key, data.Distribution[key]))
		}
		parts = append(parts, "distribution: "+strings.Join(cells, ", "))
	}
	return strings.Join(parts, " | ")
}

func textCell(value any) string {
	switch value := value.(type) {
	case nil:
		return ""
	case string:
		return value
	case fmt.Stringer:
		return value.String()
	default:
		if raw, err := json.Marshal(value); err == nil && string(raw) != "null" {
			return strings.Trim(string(raw), `"`)
		}
		return fmt.Sprint(value)
	}
}
