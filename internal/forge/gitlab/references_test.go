package gitlab

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/forge"
)

// TestFindReferences checks which texts count as references within the top-level group octo, for the merge request
// octo/tools/app!7.
func TestFindReferences(t *testing.T) {
	client, err := New("work", "https://gitlab.com/", "x")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct{ text, want string }{
		{"Closes #1, !2, #7 and (#1).", "octo/tools/app#1 octo/tools/app!2 octo/tools/app#7"},
		{"See lib!3 and Octo/lib.go#4+ and octo/a/b!5", "octo/tools/lib!3 Octo/lib.go#4 octo/a/b!5"},
		{
			"https://gitlab.com/octo/lib/-/merge_requests/4/diffs#note_5, [x](https://GitLab.com/octo/a/b/-/issues/6)",
			"octo/lib!4 octo/a/b#6",
		},
		{"https://gitlab.com/octo/lib/-/work_items/8 https://gitlab.com/octo/lib/issues/9", "octo/lib#8 octo/lib#9"},
		{"This one: !7, app!7, https://gitlab.com/octo/tools/app/-/merge_requests/7", ""},
		{"Another group: evil/app#1, https://gitlab.com/evil/app/-/issues/1", ""},
		{"Another host: https://evil.example/octo/app/-/issues/1, https://evil.example/octo/app#1", ""},
		{"No reference: &#39; #1a2b3c, #fff, #99999999999999999999, octo/../x#1, octo/..#1, a != b", ""},
	}

	for _, test := range tests {
		var got []string

		for _, ref := range client.findReferences(
			forge.Change{Repo: "octo/tools/app", Number: 7, Description: test.text}) {
			got = append(got, ref.String())
		}

		if strings.Join(got, " ") != test.want {
			t.Errorf("%q: got %v, want %s", test.text, got, test.want)
		}
	}
}

// readable returns the JSON of a merge request or an issue.
func readable(path, title, extra string) http.HandlerFunc {
	return answer(`{"web_url": "https://gitlab.com/` + path + `", "title": "` + title + `", "description": "Text"` +
		extra + `}`)
}

// project returns the JSON of a project with this ID.
func project(id, path, visibility, extra string) http.HandlerFunc {
	return answer(`{"id": ` + id + `, "path_with_namespace": "` + path + `", "visibility": "` + visibility + `"` +
		extra + `}`)
}

// TestReferenced reads references of every kind: what the token cannot see, what belongs to somebody else by now, and
// what fewer people can see than the change must not be in the result.
func TestReferenced(t *testing.T) {
	const (
		description  = "!1 #2 #3 #4 octo/lib!5 octo/secret!6 octo/sold#7 octo/hidden#8 octo/closed#9 octo/inside#10 octo/lib#11"
		confidential = `, "confidential": true`
	)

	answers := map[string]http.HandlerFunc{}

	for path, answer := range map[string]http.HandlerFunc{
		"octo/app":           project("1", "octo/app", "public", ""),
		"1/merge_requests/1": readable("octo/app/-/merge_requests/1", "Merge request", ""),
		"1/issues/2":         readable("octo/app/-/issues/2", "Issue", ""),
		"1/issues/3":         refuse(http.StatusForbidden, `{"message": "403 Forbidden"}`),
		"1/issues/4":         readable("octo/app/-/issues/4", "Confidential", confidential),
		"octo/lib":           project("2", "octo/lib", "public", ""),
		"2/merge_requests/5": readable("octo/lib/-/merge_requests/5", "Library", ""),
		"2/issues/11":        readable("octo/lib/-/issues/11", "Confidential elsewhere", confidential),
		"octo/secret":        project("3", "octo/secret", "private", ""),
		"3/merge_requests/6": readable("octo/secret/-/merge_requests/6", "Secret", ""),
		"octo/sold":          project("4", "evil/sold", "public", ""),
		"4/issues/7":         readable("evil/sold/-/issues/7", "Sold", ""),
		"octo/closed":        project("5", "octo/closed", "public", `, "issues_access_level": "private"`),
		"5/issues/9":         readable("octo/closed/-/issues/9", "For members", ""),
		"octo/inside":        project("6", "octo/inside", "internal", ""),
		"6/issues/10":        readable("octo/inside/-/issues/10", "Internal", ""),
	} {
		answers[api+"/projects/"+path] = answer
	}

	client := newServer(t, answers)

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

	if got := titles(20); got != "Merge request, Issue, Library" {
		t.Errorf("got %s", got)
	}

	if got := titles(1); got != "Merge request" {
		t.Errorf("with a limit of 1, got %s", got)
	}

	answers[api+"/projects/octo/app"] = project("1", "octo/app", "internal", "")

	if got := titles(20); got != "Merge request, Issue, Library, Internal" {
		t.Errorf("from an internal project, got %s", got)
	}

	answers[api+"/projects/octo/app"] = project("1", "octo/app", "public", `, "merge_requests_access_level": "private"`)

	if got := titles(20); got != "Merge request, Issue, Confidential, Library, Secret, For members, Internal" {
		t.Errorf("from merge requests for members only, got %s", got)
	}
}

// TestReferencedErrors checks that an outage is reported and does not lose the other references.
func TestReferencedErrors(t *testing.T) {
	client := newServer(t, map[string]http.HandlerFunc{
		api + "/projects/octo/app":           project("1", "octo/app", "private", ""),
		api + "/projects/1/merge_requests/1": refuse(http.StatusBadGateway, `{"message": "Bad gateway"}`),
		api + "/projects/1/merge_requests/2": readable("octo/app/-/merge_requests/2", "Second", ""),
	})

	got, err := client.Referenced(t.Context(), forge.Change{Repo: "octo/app", Number: 9, Description: "!1 !2"}, 5)

	want := []forge.Reference{
		{URL: "https://gitlab.com/octo/app/-/merge_requests/2", Title: "Second", Description: "Text"},
	}
	if !slices.Equal(got, want) || err == nil || !strings.Contains(err.Error(), "getting octo/app!1") {
		t.Errorf("got %+v, %v", got, err)
	}
}

// TestReferencedWithoutProject checks that a token that cannot read the project of the change gives an error, because
// then nothing says what has to stay out.
func TestReferencedWithoutProject(t *testing.T) {
	client := newServer(t, map[string]http.HandlerFunc{
		api + "/projects/octo/app": refuse(http.StatusForbidden, `{"error": "insufficient_granular_scope",
			"error_description": "It requires a token with the following project permissions: [Project: Read]."}`),
	})

	change := forge.Change{Repo: "octo/app", Number: 9, Description: "!1 !2"}
	if _, err := client.Referenced(t.Context(), change, 5); err == nil ||
		!strings.Contains(
			err.Error(),
			"getting the project octo/app",
		) || !strings.Contains(err.Error(), "[Project: Read]") {
		t.Errorf("got the error %v", err)
	}

	change.Description = "None"
	if _, err := client.Referenced(t.Context(), change, 5); err != nil {
		t.Errorf("without references, got the error %v", err)
	}
}
