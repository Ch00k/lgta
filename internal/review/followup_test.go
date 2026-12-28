package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gittest"
)

// rememberingForge keeps the reviews that are posted and shows them as threads.
type rememberingForge struct {
	forge.Forge
	threads []forge.Thread
	markers []string
	summary string // the last one
}

func (f *rememberingForge) Threads(context.Context, forge.Change) ([]forge.Thread, error) {
	return f.threads, nil
}

func (f *rememberingForge) Referenced(context.Context, forge.Change, int) ([]forge.Reference, error) {
	return nil, nil
}

func (f *rememberingForge) Post(_ context.Context, _ forge.Change, review forge.Review) (string, error) {
	add := func(thread forge.Thread, body string) string {
		thread.ID = fmt.Sprintf("t%d", len(f.threads)+1)
		thread.URL = "https://example.com/" + thread.ID
		thread.Comments = []forge.Comment{{Own: true, Body: body}}
		f.threads = append(f.threads, thread)

		return thread.URL
	}

	summary := forge.Join(review.Marker, review.Summary)

	for _, comment := range review.Comments {
		// Like GitHub, which has no threads outside the diff.
		if comment.Place == nil {
			summary += "\n\n---\n\n" + forge.Join(comment.Marker, comment.Body)
			continue
		}

		add(
			forge.Thread{File: comment.Place.Path, Line: comment.Place.First.New},
			forge.Join(comment.Marker, comment.Body),
		)
	}

	f.markers = append(f.markers, review.Marker)
	f.summary = review.Summary

	return add(forge.Thread{}, summary), nil
}

// reviewedChange is a pull request of the branch "work" in a repository on a server. Its judge keeps every finding, and
// says that the earlier ones are fixed when fixed is set.
type reviewedChange struct {
	t        *testing.T
	dir      string
	url      string
	forge    *rememberingForge
	reviewer *scriptedAgent
	pipeline *Pipeline
	progress *lockedBuffer
	runs     int // of the reviewer
	judged   int
	fixed    bool
}

func newReviewedChange(t *testing.T) *reviewedChange {
	t.Helper()

	dir, _ := newRepo(t)
	c := &reviewedChange{
		t: t, dir: dir, url: serve(t, dir, "token"), forge: &rememberingForge{},
		reviewer: &scriptedAgent{output: output(t)},
	}
	c.reviewer.onStart = func() { c.runs++ }
	c.pipeline, c.progress = newPipeline(t, c.reviewer)
	c.pipeline.Reviewers[0].Model = "sonnet"
	c.pipeline.Judge = Reviewer{Name: "judge", Model: "opus", Agent: answeringAgent(
		func(ctx context.Context, task agent.Task, inputs map[string]string) (string, error) {
			c.judged++

			answer, err := agreeingJudge(ctx, task, inputs)
			if c.fixed {
				answer = strings.ReplaceAll(answer, `"state":"open"`, `"state":"fixed"`)
			}

			return answer, err
		},
	)}

	return c
}

func (c *reviewedChange) git(args ...string) string {
	c.t.Helper()
	return gittest.Run(c.t, c.dir, "", args...)
}

// commit changes files on the current branch.
func (c *reviewedChange) commit(files map[string]string) {
	c.t.Helper()

	for name, content := range files {
		if err := os.WriteFile(filepath.Join(c.dir, name), []byte(content), 0o600); err != nil {
			c.t.Fatal(err)
		}
	}

	c.git("add", "--all")
	c.git("commit", "--quiet", "--message", "Edit")
}

// rebase puts the branch on top of a change of the target branch.
func (c *reviewedChange) rebase(files map[string]string) {
	c.t.Helper()
	c.git("switch", "--quiet", "main")
	c.commit(files)
	c.git("switch", "--quiet", "work")
	c.git("rebase", "--quiet", "main")
}

