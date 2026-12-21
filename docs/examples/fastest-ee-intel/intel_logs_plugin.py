#!/usr/bin/env python3
"""Reference `fastest-ee` JSON-stdio `log_parsers` adapter for `aira-intel`.

Protocol v1 §5.3 contract:
  Stdin : {"log_path": "<abs>", "worktree_dir": "<abs>"}
  Stdout: {"handled": bool, "tool": "<name|null>", "failures": [
            {"id": "...", "summary": "...", "file": "...", "line": N,
             "callee_file": "...", "callee_line": N,
             "rule_doc": "...", "rerun_cmd": "..."}]}

Parses `fastest-ee`-specific failure artifacts:
  1. `dup-ratchet` regression logs
  2. Gate run directories (`summary.json` / `gate_summary.json` / `[FAIL]` gate logs)
  3. Headless DOM / WebGL probe logs (text and JSON)
"""

from __future__ import annotations

import json
import re
import sys
from pathlib import Path
from typing import Any

DUP_RATCHET_MARKER_RE = re.compile(r"\bdup-ratchet\b", re.IGNORECASE)
DUP_PAIR_RE = re.compile(
    r"(?:duplicate|clone|pair|block)[^:\n]*:\s*([A-Za-z0-9_./-]+\.[A-Za-z0-9]+):(\d+)"
    r"(?:\s*(?:<->|and|vs\.?|->)\s*([A-Za-z0-9_./-]+\.[A-Za-z0-9]+):(\d+))?",
    re.IGNORECASE,
)
DUP_SUMMARY_RE = re.compile(
    r"dup-ratchet:\s*FAIL[^\n]*", re.IGNORECASE
)

GATE_FAIL_LINE_RE = re.compile(
    r"^\[FAIL\]\s+([A-Za-z0-9_.-]+)(?:\s+\(([^:)\s]+):(\d+)\))?\s*[:\-]\s*(.+)$"
)

PROBE_MARKER_RE = re.compile(
    r"(?:\[(?:WEBGL_ERROR|DOM_PROBE_FAIL|PROBE_FAIL)\]|pageerror:|webgl\s+probe|dom\s+probe)",
    re.IGNORECASE,
)
PROBE_LINE_RE = re.compile(
    r"(?:\[(WEBGL_ERROR|DOM_PROBE_FAIL|PROBE_FAIL)\]|(pageerror|console\.error)):\s*(.+?)"
    r"(?:\s+\(([^():\s]+\.[A-Za-z0-9]+):(\d+)(?::\d+)?\))?$",
    re.IGNORECASE,
)
FILE_LINE_RE = re.compile(r"([A-Za-z0-9_./-]+\.(?:py|js|mjs|ts|tsx)):(\d+)")


def normalize_rel(path_str: str | None, worktree: Path) -> str | None:
    if not path_str:
        return None
    cleaned = path_str.strip()
    if not cleaned:
        return None
    p = Path(cleaned)
    if p.is_absolute():
        try:
            return p.resolve().relative_to(worktree).as_posix()
        except ValueError:
            return p.as_posix()
    return cleaned.lstrip("./")


def parse_dup_ratchet(text: str, worktree: Path) -> list[dict[str, Any]]:
    if not DUP_RATCHET_MARKER_RE.search(text):
        return []

    failures: list[dict[str, Any]] = []
    header_match = DUP_SUMMARY_RE.search(text)
    header_summary = header_match.group(0).strip() if header_match else "dup-ratchet regression"

    for idx, m in enumerate(DUP_PAIR_RE.finditer(text), start=1):
        f1 = normalize_rel(m.group(1), worktree)
        l1 = int(m.group(2))
        f2 = normalize_rel(m.group(3), worktree) if m.group(3) else None
        l2 = int(m.group(4)) if m.group(4) else None
        failures.append(
            {
                "id": f"dup-ratchet-{idx}",
                "summary": f"{header_summary} ({f1}:{l1})",
                "file": f1,
                "line": l1,
                "callee_file": f2,
                "callee_line": l2,
                "rule_doc": "docs/architecture/quality.md#dup-ratchet",
                "rerun_cmd": "make check-dup-ratchet",
            }
        )

    if not failures and header_match:
        failures.append(
            {
                "id": "dup-ratchet-1",
                "summary": header_summary,
                "file": None,
                "line": None,
                "callee_file": None,
                "callee_line": None,
                "rule_doc": "docs/architecture/quality.md#dup-ratchet",
                "rerun_cmd": "make check-dup-ratchet",
            }
        )

    return failures


