// Package core is the transport-neutral AIRA dispatch seam. Adapters provide
// serializable requests and render the returned response; handlers below own
// all store and protocol behaviour.
package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"aira/internal/codes"
	"aira/internal/domain"
	"aira/internal/gitcontext"
	"aira/internal/gitremote"
	"aira/internal/runner"
	"aira/internal/store"
)

type Request struct {
	Verb       string                 `json:"verb"`
	Args       map[string]any         `json:"args,omitempty"`
	Content    []byte                 `json:"content,omitempty"`
	HasContent bool                   `json:"has_content"`
	GitContext *gitcontext.GitContext `json:"git_context,omitempty"`
	Actor      string                 `json:"actor,omitempty"`
	Session    string                 `json:"session,omitempty"`
	Model      string                 `json:"model,omitempty"`
}

type Response struct {
	// Notice, when set, is the first thing every face prints.
	Notice     string           `json:"notice,omitempty"`
	OK         bool             `json:"ok"`
	Code       string           `json:"code"`
	Data       any              `json:"data,omitempty"`
	Error      string           `json:"error,omitempty"`
	Warnings   []string         `json:"warnings,omitempty"`
	Exit       int              `json:"exit,omitempty"`
	AfterWrite func(bool) error `json:"-"`
	RawData    json.RawMessage  `json:"-"`
}

// MarshalJSON retains the daemon's already-encoded data member. This keeps
// integer spelling and object field order identical across transport faces.
func (response Response) MarshalJSON() ([]byte, error) {
	data := response.RawData
	if len(data) == 0 && response.Data != nil {
		var err error
		data, err = MarshalNoEscape(response.Data)
		if err != nil {
			return nil, err
		}
	}
	type responseJSON struct {
		Notice   string          `json:"notice,omitempty"`
		OK       bool            `json:"ok"`
		Code     string          `json:"code"`
		Data     json.RawMessage `json:"data,omitempty"`
		Error    string          `json:"error,omitempty"`
		Warnings []string        `json:"warnings,omitempty"`
		Exit     int             `json:"exit,omitempty"`
	}
	return MarshalNoEscape(responseJSON{
		Notice: response.Notice, OK: response.OK, Code: response.Code, Data: data, Error: response.Error,
		Warnings: response.Warnings, Exit: response.Exit,
	})
}

// MarshalNoEscape mirrors json.Marshal but disables Go's default HTML
// escaping of '<', '>', and '&'. Neither the daemon wire protocol nor a
// terminal/JSON-pipe consumer is an HTML context, so that escaping only
// makes selector placeholders like "<id>" harder to read (AIRA-57). Escaping
// applied at any single hop in a marshal chain survives every later hop, so
// every place that (re-)marshals response data — here and in the CLI's
// render/renderHuman and the daemon's wire encoder — must use this.
func MarshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

type Initializer func(context.Context, map[string]any) (any, error)

type argAccessor struct {
	values     map[string]any
	reads      map[string]struct{}
	content    []byte
	gitContext *gitcontext.GitContext
	actor      string
	session    string
	model      string
}

func newArgAccessor(values map[string]any, content ...[]byte) *argAccessor {
	accessor := &argAccessor{values: values, reads: make(map[string]struct{})}
	if len(content) > 0 {
		accessor.content = make([]byte, len(content[0]))
		copy(accessor.content, content[0])
	}
	return accessor
}

func (a *argAccessor) record(key string) any {
	a.reads[key] = struct{}{}
	if a.values == nil {
		return nil
	}
	return a.values[key]
}

func (a *argAccessor) present(key string) bool {
	a.reads[key] = struct{}{}
	if a.values == nil {
		return false
	}
	_, ok := a.values[key]
	return ok
}

type Store interface {
	AllocateID(context.Context, string) (string, error)
	CreateTicketWithEvent(context.Context, domain.CreateTicketInput) (domain.Ticket, store.EventKey, error)
	Get(string) (store.TicketRecord, error)
	List(string) ([]store.TicketRecord, error)
	AddFinding(context.Context, domain.ReviewFindingInput) (domain.Finding, store.EventKey, error)
	ListFindings(string) ([]store.FindingRecord, error)
	AddRequirement(context.Context, domain.RequirementInput) (domain.Requirement, store.EventKey, error)
	GetRequirement(string) (store.RequirementRecord, error)
	ListRequirements() ([]store.RequirementRecord, error)
	SetRequirement(context.Context, string, domain.RequirementStatus) (store.EventKey, error)
	ImportRequirements(context.Context, string) (store.ImportRequirementsSummary, error)
	ImportFindingsFile(context.Context, string, bool) (store.ImportSummary, error)
	Search(context.Context, string, string) ([]store.SearchResult, error)
	GetFinding(string) (store.FindingRecord, error)
	SetFinding(context.Context, string, domain.Disposition, string, string) (store.EventKey, error)
	Count(string, string) (store.CountResult, error)
	CountFindings(string, string) (store.CountResult, error)
	ComputeGauge(string) (store.GaugeResult, error)
	ComputeAllGauges() ([]store.GaugeResult, error)
	SetTicket(context.Context, string, string, string) (store.EventKey, error)
	MoveTicket(context.Context, string, domain.Status) (store.EventKey, error)
	Claim(context.Context, string, bool, string) (store.LeaseClaim, error)
	Release(context.Context, string, string) (store.EventKey, error)
	Heartbeat(context.Context, string, string) (domain.Lease, error)
	Touch(context.Context, string, string, []string) (store.AreaTouchResult, error)
	LeaseToken(string) (string, error)
	Link(context.Context, string, domain.RelationKind, string) (store.EventKey, error)
	Unlink(context.Context, string, domain.RelationKind, string) (store.EventKey, error)
	Relations(string) ([]domain.RelationView, error)
	Ready(string) ([]store.ReadyRecord, error)
	Reconcile(context.Context) error
	Rebuild(context.Context) error
	RetireIntent(context.Context, string) (store.RetireResult, error)
	Check(context.Context) (store.CheckReport, error)
	AddTestReport(context.Context, domain.TestReportInput) (store.TestReportAddResult, error)
	ListTestReports(string) ([]domain.TestReport, error)
	GetTestReport(string) (domain.TestReport, error)
	FlakyTests(string) ([]domain.FlakyTest, error)
	FlakyCellSummary(context.Context) (store.FlakyCellSummary, error)
	AddComputeEvent(context.Context, domain.ComputeEventInput) (store.ComputeEventAddResult, error)
	ListComputeEvents(string) ([]domain.ComputeEvent, error)
	SpendByPhase(context.Context, string) ([]store.ComputePhaseSummary, error)
	SpendBySession(context.Context, string) ([]store.ComputeSessionSummary, error)
	AddQuotaSnapshot(context.Context, domain.QuotaSnapshotInput) (store.QuotaSnapshotAddResult, error)
	ListQuotaSnapshots(string) ([]domain.QuotaSnapshot, error)
	QueryConfineRunsStats(context.Context, runner.ConfineStatsFilter) (runner.ConfineStatsResult, error)
}

type reviewStore interface {
	Store
	TicketAreaGlobs(string) ([]string, error)
	ReviewPolicy() store.ReviewPolicy
}

// ticketOriginStore lets the get verb turn a bare E_NOT_FOUND into the honest
// E_TICKET_NOT_IN_WORKTREE when the ledger shows the id was minted here (AIRA-270).
// A capability interface (not part of Store) so only the get verb consults it and
// a store lacking it degrades to the plain not-found.
type ticketOriginStore interface {
	TicketAllocationOrigin(string) (string, string, bool, error)
}

type rantStore interface {
	AddRant(context.Context, domain.RantInput, gitcontext.GitContext) (store.RantAddResult, error)
	ListRants(domain.RantListOptions) (store.RantPage, error)
	GetRant(string) (domain.Rant, error)
	ReviewRant(context.Context, string, domain.RantReviewInput) (store.RantReviewResult, error)
	RedactRant(context.Context, string) (store.EventKey, error)
	CountRants(string, string) (store.RantCountResult, error)
}

type leaseLister interface {
	ListLeases(context.Context) ([]store.HeldLeaseRow, error)
}

type handlerData struct {
	Data     any
	Warnings []string
	Verdict  string
	Code     string
	Error    string
}

// parseAllocatedMax decodes the repeatable --allocated-max PREFIX=N flag
// (AIRA-237 Task 4) into a bare-prefix -> last-allocated-number map. The prefix
// is left BARE here; the store composes it with the project id_prefix and
// validates ownership. A malformed entry, a non-positive value, or a repeated
// prefix is a stable E_IMPORT_INVALID (never a silent drop).
func parseAllocatedMax(entries []string) (map[string]int64, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[string]int64, len(entries))
	for _, entry := range entries {
		prefix, value, ok := strings.Cut(entry, "=")
		prefix = strings.TrimSpace(prefix)
		if !ok || prefix == "" {
			return nil, fmt.Errorf("E_IMPORT_INVALID: --allocated-max %q must be PREFIX=N", entry)
		}
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("E_IMPORT_INVALID: --allocated-max %q value must be a positive integer", entry)
		}
		if _, dup := out[prefix]; dup {
			return nil, fmt.Errorf("E_IMPORT_INVALID: --allocated-max prefix %q repeated", prefix)
		}
		out[prefix] = n
	}
	return out, nil
}

// ArgKind is the intentionally small transport-neutral argument vocabulary
// shared by the CLI and generated protocol faces.
type ArgKind string

const (
	ArgKindString     ArgKind = "string"
	ArgKindBool       ArgKind = "bool"
	ArgKindStringList ArgKind = "stringlist"
)

type ArgSpec struct {
	Name        string   `json:"name"`
	Kind        ArgKind  `json:"kind"`
	Required    bool     `json:"required"`
	Positional  bool     `json:"positional"`
	Enum        []string `json:"enum,omitempty"`
	Description string   `json:"description"`
}

// SafetyClass describes the operational effect of a dispatch action. It is
// deliberately closed so generated faces cannot silently invent a new class.
type SafetyClass string

const (
	SafetyRead      SafetyClass = "read"
	SafetyMutate    SafetyClass = "mutate"
	SafetyLease     SafetyClass = "lease"
	SafetyReconcile SafetyClass = "reconcile"
	SafetyExecute   SafetyClass = "execute"
)

// Valid reports whether s is one of the closed safety classes.
func (s SafetyClass) Valid() bool {
	switch s {
	case SafetyRead, SafetyMutate, SafetyLease, SafetyReconcile, SafetyExecute:
		return true
	default:
		return false
	}
}

type OperationArg struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
}

type OperationSpec struct {
	Name        string         `json:"name"`
	Summary     string         `json:"summary"`
	Safety      SafetyClass    `json:"safety"`
	Destructive bool           `json:"destructive"`
	Args        []OperationArg `json:"args"`
	Example     []string       `json:"example"`
}

// DispatchDescriptor is the read-only metadata projection used by generated
// faces. The handler itself is deliberately not exported.
type DispatchDescriptor struct {
	Name         string          `json:"name"`
	Usage        string          `json:"usage"`
	Args         []ArgSpec       `json:"args"`
	MCPTool      string          `json:"mcp_tool,omitempty"`
	MCPOperation string          `json:"mcp_operation,omitempty"`
	Summary      string          `json:"summary"`
	Safety       SafetyClass     `json:"safety"`
	Destructive  bool            `json:"destructive"`
	Include      bool            `json:"include"`
	Example      []string        `json:"example"`
	Operations   []OperationSpec `json:"operations,omitempty"`
	GitContext   bool            `json:"git_context"`
}

type Core struct {
	store          Store
	gitops         GitOps
	initializer    Initializer
	stdin          io.Reader
	face           FaceOutput
	integrationRef string
	verbs          map[string]verbSpec
}

// FaceOutput is fixed when a Core is constructed. Live output is deliberately
// a face concern: MCP and JSON faces leave Live false so their protocols are
// never contaminated by child bytes.
type FaceOutput struct {
	Stdout io.Writer
	Stderr io.Writer
	Live   bool
}

// GitOps is the transport-neutral git network-operation seam.
type GitOps interface {
	Run(context.Context, gitremote.Request) (*gitremote.Result, error)
}

type verbSpec struct {
	Name         string
	Usage        string
	Args         []ArgSpec
	MCPTool      string
	MCPOperation string
	Summary      string
	Safety       SafetyClass
	Destructive  bool
	Include      bool
	Example      []string
	Operations   []OperationSpec
	GitContext   bool
	Run          func(context.Context, *argAccessor) (any, error)
}

const ListLimit = store.ListLimit

// DrainWaitOperation is the ONE spelling of `aira drain`'s only operation
// (AIRA-185). The dispatch table's enum, the CLI parser's refusal, and the CLI
// dispatcher all read this constant, so the generated help can never advertise
// an operation the parser rejects.
const DrainWaitOperation = "wait"

func New(s Store) *Core {
	c := &Core{store: s}
	c.verbs = c.dispatchTable()
	return c
}

func NewWithFace(s Store, stdin io.Reader, face FaceOutput) *Core {
	c := &Core{store: s, stdin: stdin, face: face}
	c.verbs = c.dispatchTable()
	return c
}

// WithGitOps attaches git network operations to a client face.
func (c *Core) WithGitOps(g GitOps) *Core {
	c.gitops = g
	return c
}

// WithIntegrationRef attaches `.aira/config` -> `git.integration_ref`, the
// configured answer to "what does merged mean in this repository" (AIRA-176).
//
// It is injected by the face because core does not read project configuration.
// An empty value is legitimate — an unconfigured project falls through to
// `refs/remotes/origin/HEAD` and then to `unevaluated`. Nothing ever defaults
// it to `master`/`main`.
func (c *Core) WithIntegrationRef(ref string) *Core {
	c.integrationRef = strings.TrimSpace(ref)
	return c
}

func NewWithInitializer(s Store, initializer Initializer) *Core {
	c := New(s)
	c.initializer = initializer
	return c
}

// Do dispatches every verb through the same table used to generate Help.
func (c *Core) Do(ctx context.Context, req Request) Response {
	verb := CanonicalVerb(req.Verb)
	spec, ok := c.verbs[verb]
	if !ok {
		code := "E_UNKNOWN_VERB"
		return Response{Code: code, Error: fmt.Sprintf("unknown verb %q", req.Verb), Exit: codes.ExitForCode(code)}
	}
	// AIRA-210: the one place a declared closed enum is enforced, for every
	// face. It runs before any accessor is built or handler runs, and rewrites a
	// case-variant member to its declared spelling.
	canonical, enumErr := canonicalEnumArgs(spec, req.Args)
	if enumErr != nil {
		code := "E_ARGUMENT_INVALID"
		return Response{Code: code, Error: enumErr.Error(), Exit: codes.ExitForCode(code)}
	}
	args := newArgAccessor(canonical)
	if req.HasContent || req.Content != nil {
		args = newArgAccessor(canonical, req.Content)
	}
	args.gitContext = req.GitContext
	args.actor, args.session, args.model = req.Actor, req.Session, req.Model
	data, err := spec.Run(ctx, args)
	if err != nil {
		code := store.ErrorCode(err)
		response := Response{Code: code, Error: err.Error(), Exit: errorExit(code)}
		// AIRA-338: an E_LEASE_EXPIRED refusal carries its established detail.
		var expired *store.LeaseExpiredError
		if errors.As(err, &expired) {
			response.Data = expired.Detail
		}
		return response
	}
	warnings := []string(nil)
	verdict := ""
	handlerCode := ""
	handlerError := ""
	if wrapped, ok := data.(handlerData); ok {
		data, warnings, verdict, handlerCode, handlerError = wrapped.Data, wrapped.Warnings, wrapped.Verdict, wrapped.Code, wrapped.Error
	}
	if handlerCode != "" {
		if handlerError == "" {
			handlerError = handlerCode
		}
		return Response{OK: false, Code: handlerCode, Data: data, Error: handlerError, Exit: codes.ExitForCode(handlerCode)}
	}
	if report, ok := data.(store.CheckReport); ok {
		code := strings.ToUpper(report.Verdict)
		if report.Unevaluated {
			code = "UNEVALUATED"
		}
		return Response{OK: true, Code: code, Data: report, Warnings: warnings, Exit: exitCode(report)}
	}
	// AIRA-237 Task 1: strip the id_prefix from id-bearing fields for
	// human-facing output. nil when non-namespaced/non-whitelisted, so
	// responseFrame keeps the typed Data unchanged.
	displayRaw := c.projectDisplayIDs(verb, data)
	if verdict != "" {
		return Response{OK: true, Code: strings.ToUpper(verdict), Data: data, RawData: displayRaw, Warnings: warnings, Exit: verdictExit(verdict)}
	}
	return Response{OK: true, Code: "OK", Data: data, RawData: displayRaw, Warnings: warnings}
}

// copyExample deep-copies an example argv while preserving the nil-vs-empty
// distinction: a nil example means "no example declared" (a generator error for
// an included action), whereas a non-nil but empty example is a deliberate,
// valid example for an argument-less verb such as `check` (`aira check`). A
// plain append([]string(nil), ...) would collapse an empty slice back to nil
// and lose that distinction.
func copyExample(example []string) []string {
	if example == nil {
		return nil
	}
	return append([]string{}, example...)
}

var (
	staticMetaOnce      sync.Once
	cachedDescriptors   []DispatchDescriptor
	cachedGitContextMap map[string]bool
	cachedHelpEntries   []map[string]string
)

func initStaticMeta() {
	staticMetaOnce.Do(func() {
		verbs := (&Core{}).dispatchTable()
		cachedDescriptors = buildDispatchDescriptors(verbs)
		cachedGitContextMap = make(map[string]bool, len(verbs))
		for name, spec := range verbs {
			if spec.GitContext {
				cachedGitContextMap[name] = true
			}
		}
		cachedHelpEntries = buildHelpEntries(verbs)
	})
}

