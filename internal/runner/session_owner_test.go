package runner

import "testing"

// verifies: AIRA-418 — the kind comes from the one table, in its order, and an
// unusable value establishes nothing.
func TestSessionHarnessKindFromEnv(t *testing.T) {
	for _, harness := range SessionHarnesses() {
		for _, variable := range harness.EnvVars {
			t.Setenv(variable, "")
		}
	}
	if got := SessionHarnessKindFromEnv(); got != UnknownHarness {
		t.Fatalf("kind = %q, want %q", got, UnknownHarness)
	}
	t.Setenv("OPENCODE_SESSION_ID", "---")
	if got := SessionHarnessKindFromEnv(); got != UnknownHarness {
		t.Fatalf("kind from an unusable value = %q, want %q", got, UnknownHarness)
	}
	table := SessionHarnesses()
	for index := len(table) - 1; index >= 0; index-- {
		t.Setenv(table[index].EnvVars[0], "ses_0123456789")
		if got := SessionHarnessKindFromEnv(); got != table[index].Name || !IsSessionHarness(got) {
			t.Fatalf("kind = %q, want %q", got, table[index].Name)
		}
	}
	if IsSessionHarness(UnknownHarness) {
		t.Fatal("unknown is not a harness")
	}
}
