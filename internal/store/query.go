package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"aira/internal/domain"
)

// ListLimit is the bounded row count used by every row-returning face.
const ListLimit = 50

// TicketRecord combines the authoritative ticket file with its derived index
// metadata. Body is intentionally kept out of domain.Ticket because it is file
// content, not frontmatter state.
type TicketRecord struct {
	Ticket     domain.Ticket         `json:"ticket"`
	Body       string                `json:"body,omitempty"`
	Path       string                `json:"path"`
	WorktreeID string                `json:"worktree_id"`
	Digest     string                `json:"digest,omitempty"`
	Warnings   []string              `json:"-"`
	Relations  []domain.RelationView `json:"relations,omitempty"`
}

type selector struct {
	ExactID   string
	ExactPath string
	Terms     []queryTerm
}

type queryTerm struct {
	Field string
	Value string
	Text  bool
}

// ParseSelector implements the Phase-1 exact selector and plural query grammar.
func ParseSelector(raw string) (string, error) {
	sel, err := parseSelector(raw)
	if err != nil {
		return "", err
	}
	if sel.ExactID != "" {
		return sel.ExactID, nil
	}
	return raw, nil
}

func parseSelector(raw string) (selector, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return selector{}, nil
	}
	if err := domain.ValidateID(raw); err == nil {
		return selector{ExactID: raw}, nil
	}
	if id, ok := anchorID(raw); ok {
		return selector{ExactID: id, ExactPath: filepath.ToSlash(filepath.Clean(raw))}, nil
	}
	terms, err := parseTerms(raw)
	if err != nil {
		return selector{}, fmt.Errorf("E_SELECTOR_INVALID: %w", err)
	}
	return selector{Terms: terms}, nil
}

func anchorID(raw string) (string, bool) {
	clean := filepath.ToSlash(filepath.Clean(raw))
	const prefix = ".aira/tickets/"
	if !strings.HasPrefix(clean, prefix) || !strings.HasSuffix(clean, ".md") {
		return "", false
	}
	id := strings.TrimSuffix(strings.TrimPrefix(clean, prefix), ".md")
	if strings.Contains(id, "/") || domain.ValidateID(id) != nil {
		return "", false
	}
	return id, true
}

func parseTerms(raw string) ([]queryTerm, error) {
	return parseTermsWithValidator(raw, validQueryField)
}

func parseTermsWithValidator(raw string, validator func(string) bool) ([]queryTerm, error) {
	var terms []queryTerm
	for pos := 0; pos < len(raw); {
		for pos < len(raw) && raw[pos] == ' ' {
			pos++
		}
		if pos == len(raw) {
			break
		}
		start := pos
		for pos < len(raw) && raw[pos] != ' ' && raw[pos] != ':' {
			pos++
		}
		if pos == start {
			return nil, errors.New("missing query field")
		}
		field := strings.ToLower(raw[start:pos])
		if pos >= len(raw) || raw[pos] != ':' {
			return nil, errors.New("query term requires ':'")
		}
		pos++
		quotedText := field == "text" && pos < len(raw) && raw[pos] == '"'
		value, next, err := queryValue(raw, pos)
		if err != nil {
			return nil, err
		}
		pos = next
		if value == "" {
			return nil, errors.New("query value is empty")
		}
		if field == "text" {
			if !quotedText {
				return nil, errors.New("text query value must be quoted")
			}
			terms = append(terms, queryTerm{Field: "text", Value: value, Text: true})
			continue
		}
		if !validator(field) {
			return nil, fmt.Errorf("unknown query field %q", field)
		}
		terms = append(terms, queryTerm{Field: field, Value: value})
	}
	if len(terms) == 0 {
		return nil, errors.New("query has no terms")
	}
	return terms, nil
}

