// Package entry implements the stateless entry-v1 store engine for schema-2
// AIRA projects (W3, W4, W9, W5, W6).
//
// It intentionally depends only on the Go standard library, internal/domain,
// internal/codes, and internal/gitcontext: it holds no SQLite store, no daemon
// dialer, and no XDG state path, so entry verbs cannot open state.db or contact
// the daemon.
package entry

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"aira/internal/codes"
	"aira/internal/domain"
)

// covers: AIRA-394, AIRA-396, AIRA-398, AIRA-399, AIRA-401, AIRA-403

const (
	// CodeStoreMissing is returned (exit 1) when store.dir does not exist.
	CodeStoreMissing = "E_STORE_MISSING"
	// CodeTruncated is emitted as a warning (exit 0) when list or refs omits rows.
	CodeTruncated = "W_TRUNCATED"

	// DefaultListLimit is the default row cap for `aira list` when neither
	// --limit nor --all is supplied (W4).
	DefaultListLimit = 50
	// DefaultRefsLimit is the default per-group array cap for `aira refs` (W5).
	DefaultRefsLimit = 10

	exitRuleLine = "exits: 0 ok (including W_ warnings), 1 durable-state refusal or check FAIL, 2 bad request or not found, 4 infrastructure failure"
)

// Project describes a schema-2 project worktree handed to entry.Run.
type Project struct {
	Root      string
	CommonDir string
	IDPrefix  string
	Store     domain.EntryStoreConfig
}

// Result is the transport-neutral envelope returned by entry.Run.
type Result struct {
	OK       bool
	Code     string
	Data     any
	Error    string
	Warnings []string
	Exit     int
}

type verbMeta struct {
	verb    string
	usage   string
	summary string
}

var entryVerbs = []verbMeta{
	{
		verb:    "show",
		usage:   "show <ID>... [--fields k,...]",
		summary: "Show one or more entries by ID",
	},
	{
		verb:    "list",
		usage:   "list [query...] [--fields k,...] [--limit N | --all]",
		summary: "List entries matching structured filters",
	},
	{
		verb:    "check",
		usage:   "check --store",
		summary: "Validate every entry in the store",
	},
	{
		verb:    "refs",
		usage:   "refs <ID> [--limit N | --all]",
		summary: "Report definition, supersession, and store mentions of an ID (use git grep -n -w -F -e <ID> for code/docs and git log -E --grep for commits)",
	},
	{
		verb:    "create",
		usage:   "create <PREFIX> [key=value ...] --body-file <path|->",
		summary: "Allocate the next ID and create a new entry. IDs are allocated per git common dir (one clone and its linked worktrees), so two clones can hand out the same number. In a git submodule or a --separate-git-dir checkout, create run from a linked worktree does not see the main checkout's store (git lists the git dir, not the checkout) and can reissue an ID used there, so create from the main checkout there",
	},
	{
		verb:    "set",
		usage:   "set <ID> <arg>... [--unset <key>]",
		summary: "Edit front-matter fields on an entry",
	},
	{
		verb:    "mv",
		usage:   "mv <ID> <status>",
		summary: "Change an entry's status",
	},
	{
		verb:    "note",
		usage:   "note <ID> --body-file <path|->",
		summary: "Append a paragraph to an entry's body",
	},
}

// canonicalVerb normalises entry verb names and aliases.
func canonicalVerb(verb string) string {
	switch strings.ToLower(verb) {
	case "get":
		return "show"
	case "ls":
		return "list"
	case "new":
		return "create"
	default:
		return strings.ToLower(verb)
	}
}

