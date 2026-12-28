package agent

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const validFinding = `{"file":"a/b.go","start_line":3,"end_line":4,"side":"new","severity":"major",` +
	`"title":"T","body":"B","suggestion":null}`

// schemaNode is the part of JSON schema that the findings schema uses.
type schemaNode struct {
	Type                 any                   `json:"type"`
	Description          string                `json:"description"`
	AdditionalProperties *bool                 `json:"additionalProperties"`
	Required             []string              `json:"required"`
	Properties           map[string]schemaNode `json:"properties"`
	Items                *schemaNode           `json:"items"`
	Enum                 []string              `json:"enum"`
}

// TestFindingsSchemaIsStrict checks what both Claude Code and Codex demand of a schema: objects list every property as
// required and allow no others. Decoding fails on keywords outside schemaNode, such as minimum, which not both support.
func TestFindingsSchemaIsStrict(t *testing.T) {
	var root schemaNode
	if err := json.Unmarshal(FindingsSchema(), &root, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}

	var check func(path string, node schemaNode)

	check = func(path string, node schemaNode) {
		if node.Items != nil {
			check(path+"[]", *node.Items)
		}

		if node.Type != "object" {
			return
		}

		if node.AdditionalProperties == nil || *node.AdditionalProperties {
			t.Errorf("%s allows additional properties", path)
		}

		properties := slices.Sorted(maps.Keys(node.Properties))
		if required := slices.Sorted(slices.Values(node.Required)); !slices.Equal(required, properties) {
			t.Errorf("%s requires %v but has %v", path, required, properties)
		}

		for name, property := range node.Properties {
			check(path+"."+name, property)
		}
	}

	check("root", root)
}

// TestFindingsSchemaMatchesFinding checks that the schema asks for exactly the fields and values that Finding has.
func TestFindingsSchemaMatchesFinding(t *testing.T) {
	var root schemaNode
	if err := json.Unmarshal(FindingsSchema(), &root); err != nil {
		t.Fatal(err)
	}

	item := root.Properties["findings"].Items

	var fields []string
	for field := range reflect.TypeFor[Finding]().Fields() {
		fields = append(fields, field.Tag.Get("json"))
	}

	if !slices.Equal(item.Required, fields) {
		t.Errorf("the schema has %v, Finding has %v", item.Required, fields)
	}

	var severities []string
	for _, severity := range Severities {
		severities = append(severities, string(severity))
	}

	if got := item.Properties["severity"].Enum; !slices.Equal(got, severities) {
		t.Errorf("the schema has severities %v, the code has %v", got, severities)
	}

	if got := item.Properties["side"].Enum; !slices.Equal(got, []string{string(SideNew), string(SideOld)}) {
		t.Errorf("the schema has sides %v", got)
	}
}

// TestParseFindings checks that every field arrives, and that no findings is a valid answer.
func TestParseFindings(t *testing.T) {
	findings, err := ParseFindings([]byte(`{"findings":[` + strings.Replace(validFinding, "null", `""`, 1) + `]}`))
	if err != nil {
		t.Fatal(err)
	}

	empty := ""
	want := []Finding{{
		File: "a/b.go", StartLine: 3, EndLine: 4, Side: SideNew, Severity: SeverityMajor,
		Title: "T", Body: "B", Suggestion: &empty,
	}}

	if !reflect.DeepEqual(findings, want) {
		t.Errorf("got %+v, want %+v", findings, want)
	}

	if findings, err := ParseFindings([]byte(`{"findings":[]}`)); err != nil || len(findings) != 0 {
		t.Errorf("no findings: got %v and error %v", findings, err)
	}
}

// TestParseFindingsTidies checks the mistakes that are corrected instead of losing the finding: a title of several
// lines, a suggestion for deleted lines, an escape that is half a character, and the path of the file in the container.
func TestParseFindingsTidies(t *testing.T) {
	raw := strings.NewReplacer(`"T"`, `" One\n two "`, `"B"`, `"a \ud800 b"`, `"new"`, `"old"`, "null", `"x"`,
		`"a/b.go"`, `"/checkout/a/b.go"`).
		Replace(validFinding)

	findings, err := ParseFindings([]byte(`{"findings":[` + raw + `]}`))
	if err != nil {
		t.Fatal(err)
	}

	if findings[0].File != "a/b.go" {
		t.Errorf("got file %q", findings[0].File)
	}

	if findings[0].Body != "a \uFFFD b" {
		t.Errorf("got body %q", findings[0].Body)
	}

	if findings[0].Title != "One two" || findings[0].Suggestion != nil {
		t.Errorf("got title %q and suggestion %v", findings[0].Title, findings[0].Suggestion)
	}
}

