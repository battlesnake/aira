//go:build linux

package runner

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func TestFormatConfineWaitReasonCanonicalTokensAndFallbacks(t *testing.T) {
	for _, tc := range []struct {
		name string
		pos  confineQueuePosition
		want string
	}{
		{name: "ram", pos: confineQueuePosition{blockedBy: []string{ConfineBlockedRAM}, queued: 2}, want: "ram"},
		{name: "ram-ceiling-cut", pos: confineQueuePosition{blockedBy: []string{ConfineBlockedRAM, ConfineBlockedCeilingCut}, queued: 3}, want: "ram,ceiling-cut"},
		{name: "cpu", pos: confineQueuePosition{blockedBy: []string{ConfineBlockedCPU}, queued: 1}, want: "cpu"},
		{name: "vram", pos: confineQueuePosition{blockedBy: []string{ConfineBlockedVRAM}, queued: 1}, want: "vram"},
		{name: "head", pos: confineQueuePosition{blockedBy: []string{ConfineBlockedHead}, queued: 2}, want: "head"},
		{name: "exclusive-token", pos: confineQueuePosition{blockedBy: []string{ConfineBlockedExclusive}, queued: 1}, want: "exclusive"},
		{name: "restart-freeze", pos: confineQueuePosition{blockedBy: []string{ConfineBlockedRestartFreeze}, queued: 1}, want: "restart-freeze"},
		{name: "dedupe-and-filter-unknown", pos: confineQueuePosition{blockedBy: []string{ConfineBlockedRAM, "future-gate", ConfineBlockedRAM, ConfineBlockedCPU}}, want: "ram,cpu"},
		{name: "fallback-exclusive", pos: confineQueuePosition{exclusiveState: "draining", ceilingThrottled: true, queued: 2}, want: "exclusive"},
		{name: "fallback-ceiling-cut", pos: confineQueuePosition{ceilingThrottled: true, queued: 2}, want: "ceiling-cut"},
		{name: "fallback-queued", pos: confineQueuePosition{queued: 4}, want: "queued"},
		{name: "unknown-token-falls-back-to-queued", pos: confineQueuePosition{blockedBy: []string{"future-gate"}, queued: 2}, want: "queued"},
		{name: "empty-absence", pos: confineQueuePosition{}, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := formatConfineWaitReason(tc.pos)
			if got != tc.want {
				t.Fatalf("formatConfineWaitReason(%+v) = %q, want %q", tc.pos, got, tc.want)
			}
			if strings.HasPrefix(got, ", ") || strings.Contains(got, "booked") || strings.Contains(got, "MemAvailable") {
				t.Fatalf("wait_reason %q leaked prose", got)
			}
		})
	}
}

func TestConfineQueueNoteSeparatesStructuredWaitReasonFromProse(t *testing.T) {
	socket, _ := fakeConfineListDaemon(t, func(map[string]any) runnerAdmitResponseFrame {
		return confineListReply(t, &ConfineSliceReserve{
			GrantedEstablished: true, GrantedBytes: 35734 << 20, CeilingBytes: 37632 << 20, Jobs: 8,
			Queued: 11, QueuePosition: 8,
			CeilingMode: "enforce", CeilingState: "throttled", CeilingBasis: "system-pressure",
			MemAvailableBytes: 12000 << 20,
			BlockedBy:         []string{ConfineBlockedRAM, ConfineBlockedCeilingCut},
		})
	})
	request := ConfineRequest{AdmitSocketPath: socket, ScopeID: "CONFINE-job-5101-abc@session-a", Owner: "session-a"}
	deps := fillConfineDeps(confineDeps{})
	deps.queuePosition = confineQueuePositionFromDaemon
	note, reason, queued := confineQueueNote(context.Background(), deps, request, "/slice", 0, make(chan struct{}))
	if !queued {
		t.Fatal("expected queued=true")
	}
	if reason != "ram,ceiling-cut" {
		t.Fatalf("reason=%q, want ram,ceiling-cut", reason)
	}
	if !strings.HasPrefix(note, ", 8 of 11 queued, waiting for RAM: 35734M of 37632M booked") {
		t.Fatalf("prose note unexpectedly changed: %q", note)
	}
	if strings.Contains(reason, ",") && reason != "ram,ceiling-cut" {
		t.Fatalf("unexpected comma content in reason=%q", reason)
	}
	for _, prose := range []string{", ", "booked", "queued", "MemAvailable", "35734M", "37632M"} {
		if strings.Contains(reason, prose) {
			t.Fatalf("structured reason %q must not contain prose %q", reason, prose)
		}
	}
}

