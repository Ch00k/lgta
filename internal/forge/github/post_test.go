package github

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Ch00k/lgta/internal/forge"
)

const (
	reviewPath  = "/api/v3/repos/octo/app/pulls/7/reviews"
	commentPath = "/api/v3/repos/octo/app/issues/7/comments"

	posted = `{"html_url": "https://github.com/octo/app/pull/7#posted"}`
	lost   = `{"message": "Server Error"}`

	// How GitHub refused requests in the sandbox.
	refusedLine = `{"message": "Unprocessable Entity", "errors": ["Line could not be resolved"], "status": "422"}`
	refusedPlus = `{"message": "Unprocessable Entity",
		"errors": ["User can only have one pending review per pull request"], "status": "422"}`
	refusedSpeed = `{"message": "You have exceeded a secondary rate limit and have been temporarily blocked from content ` +
		`creation. Please retry your request again later.", "documentation_url": ` +
		`"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`
)

// sentReview is the body of a request that creates a review.
type sentReview struct {
	CommitID string `json:"commit_id"`
	Event    string `json:"event"`
	Body     string `json:"body"`
	Comments []sentComment
}

type sentComment struct {
	Path      string
	Body      string
	Side      string
	Line      int
	StartSide string `json:"start_side"`
	StartLine int    `json:"start_line"`
}

// record keeps what is sent and gives these answers, one after the other.
func record[T any](t *testing.T, sent *[]T, answers ...http.HandlerFunc) http.HandlerFunc {
	t.Helper()

	return func(w http.ResponseWriter, r *http.Request) {
		var body T

		err := json.UnmarshalRead(r.Body, &body, json.MatchCaseInsensitiveNames(true), json.RejectUnknownMembers(true))
		if err != nil || r.Method != http.MethodPost {
			t.Errorf("%s with a body that cannot be read: %v", r.Method, err)
		}

		*sent = append(*sent, body)

		if len(*sent) > len(answers) {
			t.Errorf("%s was sent %d times", r.URL.Path, len(*sent))
			return
		}

		answers[len(*sent)-1](w, r)
	}
}

func testReview() forge.Review {
	return forge.Review{
		HeadSHA:      headSHA,
		MergeBaseSHA: baseSHA,
		Marker:       "<!-- review -->",
		Summary:      "Two findings for @ada.",
		Comments: []forge.ReviewComment{
			{
				Place: &forge.Place{
					Path: "new name.go", OldPath: "old.go", First: forge.Line{Old: 4, New: 5}, Last: forge.Line{New: 6},
				},
				Body: "Wrong since #12.", Suggestion: new("```\n@ada\n"),
				Marker: "<!-- finding -->", Footer: "<sub>By claude</sub>",
			},
			{Body: "The tests are missing.", Marker: "<!-- finding -->", Footer: "<sub>By pi</sub>"},
			{
				Place: &forge.Place{
					Path: "new name.go", OldPath: "old.go", First: forge.Line{Old: 9}, Last: forge.Line{Old: 9},
				},
				Body: "Still used.", Suggestion: new(""),
			},
		},
	}
}

// TestPost checks the one request that a review normally takes.
func TestPost(t *testing.T) {
	var sent []sentReview

	client := newServer(t, map[string]http.HandlerFunc{reviewPath: record(t, &sent, answer(posted))})

	address, err := client.Post(t.Context(), testChange, testReview())
	if err != nil || address != "https://github.com/octo/app/pull/7#posted" {
		t.Fatalf("got %q, %v", address, err)
	}

	want := sentReview{
		CommitID: headSHA,
		Event:    "COMMENT",
		Body: "<!-- review -->\n\nTwo findings for @\u200bada.\n\n---\n\n<!-- finding -->\n\n" +
			"The tests are missing.\n\n<sub>By pi</sub>",
		Comments: []sentComment{
			{
				Path: "new name.go", StartSide: "RIGHT", StartLine: 5, Side: "RIGHT", Line: 6,
				Body: "<!-- finding -->\n\nWrong since #\u200b12.\n\n````suggestion\n```\n@ada\n````\n\n" +
					"<sub>By claude</sub>",
			},
			{Path: "new name.go", Side: "LEFT", Line: 9, Body: "Still used.\n\nSuggestion: delete these lines."},
		},
	}
	if len(sent) != 1 || !reflect.DeepEqual(sent[0], want) {
		t.Errorf("got  %+v\nwant %+v", sent, want)
	}
}

