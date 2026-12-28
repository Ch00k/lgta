package gitlab

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/forge"
)

const (
	headSHA  = "1111111111111111111111111111111111111111"
	startSHA = "2222222222222222222222222222222222222222" // the target branch when the merge request was last updated
	tipSHA   = "3333333333333333333333333333333333333333"

	api    = "/gitlab/api/v4"
	app    = api + "/projects/octo/tools/app"
	branch = app + "/repository/commits/refs/heads/release/1"
	tip    = `{"id": "` + tipSHA + `"}`
)

// merge returns the JSON of a merge request as GitLab sends it, with the given extra fields.
func merge(number, sourceProject int, extra string) string {
	return fmt.Sprintf(`{
		"iid": %d, "state": "opened", "title": "Draft: Add a parser", "description": "It parses.", "draft": true,
		"web_url": "https://gitlab.com/octo/tools/app/-/merge_requests/%d", "author": {"username": "ada"},
		"references": {"short": "!%d", "relative": "!%d", "full": "octo/tools/app!%d"},
		"source_project_id": %d, "target_project_id": 1, "source_branch": "parser", "target_branch": "release/1",
		"sha": %q, "diff_refs": {"base_sha": "4444444444444444444444444444444444444444", "head_sha": %q, "start_sha": %q}%s
	}`, number, number, number, number, number, sourceProject, headSHA, headSHA, startSHA, extra)
}

// newServer starts a GitLab below the path /gitlab that gives the prepared answers by path, and returns a client for it.
// It checks the token of every request.
func newServer(t *testing.T, answers map[string]http.HandlerFunc) *Client {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "Bearer secret-token"
		if strings.HasSuffix(r.URL.Path, "/info/refs") { // as git sends it
			want = "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:secret-token"))
		}

		if got := r.Header.Get("Authorization"); got != want {
			t.Errorf("%s was requested with the authorization %q", r.URL, got)
		}

		w.Header().Set("Content-Type", "application/json")

		answer, ok := answers[r.URL.Path]
		if !ok {
			answer = refuse(http.StatusNotFound, `{"message": "404 Not found"}`)
		}

		answer(w, r)
	}))
	t.Cleanup(server.Close)

	client, err := New("work", server.URL+"/gitlab/", "secret-token")
	if err != nil {
		t.Fatal(err)
	}

	client.checkInterval, client.settleTime = time.Millisecond, 20*time.Millisecond
	client.busyWait, client.takeoverWait = 0, 0

	return client
}

func answer(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, body) }
}

// refuse answers with an error and the given pairs of header names and values.
func refuse(status int, message string, header ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}

		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, message)
	}
}

// TestChange checks every field of a change in a subgroup.
func TestChange(t *testing.T) {
	client := newServer(t, map[string]http.HandlerFunc{
		app + "/merge_requests/7": answer(merge(7, 1, "")),
		branch:                    answer(tip),
	})

	got, err := client.Change(t.Context(), "octo/tools/app", 7)
	if err != nil {
		t.Fatal(err)
	}

	want := forge.Change{
		Forge:       "work",
		Repo:        "octo/tools/app",
		Number:      7,
		URL:         "https://gitlab.com/octo/tools/app/-/merge_requests/7",
		Title:       "Draft: Add a parser",
		Description: "It parses.",
		Author:      "ada",
		State:       forge.StateOpen,
		HeadSHA:     headSHA,
		HeadBranch:  "parser",
		HeadRepo:    "octo/tools/app",
		BaseSHA:     tipSHA,
		BaseBranch:  "release/1",
		CloneURL:    client.site.String() + "/octo/tools/app.git",
	}
	if got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// TestTip finds the newest commit of the branch of a merge request from a fork, which the merge request does not show yet.
func TestTip(t *testing.T) {
	client := newServer(t, map[string]http.HandlerFunc{
		app + "/merge_requests/7": answer(merge(7, 42, "")),
		app + "/merge_requests/8": answer(merge(8, 0, "")),
		branch:                    answer(tip),
		api + "/projects/42/repository/commits/refs/heads/parser": answer(`{"id": "` + startSHA + `"}`),
	})

	change, err := client.Change(t.Context(), "octo/tools/app", 7)
	if err != nil {
		t.Fatal(err)
	}

	if got, err := client.Tip(t.Context(), change.HeadRepo, change.HeadBranch); err != nil || got != startSHA {
		t.Errorf("got %q, %v", got, err)
	}

	if _, err := client.Tip(t.Context(), change.HeadRepo, "gone"); !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("for a branch that is not there: got %v", err)
	}

	if gone, err := client.Change(t.Context(), "octo/tools/app", 8); err != nil || gone.HeadRepo != "" {
		t.Errorf("for a fork that is gone: got the repository %q, %v", gone.HeadRepo, err)
	}
}

