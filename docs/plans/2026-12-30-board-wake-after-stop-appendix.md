# Appendix to the board wake spec (AIRA-435): evidence

Back to the [spec](2026-12-30-board-wake-after-stop.md).

## A. Read-state probe (measured 2026-12-30, origin/master a36787e5)

Question: does a plain `aira msg poll`, the command the hook notice names, clear what the next notice and the next poll
report?

Method: a throwaway Go test against a real in-process daemon and SQLite store (the helpers of
`cmd/aira/msg_e2e_test.go`). To reproduce, save the code below as `cmd/aira/zz_readstate_probe_test.go` in a scratch
worktree and run `aira confine --name <unique> -- go test ./cmd/aira/ -run 'TestProbeReadState$' -v -count=1`. It
asserts nothing; it prints what the board does. PR 1a of the build turns it into a regression test with the opposite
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
| The hook's `session_id` equals the thread id | tested, section F |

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
| Behaviour with a permission prompt open, during compaction, or after a failed turn | tested, section F.6 |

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

## C. Checks made for revision 2 (2026-12-31)

### C.1 Which names are in use on this machine's board

Question: does any session the owner uses run under an assigned name (`AIRA_AGENT`, `AIRA_CONFINE_OWNER`), so that
waking only session-derived names (spec section 5.4) would leave it out?

Method: `aira msg agents --json` against the live daemon (read-only), names counted by prefix. The command returns the
50 most recently seen names and reports the total.

| Prefix | Names |
|---|---|
| `cc-` (Claude Code) | 22 |
| `codex-` | 13 |
| `agy-` | 7 |
| `oc-` (OpenCode) | 8 |
| anything else | 0 |

Total reported: 275; listed: 50, last seen between 19:17 and 21:58 UTC on 2026-12-30.

Limits: the other 225 names were not listed. A prefix shows the shape of a name, not how it was chosen. The decision
rule was not written before the query, so this is a check of a scope cut and not a premise measurement: had a recent
name been an assigned one, the cut would exclude a session in use and the address table of section E would be needed.

### C.2 Codex 0.180.0 hook source, by reading

Read in the researcher's copy of the `rust-v0.180.0` source (`core/src/hook_runtime.rs`,
`hooks/src/engine/command_runner.rs`; scratch, not part of this repository). Nothing here was run.

| Claim | Where |
|---|---|
| The `Stop` request carries `session_id: sess.session_id()`, not the thread id | `run_turn_stop_hooks` in `hook_runtime.rs` |
| Session id and thread id can differ: the `SessionEnd` path returns early when `sess.session_id() != SessionId::from(sess.thread_id())`, with the comment "A hosted child can share the root's session ID" | `run_session_end_hooks` |
| A `SessionEnd` hook event exists (as do `SessionStart` and `Interrupt`) | the event-name table in the same file |
| Hook commands are started as `<shell> -lc <command>`, on Unix in a new process session, from an empty environment into which the session's environment snapshot is replayed with "restricted names" filtered; which names are restricted was not read | `build_command` in `command_runner.rs` |

So "the hook's `session_id` is the thread id `codex queue` accepts" is the first measurement of spec section 6.1, in an
interactive session, before any code depends on it. Whether a Codex hook process sees `AIRA_AGENT` is not known.

### C.3 Branches in flight

`git diff --name-only origin/master...<branch>` for `feat/top-eta-tiers-mouse` and `feat/intel-explain-refs-text`,
filtered to the files this plan touches: the first changes `cmd/aira/main.go`, `internal/core/skill.go`,
`internal/daemon/server.go` and `internal/store/store.go`; the second `cmd/aira/main.go` and `internal/core/skill.go`.
Neither changes a board, message, hook-check or installer file.

## D. Plan review round 1: findings and what was done

Root-cause pass first. The three blockers share two design choices of revision 1, and both are removed, not guarded:

- **"Handed to the transport" was stored as "told", once, per message** (B-1, B-2). Now nothing is decided once: the
  wake is a function of the agent's current row (unread, last told, last woken, attempts since last read), and a wake
  consumes nothing. Deleted: `wake_seq`, the in-memory hourly budget, the "one unanswered wake" rule, the wake columns
  on every delivery row, the delivering form of `wait`.
- **A wake address was looked up by a name that child processes inherit** (B-3). Now aira wakes only the name derived
  from the session id a hook reported, so name and address cannot disagree. Deleted: the need for a binding table, a
  shared-name count, and any way of telling interactive from non-interactive runs.

