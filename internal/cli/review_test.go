package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/container"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gittest"
	"github.com/Ch00k/lgta/internal/review"
)

// newGitHub starts a GitHub with the pull request octo/app#7 from the branch work, which shows the commit head and not
// yet a later push. Only one of the two tokens can see the repository. It returns a profile in which the forge of
// that one comes second.
func newGitHub(t *testing.T, head, pushed string) *config.Config {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const repo = `{"full_name": "octo/app", "name": "app", "owner": {"login": "octo"}}`

		pull := fmt.Sprintf(`{"number": 7, "state": "open", "html_url": "https://github.com/octo/app/pull/7",
			"head": {"ref": "work", "sha": %q, "repo": %s},
			"base": {"ref": "main", "sha": "2222", "repo": %s}}`, head, repo, repo)
		answers := map[string]string{
			"":                    repo,
			"/pulls/7":            pull,
			"/pulls":              "[" + pull + "]",
			"/git/ref/heads/main": `{"object": {"sha": "3333"}}`,
			"/git/ref/heads/work": fmt.Sprintf(`{"object": {"sha": %q}}`, pushed),
		}

		path, ok := strings.CutPrefix(r.URL.Path, "/api/v3/repos/octo/app")
		if answer := answers[path]; ok && answer != "" && r.Header.Get("Authorization") == "Bearer right" {
			_, _ = fmt.Fprint(w, answer)
			return
		}

		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `{"message": "Not Found"}`)
	}))
	t.Cleanup(server.Close)

	t.Setenv("TEST_WRONG", "wrong")
	t.Setenv("TEST_RIGHT", "right")

	return &config.Config{Forges: map[string]*config.Forge{
		"first":  {Name: "first", Kind: forge.KindGitHub, URL: server.URL, TokenEnv: "TEST_WRONG"},
		"second": {Name: "second", Kind: forge.KindGitHub, URL: server.URL, TokenEnv: "TEST_RIGHT"},
	}}
}

// findPushed looks up the change at the address, or without one, that of the current branch, with a single file.
func findPushed(
	t *testing.T,
	cfg *config.Config,
	address string,
	maxDelay time.Duration,
	progress io.Writer,
) (foundChange, error) {
	t.Helper()

	files := config.Files{All: []*config.Config{cfg}}

	chosen, err := chooseTarget(t.Context(), files, false, address)
	if err != nil {
		t.Fatal(err)
	}

	return findPushedChange(t.Context(), files, chosen, maxDelay, progress, func(forge.Change) {})
}

// TestFindChange finds a pull request by its address and by the current branch, with the forge that can see it.
func TestFindChange(t *testing.T) {
	const head = "1111111111111111111111111111111111111111"

	cfg := newGitHub(t, head, head)
	url := cfg.Forges["first"].URL

	dir := gittest.New(t)
	local := gittest.Commit(t, dir, "Work", map[string]string{"a": "a\n"})
	gittest.Run(t, dir, "", "branch", "--move", "work")
	gittest.Run(t, dir, "", "remote", "add", "origin", url+"/octo/app.git")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Chdir(dir)

	notice := "Your branch is at " + local[:8] + ", but this reviews 11111111 from " +
		"https://github.com/octo/app/pull/7\n"

	for _, address := range []string{url + "/octo/app/pull/7", ""} {
		var progress bytes.Buffer

		found, err := findPushed(t, cfg, address, maxPushDelay, &progress)
		if err != nil {
			t.Fatal(err)
		}

		if found.token != "right" || found.change.HeadSHA != head || found.change.Forge != "second" {
			t.Errorf("%q: got the wrong token, or the change %+v", address, found.change)
		}

		if progress.String() != notice {
			t.Errorf("%q: got the progress %q", address, progress.String())
		}
	}

	// Neither a second forge that also fails nor a first one without a token changes the outcome.
	for _, unset := range []string{"", "TEST_RIGHT"} {
		if unset != "" {
			t.Setenv(unset, "")
		}

		_, err := findPushed(t, cfg, url+"/octo/app/pull/8", 0, t.Output())
		if !errors.Is(err, forge.ErrNotFound) || !strings.Contains(err.Error(), "the forge first") {
			t.Errorf("for a change that is not there: got %v", err)
		}
	}

	t.Setenv("TEST_RIGHT", "right")
	t.Setenv("TEST_WRONG", "")

	if _, err := findPushed(t, cfg, url+"/octo/app/pull/7", 0, t.Output()); err != nil {
		t.Errorf("with a first forge that has no token: got %v", err)
	}
}

