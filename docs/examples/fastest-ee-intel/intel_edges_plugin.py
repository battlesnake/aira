#!/usr/bin/env python3
"""Reference `fastest-ee` JSON-stdio `edges` adapter for `aira-intel`.

Protocol v1 §5.1 contract:
  Stdin : {"worktree_dir": "<abs>", "changed_files": ["..."], "mode": "full"|"delta"}
  Stdout: NDJSON lines of
          {"src": "...", "dst": "...", "kind": "...", "file": "...", "line": N,
           "confidence": "plugin", "meta": {...}}
"""

from __future__ import annotations

import json
import os
import re
import sys
from pathlib import Path
from typing import Any, Iterator

EXCLUDED_DIRS = {
    ".git",
    ".venv",
    "venv",
    "node_modules",
    "__pycache__",
    "vendor",
    "ohw-study-repos",
    ".claude",
    ".worktrees",
    "dist",
    "build",
}

SCAN_EXTENSIONS = {".py", ".js", ".mjs", ".ts", ".tsx"}

UNIT_PATH_RE = re.compile(
    r"^fastest_ee/(services|steps|gateways|dialers|contracts|libs)/([^/]+)/"
)

PY_DEF_RE = re.compile(r"^\s*(?:async\s+)?(?:def|class)\s+([A-Za-z_][A-Za-z0-9_]*)")
JS_DEF_RE = re.compile(
    r"^\s*(?:export\s+)?(?:async\s+)?(?:function|class)\s+([A-Za-z_$][A-Za-z0-9_$]*)"
)

# Contract binding patterns (Python & JS/TS imports or explicit contract declarations).
CONTRACT_IMPORT_RE = re.compile(
    r"(?:from\s+fastest_ee\.contracts\.([A-Za-z0-9_.]+)\s+import\s+([A-Za-z0-9_,\s*]+)"
    r"|import\s+fastest_ee\.contracts\.([A-Za-z0-9_.]+))"
)
CONTRACT_REF_RE = re.compile(
    r"""(?:CONTRACT_ID|contract_name|contract_schema|binds_contract)\s*[:=]\s*["']([A-Za-z0-9_.:/-]+)["']"""
)

# Mesh / RPC / dialer / gateway / step dispatch call patterns.
MESH_CALL_PATTERNS: list[tuple[re.Pattern[str], str]] = [
    (
        re.compile(
            r"""\b(?:mesh|mesh_client|rpc|dialer)\.(?:call|invoke|request|send|publish)\s*\(\s*["']([A-Za-z0-9_.:/-]+)["'](?:\s*,\s*["']([A-Za-z0-9_.-]+)["'])?"""
        ),
        "mesh_client",
    ),
    (
        re.compile(
            r"""\b(?:call_service|invoke_service|service_client|dial_service)\s*\(\s*["']([A-Za-z0-9_.:/-]+)["'](?:\s*,\s*["']([A-Za-z0-9_.-]+)["'])?"""
        ),
        "service_call",
    ),
    (
        re.compile(r"""["']mesh://([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*)["']"""),
        "mesh_uri",
    ),
    (
        re.compile(
            r"""\b(?:gateway|router|pipeline)\.(?:dispatch|route_to|run_step)\s*\(\s*["']([A-Za-z0-9_.:/-]+)["']"""
        ),
        "gateway_dispatch",
    ),
]


def classify_unit(rel_path: str) -> tuple[str | None, str | None]:
    m = UNIT_PATH_RE.match(rel_path)
    if not m:
        return None, None
    plural, name = m.group(1), m.group(2)
    kind_map = {
        "services": "service",
        "steps": "step",
        "gateways": "gateway",
        "dialers": "dialer",
        "contracts": "contract",
        "libs": "lib",
    }
    return kind_map.get(plural, plural), name


def iter_target_files(worktree: Path, changed_files: list[str], mode: str) -> Iterator[Path]:
    if mode == "delta" and changed_files:
        for rel in sorted(set(changed_files)):
            candidate = (worktree / rel).resolve()
            try:
                candidate.relative_to(worktree)
            except ValueError:
                continue
            if candidate.is_file() and candidate.suffix in SCAN_EXTENSIONS:
                yield candidate
        return

    for root, dirs, files in os.walk(worktree):
        dirs[:] = sorted(d for d in dirs if d not in EXCLUDED_DIRS)
        for fname in sorted(files):
            path = Path(root) / fname
            if path.suffix in SCAN_EXTENSIONS:
                yield path


