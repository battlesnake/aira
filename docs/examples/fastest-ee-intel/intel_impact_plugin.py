#!/usr/bin/env python3
"""Reference `fastest-ee` JSON-stdio `impact` adapter for `aira-intel`.

Protocol v1 §5.2 contract:
  Stdin : {"worktree_dir": "<abs>", "paths": ["..."], "base_sha": "<sha?>"}
  Stdout: {"suites": [...], "test_paths": [...], "review_tier": "...",
           "docs_only": bool, "boundaries": [...], "ratchets": [...], "warnings": [...]}

Wraps `fastest-ee`'s `affected.py`, `impacted_tests.py`, and `review_tier.py`
when present, and degrades gracefully with explicit `warnings[]` when any
script is absent or fails.
"""

from __future__ import annotations

import json
import os
import re
import subprocess
import sys
from pathlib import Path
from typing import Any

SCRIPT_TIMEOUT_SECS = 8.0

UNIT_BOUNDARY_RE = re.compile(
    r"^fastest_ee/(services|steps|gateways|dialers|contracts|libs)/([^/]+)/"
)


def find_repo_script(worktree: Path, filename: str, env_override: str) -> Path | None:
    override = os.environ.get(env_override)
    if override:
        p = Path(override)
        if p.is_file():
            return p
    for rel in (Path("scripts") / filename, Path("tools") / filename, Path(filename)):
        candidate = worktree / rel
        if candidate.is_file():
            return candidate
    return None


def run_repo_script(
    script: Path, worktree: Path, paths: list[str], base_sha: str | None
) -> tuple[bool, str, str]:
    cmd = [sys.executable, str(script)]
    if base_sha:
        cmd.extend(["--base-sha", base_sha])
    cmd.extend(paths)
    try:
        proc = subprocess.run(
            cmd,
            cwd=str(worktree),
            input=json.dumps({"paths": paths, "base_sha": base_sha}),
            capture_output=True,
            text=True,
            timeout=SCRIPT_TIMEOUT_SECS,
            check=False,
        )
    except (OSError, subprocess.TimeoutExpired) as exc:
        return False, "", str(exc)

    if proc.returncode != 0:
        err = proc.stderr.strip() or f"exit status {proc.returncode}"
        return False, proc.stdout, err
    return True, proc.stdout, proc.stderr


def parse_json_or_lines(text: str) -> dict[str, Any] | list[str]:
    stripped = text.strip()
    if not stripped:
        return []
    try:
        parsed = json.loads(stripped)
        if isinstance(parsed, dict):
            return parsed
        if isinstance(parsed, list):
            return [str(x) for x in parsed if str(x).strip()]
    except json.JSONDecodeError:
        pass
    return [line.strip() for line in stripped.splitlines() if line.strip()]


def is_doc_path(path: str) -> bool:
    norm = path.replace("\\", "/").lstrip("./")
    return norm.startswith("docs/") or norm.endswith((".md", ".rst", ".txt"))


def fallback_boundaries(paths: list[str]) -> list[str]:
    found: set[str] = set()
    for p in paths:
        norm = p.replace("\\", "/").lstrip("./")
        m = UNIT_BOUNDARY_RE.match(norm)
        if m:
            found.add(f"{m.group(1)}/{m.group(2)}")
        elif norm.startswith("fastest_ee/contracts/"):
            found.add("contracts")
        elif norm in (".importlinter", "affected.toml"):
            found.add(norm)
    return sorted(found)


def fallback_ratchets(paths: list[str], docs_only: bool) -> list[str]:
    if docs_only or not paths:
        return []
    ratchets: set[str] = set()
    for p in paths:
        norm = p.replace("\\", "/").lstrip("./")
        if norm.endswith((".py", ".js", ".mjs", ".ts")):
            ratchets.add("dup-ratchet")
        if norm == ".importlinter" or norm.startswith("fastest_ee/"):
            ratchets.add("import-linter")
    return sorted(ratchets)


