package domain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Stable error code constants for the AIRA global agent messageboard (`aira msg`).
// Registered into internal/codes/codes.go by Wave 1 (ws3) once all emitters exist.
const (
	// Exit 1 — durable state conflicts.
	CodeMsgIdempotencyConflict = "E_MSG_IDEMPOTENCY_CONFLICT"
	CodeMsgTransitionInvalid   = "E_MSG_TRANSITION_INVALID"
	CodeMsgReceiptConflict     = "E_MSG_RECEIPT_CONFLICT"
	CodeMsgClosed              = "E_MSG_CLOSED"
	CodeMsgExpired             = "E_MSG_EXPIRED"
	CodeMsgRedacted            = "E_MSG_REDACTED"
	CodeMsgCursorRegression    = "E_MSG_CURSOR_REGRESSION"
	CodeMsgRateLimited         = "E_MSG_RATE_LIMITED"

	// Exit 2 — bad request / invalid target / malformed input.
	CodeMsgInvalid          = "E_MSG_INVALID"
	CodeMsgNotFound         = "E_MSG_NOT_FOUND"
	CodeMsgTooLarge         = "E_MSG_TOO_LARGE"
	CodeMsgAgentRequired    = "E_MSG_AGENT_REQUIRED"
	CodeMsgAudienceRequired = "E_MSG_AUDIENCE_REQUIRED"
	CodeMsgSelfReceipt      = "E_MSG_SELF_RECEIPT"
	CodeMsgNotRecipient     = "E_MSG_NOT_RECIPIENT"
	CodeMsgReasonRequired   = "E_MSG_REASON_REQUIRED"
	CodeMsgCursorAhead      = "E_MSG_CURSOR_AHEAD"

	// Exit 3 — unevaluated.
	CodeMsgWaitTimeout = "U_MSG_WAIT_TIMEOUT"
)

// Frozen payload, pagination, retention, and transport bounds.
const (
	MaxMsgBodyBytes        = 8 << 10 // 8,192 bytes (8 KiB)
	MsgBodyPreviewBytes    = 512     // default compact preview cap in poll/ls
	MaxMsgReasonBytes      = 512
	MaxMsgRefs             = 16
	MaxMsgRefBytes         = 256
	MaxMsgIdempotencyBytes = 256
	MaxMsgIdentityBytes    = 100
	MaxMsgLabelBytes       = 100

	DefaultMsgListLimit = 50
	MaxMsgListLimit     = 200
	DefaultMsgPollLimit = 50
	MaxMsgPollLimit     = 200

	RedactedMsgBody = "[redacted]"

	DefaultBoardRetentionEvents = 10000
	DefaultBoardRetentionDays   = 14
	DefaultBoardCompactBatch    = 200

	MaxMsgWaitSlots = 64
	MaxMCPMsgWaitMS = 25000
)

// BoardError carries a stable E_MSG_* / U_MSG_* error code, a human-readable
// message, and optional legal next states for transition refusals. Its Error()
// format ("CODE: message") integrates directly with store.ErrorCode.
type BoardError struct {
	Code      string
	Message   string
	LegalNext []string
}

