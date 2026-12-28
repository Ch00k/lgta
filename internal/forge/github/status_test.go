package github

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/forge"
)

const (
	statusPath     = "/api/v3/repos/octo/app/statuses/" + headSHA
	statusListPath = "/api/v3/repos/octo/app/commits/" + headSHA + "/statuses"
)

var claimed = forge.Change{
	Repo: "octo/app", Number: 7, URL: "https://github.com/octo/app/pull/7", HeadSHA: headSHA,
}

// status returns the JSON of a commit status that was written in the minute of its ID.
func status(id int, context, state, extra string) string {
	return fmt.Sprintf(`{"id": %d, "context": %q, "state": %q, "description": "Text %d",
		"created_at": "2026-12-01T10:%02d:00Z"%s}`, id, context, state, id, id, extra)
}

// TestSetStatus checks what goes to GitHub, and that a long description is cut.
func TestSetStatus(t *testing.T) {
	var sent []map[string]any

	written := answer(status(1, "lgta", "success", ""))
	client := newServer(t, map[string]http.HandlerFunc{statusPath: record(t, &sent, written, written, written)})

	for _, status := range []forge.Status{
		{State: forge.StatusPending, Description: strings.Repeat("ż", 141)},
		{State: forge.StatusSuccess, Description: "3 findings", TargetURL: "https://github.com/octo/app/pull/7"},
		{State: forge.StatusStopped, Description: "Stopped"},
	} {
		if err := client.SetStatus(t.Context(), claimed, headSHA, status); err != nil {
			t.Fatal(err)
		}
	}

	want := []map[string]any{
		{"state": "pending", "context": "lgta", "description": strings.Repeat("ż", 137) + "..."},
		{
			"state": "success", "context": "lgta", "description": "3 findings",
			"target_url": "https://github.com/octo/app/pull/7",
		},
		{"state": "error", "context": "lgta", "description": "Stopped"},
	}
	if fmt.Sprint(sent) != fmt.Sprint(want) {
		t.Errorf("got  %v\nwant %v", sent, want)
	}
}

// TestStatus finds the newest status of lgta on the second page, after those of other tools.
func TestStatus(t *testing.T) {
	first := "[" + strings.Repeat(status(9, "ci", "success", "")+",", 99) + status(8, "Lgta", "failure", "") + "]"
	second := "[" + strings.Join([]string{
		status(4, "lgta", "success", `, "target_url": "https://github.com/octo/app/pull/71#1"`),
		status(
			3,
			"lgta",
			"error",
			`, "target_url": "https://github.com/octo/app/pull/7"`,
		),
		status(2, "lgta", "pending", ""),
	}, ",") + "]"

	var client *Client

	client = newServer(t, map[string]http.HandlerFunc{
		statusListPath: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "2" {
				_, _ = fmt.Fprint(w, second)
				return
			}

			w.Header().Set("Link", fmt.Sprintf(`<%s%s?page=2>; rel="next"`, client.site, statusListPath))
			_, _ = fmt.Fprint(w, first)
		},
	})

	got, err := client.Status(t.Context(), claimed, headSHA)
	want := forge.Status{
		State: forge.StatusStopped, Description: "Text 3", TargetURL: claimed.URL, ID: 3,
		At: time.Date(2026, 12, 1, 10, 3, 0, 0, time.UTC),
	}

	if err != nil || got != want {
		t.Errorf("got  %+v, %v\nwant %+v", got, err, want)
	}

	client = newServer(t, map[string]http.HandlerFunc{statusListPath: answer("[]")})
	if got, err := client.Status(t.Context(), claimed, headSHA); err != nil || got != (forge.Status{}) {
		t.Errorf("without a status: got %+v, %v", got, err)
	}
}

// TestClaim checks who gets the review, by what is on the commit after the client has written its status 5.
func TestClaim(t *testing.T) {
	own := status(5, "lgta", "pending", "")

	tests := map[string]struct {
		list     []string
		leftover int64
		holder   int64
	}{
		"alone":               {[]string{own}, 0, 5},
		"first":               {[]string{status(6, "lgta", "pending", ""), own}, 0, 5},
		"second":              {[]string{own, status(4, "lgta", "pending", "")}, 0, 4},
		"beside another tool": {[]string{own, status(4, "ci", "pending", "")}, 0, 5},
		"after a review":      {[]string{own, status(4, "lgta", "success", "")}, 0, 5},
		"after a crash":       {[]string{own, status(4, "lgta", "pending", "")}, 4, 5},
		"second after a crash": {
			[]string{own, status(4, "lgta", "pending", ""), status(3, "lgta", "pending", "")},
			3,
			4,
		},
		"own not there yet": {[]string{status(6, "lgta", "pending", "")}, 0, 5},
		"the other finished already": {
			[]string{status(6, "lgta", "success", ""), own, status(4, "lgta", "pending", "")},
			0,
			6,
		},
	}

	for name, test := range tests {
		var sent []map[string]any

		client := newServer(t, map[string]http.HandlerFunc{
			statusPath:     record(t, &sent, answer(own)),
			statusListPath: answer("[" + strings.Join(test.list, ",") + "]"),
		})

		holder, won, err := client.Claim(t.Context(), claimed, forge.Status{Description: "Reviewing"}, test.leftover)
		if err != nil || holder.ID != test.holder || won != (test.holder == 5) {
			t.Errorf("%s: got %+v, %t, %v", name, holder, won, err)
		}

		if len(sent) != 1 || sent[0]["state"] != "pending" {
			t.Errorf("%s: sent %v", name, sent)
		}
	}
}

