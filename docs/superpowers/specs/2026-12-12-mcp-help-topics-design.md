# MCP instructions carry only the critical rules; the rest is `aira help <topic>` (AIRA-387)

Status: plan, round 0, for plan review (Codex) and the Fable plan gate. AIRA-387, milestone
v0.51, unheld (it unblocks another project: fastest-ee's prose-reduction programme, package P11).
Class: agent-workflow and user-facing text; not admission, ID or lease work. Code references:
master `b40326c3` (= tag v0.50).

## Summary for the owner

The text aira's MCP server sends at connect time lands in every Claude Code agent on this box,
including agent types that have no aira tool. Today it is 3,377 bytes and two thirds of it is
ticket, hold, milestone and `--priority` detail most agents never use. After this change it is
about 1,460 bytes (a test caps it at 1,536): five numbered rules that protect other sessions
(confine heavy commands, how to stop a job, never touch the slice, read the trailer and its
hint, ticket readiness and holds, `unevaluated` is not a pass), then one line naming
`aira help <topic>` for everything else. Each topic prints one section of the existing agent
guide, so the guide, the skill, `aira help <topic>` and the MCP text come from one table and
cannot drift. Nothing is deleted from the guide; paragraphs are regrouped under topic headings.

## Owner decision and premise

Owner, 2026-12-12 (fastest-ee `review/OWNER.md` item 6, P11 refinement): the MCP instructions
carry only critical, commonly needed rules and name `--help-<topic>`-style commands for the rest.
This reverses the "same text on every face, MCP included" parts of AIRA-249 and AIRA-340 for the
MCP face only; the confine verb help, skill and guide keep the full text.

Decision rule, written before measuring: build if the bytes `aira mcp` returns in `initialize`
exceed 1.5 KiB; stop if they are already at or under it. Measured 3,377 bytes, so build.
The fastest-ee review's alternative (critic of D-C1: add `aira` to fastest-ee's
`disabledMcpServers`, no aira change) was not chosen by the owner; it remains available and is
independent of this spec.

## 1. Inventory (measured 2026-12-12)

Measured by building `cmd/aira` at `b40326c3` and by running the installed
`~/.local/bin/aira`, sending `initialize` and `tools/list` over stdio (script
`~/tmp/aira-help-p11/measure.py`, not committed). Both binaries return the identical text.

| Text | Bytes | Source | Reaches |
|---|---|---|---|
| MCP `instructions` | 3,377 (3,367 chars) | `cmd/aira/mcp.go:27-31` const `mcpServerInstructions`, which embeds `core.ConfinePrioritySummary` (`internal/core/skill.go:320`) and `core.ConfineSmallLaneSummary` (`skill.go:329`); sent at `mcp.go:477` | Every Claude Code session and sub-agent whose user config registers the server (`claude mcp add aira --scope user`), including types with a `tools:` allowlist and `mcpServers: []`. Reported by the fastest-ee review (out/D.md section 3, probes A1, A8): 3,268 of 3,291 sub-agents in 15 days. Not re-run here (no model calls in this dispatch). |
| MCP tool names | 39 tools, 504 B of names (972 chars with the `mcp__aira__` prefix, as reported) | `newMCPServer`, `mcp.go:111-135`, from dispatch descriptors | Only agents with ToolSearch (deferred list, names only): 973 of 3,291 in the window (reported). |
| MCP tool descriptions | 1,976 B; full `tools/list` 36,081 B (schemas 29,080 B) | `makeToolBinding`, `mcp.go:137-273` | Only when an agent selects the tool. |
| Skill listing line | 161 B generated, 169 B installed (stale) | SKILL.md frontmatter, `skill.go:338` | Agents with the Skill tool (opus55, workflow-subagent, general-purpose, main sessions). |
| Skill body / agent guide | SKILL.md 118,295 B; guide 118,078 B (91,215 B prose + 26,619 B Actions) | `renderMarkdownBody`, `skill.go:347-442`; installed by `aira skill install <dir>` (`cmd/aira/skill.go:47`) | Only on Skill invocation. The installed copy (`~/.claude/skills/aira/SKILL.md`, 135,285 B, 2026-08-24) is stale. |
| `aira confine --help` | 4,055 B | help table, `verb_help.go:99-129`, `main.go:1578` | On demand. |

