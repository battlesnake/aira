package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"aira/internal/codes"
	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/entry"
	"aira/internal/runner"
	"aira/internal/store"
	"aira/internal/worktree"
)

// AIRA-437. `--tsv`, `--filter`, `--rows` and `--no-header` on every verb that
// prints a list. One step around the whole CLI, not a renderer per verb: run the
// verb as usual into a buffer, where it writes its JSON reply, then find the
// list in the reply, filter it, and print TSV or the filtered reply.
//
// The flags are taken out of argv only when the verb is in `listings`, and only
// before the first `--`; any other command gets its argv back untouched.

var listingFlags = []string{"--tsv", "--filter", "--rows", "--no-header"}

func isListingFlag(name string) bool { return slices.Contains(listingFlags, name) }

// listing says what a verb's reply looks like, through its Go type. The type is
// what makes the answer independent of today's data: it knows a list that is
// omitted when empty and a field that no current row happens to carry.
type listing struct {
	reply any
	// oneOf: the reply carries one of its lists, chosen by the verb's own options.
	oneOf bool
	// total is the path of the true row count, by list, where a reply can be
	// shorter than that without carrying `truncated`.
	total map[string]string
	// page is the default --limit of a reply that does not say whether there are
	// more rows: when it is full, there may be.
	page int
}

type rowsReply[T any] struct {
	Rows []T `json:"rows"`
}

type anyRows = rowsReply[map[string]any]

// listings has one line per verb that prints a list, keyed as cliVerb names it,
// with the operation after a grouped verb.
var listings = map[string]listing{
	"check":             {reply: store.CheckReport{}, total: map[string]string{"findings": "finding_counts.findings", "warnings": "finding_counts.warnings", "unevaluated_findings": "finding_counts.unevaluated_findings"}},
	"confine-budget":    {reply: runner.ConfineBudgetResult{}},
	"confine-list":      {reply: runner.ConfineListResult{}, total: map[string]string{"queued": "slice_reserve.queued"}},
	"confine-stats":     {reply: runner.ConfineStatsResult{}, oneOf: true},
	"confine-status":    {reply: []runner.ConfineDetachStatus{}},
	"daemon verb-use":   {reply: store.VerbUseReport{}},
	"find ls":           {reply: anyRows{}},
	"grep":              {reply: anyRows{}},
	"help":              {reply: []map[string]string{}},
	"insights ls":       {reply: []map[string]any{}},
	"insights show":     {reply: []store.GaugeResult{}},
	"lease ls":          {reply: rowsReply[store.HeldLeaseRow]{}},
	"link ls":           {reply: []domain.Relation{}},
	"list":              {reply: anyRows{}},
	"msg-agents":        {reply: domain.ListAgentsResult{}, total: map[string]string{"agents": "total"}},
	"msg-ls":            {reply: daemon.MsgListResponse{}, page: domain.DefaultMsgListLimit},
	"msg-poll":          {reply: domain.PollResult{}},
	"quota ls":          {reply: rowsReply[domain.QuotaSnapshot]{}},
	"rant ls":           {reply: rowsReply[domain.RantSummary]{}},
	"ready":             {reply: anyRows{}},
	"req ls":            {reply: anyRows{}},
	"spend ls":          {reply: rowsReply[domain.ComputeEvent]{}},
	"test-report flaky": {reply: rowsReply[domain.FlakyTest]{}},
	"test-report ls":    {reply: rowsReply[domain.TestReport]{}},
	"worktree-audit":    {reply: worktree.Report{}},
}

// listingName is the listings key of argv, or a name that is not in the table.
func listingName(argv []string) string {
	verb := cliVerb(argv)
	args, _, _ := removeScopeDir(argv)
	args, _ = removeJSON(args)
	operation := ""
	if len(args) > 1 && !strings.HasPrefix(args[1], "-") {
		operation = strings.ToLower(args[1])
	}
	switch {
	case operation == "list":
		operation = "ls"
	case operation == "" && verb == "insights":
		operation = "show"
	}
	if _, grouped := listings[verb+" "+operation]; grouped {
		return verb + " " + operation
	}
	return verb
}

type listField struct {
	name     string
	row      reflect.Type
	optional bool // omitted from the reply when empty
	pointer  bool // omitted from the reply when not established
}