// TestDraft checks the sides and lines of a comment, and that only lines after the change get a suggestion.
func TestDraft(t *testing.T) {
	line := func(before, after int) forge.Line { return forge.Line{Old: before, New: after} }

	tests := map[string]struct {
		first, last forge.Line
		want        sentComment
		suggestion  bool
	}{
		"added":     {line(0, 5), line(0, 5), sentComment{Side: right, Line: 5}, true},
		"unchanged": {line(4, 5), line(4, 5), sentComment{Side: right, Line: 5}, true},
		"several": {
			line(4, 5),
			line(0, 6),
			sentComment{StartSide: right, StartLine: 5, Side: right, Line: 6},
			true,
		},
		"removed": {line(4, 0), line(4, 0), sentComment{Side: left, Line: 4}, false},
		"several removed": {
			line(4, 0),
			line(5, 0),
			sentComment{StartSide: left, StartLine: 4, Side: left, Line: 5},
			false,
		},
		"up to a removed": {
			line(4, 9),
			line(5, 0),
			sentComment{StartSide: left, StartLine: 4, Side: left, Line: 5},
			false,
		},
		"replaced": {
			line(4, 0),
			line(0, 4),
			sentComment{StartSide: left, StartLine: 4, Side: right, Line: 4},
			false,
		},
		"added to removed": {
			line(0, 4),
			line(4, 0),
			sentComment{StartSide: right, StartLine: 4, Side: left, Line: 4},
			false,
		},
	}

	for name, test := range tests {
		got := draft(forge.ReviewComment{
			Place: &forge.Place{Path: "a", OldPath: "a", First: test.first, Last: test.last}, Suggestion: new("x"),
		})

		sent := sentComment{
			StartSide: got.GetStartSide(), StartLine: got.GetStartLine(), Side: got.GetSide(), Line: got.GetLine(),
		}
		if sent != test.want {
			t.Errorf("%s: got %+v, want %+v", name, sent, test.want)
		}

		if hasSuggestion := strings.Contains(got.Body, "```suggestion\n"); hasSuggestion != test.suggestion {
			t.Errorf("%s: got the body %q", name, got.Body)
		}
	}
}

// TestDraftWithoutFence checks that code which no fence can hold as it is cannot be applied to a file.
func TestDraftWithoutFence(t *testing.T) {
	line := forge.Line{New: 3}

	got := draft(forge.ReviewComment{
		Body: "Wrong.", Place: &forge.Place{Path: "a", First: line, Last: line},
		Suggestion: new(strings.Repeat("`", 255) + "\n@ada"),
	})
	if !strings.HasPrefix(got.GetBody(), "Wrong.\n\nSuggestion:\n\n```\n`"+invisible) {
		t.Errorf("got the body %q", got.GetBody())
	}
}

// allMoved returns the summary of testReview when it holds every comment.
func allMoved(client *Client, notice string) string {
	site := client.site.String() + "/octo/app/blob/"

	return "<!-- review -->\n\nTwo findings for @\u200bada.\n\n---\n\n" + notice + "\n\n---\n\n" +
		"<!-- finding -->\n\n[`new name.go`, lines 5-6](<" + site + headSHA + "/new%20name.go?plain=1#L5-L6>)\n\n" +
		"Wrong since #\u200b12.\n\nSuggestion:\n\n````\n```\n@ada\n````\n\n<sub>By claude</sub>\n\n---\n\n" +
		"<!-- finding -->\n\nThe tests are missing.\n\n<sub>By pi</sub>\n\n---\n\n" +
		"[`old.go`, line 9](<" + site + baseSHA + "/old.go?plain=1#L9>) (before the change)\n\n" +
		"Still used.\n\nSuggestion: delete these lines."
}