`aira install` itself writes no skill and no MCP registration (verified: no reference in
`internal/install/`). Codex (`~/.codex/config.toml`), Gemini CLI (`~/.gemini/settings.json`),
agy (`~/.gemini/antigravity-cli/mcp/`: codex, kichad) and opencode (`opencode.json`) register no
aira MCP server: they never receive this text.

## 2. The critical set (stays in every agent's context)

Proposed text, 1,458 bytes (measured with `wc -c`; final wording may move a few bytes):

```text
AIRA coordinates memory and jobs for every agent on this machine. These rules protect all sessions; the rest is on demand.

1. Run memory-heavy shell commands (builds, test suites, data loads, dev servers, long jobs) as `aira confine -- <cmd>`, so a runaway dies in its own capped scope instead of OOM-killing the machine. Launching is shell-only; the aira_confine_* MCP tools list, inspect, resize and kill jobs.
2. A confined job has no graceful shutdown: Ctrl-C or SIGTERM kills its whole tree. Stop only your own job: start it with `--name <unique>`, stop it with `aira confine --kill <unique>`. Never stop or restart `aira.slice`, and never pkill or killall: both kill other sessions' jobs.
3. After each run read the stderr trailer: `terminated-by=oom` is a memory kill, not a test result; a `hint:` line gives the `--memory-reserve` to use next time. Omit `--memory-reserve` for a command aira has run before; leave `--priority` unset.
4. In an `aira init` project, start only tickets `aira ready` reports as `ready:true`. To backlog an idea, `aira create <title> --hold` and stop; never clear a hold yourself.
5. `unevaluated` means AIRA could not establish a fact: not a pass, not zero.

More: `aira help <verb>` or `aira help <topic>` prints one. Topics: <generated list>.
```

| Clause | Why it must be in context, not behind a command |
|---|---|
| 1, confine | The reason the slice exists: an unconfined runaway OOM-kills the desktop and every session (AIRA-249). |
| 1, launch is shell-only | Stops agents hunting for an MCP launch tool among the `aira_confine_*` tools. |
| 2, no graceful shutdown | An agent that expects SIGTERM cleanup loses work or leaves state half-written. |
| 2, `--name` + `--kill` | The only ownership-checked stop; `pkill -f` matched other sessions' loops (owner incident, global CLAUDE.md). |
| 2, never stop `aira.slice` | Stopping it SIGKILLs every session's jobs. |
| 3, trailer `terminated-by=oom` | An OOM kill read as a test failure produces a wrong fix. |
| 3, `hint:` and omit `--memory-reserve` | Oversized pins queue every other session (owner 2026-10-23: 50.7G granted against 8.8G used). |
| 3, leave `--priority` unset | The safe default of AIRA-340's rule; the full rule is topic `priority`. |
| 4, `ready:true`, `--hold`, never clear a hold | Building a held or blocked ticket is the one irreversible owner-intent violation AIRA-249 guards. |
| 5, `unevaluated` | Reading it as pass or zero is the false-pass AIRA's honesty contract exists to stop. |

Dropped from the MCP face (kept in the guide): the small-job lane summary, the priority long
summary, milestone, the "not a cloud executor" paragraph, `aira_transition` spelling of `set`,
`E_NOT_PROJECT`/`E_CONFIG_MISSING` (the refusal itself says it).

## 3. Topics, command form and one source

**Command form: `aira help <topic>`.** It extends AIRA-211's `aira help <verb>` (`main.go:169-185`)
instead of adding a `--help-<topic>` flag: one command for verbs and topics, no new parser path,
and the existing token-position help rules are untouched. Lookup order: verb (as today), then
topic, then `E_UNKNOWN_VERB` whose message now lists the topics. Topic names are disjoint from
every dispatched verb, alias and `verbsWithoutHelpEntry` (`verb_help.go:64`), enforced by test.

**Output:** the topic's markdown section (`## Heading` + paragraphs) as plain text on stdout,
piped or not, exit 0; `--json` gives `{topic, heading, text}` in the usual envelope. Plain text
when piped departs from the help pipe default (AIRA-214) on purpose: agents always run piped, and
escaping 5-14 KB of prose into a JSON string costs bytes and readability; `aira skill guide`
already prints raw markdown. Plan reviewers: confirm or overrule.