def scan_file(worktree: Path, file_path: Path) -> list[dict[str, Any]]:
    rel_path = file_path.relative_to(worktree).as_posix()
    unit_kind, unit_name = classify_unit(rel_path)
    try:
        lines = file_path.read_text(encoding="utf-8", errors="replace").splitlines()
    except OSError as exc:
        print(f"intel_edges_plugin: skipping unreadable {rel_path}: {exc}", file=sys.stderr)
        return []

    is_py = file_path.suffix == ".py"
    current_sym: str | None = None
    edges: list[dict[str, Any]] = []

    for lineno, line in enumerate(lines, start=1):
        def_match = (PY_DEF_RE if is_py else JS_DEF_RE).match(line)
        if def_match:
            current_sym = def_match.group(1)

        src = f"{rel_path}::{current_sym}" if current_sym else rel_path
        base_meta: dict[str, Any] = {}
        if unit_kind:
            base_meta["unit_kind"] = unit_kind
        if unit_name:
            base_meta["unit"] = unit_name

        # 1. Contract bindings via import.
        for cm in CONTRACT_IMPORT_RE.finditer(line):
            mod = cm.group(1) or cm.group(3)
            imported = cm.group(2)
            if imported and imported.strip() != "*":
                names = [
                    part.split(" as ")[0].strip()
                    for part in imported.split(",")
                    if part.strip()
                ]
            else:
                names = [mod]
            for sym in names:
                dst = f"contract::{mod}" if sym == mod else f"contract::{mod}.{sym}"
                meta = dict(base_meta)
                meta["pattern"] = "contract_import"
                edges.append(
                    {
                        "src": src,
                        "dst": dst,
                        "kind": "contract_binds",
                        "file": rel_path,
                        "line": lineno,
                        "confidence": "plugin",
                        "meta": meta,
                    }
                )

        # 2. Explicit contract ID/schema declarations.
        for cr in CONTRACT_REF_RE.finditer(line):
            contract_id = cr.group(1)
            meta = dict(base_meta)
            meta["pattern"] = "contract_ref"
            edges.append(
                {
                    "src": src,
                    "dst": f"contract::{contract_id}",
                    "kind": "contract_binds",
                    "file": rel_path,
                    "line": lineno,
                    "confidence": "plugin",
                    "meta": meta,
                }
            )

        # 3. Mesh / service / gateway calls.
        for pattern, pattern_name in MESH_CALL_PATTERNS:
            for mm in pattern.finditer(line):
                target = mm.group(1)
                method = mm.group(2) if mm.lastindex and mm.lastindex >= 2 else None
                dst = f"mesh::{target}.{method}" if method else f"mesh::{target}"
                meta = dict(base_meta)
                meta["pattern"] = pattern_name
                edges.append(
                    {
                        "src": src,
                        "dst": dst,
                        "kind": "mesh_calls",
                        "file": rel_path,
                        "line": lineno,
                        "confidence": "plugin",
                        "meta": meta,
                    }
                )

    return edges


def extract_edges(payload: dict[str, Any]) -> list[dict[str, Any]]:
    worktree_raw = payload.get("worktree_dir")
    if not isinstance(worktree_raw, str) or not worktree_raw.strip():
        raise ValueError("worktree_dir must be a non-empty string")

    worktree = Path(worktree_raw).resolve()
    changed_files = payload.get("changed_files") or []
    if not isinstance(changed_files, list):
        raise ValueError("changed_files must be a list of relative paths")
    mode = payload.get("mode", "full")
    if mode not in ("full", "delta"):
        raise ValueError(f"unsupported mode: {mode!r}")

    seen: set[tuple[str, str, str, str, int]] = set()
    results: list[dict[str, Any]] = []
    for path in iter_target_files(worktree, [str(p) for p in changed_files], mode):
        for edge in scan_file(worktree, path):
            key = (edge["src"], edge["dst"], edge["kind"], edge["file"], edge["line"])
            if key not in seen:
                seen.add(key)
                results.append(edge)

    results.sort(key=lambda e: (e["file"], e["line"], e["kind"], e["src"], e["dst"]))
    return results


def main() -> int:
    try:
        payload = json.load(sys.stdin)
        if not isinstance(payload, dict):
            raise ValueError("stdin payload must be a JSON object")
        edges = extract_edges(payload)
    except Exception as exc:
        print(f"intel_edges_plugin: {exc}", file=sys.stderr)
        return 2

    for edge in edges:
        sys.stdout.write(json.dumps(edge, separators=(",", ":")) + "\n")
    sys.stdout.flush()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
