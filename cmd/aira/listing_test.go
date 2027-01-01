package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/domain"
	"aira/internal/runner"
	"aira/internal/store"
)

// verifies: AIRA-437

// replyDispatcher answers every request with one canned reply and counts calls.
type replyDispatcher struct {
	response core.Response
	calls    *int
}

func (d replyDispatcher) Dispatch(context.Context, daemon.WorktreeScope, core.Request) core.Response {
	if d.calls != nil {
		*d.calls++
	}
	return d.response
}

func dataReply(data string) core.Response {
	return core.Response{OK: true, Code: "OK", RawData: json.RawMessage(data)}
}

func runReply(response core.Response, argv ...string) (stdout, stderr string, exit int) {
	var out, errOut bytes.Buffer
	exit = RunWithDispatcher(argv, &out, &errOut, replyDispatcher{response: response})
	return out.String(), errOut.String(), exit
}

const agentsReply = `{"agents":[
	{"agent":"a1","projects":["aira","web"],"last_seen":"t1"},
	{"agent":"a2","projects":["web"],"last_seen":"t2"},
	{"agent":"a3","projects":[],"last_seen":"t3"}],"total":3}`

const jobsReply = `{"verdict":"pass",
	"scopes":[{"name":"run1","owner":"o1","rss_bytes":12345678901234567}],
	"queued":[
		{"name":"q1","owner":"o1","rss_bytes":null,"reserve_bytes":0,"blocked_by":["ram","cpu slots"],"unevaluated_fields":["rss"]},
		{"name":"q2","owner":"o2","rss_bytes":7,"reserve_bytes":5,"priority":"high"}],
	"slice_reserve":{"queued":2}}`

func TestListingOutput(t *testing.T) {
	cases := []struct {
		name  string
		reply string
		argv  string
		want  string
	}{
		{"one list, named columns", agentsReply, "msg agents --tsv agent,projects", "agent\tprojects\na1\taira,web\na2\tweb\na3\t\n"},
		{"default columns are the scalar fields in first-seen order", agentsReply, "msg agents --tsv", "agent\tlast_seen\na1\tt1\na2\tt2\na3\tt3\n"},
		{"the = form without a value is the default", agentsReply, "msg agents --tsv= --no-header", "a1\tt1\na2\tt2\na3\tt3\n"},
		{"array filter is membership", agentsReply, "msg agents --filter projects=web --tsv agent --no-header", "a1\na2\n"},
		{"array != is non-membership", agentsReply, "msg agents --filter projects!=aira --tsv agent --no-header", "a2\na3\n"},
		{"array ~ matches any element", agentsReply, "msg agents --filter projects~^ai --tsv agent --no-header", "a1\n"},
		{"filters all have to match", agentsReply, "msg agents --filter projects=web --filter=agent!=a1 --tsv agent --no-header", "a2\n"},
		{"no match keeps the header", agentsReply, "msg agents --filter agent=nobody --tsv agent", "agent\n"},
		{"a value may contain the operators", agentsReply, "msg agents --filter agent=a=b~c!=d --tsv agent", "agent\n"},
		{"--rows picks one of several lists", jobsReply, "confine --list --rows queued --tsv name,blocked_by", "name\tblocked_by\nq1\tram,cpu slots\nq2\t\n"},
		{"unevaluated is neither empty nor zero", jobsReply, "confine --list --rows queued --tsv name,rss_bytes,reserve_bytes,priority", "name\trss_bytes\treserve_bytes\tpriority\nq1\tunevaluated\t0\t\nq2\t7\t5\thigh\n"},
		{"unevaluated can be filtered on", jobsReply, "confine --list --rows queued --tsv name --no-header --filter rss_bytes=unevaluated", "q1\n"},
		{"numbers keep their spelling", jobsReply, "confine-list --rows=scopes --tsv=rss_bytes --no-header", "12345678901234567\n"},
		{"an omitted list is empty, not an error", `{"verdict":"pass","scopes":[]}`, "confine --list --rows queued --tsv name", "name\n"},
		{"an omitted optional field is not a typo", `{"verdict":"pass","scopes":[],"queued":[{"name":"q1"}]}`, "confine --list --rows queued --tsv name --filter priority=high", "name\n"},
		{"a null list is empty", `{"subjects":null}`, "confine --budget --tsv subject", "subject\n"},
		{"a reply that is a null list is empty", `null`, "link ls T-1 --tsv", ""},
		{"no rows and no named columns print nothing", `{"subjects":[]}`, "confine --budget --tsv", ""},
		{"stats has one of two lists", `{"by":"command","groups":[{"key":"make","runs":2}],"truncated":false}`, "confine --stats --tsv", "key\truns\nmake\t2\n"},
		{"stats with nothing recorded", `{"by":"oom","totals":{},"truncated":false}`, "confine --stats --tsv key", "key\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, exit := runReply(dataReply(tc.reply), strings.Fields(tc.argv)...)
			if stdout != tc.want || stderr != "" || exit != 0 {
				t.Fatalf("exit=%d stderr=%q\n got %q\nwant %q", exit, stderr, stdout, tc.want)
			}
		})
	}
}

