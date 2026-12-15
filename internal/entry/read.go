package entry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"aira/internal/codes"
	"aira/internal/domain"
)

// covers: AIRA-394, AIRA-396, AIRA-398

// ShowData is the `data` payload of `aira show` (entry-v1 contract).
type ShowData struct {
	Rows    []map[string]any `json:"rows"`
	Missing []string         `json:"missing"`
}

// ListData is the `data` payload of `aira list` (entry-v1 contract).
type ListData struct {
	Rows      []map[string]any `json:"rows"`
	Total     int              `json:"total"`
	Truncated bool             `json:"truncated"`
}

// CheckData is the `data` payload of `aira check --store` (entry-v1 contract).
type CheckData struct {
	Verdict  string                `json:"verdict"`
	Entries  int                   `json:"entries"`
	Problems []domain.EntryProblem `json:"problems"`
}

var allowedRowFields = map[string]bool{
	"id":       true,
	"class":    true,
	"path":     true,
	"fields":   true,
	"title":    true,
	"body":     true,
	"problems": true,
}

var defaultShowFields = map[string]bool{
	"id":       true,
	"class":    true,
	"path":     true,
	"fields":   true,
	"title":    true,
	"body":     true,
	"problems": true,
}

var defaultListFields = map[string]bool{
	"id":       true,
	"class":    true,
	"path":     true,
	"fields":   true,
	"title":    true,
	"problems": true,
}

func storeAbsDir(project Project) string {
	return filepath.Join(project.Root, filepath.FromSlash(project.Store.Dir))
}

// ensureStoreDir checks that store.dir exists as a directory in project.Root.
func ensureStoreDir(project Project) (string, *Result) {
	dir := storeAbsDir(project)
	info, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			res := errorResult(CodeStoreMissing, fmt.Sprintf("%s: entry store directory %q does not exist", CodeStoreMissing, project.Store.Dir))
			return "", &res
		}
		res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: cannot stat entry store %q: %v", project.Store.Dir, err))
		return "", &res
	}
	if !info.IsDir() {
		res := errorResult(CodeStoreMissing, fmt.Sprintf("%s: entry store path %q is not a directory", CodeStoreMissing, project.Store.Dir))
		return "", &res
	}
	return dir, nil
}

// readStoreFiles lists store.dir and reads the bytes of every regular file with
// a canonical entry name, leaving dot-prefixed entries out per section 2.3.
func readStoreFiles(ctx context.Context, project Project) ([]domain.EntryStoreFile, *Result) {
	dir, failRes := ensureStoreDir(project)
	if failRes != nil {
		return nil, failRes
	}
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			res := errorResult(CodeStoreMissing, fmt.Sprintf("%s: entry store directory %q does not exist", CodeStoreMissing, project.Store.Dir))
			return nil, &res
		}
		res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: cannot read entry store %q: %v", project.Store.Dir, err))
		return nil, &res
	}

	files := make([]domain.EntryStoreFile, 0, len(dirEntries))
	var toRead []int
	for _, de := range dirEntries {
		name := de.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		isReg := de.Type().IsRegular()
		idx := len(files)
		files = append(files, domain.EntryStoreFile{
			Name:      name,
			IsRegular: isReg,
		})
		if isReg && domain.IsValidEntryFileName(name) {
			toRead = append(toRead, idx)
		}
	}

	if len(toRead) == 0 {
		return files, nil
	}

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	if workers > 8 {
		workers = 8
	}
	if workers > len(toRead) {
		workers = len(toRead)
	}

	if workers == 1 || len(toRead) < 16 {
		for _, idx := range toRead {
			if ctx.Err() != nil {
				res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: %v", ctx.Err()))
				return nil, &res
			}
			data, readErr := os.ReadFile(filepath.Join(dir, files[idx].Name))
			if readErr != nil {
				res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: reading %s: %v", path.Join(project.Store.Dir, files[idx].Name), readErr))
				return nil, &res
			}
			files[idx].Data = data
		}
		return files, nil
	}

	jobs := make(chan int, len(toRead))
	for _, idx := range toRead {
		jobs <- idx
	}
	close(jobs)

	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if ctx.Err() != nil {
					errOnce.Do(func() { firstErr = ctx.Err() })
					return
				}
				data, readErr := os.ReadFile(filepath.Join(dir, files[idx].Name))
				if readErr != nil {
					errOnce.Do(func() {
						firstErr = fmt.Errorf("reading %s: %v", path.Join(project.Store.Dir, files[idx].Name), readErr)
					})
					return
				}
				files[idx].Data = data
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		res := errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: %v", firstErr))
		return nil, &res
	}
	return files, nil
}

