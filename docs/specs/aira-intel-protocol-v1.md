# AIRA Code & Repo Intelligence Protocol v1 (`aira-intel-protocol-v1`)

**Status:** Frozen (Wave 0 Contract + Additive v1.1 / v1.2 Extensions)  
**Protocol Version:** `1` (additive v1.1 / v1.2 fields remain wire-compatible with v1 clients/servers)  
**Scope:** Wire, configuration, MCP tool, repo-plugin, verifier, and shared domain contracts between `aira` (Go, `CGO_ENABLED=0`) and `aira-intel` (Rust, `rust/aira-intel/`).

---

## 1. Guiding Invariants

1. **No cgo in `aira` (Go):** `CGO_ENABLED=0 GOOS=linux go build ./cmd/aira` must remain clean. All tree-sitter, SQLite-C, SCIP, and vector indexing lives inside `aira-intel`.
2. **Tri-state honesty (`ok` / `partial_facts_only` / `unevaluated` / `error`):**
   - `unevaluated` is never a pass and never exit code `0` (maps to AIRA exit bucket `3`).
   - If `aira-intel` is absent, unreachable, timed out, or its base index is `building`/`missing`, callers receive `status: "unevaluated"` and a `U_INTEL_*` code — never silently empty or partial references.
   - If the optional GPU sidecar is unavailable, saturated, or fails mechanical verification after bounded retries, `aira_scout` strips unverified LLM prose and returns `status: "partial_facts_only"` with verified deterministic facts and explicit `gaps[]`.
3. **Worktree truth wins over `master`:** Every repo-scoped RPC carries both `repo_common_dir` and `worktree_dir`. Base indexes are shared per `repo_common_dir` (keyed by git blob SHA); dirty/branch files in `worktree_dir` synchronously shadow base rows before answers are returned.
4. **Explicit `scope_dir` (AIRA-82):** On MCP, `scope_dir` is a face-only absolute directory argument used by Go to resolve `repo_common_dir` and `worktree_dir`. Relative `scope_dir` is refused on MCP (`E_ARGUMENT_INVALID`).
5. **MCP budget & read-only tools:** All 5 intel MCP tools set `readOnlyHint: true`, `destructiveHint: false`. `mcpServerInstructions` in `cmd/aira/mcp.go` must remain `<= 1,700` bytes; detailed usage lives in `aira skill guide intel`.
6. **Local-only & secret-redacted:** Sockets are Unix domain (`0600`) or `127.0.0.1`. Log/doc slices run deterministic secret redaction (`redact_secrets`) before reaching any LLM prompt, cache row, or response.

---

## 2. `.aira/config` Additive `"intel"` Block

The optional top-level `"intel"` object is accepted in both schema-1 and schema-2 `.aira/config` files. All keys inside `"intel"` are optional. Repositories without `"intel"` continue loading with zero behavioral change and still receive full generic AST, Markdown, git, log, and `entry-v1` intelligence. Strict unknown-field rejection applies inside `"intel"` as well as outside it.

```json
{
  "intel": {
    "languages": ["python", "javascript", "markdown"],
    "exclude_globs": ["vendor/**", ".claude/worktrees/**"],
    "unit_globs": [
      {"kind": "service", "glob": "services/*/**"},
      {"kind": "lib", "glob": "libs/*/**"}
    ],
    "citations": {
      "covers_regex": "\\bcovers:\\s*([A-Z]+-\\d+(?:\\s*,\\s*[A-Z]+-\\d+)*)",
      "verifies_regex": "\\bverifies:\\s*([A-Z]+-\\d+(?:\\s*,\\s*[A-Z]+-\\d+)*)"
    },
    "docs": {
      "weights": [
        {"glob": "docs/MAP.md", "weight": 120},
        {"glob": "docs/architecture/**", "weight": 100},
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
      "ruff": ["ruff", "check", "--output-format=json"],
      "pyright": ["pyright", "--outputjson"]
    },
    "gpu": {
      "llm_url": "http://127.0.0.1:18421/v1",
      "embed_url": "http://127.0.0.1:18422/v1",
      "vram_budget": "9G",
      "max_slots": 2,
      "scout_timeout_ms": 9000,
      "max_output_tokens": 1024
    }
  }
}
```