// TestPostRefusedPlaces checks that every comment goes into the summary when GitHub does not accept one of the places.
func TestPostRefusedPlaces(t *testing.T) {
	var sent []sentReview

	client := newServer(t, map[string]http.HandlerFunc{
		reviewPath: record(t, &sent, refuse(http.StatusUnprocessableEntity, refusedLine), answer(posted)),
	})

	if _, err := client.Post(t.Context(), testChange, testReview()); err != nil {
		t.Fatal(err)
	}

	want := sentReview{
		CommitID: headSHA, Event: "COMMENT",
		Body: allMoved(client, "GitHub did not accept the comments on their lines, so they are here instead."),
	}
	if len(sent) != 2 || !reflect.DeepEqual(sent[1], want) {
		t.Errorf("got  %+v\nwant %+v", sent, want)
	}
}

// TestPostBesidePendingReview checks that a review which the user is still writing stays as it is, and that everything goes
// up as a comment on the pull request.
func TestPostBesidePendingReview(t *testing.T) {
	var (
		reviews  []sentReview
		comments []struct{ Body string }
	)

	client := newServer(t, map[string]http.HandlerFunc{
		reviewPath:  record(t, &reviews, refuse(http.StatusUnprocessableEntity, refusedPlus)),
		commentPath: record(t, &comments, answer(posted)),
	})

	address, err := client.Post(t.Context(), testChange, testReview())
	if err != nil || address != "https://github.com/octo/app/pull/7#posted" {
		t.Fatalf("got %q, %v", address, err)
	}

	want := allMoved(client, "You have a review on this pull request that you have not submitted yet. "+
		"Until then GitHub accepts no other comments on lines, so they are here instead.")
	if len(comments) != 1 || comments[0].Body != want {
		t.Errorf("got  %+v\nwant %s", comments, want)
	}
}

// TestPostErrors checks refusals that another request would not change: each gives advice after a single one.
func TestPostErrors(t *testing.T) {
	const tooQuick = `{"message": "Validation Failed", "errors": [{"message": "was submitted too quickly"}]}`

	tests := map[string]struct {
		answer http.HandlerFunc
		want   string
	}{
		"secondary rate limit": {
			refuse(
				http.StatusForbidden,
				refusedSpeed,
			),
			"GitHub asks the forge work to send fewer requests; try again in",
		},
		"too quick": {
			refuse(http.StatusUnprocessableEntity, tooQuick), "GitHub asks the forge work to write more slowly",
		},
		"missing permission": {
			refuse(http.StatusForbidden, `{"message": "Resource not accessible by personal access token"}`,
				"X-Accepted-GitHub-Permissions", "pull_requests=write"),
			"posting the review on the pull request octo/app#7: the token of the forge work is not allowed to do this " +
				"(Resource not accessible by personal access token); give it the permission pull_requests=write",
		},
	}

	for name, test := range tests {
		var sent []sentReview

		client := newServer(t, map[string]http.HandlerFunc{reviewPath: record(t, &sent, test.answer)})

		_, err := client.Post(t.Context(), testChange, testReview())
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: got the error %v, want one with %q", name, err, test.want)
		}
	}
}