// readSingleEntry loads and validates a single entry by canonical ID,
// including its stage-4 superseded_by target check, without scanning the whole
// store directory.
func readSingleEntry(project Project, storeDir, id string) (domain.Entry, bool, error) {
	fileName := id + ".md"
	fullPath := filepath.Join(storeDir, fileName)
	info, err := os.Lstat(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return domain.Entry{}, false, nil
		}
		return domain.Entry{}, false, err
	}
	if !info.Mode().IsRegular() {
		return domain.Entry{}, false, nil
	}
	data, err := os.ReadFile(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return domain.Entry{}, false, nil
		}
		return domain.Entry{}, false, err
	}

	e := domain.ParseEntry(project.Store, fileName, data)
	// Stage 4 (section 2.10): only evaluated when stages 1-3 passed.
	if len(e.Problems) == 0 {
		if targetID, hasTarget := e.FieldValue("superseded_by"); hasTarget {
			if prob, failed := checkStage4Target(project, storeDir, e, targetID); failed {
				e.Problems = append(e.Problems, prob)
			}
		}
	}
	return e, true, nil
}

func checkStage4Target(project Project, storeDir string, e domain.Entry, targetID string) (domain.EntryProblem, bool) {
	relPath := path.Join(project.Store.Dir, e.FileName)
	idCopy := e.ID
	var reason string
	if targetID == e.ID {
		reason = fmt.Sprintf("superseded_by %q must not reference the entry itself", targetID)
	} else {
		targetFile := targetID + ".md"
		targetPath := filepath.Join(storeDir, targetFile)
		info, err := os.Lstat(targetPath)
		if err != nil || !info.Mode().IsRegular() {
			reason = fmt.Sprintf("superseded_by target %q does not exist or failed stage 1-2 validation", targetID)
		} else {
			targetData, readErr := os.ReadFile(targetPath)
			if readErr != nil {
				reason = fmt.Sprintf("superseded_by target %q does not exist or failed stage 1-2 validation", targetID)
			} else {
				target := domain.ParseEntry(project.Store, targetFile, targetData)
				if !target.Stage12OK {
					reason = fmt.Sprintf("superseded_by target %q does not exist or failed stage 1-2 validation", targetID)
				} else {
					targetCls, _ := project.Store.ClassForPrefix(target.Prefix)
					if targetStatus, ok := target.FieldValue("status"); ok && targetCls.IsDeadStatus(targetStatus) {
						reason = fmt.Sprintf("superseded_by target %q has dead status %q", targetID, targetStatus)
					}
				}
			}
		}
	}
	if reason == "" {
		return domain.EntryProblem{}, false
	}
	return domain.EntryProblem{
		Path:    relPath,
		ID:      &idCopy,
		Code:    domain.CodeEntrySuperseded,
		Message: reason,
	}, true
}

func parseFieldsFlag(verb, raw string) (map[string]bool, *Result) {
	if raw == "" {
		res := selectorError(verb, "--fields requires a comma-separated list of field names")
		return nil, &res
	}
	selected := map[string]bool{"id": true}
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" || !allowedRowFields[name] {
			res := selectorError(verb, fmt.Sprintf("unknown --fields key %q (allowed: id, class, path, fields, title, body, problems)", part))
			return nil, &res
		}
		selected[name] = true
	}
	return selected, nil
}

func buildEntryRow(cfg domain.EntryStoreConfig, e domain.Entry, selected map[string]bool) map[string]any {
	row := make(map[string]any, len(selected))
	row["id"] = e.ID
	if selected["class"] {
		row["class"] = e.Class
	}
	if selected["path"] {
		row["path"] = path.Join(cfg.Dir, e.FileName)
	}
	if selected["fields"] {
		if e.Stage12OK {
			row["fields"] = e.FieldMap()
		} else {
			row["fields"] = nil
		}
	}
	if selected["title"] {
		if e.Stage12OK {
			row["title"] = e.Title
		} else {
			row["title"] = nil
		}
	}
	if selected["body"] {
		if e.Stage12OK {
			row["body"] = e.Body
		} else {
			row["body"] = nil
		}
	}
	if selected["problems"] {
		probs := e.Problems
		if probs == nil {
			probs = []domain.EntryProblem{}
		}
		row["problems"] = probs
	}
	return row
}

