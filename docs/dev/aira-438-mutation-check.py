#!/usr/bin/env python3
"""AIRA-438 mutation check: each named mutation of the overbook rule must turn a named test red.

Reuses the runner and classifier of aira-350-mutation-check.py (RED, SURVIVED, INFRASTRUCTURE and the exit codes
are explained there). A point-in-time record of this build, not a standing gate. It edits the source in place and
restores it, so run it in a worktree nobody is building in:

    aira confine --name <unique> -- python3 docs/dev/aira-438-mutation-check.py [--output-dir DIR] [NAME...]
"""
import importlib.util
import pathlib
import sys

spec = importlib.util.spec_from_file_location("base", pathlib.Path(__file__).with_name("aira-350-mutation-check.py"))
base = importlib.util.module_from_spec(spec)
spec.loader.exec_module(base)

LANE, ADMIT, RESIZE = "internal/daemon/small_lane.go", "internal/daemon/admit.go", "internal/daemon/auto_resize.go"
WORKER, MANAGE, DUMP = "internal/daemon/worker_admit.go", "internal/daemon/confine_manage.go", "internal/daemon/ci_dump.go"
SERVER = "internal/daemon/server.go"
KEY = "internal/runner/command_key.go"
RCONF, QPOS, CONFLINUX = "internal/runner/confine.go", "internal/runner/confine_queue_position_linux.go", "internal/runner/confine_linux.go"

FIT = "	cpuFits := waiter.cpu == 0 || waiter.cpu <= cpuAvailable(cpuCeiling, queue.cpuOrdinary())\n"
ROOM = "s.laneCPUOverbookLimit()-max(queue.cpuOverbooked, queue.cpuOutstanding-cpuCeiling)"
TRY = "overbook := fit.ramFits && !fit.cpuFits && s.laneCPUOverbookFitsLocked(queue, waiter, cpuCeiling)"
MARK = "		waiter.cpuOverbooked = overbook // before the grant, whose re-derive counts it\n"
GRANT = "		s.grantWaiterLocked(queue, waiter, liveAnon)\n"
MEASURED = "	return waiter.shortMeasured &&\n"
APPLY = "	s.smallLaneCPUOverbook = laneCPUOverbook\n"


def d(*names):
    return ("./internal/daemon/", names)


POOL, STARVE = "TestLaneOverbookPoolIsBoundedInSlots", "TestLaneOverbookDoesNotStarveOrdinaryWaiters"
GATES, ELIGIBLE = "TestLaneOverbookPassesNoGate", "TestLaneOverbookEligibilityIsMeasured"
SHARED = "TestLaneOverbookIgnoresAHistoryOthersShare"
SERVE = ("TestServeAppliesParsedEnvSettings", "TestServeEnvSettingCoverageIsComplete")
REPORT, WALK = "TestLaneOverbookIsReported", "TestLaneOverbookDerivedProperty"

