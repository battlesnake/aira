# Remove the AIRA-installed systemd-oomd kill policy (AIRA-414, plan WP-02)

Date: 2026-12-24. Supersedes sections 2 and later of
[`2026-08-25-aira-owns-oomd-delegation-design.md`](2026-08-25-aira-owns-oomd-delegation-design.md)
as far as they give systemd-oomd a pressure policy. Memory delegation, the inotify limit and the
sudo re-exec in that spec stand.

## Problem

`sudo aira install` set `ManagedOOMMemoryPressure=kill` on `user-<uid>.slice` with a limit of 40%
over 10 s. Memory pressure is time spent stalled, not shortage, and a job working at its own cap
stalls by design. In nine days oomd killed 15 cgroups, nine of them whole agent sessions, with
25 to 43 GiB available (`docs/plans/2026-12-24-resource-strategy-data.md`).

## Change

1. **Stop writing it.** The `user-slice-oomd.conf` and `user-service-oomd.conf` assets and the two
   threshold lines in `aira-oomd.conf` are deleted. `SwapUsedLimit=100%`, the `session.slice`
   protection, `Delegate=yes` and the inotify limit stay.
2. **Retire what an earlier version wrote.** A root install renames each old file to
   `<name>.retired-by-aira`. systemd reads only `*.conf`, so the policy is out of its view, and the
   leftover is the evidence `--status` needs to say "removed". One rename is atomic; a delete plus a
   record would be two steps. Then: `systemctl daemon-reload`, then a systemd-oomd restart, in that
   order, because oomd takes its policy from systemd when it starts.
3. **Only files AIRA wrote.** The file must be regular, owned by root, not a symlink, and carry the
   AIRA marker on its first line, the same test as for overwriting. Anything else stays as it is and
   the install exits non-zero naming the file. A missing directory is not created.
4. **systemd-oomd is no longer required.** It is restarted only if it is running and its settings
   changed, or if an earlier restart left it `failed`. A machine without it, or with it stopped on
   purpose, installs cleanly.
5. **Status, one fact per line.** Each remaining drop-in has its own state (up to date, stale,
   missing, not applied, foreign, unevaluated). The kill policy has one:

| State | Established by |
|---|---|
| `present-obsolete` | an old file is there, or systemd still has it loaded (`DropInPaths`) |
| `unevaluated` | a file could not be read or is not AIRA's, or systemd did not answer |
| `removed` | neither of the above, and a retired copy exists |
| `never-installed` | neither of the above, and no retired copy |

A file deleted by hand leaves no trace and reads `never-installed`.

The live policy systemd holds for the two units is printed beside it, whoever set it.

The resulting kill model is stated once, in
[the confine guide](../../guide/confine-and-aitest.md#what-can-kill-a-process-for-memory).

## Not solved here

**Ubuntu's own policy remained**, reported but not changed. The owner approved overriding it on
2026-12-27; see the next section.

**Interim risk.** Until WP-09 the daemon watchdog considers only processes descended from one named
`claude`. An uncapped runaway started from any other harness is left to the kernel.

## The distribution's policy (AIRA-424)

Ubuntu's `systemd-oomd` package sets `ManagedOOMMemoryPressure=kill` at 50% (20 s) on
`user@.service`, where agent sessions live. The root install overrides it with one more drop-in,
`user@.service.d/90-aira-no-oomd-kill.conf`, containing `ManagedOOMMemoryPressure=auto` only. It goes
through the same validate, publish, reload and oomd-restart path as the other drop-ins.

- **When.** systemd reports `kill` for the invoking user's `user@<uid>.service` and the last loaded
  file that sets it is not one an earlier AIRA wrote. Once present, the file is kept current. If
  systemd does not answer, nothing is written and the install says `need unevaluated`; that is not a
  failure, because a systemd older than 247 has no such property.
- **The name.** systemd applies drop-ins in order of file name across `/etc`, `/run` and `/usr/lib`,
  so the name must sort after `10-oomd-user-service-defaults.conf`. It must not be the retired name.
- **No restart of the user manager.** Measured on systemd 255 in a container with a running
  `user@1000.service`: `systemctl daemon-reload` alone changes the live value from `kill` to `auto`
  and makes systemd-oomd drop the cgroup from its monitored list; the user manager keeps its PID and
  start time. Writing the file without a reload changes nothing. The systemd-oomd restart that
  follows was not needed there; it stays because every oomd drop-in shares that path. A test holds
  the root leg to a fixed list of commands.
- **Read back.** After the reload the policy is read again. If another file still wins, the install
  exits non-zero and names it.
- **Dry run** asks systemd nothing, as before, so it prints the condition, not a verdict.
- **Undo.** There is no uninstall path. Delete the file and run `systemctl daemon-reload`.

## Left alone, and why

- **The watchdog's `whale-watchdog` check.** The plan deletes it here; the brief allows that only if
  it is unreferenced. It is on the live kill path (`realWatchdogInterlock`), and removing it changes
  when the watchdog may kill. That belongs to WP-09.
- **`whale.slice` handling in install** (`--allow-overcommit`) and in slice resolution: in use.
- **The oom-steer default.** The comment and the 2026-11 specs say off. The 2026-12-02 plan (line
  117) says enforce by default, and the commit that made the change updated the test. The intent is
  not unambiguous, so code and comment are unchanged.

## Risks and tests

- *Removing a file AIRA did not write*: marker-less, symlinked and wrongly-owned files, all kept.
- *Claiming "removed" while systemd still enforces it*: a failed `daemon-reload` leaves the path in
  `DropInPaths`; status says `present-obsolete` and the next root install reloads again.
- *A failed oomd restart*: reported, non-zero exit, retried while the unit is `failed`. Accepted gap:
  if the restart fails and the old process survives, only that run reports it.
- *Failing a machine without oomd*: covered. *Starting an oomd the owner stopped*: covered.
