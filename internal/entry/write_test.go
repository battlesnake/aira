package entry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"aira/internal/domain"
	"aira/internal/gitcontext"
)

// verifies: AIRA-401, AIRA-403

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	for _, de := range entries {
		if strings.HasPrefix(de.Name(), ".aira-entry-") {
			t.Fatalf("leaked temp file in %s: %s", dir, de.Name())
		}
	}
}

// verifies: AIRA-403
func TestContainsImpliedPrefixTokenAndA4NoRewrite(t *testing.T) {
	tokenCases := []struct {
		text string
		want bool
	}{
		{"FEE-BL-1", true},
		{"FEE-FEE-BL-1", true},
		{"fee-bl-1", true},
		{"foo=FEE-BL-1 bar=fee-VR-2", true},
		{"/tmp/FEE-missing.md", true},
		{"ßFEE-BL-1", true},
		{"İ-FEE-BL-1", true},
		{"COFFEE-x", false},
		{"COFFEE-x:y", false},
		{"/nonexistent/coffee-notes.md", false},
		{"BL-683", false},
		{"FEESPEND-40", false},
	}
	for _, tc := range tokenCases {
		if got := containsImpliedPrefixToken(tc.text, "FEE"); got != tc.want {
			t.Errorf("containsImpliedPrefixToken(%q, FEE) = %v, want %v", tc.text, got, tc.want)
		}
	}

	proj := conformanceProject(t)
	ctx := context.Background()

	// 1. show --fields FEE-BL-1 refuses without leaking FEE-.
	badFields := Run(ctx, proj, "show", []string{"BL-683", "--fields", "FEE-BL-1"}, nil)
	if badFields.OK || badFields.Code != "E_SELECTOR_INVALID" || badFields.Exit != 2 {
		t.Fatalf("show --fields FEE-BL-1: %#v", badFields)
	}
	assertNoImpliedPrefixLeak(t, "show --fields FEE-BL-1", badFields)

	// 2. show FEE-FEE-BL-1 refuses without leaking FEE- and without falsely claiming `"BL-1" is not`.
	dblFee := Run(ctx, proj, "show", []string{"FEE-FEE-BL-1"}, nil)
	if dblFee.OK || dblFee.Code != "E_ID_INVALID" || dblFee.Exit != 2 {
		t.Fatalf("show FEE-FEE-BL-1: %#v", dblFee)
	}
	assertNoImpliedPrefixLeak(t, "show FEE-FEE-BL-1", dblFee)
	if strings.Contains(dblFee.Error, `"BL-1" is not`) {
		t.Fatalf("show FEE-FEE-BL-1 falsely rewrote quoted text: %q", dblFee.Error)
	}

	// 3. list COFFEE-x:y quotes COFFEE-x truthfully (never rewrites to COFx).
	coffee := Run(ctx, proj, "list", []string{"COFFEE-x:y"}, nil)
	if coffee.OK || coffee.Code != "E_SELECTOR_INVALID" || coffee.Exit != 2 {
		t.Fatalf("list COFFEE-x:y: %#v", coffee)
	}
	if strings.Contains(coffee.Error, "COFx") || !strings.Contains(coffee.Error, "COFFEE-x") {
		t.Fatalf("list COFFEE-x:y error = %q, want truthful COFFEE-x without COFx", coffee.Error)
	}

	// 4. list prefix:bl and prefix:FEE-BL canonicalise at input edge -> total 4.
	for _, term := range []string{"prefix:bl", "prefix:FEE-BL", "prefix:fee-bl"} {
		lr := Run(ctx, proj, "list", []string{term, "--all"}, nil)
		if !lr.OK || lr.Exit != 0 || lr.Data.(ListData).Total != 4 {
			t.Fatalf("list %s --all: %#v (want total 4)", term, lr)
		}
		assertNoImpliedPrefixLeak(t, "list "+term, lr)
	}

	// 5. note --body-file /nonexistent/coffee-notes.md preserves coffee-notes.md intact.
	coffeeNote := Run(ctx, proj, "note", []string{"BL-683", "--body-file", "/nonexistent/coffee-notes.md"}, nil)
	if coffeeNote.OK || coffeeNote.Code != "E_NOT_FOUND" || coffeeNote.Exit != 2 {
		t.Fatalf("note coffee-notes.md: %#v", coffeeNote)
	}
	if !strings.Contains(coffeeNote.Error, "coffee-notes.md") {
		t.Fatalf("note coffee-notes.md rewrote filename: %q", coffeeNote.Error)
	}

	// 6. create FEE-BL canonicalises prefix -> allocates BL-*, zero FEE- leak.
	crFee := Run(ctx, proj, "create", []string{"FEE-BL", "--body-file", "-"}, strings.NewReader("**Y.**\n"))
	if !crFee.OK || crFee.Exit != 0 {
		t.Fatalf("create FEE-BL: %#v", crFee)
	}
	assertNoImpliedPrefixLeak(t, "create FEE-BL", crFee)
	if !strings.HasPrefix(crFee.Data.(EntryWriteData).ID, "BL-") {
		t.Fatalf("create FEE-BL ID = %q, want BL-*", crFee.Data.(EntryWriteData).ID)
	}

	// 7. set BL-4657 status=superseded superseded_by=FEE-BL-683 writes bare BL-683, zero FEE- leak.
	setFee := Run(ctx, proj, "set", []string{"BL-4657", "status=superseded", "superseded_by=FEE-BL-683"}, nil)
	if !setFee.OK || setFee.Exit != 0 {
		t.Fatalf("set superseded_by=FEE-BL-683: %#v", setFee)
	}
	assertNoImpliedPrefixLeak(t, "set superseded_by=FEE-BL-683", setFee)
	raw4657, err := os.ReadFile(filepath.Join(proj.Root, "docs", "ledger", "BL-4657.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw4657), "\nsuperseded_by: BL-683\n") {
		t.Fatalf("BL-4657.md did not canonicalise superseded_by:\n%s", string(raw4657))
	}

	// 8. create BL status=superseded superseded_by=FEE-BL-683 writes bare BL-683, zero FEE- leak.
	crFeeSup := Run(ctx, proj, "create", []string{"BL", "status=superseded", "superseded_by=FEE-BL-683", "--body-file", "-"}, strings.NewReader("**Fee sup.**\n"))
	if !crFeeSup.OK || crFeeSup.Exit != 0 {
		t.Fatalf("create superseded_by=FEE-BL-683: %#v", crFeeSup)
	}
	assertNoImpliedPrefixLeak(t, "create superseded_by=FEE-BL-683", crFeeSup)
	crSupPath := filepath.Join(proj.Root, filepath.FromSlash(crFeeSup.Data.(EntryWriteData).Path))
	rawCrSup, err := os.ReadFile(crSupPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawCrSup), "\nsuperseded_by: BL-683\n") {
		t.Fatalf("created entry did not canonicalise superseded_by:\n%s", string(rawCrSup))
	}
}

