package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"aira/internal/core"
	"aira/internal/runner"
)

type inlineValueSource uint8

const (
	inlineValueFixed inlineValueSource = iota + 1
	inlineValueEnum
	inlineValueBoolToggle
)

type inlineStage uint8

const (
	inlineStagePicker inlineStage = iota + 1
	inlineStageMiniForm
	inlineStageConfirm
)

const (
	topTierVerb        = "confine-session-tier"
	topResizeMemoryArg = "memory_reserve"
)

type inlineAction struct {
	Key         rune
	Label       string
	Verb        string
	Operation   string
	Safety      core.SafetyClass
	Destructive bool
	ValueSource inlineValueSource
	ValueArg    string
	EnumVerb    string
	EnumArg     string
	Field       string
	Fixed       string
	QueuedRow   bool
	AnyRow      bool
}

type inlineActionState struct {
	Action       inlineAction
	TargetID     string
	LeaseToken   string
	LeaseVersion int64
	Options      []string
	FormArgs     []string
	Values       map[string]string
	Stage        inlineStage
	Summary      string
}

func inlineActionFor(view tuiView, key rune) (inlineAction, bool) {
	var action inlineAction
	switch view {
	case viewTickets:
		switch key {
		case 's':
			action = inlineAction{Key: key, Label: "move status", Verb: "mv", Safety: core.SafetyMutate, ValueSource: inlineValueEnum, ValueArg: "status", EnumVerb: "mv", EnumArg: "status"}
		case 'h':
			action = inlineAction{Key: key, Label: "toggle hold", Verb: "set", Safety: core.SafetyMutate, ValueSource: inlineValueBoolToggle, ValueArg: "value", Field: "hold"}
		case 'v':
			action = inlineAction{Key: key, Label: "set severity", Verb: "set", Safety: core.SafetyMutate, ValueSource: inlineValueEnum, ValueArg: "value", EnumVerb: "create", EnumArg: "severity", Field: "severity"}
		}
	case viewFindings:
		if key == 'd' {
			action = inlineAction{Key: key, Label: "set disposition", Verb: "find", Operation: "set", Safety: core.SafetyMutate, ValueSource: inlineValueEnum, ValueArg: "disposition", EnumVerb: "find", EnumArg: "disposition"}
		}
	case viewLeases:
		switch key {
		case 'c':
			action = inlineAction{Key: key, Label: "claim", Verb: "claim", Safety: core.SafetyLease, ValueSource: inlineValueFixed}
		case 'k':
			action = inlineAction{Key: key, Label: "release", Verb: "release", Safety: core.SafetyLease, ValueSource: inlineValueFixed}
		case 'b':
			action = inlineAction{Key: key, Label: "heartbeat", Verb: "heartbeat", Safety: core.SafetyLease, ValueSource: inlineValueFixed}
		}
	case viewReady:
		switch key {
		case 'c':
			action = inlineAction{Key: key, Label: "claim", Verb: "claim", Safety: core.SafetyLease, ValueSource: inlineValueFixed}
		case 's':
			action = inlineAction{Key: key, Label: "start work", Verb: "mv", Safety: core.SafetyMutate, ValueSource: inlineValueFixed, ValueArg: "status", Fixed: "in-progress"}
		}
	case viewTop:
		switch key {
		case 'f':
			action = inlineAction{Key: key, Label: "push to front", Verb: "confine-front", Safety: core.SafetyExecute, ValueSource: inlineValueFixed, QueuedRow: true}
		case 'e':
			action = inlineAction{Key: key, Label: "lower reserve", Verb: "confine-resize", Safety: core.SafetyExecute, ValueSource: inlineValueFixed}
		case 't':
			action = inlineAction{Key: key, Label: "set session tier", Verb: topTierVerb, Safety: core.SafetyExecute,
				ValueSource: inlineValueEnum, ValueArg: "tier", EnumVerb: topTierVerb, EnumArg: "tier", AnyRow: true}
		}
	}
	return action, action.Verb != ""
}

