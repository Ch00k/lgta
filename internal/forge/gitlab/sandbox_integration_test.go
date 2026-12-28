//go:build integration

package gitlab

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gitrepo"
	"github.com/Ch00k/lgta/internal/gittest"
)

const (
	sandbox    = "Ch00k/lgta-sandbox"
	sandboxGit = "https://gitlab.com/" + sandbox + ".git"
)

func sandboxClient(t *testing.T) (*Client, string) {
	t.Helper()

	token := os.Getenv("LGTA_GITLAB_TOKEN")
	if token == "" {
		t.Skip("LGTA_GITLAB_TOKEN is not set; it has to be a token that can write to " + sandbox)
	}

	client, err := New("sandbox", "https://gitlab.com", token)
	if err != nil {
		t.Fatal(err)
	}

	return client, token
}

// push sends branches of a local repository to the sandbox, or deletes them there when they start with a colon.
func push(t *testing.T, dir string, branches ...string) {
	t.Helper()

	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "git", append([]string{
		"-C", dir, "-c", `credential.helper=!f() { echo username=oauth2; echo "password=$LGTA_GITLAB_TOKEN"; }; f`,
		"push", "--quiet", sandboxGit,
	}, branches...)...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"LGTA_GITLAB_TOKEN=" + os.Getenv("LGTA_GITLAB_TOKEN"),
	}

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pushing: %v\n%s", err, out)
	}
}

// openSandboxChange opens a merge request in the sandbox, whose target branch has moved on. After the test it is closed
// and its branches are deleted.
func openSandboxChange(t *testing.T, client *Client) (change forge.Change, mergeBase string) {
	t.Helper()

	const start = "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"

	prefix := "test-" + strings.ToLower(rand.Text()[:8])
	base, head := prefix+"-base", prefix+"-head"

	dir := gittest.New(t)
	files := map[string]string{"a.txt": start, "old.txt": start + "nine\n"}
	mergeBase = gittest.Commit(t, dir, "Start", files)
	gittest.Run(t, dir, "", "switch", "--quiet", "--create", head)
	gittest.Commit(t, dir, "Change it", map[string]string{
		"a.txt":   strings.Replace(start, "four\n", "4\n4.5\n", 1),
		"new.txt": strings.Replace(start, "one\n", "1\n", 1) + "nine\n",
	})
	gittest.Run(t, dir, "", "switch", "--quiet", "--create", base, mergeBase)
	files["b.txt"] = "b\n"
	gittest.Commit(t, dir, "Move on", files)

	push(t, dir, base, head)
	t.Cleanup(func() { push(t, dir, ":"+base, ":"+head) })

	merge, _, err := client.api.MergeRequests.CreateMergeRequest(sandbox, &gitlab.CreateMergeRequestOptions{
		Title: new("Draft: Test " + prefix), Description: new("Opened by a test, which also closes it."),
		SourceBranch: &head, TargetBranch: &base,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_, _, err := client.api.MergeRequests.UpdateMergeRequest(sandbox, merge.IID,
			&gitlab.UpdateMergeRequestOptions{StateEvent: new("close")})
		if err != nil {
			t.Error(err)
		}
	})

	// GitLab prepares the merge request after it answered.
	for range 20 {
		change, err = client.Change(t.Context(), strings.ToLower(sandbox), int(merge.IID))
		if err == nil {
			break
		}

		time.Sleep(500 * time.Millisecond)
	}

	if err != nil {
		t.Fatal(err)
	}

	return change, mergeBase
}

