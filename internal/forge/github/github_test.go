package github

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
	headSHA = "1111111111111111111111111111111111111111"
	baseSHA = "2222222222222222222222222222222222222222" // when the pull request was last updated
	tipSHA  = "3333333333333333333333333333333333333333"

	basePath = "/api/v3/repos/octo/app/git/ref/heads/release/1"
	base     = `{"ref": "refs/heads/release/1", "object": {"type": "commit", "sha": "` + tipSHA + `"}}`
)

// pull returns the JSON of a pull request as GitHub sends it, with the given extra fields.
func pull(number int, headRepo, extra string) string {
	return fmt.Sprintf(`{
		"number": %d, "state": "open", "title": "Add a parser", "body": "It parses.", "draft": true,
		"html_url": "https://github.com/octo/app/pull/%d", "user": {"login": "ada"},
		"head": {"ref": "parser", "sha": %q, "repo": %s},
		"base": {"ref": "release/1", "sha": %q, "repo": {"full_name": "octo/app"}}%s
	}`, number, number, headSHA, headRepo, baseSHA, extra)
}

// newServer starts a GitHub Enterprise Server that gives the prepared answers by path, and returns a client for it. It
// checks the token of every request.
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

		answer, ok := answers[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"message": "Not Found"}`)

			return
		}

		answer(w, r)
	}))
	t.Cleanup(server.Close)

	client, err := New("work", server.URL+"/", "secret-token")
	if err != nil {
		t.Fatal(err)
	}

	client.claimWait = 0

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

// TestChange checks every field of a change, for a pull request whose fork has been deleted.
func TestChange(t *testing.T) {
	client := newServer(t, map[string]http.HandlerFunc{
		"/api/v3/repos/octo/app/pulls/7": answer(pull(7, "null", "")),
		basePath:                         answer(base),
	})

	got, err := client.Change(t.Context(), "octo/app", 7)
	if err != nil {
		t.Fatal(err)
	}

	want := forge.Change{
		Forge:       "work",
		Repo:        "octo/app",
		Number:      7,
		URL:         "https://github.com/octo/app/pull/7",
		Title:       "Add a parser",
		Description: "It parses.",
		Author:      "ada",
		State:       forge.StateOpen,
		HeadSHA:     headSHA,
		HeadBranch:  "parser",
		BaseSHA:     tipSHA,
		BaseBranch:  "release/1",
		CloneURL:    client.site.String() + "/octo/app.git",
	}
	if got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// TestTip finds the newest commit of the branch of a pull request from a fork, which the pull request does not show yet.
func TestTip(t *testing.T) {
	client := newServer(t, map[string]http.HandlerFunc{
		"/api/v3/repos/octo/app/pulls/7": answer(pull(7, `{"full_name": "ada/app"}`, "")),
		basePath:                         answer(base),
		"/api/v3/repos/ada/app/git/ref/heads/parser": answer(`{"object": {"sha": "` + baseSHA + `"}}`),
	})

	change, err := client.Change(t.Context(), "octo/app", 7)
	if err != nil {
		t.Fatal(err)
	}

	if got, err := client.Tip(t.Context(), change.HeadRepo, change.HeadBranch); err != nil || got != baseSHA {
		t.Errorf("got %q, %v", got, err)
	}

	if _, err := client.Tip(t.Context(), change.HeadRepo, "gone"); !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("for a branch that is not there: got %v", err)
	}
}

// TestChangeState checks that a merged pull request differs from a closed one, and that both keep the commit of the target
// branch that they had.
func TestChangeState(t *testing.T) {
	client := newServer(t, map[string]http.HandlerFunc{
		"/api/v3/repos/octo/app/pulls/1": answer(pull(1, "null", `, "state": "closed"`)),
		"/api/v3/repos/octo/app/pulls/2": answer(
			pull(2, "null", `, "state": "closed", "merged_at": "2026-12-01T10:00:00Z"`)),
	})

	for number, want := range map[int]forge.State{1: forge.StateClosed, 2: forge.StateMerged} {
		got, err := client.Change(t.Context(), "octo/app", number)
		if err != nil || got.State != want || got.BaseSHA != baseSHA {
			t.Errorf("pull request %d: got %q on %s, %v; want %q", number, got.State, got.BaseSHA, err, want)
		}
	}
}

// TestChangeErrors checks that each way in which GitHub refuses a request gives advice, and never the token.
func TestChangeErrors(t *testing.T) {
	reset := time.Now().Add(time.Hour)

	tests := map[string]struct {
		answer http.HandlerFunc
		want   string
	}{
		"bad token": {
			refuse(http.StatusUnauthorized, `{"message": "Bad credentials"}`),
			"does not accept the token of the forge work; it is wrong or has expired",
		},
		"missing permission": {
			refuse(http.StatusForbidden, `{"message": "Resource not accessible by personal access token"}`,
				"X-Accepted-GitHub-Permissions", "pull_requests=read"),
			"is not allowed to do this (Resource not accessible by personal access token); " +
				"give it the permission pull_requests=read",
		},
		"missing permission without a name": {
			refuse(http.StatusForbidden, `{"message": "Resource not accessible by integration"}`),
			"is not allowed to do this (Resource not accessible by integration); check its permissions",
		},
		"another reason than the token": {
			refuse(http.StatusForbidden, `{"message": "Repository was archived so is read-only."}`,
				"X-Accepted-GitHub-Permissions", "pull_requests=write"),
			"getting the pull request octo/app#7: GitHub does not let the forge work do this: " +
				"Repository was archived so is read-only",
		},
		"single sign-on": {
			refuse(http.StatusForbidden, `{"message": "Resource protected by organization SAML enforcement."}`,
				"X-GitHub-SSO", "required; url=https://github.com/orgs/octo/sso?authorization_request=x"),
			"open https://github.com/orgs/octo/sso?authorization_request=x",
		},
		"rate limit": {
			refuse(http.StatusForbidden, `{"message": "API rate limit exceeded"}`,
				"X-RateLimit-Limit", "60", "X-RateLimit-Remaining", "0",
				"X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10)),
			"has used up its requests to GitHub; try again after " + reset.Format("15:04"),
		},
		"secondary rate limit": {
			refuse(http.StatusForbidden, `{"message": "Slow down", "documentation_url":
				"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`,
				"Retry-After", "90"),
			"send fewer requests; try again in 1m30s",
		},
		"server error": {
			refuse(http.StatusBadGateway, "<html>Oops</html>"),
			"getting the pull request octo/app#7: ",
		},
		"incomplete answer": {answer(`{"number": 7}`), "lacks details of the pull request"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			client := newServer(t, map[string]http.HandlerFunc{"/api/v3/repos/octo/app/pulls/7": test.answer})

			_, err := client.Change(t.Context(), "octo/app", 7)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got the error %v, want one with %q", err, test.want)
			}

			if strings.Contains(err.Error(), "secret-token") {
				t.Errorf("the error contains the token: %v", err)
			}
		})
	}
}

