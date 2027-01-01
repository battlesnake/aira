//go:build linux

package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

// verifies: AIRA-446
//
// A live scope whose directory cannot be opened reads no memory, peak or
// subtree state, so every one of those nulls is named unevaluated, not only
// rss, cap and cpu.
func TestUnopenableScopeMarksEveryMemoryNull(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a mode-000 directory")
	}
	slice := t.TempDir()
	scopeID := "CONFINE-gate-" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "@session-a"
	dir := filepath.Join(slice, ".aira-"+scopeID)
	if err := os.Mkdir(dir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	result, err := listConfines(t.Context(), slice, nil)
	if err != nil || len(result.Scopes) != 1 {
		t.Fatalf("list: %+v (%v), want one scope", result, err)
	}
	row := result.Scopes[0]
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	marked := map[string]bool{}
	for _, marker := range row.UnevaluatedFields {
		for _, field := range ConfineMarkerFields[marker] {
			marked[field] = true
		}
	}
	for _, field := range []string{"populated", "rss_bytes", "peak_rss", "subtree_populated", "cap", "cpu_usage_usec"} {
		if value, present := fields[field]; present && value != nil {
			t.Errorf("%s = %v, want null: the directory was never opened", field, value)
		}
		if !marked[field] {
			t.Errorf("%s is null without a marker (markers %q)", field, row.UnevaluatedFields)
		}
	}
	if slices.Contains(row.UnevaluatedFields, "age") {
		t.Errorf("age marked unevaluated for a past stamp: %q", row.UnevaluatedFields)
	}
}
