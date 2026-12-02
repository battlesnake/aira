package main

import (
	"context"
	"strconv"
	"strings"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
)

type boardDetailModel struct {
	Title     string
	Status    string
	Severity  string
	Kind      string
	Assignee  string
	Labels    string
	Milestone string
	Body      string
	Relations []string
	Findings  string
	ShowCode  string
	LinkCode  string
	FindCode  string
}

func fetchBoardDetail(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, id string) boardDetailModel {
	model := boardDetailModel{}
	var show struct {
		Title     string   `json:"title"`
		Status    string   `json:"status"`
		Severity  string   `json:"severity"`
		Kind      string   `json:"kind"`
		Assignee  *string  `json:"assignee"`
		Labels    []string `json:"labels"`
		Milestone *string  `json:"milestone"`
		Body      string   `json:"body"`
	}
	if code := dispatchTUIData(ctx, dispatcher, scope, core.Request{Verb: "show", Args: map[string]any{"selector": id}}, &show); code != "" {
		model.ShowCode = code
	} else {
		model.Title, model.Status, model.Severity, model.Kind = show.Title, show.Status, show.Severity, show.Kind
		if show.Assignee != nil {
			model.Assignee = strings.TrimSpace(*show.Assignee)
		}
		model.Labels = strings.Join(show.Labels, ", ")
		if show.Milestone != nil {
			model.Milestone = strings.TrimSpace(*show.Milestone)
		}
		model.Body = strings.TrimRight(show.Body, "\n")
	}

	var rels []domain.RelationView
	if code := dispatchTUIData(ctx, dispatcher, scope, core.Request{Verb: "link", Args: map[string]any{"list": true, "selector": id}}, &rels); code != "" {
		model.LinkCode = code
	} else {
		model.Relations = boardFormatRelations(rels)
	}

	var find struct {
		Total int `json:"total"`
	}
	if code := dispatchTUIData(ctx, dispatcher, scope, core.Request{Verb: "find", Args: map[string]any{"subverb": "ls", "query": "ticket:" + id}}, &find); code != "" {
		model.FindCode = code
	} else {
		model.Findings = strconv.Itoa(find.Total)
	}
	return model
}

func boardFormatRelations(views []domain.RelationView) []string {
	lines := make([]string, 0, len(views))
	for _, view := range views {
		kind := string(view.Kind)
		if kind == "" {
			kind = "relates"
		}
		if view.To == "" {
			lines = append(lines, kind)
		} else {
			lines = append(lines, kind+" "+view.To)
		}
	}
	return lines
}

func joinNonEmpty(sep string, parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, sep)
}

func boardDetailHeaderLine(card boardCard) string {
	return joinNonEmpty(" · ", card.ID, card.Status, card.Severity, card.Kind)
}

func boardDetailField(value, code, emptyLabel string) string {
	if code != "" {
		return "unevaluated (" + code + ")"
	}
	if strings.TrimSpace(value) == "" {
		return emptyLabel
	}
	return value
}

func boardDetailFetchedLines(model boardDetailModel) []string {
	lines := make([]string, 0, 7)
	lines = append(lines,
		"assignee: "+boardDetailField(model.Assignee, model.ShowCode, "—"),
		"labels: "+boardDetailField(model.Labels, model.ShowCode, "—"),
		"milestone: "+boardDetailField(model.Milestone, model.ShowCode, "—"),
	)
	switch {
	case model.LinkCode != "":
		lines = append(lines, "relations: unevaluated ("+model.LinkCode+")")
	case len(model.Relations) == 0:
		lines = append(lines, "relations: —")
	default:
		lines = append(lines, "relations:")
		for _, relation := range model.Relations {
			lines = append(lines, "  "+relation)
		}
	}
	lines = append(lines, "findings: "+boardDetailField(model.Findings, model.FindCode, "0"))
	return lines
}

func boardDetailMetaLines(card boardCard, detail boardDetailState) []string {
	lines := make([]string, 0, 8)
	badges := make([]string, 0, 3)
	if card.Hold {
		badges = append(badges, "hold")
	}
	if card.ReadyBadge != "" {
		badges = append(badges, card.ReadyBadge)
	}
	if card.BlockedBadge != "" {
		badges = append(badges, card.BlockedBadge+" blocked")
	}
	if len(badges) > 0 {
		lines = append(lines, strings.Join(badges, "  "))
	}
	if detail.State != "ready" {
		return append(lines, "loading…")
	}
	return append(lines, boardDetailFetchedLines(detail.Model)...)
}

func boardInfoDetail(card boardCard, detail boardDetailState) boardDetailState {
	if detail.ID != card.ID {
		return boardDetailState{ID: card.ID, State: "loading"}
	}
	return detail
}

func boardDetailOverlayText(id string, detail boardDetailState, humanize boardHumanizeState) string {
	if detail.State != "ready" {
		return "loading…"
	}
	model := detail.Model
	dispTitle, dispBody, label := boardHumanizeDisplay(id, model.Title, boardDetailBodyText(detail), humanize)
	header := id
	if model.ShowCode == "" {
		header = joinNonEmpty(" · ", id, model.Status, model.Severity, model.Kind)
	}
	if label != "" {
		header += " · " + label
	}
	var b strings.Builder
	b.WriteString(header + "\n")
	switch {
	case model.ShowCode != "":
		b.WriteString("(ticket unevaluated: " + model.ShowCode + ")\n")
	case strings.TrimSpace(dispTitle) != "":
		b.WriteString(dispTitle + "\n")
	}
	b.WriteString("\n" + strings.Join(boardDetailFetchedLines(model), "\n") + "\n\n" + dispBody)
	return b.String()
}

func boardDetailBodyText(detail boardDetailState) string {
	if detail.State != "ready" {
		return "loading…"
	}
	if detail.Model.ShowCode != "" {
		return "unevaluated (" + detail.Model.ShowCode + ")"
	}
	if strings.TrimSpace(detail.Model.Body) == "" {
		return "(no description)"
	}
	return detail.Model.Body
}