// The rows are free-form here: a key the reply's Go type does not have switches
// the type's own field list off.
func TestListingCells(t *testing.T) {
	const reply = `{"subjects":[
		{"id":"r1","nested":{"a":{"b":1.50}},"facts":{"dirty":{"value":true,"status":"value"},"unique":{"status":"unevaluated","reason":"no ref"}},"head":{"value":"abc","status":"value"},"links":[{"to":"x"},{"to":"y"}],"n":null,"zero":0},
		{"id":"tab\there\nline\\end\r","nested":{"a":{"b":2}},"facts":{"dirty":{"value":false,"status":"value"},"unique":{"value":3,"status":"value"}},"head":{"status":"none"},"links":[],"n":null,"zero":0},
		{"id":"r3","unevaluated":true,"unevaluated_reason":"why"}]}`
	cases := []struct{ name, columns, want string }{
		{"dotted path", "nested.a.b", "1.50\n2\nunevaluated\n"},
		{"status and value pairs", "facts.dirty,facts.unique,head", "true\tunevaluated\tabc\nfalse\t3\tnone\nunevaluated\tunevaluated\tunevaluated\n"},
		{"a path maps over a list", "links.to", "x,y\n\nunevaluated\n"},
		{"null and zero", "n,zero", "\t0\n\t0\nunevaluated\tunevaluated\n"},
		{"escapes keep one line per row", "id", "r1\ntab\\there\\nline\\\\end\\r\nr3\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, exit := runReply(dataReply(reply), "confine", "--budget", "--tsv", tc.columns, "--no-header")
			if stdout != tc.want || stderr != "" || exit != 0 {
				t.Fatalf("exit=%d stderr=%q\n got %q\nwant %q", exit, stderr, stdout, tc.want)
			}
		})
	}
	// Nested fields are left out of the default columns; a status/value pair is one cell.
	stdout, _, _ := runReply(dataReply(reply), "confine", "--budget", "--tsv")
	if header, _, _ := strings.Cut(stdout, "\n"); header != "id\thead\tn\tzero\tunevaluated\tunevaluated_reason" {
		t.Fatalf("default header %q", header)
	}
}

func TestListingRefusals(t *testing.T) {
	cases := []struct {
		name, reply, argv string
		want              []string
	}{
		{"several lists", jobsReply, "confine --list --tsv", []string{"E_SELECTOR_AMBIGUOUS", "--rows", "scopes", "queued", "session_tiers"}},
		{"several lists even when only one is present", `{"scopes":[]}`, "confine --list --tsv", []string{"E_SELECTOR_AMBIGUOUS", "queued"}},
		{"unknown list", jobsReply, "confine --list --rows queue --tsv", []string{"E_SELECTOR_INVALID", "queue", "queued"}},
		{"unknown column", agentsReply, "msg agents --tsv agnt", []string{"E_SELECTOR_INVALID", `"agnt"`, "agent, projects, last_seen"}},
		{"unknown filter field", agentsReply, "msg agents --filter agnt=a1 --tsv agent", []string{"E_SELECTOR_INVALID", `"agnt"`, "agent, projects, last_seen"}},
		{"unknown field of a known type with no rows", `{"scopes":[]}`, "confine --list --rows queued --filter nam=x --tsv name", []string{"E_SELECTOR_INVALID", `"nam"`, "scope_id"}},
		{"a field of another reply of the verb", `{"groups":[{"key":"make","session":"s"}]}`, "confine --stats --tsv oom", []string{"E_SELECTOR_INVALID", `"oom"`, "key, session"}},
		{"typo inside a nested object", `{"subjects":[{"x":{"a":1,"b":{"c":2}}}]}`, "confine --budget --tsv x.b.d", []string{"E_SELECTOR_INVALID", `"x.b.d"`, "x.b.c"}},
		{"typo inside a list of objects", `{"subjects":[{"x":[{"a":1},{"b":2}]}]}`, "confine --budget --filter x.d=1 --tsv", []string{"E_SELECTOR_INVALID", "x.a, x.b"}},
		{"no data in the reply", ``, "confine --list --rows queued --filter name=x", []string{"E_SELECTOR_INVALID", "no list"}},
		{"nested object as a column", `{"subjects":[{"x":{"a":1}}]}`, "confine --budget --tsv x", []string{"E_SELECTOR_INVALID", "x.a"}},
		{"nested object as a filter", `{"subjects":[{"x":{"a":1}}]}`, "confine --budget --filter x=1 --tsv", []string{"E_SELECTOR_INVALID", "x.a"}},
		{"an unevaluated list is not an empty one", jobsReply, "confine --list --rows session_tiers --tsv owner", []string{"UNEVALUATED", "session_tiers"}},
		{"no list in the reply", `{"state":"finished"}`, "msg agents --tsv", []string{"E_SELECTOR_INVALID", "no list"}},
		{"filter without an operator", agentsReply, "msg agents --filter agent --tsv", []string{"E_SELECTOR_INVALID", "name=value"}},
		{"filter without a name", agentsReply, "msg agents --filter =x --tsv", []string{"E_SELECTOR_INVALID", "name=value"}},
		{"filter without a value token", agentsReply, "msg agents --tsv --filter", []string{"E_SELECTOR_INVALID", "--filter requires a value"}},
		{"bad regexp", agentsReply, "msg agents --filter agent~( --tsv", []string{"E_SELECTOR_INVALID", "agent~("}},
		{"tsv and json", agentsReply, "msg agents --tsv --json", []string{"E_SELECTOR_INVALID", "--json"}},
		{"tsv twice", agentsReply, "msg agents --tsv --tsv", []string{"E_SELECTOR_INVALID", "once"}},
		{"empty column", agentsReply, "msg agents --tsv agent,,x", []string{"E_SELECTOR_INVALID", "empty column"}},
		{"rows alone", agentsReply, "msg agents --rows agents", []string{"E_SELECTOR_INVALID", "--rows"}},
		{"no-header alone", agentsReply, "msg agents --no-header", []string{"E_SELECTOR_INVALID", "--no-header"}},
		{"auto-commit would lose messages", agentsReply, "msg poll --as me --auto-commit --rows inbox --tsv id", []string{"E_SELECTOR_INVALID", "--auto-commit"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, exit := runReply(dataReply(tc.reply), strings.Fields(tc.argv)...)
			text := stderr
			wantExit := 2
			if tc.want[0] == "UNEVALUATED" {
				wantExit = 3
			}
			if !strings.Contains(tc.argv, "--tsv") {
				text, stdout = stdout, "" // no --tsv: the refusal is the JSON envelope
			}
			if stdout != "" || exit != wantExit {
				t.Fatalf("exit=%d stdout=%q, want %d and nothing", exit, stdout, wantExit)
			}
			for _, want := range tc.want {
				if !strings.Contains(strings.ReplaceAll(text, `\"`, `"`), want) {
					t.Fatalf("refusal %q does not name %q", text, want)
				}
			}
		})
	}
	if stdout, _, exit := runReply(dataReply(agentsReply), "msg", "agents", "--tsv", "", "--no-header"); exit != 0 || !strings.HasPrefix(stdout, "a1\tt1\n") {
		t.Fatalf("an empty --tsv value is the default columns: exit=%d %q", exit, stdout)
	}
	calls := 0
	var out, errOut bytes.Buffer
	RunWithDispatcher([]string{"msg", "poll", "--as", "me", "--auto-commit", "--rows", "inbox", "--tsv"}, &out, &errOut, replyDispatcher{response: dataReply(`{}`), calls: &calls})
	if calls != 0 {
		t.Fatal("a refused --auto-commit poll reached the daemon")
	}
}

