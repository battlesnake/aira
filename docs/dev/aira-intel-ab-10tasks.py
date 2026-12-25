#!/usr/bin/env python3
"""AIRA Intel v3 — 10-Task Real-Workflow A/B Benchmark (N3, stdlib-only Python 3.12).

================================================================================
PRE-COMMITTED DECISION RULE (Declared BEFORE Execution per Eval Governance)
================================================================================
For each deterministic tool family (`inspect`, `impact`, `docs`, `diagnose`):
  - KEEP the tool family if Arm B (`aira-intel` CPU-only deterministic v3, 0 MiB
    VRAM) achieves >= 15.0% reduction in total estimated context tokens
    (`output_bytes / 4`) OR >= 15.0% reduction in command turns vs Arm A
    (tight idiomatic shell: `git grep` + `sed`/`awk`/`head`/`tail`/`cat`),
    WITH equal-or-better factual completeness/correctness (100% pass rate on
    task-specific ground-truth assertions).
  - DEMOTE / PRUNE any tool family or operation that fails both >= 15.0% token
    reduction and >= 15.0% turn reduction, or that drops required facts.
================================================================================
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile
import time
from dataclasses import dataclass
from typing import Any, Callable

# Pre-committed governance threshold (15.0% minimum reduction in tokens OR turns)
PRECOMMITTED_MIN_REDUCTION = 0.15

DEFAULT_REPOS: dict[str, str] = {
    "aira": "/home/mark/claude/aira",
    "fastest-ee": "/home/mark/claude/fastest-ee",
    "stoner": "/home/mark/claude/stoner",
    "flavour": "/home/mark/claude/flavour-kernel",
}

REAL_CONFINE_JOBS: dict[str, str] = {
    "go_fail": "CONFINE-w2-watchdog-episode-ci-300121-dntf4turanvq@cc-d839d8e5-fd09-4156-9527-bf4b32d70bcb",
    "rust_panic": "CONFINE-rr3-hlib-235030-dntqfyexob60@cc-33fedf48-84a8-4755-aca0-d57aea580061",
    "oom_kill": "CONFINE-rev1575-probe2-3573076-dntpb45h4u3x@cc-1600af2d-c63f-43b8-9408-4ed9602fc694",
}


def expand(path: str) -> pathlib.Path:
    return pathlib.Path(os.path.expanduser(path)).resolve()


def run_cmd(
    cmd: list[str],
    *,
    env: dict[str, str] | None = None,
    timeout: int = 60,
) -> tuple[int, str, float]:
    t0 = time.monotonic()
    proc = subprocess.run(
        cmd,
        env=env,
        capture_output=True,
        text=True,
        errors="replace",
        timeout=timeout,
        check=False,
    )
    elapsed_ms = (time.monotonic() - t0) * 1000.0
    combined = proc.stdout if proc.stdout else proc.stderr
    return proc.returncode, combined, elapsed_ms


@dataclass
class ArmExecution:
    commands: list[str]
    turns: int
    output_bytes: int
    est_tokens: int
    wall_ms: float
    assertions_passed: bool
    failed_assertions: list[str]


def execute_arm(
    cmds: list[list[str]],
    *,
    env: dict[str, str],
    assertions: list[tuple[str, Callable[[str], bool]]],
) -> ArmExecution:
    outputs: list[str] = []
    total_ms = 0.0
    rendered_cmds: list[str] = []
    for cmd in cmds:
        rendered_cmds.append(" ".join(cmd))
        _rc, out, ms = run_cmd(cmd, env=env)
        outputs.append(out)
        total_ms += ms
    joined = "\n".join(outputs)
    raw_bytes = sum(len(o.encode("utf-8", errors="replace")) for o in outputs)
    est_tokens = max(1, (raw_bytes + 3) // 4)
    failed = [label for label, fn in assertions if not fn(joined)]
    return ArmExecution(
        commands=rendered_cmds,
        turns=len(cmds),
        output_bytes=raw_bytes,
        est_tokens=est_tokens,
        wall_ms=round(total_ms, 1),
        assertions_passed=(len(failed) == 0),
        failed_assertions=failed,
    )


def ensure_confine_fixtures(state_home_override: pathlib.Path) -> tuple[dict[str, tuple[str, pathlib.Path]], bool]:
    """Return (job_key -> (job_name, job_dir), used_real_host_jobs).

    Uses real `~/.local/state/aira/confine/` jobs when all 3 exist on the host;
    otherwise creates realistic 25-50 KB confine job directories under
    `state_home_override` so the benchmark remains 100% reproducible on fresh hosts.
    """
    real_root = expand("~/.local/state/aira/confine")
    resolved: dict[str, tuple[str, pathlib.Path]] = {}
    if real_root.is_dir():
        for key, jname in REAL_CONFINE_JOBS.items():
            jdir = real_root / jname
            if (jdir / "record.json").is_file():
                resolved[key] = (jname, jdir)
    if len(resolved) == 3:
        return resolved, True

    conf_root = state_home_override / "aira" / "confine"
    conf_root.mkdir(parents=True, exist_ok=True)

    # Fallback 1: Go test failure (~26 KB realistic noise + failure)
    go_dir = conf_root / "CONFINE-fixture-go-fail-1001"
    go_dir.mkdir(parents=True, exist_ok=True)
    noise_go = "".join(f"ok  \taira/internal/pkg{i:02d}\t0.0{10 + (i % 80)}s\n" for i in range(420))
    (go_dir / "stdout").write_text(
        noise_go
        + "=== RUN   TestConfineDumpAndBudgetCommands\n"
        + "    dispatcher_inprocess_test.go:857: daemon did not stop cleanly within deadline\n"
        + "--- FAIL: TestConfineDumpAndBudgetCommands (1.24s)\n"
        + "FAIL\taira/cmd/aira\t1.312s\n",
        encoding="utf-8",
    )
    (go_dir / "stderr").write_text("", encoding="utf-8")
    (go_dir / "record.json").write_text(
        json.dumps({"schema": 1, "scope_id": go_dir.name, "exit_code": 1, "status": {"terminated_by": "normal"}}),
        encoding="utf-8",
    )

    # Fallback 2: Rust 1.95 `(tid)` panic (~50 KB cargo build/test output)
    rs_dir = conf_root / "CONFINE-fixture-rust-panic-1002"
    rs_dir.mkdir(parents=True, exist_ok=True)
    noise_rs = "".join(f"test tests::case_{i:04d} ... ok\n" for i in range(1350))
    (rs_dir / "stdout").write_text(
        "running 1351 tests\n"
        + noise_rs
        + "test tests::reader_refusals::unmodelled_card_parameters_are_refused_not_dropped ... FAILED\n\n"
        + "failures:\n\n"
        + "---- tests::reader_refusals::unmodelled_card_parameters_are_refused_not_dropped stdout ----\n"
        + "thread 'tests::reader_refusals::unmodelled_card_parameters_are_refused_not_dropped' (273925) "
        + "panicked at crates/fk-hostapi/src/cards/finish.rs:553:9:\n"
        + "assertion `left == right` failed: unmodelled parameter was silently dropped\n\n"
        + "test result: FAILED. 1350 passed; 1 failed; 0 ignored\n",
        encoding="utf-8",
    )
    (rs_dir / "stderr").write_text("   Compiling fk-hostapi v0.1.0\n", encoding="utf-8")
    (rs_dir / "record.json").write_text(
        json.dumps({"schema": 1, "scope_id": rs_dir.name, "exit_code": 101, "status": {"terminated_by": "normal"}}),
        encoding="utf-8",
    )

    # Fallback 3: Cgroup OOM kill (no compiler error in stdout/stderr; cause in record.json)
    oom_dir = conf_root / "CONFINE-fixture-oom-kill-1003"
    oom_dir.mkdir(parents=True, exist_ok=True)
    noise_oom = "".join(f"   Checking fk-crate-{i:03d} v0.0.0\n" for i in range(280))
    (oom_dir / "stdout").write_text("", encoding="utf-8")
    (oom_dir / "stderr").write_text(
        'confine: waiting for memory admission on aira.slice: "rev1575-probe2" requested ~1024M\n' + noise_oom,
        encoding="utf-8",
    )
    (oom_dir / "record.json").write_text(
        json.dumps({"schema": 1, "scope_id": oom_dir.name, "exit_code": 137, "terminated_by": "oom", "status": {"terminated_by": "oom"}}),
        encoding="utf-8",
    )

    return (
        {
            "go_fail": (go_dir.name, go_dir),
            "rust_panic": (rs_dir.name, rs_dir),
            "oom_kill": (oom_dir.name, oom_dir),
        },
        False,
    )


def start_ephemeral_daemon(aira_intel: str, sock_path: pathlib.Path, env: dict[str, str]) -> subprocess.Popen[str]:
    daemon_env = env.copy()
    daemon_env["AIRA_INTEL_METRICS_DISABLE"] = "1"
    daemon_env["AIRA_INTEL_EMBED_URL"] = ""
    daemon_env["AIRA_INTEL_LLM_URL"] = ""
    proc = subprocess.Popen(
        [aira_intel, "serve", "--socket", str(sock_path)],
        env=daemon_env,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        text=True,
    )
    deadline = time.monotonic() + 8.0
    while time.monotonic() < deadline:
        if sock_path.exists():
            rc, _out, _ms = run_cmd([aira_intel, "health", "--socket", str(sock_path)], env=daemon_env, timeout=3)
            if rc == 0:
                return proc
        time.sleep(0.05)
    proc.terminate()
    raise RuntimeError(f"failed to start ephemeral aira-intel daemon on {sock_path}")


def run_benchmark(aira_intel: str, repos: dict[str, pathlib.Path]) -> dict[str, Any]:
    tmp_root = pathlib.Path(tempfile.mkdtemp(prefix="aira-ab-10tasks-", dir=str(expand("~/tmp"))))
    sock_path = tmp_root / "intel.sock"
    fallback_state = tmp_root / "state"
    jobs, used_real_jobs = ensure_confine_fixtures(fallback_state)

    env = os.environ.copy()
    env["GIT_OPTIONAL_LOCKS"] = "0"
    env["AIRA_INTEL_EMBED_URL"] = ""
    env["AIRA_INTEL_LLM_URL"] = ""
    if not used_real_jobs:
        env["XDG_STATE_HOME"] = str(fallback_state)

    daemon = start_ephemeral_daemon(aira_intel, sock_path, env)
    sock = str(sock_path)
    aira = str(repos["aira"])
    fee = str(repos["fastest-ee"])
    stoner = str(repos["stoner"])
    flavour = str(repos["flavour"])

    try:
        # Warm overlay cache once per repo (mirrors steady-state live daemon)
        for r in (aira, fee, stoner, flavour):
            run_cmd([aira_intel, "docs", "--op", "index_hint", "--repo", r, "--socket", sock], env=env, timeout=30)

        tasks_spec: list[dict[str, Any]] = [
            {
                "id": "T01",
                "family": "inspect",
                "repo": "aira",
                "title": "Cross-package Go symbol body + callers + covering test (`ExitForCode`)",
                "arm_a": [
                    ["git", "-C", aira, "grep", "-n", "func ExitForCode"],
                    ["awk", "/^func ExitForCode/,/^}/", f"{aira}/internal/codes/codes.go"],
                    ["git", "-C", aira, "grep", "-n", "ExitForCode"],
                ],
                "arm_b": [
                    [aira_intel, "inspect", "ExitForCode", "--op", "symbol", "--include-slices", "--budget", "1200", "--repo", aira, "--socket", sock],
                ],
                "assertions": [
                    ("has_file", lambda s: "internal/codes/codes.go" in s),
                    ("has_body_or_sig", lambda s: "ExitForCode" in s),
                    ("has_cross_pkg_caller", lambda s: "cmd/aira/" in s),
                    ("has_test_ref", lambda s: "produced_test.go" in s or "go test" in s),
                ],
            },
            {
                "id": "T02",
                "family": "inspect",
                "repo": "aira",
                "title": "Receiver-qualified Go method slice + callers (`Server.evaluateAdmitQueue`)",
                "arm_a": [
                    ["git", "-C", aira, "grep", "-n", "-A", "25", "func (s \\*Server) evaluateAdmitQueue", "internal/daemon/"],
                    ["git", "-C", aira, "grep", "-n", "evaluateAdmitQueue", "internal/daemon/"],
                ],
                "arm_b": [
                    [aira_intel, "inspect", "Server.evaluateAdmitQueue", "--op", "symbol", "--include-slices", "--budget", "1200", "--repo", aira, "--socket", sock],
                ],
                "assertions": [
                    ("has_admit_go", lambda s: "internal/daemon/admit.go" in s),
                    ("has_method", lambda s: "evaluateAdmitQueue" in s),
                    ("has_caller_note_or_hits", lambda s: "evaluateAdmitQueue" in s and ("admit" in s)),
                ],
            },
            {
                "id": "T03",
                "family": "inspect",
                "repo": "stoner",
                "title": "Batch 3-file Rust symbol outline (`boardstate.rs`, `diff_via.rs`, `plane_void.rs`)",
                "arm_a": [
                    ["git", "-C", stoner, "grep", "-n", "-E", r"^\s*(pub(\([^)]+\))?\s+)?(fn|struct|enum|trait|type)\b", "crates/fs-board/src/boardstate.rs"],
                    ["git", "-C", stoner, "grep", "-n", "-E", r"^\s*(pub(\([^)]+\))?\s+)?(fn|struct|enum|trait|type)\b", "crates/fs-board/src/diff_via.rs"],
                    ["git", "-C", stoner, "grep", "-n", "-E", r"^\s*(pub(\([^)]+\))?\s+)?(fn|struct|enum|trait|type)\b", "crates/fs-board/src/plane_void.rs"],
                ],
                "arm_b": [
                    [
                        aira_intel,
                        "inspect",
                        "--targets",
                        "crates/fs-board/src/boardstate.rs,crates/fs-board/src/diff_via.rs,crates/fs-board/src/plane_void.rs",
                        "--op",
                        "outline",
                        "--budget",
                        "1200",
                        "--repo",
                        stoner,
                        "--socket",
                        sock,
                    ],
                ],
                "assertions": [
                    ("has_boardstate", lambda s: "boardstate.rs" in s),
                    ("has_diff_via", lambda s: "diff_via.rs" in s),
                    ("has_plane_void", lambda s: "plane_void.rs" in s),
                ],
            },
            {
                "id": "T04",
                "family": "impact",
                "repo": "aira",
                "title": "Preflight blast radius + affected tests (`internal/codes/codes.go`)",
                "arm_a": [
                    ["git", "-C", aira, "grep", "-l", "aira/internal/codes"],
                    ["git", "-C", aira, "ls-files", "internal/codes/*_test.go", "cmd/aira/*_test.go"],
                    ["git", "-C", aira, "grep", "-n", "covers:", "internal/codes/codes.go"],
                ],
                "arm_b": [
                    [aira_intel, "impact", "--op", "preflight", "--targets", "internal/codes/codes.go", "--budget", "1200", "--repo", aira, "--socket", sock],
                ],
                "assertions": [
                    ("has_cmd_aira_blast", lambda s: "cmd/aira/" in s),
                    ("has_codes_test", lambda s: "produced_test.go" in s),
                    ("has_ledger_ref", lambda s: "AIRA-395" in s),
                ],
            },
            {
                "id": "T05",
                "family": "impact",
                "repo": "stoner",
                "title": "Preflight cross-module callers + integration tests (`crates/fs-board/src/diff_via.rs`)",
                "arm_a": [
                    ["git", "-C", stoner, "grep", "-n", "diff_via", "crates/fs-board/"],
                    ["git", "-C", stoner, "ls-files", "crates/fs-board/tests/*.rs"],
                ],
                "arm_b": [
                    [aira_intel, "impact", "--op", "preflight", "--targets", "crates/fs-board/src/diff_via.rs", "--budget", "1200", "--repo", stoner, "--socket", sock],
                ],
                "assertions": [
                    ("has_handoff_caller", lambda s: "handoff.rs" in s),
                    ("has_stage9_test", lambda s: "stage9_diff_via.rs" in s),
                ],
            },
            {
                "id": "T06",
                "family": "docs",
                "repo": "fastest-ee",
                "title": "Cold-start repo structural overview (`fastest-ee` 13.9k-file monorepo)",
                "arm_a": [
                    ["ls", "-la", fee],
                    ["head", "-n", "90", f"{fee}/CLAUDE.md"],
                    ["cat", f"{fee}/.aira/config"],
                ],
                "arm_b": [
                    [aira_intel, "docs", "--op", "map", "--repo", fee, "--socket", sock],
                ],
                "assertions": [
                    ("has_top_map_doc", lambda s: "docs/MAP.md" in s),
                    ("has_python", lambda s: "python" in s.lower() or "pyright" in s.lower()),
                    ("has_exclusions_or_units", lambda s: "fastest_ee" in s),
                ],
            },
            {
                "id": "T07",
                "family": "docs",
                "repo": "flavour",
                "title": "Locate `cache-validity` contract & read section `2. The caches` (`flavour-kernel`)",
                "arm_a": [
                    ["git", "-C", flavour, "grep", "-l", "-i", "cache-validity", "docs/"],
                    ["git", "-C", flavour, "grep", "-n", "^#", "docs/contracts/cache-validity-v1.md"],
                    ["sed", "-n", "27,37p", f"{flavour}/docs/contracts/cache-validity-v1.md"],
                ],
                "arm_b": [
                    [aira_intel, "docs", "--op", "search", "--query", "cache validity contract", "--budget", "400", "--repo", flavour, "--socket", sock],
                    [aira_intel, "docs", "--op", "section", "--path", "docs/contracts/cache-validity-v1.md", "--section", "2. The caches", "--repo", flavour, "--socket", sock],
                ],
                "assertions": [
                    ("has_contract_path", lambda s: "docs/contracts/cache-validity-v1.md" in s),
                    ("has_section_heading", lambda s: "The caches" in s),
                ],
            },
            {
                "id": "T08",
                "family": "diagnose",
                "repo": "aira",
                "title": "Diagnose Go CI failure confine job (26 KB multi-package test log)",
                "arm_a": [
                    ["cat", str(jobs["go_fail"][1] / "record.json")],
                    ["grep", "-n", "-C", "4", "-E", "(--- FAIL:|FAIL\t|panic:)", str(jobs["go_fail"][1] / "stdout")],
                    ["sed", "-n", "848,866p", f"{aira}/cmd/aira/dispatcher_inprocess_test.go"],
                ],
                "arm_b": [
                    [aira_intel, "diagnose", "--job-name", jobs["go_fail"][0], "--budget", "900", "--repo", aira, "--socket", sock],
                ],
                "assertions": [
                    ("has_failing_file", lambda s: "dispatcher_inprocess_test.go" in s),
                    ("has_failing_line", lambda s: "857" in s),
                    ("has_test_name", lambda s: "TestConfineDumpAndBudget" in s),
                ],
            },
            {
                "id": "T09",
                "family": "diagnose",
                "repo": "flavour",
                "title": "Diagnose Rust 1.95 `(tid)` panic confine job (52 KB cargo test log)",
                "arm_a": [
                    ["cat", str(jobs["rust_panic"][1] / "record.json")],
                    ["grep", "-n", "-C", "6", "panicked at", str(jobs["rust_panic"][1] / "stdout")],
                ],
                "arm_b": [
                    [aira_intel, "diagnose", "--job-name", jobs["rust_panic"][0], "--budget", "900", "--repo", flavour, "--socket", sock],
                ],
                "assertions": [
                    ("has_panic_file", lambda s: "crates/fk-hostapi/src/cards/finish.rs" in s),
                    ("has_panic_line", lambda s: "553" in s),
                    ("has_test_name", lambda s: "unmodelled_card_parameters_are_refused_not_dropped" in s),
                ],
            },
            {
                "id": "T10",
                "family": "diagnose",
                "repo": "flavour",
                "title": "Diagnose cgroup OOM-killed confine job (no compiler error in stdout/stderr)",
                "arm_a": [
                    ["tail", "-n", "60", str(jobs["oom_kill"][1] / "stderr")],
                    ["cat", str(jobs["oom_kill"][1] / "record.json")],
                ],
                "arm_b": [
                    [aira_intel, "diagnose", "--job-name", jobs["oom_kill"][0], "--budget", "600", "--repo", flavour, "--socket", sock],
                ],
                "assertions": [
                    ("identifies_oom", lambda s: "oom" in s.lower()),
                ],
            },
        ]

        task_results: list[dict[str, Any]] = []
        for spec in tasks_spec:
            res_a = execute_arm(spec["arm_a"], env=env, assertions=spec["assertions"])
            res_b = execute_arm(spec["arm_b"], env=env, assertions=spec["assertions"])
            tok_reduction = (res_a.est_tokens - res_b.est_tokens) / res_a.est_tokens if res_a.est_tokens else 0.0
            turn_reduction = (res_a.turns - res_b.turns) / res_a.turns if res_a.turns else 0.0
            task_results.append(
                {
                    "id": spec["id"],
                    "family": spec["family"],
                    "repo": spec["repo"],
                    "title": spec["title"],
                    "arm_a": res_a.__dict__,
                    "arm_b": res_b.__dict__,
                    "token_reduction_pct": round(tok_reduction * 100.0, 1),
                    "turn_reduction_pct": round(turn_reduction * 100.0, 1),
                }
            )

        # Aggregate per tool family against pre-committed >= 15.0% rule
        families: dict[str, dict[str, Any]] = {}
        for fam in ("inspect", "impact", "docs", "diagnose"):
            items = [t for t in task_results if t["family"] == fam]
            a_turns = sum(t["arm_a"]["turns"] for t in items)
            b_turns = sum(t["arm_b"]["turns"] for t in items)
            a_tok = sum(t["arm_a"]["est_tokens"] for t in items)
            b_tok = sum(t["arm_b"]["est_tokens"] for t in items)
            a_ms = sum(t["arm_a"]["wall_ms"] for t in items)
            b_ms = sum(t["arm_b"]["wall_ms"] for t in items)
            a_pass = all(t["arm_a"]["assertions_passed"] for t in items)
            b_pass = all(t["arm_b"]["assertions_passed"] for t in items)
            turn_red = (a_turns - b_turns) / a_turns if a_turns else 0.0
            tok_red = (a_tok - b_tok) / a_tok if a_tok else 0.0
            keep = b_pass and (
                tok_red >= PRECOMMITTED_MIN_REDUCTION or turn_red >= PRECOMMITTED_MIN_REDUCTION
            )
            families[fam] = {
                "tasks": len(items),
                "arm_a_turns": a_turns,
                "arm_b_turns": b_turns,
                "turn_reduction_pct": round(turn_red * 100.0, 1),
                "arm_a_tokens": a_tok,
                "arm_b_tokens": b_tok,
                "token_reduction_pct": round(tok_red * 100.0, 1),
                "arm_a_wall_ms": round(a_ms, 1),
                "arm_b_wall_ms": round(b_ms, 1),
                "arm_a_all_assertions_passed": a_pass,
                "arm_b_all_assertions_passed": b_pass,
                "verdict": "KEEP" if keep else "DEMOTE/PRUNE",
            }

        tot_a_turns = sum(t["arm_a"]["turns"] for t in task_results)
        tot_b_turns = sum(t["arm_b"]["turns"] for t in task_results)
        tot_a_tok = sum(t["arm_a"]["est_tokens"] for t in task_results)
        tot_b_tok = sum(t["arm_b"]["est_tokens"] for t in task_results)
        tot_a_ms = sum(t["arm_a"]["wall_ms"] for t in task_results)
        tot_b_ms = sum(t["arm_b"]["wall_ms"] for t in task_results)

        return {
            "timestamp_utc": dt.datetime.now(dt.timezone.utc).isoformat(),
            "aira_intel_bin": aira_intel,
            "used_real_confine_jobs": used_real_jobs,
            "precommitted_rule": {
                "min_token_or_turn_reduction_pct": PRECOMMITTED_MIN_REDUCTION * 100.0,
                "require_100pct_factual_assertions": True,
            },
            "totals": {
                "arm_a_turns": tot_a_turns,
                "arm_b_turns": tot_b_turns,
                "turn_reduction_pct": round(((tot_a_turns - tot_b_turns) / tot_a_turns) * 100.0, 1),
                "arm_a_tokens": tot_a_tok,
                "arm_b_tokens": tot_b_tok,
                "token_reduction_pct": round(((tot_a_tok - tot_b_tok) / tot_a_tok) * 100.0, 1),
                "arm_a_wall_ms": round(tot_a_ms, 1),
                "arm_b_wall_ms": round(tot_b_ms, 1),
                "arm_a_assertions_passed": sum(1 for t in task_results if t["arm_a"]["assertions_passed"]),
                "arm_b_assertions_passed": sum(1 for t in task_results if t["arm_b"]["assertions_passed"]),
            },
            "families": families,
            "tasks": task_results,
        }
    finally:
        daemon.terminate()
        try:
            daemon.wait(timeout=3)
        except subprocess.TimeoutExpired:
            daemon.kill()
        shutil.rmtree(tmp_root, ignore_errors=True)


def render_markdown(report: dict[str, Any]) -> str:
    tot = report["totals"]
    lines = [
        "# AIRA Intel v3 — 10-Task Real-Workflow A/B Benchmark (`N3`)",
        "",
        f"Generated: `{report['timestamp_utc']}`  ",
        f"Binary: `{report['aira_intel_bin']}` (warm Unix-socket daemon, CPU-only `0 MiB` VRAM)  ",
        f"Confine fixtures: `{'real ~/.local/state/aira/confine jobs' if report['used_real_confine_jobs'] else 'portable synthetic fallback'}`",
        "",
        "## Pre-Committed Decision Rule",
        "- **KEEP** each tool family (`inspect`, `impact`, `docs`, `diagnose`) iff Arm B achieves **`>= 15.0%` reduction in context tokens (`bytes / 4`) OR `>= 15.0%` reduction in command turns** with **`100%` factual assertion pass rate** vs tight idiomatic shell (`git grep` + `sed`/`awk`/`head`/`tail`/`cat`).",
        "- **DEMOTE / PRUNE** any tool family failing both thresholds or missing required facts.",
        "",
        "## 1. Per-Tool-Family Summary & Keep/Prune Verdicts",
        "",
        "| Tool Family | Tasks | Arm A Turns -> Arm B Turns (Δ) | Arm A Tok -> Arm B Tok (Δ) | Arm A -> Arm B Wall ms | Assertions (A / B) | Verdict |",
        "|---|---:|---:|---:|---:|---:|---|",
    ]
    for fam, rec in report["families"].items():
        lines.append(
            f"| `{fam}` | {rec['tasks']} "
            f"| {rec['arm_a_turns']} -> **{rec['arm_b_turns']}** (**-{rec['turn_reduction_pct']:.1f}%**) "
            f"| {rec['arm_a_tokens']:,} -> **{rec['arm_b_tokens']:,}** (**{-rec['token_reduction_pct']:+.1f}%**) "
            f"| {rec['arm_a_wall_ms']:.0f} -> {rec['arm_b_wall_ms']:.0f} ms "
            f"| {'PASS' if rec['arm_a_all_assertions_passed'] else 'FAIL'} / **{'PASS' if rec['arm_b_all_assertions_passed'] else 'FAIL'}** "
            f"| **{rec['verdict']}** |"
        )
    all_keep = all(r["verdict"] == "KEEP" for r in report["families"].values())
    overall_verdict = "ALL 4 FAMILIES KEEP" if all_keep else "MIXED (SEE PER-FAMILY VERDICTS)"
    lines.append(
        f"| **TOTAL (10 Tasks)** | **10** "
        f"| **{tot['arm_a_turns']} -> {tot['arm_b_turns']} (-{tot['turn_reduction_pct']:.1f}%)** "
        f"| **{tot['arm_a_tokens']:,} -> {tot['arm_b_tokens']:,} ({-tot['token_reduction_pct']:+.1f}%)** "
        f"| **{tot['arm_a_wall_ms']:.0f} -> {tot['arm_b_wall_ms']:.0f} ms** "
        f"| **{tot['arm_a_assertions_passed']}/10 / {tot['arm_b_assertions_passed']}/10** "
        f"| **{overall_verdict}** |"
    )

    lines.extend(
        [
            "",
            "## 2. Per-Task Breakdown",
            "",
            "| ID | Family | Repo | Task | Arm A (Turns / Bytes / Tok / ms) | Arm B (Turns / Bytes / Tok / ms) | Turn Δ | Token Δ | Assertions (A/B) |",
            "|---|---|---|---|---:|---:|---:|---:|---:|",
        ]
    )
    for t in report["tasks"]:
        a, b = t["arm_a"], t["arm_b"]
        ok_a = "PASS" if a["assertions_passed"] else f"FAIL({','.join(a['failed_assertions'])})"
        ok_b = "PASS" if b["assertions_passed"] else f"FAIL({','.join(b['failed_assertions'])})"
        lines.append(
            f"| `{t['id']}` | `{t['family']}` | `{t['repo']}` | {t['title']} "
            f"| {a['turns']} / {a['output_bytes']:,}B / {a['est_tokens']:,} / {a['wall_ms']:.0f}ms "
            f"| {b['turns']} / {b['output_bytes']:,}B / {b['est_tokens']:,} / {b['wall_ms']:.0f}ms "
            f"| -{t['turn_reduction_pct']:.1f}% | {-t['token_reduction_pct']:+.1f}% | {ok_a} / {ok_b} |"
        )
    return "\n".join(lines) + "\n"


def main() -> int:
    ap = argparse.ArgumentParser(description="AIRA Intel v3 10-task real-workflow A/B benchmark")
    ap.add_argument("--aira-intel", default="/home/mark/tmp/aira-intel-v3-release", help="Path to aira-intel binary")
    ap.add_argument("--json-out", default="/home/mark/tmp/aira-eval-v3/ab-10tasks.json", help="Output JSON path")
    ap.add_argument("--md-out", default="/home/mark/tmp/aira-eval-v3/ab-10tasks.md", help="Output Markdown path")
    args = ap.parse_args()

    aira_bin = str(expand(args.aira_intel))
    if not os.path.isfile(aira_bin):
        fallback = shutil.which("aira-intel")
        if not fallback:
            print(f"error: aira-intel binary not found at {aira_bin}", file=sys.stderr)
            return 2
        aira_bin = fallback

    repos = {k: expand(v) for k, v in DEFAULT_REPOS.items()}
    report = run_benchmark(aira_bin, repos)
    md = render_markdown(report)

    jpath = expand(args.json_out)
    jpath.parent.mkdir(parents=True, exist_ok=True)
    jpath.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")

    mpath = expand(args.md_out)
    mpath.parent.mkdir(parents=True, exist_ok=True)
    mpath.write_text(md, encoding="utf-8")

    sys.stdout.write(md)
    all_b_passed = report["totals"]["arm_b_assertions_passed"] == len(report["tasks"])
    return 0 if all_b_passed else 1


if __name__ == "__main__":
    raise SystemExit(main())