// review reviews the change and posts the result.
func (c *reviewedChange) review(request Request) (*Report, error) {
	c.t.Helper()

	change := forge.Change{
		HeadSHA: c.git("rev-parse", "work"), BaseSHA: c.git("rev-parse", "main"), BaseBranch: "main", CloneURL: c.url,
	}

	report, err := c.pipeline.ReviewChange(c.t.Context(), c.forge, "token", change, request)
	if err != nil {
		return nil, err
	}

	if report.Covers != CoversReviewed {
		err = c.pipeline.Post(c.t.Context(), c.forge, change, report)
	}

	return report, err
}

// mustReview does what review does and checks what the review covered, the end of its marker and how many reviewers and
// judges have run so far.
func (c *reviewedChange) mustReview(request Request, covers Coverage, marker string, runs, judged int) *Report {
	c.t.Helper()

	report, err := c.review(request)
	if err != nil {
		c.t.Fatal(err)
	}

	if report.Covers != covers || !strings.HasSuffix(c.forge.markers[len(c.forge.markers)-1], marker+" -->") ||
		c.runs != runs || c.judged != judged {
		c.t.Errorf("got %q with the markers %q, %d runs of the reviewer and %d of the judge",
			report.Covers, c.forge.markers, c.runs, c.judged)
	}

	return report
}

// TestFollowUp takes a change through its life: a review, the same revision again, a push that adds a defect, a rebase,
// the end of the rounds and the ways around it.
func TestFollowUp(t *testing.T) {
	c := newReviewedChange(t)

	var size Size

	c.pipeline.OnSize = func(got Size) { size = got }

	wrong := defectAt(2, "Wrong digit")
	wrong.File = "numbers.txt"
	c.reviewer.output = output(t, wrong)

	limited := Request{MaxRounds: 2}
	c.mustReview(limited, CoversEverything, "round=1 result=done findings=1", 1, 1)

	first := c.git("rev-parse", "work")
	report := c.mustReview(limited, CoversReviewed, "round=1 result=done findings=1", 1, 1)

	if want := (PastReview{HeadSHA: first, URL: "https://example.com/t2"}); report.LastReview.HeadSHA != want.HeadSHA ||
		report.LastReview.URL != want.URL || len(report.StillOpen) != 1 {
		t.Errorf("got the report %+v", report)
	}

	// The push changes a line of a file that was reviewed and adds a file. The numbers in the whole diff are the same.
	six := defectAt(6, "Six is a digit")
	six.File = "numbers.txt"
	c.reviewer.output = output(t, six)
	c.commit(map[string]string{"numbers.txt": strings.Replace(after, "six", "6", 1), "more.txt": "more\n"})

	report = c.mustReview(limited, CoversNew, "round=2 result=done findings=1 open=1", 2, 2)
	second := c.git("rev-parse", "work")

	if !slices.Equal(report.Files, []string{"more.txt", "numbers.txt"}) || !report.Findings[0].Placed {
		t.Errorf("got the report %+v", report)
	}

	if want := fmt.Sprintf(
		"Reviewed only what is new between `%.8s` and `%.8s`, with",
		first,
		second,
	); !strings.Contains(
		c.forge.summary,
		want,
	) {
		t.Errorf("got the summary %q", c.forge.summary)
	}

	c.checkNewInputs()

	if want := (Size{Added: 9, Removed: 8, ReviewedAdded: 2, ReviewedRemoved: 1}); size != want {
		t.Errorf("got the size %+v, want %+v", size, want)
	}

	// The author moves the branch to a newer target branch.
	c.rebase(map[string]string{"other.txt": "other\n"})

	report = c.mustReview(limited, CoversNothingNew, "round=2 result=nothing_new findings=0 open=2", 2, 2)
	if len(report.StillOpen) != 2 ||
		!strings.HasPrefix(c.forge.summary, "**Nothing new to review; 2 earlier findings still open**\n\n") {
		t.Errorf("got the report %+v and the summary %q", report, c.forge.summary)
	}

	if want := (Size{Added: 9, Removed: 8}); size != want {
		t.Errorf("without news: got the size %+v, want %+v", size, want)
	}

	c.commit(map[string]string{"more.txt": "less\n"})

	var used *RoundsError
	if _, err := c.review(limited); !errors.As(err, &used) || *used != (RoundsError{Used: 2, Max: 2}) {
		t.Errorf("got %v", err)
	}

	if _, err := c.review(Request{MaxRounds: 2, Full: true}); !errors.As(err, &used) {
		t.Errorf("all of it: got %v", err)
	}

	c.reviewer.output = output(t)

	report = c.mustReview(Request{MaxRounds: 1, Again: true}, CoversNew, "round=1 result=done findings=0 open=2", 3, 3)
	if !slices.Equal(report.Files, []string{"more.txt"}) {
		t.Errorf("on request: got the files %q", report.Files)
	}

	report = c.mustReview(
		Request{MaxRounds: 1, Again: true},
		CoversEverything,
		"round=1 result=done findings=0 open=2",
		4,
		4,
	)
	if len(report.Files) != 8 {
		t.Errorf("on request without news: got the files %q", report.Files)
	}

	c.mustReview(Request{Full: true}, CoversEverything, "round=2 result=done findings=0 open=2", 5, 5)
}

