#!/usr/bin/env python3
"""Fixture tests verifying all 3 `fastest-ee` JSON-stdio adapters and the
reference `.aira/config` `"intel"` snippet conform strictly to protocol v1.
"""

from __future__ import annotations

import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from urllib.parse import urlparse

ADAPTER_DIR = Path(__file__).resolve().parent


def make_scratch_dir(tag: str) -> Path:
    leaf = f"fee-intel-test-{tag}-{os.getpid()}"
    for base in (Path.home() / "tmp", Path(tempfile.gettempdir())):
        try:
            base.mkdir(parents=True, exist_ok=True)
            path = base / leaf
            if path.exists():
                shutil.rmtree(path)
            path.mkdir(parents=True)
            return path
        except OSError:
            continue
    raise RuntimeError(f"could not create scratch dir {leaf}")


def run_adapter(script_name: str, payload: dict, env: dict[str, str] | None = None) -> subprocess.CompletedProcess[str]:
    merged_env = os.environ.copy()
    if env:
        merged_env.update(env)
    return subprocess.run(
        [sys.executable, str(ADAPTER_DIR / script_name)],
        input=json.dumps(payload),
        capture_output=True,
        text=True,
        timeout=10,
        env=merged_env,
        check=False,
    )


class TestFastestEeIntelConfig(unittest.TestCase):
    def test_config_matches_protocol_v1_schema(self) -> None:
        cfg_path = ADAPTER_DIR / "aira-intel-config.json"
        data = json.loads(cfg_path.read_text(encoding="utf-8"))
        self.assertEqual(set(data.keys()), {"intel"})
        intel = data["intel"]

        allowed_top = {
            "languages",
            "exclude_globs",
            "unit_globs",
            "citations",
            "docs",
            "plugins",
            "checkers",
            "gpu",
        }
        self.assertTrue(set(intel.keys()).issubset(allowed_top))

        # Validate citation regexes compile cleanly.
        re.compile(intel["citations"]["covers_regex"])
        re.compile(intel["citations"]["verifies_regex"])

        # Validate retired docs rule is flagged explicitly.
        retired_rules = [w for w in intel["docs"]["weights"] if w.get("retired")]
        self.assertTrue(
            any("retired" in w["glob"] for w in retired_rules),
            "docs/retired/** must carry retired: true",
        )

        # Validate GPU URLs are loopback-only.
        for key in ("llm_url", "embed_url"):
            parsed = urlparse(intel["gpu"][key])
            self.assertIn(parsed.scheme, ("http", "https"))
            self.assertIn(parsed.hostname, ("127.0.0.1", "localhost", "::1"))

        # Validate unit_globs and plugins shape.
        for item in intel["unit_globs"]:
            self.assertEqual(set(item.keys()), {"kind", "glob"})
            self.assertTrue(item["kind"].strip())
            self.assertTrue(item["glob"].strip())
        self.assertEqual(set(intel["plugins"].keys()), {"edges", "impact", "log_parsers"})