def parse_dom_webgl_probe(text: str, worktree: Path) -> list[dict[str, Any]]:
    stripped = text.strip()
    # JSON probe report format.
    if stripped.startswith("{"):
        try:
            obj = json.loads(stripped)
        except json.JSONDecodeError:
            obj = None
        if isinstance(obj, dict) and obj.get("probe") in ("dom", "webgl", "dom-webgl"):
            raw_errors = obj.get("errors") or obj.get("failures") or []
            probe_file = normalize_rel(obj.get("script") or obj.get("file"), worktree)
            rerun = obj.get("rerun_cmd") or f"node {probe_file}" if probe_file else None
            failures: list[dict[str, Any]] = []
            for idx, item in enumerate(raw_errors, start=1):
                if isinstance(item, dict):
                    f = normalize_rel(item.get("file") or probe_file, worktree)
                    line = item.get("line")
                    callee_f = normalize_rel(item.get("callee_file"), worktree)
                    callee_l = item.get("callee_line")
                    msg = str(item.get("message") or item.get("summary") or "probe failure")
                else:
                    f, line, callee_f, callee_l, msg = probe_file, None, None, None, str(item)
                failures.append(
                    {
                        "id": f"probe-{idx}",
                        "summary": msg,
                        "file": f,
                        "line": int(line) if isinstance(line, int) else None,
                        "callee_file": callee_f,
                        "callee_line": int(callee_l) if isinstance(callee_l, int) else None,
                        "rule_doc": "docs/dev/webgl-dom-probes.md",
                        "rerun_cmd": rerun,
                    }
                )
            return failures

    if not PROBE_MARKER_RE.search(text):
        return []

    failures = []
    for line in text.splitlines():
        m = PROBE_LINE_RE.search(line)
        if not m:
            continue
        tag = m.group(1) or m.group(2) or "PROBE"
        msg = m.group(3).strip()
        f = normalize_rel(m.group(4), worktree) if m.group(4) else None
        lineno = int(m.group(5)) if m.group(5) else None
        if f is None:
            fl = FILE_LINE_RE.search(msg)
            if fl:
                f = normalize_rel(fl.group(1), worktree)
                lineno = int(fl.group(2))
        idx = len(failures) + 1
        failures.append(
            {
                "id": f"probe-{idx}",
                "summary": f"{tag}: {msg}",
                "file": f,
                "line": lineno,
                "callee_file": None,
                "callee_line": None,
                "rule_doc": "docs/dev/webgl-dom-probes.md",
                "rerun_cmd": f"node {f}" if f and f.endswith((".js", ".mjs")) else None,
            }
        )
    return failures


def parse_gate_text(text: str, worktree: Path) -> list[dict[str, Any]]:
    failures: list[dict[str, Any]] = []
    for line in text.splitlines():
        m = GATE_FAIL_LINE_RE.match(line.strip())
        if not m:
            continue
        gate_name = m.group(1)
        f = normalize_rel(m.group(2), worktree) if m.group(2) else None
        lineno = int(m.group(3)) if m.group(3) else None
        msg = m.group(4).strip()
        idx = len(failures) + 1
        failures.append(
            {
                "id": f"gate-{gate_name}-{idx}",
                "summary": f"{gate_name}: {msg}",
                "file": f,
                "line": lineno,
                "callee_file": None,
                "callee_line": None,
                "rule_doc": f"docs/architecture/gates.md#{gate_name}",
                "rerun_cmd": f"make gate-{gate_name}",
            }
        )
    return failures


