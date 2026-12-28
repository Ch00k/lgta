package review

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/gittest"
)

// observer keeps what a pipeline tells about its agents, by label and without repetitions of the state.
type observer struct {
	mutex  sync.Mutex
	states map[string][]string
	last   map[string]Activity
}

func observe(p *Pipeline) *observer {
	o := &observer{states: map[string][]string{}, last: map[string]Activity{}}

	p.OnActivity = func(activity Activity) {
		o.mutex.Lock()
		defer o.mutex.Unlock()

		label, state := activity.Label(), activity.State()
		o.last[label] = activity

		if known := o.states[label]; len(known) == 0 || known[len(known)-1] != state {
			o.states[label] = append(known, state)
		}
	}

	return o
}

func (o *observer) check(t *testing.T, want map[string]string) {
	t.Helper()

	for label, states := range want {
		if got := strings.Join(o.states[label], " > "); got != states {
			t.Errorf("%s: got %s, want %s", label, got, states)
		}
	}

	if len(o.states) != len(want) {
		t.Errorf("got %d agents, want %d", len(o.states), len(want))
	}
}

// askingAgent has to be asked again, and reports its usage as it goes.
type askingAgent struct{ answer string }

func (a askingAgent) Run(_ context.Context, task agent.Task) (agent.Result, error) {
	task.Report(agent.Progress{Usage: agent.Usage{InputTokens: 10}})
	task.Report(agent.Progress{Usage: agent.Usage{InputTokens: 10}, AskedAgain: true})

	return agent.Result{Output: []byte(a.answer), Usage: agent.Usage{InputTokens: 20, OutputTokens: 5}}, nil
}

func (askingAgent) Limits(context.Context) ([]agent.Limit, error) { return nil, nil }

// TestActivity follows the agents of a review in two parts: one that finds something in each, one that fails, one that is
// skipped, and the judge. When the user sees that, the log has no lines about it.
func TestActivity(t *testing.T) {
	dir := gittest.New(t)
	gittest.Commit(t, dir, "Start", map[string]string{"README": "\n"})
	gittest.Run(t, dir, "", "switch", "--quiet", "--create", "work")
	gittest.Commit(t, dir, "Add", map[string]string{
		"README": "\n", "a/a.txt": strings.Repeat("some text\n", 4000), "b/b.txt": strings.Repeat("some text\n", 4000),
	})

	answer := output(t, agent.Finding{
		File:      "a/a.txt",
		StartLine: 1,
		EndLine:   1,
		Side:      agent.SideNew,
		Severity:  agent.SeverityMajor,
		Title:     "T",
		Body:      "B",
	})

	for _, isShown := range []bool{true, false} {
		used := &limitedAgent{limits: []agent.Limit{{Window: 5 * time.Hour, UsedPercent: 90}}}
		p, progress := newPipeline(t, askingAgent{answer}, &scriptedAgent{err: errors.New("no")}, used)
		p.Slots = newSlots(1)
		p.Reviewers[2].Plan = "used"
		p.ShowsActivity = isShown
		o := observe(p)

		if _, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main"); err != nil {
			t.Fatal(err)
		}

		o.check(t, map[string]string{
			"first": "waiting > running, 0 of 2 parts done > running, 0 of 2 parts done, asked again > " +
				"running, 1 of 2 parts done > running, 1 of 2 parts done, asked again > " +
				"running, 2 of 2 parts done > 2 findings",
			"second": "waiting > running, 0 of 2 parts done > running, 1 of 2 parts done > " +
				"running, 2 of 2 parts done > failed",
			"third": "waiting > skipped: 90% of the plan's 5-hour limit is used, and review.max_5_hour_percent is 80",
			"judge": "waiting > running > 2 kept, 0 dropped",
		})

		if got := o.last["first"].Usage; got != (agent.Usage{InputTokens: 40, OutputTokens: 10}) {
			t.Errorf("got the usage %+v", got)
		}

		if got := o.last["first"].Spent(); got != "0s, 40 tokens in, 10 out" {
			t.Errorf("got %q", got)
		}

		log := strings.Split(strings.TrimSpace(progress.String()), "\n")
		if isShown && !slices.Equal(log, []string{"Reviewing 2 files in 2 parts with first, second"}) {
			t.Errorf("got the log %q", log)
		}

		if !isShown &&
			(len(log) != 10 || !strings.Contains(progress.String(), "first, part 1 of 2 is asked again, because")) {
			t.Errorf("got the log %q", log)
		}
	}
}

// TestActivityWithoutFindings checks that the judge is not left waiting when there is nothing to check.
func TestActivityWithoutFindings(t *testing.T) {
	dir, _ := newRepo(t)
	p, _ := newPipeline(t, &scriptedAgent{output: output(t)})
	o := observe(p)

	if _, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main"); err != nil {
		t.Fatal(err)
	}

	o.check(t, map[string]string{
		"first": "waiting > running > 0 findings", "judge": "waiting > nothing to check",
	})
}

// TestDescribeRuns checks how a reviewer ended whose runs did not all go well.
func TestDescribeRuns(t *testing.T) {
	good := runResult{findings: make([]Finding, 2)}
	failed := runResult{err: errors.New("no")}
	partial := runResult{findings: make([]Finding, 1), unusable: errors.New("one is damaged")}

	for want, runs := range map[string][]runResult{
		"4 findings":                      {good, good},
		"2 findings, 1 of 2 parts failed": {good, failed},
		"1 finding, some may be missing":  {partial},
		"failed":                          {failed, failed},
		"3 findings, 1 of 3 parts failed": {good, failed, partial},
	} {
		if got := describeRuns(runs); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
