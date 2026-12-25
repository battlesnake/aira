package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
)

type executeEntry struct {
	Verb        string
	Summary     string
	Enabled     bool
	PrintOnly   bool
	Unavailable string
}

type executeLaunch struct {
	Entry       executeEntry
	Request     core.Request
	ConfineText string
}

type executeReport struct {
	Execution string
}

func (r executeReport) String() string { return "execution: " + r.Execution }

// buildExecuteList is an explicit allowlist of foreground launcher verbs.
func buildExecuteList(descriptors []core.DispatchDescriptor, canExecute bool) []executeEntry {
	byName := make(map[string]core.DispatchDescriptor, len(descriptors))
	for _, descriptor := range descriptors {
		byName[descriptor.Name] = descriptor
	}
	entries := make([]executeEntry, 0, 2)
	if descriptor, ok := byName["git"]; ok && descriptor.Safety == core.SafetyExecute {
		entry := executeEntry{Verb: "git", Summary: descriptor.Summary, Enabled: canExecute}
		if !canExecute {
			entry.Unavailable = "execute unavailable: no terminal dispatcher"
		}
		entries = append(entries, entry)
	}
	if descriptor, ok := byName["confine"]; ok {
		entries = append(entries, executeEntry{Verb: "confine", Summary: descriptor.Summary, Enabled: true, PrintOnly: true})
	}
	return entries
}

func clearExecuteOverlay(state *tuiState, open bool) {
	state.ExecuteOpen = open
	state.ExecuteSelected = nil
	state.ExecuteConfirm = nil
	state.ExecuteError = ""
}

func onExecuteOpen(state tuiState) tuiState {
	state = cloneTUIState(state)
	if !state.PaletteOpen && !state.PaletteDispatching && !state.ExecuteRunning {
		clearExecuteOverlay(&state, true)
	}
	return state
}

func onExecuteSelect(state tuiState, entry executeEntry) tuiState {
	state = cloneTUIState(state)
	if !state.ExecuteOpen || state.ExecuteRunning {
		return state
	}
	if !entry.Enabled {
		state.ExecuteError, state.ExecuteSelected = entry.Unavailable, nil
		return state
	}
	selected := entry
	state.ExecuteSelected, state.ExecuteConfirm, state.ExecuteError = &selected, nil, ""
	return state
}

func onExecuteSubmit(state tuiState, line string) (tuiState, error) {
	state = cloneTUIState(state)
	if !state.ExecuteOpen || state.ExecuteRunning || state.ExecuteSelected == nil {
		return state, errors.New("execute selection is unavailable")
	}
	entry := *state.ExecuteSelected
	if !entry.Enabled {
		state.ExecuteError = entry.Unavailable
		return state, errors.New(entry.Unavailable)
	}
	launch := executeLaunch{Entry: entry}
	var err error
	if entry.PrintOnly {
		launch.ConfineText, err = renderConfineCommand(line)
	} else {
		launch.Request, err = parseExecuteRequest(entry.Verb, line)
	}
	if err != nil {
		state.ExecuteError = err.Error()
		return state, err
	}
	state.ExecuteError, state.ExecuteConfirm = "", &launch
	return state, nil
}

func onExecuteConfirm(state tuiState) (tuiState, *executeLaunch) {
	state = cloneTUIState(state)
	if state.ExecuteRunning || state.ExecuteConfirm == nil {
		return state, nil
	}
	launch := cloneExecuteLaunch(*state.ExecuteConfirm)
	state.ExecuteConfirm, state.ExecuteRunning = nil, true
	return state, &launch
}

func onExecuteCancel(state tuiState) tuiState {
	state = cloneTUIState(state)
	if !state.ExecuteRunning {
		clearExecuteOverlay(&state, false)
	}
	return state
}

func onExecuteComplete(state tuiState) tuiState {
	state = cloneTUIState(state)
	state.ExecuteRunning = false
	clearExecuteOverlay(&state, false)
	return state
}

func onExecuteResume(state tuiState) (tuiState, []tuiCmd) {
	state = cloneTUIState(state)
	var commands []tuiCmd
	for _, view := range tuiDataViews(state) {
		var refresh []tuiCmd
		state, refresh = requestPanelRefresh(state, view)
		commands = append(commands, refresh...)
	}
	return state, commands
}

func cloneExecuteLaunch(launch executeLaunch) executeLaunch {
	launch.Request = clonePaletteRequest(launch.Request)
	return launch
}

