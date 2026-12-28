package review

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/gittest"
)

// newLargeRepo creates a repository whose branch "work" adds a file to each of three directories, each large enough for
// a part of its own.
func newLargeRepo(t *testing.T) string {
	t.Helper()

	dir := gittest.New(t)
	gittest.Commit(t, dir, "Start", map[string]string{"README": "x\n"})
	gittest.Run(t, dir, "", "switch", "--quiet", "--create", "work")

	large := strings.Repeat("line\n", partSize*3/4/len("+line\n"))
	gittest.Commit(t, dir, "Add", map[string]string{"README": "x\n", "a/a": large, "b/b": large, "c/c": large})

	return dir
}

// partOf returns the list of files that the prompt gives to a reviewer.
func partOf(task agent.Task, inputs map[string]string) string {
	for i := range 9 {
		if strings.Contains(task.Prompt, "`/inputs/"+partInput(i)+"`") {
			return inputs[partInput(i)]
		}
	}

	return ""
}

// TestParts reviews a change of three parts with two reviewers, of which the second fails on one part. Every reviewer
// gets every part, and its usage adds up.
func TestParts(t *testing.T) {
	dir := newLargeRepo(t)

	find := func(_ context.Context, task agent.Task, inputs map[string]string) (string, error) {
		list := partOf(task, inputs)
		if strings.Count(list, "\n") != 1 || strings.Count(inputs[filesInput], "\n") != 3 ||
			!strings.Contains(inputs[filesInput], list) {
			t.Errorf("got the part %q of %q", list, inputs[filesInput])
		}

		path, _, _ := strings.Cut(strings.TrimPrefix(list, "- "), " ")
		finding := defectAt(5, "In "+path)
		finding.File = path

		return output(t, finding), nil
	}
	failOnB := func(ctx context.Context, task agent.Task, inputs map[string]string) (string, error) {
		if strings.Contains(partOf(task, inputs), "b/b") {
			return "", errors.New("overloaded")
		}

		return find(ctx, task, inputs)
	}

	p, progress := newPipeline(t, answeringAgent(find), answeringAgent(failOnB))

	report, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main")
	if err != nil {
		t.Fatal(err)
	}

	var places []string
	for _, finding := range report.Findings {
		places = append(places, finding.File+" "+finding.Reviewers[0])
	}

	if !slices.Equal(places, []string{"a/a first", "a/a second", "b/b first", "c/c first", "c/c second"}) {
		t.Errorf("got the findings %q", places)
	}

	first, second := report.Reviewers[0], report.Reviewers[1]
	if first.Parts != 3 || first.FailedParts != 0 || second.FailedParts != 1 || second.Error != "overloaded" ||
		first.Usage.InputTokens != 300 || *first.Usage.CostUSD != 1.5 {
		t.Errorf("got the reviewers %+v", report.Reviewers)
	}

	for _, line := range []string{
		"Reviewing 3 files in 3 parts with first, second\n", "first, part 2 of 3: 1 finding; ",
		"second, part 2 of 3: failed; ",
	} {
		if !strings.Contains(progress.String(), line) {
			t.Errorf("%q is missing in\n%s", line, progress)
		}
	}

	// With nobody else for the part, the review fails. What was found in the others is still there.
	p.Reviewers = p.Reviewers[1:]
	p.Judge.Agent = &scriptedAgent{onStart: func() { t.Error("the judge ran") }}

	report, err = p.ReviewBranch(t.Context(), openLocal(t, dir), "main")
	if err == nil || !strings.Contains(err.Error(), "no reviewer finished 1 of the 3 parts: second: overloaded") {
		t.Fatalf("got %v, %v", report, err)
	}

	if len(report.Findings) != 2 || slices.ContainsFunc(report.Findings, isChecked) ||
		report.Reviewers[0].FailedParts != 1 {
		t.Errorf("got the report %+v", report)
	}
}