// TestParseFindingsRepairsPlaces checks that a finding with a wrong path or wrong lines is kept with the most likely ones,
// and that its suggestion goes when nobody knows which lines it is for.
func TestParseFindingsRepairsPlaces(t *testing.T) {
	tests := []struct {
		file        string
		start, end  int
		first, last int
		suggests    bool
	}{
		{"a/b.go", 3, 4, 3, 4, true},
		{"./a/b.go", 3, 4, 3, 4, true},
		{"a//c/../b.go", 3, 4, 3, 4, true},
		{"/checkout/./a/b.go", 3, 4, 3, 4, true},
		{"a/b.go", 12, 2, 2, 12, false},
		{"a/b.go", 0, 0, 0, 0, false},
		{"a/b.go", 7, 0, 7, 7, false},
		{"a/b.go", 0, 7, 7, 7, false},
		{"a/b.go", -1, 7, 7, 7, false},
		{"a/b.go", -2, -1, 0, 0, false},
	}

	for _, test := range tests {
		raw := strings.NewReplacer(`"a/b.go"`, strconv.Quote(test.file), `"start_line":3`,
			fmt.Sprintf(`"start_line":%d`, test.start), `"end_line":4`, fmt.Sprintf(`"end_line":%d`, test.end),
			"null", `"x"`).Replace(validFinding)

		findings, err := ParseFindings([]byte(`{"findings":[` + raw + `]}`))
		if err != nil {
			t.Errorf("%+v: %v", test, err)
			continue
		}

		got := findings[0]
		if got.File != "a/b.go" || got.StartLine != test.first || got.EndLine != test.last ||
			(got.Suggestion != nil) != test.suggests {
			t.Errorf("%+v: got %+v", test, got)
		}
	}
}

// TestParseFindingsShortens checks that a text of a model cannot fill a whole page, and that no suggestion is cut.
func TestParseFindingsShortens(t *testing.T) {
	long := strings.Repeat("\u00e9", 8001)
	raw := strings.NewReplacer(`"T"`, `"`+long+`"`, `"B"`, `"`+long+`"`, "null", `"`+long+`"`).Replace(validFinding)

	findings, err := ParseFindings([]byte(`{"findings":[` + raw + `]}`))
	if err != nil {
		t.Fatal(err)
	}

	title, body := []rune(findings[0].Title), []rune(findings[0].Body)
	if len(title) != 300 || len(body) != 8000 || !strings.HasSuffix(string(body), "\u00e9...") {
		t.Errorf("got a title of %d characters and a body of %d", len(title), len(body))
	}

	if findings[0].Suggestion != nil {
		t.Error("the suggestion is there")
	}
}

// TestParseFindingsRejects breaks one field at a time in the second of three findings. That one is reported by its
// position, and the others are kept.
func TestParseFindingsRejects(t *testing.T) {
	tests := []struct{ old, replacement, err string }{
		{`"a/b.go"`, `"/inputs/a.go"`, "not a path relative"},
		{`"a/b.go"`, `"../a.go"`, "not a path relative"},
		{`"a/b.go"`, `""`, "not a path relative"},
		{`"a/b.go"`, `"./.."`, "not a path relative"},
		{`"file":"a/b.go",`, ``, "not a path relative"},
		{`"start_line":3`, `"start_line":"3"`, "start_line"},
		{`"new"`, `"both"`, "neither new nor old"},
		{`"major"`, `"blocker"`, "not critical, major or minor"},
		{`"T"`, `" "`, "the title is empty"},
		{`"B"`, `""`, "the body is empty"},
		{`"suggestion"`, `"proposal"`, "proposal"},
		{`"title":"T"`, `"title":"T","title":"U"`, "duplicate"},
	}

	for _, test := range tests {
		t.Run(test.replacement, func(t *testing.T) {
			broken := strings.Replace(validFinding, test.old, test.replacement, 1)

			findings, err := ParseFindings(
				[]byte(`{"findings":[` + validFinding + "," + broken + "," + validFinding + `]}`))
			if err == nil || !strings.Contains(err.Error(), "finding 2 of 3") ||
				!strings.Contains(err.Error(), test.err) {
				t.Errorf("got error %v, want one about finding 2 of 3 with %q", err, test.err)
			}

			if len(findings) != 2 {
				t.Errorf("got %d findings, want the 2 valid ones", len(findings))
			}
		})
	}
}

