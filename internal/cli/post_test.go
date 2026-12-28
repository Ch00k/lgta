package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/gittest"
	"github.com/Ch00k/lgta/internal/logfile"
)

// silentDocker stands in for the docker command. Its reviewer finds nothing, so no judge runs.
const silentDocker = dockerBasics + `case "$1" in
start)
	case "$(cat)" in
	"Reply with OK.") echo '{"type": "rate_limit_event", "rate_limit_info": {"unifiedWindows": {"five_hour": {}}}}' ;;
	*) echo '{"type": "result", "subtype": "success", "structured_output": {"findings": []}}' ;;
	esac ;;
esac
`

// postingGitHub serves octo/app with the pull request 7, whose state it has, and takes reviews for it, which it shows
// from then on. The pull request is also at its old address, in ada/app. There is a fork of that name too, whose branch "work"
// has the same pull request.
type postingGitHub struct {
	state    string
	body     string // the description of the pull request
	refuses  bool
	onReview func()
	reviewed string // the marker of an earlier review; can be empty
	// hasStatuses says that the token has the permission for commit statuses.
	hasStatuses bool
	pushed      string   // the newest commit of the branch, which the pull request does not show yet, or empty
	statuses    []string // the newest first, as JSON
	onStatuses  func()   // runs once after the statuses were read
	address     string   // of the pull request in the links to its reviews, or empty for one on github.com

	isLate   bool     // it does not show the reviews that it took
	posted   []string // the bodies of the reviews
	comments []postedComment
}

type postedComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Body string `json:"body"`
}

// list returns the entries of the list that a GraphQL query asks for.
func (g *postingGitHub) list(query string) []map[string]any {
	entries := []map[string]any{}
	if g.isLate {
		return entries
	}

	comment := func(id, body string) map[string]any {
		return map[string]any{"id": id, "url": "https://github.com/" + id, "viewerDidAuthor": true, "body": body}
	}

	switch {
	case strings.Contains(query, "list: reviews("):
		if g.reviewed != "" {
			entries = append(entries, comment("r", g.reviewed))
		}

		for i, body := range g.posted {
			review := comment(fmt.Sprintf("review-%d", i+1), body)
			review["url"] = g.reviewURL(i + 1)
			review["publishedAt"] = time.Date(2026, 12, 24, 12+i, 0, 0, 0, time.UTC)
			entries = append(entries, review)
		}
	case strings.Contains(query, "list: reviewThreads("):
		for i, posted := range g.comments {
			first := comment(fmt.Sprintf("comment-%d", i+1), posted.Body)
			first["publishedAt"] = time.Date(2026, 12, 24, 12+i, 0, 0, 0, time.UTC)
			entries = append(entries, map[string]any{
				"id": fmt.Sprintf("thread-%d", i+1), "path": posted.Path, "line": posted.Line,
				"comments": map[string]any{"nodes": []any{first}},
			})
		}
	}

	return entries
}

func (g *postingGitHub) reviewURL(number int) string {
	return fmt.Sprintf("%s#review-%d", cmp.Or(g.address, "https://github.com/octo/app/pull/7"), number)
}

