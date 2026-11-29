package core

import "strings"

// Route identifies whether an operation belongs in the pure-store daemon or
// must remain in the client process because its handler can reach execution or
// GitOps dependencies.
type Route uint8

const (
	RouteDaemon Route = iota
	RouteClient
)

// CanonicalVerb is the single alias map used by both Do and the client routing
// classifier.
func CanonicalVerb(verb string) string {
	verb = strings.ToLower(strings.TrimSpace(verb))
	switch verb {
	case "new":
		return "create"
	case "get":
		return "show"
	case "ls":
		return "list"
	case "watch":
		return "watch"
	default:
		return verb
	}
}

// Classify returns the canonical verb and its execution location.
func Classify(verb, selector string) (string, Route) {
	_ = selector
	canonical := CanonicalVerb(verb)
	switch {
	case canonical == "watch":
		return canonical, RouteDaemon
	// AIRA-196 adds confine-log/confine-input to the client-routed confine family.
	// Both reach the machine-wide detached-record store directly (the read half
	// reaches no daemon at all, deliberately: AIRA-22 survivability), so neither
	// can be served from inside the pure-store daemon.
	case canonical == "confine" || canonical == "confine-reserve" || canonical == "confine-list" || canonical == "confine-kill" || canonical == "confine-front" || canonical == "confine-resize" || canonical == "confine-session-tier" ||
		canonical == "confine-budget" || canonical == "confine-dump" || canonical == "confine-status" || canonical == "confine-log" ||
		canonical == "confine-input" || canonical == "eject":
		return canonical, RouteClient
	// AIRA-185. `drain` joins the confine family: it launches a real confine job
	// in the CALLER's own process (that is what makes its hold connection-bound),
	// so it can no more run inside the daemon than confine itself can.
	case canonical == "drain":
		return canonical, RouteClient
	case canonical == "install":
		return canonical, RouteClient
	case canonical == "reconcile", canonical == "check", canonical == "git":
		return canonical, RouteClient
	// AIRA-176. This case is REQUIRED, not decorative. "Touches git locally" does
	// not imply RouteClient anywhere in this switch: the default below is
	// RouteDaemon, and every client-local verb above is a hand-added case. Left
	// out, `worktree register`/`worktree audit` would run INSIDE the daemon and
	// classify whatever repository the daemon process happened to be standing in
	// — the exact hazard that disqualified `claim` from writing bindings.
	//
	// Client-local is also right on the merits: one audit here is ~85 checkouts
	// times ~6 git subprocesses, and running that inside the machine-wide
	// single-writer daemon would hold a project's store-op lane for the whole
	// sweep and stall every other session working that project.
	case strings.HasPrefix(canonical, "worktree-"):
		return canonical, RouteClient
	default:
		return canonical, RouteDaemon
	}
}

// ClassifyRequest classifies a transport-neutral dispatch request.
func ClassifyRequest(req Request) (string, Route) {
	return Classify(req.Verb, "")
}

// RequiresGitContext reports whether this exact request creates an artefact
// whose caller-observed Git provenance must be stamped. Rant reads and review
// observations deliberately do not opt in.
func RequiresGitContext(req Request) bool {
	canonical := CanonicalVerb(req.Verb)
	descriptor, ok := New(nil).verbs[canonical]
	if !ok || !descriptor.GitContext {
		return false
	}
	if canonical == "rant" {
		operation, _ := req.Args["subverb"].(string)
		operation = strings.ToLower(strings.TrimSpace(operation))
		return operation == "" || operation == "capture"
	}
	return true
}

// StoreFreeCarved reports whether a canonical client-routed request can run
// without touching the state store.
func StoreFreeCarved(verb string, args map[string]any) bool {
	_ = args
	canonical := CanonicalVerb(verb)
	switch canonical {
	case "git", "confine", "confine-reserve", "confine-list", "confine-kill", "confine-front", "confine-resize", "confine-session-tier",
		"confine-budget", "confine-dump", "confine-status", "confine-log", "confine-input", "drain", "eject":
		return true
	default:
		return false
	}
}