// TestClaimErrors checks that the caller learns about a status that it has to clean up.
func TestClaimErrors(t *testing.T) {
	own, old := status(5, "lgta", "pending", ""), status(4, "lgta", "pending", "")
	failure := refuse(http.StatusBadGateway, "Oops")

	looks := 0
	later := func(w http.ResponseWriter, r *http.Request) {
		if looks++; looks < 3 {
			failure(w, r)
		} else {
			_, _ = fmt.Fprint(w, "["+own+","+old+"]")
		}
	}

	for name, test := range map[string]struct{ write, after http.HandlerFunc }{
		"the others are unknown": {answer(own), failure},
		"the answer is lost":     {failure, answer("[" + own + "," + old + "]")},
		"several answers are":    {failure, later},
	} {
		written := false
		client := newServer(t, map[string]http.HandlerFunc{
			statusPath: func(w http.ResponseWriter, r *http.Request) {
				written = true

				test.write(w, r)
			},
			statusListPath: func(w http.ResponseWriter, r *http.Request) {
				if written {
					test.after(w, r)
				} else {
					_, _ = fmt.Fprint(w, "["+old+"]")
				}
			},
		})
		client.settle = 0

		holder, won, err := client.Claim(t.Context(), claimed, forge.Status{}, 0)
		if err == nil || won || holder.ID != 5 {
			t.Errorf("%s: got %+v, %t, %v", name, holder, won, err)
		}
	}

	client := newServer(t, map[string]http.HandlerFunc{
		statusPath: refuse(http.StatusForbidden, "{}"), statusListPath: answer("[]"),
	})

	holder, won, err := client.Claim(t.Context(), claimed, forge.Status{}, 0)
	if _, ok := errors.AsType[*forge.PermissionError](err); !ok || won || holder.ID != 0 {
		t.Errorf("without the permission: got %+v, %t, %v", holder, won, err)
	}
}

// TestClaimCancelled checks that a claim that is cancelled while it is written goes on, so that the caller knows of it.
func TestClaimCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	own := status(5, "lgta", "pending", "")
	client := newServer(t, map[string]http.HandlerFunc{
		statusPath: func(w http.ResponseWriter, _ *http.Request) {
			cancel()

			_, _ = fmt.Fprint(w, own)
		},
		statusListPath: answer("[" + own + "]"),
	})

	if holder, won, err := client.Claim(ctx, claimed, forge.Status{}, 0); err != nil || !won || holder.ID != 5 {
		t.Errorf("got %+v, %t, %v", holder, won, err)
	}

	if _, _, err := client.Claim(ctx, claimed, forge.Status{}, 0); !errors.Is(err, context.Canceled) {
		t.Errorf("after the cancellation: got the error %v", err)
	}
}

// TestStatusErrors checks that a missing permission can be told from other problems.
func TestStatusErrors(t *testing.T) {
	const message = `{"message": "Resource not accessible by personal access token"}`

	tests := map[string]struct {
		answer     http.HandlerFunc
		permission bool
		write      string
		read       string
	}{
		"fine-grained token": {
			refuse(http.StatusForbidden, message, "X-Accepted-GitHub-Permissions", "statuses=write"), true,
			"give it the permission statuses=write", "give it the permission statuses=write",
		},
		"hidden": {refuse(http.StatusNotFound, "{}"), true, "or a classic one the scope repo", ""},
		"outage": {
			refuse(http.StatusBadGateway, "Oops"),
			false,
			"writing the commit status of",
			"getting the commit status of",
		},
	}

	for name, test := range tests {
		client := newServer(t, map[string]http.HandlerFunc{statusPath: test.answer, statusListPath: test.answer})

		err := client.SetStatus(t.Context(), claimed, headSHA, forge.Status{State: forge.StatusSuccess})
		if _, ok := errors.AsType[*forge.PermissionError](err); err == nil || ok != test.permission ||
			!strings.Contains(err.Error(), test.write) {
			t.Errorf("%s: got the error %v", name, err)
		}

		if _, err := client.Status(
			t.Context(),
			claimed,
			headSHA,
		); err == nil ||
			!strings.Contains(err.Error(), test.read) {
			t.Errorf("%s: got the error %v", name, err)
		}
	}
}

