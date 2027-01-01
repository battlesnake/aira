package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"aira/internal/core"
	"aira/internal/runner"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// The Tiers view of `aira top` (AIRA-434): every session with an owner-set tier,
// and in the medium band every session with a job now or in the last 24 hours,
// each movable between tiers. The rows come from the list reply every second and
// from the run history (`confine-sessions`) every 30 seconds.

const (
	tiersHistoryInterval = 30 * time.Second
	tiersWindow          = 24 * time.Hour
	tiersNameRunes       = 28
	tiersOwnerRunes      = 40
)

// tiersState is what the Tiers view keeps beside the list `aira top` polls.
type tiersState struct {
	// History is the last run history read, nil before the first.
	History *runner.ConfineSessionsResult
	// Recent is each session last seen with a job on this screen, so one whose
	// job has just ended stays listed until the history has it.
	Recent     map[string]tierSession
	FilterText string
	// Sending is the move on its way ("deploy-main -> high"), "" when none is.
	Sending string
	Undo    tierUndo
	// MarksAfter: a list asked for in this generation or earlier may predate the
	// last move, so its marks are not used.
	MarksAfter int
}

type tierUndo struct{ Owner, Tier string }

// tierSession is one row of the Tiers view.
type tierSession struct {
	Owner, Name     string
	StoredName      bool   // Name is a recorded one: tmux does not name the session now
	Tier            string // "" while the daemon's tiers are unevaluated
	Repos           []runner.ConfineSessionRepo
	Running, Queued int
	LastMS          int64 // the end of its latest job; 0 is not known
}

// label is the name a message uses.
func (s tierSession) label() string {
	return topBounded(cmp.Or(s.Name, topSessionOwnerDisplay(s.Owner)), tiersNameRunes)
}

func (s tierSession) working() bool { return s.Running+s.Queued > 0 }

// topBounded is untrusted text cut to limit runes, then made printable.
func topBounded(text string, limit int) string {
	if runes := []rune(text); len(runes) > limit {
		text = string(runes[:limit-1]) + "…"
	}
	return topPrintable(text)
}

// sessionHarnessName is the harness a generated session owner names, "-" for a
// hand-set name, a worktree id or an inferred directory owner.
func sessionHarnessName(owner string) string {
	if _, generated := runner.ShortConfineSessionOwner(owner); generated {
		for _, harness := range runner.SessionHarnesses() {
			if strings.HasPrefix(owner, harness.Prefix) {
				return harness.Name
			}
		}
	}
	return "-"
}

