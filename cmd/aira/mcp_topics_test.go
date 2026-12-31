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
// Raised from 1536 for AIRA-439 (reason in the spec, Owner answer 4's row).
const mcpInstructionsByteBudget = 1700

// verifies: AIRA-387, AIRA-397 — the instructions fit the byte budget, measured on the
// wire. Mutation: append a sentence to the constant -> red.
func TestMCPInstructionsFitTheByteBudget(t *testing.T) {
	if got := len(mcpWireInstructions(t)); got > mcpInstructionsByteBudget {
		t.Fatalf("MCP instructions are %d bytes, budget %d", got, mcpInstructionsByteBudget)
	}
}

// verifies: AIRA-387, AIRA-249, AIRA-397 — every line of the wire instructions,
// verbatim: the five rules every connected agent must hold without a help
// lookup (constants interpolated where the runner owns the text), and a Topics
// line naming every guide topic in guide order, read from GuideTopics itself
// rather than the helper the server uses. A verbatim pin replaces clause
// fragments, which let rewordings through. Mutation: any edit to a rule, or a
// topic dropped from the line -> red.
func TestMCPInstructionsAreTheCriticalRulesVerbatim(t *testing.T) {
	var topics []string
	for _, topic := range core.GuideTopics() {
		topics = append(topics, topic.Name)
	}
	want := []string{
		"AIRA rules for every agent here:",
		"",
		"1. Run memory-heavy commands (builds, tests, data loads) as `aira confine --name <unique> -- <cmd>`: it is capped in its own scope (an escaped process is not: heed `" + runner.ConfineWarningPrefix + "`). This MCP server has no tool that launches a confined job. Only jobs launched through `aira confine`, `aira drain wait` and intel `diff_diagnostics` wait for admission; ticket, board and other intel calls never do. `docker run` containers are never contained (`sh -c`, compose, sudo and global-flag forms get no warning): use `aira confine -- podman run`.",
		"2. SIGINT or SIGTERM to a job's supervisor kills its whole tree (no graceful shutdown). Name every job and stop it with `aira confine --kill <name>` or the `" + mcpConfineKillTool + "` tool (name, supervisor PID or scope id; ownership-checked, kills only that job's scope), not kill, pkill or killall. Plain kill only for a process not run under aira confine (save its PID at start). Never stop or restart `aira.slice`.",
		"3. Read `confine:` stderr lines: `terminated-by=" + runner.ConfineTerminatedOOM + "` is a memory kill, not a test result; do what its advisory line says (re-run, raise your pin, or `aira confine --budget`). By default omit `--memory-reserve`; leave `--priority` unset.",
		"4. Schema-1 project: start only tickets `aira ready` reports `ready:true`; backlog with `aira create <title> --hold`; clear a hold only on the owner's word. Schema 2: no readiness claim; follow project rules.",
		"5. `unevaluated` (not established) is not a pass, not zero.",
		"",
		"`aira skill guide <topic>`. Topics: " + strings.Join(topics, ", ") + ".",
	}
	got := strings.Split(mcpWireInstructions(t), "\n")
	if len(got) != len(want) {
		t.Fatalf("MCP instructions have %d lines, want %d:\n%s", len(got), len(want), strings.Join(got, "\n"))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("MCP instructions line %d:\n got: %s\nwant: %s", i+1, got[i], want[i])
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