func buildDispatchDescriptors(verbs map[string]verbSpec) []DispatchDescriptor {
	result := make([]DispatchDescriptor, 0, len(verbs))
	for _, spec := range verbs {
		args := make([]ArgSpec, len(spec.Args))
		for i, arg := range spec.Args {
			args[i] = arg
			args[i].Enum = append([]string(nil), arg.Enum...)
		}
		operations := make([]OperationSpec, len(spec.Operations))
		for i, operation := range spec.Operations {
			operations[i] = operation
			operations[i].Args = append([]OperationArg(nil), operation.Args...)
			operations[i].Example = copyExample(operation.Example)
		}
		result = append(result, DispatchDescriptor{
			Name: spec.Name, Usage: spec.Usage, Args: args, MCPTool: spec.MCPTool,
			MCPOperation: spec.MCPOperation, Summary: spec.Summary, Safety: spec.Safety, Destructive: spec.Destructive,
			Include: spec.Include, Example: copyExample(spec.Example), Operations: operations, GitContext: spec.GitContext,
		})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

func cloneDispatchDescriptors(src []DispatchDescriptor) []DispatchDescriptor {
	result := make([]DispatchDescriptor, len(src))
	for i, d := range src {
		args := make([]ArgSpec, len(d.Args))
		for j, arg := range d.Args {
			args[j] = arg
			args[j].Enum = append([]string(nil), arg.Enum...)
		}
		operations := make([]OperationSpec, len(d.Operations))
		for j, op := range d.Operations {
			operations[j] = op
			operations[j].Args = append([]OperationArg(nil), op.Args...)
			operations[j].Example = copyExample(op.Example)
		}
		d.Args = args
		d.Example = copyExample(d.Example)
		d.Operations = operations
		result[i] = d
	}
	return result
}

func buildHelpEntries(verbs map[string]verbSpec) []map[string]string {
	result := make([]map[string]string, 0, len(verbs))
	for _, spec := range verbs {
		entry := map[string]string{"verb": spec.Name, "usage": spec.Usage}
		if spec.Summary != "" {
			entry["summary"] = spec.Summary
		}
		result = append(result, entry)
	}
	sort.Slice(result, func(i, j int) bool { return result[i]["verb"] < result[j]["verb"] })
	return result
}

func cloneHelpEntries(src []map[string]string) []map[string]string {
	result := make([]map[string]string, len(src))
	for i, entry := range src {
		copied := make(map[string]string, len(entry))
		for k, v := range entry {
			copied[k] = v
		}
		result[i] = copied
	}
	return result
}

// DispatchDescriptors returns a stable, detached view of the static dispatch
// table used by Do. Initialised once via sync.Once; callers cannot mutate the
// cached table through the returned slice.
func DispatchDescriptors() []DispatchDescriptor {
	initStaticMeta()
	return cloneDispatchDescriptors(cachedDescriptors)
}

// HelpResponse returns the static `help` response without allocating a Core.
func HelpResponse() Response {
	initStaticMeta()
	return Response{OK: true, Code: "OK", Data: cloneHelpEntries(cachedHelpEntries)}
}

// DispatchDescriptors returns a stable, detached view of the exact dispatch
// table used by Do. Callers cannot mutate the table through this projection.
func (c *Core) DispatchDescriptors() []DispatchDescriptor {
	return DispatchDescriptors()
}

func (c *Core) dispatchTable() map[string]verbSpec {
	verbs := map[string]verbSpec{
		"help": {Name: "help", Usage: "help", Run: func(_ context.Context, _ *argAccessor) (any, error) { return c.Help(), nil }},
		"init": {Name: "init", Usage: "init [--project SLUG] [--prefixes P,...] [--id-prefix X]", Args: []ArgSpec{stringSpec("project", false, false, "Project slug"), listSpec("prefixes", false, false, "ID prefixes"), stringSpec("id_prefix", false, false, "Per-project ID namespacing prefix (AIRA-237)")}, MCPTool: "aira_init", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			if c.initializer == nil {
				return nil, fmt.Errorf("E_CONFIG_INVALID: init is unavailable without a project initializer")
			}
			return c.initializer(ctx, map[string]any{"project": stringArg(args, "project"), "prefixes": stringSlice(args, "prefixes"), "id_prefix": stringArg(args, "id_prefix")})
		}},
		"eject": {Name: "eject", Usage: "eject [project-id] [--prefix P | --project ID] [--purge] [--force]", Args: []ArgSpec{
			stringSpec("project", false, true, "Exact or unambiguous project ID prefix"),
			stringSpec("prefix", false, false, "Owned ID prefix"),
			boolSpec("purge", false, false, "Remove .aira after a clean durability check"),
			boolSpec("force", false, false, "Override live-state, gone-root, and dirty-purge guards"),
		}, MCPTool: "aira_eject", Run: func(_ context.Context, args *argAccessor) (any, error) {
			_ = stringArg(args, "project")
			_ = stringArg(args, "prefix")
			_ = boolArg(args, "purge")
			_ = boolArg(args, "force")
			return nil, errors.New("E_DAEMON_UNAVAILABLE: eject requires the project-less daemon transport")
		}},
		"id": {Name: "id", Usage: "id <prefix>", Args: []ArgSpec{stringSpec("prefix", true, true, "ID prefix")}, MCPTool: "aira_id", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			prefix := stringArg(args, "prefix")
			id, err := c.store.AllocateID(ctx, prefix)
			return map[string]any{"id": id}, err
		}},
		"create": {Name: "create", Usage: "create <title> [--kind K --severity S --label L --body B --milestone M --hold]", Args: []ArgSpec{stringSpec("title", true, true, "Ticket title"), stringSpec("kind", false, false, "Ticket kind", domain.AllowedKindStrings()...), stringSpec("severity", false, false, "Ticket severity", domain.AllowedSeverityStrings()...), stringSpec("body", false, false, "Ticket body"), listSpec("labels", false, false, "Ticket labels"), stringSpec("milestone", false, false, "Target release milestone"), boolSpec("hold", false, false, "Create held: kept out of aira ready until the hold is cleared")}, MCPTool: "aira_create", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			input := domain.CreateTicketInput{Title: stringArg(args, "title"), Body: stringArg(args, "body"), Kind: domain.Kind(stringArg(args, "kind")), Severity: domain.Severity(stringArg(args, "severity")), Labels: stringSlice(args, "labels"), Milestone: stringArg(args, "milestone"), Hold: boolArg(args, "hold")}
			ticket, event, err := c.store.CreateTicketWithEvent(ctx, input)
			if err != nil {
				return nil, err
			}
			return mutationData(map[string]any{"id": ticket.ID, "path": ".aira/tickets/" + ticket.ID + ".md", "ticket": ticket}, event), nil
		}},
		"rant": {Name: "rant", Usage: "rant [--project ID | --prefix P] <text> [--tag T --severity S --ref kind:id --idem KEY] | rant ls [--status unreviewed|reviewed|all --severity S|unset --tag T --actor A --grep TEXT --since SEQ --limit N --newest --full | --by tag|actor|severity] | rant get|review|redact ...", GitContext: true,
			Args:    []ArgSpec{stringSpec("subverb", false, true, "Rant operation", "capture", "ls", "get", "review", "redact"), stringSpec("text", false, true, "Unfiltered friction text"), listSpec("tags", false, false, "Recorded tags; suggested seeds: slow-tests, linter-noise, flaky-infra, confusing-setup"), stringSpec("severity", false, false, "Subjective severity", string(domain.RantSeverityPapercut), string(domain.RantSeverityAnnoyance), string(domain.RantSeverityBlocker)), listSpec("refs", false, false, "Typed project references"), stringSpec("idempotency_key", false, false, "Retry key"), stringSpec("selector", false, true, "Rant ID"), stringSpec("by", false, false, "Distribution field", "tag", "actor", "severity"), stringSpec("severity_filter", false, false, "ls (CLI --severity): only rants with this severity; unset = rants that recorded none", string(domain.RantSeverityPapercut), string(domain.RantSeverityAnnoyance), string(domain.RantSeverityBlocker), domain.RantSeverityUnset), stringSpec("status", false, false, "ls: review status to list (default unreviewed, the work queue; reviewed = at least one review row)", domain.RantStatusUnreviewed, domain.RantStatusReviewed, domain.RantStatusAll), stringSpec("actor", false, false, "ls: exact recorded actor"), stringSpec("grep", false, false, "ls: literal substring of the body, case-insensitive (Unicode simple case folding; no wildcards). Redacted rants have no searchable text and are counted in unsearched_redacted, never as matches"), stringSpec("since", false, false, "ls: exclusive rant sequence cursor; pass the previous page's next_since to continue"), stringSpec("limit", false, false, "ls: rows per page, 1..200 (default 50)"), boolSpec("newest", false, false, "ls: take the LAST limit matches (still listed oldest first; no next_since)"), boolSpec("full", false, false, "ls: full rows (whole body, git context, reviews) instead of compact rows with a 240-rune body preview"), stringSpec("outcome", false, false, "Typed non-final outcome", "actioned", "planned", "duplicate", "wont-fix", "needs-evidence"), stringSpec("note", false, false, "Review note"), stringSpec("resolved_by", false, false, "Typed project reference"), stringSpec("project", false, false, "Target project: exact or unambiguous project ID"), stringSpec("prefix", false, false, "Target project: an ID prefix it owns")},
			MCPTool: "aira_rant", MCPOperation: "subverb", Run: func(ctx context.Context, args *argAccessor) (any, error) {
				// A target selector names ANOTHER project's store, which only the
				// daemon can resolve and build (AIRA-179): it owns the machine-wide
				// registration table and the scope construction that reaches a
				// project the caller is not standing in. The daemon therefore
				// resolves the target and strips these arguments before dispatch,
				// so a selector still present here means there is no such
				// transport. Refusing by name is the written exclusion for the
				// in-process substrate — never a silent fall-back that would file
				// the rant LOCALLY under a selector that asked for somewhere else.
				//
				// Both halves are read up front so the decision is taken on the
				// whole selector, and each sub-verb below then refuses at its own
				// store call rather than here, which keeps every declared argument
				// genuinely read on the path a selector takes.
				targetProject := strings.TrimSpace(stringArg(args, "project"))
				targetPrefix := strings.TrimSpace(stringArg(args, "prefix"))
				refuseTarget := func() error {
					if targetProject == "" && targetPrefix == "" {
						return nil
					}
					return errors.New("E_DAEMON_UNAVAILABLE: rant --project/--prefix requires the daemon transport")
				}
				rants, ok := c.store.(rantStore)
				if !ok {
					return nil, errors.New("E_RANT_INVALID: rant store is unavailable")
				}
				subverb := strings.ToLower(strings.TrimSpace(stringArg(args, "subverb")))
				if subverb == "" || subverb == "capture" {
					refs, err := parseRantRefs(stringSlice(args, "refs"))
					if err != nil {
						return nil, err
					}
					observed := gitcontext.GitContext{}
					if args.gitContext != nil {
						observed = *args.gitContext
					}
					input := domain.RantInput{Body: stringArg(args, "text"), Tags: stringSlice(args, "tags"), Severity: domain.RantSeverity(stringArg(args, "severity")), Refs: refs, IdempotencyKey: stringArg(args, "idempotency_key"), Actor: args.actor, Session: args.session, Model: args.model}
					if err := refuseTarget(); err != nil {
						return nil, err
					}
					return rants.AddRant(ctx, input, observed)
				}
				switch subverb {
				case "ls", "list":
					by := stringArg(args, "by")
					tags := stringSlice(args, "tags")
					status, severity := stringArg(args, "status"), stringArg(args, "severity_filter")
					actor, grep := strings.TrimSpace(stringArg(args, "actor")), stringArg(args, "grep")
					sinceRaw, limitRaw := stringArg(args, "since"), stringArg(args, "limit")
					newest, full := boolArg(args, "newest"), boolArg(args, "full")
					if err := refuseTarget(); err != nil {
						return nil, err
					}
					if by != "" {
						// A distribution aggregates every rant; combining it with
						// a filter or a page option would silently discard it.
						given := []string{}
						for _, option := range []struct {
							name string
							set  bool
						}{{"--status", status != ""}, {"--severity", severity != ""}, {"--tag", len(tags) > 0}, {"--actor", actor != ""}, {"--grep", grep != ""}, {"--since", sinceRaw != ""}, {"--limit", limitRaw != ""}, {"--newest", newest}, {"--full", full}} {
							if option.set {
								given = append(given, option.name)
							}
						}
						if len(given) > 0 {
							return nil, fmt.Errorf("%s: rant ls --by aggregates every rant and cannot be combined with %s (--by refuses --status, --severity, --tag, --actor, --grep, --since, --limit, --newest and --full)", domain.CodeRantInvalid, strings.Join(given, " "))
						}
						return rants.CountRants("", by)
					}
					since, err := parseRantSince(sinceRaw)
					if err != nil {
						return nil, err
					}
					limit := 0
					if trimmed := strings.TrimSpace(limitRaw); trimmed != "" {
						parsed, err := strconv.Atoi(trimmed)
						if err != nil || parsed < 1 || parsed > domain.MaxRantListLimit {
							return nil, fmt.Errorf("%s: rant ls --limit %q is invalid; allowed: an integer 1..%d", domain.CodeRantInvalid, limitRaw, domain.MaxRantListLimit)
						}
						limit = parsed
					}
					tagFilter := ""
					if len(tags) > 0 {
						if len(tags) > 1 {
							return nil, fmt.Errorf("%s: rant ls --tag accepts a single tag, got %d (%s)", domain.CodeRantInvalid, len(tags), strings.Join(tags, ", "))
						}
						// A tag that normalises to empty (e.g. "---") must not
						// silently disable the filter and return every rant.
						if tagFilter = domain.NormaliseRantTag(tags[0]); tagFilter == "" {
							return nil, fmt.Errorf("%s: rant ls --tag %q is empty after normalisation", domain.CodeRantInvalid, tags[0])
						}
					}
					page, err := rants.ListRants(domain.RantListOptions{Status: status, Severity: severity, Tag: tagFilter, Actor: actor, Grep: grep, Since: since, Limit: limit, Newest: newest})
					if err != nil {
						return nil, err
					}
					var rows any = page.Rows
					if !full {
						summaries := make([]domain.RantSummary, 0, len(page.Rows))
						for _, rant := range page.Rows {
							summaries = append(summaries, rant.Summary())
						}
						rows = summaries
					}
					data := map[string]any{"rows": rows, "total": page.Total, "returned": len(page.Rows), "truncated": page.Truncated, "next_since": page.NextSince}
					if page.UnsearchedRedacted != nil {
						data["unsearched_redacted"] = *page.UnsearchedRedacted
					}
					return data, nil
				case "get":
					selector := stringArg(args, "selector")
					if err := refuseTarget(); err != nil {
						return nil, err
					}
					return rants.GetRant(selector)
				case "review":
					var resolved *domain.RantRef
					if raw := stringArg(args, "resolved_by"); raw != "" {
						ref, err := parseRantRef(raw)
						if err != nil {
							return nil, err
						}
						resolved = &ref
					}
					review := domain.RantReviewInput{Reviewer: args.actor, Outcome: domain.RantOutcome(stringArg(args, "outcome")), Note: stringArg(args, "note"), ResolvedBy: resolved}
					selector := stringArg(args, "selector")
					if err := refuseTarget(); err != nil {
						return nil, err
					}
					return rants.ReviewRant(ctx, selector, review)
				case "redact":
					selector := stringArg(args, "selector")
					if err := refuseTarget(); err != nil {
						return nil, err
					}
					event, err := rants.RedactRant(ctx, selector)
					if err != nil {
						return nil, err
					}
					return mutationData(map[string]any{"id": selector, "redacted": true}, event), nil
				default:
					return nil, fmt.Errorf("E_RANT_INVALID: unknown rant operation %q", subverb)
				}
			}},
		"show": {Name: "show", Usage: "show <selector>", Args: []ArgSpec{stringSpec("selector", true, true, "Exact ticket selector"), listSpec("fields", false, false, "Optional projected ticket fields")}, MCPTool: "aira_get", Run: func(_ context.Context, args *argAccessor) (any, error) {
			selector := stringArg(args, "selector")
			fields := stringSlice(args, "fields")
			record, err := c.store.Get(selector)
			if err != nil {
				// AIRA-270: a bare E_NOT_FOUND cannot tell an id that never existed
				// from one that was minted in this project but is not checked out in
				// this worktree (present on another branch/worktree, or lost with a
				// removed worktree). Consult the ledger and, when it holds a ticket
				// allocation for the id, say so honestly instead — without claiming
				// the ticket is lost, which the store cannot cheaply know.
				if store.ErrorCode(err) == "E_NOT_FOUND" {
					if origin, ok := c.store.(ticketOriginStore); ok {
						id, path, found, oerr := origin.TicketAllocationOrigin(selector)
						if oerr != nil {
							// A ledger-read fault during the diagnosis is an infra fault:
							// surface it (E_INTERNAL, exit 4) rather than mask it as a bare
							// not-found. store.Get's own not-found can come from a file stat
							// alone, so this query is the first DB touch and can fail on its own.
							return nil, oerr
						}
						if found {
							return nil, fmt.Errorf("E_TICKET_NOT_IN_WORKTREE: %s was allocated in this project but no ticket file is present in this worktree; it may be committed on another branch or worktree, or its uncommitted file was lost when a worktree was removed (originally recorded at %s)", id, path)
						}
					}
				}
				return nil, err
			}
			projected := projectRecord(record, fields)
			if len(fields) == 0 {
				projected["body"] = record.Body
			}
			return handlerData{Data: projected, Warnings: record.Warnings}, nil
		}},
		"review": {Name: "review", Usage: "review <selector> [--paths a,b]", Args: []ArgSpec{stringSpec("selector", true, true, "Exact ticket selector"), listSpec("paths", false, false, "Optional paths under review")}, MCPTool: "aira_review", Run: func(_ context.Context, args *argAccessor) (any, error) {
			selector := stringArg(args, "selector")
			pathsProvided := args.present("paths")
			var argumentPaths []string
			if pathsProvided {
				argumentPaths = stringSlice(args, "paths")
			}
			rs, ok := c.store.(reviewStore)
			if !ok {
				return nil, errors.New("E_CONFIG_INVALID: review store is unavailable")
			}
			record, err := c.store.Get(selector)
			if err != nil {
				return nil, err
			}
			pathsSource := "area-hints"
			paths := argumentPaths
			if pathsProvided {
				pathsSource = "arg"
			} else {
				paths, err = rs.TicketAreaGlobs(record.Ticket.ID)
				if err != nil {
					return nil, err
				}
			}
			normalizedPaths := make([]string, 0, len(paths))
			for _, rawPath := range paths {
				path, normalizeErr := store.NormalizeAreaGlob(rawPath)
				if normalizeErr != nil {
					return nil, normalizeErr
				}
				normalizedPaths = append(normalizedPaths, path)
			}
			if len(normalizedPaths) == 0 && pathsSource == "area-hints" {
				pathsSource = "none"
			}
			recommendation, err := store.RecommendReviewTier(normalizedPaths, string(record.Ticket.Kind), string(record.Ticket.Severity), rs.ReviewPolicy())
			if err != nil {
				return nil, err
			}
			recommendation.PathsSource = pathsSource
			findings, findingsErr := c.store.ListFindings("ticket:" + record.Ticket.ID + " disposition:open")
			findingData := any(projectFindingRecords(findings, nil))
			if findingsErr != nil {
				findingData = map[string]any{"unevaluated": true, "code": "U_REVIEW_SECTION_UNEVALUATED"}
			}
			relations, relationsErr := c.store.Relations(record.Ticket.ID)
			relationData := any(relations)
			if relationsErr != nil {
				relationData = map[string]any{"unevaluated": true, "code": "U_REVIEW_SECTION_UNEVALUATED"}
			}
			routing := [4][]string{
				{"self-review"},
				{"codex"},
				{"codex", "fable-final"},
				{"codex", "fable-final", "additional-lineage"},
			}
			return map[string]any{
				"ticket": map[string]any{
					"id": record.Ticket.ID, "title": record.Ticket.Title, "kind": record.Ticket.Kind,
					"severity": record.Ticket.Severity, "status": record.Ticket.Status,
					"milestone": record.Ticket.Milestone, "labels": record.Ticket.Labels,
				},
				"paths":              map[string]any{"source": pathsSource, "values": normalizedPaths},
				"tier":               map[string]any{"recommended": recommendation.Tier, "basis": recommendation.Basis, "default_tier": *rs.ReviewPolicy().DefaultTier},
				"routing":            append([]string(nil), routing[recommendation.Tier]...),
				"findings":           findingData,
				"relations":          relationData,
				"report_instruction": `aira find add <id> --source codex --verdict confirmed|refuted|plausible --category <cat> --severity ` + strings.Join(domain.AllowedSeverityStrings(), "|") + ` --message "<...>" [--file path:line]`,
			}, nil
		}},
		"grep": {Name: "grep", Usage: "grep <query> [--kind ticket|finding|rant --by kind --fields F,...]", Args: []ArgSpec{stringSpec("query", true, true, "Search query"), stringSpec("kind", false, false, "Result kind", "ticket", "finding", "rant"), stringSpec("by", false, false, "Distribution field", "kind"), listSpec("fields", false, false, "Optional projected fields")}, MCPTool: "aira_grep", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			rows, err := c.store.Search(ctx, stringArg(args, "query"), stringArg(args, "kind"))
			if err != nil {
				if store.ErrorCode(err) == "E_INDEX_UNEVALUATED" {
					return handlerData{Data: map[string]any{"total": 0, "rows": []map[string]any{}, "unevaluated": true}, Verdict: "unevaluated"}, nil
				}
				return nil, err
			}
			by := stringArg(args, "by")
			if by != "" && by != "kind" {
				return nil, fmt.Errorf("E_SELECTOR_INVALID: unsupported grep distribution field %q", by)
			}
			data := map[string]any{"total": len(rows), "rows": projectSearchResults(rows, stringSlice(args, "fields"))}
			if len(rows) > ListLimit {
				data["rows"] = projectSearchResults(rows[:ListLimit], stringSlice(args, "fields"))
				data["distribution"] = searchDistribution(rows)
				data["truncated"] = true
			}
			return handlerData{Data: data}, nil
		}},
		"import": {Name: "import", Usage: "import <file> [--tickets] [--strict] [--allocated-max P=N ...]", Args: []ArgSpec{stringSpec("file", true, true, "Findings (or, with --tickets, ticket) JSONL file"), boolSpec("tickets", false, false, "Import id-preserving coordination tickets instead of findings. Pass ONE combined batch of the whole ticket namespace per invocation: absent_from_batch is reported project-wide (every previously-imported id missing from THIS batch), so a partial batch reports the rest as absent. The summary and `check` findings surface the STORED compound ids (e.g. FEE-BL-1), not the bare input ids."), boolSpec("strict", false, false, "Zero writes on parse/link validation failures (the pre-write probe); a mid-batch I/O or render error still stops with earlier rows' files already written (there is no transaction across the per-row file writes)"), listSpec("allocated_max", false, false, "With --tickets: seed the forward allocator per prefix from the LAST-allocated number at cutover (repeatable, PREFIX=N); the next mint is N+1")}, MCPTool: "aira_import", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			// AIRA-237 Task 2 — --tickets selects the id-accepting ticket importer
			// (preserve ids, seed the allocator, read-merge idempotent upsert). The
			// default remains the findings importer.
			//
			// AIRA-237 Task 4 — --allocated-max seeds the per-prefix HWM. Read +
			// parse it unconditionally (so the metadata read-set matches the
			// declared args regardless of branch), then refuse it outside --tickets
			// rather than silently dropping an operator flag.
			allocatedMax, allocErr := parseAllocatedMax(stringSlice(args, "allocated_max"))
			if allocErr != nil {
				return nil, allocErr
			}
			if boolArg(args, "tickets") {
				var summary store.ImportTicketsSummary
				var err error
				if args.content != nil {
					importer, ok := c.store.(interface {
						ImportTicketsBytes(context.Context, []byte, bool, map[string]int64) (store.ImportTicketsSummary, error)
					})
					if !ok {
						return nil, errors.New("E_IMPORT_INVALID: byte import is unavailable")
					}
					summary, err = importer.ImportTicketsBytes(ctx, args.content, boolArg(args, "strict"), allocatedMax)
				} else {
					importer, ok := c.store.(interface {
						ImportTickets(context.Context, string, bool, map[string]int64) (store.ImportTicketsSummary, error)
					})
					if !ok {
						return nil, errors.New("E_IMPORT_INVALID: ticket import is unavailable")
					}
					summary, err = importer.ImportTickets(ctx, stringArg(args, "file"), boolArg(args, "strict"), allocatedMax)
				}
				if err != nil {
					return nil, err
				}
				verdict := "pass"
				if len(summary.Errored) > 0 {
					verdict = "fail"
				}
				return handlerData{Data: summary, Verdict: verdict}, nil
			}
			// --allocated-max only makes sense for the ticket importer; refuse it on
			// a findings import rather than accepting-and-ignoring it (AIRA-82's
			// silently-discarded-scope failure mode).
			if len(allocatedMax) > 0 {
				return nil, errors.New("E_IMPORT_INVALID: --allocated-max requires --tickets")
			}
			var summary store.ImportSummary
			var err error
			if args.content != nil {
				importer, ok := c.store.(interface {
					ImportFindingsBytes(context.Context, []byte, bool) (store.ImportSummary, error)
				})
				if !ok {
					return nil, errors.New("E_IMPORT_INVALID: byte import is unavailable")
				}
				summary, err = importer.ImportFindingsBytes(ctx, args.content, boolArg(args, "strict"))
			} else {
				summary, err = c.store.ImportFindingsFile(ctx, stringArg(args, "file"), boolArg(args, "strict"))
			}
			if err != nil {
				return nil, err
			}
			// Partial import (some records skipped) is surfaced honestly: the
			// summary lists every skip and the verdict is fail so the nonzero
			// exit makes the caller notice the invalid records; a fully-clean
			// import passes.
			verdict := "pass"
			if len(summary.Skipped) > 0 {
				verdict = "fail"
			}
			return handlerData{Data: summary, Verdict: verdict}, nil
		}},
		"find": {Name: "find", Usage: "find add|ls|show|set ...", Args: []ArgSpec{stringSpec("subverb", true, true, "Finding operation", "add", "ls", "show", "set"), stringSpec("ticket", false, true, "Ticket ID"), stringSpec("category", false, false, "Finding category"), stringSpec("severity", false, false, "Finding severity", domain.AllowedSeverityStrings()...), stringSpec("verdict", false, false, "Finding verdict", "confirmed", "refuted", "plausible"), stringSpec("source", false, false, "Finding source"), stringSpec("message", false, false, "Finding message"), stringSpec("file", false, false, "Finding file"), stringSpec("line", false, false, "Finding line"), stringSpec("requirement", false, false, "Requirement ID"), stringSpec("query", false, false, "Finding query"), stringSpec("by", false, false, "Distribution field"), listSpec("fields", false, false, "Optional projected fields"), stringSpec("selector", false, true, "Finding selector"), stringSpec("disposition", false, false, "Finding disposition", "open", "fixed", "waived"), stringSpec("reason", false, false, "Waiver reason"), stringSpec("actor", false, false, "Waiver actor")}, MCPTool: "aira_finding", MCPOperation: "subverb", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			subverb := strings.ToLower(stringArg(args, "subverb"))
			switch subverb {
			case "add":
				finding, event, err := c.store.AddFinding(ctx, domain.ReviewFindingInput{
					TicketID: stringArg(args, "ticket"), Category: stringArg(args, "category"),
					Severity: domain.Severity(stringArg(args, "severity")), Verdict: domain.Verdict(stringArg(args, "verdict")),
					Source: stringArg(args, "source"), Message: stringArg(args, "message"), File: stringArg(args, "file"),
					Line: intArg(args, "line"), RequirementID: stringArg(args, "requirement"),
				})
				if err != nil {
					return nil, err
				}
				return mutationData(map[string]any{"id": finding.Key, "finding": finding}, event), nil
			case "ls", "list":
				rows, err := c.store.ListFindings(stringArg(args, "query"))
				if err != nil {
					return nil, err
				}
				by := stringArg(args, "by")
				if by == "" {
					by = "subtype"
				}
				if !store.ValidFindingDistributionField(by) {
					return nil, fmt.Errorf("E_SELECTOR_INVALID: unsupported finding distribution field %q", by)
				}
				data := map[string]any{"total": len(rows), "rows": projectFindingRecords(rows, stringSlice(args, "fields"))}
				if stringArg(args, "by") != "" {
					count, countErr := c.store.CountFindings(stringArg(args, "query"), by)
					if countErr != nil {
						return nil, countErr
					}
					data["total"], data["distribution"] = count.Total, count.Distribution
					if len(rows) > ListLimit {
						data["rows"] = projectFindingRecords(rows[:ListLimit], stringSlice(args, "fields"))
						data["truncated"] = true
					}
				} else if len(rows) > ListLimit {
					data["rows"] = projectFindingRecords(rows[:ListLimit], stringSlice(args, "fields"))
					data["distribution"] = findingDistribution(rows, by)
					data["truncated"] = true
				}
				return handlerData{Data: data, Warnings: findingRecordWarnings(rows)}, nil
			case "show":
				record, err := c.store.GetFinding(stringArg(args, "selector"))
				if err != nil {
					return nil, err
				}
				return handlerData{Data: projectFindingRecord(record, nil), Warnings: record.Warnings}, nil
			case "set":
				key := stringArg(args, "selector")
				disposition := domain.Disposition(stringArg(args, "disposition"))
				event, err := c.store.SetFinding(ctx, key, disposition, stringArg(args, "reason"), stringArg(args, "actor"))
				if err != nil {
					return nil, err
				}
				updated, err := c.store.GetFinding(key)
				if err != nil {
					return nil, err
				}
				return mutationData(projectFindingRecord(updated, nil), event), nil
			default:
				return nil, fmt.Errorf("E_UNKNOWN_VERB: unknown find sub-verb %q", subverb)
			}
		}},
		"req": {Name: "req", Usage: "req add|ls|show|set|import ...", Args: []ArgSpec{stringSpec("subverb", true, true, "Requirement operation", "add", "ls", "show", "set", "import"), stringSpec("text", false, true, "Requirement statement"), stringSpec("status", false, false, "Requirement status", "built", "partial", "designed", "planned", "boundary", "retired", "superseded"), listSpec("fields", false, false, "Optional projected fields"), stringSpec("selector", false, true, "Requirement selector"), stringSpec("file", false, true, "Requirements registry file")}, MCPTool: "aira_requirement", MCPOperation: "subverb", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			subverb := strings.ToLower(stringArg(args, "subverb"))
			switch subverb {
			case "add":
				requirement, event, err := c.store.AddRequirement(ctx, domain.RequirementInput{Text: stringArg(args, "text"), Status: domain.RequirementStatus(stringArg(args, "status"))})
				if err != nil {
					return nil, err
				}
				return mutationData(map[string]any{"id": requirement.ID, "requirement": requirement}, event), nil
			case "ls":
				rows, err := c.store.ListRequirements()
				if err != nil {
					return nil, err
				}
				fields := stringSlice(args, "fields")
				data := map[string]any{"total": len(rows), "rows": projectRequirementRecords(rows, fields)}
				if len(rows) > ListLimit {
					data["rows"] = projectRequirementRecords(rows[:ListLimit], fields)
					data["distribution"] = requirementDistribution(rows, "status")
					data["truncated"] = true
				}
				return handlerData{Data: data}, nil
			case "show":
				record, err := c.store.GetRequirement(stringArg(args, "selector"))
				if err != nil {
					return nil, err
				}
				return projectRequirementRecord(record, nil), nil
			case "set":
				selector := stringArg(args, "selector")
				event, err := c.store.SetRequirement(ctx, selector, domain.RequirementStatus(stringArg(args, "status")))
				if err != nil {
					return nil, err
				}
				updated, err := c.store.GetRequirement(selector)
				if err != nil {
					return nil, err
				}
				return mutationData(projectRequirementRecord(updated, nil), event), nil
			case "import":
				var summary store.ImportRequirementsSummary
				var err error
				if args.content != nil {
					importer, ok := c.store.(interface {
						ImportRequirementsBytes(context.Context, []byte) (store.ImportRequirementsSummary, error)
					})
					if !ok {
						return nil, errors.New("E_IMPORT_INVALID: byte import is unavailable")
					}
					summary, err = importer.ImportRequirementsBytes(ctx, args.content)
				} else {
					summary, err = c.store.ImportRequirements(ctx, stringArg(args, "file"))
				}
				if err != nil {
					return nil, err
				}
				return summary, nil
			default:
				return nil, fmt.Errorf("E_UNKNOWN_VERB: unknown req sub-verb %q", subverb)
			}
		}},
		"spend": {Name: "spend", Usage: "spend add|ls ...", Args: []ArgSpec{
			stringSpec("subverb", true, true, "Spend operation", "add", "ls"), stringSpec("provider", false, false, "LLM provider"), stringSpec("model", false, false, "Model"), stringSpec("source", false, false, "Ingest source"), stringSpec("ticket", false, false, "Ticket ID"), stringSpec("phase", false, false, "Work phase"), stringSpec("at", false, false, "Timestamp"), stringSpec("session", false, false, "Session (add: the session id; ls: filter to this session)"), stringSpec("agent", false, false, "Agent"), stringSpec("turn-id", false, false, "Idempotency key for add: unique per source+session+agent while the row is retained; needs --session; [A-Za-z0-9._:-]{1,128}"), boolSpec("resolve-ticket", false, false, "Add: when no --ticket, stamp the ticket from the one LIVE lease this worktree holds (ticket_status lease-held), else none/unevaluated"), stringSpec("total", false, false, "Reported total"), stringSpec("cost-usd", false, false, "Caller-supplied cost"), stringSpec("query", false, false, "Event query"), stringSpec("by", false, false, "Live distribution field; session sums the four buckets per session+ticket+ticket_status as OBSERVED subtotals"), boolSpec("reasoning-subset", false, false, "Reasoning is a subset of output"), listSpec("bucket", false, false, "Explicit disjoint bucket K=V"), stringSpec("raw", false, false, "Provider usage payload"), stringSpec("usage-file", false, false, "Provider usage file"),
		}, MCPTool: "aira_spend", MCPOperation: "subverb", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			store, ok := c.store.(interface {
				AddComputeEvent(context.Context, domain.ComputeEventInput) (store.ComputeEventAddResult, error)
				ListComputeEvents(string) ([]domain.ComputeEvent, error)
				SpendByPhase(context.Context, string) ([]store.ComputePhaseSummary, error)
				SpendBySession(context.Context, string) ([]store.ComputeSessionSummary, error)
			})
			if !ok {
				return nil, errors.New("E_COMPUTE_INVALID: compute store is unavailable")
			}
			subverb := strings.ToLower(stringArg(args, "subverb"))
			switch subverb {
			case "add":
				raw, err := usageArgs(args, stringArg(args, "provider"))
				if err != nil {
					return nil, err
				}
				input := domain.ComputeEventInput{TicketID: stringArg(args, "ticket"), Phase: stringArg(args, "phase"), Model: stringArg(args, "model"), Provider: stringArg(args, "provider"), At: stringArg(args, "at"), Session: stringArg(args, "session"), Agent: stringArg(args, "agent"), Source: stringArg(args, "source"), Raw: raw,
					TurnID: stringArg(args, "turn-id"), ResolveTicket: boolArg(args, "resolve-ticket")}
				if cost, present, err := optionalFloatArg(args, "cost-usd"); err != nil {
					return nil, err
				} else if present {
					input.CostUSD = &cost
				}
				result, err := store.AddComputeEvent(ctx, input)
				if err != nil {
					return nil, err
				}
				warnings := []string{}
				if result.Event.Conservation == domain.ConservationMismatch {
					warnings = append(warnings, domain.ComputeCodeConservation)
				}
				return handlerData{Data: result, Warnings: warnings}, nil
			case "ls", "list":
				query := stringArg(args, "query")
				if args.present("session") && strings.TrimSpace(stringArg(args, "session")) == "" {
					return nil, errors.New("E_SELECTOR_INVALID: --session must not be empty (omit it to list every session)")
				}
				if session := stringArg(args, "session"); session != "" {
					if strings.ContainsAny(session, " \t\r\n") {
						return nil, fmt.Errorf("E_SELECTOR_INVALID: --session %q must not contain whitespace", session)
					}
					query = strings.TrimSpace(query + " session:" + session)
				}
				if by := stringArg(args, "by"); by == "session" {
					rows, err := store.SpendBySession(ctx, query)
					if err != nil {
						return nil, err
					}
					turns := 0
					for _, row := range rows {
						turns += row.Turns
					}
					return map[string]any{"total": turns, "rows": rows, "basis": spendObservedBasis, "note": spendObservedNote}, nil
				}
				if by := stringArg(args, "by"); by == "phase" {
					rows, err := store.SpendByPhase(ctx, query)
					if err != nil {
						return nil, err
					}
					total := 0
					for _, row := range rows {
						total += row.Events
					}
					return map[string]any{"total": total, "rows": rows}, nil
				}
				rows, err := store.ListComputeEvents(query)
				if err != nil {
					return nil, err
				}
				data := map[string]any{"total": len(rows), "rows": rows}
				if by := stringArg(args, "by"); by != "" {
					distribution, err := computeDistribution(rows, by)
					if err != nil {
						return nil, err
					}
					data["distribution"] = distribution
				}
				return data, nil
			default:
				return nil, fmt.Errorf("E_UNKNOWN_VERB: unknown spend sub-verb %q", subverb)
			}
		}},
		"quota": {Name: "quota", Usage: "quota add|ls ...", Args: []ArgSpec{
			stringSpec("subverb", true, true, "Quota operation", "add", "ls"), stringSpec("provider", false, false, "Provider"), stringSpec("source", false, false, "Ingest source"), stringSpec("at", false, false, "Timestamp"), stringSpec("window", false, false, "Quota window"), stringSpec("used", false, false, "Used tokens"), stringSpec("limit", false, false, "Limit tokens"), stringSpec("remaining", false, false, "Remaining tokens"), stringSpec("reset-at", false, false, "Reset timestamp"), stringSpec("query", false, false, "Snapshot query"),
		}, MCPTool: "aira_quota", MCPOperation: "subverb", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			store, ok := c.store.(interface {
				AddQuotaSnapshot(context.Context, domain.QuotaSnapshotInput) (store.QuotaSnapshotAddResult, error)
				ListQuotaSnapshots(string) ([]domain.QuotaSnapshot, error)
			})
			if !ok {
				return nil, errors.New("E_COMPUTE_INVALID: quota store is unavailable")
			}
			subverb := strings.ToLower(stringArg(args, "subverb"))
			switch subverb {
			case "add":
				input := domain.QuotaSnapshotInput{Provider: stringArg(args, "provider"), Source: stringArg(args, "source"), At: stringArg(args, "at"), Window: stringArg(args, "window"), ResetAt: stringArg(args, "reset-at")}
				for name, dst := range map[string]**int64{"used": &input.Used, "limit": &input.Limit, "remaining": &input.Remaining} {
					value, present, err := optionalIntArg(args, name)
					if err != nil {
						return nil, err
					}
					if present {
						*dst = &value
					}
				}
				return store.AddQuotaSnapshot(ctx, input)
			case "ls", "list":
				rows, err := store.ListQuotaSnapshots(stringArg(args, "query"))
				if err != nil {
					return nil, err
				}
				return map[string]any{"total": len(rows), "rows": rows}, nil
			default:
				return nil, fmt.Errorf("E_UNKNOWN_VERB: unknown quota sub-verb %q", subverb)
			}
		}},
		"test-report": {Name: "test-report", Usage: "test-report add|ls|show|flaky ...", Args: []ArgSpec{
			stringSpec("subverb", true, true, "Test report operation", "add", "ls", "show", "flaky"),
			boolSpec("all", false, false, "Return the complete flaky cell-state summary"),
			stringSpec("format", false, false, "Report format", "go-json", "junit"), stringSpec("selector", false, true, "Report or test selector"),
			stringSpec("explain", false, false, "Explain one flaky test"), stringSpec("ticket", false, false, "Ticket ID"), stringSpec("phase", false, false, "Work phase"),
			stringSpec("commit", false, false, "Commit identity"), stringSpec("branch", false, false, "Branch identity"), stringSpec("suite", false, false, "Suite identity"),
			stringSpec("config", false, false, "Opaque test configuration"), stringSpec("env_digest", false, false, "Environment digest"),
			stringSpec("shard", false, false, "Shard i/n"), stringSpec("retry", false, false, "Retry index"),
			stringSpec("raw", false, false, "Raw report bytes"),
		}, MCPTool: "aira_test_report", MCPOperation: "subverb", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			subverb := strings.ToLower(stringArg(args, "subverb"))
			switch subverb {
			case "add":
				input := domain.TestReportInput{Format: stringArg(args, "format"), TicketID: stringArg(args, "ticket"), Phase: stringArg(args, "phase"), Commit: stringArg(args, "commit"), Branch: stringArg(args, "branch"), SuiteID: stringArg(args, "suite"), Config: stringArg(args, "config"), EnvDigest: stringArg(args, "env_digest"), Shard: stringArg(args, "shard"), RetryIndex: intArg(args, "retry")}
				if raw := args.record("raw"); raw != nil {
					switch value := raw.(type) {
					case []byte:
						input.Raw = value
					case string:
						input.Raw = []byte(value)
					}
				}
				return c.store.AddTestReport(ctx, input)
			case "ls", "list":
				reports, err := c.store.ListTestReports(stringArg(args, "selector"))
				if err != nil {
					return nil, err
				}
				return map[string]any{"total": len(reports), "rows": reports}, nil
			case "show":
				return c.store.GetTestReport(stringArg(args, "selector"))
			case "flaky":
				selectorArg := stringArg(args, "selector")
				explain := stringArg(args, "explain")
				if boolArg(args, "all") {
					summary, err := c.store.FlakyCellSummary(ctx)
					if err != nil {
						return nil, err
					}
					return summary, nil
				}
				selector := explain
				if selector == "" {
					selector = selectorArg
				}
				tests, err := c.store.FlakyTests(selector)
				if err != nil {
					return nil, err
				}
				if selector != "" && len(tests) == 1 && tests[0].State == domain.FlakyStateUnevaluated {
					return handlerData{Data: tests[0], Code: "U_TESTREPORT_INCOMPARABLE"}, nil
				}
				if selector == "" {
					flaky := make([]domain.FlakyTest, 0, len(tests))
					for _, test := range tests {
						if test.State == domain.FlakyStateFlaky {
							flaky = append(flaky, test)
						}
					}
					tests = flaky
				}
				return map[string]any{"total": len(tests), "rows": tests}, nil
			default:
				return nil, fmt.Errorf("E_ARGUMENT_INVALID: unknown test-report sub-verb %q", subverb)
			}
		}},
		"insights": {Name: "insights", Usage: "insights [ls|show <name>]", Args: []ArgSpec{
			stringSpec("subverb", false, true, "Insight operation", "ls", "show"),
			stringSpec("name", false, true, "Gauge name"),
		}, MCPTool: "aira_insights", MCPOperation: "subverb", Run: func(_ context.Context, args *argAccessor) (any, error) {
			operation := strings.ToLower(stringArg(args, "subverb"))
			if operation == "" {
				operation = "show"
			}
			if operation == "ls" {
				return store.GaugeRegistryRows(), nil
			}
			if operation != "show" {
				return nil, fmt.Errorf("E_UNKNOWN_VERB: unknown insights sub-verb %q", operation)
			}
			if _, ok := c.store.(interface {
				ComputeGauge(string) (store.GaugeResult, error)
			}); !ok {
				return nil, errors.New("E_CONFIG_INVALID: insight store is unavailable")
			}
			if stringArg(args, "name") == "" {
				all, err := c.store.ComputeAllGauges()
				if err != nil {
					return nil, err
				}
				for _, gauge := range all {
					if gauge.Unevaluated {
						return handlerData{Data: all, Verdict: "unevaluated"}, nil
					}
				}
				return all, nil
			}
			result, err := c.store.ComputeGauge(stringArg(args, "name"))
			if err != nil {
				return nil, err
			}
			if result.Unevaluated {
				return handlerData{Data: result, Verdict: "unevaluated"}, nil
			}
			return result, nil
		}},
		"claim": {Name: "claim", Usage: "claim <id> [--steal --actor NAME]", Args: []ArgSpec{stringSpec("selector", true, true, "Ticket selector"), boolSpec("steal", false, false, "Steal an expired lease"), stringSpec("actor", false, false, "Lease actor")}, MCPTool: "aira_claim", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			record, err := c.store.Get(stringArg(args, "selector"))
			if err != nil {
				return nil, err
			}
			claim, err := c.store.Claim(ctx, record.Ticket.ID, boolArg(args, "steal"), stringArg(args, "actor"))
			if err != nil {
				return nil, err
			}
			return claim, nil
		}},
		"release": {Name: "release", Usage: "release <id>", Args: []ArgSpec{stringSpec("selector", true, true, "Ticket selector"), stringSpec("token", false, false, "Lease token")}, MCPTool: "aira_release", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			record, err := c.store.Get(stringArg(args, "selector"))
			if err != nil {
				return nil, err
			}
			token := stringArg(args, "token")
			if token == "" {
				token, err = c.store.LeaseToken(record.Ticket.ID)
				if err != nil {
					return nil, err
				}
			}
			event, err := c.store.Release(ctx, record.Ticket.ID, token)
			return mutationData(map[string]any{"id": record.Ticket.ID, "released": true}, event), err
		}},
		"heartbeat": {Name: "heartbeat", Usage: "heartbeat <id>", Args: []ArgSpec{stringSpec("selector", true, true, "Ticket selector"), stringSpec("token", false, false, "Lease token")}, MCPTool: "aira_heartbeat", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			record, err := c.store.Get(stringArg(args, "selector"))
			if err != nil {
				return nil, err
			}
			token := stringArg(args, "token")
			if token == "" {
				token, err = c.store.LeaseToken(record.Ticket.ID)
				if err != nil {
					return nil, err
				}
			}
			lease, err := c.store.Heartbeat(ctx, record.Ticket.ID, token)
			return lease, err
		}},
		"lease": {Name: "lease", Usage: "lease ls", Args: []ArgSpec{stringSpec("subverb", true, true, "Lease operation", "ls")}, MCPTool: "aira_lease", MCPOperation: "subverb", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			if strings.ToLower(strings.TrimSpace(stringArg(args, "subverb"))) != "ls" {
				return nil, errors.New("E_SELECTOR_INVALID: lease requires ls")
			}
			lister, ok := c.store.(leaseLister)
			if !ok {
				return nil, errors.New("E_CONFIG_INVALID: lease listing is unavailable")
			}
			rows, err := lister.ListLeases(ctx)
			if err != nil {
				return nil, err
			}
			return map[string]any{"total": len(rows), "rows": rows}, nil
		}},
		"touch": {Name: "touch", Usage: "touch <id> <glob...>", Args: []ArgSpec{stringSpec("selector", true, true, "Ticket selector"), stringSpec("token", false, false, "Lease token"), listSpec("globs", false, true, "Area globs")}, MCPTool: "aira_touch", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			record, err := c.store.Get(stringArg(args, "selector"))
			if err != nil {
				return nil, err
			}
			token := stringArg(args, "token")
			if token == "" {
				token, err = c.store.LeaseToken(record.Ticket.ID)
				if err != nil {
					return nil, err
				}
			}
			result, err := c.store.Touch(ctx, record.Ticket.ID, token, stringSlice(args, "globs"))
			if err != nil {
				return nil, err
			}
			warnings := make([]string, 0, len(result.Warnings))
			for _, warning := range result.Warnings {
				warnings = append(warnings, warning.Code)
			}
			return handlerData{Data: result, Warnings: warnings}, nil
		}},
		// AIRA-176. Two verbs, deliberately asymmetric in safety and identical in
		// routing: `register` is the only writer of a binding, `audit` never
		// writes anything at all.
		"worktree-register": {Name: "worktree-register", Usage: "worktree register <id> [--base <ref>] [--owner ID]", Args: []ArgSpec{
			stringSpec("selector", true, true, "Ticket selector for the ticket this checkout is for"),
			stringSpec("base", false, false, "Integration ref this work branched from (e.g. origin/master). Overrides .aira/config's git.integration_ref; never guessed when neither is set"),
			stringSpec("owner", false, false, "Caller owner identity, resolved from the AIRA_CONFINE_OWNER chain by the face (never the agent session id: a worktree binding is per checkout)"),
			boolSpec("owner_attested", false, false, "Whether the resolved owner is attested rather than inferred from the launch directory"),
		}, MCPTool: "aira_worktree_register", Summary: "Declare which ticket this checkout is being worked for.", Safety: SafetyMutate, Include: true, Example: []string{"AIRA-1"},
			Run: func(ctx context.Context, args *argAccessor) (any, error) {
				selector, base := stringArg(args, "selector"), stringArg(args, "base")
				owner, attested := stringArg(args, "owner"), boolArg(args, "owner_attested")
				return c.worktreeRegister(ctx, selector, base, owner, attested)
			}},
		"worktree-audit": {Name: "worktree-audit", Usage: "worktree audit [<id>|<path>] [--base <ref>]", Args: []ArgSpec{
			stringSpec("selector", false, true, "One ticket ID, or one worktree path (pass an absolute path from MCP, whose process directory is not the caller's). A ticket selector matches registered bindings and the branch-name convention, not commit-message inference, which would mean scanning every checkout's log. Omit to audit every checkout of this repository"),
			stringSpec("base", false, false, "Integration ref to measure against, overriding every configured and recorded source"),
		}, MCPTool: "aira_worktree_audit", Summary: "Classify every checkout's git state against its ticket, recomputed live.", Safety: SafetyRead, Include: true, Example: []string{},
			Run: func(ctx context.Context, args *argAccessor) (any, error) {
				selector, base := stringArg(args, "selector"), stringArg(args, "base")
				return c.worktreeAudit(ctx, selector, base)
			}},
		"link": {Name: "link", Usage: "link <from> <kind> <to> | link ls <id>", Args: []ArgSpec{boolSpec("list", false, false, "List relations"), stringSpec("selector", false, true, "Ticket selector"), stringSpec("from", false, true, "Source ticket"), stringSpec("kind", false, true, "Relation kind", "blocks", "blocked-by", "parent", "child", "relates", "duplicates", "duplicated-by", "supersedes", "superseded-by", "resolves", "resolved-by"), stringSpec("to", false, true, "Target ticket")}, MCPTool: "aira_link", MCPOperation: "link", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			if boolArg(args, "list") {
				return c.store.Relations(stringArg(args, "selector"))
			}
			from, err := c.store.Get(stringArg(args, "from"))
			if err != nil {
				return nil, err
			}
			to, err := c.store.Get(stringArg(args, "to"))
			if err != nil {
				return nil, err
			}
			event, err := c.store.Link(ctx, from.Ticket.ID, domain.RelationKind(stringArg(args, "kind")), to.Ticket.ID)
			if err != nil {
				return nil, err
			}
			return mutationData(map[string]any{"from": from.Ticket.ID, "kind": stringArg(args, "kind"), "to": to.Ticket.ID}, event), nil
		}},
		"unlink": {Name: "unlink", Usage: "unlink <from> <kind> <to>", Args: []ArgSpec{stringSpec("from", true, true, "Source ticket"), stringSpec("kind", true, true, "Relation kind", "blocks", "blocked-by", "parent", "child", "relates", "duplicates", "duplicated-by", "supersedes", "superseded-by", "resolves", "resolved-by"), stringSpec("to", true, true, "Target ticket")}, MCPTool: "aira_link", MCPOperation: "unlink", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			from, err := relationSelectorID(stringArg(args, "from"))
			if err != nil {
				return nil, err
			}
			to, err := relationSelectorID(stringArg(args, "to"))
			if err != nil {
				return nil, err
			}
			event, err := c.store.Unlink(ctx, from, domain.RelationKind(stringArg(args, "kind")), to)
			if err != nil {
				return nil, err
			}
			return mutationData(map[string]any{"from": from, "kind": stringArg(args, "kind"), "to": to}, event), nil
		}},
		"ready": {Name: "ready", Usage: "ready [<selector>] | ready --list", Args: []ArgSpec{stringSpec("selector", false, true, "Optional ticket selector")}, MCPTool: "aira_ready", Run: func(_ context.Context, args *argAccessor) (any, error) {
			selector := stringArg(args, "selector")
			rows, err := c.store.Ready(selector)
			if err != nil {
				return nil, err
			}
			if selector != "" {
				if len(rows) != 1 {
					return nil, fmt.Errorf("E_NOT_FOUND: ready selector matched no ticket")
				}
				return handlerData{Data: rows[0], Warnings: readyWarnings(rows), Verdict: readyVerdict(rows)}, nil
			}
			data := map[string]any{"total": len(rows), "rows": projectReadyRecords(rows)}
			if len(rows) > ListLimit {
				data["rows"] = projectReadyRecords(rows[:ListLimit])
				data["distribution"] = readyDistribution(rows)
				data["truncated"] = true
			}
			return handlerData{Data: data, Warnings: readyWarnings(rows), Verdict: readyVerdict(rows)}, nil
		}},
		"list": {Name: "list", Usage: "list [query] [--by F] [--fields F,...]", Args: []ArgSpec{stringSpec("query", false, true, "Ticket query"), stringSpec("by", false, false, "Distribution field"), listSpec("fields", false, false, "Optional projected fields")}, MCPTool: "aira_list", Run: func(_ context.Context, args *argAccessor) (any, error) {
			rows, err := c.store.List(stringArg(args, "query"))
			if err != nil {
				return nil, err
			}
			by := stringArg(args, "by")
			if by == "" {
				by = "status"
			}
			data := map[string]any{"total": len(rows), "rows": projectRecords(rows, stringSlice(args, "fields"))}
			if stringArg(args, "by") != "" {
				count, countErr := c.store.Count(stringArg(args, "query"), by)
				if countErr != nil {
					return nil, countErr
				}
				data["total"], data["distribution"] = count.Total, count.Distribution
				if len(rows) > ListLimit {
					data["rows"] = projectRecords(rows[:ListLimit], stringSlice(args, "fields"))
					data["truncated"] = true
				}
			} else if len(rows) > ListLimit {
				data["rows"] = projectRecords(rows[:ListLimit], stringSlice(args, "fields"))
				data["distribution"] = distribution(rows, by)
				data["truncated"] = true
			}
			return handlerData{Data: data, Warnings: recordWarnings(rows)}, nil
		}},
		"count": {Name: "count", Usage: "count [query] --by F", Args: []ArgSpec{stringSpec("query", false, true, "Ticket query"), stringSpec("by", true, false, "Count dimension")}, MCPTool: "aira_count", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			if by := stringArg(args, "by"); by == "tag" || by == "actor" {
				if rants, ok := c.store.(rantStore); ok {
					return rants.CountRants(stringArg(args, "query"), by)
				}
			}
			result, err := c.store.Count(stringArg(args, "query"), stringArg(args, "by"))
			return handlerData{Data: result, Warnings: result.Warnings}, err
		}},
		"set": {Name: "set", Usage: "set <selector> <field=value>", Args: []ArgSpec{stringSpec("selector", true, true, "Ticket selector"), stringSpec("field", true, true, "Ticket field"), stringSpec("value", true, true, "New field value")}, MCPTool: "aira_transition", MCPOperation: "set", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			record, err := c.store.Get(stringArg(args, "selector"))
			if err != nil {
				return nil, err
			}
			field, value := stringArg(args, "field"), stringArg(args, "value")
			if field == "" {
				return nil, fmt.Errorf("E_SELECTOR_INVALID: set requires field=value")
			}
			event, err := c.store.SetTicket(ctx, record.Ticket.ID, field, value)
			if err != nil {
				return nil, err
			}
			updated, err := c.store.Get(record.Ticket.ID)
			if err != nil {
				return nil, err
			}
			return mutationData(projectRecord(updated, nil), event), nil
		}},
		"mv": {Name: "mv", Usage: "mv <selector> <status>", Args: []ArgSpec{stringSpec("selector", true, true, "Ticket selector"), stringSpec("status", true, true, "Target status", domain.AllowedStatusStrings()...)}, MCPTool: "aira_transition", MCPOperation: "mv", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			record, err := c.store.Get(stringArg(args, "selector"))
			if err != nil {
				return nil, err
			}
			event, err := c.store.MoveTicket(ctx, record.Ticket.ID, domain.Status(stringArg(args, "status")))
			if err != nil {
				return nil, err
			}
			return mutationData(map[string]any{"id": record.Ticket.ID, "status": stringArg(args, "status")}, event), nil
		}},
		"git": {Name: "git", Usage: "git clone|fetch|push|ls-remote ...", Args: []ArgSpec{
			stringSpec("subverb", true, true, "Git network operation", "clone", "fetch", "push", "ls-remote"),
			stringSpec("remote", false, true, "Remote name (defaults to origin)"),
			stringSpec("url", false, true, "Clone URL"),
			listSpec("refspecs", false, true, "Exact refspecs"),
			stringSpec("dir", false, true, "Optional clone destination directory"),
		}, MCPTool: "aira_git", MCPOperation: "subverb", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			subverb := strings.ToLower(strings.TrimSpace(stringArg(args, "subverb")))
			switch subverb {
			case "clone", "fetch", "push", "ls-remote":
			default:
				return nil, fmt.Errorf("%s: unknown git operation %q", gitremote.CodeArgInvalid, subverb)
			}
			request := gitremote.Request{Verb: subverb}
			if subverb == "clone" {
				request.URL, request.Dir = stringArg(args, "url"), stringArg(args, "dir")
			} else {
				request.Remote, request.Refspecs = stringArg(args, "remote"), stringSlice(args, "refspecs")
			}
			if c.gitops == nil {
				return nil, fmt.Errorf("%s: git ops unavailable on this face", gitremote.CodeSSHUnavailable)
			}
			if c.face.Live {
				request.LiveStdout, request.LiveStderr = c.face.Stdout, c.face.Stderr
			}
			result, err := c.gitops.Run(ctx, request)
			var gitErr *gitremote.Error
			if errors.As(err, &gitErr) {
				return handlerData{Code: gitErr.Code(), Data: gitErr.Data(), Error: gitErr.Error()}, nil
			}
			return result, err
		}},
		"confine": {Name: "confine", Usage: "confine [--slice S] [--name N] [--owner ID] [--memory-reserve S] [--memory-max S] [--memory-high S] [--cpus N] [--vram S] [--priority high|normal] [--timeout D] [--cpu-timeout D] [--summary-file PATH] [--summary-tree-hash H] [--delegate-ram] [--exclusive] [--allow-services] [--service] [--retry-on-oom] [--require-admission] [--fail-fast] [--no-cpu-env] [--detach] [--stdin-connect] -- <argv...>", Args: []ArgSpec{
			listSpec("argv", true, true, "Exact target argv after the launch delimiter"),
			stringSpec("slice", false, false, "Machine-wide cgroup slice. The daemon admits into aira.slice only: a job whose slice resolves anywhere else is refused before it runs (reason slice-not-served)"),
			stringSpec("name", false, false, "Scope name component"),
			stringSpec("owner", false, false, "Cooperative owner (session) identity; the AIRA_CONFINE_OWNER env var sets the same thing (default: your agent session (cc-, agy-, codex- or oc-<session id>), else the worktree of the current directory). A human-friendly name is shown in the SESSION column of `aira top` and in confine --list, attributing your jobs to your session"),
			stringSpec("memory_reserve", false, false, "Pinned admission reserve (1024-based; decimal K/M/G/T + optional i/B, e.g. 4G/4GiB/1.5GB); a bare number is bytes. A --memory-reserve of 2G or more that a normally-ended exit-0 job used under 60% of gets one `confine: hint:` stderr line suggesting a smaller value (RAM only; not for AIRA_CONFINE_RESERVE or a docker container; silence with AIRA_CONFINE_NO_HINTS=1)"),
			stringSpec("memory_max", false, false, "Scope memory.max (1024-based; decimal K/M/G/T + optional i/B, e.g. 4G/4GiB/1.5GB)"),
			stringSpec("memory_high", false, false, "Scope memory.high reclaim pressure (1024-based; decimal K/M/G/T + optional i/B, e.g. 4G/4GiB/1.5GB)"),
			stringSpec("cpus", false, false, "Pinned CPU-slot reservation (0..N, non-negative integer; 0 declares an I/O-wait job charging zero CPU slots). Also shapes child parallelism env vars to max(1, grantedCPU) unless --no-cpu-env is passed"),
			stringSpec("vram", false, false, "GPU VRAM the job declares it needs (1024-based; e.g. 4G). The daemon gates admission on real free VRAM (a third resource dimension beside RAM and CPU); no GPU limit is written. Absent = not a GPU job (ungated). NVIDIA only"),
			// AIRA-340. The description is the long agent guidance
			// (ConfinePriorityGuidance), the same text as the skill's paragraph; the
			// verb summary and the MCP instructions carry the short form
			// (ConfinePrioritySummary). See the comment above those constants.
			stringSpec("priority", false, false, ConfinePriorityGuidance, "high", "normal"),
			// AIRA-138. The two timeout-suffixed options are disambiguated HERE, in the
			// generated help, because --timeout reads as an overall deadline and is not
			// one. Each says where its clock starts. (The admission WAIT was once bounded
			// by --admit-timeout; S13 removed that flag — a blocking wait now ends on the
			// grant or on interrupting the command, design §4/§6.)
			stringSpec("timeout", false, false, "Positive wall-clock bound on the confined JOB, measured from the moment the job is released to run; excludes the admission wait and setup. On a real slice the job is SIGKILLed through cgroup.kill (reaching setsid'd descendants); in ci-shim mode the supervisor signals the job's process group (-pgid SIGTERM then SIGKILL, reporting fired-kill-unconfirmed). A Go duration with a unit, e.g. 90s, 10m, 1h30m; a bare number is refused"),
			stringSpec("cpu_timeout", false, false, "Positive cumulative CPU-time (user+system, whole scope subtree) bound on the confined JOB, measured from the same point as --timeout. Resolution is one 100ms sample, so it can only fire late. Unavailable in ci-shim mode, where there is no cpu.stat to measure. A Go duration with a unit, e.g. 90s, 10m, 1h30m; a bare number is refused"),
			boolSpec("delegate_ram", false, false, "Run an aitest pytest suite: publish the worker-pool coordinates to the confined child and place its pytest workers as sibling scopes directly under the slice, each admitted and RAM-capped on its own. The job itself is an ordinary confine job — sized by the ordinary reserve, --memory-reserve, or --memory-max — so this bounds the supervisor and whatever else runs directly in the job (the make, the shell)"),
			boolSpec("exclusive", false, false, "Run alone in the slice for uncontended benchmarking: stop admitting new jobs, let running ones finish, then run alone. Refuses rather than running non-exclusively; check $AIRA_CONFINE_EXCLUSIVE inside the job and exclusive= on the trailer. The wait ends when the slice is granted exclusively or you interrupt the command (Ctrl-C/SIGTERM). Does NOT cover processes placed in the slice by hand, or Docker containers, which run outside it entirely. The trailer's peak-rss/cpu are whole-subtree hierarchical counters (aitest worker sub-scopes and a podman --cgroups=split child included); Docker containers are structurally outside the slice and are NOT counted"),
			boolSpec("service", false, false, "Classify this scope as a long-lived background service: charges 0 CPU slots (unless --cpus is set) and enables ledger discount/decay. Normal --exclusive drains wait for services by default; pass --exclusive --allow-services to run alongside them"),
			boolSpec("allow_services", false, false, "With --exclusive, permit the exclusive run to proceed alongside running --service scopes (excluding them from the drain and recording exclusive=held(services-excluded=N) on the trailer). Requires --exclusive"),
			boolSpec("retry_on_oom", false, false, "Opt in to retrying ONCE automatically if attempt 1 is OOM-killed under an auto-estimated daemon cap (cap-source=auto:daemon-reserve), its OOM peak was acknowledged, and the context/timeout still allows it (default off; AIRA_CONFINE_RETRY_ON_OOM=1/true/0/false sets fallback; refused with --detach)"),
			boolSpec("require_admission", false, false, "Fail closed: refuse to launch (a non-zero E_CONFINE_UNAVAILABLE) when the job was NOT admitted — memory admission unevaluated (slice unreadable, or a build-time ci-shim install with no runtime slice) — instead of running it UNGOVERNED and exiting 0. For CI or any unattended launch, where the single stderr warning has no reader. Opt-in; ordinary launches are unaffected, and a daemon restart is waited out (the client reconnects and re-declares its lease) rather than degraded"),
			boolSpec("fail_fast", false, false, "CI cohort abort, ci-shim mode ONLY: if this job exits non-zero, the first failure aborts its queued siblings in the same slice (refused E_ADMIT_FAILFAST_TRIPPED) and cancels the running ones (terminated-by=failfast-cancelled); the failing job keeps its own exit. On a real (shared box) slice it NEVER trips, so it cannot touch another session's jobs. Opt-in"),
			stringSpec("summary_file", false, false, "Append ONE JSON line per job to this file (created if absent, opened BEFORE admission so a bad path refuses the launch), instead of parsing the stderr trailer. The line is written when the job ends, and also for a job refused before it ran (ran:false with a code). Safe for many jobs sharing one file under make -j (one O_APPEND write per line; Linux local filesystems, not NFS). Keys: schema, ran, name, owner, argv_sha256, [tree_hash], slice, containment, admission, reserve_bytes, then code (ran:false) or exit, terminated_by, wall_us, peak_rss_bytes, cpu_user_us, cpu_sys_us, rusage_user_us, rusage_sys_us, rusage_maxrss_largest_process_bytes (ran:true). A value AIRA could not measure is the string \"unevaluated\", never 0: in ci-shim mode peak_rss_bytes and cpu_*_us are always unevaluated (no cgroup). rusage_* come from wait4 and cover the job's process and the descendants it waited for (orphaned or daemonised ones are missing), PLUS AIRA's own setup shim that execs the job: a measured floor of about 13 MiB maxrss and about 5 ms CPU, so for a small job the maxrss is the shim's and CPU is not a strict lower bound; rusage_maxrss_largest_process_bytes is the peak of the single largest process, NOT a tree total. wall_us is release-to-wait-completion: it excludes the admission wait and setup, and on a real slice includes draining the job's stderr, so a descendant holding stderr open lengthens it. Reading it: use a fresh file per CI run: unlink and recreate it, or use a per-run unique path, and never truncate in place (the fd is held for the job's whole life, so a still-live job from an earlier run would append its stale line into the truncated file); AIRA only appends; a missing line means no outcome was recorded, never a pass; a line that does not parse is an unknown outcome; a reusable pass is ran == true and exit == 0 and terminated_by == \"normal\" (exit 0 alone is not enough: a job that traps SIGTERM and exits 0 reads terminated_by supervisor-signal:SIGTERM); guard numeric tests by type, because in jq a string sorts above every number: (.peak_rss_bytes|type) == \"number\" and .peak_rss_bytes > 1e9. One attempted write per job, never retried: a failed write prints summary-file=unwritten on stderr and the job's exit code is unchanged. With --detach the line appears when the job ends, not at launch. The file is held open for the job's life: unlinking or rotating it mid-job loses the line. A relative path is joined onto your physical cwd and any `..` is resolved by the kernel, exactly as the shell's `>>` would; there is no environment-variable form and nested confines inherit nothing"),
			stringSpec("summary_tree_hash", false, false, "Opaque label copied verbatim into the --summary-file line as tree_hash (for example a git tree hash a CI cache keys on). AIRA never computes or checks it. Requires --summary-file; 1-128 bytes of letters, digits and ._:+/=-. Omit the option rather than pass an empty value"),
			stringSpec("label", false, false, "Tag recorded with the run (confine_runs.label): it appears in the JSON run rows of `aira confine --stats --by slowest|wasted|oom|failed` and selects a recently finished run for `--wait`. It never keys run history, so it changes no admission decision: memory reserve, CPU slots, the small-job lane and overbooking come from measured runs of the command line. Reserve and CPU slots read other command lines of the same program (and subcommand) in this repository when the command line has fewer than 3 runs of its own, the lane's short class only when it has none, and overbooking never"),
			stringSpec("ticket", false, false, "Ticket ID attributed in confine_runs (falls back to AIRA_TICKET, else unambiguous worktree binding)"),
			stringSpec("phase", false, false, "Workflow phase attributed in confine_runs (falls back to AIRA_PHASE)"),
			boolSpec("no_cpu_env", false, false, "Skip automatic GOMAXPROCS/CARGO_BUILD_JOBS/RAYON_NUM_THREADS/CMAKE_BUILD_PARALLEL_LEVEL/NUMEXPR_MAX_THREADS shaping"),
			boolSpec("quiet", false, false, "Suppress stderr wait progress and post-run status/hint lines when the job exits 0 cleanly without OOM, deadline, or scope escape"),
			boolSpec("detach", false, false, "Run session-independently; report the handle and poll it with confine --status"),
			boolSpec("stdin_connect", false, false, "Give the DETACHED job a writable stdin (a per-job socket) so `aira confine-input <handle>` can send it bytes or close it. Requires --detach. OFF by default and deliberately so: without it a detached job's stdin is /dev/null and reads EOF immediately, whereas a connected-but-unwritten pipe blocks any job that touches stdin until someone connects"),
		}, Run: func(ctx context.Context, args *argAccessor) (any, error) {
			_ = ctx
			_ = stringSlice(args, "argv")
			_ = stringArg(args, "slice")
			_ = stringArg(args, "name")
			_ = stringArg(args, "owner")
			_ = stringArg(args, "memory_reserve")
			_ = stringArg(args, "memory_max")
			_ = stringArg(args, "memory_high")
			_ = stringArg(args, "cpus")
			_ = stringArg(args, "vram")
			_ = stringArg(args, "priority")
			_ = stringArg(args, "timeout")
			_ = stringArg(args, "cpu_timeout")
			_ = boolArg(args, "delegate_ram")
			_ = boolArg(args, "exclusive")
			_ = boolArg(args, "service")
			_ = boolArg(args, "allow_services")
			_ = boolArg(args, "retry_on_oom")
			_ = boolArg(args, "require_admission")
			_ = boolArg(args, "fail_fast")
			_ = stringArg(args, "summary_file")
			_ = stringArg(args, "summary_tree_hash")
			_ = stringArg(args, "label")
			_ = stringArg(args, "ticket")
			_ = stringArg(args, "phase")
			_ = boolArg(args, "no_cpu_env")
			_ = boolArg(args, "quiet")
			_ = boolArg(args, "detach")
			_ = boolArg(args, "stdin_connect")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: confine is a direct CLI-only foreground verb")
		}},
		// AIRA-185. `drain` is CLI-only for the same reason confine is, plus a
		// stronger one of its own: `drain wait` is a FOREGROUND, connection-bound
		// hold whose entire safety model is that the slice unwedges the instant the
		// requesting process's socket closes. A request/response MCP tool has no
		// process to hold that connection open, so it could only ever return before
		// the hold began (a fabricated success) or block a dispatcher for up to half
		// an hour. Registered here so it appears in generated help and the agent
		// guide; Include is unset so it is never a Skill action and never a tool.
		//
		// It is deliberately NOT grouped into Operations: `wait` is its only
		// operation, and a one-entry group would buy a discriminator and nothing
		// else.
		"drain": {Name: "drain", Usage: "drain wait [--timeout D] [--reason TEXT]", Args: []ArgSpec{
			stringSpec("subverb", true, true, "Drain operation; the only one is `wait`", DrainWaitOperation),
			// --timeout is disambiguated HERE, in the generated help, because it reads
			// as an overall deadline and is not one: it bounds only the HELD duration,
			// not the wait to be admitted. (That wait was once bounded by --admit-timeout;
			// S13 removed the flag — a blocking wait now ends on the grant or on
			// interrupting the command, design §4/§6.)
			stringSpec("timeout", false, false, "Positive bound on the HELD duration ONLY, measured from the moment the hold begins. It does NOT bound the wait to be admitted — that wait ends when the slice is granted exclusively or you interrupt the command (Ctrl-C/SIGTERM) — so `drain wait --timeout 10s` can still queue far longer than 10s before its 10-second hold even starts. When it fires the hold is released by cgroup.kill and the exit code is confine's usual pass-through (137)"),
			stringSpec("reason", false, false, "Free-text label for WHY the slice is being held (\"deploy: slice-ceiling flip\"), rendered by `confine --list` and `aira top` so another blocked session can see what is going on. Diagnostic only: no admission decision reads it"),
		}, Run: func(ctx context.Context, args *argAccessor) (any, error) {
			_ = ctx
			_ = stringArg(args, "subverb")
			_ = stringArg(args, "timeout")
			_ = stringArg(args, "reason")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: drain is a direct CLI-only foreground verb")
		}},
		// confine-status is CLI-only, like confine and confine-reserve, and unlike
		// confine-list/confine-kill: it reads a durable filesystem record and needs
		// no daemon at all. Routing it through the daemon would make AIRA-22's
		// survivability verb depend on the component most likely to have been
		// restarted during the long pause it exists to survive.
		"confine-status": {Name: "confine-status", Usage: "confine --status [<name|supervisor-pid|scope-id>] [--owner ID] [--json]", Args: []ArgSpec{
			stringSpec("selector", false, true, "Exact detached confine name, supervisor PID, or scope ID; omit to list your own"),
			stringSpec("owner", false, false, "Caller owner identity"),
		}, Run: func(_ context.Context, args *argAccessor) (any, error) {
			_ = stringArg(args, "selector")
			_ = stringArg(args, "owner")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: confine-status is a direct CLI-only verb")
		}},
		// AIRA-196. `confine-log`/`confine-input` are `run-log`/`run-input` for a
		// DETACHED CONFINE JOB, addressed by the same selector `confine --status`
		// takes. Unlike confine-status they ARE generated actions and MCP tools:
		// nothing about reading a captured file or writing to a socket needs a
		// terminal, so there is no honest-form objection, and an agent driving a
		// long detached gate is exactly who needs them.
		//
		// Both are answered CLIENT-SIDE (cmd/aira/dispatcher.go), like confine-list
		// and confine-kill, because the record store is machine-wide and
		// project-less. The read half additionally reaches no daemon at all, which
		// is AIRA-22's survivability property and is deliberate: see ReadConfineLog.
		"confine-log": {Name: "confine-log", Usage: "confine-log <name|supervisor-pid|scope-id> [--stream out|err] [--follow --from N --tail N --full --grep PATTERN] [--owner ID] [--json]", Args: []ArgSpec{
			stringSpec("selector", true, true, "Exact detached confine name, supervisor PID, or scope ID"),
			stringSpec("stream", false, false, "Captured stream; a detached confine job captures out and err as separate files and has no merged stream (default: out)", "out", "err"),
			boolSpec("follow", false, false, "Observe until the job can produce no more output"),
			stringSpec("from", false, false, "Byte offset"),
			stringSpec("tail", false, false, "Number of bytes from the end"),
			boolSpec("full", false, false, "Waive this face's response-size cap for one read and return the whole selected window. The CLI is uncapped already, so this matters over MCP, where the reply can then be large; without it a capped read reports truncated with a next_offset to page from"),
			stringSpec("grep", false, false, "Keep only the lines of the read window matching this RE2 pattern; the byte cursor still describes the whole file"),
			stringSpec("owner", false, false, "Caller owner identity"),
		}, MCPTool: "aira_confine_log", Summary: "Read a detached confine job's captured output by its own handle.", Safety: SafetyRead, Include: true, Example: []string{"gate"}, Run: func(_ context.Context, args *argAccessor) (any, error) {
			_ = stringArg(args, "selector")
			_ = stringArg(args, "stream")
			_ = boolArg(args, "follow")
			_ = stringArg(args, "from")
			_ = stringArg(args, "tail")
			_ = boolArg(args, "full")
			_ = stringArg(args, "grep")
			_ = stringArg(args, "owner")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: confine-log requires the project-less client transport")
		}},
		"confine-input": {Name: "confine-input", Usage: "confine-input <name|supervisor-pid|scope-id> [--close] [--owner ID] [--steal]", Args: []ArgSpec{
			stringSpec("selector", true, true, "Exact detached confine name, supervisor PID, or scope ID"),
			stringSpec("data", false, false, "Base64 bytes accepted for delivery (MCP; maximum 1 MiB)"),
			boolSpec("close", false, false, "Close the job's stdin after accepted bytes"),
			boolSpec("steal", false, false, "Override foreign confine ownership"),
			stringSpec("owner", false, false, "Caller owner identity"),
		}, MCPTool: "aira_confine_input", Summary: "Send bytes accepted for delivery to a detached confine job launched with --stdin-connect.", Safety: SafetyExecute, Include: true, Example: []string{"gate", "--close"}, Run: func(_ context.Context, args *argAccessor) (any, error) {
			_ = stringArg(args, "selector")
			_ = stringArg(args, "data")
			_ = boolArg(args, "close")
			_ = boolArg(args, "steal")
			_ = stringArg(args, "owner")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: confine-input requires the project-less client transport")
		}},
		"confine-reserve": {Name: "confine-reserve", Usage: "confine-reserve --bytes N --pinned --signature S [--slice S] [--max-wait D]", Args: []ArgSpec{
			stringSpec("bytes", true, false, "Pinned byte reservation (1024-based; decimal K/M/G/T + optional i/B, e.g. 4G/4GiB/1.5GB)"),
			boolSpec("pinned", true, false, "Require the v1 pinned estimate path"),
			stringSpec("signature", true, false, "Per-test resource signature"),
			// AIRA-115: aira.slice is the default only for an UNCONFINED caller.
			// Inside a confine job the reservation is charged to THAT job's slice, so
			// a per-test sub-reservation can no longer be booked against a slice whose
			// cgroup does not hold the memory.
			stringSpec("slice", false, false, "Machine-wide cgroup slice (default: the enclosing confine job's slice, else aira.slice)"),
			// AIRA-108: say what the bound is ON. It bounds the ADMISSION WAIT and
			// nothing else; once granted, the helper holds its reservation until
			// stdin closes, which for the per-test governor is the whole life of the
			// test. Reading it as a process lifetime is what produced AIRA-108's
			// false P0 — a helper alive 52 minutes past a 300s bound was a granted
			// hold doing its job, not a violated bound.
			stringSpec("max_wait", false, false, "Bounded daemon ADMISSION wait; a granted reservation is then held until stdin closes"),
		}, Run: func(_ context.Context, args *argAccessor) (any, error) {
			_ = stringArg(args, "bytes")
			_ = boolArg(args, "pinned")
			_ = stringArg(args, "signature")
			_ = stringArg(args, "slice")
			_ = stringArg(args, "max_wait")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: confine-reserve is a direct CLI-only foreground verb")
		}},
		"confine-list": {Name: "confine-list", Usage: "confine --list [--slice S] [--owner ID] [--json]", Args: []ArgSpec{
			stringSpec("slice", false, false, "Machine-wide cgroup slice"),
			stringSpec("owner", false, false, "Caller owner identity"),
		}, MCPTool: "aira_confine_list", Summary: "List discoverable confine scopes without fabricating unreadable fields.", Safety: SafetyRead, Include: true, Example: []string{}, Run: func(_ context.Context, args *argAccessor) (any, error) {
			_ = stringArg(args, "slice")
			_ = stringArg(args, "owner")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: confine-list requires the project-less daemon transport")
		}},
		// AIRA-180 Face 2. A NEW verb rather than a flag on confine-list, matching
		// how --list and --kill are each their own verb with their own MCP tool.
		// It is project-LESS for the reason AIRA-127 already wrote down for `aira
		// top`: this history is machine-wide, and routing it through project
		// discovery would answer E_CONFIG_MISSING in most of the directories an
		// operator sizing a job is standing in — which is exactly where the four
		// sessions that motivated the ticket were standing.
		//
		// AIRA-336: bounded by default. The client selects while it joins the
		// daemon's pages and returns {subjects,total,returned,truncated,
		// distribution}; the whole history (180k subjects, 100 MB on one line,
		// measured 2026-11-14) is --direction all --limit 0.
		"confine-budget": {Name: "confine-budget", Usage: "confine --budget [--direction actionable|under|over|well|acceptable|unevaluated|all] [--limit N] [--grep TEXT] [--slice S] [--owner ID] [--json]", Args: []ArgSpec{
			stringSpec("slice", false, false, "Machine-wide cgroup slice"),
			stringSpec("owner", false, false, "Caller owner identity"),
			stringSpec("direction", false, false, "Directions to list (default actionable = under-provisioned then over-provisioned); every direction is still counted in distribution", store.ConfineBudgetDirectionChoices()...),
			stringSpec("limit", false, false, fmt.Sprintf("Rows to return, worst first (default %d; 0 = every selected row); hidden rows are counted in total/truncated", store.ConfineBudgetDefaultLimit)),
			stringSpec("grep", false, false, "Literal, case-sensitive substring of the rendered subject (kind / argv); narrows total and distribution too"),
		}, MCPTool: "aira_confine_budget", Summary: "Report observed peak RSS against the budget actually granted, and recommend (never apply) a change; the worst 50 actionable subjects by default.", Safety: SafetyRead, Include: true, Example: []string{}, Run: func(_ context.Context, args *argAccessor) (any, error) {
			_ = stringArg(args, "slice")
			_ = stringArg(args, "owner")
			_ = stringArg(args, "direction")
			_ = stringArg(args, "limit")
			_ = stringArg(args, "grep")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: confine-budget requires the project-less daemon transport")
		}},
		"confine-stats": {Name: "confine-stats", Usage: "confine --stats [--repo ID | --all] [--session OWNER] [--command KEY] [--ticket ID] [--since D] [--by command|session|outcome|slowest|wasted|oom|failed] [--limit N] [--owner ID] [--json]", Args: []ArgSpec{
			stringSpec("repo", false, false, "16-hex repository identity or 'none' (default on CLI: current repository when inside git, else all)"),
			boolSpec("all", false, false, "Query across all repositories on this machine"),
			stringSpec("session", false, false, "Filter to one session owner (or 'self' for the caller's session)"),
			stringSpec("command", false, false, "Filter to runs matching this command key or argv substring"),
			stringSpec("ticket", false, false, "Filter to runs attributed to this ticket ID"),
			stringSpec("since", false, false, "Include runs ended within this duration (e.g. 24h, 7d) or since an RFC3339 timestamp"),
			stringSpec("by", false, false, "Aggregation or listing mode (default: command)", runner.ConfineStatsByModes...),
			stringSpec("limit", false, false, "Maximum rows to return (default 20, max 1000)"),
			stringSpec("owner", false, false, "Caller owner identity"),
		}, MCPTool: "aira_confine_stats", Summary: "Summarise machine-wide confine execution history by command, session, outcome, slowest, wasted reservation, OOM, or failure.", Safety: SafetyRead, Include: true, Example: []string{"--by", "command", "--limit", "10"}, Run: func(ctx context.Context, args *argAccessor) (any, error) {
			repo := stringArg(args, "repo")
			all := boolArg(args, "all")
			session := stringArg(args, "session")
			command := stringArg(args, "command")
			ticket := stringArg(args, "ticket")
			since := stringArg(args, "since")
			by := stringArg(args, "by")
			limit := stringArg(args, "limit")
			owner := stringArg(args, "owner")
			if err := runner.ValidateConfineOwner(owner); err != nil {
				return nil, fmt.Errorf("E_CONFINE_ARGUMENT_INVALID: owner: %w", err)
			}
			filter, err := runner.ParseConfineStatsFilter(repo, all, session, command, ticket, since, by, limit, owner, time.Now().UTC())
			if err != nil {
				return nil, err
			}
			if c.store == nil {
				return nil, errors.New("E_CONFINE_UNAVAILABLE: confine-stats requires the state store or project-less daemon transport")
			}
			result, err := c.store.QueryConfineRunsStats(ctx, filter)
			if err != nil {
				return nil, err
			}
			if result.Verdict == "unevaluated" {
				return handlerData{Data: result, Verdict: "unevaluated"}, nil
			}
			return result, nil
		}},
		// AIRA-434. Read by the Tiers screen of `aira top`; CLI too, no MCP tool.
		"confine-sessions": {Name: "confine-sessions", Usage: "confine --sessions [--since D] [--owner ID] [--json]", Args: []ArgSpec{
			stringSpec("since", false, false, "Sessions with a job that ended within this duration (default "+runner.DefaultConfineSessionsSince+"; e.g. 7d) or since an RFC3339 timestamp"),
			stringSpec("owner", false, false, "Caller owner identity"),
		}, Safety: SafetyRead, Example: []string{"--since", "7d"}, Run: func(_ context.Context, args *argAccessor) (any, error) {
			_ = stringArg(args, "since")
			_ = stringArg(args, "owner")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: confine-sessions requires the project-less daemon transport")
		}},
		// AIRA-442. Read by the Stats view of `aira top`; CLI too, no MCP tool.
		"confine-trends": {Name: "confine-trends", Usage: "confine --trends [--since 1h|24h|7d] [--owner ID] [--json]", Args: []ArgSpec{
			stringSpec("since", false, false, "The window: 1h, 24h (default) or 7d"),
			stringSpec("owner", false, false, "Caller owner identity"),
		}, Safety: SafetyRead, Example: []string{"--since", "1h"}, Run: func(_ context.Context, args *argAccessor) (any, error) {
			_ = stringArg(args, "since")
			_ = stringArg(args, "owner")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: confine-trends requires the project-less daemon transport")
		}},
		// AIRA (admission-counter rebuild) S18. A NEW verb, on the SAME
		// project-less-history reasoning as confine-budget above: `aira confine
		// --dump <file>` writes the daemon's admission/utilisation records as
		// JSONL for a CI job to archive (design §12). CLI-only, like
		// confine/confine-status/confine-reserve/drain (the exclusion list
		// below): the file it writes belongs to the INVOKING process's own
		// filesystem, which is not a meaningful concept for a remote MCP
		// client. See cmd/aira/confine_dump.go for the atomic write.
		"confine-dump": {Name: "confine-dump", Usage: "confine --dump <file> [--slice S] [--owner ID]", Args: []ArgSpec{
			stringSpec("slice", false, false, "Machine-wide cgroup slice"),
			stringSpec("owner", false, false, "Caller owner identity"),
		}, Summary: "Write the daemon's admission/utilisation records as JSONL for CI archival.", Safety: SafetyRead, Run: func(_ context.Context, args *argAccessor) (any, error) {
			_ = stringArg(args, "slice")
			_ = stringArg(args, "owner")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: confine-dump is a direct CLI-only verb")
		}},
		"confine-kill": {Name: "confine-kill", Usage: "confine --kill <name|supervisor-pid|scope-id> [--steal] [--slice S] [--owner ID]", Args: []ArgSpec{
			stringSpec("selector", true, true, "Exact confine name, supervisor PID, or scope ID of a running job or of one still waiting in the admission queue"),
			boolSpec("steal", false, false, "Override unknown or foreign ownership"),
			stringSpec("slice", false, false, "Machine-wide cgroup slice"),
			stringSpec("owner", false, false, "Caller owner identity"),
		}, MCPTool: "aira_confine_kill", Summary: "Kill one ownership-checked confine job: a running job's scope is cgroup.kill'ed after populated-to-empty proof (phase running, status killed); a job still waiting for admission is cancelled before it runs (phase queued, status cancelled; its launcher exits ran=no code=U_ADMIT_CANCELLED).", Safety: SafetyExecute, Destructive: true, Include: true, Example: []string{"job"}, Run: func(_ context.Context, args *argAccessor) (any, error) {
			_ = stringArg(args, "selector")
			_ = boolArg(args, "steal")
			_ = stringArg(args, "slice")
			_ = stringArg(args, "owner")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: confine-kill requires the project-less daemon transport")
		}},
		// AIRA-309. Push one QUEUED confine job to the head of the admission
		// queue. Owner-checked exactly like confine-kill (one shared guard), and
		// answered by the same project-less daemon transport. Not destructive:
		// nothing is killed and nothing is charged — only the evaluation order
		// changes, and the push dies with the waiter (a daemon restart drops it).
		"confine-front": {Name: "confine-front", Usage: "confine --front <name|supervisor-pid|scope-id> [--steal] [--slice S] [--owner ID]", Args: []ArgSpec{
			stringSpec("selector", true, true, "Exact confine name, supervisor PID, or scope ID of a job waiting in the admission queue"),
			boolSpec("steal", false, false, "Override unknown or foreign ownership"),
			stringSpec("slice", false, false, "Machine-wide cgroup slice"),
			stringSpec("owner", false, false, "Caller owner identity"),
		}, MCPTool: "aira_confine_front", Summary: "Push one ownership-checked queued confine job to the front of the admission queue; it then holds every job behind it until it fits (latest push goes first; a daemon restart drops pushes).", Safety: SafetyExecute, Include: true, Example: []string{"job"}, Run: func(_ context.Context, args *argAccessor) (any, error) {
			_ = stringArg(args, "selector")
			_ = boolArg(args, "steal")
			_ = stringArg(args, "slice")
			_ = stringArg(args, "owner")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: confine-front requires the project-less daemon transport")
		}},
		// AIRA-381. Set one session's admission order tier (runner.SessionTiers),
		// machine-wide, so no slice. CLI and `aira top` only: no MCPTool, and the
		// name is in the CLI-only exclusion list below (the drain/install
		// precedent), so it is in generated help and the agent guide but never a
		// Skill action or MCP tool. The owner sets tiers; agents do not.
		"confine-session-tier": {Name: "confine-session-tier", Usage: "confine-session-tier <session-owner> <" + strings.Join(runner.SessionTierNames(), "|") + "> [--owner ID]", Args: []ArgSpec{
			stringSpec("session", true, true, "The session's full owner string, exactly as a job's scope id carries it (see `aira confine --list`): an AIRA_CONFINE_OWNER name, an agent session owner such as cc-<session id> or codex-<session id>, a worktree id or @cwd-<dir>"),
			stringSpec("tier", true, true, "The session's tier, considered first to last: "+strings.Join(runner.SessionTierNames(), ", ")+"; "+runner.SessionTierMedium.String()+" (the default) removes the mark", runner.SessionTierNames()...),
			stringSpec("owner", false, false, "Caller owner identity (the setter, for the audit line)"),
		}, Safety: SafetyExecute, Example: []string{"field", runner.SessionTierHigh.String()}, Run: func(_ context.Context, args *argAccessor) (any, error) {
			_ = stringArg(args, "session")
			_ = stringArg(args, "tier")
			_ = stringArg(args, "owner")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: confine-session-tier requires the project-less daemon transport")
		}},
		// AIRA-312. Lower the admission-ledger reserve of one RUNNING confine job,
		// owner-checked like confine-kill (one shared guard) and answered by the
		// same project-less daemon transport. Ledger only: the job's memory.max is
		// never written. Not destructive: nothing is killed; the job keeps running
		// under the cap it was launched with.
		"confine-resize": {Name: "confine-resize", Usage: "confine --resize <name|supervisor-pid|scope-id> --memory-reserve SZ [--steal] [--slice S] [--owner ID]", Args: []ArgSpec{
			stringSpec("selector", true, true, "Exact confine name, supervisor PID, or scope ID of a running (admitted) job"),
			stringSpec("memory_reserve", true, false, "New admission reserve, the --memory-reserve size grammar (1024-based; e.g. 2G/512M; a bare number is bytes; at least 1MiB): strictly below the job's current reserve and at or above its live memory use, which the daemon reads from the job's cgroup (refused when that cannot be read)"),
			boolSpec("steal", false, false, "Override unknown or foreign ownership"),
			stringSpec("slice", false, false, "Machine-wide cgroup slice"),
			stringSpec("owner", false, false, "Caller owner identity"),
		}, MCPTool: "aira_confine_resize", Summary: "Lower one ownership-checked running confine job's admission reserve.", Safety: SafetyExecute, Include: true, Example: []string{"job", "--memory-reserve", "2G"}, Run: func(_ context.Context, args *argAccessor) (any, error) {
			_ = stringArg(args, "selector")
			_ = stringArg(args, "memory_reserve")
			_ = boolArg(args, "steal")
			_ = stringArg(args, "slice")
			_ = stringArg(args, "owner")
			return nil, errors.New("E_CONFINE_UNAVAILABLE: confine-resize requires the project-less daemon transport")
		}},
		// AIRA-106. The daemon-subsystem mode flags are listed here because this
		// table IS the generated help: an operator reading `aira help install` could
		// not otherwise discover how to flip either memory subsystem. (--watchdog
		// and --watchdog-interval have been accepted by the install parser since
		// AIRA-62 and were simply never described.) Omitting a mode flag PRESERVES
		// whatever the installed unit declares rather than resetting it, which is
		// why each description says so.
		"install": {Name: "install", Usage: "install [--memory-max SZ] [--memory-high SZ] [--ci[=shim|direct|auto]] [--watchdog MODE] [--watchdog-interval D] [--slice-ceiling MODE] [--pin-charge MODE] [--pin-charge-factor F] [--small-lane SIZE|off] [--small-lane-job-max SIZE] [--cpu-slots-per-core R] [--claude-usage-mod[=off]] [--board-hooks[=all|off|LIST]] [--board-wake=on|off] [--register-project DIR] [--allow-overcommit] [--dry-run] [--status]", Args: []ArgSpec{
			stringSpec("memory_max", false, false, "aira.slice MemoryMax (<N>G)"),
			boolSpec("ci", false, false, "Dedicated CI worker: bare --ci sizes real-slice from MemAvailable; --ci=direct installs real-slice onto a pre-delegated cgroup v2 aira.slice without systemd; --ci=shim uses advisory ledger; --ci=auto probes systemd > direct cgroup v2 > ci-shim"),
			stringSpec("memory_high", false, false, "aira.slice MemoryHigh (<N>G); omitted keeps the installed value, unless --memory-max or --ci sets a new maximum (then derived from it)"),
			stringSpec("watchdog", false, false, "Memory-watchdog mode; omitted keeps the installed value", "off", "observe", "enforce"),
			stringSpec("watchdog_interval", false, false, "Memory-watchdog sample interval in [1s,30s); omitted keeps the installed value"),
			stringSpec("slice_ceiling", false, false, "Dynamic slice-ceiling mode; omitted keeps the installed value, or enforce when no installed value is readable", "off", "observe", "enforce"),
			stringSpec("pin_charge", false, false, "Pinned-job charge discount (AIRA-324): enforce books a scope-backed --memory-reserve job at factor x its pin while its cap stays the pin, granting it only when the full pin fits real free memory; observe books the pin and logs what enforce would book; omitted keeps the installed value, or observe when no installed value is readable", "off", "observe", "enforce"),
			stringSpec("pin_charge_factor", false, false, "Pinned-job charge factor, a decimal from 0.5 to 1 with at most two places (1 books the pin); omitted keeps the installed value, or 0.8"),
			stringSpec("small_lane", false, false, ConfineSmallLaneGuidance+" The lane's size, a size such as 4G or off; omitted keeps the installed value, or 4G; always off with --ci in any form"),
			stringSpec("small_lane_job_max", false, false, "Small-job lane job maximum: jobs booking at most this size use the lane, from 1M to the lane's size; omitted keeps the installed value, or 1G"),
			stringSpec("cpu_slots_per_core", false, false, "CPU admission slots per core R, 1-64 (default 2): the daemon's CPU ceiling is R x NumCPU; omitted keeps the recorded value; refused with --stage=start and --status"),
			boolSpec("claude_usage_mod", false, false, "Opt in: install the fixed aira-usage Claude Code mod into ~/.claude/skills/aira-usage/ (--claude-usage-mod=off removes only the files aira wrote). The mod reports each turn's token counters and the session id (never prompts or file contents) to `aira spend add`; omitted leaves an installed mod untouched; refused with --stage=start and --status"),
			stringSpec("board_hooks", false, false, "Opt in: install `aira msg hook-check` board notification hooks (run at a prompt and at a turn end, and in Claude Code also at a session start) (bare auto-detects ~/.claude, ~/.gemini, ~/.codex, ~/.config/opencode; =all installs all; =off removes only aira-managed hooks; =claude,agy,codex,opencode targets specific harnesses); omitted leaves installed hooks untouched; refused with --stage=start, --register-project, and --status"),
			stringSpec("board_wake", false, false, "Given alone, as =off or =on: tells the running daemon whether to wake a stopped session for a direct board message (default on). Installs nothing; turn notices go on", "on", "off"),
			stringSpec("register_project", false, false, "Record a configured project root in $XDG_CONFIG_HOME/aira/installs.json (honors --dry-run)"),
			boolSpec("allow_overcommit", false, false, "Acknowledge coexistence with capped whale.slice"),
			boolSpec("dry_run", false, false, "Render units and planned actions without mutation"),
			boolSpec("status", false, false, "Report each installed and live facet honestly"),
		}, Run: func(ctx context.Context, args *argAccessor) (any, error) {
			_ = ctx
			_ = stringArg(args, "memory_max")
			_ = boolArg(args, "ci")
			_ = stringArg(args, "memory_high")
			_ = stringArg(args, "watchdog")
			_ = stringArg(args, "watchdog_interval")
			_ = stringArg(args, "slice_ceiling")
			_ = stringArg(args, "pin_charge")
			_ = stringArg(args, "pin_charge_factor")
			_ = stringArg(args, "small_lane")
			_ = stringArg(args, "small_lane_job_max")
			_ = stringArg(args, "cpu_slots_per_core")
			_ = boolArg(args, "claude_usage_mod")
			_ = stringArg(args, "board_hooks")
			_ = stringArg(args, "board_wake")
			_ = stringArg(args, "register_project")
			_ = boolArg(args, "allow_overcommit")
			_ = boolArg(args, "dry_run")
			_ = boolArg(args, "status")
			return nil, errors.New("E_INSTALL_UNAVAILABLE: install is a direct CLI-only systemd mutation verb")
		}},
		"reconcile": {Name: "reconcile", Usage: "reconcile [--rebuild]", Args: []ArgSpec{boolSpec("rebuild", false, false, "Rebuild derived indexes")}, MCPTool: "aira_reconcile", Run: func(ctx context.Context, args *argAccessor) (any, error) {
			err := c.store.Reconcile(ctx)
			if err != nil && boolArg(args, "rebuild") && store.ErrorCode(err) == "E_STATE_NOT_OWNER" {
				// AIRA-301: in a repository with no owner marker the replay is
				// refused until a Rebuild has absorbed the log and claimed it,
				// which is what --rebuild is for, so it runs first here. Over
				// another state's or an unreadable marker, Rebuild refuses with
				// its own text.
				if rebuildErr := c.store.Rebuild(ctx); rebuildErr != nil {
					if store.ErrorCode(rebuildErr) == "U_INDEX_UNESTABLISHED" {
						return handlerData{Data: map[string]any{"reconciled": false}, Verdict: "unevaluated"}, nil
					}
					return nil, rebuildErr
				}
				err = c.store.Reconcile(ctx)
			}
			if err != nil {
				return nil, err
			}
			if boolArg(args, "rebuild") {
				if err := c.store.Rebuild(ctx); err != nil {
					if store.ErrorCode(err) == "U_INDEX_UNESTABLISHED" {
						return handlerData{Data: map[string]any{"reconciled": true}, Verdict: "unevaluated"}, nil
					}
					return nil, err
				}
			}
			return map[string]any{"reconciled": true}, nil
		}},
		// AIRA-73: the retire half of the crash matrix's "explicit
		// materialise/retire resolution". Named intent-retire rather than
		// retire so it cannot be confused with the ticket status of the same
		// word (`aira mv AIRA-1 retired`).
		"intent-retire": {Name: "intent-retire", Usage: "intent-retire <seq|reconcile:<worktree>:<seq>|path>",
			Args:    []ArgSpec{stringSpec("selector", true, true, "Outbox sequence, reconciliation finding key, or the intent's path (a relative path resolves against the worktree root)")},
			MCPTool: "aira_intent_retire", Run: func(ctx context.Context, args *argAccessor) (any, error) {
				result, err := c.store.RetireIntent(ctx, stringArg(args, "selector"))
				if err != nil {
					return nil, err
				}
				data := map[string]any{"retired": true, "seq": result.Seq, "path": result.Path, "verb": result.Verb}
				if result.AllocationID != "" {
					data["allocation_id"] = result.AllocationID
				}
				return mutationData(data, result.Event), nil
			}},
		"check": {Name: "check", Usage: "check", Args: []ArgSpec{}, MCPTool: "aira_check", Run: func(ctx context.Context, _ *argAccessor) (any, error) {
			return c.store.Check(ctx)
		}},
	}
	applyDispatchMetadata(verbs)
	return verbs
}

