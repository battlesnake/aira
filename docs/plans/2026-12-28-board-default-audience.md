# Message board: who gets a broadcast (AIRA-425)

## Problem

On 2026-12-28 an agent posted `aira msg post ... --project clops --channel handoff` without `--to`. The receiver, an
Antigravity session working in the clops checkout, was never told. Each part behaved as specified:

- `poll`, `wait` and the hook nudge return direct messages plus whatever matches a filter the session saved earlier with
  `aira msg subscribe`. The receiver had saved none, and nothing told it to.
- `post` reported success and did not say that nobody matched.
- clops has no `.aira/config`, so no command knew which project the receiver was in.

The class is "delivery depends on an agent remembering to declare something". A reminder in the guide does not close it.

## Design

One rule, decided in one place (`domain.BoardReader`), used by poll, wait, the nudge and the sender's audience count:

> An agent gets messages sent to it by name, plus broadcasts to every project it has been seen working in. Naming a scope
> with `subscribe` replaces the project part; `unsubscribe` turns it off.

**Observed, not declared.** Every poll carries the projects of the caller's directories. The daemon stores them in
`board_contacts (agent, project, first_seen, last_seen)`. What the board observed stays apart from what the agent chose
(`board_subscriptions`), so an observation can never overwrite a choice. Because the row is stored, a poll run later
from another directory, or over MCP without a directory, still agrees with the nudge. Projects add up when a session
moves between checkouts.

**Project name.** `app.BoardProject(dir)`: the slug in the `.aira/config` at the root of the checkout; without one, the
directory name of the repository's main worktree, so `~/tmp/clops-fix` (a linked worktree) is `clops`. A config above the
root is ignored, because it would rename every repository beneath it. `post` and the readers call the same
function. It reads files only: the hook has 250 ms in total. Outside a repository, or when the name is not a valid
label, there is no project.

**First contact.** The cursor of a new agent starts at 0, which would deliver up to 14 days of retained broadcasts,
closed ones included. The default therefore delivers a broadcast posted before the agent's first contact with that
project only if it is at most 72 hours older than that contact (a Friday evening handoff is there on Monday morning)
and was still open and unexpired at that contact. The bound hangs on the stored `first_seen`, so the nudge and a later
poll give the same answer. It does not apply to direct messages or to explicit subscriptions.

**Nudge in a second project.** The hook announces only what lies above its per-agent watermark, and the backlog of a
project the session has just entered can lie below it. The watermark file therefore also lists the projects the hook has
checked from. On the first check from a new one, its broadcasts count whatever their number, once. The daemon's answer
could have carried a "new contact" mark instead, but the hook has 250 ms, and a mark in an answer that arrives too late
is lost; the file is written only after the hook has the answer.

**Unsubscribe is a choice.** It used to delete the row, which is now the default state. It stores an "off" row instead.
A `subscribe` that names no scope returns to the default.

**Sender.** `post` returns `audience`, the number of agents active in the last 24 hours that receive the message, and a
`warning` when it is 0: an unknown `--to`, a known one that has been quiet, or a broadcast nobody matches. A post with no
recipient, project, channel or ticket is refused with `E_MSG_AUDIENCE_REQUIRED`. If the count fails, the post still
succeeds, `audience` is absent and the warning says so.

**Finding a peer.** `aira msg agents [--project P]` lists identities with their projects and last activity, taken from
rows the board already keeps plus `board_contacts`. `last_seen` is refreshed at most every 10 minutes and says when a
session last contacted the board. It does not say that the session is alive.

**MCP.** The server's directory is used only when the identity comes from the server's own environment, because then the
server belongs to that session. With a caller-supplied `agent` no directory is assumed. Identity is still never inferred
from a directory.

## Alternatives rejected

- *Add a project filter in the hook only* (the fix first proposed). The poll command that the nudge names would return
  nothing, and `wait`, MCP and the sender would still disagree.
- *Compute the default on each poll and store nothing.* Unsubscribe, the MCP path and the audience count need the row.
- *Write a default into `board_subscriptions`.* A row would then mean either a choice or an observation, and every
  reader of it would have to tell them apart.
- *Refuse a broadcast with no audience.* It is deliverable: a session that starts in the project later gets it.

## Known limits

- A session whose cursor has already moved past a broadcast does not get it when it later enters that project.
  `aira msg ls --project P` shows it.
- The first hook check from a new project scans at most 120 unread items. If more than that were already waiting, a
  backlog behind them is not announced. `poll` still returns it.
- A session that was already running when this is installed is told once more about unread broadcasts of its projects.
- A linked worktree whose repository does not commit `.aira/config` is named by the main worktree's directory, not by
  the slug.
- `board_contacts` is never pruned (nor is `board_cursors`): one row per session and project. Every post reads all of
  them, plus two queries per agent active in the last 24 hours. That is cheap at today's scale and needs a retention
  rule before session identities reach the tens of thousands.
- A name used with `--as` and the harness session name used by the hook are two agents to the board.
- `audience` counts recent contacts. A session that ended an hour ago is still counted.
- Schema version 4: a daemon older than this change refuses the database.

## Session-start check: not built

A message that arrives during a long turn waits for the turn to end, because every installer registers only `Stop`. The
Antigravity documentation (read 2026-12-28) gives a `SessionStart` hook the same input fields and an `injectSteps`
output, so that plugin would need a second `hooks.json` entry and one more output form in `hook-check`. For Claude Code
and Codex, the merge, prune and status code in `internal/install/board_hooks_json.go` handles `Stop` alone and would have
to be generalised over events. OpenCode has no confirmed equivalent. That is not a few lines per harness, and no shipped
harness version was checked, so it needs its own ticket. `SessionStart` alone would also not cover a message that arrives
in the middle of a turn.
