package entry

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"aira/internal/codes"
	"aira/internal/domain"
	"aira/internal/gitcontext"
)

// verifies: AIRA-394, AIRA-396, AIRA-398, AIRA-399, AIRA-401

func jsonRoundTrip(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal %T: %v", v, err)
	}
	return out
}

func sortedJSONKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func assertExactKeys(t *testing.T, label string, m map[string]any, want ...string) {
	t.Helper()
	got := sortedJSONKeys(m)
	expected := append([]string(nil), want...)
	sort.Strings(expected)
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("%s keys = %v, want %v", label, got, expected)
	}
}

func mustMap(t *testing.T, label string, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s: expected JSON object, got %T (%#v)", label, v, v)
	}
	return m
}

func mustSlice(t *testing.T, label string, v any) []any {
	t.Helper()
	s, ok := v.([]any)
	if !ok {
		t.Fatalf("%s: expected JSON array, got %T (%#v)", label, v, v)
	}
	return s
}

func mustString(t *testing.T, label string, v any) string {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("%s: expected JSON string, got %T (%#v)", label, v, v)
	}
	return s
}

func mustNumber(t *testing.T, label string, v any) float64 {
	t.Helper()
	n, ok := v.(float64)
	if !ok {
		t.Fatalf("%s: expected JSON number, got %T (%#v)", label, v, v)
	}
	return n
}

func mustBool(t *testing.T, label string, v any) bool {
	t.Helper()
	b, ok := v.(bool)
	if !ok {
		t.Fatalf("%s: expected JSON bool, got %T (%#v)", label, v, v)
	}
	return b
}

