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

func isClientConfineVerb(canonical string) bool {
	switch canonical {
	case "confine", "confine-reserve", "confine-list", "confine-kill", "confine-front",
		"confine-resize", "confine-session-tier", "confine-sessions", "confine-trends", "confine-budget", "confine-dump",
		"confine-status", "confine-log", "confine-input":
		return true
	default:
		return false
	}
}

// Classify returns the canonical verb and its execution location.
func Classify(verb, selector string) (string, Route) {
	_ = selector
	canonical := CanonicalVerb(verb)
	switch {
	case canonical == "watch":
		return canonical, RouteDaemon
	case IsMsgDaemonVerb(canonical):
		return canonical, RouteDaemon
	case isClientConfineVerb(canonical) || canonical == "eject" || canonical == "drain" || canonical == "install" || canonical == "git":
		return canonical, RouteClient
	// AIRA-176: worktree verbs touch the caller's git checkout locally.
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
	initStaticMeta()
	if !cachedGitContextMap[canonical] {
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
	return isClientConfineVerb(canonical) || canonical == "git" || canonical == "drain" || canonical == "eject"
}
