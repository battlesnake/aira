# AIRA Code & Repo Intelligence (`aira` + `aira-intel`) — Swarm Execution Plan

**Date:** 2026-12-21  
**Base Commit (`HEAD` in `~/claude/aira`):** `1dfd9df0` (`v0.54`)  
**Target Integration Branch:** `feat/aira-code-intel` (in a dedicated `workspace:"share"` worktree — **never** develop on `master` in the root checkout)  
**Primary Objectives:**
1. Eliminate the measured mechanical exploration, log-digging, markdown-slicing, and worktree-navigation toil observed across Claude Code, Codex, and Antigravity sessions (**62.3%** of core tool calls; median **34** explore calls before first edit) without running live LSP servers or cloud graph databases.
2. Preserve `aira` (Go, `CGO_ENABLED=0`) as a lean, rock-solid, pure-Go static binary for coordination, ledger, and cgroup/VRAM admission (`aira.slice`), while isolating parsing, indexing, verification, and GPU/RAG orchestration into a companion **Rust binary (`aira-intel`)** plus an optional supervised **GPU inference sidecar (`llama-server` / `vLLM`)**.
3. Keep the core **~80–85% repo-agnostic** (configured via `.aira/config` + thin JSON-stdio repo adapters loaded from the repo) so `fastest-ee` and Rust/Go/C repos all benefit immediately.

---

## 1. Empirical Baseline & Problem Statement

### 1.1 Measured Transcript Evidence (`fastest-ee`, 21-day window)
From local transcripts across Claude Code, Antigravity, and Codex (**292 sessions** for toil audit; **232 sessions / 41,244 non-coordination calls** for sequence audit):

| Measured Pattern | Observed Volume / Rate | Root Cause |
|---|---:|---|
| Exploration share of all core tool calls | **62.3%** (25,679 / 41,244) | Multi-turn grep + file paging + config/doc hunting |
| Explore calls before first edit | Median **34**, p75 **54**, p90 **89** | No anticipatory target/blast-radius lookup |
| File reads sliced / repeat-read same path | **75.6%** sliced; **55.8%** repeat reads (**101** sessions paged same file >=3x) | No symbol/heading outline with exact line bounds |
| Direct `grep` -> immediate `sed`/sliced read | **4,294** pairs (`2,707` `sed -n` code; `2,378` `grep -n def/class`) | No `read_symbol(file, names)` |
| Immediate follow-up after reading prod code (`n=4,539`) | **54.5%** hunt tests/helpers (only **8.9%** same-stem `test_*.py`); **52.5%** jump cross-tree; **24.2%** grep callers; **16.1%** `git log/diff`; **12.1%** docs; **10.8%** quality/boundary configs | Peripheral context fetched across 5–8 separate turns |
| Manual log/gate-failure digging | **5,719** log slices/greps (`output.txt` #1 most-read file; **206** ad-hoc Python log parsers) | No structured log diagnoser with failing code slices |
| Markdown section reading | **926** md greps + **436** `sed -n` + **294** ranged reads + **71** Python section slicers (`doc_find` used only **10x**) | No deterministic `§N.M` / `#anchor` section reader |
| Base-vs-head lint/type/diff comparison | **1,255** compares + **615** `git show <ref>:<file>` + **558** lint runs | No `diff_diagnostics` against merge-base |
| `until ... sleep 20` confine job polling | **392** sleep-poll loops + **276** `confine --status` + tail combos | No `aira confine --wait` |
| `Makefile` / `affected.toml` / `.importlinter` / `ratchet` / `docs/README.md` / ledger chores | **607** Makefile + **421** affected + **739** boundary/ratchet + **560** ledger + **239** index README + **522** Python JSON/TOML one-liners | Multi-file repo invariants not indexed into one lookup |

### 1.2 Why Pyright LSP (PR #4569) and Cloud Code Graphs (SpannerCG) Fail Here
Direct measurement on `fastest-ee` (`~1.67M LoC`, `4,942` `.py`/`.js`/`.mjs` files, `~22` parallel worktrees) established four hard failure modes that any solution **must** eliminate:
1. **Stale main-checkout results:** Sessions start in the repo root while editing a linked worktree; `master`-rooted LSPs and CI-synced graphs (SpannerCG) return `master`'s stale line numbers (e.g., line 31 instead of worktree's line 36).
2. **Silently partial indexes:** Pyright returned 1–3 references early and 253 across 117 files 2.5 minutes later with zero indication the early answer was partial.
3. **60 s timeouts & per-worktree RAM bloat:** Pyright callers/symbol search timed out at 60 s and consumed ~290–390 MiB RAM *per* worktree (~7 GiB across 20 worktrees); Spanner Omni requires 4 GiB RAM/vCPU.
4. **Domain blindness:** Generic AST/SCIP tools stop dead at service-mesh/contract boundaries and cannot see `entry-v1` ledgers, `covers:`/`verifies:`, `affected.toml`, `.importlinter`, or `docs/retired/`.

