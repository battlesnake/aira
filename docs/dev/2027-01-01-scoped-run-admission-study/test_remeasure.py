#!/usr/bin/env python3
"""Regression test for remeasure.py's re-book count (round-1 review of AIRA-449): 10 jobs
admitted at 0 slots, all 10 rebound, 8 of them later downgraded again; the documented rule
("jobs admitted at 0 slots booked again") counts all 10.

usage: python3 -I test_remeasure.py
"""
import os
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import remeasure  # noqa: E402


class RebookedScopes(unittest.TestCase):
    def test_a_later_downgrade_does_not_undo_a_rebook(self):
        t0 = 1_000_000_000_000
        zero, lines = [], []
        for i in range(10):
            scope = "CONFINE-z%d-%d-x" % (i, 100 + i)
            zero.append(scope)
            start = t0 + i * 1000
            lines.append("%.3f host aira daemon: auto-resize: cpu-rebound scope=%s old_cpu=0 new_cpu=1 cpu_rate=0.400"
                         % ((start + 60000) / 1000.0, scope))
            if i < 8:
                lines.append("%.3f host aira daemon: auto-resize: cpu-downgrade scope=%s old_cpu=1 new_cpu=0 cpu_rate=0.010"
                             % ((start + 400000) / 1000.0, scope))
        zero.append("CONFINE-idle-1-x")  # admitted at 0, never rebounded
        lines.append("%.3f host aira daemon: auto-resize: cpu-rebound scope=CONFINE-early-1-x old_cpu=0 new_cpu=1 cpu_rate=0.400"
                     % ((t0 - 1000) / 1000.0))
        zero.append("CONFINE-early-1-x")  # rebounded before the window only
        got = remeasure.rebooked_scopes(zero, lines, t0)
        self.assertEqual(sorted(got), sorted(zero[:10]))


if __name__ == "__main__":
    unittest.main()