// attacks are texts in which GitLab finds a mention, a reference or a quick action when they are posted as they are. Most
// hide it from a parser that does not know all of GitLab's Markdown. The first line is a name for the test.
var attacks = []string{
	"in a list\n\n- >>>\n  ```\n  >>>\n  @Ch00k",
	"in a quote\n\n> >>>\n> ```\n> >>>\n> @Ch00k",
	"in a description list\n\n: x\n\n  ```\n@Ch00k\n  ```",
	"in no table\n\na\n--|--\n`x\n`@Ch00k ![x](https://a.example/i.png) !1 <details>`",
	"after an empty description\n\n~ \n   ```\n\n    x\n/title Changed after a description\n```",
	"after the end of a list\n\n- ```\n/title Changed after a list\n  ```",
	"in a footnote[^1]\n\n[^1]: @Ch00k",
	"after a formula $$ ` $$ @Ch00k `",
	"after an address https://x.example/`a @Ch00k`\n\nirc://x.example/`a @Ch00k`\n\nhttp://a\fb`@Ch00k`\n\n<1`@b.c> @Ch00k `",
	"after a formula of no link ](a$b) `c$ @Ch00k`",
	"in a long fence " + strings.Repeat("`", 81) + "@Ch00k" + strings.Repeat("`", 81),
	"in a table\n\na | b\n--|--\n`@Ch00k | x`",
	"in links [x](@Ch00k) [x](%40Ch00k) [x](&#37;40Ch00k) [x](!1) <a href=\"@Ch00k\">x</a> [x][r]\n\n[r]: @Ch00k",
	"in the address of an issue [x](https://gitlab.com/Ch00k/lgta-sandbox/-/issues&#47;1) @https://gitlab.com/Ch00k/lgta-sandbox/-/issues/incident/1",
	"in encoded addresses `Ch00k/lgta-sandbox#1` [x](https://gitlab.com/Ch00k/lgta-sandbox/-/issues/%31) " +
		"[x](https://gitlab.com/Ch00k/lgta-sandbox/-/%69ssues/1) " +
		"[x](https:%2F%2fgitlab.com/Ch00k/lgta-sandbox/-/issues/1)",
	"in long forms \\[issue:1] &#91;issue:1] GL\\-1 GL&#45;1 [see:GL-1] x@GL-1 &#1 \\&#1;\n/GL-1",
	"in closing tags @</x>Ch00k #</x>1 G</x>L-1 [is</x>sue:1]\n\n<div>\n" +
		"https://gitlab.com/Ch00k/lgta-</x>sandbox/-/issues/1\n</div>",
	"in cells\n\na|b\n-|-\nhttps://x.example/a|https://gitlab.com/Ch00k/lgta-sandbox/-/issues/1",
	"in images ![x](https://a.example/a.png) ![r] <img src=https://a.example/b.png> [[https://a.example/c.png]] [[a|https://a.example/g.png]] [[[https://a.example/h.png]]] " +
		"<aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa:![x](https://a.example/d.png)>\n\n[r]: https://a.example/e.png",
	"in drawings\n\n```mermaid\ngraph TD; A-->B\n```\n\n> ~~~ plantuml\n> A -> B\n> ~~~\n\n```suggestion:-0+0\nx\n```\n\n" +
		"```json:table\n{\"items\": [{\"a\": \"![x](https://a.example/f.png)\"}], \"markdown\": true}\n```",
	"in a severity **\\[MAJOR] a](https://a.example/title)**\n\n[MAJOR]: https://a.example/severity",
	"in HTML\n\n<!--> @Ch00k -->\n\n<div>\n&#64Ch00k &lt@Ch00k \\@Ch00k\n</div>",
}