---

## 2. Simplify & Challenge Pass (Greenfield Minimum)

Per `CLAUDE.md`, before committing to multi-binary machinery, test every component against the **greenfield minimum** (*"what is the bare minimum that solves the measured problems?"*):

| Component | Greenfield Minimum Verdict | Justification to Include or Defer |
|---|---|---|
| **`aira confine --wait`** (Go) | **KEEP (tiny)** | Eliminates 392 sleep-poll loops directly where `confine` already lives (~150 LOC). |
| **Shared SQLite + blob-SHA index + live worktree overlay** (Rust `aira-intel`) | **KEEP (core)** | Solves all 4 Pyright/SpannerCG failures at <100 MiB shared `mmap` RAM across 22 worktrees and <10 ms query latency. |
| **Tree-sitter (`read_symbol`, outlines, callers, imports) + Markdown sections + git/entry-v1 index** | **KEEP (core)** | Directly attacks top measured sinks (4,294 grep->slice pairs, 1,650+ md lookups, 54.5% test-helper hunts, 560 ledger chores). |
| **Deterministic `diagnose_log` + `preflight_impact` + `diff_diagnostics`** | **KEEP (core)** | Attacks #2 measured sink (5,719 log reads) and base-vs-head lint/gate loops (1,255 calls); pure deterministic code. |
| **Repo JSON-stdio plugin seam** | **KEEP (thin)** | Keeps `fastest-ee` specifics (`affected.py`, `impacted_tests.py`, mesh/contracts, `dup-ratchet`) out of `aira-intel` (~150 LOC runner). |
| **Batch SCIP ingestion (`--scip`)** | **KEEP (Phase 1.5, modular)** | Adds Pyright-grade type resolution without live LSP bugs; simple protobuf ingester into existing `edges` table. |
| **RTX 5080 Embeddings + Reranker + Grounded `scout` + Mechanical Verifier** | **KEEP (Phase 2, isolated & optional)** | Uses idle 5080 (<10 GiB VRAM) for fuzzy doc/ledger/commit RAG (5,920 ledger + 388 dev docs + 11,748 commits) and multi-hop orientation; **must stay strictly optional** behind HTTP so CPU-only/CI hosts lose zero deterministic capability. |
| **Always-on LSP wrapper / custom bulk rewriter / custom cloud DB** | **DELETE / DO NOT BUILD** | `ast-grep --rewrite` already covers bulk structural rewrites; live LSP wrappers are strictly worse than SQLite + batch SCIP. |

**Expected Yield (conservative, measured-baseline estimates):**
- **Deterministic Layer (Phases 1 + 1.5, 0 GiB VRAM):** ~15–25% blended token reduction, ~10–20% agent time reduction, median pre-edit explore burst cut from ~34 calls toward ~8–15 calls, and near-elimination of silent-partial/stale-worktree navigation failures.
- **+ GPU Hybrid RAG & Verified Scout (Phase 2, <10 GiB VRAM):** additional ~5–15% token reduction on cross-cutting orientation, review subagents, and large failure-log summaries.

---

## 3. Target Architecture: Two AIRA Binaries + Optional GPU Sidecar

