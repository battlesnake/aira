# What AIRA's same-user checks are for

Everything AIRA runs on one machine runs as one Unix user: the daemon, every agent
session and every job. **AIRA has no security boundary between them.** Its ownership
checks are accident guards: they stop one agent session from touching another's job by
mistake. They do not stop a process that means to.

A process of the same user can always send `kill` to a job, write to its cgroup, or
edit AIRA's files directly. No check in the daemon changes that.

## What separates users

The daemon's socket sits in a directory only its user can open. Other users cannot
reach it, and that is the operating system's permission check, not AIRA's. A real
boundary between agent sessions would need a separate Unix user for each one.

## What each check establishes

A job's supervisor holds its memory booking (its lease) on an open connection to the
daemon. When that connection drops, for example at a daemon restart, the supervisor
reconnects and re-declares the lease.

| Check | Decided from | Guards against |
|---|---|---|
| Re-declaring a job's lease on a live daemon | the peer's pid and start time, read from the kernel, equal to those recorded for the lease | a stale or wrong scope id re-pricing or taking another job's lease |
| Re-declaring after a daemon restart | the same reading, against the supervisor pid in the scope id; for an `aitest` worker, the peer's cgroup is its parent job's | the same |
| `aira confine --kill`, `--front`, `--resize` | the owner name the caller gives, by default its own session | killing or reordering another session's job by a mistyped name |
| `--steal` | nothing: it is a statement of intent | acting on another session's job without noticing |
| `aira confine-session-tier` | nothing: the setter's name is recorded as given | nothing; it is honour-system |

The first two read the process from the kernel, so a wrong scope id is refused. Two gaps
are left, both after a daemon restart. A supervisor that has died and whose pid was reused
cannot be told from the new process with that pid. And a process that requests a new
admission under another job's scope id, before that job's supervisor reconnects, is recorded
as the holder; the job keeps running, but without its booking.

The owner name is a claim: a caller that passes the victim's owner name is believed, and
the daemon log records the name that was claimed.

## What to rely on

- For "which job is mine", rely on the scope id that your own launch printed.
- For "who did this", treat an owner name in the daemon log as a claim. The re-declare
  lines (`re-declare: result=... code=...`) also carry the peer's pid and start time.
- For keeping untrusted code away from your sessions, use a separate user, a container
  or a VM. `aira confine` limits resources; it is not a sandbox.