// checkNewInputs checks what the reviewer got in the follow-up review of TestFollowUp.
func (c *reviewedChange) checkNewInputs() {
	c.t.Helper()

	got := c.reviewer.inputs

	want := "- more.txt (added, +1 -0): patches/005-more.txt.patch\n" +
		"- numbers.txt (modified, +1 -1): new/008-numbers.txt.patch\n"
	if got[newInput] != want {
		c.t.Errorf("got the new files\n%s", got[newInput])
	}

	if !strings.HasSuffix(got["new/008-numbers.txt.patch"], `
            5 |  five
              | -six
            6 | +6
            7 |  seven
            8 |  eight
            9 |  nine
`) {
		c.t.Errorf("got what is new\n%s", got["new/008-numbers.txt.patch"])
	}

	if !strings.Contains(got["patches/008-numbers.txt.patch"], "     2        | -two\n") ||
		strings.Count(
			got[filesInput],
			"\n",
		) != 8 || !strings.Contains(got[filesInput], "patches/008-numbers.txt.patch") {
		c.t.Errorf("got the whole change\n%s\n%s", got[filesInput], got["patches/008-numbers.txt.patch"])
	}

	if _, ok := got[threadsInput]; ok || strings.Contains(c.reviewer.task.Prompt, "Wrong digit") {
		c.t.Error("the reviewer got the earlier findings")
	}
}

// TestOnlyFixes pushes a commit that takes back the line with the finding. Only the judge has something to do then. A
// reviewer whose plan is used up does not matter, and neither does what those on API keys have spent.
func TestOnlyFixes(t *testing.T) {
	c := newReviewedChange(t)

	wrong := defectAt(1, "Not needed")
	wrong.File = "new file.txt"
	c.reviewer.output = output(t, wrong)
	c.mustReview(Request{}, CoversEverything, "round=1 result=done findings=1", 1, 1)

	c.git("rm", "--quiet", "new file.txt")
	c.commit(nil)

	c.fixed = true
	c.pipeline.Reviewers[0].Plan = "used up"
	c.reviewer.limits = []agent.Limit{{UsedPercent: 100}}
	c.pipeline.Reviewers = append(c.pipeline.Reviewers, Reviewer{Name: "second", Agent: c.reviewer})
	c.pipeline.Judge.Plan = "of the judge"
	c.pipeline.Spent = func(context.Context, time.Time) (float64, error) {
		t.Error("asked what was spent, although nobody on an API key runs")
		return 0, nil
	}

	report := c.mustReview(Request{}, CoversNew, "round=2 result=done findings=0", 1, 2)
	if len(report.StillOpen) != 0 || len(report.Fixed) != 1 || len(report.Files) != 0 ||
		!strings.HasPrefix(c.forge.summary, "**No findings**") ||
		!strings.Contains(c.forge.summary, "Earlier findings checked by judge (`opus`).") {
		t.Errorf("got the report %+v and the summary %q", report, c.forge.summary)
	}
}

