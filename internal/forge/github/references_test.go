package github

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	api "github.com/google/go-github/v94/github"

	"github.com/Ch00k/lgta/internal/forge"
)

// TestFindReferences checks which texts count as references to repositories of the owner octo, for the pull request
// octo/app#7.
func TestFindReferences(t *testing.T) {
	client, err := New("work", "https://github.com/", "x")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		text string
		want []forge.Ref
	}{
		{"Fixes #1, #2 and (#1).", []forge.Ref{{Repo: "octo/app", Number: 1}, {Repo: "octo/app", Number: 2}}},
		{"See Octo/lib.go#3", []forge.Ref{{Repo: "Octo/lib.go", Number: 3}}},
		{
			"https://github.com/octo/lib/pull/4/files#diff-5, [x](https://GitHub.com/octo/app/issues/6)",
			[]forge.Ref{{Repo: "octo/lib", Number: 4}, {Repo: "octo/app", Number: 6}},
		},
		{"This one: #7, octo/app#7, https://github.com/octo/app/pull/7", nil},
		{"Another owner: evil/app#1, https://github.com/evil/app/pull/1", nil},
		{"Another host: https://evil.example/octo/app/pull/1, https://evil.example/octo/app#1", nil},
		{"No reference: a#1, &#39; #1a2b3c, #fff, #99999999999999999999, octo/../x#1, octo/..#1", nil},
	}

	for _, test := range tests {
		got := client.findReferences(forge.Change{Repo: "octo/app", Number: 7, Description: test.text})
		if !slices.Equal(got, test.want) {
			t.Errorf("%q: got %v, want %v", test.text, got, test.want)
		}
	}
}

// reference returns the JSON of a pull request or an issue on a server.
func reference(client *Client, path, title string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		answer(`{"html_url": "`+client.site.String()+path+`", "title": "`+title+`", "body": "Text"}`)(w, r)
	}
}

func repository(name, owner, private string) http.HandlerFunc {
	return answer(`{"full_name": "` + name + `", "owner": {"login": "` + owner + `"}, "private": ` + private + `}`)
}

// TestOpenness checks the order of the kinds of repository.
func TestOpenness(t *testing.T) {
	private := &api.Repository{Private: new(true)}
	internal := &api.Repository{Private: new(true), Visibility: new("internal")}
	public := &api.Repository{Private: new(false)}

	if openness(private) >= openness(internal) || openness(internal) >= openness(public) {
		t.Errorf("got %d, %d and %d", openness(private), openness(internal), openness(public))
	}
}

// TestReferenced reads references of every kind: what the token cannot see, what belongs to somebody else by now, and
// what is private while the change is public must not be in the result.
func TestReferenced(t *testing.T) {
	const (
		description = "#1 #2 #3 #4 octo/lib#5 octo/secret#6 octo/sold#7 octo/hidden#8"
		repos       = "/api/v3/repos/octo/"
	)

	forbidden := refuse(http.StatusForbidden, `{"message": "Resource not accessible by personal access token"}`)
	answers := map[string]http.HandlerFunc{}
	client := newServer(t, answers)

	for path, answer := range map[string]http.HandlerFunc{
		"app":            repository("octo/app", "octo", "false"),
		"app/pulls/1":    reference(client, "/octo/app/pull/1", "Pull request"),
		"app/issues/2":   reference(client, "/octo/app/issues/2", "Issue"),
		"app/pulls/3":    forbidden,
		"app/issues/3":   forbidden,
		"app/issues/4":   reference(client, "/evil/app/issues/4", "Moved"),
		"lib":            repository("octo/lib", "octo", "false"),
		"lib/pulls/5":    reference(client, "/octo/lib/pull/5", "Library"),
		"secret":         repository("octo/secret", "octo", "true"),
		"secret/pulls/6": reference(client, "/octo/secret/pull/6", "Secret"),
		"sold":           repository("evil/sold", "evil", "false"),
		"sold/pulls/7":   reference(client, "/evil/sold/pull/7", "Sold"),
	} {
		answers[repos+path] = answer
	}

	titles := func(limit int) string {
		t.Helper()

		found, err := client.Referenced(t.Context(),
			forge.Change{Repo: "octo/app", Number: 9, Title: "Change", Description: description}, limit)
		if err != nil {
			t.Fatal(err)
		}

		var titles []string
		for _, reference := range found {
			titles = append(titles, reference.Title)
		}

		return strings.Join(titles, ", ")
	}

	if got := titles(10); got != "Pull request, Issue, Library" {
		t.Errorf("got %s", got)
	}

	if got := titles(1); got != "Pull request" {
		t.Errorf("with a limit of 1, got %s", got)
	}

	answers[repos+"app"] = repository("octo/app", "octo", "true")

	if got := titles(10); got != "Pull request, Issue, Library, Secret" {
		t.Errorf("from a private repository, got %s", got)
	}
}

// TestReferencedErrors checks that an outage is reported and does not lose the other references.
func TestReferencedErrors(t *testing.T) {
	answers := map[string]http.HandlerFunc{
		"/api/v3/repos/octo/app/pulls/1": refuse(http.StatusBadGateway, `{"message": "Bad gateway"}`),
	}
	client := newServer(t, answers)
	answers["/api/v3/repos/octo/app/pulls/2"] = reference(client, "/octo/app/pull/2", "Second")

	got, err := client.Referenced(t.Context(), forge.Change{Repo: "octo/app", Number: 9, Description: "#1 #2"}, 5)

	want := []forge.Reference{{URL: client.site.String() + "/octo/app/pull/2", Title: "Second", Description: "Text"}}
	if !slices.Equal(got, want) || err == nil || !strings.Contains(err.Error(), "getting octo/app#1") {
		t.Errorf("got %+v, %v", got, err)
	}
}
