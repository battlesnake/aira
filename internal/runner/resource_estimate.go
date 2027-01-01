package runner

import (
	"errors"
	"fmt"
	"strings"
)

const MaxMemoryEstimateReserve int64 = 1 << 50

const (
	memoryEstimateMinSamples    = 3
	memoryEstimateSafetyPct     = int64(15)
	memoryEstimateAnonSafetyPct = int64(20)
	minAnonEstimateReserve      = int64(64 << 20)
	minAutoScopeCap             = int64(256 << 20)
	autoScopeCapFileSlack       = int64(512 << 20)
)

// SliceFittedReserve is the largest reserve a slice whose admission ceiling is
// `ceiling` can actually GRANT one job, and it is the ONE quantity AIRA-153 uses
// wherever the daemon sizes a value for itself against that ceiling.
//
// The quantity is the INVERSE of the estimator's own growth margin: the largest
// figure that, grown by memoryEstimateSafetyPct the way every history-derived
// estimate here is, still fits inside `ceiling`. So no new constant enters the
// codebase, and the number means something already meant elsewhere.
//
// It must be strictly BELOW the ceiling and it must never degenerate to zero,
// for one reason each:
//   - the ceiling is the largest ADMISSIBLE reserve, not the largest GRANTABLE
//     one. A reserve equal to it is granted only while the slice's own charge
//     sits inside a narrow residual band (AIRA-150), which on a slice the
//     request entered empty is byte-exact zero. Sizing TO the ceiling — which
//     is what the OOM clamp used to do — is the wedge, not the fix.
//   - a margin expressed in the configurable headroom terms is zero whenever
//     those are configured to zero, which is a margin only by luck.
//
// A proportional margin has neither failure: it is ~13.04% of the ceiling on a
// 1 GiB fixture slice and on a 64 GiB production slice alike.
//
// Returns 0 — "this slice cannot grant a viable reserve at all" — when:
//   - `ceiling <= 0`, which is what subtractFloor yields for a slice smaller
//     than its own headroom;
//   - the fitted value would be below MinPinnedScopeCap. That is the DEGENERATE
//     case, and the honest answer there is the existing terminal
//     E_ADMIT_TOO_LARGE naming `required` and `cap_minus_headroom`, not a
//     sub-megabyte memory.max that would instant-OOM the job on placement —
//     the exact hazard workerAdmitEstimatedBytesMin was minted for.
//
// Callers apply their own trigger: a PRIOR is fitted only when it is at or over
// the ceiling; the OOM clamp fires only where AIRA-151 already said it should.
//
// covers: AIRA-153 §3.2
func SliceFittedReserve(ceiling int64) int64 {
	if ceiling <= 0 {
		return 0
	}
	// Overflow-free exact floor of ceiling*100/(100+pct): writing it as one
	// multiply would overflow int64 above ~92 PiB of ceiling, and a wrapped
	// negative here would silently size every value to nonsense. The identity
	// c = 115q + r  =>  floor(100c/115) = 100q + floor(100r/115) is exact.
	const scale = 100 + memoryEstimateSafetyPct
	fitted := ceiling/scale*100 + ceiling%scale*100/scale
	if fitted < MinPinnedScopeCap {
		return 0
	}
	return fitted
}

// AitestParentSignaturePrefix namespaces the resource signature of a
// --delegate-ram PARENT scope (§16.1/P2-2). Since S2a the parent holds only the
// supervisor and framework overhead — its workers are first-class sibling scopes
// under the slice, each with its own reserve — so the parent's admission
// estimate and recorded peak-RSS must key on a signature DISTINCT from the same
// argv run WITHOUT --delegate-ram. Without this, the whole-subtree peak history
// of a plain run (or a pre-S2a delegate run) would size the fresh, small parent
// scope and refuse it, or over-book the slice. The trailing NUL keeps it in the
// same alphabet as the NUL-joined argv it prefixes, and no real effective argv
// can begin with this literal followed by a NUL, so the two namespaces never
// collide.
const AitestParentSignaturePrefix = "aitest-parent\x00"

