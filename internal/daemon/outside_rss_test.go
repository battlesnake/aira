package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"aira/internal/runner"
)

func writeFakeProcPID(t *testing.T, procRoot string, pid int, cgroup, statm, comm string) {
	t.Helper()
	dir := filepath.Join(procRoot, fmt.Sprintf("%d", pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if cgroup != "" {
		if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte(cgroup), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if statm != "" {
		if err := os.WriteFile(filepath.Join(dir, "statm"), []byte(statm), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if comm != "" {
		if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func pagesForBytes(bytes int64) int64 {
	return bytes / int64(os.Getpagesize())
}

func TestScanOutsideSliceRSSFilteringSortingAndSanitization(t *testing.T) {
	procRoot := t.TempDir()
	pageSize := int64(os.Getpagesize())
	rssLine := func(bytes int64) string {
		pages := pagesForBytes(bytes)
		return fmt.Sprintf("%d %d 0 0 0 0 0\n", pages*2, pages)
	}

	// Non-numeric and malformed entries must be ignored silently.
	if err := os.MkdirAll(filepath.Join(procRoot, "self"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "meminfo"), []byte("MemTotal: 1 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Inside-slice direct and nested child cgroup must be excluded.
	writeFakeProcPID(t, procRoot, 10, "0::/user.slice/user-1000.slice/aira.slice\n", rssLine(500<<20), "inside-direct\n")
	writeFakeProcPID(t, procRoot, 11, "1:name=systemd:/other\n0::/user.slice/user-1000.slice/aira.slice/.aira-CONFINE-123/sub\n", rssLine(900<<20), "inside-child\n")

	// Kernel thread (rss == 0) and below-minBytes (< 64 MiB) must be excluded.
	writeFakeProcPID(t, procRoot, 12, "0::/\n", "0 0 0 0 0 0 0\n", "kthreadd\n")
	writeFakeProcPID(t, procRoot, 13, "0::/user.slice/user-1000.slice/app.slice\n", rssLine((64<<20)-pageSize), "too-small\n")

	// Missing statm/comm/cgroup (e.g., exited process race) must be skipped silently.
	writeFakeProcPID(t, procRoot, 14, "0::/user.slice/other.slice\n", "", "no-statm\n")
	writeFakeProcPID(t, procRoot, 15, "", rssLine(200<<20), "no-cgroup\n")
	writeFakeProcPID(t, procRoot, 16, "0::/user.slice/other.slice\n", rssLine(200<<20), "")

	// Sibling slice whose name shares prefix must NOT be excluded.
	writeFakeProcPID(t, procRoot, 200, "0::/user.slice/user-1000.slice/aira.slice-sibling\n", rssLine(150<<20), "sibling\n")

	// Tie on 300 MiB between PID 50 and PID 40: PID 40 must sort before PID 50.
	writeFakeProcPID(t, procRoot, 50, "0::/user.slice/ide.slice\n", rssLine(300<<20), "tie-higher-pid\n")
	writeFakeProcPID(t, procRoot, 40, "0::/user.slice/ide.slice\n", rssLine(300<<20), "tie-lower-pid\n")

	// Top consumer with non-printable runes and > 32 runes.
	dirtyComm := "rust\x1b[31m-analyzer-\x00very-long-process-name-exceeding-32\n"
	writeFakeProcPID(t, procRoot, 30, "0::/user.slice/ide.slice\n", rssLine(700<<20), dirtyComm)

	got := scanOutsideSliceRSS(procRoot, "/user.slice/user-1000.slice/aira.slice/", 64<<20, 3)
	if len(got) != 3 {
		t.Fatalf("len=%d got=%+v, want 3", len(got), got)
	}

	wantComm30 := sanitizeOutsideComm(dirtyComm)
	if utf8.RuneCountInString(wantComm30) != 32 {
		t.Fatalf("sanitized comm rune len=%d (%q), want 32", utf8.RuneCountInString(wantComm30), wantComm30)
	}
	for _, r := range wantComm30 {
		if !unicode.IsPrint(r) {
			t.Fatalf("non-printable rune %q survived in %q", r, wantComm30)
		}
	}
	if strings.ContainsRune(wantComm30, '\x1b') || strings.ContainsRune(wantComm30, '\x00') || strings.ContainsRune(wantComm30, '\n') {
		t.Fatalf("control character survived in %q", wantComm30)
	}

	want := []runner.ConfineOutsideConsumer{
		{PID: 30, Comm: wantComm30, RSSBytes: pagesForBytes(700<<20) * pageSize},
		{PID: 40, Comm: "tie-lower-pid", RSSBytes: pagesForBytes(300<<20) * pageSize},
		{PID: 50, Comm: "tie-higher-pid", RSSBytes: pagesForBytes(300<<20) * pageSize},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got=%+v, want %+v", got, want)
	}
}

func TestScanOutsideSliceRSSNormalizesSlashesAndHandlesEmptySliceRelPath(t *testing.T) {
	procRoot := t.TempDir()
	pageSize := int64(os.Getpagesize())
	rssLine := fmt.Sprintf("%d %d 0 0 0 0 0\n", 2*pagesForBytes(128<<20), pagesForBytes(128<<20))
	writeFakeProcPID(t, procRoot, 100, "0::/aira.slice\n", rssLine, "in-slice\n")
	writeFakeProcPID(t, procRoot, 101, "0::/aira.slice/.aira-CONFINE-1\n", rssLine, "in-child\n")
	writeFakeProcPID(t, procRoot, 102, "0::/system.slice/foo.service\n", rssLine, "outside\n")

	for _, sliceArg := range []string{"aira.slice", "/aira.slice", "/aira.slice/", "//aira.slice//"} {
		got := scanOutsideSliceRSS(procRoot, sliceArg, 64<<20, 3)
		want := []runner.ConfineOutsideConsumer{{PID: 102, Comm: "outside", RSSBytes: pagesForBytes(128<<20) * pageSize}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("sliceArg=%q: got=%+v, want %+v", sliceArg, got, want)
		}
	}

	// Empty or root sliceRelPath must fail closed safely without panicking or
	// misattributing inside-slice processes as outside consumers.
	for _, emptySlice := range []string{"", "   ", "/", "///"} {
		if got := scanOutsideSliceRSS(procRoot, emptySlice, 64<<20, 3); got != nil {
			t.Fatalf("sliceArg=%q: got=%+v, want nil", emptySlice, got)
		}
	}

	if got := scanOutsideSliceRSS(filepath.Join(procRoot, "nonexistent"), "/aira.slice", 64<<20, 3); got != nil {
		t.Fatalf("missing procRoot: got=%+v, want nil", got)
	}
}

func TestSliceRelPathFromCgroupRoot(t *testing.T) {
	root := t.TempDir()
	sliceDir := filepath.Join(root, "user.slice", "user-1000.slice", "aira.slice")
	if err := os.MkdirAll(sliceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := sliceRelPathFromCgroupRoot(root, sliceDir); got != "/user.slice/user-1000.slice/aira.slice" {
		t.Fatalf("got=%q, want /user.slice/user-1000.slice/aira.slice", got)
	}
	if got := sliceRelPathFromCgroupRoot(root, root); got != "" {
		t.Fatalf("root-as-slice got=%q, want empty", got)
	}
	if got := sliceRelPathFromCgroupRoot(root, t.TempDir()); got != "" {
		t.Fatalf("outside-mount got=%q, want empty", got)
	}
}
