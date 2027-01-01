# Code & Repository Intelligence (`aira intel`)

> Back to [README.md](../../README.md) · Protocol Spec: [aira-intel-protocol-v1.md](../specs/aira-intel-protocol-v1.md) · Example Config & Plugins: [docs/examples/fastest-ee-intel/](../examples/fastest-ee-intel/)

`aira intel` connects AIRA's pure-Go CLI and MCP server to an optional Rust companion daemon (`aira-intel`) over a local Unix socket. It gives agents deterministic, token-budgeted answers about symbols, callers, Markdown docs, ledgers, change impact, and failure logs — while keeping the main `aira` binary `CGO_ENABLED=0` and zero-dependency.

## Contents

- [Architecture and Live Worktree Overlay](#architecture-and-live-worktree-overlay)
- [Installation and Lifecycle](#installation-and-lifecycle)
- [The 5 Tools (CLI and MCP)](#the-5-tools-cli-and-mcp)
- [Repository Configuration (`.aira/config`)](#repository-configuration-airaconfig)
- [Optional Local GPU Sidecar](#optional-local-gpu-sidecar)
- [What Is Masked, and What Is Not](#what-is-masked-and-what-is-not)
- [Tri-State Honesty](#tri-state-honesty)

---

## Architecture and Live Worktree Overlay

- **Shared base index, live worktree truth:** Base indexes (tree-sitter AST, Markdown sections, FTS5, optional SCIP edges) are shared per git common dir and keyed by git blob SHA. On every query, `aira` sends both `repo_common_dir` and the caller's `worktree_dir`, and `aira-intel` overlays dirty and branch-modified files before it answers. It keeps what it parsed for as long as the file does not change. Your worktree always wins over `master`.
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
aira intel status                          # daemon health, uptime, socket, read queue, GPU slot state
aira intel sync                            # incremental base index sync to HEAD
aira intel sync --force                    # full base rebuild
aira intel sync --scip index.scip          # ingest SCIP symbol/edge graph
```

---

## The 5 Tools (CLI and MCP)

Every tool is available both on the CLI (`aira [--scope-dir DIR] intel <subcmd>`) and via `aira mcp`.

**Size.** `--budget N` (`budget_tokens`) limits the whole reply, counted as 4 bytes per token: default 2000, maximum 8192 (`scout --max-tokens`: default 600). Below about 500 the reply can be larger than that. `inspect` gives up detail, such as source lines, before it leaves out places, and cuts from the end. `truncated: true` means that something was left out.

**Time.** The client sends its time limit (15 s) with each request. An `inspect` or `diagnose` that reaches it returns what it has as `partial_facts_only` with `truncated: true`, and `inspect` names what is missing. `docs`, `impact`, and a read that found no free worker in that time are `unevaluated` (`U_INTEL_TIMEOUT`). `queue_ms` is the time spent waiting for a worker.

**Index state.** `index_state` is there only if the reply looked at the index. `missing` means that there is no index yet: run `aira intel sync`.

### 1. `aira_inspect` / `aira intel inspect`

```sh
aira intel inspect --op outline internal/core                 # the files of a directory, with their docs
aira intel inspect --op find hook                             # symbols with "hook" in their name
aira intel inspect DB.PollBoard                               # what it is and who uses it
aira intel inspect --op refs ToolName                         # uses, matched by import and name
aira intel inspect --op tests DB.PollBoard                    # the tests that call it
```

For a string or a line that you already know, `git grep` or reading the file is better. In a blind test of 16 code-understanding questions, answers written with intel first scored the same as grep and file reads alone and took more tool calls and output tokens ([results](../dev/2027-01-01-intel-retest-results.md)); impact, diff diagnostics and failure-log diagnosis were not compared.

The CLI prints text. `--json` gives the same as lists, and MCP carries the text in `data.text`. A reply that is not a full answer begins with its code, and `note:` lines say what is cut or missing.

**`explain`** is what `inspect` does without `--op`.

- For a symbol: its doc comment word for word; the definition (a type with its fields or variants, or its required methods in full and its others as `... N lines`; a function of up to 30 lines whole); the types that implement or extend it, those in tests apart; where it is constructed or selected; the matches on an enum; its callers, or for a type its other uses, matched by import and name; the tests that use it, matched the same way; and the other places with the name. A count is of places, and `(0)` says that none is matched, not that there is none. Each list is short: `and N more` leads to `refs`, or for the tests to `tests`.
- For a file: its doc, then its symbols, each with the first paragraph of its doc. For a directory: its outline.

**`refs`** lists the uses of a function, type, variant, field, constant or macro, matched by import and name without a compiler, as `path:line kind in function | source line`. The kinds are `implements`, `construct`, `match`, `call`, `type`, `field`, `value` and `import`; uses in tests are a list of their own. For an enum there is one line for each `match`, with its number of arms and what is known of a wildcard arm. The line says `no wildcard arm` only if no arm has a part that can take more than what it names; it gives the line of an arm that takes everything; and in all other cases, as with `Kind::B(_)`, `Some(_)`, an arm with a guard or a form that the parser does not know, it says `wildcard not established`. The files are searched when you ask, so nothing depends on the age of the index. Paths under `intel.exclude_globs` are not searched, and a line of the reply says so: `paths matching 2 exclude patterns not searched` for two non-blank globs.

- Uses are matched by import and name: from the text of imports and paths, with no compiler. A rare layout can list a place wrongly, or leave a real use among the other places.
- A use is listed by its kind, or under `uses in tests`, only if the text leads to the definition: by an import, by a path, by a name that the file (in Go the package) defines, or by `self` in the type itself. An import is followed through the files that hand the name on, as `pub use`, `import *` and `export ... from` do, and only if each of them does. A path leads there only if nothing nearer has its first name: a module that the file of its parent has inline (`mod kinds { .. }`), a package or module of that name in a directory of the importer below the directory where imports begin, or in Python a binding of the name in the scope of the import (`Kind = Other`). The type of a variable is not worked out, so `queue.push()` is not matched, even if nothing else in the project is called `push`.
- Every other place in the code with the name is under `other places with this name`. The title says nothing more: some of them can be uses, and `refs` never says that one is not. A call through a trait or a base class (`self.push()` in a default method, `Trait::push(x)`), a second name (`type Shape = Kind`) and a local variable of that name are all there. Places outside tests come first, and among them calls and imports; a small budget drops the last ones first, and a `note:` says how many lines of a list are shown.
- Other definitions of the name, and places in comments, strings and files that are not indexed as code, are lists of their own. So is a file that there was no time to read.
- The edges of an `intel.plugins.edges` plugin are under `plugin edges to this name`. The index attaches such an edge to every symbol of the name it points to, so some of them can be edges to another symbol of that name.
- Not followed, so among the other places: a second name for the symbol (`use Kind as K2`, then `K2`, in another file), a name that a macro or `module.exports` hands on, an import that depends on a changed `sys.path` or on the configuration of a build tool, in Go a method that is reached through an embedded type or a package of a project without `go.mod`, and in Rust a method that several implementations give one type (`Fault::from`).
- In no list: a name directly followed or preceded by `$`, in every language, because `$` counts as part of a word (the name in the Python string `r"^Reader$"` is not found).
- Listed as a use although it is not, seen only in made-up layouts: in Python a name that another function rebinds through `global Kind`, or a module path rebound after its import (`import app.kinds`, then `app.kinds = app.other`); in Rust a path into a one-line inline module (`pub mod inner { .. }`) beside `inner.rs`, or into an inline module nested in another inline module beside a file of that path.

**`tests`** lists the tests that use a symbol themselves, or through one helper or fixture in the test code (`via helper`), and the command that runs them. The places in tests that have the name without such a path, for example as a method of a variable, are a second list: `other places in tests with this name`.

```sh
aira intel inspect --op find '^Poll' --kind method --path internal/store
aira intel inspect --op find '"aira_scout"'                   # the string, in every language
aira intel inspect --op outline internal/daemon/board.go      # the symbols of a file
aira intel inspect --op symbol DB.PollBoard                   # the source of one symbol
aira intel inspect internal/daemon/board.go --names handleBoardPost,handleBoardPoll
```

**What a target names.** `inspect` and `impact --op preflight` accept a file, `path:line`, `path:start-end`, an id that an outline printed (`path::Type.name`), a name, or the end of a qualified name (`DB.PollBoard`; `.` and `::` are the same). A name must mean one symbol. Tests count only if nothing else has the name. If several symbols have it, the answer is `E_SELECTOR_AMBIGUOUS` with the candidates as `path:line kind name`. If none has it, it is `E_NOT_FOUND` with up to 5 of the nearest names. A path that `intel.exclude_globs` excludes is reported as excluded. A bare name that is also a directory means the directory: `explain` outlines it and names the symbols that are called the same, and `symbol`, `refs` and `tests` refuse it. A line past the end of the file is `E_NOT_FOUND`, and a blank one is said to be blank. In `--names` and in preflight targets, a name that fails is a warning as long as another one is found.

**`find`** lists `path:line kind name | source line`, production before tests.

- A plain pattern is a regular expression, in any letter case, over the names and qualified names of symbols; a part of a name is enough. `--kind` takes `function`, `method`, `struct`, `class`, `enum`, `trait`, `interface`, `const`, `var`, `type_alias`, `macro`, `module` or `other`.
- A pattern in quotes is a whole string literal in any text file that is not ignored or excluded, which is also how the keys of JSON and dictionaries look, or the name in a Go struct tag. Keys without quotes (YAML, TOML, JavaScript) are not found. The pattern is one line. The hit names the symbol around it.
- `--path` is a file, a directory or a glob. The directory that a glob begins with must be in the worktree and not excluded.

**`outline <file>`** gives the doc of the file, and for each symbol its id, lines, signature and the first paragraph of its doc comment (Go, Rust, Python, JavaScript, TypeScript and C). **`outline <directory>`** gives each indexed file with one line of its doc and its main symbols, source before documents and tests. It goes as deep as the budget allows; a directory it does not enter is one entry with its number of files. Both give up docs before they leave out symbols or files, and say so.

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

`diff_diagnostics` runs each checker under `aira confine` with a 15 s limit on its run time; the wait for admission is not counted. The checkers of one request are bounded at 4 minutes in total, and the call at 5. A checker that was still queued then, or was refused, is reported as `unevaluated`: it never ran, so it neither passed nor failed. A checker that exits non-zero without at least one finding (a failed build script, a crash, a configuration error) is `failed`, not `ran`. If it reported a finding and then crashed, it is still `ran`. Findings are compared for the changed files only; errors that the checker reports in other files are counted in `warnings`.

The checkers run directly, without the queue, when the intel server finds no `aira` on its `PATH`, is itself in a confined job, cannot use `aira.slice`, or has `AIRA_INTEL_NO_CONFINE=1`. No other `aira intel` call waits for admission: see [What Waits in the Queue](confine-and-aitest.md#what-waits-in-the-queue).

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

## What Is Masked, and What Is Not

Text taken from files, logs and ledger entries passes through one masker, which replaces a recognised secret by `[REDACTED]` and sets `redacted: true` on a source slice. Files whose name says that they hold secrets are never opened or indexed: `.env`, `.env.*`, `*.env`, `.envrc`, `*.pem`, `*.key`, `*.p12`, `*.pfx`, `*.ppk`, `*.jks`, `*.keystore`, `*.tfvars`, `*.tfstate`, `.netrc`, `.npmrc`, `.pypirc`, `.pgpass`, `.my.cnf`, `.git-credentials`, `.htpasswd`, `.dockercfg`, `*credentials.json`, `service-account*.json`, `client_secret*.json`, `.aws/credentials`, `.kube/config`, `.docker/config.json` and SSH private keys (`id_rsa` and its siblings), also with a backup suffix. A program or document that is only named after a key (`id_rsa_test.go`) is an ordinary file. A refused file is left out of the index without a count or a warning. Other files that may hold secrets, such as `secrets.yaml`, are opened and only masked.

**Masking is best effort. `redacted: false` means that no known shape was found. It does not mean that the text holds no secret.** Do not commit secrets and rely on this.

| Recognised | Example |
|---|---|
| A value after a key that names a credential, in any spelling | `db_password = "..."`, `dbPassword: ...`, `API_KEY=...`, `token := "..."` |
| Every string and number below such a key in `query_structured`, for every selector, and in ledger fields | `{"clientSecret": ..., "credentials": {"user": ...}}` |
| Private key blocks, also in a slice cut from the middle of one | `-----BEGIN ... PRIVATE KEY-----` |
| Passwords in URLs, `Bearer` tokens, `Authorization: Basic` headers, tokens with a well-known prefix | `redis://:...@host`, `ghp_...`, `sk-...` |

Not recognised: a secret under a name that does not look like one; a literal passed to a function; a list, a block or a multi-line value after a key in plain text; XML element text; encoded data; and the words after the first space of an unquoted pass phrase. After `:`, a first word of fewer than 8 letters with more words behind it is taken for prose and also stays visible (`password: hunter two`).

Also not recognised: `key => value`, a comparison (`password == "..."`), `#define API_KEY "..."`, `char password[] = "..."`, the names `pass`, `auth`, `secret_id` and `session_key`, and the quoted body lines of a private key that has no END line.

`query_structured` masks the document before the selector runs, so a filter on a credential key compares with `[REDACTED]`.

An unquoted word is read by file type. In a settings file, a document, a shell script or a log it is the value, so `password = supplied` is masked there. In source code it is usually a variable, so the same line stays readable; an unquoted secret in a source comment can therefore stay visible. A key that ends in a describing word (`token_count`, `password_file`) is not a credential, and neither is `tokens`.

---

## Tri-State Honesty

| Status | Exit | Meaning |
|---|---:|---|
| `ok` | `0` | Complete verified answer from base index + live worktree overlay |
| `partial_facts_only` (`W_INTEL_PARTIAL_FACTS`) | `0` | `aira_scout` degraded cleanly to verified deterministic facts + `gaps[]` |
| `unevaluated` (`U_INTEL_UNAVAILABLE`, `U_INTEL_TIMEOUT`, `U_INTEL_INDEX_BUILDING`, `U_INTEL_INDEX_MISSING`) | `3` | Daemon down, timed out, or base index not ready — never disguised as an empty pass |
| `error` (`E_*`) | `2` / `4` | Invalid arguments/config (`2`) or internal/plugin failure (`4`) |
