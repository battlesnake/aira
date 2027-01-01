package daemon

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strings"
	"testing"
	"time"

	"aira/internal/testdeadline"
)

// AIRA-116. Every env-derived daemon setting was tested AT ITS PARSER and
// nowhere else: nothing proved Serve applies the parsed value to the field the
// subsystem actually reads. A dropped assignment, or one written to the wrong
// field, left the whole suite green while the setting silently did nothing —
// worst of all for an operational knob whose one use is an operator adjusting
// daemon behaviour on a loaded shared machine.
//
// The tests below close that as a CLASS, not one variable at a time:
//
//   - TestServeAppliesParsedEnvSettings starts a real Server with every one of
//     these variables set to a distinctive non-default value and asserts each
//     Server field carries that exact value.
//   - TestServeRefusesAnInvalidEnvSetting gives each of them an invalid value and
//     asserts Serve refuses to start.
//   - TestServeEnvSettingCoverageIsComplete reads Serve's own source and fails
//     if it applies an env-derived setting this table does not cover (or covers
//     one Serve no longer applies), so the next such setting cannot land
//     untested the way these did.

// serveEnvSetting is one env variable Serve parses and applies to a Server field.
type serveEnvSetting struct {
	// field is the Server field Serve must assign. It is matched against
	// Serve's source by the coverage guard, so it must stay spelled exactly.
	field string
	env   string
	// value is a DISTINCTIVE non-default setting: different from the field's
	// NewServer default, and different from every other row's value, so that
	// both a dropped assignment and a cross-wired one (the parsed value written
	// to a neighbouring field) fail an assertion.
	value string
	want  any
	get   func(s *Server) any
	// unevaluated, when non-empty, is the honest reason this row cannot
	// falsify on this host. It is reported, never quietly treated as a pass.
	unevaluated string
}

// serveEnvSettingRows builds the table. It is a function because one expected
// value depends on the host's CPU count.
func serveEnvSettingRows() []serveEnvSetting {
	return []serveEnvSetting{
		{
			field: "watchPollInterval",
			env:   "AIRA_DAEMON_WATCH_POLL_INTERVAL",
			value: "1300ms",
			want:  1300 * time.Millisecond,
			get:   func(s *Server) any { return s.watchPollInterval },
		},
		{
			field: "admitPollInterval",
			env:   "AIRA_DAEMON_ADMIT_POLL_INTERVAL",
			value: "1700ms",
			want:  1700 * time.Millisecond,
			get:   func(s *Server) any { return s.admitPollInterval },
		},
		{
			field: "admitFreezeMaxHold",
			env:   "AIRA_DAEMON_ADMIT_FREEZE_MAX_HOLD",
			value: "91s",
			want:  91 * time.Second,
			get:   func(s *Server) any { return s.admitFreezeMaxHold },
		},
		{
			// AIRA-324: the raw default is off, so enforce is distinctive.
			field: "pinChargeMode",
			env:   "AIRA_DAEMON_PIN_CHARGE_MODE",
			value: "enforce",
			want:  pinChargeEnforce,
			get:   func(s *Server) any { return s.pinChargeMode },
		},
		{
			// AIRA-324: read only when the mode is not off (the row above sets
			// enforce); 0.67 is neither the default 0.8 nor a bound.
			field: "pinChargePercent",
			env:   "AIRA_DAEMON_PIN_CHARGE_FACTOR",
			value: "0.67",
			want:  int64(67),
			get:   func(s *Server) any { return s.pinChargePercent },
		},
		{
			// AIRA-350: the raw default is off (0), so 3G is distinctive.
			field: "smallLaneCap",
			env:   "AIRA_DAEMON_SMALL_LANE",
			value: "3G",
			want:  int64(3 << 30),
			get:   func(s *Server) any { return s.smallLaneCap },
		},
		{
			// AIRA-350: read only when the lane is on (the row above); 700M is
			// neither the default 1G nor a bound.
			field: "smallLaneJobMax",
			env:   "AIRA_DAEMON_SMALL_LANE_JOB_MAX",
			value: "700M",
			want:  int64(700 << 20),
			get:   func(s *Server) any { return s.smallLaneJobMax },
		},
		{
			// AIRA-438: the default is an eighth of the ceiling, which is 61 only at 488
			// to 495 slots (244 cores at 2 slots each).
			field: "smallLaneCPUOverbook",
			env:   "AIRA_DAEMON_SMALL_LANE_CPU_OVERBOOK",
			value: "61",
			want:  int64(61),
			get:   func(s *Server) any { return s.smallLaneCPUOverbook },
		},
		{
			// AIRA-413: the default is observe, so off is distinctive.
			field: "measuredAdmitMode",
			env:   "AIRA_DAEMON_MEASURED_ADMIT_MODE",
			value: "off",
			want:  measuredAdmitOff,
			get:   func(s *Server) any { return s.measuredAdmitMode },
		},
	}
}

