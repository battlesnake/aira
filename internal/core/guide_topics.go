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
