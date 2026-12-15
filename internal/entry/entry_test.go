package entry

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"aira/internal/domain"
)

// verifies: AIRA-394, AIRA-396, AIRA-398, AIRA-399, AIRA-403

func assertNoImpliedPrefixLeak(t *testing.T, label string, res Result) {
	t.Helper()
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("%s: marshal result: %v", label, err)
	}
	if strings.Contains(string(b), "FEE-") {
		t.Fatalf("%s: leaked implied prefix FEE- in output: %s", label, string(b))
	}
}

func TestHasVerbAndHelpRowForVerb(t *testing.T) {
	if !HasVerb("show", nil) || !HasVerb("get", nil) || !HasVerb("SHOW", nil) {
		t.Fatal("show/get should match HasVerb")
	}
	if !HasVerb("list", nil) || !HasVerb("ls", nil) {
		t.Fatal("list/ls should match HasVerb")
	}
	if !HasVerb("refs", nil) {
		t.Fatal("refs should match HasVerb")
	}
	if HasVerb("check", nil) || HasVerb("check", []string{"--json"}) {
		t.Fatal("check without --store must not match HasVerb")
	}
	if !HasVerb("check", []string{"--store"}) || !HasVerb("check", []string{"--extra", "--store"}) {
		t.Fatal("check with --store should match HasVerb")
	}
	for _, writeVerb := range []string{"create", "new", "set", "mv", "note"} {
		if !HasVerb(writeVerb, nil) {
			t.Fatalf("%q should match HasVerb in M2", writeVerb)
		}
	}
	for _, nonEntry := range []string{"ready", "claim", "count", "id", "grep"} {
		if HasVerb(nonEntry, nil) {
			t.Fatalf("%q should not match HasVerb", nonEntry)
		}
	}

	if row, ok := HelpRowForVerb("get"); !ok || row["verb"] != "show" || row["store"] != domain.EntryFormatV1 {
		t.Fatalf("HelpRowForVerb(get) = %v, %v", row, ok)
	}
	if row, ok := HelpRowForVerb("ls"); !ok || row["verb"] != "list" {
		t.Fatalf("HelpRowForVerb(ls) = %v, %v", row, ok)
	}
	if row, ok := HelpRowForVerb("refs"); !ok || row["verb"] != "refs" {
		t.Fatalf("HelpRowForVerb(refs) = %v, %v", row, ok)
	}
	if row, ok := HelpRowForVerb("new"); !ok || row["verb"] != "create" || row["store"] != domain.EntryFormatV1 {
		t.Fatalf("HelpRowForVerb(new) = %v, %v", row, ok)
	}
	for _, v := range []string{"create", "set", "mv", "note"} {
		if row, ok := HelpRowForVerb(v); !ok || row["verb"] != v || row["store"] != domain.EntryFormatV1 {
			t.Fatalf("HelpRowForVerb(%s) = %v, %v", v, row, ok)
		}
	}
	if _, ok := HelpRowForVerb("ready"); ok {
		t.Fatal("HelpRowForVerb(ready) should be false")
	}
}

