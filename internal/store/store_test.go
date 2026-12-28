package store

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
)

// helperVariable makes the test program do something else than testing: it is what TestMain does as another process.
const helperVariable = "LGTA_TEST_HELPER"

// helperReviews is how many reviews each process of runTogether saves.
const helperReviews = 20

// TestMain lets tests start this program as another process that uses the store in the directory of its argument.
func TestMain(m *testing.M) {
	if helper := os.Getenv(helperVariable); helper != "" {
		if err := help(context.Background(), helper, os.Args[1]); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}

		return
	}

	os.Exit(m.Run())
}

func help(ctx context.Context, helper, dir string) error {
	last := steps
	if helper == "upgrade" {
		last = slices.Concat(steps, madeUpSteps)
	}

	s, err := openWith(ctx, dir, schema, last)
	if err != nil {
		return err
	}

	if helper == "hang" {
		if _, err := s.Begin(ctx, "v0", "work", new(change(1)), false); err != nil {
			return err
		}

		fmt.Println("running")
		time.Sleep(time.Minute)
	}

	for i := range helperReviews {
		r, err := s.Begin(ctx, "v0", "work", new(change(i)), false)
		if err != nil {
			return err
		}

		if err := r.AddRun(ctx, onKey(1)); err != nil {
			return err
		}

		if err := r.Finish(ctx, Ending{Outcome: OutcomeDone}); err != nil {
			return err
		}
	}

	return s.Close()
}

func startHelper(t *testing.T, helper, dir string) *exec.Cmd {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), os.Args[0], dir) //nolint:gosec // this program
	cmd.Env = append(os.Environ(), helperVariable+"="+helper)

	return cmd
}

func change(number int) forge.Change {
	return forge.Change{
		Forge:   "github",
		Repo:    "octo/app",
		Number:  number,
		URL:     fmt.Sprintf("https://github.com/octo/app/pull/%d", number),
		Title:   "Add search",
		State:   forge.StateOpen,
		HeadSHA: "1111",
	}
}

// onKey is a run on an API key with this price.
func onKey(price float64) Run {
	return Run{
		Who: Who{
			Reviewer: "flash",
			Role:     agent.RoleReviewer,
			Agent:    agent.KindPi,
			Model:    "deepseek/flash",
			Auth:     agent.AuthAPIKey,
		},
		Usage: agent.Usage{
			InputTokens:      10,
			CacheReadTokens:  20,
			CacheWriteTokens: 30,
			OutputTokens:     40,
			CostUSD:          &price,
		},
		Took: 1500 * time.Millisecond,
	}
}

func open(t *testing.T, dir string) *Store {
	t.Helper()

	s, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})

	return s
}

func begin(t *testing.T, s *Store, change *forge.Change, dryRun bool) *Recording {
	t.Helper()

	return beginWith(t, s, "work", change, dryRun)
}

func beginWith(t *testing.T, s *Store, profile string, change *forge.Change, dryRun bool) *Recording {
	t.Helper()

	r, err := s.Begin(t.Context(), "v0", profile, change, dryRun)
	if err != nil {
		t.Fatal(err)
	}

	return r
}

func finish(t *testing.T, r *Recording, ending Ending) {
	t.Helper()

	if err := r.Finish(t.Context(), ending); err != nil {
		t.Fatal(err)
	}
}

// must returns a value that the store gave without an error.
func must[T any](t *testing.T) func(value T, err error) T {
	return func(value T, err error) T {
		t.Helper()

		if err != nil {
			t.Fatal(err)
		}

		return value
	}
}