**One source.** A new ordered table in `internal/core` (`guideTopics`, one entry per topic:
name, heading, paragraphs) replaces the hand-ordered `WriteString` sequence in
`renderMarkdownBody`; the paragraph strings are moved, not rewritten. Then:
- guide and SKILL.md body = title + every topic section in table order + Actions (as now);
- `aira help <topic>` = that topic's section;
- the critical text becomes `core.AgentRules()` (moved from `cmd/aira/mcp.go`), its last line
  generated from the table's names; it is also topic `rules`, the guide's first section, and the
  MCP `instructions` string. MCP, CLI, guide and skill therefore print the same bytes.

Topic table (paragraphs by today's `skill.go` line; bytes measured on the generated guide, sum
91,195 of 91,215 prose bytes, the remainder the title):

| Topic | Heading (new where marked) | skill.go lines | Bytes |
|---|---|---|---|
| rules | Rules every agent follows (new) | `AgentRules()` | ~1,460 |
| about | What AIRA is, and is not | 350-352 | 1,488 |
| confining | Confining heavy commands (mandatory) | 353-354, 414 (live input, now mis-filed under Friction) | 7,037 |
| reserves | Sizing a reserve (new) | 360-361, 374-375 | 12,621 |
| trailer | Reading a confined job's outcome | 368-371 | 4,738 |
| priority | Queue priority, session tiers, small-job lane (new) | 357-359 | 3,975 |
| limits | Draining, deadlines and CPU slots (new) | 362-363, 365, 377 | 7,215 |
| ci | CI hosts and summary files (new) | 367, 372-373 | 7,701 |
| waiting | Waiting for a job to finish | 378-381 | 3,194 |
| containers | Containers under confine | 382-383 | 3,251 |
| aitest | Running pytest suites with aitest | 384-385 | 7,375 |
| top-panel | The `aira top` RAM panel (new) | 355-356 | 13,821 |
| telemetry | Claude usage telemetry (new) | 366 | 1,195 |
| projects | Coordination is opt-in per project | 386-388 | 1,448 |
| tickets | Backlog and release discipline | 394-400 | 5,106 |
| worktrees | Worktrees: register when you start, audit before you remove | 406-410 | 1,958 |
| friction | Friction checkpoint (`aira rant`) | 413 | 572 |
| codes | Honesty contract, stable codes and exit codes | 411-412, 415-420 | 8,500 |

The brief's "tickets and readiness" and "hold and milestone" are one topic (`tickets`) because
they are one section today. "Gates and review emission" and "lifecycle" get no prose topic: no
guide prose exists for them, and `aira help check|review|test-report|init|eject` already answers
per verb; writing new prose is out of scope.

## 4. Keeping the critical text short

Tests in `cmd/aira` (each mutation-checked; "red" = the test fails):
- **Byte budget.** `len(wire instructions) <= 1536`. Mutation: append a paragraph, red. Raising
  the constant needs a written reason in the PR, like any ratchet.
- **Every named topic resolves.** Parse the `Topics:` line and every backticked `aira help X` out
  of the wire text (not out of the table), run `runWithInput([]string{"help", X})` for each: exit
  0, at least 200 bytes, starts with `## `. Reverse: every table topic except `rules` is named.
  Mutation: hand-edit a name in the generated line, red.
- **Critical content pinned** (replaces `TestMCPInitializeCarriesBuildDisciplineInstructions`,
  `mcp_test.go:249`): `aira confine -- `, `--name`, `aira confine --kill`, `aira.slice`, `pkill`,
  `terminated-by=oom`, `hint:`, `--memory-reserve`, `--priority`, `ready:true`, `--hold`,
  `never clear a hold`, `unevaluated`. Mutation: drop each clause, red.
- **One source.** `aira help rules` stdout == `## <heading>` + MCP `instructions` == the guide's
  first section; guide prose == the topic sections joined in order.
- **Disjoint names**: topics vs verbs, aliases and `verbsWithoutHelpEntry`.
- **Face tests move, not weaken:** `TestConfinePriorityGuidanceIsOnEveryFace`
  (`confine_priority_test.go:100`) and `TestConfineSmallLaneGuidanceIsOnEveryFace`
  (`small_lane_test.go:21`) replace their `mcp` face with topic `priority`, keeping every keyword;
  the MCP face instead asserts "leave `--priority` unset".

## 5. Agents without aira MCP (Codex, Gemini CLI, agy, opencode)