func queryValue(raw string, pos int) (string, int, error) {
	if pos >= len(raw) {
		return "", pos, errors.New("missing query value")
	}
	if raw[pos] == '"' {
		start := pos
		pos++
		escaped := false
		for pos < len(raw) {
			if raw[pos] == '"' && !escaped {
				var value string
				if err := json.Unmarshal([]byte(raw[start:pos+1]), &value); err != nil {
					return "", pos, fmt.Errorf("invalid quoted value: %w", err)
				}
				if !utf8.ValidString(value) {
					return "", pos, errors.New("query value is not UTF-8")
				}
				if pos+1 < len(raw) && raw[pos+1] != ' ' {
					return "", pos, errors.New("quoted value must end at a term boundary")
				}
				return value, pos + 1, nil
			}
			if raw[pos] == '\\' && !escaped {
				escaped = true
			} else {
				escaped = false
			}
			pos++
		}
		return "", pos, errors.New("unterminated quoted value")
	}
	start := pos
	for pos < len(raw) && raw[pos] != ' ' {
		pos++
	}
	value := raw[start:pos]
	for _, r := range value {
		if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || strings.ContainsRune("._/-", r)) {
			return "", pos, fmt.Errorf("invalid bare value %q", value)
		}
	}
	return value, pos, nil
}

func validQueryField(field string) bool {
	switch field {
	case "id", "status", "kind", "severity", "assignee", "milestone", "label", "project", "hold":
		return true
	default:
		return false
	}
}

// Get resolves only an exact ID or exact file anchor. Plural query grammar is
// deliberately not accepted by singular commands.
// canonicalSelector parses a selector and rewrites an exact-ID and any id: term
// through canonicalID, so a human-typed bare id (BL-123) resolves the stored
// compound (FEE-BL-123) under a namespaced project (AIRA-237 Task 1). A path
// anchor (ExactPath set) is left alone: its id is derived from the
// already-compound filename and is never namespaced. parseSelector is a
// receiver-less package function with no access to id_prefix, so the prepend
// lives here on the Store, covering the silent id: term matcher too.
func (s *Store) canonicalSelector(raw string) (selector, error) {
	sel, err := parseSelector(raw)
	if err != nil {
		return selector{}, err
	}
	if sel.ExactID != "" && sel.ExactPath == "" {
		sel.ExactID = s.canonicalID(sel.ExactID)
	}
	for i := range sel.Terms {
		if sel.Terms[i].Field == "id" && !sel.Terms[i].Text {
			sel.Terms[i].Value = s.canonicalID(sel.Terms[i].Value)
		}
	}
	return sel, nil
}

func (s *Store) Get(selector string) (TicketRecord, error) {
	if strings.TrimSpace(selector) == "" {
		return TicketRecord{}, errors.New("E_SELECTOR_INVALID: singular selector is empty")
	}
	sel, err := s.canonicalSelector(selector)
	if err != nil {
		return TicketRecord{}, err
	}
	if sel.ExactID == "" {
		return TicketRecord{}, errors.New("E_SELECTOR_INVALID: singular selector must be an exact ID or file anchor")
	}
	return s.exactRecord(sel.ExactID, sel.ExactPath)
}

