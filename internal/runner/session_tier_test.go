package runner

import (
	"strings"
	"testing"
)

// verifies: AIRA-434 — the one tier vocabulary: five names, best first, each
// parsing back to itself, ranks strictly increasing from 0, and the zero value
// the default, so a session absent from a map reads as medium. Mutations: swap
// two names; move the zero value; add a level without a name.
func TestSessionTierVocabulary(t *testing.T) {
	tiers := SessionTiers()
	if got := strings.Join(SessionTierNames(), ","); got != "highest,high,medium,low,lowest" {
		t.Fatalf("names %s", got)
	}
	if len(tiers) != 5 {
		t.Fatalf("%d tiers, want 5", len(tiers))
	}
	for rank, tier := range tiers {
		if tier.Rank() != rank {
			t.Fatalf("%s ranks %d, want %d", tier, tier.Rank(), rank)
		}
		parsed, ok := ParseSessionTier(tier.String())
		if !ok || parsed != tier {
			t.Fatalf("%s parses to %s ok=%v", tier, parsed, ok)
		}
	}
	var absent SessionTier
	if absent != SessionTierMedium || map[string]SessionTier{}["nobody"].String() != "medium" {
		t.Fatalf("the zero value is %s, want medium", absent)
	}
	for _, text := range []string{"", "High", "urgent", " high", "2", "HIGHEST"} {
		if tier, ok := ParseSessionTier(text); ok || tier != SessionTierMedium {
			t.Fatalf("%q parsed as %s ok=%v", text, tier, ok)
		}
	}
	if got := strings.Join(MarkedSessionTierNames(), ","); got != "highest,high,low,lowest" {
		t.Fatalf("stored names %s", got)
	}
}

// verifies: AIRA-434 — Step moves towards highest for a negative delta and is
// clamped at both ends, whatever the delta. Mutations: no clamp; sign swapped.
func TestSessionTierStepIsClamped(t *testing.T) {
	for _, test := range []struct {
		from  SessionTier
		delta int
		want  SessionTier
	}{
		{SessionTierMedium, -1, SessionTierHigh}, {SessionTierHigh, -1, SessionTierHighest},
		{SessionTierHighest, -1, SessionTierHighest}, {SessionTierMedium, 1, SessionTierLow},
		{SessionTierLow, 1, SessionTierLowest}, {SessionTierLowest, 1, SessionTierLowest},
		{SessionTierLowest, -300, SessionTierHighest}, {SessionTierHighest, 300, SessionTierLowest},
	} {
		if got := test.from.Step(test.delta); got != test.want {
			t.Fatalf("%s step %d = %s, want %s", test.from, test.delta, got, test.want)
		}
	}
}

// verifies: AIRA-434 — the validator accepts exactly the listed names and its
// refusal names them all. Mutation: a hand-written name list in the validator.
func TestValidateConfineSessionTierArgsFollowsTheList(t *testing.T) {
	for _, name := range SessionTierNames() {
		if err := ValidateConfineSessionTierArgs("field", name); err != nil {
			t.Fatalf("%s refused: %v", name, err)
		}
	}
	err := ValidateConfineSessionTierArgs("field", "urgent")
	if err == nil || !strings.Contains(err.Error(), "E_CONFINE_ARGUMENT_INVALID") || !strings.Contains(err.Error(), strings.Join(SessionTierNames(), ", ")) {
		t.Fatalf("refusal %v does not name the five tiers", err)
	}
}
