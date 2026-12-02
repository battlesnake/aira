package main

import (
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/runner"
	"aira/internal/store"

	"github.com/rivo/tview"
)

type overviewGroup struct {
	ProjectID       string
	Canonical       store.RegistryEntry
	CanonicalIsMain bool
	LiveRootCount   int
	WorktreeIDs     []string
}

func overviewIsMainCheckout(entry store.RegistryEntry) bool {
	return entry.CommonDir != "" && entry.Root != "" &&
		filepath.Dir(filepath.Clean(entry.CommonDir)) == filepath.Clean(entry.Root)
}

func overviewGroupProjects(entries []store.RegistryEntry, rootExists func(string) bool) []overviewGroup {
	seen := map[string]bool{}
	var order []string
	byProject := map[string][]store.RegistryEntry{}
	for _, entry := range entries {
		if entry.WorktreeID == "" || entry.Root == "" || seen[entry.WorktreeID] {
			continue
		}
		seen[entry.WorktreeID] = true
		if rootExists != nil && !rootExists(entry.Root) {
			continue
		}
		if _, ok := byProject[entry.ProjectID]; !ok {
			order = append(order, entry.ProjectID)
		}
		byProject[entry.ProjectID] = append(byProject[entry.ProjectID], entry)
	}

	groups := make([]overviewGroup, 0, len(order))
	for _, projectID := range order {
		members := byProject[projectID]
		sort.Slice(members, func(i, j int) bool { return members[i].Root < members[j].Root })
		group := overviewGroup{ProjectID: projectID, LiveRootCount: len(members), Canonical: members[0]}
		for _, entry := range members {
			group.WorktreeIDs = append(group.WorktreeIDs, entry.WorktreeID)
			if !group.CanonicalIsMain && overviewIsMainCheckout(entry) {
				group.Canonical, group.CanonicalIsMain = entry, true
			}
		}
		groups = append(groups, group)
	}
	return groups
}

type overviewDiscovery struct {
	Slug     string
	Prefixes []string
	Code     string
}

type overviewListData struct {
	Groups       []overviewGroup
	Discoveries  map[string]overviewDiscovery
	Scopes       map[string]daemon.WorktreeScope
	Confine      *runner.ConfineListResult
	ConfineCode  string
	RegistryCode string
}

const overviewIdentityMismatchCode = "E_TUI_PROJECT_IDENTITY"

type overviewCard struct {
	ProjectID       string
	Slug            string
	Prefixes        []string
	CanonicalRoot   string
	CanonicalIsMain bool
	LiveRootCount   int
	State           string
	StateCode       string
	OwnedJobs       int
	Scope           daemon.WorktreeScope
	HasScope        bool
}

func overviewOwnedJobs(worktreeIDs []string, confine *runner.ConfineListResult) int {
	if confine == nil {
		return 0
	}
	owned := make(map[string]bool, len(worktreeIDs))
	for _, id := range worktreeIDs {
		owned[id] = true
	}
	count := 0
	for _, record := range confine.Scopes {
		if runner.ConfineOwnerIsAttested(record.Owner) && owned[record.Owner] {
			count++
		}
	}
	return count
}

func buildOverviewCards(data overviewListData) []overviewCard {
	cards := make([]overviewCard, 0, len(data.Groups))
	for _, group := range data.Groups {
		card := overviewCard{
			ProjectID:       group.ProjectID,
			CanonicalRoot:   group.Canonical.Root,
			CanonicalIsMain: group.CanonicalIsMain,
			LiveRootCount:   group.LiveRootCount,
			Prefixes:        group.Canonical.Prefixes,
			OwnedJobs:       overviewOwnedJobs(group.WorktreeIDs, data.Confine),
		}
		discovery := data.Discoveries[group.ProjectID]
		if discovery.Code != "" {
			card.State, card.StateCode = "unavailable", discovery.Code
		} else {
			card.State, card.Slug = "available", discovery.Slug
			if len(discovery.Prefixes) > 0 {
				card.Prefixes = discovery.Prefixes
			}
			if scope, ok := data.Scopes[group.ProjectID]; ok {
				card.Scope, card.HasScope = scope, true
			}
		}
		if card.Slug == "" {
			card.Slug = "(" + shortProjectID(group.ProjectID) + ")"
		}
		cards = append(cards, card)
	}
	sort.SliceStable(cards, func(i, j int) bool {
		if left, right := strings.ToLower(cards[i].Slug), strings.ToLower(cards[j].Slug); left != right {
			return left < right
		}
		return cards[i].CanonicalRoot < cards[j].CanonicalRoot
	})
	return cards
}