// TestFindChangeOfOtherBranch checks that only the branch of the change is compared with it: not another one, and not
// one of the same name in a fork.
func TestFindChangeOfOtherBranch(t *testing.T) {
	const head = "1111111111111111111111111111111111111111"

	cfg := newGitHub(t, head, head)
	url := cfg.Forges["first"].URL

	dir := gittest.New(t)
	gittest.Commit(t, dir, "Work", map[string]string{"a": "a\n"})
	gittest.Run(t, dir, "", "branch", "--move", "work")
	gittest.Run(t, dir, "", "remote", "add", "origin", url+"/octo/app.git")
	gittest.Run(t, dir, "", "remote", "add", "fork", url+"/ada/app.git")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Chdir(dir)

	check := func(situation string, want bool) {
		t.Helper()

		var progress bytes.Buffer

		found, err := findPushed(t, cfg, url+"/octo/app/pull/7", 0, &progress)
		if err != nil || found.change.HeadSHA != head ||
			strings.HasPrefix(progress.String(), "Your branch is") != want {
			t.Errorf("%s: got %+v, %v and %q", situation, found.change, err, progress.String())
		}
	}

	check("the branch of the change", true)

	gittest.Run(t, dir, "", "config", "branch.work.pushRemote", "fork")
	check("a branch of the same name in a fork", false)
	gittest.Run(t, dir, "", "config", "--unset", "branch.work.pushRemote")

	gittest.Run(t, dir, "", "switch", "--quiet", "--create", "other")
	check("another branch", false)

	t.Chdir(t.TempDir())
	check("no repository", false)
}

// TestFindChangeAfterPush pushes from a shallow clone, whose git keeps no note of that, and checks that the change is not
// used with the head from before, wherever lgta runs.
func TestFindChangeAfterPush(t *testing.T) {
	server := gittest.New(t)
	gittest.Commit(t, server, "Start", map[string]string{"a": "0\n"})

	dir := filepath.Join(t.TempDir(), "clone")
	gittest.Run(t, server, "", "clone", "--quiet", "--depth=5", "file://"+server, dir)
	gittest.Run(t, dir, "", "switch", "--quiet", "--create", "work")
	old := gittest.Commit(t, dir, "One", map[string]string{"a": "1\n"})
	pushed := gittest.Commit(t, dir, "Two", map[string]string{"a": "2\n"})
	gittest.Run(t, dir, "", "push", "--quiet", "--set-upstream", "origin", "work")

	if refs := gittest.Run(t, dir, "", "for-each-ref", "refs/remotes/origin/work"); refs != "" {
		t.Fatalf("git knows of the push: %s", refs)
	}

	cfg := newGitHub(t, old, pushed)
	url := cfg.Forges["first"].URL

	gittest.Run(t, dir, "", "remote", "set-url", "origin", url+"/octo/app.git")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)

	for _, test := range []struct{ dir, address string }{
		{dir, ""}, {dir, url + "/octo/app/pull/7"}, {t.TempDir(), url + "/octo/app/pull/7"},
	} {
		t.Chdir(test.dir)

		_, err := findPushed(t, cfg, test.address, 0, t.Output())

		late, ok := errors.AsType[*latePushError](err)
		if !ok || late.pushed != pushed || late.change.HeadSHA != old {
			t.Errorf("in %s with the address %q: got %v", test.dir, test.address, err)
		}
	}
}