```text
  Claude Code / Antigravity / Codex
     │  (Single MCP config: `aira mcp`, plus CLI `aira ...`)
     ▼
┌─────────────────────────────────────────────────────────────────────────┐
│ BINARY 1: `aira` (Go 1.25, CGO_ENABLED=0 — system & durable core)       │
│  • Owns: `.aira/config`, `entry-v1` store, `confine` (+ `--wait`,       │
│    `--vram`, `--service`), `confine-log`, `worktree-audit`, `review`,   │
│    `spend`, `insights`, `aira mcp` front door.                          │
│  • Zero cgo, zero CUDA/ML deps, zero risk to `aira.slice` daemon.       │
│  • Routes 5 intel MCP tools + `aira intel ...` over local Unix socket   │
│    to `aira-intel`, passing explicit `scope_dir` (AIRA-82).             │
│  • Supervises `aira-intel` and optional GPU sidecar via `confine`.      │
└───────────────────────────────┬─────────────────────────────────────────┘
                                │ Local Unix socket (NDJSON-RPC v1)
                                ▼
┌─────────────────────────────────────────────────────────────────────────┐
│ BINARY 2: `aira-intel` (Rust 1.95, `rust/aira-intel/` — code/doc intel) │
│  • Shared read-only `mmap` SQLite DB per git common dir (blob-SHA key)  │
│  • Synchronous in-memory per-worktree `git diff` overlay (<10 ms)       │
│  • Native `tree-sitter` (Py/JS/TS/Rust/Go/C) + Markdown heading tree    │
│  • Batch SCIP ingester + git commit index + `entry-v1`/citation index   │
│  • Deterministic tools: `inspect_target`, `doc_section`/`ledger`,       │
│    `preflight_impact`, `diagnose_log`, `diff_diagnostics`,              │
│    `query_structured`                                                   │
│  • Repo JSON-stdio plugin runner (adapters declared in `.aira/config`)  │
│  • Hybrid RAG (FTS5 + vectors) + `scout` loop + MECHANICAL VERIFIER     │
└───────────┬──────────────────────────────────────────┬──────────────────┘
            │ JSON-stdio (short-lived, blob-cached)    │ HTTP localhost (optional)
            ▼                                          ▼
┌──────────────────────────────┐        ┌─────────────────────────────────┐
│ REPO ADAPTERS (in repo)      │        │ PROCESS 3 (External, optional): │
│ e.g. `fastest-ee`:           │        │ `llama-server` / `vLLM` +       │
│ • mesh/contract edge emitter │        │ embed/rerank on RTX 5080        │
│ • `affected.py` +            │        │ • Supervised by                 │
│   `impacted_tests.py` wrap   │        │   `aira confine --service       │
│ • custom gate log parsers    │        │    --vram 9G`                   │
│ • `docs/README.md` inserter  │        │ • Shared-prefix KV cache        │
└──────────────────────────────┘        │ • Absent/busy => deterministic  │
                                        │   fallback (`partial_facts_only`)│
                                        └─────────────────────────────────┘
```

### Non-Negotiable Invariants
1. **No cgo in Go `aira`:** `CGO_ENABLED=0 GOOS=linux go build ./cmd/aira` must remain green; all tree-sitter/SQLite-C/vector code lives in `rust/aira-intel/`.
2. **Tri-state honesty (`pass` / `fail` / `unevaluated`):**
   - If `aira-intel` is not running or its base index is still building, return `status: "unevaluated"` (or explicit `index_status: "building"`) — **never** silently return partial references.
   - If the GPU sidecar is unavailable, busy, or fails verification after 2–3 retries, `scout` strips LLM prose and returns `status: "partial_facts_only"` with verified SQLite/FTS5 facts + explicit `gaps[]`.
