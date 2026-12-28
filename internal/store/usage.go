package store

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
)

// Who names a reviewer in the profile, in one of the roles.
type Who struct {
	Reviewer string // the name in the profile
	Role     agent.Role
	Agent    agent.Kind
	Model    string
	Auth     agent.Auth
}

// Run is one run of an agent.
type Run struct {
	Who
	Effort        string // in the profile; empty when the agent chose
	Focus         string // likewise; empty for everything
	ReportedModel string // the exact name of the model that answered; empty when the agent reported none
	Usage         agent.Usage
	Took          time.Duration
}

// AddRun saves a run of the review, which ends now.
func (r *Recording) AddRun(ctx context.Context, run Run) error {
	_, err := r.store.db.ExecContext(ctx, `
		INSERT INTO runs (review_id, role, reviewer, agent, model, auth, input_tokens, cache_read_tokens,
			cache_write_tokens, output_tokens, cost_usd, seconds, finished, effort, focus, reported_model)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.id, run.Role, run.Reviewer, run.Agent, run.Model, run.Auth, run.Usage.InputTokens, run.Usage.CacheReadTokens,
		run.Usage.CacheWriteTokens, run.Usage.OutputTokens, run.Usage.CostUSD, run.Took.Seconds(),
		time.Now().UnixMilli(), run.Effort, run.Focus, run.ReportedModel)
	if err != nil {
		return fmt.Errorf("saving what %s used: %w", run.Reviewer, err)
	}

	return nil
}

// Usage is what the runs of a reviewer used in one role.
type Usage struct {
	// Profile is the name of the profile that has the reviewer. It is empty for reviews of an lgta that did not
	// save it.
	Profile string
	Who
	Runs  int
	Usage agent.Usage // the price is that of the runs that reported one
	// Unpriced counts the runs that reported no price.
	Unpriced int
	Took     time.Duration
}

// UsageSince adds up the runs that ended at the time or later, by profile and reviewer.
func (s *Store) UsageSince(ctx context.Context, since time.Time) ([]Usage, error) {
	return s.usage(ctx, "runs.finished >= ?", since.UnixMilli())
}

// ReviewUsage adds up the runs of a review, by reviewer.
func (s *Store) ReviewUsage(ctx context.Context, reviewID int64) ([]Usage, error) {
	return s.usage(ctx, "review_id = ?", reviewID)
}

func (s *Store) usage(ctx context.Context, condition string, value int64) (usages []Usage, err error) {
	const doing = "reading the usage"

	//nolint:gosec // the conditions are constants
	rows, err := s.db.QueryContext(ctx, `
		SELECT config, reviewer, role, agent, model, auth, count(*), sum(input_tokens), sum(cache_read_tokens),
			sum(cache_write_tokens), sum(output_tokens), sum(cost_usd), count(*) - count(cost_usd), sum(seconds)
		FROM runs JOIN reviews ON reviews.id = review_id WHERE `+condition+`
		GROUP BY config, reviewer, role, agent, model, auth
		ORDER BY config = '', config, role DESC, reviewer, model, agent, auth`, value)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", doing, err)
	}

	defer func() { err = cmp.Or(err, rows.Close()) }()

	for rows.Next() {
		var (
			u       Usage
			seconds float64
		)

		if err := rows.Scan(
			&u.Profile,
			&u.Reviewer,
			&u.Role,
			&u.Agent,
			&u.Model,
			&u.Auth,
			&u.Runs,
			&u.Usage.InputTokens,
			&u.Usage.CacheReadTokens,
			&u.Usage.CacheWriteTokens,
			&u.Usage.OutputTokens,
			&u.Usage.CostUSD,
			&u.Unpriced,
			&seconds,
		); err != nil {
			return nil, fmt.Errorf("%s: %w", doing, err)
		}

		u.Took = time.Duration(seconds * float64(time.Second))
		usages = append(usages, u)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", doing, err)
	}

	return usages, nil
}