func applyDispatchMetadata(verbs map[string]verbSpec) {
	metadata := map[string]verbMetadata{
		"init":   {summary: "Initialise AIRA for the current project", safety: SafetyReconcile, example: []string{"--project", "demo", "--prefix", "DEMO"}},
		"eject":  {summary: "Deregister a project after durability and live-state checks", safety: SafetyReconcile, destructive: true, example: []string{"--prefix", "AIRA", "--force"}},
		"id":     {summary: "Allocate the next ticket identifier", safety: SafetyMutate, example: []string{"AIRA"}},
		"create": {summary: "Create a ticket", safety: SafetyMutate, example: []string{"AIRA ticket", "--kind", "feature", "--severity", "P1", "--body", "body", "--label", "label"}},
		"rant": {summary: "Capture and review agent friction", safety: SafetyMutate, operations: []OperationSpec{
			{Name: "capture", Summary: "Capture unfiltered friction", Safety: SafetyMutate, Args: []OperationArg{{Name: "text", Required: true}, {Name: "tags"}, {Name: "severity"}, {Name: "refs"}, {Name: "idempotency_key"}, {Name: "project"}, {Name: "prefix"}}, Example: []string{"capture", "slow tests wasted a retry", "--tag", "slow-tests"}},
			{Name: "ls", Summary: "List one page of rants (default: unreviewed, oldest first, 50 compact rows) with total, truncated and next_since; or aggregate every rant with --by", Safety: SafetyRead, Args: []OperationArg{{Name: "by"}, {Name: "status"}, {Name: "severity_filter"}, {Name: "tags"}, {Name: "actor"}, {Name: "grep"}, {Name: "since"}, {Name: "limit"}, {Name: "newest"}, {Name: "full"}, {Name: "project"}, {Name: "prefix"}}, Example: []string{"ls", "--status", "all", "--grep", "flaky", "--limit", "20"}},
			{Name: "get", Summary: "Read one rant including untrusted prose", Safety: SafetyRead, Args: []OperationArg{{Name: "selector", Required: true}, {Name: "project"}, {Name: "prefix"}}, Example: []string{"get", "RANT-1"}},
			{Name: "review", Summary: "Append a review observation", Safety: SafetyMutate, Args: []OperationArg{{Name: "selector", Required: true}, {Name: "outcome"}, {Name: "note"}, {Name: "resolved_by"}, {Name: "project"}, {Name: "prefix"}}, Example: []string{"review", "RANT-1", "--outcome", "planned"}},
			{Name: "redact", Summary: "Tombstone a secret-bearing rant body", Safety: SafetyMutate, Destructive: true, Args: []OperationArg{{Name: "selector", Required: true}, {Name: "project"}, {Name: "prefix"}}, Example: []string{"redact", "RANT-1"}},
		}},
		"show":      {summary: "Show one ticket", safety: SafetyRead, example: []string{"AIRA-1", "--fields", "id"}},
		"review":    {summary: "Assemble a review briefing", safety: SafetyRead, example: []string{"AIRA-1", "--paths", "internal/store/store.go,docs/x.md"}},
		"grep":      {summary: "Search indexed tickets, findings, and rants", safety: SafetyRead, example: []string{"ticket", "--kind", "ticket", "--by", "kind", "--fields", "id"}},
		"import":    {summary: "Import findings, or id-preserving tickets with --tickets, from a JSONL file", safety: SafetyMutate, example: []string{"tickets.jsonl", "--tickets"}},
		"claim":     {summary: "Claim a ticket lease", safety: SafetyLease, example: []string{"AIRA-1", "--steal", "--actor", "codex"}},
		"release":   {summary: "Release a ticket lease", safety: SafetyLease, example: []string{"AIRA-1", "--token", "token"}},
		"heartbeat": {summary: "Renew a ticket lease", safety: SafetyLease, example: []string{"AIRA-1", "--token", "token"}},
		"lease": {summary: "List held ticket leases", safety: SafetyRead, operations: []OperationSpec{
			{Name: "ls", Summary: "List held ticket leases", Safety: SafetyRead, Args: nil, Example: []string{"ls"}},
		}},
		"touch":  {summary: "Record ticket area ownership", safety: SafetyMutate, example: []string{"AIRA-1", "**/*.go", "--token", "token"}},
		"unlink": {summary: "Remove a ticket relation", safety: SafetyMutate, example: []string{"AIRA-1", "blocks", "AIRA-2"}},
		// AIRA-176. The example is a bare ticket ID because that is the whole
		// start-of-work form; audit takes no example because every selector it
		// could name is repository-specific and a fixed one would not run.
		"worktree-register": {summary: "Declare which ticket this checkout is being worked for", safety: SafetyMutate, example: []string{"AIRA-1"}},
		"worktree-audit":    {summary: "Classify every checkout's git state against its ticket, recomputed live", safety: SafetyRead, example: []string{}},
		"ready":             {summary: "List tickets ready to work on", safety: SafetyRead, example: []string{"--list"}},
		"list":              {summary: "List tickets", safety: SafetyRead, example: []string{"kind:feature", "--by", "status", "--fields", "id"}},
		"count":             {summary: "Count tickets by a dimension", safety: SafetyRead, example: []string{"kind:feature", "--by", "status"}},
		"set":               {summary: "Set a ticket field", safety: SafetyMutate, example: []string{"AIRA-1", "status=planned"}},
		"mv":                {summary: "Move a ticket to a new status", safety: SafetyMutate, example: []string{"AIRA-1", "planned"}},
		"git": {summary: "Run a bounded authenticated git network operation", safety: SafetyExecute, operations: []OperationSpec{
			{Name: "clone", Summary: "Clone a remote repository", Safety: SafetyExecute, Args: []OperationArg{{Name: "url", Required: true}, {Name: "dir"}}, Example: []string{"clone", "file:///repo", "repo"}},
			{Name: "fetch", Summary: "Fetch remote refs", Safety: SafetyExecute, Args: []OperationArg{{Name: "remote"}, {Name: "refspecs"}}, Example: []string{"fetch", "origin"}},
			{Name: "push", Summary: "Push explicit refs", Safety: SafetyExecute, Args: []OperationArg{{Name: "remote"}, {Name: "refspecs"}}, Example: []string{"push", "origin", "--", "HEAD:main"}},
			{Name: "ls-remote", Summary: "List remote refs", Safety: SafetyExecute, Args: []OperationArg{{Name: "remote"}, {Name: "refspecs"}}, Example: []string{"ls-remote", "origin"}},
		}},
		"confine":          {summary: "Run a foreground subprocess in a machine-wide confined slice. " + ConfinePrioritySummary + ". " + ConfineSmallLaneSummary, safety: SafetyExecute, example: []string{"--", "go", "test", "./..."}},
		"confine-reserve":  {summary: "Hold one daemon-only pinned confine reservation", safety: SafetyExecute, example: []string{"--bytes", "512M", "--pinned", "--signature", "pytest:test_example.py::test_case"}},
		"confine-list":     {summary: "List discoverable confine scopes without fabricating unreadable fields", safety: SafetyRead, example: []string{}},
		"confine-budget":   {summary: "Report observed peak RSS against the budget actually granted, and recommend (never apply) a change; the worst 50 actionable subjects by default", safety: SafetyRead, example: []string{}},
		"confine-stats":    {summary: "Summarise machine-wide confine execution history by command, session, outcome, slowest, wasted reservation, OOM, or failure", safety: SafetyRead, example: []string{"--by", "command", "--limit", "10"}},
		"confine-sessions": {summary: "List the sessions that ran a confined job lately, and the last job of each session with a tier: names, repositories, last job. `aira top`'s Tiers view is the live form", safety: SafetyRead, example: []string{"--since", "7d"}},
		"confine-trends":   {summary: "Summarise the recorded utilisation, queue depth, admission waits and job ends over the last hour, day or week; no command text. `aira top`'s Stats view is the live form", safety: SafetyRead, example: []string{"--since", "1h"}},
		// AIRA (admission-counter rebuild) S18. CLI-only (see the Include
		// exclusion list below): the target file belongs to the invoking
		// process's own filesystem.
		"confine-dump":  {summary: "Write the daemon's admission/utilisation records as JSONL for CI archival", safety: SafetyRead, example: []string{}},
		"confine-kill":  {summary: "Kill one ownership-checked confine job: a running job's scope is cgroup.kill'ed after populated-to-empty proof (phase running, status killed); a job still waiting for admission is cancelled before it runs (phase queued, status cancelled; its launcher exits ran=no code=U_ADMIT_CANCELLED); prefer it to kill, pkill and killall for anything launched through aira confine", safety: SafetyExecute, destructive: true, example: []string{"job"}},
		"confine-front": {summary: "Push one ownership-checked queued confine job to the front of the admission queue", safety: SafetyExecute, example: []string{"job"}},
		// AIRA-381. CLI-only (the exclusion list below): the owner sets tiers.
		"confine-session-tier": {summary: "Set a session's admission order tier (queue order only). Set by the owner from `aira top`; agents do not set tiers", safety: SafetyExecute, example: []string{"field", runner.SessionTierHigh.String()}},
		// AIRA-312. The caveats live in the summary because this is the text every
		// generated face publishes: ledger only, the cap is unchanged, the
		// OOM-steering budget drops with the reserve, and any re-declare undoes it.
		"confine-resize": {summary: "Lower one ownership-checked running confine job's admission reserve (reduce only, never below its live memory use). Ledger only: its memory.max cap is unchanged, so the ledger can under-count what it may still use by up to the reduction; its OOM-steering budget drops with it, so a later overrun makes it the preferred OOM victim; any re-declare drops it: a daemon reconnect restores the booking the job was granted with (a pin-charge-discounted booking stays discounted), a daemon restart books the full pin", safety: SafetyExecute, example: []string{"job", "--memory-reserve", "2G"}},
		"confine-status": {summary: "Report a detached confine job's durable outcome without fabricating one", safety: SafetyRead, example: []string{"gate"}},
		// AIRA-196. Unlike confine/confine-status these ARE included: reading a
		// captured file and writing to a job's stdin socket both have honest
		// request/response forms, and an agent driving a detached gate needs them.
		"confine-log":   {summary: "Read a detached confine job's captured output by its own handle", safety: SafetyRead, example: []string{"gate"}},
		"confine-input": {summary: "Send bytes accepted for delivery to a detached confine job launched with --stdin-connect", safety: SafetyExecute, example: []string{"gate", "--close"}},
		// AIRA-185. Excluded from Include below for the same reason confine is, and
		// one stronger: a connection-bound foreground hold cannot be a
		// request/response tool without either fabricating success or blocking a
		// dispatcher for up to half an hour. The example is real and runnable.
		"drain":     {summary: "Hold the slice empty for a deploy, reusing exclusive-mode admission", safety: SafetyExecute, example: []string{"wait", "--reason", "deploy"}},
		"install":   {summary: "Install and inspect the AIRA-owned confinement slice. " + ConfineSmallLaneSummary, safety: SafetyExecute, example: []string{"--status"}},
		"reconcile": {summary: "Reconcile derived project state", safety: SafetyReconcile, example: []string{"--rebuild"}},
		// The example is the bare-sequence form on purpose: the finding-key form
		// names a worktree, so no fixed example of it can be a working command in
		// an arbitrary checkout. Usage and the arg description carry all three
		// forms.
		"intent-retire": {summary: "Abandon one conflicted pending path intent without touching the working tree", safety: SafetyReconcile, destructive: true, example: []string{"7"}},
		"check":         {summary: "Check project consistency", safety: SafetyReconcile, example: []string{}},
		"insights": {summary: "Read honest drillable insight gauges", safety: SafetyRead, operations: []OperationSpec{
			{Name: "ls", Summary: "List registered insight gauges", Safety: SafetyRead, Args: nil, Example: []string{"ls"}},
			{Name: "show", Summary: "Compute one or all live insight gauges", Safety: SafetyRead, Args: []OperationArg{{Name: "name"}}, Example: []string{"show", "reviewer-verdict-ratio"}},
		}},
		"test-report": {summary: "Archive and compare test reports", safety: SafetyRead, operations: []OperationSpec{
			{Name: "add", Summary: "Ingest a test report", Safety: SafetyMutate, Args: []OperationArg{{Name: "format", Required: true}, {Name: "raw", Required: true}, {Name: "ticket"}, {Name: "phase"}, {Name: "commit"}, {Name: "branch"}, {Name: "suite"}, {Name: "config"}, {Name: "env_digest"}, {Name: "shard"}, {Name: "retry"}}, Example: []string{"add", "--format", "go-json"}},
			{Name: "ls", Summary: "List archived test reports", Safety: SafetyRead, Args: []OperationArg{{Name: "selector"}}, Example: []string{"ls"}},
			{Name: "show", Summary: "Show one archived test report", Safety: SafetyRead, Args: []OperationArg{{Name: "selector", Required: true}}, Example: []string{"show", "TR-1"}},
			{Name: "flaky", Summary: "Compute three-state flaky evidence", Safety: SafetyRead, Args: []OperationArg{{Name: "selector"}, {Name: "explain"}, {Name: "all"}}, Example: []string{"flaky", "--all"}},
		}},
		"spend": {summary: "Record and list raw compute events", safety: SafetyMutate, operations: []OperationSpec{
			{Name: "add", Summary: "Ingest one compute event. --turn-id (needs --session) makes the add idempotent per source+session+agent while the row is retained: an identical retry returns the original row with duplicate:true, a retry that differs in counters, model, provider, reported total, cost, reasoning subset, declared ticket or phase is refused with E_COMPUTE_TURN_CONFLICT. --resolve-ticket (when no --ticket) stamps the ticket from the one LIVE lease this worktree holds: ticket_status lease-held means only that, at ingest time, this worktree held a live lease on that ticket; it does NOT say this session did the work, and a turn just before a claim or after a release gets the neighbouring state. A lease expires after its TTL unless `aira heartbeat` renews it, and only leases held by the worktree of the --scope-dir count, so an unrenewed or other-worktree claim reads none. No live lease is none, two or more is unevaluated (never a pick); rows written without --ticket or --resolve-ticket read as unknown", Safety: SafetyMutate, Args: []OperationArg{{Name: "provider", Required: true}, {Name: "model", Required: true}, {Name: "source", Required: true}, {Name: "ticket"}, {Name: "phase"}, {Name: "at"}, {Name: "session"}, {Name: "agent"}, {Name: "turn-id"}, {Name: "resolve-ticket"}, {Name: "raw"}, {Name: "usage-file"}, {Name: "bucket"}, {Name: "total"}, {Name: "cost-usd"}, {Name: "reasoning-subset"}}, Example: []string{"add", "--provider", "openai", "--model", "gpt-5", "--source", "manual", "--bucket", "fresh_input=700", "--bucket", "cache_read=300", "--bucket", "output=200", "--total", "1200", "--reasoning-subset"}},
			{Name: "ls", Summary: "List raw compute events. --session filters to one session. --by session sums the four buckets per session+ticket+ticket_status (a bucket no turn reported stays absent, not 0; turns counts the rows); every total is an OBSERVED subtotal, a lower bound: dropped deliveries, missing counters and retention all subtract, and no rows cannot tell never-ran from mod-not-loaded", Safety: SafetyRead, Args: []OperationArg{{Name: "query"}, {Name: "by"}, {Name: "session"}}, Example: []string{"ls", "provider:openai", "--by", "phase"}},
		}},
		"quota": {summary: "Record and list raw quota snapshots", safety: SafetyMutate, operations: []OperationSpec{
			{Name: "add", Summary: "Record one quota snapshot", Safety: SafetyMutate, Args: []OperationArg{{Name: "provider", Required: true}, {Name: "source"}, {Name: "at"}, {Name: "used"}, {Name: "limit"}, {Name: "remaining"}, {Name: "reset-at"}, {Name: "window"}}, Example: []string{"add", "--provider", "openai", "--source", "manual", "--used", "10", "--limit", "100"}},
			{Name: "ls", Summary: "List raw quota snapshots", Safety: SafetyRead, Args: []OperationArg{{Name: "query"}}, Example: []string{"ls", "provider:openai"}},
		}},
	}
	metadata["find"] = verbMetadata{summary: "Manage review findings", safety: SafetyMutate, operations: []OperationSpec{
		{Name: "add", Summary: "Add a review finding", Safety: SafetyMutate, Args: []OperationArg{
			{Name: "ticket", Required: true}, {Name: "category"}, {Name: "severity"}, {Name: "verdict"}, {Name: "source"}, {Name: "message"},
			{Name: "file"}, {Name: "line"}, {Name: "requirement"},
		}, Example: []string{"add", "AIRA-1", "--category", "bug", "--severity", "P1", "--verdict", "confirmed", "--source", "codex", "--message", "bad", "--file", "x.go:12", "--requirement", "REQ-1"}},
		{Name: "ls", Summary: "List review findings", Safety: SafetyRead, Args: []OperationArg{{Name: "query"}, {Name: "by"}, {Name: "fields"}}, Example: []string{"ls", "subtype:any", "--by", "source", "--fields", "id"}},
		{Name: "show", Summary: "Show one review finding", Safety: SafetyRead, Args: []OperationArg{{Name: "selector", Required: true}}, Example: []string{"show", "f-1"}},
		{Name: "set", Summary: "Set a review finding disposition", Safety: SafetyMutate, Args: []OperationArg{{Name: "selector", Required: true}, {Name: "disposition"}, {Name: "reason"}, {Name: "actor"}}, Example: []string{"set", "f-1", "--disposition", "waived", "--reason", "accepted", "--actor", "human"}},
	}}
	metadata["req"] = verbMetadata{summary: "Manage requirements", safety: SafetyMutate, operations: []OperationSpec{
		{Name: "add", Summary: "Add a requirement", Safety: SafetyMutate, Args: []OperationArg{{Name: "text", Required: true}, {Name: "status"}}, Example: []string{"add", "The system must remain correct.", "--status", "planned"}},
		{Name: "ls", Summary: "List requirements", Safety: SafetyRead, Args: []OperationArg{{Name: "fields"}}, Example: []string{"ls", "--fields", "id"}},
		{Name: "show", Summary: "Show one requirement", Safety: SafetyRead, Args: []OperationArg{{Name: "selector", Required: true}}, Example: []string{"show", "AR-1"}},
		{Name: "set", Summary: "Set a requirement status", Safety: SafetyMutate, Args: []OperationArg{{Name: "selector", Required: true}, {Name: "status", Required: true}}, Example: []string{"set", "AR-1", "--status", "built"}},
		{Name: "import", Summary: "Import a requirements registry preserving IDs", Safety: SafetyMutate, Args: []OperationArg{{Name: "file", Required: true}}, Example: []string{"import", "REQUIREMENTS.md"}},
	}}
	metadata["link"] = verbMetadata{summary: "Manage ticket relations", safety: SafetyMutate, operations: []OperationSpec{
		{Name: "link", Summary: "Create a ticket relation", Safety: SafetyMutate, Args: []OperationArg{{Name: "from", Required: true}, {Name: "kind", Required: true}, {Name: "to", Required: true}}, Example: []string{"AIRA-1", "blocks", "AIRA-2"}},
		{Name: "list", Summary: "List ticket relations", Safety: SafetyRead, Args: []OperationArg{{Name: "selector", Required: true}}, Example: []string{"ls", "AIRA-1"}},
	}}
	for name, spec := range verbs {
		if name == "help" {
			continue
		}
		entry, ok := metadata[name]
		if !ok {
			panic("missing dispatch metadata for " + name)
		}
		// AIRA-185 adds "drain" to the CLI-only exclusion list. See its descriptor:
		// a foreground, connection-bound hold has no honest request/response form.
		spec.Summary, spec.Safety, spec.Destructive, spec.Include = entry.summary, entry.safety, entry.destructive,
			// AIRA S18 adds confine-dump to the CLI-only exclusion set: it writes a
			// file on the invoking process's own filesystem, which a remote MCP
			// client cannot meaningfully name, the same local-affinity reason
			// confine/confine-status/confine-reserve/drain are excluded.
			name != "confine" && name != "confine-reserve" && name != "confine-status" && name != "confine-dump" && name != "drain" && name != "install" &&
				// AIRA-381: the owner sets session tiers from `aira top` or the CLI;
				// no MCP tool or Skill action reaches it (L6).
				name != "confine-session-tier" && name != "confine-sessions" && name != "confine-trends"
		spec.Example = copyExample(entry.example)
		spec.Operations = append([]OperationSpec(nil), entry.operations...)
		verbs[name] = spec
	}
}