// tierSessions merges the live list, the sessions seen working on this screen
// and the run history into one entry per session that belongs on the view, sorted
// as shown inside a band: running, then queued, then the most recent job.
func tierSessions(list runner.ConfineListResult, recent map[string]tierSession, history *runner.ConfineSessionsResult, nowMS int64) []tierSession {
	byOwner := map[string]*tierSession{}
	session := func(owner string) *tierSession {
		entry := byOwner[owner]
		if entry == nil {
			entry = &tierSession{Owner: owner}
			byOwner[owner] = entry
		}
		return entry
	}
	addRepo := func(entry *tierSession, repo, name string) {
		for i := range entry.Repos {
			if entry.Repos[i].Repo == repo {
				entry.Repos[i].RepoName = cmp.Or(entry.Repos[i].RepoName, name)
				return
			}
		}
		entry.Repos = append(entry.Repos, runner.ConfineSessionRepo{Repo: repo, RepoName: name})
	}
	live := func(record runner.ConfineRecord) *tierSession {
		owner := topRowSessionOwner(record.ScopeID)
		if owner == "" {
			return nil
		}
		entry := session(owner)
		if entry.Name == "" && record.Pane != nil {
			entry.Name = *record.Pane
		}
		if record.Repo != nil && record.RepoName != nil {
			addRepo(entry, *record.Repo, *record.RepoName)
		}
		return entry
	}
	for _, record := range list.Scopes {
		if entry := live(record); entry != nil && !record.Worker {
			entry.Running++
		}
	}
	for _, record := range list.Queued {
		live(record)
	}
	for _, queued := range list.QueuedByOwner {
		if queued.Owner == "" || queued.Owner == runner.ConfineUnknownOwner {
			continue
		}
		entry := session(queued.Owner)
		entry.Queued += queued.Queued
		if queued.Repo != "" {
			addRepo(entry, queued.Repo, "")
		}
	}
	for _, entry := range byOwner {
		if entry.working() {
			entry.LastMS = nowMS
		}
	}
	past := func(owner, name string, repos []runner.ConfineSessionRepo, lastMS int64) {
		entry := session(owner)
		if entry.Name == "" && name != "" {
			entry.Name, entry.StoredName = name, true
		}
		if !entry.working() {
			entry.LastMS, entry.Repos = max(entry.LastMS, lastMS), repos
		}
	}
	for owner, seen := range recent {
		past(owner, seen.Name, seen.Repos, seen.LastMS)
	}
	if history != nil {
		for _, seen := range history.Sessions {
			past(seen.Owner, seen.SessionName, seen.Repos, seen.LastEndedMS)
		}
	}
	marks := topSessionTierMarks(list.SessionTiers)
	for owner := range marks {
		session(owner)
	}
	// The name a repository has now, which only a session with a job reports, goes
	// before a stored one, and a later stored one before an earlier.
	entries := slices.SortedFunc(maps.Values(byOwner), func(a, b *tierSession) int {
		return cmp.Or(cmp.Compare(b.LastMS, a.LastMS), cmp.Compare(a.Owner, b.Owner))
	})
	names := map[string]string{}
	for _, entry := range entries {
		for _, repo := range entry.Repos {
			names[repo.Repo] = cmp.Or(names[repo.Repo], repo.RepoName)
		}
	}
	var sessions []tierSession
	for _, entry := range entries {
		marked := marks[entry.Owner] != ""
		if !marked && !entry.working() && entry.LastMS < nowMS-tiersWindow.Milliseconds() {
			continue
		}
		if marks != nil {
			entry.Tier = cmp.Or(marks[entry.Owner], runner.SessionTierMedium.String())
		}
		entry.Repos = slices.Clone(entry.Repos)
		for i, repo := range entry.Repos {
			entry.Repos[i].RepoName = names[repo.Repo]
		}
		sessions = append(sessions, *entry)
	}
	state := func(s tierSession) int {
		switch {
		case s.Running > 0:
			return 0
		case s.Queued > 0:
			return 1
		}
		return 2
	}
	slices.SortFunc(sessions, func(a, b tierSession) int {
		byLast := 0
		if !a.working() && !b.working() {
			byLast = cmp.Compare(b.LastMS, a.LastMS)
		}
		return cmp.Or(cmp.Compare(state(a), state(b)), byLast, cmp.Compare(a.label(), b.label()), cmp.Compare(a.Owner, b.Owner))
	})
	return sessions
}

// repoLabels names each repository of sessions: its name, with the short hash
// added where two repositories share one, and the hash alone while no name is
// known.
func repoLabels(sessions []tierSession) map[string]string {
	hashes := map[string]map[string]bool{}
	for _, session := range sessions {
		for _, repo := range session.Repos {
			if hashes[repo.RepoName] == nil {
				hashes[repo.RepoName] = map[string]bool{}
			}
			hashes[repo.RepoName][repo.Repo] = true
		}
	}
	labels := map[string]string{}
	for name, repos := range hashes {
		for repo := range repos {
			short := repo[:min(len(repo), 8)]
			switch {
			case repo == runner.RepoIdentityNone: // also stored when git did not answer
				labels[repo] = "(none known)"
			case name == "":
				labels[repo] = "repo " + short
			case len(repos) > 1:
				labels[repo] = topBounded(name, 15) + " " + short
			default:
				labels[repo] = topBounded(name, 24)
			}
		}
	}
	return labels
}

