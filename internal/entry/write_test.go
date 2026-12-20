package entry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// verifies: AIRA-403
func TestCreateHighWaterFile(t *testing.T) {
	ctx := context.Background()

	t.Run("absent_file_and_reads_never_create_or_open", func(t *testing.T) {
		proj := conformanceProject(t)
		hwPath := filepath.Join(proj.CommonDir, "aira", "high-water", "BL")
		if _, err := os.Lstat(hwPath); !os.IsNotExist(err) {
			t.Fatalf("expected absent high-water file, got err=%v", err)
		}

		// Read verbs never create the high-water file or directory.
		for _, tc := range []struct {
			verb string
			args []string
		}{
			{"show", []string{"BL-683"}},
			{"list", []string{"--all"}},
			{"check", []string{"--store"}},
			{"refs", []string{"BL-683"}},
		} {
			r := Run(ctx, proj, tc.verb, tc.args, nil)
			if !r.OK || r.Exit != 0 {
				t.Fatalf("%s: %#v", tc.verb, r)
			}
			if _, err := os.Lstat(filepath.Join(proj.CommonDir, "aira", "high-water")); !os.IsNotExist(err) {
				t.Fatalf("%s created high-water dir: err=%v", tc.verb, err)
			}
		}

		// First create allocates max(worktrees, floors)+1 and writes N\n.
		r := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**First.**\n"))
		if !r.OK || r.Exit != 0 || r.Data.(EntryWriteData).ID != "BL-4658" {
			t.Fatalf("first create: %#v", r)
		}
		gotHW, err := os.ReadFile(hwPath)
		if err != nil {
			t.Fatalf("read high-water file: %v", err)
		}
		if string(gotHW) != "4658\n" {
			t.Fatalf("high-water bytes = %q, want %q", string(gotHW), "4658\n")
		}
	})

	t.Run("S1_removed_linked_worktree", func(t *testing.T) {
		proj := conformanceProject(t)
		wt1 := filepath.Join(t.TempDir(), "wt1")
		runGitTest(t, proj.Root, "worktree", "add", "-q", "--detach", wt1)
		wt1Proj := proj
		wt1Proj.Root = wt1

		r1 := Run(ctx, wt1Proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**S1.**\n"))
		if !r1.OK || r1.Data.(EntryWriteData).ID != "BL-4658" {
			t.Fatalf("S1 create in wt1: %#v", r1)
		}
		runGitTest(t, proj.Root, "worktree", "remove", "--force", wt1)

		r2 := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**After S1.**\n"))
		if !r2.OK || r2.Data.(EntryWriteData).ID != "BL-4659" {
			t.Fatalf("create after S1 worktree removal: %#v, want BL-4659", r2)
		}
	})

	t.Run("S2_deleted_branch", func(t *testing.T) {
		proj := conformanceProject(t)
		runGitTest(t, proj.Root, "checkout", "-q", "-b", "feat")
		r1 := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**S2.**\n"))
		if !r1.OK || r1.Data.(EntryWriteData).ID != "BL-4658" {
			t.Fatalf("S2 create on feat: %#v", r1)
		}
		runGitTest(t, proj.Root, "add", "-A")
		runGitTest(t, proj.Root, "commit", "-q", "-m", "feat")
		runGitTest(t, proj.Root, "checkout", "-q", "master")
		runGitTest(t, proj.Root, "branch", "-q", "-D", "feat")
		if _, err := os.Stat(filepath.Join(proj.Root, "docs", "ledger", "BL-4658.md")); !os.IsNotExist(err) {
			t.Fatal("BL-4658.md should not exist on master after deleting feat")
		}

		r2 := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**After S2.**\n"))
		if !r2.OK || r2.Data.(EntryWriteData).ID != "BL-4659" {
			t.Fatalf("create after S2 branch delete: %#v, want BL-4659", r2)
		}
	})

	t.Run("S3_reset_hard_dropping_commit", func(t *testing.T) {
		proj := conformanceProject(t)
		r1 := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**S3.**\n"))
		if !r1.OK || r1.Data.(EntryWriteData).ID != "BL-4658" {
			t.Fatalf("S3 create: %#v", r1)
		}
		runGitTest(t, proj.Root, "add", "-A")
		runGitTest(t, proj.Root, "commit", "-q", "-m", "s3")
		runGitTest(t, proj.Root, "reset", "-q", "--hard", "HEAD~1")
		if _, err := os.Stat(filepath.Join(proj.Root, "docs", "ledger", "BL-4658.md")); !os.IsNotExist(err) {
			t.Fatal("BL-4658.md should not exist after reset --hard HEAD~1")
		}

		r2 := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**After S3.**\n"))
		if !r2.OK || r2.Data.(EntryWriteData).ID != "BL-4659" {
			t.Fatalf("create after S3 reset --hard: %#v, want BL-4659", r2)
		}
	})

	t.Run("malformed_high_water_forms_and_recovery", func(t *testing.T) {
		proj := conformanceProject(t)
		hwDir := filepath.Join(proj.CommonDir, "aira", "high-water")
		hwPath := filepath.Join(hwDir, "BL")
		if err := os.MkdirAll(hwDir, 0o755); err != nil {
			t.Fatal(err)
		}

		assertRefusedAndReadsOK := func(t *testing.T, label string) {
			t.Helper()
			cr := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Bad HW.**\n"))
			if cr.OK || cr.Code != CodeAllocationUnsafe || cr.Exit != 1 {
				t.Fatalf("%s: create = %#v, want E_ALLOCATION_UNSAFE exit 1", label, cr)
			}
			if !strings.Contains(cr.Error, "aira/high-water/BL") {
				t.Fatalf("%s: error %q must name aira/high-water/BL", label, cr.Error)
			}
			if !strings.Contains(strings.ToLower(cr.Error), "delete") {
				t.Fatalf("%s: error %q must state deleting it is the recovery", label, cr.Error)
			}
			if _, err := os.Stat(filepath.Join(proj.Root, "docs", "ledger", "BL-4658.md")); !os.IsNotExist(err) {
				t.Fatalf("%s: refused create wrote BL-4658.md", label)
			}
			// Reads never open the high-water file.
			for _, tc := range []struct {
				verb string
				args []string
			}{
				{"show", []string{"BL-683"}},
				{"list", []string{"--all"}},
				{"check", []string{"--store"}},
				{"refs", []string{"BL-683"}},
			} {
				rr := Run(ctx, proj, tc.verb, tc.args, nil)
				if !rr.OK || rr.Exit != 0 {
					t.Fatalf("%s: read %s failed: %#v", label, tc.verb, rr)
				}
			}
		}

		badBytes := []struct {
			name string
			raw  string
		}{
			{"empty", ""},
			{"non_decimal", "x\n"},
			{"leading_zero", "04664\n"},
			{"missing_lf", "4664"},
			{"leading_space", " 4664\n"},
			{"multi_line", "4664\n4665\n"},
			{"zero", "0\n"},
			{"negative", "-1\n"},
			{"int64_overflow", "9223372036854775808\n"},
		}
		for _, tc := range badBytes {
			t.Run(tc.name, func(t *testing.T) {
				if err := os.WriteFile(hwPath, []byte(tc.raw), 0o644); err != nil {
					t.Fatal(err)
				}
				assertRefusedAndReadsOK(t, tc.name)
			})
		}

		t.Run("directory", func(t *testing.T) {
			_ = os.RemoveAll(hwPath)
			if err := os.Mkdir(hwPath, 0o755); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(hwPath) })
			assertRefusedAndReadsOK(t, "directory")
		})

		t.Run("symlink", func(t *testing.T) {
			_ = os.RemoveAll(hwPath)
			target := filepath.Join(t.TempDir(), "target")
			if err := os.WriteFile(target, []byte("4664\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, hwPath); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(hwPath) })
			assertRefusedAndReadsOK(t, "symlink")
		})

		t.Run("unreadable_file", func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("chmod 000 does not block root")
			}
			_ = os.RemoveAll(hwPath)
			if err := os.WriteFile(hwPath, []byte("4664\n"), 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = os.Chmod(hwPath, 0o644)
				_ = os.RemoveAll(hwPath)
			})
			assertRefusedAndReadsOK(t, "unreadable")
		})

		t.Run("max_int64_next_overflow", func(t *testing.T) {
			_ = os.RemoveAll(hwPath)
			if err := os.WriteFile(hwPath, []byte("9223372036854775807\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(hwPath) })
			cr := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**MaxInt64.**\n"))
			if cr.OK || cr.Code != CodeAllocationUnsafe || cr.Exit != 1 {
				t.Fatalf("max int64 create = %#v, want E_ALLOCATION_UNSAFE exit 1", cr)
			}
		})

		// Deleting the file is the recovery: H falls to max(worktrees, floors).
		_ = os.RemoveAll(hwPath)
		rec := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Recovered.**\n"))
		if !rec.OK || rec.Exit != 0 || rec.Data.(EntryWriteData).ID != "BL-4658" {
			t.Fatalf("recovered create = %#v, want BL-4658", rec)
		}
	})

	t.Run("fifo_refused_without_blocking", func(t *testing.T) {
		proj := conformanceProject(t)
		hwDir := filepath.Join(proj.CommonDir, "aira", "high-water")
		hwPath := filepath.Join(hwDir, "BL")
		if err := os.MkdirAll(hwDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(hwPath, 0o644); err != nil {
			t.Fatal(err)
		}
		done := make(chan Result, 1)
		go func() {
			done <- Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**FIFO.**\n"))
		}()
		select {
		case r := <-done:
			if r.OK || r.Code != CodeAllocationUnsafe || r.Exit != 1 || !strings.Contains(r.Error, "aira/high-water/BL") {
				t.Fatalf("create with a FIFO high-water file: %#v, want E_ALLOCATION_UNSAFE naming aira/high-water/BL", r)
			}
		case <-time.After(5 * time.Second):
			if w, err := os.OpenFile(hwPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				_ = w.Close()
			}
			<-done
			t.Fatal("create blocked opening a FIFO high-water file")
		}
	})

	t.Run("high_water_dir_is_a_file_names_it", func(t *testing.T) {
		proj := conformanceProject(t)
		if err := os.MkdirAll(filepath.Join(proj.CommonDir, "aira"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proj.CommonDir, "aira", "high-water"), []byte("4664\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		r := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**HW file.**\n"))
		if r.OK || r.Code != CodeAllocationUnsafe || r.Exit != 1 || !strings.Contains(r.Error, "delete aira/high-water to recover") {
			t.Fatalf("create with aira/high-water a file: %#v, want E_ALLOCATION_UNSAFE naming aira/high-water", r)
		}
	})

	t.Run("stage4_refusal_leaves_high_water_unchanged", func(t *testing.T) {
		proj := conformanceProject(t)
		hwDir := filepath.Join(proj.CommonDir, "aira", "high-water")
		hwPath := filepath.Join(hwDir, "BL")
		if err := os.MkdirAll(hwDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(hwPath, []byte("5000\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		r := Run(ctx, proj, "create", []string{"BL", "status=superseded", "superseded_by=BL-9999", "--body-file", "-"}, strings.NewReader("**Dangling.**\n"))
		if r.OK || r.Code != domain.CodeEntrySuperseded {
			t.Fatalf("create with dangling superseded_by: %#v, want %s", r, domain.CodeEntrySuperseded)
		}
		got, err := os.ReadFile(hwPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "5000\n" {
			t.Fatalf("high-water after stage-4 refusal = %q, want %q", got, "5000\n")
		}
	})

	t.Run("beforeCreateLink_panic_leaves_gap", func(t *testing.T) {
		proj := conformanceProject(t)
		hwPath := filepath.Join(proj.CommonDir, "aira", "high-water", "BL")

		beforeCreateLink = func(string) {
			panic("simulated crash after high-water write before link")
		}
		defer func() { beforeCreateLink = nil }()

		panicked := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicked = true
				}
			}()
			_ = Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Crash.**\n"))
		}()
		beforeCreateLink = nil
		if !panicked {
			t.Fatal("expected beforeCreateLink panic")
		}

		// High-water file holds 4658\n, no entry file exists, next create gives 4659.
		gotHW, err := os.ReadFile(hwPath)
		if err != nil {
			t.Fatalf("read high-water after panic: %v", err)
		}
		if string(gotHW) != "4658\n" {
			t.Fatalf("high-water after panic = %q, want %q", string(gotHW), "4658\n")
		}
		if _, err := os.Stat(filepath.Join(proj.Root, "docs", "ledger", "BL-4658.md")); !os.IsNotExist(err) {
			t.Fatal("BL-4658.md should not exist after panic before link")
		}
		assertNoTempFiles(t, filepath.Join(proj.Root, "docs", "ledger"))

		nextRes := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**After gap.**\n"))
		if !nextRes.OK || nextRes.Exit != 0 || nextRes.Data.(EntryWriteData).ID != "BL-4659" {
			t.Fatalf("create after panic gap = %#v, want BL-4659", nextRes)
		}
	})
}

// verifies: AIRA-401, AIRA-403
func TestCreateAllocationSafetyWorktreesFloorsAndHooks(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	// 1. Initial create in main worktree allocates BL-4658.
	r1 := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Main wt.**\n"))
	if !r1.OK || r1.Data.(EntryWriteData).ID != "BL-4658" {
		t.Fatalf("r1: %#v", r1)
	}

	// 2. Linked worktree sees uncommitted BL-4658 in main worktree (even without high-water file).
	_ = os.Remove(filepath.Join(proj.CommonDir, "aira", "high-water", "BL"))
	wtBase := t.TempDir()
	wt2 := filepath.Join(wtBase, "wt2")
	runGitTest(t, proj.Root, "worktree", "add", "-q", wt2)
	wt2Proj := proj
	wt2Proj.Root = wt2
	r2 := Run(ctx, wt2Proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**From wt2.**\n"))
	if !r2.OK || r2.Data.(EntryWriteData).ID != "BL-4659" {
		t.Fatalf("r2 from wt2: %#v", r2)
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

	// 4. Fresh shallow clone and normal clone both succeed with max(files, floors) + 1 (A3-1).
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
	if !rShallow.OK || rShallow.Exit != 0 || rShallow.Data.(EntryWriteData).ID != "BL-4658" {
		t.Fatalf("shallow create: %#v, want BL-4658", rShallow)
	}

	// 5. Floor lifts high-water mark.
	floorProj := proj
	floorProj.Store.Floors = map[string]int{"BL": 9000}
	rFloor := Run(ctx, floorProj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**After floor.**\n"))
	if !rFloor.OK || rFloor.Data.(EntryWriteData).ID != "BL-9001" {
		t.Fatalf("rFloor: %#v", rFloor)
	}
}

// verifies: AIRA-403
func TestCreateInGitHookListsItsOwnWorktrees(t *testing.T) {
	proj := conformanceProject(t)
	ctx := context.Background()

	// Poison GIT_DIR/GIT_INDEX_FILE/GIT_WORK_TREE to point at another repo with BL-9001.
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
	if !rHook.OK || rHook.Data.(EntryWriteData).ID != "BL-4658" {
		t.Fatalf("hook create got %#v, want BL-4658 (not poisoned 9002)", rHook)
	}
	if _, err := os.Stat(filepath.Join(proj.Root, "docs", "ledger", "BL-4658.md")); err != nil {
		t.Fatalf("BL-4658.md not written in target repo: %v", err)
	}
}

// verifies: AIRA-403
func TestCreateScansEveryListedWorktree(t *testing.T) {
	ctx := context.Background()
	createID := func(t *testing.T, proj Project, body string) Result {
		t.Helper()
		return Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**"+body+".**\n"))
	}
	copySeedEntry := func(t *testing.T, proj Project, storeRoot, name string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(proj.Root, "docs", "ledger", "BL-683.md"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(storeRoot, "docs", "ledger", name), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	porcelainTokens := func(t *testing.T, dir string) []string {
		t.Helper()
		return strings.Split(runGitTest(t, dir, "worktree", "list", "--porcelain", "-z"), "\x00")
	}

	t.Run("core_bare_main_worktree_store_is_scanned", func(t *testing.T) {
		proj := conformanceProject(t)
		l1 := filepath.Join(t.TempDir(), "l1")
		runGitTest(t, proj.Root, "worktree", "add", "-q", "--detach", l1)
		copySeedEntry(t, proj, proj.Root, "BL-4658.md")
		cfg, err := os.OpenFile(filepath.Join(proj.CommonDir, "config"), os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cfg.WriteString("[core]\n\tbare = true\n"); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Close(); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(porcelainTokens(t, l1), "bare") {
			t.Fatal("setup: core.bare=true did not label the main worktree bare")
		}
		l1Proj := proj
		l1Proj.Root = l1
		if r := createID(t, l1Proj, "Bare"); !r.OK || r.Data.(EntryWriteData).ID != "BL-4659" {
			t.Fatalf("create from linked worktree with core.bare=true: %#v, want BL-4659", r)
		}
	})

	t.Run("prunable_worktree_store_is_scanned", func(t *testing.T) {
		proj := conformanceProject(t)
		l2 := filepath.Join(t.TempDir(), "l2")
		runGitTest(t, proj.Root, "worktree", "add", "-q", "--detach", l2)
		copySeedEntry(t, proj, l2, "BL-7000.md")
		if err := os.Remove(filepath.Join(l2, ".git")); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(porcelainTokens(t, proj.Root), func(tok string) bool { return strings.HasPrefix(tok, "prunable") }) {
			t.Fatal("setup: a worktree without its .git file is not labelled prunable")
		}
		if r := createID(t, proj, "Prunable"); !r.OK || r.Data.(EntryWriteData).ID != "BL-7001" {
			t.Fatalf("create with a prunable worktree holding BL-7000: %#v, want BL-7001", r)
		}
	})

	t.Run("unopenable_listed_worktree_is_refused", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 000 does not block root")
		}
		proj := conformanceProject(t)
		np := filepath.Join(t.TempDir(), "np")
		if err := os.Mkdir(np, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitTest(t, proj.Root, "worktree", "add", "-q", "--detach", filepath.Join(np, "l3"))
		if err := os.Chmod(np, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(np, 0o755) })
		r := createID(t, proj, "Unopenable")
		if r.OK || r.Code != CodeAllocationUnsafe || r.Exit != 1 || !strings.Contains(r.Error, filepath.Join("np", "l3")) {
			t.Fatalf("create with an unopenable listed worktree: %#v, want E_ALLOCATION_UNSAFE naming np/l3", r)
		}
		for _, recovery := range []string{"make the directory readable", "git worktree prune", "only if that worktree is gone for good"} {
			if !strings.Contains(r.Error, recovery) {
				t.Fatalf("unopenable-worktree refusal %q does not name the recovery %q", r.Error, recovery)
			}
		}
	})
}

// verifies: AIRA-403
func TestParseWorktreePorcelainZReturnsEveryPath(t *testing.T) {
	raw := strings.Join([]string{
		"worktree /main", "bare", "",
		"worktree /pr", "HEAD 1111111111111111111111111111111111111111", "detached", "prunable gitdir file points to non-existent location", "",
		"worktree /lk", "HEAD 2222222222222222222222222222222222222222", "branch refs/heads/x", "locked reason with\nan LF and\nworktree /x", "",
		"worktree /dt", "HEAD 3333333333333333333333333333333333333333", "detached", "",
		"worktree /pl", "HEAD 4444444444444444444444444444444444444444", "detached", "prunable", "locked", "",
	}, "\x00")
	got := parseWorktreePorcelainZ(raw)
	want := []string{"/main", "/pr", "/lk", "/dt", "/pl"}
	if !slices.Equal(got, want) {
		t.Fatalf("parseWorktreePorcelainZ = %q, want %q", got, want)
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
		for _, want := range []string{entryWriteLockName, "flock", "never stale", "do not delete", "another aira write holds it"} {
			if !strings.Contains(r.Error, want) {
				t.Fatalf("%s lock timeout message %q lacks %q (A4-3)", name, r.Error, want)
			}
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

// verifies: AIRA-403, AIRA-404
func TestLockWaitEndedByDeadlineNamesNoHolder(t *testing.T) {
	proj := conformanceProject(t)
	assertDeadlineRefusal := func(t *testing.T, release func(), res *Result) {
		t.Helper()
		if release != nil {
			release()
			t.Fatal("acquireEntryLock succeeded under an expired context")
		}
		if res.Code != CodeLockTimeout || res.Exit != 1 {
			t.Fatalf("deadline refusal: %#v, want E_LOCK_TIMEOUT exit 1", res)
		}
		if strings.Contains(res.Error, "holds it") || !strings.Contains(res.Error, "deadline expired") || !strings.Contains(res.Error, "do not delete") {
			t.Fatalf("deadline refusal %q must name the expired deadline, assert no holder, and keep the do-not-delete advice", res.Error)
		}
	}

	t.Run("deadline_spent_before_the_wait", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		release, res := acquireEntryLock(ctx, proj.CommonDir)
		assertDeadlineRefusal(t, release, res)
	})

	t.Run("deadline_expires_during_the_wait", func(t *testing.T) {
		holderRelease, holderRes := acquireEntryLock(context.Background(), proj.CommonDir)
		if holderRes != nil {
			t.Fatalf("holder acquire: %#v", holderRes)
		}
		defer holderRelease()
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		release, res := acquireEntryLock(ctx, proj.CommonDir)
		assertDeadlineRefusal(t, release, res)
	})

	t.Run("cancelled_context_is_internal_not_a_lock_refusal", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		release, res := acquireEntryLock(ctx, proj.CommonDir)
		if release != nil {
			release()
			t.Fatal("acquireEntryLock succeeded under a cancelled context")
		}
		if res.Code != "E_INTERNAL" {
			t.Fatalf("cancelled context: %#v, want E_INTERNAL", res)
		}
	})
}

// verifies: AIRA-403
func TestGitCallTimeoutBelowLockTimeout(t *testing.T) {
	// A4-3: one hung git must not time every waiting writer out.
	if gitCallTimeout >= entryLockTimeout {
		t.Fatalf("gitCallTimeout %s must be below entryLockTimeout %s", gitCallTimeout, entryLockTimeout)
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

	splitLogLines := func(raw []byte) []string {
		var out []string
		for _, line := range strings.Split(strings.TrimRight(string(raw), "\r\n"), "\n") {
			line = strings.TrimSuffix(line, "\r")
			if line != "" {
				out = append(out, line)
			}
		}
		return out
	}

	t.Run("A3_3_refs_zero_git_and_create_single_worktree_call", func(t *testing.T) {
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

		// refs makes zero git calls.
		refsRes := Run(ctx, proj, "refs", []string{"BL-683"}, nil)
		if !refsRes.OK || refsRes.Exit != 0 {
			t.Fatalf("refs under git shim: %#v", refsRes)
		}
		if raw, err := os.ReadFile(logPath); err == nil && len(splitLogLines(raw)) != 0 {
			t.Fatalf("refs unexpectedly invoked git:\n%s", string(raw))
		}

		// create makes exactly one git call: worktree list --porcelain -z with GIT_NO_LAZY_FETCH=1.
		createRes := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Shim.**\n"))
		if !createRes.OK || createRes.Exit != 0 {
			t.Fatalf("create under git shim: %#v", createRes)
		}

		logBytes, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("read shim log: %v", err)
		}
		lines := splitLogLines(logBytes)
		if len(lines) != 1 {
			t.Fatalf("expected exactly 1 git call from create, got %d:\n%s", len(lines), string(logBytes))
		}
		if !strings.HasPrefix(lines[0], "GIT_NO_LAZY_FETCH=1 ") {
			t.Errorf("git call missing GIT_NO_LAZY_FETCH=1: %s", lines[0])
		}
		if !strings.Contains(lines[0], "worktree list --porcelain -z") {
			t.Errorf("expected worktree list --porcelain -z, got: %s", lines[0])
		}
	})

	t.Run("A3_3_stderr_noise_ignored_and_empty_stderr_exit1_refused", func(t *testing.T) {
		proj := conformanceProject(t)
		ctx := context.Background()

		// Shim writing noise to stderr and exiting 0 changes no result.
		noisyDir := t.TempDir()
		noisyScript := fmt.Sprintf("#!/bin/sh\necho 'warning: noisy stderr trace' >&2\nexec %q \"$@\"\n", realGit)
		if err := os.WriteFile(filepath.Join(noisyDir, "git"), []byte(noisyScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", noisyDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		noisyRes := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Noisy.**\n"))
		if !noisyRes.OK || noisyRes.Exit != 0 || noisyRes.Data.(EntryWriteData).ID != "BL-4658" {
			t.Fatalf("create with noisy stderr exiting 0: %#v, want BL-4658", noisyRes)
		}

		// Shim exiting 1 with empty stderr gives E_ALLOCATION_UNSAFE.
		failDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(failDir, "git"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", failDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		failRes := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Exit1.**\n"))
		if failRes.OK || failRes.Code != CodeAllocationUnsafe || failRes.Exit != 1 {
			t.Fatalf("create with exit-1 empty-stderr git: %#v, want E_ALLOCATION_UNSAFE exit 1", failRes)
		}
	})

	t.Run("A4_O8_empty_worktree_list_refused", func(t *testing.T) {
		proj := conformanceProject(t)
		shimDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		r := Run(context.Background(), proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Empty list.**\n"))
		if r.OK || r.Code != CodeAllocationUnsafe || r.Exit != 1 {
			t.Fatalf("create with a git that lists no worktree: %#v, want E_ALLOCATION_UNSAFE exit 1", r)
		}
	})

	t.Run("A3_3_hanging_git_refused_within_timeout_and_releases_lock", func(t *testing.T) {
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
		createRes := Run(ctx, proj, "create", []string{"BL", "--body-file", "-"}, strings.NewReader("**Hung.**\n"))
		elapsedCreate := time.Since(start)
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
func TestSweepRunsOnlyUnderWriteLock(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name  string
		verb  string
		args  []string
		stdin string
	}{
		{"set", "set", []string{"BL-683", "sev=P2"}, ""},
		{"create", "create", []string{"BL", "--body-file", "-"}, "**Under lock.**\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proj := conformanceProject(t)
			ledger := filepath.Join(proj.Root, "docs", "ledger")
			stalePath := filepath.Join(ledger, ".aira-entry-under-lock.tmp")
			if err := os.WriteFile(stalePath, []byte("junk"), 0o644); err != nil {
				t.Fatal(err)
			}

			lockDir := filepath.Join(proj.CommonDir, "aira", "locks")
			if err := os.MkdirAll(lockDir, 0o755); err != nil {
				t.Fatal(err)
			}
			lockPath := filepath.Join(lockDir, entryWriteLockName)
			lockFile, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			defer lockFile.Close()
			if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatalf("acquire external lock: %v", err)
			}
			released := false
			release := func() {
				if !released {
					released = true
					_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
				}
			}
			defer release()

			done := make(chan Result, 1)
			go func() {
				var rdr *strings.Reader
				if tc.stdin != "" {
					rdr = strings.NewReader(tc.stdin)
				}
				done <- Run(ctx, proj, tc.verb, tc.args, rdr)
			}()

			// While the external holder holds entry-write.lock, the writer must
			// block and must NOT sweep stale temp files yet.
			select {
			case res := <-done:
				t.Fatalf("%s completed while entry-write.lock was held: %#v", tc.verb, res)
			case <-time.After(80 * time.Millisecond):
			}
			if _, err := os.Stat(stalePath); err != nil {
				t.Fatalf("%s swept %s BEFORE acquiring entry-write.lock: stat err=%v", tc.verb, stalePath, err)
			}

			// Release lock; writer now completes and sweeps stale temp file.
			release()
			select {
			case res := <-done:
				if !res.OK || res.Exit != 0 {
					t.Fatalf("%s after lock release: %#v", tc.verb, res)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s did not complete after lock release", tc.verb)
			}
			if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
				t.Fatalf("%s did not sweep %s after acquiring entry-write.lock (stat err=%v)", tc.verb, stalePath, err)
			}
		})
	}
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
