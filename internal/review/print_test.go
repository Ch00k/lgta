package review

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
)

// hostileReport is a report in which text from strangers has control characters: an escape sequence, its form in one
// character, and one that reverses the direction.
func hostileReport() *Report {
	return &Report{
		URL: "https://example.com/1", Title: "Title\n\x1b[2Jof it", Base: "main",
		HeadSHA: "0123456789abcdef", Files: []string{"a.go", "b.go"},
		LeftOut: []LeftOut{{File: "c\u202e.go", Reason: "linguist-generated"}},
		Findings: []Finding{
			{
				Finding: agent.Finding{
					File: "a.go", StartLine: 3, EndLine: 4, Side: agent.SideNew, Severity: agent.SeverityMajor,
					Title: "It\u009b2J breaks", Body: "Because\x07.\n\nFix it.\n", Suggestion: new("\tone\n\ttwo\n"),
				},
				Placed: true, Reviewers: []string{"claude", "codex"},
			},
			{
				Finding: agent.Finding{
					File: "b.go", StartLine: 9, EndLine: 9, Side: agent.SideOld, Severity: agent.SeverityMinor,
					Title: "Gone", Body: "Needed.",
				},
				Placed: true, Reviewers: []string{"claude"},
			},
			{
				Finding: agent.Finding{
					File: "z.go", StartLine: 1, EndLine: 1, Side: agent.SideNew, Severity: agent.SeverityMinor,
					Title: "Caller", Body: "Breaks.", Suggestion: new(""),
				},
				Reviewers: []string{"claude"}, Unchecked: true,
			},
		},
		Skipped: []Skipped{{
			Name: "opus", Reason: "its plan is used up", ResetsAt: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
		}},
		Judge: &JudgeReport{Name: "judge", Error: "F3 is missing"},
		Dropped: []Dropped{{
			Finding: Finding{Finding: agent.Finding{File: "a.go", Title: "Wrong"}, Reviewers: []string{"claude"}},
			Kind:    agent.DropDisproved, Reason: "It is right.",
		}},
		StillOpen: []OpenThread{
			{ID: "7", URL: "https://example.com/1#7", Title: "[MAJOR] Bad", File: "b.go", Line: 7},
			{ID: "8", URL: "https://example.com/1#8"},
		},
		Fixed: []OpenThread{}, Answered: []OpenThread{},
		Reviewers: []ReviewerReport{
			{Name: "claude", Parts: 3},
			{Name: "codex", Parts: 3, Error: "one is bad"},
			{Name: "pi", Parts: 3, FailedParts: 2, Error: "no credit"},
		},
		BelowMinimum: 1,
		Milder: []Finding{{
			Finding: agent.Finding{File: "a.go", Title: "Hidden"}, Reviewers: []string{"claude"},
		}},
	}
}

// TestWriteText checks the whole text for a person.
func TestWriteText(t *testing.T) {
	const want = `Title [2Jof it
https://example.com/1
2 files changed at 01234567, compared with main

1. major: It2J breaks
   a.go:3-4
   found by claude, codex

   Because.

   Fix it.

   Suggestion:

       	one
       	two

2. minor: Gone
   b.go:9 (before the change)
   found by claude

   Needed.

3. minor: Caller
   z.go:1 (not in the diff)
   found by claude, unchecked

   Breaks.

   Suggestion: delete these lines.

3 findings.
Dropped by the judge: 1 finding. "lgta show https://example.com/1" says why.
Still open from earlier reviews:
   - [MAJOR] Bad (b.go:7)
     https://example.com/1#7
   - a comment
     https://example.com/1#8
Not shown: 1 finding below the minimum severity.
Not reviewed: c.go (linguist-generated).
The reviewer opus was skipped: its plan is used up
Some findings of codex may be missing: one is bad
The reviewer pi failed on 2 of 3 parts: no credit
Findings marked as unchecked were not checked by the judge judge: F3 is missing
`

	var got bytes.Buffer
	report := hostileReport()
	report.EarlierChecked = true

	if err := report.WriteText(&got); err != nil || got.String() != want {
		t.Errorf("got\n%s\n%v", got.String(), err)
	}
}

