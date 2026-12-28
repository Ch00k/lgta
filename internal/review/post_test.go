package review

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gitrepo"
	"github.com/Ch00k/lgta/internal/gittest"
)

// receivingForge keeps the review that is posted.
type receivingForge struct {
	talkingForge
	refusal error
	posted  forge.Review
}

func (f *receivingForge) Post(_ context.Context, _ forge.Change, review forge.Review) (string, error) {
	f.posted = review
	if f.refusal != nil {
		return "", f.refusal
	}

	return "https://example.com/2#review", nil
}

// TestPost reviews a pull request that already has a review and posts the result.
func TestPost(t *testing.T) {
	dir, head := newRepo(t)
	base := gittest.Run(t, dir, "", "rev-parse", "main")
	client := &receivingForge{talkingForge: talkingForge{threads: []forge.Thread{
		{ID: "s", Comments: []forge.Comment{
			{Own: true, Body: Marker{Head: base, Base: base, Round: 1, Result: resultDone, Findings: 1}.String()},
		}},
		{ID: "f", URL: "https://example.com/2#f", File: "numbers.txt", Line: 11, Comments: []forge.Comment{
			{Own: true, Body: findingMarker(1) + "\r\n\r\n**\\[MAJOR] Eleven is `11`**\r\n\r\nWrite it out."},
		}},
	}}}

	placed := defectAt(2, "Wrong digit")
	placed.File, placed.Suggestion = "numbers.txt", new("two")
	elsewhere := defectAt(6, "Six is `gone`")
	elsewhere.File = "missing.txt"

	reviewer := &scriptedAgent{output: output(t, placed, elsewhere)}
	p, _ := newPipeline(t, reviewer)
	p.Reviewers[0].Model = "sonnet"
	p.Judge.Model = "opus"

	change := forge.Change{HeadSHA: head, BaseSHA: base, BaseBranch: "main", CloneURL: serve(t, dir, "token")}

	report, err := p.ReviewChange(t.Context(), client, "token", change, Request{})
	if err != nil {
		t.Fatal(err)
	}

	if err := p.Post(t.Context(), client, change, report); err != nil {
		t.Fatal(err)
	}

	if report.ReviewURL != "https://example.com/2#review" {
		t.Errorf("got the address %q", report.ReviewURL)
	}

	want := forge.Review{
		HeadSHA:      head,
		MergeBaseSHA: base,
		Marker:       "<!-- lgta review head=" + head + " base=" + base + " round=2 result=done findings=2 open=1 -->",
		Summary: "**2 minor findings; 1 earlier finding still open**\n\n" +
			"Not on a line of the diff:\n\n- `missing.txt`, line 6\n\n" +
			"Still open from earlier reviews:\n\n- [`numbers.txt`, line 11](https://example.com/2#f): \\[MAJOR] Eleven is `11`\n\n" +
			"Not reviewed:\n\n- `api.gen` (`linguist-generated`)\n\n" +
			"Reviewed only what is new between `" + base[:8] + "` and `" + head[:8] + "`, with first (`sonnet`). " +
			"Findings checked by judge (`opus`).\n\n" +
			"If a finding is intended, a project member can reply with the reason, and later reviews leave it out.\n\n" +
			"Reviewed by [lgta](https://github.com/Ch00k/lgta).",
		Comments: []forge.ReviewComment{
			{
				Body:   "`missing.txt`, line 6:\n\n**\\[MINOR] Six is `gone`**\n\n" + elsewhere.Body,
				Marker: findingMarker(1), Footer: "<sub>Found by `first`</sub>",
			},
			{
				Place: &forge.Place{
					Path: "numbers.txt", OldPath: "numbers.txt", First: forge.Line{New: 2}, Last: forge.Line{New: 2},
				},
				Body:       "**\\[MINOR] Wrong digit**\n\n" + placed.Body,
				Suggestion: new("two"),
				Marker:     findingMarker(2), Footer: "<sub>Found by `first`</sub>",
			},
		},
	}

	client.posted.Log = nil // functions cannot be compared
	if !reflect.DeepEqual(client.posted, want) {
		t.Errorf("got\n%+v\nwant\n%+v", client.posted, want)
	}

	client.refusal = errors.New("no permission")
	report.ReviewURL = ""

	if err := p.Post(t.Context(), client, change, report); !errors.Is(err, client.refusal) || report.ReviewURL != "" {
		t.Errorf("after a refusal: got %v and the address %q", err, report.ReviewURL)
	}
}

