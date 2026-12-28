package review

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
)

// TestPostedReviews reads two reviews, a push that had nothing to review, a finding in a summary, one that somebody
// rewrote, and those of a review whose summary is missing. The comments of a review go up in any order.
func TestPostedReviews(t *testing.T) {
	start := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	own := func(id string, after time.Duration, body string) forge.Thread {
		return forge.Thread{ID: id, Comments: []forge.Comment{{Own: true, Body: body, CreatedAt: start.Add(after)}}}
	}
	summary := func(id string, after time.Duration, head string, round int, result string, findings int) forge.Thread {
		marker := Marker{
			Head: strings.Repeat(head, 40), Base: strings.Repeat("f", 40), Round: round, Result: result,
			Findings: findings,
		}

		return own(id, after, marker.String()+"\r\n\r\n**Summary "+id+"**\r\n\r\nMore.")
	}
	finding := Finding{
		Finding: agent.Finding{
			File:      "a.go",
			StartLine: 3, EndLine: 3,
			Severity: agent.SeverityMajor,
			Title:    "Wrong",
			Body:     "Since B.",
		},
		Reviewers: []string{"claude", "pi"},
		Unchecked: true,
	}
	comment := finding.comment(2, nil)
	body := strings.Join([]string{comment.Marker, comment.Body, "```suggestion\nx\n```", comment.Footer}, "\n\n")

	elsewhere := Finding{
		Finding: agent.Finding{
			File:      "b.go",
			StartLine: 7,
			EndLine:   8,
			Severity:  agent.SeverityMinor,
			Title:     "Far <b>away</b>",
			Body:      "Look.",
		},
		Reviewers: []string{"pi"},
	}
	moved := elsewhere.comment(3, nil)
	inSummary := summary("second", time.Hour, "b", 2, resultDone, 3)
	inSummary.Comments[0].Body += "\r\n\r\n---\r\n\r\n" + forge.Join(moved.Marker, moved.Body, moved.Footer)

	threads := []forge.Thread{
		own("rewritten", 0, findingMarker(1)+"\n\nNever mind."),
		summary("first", time.Second, "a", 1, resultDone, 1),
		own("reply", time.Minute, "I fixed it."),
		{ID: "copied", Comments: []forge.Comment{{Body: findingMarker(1), CreatedAt: start.Add(time.Hour)}}},
		own("lost one", time.Hour-time.Minute, findingMarker(1)+"\n\nL"),
		own("lost four", time.Hour-time.Minute, findingMarker(4)+"\n\nL"),
		inSummary,
		own("two", time.Hour+3*time.Second, strings.ReplaceAll(body, "Wrong", "Wr"+forge.Invisible+"ong")),
		own("one", time.Hour+4*time.Second, findingMarker(1)+"\n\n"+finding.headline()+"\n\nB"),
		summary("nothing new", 2*time.Hour, "c", 2, resultNothingNew, 3),
	}

	reviews, loose := PostedReviews(threads)
	if len(reviews) != 2 {
		t.Fatalf("got %d reviews: %+v", len(reviews), reviews)
	}

	ids := func(review PostedReview) []string {
		ids := []string{review.Thread.ID}
		for _, finding := range review.Findings {
			ids = append(ids, finding.Thread.ID)
		}

		return ids
	}
	if first, second := ids(reviews[0]), ids(reviews[1]); !slices.Equal(first, []string{"first", "rewritten"}) ||
		!slices.Equal(second, []string{"second", "one", "two", "second"}) {
		t.Errorf("got the threads %v and %v", first, second)
	}

	second := reviews[1]
	if second.Marker.Head != strings.Repeat("c", 40) || second.Marker.Round != 2 ||
		second.Summary() != "**Summary second**\n\nMore." || !second.Posted().Equal(start.Add(time.Hour)) {
		t.Errorf("got the review %+v", second)
	}

	got := second.Findings[1]
	if got.Number != 2 || got.Severity != agent.SeverityMajor || got.Title != "Wrong" ||
		got.Body != "`a.go`, line 3:\n\nSince B.\n\n```suggestion\nx\n```" ||
		!slices.Equal(got.Reviewers, finding.Reviewers) || !got.Unchecked {
		t.Errorf("got the finding %+v", got)
	}

	if got := second.Findings[2]; !got.InSummary || got.Number != 3 || got.Severity != agent.SeverityMinor ||
		got.Title != "Far <b>away</b>" || got.Body != "`b.go`, lines 7 to 8:\n\nLook." ||
		!slices.Equal(got.Reviewers, elsewhere.Reviewers) || second.Findings[1].InSummary {
		t.Errorf("got the finding in the summary %+v", got)
	}

	if got := reviews[0].Findings[0]; got.Severity != "" || got.Title != "" || got.Body != "Never mind." ||
		got.Unchecked {
		t.Errorf("got the rewritten finding %+v", got)
	}

	if len(loose) != 2 || loose[0].Thread.ID != "lost one" || loose[1].Thread.ID != "lost four" {
		t.Errorf("got the loose findings %+v", loose)
	}

	if reviews, loose := PostedReviews(threads[2:5]); reviews != nil || len(loose) != 1 {
		t.Errorf("without a summary: got %+v and %+v", reviews, loose)
	}
}

