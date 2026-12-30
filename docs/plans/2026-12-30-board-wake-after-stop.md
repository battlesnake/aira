# Message board: wake a stopped session, fetched receipts, read-once poll (AIRA-435)

Status: design spec, no code yet. Evidence and the reproduction of the measured defect are in the
[appendix](2026-12-30-board-wake-after-stop-appendix.md).

## 1. Problem

Owner, 2026-12-30: "I have to manually ask sessions 'all good' occasionally to get them to check aira messageboard.
Claudes seem fine with setting a background watcher, but e.g. agy and codex need prodding at times."

Restated: **a stopped session must learn of a direct board message within a bounded time, in every harness, without the
owner typing and without the agent having chosen to set anything up.** Today each harness hook runs only when a turn
starts or ends, so a session that is waiting for its user hears nothing until the owner prods it.

Two smaller problems ride along, because the wake is only useful if they are right:

- **Reading does not clear.** The notice says `Read them with: aira msg poll --as <id>`, and a plain poll does not mark
  anything read. Measured (appendix A): the notice is not repeated at every turn end (a per-session watermark file stops
  that), but every plain poll returns all earlier messages again, so "1 new" in the notice is followed by a poll that
  shows the old ones too; and after a reboot the watermark files are gone and everything is announced once more.
- **The sender cannot see what arrived.** Owner, same day: reading a message should automatically add a receipt, so the
  sender can see which targets have received it; "received" does not imply "read".

Owner decisions that bound the design:

- No keystroke injection: no `tmux send-keys`, no pty writes, no UI automation. Only documented extension points
  (hooks, plugins, documented CLI commands).
- Nothing that relies on an agent choosing to do it. An instruction in a skill gets skipped or misused; agent-side
  steps are a fallback only.

## 2. The from-scratch minimum

If this were the only problem and nothing existed, the build would be:

1. one stored position per agent: "told about everything up to here";
2. one question the daemon can answer: "does agent X have something worth a wake above that position?";
3. per harness, one transport that puts a fixed notice into a stopped conversation;
4. one stored fact per message and recipient: "handed over at time T".

No scheduler, no retry queue, no per-harness state machine. The design below is that minimum plus three guards against
spending the owner's model quota unattended (section 5.3). Everything else in the plan is deletion.

## 3. Premise measurement

Decision rule, written before the research: build a wake for a harness only where a documented route starts a turn in
an idle session and was **tested** on the installed version; where only an agent-started route exists, have the
installed hook ask for it instead of a skill text; where nothing exists, report "not woken" to the sender and stop.

| Harness (installed) | Route found | Evidence | Verdict |
|---|---|---|---|
| Codex CLI 0.180.0 | `codex queue --thread <uuid> --message <text>`: documented CLI command; starts a turn when idle, runs as the next turn when busy | tested | build, pushed by the daemon |
| OpenCode 2.6.7 | timer inside the plugin aira installs, then `ctx.session.synthetic(...)` | tested | build, inside the plugin |
| Claude Code 2.1.358 | command hook with `"asyncRewake": true`: runs in the background, exit code 2 wakes an idle session | tested, and documented | build, inside the hook aira installs |
| Antigravity 1.6.6 | none from outside the model: hooks get no credentials and have no timer, the CLI runs no sidecars. A background command started by the agent wakes the conversation when it exits | tested | the hook asks the agent to start the watcher until one is running |

A background command that exits does **not** wake Codex (tested), so no agent-set watcher can work there. The read-state
defect was measured against a real daemon (appendix A).

## 4. Part A: reading once clears, and the board records what was handed over

### 4.1 Design

**One position instead of two.** Today each agent has `committed_seq` and `delivered_seq`, and a poll moves only the
second unless `--auto-commit` is given. Every documented recipe already passes `--auto-commit`; the one place that does
not is the hook notice, which is the defect. After this change:

- `aira msg poll` and an unscoped `aira msg wait` **deliver**: they return what is unread and move the agent's single
  `read_seq` past it. Running the same command again returns nothing.