// runShow executes `aira show <ID>... [--fields k,...]`.
func runShow(_ context.Context, project Project, args []string) Result {
	var rawIDs []string
	var fieldsRaw string
	seenFields := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") {
			name, val, hasVal := splitOption(arg)
			if name != "--fields" {
				return selectorError("show", fmt.Sprintf("unknown option %q", sanitizeImpliedPrefix(name, project.IDPrefix)))
			}
			if seenFields {
				return selectorError("show", "option --fields may occur once")
			}
			seenFields = true
			if !hasVal {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
					return selectorError("show", "option --fields requires a value")
				}
				i++
				val = args[i]
			}
			fieldsRaw = val
			continue
		}
		rawIDs = append(rawIDs, arg)
	}

	if len(rawIDs) == 0 {
		return selectorError("show", "show requires at least one entry ID")
	}

	selected := defaultShowFields
	if seenFields {
		var failRes *Result
		selected, failRes = parseFieldsFlag("show", fieldsRaw)
		if failRes != nil {
			return *failRes
		}
	}

	ids := make([]string, 0, len(rawIDs))
	for _, raw := range rawIDs {
		id, ok := canonicalizeInputID(raw, project.IDPrefix)
		if !ok {
			return invalidIDError("show", raw, project.IDPrefix)
		}
		ids = append(ids, id)
	}

	storeDir, failRes := ensureStoreDir(project)
	if failRes != nil {
		return *failRes
	}

	rows := make([]map[string]any, 0, len(ids))
	missing := make([]string, 0)
	for _, id := range ids {
		e, found, err := readSingleEntry(project, storeDir, id)
		if err != nil {
			return errorResult("E_INTERNAL", fmt.Sprintf("E_INTERNAL: reading %s: %v", path.Join(project.Store.Dir, id+".md"), err))
		}
		if !found {
			missing = append(missing, id)
			continue
		}
		rows = append(rows, buildEntryRow(project.Store, e, selected))
	}

	data := ShowData{
		Rows:    rows,
		Missing: missing,
	}
	if len(missing) > 0 {
		return Result{
			OK:    false,
			Code:  "E_NOT_FOUND",
			Data:  data,
			Error: fmt.Sprintf("E_NOT_FOUND: entry not found: %s", strings.Join(missing, ", ")),
			Exit:  codes.ExitForCode("E_NOT_FOUND"),
		}
	}
	return Result{
		OK:   true,
		Code: "OK",
		Data: data,
		Exit: 0,
	}
}

type listFilter struct {
	key string
	val string
}

// runList executes `aira list [query...] [--fields k,...] [--limit N | --all]`.
func runList(ctx context.Context, project Project, args []string) Result {
	var rawTerms []string
	var fieldsRaw string
	seenFields := false
	limit := DefaultListLimit
	seenLimit := false
	all := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") {
			name, val, hasVal := splitOption(arg)
			switch name {
			case "--fields":
				if seenFields {
					return selectorError("list", "option --fields may occur once")
				}
				seenFields = true
				if !hasVal {
					if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
						return selectorError("list", "option --fields requires a value")
					}
					i++
					val = args[i]
				}
				fieldsRaw = val
			case "--limit":
				if seenLimit {
					return selectorError("list", "option --limit may occur once")
				}
				seenLimit = true
				if !hasVal {
					if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
						return selectorError("list", "option --limit requires a positive integer")
					}
					i++
					val = args[i]
				}
				n, ok := parsePositiveInt(val)
				if !ok {
					return selectorError("list", fmt.Sprintf("option --limit requires a positive integer (got %q)", sanitizeImpliedPrefix(val, project.IDPrefix)))
				}
				limit = n
			case "--all":
				if hasVal {
					return selectorError("list", "option --all takes no value")
				}
				if all {
					return selectorError("list", "option --all may occur once")
				}
				all = true
			default:
				return selectorError("list", fmt.Sprintf("unknown option %q", sanitizeImpliedPrefix(name, project.IDPrefix)))
			}
			continue
		}
		rawTerms = append(rawTerms, strings.Fields(arg)...)
	}

	if seenLimit && all {
		return selectorError("list", "--limit and --all are mutually exclusive")
	}

	selected := defaultListFields
	if seenFields {
		var failRes *Result
		selected, failRes = parseFieldsFlag("list", fieldsRaw)
		if failRes != nil {
			return *failRes
		}
	}

	filters, failRes := parseListQuery(project, rawTerms)
	if failRes != nil {
		return *failRes
	}

	files, failRes := readStoreFiles(ctx, project)
	if failRes != nil {
		return *failRes
	}
	validated := domain.ValidateEntryStore(project.Store, files)

	matched := make([]domain.Entry, 0, len(validated.Entries))
	for _, e := range validated.Entries {
		if matchesListFilters(project, e, filters) {
			matched = append(matched, e)
		}
	}

	total := len(matched)
	truncated := false
	if !all && total > limit {
		matched = matched[:limit]
		truncated = true
	}

	rows := make([]map[string]any, 0, len(matched))
	for _, e := range matched {
		rows = append(rows, buildEntryRow(project.Store, e, selected))
	}

	var warnings []string
	if truncated {
		omitted := total - len(rows)
		warnings = []string{fmt.Sprintf("%s: %d rows omitted (showing %d of %d); pass --all or a larger --limit to return them", CodeTruncated, omitted, len(rows), total)}
	}

	return Result{
		OK:   true,
		Code: "OK",
		Data: ListData{
			Rows:      rows,
			Total:     total,
			Truncated: truncated,
		},
		Warnings: warnings,
		Exit:     0,
	}
}