// TestPostedReviewsAgain tells a review on request, after which the rounds start again, from a summary that nothing was
// new, although both have the round and the number of findings of the review before.
func TestPostedReviewsAgain(t *testing.T) {
	c := newReviewedChange(t)
	c.mustReview(Request{MaxRounds: 1}, CoversEverything, "round=1 result=done findings=0", 1, 0)

	c.commit(map[string]string{"new file.txt": "newer\n"})
	c.mustReview(Request{MaxRounds: 1, Again: true}, CoversNew, "round=1 result=done findings=0", 2, 0)

	c.rebase(map[string]string{"other.txt": "other\n"})
	c.mustReview(Request{MaxRounds: 1}, CoversNothingNew, "round=1 result=nothing_new findings=0", 2, 0)

	reviews, _ := PostedReviews(c.forge.threads)
	if len(reviews) != 2 || reviews[1].Thread.ID != "t2" || reviews[1].Marker.Head != c.git("rev-parse", "work") {
		t.Errorf("got the reviews %+v", reviews)
	}
}

// TestSettled reads from a posted summary which earlier findings the review found fixed or open. GitHub gets an address
// with an encoded digit, and GitLab one with a port. The findings in a summary share one address.
func TestSettled(t *testing.T) {
	summary := (&Report{
		Reviewers: []ReviewerReport{{Name: "claude", Parts: 1}}, EarlierChecked: true,
		StillOpen: []OpenThread{
			{URL: "https://a/pull/%37#open", File: "a.go", Line: 3, Title: "[MAJOR] One"},
			{URL: "https://a/pull/7#summary", Title: "[MINOR] Two"},
			{URL: "https://a/pull/7#both"},
		},
		Fixed: []OpenThread{
			{URL: "https://a/pull/7#bracket", File: "app/[id]/page.tsx", Line: 4, Title: "[MAJOR] Zero"},
			{URL: "https://a/pull/7#other", File: "back`tick", Title: "[MAJOR] Zero"},
			{URL: "https://a:443/pull/7#fixed"},
			{URL: "https://a/pull/7#summary", Title: "[MINOR] [Three](a) b"},
			{URL: "https://a/pull/7#both"},
			{URL: "https://a/pull/7#x", File: "](https://a/pull/7#named)", Title: "[MAJOR] Four"},
		},
	}).summary()
	posted := PostedReview{Thread: forge.Thread{Comments: []forge.Comment{{
		Body: strings.ReplaceAll("marker\n\n"+summary, "\n", "\r\n"),
	}}}}

	tests := map[string]struct {
		id, title string
		inSummary bool
		want      *bool
	}{
		"open":                  {id: "open", want: new(false)},
		"fixed":                 {id: "fixed", want: new(true)},
		"brackets in the name":  {id: "bracket", want: new(true)},
		"open in a summary":     {id: "summary", title: "Two", inSummary: true, want: new(false)},
		"fixed in a summary":    {id: "summary", title: "[Three](a) b", inSummary: true, want: new(true)},
		"unknown in a summary":  {id: "summary", title: "Five", inSummary: true},
		"unknown":               {id: "other"},
		"in both lists":         {id: "both"},
		"in the name of a file": {id: "named"},
	}

	for name, test := range tests {
		got := posted.Settled(PostedFinding{
			Severity: agent.SeverityMinor, Title: test.title, InSummary: test.inSummary,
			Thread: forge.Thread{URL: "https://a/pull/7#" + test.id},
		})
		if (got == nil) != (test.want == nil) || got != nil && *got != *test.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}
