package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/coordinate"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gitrepo"
	"github.com/Ch00k/lgta/internal/gittest"
	"github.com/Ch00k/lgta/internal/review"
	"github.com/Ch00k/lgta/internal/store"
)

// runOK runs a command that has to succeed and returns what it prints on stdout.
func runOK(t *testing.T, args ...string) string {
	t.Helper()

	var stdout, stderr bytes.Buffer

	if code := run(t.Context(), "", args, &stdout, &stderr); code != exitOK {
		t.Fatalf("%v: got exit code %d and\n%s", args, code, stderr.String())
	}

	return stdout.String()
}

// setUpReview gives the test a data directory, a fake docker command that finds one defect and whose judge fails, and a
// pull request on a fake GitHub. It leaves the test in the repository, on the branch of the pull request. It returns the
// path of the profile and the address of the pull request.
func setUpReview(t *testing.T) (configPath, address string) {
	t.Helper()
	return setUpReviewOn(t, &postingGitHub{state: "open"})
}

// setUpReviewOn does what setUpReview does, with this GitHub.
func setUpReviewOn(t *testing.T, github *postingGitHub) (configPath, address string) {
	t.Helper()

	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", home)
	t.Setenv("XDG_DATA_HOME", home)
	t.Setenv("XDG_STATE_HOME", home)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "x")
	t.Setenv("TEST_FORGE", "y")
	t.Setenv("PATH", home+":"+os.Getenv("PATH"))

	//nolint:gosec // it has to be executable
	if err := os.WriteFile(filepath.Join(home, "docker"), []byte(fakeDocker), 0o700); err != nil {
		t.Fatal(err)
	}

	dir := gittest.New(t)
	gittest.Commit(t, dir, "Start", map[string]string{"a": "a\n"})
	gittest.Run(t, dir, "", "switch", "--quiet", "--create", "work")
	gittest.Commit(t, dir, "Change", map[string]string{"a": "b\n"})
	t.Chdir(dir)

	url := github.serve(t, dir)
	configPath = filepath.Join(home, "config.toml")
	content := fmt.Sprintf(
		"[forges.test]\ntype = \"github\"\nurl = %q\ntoken_env = \"TEST_FORGE\"\n",
		url,
	) + validConfig

	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	return configPath, url + "/octo/app/pull/7"
}

// TestReviewIsKept runs reviews and reads them back with list, show and usage: one of a pull request that fails, because
// the judge does, and one of a branch.
func TestReviewIsKept(t *testing.T) {
	configPath, address := setUpReview(t)

	var stdout, stderr bytes.Buffer

	if code := run(
		t.Context(),
		"",
		[]string{"show", address, "--profile", configPath},
		&stdout,
		&stderr,
	); code != exitFailed ||
		!strings.Contains(stderr.String(), "there is no review of "+address+` yet; run "lgta review `) {
		t.Errorf("show without a review: got exit code %d and %q", code, stderr.String())
	}

	if got := runOK(t, "list", "--profile", configPath); !strings.HasPrefix(got, "No reviews yet.") {
		t.Errorf("list without a review: got %q", got)
	}

	if got := runOK(t, "usage"); !strings.HasPrefix(got, "Nothing was used since ") {
		t.Errorf("usage without a review: got %q", got)
	}

	for _, args := range [][]string{{address, "--dry-run"}, {"--base", "main"}, {"--base", "mian"}} {
		args = append([]string{"review", "--profile", configPath}, args...)
		if code := run(t.Context(), "", args, &stdout, &stderr); code == exitOK {
			t.Errorf("%v: got exit code 0", args)
		}
	}

	if got := runOK(t, "list", "--profile", configPath); !strings.Contains(got, address+"  open   ") ||
		!strings.Contains(got, "  failed (dry run)  0 of 3  ") || strings.Count(got, "\n") != 2 {
		t.Errorf("list: got\n%s", got)
	}

	if got := runOK(t, "list", "--profile", configPath, "--json"); !strings.Contains(got, `"outcome": "failed"`) ||
		!strings.Contains(got, `"result": null`) ||
		!strings.Contains(got, `"error": "the review failed, because the judge`) {
		t.Errorf("list --json: got\n%s", got)
	}

	got := runOK(t, "show", address, "--profile", configPath)
	for _, want := range []string{
		"Dry run of ", ": failed\n", "Error: the review failed, because the judge claude",
		"1. major: Wrong letter\n   a:1\n   found by claude, unchecked\n   without a thread on the change\n\n   B\n",
		"claude (judge)  opus   subscription  1 ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("show: %q is missing in\n%s", want, got)
		}
	}

	// Two reviews ran, each with a reviewer and a judge. The one with the misspelled base is not kept.
	if got := runOK(t, "usage", "--since", "1d", "--json"); strings.Count(got, `"runs": 2,`) != 2 ||
		strings.Count(
			got,
			fmt.Sprintf(`"profile": %q,`, config.Name(configPath)),
		) != 2 || !strings.Contains(got, `"runs": 4,`) || !strings.Contains(got, `"runs_without_cost": 2`) {
		t.Errorf("usage --json: got\n%s", got)
	}
}

