package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"

	"aira/internal/app"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/runner"
	"aira/internal/store"
)

const tuiDecodeError = "E_TUI_DECODE"

type tuiLeaseTokenResolver interface {
	TUILeaseToken(daemon.WorktreeScope, string) (string, error)
}

func decodeTUIResponse(response core.Response, target any) string {
	if !response.OK {
		if response.Code != "" {
			return response.Code
		}
		return "E_TUI_UNKNOWN"
	}
	raw, err := responsePayload(response)
	if err != nil {
		return tuiDecodeError
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return tuiDecodeError
	}
	if err := json.Unmarshal(trimmed, target); err != nil {
		return tuiDecodeError
	}
	return ""
}

// decodeTUIResponseWithWarnings decodes response into target and returns its envelope warnings.
func decodeTUIResponseWithWarnings(response core.Response, target any) (string, []string) {
	return decodeTUIResponse(response, target), append([]string(nil), response.Warnings...)
}

func dispatchTUIDataWithWarnings(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, request core.Request, target any) (string, []string) {
	if err := ctx.Err(); err != nil {
		return "E_TUI_CANCELLED", nil
	}
	return decodeTUIResponseWithWarnings(dispatcher.Dispatch(ctx, scope, request), target)
}

func dispatchTUIData(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, request core.Request, target any) string {
	code, _ := dispatchTUIDataWithWarnings(ctx, dispatcher, scope, request, target)
	return code
}

func fetchConfineList(ctx context.Context, dispatcher Dispatcher) (*runner.ConfineListResult, string) {
	var confine runner.ConfineListResult
	req := core.Request{Verb: "confine-list", Args: map[string]any{
		"slice": runner.ResolveConfineSlice(""), "owner": runner.ConfineUnknownOwner,
	}}
	if code := dispatchTUIData(ctx, dispatcher, daemon.WorktreeScope{}, req, &confine); code != "" {
		return nil, code
	}
	return &confine, ""
}

func fetchConfineSessions(ctx context.Context, dispatcher Dispatcher) (*runner.ConfineSessionsResult, string) {
	var sessions runner.ConfineSessionsResult
	req := core.Request{Verb: "confine-sessions", Args: map[string]any{"owner": runner.ConfineUnknownOwner}}
	if code := dispatchTUIData(ctx, dispatcher, daemon.WorktreeScope{}, req, &sessions); code != "" {
		return nil, code
	}
	return &sessions, ""
}

func fetchConfineTrends(ctx context.Context, dispatcher Dispatcher, window string) (*runner.ConfineTrendsResult, string) {
	var trends runner.ConfineTrendsResult
	req := core.Request{Verb: "confine-trends", Args: map[string]any{"owner": runner.ConfineUnknownOwner, "since": window}}
	if code := dispatchTUIData(ctx, dispatcher, daemon.WorktreeScope{}, req, &trends); code != "" {
		return nil, code
	}
	return &trends, ""
}

func fetchHeldLeases(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope) ([]store.HeldLeaseRow, string) {
	var leases struct {
		Total int                  `json:"total"`
		Rows  []store.HeldLeaseRow `json:"rows"`
	}
	code := dispatchTUIData(ctx, dispatcher, scope, core.Request{Verb: "lease", Args: map[string]any{"subverb": "ls"}}, &leases)
	return leases.Rows, code
}