func TestConfineWithDepsAndShimRecordStructuredWaitReasonNotProse(t *testing.T) {
	probe := func(context.Context, ConfineRequest, string) (confineQueuePosition, bool) {
		return confineQueuePosition{
			position: 2, queued: 5,
			heldEstablished: true, heldBytes: 20 << 30, ceilingBytes: 30 << 30,
			ceilingThrottled: true, ceilingBasis: "system-pressure", memAvailable: 4 << 30,
			blockedBy: []string{ConfineBlockedRAM, ConfineBlockedCeilingCut},
		}, true
	}

	t.Run("real-path", func(t *testing.T) {
		scope := &deadlineConfineScope{}
		deps := deadlineConfineDeps(t, scope)
		deps.resolveMode = func() string { return ConfineModeReal }
		deps.writeScopeMemoryCap = func(Scope, int64, int64, bool) error { return nil }
		deps.admitWaitDiagInterval = 10 * time.Millisecond
		deps.queuePosition = probe
		deps.readUsage = func(string) cgroupUsage { return cgroupUsage{} }
		deps.admit = func(ctx context.Context, _ string, _ ConfineRequest, _ int64) (admissionResult, error) {
			time.Sleep(45 * time.Millisecond)
			return admissionResult{state: "waited", reserve: 64 << 20, basis: "estimate:max", release: io.NopCloser(nil)}, nil
		}
		var gotReport ConfineRunReport
		deps.reportRun = func(_ context.Context, _ ConfineRequest, rep ConfineRunReport) error {
			gotReport = rep
			return nil
		}
		res, err := confineWithDeps(context.Background(), ConfineRequest{
			Name: "wait-real", Owner: "s1", Slice: "/fake/finite.slice",
			Argv: []string{"true"}, Stderr: io.Discard,
		}, deps)
		if err != nil || res.Exit != 0 {
			t.Fatalf("confineWithDeps err=%v res=%+v", err, res)
		}
		if gotReport.WaitReason != "ram,ceiling-cut" {
			t.Fatalf("real WaitReason=%q, want ram,ceiling-cut", gotReport.WaitReason)
		}
	})

	t.Run("shim-path", func(t *testing.T) {
		deps := fillConfineDeps(confineDeps{})
		deps.resolveMode = func() string { return ConfineModeShim }
		deps.admitWaitDiagInterval = 10 * time.Millisecond
		deps.queuePosition = probe
		deps.start = func(c *confineCommand) error {
			c.cmd.Args[1] = "__confine-test-setup"
			return c.Start()
		}
		deps.admit = func(ctx context.Context, _ string, _ ConfineRequest, _ int64) (admissionResult, error) {
			time.Sleep(45 * time.Millisecond)
			return admissionResult{state: "waited", reserve: 64 << 20, basis: "estimate:max", release: io.NopCloser(nil)}, nil
		}
		var gotReport ConfineRunReport
		deps.reportRun = func(_ context.Context, _ ConfineRequest, rep ConfineRunReport) error {
			gotReport = rep
			return nil
		}
		res, err := confineWithDeps(context.Background(), ConfineRequest{
			Name: "wait-shim", Owner: "s1",
			Argv: []string{"true"}, Stderr: io.Discard,
		}, deps)
		if err != nil || res.Exit != 0 {
			t.Fatalf("shim confineWithDeps err=%v res=%+v", err, res)
		}
		if gotReport.WaitReason != "ram,ceiling-cut" {
			t.Fatalf("shim WaitReason=%q, want ram,ceiling-cut", gotReport.WaitReason)
		}
	})
}
