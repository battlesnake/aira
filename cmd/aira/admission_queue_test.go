package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"aira/internal/core"
	"aira/internal/runner"
)

// parseNonTestGo returns the declarations of a package directory's non-test files.
func parseNonTestGo(t *testing.T, dir string) []ast.Decl {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var decls []ast.Decl
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		decls = append(decls, file.Decls...)
	}
	if len(decls) == 0 {
		t.Fatalf("no Go declarations in %s", dir)
	}
	return decls
}

// sourceFiles returns the non-test source files under root with the extension ext,
// nested directories included. Hidden, build output and test directories are skipped.
func sourceFiles(t *testing.T, root, ext string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		switch name := entry.Name(); {
		case err != nil:
			return err
		case entry.IsDir() && path != root && (strings.HasPrefix(name, ".") || slices.Contains([]string{"target", "testdata", "tests"}, name)):
			return filepath.SkipDir
		case !entry.IsDir() && strings.HasSuffix(name, ext) && !strings.HasSuffix(name, "_test.go"):
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil || len(paths) == 0 {
		t.Fatalf("source files under %s: %d, %v", root, len(paths), err)
	}
	return paths
}

// runnerUses returns the names in names that a file takes from internal/runner,
// whatever it calls the import.
func runnerUses(t *testing.T, path string, names map[string]bool) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	local := ""
	for _, spec := range file.Imports {
		if spec.Path.Value == `"aira/internal/runner"` {
			local = "runner"
			if spec.Name != nil {
				local = spec.Name.Name
			}
		}
	}
	if local == "." {
		t.Errorf("%s dot-imports internal/runner, which this test cannot follow", path)
	}
	var uses []string
	ast.Inspect(file, func(n ast.Node) bool {
		if selector, ok := n.(*ast.SelectorExpr); ok && names[selector.Sel.Name] {
			if pkg, ok := selector.X.(*ast.Ident); ok && pkg.Name == local {
				uses = append(uses, selector.Sel.Name)
			}
		}
		return true
	})
	return uses
}

func mentions(node ast.Node, names map[string]bool) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if ident, ok := n.(*ast.Ident); ok && names[ident.Name] {
			found = true
		}
		return !found
	})
	return found
}

// spreadToCallers adds to names, until nothing changes, every function, method and
// package variable whose body mentions one of them. It matches by name, not by type.
func spreadToCallers(decls []ast.Decl, names map[string]bool) {
	for changed := true; changed; {
		changed = false
		add := func(name string, body ast.Node) {
			if !names[name] && mentions(body, names) {
				names[name], changed = true, true
			}
		}
		for _, decl := range decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Body != nil {
					add(d.Name.Name, d.Body)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if value, ok := spec.(*ast.ValueSpec); ok && d.Tok == token.VAR {
						for _, expr := range value.Values {
							add(value.Names[0].Name, expr)
						}
					}
				}
			}
		}
	}
}

// guardVerbs returns the verbs that a dispatch condition lets through. ok is false
// when it cannot name them all: only comparisons of the verb with a string or with
// ConfineSupervisorVerb, joined by || or &&, are understood.
func guardVerbs(cond ast.Expr) (verbs []string, ok bool) {
	compare := func(subject, value ast.Expr) ([]string, bool) {
		switch types.ExprString(subject) {
		case "verb", "argv[0]", "strings.ToLower(argv[0])":
		default:
			return nil, false
		}
		if types.ExprString(value) == "runner.ConfineSupervisorVerb" {
			return []string{runner.ConfineSupervisorVerb}, true
		}
		literal, ok := value.(*ast.BasicLit)
		if !ok || literal.Kind != token.STRING {
			return nil, false
		}
		verb, err := strconv.Unquote(literal.Value)
		return []string{verb}, err == nil
	}
	switch c := cond.(type) {
	case *ast.ParenExpr:
		return guardVerbs(c.X)
	case *ast.CallExpr:
		if types.ExprString(c.Fun) == "strings.EqualFold" && len(c.Args) == 2 {
			return compare(c.Args[0], c.Args[1])
		}
	case *ast.BinaryExpr:
		switch c.Op {
		case token.EQL:
			return compare(c.X, c.Y)
		case token.LOR, token.LAND:
			left, leftOK := guardVerbs(c.X)
			right, rightOK := guardVerbs(c.Y)
			// One named side bounds an &&; an || needs both.
			return append(left, right...), leftOK && rightOK || c.Op == token.LAND && (leftOK || rightOK)
		}
	}
	return nil, false
}

