# AIRA Code & Repo Intelligence v2 + RTX 5080 Bring-Up & Evaluation Plan

**Date:** 2026-12-23  
**Base Release:** `aira v0.55` (`f746b1fa`) + `aira-intel 0.1.0` (live across `aira`, `fastest-ee`, `stoner`, `flavour-kernel`)  
**Target Releases:** `v0.56` (Deterministic Retrieval v2 + Ergonomics + Auto-Sync + Telemetry) → `v0.57` (RTX 5080 Embeddings / Optional Scout Sidecar, gated by 4-Arm Empirical Eval)

---

## 1. Current Reality Check & Measured Baseline

### 1.1 GPU Status Right Now
- **The RTX 5080 is currently unused by AIRA (`gpu_configured: false` in all 4 repos).**
- The ~326 MiB VRAM observed is idle Windows/WSL2 `/dev/dxg` driver baseline; `aira-intel` uses **0 MiB VRAM**.
- Every tool currently live (`aira_inspect`, `aira_docs`, `aira_impact`, `aira_diagnose`, and `aira_scout` in `partial_facts_only`) is 100% deterministic CPU + SQLite + tree-sitter.

### 1.2 Measured Gaps from `v0.55` Rollout & Eval
| Observed Behavior | Measured Signal | Root Cause |
|---|---|---|
| Low natural-language File Recall in `aira-intel eval` | File R@5 `0.029`, R@20 `0.060` on `aira` PR replay | SQLite FTS5 `unicode61` keeps `ExitForCode` / `verify_webhook_signature` as opaque tokens; no dedicated file-path FTS lane; multi-word FTS queries default to implicit `AND` (returning 0 rows if 1 word misses). |
| Multi-file pre-edit orientation takes 3–5 MCP calls | `aira_inspect` accepts 1 `target` per call | `names[]` batches symbols inside one file, not across multiple files/targets. |
| Cold-start repo orientation still uses `ls`/`find`/`README` | No compact single-call structural overview | `unit_globs`, doc weights, index files, exclusions, and plugin status aren't summarized in one ~200-token call. |
| Base index drifts as `master` advances | `overlay_files` grows until manual `sync` or `./install.sh` | No debounced background `sync` in `aira-intel.service` when `HEAD != base_sha`. |
| 5080 vector table exists in SQLite but is empty | `embeddings` table has 0 rows across all 4 repos | `EmbeddingStore` and `HttpEmbeddingProvider` exist, but no `aira-intel embed` ingestion command populates SQLite incrementally by `blob_sha`. |
| No live before/after adoption telemetry | Cannot yet compare post-`v0.55` explore share against the 62.3% / 34-call baseline | No lightweight local call-rate/latency/token JSONL counter on `aira-intel` RPCs. |

---

## 2. Simplify & Challenge Pass (Greenfield Minimum)

Per `CLAUDE.md`, test every candidate improvement against the **from-scratch minimum** before building:

