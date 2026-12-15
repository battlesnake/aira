package domain

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// covers: AIRA-392, AIRA-403

// Entry-v1 problem codes (section 2.11).
const (
	CodeEntryName       = "E_ENTRY_NAME"
	CodeEntryPrefix     = "E_ENTRY_PREFIX"
	CodeEntryText       = "E_ENTRY_TEXT"
	CodeEntryFrame      = "E_ENTRY_FRAME"
	CodeEntryLine       = "E_ENTRY_LINE"
	CodeEntryKey        = "E_ENTRY_KEY"
	CodeEntryValue      = "E_ENTRY_VALUE"
	CodeEntryStatus     = "E_ENTRY_STATUS"
	CodeEntrySuperseded = "E_ENTRY_SUPERSEDED"
)

// EntryField is one front-matter key/value pair.
type EntryField struct {
	Key   string
	Value string
}

// EntryProblem is one validation finding in the entry-v1 problem shape (2.11).
type EntryProblem struct {
	Path    string  `json:"path"`
	ID      *string `json:"id"`
	Code    string  `json:"code"`
	Message string  `json:"message"`
}

// Entry is the result of parsing a single entry-v1 file through stages 1-3.
type Entry struct {
	ID        string
	FileName  string
	Prefix    string
	Class     string
	Fields    []EntryField
	Body      string
	Title     string
	Stage12OK bool
	Problems  []EntryProblem
}

// FieldValue returns the value of key in Fields, if present.
func (e Entry) FieldValue(key string) (string, bool) {
	for _, f := range e.Fields {
		if f.Key == key {
			return f.Value, true
		}
	}
	return "", false
}

// FieldMap returns a fresh map of the entry's front-matter fields.
func (e Entry) FieldMap() map[string]string {
	m := make(map[string]string, len(e.Fields))
	for _, f := range e.Fields {
		m[f.Key] = f.Value
	}
	return m
}

// EntryStoreFile is one directory entry in a store listing handed to
// ValidateEntryStore.
type EntryStoreFile struct {
	Name      string
	IsRegular bool
	Data      []byte
}

// EntryStoreResult holds all parsed entries and all stage 1-4 problems for a
// store.
type EntryStoreResult struct {
	Entries  []Entry
	Problems []EntryProblem
}

// EntryEditOp specifies an entry-v1 edit operation (section 2.12).
type EntryEditOp struct {
	Set    [][2]string
	Unset  []string
	Append [][2]string
	Remove [][2]string
	Note   *string
}

// EntryEditResult is the outcome of ApplyEntryEdit.
// When BeforeInvalid is true, the input file failed stages 1-2 and Problems
// holds those findings (callers in the write layer report E_ENTRY_INVALID).
type EntryEditResult struct {
	After         []byte
	ErrorCode     string
	Problems      []EntryProblem
	BeforeInvalid bool
}

var boldTitleRE = regexp.MustCompile(`\*\*(.+?)\*\*`)

// ParseEntryID parses a canonical bare entry ID matching
// ^[A-Z]{2,}-[1-9][0-9]*[a-z]?$.
func ParseEntryID(id string) (prefix string, number string, split byte, ok bool) {
	dash := strings.IndexByte(id, '-')
	if dash < 2 || dash >= len(id)-1 {
		return "", "", 0, false
	}
	prefix = id[:dash]
	for i := 0; i < len(prefix); i++ {
		if prefix[i] < 'A' || prefix[i] > 'Z' {
			return "", "", 0, false
		}
	}
	rest := id[dash+1:]
	if rest[0] < '1' || rest[0] > '9' {
		return "", "", 0, false
	}
	end := len(rest)
	if last := rest[end-1]; last >= 'a' && last <= 'z' {
		split = last
		end--
	}
	if end == 0 {
		return "", "", 0, false
	}
	for i := 0; i < end; i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return "", "", 0, false
		}
	}
	return prefix, rest[:end], split, true
}