// guardedVerbs returns the verbs whose `if` statement in the dispatch function
// fn mentions one of names. A mention anywhere else, or behind a condition that
// does not name its verbs, is reported as "every verb".
func guardedVerbs(fn *ast.FuncDecl, names map[string]bool) []string {
	var verbs []string
	for _, statement := range fn.Body.List {
		if !mentions(statement, names) {
			continue
		}
		guard, ok := statement.(*ast.IfStmt)
		if !ok {
			verbs = append(verbs, "every verb")
			continue
		}
		named, ok := guardVerbs(guard.Cond)
		if !ok || guard.Else != nil || mentions(guard.Cond, names) || guard.Init != nil && mentions(guard.Init, names) {
			verbs = append(verbs, "every verb (if "+types.ExprString(guard.Cond)+")")
			continue
		}
		verbs = append(verbs, named...)
	}
	slices.Sort(verbs)
	return slices.Compact(verbs)
}

// verifies: AIRA-439 — a path into admission behind a condition that does not name
// its verbs is reported, not dropped. Mutation: ignore guardVerbs' ok -> red.
func TestGuardedVerbsReportsUnnamedGuards(t *testing.T) {
	for source, want := range map[string]string{
		`if verb == "a" { queue() }`:                                      "a",
		`if verb == "a" || verb == "b" { queue() }`:                       "a,b",
		`if len(argv) > 0 && strings.EqualFold(argv[0], "a") { queue() }`: "a",
		`if verb == "a" { other() }`:                                      "",
		`queue()`:                                                         "every verb",
		`if entry.HasVerb(verb, args[1:]) { queue() }`:                    "every verb (if entry.HasVerb(verb, args[1:]))",
		`if verb == "a" || isTicket(verb) { queue() }`:                    `every verb (if verb == "a" || isTicket(verb))`,
		`if verb != "a" { queue() }`:                                      `every verb (if verb != "a")`,
		`if verb == "a" { other() } else { queue() }`:                     `every verb (if verb == "a")`,
		`if x := queue(); verb == "a" { other(x) }`:                       `every verb (if verb == "a")`,
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x\nfunc f() {\n"+source+"\n}", 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(guardedVerbs(findFunc(t, file.Decls, "f"), map[string]bool{"queue": true}), ","); got != want {
			t.Errorf("%s: got %q, want %q", source, got, want)
		}
	}
}

func findFunc(t *testing.T, decls []ast.Decl, name string) *ast.FuncDecl {
	t.Helper()
	for _, decl := range decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == name {
			return fn
		}
	}
	t.Fatalf("no function %s", name)
	return nil
}

// verifies: AIRA-439 — the CLI verbs that can send an admission request are the
// documented ones. It follows names from the two functions that send one
// (internal/runner) up to the verb's `if` in runWithInputDispatcher; an MCP
// handler that reaches admission shows up as the verb `mcp`, a TUI action as its
// screen's verb. No other package may use those runner functions, because a verb
// could reach them there unseen. Mutation: call runConfined from an MCP handler or
// from another verb (the schema-2 ticket branch `if entry.HasVerb(...)` included), or
// runner.Confine from internal/core or internal/install -> red.
//
// Limits: a verb that reaches admission through another process (`aira git push`
// and the repository's hooks, a new exec of `aira confine`), through a value that
// carries the function without its name (a handler that an init() registers in a
// map), or by writing its own admit frame to the daemon socket is not seen.
func TestOnlyDocumentedVerbsReachAdmission(t *testing.T) {
	senders := map[string]bool{"admitExchangeOnce": true, "RequestWorkerAdmit": true}
	runnerDecls := parseNonTestGo(t, "../../internal/runner")
	for name := range senders {
		findFunc(t, runnerDecls, name)
	}
	spreadToCallers(runnerDecls, senders)
	// It starts the supervisor process, whose own verb is in the list below.
	findFunc(t, runnerDecls, "LaunchConfineDetached")
	senders["LaunchConfineDetached"] = true
	// Only defaultConfineDeps' table connects this lookup to admission.
	delete(senders, "ResolveConfineManagementSlice")

	for _, path := range sourceFiles(t, "../..", ".go") {
		switch filepath.ToSlash(filepath.Dir(path)) {
		case "../../internal/runner", "../../cmd/aira":
			continue
		}
		for _, name := range runnerUses(t, path, senders) {
			t.Errorf("%s uses runner.%s, which can wait for admission: call it from cmd/aira, where this test sees the verb", path, name)
		}
	}

	decls := parseNonTestGo(t, ".")
	reach := map[string]bool{}
	for _, decl := range decls {
		ast.Inspect(decl, func(n ast.Node) bool {
			if selector, ok := n.(*ast.SelectorExpr); ok && senders[selector.Sel.Name] {
				if pkg, ok := selector.X.(*ast.Ident); ok && pkg.Name == "runner" {
					// Renamed so that only runner's function matches, not a local name.
					selector.Sel.Name = "runner." + selector.Sel.Name
					reach[selector.Sel.Name] = true
				}
			}
			return true
		})
	}
	dispatch := findFunc(t, decls, "runWithInputDispatcher")
	callers := slices.DeleteFunc(decls, func(decl ast.Decl) bool { return decl == ast.Decl(dispatch) })
	spreadToCallers(callers, reach)

	got := guardedVerbs(dispatch, reach)
	want := []string{runner.ConfineSupervisorVerb, "confine", "confine-reserve", "drain", "worker-admit", "worker-admit-broker"}
	if !slices.Equal(got, want) {
		t.Fatalf("verbs that can wait for admission: %q, documented: %q\nCorrect core.AdmissionRule and docs/guide/confine-and-aitest.md (What Waits in the Queue), or remove the path.", got, want)
	}

	guide, err := os.ReadFile("../../docs/guide/confine-and-aitest.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, verb := range want[1:] {
		if !regexp.MustCompile("(?m)^\\|.*`aira " + verb + "[ `].*\\| yes").Match(guide) {
			t.Errorf("the queue table does not say that `aira %s` waits for admission", verb)
		}
	}
}

