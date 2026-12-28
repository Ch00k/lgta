package github

import (
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/forge"
)

const graphPath = "/api/graphql"

var testChange = forge.Change{Repo: "octo/app", Number: 7}

// graph answers a GraphQL query with the data for the list that it asks for, or for the list and the cursor.
func graph(t *testing.T, answers map[string]string) http.HandlerFunc {
	t.Helper()

	return func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string
			Variables map[string]any
		}

		if err := json.UnmarshalRead(r.Body, &request, json.MatchCaseInsensitiveNames(true)); err != nil {
			t.Errorf("reading the query: %v", err)
		}

		_, rest, _ := strings.Cut(request.Query, "list: ")
		name, _, _ := strings.Cut(rest, "(")

		if cursor, ok := request.Variables["cursor"]; ok {
			name = fmt.Sprintf("%s after %s", name, cursor)
		}

		root := "thread"
		if id, ok := request.Variables["id"]; ok {
			name = fmt.Sprintf("%s of %s", name, id)
		} else if strings.Contains(request.Query, "viewer {") {
			root = "viewer"
		} else {
			root = "pull"

			if v := request.Variables; v["owner"] != "octo" || v["repo"] != "app" || v["number"] != 7.0 {
				t.Errorf("the query is about %v", v)
			}
		}

		found, ok := answers[name]
		if !ok {
			t.Errorf("unexpected query for %s", name)
		}

		data := fmt.Sprintf(`{%q: {"list": %s}}`, root, found)
		if root == "pull" {
			data = `{"repository": ` + data + `}`
		}

		_, _ = fmt.Fprintf(w, `{"data": %s}`, data)
	}
}

// nodes returns a page of a list. With a cursor, there are more pages.
func nodes(cursor string, nodes ...string) string {
	return fmt.Sprintf(`{"nodes": [%s], "pageInfo": {"hasNextPage": %t, "endCursor": %q}}`,
		strings.Join(nodes, ","), cursor != "", cursor)
}

// commentBy returns the JSON of a comment that was written in this minute, with the given extra fields.
func commentBy(author, association string, minute int, extra string) string {
	return fmt.Sprintf(`{"id": "c%d", "url": "https://github.com/c%d", "body": "Text %d",
		"publishedAt": "2026-12-01T10:%02d:00Z", "authorAssociation": %q, "author": %s%s}`,
		minute, minute, minute, minute, association, author, extra)
}

