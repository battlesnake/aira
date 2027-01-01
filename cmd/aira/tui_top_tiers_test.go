package main

// AIRA-434 stage 2b: the Tiers view of `aira top` and its key table.

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/runner"
	"aira/internal/testdeadline"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

const (
	tiersNow    = int64(1_800_000_000_000)
	tiersHour   = int64(3_600_000)
	ownerDeploy = "cc-1a2b3c4d-0000-4000-8000-000000000001"
	ownerSpeed  = "agy-77aa01bc-0000-4000-8000-000000000002"
	ownerOld    = "cc-9f8e7d6c-0000-4000-8000-000000000003"
	ownerIdle   = "codex-00000000-0000-4000-8000-0000000000aa"
	repoAira    = "aaaaaaaaaaaaaaaa"
	repoClops   = "3fa9c1d2bbbbbbbb"
	repoFork    = "cccccccccccccccc"
)

// tierRecord is one listed job of owner; pane and name are what the daemon knows.
func tierRecord(name, owner string, pane, repo, repoName *string) runner.ConfineRecord {
	return runner.ConfineRecord{Name: name, Owner: owner, ScopeID: "CONFINE-" + name + "-4100-aa@" + owner, Pane: pane, Repo: repo, RepoName: repoName}
}

func tierList(marks map[string]string, scopes, queued []runner.ConfineRecord, counts ...runner.ConfineOwnerQueue) runner.ConfineListResult {
	list := topTestListing(topTestFrame(), scopes...)
	list.Queued, list.QueuedByOwner = queued, counts
	rows := []runner.ConfineSessionTier{}
	for owner, tier := range marks {
		rows = append(rows, runner.ConfineSessionTier{Owner: owner, Tier: tier})
	}
	list.SessionTiers = &rows
	return list
}

func tierHistory(sessions ...runner.ConfineSession) *runner.ConfineSessionsResult {
	return &runner.ConfineSessionsResult{Verdict: "pass", Sessions: sessions}
}

func pastSession(owner, name string, agoMS int64, repos ...string) runner.ConfineSession {
	session := runner.ConfineSession{Owner: owner, SessionName: name, LastEndedMS: tiersNow - agoMS}
	for i := 0; i < len(repos); i += 2 {
		session.Repos = append(session.Repos, runner.ConfineSessionRepo{Repo: repos[i], RepoName: repos[i+1], LastEndedMS: session.LastEndedMS})
	}
	return session
}

