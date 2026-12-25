# Memory watchdog: explicit episode, honest outcomes, victims by cgroup

Status: built, not installed. AIRA-419, WP-09 of `docs/plans/2026-12-24-state-machine-architecture-plan.md`
with its addendum. Review class: two-loop. Amends `2026-08-23-aira-memory-watchdog-design.md` and
`2026-08-24-watchdog-trigger-parity-design.md`.

## Summary for the owner

The watchdog is the only thing that stops an unconfined runaway before the kernel does. After the next
install it behaves as today except that it no longer kills confined jobs through their supervisors, and its
log says what really happened to each victim. A second way of choosing the victim, which works for every
agent and not only Claude, runs beside the current one and only logs. You decide when it takes over.

## What applies at once, in every mode

| Before | Now |
|---|---|
| Timing kept in two counters and two booleans | `watchdogEpisode` (`watchdog_episode.go`): idle, arming, acting, critical, hold. `Sample` takes a reading, `Settle` takes the result of an action, one table declares the edges. Same timing. |
| A supervisor in the victim's tree got SIGTERM and SIGKILL, ending its capped job | Confine supervisors and everything in `aira.slice` are never victims, checked at selection and again before each signal |
| Two copies of the signal code; a survivor was "unresolved" | `signalTree` (`watchdog_signal.go`): `exited`, `killed`, `survived`, `skipped` or `unresolved` per target, read from the pidfd |
| Database rows written before SIGTERM and before SIGKILL | All rows written when the action is over: one `outcome` row for the tree, with every target in it. A `signalled` line or row appears only if a SIGTERM was delivered, and the outcome line counts delivered signals (`signals=term:1,kill:0`), so a victim that left on its own does not read like a kill |
| 8, 16 and 2 GiB fixed | 10.2%, 20.4% and 2.55% of MemTotal, at most 8, 16 and 2 GiB |
| Each action ran `systemctl is-active whale-watchdog` | Removed; the lock between daemons stays |

**Supervisors** are recognised two ways: a running job's scope carries its supervisor's PID, and a queued job's
supervisor by its command line. The command line is opened only for processes named `aira*` or `exe` (a
detached supervisor), because that read can block on a thrashing process.

**Thresholds** (GiB: trip / recover / smallest victim):

| MemTotal | Values |
|---|---|
| 78.55 (this machine, 82362168 kB) | 8 / 16 / 2, exactly as before |
| 80 | 8 / 16 / 2 |
| 72 | 7.34 / 14.69 / 1.84 |
| 16 | 1.63 / 3.26 / 0.41 |

The upper bound is deliberate. The slice ceiling's `freeMin` default is 8 GiB and is refused when it is below
the trip, so a trip above 8 GiB would switch the ceiling off on a larger machine. There was never an
environment override for the thresholds; `AIRA_DAEMON_WATCHDOG_MODE` and `_INTERVAL` work as before.

**Whale interlock.** The `systemctl` half is deleted: no `whale-watchdog` unit exists on this machine
(`LoadState=not-found`, system and user), and no code in any repository under `~/claude` installs one. Its
only remaining effect was to cancel the kill when `systemctl` was slow, which is likeliest under memory
pressure. The lock file half is kept: two daemons with different state directories may both enforce.

## What only observes: choosing the victim by cgroup

`AIRA_DAEMON_WATCHDOG_SELECT_MODE` is `observe` (default) or `enforce`. The rule (`chooseByCgroup`):

1. Candidates are uncapped processes of the daemon's user, outside `system.slice`, `init.scope`,
   `session.slice`, `aira.slice` and the daemon's own cgroup.
2. An agent harness process (named in the session table, `internal/runner/session_owner.go`) and what hosts it
   (terminal, shell, multiplexer) are spared; its children are not. Killing those ends the session, which is
   what the removed systemd-oomd policy did wrong.
3. Trees stay inside one cgroup and are ranked by summed RSS, so sixteen 1.5 GiB workers count as 24 GiB.
4. Within the heaviest tree, the victim is the innermost process whose subtree still holds more than half of
   that whole tree and is not below the smallest victim size.

In observe, each action logs a `watchdog choice:` line beside what the original choice did. In enforce the
original choice does not run; deleting `watchdog_select_ancestor.go`, its test and the mode is one commit.

### Moving to enforce

1. Install this version. Nothing else changes; the daemon logs its mode and thresholds at start.
2. Collect at least five actions, or two weeks, then read
   `journalctl --user -u aira-daemon | grep 'watchdog choice'`. Low memory is rare here (one action between
   2026-12-16 and 2026-12-24), so a deliberate runaway in a quiet hour may be needed: an unconfined test program,
   started from a session of another agent, that grows until available memory falls below 8 GiB.
3. Look for:
   - `only by-cgroup finds a victim`: was that process really the runaway? This is the gap being closed.
   - `differ`: which of the two would you have killed?
   - `only the existing choice`: something is wrongly spared. Do not switch until it is explained.
   - A victim you want to keep: a long-lived user service, or an agent program missing from the session table.
     Cap the service, or add the agent to the table. **Do this for `agentmux.service` first:** on 2026-12-25 its
     processes summed to 2.4 GiB, above the 2 GiB floor and the heaviest candidate on this machine, so a trip
     with no larger runaway would end it.
   - `opencode.exe`: OpenCode keeps its memory in this child process (0.6 GiB), which the table does not spare.
4. Switch: `systemctl --user edit aira-daemon`, add `Environment=AIRA_DAEMON_WATCHDOG_SELECT_MODE=enforce`
   under `[Service]`, restart the daemon. Signals are sent only if `AIRA_DAEMON_WATCHDOG_MODE` is `enforce` too.
   To go back, remove the line and restart.

## Accepted gaps

- A leak in the harness process itself is never stopped, as before. The kernel remains.
- Workers started directly by an agent process are one tree each, so a fan-out of small ones finds no victim.
  Workers under a shared parent (a test runner, make) are summed. Look for `agree: no victim` during a trip.
- An agent missing from the session table is ordinary work: it can be the victim, with its children.
- Supervisors are spared by the watchdog's own signals only. A victim that passes SIGTERM on to its children
  (make, timeout) still ends an `aira confine` below it.
- A job started outside any agent that itself launches an uncapped agent counts as that agent's host and is
  spared.
- Summed RSS counts shared pages once per process, so a forked pool looks larger than it is. It affects
  ranking only.
- A queued job whose `aira` binary has another name is not recognised as a supervisor until it runs.
- `survived` means present when the check ran, up to one second after SIGKILL. A very large process may still be
  releasing its memory.
- A daemon that crashes during an action leaves only the log lines. One that is stopped still writes the rows.
- The slice ceiling still compares `freeMin` with 8 GiB, not with the smaller trip of a smaller machine.
