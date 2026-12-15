// Package entry implements entry-v1 (schema 2) store helpers and the schema-2
// verb guard. It deliberately depends only on the standard library (and, as
// other files land, domain, codes, and gitcontext), never on store, daemon,
// core, or app.
package entry

import (
	"fmt"
	"sort"
	"strings"
)

// CodeUnsupported is the stable error code returned whenever Guard refuses a
// verb or ticket-bearing argument on a schema-2 (entry-v1) project.
//
// covers: AIRA-395
const CodeUnsupported = "E_ENTRY_UNSUPPORTED"

// schema2EntryVerbs are the dispatch-table verbs handled on the CLI by the
// entry-v1 switch (W3-W6). When reached through the dispatcher (MCP, TUI, or
// palette), Guard refuses them and names the CLI form.
var schema2EntryVerbs = map[string]string{
	"show":   "entry verb 'show' is CLI-only on schema-2 projects; run 'aira show <ID>' from the CLI",
	"list":   "entry verb 'list' is CLI-only on schema-2 projects; run 'aira list' from the CLI",
	"create": "entry verb 'create' is CLI-only on schema-2 projects; run 'aira create <PREFIX> --body-file <path|->' from the CLI",
	"set":    "entry verb 'set' is CLI-only on schema-2 projects; run 'aira set <ID> <key=value>...' from the CLI",
	"mv":     "entry verb 'mv' is CLI-only on schema-2 projects; run 'aira mv <ID> <status>' from the CLI",
}

// schema2RefusedVerbs are the dispatch-table verbs unconditionally refused on a
// schema-2 project: replaced verbs, readiness (no readiness claim), and verbs
// pending handover 2.
var schema2RefusedVerbs = map[string]string{
	// Replaced by entry-v1 CLI verbs.
	"id":    "standalone ID allocation is not supported on schema-2 projects; use 'aira create <PREFIX> --body-file <path|->' to allocate an ID together with its entry file",
	"count": "count is not supported on schema-2 projects; use 'aira list --all' instead",
	"req":   "req is not supported on schema-2 projects; manage requirement entries with 'aira list', 'aira show', 'aira set', and 'aira create'",
	// No readiness claim on schema 2 (W8).
	"ready": "aira makes no readiness claim for this schema-2 project's entries; agents follow the project's own rules",
	// Pending until handover 2.
	"claim":             "claim is not supported on schema-2 projects (pending handover 2)",
	"release":           "release is not supported on schema-2 projects (pending handover 2)",
	"heartbeat":         "heartbeat is not supported on schema-2 projects (pending handover 2)",
	"touch":             "touch is not supported on schema-2 projects (pending handover 2)",
	"review":            "review is not supported on schema-2 projects (pending handover 2)",
	"worktree-register": "worktree register is not supported on schema-2 projects (pending handover 2)",
	"worktree-audit":    "worktree audit is not supported on schema-2 projects (pending handover 2)",
	"link":              "link is not supported on schema-2 projects (pending handover 2)",
	"unlink":            "unlink is not supported on schema-2 projects (pending handover 2)",
	"check":             "full check is not supported on schema-2 projects (pending handover 2); use 'aira check --store' to validate the entry store",
	"insights":          "insights is not supported on schema-2 projects (pending handover 2)",
}

// schema2ConditionalVerbs are the dispatch-table verbs whose refusal on a
// schema-2 project depends on request arguments.
var schema2ConditionalVerbs = map[string]func(map[string]any, string) (string, bool){
	"grep":   guardGrep,
	"import": guardImport,
	"find":   guardFind,
	"rant":   guardRant,
}

// schema2MachineVerbs are the dispatch-table verbs that run unchanged on a
// schema-2 project regardless of arguments.
var schema2MachineVerbs = map[string]struct{}{
	"help":                 {},
	"init":                 {},
	"eject":                {},
	"spend":                {},
	"quota":                {},
	"test-report":          {},
	"lease":                {},
	"git":                  {},
	"confine":              {},
	"drain":                {},
	"confine-status":       {},
	"confine-log":          {},
	"confine-input":        {},
	"confine-reserve":      {},
	"confine-list":         {},
	"confine-budget":       {},
	"confine-stats":        {},
	"confine-dump":         {},
	"confine-kill":         {},
	"confine-front":        {},
	"confine-session-tier": {},
	"confine-resize":       {},
	"install":              {},
	"reconcile":            {},
	"intent-retire":        {},
}