// TicketAllocationOrigin reports whether the machine-wide ledger holds a ticket
// allocation (allocated or materialised) for the exact id named by `selector`,
// and the absolute path it was ORIGINALLY recorded at. It is the `aira get`
// verb's absence diagnosis (AIRA-270): a caller whose get found no ticket file in
// THIS worktree can then tell an id that was minted in this project — present on
// another branch/worktree, or lost when a worktree was removed — apart from one
// that never existed.
//
// It reads the ledger ONLY. It makes NO claim about whether the file is present
// anywhere or is lost, and it deliberately never stats the recorded path: that
// path is frozen at the creating worktree (a materialised row's path is never
// re-pointed — store.go), so a create-in-worktree/commit/merge/remove lifecycle
// leaves it dangling for a ticket that is committed and present everywhere. The
// returned path is HISTORICAL FACT for the message ("originally recorded at ..."),
// never a liveness signal.
//
// ok is false for a non-exact selector, a FILE-ANCHOR selector (one that names a
// path, e.g. `.aira/tickets/AIRA-1.md` — that lookup asks about a specific file,
// not "where is this id", and its own path already names what is absent), a
// never-allocated id, or a non-ticket (requirement) allocation. The id match
// reconstructs the canonical id in SQL exactly as check.go does; suffix is at
// most one lowercase letter, so prefix-number-suffix is unambiguous. state is
// restricted to the two minted states that expect a file (a terminal state like
// 'retired' must not read as "not in worktree").
func (s *Store) TicketAllocationOrigin(selector string) (id, path string, ok bool, err error) {
	sel, serr := s.canonicalSelector(selector)
	// ExactPath!="" is a file-anchor selector: it carries a derived ExactID too, so
	// guard it out explicitly to keep this scoped to bare `aira get <id>` lookups.
	if serr != nil || sel.ExactID == "" || sel.ExactPath != "" {
		return "", "", false, nil
	}
	scanErr := s.db.QueryRow(
		`SELECT path FROM allocations
		 WHERE project_id=? AND kind='ticket' AND state IN ('allocated', 'materialised')
		   AND prefix || '-' || CAST(number AS TEXT) || suffix = ?
		 LIMIT 1`, s.projectID, sel.ExactID).Scan(&path)
	if errors.Is(scanErr, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if scanErr != nil {
		return "", "", false, scanErr
	}
	return sel.ExactID, path, true, nil
}

// List returns all current-worktree matches. It does not apply the output cap;
// the core applies that cap after it has computed the total and distribution.
func (s *Store) List(selector string) ([]TicketRecord, error) {
	sel, err := s.canonicalSelector(selector)
	if err != nil {
		return nil, err
	}
	if sel.ExactID != "" {
		record, err := s.exactRecord(sel.ExactID, sel.ExactPath)
		// A broken ticket file makes an exact-ID LISTING empty rather than an
		// error; AIRA-170 keeps that unchanged for the refusals that moved from
		// E_CONFIG_INVALID to E_TICKET_INVALID by classifying both.
		if ErrorCode(err) == "E_NOT_FOUND" || isTicketFileInvalidCode(ErrorCode(err)) {
			return []TicketRecord{}, nil
		}
		if err != nil {
			return nil, err
		}
		return []TicketRecord{record}, nil
	}
	return s.records(selectorFilter{Terms: sel.Terms})
}

type selectorFilter struct {
	Terms []queryTerm
}

func (s *Store) records(filter selectorFilter) ([]TicketRecord, error) {
	indexed, err := s.indexedDigests()
	if err != nil {
		return nil, err
	}
	tickets, _, _, inconclusive, err := scanTickets(s.root, s.worktreeID, s.projectSlug)
	if err != nil {
		return nil, err
	}
	if inconclusive {
		return nil, indexUnestablishedError()
	}
	stale := indexStale(indexed, tickets)
	result := make([]TicketRecord, 0, len(tickets))
	for _, scanned := range tickets {
		record := TicketRecord{Ticket: scanned.Ticket, Body: scanned.Body, Path: repoPath(s.root, scanned.Path), WorktreeID: s.worktreeID, Digest: scanned.Digest}
		if stale || indexed[scanned.Ticket.ID] != scanned.Digest {
			record.Warnings = []string{"W_STALE_INDEX"}
		}
		if matchesTerms(record, filter.Terms) {
			result = append(result, record)
		}
	}
	sortRecords(result)
	return result, nil
}

func (s *Store) exactRecord(id, anchor string) (TicketRecord, error) {
	path := filepath.Join(s.root, ".aira", "tickets", id+".md")
	if anchor != "" {
		path = filepath.Join(s.root, filepath.FromSlash(anchor))
	}
	if _, statErr := os.Lstat(path); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return TicketRecord{}, errors.New("E_NOT_FOUND: selector matched no tickets")
		}
		return TicketRecord{}, statErr
	}
	data, outcome, err := readRegularTicket(path)
	if outcome == scanReadInconclusive {
		return TicketRecord{}, indexUnestablishedError()
	}
	if err != nil {
		return TicketRecord{}, err
	}
	ticket, body, err := domain.ParseTicket(data)
	if err != nil {
		return TicketRecord{}, err
	}
	if ticket.ID != id || filepath.Base(path) != id+".md" {
		return TicketRecord{}, fmt.Errorf("E_CONFIG_INVALID: filename/frontmatter mismatch %s", repoPath(s.root, path))
	}
	record := TicketRecord{Ticket: ticket, Body: body, Path: repoPath(s.root, path), WorktreeID: s.worktreeID, Digest: digestBytes(data)}
	if relations, relationWarnings, relationErr := s.exactRelationViews(id, ticket, record.Path); relationErr != nil {
		return TicketRecord{}, relationErr
	} else {
		record.Relations = relations
		record.Warnings = appendUniqueStrings(record.Warnings, relationWarnings...)
	}
	var indexedDigest string
	err = s.db.QueryRow(`SELECT digest FROM tickets WHERE project_id=? AND worktree_id=? AND id=?`, s.projectID, s.worktreeID, id).Scan(&indexedDigest)
	if err == nil && indexedDigest != record.Digest {
		record.Warnings = appendUniqueStrings(record.Warnings, "W_STALE_INDEX")
	} else if errors.Is(err, sql.ErrNoRows) {
		record.Warnings = appendUniqueStrings(record.Warnings, "W_STALE_INDEX")
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return TicketRecord{}, err
	}
	return record, nil
}

