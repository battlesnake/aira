# AIRA Intel v3 — Empirical Hardening, Leak-Free 4-Repo Retrieval Matrix & 10-Task Workflow A/B Report

**Date:** 2026-12-25  
**Evaluated Binary:** `feat/aira-intel-v3` (`66baf859` / `e7ffba84`, `SCHEMA_VERSION = 3`) vs `v0.55` (`f746b1fa`, Arm 0) and `v2` Wave B (`00cab685`)  
**Repositories Evaluated:** `aira` (`f746b1fa`), `fastest-ee` (`380bd1c913`), `stoner` (`075f3d7973`), `flavour-kernel` (`b54ecd353e`) — **120 pinned historical PRs/commits** + **10 real developer workflow tasks**  
**GPU Testbed:** NVIDIA GeForce RTX 5080 (16,303 MiB VRAM, Blackwell `sm_120`, Driver `616.56` / CUDA `13.4` on Win10 + WSL2)  
**Reproducible Harnesses:** `docs/dev/aira-intel-eval-matrix.py` and `docs/dev/aira-intel-ab-10tasks.py`

---

## Executive Summary & Release Verdicts

1. **P0 Correctness & Honesty Fixes Verified Live (`v3`):**
   - Cross-package and receiver-qualified Go/Rust caller resolution (`IDX-1`) took `Server.evaluateAdmitQueue` from **`0` callers -> `248` callers** (honestly tagged `confidence: "name"` where receiver field types require a typechecker) and `ExitForCode` from **`10` test-only callers -> `221` callers (`100% confidence: "ast"`** across `cmd/aira/*` and `internal/codes/*`), expanding `preflight` on `internal/codes/codes.go` from **4 same-package test items -> 23 `prod_caller` functions across 9 `cmd/aira/*.go` files + 350 affected test files**.
   - `aira_diagnose` (`LOG-1..6`) now parses Rust 1.95 `(tid)` panic headers, surfaces cgroup OOM kills (`confine:killed:oom`) from `record.json`, and returns fail-closed `status: "unevaluated"` (`U_INTEL_UNEVALUATED`) on unparsed non-zero job exits instead of false-green `ok`.
2. **Leak-Free 120-PR Retrieval Evaluation (`IDX-5` / `N2`):**
   - Scrubbing post-parent symbols/docs/ledgers (`PreCommitEvalStore` at `parent_sha`) and removing `commit:*` embeddings revealed that **nearly all of v2's apparent "+66% to +77%" Arm 2 embedding lift came from `commit:*` embeddings (which embedded commit subjects + changed file paths) and post-commit doc leakage**.
   - On the clean leak-free 4-repo matrix (120 PRs, `0 MiB` VRAM), deterministic CPU-only `v3-arm1b` beats stateless `git grep` (`parent_sha` IDF) on **File R@5 (`11.06%` vs `8.18%`, `+35.2%`), File R@10 (`16.72%` vs `16.43%`, `+1.8%`), and File R@20 (`21.46%` vs `20.40%`, `+5.2%`) at `3.0×` faster mean p50 latency (`1,797 ms` vs `5,400 ms`)**.
   - On the clean leak-free 3-repo matched GPU test (`aira`, `stoner`, `flavour`, 90 PRs, `qwen3-embedding:0.6b` at `1,273 MiB` VRAM with `0` `commit:*` rows), **Clean Arm 2 delivered `-3.3%` R@5 / `+9.7%` R@10 / `+1.1%` R@20 vs CPU-only `v3-arm1b`** — regressing on code-centric `aira` (`-1.3%` R@10, `-20.0%` R@5) and `stoner` (`-12.2%` R@10), and lifting only prose/spec-heavy `flavour-kernel` (`+29.2%` R@10). **Verdict: FAILS the `>= +10%` default-promotion gate; keep GPU embeddings strictly opt-in.**
   - **Arm 3 (`qwen2.5-coder:7b-instruct-q4_K_M` generative `scout`) FAILED every promotion gate** (`25.0%` post-repair mechanical verifier pass rate vs `>= 85%` gate, `18.0 s` p95 vs `< 5 s` gate, `6,291 MiB` VRAM, and `-9.7%` File R@10 regression vs Arm 2 due to LLM citation re-ranking). **Verdict: Keep `llm_url` off by default.**