// Guard decides whether a canonical verb and its request arguments must be
// refused on a schema-2 (entry-v1) project. Every refusal maps to
// E_ENTRY_UNSUPPORTED (exit 2).
//
// Callers must pass the canonical verb (after core.ClassifyRequest /
// core.CanonicalVerb maps aliases such as new, get, and ls). Non-ticket verbs
// and transport verbs not in the refusal tables (such as watch or version) are
// passed through with refused=false.
//
// covers: AIRA-395, AIRA-403
func Guard(verb string, args map[string]any, storeDir ...string) (message string, refused bool) {
	verb = strings.ToLower(strings.TrimSpace(verb))
	if msg, ok := schema2EntryVerbs[verb]; ok {
		return msg, true
	}
	if msg, ok := schema2RefusedVerbs[verb]; ok {
		return msg, true
	}
	if check, ok := schema2ConditionalVerbs[verb]; ok {
		dir := ""
		if len(storeDir) > 0 {
			dir = strings.TrimSpace(storeDir[0])
		}
		return check(args, dir)
	}
	return "", false
}

// Schema2VerbGroups returns sorted copies of the four disjoint verb
// classification lists that partition core's dispatch table for schema-2
// projects: entry verbs (CLI-only on schema 2), unconditionally refused verbs,
// conditionally refused verbs (arg-dependent), and unchanged machine verbs.
//
// covers: AIRA-395
func Schema2VerbGroups() (entryVerbs, refusedVerbs, conditionalVerbs, machineVerbs []string) {
	return sortedMapKeys(schema2EntryVerbs),
		sortedMapKeys(schema2RefusedVerbs),
		sortedMapKeys(schema2ConditionalVerbs),
		sortedMapKeys(schema2MachineVerbs)
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func guardGrep(args map[string]any, storeDir string) (string, bool) {
	kind := strings.ToLower(strings.TrimSpace(guardStringArg(args, "kind")))
	if kind == "rant" || kind == "finding" {
		return "", false
	}
	target := "<store.dir>"
	if storeDir != "" {
		target = storeDir
	}
	return fmt.Sprintf("grep over entries is not supported on schema-2 projects; use 'git grep -n -F -e <text> -- %s' or 'aira refs <ID>' (pass --kind rant or --kind finding to search rants or findings)", target), true
}

func guardImport(args map[string]any, _ string) (string, bool) {
	if guardBoolArg(args, "tickets") {
		return "import --tickets is not supported on schema-2 projects (pending handover 2)", true
	}
	return "", false
}

func guardFind(args map[string]any, _ string) (string, bool) {
	if strings.TrimSpace(guardStringArg(args, "ticket")) != "" ||
		strings.EqualFold(strings.TrimSpace(guardStringArg(args, "subverb")), "add") {
		return "find with a ticket is not supported on schema-2 projects (pending handover 2)", true
	}
	return "", false
}

func guardRant(args map[string]any, _ string) (string, bool) {
	// A targeted rant (--project or --prefix) runs against the target project's
	// store, where ticket refs resolve normally.
	if strings.TrimSpace(guardStringArg(args, "project")) != "" ||
		strings.TrimSpace(guardStringArg(args, "prefix")) != "" {
		return "", false
	}
	for _, ref := range guardStringSlice(args, "refs") {
		if isTicketRantRef(ref) {
			return "rant ticket references are not supported on schema-2 projects (pending handover 2); target a schema-1 project with --project or --prefix", true
		}
	}
	if isTicketRantRef(guardStringArg(args, "resolved_by")) {
		return "rant ticket references are not supported on schema-2 projects (pending handover 2); target a schema-1 project with --project or --prefix", true
	}
	return "", false
}

func isTicketRantRef(raw string) bool {
	kind, _, ok := strings.Cut(strings.TrimSpace(raw), ":")
	return ok && strings.EqualFold(strings.TrimSpace(kind), "ticket")
}

func guardStringArg(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	v, _ := args[key].(string)
	return v
}

func guardBoolArg(args map[string]any, key string) bool {
	if args == nil {
		return false
	}
	v, _ := args[key].(bool)
	return v
}

func guardStringSlice(args map[string]any, key string) []string {
	if args == nil {
		return nil
	}
	switch values := args[key].(type) {
	case []string:
		return values
	case []any:
		out := make([]string, 0, len(values))
		for _, item := range values {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		if values == "" {
			return nil
		}
		return strings.Split(values, ",")
	default:
		return nil
	}
}