// IsValidEntryID reports whether id matches the canonical entry-v1 ID grammar.
func IsValidEntryID(id string) bool {
	_, _, _, ok := ParseEntryID(id)
	return ok
}

// EntryIDFromFileName checks that name matches ^[A-Z]{2,}-[1-9][0-9]*[a-z]?\.md$
// byte-for-byte and returns the ID without ".md".
func EntryIDFromFileName(name string) (string, bool) {
	if !strings.HasSuffix(name, ".md") {
		return "", false
	}
	id := name[:len(name)-3]
	if !IsValidEntryID(id) {
		return "", false
	}
	return id, true
}

// IsValidEntryFileName reports whether name is a canonical entry-v1 file name.
func IsValidEntryFileName(name string) bool {
	_, ok := EntryIDFromFileName(name)
	return ok
}

// EntryIDLess orders canonical entry IDs by prefix in byte order, then by
// numeric value as an integer, then by optional split letter with "no letter"
// first: BL-9 < BL-10 < BL-10a < BL-100 < IN-4 < IN-4b (section 2.2).
// For non-canonical strings it falls back to a total strict weak order.
func EntryIDLess(a, b string) bool {
	if a == b {
		return false
	}
	ap, an, as, aok := ParseEntryID(a)
	bp, bn, bs, bok := ParseEntryID(b)
	if !aok || !bok {
		if aok != bok {
			return aok
		}
		return a < b
	}
	if ap != bp {
		return ap < bp
	}
	if len(an) != len(bn) {
		return len(an) < len(bn)
	}
	if an != bn {
		return an < bn
	}
	return as < bs
}

// CanonicalizeEntryID normalises a user-typed ID: surrounding space is removed,
// an optional matching impliedPrefix (e.g. "FEE-") is stripped, the prefix is
// upper-cased, and any trailing split letter is lower-cased (section 2.2).
func CanonicalizeEntryID(raw string, impliedPrefix string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	parts := strings.Split(s, "-")
	if len(parts) == 3 && impliedPrefix != "" && asciiUpper(parts[0]) == asciiUpper(impliedPrefix) {
		parts = parts[1:]
	}
	if len(parts) != 2 {
		return "", false
	}
	cand := asciiUpper(parts[0]) + "-" + asciiLower(parts[1])
	if !IsValidEntryID(cand) {
		return "", false
	}
	return cand, true
}

func asciiUpper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - ('a' - 'A')
		}
	}
	return string(b)
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// ValidateEntryGeneralValue checks the general front-matter value rules (2.7).
func ValidateEntryGeneralValue(val string) error {
	if val == "" {
		return errors.New("value must not be empty")
	}
	if !utf8.ValidString(val) {
		return errors.New("value must be valid UTF-8")
	}
	for _, r := range val {
		if isControlChar(r) {
			return fmt.Errorf("value must not contain control character U+%04X", r)
		}
	}
	first, _ := utf8.DecodeRuneInString(val)
	last, _ := utf8.DecodeLastRuneInString(val)
	if isSpaceSeparator(first) {
		return errors.New("value must not start with a space separator")
	}
	if isSpaceSeparator(last) {
		return errors.New("value must not end with a space separator")
	}
	if isYAMLIndicator(first) {
		return fmt.Errorf("value must not start with indicator character %q", first)
	}
	if strings.Contains(val, ": ") {
		return errors.New("value must not contain \": \"")
	}
	if strings.Contains(val, " #") {
		return errors.New("value must not contain \" #\"")
	}
	return nil
}

// ParseEntryList validates and splits a list-typed front-matter value per 2.7.
// The caller should ensure val satisfies the general value rule first.
func ParseEntryList(val string) ([]string, bool) {
	if val == "" {
		return nil, false
	}
	tokens := strings.Split(val, ", ")
	seen := make(map[string]bool, len(tokens))
	for _, tok := range tokens {
		if !isValidListToken(tok) {
			return nil, false
		}
		if seen[tok] {
			return nil, false
		}
		seen[tok] = true
	}
	return tokens, true
}

