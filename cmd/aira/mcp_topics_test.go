package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"aira/internal/core"
	"aira/internal/runner"
)

// mcpInstructionsByteBudget is the hard cap on the MCP initialize
// instructions, which reach every connected agent's context (owner
// 2026-12-12, AIRA-387). Raising it needs a written reason in the spec or PR.
const mcpInstructionsByteBudget = 1536

// verifies: AIRA-387 — the instructions fit the byte budget, measured on the
// wire. Mutation: append a sentence to the constant -> red.
func TestMCPInstructionsFitTheByteBudget(t *testing.T) {
	if got := len(mcpWireInstructions(t)); got > mcpInstructionsByteBudget {
		t.Fatalf("MCP instructions are %d bytes, budget %d", got, mcpInstructionsByteBudget)
	}
}

// verifies: AIRA-387, AIRA-249 — the critical rules every connected agent must
// hold without running a help command. Mutation: drop any clause -> red.
func TestMCPInstructionsCarryTheCriticalRules(t *testing.T) {
	flat := strings.Join(strings.Fields(mcpWireInstructions(t)), " ")
	for _, want := range []string{
		"`aira confine -- <cmd>`: it is capped in its own scope (an escaped process is not: heed `" + runner.ConfineWarningPrefix + "`)",
		"no tool that launches a confined job",
		"`docker run` containers are never contained",
		"`sh -c`, compose, sudo and global-flag forms get no warning",
		"`podman run`",
		"A signal to a job's supervisor kills its whole tree (no graceful shutdown)",
		// Owner 2026-12-12: aira's ownership-checked kill, named, before any
		// POSIX kill; plain kill only for what aira did not launch.
		"Name every job (`aira confine --name <unique> -- <cmd>`)",
		"stop it with `aira confine --kill <name>` or the `" + mcpConfineKillTool + "` tool",
		"tool (name, supervisor PID or scope id; ownership-checked, kills only that job's scope), not kill, pkill or killall",
		"Plain kill only for a process not run under aira confine",
		"Never stop or restart `aira.slice`",
		"`terminated-by=" + runner.ConfineTerminatedOOM + "` is a memory kill, not a test result",
		// The runner's advisory line is authoritative: it alone knows whether a
		// re-run, a raised pin or a budget check is right (confine_linux.go).
		"its advisory line says what to do (re-run, raise your pin, or `aira confine --budget`): do it",
		"By default omit `--memory-reserve`",
		"leave `--priority` unset",
		"start only tickets `aira ready` reports as `ready:true`",
		"`aira create <title> --hold` and stop",
		// The original AIRA-249 authorization condition: inspecting a held ticket
		// is not an instruction to start it.
		"clear a hold only when the owner says that specific ticket should start",
		"`unevaluated` (AIRA could not establish it) is not a pass, not zero",
		"`aira skill guide <topic>`",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("MCP instructions lack %q:\n%s", want, flat)
		}
	}
	lower := strings.ToLower(flat)
	for _, banned := range []string{"never re-run", "do not re-run", "don't re-run", "always omit", "never pin"} {
		if strings.Contains(lower, banned) {
			t.Errorf("MCP instructions contradict the runner's advisories: %q", banned)
		}
	}
}

// mcpConfineKillTool is the kill tool the instructions name.
const mcpConfineKillTool = "aira_confine_kill"

