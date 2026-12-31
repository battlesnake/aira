package core

import "strings"

// AdmissionRule says which commands wait for admission. The MCP instructions and
// the guide topics about and waiting print it; cmd/aira's
// TestOnlyDocumentedVerbsReachAdmission checks it against the code. covers: AIRA-439
const AdmissionRule = "Only jobs launched through `aira confine`, `aira drain wait` and intel `diff_diagnostics` wait for admission; ticket, board and other intel calls never do."

// GuideTopic names one `## ` section of the generated agent guide. A topic's
// text is the rendered guide cut at its heading, so paragraphs formatted at run
// time (from the response contract or runner constants) appear exactly as the
// guide prints them. covers: AIRA-387.
type GuideTopic struct {
	Name    string
	Heading string
}

// guideTopics lists every guide heading except Actions, in guide order
// (pinned by TestGuideTopicsAreTheGuideHeadingsInOrder). The MCP instructions'
// Topics line is generated from it.
var guideTopics = []GuideTopic{
	{"about", "What AIRA is, and is not"},
	{"confine", "Confining heavy commands (mandatory)"},
	{"top", "The `aira top` RAM panel, --kill, --front and --resize"},
	{"detach", "Detached jobs, status, logs and exclusive runs"},
	{"priority", "Queue priority, session tiers and the small-job lane"},
	{"reserve", "Sizing a reserve"},
	{"limits", "Draining, deadlines, CPU slots and usage telemetry"},
	{"ci", "Container and CI hosts without systemd"},
	{"outcome", "Reading a confined job's outcome (an OOM kill is not a test result)"},
	{"first-run", "First runs, prior caps and the cpu-weight facet"},
	{"waiting", "Waiting for a job to finish (never poll `pgrep`)"},
	{"containers", "Containers under confine"},
	{"aitest", "Running pytest suites with aitest"},
	{"projects", "Coordination is opt-in per project"},
	{"tickets", "Backlog and release discipline: build only `ready:true` tickets"},
	{"worktrees", "Worktrees: register when you start, audit before you remove"},
	{"honesty", "Honesty contract"},
	{"intel", "Code and repo intelligence (`aira intel` and MCP intel tools)"},
	{"board", "Global agent messageboard (`aira msg` and `aira_msg`)"},
}

// GuideTopics returns the guide topics in guide order.
func GuideTopics() []GuideTopic {
	return append([]GuideTopic(nil), guideTopics...)
}

// GuideTopicNames returns the topic names in guide order.
func GuideTopicNames() []string {
	names := make([]string, len(guideTopics))
	for i, topic := range guideTopics {
		names[i] = topic.Name
	}
	return names
}

// GuideTopicSection returns the named topic's section of a rendered guide:
// its heading line through the line before the next `## ` heading.
func GuideTopicSection(guide []byte, name string) (string, bool) {
	for _, topic := range guideTopics {
		if topic.Name != name {
			continue
		}
		text := string(guide)
		heading := "\n## " + topic.Heading + "\n"
		start := strings.Index(text, heading)
		if start < 0 {
			return "", false
		}
		start++
		end := strings.Index(text[start+len(heading)-1:], "\n## ")
		if end < 0 {
			return text[start:], true
		}
		return text[start : start+len(heading)-1+end+1], true
	}
	return "", false
}

// ListingHelp is the one paragraph about the CLI's list options, printed by
// `aira help` and in the guide topic `about`.
//
// covers: AIRA-437
const ListingHelp = "Every command that prints a list (except `aira intel`) takes `--tsv [col,...]`, `--filter name=value`, `--rows <list>` and `--no-header`, so a script needs no jq. " +
	"`--tsv` prints a header, then one tab-separated line per row, with the given columns or else every field that is a single value. A name is a dotted path into the row (`record.name`); a list of values prints joined with commas. " +
	"`--filter` can be repeated and every one has to match: `name=value`, `name!=value` or `name~regexp` (RE2), compared as text; on a list of values `=` means contains. Without `--tsv` it prints the filtered JSON reply, with the row counts in `filter`. " +
	"A reply with several lists needs `--rows`, and the refusal names them. A field that no row has is refused, so a typo does not look like an empty result (a reply without rows is checked only if the command's rows have fixed fields). " +
	"`unevaluated` means that the reply marks the value, or an object around it, as not evaluated; an empty field means that the row has no value there. Tab, newline, carriage return and backslash in a value print as `\\t`, `\\n`, `\\r` and `\\\\`. " +
	"Errors and warnings go to stderr. `W_TRUNCATED` there means that the reply did not, or may not, hold every row: a filter sees only the rows in it, so it prints its matches and exits 3 (not established); narrow the command itself, for example `aira list status:planned`. " +
	"Queued jobs: `aira confine --list --rows queued --tsv name --no-header`. Sessions of one project: `aira msg agents --project web --tsv agent,last_seen`. Tickets that are ready: `aira ready --filter ready=true --tsv id,title`."