func isValidListToken(tok string) bool {
	if tok == "" || !utf8.ValidString(tok) {
		return false
	}
	if strings.ContainsRune(tok, ',') {
		return false
	}
	for _, r := range tok {
		if isControlChar(r) {
			return false
		}
	}
	first, _ := utf8.DecodeRuneInString(tok)
	last, _ := utf8.DecodeLastRuneInString(tok)
	if isSpaceSeparator(first) || isSpaceSeparator(last) {
		return false
	}
	if isYAMLIndicator(first) {
		return false
	}
	if strings.Contains(tok, ": ") || strings.Contains(tok, " #") {
		return false
	}
	return true
}

// DeriveEntryTitle derives the display title from an entry body per 2.9.
func DeriveEntryTitle(body string) string {
	para := body
	if idx := strings.Index(body, "\n\n"); idx >= 0 {
		para = body[:idx]
	}
	para = strings.Trim(para, " \t\n")

	var title string
	if m := boldTitleRE.FindStringSubmatch(para); len(m) == 2 {
		title = m[1]
	} else {
		title = para
		for i := 0; i < len(para)-1; i++ {
			b := para[i]
			if b == '.' || b == '!' || b == '?' {
				next := para[i+1]
				if next == ' ' || next == '\t' || next == '\n' {
					title = para[:i+1]
					break
				}
			}
		}
	}

	if utf8.RuneCountInString(title) > 200 {
		runes := []rune(title)
		title = string(runes[:199]) + "\u2026"
	}
	return title
}

// ContainsIDMention reports whether text contains an untyped reference to id
// bounded by non-[A-Za-z0-9_] characters on both sides (section 2.9).
func ContainsIDMention(text, id string) bool {
	if id == "" || len(text) < len(id) {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(text[offset:], id)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(id)
		beforeOK := start == 0 || !isMentionWordByte(text[start-1])
		afterOK := end == len(text) || !isMentionWordByte(text[end])
		if beforeOK && afterOK {
			return true
		}
		offset = start + 1
		if offset >= len(text) {
			return false
		}
	}
}

func isMentionWordByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}

// NormalizeEntryUserText normalises user-supplied body or note text per 2.12:
// leading and trailing '\n' are removed; the remainder must be non-empty,
// obey 2.4 text rules, and not start with space or tab.
// On success code is "". On failure code is E_ENTRY_TEXT or E_ENTRY_FRAME.
func NormalizeEntryUserText(raw string) (string, string, string) {
	if err := validateEntryTextBytes([]byte(raw), true); err != nil {
		return "", CodeEntryText, err.Error()
	}
	trimmed := strings.Trim(raw, "\n")
	if strings.HasPrefix(trimmed, "\ufeff") {
		return "", CodeEntryText, "text must not start with a UTF-8 BOM"
	}
	if trimmed == "" {
		return "", CodeEntryFrame, "text must not be empty"
	}
	if trimmed[0] == ' ' || trimmed[0] == '\t' {
		return "", CodeEntryFrame, "text must not start with space or tab"
	}
	return trimmed, "", ""
}