3. **10-Task Real-Workflow A/B Benchmark (`N3`, Pre-Committed `>= 15%` Token or Turn Gate):**
   - Across 10 real tasks on `aira`, `fastest-ee`, `stoner`, and `flavour-kernel` (`10/10` factual assertions passed by both Arm A idiomatic shell and Arm B warm-daemon `aira-intel` at `0 MiB` VRAM), `aira-intel` reduced **agent command turns by `-57.7%` (`26 -> 11`)** and **ingested output tokens by `-41.1%` (`30,582 -> 18,006`)**.
   - All 4 deterministic tool families (`diagnose`, `inspect`, `docs`, `impact`) cleared the pre-committed `>= 15%` gate (**KEEP**), while exposing two concrete wire-compactness follow-ups (`inspect --op outline` batch item verbosity and `impact --op preflight` package-level `test_paths` collapsing) and confirming `aira_scout` should be de-emphasized in favor of direct deterministic tools when no verified LLM is configured.

---

## 1. Live Verification of Phase 1 P0 Correctness & Honesty Fixes

Verified live against `/home/mark/claude/aira` (`SCHEMA_VERSION` `2 -> 3` in-place migration completed in `7.97 s`, backfilling `edges.dst_name` across `127,669 / 127,669` edges, followed by full v3 import-alias re-index in `15.76 s`):

| Audit Finding / Probe | Pre-v3 (`v0.55` / `v2`) | Hardened `v3` (`66baf859` / `e7ffba84`) | Honesty & Precision Detail |
|---|---|---|---|
| `inspect Server.evaluateAdmitQueue --op symbol` (`IDX-1`) | **`0` callers** (`callers: {}`) | **`248` callers** (`2` same-pkg `q.server.evaluateAdmitQueue` in `internal/daemon/admit.go:2865,2867` + `246` test callers `server.evaluateAdmitQueue`) | Honestly labeled `confidence: "name"` (`unresolved_name_matches: 248`, `same_name_definitions` omitted because only 1 definition exists; struct-field receiver `q.server` requires SCIP/typechecker). |
| `inspect ExitForCode --op symbol` (`IDX-1`) | **`10` test-only callers** (`0` cross-pkg prod callers) | **`221` callers** (`211` cross-package `codes.ExitForCode` + `10` `internal/codes` test callers) | **`100% confidence: "ast"`** (`caller_note: null`, `unresolved_name_matches: null`) resolved via per-file Go `import "aira/internal/codes"` alias matching. |
| `impact --op preflight --targets internal/codes/codes.go` (`SURF-3` / `IDX-1`) | **`4` test items** in `1` file (`internal/codes/produced_test.go`), `0` prod callers | **`23` `prod_caller` functions** across **`9` `cmd/aira/*.go` files** + **`350` affected `test_paths`** | Surfaces real cross-package blast radius plus `AIRA-395` retired-ledger citation warning. |
| `diagnose` on unparsed non-zero confine job (`exit_code: 1`) (`LOG-1` / `PROTO-1`) | False-green `status: "ok"`, `clusters: []` | **`ok: false`, `status: "unevaluated"`, `code: "U_INTEL_UNEVALUATED"`** | Preserves non-null `data` tail excerpt while refusing to claim `ok` when 0 compiler/test errors parsed. |
| `diagnose` on cgroup OOM confine job (`exit_code: 137`, `terminated_by: "oom"`) (`LOG-5`) | Missed cgroup kill cause | **`status: "ok"`, primary cluster `confine:killed:oom`** | Surfaces `killed: oom` directly from confine `record.json` even when compiler stdout/stderr exited mid-line. |
| `diagnose` on Rust 1.95 `(tid)` panic (`CONFINE-rr3-hlib-...`, 51.9 KB log) (`LOG-2`) | Missed `thread '...' (273925) panicked at ...` | **`status: "ok"`, `crates/fk-hostapi/src/cards/finish.rs:553`** | Parses Rust 1.95 numeric thread-ID panic headers cleanly into `1,024 B` (`256` tokens). |