// TestCommentPlace checks that lines keep both of their numbers, and which of them a renamed or deleted file has.
func TestCommentPlace(t *testing.T) {
	files := []gitrepo.File{
		{Path: "b.go", OldPath: "a.go", Hunks: []gitrepo.Hunk{
			{Lines: []gitrepo.Line{{Old: 1, New: 1}, {Old: 2}, {New: 2}, {Old: 3, New: 3}}},
			{Lines: []gitrepo.Line{{Old: 40, New: 41}, {New: 42}}},
		}},
		{Path: "gone.go", Hunks: []gitrepo.Hunk{{Lines: []gitrepo.Line{{Old: 1}, {Old: 2}}}}},
	}

	tests := map[string]struct {
		file       string
		side       agent.Side
		start, end int
		want       *forge.Place
	}{
		"added to unchanged": {"b.go", agent.SideNew, 2, 3, &forge.Place{
			Path: "b.go", OldPath: "a.go", First: forge.Line{New: 2}, Last: forge.Line{Old: 3, New: 3},
		}},
		"removed": {"b.go", agent.SideOld, 2, 2, &forge.Place{
			Path: "b.go", OldPath: "a.go", First: forge.Line{Old: 2}, Last: forge.Line{Old: 2},
		}},
		"second hunk": {"b.go", agent.SideNew, 41, 42, &forge.Place{
			Path: "b.go", OldPath: "a.go", First: forge.Line{Old: 40, New: 41}, Last: forge.Line{New: 42},
		}},
		"deleted file": {"gone.go", agent.SideOld, 1, 2, &forge.Place{
			Path: "gone.go", OldPath: "gone.go", First: forge.Line{Old: 1}, Last: forge.Line{Old: 2},
		}},
		"not shown":    {"b.go", agent.SideNew, 20, 20, nil},
		"another file": {"c.go", agent.SideNew, 1, 1, nil},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			finding := Finding{Finding: agent.Finding{
				File: test.file, Side: test.side, StartLine: test.start, EndLine: test.end,
			}}
			finding.Finding, finding.Placed = place(finding.Finding, files)

			if got := finding.commentPlace(files); !reflect.DeepEqual(got, test.want) {
				t.Errorf("got %+v, want %+v", got, test.want)
			}
		})
	}
}