func TestCreateBasicCanonicalBytesDefaultsAndValidation(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	// Create with default status + explicit sev=P2 via stdin (`-`).
	res := Run(ctx, proj, "create", []string{"BL", "sev=P2", "--body-file", "-"}, strings.NewReader("**Add a paging flag to the row verb.**\n"))
	if !res.OK || res.Code != "OK" || res.Exit != 0 {
		t.Fatalf("create BL: %#v", res)
	}
	assertNoImpliedPrefixLeak(t, "create BL", res)
	wd := res.Data.(EntryWriteData)
	if wd.ID != "BL-4658" || wd.Path != "docs/ledger/BL-4658.md" {
		t.Fatalf("create data = %#v, want BL-4658", wd)
	}
	gotBytes, err := os.ReadFile(filepath.Join(proj.Root, "docs", "ledger", "BL-4658.md"))
	if err != nil {
		t.Fatal(err)
	}
	wantBytes := "---\nstatus: queued\nsev: P2\n---\n**Add a paging flag to the row verb.**\n"
	if string(gotBytes) != wantBytes {
		t.Fatalf("BL-4658.md bytes:\ngot:  %q\nwant: %q", string(gotBytes), wantBytes)
	}
	assertNoTempFiles(t, filepath.Join(proj.Root, "docs", "ledger"))

	// `new` alias works identically.
	aliasRes := Run(ctx, proj, "new", []string{"--body-file=-", "BL"}, strings.NewReader("\n\n**Via alias.**\n\n"))
	if !aliasRes.OK || aliasRes.Data.(EntryWriteData).ID != "BL-4659" {
		t.Fatalf("new alias: %#v", aliasRes)
	}

	// Requirement class has no default_status -> status= required (E_ENTRY_STATUS listing statuses).
	noStatus := Run(ctx, proj, "create", []string{"VR", "--body-file", "-"}, strings.NewReader("**No default status.**\n"))
	if noStatus.OK || noStatus.Code != domain.CodeEntryStatus || noStatus.Exit != 2 {
		t.Fatalf("create VR without status: %#v", noStatus)
	}
	if !strings.Contains(noStatus.Error, "boundary") || !strings.Contains(noStatus.Error, "planned") {
		t.Fatalf("E_ENTRY_STATUS should list allowed statuses: %q", noStatus.Error)
	}

	// With explicit status= and --body-file <path> from file.
	bodyPath := filepath.Join(t.TempDir(), "body.md")
	if err := os.WriteFile(bodyPath, []byte("**Requirement from file.**\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vrRes := Run(ctx, proj, "create", []string{"VR", "status=planned", "--body-file", bodyPath}, nil)
	if !vrRes.OK || vrRes.Data.(EntryWriteData).ID != "VR-209" {
		t.Fatalf("create VR from file: %#v", vrRes)
	}

	// Missing --body-file path -> E_NOT_FOUND (exit 2).
	missingBody := Run(ctx, proj, "create", []string{"BL", "--body-file", filepath.Join(t.TempDir(), "FEE-missing.md")}, nil)
	if missingBody.OK || missingBody.Code != "E_NOT_FOUND" || missingBody.Exit != 2 {
		t.Fatalf("create missing body file: %#v", missingBody)
	}
	assertNoImpliedPrefixLeak(t, "create missing body file", missingBody)

	// Undeclared prefix (including double implied prefix) -> E_ENTRY_PREFIX (exit 2), no FEE- leak.
	for _, rawPrefix := range []string{"ZZ", "FEE-ZZ", "FEE-FEE-BL"} {
		badPref := Run(ctx, proj, "create", []string{rawPrefix, "--body-file", "-"}, strings.NewReader("**X.**\n"))
		if badPref.OK || badPref.Code != domain.CodeEntryPrefix || badPref.Exit != 2 {
			t.Fatalf("create %s: %#v", rawPrefix, badPref)
		}
		assertNoImpliedPrefixLeak(t, "create "+rawPrefix, badPref)
	}

	// A7: Refused create names store.dir with id=nil (never placeholder <PREFIX>-1.md).
	badSev := Run(ctx, proj, "create", []string{"BL", "sev=P9", "--body-file", "-"}, strings.NewReader("**X.**\n"))
	if badSev.OK || badSev.Code != domain.CodeEntryValue || badSev.Exit != 2 {
		t.Fatalf("create BL sev=P9: %#v", badSev)
	}
	badSevProbs := badSev.Data.(EntryProblemsData).Problems
	if len(badSevProbs) == 0 {
		t.Fatal("create BL sev=P9 expected non-empty problems")
	}
	for _, p := range badSevProbs {
		if p.ID != nil || p.Path != "docs/ledger" {
			t.Fatalf("A7 violation on create BL sev=P9: problem=%#v, want id=nil path=docs/ledger", p)
		}
	}

	// Invalid body text -> E_ENTRY_TEXT / E_ENTRY_FRAME, writes nothing.
	badCR := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("Line 1.\r\n"))
	if badCR.OK || badCR.Code != domain.CodeEntryText || badCR.Exit != 2 {
		t.Fatalf("create CR body: %#v", badCR)
	}
	badEmpty := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("\n\n"))
	if badEmpty.OK || badEmpty.Code != domain.CodeEntryFrame || badEmpty.Exit != 2 {
		t.Fatalf("create empty body: %#v", badEmpty)
	}
	badLeadSpace := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader(" indented.\n"))
	if badLeadSpace.OK || badLeadSpace.Code != domain.CodeEntryFrame || badLeadSpace.Exit != 2 {
		t.Fatalf("create leading space body: %#v", badLeadSpace)
	}

	// Newline injection in a field value must be refused (never smuggles a front-matter line).
	injectRes := Run(ctx, proj, "create", []string{"BL", "sev=P2\nstatus: done", "--body-file", "-"}, strings.NewReader("**Inject.**\n"))
	if injectRes.OK || injectRes.Code != domain.CodeEntryValue || injectRes.Exit != 2 {
		t.Fatalf("create newline injection: %#v", injectRes)
	}

	// Stage-4 checks on create: missing target and self-supersession both refused with id=nil, path=store.dir (A7).
	badSup := Run(ctx, proj, "create", []string{"BL", "status=superseded", "superseded_by=BL-9999", "--body-file", "-"}, strings.NewReader("**Dangling.**\n"))
	if badSup.OK || badSup.Code != domain.CodeEntrySuperseded || badSup.Exit != 2 {
		t.Fatalf("create dangling superseded_by: %#v", badSup)
	}
	for _, p := range badSup.Data.(EntryProblemsData).Problems {
		if p.ID != nil || p.Path != "docs/ledger" {
			t.Fatalf("A7 violation on stage-4 create refusal: %#v", p)
		}
	}
	// Next BL would be BL-4660: self-superseding it must fail stage 4 and write nothing.
	selfSup := Run(ctx, proj, "create", []string{"BL", "status=superseded", "superseded_by=BL-4660", "--body-file", "-"}, strings.NewReader("**Self.**\n"))
	if selfSup.OK || selfSup.Code != domain.CodeEntrySuperseded || selfSup.Exit != 2 {
		t.Fatalf("create self superseded_by: %#v", selfSup)
	}
	for _, p := range selfSup.Data.(EntryProblemsData).Problems {
		if p.ID != nil || p.Path != "docs/ledger" {
			t.Fatalf("A7 violation on self-superseded create refusal: %#v", p)
		}
	}
	if _, err := os.Stat(filepath.Join(proj.Root, "docs", "ledger", "BL-4660.md")); !os.IsNotExist(err) {
		t.Fatal("failed create wrote BL-4660.md")
	}

	// Invalid ID carrying implied prefix in superseded_by refused as E_ENTRY_VALUE without leaking FEE-.
	badFeeSup := Run(ctx, proj, "create", []string{"BL", "status=superseded", "superseded_by=FEE-0", "--body-file", "-"}, strings.NewReader("**Fee sup.**\n"))
	if badFeeSup.OK || badFeeSup.Code != domain.CodeEntryValue || badFeeSup.Exit != 2 {
		t.Fatalf("create FEE-0 superseded_by: %#v", badFeeSup)
	}
	assertNoImpliedPrefixLeak(t, "create FEE-0", badFeeSup)

	// Missing store.dir -> E_STORE_MISSING (exit 1).
	missingProj := proj
	missingProj.Store.Dir = ".aira/missing-ledger"
	missStore := Run(ctx, missingProj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**X.**\n"))
	if missStore.OK || missStore.Code != CodeStoreMissing || missStore.Exit != 1 {
		t.Fatalf("create missing store: %#v", missStore)
	}

	// Malformed options / missing args -> E_SELECTOR_INVALID with usage.
	for _, argv := range [][]string{
		{},
		{"BL"},
		{"BL", "--body-file"},
		{"BL", "--unknown", "x", "--body-file", "-"},
		{"BL", "notkeyval", "--body-file", "-"},
		{"BL", "sev+=P1", "--body-file", "-"},
	} {
		r := Run(ctx, proj, "create", argv, strings.NewReader("**X.**\n"))
		if r.OK || r.Code != "E_SELECTOR_INVALID" || r.Exit != 2 || !strings.Contains(r.Error, "usage: aira create") {
			t.Fatalf("create %v: %#v", argv, r)
		}
	}
}

func TestCreateOnUnbornHeadRepo(t *testing.T) {
	root := t.TempDir()
	storeDir := filepath.Join(root, "docs", "ledger")
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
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
				{Name: "backlog", Prefixes: []string{"BL"}, Statuses: []string{"queued"}, DefaultStatus: "queued"},
			},
		},
	}

	res := Run(context.Background(), proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**First entry ever.**\n"))
	if !res.OK || res.Exit != 0 || res.Data.(EntryWriteData).ID != "BL-1" {
		t.Fatalf("create on unborn HEAD: %#v", res)
	}
}