// TestChangeState checks that a merged merge request differs from a closed one, and that both keep the commit of the
// target branch that they had.
func TestChangeState(t *testing.T) {
	client := newServer(t, map[string]http.HandlerFunc{
		app + "/merge_requests/1": answer(merge(1, 1, `, "state": "closed"`)),
		app + "/merge_requests/2": answer(merge(2, 1, `, "state": "merged"`)),
	})

	for number, want := range map[int]forge.State{1: forge.StateClosed, 2: forge.StateMerged} {
		got, err := client.Change(t.Context(), "octo/tools/app", number)
		if err != nil || got.State != want || got.BaseSHA != startSHA {
			t.Errorf("merge request %d: got %q on %s, %v; want %q", number, got.State, got.BaseSHA, err, want)
		}
	}
}

// TestChangeErrors checks that each way in which GitLab refuses a request gives advice, and never the token.
func TestChangeErrors(t *testing.T) {
	reset := time.Now().Add(time.Hour)

	tests := map[string]struct {
		answer http.HandlerFunc
		want   string
	}{
		"bad token": {
			refuse(http.StatusUnauthorized, `{"message": "401 Unauthorized"}`),
			"does not accept the token of the forge work; it is wrong or has expired",
		},
		"missing permission": {
			refuse(
				http.StatusForbidden,
				`{"error": "insufficient_granular_scope", "error_description": "Access denied: `+
					`This operation requires a fine-grained personal access token with the following project permissions: `+
					`[Merge Request: Read]."}`,
			),
			"getting the merge request octo/tools/app!7: the token of the forge work is not allowed to do this; " +
				"give it the project permissions: [Merge Request: Read]",
		},
		"missing scope": {
			refuse(http.StatusForbidden, `{"error": "insufficient_scope", "error_description": "The request requires `+
				`higher privileges than provided by the access token.", "scope": "api"}`),
			`create one with the scope "api"`,
		},
		"missing role": {
			refuse(http.StatusForbidden, `{"message": "403 Forbidden"}`),
			"403 Forbidden}); check the role of its account in the project",
		},
		"rate limit": {
			refuse(http.StatusTooManyRequests, `{"message": "429 Too Many Requests"}`, "Retry-After", "90"),
			"GitLab asks the forge work to send fewer requests; try again in 1m30s",
		},
		"rate limit with a time": {
			refuse(http.StatusTooManyRequests, "Retry later\n", "RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10)),
			"try again after " + reset.Format("15:04"),
		},
		"rate limit without a time": {
			refuse(http.StatusTooManyRequests, "Retry later\n"), "try again in a few minutes",
		},
		"server error": {
			refuse(http.StatusBadGateway, "<html>Oops</html>"),
			"getting the merge request octo/tools/app!7: ",
		},
		"without commits": {
			answer(merge(7, 1, `, "sha": ""`)), "lacks details of the merge request; it can have no commits",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			client := newServer(t, map[string]http.HandlerFunc{app + "/merge_requests/7": test.answer})

			_, err := client.Change(t.Context(), "octo/tools/app", 7)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got the error %v, want one with %q", err, test.want)
			}

			if strings.Contains(err.Error(), "secret-token") {
				t.Errorf("the error contains the token: %v", err)
			}
		})
	}
}

// TestRateLimit checks when GitLab can be asked again.
func TestRateLimit(t *testing.T) {
	reset := time.Now().Add(time.Hour).Truncate(time.Second)

	for name, test := range map[string]struct {
		header []string
		want   time.Time
	}{
		"a duration": {[]string{"Retry-After", "3600"}, reset},
		"a time":     {[]string{"RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10)}, reset},
		"nothing":    {},
	} {
		client := newServer(t, map[string]http.HandlerFunc{
			app + "/merge_requests/7": refuse(http.StatusTooManyRequests, "Retry later\n", test.header...),
		})
		_, err := client.Change(t.Context(), "octo/tools/app", 7)

		limited, ok := errors.AsType[*forge.RateLimitError](err)
		if !ok || limited.RetryAt.Sub(test.want).Abs() > time.Minute {
			t.Errorf("%s: got %#v, want one until %s", name, err, test.want)
		}
	}
}

// TestChangeNotFound checks the errors for a merge request and for a target branch that do not exist, and the one for a
// cancelled request.
func TestChangeNotFound(t *testing.T) {
	client := newServer(t, map[string]http.HandlerFunc{app + "/merge_requests/8": answer(merge(8, 1, ""))})

	for number, want := range map[int]string{7: "octo/tools/app!7", 8: "the branch release/1 of the project octo/tools/app"} {
		_, err := client.Change(t.Context(), "octo/tools/app", number)
		if !errors.Is(err, forge.ErrNotFound) || !strings.Contains(err.Error(), want) {
			t.Errorf("got the error %v, want one with %q", err, want)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := client.Change(ctx, "octo/tools/app", 7); !errors.Is(err, context.Canceled) {
		t.Errorf("got the error %v after cancelling", err)
	}
}

// TestChangeOffline checks the error when nothing answers at the address of the forge.
func TestChangeOffline(t *testing.T) {
	server := httptest.NewServer(nil)
	server.Close()

	client, err := New("work", server.URL, "secret-token")
	if err != nil {
		t.Fatal(err)
	}

	want := "getting the merge request octo/tools/app!7: no answer from " + strings.TrimPrefix(server.URL, "http://") +
		"; check your network connection ("

	if _, err := client.Change(t.Context(), "octo/tools/app", 7); err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Errorf("got the error %v, want %s", err, want)
	}
}

// TestRedirect checks that the token stays with the configured server when that one points elsewhere.
func TestRedirect(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for name, values := range r.Header {
			if strings.Contains(strings.Join(values, " "), "secret-token") {
				t.Errorf("another server got the token in %s", name)
			}
		}

		_, _ = fmt.Fprint(w, merge(7, 1, `, "state": "closed"`))
	}))
	t.Cleanup(elsewhere.Close)

	client := newServer(t, map[string]http.HandlerFunc{
		app + "/merge_requests/7": func(w http.ResponseWriter, r *http.Request) {
			// The same address with another name is another server.
			address := strings.Replace(elsewhere.URL, "127.0.0.1", "localhost", 1)
			http.Redirect(w, r, address, http.StatusMovedPermanently)
		},
	})

	if _, err := client.Change(t.Context(), "octo/tools/app", 7); err != nil {
		t.Fatal(err)
	}
}

