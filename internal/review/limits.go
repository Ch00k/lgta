package review

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
)

// resetFormat is how a message says when a limit resets.
const resetFormat = "2 January at 15:04"

// LimitError says that a review cannot start, because the subscriptions it needs are used more than the profile
// allows, because the vendor rejects their logins, or because enough was spent on API keys today.
type LimitError struct {
	Missing string    // what nobody is left for
	Skipped []Skipped // who would have done it
	// ResetsAt is when the first of them can be used again, or zero when that is not known.
	ResetsAt time.Time
}

// Unwrap returns why a login is rejected, or nil when none is.
func (e *LimitError) Unwrap() error {
	for _, skipped := range e.Skipped {
		if skipped.rejected != nil {
			return skipped.rejected
		}
	}

	return nil
}

func (e *LimitError) Error() string {
	reasons := make([]string, len(e.Skipped))
	for i, skipped := range e.Skipped {
		reasons[i] = skipped.Name + ": " + skipped.Reason
	}

	advice := "renew the login"

	switch {
	case slices.ContainsFunc(e.Skipped, func(s Skipped) bool { return !s.unknown && s.rejected == nil }):
		advice = "wait for the reset, raise the limit"
	case slices.ContainsFunc(e.Skipped, func(s Skipped) bool { return s.unknown }):
		advice = "repair the database"
	}

	return fmt.Sprintf(
		"%s: %s; %s, or change the reviewers or the judge",
		e.Missing,
		strings.Join(reasons, "; "),
		advice,
	)
}

// allowance is what is used of the limits before a review.
type allowance struct {
	plans map[string][]agent.Limit // of each subscription, by its name; one that does not answer is missing
	// rejected says why the vendor rejects the login of a subscription, by its name.
	rejected map[string]error
	// noKeys says why reviewers on API keys are skipped. It is nil when they are not.
	noKeys *Skipped
}

// withinLimits asks the subscription of each reviewer and of the judge once how much of it is used, and returns the
// reviewers whose plan has enough left, or whose API key may be used today. The report gets the others. It fails with a
// *LimitError when that leaves no judge, or no reviewer who looks for everything.
func (p *Pipeline) withinLimits(ctx context.Context, report *Report, reviewers []Reviewer) ([]Reviewer, error) {
	users := append(slices.Clone(reviewers), p.Judge)
	used := p.planLimits(ctx, users)
	used.noKeys = p.overBudget(ctx, users)

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if skipped, ok := p.overLimit(p.Judge, used); ok {
		report.Skipped = append(report.Skipped, skipped)

		return nil, &LimitError{
			Missing: "there is no judge for the review", Skipped: []Skipped{skipped},
			ResetsAt: skipped.ResetsAt,
		}
	}

	var (
		left    []Reviewer
		general []Skipped // those without a focus
	)

	isGeneral := func(r Reviewer) bool { return r.Focus == "" }

	for _, reviewer := range reviewers {
		skipped, ok := p.overLimit(reviewer, used)
		if !ok {
			left = append(left, reviewer)
			continue
		}

		reviewer.tracker.end("skipped: " + skipped.Reason)
		report.Skipped = append(report.Skipped, skipped)

		if isGeneral(reviewer) {
			general = append(general, skipped)
		}
	}

	if len(general) > 0 && !slices.ContainsFunc(left, isGeneral) {
		return nil, &LimitError{
			Missing: "there is no reviewer left who looks for everything", Skipped: general,
			ResetsAt: firstReset(general),
		}
	}

	for _, skipped := range report.Skipped {
		p.logActivity("Skipping %s: %s", skipped.Name, skipped.Reason)
	}

	return left, nil
}

// firstReset returns the earliest time at which one of them can be used again, as far as that is known. A login can work
// again at any time.
func firstReset(skipped []Skipped) time.Time {
	var first time.Time

	for _, s := range skipped {
		if s.rejected != nil {
			return time.Time{}
		}

		if first.IsZero() || !s.ResetsAt.IsZero() && s.ResetsAt.Before(first) {
			first = s.ResetsAt
		}
	}

	return first
}