func (s tierSession) repoCell(labels map[string]string) string {
	if len(s.Repos) == 0 {
		return "-"
	}
	cell := labels[s.Repos[0].Repo]
	if more := len(s.Repos) - 1; more > 0 {
		cell += " +" + strconv.Itoa(more)
	}
	return cell
}

func (s tierSession) lastJobCell(nowMS int64, historyRead bool) string {
	switch {
	case s.working():
		return "now"
	case s.LastMS > 0:
		return formatConfineAgeShort(max(nowMS-s.LastMS, 0)/1000) + " ago"
	case historyRead:
		return "not on record"
	}
	return "-"
}

func (s tierSession) matches(needle string, labels map[string]string) bool {
	fields := []string{s.Name, topSessionOwnerDisplay(s.Owner), sessionHarnessName(s.Owner)}
	for _, repo := range s.Repos {
		fields = append(fields, labels[repo.Repo])
	}
	return strings.HasPrefix(strings.ToLower(s.Owner), needle) ||
		slices.ContainsFunc(fields, func(field string) bool { return strings.Contains(strings.ToLower(field), needle) })
}

// tiersViewModel is the view's table: a header row and the sessions of each
// band, highest first.
func tiersViewModel(list runner.ConfineListResult, sessions []tierSession, tiers tiersState, nowMS int64) panelModel {
	model := panelModel{Headers: []string{"SESSION", "HARNESS", "REPOSITORY", "RUN", "QUEUED", "LAST JOB", "OWNER"}}
	labels := repoLabels(sessions)
	needle := strings.ToLower(tiers.FilterText)
	historyRead := tiers.History != nil
	bands := runner.SessionTierNames()
	if list.SessionTiers == nil {
		bands = []string{""}
	}
	for _, band := range bands {
		header := len(model.Rows)
		model.Rows = append(model.Rows, tableRow{Band: band, Style: rowStyleBand})
		total, working := 0, 0
		for _, session := range sessions {
			if session.Tier != band {
				continue
			}
			total++
			model.Total++
			if session.working() {
				working++
			}
			if needle != "" && !session.matches(needle, labels) {
				continue
			}
			model.Shown++
			row := tableRow{ID: session.Owner, SessionOwner: session.Owner, Band: band, Label: session.label(),
				InspectorText: session.inspect(labels, nowMS, historyRead),
				Cells: []string{
					tview.Escape(topBounded(cmp.Or(session.Name, "-"), tiersNameRunes)), sessionHarnessName(session.Owner), tview.Escape(session.repoCell(labels)),
					strconv.Itoa(session.Running), strconv.Itoa(session.Queued), session.lastJobCell(nowMS, historyRead),
					tview.Escape(topBounded(topSessionOwnerDisplay(session.Owner), tiersOwnerRunes)),
				}}
			if !session.working() && session.LastMS < nowMS-tiersWindow.Milliseconds() {
				row.Style = rowStyleDim
			}
			if session.working() && session.StoredName {
				row.Styles = []string{cellDim}
			}
			model.Rows = append(model.Rows, row)
		}
		model.Rows[header].Cells = []string{bandTitle(band, total, working, historyRead)}
	}
	return model
}

func bandTitle(band string, total, working int, historyRead bool) string {
	switch {
	case band == "":
		return fmt.Sprintf("-- TIERS UNEVALUATED (%d sessions; an old daemon, ci-shim, or stored marks that did not load: see the daemon journal) --", total)
	case band != runner.SessionTierMedium.String():
		return fmt.Sprintf("-- %s (%d) --", strings.ToUpper(band), total)
	case !historyRead:
		return fmt.Sprintf("-- MEDIUM (default; %d with work now; run history not read) --", working)
	}
	return fmt.Sprintf("-- MEDIUM (default; %d with a job in 24h, %d with work now; board-only sessions not shown) --", total, working)
}

