//go:build linux

package runner

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

// verifies: AIRA-438 — the wait line says why more CPU slots are booked than the ceiling:
// short jobs on extra slots, ordinary leases past it, or both; and nothing when neither.
func TestConfineWaitLineExplainsSlotsOverTheCeiling(t *testing.T) {
	const kept = ", over the ceiling: a job kept across a daemon restart or resumed from idle is never refused its slots"
	for _, test := range []struct {
		booked, overbooked int64
		want               string
	}{
		{32, 0, "32 of 32 booked"},
		{36, 4, "36 of 32 booked, 4 of them by short jobs on extra slots (limit 4)"},
		{34, 0, "34 of 32 booked" + kept},
		{37, 4, "37 of 32 booked, 4 of them by short jobs on extra slots (limit 4)" + kept},
	} {
		reserve := diagReserve(2, ConfineBlockedCPU)
		reserve.CPUOutstandingCores, reserve.CPUOverbookedCores, reserve.LaneCPUOverbookLimit = test.booked, test.overbooked, 4
		if note := queueNoteFor(t, 0, reserve); !strings.Contains(note, "waiting for CPU slots: "+test.want+" (an admission count, not CPU load)") {
			t.Errorf("T=%d P=%d: note=%q, want %q", test.booked, test.overbooked, note, test.want)
		}
	}
}

// verifies: AIRA-438 — the grant's cpu_overbooked reaches the admission result, and the
// trailer names it for such a job only.
func TestConfineTrailerNamesAnOverbookedSlot(t *testing.T) {
	for _, overbooked := range []bool{true, false} {
		socket := filepath.Join(t.TempDir(), "d.sock")
		listener, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			var request runnerAdmitRequestFrame
			if readRunnerAdmitFrame(conn, &request) != nil {
				return
			}
			grant, _ := json.Marshal(runnerAdmitGrant{State: "immediate", Reserve: 64 << 20, Cpu: 1, Basis: "estimate:max", CPUOverbooked: overbooked})
			_ = writeRunnerAdmitFrame(conn, runnerAdmitResponseFrame{OK: true, Code: "OK", Data: grant})
			var drain [1]byte
			_, _ = conn.Read(drain[:])
		}()
		r := &Runner{memorySlice: "/sys/fs/cgroup/aira.slice", memoryReserve: 64 << 20, admitSocketPath: socket, clock: systemClock{}}
		result, err := r.admit(context.Background(), Request{Argv: []string{"true"}})
		if err != nil {
			t.Fatal(err)
		}
		result.releaseAdmission()
		_ = listener.Close()
		if result.cpuOverbooked != overbooked {
			t.Errorf("cpuOverbooked=%v, want %v", result.cpuOverbooked, overbooked)
		}
		line := formatConfineTrailerLine(ConfineStatus{Slice: "aira.slice", AdmissionState: result.state, CPUOverbooked: result.cpuOverbooked})
		if strings.Contains(line, " admission=immediate slot=overbooked scope=") != overbooked {
			t.Errorf("overbooked=%v: trailer %q", overbooked, line)
		}
	}
}
