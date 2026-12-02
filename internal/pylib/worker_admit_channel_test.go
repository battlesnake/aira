// Package pylib_test (external): internal/runner imports internal/pylib, so a
// test that needs the runner's outcome catalogue cannot live in package pylib
// itself. This is the same layering workaround
// TestRunnerDaemonProtocolVersionMatchesTheDaemon uses.
package pylib_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"aira/internal/runner"
)

func admitSource(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("aitest", "admit.py"))
	if err != nil {
		t.Fatalf("read admit.py: %v", err)
	}
	return string(data)
}

func supervisorSource(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("aitest", "supervisor.py"))
	if err != nil {
		t.Fatalf("read supervisor.py: %v", err)
	}
	return string(data)
}

// pythonSetLiteral extracts the string literals of a `name = frozenset((...))`
// or `name = {...}` block, which is enough structure for a vocabulary pin
// without importing a Python parser.
func pythonSetLiteral(t *testing.T, source, name string) []string {
	t.Helper()
	// Exactly ONE definition, or this guard could read a dead earlier one
	// while the runtime uses a later, wrong one (Sol build-review).
	if count := strings.Count(source, "\n"+name+" = "); count != 1 {
		t.Fatalf("supervisor.py defines %s %d times; this guard requires exactly one", name, count)
	}
	start := strings.Index(source, "\n"+name+" = ")
	if start < 0 {
		t.Fatalf("supervisor.py has no %s definition", name)
	}
	rest := source[start+1:]
	end := strings.Index(rest, "\n)")
	if closing := strings.Index(rest, "\n}"); closing >= 0 && (end < 0 || closing < end) {
		end = closing
	}
	if end < 0 {
		t.Fatalf("supervisor.py's %s definition is not delimited as expected", name)
	}
	literal := regexp.MustCompile(`"([^"]*)"`)
	var values []string
	for _, match := range literal.FindAllStringSubmatch(rest[:end], -1) {
		values = append(values, match[1])
	}
	if len(values) == 0 {
		t.Fatalf("supervisor.py's %s definition contains no string literals", name)
	}
	slices.Sort(values)
	return values
}

// TestWorkerAdmitOutcomeVocabularyMatchesTheSupervisor holds the Go and Python
// halves of the worker-admit outcome vocabulary equal in BOTH directions.
//
// The vocabulary is necessarily duplicated: the producers are Go and the
// consumer is Python, and there is no shared runtime to define it in. This test
// is what makes that duplication safe — the same prevention shape AIRA-66 used
// for the go:embed manifest. A value added on one side and not the other fails
// the build here rather than becoming a runtime WorkerAdmitContractViolation on
// somebody's test run.
//
// verifies: AIRA-42
func TestWorkerAdmitOutcomeVocabularyMatchesTheSupervisor(t *testing.T) {
	source := admitSource(t)

	if marker := fmt.Sprintf("_OUTCOME_MARKER = %q", runner.WorkerAdmitOutcomeMarker); !strings.Contains(source, marker) {
		t.Fatalf("supervisor.py does not declare %s", marker)
	}

	// AIRA-235. The one reason TOKEN the supervisor branches on structurally
	// (the empty-pool bootstrap's per-nodeid exceeds-ceiling handling) is a
	// duplicated scalar, pinned to Go's constant the same way _OUTCOME_MARKER is:
	// a rename on either side fails the build rather than silently disabling the
	// per-nodeid path. A scalar, so it is checked with strings.Contains, NOT routed
	// through pythonSetLiteral (which delimits on the set literal's \n) / \n}).
	if want := fmt.Sprintf("WORKER_ADMIT_REASON_EXCEEDS_CEILING = %q", runner.WorkerAdmitReasonExceedsCeiling); !strings.Contains(source, want) {
		t.Fatalf("supervisor.py does not declare %s", want)
	}
	if count := strings.Count(source, "\nWORKER_ADMIT_REASON_EXCEEDS_CEILING = "); count != 1 {
		t.Fatalf("supervisor.py defines WORKER_ADMIT_REASON_EXCEEDS_CEILING %d times; this guard requires exactly one", count)
	}

	goStates := runner.WorkerAdmitStates()
	pyStates := pythonSetLiteral(t, source, "_OUTCOME_STATES")
	if !slices.Equal(goStates, pyStates) {
		t.Fatalf("state catalogues differ:\n  go:     %v\n  python: %v", goStates, pyStates)
	}

	goClasses := runner.WorkerAdmitClasses()
	pyClasses := pythonSetLiteral(t, source, "_OUTCOME_CLASS_EXCEPTIONS")
	if !slices.Equal(goClasses, pyClasses) {
		t.Fatalf("class catalogues differ:\n  go:     %v\n  python: %v", goClasses, pyClasses)
	}

	// AIRA-123. The containment grade and the admission-backend grade are two
	// more duplicated vocabularies, and they are the two whose drift would be
	// WORST: a grade the supervisor does not recognise is refused as a contract
	// violation, so a value added on one side alone turns every grant from that
	// daemon into a dead suite. Pinned here for the same reason and by the same
	// mechanism as the two above.
	goContainments := runner.WorkerAdmitContainments()
	pyContainments := pythonSetLiteral(t, source, "_OUTCOME_CONTAINMENTS")
	if !slices.Equal(goContainments, pyContainments) {
		t.Fatalf("containment catalogues differ:\n  go:     %v\n  python: %v", goContainments, pyContainments)
	}

	goAdmission := runner.AitestAdmissionGrades()
	pyAdmission := pythonSetLiteral(t, source, "_ADMISSION_GRADES")
	if !slices.Equal(goAdmission, pyAdmission) {
		t.Fatalf("admission-backend catalogues differ:\n  go:     %v\n  python: %v", goAdmission, pyAdmission)
	}

	// And the MAPPING between them, which is a third thing that can drift
	// independently of either catalogue: a supervisor that paired `advisory`
	// with the sub-scope backend would accept an admission-only grant into a run
	// that believed it was contained.
	for _, containment := range goContainments {
		backend, ok := runner.AitestAdmissionForContainment(containment)
		if !ok {
			t.Fatalf("Go maps no backend to containment %q", containment)
		}
		pair := fmt.Sprintf("%q: _ADMISSION_%s", containment, map[string]string{
			runner.AitestAdmissionSubScope: "SUB_SCOPE", runner.AitestAdmissionLedgerOnly: "LEDGER_ONLY",
		}[backend])
		if !strings.Contains(source, pair) {
			t.Errorf("supervisor.py's _ADMISSION_FOR_CONTAINMENT does not map %s", pair)
		}
	}
}