// TestFullWithoutFiles reviews everything again after a push that leaves only a generated file. The judge checks the
// earlier findings, also when the summary of the review that found them is gone.
func TestFullWithoutFiles(t *testing.T) {
	for name, isGone := range map[string]bool{"after a review": false, "without its summary": true} {
		t.Run(name, func(t *testing.T) {
			c := newReviewedChange(t)

			wrong := defectAt(1, "Not needed")
			wrong.File = "new file.txt"
			c.reviewer.output = output(t, wrong)
			c.mustReview(Request{}, CoversEverything, "round=1 result=done findings=1", 1, 1)

			c.git("rm", "--quiet", "-r", ".")
			c.git("restore", "--source=main", "--staged", "--worktree", ".")
			c.commit(map[string]string{"api.gen": "3\n"})

			c.fixed = true
			marker := "round=2 result=done findings=0"

			if isGone {
				c.forge.threads = c.forge.threads[:1]
				marker = "round=1 result=done findings=0"
			}

			report := c.mustReview(Request{Full: true}, CoversEverything, marker, 1, 2)
			if len(report.Fixed) != 1 || len(report.Files) != 0 || len(report.LeftOut) != 1 ||
				!strings.Contains(c.forge.summary, "Nothing to review at") {
				t.Errorf("got the report %+v and the summary %q", report, c.forge.summary)
			}
		})
	}
}

// TestNothingBeforeCode checks that a review of a change with only a generated file leaves the only round for the code that
// is pushed later.
func TestNothingBeforeCode(t *testing.T) {
	c := newReviewedChange(t)
	c.git("switch", "--quiet", "--force-create", "work", "main")
	c.commit(map[string]string{"api.gen": "3\n"})

	once := Request{MaxRounds: 1}
	c.mustReview(once, CoversEverything, "round=0 result=nothing findings=0", 0, 0)

	if strings.Contains(c.forge.summary, "only review") {
		t.Errorf("got the summary %q", c.forge.summary)
	}

	c.commit(map[string]string{"numbers.txt": after})
	c.mustReview(once, CoversNew, "round=1 result=done findings=0", 1, 0)

	if !strings.Contains(c.forge.summary, "This was the only review.") {
		t.Errorf("got the summary %q", c.forge.summary)
	}

	c.commit(map[string]string{"numbers.txt": before + "more\n"})

	if _, err := c.review(once); !errors.As(err, new(*RoundsError)) {
		t.Errorf("got %v", err)
	}

	// Nothing is left to review, so no round is needed either.
	c.git("switch", "--quiet", "--force-create", "work", "main")
	c.commit(map[string]string{"api.gen": "4\n"})
	c.mustReview(Request{MaxRounds: 1, Full: true}, CoversEverything, "round=1 result=nothing findings=0", 1, 0)

	// A comment that asks for a review starts the rounds again, although this one is not needed.
	c.mustReview(Request{MaxRounds: 1, Again: true}, CoversEverything, "round=0 result=nothing findings=0", 1, 0)
}