func TestListingFailedReply(t *testing.T) {
	failed := core.Response{Code: "E_CONFINE_UNAVAILABLE", Error: "E_CONFINE_UNAVAILABLE: no slice", Exit: 4}
	for _, argv := range []string{"confine --list --rows queued --tsv name", "msg agents --tsv"} {
		stdout, stderr, exit := runReply(failed, strings.Fields(argv)...)
		if stdout != "" || exit != 4 || strings.Count(stderr, failed.Error) != 1 {
			t.Fatalf("%s: exit=%d stdout=%q stderr=%q, want 4, nothing, the error once", argv, exit, stdout, stderr)
		}
	}
	// Without --tsv the failed envelope is printed as it is.
	stdout, _, exit := runReply(failed, "msg", "agents", "--filter", "agent=a1")
	if exit != 4 || !strings.Contains(stdout, `"ok":false`) || strings.Contains(stdout, `"filter"`) {
		t.Fatalf("exit=%d stdout=%q", exit, stdout)
	}
}

func TestListingSaysWhatIsMissing(t *testing.T) {
	cases := []struct {
		name     string
		response core.Response
		argv     string
		want     []string
		exit     int
	}{
		{"truncated reply", core.Response{OK: true, Code: "OK", RawData: json.RawMessage(`{"subjects":[{"subject":"s"}],"total":9,"truncated":true}`)}, "confine --budget --tsv subject", []string{"W_TRUNCATED", "1 row"}, 0},
		{"queue longer than its rows", dataReply(`{"scopes":[],"queued":[{"name":"q"}],"slice_reserve":{"queued":70}}`), "confine --list --rows queued --tsv name", []string{"W_TRUNCATED", "1 row", "70"}, 0},
		{"more agents than rows", dataReply(`{"agents":[{"agent":"a"}],"total":80}`), "msg agents --tsv agent", []string{"W_TRUNCATED", "80"}, 0},
		{"unevaluated reply", core.Response{OK: true, Code: "OK", Exit: 3, RawData: json.RawMessage(`{"verdict":"unevaluated","reason":"no history","subjects":[]}`)}, "confine --budget --tsv subject", []string{"unevaluated: no history"}, 3},
		{"the reply's own warnings and notice", core.Response{OK: true, Code: "OK", Notice: "peer text", Warnings: []string{"W_X: careful"}, RawData: json.RawMessage(agentsReply)}, "msg agents --tsv agent", []string{"warning: W_X: careful", "peer text"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, exit := runReply(tc.response, strings.Fields(tc.argv)...)
			if exit != tc.exit || stdout == "" {
				t.Fatalf("exit=%d stdout=%q, want %d and the header", exit, stdout, tc.exit)
			}
			for _, want := range tc.want {
				if !strings.Contains(stderr, want) || strings.Contains(stdout, want) {
					t.Fatalf("stderr=%q stdout=%q, want %q on stderr only", stderr, stdout, want)
				}
			}
		})
	}
}

func TestListingFilteredEnvelope(t *testing.T) {
	stdout, stderr, exit := runReply(dataReply(jobsReply), "confine", "--list", "--rows", "queued", "--filter", "owner=o2")
	want := `{"ok":true,"code":"OK","data":{"verdict":"pass","scopes":[{"name":"run1","owner":"o1","rss_bytes":12345678901234567}],` +
		`"queued":[{"name":"q2","owner":"o2","rss_bytes":7,"reserve_bytes":5,"priority":"high"}],"slice_reserve":{"queued":2}},` +
		`"filter":{"rows":"queued","before":2,"after":1}}` + "\n"
	if stdout != want || stderr != "" || exit != 0 {
		t.Fatalf("exit=%d stderr=%q\n got %s\nwant %s", exit, stderr, stdout, want)
	}
	// Every member that the filter does not touch is kept, known here or not.
	response := core.Response{OK: true, Code: "OK", Notice: "n", Warnings: []string{"W_X: careful"}, Exit: 3, RawData: json.RawMessage(`{"agents":[{"agent":"a"}],"total":1}`)}
	full, err := core.MarshalNoEscape(response)
	if err != nil {
		t.Fatal(err)
	}
	stdout, _, exit = runReply(response, "msg", "agents", "--filter", "agent=a")
	if want := strings.TrimSuffix(string(full), "}") + `,"filter":{"rows":"agents","before":1,"after":1}}` + "\n"; stdout != want || exit != 3 {
		t.Fatalf("exit=%d\n got %s\nwant %s", exit, stdout, want)
	}
}