// TestServeAppliesParsedEnvSettings is the AIRA-116 regression test. Each
// variable is set AFTER NewServer has run, so no assertion below can be
// satisfied by a constructor that happened to read the same variable: the only
// way a field can hold the distinctive value is Serve parsing it and assigning
// it to that field.
//
// Kills, per row: deleting Serve's `s.<field> = <parsed>` line, and swapping
// any two of those assignments (every value is distinct, including across the
// five durations).
//
// verifies: AIRA-116
func TestServeAppliesParsedEnvSettings(t *testing.T) {
	paths := testPaths(t)
	server := NewServer(paths)

	rows := serveEnvSettingRows()
	for _, row := range rows {
		// Set after construction, deliberately: see the doc comment.
		t.Setenv(row.env, row.value)
	}

	_, _ = startServer(t, server)

	for _, row := range rows {
		if row.unevaluated != "" {
			// Honesty over a fake pass: say the row proved nothing here.
			t.Logf("%s (%s): unevaluated -- %s", row.field, row.env, row.unevaluated)
			continue
		}
		if got := row.get(server); got != row.want {
			t.Errorf("Serve did not apply %s=%q: s.%s = %v, want %v",
				row.env, row.value, row.field, got, row.want)
		}
	}
}

// TestServeRefusesAnInvalidEnvSetting: for every row, a value the parser refuses
// stops Serve with E_CONFIG_INVALID. A Serve that swallowed the error would run
// with the setting silently at its zero value.
//
// verifies: AIRA-116, AIRA-438
func TestServeRefusesAnInvalidEnvSetting(t *testing.T) {
	for _, bad := range serveEnvSettingRows() {
		t.Run(bad.field, func(t *testing.T) {
			server := NewServer(testPaths(t))
			for _, row := range serveEnvSettingRows() {
				t.Setenv(row.env, row.value) // some rows are read only with another one on
			}
			t.Setenv(bad.env, "bogus")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ready := make(chan struct{}, 1)
			server.Ready = ready
			done := make(chan error, 1)
			go func() { done <- server.Serve(ctx) }()
			select {
			case err := <-done:
				if err == nil || !strings.HasPrefix(err.Error(), "E_CONFIG_INVALID: "+bad.env+" ") {
					t.Fatalf("Serve with %s=bogus ended with %v, want E_CONFIG_INVALID naming it", bad.env, err)
				}
			case <-ready:
				cancel()
				<-done
				t.Fatalf("the daemon started with %s=bogus", bad.env)
			case <-testdeadline.After(5 * time.Second):
				t.Fatal("Serve neither started nor refused")
			}
		})
	}
}

// serveEnvReader reports whether a function name is one of the daemon's
// env-reading helpers, identified by the package's *FromEnv suffix convention.
// A future reader named by a different rule would be missed by the coverage
// guard below — an accepted, documented gap, and the reason the guard also
// fails when a covered field disappears (a rename that escapes it cannot also
// stay silent).
func serveEnvReader(name string) bool {
	return strings.HasSuffix(name, "FromEnv")
}

// exprIsEnvDerived reports whether an expression mentions an env-reading helper or
// a local that holds an env-derived value.
func exprIsEnvDerived(expr ast.Expr, envLocals map[string]struct{}) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if ident, ok := n.(*ast.Ident); ok {
			_, local := envLocals[ident.Name]
			found = found || local || serveEnvReader(ident.Name)
		}
		return !found
	})
	return found
}