// TestPostRefusedTwice checks that a review which GitHub does not accept at all goes up as a comment, with or without
// comments on lines, and that a refusal of that one is reported.
func TestPostRefusedTwice(t *testing.T) {
	var (
		reviews  []sentReview
		comments []struct{ Body string }
	)

	refused := refuse(http.StatusUnprocessableEntity,
		`{"message": "Unprocessable Entity", "errors": ["The commitOID is not part of the pull request"]}`)
	client := newServer(t, map[string]http.HandlerFunc{
		reviewPath:  record(t, &reviews, refused, refused, refused, refused),
		commentPath: record(t, &comments, answer(posted), answer(posted), refused),
	})

	if _, err := client.Post(t.Context(), testChange, testReview()); err != nil {
		t.Fatal(err)
	}

	want := allMoved(client, "GitHub did not accept the comments on their lines, so they are here instead.")
	if len(reviews) != 2 || len(comments) != 1 || comments[0].Body != want {
		t.Errorf("got the comments %+v after %d reviews", comments, len(reviews))
	}

	if _, err := client.Post(t.Context(), testChange, forge.Review{Summary: "Nothing found."}); err != nil {
		t.Fatal(err)
	}

	if len(reviews) != 3 || len(comments) != 2 || comments[1].Body != "Nothing found." {
		t.Errorf("without comments, got the comments %+v after %d reviews", comments, len(reviews))
	}

	_, err := client.Post(t.Context(), testChange, forge.Review{Summary: "Nothing found."})
	if err == nil || !strings.Contains(err.Error(), "The commitOID is not part of the pull request") {
		t.Errorf("got the error %v", err)
	}
}

// TestPostUnclear loses answers: the review must go up exactly once when GitHub shows that it is there, a second time only
// when it is not, and never a third time.
func TestPostUnclear(t *testing.T) {
	const theSummary = `<!-- review -->\r\n\r\nTwo findings for @\u200bada.\r\n\r\n---\r\n\r\n` +
		`<!-- finding -->\r\n\r\nThe tests are missing.\r\n\r\n<sub>By pi</sub>`

	disconnect := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	outage := refuse(http.StatusBadGateway, lost)

	found := func(replaced ...string) http.HandlerFunc {
		review := `{"url": "https://github.com/octo/app/pull/7#found", "viewerDidAuthor": true, "commit": {"oid": "` +
			headSHA + `"}, "body": "` + theSummary + `", "publishedAt": "` + time.Now().UTC().Format(time.RFC3339) +
			`", "comments": {"totalCount": 2}}`

		return answer(`{"data": {"repository": {"pull": {"comments": {"nodes": []}, "reviews": {"nodes": [` +
			strings.NewReplacer(replaced...).Replace(review) + `]}}}}}`)
	}
	hourAgo := time.Now().Add(-time.Hour).UTC()

	tests := map[string]struct {
		send []http.HandlerFunc
		look http.HandlerFunc
		want string // the end of the address, or a part of the error
	}{
		"arrived":           {[]http.HandlerFunc{outage}, found(), "#found"},
		"disconnected":      {[]http.HandlerFunc{disconnect}, found(), "#found"},
		"unreadable answer": {[]http.HandlerFunc{answer("<html>")}, found(), "#found"},
		"empty answer":      {[]http.HandlerFunc{answer("{}")}, found(), "#found"},
		"not there":         {[]http.HandlerFunc{outage, answer(posted)}, found("Two", "Three"), "#posted"},
		"other commit":      {[]http.HandlerFunc{outage, answer(posted)}, found(headSHA, tipSHA), "#posted"},
		"other author":      {[]http.HandlerFunc{outage, answer(posted)}, found("true", "false"), "#posted"},
		"other comments":    {[]http.HandlerFunc{outage, answer(posted)}, found(`: 2`, `: 1`), "#posted"},
		"older": {
			[]http.HandlerFunc{outage, answer(posted)},
			found(time.Now().UTC().Format("2006-01-02T15"), hourAgo.Format("2006-01-02T15")), "#posted",
		},
		"draft": {
			[]http.HandlerFunc{outage, answer(posted)}, found(`"publishedAt"`, `"publishedAt": null, "x"`), "#posted",
		},
		"twice": {
			[]http.HandlerFunc{outage, outage},
			found("Two", "Three"),
			"the review is not there after two attempts, so try again later",
		},
		"disconnected twice": {
			[]http.HandlerFunc{disconnect, disconnect},
			found("Two", "Three"),
			"; check your network connection (EOF); the review is not there after two attempts",
		},
		"cannot look": {
			[]http.HandlerFunc{outage}, outage, "look whether the review is there before posting it again",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var sent []sentReview

			client := newServer(t, map[string]http.HandlerFunc{
				reviewPath: record(t, &sent, test.send...), graphPath: test.look,
			})
			client.settle = 0

			address, err := client.Post(t.Context(), testChange, testReview())
			if !strings.HasSuffix(address, test.want) && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Errorf("got %q, %v; want %q", address, err, test.want)
			}

			if len(sent) != len(test.send) {
				t.Errorf("the review was sent %d times, want %d", len(sent), len(test.send))
			}
		})
	}
}