// ParseEntry parses and validates one entry-v1 file through stages 1-3.
func ParseEntry(cfg EntryStoreConfig, fileName string, data []byte) Entry {
	relPath := entryRelPath(cfg.Dir, fileName)
	entry := Entry{FileName: fileName}

	// Stage 1.1: file name (2.2).
	id, ok := EntryIDFromFileName(fileName)
	if !ok {
		entry.Problems = []EntryProblem{{
			Path:    relPath,
			ID:      nil,
			Code:    CodeEntryName,
			Message: fmt.Sprintf("file name %q is not a canonical entry name", fileName),
		}}
		return entry
	}
	entry.ID = id
	idPtr := stringPtr(id)
	prefix, _, _, _ := ParseEntryID(id)
	entry.Prefix = prefix

	// Stage 1.2: declared prefix (2.2).
	cls, ok := cfg.ClassForPrefix(prefix)
	if !ok {
		entry.Problems = []EntryProblem{{
			Path:    relPath,
			ID:      idPtr,
			Code:    CodeEntryPrefix,
			Message: fmt.Sprintf("prefix %q is not declared in any class", prefix),
		}}
		return entry
	}
	entry.Class = cls.Name

	// Stage 1.3: file text rules (2.4).
	if err := validateEntryTextBytes(data, true); err != nil {
		entry.Problems = []EntryProblem{{
			Path:    relPath,
			ID:      idPtr,
			Code:    CodeEntryText,
			Message: err.Error(),
		}}
		return entry
	}

	// Stage 1.4: frame rules (2.5).
	text := string(data)
	fmLines, body, frameErr := splitEntryFrame(text)
	if frameErr != nil {
		entry.Problems = []EntryProblem{{
			Path:    relPath,
			ID:      idPtr,
			Code:    CodeEntryFrame,
			Message: frameErr.Error(),
		}}
		return entry
	}

	// Stage 2: front-matter lines and keys (2.6).
	keyPos := make(map[string]int, 1+len(cls.Keys))
	keyPos["status"] = 0
	for i, k := range cls.Keys {
		keyPos[k.Name] = i + 1
	}

	var stage2Problems []EntryProblem
	seenKeys := make(map[string]bool, len(fmLines))
	maxPos := -1
	fields := make([]EntryField, 0, len(fmLines))

	for idx, line := range fmLines {
		lineNo := idx + 2 // line 1 is opening "---"
		key, val, hasSep := strings.Cut(line, ": ")
		if !hasSep || !isValidEntryKeyName(key) || val == "" {
			stage2Problems = append(stage2Problems, EntryProblem{
				Path:    relPath,
				ID:      idPtr,
				Code:    CodeEntryLine,
				Message: fmt.Sprintf("line %d is not a valid \"key: value\" front-matter line", lineNo),
			})
			continue
		}
		pos, allowed := keyPos[key]
		if !allowed {
			stage2Problems = append(stage2Problems, EntryProblem{
				Path:    relPath,
				ID:      idPtr,
				Code:    CodeEntryKey,
				Message: fmt.Sprintf("line %d: key %q is not allowed for class %q", lineNo, key, cls.Name),
			})
			continue
		}
		if seenKeys[key] {
			stage2Problems = append(stage2Problems, EntryProblem{
				Path:    relPath,
				ID:      idPtr,
				Code:    CodeEntryKey,
				Message: fmt.Sprintf("line %d: duplicate key %q", lineNo, key),
			})
			continue
		}
		seenKeys[key] = true
		if pos < maxPos {
			stage2Problems = append(stage2Problems, EntryProblem{
				Path:    relPath,
				ID:      idPtr,
				Code:    CodeEntryKey,
				Message: fmt.Sprintf("line %d: key %q is out of class order", lineNo, key),
			})
		} else {
			maxPos = pos
		}
		fields = append(fields, EntryField{Key: key, Value: val})
	}

	if len(stage2Problems) > 0 {
		entry.Problems = stage2Problems
		return entry
	}

	entry.Stage12OK = true
	entry.Fields = fields
	entry.Body = body
	entry.Title = DeriveEntryTitle(body)

	// Stage 3: values, status, and superseded_by presence (2.7, 2.8).
	var stage3Problems []EntryProblem
	hasStatus := false
	statusValid := false
	statusVal := ""
	hasSupersededBy := false

	for _, f := range fields {
		if f.Key == "status" {
			hasStatus = true
			statusVal = f.Value
		}
		if f.Key == "superseded_by" {
			hasSupersededBy = true
		}

		if err := ValidateEntryGeneralValue(f.Value); err != nil {
			stage3Problems = append(stage3Problems, EntryProblem{
				Path:    relPath,
				ID:      idPtr,
				Code:    CodeEntryValue,
				Message: fmt.Sprintf("key %q: %v", f.Key, err),
			})
			continue
		}

		if f.Key == "status" {
			if cls.HasStatus(f.Value) {
				statusValid = true
			} else {
				stage3Problems = append(stage3Problems, EntryProblem{
					Path:    relPath,
					ID:      idPtr,
					Code:    CodeEntryStatus,
					Message: fmt.Sprintf("invalid status %q for class %q; allowed statuses: %s", f.Value, cls.Name, strings.Join(cls.Statuses, ", ")),
				})
			}
			continue
		}

		keyCfg, _, _ := cls.KeyByName(f.Key)
		switch keyCfg.Type {
		case "enum":
			if !sliceContains(keyCfg.Values, f.Value) {
				stage3Problems = append(stage3Problems, EntryProblem{
					Path:    relPath,
					ID:      idPtr,
					Code:    CodeEntryValue,
					Message: fmt.Sprintf("key %q: value %q is not in allowed values (%s)", f.Key, f.Value, strings.Join(keyCfg.Values, ", ")),
				})
			}
		case "id":
			if !IsValidEntryID(f.Value) {
				stage3Problems = append(stage3Problems, EntryProblem{
					Path:    relPath,
					ID:      idPtr,
					Code:    CodeEntryValue,
					Message: fmt.Sprintf("key %q: value %q is not a canonical bare entry ID", f.Key, f.Value),
				})
			}
		case "list":
			if _, ok := ParseEntryList(f.Value); !ok {
				stage3Problems = append(stage3Problems, EntryProblem{
					Path:    relPath,
					ID:      idPtr,
					Code:    CodeEntryValue,
					Message: fmt.Sprintf("key %q: value %q is not a valid list", f.Key, f.Value),
				})
			}
		}
	}

	if !hasStatus {
		stage3Problems = append(stage3Problems, EntryProblem{
			Path:    relPath,
			ID:      idPtr,
			Code:    CodeEntryStatus,
			Message: fmt.Sprintf("missing required key \"status\" for class %q; allowed statuses: %s", cls.Name, strings.Join(cls.Statuses, ", ")),
		})
	}

	if statusValid {
		if statusVal == "superseded" && !hasSupersededBy {
			stage3Problems = append(stage3Problems, EntryProblem{
				Path:    relPath,
				ID:      idPtr,
				Code:    CodeEntrySuperseded,
				Message: "status is \"superseded\" but key \"superseded_by\" is missing",
			})
		} else if statusVal != "superseded" && hasSupersededBy {
			stage3Problems = append(stage3Problems, EntryProblem{
				Path:    relPath,
				ID:      idPtr,
				Code:    CodeEntrySuperseded,
				Message: fmt.Sprintf("key \"superseded_by\" is only allowed when status is \"superseded\" (got %q)", statusVal),
			})
		}
	}

	entry.Problems = stage3Problems
	return entry
}