// overBudget returns why those of the users who are on API keys are skipped, or nil when they are not. They are also
// skipped when nobody knows what was spent, because the limit is there to prevent costs that surprise the user.
func (p *Pipeline) overBudget(ctx context.Context, users []Reviewer) *Skipped {
	if !slices.ContainsFunc(users, func(r Reviewer) bool { return r.Plan == "" }) {
		return nil
	}

	year, month, day := time.Now().Date()
	midnight := func(day int) time.Time { return time.Date(year, month, day, 0, 0, 0, 0, time.Local) }

	spent, err := p.Spent(ctx, midnight(day))

	switch {
	case err != nil:
		return &Skipped{unknown: true, Reason: fmt.Sprintf(
			"it is not known how much of review.max_usd_per_day was spent today: %v", err)}
	case spent < p.MaxUSDPerDay:
		return nil
	}

	reset := midnight(day + 1)

	return &Skipped{
		Reason: fmt.Sprintf(
			"$%.3f was spent on API keys today, and review.max_usd_per_day is %g; it resets on %s",
			spent,
			p.MaxUSDPerDay,
			reset.Format(resetFormat),
		),
		ResetsAt: reset,
	}
}

// planLimits asks each subscription that the users have for its limits.
func (p *Pipeline) planLimits(ctx context.Context, users []Reviewer) allowance {
	var (
		asking sync.WaitGroup
		mutex  sync.Mutex
		used   = allowance{plans: map[string][]agent.Limit{}, rejected: map[string]error{}}
		asked  = map[string]bool{"": true} // an API key has no plan
	)

	for _, user := range users {
		if asked[user.Plan] {
			continue
		}

		asked[user.Plan] = true

		asking.Go(func() {
			found, err := PlanLimits(ctx, user.Agent)

			mutex.Lock()
			defer mutex.Unlock()

			// During an outage the reviewers run, because the question went to another model than theirs.
			unavailable, ok := errors.AsType[*agent.UnavailableError](err)

			switch {
			case err == nil:
				used.plans[user.Plan] = found
			case ok && unavailable.Rejected:
				used.rejected[user.Plan] = unavailable
			case !errors.Is(err, context.Canceled):
				p.log("Going on without knowing how much of the plan of %s is used: %v", user.Name, err)
			}
		})
	}

	asking.Wait()

	return used
}

// PlanLimits asks the subscription of an agent how much of it is used.
func PlanLimits(ctx context.Context, user agent.Agent) ([]agent.Limit, error) {
	found, err := user.Limits(ctx)

	// A plan that is used up can refuse to answer without saying which of its limits is reached.
	var usedUp *agent.PlanLimitError
	if errors.As(err, &usedUp) {
		return []agent.Limit{{UsedPercent: 100, ResetsAt: usedUp.ResetsAt}}, nil
	}

	// The agent would advise to change the time limit of the reviewers, which does not apply here.
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("there was no answer within %s", agent.LimitsTimeout)
	}

	return found, err
}

// PlanPercent is how much of each limit of a subscription may be used.
type PlanPercent struct {
	FiveHour, Weekly float64
}

// Of returns how much of a limit may be used, and the setting that says so. The setting is empty when it is not known
// which limit it is.
func (p PlanPercent) Of(limit agent.Limit) (percent float64, setting string) {
	switch {
	case limit.Window == 0:
		return 100, ""
	case limit.Window < 24*time.Hour:
		return p.FiveHour, "review.max_5_hour_percent"
	default:
		return p.Weekly, "review.max_weekly_percent"
	}
}

// overLimit reports whether the subscription of a reviewer is used too much or its login rejected, or too much was spent
// on API keys, and why the reviewer is skipped then.
func (p *Pipeline) overLimit(reviewer Reviewer, used allowance) (Skipped, bool) {
	if reviewer.Plan == "" {
		if used.noKeys == nil {
			return Skipped{}, false
		}

		skipped := *used.noKeys
		skipped.Name = reviewer.Name

		return skipped, true
	}

	if rejected := used.rejected[reviewer.Plan]; rejected != nil {
		return Skipped{Name: reviewer.Name, Reason: rejected.Error(), rejected: rejected}, true
	}

	var reached []agent.Limit

	for _, limit := range used.plans[reviewer.Plan] {
		if percent, _ := p.MaxPlanPercent.Of(limit); limit.UsedPercent >= percent {
			reached = append(reached, limit)
		}
	}

	if len(reached) == 0 {
		return Skipped{}, false
	}

	// All of them have to reset before the plan can be used.
	last := slices.MaxFunc(reached, func(a, b agent.Limit) int { return a.ResetsAt.Compare(b.ResetsAt) })
	skipped := Skipped{Name: reviewer.Name, ResetsAt: last.ResetsAt}

	skipped.Reason = fmt.Sprintf("%.0f%% of the plan's %s is used", last.UsedPercent, last.Name())

	if percent, setting := p.MaxPlanPercent.Of(last); setting != "" {
		skipped.Reason += fmt.Sprintf(", and %s is %g", setting, percent)
	}

	if !last.ResetsAt.IsZero() {
		skipped.Reason += "; it resets on " + last.ResetsAt.Local().Format(resetFormat)
	}

	return skipped, true
}
