package entry

import (
	"fmt"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// covers: AIRA-400
// verifies: AIRA-400

// allowedEntryNonStdImports enumerates the ONLY non-standard-library packages
// that non-test files in internal/entry may import (W3/W10).
// Keeping internal/store, internal/daemon, internal/core, and internal/app out
// of this set guarantees by construction that entry verbs cannot open state.db
// or contact the daemon.
var allowedEntryNonStdImports = map[string]bool{
	"aira/internal/domain":     true,
	"aira/internal/codes":      true,
	"aira/internal/gitcontext": true,
}

func validateEntryImport(imp string) error {
	if allowedEntryNonStdImports[imp] {
		return nil
	}
	if imp == "C" {
		return fmt.Errorf("cgo import %q is forbidden in internal/entry", imp)
	}
	if imp == "aira" || strings.HasPrefix(imp, "aira/") {
		return fmt.Errorf("internal import %q is forbidden in internal/entry (allowed non-stdlib: domain, codes, gitcontext)", imp)
	}
	firstSeg, _, _ := strings.Cut(imp, "/")
	if strings.Contains(firstSeg, ".") {
		return fmt.Errorf("third-party import %q is forbidden in internal/entry", imp)
	}
	pkg, err := build.Default.Import(imp, ".", build.FindOnly)
	if err != nil {
		return fmt.Errorf("import %q could not be verified as Go standard library: %v", imp, err)
	}
	if !pkg.Goroot {
		return fmt.Errorf("import %q is outside GOROOT (resolved to %q)", imp, pkg.Dir)
	}
	return nil
}

// TestEntryPackageImports verifies via go/parser that every non-test Go file in
// internal/entry imports ONLY Go standard library packages, aira/internal/domain,
// aira/internal/codes, and aira/internal/gitcontext.
//
// Using go/parser inspects every non-test *.go file in the directory regardless
// of build tags so a platform-gated file cannot introduce a forbidden dependency.
//
// verifies: AIRA-400
func TestEntryPackageImports(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read internal/entry directory: %v", err)
	}

	fset := token.NewFileSet()
	var checkedFiles []string
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, parseErr := parser.ParseFile(fset, filepath.Join(".", name), nil, parser.ImportsOnly)
		if parseErr != nil {
			t.Fatalf("parse imports of %s: %v", name, parseErr)
		}
		checkedFiles = append(checkedFiles, name)
		for _, spec := range file.Imports {
			imp, unquoteErr := strconv.Unquote(spec.Path.Value)
			if unquoteErr != nil {
				t.Fatalf("%s: unquote import %s: %v", name, spec.Path.Value, unquoteErr)
			}
			if checkErr := validateEntryImport(imp); checkErr != nil {
				t.Errorf("%s: %v", name, checkErr)
			}
		}
	}

	sort.Strings(checkedFiles)
	if len(checkedFiles) == 0 {
		t.Fatal("no non-test .go files found in internal/entry")
	}

	// False-pass check: verify forbidden packages are rejected by validateEntryImport.
	t.Run("rejects_forbidden_imports", func(t *testing.T) {
		forbidden := []string{
			"aira/internal/store",
			"aira/internal/daemon",
			"aira/internal/core",
			"aira/internal/app",
			"aira/internal/query",
			"aira/internal/runner",
			"golang.org/x/sys/unix",
			"modernc.org/sqlite",
			"C",
		}
		for _, imp := range forbidden {
			if err := validateEntryImport(imp); err == nil {
				t.Errorf("validateEntryImport(%q) returned nil, want error", imp)
			}
		}
	})
}