// TestRateLimit checks when GitHub can be asked again.
func TestRateLimit(t *testing.T) {
	reset := time.Now().Add(time.Hour).Truncate(time.Second)

	for name, test := range map[string]struct {
		answer http.HandlerFunc
		want   time.Time
	}{
		"used up": {refuse(http.StatusForbidden, `{"message": "API rate limit exceeded"}`,
			"X-RateLimit-Limit", "60", "X-RateLimit-Remaining", "0",
			"X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10)), reset},
		"too quick": {refuse(http.StatusForbidden, `{"message": "Slow down", "documentation_url":
			"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`,
			"Retry-After", "3600"), reset},
	} {
		client := newServer(t, map[string]http.HandlerFunc{"/api/v3/repos/octo/app/pulls/7": test.answer})
		_, err := client.Change(t.Context(), "octo/app", 7)

		limited, ok := errors.AsType[*forge.RateLimitError](err)
		if !ok || limited.RetryAt.Sub(test.want).Abs() > time.Minute {
			t.Errorf("%s: got %#v, want one until %s", name, err, test.want)
		}
	}
}

// TestChangeNotFound checks the error for a pull request that does not exist, and the one for a cancelled request.
func TestChangeNotFound(t *testing.T) {
	client := newServer(t, nil)

	_, err := client.Change(t.Context(), "octo/app", 7)
	if !errors.Is(err, forge.ErrNotFound) || !strings.Contains(err.Error(), "octo/app#7") {
		t.Errorf("got the error %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := client.Change(ctx, "octo/app", 7); !errors.Is(err, context.Canceled) {
		t.Errorf("got the error %v after cancelling", err)
	}
}

// TestChangeWithoutBase checks the error for a token that can read pull requests but not the code.
func TestChangeWithoutBase(t *testing.T) {
	client := newServer(t, map[string]http.HandlerFunc{
		"/api/v3/repos/octo/app/pulls/7": answer(pull(7, "null", "")),
		basePath: refuse(http.StatusForbidden, `{"message": "Resource not accessible by personal access token"}`,
			"X-Accepted-GitHub-Permissions", "contents=read"),
	})

	_, err := client.Change(t.Context(), "octo/app", 7)
	if err == nil || !strings.Contains(err.Error(), "give it the permission contents=read") {
		t.Errorf("got the error %v", err)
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

	want := "getting the pull request octo/app#7: no answer from " + strings.TrimPrefix(server.URL, "http://") +
		"; check your network connection ("

	if _, err := client.Change(t.Context(), "octo/app", 7); err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Errorf("got the error %v, want %s", err, want)
	}
}

// TestRedirect checks that the token stays with the configured server when that one points elsewhere.
func TestRedirect(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("another server got the authorization %q", got)
		}

		_, _ = fmt.Fprint(w, pull(7, "null", `, "state": "closed"`))
	}))
	t.Cleanup(elsewhere.Close)

	client := newServer(t, map[string]http.HandlerFunc{
		"/api/v3/repos/octo/app/pulls/7": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL, http.StatusMovedPermanently)
		},
	})

	if _, err := client.Change(t.Context(), "octo/app", 7); err != nil {
		t.Fatal(err)
	}
}