// TestPostCancelled checks that nothing goes up when the user has already stopped the program, and that a review which is
// on its way is completed.
func TestPostCancelled(t *testing.T) {
	var sent []sentReview

	ctx, cancel := context.WithCancel(t.Context())
	client := newServer(t, map[string]http.HandlerFunc{
		reviewPath: record(t, &sent, func(w http.ResponseWriter, r *http.Request) {
			cancel()
			answer(posted)(w, r)
		}),
	})

	if address, err := client.Post(
		ctx,
		testChange,
		testReview(),
	); err != nil ||
		!strings.HasSuffix(address, "#posted") {
		t.Errorf("got %q, %v", address, err)
	}

	if _, err := client.Post(ctx, testChange, testReview()); !errors.Is(err, context.Canceled) || len(sent) != 1 {
		t.Errorf("got %v after sending %d reviews", err, len(sent))
	}
}

// TestPostUnclearLineEnds loses the answer to a review whose summary has a suggestion with "\r\n". GitHub shows the review
// with its own line ends, and it must not go up again.
func TestPostUnclearLineEnds(t *testing.T) {
	for _, ending := range []string{"\n", "\r\n"} {
		var sent []sentReview

		client := newServer(t, map[string]http.HandlerFunc{
			reviewPath: record(t, &sent, refuse(http.StatusBadGateway, lost)),
			graphPath: func(w http.ResponseWriter, r *http.Request) {
				body, err := json.Marshal(strings.NewReplacer("\r\n", ending, "\n", ending).Replace(sent[0].Body))
				if err != nil {
					t.Error(err)
				}

				answer(
					`{"data": {"repository": {"pull": {"reviews": {"nodes": [{"url": "#found", "body": `+string(body)+
						`, "viewerDidAuthor": true, "publishedAt": "`+time.Now().UTC().Format(time.RFC3339)+
						`", "commit": {"oid": "`+headSHA+`"}}]}}}}}`,
				)(
					w,
					r,
				)
			},
		})
		client.settle = 0

		address, err := client.Post(t.Context(), testChange, forge.Review{
			HeadSHA: headSHA, Summary: "One finding.",
			Comments: []forge.ReviewComment{{Body: "Wrong.", Suggestion: new("a\r\nb\r\n")}},
		})
		if err != nil || address != "#found" || len(sent) != 1 {
			t.Errorf("with %q: got %q, %v after sending the review %d times", ending, address, err, len(sent))
		}
	}
}