| Finding | Class | Disposition |
|---|---|---|
| B-1 one lost hand-over silences a session | closed by design change | spec 5.3: state-based decision with T and N, asked on post, on waiter connect and on a 60 s tick; `woken_at` stored; `covered` became `waiting` with the next attempt time; the four requested tests are in 5.7. The stranded-budget and ignored-turn-end cases are closed by the same rule (5.2, 5.3) |
| B-2 the agent-run `wait` consumes unread messages | closed by design change | spec 5.4: one waiter behaviour, prints the fixed notice, moves nothing; requested test in 5.7 (lost hand-over) |
| B-3 wake address tied to the agent name | closed by design change (scope cut) | spec 5.4: session-derived names only; nested-harness test in 5.7. OpenCode: each instance lists its own sessions, `handed` only after the plugin reports success, two-instance test in 6.5 |
| 1 no keystroke route | no change needed | B7 |
| 2 Claude `/clear`, `/resume`, compaction, Esc | needs code | 6.3: first measurement with a stop rule; `SessionEnd` entry closes the old waiter |
| 3 `--wait` and `stop_hook_active` | needs code | 6.3: the `--wait` entry ignores the guard |
| 4 Codex id must be a UUID; measure from the daemon's environment; one run at a time | needs code | 5.4, 6.1 |
| 5 Codex run killed at the limit | needs code | 6.1: result `unknown`; 5.5 states the 5 s |
| 6 `agy` depends on the agent | text and code | section 1 says so; 6.2: `watcher_asks` on the agent's row, reset by a connecting waiter; the line carries the resolved name, which under 5.4 is the derived one |
| 7 off switch | needs code | 5.3: `board_meta`, survives restart, stops all four routes; per-session switch deferred |
| 8 `show` and scoped polls read a message without a receipt | closed by design change | 4.1: recorded by any non-peek response that carries the message to a recipient |
| 9 naming | text | `received`; open point 1 |
| 10 split PR 1 | plan | section 8: 1a, 1b |
| 11 split step 2; Codex and `agy` first | plan | section 8: 2a, 2b, 3 to 7 |
| 12 removals | closed by design change | as listed above; "newest waiter wins" |
| 13 crash window | text | 4.4 |
| 14 overlap | checked | C.3, section 8 |
| 15 premise correction | no change needed | appendix A stands |

One point where this revision differs from the reviewer's proposed fix: B-1 suggested counting attempts per item, and
B-3 a binding row per (harness, session id) with a shared-name refusal. The attempt count is kept per agent and reset
by a read instead (no per-message wake state, and a closed session collects N notices in total, not N per message).
The binding row is not built (section E).

## E. Alternatives rejected, with reasons

- **Better skill text** ("set up a periodic watcher"). It is the thing that already fails for `agy` and Codex, it
  cannot work in Codex at all, and it relies on the agent.
- **Typing the notice into the terminal.** Ruled out by the owner.
- **A periodic prompt in every harness** (cron, `/loop`, `schedule`). A model turn per tick per session, whether or not
  a message exists.
- **Decide each wake once, with an hourly budget** (revision 1). One lost hand-over then silenced the session for good.
- **A waiter that returns the messages** (revision 1). A background process would mark messages read that no model had
  seen, and peer text would become the wake content.
- **A table of wake addresses per name, with a "name shared by N sessions" refusal.** It only works if the daemon knows
  which sessions are alive and which runs are non-interactive. Looked at: a `SessionEnd` hook (misses a killed process
  and a reboot), the harness process id found by walking the hook's parents (a `codex app-server` holds many threads in
  one long-lived process), and a terminal on the harness's standard input. Each needs a per-harness measurement. Waking
  only session-derived names needs none of it and loses no session in use today (C.1). Revisit if assigned names come
  into use.
- **One timestamp for "told" and "woken".** Then a reply that arrives a minute after a turn-end notice would wait out
  T, which is the usual case of a session that asked a question and stopped. Two timestamps: `notified_at` stops a
  double notice, `woken_at` spaces unattended turns.
- **Keep the two-phase cursor and only flip the default.** Leaves four positions that mean nearly the same thing
  (delivered, committed, notified, received).
- **Derive "received" from the cursor position.** Wrong for broadcasts, whose audience depends on when a session
  entered a project; and it loses the time.
- **Push every harness from the daemon.** Claude Code has no documented way in from outside (the inbox socket's message
  format is not documented), OpenCode's needs the server password, `agy`'s needs a per-process token.
- **Let the waiter replace the turn-end hooks.** The turn-end check also registers a session in its projects and
  announces broadcasts; keeping it costs nothing now that both share `notified_seq`.
- **For `agy`:** a recurring `schedule` tick (a model turn per tick); `agy -p --conversation` (a second process with a
  split history, tested); `agentapi send-message` from a long-lived background command (works, tested, but it is
  documented for sidecars: deferred until the watcher proves insufficient).

## F. Build measurements and differences from the spec (2026-12-31)

All in throwaway sessions of the builder's own, in its own tmux server and against its own daemon and state directory.

### F.1 Codex CLI 0.180.0: passes, built