func TestCreateAllocationSafetyHistoryWorktreesFloorsAndHooks(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	// 1. Committed and then deleted ID is never reissued.
	r1 := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Will be deleted.**\n"))
	if !r1.OK || r1.Data.(EntryWriteData).ID != "BL-4658" {
		t.Fatalf("r1: %#v", r1)
	}
	runGitTest(t, proj.Root, "add", "-A")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "add BL-4658")
	runGitTest(t, proj.Root, "rm", "-q", "docs/ledger/BL-4658.md")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "delete BL-4658")

	r2 := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**After delete.**\n"))
	if !r2.OK || r2.Data.(EntryWriteData).ID != "BL-4659" {
		t.Fatalf("r2 after delete: %#v", r2)
	}

	// 2. Linked worktree sees uncommitted BL-4659 in main worktree.
	wtBase := t.TempDir()
	wt2 := filepath.Join(wtBase, "wt2")
	runGitTest(t, proj.Root, "worktree", "add", "-q", wt2)
	wt2Proj := proj
	wt2Proj.Root = wt2
	r3 := Run(ctx, wt2Proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**From wt2.**\n"))
	if !r3.OK || r3.Data.(EntryWriteData).ID != "BL-4660" {
		t.Fatalf("r3 from wt2: %#v", r3)
	}

	// 3. Prunable/missing worktree, worktree without store.dir, non-canonical file, and nested subdir add nothing.
	wt3 := filepath.Join(wtBase, "wt3")
	runGitTest(t, proj.Root, "worktree", "add", "-q", wt3)
	if err := os.RemoveAll(wt3); err != nil {
		t.Fatal(err)
	}
	wt4 := filepath.Join(wtBase, "wt4")
	runGitTest(t, proj.Root, "worktree", "add", "-q", wt4)
	if err := os.RemoveAll(filepath.Join(wt4, "docs", "ledger")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt2, "docs", "ledger", "BL-99999.MD"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wt2, "docs", "ledger", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt2, "docs", "ledger", "sub", "BL-88888.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Split letter ignored: IN-4b exists in seed -> next IN is IN-5.
	inRes := Run(ctx, proj, "create", []string{"IN", "status=designed", "--body-file", "-"}, strings.NewReader("**After split letter.**\n"))
	if !inRes.OK || inRes.Data.(EntryWriteData).ID != "IN-5" {
		t.Fatalf("create IN after IN-4b: %#v", inRes)
	}

	// 4. Branch-only commit seen in a fresh clone.
	runGitTest(t, proj.Root, "checkout", "-q", "-b", "feat")
	r4 := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**On branch.**\n"))
	if !r4.OK || r4.Data.(EntryWriteData).ID != "BL-4661" {
		t.Fatalf("r4 on feat: %#v", r4)
	}
	runGitTest(t, proj.Root, "add", "-A")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "feat commit")
	runGitTest(t, proj.Root, "checkout", "-q", "master")

	cloneDir := filepath.Join(t.TempDir(), "clone")
	cloneCmd := exec.Command("git", "clone", "-q", proj.Root, cloneDir)
	cloneCmd.Env = append(gitcontext.ScrubbedEnvironment(), "GIT_NO_LAZY_FETCH=1")
	if out, err := cloneCmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone: %v\n%s", err, out)
	}
	cloneProj := proj
	cloneProj.Root = cloneDir
	cloneProj.CommonDir = filepath.Join(cloneDir, ".git")
	rClone := Run(ctx, cloneProj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**In clone.**\n"))
	if !rClone.OK || rClone.Data.(EntryWriteData).ID != "BL-4662" {
		t.Fatalf("rClone: %#v", rClone)
	}

	// 5. Shallow clone refused with E_ALLOCATION_UNSAFE (exit 1), writes nothing.
	shallowDir := filepath.Join(t.TempDir(), "shallow")
	shCmd := exec.Command("git", "clone", "-q", "--depth", "1", "file://"+proj.Root, shallowDir)
	shCmd.Env = append(gitcontext.ScrubbedEnvironment(), "GIT_NO_LAZY_FETCH=1")
	if out, err := shCmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone --depth 1: %v\n%s", err, out)
	}
	shallowProj := proj
	shallowProj.Root = shallowDir
	shallowProj.CommonDir = filepath.Join(shallowDir, ".git")
	rShallow := Run(ctx, shallowProj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Shallow.**\n"))
	if rShallow.OK || rShallow.Code != CodeAllocationUnsafe || rShallow.Exit != 1 {
		t.Fatalf("shallow create: %#v", rShallow)
	}
	assertNoTempFiles(t, filepath.Join(shallowDir, "docs", "ledger"))

	// 6. Floor lifts high-water mark.
	floorProj := proj
	floorProj.Store.Floors = map[string]int{"BL": 9000}
	rFloor := Run(ctx, floorProj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**After floor.**\n"))
	if !rFloor.OK || rFloor.Data.(EntryWriteData).ID != "BL-9001" {
		t.Fatalf("rFloor: %#v", rFloor)
	}
}

func TestCreateHistoryEdgeCasesSideBranchEvilMergeDetachedStashAndHook(t *testing.T) {
	// Fresh seed repo to test every history edge case in isolation.
	proj := conformanceProject(t)
	ctx := context.Background()

	// 1. Side branch adds and deletes BL-4658, is merged --no-ff, and deleted.
	runGitTest(t, proj.Root, "checkout", "-q", "-b", "side")
	rSide := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Side.**\n"))
	if !rSide.OK || rSide.Data.(EntryWriteData).ID != "BL-4658" {
		t.Fatalf("side create: %#v", rSide)
	}
	runGitTest(t, proj.Root, "add", "-A")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "add BL-4658")
	runGitTest(t, proj.Root, "rm", "-q", "docs/ledger/BL-4658.md")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "del BL-4658")
	runGitTest(t, proj.Root, "checkout", "-q", "master")
	runGitTest(t, proj.Root, "merge", "-q", "--no-ff", "-m", "merge side", "side")
	runGitTest(t, proj.Root, "branch", "-q", "-D", "side")

	rAfterMerge := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**After merge.**\n"))
	if !rAfterMerge.OK || rAfterMerge.Data.(EntryWriteData).ID != "BL-4659" {
		t.Fatalf("after merged+deleted side branch: %#v", rAfterMerge)
	}
	runGitTest(t, proj.Root, "add", "-A")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "keep BL-4659")

	// 2. Evil merge: a merge commit itself introduces BL-4660 (present in neither parent)
	// and a subsequent commit deletes it. Only `-m` sees BL-4660.
	runGitTest(t, proj.Root, "checkout", "-q", "-b", "evil-side")
	if err := os.WriteFile(filepath.Join(proj.Root, "evil-side.txt"), []byte("side\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, proj.Root, "add", "evil-side.txt")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "evil side")
	runGitTest(t, proj.Root, "checkout", "-q", "master")
	runGitTest(t, proj.Root, "merge", "-q", "--no-ff", "--no-commit", "evil-side")
	if err := os.WriteFile(filepath.Join(proj.Root, "docs", "ledger", "BL-4660.md"), []byte("---\nstatus: queued\n---\n**Evil merge.**\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, proj.Root, "add", "docs/ledger/BL-4660.md")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "evil merge adding BL-4660")
	runGitTest(t, proj.Root, "branch", "-q", "-D", "evil-side")
	runGitTest(t, proj.Root, "rm", "-q", "docs/ledger/BL-4660.md")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "remove evil BL-4660")

	rAfterEvil := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**After evil merge.**\n"))
	if !rAfterEvil.OK || rAfterEvil.Data.(EntryWriteData).ID != "BL-4661" {
		t.Fatalf("after evil merge: %#v", rAfterEvil)
	}
	runGitTest(t, proj.Root, "add", "-A")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "keep BL-4661")

	// 3. Detached HEAD's own commits count, even after deleting the file.
	runGitTest(t, proj.Root, "checkout", "-q", "--detach")
	rDet := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Detached.**\n"))
	if !rDet.OK || rDet.Data.(EntryWriteData).ID != "BL-4662" {
		t.Fatalf("detached create: %#v", rDet)
	}
	runGitTest(t, proj.Root, "add", "-A")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "add detached")
	runGitTest(t, proj.Root, "rm", "-q", "docs/ledger/BL-4662.md")
	runGitTest(t, proj.Root, "commit", "-q", "-m", "del detached")

	rStillDet := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Still detached.**\n"))
	if !rStillDet.OK || rStillDet.Data.(EntryWriteData).ID != "BL-4663" {
		t.Fatalf("still detached create: %#v", rStillDet)
	}

	// 4. Another linked worktree's detached HEAD commits count too (--all).
	detWt := filepath.Join(t.TempDir(), "det-wt")
	runGitTest(t, proj.Root, "worktree", "add", "-q", "--detach", detWt, "HEAD")
	detWtProj := proj
	detWtProj.Root = detWt
	rOtherDet := Run(ctx, detWtProj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Other detached.**\n"))
	if !rOtherDet.OK || rOtherDet.Data.(EntryWriteData).ID != "BL-4664" {
		t.Fatalf("other detached create: %#v", rOtherDet)
	}
	runGitTest(t, detWt, "add", "-A")
	runGitTest(t, detWt, "commit", "-q", "-m", "add other det")
	runGitTest(t, detWt, "rm", "-q", "docs/ledger/BL-4664.md")
	runGitTest(t, detWt, "commit", "-q", "-m", "del other det")

	// Main worktree sees BL-4664 from detWt's detached HEAD and allocates BL-4665.
	rMainAfterOtherDet := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Main after other det.**\n"))
	if !rMainAfterOtherDet.OK || rMainAfterOtherDet.Data.(EntryWriteData).ID != "BL-4665" {
		t.Fatalf("main after other detached: %#v", rMainAfterOtherDet)
	}

	// 5. Git hook override poisoning (GIT_DIR/GIT_INDEX_FILE/GIT_WORK_TREE pointing to another repo with BL-9001).
	otherRepo := conformanceProject(t)
	if err := os.WriteFile(filepath.Join(otherRepo.Root, "docs", "ledger", "BL-9001.md"), []byte("---\nstatus: queued\n---\n**Poison.**\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, otherRepo.Root, "add", "-A")
	runGitTest(t, otherRepo.Root, "commit", "-q", "-m", "poison 9001")

	t.Setenv("GIT_DIR", filepath.Join(otherRepo.Root, ".git"))
	t.Setenv("GIT_WORK_TREE", otherRepo.Root)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(otherRepo.Root, ".git", "index"))

	rHook := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**From hook.**\n"))
	if !rHook.OK || rHook.Data.(EntryWriteData).ID != "BL-4666" {
		t.Fatalf("hook create got %#v, want BL-4666 (not poisoned 9002)", rHook)
	}
	if _, err := os.Stat(filepath.Join(proj.Root, "docs", "ledger", "BL-4666.md")); err != nil {
		t.Fatalf("BL-4666.md not written in target repo: %v", err)
	}

	// 6. Entry reachable ONLY from refs/agent-stash/x.
	rStashed := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Stashed.**\n"))
	if !rStashed.OK || rStashed.Data.(EntryWriteData).ID != "BL-4667" {
		t.Fatalf("stashed create: %#v", rStashed)
	}
	runGitTest(t, proj.Root, "add", "-A")
	stashSHA := strings.TrimSpace(runGitTest(t, proj.Root, "stash", "create", "stashed"))
	if stashSHA == "" {
		t.Fatal("git stash create returned empty sha")
	}
	runGitTest(t, proj.Root, "update-ref", "refs/agent-stash/x", stashSHA)
	runGitTest(t, proj.Root, "reset", "-q", "--hard")
	if _, err := os.Stat(filepath.Join(proj.Root, "docs", "ledger", "BL-4667.md")); !os.IsNotExist(err) {
		t.Fatal("BL-4667.md should be gone after reset --hard")
	}

	rAfterStash := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**After stash.**\n"))
	if !rAfterStash.OK || rAfterStash.Data.(EntryWriteData).ID != "BL-4668" {
		t.Fatalf("after named stash ref: %#v, want BL-4668", rAfterStash)
	}
}

func TestCreateParallelAcrossLinkedWorktrees(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	wt2 := filepath.Join(t.TempDir(), "wt2")
	runGitTest(t, proj.Root, "worktree", "add", "-q", wt2)
	wt2Proj := proj
	wt2Proj.Root = wt2

	const perWorktree = 10
	type outcome struct {
		worktreeRoot string
		body         string
		res          Result
	}
	outcomes := make([]outcome, perWorktree*2)
	var wg sync.WaitGroup
	for i := 0; i < perWorktree; i++ {
		i := i
		wg.Add(2)
		go func() {
			defer wg.Done()
			body := fmt.Sprintf("**P%d.**", i+1)
			res := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader(body+"\n"))
			outcomes[i] = outcome{worktreeRoot: proj.Root, body: body, res: res}
		}()
		go func() {
			defer wg.Done()
			body := fmt.Sprintf("**Q%d.**", i+1)
			res := Run(ctx, wt2Proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader(body+"\n"))
			outcomes[perWorktree+i] = outcome{worktreeRoot: wt2Proj.Root, body: body, res: res}
		}()
	}
	wg.Wait()

	ids := make([]string, 0, len(outcomes))
	seen := make(map[string]bool, len(outcomes))
	for idx, o := range outcomes {
		if !o.res.OK || o.res.Exit != 0 {
			t.Fatalf("parallel worker %d failed: %#v", idx, o.res)
		}
		wd := o.res.Data.(EntryWriteData)
		if seen[wd.ID] {
			t.Fatalf("duplicate allocated ID %s", wd.ID)
		}
		seen[wd.ID] = true
		ids = append(ids, wd.ID)

		fullPath := filepath.Join(o.worktreeRoot, filepath.FromSlash(wd.Path))
		data, err := os.ReadFile(fullPath)
		if err != nil {
			t.Fatalf("missing file %s for %s: %v", fullPath, wd.ID, err)
		}
		if !strings.Contains(string(data), o.body) {
			t.Fatalf("file %s does not contain %q: %q", fullPath, o.body, string(data))
		}
	}

	sort.Slice(ids, func(i, j int) bool { return domain.EntryIDLess(ids[i], ids[j]) })
	if len(ids) != 20 || ids[0] != "BL-4658" || ids[19] != "BL-4677" {
		t.Fatalf("allocated IDs = %v, want BL-4658..BL-4677", ids)
	}
	assertNoTempFiles(t, filepath.Join(proj.Root, "docs", "ledger"))
	assertNoTempFiles(t, filepath.Join(wt2, "docs", "ledger"))
}

func TestSetMvNoteExactBytesStage4AndRefusals(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()
	ledger := filepath.Join(proj.Root, "docs", "ledger")

	// 1. Outgoing stage-4 failure leaves file untouched.
	bl683Path := filepath.Join(ledger, "BL-683.md")
	orig683, err := os.ReadFile(bl683Path)
	if err != nil {
		t.Fatal(err)
	}
	badSup := Run(ctx, proj, "set", []string{"BL-683", "status=superseded", "superseded_by=BL-9999"}, nil)
	if badSup.OK || badSup.Code != domain.CodeEntrySuperseded || badSup.Exit != 2 {
		t.Fatalf("set dangling superseded_by: %#v", badSup)
	}
	afterBadSup, _ := os.ReadFile(bl683Path)
	if !bytes.Equal(orig683, afterBadSup) {
		t.Fatal("failed set modified BL-683.md")
	}

	// 2. Incoming stage-4 failure: BL-322 has superseded_by: BL-683, so moving BL-683 to dead status
	// `dropped` must be refused with E_ENTRY_SUPERSEDED naming BL-322.md, leaving BL-683.md unchanged!
	deadTarget := Run(ctx, proj, "mv", []string{"BL-683", "dropped"}, nil)
	if deadTarget.OK || deadTarget.Code != domain.CodeEntrySuperseded || deadTarget.Exit != 2 {
		t.Fatalf("mv BL-683 dropped (incoming stage-4): %#v", deadTarget)
	}
	probsData := deadTarget.Data.(EntryProblemsData)
	if len(probsData.Problems) != 1 || probsData.Problems[0].Path != "docs/ledger/BL-322.md" {
		t.Fatalf("incoming stage-4 problems = %#v, want BL-322.md", probsData.Problems)
	}
	afterDeadTarget, _ := os.ReadFile(bl683Path)
	if !bytes.Equal(orig683, afterDeadTarget) {
		t.Fatal("failed incoming stage-4 mv modified BL-683.md")
	}

	// 3. Valid set changes ONLY the targeted line and nothing else.
	setDone := Run(ctx, proj, "set", []string{"FEE-BL-683", "status=done"}, nil)
	if !setDone.OK || setDone.Exit != 0 {
		t.Fatalf("set BL-683 status=done: %#v", setDone)
	}
	assertNoImpliedPrefixLeak(t, "set FEE-BL-683", setDone)
	got683, _ := os.ReadFile(bl683Path)
	want683 := strings.Replace(string(orig683), "status: queued", "status: done", 1)
	if string(got683) != want683 {
		t.Fatalf("set status=done:\ngot:  %q\nwant: %q", string(got683), want683)
	}

	// 4. --unset removes key; --unset status refused with E_ENTRY_STATUS.
	unsetSev := Run(ctx, proj, "set", []string{"BL-683", "--unset", "sev"}, nil)
	if !unsetSev.OK || unsetSev.Exit != 0 {
		t.Fatalf("set --unset sev: %#v", unsetSev)
	}
	gotUnset, _ := os.ReadFile(bl683Path)
	if string(gotUnset) != "---\nstatus: done\n---\n**Rewrite the report renderer.**\n" {
		t.Fatalf("after --unset sev: %q", string(gotUnset))
	}
	unsetStatus := Run(ctx, proj, "set", []string{"BL-683", "--unset", "status"}, nil)
	if unsetStatus.OK || unsetStatus.Code != domain.CodeEntryStatus || unsetStatus.Exit != 2 {
		t.Fatalf("set --unset status: %#v", unsetStatus)
	}

	// 5. Key/status/list refusals and list append/remove operations.
	badKey := Run(ctx, proj, "set", []string{"VR-208", "sev=P1"}, nil)
	if badKey.OK || badKey.Code != domain.CodeEntryKey || badKey.Exit != 2 {
		t.Fatalf("set VR-208 sev=P1: %#v", badKey)
	}
	badStatus := Run(ctx, proj, "set", []string{"BL-683", "status=retired"}, nil)
	if badStatus.OK || badStatus.Code != domain.CodeEntryStatus || badStatus.Exit != 2 || !strings.Contains(badStatus.Error, "dropped") {
		t.Fatalf("set BL-683 status=retired: %#v", badStatus)
	}
	dupAppend := Run(ctx, proj, "set", []string{"VR-208", "implemented_by+=fastest_ee/libs/engine/rail_check.py"}, nil)
	if dupAppend.OK || dupAppend.Code != domain.CodeEntryValue || dupAppend.Exit != 2 {
		t.Fatalf("set VR-208 dup append: %#v", dupAppend)
	}
	absentRemove := Run(ctx, proj, "set", []string{"VR-208", "implemented_by-=a.py"}, nil)
	if absentRemove.OK || absentRemove.Code != "E_NOT_FOUND" || absentRemove.Exit != 2 {
		t.Fatalf("set VR-208 absent remove: %#v", absentRemove)
	}
	goodAppend := Run(ctx, proj, "set", []string{"UX-112", "implemented_by+=a/new.py"}, nil)
	if !goodAppend.OK {
		t.Fatalf("set UX-112 append new key: %#v", goodAppend)
	}
	goodRemoveLast := Run(ctx, proj, "set", []string{"UX-112", "implemented_by-=a/new.py"}, nil)
	if !goodRemoveLast.OK {
		t.Fatalf("set UX-112 remove last: %#v", goodRemoveLast)
	}
	uxBytes, _ := os.ReadFile(filepath.Join(ledger, "UX-112.md"))
	if strings.Contains(string(uxBytes), "implemented_by:") {
		t.Fatalf("UX-112 still has implemented_by after removing last token: %q", string(uxBytes))
	}

	// 6. Stage 1-2 invalid existing file -> E_ENTRY_INVALID (exit 1), byte-identical!
	brokenPath := filepath.Join(ledger, "BL-5000.md")
	brokenBytes := []byte("---\nstatus: queued\n---\nX.\n\n")
	if err := os.WriteFile(brokenPath, brokenBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	beforeHash := sha256.Sum256(brokenBytes)
	invRes := Run(ctx, proj, "set", []string{"BL-5000", "sev=P1"}, nil)
	if invRes.OK || invRes.Code != CodeEntryInvalid || invRes.Exit != 1 {
		t.Fatalf("set on stage-1 broken file: %#v", invRes)
	}
	afterBroken, _ := os.ReadFile(brokenPath)
	if sha256.Sum256(afterBroken) != beforeHash {
		t.Fatal("E_ENTRY_INVALID modified broken file")
	}
	_ = os.Remove(brokenPath)

	// 7. Pre-existing stage-4 problem does not block an unrelated note edit.
	preBrokenSupPath := filepath.Join(ledger, "BL-5001.md")
	if err := os.WriteFile(preBrokenSupPath, []byte("---\nstatus: superseded\nsuperseded_by: BL-9999\n---\n**Pre-existing.**\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noteOnPreBroken := Run(ctx, proj, "note", []string{"BL-5001", "--body-file", "-"}, strings.NewReader("Still allowed.\n"))
	if !noteOnPreBroken.OK || noteOnPreBroken.Exit != 0 {
		t.Fatalf("note on entry with pre-existing stage-4 problem: %#v", noteOnPreBroken)
	}
	_ = os.Remove(preBrokenSupPath)

	// 8. Symlink in store.dir refused as E_ENTRY_INVALID without modifying target.
	outsideFile := filepath.Join(t.TempDir(), "outside.md")
	outsideOrig := []byte("---\nstatus: queued\n---\n**Outside.**\n")
	if err := os.WriteFile(outsideFile, outsideOrig, 0o644); err != nil {
		t.Fatal(err)
	}
	symPath := filepath.Join(ledger, "BL-5002.md")
	if err := os.Symlink(outsideFile, symPath); err != nil {
		t.Fatal(err)
	}
	symRes := Run(ctx, proj, "set", []string{"BL-5002", "status=done"}, nil)
	if symRes.OK || symRes.Code != CodeEntryInvalid || symRes.Exit != 1 {
		t.Fatalf("set on symlink: %#v", symRes)
	}
	gotOutside, _ := os.ReadFile(outsideFile)
	if !bytes.Equal(gotOutside, outsideOrig) {
		t.Fatal("set followed symlink and modified outside file")
	}
	_ = os.Remove(symPath)

	// 9. note appends blank line + normalized text, strips FEE-, zero leak.
	noteRes := Run(ctx, proj, "note", []string{"FEE-BL-683", "--body-file", "-"}, strings.NewReader("**Measured: 40 ms per page.**\n"))
	if !noteRes.OK || noteRes.Exit != 0 {
		t.Fatalf("note FEE-BL-683: %#v", noteRes)
	}
	assertNoImpliedPrefixLeak(t, "note FEE-BL-683", noteRes)
	gotAfterNote, _ := os.ReadFile(bl683Path)
	if !strings.HasSuffix(string(gotAfterNote), "\n\n**Measured: 40 ms per page.**\n") {
		t.Fatalf("after note: %q", string(gotAfterNote))
	}

	// 10. mv takes class words (including non-schema-1 words like boundary), refuses schema-1-only words like in-review.
	mvBlocked := Run(ctx, proj, "mv", []string{"FEE-BL-683", "blocked"}, nil)
	if !mvBlocked.OK {
		t.Fatalf("mv BL-683 blocked: %#v", mvBlocked)
	}
	assertNoImpliedPrefixLeak(t, "mv FEE-BL-683", mvBlocked)
	mvBoundary := Run(ctx, proj, "mv", []string{"VR-208", "boundary"}, nil)
	if !mvBoundary.OK {
		t.Fatalf("mv VR-208 boundary: %#v", mvBoundary)
	}
	mvInReview := Run(ctx, proj, "mv", []string{"BL-683", "in-review"}, nil)
	if mvInReview.OK || mvInReview.Code != domain.CodeEntryStatus || mvInReview.Exit != 2 {
		t.Fatalf("mv BL-683 in-review: %#v", mvInReview)
	}

	// 11. Malformed set/mv/note args -> E_SELECTOR_INVALID with usage.
	for _, tc := range []struct {
		verb string
		args []string
	}{
		{"set", []string{}},
		{"set", []string{"BL-683"}},
		{"set", []string{"BL-683", "malformed"}},
		{"set", []string{"BL-683", "=val"}},
		{"set", []string{"BL-683", "+=tok"}},
		{"set", []string{"BL-683", "-=tok"}},
		{"set", []string{"BL-683", "--unset"}},
		{"mv", []string{"BL-683"}},
		{"mv", []string{"BL-683", "done", "extra"}},
		{"note", []string{"BL-683"}},
		{"note", []string{"--body-file", "-"}},
	} {
		r := Run(ctx, proj, tc.verb, tc.args, strings.NewReader("note\n"))
		if r.OK || r.Code != "E_SELECTOR_INVALID" || r.Exit != 2 || !strings.Contains(r.Error, "usage: aira "+tc.verb) {
			t.Fatalf("%s %v: %#v", tc.verb, tc.args, r)
		}
	}
}

func TestWriteConflictIDExistsLockTimeoutAndTTYRefusal(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()
	ledger := filepath.Join(proj.Root, "docs", "ledger")

	// 1. E_WRITE_CONFLICT on concurrent hand edit between read and rename.
	bl683Path := filepath.Join(ledger, "BL-683.md")
	handEdited := []byte("---\nstatus: in-progress\nsev: P1\n---\n**Hand edited concurrently.**\n")
	beforeEditDigestRecheck = func(targetPath string) {
		if targetPath == bl683Path {
			_ = os.WriteFile(targetPath, handEdited, 0o644)
		}
	}
	defer func() { beforeEditDigestRecheck = nil }()

	conflictRes := Run(ctx, proj, "set", []string{"BL-683", "status=done"}, nil)
	beforeEditDigestRecheck = nil
	if conflictRes.OK || conflictRes.Code != "E_WRITE_CONFLICT" || conflictRes.Exit != 1 {
		t.Fatalf("concurrent hand edit: %#v", conflictRes)
	}
	gotAfterConflict, _ := os.ReadFile(bl683Path)
	if !bytes.Equal(gotAfterConflict, handEdited) {
		t.Fatalf("E_WRITE_CONFLICT overwrote hand edit: %q", string(gotAfterConflict))
	}
	assertNoTempFiles(t, ledger)

	// 2. E_ID_EXISTS when target appears out-of-band before os.Link.
	existingBody := []byte("---\nstatus: queued\n---\n**Pre-existing out-of-band.**\n")
	beforeCreateLink = func(targetPath string) {
		_ = os.WriteFile(targetPath, existingBody, 0o644)
	}
	defer func() { beforeCreateLink = nil }()

	existsRes := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**New.**\n"))
	beforeCreateLink = nil
	if existsRes.OK || existsRes.Code != CodeIDExists || existsRes.Exit != 1 {
		t.Fatalf("create E_ID_EXISTS: %#v", existsRes)
	}
	gotExisting, _ := os.ReadFile(filepath.Join(ledger, "BL-4658.md"))
	if !bytes.Equal(gotExisting, existingBody) {
		t.Fatalf("E_ID_EXISTS overwrote pre-existing file: %q", string(gotExisting))
	}
	assertNoTempFiles(t, ledger)

	// 3. E_LOCK_TIMEOUT on the single store-wide entry-write.lock for all four write verbs (A1).
	origTimeout := entryLockTimeout
	entryLockTimeout = 80 * time.Millisecond
	defer func() { entryLockTimeout = origTimeout }()

	lockDir := filepath.Join(proj.CommonDir, "aira", "locks")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		t.Fatal(err)
	}

	holdFlock := func(lockName string) func() {
		f, err := os.OpenFile(filepath.Join(lockDir, lockName), os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			_ = f.Close()
			t.Fatalf("hold flock %s: %v", lockName, err)
		}
		return func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		}
	}

	releaseWrite := holdFlock(entryWriteLockName)
	createTimeout := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Blocked.**\n"))
	setTimeout := Run(ctx, proj, "set", []string{"BL-683", "sev=P0"}, nil)
	mvTimeout := Run(ctx, proj, "mv", []string{"BL-683", "done"}, nil)
	noteTimeout := Run(ctx, proj, "note", []string{"BL-683", "--body-file", "-"}, strings.NewReader("Blocked note.\n"))
	releaseWrite()
	for name, r := range map[string]Result{
		"create": createTimeout,
		"set":    setTimeout,
		"mv":     mvTimeout,
		"note":   noteTimeout,
	} {
		if r.OK || r.Code != CodeLockTimeout || r.Exit != 1 {
			t.Fatalf("%s lock timeout: %#v", name, r)
		}
	}
	if _, err := os.Stat(filepath.Join(ledger, "BL-4659.md")); !os.IsNotExist(err) {
		t.Fatal("create wrote file despite lock timeout")
	}
	lockEntries, err := os.ReadDir(lockDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(lockEntries) != 1 || lockEntries[0].Name() != entryWriteLockName {
		t.Fatalf("expected sole lock file %s, got %v", entryWriteLockName, lockEntries)
	}

	// 4. TTY stdin refusal for both create and note (real PTY via /dev/ptmx + /dev/null & pipe sanity checks).
	if devNull, err := os.Open(os.DevNull); err == nil {
		defer devNull.Close()
		if readerIsTerminal(devNull) {
			t.Fatal("/dev/null must not be detected as a terminal")
		}
		nullCreate := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, devNull)
		if nullCreate.OK || nullCreate.Code != domain.CodeEntryFrame || nullCreate.Exit != 2 {
			t.Fatalf("create /dev/null stdin: %#v, want E_ENTRY_FRAME", nullCreate)
		}
	}
	if pr, pw, err := os.Pipe(); err == nil {
		_, _ = pw.WriteString("**Piped body.**\n")
		_ = pw.Close()
		defer pr.Close()
		if readerIsTerminal(pr) {
			t.Fatal("pipe must not be detected as a terminal")
		}
	}
	if ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0); err == nil {
		defer ptmx.Close()
		if !readerIsTerminal(ptmx) {
			t.Fatal("/dev/ptmx was not detected as a terminal")
		}
		ptyCreate := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, ptmx)
		if ptyCreate.OK || ptyCreate.Code != "E_ARGUMENT_INVALID" || ptyCreate.Exit != 2 {
			t.Fatalf("create real PTY stdin: %#v", ptyCreate)
		}
		ptyNote := Run(ctx, proj, "note", []string{"BL-683", "--body-file", "-"}, ptmx)
		if ptyNote.OK || ptyNote.Code != "E_ARGUMENT_INVALID" || ptyNote.Exit != 2 {
			t.Fatalf("note real PTY stdin: %#v", ptyNote)
		}
	}
}