def parse_gate_dir(gate_dir: Path, worktree: Path) -> dict[str, Any]:
    failures: list[dict[str, Any]] = []
    tools_seen: list[str] = []

    # 1. Structured gate summary JSON if present.
    for summary_name in ("gate_summary.json", "summary.json"):
        summary_file = gate_dir / summary_name
        if summary_file.is_file():
            try:
                data = json.loads(summary_file.read_text(encoding="utf-8", errors="replace"))
            except (OSError, json.JSONDecodeError):
                continue
            gates = data.get("gates") if isinstance(data, dict) else None
            if isinstance(gates, list):
                tools_seen.append("gate-run")
                for g in gates:
                    if not isinstance(g, dict):
                        continue
                    status = str(g.get("status", "")).lower()
                    if status not in ("fail", "failed", "error"):
                        continue
                    name = str(g.get("name", "gate"))
                    failures.append(
                        {
                            "id": f"gate-{name}-{len(failures) + 1}",
                            "summary": f"{name}: {g.get('summary') or status}",
                            "file": normalize_rel(g.get("file"), worktree),
                            "line": g.get("line") if isinstance(g.get("line"), int) else None,
                            "callee_file": normalize_rel(g.get("callee_file"), worktree),
                            "callee_line": (
                                g.get("callee_line")
                                if isinstance(g.get("callee_line"), int)
                                else None
                            ),
                            "rule_doc": g.get("rule_doc") or f"docs/architecture/gates.md#{name}",
                            "rerun_cmd": g.get("rerun_cmd") or f"make gate-{name}",
                        }
                    )

    # 2. Scan individual log files inside the gate run directory.
    for child in sorted(gate_dir.iterdir()):
        if not child.is_file() or child.name in ("gate_summary.json", "summary.json"):
            continue
        if child.suffix not in (".log", ".txt", ".json"):
            continue
        try:
            content = child.read_text(encoding="utf-8", errors="replace")
        except OSError:
            continue
        dup = parse_dup_ratchet(content, worktree)
        if dup:
            tools_seen.append("dup-ratchet")
            failures.extend(dup)
            continue
        probe = parse_dom_webgl_probe(content, worktree)
        if probe:
            tools_seen.append("dom-webgl-probe")
            failures.extend(probe)
            continue
        gate = parse_gate_text(content, worktree)
        if gate:
            tools_seen.append("gate-run")
            failures.extend(gate)

    if not failures and not tools_seen:
        return {"handled": False, "tool": None, "failures": []}

    tool_name = tools_seen[0] if len(set(tools_seen)) == 1 else "gate-run"
    return {"handled": True, "tool": tool_name, "failures": failures}


def parse_log(payload: dict[str, Any]) -> dict[str, Any]:
    log_raw = payload.get("log_path")
    worktree_raw = payload.get("worktree_dir")
    if not isinstance(log_raw, str) or not log_raw.strip():
        raise ValueError("log_path must be a non-empty string")
    if not isinstance(worktree_raw, str) or not worktree_raw.strip():
        raise ValueError("worktree_dir must be a non-empty string")

    worktree = Path(worktree_raw).resolve()
    log_path = Path(log_raw)
    if not log_path.is_absolute():
        log_path = worktree / log_path

    if not log_path.exists():
        return {"handled": False, "tool": None, "failures": []}

    if log_path.is_dir():
        return parse_gate_dir(log_path, worktree)

    text = log_path.read_text(encoding="utf-8", errors="replace")

    dup = parse_dup_ratchet(text, worktree)
    if dup:
        return {"handled": True, "tool": "dup-ratchet", "failures": dup}

    probe = parse_dom_webgl_probe(text, worktree)
    if probe:
        return {"handled": True, "tool": "dom-webgl-probe", "failures": probe}

    gate = parse_gate_text(text, worktree)
    if gate:
        return {"handled": True, "tool": "gate-run", "failures": gate}

    return {"handled": False, "tool": None, "failures": []}


def main() -> int:
    try:
        payload = json.load(sys.stdin)
        if not isinstance(payload, dict):
            raise ValueError("stdin payload must be a JSON object")
        result = parse_log(payload)
    except Exception as exc:
        print(f"intel_logs_plugin: {exc}", file=sys.stderr)
        return 2

    sys.stdout.write(json.dumps(result, separators=(",", ":")) + "\n")
    sys.stdout.flush()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