// lateForge shows a push only some looks later, or shows that the change was closed.
type lateForge struct {
	forge.Forge
	looks  int
	pushed string
	closes bool
	err    error   // of all looks but the last
	tips   []error // of the looks at the branch; the last one stays
}

func (f *lateForge) Tip(_ context.Context, repo, branch string) (string, error) {
	if repo != "octo/fork" || branch != "work" {
		return "", fmt.Errorf("asked for the branch %s of %s", branch, repo)
	}

	var err error

	if len(f.tips) > 0 {
		err = f.tips[0]
		f.tips = f.tips[min(1, len(f.tips)-1):]
	}

	return f.pushed, err
}

func (f *lateForge) Change(context.Context, string, int) (forge.Change, error) {
	change := lateChange()

	f.looks--

	switch {
	case f.looks > 0:
		return change, f.err
	case f.closes:
		change.State = forge.StateClosed
	default:
		change.HeadSHA = f.pushed
	}

	return change, nil
}

func lateChange() forge.Change {
	return forge.Change{
		Forge: "github", State: forge.StateOpen, HeadRepo: "octo/fork", HeadBranch: "work", HeadSHA: "11111111old",
	}
}

// TestAwaitPush checks how long a change is waited for that does not show the last push.
func TestAwaitPush(t *testing.T) {
	const (
		old, pushed = "11111111old", "22222222pushed"
		waiting     = "Waiting until github shows the last push, 22222222\n"
	)

	for name, test := range map[string]struct {
		change   func(*forge.Change)
		forge    lateForge
		want     string // the head
		took     time.Duration
		progress string
		err      string
	}{
		"up to date": {forge: lateForge{pushed: old}, want: old},
		"late":       {forge: lateForge{looks: 3, pushed: pushed}, want: pushed, took: 9 * time.Second, progress: waiting},
		"late, with network errors": {
			forge: lateForge{looks: 3, pushed: pushed, err: errors.New("no connection")},
			want:  pushed, took: 9 * time.Second, progress: waiting,
		},
		"network down": {
			forge: lateForge{looks: 100, pushed: pushed, err: errors.New("no connection")},
			want:  old, took: time.Minute, progress: waiting, err: "no connection",
		},
		"access lost": {
			forge: lateForge{looks: 100, pushed: pushed, err: forge.ErrNotFound},
			want:  old, took: 3 * time.Second, progress: waiting, err: "not found",
		},
		"never shown": {
			forge: lateForge{looks: 100, pushed: pushed},
			want:  old, took: time.Minute, progress: waiting,
			err: "github still shows 11111111 at the head of , but 22222222 was pushed last; try again",
		},
		"closed meanwhile": {
			forge: lateForge{looks: 1, pushed: pushed, closes: true}, want: old, took: 3 * time.Second, progress: waiting,
		},
		"closed": {
			change: func(change *forge.Change) { change.State = forge.StateMerged },
			forge:  lateForge{pushed: pushed}, want: old,
		},
		"branch not readable": {
			forge: lateForge{tips: []error{forge.ErrNotFound}}, want: old,
			progress: "Cannot tell whether github shows the last push: the branch is gone, or the token cannot read the " +
				"repository that has it\n",
		},
		"branch refused": {
			forge: lateForge{tips: []error{&forge.PermissionError{Message: "no access"}}}, want: old,
			progress: "Cannot tell whether github shows the last push: no access\n",
		},
		"repository gone": {
			change: func(change *forge.Change) { change.HeadRepo = "" }, want: old,
			progress: "Cannot tell whether github shows the last push: the branch is gone, or the token cannot read the " +
				"repository that has it\n",
		},
		"late, with a network error at the branch": {
			forge: lateForge{looks: 3, pushed: pushed, tips: []error{nil, errors.New("no connection"), nil}},
			want:  pushed, took: 9 * time.Second, progress: waiting,
		},
		"network at the branch down": {
			forge: lateForge{looks: 100, pushed: pushed, tips: []error{nil, errors.New("no connection")}},
			want:  old, took: time.Minute, progress: waiting, err: "no connection",
		},
		"no answer about the branch": {
			forge: lateForge{tips: []error{errors.New("no connection")}}, want: old, err: "no connection",
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				found := foundChange{client: &test.forge, change: lateChange()}
				if test.change != nil {
					test.change(&found.change)
				}

				var progress bytes.Buffer

				begun := time.Now()

				err := awaitPush(t.Context(), &found, maxPushDelay, &progress)
				if err == nil && test.err != "" || err != nil && err.Error() != test.err {
					t.Errorf("got %v", err)
				}

				if took := time.Since(begun); found.change.HeadSHA != test.want || took != test.took {
					t.Errorf("got %s after %s", found.change.HeadSHA, took)
				}

				if progress.String() != test.progress {
					t.Errorf("got the progress %q", progress.String())
				}
			})
		})
	}
}