// verifies: AIRA-403
func TestConcurrentWritesAddNoStage4Problem(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	const rounds = 25
	for i := 0; i < rounds; i++ {
		// Race 1: `set BL-4657 status=superseded superseded_by=FEESPEND-40` vs `mv FEESPEND-40 dropped`.
		runGitTest(t, proj.Root, "checkout", "-q", "--", "docs/ledger")
		runGitTest(t, proj.Root, "clean", "-qfd", "docs/ledger")

		var wg sync.WaitGroup
		var r1, r2 Result
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			r1 = Run(ctx, proj, "set", []string{"BL-4657", "status=superseded", "superseded_by=FEESPEND-40"}, nil)
		}()
		go func() {
			defer wg.Done()
			<-start
			r2 = Run(ctx, proj, "mv", []string{"FEESPEND-40", "dropped"}, nil)
		}()
		close(start)
		wg.Wait()

		if r1.OK && r2.OK {
			t.Fatalf("round %d (set vs mv): both succeeded, breaking stage-4 invariant", i)
		}
		if !r1.OK && !r2.OK {
			t.Fatalf("round %d (set vs mv): both failed: r1=%#v r2=%#v", i, r1, r2)
		}
		chk1 := Run(ctx, proj, "check", []string{"--store"}, nil)
		if !chk1.OK || chk1.Exit != 0 || chk1.Code != "PASS" {
			t.Fatalf("round %d (set vs mv): check --store failed: %#v", i, chk1)
		}

		// Race 2: `create BL status=superseded superseded_by=BL-4657` vs `mv BL-4657 dropped`.
		runGitTest(t, proj.Root, "checkout", "-q", "--", "docs/ledger")
		runGitTest(t, proj.Root, "clean", "-qfd", "docs/ledger")

		var c1, m1 Result
		start2 := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start2
			c1 = Run(ctx, proj, "create", []string{"BL", "status=superseded", "superseded_by=BL-4657", "--body-file", "-"}, strings.NewReader("**X.**\n"))
		}()
		go func() {
			defer wg.Done()
			<-start2
			m1 = Run(ctx, proj, "mv", []string{"BL-4657", "dropped"}, nil)
		}()
		close(start2)
		wg.Wait()

		if c1.OK && m1.OK {
			t.Fatalf("round %d (create vs mv): both succeeded, breaking stage-4 invariant", i)
		}
		if !c1.OK && !m1.OK {
			t.Fatalf("round %d (create vs mv): both failed: c1=%#v m1=%#v", i, c1, m1)
		}
		chk2 := Run(ctx, proj, "check", []string{"--store"}, nil)
		if !chk2.OK || chk2.Exit != 0 || chk2.Code != "PASS" {
			t.Fatalf("round %d (create vs mv): check --store failed: %#v", i, chk2)
		}
	}

	// Verify entry-write.lock is the sole lock file created.
	runGitTest(t, proj.Root, "checkout", "-q", "--", "docs/ledger")
	runGitTest(t, proj.Root, "clean", "-qfd", "docs/ledger")
	_ = Run(ctx, proj, "set", []string{"BL-99999", "status=done"}, nil)
	lockDir := filepath.Join(proj.CommonDir, "aira", "locks")
	entries, err := os.ReadDir(lockDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", lockDir, err)
	}
	if len(entries) != 1 || entries[0].Name() != entryWriteLockName {
		names := make([]string, len(entries))
		for i, de := range entries {
			names[i] = de.Name()
		}
		t.Fatalf("lock files = %v, want [%s]", names, entryWriteLockName)
	}
}

