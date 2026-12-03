package runner

import (
	"math"
	"testing"
)

func TestAutoMemoryCap(t *testing.T) {
	const MiB = int64(1 << 20)
	const GiB = int64(1 << 30)

	cases := []struct {
		name      string
		anon      int64
		cleanPeak int64
		want      int64
	}{
		{"zero anon", 0, 512 * MiB, 0},
		{"negative anon", -1, 512 * MiB, 0},
		{"tiny anon no peak hits 256M floor", 20 * MiB, 0, 256 * MiB},
		{"tiny anon small peak hits 256M floor", 29 * MiB, 160 * MiB, 256 * MiB},
		{"RANT-207 wall_golden.py 54M anon 277M peak", 54 * MiB, 277 * MiB, 277 * MiB},
		{"codex 110M anon 596M peak", 110 * MiB, 596 * MiB, 596 * MiB},
		{"streaming-IO 100M anon 16G peak bounded to anon+512M", 100 * MiB, 16 * GiB, 612 * MiB},
		{"large anon 3G peak 4G stays at 1.00x peak", 3 * GiB, 4 * GiB, 4 * GiB},
		{"large anon 3G peak 3.1G keeps 1.20x anon margin", 3 * GiB, 3*GiB + 100*MiB, GrowByAnonMargin(3 * GiB)},
		{"large anon 3G streaming 16G bounded to 2x anon", 3 * GiB, 16 * GiB, 6 * GiB},
		{"anon at max reserve clamps", MaxMemoryEstimateReserve, MaxMemoryEstimateReserve + 1, MaxMemoryEstimateReserve},
		{"anon near max reserve with huge peak no overflow", MaxMemoryEstimateReserve - 1, math.MaxInt64, MaxMemoryEstimateReserve},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := AutoMemoryCap(tc.anon, tc.cleanPeak)
			if got != tc.want {
				t.Fatalf("AutoMemoryCap(%d, %d) = %d, want %d", tc.anon, tc.cleanPeak, got, tc.want)
			}
			// Strict fixed-point property (AIRA-318 zero page-cache ratchet):
			// running again at cap=got where page cache fills memory.peak up to cap
			// must NEVER ratchet above got.
			if got > 0 {
				next := AutoMemoryCap(tc.anon, got)
				if next != got {
					t.Fatalf("AutoMemoryCap is not a fixed point: f(%d, %d)=%d, f(%d, %d)=%d",
						tc.anon, tc.cleanPeak, got, tc.anon, got, next)
				}
			}
		})
	}
}
