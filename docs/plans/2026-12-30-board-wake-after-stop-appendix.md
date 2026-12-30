# Appendix to the board wake spec (AIRA-435): evidence

Back to the [spec](2026-12-30-board-wake-after-stop.md).

## A. Read-state probe (measured 2026-12-30, origin/master a36787e5)

Question: does a plain `aira msg poll`, the command the hook notice names, clear what the next notice and the next poll
report?

Method: a throwaway Go test against a real in-process daemon and SQLite store (the helpers of
`cmd/aira/msg_e2e_test.go`). To reproduce, save the code below as `cmd/aira/zz_readstate_probe_test.go` in a scratch
worktree and run `aira confine --name <unique> -- go test ./cmd/aira/ -run 'TestProbeReadState$' -v -count=1`. It
asserts nothing; it prints what the board does. Step 1 of the build turns it into a regression test with the opposite
expectations.

```go
package main

import (
	"bytes"
	"strings"
	"testing"

	"aira/internal/domain"
)

func TestProbeReadState(t *testing.T) {
	setupRealBoardDaemon(t)
	wm := t.TempDir()
	hook := func() string {
		var out, errBuf bytes.Buffer
		runWithInput([]string{"msg", "hook-check", "--harness", "plain", "--as", "agent-h", "--watermark-dir", wm, "--timeout", "5s"}, &out, &errBuf, nonTTYReader{strings.NewReader(`{}`)})
		return strings.TrimSpace(out.String())
	}
	poll := func(extra ...string) domain.PollResult {
		resp, exit := runMsgCLIJSON(t, append([]string{"poll", "--as", "agent-h"}, extra...)...)
		if exit != 0 {
			t.Fatalf("poll exit=%d resp=%+v", exit, resp)
		}
		return decodeRespData[domain.PollResult](t, resp)
	}
	post := func(body string) {
		if resp, exit := runMsgCLIJSON(t, "post", body, "--as", "agent-a", "--to", "agent-h"); exit != 0 {
			t.Fatalf("post exit=%d resp=%+v", exit, resp)
		}
	}
	ids := func(p domain.PollResult) string {
		var s []string
		for _, m := range p.Inbox {
			s = append(s, m.ID)
		}
		return strings.Join(s, ",")
	}

	post("one")
	t.Logf("hook#1: %q", hook())
	p := poll()
	t.Logf("plain poll#1: inbox=%s state=%s committed=%d delivered=%d", ids(p), p.CursorState, p.CommittedSeq, p.DeliveredSeq)
	t.Logf("hook#2 (after plain poll, nothing new): %q", hook())
	p = poll()
	t.Logf("plain poll#2: inbox=%s state=%s committed=%d delivered=%d", ids(p), p.CursorState, p.CommittedSeq, p.DeliveredSeq)
	post("two")
	t.Logf("hook#3 (one new): %q", hook())
	t.Logf("plain poll#3: inbox=%s", ids(poll()))
	p = poll("--auto-commit")
	t.Logf("auto-commit poll: inbox=%s state=%s committed=%d", ids(p), p.CursorState, p.CommittedSeq)
	t.Logf("plain poll after auto-commit: inbox=%s", ids(poll()))
	post("three")
	_ = poll()
	wm = t.TempDir() // the watermark directory is under XDG_RUNTIME_DIR: a reboot empties it
	t.Logf("hook after watermark loss, MSG-3 already polled plain: %q", hook())
}
```

Result (exit code 0, one run):

| Step | Output |
|---|---|
| hook check 1, after MSG-1 | notice: `1 (direct 1, subscribed 0, receipts 0). Read them with: aira msg poll --as agent-h` |
| plain poll 1 | `MSG-1`; cursor `pending`, committed 0, delivered 1 |
| hook check 2, nothing new | no notice |
| plain poll 2 | `MSG-1` again; cursor unchanged |
| hook check 3, after MSG-2 | notice: `1 (direct 1, ...)` |
| plain poll 3 | `MSG-1,MSG-2` |
| poll `--auto-commit` | `MSG-1,MSG-2`; cursor `clean`, committed 2 |
| plain poll after that | empty |
| hook check after the watermark file is lost, MSG-3 read with a plain poll | notice: `1 (direct 1, ...)` again |

Reading:

- The notice is **not** repeated at every turn end while the watermark file exists. The report "announced again at
  every turn end" is not what the code does.
- The command the notice names does not mark anything read. Every plain poll returns everything since the last commit,
  so a notice of "1 new" is followed by output with the old messages in it.
- After the watermark file is lost (it lives under `$XDG_RUNTIME_DIR`, which a reboot empties), messages already read
  with a plain poll are announced again.

Also found by reading (`internal/domain/msg_types.go`, `PollInput.Validate`): `--auto-commit` is refused together with
`--receipts-for`, so the guide's example `aira msg wait --as backend --receipts-for MSG-17 --timeout 15m --auto-commit`
cannot run as printed. Not run.