func TestShowArgOrderCanonicalizationMissingAndFields(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	// Canonicalisation and argument order.
	res := Run(ctx, proj, "show", []string{"bl-4657", "FEE-in-4B"}, nil)
	if !res.OK || res.Code != "OK" || res.Exit != 0 {
		t.Fatalf("show: %#v", res)
	}
	assertNoImpliedPrefixLeak(t, "show canonical", res)
	data := res.Data.(ShowData)
	if len(data.Rows) != 2 || len(data.Missing) != 0 {
		t.Fatalf("rows=%d missing=%v", len(data.Rows), data.Missing)
	}
	if data.Rows[0]["id"] != "BL-4657" || data.Rows[1]["id"] != "IN-4b" {
		t.Fatalf("ids = [%v, %v], want [BL-4657, IN-4b]", data.Rows[0]["id"], data.Rows[1]["id"])
	}

	// Partial missing: exit 2 E_NOT_FOUND, found rows still returned, FEE- stripped.
	miss := Run(ctx, proj, "show", []string{"BL-4657", "FEE-BL-99999"}, nil)
	if miss.OK || miss.Code != "E_NOT_FOUND" || miss.Exit != 2 {
		t.Fatalf("show missing: %#v", miss)
	}
	assertNoImpliedPrefixLeak(t, "show missing", miss)
	missData := miss.Data.(ShowData)
	if len(missData.Rows) != 1 || missData.Rows[0]["id"] != "BL-4657" {
		t.Fatalf("missing rows=%v", missData.Rows)
	}
	if !reflect.DeepEqual(missData.Missing, []string{"BL-99999"}) {
		t.Fatalf("missing=%v, want [BL-99999]", missData.Missing)
	}

	// --fields always keeps id and only requested keys.
	projRes := Run(ctx, proj, "show", []string{"BL-4657", "--fields", "title,class"}, nil)
	if !projRes.OK {
		t.Fatalf("show --fields: %#v", projRes)
	}
	row := projRes.Data.(ShowData).Rows[0]
	gotKeys := sortedJSONKeys(row)
	if !reflect.DeepEqual(gotKeys, []string{"class", "id", "title"}) {
		t.Fatalf("--fields keys = %v, want [class id title]", gotKeys)
	}

	// Invalid ID carrying FEE- does not leak FEE-.
	badID := Run(ctx, proj, "show", []string{"FEE-0"}, nil)
	if badID.OK || badID.Code != "E_ID_INVALID" || badID.Exit != 2 {
		t.Fatalf("show FEE-0: %#v", badID)
	}
	assertNoImpliedPrefixLeak(t, "show bad ID", badID)
	if !strings.Contains(badID.Error, "usage: aira show") {
		t.Fatalf("badID error missing usage: %q", badID.Error)
	}

	// Missing positional and unknown option -> E_SELECTOR_INVALID + usage.
	for _, argv := range [][]string{{}, {"--limit", "5", "BL-1"}, {"BL-1", "--fields", "bogus"}} {
		r := Run(ctx, proj, "show", argv, nil)
		if r.OK || r.Code != "E_SELECTOR_INVALID" || r.Exit != 2 || !strings.Contains(r.Error, "usage: aira show") {
			t.Fatalf("show %v: %#v", argv, r)
		}
	}
}

