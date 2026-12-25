# AIRA Code & Repo Intelligence v3 — Hardening, Honest Eval & Zero-Freeze Plan

**Date:** 2026-12-25  
**Status:** Ready to execute once Fable finishes its current Wave 2 non-intel PRs on `origin/master` (do NOT commence building until then)  
**Baseline:**
- Local `master`: `00cab685` (2 unpushed Wave B commits `e6f750a8`, `00cab685` on top of `v0.57` / `26c391b3`)
- Remote `origin/master`: `3110098f` (Fable landed PRs `#295`–`#306`; `w2/redeclare-holder`, `w2/use-counter`, `w2/watchdog-episode` in progress)
- Target branch once Fable finishes: fresh worktree rebased onto latest `origin/master` (resolving any minor `Makefile` / `confine_wait` touchpoints cleanly)

---

## 1. Strategic Re-Alignment (Post-Eval & Post-Review)

Two major realities changed since [2026-12-23-aira-intel-v2-and-5080-eval-plan.md](file:///home/mark/claude/aira/docs/plans/2026-12-23-aira-intel-v2-and-5080-eval-plan.md):

1. **Our own empirical eval settled Arm 3 (`qwen2.5-coder:7b` local LLM scout): CLEAR FAIL.**
   - Across 120 PRs: `-9.7%` File R@10 vs Arm 2 (`-30%` on `aira`), `25.0%` post-repair verifier pass rate (gate `>= 85%`), `18.0s` p95 latency (gate `< 5s`), and contributed to Windows 10 desktop unresponsiveness.
   - **Decision:** Keep `llm_url` off/unconfigured; do not run 7B+ generative LLM loops on this interactive desktop box; remove `qwen2.5-coder:7b-instruct-q4_K_M` from Ollama and consider pruning/gating the unused generative scout/reranker path after Phase 2.
2. **Fable's Part 2 code review surfaced genuine P0/P1 defects in `aira-intel` (verified directly in code), even though its prescription ("scrap everything and use stateless `git grep`") is over-reaction.**
   - **Verified real P0 bugs we MUST fix before promoting `aira-intel` or trusting Arm 2 numbers:**
     - `IDX-1` / `SURF-1`: Go method & qualified calls (`s.foo`, `pkg.Bar`, Rust `mod::fn`) return `callers: {}` with `status: ok` (~97% of Go methods missed).
     - `N2` / `IDX-5`: Arm 2's `+77%` recall lift suffered from commit-history answer leakage (`sqlite.rs:1114-1158` embedded 200 recent `commits` with `"files: ..."` and `path: files.first()`, and `eval()` queried the `HEAD` index where 118/120 target PR commits were embedded!).
     - `IDX-4`: Vector hits hard-code `start_line: 1, end_line: 1` and use mismatched `vec:<id>` keys so RRF never merges vector + text hits.
     - `ARCH-1` / `IDX-2` / `OPS-1` / `OPS-2`: Auto-sync rebases the shared repo index onto whichever caller worktree queried last (thrashing on `fastest-ee`'s 195 worktrees) AND commits `status='building', complete=false` before work starts (taking the whole repo offline during sync and wedging on restart/OOM).
     - `LOG-1` / `LOG-2` / `LOG-3` / `LOG-5` / `LOG-6`: `diagnose` CLI & `--wait --diagnose` send only `StderrPath` (missing pytest/go/cargo stdout failures), Rust 1.95 panics (`thread 'name' (tid) panicked at`) don't match regexes, and OOM/unparsed failures report `status: ok, total_failures: 0`.
   - **Verified real P1 gaps:**
     - `PROTO-1` / `SURF-3`: Failed checkers/plugins and unmatched preflight targets return `ok` with empty lists; failing `edges_plugin` silently deletes all stored plugin edges.
     - `ARCH-4` / `ARCH-3`: Rust crate (`45k` LOC) has zero CI / pre-push coverage and `intel_e2e_test.go` silently skips on missing/stale binary.
     - `ARCH-2`: Blocking `sync`/`embed` RPCs hold `fast_pool` + 1 global `sync_lock` and exceed Go's 15s client timeout.
     - `ARCH-6`: Go duplicates `IntelConfig` validation (396 LOC + 262 test LOC) with rules that already diverge from Rust and break all of `aira` on unknown intel keys.
     - `ARCH-7`: Checkers (`pyright`/`ruff`) execute directly inside `aira-intel.service`'s `MemoryMax=2G` (`OOMPolicy=stop`) cgroup instead of `aira confine`.
     - `SURF-5` / path & secret hardening: Relative paths resolve inconsistently; canonicalize inside worktree root + deny `.env*` + widen secret redaction (`AWS_SECRET_ACCESS_KEY`, etc.).
     - `T6`: Rust tests write into real `$XDG_STATE_HOME/aira/intel-metrics.jsonl`, polluting adoption telemetry.

---

## 2. Win10 + WSL2 Zero-Freeze Guardrails (Mandatory Before Any GPU Re-Run)

The desktop freeze occurred despite Radeon handling display and RTX 5080 handling compute due to **three compounding Windows/WSL2 mechanisms**:
1. **Host RAM starvation:** WSL2 `vmmem` held `71–73 GiB` of `93.6 GiB` host RAM (`~40 GiB` unreturned Linux page cache, no `autoMemoryReclaim`), leaving Windows 10 only `1.6–5.8 GiB` free — so mmap'ing a 4.7 GB GGUF + hammering a 1.44 GB SQLite WAL pushed Windows `dwm.exe`/drivers into host pagefile thrash.
2. **`dxgkrnl.sys` / WDDM global lock contention:** Sustained 10–18s `qwen2.5-coder:7b` inference bursts + uncapped `aira-ollama.service` (no `MemoryMax`, no `CPUQuota`, `OLLAMA_NUM_PARALLEL=2`, `OLLAMA_MAX_LOADED_MODELS=2`) contended on shared Windows 10 WDDM/VidMm kernel locks.
3. **CPU/IO saturation:** Running continuous 56-min embedding + 120 LLM PRs atop a 16-vCPU VM already averaging 13.1 busy cores.

### Required Hardening (Both Host Config & `Makefile` `install-ollama-service`)
- **GPU-specific Win10/WSL2 `dxgkrnl.sys` anti-freeze settings in `~/.config/systemd/user/aira-ollama.service` & `Makefile`:**
  - Lock strictly to RTX 5080 CUDA (`OLLAMA_LLM_LIBRARY=cuda_v13`, `OLLAMA_VULKAN=0`, `OLLAMA_IGPU_ENABLE=0`, `CUDA_VISIBLE_DEVICES=0`, `CUDA_DEVICE_ORDER=PCI_BUS_ID`) — never probe Vulkan or the Radeon display GPU.
  - Break unpreemptible WDDM command buffers (`GGML_CUDA_DISABLE_GRAPHS=1`, `GGML_CUDA_ENABLE_UNIFIED_MEMORY=0`, `LLAMA_ARG_BATCH=256`, `LLAMA_ARG_UBATCH=128`, `LLAMA_ARG_CACHE_RAM=512`) so Windows 10's `dxgkrnl.sys` can preempt smoothly between short GPU bursts.
  - Serialize GPU work and keep 4 GiB VRAM headroom (`OLLAMA_MAX_LOADED_MODELS=1`, `OLLAMA_NUM_PARALLEL=1`, `OLLAMA_GPU_OVERHEAD=4294967296`, `LLAMA_ARG_FIT_TARGET=4096`, `OLLAMA_CONTEXT_LENGTH=4096`, `OLLAMA_KEEP_ALIVE=5m`, `OLLAMA_NO_CLOUD=1`).
- **Drop 7B LLM from routine host use:** Keep only `qwen3-embedding:0.6b` (~639 MB disk / ~1.25 GiB VRAM) for clean Arm 2 re-evaluation; remove `qwen2.5-coder:7b-instruct-q4_K_M` unless explicitly running an isolated experiment.
- **Throttle `aira-intel embed`:** Increase inter-batch sleep (`10 ms -> 50 ms`), cap batch size (`16`), and support `--max-chunks` / resumable bounded passes so no single run hammers the GPU uninterrupted for an hour.
- **Windows-side GPU settings (optional, for even smoother WDDM scheduling):**
  - Confirm NVIDIA Control Panel → `CUDA - Sysmem Fallback Policy = Prefer No Sysmem Fallback`.
  - Check Windows Graphics Settings → **Hardware-Accelerated GPU Scheduling (HAGS)** (reduces `dxgkrnl.sys` CPU-side scheduling contention on Win10 2004+).
  - Optional: cap RTX 5080 power limit on Windows side (`nvidia-smi -pl 260` in elevated Windows PowerShell) if heavy compute causes transient power/PCIe stalls.

---

## 3. Execution Phases (Deferred Until Fable Finishes Current Repo Work)

### Phase 0 — Rebase & Compatibility Alignment (~1 hr)
1. Rebase `e6f750a8` + `00cab685` onto latest `origin/master` in a dedicated worktree (never root `master`).
2. Align with Fable's landed `PR #304` (`AIRA-416`, `aira confine --wait` exit status) and `w2/use-counter` (make sure `aira intel` verbs feed AIRA's unified cross-harness use counter instead of maintaining conflicting telemetry).
3. Review Fable's `PR #300` (`PeerTextNotice` in `internal/core/msg.go` & `internal/core/skill.go`) with owner before changing; flag for owner approval if softening the peer-text banner.

### Phase 1 — P0 Correctness & Honesty Fixes (~1 wave, 3 parallel workers + verifier)

#### Workstream 1A: Accurate Callers, Clean Vector Fusion & Leak-Free Eval (`intel-parse`, `intel-store`, `intel-tools`, `intel-scout`)
- **`IDX-1` / `SURF-1` (Callers & Blast Radius):**
  - Bump `SCHEMA_VERSION` (`2 -> 3`); add indexed `dst_name` column to `edges` holding the trailing identifier segment (`s.evaluateAdmitQueue` -> `evaluateAdmitQueue`, `codes.ExitForCode` -> `ExitForCode`, `mod::fn` -> `fn`).
  - Resolve qualifier against the file's imports (`Go` package alias, `Rust` `use`, `Python` `import`) to tag exact matches `ast` and unresolved trailing-name matches `name` (with `same_name_definitions` count + explicit note, never silently empty!).
  - Add real-SQLite integration tests for Go method calls, cross-package Go calls, Rust `module::fn` calls, and Python `self.svc.method()` calls.
- **`IDX-4` (Vector Hit Fidelity & RRF Merging):**
  - Join vector hits back to `doc_sections` / `ledger_entries` at query time by stable content key (not changing `rowid`), restoring real `start_line..end_line`, applying overlay/deletion filtering, filtering by active `embed_model`, and emitting the exact same canonical key (`doc:<path>:<line>:<slug>`) so RRF merges text + vector hits.
- **`IDX-5` / `N2` (Leak-Free Evaluation):**
  - Stop embedding raw `commits` rows with `"files: ..."` as `path: files.first()` in `list_embeddable_chunks` (embed `doc_sections` + `ledger_entries`, and optionally symbols — not commit file-lists that leak PR answers!).
  - Fix `eval()` so each PR case excludes any commit `>= parent_sha` (or evaluates against a clean `parent_sha` snapshot) AND adds a plain `git grep` reference arm in `docs/dev/aira-intel-eval-matrix.py`.

#### Workstream 1B: Non-Blocking Base Index, Fixed Auto-Sync & Async Jobs (`intel-store`, `intel-server`, `internal/intelclient`)
- **`ARCH-1` / `IDX-2` / `IDX-3` / `OPS-1` / `OPS-2` (Zero-Outage Sync & Base Pinning):**
  - Pin shared base sync strictly to the repository's default branch ref (`refs/heads/main` or `refs/heads/master`, read from common dir) — NEVER rebase to a caller worktree's feature branch HEAD.
  - Delete the `overlay_files >= 25` auto-sync trigger; trigger only when the default branch ref moved (debounced).
  - Never write `status='building'` or `status='error'` over an existing ready index: keep serving the last complete WAL snapshot through a dedicated reader connection while sync writes atomically in its final transaction; record `last_sync_error` as a separate diagnostic field.
- **`ARCH-2` (Async Long Jobs & Per-DB Locks):**
  - Replace the single global `sync_lock` with per-repo locks.
  - Move `sync` and `embed` off `fast_pool` onto a dedicated background job slot per repo (start-or-join, status/progress via `intel status`), eliminating 15s/30s client timeouts and fast-pool starvation.
- **`T6` (Test Telemetry Isolation):**
  - Disable/redirect `intel-metrics.jsonl` writes in unit/integration tests unless explicitly configured via temp env dir.

#### Workstream 1C: Accurate Log Diagnosis, Checker Honesty & Path/Config Hygiene (`intel-log`, `intel-tools`, `cmd/aira`, `internal/app`)
- **`LOG-1` / `SURF-4` / `LOG-2` / `LOG-3` / `LOG-5` / `LOG-6` (Log Diagnosis):**
  - Stop Go (`cmd/aira/confine_wait.go`, `cmd/aira/intel.go`) from replacing `job_name` with `StderrPath`; always pass `job_name` (or both stdout + stderr paths) so Rust reads both streams, and print diagnosis clusters in `--wait --diagnose` human output.
  - Update Rust panic regexes (`cargo.rs`, `generic.rs`) to accept optional ` (\d+)` thread ID (Rust 1.95 format) with real captured fixtures.
  - Fix Go parser (`go_test.rs`) to handle `=== CONT`, `go test -json`, `go build`, `go vet`, and race stacks cleanly.
  - Pass `exit_code` and `terminated_by` into `diagnose`: surface OOM/signal kills as the primary cluster; if nothing parsed on a failed job, return `status: unevaluated` + tail excerpt (NEVER `ok` with 0 failures!).
  - Run all matchers and merge; do not count pyright `warning` as failure; treat plugins as additive rather than suppressing built-ins.
- **`PROTO-1` / `SURF-3` (Checker, Plugin & Preflight Honesty):**
  - Replace `checkers_run: []string` with structured `{name, outcome: ran|failed|timed_out|skipped, detail}`; derive `unevaluated`/`partial_facts_only` honestly when any checker fails/times out or none are configured.
  - Make `run_edges_plugin` return `Result`; on error preserve prior stored plugin edges and surface a warning/diagnostic instead of deleting them!
  - Resolve `preflight` targets cleanly (returning `E_NOT_FOUND` / `unresolved[]` instead of silent empty `ok`).
- **`ARCH-7` / `SURF-5` / `ARCH-6` / `T5`:**
  - Route repo checkers (`pyright`/`ruff`/`clippy`/`go vet`) through `aira confine` (or Go-side confined execution) instead of running inside `aira-intel.service`'s `MemoryMax=2G` cgroup.
  - Canonicalize all relative paths in `intelclient` before sending; enforce worktree boundary (reject `..`/symlink escapes and `.env*` secret files) and expand secret redaction patterns (`AWS_SECRET_ACCESS_KEY`, bearer tokens, private key headers).
  - Collapse Go's duplicate 396-line `internal/app/intel_config.go` into an opaque JSON-object check so `aira-intel` is the single config validator (deletes ~650 LOC of duplicate Go code and prevents intel schema additions from breaking core `aira`!).

### Phase 2 — Rust CI Gate & Honest Empirical Evaluation
1. **`ARCH-4` / `ARCH-3` (CI & Install Safety Net):**
   - Add a dedicated GitHub Actions job in `.github/workflows/ci.yml` running `cargo fmt --check`, `cargo clippy -D warnings`, `cargo test`, `cargo build`, and `TestGoRustIntelLiveUnixSocketE2E` with `AIRA_INTEL_BIN` set (fail-closed if binary is missing or older than Rust sources).
   - Fix `Makefile` `install` so a failed Rust build fails loudly instead of silently restarting the old daemon.
2. **Clean Leak-Free Retrieval Re-Eval (Arm 0 vs `git grep` vs Arm 1b vs Clean Arm 2):**
   - Re-run `docs/dev/aira-intel-eval-matrix.py` with commit-leakage removed and `IDX-4` vector fusion fixed, using hardened `aira-ollama.service` (`MemoryMax=3G`, `CPUQuota=200%`, `OLLAMA_NUM_PARALLEL=1`, `qwen3-embedding:0.6b` only).
   - Publish honest results in `docs/dev/2026-12-25-aira-intel-eval-results.md`.
   - **Arm 2 promotion gate (strict):** Keep/promote `embed_url` ONLY if clean leak-free Arm 2 beats Arm 1b by `>= +10%` relative Recall@10 with zero Windows desktop stutter. If clean lift is `< +10%`, keep `aira-intel` 100% CPU-only (0 MiB VRAM) and drop Ollama/embedding maintenance overhead!
3. **Mandatory 10-Task Real-Agent A/B Benchmark (`N3`):**
   - Replay 10 real past tasks (across `aira`, `fastest-ee`, `stoner`, `flavour`) with vs without hardened `aira-intel` on the same model, measuring **turns, total input/output tokens, wall time, and correctness**.
   - Pre-committed decision rule (written before running): keep each tool/op that saves `>= 15%` tokens or turns with equal-or-better correctness; prune any tool/op that adds cost without lift (including `scout` / `rerank` / `scip` if unused or beaten by `inspect`+`docs`+`impact`+`diagnose`).

### Phase 3 — Release & Rollout (`v0.58+`)
- Ship via PR with green Go + Rust CI, autonomous release tag per `autonomous-delivery.md`, and run `./install.sh` to update local binaries and registered repos.

---

## 4. Swarm Model Allocation (User Directive, 2026-12-25)
- **Primary workers & reviewers:** Pin Phase 1–2 implementation workers, verifiers, and review passes to **Gemini Carbon** (`gemini-4-carbon-high`, or `gemini-4-carbon-medium` for lighter/mechanical tasks; `monitor` on `gemini-4-carbon-low`) to conserve Neon/Claude quota ahead of the next refill.
- **Cross-lineage build review:** Pair Carbon build/review passes with `codex` MCP (`astra`/`sol`) for orthogonal second-lineage verification before merge.