| Measured | Result |
|---|---|
| Is the hook's `session_id` what `codex queue --thread` accepts? | yes, interactive session |
| `codex queue` from a transient user unit without `PATH` or `TERM` | exit 0, 150 ms, peak 1.5 MB |
| Whole loop: idle session, `aira msg post --to codex-<uuid>` | `handed`; turn started after about 6 s, message read after 11 s, `done` after 16 s |

The loop used Codex's `workspace-write` sandbox with the AIRA state and runtime directories writable and network access
on. In a `read-only` sandbox the session is woken but its `aira msg poll` fails: `E_DAEMON_UNAVAILABLE`. That is the
state of any `aira` command in that sandbox, not of the wake.

### F.2 Differences from the spec

- **A notice counts as told when it is taken, and is taken back if it did not get out.** The spec records it after the
  answer was written. Taking it in the transaction of the decision keeps a turn-end hook and a waiter that ask at the
  same moment from both being given it. A failed or cut-off attempt returns `notified_*` to what it was.
- `board_cursors` also stores the reason of the last wake (`woken_reason`), so `aira msg show` can repeat it.
- An unscoped `aira msg wait` prints a JSON envelope when its output is not a terminal, like every other command.
- **While wakes are off, waiters stay connected and get no answer.** The spec ended them. Measured in `agy`: the end of
  the watcher alone starts a turn, so switching off would have woken every session once.
- **The `agy` line says "before you end your turn", not "then end your turn".** At a turn start it stands beside the
  user's prompt, and the first wording asks the agent to end the turn without doing the work.

### F.3 A run of one prompt must never get a waiter

The spec did not see this. Measured on 2026-12-31:

| Run | Result |
|---|---|
| `agy -p` 1.6.6, agent started a 90 s background command | the process waited 90 s for it, then ran a second turn |
| `claude -p` 2.1.358 with an `asyncRewake` waiter on `Stop` | printed its answer, then never exited (stopped after 60 s) |
| The same on `SessionStart` | never ran the prompt (stopped after 60 s) |

With a waiter in every session, each script that calls either would hang. The hook payload does not say which kind of
run it is. So the hook looks at the process that runs it: the nearest ancestor that is not a shell must have a terminal
as its standard input and no `-p`, `--print` or `--prompt` option. Anything else, including what cannot be read, gets no
waiter and is told at its next turn, as today. Checked against interactive runs, `-p` from a script, and `-p` typed in
a terminal, in both harnesses.

### F.4 Antigravity 1.6.6: passes, built

| Measured | Result |
|---|---|
| A watcher that ends after 2 h 5 min of waiting | the conversation wakes and answers |
| `BypassSandbox: true` | needed: without it neither `~/.local/state` nor `/run/user/<uid>` exists for the command |
| The turn that a finished watcher starts | runs `PreInvocation` with `invocationNum` 0, so the hook asks for the next watcher |
| Whole loop with the smallest model: first prompt, idle, post | the agent answered the prompt and started the watcher in the same turn; post `handed`; read within 5 s, `done` within 10 s, new watcher running |
| `agy -p` with the hook installed | exits as before (4 s) |

The watcher was started without an approval prompt in `auto` and in `accept-edits` mode, with this machine's own
permission settings; in the second, `sleep 25` did ask. Under settings that ask for `aira` commands every start asks.

### F.5 Claude Code 2.1.358: passes, built

| Measured | Result |
|---|---|
| `"timeout": 604800` on an `asyncRewake` hook | accepted |
| A waiter answered after 2 h 6 min idle | the turn started within 1 s |
| Esc, `/compact` | waiters stay |
| `/clear` | `SessionEnd` (reason `clear`) with the old id, then `SessionStart` with the new one; the old waiter stays, so `--end` is needed. With it, one waiter is left and a post to the old name answers `no wake channel` |
| `/resume` | `SessionEnd` (reason `resume`) with the old id |
| `/exit`, terminal closed | the waiter ends (`TERM` seen at `/exit`) |
| Claude Code killed with `KILL` | the waiter stays. It now looks once a minute whether its session is there, and ends |
| The turn that a waiter starts | its `Stop` has `stop_hook_active: true`, so the `--wait` entry ignores that field |
| Memory of 30 waiters | 80 MB together (proportional set size), 88 MB in their cgroup, daemon not counted |
| Whole loop, idle | `handed`; the notice was read within 5 s; the next waiter was running |
| Busy in a 30 s command, with an unsent draft | read after the command in the same turn; the draft was untouched |
| `claude -p` with the four entries installed | exits as before (3 s) |

A daemon restart does not end a waiter. An update that changes the daemon's protocol version does: the session then has
no waiter until its next turn ends.

### F.6 OpenCode 2.6.7: passes, built

