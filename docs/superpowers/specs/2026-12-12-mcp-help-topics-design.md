# MCP instructions carry only the critical rules; the rest is `aira skill guide <topic>` (AIRA-387)

Status: plan, round 1 fixed (Codex Astra plan review: FIX, 1 blocker, 5 majors; Fable plan gate:
FIX, no blocker, simpler design adopted). AIRA-387, milestone v0.51, unheld (it unblocks another
project: fastest-ee's prose-reduction programme, package P11). Class: agent-workflow and
user-facing text; not admission, ID or lease work. Code references: master `b40326c3` (= tag
v0.50).

## Summary for the owner

The text aira's MCP server sends at connect time lands in every Claude Code agent on this box,
including agent types that have no aira tool. Today it is 3,377 bytes, mostly ticket, hold,
milestone and `--priority` detail. After this change it is 1,524 bytes, and a test fails
above 1,536: five numbered rules that protect other sessions (1 confine heavy commands, an
escaped process is not capped, and docker is never contained; 2 SIGINT/SIGTERM kills the tree,
name every job and stop it with
aira's ownership-checked kill, never the slice; 3 read the `confine:` lines and do what the
advisory line says, omitting `--memory-reserve` by default; 4 ticket readiness, and clear a hold
only when the owner says that ticket should start; 5 `unevaluated` is not a pass),
then one line naming `aira skill guide <topic>` for everything else. A topic is one `## ` section
of the existing agent guide; seven new headings split its long confine section. No paragraph is
deleted or reworded.

## Owner decisions and premise

| Decision | Source |
|---|---|
| MCP text carries only critical, commonly needed rules and names `--help-<topic>`-style commands for the rest. Reverses the "same text on every face" MCP rows of AIRA-249, AIRA-340 and AIRA-348 for the MCP face only. | Owner 2026-12-12, fastest-ee `review/OWNER.md` item 6 |
| Command form `aira skill guide <topic>`, raw Markdown; no second spelling. | Owner answer 3, 2026-12-12 |
| Hard budget 1,536 bytes; a raise needs a written reason in this spec or the PR. Raised to 1,700 by AIRA-439: sessions avoided `aira intel` for fear of the admission queue, and many agents read only this text, so rule 1 now says what queues. | Owner answer 4 |
| Rule 4 (tickets) stays in every session, with the owner exception for clearing a hold. | Owner answer 2 |
| D-C11 (cutting the 39 MCP tool names) deferred. | Owner answer 1 |
| Do NOT disable the aira MCP server per project in fastest-ee: it is the only standing channel reaching sub-agents without a brief. Revisit after the after-measurement. | Owner answer 6 |
| Harness files (Codex, Gemini CLI, agy, opencode) are edited by the owner or the fastest-ee programme, never by aira and not in this change. | Owner answer 5 |
| Rule 2 says, in order: name every job; stop it with `aira confine --kill <name>` or the `aira_confine_kill` MCP tool (ownership-checked, kills only that job's scope); prefer these to kill, pkill and killall for anything aira launched, plain kill only for a process not run under aira confine; never stop or restart `aira.slice`. The same preference is in `aira confine --help` and the `confine` topic. If the budget is tight, cut elsewhere, not this rule. | Owner via coordinator, 2026-12-12 |

Decision rule, written before measuring: build if the bytes `aira mcp` returns in `initialize`
exceed 1.5 KiB; stop if at or under. Measured 3,377 bytes, so build.

## 1. Inventory (measured 2026-12-12)

Measured by building `cmd/aira` at `b40326c3` and by running the installed `~/.local/bin/aira`,
sending `initialize` and `tools/list` over stdio (scratch script, not committed). Both binaries
return the identical text.

| Text | Bytes | Source | Reaches |
|---|---|---|---|
| MCP `instructions` | 3,377 (3,367 chars) | `cmd/aira/mcp.go:27-31` const `mcpServerInstructions`, embedding `core.ConfinePrioritySummary` (`internal/core/skill.go:320`) and `core.ConfineSmallLaneSummary` (`skill.go:329`); sent at `mcp.go:477` | Every Claude Code session and sub-agent whose user config registers the server, including types with a `tools:` allowlist or `mcpServers: []`. Reported by the fastest-ee review (out/D.md section 3, probes A1, A8): 3,268 of 3,291 sub-agents in 15 days; not re-run here. |
| MCP tool names | 39 tools, 504 B of names (972 chars with the `mcp__aira__` prefix, reported) | `newMCPServer`, `mcp.go:111-135` | Only agents with ToolSearch (names only): 973 of 3,291 (reported). |
| MCP tool descriptions | 1,976 B; `tools/list` 36,081 B | `makeToolBinding`, `mcp.go:137-273` | Only when a tool is selected. |
| Skill listing line | 161 B generated, 169 B installed | SKILL.md frontmatter, `skill.go:338` | Agents with the Skill tool. |
| Skill body / guide | SKILL.md 118,295 B; guide 118,078 B (91,215 B prose + 26,619 B Actions) | `renderMarkdownBody`, `skill.go:347-442`; `aira skill install <dir>` writes SKILL.md and aira.skill.json (`cmd/aira/skill.go:47-70`) | On Skill invocation. Installed copy (135,285 B, 2026-08-24) is stale. |

`aira install` writes no skill and no MCP registration (no reference in `internal/install/`).
Codex, Gemini CLI, agy and opencode register no aira MCP server (their config files checked by
key name): they never receive this text.

## 2. The critical set

Shipped text (`cmd/aira/mcp.go`), 1,524 bytes on the wire (measured from the built binary's
`initialize` reply; the topic list is generated from the topic slice):

```text
AIRA rules for every agent here:

1. Run memory-heavy commands (builds, tests, data loads) as `aira confine --name <unique> -- <cmd>`: it is capped in its own scope (an escaped process is not: heed `confine: WARNING`). This MCP server has no tool that launches a confined job. `docker run` containers are never contained (`sh -c`, compose, sudo and global-flag forms get no warning): use `aira confine -- podman run`.
2. SIGINT or SIGTERM to a job's supervisor kills its whole tree (no graceful shutdown). Name every job and stop it with `aira confine --kill <name>` or the `aira_confine_kill` tool (name, supervisor PID or scope id; ownership-checked, kills only that job's scope), not kill, pkill or killall. Plain kill only for a process not run under aira confine (save its PID at start). Never stop or restart `aira.slice`.
3. Read `confine:` stderr lines: `terminated-by=oom` is a memory kill, not a test result; do what its advisory line says (re-run, raise your pin, or `aira confine --budget`). By default omit `--memory-reserve`; leave `--priority` unset.
4. In an `aira init` project, start only tickets `aira ready` reports `ready:true`. To backlog, `aira create <title> --hold` and stop; clear a hold only when the owner says that specific ticket should start.
5. `unevaluated` (not established) is not a pass, not zero.

More: `aira skill guide <topic>`. Topics: about, confine, top, detach, priority, reserve, limits, ci, outcome, first-run, waiting, containers, aitest, projects, tickets, worktrees, honesty.
```

| Clause | Why it stays in context |
|---|---|
| 1, confine | An unconfined runaway OOM-kills the desktop and every session (AIRA-249). "memory-heavy" and the data-load example stop an agent reading "heavy" as "slow". The `--name <unique>` form appears here once, so rule 2 can say "name every job" without repeating it. |
| 1, escaped process | The cap and `cgroup.kill` bind only processes still in the scope; one that leaves it (e.g. a snap-packaged app moving to a sibling scope) is not capped, and the runner says so with `confine: WARNING: scope-integrity=...` (`internal/runner/confine_linux.go:3494-3511`). The prefix is the runner constant `ConfineWarningPrefix`, used by both. |
| 1, no launch tool | Stops agents hunting for an MCP launcher; pinned by AIRA-348's tools/list check. |
| 1, docker | `aira confine -- podman run` names the one detected form (podman as the confined command itself; `sh -c "podman run"` and `sudo podman run` are not detected either). `aira confine -- docker run` is never contained, and the `sh -c`, compose, sudo and global-flag forms get no warning at all (`skill.go:383`), so no run-time output protects an agent that misses it. |
| 2, shutdown | SIGINT or SIGTERM to the supervisor kills the whole tree; an agent that expects cleanup loses work. Not "a signal": SIGKILL to the supervisor orphans the child in its still-capped scope (guide topic `top`), and a detached supervisor runs in its own session, so Ctrl-C in the launching terminal does not reach it (`confine_detach_linux.go:59`). |
| 2, name, `--kill` / `aira_confine_kill`, not kill/pkill/killall | The owner's rule: aira's kill is ownership-checked and `cgroup.kill`s only that job's scope; `pkill -f` matched other sessions' loops (owner incident). Plain kill stays for processes aira did not launch. Tool name and arguments verified against the live `tools/list` (`aira_confine_kill`, required `selector`: name, supervisor PID or scope id) and pinned by a test. |
| 2, never stop `aira.slice` | Stopping it SIGKILLs every session's jobs. |
| 3, `confine:` lines, advisory authoritative | `terminated-by=oom` read as a test failure produces a wrong fix. Only the runner knows the right next step, and its advisory line names it: an OOM under a recorded automatic cap self-heals on an identical re-run (`confine_linux.go:2264`); an OOM under the agent's own `--memory-max`/`--memory-reserve` needs that flag RAISED or the work split (`:2183-2196`); an unrecorded automatic-cap OOM needs `aira confine --budget` checked first (`:2260`); an oversized pin draws `confine: ACTION REQUIRED: over-reserved` (`confine.go:1256-1273`). So the rule says "do what the advisory line says" and gives the three shapes only as examples. |
| 3, omit `--memory-reserve` by default, leave `--priority` unset | Oversized pins queue every other session, so omitting is the default; it is not absolute because an advisory may say to raise or set a pin. Unset priority is AIRA-340's safe default. |
| 4, tickets | Building a held or blocked ticket, or clearing a hold unasked, is the owner-intent violation AIRA-249 guards. The exception keeps master's exact condition (`mcp.go:30` at `b40326c3`): only when the owner says that specific ticket should start. A request to look at a held ticket does not qualify; a cleared hold lets any agent pick it up. |
| 5, `unevaluated` | Reading it as pass or zero is the false pass the honesty contract stops. |

Dropped from the MCP face, still in the guide and the confine help: the small-job lane summary,
the `--priority` summary and its environment variable, milestone, "not a cloud executor", the
`aira_transition` spelling of `set`, `E_NOT_PROJECT`/`E_CONFIG_MISSING`.

## 3. Topics: headings in the existing guide

A topic is the rendered guide split at a `## ` heading. One ordered `[]GuideTopic{Name, Heading}`
slice in `internal/core` names the topics; nothing else changes shape.

- `aira skill guide <topic>` prints that section as raw Markdown (heading line through the line
  before the next `## `), exit 0. `aira skill guide` alone prints the whole guide as today. An
  unknown topic is refused with exit 2 and `E_SELECTOR_INVALID` naming the topics. `runSkill`
  (`cmd/aira/skill.go:18-25`) is reached before JSON handling (`main.go:98`), so no JSON shape.
- The MCP constant becomes the critical text plus a `Topics:` line generated from the slice.
- Guide edits in `renderMarkdownBody`, all plain line edits; no paragraph text changes except
  the split noted for `top`:
  - seven new `## ` headings inside the confine section (the seventh, `detach`, added in the final review) (before `skill.go` lines 357, 360, 362,
    367 and 374, and one for the RAM panel);
  - the RAM panel: line 354's string is split before its last sentence ("`aira top` lists the
    jobs still WAITING ..."), which opens the new `top` section and runs on into the one
    paragraph that lines 355-356 write;
  - a new "**Stopping a job.**" paragraph ends the `confine` section with the owner's kill
    preference (the longer `--kill` detail stays in `top`), and the `confine-kill` verb summary
    (`internal/core/core.go`, shown by `aira confine --help`) gains "prefer it to kill, pkill and
    killall for anything launched through aira confine";
  - line 414 (live input) moves to the end of the confine section, out of the honesty section;
  - line 413 (rant) moves to the end of `projects` as a "**Friction checkpoint.**" paragraph; its
    heading is dropped so the wire list stays short;
  - the Claude usage-telemetry paragraph (line 366) stays in place, inside `limits`.

| Topic | Heading | `skill.go` lines (b40326c3) | Bytes printed |
|---|---|---|---|
| about | What AIRA is, and is not | 351-352 | 1,386 |
| confine | Confining heavy commands (mandatory) | 353-354 (first part), 414, new stopping paragraph | 7,473 |
| top | The `aira top` RAM panel, --kill, --front and --resize (new) | 354 (last sentence), 355, 356 up to "`aira confine --detach -- <cmd>` runs" | 8,416 |
| detach | Detached jobs, status, logs and exclusive runs (new) | 356 from "`aira confine --detach -- <cmd>` runs" | 5,717 |
| priority | Queue priority, session tiers and the small-job lane (new) | 357-359 | 4,032 |
| reserve | Sizing a reserve (new) | 360-361 | 4,692 |
| limits | Draining, deadlines, CPU slots and usage telemetry (new) | 362-366 | 7,392 |
| ci | Container and CI hosts without systemd (new) | 367 | 4,619 |
| outcome | Reading a confined job's outcome (an OOM kill is not a test result) | 368-373 | 7,895 |
| first-run | First runs, prior caps and the cpu-weight facet (new) | 374-377 | 9,135 |
| waiting | Waiting for a job to finish (never poll `pgrep`) | 378-381 | 3,212 |
| containers | Containers under confine | 382-383 | 3,257 |
| aitest | Running pytest suites with aitest | 384-385 | 7,409 |
| projects | Coordination is opt-in per project | 386-388, 413 | 2,029 |
| tickets | Backlog and release discipline: build only `ready:true` tickets | 394-400 | 5,118 |
| worktrees | Worktrees: register when you start, audit before you remove | 406-410 | 1,970 |
| honesty | Honesty contract | 411-412, 415-420 | 8,500 |

Paragraphs formatted at run time render correctly inside their topic because the topic is cut
from the already rendered guide, never from source strings: lines 355-356 (one paragraph across
two writes, with `runner.ConfineBoxCPUBusyPercent`) land whole in `top`; lines 412 and 415-419
(verdicts, stable codes and exit codes from `contract`) land in `honesty`. Tested below.

## 4. Tests

New, in `cmd/aira` and `internal/core`, each checked by a mutation that must turn it red:
- **Byte budget:** the wire `instructions` is at most 1,536 bytes. Mutation: append a sentence.
- **Every line verbatim** (replaces the keyword list of
  `TestMCPInitializeCarriesBuildDisciplineInstructions`, `mcp_test.go:249`, and the clause
  fragments of the first build): the header, each of the five rules and the `More:` line are
  compared whole, with `runner.ConfineWarningPrefix`, `runner.ConfineTerminatedOOM` and the kill
  tool name interpolated; the Topics line must equal every `GuideTopics()` name in guide order,
  read from the slice itself rather than from `GuideTopicNames()`, which the server uses.
- **Every named topic resolves:** parse the `Topics:` line from the wire text, run
  `aira skill guide <topic>` through `Run` for each: exit 0, non-empty, first line is the slice's
  `## ` heading. The reverse is not required.
- **Topic slice sound:** each heading occurs exactly once as a heading line in the rendered
  guide; every guide heading other than `Actions` is in the slice; names are unique.
- **Runtime-formatted text:** `top` contains the rendered `box CPU busy N%` sentence with the
  constant's value and no `%!` or `%d`; `honesty` contains every `contract.StableCodes` entry and
  every exit-code line.
- **Refusal:** `aira skill guide nosuch` exits 2 with `E_SELECTOR_INVALID`, and its topic list
  equals the full list the MCP instructions advertise.
- **Kill tool is real:** `tools/list` has `aira_confine_kill` with a required `selector`.
- **Kill preference on the long faces:** `aira confine --help` and `aira skill guide confine`
  carry the preference sentence.

Migrated deliberately (the MCP-face rows are deleted by owner decision; the long forms stay
pinned on the skill and guide faces):
- `TestConfinePriorityGuidanceIsOnEveryFace` (`confine_priority_test.go:100`): drop the `mcp`
  face; confine help, skill and guide keep every keyword. The MCP "leave `--priority` unset"
  default is pinned once, in the critical-clauses test.
- `TestConfinePriorityEnvironmentIsDocumented` (AIRA-348, `confine_priority_test.go:368-393`):
  drop the four environment-variable phrases from the MCP face, KEEP its
  `no tool that launches a confined job` assertion and the live tools/list checks.
- `TestConfineSmallLaneGuidanceIsOnEveryFace` (`small_lane_test.go:53`): drop the `mcp` row.
- Every `internal/core/skill_test.go` "skill teaches X" test passes unchanged.

## 5. Agents without the aira MCP server

Codex, Gemini CLI, agy and opencode register no aira MCP server, so the safety claim in section
8 holds for MCP sessions only. A pointer alone cannot deliver rules to an agent that never
follows it: those harnesses get the rules INLINE in their own instruction files, written by the
owner or the fastest-ee programme after this release. aira writes none of those files.

## 6. Rollout and rollback

- **Version:** v0.51 (git tag). Client-only: `ProtocolVersion` stays 15
  (`internal/daemon/protocol.go:228`) and no daemon code changes, so it is a drop-in.
- **Install:** tagged binary `cp` then `mv` to `~/.local/bin/aira`; `aira confine --list`, then
  `aira install` (restarts the daemon because the binary differs); `aira version` client ==
  daemon; `aira skill install ~/.claude/skills/aira --force`, which regenerates BOTH SKILL.md and
  aira.skill.json (`cmd/aira/skill.go:47-70`). Verify both installed files are byte-equal to what
  the tagged binary generates.
- **Running sessions** keep the old 3,377-byte text until they restart or reconnect (`/mcp`),
  and that text still tells them to stop a job by killing its `aira confine` process, not with
  `aira confine --kill`. The old MCP processes keep working (no protocol change). Because the
  global and repo instruction files (aira's own `CLAUDE.md` is updated in this change) carry the
  new kill preference, and the owner's restart of long sessions ends the overlap, no other action
  is taken; the release notice tells session owners to restart or `/mcp` reconnect.
- **Notify:** deploy/speed (client-only; no CI image re-pin) and the fastest-ee programme lead.
- **Install check:** besides the skill files, the installed binary's MCP `initialize` reply
  carries exactly the measured instructions (1,524 bytes) and `aira skill guide detach` exits 0.
- **Rollback:** reinstall the v0.50 binary the same way and rerun
  `aira skill install ~/.claude/skills/aira --force` with it, which regenerates both files;
  verify both against the v0.50 generator. No state or file format changed. Sessions started on
  v0.51 keep advertising `aira skill guide <topic>`, which v0.50 refuses as a usage error (exit
  2), so a rollback goes out with a notice to restart or `/mcp` reconnect.

## 7. Before and after

| Text | Before | After |
|---|---|---|
| MCP `instructions` | 3,377 B | 1,524 B (budget 1,536) |
| Tool names / descriptions | 504 / 1,976 B | unchanged (D-C11 deferred) |
| Guide | 118,078 B | 119,080 B (`git diff --no-index --numstat` against the installed v0.50 binary's output: 26 lines added, 8 removed: seven headings, two sentence breaks, two moved paragraphs, the friction heading made a bold lead-in, the new stopping paragraph, the confine-kill summary) |

Saving 1,853 bytes (about 463 tokens) per session start; on the reported 3,268
sub-agents per 15 days, about 1.4 M tokens per 14 days, plus main sessions.

## 8. Test plan and never-wrong cases

TDD, smallest never-wrong cases first: critical clauses and the budget on the wire, then topic
lookup and refusal, then the slice soundness and runtime-text checks, then the face-test
migrations. `make ci` from a clean worktree. The PR carries the `aira skill guide` diff stat.

An MCP-connected agent that never runs `aira skill guide` is still safe: the five rules are in
its context, and everything else is a safe default (no `--priority`, no pin, no drain, no
deadline, no `aira init`) or is told at run time by the `confine:` lines (`terminated-by=oom`
and its advisory, `ACTION REQUIRED: over-reserved`, `confine: WARNING` on an escaped process,
`ran=no`) and coded refusals. The
docker case is the exception that run-time output does not cover (no warning for the `sh -c`,
compose, sudo and global-flag forms), which is why rule 1 carries it. What such an agent loses
is efficiency: a `pgrep` waiter that hangs its own turn, a sub-optimal reserve, xdist instead of
aitest.

## 9. Deferred

- D-C11, the MCP tool surface (owner answer 1).
- Rule 4 only inside `aira init` projects (owner answer 2: keep it everywhere).
- aira writing into other harnesses' instruction files (owner answer 5).
- An `aira_help` MCP tool or MCP resources for topics; `aira help` listing topics; shortening
  topic prose; splitting the 26.6 KB Actions section.

## Round 1 review record

| Finding | Resolution |
|---|---|
| Fable: 18-topic table, `AgentRules()` on four faces and `aira help <topic>` are more than needed | Replaced by headings in place and `aira skill guide <topic>` (section 3). |
| Rule 1 lacks docker; section 8 claimed `container=docker:not-contained` on every docker launch | Docker clause added; section 8 corrected. |
| Rule 3 cited a `hint:` line that no longer exists | Rewritten around the `confine:` advisories; label pinned from a runner constant. |
| Rule 4 dropped the owner exception for clearing a hold | Restored. |
| Byte figures inconsistent ("five rules" listed six) | Re-measured on the wire with the real topic list; summary fixed. |
| Owner (after round 1): rule 2 must prefer aira's ownership-checked kill | Rule 2 rewritten; other rules cut to stay under 1,536 (header, rule 1's list, `aira help <verb>` pointer); same preference added to `aira confine --help` and the `confine` topic. |
| AIRA-348 MCP-face phrases and the small-lane MCP row not addressed | Migrated explicitly (section 4). |
| Rollback ignored aira.skill.json; non-MCP harnesses only got a pointer | Section 6 and section 5. |

## Build review record (Codex Sol, round 1 on `da0e71ed`: FIX, 3 majors, 2 minors)

| Finding | Resolution |
|---|---|
| Rule 1 promised a machine-OOM guarantee an escaped (e.g. snap) process breaks | Qualified: capped in its own scope, an escaped process is not, heed `confine: WARNING` (runner constant `ConfineWarningPrefix`). |
| Rule 3 steered to re-run or a smaller pin and made omitting the pin absolute | The advisory line is authoritative; re-run, raise your pin and `aira confine --budget` are examples; omit the pin by default. The `ConfineOverReservedAdvisory` constant added in the build is reverted (no longer named). |
| Rule 4's hold condition was looser than master's | Master's exact condition restored. |
| Ctrl-C claim wrong for detached jobs; aira `CLAUDE.md` still prescribed a plain kill; spec claimed old and new texts agree | Rule 2 says a signal to the supervisor kills the tree; `CLAUDE.md` prefers `--kill` / `aira_confine_kill`; section 6 corrected. |
| Three surviving mutants (selector forms, reversed re-run advice, a refusal listing one topic); duplicated MCP priority check | Each pinned (full selector parenthesis, the whole advisory sentence plus a negative list, the refusal's full topic list); the duplicate removed. |

## Build review record (Fable, final round on `d7a3e8a0`: FIX, no blocker)

| Finding | Resolution |
|---|---|
| 5 of 13 mutants survived the clause fragments (confine made optional, "Read `confine:` stderr lines" deleted, "In an `aira init` project" changed, "(save its PID at start)" deleted, a topic dropped from `GuideTopicNames()`) | One verbatim test per line, Topics line checked against `GuideTopics()`; fragments and negative list deleted. |
| Rule 1 never said memory | "memory-heavy commands (builds, tests, data loads)", paid for by moving the `--name` form into rule 1. |
| Topic `top` hid --detach, --status, logs and --exclusive | Split at "`aira confine --detach -- <cmd>` runs" into topic `detach`; `top`'s heading now names --kill, --front and --resize. |
| Rollback and install checks incomplete; ticket state | Section 6; AIRA-387 moved to in-review. |
| "a signal" is false for SIGKILL; podman form loose | "SIGINT or SIGTERM"; "use `aira confine -- podman run`". Un-exporting `GuideTopics()` not done: the cmd/aira tests need it. |