// lists returns the lists of objects a reply type has. A reply that is itself
// the list has one, with no name.
func (l listing) lists() []listField {
	t := reflect.TypeOf(l.reply)
	if t.Kind() == reflect.Slice {
		return []listField{{row: t.Elem()}}
	}
	var lists []listField
	for _, field := range reflect.VisibleFields(t) {
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		list, pointer := field.Type, field.Type.Kind() == reflect.Pointer
		if pointer {
			list = list.Elem()
		}
		if list.Kind() == reflect.Slice && (list.Elem().Kind() == reflect.Struct || list.Elem().Kind() == reflect.Map) {
			lists = append(lists, listField{name: name, row: list.Elem(), optional: strings.Contains(options, "omitempty"), pointer: pointer})
		}
	}
	return lists
}

type rowFilter struct {
	path, operator, value string
	pattern               *regexp.Regexp
}

type listingOptions struct {
	listing  listing
	tsv      bool
	noHeader bool
	columns  []string
	filters  []rowFilter
	rows     string
}

func listingError(format string, args ...any) error {
	return fmt.Errorf("E_SELECTOR_INVALID: "+format, args...)
}

// listingRequest takes the four flags out of argv. claimed is false, and argv
// unchanged, when none is there or the verb prints no list.
func listingRequest(argv []string) (rest []string, options listingOptions, claimed bool, err error) {
	seen := map[string]bool{}
	fail := func(problem error) {
		if err == nil {
			err = problem
		}
	}
	for i := 0; i < len(argv); i++ {
		if argv[i] == "--" {
			rest = append(rest, argv[i:]...)
			break
		}
		name, value, inline := strings.Cut(argv[i], "=")
		if !isListingFlag(name) {
			rest = append(rest, argv[i])
			continue
		}
		if seen[name] && name != "--filter" {
			fail(listingError("option %s may occur once", name))
		}
		seen[name] = true
		if !inline && name != "--no-header" && i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") {
			i++
			value = argv[i]
		}
		switch name {
		case "--tsv":
			options.tsv = true
			if value != "" {
				options.columns = strings.Split(value, ",")
			}
			if slices.Contains(options.columns, "") {
				fail(listingError("--tsv %q has an empty column name", value))
			}
		case "--no-header":
			options.noHeader = true
			if inline {
				fail(listingError("option --no-header takes no value"))
			}
		case "--rows":
			options.rows = value
			if value == "" {
				fail(listingError("option --rows requires a value"))
			}
		case "--filter":
			if value == "" {
				fail(listingError("option --filter requires a value"))
				continue
			}
			filter, filterErr := parseRowFilter(value)
			if filterErr != nil {
				fail(filterErr)
			}
			options.filters = append(options.filters, filter)
		}
	}
	if len(seen) == 0 {
		return argv, listingOptions{}, false, nil
	}
	if options.listing, claimed = listings[listingName(rest)]; !claimed {
		return argv, listingOptions{}, false, nil
	}
	if options.listing.page > 0 {
		for i, arg := range rest {
			name, value, inline := strings.Cut(arg, "=")
			if !inline && i+1 < len(rest) {
				value = rest[i+1]
			}
			if limit, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && strings.EqualFold(name, "--limit") {
				options.listing.page = limit
			}
		}
	}
	scoped, _, _ := removeScopeDir(rest)
	_, jsonOutput := removeJSON(scoped)
	switch {
	case options.tsv && jsonOutput:
		fail(listingError("--tsv and --json are two output formats; give one"))
	case !options.tsv && options.noHeader:
		fail(listingError("--no-header needs --tsv"))
	case !options.tsv && len(options.filters) == 0:
		fail(listingError("--rows needs --tsv or --filter"))
	case slices.ContainsFunc(rest, func(arg string) bool { return strings.HasPrefix(arg, "--auto-commit") }):
		// The cursor would move past messages that a filter, a missing column or
		// the other list kept off the screen.
		fail(listingError("--auto-commit cannot be combined with %s: a message that is not printed would be lost; read first, then `aira msg commit <seq>`", strings.Join(listingFlags, ", ")))
	}
	return rest, options, true, err
}

var rowFilterSyntax = regexp.MustCompile(`(?s)^([^=!~]+)(!=|=|~)(.*)$`)