var (
	rustFuncLine = regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))? )?(?:(?:const|async|unsafe) )*fn (\w+)`)
	rustTestMod  = regexp.MustCompile(`(?m)^#\[cfg\(test\)\]\nmod `)
)

// verifies: AIRA-439 — in aira-intel only diff_diagnostics starts a job under
// `aira confine`. It pins who calls each step from the request to the wrapper, and
// which functions hold the literal "confine". Mutation: call run_checker from
// another operation, or build a second `aira confine` command line -> red.
//
// Limit: it reads the Rust text line by line, so an argument list built without
// that literal is not seen.
func TestOnlyDiffDiagnosticsConfinesInIntel(t *testing.T) {
	want := map[string][]string{
		"wrap_checker_argv_with_confine(": {"run_checker_with"},
		"run_checker_with(":               {"run_checker"},
		"run_checker(":                    {"handle_diff_diagnostics"},
		"handle_diff_diagnostics(":        {"handle_impact_with_state"},
		// The first two name the log directory and the tool, and launch nothing.
		`"confine"`: {"default_confine_detach_dir", "diagnose_with_options", "wrap_checker_argv_with_confine"},
	}
	got := map[string][]string{}
	for _, path := range sourceFiles(t, "../../rust/aira-intel", ".rs") {
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := string(source)
		if at := rustTestMod.FindStringIndex(text); at != nil {
			text = text[:at[0]]
		}
		function := ""
		for _, line := range strings.Split(text, "\n") {
			if match := rustFuncLine.FindStringSubmatch(line); match != nil {
				function = match[1]
				continue
			}
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			for needle := range want {
				if at := strings.Index(line, needle); at >= 0 && (at == 0 || !strings.ContainsAny(line[at-1:at], "_abcdefghijklmnopqrstuvwxyz")) {
					got[needle] = append(got[needle], function)
				}
			}
		}
	}
	for needle, functions := range want {
		slices.Sort(got[needle])
		if found := slices.Compact(got[needle]); !slices.Equal(found, functions) {
			t.Errorf("%s is used in %q, want %q: if another intel operation can now queue, correct core.AdmissionRule, intelAdmissionNote and the guides", needle, found, functions)
		}
	}
	impact, err := os.ReadFile("../../rust/aira-intel/crates/intel-tools/src/impact.rs")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`ImpactOperation::DiffDiagnostics => \{[^}]*handle_diff_diagnostics\(`).Match(impact) || strings.Count(string(impact), " handle_diff_diagnostics(") != 2 {
		t.Error("handle_diff_diagnostics is not called from the diff_diagnostics arm alone")
	}
}

// verifies: AIRA-439 — each always-read face says what queues: three guide topics,
// the description of every intel tool, and `aira intel --help`. (The MCP
// instructions are pinned verbatim in mcp_topics_test.go.) Mutation: drop the
// sentence from one face -> red.
func TestEveryFaceSaysWhatQueues(t *testing.T) {
	artifacts, err := core.GenerateSkillArtifacts(core.New(nil).DispatchDescriptors())
	if err != nil {
		t.Fatal(err)
	}
	for topic, want := range map[string]string{
		"about":   core.AdmissionRule,
		"waiting": core.AdmissionRule,
		"intel":   "Only `diff_diagnostics` waits for admission",
	} {
		if section, _ := core.GuideTopicSection(artifacts.Guide, topic); !strings.Contains(section, want) {
			t.Errorf("guide topic %s lacks %q", topic, want)
		}
	}
	server := &mcpServer{byName: map[string]mcpToolBinding{}}
	registerIntelMCPTools(server)
	for _, tool := range server.tools {
		if !strings.HasSuffix(tool.Description, intelAdmissionNote(tool.Name)) {
			t.Errorf("%s does not say whether it waits for admission: %s", tool.Name, tool.Description)
		}
	}
	var help strings.Builder
	if exit := renderIntelHelp(false, &help, &help); exit != 0 || !strings.Contains(help.String(), "Only impact --op diff_diagnostics waits for aira confine admission") {
		t.Errorf("intel help (exit %d) does not say what queues:\n%s", exit, help.String())
	}
}
