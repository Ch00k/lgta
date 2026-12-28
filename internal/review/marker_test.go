package review

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
)

// TestReadMarker reads the marker that a summary starts with, and refuses it wherever somebody else can have put it.
func TestReadMarker(t *testing.T) {
	marker := Marker{
		Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), Round: 2, Result: resultDone, Findings: 3,
	}

	line := "<!-- lgta review head=" + marker.Head + " base=" + marker.Base + " round=2 result=done findings=3 -->"
	if marker.String() != line {
		t.Errorf("got the marker %s", marker)
	}

	seen := marker
	seen.Seen = time.Date(2026, 12, 24, 12, 0, 0, 5_000_000, time.UTC)

	seenLine := strings.Replace(line, " -->", " seen=2026-12-24T12:00:00.005Z -->", 1)
	if seen.String() != seenLine {
		t.Errorf("got the marker %s", seen)
	}

	open := seen
	open.Open = 4

	openLine := strings.Replace(seenLine, " seen=", " open=4 seen=", 1)
	if open.String() != openLine {
		t.Errorf("got the marker %s", open)
	}

	own := func(body string) []forge.Comment { return []forge.Comment{{Own: true, Body: body}} }

	tests := map[string]struct {
		thread forge.Thread
		ok     bool
	}{
		"alone":               {forge.Thread{Comments: own(line)}, true},
		"with a summary":      {forge.Thread{Comments: own(line + "\n\n**No findings**")}, true},
		"with Windows lines":  {forge.Thread{Comments: own(line + "\r\n\r\n**No findings**")}, true},
		"of somebody else":    {forge.Thread{Comments: []forge.Comment{{Member: true, Body: line}}}, false},
		"on a file":           {forge.Thread{File: "a.go", Comments: own(line)}, false},
		"later in the text":   {forge.Thread{Comments: own("Look:\n" + line)}, false},
		"with more behind it": {forge.Thread{Comments: own(line + " <!-- x -->")}, false},
		"in a reply":          {forge.Thread{Comments: append(own("Look"), own(line)...)}, false},
		"of a finding":        {forge.Thread{Comments: own(findingMarker(1) + "\n\nText")}, false},
		"without comments":    {forge.Thread{}, false},
	}

	if got, ok := ReadMarker(forge.Thread{Comments: own(seenLine)}); !ok || got != seen {
		t.Errorf("got %+v, %v", got, ok)
	}

	if got, ok := ReadMarker(forge.Thread{Comments: own(openLine)}); !ok || got != open {
		t.Errorf("got %+v, %v", got, ok)
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := ReadMarker(test.thread)
			if ok != test.ok || ok && got != marker {
				t.Errorf("got %+v, %v", got, ok)
			}
		})
	}
}

// TestEarlierThreads picks the open findings and the last review from the threads of a change, whose rounds have
// started again.
func TestEarlierThreads(t *testing.T) {
	summary := func(round int) string {
		return Marker{Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), Round: round, Result: resultDone}.
			String() + "\n\n**No findings**"
	}
	threads := []forge.Thread{
		{ID: "open", File: "a.go", Comments: []forge.Comment{{Own: true, Body: findingMarker(1) + "\n\nA"}}},
		{ID: "resolved", Resolved: true, Comments: []forge.Comment{{Own: true, Body: findingMarker(1) + "\n\nB"}}},
		{ID: "copied", Comments: []forge.Comment{{Member: true, Body: findingMarker(1) + "\n\nC"}}},
		{ID: "talk", Comments: []forge.Comment{{Own: true, Body: "I would " + findingMarker(1)}}},
		{ID: "windows", Comments: []forge.Comment{{Own: true, Body: findingMarker(1) + "\r\n\r\nD"}}},
		{ID: "second", Comments: []forge.Comment{{Own: true, Body: summary(2)}}},
		{ID: "first again", URL: "https://example.com/again", Comments: []forge.Comment{{Own: true, Body: summary(1)}}},
		{ID: "forged", Comments: []forge.Comment{{Body: summary(9)}}},
	}

	if got := openFindings(threads); !slices.Equal(got, []string{"open", "windows"}) {
		t.Errorf("got the open findings %v", got)
	}

	if got := LastReview(threads); got == nil || got.marker.Round != 1 || got.URL != "https://example.com/again" {
		t.Errorf("got the last review %+v", got)
	}

	if got := LastReview(nil); got != nil {
		t.Errorf("without a review: got %+v", got)
	}
}

// TestHeadline checks that the severity stays plain text in Markdown, and that it is read back together with any title.
func TestHeadline(t *testing.T) {
	for _, title := range []string{
		"Wrong", "(https://a.example)", "[x] `y`", "a](https://a.example)", "[MINOR] twice", "**bold**: x",
	} {
		finding := Finding{
			Finding: agent.Finding{File: "a.go", Severity: agent.SeverityMajor, Title: title, Body: "B."},
		}
		text := finding.comment(1, nil).Body

		if want := "`a.go`:\n\n**\\[MAJOR] " + title + "**\n\nB."; text != want {
			t.Errorf("got %q, want %q", text, want)
		}

		got := readFinding(numberedFinding{number: 1, text: text}, forge.Thread{})
		if got.Severity != agent.SeverityMajor || got.Title != title || got.Body != "`a.go`:\n\nB." {
			t.Errorf("%s: got %+v", title, got)
		}

		if got := postedName(text); got != finding.name() {
			t.Errorf("%s: got the name %q", title, got)
		}
	}
}

// TestMarkerOutcome tells of a past review what its own outcome did: open findings of earlier reviews are not forgotten.
func TestMarkerOutcome(t *testing.T) {
	for want, marker := range map[string]Marker{
		"No findings":     {Round: 1},
		"No new findings": {Round: 2},
		"No new findings; 1 earlier finding still open": {Round: 2, Open: 1},
		"3 findings; 2 earlier findings still open":     {Round: 2, Findings: 3, Open: 2},
		"1 finding":             {Round: 1, Findings: 1},
		"Nothing new to review": {Round: 2, Result: resultNothingNew},
		"Nothing new to review; 1 earlier finding still open": {Round: 2, Open: 1, Result: resultNothingNew},
		"Nothing to review": {Round: 1, Result: resultNothing},
	} {
		if got := marker.Outcome(); got != want {
			t.Errorf("%+v: got %q, want %q", marker, got, want)
		}
	}
}

// TestMarkerWithoutFiles checks that a review of a change with nothing but files that are left out does not look like a
// clean one later.
func TestMarkerWithoutFiles(t *testing.T) {
	report := Report{LeftOut: []LeftOut{{File: "go.sum", Reason: "lock file"}}}

	if got, want := report.Marker().Outcome(), report.Outcome(); got != want || want != "Nothing to review" {
		t.Errorf("got %q, want %q", got, want)
	}
}