| Candidate | Verdict | Justification |
|---|---|---|
| **Identifier-aware FTS lane + path lane + BM25/OR ranking** | **KEEP (Track 1, tiny ~80 LOC)** | Directly fixes the largest measured recall bottleneck at 0 MiB VRAM and <5 ms query cost. Inspired by `xerj`'s identifier lane without adopting `xerj`'s scope. |
| **Batch `targets[]` on `aira_inspect`** | **KEEP (Track 1, ~60 LOC)** | Eliminates 2–4 MCP round-trips per edit task while reusing one `RpcOverlayGuard` snapshot and one token budget. |
| **Compact repo `map` op (`aira_docs --op map`)** | **KEEP (Track 1, ~70 LOC)** | ~200-token cold-start repo overview from existing SQLite aggregates + `.aira/config`. Zero new MCP tool count (keeps 5 tools + `mcpServerInstructions <= 1,536B`). |
| **Debounced background auto-sync** | **KEEP (Track 1, ~80 LOC)** | Keeps `overlay_files` near 0 automatically using the already-polite `Nice=10` / bounded Rayon pool. |
| **Phase A P2-4/P2-5 dedup cleanup** | **KEEP (Track 1, negative LOC)** | Collapses 4 duplicate glob matchers, 2 Markdown parsers, 2 `f16` converters, and unused `citations` table — removes drift bugs and shrinks code. |
| **Incremental `aira-intel embed` + 5080 sidecar units** | **KEEP (Track 2)** | Closes the missing link needed to actually evaluate the 5080 with real numbers (embeddings-only vs full generative scout). |
| **4-Arm Empirical Eval (Arm 0 vs 1 vs 2 vs 3)** | **KEEP (Track 3 — mandatory gate)** | Measures whether ~1.5 GiB embeddings-only (Arm 2) delivers most of the GPU lift without the ~8 GiB VRAM / latency / hallucination cost of a generative LLM (Arm 3). |
| **HNSW vector index** | **DEFER TO SPIKE C (measure first)** | Brute-force f16 cosine scan over ~10k doc/ledger chunks takes ~2–5 ms in Rust; only add HNSW (`usearch`/`instant-distance`) if measured p95 > 30 ms at 150k symbol chunks *and* Arm 2 symbol embeddings beat Track 1 FTS. |
| **ES 8.x API, PDF/CSV auto-ingest, `/_memory`, external Corpus Hub** | **DELETE / DO NOT BUILD** | Heavyweight scope from `xerj` that duplicates AIRA's `entry-v1` store, widens trust surface, and risks `flavour-kernel` clean-room contamination. |

---

## 3. Track 1 — Deterministic Retrieval v2, Ergonomics & Hygiene (`v0.56`, 0 MiB VRAM)

