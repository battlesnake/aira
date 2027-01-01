// Package intelclient implements the pure-Go Unix-socket NDJSON-RPC v1 client
// that connects `aira` (CLI, MCP, and `confine --wait --diagnose`) to the
// companion `aira-intel` Rust daemon.
package intelclient

import "encoding/json"

const (
	// ProtocolVersion is the frozen NDJSON-RPC v1 wire protocol version.
	ProtocolVersion = 1

	// EnvSocketPath overrides the Unix domain socket path for `aira-intel`.
	EnvSocketPath = "AIRA_INTEL_SOCKET"

	// MaxResponseBytes bounds a single NDJSON response line from `aira-intel`.
	MaxResponseBytes = 16 << 20

	// MaxInspectBatch bounds the number of targets accepted in a single
	// batched `aira_inspect` request.
	MaxInspectBatch = 16

	// DefaultBudgetTokens and MaxBudgetTokens are the service's limits of
	// `budget_tokens` (rust/aira-intel/crates/intel-proto/src/budget.rs).
	DefaultBudgetTokens = 2000
	MaxBudgetTokens     = 8192
)

// Tool names on the NDJSON-RPC v1 wire.
const (
	ToolInspect  = "aira_inspect"
	ToolDocs     = "aira_docs"
	ToolImpact   = "aira_impact"
	ToolDiagnose = "aira_diagnose"
	ToolScout    = "aira_scout"
	ToolHealth   = "health"
	ToolPing     = "ping"
	ToolSync     = "sync"
	ToolIndex    = "index"
	ToolEmbed    = "embed"
	ToolMetrics  = "metrics"
	ToolDoctor   = "doctor"
)

// Tri-state response statuses matching docs/specs/aira-intel-protocol-v1.md.
const (
	StatusOK               = "ok"
	StatusPartialFactsOnly = "partial_facts_only"
	StatusUnevaluated      = "unevaluated"
	StatusError            = "error"
)

// IndexState statuses.
const (
	IndexStatusReady    = "ready"
	IndexStatusBuilding = "building"
	IndexStatusMissing  = "missing"
	IndexStatusError    = "error"
)

// Stable AIRA codes emitted by intelclient and the intel CLI/MCP faces.
const (
	CodeIntelUnavailable     = "U_INTEL_UNAVAILABLE"
	CodeIntelTimeout         = "U_INTEL_TIMEOUT"
	CodeIntelUnevaluated     = "U_INTEL_UNEVALUATED"
	CodeIntelDoctorFailed    = "E_INTEL_DOCTOR_FAILED"
	CodeIntelProtocol        = "E_INTEL_PROTOCOL"
	CodeIntelArgumentInvalid = "E_ARGUMENT_INVALID"
)

// Request is one NDJSON request line sent from Go `aira` to Rust `aira-intel`.
type Request struct {
	ProtocolVersion int             `json:"protocol_version"`
	RequestID       string          `json:"request_id"`
	RepoCommonDir   string          `json:"repo_common_dir"`
	WorktreeDir     string          `json:"worktree_dir"`
	Tool            string          `json:"tool"`
	Params          json.RawMessage `json:"params"`
	BudgetTokens    *uint32         `json:"budget_tokens,omitempty"`
	// TimeoutMS is how long the client still waits. The service stops then.
	TimeoutMS uint64 `json:"timeout_ms,omitempty"`
}

// IndexState reports the honesty state of the shared base index and caller
// worktree overlay that produced a response.
type IndexState struct {
	BaseSHA       string `json:"base_sha,omitempty"`
	OverlayFiles  int    `json:"overlay_files"`
	Complete      bool   `json:"complete"`
	Status        string `json:"status"`
	Syncing       bool   `json:"syncing,omitempty"`
	LastSyncError string `json:"last_sync_error,omitempty"`
}

// Response is one NDJSON response line returned by `aira-intel` (or synthesized
// locally with StatusUnevaluated when the daemon is unreachable).
type Response struct {
	ProtocolVersion int    `json:"protocol_version"`
	RequestID       string `json:"request_id"`
	OK              bool   `json:"ok"`
	Status          string `json:"status"`
	Code            string `json:"code,omitempty"`
	Message         string `json:"message,omitempty"`
	// IndexState is nil when the reply did not look at the index.
	IndexState *IndexState     `json:"index_state,omitempty"`
	Data       json.RawMessage `json:"data,omitempty"`
	Truncated  bool            `json:"truncated"`
	ElapsedMS  uint64          `json:"elapsed_ms"`
	// QueueMS is the part of ElapsedMS that a read waited for a free worker.
	QueueMS *uint64 `json:"queue_ms,omitempty"`
}

