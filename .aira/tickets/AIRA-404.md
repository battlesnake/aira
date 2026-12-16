---
{"schema":1,"id":"AIRA-404","project":"aira","title":"entry-v1 v0.53 review nits: worktree-refusal recovery, expired-context lock text, inline syncDir, submodule/separate-git-dir limit","status":"planned","kind":"feature","severity":"P3","assignee":null,"milestone":"v0.54","labels":[],"hold":true,"relations":[]}
---
Review nits on v0.53 (entry-v1, PR #286) left for a later release. Line numbers are at 499519aa.

1. Unopenable-worktree refusal names no recovery. `scanWorktreesHighWater` refuses with `E_ALLOCATION_UNSAFE: cannot open worktree store <dir>` / `cannot list worktree store <dir>` (`internal/entry/write.go:756,764`). The text should name the recovery: fix the directory's permissions, or `git worktree prune` when the worktree is gone.
2. Expired-context lock text. When the command context expires while `acquireEntryLock` waits (`write.go:119-123`), the refusal is `lockTimeoutResult("")`, which says "another aira write holds it". The deadline can expire for another reason (for example a slow git call earlier in the command), so the text should not assert a holder in that case.
3. Inline `syncDir`. `syncDir` (`write.go:266`) only discards `syncDirErr`'s error and has two callers (`write.go:510,1237`); inline it as `_ = syncDirErr(dir)` at each call site.
4. Submodule / `--separate-git-dir` limit. In a git submodule or a `--separate-git-dir` checkout, `create` run from a linked worktree does not see the main checkout's store: `git worktree list` names the git dir, not the checkout. The README and the v0.53 release notes say so (create from the main checkout there). Either add the same sentence to `create`'s help text, or fix it in code by also scanning the checkout named by `core.worktree` for the main worktree record.