// TestOpen creates the database in a directory whose name means something in an address, and opens it again. Only the
// user can read the files.
func TestOpen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "50% of? a#b", "lgta")

	first := open(t, dir)
	finish(t, begin(t, first, new(change(1)), false), Ending{Outcome: OutcomeDone})

	second := open(t, dir)
	if known := must[[]KnownChange](t)(second.Changes(t.Context())); len(known) != 1 {
		t.Errorf("got the changes %+v", known)
	}

	files := must[[]os.DirEntry](t)(os.ReadDir(dir))
	if len(files) != 5 { // the database, its two helper files, the lock and "running"
		t.Errorf("got the files %v", files)
	}

	for _, file := range append(files, must[[]os.DirEntry](t)(os.ReadDir(filepath.Dir(dir)))...) {
		if info := must[os.FileInfo](t)(file.Info()); info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s has the permissions %s", file.Name(), info.Mode())
		}
	}
}

// TestOpenForeign refuses a file that is no database.
func TestOpenForeign(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lgta.db")

	if err := os.WriteFile(path, []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(t.Context(), dir); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("got %v", err)
	}
}

// runTogether starts several processes that use the store at the same time, calls meanwhile once, and waits for them.
func runTogether(t *testing.T, helper, dir string, processes int, meanwhile func()) {
	t.Helper()

	results := make(chan string)

	for range processes {
		cmd := startHelper(t, helper, dir)

		go func() {
			out, err := cmd.CombinedOutput()
			if err != nil {
				results <- fmt.Sprintf("%v: %s", err, out)
				return
			}

			results <- ""
		}()
	}

	meanwhile()

	for range processes {
		if problem := <-results; problem != "" {
			t.Error(problem)
		}
	}
}

// TestProcesses lets several processes create the database and write to it at the same time.
func TestProcesses(t *testing.T) {
	dir := t.TempDir()

	const processes = 4

	runTogether(t, "write", dir, processes, func() {})

	s := open(t, dir)

	if got := must[[]Usage](t)(s.UsageSince(t.Context(), time.Time{})); len(got) != 1 ||
		got[0].Runs != processes*helperReviews {
		t.Errorf("got the usage %+v", got)
	}

	if known := must[[]KnownChange](t)(s.Changes(t.Context())); len(known) != helperReviews {
		t.Errorf("got %d changes", len(known))
	}
}