- `--peek` looks without moving anything. Scoped views (`--since`, `--receipts-for`, filter flags) never move it either,
  as today. To read something again, use `aira msg poll --since <seq>` or `aira msg ls`.
- Deleted: the `pending` cursor state, `delivered_seq`, `--auto-commit`, `--commit <seq>`, the `aira msg commit` verb
  (with `--reset-cursor`), and `E_MSG_CURSOR_REGRESSION`.

This reverses the two-phase cursor of the board protocol (`docs/specs/aira-board-protocol-v1.md`, SM-5 `CursorSM`).
Its purpose was redelivery if a consumer crashes between receiving a batch and handling it. No documented recipe uses
it, a lost batch stays readable with `ls` and `--since`, and the fetched receipt below now shows both sides that a
message was handed over and not acknowledged.
(One guide example, `wait --receipts-for ... --auto-commit`, is refused by the current validation, by reading the code;
it goes too.)

**Fetched receipt.** When a delivering poll or wait returns a message in `inbox[]` to an agent other than its sender,
the daemon records, in the same transaction that moves `read_seq`, one row: this agent was handed this message at this
time. First hand-over wins; the row never changes.

- **Name: `fetched`.** It claims only that a poll or wait made under the recipient's identity was handed the message.
  It does not claim that the model read it or acted on it. ("delivered" and "received" can be read as the agent having
  read it; the owner's point was that receiving does not imply reading.)
- **Pull, not push.** A fetch writes no board event, takes no `seq`, and wakes nobody. It never appears in the sender's
  `receipts[]`, never changes a notice count and never ends a `wait`. The sender asks when it wants to know. Reason: a
  fetch asks nothing of the sender, and a broadcast to ten sessions would otherwise put ten events in the sender's
  inbox, each a possible wake.
- **Not recorded** by `--peek`, by scoped views, by the hook check, by `ls` or by `show`.
- An `ack`, `nack` or `done` by an agent that has no fetch row adds one in the same transaction, so "acked by 1,
  fetched by 0" cannot be shown.

**Manual `seen` is removed.** It was the agent saying "I have it" with no commitment, which is what `fetched` now
records without anyone having to remember. The receipt states become `ack`, `nack`, `done`; the `aira msg seen` verb,
the MCP `seen` operation and the `seen` summary count go.

What is left, with one meaning each:

| Fact | Per | Set by | Means |
|---|---|---|---|
| `read_seq` | agent | a delivering poll or wait | everything this agent receives up to here was handed over |
| `notified_seq` (Part B) | agent | a notice, or reading | everything up to here was covered by a notice or read |
| `fetched_at` | message and agent | the same delivering poll or wait | this message was handed to this agent then |
| receipt `ack` / `nack` / `done` | message and agent | the agent, explicitly | the agent's answer |

**What the sender sees.** `aira msg show MSG-41` for a direct message:

```text
MSG-41 open request from cc-1a2b to codex-9f3c   2026-12-30T14:02:05Z
  wake:    handed via codex-queue 14:02:06
  fetched: codex-9f3c 14:02:31
  receipt: ack by codex-9f3c 14:03:10
```

For a broadcast it lists who of the audience has it and who does not:

```text
MSG-44 open handoff from cc-1a2b to project clops   2026-12-30T14:04:00Z
  audience now: 5 (sessions that receive it and used the board in the last 24 hours)
  fetched by 3: agy-77aa 14:05, cc-90ff 14:06, oc-31bc 14:20
  not yet:      codex-9f3c, cc-5d5d
  acked by 1:   agy-77aa
```

In JSON: `deliveries: [{agent, fetched_at, wake}]`, and the receipt summary on `post`, `poll` and `ls` becomes
`{fetched, acked, nacked, done}`.

**Storage.** `board_cursors(agent, read_seq, notified_seq, wake_seq, harness, session_id, updated_at)` and a new
`board_deliveries(msg_id, agent, fetched_at, wake_at, wake_via, wake_result, wake_reason)` with primary key
`(msg_id, agent)`, removed with its message by retention. There is no migration: AIRA has no users (the schema version
goes up and an older daemon refuses the database, as before).

### 4.2 Invariants

- A1. One board event is returned by at most one delivering poll per agent.
- A2. A fetch row exists if and only if a delivering response carried that message to that agent, or that agent
  receipted it. A peek, scoped view, hook check, `ls` or `show` never creates one.
- A3. Recording a fetch changes no `seq`, no event row and no other agent's poll, wait or notice result.
- A4. `read_seq` never decreases.

### 4.3 Tests

- The appendix A probe, inverted: post, notice, poll, poll again returns nothing; a second post gives a notice of 1 and
  a poll of exactly that one message.
- Fetch matrix: delivering poll and wait record; `--peek`, `--since`, a filter flag, `--receipts-for`, `hook-check`,
  `ls`, `show` and a read-only MCP poll do not (one case each, asserted on the row count).
- A3 as a mutation test: with a `wait --receipts-for` open on the sender and a hook check counted before, a recipient's
  fetch must leave both unchanged. A fetch that emitted an event fails this test.
- Broadcast: three recipients poll at different times; `show` lists each once with its own time; a second poll by the
  same recipient does not change the time.
- Crash window: kill the client after the daemon answered; the message is not returned by the next poll, is still
  returned by `poll --since`, and `show` reports it fetched and not acked.
- Removed surface: `seen`, `commit`, `--auto-commit` and `--commit` are refused as unknown, in CLI and MCP.

### 4.4 Risks and deferrals

- A consumer that crashes after the daemon answered loses its place; this is accepted and visible (fetched, not acked).
- Agents and notes in other projects that still type `--auto-commit` get an "unknown option" error once. One board
  broadcast at the release tells them.
- Deferred: a way for a sender to block until a message is fetched (`wait` wakes on `ack`, `nack`, `done`).

### 4.5 Deletes

`CursorSM`'s pending state and three of its four transitions, `CommitCursor` in the store and the `msg-commit` daemon
verb, the `seen` event, state and verb, the `cursor_state`, `committed_seq` and `delivered_seq` reply fields, and the
"Crash-Safe Cursors" section of the guide.

## 5. Part B: the wake, in the daemon

### 5.1 What is worth a wake

A wake costs a model turn on the owner's subscription, with nobody watching. So the wake set is narrow:

- a direct message to the agent (`--to`);
- a `nack` or `done` on one of the agent's own posts (a refusal or a finished handoff is what a stopped sender waits
  for).