func conformanceProject(t *testing.T) Project {
	t.Helper()
	root := t.TempDir()
	storeDir := filepath.Join(root, "docs", "ledger")
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	conformanceDir := filepath.Join("..", "..", "conformance", "entry-v1")
	cfgBytes, err := os.ReadFile(filepath.Join(conformanceDir, "config.json"))
	if err != nil {
		t.Fatalf("read conformance config: %v", err)
	}
	var rawCfg struct {
		Project struct {
			IDPrefix string `json:"id_prefix"`
		} `json:"project"`
		Store domain.EntryStoreConfig `json:"store"`
	}
	if err := json.Unmarshal(cfgBytes, &rawCfg); err != nil {
		t.Fatalf("parse conformance config: %v", err)
	}

	examplesDir := filepath.Join(conformanceDir, "examples", "docs", "ledger")
	entries, err := os.ReadDir(examplesDir)
	if err != nil {
		t.Fatalf("read conformance examples: %v", err)
	}
	for _, de := range entries {
		data, err := os.ReadFile(filepath.Join(examplesDir, de.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(storeDir, de.Name()), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	initGitRepo(t, root)

	return Project{
		Root:      root,
		CommonDir: filepath.Join(root, ".git"),
		IDPrefix:  rawCfg.Project.IDPrefix,
		Store:     rawCfg.Store,
	}
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	runGitTest(t, dir, "init", "-q", ".")
	runGitTest(t, dir, "add", "-A")
	runGitTest(t, dir, "commit", "-q", "-m", "seed")
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{
		"-C", dir,
		"-c", "user.name=tester",
		"-c", "user.email=tester@invalid",
		"-c", "commit.gpgsign=false",
		"-c", "init.defaultBranch=master",
	}, args...)
	cmd := exec.Command("git", fullArgs...)
	cmd.Env = append(gitcontext.ScrubbedEnvironment(), "GIT_NO_LAZY_FETCH=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return string(out)
}

// TestEntryOutputContract pins the JSON key sets, value types, and exit codes
// of the entry-v1 output contract across show, list, check --store, refs, and
// HelpRows (section 4, Output and exit contract).
func TestEntryOutputContract(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	// 1. show contract.
	t.Run("show", func(t *testing.T) {
		res := Run(ctx, proj, "show", []string{"BL-4657"}, nil)
		if !res.OK || res.Code != "OK" || res.Exit != 0 {
			t.Fatalf("show BL-4657: %#v", res)
		}
		data := mustMap(t, "show.data", jsonRoundTrip(t, res.Data))
		assertExactKeys(t, "show.data", data, "rows", "missing")
		rows := mustSlice(t, "show.data.rows", data["rows"])
		missing := mustSlice(t, "show.data.missing", data["missing"])
		if len(rows) != 1 || len(missing) != 0 {
			t.Fatalf("show counts: rows=%d missing=%d", len(rows), len(missing))
		}
		row := mustMap(t, "show.row", rows[0])
		assertExactKeys(t, "show.row", row, "id", "class", "path", "fields", "title", "body", "problems")
		mustString(t, "show.row.id", row["id"])
		mustString(t, "show.row.class", row["class"])
		mustString(t, "show.row.path", row["path"])
		fields := mustMap(t, "show.row.fields", row["fields"])
		for k, v := range fields {
			mustString(t, "show.row.fields."+k, v)
		}
		mustString(t, "show.row.title", row["title"])
		mustString(t, "show.row.body", row["body"])
		mustSlice(t, "show.row.problems", row["problems"])
	})

	// 2. list contract (default omits body; --fields with body matches show).
	t.Run("list", func(t *testing.T) {
		res := Run(ctx, proj, "list", []string{"--all"}, nil)
		if !res.OK || res.Code != "OK" || res.Exit != 0 {
			t.Fatalf("list --all: %#v", res)
		}
		data := mustMap(t, "list.data", jsonRoundTrip(t, res.Data))
		assertExactKeys(t, "list.data", data, "rows", "total", "truncated")
		rows := mustSlice(t, "list.data.rows", data["rows"])
		total := mustNumber(t, "list.data.total", data["total"])
		truncated := mustBool(t, "list.data.truncated", data["truncated"])
		if int(total) != 10 || len(rows) != 10 || truncated {
			t.Fatalf("list --all: total=%v len=%d truncated=%v", total, len(rows), truncated)
		}
		row := mustMap(t, "list.row", rows[0])
		assertExactKeys(t, "list.row", row, "id", "class", "path", "fields", "title", "problems")
		mustString(t, "list.row.id", row["id"])
		mustString(t, "list.row.class", row["class"])
		mustString(t, "list.row.path", row["path"])
		mustMap(t, "list.row.fields", row["fields"])
		mustString(t, "list.row.title", row["title"])
		mustSlice(t, "list.row.problems", row["problems"])
	})

	// 3. check --store contract (PASS and FAIL with problem shape).
	t.Run("check", func(t *testing.T) {
		res := Run(ctx, proj, "check", []string{"--store"}, nil)
		if !res.OK || res.Code != "PASS" || res.Exit != 0 {
			t.Fatalf("check --store (clean): %#v", res)
		}
		data := mustMap(t, "check.data", jsonRoundTrip(t, res.Data))
		assertExactKeys(t, "check.data", data, "verdict", "entries", "problems")
		if v := mustString(t, "check.data.verdict", data["verdict"]); v != "pass" {
			t.Fatalf("verdict=%q, want pass", v)
		}
		mustNumber(t, "check.data.entries", data["entries"])
		probs := mustSlice(t, "check.data.problems", data["problems"])
		if len(probs) != 0 {
			t.Fatalf("expected 0 problems, got %d", len(probs))
		}

		badPath := filepath.Join(proj.Root, "docs", "ledger", "BL-9.md")
		if err := os.WriteFile(badPath, []byte("---\nstatus: queued\r\n---\nX.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Remove(badPath) }()

		failRes := Run(ctx, proj, "check", []string{"--store"}, nil)
		if !failRes.OK || failRes.Code != "FAIL" || failRes.Exit != 1 {
			t.Fatalf("check --store (fail): %#v", failRes)
		}
		failData := mustMap(t, "check.fail.data", jsonRoundTrip(t, failRes.Data))
		assertExactKeys(t, "check.fail.data", failData, "verdict", "entries", "problems")
		if v := mustString(t, "check.fail.data.verdict", failData["verdict"]); v != "fail" {
			t.Fatalf("verdict=%q, want fail", v)
		}
		failProbs := mustSlice(t, "check.fail.data.problems", failData["problems"])
		if len(failProbs) != 1 {
			t.Fatalf("expected 1 problem, got %d", len(failProbs))
		}
		p := mustMap(t, "problem", failProbs[0])
		assertExactKeys(t, "problem", p, "path", "id", "code", "message")
		mustString(t, "problem.path", p["path"])
		mustString(t, "problem.id", p["id"])
		mustString(t, "problem.code", p["code"])
		mustString(t, "problem.message", p["message"])
	})

	// 4. refs contract.
	t.Run("refs", func(t *testing.T) {
		res := Run(ctx, proj, "refs", []string{"BL-683"}, nil)
		if !res.OK || res.Code != "OK" || res.Exit != 0 {
			t.Fatalf("refs BL-683: %#v", res)
		}
		data := mustMap(t, "refs.data", jsonRoundTrip(t, res.Data))
		assertExactKeys(t, "refs.data", data,
			"definition", "superseded_by", "superseded_from",
			"entries", "files", "commits", "totals", "truncated")
		mustString(t, "refs.data.definition", data["definition"])
		if data["superseded_by"] != nil {
			t.Fatalf("refs BL-683 superseded_by = %#v, want nil", data["superseded_by"])
		}
		mustSlice(t, "refs.data.superseded_from", data["superseded_from"])
		mustSlice(t, "refs.data.entries", data["entries"])
		mustSlice(t, "refs.data.files", data["files"])
		commits := mustMap(t, "refs.data.commits", data["commits"])
		assertExactKeys(t, "refs.data.commits", commits, "count", "newest")
		mustNumber(t, "refs.data.commits.count", commits["count"])
		mustSlice(t, "refs.data.commits.newest", commits["newest"])
		totals := mustMap(t, "refs.data.totals", data["totals"])
		assertExactKeys(t, "refs.data.totals", totals, "entries", "files", "superseded_from")
		mustNumber(t, "refs.data.totals.entries", totals["entries"])
		mustNumber(t, "refs.data.totals.files", totals["files"])
		mustNumber(t, "refs.data.totals.superseded_from", totals["superseded_from"])
		mustBool(t, "refs.data.truncated", data["truncated"])
	})

	// 5. create, set, mv, note contracts (W6).
	t.Run("create_set_mv_note", func(t *testing.T) {
		createRes := Run(ctx, proj, "create", []string{"BL", "sev=P2", "--body-file", "-"}, strings.NewReader("**Contract entry.**\n"))
		if !createRes.OK || createRes.Code != "OK" || createRes.Exit != 0 {
			t.Fatalf("create: %#v", createRes)
		}
		cdata := mustMap(t, "create.data", jsonRoundTrip(t, createRes.Data))
		assertExactKeys(t, "create.data", cdata, "id", "path")
		createdID := mustString(t, "create.data.id", cdata["id"])
		createdPath := mustString(t, "create.data.path", cdata["path"])
		if createdID != "BL-4658" || createdPath != "docs/ledger/BL-4658.md" {
			t.Fatalf("create data = %#v", cdata)
		}

		setRes := Run(ctx, proj, "set", []string{createdID, "status=done"}, nil)
		if !setRes.OK || setRes.Code != "OK" || setRes.Exit != 0 {
			t.Fatalf("set: %#v", setRes)
		}
		sdata := mustMap(t, "set.data", jsonRoundTrip(t, setRes.Data))
		assertExactKeys(t, "set.data", sdata, "id", "path")
		mustString(t, "set.data.id", sdata["id"])
		mustString(t, "set.data.path", sdata["path"])

		mvRes := Run(ctx, proj, "mv", []string{createdID, "blocked"}, nil)
		if !mvRes.OK || mvRes.Code != "OK" || mvRes.Exit != 0 {
			t.Fatalf("mv: %#v", mvRes)
		}
		mdata := mustMap(t, "mv.data", jsonRoundTrip(t, mvRes.Data))
		assertExactKeys(t, "mv.data", mdata, "id", "path")
		mustString(t, "mv.data.id", mdata["id"])
		mustString(t, "mv.data.path", mdata["path"])

		noteRes := Run(ctx, proj, "note", []string{createdID, "--body-file", "-"}, strings.NewReader("Contract note.\n"))
		if !noteRes.OK || noteRes.Code != "OK" || noteRes.Exit != 0 {
			t.Fatalf("note: %#v", noteRes)
		}
		ndata := mustMap(t, "note.data", jsonRoundTrip(t, noteRes.Data))
		assertExactKeys(t, "note.data", ndata, "id", "path")
		mustString(t, "note.data.id", ndata["id"])
		mustString(t, "note.data.path", ndata["path"])

		// Validation refusal carries problems array in data.
		badSet := Run(ctx, proj, "set", []string{createdID, "status=retired"}, nil)
		if badSet.OK || badSet.Code != domain.CodeEntryStatus || badSet.Exit != 2 {
			t.Fatalf("bad set: %#v", badSet)
		}
		bdata := mustMap(t, "badset.data", jsonRoundTrip(t, badSet.Data))
		assertExactKeys(t, "badset.data", bdata, "problems")
		bprobs := mustSlice(t, "badset.data.problems", bdata["problems"])
		if len(bprobs) != 1 {
			t.Fatalf("badset problems len=%d, want 1", len(bprobs))
		}
		bp := mustMap(t, "badset.problem", bprobs[0])
		assertExactKeys(t, "badset.problem", bp, "path", "id", "code", "message")
	})

	// 6. HelpRows contract.
	t.Run("help_rows", func(t *testing.T) {
		rows := HelpRows()
		if len(rows) != 8 {
			t.Fatalf("HelpRows len=%d, want 8", len(rows))
		}
		gotVerbs := make([]string, 0, len(rows))
		for _, row := range rows {
			m := mustMap(t, "help.row", jsonRoundTrip(t, row))
			assertExactKeys(t, "help.row", m, "verb", "usage", "summary", "store", "exits")
			v := mustString(t, "help.row.verb", m["verb"])
			u := mustString(t, "help.row.usage", m["usage"])
			s := mustString(t, "help.row.summary", m["summary"])
			st := mustString(t, "help.row.store", m["store"])
			ex := mustString(t, "help.row.exits", m["exits"])
			if v == "" || u == "" || s == "" || st != domain.EntryFormatV1 || ex != ExitRuleLine() {
				t.Fatalf("malformed help row: %#v", m)
			}
			gotVerbs = append(gotVerbs, v)
		}
		wantVerbs := []string{"show", "list", "check", "refs", "create", "set", "mv", "note"}
		if !reflect.DeepEqual(gotVerbs, wantVerbs) {
			t.Fatalf("HelpRows verbs=%v, want %v", gotVerbs, wantVerbs)
		}
	})

	// 7. Published entry-v1 exit codes contract (section 4).
	t.Run("exit_codes", func(t *testing.T) {
		wantExits := map[string]int{
			"E_ENTRY_NAME":        1,
			"E_ENTRY_PREFIX":      2,
			"E_ENTRY_TEXT":        2,
			"E_ENTRY_FRAME":       2,
			"E_ENTRY_LINE":        2,
			"E_ENTRY_KEY":         2,
			"E_ENTRY_VALUE":       2,
			"E_ENTRY_STATUS":      2,
			"E_ENTRY_SUPERSEDED":  2,
			"E_STORE_MISSING":     1,
			"E_ENTRY_INVALID":     1,
			"E_ALLOCATION_UNSAFE": 1,
			"E_LOCK_TIMEOUT":      1,
			"E_ID_EXISTS":         1,
			"E_WRITE_CONFLICT":    1,
			"W_TRUNCATED":         0,
		}
		for code, want := range wantExits {
			got, ok := codes.ExitCodes[code]
			if !ok {
				t.Errorf("%s not catalogued in internal/codes", code)
				continue
			}
			if got != want {
				t.Errorf("ExitCodes[%s] = %d, want %d", code, got, want)
			}
		}
	})
}