// TestFindChangeWithoutForge checks that a profile without a forge gives an example of one.
func TestFindChangeWithoutForge(t *testing.T) {
	_, err := chooseTarget(t.Context(), config.Files{All: []*config.Config{{}}}, false,
		"https://github.com/octo/app/pull/7")
	if !errors.As(err, new(misuseError)) || !strings.Contains(err.Error(), config.Example()) {
		t.Errorf("got %v", err)
	}
}

// TestWithoutChange checks that review tells of --base when the branch has no pull request.
func TestWithoutChange(t *testing.T) {
	configPath, address := setUpReview(t)
	server, _, _ := strings.Cut(address, "/octo/")

	content, err := os.ReadFile(configPath) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}

	writeConfigs(t, map[string]string{"personal": string(content)})

	check := func(want, options string, args ...string) {
		t.Helper()

		var stdout, stderr bytes.Buffer

		code := run(t.Context(), "", append([]string{"review"}, args...), &stdout, &stderr)
		hasAdvice := strings.HasSuffix(
			stderr.String(),
			"; to review the branch alone, add "+options+"\n",
		)

		if code != exitFailed || !hasAdvice || !strings.Contains(stderr.String(), want) {
			t.Errorf("got exit code %d and %q", code, stderr.String())
		}
	}

	const noRemote = "the repository has no remote, so it has no pull requests; pass the URL of the change"
	check(noRemote, "--base and --profile")
	check(noRemote, "--base", "--profile", "personal")

	gittest.Run(t, "", "", "remote", "add", "origin", server+"/octo/other.git")
	check("the repository octo/other: not found; ", "--base")
}

// TestRepositories checks that a review stops before an agent starts when the profile leaves out the repository: that
// of the change, or with --base, that of any remote. The reviews that may start fail later, because the fake judge does.
func TestRepositories(t *testing.T) {
	configPath, address := setUpReview(t)
	server, _, _ := strings.Cut(address, "/octo/")

	content, err := os.ReadFile(configPath) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name, allowed string
		remotes       []string
		args          []string
		refused       string
	}{
		{"change, allowed", "octo/*", nil, []string{address, "--dry-run"}, ""},
		{"change, left out", "ada/*", nil, []string{address}, "octo/app"},
		{"change, left out, dry run", "ada/*", nil, []string{address, "--dry-run"}, "octo/app"},
		{"branch, allowed", "octo/*", []string{server + "/octo/app"}, []string{"--base", "main"}, ""},
		{"branch, left out", "ada/*", []string{server + "/octo/app"}, []string{"--base", "main"}, "octo/app"},
		{
			"branch, fork", "ada/*",
			[]string{server + "/ada/app", server + "/octo/app"},
			[]string{"--base", "main"},
			"octo/app",
		},
		{"change, excluded", "!octo/*", nil, []string{address}, "octo/app"},
		{"change, others excluded", "!ada/*", nil, []string{address, "--dry-run"}, ""},
		{"branch, no remote", "octo/*", nil, []string{"--base", "main"}, ""},
		{"branch, other server", "ada/*", []string{"https://example.com/octo/app"}, []string{"--base", "main"}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			limited := strings.Replace(string(content), "[forges.test]\n",
				fmt.Sprintf("[forges.test]\nrepositories = [%q]\n", test.allowed), 1)
			//nolint:gosec // the test's own file
			if err := os.WriteFile(configPath, []byte(limited), 0o600); err != nil {
				t.Fatal(err)
			}

			for i, remote := range test.remotes {
				name := fmt.Sprintf("remote%d", i)
				gittest.Run(t, "", "", "remote", "add", name, remote)

				// A cleanup would come too late, because the context of the test has ended by then.
				defer gittest.Run(t, "", "", "remote", "remove", name)
			}

			var stdout, stderr bytes.Buffer

			code := run(
				t.Context(),
				"",
				append([]string{"review", "--profile", configPath}, test.args...),
				&stdout,
				&stderr,
			)
			if test.refused == "" {
				if code != exitFailed || !strings.Contains(stderr.String(), "because the judge") {
					t.Errorf("got exit code %d and\n%s", code, stderr.String())
				}

				return
			}

			advice := `add it to "repositories" there`
			if strings.HasPrefix(test.allowed, "!") {
				advice = `remove or narrow the "!" entry that matches it`
			}

			want := fmt.Sprintf(
				"Error: lgta may not review %s, because profile %q does not allow it; %s\n",
				test.refused,
				config.Name(configPath),
				advice,
			)
			if code != exitMisuse || stdout.String() != "" || stderr.String() != want {
				t.Errorf("got exit code %d, %q and\n%s", code, stdout.String(), stderr.String())
			}
		})
	}
}