base.MUTATIONS = [
    ("fit-uses-every-slot", [(ADMIT, FIT, FIT.replace("cpuOrdinary()", "cpuOutstanding"))], d(STARVE)),
    ("probe-uses-every-slot", [(WORKER, "queue.cpuOrdinary()", "queue.cpuOutstanding")], d(STARVE)),
    ("zero-slot-job-blocked", [(ADMIT, FIT, FIT.replace("waiter.cpu == 0 || ", ""))], d("TestZeroSlotJobIsNeverBlockedByCPU")),
    ("gate-drops-the-excess", [(LANE, ROOM, "s.laneCPUOverbookLimit()-queue.cpuOverbooked")], d("TestLaneOverbookBoundSurvivesARestart")),
    ("gate-drops-the-pool", [(LANE, ROOM, "s.laneCPUOverbookLimit()-max(0, queue.cpuOutstanding-cpuCeiling)")], d(POOL)),
    ("gate-off-by-one", [(LANE, ROOM, ROOM + "+1")], d(POOL)),
    ("gate-counts-jobs", [(LANE, "		waiter.cpu <= " + ROOM, "		1 <= " + ROOM)], d(POOL, WALK)),
    ("eligible-without-history", [(LANE, MEASURED, "	return (waiter.shortMeasured || waiter.fastClass == fastProvisional) &&\n")], d(ELIGIBLE)),
    ("eligible-by-a-declared-timeout", [(LANE, MEASURED, "	return waiter.fastClass == fastProven &&\n")], d(ELIGIBLE)),
    ("eligible-by-the-command-key", [(ADMIT, "measuredShort(request.stats) &&", "measuredShort(fastStats) &&")], d(ELIGIBLE, "TestLaneOverbookReadsItsOwnRunsOnly")),
    ("eligible-by-a-redacted-history", [(ADMIT, " && !runner.SignatureHidesAValue(request.signature)", "")], d(SHARED)),
    ("url-login-mark-not-looked-for", [(KEY, " || strings.Contains(signature, redactedUserinfo)", "")], d(SHARED)),
    ("overbook-without-ram", [(LANE, TRY, TRY.replace("fit.ramFits && ", ""))], d(GATES)),
    ("mark-after-the-grant", [(LANE, MARK + GRANT, GRANT + MARK)], d(POOL)),
    ("mark-every-lane-grant", [(LANE, MARK, "		waiter.cpuOverbooked = true\n")], d("TestLaneOverbookUsesAnOrdinarySlotFirst")),
    ("pool-not-re-derived", [(ADMIT, "	queue.cpuOverbooked = overbooked\n", "	queue.cpuOverbooked = max(queue.cpuOverbooked, overbooked)\n")], d("TestLaneOverbookPlaceIsReturnedOnEveryExit", POOL)),
    ("auto-resize-not-exempt", [(RESIZE, "waiter.exclusive || waiter.cpuOverbooked", "waiter.exclusive")], d("TestLaneOverbookAndAutoResize")),
    ("limit-ignores-ci-and-the-lane-switch", [(LANE, "	if !s.smallLaneOn() {\n		return 0\n	}\n", "")], d("TestLaneOverbookOff")),
    ("default-ignores-the-ceiling", [(LANE, "max(1, cpuCeiling/8)", "4")], d("TestLaneCPUOverbookFromEnv")),
    ("switch-parsed-and-dropped", [(SERVER, APPLY, "	_ = laneCPUOverbook\n")], d(*SERVE)),
    ("switch-replaced-by-the-default", [(SERVER, APPLY, "	_ = laneCPUOverbook\n	s.smallLaneCPUOverbook = max(1, s.cpuCeiling()/8)\n")], d(*SERVE)),
    ("re-declare-lifts-the-pool", [(ADMIT, "if !existing.cpuOverbooked {", "if true {")], d("TestLaneOverbookedLeaseReDeclare")),
    ("list-mark-dropped", [(MANAGE, "		runner.ApplyConfineScopeCPUOverbooked(result.Scopes, snapshot.scopeCPUOverbooked)\n", "")], d(REPORT)),
    ("top-mark-dropped", [("cmd/aira/tui_top.go", '		cell += " overbook"\n', "")], ("./cmd/aira/", ("TestTopReservationCellMarksASmallLease",))),
    ("alloc-footer-clause-dropped", [("cmd/aira/tui_top_alloc.go", "reserve.CPUOverbookedCores > 0", "false")], ("./cmd/aira/", ("TestAllocFooterNamesTheExtraSlots",))),
    ("guidance-drops-the-own-runs-rule", [("internal/core/skill.go", " Only recorded runs of this exact command line in this repository count, not its command family's, and a run that fails is normally not recorded; every", " Every")], ("./cmd/aira/", ("TestConfineSmallLaneGuidanceIsOnEveryFace",))),
    ("dump-pool-dropped", [(DUMP, "row.CPUOverbookedCores = queue.cpuOutstanding, queue.cpuOverbooked", "row.CPUOverbookedCores = queue.cpuOutstanding, 0")], d(REPORT)),
    ("grant-flag-dropped", [(ADMIT, "		CPUOverbooked:             waiter.cpuOverbooked,\n", "")], d("TestLaneOverbookConcurrentAdmits")),
    ("trailer-facet-dropped", [(RCONF, '		line += " slot=overbooked"\n', "")], ("./internal/runner/", ("TestConfineTrailerNamesAnOverbookedSlot",))),
    ("status-mark-dropped", [(CONFLINUX, "	result.Status.CPUOverbooked = admission.cpuOverbooked\n", "")], ("./internal/runner/", ("TestConfineTrailerNamesAnOverbookedSlot",))),
    ("wait-line-excess-dropped", [(QPOS, " + confineCPUExcessNote(position)", "")], ("./internal/runner/", ("TestConfineWaitLineExplainsSlotsOverTheCeiling",))),
]

if __name__ == "__main__":
    sys.exit(base.main(sys.argv[1:]))