// TestPermissions checks what the answers of GitHub say about a token. The requests that write must be ones that GitHub
// can never accept.
func TestPermissions(t *testing.T) {
	const (
		app        = "/api/v3/repos/octo/app"
		noStatus   = app + "/statuses/0000000000000000000000000000000000000000"
		noBranch   = app + "/git/refs"
		found      = `{"full_name": "octo/app", "permissions": {"push": true}}`
		foundRead  = `{"full_name": "octo/app", "permissions": {"push": false}}`
		notAllowed = `{"message": "Resource not accessible by personal access token"}`
	)

	invalid := refuse(http.StatusUnprocessableEntity, `{"message": "Validation Failed"}`)
	denied := refuse(http.StatusForbidden, notAllowed, "X-Accepted-GitHub-Permissions", "x=write")
	hidden := refuse(http.StatusNotFound, "{}")
	git := "/octo/app.git/info/refs"

	all := map[string]http.HandlerFunc{
		app: answer(found), app + "/commits": answer("[]"), git: answer("ok"),
		app + "/pulls": func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				_, _ = fmt.Fprint(w, "[]")
				return
			}

			var body map[string]any
			if err := json.UnmarshalRead(r.Body, &body); err != nil || len(body) > 0 {
				t.Errorf("the pull request is %v, %v", body, err)
			}

			invalid(w, r)
		},
		noStatus: invalid, noBranch: invalid,
	}

	tests := map[string]struct {
		changed map[string]http.HandlerFunc
		want    map[forge.Action]string // a part of the refusal
	}{
		"everything":       {nil, nil},
		"empty repository": {map[string]http.HandlerFunc{app + "/commits": refuse(http.StatusConflict, "{}")}, nil},
		"nothing": {
			map[string]http.HandlerFunc{
				app + "/commits": denied,
				app + "/pulls":   denied,
				noStatus:         denied,
				noBranch:         denied,
			},
			map[forge.Action]string{
				forge.ActionReadChanges: "reading pull requests: the token of the forge work is not allowed to do this " +
					"(Resource not accessible by personal access token); give it the permission x=write",
				forge.ActionReadCode:    "reading the code",
				forge.ActionPostReviews: "posting reviews",
				forge.ActionSetStatuses: "setting commit statuses",

				forge.ActionResolveThreads: "resolving threads, for which GitHub wants write access to the code: ",
			},
		},
		"no statuses": {
			map[string]http.HandlerFunc{noStatus: denied}, map[forge.Action]string{forge.ActionSetStatuses: "x=write"},
		},
		"no write access to the code": {
			map[string]http.HandlerFunc{
				noBranch: denied,
			},
			map[forge.Action]string{forge.ActionResolveThreads: "x=write"},
		},
		"classic token": {
			map[string]http.HandlerFunc{noBranch: denied, app: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-OAuth-Scopes", "repo")
				answer(found)(w, r)
			}}, nil,
		},
		"classic without the scope": {
			map[string]http.HandlerFunc{noStatus: hidden},
			map[forge.Action]string{forge.ActionSetStatuses: "a classic token needs the scope repo"},
		},
		"no push access": {
			map[string]http.HandlerFunc{app: answer(foundRead)},
			map[forge.Action]string{
				forge.ActionSetStatuses:    "cannot push to octo/app",
				forge.ActionResolveThreads: "cannot push to octo/app",
			},
		},
		"no access with git": {
			map[string]http.HandlerFunc{git: refuse(http.StatusForbidden, "")},
			map[forge.Action]string{forge.ActionReadCode: "git cannot fetch the code"},
		},
	}

	for name, test := range tests {
		answers := maps.Clone(all)
		maps.Copy(answers, test.changed)

		permissions, err := newServer(t, answers).Permissions(t.Context(), "octo/app")
		if err != nil || len(permissions) != 5 {
			t.Errorf("%s: got %+v, %v", name, permissions, err)
		}

		for _, permission := range permissions {
			want, refused := test.want[permission.Action]
			if refused != (len(permission.Refusals) > 0) ||
				(refused && !strings.Contains(permission.Refusals[0], want)) {
				t.Errorf("%s: got %+v, want a refusal with %q", name, permission, want)
			}
		}
	}

	for name, changed := range map[string]map[string]http.HandlerFunc{
		"outage":          {app + "/commits": refuse(http.StatusBadGateway, "Oops")},
		"outage of git":   {git: refuse(http.StatusBadGateway, "Oops")},
		"accepted status": {noStatus: answer("{}")},
	} {
		answers := maps.Clone(all)
		maps.Copy(answers, changed)

		if got, err := newServer(t, answers).Permissions(t.Context(), "octo/app"); err == nil {
			t.Errorf("%s: got %+v", name, got)
		}
	}

	if _, err := newServer(t, nil).Permissions(t.Context(), "octo/app"); !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("without the repository: got the error %v", err)
	}
}