// inspect is the inspector's text: what the row shortens, in full.
func (s tierSession) inspect(labels map[string]string, nowMS int64, historyRead bool) string {
	last := s.lastJobCell(nowMS, historyRead)
	if !s.working() && s.LastMS > 0 {
		last += " (" + time.UnixMilli(s.LastMS).Format("2006-01-02 15:04") + ")"
	}
	name := topPrintable(cmp.Or(s.Name, "- (no window name known)"))
	if s.StoredName {
		name += " (last recorded name)"
	}
	repos := make([]string, 0, len(s.Repos))
	for _, repo := range s.Repos {
		repos = append(repos, labels[repo.Repo]+" ["+repo.Repo+"]")
	}
	return strings.Join([]string{
		"session: " + name + "  harness: " + sessionHarnessName(s.Owner),
		"owner: " + topPrintable(s.Owner),
		"tier: " + cmp.Or(s.Tier, "unevaluated"),
		fmt.Sprintf("jobs: %d running, %d queued  last job: %s", s.Running, s.Queued, last),
		"repositories: " + cmp.Or(strings.Join(repos, ", "), "-"),
	}, "\n")
}

// topSnapshot is the list the views show: the paused one while paused.
func topSnapshot(state tuiState) *runner.ConfineListResult {
	if state.Top.Paused && state.Top.PausedSnapshot != nil {
		return state.Top.PausedSnapshot
	}
	return state.Top.lastSnapshot
}

// showJobsOf opens the Jobs view limited to some of the jobs.
func showJobsOf(state tuiState, limit topLimit) (tuiState, []tuiCmd) {
	state.Top.Only = limit
	state, first := refreshOrRebuildTop(state)
	state, commands := onTUIActivate(state, viewTop)
	return state, append(first, commands...)
}

// rebuildTiers rebuilds the Tiers view when it is the active one.
func rebuildTiers(state tuiState) tuiState {
	list := topSnapshot(state)
	if state.Active != viewTiers || list == nil {
		return state
	}
	nowMS := time.Now().UnixMilli()
	sessions := tierSessions(*list, state.Tiers.Recent, state.Tiers.History, nowMS)
	recent := map[string]tierSession{}
	for owner, seen := range state.Tiers.Recent {
		if seen.LastMS >= nowMS-tiersWindow.Milliseconds() {
			recent[owner] = seen
		}
	}
	for _, session := range sessions {
		if session.working() {
			recent[session.Owner] = session
		}
	}
	state.Tiers.Recent = recent
	panel := state.Panels[viewTiers]
	before := panel.Model.Rows
	panel.Model = tiersViewModel(*list, sessions, state.Tiers, nowMS)
	panel.SelectedID = followTierSelection(before, panel.Model.Rows, panel.SelectedID)
	state.Panels[viewTiers] = panel
	if drag := state.Mouse.Drag; drag.Owner != "" && rowIndexOf(panel.Model.Rows, drag.Owner) < 0 {
		state = dropDrag(state, "it is no longer listed")
	}
	return dropSilentDrag(state)
}

// followTierSelection keeps the highlight on its session. If that one is no
// longer listed it goes to the session that followed it, else to the one before.
func followTierSelection(before, now []tableRow, selected string) string {
	listed := func(row tableRow) bool { return row.ID != "" && rowIndexOf(now, row.ID) >= 0 }
	at := max(rowIndexOf(before, selected), 0)
	if at < len(before) {
		if next := slices.IndexFunc(before[at:], listed); next >= 0 {
			return before[at+next].ID
		}
		for _, row := range slices.Backward(before[:at]) {
			if listed(row) {
				return row.ID
			}
		}
	}
	for _, row := range now {
		if row.ID != "" {
			return row.ID
		}
	}
	return ""
}