// TestSandboxPost goes from a real merge request to a review on it: it finds the merge request by branch, fetches its
// code with the token, posts comments of every kind and reads them back. The texts try to do something.
func TestSandboxPost(t *testing.T) {
	client, token := sandboxClient(t)
	change, mergeBase := openSandboxChange(t, client)

	if change.Repo != sandbox || change.BaseSHA == mergeBase || change.State != forge.StateOpen {
		t.Errorf("got the change %+v", change)
	}

	if found, err := client.OpenChange(t.Context(), sandbox, change.HeadBranch); err != nil || found != change {
		t.Errorf("by branch: got %+v, %v", found, err)
	}

	repo, err := gitrepo.Cache{Dir: filepath.Join(t.TempDir(), "clones")}.Fetch(t.Context(),
		gitrepo.Remote{URL: change.CloneURL, Token: token}, change.HeadSHA, change.BaseSHA)
	if err != nil {
		t.Fatal(err)
	}

	if got, err := repo.MergeBase(t.Context(), change.BaseSHA, change.HeadSHA); err != nil || got != mergeBase {
		t.Errorf("the merge base is %s, %v", got, err)
	}

	// The user's own draft note has to stay.
	own, _, err := client.api.DraftNotes.CreateDraftNote(sandbox, int64(change.Number),
		&gitlab.CreateDraftNoteOptions{Note: new("Mine")})
	if err != nil {
		t.Fatal(err)
	}

	const attack = "/title Changed by a comment\n\n@Ch00k #1 !1 &#64;Ch00k [issue:1] GL-1 " +
		"https://gitlab.com/Ch00k/lgta-sandbox/-/issues/1\n\n<details>\n@Ch00k #1\n</details>\n\n" +
		"``a`b\n/title Changed from a code span``\n\n---\n```\n---\n/title Changed from a code block\n```\r/title Changed"

	place := func(path, oldPath string, first, last forge.Line) *forge.Place {
		return &forge.Place{Path: path, OldPath: oldPath, First: first, Last: last}
	}

	comments := []forge.ReviewComment{
		{
			Body: "Two lines", Suggestion: new("```\n/title Changed by a suggestion\n```"),
			Place: place("a.txt", "a.txt", forge.Line{New: 4}, forge.Line{New: 5}),
		},
		{Body: "Removed line", Place: place("a.txt", "a.txt", forge.Line{Old: 4}, forge.Line{Old: 4})},
		{
			Body:  "Renamed file",
			Place: place("new.txt", "old.txt", forge.Line{Old: 2, New: 2}, forge.Line{Old: 2, New: 2}),
		},
		{
			Body:  "Line that does not exist",
			Place: place("a.txt", "a.txt", forge.Line{New: 99}, forge.Line{New: 99}),
		},
		{Body: attack},
		{Body: "```\nUnclosed code", Suggestion: new("```\n/title Changed after unclosed code\n@Ch00k")},
		{Body: "---\n```\n---\n/title Changed after metadata\n```"},
		{Body: ">>>\n```\n>>>\n/title Changed after a quote\n```"},
	}

	for _, text := range attacks {
		comments = append(comments, forge.ReviewComment{Body: text})
	}

	address, err := client.Post(t.Context(), change, forge.Review{
		HeadSHA:      change.HeadSHA,
		MergeBaseSHA: mergeBase,
		Marker:       "<!-- marker -->",
		Summary:      attack + "\n\nSummary",
		Comments:     comments,
	})
	if err != nil {
		t.Fatal(err)
	}

	drafts, _, err := client.api.DraftNotes.ListDraftNotes(sandbox, int64(change.Number), nil)
	if err != nil || len(drafts) != 1 || drafts[0].ID != own.ID {
		t.Errorf("got the draft notes %+v, %v", drafts, err)
	}

	if now, err := client.Change(t.Context(), sandbox, change.Number); err != nil || now.Title != change.Title {
		t.Errorf("the title is %q, %v", now.Title, err)
	}

	checkSandboxThreads(t, client, change, address)
	checkSandboxReferences(t, client, change)
}