func setTopConfirm(state tuiState, verb, summary string, args map[string]any) tuiState {
	state.InlineError = ""
	state.PaletteOpen = true
	state.PaletteConfirm = &paletteConfirm{
		Request: core.Request{Verb: verb, Args: args},
		Summary: summary, Safety: core.SafetyExecute, Verb: verb,
	}
	return state
}

func topFrontConfirm(state tuiState, row tableRow) (tuiState, []tuiCmd) {
	caller := topConfineCaller(state)
	own, clause := topOwnerCheckClause(caller, row.ID, "push")
	summary := row.ConfirmText
	if summary == "" {
		summary = "push " + row.ID + " to the front of the admission queue"
	}
	summary += ". It then holds every job behind it until it fits. " + clause
	return setTopConfirm(state, "confine-front", summary, map[string]any{
		"selector": row.ID, "steal": !own, "slice": runner.ResolveConfineSlice(""), "owner": caller,
	}), nil
}

func onTopKillKey(state tuiState) (tuiState, []tuiCmd) {
	if state.Active != viewTop || state.PaletteOpen || state.PaletteDispatching || state.ExecuteOpen {
		state.TopKill = topKillArm{}
		return state, nil
	}
	panel := state.Panels[viewTop]
	row, ok := inlineSelectedRow(panel, panel.SelectedID)
	if panel.SelectedID == "" || !ok || state.Top.SessionRollup || strings.HasPrefix(row.ID, "session:") {
		state.TopKill = topKillArm{}
		return state, nil
	}
	if state.TopKill.ScopeID != row.ID {
		state.TopKill = topKillArm{ScopeID: row.ID, Job: row.KillText, Queued: row.Queued}
		return state, nil
	}
	state.TopKill = topKillArm{}
	return topKillConfirm(state, row), nil
}

func topKillConfirm(state tuiState, row tableRow) tuiState {
	caller := topConfineCaller(state)
	job := row.KillText
	if job == "" {
		job = row.ID
	}
	summary := "Kill " + job + ". Every process in its scope is killed at once (cgroup.kill), with no graceful shutdown."
	if row.Queued {
		summary = "Cancel " + job + ", still waiting for admission: it never starts, and its launcher exits with U_ADMIT_CANCELLED. If it is admitted before the request arrives, the daemon kills it instead."
	}
	summary += " Sent as " + caller + " without --steal: the daemon's owner check refuses a job that is not yours (to override it, run `aira confine --kill <scope id> --steal` in a shell)."
	state.InlineAction = &inlineActionState{
		Action:   inlineAction{Key: 'K', Label: "kill", Verb: "confine-kill", Safety: core.SafetyExecute, Destructive: true, ValueSource: inlineValueFixed},
		TargetID: row.ID, Values: map[string]string{"selector": row.ID}, Stage: inlineStageConfirm, Summary: job,
	}
	return setTopConfirm(state, "confine-kill", summary, map[string]any{
		"selector": row.ID, "steal": false, "slice": runner.ResolveConfineSlice(""), "owner": caller,
	})
}

func topConfineCaller(state tuiState) string {
	if state.ConfineOwner == "" {
		return runner.ConfineUnknownOwner
	}
	return state.ConfineOwner
}

func topOwnerCheckClause(caller, scopeID, action string) (bool, string) {
	jobOwner := ""
	if _, _, _, parsed, ok := runner.ParseConfineScopeID(scopeID); ok {
		jobOwner = parsed
	}
	owner := jobOwner
	if owner == "" {
		owner = "an unknown owner"
	}
	switch {
	case runner.ConfineOwnerIsAttested(caller) && caller == jobOwner:
		return true, "It is your job (" + caller + ")."
	case caller == runner.ConfineUnknownOwner:
		return false, "aira top has no owner identity; confirming overrides the owner check (--steal) for " + owner + "'s job."
	default:
		return false, "You are " + caller + "; confirming overrides the owner check (--steal) for " + owner + "'s job, and the " + action + " is logged as yours."
	}
}