// onTiersHighlight is the operator's own move of the highlight in the Tiers or the
// Alloc view. A band's header is no session and keeps it.
func onTiersHighlight(state tuiState, tableRow int) tuiState {
	state = cloneTUIState(state)
	panel := state.Panels[state.Active]
	if tableRow >= 1 && tableRow <= len(panel.Model.Rows) && panel.Model.Rows[tableRow-1].ID != "" {
		panel.SelectedID, state.Top.Notice = panel.Model.Rows[tableRow-1].ID, ""
	}
	state.Panels[state.Active] = panel
	return state
}

func tierKeys() []topKey {
	step := func(by int) func(tuiState, []core.DispatchDescriptor) (tuiState, []tuiCmd) {
		return onSelectedSession(func(state tuiState, row tableRow) (tuiState, []tuiCmd) {
			tier, _ := runner.ParseSessionTier(row.Band)
			return moveSession(state, row.ID, tier.Step(by).String())
		})
	}
	return []topKey{
		{Key: '+', Hint: "+ up", Sends: true, Do: step(-1)},
		{Key: '-', Hint: "- down", Sends: true, Do: step(+1)},
		{Key: 'm', Hint: "m medium", Sends: true, Do: onSelectedSession(func(state tuiState, row tableRow) (tuiState, []tuiCmd) {
			return moveSession(state, row.ID, runner.SessionTierMedium.String())
		})},
		{Key: 't', Hint: "t pick", Sends: true, Do: func(state tuiState, descriptors []core.DispatchDescriptor) (tuiState, []tuiCmd) {
			if topMarksUnevaluated(state) {
				return refuseUnevaluatedTiers(state), nil
			}
			return inlineTopKey('t')(state, descriptors)
		}},
		{Key: 'u', Hint: "u undo", Sends: true, Do: func(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
			if state.Tiers.Undo.Owner == "" {
				state.Top.Notice = "nothing to undo: no session was moved on this screen"
				return state, nil
			}
			return sendTier(state, state.Tiers.Undo.Owner, state.Tiers.Undo.Tier)
		}},
		{Key: keyEscape, Do: escapeKey(func(state tuiState) (tuiState, []tuiCmd) { return dropDrag(state, "Esc was pressed"), nil })},
		{Key: keyEnter, Hint: "Enter jobs", Drop: 1, Do: onSelectedSession(func(state tuiState, row tableRow) (tuiState, []tuiCmd) {
			return showJobsOf(state, topLimit{Label: row.Label, Owner: row.ID, ByOwner: true})
		})},
	}
}

func onSelectedSession(do func(tuiState, tableRow) (tuiState, []tuiCmd)) func(tuiState, []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	return func(state tuiState, _ []core.DispatchDescriptor) (tuiState, []tuiCmd) {
		panel := state.Panels[viewTiers]
		row, ok := inlineSelectedRow(panel, panel.SelectedID)
		if panel.SelectedID == "" || !ok {
			state.Top.Notice = "no session is selected"
			return state, nil
		}
		return do(state, row)
	}
}

func topMarksUnevaluated(state tuiState) bool {
	list := topSnapshot(state)
	return list == nil || list.SessionTiers == nil
}

func refuseUnevaluatedTiers(state tuiState) tuiState {
	state.Top.Notice = "not sent: the daemon's session tiers are unevaluated"
	return state
}

// moveSession sends a session to a tier, or says why there is nothing to send.
// Every way of moving a session ends here: the keys and the mouse.
func moveSession(state tuiState, owner, tier string) (tuiState, []tuiCmd) {
	if state.PaletteDispatching {
		return refuseWhileSending(state), nil
	}
	if topMarksUnevaluated(state) {
		return refuseUnevaluatedTiers(state), nil
	}
	if row, ok := inlineSelectedRow(state.Panels[viewTiers], owner); ok && row.Band == tier {
		state.Top.Notice = row.Label + " is already " + tier
		return state, nil
	}
	return sendTier(state, owner, tier)
}

