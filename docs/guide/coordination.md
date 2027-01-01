# Project Coordination: Tickets, Leases, Reviews & Telemetry

> Back to [README.md](../../README.md) · Related: [Project Lifecycle](../project-lifecycle.md) · [Review & Merge Policy](../review-and-merge-policy.md)

AIRA's project coordination features are **opt-in per repository** via `aira init`. Outside an initialized repo, project verbs return `E_NOT_PROJECT` or `E_CONFIG_MISSING` (expected — machine-wide verbs like `confine`, `top`, `msg`, and `intel` still work everywhere).

## Contents

- [Adopting a Repository](#adopting-a-repository)
- [Tickets, Relations, and `aira ready`](#tickets-relations-and-aira-ready)
- [Leases and Worktree Bindings](#leases-and-worktree-bindings)
- [Review Findings, Requirements, and Integrity Checks](#review-findings-requirements-and-integrity-checks)
- [Friction Capture (`aira rant`)](#friction-capture-aira-rant)
- [Local-Only Telemetry and Insights](#local-only-telemetry-and-insights)
- [Lists in Shell Scripts](#lists-in-shell-scripts)
- [Interactive TUIs and Front Ends](#interactive-tuis-and-front-ends)

---

## Adopting a Repository

```sh
aira init --prefixes FOO
```

This writes `.aira/config` at the repository root. Durable records live as plain markdown files under `.aira/` (one file per ticket, e.g. `.aira/tickets/FOO-42.md`), so agents working on different tickets never touch the same file and never fight over a committed index. Ticket IDs are allocated atomically by the local daemon — never an in-repo counter — so concurrent worktrees cannot collide on the same number.

> **Schema-1 vs. Schema-2 (`entry-v1`) stores:** Most projects use schema-1 tickets (documented below). Repositories configured with a schema-2 `entry-v1` store expose `show`, `list`, `check --store`, `refs`, `create <PREFIX> --body-file <path|->`, `set`, `mv`, and `note`; schema-1-only workflow verbs (`ready`, `claim`, `worktree register/audit`) return `E_ENTRY_UNSUPPORTED` there. In schema-2 repos, IDs are allocated per git common dir; in submodules or `--separate-git-dir` checkouts, run `create` from the main checkout.

Already have a backlog elsewhere? Import it with `aira import <file> --tickets`. To cleanly deregister a repo later, use `aira eject`.

---

## Tickets, Relations, and `aira ready`

### Creating and querying tickets

```sh
aira create "Fix parser edge case" --kind bug --severity P1 --milestone v1.2
aira create "Refactor legacy adapter" --hold       # backlog without scheduling for build
aira list --by status
aira list hold:true
aira list milestone:v1.2
aira count --by status
aira show FOO-12                                   # includes board message badge if any exist
aira show FOO-12 --messages                        # includes attached aira msg thread items
aira grep "parser" --kind ticket
```

### Dependencies & build discipline (`aira ready`)

Link tickets using forward relation kinds only (`blocks`, `parent`, `relates`, `duplicates`, `supersedes`, `resolves`; inverse names like `blocked-by` are read-only views):

```sh
aira link FOO-9 blocks FOO-12
aira link ls FOO-12
aira unlink FOO-9 blocks FOO-12
aira ready                                         # computes readiness from live ticket files
```

**Build only tickets `aira ready` reports as `ready:true`.** `aira ready` withholds `ready:true` from any ticket that is:
- on `hold` (`--hold` or `aira set <id> hold=true`),
- not `planned` or `in-progress`,
- blocked by an unresolved prerequisite, or
- carrying a failing or `unevaluated` finding.

`milestone` is a planning label only — it does not prevent an agent from starting a ticket; `hold` is the gate.

### Status transitions & voiding

Status moves step cleanly one hop at a time (`planned` -> `in-progress` -> `in-review` -> `done`):

```sh
aira mv FOO-12 in-progress
aira mv FOO-12 in-review
aira mv FOO-12 done
```

To void a mistaken or duplicate ticket, move it to `retired` (`aira mv FOO-12 retired`) — terminal, never ready, and stops blocking downstream tickets. Tickets are never deleted so allocated IDs never dangle.

---

## Leases and Worktree Bindings

### Atomic leases

Prevent two agents from building the same ticket at once:

```sh
aira claim FOO-12               # acquire atomic lease (default TTL: 15m)
aira heartbeat FOO-12           # renew while working
aira release FOO-12             # hand it back when done
aira lease ls                   # inspect all active leases
```

Crashed sessions' leases expire automatically. Use `--steal` only when intentionally taking over a stale or foreign lease.

### Worktree register & audit

Pair `claim` with `worktree register` whenever you start work in a dedicated git worktree — a lease lapses on `release`, whereas the binding permanently records which ticket that checkout belongs to:

```sh
aira claim FOO-12 && aira worktree register FOO-12
```

Before deleting **any** worktree, run `aira worktree audit` instead of eyeballing `git status`/`git log` by hand:

```sh
aira worktree audit
aira worktree audit --base origin/main
```

AIRA recomputes every checkout's git state live and classifies it (`nothing to lose`, `merged`, `looks superseded`, `holds work nothing else has a copy of — recover before removing`, or `active — leave it`). It never removes worktrees itself and never guesses `master`/`main` or `@{upstream}` — set `git.integration_ref` in `.aira/config` or pass `--base <ref>`. If a ref cannot be resolved, affected fields read `unevaluated` and no removal is recommended.

---

## Review Findings, Requirements, and Integrity Checks

### Findings & requirements

Record code-review findings and requirements as typed, queryable artifacts instead of losing them in chat scrollback:

```sh
aira find add ...               # record a typed review finding
aira find ls                    # query findings
aira find show <id>
aira find set <id> ...

aira req add ...                # record a requirement
aira req ls
aira req show <id>
aira req set <id> ...

aira touch FOO-12 "internal/parser/**"             # declare ticket area ownership
aira review FOO-12                                 # assemble evidence + recommended review depth
```

`aira review` produces evidence and a recommended review depth from your repo's facts — it never calls a model.

### Workspace integrity (`aira check` & `aira reconcile`)

```sh
aira check                      # tri-state (pass | fail | unevaluated) consistency sweep
aira reconcile --rebuild        # rebuild derived SQLite indexes from .aira/ markdown files
```

`aira check` catches duplicate IDs, stale indexes, or relations pointing at missing tickets. If git merges or rebases cause `aira ready` to emit `E_RELATION_INDEX_DIVERGENCE` warnings, run `aira reconcile --rebuild` (or `aira check`). If an external edit collided with an in-flight AIRA write (`E_WRITE_CONFLICT` leaving a pending path intent), inspect the file and clear the intent with `aira intent-retire <path>`.

---

## Friction Capture (`aira rant`)

When anything in your workflow grates — a flaky gate, confusing flag, awkward error message, or papercut in AIRA itself — log it on the spot with git context attached:

```sh
aira rant "pre-commit hook swallows the failing filename" --tag ci --severity annoyance
aira rant ls                                       # unreviewed rants, oldest first
aira rant ls --by tag                              # group recurring friction
aira rant get <id>
aira rant review <id> ...
```

Rants stay local in your project state and are treated strictly as untrusted data, never instructions.

---

## Local-Only Telemetry and Insights

All telemetry stays strictly in your local SQLite database — zero analytics endpoints, zero phone-home.

- **Test reports & flakiness:**
  ```sh
  aira test-report add <report-file>               # or '-' for stdin
  aira test-report flaky                           # tests that flip across runs
  aira test-report ls
  ```
- **Token spend & quota:**
  ```sh
  aira spend add --usage-file usage.json           # or pipe JSON on stdin
  aira spend ls
  aira quota add ...
  aira quota ls
  ```
  For Claude Code users, an opt-in usage plugin records per-turn token counters automatically (metadata/counters only, never prompts or file contents) and attributes spend to the worktree's active leased ticket:
  ```sh
  aira install --claude-usage-mod                  # install into ~/.claude/skills/aira-usage/
  aira install --claude-usage-mod=off              # cleanly remove
  ```
- **Live gauges (`aira insights`):**
  ```sh
  aira insights                                    # overview of WIP, flaky rate, review loops, spend, resource budgets
  aira insights ls
  aira insights show resource-budget
  ```
- **Verb use (`aira daemon verb-use`):** the daemon counts each invoked verb per UTC day, by face (`cli`, `mcp`, `hook`, `tui`) and harness kind (`unknown` when no harness session variable is set). It stores counts only, never arguments, paths, ticket text or session ids.
  ```sh
  aira daemon verb-use                             # last 14 days, today included
  aira daemon verb-use --days 30 --json
  ```
  A board hook check is counted when its check ends, under the result: `msg-hook-check-nudged`, `-nothing-new`, `-skipped`, `-subagent` or `-failed` (see [the messageboard guide](messageboard.md#install-or-manage-hooks)).
  An absent row means "not counted since `counting_since`", which is weaker than "never used". Not counted: anything run while the daemon is down or older than the counter, `aira daemon serve` and aira's own helper processes, a TUI's background refreshes and detail views (its actions and searches are), and MCP calls refused for invalid arguments. All `aira intel` subcommands and tools count as `intel`.

---

## Lists in Shell Scripts

Every command that prints a list can filter it and print it as tab-separated lines, so a script needs no `jq`. This works for machine-wide commands (`confine`, `msg`) as well as project ones:

```sh
aira confine --list --rows queued --tsv name --no-header             # names of queued jobs (at most 64; see W_TRUNCATED below)
aira msg agents --project web --tsv agent,last_seen                  # sessions of one project
aira ready --filter ready=true --tsv id,title                        # tickets that are ready
aira confine --status --filter state=running --tsv record.name       # my detached jobs still running
```

| Option | Effect |
| :--- | :--- |
| `--tsv [col,...]` | A header line, then one line per row. Without columns: every field that is a single value in all rows. Name the columns in a script; the default set follows the data. |
| `--filter name=value` | Keeps matching rows; repeat it and every one has to match. Also `name!=value` and `name~regexp` (RE2, unanchored). Values compare as text; on a list of values `=` means "contains". |
| `--rows <list>` | Chooses the list when the reply has several. The refusal (`E_SELECTOR_AMBIGUOUS`) names them. |
| `--no-header` | Drops the header line. |

- **Names** are dotted paths into the JSON row: `record.name`, `bindings.ticket_id`. A list of values prints joined with commas; a comma inside a value is not escaped. A nested object is refused until you name a field inside it.
- **One line is one row:** tab, newline, carriage return and backslash inside a value print as `\t`, `\n`, `\r` and `\\`. Filters see the value before this escaping.
- **`unevaluated` is not empty and not zero:** a value that the reply marks as not evaluated prints as `unevaluated`; an empty field means that the row has no value there. The mark can be on the row or on any object inside it, and holds for everything below: in an object with `"unevaluated": true` only text (names, the reason) still prints, while numbers, booleans, missing values and nested fields print as `unevaluated`, because a `0` there can be a placeholder. The JSON reply keeps the raw values.
- **Typos are refused:** a column or filter name that no row has ends with exit `2` and the list of fields. The exception is a reply without rows from `list`, `ready`, `grep`, `find ls`, `req ls` or `insights ls`: their rows have no fixed fields, so there is nothing to check the name against, and only the header prints.
- **`ready=false` is not "blocked":** `aira ready --filter ready=false` also returns rows whose readiness was not established. The `verdict` column tells them apart: `unevaluated` for those.
- **Errors, warnings and notices go to stderr**, and the command keeps its own exit code, with the exception below.
- **A filter over an incomplete reply exits `3`:** the warning `W_TRUNCATED` means that the reply did not, or may not, hold every row. The matching rows still print, but no match, or a short list, does not show that there are no others. `aira list`, `find ls`, `req ls`, `ready` and `grep` return at most 50 rows, so narrow the query itself (`aira list status:planned --tsv id`). `aira msg agents` returns the 50 most recently seen, and `confine --list` at most 64 queued jobs. `aira msg ls` does not say whether there are more messages, so a page as long as its `--limit` counts as incomplete. Without `--filter` the warning leaves the exit code alone, so a script that discards stderr does not see that the list is short.
- **Without `--tsv`**, `--filter` prints the JSON reply with only the matching rows, plus `"filter": {"rows": "queued", "before": 12, "after": 3}` next to `data`; over an incomplete reply it also has `"code": "UNEVALUATED"` and `"exit": 3`. Totals inside `data` still describe the unfiltered reply.
- **Order:** `--tsv` takes the next word as its columns, so put positional arguments before it (`aira grep parser --tsv`) or write `--tsv=`.

`confine` launches, `top`, `board`, `tui`, `watch`, `drain`, `msg wait` and `intel` do not take these options, and anything after `--` belongs to the confined command. `msg poll` refuses them together with `--auto-commit`, which would move the cursor past messages that were not printed.

---

## Interactive TUIs and Front Ends

- **`aira board`** — interactive terminal Kanban board for the current project (or an all-projects overview when launched outside an initialized repo).
- **`aira tui`** — interactive project TUI with command palette and inline execution.
- **`aira top`** — machine-wide confinement RAM/CPU/queue monitor (works in any directory).
- **`aira mcp`** — stdio JSON-RPC MCP server exposing project verbs, `aira_confine_kill`, `aira_msg`, and the 5 `aira-intel` tools.
- **`aira skill`** — install the generated Skill (`aira skill install <dir>`) or read any topic of the built-in agent guide (`aira skill guide <topic>`).
- **TTY-aware output:** Commands render human-readable text on an interactive terminal and structured JSON automatically when piped (or when `--json` is passed).
