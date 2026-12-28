# Code & Repository Intelligence (`aira intel`)

> Back to [README.md](../../README.md) · Protocol Spec: [aira-intel-protocol-v1.md](../specs/aira-intel-protocol-v1.md) · Example Config & Plugins: [docs/examples/fastest-ee-intel/](../examples/fastest-ee-intel/)

`aira intel` connects AIRA's pure-Go CLI and MCP server to an optional Rust companion daemon (`aira-intel`) over a local Unix socket. It gives agents deterministic, token-budgeted answers about symbols, callers, Markdown docs, ledgers, change impact, and failure logs — while keeping the main `aira` binary `CGO_ENABLED=0` and zero-dependency.

## Contents

- [Architecture and Live Worktree Overlay](#architecture-and-live-worktree-overlay)
- [Installation and Lifecycle](#installation-and-lifecycle)
- [The 5 Tools (CLI and MCP)](#the-5-tools-cli-and-mcp)
- [Repository Configuration (`.aira/config`)](#repository-configuration-airaconfig)
- [Optional Local GPU Sidecar](#optional-local-gpu-sidecar)
- [Tri-State Honesty](#tri-state-honesty)

---

## Architecture and Live Worktree Overlay

- **Shared base index, live worktree truth:** Base indexes (tree-sitter AST, Markdown sections, FTS5, optional SCIP edges) are shared per git common dir and keyed by git blob SHA. On every query, `aira` sends both `repo_common_dir` and the caller's `worktree_dir`, and `aira-intel` synchronously overlays dirty and branch-modified files before returning results. Your worktree always wins over `master`.
- **Local Unix socket:** `$AIRA_INTEL_SOCKET` > `$XDG_RUNTIME_DIR/aira/intel.sock` > `$XDG_STATE_HOME/aira/intel.sock` > `~/.local/state/aira/intel.sock` (`0600`).
- **Explicit `scope_dir` on MCP:** All 5 MCP tools are read-only (`readOnlyHint: true`) and accept an optional absolute `scope_dir` override so multi-worktree agents always query the right checkout (relative `scope_dir` is refused with `E_ARGUMENT_INVALID`).

---

## Installation and Lifecycle

`./install.sh` builds and installs `aira-intel` and enables `aira-intel.service` (systemd user unit, capped at `MemoryMax=2G`, `Nice=10`) by default. To build or install the Rust sidecar separately:

```sh
make build-intel            # cargo build --release --manifest-path rust/aira-intel/Cargo.toml
make install-intel          # install into ~/.local/bin/aira-intel
make install-intel-service  # install and start systemd user unit aira-intel.service
```

Check health and manage the index from any repository:

```sh
aira intel status                          # daemon health, uptime, socket, GPU slot state
aira intel sync                            # incremental base index sync to HEAD
aira intel sync --force                    # full base rebuild
aira intel sync --scip index.scip          # ingest SCIP symbol/edge graph
```

---

## The 5 Tools (CLI and MCP)

Every tool is available both on the CLI (`aira [--scope-dir DIR] intel <subcmd>`) and via `aira mcp`.

### 1. `aira_inspect` / `aira intel inspect`
Inspect a file or symbol: AST outline, exact symbol bodies, callers/callees split (`same_pkg`, `cross_tree`, `mesh_or_contract`, `test`), covering tests/fixtures, traceability citations (`covers:`/`verifies:`), local test command, and recent commits.

```sh
aira intel inspect internal/daemon/board.go --op target
aira intel inspect internal/daemon/board.go --op outline
aira intel inspect internal/daemon/board.go --op symbol --names handleBoardPost,handleBoardPoll --slices
```

### 2. `aira_docs` / `aira intel docs`
Deterministic Markdown ToC/section reader, `entry-v1` ledger lookup (with commits and `covers:`/`verifies:` sites), weighted doc search, and index insertion hints — with explicit warnings when hitting `retired` docs or dead ledger entries.

```sh
aira intel docs --op toc --path docs/specs/aira-board-protocol-v1.md
aira intel docs --op section --path docs/specs/aira-board-protocol-v1.md --section "§3"
aira intel docs --op ledger --ids VR-207
aira intel docs --op search --query "cursor ahead"
aira intel docs --op index_hint --path docs/guide/messageboard.md
```

### 3. `aira_impact` / `aira intel impact`
Transitive blast radius and minimal test targets (`preflight`), new-only base-vs-head lint/type diagnostics (`diff_diagnostics`), worktree/PR/conflict snapshot (`pr_snapshot`), and structured TOML/JSON/JSONL queries (`query_structured`).

```sh
aira intel impact --op preflight                              # defaults to files changed since the base, dirty files included
aira intel impact --op preflight --targets src/auth.py,src/api.py
aira intel impact --op diff_diagnostics --base origin/main --checkers ruff,pyright
aira intel impact --op pr_snapshot --base origin/main
aira intel impact --op query_structured --path Cargo.toml --selector dependencies
```

`diff_diagnostics` runs each checker under `aira confine` with a 15 s limit on its run time; the wait for admission is not counted. One request is bounded at 4 minutes in total. A checker that was still queued then, or was refused, is reported as `unevaluated`: it never ran, so it neither passed nor failed. A checker that exits non-zero without at least one finding (a failed build script, a crash, a configuration error) is `failed`, not `ran`. If it reported a finding and then crashed, it is still `ran`. Findings are compared for the changed files only; errors that the checker reports in other files are counted in `warnings`.

The base is `--base`, or else the default branch: the one `origin/HEAD` names, or `main` or `master`. The answer names it in `base_ref`. If there is none, `diff_diagnostics` and `preflight` without `--targets` are `unevaluated`, and `pr_snapshot` leaves out `ahead` and `behind`: pass `--base <ref>`.

`preflight` lists test files in two places. Those in `test_paths` reach the change by a resolved call. Those in `name_matched_test_paths` only call something of the same name (a Go method call `s.Charge()` is always such a match), so they can be about another symbol. Run both lists when you need every test that may cover the change.

### 4. `aira_diagnose` / `aira intel diagnose`
Parses failure logs, gate output directories, or `aira confine` job handles into deduplicated failure clusters with dual worktree source slices (failing test + production callee), rule doc snippets, and minimal rerun commands.

```sh
aira intel diagnose --log-path ~/tmp/pytest.log
aira intel diagnose --job-name ci-gate
```

A gate directory passes only if every text file in it has its own exit file with `0` beside it (`pytest.log` or `pytest.stdout.log` with `pytest.exit`, `.rc` or `.status`; the names must match in case). Every text file counts, not only logs: a `README.md` or `junit.xml` needs one too. Only hidden files, `summary.json`, `gate.json` and `results.json` do not. With a non-zero exit file the directory does not pass, even if a second exit file of the same stage says `0`. Otherwise the answer is `unevaluated` and names the files without an exit code, or says that not every file was read (more than 256 files, too deep, a link out of the directory, or a name that can hold secrets).

Also wired directly into `aira confine --wait <name|scope-id> --diagnose`, which invokes `aira_diagnose` automatically on non-zero exit (and reports an honest `unevaluated` note if `aira-intel` is not running, without failing the wait itself).

### 5. `aira_scout` / `aira intel scout`
Hybrid FTS5 + optional local GPU vector/reranker retrieval and a grounded brief gated by a deterministic **Mechanical Verifier** (verifies file paths, line bounds, verbatim anchors, graph edges, ledger IDs, secret redaction, and token budget in `<5 ms`).

```sh
aira intel scout "How does cursor compaction report retention gaps?" --scope internal/
```

When the optional GPU sidecar is unconfigured, saturated, or fails verification after 2 repair retries, `aira_scout` strips unverified LLM prose and fails closed to `status: "partial_facts_only"` (`W_INTEL_PARTIAL_FACTS`) with verified deterministic facts and explicit `gaps[]`.

---

## Repository Configuration (`.aira/config`)

Repositories with no `"intel"` block still get full generic AST (`python`, `javascript`, `typescript`, `rust`, `go`, `c`, `markdown`), Markdown, git, log, and `entry-v1` intelligence. To add repo-specific units, doc weights, checkers, or JSON-stdio plugins, add an optional `"intel"` block to `.aira/config`:

```json
{
  "intel": {
    "languages": ["python", "go", "markdown"],
    "exclude_globs": ["vendor/**", ".claude/worktrees/**"],
    "unit_globs": [
      {"kind": "service", "glob": "services/*/**"}
    ],
    "docs": {
      "weights": [
        {"glob": "docs/architecture/**", "weight": 100},
        {"glob": "docs/retired/**", "weight": 5, "retired": true}
      ],
      "index_files": ["docs/README.md"]
    },
    "plugins": {
      "edges": ["python3", "scripts/intel_edges_plugin.py"],
      "impact": ["python3", "scripts/intel_impact_plugin.py"],
      "log_parsers": ["python3", "scripts/intel_logs_plugin.py"]
    },
    "checkers": {
      "ruff": ["ruff", "check", "--output-format=json"],
      "pyright": ["pyright", "--outputjson"]
    }
  }
}
```

Unknown fields inside `"intel"` are strictly rejected (`E_CONFIG_INVALID`). See [docs/examples/fastest-ee-intel/](../examples/fastest-ee-intel/) for a complete working plugin example.

---

## Optional Local GPU Sidecar

GPU inference is **off by default** (`intel.gpu.llm_url` and `embed_url` unset) and only accepts localhost URLs (`127.0.0.1` / `localhost`). Config defaults under `intel.gpu` are tuned to prevent desktop/WSL2 stutters (`vram_budget: "9G"`, `max_slots: 2`, `scout_timeout_ms: 9000`, `max_output_tokens: 1024`); at runtime, inference also enforces fixed non-configurable safeguards (temperature hardcoded to `0.0`, input prompts capped at `<= 4096` tokens, and deterministic secret redaction before prompts).

Print the recommended stutter-free `llama-server` command (keep GGUF models on native ext4 `~/models/`, never `/mnt/c/`):

```sh
aira-intel gpu-cmd
```

This prints a `llama-server` invocation wrapped in `aira confine --service --name aira-intel-llm --vram 9G -- nice -n 10 ...` so VRAM admission is gated cleanly alongside other GPU jobs.

---

## Tri-State Honesty

| Status | Exit | Meaning |
|---|---:|---|
| `ok` | `0` | Complete verified answer from base index + live worktree overlay |
| `partial_facts_only` (`W_INTEL_PARTIAL_FACTS`) | `0` | `aira_scout` degraded cleanly to verified deterministic facts + `gaps[]` |
| `unevaluated` (`U_INTEL_UNAVAILABLE`, `U_INTEL_TIMEOUT`, `U_INTEL_INDEX_BUILDING`, `U_INTEL_INDEX_MISSING`) | `3` | Daemon down, timed out, or base index not ready — never disguised as an empty pass |
| `error` (`E_*`) | `2` / `4` | Invalid arguments/config (`2`) or internal/plugin failure (`4`) |
