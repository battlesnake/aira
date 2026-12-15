package domain

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// verifies: AIRA-392

type conformanceSuiteFile struct {
	Format string                `json:"format"`
	Suite  int                   `json:"suite"`
	Config string                `json:"config"`
	Files  []conformanceFileCase `json:"files"`
	Stores []conformanceStore    `json:"stores"`
	Edits  []conformanceEdit     `json:"edits"`
}

type conformanceFileCase struct {
	Case   string      `json:"case"`
	Name   string      `json:"name"`
	Text   *string     `json:"text"`
	Base64 *string     `json:"base64"`
	OK     bool        `json:"ok"`
	Fields [][2]string `json:"fields"`
	Body   string      `json:"body"`
	Title  string      `json:"title"`
	Codes  []string    `json:"codes"`
}

type conformanceStore struct {
	Case     string            `json:"case"`
	Entries  map[string]string `json:"entries"`
	Dirs     []string          `json:"dirs"`
	Problems [][2]string       `json:"problems"`
}

type conformanceEdit struct {
	Case   string            `json:"case"`
	Name   string            `json:"name"`
	Before string            `json:"before"`
	Op     conformanceEditOp `json:"op"`
	After  *string           `json:"after"`
	Error  string            `json:"error"`
}

type conformanceEditOp struct {
	Set    [][2]string `json:"set"`
	Unset  []string    `json:"unset"`
	Append [][2]string `json:"append"`
	Remove [][2]string `json:"remove"`
	Note   *string     `json:"note"`
}

