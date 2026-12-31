package install

import (
	"errors"
	"strings"
	"testing"

	"aira/internal/daemon"
)

// verifies: AIRA-435
//
// The switch talks to the daemon and does nothing else, so it stands alone.
func TestBoardWakeSwitchStandsAlone(t *testing.T) {
	for _, args := range [][]string{
		{"--board-wake"}, {"--board-wake="}, {"--board-wake=yes"},
		{"--board-wake=off", "--board-hooks"}, {"--board-wake=on", "--status"}, {"--dry-run", "--board-wake=off"},
	} {
		if _, err := parseInstallArgs(args); err == nil || !strings.Contains(err.Error(), CodeArgumentInvalid) {
			t.Errorf("%q: err=%v, want %s", args, err, CodeArgumentInvalid)
		}
	}
	for value, wantOff := range map[string]bool{"off": true, "on": false} {
		opts, err := parseInstallArgs([]string{"--board-wake=" + value})
		if err != nil {
			t.Fatal(err)
		}
		d, state, _ := newBoardHooksTestDeps(t, nil)
		var asked []bool
		d.boardWake = func(_ daemon.Paths, off bool) error { asked = append(asked, off); return nil }
		if err := runBoardWake(d, opts.boardWake); err != nil || len(asked) != 1 || asked[0] != wantOff {
			t.Errorf("%s: asked %v, err %v", value, asked, err)
		}
		if out := strings.Join(state.logs, "\n"); !strings.Contains(out, "board wake: "+value) {
			t.Errorf("%s: output %q", value, out)
		}
		d.boardWake = func(daemon.Paths, bool) error { return errors.New("no daemon") }
		if err := runBoardWake(d, opts.boardWake); err == nil || !strings.Contains(err.Error(), "no daemon") {
			t.Errorf("%s: a daemon that does not answer gives %v", value, err)
		}
	}
}
