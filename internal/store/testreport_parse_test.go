package store

import (
	"strings"
	"testing"

	"aira/internal/domain"
)

const completeGoJSON = `{"Action":"start","Package":"example/pkg"}
{"Action":"run","Package":"example/pkg","Test":"TestPass"}
{"Action":"pass","Package":"example/pkg","Test":"TestPass","Elapsed":0.001}
{"Action":"run","Package":"example/pkg","Test":"TestFail"}
{"Action":"fail","Package":"example/pkg","Test":"TestFail","Elapsed":0.002}
{"Action":"run","Package":"example/pkg","Test":"TestSkip"}
{"Action":"skip","Package":"example/pkg","Test":"TestSkip"}
{"Action":"fail","Package":"example/pkg"}
`

func TestParseGoTestJSONPackageFailureIsCompleteAndTruncation(t *testing.T) {
	parsed, err := parseGoTestJSON([]byte(completeGoJSON))
	if err != nil || !parsed.Complete {
		t.Fatalf("complete parse = %#v, %v", parsed, err)
	}
	if len(parsed.Results) != 3 || parsed.Results[0].Outcome != domain.OutcomePass || parsed.Results[1].Outcome != domain.OutcomeFail || parsed.Results[2].Outcome != domain.OutcomeSkip {
		t.Fatalf("results = %#v", parsed.Results)
	}
	truncated := strings.TrimSuffix(completeGoJSON, `{"Action":"fail","Package":"example/pkg"}
`)
	truncated = strings.TrimSuffix(truncated, "\n")
	parsed, err = parseGoTestJSON([]byte(truncated))
	if err != nil || parsed.Complete || len(parsed.Results) != 3 {
		t.Fatalf("truncated parse = %#v, %v; want stored incomplete", parsed, err)
	}
	bad := completeGoJSON + `{"Action":"bogus","Package":"example/pkg"}
`
	if _, err := parseGoTestJSON([]byte(bad)); ErrorCode(err) != "E_TESTREPORT_INVALID" {
		t.Fatalf("bad action error = %v", err)
	}
	if _, err := parseGoTestJSON([]byte("not json\n")); ErrorCode(err) != "E_TESTREPORT_INVALID" {
		t.Fatalf("bad line error = %v", err)
	}
}

func TestParseGoTestJSONCompileFailureIsIncomplete(t *testing.T) {
	data := `{"Action":"start","Package":"example/pkg"}
{"Action":"output","Package":"example/pkg","Output":"build failed"}
{"Action":"fail","Package":"example/pkg"}
`
	parsed, err := parseGoTestJSON([]byte(data))
	if err != nil || parsed.Complete || len(parsed.Results) != 0 {
		t.Fatalf("compile failure parse = %#v, %v; want incomplete with no results", parsed, err)
	}
}

func TestParseJUnitXMLNormalisesOutcomesAndClassname(t *testing.T) {
	data := `<testsuite tests="4"><testcase classname="pkg.A" name="Pass" time="0.5"/><testcase classname="pkg.A" name="Fail"><failure message="boom"/></testcase><testcase classname="pkg.A" name="Error"><error>bad</error></testcase><testcase classname="pkg.A" name="Skip"><skipped/></testcase></testsuite>`
	parsed, err := parseJUnitXML([]byte(data))
	if err != nil || !parsed.Complete || len(parsed.Results) != 4 {
		t.Fatalf("junit parse = %#v, %v", parsed, err)
	}
	if parsed.Results[0].Name != "pkg.A/Pass" || parsed.Results[1].Outcome != domain.OutcomeFail || parsed.Results[2].Outcome != domain.OutcomeError || parsed.Results[3].Outcome != domain.OutcomeSkip {
		t.Fatalf("junit results = %#v", parsed.Results)
	}
	if parsed.Results[0].DurationNS == nil || *parsed.Results[0].DurationNS != 500000000 {
		t.Fatalf("duration = %#v", parsed.Results[0].DurationNS)
	}
	incomplete, err := parseJUnitXML([]byte(`<testsuite tests="2"><testcase name="one"/></testsuite>`))
	if err != nil || incomplete.Complete {
		t.Fatalf("junit incomplete = %#v, %v", incomplete, err)
	}
	if _, err := parseJUnitXML([]byte(`<testsuite><testcase`)); ErrorCode(err) != "E_TESTREPORT_INVALID" {
		t.Fatalf("malformed junit error = %v", err)
	}
}

func TestParseJUnitClassnameIsPartOfTestIdentity(t *testing.T) {
	parsed, err := parseJUnitXML([]byte(`<testsuite tests="2"><testcase classname="pkg.one" name="Same"/><testcase classname="pkg.two" name="Same"><failure/></testcase></testsuite>`))
	if err != nil || len(parsed.Results) != 2 {
		t.Fatalf("parse = %#v, %v", parsed, err)
	}
	if parsed.Results[0].Name != "pkg.one/Same" || parsed.Results[1].Name != "pkg.two/Same" || parsed.Results[1].Outcome != domain.OutcomeFail {
		t.Fatalf("classname identity results = %#v", parsed.Results)
	}
}

func TestDecodeGoTestJSONEventsStrictRejections(t *testing.T) {
	cases := []struct {
		name string
		data []byte
	}{
		{
			name: "invalid UTF-8",
			data: []byte{0xff, 0xfe, '\n'},
		},
		{
			name: "blank line",
			data: []byte("{\"Action\":\"start\",\"Package\":\"example/pkg\"}\n\n{\"Action\":\"pass\",\"Package\":\"example/pkg\"}\n"),
		},
		{
			name: "unknown JSON field",
			data: []byte("{\"Action\":\"start\",\"Package\":\"example/pkg\",\"Unexpected\":true}\n"),
		},
		{
			name: "multiple JSON objects on one line",
			data: []byte("{\"Action\":\"start\",\"Package\":\"example/pkg\"}{\"Action\":\"pass\",\"Package\":\"example/pkg\"}\n"),
		},
		{
			name: "start event with non-empty Test",
			data: []byte("{\"Action\":\"start\",\"Package\":\"example/pkg\",\"Test\":\"TestFoo\"}\n"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events, err := DecodeGoTestJSONEvents(tc.data)
			if err == nil {
				t.Fatalf("DecodeGoTestJSONEvents(%s) succeeded with %+v, want error", tc.name, events)
			}
		})
	}
}