func (e *BoardError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

func newBoardError(code, format string, args ...any) error {
	return &BoardError{
		Code:    code,
		Message: fmt.Sprintf(format, args...),
	}
}

func newTransitionError(entity, from, event string, legalNext []string, detail string) error {
	nextText := "none (terminal)"
	if len(legalNext) > 0 {
		nextText = strings.Join(legalNext, ", ")
	}
	msg := fmt.Sprintf("%s transition %q is invalid from state %q; legal next states: %s", entity, event, from, nextText)
	if detail != "" {
		msg = fmt.Sprintf("%s (%s)", msg, detail)
	}
	copied := make([]string, len(legalNext))
	copy(copied, legalNext)
	return &BoardError{
		Code:      CodeMsgTransitionInvalid,
		Message:   msg,
		LegalNext: copied,
	}
}

// BoardErrorCode extracts the stable error code from a board error, or "" when
// err is nil or does not carry a board error code.
func BoardErrorCode(err error) string {
	if err == nil {
		return ""
	}
	var be *BoardError
	if errors.As(err, &be) && be != nil {
		return be.Code
	}
	msg := err.Error()
	if idx := strings.IndexByte(msg, ':'); idx >= 0 {
		msg = msg[:idx]
	}
	if strings.HasPrefix(msg, "E_MSG_") || strings.HasPrefix(msg, "U_MSG_") {
		return msg
	}
	return ""
}

// MessageKind classifies the coordination intent of a board message.
type MessageKind string

const (
	MessageKindFYI      MessageKind = "fyi"
	MessageKindRequest  MessageKind = "request"
	MessageKindHandoff  MessageKind = "handoff"
	MessageKindQuestion MessageKind = "question"
	MessageKindBlocker  MessageKind = "blocker"
)

var allowedMessageKinds = []MessageKind{
	MessageKindFYI,
	MessageKindRequest,
	MessageKindHandoff,
	MessageKindQuestion,
	MessageKindBlocker,
}

// AllowedMessageKinds returns the accepted message kinds in canonical order.
func AllowedMessageKinds() []MessageKind {
	out := make([]MessageKind, len(allowedMessageKinds))
	copy(out, allowedMessageKinds)
	return out
}

// AllowedMessageKindStrings returns the accepted message kind strings in canonical order.
func AllowedMessageKindStrings() []string {
	out := make([]string, len(allowedMessageKinds))
	for i, k := range allowedMessageKinds {
		out[i] = string(k)
	}
	return out
}

// ValidateMessageKind checks whether k is a valid MessageKind.
func ValidateMessageKind(k MessageKind) error {
	switch k {
	case MessageKindFYI, MessageKindRequest, MessageKindHandoff, MessageKindQuestion, MessageKindBlocker:
		return nil
	default:
		return newBoardError(CodeMsgInvalid, "message kind %q is invalid; allowed: %s", k, strings.Join(AllowedMessageKindStrings(), ", "))
	}
}

// MessageState is the durable lifecycle state owned by MessageSM.
type MessageState string

const (
	MessageStateOpen     MessageState = "open"
	MessageStateClosed   MessageState = "closed"
	MessageStateExpired  MessageState = "expired"
	MessageStateRedacted MessageState = "redacted"
)

var allowedMessageStates = []MessageState{
	MessageStateOpen,
	MessageStateClosed,
	MessageStateExpired,
	MessageStateRedacted,
}

// AllowedMessageStates returns all valid MessageState values in canonical order.
func AllowedMessageStates() []MessageState {
	out := make([]MessageState, len(allowedMessageStates))
	copy(out, allowedMessageStates)
	return out
}

// ValidateMessageState checks whether s is a valid MessageState.
func ValidateMessageState(s MessageState) error {
	switch s {
	case MessageStateOpen, MessageStateClosed, MessageStateExpired, MessageStateRedacted:
		return nil
	default:
		return newBoardError(CodeMsgInvalid, "message state %q is invalid; allowed: open, closed, expired, redacted", s)
	}
}

// ReceiptState is the per-(msg_id, by_agent) state owned by ReceiptSM.
// Persisted/wire values are "seen", "ack", "nack", "done"; "none" represents
// the initial unreceipted state before any row exists.
type ReceiptState string

const (
	ReceiptStateNone   ReceiptState = "none"
	ReceiptStateSeen   ReceiptState = "seen"
	ReceiptStateAcked  ReceiptState = "ack"
	ReceiptStateNacked ReceiptState = "nack"
	ReceiptStateDone   ReceiptState = "done"
)

// ValidateReceiptState checks whether s is a valid persisted receipt state
// ("seen", "ack", "nack", "done").
func ValidateReceiptState(s ReceiptState) error {
	switch s {
	case ReceiptStateSeen, ReceiptStateAcked, ReceiptStateNacked, ReceiptStateDone:
		return nil
	default:
		return newBoardError(CodeMsgInvalid, "receipt state %q is invalid; allowed: seen, ack, nack, done", s)
	}
}

// CursorState is the durable two-phase state owned by CursorSM.
type CursorState string

const (
	CursorStateUninitialized CursorState = "uninitialized"
	CursorStateClean         CursorState = "clean"
	CursorStatePending       CursorState = "pending"
)

// ValidateCursorState checks whether s is a valid CursorState.
func ValidateCursorState(s CursorState) error {
	switch s {
	case CursorStateUninitialized, CursorStateClean, CursorStatePending:
		return nil
	default:
		return newBoardError(CodeMsgInvalid, "cursor state %q is invalid; allowed: uninitialized, clean, pending", s)
	}
}

// BoardEventKind identifies rows in the unified ordered board_events log.
type BoardEventKind string

const (
	BoardEventMsgPosted   BoardEventKind = "msg_posted"
	BoardEventMsgClosed   BoardEventKind = "msg_closed"
	BoardEventMsgRedacted BoardEventKind = "msg_redacted"
	BoardEventReceipt     BoardEventKind = "receipt"
)

// Validation helpers.

var (
	msgIDPattern      = regexp.MustCompile(`^MSG-[1-9][0-9]*$`)
	boardLabelPattern = regexp.MustCompile(`^[A-Za-z0-9._:/-]{1,100}$`)
)

// ValidateBoardIdentity applies the exact same alphabet and length rules as
// runner.ValidateConfineIdentity ([A-Za-z0-9._-]{1,100}) without importing
// internal/runner into internal/domain.
func ValidateBoardIdentity(value string) error {
	if value == "" {
		return newBoardError(CodeMsgInvalid, "identity is empty")
	}
	if len(value) > MaxMsgIdentityBytes {
		return newBoardError(CodeMsgInvalid, "identity %q exceeds %d bytes", value, MaxMsgIdentityBytes)
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			continue
		}
		return newBoardError(CodeMsgInvalid, "identity %q requires letters, digits, '.', '_', or '-'", value)
	}
	return nil
}

