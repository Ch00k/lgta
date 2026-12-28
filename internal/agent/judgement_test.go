package agent

import (
	"encoding/json/v2"
	"errors"
	"reflect"
	"strings"
	"testing"
)

var validKept = `{"ids":["F1","F2"],` + validFinding[1:]

// TestParseJudgement checks a complete answer.
func TestParseJudgement(t *testing.T) {
	judgement, problems, err := ParseJudgement([]byte(`{"kept":[` + validKept + `],
		"dropped":[{"id":"F3","reason":"R","kind":"already_raised","thread":"T1"}],
		"earlier":[{"thread":"T2","reason":"Gone.","state":"fixed"}]}`))
	if err != nil || len(problems) > 0 {
		t.Fatal(err, problems)
	}

	var finding Finding
	if err := json.Unmarshal([]byte(validFinding), &finding); err != nil {
		t.Fatal(err)
	}

	want := Judgement{
		Kept:    []KeptFinding{{IDs: []string{"F1", "F2"}, Finding: finding}},
		Dropped: []DroppedFinding{{ID: "F3", Reason: "R", Kind: DropAlreadyRaised, Thread: new("T1")}},
		Earlier: []EarlierFinding{{Thread: "T2", Reason: "Gone.", State: EarlierFixed}},
	}
	if !reflect.DeepEqual(judgement, want) {
		t.Errorf("got %+v", judgement)
	}
}

// TestParseJudgementRejects checks that an invalid entry is left out with a reason and does not cost the others.
func TestParseJudgementRejects(t *testing.T) {
	const drop = `{"id":"F3","reason":"R","kind":"disproved","thread":null}`

	broken := func(old, replacement string) string { return strings.Replace(drop, old, replacement, 1) }

	judgement, problems, err := ParseJudgement([]byte(`{
		"kept":[` + strings.Replace(validKept, `"B"`, `" "`, 1) + "," + validKept + `],
		"dropped":[` + strings.Join([]string{
		drop, broken(`"R"`, `" "`), broken("disproved", "boring"), broken("disproved", "already_raised"),
	}, ",") + `],
		"earlier":[{"thread":"T2","reason":"","state":"fixed"}]}`))
	if err != nil || len(judgement.Kept) != 1 || len(judgement.Dropped) != 1 || len(judgement.Earlier) != 0 {
		t.Errorf("got %+v, %v", judgement, err)
	}

	const want = `kept finding 1 of 2 is invalid: the body is empty; its title is "T"
dropped finding 2 of 4 is invalid: the reason is empty
dropped finding 3 of 4 is invalid: kind "boring" is not disproved, not_a_defect or already_raised
dropped finding 4 of 4 is invalid: the thread is missing
earlier finding 1 of 1 is invalid: the reason is empty`

	if got := errors.Join(problems...); got == nil || got.Error() != want {
		t.Errorf("got the problems\n%v", got)
	}

	for _, output := range []string{
		"", "[]", `{"findings":[]}`, `{"kept":[],"kept":[]}`,
		`{"kept":[],"dropped":[],"earlier":[` + strings.Repeat(" ", 4<<20) + "]}",
	} {
		if _, _, err := ParseJudgement([]byte(output)); err == nil {
			t.Errorf("%q is accepted", output)
		}
	}
}

// TestJudgementSchema checks that the schema asks for exactly what ParseJudgement reads.
func TestJudgementSchema(t *testing.T) {
	type object struct {
		Required   []string
		Properties map[string]struct {
			Items struct {
				Required   []string
				Properties map[string]any
			}
		}
	}

	var schema object
	if err := json.Unmarshal(JudgementSchema(), &schema, json.MatchCaseInsensitiveNames(true)); err != nil {
		t.Fatal(err)
	}

	for name, entry := range map[string]any{
		"kept": KeptFinding{}, "dropped": DroppedFinding{}, "earlier": EarlierFinding{},
	} {
		encoded, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}

		var fields map[string]any
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}

		items := schema.Properties[name].Items
		if len(items.Required) != len(fields) || len(items.Properties) != len(fields) {
			t.Errorf("%s has the fields %v, but the schema has %v", name, fields, items.Required)
		}

		for field := range fields {
			if _, ok := items.Properties[field]; !ok {
				t.Errorf("the schema of %s lacks %s", name, field)
			}
		}
	}
}

// TestUsagePlus checks that a missing price does not hide the others.
func TestUsagePlus(t *testing.T) {
	priced := Usage{InputTokens: 1, CacheReadTokens: 2, CacheWriteTokens: 3, OutputTokens: 4, CostUSD: new(0.5)}
	unpriced := Usage{InputTokens: 10}

	if sum := (Usage{}).Plus(priced).Plus(unpriced).Plus(priced); sum.InputTokens != 12 || sum.CacheReadTokens != 4 ||
		sum.CacheWriteTokens != 6 || sum.OutputTokens != 8 || *sum.CostUSD != 1 {
		t.Errorf("got %+v", sum)
	}

	if sum := unpriced.Plus(unpriced); sum.CostUSD != nil {
		t.Errorf("got the price %v", *sum.CostUSD)
	}
}