// TestOpenAfterRebase counts what is open when nothing is new: not a finding that was fixed, whose thread nobody has
// resolved, and not one that somebody has resolved since.
func TestOpenAfterRebase(t *testing.T) {
	c := newReviewedChange(t)

	first := defectAt(2, "First")
	first.File = "numbers.txt"
	c.reviewer.output = output(t, first)
	c.mustReview(Request{}, CoversEverything, "round=1 result=done findings=1", 1, 1)

	second := defectAt(1, "Second")
	second.File = "new file.txt"
	c.reviewer.output, c.fixed = output(t, second), true
	c.commit(map[string]string{"new file.txt": "newer\n"})
	c.mustReview(Request{}, CoversNew, "round=2 result=done findings=1", 2, 2)

	c.rebase(map[string]string{"other.txt": "other\n"})
	c.mustReview(Request{}, CoversNothingNew, "round=2 result=nothing_new findings=0 open=1", 2, 2)

	for i, thread := range c.forge.threads {
		c.forge.threads[i].Resolved = thread.File == second.File
	}

	c.rebase(map[string]string{"other.txt": "another\n"})
	c.mustReview(Request{}, CoversNothingNew, "round=2 result=nothing_new findings=0", 2, 2)
}

// TestManyFixedAfterRebase checks that the findings that the list of fixed ones has no room for do not count as open.
func TestManyFixedAfterRebase(t *testing.T) {
	c := newReviewedChange(t)

	many := slices.Repeat([]agent.Finding{defectAt(1, "Wrong")}, maxListed+2)
	for i := range many {
		many[i].File = "new file.txt"
	}

	c.reviewer.output = output(t, many...)
	c.mustReview(Request{}, CoversEverything, "round=1 result=done findings=12", 1, 1)

	c.reviewer.output, c.fixed = output(t), true
	c.commit(map[string]string{"new file.txt": "newer\n"})
	c.mustReview(Request{}, CoversNew, "round=2 result=done findings=0", 2, 2)

	c.rebase(map[string]string{"other.txt": "other\n"})
	c.mustReview(Request{}, CoversNothingNew, "round=2 result=nothing_new findings=0", 2, 2)
}

// TestFindingInSummary checks that a finding outside the diff stays open after a push that has nothing to do with it.
func TestFindingInSummary(t *testing.T) {
	c := newReviewedChange(t)

	elsewhere := defectAt(6, "Six is gone")
	elsewhere.File = "missing.txt"
	c.reviewer.output = output(t, elsewhere)
	c.mustReview(Request{}, CoversEverything, "round=1 result=done findings=1", 1, 1)

	c.reviewer.output = output(t)
	c.commit(map[string]string{"new file.txt": "newer\n"})

	report := c.mustReview(Request{}, CoversNew, "round=2 result=done findings=0 open=1", 2, 2)
	if len(report.StillOpen) != 1 || report.StillOpen[0].Title != "[MINOR] Six is gone" || !report.EarlierChecked {
		t.Errorf("got the open findings %+v", report.StillOpen)
	}
}

// TestLastReviewGone reviews everything after a force push when the server has cleaned up the revision that was reviewed.
func TestLastReviewGone(t *testing.T) {
	c := newReviewedChange(t)
	c.mustReview(Request{}, CoversEverything, "round=1 result=done findings=0", 1, 0)

	reviewed := c.git("rev-parse", "work")
	c.git("commit", "--quiet", "--amend", "--message", "Better words")
	c.commit(map[string]string{"new file.txt": "newer\n"})
	c.git("reflog", "expire", "--expire=now", "--all")
	c.git("gc", "--quiet", "--prune=now")

	// A machine that has the commit from its last review does not need the server.
	report := c.mustReview(Request{}, CoversNew, "round=2 result=done findings=0", 2, 0)
	if len(report.Files) != 1 {
		t.Errorf("got the files %q", report.Files)
	}

	c.forge.threads = c.forge.threads[:1]
	c.pipeline.CacheDir = t.TempDir()

	report = c.mustReview(Request{}, CoversEverything, "round=2 result=done findings=0", 3, 0)
	if len(report.Files) != 7 {
		t.Errorf("got the files %q", report.Files)
	}

	if want := "because the server does not have " + reviewed[:8]; !strings.Contains(c.progress.String(), want) {
		t.Errorf("got the progress %q", c.progress)
	}
}