// ResourceSignature is the effective launch argv, redacted and joined without
// lossy shell rendering. It is kept beside the estimator so launch faces share one
// signature implementation. The peak history stores it for weeks, hence the
// redaction (AIRA-418); two commands that differ only in a redacted value share
// one history (SignatureHidesAValue).
func ResourceSignature(_, _, argv []string) (string, error) {
	if len(argv) == 0 || argv[0] == "" {
		return "", errors.New("empty argv")
	}
	return strings.Join(RedactArgv(argv), "\x00"), nil
}

// NormalizedResourceCommandKey computes the worktree- and flag-agnostic command
// family key used for cold-start estimator fallback (env/nohup/timeout prefixes
// and leading directory/worktree paths stripped via NormaliseCommandKey). When
// delegateRAM is true, the key is namespaced with AitestParentSignaturePrefix
// so a --delegate-ram parent scope never inherits whole-job peak history.
func NormalizedResourceCommandKey(argv []string, delegateRAM bool) string {
	key, source := NormaliseCommandKey(argv)
	key = strings.TrimSpace(key)
	if key == "" || key == "unknown" {
		return ""
	}
	if source == CommandKeyProgram && isGenericShellOrInterpreter(key) {
		return ""
	}
	if delegateRAM && !strings.HasPrefix(key, AitestParentSignaturePrefix) {
		return AitestParentSignaturePrefix + key
	}
	return key
}

// ConfineHistoryKeys returns the two keys a confined job is admitted under and its
// run is recorded under: its exact signature and its command-key family. Both the
// real and the ci-shim launch paths take them from here.
func ConfineHistoryKeys(request ConfineRequest) (signature, commandKey string) {
	signature = request.ResourceSignature
	if signature == "" {
		if computed, err := ResourceSignature(nil, nil, request.Argv); err == nil {
			signature = computed
		}
	}
	// §16.1/P2-2: a --delegate-ram parent scope is admitted and recorded against a
	// namespaced signature so its small supervisor+framework footprint never
	// collides with the whole-job history of the same argv run without
	// --delegate-ram. Guarded on a non-empty signature: an unresolved argv has no
	// per-command history to namespace, and bare-prefixing "" would instead pool
	// every such run under one key.
	if request.DelegateRAM && signature != "" {
		signature = AitestParentSignaturePrefix + signature
	}
	commandKey = strings.TrimSpace(request.CommandKey)
	if commandKey == "" {
		commandKey = NormalizedResourceCommandKey(request.Argv, request.DelegateRAM)
	} else if request.DelegateRAM && !strings.HasPrefix(commandKey, AitestParentSignaturePrefix) {
		commandKey = AitestParentSignaturePrefix + commandKey
	}
	return signature, commandKey
}

// EstimateMemoryReserveWithFallback runs EstimateMemoryReserve on exact
// signature history first, falling back to normalized command-key history when
// exact history has insufficient samples so fresh worktrees and flag variants
// inherit same-repo sizing instead of hitting the 1 GiB cold-start default.
func EstimateMemoryReserveWithFallback(exact, normalized PeakRSSStats, headroom int64) (reserve int64, override bool, basis string) {
	if reserve, override, basis = EstimateMemoryReserve(exact, headroom); override {
		return reserve, true, basis
	}
	if fbReserve, fbOK, fbBasis := EstimateMemoryReserve(normalized, headroom); fbOK {
		return fbReserve, true, strings.Replace(fbBasis, "estimate:", "estimate:family:", 1)
	}
	return reserve, false, basis
}