func sendTier(state tuiState, owner, tier string) (tuiState, []tuiCmd) {
	state, commands := dispatchTopAction(state, topTierVerb, map[string]any{
		"session": owner, "tier": tier, "owner": topConfineCaller(state),
	})
	state.Tiers.Sending = sessionLabel(state, owner) + " -> " + tier
	return state, commands
}

func sessionLabel(state tuiState, owner string) string {
	if row, ok := inlineSelectedRow(state.Panels[viewTiers], owner); ok {
		return row.Label
	}
	return tierSession{Owner: owner, Name: state.Tiers.Recent[owner].Name}.label()
}

// onTierSet puts an accepted tier change into the lists on screen at once, so the
// next key steps from the new tier, and remembers how to undo it.
func onTierSet(state tuiState, reply json.RawMessage) tuiState {
	var set runner.ConfineSessionTierResult
	if err := json.Unmarshal(reply, &set); err != nil || set.Session == "" || set.Tier == "" {
		return state
	}
	state = cloneTUIState(state)
	marked := func(list *runner.ConfineListResult) *runner.ConfineListResult {
		if list == nil || list.SessionTiers == nil {
			return list
		}
		marks := slices.DeleteFunc(slices.Clone(*list.SessionTiers), func(mark runner.ConfineSessionTier) bool { return mark.Owner == set.Session })
		if set.Tier != runner.SessionTierMedium.String() {
			marks = append(marks, runner.ConfineSessionTier{Owner: set.Session, Tier: set.Tier})
		}
		changed := *list
		changed.SessionTiers = &marks
		return &changed
	}
	label := sessionLabel(state, set.Session)
	state.Top.lastSnapshot, state.Top.PausedSnapshot = marked(state.Top.lastSnapshot), marked(state.Top.PausedSnapshot)
	if panel := state.Panels[viewTop]; panel.InFlight {
		state.Tiers.MarksAfter = panel.InFlightGeneration
	}
	state.Top.Notice = fmt.Sprintf("%s: %s -> %s", label, set.Previous, set.Tier)
	state.Tiers.Undo = tierUndo{Owner: set.Session, Tier: set.Previous}
	if state.Active == viewTiers {
		state.Top.Notice += " · u to undo"
	}
	return rebuildTiers(state)
}

// namesUnread is why tmux gave no window name for some listed job, "" when it did
// for all.
func namesUnread(state tuiState) string {
	list := topSnapshot(state)
	if list == nil {
		return ""
	}
	for _, record := range slices.Concat(list.Scopes, list.Queued) {
		if record.PaneError != "" {
			return record.PaneError
		}
	}
	return ""
}

// historyWanted reports whether the active view needs the run history: the Tiers
// view for its rows, any top view for the names tmux did not give.
func historyWanted(state tuiState) bool {
	return state.Active == viewTiers || isTopView(state.Active) && namesUnread(state) != ""
}

func onTiersHistory(state tuiState, panel panelState, result fetchResult, dirty bool) (tuiState, []tuiCmd) {
	panel.Status, panel.ErrorCode = panelReady, ""
	switch {
	case result.Code != "" || result.Sessions == nil:
		panel.Status, panel.ErrorCode = panelError, fetchErrorCode(result.Code)
	case result.Sessions.Verdict == "unevaluated":
		panel.Status, panel.ErrorCode = panelError, result.Sessions.Reason
	default:
		state.Tiers.History = result.Sessions
		state.Top.StoredNames = map[string]string{}
		for _, session := range result.Sessions.Sessions {
			state.Top.StoredNames[session.Owner] = session.SessionName
		}
		if list := topSnapshot(state); list != nil {
			state = rebuildTopFromSnapshot(state, *list)
		}
	}
	state.Panels[viewTiers] = panel
	state = rebuildShown(state)
	if dirty {
		return requestPanelRefresh(state, viewTiers)
	}
	return scheduleTiersHistory(state)
}