func parseRowFilter(text string) (rowFilter, error) {
	parts := rowFilterSyntax.FindStringSubmatch(text)
	if parts == nil {
		return rowFilter{}, listingError("--filter %q is not name=value, name!=value or name~regexp", text)
	}
	filter := rowFilter{path: parts[1], operator: parts[2], value: parts[3]}
	if filter.operator == "~" {
		pattern, err := regexp.Compile(filter.value)
		if err != nil {
			return rowFilter{}, listingError("--filter %s: %v", text, err)
		}
		filter.pattern = pattern
	}
	return filter, nil
}

func (f rowFilter) matches(texts []string) bool {
	switch f.operator {
	case "~":
		return slices.ContainsFunc(texts, f.pattern.MatchString)
	case "!=":
		return !slices.Contains(texts, f.value)
	default:
		return slices.Contains(texts, f.value)
	}
}

// runListing runs argv when it carries a listing flag for a listing verb; ran
// is false when the command is not its business. Every error below starts with
// its code.
func runListing(argv []string, stdout, stderr io.Writer, stdin io.Reader, injected Dispatcher) (exit int, ran bool) {
	rest, options, claimed, err := listingRequest(argv)
	if !claimed {
		return 0, false
	}
	refuse := func(err error) int {
		code, _, _ := strings.Cut(err.Error(), ":")
		exit := codes.ExitForCode(code)
		if code == "UNEVALUATED" {
			exit = 3
		}
		return render(core.Response{Code: code, Error: err.Error(), Exit: exit}, !options.tsv && !stdoutIsTerminal(stdout), stdout, stderr)
	}
	if err != nil {
		return refuse(err), true
	}
	var reply, diagnostics bytes.Buffer
	// Not a terminal, so the verb writes its JSON reply.
	exit = runWithInputDispatcher(rest, &reply, io.MultiWriter(stderr, &diagnostics), stdin, injected)
	raw := bytes.TrimSpace(reply.Bytes())
	if len(raw) == 0 { // refused on stderr, or `msg poll --quiet-empty`
		return exit, true
	}
	if !json.Valid(raw) {
		return refuse(errors.New("E_INTERNAL: the reply is not one JSON value")), true
	}
	var envelope struct {
		Notice   string          `json:"notice"`
		OK       bool            `json:"ok"`
		Data     json.RawMessage `json:"data"`
		Error    string          `json:"error"`
		Warnings []string        `json:"warnings"`
	}
	_, members, _ := objectMembers(raw)
	bare := members["ok"] == nil // `confine --status` prints its data with no envelope
	if bare {
		envelope.OK, envelope.Data = true, raw
	} else if err := json.Unmarshal(raw, &envelope); err != nil {
		return refuse(fmt.Errorf("E_INTERNAL: the reply: %v", err)), true
	}
	if !envelope.OK {
		if !options.tsv {
			_, _ = stdout.Write(reply.Bytes())
		} else if !strings.Contains(diagnostics.String(), envelope.Error) {
			_, _ = fmt.Fprintln(stderr, envelope.Error)
		}
		return exit, true
	}
	result, err := options.apply(envelope.Data)
	if err != nil {
		return refuse(err), true
	}
	if result.truncated != "" {
		envelope.Warnings = append(envelope.Warnings, result.truncated)
	}
	// A filter that saw only some of the rows has not established its result.
	partial := result.truncated != "" && len(options.filters) > 0 && exit == 0
	if partial {
		exit = 3
	}
	output := result.output
	if options.tsv {
		if envelope.Notice != "" {
			_, _ = fmt.Fprintln(stderr, envelope.Notice)
		}
		if note := unevaluatedReply(envelope.Data); note != "" {
			envelope.Warnings = append(envelope.Warnings, note)
		}
		for _, warning := range envelope.Warnings {
			_, _ = fmt.Fprintf(stderr, "warning: %s\n", warning)
		}
	} else {
		if !bare {
			// Only the named members change, so one added to core.Response later
			// is kept without a change here.
			output = replaceMember(raw, "data", output)
			if result.truncated != "" {
				output = replaceMember(output, "warnings", envelope.Warnings)
			}
			if partial {
				output = replaceMember(replaceMember(output, "code", "UNEVALUATED"), "exit", exit)
			}
			output = replaceMember(output, "filter", result.counts)
		}
		output = append(output, '\n')
	}
	if _, err := stdout.Write(output); err != nil {
		return codes.ExitForCode("E_INTERNAL"), true
	}
	return exit, true
}