### Field Reference

| Path | Type | Default / Notes |
|---|---|---|
| `intel.languages` | `string[]` | `[]` (auto-detect supported languages: `python`, `javascript`, `typescript`, `rust`, `go`, `c`, `markdown`) |
| `intel.exclude_globs` | `string[]` | `[]` (gitignore-style globs excluded from base index and overlay) |
| `intel.unit_globs` | `{kind: string, glob: string}[]` | `[]` (maps paths to architectural units for impact & the repo map) |
| `intel.citations.covers_regex` | `string?` | `\bcovers:\s*([A-Z]+-\d+(?:\s*,\s*[A-Z]+-\d+)*)` |
| `intel.citations.verifies_regex` | `string?` | `\bverifies:\s*([A-Z]+-\d+(?:\s*,\s*[A-Z]+-\d+)*)` |
| `intel.docs.weights` | `{glob: string, weight: uint32, retired?: bool}[]` | `[]` (`retired` defaults to `false`; default weight `50`) |
| `intel.docs.index_files` | `string[]` | `[]` (README/index files inspected by `index_hint`) |
| `intel.plugins.edges` | `string[]?` | argv command for `edges` JSON-stdio plugin |
| `intel.plugins.impact` | `string[]?` | argv command for `impact` JSON-stdio plugin |
| `intel.plugins.log_parsers` | `string[]?` | argv command for `log_parsers` JSON-stdio plugin |
| `intel.checkers` | `map<string, string[]>` | `{}` (named checker commands invoked by `diff_diagnostics`) |
| `intel.gpu.llm_url` | `string?` | Localhost OpenAI-compatible chat/completions base URL (`127.0.0.1` / `localhost` only) |
| `intel.gpu.embed_url` | `string?` | Localhost embeddings/reranker base URL |
| `intel.gpu.vram_budget` | `string?` | `"9G"` (passed to `aira confine --vram`) |
| `intel.gpu.max_slots` | `usize?` | `2` (concurrent GPU scout slots; keeps KV cache lean on WSL2/WDDM) |
| `intel.gpu.scout_timeout_ms` | `uint64?` | `9000` (hard wall-clock cap per `aira_scout` call) |
| `intel.gpu.max_output_tokens` | `uint32?` | `1024` (hard generation cap per `/chat/completions` call; `temperature: 0.0`, input prompt capped `<= 4096` tokens) |

#### Recommended Local GPU Sidecar Command (`aira-intel gpu-cmd`)
GPU inference is **off by default** (`llm_url` / `embed_url` unset). When enabling a local `llama-server` on WSL2/Win10 or a dev workstation, run `aira-intel gpu-cmd` to emit the stutter-free defaults (store GGUF models on WSL2 ext4 `~/models/`, never `/mnt/c/`):

```bash
aira confine --service --name aira-intel-llm --vram 9G -- nice -n 10 \
  llama-server --model ~/models/qwen2.5-coder-7b-instruct-q4_k_m.gguf \
  --host 127.0.0.1 --port 18421 -ngl 99 --ctx-size 12288 --parallel 2 \
  -b 512 -ub 256 --poll 0 -t 4 --flash-attn
```

---

## 3. Unix Socket NDJSON-RPC v1 (`aira` <-> `aira-intel`)

### 3.1 Transport & Socket Resolution
- **Socket path precedence:**
  1. `$AIRA_INTEL_SOCKET` (when set and non-empty; used for tests and custom overrides)
  2. `$XDG_RUNTIME_DIR/aira/intel.sock` (when `$XDG_RUNTIME_DIR` is set and non-empty)
  3. `$XDG_STATE_HOME/aira/intel.sock` (when `$XDG_STATE_HOME` is set and non-empty)
  4. `$HOME/.local/state/aira/intel.sock`
- **Permissions:** Parent directory `0700`; socket file `0600`.
- **Framing:** Newline-delimited JSON (NDJSON). Each request is a single UTF-8 JSON line terminated by `\n`; each response is a single UTF-8 JSON line terminated by `\n`. Maximum frame size: `16 MiB`.