// shellWords lexes whitespace, single/double quotes, and backslash escapes.
func shellWords(input string) ([]string, error) {
	const (
		unquoted = iota
		singleQuoted
		doubleQuoted
	)
	state, escaped, started := unquoted, false, false
	var word strings.Builder
	words := []string{}
	flush := func() {
		if started {
			words = append(words, word.String())
			word.Reset()
			started = false
		}
	}
	for _, r := range input {
		if escaped {
			word.WriteRune(r)
			started, escaped = true, false
			continue
		}
		switch state {
		case singleQuoted:
			if r == '\'' {
				state = unquoted
			} else {
				word.WriteRune(r)
			}
			started = true
		case doubleQuoted:
			switch r {
			case '"':
				state = unquoted
			case '\\':
				escaped = true
			default:
				word.WriteRune(r)
			}
			started = true
		default:
			switch {
			case unicode.IsSpace(r):
				flush()
			case r == '\'':
				state, started = singleQuoted, true
			case r == '"':
				state, started = doubleQuoted, true
			case r == '\\':
				escaped, started = true, true
			default:
				word.WriteRune(r)
				started = true
			}
		}
	}
	if escaped {
		return nil, errors.New("E_TUI_EXECUTE_ARGV: unterminated backslash escape")
	}
	if state != unquoted {
		return nil, errors.New("E_TUI_EXECUTE_ARGV: unterminated quote")
	}
	flush()
	return words, nil
}

func parseExecuteRequest(verb, line string) (core.Request, error) {
	argv, err := shellWords(line)
	if err != nil {
		return core.Request{}, err
	}
	if !containsString(argv, "--") {
		return core.Request{}, fmt.Errorf("E_TUI_EXECUTE_ARGV: %s requires the standalone -- launch delimiter", verb)
	}
	if verb != "git" {
		return core.Request{}, fmt.Errorf("E_TUI_EXECUTE_ARGV: unsupported execute verb %q", verb)
	}
	positional, options, err := parseGitArgs(argv)
	if err != nil {
		return core.Request{}, err
	}
	request, err := buildRequest(verb, positional, options)
	if err != nil {
		return core.Request{}, err
	}
	if _, route := core.ClassifyRequest(request); route != core.RouteClient {
		return core.Request{}, fmt.Errorf("E_TUI_EXECUTE_ROUTE: %s is not client-routed", verb)
	}
	return request, nil
}

func renderConfineCommand(line string) (string, error) {
	argv, err := shellWords(line)
	if err != nil {
		return "", err
	}
	if !containsString(argv, "--") {
		return "", errors.New("E_CONFINE_ARGUMENT_INVALID: confine requires the standalone -- launch delimiter")
	}
	positional, options, err := parseConfineArgs(argv)
	if err != nil {
		return "", err
	}
	parts := []string{"aira", "confine"}
	for _, name := range []string{"slice", "name"} {
		if value := options[name]; value != "" {
			parts = append(parts, "--"+name, shellQuote(value))
		}
	}
	parts = append(parts, "--")
	for _, value := range positional {
		parts = append(parts, shellQuote(value))
	}
	return strings.Join(parts, " "), nil
}

func shellQuote(value string) string {
	if value == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

func dispatchExecuteLaunch(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, launch executeLaunch) executeReport {
	if launch.Entry.PrintOnly || launch.Entry.Verb == "confine" {
		return executeReport{Execution: "print only — not launched\n" + launch.ConfineText}
	}
	if dispatcher == nil || !launch.Entry.Enabled {
		return executeReport{Execution: "not launched: execute unavailable"}
	}
	countTUIVerbUse(launch.Entry.Verb)
	return classifyExecuteResponse(launch.Entry.Verb, dispatcher.Dispatch(ctx, scope, launch.Request))
}

func classifyExecuteResponse(verb string, response core.Response) executeReport {
	launched := verb == "git" && strings.HasPrefix(response.Code, "E_GIT_")
	if executeNotLaunchedCode(response.Code) || (!response.OK && !launched) {
		return executeReport{Execution: "not launched: " + response.Code}
	}
	if verb != "git" {
		return executeReport{Execution: response.Code}
	}
	gitData, _ := decodeResponseData[struct {
		ExitCode *int `json:"exit_code"`
	}](response)
	if gitData.ExitCode != nil {
		execText := fmt.Sprintf("gitops exit %d", *gitData.ExitCode)
		if response.Code != "" && response.Code != "OK" {
			execText += " (" + response.Code + ")"
		}
		return executeReport{Execution: execText}
	}
	if !response.OK {
		return executeReport{Execution: response.Code}
	}
	return executeReport{Execution: fmt.Sprintf("gitops exit %d", response.Exit)}
}

func executeNotLaunchedCode(code string) bool {
	switch code {
	case daemon.CodeUnavailable, daemon.CodeTimeout, daemon.CodeProjectInvalid, "E_CONFIG_INVALID", domain.CodeTicketInvalid:
		return true
	}
	return false
}

func runTUISignalLoop(ctx context.Context, signals <-chan os.Signal, executeRunning func() bool, cancel func(), processed func()) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-signals:
			if !executeRunning() {
				cancel()
			}
			if processed != nil {
				processed()
			}
		}
	}
}
