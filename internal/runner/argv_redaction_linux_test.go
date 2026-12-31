//go:build linux

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

const redactionTestToken = "tok-3f9a1c77"

// redactionTestArgv carries the token as a header, an assignment and a flag
// value. env is the launched program, so the assignment is a real argument.
func redactionTestArgv() []string {
	return []string{"/usr/bin/env", "API_KEY=" + redactionTestToken, "/bin/true",
		"--token", redactionTestToken, "-H", "Authorization: Bearer " + redactionTestToken}
}

func assertStoredCommandRedacted(t *testing.T, site, stored string) {
	t.Helper()
	if strings.Contains(stored, redactionTestToken) {
		t.Errorf("%s stores the token: %q", site, stored)
	}
	if !strings.Contains(stored, "/bin/true") || strings.Count(stored, "<redacted>") != 3 {
		t.Errorf("%s = %q, want the command with its three secrets redacted", site, stored)
	}
}

// verifies: AIRA-418 — every row a launch persists (the run ledger's preview and
// the peak history's signature) is redacted, on the scope path, the ci-shim path
// and the refused-before-start path.
func TestPersistedCommandLinesAreRedacted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		deps   func() confineDeps
		refuse bool
	}{
		{name: "scope", deps: func() confineDeps { return confineUnitDeps(&confineFakeScope{}) }},
		{name: "scope refused", deps: func() confineDeps { return confineUnitDeps(&confineFakeScope{}) }, refuse: true},
		{name: "ci-shim", deps: shimUnitDeps},
		{name: "ci-shim refused", deps: shimUnitDeps, refuse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := tc.deps()
			deps.repoIdentity = func() (string, string, bool) { return "none", "", true }
			var signature string
			admit := deps.admit
			deps.admit = func(ctx context.Context, path string, request ConfineRequest, reserve int64) (admissionResult, error) {
				signature = request.ResourceSignature
				if tc.refuse {
					return admissionResult{state: "cancelled", basis: "reject:cancelled"}, errors.New("U_ADMIT_CANCELLED: cancelled")
				}
				return admit(ctx, path, request, reserve)
			}
			var run ConfineRunReport
			deps.reportRun = func(_ context.Context, _ ConfineRequest, r ConfineRunReport) error {
				run = r
				return nil
			}
			_, err := confineWithDeps(context.Background(), ConfineRequest{
				Slice: "finite.slice", Argv: redactionTestArgv(), SelfPath: os.Args[0],
				Stderr: io.Discard, Stdout: io.Discard,
			}, deps)
			if (err != nil) != tc.refuse {
				t.Fatalf("err=%v, refuse=%v", err, tc.refuse)
			}
			assertStoredCommandRedacted(t, "confine_runs.argv_preview", run.ArgvPreview)
			assertStoredCommandRedacted(t, "confine_peak_history.signature", signature)
		})
	}
}

// verifies: AIRA-418 — the durable detach record keeps a redacted display copy.
func TestDetachRecordCommandLineIsRedacted(t *testing.T) {
	state := t.TempDir()
	runSuperviseSubprocess(t, ConfineRequest{
		Slice: "no-such-parent/no-such.slice", Argv: redactionTestArgv(),
		DetachStateDir: state, Env: os.Environ(),
	}, false)
	record := soleDetachRecord(t, state)
	stored, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stored), redactionTestToken) {
		t.Errorf("the detach record stores the token: %s", stored)
	}
	assertStoredCommandRedacted(t, "detach record argv", strings.Join(record.Argv, " "))
}