// TestCrash kills another process during its review. The review counts as running until then, and as a failure
// afterwards.
func TestCrash(t *testing.T) {
	dir := t.TempDir()
	url := change(1).URL
	cmd := startHelper(t, "hang", dir)
	out := must[interface{ Read([]byte) (int, error) }](t)(cmd.StdoutPipe())

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	if line, err := bufio.NewReader(out).ReadString('\n'); line != "running\n" {
		t.Fatalf("got %q, %v", line, err)
	}

	s := open(t, dir)

	if r := must[*Review](t)(s.RunningReview(t.Context(), url)); r == nil || r.Outcome != OutcomeRunning {
		t.Errorf("before the crash: got the running review %+v", r)
	}

	if r := must[*Review](t)(s.LatestReview(t.Context(), url)); r != nil {
		t.Errorf("before the crash: got the latest review %+v", r)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	_ = cmd.Wait() // it reports the kill

	if r := must[*Review](t)(s.RunningReview(t.Context(), url)); r != nil {
		t.Errorf("after the crash: got the running review %+v", r)
	}

	if r := must[*Review](t)(s.LatestReview(t.Context(), url)); r == nil || r.Outcome != OutcomeCrashed ||
		!r.Finished.IsZero() {
		t.Errorf("after the crash: got the latest review %+v", r)
	}

	if left := must[[]os.DirEntry](t)(os.ReadDir(filepath.Join(dir, "running"))); len(left) != 0 {
		t.Errorf("lock files are left: %v", left)
	}
}

// TestReviews saves reviews of one change and reads the latest one back, with the rounds that the posted ones used.
func TestReviews(t *testing.T) {
	s := open(t, t.TempDir())
	subject := change(7)

	if r := must[*Review](t)(s.LatestReview(t.Context(), subject.URL)); r != nil {
		t.Errorf("without a review: got %+v", r)
	}

	posted := Ending{
		Outcome: OutcomeDone, Head: "1111", MergeBase: "2222", Round: 1, Result: "No findings",
		ReviewURL: subject.URL + "#1", Report: []byte(`{"findings":[]}`),
	}
	finish(t, begin(t, s, &subject, false), posted)

	got := must[*Review](t)(s.LatestReview(t.Context(), subject.URL))
	if !reflect.DeepEqual(got.Ending, posted) || got.DryRun || time.Since(got.Started) > time.Minute ||
		got.Finished.Before(got.Started) {
		t.Errorf("got %+v", got)
	}

	// Neither a dry run nor one that did not start counts as a round.
	subject.Title, subject.HeadSHA = "Add a search", "3333"
	finish(t, begin(t, s, &subject, true), Ending{Outcome: OutcomeFailed, Round: 2, Error: "no luck"})

	if err := begin(t, s, &subject, false).Discard(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Without a pull request there is nothing to list.
	finish(t, begin(t, s, nil, true), Ending{Outcome: OutcomeDone, Head: "4444"})

	if got := must[*Review](t)(s.PostedReview(t.Context(), subject.URL, posted.ReviewURL)); got == nil ||
		!reflect.DeepEqual(got.Ending, posted) {
		t.Errorf("by its address: got %+v", got)
	}

	if got := must[*Review](t)(s.PostedReview(t.Context(), subject.URL, subject.URL+"#2")); got != nil {
		t.Errorf("by another address: got %+v", got)
	}

	known := must[[]KnownChange](t)(s.Changes(t.Context()))
	if len(known) != 1 || known[0].Title != "Add a search" || known[0].State != forge.StateOpen ||
		known[0].Rounds != 1 {
		t.Fatalf("got the changes %+v", known)
	}

	if latest := known[0].Latest; latest.Outcome != OutcomeFailed || !latest.DryRun || latest.Head != "3333" ||
		latest.Error != "no luck" {
		t.Errorf("got the latest review %+v", latest)
	}

	subject.State = forge.StateMerged
	if err := s.UpdateChange(t.Context(), subject); err != nil {
		t.Fatal(err)
	}

	if err := s.UpdateChange(t.Context(), change(8)); err != nil {
		t.Fatal(err)
	}

	if known := must[[]KnownChange](t)(s.Changes(t.Context())); len(known) != 1 || known[0].State != forge.StateMerged {
		t.Errorf("after the merge: got the changes %+v", known)
	}
}

// TestUsage adds up runs of several reviews by profile, reviewer and role, and what those on API keys cost. What
// is known of no file comes last.
func TestUsage(t *testing.T) {
	s := open(t, t.TempDir())

	start := time.Now().Add(-time.Second)
	onPlan := onKey(5)
	onPlan.Reviewer, onPlan.Auth = "opus", agent.AuthSubscription
	asJudge := onPlan
	asJudge.Role = agent.RoleJudge
	unpriced := onKey(0)
	unpriced.Usage.CostUSD = nil

	first, second := begin(t, s, new(change(1)), false), begin(t, s, nil, true)
	unknown, other := beginWith(t, s, "", nil, true), beginWith(t, s, "personal", nil, true)

	for recording, runs := range map[*Recording][]Run{
		first:  {onKey(0.25), unpriced, onPlan, asJudge},
		second: {onKey(0.5)}, unknown: {onKey(1)}, other: {onKey(2)},
	} {
		for _, run := range runs {
			if err := recording.AddRun(t.Context(), run); err != nil {
				t.Fatal(err)
			}
		}

		finish(t, recording, Ending{Outcome: OutcomeInterrupted})
	}

	sum := onKey(0.75)
	want := []Usage{
		{Profile: "personal", Who: sum.Who, Runs: 1, Took: sum.Took, Usage: onKey(2).Usage},
		{Profile: "work", Who: sum.Who, Runs: 3, Unpriced: 1, Took: 4500 * time.Millisecond, Usage: agent.Usage{
			InputTokens: 30, CacheReadTokens: 60, CacheWriteTokens: 90, OutputTokens: 120, CostUSD: new(0.75),
		}},
		{Profile: "work", Who: onPlan.Who, Runs: 1, Took: onPlan.Took, Usage: onPlan.Usage},
		{Profile: "work", Who: asJudge.Who, Runs: 1, Took: asJudge.Took, Usage: asJudge.Usage},
		{Who: sum.Who, Runs: 1, Took: sum.Took, Usage: onKey(1).Usage},
	}
	if got := must[[]Usage](t)(s.UsageSince(t.Context(), start)); !reflect.DeepEqual(got, want) {
		t.Errorf("got\n%+v\nwant\n%+v", got, want)
	}

	if got := must[[]Usage](t)(s.ReviewUsage(t.Context(), second.id)); len(got) != 1 || got[0].Runs != 1 {
		t.Errorf("of one review: got %+v", got)
	}

	later := time.Now().Add(time.Second)

	if got := must[[]Usage](t)(s.UsageSince(t.Context(), later)); len(got) != 0 {
		t.Errorf("later: got %+v", got)
	}
}

// TestClaims checks that a change has only its last claim, until that ends.
func TestClaims(t *testing.T) {
	s, err := Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = s.Close() })

	first := Claim{ChangeURL: "https://example.com/1", Head: "1111", Made: time.UnixMilli(1000)}
	second := Claim{ChangeURL: first.ChangeURL, Head: "2222", StatusID: 7, Made: time.UnixMilli(2000)}

	for _, claim := range []Claim{first, second, {ChangeURL: "https://example.com/2", Head: "3333"}} {
		if err := s.SaveClaim(t.Context(), claim); err != nil {
			t.Fatal(err)
		}
	}

	if got, err := s.Claim(t.Context(), first.ChangeURL); err != nil || got != second {
		t.Errorf("got %+v, %v; want %+v", got, err, second)
	}

	if err := s.EndClaim(t.Context(), first.ChangeURL); err != nil {
		t.Fatal(err)
	}

	if got, err := s.Claim(t.Context(), first.ChangeURL); err != nil || got != (Claim{}) {
		t.Errorf("after its end: got %+v, %v", got, err)
	}
}