// TestFiles runs the command with several profiles. The reviewers of each have a token of their own, and
// a command that leaves a trace whenever one is read. The fake judge fails, so a review that starts names the judge.
func TestFiles(t *testing.T) {
	github := &postingGitHub{state: "open"}
	configPath, address := setUpReviewOn(t, github)
	server, _, _ := strings.Cut(address, "/octo/")
	home := filepath.Dir(configPath)
	tokens := filepath.Join(home, "tokens")

	file := func(judge, forges string) string {
		return strings.ReplaceAll(forges, "SERVER", server) + fmt.Sprintf(`
[reviewers.%[1]s]
agent = "claude"
auth = "subscription"
token_command = "echo reviewer >>'%[2]s'; echo x"
model = "opus"

[review]
reviewers = ["%[1]s"]
judge = "%[1]s"
`, judge, tokens)
	}
	onServer := func(repositories string) string {
		return fmt.Sprintf(`
[forges.test]
type = "github"
url = "SERVER"
token_command = "echo forge >>'%s'; echo y"
repositories = [%s]
`, tokens, repositories)
	}

	const (
		several = "Error: several profiles cover octo/app: "
		unclear = `Error: the remote "remote%d" is not on a forge in any profile; `
	)

	mine, theirs := file("mine", onServer(`"!work/*"`)), file("theirs", onServer(`"work/*"`))
	split := map[string]string{"personal": mine, "work": theirs}
	moved := map[string]string{
		"personal": file("mine", onServer(`"ada/*"`)),
		"work":     file("theirs", onServer(`"octo/*"`)),
	}

	for _, test := range []struct {
		name    string
		files   map[string]string
		remotes []string
		args    string // ADDRESS stands for that of the pull request
		judge   string // of the review that starts, or nobody
		err     string
		tokens  string // that are read when no review starts
	}{
		{"address", split, nil, "ADDRESS --dry-run", "mine", "", ""},
		{"current branch", split, []string{"SERVER/octo/app"}, "--dry-run", "mine", "", ""},
		{"base", split, []string{"SERVER/work/app"}, "--base main", "theirs", "", ""},
		{"base by name", split, nil, "--base main --profile work", "theirs", "", ""},
		{"address, not in the named one", split, nil, "ADDRESS --profile work", "", "Error: lgta may not review octo/app", ""},
		{
			"base, not in the named one", split,
			[]string{"SERVER/octo/app"},
			"--base main --profile work", "",
			"Error: lgta may not review octo/app", "",
		},
		{"base without a remote", split, nil, "--base main", "", "Error: this clone has no remote; ", ""},
		{
			"base, unknown server", split,
			[]string{"https://example.com/octo/app"},
			"--base main", "",
			fmt.Sprintf(unclear, 0), "",
		},
		{
			"base, unknown server too", split,
			[]string{"SERVER/octo/app", "employer:octo/app"},
			"--base main", "",
			fmt.Sprintf(unclear, 1), "",
		},
		{
			"base, unknown server too, by name", split,
			[]string{"SERVER/octo/app", "employer:octo/app"},
			"--base main --profile personal", "mine",
			"", "",
		},
		{
			"base, two files", split,
			[]string{"SERVER/octo/app", "SERVER/work/app"},
			"--base main", "",
			`Error: the remotes of this clone belong to several profiles, "personal" and "work"`, "",
		},
		{"reviewer of the other file", split, nil, "ADDRESS --with theirs", "", `there is no reviewer "theirs"; use "mine"`, ""},
		{"in two files", map[string]string{"a": mine, "b": mine}, nil, "ADDRESS", "", several + `"a" and "b"`, ""},
		{"in two files, one named", map[string]string{"a": mine, "b": mine}, nil, "ADDRESS --dry-run --profile a", "mine", "", ""},
		{"broken second file", map[string]string{"a": mine, "b": "?"}, nil, "ADDRESS", "", "b.toml: line 1: ", ""},
		{
			"broken second file, one named",
			map[string]string{"a": mine, "b": "?"},
			nil, "ADDRESS --dry-run --profile a", "mine", "",
			"",
		},
		{
			"fork that only the upstream allows",
			map[string]string{"a": file("mine", onServer(`"octo/*"`))},
			[]string{"SERVER/ada/app"},
			"--dry-run", "mine", "", "",
		},
		{
			"fork that no forge allows, where only the second one allows the upstream",
			map[string]string{"a": file("mine", onServer(`"work/*"`)+
				strings.Replace(onServer(`"octo/*"`), "forges.test", "forges.upstream", 1))},
			[]string{"SERVER/ada/app"},
			"--dry-run", "mine", "", "",
		},
		{
			"base, fork that only the upstream allows",
			map[string]string{"a": file("mine", onServer(`"octo/*"`))},
			[]string{"SERVER/ada/app"},
			"--base main", "", "Error: lgta may not review ada/app", "",
		},
		{
			"left out, and so is the pull request",
			map[string]string{"a": file("mine", onServer(`"work/*"`))},
			[]string{"SERVER/ada/app"},
			"", "", "Error: lgta may not review octo/app", "forge\n",
		},
		{
			"left out, without a pull request",
			map[string]string{"a": file("mine", onServer(`"octo/*"`))},
			[]string{"SERVER/ada/none"},
			"", "",
			`; the profile does not allow ada/none, so if the change is in another repository, pass its URL`, "forge\n",
		},
		{
			"fork that no file of two allows", moved,
			[]string{"SERVER/eve/app"},
			"", "",
			"if the change of this branch is in another repository, pass its URL", "",
		},
		// The forge tells only with its token that the pull request is in octo/app.
		{
			"fork in the other file", moved,
			[]string{"SERVER/ada/app"},
			"", "",
			`the change is in octo/app, which belongs to profile "work", not "personal"`, "forge\n",
		},
		{
			"renamed into the other file", moved, nil, "OLD", "",
			`the change is in octo/app, which belongs to profile "work", not "personal"`, "forge\n",
		},
		{
			"renamed into no file",
			map[string]string{"personal": file("mine", onServer(`"ada/*"`))},
			nil, "OLD", "",
			"Error: lgta may not review octo/app", "forge\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			writeConfigs(t, test.files)

			if err := os.WriteFile(tokens, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			for i, remote := range test.remotes {
				name := fmt.Sprintf("remote%d", i)
				gittest.Run(t, "", "", "remote", "add", name, strings.Replace(remote, "SERVER", server, 1))

				if i == 0 {
					gittest.Run(t, "", "", "config", "branch.work.pushRemote", name)
				}

				// A cleanup would come too late, because the context of the test has ended by then.
				defer gittest.Run(t, "", "", "remote", "remove", name)
			}

			args := strings.NewReplacer("ADDRESS", address, "OLD", server+"/ada/app/pull/7").Replace(test.args)

			var stdout, stderr bytes.Buffer

			code := run(t.Context(), "", append([]string{"review"}, strings.Fields(args)...), &stdout, &stderr)

			read, err := os.ReadFile(tokens) //nolint:gosec // the test's own file
			if err != nil {
				t.Fatal(err)
			}

			if test.judge != "" {
				if code != exitFailed || !strings.Contains(stderr.String(), "because the judge "+test.judge+" ") ||
					!strings.Contains(stderr.String(), "Profile: "+os.Getenv("XDG_CONFIG_HOME")) {
					t.Errorf("got exit code %d and\n%s", code, stderr.String())
				}

				return
			}

			if code != exitMisuse || stdout.String() != "" || !strings.Contains(stderr.String(), test.err) ||
				string(read) != test.tokens {
				t.Errorf("got exit code %d, the tokens %q, %q and\n%s", code, read, stdout.String(), stderr.String())
			}
		})
	}
}