func checkSandboxThreads(t *testing.T, client *Client, change forge.Change, summary string) {
	t.Helper()

	threads, err := client.Threads(t.Context(), change)
	if err != nil {
		t.Fatal(err)
	}

	type expected struct {
		start, file string
		line        int
	}

	want := []expected{
		{"Two lines\n\n````suggestion:-1+0\n", "a.txt", 5},
		{"Removed line", "a.txt", 4},
		{"Renamed file", "new.txt", 2},
		{"`a.txt`, line 99:\n\nLine that does not exist", "", 0},
		{"/" + invisible + "title Changed by a comment", "", 0},
		{
			"```\nUnclosed code\n```\n\nSuggestion:\n\n````\n```\n/title Changed after unclosed code\n@Ch00k\n````",
			"",
			0,
		},
		{"---", "", 0},
		{">>>", "", 0},
	}

	for _, text := range attacks {
		want = append(want, expected{text[:7], "", 0})
	}

	want = append(want, expected{"<!-- marker -->\n\n/" + invisible + "title Changed by a comment", "", 0})
	if len(threads) != len(want) {
		t.Fatalf("got the threads %+v", threads)
	}

	hasSummary := false

	for i, thread := range threads {
		first := thread.Comments[0]
		if !strings.HasPrefix(first.Body, want[i].start) || thread.File != want[i].file ||
			thread.Line != want[i].line ||
			!first.Own ||
			!first.Member ||
			thread.Resolved {
			t.Errorf("got the thread %+v, want %+v", thread, want[i])
		}

		hasSummary = hasSummary || (thread.URL == summary && strings.HasSuffix(first.Body, "Summary"))
	}

	if !hasSummary {
		t.Errorf("%s is not the address of the summary", summary)
	}
}

// checkSandboxReferences looks for links to users, issues and merge requests in what GitLab made of the notes.
func checkSandboxReferences(t *testing.T, client *Client, change forge.Change) {
	t.Helper()

	var answer struct {
		Data struct {
			Project struct {
				MergeRequest struct {
					Notes struct {
						Nodes []struct {
							BodyHTML string `json:"bodyHtml"`
							System   bool   `json:"system"`
						} `json:"nodes"`
					} `json:"notes"`
				} `json:"mergeRequest"`
			} `json:"project"`
		} `json:"data"`
	}

	_, err := client.api.GraphQL.Do(gitlab.GraphQLQuery{
		Query: `query($path: ID!, $iid: String!) { project(fullPath: $path) { mergeRequest(iid: $iid) {
			notes(first: 100) { nodes { bodyHtml system } } } } }`,
		Variables: map[string]any{"path": sandbox, "iid": strings.TrimPrefix(change.URL,
			"https://gitlab.com/"+sandbox+"/-/merge_requests/")},
	}, &answer, gitlab.WithContext(t.Context()))
	if err != nil {
		t.Fatal(err)
	}

	notes := answer.Data.Project.MergeRequest.Notes.Nodes
	if len(notes) < 6 {
		t.Fatalf("got the notes %+v", notes)
	}

	for _, note := range notes {
		for _, found := range []string{
			"data-reference-type", "<img", "a.example/b.png\"", `lang="mermaid"`, `lang="plantuml"`, `lang="json`,
			"js-render-suggestion\" lang=\"suggestion\"", "a.example/severity\"",
		} {
			if !note.System && strings.Contains(note.BodyHTML, found) {
				t.Errorf("GitLab found something to react to, %s: %s", found, note.BodyHTML)
			}
		}

		t.Log(note.BodyHTML)
	}
}

// TestSandboxErrors checks how the real GitLab refuses a wrong token and a number without a merge request.
func TestSandboxErrors(t *testing.T) {
	client, token := sandboxClient(t)

	if _, err := client.Change(t.Context(), sandbox, 999999); !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("got the error %v", err)
	}

	wrong, err := New("sandbox", "https://gitlab.com", "wrong")
	if err != nil {
		t.Fatal(err)
	}

	_, err = wrong.Change(t.Context(), sandbox, 1)
	if err == nil || !strings.Contains(err.Error(), "does not accept the token of the forge sandbox") {
		t.Errorf("got the error %v", err)
	}

	fetch := func(token string) error {
		_, err := gitrepo.Cache{Dir: t.TempDir()}.Fetch(context.Background(),
			gitrepo.Remote{URL: sandboxGit, Token: token}, strings.Repeat("1", 40))

		return err
	}

	if err := fetch("wrong"); err == nil || !strings.Contains(err.Error(), "the server refused the token") {
		t.Errorf("got the error %v", err)
	}

	if err := fetch(token); !errors.Is(err, gitrepo.ErrCommitGone) {
		t.Errorf("got the error %v", err)
	}
}