// TestOpenChange looks for the open pull request of a branch: in the repository itself, in the one it was forked from,
// and where a pull request of another repository of the same owner has the same branch name.
func TestOpenChange(t *testing.T) {
	const (
		app  = `{"full_name": "octo/app", "name": "app", "owner": {"login": "octo"}}`
		fork = `{"full_name": "ada/app", "name": "app", "owner": {"login": "ada"}, "fork": true,
			"parent": {"full_name": "octo/app", "name": "app", "owner": {"login": "octo"}}}`
		ofApp  = `{"full_name": "octo/app"}`
		ofFork = `{"full_name": "ada/app"}`
	)

	tests := map[string]struct {
		repo    string
		inApp   []string
		inFork  []string
		want    int
		wantErr string
	}{
		"own repository": {repo: "octo/app", inApp: []string{pull(3, ofApp, "")}, want: 3},
		"from a fork":    {repo: "ada/app", inApp: []string{pull(4, ofFork, "")}, want: 4},
		"other repository": {
			repo:    "octo/app",
			inApp:   []string{pull(5, `{"full_name": "octo/app2"}`, "")},
			wantErr: "not found",
		},
		"none": {repo: "ada/app", wantErr: "not found; push the branch and open one"},
		"several": {
			repo: "ada/app", inApp: []string{pull(6, ofFork, "")}, inFork: []string{pull(8, ofFork, "")},
			wantErr: "https://github.com/octo/app/pull/8\n  https://github.com/octo/app/pull/6",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			owner, _, _ := strings.Cut(test.repo, "/")

			list := func(pulls []string) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					want := url.Values{"state": {"open"}, "head": {owner + ":fix/a b"}, "per_page": {"100"}}
					if r.URL.RawQuery != want.Encode() {
						t.Errorf("the query is %q, want %q", r.URL.RawQuery, want.Encode())
					}

					_, _ = fmt.Fprintf(w, "[%s]", strings.Join(pulls, ","))
				}
			}

			client := newServer(t, map[string]http.HandlerFunc{
				"/api/v3/repos/octo/app":       answer(app),
				"/api/v3/repos/ada/app":        answer(fork),
				"/api/v3/repos/octo/app/pulls": list(test.inApp),
				"/api/v3/repos/ada/app/pulls":  list(test.inFork),
				basePath:                       answer(base),
			})

			got, err := client.OpenChange(t.Context(), test.repo, "fix/a b")

			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Errorf("got the error %v, want one with %q", err, test.wantErr)
				}

				return
			}

			if err != nil || got.Number != test.want {
				t.Errorf("got %d, %v; want %d", got.Number, err, test.want)
			}
		})
	}
}

// TestAPIURL checks where the two APIs are for each kind of GitHub.
func TestAPIURL(t *testing.T) {
	tests := map[string]struct{ rest, graph string }{
		"https://github.com":          {"https://api.github.com/", "https://api.github.com/graphql"},
		"https://www.GitHub.com:443/": {"https://api.github.com/", "https://api.github.com/graphql"},
		"https://octo.ghe.com:443":    {"https://api.octo.ghe.com/", "https://api.octo.ghe.com/graphql"},
		"https://git.example.com:844": {
			"https://git.example.com:844/api/v3/", "https://git.example.com:844/api/graphql",
		},
	}

	for raw, want := range tests {
		client, err := New("work", raw, "x")
		if err != nil {
			t.Fatal(err)
		}

		if rest, graph := apiURL(client.site), graphURL(client.site); rest != want.rest || graph != want.graph {
			t.Errorf("%s: got %s and %s, want %+v", raw, rest, graph, want)
		}
	}
}

// TestLogin reads the name of the account.
func TestLogin(t *testing.T) {
	client := newServer(t, map[string]http.HandlerFunc{
		"/api/v3/user": func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, `{"login": "ada"}`) },
	})

	if login, err := client.Login(t.Context()); err != nil || login != "ada" {
		t.Errorf("got %q, %v", login, err)
	}
}