def compute_impact(payload: dict[str, Any]) -> dict[str, Any]:
    worktree_raw = payload.get("worktree_dir")
    if not isinstance(worktree_raw, str) or not worktree_raw.strip():
        raise ValueError("worktree_dir must be a non-empty string")
    worktree = Path(worktree_raw).resolve()

    raw_paths = payload.get("paths") or []
    if not isinstance(raw_paths, list):
        raise ValueError("paths must be a list of strings")
    paths = [str(p) for p in raw_paths if str(p).strip()]
    base_sha = payload.get("base_sha")
    if base_sha is not None and not isinstance(base_sha, str):
        raise ValueError("base_sha must be a string or null")

    suites: list[str] = []
    test_paths: list[str] = []
    review_tier: str | None = None
    docs_only = bool(paths) and all(is_doc_path(p) for p in paths)
    boundaries: list[str] = []
    ratchets: list[str] = []
    warnings: list[str] = []

    # 1. affected.py
    affected_script = find_repo_script(worktree, "affected.py", "FASTEST_EE_AFFECTED_SCRIPT")
    if affected_script is None:
        warnings.append("affected.py not found; using path-based boundary/ratchet heuristics")
    else:
        ok, stdout, stderr = run_repo_script(affected_script, worktree, paths, base_sha)
        if not ok:
            warnings.append(f"affected.py failed: {stderr}")
        else:
            parsed = parse_json_or_lines(stdout)
            if isinstance(parsed, dict):
                suites.extend(str(s) for s in parsed.get("suites", []))
                boundaries.extend(str(b) for b in parsed.get("boundaries", []))
                ratchets.extend(str(r) for r in parsed.get("ratchets", []))
                if "docs_only" in parsed:
                    docs_only = bool(parsed["docs_only"])
                warnings.extend(str(w) for w in parsed.get("warnings", []))
            else:
                suites.extend(parsed)

    # 2. impacted_tests.py
    tests_script = find_repo_script(
        worktree, "impacted_tests.py", "FASTEST_EE_IMPACTED_TESTS_SCRIPT"
    )
    if tests_script is None:
        warnings.append("impacted_tests.py not found; test_paths left empty")
    else:
        ok, stdout, stderr = run_repo_script(tests_script, worktree, paths, base_sha)
        if not ok:
            warnings.append(f"impacted_tests.py failed: {stderr}")
        else:
            parsed = parse_json_or_lines(stdout)
            if isinstance(parsed, dict):
                test_paths.extend(str(t) for t in parsed.get("test_paths", []))
            else:
                test_paths.extend(parsed)

    # 3. review_tier.py
    tier_script = find_repo_script(worktree, "review_tier.py", "FASTEST_EE_REVIEW_TIER_SCRIPT")
    if tier_script is None:
        warnings.append("review_tier.py not found; using heuristic review_tier")
        if docs_only:
            review_tier = "docs"
        elif any("contracts/" in p or p == ".importlinter" for p in paths):
            review_tier = "high"
        elif paths:
            review_tier = "standard"
    else:
        ok, stdout, stderr = run_repo_script(tier_script, worktree, paths, base_sha)
        if not ok:
            warnings.append(f"review_tier.py failed: {stderr}")
        else:
            parsed = parse_json_or_lines(stdout)
            if isinstance(parsed, dict):
                raw_tier = parsed.get("review_tier") or parsed.get("tier")
                if raw_tier:
                    review_tier = str(raw_tier)
            elif parsed:
                review_tier = parsed[0]

    if not boundaries:
        boundaries = fallback_boundaries(paths)
    if not ratchets:
        ratchets = fallback_ratchets(paths, docs_only)

    return {
        "suites": sorted(set(suites)),
        "test_paths": sorted(set(test_paths)),
        "review_tier": review_tier,
        "docs_only": docs_only,
        "boundaries": sorted(set(boundaries)),
        "ratchets": sorted(set(ratchets)),
        "warnings": warnings,
    }


def main() -> int:
    try:
        payload = json.load(sys.stdin)
        if not isinstance(payload, dict):
            raise ValueError("stdin payload must be a JSON object")
        result = compute_impact(payload)
    except Exception as exc:
        print(f"intel_impact_plugin: {exc}", file=sys.stderr)
        return 2

    sys.stdout.write(json.dumps(result, separators=(",", ":")) + "\n")
    sys.stdout.flush()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