// verifies: AIRA-403
func TestSetRepeatedKeysAndUnsetAbsentKey(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()
	bl683Path := filepath.Join(proj.Root, "docs", "ledger", "BL-683.md")
	orig, err := os.ReadFile(bl683Path)
	if err != nil {
		t.Fatal(err)
	}

	// Repeated key=val -> E_ENTRY_KEY (exit 2), file untouched.
	rep := Run(ctx, proj, "set", []string{"BL-683", "sev=P2", "sev=P3"}, nil)
	if rep.OK || rep.Code != domain.CodeEntryKey || rep.Exit != 2 {
		t.Fatalf("set repeated sev: %#v", rep)
	}
	got, _ := os.ReadFile(bl683Path)
	if !bytes.Equal(orig, got) {
		t.Fatal("refused repeated set modified file")
	}

	// Repeated --unset and mixed set+--unset -> E_ENTRY_KEY (exit 2).
	repUnset := Run(ctx, proj, "set", []string{"BL-683", "--unset", "sev", "--unset", "sev"}, nil)
	if repUnset.OK || repUnset.Code != domain.CodeEntryKey || repUnset.Exit != 2 {
		t.Fatalf("set repeated --unset: %#v", repUnset)
	}
	mixed := Run(ctx, proj, "set", []string{"BL-683", "sev=P2", "--unset", "sev"}, nil)
	if mixed.OK || mixed.Code != domain.CodeEntryKey || mixed.Exit != 2 {
		t.Fatalf("set mixed sev and --unset sev: %#v", mixed)
	}

	// Unset present key succeeds; second unset of now-absent key -> E_NOT_FOUND (exit 2).
	firstUnset := Run(ctx, proj, "set", []string{"BL-683", "--unset", "sev"}, nil)
	if !firstUnset.OK || firstUnset.Exit != 0 {
		t.Fatalf("first --unset sev: %#v", firstUnset)
	}
	absentUnset := Run(ctx, proj, "set", []string{"BL-683", "--unset", "sev"}, nil)
	if absentUnset.OK || absentUnset.Code != "E_NOT_FOUND" || absentUnset.Exit != 2 {
		t.Fatalf("second --unset sev (absent): %#v, want E_NOT_FOUND exit 2", absentUnset)
	}

	// Unset of an undeclared key stays E_ENTRY_KEY (not E_NOT_FOUND).
	badUnset := Run(ctx, proj, "set", []string{"BL-683", "--unset", "unknown_key"}, nil)
	if badUnset.OK || badUnset.Code != domain.CodeEntryKey || badUnset.Exit != 2 {
		t.Fatalf("--unset unknown_key: %#v, want E_ENTRY_KEY exit 2", badUnset)
	}

	// Multiple list appends on the same key remain allowed.
	multiAppend := Run(ctx, proj, "set", []string{"UX-112", "implemented_by+=a.py", "implemented_by+=b.py"}, nil)
	if !multiAppend.OK || multiAppend.Exit != 0 {
		t.Fatalf("multiple list appends: %#v", multiAppend)
	}
}