func scheduleTiersHistory(state tuiState) (tuiState, []tuiCmd) {
	if !historyWanted(state) || state.PendingRefresh[viewTiers] {
		return state, nil
	}
	state.PendingRefresh[viewTiers] = true
	return state, []tuiCmd{{Kind: cmdScheduleRefresh, View: viewTiers, Backoff: tiersHistoryInterval}}
}

// tiersFooter is the line under the table: the answer to the last key, then what
// could not be read.
func tiersFooter(state tuiState) string {
	var parts []string
	if drag := state.Mouse.Drag; drag.Moving && drag.Over != "" {
		parts = append(parts, "move "+drag.Label+" -> "+drag.Over+": release to set it, Esc to cancel")
	} else if drag.Moving {
		parts = append(parts, "move "+drag.Label+": no tier here, a release moves nothing")
	} else if state.Top.Notice != "" {
		parts = append(parts, state.Top.Notice)
	} else if state.Tiers.Sending != "" {
		parts = append(parts, "sending "+state.Tiers.Sending)
	}
	if panel := state.Panels[viewTop]; panel.Status == panelError {
		parts = append(parts, "ERROR "+panel.ErrorCode+": the job list was not read")
	}
	if panel := state.Panels[viewTiers]; panel.Status == panelError {
		parts = append(parts, "run history not read: "+panel.ErrorCode)
	}
	if len(parts) == 0 {
		parts = append(parts, "tiers order the queue only; a session is listed with a job in the last 24h, or with a tier set")
	}
	return strings.Join(parts, " | ")
}

func tiersTitle(state tuiState) string {
	if state.Top.Paused {
		return tview.Escape(" Session tiers [PAUSED · Space to resume] ")
	}
	return " Session tiers "
}

// bandTable is a table whose band rows are drawn as one line across it: a tview
// table has no cell that spans columns, and the text in one cell would widen its
// column.
type bandTable struct {
	*tview.Table
	rows func() []tableRow
	drag func() tierDrag
}

func (b bandTable) Draw(screen tcell.Screen) {
	b.Table.Draw(screen)
	x, y, width, height := b.GetInnerRect()
	offset, _ := b.GetOffset()
	rows := b.rows()
	for line := 1; line < height && offset+line <= len(rows); line++ {
		row := rows[offset+line-1]
		if row.Style != rowStyleBand || len(row.Cells) == 0 {
			continue
		}
		drag := b.drag()
		style := tcell.StyleDefault.Foreground(tcell.ColorAqua).Bold(true).Reverse(drag.Moving && drag.Over == row.Band)
		text := []rune(row.Cells[0])
		for column := range width {
			r := '-'
			if column < len(text) {
				r = text[column]
			}
			screen.SetContent(x+column, y+line, r, nil, style)
		}
	}
}

// confineSessionLines is `aira confine --sessions` as text: the Tiers view's
// history half, one line for a session.
func confineSessionLines(result runner.ConfineSessionsResult, nowMS int64) [][]string {
	sessions := make([]tierSession, 0, len(result.Sessions))
	for _, session := range result.Sessions {
		sessions = append(sessions, tierSession{Owner: session.Owner, Name: session.SessionName, Repos: session.Repos, LastMS: session.LastEndedMS})
	}
	labels := repoLabels(sessions)
	lines := [][]string{{"SESSION", "HARNESS", "REPOSITORY", "LAST JOB", "OWNER"}}
	for _, session := range sessions {
		lines = append(lines, []string{topPrintable(cmp.Or(session.Name, "-")), sessionHarnessName(session.Owner), session.repoCell(labels),
			session.lastJobCell(nowMS, true), topPrintable(session.Owner)})
	}
	return lines
}