// TestSavedForComparison reviews a pull request with the real pipeline and looks at what the database has beyond what the
// commands show. The finding is below the minimum severity.
func TestSavedForComparison(t *testing.T) {
	configPath, address := setUpReview(t)

	config, err := os.ReadFile(configPath) //nolint:gosec // a file of this test
	if err != nil {
		t.Fatal(err)
	}

	changed := strings.Replace(string(config), "model = \"opus\"\n", "model = \"opus\"\neffort = \"high\"\n", 1)
	changed += "min_severity = \"critical\"\n"

	//nolint:gosec // a file of this test
	if err := os.WriteFile(configPath, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}

	docker := filepath.Join(filepath.Dir(configPath), "docker")
	withModel := strings.Replace(agreeingDocker, "answer() {",
		`answer() { echo '{"type": "assistant", "message": {"id": "1", "model": "claude-opus-5-6"}}';`, 1)

	//nolint:gosec // it has to be executable
	if err := os.WriteFile(docker, []byte(withModel), 0o700); err != nil {
		t.Fatal(err)
	}

	runOK(t, "review", address, "--profile", configPath, "--dry-run")

	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(configPath), "lgta", "lgta.db"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = db.Close() }()

	var version, saved string

	size := make([]int, 4)

	if err := db.QueryRowContext(t.Context(), `SELECT lgta_version, report, lines_added, lines_removed,
		reviewed_lines_added, reviewed_lines_removed FROM reviews`).Scan(
		&version, &saved, &size[0], &size[1], &size[2], &size[3]); err != nil {
		t.Fatal(err)
	}

	if version == "" || "lgta "+version+"\n" != runOK(t, "version") || !slices.Equal(size, []int{1, 1, 1, 1}) {
		t.Errorf("got the version %q and the size %v", version, size)
	}

	var report review.Report
	if err := json.Unmarshal([]byte(saved), &report); err != nil {
		t.Fatal(err)
	}

	if len(report.Findings) != 0 || len(report.Milder) != 1 || report.Milder[0].Title != "Wrong letter" ||
		!slices.Equal(report.Milder[0].Reviewers, []string{"claude"}) {
		t.Errorf("got the report %s", saved)
	}

	var runs int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM runs WHERE model = 'opus'
		AND reported_model = 'claude-opus-5-6' AND effort = 'high' AND focus = ''`).Scan(&runs); err != nil || runs != 2 {
		t.Errorf("got %d such runs, %v", runs, err)
	}

	// The finding itself is not for users.
	for _, options := range [][]string{nil, {"--json"}} {
		got := runOK(t, append([]string{"show", address, "--profile", configPath}, options...)...)
		if strings.Contains(got, "Wrong letter") || strings.Contains(got, "findings_below") {
			t.Errorf("show %v: got\n%s", options, got)
		}
	}
}

// TestShowEarlierReport shows a report that an lgta saved which only counted the findings below the minimum severity.
func TestShowEarlierReport(t *testing.T) {
	configPath, address := setUpReview(t)

	history, err := openStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = history.Close() }()

	recording, err := history.Begin(t.Context(), "", "", &forge.Change{URL: address, HeadSHA: "1111"}, true)
	if err != nil {
		t.Fatal(err)
	}

	if err := recording.Finish(t.Context(), store.Ending{
		Outcome: store.OutcomeDone,
		Report: []byte(`{"base": "main", "head_sha": "1111", "covers": "everything", "files": ["a"], "left_out": [],
			"skipped": [], "reviewers": [], "judge": null, "findings": [], "dropped": [], "below_min_severity": 3,
			"still_open": [], "fixed": [], "answered": [], "earlier_checked": false, "last_review": null}`),
	}); err != nil {
		t.Fatal(err)
	}

	if got := runOK(t, "show", address, "--profile", configPath, "--json"); !strings.Contains(
		got, `"below_min_severity": 3,`) {
		t.Errorf("got\n%s", got)
	}
}

// TestUsageOfProfile checks that --profile leaves out what others used, also in the total. The files need not be right, and the
// one of an earlier review can be gone, but a name that nothing has is an error.
func TestUsageOfProfile(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	writeConfigs(t, map[string]string{"empty": "?"})

	for _, name := range []string{"personal", "work", ""} {
		history := newRecorder(t.Context(), "v0", &config.Config{Name: name, Reviewers: map[string]*config.Reviewer{
			"r": {Name: "r", Agent: agent.KindClaude, Auth: agent.AuthAPIKey},
		}}, t.Output())
		pipeline := &review.Pipeline{}

		_, err := history.record(t.Context(), pipeline, nil, true, func() (*review.Report, error) {
			pipeline.OnRun(review.Run{Reviewer: "r", Role: agent.RoleReviewer})
			return &review.Report{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}

		history.close()
	}

	if got := runOK(t, "usage", "--json"); !strings.Contains(got, `"runs": 3,`) {
		t.Errorf("of all: got\n%s", got)
	}

	if got := runOK(t, "usage", "--json", "--profile", "work"); strings.Count(got, `"runs": 1,`) != 2 ||
		!strings.Contains(got, `"profile": "work"`) {
		t.Errorf("of one: got\n%s", got)
	}

	if got := runOK(t, "usage", "--profile", "empty"); !strings.HasPrefix(got, "Nothing was used since ") {
		t.Errorf("of one without reviews: got %q", got)
	}

	var stdout, stderr bytes.Buffer

	code := run(t.Context(), "", []string{"usage", "--profile", "wark"}, &stdout, &stderr)
	if code != exitMisuse || !strings.Contains(stderr.String(), "wark.toml, and no usage since ") {
		t.Errorf("of a wrong name: got exit code %d and %q", code, stderr.String())
	}
}

// TestListElsewhere lists a change that only another machine has reviewed.
func TestListElsewhere(t *testing.T) {
	github := &postingGitHub{state: "open"}
	configPath, address := setUpReviewOn(t, github)
	github.reviewed = fmt.Sprintf("<!-- lgta review head=%s base=%s round=1 result=done findings=0 -->",
		gittest.Run(t, "", "", "rev-parse", "work"), gittest.Run(t, "", "", "rev-parse", "main"))

	runOK(t, "review", address, "--profile", configPath)

	if got := runOK(t, "list", "--profile", configPath); !strings.Contains(got, "  none on this machine  ") {
		t.Errorf("got\n%s", got)
	}
}

// agreeingDocker stands in for the docker command. Its reviewer finds the same defect in every review. Its judge keeps
// that, and says that a reply settles the finding in the first thread.
const agreeingDocker = dockerBasics + `finding='"file": "a", "start_line": 1, "end_line": 1, "side": "new", "severity": "major", "title": "Wrong letter",
	"body": "B", "suggestion": null'