func topRowSessionOwner(scopeID string) string {
	_, _, _, owner, ok := runner.ParseConfineScopeID(scopeID)
	if !ok || owner == runner.ConfineUnknownOwner {
		return ""
	}
	return owner
}

func topTierConfirm(state tuiState, tier string) tuiState {
	pending := state.InlineAction
	session := pending.Values["session"]
	summary := "Set session " + session + " to " + strings.ToUpper(tier) + ". Changes the order of its waiting and future jobs only; running jobs are not affected. Kept until changed."
	pending.Stage = inlineStageConfirm
	return setTopConfirm(state, topTierVerb, summary, map[string]any{
		"session": session, "tier": tier, "owner": topConfineCaller(state),
	})
}

func topResizeConfirm(state tuiState, raw string) (tuiState, []tuiCmd) {
	pending := state.InlineAction
	raw = strings.TrimSpace(raw)
	if raw == "" {
		state.InlineError = "E_CONFINE_ARGUMENT_INVALID: lower reserve requires the new reserve, e.g. 2G"
		return state, nil
	}
	size, err := runner.ParseConfineResizeReserve(raw)
	if err != nil {
		shown := raw
		if runes := []rune(raw); len(runes) > 24 {
			shown = string(runes[:24]) + "…"
		}
		shown = strconv.Quote(shown)
		state.InlineError = "E_CONFINE_ARGUMENT_INVALID: new reserve " + shown + ": " + strings.ReplaceAll(err.Error(), strconv.Quote(raw), shown)
		return state, nil
	}
	caller := topConfineCaller(state)
	own, clause := topOwnerCheckClause(caller, pending.TargetID, "resize")
	job := pending.Summary
	if job == "" {
		job = pending.TargetID
	}
	summary := fmt.Sprintf("lower the admission reserve of %s to %s (%d bytes). ", job, raw, size) +
		"This edits the admission ledger only: the job's memory.max cap is unchanged; its OOM-steering budget drops to the new reserve, so an overrun past it makes the job the preferred OOM victim under pressure; and any re-declare drops it: a daemon reconnect restores the booking the job was granted with (a pin-charge-discounted booking stays discounted), a daemon restart books the full pin. " +
		"The daemon refuses a size that is not smaller than the current reserve or is below the job's live memory use at that moment. " + clause
	pending.Stage = inlineStageConfirm
	return setTopConfirm(state, "confine-resize", summary, map[string]any{
		"selector": pending.TargetID, topResizeMemoryArg: raw, "steal": !own,
		"slice": runner.ResolveConfineSlice(""), "owner": caller,
	}), nil
}

func inlineMiniFormTitle(pending *inlineActionState) string {
	if pending.Action.Verb == "confine-resize" {
		return "Lower reserve"
	}
	return "Waive " + pending.TargetID
}

func inlineMiniFormBody(pending *inlineActionState) string {
	if pending.Action.Verb != "confine-resize" {
		return "Give the reason for the waiver and who waives it."
	}
	job := pending.Summary
	if job == "" {
		job = pending.TargetID
	}
	return "Job: " + job + "\nType the new reserve the way the CLI takes it (512M, 2G, 1.5G). It must be smaller than the current reserve and not below the job's live memory use."
}

func inlineMiniFormLabel(pending *inlineActionState, name string) string {
	if pending.Action.Verb == "confine-resize" && name == topResizeMemoryArg {
		return "New reserve: "
	}
	return name + ": "
}

