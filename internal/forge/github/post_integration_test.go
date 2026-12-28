//go:build integration

package github_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	api "github.com/google/go-github/v94/github"

	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/forge/github"
)

// numbered returns lines with their numbers, some of them replaced. An empty replacement removes the line.
func numbered(count int, replaced map[int]string) string {
	var lines strings.Builder

	for number := 1; number <= count; number++ {
		line, ok := replaced[number]
		if !ok {
			line = fmt.Sprintf("line %d\n", number)
		}

		lines.WriteString(line)
	}

	return lines.String()
}

// sandboxHTML returns how GitHub shows the comments at these paths of the API.
func sandboxHTML(t *testing.T, client *api.Client, paths ...string) string {
	t.Helper()

	var all strings.Builder

	for _, path := range paths {
		request, err := client.NewRequest(t.Context(), http.MethodGet, "repos/"+sandbox+"/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}

		request.Header.Set("Accept", "application/vnd.github.full+json")

		var shown []struct {
			HTML string `json:"body_html"`
		}

		if _, err := client.Do(request, &shown); err != nil {
			t.Fatal(err)
		}

		for _, comment := range shown {
			all.WriteString(comment.HTML + "\n\n")
		}
	}

	return all.String()
}

// TestSandboxPost reviews a real pull request that somebody pushes to meanwhile, and reads the result back. Then it posts
// beside a review that is not submitted yet, and one with a place that is not in the diff.
func TestSandboxPost(t *testing.T) {
	token := sandboxToken(t)
	change := newSandboxChange(t, token)

	base := change.branch("base", "", "Start", map[string]string{
		"a.txt": numbered(40, nil), "old name.txt": numbered(30, nil), "gone.txt": numbered(3, nil),
	})
	files := map[string]string{
		"a.txt":        numbered(40, map[int]string{5: "five\nand a half\n", 20: ""}),
		"new name.txt": numbered(30, map[int]string{15: "fifteen\n"}),
	}
	head := change.branch("head", base, "Change it", files)
	number := change.open().GetNumber()

	files["pushed.txt"] = "Pushed during the review.\n"
	ref := "refs/heads/" + change.prefix + "-head"

	_, _, err := change.client.Git.UpdateRef(t.Context(), sandboxOwner, sandboxName, ref,
		api.UpdateRef{SHA: change.commit(head, "Push", files)})
	if err != nil {
		t.Fatal(err)
	}

	client, err := github.New("sandbox", "https://github.com", token)
	if err != nil {
		t.Fatal(err)
	}

	place := func(path, oldPath string, first, last forge.Line) *forge.Place {
		return &forge.Place{Path: path, OldPath: oldPath, First: first, Last: last}
	}
	reviewed := forge.Change{Repo: sandbox, Number: number}
	calls := fmt.Sprintf("@Ch00k _@Ch00k_ &#64;Ch00k \\@Ch00k #%[1]d \\#%[1]d &#35;%[1]d GH-%[1]d Closes #%[1]d. "+
		"%[2]s#%[1]d %[2]s/pull/%[1]d https://github.com/%[2]s/pull/%[1]d [x](https://github.com/%[2]s/issues/%[1]d) "+
		"[x](https://github.com/%[2]s/issues\\/%[1]d) GH\\-%[1]d %[2]s/pull\\/%[1]d <b>@Ch00k</b> http://@Ch00k `@Ch00k`"+
		"\n\n<div>&#64Ch00k</div> <img src=https://a.example/b.png> ![x](https://a.example/c.png) "+
		"<aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa:![x](https://a.example/d.png)>\n\n```mermaid\ngraph TD; A-->B\n```",
		number, sandbox)

	review := forge.Review{
		HeadSHA: head, MergeBaseSHA: base, Marker: "<!-- marker -->", Summary: "Summary. " + calls,
		Comments: []forge.ReviewComment{
			{
				Place: place("a.txt", "a.txt", forge.Line{New: 5}, forge.Line{New: 6}),
				Body: "Added lines. " + calls + "\n\na <!-- -- ` --> `@Ch00k` ` b\n\n<?x\n```\n?>\n```\n@Ch00k\n```" +
					"\n\nhttps://a.example/` ![x](https://a.example/e.png) @Ch00k `" +
					"\n\na\n--|--\n`x\n`@Ch00k ![x](https://a.example/f.png) #1 <details>`\n\nftp://a&#64;x [^`a` &#64;x `b`" +
					"\n\n<1`@b.c> @Ch00k `\n\nhttp://a\fb`@Ch00k`\n\n" +
					strings.Repeat("~", 257) + "\n" + strings.Repeat("~", 256) + "\n@Ch00k",
				Suggestion: new("```\nfive @Ch00k\n"),
			},
			{Place: place("a.txt", "a.txt", forge.Line{Old: 20}, forge.Line{Old: 20}), Body: "Removed line."},
			{
				Place: place("new name.txt", "old name.txt", forge.Line{Old: 15}, forge.Line{New: 15}),
				Body:  "Replaced line.", Suggestion: new("15\n"),
			},
			{Place: place("gone.txt", "gone.txt", forge.Line{Old: 1}, forge.Line{Old: 3}), Body: "Deleted file."},
			{Body: "**\\[MAJOR] Without a](https://a.example/place)**\n\n[MAJOR]: https://a.example/severity"},
		},
	}

	address, err := client.Post(t.Context(), reviewed, review)
	if err != nil {
		t.Fatal(err)
	}

	threads, err := client.Threads(t.Context(), reviewed)
	if err != nil {
		t.Fatal(err)
	}

	var got []string

	for _, thread := range threads {
		comment := thread.Comments[0]
		if len(thread.Comments) != 1 || !comment.Own || !comment.Member || comment.Author != sandboxOwner ||
			thread.Resolved || thread.ID == "" || comment.CreatedAt.IsZero() {
			t.Errorf("got the thread %+v", thread)
		}

		text, _, _ := strings.Cut(strings.TrimPrefix(comment.Body, "<!-- marker -->\n\n"), ".")
		got = append(got, fmt.Sprintf("%s:%d %s", thread.File, thread.Line, text))

		if thread.File == "" &&
			(thread.URL != address || !strings.HasPrefix(comment.Body, "<!-- marker -->\n\n")) {
			t.Errorf("the summary at %s is %+v", address, thread)
		}
	}

	want := "a.txt:6 Added lines|a.txt:20 Removed line|new name.txt:15 Replaced line|gone.txt:3 Deleted file"
	for _, expected := range append(strings.Split(want, "|"), ":0 Summary") {
		if !strings.Contains("|"+strings.Join(got, "|")+"|", "|"+expected+"|") {
			t.Errorf("%q is missing in %q", expected, got)
		}
	}

	if len(got) != 5 {
		t.Errorf("got %d threads, want 5", len(got))
	}

	comments, _, err := change.client.PullRequests.ListComments(t.Context(), sandboxOwner, sandboxName, number, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, comment := range comments {
		if comment.GetOriginalCommitID() != head {
			t.Errorf("a comment is about %s, want %s", comment.GetOriginalCommitID(), head)
		}
	}

	pull := fmt.Sprintf("pulls/%d", number)

	html := sandboxHTML(t, change.client, pull+"/reviews", pull+"/comments")
	t.Log(html)

	for _, call := range []string{
		"user-mention", "issue-link", "data-hovercard", "<img", "render-needs-enrichment",
		"a.example/severity\"",
	} {
		if strings.Contains(html, call) {
			t.Errorf("the review calls somebody, loads something or has a link as its severity: it has %s", call)
		}
	}

	checkSandboxFallbacks(t, change, client, reviewed, review)
}

// checkSandboxFallbacks posts where GitHub does not accept comments on lines.
func checkSandboxFallbacks(
	t *testing.T,
	change sandboxChange,
	client *github.Client,
	reviewed forge.Change,
	review forge.Review,
) {
	t.Helper()

	reviews := change.client.PullRequests

	pending, _, err := reviews.CreateReview(t.Context(), sandboxOwner, sandboxName, reviewed.Number,
		api.PullRequestReviewRequest{Body: new("My draft"), Comments: []*api.DraftReviewComment{
			{Path: "a.txt", Line: new(5), Side: new("RIGHT"), Body: "My draft"},
		}})
	if err != nil {
		t.Fatal(err)
	}

	address, err := client.Post(t.Context(), reviewed, review)
	if err != nil || !strings.Contains(address, "#issuecomment-") {
		t.Errorf("beside a pending review, got %q, %v", address, err)
	}

	threads, err := client.Threads(t.Context(), reviewed)
	if err != nil || len(threads) != 6 {
		t.Errorf("got %d threads, %v; want 6, without the draft", len(threads), err)
	}

	pending, _, err = reviews.GetReview(t.Context(), sandboxOwner, sandboxName, reviewed.Number, pending.GetID())
	if err != nil || pending.GetState() != "PENDING" || pending.GetBody() != "My draft" {
		t.Errorf("the pending review is now %+v, %v", pending, err)
	}

	_, _, err = reviews.DeletePendingReview(t.Context(), sandboxOwner, sandboxName, reviewed.Number, pending.GetID())
	if err != nil {
		t.Fatal(err)
	}

	review.Summary = "One place is not in the diff."
	review.Comments[0].Place.Last.New = 39

	address, err = client.Post(t.Context(), reviewed, review)
	if err != nil || !strings.Contains(address, "#pullrequestreview-") {
		t.Errorf("with a place outside the diff, got %q, %v", address, err)
	}

	threads, err = client.Threads(t.Context(), reviewed)
	if err != nil || len(threads) != 7 || !strings.Contains(threads[6].Comments[0].Body, "gone.txt?plain=1#L1-L3>)") {
		t.Errorf("got the threads %+v, %v", threads, err)
	}

	review.HeadSHA = strings.Repeat("1", 40)

	address, err = client.Post(t.Context(), reviewed, review)
	if err != nil || !strings.Contains(address, "#issuecomment-") {
		t.Errorf("for a commit that does not exist, got %q, %v", address, err)
	}

	t.Log(sandboxHTML(t, change.client, fmt.Sprintf("issues/%d/comments", reviewed.Number)))
}