// RequireBoardAgent validates a required caller identity, refusing an empty
// value with E_MSG_AGENT_REQUIRED and a malformed value with E_MSG_INVALID.
func RequireBoardAgent(value string) error {
	if strings.TrimSpace(value) == "" {
		return newBoardError(CodeMsgAgentRequired, "agent identity is required")
	}
	return ValidateBoardIdentity(value)
}

// ValidateMessageID checks that id matches MSG-<n> (positive integer, no leading zero).
func ValidateMessageID(id string) error {
	if !msgIDPattern.MatchString(id) {
		return newBoardError(CodeMsgInvalid, "invalid message ID %q; expected MSG-<n>", id)
	}
	return nil
}

// ValidateMessageBody checks non-empty UTF-8 without NUL and <= MaxMsgBodyBytes.
func ValidateMessageBody(body string) error {
	if !utf8.ValidString(body) || strings.ContainsRune(body, '\x00') || strings.TrimSpace(body) == "" {
		return newBoardError(CodeMsgInvalid, "message body must be non-empty UTF-8 without NUL")
	}
	if len([]byte(body)) > MaxMsgBodyBytes {
		return newBoardError(CodeMsgTooLarge, "message body exceeds %d bytes", MaxMsgBodyBytes)
	}
	return nil
}

// ValidateMessageReason checks optional receipt reason (valid UTF-8, no NUL, <= MaxMsgReasonBytes).
func ValidateMessageReason(reason string) error {
	if !utf8.ValidString(reason) || strings.ContainsRune(reason, '\x00') {
		return newBoardError(CodeMsgInvalid, "receipt reason must be valid UTF-8 without NUL")
	}
	if len([]byte(reason)) > MaxMsgReasonBytes {
		return newBoardError(CodeMsgTooLarge, "receipt reason exceeds %d bytes", MaxMsgReasonBytes)
	}
	return nil
}

// ValidateIdempotencyKey checks optional/required idempotency key shape.
func ValidateIdempotencyKey(key string) error {
	if !utf8.ValidString(key) || strings.ContainsRune(key, '\x00') {
		return newBoardError(CodeMsgInvalid, "idempotency key must be valid UTF-8 without NUL")
	}
	if len([]byte(key)) > MaxMsgIdempotencyBytes {
		return newBoardError(CodeMsgTooLarge, "idempotency key exceeds %d bytes", MaxMsgIdempotencyBytes)
	}
	return nil
}

// ValidateBoardLabel validates optional project/channel/ticket labels.
func ValidateBoardLabel(field, value string) error {
	if value == "" {
		return nil
	}
	if len(value) > MaxMsgLabelBytes || !boardLabelPattern.MatchString(value) {
		return newBoardError(CodeMsgInvalid, "%s %q is invalid; expected [A-Za-z0-9._:/-]{1,%d}", field, value, MaxMsgLabelBytes)
	}
	return nil
}

// NormaliseMessageRefs validates, trims, deduplicates, and sorts message refs.
func NormaliseMessageRefs(refs []string) ([]string, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if len(refs) > MaxMsgRefs {
		return nil, newBoardError(CodeMsgTooLarge, "at most %d refs are allowed", MaxMsgRefs)
	}
	seen := make(map[string]struct{}, len(refs))
	out := make([]string, 0, len(refs))
	for _, raw := range refs {
		ref := strings.TrimSpace(raw)
		if ref == "" || !utf8.ValidString(ref) || strings.ContainsRune(ref, '\x00') {
			return nil, newBoardError(CodeMsgInvalid, "message ref must be non-empty UTF-8 without NUL")
		}
		if len([]byte(ref)) > MaxMsgRefBytes {
			return nil, newBoardError(CodeMsgTooLarge, "message ref exceeds %d bytes", MaxMsgRefBytes)
		}
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}
		out = append(out, ref)
	}
	if len(out) > MaxMsgRefs {
		return nil, newBoardError(CodeMsgTooLarge, "at most %d refs are allowed", MaxMsgRefs)
	}
	sort.Strings(out)
	return out, nil
}

// Canonical domain structs.

// ReceiptSummary is a read-only projection of child ReceiptSM counts for a Message.
type ReceiptSummary struct {
	Seen   int `json:"seen"`
	Acked  int `json:"acked"`
	Nacked int `json:"nacked"`
	Done   int `json:"done"`
}