func fetchTUIView(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, view tuiView, generation int) fetchResult {
	result := fetchResult{View: view, Generation: generation}
	if root, ok := overviewCardViewRoot(view); ok {
		result.OverviewCard = fetchOverviewCard(ctx, dispatcher, root)
		return result
	}
	if window, ok := strings.CutPrefix(string(view), trendsViewPrefix); ok {
		result.Trends, result.Code = fetchConfineTrends(ctx, dispatcher, window)
		return result
	}
	switch view {
	case viewTickets:
		var data listEnvelope
		if result.Code = dispatchTUIData(ctx, dispatcher, scope, core.Request{Verb: "list", Args: map[string]any{}}, &data); result.Code != "" {
			return result
		}
		result.Model = ticketListViewModel(data)
		if len(result.Model.Rows) > 0 && result.Model.Rows[0].ID != "" {
			result.Model.Detail = fetchTicketDetail(ctx, dispatcher, scope, result.Model.Rows[0].ID)
		}
	case viewReady:
		var data listEnvelope
		if result.Code = dispatchTUIData(ctx, dispatcher, scope, core.Request{Verb: "ready", Args: map[string]any{}}, &data); result.Code != "" {
			return result
		}
		result.Model = readyListViewModel(data)
	case viewLeases:
		rows, code := fetchHeldLeases(ctx, dispatcher, scope)
		if code != "" {
			result.Code = code
			return result
		}
		tokens := make(map[string]string)
		if resolver, ok := dispatcher.(tuiLeaseTokenResolver); ok {
			for _, lease := range rows {
				if lease.WorktreeID != scope.WorktreeID {
					continue
				}
				if token, err := resolver.TUILeaseToken(scope, lease.TicketID); err == nil && token != "" {
					tokens[lease.TicketID] = token
				}
			}
		}
		result.Model = leaseListViewModel(rows, tokens)
	case viewFindings:
		var data listEnvelope
		if result.Code = dispatchTUIData(ctx, dispatcher, scope, core.Request{Verb: "find", Args: map[string]any{"subverb": "ls"}}, &data); result.Code != "" {
			return result
		}
		result.Model = findingListViewModel(data)
		if len(result.Model.Rows) > 0 && result.Model.Rows[0].ID != "" {
			result.Model.Detail = fetchFindingDetail(ctx, dispatcher, scope, result.Model.Rows[0].ID)
		}
	case viewInsights:
		result.Model, result.Code = fetchInsights(ctx, dispatcher, scope)
	case viewEvents:
		result.Model = eventViewModel(nil)
	case viewTiers:
		result.Sessions, result.Code = fetchConfineSessions(ctx, dispatcher)
	case viewTop, viewOverviewJobs:
		result.Top, result.Code = fetchConfineList(ctx, dispatcher)
	case viewOverview:
		data := fetchOverviewList(ctx, dispatcher)
		if data.RegistryCode != "" {
			result.Code = data.RegistryCode
		} else {
			result.Overview = data
		}
	case viewBoard:
		data := fetchBoardData(ctx, dispatcher, scope)
		if code := boardHasTransportBanner(*data); code != "" {
			result.Code = code
		} else {
			result.Board = data
		}
	}
	return result
}

// fetchBoardData composes the board's read surface in four RPCs: one unfiltered
// `list` grouped by status in memory, `ready`, `lease ls`, and machine-wide
// `confine-list`.
func fetchBoardData(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope) *boardData {
	data := &boardData{}
	seen := map[string]bool{}
	collect := func(list []string) {
		for _, warning := range list {
			if warning != "" && !seen[warning] {
				seen[warning] = true
				data.Warnings = append(data.Warnings, warning)
			}
		}
	}

	var env listEnvelope
	listCode, warnings := dispatchTUIDataWithWarnings(ctx, dispatcher, scope,
		core.Request{Verb: "list", Args: map[string]any{}}, &env)
	collect(warnings)
	byStatus := make(map[string][]map[string]any)
	for _, row := range env.Rows {
		status := textCell(row["status"])
		byStatus[status] = append(byStatus[status], row)
	}
	for _, status := range domain.AllowedStatusStrings() {
		rows := byStatus[status]
		col := boardColumnFetch{Status: status, Rows: rows, Total: len(rows), Code: listCode}
		if listCode == "" {
			if env.Distribution != nil {
				col.Total = max(env.Distribution[status], len(rows))
				col.Truncated = len(rows) < col.Total
			} else if env.Truncated {
				col.Truncated = true
			}
		}
		data.Columns = append(data.Columns, col)
	}

	// Dispatch ready directly so envelope verdict Code=="UNEVALUATED" survives.
	if ctx.Err() != nil {
		data.ReadyCode = "E_TUI_CANCELLED"
	} else {
		readyResponse := dispatcher.Dispatch(ctx, scope, core.Request{Verb: "ready", Args: map[string]any{}})
		data.ReadyCode = decodeTUIResponse(readyResponse, &data.Ready)
		data.ReadyUnevaluated = readyResponse.Code == "UNEVALUATED"
		collect(readyResponse.Warnings)
	}

	data.Leases, data.LeaseCode = fetchHeldLeases(ctx, dispatcher, scope)
	data.Confine, data.ConfineCode = fetchConfineList(ctx, dispatcher)
	return data
}

