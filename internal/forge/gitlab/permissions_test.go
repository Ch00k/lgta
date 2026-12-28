package gitlab

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/forge"
)

// TestLogin reads the name of the account.
func TestLogin(t *testing.T) {
	client := newServer(t, map[string]http.HandlerFunc{api + "/user": answer(`{"id": 1, "username": "ada"}`)})

	if login, err := client.Login(t.Context()); err != nil || login != "ada" {
		t.Errorf("got %q, %v", login, err)
	}
}

// TestPermissions checks what the answers of GitLab say about a token. The requests that write must name a merge request
// and a commit that cannot exist, which newServer answers with "not found".
func TestPermissions(t *testing.T) {
	const git = "/gitlab/octo/tools/app.git/info/refs"

	denied := func(permission string) http.HandlerFunc {
		return refuse(
			http.StatusForbidden,
			`{"error": "insufficient_granular_scope", "error_description": "This operation `+
				`requires a fine-grained personal access token with the following project permissions: [`+permission+`]."}`,
		)
	}

	var (
		merges  = app + "/merge_requests"
		commits = app + "/repository/commits"
		drafts  = merges + "/0/draft_notes"
		status  = app + "/statuses/0000000000000000000000000000000000000000"
	)

	tests := map[string]struct {
		changed map[string]http.HandlerFunc
		want    map[forge.Action][]string // a part of each refusal
	}{
		"everything": {nil, nil},
		"some": {
			map[string]http.HandlerFunc{
				drafts: denied("Draft Note: Create"), drafts + "/bulk_publish": denied("Draft Note: Publish"),
				merges + "/0/notes": denied("Draft Note: Create"), status: denied("Commit Status: Create"),
				merges + "/0/discussions/0": denied("Merge Request: Update"),
			},
			map[forge.Action][]string{
				forge.ActionPostReviews: {"[Draft Note: Create]", "[Draft Note: Publish]"},
				forge.ActionSetStatuses: {"[Commit Status: Create]"},

				forge.ActionResolveThreads: {"[Merge Request: Update]"},
			},
		},
		"no merge requests": {
			map[string]http.HandlerFunc{merges: denied("Merge Request: Read")},
			map[forge.Action][]string{forge.ActionReadChanges: {"[Merge Request: Read]"}},
		},
		"no access with git": {
			map[string]http.HandlerFunc{git: refuse(http.StatusUnauthorized, "")},
			map[forge.Action][]string{forge.ActionReadCode: {"git cannot fetch the code"}},
		},
		"renamed": {
			map[string]http.HandlerFunc{git: refuse(http.StatusMovedPermanently, "", "Location", commits)},
			map[forge.Action][]string{forge.ActionReadCode: {"redirects to another address"}},
		},
	}

	for name, test := range tests {
		answers := map[string]http.HandlerFunc{merges: answer("[]"), commits: answer("[]"), git: answer("ok")}
		for path, response := range test.changed {
			answers[path] = response
		}

		permissions, err := newServer(t, answers).Permissions(t.Context(), "octo/tools/app")
		if err != nil || len(permissions) != 5 {
			t.Errorf("%s: got %+v, %v", name, permissions, err)
		}

		for _, permission := range permissions {
			if !slices.EqualFunc(permission.Refusals, test.want[permission.Action], strings.Contains) {
				t.Errorf("%s: got %+v, want refusals with %q", name, permission, test.want[permission.Action])
			}
		}
	}

	if _, err := newServer(t, nil).Permissions(t.Context(), "octo/tools/app"); !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("without the project: got the error %v", err)
	}
}