// TestLocalOnly checks that a reviewer with local_only reviews a branch, but no pull request, whoever names it.
func TestLocalOnly(t *testing.T) {
	github := &postingGitHub{state: "open"}
	configPath, address := setUpReviewOn(t, github)

	const refusal = `reviewer "deep" is only for local branches (--base); pick another one`

	content, err := os.ReadFile(configPath) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}

	content = append(content, `
[reviewers.deep]
agent = "claude"
auth = "subscription"
token_env = "CLAUDE_CODE_OAUTH_TOKEN"
model = "opus"
local_only = true
`...)
	if err := os.WriteFile(configPath, content, 0o600); err != nil { //nolint:gosec // the test's own file
		t.Fatal(err)
	}

	for _, test := range []struct {
		name, args, body string
		code             int
		want             string
	}{
		// The fake judge fails, so a review that starts ends with that.
		{"branch", "--base main --with deep", "", exitFailed, "Reviewing 1 file with deep\n"},
		{"pull request", address + " --with deep", "", exitMisuse, refusal},
		{"dry run", address + " --with deep --dry-run", "", exitMisuse, refusal},
		{
			"description", address, "lgta: reviewers=deep", exitFailed,
			`the line "lgta: reviewers=" in the description: ` + refusal,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			github.body = test.body

			var stdout, stderr bytes.Buffer

			args := append([]string{"review", "--profile", configPath}, strings.Fields(test.args)...)

			code := run(t.Context(), "", args, &stdout, &stderr)
			if code != test.code || !strings.Contains(stderr.String(), test.want) {
				t.Errorf("got exit code %d and\n%s", code, stderr.String())
			}
		})
	}
}

