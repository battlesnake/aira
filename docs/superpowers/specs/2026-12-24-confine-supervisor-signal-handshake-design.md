# Confine supervisor: untimed setup handshake, and signals while queued

**Date:** 2026-12-24. **Ticket:** AIRA-415 (WP-04 of the
[state-machine plan](../../plans/2026-12-24-state-machine-architecture-plan.md)).
Closes `handshake-timeout-fake-127` and `no-signal-handling-before-admission`.

## Problems

1. The supervisor waited 1 s for the setup process's handshake, then closed the pipe
   and carried on. On a CPU-starved box setup took about 13 s, failed to write to the
   closed pipe, exited 127, and that 127 was reported as the command's own exit.
2. SIGINT and SIGTERM were caught only after admission. A signal to a queued job's
   supervisor killed it on the default disposition: no `ran=no` line, no run report,
   and a detached job's record reads `outcome-unknown` for good.

## Behaviour (both the real-cgroup and the ci-shim path)

| Signal arrives | Outcome | Lease and scope |
|---|---|---|
| before the admit request, or while queued, or before the grant is taken up | `ran=no code=U_ADMIT_CANCELLED admission=cancelled`, exit 3 | connection dropped (the daemon dequeues the job) or the won lease closed; no scope is created |
| from then to the release of the child | `ran=no code=E_CONFINE_UNAVAILABLE`, exit 4 (unchanged) | scope killed and removed, lease closed |
| after release | unchanged: the job ran, `terminated-by=supervisor-signal:...` | unchanged |

- `U_ADMIT_CANCELLED` is reused, not a new code: a queued `confine --kill` already gives
  it, and it means the same thing (deliberately not run, no verdict).
- ci-shim also catches SIGUSR1, the daemon's fail-fast sweep. Before launch it gives
  `E_ADMIT_FAILFAST_TRIPPED`, the code a queued sibling already gets.
- The handshake is read to EOF. Setup holds the only write end, so EOF means it reported
  or it died. There is no bound of its own: `--timeout` starts at release by design, and a
  signal, a cancelled context or `confine --kill` ends the wait by killing setup.
- No valid handshake means setup did not complete, so the target cannot have run: the
  launch ends `E_CONFINE_UNAVAILABLE`, `ran=no`. Setup that fails its own scope check now
  sends nothing, so it lands here too. A valid handshake that says a priority did not
  apply still runs, with `priorities=unverified`.
- Every launch that fails after the admission call leaves exactly one never-ran run
  report. One deferred call replaces the per-site calls, which had missed most sites.

## How

The signal source is installed before the launch gate. `cancelOnConfineSignal` watches it
until admission returns and cancels the admission context; its stop function returns the
signal it saw, draining the channel, so none is lost before the existing handler takes
over the same channel. The launch function is not restructured: WP-20 replaces it.
Deleted: `ConfineRequest.HandshakeTimeout`, the timer, its goroutine and early close.

## Risks and tests

`confine_supervisor_signal_linux_test.go` drives both paths through the `confineDeps` seam:
each row of the table (while queued: real admission client, real SIGTERM), slow setup, setup
dying without a handshake, and a real detached supervisor process signalled while queued.

## Not covered (accepted)

- A signal during preflight (slice resolution, before the launch gate, milliseconds) still
  uses the default disposition, as does one between the two attempts of `--retry-on-oom`.
- A `--retry-on-oom` second attempt cancelled while queued prints `ran=no` although the
  first ran, as every other refusal of a second attempt already does (WP-20).
- Setup that is stopped but alive holds the launch until someone ends it.
- SIGHUP and SIGQUIT to a foreground supervisor keep their default action.