// TestSlots checks that no more agents run at once than there are slots, and that waiting for one does not use up the
// time of a run.
func TestSlots(t *testing.T) {
	dir := newLargeRepo(t)

	var running, most atomic.Int32

	var mutex sync.Mutex

	slow := func(ctx context.Context, _ agent.Task, _ map[string]string) (string, error) {
		mutex.Lock()
		most.Store(max(most.Load(), running.Add(1)))
		mutex.Unlock()

		defer running.Add(-1)

		select {
		case <-time.After(300 * time.Millisecond):
			return `{"findings":[]}`, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	p, _ := newPipeline(t, answeringAgent(slow), answeringAgent(slow))
	p.Slots = newSlots(2)
	p.Timeout = 700 * time.Millisecond // of the 900 that all runs take together

	report, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main")
	if err != nil || report.Reviewers[0].FailedParts+report.Reviewers[1].FailedParts > 0 || most.Load() != 2 {
		t.Errorf("got %+v, %v with %d at once", report, err, most.Load())
	}
}

// TestSharedLogin runs a reviewer whose parts wait for one login next to one without such a login. All parts of the
// second have to end while the first part of the other one still runs.
func TestSharedLogin(t *testing.T) {
	var running, done atomic.Int32

	isDone := make(chan struct{})

	sharing := func(ctx context.Context, _ agent.Task, _ map[string]string) (string, error) {
		if running.Add(1) > 1 {
			t.Error("two runs have the login")
		}
		defer running.Add(-1)

		select {
		case <-isDone:
			return `{"findings":[]}`, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	other := func(context.Context, agent.Task, map[string]string) (string, error) {
		if done.Add(1) == 3 {
			close(isDone)
		}

		return `{"findings":[]}`, nil
	}

	p, _ := newPipeline(t, answeringAgent(sharing), answeringAgent(other))
	p.Reviewers[0].SharesLogin = true
	p.Slots = newSlots(2)
	p.Timeout = 10 * time.Second

	report, err := p.ReviewBranch(t.Context(), openLocal(t, newLargeRepo(t)), "main")
	if err != nil {
		t.Fatal(err)
	}

	if report.Reviewers[0].FailedParts > 0 {
		t.Errorf("got %+v", report.Reviewers)
	}
}

// TestBlame checks that the error of a review tells of an outage or of a limit only when the review can succeed after it.
func TestBlame(t *testing.T) {
	down, tooLarge := runResult{err: agent.Unavailable("down")}, runResult{err: errors.New("too large")}
	soon := time.Date(2026, 12, 24, 15, 4, 0, 0, time.UTC)
	limited, longer := runResult{err: &agent.PlanLimitError{ResetsAt: soon}},
		runResult{err: &agent.PlanLimitError{ResetsAt: soon.Add(time.Hour)}}

	for name, test := range map[string]struct {
		first, second []runResult // of each reviewer, by part
		focus         string      // of the second one
		want          bool
		limited       []time.Time // when the reviewers at a limit can run again, if one stopped the review
	}{
		"another run of each part can work": {
			first: []runResult{down, tooLarge}, second: []runResult{tooLarge, down}, want: true,
		},
		"one part fails in any case":     {first: []runResult{down, tooLarge}, second: []runResult{down, tooLarge}},
		"the outage hit a finished part": {first: []runResult{down, tooLarge}, second: []runResult{{}, tooLarge}},
		"only that part is missing": {
			first: []runResult{{}, down}, second: []runResult{tooLarge, tooLarge}, want: true,
		},
		"the outage hit one with a focus": {
			first: []runResult{{}, tooLarge}, second: []runResult{{}, down}, focus: "speed",
		},
		"both at a limit": {
			first: []runResult{limited, longer}, second: []runResult{limited, limited},
			limited: []time.Time{soon.Add(time.Hour), soon},
		},
		"an outage and a limit": {
			first: []runResult{down, tooLarge}, second: []runResult{tooLarge, limited}, limited: []time.Time{soon},
		},
		"an outage or a limit":          {first: []runResult{down, down}, second: []runResult{limited, limited}, want: true},
		"the limit hit a finished part": {first: []runResult{limited, tooLarge}, second: []runResult{{}, tooLarge}},
		"the limit hit one with a focus": {
			first: []runResult{tooLarge, tooLarge}, second: []runResult{limited, limited}, focus: "speed",
		},
	} {
		report := &Report{}

		_, err := collect(report, []Reviewer{{Name: "a"}, {Name: "b", Focus: test.focus}},
			[][]runResult{test.first, test.second})
		if err == nil || errors.As(err, new(*agent.UnavailableError)) != test.want ||
			!strings.HasPrefix(err.Error(), "the review failed, because ") {
			t.Errorf("%s: got %#v", name, err)
		}

		var resets []time.Time
		for _, skipped := range report.Skipped {
			resets = append(resets, skipped.ResetsAt)
		}

		limit, isLimited := errors.AsType[*agent.PlanLimitError](err)
		if isLimited != (test.limited != nil) || !slices.EqualFunc(resets, test.limited, time.Time.Equal) ||
			isLimited && !limit.ResetsAt.Equal(soon) {
			t.Errorf("%s: got %#v and the skipped reviewers %+v", name, err, report.Skipped)
		}
	}
}
