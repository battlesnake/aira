package entry

import (
	"strings"
	"testing"
)

// verifies: AIRA-395, AIRA-403
func TestSchema2TicketArgumentsRefused(t *testing.T) {
	t.Run("grep", func(t *testing.T) {
		refusedCases := []struct {
			name string
			args map[string]any
		}{
			{name: "no args", args: nil},
			{name: "empty kind", args: map[string]any{"query": "BL-683", "kind": ""}},
			{name: "kind ticket", args: map[string]any{"query": "BL-683", "kind": "ticket"}},
			{name: "kind TICKET uppercase", args: map[string]any{"query": "BL-683", "kind": "TICKET"}},
			{name: "kind unknown", args: map[string]any{"query": "BL-683", "kind": "entry"}},
		}
		for _, tc := range refusedCases {
			t.Run("refused/"+tc.name, func(t *testing.T) {
				msg, refused := Guard("grep", tc.args, "")
				if !refused {
					t.Fatalf("Guard(grep, %v) refused=false, want true", tc.args)
				}
				if !strings.Contains(msg, "git grep -n -F -e <text> -- <store.dir>") {
					t.Fatalf("grep refusal %q missing git grep guidance", msg)
				}
				if !strings.Contains(msg, "aira refs <ID>") {
					t.Fatalf("grep refusal %q missing aira refs guidance", msg)
				}
				msgWithDir, refusedWithDir := Guard("grep", tc.args, "docs/ledger")
				if !refusedWithDir {
					t.Fatalf("Guard(grep, %v, docs/ledger) refused=false, want true", tc.args)
				}
				if !strings.Contains(msgWithDir, "git grep -n -F -e <text> -- docs/ledger") {
					t.Fatalf("grep refusal with storeDir %q missing '-- docs/ledger'", msgWithDir)
				}
			})
		}

		allowedCases := []struct {
			name string
			args map[string]any
		}{
			{name: "kind rant", args: map[string]any{"query": "slow", "kind": "rant"}},
			{name: "kind RANT", args: map[string]any{"query": "slow", "kind": "RANT"}},
			{name: "kind finding", args: map[string]any{"query": "race", "kind": "finding"}},
			{name: "kind Finding", args: map[string]any{"query": "race", "kind": "Finding"}},
		}
		for _, tc := range allowedCases {
			t.Run("allowed/"+tc.name, func(t *testing.T) {
				if msg, refused := Guard("grep", tc.args, ""); refused {
					t.Fatalf("Guard(grep, %v) unexpectedly refused: %q", tc.args, msg)
				}
			})
		}
	})

	t.Run("import", func(t *testing.T) {
		if msg, refused := Guard("import", map[string]any{"file": "t.jsonl", "tickets": true}, ""); !refused || msg == "" {
			t.Fatalf("Guard(import --tickets) = (%q, %v), want refused", msg, refused)
		}
		for _, args := range []map[string]any{
			nil,
			{"file": "f.jsonl"},
			{"file": "f.jsonl", "tickets": false},
		} {
			if msg, refused := Guard("import", args, ""); refused {
				t.Fatalf("Guard(import, %v) unexpectedly refused: %q", args, msg)
			}
		}
	})

	t.Run("find", func(t *testing.T) {
		refusedCases := []struct {
			name string
			args map[string]any
		}{
			{name: "add with ticket", args: map[string]any{"subverb": "add", "ticket": "BL-683"}},
			{name: "add without ticket", args: map[string]any{"subverb": "add"}},
			{name: "ADD uppercase", args: map[string]any{"subverb": "ADD"}},
			{name: "non-empty ticket on ls", args: map[string]any{"subverb": "ls", "ticket": "BL-683"}},
		}
		for _, tc := range refusedCases {
			t.Run("refused/"+tc.name, func(t *testing.T) {
				if msg, refused := Guard("find", tc.args, ""); !refused || msg == "" {
					t.Fatalf("Guard(find, %v) = (%q, %v), want refused", tc.args, msg, refused)
				}
			})
		}

		allowedCases := []struct {
			name string
			args map[string]any
		}{
			{name: "ls", args: map[string]any{"subverb": "ls", "query": "disposition:open"}},
			{name: "show", args: map[string]any{"subverb": "show", "selector": "F-1"}},
			{name: "set", args: map[string]any{"subverb": "set", "selector": "F-1", "disposition": "waived"}},
		}
		for _, tc := range allowedCases {
			t.Run("allowed/"+tc.name, func(t *testing.T) {
				if msg, refused := Guard("find", tc.args, ""); refused {
					t.Fatalf("Guard(find, %v) unexpectedly refused: %q", tc.args, msg)
				}
			})
		}
	})

	t.Run("rant", func(t *testing.T) {
		refusedCases := []struct {
			name string
			args map[string]any
		}{
			{
				name: "untargeted capture refs []string ticket",
				args: map[string]any{"subverb": "capture", "text": "x", "refs": []string{"ticket:BL-683"}},
			},
			{
				name: "untargeted capture refs []any ticket (MCP/JSON)",
				args: map[string]any{"subverb": "capture", "text": "x", "refs": []any{"finding:F-1", "ticket:BL-683"}},
			},
			{
				name: "untargeted capture refs uppercase TICKET",
				args: map[string]any{"subverb": "capture", "text": "x", "refs": []string{"TICKET:BL-683"}},
			},
			{
				name: "untargeted capture refs padded case-insensitive",
				args: map[string]any{"subverb": "capture", "text": "x", "refs": []string{"  Ticket : BL-683 "}},
			},
			{
				name: "untargeted capture refs string form",
				args: map[string]any{"subverb": "capture", "text": "x", "refs": "finding:F-1,ticket:BL-683"},
			},
			{
				name: "untargeted review resolved_by ticket",
				args: map[string]any{"subverb": "review", "selector": "RANT-1", "outcome": "planned", "resolved_by": "ticket:BL-683"},
			},
			{
				name: "untargeted review resolved_by uppercase TICKET",
				args: map[string]any{"subverb": "review", "selector": "RANT-1", "outcome": "planned", "resolved_by": "TICKET:BL-683"},
			},
			{
				name: "whitespace-only project and prefix still untargeted",
				args: map[string]any{"subverb": "capture", "text": "x", "project": "   ", "prefix": "\t", "refs": []string{"ticket:BL-683"}},
			},
		}
		for _, tc := range refusedCases {
			t.Run("refused/"+tc.name, func(t *testing.T) {
				if msg, refused := Guard("rant", tc.args, ""); !refused || msg == "" {
					t.Fatalf("Guard(rant, %v) = (%q, %v), want refused", tc.args, msg, refused)
				}
			})
		}

		allowedCases := []struct {
			name string
			args map[string]any
		}{
			{
				name: "targeted by prefix with ticket ref",
				args: map[string]any{"subverb": "capture", "text": "x", "prefix": "AIRA", "refs": []string{"ticket:AIRA-387"}},
			},
			{
				name: "targeted by project with ticket ref",
				args: map[string]any{"subverb": "capture", "text": "x", "project": "proj-aira", "refs": []string{"ticket:AIRA-387"}},
			},
			{
				name: "targeted review by prefix with ticket resolved_by",
				args: map[string]any{"subverb": "review", "selector": "RANT-1", "prefix": "AIRA", "resolved_by": "ticket:AIRA-387"},
			},
			{
				name: "targeted review by project with ticket resolved_by",
				args: map[string]any{"subverb": "review", "selector": "RANT-1", "project": "proj-aira", "resolved_by": "ticket:AIRA-387"},
			},
			{
				name: "untargeted capture with finding ref",
				args: map[string]any{"subverb": "capture", "text": "x", "refs": []string{"finding:F-1"}},
			},
			{
				name: "untargeted review with finding resolved_by",
				args: map[string]any{"subverb": "review", "selector": "RANT-1", "resolved_by": "finding:F-1"},
			},
			{
				name: "untargeted ls",
				args: map[string]any{"subverb": "ls"},
			},
			{
				name: "untargeted capture without refs",
				args: map[string]any{"subverb": "capture", "text": "slow build"},
			},
		}
		for _, tc := range allowedCases {
			t.Run("allowed/"+tc.name, func(t *testing.T) {
				if msg, refused := Guard("rant", tc.args, ""); refused {
					t.Fatalf("Guard(rant, %v) unexpectedly refused: %q", tc.args, msg)
				}
			})
		}
	})
}