### 3.1 Identifier-Aware FTS Tokenization + Path Lane + BM25/OR Ranking
- **Schema migration (`SCHEMA_VERSION: 1 -> 2` in `crates/intel-store/src/schema.rs`):**
  - Add pure-Rust identifier splitter `split_identifier_tokens(s: &str) -> String` in `crates/intel-proto`:
    - Splits `camelCase` / `PascalCase` / acronyms (`HTTPServer` → `http server`, `ExitForCode` → `exit for code`), `snake_case`, `kebab-case`, `::`, `.`, `/` while **preserving the exact original token** alongside lowercased sub-tokens.
  - Extend `fts_symbols` with `ident_tokens` and `path_tokens` columns (BM25 weights: exact `name` 10.0, `ident_tokens` 6.0, `qualified_name` 5.0, `path_tokens` 4.0, `signature` 1.5).
  - Extend `fts_docs` with `path_tokens` and `heading_tokens` (weighting heading + path higher than body text).
  - Add `fts_files` (or file-path lookup lane) so natural-language queries matching module/file names (`"stripe webhook"`, `"confine wait"`) find files even when symbol names differ.
  - Upgrade `fts_query` construction in `crates/intel-store/src/sqlite.rs`:
    - Keep exact-phrase / exact-identifier boost first, then fall back to **weighted `OR` over non-stop-word split terms** ranked by `bm25(...)` (never returning 0 rows on a 6-word PR title because 1 word didn't appear verbatim!).
  - Clean migration: on `user_version < 2`, drop/recreate FTS tables and mark `meta.status = 'missing'` (or rebuild in-place from `symbols`/`doc_sections`/`files`) so upgrading from `v0.55` is zero-effort.

### 3.2 Batch Multi-Target `aira_inspect` (`targets: [...]`)
- **Protocol (`crates/intel-proto/src/tools.rs`, `cmd/aira/mcp_intel.go`, `cmd/aira/intel.go`):**
  - Add optional `targets: Vec<String>` to `InspectParams` (keeping single `target` 100% backwards compatible; cap batch size at e.g. `16` targets).
  - In `crates/intel-tools/src/inspect.rs`: resolve all targets inside **one** `RpcOverlayGuard` scope, allocate fair per-target slices under the single `budget_tokens` cap (default ~600 tokens for single, ~900 for batch), and return `batch_results: Vec<InspectTargetSummary>` (with per-target `error` if one path is missing rather than failing the whole batch, while preserving fail-closed `E_NOT_FOUND` for single-target calls).
  - Update `cmd/aira/mcp_intel.go` schema and `aira intel inspect --targets a,b,c` CLI flag.

### 3.3 Compact Repo Structural `map` (`aira_docs --op map`)
- **Protocol (`DocsOperation::Map` — zero new MCP tools!):**
  - Returns a ~200–350 token structured `RepoMapResult`:
    - `index_state` (`base_sha`, `overlay_files`, `complete`, `files_total`, `symbols_total`, `edges_total`, `doc_sections_total`)
    - `units`: grouped by `unit_globs` (`kind`, top unit prefixes with file/symbol counts)
    - `languages`: file counts by language
    - `top_docs`: top weighted docs (`weight >= 80`) + configured `index_files`
    - `plugins` & `checkers`: configured adapter/checker names
    - `exclusions_summary`: count + notable clean-room / retired globs (e.g. `ohw-corpus/**`, `docs/retired/**`)
    - `gpu_state`: `configured`, `embeddings_count`
  - Fast SQL `GROUP BY` query (<15 ms even on `fastest-ee`).

### 3.4 Debounced Background Auto-Sync in `aira-intel.service`
- In `crates/intel-server/src/backend.rs`:
  - Track per-`repo_common_dir` `last_auto_sync` timestamp + in-flight `AtomicBool`.
  - When a query observes `wt_head != base_sha` AND (`overlay_files >= 25` OR `>= 120s` since last sync for a repo whose main checkout moved), enqueue a single non-blocking background `sync` on a dedicated low-priority worker thread (never delaying the active RPC!).
  - Respects `Nice=10` and the bounded Rayon pool; controllable via `AIRA_INTEL_AUTO_SYNC=0` for tests/debugging.

### 3.5 Code Deduplication Cleanup (Phase A P2-4 & P2-5)
- Consolidate the 4 duplicate glob matchers into one shared helper in `intel-proto` (or `globset` re-export).
- Remove the duplicate Markdown heading parser in `intel-tools/src/util.rs` (delegate directly to `intel-parse::DefaultMarkdownExtractor`).
- Remove the duplicate `f32_to_f16`/`f16_to_f32` converter in `intel-scout/src/retrieval.rs` (reuse `intel-store` or `intel-proto`).
- Remove the dead `CitationStore` trait and unused `citations` SQLite table (keep `covers`/`verifies` solely in `edges`, where everything actually reads them).

### 3.6 Lightweight Local Usage Telemetry (Spike B — folded into `v0.56`)
- Append one compact JSON line per RPC (non-blocking, bounded file rotation at 10 MiB, strictly local under `$XDG_STATE_HOME/aira/intel-metrics.jsonl`):
  `{ts, repo_slug, tool, op, status, elapsed_ms, overlay_files, budget_tokens_used, truncated, gpu_used}`.
- Add `aira intel metrics [--since 7d]` CLI summary (hit counts, p50/p95 latency, `unevaluated`/timeout rates, token compactness) so after 1 week of real sessions we measure true adoption and explore-call reduction against the 21-day baseline.

---

## 4. Track 2 — RTX 5080 Sidecar Bring-Up & Incremental Embedding Pipeline

### 4.1 Missing Link in `aira-intel`: Incremental `aira-intel embed`
`intel-store` already has the `embeddings` table + `EmbeddingStore` trait + `SqliteVectorIndexAdapter`, and `intel-scout` already has `HttpEmbeddingProvider`, **but nothing currently populates `embeddings`**.
- Add **`aira-intel embed --repo <path> [--scope docs|code|all] [--force]`** (and RPC tool `"embed"`):
  - **Default scope `docs` (high-signal, lean):** chunks all non-retired `doc_sections` (with heading + path prefix), `ledger_entries` (title + body + status), and recent `commits` (subject + changed paths) — ~10k–15k chunks on `fastest-ee`, ~2k–5k on `stoner`/`flavour-kernel`/`aira`.
  - **Optional scope `all` (for Spike C):** also embeds top-level symbol signatures + docstrings.
  - **Incremental by `blob_sha`:** skips any chunk whose `(item_id, blob_sha, model)` already exists in SQLite `embeddings`; deletes stale rows when files change/disappear.
  - **Polite batching:** batches 32–64 chunks per `/v1/embeddings` call with a small inter-batch yield (`10 ms`) and bounded payload size so Win10 WDDM never sees a long GPU stall; stores normalized `f16` vectors in SQLite.
  - **Secret redaction:** runs `intel_proto::redact_secrets` before sending any chunk to `embed_url`.
  - **Auto-wired into `./install.sh` / `aira install`:** if a tracked repo has `intel.gpu.embed_url` configured and reachable, `aira install` incrementally refreshes embeddings too (non-fatal if sidecar is down).

### 4.2 Stutter-Free Win10 + WSL2 RTX 5080 Sidecar Setup
Target hardware: **RTX 5080 (16 GiB VRAM)** compute-only; **Radeon** display + `dwm.exe`.

#### Host & Driver Pre-Flight Checklist (Verified Once Before Benchmarking)
1. Confirm `dwm.exe`, browser, terminal, and editor show **Radeon** in Windows Task Manager → *GPU Engine* (override any app that bound to the 5080 via Windows *Graphics Settings* → Power Saving).
2. Set NVIDIA Control Panel → **CUDA - Sysmem Fallback Policy = Prefer No Sysmem Fallback** (prevents WDDM paging stalls into system RAM).
3. Store all GGUF models on **WSL2 native ext4** (`~/models/`), **never** `/mnt/c/...`.
4. Confirm `llama-server` (built with CUDA for Blackwell / `sm_120` or latest `llama.cpp` release) runs cleanly via `nvidia-smi` inside WSL2.

#### Two Lean User Systemd Units (Total VRAM <= 9.0 GiB on 16 GiB 5080)
1. **`aira-embed.service` (`127.0.0.1:18422`, ~0.8–1.5 GiB VRAM):**
   - Model candidates to benchmark: `Qwen3-Embedding-0.6B-Q8_0.gguf` (~650 MiB) or `nomic-embed-text-v1.5.Q8_0.gguf` (~150 MiB) or `bge-m3-Q8_0.gguf` (~600 MiB).
   - Flags: `llama-server --embedding --pooling mean -m ~/models/<embed>.gguf --host 127.0.0.1 --port 18422 -ngl 99 --ctx-size 4096 --parallel 2 -b 512 -ub 256 --poll 0 -t 2`
   - Systemd: `Nice=10`, `CPUWeight=30`, `IOWeight=50`, `Restart=on-failure`.
2. **`aira-llm.service` (`127.0.0.1:18421`, ~5.5–7.5 GiB VRAM — strictly opt-in until Arm 3 passes eval gate!):**
   - Model candidates to benchmark:
     - **Fast / Lean:** `Qwen2.5-Coder-7B-Instruct-Q4_K_M.gguf` (~4.7 GiB weights + ~1.2 GiB KV = **~6.0 GiB VRAM**)
     - **Higher Quality:** `Qwen2.5-Coder-14B-Instruct-Q4_K_M.gguf` or `Qwen3-8B-Q4_K_M.gguf` (~6–9 GiB — verify total with embedder stays `<= 10 GiB`!)
   - Flags (Win10+WSL2 zero-stutter baseline):
     ```bash
     llama-server -m ~/models/<coder>.gguf \
       --host 127.0.0.1 --port 18421 \
       -ngl 99 --ctx-size 12288 --parallel 2 \
       -b 512 -ub 256 --poll 0 -t 4 --flash-attn
     ```
   - Systemd: `Nice=10`, `CPUWeight=50`, `IOWeight=50`, `Restart=on-failure`.
   - *(Optional)* Add a clean `Makefile` target `install-gpu-services` (opt-in, never run by default `./install.sh` so CPU-only hosts and CI stay unaffected).

---

## 5. Track 3 — 4-Arm Empirical Evaluation & Zero-Stutter Gate

Before enabling `intel.gpu` by default in any repo's `.aira/config`, run a committed, reproducible evaluation harness (`docs/dev/aira-intel-eval-matrix.py`) across **30 recent merged PRs per repo** on `aira`, `fastest-ee`, `stoner`, and `flavour-kernel` (120 PRs total!).

### 5.1 The 4 Evaluation Arms
| Arm | Stack Enabled | Target VRAM | What It Isolates |
|---|---|---:|---|
| **Arm 0** | `v0.55` baseline (`unicode61` FTS5) | 0 MiB | Historical baseline |
| **Arm 1** | `v0.56` deterministic (identifier-lane + path-lane + BM25/OR + batch + map) | 0 MiB | Pure deterministic retrieval lift |
| **Arm 2** | `v0.56` + 5080 Embeddings (`aira-embed.service`) + optional reranker, **no generative LLM** | ~1.0–1.5 GiB | Marginal lift of semantic hybrid RAG alone (zero hallucination risk, <100 ms!) |
| **Arm 3** | `v0.56` + 5080 Embeddings + Grounded `aira-llm.service` Scout + Mechanical Verifier | ~7.5–9.0 GiB | Marginal lift of multi-hop local LLM synthesis + verifier pass rate vs Arm 2 |

### 5.2 Metrics & Promotion Gates
1. **Retrieval quality (`aira-intel eval --limit 30` per repo):**
   - `File Recall@5 / @10 / @20`, `Test Recall@5 / @10 / @20`, `Ledger Recall`, mean output tokens, p50 / p95 latency.
   - **Arm 1 gate:** Must lift File Recall@10 by **>= 3x** over Arm 0 on `aira` & `fastest-ee` with p95 `< 250 ms`.
   - **Arm 2 promotion gate (enable `embed_url` by default):** Must improve File/Doc/Ledger Recall@10 over Arm 1 by **>= +10% relative** (or meaningfully improve fuzzy architectural/ledger queries) with p95 `< 300 ms` and **0** WDDM sysmem fallback / **0** UI stutters.
   - **Arm 3 promotion gate (enable `llm_url` by default):** Must achieve **>= 85% verified pass rate** (post-repair) in `intel-verify`, stay under **< 5 s p95**, demonstrate measurable **frontier-agent turn/token savings** on a 10-task replay (comparing Claude/Gemini sessions with Arm 2 vs Arm 3), AND pass the zero-stutter stress test. If Arm 2 captures 85%+ of the benefit at 1.5 GiB VRAM and 100 ms latency, **ship Arm 2 as default and keep Arm 3 opt-in!**
2. **Win10 + WSL2 Zero-Stutter Stress Test (Mandatory for Arm 2 & Arm 3):**
   - Fire 2 concurrent `aira_scout` calls + an `aira-intel embed` batch while sampling `nvidia-smi --query-gpu=memory.used,utilization.gpu --format=csv -l 1` and Windows Task Manager Shared GPU Memory + interactive desktop responsiveness.
   - **Pass criteria:** VRAM `<= 10 GiB`, Shared GPU Memory delta `== 0`, zero WDDM TDR resets, deterministic `aira_inspect` stays `< 100 ms` concurrently (fast-path isolation).

---

## 6. Track 4 — Timeboxed Spikes & Additional High-Value Ideas

| Spike | Problem Solved | Scope & Exit Criterion |
|---|---|---|
| **Spike A: Real Batch SCIP (`scip-python` / `rust-analyzer scip`)** | Tree-sitter misses dynamic Python method dispatch (`self.svc.charge()`) and Rust trait impl resolution. | Run `scip-python` on `fastest-ee` and `rust-analyzer scip` on `stoner`; ingest via existing `aira-intel index --scip`; measure ingest time, SQLite growth, and caller-precision improvement on 10 real symbols. Keep only if precision gain justifies refresh cost. |
| **Spike B: Symbol Embeddings + HNSW Trigger Check** | Should we embed only docs/ledgers/commits (~10k chunks) or also 150k code symbols? | Measure brute-force f16 cosine scan latency in Rust at 10k vs 150k vectors + Arm 2 Recall@10 delta. Adopt `usearch` / `instant-distance` HNSW *only* if symbol embeddings win on recall AND brute-force p95 > 30 ms. |
| **Spike C: `cargo clippy` / `go vet` JSON Checkers in `diff_diagnostics`** | Currently `stoner` & `flavour-kernel` omit `checkers` because `diff_diagnostics` didn't speak `cargo clippy --message-format=json` or `go vet`. | Add built-in parsers for `cargo clippy --message-format=json` and `go vet -json` in `intel-tools/src/impact.rs` so `aira_impact --op diff_diagnostics` works natively on Rust (`stoner`, `flavour-kernel`) and Go (`aira`), not just Python (`fastest-ee`). |
| **Spike D: Cross-Repo Skill & Hook Auto-Audit** | Keep all 4 repos' `CLAUDE.md`, `.aira/config`, and `aira-intel` indexes healthy over time. | Add `aira intel doctor` (checks daemon health, `Nice`/memory limits, all registered repos in `~/.config/aira/installs.json`, index staleness, plugin health, and optional GPU sidecar reachability + VRAM headroom in one command). |

---

## 7. Swarm Execution Plan (When Approved)

### Wave A — `v0.56` Deterministic Upgrade (3 Parallel Workers + Verifier)
1. **`ws-fts-v2`** (`intel-proto`, `intel-store`): `SCHEMA_VERSION = 2`, identifier/path tokenization, BM25/OR ranking, `fts_files`, P2-4/P2-5 dedup cleanup, regression & recall tests.
2. **`ws-batch-map-checkers`** (`intel-tools`, `cmd/aira`, `internal/intelclient`): batch `targets[]` on `aira_inspect`, `DocsOperation::Map` (`aira_docs --op map`), `cargo clippy`/`go vet` JSON parsers in `diff_diagnostics`, Go CLI/MCP schema updates (keeping `mcpServerInstructions <= 1,536B` and `CGO_ENABLED=0`).
3. **`ws-autosync-metrics-embed`** (`intel-server`, `intel-scout`, `src/main.rs`): debounced background auto-sync, `intel-metrics.jsonl` + `aira intel metrics` + `aira intel doctor`, and incremental `aira-intel embed` CLI/RPC.
4. **Integrate → Verify → Release `v0.56` → `./install.sh`** (autonomous delivery per global policy once all Go/Rust/CI gates pass), then capture **Arm 0 vs Arm 1** eval numbers across all 4 repos!

### Wave B — RTX 5080 Sidecar Bring-Up & 4-Arm Eval (`v0.57`)
1. Inspect host CUDA/`llama-server` availability, stage embedder + coder GGUFs on WSL2 ext4 `~/models/`, install `aira-embed.service` (and `aira-llm.service` for testing), run zero-stutter verification.
2. Populate embeddings (`aira-intel embed`) across `aira`, `fastest-ee`, `stoner`, `flavour-kernel`.
3. Run the committed 4-Arm eval matrix (`docs/dev/aira-intel-eval-matrix.py`) across 30 PRs × 4 repos + 10-task replay, publish measured report under `docs/dev/2026-12-23-aira-intel-eval-results.md`.
4. Promote **Arm 2** (and **Arm 3** only if it clears its promotion gate) into `.aira/config` / `Makefile`, run Spike A (`scip-python` / `rust-analyzer scip`) if desired, and ship `v0.57`.

---

## 8. Explicit Deferrals
- Live IDE/LSP protocol server (superseded by SQLite + overlay + batch SCIP).
- Elasticsearch 8.x HTTP compatibility, generic PDF/CSV ingestion, and untrusted external "Corpus Hub" downloads.
- Fine-tuning custom local models (evaluate off-the-shelf quantized GGUFs first).
- Enabling generative `llm_url` by default before Arm 3 beats Arm 2 empirically with zero Win10+WSL2 stutter.