// TestThreads reads threads, comments and reviews over several pages, with everything that must be left out: drafts and
// reviews without text.
func TestThreads(t *testing.T) {
	const (
		ada     = `{"login": "ada", "__typename": "User"}`
		bot     = `{"login": "helper", "__typename": "Bot"}`
		pending = `, "state": "PENDING", "publishedAt": null`
	)

	thread := func(id, line, comments string) string {
		return fmt.Sprintf(
			`{"id": %q, "path": "a.go", "line": %s, "diffSide": "LEFT", "isResolved": %t, "resolvedBy": {"login": "ada"},
			"pullRequest": {"author": {"login": "bob"}}, "comments": %s}`,
			id,
			line,
			line == "null",
			comments,
		)
	}

	client := newServer(t, map[string]http.HandlerFunc{graphPath: graph(t, map[string]string{
		"reviewThreads": nodes("p2",
			thread("t1", "12", nodes("more", commentBy(ada, "CONTRIBUTOR", 5, "")))),
		"comments after more of t1": nodes("more2", commentBy(ada, "OWNER", 6, `, "viewerDidAuthor": true`)),
		"comments after more2 of t1": nodes("",
			commentBy(bot, "MEMBER", 8, ""), commentBy(ada, "OWNER", 0, pending)),
		"reviewThreads after p2": nodes("",
			thread("t2", "null", nodes("", commentBy(ada, "MEMBER", 1, ""))),
			thread("t3", "3", nodes("", commentBy(ada, "OWNER", 0, pending)))),
		"comments":          nodes("g2", commentBy("null", "OWNER", 9, "")),
		"comments after g2": nodes("", commentBy(ada, "COLLABORATOR", 3, `, "isMinimized": true`)),
		"reviews": nodes("",
			commentBy(ada, "FIRST_TIME_CONTRIBUTOR", 2, `, "state": "APPROVED"`),
			commentBy(ada, "OWNER", 4, `, "state": "COMMENTED", "body": " "`),
			commentBy(ada, "OWNER", 0, pending)),
	})})

	got, err := client.Threads(t.Context(), testChange)
	if err != nil {
		t.Fatal(err)
	}

	comment := func(author string, minute int, own, member bool) forge.Comment {
		return forge.Comment{
			Author: author, Own: own, Member: member, Body: fmt.Sprintf("Text %d", minute),
			CreatedAt: time.Date(2026, 12, 1, 10, minute, 0, 0, time.UTC),
		}
	}
	want := []forge.Thread{
		{
			ID: "t2", URL: "https://github.com/c1", File: "a.go", Resolved: true,
			Comments: []forge.Comment{comment("ada", 1, false, true)},
		},
		{ID: "c2", URL: "https://github.com/c2", Comments: []forge.Comment{comment("ada", 2, false, false)}},
		{
			ID: "c3", URL: "https://github.com/c3", Resolved: true,
			Comments: []forge.Comment{comment("ada", 3, false, true)},
		},
		{
			ID:           "t1",
			URL:          "https://github.com/c5",
			File:         "a.go",
			Line:         12,
			BeforeChange: true,
			Comments: []forge.Comment{
				comment("ada", 5, false, false), comment("ada", 6, true, true), comment("helper[bot]", 8, false, false),
			},
		},
		{ID: "c9", URL: "https://github.com/c9", Comments: []forge.Comment{comment("ghost", 9, false, false)}},
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// TestIsSettled checks that it does not count when a stranger resolves a thread on their own pull request.
func TestIsSettled(t *testing.T) {
	const byAda = `"isResolved": true, "resolvedBy": {"login": "ada"}, "pullRequest": `

	for thread, want := range map[string]bool{
		`"isResolved": false`: false,
		`"isResolved": true, "resolvedBy": null, "pullRequest": {"author": null}`: false,
		byAda + `{"author": {"login": "bob"}, "authorAssociation": "NONE"}`:       true,
		byAda + `{"author": null}`: true,
		`"isResolved": true, "resolvedBy": {"login": "a[bot]"}, "pullRequest": {"author": {"login": "a", "__typename": "Bot"}}`: false,
		byAda + `{"author": {"login": "ada"}, "authorAssociation": "CONTRIBUTOR"}`:                                              false,
		byAda + `{"author": {"login": "ada"}, "authorAssociation": "MEMBER"}`:                                                   true,
		byAda + `{"author": {"login": "ada", "__typename": "Bot"}, "authorAssociation": "MEMBER"}`:                              false,
		byAda + `{"author": {"login": "ada"}, "authorAssociation": "CONTRIBUTOR", "viewerDidAuthor": true}`:                     true,
	} {
		var read reviewThread
		if err := json.Unmarshal([]byte("{"+thread+"}"), &read); err != nil {
			t.Fatal(err)
		}

		if got := read.isSettled(); got != want {
			t.Errorf("%s: got %t", thread, got)
		}
	}
}

// TestThreadsErrors checks the advice for each way in which GitHub refuses a query, which it does with status 200.
func TestThreadsErrors(t *testing.T) {
	failure := func(kind, message string) http.HandlerFunc {
		return answer(fmt.Sprintf(`{"data": {"repository": {"pull": null}}, "errors": [{"type": %q, "message": %q}]}`,
			kind, message))
	}

	tests := map[string]struct {
		answer http.HandlerFunc
		want   string
	}{
		"missing permission": {
			failure("FORBIDDEN", "Resource not accessible by personal access token"),
			"getting the comments on octo/app#7: the token of the forge work is not allowed to do this (Resource not " +
				"accessible by personal access token); give a fine-grained token the permission pull_requests=read",
		},
		"rate limit": {failure("RATE_LIMITED", "Too much"), "has used up its queries to GitHub"},
		"other":      {failure("", "Something is wrong"), "getting the comments on octo/app#7: Something is wrong"},
		"incomplete": {answer(`{"data": {"repository": {"pull": null}}}`), "lacks the comments on octo/app#7"},
		"bad token":  {refuse(http.StatusUnauthorized, `{"message": "Bad credentials"}`), "does not accept the token"},
		"outage":     {refuse(http.StatusBadGateway, "Oops"), "getting the comments on octo/app#7: "},
	}

	for name, test := range tests {
		client := newServer(t, map[string]http.HandlerFunc{graphPath: test.answer})

		if _, err := client.Threads(t.Context(), testChange); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: got the error %v, want one with %q", name, err, test.want)
		}
	}

	client := newServer(t, map[string]http.HandlerFunc{graphPath: failure("NOT_FOUND", "Could not resolve")})
	if _, err := client.Threads(t.Context(), testChange); !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("got the error %v for a pull request that does not exist", err)
	}
}

// TestResolve resolves a thread, and checks what is said when GitHub does not let the token do it.
func TestResolve(t *testing.T) {
	respond := func(text string, header ...string) *Client {
		return newServer(t, map[string]http.HandlerFunc{graphPath: func(w http.ResponseWriter, r *http.Request) {
			var request struct {
				Query     string            `json:"query"`
				Variables map[string]string `json:"variables"`
			}
			if err := json.UnmarshalRead(r.Body, &request); err != nil || request.Variables["id"] != "t1" ||
				!strings.Contains(request.Query, "resolveReviewThread(") {
				t.Errorf("got %+v, %v", request, err)
			}

			refuse(http.StatusOK, text, header...)(w, r)
		}})
	}

	if err := respond(`{"data": {"resolveReviewThread": {"thread": {"isResolved": true}}}}`).
		Resolve(t.Context(), testChange, "t1"); err != nil {
		t.Error(err)
	}

	const (
		sso    = "https://github.com/orgs/octo/sso?authorization_request=x"
		advice = "contents=write"
	)

	for message, test := range map[string]struct {
		header      []string
		want        string
		wantsAdvice bool
	}{
		"Resource not accessible by personal access token":                           {nil, "", true},
		"ada does not have the correct permissions to execute `ResolveReviewThread`": {nil, "", true},
		"Your token has not been granted the required scopes to execute this query.": {nil, "", true},
		"`octo` forbids access via a personal access token (classic).":               {nil, "", false},
		"Resource protected by organization SAML enforcement. You must grant your token access.": {
			[]string{"X-GitHub-SSO", "required; url=" + sso}, sso, false,
		},
	} {
		err := respond(fmt.Sprintf(`{"data": null, "errors": [{"type": "FORBIDDEN", "message": %q}]}`, message),
			test.header...).Resolve(t.Context(), testChange, "t1")
		want := cmp.Or(test.want, strings.TrimSuffix(message, "."))

		if !errors.As(err, new(*forge.PermissionError)) || !strings.Contains(err.Error(), want) ||
			strings.Contains(err.Error(), advice) != test.wantsAdvice {
			t.Errorf("%s: got %v", message, err)
		}
	}

	err := respond(`{"data": null, "errors": [{"type": "NOT_FOUND", "message": "No."}]}`).
		Resolve(t.Context(), testChange, "t1")
	if !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("without the thread: got %v", err)
	}
}