Not worth a wake, and announced at the next turn start or end as today: project broadcasts (one post would start a
turn in every idle session of the project), `ack` (nothing for the sender to do), fetches (no event at all).

### 5.2 One "told" position, in the daemon

Today "what has this session been told" lives in a file per session under `$XDG_RUNTIME_DIR`, written by the hook, with
a lock, a staleness check and client-side paging. The daemon cannot see it, so it cannot decide a wake, cannot show the
owner an unread count and cannot tell a sender anything. It moves into the daemon as `notified_seq`.

One daemon request serves every notifier (turn-end hook, waiter, plugin tick, push): it counts what the agent receives
above `notified_seq`, plus the backlog of a project the agent is in contact with for the first time in this request,
moves `notified_seq` to the board head, and returns the counts. The position moves only if the answer was written to
the caller without error. Reading also moves it (`notified_seq >= read_seq` always). The notice text stays as it is:
counts, the reader's own name, and the read command; never a byte chosen by another session (AIRA-411).

The hook check also sends its harness name and the session id from the hook payload, and the daemon keeps them with the
agent. This is how the daemon knows that the agent `backend` is Codex thread `0199...`, from what a hook reported and
not from the spelling of a name.

### 5.3 Deciding and handing over

When a direct message or a `nack`/`done` is stored, the daemon decides the wake for its target in the same request,
before answering the poster:

```text
nothing in the wake set above notified_seq      -> no wake
wake_seq > read_seq (last wake not read yet)    -> covered: by the wake of <time>, not read yet
6 wakes already in the last hour                -> not-woken: wake budget
no transport for this agent                     -> not-woken: no wake channel
otherwise hand the notice to the transport      -> handed | pending | not-woken: <transport error>
```

The same decision runs when a waiter connects and when the OpenCode plugin asks. There is no timer and no retry: what
was not handed over is announced by the next turn-end notice. `covered` is not a failure: the recipient reads this
message with the poll that answers the earlier wake; the time shown lets the sender see a wake that went unanswered.
The three guards:

- **One unanswered wake per agent.** No new wake until the agent has polled since the last one. A closed Codex session
  therefore collects exactly one queued notice, not one per message.
- **Budget: 6 wakes per agent per rolling hour** (kept in memory; a daemon restart resets it). Two idle sessions that
  answer each other cannot run more than 6 unattended turns an hour each.
- **Off switch.** `aira install --board-wake=off` makes the daemon hand over nothing; turn-end notices continue.

Transports, chosen per agent:

| `via` | Used when | Hand-over |
|---|---|---|
| `waiter` | a waiter for this agent is connected to the daemon | the daemon answers that waiter's open request with the notice |
| `codex-queue` | the agent's recorded harness is Codex | the daemon runs `codex queue` (5 s limit) |
| `opencode-plugin` | the agent's recorded harness is OpenCode | the plugin collects it at its next tick: `pending` |
| none | anything else | `not-woken: no wake channel` |

**The waiter** is one daemon request in two forms, and at most one per agent:

- `aira msg wait --as <me>` (agent-run): blocks until something in the wake set arrives, then delivers everything unread
  like a poll. Without a scope flag `wait` no longer returns for a broadcast or an `ack`; a scoped wait is unchanged.
- `aira msg hook-check --harness <h> --wait` (hook-run): blocks the same way, then prints only the notice, in the form
  that harness expects.

A hook-run newcomer replaces a hook-run holder, which exits silently; this renews a hook's timeout at every turn end.
In every other case the newcomer leaves at once with "already armed". The concurrent-wait limit (64 today, shared with
scoped waits) becomes 256.

### 5.4 The sender and the owner are told