### 3.2 Request Envelope (`RpcRequest`)
```json
{
  "protocol_version": 1,
  "request_id": "req-01",
  "repo_common_dir": "/home/user/repo/.git",
  "worktree_dir": "/home/user/repo-wt",
  "tool": "aira_inspect",
  "params": {"target": "src/app.py", "operation": "explain"},
  "budget_tokens": 2000,
  "timeout_ms": 15000
}
```

| Field | Type | Required | Notes |
|---|---|---|---|
| `protocol_version` | `uint32` | yes | Must be `1`. Mismatches return `status: "error"`, `code: "E_INTEL_PROTOCOL"`. |
| `request_id` | `string` | yes | Echoed verbatim in `RpcResponse.request_id`. |
| `repo_common_dir` | `string` | repo tools | Canonical path from `git rev-parse --git-common-dir`. May be empty for `health`/`ping`/`metrics`/`doctor`. |
| `worktree_dir` | `string` | repo tools | Canonical path of the caller's git worktree (`--show-toplevel`). May be empty for `health`/`ping`/`metrics`/`doctor`. |
| `tool` | `string` | yes | One of: `"aira_inspect"`, `"aira_docs"`, `"aira_impact"`, `"aira_diagnose"`, `"aira_scout"`, `"health"`, `"ping"`, `"sync"`, `"index"`, `"embed"`, `"metrics"`, `"doctor"`. |
| `params` | `object` | yes | Tool-specific payload (`{}` if no parameters). |
| `budget_tokens` | `uint32?` | no | Size limit of the whole reply line, counted as 4 bytes per token. Default `2000` (`aira_scout`: `600`), max `8192`. Below about `500` the reply can be larger: the envelope, the warnings and the first result are always sent. |
| `timeout_ms` | `uint64?` | no | How long the client waits, from when it sent the request (default `15000`, at most `60000` for a read). See 3.6. |

### 3.3 Response Envelope (`RpcResponse`)
```json
{
  "protocol_version": 1,
  "request_id": "req-01",
  "ok": true,
  "status": "ok",
  "index_state": {
    "base_sha": "1dfd9df0f0f0838b82daa3a51ddbcee7d96190a3",
    "overlay_files": 2,
    "complete": true,
    "status": "ready"
  },
  "data": {},
  "truncated": false,
  "elapsed_ms": 14,
  "queue_ms": 0
}
```

| Field | Type | Notes |
|---|---|---|
| `protocol_version` | `uint32` | Always `1`. |
| `request_id` | `string` | Mirrors request. |
| `ok` | `bool` | `true` for `"ok"` and `"partial_facts_only"`; `false` for `"unevaluated"` and `"error"`. |
| `status` | `string` | `"ok"` \| `"partial_facts_only"` \| `"unevaluated"` \| `"error"`. |
| `code` | `string?` | Stable AIRA code (omitted when `null`). |
| `message` | `string?` | Human-readable explanation when degraded/unevaluated/error. |
| `index_state` | `object?` | Omitted when the reply did not look at the index (`ping`, `metrics`, a bad argument, a name that was not found, a timeout); `missing` means only that there is no index. `{base_sha: string?, overlay_files: usize, complete: bool, status: "ready"\|"building"\|"missing"\|"error", syncing?: bool, last_sync_error?: string}`. |
| `data` | `any?` | Typed tool result object (omitted when `null`). |
| `truncated` | `bool` | `true` if anything was left out, to fit `budget_tokens`, at an internal cap, or at the deadline. |
| `elapsed_ms` | `uint64` | Server-side wall-clock latency in milliseconds. |
| `queue_ms` | `uint64?` | The part of `elapsed_ms` that a read waited for a free worker. |

### 3.4 Stable Error & Warning Codes (Aligned with `internal/codes/codes.go`)