// TestFilesWithoutReview checks list and show with several files: list has the rounds of the file that a review would use, and
// show reads a change that "repositories" leaves out.
func TestFilesWithoutReview(t *testing.T) {
	configPath, address := setUpReview(t)

	content, err := os.ReadFile(configPath) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}

	file := func(repositories string, rounds int) string {
		return strings.Replace(string(content), "[forges.test]\n",
			fmt.Sprintf("[forges.test]\nrepositories = [%q]\n", repositories), 1) + fmt.Sprintf("rounds = %d\n", rounds)
	}

	run(t.Context(), "", []string{"review", address, "--dry-run", "--profile", configPath}, io.Discard, io.Discard)

	for _, test := range []struct {
		first, second string // their repositories
		rounds, json  string
		isShown       bool
	}{
		{"!octo/*", "octo/*", " 0 of 5 ", `"rounds_allowed": 5`, true},
		{"ada/*", "work/*", " 0 of unknown ", `"rounds_allowed": null`, false},
		{"octo/*", "octo/app", " 0 of unknown ", `"rounds_allowed": null`, false},
	} {
		writeConfigs(t, map[string]string{"a": file(test.first, 4), "b": file(test.second, 5)})

		if got := runOK(t, "list"); !strings.Contains(got, test.rounds) {
			t.Errorf("%v: list: got\n%s", test, got)
		}

		if got := runOK(t, "list", "--json"); !strings.Contains(got, test.json) {
			t.Errorf("%v: list --json: got\n%s", test, got)
		}

		var stderr bytes.Buffer

		code := run(t.Context(), "", []string{"show", address}, io.Discard, &stderr)
		if (code == exitOK) != test.isShown || !test.isShown &&
			!strings.Contains(stderr.String(), `"a" and "b"`) {
			t.Errorf("%v: show: got exit code %d and\n%s", test, code, stderr.String())
		}
	}

	writeConfigs(t, map[string]string{"a": file("ada/*", 4)})

	if got := runOK(t, "show", address); !strings.Contains(got, "Dry run of ") {
		t.Errorf("show of one that is left out: got\n%s", got)
	}

	// At its old address, the change is in a, but a review uses b.
	writeConfigs(t, map[string]string{"a": file("ada/*", 4), "b": file("octo/*", 5)})

	old := strings.Replace(address, "/octo/", "/ada/", 1)
	if got := runOK(t, "show", old, "--json"); !strings.Contains(got, `"rounds_allowed": 5`) {
		t.Errorf("show of one that has moved: got\n%s", got)
	}

	writeConfigs(t, map[string]string{"a": file("ada/*", 4)})

	if got := runOK(t, "show", old, "--json"); !strings.Contains(got, `"rounds_allowed": null`) {
		t.Errorf("show of one that has moved to where no review may go: got\n%s", got)
	}
}