// TestSupervisorClassifiesWorkerAdmitByEnumNotBySubstring is the mechanical
// guard that the AIRA-42 class stays closed.
//
// The defect was not any one substring — it was the pattern: six times, a new
// Go error shape reached `acquire_worker` unrecognised, fell through to
// "the daemon is gone", and the fix each time was to add one more `in message`
// probe. This test fails if any of the retired prose tokens reappears anywhere
// in supervisor.py, or if the classifier grows a message-inspection idiom.
//
// Deliberately NOT flagged: the `startswith` call that frames the worker result
// pipe's `_EVENT_LINE_PREFIX`. That is framing on a structured record this fix
// does not touch, not classification of a human sentence — the distinction the
// assertion below encodes by naming the retired tokens explicitly rather than
// banning `startswith` outright.
//
// verifies: AIRA-42
func TestSupervisorClassifiesWorkerAdmitByEnumNotBySubstring(t *testing.T) {
	source := supervisorSource(t)
	combined := admitSource(t) + "\n" + source

	// Every prose token the retired classifier matched on, plus the reason
	// prefixes that carried the disposition before it had a field of its own.
	for _, retired := range []string{
		"worker-admit denied",
		"worker-admit timeout",
		"worker-admit unevaluated",
		"local-placement-failed",
		"reject:",
		"fallback:",
		"E_DAEMON_PROTOCOL",
		"E_CONFINE_ARGUMENT_INVALID",
		"i/o timeout",
		"connection reset",
	} {
		if strings.Contains(combined, retired) {
			t.Errorf("admit.py/supervisor.py still mentions the retired prose token %q — the "+
				"classification must come from the structured outcome line's `class` "+
				"field, and nothing may reintroduce a second, prose channel", retired)
		}
	}

	// The classifier itself must not inspect message text at all.
	classifier := functionBody(t, source, "def acquire_worker")
	for _, idiom := range []string{"in message", "in stderr", "in diagnostic", "in line"} {
		if strings.Contains(classifier, idiom) {
			t.Errorf("acquire_worker inspects message text (%q); classification belongs "+
				"to the relay, and this side may only look up `class` by exact value", idiom)
		}
	}
	if !strings.Contains(classifier, "_OUTCOME_CLASS_EXCEPTIONS[outcome[\"class\"]]") {
		t.Error("acquire_worker must dispatch through the exact-match class table")
	}
}

// functionBody returns the source of the def whose header contains header, up
// to the next top-level-of-class def.
func functionBody(t *testing.T, source, header string) string {
	t.Helper()
	// Same single-definition requirement as pythonSetLiteral: picking the
	// first textual match is only sound when there is exactly one.
	if count := strings.Count(source, header); count != 1 {
		t.Fatalf("supervisor.py contains %q %d times; this guard requires exactly one", header, count)
	}
	start := strings.Index(source, header)
	if start < 0 {
		t.Fatalf("supervisor.py has no %s", header)
	}
	rest := source[start:]
	if next := strings.Index(rest[len(header):], "\n    def "); next >= 0 {
		return rest[:len(header)+next]
	}
	return rest
}