type filterCounts struct {
	Rows   string `json:"rows"`
	Before int    `json:"before"`
	After  int    `json:"after"`
}

// listingResult is the filtered list: as TSV lines, or as the reply's data with
// the list replaced.
type listingResult struct {
	output    json.RawMessage
	counts    filterCounts
	truncated string // the warning when the reply does not hold every row
}

// apply finds the list in a reply's data, filters it and formats it.
func (options listingOptions) apply(data json.RawMessage) (listingResult, error) {
	var result listingResult
	list, rawRows, err := options.selectRows(data)
	if err != nil {
		return result, err
	}
	rows := make([]listRow, len(rawRows))
	for i, raw := range rawRows {
		if rows[i], err = decodeRow(raw); err != nil {
			return result, err
		}
	}
	known := knownFields(list.row, rows)
	kept := rows[:0:0]
	for _, filter := range options.filters {
		if err := checkField(filter.path, list.row, rows, known); err != nil {
			return result, err
		}
	}
	for _, row := range rows {
		keep := true
		for _, filter := range options.filters {
			texts, err := row.texts(filter.path)
			if err != nil {
				return result, err
			}
			keep = keep && filter.matches(texts)
		}
		if keep {
			kept = append(kept, row)
		}
	}
	result.counts = filterCounts{Rows: list.name, Before: len(rows), After: len(kept)}
	result.truncated = options.truncation(list.name, data, len(rows))
	if options.tsv {
		var out bytes.Buffer
		err = options.writeTSV(&out, list, rows, kept, known)
		result.output = out.Bytes()
		return result, err
	}
	keptRaw := make([]json.RawMessage, len(kept))
	for i, row := range kept {
		keptRaw[i] = row.raw
	}
	if list.name != "" {
		result.output = replaceMember(data, list.name, keptRaw)
		return result, nil
	}
	result.output, err = core.MarshalNoEscape(keptRaw)
	return result, err
}

// selectRows finds the list the command is about.
func (options listingOptions) selectRows(data json.RawMessage) (listField, []json.RawMessage, error) {
	lists := options.listing.lists()
	names, members, _ := objectMembers(data)
	unnamed := lists[0].name == ""
	if unnamed && !bytes.HasPrefix(data, []byte("[")) && string(data) != "null" || !unnamed && members == nil {
		return listField{}, nil, listingError("the reply has no list of rows")
	}
	if unnamed {
		if options.rows != "" {
			return listField{}, nil, listingError("--rows %q: the reply is one list, without a name; leave --rows out", options.rows)
		}
		var rows []json.RawMessage
		_ = json.Unmarshal(data, &rows) // valid JSON: a list or null
		return lists[0], rows, nil
	}
	// A list the type does not know: `check --store` answers with its own shape.
	for _, name := range names {
		var rows []json.RawMessage
		isKnown := slices.ContainsFunc(lists, func(list listField) bool { return list.name == name })
		if !isKnown && json.Unmarshal(members[name], &rows) == nil && len(rows) > 0 && rows[0][0] == '{' {
			lists = append(lists, listField{name: name, row: reflect.TypeFor[map[string]any]()})
		}
	}
	var candidates []listField
	for _, list := range lists {
		if _, present := members[list.name]; present || list.optional && !options.listing.oneOf {
			candidates = append(candidates, list)
		}
	}
	if len(candidates) == 0 && options.listing.oneOf {
		candidates = lists[:1]
	}
	candidateNames := make([]string, len(candidates))
	for i, list := range candidates {
		candidateNames[i] = list.name
	}
	choices := strings.Join(candidateNames, ", ")
	chosen := 0
	switch {
	case len(candidates) == 0:
		return listField{}, nil, listingError("the reply has no list of rows")
	case options.rows != "":
		if chosen = slices.Index(candidateNames, options.rows); chosen < 0 {
			return listField{}, nil, listingError("--rows %q is not a list in the reply; the lists are %s", options.rows, choices)
		}
	case len(candidates) > 1:
		return listField{}, nil, fmt.Errorf("E_SELECTOR_AMBIGUOUS: the reply has several lists; choose one with --rows: %s", choices)
	}
	list := candidates[chosen]
	raw, present := members[list.name]
	if !present && list.pointer {
		return listField{}, nil, fmt.Errorf("UNEVALUATED: %s is not in the reply, so it was not established", list.name)
	}
	var rows []json.RawMessage
	if present {
		if err := json.Unmarshal(raw, &rows); err != nil {
			return listField{}, nil, fmt.Errorf("E_INTERNAL: %s is not a list: %v", list.name, err)
		}
	}
	return list, rows, nil
}

