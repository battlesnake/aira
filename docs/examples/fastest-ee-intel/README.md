# `fastest-ee` Reference Adapters for `aira-intel`

This directory contains the ready-to-adopt configuration snippet and thin
JSON-stdio repo plugins connecting `fastest-ee`'s domain-specific conventions
(service mesh, contracts, `affected.py`, `impacted_tests.py`, `review_tier.py`,
`dup-ratchet`, gate run directories, and DOM/WebGL probes) to `aira-intel`
without embedding repo-specific logic inside the Rust core.

All three plugins strictly implement the frozen contract in
[`docs/specs/aira-intel-protocol-v1.md`](../../specs/aira-intel-protocol-v1.md)
(§5).

## Files

- `aira-intel-config.json` — additive `"intel"` block to merge into
  `fastest-ee`'s `.aira/config`.
- `intel_edges_plugin.py` — `edges` plugin emitting NDJSON `contract_binds` and
  `mesh_calls` edges (`confidence: "plugin"`).
- `intel_impact_plugin.py` — `impact` plugin wrapping `affected.py`,
  `impacted_tests.py`, and `review_tier.py` with graceful fallback when any
  script is absent or fails.
- `intel_logs_plugin.py` — `log_parsers` plugin parsing `dup-ratchet`
  regressions, gate run directories (`gate_summary.json` / `[FAIL]` logs), and
  headless DOM/WebGL probe failures.
- `test_adapters.py` — `unittest`/`pytest` fixture test suite validating the
  config schema and all three adapters.

## Adoption in `fastest-ee`

1. Copy the three Python adapters into `fastest-ee/scripts/` and mark them
   executable:

   ```bash
   cp docs/examples/fastest-ee-intel/intel_*_plugin.py /path/to/fastest-ee/scripts/
   chmod +x /path/to/fastest-ee/scripts/intel_*_plugin.py
   ```

2. Merge the top-level `"intel"` object from `aira-intel-config.json` into
   `fastest-ee/.aira/config`.

3. Build and install `aira-intel` from the `aira` repository:

   ```bash
   make build-intel
   ./install.sh --with-intel
   ```

4. Run the `aira-intel` daemon under `aira confine --service` (or directly for
   local testing):

   ```bash
   aira confine --service --name aira-intel -- aira-intel serve
   aira-intel health
   ```

5. Build or refresh the shared base index for `fastest-ee`:

   ```bash
   aira-intel index --repo /path/to/fastest-ee
   ```

6. (Optional) Start a local GPU sidecar for `aira_scout` with WSL2/Win10
   stutter-free defaults (store GGUF models on WSL2 ext4 `~/models/`, never
   `/mnt/c/`). Print the exact command with `aira-intel gpu-cmd`:

   ```bash
   aira confine --service --name aira-intel-llm --vram 9G -- nice -n 10 \
     llama-server --model ~/models/qwen2.5-coder-7b-instruct-q4_k_m.gguf \
     --host 127.0.0.1 --port 18421 -ngl 99 --ctx-size 12288 --parallel 2 \
     -b 512 -ub 256 --poll 0 -t 4 --flash-attn
   ```

## Running Adapter Tests

```bash
python3 -m unittest discover -s docs/examples/fastest-ee-intel -v
```