// serve starts the server for the repository in a directory, whose branch "work" is the head, also after it moves. It
// returns the address.
func (g *postingGitHub) serve(t *testing.T, dir string) string {
	t.Helper()

	code := gittest.Handler(t, dir)
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	const (
		api  = "/api/v3/repos/octo/app"
		old  = "/api/v3/repos/ada/app"
		repo = `{"full_name": "octo/app", "name": "app", "owner": {"login": "octo"}}`
		fork = `{"full_name": "ada/app", "name": "app", "owner": {"login": "ada"}, "parent": ` + repo + "}"
	)

	commit := func(branch string) string { return gittest.Run(t, dir, "", "rev-parse", branch) }

	mux.HandleFunc("GET /api/v3/user", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"login": "octo"}`)
	})
	mux.HandleFunc("GET "+api+"/commits/{head}/statuses", func(w http.ResponseWriter, _ *http.Request) {
		if !g.hasStatuses {
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"message": "Resource not accessible"}`)

			return
		}

		_, _ = fmt.Fprintf(w, "[%s]", strings.Join(g.statuses, ","))

		if g.onStatuses != nil {
			g.onStatuses()
			g.onStatuses = nil
		}
	})
	mux.HandleFunc("POST "+api+"/statuses/{head}", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}

		status := fmt.Sprintf(`{"id": %d, "created_at": %q, %s`, len(g.statuses)+1,
			time.Now().Format(time.RFC3339), strings.TrimPrefix(strings.TrimSpace(string(body)), "{"))
		g.statuses = append([]string{status}, g.statuses...)
		_, _ = fmt.Fprint(w, status)
	})
	mux.HandleFunc("GET "+api, func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, repo) })

	pull := func(head string) string {
		return fmt.Sprintf(`{"number": 7, "state": %q, "body": %q, "html_url": %q, "user": {"login": "octo"},
			"head": {"ref": "work", "sha": %q, "repo": %s}, "base": {"ref": "main", "sha": %q, "repo": %s}}`,
			g.state, g.body, server.URL+"/octo/app/pull/7", commit("work"), head, commit("main"), repo)
	}

	for _, address := range []string{api, old} {
		mux.HandleFunc("GET "+address+"/pulls/7", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, pull(repo))
		})
	}

	mux.HandleFunc("GET "+old, func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, fork) })
	mux.HandleFunc("GET "+old+"/pulls", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, "[]") })
	mux.HandleFunc("GET "+api+"/pulls", func(w http.ResponseWriter, r *http.Request) {
		head := repo
		if r.URL.Query().Get("head") == "ada:work" {
			head = fork
		}

		_, _ = fmt.Fprintf(w, "[%s]", pull(head))
	})
	mux.HandleFunc("GET "+api+"/git/ref/heads/main", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"object": {"sha": %q}}`, commit("main"))
	})
	mux.HandleFunc("GET "+api+"/git/ref/heads/work", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"object": {"sha": %q}}`, cmp.Or(g.pushed, commit("work")))
	})
	mux.HandleFunc("POST /api/graphql", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query string `json:"query"`
		}
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			t.Error(err)
		}

		pull := map[string]any{"list": map[string]any{"nodes": g.list(request.Query)}}
		answer := map[string]any{"data": map[string]any{"repository": map[string]any{"pull": pull}}}

		if err := json.MarshalWrite(w, answer); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("/octo/app.git/", func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = "/repo/.git/" + strings.TrimPrefix(r.URL.Path, "/octo/app.git/")
		code.ServeHTTP(w, r)
	})
	mux.HandleFunc("POST "+api+"/pulls/7/reviews", func(w http.ResponseWriter, r *http.Request) {
		if g.onReview != nil {
			g.onReview()
		}

		if g.refuses {
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"message": "Resource not accessible"}`)

			return
		}

		var review struct {
			Body     string          `json:"body"`
			Comments []postedComment `json:"comments"`
		}
		if err := json.UnmarshalRead(r.Body, &review); err != nil {
			t.Error(err)
		}

		g.posted = append(g.posted, review.Body)
		g.comments = append(g.comments, review.Comments...)
		_, _ = fmt.Fprintf(w, `{"id": 1, "html_url": %q}`, g.reviewURL(len(g.posted)))
	})

	return server.URL
}

// TestPostReview runs the whole command on a pull request: what it posts, prints and returns when the pull request is
// closed, when it is already reviewed, when its rounds are used up, when the forge refuses the review, and when the user
// stops the program at the last moment.
func TestPostReview(t *testing.T) {
	dir := gittest.New(t)
	gittest.Commit(t, dir, "Start", map[string]string{"a": "a\n"})
	gittest.Run(t, dir, "", "switch", "--quiet", "--create", "work")
	gittest.Commit(t, dir, "Change", map[string]string{"a": "b\n"})

	start := gittest.Run(t, dir, "", "rev-parse", "main")
	marker := func(revision string, round int) string {
		return fmt.Sprintf("<!-- lgta review head=%s base=%s round=%d result=done findings=0 -->",
			gittest.Run(t, dir, "", "rev-parse", revision), start, round)
	}

	const address = "Posted: https://github.com/octo/app/pull/7#review-1\n"

	tests := map[string]struct {
		state      string
		refuses    bool
		stops      bool // the user, while the review is sent
		flags      []string
		code       int
		stdout     string
		stderr     string
		reviewed   string
		wantReview string // the round
	}{
		"open":            {state: "open", stdout: address, wantReview: "round=1"},
		"stopped":         {state: "open", stops: true, stdout: address, wantReview: "round=1"},
		"dry run":         {state: "open", flags: []string{"--dry-run"}, stdout: "No findings.\n"},
		"closed":          {state: "closed", code: exitMisuse, stderr: "is closed; use --dry-run"},
		"closed, dry run": {state: "closed", flags: []string{"--dry-run"}, stdout: "No findings.\n"},
		"already reviewed": {
			state:    "open",
			reviewed: marker("work", 3),
			stdout:   ": No new findings\nRound 3 of 3: https://github.com/r\n",
			stderr:   "Already reviewed. Use --full to review everything again.\n",
		},
		"already reviewed, full": {
			state:      "open",
			reviewed:   marker("work", 2),
			flags:      []string{"--full"},
			stdout:     address,
			wantReview: "round=3",
		},
		"reviewed before a push": {state: "open", reviewed: marker("main", 1), stdout: address, wantReview: "round=2"},
		"rounds used": {
			state: "open", reviewed: marker("main", 3), code: exitNoReview,
			stderr: "the change has had 3 rounds of review, and the limit is 3; raise rounds under [review]",
		},
		"rounds used, dry run": {
			state: "open", reviewed: marker("main", 3), flags: []string{"--dry-run"}, stdout: "No findings.\n",
		},
		"refused": {
			state:   "open",
			refuses: true,
			code:    exitFailed,
			stdout:  "No findings.\n",
			stderr:  "Error: ",
		},
		"stopped and refused": {
			state: "open", refuses: true, stops: true, code: exitFailed, stdout: "No findings.\n", stderr: "Error: ",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("XDG_CACHE_HOME", home)
			t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "x")
			t.Setenv("TEST_FORGE", "y")
			t.Setenv("PATH", home+":"+os.Getenv("PATH"))

			//nolint:gosec // it has to be executable
			if err := os.WriteFile(filepath.Join(home, "docker"), []byte(silentDocker), 0o700); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			github := &postingGitHub{state: test.state, refuses: test.refuses, reviewed: test.reviewed}
			if test.stops {
				github.onReview = cancel
			}

			url := github.serve(t, dir)
			path := filepath.Join(home, "config.toml")
			config := fmt.Sprintf("[forges.test]\ntype = \"github\"\nurl = %q\ntoken_env = \"TEST_FORGE\"\n", url) +
				validConfig

			if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}

			var stdout, stderr bytes.Buffer

			args := append([]string{"review", "--profile", path, url + "/octo/app/pull/7"}, test.flags...)
			if code := run(ctx, "", args, &stdout, &stderr); code != test.code {
				t.Errorf("got exit code %d and\n%s", code, stderr.String())
			}

			checkOutput(t, "stdout", stdout.String(), test.stdout)

			if test.stderr == "" && strings.Contains(stderr.String(), "Error") ||
				!strings.Contains(stderr.String(), test.stderr) {
				t.Errorf("got on stderr\n%s", stderr.String())
			}

			if (len(github.posted) > 0) != (test.wantReview != "") {
				t.Fatalf("got the reviews %q", github.posted)
			}

			if test.wantReview != "" &&
				!strings.Contains(github.posted[0], test.wantReview+" result=done findings=0 -->\n\n**No findings**") {
				t.Errorf("got the review %q", github.posted[0])
			}
		})
	}
}

// TestSecondReview has another lgta post its review while this one works. This one posts nothing, and prints its own
// findings, because they are nowhere else.
func TestSecondReview(t *testing.T) {
	github := &postingGitHub{state: "open", hasStatuses: true}
	configPath, address := setUpReviewOn(t, github)
	github.onStatuses = func() {
		github.reviewed = fmt.Sprintf("<!-- lgta review head=%s base=%s round=1 result=done findings=0 -->",
			gittest.Run(t, "", "", "rev-parse", "work"), gittest.Run(t, "", "", "rev-parse", "main"))
	}

	docker := filepath.Join(filepath.Dir(configPath), "docker")
	//nolint:gosec // it has to be executable
	if err := os.WriteFile(docker, []byte(agreeingDocker), 0o700); err != nil {
		t.Fatal(err)
	}

	got := runOK(t, "review", address, "--profile", configPath, "--json")
	for _, want := range []string{`"title": "Wrong letter"`, `"url": null`, `"thread": null`, `"this_machine": true`} {
		if !strings.Contains(got, want) {
			t.Errorf("%s is missing in\n%s", want, got)
		}
	}

	if len(github.posted) > 0 {
		t.Errorf("got the reviews %q", github.posted)
	}
}

// TestLog checks that the log tells how reviews went, also what the user does not see, and why one failed. A review whose
// log cannot be opened goes on.
func TestLog(t *testing.T) {
	configPath, address := setUpReview(t)
	home := filepath.Dir(configPath)

	//nolint:gosec // it has to be executable
	if err := os.WriteFile(filepath.Join(home, "docker"), []byte(agreeingDocker), 0o700); err != nil {
		t.Fatal(err)
	}

	runOK(t, "review", address, "--profile", configPath, "--dry-run")
	runOK(t, "review", "--base", "main", "--profile", configPath)

	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), "", []string{"review", "--base", "nothing", "--profile", configPath}, &stdout,
		&stderr); code != exitMisuse {
		t.Fatalf("got exit code %d", code)
	}

	content, err := os.ReadFile(logfile.Path(filepath.Join(home, "lgta"))) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}

	checkScreen(
		t,
		string(content),
		"INFO  octo/app#7  lgta ",
		" reviews http://",
		"INFO  octo/app#7  Reviewing 1 file with claude\n",
		"DEBUG octo/app#7  claude: started\n",
		"DEBUG octo/app#7  claude: found major a:1: Wrong letter\n",
		"DEBUG octo/app#7  judge: started\n",
		"INFO  octo/app#7  Finding: major a:1: Wrong letter (claude)\n",
		"INFO  octo/app#7  Done after ",
		": 1 major finding\n",
		":work  lgta ",
		" against main with the profile "+config.Name(configPath)+"\n",
		"  Profile: "+configPath+"\n",
		"ERROR ",
		`there is no branch or commit "nothing" here`,
	)

	if err := os.RemoveAll(filepath.Join(home, "lgta")); err != nil {
		t.Fatal(err)
	}

	t.Setenv("XDG_STATE_HOME", configPath) // which is no directory

	stderr.Reset()

	if code := run(t.Context(), "", []string{"review", "--base", "main", "--profile", configPath}, &stdout,
		&stderr); code != exitOK || !strings.Contains(stderr.String(), "Cannot write the log: ") {
		t.Errorf("got exit code %d and\n%s", code, stderr.String())
	}
}