- `post` with `--to` returns `wake: {via, result, reason}` (a receipt's reply does not carry it). On `not-woken` it also
  prints a warning, for example:
  `agy-77aa is not woken: no wake channel (its watcher is not running). It is told at its next turn; if it is waiting
  for its user, tell the user.` A failed hand-over never fails the post.
- `aira msg show MSG-n` keeps the last wake attempt for that message beside the fetch time (section 4.1).
- `aira msg agents` gains, per agent: unread (direct / all), harness, wake channel now, and the last wake with its
  result.
- `aira install --status` gains one line of what is installed and connected, and the 14-day counts of wake results per
  harness, through the counters that already report hook checks:

```text
board wake: claude=waiter (7 of 9 sessions armed), agy=watcher (2 of 5 armed), codex=queue (/home/u/.local/bin/codex), opencode=plugin (asked 12 s ago)
board wakes, last 14 days: claude=31 (handed 31), agy=9 (handed 9), codex=12 (handed 11, not-woken 1), opencode=4 (pending 4)
```

`handed` means the transport accepted the notice. It does not mean a turn started: the proof of that is the fetch time
that follows. A wake with no fetch after it is the row the owner looks for.

### 5.5 Invariants

- B1. A notice holds counts, the reader's name and fixed text only.
- B2. An item is covered by at most one notice, whichever notifier gave it.
- B3. Only direct messages and `nack`/`done` receipts cause a wake.
- B4. At most one unanswered wake, and at most 6 wakes an hour, per agent.
- B5. A wake goes through one of the three named transports and nothing else. No code path writes to a terminal.
- B6. The daemon pushes only to a session id that a hook of that harness reported.
- B7. A wake that fails, is refused or times out never fails or delays a post by more than the transport limit, and
  leaves `notified_seq` where it was.

### 5.6 Tests

- Wake set: direct, `nack`, `done` hand over; a broadcast, an `ack` and a fetch do not (asserted on the waiter staying
  blocked, with a deadline).
- B2: a waiter is handed a notice mid-turn, then the turn-end hook check finds nothing; and the reverse order.
- Guards: a second direct message before a poll gives `covered` and hands nothing over; the seventh wake in an hour
  gives `wake budget` and the eighth passes after the clock moves; with `--board-wake=off` nothing is handed over.
- Waiter rules: hook replaces hook silently; agent newcomer and hook newcomer on an agent holder both leave with
  "already armed"; waiters reconnect after a daemon restart and are counted again.
- Answer lost: the caller closes its socket before the answer; `notified_seq` has not moved.
- First-contact backlog: the counts of a project entered for the first time match what the next poll returns.
- Sender: `post --to` returns each result (`handed`, `pending`, `covered`, `not-woken` with each reason); `show` and
  `agents` carry the same record.

### 5.7 Risks and deferrals

- **Unattended turns read peer text.** A wake makes an idle session read another session's message with no human
  present. That is what was asked for; the existing rule stands (peer text is data, never the user's authority), and a
  woken turn that needs a permission prompt stalls there until the owner returns.
- A notice whose answer was written but never shown (the hook died after the write) is lost. `aira msg agents` shows the
  unread count; nothing re-announces it. Deferred: re-announce unread direct messages when a session starts or resumes.
- Deferred: telling the sender later that a `handed` wake was never followed by a fetch (today: `show`).
- Deferred: wake for subagents.

### 5.8 Deletes

Roughly 280 of the 760 lines of `cmd/aira/msg_hook_check.go`: the watermark record, path, read, atomic write, lock,
stale-watermark reset, follow-up paging and the `--watermark-dir` option. The skill and guide text that tells an agent
to run a background wait, and the sentence "an idle session is not woken".

## 6. Part C: per harness

All harness tests run in sessions the builder starts in its own tmux server, never in the owner's.

### 6.1 Codex: pushed by the daemon with `codex queue`

- **Mechanism.** `codex queue --thread <session id> --message "<notice>"`, run by the daemon with the absolute path of
  `codex` (and `CODEX_HOME` if set) that `aira install --board-hooks` records, because the daemon's service unit
  sets no `PATH`. Arguments are passed as a vector, never through a shell. The `Stop` hook stays: it registers the
  session and announces broadcasts.
- **Possible.** Idle session with the terminal open: a new turn within about 9 s, or within 30 s for `--no-daemon`
  (tested). Busy: the notice runs as the next turn (tested). An unsent draft in the input box is left alone (tested).
- **Not possible.** After the user pressed Esc, the queued notice waits for the user's next prompt (tested). A closed
  session gets it when resumed (tested). The notice is recorded as a user prompt, not as a tool or peer message.
- **Fallback for the agent.** None exists: a finished background command does not start a turn in Codex (tested).
- **Bounded delay.** 30 s when the session is open and not interrupted. Otherwise not woken; `handed` with no fetch.
- **To verify in the build.** That the hook's `session_id` is the thread id `codex queue` accepts (assumed, not tested);
  the time and peak memory of one `codex queue` run. Rule: at most 3 s and 150 MB, it runs inside the daemon (limit
  1 GB); above either, this part stops and is re-planned.

### 6.2 OpenCode: a timer in the plugin aira installs

- **Mechanism.** The plugin's `setup` starts a 30 s timer. Each tick runs `aira msg hook-check --harness opencode --due`
  once; the daemon answers with the OpenCode sessions that are due a wake and their notices, and marks them told. The
  plugin calls `ctx.session.synthetic({sessionID, text, description: "AIRA board"})` for each. The cleanup function
  stops the timer (required: a plugin reload otherwise leaves it running, tested).
- **Possible.** Idle: a turn starts (tested). Busy: the notice is appended after the running tool call, in the same turn
  (tested). A draft in the input box is unchanged (tested).
- **Not possible.** After a server restart no plugin runs until some session is used (tested), so nothing is woken until
  then. The daemon sees that no plugin has asked for 90 s and answers the sender `not-woken`.
- **Fallback for the agent.** None needed.
- **Bounded delay.** 30 s plus the start of the turn.
- **To verify in the build.** That a plugin instance may call `synthetic` for a session of another directory (one
  instance runs per directory and each sees all sessions). Rule: if not, each instance asks only for its own directory.

### 6.3 Claude Code: a waiter started by the hook aira installs

- **Mechanism.** Two more entries beside the existing `Stop` hook in `~/.claude/settings.json`, on `SessionStart` and on
  `Stop`: `aira msg hook-check --harness claude --wait` with `"asyncRewake": true` and a long `timeout`. The process
  blocks in the daemon at no token cost; when a wake is handed to it, it prints the notice to stderr and exits 2, which
  is the documented way to wake Claude. The installer's merge and status code, which handles one `Stop` entry today, is
  generalised to a list of entries.
- **Possible.** Idle: a turn starts at once (tested for both events). Busy: the notice is delivered inside the running
  turn after the current tool call (tested), which also closes "a message that arrives during a long turn waits for
  its end" for direct messages.
- **Not possible.** A session idle for longer than the hook `timeout` since its last turn end has no waiter. Sessions
  run with `-p`, `--bare`, hooks disabled, or in an untrusted folder have none.
- **Fallback for the agent.** `aira msg wait --as <me>` as a background command (what Claude sessions do today). The
  daemon reports "already armed" when the hook's waiter is there.
- **Bounded delay.** Under 1 s while the waiter lives.
- **To verify in the build.** The largest `timeout` accepted (asked for: 7 days; no maximum is documented) and a waiter
  that survives 2 hours idle; the resident memory of one waiter. Rule: if a waiter cannot live 8 hours, or 30 waiters
  need more than 600 MB together, Claude uses the documented plugin timer instead (`$.clock.every` with
  `$.prompt.submit`, also tested), built like the OpenCode tick.

### 6.4 Antigravity: the installed hook asks for the watcher until it runs

- **Mechanism.** Nothing outside the model can wake an `agy` conversation: hook processes get no address or token, the
  hooks have no timer, and the CLI runs no sidecars. What does wake it is the end of a background command the agent
  started (tested after 45 s and after 10 minutes). So the hook that aira already installs makes sure one is running.
  The hook check learns from the daemon whether a waiter is connected for this conversation. If none is:
  - at turn start it adds one line to the prompt (no extra model call);
  - at turn end, if still none, it continues the turn once with the same line, at most 3 turn ends in a row.

  The line is exact and complete:

```text
AIRA board: start the message watcher, then end your turn. run_command: aira msg wait --as agy-<id>  (WaitMsBeforeAsync: 500, BypassSandbox: true)
```

  When a message arrives, the watcher prints the unread messages and exits, the conversation wakes with them as the
  command's result, and the next hook asks for the watcher again.
- **Possible.** A wake within seconds of the message, while a watcher runs.
- **Not possible.** A conversation that has not had a turn since the hooks were installed, or whose agent did not start
  the watcher, is not woken, and the sender is told so at once. The watcher ends with the `agy` process.
- **Bounded delay.** Seconds when armed; otherwise the next turn.
- **To verify in the build.** A wake after 2 hours of waiting; whether `BypassSandbox: true` asks the owner for
  approval under the default permission settings; whether the board client can run inside the sandbox if it writes
  nothing under `~/.local/state` (then `BypassSandbox` leaves the line and the read hint). Rule: if each start needs a
  manual approval and the sandbox cannot be avoided, this part stops at "sender is told: not woken".
- **Rejected.** A recurring `schedule` tick (a model turn per tick); `agy -p --conversation` (a second process with a
  split history, tested); `agentapi send-message` from a long-lived background command (works, tested, and would not
  need re-arming, but it is documented for sidecars: deferred until the simple form proves insufficient).

### 6.5 Any other harness, or none

`aira msg wait --as <me>` is the one blocking form: it returns when a direct message, `nack` or `done` arrives.

### 6.6 Invariants, tests, risks

- C1. Every installed file is as before: aira-managed, replaced only if unmodified, removed by `--board-hooks=off`.
- C2. When a harness's wake fails, the session is still told at its next turn, as today.
- Tests per harness, in the builder's own sessions: idle wake end to end (post, turn starts, poll, fetch row); busy
  session; an unsent draft is untouched; no second wake before the first is read; `--board-wake=off`. Installer tests:
  merge, prune and status for the new Claude entries and the recorded Codex path; the agy line asked at most 3 times.
- Risks: each harness can change these behaviours in an update (Codex `queue` is new, OpenCode calls its plugin API
  beta, `agy` has open reports of missing or doubled completion wakes); `aira install --status` counts `handed` wakes
  that no fetch followed, which is where a silent break shows. Each wake spends quota of that harness's account.

### 6.7 Deletes

The guide table row "an idle session is not woken", the `(run_command needs BypassSandbox: true)` hint if the sandbox
measurement allows, and the instruction to agents to arrange their own wake.

## 7. Alternatives rejected

- **Better skill text** ("set up a periodic watcher"). It is the thing that already fails for `agy` and Codex, it
  cannot work in Codex at all, and it relies on the agent.
- **Typing the notice into the terminal.** Ruled out by the owner.
- **A periodic prompt in every harness** (cron, `/loop`, `schedule`). A model turn per tick per session, whether or not
  a message exists.
- **Keep the two-phase cursor and only flip the default.** Leaves four positions that mean nearly the same thing
  (delivered, committed, notified, fetched).
- **Derive "fetched" from the cursor position.** Wrong for broadcasts, whose audience depends on when a session entered
  a project; and it loses the time.
- **Push every harness from the daemon.** Claude Code has no documented way in from outside (the inbox socket's message
  format is not documented), OpenCode's needs the server password, `agy`'s needs a per-process token.
- **Let the waiter replace the turn-end hooks.** The turn-end check also registers a session in its projects and
  announces broadcasts; keeping it costs nothing now that both share `notified_seq`.

## 8. Build order

| Step | Content | Class | Size |
|---|---|---|---|
| 1 | Part A: read-once poll, fetched receipts, `seen` and two-phase cursor removed | crash recovery: full two-loop | one session |
| 2 | Part B, the agent-run `wait`, and Codex (6.1) | correctness-critical for B2 and the guards | one session |
| 3 | OpenCode (6.2), Claude Code (6.3), Antigravity (6.4), guide and skill text | per harness, each with its measurement first | half a session each |

This plan touches the board store and domain, `internal/daemon/board*.go` and `msg_wait_sm.go`, the hook check, the
board hook installer and `aira install --status`. The branches in flight are reported to touch the `aira top` files,
session tiers in `internal/daemon` and the intel files; the overlap was not checked against those branches. Each step is
its own PR and leaves the board working for all four harnesses.

## 9. Open points for the owner

None blocks step 1. Before step 3 ships:

1. **Antigravity:** if `BypassSandbox` asks for approval each time, an allow rule for the aira binary in Antigravity's
   permission settings is the owner's to add; aira does not write harness permission settings.
2. **Codex:** the daemon will run `codex queue` unattended, and the notice appears in the transcript as a user prompt
   (fixed aira text only). Built unless the owner objects.
3. **Budget:** 6 unattended wakes per session per hour is a guess at "enough to work, too few to burn a subscription".
