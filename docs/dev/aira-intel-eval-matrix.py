#!/usr/bin/env python3
"""AIRA Intel 4-Arm Empirical Evaluation Matrix Harness (stdlib-only Python 3.12).

Runs reproducible, read-only PR-replay evaluations across 4 repos (aira, fastest-ee,
stoner, flavour-kernel) for:
  - Arm 0: v0.55 deterministic baseline (0 MiB VRAM)
  - Arm 1: v0.56+ deterministic v2 (identifier/path FTS5 + BM25/OR, 0 MiB VRAM)
  - Arm 2: v0.56+ + RTX 5080 embeddings only (~1.0-1.5 GiB VRAM)
  - Arm 3: v0.56+ + RTX 5080 embeddings + local grounded LLM scout (~7.5-9.0 GiB VRAM)

Never mutates target repositories or `.aira/config`; passes optional GPU endpoint
overrides solely via `AIRA_INTEL_*` environment variables. When comparing legacy
Arm 0 (v0.55) outputs against v0.56+ arms (Arm 1-3), automatically applies true
non-empty-GT normalization on matching PR IDs so Test Recall and Ledger Recall
comparisons are strictly apples-to-apples.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import copy
import datetime as dt
import json
import os
import pathlib
import shutil
import subprocess
import sys
import threading
import time
from typing import Any

DEFAULT_REPOS: dict[str, str] = {
    "aira": "/home/mark/claude/aira",
    "fastest-ee": "/home/mark/claude/fastest-ee",
    "stoner": "/home/mark/claude/stoner",
    "flavour": "/home/mark/claude/flavour-kernel",
}

RESERVED_JSON_FILES = {"manifest.json", "stutter_probe.json", "comparison.json"}

# Plan §5.2 Promotion Gate thresholds
ARM1_MIN_LIFT_X = 3.0
ARM1_MAX_P95_MS = 250
ARM2_MIN_REL_LIFT = 0.10
ARM2_MAX_P95_MS = 300
ARM3_MIN_POST_REPAIR = 0.85
ARM3_MAX_P95_MS = 5000
MAX_PEAK_VRAM_MIB = 10240
MAX_FAST_INSPECT_P95_MS = 100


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


def run_stutter_probe(
    aira_intel: str,
    repo_path: pathlib.Path,
    env: dict[str, str],
    embed_scope: str,
) -> dict[str, Any]:
    """Run Plan §5.2 zero-stutter stress test: 2 concurrent scout + 1 embed + fast-path inspect."""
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

    inspect_latencies_ms: list[float] = []
    scout_errors: list[str] = []
    embed_error: str | None = None
    inspect_errors: list[str] = []

    def do_scout(question: str) -> None:
        t0 = time.monotonic()
        proc = run_cmd(
            [aira_intel, "scout", question, "--repo", str(repo_path), "--direct"],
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
            [aira_intel, "embed", "--repo", str(repo_path), "--scope", embed_scope, "--direct"],
            env=env,
            timeout=180,
        )
        if proc.returncode != 0:
            embed_error = f"rc={proc.returncode}: {proc.stderr.strip() or proc.stdout.strip()[:200]}"

    def do_inspect_probes() -> None:
        for _ in range(10):
            t0 = time.monotonic()
            proc = run_cmd(
                [aira_intel, "inspect", "CLAUDE.md", "--op", "outline", "--repo", str(repo_path), "--direct"],
                env=env,
                timeout=30,
            )
            elapsed_ms = (time.monotonic() - t0) * 1000.0
            inspect_latencies_ms.append(elapsed_ms)
            if proc.returncode != 0:
                inspect_errors.append(f"rc={proc.returncode}")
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

    peak_vram = max((s["memory_used_mib"] for s in samples), default=(baseline["memory_used_mib"] if baseline else 0))
    inspect_p50 = percentile(inspect_latencies_ms, 0.50)
    inspect_p95 = percentile(inspect_latencies_ms, 0.95)
    passed = (
        peak_vram <= MAX_PEAK_VRAM_MIB
        and inspect_p95 < MAX_FAST_INSPECT_P95_MS
        and not scout_errors
        and not inspect_errors
        and embed_error is None
    )
    return {
        "repo": str(repo_path),
        "baseline_vram_mib": baseline["memory_used_mib"] if baseline else None,
        "peak_vram_mib": peak_vram,
        "samples_count": len(samples),
        "inspect_p50_ms": round(inspect_p50, 1),
        "inspect_p95_ms": round(inspect_p95, 1),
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
        print(f"[dry-run] arm={args.arm} binary={aira_intel} out_dir={out_dir} embed_scope={embed_scope}")
        if overrides:
            print(f"[dry-run] env_overrides={json.dumps(overrides)}")
        for name, repo_path in repos.items():
            if embed_scope != "none":
                print(f"  {aira_intel} embed --direct --repo {repo_path} --scope {embed_scope}")
            print(f"  {aira_intel} eval --repo {repo_path} --limit {args.limit} > {out_dir / (name + '.json')}")
        return 0

    out_dir.mkdir(parents=True, exist_ok=True)
    ver_proc = run_cmd([aira_intel, "--version"], env=env, timeout=15)
    version = ver_proc.stdout.strip() if ver_proc.returncode == 0 else "unknown"
    gpu_before = query_nvidia_smi()

    manifest: dict[str, Any] = {
        "arm": args.arm,
        "timestamp_utc": dt.datetime.now(dt.timezone.utc).isoformat(),
        "aira_intel_bin": aira_intel,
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
        dest = out_dir / f"{name}.json"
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

    if args.stutter_probe:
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
    """Normalize legacy Arm 0 (v0.55) test/ledger recall to true non-empty-GT.

    In v0.55, cases with empty test or ledger ground truth were scored as 1.0,
    inflating repo summaries compared to v0.56+ (`test_cases_with_gt` /
    `ledger_cases_with_gt` exclude empty-GT cases). When any v0.56+ reference
    arm is present for the same repo, this function maps each PR ID's true
    non-empty-GT mask onto legacy arms so every table is 100% apples-to-apples.

    Returns True if at least one legacy repo summary was GT-normalized.
    """
    ref_masks: dict[str, dict[str, set[str]]] = {}
    for arm_name in ("arm1", "arm2", "arm3", "arm0"):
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

    if "arm1" in arms and "arm2" in arms:
        m1, m2 = macro_avg(arms["arm1"]["repos"]), macro_avg(arms["arm2"]["repos"])
        rel = ((m2["file_r10"] - m1["file_r10"]) / m1["file_r10"]) if m1.get("file_r10", 0) > 0 else 0.0
        probe = arms["arm2"].get("stutter_probe")
        probe_ok = True if probe is None else bool(probe.get("passed"))
        ok = rel >= ARM2_MIN_REL_LIFT and m2["p95_ms"] < ARM2_MAX_P95_MS and probe_ok
        probe_txt = "no stutter probe" if probe is None else f"stutter={'PASS' if probe_ok else 'FAIL'} (peak {probe.get('peak_vram_mib')} MiB)"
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
    arm_order = [a for a in ("arm0", "arm1", "arm2", "arm3") if a in arms]
    repo_order = list(DEFAULT_REPOS.keys())
    for a in arm_order:
        for r in sorted(arms[a]["repos"].keys()):
            if r not in repo_order:
                repo_order.append(r)

    lines: list[str] = [
        "# AIRA Intel 4-Arm Empirical Evaluation Results",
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
            f"{probe['peak_vram_mib']} MiB"
            if probe and probe.get("peak_vram_mib") is not None
            else (f"{gpu_after['memory_used_mib']} MiB" if gpu_after else "0 MiB")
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

    if len(arm_order) >= 2 and "arm0" in arms:
        lines.extend(["", "## 3. File Recall@10 & True Test Recall@10 Lift vs Arm 0", ""])
        header = "| Repo | " + " | ".join(f"`{a}` File R@10" for a in arm_order) + " | " + " | ".join(f"`{a}` Test R@10" for a in arm_order) + " |"
        sep = "|---|" + "|".join("---:" for _ in arm_order) + "|" + "|".join("---:" for _ in arm_order) + "|"
        lines.extend([header, sep])
        for repo in repo_order:
            s0 = arms["arm0"]["repos"].get(repo, {}).get("summary", {})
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
                row.append(fmt_pct(val) if arm == "arm0" else fmt_lift(val, base_f))
            for arm in arm_order:
                rec = arms[arm]["repos"].get(repo)
                if not rec:
                    row.append("—")
                    continue
                s = rec["summary"]
                tr = s.get("true_test_recall") if "true_test_recall" in s else s.get("test_recall")
                val = tr.get("recall_at_10") if tr is not None else None
                row.append(fmt_pct(val) if arm == "arm0" else fmt_lift(val, base_t))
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
    for arm in ("arm0", "arm1", "arm2", "arm3"):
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
        print("compare requires at least one of --arm0/--arm1/--arm2/--arm3", file=sys.stderr)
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
    p = argparse.ArgumentParser(description="AIRA Intel 4-Arm empirical evaluation harness")
    sub = p.add_subparsers(dest="cmd", required=True)

    run_p = sub.add_parser("run", help="Run one evaluation arm across repos")
    run_p.add_argument("--arm", choices=["arm0", "arm1", "arm2", "arm3"], required=True)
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