// SummarizeReceipts computes a ReceiptSummary from a slice of receipts.
func SummarizeReceipts(receipts []Receipt) ReceiptSummary {
	var sum ReceiptSummary
	for _, r := range receipts {
		switch r.State {
		case ReceiptStateSeen:
			sum.Seen++
		case ReceiptStateAcked:
			sum.Acked++
		case ReceiptStateNacked:
			sum.Nacked++
		case ReceiptStateDone:
			sum.Done++
		}
	}
	return sum
}

// Receipt is one agent's receipt row for a board message.
type Receipt struct {
	MsgID     string       `json:"msg_id"`
	Seq       int64        `json:"seq"`
	By        string       `json:"by"`
	State     ReceiptState `json:"state"`
	Reason    string       `json:"reason,omitempty"`
	UpdatedAt string       `json:"ts"`
}

// Message is the canonical read representation of a board message.
type Message struct {
	ID            string          `json:"id"`
	Seq           int64           `json:"seq"`
	CreatedAt     string          `json:"created_at"`
	From          string          `json:"from"`
	To            string          `json:"to,omitempty"`
	Project       string          `json:"project,omitempty"`
	Channel       string          `json:"channel,omitempty"`
	Ticket        string          `json:"ticket,omitempty"`
	Kind          MessageKind     `json:"kind"`
	Refs          []string        `json:"refs,omitempty"`
	Body          string          `json:"body"`
	BodyTruncated bool            `json:"body_truncated,omitempty"`
	BodyBytes     int             `json:"body_bytes,omitempty"`
	State         MessageState    `json:"state"`
	ExpiresAt     string          `json:"expires_at,omitempty"`
	ClosedAt      string          `json:"closed_at,omitempty"`
	ClosedBy      string          `json:"closed_by,omitempty"`
	Receipts      *ReceiptSummary `json:"receipts,omitempty"`
	ReceiptItems  []Receipt       `json:"receipt_items,omitempty"`
}

// Preview returns a copy of m with Body capped at <= maxBytes on a valid UTF-8
// rune boundary. When maxBytes <= 0, MsgBodyPreviewBytes (512) is used.
func (m Message) Preview(maxBytes int) Message {
	if maxBytes <= 0 {
		maxBytes = MsgBodyPreviewBytes
	}
	if len(m.Body) <= maxBytes {
		return m
	}
	cut := 0
	for i := range m.Body {
		if i > maxBytes {
			break
		}
		cut = i
	}
	out := m
	out.BodyBytes = len(m.Body)
	out.Body = m.Body[:cut]
	out.BodyTruncated = true
	return out
}

// BoardEvent is one row in the unified ordered board_events log.
type BoardEvent struct {
	Seq         int64          `json:"seq"`
	EventKind   BoardEventKind `json:"event_kind"`
	MsgID       string         `json:"msg_id"`
	By          string         `json:"by"`
	TargetAgent string         `json:"target_agent,omitempty"`
	CreatedAt   string         `json:"created_at"`
}

// SubscriptionFilters is the declarative routing predicate owned by SubscriptionSM.
type SubscriptionFilters struct {
	Projects        []string      `json:"projects,omitempty"`
	Channels        []string      `json:"channels,omitempty"`
	Tickets         []string      `json:"tickets,omitempty"`
	Kinds           []MessageKind `json:"kinds,omitempty"`
	IncludeDirect   bool          `json:"include_direct"`
	IncludeReceipts bool          `json:"include_receipts"`
}

// DefaultSubscriptionFilters returns the default filter set (direct messages
// and receipts on own messages enabled; no unsolicited global broadcasts).
func DefaultSubscriptionFilters() SubscriptionFilters {
	return SubscriptionFilters{
		IncludeDirect:   true,
		IncludeReceipts: true,
	}
}

func (f SubscriptionFilters) hasScope() bool {
	return len(f.Projects) > 0 || len(f.Channels) > 0 || len(f.Tickets) > 0 || len(f.Kinds) > 0
}

// Clone returns a deep copy of f so callers cannot alias internal slices.
func (f SubscriptionFilters) Clone() SubscriptionFilters {
	out := SubscriptionFilters{
		IncludeDirect:   f.IncludeDirect,
		IncludeReceipts: f.IncludeReceipts,
	}
	if len(f.Projects) > 0 {
		out.Projects = append([]string(nil), f.Projects...)
	}
	if len(f.Channels) > 0 {
		out.Channels = append([]string(nil), f.Channels...)
	}
	if len(f.Tickets) > 0 {
		out.Tickets = append([]string(nil), f.Tickets...)
	}
	if len(f.Kinds) > 0 {
		out.Kinds = append([]MessageKind(nil), f.Kinds...)
	}
	return out
}