// tierScreenText is the model as text, one row a line, cells joined by " | ".
func tierScreenText(model panelModel) string {
	var lines []string
	for _, row := range model.Rows {
		line := strings.Join(row.Cells, " | ")
		if row.Style == rowStyleDim {
			line += " (dim)"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func buildTiers(list runner.ConfineListResult, tiers tiersState) panelModel {
	return tiersViewModel(list, tierSessions(list, tiers.Recent, tiers.History, tiersNow), tiers, tiersNow)
}

// verifies: AIRA-434 — the view model: bands highest first, a marked session in
// its band whatever its age, running before queued before idle, the 24 h cut of
// the medium band, an old mark last and dimmed, `not on record` for a mark the
// history does not hold, and the counts and the board-only note in the header.
// Mutations: the cut dropped; an old mark hidden; the idle sorted by name.
func TestTiersViewModel(t *testing.T) {
	aira, clops, deploy, speed := "aira", "clops", "deploy-main", "speed-sweep"
	id, fork := repoAira, repoClops
	list := tierList(map[string]string{ownerDeploy: "highest", ownerSpeed: "high", ownerOld: "high", "never": "high"},
		[]runner.ConfineRecord{tierRecord("a", ownerDeploy, &deploy, &id, &aira), tierRecord("b", "field", nil, nil, nil)},
		[]runner.ConfineRecord{tierRecord("c", ownerDeploy, &deploy, &fork, &clops), tierRecord("d", ownerIdle, &speed, nil, nil)},
		runner.ConfineOwnerQueue{Owner: ownerDeploy, Repo: repoClops, Queued: 12},
		runner.ConfineOwnerQueue{Owner: ownerIdle, Queued: 1})
	history := tierHistory(
		pastSession(ownerSpeed, "speed", 3*tiersHour, repoClops, "clops", repoAira, "aira"),
		pastSession("recent-b", "", 2*tiersHour, repoFork, ""),
		pastSession("recent-a", "zeta", 1*tiersHour, runner.RepoIdentityNone, ""),
		pastSession("yesterday", "", 25*tiersHour, repoAira, "aira"),
		pastSession(ownerOld, "", 6*24*tiersHour, repoFork, ""),
	)
	got := tierScreenText(buildTiers(list, tiersState{History: history}))
	want := `-- HIGHEST (1) --
deploy-main | claude | aira +1 | 1 | 12 | now | cc-1a2b3c4d
-- HIGH (3) --
speed | agy | clops +1 | 0 | 0 | 3h ago | agy-00000002
- | claude | repo cccccccc | 0 | 0 | 6d ago | cc-9f8e7d6c (dim)
- | - | - | 0 | 0 | not on record | never (dim)
-- MEDIUM (default; 4 with a job in 24h, 2 with work now; board-only sessions not shown) --
- | - | - | 1 | 0 | now | field
speed-sweep | codex | - | 0 | 1 | now | codex-000000aa
zeta | - | (none known) | 0 | 0 | 1h ago | recent-a
- | - | repo cccccccc | 0 | 0 | 2h ago | recent-b
-- LOW (0) --
-- LOWEST (0) --`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	// Before the history is read nothing claims to know it.
	got = tierScreenText(buildTiers(list, tiersState{}))
	if !strings.Contains(got, "2 with work now; run history not read") || strings.Contains(got, "not on record") || strings.Contains(got, "zeta") {
		t.Fatalf("without a history:\n%s", got)
	}
	// Tiers the daemon did not load are not shown as medium.
	list.SessionTiers = nil
	got = tierScreenText(buildTiers(list, tiersState{History: history}))
	if !strings.HasPrefix(got, "-- TIERS UNEVALUATED (6 sessions") || strings.Contains(got, "MEDIUM") {
		t.Fatalf("unevaluated tiers:\n%s", got)
	}
}

// verifies: AIRA-434 — a repository recorded under two names (its directory was
// renamed) reads the same at every refresh: the name a session with a job reports,
// else the latest stored one. Mutation: the first name met in map order.
func TestTiersRepositoryNameIsTheLatest(t *testing.T) {
	live, repo, now := "deploy", "aaaaaaaaaaaaaaaa", "renamed"
	for range 50 { // map order must not choose
		sessions := tierSessions(tierList(nil, []runner.ConfineRecord{tierRecord("a", ownerSpeed, &live, &repo, &now)}, nil), nil,
			tierHistory(pastSession("aa-first", "", 500, repo, "old"), pastSession(ownerDeploy, "", 100, repo, "older"),
				pastSession("bb", "", 100, "bbbbbbbbbbbbbbbb", "newer-b"), pastSession("aa-second", "", 900, "bbbbbbbbbbbbbbbb", "older-b")), tiersNow)
		if len(sessions) != 5 {
			t.Fatalf("%d sessions, want 5", len(sessions))
		}
		for _, session := range sessions {
			if want := map[string]string{repo: "renamed", "bbbbbbbbbbbbbbbb": "newer-b"}[session.Repos[0].Repo]; session.Repos[0].RepoName != want {
				t.Fatalf("%s: repository %q, want %q", session.Owner, session.Repos[0].RepoName, want)
			}
		}
	}
}

// verifies: AIRA-434 — where each cell's fact comes from: a live name over a
// stored one; the stored one for a session whose jobs are all beyond the 64
// listed rows, with its repositories from the count's hashes, by name when any
// row knows it; two repositories of one name told apart; a hand-chosen name that
// looks like a harness's is no harness; a job that ended a moment ago stays
// before the history has it; workers are not jobs. Mutations: the stored name
// first; the harness from the prefix alone; the hash dropped from a clash.
func TestTiersCellsTruthTable(t *testing.T) {
	aira, live := "aira", "live-name"
	id, fork := repoAira, repoFork
	worker := tierRecord("w", ownerDeploy, nil, nil, nil)
	worker.Worker = true
	list := tierList(nil,
		[]runner.ConfineRecord{tierRecord("a", ownerDeploy, &live, &id, &aira), worker, tierRecord("b", "cc-deploy", nil, &fork, &aira), tierRecord("u", runner.ConfineUnknownOwner, nil, nil, nil)},
		nil,
		runner.ConfineOwnerQueue{Owner: ownerSpeed, Repo: repoAira, Queued: 40}, runner.ConfineOwnerQueue{Owner: ownerSpeed, Repo: repoClops, Queued: 2})
	tiers := tiersState{
		History: tierHistory(pastSession(ownerDeploy, "stored-old", tiersHour, repoClops, ""), pastSession(ownerSpeed, "stored", tiersHour, repoFork, "aira")),
		Recent:  map[string]tierSession{"just-ended": {Owner: "just-ended", Name: "ended", Running: 1, Repos: []runner.ConfineSessionRepo{{Repo: repoClops}}, LastMS: tiersNow - 2000}},
	}
	got := tierScreenText(buildTiers(list, tiers))
	want := `-- HIGHEST (0) --
-- HIGH (0) --
-- MEDIUM (default; 4 with a job in 24h, 3 with work now; board-only sessions not shown) --
- | - | aira cccccccc | 1 | 0 | now | cc-deploy
live-name | claude | aira aaaaaaaa | 1 | 0 | now | cc-1a2b3c4d
stored | agy | aira aaaaaaaa +1 | 0 | 42 | now | agy-00000002
ended | - | repo 3fa9c1d2 | 0 | 0 | 2s ago | just-ended
-- LOW (0) --
-- LOWEST (0) --`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// verifies: AIRA-434 — every cell of the view is bounded and cannot colour or
// break the screen, however long or hostile a window name, directory name or
// owner is.
func TestTiersCellsAreBoundedAndEscaped(t *testing.T) {
	hostile := "[red]" + strings.Repeat("\x1b", 300)
	id := repoAira
	list := tierList(nil, []runner.ConfineRecord{tierRecord("a", strings.Repeat("o", 64), &hostile, &id, &hostile)}, nil)
	for column, cell := range buildTiers(list, tiersState{}).Rows[3].Cells {
		if n := utf8.RuneCountInString(cell); n > 7*tiersOwnerRunes || strings.ContainsRune(cell, '\x1b') || strings.Contains(cell, "[red]") {
			t.Errorf("column %d: %d runes: %q", column, n, cell)
		}
	}
}

// tiersTestState is a Tiers view over list, built without a screen.
func tiersTestState(list runner.ConfineListResult, history *runner.ConfineSessionsResult) tuiState {
	state := newTUIStateForViews(8, topOnlyViews, nil)
	state.Projectless, state.ConfineOwner, state.Active = true, "operator", viewTiers
	state.Tiers.History = history
	state.Top.lastSnapshot = &list
	return rebuildTiers(state)
}

func sentTier(t *testing.T, commands []tuiCmd) string {
	t.Helper()
	for _, command := range commands {
		if command.Kind == cmdPalette {
			args := command.Palette.Args
			if command.Palette.Verb != topTierVerb || args["owner"] != "operator" || len(args) != 3 {
				t.Fatalf("sent %+v", command.Palette)
			}
			return fmt.Sprint(args["session"], " ", args["tier"])
		}
	}
	return ""
}

// answerTier plays the daemon's reply to the move in flight.
func answerTier(state tuiState, session, previous, tier string) tuiState {
	data, _ := json.Marshal(runner.ConfineSessionTierResult{Session: session, Tier: tier, Previous: previous})
	state = onTierSet(state, data)
	state, _ = onPaletteResult(state, paletteApplied, core.New(nil).DispatchDescriptors())
	return state
}

// verifies: AIRA-434 — `+ - m u` each send exactly one request with the FULL
// owner; after the reply the highlight is still on the same session and a second
// `+` asks for the next tier, without waiting for a list; a list asked for before
// the reply cannot put the old mark back; at the end of the scale, and with
// unevaluated tiers, nothing is sent and the footer says why. Mutations: the short
// owner sent; the marks updated only by the next list; the late list's marks used.
func TestTiersKeysMoveTheHighlightedSession(t *testing.T) {
	list := tierList(map[string]string{ownerSpeed: "low"}, []runner.ConfineRecord{tierRecord("a", ownerDeploy, nil, nil, nil), tierRecord("b", ownerSpeed, nil, nil, nil)}, nil)
	state := tiersTestState(list, tierHistory())
	press := func(key rune) string {
		t.Helper()
		var commands []tuiCmd
		state, commands = onTUIKey(state, key, core.New(nil).DispatchDescriptors())
		return sentTier(t, commands)
	}
	if state.Panels[viewTiers].SelectedID != ownerDeploy {
		t.Fatalf("selected %q", state.Panels[viewTiers].SelectedID)
	}
	if got := press('+'); got != ownerDeploy+" high" {
		t.Fatalf("+ sent %q", got)
	}
	// A list asked for before the reply is still on its way.
	panel := state.Panels[viewTop]
	panel.Generation, panel.InFlight, panel.InFlightGeneration = 5, true, 5
	state.Panels[viewTop] = panel
	state = answerTier(state, ownerDeploy, "medium", "high")
	if got := state.Top.Notice; got != "cc-1a2b3c4d: medium -> high · u to undo" {
		t.Fatalf("notice %q", got)
	}
	stale := list
	state, _ = onTUIFetchResult(state, fetchResult{View: viewTop, Generation: 5, Top: &stale})
	row, _ := inlineSelectedRow(state.Panels[viewTiers], state.Panels[viewTiers].SelectedID)
	if row.ID != ownerDeploy || row.Band != "high" {
		t.Fatalf("after the late list the highlight is on %+v", row)
	}
	if got := press('+'); got != ownerDeploy+" highest" {
		t.Fatalf("the second + sent %q", got)
	}
	state = answerTier(state, ownerDeploy, "high", "highest")
	if got := press('+'); got != "" || state.Top.Notice != "cc-1a2b3c4d is already highest" {
		t.Fatalf("+ at the top sent %q, notice %q", got, state.Top.Notice)
	}
	if got := press('u'); got != ownerDeploy+" high" {
		t.Fatalf("u sent %q", got)
	}
	state = answerTier(state, ownerDeploy, "highest", "high")
	if got := press('m'); got != ownerDeploy+" medium" {
		t.Fatalf("m sent %q", got)
	}
	state = answerTier(state, ownerDeploy, "high", "medium")
	if got := press('-'); got != ownerDeploy+" low" {
		t.Fatalf("- sent %q", got)
	}
	state.PaletteDispatching = false
	state.Top.lastSnapshot.SessionTiers = nil
	for _, key := range "+-mt" {
		if got := press(key); got != "" || !strings.Contains(state.Top.Notice, "unevaluated") || state.PaletteOpen {
			t.Fatalf("%c on unevaluated tiers sent %q, notice %q", key, got, state.Top.Notice)
		}
	}
}

// verifies: AIRA-434 I-C5 — a move pressed while one is on its way sends
// nothing and the footer names the move that is, in the Jobs view too; so does a drop of the mouse. Mutation:
// dispatchTopAction's silent return, for a key or for a drop.
func TestTiersSecondMoveWhileOneIsInFlight(t *testing.T) {
	state := tiersTestState(tierList(nil, []runner.ConfineRecord{tierRecord("a", ownerDeploy, nil, nil, nil)}, nil), nil)
	state, first := onTUIKey(state, '+', nil)
	if sentTier(t, first) == "" {
		t.Fatal("the first + sent nothing")
	}
	for _, view := range []tuiView{viewTop, viewTiers} { // the views that send
		state.Active = view
		keys := "+-mtu"
		if view == viewTop {
			keys = "Kfet"
		}
		for _, key := range keys {
			next, commands := onTUIKey(state, key, core.New(nil).DispatchDescriptors())
			if len(commands) != 0 || next.Top.Notice != "still sending cc-1a2b3c4d -> high; press again" {
				t.Fatalf("%s %c: %d commands, notice %q", view, key, len(commands), next.Top.Notice)
			}
		}
	}
	state.Active, state.Mouse.Drag = viewTiers, tierDrag{Owner: ownerDeploy, Label: "cc-1a2b3c4d", Moving: true, Over: "low"}
	next, commands, _ := onTUIMouse(state, mouseTarget{}, tview.MouseLeftUp)
	if len(commands) != 0 || next.Top.Notice != "still sending cc-1a2b3c4d -> high; press again" || next.Tiers.Sending != state.Tiers.Sending {
		t.Fatalf("a drop: %d commands, notice %q, sending %q", len(commands), next.Top.Notice, next.Tiers.Sending)
	}
}

// verifies: AIRA-434 — `m m m` clears three old marks: a session that leaves the
// view passes the highlight to the one that followed it, and the last one to the
// session before it. Mutation: the highlight to the top of the list.
func TestTiersHighlightGoesToTheFollowingSession(t *testing.T) {
	marks := map[string]string{"old-a": "low", "old-b": "low", "old-c": "low", "keep": "highest"}
	state := tiersTestState(tierList(marks, nil, nil), tierHistory())
	panel := state.Panels[viewTiers]
	panel.SelectedID = "old-a"
	state.Panels[viewTiers] = panel
	var sent []string
	for range 3 {
		owner := state.Panels[viewTiers].SelectedID
		var commands []tuiCmd
		state, commands = onTUIKey(state, 'm', nil)
		sent = append(sent, sentTier(t, commands))
		state = answerTier(state, owner, "low", "medium")
	}
	if got := strings.Join(sent, ","); got != "old-a medium,old-b medium,old-c medium" {
		t.Fatalf("sent %s", got)
	}
	if got := state.Panels[viewTiers].SelectedID; got != "keep" {
		t.Fatalf("highlight on %q", got)
	}
}

// verifies: AIRA-434 — Enter shows the Jobs view with that session's jobs only,
// a badge says so, and Esc shows all again.
func TestTiersEnterLimitsTheJobsView(t *testing.T) {
	name := "deploy"
	list := tierList(nil, []runner.ConfineRecord{tierRecord("a", ownerDeploy, &name, nil, nil), tierRecord("b", ownerSpeed, nil, nil, nil)},
		[]runner.ConfineRecord{tierRecord("c", ownerDeploy, &name, nil, nil), tierRecord("d", ownerSpeed, nil, nil, nil)})
	state := tiersTestState(list, nil)
	panel := state.Panels[viewTiers]
	panel.SelectedID = ownerDeploy
	state.Panels[viewTiers] = panel
	names := func() string {
		var names []string
		for _, row := range state.Panels[viewTop].Model.Rows {
			names = append(names, row.Cells[1])
		}
		return strings.Join(names, ",")
	}
	state, _ = onTUIKey(state, keyEnter, nil)
	if state.Active != viewTop || names() != "a,c" || !strings.Contains(topTableTitle(state.Top), "only deploy") {
		t.Fatalf("Enter: view %s rows %s title %q", state.Active, names(), topTableTitle(state.Top))
	}
	state, _ = onTUIKey(state, keyEscape, nil)
	if names() != "a,b,c,d" || strings.Contains(topTableTitle(state.Top), "only") {
		t.Fatalf("Esc: rows %s title %q", names(), topTableTitle(state.Top))
	}
}

// verifies: AIRA-434 — the history is read on entry, on `r` and 30 s after an
// answer, only while the view is open; one that was not read says so and keeps
// the last one; the list is polled every second in either view.
func TestTiersHistoryAndListSchedule(t *testing.T) {
	state := newTUIStateForViews(8, topOnlyViews, nil)
	kinds := func(commands []tuiCmd) string {
		var out []string
		for _, command := range commands {
			out = append(out, map[tuiCmdKind]string{cmdFetch: "fetch ", cmdScheduleRefresh: "after " + command.Backoff.String() + " "}[command.Kind]+string(command.View))
		}
		slices.Sort(out)
		return strings.Join(out, ",")
	}
	state, commands := onTUIKey(state, '2', nil)
	if got := kinds(commands); state.Active != viewTiers || got != "fetch tiers,fetch top" {
		t.Fatalf("entering: %s", got)
	}
	list := tierList(nil, nil, nil)
	state, commands = onTUIFetchResult(state, fetchResult{View: viewTop, Generation: 1, Top: &list})
	if got := kinds(commands); got != "after 1s top" {
		t.Fatalf("list answer: %s", got)
	}
	state, commands = onTUIFetchResult(state, fetchResult{View: viewTiers, Generation: 1, Sessions: tierHistory(runner.ConfineSession{Owner: "idle", LastEndedMS: time.Now().UnixMilli()})})
	if got := kinds(commands); got != "after 30s tiers" || !strings.Contains(tierScreenText(state.Panels[viewTiers].Model), "idle") {
		t.Fatalf("history answer: %s\n%s", got, tierScreenText(state.Panels[viewTiers].Model))
	}
	state, commands = onTUIRefreshDue(state, viewTiers)
	if got := kinds(commands); got != "fetch tiers" {
		t.Fatalf("due: %s", got)
	}
	state, _ = onTUIFetchResult(state, fetchResult{View: viewTiers, Generation: 2, Sessions: &runner.ConfineSessionsResult{Verdict: "unevaluated", Reason: "timed out"}})
	if footer := tiersFooter(state); !strings.Contains(footer, "run history not read: timed out") || !strings.Contains(tierScreenText(state.Panels[viewTiers].Model), "idle") {
		t.Fatalf("unread history: %q", footer)
	}
	state, _ = onTUIKey(state, ' ', nil)
	delete(state.PendingRefresh, viewTiers)
	if _, commands = onTUIRefreshDue(state, viewTiers); kinds(commands) != "after 30s tiers" {
		t.Fatalf("due while paused: %s", kinds(commands))
	}
	state, _ = onTUIKey(state, '1', nil)
	if _, commands = onTUIRefreshDue(state, viewTiers); len(commands) != 0 {
		t.Fatalf("due after leaving the view: %s", kinds(commands))
	}
}

// verifies: AIRA-434 — the key table is what the keys do: in each view, a
// printable key that is not in the view's table leaves the state as it was, and
// every hint of the key bar names a key of the table. Mutation: a key handled
// outside the table.
func TestTopKeysOutsideTheTableDoNothing(t *testing.T) {
	name := "deploy"
	for _, view := range topOnlyViews {
		state := tiersTestState(tierList(nil, []runner.ConfineRecord{tierRecord("a", ownerDeploy, &name, nil, nil)}, nil), tierHistory())
		state = rebuildTopFromSnapshot(state, *state.Top.lastSnapshot)
		state.Active = view
		table := map[rune]bool{}
		for _, key := range topKeys(state) {
			if table[key.Key] {
				t.Errorf("%s: %q is in the table twice", view, key.Key)
			}
			table[key.Key] = true
		}
		for key := rune(0x20); key < 0x7f; key++ {
			next, commands := onTUIKey(state, key, core.New(nil).DispatchDescriptors())
			if !table[key] && (len(commands) != 0 || !reflect.DeepEqual(next, cloneTUIState(state))) {
				t.Errorf("%s: %q is not in the table and changed the state", view, key)
			}
		}
	}
}

// verifies: AIRA-434 — the key bar loses its least needed keys first and never
// one that is not marked for it.
func TestTopKeyBarDropsByNeed(t *testing.T) {
	keys := []topKey{{Key: 'a', Hint: "a one"}, {Key: 'b', Hint: "b two", Drop: 1}, {Key: 'c', Hint: "c three", Drop: 2}, {Key: 'd'}, {Key: 'e', Hint: "e five", Legend: true}}
	for width, want := range map[int]string{40: "a one  b two  c three", 24: "a one  b two", 10: "a one", 2: "a one"} {
		line, hints := topKeyBar(keys, false, "  ", 4, width)
		if line != want {
			t.Errorf("width %d: %q, want %q", width, line, want)
		}
		for _, hint := range hints {
			if at := hint.Column - 4; !strings.HasPrefix(line[at:at+hint.Width], string(hint.Key)+" ") {
				t.Errorf("width %d: the hint of %q is at %q", width, hint.Key, line[at:])
			}
		}
	}
}

// tiersDispatcher is a daemon with a tier table: it answers the list and the run
// history from what the test set, and applies tier changes to its own marks.
type tiersDispatcher struct {
	mu      sync.Mutex
	list    runner.ConfineListResult
	history runner.ConfineSessionsResult
	marks   map[string]string
	sent    []string
	refuse  string
	trends  func(window string) runner.ConfineTrendsResult
	asked   []string      // the windows of the history asked for
	hold    chan struct{} // when set, a tier change waits for it
}

func (d *tiersDispatcher) set(change func(*tiersDispatcher)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	change(d)
}

func (d *tiersDispatcher) sentTiers() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return strings.Join(d.sent, ",")
}

func (d *tiersDispatcher) Dispatch(_ context.Context, _ daemon.WorktreeScope, request core.Request) core.Response {
	reply := func(value any) core.Response {
		raw, _ := json.Marshal(value)
		return core.Response{OK: true, Code: "OK", RawData: raw}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	switch request.Verb {
	case "confine-list":
		list := tierList(d.marks, d.list.Scopes, d.list.Queued, d.list.QueuedByOwner...)
		if d.list.SliceReserve != nil {
			list.SliceReserve = d.list.SliceReserve
		}
		return reply(list)
	case "confine-sessions":
		return reply(d.history)
	case "confine-trends":
		window := request.Args["since"].(string)
		d.asked = append(d.asked, window)
		if d.trends == nil {
			return core.Response{Code: "E_UNKNOWN_VERB", Error: "no history"}
		}
		return reply(d.trends(window))
	case topTierVerb:
		session, tier := request.Args["session"].(string), request.Args["tier"].(string)
		d.sent = append(d.sent, session+" "+tier)
		if hold := d.hold; hold != nil {
			d.mu.Unlock()
			<-hold
			d.mu.Lock()
		}
		if d.refuse != "" {
			return core.Response{Code: d.refuse, Error: d.refuse + ": refused", Exit: 2}
		}
		previous := d.marks[session]
		if previous == "" {
			previous = "medium"
		}
		d.marks[session] = tier
		if tier == "medium" {
			delete(d.marks, session)
		}
		return reply(runner.ConfineSessionTierResult{Session: session, Tier: tier, Previous: previous})
	}
	return core.Response{Code: "E_UNKNOWN_VERB", Error: "unexpected " + request.Verb}
}

func (d *tiersDispatcher) DispatchPalette(ctx context.Context, scope daemon.WorktreeScope, request core.Request) paletteDispatchAttempt {
	return paletteDispatchAttempt{Response: d.Dispatch(ctx, scope, request), Send: paletteSendMayHaveBeenSent}
}

// newTiersDispatcher is synthetic: two marked sessions, one of them old, two
// working ones and one that is idle.
func newTiersDispatcher() *tiersDispatcher {
	aira, clops, deploy, speed := "aira", "clops", "deploy-main", "speed-sweep"
	id, other := repoAira, repoClops
	now := time.Now().UnixMilli()
	past := func(owner, name string, ago time.Duration, repo, repoName string) runner.ConfineSession {
		ended := now - ago.Milliseconds()
		return runner.ConfineSession{Owner: owner, SessionName: name, LastEndedMS: ended, Repos: []runner.ConfineSessionRepo{{Repo: repo, RepoName: repoName, LastEndedMS: ended}}}
	}
	return &tiersDispatcher{
		marks: map[string]string{ownerSpeed: "high", ownerOld: "high"},
		list: runner.ConfineListResult{
			Scopes:        []runner.ConfineRecord{tierRecord("build", ownerDeploy, &deploy, &id, &aira), tierRecord("sweep", ownerSpeed, &speed, &other, &clops)},
			Queued:        []runner.ConfineRecord{tierRecord("test", ownerDeploy, &deploy, &id, &aira)},
			QueuedByOwner: []runner.ConfineOwnerQueue{{Owner: ownerDeploy, Repo: repoAira, Queued: 12}},
		},
		history: runner.ConfineSessionsResult{Verdict: "pass", Sessions: []runner.ConfineSession{
			past(ownerIdle, "field-notes", 3*time.Hour+10*time.Second, repoClops, "clops"), past(ownerOld, "", 6*24*time.Hour+time.Minute, repoFork, ""),
		}},
	}
}

func startTiers(t *testing.T, dispatcher *tiersDispatcher, width, height int) (*tuiRuntime, tcell.SimulationScreen, *keyTracker) {
	t.Helper()
	t.Setenv("AIRA_CONFINE_OWNER", "operator")
	runtime, screen, keys := startSwapTop(t, dispatcher, width, height, "2:Tiers")
	keys.press(t, runeKey('2'))
	waitForSimulationText(t, runtime, screen, "6d ago") // both the list and the history are in
	return runtime, screen, keys
}

func waitSent(t *testing.T, runtime *tuiRuntime, dispatcher *tiersDispatcher, want string) {
	t.Helper()
	eventuallyOnUI(t, runtime, testdeadline.Wait(10*time.Second), func() bool {
		return dispatcher.sentTiers() == want && !runtime.state.PaletteDispatching
	}, "sent never became %q", want)
}

func selectedSession(t *testing.T, runtime *tuiRuntime) (owner, band string) {
	t.Helper()
	out := onUI(t, runtime, func() [2]string {
		panel, table := runtime.state.Panels[viewTiers], runtime.tables[viewTiers]
		row, _ := table.GetSelection()
		if row < 1 || row > len(panel.Model.Rows) || panel.Model.Rows[row-1].ID != panel.SelectedID {
			return [2]string{"highlight on row " + strconv.Itoa(row) + ", not on " + panel.SelectedID, ""}
		}
		return [2]string{panel.SelectedID, panel.Model.Rows[row-1].Band}
	})
	return out[0], out[1]
}

// verifies: AIRA-434 — on a real `aira top` runtime: the screen, the arrow keys
// never resting on a band header, `+ +` moving one session twice with the
// highlight on it, the inspector with the full owner, the filter, and a refusal at
// the cap with its remedy. Mutations: header cells selectable; the highlight left
// on its row number.
func TestTiersViewOnScreen(t *testing.T) {
	dispatcher := newTiersDispatcher()
	runtime, screen, keys := startTiers(t, dispatcher, 120, 24)
	text := simulationTextOnUI(t, runtime, screen)
	t.Logf("the Tiers view:\n%s", text)
	for _, want := range []string{"2:Tiers", "SESSION", "HARNESS", "REPOSITORY", "LAST JOB", "-- HIGHEST (0) ---", "-- HIGH (2) ---",
		"-- MEDIUM (default; 2 with a job in 24h, 1 with work now; board-only sessions not shown) --", "deploy-main", "+ up", "u undo", "Enter jobs", "/ filter", "6d ago", "repo cccccccc"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the screen lacks %q:\n%s", want, text)
		}
	}
	want := []string{ownerSpeed, ownerOld, ownerDeploy, ownerIdle}
	seen := []string{}
	for range want {
		owner, _ := selectedSession(t, runtime)
		seen = append(seen, owner)
		keys.press(t, specialKey(tcell.KeyDown))
	}
	if !slices.Equal(seen, want) {
		t.Fatalf("Down visits %v, want %v", seen, want)
	}
	for _, key := range []tcell.Key{tcell.KeyDown, tcell.KeyEnd, tcell.KeyPgDn} {
		keys.press(t, specialKey(key))
		if owner, _ := selectedSession(t, runtime); owner != ownerIdle {
			t.Fatalf("past the last session: %s", owner)
		}
	}
	for _, key := range []tcell.Key{tcell.KeyHome, tcell.KeyUp, tcell.KeyPgUp} {
		keys.press(t, specialKey(key))
		if owner, _ := selectedSession(t, runtime); owner != ownerSpeed {
			t.Fatalf("before the first session: %s", owner)
		}
	}
	keys.press(t, specialKey(tcell.KeyDown), specialKey(tcell.KeyDown), runeKey('+'))
	waitSent(t, runtime, dispatcher, ownerDeploy+" high")
	keys.press(t, runeKey('+'))
	waitSent(t, runtime, dispatcher, ownerDeploy+" high,"+ownerDeploy+" highest")
	if owner, band := selectedSession(t, runtime); owner != ownerDeploy || band != "highest" {
		t.Fatalf("after + +: %s in %q", owner, band)
	}
	waitForSimulationText(t, runtime, screen, "deploy-main: high -> highest · u to undo")
	keys.press(t, runeKey('i'))
	waitForSimulationText(t, runtime, screen, "owner: "+ownerDeploy)
	keys.press(t, runeKey('i'), runeKey('/'))
	keys.typeText("clops")
	keys.press(t, specialKey(tcell.KeyEnter))
	if text := simulationTextOnUI(t, runtime, screen); strings.Contains(text, "repo cccccccc") || !strings.Contains(text, "field-notes") || !strings.Contains(text, `filter "clops": 2 of 4 shown`) {
		t.Fatalf("filtered:\n%s", text)
	}
	dispatcher.set(func(d *tiersDispatcher) { d.refuse = "E_CONFINE_SESSION_TIERS_FULL" })
	keys.press(t, runeKey('-'))
	waitForSimulationText(t, runtime, screen, "m on a dimmed row")
}

// verifies: AIRA-434 — a band's line covers its row at any scroll offset and
// only its row: in a terminal too short for the table, what is drawn at each
// screen line is the model row the table has there.
func TestTiersBandLinesFollowTheScroll(t *testing.T) {
	dispatcher := newTiersDispatcher()
	runtime, screen, keys := startTiers(t, dispatcher, 120, 11)
	for range 3 {
		keys.press(t, specialKey(tcell.KeyDown))
	}
	onUIDraw(t, runtime, func() struct{} { return struct{}{} })
	problem := onUI(t, runtime, func() string {
		table, rows := runtime.tables[viewTiers], runtime.state.Panels[viewTiers].Model.Rows
		x, y, _, height := table.GetInnerRect()
		offset, _ := table.GetOffset()
		if offset == 0 {
			return "the table did not scroll"
		}
		cells, width, _ := screen.GetContents()
		for line := 1; line < height && offset+line <= len(rows); line++ {
			row := rows[offset+line-1]
			var drawn strings.Builder
			for _, cell := range cells[(y+line)*width+x : (y+line)*width+x+40] {
				drawn.WriteString(string(cell.Runes))
			}
			want := row.Cells[0]
			if row.Style == rowStyleBand {
				want = want[:min(len(want), 40)]
			}
			if !strings.HasPrefix(drawn.String(), want) {
				return fmt.Sprintf("line %d draws %q, want %q", line, drawn.String(), want)
			}
		}
		return ""
	})
	if problem != "" {
		t.Fatal(problem)
	}
}

// verifies: AIRA-434 — `aira tui`'s Top tab has no Tiers view beside it.
func TestTiersIsAnAiraTopView(t *testing.T) {
	if slices.Contains(allViews, viewTiers) || !slices.Equal(topOnlyViews, []tuiView{viewTop, viewTiers, viewAlloc, viewStats}) {
		t.Fatalf("views %v and %v", allViews, topOnlyViews)
	}
}

// verifies: AIRA-434 — a refresh while the filter line is open leaves the
// keyboard with it, in both views. Mutation: SwitchToPage on every render, which
// gives the table the focus back.
func TestFilterLineKeepsTheKeyboardOverARefresh(t *testing.T) {
	runtime, _, keys := startTiers(t, newTiersDispatcher(), 120, 40)
	for _, view := range []rune{'2', '1'} {
		keys.press(t, runeKey(view), runeKey('/'))
		keys.typeText("de")
		keys.barrier(t)
		onUIDraw(t, runtime, func() struct{} { runtime.render(); return struct{}{} })
		keys.typeText("ploy")
		keys.barrier(t)
		if got := onUI(t, runtime, runtime.topFilterInput.GetText); got != "deploy" {
			t.Fatalf("view %c: the filter line holds %q, want deploy", view, got)
		}
		keys.press(t, specialKey(tcell.KeyEnter))
	}
}
