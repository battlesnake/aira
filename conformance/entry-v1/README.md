# entry-v1 conformance suite

This directory holds the normative conformance suite for aira's `entry-v1` family ledger format.

## Layout

- `config.json`: schema-2 `.aira/config` used by every case (`slug: "conformance"`, `id_prefix: "FEE"`, `store.dir: "docs/ledger"`, classes `backlog` and `requirement`).
- `expected.json`: pure-ASCII JSON document containing all 66 file cases, 8 store cases, and 11 edit cases.
- `examples/docs/ledger/`: 10 clean entry files that pass every rule together under `config.json`.

## Running the suite

From the repository root (under `aira confine`):

```bash
aira confine --name entry-v1-conformance -- go test ./internal/domain -run '^TestEntryV1Conformance$' -count=1 -v
```

A passing run logs:

```text
entry-v1 conformance: files=66 stores=8 edits=11 mismatches=0
```

## Conventions

- **Pure ASCII**: `expected.json` contains only ASCII bytes (`0x00`–`0x7F`); all non-ASCII Unicode characters are encoded as `\uXXXX` escapes so no hook or editor alters them.
- **File cases (`files`)**: evaluated through stages 1–3 only (stage 4 is tested in store cases).
  - Input bytes are given as `text` (a JSON string carrying `\n`, `\r`, `\u0000`, `\ufeff`, `\u2028`, `\u00a0`, etc. exactly) or `base64` when the bytes are not valid UTF-8.
  - Accepted cases (`"ok": true`) specify `fields` (ordered `[key, value]` pairs in file order), `body` (without its final `\n`), and `title` (derived title). Runners must also assert that canonical `render(fields, body)` equals the input bytes byte-for-byte.
  - Refused cases (`"ok": false`) specify `codes` (the sorted set of unique problem codes).
  - There are zero front-matter lines only when the closing line directly follows the opening line (`---\n---\n`). `---\n\n---\n` has one empty front-matter line (E_ENTRY_LINE).
- **Store cases (`stores`)**: evaluated through stages 1–4 over a whole store.
  - `entries` maps base file names to file contents (JSON strings); `dirs` lists subdirectory names to create inside the store directory.
  - `problems` lists sorted, unique `[file_name, code]` pairs.
- **Edit cases (`edits`)**: test byte-level edit operations and stages 1–3 validation.
  - Each case gives `name` (file name, which selects the class), `before` (input bytes), `op`, and either `after` (exact expected bytes, which must pass stages 1–3) or `error` (expected refusal code).
  - Supported `op` shapes (one kind per case):
    - `{"set": [[key, value], ...]}`
    - `{"unset": [key, ...]}`
    - `{"append": [[key, token], ...]}`
    - `{"remove": [[key, token], ...]}`
    - `{"note": text}`
