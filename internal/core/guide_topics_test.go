package core

import (
	"fmt"
	"strings"
	"testing"

	"aira/internal/runner"
)

func generatedGuide(t *testing.T) string {
	t.Helper()
	artifacts, err := GenerateSkillArtifacts(New(nil).DispatchDescriptors())
	if err != nil {
		t.Fatal(err)
	}
	return string(artifacts.Guide)
}

func guideHeadingLines(guide string) []string {
	var headings []string
	for _, line := range strings.Split(guide, "\n") {
		if strings.HasPrefix(line, "## ") {
			headings = append(headings, strings.TrimPrefix(line, "## "))
		}
	}
	return headings
}

// verifies: AIRA-387 — the topic slice IS the guide's heading list: every
// topic heading is a heading line exactly once, in guide order, every guide
// heading but Actions is a topic, and names are unique. Mutations: rename a
// heading in renderMarkdownBody, or add a heading without a topic -> red.
func TestGuideTopicsAreTheGuideHeadingsInOrder(t *testing.T) {
	guide := generatedGuide(t)
	var want []string
	for _, heading := range guideHeadingLines(guide) {
		if heading != "Actions" {
			want = append(want, heading)
		}
	}
	topics := GuideTopics()
	var got []string
	names := map[string]bool{}
	for _, topic := range topics {
		got = append(got, topic.Heading)
		if topic.Name == "" || names[topic.Name] {
			t.Errorf("topic name %q is empty or repeated", topic.Name)
		}
		names[topic.Name] = true
		if count := strings.Count(guide, "\n## "+topic.Heading+"\n"); count != 1 {
			t.Errorf("topic %s: heading %q is a heading line %d times, want 1", topic.Name, topic.Heading, count)
		}
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("topic headings differ from the guide's headings\n got: %q\nwant: %q", got, want)
	}
}

// verifies: AIRA-387 — the topic sections partition the guide's prose: the
// title, every section in order, then Actions, rebuild the guide byte for byte,
// so no paragraph is lost between topics. Mutation: stop a section one line
// early -> red.
func TestGuideTopicSectionsPartitionTheGuide(t *testing.T) {
	guide := generatedGuide(t)
	first := strings.Index(guide, "\n## ") + 1
	actions := strings.Index(guide, "\n## Actions\n") + 1
	if first <= 0 || actions <= 0 {
		t.Fatal("guide has no headings or no Actions section")
	}
	var rebuilt strings.Builder
	rebuilt.WriteString(guide[:first])
	for _, topic := range GuideTopics() {
		section, ok := GuideTopicSection([]byte(guide), topic.Name)
		if !ok || strings.TrimSpace(strings.TrimPrefix(section, "## "+topic.Heading)) == "" {
			t.Fatalf("topic %s has no section text", topic.Name)
		}
		rebuilt.WriteString(section)
	}
	rebuilt.WriteString(guide[actions:])
	if rebuilt.String() != guide {
		t.Fatal("the topic sections do not rebuild the guide byte for byte")
	}
	if _, ok := GuideTopicSection([]byte(guide), "no-such-topic"); ok {
		t.Fatal("an unknown topic resolved")
	}
}

// verifies: AIRA-387 — text formatted at run time renders inside its topic,
// because topics are cut from the rendered guide: the RAM panel paragraph that
// lines 355-356 write in two calls carries the busy-percent constant, and the
// honesty topic carries every stable code and exit-code line from the
// contract. Mutations: cut topics from source strings, or move the contract
// lines to another heading -> red.
func TestGuideTopicSectionsCarryRuntimeFormattedText(t *testing.T) {
	guide := []byte(generatedGuide(t))
	top, ok := GuideTopicSection(guide, "top")
	if !ok {
		t.Fatal("no top topic")
	}
	for _, want := range []string{
		"`aira top` lists the jobs still WAITING",
		fmt.Sprintf("is %d%% or more", runner.ConfineBoxCPUBusyPercent),
		"The RAM markers read `soft`",
	} {
		if !strings.Contains(top, want) {
			t.Errorf("top topic lacks %q", want)
		}
	}
	honesty, ok := GuideTopicSection(guide, "honesty")
	if !ok {
		t.Fatal("no honesty topic")
	}
	contract := ResponseContract()
	for _, code := range contract.StableCodes {
		if !strings.Contains(honesty, "`"+code+"`") {
			t.Errorf("honesty topic lacks stable code %s", code)
		}
	}
	for code, exit := range contract.ExitCodes {
		if !strings.Contains(honesty, fmt.Sprintf("- `%s`: `%d`\n", code, exit)) {
			t.Errorf("honesty topic lacks exit line for %s", code)
		}
	}
	for _, topic := range GuideTopics() {
		section, _ := GuideTopicSection(guide, topic.Name)
		if strings.Contains(section, "%!") || strings.Contains(section, "%d") || strings.Contains(section, "%%") {
			t.Errorf("topic %s carries an unformatted verb", topic.Name)
		}
	}

	intel, ok := GuideTopicSection(guide, "intel")
	if !ok {
		t.Fatal("no intel topic")
	}
	for _, want := range []string{
		"targets[]",
		"--targets",
		"index_hint|map",
		"--op map",
		"aira intel embed",
		"aira intel metrics",
		"aira intel doctor",
		"aira-intel gpu-cmd",
	} {
		if !strings.Contains(intel, want) {
			t.Errorf("intel topic lacks %q", want)
		}
	}
}