| Code | `status` | `ok` | Exit Bucket | Meaning |
|---|---|---|---|---|
| `W_INTEL_PARTIAL_FACTS` | `partial_facts_only` | `true` | `0` | GPU unavailable/saturated or verifier retries exhausted; verified deterministic facts + `gaps[]` returned. Also a read that reached its deadline. |
| `U_INTEL_UNAVAILABLE` | `unevaluated` | `false` | `3` | `aira-intel` socket absent or connection refused. |
| `U_INTEL_TIMEOUT` | `unevaluated` | `false` | `3` | RPC or index operation timed out before establishing an answer. |
| `U_INTEL_INDEX_BUILDING` | `unevaluated` | `false` | `3` | Base index build in progress (`index_state.status == "building"`). |
| `U_INTEL_INDEX_MISSING` | `unevaluated` | `false` | `3` | No base index exists yet (`index_state.status == "missing"`). |
| `U_INTEL_UNEVALUATED` | `unevaluated` | `false` | `3` | General unestablished result (never a pass or zero). |
| `E_ARGUMENT_INVALID` | `error` | `false` | `2` | Invalid or missing tool/operation/parameter (reuses existing AIRA code). |
| `E_NOT_PROJECT` | `error` | `false` | `2` | Invalid or non-git `scope_dir` / `worktree_dir` (reuses existing AIRA code). |
| `E_NOT_FOUND` | `error` | `false` | `2` | Named file, symbol, section, or log path does not exist (reuses existing AIRA code). |
| `E_CONFIG_INVALID` | `error` | `false` | `2` | Invalid `.aira/config` `"intel"` block (reuses existing AIRA code). |
| `E_INTEL_PROTOCOL` | `error` | `false` | `2` | Unsupported `protocol_version`, malformed JSON frame, or unknown tool. |
| `E_INTEL_INTERNAL` | `error` | `false` | `4` | Internal daemon/store/I/O error. |
| `E_INTEL_PLUGIN_FAILED` | `error` | `false` | `4` | Repo plugin exited non-zero, timed out, or emitted invalid JSON. |

### 3.5 Daemon Lifecycle & Ops Tools (`health`, `ping`, `sync`, `index`, `embed`, `metrics`, `doctor`)
- **`ping`**: `params: {}` -> `data: {"pong": true, "protocol_version": 1, "version": "<semver>"}`.
- **`health`**: `params: {}` -> `data: {"version": "<semver>", "pid": <u32>, "uptime_ms": <u64>, "socket_path": "<path>", "gpu_configured": <bool>, "gpu_slots_total": <usize>, "gpu_slots_in_use": <usize>, "read_workers": <usize>, "read_workers_busy": <usize>, "read_queue": <usize>}`. `read_queue` counts the reads that wait for a worker.
- **`sync`**: `params: {"force": false}` -> updates base index to current HEAD (incremental by blob SHA) and returns `data: {"base_sha": "<sha>", "files_indexed": <usize>, "files_skipped": <usize>, "symbols_indexed": <usize>, "edges_indexed": <usize>}` plus updated `index_state`.
- **`index`**: `params: {"force": false, "scip_path": "<optional path>"}` -> full rebuild or SCIP ingestion; returns same `IndexData` shape as `sync` plus `scip_edges_ingested: usize`.
- **`embed`** *(v1.1/v1.2, repo-scoped)*: `params: {"scope": "docs"|"code"|"all", "force": false, "batch_size": <usize?>, "max_chunks": <usize?>}` (`scope` defaults to `"docs"`) -> incrementally embeds chunks into SQLite and returns `EmbedResult`: `{"scope": "docs", "model": "<name>", "chunks_embedded": <usize>, "chunks_skipped": <usize>, "chunks_deleted": <usize>, "total_embeddings": <usize>, "elapsed_ms": <u64>}`.
- **`metrics`** *(v1.1, repo scope optional)*: `params: {"since_hours": <u64?>}` -> aggregates local RPC telemetry and returns `MetricsResult`: `{"since_hours": <u64>, "total_calls": <u64>, "by_tool": [{"tool", "calls", "ok", "partial", "unevaluated", "error", "p50_ms", "p95_ms", "mean_tokens"}], "log_path": "<path>"}`.
- **`doctor`** *(v1.1, repo scope optional)*: `params: {}` -> inspects daemon, registered repos, indexes, and optional GPU sidecars, returning `DoctorResult`: `{"daemon_pid": <u32>, "version": "<semver>", "socket_path": "<path>", "checks": [{"name", "status", "detail"}]}`. `status` is one of `ok`, `ready`, `missing`, `not_configured`, `building`, `warning`, `error`, `unreachable`. The CLI derives the verdict: `error` and `unreachable` give `E_INTEL_DOCTOR_FAILED` (exit 1), a status it does not know gives `U_INTEL_UNEVALUATED` (exit 3), and `project:` checks (other registered projects) are shown but decide nothing.