// A filter over a reply that does not hold every row has not established its
// result: exit 3, with the rows it did find and the warning.
func TestListingFilterOverAPartialReply(t *testing.T) {
	page := func(rows int) string {
		return `{"messages":[` + strings.TrimSuffix(strings.Repeat(`{"id":"M","from":"a"},`, rows), ",") + `]}`
	}
	cases := []struct {
		name, reply, argv, field string
		partial                  bool
	}{
		{"truncated tickets", `{"rows":[{"id":"T-1","status":"done"}],"total":419,"truncated":true}`, "list", "id", true},
		{"truncated ready queue", `{"rows":[{"id":"T-1","ready":true}],"total":60,"truncated":true}`, "ready", "id", true},
		{"agents beyond the page", `{"agents":[{"agent":"a"}],"total":80}`, "msg agents", "agent", true},
		{"queue beyond its rows", `{"scopes":[],"queued":[{"name":"q"}],"slice_reserve":{"queued":70}}`, "confine --list --rows queued", "name", true},
		{"more messages to poll", `{"cursor":1,"inbox":[{"id":"M"}],"receipts":[],"has_more":true}`, "msg poll --as me --peek --rows inbox", "id", true},
		{"omitted findings", `{"findings":[{"code":"c"}],"finding_counts":{"findings":9}}`, "check --rows findings", "code", true},
		{"a full default page of messages", page(domain.DefaultMsgListLimit), "msg ls", "id", true},
		{"a full page of messages", page(2), "msg ls --limit 2", "id", true},
		{"a full page of messages, = form", page(2), "msg ls --limit=2", "id", true},
		{"a short page of messages", page(1), "msg ls --limit 2", "id", false},
		{"every row is there", `{"rows":[{"id":"T-1"}],"total":1}`, "list", "id", false},
	}
	for _, tc := range cases {
		for _, operator := range []string{"=", "!="} { // no row matches, every row matches
			t.Run(tc.name+" "+operator, func(t *testing.T) {
				wantExit, wantCode, filter := 0, "OK", tc.field+operator+"nobody"
				if tc.partial {
					wantExit, wantCode = 3, "UNEVALUATED"
				}
				argv := append(strings.Fields(tc.argv), "--filter", filter)
				stdout, stderr, exit := runReply(dataReply(tc.reply), append(argv, "--tsv", tc.field, "--no-header")...)
				if exit != wantExit || (stdout != "") != (operator == "!=") || strings.Contains(stderr, "W_TRUNCATED") != tc.partial {
					t.Errorf("--tsv: exit=%d stdout=%q stderr=%q, want exit %d", exit, stdout, stderr, wantExit)
				}
				stdout, _, exit = runReply(dataReply(tc.reply), argv...)
				var envelope struct {
					OK       bool
					Code     string
					Exit     int
					Warnings []string
					Filter   struct{ Before, After int }
				}
				if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
					t.Fatal(err)
				}
				if exit != wantExit || !envelope.OK || envelope.Code != wantCode || envelope.Exit != wantExit || (len(envelope.Warnings) == 1) != tc.partial || (envelope.Filter.After > 0) != (operator == "!=") {
					t.Errorf("JSON: exit=%d %s, want exit %d", exit, stdout, wantExit)
				}
			})
		}
	}
	// The verb's own failure exit wins, and without a filter it stays the verb's.
	failed := core.Response{OK: true, Code: "FAIL", Exit: 1, RawData: json.RawMessage(`{"findings":[{"code":"c"}],"finding_counts":{"findings":9}}`)}
	if _, _, exit := runReply(failed, "check", "--rows", "findings", "--filter", "code=x", "--tsv"); exit != 1 {
		t.Errorf("exit=%d, want the verb's 1", exit)
	}
	if _, stderr, exit := runReply(dataReply(page(2)), "msg", "ls", "--limit", "2", "--tsv", "id"); exit != 0 || !strings.Contains(stderr, "W_TRUNCATED") {
		t.Errorf("unfiltered full page: exit=%d stderr=%q, want 0 and the warning", exit, stderr)
	}
}

// Filters see the value itself, not its escaped TSV form.
func TestListingFilterSeesTheUnescapedValue(t *testing.T) {
	const reply = `{"agents":[{"agent":"tab\there"},{"agent":"back\\slash"},{"agent":"line\nend"}],"total":3}`
	for filter, want := range map[string]string{
		"agent=tab\there":     `tab\there`,
		`agent=back\slash`:    `back\\slash`,
		"agent=line\nend":     `line\nend`,
		`agent~^back\\slash$`: `back\\slash`,
		`agent=tab\there`:     "",
	} {
		stdout, stderr, exit := runReply(dataReply(reply), "msg", "agents", "--filter", filter, "--tsv", "agent", "--no-header")
		if strings.TrimSuffix(stdout, "\n") != want || stderr != "" || exit != 0 {
			t.Errorf("%q: exit=%d stdout=%q stderr=%q, want %q", filter, exit, stdout, stderr, want)
		}
	}
}