// InspectParams are the typed parameters for `aira_inspect`.
type InspectParams struct {
	Target    string   `json:"target,omitempty"`
	Targets   []string `json:"targets,omitempty"`
	Operation string   `json:"operation"`
	Names     []string `json:"names,omitempty"`
	// Kinds and Path narrow the operation `find`, whose pattern is Target.
	Kinds         []string `json:"kinds,omitempty"`
	Path          string   `json:"path,omitempty"`
	IncludeSlices *bool    `json:"include_slices,omitempty"`
	// AsText asks for one `text` for a reader in the place of the lists.
	AsText       bool    `json:"as_text,omitempty"`
	BudgetTokens *uint32 `json:"budget_tokens,omitempty"`
}

// InspectOperations are the operations of `aira_inspect`; the first is the default.
var InspectOperations = []string{"explain", "refs", "tests", "symbol", "outline", "find"}

// InspectOperation returns op, or the operation that is meant without one: names ask for source.
func InspectOperation(op string, names []string) string {
	switch {
	case op != "":
		return op
	case len(names) > 0:
		return "symbol"
	default:
		return InspectOperations[0]
	}
}

// DocsParams are the typed parameters for `aira_docs`.
type DocsParams struct {
	Operation    string   `json:"operation"`
	Path         string   `json:"path,omitempty"`
	Section      string   `json:"section,omitempty"`
	IDs          []string `json:"ids,omitempty"`
	Query        string   `json:"query,omitempty"`
	BudgetTokens *uint32  `json:"budget_tokens,omitempty"`
}

// ImpactParams are the typed parameters for `aira_impact`.
type ImpactParams struct {
	Operation    string   `json:"operation"`
	Targets      []string `json:"targets,omitempty"`
	Base         string   `json:"base,omitempty"`
	Checkers     []string `json:"checkers,omitempty"`
	Path         string   `json:"path,omitempty"`
	Selector     string   `json:"selector,omitempty"`
	BudgetTokens *uint32  `json:"budget_tokens,omitempty"`
}

// DiagnoseParams are the typed parameters for `aira_diagnose`.
type DiagnoseParams struct {
	LogPath       string  `json:"log_path,omitempty"`
	JobName       string  `json:"job_name,omitempty"`
	IncludeSlices *bool   `json:"include_slices,omitempty"`
	ExitCode      *int    `json:"exit_code,omitempty"`
	TerminatedBy  string  `json:"terminated_by,omitempty"`
	BudgetTokens  *uint32 `json:"budget_tokens,omitempty"`
}

// ScoutParams are the typed parameters for `aira_scout`.
type ScoutParams struct {
	Question  string  `json:"question"`
	Scope     string  `json:"scope,omitempty"`
	MaxTokens *uint32 `json:"max_tokens,omitempty"`
}

// SyncParams are the typed parameters for `sync` / `index`.
type SyncParams struct {
	Force    bool   `json:"force,omitempty"`
	SCIPPath string `json:"scip_path,omitempty"`
}

// EmbedParams are the typed parameters for `embed`.
type EmbedParams struct {
	Scope     string  `json:"scope,omitempty"`
	Force     bool    `json:"force,omitempty"`
	BatchSize *uint32 `json:"batch_size,omitempty"`
	MaxChunks *uint32 `json:"max_chunks,omitempty"`
}

// MetricsParams are the typed parameters for `metrics`.
type MetricsParams struct {
	SinceHours *uint64 `json:"since_hours,omitempty"`
}

// DoctorParams are the typed parameters for `doctor`.
type DoctorParams struct{}

// DoctorCheck is one health check entry returned by `doctor`.
type DoctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// DoctorResult is the structured payload returned by `doctor`.
type DoctorResult struct {
	DaemonPID  uint32        `json:"daemon_pid"`
	Version    string        `json:"version"`
	SocketPath string        `json:"socket_path"`
	Checks     []DoctorCheck `json:"checks"`
}
