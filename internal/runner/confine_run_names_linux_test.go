//go:build linux

package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
)

// verifies: AIRA-434 — every run report carries the repository's and the
// session's display names: a finished job and one that never ran, on the real and
// the ci-shim path; a name not resolved by then is empty, never waited for.
// Mutation: either name set on one path only.
func TestRunReportsCarryTheDisplayNames(t *testing.T) {
	for name, test := range map[string]struct {
		deps    func() confineDeps
		refuse  bool
		session string
	}{
		"finished":        {deps: func() confineDeps { return confineUnitDeps(&confineFakeScope{}) }, session: "deploy"},
		"never ran":       {deps: func() confineDeps { return confineUnitDeps(&confineFakeScope{}) }, refuse: true, session: "deploy"},
		"shim finished":   {deps: shimUnitDeps, session: "deploy"},
		"shim never ran":  {deps: shimUnitDeps, refuse: true, session: "deploy"},
		"name not in yet": {deps: shimUnitDeps, session: ""},
	} {
		t.Run(name, func(t *testing.T) {
			deps := test.deps()
			deps.repoIdentity = func() (string, string, bool) { return "0123456789abcdef", "aira", true }
			deps.sessionName = func() func() string { return func() string { return test.session } }
			if test.refuse {
				deps.admit = func(context.Context, string, ConfineRequest, int64) (admissionResult, error) {
					return admissionResult{state: "rejected"}, errors.New("E_ADMIT_TOO_LARGE: test")
				}
			}
			var reports []ConfineRunReport
			deps.reportRun = func(_ context.Context, _ ConfineRequest, report ConfineRunReport) error {
				reports = append(reports, report)
				return nil
			}
			_, err := confineWithDeps(context.Background(), ConfineRequest{
				Slice: "finite.slice", Argv: []string{"/bin/true"}, SelfPath: os.Args[0], Stderr: io.Discard, Stdout: io.Discard,
			}, deps)
			if (err != nil) != test.refuse {
				t.Fatalf("err %v", err)
			}
			if len(reports) != 1 || reports[0].RepoName != "aira" || reports[0].SessionName != test.session {
				t.Fatalf("reports %+v", reports)
			}
		})
	}
}