// verifies: AIRA-387 — the kill tool the instructions name is registered under
// that exact name and takes the selector they describe. Mutation: rename the
// tool in the dispatch table -> red.
func TestMCPInstructionsNameTheRegisteredKillTool(t *testing.T) {
	var tools struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Properties map[string]json.RawMessage `json:"properties"`
				Required   []string                   `json:"required"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(mcpWireResult(t, "tools/list"), &tools); err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name != mcpConfineKillTool {
			continue
		}
		if _, ok := tool.InputSchema.Properties["selector"]; !ok || strings.Join(tool.InputSchema.Required, ",") != "selector" {
			t.Fatalf("%s does not take a required selector: %+v", mcpConfineKillTool, tool.InputSchema)
		}
		return
	}
	t.Fatalf("tools/list has no %s", mcpConfineKillTool)
}

// mcpInstructionTopics returns the names on the instructions' Topics line.
func mcpInstructionTopics(t *testing.T, instructions string) []string {
	t.Helper()
	_, list, found := strings.Cut(instructions, "Topics: ")
	if !found {
		t.Fatalf("MCP instructions name no topics:\n%s", instructions)
	}
	list = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(list), "."))
	var names []string
	for _, name := range strings.Split(list, ",") {
		names = append(names, strings.TrimSpace(name))
	}
	return names
}

// verifies: AIRA-387 — every topic the wire instructions name prints its own
// guide section through `aira skill guide <topic>`: exit 0, the topic's heading
// first, and body text after it. Mutations: hand-edit a name on the Topics
// line, or break the topic lookup -> red.
func TestEveryTopicTheMCPInstructionsNameResolves(t *testing.T) {
	headings := map[string]string{}
	for _, topic := range core.GuideTopics() {
		headings[topic.Name] = topic.Heading
	}
	names := mcpInstructionTopics(t, mcpWireInstructions(t))
	if len(names) == 0 {
		t.Fatal("no topics named")
	}
	for _, name := range names {
		var stdout, stderr bytes.Buffer
		if exit := Run([]string{"skill", "guide", name}, &stdout, &stderr); exit != 0 {
			t.Errorf("skill guide %s: exit=%d stderr=%s", name, exit, stderr.String())
			continue
		}
		heading, known := headings[name]
		first, body, _ := strings.Cut(stdout.String(), "\n")
		if !known || first != "## "+heading || strings.TrimSpace(body) == "" {
			t.Errorf("skill guide %s printed no section of its own (known=%v):\n%.200s", name, known, stdout.String())
		}
		if strings.Contains(stdout.String(), "\n## ") {
			t.Errorf("skill guide %s printed more than one section", name)
		}
	}
}

// verifies: AIRA-387 — an unknown topic is refused with a stable code, exit 2
// and the topic list, never a silent empty print or the whole guide; a topic
// with extra arguments is a usage error. Mutation: return the whole guide on a
// miss -> red.
func TestSkillGuideRefusesAnUnknownTopic(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if exit := Run([]string{"skill", "guide", "no-such-topic"}, &stdout, &stderr); exit != 2 {
		t.Fatalf("exit=%d, want 2", exit)
	}
	// The refusal lists exactly the topics the MCP instructions advertise.
	advertised := strings.Join(mcpInstructionTopics(t, mcpWireInstructions(t)), ", ")
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "E_SELECTOR_INVALID") || !strings.HasSuffix(strings.TrimSpace(stderr.String()), "topics: "+advertised) {
		t.Fatalf("stdout=%q stderr=%q, want the topic list %q", stdout.String(), stderr.String(), advertised)
	}
	stdout.Reset()
	stderr.Reset()
	if exit := Run([]string{"skill", "guide", "tickets", "extra"}, &stdout, &stderr); exit != 2 || stdout.Len() != 0 {
		t.Fatalf("extra argument: exit=%d stdout=%q", exit, stdout.String())
	}
}

// verifies: AIRA-387 — the owner's kill preference reads the same on the long
// faces: `aira confine --help` (the confine-kill summary) and the confine guide
// topic name aira's ownership-checked kill, CLI and MCP tool, before kill,
// pkill and killall, and keep plain kill for processes aira did not launch.
// Mutation: drop the sentence from either face -> red.
func TestKillPreferenceIsOnTheConfineFaces(t *testing.T) {
	var help bytes.Buffer
	if exit := runConfineHelpCommand(false, &help, io.Discard); exit != 0 {
		t.Fatalf("confine help exit=%d", exit)
	}
	if flat := strings.Join(strings.Fields(help.String()), " "); !strings.Contains(flat, "prefer it to kill, pkill and killall for anything launched through aira confine") {
		t.Errorf("confine help lacks the kill preference:\n%s", help.String())
	}
	var topic, stderr bytes.Buffer
	if exit := Run([]string{"skill", "guide", "confine"}, &topic, &stderr); exit != 0 {
		t.Fatalf("skill guide confine exit=%d stderr=%s", exit, stderr.String())
	}
	flat := strings.Join(strings.Fields(topic.String()), " ")
	for _, want := range []string{
		"`aira confine --kill <name|supervisor-pid|scope-id>`",
		"the `" + mcpConfineKillTool + "` MCP tool",
		"prefer them to `kill`, `pkill` and `killall` for anything launched through `aira confine`",
		"A plain `kill` is only for a process that was NOT run under `aira confine`",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("confine topic lacks %q", want)
		}
	}
}