// Normalised validates, trims, deduplicates, and canonically sorts f.
func (f SubscriptionFilters) Normalised() (SubscriptionFilters, error) {
	projects, err := normaliseLabelSlice("project", f.Projects)
	if err != nil {
		return SubscriptionFilters{}, err
	}
	channels, err := normaliseLabelSlice("channel", f.Channels)
	if err != nil {
		return SubscriptionFilters{}, err
	}
	tickets, err := normaliseLabelSlice("ticket", f.Tickets)
	if err != nil {
		return SubscriptionFilters{}, err
	}
	var kinds []MessageKind
	if len(f.Kinds) > 0 {
		seen := make(map[MessageKind]struct{}, len(f.Kinds))
		kinds = make([]MessageKind, 0, len(f.Kinds))
		for _, raw := range f.Kinds {
			k := MessageKind(strings.ToLower(strings.TrimSpace(string(raw))))
			if err := ValidateMessageKind(k); err != nil {
				return SubscriptionFilters{}, err
			}
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			kinds = append(kinds, k)
		}
		sort.Slice(kinds, func(i, j int) bool { return kinds[i] < kinds[j] })
	}
	return SubscriptionFilters{
		Projects:        projects,
		Channels:        channels,
		Tickets:         tickets,
		Kinds:           kinds,
		IncludeDirect:   f.IncludeDirect,
		IncludeReceipts: f.IncludeReceipts,
	}, nil
}

func normaliseLabelSlice(field string, values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" {
			return nil, newBoardError(CodeMsgInvalid, "%s filter value must not be empty", field)
		}
		if err := ValidateBoardLabel(field, v); err != nil {
			return nil, err
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Strings(out)
	return out, nil
}

// PostInput is the caller-supplied input to BoardStore.PostMessage.
type PostInput struct {
	From           string      `json:"from"`
	To             string      `json:"to,omitempty"`
	Project        string      `json:"project,omitempty"`
	Channel        string      `json:"channel,omitempty"`
	Ticket         string      `json:"ticket,omitempty"`
	Kind           MessageKind `json:"kind,omitempty"`
	Refs           []string    `json:"refs,omitempty"`
	Body           string      `json:"body"`
	TTLSeconds     int64       `json:"ttl_seconds,omitempty"`
	ExpiresAt      string      `json:"expires_at,omitempty"`
	IdempotencyKey string      `json:"idempotency_key,omitempty"`
	// All addresses every session on the machine. The message is stored with
	// the project BoardEveryProject.
	All bool `json:"all,omitempty"`
	// DryRun evaluates the post, reports its audience and stores nothing.
	DryRun bool `json:"dry_run,omitempty"`
}

// Normalised validates and canonicalizes PostInput without mutating wall-clock
// TTL into ExpiresAt (so CanonicalDigest stays identical across retries).
// Use ResolveExpiresAt(now) after Normalised() to compute the stored expiry.
func (in PostInput) Normalised() (PostInput, error) {
	in.From = strings.TrimSpace(in.From)
	if err := RequireBoardAgent(in.From); err != nil {
		return PostInput{}, err
	}
	in.To = strings.TrimSpace(in.To)
	if in.To != "" {
		if err := ValidateBoardIdentity(in.To); err != nil {
			return PostInput{}, err
		}
	}
	in.Project = strings.TrimSpace(in.Project)
	if err := ValidateBoardLabel("project", in.Project); err != nil {
		return PostInput{}, err
	}
	in.Channel = strings.TrimSpace(in.Channel)
	if err := ValidateBoardLabel("channel", in.Channel); err != nil {
		return PostInput{}, err
	}
	in.Ticket = strings.TrimSpace(in.Ticket)
	if err := ValidateBoardLabel("ticket", in.Ticket); err != nil {
		return PostInput{}, err
	}
	if in.All && (in.To != "" || in.Project != "") {
		return PostInput{}, newBoardError(CodeMsgInvalid, "a post to every session (all) takes no to and no project")
	}
	if !in.All && in.To == "" && in.Project == "" && in.Channel == "" && in.Ticket == "" {
		return PostInput{}, newBoardError(CodeMsgAudienceRequired, "the message has no audience; add --project <P> to reach the sessions working in a project, or --to <agent> to reach one (`aira msg agents` lists the names)")
	}
	in.Kind = MessageKind(strings.ToLower(strings.TrimSpace(string(in.Kind))))
	if in.Kind == "" {
		in.Kind = MessageKindFYI
	}
	if err := ValidateMessageKind(in.Kind); err != nil {
		return PostInput{}, err
	}
	refs, err := NormaliseMessageRefs(in.Refs)
	if err != nil {
		return PostInput{}, err
	}
	in.Refs = refs
	if err := ValidateMessageBody(in.Body); err != nil {
		return PostInput{}, err
	}
	if in.TTLSeconds < 0 {
		return PostInput{}, newBoardError(CodeMsgInvalid, "ttl_seconds must be non-negative")
	}
	if in.TTLSeconds > math.MaxInt64/int64(time.Second) {
		return PostInput{}, newBoardError(CodeMsgInvalid, "ttl_seconds %d overflows duration", in.TTLSeconds)
	}
	in.ExpiresAt = strings.TrimSpace(in.ExpiresAt)
	if in.TTLSeconds > 0 && in.ExpiresAt != "" {
		return PostInput{}, newBoardError(CodeMsgInvalid, "specify at most one of ttl_seconds or expires_at")
	}
	if in.ExpiresAt != "" {
		parsed, err := time.Parse(time.RFC3339Nano, in.ExpiresAt)
		if err != nil {
			return PostInput{}, newBoardError(CodeMsgInvalid, "expires_at %q must be RFC3339", in.ExpiresAt)
		}
		in.ExpiresAt = parsed.UTC().Format(time.RFC3339Nano)
	}
	in.IdempotencyKey = strings.TrimSpace(in.IdempotencyKey)
	if in.IdempotencyKey != "" {
		if err := ValidateIdempotencyKey(in.IdempotencyKey); err != nil {
			return PostInput{}, err
		}
	}
	return in, nil
}

