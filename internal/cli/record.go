package cli

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync/atomic"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/coordinate"
	"github.com/Ch00k/lgta/internal/display"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/logfile"
	"github.com/Ch00k/lgta/internal/review"
	"github.com/Ch00k/lgta/internal/store"
)

// openStore opens the database in the data directory.
func openStore(ctx context.Context) (*store.Store, error) {
	dir, err := config.DataDir()
	if err != nil {
		return nil, err
	}

	return store.Open(ctx, dir)
}

// recorder keeps reviews in the store. When the store fails, a review goes on with a warning, because it costs more than
// its record is worth. Only reviewers on API keys are skipped then, see review.Pipeline.Spent.
type recorder struct {
	store     *store.Store // nil when it could not be opened
	problem   error        // why not
	version   string       // of lgta
	profile   string       // its name
	reviewers map[string]*config.Reviewer
	progress  io.Writer
	display   *display.Display // where progress is shown
	log       *logfile.Log     // or nil
}

func newRecorder(ctx context.Context, version string, cfg *config.Config, progress io.Writer) *recorder {
	r := &recorder{version: version, profile: cfg.Name, reviewers: cfg.Reviewers, progress: progress}

	r.store, r.problem = openStore(ctx)
	if r.problem != nil {
		r.warn(r.problem)
	}

	return r
}

func (r *recorder) close() {
	if r.store == nil {
		return
	}

	if err := r.store.Close(); err != nil {
		r.warn(err)
	}
}

func (r *recorder) warn(err error) {
	_, _ = fmt.Fprintln(r.progress, "Cannot save everything about this review:",
		review.Printable(err.Error()))
}

// spent returns what reviews with the same profile spent on API keys since a time. Those of an lgta that did not
// save the profile count too, because it can be the same. A run that ended before its agent reported a price is missing
// there, and the user has to know. warnUncounted names the agents that never report one.
func (r *recorder) spent(ctx context.Context, since time.Time) (float64, error) {
	if r.store == nil {
		return 0, r.problem
	}

	usages, err := r.store.UsageSince(ctx, since)
	if err != nil {
		return 0, err
	}

	usages = slices.DeleteFunc(usages, func(u store.Usage) bool { return u.Profile != "" && u.Profile != r.profile })
	unpriced := 0

	for _, u := range usages {
		if u.Auth == agent.AuthAPIKey && u.Agent.ReportsPrice() {
			unpriced += u.Unpriced
		}
	}

	if unpriced > 0 {
		_, _ = fmt.Fprintf(
			r.progress,
			"Runs today without a reported cost, not counted in max_usd_per_day: %d\n",
			unpriced,
		)
	}

	return addUsage(usages).KeysUSD, nil
}

// record runs a review with the pipeline and keeps how it went and what each agent used, also after Ctrl-C. The change is
// nil without a pull request.
func (r *recorder) record(
	ctx context.Context,
	pipeline *review.Pipeline,
	change *forge.Change,
	dryRun bool,
	run func() (*review.Report, error),
) (*review.Report, error) {
	if r.store == nil {
		pipeline.OnRun = func(review.Run) {}
		return run()
	}

	saving := context.WithoutCancel(ctx)

	recording, err := r.store.Begin(saving, r.version, r.profile, change, dryRun)
	if err != nil {
		r.warn(err)

		pipeline.OnRun = func(review.Run) {}
		// What this review spends is not saved either, so what was spent today is not known any more.
		pipeline.Spent = func(context.Context, time.Time) (float64, error) { return 0, err }

		return run()
	}

	var ran atomic.Bool

	pipeline.OnRun = func(run review.Run) {
		ran.Store(true)

		if err := recording.AddRun(saving, r.describe(run)); err != nil {
			r.warn(err)
		}
	}

	pipeline.OnSize = func(size review.Size) {
		if err := recording.SaveSize(saving, store.Size(size)); err != nil {
			r.warn(err)
		}
	}

	report, err := run()

	if isWorthKeeping(report, err, coordinate.IsAttempt(err, ran.Load())) {
		ending := describeEnding(ctx, report, err)
		if err := recording.Finish(saving, ending); err != nil {
			r.warn(err)
		}
	} else if err := recording.Discard(saving); err != nil {
		r.warn(err)
	}

	return report, err
}

// describe adds what the profile says about the reviewer of a run.
func (r *recorder) describe(run review.Run) store.Run {
	reviewer := r.reviewers[run.Reviewer]

	return store.Run{
		Who: store.Who{
			Reviewer: run.Reviewer, Role: run.Role, Agent: reviewer.Agent, Model: reviewer.Model, Auth: reviewer.Auth,
		},
		Effort: reviewer.Effort, Focus: reviewer.Focus, ReportedModel: run.Model,
		Usage: run.Usage,
		Took:  run.Took,
	}
}

// isWorthKeeping reports whether a review did anything. One that is no attempt would hide the review before it.
// Without anything to review, only a posted summary counts.
func isWorthKeeping(report *review.Report, err error, isAttempt bool) bool {
	return isAttempt || err == nil && report.ReviewURL != "" && report.HasNews()
}

func describeEnding(ctx context.Context, report *review.Report, err error) store.Ending {
	ending := store.Ending{Outcome: store.OutcomeDone}

	if err != nil {
		ending.Outcome, ending.Error = store.OutcomeFailed, err.Error()

		switch {
		case coordinate.IsInterrupted(ctx, err):
			ending.Outcome, ending.Error = store.OutcomeInterrupted, ""
		case errors.As(err, new(*agent.UnavailableError)), errors.As(err, new(*agent.PlanLimitError)):
			ending.Outcome = store.OutcomeUnavailable
		}
	}

	if report == nil {
		return ending
	}

	marker := report.Marker()
	ending.Head, ending.MergeBase, ending.Round = marker.Head, marker.Base, marker.Round
	ending.Result, ending.ReviewURL = report.Outcome(), report.ReviewURL

	// This cannot fail: a report has only texts, numbers and lists.
	ending.Report, _ = json.Marshal(report, jsontext.AllowInvalidUTF8(true))

	return ending
}