type verbMetadata struct {
	summary     string
	safety      SafetyClass
	destructive bool
	example     []string
	operations  []OperationSpec
}

func (c *Core) Help() []map[string]string {
	initStaticMeta()
	return cloneHelpEntries(cachedHelpEntries)
}

func stringArg(args *argAccessor, key string) string {
	if args == nil {
		return ""
	}
	value, _ := args.record(key).(string)
	return value
}

func parseRantSince(value string) (int64, error) {
	if strings.TrimSpace(value) == "" {
		return 0, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed < 0 {
		return 0, fmt.Errorf("E_RANT_INVALID: rant ls --since %q is invalid; it requires a non-negative integer", value)
	}
	return parsed, nil
}

func parseRantRefs(values []string) ([]domain.RantRef, error) {
	refs := make([]domain.RantRef, 0, len(values))
	for _, value := range values {
		ref, err := parseRantRef(value)
		if err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

func parseRantRef(value string) (domain.RantRef, error) {
	kind, id, ok := strings.Cut(strings.TrimSpace(value), ":")
	if !ok {
		return domain.RantRef{}, errors.New(domain.CodeRantRefInvalid + ": reference must be kind:id")
	}
	ref := domain.RantRef{Kind: domain.RantRefKind(strings.ToLower(kind)), ID: id}
	if err := ref.Validate(); err != nil {
		return domain.RantRef{}, err
	}
	return ref, nil
}

func usageArgs(args *argAccessor, provider string) (domain.RawUsage, error) {
	reasoningSubset := boolArg(args, "reasoning-subset")
	_ = args.record("usage-file")
	rawValue := args.record("raw")
	bucketValues := stringSlice(args, "bucket")
	hasPayload := false
	var payload []byte
	switch value := rawValue.(type) {
	case []byte:
		payload = value
		hasPayload = len(value) > 0
	case string:
		payload = []byte(value)
		hasPayload = strings.TrimSpace(value) != ""
	}
	if hasPayload && len(bucketValues) > 0 {
		return domain.RawUsage{}, errors.New(domain.ComputeCodeInvalid + ": payload and --bucket are mutually exclusive")
	}
	var raw domain.RawUsage
	if hasPayload {
		parsed, err := domain.ParseUsagePayload(provider, payload)
		if err != nil {
			return domain.RawUsage{}, err
		}
		raw = parsed
	} else if len(bucketValues) > 0 {
		buckets := domain.ComputeBuckets{}
		seen := map[string]bool{}
		for _, item := range bucketValues {
			key, value, ok := strings.Cut(item, "=")
			if !ok || key == "" || seen[key] {
				return domain.RawUsage{}, errors.New(domain.ComputeCodeInvalid + ": bucket must be a unique K=V")
			}
			seen[key] = true
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil || parsed < 0 {
				return domain.RawUsage{}, errors.New(domain.ComputeCodeInvalid + ": bucket values must be non-negative int64")
			}
			cell := &parsed
			switch key {
			case "fresh_input":
				buckets.FreshInput = cell
			case "cache_read":
				buckets.CacheRead = cell
			case "cache_write":
				buckets.CacheWrite = cell
			case "output":
				buckets.Output = cell
			case "reasoning":
				buckets.Reasoning = cell
			default:
				return domain.RawUsage{}, fmt.Errorf("%s: unknown bucket %q", domain.ComputeCodeInvalid, key)
			}
		}
		raw.Buckets, raw.ReasoningSubset = &buckets, reasoningSubset
	} else {
		return domain.RawUsage{}, errors.New(domain.ComputeCodeInvalid + ": exactly one usage input is required")
	}
	if total, present, err := optionalIntArg(args, "total"); err != nil {
		return domain.RawUsage{}, err
	} else if present {
		raw.ReportedTotal = &total
	}
	return raw, nil
}

func optionalIntArg(args *argAccessor, name string) (int64, bool, error) {
	if !args.present(name) {
		return 0, false, nil
	}
	value := args.values[name]
	var text string
	switch typed := value.(type) {
	case string:
		text = typed
	case int:
		return int64(typed), true, nil
	case int64:
		return typed, true, nil
	case float64:
		if typed != float64(int64(typed)) {
			return 0, true, fmt.Errorf("%s: %s must be an integer", domain.ComputeCodeInvalid, name)
		}
		return int64(typed), true, nil
	default:
		return 0, true, fmt.Errorf("%s: %s must be an integer", domain.ComputeCodeInvalid, name)
	}
	parsed, err := strconv.ParseInt(text, 10, 64)
	if err != nil || parsed < 0 {
		return 0, true, fmt.Errorf("%s: %s must be a non-negative int64", domain.ComputeCodeInvalid, name)
	}
	return parsed, true, nil
}

func optionalFloatArg(args *argAccessor, name string) (float64, bool, error) {
	if !args.present(name) {
		return 0, false, nil
	}
	value := stringArg(args, name)
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || parsed < 0 {
		return 0, true, fmt.Errorf("%s: %s must be a non-negative number", domain.ComputeCodeInvalid, name)
	}
	return parsed, true, nil
}

// spendObservedBasis labels every per-session total. They are lower bounds on
// what the session spent: a delivery that was dropped (daemon down, timeout), a
// counter the source never reported, and retention eviction all subtract. "No
// rows" cannot distinguish "never ran" from "mod not loaded".
const (
	spendObservedBasis = "observed-subtotal"
	spendObservedNote  = "Totals are OBSERVED subtotals (lower bounds): dropped deliveries, missing counters and retention evict or omit turns. ticket_status lease-held means only that this worktree held ONE live lease on that ticket when the row was written; it does not say this session did the work, and a turn just before a claim or after a release gets the neighbouring state. unknown means the row did not record how its ticket was chosen: it was written without --ticket or --resolve-ticket, or by an older aira that did not record it (such a legacy row may still carry an explicit ticket); it is not the same as none."
)

func computeDistribution(rows []domain.ComputeEvent, by string) (map[string]int, error) {
	if by != "provider" && by != "ticket" && by != "phase" && by != "conservation" {
		return nil, fmt.Errorf("E_SELECTOR_INVALID: unsupported compute distribution field %q", by)
	}
	result := map[string]int{}
	for _, row := range rows {
		value := ""
		switch by {
		case "provider":
			value = row.Provider
		case "ticket":
			value = row.TicketID
		case "phase":
			value = row.Phase
		case "conservation":
			value = string(row.Conservation)
		}
		if value == "" {
			value = "(none)"
		}
		result[value]++
	}
	return result, nil
}

func stringSpec(name string, required, positional bool, description string, enum ...string) ArgSpec {
	return ArgSpec{Name: name, Kind: ArgKindString, Required: required, Positional: positional, Enum: append([]string(nil), enum...), Description: description}
}

func boolSpec(name string, required, positional bool, description string) ArgSpec {
	return ArgSpec{Name: name, Kind: ArgKindBool, Required: required, Positional: positional, Description: description}
}

func listSpec(name string, required, positional bool, description string) ArgSpec {
	return ArgSpec{Name: name, Kind: ArgKindStringList, Required: required, Positional: positional, Description: description}
}

func intArg(args *argAccessor, key string) int {
	if args == nil {
		return 0
	}
	value := args.record(key)
	if value, ok := value.(int); ok {
		return value
	}
	if value, ok := value.(float64); ok {
		return int(value)
	}
	if value, ok := value.(string); ok {
		parsed, _ := strconv.Atoi(value)
		return parsed
	}
	return 0
}

func relationSelectorID(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("E_SELECTOR_INVALID: relation selector is empty")
	}
	id, err := store.ParseSelector(raw)
	if err != nil {
		return "", err
	}
	if err := domain.ValidateID(id); err != nil {
		return "", errors.New("E_SELECTOR_INVALID: relation selector must be an exact ID or file anchor")
	}
	return id, nil
}

func boolArg(args *argAccessor, key string) bool {
	if args == nil {
		return false
	}
	value, _ := args.record(key).(bool)
	return value
}

func stringSlice(args *argAccessor, key string) []string {
	if args == nil {
		return nil
	}
	value := args.record(key)
	switch values := value.(type) {
	case []string:
		return values
	case []any:
		result := make([]string, 0, len(values))
		for _, value := range values {
			if item, ok := value.(string); ok {
				result = append(result, item)
			}
		}
		return result
	case string:
		if values == "" {
			return nil
		}
		parts := strings.Split(values, ",")
		return parts
	default:
		return nil
	}
}

func projectRecords(records []store.TicketRecord, fields []string) []map[string]any {
	result := make([]map[string]any, 0, len(records))
	for _, record := range records {
		result = append(result, projectRecord(record, fields))
	}
	return result
}

func projectFindingRecords(records []store.FindingRecord, fields []string) []map[string]any {
	result := make([]map[string]any, 0, len(records))
	for _, record := range records {
		result = append(result, projectFindingRecord(record, fields))
	}
	return result
}

func projectRequirementRecords(records []store.RequirementRecord, fields []string) []map[string]any {
	result := make([]map[string]any, 0, len(records))
	for _, record := range records {
		result = append(result, projectRequirementRecord(record, fields))
	}
	return result
}

func projectSearchResults(records []store.SearchResult, fields []string) []map[string]any {
	result := make([]map[string]any, 0, len(records))
	for _, record := range records {
		all := map[string]any{"kind": record.Kind, "id": record.ID, "snippet": record.Snippet, "rank": record.Rank}
		if len(fields) == 0 {
			result = append(result, all)
			continue
		}
		projected := make(map[string]any, len(fields))
		for _, field := range fields {
			field = strings.TrimSpace(field)
			if value, ok := all[field]; ok {
				projected[field] = value
			}
		}
		result = append(result, projected)
	}
	return result
}

func searchDistribution(records []store.SearchResult) map[string]int {
	result := map[string]int{}
	for _, record := range records {
		result[record.Kind]++
	}
	return result
}

func projectFindingRecord(record store.FindingRecord, fields []string) map[string]any {
	finding := record.Finding
	all := map[string]any{
		"id": finding.Key, "subtype": finding.Subtype, "ticket": finding.TicketID, "category": finding.Category,
		"severity": finding.Severity, "verdict": finding.Verdict, "source": finding.Source,
		"message": finding.Message, "requirement": finding.RequirementID, "file": finding.File, "line": finding.Line,
		"disposition": finding.Disposition, "waiver_reason": finding.WaiverReason, "waiver_actor": finding.WaiverActor,
		"code": finding.Code, "subject": finding.Subject, "details": finding.Details, "path": record.Path,
		"worktree_id": record.WorktreeID,
	}
	if record.Unevaluated {
		all["unevaluated"] = true
		all["error"] = record.Error
	}
	if len(fields) == 0 {
		return all
	}
	result := make(map[string]any, len(fields))
	for _, field := range fields {
		if value, ok := all[strings.TrimSpace(field)]; ok {
			result[strings.TrimSpace(field)] = value
		}
	}
	return result
}

func projectRequirementRecord(record store.RequirementRecord, fields []string) map[string]any {
	requirement := record.Requirement
	all := map[string]any{"id": requirement.ID, "status": requirement.Status, "text": requirement.Text, "path": record.Path}
	if len(fields) == 0 {
		return all
	}
	result := make(map[string]any, len(fields))
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if value, ok := all[field]; ok {
			result[field] = value
		}
	}
	return result
}

func findingDistribution(records []store.FindingRecord, by string) map[string]int {
	result := map[string]int{}
	for _, record := range records {
		for _, value := range store.FindingDistributionValues(record.Finding, by) {
			result[value]++
		}
	}
	return result
}

func requirementDistribution(records []store.RequirementRecord, by string) map[string]int {
	result := map[string]int{}
	if by != "status" {
		return result
	}
	for _, record := range records {
		result[string(record.Requirement.Status)]++
	}
	return result
}

func findingRecordWarnings(records []store.FindingRecord) []string {
	seen := map[string]bool{}
	var result []string
	for _, record := range records {
		for _, warning := range record.Warnings {
			if !seen[warning] {
				seen[warning] = true
				result = append(result, warning)
			}
		}
	}
	return result
}

func projectRecord(record store.TicketRecord, fields []string) map[string]any {
	all := map[string]any{
		"id": record.Ticket.ID, "project": record.Ticket.Project, "title": record.Ticket.Title,
		"status": record.Ticket.Status, "kind": record.Ticket.Kind, "severity": record.Ticket.Severity,
		"assignee": record.Ticket.Assignee, "milestone": record.Ticket.Milestone, "labels": record.Ticket.Labels,
		"hold": record.Ticket.Hold, "relations": record.Ticket.Relations, "body": record.Body, "path": record.Path,
	}
	if record.Relations != nil {
		all["relations"] = record.Relations
	}
	if len(fields) == 0 {
		delete(all, "body")
		return all
	}
	result := make(map[string]any, len(fields))
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if value, ok := all[field]; ok {
			result[field] = value
		}
	}
	return result
}