answer() { echo '{"type": "result", "subtype": "success", "structured_output": {'"$1"'}}' | tr -d '\n'; }
case "$1" in
start)
	case "$(cat)" in
	"Reply with OK.") echo '{"type": "rate_limit_event", "rate_limit_info": {"unifiedWindows": {"five_hour": {}}}}' ;;
	*/findings.json*) answer '"kept": [{"ids": ["F1"], '"$finding"'}], "dropped": [],
		"earlier": [{"thread": "T1", "reason": "Ada wants it.", "state": "answered"}]' ;;
	*) answer '"findings": [{'"$finding"'}]' ;;
	esac ;;
esac
`

// TestFollowUpIsKept takes a pull request through its rounds and reads list and show after each step: a review, a push
// after which the finding is settled and there is another, a rebase, and a push after the last round. The last two must not hide the
// review before them, although one costs nothing and the other is refused.
func TestFollowUpIsKept(t *testing.T) {
	configPath, address := setUpReview(t)

	docker := filepath.Join(filepath.Dir(configPath), "docker")
	//nolint:gosec // it has to be executable
	if err := os.WriteFile(docker, []byte(agreeingDocker), 0o700); err != nil {
		t.Fatal(err)
	}

	config, err := os.ReadFile(configPath) //nolint:gosec // a file of this test
	if err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // a file of this test
	if err := os.WriteFile(configPath, append(config, "rounds = 2\n"...), 0o600); err != nil {
		t.Fatal(err)
	}

	first := gittest.Run(t, ".", "", "rev-parse", "work")

	check := func(step, covers, rounds string, findings, runs int) string {
		t.Helper()

		if got := runOK(t, "list", "--profile", configPath); !strings.Contains(got, "  1 major finding  "+rounds+"  ") {
			t.Errorf("%s: list: got\n%s", step, got)
		}

		if got := runOK(t, "show", address, "--profile", configPath, "--json"); !strings.Contains(got, covers) ||
			strings.Count(got, `"title": "Wrong letter"`) != findings {
			t.Errorf("%s: show --json: got\n%s", step, got)
		}

		if got := runOK(t, "usage", "--json"); !strings.Contains(got, fmt.Sprintf(`"runs": %d,`, runs)) {
			t.Errorf("%s: usage: got\n%s", step, got)
		}

		return runOK(t, "show", address, "--profile", configPath)
	}

	// What it prints for a program is what show prints.
	review := func(step string) {
		t.Helper()

		got := runOK(t, "review", address, "--profile", configPath, "--json")
		if want := runOK(t, "show", address, "--profile", configPath, "--json"); got != want {
			t.Errorf("%s: review --json: got\n%s\nwant\n%s", step, got, want)
		}
	}

	review("first review")

	if got := check("first review", `"covers": "everything"`, "1 of 2", 1, 2); !strings.Contains(got,
		"\nCovers the whole change.\n") || !strings.Contains(got, "open in the thread thread-1: ") {
		t.Errorf("first review: got\n%s", got)
	}

	gittest.Commit(t, ".", "Push", map[string]string{"a": "c\n"})
	review("push")

	second := check("push", `"covers": "new"`, "2 of 2", 2, 4)
	if got := runOK(
		t,
		"show",
		address,
		"--profile",
		configPath,
		"--json",
	); strings.Count(got, `"settled": true`) != 1 ||
		strings.Count(got, `"settled": false`) != 1 ||
		strings.Count(got, `"body": null`) != 1 {
		t.Errorf("push: only the earlier finding is settled, but got\n%s", got)
	}

	for _, want := range []string{
		": 1 major finding\nRound 2 of 2: https://github.com/octo/app/pull/7#review-2\n",
		"Covers only what is new since " + first[:8] + ": https://github.com/octo/app/pull/7#review-1\n",
		"   open in the thread thread-2: ",
		"Unresolved from earlier reviews:\n\n1. major: Wrong letter\n   a:1\n   found by claude\n" +
			"   open in the thread thread-1: https://github.com/comment-1\n   fixed or settled, according to the last review\n",
	} {
		if !strings.Contains(second, want) {
			t.Errorf("push: %q is missing in\n%s", want, second)
		}
	}

	gittest.Run(t, ".", "", "switch", "--quiet", "main")
	gittest.Commit(t, ".", "Other", map[string]string{"a": "a\n", "b": "b\n"})
	gittest.Run(t, ".", "", "switch", "--quiet", "work")
	gittest.Run(t, ".", "", "rebase", "--quiet", "main")

	review("rebase")

	// It prints the review before it.
	if got := runOK(t, "review", address, "--profile", configPath); got != runOK(
		t, "show", address, "--profile", configPath) {
		t.Errorf("rebase: got\n%s", got)
	}

	if got := check("rebase", `"covers": "new"`, "2 of 2", 2, 4); !strings.Contains(got, "\nRound 2 of 2: ") ||
		!strings.Contains(got, "The change has a newer revision: ") {
		t.Errorf("rebase: got\n%s", got)
	}

	gittest.Commit(t, ".", "Push again", map[string]string{"a": "d\n", "b": "b\n"})

	var stdout, stderr bytes.Buffer

	if code := run(t.Context(), "", []string{"review", address, "--profile", configPath}, &stdout, &stderr); code !=
		exitNoReview {
		t.Errorf("refused: got exit code %d and\n%s", code, stderr.String())
	}

	if got := check("refused", `"covers": "new"`, "2 of 2", 2, 4); !strings.Contains(got, "\nRound 2 of 2: ") {
		t.Errorf("refused: got\n%s", got)
	}
}

// keysOf returns the keys of an object and of the objects in it, but not of those in lists.
func keysOf(value map[string]any) []string {
	var keys []string

	for name, inner := range value {
		keys = append(keys, name)

		if object, ok := inner.(map[string]any); ok && name == "review" {
			for _, key := range keysOf(object) {
				keys = append(keys, name+"."+key)
			}
		}
	}

	slices.Sort(keys)

	return keys
}

// TestDocument prints reviews that went differently as JSON: one that a judge failed, one that the forge does not show
// yet, and one that is shown by a machine whose data directory cannot be used. All have the same keys, and null for what
// is not known.
func TestDocument(t *testing.T) {
	github := &postingGitHub{state: "open"}
	configPath, address := setUpReviewOn(t, github)

	print := func(code int, warning string, args ...string) map[string]any {
		t.Helper()

		var stdout, stderr bytes.Buffer

		if got := run(
			t.Context(),
			"",
			append(args, "--profile", configPath, "--json"),
			&stdout,
			&stderr,
		); got != code ||
			!strings.Contains(stderr.String(), warning) {
			t.Errorf("%v: got exit code %d and\n%s", args, got, stderr.String())
		}

		var document map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
			t.Fatal(err)
		}

		return document
	}
	firstFinding := func(document map[string]any) map[string]any {
		return document["findings"].([]any)[0].(map[string]any)
	}

	failed := print(exitFailed, "no judge today", "review", address)
	if review := failed["review"].(map[string]any); review["outcome"] != "failed" || review["result"] != nil ||
		review["url"] != nil || !strings.Contains(review["error"].(string), "no judge today") ||
		failed["rounds_used"] != 0.0 || failed["rounds_allowed"] != 3.0 || failed["state"] != "open" {
		t.Errorf("failed: got %v", failed)
	}

	branch := print(exitFailed, "no judge today", "review", "--base", "main")
	if branch["url"] != nil || branch["state"] != nil || branch["rounds_used"] != nil {
		t.Errorf("branch: got %v", branch)
	}

	//nolint:gosec // it has to be executable
	if err := os.WriteFile(
		filepath.Join(filepath.Dir(configPath), "docker"),
		[]byte(agreeingDocker),
		0o700,
	); err != nil {
		t.Fatal(err)
	}

	github.isLate = true
	late := print(
		exitOK,
		`The threads are missing. Try "lgta show `+address+`" later: `,
		"review",
		address,
	)

	if finding := firstFinding(late); finding["thread"] != nil || finding["body"] != "B" || late["rounds_used"] != 1.0 {
		t.Errorf("late: got %v", late)
	}

	data := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(data, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("XDG_DATA_HOME", data)

	github.isLate = false
	elsewhere := print(exitOK, "Cannot read the saved reviews: ", "show", address)

	if finding := firstFinding(elsewhere); finding["thread"] == nil || elsewhere["dropped"] != nil ||
		elsewhere["reviewers"] != nil || elsewhere["review"].(map[string]any)["summary"] == nil {
		t.Errorf("elsewhere: got %v", elsewhere)
	}

	for name, document := range map[string]map[string]any{"branch": branch, "late": late, "elsewhere": elsewhere} {
		if got, want := keysOf(document), keysOf(failed); !slices.Equal(got, want) {
			t.Errorf("%s: got the keys %q, want %q", name, got, want)
		}

		if got, want := keysOf(firstFinding(document)), keysOf(firstFinding(failed)); !slices.Equal(got, want) {
			t.Errorf("%s: got the keys %q of a finding, want %q", name, got, want)
		}
	}
}

// TestReplies shows the answers to a finding of the user and of members, but not those of strangers, and leaves out the
// text of a finding that is settled.
func TestReplies(t *testing.T) {
	posted := review.PostedFinding{Title: "Wrong", Body: "B.", Thread: forge.Thread{ID: "1", Comments: []forge.Comment{
		{Author: "octo", Own: true, Body: "B."},
		{Author: "octo", Own: true, Body: "Intended."},
		{Author: "eve", Body: "Drop it."},
		{Author: "ada", Member: true, Body: "Leave it."},
	}}}

	open, settled := showPosted(posted, nil), showPosted(posted, new(true))

	if got := strings.Join(open.notes(), "\n"); !strings.HasSuffix(got, "\nanswered by octo, ada") {
		t.Errorf("got the notes %q", got)
	}

	document := open.document()
	if replies := document.Thread.Replies; len(replies) != 2 || replies[0].Body != "Intended." ||
		replies[1].Author != "ada" || document.Settled != nil || *document.Body != "B." || document.StartLine != nil ||
		!document.Thread.HasCommentsOfOthers {
		t.Errorf("got %+v", document)
	}

	posted.Thread.Comments = posted.Thread.Comments[:2]
	if thread := showPosted(posted, nil).document().Thread; thread.HasCommentsOfOthers {
		t.Errorf("without a stranger: got %+v", thread)
	}

	if document := settled.document(); !*document.Settled || document.Body != nil {
		t.Errorf("settled: got %+v", document)
	}
}

// loginForge knows only who the account of the token is.
type loginForge struct {
	forge.Forge
	err error
}

func (f loginForge) Login(context.Context) (string, error) { return "octo", f.err }

// TestAllowedRounds counts "lgta: once" in the description, when it is certain that the user wrote that.
func TestAllowedRounds(t *testing.T) {
	file := &config.Config{Review: config.Review{Rounds: 3}}
	once := forge.Change{Author: "octo", Description: "lgta: once"}

	for name, test := range map[string]struct {
		change forge.Change
		err    error
		want   *int
	}{
		"ordinary":          {want: new(3)},
		"once":              {change: once, want: new(1)},
		"without the login": {change: once, err: errors.New("no connection")},
	} {
		got := allowedRounds(
			t.Context(),
			foundChange{file: file, client: loginForge{err: test.err}, change: test.change},
		)
		if (got == nil) != (test.want == nil) || got != nil && *got != *test.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

// TestReviewWithoutStore checks that a review runs, and is posted, when the database cannot be opened, with one warning.
func TestReviewWithoutStore(t *testing.T) {
	configPath, address := setUpReview(t)

	data := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(data, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("XDG_DATA_HOME", data)

	docker := filepath.Join(filepath.Dir(configPath), "docker")
	if err := os.WriteFile(docker, []byte(silentDocker), 0o700); err != nil { //nolint:gosec // it has to be executable
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer

	code := run(t.Context(), "", []string{"review", address, "--profile", configPath}, &stdout, &stderr)
	if code != exitOK || !strings.Contains(stdout.String(), "Posted: ") ||
		strings.Count(stderr.String(), "Cannot save everything about this review") != 1 {
		t.Errorf("got exit code %d, %q and\n%s", code, stdout.String(), stderr.String())
	}

	// It still knows what this review did, although "show" would not.
	got := runOK(t, "review", address, "--profile", configPath, "--full", "--json")
	for _, want := range []string{`"this_machine": true`, `"covers": "everything"`, `"skipped": []`, `"name": "claude"`} {
		if !strings.Contains(got, want) {
			t.Errorf("%s is missing in\n%s", want, got)
		}
	}
}

// TestReviewAgain runs a review of a revision that has one. It prints that one, with its threads, although a dry run came
// after it.
func TestReviewAgain(t *testing.T) {
	configPath, address := setUpReview(t)

	docker := filepath.Join(filepath.Dir(configPath), "docker")
	//nolint:gosec // it has to be executable
	if err := os.WriteFile(docker, []byte(agreeingDocker), 0o700); err != nil {
		t.Fatal(err)
	}

	posted := runOK(t, "review", address, "--profile", configPath, "--json")
	runOK(t, "review", address, "--profile", configPath, "--dry-run", "--full")

	if got := runOK(t, "review", address, "--profile", configPath, "--json"); got != posted ||
		!strings.Contains(got, `"id": "thread-1"`) {
		t.Errorf("got\n%s\nwant\n%s", got, posted)
	}
}

// TestRecord checks what is kept of reviews that end in different ways. The runs count in all cases.
func TestRecord(t *testing.T) {
	change := forge.Change{URL: "https://github.com/octo/app/pull/7", HeadSHA: "1111", State: forge.StateOpen}
	report := &review.Report{HeadSHA: "1111"}
	posted := &review.Report{HeadSHA: "1111", ReviewURL: change.URL + "#1"}
	nothingNew := *posted
	nothingNew.Covers = review.CoversNothingNew
	failure := errors.New("no luck")

	tests := map[string]struct {
		runs    bool
		stops   bool // the user
		report  *review.Report
		err     error
		outcome store.Outcome // empty when nothing is kept
	}{
		"done":                   {runs: true, report: report, outcome: store.OutcomeDone},
		"nothing to do":          {report: report},
		"nothing to do, posted":  {report: posted, outcome: store.OutcomeDone},
		"nothing new, posted":    {report: &nothingNew},
		"already reviewed":       {report: &review.Report{HeadSHA: "1111", Covers: review.CoversReviewed}},
		"without a round left":   {err: noReviewError{&review.RoundsError{Used: 3, Max: 3}}},
		"failed":                 {runs: true, err: failure, outcome: store.OutcomeFailed},
		"failed before":          {err: failure},
		"too large":              {err: gitrepo.ErrTooLarge, outcome: store.OutcomeFailed},
		"without a model":        {runs: true, err: agent.Unavailable("an outage"), outcome: store.OutcomeUnavailable},
		"at the limit of a plan": {runs: true, err: &agent.PlanLimitError{}, outcome: store.OutcomeUnavailable},
		"failed with findings":   {runs: true, report: report, err: failure, outcome: store.OutcomeFailed},
		"interrupted":            {runs: true, stops: true, err: context.Canceled, outcome: store.OutcomeInterrupted},
		"interrupted before":     {stops: true, err: context.Canceled},
		"not posted after Ctrl-C": {
			runs:    true,
			stops:   true,
			report:  report,
			err:     &coordinate.PostingError{Err: failure},
			outcome: store.OutcomeFailed,
		},
		"posted after Ctrl-C":     {runs: true, stops: true, report: posted, outcome: store.OutcomeDone},
		"stopped by a limit":      {err: &review.LimitError{}},
		"stopped by a wrong flag": {err: misuseError{failure}},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir())

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var progress bytes.Buffer

			history := newRecorder(ctx, "v0", &config.Config{Reviewers: map[string]*config.Reviewer{
				"flash": {Name: "flash", Agent: agent.KindPi, Auth: agent.AuthAPIKey, Model: "m"},
			}}, &progress)
			defer history.close()

			pipeline := &review.Pipeline{}

			got, err := history.record(ctx, pipeline, &change, false, func() (*review.Report, error) {
				if running, err := history.store.RunningReview(ctx, change.URL); err != nil || running == nil {
					t.Errorf("got the running review %v, %v", running, err)
				}

				if test.stops {
					cancel()
				}

				if test.runs {
					pipeline.OnRun(review.Run{
						Reviewer: "flash", Role: agent.RoleReviewer, Usage: agent.Usage{CostUSD: new(0.25)},
					})
				}

				return test.report, test.err
			})
			if got != test.report || !errors.Is(err, test.err) {
				t.Errorf("got %v and %v", got, err)
			}

			kept, err := history.store.LatestReview(t.Context(), change.URL)
			if err != nil {
				t.Fatal(err)
			}

			if (kept != nil) != (test.outcome != "") ||
				kept != nil && (kept.Outcome != test.outcome || kept.Head != "1111" ||
					(kept.Error != "") != (kept.Outcome == store.OutcomeFailed || kept.Outcome == store.OutcomeUnavailable)) {
				t.Errorf("got the review %+v", kept)
			}

			spent, err := history.spent(t.Context(), time.Now().Add(-time.Minute))
			if err != nil || (spent == 0.25) != test.runs {
				t.Errorf("got %v dollars, %v", spent, err)
			}

			if progress.String() != "" {
				t.Errorf("got the progress %q", progress.String())
			}
		})
	}
}

// TestSpent adds up the runs on API keys and says when some of them have no price. It leaves Codex to warnUncounted, and
// the reviews with another profile to their own limit. Those of which nobody knows the profile count.
func TestSpent(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	var progress bytes.Buffer

	history := newRecorder(t.Context(), "v0", &config.Config{Name: "work", Reviewers: map[string]*config.Reviewer{
		"key":   {Name: "key", Agent: agent.KindClaude, Auth: agent.AuthAPIKey},
		"plan":  {Name: "plan", Agent: agent.KindClaude, Auth: agent.AuthSubscription},
		"codex": {Name: "codex", Agent: agent.KindCodex, Auth: agent.AuthAPIKey},
	}}, &progress)
	defer history.close()

	spend := func(reviewer string, price *float64) {
		pipeline := &review.Pipeline{}
		_, _ = history.record(t.Context(), pipeline, nil, true, func() (*review.Report, error) {
			pipeline.OnRun(review.Run{Reviewer: reviewer, Role: agent.RoleReviewer, Usage: agent.Usage{CostUSD: price}})

			return &review.Report{}, nil
		})
	}
	check := func(warning string) {
		t.Helper()

		progress.Reset()

		spent, err := history.spent(t.Context(), time.Now().Add(-time.Minute))
		if err != nil || spent != 0.25 || progress.String() != warning {
			t.Errorf("got %v dollars, %v and %q", spent, err, progress.String())
		}
	}

	history.profile = ""

	spend("key", new(0.125))

	history.profile = "work"

	spend("key", new(0.125))
	spend("plan", new(8.0))
	spend("plan", nil)
	spend("codex", nil)

	history.profile = "personal"

	spend("key", new(100.0))
	spend("key", nil)

	history.profile = "work"

	check("")

	spend("key", nil)
	check("Runs today without a reported cost, not counted in max_usd_per_day: 1\n")
}

// TestRecordFails checks that a review whose costs cannot be saved does not count as free.
func TestRecordFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)

	var progress bytes.Buffer

	history := newRecorder(t.Context(), "v0", &config.Config{}, &progress)
	defer history.close()

	if err := os.RemoveAll(filepath.Join(home, "lgta", "running")); err != nil {
		t.Fatal(err)
	}

	pipeline := &review.Pipeline{Spent: history.spent}

	_, err := history.record(t.Context(), pipeline, nil, true, func() (*review.Report, error) {
		if _, err := pipeline.Spent(t.Context(), time.Now()); err == nil {
			t.Error("the review does not learn that nobody knows what was spent")
		}

		return &review.Report{}, nil
	})
	if err != nil || strings.Count(progress.String(), "Cannot save everything about this review") != 1 {
		t.Errorf("got %v and %q", err, progress.String())
	}
}

// TestWarnUncounted names Codex reviewers on an API key once.
func TestWarnUncounted(t *testing.T) {
	codex := &config.Reviewer{Name: "codex", Agent: agent.KindCodex, Auth: agent.AuthAPIKey}
	others := []*config.Reviewer{
		{Name: "plan", Agent: agent.KindCodex, Auth: agent.AuthSubscription},
		{Name: "pi", Agent: agent.KindPi, Auth: agent.AuthAPIKey},
	}

	var progress bytes.Buffer

	warnUncounted(&progress, others)

	if progress.String() != "" {
		t.Errorf("got %q", progress.String())
	}

	warnUncounted(&progress, append(others, codex, codex))

	if progress.String() != "Not counted in max_usd_per_day, because Codex reports no cost: codex\n" {
		t.Errorf("got %q", progress.String())
	}
}

// combineSaved calls combine with what the database has of the change.
func combineSaved(
	t *testing.T,
	change forge.Change,
	posted []review.PostedReview,
	loose []review.PostedFinding,
) (*shownReview, error) {
	t.Helper()

	local, err := readLocal(t.Context(), change, posted)
	if err != nil {
		t.Fatal(err)
	}

	return combine(change, local, posted, loose)
}

// TestCombine shows the last review from what this machine and the forge know: which of them is newer, which threads hold
// the findings, and what is still open from before.
func TestCombine(t *testing.T) {
	change := forge.Change{
		URL: "https://github.com/octo/app/pull/7", Title: "Add search", HeadSHA: "3333", State: forge.StateMerged,
	}
	finding := func(title string) review.Finding {
		return review.Finding{
			Finding: agent.Finding{
				File:      "a.go",
				StartLine: 3,
				EndLine:   4,
				Severity:  agent.SeverityMajor,
				Title:     title,
				Body:      "B.",
			},
			Placed:    true,
			Reviewers: []string{"claude"},
		}
	}
	report := &review.Report{
		HeadSHA:        "2222",
		ReviewURL:      change.URL + "#second",
		Covers:         review.CoversNew,
		LastReview:     &review.PastReview{HeadSHA: "1111", URL: change.URL + "#first"},
		EarlierChecked: true,
		Fixed: []review.OpenThread{
			{ID: "first", Number: 2, Title: "[MINOR] Inside first"},
			{ID: "lost", Number: 3},
		},
		Answered:  []review.OpenThread{{ID: "first-1"}},
		Reviewers: []review.ReviewerReport{{Name: "claude", Parts: 1}},
		Findings:  []review.Finding{finding("One"), finding("Two"), finding("Three")},
		Dropped:   []review.Dropped{{Finding: finding("Four"), Kind: agent.DropDisproved, Reason: "It works."}},
		Skipped:   []review.Skipped{{Name: "opus", Reason: "its plan is used up"}},
	}

	now := time.Now()
	posted := func(name string, at time.Time, open ...bool) review.PostedReview {
		thread := func(id string) forge.Thread {
			return forge.Thread{ID: id, URL: change.URL + "#" + id, Comments: []forge.Comment{
				{
					Body:      "marker\n\n**The summary**\n\n---\n\n<!-- lgta finding 3 -->\n\n**\\[MAJOR] Three**",
					CreatedAt: at,
				},
			}}
		}

		r := review.PostedReview{Marker: review.Marker{Head: "4444", Round: 2}, Thread: thread(name)}

		for i, open := range open {
			t := thread(fmt.Sprintf("%s-%d", name, i+1))
			t.File, t.Line, t.Resolved = "b.go", 9, !open
			r.Findings = append(r.Findings, review.PostedFinding{
				Number: i + 1, Severity: agent.SeverityMinor, Title: "Posted " + t.ID, Body: "P.", Thread: t,
			})
		}

		if len(open) < 3 {
			r.Findings = append(r.Findings, review.PostedFinding{
				Number:    3,
				Severity:  agent.SeverityMinor,
				Title:     "Inside " + name,
				Thread:    thread(name),
				InSummary: true,
			})
		}

		return r
	}
	first := posted("first", now.Add(-time.Hour), true, false)

	tests := map[string]struct {
		runs    bool // the review of the report, on this machine
		dryRun  bool
		overlap bool // a dry run began before the review was posted
		posted  []review.PostedReview
		loose   []review.PostedFinding
		want    []string
		without []string
	}{
		"of this machine": {
			runs: true, posted: []review.PostedReview{first, posted("second", now.Add(time.Second), false, true)},
			want: []string{
				"Add search\nhttps://github.com/octo/app/pull/7 (merged)\nReview of 2222 on ",
				": 3 major findings\nPosted: https://github.com/octo/app/pull/7#second\n" +
					"Covers only what is new since 1111: https://github.com/octo/app/pull/7#first\n" +
					"The change has a newer revision: 3333\n",
				"1. major: One\n   a.go:3-4\n   found by claude\n   resolved in the thread second-1: " + change.URL,
				"2. major: Two\n   a.go:3-4\n   found by claude\n   open in the thread second-2: " + change.URL,
				"   in the summary, without a thread: https://github.com/octo/app/pull/7#second\n",
				"Dropped by the judge:\n\n1. major: Four\n   a.go:3-4\n   found by claude\n   dropped: It works.\n",
				"Unresolved from earlier reviews:\n\n1. minor: Posted first-1\n   b.go:9\n   open in the thread first-1: " +
					change.URL + "#first-1\n   fixed or settled, according to the last review\n\n2. minor: Inside first\n" +
					"   in the summary, without a thread: " + change.URL + "#first\n\n",
				"The reviewer opus was skipped: its plan is used up\n",
				"\nPROFILE ",
				"claude    m      API key  1     2s    30         4           $0.250\n",
			},
			without: []string{"first-2", "on another machine", "Posted second"},
		},
		"of this machine, whose clock is ahead": {
			runs: true, posted: []review.PostedReview{posted("second", now.Add(-time.Minute), true, true, true)},
			want:    []string{"Review of 2222 on ", "open in the thread second-1: ", "\nPROFILE "},
			without: []string{"without a thread on the change", "Unresolved"},
		},
		"of this machine, with a dry run meanwhile": {
			runs: true, overlap: true, posted: []review.PostedReview{posted("second", now.Add(time.Second), true)},
			want: []string{
				"Review of 2222 on ",
				"open in the thread second-1: ",
				"2. major: Two\n   a.go:3-4\n   found by claude\n" +
					"   without a thread on the change\n",
				"in the summary, without a thread: ",
				"\nPROFILE ",
			},
			without: []string{"Dry run", "Unresolved"},
		},
		"without a summary": {
			runs: true, dryRun: true, loose: first.Findings,
			want:    []string{"Dry run of 2222", "Unresolved from earlier reviews:\n\n1. minor: Posted first-1"},
			without: []string{"first-2"},
		},
		"dry run after another": {
			runs:   true,
			dryRun: true,
			posted: []review.PostedReview{first},
			loose:  posted("lost", now, true).Findings,
			want: []string{
				"Dry run of 2222",
				"3. minor: Posted lost-1\n",
				"   without a thread on the change\n",
				"open in the thread first-1",
				"minor: Inside lost\n   in the summary, without a thread: https://github.com/octo/app/pull/7#lost\n" +
					"   fixed or settled, according to the last review\n",
			},
			without: []string{"on another machine"},
		},
		"of another machine": {
			posted: []review.PostedReview{first},
			want: []string{
				"Review of 4444 on ",
				": No new findings\nRound 2 of 3: https://github.com/octo/app/pull/7#first\n",
				"Reviewed on another machine",
				"\n\n   **The summary**\n\n1. minor: Posted first-1\n   b.go:9\n   open in the thread",
				"2. minor: Posted first-2\n   b.go:9\n   resolved in the thread first-2: ",
				"3. minor: Inside first\n   in the summary, without a thread: ",
			},
			without: []string{"Unresolved", "Covers", "REVIEWER"},
		},
		"another machine was later": {
			runs: true, posted: []review.PostedReview{posted("later", now.Add(time.Hour), true)},
			want:    []string{"Reviewed on another machine", "Posted later-1"},
			without: []string{"One", "REVIEWER"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir())

			history := newRecorder(t.Context(), "v0", &config.Config{Reviewers: map[string]*config.Reviewer{
				"claude": {Name: "claude", Agent: agent.KindClaude, Auth: agent.AuthAPIKey, Model: "m"},
			}}, t.Output())
			defer history.close()

			if test.runs {
				ran := *report
				if test.dryRun {
					ran.ReviewURL = ""
				}

				pipeline := &review.Pipeline{}
				_, _ = history.record(t.Context(), pipeline, &change, test.dryRun, func() (*review.Report, error) {
					pipeline.OnRun(review.Run{
						Reviewer: "claude", Role: agent.RoleReviewer, Took: 2 * time.Second,
						Usage: agent.Usage{InputTokens: 10, CacheReadTokens: 20, OutputTokens: 4, CostUSD: new(0.25)},
					})

					if test.overlap {
						meanwhile, err := history.store.Begin(t.Context(), "v0", "", &change, true)
						if err != nil {
							t.Fatal(err)
						}

						if err := meanwhile.Finish(t.Context(), store.Ending{Outcome: store.OutcomeDone}); err != nil {
							t.Fatal(err)
						}
					}

					return &ran, nil
				})
			}

			shown, err := combineSaved(t, change, test.posted, test.loose)
			if err != nil {
				t.Fatal(err)
			}

			shown.roundsAllowed = new(3)
			text := shown.format()

			for _, want := range test.want {
				if !strings.Contains(text, want) {
					t.Errorf("%q is missing in\n%s", want, text)
				}
			}

			for _, without := range test.without {
				if strings.Contains(text, without) {
					t.Errorf("%q is in\n%s", without, text)
				}
			}
		})
	}
}

// TestCombineRunning shows a review that runs: as an error while it is the first, and with the last one afterwards.
func TestCombineRunning(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	history, err := openStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = history.Close() }()

	change := forge.Change{URL: "https://github.com/octo/app/pull/7", HeadSHA: "1111", State: forge.StateOpen}

	recording, err := history.Begin(t.Context(), "v0", "", &change, false)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := combineSaved(t, change, nil, nil); err == nil ||
		!strings.Contains(err.Error(), "the first review of "+change.URL+" is not finished; it began on ") {
		t.Errorf("got %v", err)
	}

	if err := recording.Finish(t.Context(), store.Ending{Outcome: store.OutcomeFailed, Error: "no luck"}); err != nil {
		t.Fatal(err)
	}

	recording, err = history.Begin(t.Context(), "v0", "", &change, false)
	if err != nil {
		t.Fatal(err)
	}

	shown, err := combineSaved(t, change, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if text := shown.format(); !strings.Contains(text, ": failed\nAnother review has been running since ") ||
		!strings.Contains(text, "Error: no luck\n") {
		t.Errorf("got\n%s", text)
	}

	if err := recording.Discard(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// TestUsageTable prints costs on a subscription apart from those on an API key, and says from which profile each
// reviewer is.
func TestUsageTable(t *testing.T) {
	var text strings.Builder

	writeUsage(&text, []store.Usage{
		{
			Profile: "personal",
			Who: store.Who{
				Reviewer: "claude",
				Role:     agent.RoleReviewer,
				Model:    "opus",
				Auth:     agent.AuthSubscription,
			},
			Runs: 3,
			Took: 90 * time.Second,
			Usage: agent.Usage{
				InputTokens:      1,
				CacheReadTokens:  2,
				CacheWriteTokens: 3,
				OutputTokens:     4,
				CostUSD:          new(1.234),
			},
		},
		{
			Profile: "work",
			Who:     store.Who{Reviewer: "codex", Role: agent.RoleReviewer, Model: "gpt", Auth: agent.AuthAPIKey},
			Runs:    1, Unpriced: 1, Usage: agent.Usage{InputTokens: 10, OutputTokens: 1},
		},
		{
			Who:  store.Who{Reviewer: "pi", Role: agent.RoleJudge, Model: "a/b", Auth: agent.AuthAPIKey},
			Runs: 1, Took: time.Second, Usage: agent.Usage{InputTokens: 100, OutputTokens: 5, CostUSD: new(0.5)},
		},
	})

	want := `PROFILE   REVIEWER    MODEL  PAID BY       RUNS  TIME   TOKENS IN  TOKENS OUT  COST