// RenderEntry renders an entry-v1 document canonically in class key order (2.12).
func RenderEntry(cls EntryClassConfig, fields map[string]string, body string) []byte {
	var buf bytes.Buffer
	buf.WriteString("---\n")
	if v, ok := fields["status"]; ok {
		buf.WriteString("status: ")
		buf.WriteString(v)
		buf.WriteByte('\n')
	}
	for _, k := range cls.Keys {
		if v, ok := fields[k.Name]; ok {
			buf.WriteString(k.Name)
			buf.WriteString(": ")
			buf.WriteString(v)
			buf.WriteByte('\n')
		}
	}
	buf.WriteString("---\n")
	buf.WriteString(body)
	buf.WriteByte('\n')
	return buf.Bytes()
}

// ApplyEntryEdit applies an EntryEditOp to before bytes and validates the
// resulting entry through stages 1-3 (section 2.12).
func ApplyEntryEdit(cfg EntryStoreConfig, fileName string, before []byte, op EntryEditOp) EntryEditResult {
	parsed := ParseEntry(cfg, fileName, before)
	if !parsed.Stage12OK {
		return EntryEditResult{
			Problems:      parsed.Problems,
			BeforeInvalid: true,
		}
	}

	relPath := entryRelPath(cfg.Dir, fileName)
	idPtr := stringPtr(parsed.ID)
	cls, _ := cfg.ClassForPrefix(parsed.Prefix)
	fail := func(code, msg string) EntryEditResult {
		return EntryEditResult{
			ErrorCode: code,
			Problems: []EntryProblem{{
				Path:    relPath,
				ID:      idPtr,
				Code:    code,
				Message: msg,
			}},
		}
	}

	fields := parsed.FieldMap()
	body := parsed.Body

	for _, kv := range op.Set {
		key, val := kv[0], kv[1]
		if !isValidEntryKeyName(key) || val == "" {
			return fail(CodeEntryLine, fmt.Sprintf("invalid set %q=%q: key must match ^[a-z][a-z0-9_]*$ and value must be non-empty", key, val))
		}
		if key != "status" {
			if _, _, ok := cls.KeyByName(key); !ok {
				return fail(CodeEntryKey, fmt.Sprintf("key %q is not allowed for class %q", key, cls.Name))
			}
		}
		if err := validateEntryTextBytes([]byte(val), false); err != nil {
			return fail(CodeEntryText, fmt.Sprintf("key %q: %v", key, err))
		}
		if strings.ContainsRune(val, '\n') {
			return fail(CodeEntryValue, fmt.Sprintf("key %q: value must not contain newline", key))
		}
		fields[key] = val
	}

	for _, key := range op.Unset {
		if !isValidEntryKeyName(key) {
			return fail(CodeEntryLine, fmt.Sprintf("invalid key name %q", key))
		}
		if key != "status" {
			if _, _, ok := cls.KeyByName(key); !ok {
				return fail(CodeEntryKey, fmt.Sprintf("key %q is not allowed for class %q", key, cls.Name))
			}
		}
		delete(fields, key)
	}

	for _, kv := range op.Append {
		key, tok := kv[0], kv[1]
		if !isValidEntryKeyName(key) {
			return fail(CodeEntryLine, fmt.Sprintf("invalid key name %q", key))
		}
		if key == "status" {
			return fail(CodeEntryValue, "key \"status\" is not a list key")
		}
		keyCfg, _, ok := cls.KeyByName(key)
		if !ok {
			return fail(CodeEntryKey, fmt.Sprintf("key %q is not allowed for class %q", key, cls.Name))
		}
		if keyCfg.Type != "list" {
			return fail(CodeEntryValue, fmt.Sprintf("key %q has type %q, not \"list\"", key, keyCfg.Type))
		}
		if err := validateEntryTextBytes([]byte(tok), false); err != nil {
			return fail(CodeEntryText, fmt.Sprintf("key %q: %v", key, err))
		}
		if !isValidListToken(tok) {
			return fail(CodeEntryValue, fmt.Sprintf("key %q: invalid list token %q", key, tok))
		}
		if cur, exists := fields[key]; exists {
			tokens, valid := ParseEntryList(cur)
			if !valid {
				return fail(CodeEntryValue, fmt.Sprintf("key %q: existing value %q is not a valid list", key, cur))
			}
			if sliceContains(tokens, tok) {
				return fail(CodeEntryValue, fmt.Sprintf("key %q: token %q is already present", key, tok))
			}
			fields[key] = cur + ", " + tok
		} else {
			fields[key] = tok
		}
	}

	for _, kv := range op.Remove {
		key, tok := kv[0], kv[1]
		if !isValidEntryKeyName(key) {
			return fail(CodeEntryLine, fmt.Sprintf("invalid key name %q", key))
		}
		if key == "status" {
			return fail(CodeEntryValue, "key \"status\" is not a list key")
		}
		keyCfg, _, ok := cls.KeyByName(key)
		if !ok {
			return fail(CodeEntryKey, fmt.Sprintf("key %q is not allowed for class %q", key, cls.Name))
		}
		if keyCfg.Type != "list" {
			return fail(CodeEntryValue, fmt.Sprintf("key %q has type %q, not \"list\"", key, keyCfg.Type))
		}
		cur, exists := fields[key]
		if !exists {
			return fail("E_NOT_FOUND", fmt.Sprintf("key %q: token %q is not present", key, tok))
		}
		tokens, valid := ParseEntryList(cur)
		if !valid {
			return fail(CodeEntryValue, fmt.Sprintf("key %q: existing value %q is not a valid list", key, cur))
		}
		idx := -1
		for i, existing := range tokens {
			if existing == tok {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fail("E_NOT_FOUND", fmt.Sprintf("key %q: token %q is not present", key, tok))
		}
		remaining := make([]string, 0, len(tokens)-1)
		remaining = append(remaining, tokens[:idx]...)
		remaining = append(remaining, tokens[idx+1:]...)
		if len(remaining) == 0 {
			delete(fields, key)
		} else {
			fields[key] = strings.Join(remaining, ", ")
		}
	}

	if op.Note != nil {
		normalized, code, msg := NormalizeEntryUserText(*op.Note)
		if code != "" {
			return fail(code, msg)
		}
		body = body + "\n\n" + normalized
	}

	after := RenderEntry(cls, fields, body)
	checked := ParseEntry(cfg, fileName, after)
	if len(checked.Problems) > 0 {
		return EntryEditResult{
			ErrorCode: checked.Problems[0].Code,
			Problems:  checked.Problems,
		}
	}
	return EntryEditResult{After: after}
}

// ValidateEntryStore evaluates a whole store listing through stages 1-4
// (sections 2.2, 2.3, 2.10, 2.11).
func ValidateEntryStore(cfg EntryStoreConfig, files []EntryStoreFile) EntryStoreResult {
	entries, problems, _ := validateEntryStore(cfg, files)
	return EntryStoreResult{
		Entries:  entries,
		Problems: problems,
	}
}

// ValidateEntryStoreStage4 returns only the stage-4 cross-entry problems
// (section 2.10) for a store listing, sharing the single validator
// implementation with ValidateEntryStore (R3).
// covers: AIRA-403
func ValidateEntryStoreStage4(cfg EntryStoreConfig, files []EntryStoreFile) []EntryProblem {
	_, _, stage4 := validateEntryStore(cfg, files)
	return stage4
}

func validateEntryStore(cfg EntryStoreConfig, files []EntryStoreFile) ([]Entry, []EntryProblem, []EntryProblem) {
	sorted := make([]EntryStoreFile, 0, len(files))
	for _, f := range files {
		if strings.HasPrefix(f.Name, ".") {
			continue
		}
		sorted = append(sorted, f)
	}
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Name < sorted[j].Name
	})

	var entries []Entry
	var problems []EntryProblem
	var stage4 []EntryProblem
	byID := make(map[string]int, len(sorted))

	for _, f := range sorted {
		relPath := entryRelPath(cfg.Dir, f.Name)
		if !f.IsRegular {
			problems = append(problems, EntryProblem{
				Path:    relPath,
				ID:      nil,
				Code:    CodeEntryName,
				Message: fmt.Sprintf("%q is not a regular file", f.Name),
			})
			continue
		}
		if !IsValidEntryFileName(f.Name) {
			problems = append(problems, EntryProblem{
				Path:    relPath,
				ID:      nil,
				Code:    CodeEntryName,
				Message: fmt.Sprintf("file name %q is not a canonical entry name", f.Name),
			})
			continue
		}
		entry := ParseEntry(cfg, f.Name, f.Data)
		byID[entry.ID] = len(entries)
		entries = append(entries, entry)
		problems = append(problems, entry.Problems...)
	}

	// Stage 4: cross-entry superseded_by rule (2.10) for entries with no
	// earlier problems.
	for i := range entries {
		if len(entries[i].Problems) > 0 {
			continue
		}
		targetID, hasTarget := entries[i].FieldValue("superseded_by")
		if !hasTarget {
			continue
		}
		relPath := entryRelPath(cfg.Dir, entries[i].FileName)
		idPtr := stringPtr(entries[i].ID)

		var reason string
		if targetID == entries[i].ID {
			reason = fmt.Sprintf("superseded_by %q must not reference the entry itself", targetID)
		} else if targetIdx, ok := byID[targetID]; !ok || !entries[targetIdx].Stage12OK {
			reason = fmt.Sprintf("superseded_by target %q does not exist or failed stage 1-2 validation", targetID)
		} else {
			target := entries[targetIdx]
			targetCls, _ := cfg.ClassForPrefix(target.Prefix)
			if targetStatus, ok := target.FieldValue("status"); ok && targetCls.IsDeadStatus(targetStatus) {
				reason = fmt.Sprintf("superseded_by target %q has dead status %q", targetID, targetStatus)
			}
		}

		if reason != "" {
			prob := EntryProblem{
				Path:    relPath,
				ID:      idPtr,
				Code:    CodeEntrySuperseded,
				Message: reason,
			}
			entries[i].Problems = append(entries[i].Problems, prob)
			problems = append(problems, prob)
			stage4 = append(stage4, prob)
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		return EntryIDLess(entries[i].ID, entries[j].ID)
	})

	return entries, problems, stage4
}