class TestEdgesPlugin(unittest.TestCase):
    def setUp(self) -> None:
        self.wt = make_scratch_dir("edges")
        svc = self.wt / "fastest_ee" / "services" / "pricing" / "handler.py"
        svc.parent.mkdir(parents=True)
        svc.write_text(
            "\n".join(
                [
                    "from fastest_ee.contracts.quote_v1 import QuoteRequest, QuoteResponse",
                    "",
                    "def compute_quote(mesh_client, req):",
                    '    return mesh_client.call("bom.resolve", req)',
                    "",
                    "def dispatch_step(gateway):",
                    '    gateway.dispatch("step.cost_rollup")',
                ]
            )
            + "\n",
            encoding="utf-8",
        )

        dialer = self.wt / "fastest_ee" / "dialers" / "vendor_a" / "client.py"
        dialer.parent.mkdir(parents=True)
        dialer.write_text(
            "\n".join(
                [
                    'CONTRACT_ID = "vendor_a.inventory.v2"',
                    "def fetch_stock():",
                    '    url = "mesh://inventory/check"',
                    "    return url",
                ]
            )
            + "\n",
            encoding="utf-8",
        )

    def tearDown(self) -> None:
        shutil.rmtree(self.wt, ignore_errors=True)

    def _assert_valid_ndjson_edges(self, stdout: str) -> list[dict]:
        lines = [ln for ln in stdout.splitlines() if ln.strip()]
        self.assertGreater(len(lines), 0)
        edges = [json.loads(ln) for ln in lines]
        for edge in edges:
            self.assertIsInstance(edge["src"], str)
            self.assertIsInstance(edge["dst"], str)
            self.assertIn(edge["kind"], ("contract_binds", "mesh_calls"))
            self.assertIsInstance(edge["file"], str)
            self.assertIsInstance(edge["line"], int)
            self.assertGreaterEqual(edge["line"], 1)
            self.assertEqual(edge["confidence"], "plugin")
            self.assertIsInstance(edge.get("meta"), dict)
        return edges

    def test_full_mode_emits_contract_and_mesh_edges(self) -> None:
        proc = run_adapter(
            "intel_edges_plugin.py",
            {"worktree_dir": str(self.wt), "changed_files": [], "mode": "full"},
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(proc.stderr, "")
        edges = self._assert_valid_ndjson_edges(proc.stdout)

        by_kind_dst = {(e["kind"], e["dst"], e["line"]) for e in edges}
        self.assertIn(("contract_binds", "contract::quote_v1.QuoteRequest", 1), by_kind_dst)
        self.assertIn(("contract_binds", "contract::quote_v1.QuoteResponse", 1), by_kind_dst)
        self.assertIn(("mesh_calls", "mesh::bom.resolve", 4), by_kind_dst)
        self.assertIn(("mesh_calls", "mesh::step.cost_rollup", 7), by_kind_dst)
        self.assertIn(("contract_binds", "contract::vendor_a.inventory.v2", 1), by_kind_dst)
        self.assertIn(("mesh_calls", "mesh::inventory/check", 3), by_kind_dst)

    def test_delta_mode_scopes_to_changed_files(self) -> None:
        proc = run_adapter(
            "intel_edges_plugin.py",
            {
                "worktree_dir": str(self.wt),
                "changed_files": ["fastest_ee/dialers/vendor_a/client.py"],
                "mode": "delta",
            },
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        edges = self._assert_valid_ndjson_edges(proc.stdout)
        self.assertTrue(
            all(e["file"] == "fastest_ee/dialers/vendor_a/client.py" for e in edges)
        )


class TestImpactPlugin(unittest.TestCase):
    def setUp(self) -> None:
        self.wt = make_scratch_dir("impact")

    def tearDown(self) -> None:
        shutil.rmtree(self.wt, ignore_errors=True)

    def _assert_contract_shape(self, obj: dict) -> None:
        expected_keys = {
            "suites",
            "test_paths",
            "review_tier",
            "docs_only",
            "boundaries",
            "ratchets",
            "warnings",
        }
        self.assertEqual(set(obj.keys()), expected_keys)
        self.assertIsInstance(obj["suites"], list)
        self.assertIsInstance(obj["test_paths"], list)
        self.assertIsInstance(obj["docs_only"], bool)
        self.assertIsInstance(obj["boundaries"], list)
        self.assertIsInstance(obj["ratchets"], list)
        self.assertIsInstance(obj["warnings"], list)

    def test_wraps_repo_scripts_when_present(self) -> None:
        scripts_dir = self.wt / "scripts"
        scripts_dir.mkdir(parents=True)

        (scripts_dir / "affected.py").write_text(
            "import json\n"
            'print(json.dumps({"suites": ["unit-pricing", "contract-check"], '
            '"boundaries": ["services/pricing"], "ratchets": ["dup-ratchet"], '
            '"docs_only": False}))\n',
            encoding="utf-8",
        )
        (scripts_dir / "impacted_tests.py").write_text(
            'print("fastest_ee/services/pricing/test_handler.py")\n',
            encoding="utf-8",
        )
        (scripts_dir / "review_tier.py").write_text(
            'import json; print(json.dumps({"review_tier": "high"}))\n',
            encoding="utf-8",
        )

        proc = run_adapter(
            "intel_impact_plugin.py",
            {
                "worktree_dir": str(self.wt),
                "paths": ["fastest_ee/services/pricing/handler.py"],
                "base_sha": "abc1234",
            },
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        data = json.loads(proc.stdout)
        self._assert_contract_shape(data)
        self.assertEqual(data["suites"], ["contract-check", "unit-pricing"])
        self.assertEqual(data["test_paths"], ["fastest_ee/services/pricing/test_handler.py"])
        self.assertEqual(data["review_tier"], "high")
        self.assertFalse(data["docs_only"])
        self.assertEqual(data["boundaries"], ["services/pricing"])
        self.assertEqual(data["ratchets"], ["dup-ratchet"])
        self.assertEqual(data["warnings"], [])

    def test_graceful_fallback_when_scripts_absent(self) -> None:
        proc = run_adapter(
            "intel_impact_plugin.py",
            {
                "worktree_dir": str(self.wt),
                "paths": ["docs/architecture/overview.md"],
                "base_sha": None,
            },
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        data = json.loads(proc.stdout)
        self._assert_contract_shape(data)
        self.assertTrue(data["docs_only"])
        self.assertEqual(data["review_tier"], "docs")
        self.assertEqual(data["ratchets"], [])
        self.assertGreaterEqual(len(data["warnings"]), 3)

    def test_degrades_cleanly_when_script_exits_nonzero(self) -> None:
        scripts_dir = self.wt / "scripts"
        scripts_dir.mkdir(parents=True)
        (scripts_dir / "affected.py").write_text(
            'import sys; sys.stderr.write("boom\\n"); sys.exit(1)\n',
            encoding="utf-8",
        )

        proc = run_adapter(
            "intel_impact_plugin.py",
            {
                "worktree_dir": str(self.wt),
                "paths": ["fastest_ee/contracts/quote_v1.py"],
                "base_sha": "deadbeef",
            },
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        data = json.loads(proc.stdout)
        self._assert_contract_shape(data)
        self.assertTrue(any("affected.py failed" in w for w in data["warnings"]))
        self.assertEqual(data["review_tier"], "high")
        self.assertIn("dup-ratchet", data["ratchets"])


class TestLogsPlugin(unittest.TestCase):
    def setUp(self) -> None:
        self.wt = make_scratch_dir("logs")

    def tearDown(self) -> None:
        shutil.rmtree(self.wt, ignore_errors=True)

    def _assert_contract_shape(self, obj: dict) -> None:
        self.assertEqual(set(obj.keys()), {"handled", "tool", "failures"})
        self.assertIsInstance(obj["handled"], bool)
        self.assertIsInstance(obj["failures"], list)
        for f in obj["failures"]:
            self.assertEqual(
                set(f.keys()),
                {
                    "id",
                    "summary",
                    "file",
                    "line",
                    "callee_file",
                    "callee_line",
                    "rule_doc",
                    "rerun_cmd",
                },
            )
            self.assertIsInstance(f["id"], str)
            self.assertIsInstance(f["summary"], str)

    def test_dup_ratchet_log(self) -> None:
        log = self.wt / "dup.log"
        log.write_text(
            "dup-ratchet: FAIL regression +2 blocks\n"
            "duplicate block: fastest_ee/services/a/foo.py:42 <-> fastest_ee/services/b/bar.py:19\n",
            encoding="utf-8",
        )
        proc = run_adapter(
            "intel_logs_plugin.py",
            {"log_path": str(log), "worktree_dir": str(self.wt)},
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        data = json.loads(proc.stdout)
        self._assert_contract_shape(data)
        self.assertTrue(data["handled"])
        self.assertEqual(data["tool"], "dup-ratchet")
        self.assertEqual(len(data["failures"]), 1)
        f = data["failures"][0]
        self.assertEqual(f["file"], "fastest_ee/services/a/foo.py")
        self.assertEqual(f["line"], 42)
        self.assertEqual(f["callee_file"], "fastest_ee/services/b/bar.py")
        self.assertEqual(f["callee_line"], 19)
        self.assertEqual(f["rerun_cmd"], "make check-dup-ratchet")

    def test_gate_run_directory(self) -> None:
        gate_dir = self.wt / "gate-run-42"
        gate_dir.mkdir()
        (gate_dir / "gate_summary.json").write_text(
            json.dumps(
                {
                    "gates": [
                        {"name": "ruff", "status": "pass"},
                        {
                            "name": "import-linter",
                            "status": "fail",
                            "summary": "forbidden cross-service import",
                            "file": "fastest_ee/services/a/handler.py",
                            "line": 12,
                            "rerun_cmd": "make gate-import-linter",
                        },
                    ]
                }
            ),
            encoding="utf-8",
        )
        (gate_dir / "webgl-probe.log").write_text(
            "[WEBGL_ERROR]: shader compile failed (fastest_ee/ui/probes/canvas.mjs:88)\n",
            encoding="utf-8",
        )
        proc = run_adapter(
            "intel_logs_plugin.py",
            {"log_path": str(gate_dir), "worktree_dir": str(self.wt)},
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        data = json.loads(proc.stdout)
        self._assert_contract_shape(data)
        self.assertTrue(data["handled"])
        self.assertEqual(data["tool"], "gate-run")
        self.assertEqual(len(data["failures"]), 2)
        files = {f["file"] for f in data["failures"]}
        self.assertEqual(
            files,
            {"fastest_ee/services/a/handler.py", "fastest_ee/ui/probes/canvas.mjs"},
        )

    def test_dom_webgl_probe_json_and_unrecognized_log(self) -> None:
        probe_json = self.wt / "probe.json"
        probe_json.write_text(
            json.dumps(
                {
                    "probe": "webgl",
                    "script": "fastest_ee/ui/probes/board_view.mjs",
                    "errors": [
                        {"message": "WebGL context lost", "line": 104},
                    ],
                }
            ),
            encoding="utf-8",
        )
        proc = run_adapter(
            "intel_logs_plugin.py",
            {"log_path": str(probe_json), "worktree_dir": str(self.wt)},
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        data = json.loads(proc.stdout)
        self._assert_contract_shape(data)
        self.assertTrue(data["handled"])
        self.assertEqual(data["tool"], "dom-webgl-probe")
        self.assertEqual(data["failures"][0]["file"], "fastest_ee/ui/probes/board_view.mjs")
        self.assertEqual(data["failures"][0]["line"], 104)

        plain_log = self.wt / "pytest.log"
        plain_log.write_text("1 passed in 0.12s\n", encoding="utf-8")
        proc2 = run_adapter(
            "intel_logs_plugin.py",
            {"log_path": str(plain_log), "worktree_dir": str(self.wt)},
        )
        self.assertEqual(proc2.returncode, 0, proc2.stderr)
        data2 = json.loads(proc2.stdout)
        self._assert_contract_shape(data2)
        self.assertFalse(data2["handled"])
        self.assertIsNone(data2["tool"])
        self.assertEqual(data2["failures"], [])


if __name__ == "__main__":
    unittest.main()