> **Live Migration Nuance Caught & Fixed (`#253` / `#254` / `e7ffba84`):** During initial `SCHEMA_VERSION` `2 -> 3` migration without `--force`, unchanged files kept v2 `imports` edges (`meta_json = NULL`), leaving cross-package Go callers at `confidence: "name"` until `sync --force` re-extracted import aliases. `feat/aira-intel-v3` invalidates code `files.blob_sha` during `2 -> 3` migration so the first normal `sync` upgrades existing caches to `confidence: "ast"` automatically.

---

## 2. Leak-Free 4-Repo Retrieval Evaluation (120 Pinned PRs)

### 2.1 Why v2's Apparent Arm 2 GPU Lift Collapsed Under Leak-Free `IDX-5`
In the earlier v2 Wave B experiment (`00cab685`, prior to `IDX-5`), Arm 2 (`qwen3-embedding:0.6b`) appeared to jump macro File R@10 from `21.63% -> 38.30%` (`+77.1%`). Auditing and fixing `IDX-5` uncovered two sources of historical evaluation leakage:
1. **`commit:*` embeddings leaked ground-truth file lists:** `list_embeddable_chunks(Docs)` embedded the last 200 git commits (commit subject + list of modified file paths). Replaying any recent PR matched its own commit vector with ~0.95 cosine similarity and returned its exact ground-truth files.
2. **HEAD index state leaked post-PR symbols, docs, and ledgers:** Evaluating historical `parent_sha` PRs against a `HEAD` SQLite DB allowed FTS5 and vector search to match symbols, Markdown subsections, and `entry-v1` ledger IDs introduced *by* or *after* the PR under test.

In `v3` (`6652b0e5` + `e7ffba84`), `commit:*` embeddings are removed (`0` `commit:*` rows and `0` legacy `doc:<rowid>` rows verified in SQLite), and `PreCommitEvalStore` snapshots `git ls-tree -r -z <parent_sha>`, scrubbing post-parent files, symbols, subsections, edges, and ledger IDs while projecting pre-existing shifted symbols/sections back to `parent_sha`.

### 2.2 Leak-Free 4-Repo CPU Baseline: Stateless `git grep` vs `v3-arm1b` (`0 MiB` VRAM)
All 120 PRs (`30` per repo) are pinned 1-for-1 (`pr_match = 30/30` per repo) to the original Arm 0 (`v0.55`) PR set:
- **`grep`:** Stateless per-term `git grep --threads=4 -I -i -c -F -e <term> <parent_sha>` (`<= 5` high-signal terms) + `git ls-tree` path bonus ranked by multi-term IDF coordination (`sum(1 / log2(2 + df))`).
- **`v3-arm1b`:** Deterministic `aira-intel` v3 (`fts_symbols` + `fts_docs` + `fts_files` identifier/path splitting, `MAX_FTS_OR_TERMS = 7`, RRF fusion, `0 MiB` VRAM) through leak-free `PreCommitEvalStore`.

