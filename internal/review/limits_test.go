package review

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
)

// limitedAgent finds nothing and reports the use of its plan.
type limitedAgent struct {
	agent.Agent
	limits []agent.Limit
	err    error
	asked  atomic.Int32
	ran    atomic.Bool
}

func (a *limitedAgent) Run(context.Context, agent.Task) (agent.Result, error) {
	a.ran.Store(true)

	return agent.Result{Output: []byte(`{"findings":[]}`)}, nil
}

func (a *limitedAgent) Limits(context.Context) ([]agent.Limit, error) {
	a.asked.Add(1)

	return a.limits, a.err
}

// TestLimits checks who still runs when plans are used up or too much was spent on API keys. The limits are 80% of
// the 5-hour limit, 60% of the weekly limit and 1 dollar.
func TestLimits(t *testing.T) {
	dir, _ := newRepo(t)

	soon := time.Date(2026, 12, 24, 15, 4, 0, 0, time.Local)
	later := soon.Add(24 * time.Hour)
	week := 7 * 24 * time.Hour

	year, month, day := time.Now().Date()
	midnight := time.Date(year, month, day+1, 0, 0, 0, 0, time.Local)
	noMoney := "Skipping third: $1.000 was spent on API keys today, and review.max_usd_per_day is 1; it resets on " +
		midnight.Format("2 January at 15:04") + "\n"

	low := []agent.Limit{{Window: 5 * time.Hour, UsedPercent: 79.9, ResetsAt: soon}, {Window: week, UsedPercent: 1}}
	high := []agent.Limit{
		{Window: 5 * time.Hour, UsedPercent: 90, ResetsAt: soon},
		{Window: week, UsedPercent: 60, ResetsAt: later},
	}
	short := []agent.Limit{{Window: 5 * time.Hour, UsedPercent: 100, ResetsAt: soon}}

	// Reviewers are "first" on the plan a, "second" on b and "third", with a focus, on an API key.
	tests := map[string]struct {
		a, b       []agent.Limit
		err        error  // of asking for a
		focus      string // of "second"
		judgePlan  string // b when empty
		judgeOnKey bool
		spent      float64 // of 1 dollar
		spentErr   error
		skipped    []string
		progress   string
		missing    string
		resetsAt   time.Time
	}{
		"enough left": {a: low, b: low},
		"no answer in time": {
			err:      fmt.Errorf("raise the time limit: %w", context.DeadlineExceeded),
			b:        low,
			progress: "Going on without knowing how much of the plan of first is used: there was no answer within 2m0s\n",
		},
		"one skipped": {
			a: high, b: low, skipped: []string{"first"},
			progress: "Skipping first: 60% of the plan's weekly limit is used, and review.max_weekly_percent is 60; " +
				"it resets on 25 December at 15:04\n",
		},
		"only the 5-hour limit reached": {
			a: short, b: low, skipped: []string{"first"},
			progress: "Skipping first: 100% of the plan's 5-hour limit is used, and review.max_5_hour_percent is 80; " +
				"it resets on 24 December at 15:04\n",
		},
		"unknown": {
			err: errors.New("no answer"), b: low,
			progress: "Going on without knowing how much of the plan of first is used: no answer\n",
		},
		"used up without saying more": {
			err: &agent.PlanLimitError{ResetsAt: soon}, b: low, skipped: []string{"first"},
			progress: "Skipping first: 100% of the plan's limit is used; " +
				"it resets on 24 December at 15:04\n",
		},
		"login rejected": {
			err: agent.Rejected("the login is rejected"), b: low, skipped: []string{"first"},
			progress: "Skipping first: the login is rejected\nReviewing ",
		},
		"outage": {
			err: agent.Unavailable("the vendor is down"), b: low,
			progress: "Going on without knowing how much of the plan of first is used: the vendor is down\n",
		},
		"only a rejected login left": {
			err: agent.Rejected("the login is rejected"), b: low, focus: "speed",
			missing: "for everything: first: the login is rejected; renew the login, or change the reviewers",
		},
		"a day's dollars spent": {a: low, b: low, spent: 1, skipped: []string{"third"}, progress: noMoney},
		"unknown dollars": {
			a: low, b: low, spentErr: errors.New("the disk is broken"), skipped: []string{"third"},
			progress: "Skipping third: it is not known how much of review.max_usd_per_day was spent today: " +
				"the disk is broken\n",
		},
		"no dollars for the judge": {
			a:          low,
			b:          low,
			spent:      1.5,
			judgeOnKey: true,
			missing:    "there is no judge for the review: judge: $1.500 was spent",
			resetsAt:   midnight,
		},
		"unknown dollars for the judge": {
			a: low, b: low, spentErr: errors.New("the disk is broken"), judgeOnKey: true,
			missing: "the disk is broken; repair the database, or change the reviewers or the judge",
		},
		"no judge": {a: low, b: high, missing: "there is no judge", resetsAt: later},
		"only one with a focus left": {
			a: high, b: short, judgePlan: "c", missing: "there is no reviewer left who looks for everything",
			resetsAt: soon,
		},
		"one with a focus resets first": {
			a: high, b: short, focus: "speed", judgePlan: "c", missing: "for everything: first: 60%", resetsAt: later,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			a, b := &limitedAgent{limits: test.a, err: test.err}, &limitedAgent{limits: test.b}
			key, judge := &limitedAgent{limits: high}, &limitedAgent{limits: low}

			p, progress := newPipeline(t, a, b, key)
			p.Reviewers[0].Plan = "a"
			p.Reviewers[1].Plan = "b"
			p.Reviewers[1].Focus = test.focus
			p.Reviewers[2].Focus = "secrets"
			p.Judge = Reviewer{Name: "judge", Plan: test.judgePlan, Agent: judge}

			if test.judgePlan == "" && !test.judgeOnKey {
				p.Judge.Plan = "b"
			}

			p.Spent = func(_ context.Context, since time.Time) (float64, error) {
				if !since.Equal(midnight.AddDate(0, 0, -1)) {
					t.Errorf("asked what was spent since %s", since)
				}

				return test.spent, test.spentErr
			}

			report, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main")

			if a.asked.Load() != 1 || b.asked.Load() != 1 || key.asked.Load() != 0 {
				t.Error("a plan was asked several times or not at all, or an API key was asked")
			}

			if test.missing != "" {
				var plan *LimitError
				if !errors.As(err, &plan) || !strings.Contains(err.Error(), test.missing) ||
					strings.Contains(
						err.Error(),
						"; wait for the reset, raise the limit, or ",
					) == test.resetsAt.IsZero() ||
					!plan.ResetsAt.Equal(test.resetsAt) {
					t.Errorf("got the error %v", err)
				}

				// For --json, which has the time of the reset from there.
				if !slices.ContainsFunc(report.Skipped, func(s Skipped) bool {
					return s.ResetsAt.Equal(test.resetsAt)
				}) {
					t.Errorf("got the skipped reviewers %+v", report.Skipped)
				}

				if a.ran.Load() || b.ran.Load() || key.ran.Load() {
					t.Error("a reviewer ran")
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			skipped := skippedNames(report)
			if !slices.Equal(skipped, test.skipped) || len(report.Reviewers)+len(skipped) != 3 ||
				a.ran.Load() == slices.Contains(
					skipped,
					"first",
				) || !strings.HasPrefix(progress.String(), test.progress) {
				t.Errorf("got the report %+v and the progress %q", report, progress)
			}
		})
	}
}

// TestFirstReset checks that nobody waits for the reset of a limit while a login can work again before that.
func TestFirstReset(t *testing.T) {
	soon := time.Date(2026, 12, 24, 15, 4, 0, 0, time.Local)
	limited := []Skipped{{ResetsAt: soon.Add(time.Hour)}, {}, {ResetsAt: soon}}

	if got := firstReset(limited); !got.Equal(soon) {
		t.Errorf("got %s", got)
	}

	if got := firstReset(append(limited, Skipped{rejected: agent.Rejected("wrong token")})); !got.IsZero() {
		t.Errorf("with a rejected login: got %s", got)
	}
}