// boardSearchFetch holds a board content-search grep reply.
type boardSearchFetch struct {
	Query       string
	Rows        []map[string]any
	Code        string
	Unevaluated bool
	Truncated   bool
}

func fetchBoardSearch(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, query string) boardSearchFetch {
	fetch := boardSearchFetch{Query: query}
	var env struct {
		Total       int              `json:"total"`
		Rows        []map[string]any `json:"rows"`
		Unevaluated bool             `json:"unevaluated"`
		Truncated   bool             `json:"truncated"`
	}
	fetch.Code = dispatchTUIData(ctx, dispatcher, scope,
		core.Request{Verb: "grep", Args: map[string]any{"query": boardGrepPhrase(query), "kind": "ticket"}}, &env)
	fetch.Rows, fetch.Unevaluated, fetch.Truncated = env.Rows, env.Unevaluated, env.Truncated
	return fetch
}

// boardGetFetch holds a `show` existence probe reply for an id-shaped query.
type boardGetFetch struct {
	Query string
	Found bool
	Title string
}

func fetchBoardGet(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, id string) boardGetFetch {
	fetch := boardGetFetch{Query: id}
	var row map[string]any
	if code := dispatchTUIData(ctx, dispatcher, scope,
		core.Request{Verb: "show", Args: map[string]any{"selector": id}}, &row); code == "" && row != nil {
		fetch.Found, fetch.Title = true, textCell(row["title"])
	}
	return fetch
}

// Overview impure seams, injectable in tests.
var (
	overviewRegistrySnapshot = func() ([]store.RegistryEntry, error) {
		paths, err := daemon.PathsFromEnv()
		if err != nil {
			return nil, err
		}
		return store.ListRegistryEntries(paths.RegistryPath)
	}
	overviewDiscover   = app.Discover
	overviewBuildScope = func(project app.Project) (daemon.WorktreeScope, error) {
		paths, err := daemon.PathsFromEnv()
		if err != nil {
			return daemon.WorktreeScope{}, err
		}
		return daemon.ScopeFromProject(project, paths)
	}
	overviewRootExists = func(root string) bool {
		_, err := os.Stat(root)
		return err == nil
	}
)

// overviewCardResult holds one project's lazy count/lease fetch reply.
type overviewCardResult struct {
	ProjectID    string
	Distribution map[string]int
	Total        int
	Stale        bool
	Code         string
	LeaseCount   int
	LeaseCode    string
}

// fetchOverviewList composes the overview's list read: registry, Discover per
// canonical root, plus one machine-wide confine listing.
func fetchOverviewList(ctx context.Context, dispatcher Dispatcher) *overviewListData {
	data := &overviewListData{Discoveries: map[string]overviewDiscovery{}, Scopes: map[string]daemon.WorktreeScope{}}
	entries, err := overviewRegistrySnapshot()
	if err != nil {
		data.RegistryCode = decodeErrorCode(err)
		return data
	}
	data.Groups = overviewGroupProjects(entries, overviewRootExists)
	for _, group := range data.Groups {
		if ctx.Err() != nil {
			data.Discoveries[group.ProjectID] = overviewDiscovery{Code: "E_TUI_CANCELLED"}
			continue
		}
		project, discoverErr := overviewDiscover(ctx, group.Canonical.Root)
		if discoverErr != nil {
			data.Discoveries[group.ProjectID] = overviewDiscovery{Code: decodeErrorCode(discoverErr)}
			continue
		}
		discovery := overviewDiscovery{Slug: project.Config.Project.Slug, Prefixes: project.Config.Project.Prefixes}
		if scope, scopeErr := overviewBuildScope(project); scopeErr == nil {
			data.Scopes[group.ProjectID] = scope
		} else {
			discovery.Code = decodeErrorCode(scopeErr)
		}
		data.Discoveries[group.ProjectID] = discovery
	}
	data.Confine, data.ConfineCode = fetchConfineList(ctx, dispatcher)
	return data
}