func projectReadyRecord(record store.ReadyRecord) map[string]any {
	if record.Ticket.Ticket.ID == "" {
		return map[string]any{"path": record.Ticket.Path, "ready": record.Ready, "blockers": record.Blockers, "verdict": record.Verdict, "findings": record.Findings}
	}
	result := projectRecord(record.Ticket, nil)
	result["ready"] = record.Ready
	result["blockers"] = record.Blockers
	result["verdict"] = record.Verdict
	if len(record.Findings) > 0 {
		result["findings"] = record.Findings
	}
	return result
}

func readyWarnings(rows []store.ReadyRecord) []string {
	var warnings []string
	for _, row := range rows {
		for _, finding := range row.Findings {
			seen := false
			for _, warning := range warnings {
				if warning == finding.Code {
					seen = true
					break
				}
			}
			if !seen {
				warnings = append(warnings, finding.Code)
			}
		}
	}
	return warnings
}

func readyVerdict(rows []store.ReadyRecord) string {
	for _, row := range rows {
		if row.Verdict == "fail" {
			return "fail"
		}
	}
	for _, row := range rows {
		if row.Verdict == "unevaluated" {
			return "unevaluated"
		}
	}
	return "pass"
}

func projectReadyRecords(records []store.ReadyRecord) []map[string]any {
	result := make([]map[string]any, 0, len(records))
	for _, record := range records {
		result = append(result, projectReadyRecord(record))
	}
	return result
}

