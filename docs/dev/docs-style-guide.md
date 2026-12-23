# Human-Facing Documentation Style Guide

This guide governs `README.md` and the user-facing guides under `docs/guide/`. It applies to humans and agents whenever landing user-facing features, commands, flags, or workflow changes.

## 1. Structure: Pyramid Principle

Write top-down so a busy reader gets the answer in the first 30 seconds and drills down only when needed:

1. **Conclusion / value first:** Open every document with 1–2 direct sentences stating what the tool or feature does and why it exists.
2. **Scannable summary + Table of Contents:** Place a concise TOC near the top of `README.md` and every guide. Group capabilities into clear, scannable sections with 1–2 copy-pasteable examples each.
3. **Details pushed down:** Keep edge cases, flag tables, state machines, and recipes in focused guides under `docs/guide/<topic>.md` and protocol specs under `docs/specs/`.

## 2. `README.md` Size and TOC Hygiene

- **Keep `README.md` crisp (~150–220 lines).** Treat it as the front door and map, not the manual.
- **Split deep reference into `docs/guide/<topic>.md`.** One focused topic per guide (`confine-and-aitest.md`, `messageboard.md`, `code-intel.md`, `coordination.md`, etc.).
- **Link both ways:** Every `docs/guide/*.md` file must be linked from `README.md` (in both its capability summary and the guides table) and carry a back-link to `../../README.md` at the top.
- **Portable anchors:** Prefer `and` over `&` in headings that appear in TOCs so `#anchor` links work identically across GitHub and local Markdown viewers.

## 3. Tone and Honesty

Match AIRA's existing voice:

- **Direct and grounded.** Explain concrete behaviour, trade-offs, and limits plainly. No marketing fluff, hype adjectives, or vague promises.
- **Never invent commands, flags, or behaviour.** Verify every CLI verb, subverb, flag, environment variable, config key, and MCP tool argument against actual code (`cmd/aira/`, `internal/install/`, `install.sh`, `Makefile`) before writing it down.
- **Tri-state honesty applies to docs too.** Clearly distinguish `pass`, `fail`, and `unevaluated`; state when a feature is advisory (e.g. `--ci=shim`), optional (e.g. `aira-intel`, local GPU), or fail-closed.
- **Never name deleted historical symbols.** Live docs outside `docs/superpowers/` and `docs/plans/` are checked by `TestNoLiveCodeOrDocNamesTheDeletedPrior`.

## 4. Landing Checklist

Before merging any PR that adds, changes, or removes a user-facing command, flag, hook, or workflow:

1. **Update the relevant guide** under `docs/guide/*.md` (or add a new guide if introducing a new top-level subsystem).
2. **Update `README.md` only if** top-level capabilities, Quick Start, architecture diagram, or the guides table/TOC changed — keep `README.md` within ~150–220 lines.
3. **Verify every command and flag** shown in examples against the live CLI (`aira help`, `aira <verb> --help`, or source code).
4. **Verify all relative links and anchors** resolve to real files and headings.
5. **Run the doc invariant test:**
   ```sh
   make test-docs
   # or directly:
   go test ./internal/daemon -run '^TestNoLiveCodeOrDocNamesTheDeletedPrior$' -count=1
   ```
   Confirm exit code `0`.