// verifies: AIRA-403
func TestEnsureStoreDirRefusesSymlinkComponents(t *testing.T) {
	ctx := context.Background()

	// Case 1: final component docs/ledger is a symlink to docs/ledger-real.
	proj1 := conformanceProject(t)
	ledger1 := filepath.Join(proj1.Root, "docs", "ledger")
	real1 := filepath.Join(proj1.Root, "docs", "ledger-real")
	if err := os.Rename(ledger1, real1); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("ledger-real", ledger1); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		verb string
		args []string
	}{
		{"check", []string{"--store"}},
		{"show", []string{"BL-683"}},
		{"list", []string{"--all"}},
		{"refs", []string{"BL-683"}},
		{"create", []string{"BL", "--body-file", "-"}},
		{"set", []string{"BL-683", "sev=P2"}},
		{"mv", []string{"BL-683", "done"}},
		{"note", []string{"BL-683", "--body-file", "-"}},
	} {
		r := Run(ctx, proj1, tc.verb, tc.args, strings.NewReader("**X.**\n"))
		if r.OK || r.Code != CodeStoreMissing || r.Exit != 1 {
			t.Fatalf("symlink leaf %s: %#v, want E_STORE_MISSING exit 1", tc.verb, r)
		}
		if !strings.Contains(r.Error, "docs/ledger") {
			t.Fatalf("symlink leaf %s error %q should name docs/ledger", tc.verb, r.Error)
		}
	}
	if _, err := os.Stat(filepath.Join(real1, "BL-4658.md")); !os.IsNotExist(err) {
		t.Fatal("create wrote through symlinked store.dir into ledger-real")
	}

	// Case 2: intermediate component docs is a symlink to docs-real.
	proj2 := conformanceProject(t)
	docs2 := filepath.Join(proj2.Root, "docs")
	docsReal2 := filepath.Join(proj2.Root, "docs-real")
	if err := os.Rename(docs2, docsReal2); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("docs-real", docs2); err != nil {
		t.Fatal(err)
	}
	r2 := Run(ctx, proj2, "check", []string{"--store"}, nil)
	if r2.OK || r2.Code != CodeStoreMissing || r2.Exit != 1 || !strings.Contains(r2.Error, `"docs"`) {
		t.Fatalf("symlink parent check: %#v, want E_STORE_MISSING naming docs", r2)
	}
	cr2 := Run(ctx, proj2, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**X.**\n"))
	if cr2.OK || cr2.Code != CodeStoreMissing || cr2.Exit != 1 || !strings.Contains(cr2.Error, `"docs"`) {
		t.Fatalf("symlink parent create: %#v, want E_STORE_MISSING naming docs", cr2)
	}
	if _, err := os.Stat(filepath.Join(docsReal2, "ledger", "BL-4658.md")); !os.IsNotExist(err) {
		t.Fatal("create wrote through symlinked parent component")
	}
}

