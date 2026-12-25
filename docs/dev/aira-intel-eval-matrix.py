#!/usr/bin/env python3
"""AIRA Intel Empirical Evaluation Matrix Harness (stdlib-only Python 3.12).

Runs reproducible, read-only PR-replay evaluations across 4 repos (aira, fastest-ee,
stoner, flavour-kernel) for:
  - Arm 0 (`arm0`): v0.55 deterministic baseline (0 MiB VRAM)
  - Grep  (`grep`): stateless leak-free `git grep` + `git ls-tree` reference arm at `parent_sha` (0 MiB VRAM)
  - Arm 1 (`arm1`): deterministic identifier/path FTS5 + BM25/OR (0 MiB VRAM)
  - Arm 2 (`arm2`): deterministic + RTX 5080 embeddings only (~1.0-1.5 GiB VRAM)
  - Arm 3 (`arm3`): deterministic + RTX 5080 embeddings + local grounded LLM scout

Never mutates target repositories or `.aira/config`; passes optional GPU endpoint
overrides solely via `AIRA_INTEL_*` environment variables. Distinguishes warm daemon
Unix-socket `fast_pool` RPC latency from `--direct` cold-fork CLI subprocess wall time
in the GPU stutter probe so cold process forks never cause spurious stutter failures.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import copy
import datetime as dt
import json
import math
import os
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from typing import Any

DEFAULT_REPOS: dict[str, str] = {
    "aira": "/home/mark/claude/aira",
    "fastest-ee": "/home/mark/claude/fastest-ee",
    "stoner": "/home/mark/claude/stoner",
    "flavour": "/home/mark/claude/flavour-kernel",
}

ALL_ARMS: tuple[str, ...] = ("arm0", "grep", "arm1", "arm2", "arm3")
RESERVED_JSON_FILES = {"manifest.json", "stutter_probe.json", "comparison.json"}

# Plan §5.2 Promotion Gate thresholds
ARM1_MIN_LIFT_X = 3.0
ARM1_MAX_P95_MS = 250
ARM2_MIN_REL_LIFT = 0.10
ARM2_MAX_P95_MS = 300
ARM3_MIN_POST_REPAIR = 0.85
ARM3_MAX_P95_MS = 5000
MAX_PEAK_VRAM_MIB = 10240
MAX_FAST_INSPECT_DAEMON_P95_MS = 100
MAX_DIRECT_COLD_FORK_P95_MS = 750

STOP_WORDS: frozenset[str] = frozenset(
    {
        "the",
        "and",
        "for",
        "with",
        "from",
        "that",
        "this",
        "into",
        "when",
        "where",
        "what",
        "which",
        "while",
        "will",
        "have",
        "has",
        "had",
        "not",
        "are",
        "was",
        "were",
        "been",
        "being",
        "can",
        "could",
        "should",
        "would",
        "may",
        "might",
        "must",
        "shall",
        "use",
        "used",
        "using",
        "add",
        "added",
        "adds",
        "fix",
        "fixed",
        "fixes",
        "feat",
        "chore",
        "docs",
        "test",
        "tests",
        "refactor",
        "update",
        "updated",
        "make",
        "only",
        "also",
        "over",
        "under",
        "after",
        "before",
        "between",
        "merge",
        "pull",
        "request",
        "branch",
    }
)

GITHUB_MERGE_PR_SUBJECT_RE = re.compile(
    r"^Merge pull request #\d+\s+from\s+[^\s/]+/(.+)$",
    re.IGNORECASE,
)
GIT_MERGE_BRANCH_SUBJECT_RE = re.compile(
    r"^Merge (?:remote-tracking )?branch\s+['\"]?(?:origin/)?([^'\"]+)['\"]?(?:\s+into\s+\S+)?$",
    re.IGNORECASE,
)

LEDGER_ID_RE = re.compile(r"\b([A-Z]{2,}-\d+)\b")


def expand(path: str) -> pathlib.Path:
    return pathlib.Path(os.path.expanduser(path)).resolve()


def run_cmd(
    cmd: list[str],
    *,
    env: dict[str, str] | None = None,
    timeout: int = 300,
) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        cmd,
        env=env,
        capture_output=True,
        text=True,
        timeout=timeout,
        check=False,
    )


def git_info(repo: pathlib.Path) -> dict[str, str]:
    branch = run_cmd(["git", "-C", str(repo), "rev-parse", "--abbrev-ref", "HEAD"], timeout=15)
    sha = run_cmd(["git", "-C", str(repo), "rev-parse", "--short=10", "HEAD"], timeout=15)
    return {
        "branch": branch.stdout.strip() if branch.returncode == 0 else "unknown",
        "head_sha": sha.stdout.strip() if sha.returncode == 0 else "unknown",
    }


def query_nvidia_smi() -> dict[str, Any] | None:
    if not shutil.which("nvidia-smi"):
        return None
    proc = run_cmd(
        [
            "nvidia-smi",
            "--query-gpu=name,memory.total,memory.used,memory.free,utilization.gpu,driver_version,compute_cap",
            "--format=csv,noheader,nounits",
        ],
        timeout=10,
    )
    if proc.returncode != 0 or not proc.stdout.strip():
        return None
    parts = [p.strip() for p in proc.stdout.strip().splitlines()[0].split(",")]
    if len(parts) < 7:
        return None
    return {
        "name": parts[0],
        "memory_total_mib": int(parts[1]),
        "memory_used_mib": int(parts[2]),
        "memory_free_mib": int(parts[3]),
        "utilization_gpu_pct": int(parts[4]),
        "driver_version": parts[5],
        "compute_cap": parts[6],
    }


def percentile(values: list[float], pct: float) -> float:
    if not values:
        return 0.0
    ordered = sorted(values)
    rank = max(0, min(len(ordered) - 1, int((pct * len(ordered)) + 0.999999) - 1))
    return ordered[rank]


def parse_repo_args(items: list[str] | None) -> dict[str, pathlib.Path]:
    if not items:
        return {k: expand(v) for k, v in DEFAULT_REPOS.items()}
    out: dict[str, pathlib.Path] = {}
    for item in items:
        if "=" in item:
            name, path = item.split("=", 1)
            out[name.strip()] = expand(path.strip())
        else:
            p = expand(item.strip())
            out[p.name] = p
    return out


def build_subprocess_env(args: argparse.Namespace) -> tuple[dict[str, str], dict[str, str]]:
    env = os.environ.copy()
    overrides: dict[str, str] = {}
    mapping = {
        "AIRA_INTEL_EMBED_URL": getattr(args, "embed_url", None),
        "AIRA_INTEL_EMBED_MODEL": getattr(args, "embed_model", None),
        "AIRA_INTEL_LLM_URL": getattr(args, "llm_url", None),
        "AIRA_INTEL_LLM_MODEL": getattr(args, "llm_model", None),
    }
    for key, val in mapping.items():
        if val is not None:
            env[key] = val
            overrides[key] = val
    return env, overrides


# ---------------------------------------------------------------------------
# Stateless `git grep` Reference Arm (`--arm grep`)
# ---------------------------------------------------------------------------


def _is_probable_test_path(path: str) -> bool:
    lower = path.lower()
    return (
        "/test" in lower
        or lower.startswith("test")
        or lower.endswith("_test.go")
        or lower.endswith("_test.rs")
        or lower.endswith("_test.py")
        or lower.endswith(".test.ts")
        or lower.endswith(".test.js")
        or "test_" in lower
    )


def _normalize_commit_subject_and_body(title: str, body: str) -> tuple[str, str]:
    """Skip GitHub `Merge pull request #N from owner/branch` boilerplate subjects,
    promoting the actual PR title on the first non-empty body line to `title`."""
    stripped_title = title.strip()
    pr_match = GITHUB_MERGE_PR_SUBJECT_RE.match(stripped_title)
    br_match = None if pr_match else GIT_MERGE_BRANCH_SUBJECT_RE.match(stripped_title)
    if not pr_match and not br_match:
        return stripped_title, body

    branch_slug = (pr_match.group(1) if pr_match else br_match.group(1)).strip()
    slug_words = re.sub(r"[/._-]+", " ", branch_slug).strip()

    non_empty_lines = [ln.strip() for ln in body.splitlines() if ln.strip()]
    if non_empty_lines:
        real_pr_title = non_empty_lines[0]
        rest_body = "\n".join(non_empty_lines[1:])
        if slug_words:
            rest_body = f"{rest_body}\n{slug_words}".strip()
        return real_pr_title, rest_body

    return slug_words or branch_slug, ""


def _extract_grep_terms(title: str, body: str, max_terms: int = 6) -> list[str]:
    effective_title, effective_body = _normalize_commit_subject_and_body(title, body)
    seen: set[str] = set()
    ranked: list[tuple[bool, bool, int, int, str]] = []
    idx = 0
    for in_title, segment in ((True, effective_title), (False, effective_body)):
        for raw in re.split(r"[^A-Za-z0-9_-]+", segment):
            tok = raw.strip("-_")
            if len(tok) < 3 or tok.isdigit():
                continue
            low = tok.lower()
            if low in STOP_WORDS or low in seen:
                continue
            seen.add(low)
            has_camel = any(c.isupper() for c in tok[1:]) and any(c.islower() for c in tok)
            has_id_hyphen = "-" in tok and (
                any(c.isdigit() for c in tok) or any(c.isupper() for c in tok)
            )
            is_compound = ("_" in tok) or has_camel or has_id_hyphen
            ranked.append((in_title, is_compound, len(tok), -idx, tok))
            idx += 1
    ranked.sort(reverse=True)
    return [t[4] for t in ranked[:max_terms]]


def _collect_git_pr_cases(repo: pathlib.Path, limit: int) -> list[dict[str, Any]]:
    git_env = {**os.environ, "GIT_OPTIONAL_LOCKS": "0", "GIT_TERMINAL_PROMPT": "0"}
    proc = run_cmd(
        [
            "git",
            "-C",
            str(repo),
            "log",
            "HEAD",
            "--first-parent",
            "-m",
            "-n",
            str(limit),
            "--pretty=format:===COMMIT===%n%H%n%P%n%s%n%b===FILES===",
            "--name-only",
        ],
        env=git_env,
        timeout=60,
    )
    if proc.returncode != 0:
        raise RuntimeError(f"git log failed in {repo}: {proc.stderr.strip()}")

    cases: list[dict[str, Any]] = []
    for chunk in proc.stdout.split("===COMMIT===")[1:]:
        if "===FILES===" not in chunk:
            continue
        header, files_part = chunk.split("===FILES===", 1)
        lines = header.lstrip("\n").splitlines()
        if len(lines) < 3:
            continue
        sha = lines[0].strip()
        parents = lines[1].strip()
        subject = lines[2].strip()
        body = "\n".join(lines[3:]).strip()
        if not sha or not subject:
            continue
        parent_sha = parents.split()[0] if parents.split() else sha

        gt_files: list[str] = []
        gt_tests: list[str] = []
        seen_files: set[str] = set()
        for raw_f in files_part.splitlines():
            f = raw_f.strip().lstrip("./")
            if not f or f in seen_files:
                continue
            seen_files.add(f)
            gt_files.append(f)
            if _is_probable_test_path(f):
                gt_tests.append(f)
        if not gt_files:
            continue

        ledger_ids = sorted(set(LEDGER_ID_RE.findall(f"{subject}\n{body}")))
        cases.append(
            {
                "pr_id": sha[:12],
                "sha": sha,
                "parent_sha": parent_sha,
                "title": subject,
                "body": body,
                "ground_truth_files": gt_files,
                "ground_truth_tests": gt_tests,
                "ground_truth_ledger_ids": ledger_ids,
            }
        )
    return cases


def _recall_at_k(ranked: list[str], gt: list[str]) -> dict[str, float] | None:
    truth = {p.strip().lstrip("./") for p in gt if p.strip()}
    if not truth:
        return None

    def r_for(k: int) -> float:
        top = set(ranked[:k])
        return sum(1 for item in truth if item in top) / len(truth)

    return {
        "recall_at_5": r_for(5),
        "recall_at_10": r_for(10),
        "recall_at_20": r_for(20),
    }


def run_grep_eval_for_repo(repo: pathlib.Path, limit: int) -> dict[str, Any]:
    """Stateless leak-free `git grep` + `git ls-tree` evaluation strictly at `parent_sha`."""
    t_repo = time.monotonic()
    git_env = {**os.environ, "GIT_OPTIONAL_LOCKS": "0", "GIT_TERMINAL_PROMPT": "0"}
    pr_cases = _collect_git_pr_cases(repo, limit)
    case_results: list[dict[str, Any]] = []

    for case in pr_cases:
        t0 = time.monotonic()
        parent_sha = case["parent_sha"]
        terms = _extract_grep_terms(case["title"], case["body"], max_terms=5)

        file_idf_score: dict[str, float] = {}
        file_distinct_terms: dict[str, int] = {}
        file_line_matches: dict[str, int] = {}
        path_bonus: dict[str, float] = {}
        term_file_hits: dict[str, set[str]] = {}

        # 1. File-path token matching against tracked tree at `parent_sha` (IDF-weighted per term)
        ls_proc = run_cmd(
            ["git", "-C", str(repo), "ls-tree", "-r", "--name-only", parent_sha],
            env=git_env,
            timeout=30,
        )
        tracked_at_parent: list[str] = (
            [ln.strip() for ln in ls_proc.stdout.splitlines() if ln.strip()]
            if ls_proc.returncode == 0
            else []
        )
        if terms and tracked_at_parent:
            lowered_paths = [(p, p.lower()) for p in tracked_at_parent]
            for term in terms:
                lt = term.lower()
                matched_paths = [p for p, pl in lowered_paths if lt in pl]
                if matched_paths:
                    p_idf = 1.0 / math.log2(2.0 + len(matched_paths))
                    for p in matched_paths:
                        path_bonus[p] = path_bonus.get(p, 0.0) + (0.6 * p_idf)

        # 2. Per-term `git grep --threads=4 -I -i -c -F -e <term>` against `parent_sha` (`<= 5` calls)
        #    so distinct-term IDF coordination outranks single-term high-frequency noise.
        prefix = f"{parent_sha}:"
        for term in terms:
            try:
                gproc = run_cmd(
                    [
                        "git",
                        "-C",
                        str(repo),
                        "grep",
                        "--threads=4",
                        "-I",
                        "-i",
                        "-c",
                        "-F",
                        "-e",
                        term,
                        parent_sha,
                    ],
                    env=git_env,
                    timeout=60,
                )
            except subprocess.TimeoutExpired:
                continue
            if gproc.returncode not in (0, 1):
                continue
            per_term_counts: dict[str, int] = {}
            for line in gproc.stdout.splitlines():
                rest = line[len(prefix) :] if line.startswith(prefix) else line
                sep = rest.rfind(":")
                if sep <= 0:
                    continue
                fpath = rest[:sep].strip()
                try:
                    cnt = int(rest[sep + 1 :].strip())
                except ValueError:
                    cnt = 1
                if fpath:
                    per_term_counts[fpath] = per_term_counts.get(fpath, 0) + max(cnt, 1)
            if not per_term_counts:
                continue
            term_idf = 1.0 / math.log2(2.0 + len(per_term_counts))
            term_file_hits[term.upper()] = set(per_term_counts.keys())
            for fpath, cnt in per_term_counts.items():
                file_idf_score[fpath] = file_idf_score.get(fpath, 0.0) + term_idf
                file_distinct_terms[fpath] = file_distinct_terms.get(fpath, 0) + 1
                file_line_matches[fpath] = file_line_matches.get(fpath, 0) + cnt

        candidate_paths = set(file_idf_score.keys()) | set(path_bonus.keys())
        scored = sorted(
            candidate_paths,
            key=lambda p: (
                -(file_idf_score.get(p, 0.0) + path_bonus.get(p, 0.0)),
                -file_distinct_terms.get(p, 0),
                -math.log1p(file_line_matches.get(p, 0)),
                len(p),
                p,
            ),
        )
        ranked_files = scored[:20]
        ranked_tests = [p for p in scored if _is_probable_test_path(p)][:20]
        for p in ranked_files:
            if p not in ranked_tests and len(ranked_tests) < 20:
                ranked_tests.append(p)

        # Ledger recall: ledger ID exists in tracked files at `parent_sha` and was retrieved
        tracked_set = set(tracked_at_parent)
        ranked_set = set(ranked_files)
        found_ledgers: set[str] = set()
        for lid in LEDGER_ID_RE.findall(f"{case['title']}\n{case['body']}"):
            if any(p.endswith(f"/{lid}.md") or p == f"{lid}.md" for p in tracked_set):
                found_ledgers.add(lid)
            elif term_file_hits.get(lid.upper(), set()) & ranked_set:
                found_ledgers.add(lid)
        for p in ranked_files:
            for lid in LEDGER_ID_RE.findall(p):
                found_ledgers.add(lid)

        latency_ms = int((time.monotonic() - t0) * 1000)
        file_recall = _recall_at_k(ranked_files, case["ground_truth_files"]) or {
            "recall_at_5": 0.0,
            "recall_at_10": 0.0,
            "recall_at_20": 0.0,
        }
        test_recall = _recall_at_k(ranked_tests, case["ground_truth_tests"])
        gt_ledgers = [x for x in case["ground_truth_ledger_ids"] if x]
        ledger_recall = (
            (sum(1 for x in gt_ledgers if x in found_ledgers) / len(gt_ledgers))
            if gt_ledgers
            else None
        )
        est_tokens = sum(max(1, len(p) // 4) for p in ranked_files[:10])

        case_results.append(
            {
                "pr_id": case["pr_id"],
                "parent_sha": parent_sha,
                "status": "partial_facts_only",
                "retrieved_files": ranked_files,
                "file_recall": file_recall,
                "test_recall": test_recall,
                "ledger_recall": ledger_recall,
                "first_pass_verified": False,
                "post_repair_verified": False,
                "retries_used": 0,
                "latency_ms": latency_ms,
                "output_tokens": est_tokens,
            }
        )

    n = len(case_results)
    test_gt_cases = [c["test_recall"] for c in case_results if c["test_recall"] is not None]
    ledger_gt_cases = [c["ledger_recall"] for c in case_results if c["ledger_recall"] is not None]
    latencies = [float(c["latency_ms"]) for c in case_results]

    summary = {
        "total_cases": n,
        "test_cases_with_gt": len(test_gt_cases),
        "ledger_cases_with_gt": len(ledger_gt_cases),
        "file_recall": {
            k: (sum(c["file_recall"][k] for c in case_results) / n if n else 0.0)
            for k in ("recall_at_5", "recall_at_10", "recall_at_20")
        },
        "test_recall": {
            k: (sum(r[k] for r in test_gt_cases) / len(test_gt_cases) if test_gt_cases else 0.0)
            for k in ("recall_at_5", "recall_at_10", "recall_at_20")
        },
        "ledger_recall": (sum(ledger_gt_cases) / len(ledger_gt_cases)) if ledger_gt_cases else 0.0,
        "first_pass_rate": 0.0,
        "post_repair_pass_rate": 0.0,
        "p50_latency_ms": int(percentile(latencies, 0.50)),
        "p95_latency_ms": int(percentile(latencies, 0.95)),
        "mean_output_tokens": (sum(c["output_tokens"] for c in case_results) / n) if n else 0.0,
    }

    total_elapsed_ms = int((time.monotonic() - t_repo) * 1000)
    head_info = git_info(repo)
    return {
        "protocol_version": 1,
        "request_id": "eval-grep",
        "ok": True,
        "status": "ok",
        "index_state": {
            "base_sha": head_info["head_sha"],
            "overlay_files": 0,
            "complete": True,
            "status": "ready",
        },
        "data": {
            "summary": summary,
            "test_cases_with_gt": len(test_gt_cases),
            "ledger_cases_with_gt": len(ledger_gt_cases),
            "cases": case_results,
            "markdown": "",
        },
        "truncated": False,
        "elapsed_ms": total_elapsed_ms,
    }


# ---------------------------------------------------------------------------
# GPU Zero-Stutter Stress Probe (Daemon Socket RPC vs `--direct` Cold-Fork)
# ---------------------------------------------------------------------------


def _start_ephemeral_daemon(
    aira_intel: str,
    sock_path: pathlib.Path,
    env: dict[str, str],
) -> subprocess.Popen[str] | None:
    daemon_env = env.copy()
    daemon_env["AIRA_INTEL_METRICS_DISABLE"] = "1"
    try:
        proc = subprocess.Popen(
            [aira_intel, "serve", "--socket", str(sock_path)],
            env=daemon_env,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
    except OSError:
        return None

    deadline = time.monotonic() + 5.0
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            return None
        if sock_path.exists():
            hproc = run_cmd([aira_intel, "health", "--socket", str(sock_path)], env=daemon_env, timeout=3)
            if hproc.returncode == 0:
                return proc
        time.sleep(0.05)

    proc.terminate()
    try:
        proc.wait(timeout=2)
    except subprocess.TimeoutExpired:
        proc.kill()
    return None


def run_stutter_probe(
    aira_intel: str,
    repo_path: pathlib.Path,
    env: dict[str, str],
    embed_scope: str,
) -> dict[str, Any]:
    """Run Plan §5.2 zero-stutter stress test: 2 concurrent scout + 1 embed + fast-path inspect.

    Spawns an ephemeral `aira-intel serve --socket <tmp>` daemon inheriting `env` so
    `fast_pool` socket RPC latency (`RpcResponse.elapsed_ms`, gated at `< 100ms`) is
    measured directly instead of conflating `--direct` cold process-fork + git CLI startup
    overhead with daemon latency. Falls back to `direct_cold_fork` mode only if a local
    Unix socket cannot be bound.
    """
    baseline = query_nvidia_smi()
    samples: list[dict[str, Any]] = []
    stop_evt = threading.Event()

    def sampler() -> None:
        while not stop_evt.is_set():
            snap = query_nvidia_smi()
            if snap:
                snap["ts"] = time.time()
                samples.append(snap)
            stop_evt.wait(1.0)

    sampler_thread = threading.Thread(target=sampler, daemon=True)
    sampler_thread.start()

    tmp_sock_dir = pathlib.Path(tempfile.mkdtemp(prefix="ai-stutter-"))
    sock_path = tmp_sock_dir / "intel.sock"
    daemon_proc = _start_ephemeral_daemon(aira_intel, sock_path, env)
    use_daemon = daemon_proc is not None
    probe_mode = "daemon_socket" if use_daemon else "direct_cold_fork"
    mode_args = ["--socket", str(sock_path)] if use_daemon else ["--direct"]

    inspect_rpc_latencies_ms: list[float] = []
    inspect_cli_wall_ms: list[float] = []
    scout_errors: list[str] = []
    embed_error: str | None = None
    inspect_errors: list[str] = []

    def do_scout(question: str) -> None:
        t0 = time.monotonic()
        proc = run_cmd(
            [aira_intel, "scout", question, "--repo", str(repo_path), *mode_args],
            env=env,
            timeout=120,
        )
        if proc.returncode not in (0, 3):
            scout_errors.append(f"rc={proc.returncode} elapsed={int((time.monotonic()-t0)*1000)}ms")

    def do_embed() -> None:
        nonlocal embed_error
        if embed_scope == "none":
            return
        proc = run_cmd(
            [aira_intel, "embed", "--repo", str(repo_path), "--scope", embed_scope, *mode_args],
            env=env,
            timeout=180,
        )
        if proc.returncode != 0:
            embed_error = f"rc={proc.returncode}: {proc.stderr.strip() or proc.stdout.strip()[:200]}"

    def do_inspect_probes() -> None:
        # One warm-up inspect to populate overlay cache on the daemon before timed probes.
        run_cmd(
            [aira_intel, "inspect", "CLAUDE.md", "--op", "outline", "--repo", str(repo_path), *mode_args],
            env=env,
            timeout=30,
        )
        for _ in range(10):
            t0 = time.monotonic()
            proc = run_cmd(
                [aira_intel, "inspect", "CLAUDE.md", "--op", "outline", "--repo", str(repo_path), *mode_args],
                env=env,
                timeout=30,
            )
            wall_ms = (time.monotonic() - t0) * 1000.0
            inspect_cli_wall_ms.append(wall_ms)
            if proc.returncode != 0:
                inspect_errors.append(f"rc={proc.returncode}")
                inspect_rpc_latencies_ms.append(wall_ms)
            else:
                try:
                    payload = json.loads(proc.stdout)
                    rpc_ms = float(payload.get("elapsed_ms", wall_ms))
                except (json.JSONDecodeError, TypeError, ValueError):
                    rpc_ms = wall_ms
                inspect_rpc_latencies_ms.append(rpc_ms)
            time.sleep(0.25)

    try:
        with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
            futs = [
                pool.submit(do_scout, "Where is aira-intel RPC dispatch and indexing implemented?"),
                pool.submit(do_scout, "How does SQLite FTS5 symbol search and overlay merging work?"),
                pool.submit(do_embed),
                pool.submit(do_inspect_probes),
            ]
            for fut in futs:
                fut.result()
    finally:
        stop_evt.set()
        sampler_thread.join(timeout=3.0)
        if daemon_proc is not None:
            daemon_proc.terminate()
            try:
                daemon_proc.wait(timeout=3)
            except subprocess.TimeoutExpired:
                daemon_proc.kill()
        shutil.rmtree(tmp_sock_dir, ignore_errors=True)

    peak_vram = max(
        (s["memory_used_mib"] for s in samples),
        default=(baseline["memory_used_mib"] if baseline else 0),
    )
    rpc_p50 = percentile(inspect_rpc_latencies_ms, 0.50)
    rpc_p95 = percentile(inspect_rpc_latencies_ms, 0.95)
    wall_p50 = percentile(inspect_cli_wall_ms, 0.50)
    wall_p95 = percentile(inspect_cli_wall_ms, 0.95)
    latency_budget_ms = (
        MAX_FAST_INSPECT_DAEMON_P95_MS if use_daemon else MAX_DIRECT_COLD_FORK_P95_MS
    )
    gated_p95 = rpc_p95 if use_daemon else wall_p95

    passed = (
        peak_vram <= MAX_PEAK_VRAM_MIB
        and gated_p95 < latency_budget_ms
        and not scout_errors
        and not inspect_errors
        and embed_error is None
    )
    return {
        "repo": str(repo_path),
        "probe_mode": probe_mode,
        "latency_budget_ms": latency_budget_ms,
        "baseline_vram_mib": baseline["memory_used_mib"] if baseline else None,
        "peak_vram_mib": peak_vram,
        "samples_count": len(samples),
        "inspect_p50_ms": round(rpc_p50, 1),
        "inspect_p95_ms": round(rpc_p95, 1),
        "inspect_daemon_rpc_p50_ms": round(rpc_p50, 1) if use_daemon else None,
        "inspect_daemon_rpc_p95_ms": round(rpc_p95, 1) if use_daemon else None,
        "inspect_cli_wall_p50_ms": round(wall_p50, 1),
        "inspect_cli_wall_p95_ms": round(wall_p95, 1),
        "scout_errors": scout_errors,
        "embed_error": embed_error,
        "inspect_errors": inspect_errors,
        "passed": passed,
    }


def cmd_run(args: argparse.Namespace) -> int:
    aira_intel = args.aira_intel or shutil.which("aira-intel") or str(expand("~/.local/bin/aira-intel"))
    out_dir = expand(args.out_dir or f"~/tmp/aira-eval-matrix/{args.arm}")
    repos = parse_repo_args(args.repos)
    embed_scope = args.embed_scope
    if embed_scope == "auto":
        embed_scope = "docs" if args.arm in ("arm2", "arm3") else "none"
    env, overrides = build_subprocess_env(args)

    if args.dry_run:
        bin_label = "git-grep" if args.arm == "grep" else aira_intel
        print(f"[dry-run] arm={args.arm} binary={bin_label} out_dir={out_dir} embed_scope={embed_scope}")
        if overrides:
            print(f"[dry-run] env_overrides={json.dumps(overrides)}")
        for name, repo_path in repos.items():
            if args.arm == "grep":
                print(f"  git -C {repo_path} grep -I -i -c -F ... <parent_sha> (limit={args.limit}) > {out_dir / (name + '.json')}")
            else:
                if embed_scope != "none":
                    print(f"  {aira_intel} embed --direct --repo {repo_path} --scope {embed_scope}")
                print(f"  {aira_intel} eval --repo {repo_path} --limit {args.limit} > {out_dir / (name + '.json')}")
        return 0

    out_dir.mkdir(parents=True, exist_ok=True)
    if args.arm == "grep":
        ver_proc = run_cmd(["git", "--version"], timeout=10)
        version = ver_proc.stdout.strip() if ver_proc.returncode == 0 else "git-grep"
    else:
        ver_proc = run_cmd([aira_intel, "--version"], env=env, timeout=15)
        version = ver_proc.stdout.strip() if ver_proc.returncode == 0 else "unknown"
    gpu_before = query_nvidia_smi()

    manifest: dict[str, Any] = {
        "arm": args.arm,
        "timestamp_utc": dt.datetime.now(dt.timezone.utc).isoformat(),
        "aira_intel_bin": "git" if args.arm == "grep" else aira_intel,
        "aira_intel_version": version,
        "limit": args.limit,
        "embed_scope": embed_scope,
        "env_overrides": overrides,
        "gpu_before": gpu_before,
        "repos": {},
    }

    any_failed = False
    for name, repo_path in repos.items():
        info: dict[str, Any] = {"path": str(repo_path), **git_info(repo_path)}
        dest = out_dir / f"{name}.json"

        if args.arm == "grep":
            t0 = time.monotonic()
            try:
                payload = run_grep_eval_for_repo(repo_path, args.limit)
                elapsed_ms = int((time.monotonic() - t0) * 1000)
                dest.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
                info["eval_rc"] = 0
                info["eval_wall_ms"] = elapsed_ms
                info["output_file"] = str(dest)
                info["eval_ok"] = True
                info["index_state"] = payload.get("index_state")
                info["summary"] = payload.get("data", {}).get("summary")
            except Exception as exc:  # noqa: BLE001
                elapsed_ms = int((time.monotonic() - t0) * 1000)
                info["eval_rc"] = 1
                info["eval_wall_ms"] = elapsed_ms
                info["output_file"] = str(dest)
                info["eval_ok"] = False
                info["eval_error"] = str(exc)[:300]
                any_failed = True
            manifest["repos"][name] = info
            print(
                f"[grep] {name:12s} rc={info['eval_rc']} wall={elapsed_ms}ms "
                f"ok={info.get('eval_ok')} -> {dest}",
                file=sys.stderr,
            )
            continue

        if embed_scope != "none":
            t0 = time.monotonic()
            eproc = run_cmd(
                [aira_intel, "embed", "--direct", "--repo", str(repo_path), "--scope", embed_scope],
                env=env,
                timeout=600,
            )
            info["embed_elapsed_ms"] = int((time.monotonic() - t0) * 1000)
            info["embed_rc"] = eproc.returncode
            try:
                epayload = json.loads(eproc.stdout)
                info["embed_ok"] = epayload.get("ok")
                info["embed_data"] = epayload.get("data")
            except json.JSONDecodeError:
                info["embed_ok"] = False
                info["embed_error"] = (eproc.stderr or eproc.stdout).strip()[:300]
                any_failed = True

        t0 = time.monotonic()
        proc = run_cmd(
            [aira_intel, "eval", "--repo", str(repo_path), "--limit", str(args.limit)],
            env=env,
            timeout=600,
        )
        elapsed_ms = int((time.monotonic() - t0) * 1000)
        dest.write_text(proc.stdout, encoding="utf-8")
        info["eval_rc"] = proc.returncode
        info["eval_wall_ms"] = elapsed_ms
        info["output_file"] = str(dest)
        try:
            payload = json.loads(proc.stdout)
            info["eval_ok"] = payload.get("ok")
            info["index_state"] = payload.get("index_state")
            info["summary"] = payload.get("data", {}).get("summary")
            if not payload.get("ok"):
                any_failed = True
        except json.JSONDecodeError:
            info["eval_ok"] = False
            info["eval_error"] = (proc.stderr or proc.stdout).strip()[:300]
            any_failed = True

        manifest["repos"][name] = info
        print(
            f"[{args.arm}] {name:12s} rc={proc.returncode} wall={elapsed_ms}ms "
            f"ok={info.get('eval_ok')} -> {dest}",
            file=sys.stderr,
        )

    if args.stutter_probe and args.arm != "grep":
        probe_repo = repos.get("aira") or next(iter(repos.values()))
        probe = run_stutter_probe(aira_intel, probe_repo, env, embed_scope)
        (out_dir / "stutter_probe.json").write_text(json.dumps(probe, indent=2) + "\n", encoding="utf-8")
        manifest["stutter_probe"] = probe

    manifest["gpu_after"] = query_nvidia_smi()
    (out_dir / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    return 1 if any_failed else 0


def load_arm_dir(arm_dir: pathlib.Path) -> dict[str, Any]:
    manifest_path = arm_dir / "manifest.json"
    manifest = json.loads(manifest_path.read_text(encoding="utf-8")) if manifest_path.is_file() else {}
    probe_path = arm_dir / "stutter_probe.json"
    probe = json.loads(probe_path.read_text(encoding="utf-8")) if probe_path.is_file() else manifest.get("stutter_probe")

    repos: dict[str, dict[str, Any]] = {}
    for p in sorted(arm_dir.glob("*.json")):
        if p.name in RESERVED_JSON_FILES:
            continue
        data = json.loads(p.read_text(encoding="utf-8"))
        payload = data.get("data", {})
        summary = payload.get("summary")
        if summary:
            repos[p.stem] = {
                "ok": data.get("ok", False),
                "elapsed_ms": data.get("elapsed_ms", 0),
                "index_state": data.get("index_state", {}),
                "summary": copy.deepcopy(summary),
                "cases": payload.get("cases", []),
            }
    return {"dir": str(arm_dir), "manifest": manifest, "stutter_probe": probe, "repos": repos}


def _has_gt_counts(summary: dict[str, Any]) -> bool:
    return "test_cases_with_gt" in summary and "ledger_cases_with_gt" in summary


def normalize_arms_gt(arms: dict[str, dict[str, Any]]) -> bool:
    """Normalize legacy Arm 0 (v0.55) test/ledger recall to true non-empty-GT."""
    ref_masks: dict[str, dict[str, set[str]]] = {}
    for arm_name in ("arm1", "grep", "arm2", "arm3", "arm0"):
        arm = arms.get(arm_name)
        if not arm:
            continue
        for repo, rec in arm["repos"].items():
            if repo in ref_masks:
                continue
            summary = rec["summary"]
            cases = rec.get("cases", [])
            if _has_gt_counts(summary) and cases:
                ref_masks[repo] = {
                    "all_ids": {c["pr_id"] for c in cases if "pr_id" in c},
                    "test_gt_ids": {
                        c["pr_id"]
                        for c in cases
                        if "pr_id" in c and c.get("test_recall") is not None
                    },
                    "ledger_gt_ids": {
                        c["pr_id"]
                        for c in cases
                        if "pr_id" in c and c.get("ledger_recall") is not None
                    },
                }

    any_normalized = False
    for arm in arms.values():
        for repo, rec in arm["repos"].items():
            summary = rec["summary"]
            if _has_gt_counts(summary):
                summary["true_test_recall"] = (
                    summary["test_recall"] if summary["test_cases_with_gt"] > 0 else None
                )
                summary["true_ledger_recall"] = (
                    summary["ledger_recall"] if summary["ledger_cases_with_gt"] > 0 else None
                )
                continue

            mask = ref_masks.get(repo)
            cases = rec.get("cases", [])
            if not mask or not cases:
                summary["true_test_recall"] = summary["test_recall"]
                summary["true_ledger_recall"] = summary["ledger_recall"]
                continue

            overlap = [c for c in cases if c.get("pr_id") in mask["all_ids"]]
            if not overlap:
                summary["true_test_recall"] = summary["test_recall"]
                summary["true_ledger_recall"] = summary["ledger_recall"]
                continue

            test_cases = [
                c
                for c in overlap
                if c["pr_id"] in mask["test_gt_ids"] and c.get("test_recall") is not None
            ]
            ledger_cases = [
                c
                for c in overlap
                if c["pr_id"] in mask["ledger_gt_ids"] and c.get("ledger_recall") is not None
            ]

            summary["raw_test_recall"] = copy.deepcopy(summary["test_recall"])
            summary["raw_ledger_recall"] = summary["ledger_recall"]
            summary["gt_normalized"] = True
            summary["gt_normalized_overlap"] = len(overlap)
            summary["test_cases_with_gt"] = len(test_cases)
            summary["ledger_cases_with_gt"] = len(ledger_cases)

            if test_cases:
                norm_test = {
                    k: sum(c["test_recall"][k] for c in test_cases) / len(test_cases)
                    for k in ("recall_at_5", "recall_at_10", "recall_at_20")
                }
                summary["test_recall"] = norm_test
                summary["true_test_recall"] = norm_test
            else:
                summary["test_recall"] = {"recall_at_5": 0.0, "recall_at_10": 0.0, "recall_at_20": 0.0}
                summary["true_test_recall"] = None

            if ledger_cases:
                norm_ledger = sum(c["ledger_recall"] for c in ledger_cases) / len(ledger_cases)
                summary["ledger_recall"] = norm_ledger
                summary["true_ledger_recall"] = norm_ledger
            else:
                summary["ledger_recall"] = 0.0
                summary["true_ledger_recall"] = None

            any_normalized = True

    return any_normalized


def macro_avg(repos: dict[str, dict[str, Any]]) -> dict[str, Any]:
    if not repos:
        return {}
    n = len(repos)
    sums = [r["summary"] for r in repos.values()]
    test_vals = [
        s["true_test_recall"] if "true_test_recall" in s else s["test_recall"]
        for s in sums
    ]
    test_present = [t for t in test_vals if t is not None]
    ledger_vals = [
        s["true_ledger_recall"] if "true_ledger_recall" in s else s["ledger_recall"]
        for s in sums
    ]
    ledger_present = [v for v in ledger_vals if v is not None]

    return {
        "file_r5": sum(s["file_recall"]["recall_at_5"] for s in sums) / n,
        "file_r10": sum(s["file_recall"]["recall_at_10"] for s in sums) / n,
        "file_r20": sum(s["file_recall"]["recall_at_20"] for s in sums) / n,
        "test_r5": (sum(t["recall_at_5"] for t in test_present) / len(test_present)) if test_present else None,
        "test_r10": (sum(t["recall_at_10"] for t in test_present) / len(test_present)) if test_present else None,
        "test_r20": (sum(t["recall_at_20"] for t in test_present) / len(test_present)) if test_present else None,
        "ledger_r": (sum(ledger_present) / len(ledger_present)) if ledger_present else None,
        "v1_pass": sum(s["first_pass_rate"] for s in sums) / n,
        "v2_pass": sum(s["post_repair_pass_rate"] for s in sums) / n,
        "p50_ms": sum(s["p50_latency_ms"] for s in sums) / n,
        "p95_ms": max(s["p95_latency_ms"] for s in sums),
        "mean_tokens": sum(s["mean_output_tokens"] for s in sums) / n,
    }


def fmt_pct(val: float | None) -> str:
    if val is None:
        return "n/a"
    return f"{val * 100.0:.2f}%"


def fmt_lift(val: float | None, base: float | None) -> str:
    if val is None:
        return "n/a"
    if base is None:
        return fmt_pct(val)
    if base <= 0.0:
        return f"{fmt_pct(val)} (∞x)" if val > 0.0 else fmt_pct(val)
    return f"{fmt_pct(val)} ({val / base:.2f}x)"


def evaluate_gates(arms: dict[str, dict[str, Any]]) -> list[dict[str, str]]:
    gates: list[dict[str, str]] = []
    if "arm0" in arms and "arm1" in arms:
        a0, a1 = arms["arm0"]["repos"], arms["arm1"]["repos"]
        checks = []
        ok = True
        for key in ("aira", "fastest-ee"):
            if key in a0 and key in a1:
                r0 = a0[key]["summary"]["file_recall"]["recall_at_10"]
                r1 = a1[key]["summary"]["file_recall"]["recall_at_10"]
                lift = (r1 / r0) if r0 > 0 else float("inf")
                checks.append(f"{key} File R@10 {lift:.2f}x")
                if lift < ARM1_MIN_LIFT_X:
                    ok = False
        max_p95 = max((r["summary"]["p95_latency_ms"] for r in a1.values()), default=0)
        checks.append(f"max p95={max_p95}ms (<{ARM1_MAX_P95_MS}ms)")
        if max_p95 >= ARM1_MAX_P95_MS:
            ok = False
        gates.append(
            {
                "gate": "Arm 1 (v0.56+ deterministic)",
                "verdict": "PASS" if ok else "FAIL",
                "detail": "; ".join(checks),
            }
        )

    if "grep" in arms and "arm1" in arms:
        mg, m1 = macro_avg(arms["grep"]["repos"]), macro_avg(arms["arm1"]["repos"])
        rel = ((m1["file_r10"] - mg["file_r10"]) / mg["file_r10"]) if mg.get("file_r10", 0) > 0 else 0.0
        gates.append(
            {
                "gate": "Arm 1 vs `git grep` reference",
                "verdict": "PASS" if m1["file_r10"] >= mg["file_r10"] else "HOLD/REVIEW",
                "detail": f"macro File R@10 {fmt_pct(m1['file_r10'])} vs grep {fmt_pct(mg['file_r10'])} ({rel*100:+.1f}%)",
            }
        )

    if "arm1" in arms and "arm2" in arms:
        m1, m2 = macro_avg(arms["arm1"]["repos"]), macro_avg(arms["arm2"]["repos"])
        rel = ((m2["file_r10"] - m1["file_r10"]) / m1["file_r10"]) if m1.get("file_r10", 0) > 0 else 0.0
        probe = arms["arm2"].get("stutter_probe")
        probe_ok = True if probe is None else bool(probe.get("passed"))
        probe_txt = (
            "no stutter probe"
            if probe is None
            else (
                f"stutter={'PASS' if probe_ok else 'FAIL'} "
                f"(mode={probe.get('probe_mode', 'unknown')}, "
                f"inspect p95={probe.get('inspect_p95_ms')}ms, "
                f"peak {probe.get('peak_vram_mib')} MiB)"
            )
        )
        ok = rel >= ARM2_MIN_REL_LIFT and m2["p95_ms"] < ARM2_MAX_P95_MS and probe_ok
        gates.append(
            {
                "gate": "Arm 2 (5080 embeddings-only)",
                "verdict": "PASS" if ok else "HOLD/FAIL",
                "detail": f"macro File R@10 {rel*100:+.1f}% (>=+10%), max p95={m2['p95_ms']}ms (<{ARM2_MAX_P95_MS}ms), {probe_txt}",
            }
        )

    if "arm3" in arms:
        m3 = macro_avg(arms["arm3"]["repos"])
        probe = arms["arm3"].get("stutter_probe")
        probe_ok = True if probe is None else bool(probe.get("passed"))
        ok = m3["v2_pass"] >= ARM3_MIN_POST_REPAIR and m3["p95_ms"] < ARM3_MAX_P95_MS and probe_ok
        probe_txt = "no stutter probe" if probe is None else f"stutter={'PASS' if probe_ok else 'FAIL'} (peak {probe.get('peak_vram_mib')} MiB)"
        gates.append(
            {
                "gate": "Arm 3 (5080 embeddings + LLM)",
                "verdict": "PASS (pending 10-task replay)" if ok else "HOLD/FAIL",
                "detail": f"post-repair={fmt_pct(m3['v2_pass'])} (>=85%), max p95={m3['p95_ms']}ms (<{ARM3_MAX_P95_MS}ms), {probe_txt}",
            }
        )
    return gates


def render_markdown(arms: dict[str, dict[str, Any]], *, gt_normalized: bool = False) -> str:
    arm_order = [a for a in ALL_ARMS if a in arms]
    repo_order = list(DEFAULT_REPOS.keys())
    for a in arm_order:
        for r in sorted(arms[a]["repos"].keys()):
            if r not in repo_order:
                repo_order.append(r)

    lines: list[str] = [
        "# AIRA Intel Empirical Evaluation Results",
        "",
        f"Generated: `{dt.datetime.now(dt.timezone.utc).strftime('%Y-%m-%d %H:%M:%SZ')}`",
    ]
    if gt_normalized:
        lines.extend(
            [
                "",
                "> Note: Legacy `arm0` (v0.55) Test Recall and Ledger Recall have been normalized "
                "to true non-empty ground-truth cases using the exact matched PR IDs from `v0.56+` "
                "(excluding empty-GT cases that v0.55 scored as `1.0`).",
            ]
        )
    lines.extend(
        [
            "",
            "## 1. Per-Arm Macro Summary",
            "",
            "| Arm | File R@5 / @10 / @20 | Test R@5 / @10 / @20 | Ledger R | V1 / V2 Pass | Mean p50 / Max p95 ms | Mean Tok | Peak VRAM |",
            "|---|---:|---:|---:|---:|---:|---:|---:|",
        ]
    )
    for arm in arm_order:
        m = macro_avg(arms[arm]["repos"])
        probe = arms[arm].get("stutter_probe")
        gpu_after = arms[arm].get("manifest", {}).get("gpu_after")
        vram = (
            "0 MiB"
            if arm in ("arm0", "grep", "arm1")
            else (
                f"{probe['peak_vram_mib']} MiB"
                if probe and probe.get("peak_vram_mib") is not None
                else (f"{gpu_after['memory_used_mib']} MiB" if gpu_after else "0 MiB")
            )
        )
        lines.append(
            f"| `{arm}` | {fmt_pct(m['file_r5'])} / {fmt_pct(m['file_r10'])} / {fmt_pct(m['file_r20'])} "
            f"| {fmt_pct(m['test_r5'])} / {fmt_pct(m['test_r10'])} / {fmt_pct(m['test_r20'])} "
            f"| {fmt_pct(m['ledger_r'])} | {fmt_pct(m['v1_pass'])} / {fmt_pct(m['v2_pass'])} "
            f"| {m['p50_ms']:.0f} / {m['p95_ms']} | {m['mean_tokens']:.1f} | {vram} |"
        )

    lines.extend(["", "## 2. Per-Repo Breakdown", ""])
    lines.append(
        "| Repo | Arm | Cases | File R@5 / @10 / @20 | Test R@5 / @10 / @20 | Ledger R | V1 / V2 Pass | p50 / p95 ms | Mean Tok |"
    )
    lines.append("|---|---|---:|---:|---:|---:|---:|---:|---:|")
    for repo in repo_order:
        for arm in arm_order:
            rec = arms[arm]["repos"].get(repo)
            if not rec:
                continue
            s = rec["summary"]
            fr = s["file_recall"]
            tr = s.get("true_test_recall") if "true_test_recall" in s else s["test_recall"]
            lr = s.get("true_ledger_recall") if "true_ledger_recall" in s else s["ledger_recall"]
            test_cell = (
                f"{fmt_pct(tr['recall_at_5'])} / {fmt_pct(tr['recall_at_10'])} / {fmt_pct(tr['recall_at_20'])}"
                if tr is not None
                else "n/a"
            )
            if "test_cases_with_gt" in s:
                test_cell += f" (n={s['test_cases_with_gt']})"
            ledger_cell = fmt_pct(lr)
            if "ledger_cases_with_gt" in s:
                ledger_cell += f" (n={s['ledger_cases_with_gt']})"
            lines.append(
                f"| `{repo}` | `{arm}` | {s['total_cases']} "
                f"| {fmt_pct(fr['recall_at_5'])} / {fmt_pct(fr['recall_at_10'])} / {fmt_pct(fr['recall_at_20'])} "
                f"| {test_cell} "
                f"| {ledger_cell} "
                f"| {fmt_pct(s['first_pass_rate'])} / {fmt_pct(s['post_repair_pass_rate'])} "
                f"| {s['p50_latency_ms']} / {s['p95_latency_ms']} | {s['mean_output_tokens']:.1f} |"
            )

    baseline_arm = "arm0" if "arm0" in arms else ("grep" if "grep" in arms else None)
    if len(arm_order) >= 2 and baseline_arm is not None:
        lines.extend([ "", f"## 3. File Recall@10 & True Test Recall@10 Lift vs `{baseline_arm}`", ""])
        header = "| Repo | " + " | ".join(f"`{a}` File R@10" for a in arm_order) + " | " + " | ".join(f"`{a}` Test R@10" for a in arm_order) + " |"
        sep = "|---|" + "|".join("---:" for _ in arm_order) + "|" + "|".join("---:" for _ in arm_order) + "|"
        lines.extend([header, sep])
        for repo in repo_order:
            s0 = arms[baseline_arm]["repos"].get(repo, {}).get("summary", {})
            base_f = s0.get("file_recall", {}).get("recall_at_10")
            tr0 = s0.get("true_test_recall") if "true_test_recall" in s0 else s0.get("test_recall")
            base_t = tr0.get("recall_at_10") if tr0 is not None else None
            row = [f"`{repo}`"]
            for arm in arm_order:
                rec = arms[arm]["repos"].get(repo)
                if not rec:
                    row.append("—")
                    continue
                val = rec["summary"]["file_recall"]["recall_at_10"]
                row.append(fmt_pct(val) if arm == baseline_arm else fmt_lift(val, base_f))
            for arm in arm_order:
                rec = arms[arm]["repos"].get(repo)
                if not rec:
                    row.append("—")
                    continue
                s = rec["summary"]
                tr = s.get("true_test_recall") if "true_test_recall" in s else s.get("test_recall")
                val = tr.get("recall_at_10") if tr is not None else None
                row.append(fmt_pct(val) if arm == baseline_arm else fmt_lift(val, base_t))
            lines.append("| " + " | ".join(row) + " |")

    gates = evaluate_gates(arms)
    if gates:
        lines.extend(["", "## 4. Promotion Gate Verdicts (Plan §5.2)", ""])
        lines.append("| Gate | Verdict | Measured Signal |")
        lines.append("|---|---|---|")
        for g in gates:
            lines.append(f"| {g['gate']} | **{g['verdict']}** | {g['detail']} |")

    return "\n".join(lines) + "\n"


def cmd_compare(args: argparse.Namespace) -> int:
    arms: dict[str, dict[str, Any]] = {}
    for arm in ALL_ARMS:
        val = getattr(args, arm, None)
        if val:
            arm_dir = expand(val)
            loaded = load_arm_dir(arm_dir)
            if not loaded["repos"]:
                print(
                    f"compare: no repo eval JSON files found in --{arm} directory {arm_dir}",
                    file=sys.stderr,
                )
                return 2
            arms[arm] = loaded
    if not arms:
        print("compare requires at least one of --arm0/--grep/--arm1/--arm2/--arm3", file=sys.stderr)
        return 2

    gt_normalized = False if args.no_gt_normalize else normalize_arms_gt(arms)
    md = render_markdown(arms, gt_normalized=gt_normalized)
    if args.out:
        out_path = expand(args.out)
        out_path.parent.mkdir(parents=True, exist_ok=True)
        out_path.write_text(md, encoding="utf-8")
    if args.json_out:
        jpath = expand(args.json_out)
        jpath.parent.mkdir(parents=True, exist_ok=True)
        payload = {
            "gt_normalized": gt_normalized,
            "arms": {
                k: {
                    "macro": macro_avg(v["repos"]),
                    "repos": {
                        rk: {kk: vv for kk, vv in rv.items() if kk != "cases"}
                        for rk, rv in v["repos"].items()
                    },
                    "stutter_probe": v["stutter_probe"],
                }
                for k, v in arms.items()
            },
            "gates": evaluate_gates(arms),
        }
        jpath.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
    sys.stdout.write(md)
    return 0


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description="AIRA Intel empirical evaluation harness (including stateless git grep reference arm)")
    sub = p.add_subparsers(dest="cmd", required=True)

    run_p = sub.add_parser("run", help="Run one evaluation arm across repos")
    run_p.add_argument("--arm", choices=list(ALL_ARMS), required=True)
    run_p.add_argument("--out-dir", help="Directory to store per-repo raw JSON + manifest.json")
    run_p.add_argument("--limit", type=int, default=30, help="PR/commit cases per repo (default: 30)")
    run_p.add_argument("--repos", nargs="*", help="Override repos as name=/abs/path")
    run_p.add_argument("--aira-intel", help="Path to aira-intel binary")
    run_p.add_argument("--embed-scope", choices=["auto", "none", "docs", "code", "all"], default="auto")
    run_p.add_argument("--embed-url", help="Read-only AIRA_INTEL_EMBED_URL override (empty string disables)")
    run_p.add_argument("--embed-model", help="Read-only AIRA_INTEL_EMBED_MODEL override")
    run_p.add_argument("--llm-url", help="Read-only AIRA_INTEL_LLM_URL override (empty string disables)")
    run_p.add_argument("--llm-model", help="Read-only AIRA_INTEL_LLM_MODEL override")
    run_p.add_argument("--stutter-probe", action="store_true", help="Run Plan §5.2 GPU zero-stutter stress probe")
    run_p.add_argument("--dry-run", action="store_true", help="Print commands without executing")

    cmp_p = sub.add_parser("compare", help="Compare saved arm JSON directories and evaluate gates")
    cmp_p.add_argument("--arm0", help="Directory with Arm 0 raw JSON files")
    cmp_p.add_argument("--grep", help="Directory with stateless git grep reference arm raw JSON files")
    cmp_p.add_argument("--arm1", help="Directory with Arm 1 raw JSON files")
    cmp_p.add_argument("--arm2", help="Directory with Arm 2 raw JSON files")
    cmp_p.add_argument("--arm3", help="Directory with Arm 3 raw JSON files")
    cmp_p.add_argument(
        "--no-gt-normalize",
        action="store_true",
        help="Disable automatic true non-empty-GT normalization for legacy Arm 0 (v0.55) comparisons",
    )
    cmp_p.add_argument("--out", help="Optional Markdown report output path")
    cmp_p.add_argument("--json-out", help="Optional structured JSON summary output path")
    return p


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    if args.cmd == "run":
        return cmd_run(args)
    if args.cmd == "compare":
        return cmd_compare(args)
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