// ResolveExpiresAt returns the UTC expiry timestamp for a normalised PostInput,
// or nil when the message has no expiry.
func (in PostInput) ResolveExpiresAt(now time.Time) (*time.Time, error) {
	if in.TTLSeconds > 0 {
		if now.IsZero() {
			return nil, newBoardError(CodeMsgInvalid, "non-zero clock required to resolve ttl_seconds")
		}
		exp := now.UTC().Add(time.Duration(in.TTLSeconds) * time.Second)
		return &exp, nil
	}
	if in.ExpiresAt != "" {
		parsed, err := time.Parse(time.RFC3339Nano, in.ExpiresAt)
		if err != nil {
			return nil, newBoardError(CodeMsgInvalid, "expires_at %q must be RFC3339", in.ExpiresAt)
		}
		exp := parsed.UTC()
		return &exp, nil
	}
	return nil, nil
}

// CanonicalDigest returns a deterministic SHA-256 hex digest of the semantic
// fields of PostInput (excluding IdempotencyKey and wall-clock expansion).
func (in PostInput) CanonicalDigest() string {
	payload := struct {
		From       string      `json:"from"`
		To         string      `json:"to"`
		Project    string      `json:"project"`
		Channel    string      `json:"channel"`
		Ticket     string      `json:"ticket"`
		Kind       MessageKind `json:"kind"`
		Refs       []string    `json:"refs"`
		Body       string      `json:"body"`
		TTLSeconds int64       `json:"ttl_seconds"`
		ExpiresAt  string      `json:"expires_at"`
		All        bool        `json:"all,omitempty"`
	}{
		From:       in.From,
		To:         in.To,
		Project:    in.Project,
		Channel:    in.Channel,
		Ticket:     in.Ticket,
		Kind:       in.Kind,
		Refs:       in.Refs,
		Body:       in.Body,
		TTLSeconds: in.TTLSeconds,
		ExpiresAt:  in.ExpiresAt,
		All:        in.All,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// PostResult is returned by BoardStore.PostMessage.
type PostResult struct {
	Message    Message `json:"message"`
	Idempotent bool    `json:"idempotent,omitempty"`
	// Audience counts the agents active within BoardActiveWindow that receive
	// the message. It is nil when the count could not be made.
	Audience *int `json:"audience,omitempty"`
	// Recipients names the audience, most recently seen first, up to
	// DefaultMsgListLimit names.
	Recipients []string `json:"recipients,omitempty"`
	// DryRun says that nothing was stored: Message has no ID and no Seq.
	DryRun bool `json:"dry_run,omitempty"`
	// Warning is set when nobody is known to receive the message. The daemon
	// sends it in the response's warnings.
	Warning string `json:"-"`
}

// ReceiptInput is the caller-supplied input to BoardStore.RecordReceipt.
type ReceiptInput struct {
	MsgID  string       `json:"msg_id"`
	By     string       `json:"by"`
	State  ReceiptState `json:"state"`
	Reason string       `json:"reason,omitempty"`
}

// Validate checks structural identity/state shape of ReceiptInput before
// ReceiptSM.Transition evaluates Guards 1->2->3->4 in strict frozen order.
func (in ReceiptInput) Validate() error {
	if err := ValidateMessageID(strings.TrimSpace(in.MsgID)); err != nil {
		return err
	}
	if err := RequireBoardAgent(in.By); err != nil {
		return err
	}
	return ValidateReceiptState(in.State)
}

// ReceiptResult is returned by BoardStore.RecordReceipt.
type ReceiptResult struct {
	Receipt    Receipt `json:"receipt"`
	Idempotent bool    `json:"idempotent,omitempty"`
}

// PollInput configures one poll/wait scan for an agent.
type PollInput struct {
	Agent       string               `json:"agent"`
	Since       *int64               `json:"since,omitempty"`
	CommitSeq   *int64               `json:"commit_seq,omitempty"`
	AutoCommit  bool                 `json:"auto_commit,omitempty"`
	Peek        bool                 `json:"peek,omitempty"`
	Filters     *SubscriptionFilters `json:"filters,omitempty"`
	ReceiptsFor string               `json:"receipts_for,omitempty"`
	Limit       int                  `json:"limit,omitempty"`
	Full        bool                 `json:"full,omitempty"`
	// Workspaces names the projects the caller is working in, derived from its
	// directories by the client. The board remembers them per agent.
	Workspaces []string `json:"workspaces,omitempty"`
}

// Validate checks PollInput bounds and mutually incompatible flags.
func (in PollInput) Validate() error {
	if err := RequireBoardAgent(in.Agent); err != nil {
		return err
	}
	if in.Since != nil && *in.Since < 0 {
		return newBoardError(CodeMsgInvalid, "poll --since %d must be non-negative", *in.Since)
	}
	if in.CommitSeq != nil && *in.CommitSeq < 0 {
		return newBoardError(CodeMsgInvalid, "poll --commit %d must be non-negative", *in.CommitSeq)
	}
	if in.Peek && in.AutoCommit {
		return newBoardError(CodeMsgInvalid, "poll --peek and --auto-commit are mutually exclusive")
	}
	if in.Peek && in.CommitSeq != nil {
		return newBoardError(CodeMsgInvalid, "poll --peek and --commit are mutually exclusive")
	}
	if in.AutoCommit && (in.Filters != nil || strings.TrimSpace(in.ReceiptsFor) != "" || in.Since != nil) {
		return newBoardError(CodeMsgInvalid, "poll --auto-commit cannot be combined with ad-hoc filters, --receipts-for, or explicit --since")
	}
	if in.Limit < 0 || in.Limit > MaxMsgPollLimit {
		return newBoardError(CodeMsgInvalid, "poll --limit %d is out of range; allowed: 1..%d", in.Limit, MaxMsgPollLimit)
	}
	if in.ReceiptsFor != "" {
		if err := ValidateMessageID(strings.TrimSpace(in.ReceiptsFor)); err != nil {
			return err
		}
	}
	if in.Filters != nil {
		if _, err := in.Filters.Normalised(); err != nil {
			return err
		}
	}
	_, err := normaliseLabelSlice("workspace", in.Workspaces)
	return err
}

// PollResult is the compact wire response for poll and wait.
type PollResult struct {
	Cursor       int64       `json:"cursor"`
	CommittedSeq int64       `json:"committed_seq,omitempty"`
	DeliveredSeq int64       `json:"delivered_seq,omitempty"`
	CursorState  CursorState `json:"cursor_state,omitempty"`
	NextSeq      int64       `json:"next_seq,omitempty"`
	Gap          bool        `json:"gap,omitempty"`
	FloorSeq     int64       `json:"floor_seq,omitempty"`
	Inbox        []Message   `json:"inbox"`
	Receipts     []Receipt   `json:"receipts"`
	HasMore      bool        `json:"has_more,omitempty"`
}

// CommitCursorInput advances (or resets) an agent's CursorSM.
type CommitCursorInput struct {
	Agent string `json:"agent"`
	Seq   int64  `json:"seq"`
	Reset bool   `json:"reset,omitempty"`
}

// Validate checks CommitCursorInput bounds.
func (in CommitCursorInput) Validate() error {
	if err := RequireBoardAgent(in.Agent); err != nil {
		return err
	}
	if in.Seq < 0 {
		return newBoardError(CodeMsgInvalid, "cursor seq %d must be non-negative", in.Seq)
	}
	return nil
}

// CommitCursorResult reports the persisted CursorSM state after commit/reset.
type CommitCursorResult struct {
	Agent        string      `json:"agent"`
	State        CursorState `json:"state"`
	CommittedSeq int64       `json:"committed_seq"`
	DeliveredSeq int64       `json:"delivered_seq"`
}

// SubscribeInput replaces an agent's declarative SubscriptionSM filters.
type SubscribeInput struct {
	Agent   string              `json:"agent"`
	Filters SubscriptionFilters `json:"filters"`
}

// Validate checks SubscribeInput.
func (in SubscribeInput) Validate() error {
	if err := RequireBoardAgent(in.Agent); err != nil {
		return err
	}
	_, err := in.Filters.Normalised()
	return err
}

// SubscriptionRecord is the persisted/wire view of an agent's SubscriptionSM.
type SubscriptionRecord struct {
	Agent     string              `json:"agent"`
	Active    bool                `json:"active"`
	Filters   SubscriptionFilters `json:"filters"`
	UpdatedAt string              `json:"updated_at,omitempty"`
}

// ListMessagesInput filters `aira msg ls`.
type ListMessagesInput struct {
	Project string `json:"project,omitempty"`
	Channel string `json:"channel,omitempty"`
	Ticket  string `json:"ticket,omitempty"`
	From    string `json:"from,omitempty"`
	To      string `json:"to,omitempty"`
	State   string `json:"state,omitempty"` // "" or "open" (default), "all", or a MessageState
	Since   int64  `json:"since,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	Full    bool   `json:"full,omitempty"`
}

// Validate checks ListMessagesInput fields and bounds.
func (in ListMessagesInput) Validate() error {
	if err := ValidateBoardLabel("project", strings.TrimSpace(in.Project)); err != nil {
		return err
	}
	if err := ValidateBoardLabel("channel", strings.TrimSpace(in.Channel)); err != nil {
		return err
	}
	if err := ValidateBoardLabel("ticket", strings.TrimSpace(in.Ticket)); err != nil {
		return err
	}
	if strings.TrimSpace(in.From) != "" {
		if err := ValidateBoardIdentity(strings.TrimSpace(in.From)); err != nil {
			return err
		}
	}
	if strings.TrimSpace(in.To) != "" {
		if err := ValidateBoardIdentity(strings.TrimSpace(in.To)); err != nil {
			return err
		}
	}
	switch strings.ToLower(strings.TrimSpace(in.State)) {
	case "", "all", string(MessageStateOpen), string(MessageStateClosed), string(MessageStateExpired), string(MessageStateRedacted):
	default:
		return newBoardError(CodeMsgInvalid, "ls --state %q is invalid; allowed: open, closed, expired, redacted, all", in.State)
	}
	if in.Since < 0 {
		return newBoardError(CodeMsgInvalid, "ls --since %d must be non-negative", in.Since)
	}
	if in.Limit < 0 || in.Limit > MaxMsgListLimit {
		return newBoardError(CodeMsgInvalid, "ls --limit %d is out of range; allowed: 1..%d", in.Limit, MaxMsgListLimit)
	}
	return nil
}

// CloseInput closes a board message via MessageSM.
type CloseInput struct {
	MsgID string `json:"msg_id"`
	By    string `json:"by"`
	Force bool   `json:"force,omitempty"`
}

// Validate checks CloseInput shape.
func (in CloseInput) Validate() error {
	if err := ValidateMessageID(strings.TrimSpace(in.MsgID)); err != nil {
		return err
	}
	return RequireBoardAgent(in.By)
}

// CloseResult is returned by BoardStore.CloseMessage.
type CloseResult struct {
	Message    Message `json:"message"`
	Idempotent bool    `json:"idempotent,omitempty"`
}

// RedactInput redacts a board message via MessageSM.
type RedactInput struct {
	MsgID string `json:"msg_id"`
	By    string `json:"by"`
}

// Validate checks RedactInput shape.
func (in RedactInput) Validate() error {
	if err := ValidateMessageID(strings.TrimSpace(in.MsgID)); err != nil {
		return err
	}
	return RequireBoardAgent(in.By)
}

// RedactResult is returned by BoardStore.RedactMessage.
type RedactResult struct {
	Message    Message `json:"message"`
	Idempotent bool    `json:"idempotent,omitempty"`
}

// TicketThreadSummary is the compact thread badge attached to `aira show <ticket>`.
type TicketThreadSummary struct {
	Ticket  string `json:"ticket,omitempty"`
	Open    int    `json:"open"`
	Unacked int    `json:"unacked"`
	Total   int    `json:"total"`
}

// BoardStore is the frozen storage contract implemented by internal/store (ws1)
// and consumed by internal/daemon (ws2) and CLI/MCP surfaces (ws3).
type BoardStore interface {
	PostMessage(ctx context.Context, input PostInput) (PostResult, error)
	RecordReceipt(ctx context.Context, input ReceiptInput) (ReceiptResult, error)
	RecordReceiptBatch(ctx context.Context, items []ReceiptInput) ([]ReceiptResult, error)
	PollBoard(ctx context.Context, input PollInput) (PollResult, error)
	CommitCursor(ctx context.Context, input CommitCursorInput) (CommitCursorResult, error)
	Subscribe(ctx context.Context, input SubscribeInput) (SubscriptionRecord, error)
	Unsubscribe(ctx context.Context, agent string) (SubscriptionRecord, error)
	GetSubscription(ctx context.Context, agent string) (SubscriptionRecord, error)
	ListMessages(ctx context.Context, input ListMessagesInput) ([]Message, error)
	GetMessage(ctx context.Context, msgID string, full bool) (Message, error)
	CloseMessage(ctx context.Context, input CloseInput) (CloseResult, error)
	RedactMessage(ctx context.Context, input RedactInput) (RedactResult, error)
	TicketThreadSummary(ctx context.Context, ticketID string) (TicketThreadSummary, error)
	ListAgents(ctx context.Context, project, harness string) (ListAgentsResult, error)
}