// TestSetUpAgents checks that a judge that is also a reviewer is set up once, and that another one gets its own agent.
func TestSetUpAgents(t *testing.T) {
	t.Setenv("TEST_TOKEN", "token")

	reviewer := func(name string) *config.Reviewer {
		return &config.Reviewer{
			Name: name, Agent: agent.KindClaude, Auth: agent.AuthSubscription, TokenEnv: "TEST_TOKEN", Model: "haiku",
		}
	}
	first, second := reviewer("first"), reviewer("second")

	for _, judge := range []*config.Reviewer{first, second} {
		pipeline := &review.Pipeline{}

		err := setUpAgents(
			t.Context(),
			pipeline,
			container.New(t.TempDir(), t.Output()),
			[]*config.Reviewer{first},
			judge,
		)
		if err != nil {
			t.Fatal(err)
		}

		if len(pipeline.Reviewers) != 1 || pipeline.Judge.Name != judge.Name ||
			(pipeline.Judge.Agent == pipeline.Reviewers[0].Agent) != (judge == first) ||
			pipeline.Judge.Plan != pipeline.Reviewers[0].Plan {
			t.Errorf("with the judge %s: got %+v", judge.Name, pipeline)
		}
	}
}

// TestSetUpAgentsSharedToken checks that the command for a token runs once in a review, although two reviewers and the
// judge use it, and again in the next review, when the token can be another one.
func TestSetUpAgentsSharedToken(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")

	reviewer := func(name string) *config.Reviewer {
		return &config.Reviewer{
			Name: name, Agent: agent.KindClaude, Auth: agent.AuthSubscription, Model: "haiku",
			TokenCommand: fmt.Sprintf("echo x >>'%s'; echo token", calls),
		}
	}

	for _, want := range []string{"x\n", "x\nx\n"} {
		err := setUpAgents(
			t.Context(),
			&review.Pipeline{},
			container.New(t.TempDir(), t.Output()),
			[]*config.Reviewer{reviewer("first"), reviewer("second")},
			reviewer("judge"),
		)
		if err != nil {
			t.Fatal(err)
		}

		if got, err := os.ReadFile(calls); err != nil || string(got) != want { //nolint:gosec // the test's own file
			t.Errorf("got the calls %q, %v, want %q", got, err, want)
		}
	}
}