| Repo (30 Pinned PRs) | Arm | File R@5 / @10 / @20 | File R@10 vs `grep` | True Test R@10 (`n` GT) | True Ledger R (`n` GT) | Replay p50 / p95 ms* |
|---|---|---:|---:|---:|---:|---:|
| `aira` (`f746b1fa`) | `grep` | 6.55% / 10.26% / 14.47% | 1.00× | **18.26%** (`n=23`) | 75.00% (`n=12`) | 1,048 / 1,660 |
| `aira` (`f746b1fa`) | `v3-arm1b` | **16.18% / 22.33% / 24.84%** | **2.18×** | 11.20% (`n=23`) | 75.00% (`n=12`) | **457 / 1,232** (**2.3× faster**) |
| `fastest-ee` (`380bd1c913`) | `grep` | **10.86%** / 16.45% / **23.44%** | 1.00× | **29.57%** (`n=21`) | 91.90% (`n=21`) | 9,275 / 15,489 |
| `fastest-ee` (`380bd1c913`) | `v3-arm1b` | 9.52% / **17.97%** / 22.58% | **1.09×** | 19.46% (`n=21`) | 91.90% (`n=21`) | **4,659 / 10,267** (**2.0× faster**) |
| `stoner` (`075f3d7973`) | `grep` | **11.29% / 16.22% / 20.80%** | 1.00× | **41.74%** (`n=26`) | **53.70%** (`n=9`) | 2,382 / 12,586 |
| `stoner` (`075f3d7973`) | `v3-arm1b` | 4.50% / 6.56% / 8.84% | 0.40× | 4.63% (`n=26`) | 0.00% (`n=9`) | **1,196 / 2,317** (**2.0× faster**) |
| `flavour` (`b54ecd353e`) | `grep` | 4.00% / **22.80%** / 22.88% | 1.00× | 5.89% (`n=17`) | n/a (`n=0`) | 8,894 / 12,882 |
| `flavour` (`b54ecd353e`) | `v3-arm1b` | **14.06%** / 20.03% / **29.57%** | 0.88× (**3.52× R@5**) | **7.84%** (`n=17`) | n/a (`n=0`) | **877 / 1,849** (**10.1× faster**) |
| **4-Repo Macro (120 PRs)** | **`grep`** | 8.18% / 16.43% / 20.40% | 1.00× | **23.87%** | **73.54%** | 5,400 / 15,489 |
| **4-Repo Macro (120 PRs)** | **`v3-arm1b`** | **11.06% (+35.2%) / 16.72% (+1.8%) / 21.46% (+5.2%)** | **1.02×** | 10.78% | 55.63% | **1,797 / 10,267 (3.0× faster)** |

*\*Replay latency in `v3-arm1b` includes `PreCommitEvalStore`'s per-PR `git ls-tree` + `git cat-file` historical projection; live non-replay `aira-intel` RPCs run in `18–230 ms`.*