Measured in the builder's own server with a mock model that only answers "ok", so that a session polls after the notice
is not shown here.

| Measured | Result |
|---|---|
| Can an instance tell its own sessions? | yes: an event names the session, `ctx.session.get` its directory and parent |
| `synthetic` after a failed turn | starts a turn |
| `synthetic` with a permission prompt open | queued; the prompt stays, the notice follows the tool result after the answer |
| `synthetic` during compaction | queued; a turn starts when compaction has ended |
| Whole loop, idle session | `pending`; a turn started within 18 s; `handed` one tick later |
| Whole loop, busy in a tool call | the notice followed the tool result in the same turn |
| Two directories | each session got only its own notice |
| `opencode run --standalone` with the plugin | exits as before (6 s) |

The ticks use standard input, not `--session` arguments, because they also carry the outcomes.

### F.7 What the board shows

- AIRA-436 was merged during the build and gave `aira msg agents` its `harness` and `unread` columns. They are kept as
  they are (`unread` counts messages, not receipts). This work adds `unread_direct`, `wake_via` and `last_wake`.
- One pass over the messages counts for all listed agents: 31 ms for 50 agents and 3,000 messages. Asking the notice
  counts of each agent in turn took 2.5 s, on the one connection that the daemon has to its database.
- A post that is refused without an attempt is counted as `not-woken` too, so that `aira install --status` shows how
  often a sender wrote to a session without a wake channel.

### F.8 Changes after build review round 1

- **A route into the session comes before a waiter** (section 5.4 had `waiter` first). The end of a background command
  starts no turn in Codex (appendix B), so a waiter there took the wake, was reported `handed`, and told nobody; with
  the printed recipe `wait && poll` the message was even marked received. The order of the routes is now Codex,
  OpenCode plugin, waiter. An unscoped wait under the name of a Codex session, or of an OpenCode session that a plugin
  lists, is refused, because passed over silently it would hold up a turn until its timeout; a waiter that connected
  before the plugin listed its session ends silently. The recipe no longer chains the poll.
- **`codex queue` runs are not limited to one at a time.** A run takes 150 ms and 1.5 MB (F.1), ends after at most 5 s,
  and one session gets at most one in 10 minutes. The lock made a second post wait for the next tick, and `aira msg
  show` could take it from a real attempt.
- **`watcher_asks` returns to 0 when a watcher has woken its session**, not when one connects. A watcher that ends early
  starts a turn by ending, so counting from its connection could go round without a message.
- **The tick asks only about Codex sessions that have something unread**, not about every Codex name ever seen.
- **An install from a shell without `codex` on its `PATH` keeps the earlier record.**
- **The Claude waiter entries carry `"async": true` beside `"asyncRewake": true`**, so that a version that knows only the
  first does not hold up a session start or a turn end for 7 days. Measured on 2.1.358 with both fields: a `Stop` hook
  that ended with exit code 2 after 12 s started a turn in the idle session. No older version was tried.

### F.9 Only a direct message starts a turn (AIRA-445, 2026-12-31)

Seen on the live board on the day of the release: an idle Claude Code session was woken by one `done` on its own `--all`
post, and an earlier turn end was continued for an `ack`. Neither was a fault in a route. Section 5.1 put `nack` and
`done` in the wake set, and section 5.2 gave a turn end the same question as a turn start ("is anything unread new?").
A post to 134 sessions could so start one unattended turn for each answer, and each read reset the limit of three.

Now there is one rule, `domain.WakeState.StartsTurn`, for a wake and for a notice that continues an ended turn: an
unread direct message. The daemon learns from the hook (`turn_end`) which kind of answer it gives. This deletes the
receipt half of the wake query, of the tick query and of the receipt handler.

A turn end alone told broadcasts and receipts in Claude Code, Codex and OpenCode; only `agy` had a check at a turn
start. Without a new check they would have been told to nobody, so each now has one at the user's prompt. Measured with
the real programs, a mock model that logs each request, and a private daemon:

| Case | Claude Code 2.1.358 (`-p`) | Codex 0.180.0 (`exec`) | OpenCode 2.6.7 (server) |
|---|---|---|---|
| `done` while stopped, then a prompt | notice beside the prompt | the same | the same, before the prompt |
| `done` during the turn | 1 model request: the turn ends | the same | the same |
| the prompt after that | notice beside the prompt | the same | the same |
| Direct message during the turn | 2 requests: the turn goes on with the notice | the same | the same |
| `done` while idle for 35 s | not run | not run | no request |

- Claude Code and Codex: a `UserPromptSubmit` command hook whose `additionalContext` is the notice. Its payload names a
  subagent in `agent_id`; in Codex such a prompt has the root's session id, so a check there is skipped.
- OpenCode: the plugin's `prompt` hook adds the notice with `synthetic(..., resume: false)`, which starts no turn.