func loadConformanceStoreConfig(t *testing.T) EntryStoreConfig {
	t.Helper()
	cfgPath := filepath.Join("..", "..", "conformance", "entry-v1", "config.json")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read conformance config: %v", err)
	}
	var envelope struct {
		Schema  int              `json:"schema"`
		Project json.RawMessage  `json:"project"`
		Store   EntryStoreConfig `json:"store"`
		Lease   json.RawMessage  `json:"lease"`
		Run     json.RawMessage  `json:"run"`
		Git     json.RawMessage  `json:"git"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&envelope); err != nil {
		t.Fatalf("decode conformance config: %v", err)
	}
	if envelope.Schema != 2 {
		t.Fatalf("conformance config schema=%d, want 2", envelope.Schema)
	}
	if err := ValidateEntryStoreConfig(envelope.Store); err != nil {
		t.Fatalf("ValidateEntryStoreConfig(conformance): %v", err)
	}
	return envelope.Store
}

func TestEntryV1Conformance(t *testing.T) {
	suiteDir := filepath.Join("..", "..", "conformance", "entry-v1")
	expectedRaw, err := os.ReadFile(filepath.Join(suiteDir, "expected.json"))
	if err != nil {
		t.Fatalf("read expected.json: %v", err)
	}
	for i, b := range expectedRaw {
		if b > 0x7f {
			t.Fatalf("expected.json contains non-ASCII byte 0x%02x at offset %d", b, i)
		}
	}

	var suite conformanceSuiteFile
	dec := json.NewDecoder(bytes.NewReader(expectedRaw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&suite); err != nil {
		t.Fatalf("decode expected.json: %v", err)
	}
	if suite.Format != EntryFormatV1 || suite.Suite != 1 || suite.Config != "config.json" {
		t.Fatalf("unexpected suite header: format=%q suite=%d config=%q", suite.Format, suite.Suite, suite.Config)
	}

	cfg := loadConformanceStoreConfig(t)
	mismatches := 0

	// 1. File cases (stages 1-3).
	for _, tc := range suite.Files {
		var data []byte
		switch {
		case tc.Text != nil && tc.Base64 != nil:
			t.Errorf("file case %s sets both text and base64", tc.Case)
			mismatches++
			continue
		case tc.Text != nil:
			data = []byte(*tc.Text)
		case tc.Base64 != nil:
			decoded, err := base64.StdEncoding.DecodeString(*tc.Base64)
			if err != nil {
				t.Errorf("file case %s invalid base64: %v", tc.Case, err)
				mismatches++
				continue
			}
			data = decoded
		default:
			t.Errorf("file case %s sets neither text nor base64", tc.Case)
			mismatches++
			continue
		}

		got := ParseEntry(cfg, tc.Name, data)
		if tc.OK {
			if len(got.Problems) != 0 {
				t.Errorf("file case %s: expected ok, got problems %+v", tc.Case, got.Problems)
				mismatches++
				continue
			}
			gotFields := make([][2]string, len(got.Fields))
			for i, f := range got.Fields {
				gotFields[i] = [2]string{f.Key, f.Value}
			}
			if !reflect.DeepEqual(gotFields, tc.Fields) {
				t.Errorf("file case %s: fields=%v, want %v", tc.Case, gotFields, tc.Fields)
				mismatches++
				continue
			}
			if got.Body != tc.Body {
				t.Errorf("file case %s: body=%q, want %q", tc.Case, got.Body, tc.Body)
				mismatches++
				continue
			}
			if got.Title != tc.Title {
				t.Errorf("file case %s: title=%q, want %q", tc.Case, got.Title, tc.Title)
				mismatches++
				continue
			}
			cls, ok := cfg.ClassForPrefix(got.Prefix)
			if !ok {
				t.Errorf("file case %s: prefix %q missing class", tc.Case, got.Prefix)
				mismatches++
				continue
			}
			rendered := RenderEntry(cls, got.FieldMap(), got.Body)
			if !bytes.Equal(rendered, data) {
				t.Errorf("file case %s: round-trip mismatch:\n got: %q\nwant: %q", tc.Case, rendered, data)
				mismatches++
				continue
			}
		} else {
			gotCodes := uniqueSortedCodes(got.Problems)
			if !reflect.DeepEqual(gotCodes, tc.Codes) {
				t.Errorf("file case %s: codes=%v, want %v (problems=%+v)", tc.Case, gotCodes, tc.Codes, got.Problems)
				mismatches++
				continue
			}
			for _, p := range got.Problems {
				if p.Code == CodeEntryStatus {
					cls, ok := cfg.ClassForPrefix(got.Prefix)
					if !ok {
						t.Errorf("file case %s: missing class for E_ENTRY_STATUS", tc.Case)
						mismatches++
						break
					}
					for _, st := range cls.Statuses {
						if !strings.Contains(p.Message, st) {
							t.Errorf("file case %s: E_ENTRY_STATUS message %q does not list status %q", tc.Case, p.Message, st)
							mismatches++
							break
						}
					}
				}
			}
		}
	}

	// 2. Store cases (stages 1-4, materialised in a temp directory).
	for _, sc := range suite.Stores {
		dir := t.TempDir()
		for name, content := range sc.Entries {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatalf("store case %s write %s: %v", sc.Case, name, err)
			}
		}
		for _, sub := range sc.Dirs {
			subDir := filepath.Join(dir, sub)
			if err := os.MkdirAll(subDir, 0o755); err != nil {
				t.Fatalf("store case %s mkdir %s: %v", sc.Case, sub, err)
			}
			if err := os.WriteFile(filepath.Join(subDir, ".keep"), nil, 0o644); err != nil {
				t.Fatalf("store case %s write .keep: %v", sc.Case, err)
			}
		}

		listing := readStoreListing(t, dir)
		res := ValidateEntryStore(cfg, listing)
		gotProblems := uniqueSortedStoreProblems(res.Problems)
		wantProblems := sc.Problems
		if wantProblems == nil {
			wantProblems = [][2]string{}
		}
		if !reflect.DeepEqual(gotProblems, wantProblems) {
			t.Errorf("store case %s: problems=%v, want %v", sc.Case, gotProblems, wantProblems)
			mismatches++
		}
	}

	// 3. Edit cases (section 2.12).
	for _, ec := range suite.Edits {
		op := EntryEditOp{
			Set:    ec.Op.Set,
			Unset:  ec.Op.Unset,
			Append: ec.Op.Append,
			Remove: ec.Op.Remove,
			Note:   ec.Op.Note,
		}
		res := ApplyEntryEdit(cfg, ec.Name, []byte(ec.Before), op)
		if ec.Error != "" {
			if res.BeforeInvalid || res.After != nil || res.ErrorCode != ec.Error {
				t.Errorf("edit case %s: got error=%q beforeInvalid=%v after=%v, want error=%q",
					ec.Case, res.ErrorCode, res.BeforeInvalid, res.After != nil, ec.Error)
				mismatches++
			}
		} else {
			if ec.After == nil {
				t.Errorf("edit case %s: neither after nor error set", ec.Case)
				mismatches++
				continue
			}
			if res.BeforeInvalid || res.ErrorCode != "" {
				t.Errorf("edit case %s: unexpected failure error=%q beforeInvalid=%v problems=%+v",
					ec.Case, res.ErrorCode, res.BeforeInvalid, res.Problems)
				mismatches++
				continue
			}
			if string(res.After) != *ec.After {
				t.Errorf("edit case %s: after mismatch:\n got: %q\nwant: %q", ec.Case, string(res.After), *ec.After)
				mismatches++
				continue
			}
			recheck := ParseEntry(cfg, ec.Name, res.After)
			if len(recheck.Problems) != 0 {
				t.Errorf("edit case %s: after failed stage 1-3 validation: %+v", ec.Case, recheck.Problems)
				mismatches++
			}
		}
	}

	// 4. Verify the 10 example files pass together as a clean store.
	examplesDir := filepath.Join(suiteDir, "examples", "docs", "ledger")
	exampleListing := readStoreListing(t, examplesDir)
	if len(exampleListing) != 10 {
		t.Errorf("examples store has %d files, want 10", len(exampleListing))
		mismatches++
	}
	exampleRes := ValidateEntryStore(cfg, exampleListing)
	if len(exampleRes.Problems) != 0 {
		t.Errorf("examples store has problems: %+v", exampleRes.Problems)
		mismatches++
	}

	t.Logf("entry-v1 conformance: files=%d stores=%d edits=%d mismatches=%d",
		len(suite.Files), len(suite.Stores), len(suite.Edits), mismatches)
	if mismatches > 0 {
		t.Fatalf("conformance suite failed with %d mismatches", mismatches)
	}
}

func TestEntryRoundTrip(t *testing.T) {
	cfg := loadConformanceStoreConfig(t)
	examplesDir := filepath.Join("..", "..", "conformance", "entry-v1", "examples", "docs", "ledger")
	listing := readStoreListing(t, examplesDir)
	if len(listing) != 10 {
		t.Fatalf("expected 10 example files, got %d", len(listing))
	}
	for _, f := range listing {
		entry := ParseEntry(cfg, f.Name, f.Data)
		if len(entry.Problems) != 0 {
			t.Fatalf("%s failed parse: %+v", f.Name, entry.Problems)
		}
		cls, ok := cfg.ClassForPrefix(entry.Prefix)
		if !ok {
			t.Fatalf("%s missing class for prefix %q", f.Name, entry.Prefix)
		}
		got := entry.Render(cls)
		if !bytes.Equal(got, f.Data) {
			t.Errorf("%s round-trip mismatch:\n got: %q\nwant: %q", f.Name, got, f.Data)
		}
		ordered := RenderEntryOrdered(entry.Fields, entry.Body)
		if !bytes.Equal(ordered, f.Data) {
			t.Errorf("%s ordered render mismatch:\n got: %q\nwant: %q", f.Name, ordered, f.Data)
		}
	}
}

func TestEntryIDLess(t *testing.T) {
	want := []string{
		"BL-1",
		"BL-9",
		"BL-10",
		"BL-10a",
		"BL-10b",
		"BL-10z",
		"BL-11",
		"BL-100",
		"BL-99999999999999999999",
		"BL-100000000000000000000",
		"FEESPEND-34",
		"IN-4",
		"IN-4b",
		"UX-57",
		"UX-112",
		"VR-208",
	}
	got := append([]string(nil), want...)
	// Reverse and shuffle deterministically.
	for i, j := 0, len(got)-1; i < j; i, j = i+1, j-1 {
		got[i], got[j] = got[j], got[i]
	}
	sort.Slice(got, func(i, j int) bool {
		return EntryIDLess(got[i], got[j])
	})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("EntryIDLess sort:\n got: %v\nwant: %v", got, want)
	}
	// Check irreflexivity and strict antisymmetry on every pair.
	for i := range want {
		if EntryIDLess(want[i], want[i]) {
			t.Errorf("EntryIDLess(%q, %q) = true, want false", want[i], want[i])
		}
		for j := i + 1; j < len(want); j++ {
			if !EntryIDLess(want[i], want[j]) {
				t.Errorf("EntryIDLess(%q, %q) = false, want true", want[i], want[j])
			}
			if EntryIDLess(want[j], want[i]) {
				t.Errorf("EntryIDLess(%q, %q) = true, want false", want[j], want[i])
			}
		}
	}
	// Schema-1 idLess must stay unchanged (BL-100 < BL-10a in schema 1).
	if !IDLess("BL-100", "BL-10a") {
		t.Errorf("schema-1 IDLess(\"BL-100\", \"BL-10a\") changed; ticket.go idLess must stay untouched")
	}
	if !EntryIDLess("BL-10a", "BL-100") {
		t.Errorf("EntryIDLess(\"BL-10a\", \"BL-100\") = false, want true")
	}
}

func TestCanonicalizeEntryID(t *testing.T) {
	cases := []struct {
		raw     string
		implied string
		want    string
		ok      bool
	}{
		{"BL-1", "FEE", "BL-1", true},
		{"  in-4B  ", "FEE", "IN-4b", true},
		{"FEE-BL-1", "FEE", "BL-1", true},
		{"fee-in-4B", "FEE", "IN-4b", true},
		{"FEE-BL-1", "", "", false},
		{"OTHER-BL-1", "FEE", "", false},
		{"BL-01", "FEE", "", false},
		{"BL-0", "FEE", "", false},
		{"B-1", "FEE", "", false},
		{"BL-1ab", "FEE", "", false},
		{"\u017fL-1", "FEE", "", false},
		{"", "FEE", "", false},
	}
	for _, tc := range cases {
		got, ok := CanonicalizeEntryID(tc.raw, tc.implied)
		if ok != tc.ok || got != tc.want {
			t.Errorf("CanonicalizeEntryID(%q, %q) = (%q, %v), want (%q, %v)",
				tc.raw, tc.implied, got, ok, tc.want, tc.ok)
		}
	}
}

func TestContainsIDMention(t *testing.T) {
	yes := []string{
		"BL-1",
		"see BL-1.",
		"FEE-BL-1",
		"(BL-1)",
		"ref:BL-1, done",
		"éBL-1é",
	}
	for _, s := range yes {
		if !ContainsIDMention(s, "BL-1") {
			t.Errorf("ContainsIDMention(%q, \"BL-1\") = false, want true", s)
		}
	}
	no := []string{
		"BL-12",
		"BL-1a",
		"XBL-1",
		"_BL-1",
		"BL-1_",
		"9BL-1",
		"BL-2",
		"",
	}
	for _, s := range no {
		if ContainsIDMention(s, "BL-1") {
			t.Errorf("ContainsIDMention(%q, \"BL-1\") = true, want false", s)
		}
	}
}

func TestValidateEntryStoreConfig(t *testing.T) {
	base := func() EntryStoreConfig {
		return EntryStoreConfig{
			Format: "entry-v1",
			Dir:    "docs/ledger",
			Floors: map[string]int{"FEESPEND": 81},
			Classes: []EntryClassConfig{
				{
					Name:          "backlog",
					Prefixes:      []string{"BL", "FEESPEND"},
					Statuses:      []string{"queued", "done", "superseded", "dropped"},
					Dead:          []string{"superseded", "dropped"},
					DefaultStatus: "queued",
					Keys: []EntryKeyConfig{
						{Name: "sev", Type: "enum", Values: []string{"P0", "P1", "P2"}},
						{Name: "superseded_by", Type: "id"},
					},
				},
			},
		}
	}

	if err := ValidateEntryStoreConfig(base()); err != nil {
		t.Fatalf("valid base config rejected: %v", err)
	}

	// .aira/ledger must be accepted.
	airaLedger := base()
	airaLedger.Dir = ".aira/ledger"
	if err := ValidateEntryStoreConfig(airaLedger); err != nil {
		t.Fatalf(".aira/ledger should be accepted, got: %v", err)
	}

	invalidCases := []struct {
		name     string
		mutate   func(*EntryStoreConfig)
		wantPath string
	}{
		{"bad-format", func(c *EntryStoreConfig) { c.Format = "entry-v2" }, "store.format"},
		{"empty-format", func(c *EntryStoreConfig) { c.Format = "" }, "store.format"},
		{"empty-dir", func(c *EntryStoreConfig) { c.Dir = "" }, "store.dir"},
		{"abs-dir", func(c *EntryStoreConfig) { c.Dir = "/tmp/ledger" }, "store.dir"},
		{"dot-dir", func(c *EntryStoreConfig) { c.Dir = "." }, "store.dir"},
		{"dotdot-dir", func(c *EntryStoreConfig) { c.Dir = "../ledger" }, "store.dir"},
		{"unclean-dir", func(c *EntryStoreConfig) { c.Dir = "docs//ledger" }, "store.dir"},
		{"trailing-slash", func(c *EntryStoreConfig) { c.Dir = "docs/ledger/" }, "store.dir"},
		{"git-dir", func(c *EntryStoreConfig) { c.Dir = ".git/ledger" }, "store.dir"},
		{"bare-aira", func(c *EntryStoreConfig) { c.Dir = ".aira" }, "store.dir"},
		{"aira-tickets", func(c *EntryStoreConfig) { c.Dir = ".aira/tickets" }, "store.dir"},
		{"aira-tickets-sub", func(c *EntryStoreConfig) { c.Dir = ".aira/tickets/sub" }, "store.dir"},
		{"aira-reqs", func(c *EntryStoreConfig) { c.Dir = ".aira/requirements" }, "store.dir"},
		{"aira-reqs-sub", func(c *EntryStoreConfig) { c.Dir = ".aira/requirements/sub" }, "store.dir"},
		{"no-classes", func(c *EntryStoreConfig) { c.Classes = nil }, "store.classes"},
		{"bad-class-name", func(c *EntryStoreConfig) { c.Classes[0].Name = "Backlog" }, "store.classes[0].name"},
		{"dup-class-name", func(c *EntryStoreConfig) {
			c2 := c.Classes[0]
			c2.Prefixes = []string{"VR"}
			c.Classes = append(c.Classes, c2)
		}, "store.classes[1].name"},
		{"empty-prefixes", func(c *EntryStoreConfig) { c.Classes[0].Prefixes = nil }, "store.classes[0].prefixes"},
		{"short-prefix", func(c *EntryStoreConfig) { c.Classes[0].Prefixes = []string{"B"} }, "store.classes[0].prefixes[0]"},
		{"dup-prefix-across-classes", func(c *EntryStoreConfig) {
			c2 := c.Classes[0]
			c2.Name = "other"
			c2.Prefixes = []string{"BL"}
			c.Classes = append(c.Classes, c2)
		}, "store.classes[1].prefixes[0]"},
		{"empty-statuses", func(c *EntryStoreConfig) { c.Classes[0].Statuses = nil }, "store.classes[0].statuses"},
		{"bad-status", func(c *EntryStoreConfig) { c.Classes[0].Statuses[0] = "Queued" }, "store.classes[0].statuses[0]"},
		{"dup-status", func(c *EntryStoreConfig) { c.Classes[0].Statuses = append(c.Classes[0].Statuses, "queued") }, "store.classes[0].statuses[4]"},
		{"dead-not-in-statuses", func(c *EntryStoreConfig) { c.Classes[0].Dead = []string{"retired"} }, "store.classes[0].dead[0]"},
		{"bad-default-status", func(c *EntryStoreConfig) { c.Classes[0].DefaultStatus = "missing" }, "store.classes[0].default_status"},
		{"reserved-status-key", func(c *EntryStoreConfig) {
			c.Classes[0].Keys = append(c.Classes[0].Keys, EntryKeyConfig{Name: "status", Type: "id"})
		}, "store.classes[0].keys[2].name"},
		{"reserved-blocked-by", func(c *EntryStoreConfig) {
			c.Classes[0].Keys = append(c.Classes[0].Keys, EntryKeyConfig{Name: "blocked_by", Type: "list"})
		}, "store.classes[0].keys[2].name"},
		{"reserved-hold", func(c *EntryStoreConfig) {
			c.Classes[0].Keys = append(c.Classes[0].Keys, EntryKeyConfig{Name: "hold", Type: "enum", Values: []string{"yes"}})
		}, "store.classes[0].keys[2].name"},
		{"bad-key-type", func(c *EntryStoreConfig) { c.Classes[0].Keys[0].Type = "text" }, "store.classes[0].keys[0].type"},
		{"superseded-by-wrong-type", func(c *EntryStoreConfig) { c.Classes[0].Keys[1].Type = "list" }, "store.classes[0].keys[1].type"},
		{"missing-superseded-by", func(c *EntryStoreConfig) { c.Classes[0].Keys = c.Classes[0].Keys[:1] }, "store.classes[0].keys"},
		{"enum-empty-values", func(c *EntryStoreConfig) { c.Classes[0].Keys[0].Values = nil }, "store.classes[0].keys[0].values"},
		{"enum-bad-value", func(c *EntryStoreConfig) { c.Classes[0].Keys[0].Values = []string{"-P0"} }, "store.classes[0].keys[0].values[0]"},
		{"values-on-non-enum", func(c *EntryStoreConfig) { c.Classes[0].Keys[1].Values = []string{"BL-1"} }, "store.classes[0].keys[1].values"},
		{"floor-undeclared", func(c *EntryStoreConfig) { c.Floors = map[string]int{"ZZ": 10} }, "store.floors.ZZ"},
		{"floor-zero", func(c *EntryStoreConfig) { c.Floors = map[string]int{"BL": 0} }, "store.floors.BL"},
		{"floor-negative", func(c *EntryStoreConfig) { c.Floors = map[string]int{"BL": -1} }, "store.floors.BL"},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(&cfg)
			err := ValidateEntryStoreConfig(cfg)
			if err == nil {
				t.Fatalf("expected E_CONFIG_INVALID naming %q, got nil", tc.wantPath)
			}
			msg := err.Error()
			if !strings.HasPrefix(msg, "E_CONFIG_INVALID:") {
				t.Errorf("error %q does not start with E_CONFIG_INVALID:", msg)
			}
			if !strings.Contains(msg, tc.wantPath) {
				t.Errorf("error %q does not name JSON path %q", msg, tc.wantPath)
			}
		})
	}
}

func TestEntryEdgeCases(t *testing.T) {
	cfg := loadConformanceStoreConfig(t)

	t.Run("blank-line-only-front-matter-is-E_ENTRY_LINE", func(t *testing.T) {
		got := ParseEntry(cfg, "BL-1.md", []byte("---\n\n---\nX.\n"))
		if codes := uniqueSortedCodes(got.Problems); !reflect.DeepEqual(codes, []string{CodeEntryLine}) {
			t.Fatalf("got codes=%v, want [%s]", codes, CodeEntryLine)
		}
		if got.Stage12OK {
			t.Fatal("expected Stage12OK=false")
		}
	})

	t.Run("nel-and-paragraph-separator-rejected", func(t *testing.T) {
		for name, raw := range map[string]string{
			"nel":  "---\nstatus: queued\n---\nA\u0085B.\n",
			"psep": "---\nstatus: queued\n---\nA\u2029B.\n",
		} {
			got := ParseEntry(cfg, "BL-1.md", []byte(raw))
			if codes := uniqueSortedCodes(got.Problems); !reflect.DeepEqual(codes, []string{CodeEntryText}) {
				t.Errorf("%s: got codes=%v, want [%s]", name, codes, CodeEntryText)
			}
		}
	})

	t.Run("non-regular-entry-name-rejected", func(t *testing.T) {
		res := ValidateEntryStore(cfg, []EntryStoreFile{
			{Name: "BL-1.md", IsRegular: false},
			{Name: ".hidden-dir", IsRegular: false},
		})
		got := uniqueSortedStoreProblems(res.Problems)
		want := [][2]string{{"BL-1.md", CodeEntryName}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		if res.Problems[0].ID != nil {
			t.Fatalf("expected nil ID for non-regular file, got %q", *res.Problems[0].ID)
		}
	})

	t.Run("edit-refuses-stage12-invalid-before", func(t *testing.T) {
		res := ApplyEntryEdit(cfg, "BL-1.md", []byte("---\nstatus: queued\n---\nX.\n\n"), EntryEditOp{
			Set: [][2]string{{"sev", "P1"}},
		})
		if !res.BeforeInvalid || res.After != nil {
			t.Fatalf("expected BeforeInvalid=true, got %+v", res)
		}
	})

	t.Run("edit-fixes-stage3-invalid-before", func(t *testing.T) {
		res := ApplyEntryEdit(cfg, "BL-1.md", []byte("---\nstatus: queued\nsev: P9\n---\nX.\n"), EntryEditOp{
			Set: [][2]string{{"sev", "P2"}},
		})
		if res.BeforeInvalid || res.ErrorCode != "" {
			t.Fatalf("expected stage-3 fix to succeed, got %+v", res)
		}
		want := "---\nstatus: queued\nsev: P2\n---\nX.\n"
		if string(res.After) != want {
			t.Fatalf("got %q, want %q", string(res.After), want)
		}
	})

	t.Run("edit-refuses-newline-injection-in-value", func(t *testing.T) {
		res := ApplyEntryEdit(cfg, "BL-1.md", []byte("---\nstatus: queued\n---\nX.\n"), EntryEditOp{
			Set: [][2]string{{"sev", "P1\nstatus: done"}},
		})
		if res.ErrorCode != CodeEntryValue || res.After != nil {
			t.Fatalf("expected E_ENTRY_VALUE, got %+v", res)
		}
	})

	t.Run("normalize-user-text", func(t *testing.T) {
		if norm, code, _ := NormalizeEntryUserText("\n\n**Title.**\n\n"); code != "" || norm != "**Title.**" {
			t.Fatalf("got (%q, %q), want (\"**Title.**\", \"\")", norm, code)
		}
		if _, code, _ := NormalizeEntryUserText("\n\n"); code != CodeEntryFrame {
			t.Fatalf("empty text got code %q, want %s", code, CodeEntryFrame)
		}
		if _, code, _ := NormalizeEntryUserText(" indented\n"); code != CodeEntryFrame {
			t.Fatalf("leading space got code %q, want %s", code, CodeEntryFrame)
		}
		if _, code, _ := NormalizeEntryUserText("bad\r\n"); code != CodeEntryText {
			t.Fatalf("CR got code %q, want %s", code, CodeEntryText)
		}
	})
}

func readStoreListing(t *testing.T, dir string) []EntryStoreFile {
	t.Helper()
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	listing := make([]EntryStoreFile, 0, len(dirEntries))
	for _, de := range dirEntries {
		item := EntryStoreFile{
			Name:      de.Name(),
			IsRegular: de.Type().IsRegular(),
		}
		if item.IsRegular && !strings.HasPrefix(item.Name, ".") {
			data, err := os.ReadFile(filepath.Join(dir, item.Name))
			if err != nil {
				t.Fatalf("read %s: %v", item.Name, err)
			}
			item.Data = data
		}
		listing = append(listing, item)
	}
	return listing
}

func uniqueSortedCodes(problems []EntryProblem) []string {
	seen := make(map[string]bool, len(problems))
	out := make([]string, 0, len(problems))
	for _, p := range problems {
		if !seen[p.Code] {
			seen[p.Code] = true
			out = append(out, p.Code)
		}
	}
	sort.Strings(out)
	return out
}

func uniqueSortedStoreProblems(problems []EntryProblem) [][2]string {
	type pair = [2]string
	seen := make(map[pair]bool, len(problems))
	out := make([]pair, 0, len(problems))
	for _, p := range problems {
		item := pair{filepath.Base(p.Path), p.Code}
		if !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out
}