// exactRelationViews builds relation views and relation warnings for one ticket
// using its parsed frontmatter plus indexed SQLite relation edges stored on
// other tickets — avoiding an O(N) full-directory scan of .aira/tickets/*.md.
func (s *Store) exactRelationViews(id string, ticket domain.Ticket, canonicalPath string) ([]domain.RelationView, []string, error) {
	views := make([]domain.RelationView, 0, len(ticket.Relations))
	seen := make(map[domain.RelationView]struct{}, len(ticket.Relations))
	var warnings []string
	addView := func(v domain.RelationView) {
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			views = append(views, v)
		}
	}
	for _, rel := range ticket.Relations {
		if !domain.ValidRelationKind(rel.Kind) || rel.From == rel.To {
			warnings = appendUniqueStrings(warnings, "W_RELATION_INVALID")
			continue
		}
		for _, ep := range []string{rel.From, rel.To} {
			if ep == id {
				continue
			}
			if _, statErr := os.Lstat(s.ticketPath(ep)); statErr != nil {
				if errors.Is(statErr, os.ErrNotExist) {
					warnings = appendUniqueStrings(warnings, "W_RELATION_TARGET_MISSING")
				} else {
					warnings = appendUniqueStrings(warnings, "W_RELATION_UNOBSERVABLE")
				}
			}
		}
		if domain.CanonicalRelationOwner(rel.From, rel.To) != id {
			warnings = appendUniqueStrings(warnings, "W_RELATION_INVALID")
		}
		if rel.From == id {
			addView(domain.RelationView{Kind: rel.Kind, From: id, To: rel.To})
		} else if rel.To == id {
			addView(domain.RelationView{Kind: rel.Kind.Inverse(), From: id, To: rel.From})
		}
	}
	rows, err := s.db.Query(
		`SELECT r.kind, r.from_id, r.to_id, r.canonical_file, COALESCE(t.digest, '')
		 FROM relations r
		 LEFT JOIN tickets t ON t.project_id=r.project_id AND t.worktree_id=r.worktree_id AND t.path=r.canonical_file
		 WHERE r.project_id=? AND r.worktree_id=? AND r.canonical_file <> ? AND (r.from_id=? OR r.to_id=?)`,
		s.projectID, s.worktreeID, canonicalPath, id, id,
	)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	type cfState int
	const (
		cfClean cfState = iota
		cfMissing
		cfStaleParsed
	)
	checkedCF := map[string]cfState{}
	for rows.Next() {
		var kindStr, fromID, toID, cf, indexedDigest string
		if err := rows.Scan(&kindStr, &fromID, &toID, &cf, &indexedDigest); err != nil {
			return nil, nil, err
		}
		state, checked := checkedCF[cf]
		if !checked {
			data, outcome, readErr := readRegularTicket(repoAbsolutePath(s.root, cf))
			if readErr != nil {
				state = cfMissing
			} else if outcome == scanReadInconclusive {
				warnings = appendUniqueStrings(warnings, "W_STALE_INDEX")
				state = cfMissing
			} else if indexedDigest == "" || digestBytes(data) != indexedDigest {
				warnings = appendUniqueStrings(warnings, "W_STALE_INDEX")
				state = cfStaleParsed
				if otherTicket, _, parseErr := domain.ParseTicket(data); parseErr == nil {
					for _, rel := range otherTicket.Relations {
						if !domain.ValidRelationKind(rel.Kind) || rel.From == rel.To {
							continue
						}
						if domain.CanonicalRelationOwner(rel.From, rel.To) != otherTicket.ID {
							continue
						}
						if rel.From == id {
							addView(domain.RelationView{Kind: rel.Kind, From: id, To: rel.To})
						} else if rel.To == id {
							addView(domain.RelationView{Kind: rel.Kind.Inverse(), From: id, To: rel.From})
						}
					}
				}
			} else {
				state = cfClean
			}
			checkedCF[cf] = state
		}
		if state != cfClean {
			continue
		}
		kind := domain.RelationKind(kindStr)
		if fromID == id {
			addView(domain.RelationView{Kind: kind, From: id, To: toID})
		} else if toID == id {
			addView(domain.RelationView{Kind: kind.Inverse(), From: id, To: fromID})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	sort.Slice(views, func(i, j int) bool {
		if views[i].Kind != views[j].Kind {
			return views[i].Kind < views[j].Kind
		}
		if views[i].From != views[j].From {
			return domain.IDLess(views[i].From, views[j].From)
		}
		return domain.IDLess(views[i].To, views[j].To)
	})
	return views, warnings, nil
}

func appendUniqueStrings(values []string, additions ...string) []string {
	for _, addition := range additions {
		if !containsString(values, addition) {
			values = append(values, addition)
		}
	}
	return values
}

// ticketExists validates only the ticket file itself. Lease coordination uses
// this lighter check so an unrelated relation-integrity finding cannot block it.
func (s *Store) ticketExists(id string) error {
	if _, statErr := os.Lstat(s.ticketPath(id)); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return errors.New("E_NOT_FOUND: selector matched no tickets")
		}
		return statErr
	}
	_, outcome, err := readRegularTicket(s.ticketPath(id))
	if outcome == scanReadInconclusive {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("E_NOT_FOUND: selector matched no tickets")
		}
		return indexUnestablishedError()
	}
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("E_NOT_FOUND: selector matched no tickets")
	}
	return err
}