// A marker holds for everything below the object that carries it, wherever on
// the path that object is: its placeholder zero must not print or match as 0.
func TestListingUnevaluatedAtAnyDepth(t *testing.T) {
	gauges, err := core.MarshalNoEscape([]store.GaugeResult{
		{Name: "rate", Unevaluated: true, UnevaluatedReason: "no cells", Breakdown: map[string]store.GaugeCell{
			"clean": {Value: 0, Count: 3},
			"open":  {Value: 0, Unevaluated: true, UnevaluatedReason: "too few"},
		}},
		{Name: "count", Value: 0, Breakdown: map[string]store.GaugeCell{
			"clean": {Value: 0, Count: 3},
			"open":  {Value: 0, Unevaluated: true, UnevaluatedReason: "too few", Fields: map[string]store.GaugeCell{"cost": {Value: 0}}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	const cells = `{"subjects":[
		{"id":"T-1","cell":{"value":0,"unevaluated":true}},
		{"id":"T-2","cell":{"value":0,"unevaluated":false}},
		{"id":"T-3","cell":{"rss_bytes":0,"value":4,"unevaluated_fields":["rss"]}},
		{"id":"T-4","cell":[{"value":0,"unevaluated":true},{"value":0},{"unevaluated":true}]},
		{"id":"T-5","cell":{"value":0,"status":"unevaluated","reason":"why"}},
		{"id":"","flag":false,"cell":{"value":0},"unevaluated":true}]}`
	for _, tc := range []struct{ name, reply, argv, want string }{
		{"a marked cell", cells, "confine --budget --tsv id,cell.value", "T-1\tunevaluated\nT-2\t0\nT-3\t4\nT-4\tunevaluated,0,unevaluated\nT-5\tunevaluated\nunevaluated\tunevaluated\n"},
		{"it does not match zero", cells, "confine --budget --filter cell.value=0 --tsv id", "T-2\nT-4\n"},
		{"it matches unevaluated", cells, "confine --budget --filter cell.value=unevaluated --tsv id", "T-1\nT-4\nT-5\nunevaluated\n"},
		{"unevaluated_fields of a nested object", cells, "confine --budget --filter id=T-3 --tsv cell.rss_bytes,cell.value", "unevaluated\t4\n"},
		{"false is no more a value than zero", cells, "confine --budget --filter cell.value=unevaluated --tsv flag", "\n\n\nunevaluated\n"},
		{"the marker and the reason still print", cells, "confine --budget --filter id~T-[15] --tsv cell.unevaluated,cell.reason", "true\tunevaluated\n\twhy\n"},
		{"gauges", string(gauges), "insights --tsv name,value,breakdown.clean.value,breakdown.open.value,breakdown.open.unevaluated_reason",
			"rate\tunevaluated\tunevaluated\tunevaluated\tunevaluated\ncount\t0\t0\tunevaluated\ttoo few\n"},
		{"below a marked cell", string(gauges), "insights --filter name=count --tsv breakdown.open.fields.cost.value", "unevaluated\n"},
		{"gauges by value", string(gauges), "insights --filter breakdown.open.value=0 --tsv name", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, exit := runReply(dataReply(tc.reply), append(strings.Fields(tc.argv), "--no-header")...)
			if stdout != tc.want || stderr != "" || exit != 0 {
				t.Fatalf("exit=%d stderr=%q\n got %q\nwant %q", exit, stderr, stdout, tc.want)
			}
		})
	}
	// The JSON form filters by the same rule.
	stdout, _, exit := runReply(dataReply(cells), "confine", "--budget", "--filter", "cell.value=0")
	if exit != 0 || strings.Contains(stdout, `"T-1"`) || !strings.Contains(stdout, `"before":6,"after":2`) {
		t.Fatalf("exit=%d %s", exit, stdout)
	}
	// A marked object does not hide a typo, nor the names to choose from.
	_, stderr, exit := runReply(dataReply(`{"subjects":[{"unevaluated":true,"x":{"value":0}}]}`), "confine", "--budget", "--tsv", "x.valu")
	if exit != 2 || !strings.Contains(stderr, "the fields are x.value") {
		t.Fatalf("typo: exit=%d stderr=%q", exit, stderr)
	}
	// A reply that is itself unevaluated still says how many rows it left out.
	response := core.Response{OK: true, Code: "UNEVALUATED", Exit: 3, RawData: json.RawMessage(`{"unevaluated":true,"findings":[{"code":"c"}],"finding_counts":{"findings":1}}`)}
	if _, stderr, _ := runReply(response, "check", "--rows", "findings", "--tsv", "code"); strings.Contains(stderr, "W_TRUNCATED") {
		t.Fatalf("a complete list is reported as truncated: %q", stderr)
	}
}

// runner.ConfineMarkerFields is the whole relation between a marker and the
// fields it marks: its names are exactly the ones the code writes, every field in
// it is a nullable field of the record that no other marker speaks for, and a
// listing marks those fields and no other. Mutations: a prefix rule in
// marksUnevaluated; a marker written without a row; a row nothing writes.
func TestListingUnevaluatedMarkers(t *testing.T) {
	written := confineMarkersWritten(t)
	if want := sortedKeys(runner.ConfineMarkerFields); !slices.Equal(sortedKeys(written), want) {
		t.Errorf("the code writes the markers %q (at %v), the table has %q", sortedKeys(written), written, want)
	}
	// Null here means something else than not evaluated, or is said otherwise.
	unmarked := []string{"supervisor_pid", "run_estimate"}
	marks := map[string][]string{} // field: the markers that speak for it
	for marker, fields := range runner.ConfineMarkerFields {
		for _, field := range fields {
			marks[field] = append(marks[field], marker)
		}
	}
	var names []string
	for _, field := range reflect.VisibleFields(reflect.TypeFor[runner.ConfineRecord]()) {
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		names = append(names, name)
		want := 0
		if field.Type.Kind() == reflect.Pointer && options == "" && !slices.Contains(unmarked, name) {
			want = 1
		}
		if len(marks[name]) != want {
			t.Errorf("the field %s has the markers %q, want %d", name, marks[name], want)
		}
		delete(marks, name)
	}
	if len(marks) != 0 {
		t.Errorf("not fields of the record: %v", marks)
	}
	markedBy := func(marker string) []string {
		return slices.DeleteFunc(slices.Clone(names), func(name string) bool {
			_, unevaluated, _ := lookup(map[string]any{"unevaluated_fields": []any{marker}}, name)
			return !unevaluated
		})
	}
	for marker, fields := range runner.ConfineMarkerFields {
		if got := markedBy(marker); !slices.Equal(got, fields) {
			t.Errorf("marker %q marks %q, want %q", marker, got, fields)
		}
	}
	for _, unknown := range []string{"", "no-such-marker", "run", "peak_rss"} {
		if got := markedBy(unknown); len(got) != 0 {
			t.Errorf("the unknown marker %q marks %q", unknown, got)
		}
	}
}

// A figure is not hidden by the marker of another one whose name it begins with.
func TestListingKeepsTheReadableNeighbours(t *testing.T) {
	const reply = `{"scopes":[
		{"name":"a","cpu_usage_usec":null,"cpu_reserved":4,"pane":null,"pane_error":"tmux is not installed","unevaluated_fields":["cpu","pane"]},
		{"name":"b","cpu_usage_usec":9,"cpu_reserved":null,"pane":"w","unevaluated_fields":["cpu_reserved"]}]}`
	for argv, want := range map[string]string{
		"--tsv name,cpu_usage_usec,cpu_reserved,pane,pane_error": "a\tunevaluated\t4\tunevaluated\ttmux is not installed\nb\t9\tunevaluated\tw\t\n",
		"--filter cpu_reserved=4 --tsv name":                     "a\n",
		"--filter pane_error~tmux --tsv name":                    "a\n",
		"--filter cpu_reserved=unevaluated --tsv name":           "b\n",
	} {
		stdout, stderr, exit := runReply(dataReply(reply), append([]string{"confine", "--list", "--rows", "scopes", "--no-header"}, strings.Fields(argv)...)...)
		if stdout != want || stderr != "" || exit != 0 {
			t.Errorf("%s: exit=%d stderr=%q\n got %q\nwant %q", argv, exit, stderr, stdout, want)
		}
	}
}

// A row whose CPU time could not be read still has its overbook mark, which the
// daemon established, to print and to filter on.
//
// verifies: AIRA-438
func TestListingUnreadableCPUKeepsTheOverbookMark(t *testing.T) {
	data, err := core.MarshalNoEscape(runner.ConfineListResult{Scopes: []runner.ConfineRecord{
		{Name: "over", CPUOverbooked: true, UnevaluatedFields: []string{"cpu"}},
		{Name: "ordinary", UnevaluatedFields: []string{"cpu"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for argv, want := range map[string]string{
		"--tsv name,cpu_overbooked,cpu_usage_usec":       "over\ttrue\tunevaluated\nordinary\t\tunevaluated\n",
		"--filter cpu_overbooked=true --tsv name":        "over\n",
		"--filter cpu_overbooked=unevaluated --tsv name": "",
	} {
		stdout, stderr, exit := runReply(dataReply(string(data)), strings.Fields("confine --list --rows scopes --no-header "+argv)...)
		if stdout != want || stderr != "" || exit != 0 {
			t.Errorf("%s: exit=%d stderr=%q\n got %q\nwant %q", argv, exit, stderr, stdout, want)
		}
	}
}

// verifies: AIRA-442 — with the daemon down nothing knows the slots a job holds, its
// reserve, its VRAM or its repository (the daemon's cache names that), and the
// list says so. Mutation: a null left without its marker.
func TestListingDaemonDownMarksTheCPUReserved(t *testing.T) {
	d := &daemonDispatcher{paths: daemon.Paths{SocketPath: t.TempDir() + "/missing.sock"},
		resolveConfineSlice: func(string) (string, string, error) { return "aira.slice", "/unused", nil },
		listConfines: func(context.Context, string, []runner.ConfineRegistryEntry) (runner.ConfineListResult, error) {
			return runner.ConfineListResult{Verdict: "pass", Scopes: []runner.ConfineRecord{{Name: "a"}}}, nil
		}}
	response := d.dispatchConfineManagementOnce(context.Background(), core.Request{Verb: "confine-list", Args: map[string]any{"owner": "me"}})
	stdout, stderr, exit := runReply(response, "confine", "--list", "--rows", "scopes", "--no-header", "--tsv", "name,cpu_reserved,reserve_bytes,vram_bytes,repo,repo_name")
	if stdout != "a"+strings.Repeat("\tunevaluated", 5)+"\n" || stderr != "" || exit != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
	}
}

// confineMarkersWritten reads from the source of the whole module every marker
// put into a ConfineRecord's UnevaluatedFields, with the places. A write in a form
// it cannot follow fails the test.
func confineMarkersWritten(t *testing.T) map[string][]string {
	t.Helper()
	fset, constants, written := token.NewFileSet(), map[string]string{}, map[string][]string{}
	var files []*ast.File
	for _, root := range []string{"../../internal", "../../cmd"} {
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			files = append(files, file)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	nameOf := func(node ast.Expr) string {
		switch node := node.(type) {
		case *ast.Ident:
			return node.Name
		case *ast.SelectorExpr:
			return node.Sel.Name
		}
		return ""
	}
	for _, file := range files {
		ast.Inspect(file, func(node ast.Node) bool {
			if spec, ok := node.(*ast.ValueSpec); ok && len(spec.Names) == len(spec.Values) {
				for i, value := range spec.Values {
					if literal, ok := value.(*ast.BasicLit); ok && literal.Kind == token.STRING {
						constants[spec.Names[i].Name], _ = strconv.Unquote(literal.Value)
					}
				}
			}
			return true
		})
	}
	marker := func(value ast.Expr) {
		place := fset.Position(value.Pos())
		text := constants[nameOf(value)]
		if literal, ok := value.(*ast.BasicLit); ok {
			text, _ = strconv.Unquote(literal.Value)
		}
		if text == "" {
			t.Errorf("%s: cannot tell which marker this writes", place)
			return
		}
		written[text] = append(written[text], fmt.Sprintf("%s:%d", filepath.Base(place.Filename), place.Line))
	}
	write := func(value ast.Expr, function string) {
		var added []ast.Expr
		switch value := value.(type) {
		case *ast.CompositeLit:
			added = value.Elts
		case *ast.CallExpr:
			switch nameOf(value.Fun) {
			case "append", "appendUnique":
				if len(value.Args) > 0 && nameOf(value.Args[0]) == "UnevaluatedFields" && !value.Ellipsis.IsValid() {
					added = value.Args[1:]
				}
			case "withoutConfineFacet": // only takes one away
				return
			}
		}
		if len(added) == 0 {
			t.Errorf("%s: cannot follow this write of UnevaluatedFields", fset.Position(value.Pos()))
		}
		for _, one := range added {
			// applyConfineScopeCharge's parameter: read at its calls.
			if function != "applyConfineScopeCharge" || nameOf(one) != "facet" {
				marker(one)
			}
		}
	}
	for _, file := range files {
		for _, decl := range file.Decls {
			function := ""
			if fn, ok := decl.(*ast.FuncDecl); ok {
				function = fn.Name.Name
			}
			ast.Inspect(decl, func(node ast.Node) bool {
				switch node := node.(type) {
				case *ast.KeyValueExpr:
					if nameOf(node.Key) == "UnevaluatedFields" {
						write(node.Value, function)
					}
				case *ast.AssignStmt:
					for i, target := range node.Lhs {
						if nameOf(target) == "UnevaluatedFields" {
							write(node.Rhs[min(i, len(node.Rhs)-1)], function)
						}
					}
				case *ast.CallExpr:
					if nameOf(node.Fun) == "applyConfineScopeCharge" {
						marker(node.Args[2])
					}
				}
				return true
			})
		}
	}
	return written
}

// `confine --status` prints a bare array, with no envelope around it.
func TestListingBareArray(t *testing.T) {
	previous := confineDetachStatusList
	t.Cleanup(func() { confineDetachStatusList = previous })
	list := func(string, string) ([]runner.ConfineDetachStatus, error) {
		return []runner.ConfineDetachStatus{
			{State: "running", Record: runner.ConfineDetachRecord{Name: "gate"}},
			{State: "finished", Record: runner.ConfineDetachRecord{Name: "build"}},
		}, nil
	}
	confineDetachStatusList = list
	stdout, stderr, exit := runReply(core.Response{}, "confine", "--status", "--owner", "me", "--filter", "state=running", "--tsv", "record.name,state")
	if stdout != "record.name\tstate\ngate\trunning\n" || stderr != "" || exit != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
	}
	confineDetachStatusList = func(string, string) ([]runner.ConfineDetachStatus, error) { return nil, nil }
	if stdout, stderr, exit := runReply(core.Response{}, "confine", "--status", "--owner", "me", "--filter", "state=running"); stdout != "[]\n" || stderr != "" || exit != 0 {
		t.Fatalf("no jobs: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
	}
	confineDetachStatusList = list
	stdout, _, _ = runReply(core.Response{}, "confine", "--status", "--owner", "me", "--filter", "state=running")
	var rows []map[string]any
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("filtered status = %q (%v)", stdout, err)
	}
	// One job's status is an object, not a list.
	previousFor := confineDetachStatusFor
	t.Cleanup(func() { confineDetachStatusFor = previousFor })
	confineDetachStatusFor = func(string, string, string) (runner.ConfineDetachStatus, error) {
		return runner.ConfineDetachStatus{State: "running"}, nil
	}
	stdout, stderr, exit = runReply(core.Response{}, "confine", "--status", "gate", "--owner", "me", "--tsv", "state")
	if stdout != "" || exit != 2 || !strings.Contains(stderr, "no list of rows") {
		t.Fatalf("one status: exit=%d stdout=%q stderr=%q, want a refusal", exit, stdout, stderr)
	}
}

// The four flags are read only before the first `--` and only for a listing
// verb: everything else gets its argv back untouched.
func TestListingFlagsLeaveOtherCommandsAlone(t *testing.T) {
	for _, argv := range [][]string{
		{"confine", "--", "cmd", "--filter", "x", "--tsv"},
		{"confine", "--name", "n", "--", "cmd", "--tsv"},
		{"confine", "--tsv", "--", "cmd"},
		{"top", "--tsv"}, {"board", "--filter", "a=b"}, {"tui", "--tsv"}, {"watch", "--tsv"}, {"drain", "--tsv"},
		{"create", "x", "--tsv"}, {"find", "add", "--tsv"}, {"msg", "wait", "--tsv"}, {"msg", "post", "x", "--rows", "y"},
		{"confine", "--kill", "x", "--tsv"}, {"confine-log", "x", "--tsv"}, {"intel", "status", "--filter", "a=b"},
		{"confine", "--list", "--", "--rows", "queued", "--tsv"},
		{"list"}, {"msg", "agents"}, {},
	} {
		if _, _, claimed, err := listingRequest(argv); claimed || err != nil {
			t.Errorf("listingRequest(%q) claimed=%v err=%v, want it left alone", argv, claimed, err)
		}
	}
	for _, verb := range []string{"top", "board", "tui", "watch", "create", "confine-log", "drain"} {
		for _, flag := range []string{"--tsv", "--filter"} {
			stdout, stderr, exit := runReply(dataReply(`{}`), verb, "x", flag)
			if exit != 2 || !strings.Contains(stdout+stderr, "option "+flag+" is not valid for "+verb) {
				t.Errorf("%s %s: exit=%d stdout=%q stderr=%q, want a refusal that names both", verb, flag, exit, stdout, stderr)
			}
		}
	}
	rest, options, claimed, err := listingRequest([]string{"--scope-dir", "/x", "list", "status:done", "--filter", "kind=bug", "--tsv", "--fields", "id"})
	if err != nil || !claimed || !slices.Equal(rest, []string{"--scope-dir", "/x", "list", "status:done", "--fields", "id"}) || !options.tsv || len(options.columns) != 0 || len(options.filters) != 1 {
		t.Fatalf("rest=%q options=%+v claimed=%v err=%v", rest, options, claimed, err)
	}
}

// No verb may declare an option with one of the four names: the listing step
// would take it before the verb's parser saw it.
func TestListingFlagsAreFree(t *testing.T) {
	allowed, _ := parseArgsOptionTables()
	for verb, options := range allowed {
		for option := range options {
			if isListingFlag("--" + option) {
				t.Errorf("%s declares --%s, which the listing step takes", verb, option)
			}
		}
	}
	usage := regexp.MustCompile(`--[a-z-]+`)
	for _, row := range core.HelpResponse().Data.([]map[string]string) {
		for _, flag := range usage.FindAllString(row["usage"], -1) {
			if isListingFlag(flag) {
				t.Errorf("%s documents %s, which the listing step takes", row["verb"], flag)
			}
		}
	}
}

// A new read-only `ls` operation or MCP listing has to be registered as one.
func TestEveryListOperationIsAListing(t *testing.T) {
	for _, descriptor := range core.DispatchDescriptors() {
		for _, operation := range descriptor.Operations {
			if name := descriptor.Name + " " + operation.Name; operation.Name == "ls" && listings[name].reply == nil {
				t.Errorf("%s is not in the listings table", name)
			}
		}
		if (descriptor.Name == "list" || descriptor.Name == "ready" || strings.HasSuffix(descriptor.Name, "-list")) && listings[descriptor.Name].reply == nil {
			t.Errorf("%s is not in the listings table", descriptor.Name)
		}
	}
	for name, listing := range listings {
		if len(listing.lists()) == 0 {
			t.Errorf("%s: its reply type has no list of rows", name)
		}
	}
}

// Every listing verb, against a real store or the verb's own reply type.
func TestEveryListingVerbPrintsTSV(t *testing.T) {
	_, run := enumCLIProject(t)
	for _, argv := range [][]string{
		{"link", "AIRA-1", "blocks", "AIRA-2"},
		{"claim", "AIRA-1"},
		{"worktree", "register", "AIRA-1"},
		{"find", "add", "AIRA-1", "--category", "bug", "--severity", "P1", "--verdict", "confirmed", "--source", "s", "--message", "enum"},
		{"rant", "slow enum", "--tag", "t"},
		{"quota", "add", "--provider", "openai", "--source", "manual", "--used", "10", "--limit", "100"},
		{"spend", "add", "--provider", "openai", "--model", "m", "--source", "manual", "--session", "s", "--bucket", "output=2", "--total", "2"},
	} {
		if exit, env, errText := run(argv...); exit != 0 {
			t.Fatalf("%v: exit=%d env=%v err=%q", argv, exit, env, errText)
		}
	}
	fake := map[string]string{
		"confine-list":   jobsReply,
		"confine-budget": `{"subjects":[{"kind":"command","subject":"make","direction":"well-fitted"}]}`,
		"confine-stats":  `{"runs":[{"scope_id":"s","owner":"o"}]}`,
		"msg-agents":     agentsReply,
		"msg-ls":         `{"messages":[{"id":"MSG-1","from":"a","body":"b"}]}`,
		"msg-poll":       `{"cursor":1,"inbox":[{"id":"MSG-1","from":"a"}],"receipts":[]}`,
	}
	cases := []struct {
		listing, argv, columns string
		empty                  bool
	}{
		{"list", "list", "id,status,labels", false},
		{"ready", "ready", "id,ready", false},
		{"grep", "grep enum", "id,kind", false},
		{"find ls", "find ls", "id,severity", false},
		{"req ls", "req ls", "id", true},
		{"link ls", "link ls AIRA-1", "from,kind,to", false},
		{"lease ls", "lease ls", "ticket_id,actor", false},
		{"rant ls", "rant ls", "id,tags", false},
		{"rant ls", "rant ls --full", "id,body", false},
		{"insights ls", "insights ls", "name", false},
		{"insights show", "insights", "name,value", false},
		{"quota ls", "quota ls", "id,provider,used", false},
		{"spend ls", "spend ls", "id,model,ticket_id,buckets.output", false},
		{"spend ls", "spend ls --by session", "session,turns,output", false},
		{"spend ls", "spend ls --by phase", "phase", false},
		{"test-report ls", "test-report ls", "id,ticket_id", true},
		{"test-report flaky", "test-report flaky", "name,state", true},
		{"worktree-audit", "worktree audit --rows worktrees", "path,branch,bindings.ticket_id,facts.unique_commit_count,recommendation.code", false},
		{"check", "check --rows findings", "code,subject", true},
		{"help", "help", "verb,usage", false},
		{"help", "list --help", "verb,summary", false},
		{"confine-list", "confine --list --rows queued", "name", false},
		{"confine-list", "confine-list --rows scopes", "name", false},
		{"confine-budget", "confine --budget", "subject", false},
		{"confine-stats", "confine --stats --by slowest", "scope_id", false},
		{"msg-agents", "msg agents", "agent", false},
		{"msg-ls", "msg ls", "id,to", false},
		{"msg-poll", "msg poll --as me --peek --rows inbox", "id,from", false},
	}
	tested := map[string]bool{"confine-status": true, "daemon verb-use": true} // TestListingBareArray, TestVerbUseEndToEnd
	for _, tc := range cases {
		tested[tc.listing] = true
		for _, columns := range []string{"", tc.columns} {
			t.Run(tc.argv+" --tsv="+columns, func(t *testing.T) {
				var out, errOut bytes.Buffer
				argv := append(strings.Fields(tc.argv), "--tsv="+columns)
				var exit int
				if reply, ok := fake[tc.listing]; ok {
					exit = RunWithDispatcher(argv, &out, &errOut, replyDispatcher{response: dataReply(reply)})
				} else {
					exit = runInProcess(argv, &out, &errOut)
				}
				if exit != 0 && exit != 3 || strings.Contains(errOut.String(), "E_") {
					t.Fatalf("exit=%d stdout=%q stderr=%q", exit, out.String(), errOut.String())
				}
				lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
				if tc.empty {
					if want := strings.ReplaceAll(columns, ",", "\t"); len(lines) != 1 || lines[0] != want {
						t.Fatalf("empty listing printed %q, want %q", out.String(), want)
					}
					return
				}
				if len(lines) < 2 || columns != "" && lines[0] != strings.ReplaceAll(columns, ",", "\t") {
					t.Fatalf("stdout=%q, want a header and rows", out.String())
				}
				for _, line := range lines {
					if strings.Count(line, "\t") != strings.Count(lines[0], "\t") {
						t.Fatalf("line %q does not have the header's %q columns", line, lines[0])
					}
				}
			})
		}
	}
	for name := range listings {
		if !tested[name] {
			t.Errorf("listing %q has no case here", name)
		}
	}
}

// A terminal gets the same bytes as a pipe.
func TestListingOnATerminal(t *testing.T) {
	for _, argv := range [][]string{{"msg", "agents", "--filter", "agent=a2"}, {"msg", "agents", "--tsv", "agent"}} {
		var out, errOut terminalBuffer
		exit := RunWithDispatcher(argv, &out, &errOut, replyDispatcher{response: dataReply(agentsReply)})
		piped, _, _ := runReply(dataReply(agentsReply), argv...)
		if exit != 0 || out.String() != piped || piped == "" {
			t.Fatalf("%q: exit=%d stderr=%q\nterminal %q\n    pipe %q", argv, exit, errOut.String(), out.String(), piped)
		}
	}
}

func TestListingHelpText(t *testing.T) {
	var out terminalBuffer
	RunWithDispatcher([]string{"help"}, &out, &out, nil)
	for _, want := range append(listingFlags, core.ListingHelp) {
		if !strings.Contains(out.String(), want) {
			t.Errorf("top-level help lacks %q", want)
		}
	}
	out.Reset()
	if exit := runSkill([]string{"guide", "about"}, &out, &out); exit != 0 || !strings.Contains(out.String(), core.ListingHelp) {
		t.Fatalf("guide topic about: exit=%d %q", exit, out.String())
	}
	// The three printed examples are commands the listing step accepts.
	examples := regexp.MustCompile("`aira ([^`]*--tsv[^`]*)`").FindAllStringSubmatch(core.ListingHelp, -1)
	if len(examples) < 3 {
		t.Fatalf("found %d examples in %q", len(examples), core.ListingHelp)
	}
	for _, example := range examples {
		if _, _, claimed, err := listingRequest(strings.Fields(example[1])); !claimed || err != nil {
			t.Errorf("example %q: claimed=%v err=%v", example[1], claimed, err)
		}
	}
}