// serveAppliedEnvFields reads Serve's source (src, or server.go when nil) and
// returns the Server fields it assigns from an env-derived value, either directly
// (`s.f = reader()`, `s.f, err = reader()`) or via a local (`v, err := reader();
// ...; s.f = v`).
func serveAppliedEnvFields(t *testing.T, src any) map[string]struct{} {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "server.go", src, 0)
	if err != nil {
		t.Fatalf("parse server.go: %v", err)
	}
	var serve *ast.FuncDecl
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == "Serve" && fn.Recv != nil {
			serve = fn
			break
		}
	}
	if serve == nil || serve.Body == nil {
		t.Fatal("could not find (*Server).Serve in server.go: the AIRA-116 coverage guard cannot evaluate itself, so it must not report a pass")
	}
	envLocals := map[string]struct{}{}
	fields := map[string]struct{}{}
	ast.Inspect(serve.Body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i, lhs := range assign.Lhs {
			// One call with several results feeds every name on the left.
			rhs := assign.Rhs[0]
			if len(assign.Rhs) == len(assign.Lhs) {
				rhs = assign.Rhs[i]
			}
			if !exprIsEnvDerived(rhs, envLocals) {
				continue
			}
			switch target := lhs.(type) {
			case *ast.Ident:
				if target.Name != "_" && target.Name != "err" {
					envLocals[target.Name] = struct{}{}
				}
			case *ast.SelectorExpr:
				if recv, ok := target.X.(*ast.Ident); ok && recv.Name == "s" {
					fields[target.Sel.Name] = struct{}{}
				}
			}
		}
		return true
	})
	return fields
}

// TestServeEnvSettingCoverageIsComplete keeps AIRA-116 closed as the class it
// is. It fails in both directions: an env setting Serve applies that the table
// does not assert (the next silently-inert setting), and a table row naming a
// field Serve no longer assigns (a stale assertion that could no longer catch
// anything). It is fail-closed — if Serve cannot be located, it fails rather
// than vacuously passing.
//
// verifies: AIRA-116
func TestServeEnvSettingCoverageIsComplete(t *testing.T) {
	applied := serveAppliedEnvFields(t, nil)
	covered := map[string]struct{}{}
	for _, row := range serveEnvSettingRows() {
		covered[row.field] = struct{}{}
	}
	var uncovered, stale []string
	for field := range applied {
		if _, ok := covered[field]; !ok {
			uncovered = append(uncovered, field)
		}
	}
	for field := range covered {
		if _, ok := applied[field]; !ok {
			stale = append(stale, field)
		}
	}
	sort.Strings(uncovered)
	sort.Strings(stale)
	if len(uncovered) > 0 {
		t.Errorf("Serve applies env-derived settings that TestServeAppliesParsedEnvSettings does not assert: %v; add a serveEnvSettingRows entry or the setting can be dropped silently (AIRA-116)", uncovered)
	}
	if len(stale) > 0 {
		t.Errorf("serveEnvSettingRows names fields Serve no longer assigns from the environment: %v; the rows assert nothing about Serve and must be removed or retargeted", stale)
	}
}

// TestServeEnvSettingGuardSeesEveryAssignmentShape pins what the coverage guard
// recognises. It once skipped a field assigned straight from a call with two
// results, so a Serve that dropped the value stayed green (AIRA-438 review).
//
// verifies: AIRA-116, AIRA-438
func TestServeEnvSettingGuardSeesEveryAssignmentShape(t *testing.T) {
	for _, body := range []string{
		"s.f = fFromEnv()",
		"s.f, err = fFromEnv()",
		"if s.f, err = fFromEnv(1); err != nil { return err }",
		"v, err := fFromEnv(); s.f = v",
		"v, err := fFromEnv(); s.g, s.f = 1, v",
		"v, err := fFromEnv(); s.f = max(1, v)",
	} {
		fields := serveAppliedEnvFields(t, "package daemon\nfunc (s *Server) Serve() error { "+body+" }")
		if _, ok := fields["f"]; !ok || len(fields) != 1 {
			t.Errorf("%s: guard sees %v, want only f", body, fields)
		}
	}
	if fields := serveAppliedEnvFields(t, "package daemon\nfunc (s *Server) Serve() error { v, err := fFromEnv(); s.f, err = other(); s.e = err }"); len(fields) != 0 {
		t.Errorf("guard sees %v in fields no env value reaches", fields)
	}
}