func TestShowAndListBrokenEntriesStages1To4(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()
	ledger := filepath.Join(proj.Root, "docs", "ledger")

	// Stage 1 (text CR): fields, title, body must be null.
	if err := os.WriteFile(filepath.Join(ledger, "BL-9001.md"), []byte("---\nstatus: queued\r\n---\nX.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Stage 2 (out-of-order key): fields, title, body must be null.
	if err := os.WriteFile(filepath.Join(ledger, "BL-9002.md"), []byte("---\nsev: P2\nstatus: queued\n---\nX.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Stage 3 (invalid status): stage 1-2 passed, so fields, title, body are populated.
	if err := os.WriteFile(filepath.Join(ledger, "BL-9003.md"), []byte("---\nstatus: retired\n---\n**Broken status.**\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Stage 4 (missing superseded_by target): stage 1-2 passed, problem attached.
	if err := os.WriteFile(filepath.Join(ledger, "BL-9004.md"), []byte("---\nstatus: superseded\nsuperseded_by: BL-99999\n---\n**Dangling.**\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	showRes := Run(ctx, proj, "show", []string{"BL-9001", "BL-9002", "BL-9003", "BL-9004"}, nil)
	if !showRes.OK || showRes.Exit != 0 {
		t.Fatalf("show broken: %#v", showRes)
	}
	rows := showRes.Data.(ShowData).Rows
	if len(rows) != 4 {
		t.Fatalf("len(rows)=%d, want 4", len(rows))
	}

	// Stage 1 and 2 -> fields, title, body nil.
	for _, idx := range []int{0, 1} {
		r := rows[idx]
		if r["fields"] != nil || r["title"] != nil || r["body"] != nil {
			t.Fatalf("stage 1/2 row %v should have nil fields/title/body: %#v", r["id"], r)
		}
		probs := r["problems"].([]domain.EntryProblem)
		if len(probs) == 0 {
			t.Fatalf("stage 1/2 row %v expected problems", r["id"])
		}
	}
	// Stage 3 -> fields, title, body populated, E_ENTRY_STATUS problem.
	r3 := rows[2]
	if r3["fields"] == nil || r3["title"] != "Broken status." || r3["body"] != "**Broken status.**" {
		t.Fatalf("stage 3 row unexpected: %#v", r3)
	}
	if probs := r3["problems"].([]domain.EntryProblem); len(probs) != 1 || probs[0].Code != domain.CodeEntryStatus {
		t.Fatalf("stage 3 problems: %#v", probs)
	}
	// Stage 4 -> E_ENTRY_SUPERSEDED problem even via single-file show!
	r4 := rows[3]
	if probs := r4["problems"].([]domain.EntryProblem); len(probs) != 1 || probs[0].Code != domain.CodeEntrySuperseded {
		t.Fatalf("stage 4 problems on show: %#v", probs)
	}

	// list --all also includes all 4 broken entries and matches show for each.
	listRes := Run(ctx, proj, "list", []string{"--all", "--fields", "class,path,fields,title,body,problems"}, nil)
	if !listRes.OK {
		t.Fatalf("list broken: %#v", listRes)
	}
	listByID := map[string]map[string]any{}
	for _, r := range listRes.Data.(ListData).Rows {
		listByID[r["id"].(string)] = r
	}
	for _, sr := range rows {
		id := sr["id"].(string)
		lr, ok := listByID[id]
		if !ok {
			t.Fatalf("list missing broken entry %s", id)
		}
		sb, _ := json.Marshal(sr)
		lb, _ := json.Marshal(lr)
		if string(sb) != string(lb) {
			t.Fatalf("show vs list mismatch for %s:\nshow=%s\nlist=%s", id, sb, lb)
		}
	}
}

func TestListFiltersSortingBodyAndPaging(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	// Default list omits body; naming body in --fields matches show byte-for-byte.
	showRes := Run(ctx, proj, "show", []string{"BL-4657"}, nil)
	listFull := Run(ctx, proj, "list", []string{"--all", "--fields", "class,path,fields,title,body,problems"}, nil)
	var foundRow map[string]any
	for _, r := range listFull.Data.(ListData).Rows {
		if r["id"] == "BL-4657" {
			foundRow = r
			break
		}
	}
	showBytes, _ := json.Marshal(showRes.Data.(ShowData).Rows[0])
	listBytes, _ := json.Marshal(foundRow)
	if string(showBytes) != string(listBytes) {
		t.Fatalf("show != list --fields:\nshow=%s\nlist=%s", showBytes, listBytes)
	}

	// Default list has no "body" key.
	listDefault := Run(ctx, proj, "list", []string{"--all"}, nil)
	for _, r := range listDefault.Data.(ListData).Rows {
		if _, has := r["body"]; has {
			t.Fatalf("default list row %v unexpectedly has body", r["id"])
		}
	}

	// Space-separated terms inside one positional argument + ANDing.
	reqSup := Run(ctx, proj, "list", []string{"class:requirement status:superseded", "--all"}, nil)
	if !reqSup.OK {
		t.Fatalf("list req superseded: %#v", reqSup)
	}
	reqRows := reqSup.Data.(ListData).Rows
	if len(reqRows) != 1 || reqRows[0]["id"] != "UX-57" {
		t.Fatalf("req superseded rows=%v, want [UX-57]", reqRows)
	}

	// List-typed key token match (`implemented_by`).
	implRes := Run(ctx, proj, "list", []string{"implemented_by:fastest_ee/libs/engine/rail_check.py", "--all"}, nil)
	if !implRes.OK || len(implRes.Data.(ListData).Rows) != 1 || implRes.Data.(ListData).Rows[0]["id"] != "VR-208" {
		t.Fatalf("list implemented_by: %#v", implRes)
	}

	// id-typed key filter with implied prefix canonicalisation (`superseded_by:FEE-BL-683`).
	sbRes := Run(ctx, proj, "list", []string{"superseded_by:FEE-BL-683", "--all"}, nil)
	if !sbRes.OK || len(sbRes.Data.(ListData).Rows) != 1 || sbRes.Data.(ListData).Rows[0]["id"] != "BL-322" {
		t.Fatalf("list superseded_by: %#v", sbRes)
	}
	assertNoImpliedPrefixLeak(t, "list superseded_by", sbRes)

	// Refused queries and options.
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"unknown option --by", []string{"--by", "class"}, "usage: aira list"},
		{"limit and all", []string{"--limit", "10", "--all"}, "usage: aira list"},
		{"zero limit", []string{"--limit", "0"}, "usage: aira list"},
		{"plain text", []string{"renderer"}, "usage: aira list"},
		{"duplicate key", []string{"status:queued", "status:done"}, "usage: aira list"},
		{"unknown key", []string{"owner:alice"}, "valid keys:"},
	} {
		r := Run(ctx, proj, "list", tc.args, nil)
		if r.OK || r.Code != "E_SELECTOR_INVALID" || r.Exit != 2 || !strings.Contains(r.Error, tc.want) {
			t.Fatalf("%s: got %#v, want E_SELECTOR_INVALID containing %q", tc.name, r, tc.want)
		}
	}

	// Paging: add 120 queued BL entries (BL-100..BL-219) -> total 122 queued BL.
	ledger := filepath.Join(proj.Root, "docs", "ledger")
	for i := 100; i <= 219; i++ {
		body := fmt.Sprintf("---\nstatus: queued\nsev: P3\n---\n**Item %d.**\n", i)
		if err := os.WriteFile(filepath.Join(ledger, fmt.Sprintf("BL-%d.md", i)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	paged := Run(ctx, proj, "list", []string{"prefix:BL status:queued"}, nil)
	if !paged.OK || paged.Exit != 0 {
		t.Fatalf("paged list: %#v", paged)
	}
	pd := paged.Data.(ListData)
	if pd.Total != 122 || len(pd.Rows) != 50 || !pd.Truncated {
		t.Fatalf("paged: total=%d len=%d truncated=%v", pd.Total, len(pd.Rows), pd.Truncated)
	}
	if pd.Rows[0]["id"] != "BL-100" || pd.Rows[49]["id"] != "BL-149" {
		t.Fatalf("paged bounds: first=%v last=%v", pd.Rows[0]["id"], pd.Rows[49]["id"])
	}
	if len(paged.Warnings) == 0 || !strings.Contains(paged.Warnings[0], CodeTruncated) || !strings.Contains(paged.Warnings[0], "72") {
		t.Fatalf("paged warnings=%v, want W_TRUNCATED mentioning 72", paged.Warnings)
	}

	lim200 := Run(ctx, proj, "list", []string{"prefix:BL status:queued", "--limit", "200"}, nil)
	ld200 := lim200.Data.(ListData)
	if ld200.Total != 122 || len(ld200.Rows) != 122 || ld200.Truncated || len(lim200.Warnings) != 0 {
		t.Fatalf("limit 200: %#v", lim200)
	}

	allRes := Run(ctx, proj, "list", []string{"prefix:BL status:queued", "--all"}, nil)
	ad := allRes.Data.(ListData)
	if ad.Total != 122 || len(ad.Rows) != 122 || ad.Truncated || ad.Rows[0]["id"] != "BL-100" || ad.Rows[121]["id"] != "BL-4657" {
		t.Fatalf("all: total=%d len=%d first=%v last=%v", ad.Total, len(ad.Rows), ad.Rows[0]["id"], ad.Rows[len(ad.Rows)-1]["id"])
	}
}

func TestCheckStoreMissingAndUncappedProblems(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	// Missing store.dir -> E_STORE_MISSING (exit 1).
	missingProj := proj
	missingProj.Store.Dir = ".aira/ledger"
	for _, verbArgs := range []struct {
		verb string
		args []string
	}{
		{"check", []string{"--store"}},
		{"list", []string{"--all"}},
		{"show", []string{"BL-1"}},
		{"refs", []string{"BL-1"}},
	} {
		r := Run(ctx, missingProj, verbArgs.verb, verbArgs.args, nil)
		if r.OK || r.Code != CodeStoreMissing || r.Exit != 1 {
			t.Fatalf("%s on missing store: %#v", verbArgs.verb, r)
		}
		assertNoImpliedPrefixLeak(t, "missing store "+verbArgs.verb, r)
	}

	// Uncapped problems across > 60 broken files.
	ledger := filepath.Join(proj.Root, "docs", "ledger")
	for i := 1; i <= 65; i++ {
		if err := os.WriteFile(filepath.Join(ledger, fmt.Sprintf("BL-%d.md", 5000+i)), []byte("---\nstatus: retired\nsev: P9\n---\nX.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	res := Run(ctx, proj, "check", []string{"--store"}, nil)
	if !res.OK || res.Code != "FAIL" || res.Exit != 1 {
		t.Fatalf("check --store fail: %#v", res)
	}
	probs := res.Data.(CheckData).Problems
	if len(probs) != 130 { // 65 files * 2 problems each (E_ENTRY_STATUS + E_ENTRY_VALUE)
		t.Fatalf("expected 130 uncapped problems, got %d", len(probs))
	}
	assertNoImpliedPrefixLeak(t, "check uncapped", res)
}

func TestRefsMentionsCommitsTruncationAndGitEnvScrubbing(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	// Add a tracked file with BL-683 (match) and BL-6830 (non-match), and 5 commits naming BL-683.
	if err := os.WriteFile(filepath.Join(proj.Root, "notes.md"), []byte("see BL-683 and BL-6830\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, proj.Root, "add", "notes.md")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "BL-683: note 1")
	for i := 2; i <= 5; i++ {
		runGitTest(t, proj.Root, "commit", "--allow-empty", "-q", "-m", fmt.Sprintf("BL-683: note %d", i))
	}
	// Commit mentioning BL-6830 must not match BL-683.
	runGitTest(t, proj.Root, "commit", "--allow-empty", "-q", "-m", "BL-6830: unrelated")

	res := Run(ctx, proj, "refs", []string{"FEE-BL-683"}, nil)
	if !res.OK || res.Code != "OK" || res.Exit != 0 {
		t.Fatalf("refs FEE-BL-683: %#v", res)
	}
	assertNoImpliedPrefixLeak(t, "refs FEE-BL-683", res)
	rd := res.Data.(RefsData)
	if rd.Definition == nil || *rd.Definition != "docs/ledger/BL-683.md" {
		t.Fatalf("definition=%v, want docs/ledger/BL-683.md", rd.Definition)
	}
	if rd.SupersededBy != nil {
		t.Fatalf("superseded_by=%v, want nil", *rd.SupersededBy)
	}
	if !reflect.DeepEqual(rd.SupersededFrom, []string{"BL-322"}) {
		t.Fatalf("superseded_from=%v, want [BL-322]", rd.SupersededFrom)
	}
	if len(rd.Files) != 1 || rd.Files[0] != "notes.md:1: see BL-683 and BL-6830" {
		t.Fatalf("files=%v, want [notes.md:1: see BL-683 and BL-6830]", rd.Files)
	}
	// BL-322 mentions BL-683 in both front matter and body.
	if len(rd.Entries) != 2 {
		t.Fatalf("entries=%v, want 2 lines from BL-322", rd.Entries)
	}
	if !strings.HasPrefix(rd.Entries[0], "docs/ledger/BL-322.md:3: ") {
		t.Fatalf("entries[0]=%q, want 'path:line: text' format", rd.Entries[0])
	}
	// commits.count == 5, commits.newest capped at 3, each with full 40-char SHA.
	if rd.Commits.Count != 5 || len(rd.Commits.Newest) != 3 {
		t.Fatalf("commits=%#v, want count=5 len(newest)=3", rd.Commits)
	}
	headSHA := strings.TrimSpace(runGitTest(t, proj.Root, "rev-parse", "HEAD~1"))
	if rd.Commits.Newest[0] != headSHA+" BL-683: note 5" {
		t.Fatalf("newest commit=%q, want %q", rd.Commits.Newest[0], headSHA+" BL-683: note 5")
	}

	// Superseded entry reports superseded_by.
	res322 := Run(ctx, proj, "refs", []string{"BL-322"}, nil)
	if !res322.OK {
		t.Fatalf("refs BL-322: %#v", res322)
	}
	rd322 := res322.Data.(RefsData)
	if rd322.SupersededBy == nil || *rd322.SupersededBy != "BL-683" {
		t.Fatalf("BL-322 superseded_by=%v, want BL-683", rd322.SupersededBy)
	}

	// Non-existent entry has definition == nil and still succeeds.
	resAbsent := Run(ctx, proj, "refs", []string{"BL-99999"}, nil)
	if !resAbsent.OK || resAbsent.Exit != 0 {
		t.Fatalf("refs absent: %#v", resAbsent)
	}
	if resAbsent.Data.(RefsData).Definition != nil {
		t.Fatalf("absent entry definition=%v, want nil", *resAbsent.Data.(RefsData).Definition)
	}

	// Truncation across groups with default limit 10, --limit 2, and --all.
	ledger := filepath.Join(proj.Root, "docs", "ledger")
	for i := 1; i <= 12; i++ {
		content := fmt.Sprintf("---\nstatus: superseded\nsuperseded_by: BL-683\n---\nSee BL-683.\n")
		if err := os.WriteFile(filepath.Join(ledger, fmt.Sprintf("BL-%d.md", 8000+i)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	trunc := Run(ctx, proj, "refs", []string{"BL-683"}, nil)
	td := trunc.Data.(RefsData)
	if !td.Truncated || len(td.SupersededFrom) != 10 || td.Totals.SupersededFrom != 13 {
		t.Fatalf("refs truncated: %#v", td)
	}
	if len(td.Entries) != 10 || td.Totals.Entries != 26 {
		t.Fatalf("refs entries truncated: len=%d total=%d", len(td.Entries), td.Totals.Entries)
	}
	if len(trunc.Warnings) != 1 || !strings.Contains(trunc.Warnings[0], CodeTruncated) ||
		!strings.Contains(trunc.Warnings[0], "entries") || !strings.Contains(trunc.Warnings[0], "superseded_from") {
		t.Fatalf("refs truncation warning=%v", trunc.Warnings)
	}

	allRefs := Run(ctx, proj, "refs", []string{"BL-683", "--all"}, nil)
	ard := allRefs.Data.(RefsData)
	if ard.Truncated || len(ard.SupersededFrom) != 13 || len(ard.Entries) != 26 || len(allRefs.Warnings) != 0 {
		t.Fatalf("refs --all: %#v", allRefs)
	}

	// Git hook environment scrubbing: poison GIT_DIR/GIT_INDEX_FILE/GIT_WORK_TREE
	// to point at a completely separate repo with different commits/files.
	otherRepo := t.TempDir()
	if err := os.WriteFile(filepath.Join(otherRepo, "poison.txt"), []byte("BL-683 poison\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	initGitRepo(t, otherRepo)
	runGitTest(t, otherRepo, "commit", "--allow-empty", "-q", "-m", "BL-683: poison commit")

	t.Setenv("GIT_DIR", filepath.Join(otherRepo, ".git"))
	t.Setenv("GIT_WORK_TREE", otherRepo)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(otherRepo, ".git", "index"))

	hookRes := Run(ctx, proj, "refs", []string{"BL-683", "--all"}, nil)
	if !hookRes.OK {
		t.Fatalf("refs under poisoned GIT_DIR: %#v", hookRes)
	}
	hrd := hookRes.Data.(RefsData)
	if hrd.Commits.Count != 5 || len(hrd.Files) != 1 || strings.Contains(hrd.Files[0], "poison") {
		t.Fatalf("GIT_DIR leaked into refs: commits=%#v files=%#v", hrd.Commits, hrd.Files)
	}
}

func TestRefsOnUnbornHeadRepo(t *testing.T) {
	root := t.TempDir()
	storeDir := filepath.Join(root, "docs", "ledger")
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storeDir, "BL-1.md"), []byte("---\nstatus: queued\n---\n**Hello.**\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, root, "init", "-q", ".")

	proj := Project{
		Root:      root,
		CommonDir: filepath.Join(root, ".git"),
		Store: domain.EntryStoreConfig{
			Format: domain.EntryFormatV1,
			Dir:    "docs/ledger",
			Classes: []domain.EntryClassConfig{
				{Name: "backlog", Prefixes: []string{"BL"}, Statuses: []string{"queued"}},
			},
		},
	}

	res := Run(context.Background(), proj, "refs", []string{"BL-1"}, nil)
	if !res.OK || res.Exit != 0 {
		t.Fatalf("refs on unborn HEAD: %#v", res)
	}
	rd := res.Data.(RefsData)
	if rd.Commits.Count != 0 || len(rd.Commits.Newest) != 0 || len(rd.Files) != 0 {
		t.Fatalf("refs unborn HEAD data: %#v", rd)
	}
}

// verifies: AIRA-403
func TestRefsFilesNULFramedNonASCIIAndHostileGitConfig(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	naiveDir := filepath.Join(proj.Root, "docs", "naïve")
	if err := os.MkdirAll(naiveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(naiveDir, "notes.md"), []byte("see BL-683 here\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, proj.Root, "add", "-A")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "naive")

	want := []string{"docs/naïve/notes.md:1: see BL-683 here"}
	res := Run(ctx, proj, "refs", []string{"BL-683"}, nil)
	if !res.OK || res.Exit != 0 {
		t.Fatalf("refs BL-683: %#v", res)
	}
	if got := res.Data.(RefsData).Files; !reflect.DeepEqual(got, want) {
		t.Fatalf("refs files = %#v, want %#v", got, want)
	}

	// Hostile global .gitconfig enabling column numbers, disabling line numbers,
	// forcing C-quoting of non-ASCII paths, and forcing color output.
	fakeHome := t.TempDir()
	gitconfig := "[grep]\n\tcolumn = true\n\tlineNumber = false\n[core]\n\tquotePath = true\n[color]\n\tgrep = always\n"
	if err := os.WriteFile(filepath.Join(fakeHome, ".gitconfig"), []byte(gitconfig), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	resHostile := Run(ctx, proj, "refs", []string{"BL-683"}, nil)
	if !resHostile.OK || resHostile.Exit != 0 {
		t.Fatalf("refs BL-683 under hostile gitconfig: %#v", resHostile)
	}
	if got := resHostile.Data.(RefsData).Files; !reflect.DeepEqual(got, want) {
		t.Fatalf("refs files under hostile gitconfig = %#v, want %#v", got, want)
	}
}

// verifies: AIRA-403
func TestEntryGitOutputIgnoresGitConfig(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	// Create a submodule whose file mentions BL-683 (must be ignored by refs).
	subSrc := filepath.Join(t.TempDir(), "subsrc")
	if err := os.MkdirAll(subSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, subSrc, "init", "-q")
	if err := os.WriteFile(filepath.Join(subSrc, "s.md"), []byte("BL-683 in sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, subSrc, "add", "-A")
	runGitTest(t, subSrc, "commit", "-q", "-m", "s")
	runGitTest(t, proj.Root, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", subSrc, "sub")

	// Create a tracked file whose path contains a newline.
	newlineDir := filepath.Join(proj.Root, "docs", "x")
	if err := os.MkdirAll(newlineDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newlineDir, "a\nb.md"), []byte("see BL-683 here\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, proj.Root, "add", "-A")

	// Sign the commit with ssh-keygen when available so log.showSignature=true is exercised on a real signature.
	if sshKeygen, err := exec.LookPath("ssh-keygen"); err == nil {
		keyPath := filepath.Join(t.TempDir(), "key")
		cmd := exec.Command(sshKeygen, "-q", "-t", "ed25519", "-N", "", "-f", keyPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v\n%s", err, out)
		}
		runGitTest(t, proj.Root, "-c", "gpg.format=ssh", "-c", "user.signingkey="+keyPath, "commit", "-q", "-S", "-m", "BL-683: signed")
	} else {
		runGitTest(t, proj.Root, "commit", "-q", "-m", "BL-683: signed")
	}
	sha := strings.TrimSpace(runGitTest(t, proj.Root, "rev-parse", "HEAD"))

	cleanHome := t.TempDir()
	t.Setenv("HOME", cleanHome)
	cleanRes := Run(ctx, proj, "refs", []string{"BL-683"}, nil)
	if !cleanRes.OK || cleanRes.Exit != 0 {
		t.Fatalf("clean refs BL-683: %#v", cleanRes)
	}
	cleanData := cleanRes.Data.(RefsData)
	wantCommits := RefsCommits{Count: 1, Newest: []string{sha + " BL-683: signed"}}
	if !reflect.DeepEqual(cleanData.Commits, wantCommits) {
		t.Fatalf("clean refs commits = %#v, want %#v", cleanData.Commits, wantCommits)
	}
	wantFiles := []string{"docs/x/a\nb.md:1: see BL-683 here"}
	if !reflect.DeepEqual(cleanData.Files, wantFiles) {
		t.Fatalf("clean refs files = %#v, want %#v", cleanData.Files, wantFiles)
	}

	hostileHome := t.TempDir()
	hostileCfg := "[core]\n\tabbrev = 20\n\tquotePath = true\n[log]\n\tshowSignature = true\n\tshowRoot = false\n[submodule]\n\trecurse = true\n[grep]\n\tcolumn = true\n\tlineNumber = false\n[color]\n\tui = always\n"
	if err := os.WriteFile(filepath.Join(hostileHome, ".gitconfig"), []byte(hostileCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", hostileHome)

	hostileRes := Run(ctx, proj, "refs", []string{"BL-683"}, nil)
	if !hostileRes.OK || hostileRes.Exit != 0 {
		t.Fatalf("hostile refs BL-683: %#v", hostileRes)
	}
	if !reflect.DeepEqual(hostileRes.Data.(RefsData), cleanData) {
		t.Fatalf("hostile refs != clean refs:\nhostile=%#v\nclean=  %#v", hostileRes.Data.(RefsData), cleanData)
	}

	// Delete root-commit BL-4657.md; under log.showRoot=false, create BL must still see it and allocate BL-4658.
	runGitTest(t, proj.Root, "rm", "-q", "docs/ledger/BL-4657.md")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "del")

	cr := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**X.**\n"))
	if !cr.OK || cr.Exit != 0 {
		t.Fatalf("hostile create BL: %#v", cr)
	}
	if gotID := cr.Data.(EntryWriteData).ID; gotID != "BL-4658" {
		t.Fatalf("hostile create BL allocated %q, want BL-4658", gotID)
	}
}

// verifies: AIRA-403
func TestParseGitGrepNULRefusesMalformed(t *testing.T) {
	// Valid record with newline inside tracked file path parses cleanly.
	valid, err := parseGitGrepNUL("docs/x/a\nb.md\x001\x00see BL-683 here\n")
	if err != nil {
		t.Fatalf("parseGitGrepNUL(valid newline path): %v", err)
	}
	if !reflect.DeepEqual(valid, []string{"docs/x/a\nb.md:1: see BL-683 here"}) {
		t.Fatalf("parseGitGrepNUL(valid) = %#v", valid)
	}

	malformedCases := []struct {
		name string
		raw  string
	}{
		{name: "no-nul", raw: "docs/a.md:1: BL-683\n"},
		{name: "single-nul", raw: "docs/a.md\x001: BL-683\n"},
		{name: "empty-path", raw: "\x001\x00BL-683\n"},
		{name: "non-numeric-line", raw: "docs/a.md\x00abc\x00BL-683\n"},
		{name: "zero-line", raw: "docs/a.md\x000\x00BL-683\n"},
		{name: "missing-trailing-lf", raw: "docs/a.md\x001\x00BL-683"},
		{name: "extra-nul-column-leak", raw: "docs/a.md\x001\x005\x00BL-683\n"},
		{name: "trailing-junk-after-valid", raw: "docs/a.md\x001\x00BL-683\ntrailing"},
	}
	for _, tc := range malformedCases {
		t.Run(tc.name, func(t *testing.T) {
			if hits, err := parseGitGrepNUL(tc.raw); err == nil {
				t.Fatalf("parseGitGrepNUL(%q) succeeded with %#v, want error", tc.raw, hits)
			}
		})
	}

	// End-to-end: malformed git grep output surfaces E_GIT_SCAN (exit 4), never silently skipped.
	proj := conformanceProject(t)
	shimDir := t.TempDir()
	script := "#!/bin/sh\nprintf 'malformed-without-nul\\n'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	res := Run(context.Background(), proj, "refs", []string{"BL-683"}, nil)
	if res.OK || res.Code != "E_GIT_SCAN" || res.Exit != 4 {
		t.Fatalf("refs with malformed git grep output: %#v, want E_GIT_SCAN exit 4", res)
	}
}