// TestParseFindingsNamesRejected checks that the error names a finding that is lost, so that somebody can look for it.
func TestParseFindingsNamesRejected(t *testing.T) {
	raw := strings.NewReplacer(`"a/b.go"`, `"/inputs/patches/001-b.go.patch"`, `"T"`, `"The first page is empty"`).
		Replace(validFinding)

	_, err := ParseFindings([]byte(`{"findings":[` + raw + `]}`))
	if err == nil || !strings.HasSuffix(err.Error(), `; its title is "The first page is empty"`) {
		t.Errorf("got %v", err)
	}
}

// TestParseFindingsRejectsOtherOutput checks that output of another shape is an error and not an empty review.
func TestParseFindingsRejectsOtherOutput(t *testing.T) {
	for _, output := range []string{
		"", "null", "{}", "[]", `{"findings":null}`, `{"findings":{}}`, `{"findings":[],"note":"x"}`,
		`{"findings":[` + validFinding + `],"findings":[]}`, `{"findings":[],"findings":[` + validFinding + `]}`,
		`{"findings":[]} and more`, "```json\n{\"findings\":[]}\n```",
	} {
		if findings, err := ParseFindings([]byte(output)); err == nil || findings != nil {
			t.Errorf("%q: got %v and error %v", output, findings, err)
		}
	}
}

// TestParseFindingsLimits checks that an output that is made to fill the memory gives a short error, and that the valid
// findings in it still count. The largest answer that a model can write is read.
func TestParseFindingsLimits(t *testing.T) {
	list := func(entries string) string { return `{"findings":[` + entries + `]}` }

	tests := map[string]struct {
		output string
		found  int
		want   string // the error
	}{
		"many entries": {
			list(validFinding + strings.Repeat(",0", 400_000)), 1, "\n399990 more of the 400001 findings are invalid",
		},
		"long side": {
			list(
				strings.Replace(validFinding, `"new"`, `"`+strings.Repeat("x", 2<<20)+`"`, 1),
			),
			0,
			`is invalid: side "xxx`,
		},
		"long name": {`{"` + strings.Repeat("x", 2<<20) + `":0}`, 0, "does not follow the findings schema: "},
		"too large": {
			list(strings.Repeat(" ", 4<<20)),
			0,
			"does not follow the findings schema: it has more than 4 MB",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			findings, err := ParseFindings([]byte(test.output))
			if err == nil || !strings.Contains(err.Error(), test.want) || len(err.Error()) > 5000 {
				t.Errorf("got the error %s", Excerpt(fmt.Sprint(err)))
			}

			if len(findings) != test.found {
				t.Errorf("got %d findings", len(findings))
			}
		})
	}

	large := strings.TrimPrefix(
		strings.Repeat(","+strings.Replace(validFinding, `"B"`, `"`+strings.Repeat("b", 8000)+`"`, 1), 250),
		",",
	)
	if findings, err := ParseFindings([]byte(list(large))); err != nil || len(findings) != 250 {
		t.Errorf("%d bytes: got %d findings and the error %v", len(large), len(findings), err)
	}
}

// TestSeverityAtLeast checks the order of the severities.
func TestSeverityAtLeast(t *testing.T) {
	if !SeverityCritical.AtLeast(SeverityMajor) || !SeverityMajor.AtLeast(SeverityMajor) ||
		SeverityMinor.AtLeast(SeverityMajor) {
		t.Error("the severities are not ordered critical, major, minor")
	}
}
