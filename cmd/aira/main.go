package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"

	"golang.org/x/term"

	"aira/internal/app"
	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/entry"
	installcmd "aira/internal/install"
	"aira/internal/runner"
	"aira/internal/store"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "__confine-setup" {
		os.Exit(runner.RunConfineSetup(os.Args[2:], os.Stderr))
	}
	countVerbUse = sendVerbUse
	countCLIVerbUse(os.Args[1:])
	os.Exit(Run(os.Args[1:], os.Stdout, os.Stderr))
}

var runConfined = runner.Confine
var reserveConfined = runner.ConfineReserve

// The AIRA-22 detached-confine seams, injectable for the same reason
// runConfined is: the CLI's job is transcription and rendering, and its tests
// must be able to prove the composition without launching real supervisors.
var launchConfineDetached = runner.LaunchConfineDetached
var superviseConfineDetached = runner.SuperviseConfineDetached
var confineDetachStatusFor = runner.ConfineDetachStatusFor
var confineDetachStatusList = runner.ConfineDetachStatusList
var runInstaller = installcmd.Run

// Run is the deliberately small CLI adapter: argv parsing, core request
// construction, and rendering. It contains no ticket or consistency logic.
func Run(argv []string, stdout, stderr io.Writer) int {
	return runWithInputDispatcher(argv, stdout, stderr, os.Stdin, nil)
}

// RunWithDispatcher is the injected in-process substrate used by tests. The
// production entrypoint calls Run and therefore always constructs the
// daemon-backed dispatcher for routed operations.
func RunWithDispatcher(argv []string, stdout, stderr io.Writer, dispatcher Dispatcher) int {
	return runWithInputDispatcher(argv, stdout, stderr, os.Stdin, dispatcher)
}