## B. Per-harness evidence

Each claim the spec rests on, with how it is known. "Tested" means run on the installed version on 2026-12-30 in a
throwaway session of the researcher's own (own tmux server, never an owner session). "Read" means documentation or
source only. The researchers' scratch is under `~/tmp/aira-w14/` and is not part of this repository.

### Codex CLI 0.180.0

| Claim | Basis |
|---|---|
| `codex queue --thread <uuid or exact name> --message <text>` exists | checked again while writing this spec: `codex queue --help` |
| Idle session, terminal open: a new turn within about 9 s (30 s with `--no-daemon`) | tested |
| Busy session: not injected mid-turn; runs as the next turn | tested |
| An unsent draft in the input box is left intact | tested |
| After Esc: held until the user's next prompt has finished | tested; matches `ext/queue/src/service.rs` at tag `rust-v0.180.0` |
| Closed session: the command succeeds and the message runs on resume | tested |
| The message is recorded with role `user` | tested |
| A background terminal that exits does not start a turn | tested; open requests openai/codex issues 32188 and 29922 |
| `codex exec resume <id>` on a session open in a terminal is refused | tested |
| Hooks: 14 events, none for idle or a timer; async hook output waits for the next turn boundary | read: <https://learn.chatgpt.com/docs/hooks> |
| The hook's `session_id` equals the thread id | **assumed**; `CODEX_THREAD_ID` in an agent shell is the session UUID (tested) |

Documentation: <https://learn.chatgpt.com/docs/developer-commands>.

### OpenCode 2.6.7

| Claim | Basis |
|---|---|
| A `setInterval` in the plugin's `setup(ctx)` keeps firing while every session is idle | tested |
| From that timer, `ctx.session.synthetic({sessionID, text, description})` starts a turn in an idle session | tested |
| Busy, during a tool call, default delivery: appended after the tool result in the same turn | tested |
| An unsent draft in the input box is unchanged; the transcript shows only the `description` label | tested |
| One plugin instance per directory; each receives every session's events | tested |
| A plugin reload runs cleanup and then setup again | tested |
| After a server restart no plugin instance exists until the directory is used | tested |
| An instance may call `synthetic` for a session of another directory | **not tested** |
| Behaviour with a permission prompt open, during compaction, or after a failed turn | **not tested** |

Documentation: <https://opencode.ai/v2/docs/build/plugins/server/> (the page calls the plugin API beta).

### Claude Code 2.1.358

| Claim | Basis |
|---|---|
| A command hook with `"asyncRewake": true` runs in the background; exit code 2 wakes an idle session at once; stderr reaches Claude as a system reminder | documented (<https://code.claude.com/docs/en/hooks>, "Run hooks in the background" and its Limitations; read again while writing this spec) and tested on `Stop` and `SessionStart` |
| Busy session: the notice is delivered inside the running turn after the tool call | tested |
| `timeout` is enforced on an `asyncRewake` hook (default 600 s for command hooks) | documented, same page |
| Each firing starts a separate process | documented, same page |
| Waiter processes are gone after a clean exit | tested |
| Largest accepted `timeout`; behaviour across `/clear`, `/resume`, compaction and Esc | **not tested** |
| Plugin timer `$.clock.every` with `$.prompt.submit` starts a turn when idle and queues one when busy | tested; documented under plugins, mods API |
| The per-session inbox socket takes messages from scripts | documented, but the message format is not; one plain-text line produced no turn (tested) |

### Antigravity (`agy`) 1.6.6

| Claim | Basis |
|---|---|
| A `run_command` sent to the background wakes the conversation when it exits, with the turn ended | tested after 45 s and after about 10 minutes |
| `Stop` reports `fullyIdle: false` while a background command runs | tested |
| Hook processes get only `ANTIGRAVITY_CONVERSATION_ID`; a child of the `Stop` hook cannot send to the conversation | tested |
| `agentapi send-message <conversationId> <text>` from a background command of the same conversation starts a turn when idle and is picked up within a running turn; it needs `BypassSandbox: true` | tested; documented for sidecars at <https://antigravity.google/docs/sidecars> |
| Hooks have no async option, idle event or timer | read: <https://antigravity.google/docs/hooks/> |
| The CLI does not run plugin sidecars | read, same documentation |
| `agy -p --conversation <id>` on an open conversation is a second process with its own history | tested |
| A one-shot `schedule` timer wakes an idle conversation | tested; each tick is a model turn |
| A watcher that waits for hours; survival across restart; whether `BypassSandbox` asks for approval under the owner's settings | **not tested** |
| Missing or doubled completion wakes in some versions | third-party reports, unverified: google-antigravity/antigravity-cli issues 2408 and 977 |