// truncation is the warning for a reply that does not, or may not, hold every
// row; empty when it does.
func (options listingOptions) truncation(list string, data json.RawMessage, rows int) string {
	var reply map[string]any
	if decodeNumbers(data, &reply) != nil {
		return ""
	}
	if page := options.listing.page; page > 0 && rows >= page {
		return fmt.Sprintf("%s: the reply holds %d row(s), as many as its --limit, and does not say whether there are more; the output and the filters cover only those (narrow the command itself, or raise its --limit)", entry.CodeTruncated, rows)
	}
	total := ""
	if path := options.listing.total[list]; path != "" {
		if value, _, ok := lookup(reply, path); ok {
			total = fmt.Sprint(value)
		}
	} else if value, ok := reply["total"]; ok {
		total = fmt.Sprint(value)
	}
	if reply["truncated"] != true && reply["has_more"] != true && (options.listing.total[list] == "" || total == "" || total == fmt.Sprint(rows)) {
		return ""
	}
	of := ""
	if total != "" {
		of = " of " + total
	}
	return fmt.Sprintf("%s: the reply holds %d row(s)%s; the output and the filters cover only those (narrow the command itself, or raise its --limit if it has one)", entry.CodeTruncated, rows, of)
}

// unevaluatedReply is the note for a reply that says it could not be evaluated.
func unevaluatedReply(data json.RawMessage) string {
	var reply struct {
		Verdict     any    `json:"verdict"`
		Unevaluated any    `json:"unevaluated"`
		Reason      string `json:"reason"`
	}
	if json.Unmarshal(data, &reply) != nil || reply.Verdict != "unevaluated" && reply.Unevaluated != true {
		return ""
	}
	if reply.Reason == "" {
		reply.Reason = "the reply gives no reason"
	}
	return "unevaluated: " + reply.Reason
}

// listRow is one row: its bytes, its field names in order, and its values.
type listRow struct {
	raw    json.RawMessage
	names  []string
	fields map[string]any
}

func decodeRow(raw json.RawMessage) (listRow, error) {
	row := listRow{raw: raw}
	var err error
	if row.names, _, err = objectMembers(raw); err == nil {
		err = decodeNumbers(raw, &row.fields)
	}
	if err != nil {
		return listRow{}, fmt.Errorf("E_INTERNAL: a row of the reply: %v", err)
	}
	return row, nil
}

const unevaluatedText = "unevaluated"

// texts returns the field at path as text: one string for a scalar, one per
// element for a list, one empty string for a value the row does not have.
func (row listRow) texts(path string) ([]string, error) {
	value, unevaluated, _ := lookup(row.fields, path)
	if unevaluated {
		return []string{unevaluatedText}, nil
	}
	texts, err := flatten(value, path)
	if len(texts) == 0 {
		texts = []string{""}
	}
	return texts, err
}

// unevaluatedAlias is the member that a short name in `unevaluated_fields` marks,
// besides a member of exactly that name. Every name is listed: a prefix rule also
// marks fields that the reply did establish (`cpu` and cpu_overbooked).
// TestListingUnevaluatedMarkers keeps it complete.
var unevaluatedAlias = map[string]string{
	"age":                      "age_seconds",
	"cpu":                      "cpu_usage_usec",
	"peak":                     "peak_rss",
	"repo":                     "repo_name",
	"rss":                      "rss_bytes",
	runner.ConfineReserveFacet: "reserve_bytes",
	runner.ConfineVRAMFacet:    "vram_bytes",
}