personal  claude      opus   subscription  3     1m30s  6          4           $1.234 *
work      codex       gpt    API key       1     0s     10         1           unknown
unknown   pi (judge)  a/b    API key       1     1s     100        5           $0.500
Total                                      5     1m31s  116        10          $0.500 and $1.234 *

* Covered by the subscription. This is the API price.

Runs that reported no cost: 1
`
	if text.String() != want {
		t.Errorf("got\n%s\nwant\n%s", text.String(), want)
	}

	text.Reset()
	writeUsage(&text, []store.Usage{{
		Who:  store.Who{Reviewer: "claude", Role: agent.RoleReviewer, Model: "opus", Auth: agent.AuthSubscription},
		Runs: 1, Usage: agent.Usage{CostUSD: new(1.234)},
	}})

	if strings.Contains(text.String(), "$0.000") {
		t.Errorf("without an API key: got\n%s", text.String())
	}
}

// TestParseSince reads days and dates, and refuses what is neither or still to come.
func TestParseSince(t *testing.T) {
	now := time.Date(2026, 12, 24, 15, 4, 0, 0, time.Local)

	for text, want := range map[string]time.Time{
		"7d":         now.AddDate(0, 0, -7),
		"2026-12-01": time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local),
	} {
		if got, err := parseSince(text, now); err != nil || !got.Equal(want) {
			t.Errorf("%q: got %s, %v", text, got, err)
		}
	}

	for text, want := range map[string]string{
		"week": `must be like "7d" or "2026-12-24"`, "-7d": "must be", "2026-13-01": "must be", "": "must be",
		"2027-01-01": "in the future",
	} {
		if _, err := parseSince(text, now); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v", text, err)
		}
	}
}