func readyDistribution(records []store.ReadyRecord) map[string]int {
	result := map[string]int{}
	for _, record := range records {
		result[string(record.Ticket.Ticket.Status)]++
	}
	return result
}

func distribution(rows []store.TicketRecord, by string) map[string]int {
	result := map[string]int{}
	for _, row := range rows {
		for _, value := range store.DistributionValues(row, by) {
			result[value]++
		}
	}
	return result
}

func exitCode(report store.CheckReport) int {
	switch report.Verdict {
	case "fail":
		return 1
	case "unevaluated":
		return 3
	default:
		if report.Unevaluated {
			return 3
		}
		return 0
	}
}

func verdictExit(verdict string) int {
	if verdict == "fail" {
		return 1
	}
	if verdict == "unevaluated" {
		return 3
	}
	return 0
}

func errorExit(code string) int {
	return codes.ExitForCode(code)
}

func mutationData(data map[string]any, event store.EventKey) map[string]any {
	data["project_id"] = event.ProjectID
	data["seq"] = event.Seq
	data["event"] = event
	return data
}

func recordWarnings(records []store.TicketRecord) []string {
	seen := map[string]bool{}
	var result []string
	for _, record := range records {
		for _, warning := range record.Warnings {
			if !seen[warning] {
				seen[warning] = true
				result = append(result, warning)
			}
		}
	}
	return result
}
