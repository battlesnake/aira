// Package runner implements machine-local cgroup confinement and admission.
// Faces (CLI and MCP) deliberately do not live here.
package runner

import (
	"context"
	"fmt"
	"io"
	"time"
)

type ScopeIntegrity string

const (
	ScopeContained ScopeIntegrity = "contained"
	// ScopeIntact is a synonym for ScopeContained (leader-only scope verified empty at teardown).
	ScopeIntact ScopeIntegrity = ScopeContained
	// ScopeUnverified means placement was proven but the available observations
	// cannot attest descendant containment. It is not evidence of migration,
	// and it is deliberately not positive containment.
	ScopeUnverified        ScopeIntegrity = "unverified"
	ScopeHandoffUnverified ScopeIntegrity = "handoff-unverified"
	ScopeMigrated          ScopeIntegrity = "migrated"
	ScopeDescendantKilled  ScopeIntegrity = "descendant-killed"
	ScopeDescendantEscaped ScopeIntegrity = "descendant-escaped"
)

// EscapedOrUnplaced reports whether the scope witnessed process migration/escape
// or failed initial placement verification (AIRA-225). Such scopes never write
// usage samples into confine_peak_history.
func (s ScopeIntegrity) EscapedOrUnplaced() bool {
	switch s {
	case ScopeMigrated, ScopeDescendantEscaped, ScopeHandoffUnverified:
		return true
	default:
		return false
	}
}

type PIDIdentity struct {
	PID       int    `json:"pid,omitempty"`
	StartTick uint64 `json:"start_tick,omitempty"`
	BootID    string `json:"boot_id,omitempty"`
}

// DescendantEscapeEvidence records the exact live process identity and foreign
// cgroup that completed a witnessed escape proof. It describes an observation,
// not who moved the process or how it was moved.
type DescendantEscapeEvidence struct {
	PIDIdentity PIDIdentity `json:"pid_identity"`
	Cgroup      string      `json:"cgroup"`
}

type EnvEntry struct {
	Key   []byte
	Value []byte
}

type Request struct {
	Argv                  []string      `json:"argv"`
	NoAdmit               bool          // bypass the configured memory-admission gate
	ResourceSignature     string        `json:"resource_signature,omitempty"`
	CommandKey            string        `json:"command_key,omitempty"`
	MemoryReserveOverride *int64        `json:"memory_reserve_override,omitempty"`
	MemoryReserveBasis    string        `json:"memory_reserve_basis,omitempty"`
	MemoryReservePinned   bool          `json:"memory_reserve_pinned,omitempty"`
	DaemonEstimateMemory  bool          `json:"daemon_estimate_memory,omitempty"`
	DelegateRAM           bool          `json:"delegate_ram,omitempty"`
	ScopeMemoryMax        int64         `json:"scope_memory_max,omitempty"`
	ScopeMemoryHigh       int64         `json:"scope_memory_high,omitempty"`
	VRAMBytes             int64         `json:"vram_bytes,omitempty"` // AIRA-268: declared GPU VRAM, 0 = not a GPU job
	ConfineScopeID        string        `json:"confine_scope_id,omitempty"`
	ConfineName           string        `json:"confine_name,omitempty"`
	ConfineOwner          string        `json:"confine_owner,omitempty"`
	Exclusive             bool          `json:"exclusive,omitempty"`
	ExclusiveHolder       string        `json:"exclusive_holder,omitempty"`
	HighPriority          bool          `json:"high_priority,omitempty"`
	ParentScopeID         string        `json:"parent_scope_id,omitempty"`
	Discountable          bool          `json:"discountable,omitempty"`
	ExclusiveReason       string        `json:"exclusive_reason,omitempty"`
	Service               bool          `json:"service,omitempty"`
	AllowServices         bool          `json:"allow_services,omitempty"`
	Repo                  string        `json:"repo,omitempty"`
	Cwd                   string        `json:"cwd,omitempty"`
	CPUs                  int64         `json:"cpus,omitempty"`
	CPUSet                bool          `json:"cpu_set,omitempty"`
	Timeout               time.Duration `json:"timeout,omitempty"`
}

// PeakRSSStats is the domain-free aggregate used by clients to estimate a
// command signature's admission reserve.
type PeakRSSStats struct {
	TotalCount             int
	SampleCount            int
	PeakMax                int64
	OOMCount               int
	MaxOOMPeak             int64
	MaxCleanPeak           int64
	EffectiveCleanReserve  int64
	EffectiveCleanUsedAnon bool
	EffectiveCleanPeak     int64
	CleanAnonSampleCount   int
	MaxCleanAnonPeak       int64
	CleanCapClamped        bool
	WallSampleCount        int
	CPUSampleCount         int
	P80WallMS              int64
	P80AvgCores            float64
	// TimedRuns and the percentiles are for the run-time estimate only: a wall time
	// of 0 ms, which the admission figures above count, is not a run.
	TimedRuns                    int
	P10RunMS, P50RunMS, P90RunMS int64
}

// Clock is the admission loop's time seam.
type Clock interface {
	Now() time.Time
	After(time.Duration) <-chan time.Time
}

type Config struct {
	MemorySlice      string
	MemoryReserve    int64
	AdmissionMaxWait time.Duration
	PollInterval     time.Duration
	Clock            Clock
	Diagnostics      io.Writer
}

type RunInputError struct {
	Code      string
	Committed int64
	Err       error
}

func (e *RunInputError) Error() string {
	message := e.Code
	if e.Err != nil {
		message += ": " + e.Err.Error()
	}
	if e.Committed > 0 || e.Code == "E_RUN_INPUT_CLOSED" || e.Code == "E_RUN_INPUT_PARTIAL" || e.Code == "E_RUN_INPUT_OUTCOME_UNKNOWN" {
		message += fmt.Sprintf(" (committed=%d)", e.Committed)
	}
	return message
}

func (e *RunInputError) Unwrap() error { return e.Err }

type ScopeBackend interface {
	Probe(context.Context) error
	Create(context.Context, string) (Scope, error)
	Open(context.Context, string) (Scope, error)
}

type Scope interface {
	Reference() string
	FD() int
	Members() ([]int, error)
	Empty() (bool, error)
	Terminate([]int) error
	Kill() error
	Remove() error
}

type LaunchError struct {
	Code string
	Err  error
}

func (e *LaunchError) Error() string { return e.Code + ": " + e.Err.Error() }
func (e *LaunchError) Unwrap() error { return e.Err }
