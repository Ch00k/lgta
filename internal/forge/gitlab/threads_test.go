package gitlab

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/forge"
)

// note returns the JSON of a note written at this minute of the hour.
func note(id, minute int, author, extra string) string {
	authors := map[string]int{"me": 1, "ada": 2, "reporter": 3, "stranger": 4, "project_12_bot_0f3a": 5}

	return fmt.Sprintf(`{"id": %d, "body": "Note %d", "author": {"id": %d, "username": %q},
		"created_at": "2026-12-24T10:%02d:00.000Z"%s}`, id, id, authors[author], author, minute, extra)
}

// at returns the position of a note, on the line after the change and before it, as JSON.
func at(head, newLine, oldLine string) string {
	return `, "type": "DiffNote", "position": {"base_sha": "x", "start_sha": "x", "head_sha": "` + head + `",
		"position_type": "text", "old_path": "old.go", "new_path": "new.go", "new_line": ` + newLine +
		`, "old_line": ` + oldLine + `}`
}

// TestThreads reads two pages of discussions of every kind, and tells apart who wrote in them and who resolved them.
func TestThreads(t *testing.T) {
	const (
		resolved = `, "resolvable": true, "resolved": true, "resolved_by": {"id": 2}`
		accepted = `, "resolvable": true, "resolved": true, "resolved_by": {"id": 4}`
		byBot    = `, "resolvable": true, "resolved": true, "resolved_by": {"id": 5, "username": "project_12_bot_0f3a"}`
		orphaned = `, "resolvable": true, "resolved": true, "resolved_by": null`
		open     = `, "resolvable": true, "resolved": false`
	)

	discussion := func(id string, notes ...string) string {
		return `{"id": "` + id + `", "individual_note": false, "notes": [` + strings.Join(notes, ",") + `]}`
	}
	pages := map[string]string{
		"1": strings.Join([]string{
			discussion("later", note(30, 9, "me", at(headSHA, "12", "null")+open)),
			discussion("system", note(31, 1, "me", `, "system": true`)),
			discussion("internal", note(32, 1, "ada", `, "internal": true`)),
			discussion("removed", note(33, 3, "me", at(headSHA, "null", "5")+resolved),
				note(34, 4, "stranger", resolved), note(35, 5, "ada", `, "system": true`)),
		}, ","),
		"2": strings.Join([]string{
			discussion("outdated", note(36, 2, "reporter", at(startSHA, "12", "null")+resolved),
				note(37, 6, "ada", open)),
			discussion("comment", note(38, 1, "ada", "")),
			discussion("accepted", note(39, 10, "me", resolved), note(40, 11, "stranger", accepted)),
			discussion("orphaned", note(41, 12, "me", orphaned)),
			discussion("bot", note(42, 13, "me", byBot), note(43, 14, "project_12_bot_0f3a", byBot)),
		}, ","),
	}

	client := newServer(t, map[string]http.HandlerFunc{
		app + "/merge_requests/7/discussions": func(w http.ResponseWriter, r *http.Request) {
			page := r.URL.Query().Get("page")
			if page == "1" {
				w.Header().Set("X-Next-Page", "2")
			}

			_, _ = fmt.Fprintf(w, "[%s]", pages[page])
		},
		api + "/user":          answer(`{"id": 1, "username": "me"}`),
		app + "/members/all/1": answer(`{"id": 1, "access_level": 50}`),
		app + "/members/all/2": answer(`{"id": 2, "access_level": 30}`),
		app + "/members/all/3": answer(`{"id": 3, "access_level": 20}`),
		app + "/members/all/5": answer(`{"id": 5, "access_level": 30}`),
	})

	got, err := client.Threads(
		t.Context(),
		forge.Change{
			Repo:    "octo/tools/app",
			Number:  7,
			URL:     "https://gitlab.com/x/-/merge_requests/7",
			HeadSHA: headSHA,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	comment := func(id, minute int, author string, own, member bool) forge.Comment {
		return forge.Comment{
			Author: author, Own: own, Member: member, Body: fmt.Sprintf("Note %d", id),
			CreatedAt: time.Date(2026, 12, 24, 10, minute, 0, 0, time.UTC),
		}
	}
	link := "https://gitlab.com/x/-/merge_requests/7#note_"
	want := []forge.Thread{
		{
			ID:           "comment",
			URL:          link + "38",
			Unresolvable: true,
			Comments:     []forge.Comment{comment(38, 1, "ada", false, true)},
		},
		{ID: "outdated", URL: link + "36", File: "new.go", Comments: []forge.Comment{
			comment(36, 2, "reporter", false, false), comment(37, 6, "ada", false, true),
		}},
		{
			ID:           "removed",
			URL:          link + "33",
			File:         "new.go",
			Line:         5,
			BeforeChange: true,
			Resolved:     true,
			Comments: []forge.Comment{
				comment(33, 3, "me", true, true), comment(34, 4, "stranger", false, false),
			},
		},
		{ID: "later", URL: link + "30", File: "new.go", Line: 12, Comments: []forge.Comment{
			comment(30, 9, "me", true, true),
		}},
		{ID: "accepted", URL: link + "39", Comments: []forge.Comment{
			comment(39, 10, "me", true, true), comment(40, 11, "stranger", false, false),
		}},
		{ID: "orphaned", URL: link + "41", Comments: []forge.Comment{comment(41, 12, "me", true, true)}},
		{ID: "bot", URL: link + "42", Comments: []forge.Comment{
			comment(42, 13, "me", true, true), comment(43, 14, "project_12_bot_0f3a", false, false),
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// TestThreadsWithoutMembers checks that nobody counts as a stranger or a member when the token cannot tell.
func TestThreadsWithoutMembers(t *testing.T) {
	client := newServer(t, map[string]http.HandlerFunc{
		app + "/merge_requests/7/discussions": answer(`[{"id": "a", "notes": [` + note(1, 1, "ada", "") + `]}]`),
		api + "/user":                         answer(`{"id": 1, "username": "me"}`),
		app + "/members/all/2": refuse(http.StatusForbidden, `{"error": "insufficient_granular_scope",
			"error_description": "Access denied: This operation requires a fine-grained personal access token with the `+
			`following project permissions: [Member: Read]."}`),
	})

	_, err := client.Threads(t.Context(), forge.Change{Repo: "octo/tools/app", Number: 7})
	if err == nil || !strings.Contains(err.Error(), "give it the project permissions: [Member: Read]") {
		t.Errorf("got the error %v", err)
	}
}

// TestResolve resolves a thread, and checks the error when GitLab does not let the token do it.
func TestResolve(t *testing.T) {
	const path = app + "/merge_requests/7/discussions/d1"

	change := forge.Change{Repo: "octo/tools/app", Number: 7}
	isResolved := false

	client := newServer(t, map[string]http.HandlerFunc{path: func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		isResolved = r.Method == http.MethodPut && strings.Contains(string(body), `"resolved":true`)
		_, _ = fmt.Fprint(w, "{}")
	}})
	if err := client.Resolve(t.Context(), change, "d1"); err != nil || !isResolved {
		t.Errorf("got %v", err)
	}

	client = newServer(t, map[string]http.HandlerFunc{path: refuse(http.StatusForbidden, `{"message": "403"}`)})
	if err := client.Resolve(t.Context(), change, "d1"); !errors.As(err, new(*forge.PermissionError)) {
		t.Errorf("without the permission: got %v", err)
	}
}