// TestFollowUpParts reviews a push that is large enough for several parts, each with the patches of what is new in it.
func TestFollowUpParts(t *testing.T) {
	c := newReviewedChange(t)
	c.mustReview(Request{}, CoversEverything, "round=1 result=done findings=0", 1, 0)

	large := strings.Repeat("line\n", partSize*3/4/len("+line\n"))
	c.commit(map[string]string{"numbers.txt": after + large, "large.txt": large})

	lists := make(chan string, 2)
	c.pipeline.Reviewers[0].Agent = answeringAgent(
		func(_ context.Context, task agent.Task, inputs map[string]string) (string, error) {
			lists <- partOf(task, inputs)
			return output(t), nil
		},
	)

	c.mustReview(Request{}, CoversNew, "round=2 result=done findings=0", 1, 0)
	close(lists)

	got := slices.Sorted(func(yield func(string) bool) {
		for list := range lists {
			if _, patch, _ := strings.Cut(list, "): "); !yield(patch) {
				return
			}
		}
	})
	if !slices.Equal(got, []string{"new/008-numbers.txt.patch\n", "patches/005-large.txt.patch\n"}) {
		t.Errorf("got the parts %q", got)
	}
}

// TestConflictReviewedWhole checks that a file whose conflict was resolved in a rebase is reviewed like in a first
// review, and that the progress says why.
func TestConflictReviewedWhole(t *testing.T) {
	c := newReviewedChange(t)
	c.mustReview(Request{}, CoversEverything, "round=1 result=done findings=0", 1, 0)

	// The branch starts again from the new target branch, with the resolution.
	c.git("switch", "--quiet", "main")
	c.commit(map[string]string{"numbers.txt": strings.Replace(before, "two", "zwei", 1)})
	c.git("switch", "--quiet", "work")
	c.git("rebase", "--quiet", "--strategy-option=theirs", "main")

	c.mustReview(Request{}, CoversNew, "round=2 result=done findings=0", 2, 0)

	if got := c.reviewer.inputs[newInput]; got != "- numbers.txt (modified, +2 -2): patches/007-numbers.txt.patch\n" {
		t.Errorf("got the new files %q", got)
	}

	if want := "Reviewing 1 file as a whole, because the last review does not fit"; !strings.Contains(
		c.progress.String(), want) {
		t.Errorf("got the progress %q", c.progress)
	}
}

// TestLastNote reads in the summaries which review was the last, also after a request that starts the rounds again.
func TestLastNote(t *testing.T) {
	c := newReviewedChange(t)

	wrong := defectAt(6, "Not in the diff")
	wrong.File = "missing.txt"
	c.reviewer.output = output(t, wrong)

	for i, step := range []struct {
		request Request
		want    string
	}{
		{Request{MaxRounds: 2}, ""},
		{Request{MaxRounds: 2}, "This was the last of 2 reviews."},
		{Request{MaxRounds: 2, Again: true}, ""},
		{Request{MaxRounds: 2}, "This was the last of 4 reviews."},
		{Request{MaxRounds: 1, Again: true}, "This was the last of 5 reviews."},
		{Request{}, ""},
	} {
		c.commit(map[string]string{"more.txt": fmt.Sprintf("%d\n", i)})

		if _, err := c.review(step.request); err != nil {
			t.Fatal(err)
		}

		// The finding is in the summary too, which has to be read back without the note in it.
		reviews, _ := PostedReviews(c.forge.threads)
		last := reviews[len(reviews)-1]

		if got := last.Summary(); strings.Contains(got, "This was the ") != (step.want != "") ||
			!strings.Contains(got, step.want) {
			t.Errorf("review %d: got the summary %q", i+1, got)
		}

		if len(last.Findings) != 1 || strings.Contains(last.Findings[0].Body, "This was") {
			t.Errorf("review %d: got the findings %+v", i+1, last.Findings)
		}
	}
}