// fetchOverviewCard performs one project's lazy count/lease read.
func fetchOverviewCard(ctx context.Context, dispatcher Dispatcher, root string) *overviewCardResult {
	result := &overviewCardResult{}
	project, err := overviewDiscover(ctx, root)
	if err != nil {
		result.Code = decodeErrorCode(err)
		return result
	}
	result.ProjectID = project.ProjectID
	scope, scopeErr := overviewBuildScope(project)
	if scopeErr != nil {
		result.Code = decodeErrorCode(scopeErr)
		return result
	}
	var count struct {
		Total        int            `json:"total"`
		Distribution map[string]int `json:"distribution"`
	}
	var warnings []string
	result.Code, warnings = dispatchTUIDataWithWarnings(ctx, dispatcher, scope,
		core.Request{Verb: "count", Args: map[string]any{"query": "", "by": "status"}}, &count)
	if result.Code == "" {
		result.Distribution, result.Total = count.Distribution, count.Total
		for _, warning := range warnings {
			if warning == "W_STALE_INDEX" {
				result.Stale = true
			}
		}
	}
	leases, leaseCode := fetchHeldLeases(ctx, dispatcher, scope)
	result.LeaseCode = leaseCode
	if leaseCode == "" {
		result.LeaseCount = len(leases)
	}
	return result
}

// decodeErrorCode extracts a stable error code from an app/store error.
func decodeErrorCode(err error) string {
	if err == nil {
		return ""
	}
	if code := store.ErrorCode(err); code != "" {
		return code
	}
	return "E_INTERNAL"
}

func fetchTicketDetail(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, id string) string {
	sections := []struct {
		name    string
		request core.Request
	}{
		{name: "Ticket", request: core.Request{Verb: "show", Args: map[string]any{"selector": id}}},
		{name: "Readiness", request: core.Request{Verb: "ready", Args: map[string]any{"selector": id}}},
		{name: "Relations", request: core.Request{Verb: "link", Args: map[string]any{"list": true, "selector": id}}},
		{name: "Findings", request: core.Request{Verb: "find", Args: map[string]any{"subverb": "ls", "query": "ticket:" + id}}},
	}
	parts := make([]string, 0, len(sections))
	for _, section := range sections {
		parts = append(parts, fetchDetailSection(ctx, dispatcher, scope, section.name, section.request))
	}
	return strings.Join(parts, "\n\n")
}

func fetchFindingDetail(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, id string) string {
	return fetchDetailSection(ctx, dispatcher, scope, "Finding", core.Request{Verb: "find", Args: map[string]any{"subverb": "show", "selector": id}})
}

func fetchDetailSection(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, name string, request core.Request) string {
	response := dispatcher.Dispatch(ctx, scope, request)
	var data any
	if code := decodeTUIResponse(response, &data); code != "" {
		return name + ": ERROR " + code
	}
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return name + ": ERROR " + tuiDecodeError
	}
	return name + ":\n" + string(raw)
}

func fetchInsights(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope) (panelModel, string) {
	var registry []struct {
		Name string `json:"name"`
	}
	if code := dispatchTUIData(ctx, dispatcher, scope, core.Request{Verb: "insights", Args: map[string]any{"subverb": "ls"}}, &registry); code != "" {
		return panelModel{}, code
	}
	fetches := make([]gaugeFetch, 0, len(registry))
	for _, item := range registry {
		var gauge store.GaugeResult
		code := dispatchTUIData(ctx, dispatcher, scope, core.Request{Verb: "insights", Args: map[string]any{"subverb": "show", "name": item.Name}}, &gauge)
		fetches = append(fetches, gaugeFetch{Name: item.Name, Result: gauge, ErrorCode: code})
	}
	return insightViewModel(fetches), ""
}