func (s *Store) indexedDigests() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT id, digest FROM tickets WHERE project_id=? AND worktree_id=?`, s.projectID, s.worktreeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]string{}
	for rows.Next() {
		var id, digest string
		if err := rows.Scan(&id, &digest); err != nil {
			return nil, err
		}
		result[id] = digest
	}
	return result, rows.Err()
}

func repoPath(root, path string) string {
	if !filepath.IsAbs(filepath.FromSlash(path)) {
		return filepath.ToSlash(filepath.Clean(filepath.FromSlash(path)))
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return filepath.ToSlash(path)
	}
	return filepath.ToSlash(rel)
}

func repoAbsolutePath(root, path string) string {
	if filepath.IsAbs(filepath.FromSlash(path)) {
		return filepath.FromSlash(path)
	}
	return filepath.Join(root, filepath.FromSlash(path))
}

func readRegularTicket(path string) ([]byte, scanReadOutcome, error) {
	return readRegularFile(path, "E_CONFIG_INVALID: ticket path is not a regular file")
}

// readRegularFile stably reads path, refusing a non-regular file with
// notRegular. A missing file is an inconclusive read, not an error.
func readRegularFile(path, notRegular string) ([]byte, scanReadOutcome, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, scanReadInconclusive, nil
		}
		return nil, scanReadStable, err
	}
	if !info.Mode().IsRegular() {
		return nil, scanReadStable, errors.New(notRegular)
	}
	data, outcome, err := stableReadFile(path)
	if errors.Is(err, errNotRegularScanFile) {
		return nil, scanReadStable, errors.New(notRegular)
	}
	return data, outcome, err
}

func matchesTerms(record TicketRecord, terms []queryTerm) bool {
	for _, term := range terms {
		var matched bool
		switch term.Field {
		case "id":
			matched = record.Ticket.ID == term.Value
		case "status":
			matched = string(record.Ticket.Status) == term.Value
		case "kind":
			matched = string(record.Ticket.Kind) == term.Value
		case "severity":
			matched = string(record.Ticket.Severity) == term.Value
		case "project":
			matched = record.Ticket.Project == term.Value
		case "assignee":
			matched = record.Ticket.Assignee != nil && *record.Ticket.Assignee == term.Value
		case "milestone":
			matched = record.Ticket.Milestone != nil && *record.Ticket.Milestone == term.Value
		case "hold":
			// Accept the same boolean forms SetTicket does (true/false/1/0/t/f),
			// so `list hold:1` is not a silently-empty result while `set hold=1`
			// works. An unparseable value simply matches nothing.
			if want, err := strconv.ParseBool(term.Value); err == nil {
				matched = record.Ticket.Hold == want
			}
		case "label":
			for _, label := range record.Ticket.Labels {
				if label == term.Value {
					matched = true
					break
				}
			}
		case "text":
			matched = strings.Contains(strings.ToLower(record.Ticket.Title+"\n"+record.Body), strings.ToLower(term.Value))
		}
		if !matched {
			return false
		}
	}
	return true
}

type CountResult struct {
	Total        int            `json:"total"`
	Distribution map[string]int `json:"distribution,omitempty"`
	By           string         `json:"by"`
	Warnings     []string       `json:"-"`
}

func (s *Store) Count(selector, by string) (CountResult, error) {
	if !validDistributionField(by) {
		return CountResult{}, fmt.Errorf("E_SELECTOR_INVALID: unsupported distribution field %q", by)
	}
	rows, err := s.List(selector)
	if err != nil {
		return CountResult{}, err
	}
	result := countRows(rows, by)
	for _, row := range rows {
		for _, warning := range row.Warnings {
			if !containsString(result.Warnings, warning) {
				result.Warnings = append(result.Warnings, warning)
			}
		}
	}
	return result, nil
}

func countRows(rows []TicketRecord, by string) CountResult {
	result := CountResult{Total: len(rows), By: by, Distribution: map[string]int{}}
	for _, row := range rows {
		for _, value := range DistributionValues(row, by) {
			result.Distribution[value]++
		}
	}
	return result
}

func indexStale(indexed map[string]string, tickets []scannedTicket) bool {
	seen := make(map[string]bool, len(tickets))
	stale := false
	for _, ticket := range tickets {
		seen[ticket.Ticket.ID] = true
		if indexed[ticket.Ticket.ID] != ticket.Digest {
			stale = true
		}
	}
	for id := range indexed {
		if !seen[id] {
			stale = true
		}
	}
	return stale
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func validDistributionField(field string) bool {
	switch field {
	case "status", "kind", "severity", "hold", "project", "label", "assignee", "milestone":
		return true
	default:
		return false
	}
}

// DistributionValues returns the bucket(s) a ticket counts in for a
// distribution by field by; an unknown field is "(unknown)".
func DistributionValues(row TicketRecord, by string) []string {
	switch by {
	case "status":
		return []string{string(row.Ticket.Status)}
	case "kind":
		return []string{string(row.Ticket.Kind)}
	case "severity":
		return []string{string(row.Ticket.Severity)}
	case "hold":
		return []string{strconv.FormatBool(row.Ticket.Hold)}
	case "project":
		return []string{row.Ticket.Project}
	case "assignee":
		if row.Ticket.Assignee == nil {
			return []string{"(none)"}
		}
		return []string{*row.Ticket.Assignee}
	case "milestone":
		if row.Ticket.Milestone == nil {
			return []string{"(none)"}
		}
		return []string{*row.Ticket.Milestone}
	case "label":
		if len(row.Ticket.Labels) == 0 {
			return []string{"(none)"}
		}
		return row.Ticket.Labels
	default:
		return []string{"(unknown)"}
	}
}

func sortRecords(records []TicketRecord) {
	sort.SliceStable(records, func(i, j int) bool {
		leftPrefix, leftNumber, leftSuffix := splitTicketID(records[i].Ticket.ID)
		rightPrefix, rightNumber, rightSuffix := splitTicketID(records[j].Ticket.ID)
		if leftPrefix != rightPrefix {
			return leftPrefix < rightPrefix
		}
		if leftNumber != rightNumber {
			return leftNumber < rightNumber
		}
		return leftSuffix < rightSuffix // deterministic tiebreak for split-suffix siblings (AIRA-237 Task 3)
	})
}