func onInlineActionStart(state tuiState, action inlineAction, descriptors []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if state.PaletteDispatching || state.PaletteOpen || action.Verb == "" {
		return state, nil
	}
	panel := state.Panels[state.Active]
	row, ok := inlineSelectedRow(panel, panel.SelectedID)
	if panel.SelectedID == "" || !ok {
		return state, nil
	}
	if !action.AnyRow && row.Queued != action.QueuedRow {
		kind := "running (admitted) jobs"
		if action.QueuedRow {
			kind = "jobs still waiting in the admission queue"
		}
		state.InlineError = fmt.Sprintf("E_TUI_INLINE_ROW_KIND: %s applies only to %s", action.Label, kind)
		state.InlineAction = nil
		return state, nil
	}
	pending := &inlineActionState{
		Action: action, TargetID: panel.SelectedID, LeaseToken: row.LeaseToken,
		LeaseVersion: row.LeaseVersion, Values: map[string]string{"selector": panel.SelectedID},
	}
	switch action.Verb {
	case "confine-front":
		if state.Top.SessionRollup || strings.HasPrefix(row.ID, "session:") {
			state.InlineError = fmt.Sprintf("E_TUI_INLINE_ROW_KIND: %s applies to individual jobs, not session rollup rows", action.Label)
			state.InlineAction = nil
			return state, nil
		}
		state.InlineAction = pending
		pending.Stage = inlineStageConfirm
		return topFrontConfirm(state, row)
	case topTierVerb:
		owner := row.SessionOwner
		if owner == "" {
			owner = topRowSessionOwner(row.ID)
		}
		if owner == "" {
			state.InlineError, state.InlineAction = "E_TUI_INLINE_ROW_KIND: this job has no session owner to mark", nil
			return state, nil
		}
		pending.Values["session"] = owner
	case "confine-resize":
		if state.Top.SessionRollup || strings.HasPrefix(row.ID, "session:") {
			state.InlineError = fmt.Sprintf("E_TUI_INLINE_ROW_KIND: %s applies to individual jobs, not session rollup rows", action.Label)
			state.InlineAction = nil
			return state, nil
		}
		state.InlineError, state.PaletteOpen = "", true
		pending.Values[topResizeMemoryArg] = row.SuggestedResize
		pending.Summary, pending.Stage, pending.FormArgs = row.ConfirmText, inlineStageMiniForm, []string{topResizeMemoryArg}
		state.InlineAction = pending
		return state, nil
	}
	state.PaletteOpen, state.InlineError = true, ""
	if action.Field != "" {
		pending.Values["field"] = action.Field
	}
	if action.Verb == "release" || action.Verb == "heartbeat" {
		if pending.LeaseToken == "" {
			state.InlineError, state.InlineAction = "E_TUI_INLINE_LEASE_TOKEN: lease token snapshot is unavailable", nil
			return state, nil
		}
		pending.Values["token"] = pending.LeaseToken
	}
	switch action.ValueSource {
	case inlineValueEnum:
		options := inlineDescriptorEnum(descriptors, action.EnumVerb, action.EnumArg)
		if len(options) == 0 {
			state.InlineError = fmt.Sprintf("E_TUI_INLINE_ENUM: %s.%s has no enum in the live descriptor", action.EnumVerb, action.EnumArg)
			state.InlineAction = nil
			return state, nil
		}
		pending.Options, pending.Stage = options, inlineStagePicker
		state.InlineAction = pending
		return state, nil
	case inlineValueBoolToggle:
		pending.Values[action.ValueArg] = strconv.FormatBool(!row.Hold)
	case inlineValueFixed:
		if action.ValueArg != "" {
			pending.Values[action.ValueArg] = action.Fixed
		}
	}
	state.InlineAction = pending
	return submitInlineAction(state, descriptors)
}

func onInlineActionPick(state tuiState, value string, descriptors []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	pending := state.InlineAction
	if pending == nil || pending.Stage != inlineStagePicker || !slices.Contains(pending.Options, value) {
		return state, nil
	}
	pending.Values[pending.Action.ValueArg] = value
	if pending.Action.Verb == topTierVerb {
		return topTierConfirm(state, value), nil
	}
	if pending.Action.Verb == "find" && pending.Action.Operation == "set" && value == "waived" {
		if !inlineDescriptorArgsPresent(descriptors, "find", "reason", "actor") {
			state.InlineError, state.InlineAction = "E_TUI_INLINE_FORM: find set reason/actor arguments are absent from the live descriptor", nil
			return state, nil
		}
		pending.Stage, pending.FormArgs = inlineStageMiniForm, []string{"reason", "actor"}
		return state, nil
	}
	return submitInlineAction(state, descriptors)
}