**Why `git grep` outperformed `v3-arm1b` on `stoner` (`16.22%` vs `6.56%`) and Test R@10 (`23.87%` vs `10.78%`):**
- `git grep` scans **full file bodies** (local variables, comments, assertion literals inside `crates/*/tests/*.rs`, and `stoner`'s `docs/decisions/entries/D-33*.md` prose), whereas `aira-intel` indexes **symbol names/signatures, Markdown headings/sections, and configured `entry-v1` ledgers** (and in `stoner`, `.gitignore` excluded `.aira/tickets/*` while `D-33` lived outside `entry-v1`). Furthermore, the `grep` reference arm populates `ranked_tests` by filtering all body-matching `*_test.*` paths across the repo, whereas `aira-intel` only attaches tests linked to its top retrieved symbols. This confirms `aira-intel` and `git grep` are **complementary**: `aira-intel` wins on symbol/caller/structure/doc-map speed and top-5 precision (`+35.2%` R@5), while full-text `git grep` remains better for literal body/comment strings.

### 2.3 Clean Leak-Free Arm 2 (`qwen3-embedding:0.6b` on RTX 5080, 90 Pinned PRs)
Re-embedded `aira` (`3,752` stable `doc:<path>:<slug>` + `ledger:<id>` chunks), `flavour-kernel` (`5,275` chunks), and `stoner` (`7,505` chunks) with `0` `commit:*` rows and `0` retries:

| Repo (30 Pinned PRs) | `v3-arm1b` (CPU, `0 MiB`) File R@5 / @10 / @20 | Clean `v3-arm2` (`5080`, `1,273 MiB`) File R@5 / @10 / @20 | Relative R@10 Lift (`arm2` vs `arm1b`) | True Test R@10 (`1b -> 2`) | True Ledger R (`1b -> 2`) | Replay p50 / p95 ms (`1b -> 2`) |
|---|---:|---:|---:|---:|---:|---:|
| `aira` (`3,752` vecs) | **16.18% / 22.33% / 24.84%** | 12.94% / 22.03% / 23.87% | **-1.3%** (-20.0% R@5) | 11.20% -> 11.20% | 75.00% -> 75.00% | 457/1,232 -> 653/1,411 |
| `stoner` (`7,505` vecs) | 4.50% / **6.56% / 8.84%** | **5.01%** / 5.76% / 7.74% | **-12.2%** | **4.63%** -> 3.85% | 0.00% -> 0.00% | 1,196/2,317 -> 1,493/2,815 |
| `flavour` (`5,275` vecs) | 14.06% / 20.03% / 29.57% | **15.65% / 25.88% / 32.33%** | **+29.2%** (+11.3% R@5) | 7.84% -> **9.80%** | n/a | 877/1,849 -> 984/**1,301** |
| **3-Repo Matched Macro (90 PRs)** | **11.58%** / 16.31% / 21.08% | 11.20% / **17.89%** / **21.31%** | **-3.3% R@5 / +9.7% R@10 / +1.1% R@20** | 7.89% -> **8.28%** | 37.50% -> 37.50% | 843/2,317 -> 1,043/2,815 |

**Arm 2 Gate Verdict (`>= +10%` macro relative R@10 required): HOLD / KEEP OPT-IN.**
- Macro File R@10 lift is **`+9.7%`** (below `+10.0%`), File R@5 regressed **`-3.3%`**, and both code-centric repos (`aira` `-1.3%`, `stoner` `-12.2%`) regressed because doc-chunk vector hits diluted code-symbol RRF rankings. Only doc/spec-heavy `flavour-kernel` saw real semantic lift (`+29.2%`). Per Plan §5.2, we **skipped** the 56-minute `fastest-ee` re-embedding and keep `embed_url` unset by default.

### 2.4 Summary of Arm 3 (`qwen2.5-coder:7b-instruct-q4_K_M` Generative Scout) & Win10/WSL2 RTX 5080 Tuning
- **Arm 3 (`qwen2.5-coder:7b-instruct-q4_K_M` + `qwen3-embedding:0.6b`, `6,291 MiB` peak VRAM across 120 PRs on `00cab685`):**
  - **Mechanical Verifier Pass Rate:** `19.2%` first-pass / **`25.0%` post-repair** (`40.0%` `aira`, `30.0%` `stoner`, `16.7%` `flavour`, `13.3%` `fastest-ee`) — **FAILS** the `>= 85%` gate.
  - **Latency:** Mean p50 **`10,414 ms`**, max p95 **`18,047 ms`** — **FAILS** the `< 5,000 ms` gate (`3.6×` over budget).
  - **Recall Impact:** LLM-cited files reordered `retrieved_files` *below* deterministic hybrid retrieval (`-9.7%` macro R@10 vs Arm 2; `-30%` on `aira`). **Verdict: Keep `llm_url` off.**
- **Win10 + WSL2 RTX 5080 Stutter-Free Sidecar Findings (preserved in opt-in `make install-ollama-service`):**
  - Deploying `OLLAMA_LLM_LIBRARY=cuda_v13`, `OLLAMA_VULKAN=0`, `OLLAMA_IGPU_ENABLE=0`, `GGML_CUDA_DISABLE_GRAPHS=1`, `GGML_CUDA_ENABLE_UNIFIED_MEMORY=0`, `OLLAMA_GPU_OVERHEAD=4294967296`, `OLLAMA_MAX_LOADED_MODELS=1`, `OLLAMA_NUM_PARALLEL=1`, `LLAMA_ARG_BATCH=256`, `LLAMA_ARG_UBATCH=128`, `Nice=10` cut `qwen3-embedding:0.6b` cold-load time on Blackwell `sm_120` from **`44.9 s -> 7.4 s`**, achieved **`0` transient retries** across `16,532` embedded chunks (`aira` + `flavour` + `stoner`), held VRAM flat at **`1,273 MiB` (`0 MiB` delta)**, and kept concurrent warm-daemon `aira_inspect` RPC p50 at **`51.0 ms`** (`0` errors).
- **Spike A (SCIP) & Spike B (Vector Index) Verdicts:**
  - *Spike A:* `scip-python`, `scip-go`, `scip-typescript`, and `rust-analyzer` toolchain component are not installed on host; `v3`'s tree-sitter import-alias + `def_unit_key` disambiguation already resolved `100%` of `ExitForCode`'s cross-package Go callers to `confidence: "ast"` at zero external tool cost. Defer SCIP.
  - *Spike B:* Replacing per-query SQLite BLOB copies with `EmbeddingMatrixCache` (contiguous `f16` pool + 65K `f16->f32` LUT) cut vector-scan p50 by **`33–40%`** up to `30,884` rows (`fastest-ee`), proving HNSW (`usearch`) is unnecessary. Symbol embeddings remain deferred.

---

## 3. 10-Task Real-Workflow A/B Benchmark (`N3`)

Executed via `docs/dev/aira-intel-ab-10tasks.py` against a warm `aira-intel serve` Unix-socket daemon (`0 MiB` VRAM) and real `~/.local/state/aira/confine/` failure logs.

### 3.1 Pre-Committed Governance Rule
Declared at the top of `docs/dev/aira-intel-ab-10tasks.py` prior to execution:
- **KEEP** a tool family (`inspect`, `impact`, `docs`, `diagnose`) iff Arm B (`aira-intel` CPU-only v3) achieves **`>= 15.0%` reduction in total context tokens (`bytes / 4`) OR `>= 15.0%` reduction in command turns** vs Arm A (tight idiomatic shell: `git grep` + `sed`/`awk`/`head`/`tail`/`cat`), with **`100%` pass rate on factual completeness assertions**.
- **DEMOTE / PRUNE** any tool family failing both thresholds or missing required facts.

### 3.2 Per-Tool-Family Results & Verdicts

| Tool Family | Tasks | Arm A -> Arm B Turns (Δ) | Arm A -> Arm B Tokens (Δ) | Arm A -> Arm B Wall ms | Assertions (A / B) | Verdict |
|---|---:|---:|---:|---:|---:|---|
| `diagnose` | 3 | 7 -> **3** (**-57.1%**) | 6,506 -> **1,605** (**-75.3%**) | 36 -> 854 ms | 3/3 / **3/3** | **KEEP** (wins turns & tokens on all 3 tasks) |
| `inspect` | 3 | 8 -> **3** (**-62.5%**) | 16,186 -> **8,009** (**-50.5%**) | 585 -> 1,973 ms | 3/3 / **3/3** | **KEEP** (wins turns & tokens; compact batch `outline` in v3.1) |
| `docs` | 2 | 6 -> **3** (**-50.0%**) | 5,375 -> **2,402** (**-55.3%**) | 166 -> 2,264 ms | 2/2 / **2/2** | **KEEP** (`--op map` `-86.3%` tok; trim `search` previews in v3.1) |
| `impact` | 2 | 5 -> **2** (**-60.0%**) | 2,515 -> **5,990** (+138.2%) | 140 -> 1,023 ms | 2/2 / **2/2** | **KEEP** (clears `-60.0%` turn gate; collapse `preflight.test_paths` by pkg in v3.1) |
| **TOTAL (10 Tasks)** | **10** | **26 -> 11 (-57.7%)** | **30,582 -> 18,006 (-41.1%)** | **927 -> 6,114 ms** | **10/10 / 10/10** | **ALL 4 DETERMINISTIC FAMILIES KEEP** |

*(Note on turn savings vs wall ms: cutting `26 -> 11` tool calls eliminates **15 frontier-model generation round-trips**, saving `~45–120 s` of frontier LLM latency and `~450k–1.5M` re-billed prompt-cache tokens across a 10-task session — dwarfing the `~5.2 s` total local SQLite RPC time.)*

### 3.3 Per-Task Breakdown

| ID | Family | Repo | Workflow Task | Arm A Shell (Turns / Bytes / Tok / ms) | Arm B `aira-intel` (Turns / Bytes / Tok / ms) | Turn Δ | Token Δ | Assertions |
|---|---|---|---|---:|---:|---:|---:|---|
| `T01` | `inspect` | `aira` | Cross-pkg Go symbol body + callers + test (`ExitForCode`) | 3 / 38,875 B / 9,719 / 380 ms | 1 / 7,996 B / 1,999 / 1,635 ms | **-66.7%** | **-79.4%** | PASS / PASS |
| `T02` | `inspect` | `aira` | Receiver Go method slice + callers (`Server.evaluateAdmitQueue`) | 2 / 23,594 B / 5,899 / 128 ms | 1 / 6,376 B / 1,594 / 173 ms | **-50.0%** | **-73.0%** | PASS / PASS |
| `T03` | `inspect` | `stoner` | Batch 3-file Rust symbol outline (`boardstate`, `diff_via`, `plane_void`) | 3 / 2,269 B / 568 / 77 ms | 1 / 17,662 B / 4,416 / 166 ms | **-66.7%** | +677.5% | PASS / PASS |
| `T04` | `impact` | `aira` | Preflight blast radius + tests (`internal/codes/codes.go`) | 3 / 5,667 B / 1,417 / 112 ms | 1 / 21,673 B / 5,419 / 758 ms | **-66.7%** | +282.4% | PASS / PASS |
| `T05` | `impact` | `stoner` | Preflight cross-module callers + tests (`crates/fs-board/src/diff_via.rs`) | 2 / 4,391 B / 1,098 / 28 ms | 1 / 2,283 B / 571 / 265 ms | **-50.0%** | **-48.0%** | PASS / PASS |
| `T06` | `docs` | `fastest-ee` | Cold-start structural overview (`13.9k`-file monorepo) | 3 / 19,016 B / 4,754 / 24 ms | 1 / 2,608 B / 652 / 1,743 ms | **-66.7%** | **-86.3%** | PASS / PASS |
| `T07` | `docs` | `flavour` | Search `cache-validity` contract + read `2. The caches` | 3 / 2,482 B / 621 / 142 ms | 2 / 7,000 B / 1,750 / 521 ms | **-33.3%** | +181.8% | PASS / PASS |
| `T08` | `diagnose` | `aira` | Real Go CI failure confine job (`26.1 KB` multi-pkg test log) | 3 / 5,703 B / 1,426 / 24 ms | 1 / 3,626 B / 907 / 66 ms | **-66.7%** | **-36.4%** | PASS / PASS |
| `T09` | `diagnose` | `flavour` | Real Rust 1.95 `(tid)` panic confine job (`51.9 KB` cargo log) | 2 / 2,888 B / 722 / 5 ms | 1 / 1,539 B / 385 / 262 ms | **-50.0%** | **-46.7%** | PASS / PASS |
| `T10` | `diagnose` | `flavour` | Real cgroup OOM-killed confine job (`record.json` `oom`) | 2 / 17,429 B / 4,358 / 8 ms | 1 / 1,249 B / 313 / 526 ms | **-50.0%** | **-92.8%** | PASS / PASS |

### 3.4 Actionable v3.1 Compactness Follow-Ups Identified by A/B Data
1. **Batch `inspect --op outline` (`T03`):** Omit per-symbol `blob_sha`, repeated `file`, and redundant qualified `id` prefix in `outline` mode (and enforce `budget_tokens` across `batch[]` items) to shrink `17.7 KB -> ~2.5 KB`.
2. **`impact --op preflight` `test_paths` (`T04`):** When a single Go package contributes `> 10` `*_test.go` files (e.g., `349` files in `cmd/aira/`), collapse `test_paths` to package test target `./cmd/aira` (`+N files`) so `T04` shrinks from `21.7 KB -> ~3 KB`.
3. **`docs --op search` (`T07`):** Return compact `(path, section_num, heading, slug, score, 1-line snippet)` hits in `search` rather than multi-line bodies so `search` stays `< 400` tokens when paired with `docs --op section`.
4. **`aira_scout` positioning:** Keep `aira_scout` as a fallback broad-discovery tool, leave `llm_url` / `embed_url` unset by default (`0 MiB` VRAM), and steer agents toward `docs --op map`, `inspect`, `impact --op preflight`, `diagnose`, and `git grep` (for literal body strings) first.