They register no aira server (section 1), so they read only their instruction files
(`~/.codex/AGENTS.md` line 15 carries a one-line confine rule; fastest-ee's `AGENTS.md` points to
its `CLAUDE.md`). aira does not write those files. The pointer they get: topic `rules` prints the
exact MCP text, so a harness file needs one owner-maintained line, for example "On this machine
follow `aira help rules`; `aira help <topic>` has the details." The one-line confine rule stays in
those files so an agent that never runs the command is still covered. Editing them is the
fastest-ee programme's step after release, not part of this aira change.

## 6. Rollout and rollback

- **Version:** v0.51 (git tag; no version constant). Client-only: `ProtocolVersion` stays 15
  (`internal/daemon/protocol.go:228`), no daemon code changes, so it is a drop-in.
- **Install:** build the tagged binary, `cp` then `mv` over `~/.local/bin/aira`; `aira install`
  (it restarts the daemon when the running binary differs: follow the usual restart care,
  `aira confine --list` first); `aira version` client == daemon;
  `aira skill install ~/.claude/skills/aira --force` (the installed skill dates from 2026-08-24).
- **Running sessions:** each Claude Code session spawned its own `aira mcp` at start and holds the
  old 3,377-byte text until it restarts or reconnects (`/mcp`). No action needed: the old text
  does not contradict the new one (old "kill your own `aira confine` process" and new
  `--kill <name>` are both valid), and with no protocol change the old MCP processes keep working.
- **Notify:** per the release duty, tell the deploy/speed sessions (client-only; no CI image
  re-pin needed, CI does not read MCP text) and the fastest-ee programme lead, who measures.
- **Rollback:** reinstall the v0.50 binary the same way; sessions started afterwards get the old
  text, and no state or file format changed.

## 7. Before and after (bytes the model receives)

| Text | Before | After |
|---|---|---|
| MCP `instructions` | 3,377 | ~1,460 (budget 1,536) |
| Tool names / descriptions | 504 / 1,976 | unchanged (D-C11 deferred) |
| Skill listing line | 161 | unchanged |
| Guide / SKILL.md | 118,078 / 118,295 | about +1.5 KB (topic `rules`, new headings); no paragraph removed |

Saving: about 1,917 bytes, about 480 tokens, per session start; at the reported 3,268 sub-agents
per 15 days that is about 1.46 M tokens per 14 days plus main sessions. The fastest-ee review's
2.27 M assumed a 400-byte residue; the owner's critical set keeps more. The build records the
exact after-bytes from the built binary with the same script.

## 8. Test plan and the never-wrong cases

TDD in `cmd/aira` and `internal/core`, smallest never-wrong cases first: the critical-content
pin and the budget, then topic lookup, then the one-source equalities, then the face-test moves.
Every existing "skill teaches X" test in `internal/core/skill_test.go` must pass unchanged (the
paragraphs are moved, not edited); a diff of `aira skill guide` before and after is attached to
the PR to show only headings and order changed. `make ci` green.

An agent that never runs `aira help` is still safe because:
- the five rules above are in its context, and
- everything else it could get wrong is either a safe default (no `--priority`, no pin, no
  drain, no deadline, no `aira init`) or is told at run time: the trailer (`terminated-by=oom`,
  `ran=no`), the `hint:` and over-reserved `ACTION REQUIRED` lines, `container=docker:not-contained`
  on every docker launch, and the coded refusals (`E_NOT_PROJECT`, `E_TRANSITION_INVALID`).
What it loses is efficiency, not safety: a `pgrep` waiter that hangs its own turn (topic
`waiting`), a sub-optimal reserve, an xdist run instead of aitest.

## 9. Deliberately deferred

- **D-C11, MCP tool surface** (39 names, 972 chars reported, for the 973 ToolSearch agents;
  about 0.16 M tokens per 14 days): cutting ticket tools breaks CLI/MCP parity (AIRA-82) for a
  small saving. Owner question below.
- Emitting rule 4 only when the MCP server starts inside an `aira init` project (about 200 bytes;
  adds a branch on the session's start directory).
- `aira install` writing pointers into Codex, Gemini, agy or opencode instruction files.
- An `aira_help` MCP tool or MCP resources for topics (every MCP agent here also has a shell).
- Shortening the topic prose itself, `aira help` listing topics, a topic footer on
  `aira confine --help`, argument descriptions in `aira help <verb>`.