func onInlineMiniFormSubmit(state tuiState, values map[string]string, descriptors []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	pending := state.InlineAction
	if pending == nil || pending.Stage != inlineStageMiniForm {
		return state, nil
	}
	state.InlineError = ""
	if pending.Action.Verb == "confine-resize" {
		return topResizeConfirm(state, values[topResizeMemoryArg])
	}
	for _, name := range pending.FormArgs {
		if strings.TrimSpace(values[name]) == "" {
			state.InlineError = fmt.Sprintf("E_SELECTOR_INVALID: waived disposition requires %s", name)
			return state, nil
		}
		pending.Values[name] = values[name]
	}
	return submitInlineAction(state, descriptors)
}

func onInlineActionCancel(state tuiState) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	if !state.PaletteDispatching {
		state.InlineAction, state.InlineError, state.PaletteConfirm, state.PaletteOpen = nil, "", nil, false
	}
	return state, nil
}

func submitInlineAction(state tuiState, descriptors []core.DispatchDescriptor) (tuiState, []tuiCmd) {
	pending := state.InlineAction
	if pending == nil {
		return state, nil
	}
	entry, ok := inlinePaletteEntry(descriptors, pending.Action.Verb, pending.Action.Operation)
	if !ok || entry.Safety != pending.Action.Safety || entry.Destructive != pending.Action.Destructive {
		state.InlineError = fmt.Sprintf("E_TUI_INLINE_DESCRIPTOR: %s is unavailable", entryKey(paletteEntry{Verb: pending.Action.Verb, Operation: pending.Action.Operation}))
		state.InlineAction = nil
		return state, nil
	}
	request, err := parsePaletteRequest(entry, pending.Values)
	if err != nil {
		state.InlineError = err.Error()
		return state, nil
	}
	request.Args["selector"] = pending.TargetID
	if pending.LeaseToken != "" && (pending.Action.Verb == "release" || pending.Action.Verb == "heartbeat") {
		request.Args["token"] = pending.LeaseToken
	}
	pending.Stage = inlineStageConfirm
	state, commands := onPaletteSubmit(state, entry, request)
	state.PaletteOpen = true
	return state, commands
}

func inlineSelectedRow(panel panelState, id string) (tableRow, bool) {
	for _, row := range panel.Model.Rows {
		if row.ID == id {
			return row, true
		}
	}
	return tableRow{}, false
}

func inlineDescriptorEnum(descriptors []core.DispatchDescriptor, verb, argName string) []string {
	matches := 0
	var options []string
	for _, descriptor := range descriptors {
		if descriptor.Name != verb {
			continue
		}
		for _, arg := range descriptor.Args {
			if arg.Name == argName {
				matches++
				options = slices.Clone(arg.Enum)
			}
		}
	}
	if matches != 1 || len(options) == 0 {
		return nil
	}
	return options
}

func inlineDescriptorArgsPresent(descriptors []core.DispatchDescriptor, verb string, names ...string) bool {
	want := make(map[string]bool, len(names))
	for _, name := range names {
		want[name] = false
	}
	for _, descriptor := range descriptors {
		if descriptor.Name != verb {
			continue
		}
		for _, arg := range descriptor.Args {
			if _, ok := want[arg.Name]; ok {
				want[arg.Name] = true
			}
		}
		break
	}
	for _, present := range want {
		if !present {
			return false
		}
	}
	return true
}

func inlinePaletteEntry(descriptors []core.DispatchDescriptor, verb, operation string) (paletteEntry, bool) {
	for _, entry := range buildPalette(descriptors) {
		if entry.Verb == verb && entry.Operation == operation {
			return entry, true
		}
	}
	return paletteEntry{}, false
}

func onTopKillDisarm(state tuiState) tuiState {
	state = cloneTUIState(state)
	state.TopKill = topKillArm{}
	return state
}