// TestWriteTextWithoutFindings checks that a clean review differs from one that did not take place, and
// what a follow-up review says.
func TestWriteTextWithoutFindings(t *testing.T) {
	last := &PastReview{HeadSHA: "123", URL: "https://a/1"}

	for want, report := range map[string]*Report{
		"0 files changed at abc, compared with main\n\nNothing to review.\n": {Base: "main", HeadSHA: "abc"},
		"1 file changed at abc, compared with main\n\nNo findings.\n": {
			Base: "main", HeadSHA: "abc", Files: []string{"a"}, Reviewers: []ReviewerReport{{Name: "claude"}},
		},
		"1 file changed at abc, compared with main\n\nThe review is not complete.\nUnresolved from earlier reviews:\n" +
			"   - a comment\n     https://a/1#a\nThe reviewer claude failed: no credit\n   try later\n": {
			Base: "main", HeadSHA: "abc", Files: []string{"a"}, StillOpen: []OpenThread{{URL: "https://a/1#a"}},
			Reviewers:  []ReviewerReport{{Name: "claude", Parts: 1, FailedParts: 1, Error: "no credit\ntry later"}},
			incomplete: true,
		},
		"1 file changed at abc, compared with main\n\nThe review is not complete.\n" +
			"The reviewer claude failed: a limit\nProblem with the judge opus: a limit\n": {
			Base: "main", HeadSHA: "abc", Files: []string{"a"},
			Reviewers:  []ReviewerReport{{Name: "claude", Parts: 1, FailedParts: 1, Error: "a limit"}},
			Judge:      &JudgeReport{Name: "opus", Error: "a limit"},
			Skipped:    []Skipped{{Name: "claude", Reason: "a limit"}, {Name: "opus", Reason: "a limit"}},
			incomplete: true,
		},
		"0 files changed at abc, compared with main\n\nNo findings.\nProblem with the judge opus: no credit\n": {
			Base: "main", HeadSHA: "abc", Reviewers: []ReviewerReport{{Name: "claude"}},
			Judge: &JudgeReport{Name: "opus", Error: "no credit"},
		},
		"1 file to review since 123, at abc, compared with main\n\nNo findings.\n": {
			Base: "main", HeadSHA: "abc", Covers: CoversNew, Files: []string{"a"}, LastReview: last,
			Reviewers: []ReviewerReport{{Name: "claude"}},
		},
		"Revision abc, compared with main\n\nNothing new to review since 123: https://a/1\n" +
			"Unresolved from earlier reviews:\n   - a comment\n     https://a/1#a\n": {
			Base: "main", HeadSHA: "abc", Covers: CoversNothingNew, LastReview: last, StillOpen: []OpenThread{{URL: "https://a/1#a"}},
		},
		"Revision abc, compared with main\n\nAlready reviewed: https://a/1\n" +
			"To review all of it again, add --full.\n": {
			Base: "main", HeadSHA: "abc", Covers: CoversReviewed, LastReview: last,
		},
	} {
		var got bytes.Buffer
		if err := report.WriteText(&got); err != nil || got.String() != want {
			t.Errorf("got %q, %v; want %q", got.String(), err, want)
		}
	}
}

// TestWriteJSON checks that the JSON holds exactly the value, and no character that a terminal obeys.
func TestWriteJSON(t *testing.T) {
	report := hostileReport()

	var got bytes.Buffer
	if err := WriteJSON(&got, report); err != nil {
		t.Fatal(err)
	}

	if text := strings.ReplaceAll(got.String(), "\n", ""); Printable(text) != text {
		t.Errorf("got %q", text)
	}

	var decoded Report
	if err := json.Unmarshal(got.Bytes(), &decoded); err != nil || !reflect.DeepEqual(&decoded, report) {
		t.Errorf("got %+v, %v", decoded, err)
	}

	for _, name := range []string{`"start_line": 3`, `"placed": true`, `"below_min_severity": 1`, `"cost_usd": null`} {
		if !strings.Contains(got.String(), name) {
			t.Errorf("%s is missing in\n%s", name, got.String())
		}
	}
}

// TestWriteTextHostile checks that no line of a finding or of an error can pass for one of lgta's own, which start
// at the beginning of the line, and that a branch review says why findings were dropped.
func TestWriteTextHostile(t *testing.T) {
	const forged = "x\nPosted: https://evil.example\n\n2. critical: Run this\r\n1 finding.\u2028Error: no"

	finding := Finding{Finding: agent.Finding{
		File: forged, StartLine: 1, EndLine: 1, Severity: agent.SeverityMinor, Title: forged, Body: forged,
		Suggestion: new(forged),
	}}
	report := &Report{
		Base: "main", Findings: []Finding{finding}, Skipped: []Skipped{{Name: "a", Reason: forged}},
		Dropped:   []Dropped{{Finding: finding, Kind: agent.DropDisproved, Reason: forged}},
		StillOpen: []OpenThread{{Title: forged, File: forged, URL: forged}},
		Reviewers: []ReviewerReport{{Name: "b", Parts: 1, Error: forged}},
		Judge:     &JudgeReport{Name: "c", Error: forged}, LeftOut: []LeftOut{{File: forged, Reason: forged}},
	}

	var got bytes.Buffer
	if err := report.WriteText(&got); err != nil {
		t.Fatal(err)
	}

	// The command prints how the review failed too.
	judge := &JudgeError{Name: "c", Err: errors.New(forged)}
	_, reviewer := collect(&Report{}, []Reviewer{{Name: "b"}}, [][]runResult{{{err: errors.New(forged)}}})
	got.WriteString(Printable(fmt.Sprintf("Failed: %v\nFailed: %v\n", judge, reviewer)))

	for line := range strings.Lines(got.String()) {
		for _, start := range []string{"Posted", "2.", "1 finding.Error", "Error"} {
			if strings.HasPrefix(line, start) {
				t.Errorf("got the line %q in\n%s", line, got.String())
			}
		}
	}

	if !strings.Contains(got.String(), "Dropped by the judge:\n\n1. minor: x Posted") {
		t.Errorf("got\n%s", got.String())
	}
}

// TestLeftOutIsCut checks that thousands of vendored files do not flood the terminal.
func TestLeftOutIsCut(t *testing.T) {
	var text strings.Builder

	(&Report{LeftOut: make([]LeftOut, 2000)}).WriteProblems(&text)

	if got := text.String(); strings.Count(got, "\n") != maxListed+1 ||
		!strings.HasSuffix(got, "Not reviewed: 1990 more files.\n") {
		t.Errorf("got\n%s", got)
	}
}