func declaredQueryKeys(cfg domain.EntryStoreConfig) (map[string]bool, []string) {
	allowed := map[string]bool{
		"prefix": true,
		"class":  true,
		"status": true,
	}
	ordered := []string{"prefix", "class", "status"}
	var extra []string
	for _, cls := range cfg.Classes {
		for _, k := range cls.Keys {
			if !allowed[k.Name] {
				allowed[k.Name] = true
				extra = append(extra, k.Name)
			}
		}
	}
	sort.Strings(extra)
	ordered = append(ordered, extra...)
	return allowed, ordered
}

func parseListQuery(project Project, terms []string) ([]listFilter, *Result) {
	allowed, ordered := declaredQueryKeys(project.Store)
	seen := make(map[string]bool, len(terms))
	filters := make([]listFilter, 0, len(terms))

	for _, term := range terms {
		key, val, ok := strings.Cut(term, ":")
		if !ok || key == "" || val == "" {
			res := selectorError("list", fmt.Sprintf("plain text or malformed query term %q is refused (use key:value filters, or git grep for full-text search)", sanitizeImpliedPrefix(term, project.IDPrefix)))
			return nil, &res
		}
		if !allowed[key] {
			res := selectorError("list", fmt.Sprintf("unknown query key %q (valid keys: %s)", sanitizeImpliedPrefix(key, project.IDPrefix), strings.Join(ordered, ", ")))
			return nil, &res
		}
		if seen[key] {
			res := selectorError("list", fmt.Sprintf("duplicate query key %q", key))
			return nil, &res
		}
		seen[key] = true
		filters = append(filters, listFilter{key: key, val: val})
	}
	return filters, nil
}

func matchesListFilters(project Project, e domain.Entry, filters []listFilter) bool {
	for _, f := range filters {
		switch f.key {
		case "prefix":
			if e.Prefix != f.val {
				return false
			}
		case "class":
			if e.Class != f.val {
				return false
			}
		case "status":
			if !e.Stage12OK {
				return false
			}
			v, ok := e.FieldValue("status")
			if !ok || v != f.val {
				return false
			}
		default:
			if !e.Stage12OK {
				return false
			}
			cls, ok := project.Store.ClassForPrefix(e.Prefix)
			if !ok {
				return false
			}
			keyCfg, _, hasKey := cls.KeyByName(f.key)
			if !hasKey {
				return false
			}
			fv, present := e.FieldValue(f.key)
			if !present {
				return false
			}
			switch keyCfg.Type {
			case "list":
				tokens, valid := domain.ParseEntryList(fv)
				if !valid {
					return false
				}
				found := false
				for _, tok := range tokens {
					if tok == f.val {
						found = true
						break
					}
				}
				if !found {
					return false
				}
			case "id":
				want := f.val
				if canon, ok := canonicalizeInputID(f.val, project.IDPrefix); ok {
					want = canon
				}
				if fv != want {
					return false
				}
			default:
				if fv != f.val {
					return false
				}
			}
		}
	}
	return true
}

// runCheck executes `aira check --store`.
func runCheck(ctx context.Context, project Project, args []string) Result {
	seenStore := false
	for _, arg := range args {
		if arg == "--store" {
			if seenStore {
				return selectorError("check", "option --store may occur once")
			}
			seenStore = true
			continue
		}
		if strings.HasPrefix(arg, "-") {
			return selectorError("check", fmt.Sprintf("unknown option %q", sanitizeImpliedPrefix(arg, project.IDPrefix)))
		}
		return selectorError("check", fmt.Sprintf("unexpected argument %q", sanitizeImpliedPrefix(arg, project.IDPrefix)))
	}
	if !seenStore {
		return selectorError("check", "check requires --store")
	}

	files, failRes := readStoreFiles(ctx, project)
	if failRes != nil {
		return *failRes
	}
	validated := domain.ValidateEntryStore(project.Store, files)

	problems := validated.Problems
	if problems == nil {
		problems = []domain.EntryProblem{}
	}
	verdict := "pass"
	code := "PASS"
	exit := 0
	if len(problems) > 0 {
		verdict = "fail"
		code = "FAIL"
		exit = 1
	}

	return Result{
		OK:   true,
		Code: code,
		Data: CheckData{
			Verdict:  verdict,
			Entries:  len(validated.Entries),
			Problems: problems,
		},
		Exit: exit,
	}
}
