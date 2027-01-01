#!/usr/bin/env python3
"""Reproducible end-to-end benchmark & counterexample harness for `aira-intel`.

Exercises a real `aira-intel` binary against any local git repository:
  1. Unindexed & `building` fail-closed `unevaluated` checks (exit 3)
  2. Cold `sync` + incremental re-sync latency, counts, and daemon peak RSS (`VmHWM`)
  3. Throwaway linked worktree (under `~/tmp/`) line-shift checks:
     - uncommitted +5 lines
     - committed +5 lines
     - deleted file fail-closed `E_NOT_FOUND` (exit 2)
  4. N-iteration p50/p95 server & wall-clock latencies across `inspect`, `docs`,
     `impact`, `diagnose`, and `scout` (`partial_facts_only`)
  5. `aira-intel eval --limit <N>` PR-replay evaluation summary
  6. Emits structured JSON and Markdown summary reports.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import pathlib
import shutil
import signal
import socket
import sqlite3
import statistics
import subprocess
import sys
import tempfile
import time
from typing import Any


def run_cmd(
    argv: list[str],
    *,
    cwd: pathlib.Path | None = None,
    env: dict[str, str] | None = None,
    timeout: float = 120.0,
) -> tuple[int, str, str, float]:
    start = time.perf_counter()
    proc = subprocess.run(
        argv,
        cwd=str(cwd) if cwd else None,
        env=env,
        text=True,
        capture_output=True,
        timeout=timeout,
        check=False,
    )
    wall_ms = (time.perf_counter() - start) * 1000.0
    return proc.returncode, proc.stdout, proc.stderr, wall_ms


def rpc_call(sock_path: pathlib.Path, req: dict[str, Any], timeout: float = 30.0) -> tuple[dict[str, Any], float]:
    payload = (json.dumps(req) + "\n").encode("utf-8")
    start = time.perf_counter()
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as s:
        s.settimeout(timeout)
        s.connect(str(sock_path))
        s.sendall(payload)
        chunks: list[bytes] = []
        while True:
            buf = s.recv(65536)
            if not buf:
                break
            chunks.append(buf)
            if b"\n" in buf:
                break
    wall_ms = (time.perf_counter() - start) * 1000.0
    line = b"".join(chunks).split(b"\n", 1)[0].decode("utf-8")
    return json.loads(line), wall_ms


def read_proc_vmhwm_kib(pid: int) -> int | None:
    status_path = pathlib.Path(f"/proc/{pid}/status")
    try:
        for line in status_path.read_text(encoding="utf-8").splitlines():
            if line.startswith("VmHWM:"):
                parts = line.split()
                if len(parts) >= 2:
                    return int(parts[1])
    except OSError:
        return None
    return None


def percentile(values: list[float], pct: float) -> float:
    if not values:
        return 0.0
    ordered = sorted(values)
    idx = min(len(ordered) - 1, max(0, int(round((pct / 100.0) * (len(ordered) - 1)))))
    return round(ordered[idx], 2)


def resolve_git_scope(repo: pathlib.Path) -> tuple[str, str]:
    rc, out, err, _ = run_cmd(
        ["git", "-C", str(repo), "rev-parse", "--git-common-dir", "--show-toplevel"]
    )
    if rc != 0:
        raise RuntimeError(f"git rev-parse failed in {repo}: {err.strip()}")
    lines = [ln.strip() for ln in out.splitlines() if ln.strip()]
    if len(lines) < 2:
        raise RuntimeError(f"unexpected git rev-parse output: {out!r}")
    common = pathlib.Path(lines[0])
    if not common.is_absolute():
        common = (repo / common).resolve()
    else:
        common = common.resolve()
    top = pathlib.Path(lines[1]).resolve()
    return str(common), str(top)


def detect_default_bin(repo: pathlib.Path) -> pathlib.Path:
    candidates = [
        repo / "rust" / "aira-intel" / "target" / "release" / "aira-intel",
        pathlib.Path(__file__).resolve().parents[2]
        / "rust"
        / "aira-intel"
        / "target"
        / "release"
        / "aira-intel",
    ]
    for c in candidates:
        if c.is_file():
            return c
    which = shutil.which("aira-intel")
    if which:
        return pathlib.Path(which)
    raise FileNotFoundError(
        "could not locate `aira-intel` binary; pass --bin /path/to/aira-intel or run `make build-intel`"
    )


def pick_sample_files(repo: pathlib.Path) -> tuple[str | None, str | None, str | None]:
    rc, out, _, _ = run_cmd(["git", "-C", str(repo), "ls-files"])
    if rc != 0:
        return None, None, None
    files = [ln.strip() for ln in out.splitlines() if ln.strip()]
    code_exts = (".py", ".go", ".rs", ".ts", ".js", ".c")
    code_file = next(
        (
            f
            for f in files
            if f.endswith(code_exts)
            and not f.endswith("_test.go")
            and "/test" not in f
            and "tests/" not in f
            and (repo / f).is_file()
            and (repo / f).stat().st_size < 100_000
        ),
        None,
    )
    md_file = next(
        (
            f
            for f in files
            if f.endswith(".md")
            and "retired" not in f
            and (repo / f).is_file()
            and (repo / f).stat().st_size > 200
        ),
        None,
    )
    struct_file = next(
        (
            f
            for f in files
            if (f == ".aira/config" or f.endswith(".toml") or f.endswith(".json"))
            and (repo / f).is_file()
            and (repo / f).stat().st_size < 50_000
        ),
        None,
    )
    return code_file, md_file, struct_file


def comment_prefix_for(path: str) -> str:
    if path.endswith(".py"):
        return "# aira-bench-shift\n"
    return "// aira-bench-shift\n"


def format_markdown(report: dict[str, Any]) -> str:
    lines = [
        "# AIRA Code Intelligence Benchmark Report",
        "",
        f"- **Repository:** `{report['repo']}`",
        f"- **Binary:** `{report['binary']}` (`{report['version']}`)",
        f"- **Cold Sync:** `{report['sync']['cold_elapsed_ms']} ms` "
        f"(files={report['sync']['files_indexed']}, symbols={report['sync']['symbols_indexed']}, "
        f"edges={report['sync']['edges_indexed']})",
        f"- **Incremental Re-Sync:** `{report['sync']['resync_elapsed_ms']} ms` "
        f"(skipped={report['sync']['resync_files_skipped']})",
        f"- **Daemon Peak RSS (`VmHWM`):** `{report['memory']['after_sync_mib']} MiB` after sync, "
        f"`{report['memory']['final_mib']} MiB` final",
        "",
        "## Counterexample & Honesty Checks",
        "",
        "| Check | Pass | Details |",
        "|---|---|---|",
    ]
    for name, info in report["checks"].items():
        status = "PASS" if info.get("pass") else "FAIL"
        detail = info.get("detail", "")
        lines.append(f"| `{name}` | {status} | {detail} |")

    lines.extend(
        [
            "",
            f"## Query Latency ({report['iterations']} iterations via Unix socket)",
            "",
            "| Operation | Server p50 (ms) | Server p95 (ms) | Wall p50 (ms) | Wall p95 (ms) |",
            "|---|---:|---:|---:|---:|",
        ]
    )
    for op, stats in report["benchmarks"].items():
        lines.append(
            f"| `{op}` | {stats['srv_p50_ms']} | {stats['srv_p95_ms']} | "
            f"{stats['wall_p50_ms']} | {stats['wall_p95_ms']} |"
        )

    ev = report.get("eval", {})
    summary = ev.get("summary", {})
    if summary:
        fr = summary.get("file_recall", {})
        tr = summary.get("test_recall", {})
        lines.extend(
            [
                "",
                "## PR-Replay Eval (`aira-intel eval`)",
                "",
                f"- **Cases:** `{summary.get('total_cases', 0)}` (wall `{ev.get('wall_ms', 0)} ms`)",
                f"- **File Recall@5 / @10 / @20:** "
                f"`{fr.get('recall_at_5', 0):.3f}` / `{fr.get('recall_at_10', 0):.3f}` / `{fr.get('recall_at_20', 0):.3f}`",
                f"- **Test Recall@5 / @10 / @20:** "
                f"`{tr.get('recall_at_5', 0):.3f}` / `{tr.get('recall_at_10', 0):.3f}` / `{tr.get('recall_at_20', 0):.3f}`",
                f"- **Ledger Recall:** `{summary.get('ledger_recall', 0):.3f}`",
                f"- **Verifier Pass Rate (first / post-repair):** "
                f"`{summary.get('first_pass_rate', 0):.3f}` / `{summary.get('post_repair_pass_rate', 0):.3f}`",
                f"- **Eval Latency p50 / p95:** `{summary.get('p50_latency_ms', 0)} ms` / `{summary.get('p95_latency_ms', 0)} ms`",
                f"- **Mean Output Tokens:** `{summary.get('mean_output_tokens', 0):.1f}`",
            ]
        )
    return "\n".join(lines) + "\n"


def main() -> int:
    parser = argparse.ArgumentParser(description="AIRA Code Intelligence benchmark harness")
    parser.add_argument("--repo", default=".", help="Target git repository path")
    parser.add_argument("--bin", dest="binary", default="", help="Path to aira-intel binary")
    parser.add_argument("--eval-limit", type=int, default=10, help="Number of commits for `aira-intel eval`")
    parser.add_argument("--iterations", type=int, default=10, help="Benchmark iterations per tool")
    parser.add_argument("--json-out", default="", help="Optional output path for JSON report")
    parser.add_argument("--md-out", default="", help="Optional output path for Markdown report")
    parser.add_argument("--json", action="store_true", help="Print JSON instead of Markdown to stdout")
    args = parser.parse_args()

    repo = pathlib.Path(args.repo).resolve()
    common_dir, worktree_dir = resolve_git_scope(repo)
    repo_root = pathlib.Path(worktree_dir)
    intel_bin = pathlib.Path(args.binary).resolve() if args.binary else detect_default_bin(repo_root)

    _, ver_out, _, _ = run_cmd([str(intel_bin), "--version"])
    version = ver_out.strip() or "unknown"

    home_tmp = pathlib.Path.home() / "tmp"
    home_tmp.mkdir(parents=True, exist_ok=True)
    scratch = pathlib.Path(tempfile.mkdtemp(prefix="aira-bench-", dir=str(home_tmp)))
    cache_dir = scratch / "cache"
    cache_dir.mkdir(parents=True, exist_ok=True)
    sock_path = scratch / "intel.sock"
    wt_dir = scratch / "throwaway-wt"
    wt_branch = f"tmp/aira-bench-{os.getpid()}"

    env = os.environ.copy()
    env["XDG_CACHE_HOME"] = str(cache_dir)
    env["AIRA_INTEL_SOCKET"] = str(sock_path)

    daemon = subprocess.Popen(
        [str(intel_bin), "serve", "--socket", str(sock_path)],
        env=env,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        text=True,
    )

    checks: dict[str, dict[str, Any]] = {}
    benchmarks: dict[str, dict[str, Any]] = {}
    wt_created = False

    try:
        # Wait for daemon socket health.
        deadline = time.time() + 10.0
        while True:
            if sock_path.exists():
                try:
                    resp, _ = rpc_call(
                        sock_path,
                        {
                            "protocol_version": 1,
                            "request_id": "health-wait",
                            "repo_common_dir": "",
                            "worktree_dir": "",
                            "tool": "health",
                            "params": {},
                        },
                    )
                    if resp.get("ok"):
                        break
                except OSError:
                    pass
            if time.time() > deadline:
                raise RuntimeError("aira-intel daemon did not become ready in 10s")
            time.sleep(0.05)

        code_file, md_file, struct_file = pick_sample_files(repo_root)

        # 1. Pre-sync unindexed check (must fail closed with U_INTEL_INDEX_MISSING).
        pre_resp, _ = rpc_call(
            sock_path,
            {
                "protocol_version": 1,
                "request_id": "pre-sync",
                "repo_common_dir": common_dir,
                "worktree_dir": worktree_dir,
                "tool": "aira_inspect",
                "params": {"target": code_file or "README.md", "operation": "outline"},
            },
        )
        checks["unindexed_unevaluated"] = {
            "pass": (not pre_resp.get("ok"))
            and pre_resp.get("status") == "unevaluated"
            and pre_resp.get("code") == "U_INTEL_INDEX_MISSING",
            "detail": f"status={pre_resp.get('status')} code={pre_resp.get('code')}",
        }

        # 2. Cold sync + incremental re-sync + RSS.
        sync_resp, cold_wall = rpc_call(
            sock_path,
            {
                "protocol_version": 1,
                "request_id": "sync-cold",
                "repo_common_dir": common_dir,
                "worktree_dir": worktree_dir,
                "tool": "sync",
                "params": {"force": False},
            },
            timeout=180.0,
        )
        if not sync_resp.get("ok"):
            raise RuntimeError(f"cold sync failed: {sync_resp}")
        sync_data = sync_resp.get("data") or {}
        rss_after_sync_kib = read_proc_vmhwm_kib(daemon.pid) or 0

        resync_resp, resync_wall = rpc_call(
            sock_path,
            {
                "protocol_version": 1,
                "request_id": "sync-warm",
                "repo_common_dir": common_dir,
                "worktree_dir": worktree_dir,
                "tool": "sync",
                "params": {"force": False},
            },
            timeout=60.0,
        )
        resync_data = resync_resp.get("data") or {}

        # 2b. Synthetic `building` state check via direct CLI on a copy of the DB.
        db_hash = hashlib.sha256(common_dir.encode("utf-8")).hexdigest()[:32]
        db_path = cache_dir / "aira" / "intel" / f"{db_hash}.sqlite"
        building_pass = False
        building_detail = "db missing"
        if db_path.is_file():
            build_cache = scratch / "building-cache"
            build_db_dir = build_cache / "aira" / "intel"
            build_db_dir.mkdir(parents=True, exist_ok=True)
            build_db = build_db_dir / db_path.name
            shutil.copy2(db_path, build_db)
            conn = sqlite3.connect(str(build_db))
            conn.execute("UPDATE meta SET value = 'building' WHERE key = 'status'")
            conn.execute("UPDATE meta SET value = '0' WHERE key = 'complete'")
            conn.commit()
            conn.close()
            b_env = env.copy()
            b_env["XDG_CACHE_HOME"] = str(build_cache)
            b_rc, b_out, _, _ = run_cmd(
                [
                    str(intel_bin),
                    "inspect",
                    code_file or "README.md",
                    "--op",
                    "outline",
                    "--repo",
                    worktree_dir,
                    "--direct",
                ],
                env=b_env,
            )
            b_json = json.loads(b_out) if b_out.strip().startswith("{") else {}
            building_pass = (
                b_rc == 3
                and b_json.get("status") == "unevaluated"
                and b_json.get("code") == "U_INTEL_INDEX_BUILDING"
            )
            building_detail = f"rc={b_rc} status={b_json.get('status')} code={b_json.get('code')}"
        checks["building_unevaluated"] = {"pass": building_pass, "detail": building_detail}

        # 3. Throwaway linked worktree line-shift (+5 uncommitted, +5 committed, deleted fail-closed).
        sample_sym_name: str | None = None
        if code_file:
            base_out, _ = rpc_call(
                sock_path,
                {
                    "protocol_version": 1,
                    "request_id": "base-outline",
                    "repo_common_dir": common_dir,
                    "worktree_dir": worktree_dir,
                    "tool": "aira_inspect",
                    "params": {"target": code_file, "operation": "outline"},
                },
            )
            syms = (base_out.get("data") or {}).get("symbols") or []
            if syms:
                target_sym = syms[0]
                sample_sym_name = target_sym["name"]
                orig_line = int(target_sym["start_line"])

                wt_rc, _, wt_err, _ = run_cmd(
                    ["git", "-C", worktree_dir, "worktree", "add", "-b", wt_branch, str(wt_dir)]
                )
                if wt_rc != 0:
                    raise RuntimeError(f"git worktree add failed: {wt_err}")
                wt_created = True
                wt_str = str(wt_dir.resolve())

                wt_file = wt_dir / code_file
                orig_text = wt_file.read_text(encoding="utf-8")
                prefix = comment_prefix_for(code_file) * 5
                wt_file.write_text(prefix + orig_text, encoding="utf-8")

                # Uncommitted +5
                u_resp, _ = rpc_call(
                    sock_path,
                    {
                        "protocol_version": 1,
                        "request_id": "wt-uncommitted",
                        "repo_common_dir": common_dir,
                        "worktree_dir": wt_str,
                        "tool": "aira_inspect",
                        "params": {
                            "target": code_file,
                            "operation": "symbol",
                            "names": [sample_sym_name],
                            "include_slices": True,
                        },
                    },
                )
                u_syms = (u_resp.get("data") or {}).get("symbols") or []
                u_line = next((s["start_line"] for s in u_syms if s["name"] == sample_sym_name), None)
                checks["worktree_shift_uncommitted"] = {
                    "pass": u_line == orig_line + 5
                    and (u_resp.get("index_state") or {}).get("overlay_files", 0) >= 1,
                    "detail": f"{code_file}::{sample_sym_name} {orig_line}->{u_line}",
                }

                # Committed +5
                run_cmd(
                    ["git", "-C", wt_str, "add", code_file],
                )
                run_cmd(
                    [
                        "git",
                        "-C",
                        wt_str,
                        "-c",
                        "user.name=Bench",
                        "-c",
                        "user.email=bench@aira.local",
                        "commit",
                        "--no-verify",
                        "-m",
                        "bench shift",
                    ]
                )
                c_resp, _ = rpc_call(
                    sock_path,
                    {
                        "protocol_version": 1,
                        "request_id": "wt-committed",
                        "repo_common_dir": common_dir,
                        "worktree_dir": wt_str,
                        "tool": "aira_inspect",
                        "params": {
                            "target": code_file,
                            "operation": "symbol",
                            "names": [sample_sym_name],
                        },
                    },
                )
                c_syms = (c_resp.get("data") or {}).get("symbols") or []
                c_line = next((s["start_line"] for s in c_syms if s["name"] == sample_sym_name), None)
                checks["worktree_shift_committed"] = {
                    "pass": c_line == orig_line + 5,
                    "detail": f"{code_file}::{sample_sym_name} {orig_line}->{c_line}",
                }

                # Deleted file fail-closed (`E_NOT_FOUND`)
                wt_file.unlink()
                d_resp, _ = rpc_call(
                    sock_path,
                    {
                        "protocol_version": 1,
                        "request_id": "wt-deleted",
                        "repo_common_dir": common_dir,
                        "worktree_dir": wt_str,
                        "tool": "aira_inspect",
                        "params": {"target": code_file, "operation": "outline"},
                    },
                )
                checks["worktree_deleted_fail_closed"] = {
                    "pass": (not d_resp.get("ok")) and d_resp.get("code") == "E_NOT_FOUND",
                    "detail": f"ok={d_resp.get('ok')} code={d_resp.get('code')}",
                }

        # 4. N-iteration latency benchmarks over live Unix socket.
        sample_log = scratch / "sample_fail.log"
        sample_log.write_text(
            "--- FAIL: TestBench (0.01s)\n"
            "    sample_test.go:10: unexpected token=ghp_1234567890abcdefghij1234567890abcd\n"
            "FAIL\tbench/pkg\t0.02s\n",
            encoding="utf-8",
        )

        bench_specs: list[tuple[str, str, dict[str, Any]]] = []
        if code_file:
            bench_specs.append(("inspect explain", "aira_inspect", {"target": code_file, "operation": "explain"}))
            if sample_sym_name:
                bench_specs.append(
                    (
                        "inspect symbol",
                        "aira_inspect",
                        {"target": code_file, "operation": "symbol", "names": [sample_sym_name], "include_slices": True},
                    )
                )
            bench_specs.append(("inspect outline", "aira_inspect", {"target": code_file, "operation": "outline"}))
        if md_file:
            bench_specs.append(("docs toc", "aira_docs", {"operation": "toc", "path": md_file}))
            bench_specs.append(("docs search", "aira_docs", {"operation": "search", "query": "architecture"}))
        if code_file:
            bench_specs.append(("impact preflight", "aira_impact", {"operation": "preflight", "targets": [code_file]}))
        bench_specs.append(("impact pr_snapshot", "aira_impact", {"operation": "pr_snapshot"}))
        if struct_file:
            bench_specs.append(
                (
                    "impact query_structured",
                    "aira_impact",
                    {"operation": "query_structured", "path": struct_file, "selector": "project.slug" if struct_file == ".aira/config" else ""},
                )
            )
        bench_specs.append(
            ("diagnose log", "aira_diagnose", {"log_path": str(sample_log), "include_slices": True})
        )
        bench_specs.append(
            ("scout (no GPU)", "aira_scout", {"question": "Summarize the main architecture and entrypoints", "max_tokens": 500})
        )

        for label, tool, params in bench_specs:
            srv_ms: list[float] = []
            wall_ms_list: list[float] = []
            iters = 3 if tool == "aira_scout" else max(1, args.iterations)
            for idx in range(iters):
                resp, w_ms = rpc_call(
                    sock_path,
                    {
                        "protocol_version": 1,
                        "request_id": f"bench-{label}-{idx}",
                        "repo_common_dir": common_dir,
                        "worktree_dir": worktree_dir,
                        "tool": tool,
                        "params": params,
                    },
                )
                srv_ms.append(float(resp.get("elapsed_ms", 0)))
                wall_ms_list.append(w_ms)
            benchmarks[label] = {
                "iterations": iters,
                "srv_p50_ms": percentile(srv_ms, 50),
                "srv_p95_ms": percentile(srv_ms, 95),
                "wall_p50_ms": percentile(wall_ms_list, 50),
                "wall_p95_ms": percentile(wall_ms_list, 95),
            }

        rss_final_kib = read_proc_vmhwm_kib(daemon.pid) or rss_after_sync_kib

        # 5. PR-replay eval (`aira-intel eval --limit <N>`).
        ev_rc, ev_out, ev_err, ev_wall = run_cmd(
            [str(intel_bin), "eval", "--repo", worktree_dir, "--limit", str(args.eval_limit)],
            env=env,
            timeout=180.0,
        )
        ev_payload = json.loads(ev_out) if ev_out.strip().startswith("{") else {}
        ev_data = ev_payload.get("data") or {}
        eval_report = {
            "exit_code": ev_rc,
            "wall_ms": round(ev_wall, 1),
            "summary": ev_data.get("summary") or {},
            "stderr": ev_err.strip() if ev_rc != 0 else "",
        }

        report = {
            "repo": worktree_dir,
            "binary": str(intel_bin),
            "version": version,
            "iterations": args.iterations,
            "sync": {
                "cold_elapsed_ms": sync_resp.get("elapsed_ms", round(cold_wall, 1)),
                "cold_wall_ms": round(cold_wall, 1),
                "files_indexed": sync_data.get("files_indexed", 0),
                "symbols_indexed": sync_data.get("symbols_indexed", 0),
                "edges_indexed": sync_data.get("edges_indexed", 0),
                "resync_elapsed_ms": resync_resp.get("elapsed_ms", round(resync_wall, 1)),
                "resync_files_skipped": resync_data.get("files_skipped", 0),
            },
            "memory": {
                "after_sync_kib": rss_after_sync_kib,
                "after_sync_mib": round(rss_after_sync_kib / 1024.0, 2),
                "final_kib": rss_final_kib,
                "final_mib": round(rss_final_kib / 1024.0, 2),
            },
            "checks": checks,
            "benchmarks": benchmarks,
            "eval": eval_report,
        }

        md_text = format_markdown(report)
        json_text = json.dumps(report, indent=2) + "\n"
        if args.json_out:
            pathlib.Path(args.json_out).write_text(json_text, encoding="utf-8")
        if args.md_out:
            pathlib.Path(args.md_out).write_text(md_text, encoding="utf-8")
        sys.stdout.write(json_text if args.json else md_text)

        all_ok = all(c.get("pass") for c in checks.values()) and ev_rc == 0
        return 0 if all_ok else 1
    finally:
        try:
            daemon.send_signal(signal.SIGTERM)
            daemon.wait(timeout=5)
        except Exception:
            daemon.kill()
        if wt_created:
            run_cmd(["git", "-C", worktree_dir, "worktree", "remove", "--force", str(wt_dir)])
            run_cmd(["git", "-C", worktree_dir, "branch", "-D", wt_branch])
        shutil.rmtree(scratch, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