// verifies: AIRA-403
func TestGitTimeoutAndNoLazyFetchShim(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("lookpath git: %v", err)
	}

	t.Run("O6_assert_GIT_NO_LAZY_FETCH_on_every_git_call", func(t *testing.T) {
		proj := conformanceProject(t)
		ctx := context.Background()

		shimDir := t.TempDir()
		logPath := filepath.Join(t.TempDir(), "git-calls.log")
		script := fmt.Sprintf(`#!/bin/sh
printf 'GIT_NO_LAZY_FETCH=%%s ARGS=%%s\n' "${GIT_NO_LAZY_FETCH:-<unset>}" "$*" >> %q
if [ "${GIT_NO_LAZY_FETCH:-}" != "1" ]; then
  echo "missing GIT_NO_LAZY_FETCH=1" >&2
  exit 99
fi
exec %q "$@"
`, logPath, realGit)
		shimPath := filepath.Join(shimDir, "git")
		if err := os.WriteFile(shimPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		refsRes := Run(ctx, proj, "refs", []string{"BL-683"}, nil)
		if !refsRes.OK || refsRes.Exit != 0 {
			t.Fatalf("refs under git shim: %#v", refsRes)
		}
		createRes := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Shim.**\n"))
		if !createRes.OK || createRes.Exit != 0 {
			t.Fatalf("create under git shim: %#v", createRes)
		}

		logBytes, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("read shim log: %v", err)
		}
		lines := splitNonEmptyLines(string(logBytes))
		if len(lines) < 5 {
			t.Fatalf("expected at least 5 git calls (grep, log, rev-parse, worktree, history log), got %d:\n%s", len(lines), string(logBytes))
		}
		wantSubcmds := []string{"grep", "log", "rev-parse", "worktree", "--full-history"}
		for _, want := range wantSubcmds {
			if !strings.Contains(string(logBytes), want) {
				t.Errorf("shim log missing expected git invocation %q:\n%s", want, string(logBytes))
			}
		}
		for _, line := range lines {
			if !strings.HasPrefix(line, "GIT_NO_LAZY_FETCH=1 ") {
				t.Errorf("git call missing GIT_NO_LAZY_FETCH=1: %s", line)
			}
		}
	})

	t.Run("O5_hanging_git_refused_within_timeout", func(t *testing.T) {
		proj := conformanceProject(t)
		ctx := context.Background()

		origTimeout := gitCallTimeout
		gitCallTimeout = 150 * time.Millisecond
		defer func() { gitCallTimeout = origTimeout }()

		shimDir := t.TempDir()
		script := "#!/bin/sh\nsleep 30\n"
		if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		start := time.Now()
		refsRes := Run(ctx, proj, "refs", []string{"BL-683"}, nil)
		elapsedRefs := time.Since(start)
		if refsRes.OK || refsRes.Code != "E_GIT_SCAN" || refsRes.Exit != 4 {
			t.Fatalf("refs on hung git: %#v, want E_GIT_SCAN exit 4", refsRes)
		}
		if elapsedRefs > 3*time.Second {
			t.Fatalf("refs hung for %s, expected fast timeout near 150ms", elapsedRefs)
		}

		start2 := time.Now()
		createRes := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Hung.**\n"))
		elapsedCreate := time.Since(start2)
		if createRes.OK || createRes.Code != CodeAllocationUnsafe || createRes.Exit != 1 {
			t.Fatalf("create on hung git: %#v, want E_ALLOCATION_UNSAFE exit 1", createRes)
		}
		if elapsedCreate > 3*time.Second {
			t.Fatalf("create hung for %s, expected fast timeout near 150ms", elapsedCreate)
		}

		// Verify entry-write.lock was released after timeout so another write can acquire it immediately.
		lockPath := filepath.Join(proj.CommonDir, "aira", "locks", entryWriteLockName)
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatalf("entry-write.lock still held after hung git timeout: %v", err)
		}
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	})
}

// verifies: AIRA-403
func TestStage4DiffIgnoresEarlierStageCodes(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()
	ledger := filepath.Join(proj.Root, "docs", "ledger")

	bl6000Path := filepath.Join(ledger, "BL-6000.md")
	bl6001Path := filepath.Join(ledger, "BL-6001.md")
	bl6000Orig := []byte("---\nstatus: superseded\nsev: P3\n---\n**A.**\n")
	bl6001Orig := []byte("---\nstatus: dropped\nsev: P3\n---\n**B.**\n")
	if err := os.WriteFile(bl6000Path, bl6000Orig, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bl6001Path, bl6001Orig, 0o644); err != nil {
		t.Fatal(err)
	}

	// BL-6000 had a stage-3 E_ENTRY_SUPERSEDED (missing superseded_by).
	// Setting superseded_by=BL-6001 fixes stage 3 but introduces a stage-4
	// E_ENTRY_SUPERSEDED (target BL-6001 is dropped) and MUST be refused.
	res := Run(ctx, proj, "set", []string{"BL-6000", "superseded_by=BL-6001"}, nil)
	if res.OK || res.Exit != 2 || res.Code != domain.CodeEntrySuperseded {
		t.Fatalf("set BL-6000 superseded_by=BL-6001 = %#v, want exit 2 %s", res, domain.CodeEntrySuperseded)
	}
	got, err := os.ReadFile(bl6000Path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, bl6000Orig) {
		t.Fatalf("BL-6000.md modified on refused set:\n%s", string(got))
	}

	// False-fail check: if BL-6000 already had the stage-4 E_ENTRY_SUPERSEDED
	// problem before the edit, an unrelated edit (sev=P2) is allowed.
	bl6000PreStage4 := []byte("---\nstatus: superseded\nsev: P3\nsuperseded_by: BL-6001\n---\n**A.**\n")
	if err := os.WriteFile(bl6000Path, bl6000PreStage4, 0o644); err != nil {
		t.Fatal(err)
	}
	okRes := Run(ctx, proj, "set", []string{"BL-6000", "sev=P2"}, nil)
	if !okRes.OK || okRes.Exit != 0 {
		t.Fatalf("set BL-6000 sev=P2 with pre-existing stage-4 problem = %#v, want OK", okRes)
	}
}