3. **Worktree truth wins over `master`:** Every query resolves `worktree` from explicit `scope_dir` or the target file path's enclosing git worktree. Dirty/branch files always shadow `master` via synchronous overlay before results are returned.
4. **Main-checkout vs. worktree config freshness:** Static base index, embeddings, and pinned GPU prefix live per git common dir (shared across all ~22 worktrees). Config/adapter inputs (`.aira/config`, `affected.toml`, `.importlinter`) are keyed by **caller worktree's git blob SHA**, so editing rules in a worktree takes effect immediately.
5. **MCP schema & instruction budget:** Keep `mcpServerInstructions` under its existing **1,536-byte** test cap (`cmd/aira/mcp.go`); document intel tools in `aira skill guide intel`. Expose **at most 5 anticipatory MCP tools** (operations folded under tool names, matching `cmd/aira/mcp.go`'s `byOperation` pattern).
6. **Hard output token caps & anti-distraction:** Every MCP tool defaults to a compact token budget (~400–600 tokens) with explicit drill-down flags; `docs/retired/` and `dead` ledger statuses (`superseded`, `dropped`, `retired` from `.aira/config`) are always explicitly flagged and down-ranked.
7. **Zero network / zero secret exfiltration:** All sockets are Unix domain or `127.0.0.1`; log/doc slices run secret redaction before reaching any LLM prompt or response.

---

## 4. Frozen Contracts (Wave 0 — Agreed Before Parallel Coding)

All Wave 1 workstreams code against these 4 versioned schemas (placed in `docs/specs/aira-intel-protocol-v1.md` during Wave 0):

### 4.1 `.aira/config` Additive `"intel"` Block (Schema-2 Compatible)
```json
{
  "intel": {
    "languages": ["python", "javascript", "markdown"],
    "exclude_globs": ["vendor/**", "ohw-study-repos/**", ".claude/worktrees/**"],
    "unit_globs": [
      {"kind": "service", "glob": "fastest_ee/services/*/**"},
      {"kind": "step", "glob": "fastest_ee/steps/*/**"},
      {"kind": "gateway", "glob": "fastest_ee/gateways/*/**"},
      {"kind": "dialer", "glob": "fastest_ee/dialers/*/**"},
      {"kind": "contract", "glob": "fastest_ee/contracts/**"},
      {"kind": "lib", "glob": "fastest_ee/libs/*/**"}
    ],
    "citations": {
      "covers_regex": "\\bcovers:\\s*([A-Z]+-\\d+(?:\\s*,\\s*[A-Z]+-\\d+)*)",
      "verifies_regex": "\\bverifies:\\s*([A-Z]+-\\d+(?:\\s*,\\s*[A-Z]+-\\d+)*)"
    },
    "docs": {
      "weights": [
        {"glob": "docs/MAP.md", "weight": 120},
        {"glob": "docs/architecture/**", "weight": 100},
        {"glob": "docs/dev/**", "weight": 60},
        {"glob": "docs/plans/**", "weight": 30},
        {"glob": "docs/retired/**", "weight": 5, "retired": true}
      ],
      "index_files": ["docs/README.md", "docs/plans/README.md"]
    },
    "plugins": {
      "edges": ["python3", "scripts/intel_edges_plugin.py"],
      "impact": ["python3", "scripts/intel_impact_plugin.py"],
      "log_parsers": ["python3", "scripts/intel_logs_plugin.py"]
    },
    "checkers": {
      "ruff": ["fastest_ee/libs/engine/.venv/bin/ruff", "check", "--output-format=json"],
      "pyright": ["pyright", "--outputjson"]
    },
    "gpu": {
      "llm_url": "http://127.0.0.1:18421/v1",
      "embed_url": "http://127.0.0.1:18422/v1",
      "vram_budget": "9G",
      "max_slots": 3,
      "scout_timeout_ms": 9000
    }
  }
}
```
*(All `"intel"` keys optional; repos without `"intel"` still get full generic AST/Markdown/git/pytest/cargo/go/entry-v1 intelligence.)*

### 4.2 Unix Socket Protocol (`aira` Go <-> `aira-intel` Rust)
- Socket path: `$XDG_RUNTIME_DIR/aira/intel.sock` (fallback under `~/.local/state/aira/intel.sock`, mode `0600`).
- Framing: one JSON line per request/response with `protocol_version: 1`, `request_id`, `repo_common_dir`, `worktree_dir`, `tool`, `params`, `budget_tokens`.
- Response envelope mirrors `aira`'s tri-state contract:
  `{ "ok": bool, "status": "ok"|"partial_facts_only"|"unevaluated"|"error", "code": "...", "index_state": {"base_sha": "...", "overlay_files": N, "complete": bool}, "data": {...}, "truncated": bool, "elapsed_ms": N }`

### 4.3 Five Anticipatory MCP Tools (Exposed via `aira mcp`)
1. **`aira_inspect`** (`target`, `operation`: `target|symbol|outline`, `names?`, `include_slices?`, `budget_tokens?`, `scope_dir?`)
   - Returns: symbol outline (`start:end` lines) or exact AST symbol bodies (`read_symbol`), direct callers/callees split `same_pkg | cross_tree | mesh_or_contract | test`, covering test files & fixtures/helpers, `covers:` ledger IDs, exact local test command, and last 3 commits.
2. **`aira_docs`** (`operation`: `section|toc|ledger|search|index_hint`, `path?`, `section?`, `ids?`, `query?`, `scope_dir?`)
   - Returns: exact Markdown section (`§N.M`, `#anchor`, heading match, verbatim `file:start-end`) or ToC with token counts; full `entry-v1` row + last 5 commits + all `covers:`/`verifies:` sites + valid status/key schema from `.aira/config`; explicit `retired` flags.
3. **`aira_impact`** (`operation`: `preflight|diff_diagnostics|pr_snapshot|query_structured`, `targets?`, `base?`, `checkers?`, `path?`, `selector?`, `scope_dir?`)
   - Returns: transitive blast radius (prod callers, contract consumers, mesh peers), exact minimal `TEST_PATHS` + suite targets, boundary/review-tier/ratchet forecast, `covers:`/`verifies:` diff check, OR base-vs-head *new-only* linter/type findings (`diff_diagnostics`), OR worktree/PR/conflict snapshot, OR TOML/JSON/JSONL structured slice.
4. **`aira_diagnose`** (`log_path?`, `job_name?`, `include_slices?`, `scope_dir?`)
   - Accepts either a file/gate-run dir path OR an `aira confine` job name (resolved via `aira confine-log`).
   - Returns: deduplicated failure clusters, auto-fetched 8–12 line source slices around BOTH failing test and production callee in the caller's worktree, matching quality/lint rule snippet, and minimal copy-pasteable re-run command.
5. **`aira_scout`** (`question`, `scope?`, `max_tokens?`, `scope_dir?`)
   - Runs hybrid FTS5 + 5080 vector/reranker search + local LLM tool loop (max 3 iterations, 9 s cap) -> **Mechanical Verifier Gate** -> compact cited brief (or `partial_facts_only` with verified raw facts + `gaps[]`).

### 4.4 Repo Plugin Contract (JSON-stdio, Short-Lived, Blob-Cached)
- `edges` plugin: receives `{worktree_dir, changed_files, mode: "full"|"delta"}` on stdin; emits NDJSON `{src, dst, kind, file, line, meta}` on stdout.
- `impact` plugin: receives `{worktree_dir, paths, base_sha}`; emits `{suites, test_paths, review_tier, docs_only, boundaries, ratchets, warnings}`.
- `log_parsers` plugin: receives `{log_path, worktree_dir}`; emits `{handled: bool, tool, failures: [{id, summary, file, line, callee_file, callee_line, rule_doc, rerun_cmd}]}`.

### 4.5 Mechanical Verifier Gate Schema (`ScoutDraft` -> `VerifiedBrief`)
Every local LLM draft must emit typed JSON:
```json
{
  "claims": [{"text": "...", "evidence_ids": ["e1"]}],
  "citations": [{"id": "e1", "path": "...", "start_line": 40, "end_line": 55, "anchor": "def foo("}],
  "edges": [{"src": "...", "dst": "...", "kind": "calls|imports|mesh_calls|covers|verifies"}],
  "ledger_ids": ["VR-207"],
  "test_targets": ["fastest_ee/libs/engine/test_foo.py"],
  "gaps": []
}
```
The deterministic Rust verifier checks every item in <5 ms against SQLite + live worktree (existence, bounds, verbatim anchor, graph edge existence, `retired`/`dead` status, hard token budget). Failures return a structured repair diff to the local LLM (max 2 retries); exhaustion degrades to `partial_facts_only`.

---

## 5. Swarm Execution Plan — Waves & Disjoint Ownership

> **Swarm Hygiene:** Never edit `/home/mark/claude/aira` directly (`master` stays clean). Every worker runs in `workspace:"share"` on its own linked worktree. Prefix heavy `go test` / `cargo test` commands with `aira confine --`.

### Wave 0 — Contract Freeze (Coordinator or 1 Short Worker, ~30 min)
- Commit `docs/specs/aira-intel-protocol-v1.md` and workspace skeleton `rust/aira-intel/Cargo.toml` (empty crate stubs + shared `intel-proto` serde structs) on integration branch `feat/aira-code-intel`.
- Freeze exact Go/Rust wire types and test fixtures so all 6 Wave 1 workers build concurrently with zero merge conflicts.

### Wave 1 — 6 Parallel Workstreams (`workspace:"share"`)

#### `ws1-go-aira-bridge` (Go — `aira` Binary)
- **Owned files:**
  - `internal/app/intel_config.go` (+ `intel_config_test.go`)
  - `internal/intelclient/**` (Unix socket NDJSON client, auto-start/health, `unevaluated` error mapping)
  - `internal/runner/confine_wait.go` (+ `confine_wait_test.go`) and `internal/daemon/confine_wait.go` (+ test)
  - `cmd/aira/intel.go`, `cmd/aira/mcp_intel.go` (+ tests)
  - Minimal surgical hooks (coordinated at Wave 2 if needed): `cmd/aira/mcp.go`, `cmd/aira/dispatcher.go`, `internal/core/guide_topics.go` (add `intel` guide topic; keep `mcpServerInstructions` <= 1,536 bytes!).
- **Deliverables:**
  1. `aira confine --wait <name|scope-id> [--timeout D] [--diagnose]` (blocks on daemon scope exit event — no polling — returns exit code, peak RSS, and optional `aira-intel` diagnosis).
  2. Parse optional `"intel"` block in `.aira/config` (preserving strict unknown-field behavior outside `"intel"`).
  3. Unix-socket client `internal/intelclient` + `aira intel <subcmd>` CLI + 5 MCP tools registered in `cmd/aira/mcp.go` respecting `scope_dir` (`AIRA-82`).
  4. Verify `CGO_ENABLED=0 GOOS=linux go build ./cmd/aira` succeeds with zero new cgo deps.

#### `ws2-rust-core-index` (Rust — `intel-store` & `intel-parse`)
- **Owned files:**
  - `rust/aira-intel/crates/intel-store/**`
  - `rust/aira-intel/crates/intel-parse/**`
- **Deliverables:**
  1. SQLite store (`rusqlite` bundled, WAL, read-only `mmap_size`, `user_version` migrations) keyed by git common dir + per-file **git blob SHA**: tables `files`, `symbols`, `edges`, `doc_sections`, `ledger_entries`, `commits`, `embeddings`, `verified_cache`, `fts_symbols`, `fts_docs`, `fts_commits`.
  2. Atomic base-index build/sync (`rayon` parallel parse) + **fail-closed `index_state`** (`complete: bool`, `base_sha`).
  3. **Synchronous live worktree overlay:** runs `git diff --name-only <base_sha>` + untracked status in caller's worktree, parses only dirty/branch files in memory (<10 ms), shadows base SQLite rows cleanly (explicit regression test for Claude's PR #4569 line-31 -> line-36 test!).
  4. Native `tree-sitter` extractors for Python, JS/TS, Rust, Go, C (definitions, signatures, exact `start:end` lines, imports, calls, inheritance, decorators, `is_test`).
  5. Markdown heading-tree extractor (`#`..`####`, `§N.M`, GitHub `#slug`, `start:end`, token estimate, `retired` flag).
  6. Batch **SCIP** protobuf ingester (`--scip <path>`) upgrading symbol definitions/references to `confidence='scip'`.
  7. Git commit history indexer + `.aira/config` `entry-v1` ledger & `covers:`/`verifies:` citation extractor.

#### `ws3-rust-tools-det` (Rust — `intel-tools`)
- **Owned files:**
  - `rust/aira-intel/crates/intel-tools/**`
- **Deliverables:**
  1. `inspect_target` (outline, `read_symbol` AST body slicing, prod/test/cross-tree/mesh caller split, transitive test & test-helper closure, `covers:` IDs, last 3 commits, token-budgeted formatter).
  2. `doc_section` & `ledger_and_docs` (`§N.M` / `#slug` / fuzzy heading fetch, ToC mode, full `entry-v1` row + git history + `covers:`/`verifies:` sites + valid status/key schema from `.aira/config`, `retired` warnings, `index_hint` for `docs/README.md`).
  3. `preflight_impact` (recursive CTE multi-hop blast radius, repo `impact` plugin hook, `covers:`/`verifies:` diff check).
  4. `diff_diagnostics` (runs configured checkers like `ruff`/`pyright` on changed files, compares against merge-base blob cache, emits **only new/changed findings**).
  5. `pr_snapshot` (worktree, merge-base ahead/behind, conflict hunks with context, optional `gh pr view` pass-through) & `query_structured` (TOML table/rule lookup, JSON/JSONL filter).
  6. Generic JSON-stdio repo plugin runner with caller-worktree blob-SHA caching and strict timeouts.

#### `ws4-rust-log-diagnose` (Rust — `intel-log`)
- **Owned files:**
  - `rust/aira-intel/crates/intel-log/**`
- **Deliverables:**
  1. `diagnose_log` engine supporting file paths, gate run directories, and `aira confine-log` job handles.
  2. Built-in deterministic parsers for `pytest`, `ruff`, `pyright`, `cargo test`, `go test`, `lint-imports`, `traceability`, and generic Python/Rust/Go tracebacks.
  3. Failure deduplication + automatic 8–12 line worktree source slice fetching around BOTH failing test line and production callee + minimal re-run command generation.
  4. Pluggable repo `log_parsers` hook + secret-redaction filter before returning or passing logs to optional GPU summarizer.

#### `ws5-rust-gpu-scout-verifier` (Rust — `intel-verify` & `intel-scout`)
- **Owned files:**
  - `rust/aira-intel/crates/intel-verify/**`
  - `rust/aira-intel/crates/intel-scout/**`
- **Deliverables:**
  1. **Mechanical Verifier Gate (`intel-verify`)**: validates `ScoutDraft` JSON in <5 ms against `intel-store` + live worktree (path existence, line bounds, verbatim anchor check, graph edge existence, `retired`/`dead` check, hard token budget); outputs structured repair errors for retry.
  2. **Local GPU HTTP Client (`intel-scout`)**: talks to OpenAI-compatible localhost LLM (`llama-server` / `vLLM`) + embedding/reranker endpoint; builds deterministic compact repo-map system prompt for **shared KV prefix caching**; enforces concurrency slot semaphore (`max_slots`) and 9 s wall-clock cap.
  3. **Hybrid Retrieval**: SQLite FTS5 + float16 cosine vector search (SIMD/in-memory loaded from SQLite `embeddings` table) + cross-encoder rerank.
  4. **Grounded Scout Loop**: max 3 local tool iterations -> `intel-verify` -> max 2 targeted repairs -> fail-closed `partial_facts_only` degradation if GPU absent, busy, or unverified.
  5. **Verified Subtree/Flow Cheat-Sheet Cache**: nightly/on-demand generator keyed by `{cited_path: blob_sha}`; only writes to SQLite after passing `intel-verify`.
  6. **PR-Replay Eval Runner (`aira-intel eval`)**: replays historical PRs (`parent_sha` + PR title/body -> ground-truth modified files/tests/ledger IDs) and prints Recall@K, verifier pass rate, p50/p95 latency, and token compactness.

#### `ws6-rust-server-build-and-fee-adapters` (Rust `intel-server` + Build + Reference Adapters)
- **Owned files:**
  - `rust/aira-intel/crates/intel-server/**`
  - `rust/aira-intel/src/main.rs`
  - `Makefile` & `install.sh` (add `build-intel`, `test-intel`, `dist-intel` targets without breaking `make ci` / `make dist`!)
  - `docs/examples/fastest-ee-intel/` (reference `.aira/config` `"intel"` snippet + reference Python adapters for `fastest-ee`: `intel_edges_plugin.py` for mesh/contracts, `intel_impact_plugin.py` wrapping `affected.py`/`impacted_tests.py`/`review_tier.py`, `intel_logs_plugin.py` for `dup-ratchet`/gate dirs/DOM probes, plus fixture tests).
- **Deliverables:**
  1. `aira-intel` daemon (`serve --socket ...`) + direct CLI binary (`index`, `sync`, `inspect`, `docs`, `impact`, `diagnose`, `scout`, `eval`, `warm-cache`).
  2. Fast path isolation: deterministic queries (`inspect`, `docs`, `impact`, `diagnose`) never block behind GPU `scout` slots.
  3. Clean shutdown, socket permission `0600`, graceful startup under `aira confine --service`.
  4. Reference `fastest-ee` adapter suite ready to copy into `fastest-ee` in a follow-up PR.

---

## 6. Wave 2 — Integration, Verification & Empirical Gate

### 6.1 Merge Order (`integrator`, `workspace:"share"`, branch `feat/aira-code-intel`)
1. `ws2-rust-core-index`
2. `ws3-rust-tools-det` + `ws4-rust-log-diagnose` + `ws5-rust-gpu-scout-verifier` (all depend only on `ws2` + `intel-proto`)
3. `ws6-rust-server-build-and-fee-adapters`
4. `ws1-go-aira-bridge` (wire Go <-> Rust E2E integration tests)

### 6.2 Mandatory Verification Suite (`verifier` + Cross-Lineage Adversarial Review)
1. **Go integrity & no-cgo gate:**
   - `aira confine -- make fmt-check vet build`
   - `aira confine -- CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w" -o ~/tmp/aira-verify ./cmd/aira`
   - `aira confine -- go test -race ./internal/app/... ./internal/intelclient/... ./internal/daemon/... ./internal/runner/... ./cmd/aira/...`
   - Confirm `mcpServerInstructions` byte-cap test passes unchanged.
2. **Rust build & test gate:**
   - `aira confine -- cargo test --manifest-path rust/aira-intel/Cargo.toml --all-targets`
   - `aira confine -- cargo clippy --manifest-path rust/aira-intel/Cargo.toml --all-targets -- -D warnings`
3. **The 4 Pyright LSP Counterexample Tests (Run Against Real `fastest-ee` Checkout):**
   - **Line-shift worktree test:** From a session rooted in `~/claude/fastest-ee`, move a function from line 31 to line 36 in a throwaway worktree; verify `aira_inspect` returns line **36** immediately.
   - **Complete-references test:** Query references on a 100+-caller symbol cold and warm; verify **0** silent partial responses (either `index_state.complete == true` with full count in <50 ms, or explicit `unevaluated`).
   - **Latency test:** Verify `inspect_target`, `doc_section`, `preflight_impact`, and `diagnose_log` complete in **<100 ms** p95 on `fastest-ee` (`~1.67M LoC`), with **0** 60 s timeouts.
   - **Memory test:** Verify `aira-intel` peak RSS stays **<250 MiB** during steady-state queries across 5+ concurrent worktrees (vs. ~7 GiB for 20 Pyright LSPs).
4. **Verifier & Degradation Adversarial Tests:**
   - Inject synthetic local-LLM hallucinations (wrong line number, fabricated symbol, non-existent call edge, citation from `docs/retired/`, oversized 3,000-token response) -> verify `intel-verify` rejects/repairs every one.
   - Kill GPU sidecar mid-query -> verify `aira_scout` returns `status: "partial_facts_only"` within timeout with zero hangs and all deterministic tools stay green.
5. **Empirical Yield Gate (Before Enabling GPU Scout by Default):**
   - Run `aira-intel eval` on **30 recent merged `fastest-ee` PRs** (measuring Recall@K, verifier pass rate, latency, output tokens) and a 5–10 task A/B session replay comparing turns and cached/uncached tokens vs. baseline. Publish results with committed reproduction script under `docs/dev/`.

---

## 7. Risks & Mitigations

| Risk | Likelihood | Mitigation |
|---|---|---|
| **GPU VRAM contention across concurrent sessions / WebGL probes** | Medium | Supervise GPU sidecar with `aira confine --service --vram 9G`; cap `max_slots <= 3` with shared KV prefix; fast deterministic tools never touch GPU; `scout` degrades to `partial_facts_only` under backpressure. |
| **Dynamic Python dispatch missed by tree-sitter** | Medium | Explicit `confidence: "ast" | "scip" | "name"` on every edge; batch `scip-python` ingestion upgrades receiver-typed calls without live LSP pain; `ast-grep` remains recommended for bulk rewrites. |
| **MCP tool responses bloating frontier context** | High if unchecked | Hard `budget_tokens` cap enforced in `intel-verify` and tool formatters (~400–600 tokens default); return outlines/signatures first, source slices only on demand. |
| **Rust toolchain / CI build time in `aira` repo** | Low–Medium | Keep `make ci` / `make dist` for Go `aira` fast and independent; build `aira-intel` under explicit `make build-intel` / `dist-intel` targets; Go `aira` runs cleanly with or without `aira-intel` installed. |
| **Stale repo plugin output when worktree edits `affected.toml` / `.importlinter`** | Medium | Key plugin cache by git blob SHA of plugin inputs from the *caller's worktree*; bypass cache when dirty. |
| **Secret leakage into local LLM prompts or cached briefs** | Low | Run deterministic redactor on all log/doc slices before LLM ingestion and before writing `verified_cache`. |

---

## 8. Explicit Deferrals (Not in This Plan)

- **Live incremental IDE/LSP protocol server** — superseded by SQLite + worktree overlay + batch SCIP.
- **Bulk structural code rewriting (`--rewrite`)** — keep `ast-grep` for this; do not duplicate.
- **Multi-machine / cloud-hosted index sync (Spanner/Postgres)** — local-first only (`aira` invariant: nothing leaves the machine).
- **Automatic `docs/README.md` auto-mutation via MCP** — MCP stays strictly read-only (`ReadOnlyHint: true`); `index_hint` returns exact insertion location/format (a separate CLI helper can apply edits if desired later).
- **Training/fine-tuning custom local models** — use off-the-shelf quantized 8B–14B coder + embedding/reranker models via standard OpenAI-compatible HTTP server.