// HasVerb reports whether the CLI verb+args pair belongs to the entry table
// and should be routed through the schema-2 client switch (W3, W5, W6).
func HasVerb(verb string, args []string) bool {
	switch canonicalVerb(verb) {
	case "show", "list", "refs", "create", "set", "mv", "note":
		return true
	case "check":
		for _, arg := range args {
			if arg == "--store" {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// ExitRuleLine returns the single-line exit-code rule for entry-v1 verbs
// published in `aira help` (section 4, Output and exit contract).
func ExitRuleLine() string {
	return exitRuleLine
}

// HelpRows returns fresh help-table rows for every verb currently in the entry
// table (W3, W5).
func HelpRows() []map[string]string {
	rows := make([]map[string]string, 0, len(entryVerbs))
	for _, meta := range entryVerbs {
		rows = append(rows, helpRowFromMeta(meta))
	}
	return rows
}

// HelpRowForVerb returns a fresh help-table row for a single verb (or alias
// such as get/ls) if it is in the entry table.
func HelpRowForVerb(verb string) (map[string]string, bool) {
	canon := canonicalVerb(verb)
	for _, meta := range entryVerbs {
		if meta.verb == canon {
			return helpRowFromMeta(meta), true
		}
	}
	return nil, false
}

func helpRowFromMeta(meta verbMeta) map[string]string {
	return map[string]string{
		"verb":    meta.verb,
		"usage":   meta.usage,
		"summary": meta.summary,
		"store":   domain.EntryFormatV1,
		"exits":   exitRuleLine,
	}
}

func usageForVerb(verb string) string {
	canon := canonicalVerb(verb)
	for _, meta := range entryVerbs {
		if meta.verb == canon {
			return "usage: aira " + meta.usage
		}
	}
	return ""
}

// Run executes an entry-v1 verb directly against project.Root and project.Store.
func Run(ctx context.Context, project Project, verb string, args []string, stdin io.Reader) Result {
	switch canonicalVerb(verb) {
	case "show":
		return runShow(ctx, project, args)
	case "list":
		return runList(ctx, project, args)
	case "check":
		return runCheck(ctx, project, args)
	case "refs":
		return runRefs(ctx, project, args)
	case "create":
		return runCreate(ctx, project, args, stdin)
	case "set":
		return runSet(ctx, project, args)
	case "mv":
		return runMv(ctx, project, args)
	case "note":
		return runNote(ctx, project, args, stdin)
	default:
		if containsImpliedPrefixToken(verb, project.IDPrefix) {
			return errorResult("E_UNKNOWN_VERB", "E_UNKNOWN_VERB: unknown entry verb")
		}
		msg := fmt.Sprintf("E_UNKNOWN_VERB: unknown entry verb %q", verb)
		return errorResult("E_UNKNOWN_VERB", msg)
	}
}

func errorResult(code, message string) Result {
	return Result{
		OK:    false,
		Code:  code,
		Error: message,
		Exit:  codes.ExitForCode(code),
	}
}

func selectorError(verb, detail string) Result {
	usage := usageForVerb(verb)
	msg := fmt.Sprintf("E_SELECTOR_INVALID: %s; %s", detail, usage)
	return errorResult("E_SELECTOR_INVALID", msg)
}

func invalidIDError(verb, raw, idPrefix string) Result {
	trimmed := strings.TrimSpace(raw)
	usage := usageForVerb(verb)
	if containsImpliedPrefixToken(trimmed, idPrefix) {
		msg := fmt.Sprintf("E_ID_INVALID: entry ID argument is not a valid entry ID; %s", usage)
		return errorResult("E_ID_INVALID", msg)
	}
	msg := fmt.Sprintf("E_ID_INVALID: %q is not a valid entry ID; %s", trimmed, usage)
	return errorResult("E_ID_INVALID", msg)
}

// containsImpliedPrefixToken reports whether text contains "<idPrefix>-"
// (compared ASCII case-insensitively) at a token start: index 0 or immediately
// after a byte outside [A-Za-z0-9] (A4).
func containsImpliedPrefixToken(text, idPrefix string) bool {
	if idPrefix == "" || text == "" {
		return false
	}
	n := len(idPrefix) + 1
	if len(text) < n {
		return false
	}
	for i := 0; i <= len(text)-n; i++ {
		if i > 0 && isASCIIAlnum(text[i-1]) {
			continue
		}
		if text[i+len(idPrefix)] == '-' && asciiEqualFold(text[i:i+len(idPrefix)], idPrefix) {
			return true
		}
	}
	return false
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'a' && ca <= 'z' {
			ca -= 'a' - 'A'
		}
		if cb >= 'a' && cb <= 'z' {
			cb -= 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// redactImpliedPrefixProblem returns p unchanged unless its message contains
// "<idPrefix>-" at a token start. When it does, raw text is not quoted and no
// characters are deleted from quoted text; instead the message names the field
// or code without quoting the offending text (A4, N8).
func redactImpliedPrefixProblem(p domain.EntryProblem, idPrefix string) domain.EntryProblem {
	if !containsImpliedPrefixToken(p.Message, idPrefix) {
		return p
	}
	for _, prefix := range []string{"key \"", "invalid set \""} {
		if strings.HasPrefix(p.Message, prefix) {
			rest := p.Message[len(prefix):]
			if end := strings.IndexByte(rest, '"'); end > 0 {
				key := rest[:end]
				if !containsImpliedPrefixToken(key, idPrefix) {
					p.Message = fmt.Sprintf("key %q failed validation (%s)", key, p.Code)
					return p
				}
			}
		}
	}
	switch p.Code {
	case domain.CodeEntryStatus:
		p.Message = fmt.Sprintf("key %q failed validation (%s)", "status", p.Code)
		return p
	case domain.CodeEntrySuperseded:
		p.Message = fmt.Sprintf("key %q failed validation (%s)", "superseded_by", p.Code)
		return p
	}
	p.Message = fmt.Sprintf("entry validation failed (%s)", p.Code)
	return p
}

func redactImpliedPrefixProblems(problems []domain.EntryProblem, idPrefix string) []domain.EntryProblem {
	if len(problems) == 0 {
		return problems
	}
	out := make([]domain.EntryProblem, len(problems))
	for i, p := range problems {
		out[i] = redactImpliedPrefixProblem(p, idPrefix)
	}
	return out
}

// canonicalizeInputID normalises a user-supplied entry ID per section 2.2 / W9.
func canonicalizeInputID(raw, idPrefix string) (string, bool) {
	return domain.CanonicalizeEntryID(raw, idPrefix)
}

// canonicalizeInputPrefix normalises a user-supplied entry prefix per section
// 2.2 / A4: trims surrounding space, strips an optional leading "<idPrefix>-",
// and upper-cases the bare prefix.
func canonicalizeInputPrefix(raw, idPrefix string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	canonID, ok := domain.CanonicalizeEntryID(trimmed+"-1", idPrefix)
	if !ok {
		return "", false
	}
	prefix, _, _, ok := domain.ParseEntryID(canonID)
	return prefix, ok
}

// parsePositiveInt parses a strictly positive decimal integer for --limit.
func parsePositiveInt(raw string) (int, bool) {
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// parseOptionArg splits an option token into its name, optional inline value,
// and whether an inline `=` was present.
func splitOption(arg string) (name, value string, hasValue bool) {
	return strings.Cut(arg, "=")
}