// GrowByEstimatorMargin applies the ONE growth margin this codebase sizes
// anything by (memoryEstimateSafetyPct), so a figure derived anywhere else can
// never drift from the one admission itself uses. SliceFittedReserve is its
// exact inverse; EstimateMemoryReserve below is its principal caller.
//
// It exists because AIRA-180's recommendation surface must be able to grow an
// observed peak into a suggested budget in the one case the ESTIMATOR itself
// declines: a single recorded OOM is enough evidence to say "this budget is too
// small" while still being too little evidence to size live admission from.
// Reusing the constant rather than restating it is what keeps the recommended
// figure and the automatic estimate commensurable.
//
// Returns 0 for a non-positive peak (there is nothing to grow) and clamps to
// MaxMemoryEstimateReserve, matching EstimateMemoryReserve's own ceiling.
//
// covers: AIRA-180 §5s.3
func GrowByEstimatorMargin(peak int64) int64 {
	if peak <= 0 {
		return 0
	}
	if peak > MaxMemoryEstimateReserve {
		return MaxMemoryEstimateReserve
	}
	grown := peak + peak*memoryEstimateSafetyPct/100
	if grown > MaxMemoryEstimateReserve || grown < peak {
		return MaxMemoryEstimateReserve
	}
	return grown
}

// GrowByAnonMargin applies the 1.20x anonymous-memory margin (with a 64 MiB
// floor) used when live memory.stat anon+shmem+slab_unreclaimable was sampled
// (AIRA-384 §3.2). Returns 0 for non-positive anon and clamps to
// MaxMemoryEstimateReserve.
func GrowByAnonMargin(anon int64) int64 {
	if anon <= 0 {
		return 0
	}
	if anon > MaxMemoryEstimateReserve {
		return MaxMemoryEstimateReserve
	}
	grown := anon + anon*memoryEstimateAnonSafetyPct/100
	if grown > MaxMemoryEstimateReserve || grown < anon {
		return MaxMemoryEstimateReserve
	}
	if grown < minAnonEstimateReserve {
		return minAnonEstimateReserve
	}
	return grown
}

// AutoMemoryCap computes the hard cgroup memory.max cap for an anon-measured
// clean sample without ratcheting page cache (RANT-207):
//
//	autoCap = max(256 MiB, GrowByAnonMargin(anon), min(cleanPeak, max(2*anon, anon + 512 MiB)))
//
// Because cleanPeak enters at 1.00x (no growth multiplier), autoCap is a strict
// fixed point for file-backed/page-cache working sets (preserving AIRA-318)
// while bounding runaway streaming-I/O page cache to max(2*anon, anon+512 MiB).
// Admission booking stays derived separately from MaxCleanAnonPeak. Returns 0
// for non-positive anon and clamps to MaxMemoryEstimateReserve.
func AutoMemoryCap(anon, cleanPeak int64) int64 {
	if anon <= 0 {
		return 0
	}
	if anon >= MaxMemoryEstimateReserve {
		return MaxMemoryEstimateReserve
	}
	capBytes := GrowByAnonMargin(anon)
	if capBytes < minAutoScopeCap {
		capBytes = minAutoScopeCap
	}
	if cleanPeak > 0 {
		// Overflow-free because anon < MaxMemoryEstimateReserve (1<<50) << math.MaxInt64/2.
		fileBound := anon + autoScopeCapFileSlack
		if doubled := 2 * anon; doubled > fileBound {
			fileBound = doubled
		}
		boundedPeak := cleanPeak
		if boundedPeak > fileBound {
			boundedPeak = fileBound
		}
		if boundedPeak > capBytes {
			capBytes = boundedPeak
		}
	}
	if capBytes > MaxMemoryEstimateReserve {
		return MaxMemoryEstimateReserve
	}
	return capBytes
}