// TestOpenChange looks for the open merge request of a branch: in the project itself, in the one it was forked from, and
// where a merge request of another project has the same branch name.
func TestOpenChange(t *testing.T) {
	const (
		project = `{"id": 1, "path_with_namespace": "octo/tools/app"}`
		fork    = `{"id": 2, "path_with_namespace": "ada/app", "forked_from_project":
			{"id": 1, "path_with_namespace": "octo/tools/app"}}`
	)

	const (
		closedFork = `{"id": 2, "path_with_namespace": "ada/closed", "merge_requests_access_level": "disabled",
			"forked_from_project": {"id": 1, "path_with_namespace": "octo/tools/app"}}`
		mirror = `{"id": 3, "path_with_namespace": "ada/mirror", "forked_from_project":
			{"id": 4, "path_with_namespace": "octo/closed"}}`
	)

	tests := map[string]struct {
		repo    string
		inApp   string
		inFork  string
		want    int
		wantErr string
	}{
		"own project":                        {repo: "octo/tools/app", inApp: merge(3, 1, ""), want: 3},
		"from a fork":                        {repo: "ada/app", inApp: merge(4, 2, ""), want: 4},
		"from a fork without merge requests": {repo: "ada/closed", inApp: merge(4, 2, ""), want: 4},
		"in a fork of a closed project":      {repo: "ada/mirror", inFork: merge(4, 3, ""), want: 4},
		"refused": {
			repo:    "ada/mirror",
			wantErr: "getting the merge requests of octo/closed",
		},
		"other project": {repo: "octo/tools/app", inApp: merge(5, 9, ""), wantErr: "not found"},
		"none":          {repo: "ada/app", wantErr: "not found; push the branch and open one"},
		"several": {
			repo: "ada/app", inApp: merge(6, 2, ""), inFork: merge(8, 2, ""),
			wantErr: "https://gitlab.com/octo/tools/app/-/merge_requests/8\n  " +
				"https://gitlab.com/octo/tools/app/-/merge_requests/6",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			list := func(merge string) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					want := url.Values{
						"state": {"opened"}, "source_branch": {"fix/a b"}, "per_page": {"100"}, "page": {"1"},
					}
					if r.URL.RawQuery != want.Encode() {
						t.Errorf("the query is %q, want %q", r.URL.RawQuery, want.Encode())
					}

					_, _ = fmt.Fprintf(w, "[%s]", merge)
				}
			}

			client := newServer(t, map[string]http.HandlerFunc{
				app:                          answer(project),
				api + "/projects/ada/app":    answer(fork),
				api + "/projects/ada/mirror": answer(mirror),
				api + "/projects/ada/mirror/merge_requests":   list(test.inFork),
				api + "/projects/octo/closed/merge_requests":  refuse(http.StatusForbidden, "{}"),
				api + "/projects/ada/mirror/merge_requests/4": answer(merge(4, 3, "")),
				api + "/projects/ada/closed":                  answer(closedFork),
				app + "/merge_requests":                       list(test.inApp),
				api + "/projects/ada/app/merge_requests":      list(test.inFork),
				app + "/merge_requests/3":                     answer(merge(3, 1, "")),
				app + "/merge_requests/4":                     answer(merge(4, 2, "")),
				branch:                                        answer(tip),
			})

			got, err := client.OpenChange(t.Context(), test.repo, "fix/a b")

			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Errorf("got the error %v, want one with %q", err, test.wantErr)
				}

				return
			}

			if err != nil || got.Number != test.want || got.BaseSHA != tipSHA {
				t.Errorf("got %d on %s, %v; want %d", got.Number, got.BaseSHA, err, test.want)
			}
		})
	}
}