func overviewProjectForRoot(cards []overviewCard, root string) (string, bool) {
	for _, card := range cards {
		if card.CanonicalRoot == root {
			return card.ProjectID, true
		}
	}
	return "", false
}

func shortProjectID(projectID string) string {
	if len(projectID) > 12 {
		return projectID[:12]
	}
	if projectID == "" {
		return "unknown project"
	}
	return projectID
}

type overviewCardData struct {
	Loaded       bool
	Ejected      bool
	Code         string
	Distribution map[string]int
	Total        int
	Stale        bool
	LeaseCount   int
	LeaseKnown   bool
	LeaseCode    string
}

func overviewStateLabel(card overviewCard, data overviewCardData, present bool) string {
	switch {
	case card.State == "unavailable":
		return "unavailable (" + card.StateCode + ")"
	case !present || !data.Loaded:
		return "available · …"
	case data.Ejected:
		return "ejected"
	case data.Code != "":
		return "unevaluated (" + data.Code + ")"
	}
	label := "available · " + strconv.Itoa(data.Total) + " tickets"
	if breakdown := overviewDistributionText(data.Distribution); breakdown != "" {
		label += " · " + breakdown
	}
	if data.Stale {
		label += " · stale"
	}
	return label
}

func overviewDistributionText(distribution map[string]int) string {
	parts := make([]string, 0, len(distribution))
	for _, status := range domain.AllowedStatusStrings() {
		if count := distribution[status]; count > 0 {
			parts = append(parts, status+":"+strconv.Itoa(count))
		}
	}
	return strings.Join(parts, " ")
}

func overviewActivityText(card overviewCard, data overviewCardData, present bool) string {
	if card.State == "unavailable" || !present || !data.Loaded || data.Ejected || data.Code != "" {
		return ""
	}
	if !data.LeaseKnown {
		if data.LeaseCode != "" {
			return "act unevaluated (" + data.LeaseCode + ")"
		}
		return "act …"
	}
	return "act " + strconv.Itoa(data.LeaseCount+card.OwnedJobs)
}

func overviewCheckoutText(card overviewCard) string {
	label := "main"
	if !card.CanonicalIsMain {
		label = "no main checkout — showing " + tview.Escape(card.CanonicalRoot)
	}
	if card.LiveRootCount > 1 {
		label += " · " + strconv.Itoa(card.LiveRootCount) + " worktrees"
	}
	return "(" + label + ")"
}

func overviewCardLine(card overviewCard, data overviewCardData, present bool) string {
	line := tview.Escape(card.Slug)
	if len(card.Prefixes) > 0 {
		line += " [" + tview.Escape(strings.Join(card.Prefixes, ",")) + "]"
	}
	line += "  " + overviewStateLabel(card, data, present)
	if activity := overviewActivityText(card, data, present); activity != "" {
		line += "  " + activity
	}
	return line + "  " + overviewCheckoutText(card)
}

func overviewMatches(card overviewCard, query string) bool {
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" || strings.Contains(strings.ToLower(card.Slug), needle) || strings.Contains(strings.ToLower(card.ProjectID), needle) {
		return true
	}
	for _, prefix := range card.Prefixes {
		if strings.Contains(strings.ToLower(prefix), needle) {
			return true
		}
	}
	return false
}

func overviewJobsRows(confine *runner.ConfineListResult, confineCode string, ownerProject map[string]string) []boardSessionRow {
	rows := formatConfineJobRows(confine, confineCode, func(owner string) string {
		if runner.ConfineOwnerIsAttested(owner) {
			if slug, ok := ownerProject[owner]; ok {
				return "project " + tview.Escape(slug)
			}
		}
		return "project unknown"
	})
	if len(rows) == 0 {
		return []boardSessionRow{{Text: "no running jobs"}}
	}
	return rows
}

func overviewOwnerProject(cards []overviewCard, groups []overviewGroup) map[string]string {
	slugByProject := make(map[string]string, len(cards))
	for _, card := range cards {
		slugByProject[card.ProjectID] = card.Slug
	}
	ownerProject := map[string]string{}
	for _, group := range groups {
		slug := slugByProject[group.ProjectID]
		if slug == "" {
			slug = shortProjectID(group.ProjectID)
		}
		for _, id := range group.WorktreeIDs {
			ownerProject[id] = slug
		}
	}
	return ownerProject
}
