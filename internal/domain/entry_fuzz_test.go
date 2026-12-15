package domain

import (
	"bytes"
	"reflect"
	"testing"
)

// verifies: AIRA-392

func FuzzEntryParse(f *testing.F) {
	cfg := EntryStoreConfig{
		Format: EntryFormatV1,
		Dir:    "docs/ledger",
		Classes: []EntryClassConfig{
			{
				Name:          "backlog",
				Prefixes:      []string{"BL", "FEESPEND"},
				Statuses:      []string{"queued", "in-progress", "blocked", "deferred", "built", "partial", "done", "superseded", "dropped"},
				Dead:          []string{"superseded", "dropped"},
				DefaultStatus: "queued",
				Keys: []EntryKeyConfig{
					{Name: "sev", Type: "enum", Values: []string{"P0", "P1", "P2", "P3", "P4"}},
					{Name: "superseded_by", Type: "id"},
				},
			},
			{
				Name:     "requirement",
				Prefixes: []string{"IN", "UX", "VR"},
				Statuses: []string{"built", "partial", "designed", "planned", "boundary", "retired", "superseded"},
				Dead:     []string{"superseded", "retired"},
				Keys: []EntryKeyConfig{
					{Name: "superseded_by", Type: "id"},
					{Name: "implemented_by", Type: "list"},
				},
			},
		},
	}

	seeds := []struct {
		name string
		data string
	}{
		{"BL-1.md", "---\nstatus: queued\nsev: P2\n---\nBody.\n"},
		{"BL-3.md", "---\nstatus: superseded\nsuperseded_by: IN-4b\n---\nX.\n"},
		{"VR-208.md", "---\nstatus: built\nimplemented_by: a/b.py, c/d.py\n---\n**Title.** Text.\n"},
		{"IN-4b.md", "---\nstatus: designed\n---\n**Second dialect.**\n"},
		{"BL-1.md", "---\n---\nX.\n"},
		{"BL-1.md", "---\n\n---\nX.\n"},
		{"BL-1.md", "---\nstatus: queued\r\n---\nX.\n"},
		{"BL-1.md", "\ufeff---\nstatus: queued\n---\nX.\n"},
		{"BL-1.md", "garbage"},
		{"ZZ-1.md", "---\nstatus: queued\n---\nX.\n"},
		{"BL-01.md", "---\nstatus: queued\n---\nX.\n"},
	}
	for _, s := range seeds {
		f.Add(s.name, []byte(s.data))
	}

	f.Fuzz(func(t *testing.T, name string, data []byte) {
		entry := ParseEntry(cfg, name, data)
		if len(entry.Problems) != 0 {
			return
		}
		cls, ok := cfg.ClassForPrefix(entry.Prefix)
		if !ok {
			t.Fatalf("accepted entry %q has unknown prefix %q", name, entry.Prefix)
		}
		rendered := RenderEntry(cls, entry.FieldMap(), entry.Body)
		if !bytes.Equal(rendered, data) {
			t.Fatalf("accepted entry %q did not round-trip byte-for-byte:\n got: %q\nwant: %q", name, rendered, data)
		}
		reparsed := ParseEntry(cfg, name, rendered)
		if len(reparsed.Problems) != 0 {
			t.Fatalf("re-parsed rendered entry %q failed: %+v", name, reparsed.Problems)
		}
		if !reflect.DeepEqual(reparsed.Fields, entry.Fields) || reparsed.Body != entry.Body || reparsed.Title != entry.Title {
			t.Fatalf("re-parsed rendered entry %q drifted: got (%+v, %q, %q) want (%+v, %q, %q)",
				name, reparsed.Fields, reparsed.Body, reparsed.Title, entry.Fields, entry.Body, entry.Title)
		}
	})
}