// verifies: AIRA-395, AIRA-403
func TestSchema2GuardMessagesAndPassthrough(t *testing.T) {
	checks := []struct {
		verb        string
		wantContain []string
	}{
		{verb: "ready", wantContain: []string{"readiness", "own rules"}},
		{verb: "id", wantContain: []string{"aira create"}},
		{verb: "count", wantContain: []string{"aira list --all"}},
		{verb: "req", wantContain: []string{"list", "show", "set", "create"}},
		{verb: "check", wantContain: []string{"aira check --store"}},
		{verb: "show", wantContain: []string{"aira show"}},
		{verb: "list", wantContain: []string{"aira list"}},
		{verb: "create", wantContain: []string{"aira create"}},
		{verb: "set", wantContain: []string{"aira set"}},
		{verb: "mv", wantContain: []string{"aira mv"}},
	}
	for _, tc := range checks {
		msg, refused := Guard(tc.verb, nil, "")
		if !refused {
			t.Fatalf("Guard(%q, nil) refused=false, want true", tc.verb)
		}
		for _, substr := range tc.wantContain {
			if !strings.Contains(msg, substr) {
				t.Errorf("Guard(%q) message %q missing %q", tc.verb, msg, substr)
			}
		}
		if strings.Contains(msg, "FEE-") {
			t.Errorf("Guard(%q) message %q leaked implied prefix", tc.verb, msg)
		}
	}

	// Non-dispatch transport verbs and unknown verbs must pass through.
	for _, verb := range []string{"watch", "version", "unknown-verb"} {
		if msg, refused := Guard(verb, nil, ""); refused {
			t.Fatalf("Guard(%q, nil) unexpectedly refused: %q", verb, msg)
		}
	}
}