// TestPostLong checks that a review with much more text than GitHub accepts keeps something of every part, and a
// suggestion that is not too long itself.
func TestPostLong(t *testing.T) {
	var sent []sentReview

	client := newServer(t, map[string]http.HandlerFunc{
		reviewPath: record(
			t,
			&sent,
			answer(posted),
			refuse(http.StatusUnprocessableEntity, refusedLine),
			answer(posted),
		),
	})

	long := strings.Repeat("\u00e4\u00f6\u00fc `x`\n", maxBody/4)
	place := &forge.Place{Path: "a.go", OldPath: "a.go", First: forge.Line{New: 1}, Last: forge.Line{New: 1}}
	review := forge.Review{Summary: long, Comments: []forge.ReviewComment{
		{Body: "First. " + long},
		{Body: "```\n" + long, Place: place, Suggestion: new("short")},
		{Body: "Third.", Place: place, Suggestion: new(long)},
	}}

	for range 2 {
		if _, err := client.Post(t.Context(), testChange, review); err != nil {
			t.Fatal(err)
		}
	}

	for i, sent := range sent {
		bodies := []string{sent.Body}
		for _, comment := range sent.Comments {
			bodies = append(bodies, comment.Body)
		}

		for j, body := range bodies {
			if length := utf8.RuneCountInString(
				body,
			); length > maxBody ||
				!strings.Contains(body, "longer than GitHub allows") {
				t.Errorf("text %d of review %d has %d characters", j, i, length)
			}
		}
	}

	if body := sent[0].Comments[0].Body; !strings.HasSuffix(body, "\n```\n\n"+cutNote+"\n\n```suggestion\nshort\n```") {
		t.Errorf("the comment ends with %q", body[len(body)-100:])
	}

	if body := sent[2].Body; !strings.Contains(body, "First. ") || !strings.Contains(body, "\nshort\n") ||
		!strings.HasSuffix(body, "Third.\n\n(The suggestion is longer than GitHub allows.)") {
		t.Errorf("the summary ends with %q", body[len(body)-200:])
	}
}

// TestPostMany checks how findings fit into one comment when GitHub refuses their lines: whole ones as long as they all
// fit, then shortened ones that keep their titles, and then only the first ones, whole again.
func TestPostMany(t *testing.T) {
	path := strings.Repeat("directory/", 10) + "a.go"
	place := &forge.Place{Path: path, OldPath: path, First: forge.Line{New: 5}, Last: forge.Line{New: 9}}

	for _, test := range []struct{ count, words, suggested, titles, whole int }{
		{count: 130, words: 1, titles: 130, whole: 130},
		{count: 50, words: 300, titles: 50, whole: 0},
		{count: 50, words: 300, suggested: 600, titles: 50, whole: 0},
		{count: 90, words: 55, suggested: 8000, titles: 90, whole: 88},
		{count: 300, words: 100, titles: 73, whole: 73},
	} {
		var sent []sentReview

		client := newServer(t, map[string]http.HandlerFunc{
			reviewPath: record(t, &sent, refuse(http.StatusUnprocessableEntity, refusedLine), answer(posted)),
		})

		review := forge.Review{HeadSHA: headSHA, Summary: "Many findings."}
		for i := range test.count {
			review.Comments = append(review.Comments, forge.ReviewComment{
				Place:  place,
				Body:   fmt.Sprintf("**\\[MAJOR] defect %d**\n\n%send", i+1, strings.Repeat("word ", test.words)),
				Footer: "<sub>Found by `claude`</sub>",
			})
		}

		if test.suggested > 0 {
			review.Comments[1].Suggestion = new(strings.Repeat("x", test.suggested))
			review.Comments[2].Body = "**\\[MAJOR] defect 3**\n\nShort."
		}

		if _, err := client.Post(t.Context(), testChange, review); err != nil {
			t.Fatal(err)
		}

		body := sent[1].Body
		length := utf8.RuneCountInString(body)
		titles, whole := strings.Count(body, "**\\[MAJOR] defect "), strings.Count(body, " end\n\n<sub>")

		if length > maxBody || titles != test.titles || whole != test.whole || !strings.Contains(body, "defect 1**") {
			t.Errorf(
				"%d findings with %d words: %d characters with %d titles, %d whole",
				test.count,
				test.words,
				length,
				titles,
				whole,
			)
		}

		note := fmt.Sprintf("Only %d of the %d findings fit here. ", test.titles, test.count)
		if strings.Contains(body, note) != (test.titles < test.count) {
			t.Errorf("%d findings with %d words: %.500s", test.count, test.words, body)
		}
	}
}