// EstimateMemoryReserve is the #50 conservative peak-RSS estimator. override
// is false when callers must retain their fixed fallback headroom.
func EstimateMemoryReserve(stats PeakRSSStats, headroom int64) (reserve int64, override bool, basis string) {
	if stats.SampleCount < memoryEstimateMinSamples {
		switch {
		case stats.TotalCount == 0:
			return 0, false, "fallback:no-history"
		case stats.SampleCount == 0:
			return 0, false, "fallback:capture-unavailable"
		default:
			return 0, false, fmt.Sprintf("fallback:insufficient-samples:n=%d", stats.SampleCount)
		}
	}
	if stats.EffectiveCleanReserve > 0 && (stats.CleanAnonSampleCount > 0 || stats.CleanCapClamped || stats.EffectiveCleanUsedAnon) {
		reserve = stats.EffectiveCleanReserve
		cleanPeak := stats.EffectiveCleanPeak
		if cleanPeak <= 0 {
			if stats.EffectiveCleanUsedAnon {
				cleanPeak = stats.MaxCleanAnonPeak
			} else {
				cleanPeak = stats.MaxCleanPeak
				if cleanPeak <= 0 {
					cleanPeak = stats.PeakMax
				}
			}
		}
		capped := false
		if stats.EffectiveCleanUsedAnon {
			if cleanPeak > MaxMemoryEstimateReserve || (reserve >= MaxMemoryEstimateReserve && cleanPeak+cleanPeak*memoryEstimateAnonSafetyPct/100 > MaxMemoryEstimateReserve) {
				reserve, capped = MaxMemoryEstimateReserve, true
			}
		} else {
			if cleanPeak > MaxMemoryEstimateReserve || (reserve >= MaxMemoryEstimateReserve && cleanPeak+cleanPeak*memoryEstimateSafetyPct/100 > MaxMemoryEstimateReserve) {
				reserve, capped = MaxMemoryEstimateReserve, true
			}
		}
		if stats.OOMCount > 0 {
			cleanReserve := reserve
			oomReserve := GrowByEstimatorMargin(stats.MaxOOMPeak)
			if oomReserve > reserve {
				reserve = oomReserve
			}
			if headroom > reserve {
				reserve = headroom
			}
			if stats.EffectiveCleanUsedAnon && cleanReserve >= oomReserve {
				basis = fmt.Sprintf("estimate:oom:anon-max=%d,n=%d,oom=%d,f=120", cleanPeak, stats.SampleCount, stats.OOMCount)
			} else {
				peakForBasis := stats.PeakMax
				if !stats.EffectiveCleanUsedAnon && cleanReserve >= oomReserve && cleanPeak > 0 {
					peakForBasis = cleanPeak
				}
				basis = fmt.Sprintf("estimate:oom:max=%d,n=%d,oom=%d,f=115", peakForBasis, stats.SampleCount, stats.OOMCount)
			}
		} else if capped {
			basis = "estimate:capped"
		} else if stats.EffectiveCleanUsedAnon {
			basis = fmt.Sprintf("estimate:anon:max=%d,n=%d,f=120", cleanPeak, stats.SampleCount)
			if stats.CleanCapClamped {
				basis += ",cap-clamped"
			}
		} else {
			basis = fmt.Sprintf("estimate:max=%d,n=%d,f=115", cleanPeak, stats.SampleCount)
			if stats.CleanCapClamped {
				basis += ",cap-clamped"
			}
		}
		if reserve > MaxMemoryEstimateReserve {
			reserve = MaxMemoryEstimateReserve
		}
		if reserve <= 0 {
			return 0, false, "fallback:malformed"
		}
		return reserve, true, basis
	}
	peak := stats.PeakMax
	if peak <= 0 {
		return 0, false, "fallback:malformed"
	}
	capped := false
	if peak > MaxMemoryEstimateReserve {
		reserve, capped = MaxMemoryEstimateReserve, true
	} else {
		reserve = peak + peak*memoryEstimateSafetyPct/100
		if reserve > MaxMemoryEstimateReserve {
			reserve, capped = MaxMemoryEstimateReserve, true
		}
	}
	if stats.OOMCount > 0 {
		if headroom > reserve {
			reserve = headroom
		}
		basis = fmt.Sprintf("estimate:oom:max=%d,n=%d,oom=%d,f=115", peak, stats.SampleCount, stats.OOMCount)
	} else if capped {
		basis = "estimate:capped"
	} else {
		basis = fmt.Sprintf("estimate:max=%d,n=%d,f=115", peak, stats.SampleCount)
	}
	if reserve > MaxMemoryEstimateReserve {
		reserve = MaxMemoryEstimateReserve
	}
	if reserve <= 0 {
		return 0, false, "fallback:malformed"
	}
	return reserve, true, basis
}