// marksUnevaluated reports whether an object says that its member name was not
// evaluated. `unevaluated_fields` names the member itself or its unevaluatedAlias
// (only runner.ConfineRecord has that marker).
// `unevaluated: true`, or a value/status pair with the status unevaluated, is
// about the whole object: only its text (names, the reason) and the marker still
// hold. A number, a boolean, an absent value or anything nested does not: it can
// be a placeholder, and nothing in the reply tells the two apart.
func marksUnevaluated(object map[string]any, name string, member any) bool {
	if marked, _ := object["unevaluated_fields"].([]any); slices.ContainsFunc(marked, func(marker any) bool {
		short, _ := marker.(string)
		return name == short || name == unevaluatedAlias[short]
	}) {
		return true
	}
	whole := object["unevaluated"] == true || object["status"] == unevaluatedText && statusPair(object)
	text, _ := member.(string)
	return whole && name != "unevaluated" && text == ""
}

func flatten(value any, path string) ([]string, error) {
	switch value := value.(type) {
	case nil:
		return nil, nil
	case []any:
		var texts []string
		for _, element := range value {
			text, err := flatten(element, path)
			if err != nil {
				return nil, err
			}
			texts = append(texts, text...)
		}
		return texts, nil
	case map[string]any:
		if statusPair(value) {
			if value["status"] != "value" {
				return []string{fmt.Sprint(value["status"])}, nil
			}
			return flatten(value["value"], path)
		}
		inner := sortedKeys(value)
		if len(inner) == 0 {
			return nil, nil
		}
		for i, name := range inner {
			inner[i] = path + "." + name
		}
		return nil, listingError("%q is not one value; name a field inside it: %s", path, strings.Join(inner, ", "))
	default:
		return []string{fmt.Sprint(value)}, nil
	}
}

// statusPair recognises {"value":X,"status":"value"} and
// {"status":"unevaluated","reason":...}.
func statusPair(value map[string]any) bool {
	if _, ok := value["status"].(string); !ok {
		return false
	}
	for name := range value {
		if name != "value" && name != "status" && name != "reason" {
			return false
		}
	}
	return true
}

// lookup follows a dotted path. ok reports whether the reply has the field;
// unevaluated, whether any object on the way marks it so. Over a list it
// collects the value of every element that has one.
func lookup(value any, path string) (found any, unevaluated, ok bool) {
	switch value := value.(type) {
	case map[string]any:
		name, rest, dotted := path, "", false
		if found, ok = value[path]; !ok {
			name, rest, dotted = strings.Cut(path, ".")
			found, ok = value[name]
		}
		marked := marksUnevaluated(value, name, found)
		if dotted {
			found, unevaluated, ok = lookup(found, rest)
		}
		return found, marked || unevaluated, ok
	case []any:
		var all []any
		for _, element := range value {
			inner, marked, here := lookup(element, path)
			if marked {
				inner = unevaluatedText
			}
			if marked || here {
				all = append(all, inner)
			}
			ok = ok || here
		}
		return all, false, ok
	}
	return nil, false, false
}

// typeHasField reports whether a row type has a field at a dotted path.
func typeHasField(t reflect.Type, path string) bool {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return false
	}
	head, tail, dotted := strings.Cut(path, ".")
	for _, field := range reflect.VisibleFields(t) {
		if name, _, _ := strings.Cut(field.Tag.Get("json"), ","); name == head {
			return !dotted || typeHasField(field.Type, tail)
		}
	}
	return false
}

// knownFields returns the names of the rows' top-level fields, in first-seen
// order, then those of the row type. A type that lacks a field the rows have is
// not the type of these rows (`spend ls --by session`) and adds nothing.
func knownFields(t reflect.Type, rows []listRow) []string {
	var seen []string
	fits := t.Kind() == reflect.Struct
	for _, row := range rows {
		for _, name := range row.names {
			if !slices.Contains(seen, name) {
				seen = append(seen, name)
				fits = fits && typeHasField(t, name)
			}
		}
	}
	if fits {
		for _, field := range reflect.VisibleFields(t) {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name != "" && name != "-" && !slices.Contains(seen, name) {
				seen = append(seen, name)
			}
		}
	}
	return seen
}