// TestComparisonData saves what tells the runs of a reviewer apart after its settings or its model have changed, and how
// much the reviewers got. An effort that the agent chose is empty, and a size that nobody saved is unknown.
func TestComparisonData(t *testing.T) {
	s := open(t, t.TempDir())
	recording, unsized := begin(t, s, new(change(1)), false), begin(t, s, new(change(2)), false)

	if err := recording.SaveSize(t.Context(),
		Size{Added: 10, Removed: 4, ReviewedAdded: 3, ReviewedRemoved: 0}); err != nil {
		t.Fatal(err)
	}

	set := onKey(1)
	set.Effort, set.Focus, set.ReportedModel = "high", "security", "deepseek/flash-1224"

	for _, run := range []Run{set, onKey(1)} {
		if err := recording.AddRun(t.Context(), run); err != nil {
			t.Fatal(err)
		}
	}

	finish(t, recording, Ending{Outcome: OutcomeDone})
	finish(t, unsized, Ending{Outcome: OutcomeFailed})

	for _, query := range []string{
		`SELECT count(*) FROM reviews WHERE outcome = 'done' AND lgta_version = 'v0' AND lines_added = 10
			AND lines_removed = 4 AND reviewed_lines_added = 3 AND reviewed_lines_removed = 0`,
		`SELECT count(*) FROM reviews WHERE outcome = 'failed' AND lgta_version = 'v0' AND lines_added IS NULL
			AND lines_removed IS NULL AND reviewed_lines_added IS NULL AND reviewed_lines_removed IS NULL`,
		`SELECT count(*) FROM runs WHERE model = 'deepseek/flash' AND effort = 'high' AND focus = 'security'
			AND reported_model = 'deepseek/flash-1224'`,
		"SELECT count(*) FROM runs WHERE effort = '' AND focus = '' AND reported_model = ''",
	} {
		if got := number(t, s.db, query); got != 1 {
			t.Errorf("%s: got %d", query, got)
		}
	}
}