// TestSummary checks the summaries of reviews that did not go as usual. They say who failed, not why, because an error
// can have details of the machine.
func TestSummary(t *testing.T) {
	finding := func(severity agent.Severity) Finding {
		return Finding{Finding: agent.Finding{File: "a.go", Severity: severity}, Placed: true}
	}
	claude := ReviewerReport{Name: "claude", Model: "opus", Parts: 1}

	var generated []LeftOut
	for i := range maxListed + 2 {
		generated = append(generated, LeftOut{File: fmt.Sprintf("%d.go", i), Reason: "linguist-generated"})
	}

	tests := map[string]struct {
		report Report
		want   []string // paragraphs
	}{
		"nothing to review": {
			Report{LeftOut: generated[:1]},
			[]string{
				"**Nothing to review**",
				"Not reviewed:",
				"- `0.go` (`linguist-generated`)",
				"Revision: `12345678`",
				signature,
			},
		},
		"rebase": {
			Report{Covers: CoversNothingNew, LeftOut: generated[:1], StillOpen: []OpenThread{{URL: "https://a/1"}}},
			[]string{
				"**Nothing new to review**",
				"`12345678` has nothing to review that `abcdefab` did not have.",
				signature,
			},
		},
		"push": {
			Report{Covers: CoversNew, Reviewers: []ReviewerReport{claude}},
			[]string{
				"**No findings**",
				"Reviewed only what is new between `abcdefab` and `12345678`, with claude (`opus`).",
				signature,
			},
		},
		"push with nothing but fixes": {
			Report{Covers: CoversNew, Judge: &JudgeReport{Name: "claude", Model: "opus"}},
			[]string{
				"**No findings**", "Nothing new to review between `abcdefab` and `12345678`. " +
					"Earlier findings checked by claude (`opus`).", signature,
			},
		},
		"everything again with nothing but fixes": {
			Report{Judge: &JudgeReport{Name: "claude", Model: "opus"}},
			[]string{
				"**No findings**",
				"Nothing to review at `12345678`. Earlier findings checked by claude (`opus`).",
				signature,
			},
		},
		"no findings": {
			Report{Reviewers: []ReviewerReport{claude}, BelowMinimum: 1},
			[]string{
				"**No findings**", "Not shown: 1 finding below the minimum severity.",
				"Reviewed `12345678` with claude (`opus`).", signature,
			},
		},
		"nothing new": {
			Report{
				Reviewers: []ReviewerReport{claude},
				StillOpen: []OpenThread{
					{URL: "https://a/1"},
					{URL: "https://a/2", File: "a.go"},
					{URL: "https://a/3", File: "a.go", Line: 4, BeforeChange: true},
				},
				EarlierChecked: true,
			},
			[]string{
				"**No new findings; 3 earlier findings still open**", "Still open from earlier reviews:",
				"- [comment](https://a/1)\n- [`a.go`](https://a/2)\n- [`a.go`, line 4 before the change](https://a/3)",
				"Reviewed `12345678` with claude (`opus`).", howToAnswer, signature,
			},
		},
		"fixed": {
			Report{
				Reviewers: []ReviewerReport{claude}, EarlierChecked: true,
				Fixed: []OpenThread{{URL: "https://a/1", File: "a.go", Line: 4, Title: "[CRITICAL] Injection"}},
			},
			[]string{
				"**No findings**",
				"Fixed or settled from earlier reviews:",
				"- [`a.go`, line 4](https://a/1): \\[CRITICAL] Injection",
				"Reviewed `12345678` with claude (`opus`).",
				signature,
			},
		},
		"last review": {
			Report{
				Reviewers: []ReviewerReport{claude}, Findings: []Finding{finding("minor")}, round: 1, maxRounds: 1,
			},
			[]string{
				"**1 minor finding**", "Reviewed `12345678` with claude (`opus`).", "This was the only review.",
				howToAnswerLast, signature,
			},
		},
		"nothing to review after the last review": {
			Report{LeftOut: generated[:1], round: 1, maxRounds: 1},
			[]string{
				"**Nothing to review**",
				"Not reviewed:",
				"- `0.go` (`linguist-generated`)",
				"Revision: `12345678`",
				signature,
			},
		},
		"rebase after the last review": {
			Report{Covers: CoversNothingNew, round: 1, maxRounds: 1},
			[]string{
				"**Nothing new to review**",
				"`12345678` has nothing to review that `abcdefab` did not have.",
				signature,
			},
		},
		"dropped because of a resolved thread": {
			Report{
				Reviewers: []ReviewerReport{claude},
				Dropped: []Dropped{
					{Finding: finding("major"), Kind: agent.DropAlreadyRaised, Thread: "https://a/1"},
					{Finding: finding("critical"), Kind: agent.DropAlreadyRaised, Thread: "https://a/1"},
					{Finding: finding("major"), Kind: agent.DropAlreadyRaised, Thread: "https://a/2"},
					{Finding: finding("minor"), Kind: agent.DropAlreadyRaised, Thread: "https://a/3"},
				},
				threads: []forge.Thread{
					{URL: "https://a/1", Resolved: true}, {URL: "https://a/2"}, {URL: "https://a/3", Resolved: true},
				},
				minSeverity: agent.SeverityMajor,
			},
			[]string{
				"**No new findings**",
				"Found again, but its thread is resolved:",
				"- [`a.go`](https://a/1): \\[MAJOR] ",
				"Reviewed `12345678` with claude (`opus`).", signature,
			},
		},
		"raised by others": {
			Report{Reviewers: []ReviewerReport{claude}, Dropped: []Dropped{{Kind: agent.DropAlreadyRaised}}},
			[]string{"**No new findings**", "Reviewed `12345678` with claude (`opus`).", signature},
		},
		"many files left out": {
			Report{
				Reviewers: []ReviewerReport{claude}, LeftOut: generated,
				Findings: []Finding{finding("critical"), finding("minor"), finding("minor")},
			},
			[]string{
				"**3 findings: 1 critical, 2 minor**", "Not reviewed:",
				"- `0.go` (`linguist-generated`)\n- `1.go` (`linguist-generated`)\n- `2.go` (`linguist-generated`)\n" +
					"- `3.go` (`linguist-generated`)\n- `4.go` (`linguist-generated`)\n- `5.go` (`linguist-generated`)\n" +
					"- `6.go` (`linguist-generated`)\n- `7.go` (`linguist-generated`)\n- `8.go` (`linguist-generated`)\n" +
					"- `9.go` (`linguist-generated`)\n- and 2 more",
				"Reviewed `12345678` with claude (`opus`).", howToAnswer, signature,
			},
		},
		"failures": {
			Report{
				Skipped: []Skipped{{Name: "codex", Reason: "secret"}},
				Reviewers: []ReviewerReport{
					claude,
					{Name: "one", Model: "a/b", Parts: 1, FailedParts: 1, Error: "secret"},
					{Name: "two", Model: "c", Parts: 3, FailedParts: 2, Error: "secret"},
					{Name: "three", Model: "d", Parts: 1, Error: "secret"},
				},
			},
			[]string{
				"**No findings**", "The reviewer codex was skipped.", "The reviewer one failed.",
				"The reviewer two failed on 2 of 3 parts of the change.", "Some findings of three may be missing.",
				"Reviewed `12345678` with claude (`opus`), two (`c`), three (`d`).", signature,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			test.report.HeadSHA = "1234567890"
			test.report.LastReview = &PastReview{HeadSHA: "abcdefabcdef"}

			if got, want := test.report.summary(), strings.Join(test.want, "\n\n"); got != want {
				t.Errorf("got\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// TestUncheckedComment checks that a finding that the judge forgot says so where it is posted.
func TestUncheckedComment(t *testing.T) {
	finding := unchecked([]Finding{{Finding: defectAt(3, "Wrong"), Reviewers: []string{"claude", "flash"}}})[0]
	finding.Side = agent.SideOld

	comment := finding.comment(1, nil)
	if comment.Footer != "<sub>Found by `claude`, `flash`, not checked by the judge</sub>" ||
		!strings.HasPrefix(comment.Body, "`"+finding.File+"`, line 3 before the change:\n\n**") {
		t.Errorf("got %+v", comment)
	}
}