// checkField refuses a field nothing has: a typo must not look like no results.
func checkField(path string, t reflect.Type, rows []listRow, known []string) error {
	if len(known) == 0 { // no rows, and rows of this verb have no fixed fields
		return nil
	}
	for _, row := range rows {
		if _, _, ok := lookup(row.fields, path); ok {
			return nil
		}
	}
	head, _, _ := strings.Cut(path, ".")
	if slices.Contains(known, head) && typeHasField(t, path) {
		return nil
	}
	// Inside a field that exists, the names wanted are the ones in there.
	for outer := path; strings.Contains(outer, "."); {
		outer = outer[:strings.LastIndex(outer, ".")]
		var inside []string
		for _, row := range rows {
			value, _, _ := lookup(row.fields, outer)
			for _, name := range memberNames(value) {
				if name = outer + "." + name; !slices.Contains(inside, name) {
					inside = append(inside, name)
				}
			}
		}
		if len(inside) > 0 {
			slices.Sort(inside)
			known = inside
			break
		}
	}
	return listingError("no row has a field %q; the fields are %s", path, strings.Join(known, ", "))
}

// memberNames returns the member names of an object, or of the objects in a list.
func memberNames(value any) []string {
	switch value := value.(type) {
	case map[string]any:
		return sortedKeys(value)
	case []any:
		var names []string
		for _, element := range value {
			names = append(names, memberNames(element)...)
		}
		return names
	}
	return nil
}

var tsvEscapes = strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`)

func (options listingOptions) writeTSV(out io.Writer, list listField, rows, kept []listRow, known []string) error {
	columns := options.columns
	if len(columns) == 0 {
		columns = scalarFields(rows, known)
	}
	for _, column := range options.columns {
		if err := checkField(column, list.row, rows, known); err != nil {
			return fmt.Errorf("%w (--tsv takes the next word as its columns: put other arguments before it, or write --tsv=)", err)
		}
	}
	write := func(cells []string) error {
		for i, cell := range cells {
			cells[i] = tsvEscapes.Replace(cell)
		}
		_, err := fmt.Fprintln(out, strings.Join(cells, "\t"))
		return err
	}
	if len(columns) == 0 {
		return nil
	}
	if !options.noHeader {
		if err := write(slices.Clone(columns)); err != nil {
			return err
		}
	}
	for _, row := range kept {
		cells := make([]string, len(columns))
		for i, column := range columns {
			texts, err := row.texts(column)
			if err != nil {
				return err
			}
			cells[i] = strings.Join(texts, ",")
		}
		if err := write(cells); err != nil {
			return err
		}
	}
	return nil
}

// scalarFields are the default columns: the fields that some row has and that
// are one value (never a list or a nested object) in every row.
func scalarFields(rows []listRow, known []string) []string {
	var columns []string
	for _, name := range known {
		present := false
		scalar := true
		for _, row := range rows {
			value, ok := row.fields[name]
			present = present || ok
			switch value := value.(type) {
			case []any:
				scalar = false
			case map[string]any:
				scalar = scalar && statusPair(value)
			}
		}
		if present && scalar {
			columns = append(columns, name)
		}
	}
	return columns
}

func decodeNumbers(data []byte, into any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	return decoder.Decode(into)
}

// objectMembers reads one JSON object, keeping its members' order and bytes.
func objectMembers(data []byte) ([]string, map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, nil, errors.New("not a JSON object")
	}
	var names []string
	members := map[string]json.RawMessage{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, nil, err
		}
		name, _ := token.(string)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, nil, err
		}
		names, members[name] = append(names, name), value
	}
	return names, members, nil
}

// replaceMember returns the object with one member replaced, or added when the
// reply had omitted it; the other members keep their place and their bytes.
func replaceMember(data []byte, name string, value any) json.RawMessage {
	names, members, _ := objectMembers(data)
	if _, present := members[name]; !present {
		names = append(names, name)
	}
	members[name], _ = core.MarshalNoEscape(value)
	var out bytes.Buffer
	for i, member := range names {
		separator := byte(',')
		if i == 0 {
			separator = '{'
		}
		out.WriteByte(separator)
		key, _ := core.MarshalNoEscape(member)
		out.Write(key)
		out.WriteByte(':')
		out.Write(members[member])
	}
	out.WriteByte('}')
	return out.Bytes()
}