func runWithInputDispatcher(argv []string, stdout, stderr io.Writer, stdin io.Reader, injected Dispatcher) int {
	if len(argv) > 0 && argv[0] == "__confine-setup" {
		return runner.RunConfineSetup(argv[1:], stderr)
	}
	if exit, ran := runListing(argv, stdout, stderr, stdin, injected); ran {
		return exit
	}
	// AIRA-211. `<verb> --help` / `<verb> -h` is answered from the help table
	// before ANY verb parser or intercept below can refuse or swallow it. Only the
	// token right after the verb is read (preParseHelpVerb), and a verb with no
	// help-table entry falls through to its current behaviour.
	if helpVerb, helpJSON, ok := preParseHelpVerb(argv); ok {
		if response, found := verbHelpResponse(helpVerb); found {
			return renderVerbHelp(response, helpJSON || !stdoutIsTerminal(stdout), stdout, stderr)
		}
	}
	if len(argv) > 0 && argv[0] == "__slice-anchor" {
		return installcmd.RunSliceAnchor()
	}
	if len(argv) > 0 && strings.EqualFold(argv[0], "install") {
		if err := runInstaller(argv[1:], stdout); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return codes.ExitForCode(store.ErrorCode(err))
		}
		return 0
	}
	if len(argv) > 0 && argv[0] == runner.ConfineSupervisorVerb {
		return runConfineSupervisor(argv[1:])
	}
	if len(argv) > 0 && strings.ToLower(argv[0]) == "daemon" {
		return runDaemonCommand(argv[1:], stdout, stderr)
	}
	if len(argv) > 0 && strings.ToLower(argv[0]) == "mcp" {
		return runMCPWithDispatcher(context.Background(), os.Stdin, stdout, stderr, injected)
	}
	if len(argv) > 0 && strings.ToLower(argv[0]) == "skill" {
		return runSkill(argv[1:], stdout, stderr)
	}
	// The scope override is stripped BEFORE removeJSON so that removeJSON still
	// sees the verb at args[0] and keeps its post-`--` carve-out intact
	// (AIRA-82).
	args, scopeDirOption, scopeDirErr := removeScopeDir(argv)
	args, jsonOutput := removeJSON(args)
	// renderJSON is the TTY-aware rendering default: JSON unless stdout is a
	// real terminal and --json was not explicitly requested. Piped/redirected
	// output (the dominant case for an agent invoking this CLI via a
	// subprocess) defaults to JSON; an interactive terminal defaults to
	// genuine human-readable text (AIRA-57). Verbs whose current behaviour
	// doesn't route through the generic (previously JSON-dump-as-"human")
	// rendering decision at all deliberately keep using the explicit
	// jsonOutput flag below, unaffected by this default: the confine LAUNCH form,
	// confine-reserve, drain and the other forms that reject --json outright,
	// watch, and git's live byte streaming during dispatch. The confine MANAGEMENT
	// forms (--list, --budget, --status, --kill, --dump) follow renderJSON like
	// every other verb (AIRA-214); confine-log and confine-input stay byte-transparent.
	renderJSON := jsonOutput || !stdoutIsTerminal(stdout)
	if scopeDirErr != nil {
		code := store.ErrorCode(scopeDirErr)
		// argv, not args: removeScopeDir returned argv unchanged, and the --json strip
		// above can leave a bare `--scope-dir` followed by the verb, which the launch
		// check would then read as the option's value.
		return renderConfineRefusal(argv, core.Response{Code: code, Error: scopeDirErr.Error(), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
	}
	// A verb that resolves no project/worktree scope refuses the override rather
	// than accepting and discarding it: silently ignoring an explicit scope is
	// the same confidently-wrong reporting AIRA-82 is about.
	if scopeDirOption != "" {
		target := "help"
		if len(args) > 0 {
			target = strings.ToLower(args[0])
		}
		if !verbAcceptsScopeDir(target) {
			message := fmt.Sprintf("E_SELECTOR_INVALID: option %s is not valid for %s", scopeDirFlag, target)
			return renderConfineRefusal(args, core.Response{Code: "E_SELECTOR_INVALID", Error: message, Exit: codes.ExitForCode("E_SELECTOR_INVALID")}, renderJSON, stdout, stderr)
		}
	}
	scopeDir, scopeDirResolveErr := resolveScopeDir(scopeDirOption)
	if scopeDirResolveErr != nil {
		code := store.ErrorCode(scopeDirResolveErr)
		return renderConfineRefusal(args, core.Response{Code: code, Error: scopeDirResolveErr.Error(), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
	}
	// AIRA-202. Intercepted HERE, beside help, rather than added to buildRequest's
	// switch: version resolves no project, opens no store, and must answer with
	// the daemon down. This is also the one point that catches the verb and the
	// flag spellings together -- buildRequest has its OWN enumerated switch whose
	// default raises E_UNKNOWN_VERB before core.Do is reached, so registering the
	// verb in the core dispatch table alone would leave `aira version` broken
	// while `--version` worked.
	if len(args) > 0 && isVersionSpelling(args[0]) {
		dispatcher := injected
		var dispatcherErr error
		if dispatcher == nil {
			// A dispatcher that cannot even be constructed is not fatal here: the
			// client half is still establishable locally, and runVersionCommand
			// reports the daemon half as unevaluated. The CONSTRUCTION error is
			// carried through rather than swallowed -- reporting a generic "no
			// dispatcher was available" when the real cause was, say, an unresolvable
			// XDG_STATE_HOME is the same substitute-a-plausible-cause defect this
			// verb exists to stop.
			var production *daemonDispatcher
			if production, dispatcherErr = newDaemonDispatcher(stdin, stdout, stderr, renderJSON); dispatcherErr == nil {
				dispatcher = production
			}
		}
		return runVersionCommand(context.Background(), dispatcher, dispatcherErr, renderJSON, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "help" && len(args) > 1 {
		// AIRA-211. `aira help <verb>` prints only that verb's entries.
		if len(args) > 2 {
			message := "E_SELECTOR_INVALID: help takes at most one verb"
			return render(core.Response{Code: "E_SELECTOR_INVALID", Error: message, Exit: codes.ExitForCode("E_SELECTOR_INVALID")}, renderJSON, stdout, stderr)
		}
		response, found := verbHelpResponse(args[1])
		if !found && verbExistsWithoutHelpEntry(args[1]) {
			message := fmt.Sprintf("E_SELECTOR_INVALID: no help entry for %s (it is a verb, but the help table has no text for it)", strings.ToLower(args[1]))
			return render(core.Response{Code: "E_SELECTOR_INVALID", Error: message, Exit: codes.ExitForCode("E_SELECTOR_INVALID")}, renderJSON, stdout, stderr)
		}
		if !found {
			message := fmt.Sprintf("E_UNKNOWN_VERB: no verb named %q", args[1])
			return render(core.Response{Code: "E_UNKNOWN_VERB", Error: message, Exit: codes.ExitForCode("E_UNKNOWN_VERB")}, renderJSON, stdout, stderr)
		}
		return renderVerbHelp(response, renderJSON, stdout, stderr)
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		response := core.HelpResponse()
		if entries, ok := response.Data.([]map[string]string); ok {
			response.Data = append(entries, entry.HelpRows()...)
		}
		if !renderJSON && response.OK {
			exit := renderHelp(response, stdout, stderr)
			_, _ = fmt.Fprintf(stdout, "\nlists\n  %s\n", core.ListingHelp)
			return exit
		}
		return render(response, renderJSON, stdout, stderr)
	}
	verb := strings.ToLower(args[0])
	if verb == "intel" {
		return runIntelCommand(context.Background(), args[1:], scopeDirOption, jsonOutput, renderJSON, stdout, stderr)
	}
	if verb == "msg" {
		return runMsgCommand(context.Background(), args[1:], scopeDir, renderJSON, stdin, stdout, stderr, injected)
	}
	// AIRA-176. `aira worktree <subverb>` is spelled as one canonical verb
	// (`worktree-register` / `worktree-audit`) everywhere below it, exactly as
	// `confine --list` is spelled `confine-list`. The rewrite happens here, before
	// parseArgs, so the option allow-map and buildRequest arm are per-subverb and
	// an option valid for one is refused for the other.
	if verb == "worktree" {
		rewritten, worktreeErr := canonicalWorktreeVerb(args)
		if worktreeErr != nil {
			code := store.ErrorCode(worktreeErr)
			return render(core.Response{Code: code, Error: worktreeErr.Error(), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
		}
		args = rewritten
		verb = args[0]
	}
	// AIRA-394 (W3) / AIRA-403 (R2): Schema-2 entry-v1 client switch. Runs after
	// the worktree rewrite and before parseArgs so entry verbs never meet
	// schema-1 option tables, buildRequest's grammar, canonicalEnumArgs, or the
	// daemon. Only errors from a declared schema-2 config render here; schema-1
	// configs (valid or broken) fall through so schema-1 refusal precedence is
	// unchanged.
	var (
		discoveredProject app.Project
		discoverErr       error
		discovered        bool
	)
	if entry.HasVerb(verb, args[1:]) {
		discoveredProject, discoverErr = app.DiscoverConfig(context.Background(), scopeDir)
		discovered = true
		if discoverErr != nil {
			if app.IsSchema2ConfigError(discoverErr) {
				code := store.ErrorCode(discoverErr)
				return render(core.Response{Code: code, Error: discoverErr.Error(), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
			}
		} else if discoveredProject.Config.Schema == 2 && discoveredProject.Config.Store != nil {
			res := entry.Run(context.Background(), entry.Project{
				Root:      discoveredProject.Root,
				CommonDir: discoveredProject.CommonDir,
				IDPrefix:  discoveredProject.Config.Project.IDPrefix,
				Store:     *discoveredProject.Config.Store,
			}, verb, args[1:], stdin)
			return render(core.Response{
				OK:       res.OK,
				Code:     res.Code,
				Data:     res.Data,
				Error:    res.Error,
				Warnings: res.Warnings,
				Exit:     res.Exit,
			}, renderJSON, stdout, stderr)
		}
	}
	positional, options, err := parseArgs(verb, args[1:])
	if err != nil {
		if request, isHelp := asHelpRequest(err); isHelp {
			if response, found := verbHelpResponse(verb); found {
				if len(args) == 2 {
					// Bare `<verb> -h|--help` (after the subverb rewrite): clean help.
					return renderVerbHelp(response, renderJSON, stdout, stderr)
				}
				// Other arguments came with it, so this was a command that master
				// refused (`gate add G --argv df -h`), not a request for help. Refuse
				// with exit 2 so a script's `|| die` still fires and nothing is
				// registered or changed, and make the refusal visible on EVERY channel:
				// piped, the stdout envelope is the REFUSAL (ok:false, the stable code)
				// carrying the verb's help entries in data, so a `.ok`/`.code` consumer
				// never reads success for a refused command; on a terminal the help
				// listing precedes the stderr refusal line.
				refusal := request.otherArgumentsRefusal(verb)
				code := helpRefusalCode(verb)
				if renderJSON {
					response.OK, response.Code, response.Error = false, code, refusal
					response.Exit = codes.ExitForCode(code)
					// JSON mode writes only stdout, so the text also goes to stderr:
					// a script that captures stderr and tests the exit status sees it.
					_, _ = fmt.Fprintln(stderr, refusal)
					return render(response, true, stdout, stderr)
				}
				_ = renderVerbHelp(response, false, stdout, stderr)
				_, _ = fmt.Fprintln(stderr, refusal)
				return codes.ExitForCode(code)
			}
			err = request.refusal(verb)
		}
		if verb == "worker-admit" {
			// worker-admit's caller is the aitest supervisor, which reads
			// one structured stdout line and nothing else. An argument
			// mistake that produced only a rendered error left it with no
			// outcome at all, which it can only read as "the relay
			// produced nothing" -> daemon unusable -> run the rest of the
			// suite unconfined. That is the AIRA-42 misclassification in
			// its purest form, one layer above runWorkerAdmitCommand, so
			// this verb's pre-dispatch failures speak the same channel.
			return writeWorkerAdmitOutcome(stdout, stderr, runner.WorkerAdmitOutcome{
				State: runner.WorkerAdmitStateArgumentInvalid, Class: runner.WorkerAdmitClassRequestInvalid,
				Reason: runner.WorkerAdmitReasonArgumentsInvalid, Detail: err.Error(),
			}, nil, "E_CONFINE_ARGUMENT_INVALID")
		}
		code := store.ErrorCode(err)
		if code == "E_INTERNAL" {
			code = "E_SELECTOR_INVALID"
		}
		response := core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}
		return renderConfineRefusal(args, response, renderJSON, stdout, stderr)
	}
	if (verb == "tui" || verb == "board") && jsonOutput {
		response := core.Response{Code: "E_SELECTOR_INVALID", Error: "option --json is not valid for " + verb, Exit: codes.ExitForCode("E_SELECTOR_INVALID")}
		return render(response, true, stdout, stderr)
	}
	// AIRA-127. `aira top` is handled HERE, before project discovery, because it
	// resolves no project: confine state is machine-wide and `confine --list`
	// needs none. Routing it through the scope resolution below would make a
	// machine-wide monitor refuse to start outside an AIRA project — which is
	// most of the directories an operator watching the slice is standing in.
	if verb == "top" {
		if jsonOutput {
			response := core.Response{Code: "E_SELECTOR_INVALID", Error: "option --json is not valid for top", Exit: codes.ExitForCode("E_SELECTOR_INVALID")}
			return render(response, true, stdout, stderr)
		}
		if len(positional) != 0 {
			response := core.Response{Code: "E_SELECTOR_INVALID", Error: "E_SELECTOR_INVALID: top accepts no positional arguments", Exit: codes.ExitForCode("E_SELECTOR_INVALID")}
			return render(response, renderJSON, stdout, stderr)
		}
		dispatcher := injected
		if dispatcher == nil {
			var dispatcherErr error
			dispatcher, dispatcherErr = newDaemonDispatcher(stdin, io.Discard, io.Discard, false)
			if dispatcherErr != nil {
				return render(transportErrorResponse(dispatcherErr), renderJSON, stdout, stderr)
			}
		}
		return runTop(context.Background(), dispatcher, stdin, stdout, stderr)
	}
	if verb == "confine" {
		// AIRA-243. `--help` short-circuits ahead of everything else below: it is
		// neither a management flag nor a launch flag, needs no daemon, no
		// project, and no --json branching, and must work whatever else was also
		// typed alongside it.
		if options["help"] == "true" {
			return runConfineHelpCommand(renderJSON, stdout, stderr)
		}
		// AIRA-22: --status joins --list/--kill as a management form. Unlike those
		// two it is answered LOCALLY rather than through the daemon: it reads a
		// plain filesystem record, and routing it through the daemon would make the
		// survivability verb depend on the component most likely to have been
		// restarted during exactly the long pause it exists to survive.
		status := options["status"] == "true"
		waitSelector := options["wait"]
		// AIRA (admission-counter rebuild) S18.
		dumpPath := options["dump"]
		management := options["list"] == "true" || options["kill"] != "" || options["front"] != "" || options["resize"] != "" || status || waitSelector != "" || options["budget"] == "true" || options["stats"] == "true" || options["sessions"] == "true" || options["trends"] == "true" || dumpPath != ""
		if jsonOutput && !management {
			response := core.Response{Code: "E_CONFINE_ARGUMENT_INVALID", Error: "E_CONFINE_ARGUMENT_INVALID: option --json is not valid for confine", Exit: codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")}
			return renderConfineRefusal(args, response, true, stdout, stderr)
		}
		if status {
			return runConfineStatusCommand(context.Background(), options, renderJSON, stdout, stderr)
		}
		if waitSelector != "" {
			return runConfineWaitCommand(context.Background(), options, renderJSON, stdout, stderr, injected)
		}
		// --dump writes a LOCAL FILE (the caller's own filesystem), which is not
		// something the generic render()-based runConfineManagementCommand does
		// for any other management flag, so it gets its own command function.
		if dumpPath != "" {
			return runConfineDumpCommand(context.Background(), options, dumpPath, renderJSON, stdout, stderr, injected)
		}
		if management {
			return runConfineManagementCommand(context.Background(), options, renderJSON, stdout, stderr, injected)
		}
		return runConfineCommand(context.Background(), positional, options, stdin, stdout, stderr)
	}
	if verb == "confine-reserve" {
		if jsonOutput {
			response := core.Response{Code: "E_CONFINE_ARGUMENT_INVALID", Error: "E_CONFINE_ARGUMENT_INVALID: option --json is not valid for confine-reserve", Exit: codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")}
			return render(response, true, stdout, stderr)
		}
		return runConfineReserveCommand(context.Background(), options, stdin, stdout, stderr)
	}
	// AIRA-185. `drain` and its internal placeholder are handled HERE, beside
	// confine and before project discovery, for the same reason `top` is: a drain
	// is machine-wide slice work that resolves no project, and routing it through
	// the scope resolution below would make it refuse to start in most of the
	// directories an operator deploying from is standing in.
	if verb == "drain" {
		if jsonOutput {
			response := core.Response{Code: "E_CONFINE_ARGUMENT_INVALID", Error: "E_CONFINE_ARGUMENT_INVALID: option --json is not valid for drain", Exit: codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")}
			return render(response, true, stdout, stderr)
		}
		return runDrainCommand(context.Background(), positional, options, stdin, stdout, stderr)
	}
	if verb == "drain-hold" {
		if jsonOutput {
			response := core.Response{Code: "E_CONFINE_ARGUMENT_INVALID", Error: "E_CONFINE_ARGUMENT_INVALID: option --json is not valid for drain-hold", Exit: codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")}
			return render(response, true, stdout, stderr)
		}
		return runDrainHoldCommand(stdout)
	}
	if verb == "worker-admit" {
		if jsonOutput {
			// Reported on the structured channel rather than as a rendered
			// JSON error, for the same reason as the parseArgs branch
			// above: stdout belongs to the outcome channel for this verb,
			// and a caller that gets no outcome line falls back
			// unconfined.
			return writeWorkerAdmitOutcome(stdout, stderr, runner.WorkerAdmitOutcome{
				State: runner.WorkerAdmitStateArgumentInvalid, Class: runner.WorkerAdmitClassRequestInvalid,
				Reason: runner.WorkerAdmitReasonArgumentsInvalid,
				Detail: "option --json is not valid for worker-admit",
			}, nil, "E_CONFINE_ARGUMENT_INVALID")
		}
		return runWorkerAdmitCommand(context.Background(), options, stdin, stdout, stderr)
	}
	if verb == "worker-admit-broker" {
		if jsonOutput {
			_, _ = fmt.Fprintln(stderr, "E_CONFINE_ARGUMENT_INVALID: option --json is not valid for worker-admit-broker")
			return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
		}
		return runWorkerAdmitBrokerCommand(context.Background(), options, stdin, stdout, stderr)
	}
	if verb == "confine-report" {
		if jsonOutput {
			_, _ = fmt.Fprintln(stderr, "E_CONFINE_ARGUMENT_INVALID: option --json is not valid for confine-report")
			return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
		}
		return runConfineReportCommand(context.Background(), options, stderr)
	}
	// AIRA-293. `confine --help` lists "confine-status" (confineHelpVerbs) and the
	// four sibling management verbs each have a hyphenated spelling that works
	// (AIRA-201's both-spellings discipline), so this one must too. parseArgs hands
	// its argv to parseConfineManagementArgs as `--status <argv>`, the SAME parser
	// `confine --status` uses, and the options go to the SAME
	// runConfineStatusCommand, so the two spellings share every validation (empty,
	// duplicate and inline `--owner=`, unknown options, --slice, the owner identity
	// check) and every refusal text because there is one code path, not two copies.
	if verb == "confine-status" {
		return runConfineStatusCommand(context.Background(), options, renderJSON, stdout, stderr)
	}
	if verb == "confine-list" || verb == "confine-kill" || verb == "confine-front" || verb == "confine-resize" || verb == "confine-budget" || verb == "confine-stats" || verb == "confine-session-tier" || verb == "confine-sessions" || verb == "confine-trends" {
		request, requestErr := buildRequest(verb, positional, options)
		if requestErr != nil {
			code := store.ErrorCode(requestErr)
			if code == "E_INTERNAL" {
				code = "E_CONFINE_ARGUMENT_INVALID"
			}
			return renderConfineManagement(core.Response{Code: code, Error: requestErr.Error(), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
		}
		owner, ownerErr := resolveConfineOwner(context.Background(), options["owner"])
		if ownerErr != nil {
			return renderConfineManagement(core.Response{Code: "E_CONFINE_ARGUMENT_INVALID", Error: "E_CONFINE_ARGUMENT_INVALID: --owner: " + ownerErr.Error(), Exit: codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")}, renderJSON, stdout, stderr)
		}
		request.Args["owner"] = owner
		if verb == "confine-stats" {
			applyDefaultConfineStatsRepo(request.Args, options)
		}
		return dispatchConfineManagementRequest(context.Background(), request, renderJSON, stdout, stderr, injected)
	}
	// AIRA (admission-counter rebuild) S18. The hyphenated spelling of
	// `confine --dump <file>`, on the SAME two-spellings-must-both-work
	// discipline AIRA-201 pinned for confine-budget
	// (TestBothConfineBudgetSpellingsReachTheManagementDispatch): buildRequest
	// has no "confine-dump" case (it is not a generic management verb -- it
	// writes a local file, unlike list/kill/budget), so this is handled
	// directly rather than through the generic buildRequest+dispatchConfineManagementRequest
	// pair above.
	if verb == "confine-dump" {
		dumpPath := options["dump"]
		if dumpPath == "" {
			return renderConfineManagement(core.Response{Code: "E_CONFINE_ARGUMENT_INVALID", Error: "E_CONFINE_ARGUMENT_INVALID: confine-dump requires --dump <file>", Exit: codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")}, renderJSON, stdout, stderr)
		}
		return runConfineDumpCommand(context.Background(), options, dumpPath, renderJSON, stdout, stderr, injected)
	}
	// AIRA-196. Handled HERE, beside the rest of the confine family and BEFORE
	// project discovery, for the reason the family shares: a detached confine job
	// is machine-wide and resolves no project, so routing these through scope
	// resolution below would make them refuse to run in most directories an
	// operator is standing in when they want to read a running gate's log.
	if verb == "confine-log" || verb == "confine-input" {
		request, requestErr := buildRequest(verb, positional, options)
		if requestErr != nil {
			code := store.ErrorCode(requestErr)
			if code == "E_INTERNAL" {
				code = "E_CONFINE_ARGUMENT_INVALID"
			}
			return render(core.Response{Code: code, Error: requestErr.Error(), Exit: codes.ExitForCode(code)}, jsonOutput, stdout, stderr)
		}
		owner, ownerErr := resolveConfineOwner(context.Background(), options["owner"])
		if ownerErr != nil {
			return render(core.Response{Code: "E_CONFINE_ARGUMENT_INVALID", Error: "E_CONFINE_ARGUMENT_INVALID: --owner: " + ownerErr.Error(), Exit: codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")}, jsonOutput, stdout, stderr)
		}
		request.Args["owner"] = owner
		return dispatchConfineJobIORequest(context.Background(), request, jsonOutput, stdin, stdout, stderr, injected)
	}
	if verb == "eject" {
		request, requestErr := buildRequest(verb, positional, options)
		if requestErr != nil {
			code := store.ErrorCode(requestErr)
			return render(core.Response{Code: code, Error: requestErr.Error(), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
		}
		if request.Args["project"] == "" && request.Args["prefix"] == "" {
			project, discoverErr := app.Discover(context.Background(), scopeDir)
			if discoverErr != nil {
				return render(core.Response{Code: "E_NO_PROJECT", Error: "E_NO_PROJECT: no selector and no current .aira/config", Exit: codes.ExitForCode("E_NO_PROJECT")}, renderJSON, stdout, stderr)
			}
			request.Args["project"] = project.ProjectID
		}
		dispatcher := injected
		if dispatcher == nil {
			dispatcher, err = newDaemonDispatcher(stdin, stdout, stderr, renderJSON)
			if err != nil {
				return render(transportErrorResponse(err), renderJSON, stdout, stderr)
			}
		}
		return render(dispatcher.Dispatch(context.Background(), daemon.WorktreeScope{}, request), renderJSON, stdout, stderr)
	}

	if verb == "init" {
		requestArgs := map[string]any{}
		if value := options["project"]; value != "" {
			requestArgs["project"] = value
		}
		if value := options["prefixes"]; value != "" {
			requestArgs["prefixes"] = splitComma(value)
		}
		if value := options["id-prefix"]; value != "" {
			requestArgs["id_prefix"] = value
		}
		paths, pathErr := daemon.PathsFromEnv()
		if pathErr != nil {
			return render(transportErrorResponse(pathErr), renderJSON, stdout, stderr)
		}
		project, discoverErr := app.DiscoverBootstrap(context.Background(), scopeDir)
		if discoverErr != nil {
			code := store.ErrorCode(discoverErr)
			return render(core.Response{Code: code, Error: discoverErr.Error(), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
		}
		dispatcher := injected
		if dispatcher == nil {
			dispatcher, err = newDaemonDispatcher(stdin, stdout, stderr, renderJSON)
			if err != nil {
				return render(transportErrorResponse(err), renderJSON, stdout, stderr)
			}
		}
		response := dispatcher.Dispatch(context.Background(), bootstrapScope(project, paths), core.Request{Verb: "init", Args: requestArgs})
		relativiseInitResponse(&response, scopeDir)
		return render(response, renderJSON, stdout, stderr)
	}

	request, err := buildRequest(verb, positional, options)
	if err != nil {
		code := store.ErrorCode(err)
		if code == "E_INTERNAL" {
			code = "E_SELECTOR_INVALID"
		}
		return render(core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
	}
	if verb == "test-report" && len(positional) > 0 && strings.EqualFold(positional[0], "add") {
		path := "-"
		if len(positional) == 2 {
			path = positional[1]
		}
		var data []byte
		if path == "-" {
			data, err = io.ReadAll(stdin)
		} else {
			data, err = os.ReadFile(path)
		}
		if err != nil {
			code := "E_TESTREPORT_INVALID"
			return render(core.Response{Code: code, Error: fmt.Sprintf("%s: %v", code, err), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
		}
		request.Args["raw"] = data
	}
	if verb == "spend" && len(positional) > 0 && strings.EqualFold(positional[0], "add") {
		bucketValues := splitOptionList(options["bucket"])
		usageFile := options["usage-file"]
		if usageFile != "" && len(bucketValues) > 0 {
			code := store.ErrorCode(fmt.Errorf("%s: --usage-file and --bucket are mutually exclusive", domain.ComputeCodeInvalid))
			return render(core.Response{Code: code, Error: fmt.Sprintf("%s: --usage-file and --bucket are mutually exclusive", code), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
		}
		var data []byte
		if usageFile != "" {
			data, err = os.ReadFile(usageFile)
		} else {
			data, err = io.ReadAll(stdin)
		}
		if err != nil {
			code := domain.ComputeCodeInvalid
			return render(core.Response{Code: code, Error: fmt.Sprintf("%s: %v", code, err), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
		}
		if len(bucketValues) > 0 {
			if strings.TrimSpace(string(data)) != "" {
				code := domain.ComputeCodeInvalid
				return render(core.Response{Code: code, Error: code + ": payload and --bucket are mutually exclusive", Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
			}
			request.Args["bucket"] = bucketValues
		} else {
			request.Args["raw"] = data
		}
	}
	if err := prepareImportContent(&request); err != nil {
		code := store.ErrorCode(err)
		return render(core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
	}
	// covers: AIRA-403 (O1, O3, N4) — discover config once per call and reuse
	// the discovered project when building WorktreeScope below. On a schema-2
	// project, refuse guarded verbs before daemon.PathsFromEnv so unset
	// HOME/XDG_STATE_HOME still returns E_ENTRY_UNSUPPORTED (exit 2) instead of
	// E_DAEMON_UNAVAILABLE (exit 4), and pass store.dir so grep refusals print
	// the configured store directory.
	if !discovered {
		discoveredProject, discoverErr = app.DiscoverConfig(context.Background(), scopeDir)
		discovered = true
	}
	if discoverErr == nil && discoveredProject.Config.Schema == 2 {
		storeDir := ""
		if discoveredProject.Config.Store != nil {
			storeDir = discoveredProject.Config.Store.Dir
		}
		if message, refused := entry.Guard(core.CanonicalVerb(request.Verb), request.Args, storeDir); refused {
			return render(core.Response{
				Code:  entry.CodeUnsupported,
				Error: entry.CodeUnsupported + ": " + message,
				Exit:  codes.ExitForCode(entry.CodeUnsupported),
			}, renderJSON, stdout, stderr)
		}
	}
	paths, err := daemon.PathsFromEnv()
	if err != nil {
		return render(transportErrorResponse(err), renderJSON, stdout, stderr)
	}
	// AIRA-252 Increment 2. `aira board` hybridises its scope BEFORE the shared
	// scope error abort below: inside an aira project it opens that project's
	// kanban; a plain git repo with no .aira/config (E_CONFIG_MISSING) or a
	// non-repo (E_NOT_PROJECT) opens the all-projects overview instead of erroring.
	// E_CONFIG_INVALID stays a hard error — a broken config is not "no project".
	// --json was refused at the top; board's request is unused (no stamping needed).
	if verb == "board" {
		var boardScope daemon.WorktreeScope
		scopeErr := discoverErr
		if scopeErr == nil {
			boardScope, scopeErr = daemon.ScopeFromProject(discoveredProject, paths)
		}
		startOverview := false
		if scopeErr != nil {
			switch store.ErrorCode(scopeErr) {
			case "E_NOT_PROJECT", "E_CONFIG_MISSING":
				startOverview = true
			default:
				code := store.ErrorCode(scopeErr)
				return render(core.Response{Code: code, Error: scopeErr.Error(), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
			}
		}
		dispatcher := injected
		if dispatcher == nil {
			dispatcher, err = newDaemonDispatcher(stdin, io.Discard, io.Discard, false)
			if err != nil {
				return render(transportErrorResponse(err), renderJSON, stdout, stderr)
			}
		}
		return runBoard(context.Background(), dispatcher, boardScope, startOverview, stdin, stdout, stderr)
	}
	if discoverErr != nil {
		code := store.ErrorCode(discoverErr)
		return render(core.Response{Code: code, Error: discoverErr.Error(), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
	}
	scope, err := daemon.ScopeFromProject(discoveredProject, paths)
	if err != nil {
		code := store.ErrorCode(err)
		return render(core.Response{Code: code, Error: err.Error(), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
	}
	// AIRA-176. Identity is stamped from the RESOLVED SCOPE ROOT, not the process
	// cwd, so `--dir` and MCP's scope override both attribute a binding to the
	// checkout actually being registered.
	if ownerErr := stampWorktreeOwner(context.Background(), scope, &request); ownerErr != nil {
		code := store.ErrorCode(ownerErr)
		return render(core.Response{Code: code, Error: ownerErr.Error(), Exit: codes.ExitForCode(code)}, renderJSON, stdout, stderr)
	}
	if verb == "tui" {
		dispatcher := injected
		var executeDispatcher Dispatcher
		if dispatcher == nil {
			dispatcher, err = newDaemonDispatcher(stdin, io.Discard, io.Discard, false)
			if err != nil {
				return render(transportErrorResponse(err), renderJSON, stdout, stderr)
			}
			executeDispatcher, err = newDaemonDispatcher(stdin, stdout, stderr, false)
			if err != nil {
				return render(transportErrorResponse(err), renderJSON, stdout, stderr)
			}
		}
		return runTUI(context.Background(), dispatcher, executeDispatcher, scope, stdin, stdout, stderr)
	}
	faceStdout := &lineTrackingWriter{w: stdout}
	dispatcher := injected
	if dispatcher == nil {
		// The dispatcher's own jsonOutput field controls git's live output
		// streaming (captured-for-JSON vs streamed-raw), which must stay tied
		// to the EXPLICIT --json flag rather than the TTY-aware default.
		dispatcher, err = newDaemonDispatcher(stdin, faceStdout, stderr, jsonOutput)
		if err != nil {
			return render(transportErrorResponse(err), renderJSON, stdout, stderr)
		}
	} else if local, ok := dispatcher.(*inProcessDispatcher); ok {
		local.stdin, local.stdout, local.diagnostics, local.jsonOutput = stdin, faceStdout, stderr, jsonOutput
	}
	if verb == "watch" {
		watchCtx, stopWatch := signal.NotifyContext(context.Background(), syscall.SIGINT)
		defer stopWatch()
		return runWatchLoop(watchCtx, dispatcher, scope, request, jsonOutput, stdout, stderr)
	}
	wantShowMessages := false
	if verb == "show" || verb == "get" {
		if v, ok := request.Args["messages"].(bool); ok {
			wantShowMessages = v
		}
		delete(request.Args, "messages")
	}
	response := dispatcher.Dispatch(context.Background(), scope, request)
	if (verb == "show" || verb == "get") && response.OK {
		attachShowBoardMessages(context.Background(), dispatcher, &response, wantShowMessages, options["fields"])
	}
	if verb == "git" && !renderJSON && response.OK && faceStdout.needsSeparator() {
		_, _ = io.WriteString(stdout, "\n")
	}
	return render(response, renderJSON, stdout, stderr)
}

func removeJSON(argv []string) ([]string, bool) {
	result := make([]string, 0, len(argv))
	jsonOutput := false
	end := len(argv)
	carvedArgv := len(argv) > 0 && strings.EqualFold(argv[0], "confine")
	if carvedArgv {
		for i := 1; i < len(argv); i++ {
			if argv[i] == "--" {
				end = i
				break
			}
		}
	}
	for i, arg := range argv {
		if i >= end {
			result = append(result, arg)
			continue
		}
		if arg == "--json" {
			jsonOutput = true
		} else {
			result = append(result, arg)
		}
	}
	return result, jsonOutput
}

// stdoutIsTerminal reports whether w is the process's own stdout attached to
// a real terminal. This deliberately checks the OUTPUT stream, not stdin: a
// command's rendering decision depends on who is READING its result, and
// this project's own daemon/MCP faces separately read structured input from
// stdin in some paths, so stdin's TTY-ness is a different question entirely
// (AIRA-57). A non-*os.File writer (a buffer, a pipe abstraction in tests)
// is never a terminal.
func stdoutIsTerminal(w io.Writer) bool {
	// A writer may state its own answer (a pty wrapper, a test double standing in
	// for a terminal); the process's own *os.File is asked of the OS.
	if known, ok := w.(interface{ IsTerminal() bool }); ok {
		return known.IsTerminal()
	}
	file, ok := w.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(file.Fd()))
}

// parseArgsOptionTables derives per-verb allowed CLI options and boolean flags
// from core.DispatchDescriptors() once via sync.Once, applying the small set of
// CLI-specific renames/exclusions and non-descriptor CLI verbs.
var (
	parseArgsTablesOnce sync.Once
	cliAllowedOptions   map[string]map[string]bool
	cliBoolOptions      map[string]map[string]bool
)

func parseArgsOptionTables() (map[string]map[string]bool, map[string]map[string]bool) {
	parseArgsTablesOnce.Do(func() {
		allowed := map[string]map[string]bool{
			"tui":   nil,
			"board": nil,
			"top":   nil,
			"git":   {},
			"watch": {"from": true, "from-start": true, "verb": true},
		}
		bools := map[string]map[string]bool{
			"watch": {"from-start": true},
		}
		// CLI options that rename or omit a core descriptor ArgSpec.
		renames := map[string]map[string]string{
			"rant":        {"tags": "tag", "refs": "ref", "idempotency_key": "idem"},
			"test-report": {"env_digest": "config-env"},
		}
		excluded := map[string]map[string]bool{
			"rant":              {"severity_filter": true},
			"worktree-register": {"owner_attested": true},
			"find":              {"line": true, "query": true},
			"test-report":       {"raw": true},
			"spend":             {"raw": true, "query": true},
			"quota":             {"query": true},
			"insights":          {"name": true},
			"link":              {"list": true},
			"confine-input":     {"data": true},
		}
		// Verbs handled by dedicated parsers outside parseArgs' generic loop.
		dedicated := map[string]bool{
			"help": true, "install": true, "confine": true, "confine-reserve": true,
			"confine-status": true, "drain": true, "git": true,
		}
		for _, desc := range core.DispatchDescriptors() {
			if dedicated[desc.Name] {
				continue
			}
			opts := map[string]bool{}
			bopts := map[string]bool{}
			for _, arg := range desc.Args {
				if arg.Name == "subverb" || excluded[desc.Name][arg.Name] {
					continue
				}
				// eject accepts --project in addition to positional [project-id].
				if arg.Positional && !(desc.Name == "eject" && arg.Name == "project") {
					continue
				}
				cliName := strings.ReplaceAll(arg.Name, "_", "-")
				if renamed, ok := renames[desc.Name][arg.Name]; ok {
					cliName = renamed
				}
				opts[cliName] = true
				if arg.Kind == core.ArgKindBool {
					bopts[cliName] = true
				}
			}
			if desc.Name == "confine-dump" {
				opts["dump"] = true
			}
			if desc.Name == "ready" {
				opts["list"] = true
				bopts["list"] = true
			}
			if desc.Name == "show" {
				opts["messages"] = true
				bopts["messages"] = true
			}
			allowed[desc.Name] = opts
			if len(bopts) > 0 {
				bools[desc.Name] = bopts
			}
		}
		// CLI verb aliases share their canonical verb's option and bool sets.
		for alias, canonical := range map[string]string{"new": "create", "get": "show", "ls": "list"} {
			allowed[alias] = allowed[canonical]
			if b, ok := bools[canonical]; ok {
				bools[alias] = b
			}
		}
		cliAllowedOptions = allowed
		cliBoolOptions = bools
	})
	return cliAllowedOptions, cliBoolOptions
}

func cliOptionIsBool(verb, name string) bool {
	if name == "rebuild" || name == "steal" || name == "strict" {
		return true
	}
	_, bools := parseArgsOptionTables()
	return bools[verb][name]
}

func parseArgs(verb string, argv []string) ([]string, map[string]string, error) {
	if verb == "install" {
		return parseInstallDescriptorArgs(argv)
	}
	if verb == "confine" {
		return parseConfineArgs(argv)
	}
	if verb == "confine-reserve" {
		return parseConfineReserveArgs(argv)
	}
	if verb == "confine-status" {
		return parseConfineStatusSpellingArgs(argv)
	}
	if verb == "drain" {
		return parseDrainArgs(argv)
	}
	if verb == "drain-hold" {
		return parseDrainHoldArgs(argv)
	}
	if verb == "worker-admit" {
		return parseWorkerAdmitArgs(argv)
	}
	if verb == "worker-admit-broker" {
		return parseWorkerAdmitBrokerArgs(argv)
	}
	if verb == "confine-report" {
		return parseConfineReportArgs(argv)
	}
	if verb == "git" {
		return parseGitArgs(argv)
	}
	options := map[string]string{}
	var positional []string
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "-h" {
			// A POSITIONAL position (a value is consumed with its option below and
			// never reaches here), so `create T --body -h` keeps -h as the body.
			return nil, nil, &helpRequestError{flag: "-h"}
		}
		if !strings.HasPrefix(arg, "--") {
			positional = append(positional, arg)
			continue
		}
		name := strings.TrimPrefix(arg, "--")
		if name == "help" {
			return nil, nil, &helpRequestError{flag: "--help"}
		}
		if cliOptionIsBool(verb, name) {
			options[name] = "true"
			continue
		}
		if flag, _, _ := strings.Cut(arg, "="); isListingFlag(flag) {
			return nil, nil, fmt.Errorf("E_SELECTOR_INVALID: option %s is not valid for %s: it prints no list of rows", flag, verb)
		}
		if i+1 >= len(argv) || strings.HasPrefix(argv[i+1], "--") {
			return nil, nil, fmt.Errorf("E_SELECTOR_INVALID: option --%s requires a value", name)
		}
		i++
		if name == "label" && verb != "confine" {
			if options["labels"] != "" {
				options["labels"] += ","
			}
			options["labels"] += argv[i]
		} else if name == "prefix" && verb == "init" {
			if options["prefixes"] != "" {
				options["prefixes"] += ","
			}
			options["prefixes"] += argv[i]
		} else if name == "fields" {
			if options["fields"] != "" {
				options["fields"] += ","
			}
			options["fields"] += argv[i]
		} else if (name == "config-env" && verb == "test-report") || (name == "bucket" && verb == "spend") || (verb == "rant" && (name == "tag" || name == "ref")) || (verb == "import" && name == "allocated-max") {
			options[name] = appendDelimited(options[name], argv[i])
		} else {
			options[name] = argv[i]
		}
	}
	allowed, _ := parseArgsOptionTables()
	// Sorted, so which bad option is named does not depend on map order.
	for _, name := range sortedKeys(options) {
		if !allowed[verb][name] {
			// The suggestion is drawn from the verb's own allowed set, so it can
			// never name an option this parser would refuse (AIRA-211).
			return nil, nil, fmt.Errorf("E_SELECTOR_INVALID: option --%s is not valid for %s%s", name, verb, optionDidYouMean(name, sortedKeys(allowed[verb])))
		}
	}
	return positional, options, nil
}

// parseConfineStatusSpellingArgs is parseArgs' arm for the hyphenated
// `confine-status` (AIRA-293): the argument list is `confine --status <argv>`
// handed to parseConfineManagementArgs, so both spellings are one parser. A bare
// `-h`/`--help` is still the verb's own help request, as for every other verb.
func parseConfineStatusSpellingArgs(argv []string) ([]string, map[string]string, error) {
	for i := 0; i < len(argv); i++ {
		switch argv[i] {
		case "-h":
			return nil, nil, &helpRequestError{flag: "-h"}
		case "--help":
			return nil, nil, &helpRequestError{flag: "--help"}
		case "--owner":
			// The next token is --owner's value even when it reads as a help flag.
			if i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "--") {
				i++
			}
		}
	}
	return parseConfineManagementArgs(append([]string{"--status"}, argv...))
}

func parseInstallDescriptorArgs(argv []string) ([]string, map[string]string, error) {
	options := map[string]string{}
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if !strings.HasPrefix(arg, "--") {
			return nil, nil, fmt.Errorf("E_INSTALL_ARGUMENT_INVALID: unexpected argument %q", arg)
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		if _, exists := options[name]; exists {
			return nil, nil, fmt.Errorf("E_INSTALL_ARGUMENT_INVALID: option --%s may occur once", name)
		}
		switch name {
		case "allow-overcommit", "dry-run", "status", "ci":
			if hasValue {
				return nil, nil, fmt.Errorf("E_INSTALL_ARGUMENT_INVALID: option --%s does not take a value", name)
			}
			options[name] = "true"
		case "claude-usage-mod":
			// AIRA-284. Bare installs the mod, =off removes it; nothing else.
			if hasValue && value != "off" {
				return nil, nil, fmt.Errorf("E_INSTALL_ARGUMENT_INVALID: option --%s takes no value, or =off", name)
			}
			options[name] = "true"
			if hasValue {
				options[name] = value
			}
		case "board-hooks":
			if !hasValue {
				options[name] = "true"
			} else {
				if err := validateInstallBoardHooksArg(value); err != nil {
					return nil, nil, err
				}
				options[name] = value
			}
		case "board-wake":
			if value != "on" && value != "off" {
				return nil, nil, fmt.Errorf("E_INSTALL_ARGUMENT_INVALID: option --%s takes =on or =off", name)
			}
			options[name] = value
		case "memory-max", "memory-high", "watchdog", "watchdog-interval", "slice-ceiling", "cpu-slots-per-core", "pin-charge", "pin-charge-factor", "small-lane", "small-lane-job-max", "register-project":
			if !hasValue {
				if i+1 >= len(argv) || strings.HasPrefix(argv[i+1], "--") {
					return nil, nil, fmt.Errorf("E_INSTALL_ARGUMENT_INVALID: option --%s requires a value", name)
				}
				i++
				value = argv[i]
			}
			if value == "" {
				return nil, nil, fmt.Errorf("E_INSTALL_ARGUMENT_INVALID: option --%s requires a value", name)
			}
			options[name] = value
		default:
			return nil, nil, fmt.Errorf("E_INSTALL_ARGUMENT_INVALID: option --%s is not valid for install", name)
		}
	}
	return nil, options, nil
}

func validateInstallBoardHooksArg(value string) error {
	if value == "" {
		return fmt.Errorf("E_INSTALL_ARGUMENT_INVALID: option --board-hooks takes no value, =all, =off, or a comma-separated list of claude,agy,codex,opencode")
	}
	if value == "all" || value == "off" {
		return nil
	}
	for _, part := range strings.Split(value, ",") {
		switch strings.TrimSpace(part) {
		case "claude", "agy", "codex", "opencode":
		default:
			return fmt.Errorf("E_INSTALL_ARGUMENT_INVALID: option --board-hooks=%q contains invalid harness %q; expected all, off, or claude,agy,codex,opencode", value, part)
		}
	}
	return nil
}

// summaryFileAbsolutePath makes a --summary-file path absolute WITHOUT
// cleaning it. A relative path is joined onto the PHYSICAL cwd (getcwd(2), not
// $PWD) and every `..` is left for the kernel to resolve at open time, which is
// exactly what the shell's `>>` does; filepath.Abs / filepath.Join clean `..` as
// text against the logical $PWD and can name a different file. An absolute path
// is passed through untouched. covers: AIRA-281
func summaryFileAbsolutePath(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	cwd, err := syscall.Getwd()
	if err != nil {
		return "", err
	}
	return strings.TrimRight(cwd, "/") + "/" + path, nil
}

func parseConfineArgs(argv []string) ([]string, map[string]string, error) {
	options := map[string]string{}
	delimiter := -1
	for i, arg := range argv {
		if arg == "--" {
			delimiter = i
			break
		}
	}
	if delimiter < 0 {
		return parseConfineManagementArgs(argv)
	}
	for i := 0; i < delimiter; i++ {
		arg := argv[i]
		if !strings.HasPrefix(arg, "--") || arg == "--" {
			return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: confine options must precede the launch delimiter")
		}
		name := strings.TrimPrefix(arg, "--")
		// AIRA-101 adds --exclusive here, in the VALUELESS branch and only in the
		// launch form. parseConfineManagementArgs keeps rejecting it, so `aira
		// confine --exclusive` with no `--` argv is an argument error rather than a
		// silently ignored no-op on a --list/--kill invocation.
		//
		// AIRA-182 moved both branches' vocabularies out to
		// confineLaunchValuelessOptions / confineLaunchValuedOptions so the
		// did-you-mean suggestion below reads the SAME list this check reads. The
		// membership tests are otherwise exactly what they were. AIRA-196 adds
		// --stdin-connect to the valueless list there; it is refused below unless
		// --detach is also present.
		if confineLaunchOptionValueless(name) {
			if _, exists := options[name]; exists {
				return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s may occur once", name)
			}
			options[name] = "true"
			continue
		}
		// AIRA-138 adds --timeout and --cpu-timeout here, in the VALUED branch and
		// only in the launch form. parseConfineManagementArgs keeps rejecting them,
		// so `aira confine --timeout 5m --list` is an argument error rather than a
		// silently ignored no-op — the same discipline --exclusive already follows.
		if !confineLaunchOptionTakesValue(name) {
			// AIRA-182. The suggestion is APPENDED to the unchanged refusal — same
			// code, same sentence — and is empty whenever nothing in the vocabulary
			// is close enough to name honestly.
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s is not valid for confine%s",
				name, optionDidYouMean(name, confineLaunchOptionNames()))
		}
		if i+1 >= delimiter || strings.HasPrefix(argv[i+1], "--") {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s requires a value", name)
		}
		if _, exists := options[name]; exists {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s may occur once", name)
		}
		i++
		options[name] = argv[i]
	}
	target := append([]string(nil), argv[delimiter+1:]...)
	if len(target) == 0 || target[0] == "" {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: confine target argv is empty")
	}
	// AIRA-196. --stdin-connect is meaningful ONLY when detached: a foreground
	// confine already passes the caller's own stdin straight through, so there is
	// nothing for a socket to add and accepting the flag there would be a request
	// silently discarded. Refused here, synchronously, rather than ignored.
	if options["stdin-connect"] == "true" && options["detach"] != "true" {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --stdin-connect requires --detach; a foreground confine already reads the caller's own stdin")
	}
	if options["allow-services"] == "true" && options["exclusive"] != "true" {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --allow-services requires --exclusive")
	}
	if options["retry-on-oom"] == "true" && options["detach"] == "true" {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --retry-on-oom cannot be combined with --detach")
	}
	// AIRA-281. --summary-file takes a real path (an empty string would otherwise
	// pass the generic "requires a value" check, which only rejects a following
	// option), and --summary-tree-hash is meaningful only with a file to carry it,
	// the same requires-pattern as --stdin-connect above. The hash is validated here
	// by the SAME function the runner funnel calls, so a bad value is refused
	// synchronously and the two can never accept different languages.
	if raw, present := options["summary-file"]; present && raw == "" {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --summary-file requires a non-empty path")
	}
	if raw, present := options["summary-tree-hash"]; present {
		if _, hasFile := options["summary-file"]; !hasFile {
			return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --summary-tree-hash requires --summary-file")
		}
		if err := runner.ValidateConfineSummaryTreeHash(raw); err != nil {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: %w", err)
		}
	}
	// AIRA-340. --priority is exactly `high` or `normal`, refused synchronously
	// otherwise: an unknown word must never be read as normal (a priority asked
	// for and silently not given) nor as high.
	if raw, present := options["priority"]; present && raw != runner.ConfinePriorityHigh && raw != runner.ConfinePriorityNormal {
		return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --priority must be %s or %s, not %q", runner.ConfinePriorityHigh, runner.ConfinePriorityNormal, raw)
	}
	if _, _, err := parseScopeMemoryOptions(options, "E_CONFINE_ARGUMENT_INVALID"); err != nil {
		return nil, nil, err
	}
	if raw, present := options["memory-reserve"]; present {
		value, err := runner.ParseMemorySize(raw)
		if err != nil || value < 1<<20 {
			if err == nil {
				err = errors.New("must be at least 1MiB")
			}
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --memory-reserve: %w", err)
		}
	}
	// AIRA-138. Both job bounds are validated SYNCHRONOUSLY here, so the caller
	// learns before any daemon round trip. A zero or negative value is an argument
	// error and never "no bound": a bound the operator asked for and silently did
	// not get is a fake pass.
	for _, name := range []string{"timeout", "cpu-timeout"} {
		raw, present := options[name]
		if !present {
			continue
		}
		if _, err := parseConfineJobBound(raw); err != nil {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --%s: %w", name, err)
		}
	}
	if raw, present := options["cpus"]; present {
		if _, err := parseConfineCPUs(raw); err != nil {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --cpus: %w", err)
		}
	}
	for _, attr := range []string{"label", "ticket", "phase"} {
		if raw, present := options[attr]; present {
			if err := runner.ValidateConfineAttributionValue(attr, raw); err != nil {
				return nil, nil, err
			}
		}
	}
	return target, options, nil
}

// parseConfineJobBound parses one --timeout/--cpu-timeout value. It is the ONE
// definition of what those options accept, shared by the parse-time refusal and
// the request transcription, so the two cannot drift into accepting different
// languages (AIRA-138).
func parseConfineJobBound(raw string) (time.Duration, error) {
	value, err := time.ParseDuration(raw)
	if err != nil {
		return 0, err
	}
	if value <= 0 {
		return 0, errors.New("must be positive")
	}
	return value, nil
}

func parseConfineCPUs(raw string) (int64, error) {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.HasPrefix(raw, "+") {
		return 0, errors.New("must be a non-negative integer")
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < 0 {
		return 0, errors.New("must be a non-negative integer")
	}
	return value, nil
}

// resolveConfineRetryOnOOM resolves --retry-on-oom with AIRA_CONFINE_RETRY_ON_OOM
// fallback (accepting 1/true/0/false; flag wins over env; invalid env values
// fail with E_CONFINE_ARGUMENT_INVALID).
func resolveConfineRetryOnOOM(flagSet bool, lookupEnv func(string) (string, bool)) (bool, error) {
	if flagSet {
		return true, nil
	}
	raw, set := lookupEnv(runner.ConfineRetryOnOOMEnv)
	switch {
	case !set:
		return false, nil
	case raw == "1" || raw == "true":
		return true, nil
	case raw == "0" || raw == "false":
		return false, nil
	case raw != "" && strings.TrimSpace(raw) == "":
		return false, nil
	}
	return false, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: %s must be 1, true, 0, or false, not %q (unset it, or pass --retry-on-oom, which wins over it)",
		runner.ConfineRetryOnOOMEnv, raw)
}

// drainWaitOperation is the ONE spelling of `aira drain`'s only public
// operation, taken from the dispatch table rather than restated here so the
// generated help can never advertise an operation this parser rejects.
const drainWaitOperation = core.DrainWaitOperation

// drainHoldName is the confine scope NAME every drain hold launches under. It
// is fixed rather than caller-chosen because the name is what `confine --kill`
// selects on and what the scope id embeds, and a drain's human-readable purpose
// travels in --reason instead — Name could not carry it in any case
// (ValidateConfineIdentity rejects spaces and colons, and the daemon requires
// the name to match the scope id).
const drainHoldName = "drain"

// parseDrainArgs parses `aira drain wait [--timeout D] [--reason TEXT]` (AIRA-185).
//
// It is its own parser, like confine's, for one reason: the generic parseArgs
// loop treats any non-`--` token as a positional and would silently accept
// `aira drain nonsense`. A drain holds up every other session on this machine,
// so an operation this parser does not recognise is refused by name rather than
// guessed at.
func parseDrainArgs(argv []string) ([]string, map[string]string, error) {
	options := map[string]string{}
	var positional []string
	for index := 0; index < len(argv); index++ {
		arg := argv[index]
		if !strings.HasPrefix(arg, "--") {
			positional = append(positional, arg)
			continue
		}
		name := strings.TrimPrefix(arg, "--")
		if name != "timeout" && name != "reason" {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s is not valid for drain", name)
		}
		if _, exists := options[name]; exists {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s may occur once", name)
		}
		// --reason takes free text, which may legitimately begin with "--"
		// ("--force was needed"), so only the DURATION options refuse a value that
		// looks like another flag. The bound is still that a value must exist.
		if index+1 >= len(argv) {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s requires a value", name)
		}
		if name != "reason" && strings.HasPrefix(argv[index+1], "--") {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s requires a value", name)
		}
		index++
		options[name] = argv[index]
	}
	if len(positional) != 1 || positional[0] != drainWaitOperation {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: drain requires exactly one operation, and the only one is `wait`, e.g. aira drain wait --reason \"deploy\"")
	}
	// Both bounds are validated SYNCHRONOUSLY, before any daemon round trip,
	// through the SAME helper confine's own --timeout uses, so the two verbs
	// cannot drift into accepting different duration languages.
	if raw, present := options["timeout"]; present {
		if _, err := parseConfineJobBound(raw); err != nil {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --timeout: %w", err)
		}
	}
	if raw, present := options["reason"]; present {
		if strings.TrimSpace(raw) == "" {
			return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --reason requires text; omit the flag to hold with no stated reason")
		}
	}
	return positional, options, nil
}

// parseDrainHoldArgs parses the INTERNAL placeholder verb `aira drain-hold`,
// which takes nothing. It is the process `aira drain wait` launches inside the
// confine scope, never something an operator runs directly, so every argument is
// refused rather than ignored.
func parseDrainHoldArgs(argv []string) ([]string, map[string]string, error) {
	if len(argv) != 0 {
		return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: drain-hold takes no arguments (got %q)", argv[0])
	}
	return nil, map[string]string{}, nil
}

func parseConfineReserveArgs(argv []string) ([]string, map[string]string, error) {
	options := map[string]string{}
	for index := 0; index < len(argv); index++ {
		arg := argv[index]
		if !strings.HasPrefix(arg, "--") || arg == "--" {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: unexpected confine-reserve argument %q", arg)
		}
		name := strings.TrimPrefix(arg, "--")
		if _, exists := options[name]; exists {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s may occur once", name)
		}
		if name == "pinned" {
			options[name] = "true"
			continue
		}
		if name != "bytes" && name != "signature" && name != "slice" && name != "max-wait" {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s is not valid for confine-reserve", name)
		}
		if index+1 >= len(argv) || strings.HasPrefix(argv[index+1], "--") {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s requires a value", name)
		}
		index++
		options[name] = argv[index]
	}
	if options["pinned"] != "true" || strings.TrimSpace(options["signature"]) == "" || strings.TrimSpace(options["bytes"]) == "" {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: confine-reserve requires --bytes N --pinned --signature S")
	}
	reserve, err := runner.ParseMemorySize(options["bytes"])
	if err != nil || reserve <= 0 {
		if err == nil {
			err = errors.New("must be positive")
		}
		return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --bytes: %w", err)
	}
	if raw := options["max-wait"]; raw != "" {
		wait, waitErr := time.ParseDuration(raw)
		if waitErr != nil || wait <= 0 || wait > 30*time.Minute {
			if waitErr == nil {
				waitErr = errors.New("must be in (0, 30m]")
			}
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --max-wait: %w", waitErr)
		}
	}
	return nil, options, nil
}

func parseWorkerAdmitArgs(argv []string) ([]string, map[string]string, error) {
	options := map[string]string{}
	valid := map[string]bool{"job-id": true, "outer-scope": true, "estimated-bytes": true, "estimated-cpu": true, "signature": true, "max-wait": true, "parent-scope-id": true}
	for i := 0; i < len(argv); i++ {
		name := strings.TrimPrefix(argv[i], "--")
		if !valid[name] {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s is not valid for worker-admit", name)
		}
		if i+1 >= len(argv) || strings.HasPrefix(argv[i+1], "--") {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s requires a value", name)
		}
		i++
		options[name] = argv[i]
	}
	for _, required := range []string{"job-id", "outer-scope", "estimated-bytes", "parent-scope-id"} {
		if _, present := options[required]; !present {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --%s is required for worker-admit", required)
		}
	}
	return nil, options, nil
}

func parseWorkerAdmitBrokerArgs(argv []string) ([]string, map[string]string, error) {
	options := map[string]string{}
	valid := map[string]bool{"job-id": true, "outer-scope": true, "parent-scope-id": true}
	for i := 0; i < len(argv); i++ {
		name := strings.TrimPrefix(argv[i], "--")
		if !valid[name] {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s is not valid for worker-admit-broker", name)
		}
		if i+1 >= len(argv) || strings.HasPrefix(argv[i+1], "--") {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s requires a value", name)
		}
		i++
		options[name] = argv[i]
	}
	return nil, options, nil
}

// parseConfineReportArgs parses the aitest supervisor's ONE end-of-run pool
// sample, sent over the retained `confine-report` verb (S17: this CLI face
// replaces a now-deleted, separately-named CLI relay for the same frame — the
// same wire verb the daemon has always answered
// (internal/daemon/confine_report.go), now named the same on the CLI as on the
// wire instead of through a second, differently-named hop).
//
// CLI-only, like worker-admit, and for the same reason: its caller is the aitest
// supervisor relaying to the daemon, not an agent. It is deliberately not a
// dispatch-table verb — there is nothing an agent would ever ask it, and adding
// an MCP tool for a machine-to-machine report would be surface with no reader.
func parseConfineReportArgs(argv []string) ([]string, map[string]string, error) {
	options := map[string]string{}
	valued := map[string]bool{"kind": true, "repo": true, "signature": true, "peak-rss": true, "anon-peak": true, "budget": true, "budget-basis": true}
	for i := 0; i < len(argv); i++ {
		name := strings.TrimPrefix(argv[i], "--")
		if name == "oom" {
			options["oom"] = "true"
			continue
		}
		if !valued[name] {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s is not valid for confine-report", name)
		}
		// A value may legitimately begin with "--" only if it is a signature,
		// and a pytest argument genuinely can (`--aitest-workers=auto`). So the
		// look-ahead guard that worker-admit uses is deliberately NOT copied
		// here: it would truncate exactly the keys this verb exists to carry.
		if i+1 >= len(argv) {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s requires a value", name)
		}
		i++
		options[name] = argv[i]
	}
	if options["signature"] == "" {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --signature is required for confine-report")
	}
	if (options["budget"] == "") != (options["budget-basis"] == "") {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --budget and --budget-basis must be given together")
	}
	return nil, options, nil
}

// runConfineReportCommand relays one aitest pool sample to the daemon over the
// retained confine-report verb.
func runConfineReportCommand(ctx context.Context, options map[string]string, stderr io.Writer) int {
	kind := string(store.ResourcePeakKindPytestWorker)
	if rawKind := strings.TrimSpace(options["kind"]); rawKind != "" {
		known := false
		for _, candidate := range store.ResourcePeakKinds() {
			if string(candidate) == rawKind {
				kind = rawKind
				known = true
				break
			}
		}
		if !known {
			_, _ = fmt.Fprintf(stderr, "E_CONFINE_ARGUMENT_INVALID: --kind %q is not a known subject kind\n", rawKind)
			return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
		}
	}
	report := runner.ConfinePeakReport{
		Kind: kind,
		// A pytest-worker subject is the pytest command line joined by \x1f, and it is
		// stored (AIRA-418).
		Signature:   strings.Join(runner.RedactArgv(strings.Split(options["signature"], "\x1f")), "\x1f"),
		OOM:         options["oom"] == "true",
		BudgetBasis: options["budget-basis"],
		Repo:        strings.TrimSpace(options["repo"]),
	}
	if raw := options["peak-rss"]; raw != "" {
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || value <= 0 {
			_, _ = fmt.Fprintf(stderr, "E_CONFINE_ARGUMENT_INVALID: --peak-rss must be a positive byte count, got %q\n", raw)
			return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
		}
		report.Peak = &value
	}
	if raw := options["anon-peak"]; raw != "" {
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || value <= 0 {
			_, _ = fmt.Fprintf(stderr, "E_CONFINE_ARGUMENT_INVALID: --anon-peak must be a positive byte count, got %q\n", raw)
			return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
		}
		report.AnonPeak = &value
	}
	if raw := options["budget"]; raw != "" {
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || value <= 0 {
			_, _ = fmt.Fprintf(stderr, "E_CONFINE_ARGUMENT_INVALID: --budget must be a positive byte count, got %q\n", raw)
			return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
		}
		report.Budget = &value
	}
	if report.Budget != nil && runner.ConfineBudgetFamilyOf(report.BudgetBasis) == "" {
		_, _ = fmt.Fprintf(stderr, "E_CONFINE_ARGUMENT_INVALID: --budget-basis %q names no cap:/reserve: family\n", report.BudgetBasis)
		return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
	}
	paths, err := daemon.PathsFromEnv()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "E_CONFINE_UNAVAILABLE: daemon paths unavailable: %v\n", err)
		return codes.ExitForCode("E_CONFINE_UNAVAILABLE")
	}
	reportCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := runner.ReportPeakSample(reportCtx, paths.SocketPath, report); err != nil {
		_, _ = fmt.Fprintf(stderr, "E_CONFINE_UNAVAILABLE: report pool peak: %v\n", err)
		return codes.ExitForCode("E_CONFINE_UNAVAILABLE")
	}
	return 0
}

func parseConfineManagementArgs(argv []string) ([]string, map[string]string, error) {
	options := map[string]string{}
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if !strings.HasPrefix(arg, "--") || arg == "--" {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: unexpected management argument %q", arg)
		}
		name, inline, hasInline := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		if _, exists := options[name]; exists {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s may occur once", name)
		}
		switch name {
		case "detach":
			// Targeted rather than falling through to the generic "requires exactly
			// one of ..." message below: `--detach` is a LAUNCH option, and telling
			// an operator who forgot the delimiter that they must pick a management
			// verb sends them the wrong way entirely.
			return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --detach requires a launch target after --, e.g. aira confine --detach --name gate -- make merge-gate")
		case "help":
			// AIRA-243. `aira confine --help` used to fall through to the "not valid
			// for confine management" refusal below, the same as any other unknown
			// option, leaving no way to discover confine's flags short of reading
			// source. Accepted here and short-circuited immediately after the loop
			// (below), before the exactly-one-management-flag check, so `--help`
			// works alone and is never itself subject to that mutual exclusivity.
			if hasInline {
				return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s does not take a value", name)
			}
			options[name] = "true"
		case "list", "steal", "budget", "stats", "sessions", "trends", "all", "diagnose":
			if hasInline {
				return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s does not take a value", name)
			}
			options[name] = "true"
		case "status":
			// The selector is OPTIONAL: with one, `--status` reports that job; with
			// none it lists the caller's own detached jobs, which is the natural
			// companion to refusing an ambiguous name.
			options["status"] = "true"
			if hasInline {
				if inline == "" {
					return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: option --status requires a value when written as --status=<selector>")
				}
				options["status-selector"] = inline
				continue
			}
			if i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "--") {
				i++
				options["status-selector"] = argv[i]
			}
		// AIRA (admission-counter rebuild) S18. --dump joins kill/slice/owner in
		// the value-required group: the archival target file path.
		// AIRA-312 adds --resize and its required --memory-reserve (the new
		// reserve), which is otherwise a launch option.
		// AIRA-336 adds --budget's selection: --limit, --direction and --grep.
		// AIRA-383 adds --stats's filters: --repo, --session, --command, --ticket, --since, --by.
		case "kill", "front", "resize", "wait", "timeout", "memory-reserve", "slice", "owner", "dump", "limit", "direction", "grep",
			"repo", "session", "command", "ticket", "since", "by":
			value := inline
			if !hasInline {
				if i+1 >= len(argv) || strings.HasPrefix(argv[i+1], "--") {
					return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s requires a value", name)
				}
				i++
				value = argv[i]
			}
			if value == "" {
				return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s requires a value", name)
			}
			options[name] = value
		default:
			if confineLaunchOptionValueless(name) || confineLaunchOptionTakesValue(name) {
				return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --%s is a confine LAUNCH option and requires the -- <cmd> delimiter, e.g. aira confine --%s ... -- <cmd>; it is not valid for confine management (--list/--budget/--stats/--sessions/--trends/--dump/--kill/--front/--resize/--status) on its own (run 'aira confine --help' for the full option list)", name, name)
			}
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: option --%s is not valid for confine management", name)
		}
	}
	// --help stands alone: it never participates in the exactly-one-management-
	// flag selection below, and is honoured regardless of whatever else was also
	// typed alongside it.
	if options["help"] == "true" {
		return nil, options, nil
	}
	list := options["list"] == "true"
	kill := options["kill"] != ""
	front := options["front"] != ""
	resize := options["resize"] != ""
	status := options["status"] == "true"
	wait := options["wait"] != ""
	budget := options["budget"] == "true"
	stats := options["stats"] == "true"
	sessions := options["sessions"] == "true"
	trends := options["trends"] == "true"
	dump := options["dump"] != ""
	selected := 0
	for _, chosen := range []bool{list, kill, front, resize, status, wait, budget, stats, sessions, trends, dump} {
		if chosen {
			selected++
		}
	}
	if _, present := options["memory-reserve"]; present && !resize {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --memory-reserve is a confine LAUNCH option and requires the -- <cmd> delimiter, e.g. aira confine --memory-reserve 4G -- <cmd>; in confine management it is valid only with --resize <selector>")
	}
	if _, present := options["timeout"]; present && !wait {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --timeout is a confine LAUNCH option and requires the -- <cmd> delimiter, e.g. aira confine --timeout 5m -- <cmd>; in confine management it is valid only with --wait <selector>")
	}
	if _, present := options["ticket"]; present && !stats && selected == 0 {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --ticket is a confine LAUNCH option and requires the -- <cmd> delimiter, e.g. aira confine --ticket AIRA-1 -- <cmd>; in confine management it is valid only with --stats")
	}
	if selected == 0 {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: confine requires either a management flag (--list, --budget, --stats, --sessions, --trends, --dump <file>, --kill <selector>, --front <selector>, --resize <selector> --memory-reserve SZ, --status [<selector>], or --wait <selector>) or a launch target after the -- delimiter (e.g. aira confine --memory-reserve 4G -- make test); run 'aira confine --help' for the full option list")
	}
	if selected != 1 {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: confine management requires exactly one of --list, --budget, --stats, --sessions, --trends, --dump <file>, --kill <selector>, --front <selector>, --resize <selector>, --status [<selector>], or --wait <selector>")
	}
	if options["diagnose"] == "true" && !wait {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --diagnose is valid only with --wait")
	}
	if wait {
		if options["slice"] != "" {
			return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --slice is not valid with --wait: a confine wait is keyed by owner and scope selector, not by slice")
		}
		if _, err := runner.ParseConfineWaitTimeout(options["timeout"]); err != nil {
			return nil, nil, err
		}
	}
	if _, present := options["limit"]; present && !budget && !stats {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --limit is valid only with --budget or --stats")
	}
	for _, name := range []string{"direction", "grep"} {
		if _, present := options[name]; present && !budget {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --%s is valid only with --budget", name)
		}
	}
	for _, name := range []string{"repo", "all", "session", "command", "ticket", "by"} {
		if _, present := options[name]; present && !stats {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --%s is valid only with --stats", name)
		}
	}
	if _, present := options["since"]; present && !stats && !sessions && !trends {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --since is valid only with --stats, --sessions or --trends")
	}
	if trends {
		if options["slice"] != "" {
			return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --slice is not valid with --trends: the history is machine-wide")
		}
		if _, err := runner.ParseConfineTrendsWindow(options["since"]); err != nil {
			return nil, nil, err
		}
	}
	if sessions {
		if options["slice"] != "" {
			return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --slice is not valid with --sessions: the run history is machine-wide")
		}
		if _, err := runner.ParseConfineSessionsSince(options["since"], time.Now().UTC()); err != nil {
			return nil, nil, err
		}
	}
	if stats {
		if options["slice"] != "" {
			return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --slice is not valid with --stats: confine_runs is machine-wide; filter with --repo, --all, or --session")
		}
		if _, err := runner.ParseConfineStatsFilter(options["repo"], options["all"] == "true", options["session"], options["command"], options["ticket"], options["since"], options["by"], options["limit"], "", time.Now().UTC()); err != nil {
			return nil, nil, err
		}
	}
	if !kill && !front && !resize && options["steal"] == "true" {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --steal is valid only with --kill, --front or --resize")
	}
	// AIRA-312. --resize names the job and --memory-reserve the new, smaller
	// reserve: --resize is meaningless without the size (the converse is
	// refused above), and the size is validated synchronously by the same
	// parser the daemon applies.
	if resize {
		raw, present := options["memory-reserve"]
		if !present {
			return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --resize requires --memory-reserve SZ, the new (smaller) admission reserve, e.g. aira confine --resize job --memory-reserve 2G")
		}
		if _, err := runner.ParseConfineResizeReserve(raw); err != nil {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --memory-reserve: %w", err)
		}
	}
	// --status reads a durable filesystem record and never touches a cgroup
	// slice, so an accepted-and-ignored --slice would be exactly the silently
	// discarded scope AIRA-82 exists to refuse.
	if status && options["slice"] != "" {
		return nil, nil, errors.New("E_CONFINE_ARGUMENT_INVALID: --slice is not valid with --status: a detached job's record is keyed by owner and scope id, not by slice")
	}
	if owner := options["owner"]; owner != "" {
		if err := runner.ValidateConfineIdentity(owner); err != nil {
			return nil, nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --owner: %w", err)
		}
	}
	return nil, options, nil
}

// confineHelpVerbs is every dispatch-table verb `aira confine --help` prints:
// the launch form itself plus its six management subcommands. Deliberately a
// fixed, named list rather than "every verb whose name starts with confine" —
// confine-reserve/confine-log/confine-input/confine-report are real, separate
// features with their own callers (aitest, a detached job's own handle), not
// part of the two modes AIRA-243 is about.
var confineHelpVerbs = []string{"confine", "confine-list", "confine-budget", "confine-stats", "confine-sessions", "confine-trends", "confine-dump", "confine-kill", "confine-front", "confine-resize", "confine-session-tier", "confine-status"}

// runConfineHelpCommand answers `aira confine --help` when the request reaches
// the parser (e.g. `confine --list --help`); the common spelling is answered by
// the pre-parse. Both use the one renderer, renderVerbHelp, so the confine
// family rows (the launch form plus its six management subcommands, the same
// generated dispatch-table text `aira help` prints) can never drift from it.
func runConfineHelpCommand(renderJSON bool, stdout, stderr io.Writer) int {
	response, found := verbHelpResponse("confine")
	if !found {
		return render(core.HelpResponse(), renderJSON, stdout, stderr)
	}
	return renderVerbHelp(response, renderJSON, stdout, stderr)
}

func runConfineCommand(ctx context.Context, target []string, options map[string]string, stdin io.Reader, stdout, stderr io.Writer) int {
	maximum, high, err := parseScopeMemoryOptions(options, "E_CONFINE_ARGUMENT_INVALID")
	if err != nil {
		return refuseConfineLaunch(stderr, err)
	}
	highPriority, err := runner.ResolveConfinePriority(options["priority"], os.LookupEnv)
	if err != nil {
		return refuseConfineLaunch(stderr, err)
	}
	retryOnOOM, err := resolveConfineRetryOnOOM(options["retry-on-oom"] == "true", os.LookupEnv)
	if err != nil {
		return refuseConfineLaunch(stderr, err)
	}
	if options["detach"] == "true" {
		retryOnOOM = false
	}
	reserveRaw, reservePinned := options["memory-reserve"]
	reserveFromEnv := false
	if !reservePinned {
		reserveRaw = os.Getenv("AIRA_CONFINE_RESERVE")
		reservePinned = reserveRaw != ""
		reserveFromEnv = reservePinned
	}
	var reserve int64
	if reservePinned {
		reserve, err = runner.ParseMemorySize(reserveRaw)
		if err != nil || reserve < 1<<20 {
			if err == nil {
				err = errors.New("must be at least 1MiB")
			}
			return refuseConfineLaunch(stderr, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --memory-reserve: %v", err))
		}
	}
	// AIRA-62: the CLI TRANSCRIBES, it does not resolve. This used to be
	// `if maximum > 0 { reserve, reservePinned = maximum, true }` — unconditional,
	// with no delegate-ram guard, and running after --memory-reserve was parsed.
	// Since this is the only non-test producer of a runner.ConfineRequest, it made
	// the runner's own correct `!DelegateRAM && ScopeMemoryMax > 0` carve-out dead
	// code, so `--delegate-ram --memory-max 32G --memory-reserve 512M` charged the
	// shared ledger 32G rather than the 512M asked for. runner.ResolveConfineReserve
	// is now the single decision site; the non-delegate up-charge lives there and is
	// unchanged.
	// AIRA-138. The CLI TRANSCRIBES both job bounds; parseConfineArgs has already
	// refused anything non-positive or unparseable, and this re-parse goes through
	// the same one helper so the two can never accept different languages.
	var jobTimeout, jobCPUTimeout time.Duration
	for _, bound := range []struct {
		name  string
		value *time.Duration
	}{{"timeout", &jobTimeout}, {"cpu-timeout", &jobCPUTimeout}} {
		raw := options[bound.name]
		if raw == "" {
			continue
		}
		parsed, boundErr := parseConfineJobBound(raw)
		if boundErr != nil {
			return refuseConfineLaunch(stderr, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --%s: %v", bound.name, boundErr))
		}
		*bound.value = parsed
	}
	owner, err := resolveConfineOwner(ctx, options["owner"])
	if err != nil {
		return refuseConfineLaunch(stderr, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --owner: %v", err))
	}
	// AIRA-268. --vram declares the GPU VRAM the job needs; the CLI TRANSCRIBES it
	// (size parser, same language as --memory-max), the daemon gates admission on
	// it. Absent → 0 (not a GPU job, ungated).
	var vramBytes int64
	if raw, present := options["vram"]; present {
		vramBytes, err = runner.ParseMemorySize(raw)
		if err != nil || vramBytes < 1<<20 {
			if err == nil {
				err = errors.New("must be at least 1MiB")
			}
			return refuseConfineLaunch(stderr, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --vram: %v", err))
		}
	}
	var cpusVal int64
	cpusSet := false
	if raw, present := options["cpus"]; present {
		cpusVal, err = parseConfineCPUs(raw)
		if err != nil {
			return refuseConfineLaunch(stderr, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --cpus: %v", err))
		}
		cpusSet = true
	}
	// AIRA-281. The summary path is made absolute HERE, once, so a detached
	// supervisor (whose cwd is not this one) and the foreground path name the same
	// file. The runner refuses a relative path regardless, so the rule does not
	// depend on this transcription being remembered.
	// Never filepath.Abs: it cleans `..` as text against the logical $PWD, which
	// sends the line to a different file than the shell's `>>` would write.
	summaryFile := options["summary-file"]
	if summaryFile != "" {
		absolute, absErr := summaryFileAbsolutePath(summaryFile)
		if absErr != nil {
			_, _ = fmt.Fprintf(stderr, "E_CONFINE_ARGUMENT_INVALID: --summary-file: %v\n", absErr)
			return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
		}
		summaryFile = absolute
	}
	cwd, _ := os.Getwd()
	request := runner.ConfineRequest{
		Slice: options["slice"], Name: options["name"], Argv: append([]string(nil), target...),
		Owner:       owner,
		Cwd:         cwd,
		Label:       options["label"],
		Ticket:      options["ticket"],
		Phase:       options["phase"],
		Quiet:       options["quiet"] == "true",
		SummaryFile: summaryFile, SummaryTreeHash: options["summary-tree-hash"],
		MemoryReserve: reserve, MemoryReservePinned: reservePinned, MemoryReserveFromEnv: reserveFromEnv,
		DelegateRAM:      options["delegate-ram"] == "true",
		Exclusive:        options["exclusive"] == "true",
		Service:          options["service"] == "true",
		AllowServices:    options["allow-services"] == "true",
		RetryOnOOM:       retryOnOOM,
		RequireAdmission: options["require-admission"] == "true",
		FailFast:         options["fail-fast"] == "true",
		// AIRA-196. Transcribed, never inferred: with the flag absent this stays
		// false and the detached job's stdin is /dev/null, exactly as before.
		StdinConnect:   options["stdin-connect"] == "true",
		ScopeMemoryMax: maximum, ScopeMemoryHigh: high,
		CPUs:         cpusVal,
		CPUSet:       cpusSet,
		NoCPUEnv:     options["no-cpu-env"] == "true",
		VRAMBytes:    vramBytes,
		HighPriority: highPriority, // AIRA-340, AIRA-348
		Timeout:      jobTimeout, CPUTimeout: jobCPUTimeout,
		Stdin: stdin, Stdout: stdout, Stderr: stderr,
	}
	if paths, err := daemon.PathsFromEnv(); err == nil {
		// Admission dials the socket directly and waits for a daemon with no
		// deadline, so a socket no daemon will ever serve must be refused here.
		if unreachable := unreachableDaemonError(paths, daemonSystemctlRun, os.ReadFile, os.Getenv); unreachable != nil {
			return refuseConfineLaunch(stderr, unreachable)
		}
		request.RuntimeDir = paths.RuntimeDir
		request.AdmitSocketPath = paths.SocketPath
	} else if stderr != nil {
		_, _ = fmt.Fprintf(stderr, "confine: daemon paths unavailable; admission will use flock and no aitest coordinates are exported: %v\n", err)
	}
	// AIRA-187. Say the one true thing about a nested launch that nothing said
	// before. Printed for the detached form too, below, because a detached
	// supervisor requests admission on exactly the same terms.
	if warning := nestedConfineWarning(options, inheritedConfineScopeID()); warning != "" && stderr != nil {
		_, _ = fmt.Fprintln(stderr, warning)
	}
	if options["detach"] == "true" {
		return runConfineDetachCommand(ctx, request, stdout, stderr)
	}
	result, err := runConfined(ctx, request)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return codes.ExitForCode(store.ErrorCode(err))
	}
	return result.Exit
}

// drainHoldSelfPath is the binary `aira drain wait` launches as its placeholder.
//
// `/proc/self/exe` rather than os.Executable() DELIBERATELY, and it matters for
// exactly the use this verb exists for: a drain window is when the aira binary
// on $PATH is most likely to be REPLACED underneath us, and /proc/self/exe names
// the running inode rather than a path whose contents may have changed by the
// time the setup shim execs it. It is the same default LaunchConfineDetached
// already uses for its own supervisor.
//
// A var, not a const, so a test can substitute a real helper binary without
// launching the CLI's own process tree.
var drainHoldSelfPath = "/proc/self/exe"

// runDrainCommand routes `aira drain <operation>`.
//
// The switch is not redundant with parseDrainArgs's own refusal, and that is the
// point: adding a second operation to the parser (or to the dispatch table's
// enum) without adding it here would otherwise run a WAIT for it — silently
// doing the wrong, slice-holding thing. The default arm makes that
// unrepresentable instead of something to remember.
func runDrainCommand(ctx context.Context, positional []string, options map[string]string, stdin io.Reader, stdout, stderr io.Writer) int {
	operation := ""
	if len(positional) > 0 {
		operation = positional[0]
	}
	switch operation {
	case drainWaitOperation:
		return runDrainWaitCommand(ctx, options, stdin, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "E_CONFINE_ARGUMENT_INVALID: unknown drain operation %q; the only one is `%s`\n", operation, drainWaitOperation)
		return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
	}
}

// runDrainWaitCommand implements `aira drain wait` (AIRA-185).
//
// It is DELIBERATELY thin: it issues the exact same admission request `aira
// confine --exclusive -- <argv>` already makes, where <argv> is the internal
// `aira drain-hold` placeholder, launched through the real runner.Confine
// scope-creation path — real scope, real admission, real charging. Nothing here
// blocks on its own; the hold is a genuine exclusive confine job, and it
// therefore inherits exclusive mode's already-tested safety properties whole:
// connection-bound release (the daemon's deferred release fires on every
// connection-close path, so a Ctrl-C'd or SIGKILLed drain unwedges the slice
// instantly), at most one holder per slice, and no persisted state that could
// outlive the process.
//
// What it does NOT do, and must not be sold as doing: it does not protect
// already-running jobs from a deploy (they were never at risk — every confine
// job is its own cgroup scope launched by its own client, never a daemon child),
// and it is best-effort contention reduction rather than an absolute guarantee
// (a slice queue at its 256-waiter cap falls back to flock, outside the gate).
func runDrainWaitCommand(ctx context.Context, options map[string]string, stdin io.Reader, stdout, stderr io.Writer) int {
	// Re-parsed through the SAME helpers parseDrainArgs validated with, so the
	// refusal and the transcription can never accept different languages.
	var holdFor time.Duration
	if raw := options["timeout"]; raw != "" {
		parsed, err := parseConfineJobBound(raw)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "E_CONFINE_ARGUMENT_INVALID: --timeout: %v\n", err)
			return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
		}
		holdFor = parsed
	}
	owner, err := resolveConfineOwner(ctx, "")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "E_CONFINE_ARGUMENT_INVALID: owner: %v\n", err)
		return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
	}
	request := runner.ConfineRequest{
		Name:            drainHoldName,
		Owner:           owner,
		Argv:            []string{drainHoldSelfPath, "drain-hold"},
		Exclusive:       true,
		ExclusiveReason: strings.TrimSpace(options["reason"]),
		// Timeout bounds the HELD duration only (it starts at the release write, after
		// admission and setup); zero means "no hold bound — until you interrupt it".
		// The wait to be ADMITTED is not client-bounded (design §4/§6 — a blocking
		// wait ends on the grant or on interrupting the command).
		Timeout: holdFor,
		Stdin:   stdin, Stdout: stdout, Stderr: stderr,
	}
	if paths, pathErr := daemon.PathsFromEnv(); pathErr == nil {
		request.RuntimeDir = paths.RuntimeDir
		request.AdmitSocketPath = paths.SocketPath
	} else if stderr != nil {
		// Stated, not swallowed: without daemon paths the admission attempt cannot
		// reach the daemon, and an exclusive request REFUSES (it never degrades to a
		// non-exclusive launch), so the launch below will fail loudly. Saying why here
		// turns that refusal from a puzzle into an install problem.
		_, _ = fmt.Fprintf(stderr, "drain: daemon paths unavailable, so an exclusive admission cannot be established: %v\n", pathErr)
	}
	_, _ = fmt.Fprintln(stderr, drainWaitBanner(request, runner.DefaultConfineSlice))
	result, err := runConfined(ctx, request)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return codes.ExitForCode(store.ErrorCode(err))
	}
	return result.Exit
}

// drainWaitBanner states BOTH phases at the point of use, before anything blocks.
//
// It exists because `--timeout 10s` reads as "give up after 10 seconds" and is
// not: the admission WAIT is a separate phase that `--timeout` does not bound.
// Since S13 that wait is no longer client-bounded at all (design §4/§6 — a
// blocking wait ends on the grant or on interrupting the command), so the banner
// says exactly that rather than advertising a duration nothing enforces. The help
// text says this too; saying it again here means an operator who never reads
// --help still cannot be surprised by it.
func drainWaitBanner(request runner.ConfineRequest, defaultSlice string) string {
	slice := strings.TrimSpace(request.Slice)
	if slice == "" {
		slice = defaultSlice
	}
	// The admission wait no longer self-expires and is not client-bounded (S13): it
	// ends when the hold is granted or when the operator interrupts the command.
	admission := "until it is admitted, or until you interrupt it (Ctrl-C or SIGTERM)"
	hold := "until you interrupt it (Ctrl-C or SIGTERM)"
	if request.Timeout > 0 {
		hold = "for " + request.Timeout.String() + ", or until you interrupt it (Ctrl-C or SIGTERM)"
	}
	line := fmt.Sprintf("drain: asking to hold %s exclusively; new jobs stop being admitted and already-running ones finish untouched.", slice)
	line += fmt.Sprintf("\ndrain: waiting %s, THEN holding %s.", admission, hold)
	if reason := strings.TrimSpace(request.ExclusiveReason); reason != "" {
		line += "\ndrain: reason " + strconv.Quote(confineReasonForDisplay(reason))
	}
	return line
}

// runDrainHoldCommand is the INTERNAL placeholder `aira drain wait` launches
// inside its confine scope. It is not a verb an operator runs directly, and it
// is deliberately the simplest possible program: announce that the hold is real,
// then block.
//
// Announcing matters. The line below is written only once the process is
// RUNNING, which under confine means admission was granted and the scope was
// created — so it is a positive attestation that the slice is now held, not a
// claim made in advance of one. Before it appears the state is "draining", which
// `confine --list` reports as such.
//
// Release is by signal or by the confine job's own --timeout, both of which
// arrive as a cgroup.kill from the supervisor above it: a confined job has no
// graceful shutdown by design, so the handler installed here is for the
// unconfined case only and never runs in production.
func runDrainHoldCommand(stdout io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// It names every way the hold ends, not just Ctrl-C: --timeout is enforced by
	// the supervisor ABOVE this process, which knows nothing about it, and a line
	// that offered only Ctrl-C would quietly contradict an operator who set one.
	_, _ = fmt.Fprintln(stdout, "drain: the slice is now HELD — no new jobs are being admitted. It is released when this process ends: Ctrl-C, SIGTERM, or --timeout expiring.")
	<-ctx.Done()
	return 0
}

// runConfineDetachCommand launches a session-independent confine supervisor.
//
// Its exit code means "the supervisor started and every synchronous precondition
// passed" — never "the job succeeded", which cannot be known yet. That is the
// single largest false-pass risk in this verb, so the wording below states it
// outright rather than leaving an automated caller to infer success from 0.
func runConfineDetachCommand(ctx context.Context, request runner.ConfineRequest, stdout, stderr io.Writer) int {
	if paths, err := daemon.PathsFromEnv(); err == nil {
		request.DetachStateDir = paths.ConfineDetachDir
	} else {
		// Fail closed. A detached launch with nowhere durable to record its
		// outcome would lose the very result the operator detached in order to
		// keep, so it must never silently degrade to a foreground run.
		_, _ = fmt.Fprintf(stderr, "%s: cannot resolve the durable record directory: %v\n", runner.CodeConfineDetachFailed, err)
		return codes.ExitForCode(runner.CodeConfineDetachFailed)
	}
	// A detached job's stdio belongs to its capture files, never to the launching
	// terminal, which is about to go away.
	request.Stdin, request.Stdout, request.Stderr = nil, nil, nil
	launch, err := launchConfineDetached(ctx, request)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return codes.ExitForCode(store.ErrorCode(err))
	}
	if launch == nil || launch.Acknowledge == nil {
		// A launch with no acknowledgement channel cannot be confirmed, and an
		// unconfirmed supervisor abandons the job — so reporting success here
		// would be a fabricated one.
		_, _ = fmt.Fprintf(stderr, "%s: the detached launch returned no acknowledgement channel\n", runner.CodeConfineDetachFailed)
		return codes.ExitForCode(runner.CodeConfineDetachFailed)
	}
	delivered := true
	for _, line := range []string{
		fmt.Sprintf("confine: detached scope %s on %s (supervisor pid %d)", launch.ScopeID, launch.Slice, launch.SupervisorPID),
		"confine:   stdout " + launch.StdoutPath,
		"confine:   stderr " + launch.StderrPath,
		"confine:   record " + launch.RecordPath,
		"confine: the job's exit code is NOT known yet — this exit 0 means the supervisor started, not that the job succeeded.",
		"confine: poll it with: aira confine --status " + launch.ScopeID,
	} {
		if _, writeErr := fmt.Fprintln(stdout, line); writeErr != nil {
			delivered = false
			break
		}
	}
	if ackErr := launch.Acknowledge(delivered); ackErr != nil || !delivered {
		// The handle did not reach anyone, so the supervisor abandons the launch
		// and this must not report success: a job nobody holds a handle to would
		// consume the shared slice invisibly.
		_, _ = fmt.Fprintf(stderr, "%s: the detached handle could not be delivered; the supervisor was told to abandon the launch\n", runner.CodeConfineDetachFailed)
		return codes.ExitForCode(runner.CodeConfineDetachFailed)
	}
	return 0
}

// runConfineStatusCommand answers `aira confine --status [<selector>]` from the
// durable record store, with no daemon involvement.
//
// Its exit code reports the STATUS QUERY, never the job: 0 when the state was
// established, 3 when it could not be, 2 for a miss or an ambiguous selector.
// The job's own exit code is printed instead. Overloading one channel with two
// meanings is exactly the kind of dishonesty this project's error contract
// exists to prevent.
func runConfineStatusCommand(ctx context.Context, options map[string]string, jsonOutput bool, stdout, stderr io.Writer) int {
	paths, err := daemon.PathsFromEnv()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: cannot resolve the durable record directory: %v\n", runner.CodeConfineOutcomeUnknown, err)
		return codes.ExitForCode(runner.CodeConfineOutcomeUnknown)
	}
	owner, ownerErr := resolveConfineOwner(ctx, options["owner"])
	if ownerErr != nil {
		_, _ = fmt.Fprintf(stderr, "E_CONFINE_ARGUMENT_INVALID: --owner: %v\n", ownerErr)
		return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
	}
	selector := strings.TrimSpace(options["status-selector"])
	if selector == "" {
		statuses, listErr := confineDetachStatusList(paths.ConfineDetachDir, owner)
		if listErr != nil {
			_, _ = fmt.Fprintln(stderr, listErr)
			return codes.ExitForCode(store.ErrorCode(listErr))
		}
		if jsonOutput {
			return writeConfineStatusJSON(statuses, stdout, stderr)
		}
		if len(statuses) == 0 {
			_, _ = fmt.Fprintf(stdout, "confine: no detached confine records for owner %s\n", owner)
			return 0
		}
		for _, status := range statuses {
			_, _ = fmt.Fprintln(stdout, runner.FormatConfineDetachStatus(status))
		}
		return 0
	}
	status, statusErr := confineDetachStatusFor(paths.ConfineDetachDir, selector, owner)
	if statusErr != nil {
		_, _ = fmt.Fprintln(stderr, statusErr)
		return codes.ExitForCode(store.ErrorCode(statusErr))
	}
	if jsonOutput {
		return writeConfineStatusJSON(status, stdout, stderr)
	}
	_, _ = fmt.Fprintln(stdout, runner.FormatConfineDetachStatus(status))
	if status.State == runner.ConfineDetachOutcomeUnknown {
		return codes.ExitForCode(runner.CodeConfineOutcomeUnknown)
	}
	return 0
}

func writeConfineStatusJSON(payload any, stdout, stderr io.Writer) int {
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", runner.CodeConfineOutcomeUnknown, err)
		return codes.ExitForCode(runner.CodeConfineOutcomeUnknown)
	}
	_, _ = stdout.Write(append(encoded, '\n'))
	if status, ok := payload.(runner.ConfineDetachStatus); ok && status.State == runner.ConfineDetachOutcomeUnknown {
		return codes.ExitForCode(runner.CodeConfineOutcomeUnknown)
	}
	return 0
}

// runConfineSupervisor is the hidden `__confine-supervise` verb: the setsid'd
// process that owns a detached confine job for its whole life. Its flags are
// parsed only up to the bare `--`; what follows is the job argv's display copy
// (AIRA-368), which the supervisor never reads: the control file says what runs.
func runConfineSupervisor(argv []string) int {
	control, readyFD, ackFD, err := runner.ParseConfineSupervisorArgs(argv)
	if err != nil {
		return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
	}
	if err := superviseConfineDetached(context.Background(), control, readyFD, ackFD); err != nil {
		// fd 2 is the job's supervisor.log by the time the supervisor has a record
		// store, so this is the one place an operator can later read WHY a
		// detached job ended the way it did. Dropping it would leave an empty log
		// beside a record that points at it.
		_, _ = fmt.Fprintf(os.Stderr, "confine supervisor: %v\n", err)
		return codes.ExitForCode(store.ErrorCode(err))
	}
	return 0
}

func runConfineReserveCommand(ctx context.Context, options map[string]string, stdin io.Reader, stdout, stderr io.Writer) int {
	reserve, err := runner.ParseMemorySize(options["bytes"])
	if err != nil || reserve <= 0 {
		if err == nil {
			err = errors.New("must be positive")
		}
		_, _ = fmt.Fprintf(stderr, "E_CONFINE_ARGUMENT_INVALID: --bytes: %v\n", err)
		return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
	}
	maxWait := runner.DefaultConfineReserveMaxWait
	if raw := options["max-wait"]; raw != "" {
		maxWait, err = time.ParseDuration(raw)
		if err != nil || maxWait <= 0 || maxWait > 30*time.Minute {
			_, _ = fmt.Fprintln(stderr, "E_CONFINE_ARGUMENT_INVALID: invalid --max-wait")
			return codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")
		}
	}
	paths, err := daemon.PathsFromEnv()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "E_CONFINE_UNAVAILABLE: daemon paths unavailable: %v\n", err)
		return codes.ExitForCode("E_CONFINE_UNAVAILABLE")
	}
	request := runner.ConfineReserveRequest{
		Slice: options["slice"], AdmitSocketPath: paths.SocketPath,
		Bytes: reserve, Pinned: options["pinned"] == "true",
		Signature: options["signature"], MaxWait: maxWait,
	}
	signalCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	reservation, err := reserveConfined(signalCtx, request)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return codes.ExitForCode(store.ErrorCode(err))
	}
	defer reservation.Close()
	if reservation.ClampedFrom > 0 {
		_, _ = fmt.Fprintf(stderr, "aira: RAM reservation clamped from %d to daemon ceiling %d\n", reservation.ClampedFrom, reservation.Reserve)
	}
	if _, err := fmt.Fprintf(stdout, "granted reserve=%d basis=%s\n", reservation.Reserve, reservation.Basis); err != nil {
		_, _ = fmt.Fprintf(stderr, "E_CONFINE_UNAVAILABLE: write grant: %v\n", err)
		return codes.ExitForCode("E_CONFINE_UNAVAILABLE")
	}
	// THE HOLD. Everything above was bounded by --max-wait; NOTHING below is, and
	// that is the contract (AIRA-69 design spec §4): the reservation must last as
	// long as the test it was granted for, so the helper blocks here until its
	// stdin reaches EOF or it is signalled. `--max-wait` bounds the ADMISSION
	// WAIT and nothing else.
	//
	// AIRA-108 was filed as a P0 against this, on the reasoning that a helper
	// alive 52 minutes past its own `--max-wait 300s` must have blown its bound.
	// It had not: it was here, holding a valid reservation for a caller whose test
	// had stopped making progress. Two states of this process are byte-identical
	// in `ps`, and only /proc tells them apart — waiting shows goroutine 1 in
	// `[IO wait]` under net.(*conn).Read with a thread on epoll_pwait; holding
	// shows goroutine 1 in `[select]` right here, with a thread in read(2) on
	// fd 0. `aira confine --list` now names every granted reservation and its age
	// so nobody has to go to /proc again for this.
	//
	// Consequence worth knowing before changing anything here: the release signal
	// is the WRITE END of this pipe being closed everywhere, so any descendant
	// that inherited it keeps the reservation alive after the original parent
	// exits. That is why the governor plugin closes it in an at-fork hook.
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, stdin)
		close(done)
	}()
	select {
	case <-done:
	case <-signalCtx.Done():
	}
	return 0
}

// writeWorkerAdmitOutcome emits the ONE machine-readable line the aitest
// supervisor parses, on stdout, plus a human diagnostic on stderr that nothing
// parses. Every exit from the worker-admit verb goes through here — including
// the pre-dispatch argument failures in main() — so "there is always exactly
// one structured outcome" is a property of the verb, not a hope. Before this,
// non-grants were free text on stderr and the supervisor re-derived their
// meaning with eleven substring probes whose default was to run the rest of
// the suite unconfined (AIRA-42).
//
// errorCode is the store code whose exit status the verb returns; "" means the
// granted path (exit 0). A render failure is itself reported, but there is by
// definition no channel left to report it ON, so it only reaches stderr.
func writeWorkerAdmitOutcome(stdout, stderr io.Writer, outcome runner.WorkerAdmitOutcome, grant *runner.WorkerAdmitGrantFields, errorCode string) int {
	line, err := runner.WorkerAdmitOutcomeLine(outcome, grant)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "E_CONFINE_UNAVAILABLE: worker-admit could not render its outcome: %v\n", err)
		return codes.ExitForCode("E_CONFINE_UNAVAILABLE")
	}
	if _, err := fmt.Fprintln(stdout, line); err != nil {
		_, _ = fmt.Fprintf(stderr, "E_CONFINE_UNAVAILABLE: write worker-admit outcome: %v\n", err)
		return codes.ExitForCode("E_CONFINE_UNAVAILABLE")
	}
	if errorCode == "" {
		return 0
	}
	detail := outcome.Detail
	if detail == "" {
		detail = outcome.Reason
	}
	_, _ = fmt.Fprintf(stderr, "%s: worker-admit %s (%s): %s\n", errorCode, outcome.State, outcome.Reason, detail)
	return codes.ExitForCode(errorCode)
}

func runWorkerAdmitCommand(ctx context.Context, options map[string]string, stdin io.Reader, stdout, stderr io.Writer) int {
	// The 1MiB floor mirrors --memory-reserve's (parseConfineArgs, above) and
	// the daemon's workerAdmitEstimatedBytesMin; the 1<<50 (1 PiB) top end
	// mirrors the daemon's unexported admitMaxReserve (internal/daemon/admit.go).
	// A value outside either bound must be refused HERE as a client argument
	// mistake: the daemon's protocol-level rejection would reach supervisor.py
	// as a generic "request rejected" matching none of its denied/timeout/
	// unevaluated substrings, misclassified as daemon unavailability (AIRA-38).
	estimatedBytes, err := runner.ParseMemorySize(options["estimated-bytes"])
	if err != nil || estimatedBytes < 1<<20 || estimatedBytes > 1<<50 {
		if err == nil {
			err = errors.New("must be at least 1MiB and no larger than 1PiB")
		}
		return writeWorkerAdmitOutcome(stdout, stderr, runner.WorkerAdmitOutcome{
			State: runner.WorkerAdmitStateArgumentInvalid, Class: runner.WorkerAdmitClassRequestInvalid,
			Reason: runner.WorkerAdmitReasonEstimatedBytesOutOfRange,
			Detail: fmt.Sprintf("--estimated-bytes: %v", err),
		}, nil, "E_CONFINE_ARGUMENT_INVALID")
	}
	maxWait := runner.DefaultConfineReserveMaxWait
	if raw := options["max-wait"]; raw != "" {
		// AIRA-64: zero is VALID and means "speculative" -- answer from what can
		// be obtained without waiting, as the daemon's validator
		// (validateWorkerAdmitArgs) accepts. Refusing it would be argument-invalid,
		// which the aitest supervisor treats as TERMINAL (draining its queue to
		// `unevaluated`). Negatives are refused.
		if maxWait, err = time.ParseDuration(raw); err != nil || maxWait < 0 {
			return writeWorkerAdmitOutcome(stdout, stderr, runner.WorkerAdmitOutcome{
				State: runner.WorkerAdmitStateArgumentInvalid, Class: runner.WorkerAdmitClassRequestInvalid,
				Reason: runner.WorkerAdmitReasonMaxWaitInvalid, Detail: "invalid --max-wait",
			}, nil, "E_CONFINE_ARGUMENT_INVALID")
		}
	}
	// estimated-cpu (AIRA-261): the per-test @aira_cpu reservation. OPTIONAL on the CLI —
	// absent ⇒ the DefaultConfineCPUCores floor, so an unannotated test / a caller that
	// omits it charges one core exactly as before. Present ⇒ a positive integer; a
	// malformed value is argument-invalid (never a silent default that would hide a bug).
	estimatedCPU := int64(runner.DefaultConfineCPUCores)
	if raw := options["estimated-cpu"]; raw != "" {
		parsed, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil || parsed < 1 {
			return writeWorkerAdmitOutcome(stdout, stderr, runner.WorkerAdmitOutcome{
				State: runner.WorkerAdmitStateArgumentInvalid, Class: runner.WorkerAdmitClassRequestInvalid,
				Reason: runner.WorkerAdmitReasonArgumentsInvalid, Detail: "--estimated-cpu must be a positive integer",
			}, nil, "E_CONFINE_ARGUMENT_INVALID")
		}
		estimatedCPU = parsed
	}
	paths, err := daemon.PathsFromEnv()
	if err != nil {
		return writeWorkerAdmitOutcome(stdout, stderr, runner.WorkerAdmitOutcome{
			State: runner.WorkerAdmitStateUnavailable, Class: runner.WorkerAdmitClassAdmissionUnusable,
			Reason: runner.WorkerAdmitReasonDaemonPathsUnavailable,
			Detail: fmt.Sprintf("daemon paths unavailable: %v", err),
		}, nil, "E_CONFINE_UNAVAILABLE")
	}
	signalCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	outcome := runner.RequestWorkerAdmit(signalCtx, runner.WorkerAdmitClientRequest{
		SocketPath: paths.SocketPath, JobID: options["job-id"], OuterScope: options["outer-scope"],
		ParentScopeID: options["parent-scope-id"],
		Signature:     options["signature"], EstimatedBytes: estimatedBytes, EstimatedCPU: estimatedCPU, MaxWait: maxWait,
	})
	if !outcome.Granted() {
		// The daemon's (or the transport's) own classification is relayed
		// VERBATIM. Nothing here re-derives it, and nothing downstream
		// re-derives it from prose either — that round trip through a
		// human sentence is the AIRA-42 defect this whole channel removes.
		return writeWorkerAdmitOutcome(stdout, stderr, outcome, nil, "E_CONFINE_UNAVAILABLE")
	}
	// AIRA-39: the DAEMON creates the worker scope inside the same critical
	// section that decided to grant, so there is no grant->creation window for
	// a dying client to leave open. The scope named below already exists, with
	// its memory.max, memory.swap.max and memory.oom.group verified daemon-side.
	// A scope-creation failure is the daemon's own `worker-scope-create-failed`
	// denial, classified daemon-side like every other verdict.
	//
	// A failed write here leaves the daemon-created scope on the
	// tree, charging the AIRA-39 ledger until the outer confine job's teardown
	// removes the subtree. Not removing it is deliberate and matches the
	// symmetric decision the daemon itself makes on its own failed response
	// write (worker_admit.go: "Removing it here is NOT safe"). The CLI does not
	// own this scope, and a relay that unilaterally rmdir'd a cgroup the daemon
	// created and the supervisor may already have been told about would trade a
	// loud, retriable over-charge for a silent unconfined run.
	lease := outcome.Lease
	// AIRA-123: the grade and its coordinates are relayed together and
	// unchanged. This relay does not derive containment, does not default it,
	// and does not decide which coordinates a grade may carry -- the daemon
	// stated it and WorkerAdmitOutcomeLine refuses any combination that
	// contradicts itself, so a malformed grant fails loudly here rather than
	// reaching a supervisor that would read it as enforced.
	grantFields := &runner.WorkerAdmitGrantFields{
		ScopePath: lease.ScopePath, WorkerID: lease.WorkerID,
		MemoryMax: lease.MemoryMax, SwapCap: lease.SwapCap,
		Containment: lease.Containment,
		Reserved:    lease.Reserved,
	}
	if exit := writeWorkerAdmitOutcome(stdout, stderr, outcome, grantFields, ""); exit != 0 {
		_ = lease.Close()
		return exit
	}
	// Hold stdin open as the release signal, exactly mirroring confine-reserve.
	done := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, stdin); close(done) }()
	select {
	case <-done:
	case <-signalCtx.Done():
	}
	_ = lease.Close()
	return 0
}

func runWorkerAdmitBrokerCommand(ctx context.Context, options map[string]string, stdin io.Reader, stdout, stderr io.Writer) int {
	paths, err := daemon.PathsFromEnv()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "E_CONFINE_UNAVAILABLE: daemon paths unavailable: %v\n", err)
		return codes.ExitForCode("E_CONFINE_UNAVAILABLE")
	}
	signalCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	err = runner.RunWorkerAdmitBroker(signalCtx, runner.WorkerAdmitBrokerConfig{
		SocketPath:    paths.SocketPath,
		JobID:         options["job-id"],
		OuterScope:    options["outer-scope"],
		ParentScopeID: options["parent-scope-id"],
	}, stdin, stdout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "E_CONFINE_UNAVAILABLE: worker-admit-broker: %v\n", err)
		return codes.ExitForCode("E_CONFINE_UNAVAILABLE")
	}
	return 0
}

// resolveConfineOwner is the ONE confine owner chain, used at launch and by every
// management face (CLI and MCP): --owner, else AIRA_CONFINE_OWNER, else the
// agent session named by a harness variable (AIRA-313, AIRA-410), else the
// worktree id of ".", else an inferred @cwd owner.
//
// The session step comes before the worktree id because an agent's cwd is not
// stable (subagent Bash calls reset it, sessions move between worktrees), so a
// per-directory owner made one session present two identities and refused its
// own job, while letting every session sharing a worktree act on the others'.
// The variables are the message board's own table (runner.SessionHarnesses), so
// one session is one identity on both. A value that gives no usable owner is
// ignored (never an error), so the chain behaves exactly as if it were unset.
//
// It lives here and NOT in resolveOwnerIn, whose dir != "" form `worktree
// register` uses: a worktree binding is per checkout by design (AIRA-176).
func resolveConfineOwner(ctx context.Context, explicit string) (string, error) {
	if explicit == "" && strings.TrimSpace(os.Getenv("AIRA_CONFINE_OWNER")) == "" {
		if owner, ok := runner.ConfineSessionOwnerFromEnv(); ok {
			return owner, nil
		}
	}
	return resolveOwnerIn(ctx, explicit, "")
}

// resolveOwnerIn is the owner chain WITHOUT the agent session step,
// rooted at an explicit directory. dir == "" preserves the historical behaviour
// exactly: discover from ".", and infer from the process cwd.
//
// AIRA-176 needs the parameterised form because `worktree register` must
// resolve identity for the WORKTREE BEING REGISTERED. Over MCP the server
// process's cwd is wherever the host launched it — not the caller's checkout —
// so a cwd-rooted resolution would attribute the binding to the wrong place
// (and, via the @cwd- inference, to a directory that is not even in the repo).
func resolveOwnerIn(ctx context.Context, explicit, dir string) (string, error) {
	if explicit != "" {
		if err := runner.ValidateConfineIdentity(explicit); err != nil {
			return "", err
		}
		return explicit, nil
	}
	if environment := strings.TrimSpace(os.Getenv("AIRA_CONFINE_OWNER")); environment != "" {
		if err := runner.ValidateConfineIdentity(environment); err != nil {
			return "", err
		}
		return environment, nil
	}
	discoverDir := dir
	if discoverDir == "" {
		discoverDir = "."
	}
	if hasAiraConfigInAncestors(discoverDir) {
		if project, err := app.Discover(ctx, discoverDir); err == nil && project.WorktreeID != "" {
			if err := runner.ValidateConfineIdentity(project.WorktreeID); err == nil {
				return project.WorktreeID, nil
			}
		}
	}
	if dir != "" {
		return runner.InferConfineOwner(dir), nil
	}
	// Last resort: INFER from the launch directory rather than reporting the
	// literal "unknown" (AIRA-23). The reported hazard was a session about to
	// pgrep-kill two sibling sessions' jobs, all of them showing OWNER "unknown",
	// and being saved only by inspecting each process's cwd by hand — so cwd is
	// precisely the discriminator that was missing from `--list`.
	//
	// The inferred value is marked (runner.ConfineInferredOwnerPrefix) and is
	// therefore NEVER accepted as ownership proof by the kill guard: two sessions
	// in one directory infer the same string, so honouring it would let either
	// kill the other's job without --steal. It makes `--list` actionable; it does
	// not make the guard weaker, which AIRA-23 explicitly forbids.
	cwd, err := os.Getwd()
	if err != nil {
		return runner.ConfineUnknownOwner, nil
	}
	return runner.InferConfineOwner(cwd), nil
}

// hasAiraConfigInAncestors reports whether any ancestor of dir contains
// .aira/config. Checking this before app.Discover avoids forking git in
// directories that cannot belong to an initialised AIRA project.
func hasAiraConfigInAncestors(dir string) bool {
	current, err := filepath.Abs(dir)
	if err != nil {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(current); err == nil {
		current = resolved
	}
	for {
		if _, err := os.Stat(filepath.Join(current, ".aira", "config")); err == nil {
			return true
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false
		}
		current = parent
	}
}

func runConfineManagementCommand(ctx context.Context, options map[string]string, jsonOutput bool, stdout, stderr io.Writer, injected Dispatcher) int {
	owner, err := resolveConfineOwner(ctx, options["owner"])
	if err != nil {
		return renderConfineManagement(core.Response{Code: "E_CONFINE_ARGUMENT_INVALID", Error: "E_CONFINE_ARGUMENT_INVALID: --owner: " + err.Error(), Exit: codes.ExitForCode("E_CONFINE_ARGUMENT_INVALID")}, jsonOutput, stdout, stderr)
	}
	if options["stats"] == "true" {
		statsArgs := map[string]any{"owner": owner}
		buildConfineStatsArgs(statsArgs, options)
		applyDefaultConfineStatsRepo(statsArgs, options)
		return dispatchConfineManagementRequest(ctx, core.Request{Verb: "confine-stats", Args: statsArgs}, jsonOutput, stdout, stderr, injected)
	}
	if options["sessions"] == "true" {
		return dispatchConfineManagementRequest(ctx, core.Request{Verb: "confine-sessions", Args: map[string]any{"owner": owner, "since": options["since"]}}, jsonOutput, stdout, stderr, injected)
	}
	if options["trends"] == "true" {
		return dispatchConfineManagementRequest(ctx, core.Request{Verb: "confine-trends", Args: map[string]any{"owner": owner, "since": options["since"]}}, jsonOutput, stdout, stderr, injected)
	}
	verb := "confine-list"
	args := map[string]any{"slice": options["slice"], "owner": owner}
	if options["budget"] == "true" {
		verb = "confine-budget"
		args["limit"], args["direction"], args["grep"] = options["limit"], options["direction"], options["grep"]
	}
	if selector := options["kill"]; selector != "" {
		verb = "confine-kill"
		args["selector"] = selector
		args["steal"] = options["steal"] == "true"
	}
	if selector := options["front"]; selector != "" {
		verb = "confine-front"
		args["selector"] = selector
		args["steal"] = options["steal"] == "true"
	}
	if selector := options["resize"]; selector != "" {
		verb = "confine-resize"
		args["selector"] = selector
		args["memory_reserve"] = options["memory-reserve"]
		args["steal"] = options["steal"] == "true"
	}
	return dispatchConfineManagementRequest(ctx, core.Request{Verb: verb, Args: args}, jsonOutput, stdout, stderr, injected)
}

func dispatchConfineManagementRequest(ctx context.Context, request core.Request, jsonOutput bool, stdout, stderr io.Writer, injected Dispatcher) int {
	if request.Args == nil {
		request.Args = map[string]any{}
	}
	// AIRA-381. confine-session-tier is machine-wide and its daemon handler
	// refuses a slice key, so none is inserted for it.
	if request.Verb != "confine-session-tier" && request.Verb != "confine-stats" && request.Verb != "confine-sessions" && request.Verb != "confine-trends" {
		slice, _ := request.Args["slice"].(string)
		request.Args["slice"] = runner.ResolveConfineSlice(slice)
	}
	dispatcher := injected
	var err error
	if dispatcher == nil {
		dispatcher, err = newDaemonDispatcher(nil, stdout, stderr, jsonOutput)
		if err != nil {
			return renderConfineManagement(transportErrorResponse(err), jsonOutput, stdout, stderr)
		}
	}
	response := dispatcher.Dispatch(ctx, daemon.WorktreeScope{}, request)
	if request.Verb == "confine-list" && !jsonOutput && response.OK {
		return renderConfineListResponse(response, stdout, stderr)
	}
	if request.Verb == "confine-budget" && !jsonOutput && response.OK {
		grep, _ := request.Args["grep"].(string)
		return renderConfineBudgetResponse(response, grep, stdout, stderr)
	}
	if request.Verb == "confine-stats" && !jsonOutput && response.OK {
		return renderConfineStatsResponse(response, stdout, stderr)
	}
	if request.Verb == "confine-sessions" && !jsonOutput && response.OK {
		return renderConfineSessionsResponse(response, time.Now(), stdout, stderr)
	}
	if request.Verb == "confine-trends" && !jsonOutput && response.OK {
		return renderConfineTrendsResponse(response, stdout, stderr)
	}
	return renderConfineManagement(response, jsonOutput, stdout, stderr)
}

// dispatchConfineJobIORequest runs `confine-log` / `confine-input` (AIRA-196).
//
// It is separate from dispatchConfineManagementRequest for two reasons that are
// not cosmetic: neither verb takes a --slice to resolve, and confine-input needs
// the caller's REAL stdin (management passes nil), which is where the bytes come
// from when no --data was given.
func dispatchConfineJobIORequest(ctx context.Context, request core.Request, jsonOutput bool, stdin io.Reader, stdout, stderr io.Writer, injected Dispatcher) int {
	dispatcher := injected
	if dispatcher == nil {
		production, err := newDaemonDispatcher(stdin, stdout, stderr, jsonOutput)
		if err != nil {
			return render(transportErrorResponse(err), jsonOutput, stdout, stderr)
		}
		// The CLI's stdin IS the operator's bytes, so confine-input may forward
		// it. Set here rather than in the constructor because the MCP face shares
		// that constructor and hands it the JSON-RPC protocol stream instead.
		production.stdinCarriesJobInput = true
		dispatcher = production
	}
	response := dispatcher.Dispatch(ctx, daemon.WorktreeScope{}, request)
	// Byte-transparent by default, exactly like run-log: the captured bytes go to
	// stdout unaltered and the metadata to stderr as one JSON line, which is what
	// a piping consumer wants. --json switches to the enveloped form.
	if request.Verb == "confine-log" && !jsonOutput {
		return renderConfineLog(response, stdout, stderr)
	}
	return render(response, jsonOutput, stdout, stderr)
}

// renderConfineLog mirrors renderRunLog. The metadata line is written even for a
// filtered or truncated read -- especially then: `filtered` and `truncated` are
// how a caller knows the bytes on stdout are not the whole story.
func renderConfineLog(response core.Response, stdout, stderr io.Writer) int {
	if chunk, ok := response.Data.(*runner.ConfineLogChunk); ok && chunk != nil {
		_, _ = stdout.Write(chunk.Bytes)
		metadata := map[string]any{
			"scope_id": chunk.ScopeID, "name": chunk.Name, "owner": chunk.Owner,
			"stream": chunk.Stream, "path": chunk.Path, "offset": chunk.Offset,
			"next_offset": chunk.NextOffset, "total_bytes": chunk.TotalBytes,
			"complete": chunk.Complete, "truncated": chunk.Truncated,
			"filtered": chunk.Filtered, "grep": chunk.Grep,
			"state": chunk.State, "reason": chunk.Reason,
			"exit": chunk.Exit, "error_code": chunk.ErrorCode,
		}
		data, _ := json.Marshal(metadata)
		_, _ = fmt.Fprintln(stderr, string(data))
	} else if response.Error != "" {
		_, _ = fmt.Fprintln(stderr, response.Error)
	}
	if response.Exit != 0 {
		return response.Exit
	}
	if !response.OK {
		return codes.ExitForCode(response.Code)
	}
	return 0
}

func parseGitArgs(argv []string) ([]string, map[string]string, error) {
	positionals := make([]string, 0, len(argv))
	boundary := false
	for _, arg := range argv {
		if !boundary && arg == "--" {
			boundary = true
			continue
		}
		if !boundary && strings.HasPrefix(arg, "--") {
			return nil, nil, fmt.Errorf("E_GIT_ARG_INVALID: git options are not permitted")
		}
		positionals = append(positionals, arg)
	}
	return positionals, map[string]string{}, nil
}

func parseScopeMemoryOptions(options map[string]string, code string) (int64, int64, error) {
	parse := func(name string) (int64, error) {
		raw, present := options[name]
		if !present {
			return 0, nil
		}
		value, err := runner.ParseMemorySize(raw)
		if err != nil {
			return 0, fmt.Errorf("%s: --%s: %w", code, name, err)
		}
		return value, nil
	}
	maximum, err := parse("memory-max")
	if err != nil {
		return 0, 0, err
	}
	high, err := parse("memory-high")
	if err != nil {
		return 0, 0, err
	}
	_, maximumRequested := options["memory-max"]
	_, highRequested := options["memory-high"]
	if highRequested && !maximumRequested {
		return 0, 0, fmt.Errorf("%s: --memory-high requires --memory-max", code)
	}
	if maximumRequested && maximum == 0 {
		return 0, 0, fmt.Errorf("%s: --memory-max must be at least 1MiB", code)
	}
	if err := runner.ValidateScopeMemoryCap(maximum, high); err != nil {
		return 0, 0, fmt.Errorf("%s: %w", code, err)
	}
	return maximum, high, nil
}

const optionListSeparator = "\x00"

func appendDelimited(existing, value string) string {
	if existing == "" {
		return value
	}
	return existing + optionListSeparator + value
}

func splitOptionList(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(value, optionListSeparator)
}

func buildRequest(verb string, positional []string, options map[string]string) (core.Request, error) {
	args := map[string]any{}
	request, err := buildRequestArgs(verb, positional, options, args)
	// The undeclared-option refusal runs even when a builder value check failed
	// first: otherwise one bad invocation is reported under that value check's
	// code, and under E_SELECTOR_INVALID on the next round trip. A builder that
	// fails before it chose a subverb leaves args without one, so this is a no-op
	// for it (AIRA-210).
	if refuseErr := refuseOptionsNotDeclared(verb, args, options); refuseErr != nil {
		return core.Request{}, refuseErr
	}
	return request, err
}

// buildRequestArgs is buildRequest's per-verb switch. It fills the caller's args
// map even on a failing return, so buildRequest can still check the options.
func buildRequestArgs(verb string, positional []string, options map[string]string, args map[string]any) (core.Request, error) {
	switch verb {
	case "init":
		if len(positional) != 0 {
			return core.Request{}, fmt.Errorf("init accepts no positional arguments")
		}
		if options["project"] != "" {
			args["project"] = options["project"]
		}
		if options["prefixes"] != "" {
			args["prefixes"] = splitComma(options["prefixes"])
		}
	case "eject":
		if len(positional) > 1 {
			return core.Request{}, errors.New("E_SELECTOR_AMBIGUOUS: eject accepts at most one project selector")
		}
		project := options["project"]
		if len(positional) == 1 {
			if project != "" || options["prefix"] != "" {
				return core.Request{}, errors.New("E_SELECTOR_AMBIGUOUS: choose one eject selector")
			}
			project = positional[0]
		}
		if project != "" && options["prefix"] != "" {
			return core.Request{}, errors.New("E_SELECTOR_AMBIGUOUS: choose --project or --prefix")
		}
		args["project"], args["prefix"] = project, options["prefix"]
		args["purge"], args["force"] = options["purge"] == "true", options["force"] == "true"
	case "confine":
		if len(positional) == 0 {
			return core.Request{}, errors.New("E_CONFINE_ARGUMENT_INVALID: confine target argv is empty")
		}
		args["argv"] = append([]string(nil), positional...)
		args["slice"], args["name"] = options["slice"], options["name"]
		if value, ok := options["memory-reserve"]; ok {
			args["memory_reserve"] = value
		}
		if value, ok := options["memory-max"]; ok {
			args["memory_max"] = value
		}
		if value, ok := options["memory-high"]; ok {
			args["memory_high"] = value
		}
	case "confine-log":
		if len(positional) != 1 || positional[0] == "" {
			return core.Request{}, errors.New("E_CONFINE_ARGUMENT_INVALID: confine-log requires one selector: a detached confine name, supervisor pid, or scope id")
		}
		args["selector"] = positional[0]
		args["stream"], args["from"], args["tail"] = options["stream"], options["from"], options["tail"]
		args["follow"] = options["follow"] == "true"
		args["full"] = options["full"] == "true"
		args["grep"], args["owner"] = options["grep"], options["owner"]
	case "confine-input":
		if len(positional) != 1 || positional[0] == "" {
			return core.Request{}, errors.New("E_CONFINE_ARGUMENT_INVALID: confine-input requires one selector: a detached confine name, supervisor pid, or scope id")
		}
		args["selector"] = positional[0]
		args["close"] = options["close"] == "true"
		args["steal"] = options["steal"] == "true"
		args["owner"] = options["owner"]
	case "confine-list":
		if len(positional) != 0 {
			return core.Request{}, errors.New("E_CONFINE_ARGUMENT_INVALID: confine-list accepts no selector")
		}
		args["slice"], args["owner"] = options["slice"], options["owner"]
	case "confine-budget":
		// No selector by design. A subject key is a NUL- or unit-separator-joined
		// argv, which is not a thing anyone can type; the operator narrows with
		// --grep on the rendered subject and reads their own command off the
		// SUBJECT column (AIRA-336).
		if len(positional) != 0 {
			return core.Request{}, errors.New("E_CONFINE_ARGUMENT_INVALID: confine-budget accepts no selector")
		}
		args["slice"], args["owner"] = options["slice"], options["owner"]
		args["limit"], args["direction"], args["grep"] = options["limit"], options["direction"], options["grep"]
	case "confine-stats":
		if len(positional) != 0 {
			return core.Request{}, errors.New("E_CONFINE_ARGUMENT_INVALID: confine-stats accepts no selector")
		}
		buildConfineStatsArgs(args, options)
	case "confine-sessions", "confine-trends":
		if len(positional) != 0 {
			return core.Request{}, errors.New("E_CONFINE_ARGUMENT_INVALID: " + verb + " accepts no selector")
		}
		args["since"], args["owner"] = options["since"], options["owner"]
	case "confine-session-tier":
		// AIRA-381. Two positionals, validated by the daemon's own validator so a
		// bad value is refused before anything is sent.
		if len(positional) != 2 {
			return core.Request{}, errors.New("E_CONFINE_ARGUMENT_INVALID: confine-session-tier requires <session-owner> <" + strings.Join(runner.SessionTierNames(), "|") + ">")
		}
		if err := runner.ValidateConfineSessionTierArgs(positional[0], positional[1]); err != nil {
			return core.Request{}, err
		}
		args["session"], args["tier"] = positional[0], positional[1]
		args["owner"] = options["owner"]
	case "confine-kill", "confine-front", "confine-resize":
		if len(positional) != 1 || positional[0] == "" {
			return core.Request{}, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: %s requires one selector", verb)
		}
		args["selector"] = positional[0]
		args["steal"] = options["steal"] == "true"
		args["slice"], args["owner"] = options["slice"], options["owner"]
		if verb == "confine-resize" {
			// AIRA-312. The same synchronous refusal as `confine --resize`, by the
			// same parser the daemon applies.
			raw, present := options["memory-reserve"]
			if !present {
				return core.Request{}, errors.New("E_CONFINE_ARGUMENT_INVALID: confine-resize requires --memory-reserve SZ, the new (smaller) admission reserve")
			}
			if _, err := runner.ParseConfineResizeReserve(raw); err != nil {
				return core.Request{}, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: --memory-reserve: %w", err)
			}
			args["memory_reserve"] = raw
		}
	case "git":
		if len(positional) == 0 {
			return core.Request{}, fmt.Errorf("E_GIT_ARG_INVALID: git requires clone|fetch|push|ls-remote")
		}
		subverb := strings.ToLower(positional[0])
		args["subverb"] = subverb
		// A standalone "--" separates the remote from refspecs; the real CLI strips it in
		// parseGitArgs, so tolerate it here too and keep buildRequest delimiter-agnostic.
		{
			filtered := make([]string, 0, len(positional))
			filtered = append(filtered, positional[0])
			for _, p := range positional[1:] {
				if p != "--" {
					filtered = append(filtered, p)
				}
			}
			positional = filtered
		}
		switch subverb {
		case "clone":
			if len(positional) < 2 || len(positional) > 3 {
				return core.Request{}, fmt.Errorf("E_GIT_ARG_INVALID: git clone requires <url> [dir]")
			}
			args["url"] = positional[1]
			if len(positional) == 3 {
				args["dir"] = positional[2]
			}
		case "fetch", "push", "ls-remote":
			if len(positional) > 1 {
				args["remote"] = positional[1]
			}
			if len(positional) > 2 {
				args["refspecs"] = append([]string(nil), positional[2:]...)
			}
		default:
			return core.Request{}, fmt.Errorf("E_GIT_ARG_INVALID: unknown git operation %q", subverb)
		}
		for _, value := range positional[1:] {
			if strings.HasPrefix(value, "-") {
				return core.Request{}, fmt.Errorf("E_GIT_ARG_INVALID: git arguments may not begin with '-'")
			}
		}
	case "watch":
		if len(positional) > 1 {
			return core.Request{}, fmt.Errorf("watch accepts at most one selector")
		}
		if options["from"] != "" && options["from-start"] == "true" {
			return core.Request{}, fmt.Errorf("watch --from and --from-start are mutually exclusive")
		}
		if len(positional) == 1 {
			args["target"] = positional[0]
		}
		args["verbs"] = splitComma(options["verb"])
		args["wait_ms"] = int64(20_000)
		// The cursor is sent as a decimal STRING so a > 2^53 sequence survives the
		// daemon's request-arg decode without float64 rounding (Sol build r1 #3).
		switch {
		case options["from-start"] == "true":
			args["from"] = "0"
		case options["from"] != "":
			from, err := strconv.ParseInt(options["from"], 10, 64)
			if err != nil || from < 0 {
				return core.Request{}, fmt.Errorf("E_SELECTOR_INVALID: watch --from requires a non-negative integer")
			}
			args["from"] = strconv.FormatInt(from, 10)
		default:
			args["from_now"] = true
		}
	case "tui":
		if len(positional) != 0 {
			return core.Request{}, fmt.Errorf("tui accepts no positional arguments")
		}
		return core.Request{Verb: "tui"}, nil
	case "board":
		if len(positional) != 0 {
			return core.Request{}, fmt.Errorf("board accepts no positional arguments")
		}
		return core.Request{Verb: "board"}, nil
	case "lease":
		if len(positional) != 1 || strings.ToLower(positional[0]) != "ls" {
			return core.Request{}, fmt.Errorf("lease requires ls")
		}
		args["subverb"] = "ls"
	case "id":
		if len(positional) != 1 {
			return core.Request{}, fmt.Errorf("id requires <prefix>")
		}
		args["prefix"] = positional[0]
	case "create", "new":
		if len(positional) == 0 {
			return core.Request{}, fmt.Errorf("create requires one title")
		}
		args["title"] = strings.Join(positional, " ")
		args["kind"], args["severity"], args["body"], args["labels"] = options["kind"], options["severity"], options["body"], splitComma(options["labels"])
		args["milestone"], args["hold"] = options["milestone"], options["hold"] == "true"
	case "rant":
		if len(positional) == 0 {
			return core.Request{}, fmt.Errorf("rant requires <text> or ls|get|review|redact")
		}
		// The target selector names the project the operation applies to and is
		// carried on EVERY rant sub-verb, not just capture: a rant filed into a
		// shared tool's project is read, reviewed and redacted there too
		// (AIRA-179). Both selectors together are refused by the one resolver
		// that owns the vocabulary, not re-checked here.
		args["project"], args["prefix"] = options["project"], options["prefix"]
		switch strings.ToLower(positional[0]) {
		case "capture":
			if len(positional) != 2 {
				return core.Request{}, fmt.Errorf("rant capture requires one quoted text argument")
			}
			args["subverb"], args["text"], args["tags"], args["severity"], args["refs"], args["idempotency_key"] = "capture", positional[1], splitOptionList(options["tag"]), options["severity"], splitOptionList(options["ref"]), options["idem"]
		case "ls", "list":
			if len(positional) != 1 {
				return core.Request{}, fmt.Errorf("rant ls accepts no positional arguments")
			}
			// Every value is forwarded verbatim; the core owns parsing and the
			// refusals, so the CLI and MCP faces refuse the same faults.
			args["subverb"], args["by"], args["status"], args["severity_filter"] = "ls", options["by"], options["status"], options["severity"]
			args["actor"], args["grep"], args["since"], args["limit"] = options["actor"], options["grep"], options["since"], options["limit"]
			args["newest"], args["full"] = options["newest"] == "true", options["full"] == "true"
			if tags := splitOptionList(options["tag"]); len(tags) > 0 {
				args["tags"] = tags
			}
		case "get":
			if len(positional) != 2 {
				return core.Request{}, fmt.Errorf("rant get requires RANT-n")
			}
			args["subverb"], args["selector"] = "get", positional[1]
		case "review":
			if len(positional) != 2 {
				return core.Request{}, fmt.Errorf("rant review requires RANT-n")
			}
			args["subverb"], args["selector"], args["outcome"], args["note"], args["resolved_by"] = "review", positional[1], options["outcome"], options["note"], options["resolved-by"]
		case "redact":
			if len(positional) != 2 {
				return core.Request{}, fmt.Errorf("rant redact requires RANT-n")
			}
			args["subverb"], args["selector"] = "redact", positional[1]
		default:
			if len(positional) != 1 {
				return core.Request{}, fmt.Errorf("rant text must be one quoted argument")
			}
			args["subverb"], args["text"], args["tags"], args["severity"], args["refs"], args["idempotency_key"] = "capture", positional[0], splitOptionList(options["tag"]), options["severity"], splitOptionList(options["ref"]), options["idem"]
		}
	case "show", "get":
		if len(positional) != 1 {
			return core.Request{}, fmt.Errorf("show requires <selector>")
		}
		args["selector"] = positional[0]
		if rawFields, provided := options["fields"]; provided {
			args["fields"] = splitComma(rawFields)
		}
		if options["messages"] == "true" {
			args["messages"] = true
		}
	case "review":
		if len(positional) != 1 {
			return core.Request{}, fmt.Errorf("review requires <selector>")
		}
		args["selector"] = positional[0]
		if rawPaths, provided := options["paths"]; provided {
			args["paths"] = splitComma(rawPaths)
		}
	case "find":
		if len(positional) == 0 {
			return core.Request{}, fmt.Errorf("find requires add|ls|show|set")
		}
		subverb := strings.ToLower(positional[0])
		if subverb == "list" {
			// AIRA-210: "list" is a CLI alias of the declared "ls" operation; the
			// dispatch enum only knows the declared spelling.
			subverb = "ls"
		}
		args["subverb"] = subverb
		switch subverb {
		case "add":
			if len(positional) != 2 {
				return core.Request{}, fmt.Errorf("find add requires <ticket-id>")
			}
			args["ticket"], args["category"], args["severity"], args["verdict"], args["source"], args["message"] = positional[1], options["category"], options["severity"], options["verdict"], options["source"], options["message"]
			args["requirement"] = options["requirement"]
			if rawFile := options["file"]; rawFile != "" {
				idx := strings.LastIndexByte(rawFile, ':')
				if idx <= 0 || idx == len(rawFile)-1 {
					return core.Request{}, fmt.Errorf("find add --file requires path:line")
				}
				line, err := strconv.Atoi(rawFile[idx+1:])
				if err != nil || line <= 0 {
					return core.Request{}, fmt.Errorf("find add --file requires a positive line")
				}
				args["file"], args["line"] = rawFile[:idx], line
			}
		case "ls", "list":
			args["query"], args["by"], args["fields"] = strings.Join(positional[1:], " "), options["by"], splitComma(options["fields"])
		case "show":
			if len(positional) != 2 {
				return core.Request{}, fmt.Errorf("find show requires <id>")
			}
			args["selector"] = positional[1]
		case "set":
			if len(positional) != 2 {
				return core.Request{}, fmt.Errorf("find set requires <id>")
			}
			args["selector"], args["disposition"], args["reason"], args["actor"] = positional[1], options["disposition"], options["reason"], options["actor"]
		default:
			return core.Request{}, fmt.Errorf("find requires add|ls|show|set")
		}
	case "req":
		if len(positional) == 0 {
			return core.Request{}, fmt.Errorf("req requires add|ls|show|set|import")
		}
		subverb := strings.ToLower(positional[0])
		args["subverb"] = subverb
		switch subverb {
		case "add":
			if len(positional) < 2 {
				return core.Request{}, fmt.Errorf("req add requires <text>")
			}
			args["text"], args["status"] = strings.Join(positional[1:], " "), options["status"]
		case "ls":
			if len(positional) != 1 {
				return core.Request{}, fmt.Errorf("req ls accepts no positional arguments")
			}
			args["fields"] = splitComma(options["fields"])
		case "show":
			if len(positional) != 2 {
				return core.Request{}, fmt.Errorf("req show requires <selector>")
			}
			args["selector"] = positional[1]
		case "set":
			if len(positional) != 2 {
				return core.Request{}, fmt.Errorf("req set requires <selector>")
			}
			args["selector"], args["status"] = positional[1], options["status"]
		case "import":
			if len(positional) != 2 {
				return core.Request{}, fmt.Errorf("req import requires <file>")
			}
			args["file"] = positional[1]
		default:
			return core.Request{}, fmt.Errorf("req requires add|ls|show|set|import")
		}
	case "spend":
		if len(positional) == 0 {
			return core.Request{}, fmt.Errorf("spend requires add|ls")
		}
		subverb := strings.ToLower(positional[0])
		if subverb == "list" {
			// AIRA-210: "list" is a CLI alias of the declared "ls" operation; the
			// dispatch enum only knows the declared spelling.
			subverb = "ls"
		}
		args["subverb"] = subverb
		switch subverb {
		case "add":
			if len(positional) != 1 {
				return core.Request{}, fmt.Errorf("spend add accepts no positional arguments")
			}
			for option, argument := range map[string]string{"provider": "provider", "model": "model", "source": "source", "ticket": "ticket", "phase": "phase", "at": "at", "session": "session", "agent": "agent", "turn-id": "turn-id", "total": "total", "cost-usd": "cost-usd"} {
				if value, ok := options[option]; ok {
					args[argument] = value
				}
			}
			args["reasoning-subset"] = options["reasoning-subset"] == "true"
			args["resolve-ticket"] = options["resolve-ticket"] == "true"
			if value, ok := options["bucket"]; ok {
				args["bucket"] = splitOptionList(value)
			}
		case "ls", "list":
			if len(positional) > 1 {
				args["query"] = strings.Join(positional[1:], " ")
			}
			args["by"] = options["by"]
			if value, ok := options["session"]; ok {
				args["session"] = value
			}
		default:
			return core.Request{}, fmt.Errorf("spend requires add|ls")
		}
	case "quota":
		if len(positional) == 0 {
			return core.Request{}, fmt.Errorf("quota requires add|ls")
		}
		subverb := strings.ToLower(positional[0])
		if subverb == "list" {
			// AIRA-210: "list" is a CLI alias of the declared "ls" operation; the
			// dispatch enum only knows the declared spelling.
			subverb = "ls"
		}
		args["subverb"] = subverb
		switch subverb {
		case "add":
			if len(positional) != 1 {
				return core.Request{}, fmt.Errorf("quota add accepts no positional arguments")
			}
			for option, argument := range map[string]string{"provider": "provider", "source": "source", "at": "at", "window": "window", "used": "used", "limit": "limit", "remaining": "remaining", "reset-at": "reset-at"} {
				if value, ok := options[option]; ok {
					args[argument] = value
				}
			}
		case "ls", "list":
			if len(positional) > 1 {
				args["query"] = strings.Join(positional[1:], " ")
			}
		default:
			return core.Request{}, fmt.Errorf("quota requires add|ls")
		}
	case "insights":
		args["subverb"] = "show"
		if len(positional) == 0 {
			break
		}
		switch strings.ToLower(positional[0]) {
		case "ls":
			if len(positional) != 1 {
				return core.Request{}, fmt.Errorf("insights ls accepts no positional arguments")
			}
			args["subverb"] = "ls"
		case "show":
			if len(positional) > 2 {
				return core.Request{}, fmt.Errorf("insights show accepts at most one gauge name")
			}
			if len(positional) == 2 {
				args["name"] = positional[1]
			}
		default:
			if len(positional) != 1 {
				return core.Request{}, fmt.Errorf("insights accepts ls|show <name> or a gauge name")
			}
			args["name"] = positional[0]
		}
	case "test-report":
		if len(positional) == 0 {
			return core.Request{}, fmt.Errorf("test-report requires add|ls|show|flaky")
		}
		subverb := strings.ToLower(positional[0])
		if subverb == "list" {
			// AIRA-210: "list" is a CLI alias of the declared "ls" operation; the
			// dispatch enum only knows the declared spelling.
			subverb = "ls"
		}
		args["subverb"] = subverb
		switch subverb {
		case "add":
			if len(positional) > 2 {
				return core.Request{}, fmt.Errorf("test-report add accepts an optional report file")
			}
			if options["format"] == "" {
				return core.Request{}, fmt.Errorf("test-report add requires --format go-json|junit")
			}
		case "ls", "list":
			if len(positional) != 1 {
				return core.Request{}, fmt.Errorf("test-report ls accepts no positional selector")
			}
		case "show":
			if len(positional) != 2 {
				return core.Request{}, fmt.Errorf("test-report show requires <report-id>")
			}
			args["selector"] = positional[1]
		case "flaky":
			if len(positional) > 2 {
				return core.Request{}, fmt.Errorf("test-report flaky accepts at most one test selector")
			}
			if len(positional) == 2 {
				args["selector"] = positional[1]
			}
			if options["explain"] != "" {
				args["explain"] = options["explain"]
			}
			args["all"] = options["all"] == "true"
		default:
			return core.Request{}, fmt.Errorf("test-report requires add|ls|show|flaky")
		}
		for option, argument := range map[string]string{"format": "format", "ticket": "ticket", "phase": "phase", "commit": "commit", "branch": "branch", "suite": "suite", "config": "config", "shard": "shard", "retry": "retry"} {
			if options[option] != "" {
				args[argument] = options[option]
			}
		}
		if rawRetry := options["retry"]; rawRetry != "" {
			value, err := strconv.Atoi(rawRetry)
			if err != nil || value < 0 {
				return core.Request{}, fmt.Errorf("E_ARGUMENT_INVALID: --retry must be a non-negative integer")
			}
		}
		if subverb == "add" {
			args["raw"] = ""
		}
		if rawEnv := options["config-env"]; rawEnv != "" {
			entries := make([]runner.EnvEntry, 0)
			for _, item := range splitOptionList(rawEnv) {
				key, value, ok := strings.Cut(item, "=")
				if !ok || key == "" {
					return core.Request{}, fmt.Errorf("E_ARGUMENT_INVALID: --config-env requires K=V")
				}
				entries = append(entries, runner.EnvEntry{Key: []byte(key), Value: []byte(value)})
			}
			digest, err := runner.EnvDigest(entries)
			if err != nil {
				return core.Request{}, err
			}
			args["env_digest"] = digest
		}
	case "list", "ls":
		args["query"] = strings.Join(positional, " ")
		args["by"], args["fields"] = options["by"], splitComma(options["fields"])
	case "grep":
		if len(positional) == 0 {
			return core.Request{}, fmt.Errorf("grep requires <query>")
		}
		args["query"], args["kind"], args["by"], args["fields"] = strings.Join(positional, " "), options["kind"], options["by"], splitComma(options["fields"])
	case "import":
		if len(positional) != 1 {
			return core.Request{}, fmt.Errorf("import requires <file>")
		}
		args["file"], args["strict"], args["tickets"] = positional[0], options["strict"] == "true", options["tickets"] == "true"
		// AIRA-237 Task 4 — --allocated-max is repeatable (NUL-accumulated in
		// parseArgs); the core handler parses each PREFIX=N entry and the store
		// composes/validates the prefix. Set the key ONLY when the flag is present
		// (an absent flag must not inject a null-valued arg — the faces reject it).
		if options["allocated-max"] != "" {
			args["allocated_max"] = splitOptionList(options["allocated-max"])
		}
	case "count":
		if options["by"] == "" {
			return core.Request{}, fmt.Errorf("count requires --by <field>")
		}
		args["query"], args["by"] = strings.Join(positional, " "), options["by"]
	case "set":
		if len(positional) != 2 {
			return core.Request{}, fmt.Errorf("set requires <selector> <field=value>")
		}
		field, value, ok := strings.Cut(positional[1], "=")
		if !ok || field == "" {
			return core.Request{}, fmt.Errorf("set requires <field=value>")
		}
		args["selector"], args["field"], args["value"] = positional[0], field, value
	case "mv":
		if len(positional) != 2 {
			return core.Request{}, fmt.Errorf("mv requires <selector> <status>")
		}
		args["selector"], args["status"] = positional[0], positional[1]
	case "claim":
		if len(positional) != 1 {
			return core.Request{}, fmt.Errorf("claim requires <id>")
		}
		args["selector"], args["steal"], args["actor"] = positional[0], options["steal"] == "true", options["actor"]
	case "release", "heartbeat":
		if len(positional) != 1 {
			return core.Request{}, fmt.Errorf("%s requires <id>", verb)
		}
		args["selector"], args["token"] = positional[0], options["token"]
	case "touch":
		if len(positional) < 1 {
			return core.Request{}, fmt.Errorf("touch requires <id> [<glob>...]")
		}
		args["selector"], args["token"] = positional[0], options["token"]
		args["globs"] = positional[1:]
	case "worktree-register":
		if len(positional) != 1 {
			return core.Request{}, fmt.Errorf("E_SELECTOR_INVALID: worktree register requires exactly one ticket selector")
		}
		args["selector"], args["base"] = positional[0], options["base"]
		// owner/owner_attested are stamped after scope resolution
		// (stampWorktreeOwner); an --owner given here is only the chain's first
		// leg, never the final value.
		args["owner"] = options["owner"]
		args["owner_attested"] = false
	case "worktree-audit":
		if len(positional) > 1 {
			return core.Request{}, errors.New("E_SELECTOR_AMBIGUOUS: worktree audit accepts at most one selector")
		}
		if len(positional) == 1 {
			args["selector"] = positional[0]
		}
		args["base"] = options["base"]
	case "link":
		if len(positional) == 2 && positional[0] == "ls" {
			args["list"], args["selector"] = true, positional[1]
		} else if len(positional) == 3 {
			args["from"], args["kind"], args["to"] = positional[0], positional[1], positional[2]
		} else {
			return core.Request{}, fmt.Errorf("link requires <from> <kind> <to> or ls <id>")
		}
	case "unlink":
		if len(positional) != 3 {
			return core.Request{}, fmt.Errorf("unlink requires <from> <kind> <to>")
		}
		args["from"], args["kind"], args["to"] = positional[0], positional[1], positional[2]
	case "ready":
		if len(positional) > 1 {
			return core.Request{}, fmt.Errorf("ready accepts at most one selector")
		}
		if options["list"] == "true" && len(positional) > 0 {
			return core.Request{}, fmt.Errorf("ready --list accepts no selector")
		}
		if len(positional) == 1 {
			args["selector"] = positional[0]
		}
	case "reconcile":
		if len(positional) != 0 {
			return core.Request{}, fmt.Errorf("reconcile accepts no positional arguments")
		}
		args["rebuild"] = options["rebuild"] == "true"
	case "intent-retire":
		if len(positional) != 1 || strings.TrimSpace(positional[0]) == "" {
			return core.Request{}, errors.New("E_SELECTOR_INVALID: intent-retire requires exactly one selector")
		}
		args["selector"] = positional[0]
	case "check":
		if len(positional) != 0 {
			return core.Request{}, fmt.Errorf("check accepts no positional arguments")
		}
	default:
		return core.Request{}, fmt.Errorf("E_UNKNOWN_VERB: unknown verb %q", verb)
	}
	return core.Request{Verb: verb, Args: args}, nil
}

// cliOptionArgumentNames are the dispatch arguments a CLI option can feed. Most
// options are their argument's name, kebab or snake as the declaration spells
// it; these are the ones the CLI renames.
func cliOptionArgumentNames(verb, option string) []string {
	names := []string{option, strings.ReplaceAll(option, "-", "_")}
	switch {
	case verb == "rant" && option == "tag":
		names = append(names, "tags")
	case verb == "rant" && option == "ref":
		names = append(names, "refs")
	case verb == "rant" && option == "idem":
		names = append(names, "idempotency_key")
	case verb == "rant" && option == "severity":
		// capture records a severity; ls filters on one (and also accepts
		// unset, which capture must not advertise), so they are two arguments.
		names = append(names, "severity_filter")
	case verb == "test-report" && option == "config-env":
		names = append(names, "env_digest")
	}
	return names
}

// refuseOptionsNotDeclared refuses an option that the selected subverb does not
// declare. parseArgs' allowed set is per VERB, so an option declared by one
// subverb (`--severity` on `rant capture`) passed parseArgs on a sibling whose
// builder never forwards it, bypassed Do's enum check, and exited 0 as if it had
// applied. The declared set is makeMCPOperation's, the very table MCP validates
// against, so the two faces refuse the same faults (AIRA-210). A verb with no
// operations, or a request with no subverb, is untouched. Every subverb a
// builder sets is a declared operation (each builder's switch refuses the
// rest), so no "unknown subverb" case exists here.
//
// No did-you-mean clause: an option that reached here passed parseArgs' per-verb
// set, and no such option is a near miss of a declared argument of its subverb
// (checked over the whole table; a table change that makes one reachable is the
// moment to add the clause back).
func refuseOptionsNotDeclared(verb string, args map[string]any, options map[string]string) error {
	subverb, _ := args["subverb"].(string)
	if subverb == "" || len(options) == 0 {
		return nil
	}
	descriptor, ok := descriptorNamed(core.DispatchDescriptors(), verb)
	if !ok || len(descriptor.Operations) == 0 {
		return nil
	}
	declared := map[string]bool{}
	for _, arg := range makeMCPOperation(descriptor, subverb).declaredArgs {
		declared[arg.Name] = true
	}
	for _, name := range sortedKeys(options) {
		accepted := false
		for _, candidate := range cliOptionArgumentNames(verb, name) {
			accepted = accepted || declared[candidate]
		}
		if !accepted {
			return fmt.Errorf("E_SELECTOR_INVALID: option --%s is not valid for %s %s", name, verb, subverb)
		}
	}
	return nil
}

func splitComma(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(value, ",")
}

func bootstrapScope(project app.Project, paths daemon.Paths) daemon.WorktreeScope {
	return daemon.WorktreeScope{
		Root: project.Root, CommonDir: project.CommonDir, GitDir: project.GitDir,
		ProjectID: project.ProjectID, WorktreeID: project.WorktreeID,
		StateID: paths.StateID, Bootstrap: true,
	}
}

// isImportRequest reports whether this request carries an import `file`
// argument that prepareImportContent will read from disk.
func isImportRequest(request core.Request) bool {
	canonical := core.CanonicalVerb(request.Verb)
	if canonical == "req" {
		subverb, _ := request.Args["subverb"].(string)
		return strings.EqualFold(subverb, "import")
	}
	return canonical == "import"
}

func prepareImportContent(request *core.Request) error {
	if request == nil || !isImportRequest(*request) {
		return nil
	}
	path, _ := request.Args["file"].(string)
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("E_IMPORT_INVALID: cannot resolve import file %q: %w", path, err)
	}
	data, err := os.ReadFile(abs)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("E_NOT_FOUND: import file %q does not exist", path)
	}
	if err != nil {
		return fmt.Errorf("E_IMPORT_INVALID: cannot read import file %q: %w", path, err)
	}
	request.Args["file"] = abs
	request.Content = data
	request.HasContent = true
	return nil
}

func relativiseInitResponse(response *core.Response, cwd string) {
	if response == nil || !response.OK {
		return
	}
	var result app.InitResult
	switch data := response.Data.(type) {
	case app.InitResult:
		result = data
	case *app.InitResult:
		if data == nil {
			return
		}
		result = *data
	default:
		encoded, err := responsePayload(*response)
		if err != nil {
			return
		}
		if err := json.Unmarshal(encoded, &result); err != nil {
			return
		}
	}
	cwdAbs, err := filepath.Abs(cwd)
	if err != nil {
		return
	}
	for _, path := range []*string{&result.Root, &result.Config} {
		if !filepath.IsAbs(*path) {
			continue
		}
		if relative, err := filepath.Rel(cwdAbs, *path); err == nil {
			*path = filepath.ToSlash(relative)
		}
	}
	encoded, err := core.MarshalNoEscape(result)
	if err != nil {
		return
	}
	response.Data = result
	response.RawData = encoded
}

// marshalIndentNoEscape mirrors json.MarshalIndent without HTML escaping.
func marshalIndentNoEscape(v any, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// renderHelp is the "help" verb's dedicated human formatter: a git-help-style
// listing of verb, usage, and (when the dispatch table carries one) a
// one-line summary — never the raw dispatch-table JSON dump (AIRA-57). It is
// only reached in human mode (a real terminal, --json not requested); the
// TTY-aware default in runWithInputDispatcher decides WHEN to use it.
func renderHelp(response core.Response, stdout, stderr io.Writer) int {
	entries, ok := response.Data.([]map[string]string)
	if !ok {
		// Shape surprise: fall back to the generic renderer rather than
		// fabricating a listing.
		return render(response, false, stdout, stderr)
	}
	var standardRows, entryRows []map[string]string
	for _, row := range entries {
		if row["store"] == domain.EntryFormatV1 {
			entryRows = append(entryRows, row)
		} else {
			standardRows = append(standardRows, row)
		}
	}
	if len(standardRows) > 0 {
		table := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		for _, row := range standardRows {
			_, _ = fmt.Fprintf(table, "%s\t%s\t%s\n", row["verb"], row["usage"], row["summary"])
		}
		if err := table.Flush(); err != nil {
			return codes.ExitForCode("E_INTERNAL")
		}
	}
	if len(entryRows) > 0 {
		if len(standardRows) > 0 {
			_, _ = fmt.Fprintln(stdout)
		}
		_, _ = fmt.Fprintln(stdout, "Entry store verbs (schema 2)")
		table := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		for _, row := range entryRows {
			_, _ = fmt.Fprintf(table, "%s\t%s\t%s\n", row["verb"], row["usage"], row["summary"])
		}
		if err := table.Flush(); err != nil {
			return codes.ExitForCode("E_INTERNAL")
		}
		_, _ = fmt.Fprintln(stdout, entry.ExitRuleLine())
	}
	// Face-level globals belong to this adapter, not to the core dispatch table
	// the listing above is generated from, so they are named here (AIRA-82).
	_, _ = fmt.Fprintf(stdout, "\nglobal options\n  %s DIR  resolve this call's project/worktree scope from DIR instead of the current directory\n  --json         render the structured response\n", scopeDirFlag)
	for _, warning := range response.Warnings {
		_, _ = fmt.Fprintf(stdout, "warning: %s\n", warning)
	}
	if response.Exit != 0 {
		return response.Exit
	}
	return 0
}

// responsePayload returns a response's data as JSON bytes: the wire bytes when
// it came over the daemon socket, else the in-process typed value re-encoded.
func responsePayload(response core.Response) ([]byte, error) {
	if len(response.RawData) > 0 {
		return response.RawData, nil
	}
	return json.Marshal(response.Data)
}

// decodeResponseData decodes a response's payload into T. Like json.Unmarshal,
// a decode error still returns whatever was filled before it.
func decodeResponseData[T any](response core.Response) (T, error) {
	var value T
	data, err := responsePayload(response)
	if err != nil {
		return value, err
	}
	err = json.Unmarshal(data, &value)
	return value, err
}

func printNotice(response core.Response, stdout io.Writer) {
	if response.Notice != "" {
		_, _ = fmt.Fprintln(stdout, response.Notice)
	}
}

func render(response core.Response, jsonOutput bool, stdout, stderr io.Writer) int {
	var writeErr error
	if jsonOutput {
		data, _ := core.MarshalNoEscape(response)
		_, writeErr = fmt.Fprintln(stdout, string(data))
	} else if response.OK {
		printNotice(response, stdout)
		writeErr = renderHuman(response, stdout)
	} else if response.Error != "" {
		_, _ = fmt.Fprintln(stderr, response.Error)
	}
	if writeErr == nil && response.OK {
		if flusher, ok := stdout.(interface{ Flush() error }); ok {
			writeErr = flusher.Flush()
		}
	}
	if response.AfterWrite != nil {
		if err := response.AfterWrite(response.OK && writeErr == nil); err != nil {
			_, _ = fmt.Fprintf(stderr, "E_INTERNAL: %v\n", err)
			return codes.ExitForCode("E_INTERNAL")
		}
	}
	if writeErr != nil {
		return codes.ExitForCode("E_INTERNAL")
	}
	if response.Exit != 0 {
		return response.Exit
	}
	if response.OK {
		return 0
	}
	return codes.ExitForCode(response.Code)
}

func renderConfineListResponse(response core.Response, stdout, stderr io.Writer) int {
	var result runner.ConfineListResult
	data, _ := responsePayload(response)
	if err := json.Unmarshal(data, &result); err != nil {
		return render(core.Response{Code: daemon.CodeProtocol, Error: daemon.CodeProtocol + ": invalid confine-list response", Exit: codes.ExitForCode(daemon.CodeProtocol)}, false, stdout, stderr)
	}
	if result.Verdict == "unevaluated" {
		_, _ = fmt.Fprintf(stdout, "confine list: unevaluated: %s\n", result.Reason)
		// AIRA-381. The daemon's own table, carried on this path too.
		_, _ = fmt.Fprintln(stdout, renderSessionTiersLine(result.SessionTiers))
		if response.Exit != 0 {
			return response.Exit
		}
		return 3
	}
	table := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	// AIRA-102: LIVE + LEAF-PROCS, not a single "POPULATED" column.
	//
	// `Populated` is the scope's OWN cgroup.procs count, and a job that relocates
	// its processes into a child cgroup reads 0 there while very much running --
	// `podman run --cgroups=split` moves everything into `<scope>/runtime` plus
	// the container payload. Printing that 0 under a column named POPULATED told an operator the
	// job was not running. `SubtreePopulated` is the kernel's own subtree-aware
	// `cgroup.events populated` signal (already collected since AIRA-101, and
	// already trusted by the kill path and the exclusive gate) and is the honest
	// answer to "is this alive"; it was simply never rendered here.
	//
	// The DATA fields are deliberately left alone: the orphan reaper and the
	// daemon's reserve reconstruction consume Populated's leaf semantics on
	// purpose, so this is a FACE-only change.
	// AIRA-191. RESERVE sits beside CAP, and both are printed, because the whole
	// defect was that only one of them existed and it was the misleading one. A
	// --delegate-ram scope's CAP is an AIRA-15 containment ceiling sized for a
	// whole framework's workers; its RESERVE is what the admission ledger charges
	// it, and only the reserves sum toward the `slice reserve: <granted>` line
	// below. The reporter's own incident is exactly that confusion: a 45 GiB cap
	// read as another session's held reserve, when the reserve was 512M.
	//
	// An unestablished reserve prints "unevaluated" like every other facet here —
	// never the cap standing in for it.
	//
	// AIRA-315. PEAK is the scope's lifetime memory.peak (display-only, the
	// --json peak_rss), so an over-pinned RESERVE is visible beside what the
	// job ever used. An unread peak is "unevaluated", never 0 and never RSS
	// standing in; a read peak is never clamped to RESERVE.
	_, _ = fmt.Fprintln(table, "NAME\tOWNER\tSUPERVISOR-PID\tSCOPE-ID\tLIVE\tLEAF-PROCS\tRSS\tPEAK\tAGE\tRESERVE\tCAP")
	for _, record := range result.Scopes {
		// S2a §16.1: mark aitest worker sub-scopes so an operator can tell them from
		// their parent job — they share the parent's supervisor pid, and the pid/name
		// selector deliberately does not resolve them (kill the parent, or use the
		// worker's explicit scope-id).
		name := record.Name
		if record.Worker {
			name += " (worker)"
		} else if record.Service {
			name += " (service)"
		}
		// AIRA-350: a small lease (lane on) is marked beside its reserve.
		reserve := confineNum(record.ReserveBytes)
		if record.Small {
			reserve += " small"
		}
		if record.CPUOverbooked {
			reserve += " overbook"
		}
		if record.AutoResized {
			reserve += " auto"
		}
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			name, record.Owner, confineNum(record.SupervisorPID), record.ScopeID,
			confineLiveStatus(record),
			confineNum(record.Populated), confineNum(record.RSSBytes), confineNum(record.PeakRSS), confineAge(record.AgeSeconds),
			reserve, confineString(record.Cap))
	}
	if err := table.Flush(); err != nil {
		return codes.ExitForCode("E_INTERNAL")
	}
	// AIRA-183. The legend for the two states AIRA-102's "no" used to conflate,
	// printed ONLY when a row actually shows one of them and naming only the
	// words that are on screen. An unconditional legend would be noise on the
	// listing an operator reads most (every row running), and a legend for a word
	// that is not present would be worse than noise.
	if legend := confineLiveLegend(result.Scopes); legend != "" {
		_, _ = fmt.Fprintln(stdout, legend)
	}
	if result.SliceReserve != nil {
		jobLabel := "jobs"
		if result.SliceReserve.Jobs == 1 {
			jobLabel = "job"
		}
		// AIRA-121: the containment qualifier is part of THIS line, not a
		// separate one below it, because the number and the strength of the
		// guarantee behind it must never be readable apart.
		containment := ""
		if result.SliceReserve.Containment != "" {
			containment = fmt.Sprintf(" [containment: %s; advisory budget from %s]",
				result.SliceReserve.Containment,
				runner.DescribeShimBudgetSource(result.SliceReserve.BudgetSource))
		}
		// AIRA-370. The machine's CPU load rides the slice line, only when it
		// was read: context, never an admission figure.
		cpuPressure := ""
		if pressure := result.SliceReserve.CPUPressureSomeAvg10; pressure != nil {
			cpuPressure = fmt.Sprintf("; box CPU pressure %.0f%% (some task waited for a CPU, last 10 s)", *pressure)
		}
		if result.SliceReserve.GrantedEstablished {
			_, _ = fmt.Fprintf(stdout, "slice reserve: %s granted / %s ceiling across %d admitted %s%s%s\n",
				formatReserveBytes(result.SliceReserve.GrantedBytes),
				formatReserveBytes(result.SliceReserve.CeilingBytes),
				result.SliceReserve.Jobs, jobLabel, containment, cpuPressure)
		} else {
			// AIRA-220. The daemon holds no ledger for this slice yet, so the
			// granted total and job count are unestablished; report them as such
			// rather than as a fabricated empty slice. The ceiling is an
			// independent read and is still shown when it was established.
			_, _ = fmt.Fprintf(stdout, "slice reserve: unevaluated (no admission ledger) / %s ceiling%s%s\n",
				formatReserveBytes(result.SliceReserve.CeilingBytes), containment, cpuPressure)
		}
		// Why a job is WAITING, which the admitted-jobs table above cannot show.
		// Printed unconditionally (including the zero) so "nothing is queued" is a
		// stated fact rather than an absence the reader has to interpret.
		if result.SliceReserve.FreezePhase != "" {
			waiterLabel := "waiters"
			if result.SliceReserve.Queued == 1 {
				waiterLabel = "waiter"
			}
			note := ""
			switch result.SliceReserve.FreezePhase {
			case "hold":
				note = " (fairness freeze holding capacity for the head waiter: its bypass budget is spent; one backfilling pass follows the hold)"
			case "pushed":
				note = " (a job pushed to the front with `aira confine --front` is holding every job behind it until it fits)"
			}
			_, _ = fmt.Fprintf(stdout, "slice queue: %d queued %s, freeze %s%s\n",
				result.SliceReserve.Queued, waiterLabel, result.SliceReserve.FreezePhase, note)
		}
		// AIRA-350. The small-job lane, only while it is on.
		if line := renderSmallLaneLine(result.SliceReserve); line != "" {
			_, _ = fmt.Fprintln(stdout, line)
		}
		// AIRA-101. Why a job is waiting when the slice looks far from full: a
		// benchmark has asked to run alone. Printed UNCONDITIONALLY, including the
		// "none" case, on the same reasoning as the lines around it — a line that
		// vanished when no exclusivity was active would be indistinguishable from a
		// line that vanished because the daemon predates the feature, so an
		// operator could not use its absence to rule a benchmark out.
		//
		// The whole block is already inside `SliceReserve != nil`, which is what
		// keeps this honest when nothing can be established: the daemon-down local
		// fallback produces no SliceReserve at all, and printing "none" there would
		// state a fact nobody checked.
		if exclusive := result.SliceReserve.Exclusive; exclusive == nil {
			_, _ = fmt.Fprintln(stdout, "slice exclusive: none")
		} else {
			_, _ = fmt.Fprintln(stdout, renderConfineExclusiveLine(exclusive))
		}
		// AIRA-68. The job count above spans two populations and the table above
		// THAT lists only scopes, so the two are not comparable — reading them
		// against each other is what produced a P0 that did not exist. Printed
		// with the zeros when the ledger IS established, so "no scope-less
		// reservations" is a stated fact rather than an absence the reader has to
		// interpret. AIRA-220: when the ledger is NOT established the split is the
		// SAME fabricated zeros as the headline, so it reads unevaluated in
		// lockstep. (The third "adopted scopes" population the AIRA-105 misreading
		// named was deleted in S12; survivors now count as confine scopes.)
		if result.SliceReserve.GrantedEstablished {
			_, _ = fmt.Fprintf(stdout, "  of which: %d confine %s %s, %d scope-less %s %s\n",
				result.SliceReserve.ScopeJobs, confinePlural(result.SliceReserve.ScopeJobs, "scope", "scopes"),
				formatReserveBytes(result.SliceReserve.ScopeBytes),
				result.SliceReserve.ReservationJobs, confinePlural(result.SliceReserve.ReservationJobs, "reservation", "reservations"),
				formatReserveBytes(result.SliceReserve.ReservationBytes))
		} else {
			_, _ = fmt.Fprintln(stdout, "  of which: unevaluated (no admission ledger)")
		}
		if result.SliceReserve.ReservationJobs > 0 {
			_, _ = fmt.Fprintln(stdout, "  (a scope-less reservation has no cgroup scope, so it never appears in the table above)")
			// AIRA-108. NAME them. The aggregate line above was AIRA-68's answer to
			// the first false P0 this blind spot produced; AIRA-108 is the second,
			// and it cost two sessions hours at /proc level because nothing could
			// say WHAT was holding 5.5G of a shared 62G machine-wide ceiling.
			//
			// `state=holding` is printed on every row deliberately. It is the fact
			// that settles the question these rows exist for — a granted
			// `confine-reserve` helper and one still waiting for admission are
			// byte-identical in `ps`, and only the granted one appears here at all.
			// Saying it beats leaving the reader to infer it from the heading, which
			// is precisely the inference that went wrong.
			//
			// Rows are already longest-held-first from the daemon.
			for _, hold := range result.SliceReserve.Reservations {
				_, _ = fmt.Fprintf(stdout, "    state=holding held=%s reserve=%s signature=%s\n",
					confineHeldDuration(hold.HeldMS), formatReserveBytes(hold.Reserve),
					confineSignatureForDisplay(hold.Signature))
			}
			// Never silently truncate: an elided row could be the oldest hold — the
			// one an operator is looking for — so say how many were dropped. This is
			// also the honest path when a daemon predates the field and sends NO
			// rows at all: it then reports every reservation as unlisted rather than
			// implying there were none.
			if unlisted := result.SliceReserve.ReservationJobs - len(result.SliceReserve.Reservations); unlisted > 0 {
				_, _ = fmt.Fprintf(stdout, "    … and %d further %s not listed\n",
					unlisted, confinePlural(unlisted, "reservation", "reservations"))
			}
		}
		// AIRA-103. WHY the ceiling is what it is. Printed only when the subsystem
		// is running (CeilingMode == "" means off), and never claiming anything it
		// cannot establish: an unevaluated ceiling prints its reason, not a number,
		// and observe mode says plainly that nothing was applied.
		if mode := result.SliceReserve.CeilingMode; mode != "" {
			state := result.SliceReserve.CeilingState
			switch {
			case state == "unevaluated":
				_, _ = fmt.Fprintf(stdout, "slice ceiling: unevaluated (%s)\n",
					confineCeilingReason(result.SliceReserve.CeilingReason))
			case state != "throttled" && state != "unthrottled":
				// AIRA-106. The unknown-state fallback is checked BEFORE the mode
				// branch. It used to sit last, so an observe-mode snapshot carrying an
				// empty or newer-vocabulary state fell into the numeric "would be
				// effective" branch and rendered a figure for a state this binary does
				// not understand -- the one thing the fallback exists to prevent.
				_, _ = fmt.Fprintf(stdout, "slice ceiling: unevaluated (unrecognised state %q)\n", state)
			case mode == "observe":
				// CeilingBytes is the UNTOUCHED static capacity in observe mode --
				// observe applies nothing -- so the counterfactual must come from
				// CeilingWouldBeBytes. Printing CeilingBytes here reported the
				// static figure as though it were the observed decision, which
				// would have made the observe-then-enforce rollout blind on the
				// one surface an operator watches.
				//
				// AIRA-106: the cause clause is CHOSEN from the basis, never
				// appended. The line used to state "under system memory pressure"
				// unconditionally; with the static machine-reserve term in the
				// policy that is often not the cause, and appending a second
				// clause would have the line assert two. An UNTHROTTLED observe
				// snapshot has no basis at all and must not borrow either cause:
				// nothing reduced the ceiling, so the line says exactly that.
				if result.SliceReserve.CeilingState == "unthrottled" {
					_, _ = fmt.Fprintf(stdout, "slice ceiling: %s configured; not reduced (observe mode, not applied)%s\n",
						formatReserveBytes(result.SliceReserve.CeilingStaticBytes),
						confineCeilingSourceNote(result.SliceReserve))
					break
				}
				_, _ = fmt.Fprintf(stdout, "slice ceiling: %s configured; %s would be effective%s (observe mode, not applied)%s\n",
					formatReserveBytes(result.SliceReserve.CeilingStaticBytes),
					formatReserveBytes(result.SliceReserve.CeilingWouldBeBytes),
					confineCeilingCause(result.SliceReserve.CeilingBasis),
					confineCeilingSourceNote(result.SliceReserve))
			case state == "throttled":
				_, _ = fmt.Fprintf(stdout, "slice ceiling: reduced below the %s configured ceiling%s%s; new admissions wait, running jobs are untouched\n",
					formatReserveBytes(result.SliceReserve.CeilingStaticBytes),
					confineCeilingCause(result.SliceReserve.CeilingBasis),
					confineCeilingSourceNote(result.SliceReserve))
			default: // "unthrottled" -- every other state was answered above.
				_, _ = fmt.Fprintf(stdout, "slice ceiling: at its %s configured ceiling; not reduced by either policy term%s\n",
					formatReserveBytes(result.SliceReserve.CeilingStaticBytes),
					confineCeilingSourceNote(result.SliceReserve))
			}
			// Jobs admitted before the ceiling fell still hold their grants, so
			// granted CAN exceed the ceiling while throttled. That is a DRAIN
			// state, not the ledger inconsistency the residual line below reports,
			// and saying so is the difference between an operator reading this as
			// "working as designed" and as "the ledger has lost a discharge".
			if result.SliceReserve.CeilingState == "throttled" && result.SliceReserve.GrantedBytes > result.SliceReserve.CeilingBytes {
				_, _ = fmt.Fprintf(stdout, "  granted exceeds the effective ceiling by %s: draining -- admitted before the ceiling fell, and never preempted\n",
					formatReserveBytes(result.SliceReserve.GrantedBytes-result.SliceReserve.CeilingBytes))
			}
		}
		if result.SliceReserve.ResidualJobs != 0 || result.SliceReserve.ResidualBytes != 0 {
			// The split is derived from the ledger's own waiter list and the totals
			// come from its incremental counters; they are equal by construction, so
			// a residual is a real lost or double discharge. Printed signed and NOT
			// through formatReserveBytes, which floors a negative to 0B and would
			// hide exactly half of the defect.
			_, _ = fmt.Fprintf(stdout, "  LEDGER INCONSISTENCY: jobs %+d, bytes %+d unattributable to any population\n",
				result.SliceReserve.ResidualJobs, result.SliceReserve.ResidualBytes)
		}
	}
	// AIRA-381. Printed whatever the slice summary established: the marks are
	// the daemon's own table, independent of the slice reading.
	_, _ = fmt.Fprintln(stdout, renderSessionTiersLine(result.SessionTiers))
	if response.Exit != 0 {
		return response.Exit
	}
	return 0
}

// renderSessionTiersLine is `confine --list`'s session-tier line (AIRA-381):
// every mark by tier with its FULL owner string (never the shortened SESSION
// cell form, so the owner shown is the one `aira confine-session-tier` takes),
// "none set" for a loaded empty table, and unevaluated when the reply carries
// no table at all.
func renderSessionTiersLine(tiers *[]runner.ConfineSessionTier) string {
	if tiers == nil {
		return "session tiers: unevaluated (old daemon, ci-shim, or stored marks did not load: see the daemon journal)"
	}
	if len(*tiers) == 0 {
		return "session tiers: none set"
	}
	byTier := map[string][]string{}
	for _, mark := range *tiers {
		byTier[mark.Tier] = append(byTier[mark.Tier], mark.Owner)
	}
	var groups []string
	for _, tier := range runner.MarkedSessionTierNames() {
		if owners := byTier[tier]; len(owners) > 0 {
			sort.Strings(owners)
			groups = append(groups, tier+" "+strings.Join(owners, ", "))
		}
	}
	return "session tiers: " + strings.Join(groups, "; ")
}

func confineNum[T int | int64](value *T) string {
	if value == nil {
		return "unevaluated"
	}
	return strconv.FormatInt(int64(*value), 10)
}

// confineBoolYesNo renders a subtree-population reading (AIRA-102). A nil is
// "unevaluated", never "no": a population that could not be read is not evidence
// of a dead job, and rendering it as one is the exact class of fabricated zero
// this repository forbids.
func confineBoolYesNo(value *bool) string {
	if value == nil {
		return "unevaluated"
	}
	if *value {
		return "yes"
	}
	return "no"
}

// The two LIVE values AIRA-183 splits out of AIRA-102's bare "no". They are
// constants because the renderer, the legend and the tests must all mean the
// same word by them; a legend that named a word the table did not print would be
// the same class of defect as the ambiguity it exists to remove.
const (
	confineLiveIdle     = "idle"
	confineLiveOrphaned = "orphaned"
	// confineLiveUnsupervised is AIRA-195's refinement of the POPULATED arm:
	// processes are running in the scope but the supervisor PID is gone. It is
	// not "orphaned" (that word means "empty, the reaper removes it, nothing to
	// kill") and not a healthy "yes" (nothing is waiting on the job or will
	// report its outcome). The usual way to get one is killing an outer confine
	// around a nested one, whose work lives in a sibling scope.
	confineLiveUnsupervised = "unsupervised"
)

// confineLiveStatus renders the LIVE column.
//
// AIRA-102 made this column subtree-aware, which fixed reading a busy job as
// dead. AIRA-183 fixes what it left: an empty subtree still rendered a bare
// "no", and "no" was two different situations at once — a supervisor that has
// DIED (the scope is orphaned and will be reaped) and a supervisor that is very
// much alive between processes. An operator read one as the other, concluded a
// kill had failed, and killed a second, unrelated job on that basis.
//
// The ordering is deliberate. SubtreePopulated is asked FIRST and answers
// outright when it is true or unknown, because supervisor liveness cannot
// improve either of those answers: a scope with live processes is running
// whoever launched it, and a population that could not be read is unevaluated no
// matter what the supervisor is doing.
//
// The supervisor reading refines the EMPTY case, and when it is itself
// unestablished the column falls back to exactly the "no" AIRA-102 printed —
// the same true statement about the subtree, with no claim about the supervisor
// attached to it.
//
// AIRA-195 refines the POPULATED case the same way. The supervisor reading
// cannot make a populated scope "not running", but it can say nothing is
// waiting on it: "unsupervised" is shown only when the subtree is populated AND
// the supervisor read dead. supervisor_live is false only on ESRCH, so the word
// is established when shown; an unread supervisor (nil) makes no claim and
// shows "yes". A recycled PID can make a dead supervisor read alive, which also
// shows "yes": the AIRA-183 caveat, unchanged. The word is a listing claim
// about the supervisor only; it says nothing about the admission reserve.
func confineLiveStatus(record runner.ConfineRecord) string {
	if record.SubtreePopulated == nil {
		return "unevaluated"
	}
	if *record.SubtreePopulated {
		if record.SupervisorLive != nil && !*record.SupervisorLive {
			return confineLiveUnsupervised
		}
		return "yes"
	}
	if record.SupervisorLive == nil {
		return "no"
	}
	if *record.SupervisorLive {
		return confineLiveIdle
	}
	return confineLiveOrphaned
}

// confineLiveLegend explains the LIVE values actually present in this listing,
// or says nothing. It is derived from confineLiveStatus rather than from the
// record fields a second time, so the legend cannot describe a state the table
// did not render.
func confineLiveLegend(scopes []runner.ConfineRecord) string {
	idle, orphaned, unsupervised := false, false, false
	for _, record := range scopes {
		switch confineLiveStatus(record) {
		case confineLiveIdle:
			idle = true
		case confineLiveOrphaned:
			orphaned = true
		case confineLiveUnsupervised:
			unsupervised = true
		}
	}
	clauses := make([]string, 0, 3)
	if idle {
		clauses = append(clauses, confineLiveIdle+" = the scope subtree has no process right now but its supervisor is alive (mid fork/exec, or a genuinely idle moment) — nothing to investigate")
	}
	if orphaned {
		clauses = append(clauses, confineLiveOrphaned+" = the supervisor PID is gone and the scope is empty — the daemon's reaper removes it once it is past the reap grace, so there is nothing left to kill")
	}
	if unsupervised {
		clauses = append(clauses, confineLiveUnsupervised+" = processes are still running in the scope but its supervisor PID is gone, so nothing is waiting on the job or will report its outcome (for example an outer confine was killed around a nested one); it runs until it exits or is killed")
	}
	if len(clauses) == 0 {
		return ""
	}
	return "LIVE: " + strings.Join(clauses, "; ")
}

// confinePlural keeps the AIRA-68 breakdown line grammatical for a single-member
// population, matching the singular/plural handling the two lines above it
// already do inline.
// confineCeilingReason and confineMemAvailableNote keep an ABSENCE rendering as
// an absence: a zero MemAvailable is "not established" (a live /proc read never
// returns exactly 0 before the box is dead), never a measured zero, so it prints
// nothing rather than "MemAvailable 0B".
func confineCeilingReason(reason string) string {
	if strings.TrimSpace(reason) == "" {
		return "reason unavailable"
	}
	return reason
}

// confineCeilingCause renders WHICH policy term reduced the ceiling (AIRA-106).
//
// It names the TERM, not a cause in the world. That distinction is the point:
// the dynamic term is `MemAvailable + sliceAnon - freeMin`, and on a large,
// perfectly IDLE machine with a large freeMin it can bind with nothing at all
// consuming memory outside the slice. The pre-AIRA-106 wording ("reduced by
// memory used OUTSIDE the slice") asserted a fact about the machine that the
// comparison does not establish; this says what the daemon actually knows, and
// the MemAvailable figure printed beside it is what lets an operator tell the
// two situations apart.
//
// An unset or unrecognised basis renders NOTHING rather than defaulting to
// either term. Saying less is the honest failure mode.
func confineCeilingCause(basis string) string {
	switch basis {
	case "system-pressure":
		return " to keep the configured system free-memory reserve"
	case "machine-reserve":
		return " to keep the configured share of this machine outside the slice"
	default:
		return ""
	}
}

// confineCeilingSourceNote renders the system reading behind the ceiling AND
// whether it is current. A HELD ceiling's numbers are the last established ones,
// up to the hold TTL old; presenting them unmarked would state a current fact the
// daemon cannot establish, which is the same class of dishonesty as a fabricated
// zero. A non-positive MemAvailable is an absence and prints nothing at all.
func confineCeilingSourceNote(reserve *runner.ConfineSliceReserve) string {
	note := ""
	if reserve.MemAvailableBytes > 0 {
		note = " (system MemAvailable " + formatReserveBytes(reserve.MemAvailableBytes)
		if reserve.CeilingHeld {
			note += ", last established"
		}
		note += ")"
	} else if reserve.CeilingHeld {
		note = " (last established; no current system reading)"
	}
	if reserve.CeilingHeld && strings.TrimSpace(reserve.CeilingReason) != "" {
		note += " — holding: " + reserve.CeilingReason
	}
	return note
}

// renderConfineExclusiveLine renders the `slice exclusive:` line of
// `confine --list` for an ACTIVE exclusive state (the "none" case is its
// caller's, because that one must print even when this struct is absent).
//
// AIRA-119. The identity alone is not something an operator can act on, and that
// is not a cosmetic complaint — it is the defect that ticket records. Three facts
// were missing, each of which the daemon already knew:
//
//   - WHETHER THE NAMED JOB IS RUNNING. `held` means it is running alone;
//     `draining` means it has NOT STARTED — `aira confine` creates its cgroup
//     scope and launches its target only after admission is granted, so a
//     draining job owns no process and no scope, and it has no row in the table
//     above either. "draining for X" reads as though X were running, so an
//     operator greps for X, finds nothing, and concludes the daemon is naming a
//     job that already released. That misreading is AIRA-119.
//   - THE SCOPE ID. The one unique, greppable handle, and the selector
//     `aira confine --kill` takes. The daemon has always sent it and no face has
//     ever printed it, leaving `Name` — which defaults to "job" for every unnamed
//     confine — as the only identifier, while `Owner` can come from
//     AIRA_CONFINE_OWNER and so appears in no argv at all.
//   - HOW LONG. The discriminator between a normal drain and a stuck one. A
//     30-second drain is routine; an 18-minute one is the thing to escalate.
//
// An unestablished age (SinceMS == 0) prints NO age clause rather than "0s",
// which would state that a state just began when nothing established that.
func renderConfineExclusiveLine(exclusive *runner.ConfineExclusiveState) string {
	draining := exclusive.State == "draining"
	verb, since := "held by", "running alone for "
	if draining {
		verb, since = "draining for", "draining for "
	}
	owner := exclusive.Owner
	if strings.TrimSpace(owner) == "" {
		owner = "unknown owner"
	}
	line := fmt.Sprintf("slice exclusive: %s %q (%s)", verb, exclusive.Name, owner)
	// AIRA-185. The holder's own answer to "why", appended rather than substituted
	// for the identity: every existing token of this line keeps its exact spelling
	// and position, and the clause is absent entirely when no reason was given —
	// which is every `aira confine --exclusive`, whose Name IS the answer. The one
	// case that needed this is `aira drain wait`, whose Name is a fixed
	// placeholder ("drain") that says nothing about the deploy it is holding the
	// slice for.
	//
	// UNTRUSTED text from another session, printed straight into this operator's
	// shell: escaped, length-bounded, and then quoted so it cannot be mistaken for
	// a field of AIRA's own.
	if reason := strings.TrimSpace(exclusive.Reason); reason != "" {
		line += " reason=" + strconv.Quote(confineReasonForDisplay(reason))
	}
	if scope := strings.TrimSpace(exclusive.ScopeID); scope != "" {
		line += " scope=" + scope
	}
	if draining {
		// Stated INDEPENDENTLY of the age below, because it is a different fact and
		// it is the load-bearing one: the state is established even when the age is
		// not, and "draining for X" on its own is precisely what was read as X
		// running.
		line += ", not started yet"
	}
	if exclusive.SinceMS > 0 {
		line += ", " + since + (time.Duration(exclusive.SinceMS) * time.Millisecond).Round(time.Second).String()
	}
	return fmt.Sprintf("%s, %d %s waiting", line,
		exclusive.WaitingJobs, confinePlural(exclusive.WaitingJobs, "job", "jobs"))
}

func confinePlural(count int, singular, plural string) string {
	if count == 1 {
		return singular
	}
	return plural
}

// renderSmallLaneLine is the `confine --list` line for the small-job lane
// (AIRA-350), "" while it is off. Its booked figure is the ledger's, so it is
// stated only when the ledger is established (AIRA-220), else unevaluated.
func renderSmallLaneLine(reserve *runner.ConfineSliceReserve) string {
	if reserve == nil || reserve.LaneCapacityBytes <= 0 {
		return ""
	}
	tail := fmt.Sprintf(" (jobs booking at most %s go first)", runner.FormatConfineBytes(reserve.LaneJobMaxBytes))
	if !reserve.GrantedEstablished {
		return fmt.Sprintf("small-job lane: unevaluated of %s booked%s", runner.FormatConfineBytes(reserve.LaneCapacityBytes), tail)
	}
	shownCap := reserve.LaneCapacityBytes
	if reserve.LaneUsedBytes > reserve.LaneCapacityBytes && reserve.LaneEffectiveCapacityBytes >= reserve.LaneUsedBytes {
		shownCap = reserve.LaneEffectiveCapacityBytes
	}
	state := ""
	if reserve.LaneUsedBytes > max(reserve.LaneCapacityBytes, reserve.LaneEffectiveCapacityBytes) {
		state = "OVER, shut: "
	}
	jobs := "jobs"
	if reserve.LaneJobs == 1 {
		jobs = "job"
	}
	overbook := ""
	if reserve.LaneCPUOverbookLimit > 0 {
		overbook = fmt.Sprintf("; %d of %d extra CPU slots in use by short jobs", reserve.CPUOverbookedCores, reserve.LaneCPUOverbookLimit)
	}
	return fmt.Sprintf("small-job lane: %s%.1fG of %s booked by %d %s%s%s",
		state, float64(reserve.LaneUsedBytes)/float64(int64(1)<<30), runner.FormatConfineBytes(shownCap),
		reserve.LaneJobs, jobs, tail, overbook)
}

// formatReserveBytes renders a KNOWN reserve/ceiling byte count. Unlike
// FormatConfineBytes (which maps 0 to "unknown" for the optional trailer facets),
// a slice-reserve summary value of 0 is a genuine zero (an idle slice, or a cap
// fully consumed by headroom), so render it as "0B" rather than "unknown".
func formatReserveBytes(value int64) string {
	if value <= 0 {
		return "0B"
	}
	return runner.FormatConfineBytes(value)
}

// confineHeldDuration renders a reservation's age. Rounded to the second: this
// is an operator's "is that stuck?" signal, where 52m is the whole story and the
// milliseconds are noise. A non-positive value is an age the daemon could not
// establish (an unset grant instant) and says so rather than printing "0s",
// which would read as a brand-new hold — the opposite of the truth.
func confineHeldDuration(heldMS int64) string {
	if heldMS <= 0 {
		return "unevaluated"
	}
	return (time.Duration(heldMS) * time.Millisecond).Round(time.Second).String()
}

// confineSignatureForDisplay makes a client-supplied signature safe for a
// terminal. It is arbitrary bytes chosen by whatever spawned the helper, and it
// is printed straight into an operator's shell, so control characters (which can
// rewrite the line, hide rows, or forge output) are escaped and the length is
// bounded. Truncation is MARKED with an ellipsis, never silent.
//
// An empty signature is a legitimate state — `signature` is optional on the
// admit wire — and renders as an explicit "(unnamed)": the absence is stated,
// never filled in with a guess.
func confineSignatureForDisplay(signature string) string {
	if strings.TrimSpace(signature) == "" {
		return "(unnamed)"
	}
	return confineTextForDisplay(signature, runner.ConfineReservationSignatureLimit)
}

// confineReasonForDisplay makes a client-supplied exclusive hold reason safe for
// a terminal (AIRA-185), on exactly the terms confineSignatureForDisplay makes a
// signature safe.
//
// Unlike a signature it has NO "(unnamed)" substitute: an absent reason is not a
// thing to name, and every caller omits the whole clause instead, so this is
// only ever reached with text the holder actually supplied.
func confineReasonForDisplay(reason string) string {
	return confineTextForDisplay(reason, runner.ConfineExclusiveReasonLimit)
}

// confineTextForDisplay is the ONE escaping and bounding rule for
// client-supplied text that reaches an operator's terminal, shared so a second
// such field cannot arrive with a second, looser rule beside it.
func confineTextForDisplay(text string, limit int) string {
	var builder strings.Builder
	runes := 0
	for _, r := range text {
		if runes >= limit {
			builder.WriteString("…")
			break
		}
		if r == unicode.ReplacementChar || !unicode.IsPrint(r) {
			builder.WriteString(strconv.QuoteRune(r))
		} else {
			builder.WriteRune(r)
		}
		runes++
	}
	return builder.String()
}

func confineAge(value *int64) string {
	if value == nil {
		return "unevaluated"
	}
	return (time.Duration(*value) * time.Second).String()
}

func confineString(value *string) string {
	if value == nil {
		return "unevaluated"
	}
	return *value
}

type lineTrackingWriter struct {
	w     io.Writer
	wrote bool
	last  byte
}

func (w *lineTrackingWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if n > 0 {
		w.wrote = true
		w.last = p[n-1]
	}
	return n, err
}

func (w *lineTrackingWriter) needsSeparator() bool {
	return w.wrote && w.last != '\n'
}

func renderHuman(response core.Response, out io.Writer) error {
	if response.Code == "PASS" || response.Code == "FAIL" || response.Code == "UNEVALUATED" {
		if report, ok := response.Data.(interface{}); ok {
			data := response.RawData
			if len(data) == 0 {
				data, _ = core.MarshalNoEscape(report)
			}
			if _, err := fmt.Fprintf(out, "verdict: %s\n%s\n", strings.ToLower(response.Code), data); err != nil {
				return err
			}
		}
		for _, warning := range response.Warnings {
			if _, err := fmt.Fprintf(out, "warning: %s\n", warning); err != nil {
				return err
			}
		}
		return nil
	}
	var data []byte
	if len(response.RawData) > 0 {
		var formatted bytes.Buffer
		if err := json.Indent(&formatted, response.RawData, "", "  "); err == nil {
			data = formatted.Bytes()
		}
	}
	if len(data) == 0 {
		data, _ = marshalIndentNoEscape(response.Data, "  ")
	}
	if _, err := fmt.Fprintln(out, string(data)); err != nil {
		return err
	}
	for _, warning := range response.Warnings {
		if _, err := fmt.Fprintf(out, "warning: %s\n", warning); err != nil {
			return err
		}
	}
	return nil
}
