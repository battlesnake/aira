package runner

import "slices"

// SessionTier is a session's admission tier (AIRA-381, five levels since
// AIRA-434). This file is the ONLY place a tier's name or its order is written:
// the queue order, the validator, the CLI enum and usage, the stored table's
// CHECK, the list line, the generated guide and `aira top` all derive from it.
//
// The value is the offset from the default, so the zero value is medium: a
// session with no mark (a missing map key) reads as medium, which is never
// stored.
type SessionTier int8

const (
	SessionTierHighest SessionTier = iota - 2
	SessionTierHigh
	SessionTierMedium
	SessionTierLow
	SessionTierLowest
)

// sessionTierNames is indexed by Rank, best first.
var sessionTierNames = [...]string{"highest", "high", "medium", "low", "lowest"}

// SessionTiers lists every tier, best first.
func SessionTiers() []SessionTier {
	tiers := make([]SessionTier, len(sessionTierNames))
	for rank := range tiers {
		tiers[rank] = SessionTierHighest + SessionTier(rank)
	}
	return tiers
}

// SessionTierNames is the name of every tier, best first.
func SessionTierNames() []string { return slices.Clone(sessionTierNames[:]) }

// MarkedSessionTierNames is the names that can be stored: every one but the
// default, best first.
func MarkedSessionTierNames() []string {
	return slices.Delete(SessionTierNames(), SessionTierMedium.Rank(), SessionTierMedium.Rank()+1)
}

// Rank is the tier's place in the evaluation order: 0 is considered first.
func (t SessionTier) Rank() int { return int(t - SessionTierHighest) }

func (t SessionTier) String() string { return sessionTierNames[t.Rank()] }

// ParseSessionTier reads a tier name, exactly as written in the list.
func ParseSessionTier(text string) (SessionTier, bool) {
	rank := slices.Index(sessionTierNames[:], text)
	if rank < 0 {
		return SessionTierMedium, false
	}
	return SessionTierHighest + SessionTier(rank), true
}

// Step is the tier delta places lower in the order (negative: higher), clamped
// to the ends of the list.
func (t SessionTier) Step(delta int) SessionTier {
	rank := max(0, min(t.Rank()+delta, len(sessionTierNames)-1))
	return SessionTierHighest + SessionTier(rank)
}