// verifies: AIRA-403
func TestWriteVerbsSweepStaleTempFiles(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()
	ledger := filepath.Join(proj.Root, "docs", "ledger")

	keepPath := filepath.Join(ledger, ".keep")
	if err := os.WriteFile(keepPath, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	stale1 := filepath.Join(ledger, ".aira-entry-1.tmp")
	if err := os.WriteFile(stale1, []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Reads take no lock and remove nothing.
	for _, tc := range []struct {
		verb string
		args []string
	}{
		{"check", []string{"--store"}},
		{"show", []string{"BL-683"}},
		{"list", []string{"--all"}},
		{"refs", []string{"BL-683"}},
	} {
		r := Run(ctx, proj, tc.verb, tc.args, nil)
		if !r.OK || r.Exit != 0 {
			t.Fatalf("%s: %#v", tc.verb, r)
		}
		if _, err := os.Stat(stale1); err != nil {
			t.Fatalf("%s unexpectedly removed %s: %v", tc.verb, stale1, err)
		}
		if _, err := os.Stat(keepPath); err != nil {
			t.Fatalf("%s unexpectedly removed %s: %v", tc.verb, keepPath, err)
		}
	}

	// Every write verb (set, mv, note, create) removes stale .aira-entry-*.tmp
	// under entry-write.lock while preserving .keep.
	writeSteps := []struct {
		stale string
		verb  string
		args  []string
		stdin string
	}{
		{".aira-entry-1.tmp", "set", []string{"BL-683", "sev=P2"}, ""},
		{".aira-entry-2.tmp", "mv", []string{"BL-683", "in-progress"}, ""},
		{".aira-entry-3.tmp", "note", []string{"BL-683", "--body-file", "-"}, "Follow-up."},
		{".aira-entry-4.tmp", "create", []string{"BL", "--body-file", "-"}, "**New.**"},
	}
	for _, step := range writeSteps {
		stalePath := filepath.Join(ledger, step.stale)
		if err := os.WriteFile(stalePath, []byte("junk"), 0o644); err != nil {
			t.Fatal(err)
		}
		var rdr *strings.Reader
		if step.stdin != "" {
			rdr = strings.NewReader(step.stdin)
		}
		res := Run(ctx, proj, step.verb, step.args, rdr)
		if !res.OK || res.Exit != 0 {
			t.Fatalf("%s failed: %#v", step.verb, res)
		}
		if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
			t.Fatalf("%s did not sweep %s (stat err=%v)", step.verb, step.stale, err)
		}
		if _, err := os.Stat(keepPath); err != nil {
			t.Fatalf("%s unexpectedly removed .keep: %v", step.verb, err)
		}
	}
}

// verifies: AIRA-403
func TestWriteLockWorksWhenLockFileReadOnly(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	// Create entry-write.lock with an initial write.
	if res := Run(ctx, proj, "set", []string{"BL-683", "sev=P2"}, nil); !res.OK || res.Exit != 0 {
		t.Fatalf("initial set: %#v", res)
	}
	lockPath := filepath.Join(proj.CommonDir, "aira", "locks", entryWriteLockName)
	if err := os.Chmod(lockPath, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockPath, 0o644) })

	if res := Run(ctx, proj, "set", []string{"BL-683", "sev=P3"}, nil); !res.OK || res.Exit != 0 {
		t.Fatalf("set with mode-0444 lock file: %#v", res)
	}
	if res := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**RO lock.**\n")); !res.OK || res.Exit != 0 {
		t.Fatalf("create with mode-0444 lock file: %#v", res)
	}
}

// verifies: AIRA-403
func TestWriteLockRetriesWhenLockFileUnlinkedOrRenamed(t *testing.T) {
	ctx := context.Background()

	t.Run("renamed-while-held-preserves-mutual-exclusion", func(t *testing.T) {
		commonDir := t.TempDir()
		lockDir := filepath.Join(commonDir, "aira", "locks")
		if err := os.MkdirAll(lockDir, 0o755); err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(lockDir, entryWriteLockName)

		// Holder 1 locks inode A.
		f1, err := os.OpenFile(lockPath, os.O_RDONLY|os.O_CREATE, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer f1.Close()
		if err := syscall.Flock(int(f1.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatalf("holder 1 flock: %v", err)
		}

		// Waiter opens inode A and blocks waiting for LOCK_EX.
		acquired := make(chan func(), 1)
		errCh := make(chan *Result, 1)
		go func() {
			rel, lockErr := acquireEntryLock(ctx, commonDir)
			if lockErr != nil {
				errCh <- lockErr
				return
			}
			acquired <- rel
		}()

		time.Sleep(25 * time.Millisecond)

		// Rename inode A away, then Holder 2 creates and locks inode B at lockPath.
		if err := os.Rename(lockPath, lockPath+".stale"); err != nil {
			t.Fatal(err)
		}
		f2, err := os.OpenFile(lockPath, os.O_RDONLY|os.O_CREATE, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer f2.Close()
		if err := syscall.Flock(int(f2.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatalf("holder 2 flock: %v", err)
		}

		// Release inode A; waiter must notice inode mismatch and wait for Holder 2 on inode B.
		_ = syscall.Flock(int(f1.Fd()), syscall.LOCK_UN)

		select {
		case rel := <-acquired:
			rel()
			t.Fatal("waiter acquired stale renamed inode while Holder 2 held new lockPath")
		case lockErr := <-errCh:
			t.Fatalf("waiter failed unexpectedly: %#v", lockErr)
		case <-time.After(50 * time.Millisecond):
		}

		// Now release Holder 2; waiter must acquire inode B promptly.
		_ = syscall.Flock(int(f2.Fd()), syscall.LOCK_UN)

		select {
		case rel := <-acquired:
			rel()
		case lockErr := <-errCh:
			t.Fatalf("waiter failed after Holder 2 released: %#v", lockErr)
		case <-time.After(2 * time.Second):
			t.Fatal("waiter did not acquire new lockPath after Holder 2 released")
		}
	})

	t.Run("unlinked-after-flock-retries-and-recreates", func(t *testing.T) {
		commonDir := t.TempDir()
		unlinkedOnce := false
		origHook := beforeLockVerify
		beforeLockVerify = func(p string) {
			if !unlinkedOnce {
				unlinkedOnce = true
				_ = os.Remove(p)
			}
		}
		defer func() { beforeLockVerify = origHook }()

		rel, lockErr := acquireEntryLock(ctx, commonDir)
		if lockErr != nil {
			t.Fatalf("acquireEntryLock after unlink: %#v", lockErr)
		}
		defer rel()
		if !unlinkedOnce {
			t.Fatal("beforeLockVerify hook was not called")
		}
		lockPath := filepath.Join(commonDir, "aira", "locks", entryWriteLockName)
		if _, err := os.Stat(lockPath); err != nil {
			t.Fatalf("recreated lock file missing: %v", err)
		}
	})
}

// verifies: AIRA-403
func TestRedactImpliedPrefixNamesKey(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	// N8: status=FEE-x on set and mv must name "status" and contain no "FEE-".
	for _, tc := range []struct {
		name string
		verb string
		args []string
	}{
		{"set status", "set", []string{"BL-683", "status=FEE-x"}},
		{"mv status", "mv", []string{"BL-683", "FEE-x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := Run(ctx, proj, tc.verb, tc.args, nil)
			if res.OK || res.Code != domain.CodeEntryStatus || res.Exit != 2 {
				t.Fatalf("%s: %#v, want exit 2 %s", tc.name, res, domain.CodeEntryStatus)
			}
			assertNoImpliedPrefixLeak(t, tc.name, res)
			if !strings.Contains(res.Error, "status") {
				t.Fatalf("%s error %q does not name key \"status\"", tc.name, res.Error)
			}
		})
	}

	// File on disk with status: FEE-x under check --store also names "status" and contains no "FEE-".
	badPath := filepath.Join(proj.Root, "docs", "ledger", "BL-9099.md")
	if err := os.WriteFile(badPath, []byte("---\nstatus: FEE-x\n---\n**Bad status.**\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	chk := Run(ctx, proj, "check", []string{"--store"}, nil)
	if !chk.OK || chk.Code != "FAIL" || chk.Exit != 1 {
		t.Fatalf("check --store on status: FEE-x: %#v", chk)
	}
	assertNoImpliedPrefixLeak(t, "check status FEE-x", chk)
	probs := chk.Data.(CheckData).Problems
	if len(probs) != 1 || probs[0].Code != domain.CodeEntryStatus || !strings.Contains(probs[0].Message, "status") {
		t.Fatalf("check problems = %#v, want E_ENTRY_STATUS naming status", probs)
	}
}
