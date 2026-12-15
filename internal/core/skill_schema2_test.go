package core

import (
	"strings"
	"testing"
)

// verifies: AIRA-397 — the agent guide and installed skill scope the tickets
// and worktrees sections to schema-1 projects directly after their unchanged
// headings, and state that a schema-2 project has no claims so usage-mod spend
// reads `none`. Mutations: drop or reword either opening sentence, insert prose
// between a heading and its opening sentence, rename a heading so
// GuideTopicSection stops matching, or drop the usage-mod sentence -> red.
func TestGuideScopesTicketSectionsToSchema1(t *testing.T) {
	artifacts, err := GenerateSkillArtifacts(New(nil).DispatchDescriptors())
	if err != nil {
		t.Fatal(err)
	}

	const (
		ticketsHeading = "## Backlog and release discipline: build only `ready:true` tickets"
		ticketsOpening = "This section is for a schema-1 project. On a project with an entry store (schema 2), aira makes no readiness claim and has no hold, the verbs below are refused (`E_ENTRY_UNSUPPORTED`), and the project's own rules apply; `aira help` lists the entry verbs."

		worktreesHeading = "## Worktrees: register when you start, audit before you remove"
		worktreesOpening = "This section is for a schema-1 project. On a project with an entry store (schema 2), `claim`, `worktree register` and `worktree audit` are refused (`E_ENTRY_UNSUPPORTED`)."

		usageAnchor   = "Ticket attribution needs a LIVE lease in the worktree the Claude session was launched from: a lease expires after its TTL (default 15 minutes) unless `aira heartbeat` renews it, so heartbeat while you work, and claim from the session's own worktree; otherwise that spend reads `none`."
		usageSentence = "A schema-2 project has no claims, so its spend reads `none`."
	)

	// Verify both the generated Agent Guide and installed SKILL.md carry the
	// schema-1 scoping text directly after each exact heading, and the usage-mod
	// sentence directly after the ticket attribution sentence.
	for name, doc := range map[string]string{
		"guide":    string(artifacts.Guide),
		"SKILL.md": string(artifacts.SkillMD),
	} {
		wantTicketsPrefix := ticketsHeading + "\n\n" + ticketsOpening
		if !strings.Contains(doc, wantTicketsPrefix) {
			t.Errorf("%s missing schema-1 scoping opening directly after tickets heading:\nwant substring: %q", name, wantTicketsPrefix)
		}
		wantWorktreesPrefix := worktreesHeading + "\n\n" + worktreesOpening
		if !strings.Contains(doc, wantWorktreesPrefix) {
			t.Errorf("%s missing schema-1 scoping opening directly after worktrees heading:\nwant substring: %q", name, wantWorktreesPrefix)
		}
		wantUsage := usageAnchor + " " + usageSentence
		if !strings.Contains(doc, wantUsage) {
			t.Errorf("%s missing schema-2 usage-mod sentence after ticket attribution sentence:\nwant substring: %q", name, wantUsage)
		}
	}

	// Also verify GuideTopicSection still resolves both topics by their unchanged
	// headings and starts each topic body with the exact opening sentence.
	for _, tc := range []struct {
		topic   string
		heading string
		opening string
	}{
		{topic: "tickets", heading: ticketsHeading, opening: ticketsOpening},
		{topic: "worktrees", heading: worktreesHeading, opening: worktreesOpening},
	} {
		section, ok := GuideTopicSection(artifacts.Guide, tc.topic)
		if !ok {
			t.Fatalf("GuideTopicSection(%q) did not resolve; heading must remain unchanged", tc.topic)
		}
		wantPrefix := tc.heading + "\n\n" + tc.opening
		if !strings.HasPrefix(section, wantPrefix) {
			t.Errorf("GuideTopicSection(%q) does not start with heading + opening sentence:\n got: %.300q\nwant prefix: %q", tc.topic, section, wantPrefix)
		}
	}

	limitsSection, ok := GuideTopicSection(artifacts.Guide, "limits")
	if !ok {
		t.Fatal("GuideTopicSection(\"limits\") did not resolve")
	}
	if !strings.Contains(limitsSection, usageAnchor+" "+usageSentence) {
		t.Errorf("GuideTopicSection(\"limits\") missing schema-2 usage-mod sentence after ticket attribution sentence")
	}
}
