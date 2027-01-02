package daemon

import (
	"context"
	"testing"
	"time"

	"aira/internal/runner"
	"aira/internal/store"
)

// labelDecisions is every admission decision a history can move, for one launch.
type labelDecisions struct {
	cpu, reserve, charge int64
	basis                string
	fastClass            admitFastClass
	overbooked, granted  bool
}

// admitLaunch sends one launch through the keys the runner derives from its command line, the
// real history read, CPU and reserve resolution and the real enqueue, with all 32 CPU
// slots booked, and runs one pass.
func admitLaunch(t *testing.T, history *Server, now *time.Time, launch runner.ConfineRequest) labelDecisions {
	t.Helper()
	server := overbookServer(t, now)
	server.db = history.db
	server.admitManualEvaluation = true
	registerAdmitQueue(server, queueOf(server, slotLeases(32)...))
	signature, key := runner.ConfineHistoryKeys(launch.Argv, launch.DelegateRAM)
	request := asHolder(estimateRequest("job", 4244, signature, key))
	server.populateAdmitPeakStats(&request)
	if !request.statsAttempted || request.statsErr != nil {
		t.Fatalf("the history was not read: %v", request.statsErr)
	}
	request.cpu, request.baseCPU = server.resolveAdmitCPU(request, request.stats)
	reserve, basis := server.resolveAdmitReserve(request, subtractFloor(laneE, server.admitSliceHeadroom(1)))
	queue, job, _, err := server.enqueueResolvedConfineAdmit("/slice", reserve, basis, laneE, request)
	if err != nil {
		t.Fatal(err)
	}
	server.evaluateAdmitQueue(queue)
	return labelDecisions{cpu: job.cpu, reserve: job.reserve, charge: job.charge, basis: basis,
		fastClass: job.fastClass, overbooked: job.cpuOverbooked, granted: job.state == admitGranted}
}

// recordLaunchRuns records n clean runs of a launch under the keys the runner records it
// with: 30 s of wall, 1 ms of CPU, 50M peak.
func recordLaunchRuns(t *testing.T, history *Server, launch runner.ConfineRequest, n int) {
	t.Helper()
	signature, key := runner.ConfineHistoryKeys(launch.Argv, launch.DelegateRAM)
	for i := 0; i < n; i++ {
		peak, wall, cpu := int64(50*mib), int64(30_000), int64(1_000)
		if err := history.db.RecordConfinePeak(context.Background(), store.ResourcePeakObservation{
			Kind: store.ResourcePeakKindConfine, Signature: signature, CommandKey: key, Peak: &peak, AnonPeak: &peak,
			WallMS: &wall, CPUUS: &cpu, Repo: "aaaaaaaaaaaaaaaa", At: time.Unix(int64(1000+i), 0),
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// verifies: AIRA-447 — a --label decides nothing at admission. Through the real history
// store, three idle runs labelled `idle` once let a never-run `make -j16 all --label idle`
// book 0 CPU slots and start at 32 of 32, with the idle runs' small memory reserve and the
// lane's proven-short class. Every row's labelled launch must be admitted exactly as the
// same command line without the label: no fewer CPU slots, no smaller reserve or booking,
// no lane class or overbook the command line alone does not earn. The keys come from
// runner.ConfineHistoryKeys, which takes only the command line; that both launch paths hand
// admission exactly those keys with the label set is pinned in internal/runner
// (TestAnonSamplerIgnoresPostExitZero..., TestShimConfineAdmitsUnderTheCommandLineKeysNotTheLabel).
func TestALabelDecidesNothingAtAdmission(t *testing.T) {
	idle := runner.ConfineRequest{Argv: []string{"sleep", "30"}, Label: "idle"}
	for _, test := range []struct {
		name   string
		seeded runner.ConfineRequest
		launch runner.ConfineRequest
	}{
		{"idle runs under the same label", idle, runner.ConfineRequest{Argv: []string{"make", "-j16", "all"}, Label: "idle"}},
		{"a label naming another command's key", runner.ConfineRequest{Argv: []string{"git", "status"}},
			runner.ConfineRequest{Argv: []string{"./never-seen", "--all"}, Label: "git status"}},
		{"a label on a generic shell", idle, runner.ConfineRequest{Argv: []string{"bash", "-c", "make -j16 all"}, Label: "idle"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(447000, 0)
			history, _ := estimateServer(t, &now)
			recordLaunchRuns(t, history, test.seeded, 3)
			unlabelled := test.launch
			unlabelled.Label = ""
			alone := admitLaunch(t, history, &now, unlabelled)
			labelled := admitLaunch(t, history, &now, test.launch)
			if labelled != alone {
				t.Fatalf("the label changed admission:\n labelled  %+v\n no label  %+v", labelled, alone)
			}
			if labelled.cpu < 1 || labelled.granted || labelled.overbooked || labelled.fastClass == fastProven {
				t.Fatalf("a never-run command line was admitted on borrowed runs: %+v", labelled)
			}
		})
	}
	// Control: the seeded runs are evidence enough to move every decision above, for a
	// command line of their own program, so no row passes for want of a strong history.
	t.Run("control: the program's own family", func(t *testing.T) {
		now := time.Unix(447000, 0)
		history, _ := estimateServer(t, &now)
		recordLaunchRuns(t, history, runner.ConfineRequest{Argv: []string{"sleep", "30"}}, 3)
		got := admitLaunch(t, history, &now, runner.ConfineRequest{Argv: []string{"sleep", "31"}})
		if got.cpu != 0 || !got.granted || got.fastClass != fastProven || got.basis == "" || got.reserve >= gib {
			t.Fatalf("the family did not inform its own program: %+v", got)
		}
	})
}