### 3.6 Deadline of a Read
`aira_inspect`, `aira_docs`, `aira_impact` (except `diff_diagnostics`), `aira_diagnose`, `metrics` and `doctor` share a small pool of read workers. The service stops a read before the client gives up: index lookups end at `timeout_ms` minus a margin (a fifth of it, at least 300 ms and at most 3 s). With a `timeout_ms` of 300 or less a read is not started, and `U_INTEL_TIMEOUT` says so.
- A read that is still queued then never starts: `unevaluated`, `U_INTEL_TIMEOUT`.
- A read that is running stops at its next index lookup. A repo plugin that it runs gets no more than the time that is left.
- `aira_inspect` and `aira_diagnose` then return what they have: `partial_facts_only`, `W_INTEL_PARTIAL_FACTS`, `truncated: true`. `message` gives the deadline, and `aira_inspect` names the incomplete parts in `warnings`.
- `aira_docs` and `aira_impact` do not collect partial results: a refused lookup makes the reply `unevaluated`, `U_INTEL_TIMEOUT`, without `data`. The same holds for an `aira_inspect` that had not found its target, and for a "not found" after the deadline.

---

## 4. Five Anticipatory MCP Tools

All five tools are exposed via `aira mcp` with `readOnlyHint: true`, `destructiveHint: false`, and accept face-level `scope_dir` (absolute path, AIRA-82).

### 4.1 `aira_inspect`
Explains a symbol or file, lists the uses of a name (matched by import and name) and the tests that reach it, gives source, finds names and strings, and outlines a file or directory.

- **Params (`InspectParams`):**
  - `target?: string` (required unless `targets` is non-empty): a file, `path:line`, `path:start-end`, an id as an outline prints it, or the end of a qualified name; for `outline` and `explain` also a directory; for `find` the pattern: a regular expression over symbol names, or a string in quotes
  - `targets?: string[]` *(v1.1)* (batch multi-target inspect, capped at `MAX_INSPECT_BATCH = 16`; single-target requests remain 100% backwards-compatible)
  - `operation?: "explain" | "refs" | "tests" | "symbol" | "outline" | "find"` (default `"explain"`; the CLI and MCP faces take `"symbol"` if `names` is given)
  - `names?: string[]` (symbol names to fetch for `operation: "symbol"`)
  - `kinds?: SymbolKind[]`, `path?: string` (`find` only: the kinds of symbols, and the file, directory or glob to look in)
  - `include_slices?: bool` (include source slices; default `true` for `symbol`; a file in `outline` and `explain` has them on request)
  - `as_text?: bool` (one `text` in the place of the lists; the CLI asks for it without `--json`, and MCP always)
  - `budget_tokens?: uint32` (default `2000`)
  - `scope_dir?: string` (MCP face-only)
- **Result (`InspectResult`):** fields come in this order.
  - `target`, `operation`, `resolved_path?`
  - `warnings: string[]`
  - `text?: string` (with `as_text`: all of the following as lines; the other fields are then empty. In a batch, a target that failed is `CODE: target: message`)
  - `sections?: {title: string, lines?: string[]}[]` (`explain` of a symbol, `refs`, `tests`; a place is `path:line kind in function | source line`, or `path:line,line` if the budget is small. A place is listed as a use only if the text of its imports and paths leads to the definition (matched by import and name, without a compiler). All others in the code are under one title, `other places with this name`, calls and imports first, edges of the edges plugin under `plugin edges to this name` (matched by name only), and no title says that a place is no use. The first section has the place of the target, a line on how uses are matched, and `paths matching N exclude patterns not searched` if a non-blank pattern exists. A match has `no wildcard arm` only if the text establishes it, else `wildcard not established`)
  - `doc?: string` (`outline` or `explain` of a file: its own leading doc)
  - `entries?: {path: string, files?: usize, doc?: string, symbols?: string}[]` (`outline` of a directory; `files` is the number of files in a subdirectory that is not entered)
  - `matches?: string[]` (`find`: `path:line kind name | source line`, or `path:line string in name | source line`)
  - `slices: SourceSlice[]` (a cut slice has `truncated: true` and the `end_line` it reaches)
  - `symbols: SymbolRecord[]` (an outline adds `doc` and leaves out `file`, `qualified_name`, `language` and `parent_symbol`, which the `id` says)
  - `covers_ids: string[]`, `verifies_ids: string[]`
  - `batch?: InspectBatchItem[]` *(v1.1, omitted when empty)* (`{target, ok, code?, message?, result?}`)

