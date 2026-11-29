package runner

import "testing"

// verifies: AIRA-280 / AIRA-384 — ConfineHistoryCursor.After is a strict
// bytewise order on (kind, repo, signature).
func TestConfineHistoryCursorAfter(t *testing.T) {
	for _, tc := range []struct {
		name         string
		c, other     ConfineHistoryCursor
		wantAfter    bool
		wantReversed bool
	}{
		{"same", ConfineHistoryCursor{Kind: "confine", Signature: "a"}, ConfineHistoryCursor{Kind: "confine", Signature: "a"}, false, false},
		{"same with repo", ConfineHistoryCursor{Kind: "confine", Repo: "0123", Signature: "a"}, ConfineHistoryCursor{Kind: "confine", Repo: "0123", Signature: "a"}, false, false},
		{"later signature", ConfineHistoryCursor{Kind: "confine", Signature: "b"}, ConfineHistoryCursor{Kind: "confine", Signature: "a"}, true, false},
		{"earlier signature", ConfineHistoryCursor{Kind: "confine", Signature: "a"}, ConfineHistoryCursor{Kind: "confine", Signature: "b"}, false, true},
		{"later repo, smaller signature", ConfineHistoryCursor{Kind: "confine", Repo: "bbbb", Signature: "aaa"}, ConfineHistoryCursor{Kind: "confine", Repo: "aaaa", Signature: "zzz"}, true, false},
		{"non-empty repo after empty repo", ConfineHistoryCursor{Kind: "confine", Repo: "0001", Signature: "aaa"}, ConfineHistoryCursor{Kind: "confine", Repo: "", Signature: "zzz"}, true, false},
		{"later kind, smaller repo and signature", ConfineHistoryCursor{Kind: "pytest-worker", Repo: "aaaa", Signature: "aaa"}, ConfineHistoryCursor{Kind: "confine", Repo: "zzzz", Signature: "zzz"}, true, false},
		{"earlier kind, larger signature", ConfineHistoryCursor{Kind: "confine", Signature: "zzz"}, ConfineHistoryCursor{Kind: "pytest-worker", Signature: "aaa"}, false, true},
	} {
		if got := tc.c.After(tc.other); got != tc.wantAfter {
			t.Errorf("%s: %v.After(%v) = %v, want %v", tc.name, tc.c, tc.other, got, tc.wantAfter)
		}
		if got := tc.other.After(tc.c); got != tc.wantReversed {
			t.Errorf("%s: reversed After = %v, want %v", tc.name, got, tc.wantReversed)
		}
	}
}