func validateEntryTextBytes(data []byte, checkLeadingBOM bool) error {
	if checkLeadingBOM && bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
		return errors.New("file must not start with a UTF-8 byte-order mark")
	}
	if !utf8.Valid(data) {
		return errors.New("file is not valid UTF-8")
	}
	for i := 0; i < len(data); {
		b := data[i]
		if b < utf8.RuneSelf {
			if b == 0x00 {
				return errors.New("file must not contain NUL (U+0000)")
			}
			if b == '\r' {
				return errors.New("file must not contain carriage return (U+000D)")
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(data[i:])
		switch r {
		case 0x0085:
			return errors.New("file must not contain NEL (U+0085)")
		case 0x2028:
			return errors.New("file must not contain LINE SEPARATOR (U+2028)")
		case 0x2029:
			return errors.New("file must not contain PARAGRAPH SEPARATOR (U+2029)")
		}
		i += size
	}
	return nil
}

func splitEntryFrame(text string) ([]string, string, error) {
	if !strings.HasPrefix(text, "---\n") {
		return nil, "", errors.New("file must start with opening line \"---\"")
	}
	rel := strings.Index(text[3:], "\n---\n")
	if rel < 0 {
		return nil, "", errors.New("missing closing front-matter line \"---\"")
	}
	closeIdx := 3 + rel

	var fmLines []string
	if closeIdx > 3 {
		fmLines = strings.Split(text[4:closeIdx], "\n")
	}

	rest := text[closeIdx+len("\n---\n"):]
	if len(rest) == 0 {
		return nil, "", errors.New("body must not be empty")
	}
	if rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\n' {
		return nil, "", errors.New("body must not start with space, tab, or blank line")
	}
	if !strings.HasSuffix(rest, "\n") {
		return nil, "", errors.New("file must end with a single LF newline")
	}
	if strings.HasSuffix(rest, "\n\n") {
		return nil, "", errors.New("file must not end with trailing blank lines")
	}
	return fmLines, rest[:len(rest)-1], nil
}

func isControlChar(r rune) bool {
	return (r >= 0x0000 && r <= 0x001F) || (r >= 0x007F && r <= 0x009F)
}

func isSpaceSeparator(r rune) bool {
	return unicode.Is(unicode.Zs, r)
}

func isYAMLIndicator(r rune) bool {
	switch r {
	case '-', '?', ':', ',', '[', ']', '{', '}', '#', '&', '*', '!', '|', '>', '\'', '"', '%', '@', '`':
		return true
	default:
		return false
	}
}

func sliceContains(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}

func entryRelPath(dir, name string) string {
	if dir == "" {
		return name
	}
	return path.Join(dir, name)
}

func stringPtr(s string) *string {
	v := s
	return &v
}