- **Names.** A name that several symbols have is `E_SELECTOR_AMBIGUOUS` (exit 2) and the message lists them as `path:line kind name`; tests count only if nothing else has the name. An unknown name is `E_NOT_FOUND` with the nearest ones. No operation takes a symbol that is only similar. `aira_impact` `preflight` resolves its targets in the same way.

### 4.2 `aira_docs`
Deterministic Markdown section/ToC reader, `entry-v1` ledger lookup, weighted doc search, index insertion hints, and compact structural repo map.

- **Params (`DocsParams`):**
  - `operation: "section" | "toc" | "ledger" | "search" | "index_hint" | "map"` (required; `"map"` is additive v1.1)
  - `path?: string` (required for `section`, `toc`; optional for `index_hint`)
  - `section?: string` (`§N.M`, `#slug`, or heading substring; used by `section`)
  - `ids?: string[]` (entry IDs, e.g. `["VR-207"]`; used by `ledger`)
  - `query?: string` (search text; used by `search`)
  - `budget_tokens?: uint32` (default `2000`)
  - `scope_dir?: string` (MCP face-only)
- **Result (`DocsResult`):**
  - `operation`
  - `sections: DocSection[]`
  - `slices: SourceSlice[]`
  - `ledger_entries: LedgerDetail[]` (`record: LedgerRecord`, `recent_commits: CommitRecord[]` up to 5, `covers_sites: CitationSite[]`, `verifies_sites: CitationSite[]`, `class_schema?: LedgerClassSchema`)
  - `index_hints: {index_file: string, suggested_section: string, insert_after_line: u32, suggested_line: string}[]`
  - `retired_warnings: string[]`
  - `repo_map?: RepoMapResult` *(v1.1, omitted when null)* (`files_total`, `symbols_total`, `edges_total`, `doc_sections_total`, `units: UnitCount[]`, `languages: LanguageCount[]`, `top_docs: TopDocSummary[]`, `index_files: string[]`, `plugins: string[]`, `checkers: string[]`, `exclusions: {total_globs, notable}`, `gpu: {llm_configured, embed_configured, embeddings_count}`)

### 4.3 `aira_impact`
Blast-radius preflight, merge-base differential checker findings, worktree/PR snapshot, and structured TOML/JSON/JSONL queries.

- **Params (`ImpactParams`):**
  - `operation: "preflight" | "diff_diagnostics" | "pr_snapshot" | "query_structured"` (required)
  - `targets?: string[]` (paths or symbols; defaults to dirty/changed files in `worktree_dir`)
  - `base?: string` (git base ref; defaults to the default branch: the one `origin/HEAD` names, or `main` or `master`. Never guessed: without one, `diff_diagnostics` and `preflight` without `targets` are `unevaluated`)
  - `checkers?: string[]` (subset of keys from `intel.checkers`; defaults to all configured)
  - `path?: string` (target config/data file for `query_structured`)
  - `selector?: string` (dotted/bracket path or filter for `query_structured`)
  - `budget_tokens?: uint32` (default `2000`)
  - `scope_dir?: string` (MCP face-only)
- **Result (`ImpactResult`):**
  - `operation`
  - `preflight?: PreflightReport` (`base_ref?`, `changed_paths`, `unresolved_targets?`, `blast_radius`, `suites`, `test_paths`, `name_matched_test_paths?` (test files matched by name only), `review_tier?`, `docs_only`, `boundaries`, `ratchets`, `citation_diff`, `warnings`)
  - `diagnostics?: DiffDiagnosticsReport` (`base_ref?`, `base_sha?`, `checkers_run`, `checkers?: {name, outcome: "ran"|"failed"|"timed_out"|"skipped"|"unevaluated", detail?}[]`, `new_findings`, `fixed_count`, `unchanged_count`, `warnings`)
  - `pr_snapshot?: PrSnapshotReport` (`worktree`, `branch?`, `base_ref?`, `merge_base_sha?`, `ahead?`, `behind?` (absent when not known), `dirty_files`, `conflict_hunks`, `pr_meta?`)
  - `structured?: StructuredQueryResult` (`path`, `format`, `selector`, `matches`)

### 4.4 `aira_diagnose`
Deterministic failure-log parser with deduplicated clusters, dual source slices (test + production callee in caller's worktree), rule snippets, and minimal rerun commands.

- **Params (`DiagnoseParams`):**
  - `log_path?: string` (path to log file or gate run directory)
  - `job_name?: string` (`aira confine` job name/scope ID resolved via `confine-log`)
  - `include_slices?: bool` (default `true`)
  - `exit_code?: int32` *(v1.2)* (optional observed subprocess exit code so failed jobs with unparsed logs report `unevaluated` rather than fake `ok`)
  - `terminated_by?: string` *(v1.2)* (optional confine termination reason, e.g. `"oom"` or signal name)
  - `budget_tokens?: uint32` (default `2000`)
  - `scope_dir?: string` (MCP face-only)
  - *(At least one of `log_path` or `job_name` is required.)*
- **Result (`DiagnoseResult`):**
  - `source: string`, `tool?: string`, `total_failures: usize`, `clusters: FailureCluster[]`, `warnings: string[]`

### 4.5 `aira_scout`
Hybrid FTS5 + optional local GPU vector/reranker search + grounded local LLM loop gated by the Mechanical Verifier.

- **Params (`ScoutParams`):**
  - `question: string` (required)
  - `scope?: string` (optional path/unit glob restricting retrieval)
  - `max_tokens?: uint32` (default `600`; overrides `budget_tokens` if set)
  - `scope_dir?: string` (MCP face-only)
- **Result:** `VerifiedBrief` (Section 6).

---

## 5. Repo Plugin JSON-stdio Contract

Plugins are short-lived subprocesses invoked with the argv array configured in `.aira/config` `intel.plugins.*`, `cwd = worktree_dir`, JSON written to stdin, and JSON/NDJSON read from stdout. Stderr is captured for diagnostics and never parsed as data.

- **Timeout:** Default `10,000 ms` per plugin invocation.
- **Caching:** Results may be cached in SQLite keyed by `(plugin_kind, argv_hash, input_blob_shas)` computed from the **caller's worktree**; caching is bypassed when any tracked input file is dirty/untracked.

### 5.1 `edges` Plugin
- **Stdin:** `{"worktree_dir": "<abs>", "changed_files": ["..."], "mode": "full"|"delta"}`
- **Stdout (NDJSON, one edge per line):**
  `{"src": "<sym>", "dst": "<sym>", "kind": "<edge_kind>", "file": "<rel_path>", "line": 42, "confidence": "plugin", "meta": {...}}`
  (`confidence` optional, defaults to `"plugin"`; `meta` optional.)

### 5.2 `impact` Plugin
- **Stdin:** `{"worktree_dir": "<abs>", "paths": ["..."], "base_sha": "<sha?>"}`
- **Stdout (single JSON object):**
  `{"suites": ["..."], "test_paths": ["..."], "review_tier": "standard", "docs_only": false, "boundaries": ["..."], "ratchets": ["..."], "warnings": ["..."]}`

### 5.3 `log_parsers` Plugin
- **Stdin:** `{"log_path": "<abs>", "worktree_dir": "<abs>"}`
- **Stdout (single JSON object):**
  ```json
  {
    "handled": true,
    "tool": "custom-gate",
    "failures": [
      {
        "id": "f1",
        "summary": "ratchet regressed by +2",
        "file": "src/foo.py",
        "line": 42,
        "callee_file": "src/bar.py",
        "callee_line": 17,
        "rule_doc": "docs/quality.md#ratchet",
        "rerun_cmd": "make check-ratchet"
      }
    ]
  }
  ```

---

## 6. Mechanical Verifier Gate (`ScoutDraft` -> `VerifiedBrief`)

Every local LLM output in `aira_scout` must parse as `ScoutDraft`:

```json
{
  "claims": [{"text": "Service A calls B via mesh", "evidence_ids": ["e1"]}],
  "citations": [{"id": "e1", "path": "services/a/client.py", "start_line": 40, "end_line": 55, "anchor": "def call_b("}],
  "edges": [{"src": "services/a/client.py::call_b", "dst": "services/b/handler.py::handle", "kind": "mesh_calls"}],
  "ledger_ids": ["VR-207"],
  "test_targets": ["services/a/test_client.py"],
  "gaps": []
}
```

### Verification Checks (Target `< 5 ms`, Deterministic)
1. **Path & bounds:** Every `citation.path` and `test_targets[]` entry exists in the caller's worktree; `1 <= start_line <= end_line <= file_line_count`.
2. **Verbatim anchor:** `citation.anchor` (non-empty) appears verbatim within `[start_line, end_line]` of the live worktree file.
3. **Claim grounding:** Every claim references at least one declared `citation.id` (`evidence_ids` non-empty and all IDs defined).
4. **Graph edges:** Every `edges[]` triple exists in `intel-store` (base + live overlay + plugin edges).
5. **Ledger & retirement honesty:** Every `ledger_ids[]` exists; any dead ledger entry or `docs/retired/` citation emits an explicit warning in `retired_warnings[]` (and is flagged on `VerifiedCitation.retired`).
6. **Secret hygiene:** the shared masker (`redact_as`, `redact_slice`) runs on all snippets/text; unredacted secrets fail verification (`secret_detected`).
7. **Token budget:** Total serialized brief must fit within `max_tokens` (`budget_exceeded` otherwise).

Failures produce `VerificationError[]` (`{kind, item_ref, detail, hint?}`) fed back to the local LLM for at most **2** repair retries. If retries are exhausted (or the GPU sidecar is unavailable/timed out), `aira_scout` strips LLM claims and returns `VerifiedBrief` with `status: "partial_facts_only"`, verified deterministic citations/edges/ledger entries, and explicit `gaps[]`.

---

## 7. Shared Domain Types (`crates/intel-proto`)

All Rust crates share exact serde structs from `intel-proto`:
- `SymbolRecord` (`id`, `name`, `qualified_name`, `kind`, `language`, `file`, `start_line`, `end_line`, `signature?`, `parent_symbol?`, `is_test`, `blob_sha?`)
- `EdgeRecord` (`src`, `dst`, `kind`, `file`, `line`, `confidence: "ast"|"scip"|"name"|"plugin"`, `meta?`)
- `DocSection` (`path`, `heading`, `level`, `section_num?`, `slug`, `start_line`, `end_line`, `token_estimate`, `weight`, `retired`, `blob_sha?`)
- `LedgerRecord` (`id`, `class?`, `status`, `is_dead`, `title`, `file`, `fields`, `body_excerpt?`)
- `CommitRecord` (`sha`, `short_sha`, `author`, `timestamp`, `subject`, `files`, `ledger_ids`)
- `FailureCluster` (`id`, `fingerprint`, `count`, `summary`, `file?`, `line?`, `callee_file?`, `callee_line?`, `test_slice?`, `callee_slice?`, `rule_doc?`, `rerun_cmd?`, `raw_excerpt?`)
- `SourceSlice` (`path`, `start_line`, `end_line`, `content`, `symbol?`, `truncated`, `redacted`)
- `TokenBudget` helper (`estimate_tokens`, `try_consume`, `try_consume_text`, `truncate_text`)
- `redact_secrets(text: &str) -> RedactionResult` & `redact_secrets_str(text: &str) -> String`
- `redact_as(text, TextKind)` (source code or other text), `redact_slice(path, content, start, end)` (masks keys in the whole file, then cuts), `redact_json_value(key, value)`
