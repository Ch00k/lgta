package coordinate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/control"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/review"
	"github.com/Ch00k/lgta/internal/store"
)

// Operation reviews changes of one account.
type Operation struct {
	Client   forge.Forge
	Token    string       // for fetching the code
	Rounds   int          // how many reviews a change can have
	DataDir  string       // has the locks that keep the processes of this machine apart
	Store    *store.Store // nil when it cannot be used; then a crashed review of this machine looks like one of another
	Progress io.Writer    // gets one line at a time; several goroutines write to it
	// SetUp returns a pipeline with the reviewers of these names, or with the default ones when there are none. For a name
	// that the profile does not have, it fails with a *config.UnknownReviewerError.
	SetUp func(ctx context.Context, reviewers []string) (*review.Pipeline, error)
	// Record calls run, which uses the pipeline, and keeps how the review went.
	Record func(
		ctx context.Context,
		pipeline *review.Pipeline,
		change *forge.Change,
		dryRun bool,
		run func() (*review.Report, error),
	) (*review.Report, error)

	// The tests shorten these.

	poll  time.Duration // between two looks at the review of another lgta
	retry time.Duration // before another attempt to claim a change
}

// Request says what is wanted of a review.
type Request struct {
	Full   bool // also what an earlier review has covered
	DryRun bool // changes nothing on the forge and counts as no round
	// Reviewers are names that count more than those in the description of the change. Without any, the description decides.
	Reviewers []string
}

// Result is how the review of a change went.
type Result struct {
	Report *review.Report // can be there together with an error, see review.Pipeline
	// Awaited says that another lgta reviewed the revision meanwhile, so the report only points to that review.
	Awaited bool
}

// StoppedElsewhereError says that the review that this one waited for has failed.
type StoppedElsewhereError struct {
	Reason string
}

func (e *StoppedElsewhereError) Error() string {
	return fmt.Sprintf(
		"another lgta was already reviewing this revision, and it failed: %s; run lgta again to "+
			"start another review",
		e.Reason,
	)
}

// TakenError says that another lgta is reviewing the change. It does not leave the package, but Record sees it.
type TakenError struct {
	by int64 // the ID of its status
}

func (*TakenError) Error() string { return "another lgta is reviewing the change" }

// Review reviews a change and posts the review. It does what the author asks for in the description and in comments, lets
// one lgta at a time work on a change, and says on the change how the review goes.
//
// A change without a round left fails with a *review.RoundsError, and one that a limit stops with a *review.LimitError,
// or with an error that wraps an *agent.PlanLimitError once agents have run. An error that wraps an
// *agent.UnavailableError is no fault of the change.
func (o *Operation) Review(ctx context.Context, change forge.Change, request Request) (Result, error) {
	login, err := o.Client.Login(ctx)
	if err != nil {
		return Result{}, err
	}

	t := &turn{Operation: o, change: change, request: request, login: login}

	if request.DryRun {
		report, err := t.review(ctx)

		return Result{Report: report}, err
	}

	begun := time.Now()

	unlock, waited, err := lock(ctx, o.DataDir, change.URL, func() {
		t.log("Another lgta on this machine is reviewing the change; waiting for it")
	})
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}

	if err != nil {
		t.log("Another lgta on this machine can review the change at the same time: %v", err)
	} else {
		defer unlock()
	}

	if waited {
		if err := t.followLocal(ctx, begun); err != nil {
			return Result{}, err
		}
	}

	for {
		report, err := t.review(ctx)
		if taken, ok := errors.AsType[*TakenError](err); ok {
			waited = true

			if err := t.awaitOther(ctx, taken.by); err != nil {
				return Result{}, err
			}

			continue
		}

		return Result{
			Report:  report,
			Awaited: waited && err == nil && report.Covers == review.CoversReviewed,
		}, err
	}
}

// turn is one call of Review.
type turn struct {
	*Operation
	change  forge.Change
	request Request
	login   string

	settings   control.Settings
	names      []string         // of the reviewers in pipeline
	pipeline   *review.Pipeline // nil until it is set up
	threads    []forge.Thread   // when the review began
	last       *review.PastReview
	asked      time.Time // when a comment asked for this review, or zero
	reported   string    // the description whose control lines were reported
	claimed    bool      // the change has a pending status of this review
	claimedAt  time.Time
	own        []int64 // the IDs of the pending statuses of this review, also when somebody else has the change by now
	leftover   int64   // the ID of the newest pending status that nobody works on any more, or 0
	before     forge.Status
	noStatuses bool // the token does not allow them
}

func (t *turn) log(format string, args ...any) { log(t.Progress, format, args...) }

// followLocal continues after another process of this machine, which began before the time or a little later, has
// reviewed the change.
func (t *turn) followLocal(ctx context.Context, begun time.Time) error {
	if err := t.refresh(ctx); err != nil || t.Store == nil {
		return err
	}

	latest, err := t.Store.LatestReview(ctx, t.change.URL)
	if err != nil {
		t.log("Cannot tell how the other review went: %v", err)
		return nil
	}

	hasFailed := latest != nil && (latest.Outcome == store.OutcomeFailed || latest.Outcome == store.OutcomeUnavailable)

	if hasFailed && !latest.DryRun &&
		latest.Head == t.change.HeadSHA && !latest.Finished.Before(begun) {
		return &StoppedElsewhereError{Reason: latest.Error}
	}

	return nil
}

// refresh reads the change again.
func (t *turn) refresh(ctx context.Context) error {
	current, err := t.Client.Change(ctx, t.change.Repo, t.change.Number)
	if err != nil {
		return err
	}

	return t.moveTo(current)
}

// moveTo goes on with the change as it is now.
func (t *turn) moveTo(current forge.Change) error {
	if current.HeadSHA != t.change.HeadSHA {
		t.log("Going on with %.8s, which was pushed meanwhile", current.HeadSHA)

		t.before, t.leftover = forge.Status{}, 0
	}

	t.change = current

	if current.State != forge.StateOpen {
		return fmt.Errorf("%s is %s now, so there is nothing to review", current.URL, current.State)
	}

	return nil
}

// awaitOther waits until the lgta that has the change has finished or stopped, or until the head moves. Its status
// has the ID.
func (t *turn) awaitOther(ctx context.Context, id int64) error {
	t.log("Another lgta is reviewing %.8s; waiting for it", t.change.HeadSHA)

	var trouble trouble

	for {
		var status forge.Status

		current, err := t.Client.Change(ctx, t.change.Repo, t.change.Number)
		if err == nil {
			status, err = t.Client.Status(ctx, current, t.change.HeadSHA)
		}

		answered := err == nil
		if err := trouble.bear(ctx, t.Progress, err); err != nil {
			return err
		}

		if answered {
			moved := current.HeadSHA != t.change.HeadSHA
			if err := t.moveTo(current); err != nil {
				return err
			}

			switch {
			// Without the status of a stopped review, an earlier failure can be the newest.
			case !moved && status.State == forge.StatusFailure && status.ID >= id:
				return &StoppedElsewhereError{Reason: status.Description}
			case moved, !isRunning(status):
				return nil
			}
		}

		if err := sleep(ctx, trouble.pause(t.pollInterval())); err != nil {
			return err
		}
	}
}

func (o *Operation) pollInterval() time.Duration {
	if o.poll != 0 {
		return o.poll
	}

	return 10 * time.Second
}

// review reviews the change at its present head, posts that and sets the commit status. It fails with a *TakenError when
// another lgta has the change.
func (t *turn) review(ctx context.Context) (*review.Report, error) {
	threads, err := t.Client.Threads(ctx, t.change)
	if err != nil {
		return nil, fmt.Errorf("reading the threads on the change: %w", err)
	}

	t.threads, t.last = threads, review.LastReview(threads)

	var since time.Time
	if t.last != nil {
		since = t.last.Seen()
	}

	asked, isAsked := control.FindRequest(threads, since)
	t.asked = asked.At

	switch {
	case isAsked && t.last != nil:
		t.log("A comment asks for a review, so the rounds start again")
	case isAsked:
		t.log("A comment asks for a review")
	}

	if err := t.setUp(ctx); err != nil {
		if unknown, ok := errors.AsType[*config.UnknownReviewerError](err); ok && !t.request.DryRun {
			t.settle(ctx, forge.Status{State: forge.StatusFailure, Description: noReview + unknown.Error()})
		}

		return nil, err
	}

	wanted := review.Request{Full: t.request.Full || asked.Full, Again: isAsked, Seen: newestComment(threads)}
	pipeline := *t.pipeline

	if !t.request.DryRun {
		wanted.MaxRounds = t.settings.Rounds(t.Rounds)

		pipeline.Prepare = func(ctx context.Context) error {
			// While Docker does not work, the change does not get a pending status again and again.
			if err := t.pipeline.Prepare(ctx); err != nil {
				return err
			}

			return t.claim(ctx)
		}
	}

	var rival *review.PastReview

	report, err := t.Record(ctx, &pipeline, &t.change, t.request.DryRun, func() (*review.Report, error) {
		report, err := pipeline.ReviewChange(ctx, t.Client, t.Token, t.change, wanted)
		if err != nil || t.request.DryRun || !report.HasNews() {
			return report, err
		}

		rival, err = t.post(ctx, &pipeline, report)

		return report, err
	})

	if t.request.DryRun {
		return report, err
	}

	// The new findings are up by now, and the last status is not: resolving the last thread can let a waiting merge go ahead.
	if err == nil && rival == nil {
		t.resolveSettled(ctx, report)
	}

	if status, ok := t.conclude(ctx, report, rival, err); ok {
		t.settle(ctx, status)
	}

	// Without a status, only a summary can tell the others that the revision needs no review.
	if err == nil && report.Covers == review.CoversNothingNew && t.noStatuses {
		_, err = t.post(ctx, &pipeline, report)
	}

	return report, t.explain(err)
}

func newestComment(threads []forge.Thread) time.Time {
	var newest time.Time

	for _, thread := range threads {
		for _, comment := range thread.Comments {
			if comment.CreatedAt.After(newest) {
				newest = comment.CreatedAt
			}
		}
	}

	return newest
}

// setUp reads the control lines of the description and gets the reviewers ready.
func (t *turn) setUp(ctx context.Context) error {
	t.settings = control.ReadDescription(t.change, t.login)

	if t.reported != t.change.Description {
		t.reported = t.change.Description

		for _, line := range t.settings.Unknown {
			t.log("The description has a line that lgta does not know: %s", line)
		}
	}

	names := t.settings.Reviewers
	if len(t.request.Reviewers) > 0 {
		names = t.request.Reviewers
	}

	if t.pipeline != nil && slices.Equal(names, t.names) {
		return nil
	}

	pipeline, err := t.SetUp(ctx, names)

	switch {
	case errors.As(err, new(*config.UnknownReviewerError)) && len(t.request.Reviewers) == 0:
		return fmt.Errorf(`the line "lgta: reviewers=" in the description: %w`, err)
	case err != nil:
		return err
	}

	t.pipeline, t.names = pipeline, names

	return nil
}

// post puts the review on the change, unless there is a rival, which it returns, see findRival. While the forge wants
// fewer requests, it waits, because the agents would have to make the review again.
func (t *turn) post(
	ctx context.Context,
	pipeline *review.Pipeline,
	report *review.Report,
) (*review.PastReview, error) {
	before, err := t.Client.Threads(ctx, t.change)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if err != nil {
		t.log("Cannot tell whether another lgta has reviewed the change meanwhile: %v", err)

		before = t.threads
	}

	rival, err := t.findRival(ctx, report, before)
	if err != nil || rival != nil {
		return rival, err
	}

	err = pipeline.Post(ctx, t.Client, t.change, report)
	refusal := err // of the last attempt that sent anything
	deadline := time.Now().Add(maxPostingWait)

	for pause := limitPause; ; pause *= 2 {
		limited, ok := errors.AsType[*forge.RateLimitError](err)
		if !ok || !time.Now().Before(deadline) || limited.RetryAt.After(deadline) {
			break
		}

		// The last attempt is at the deadline.
		next := time.Now().Add(min(pause, time.Until(deadline)))
		if limited.RetryAt.After(next) {
			next = limited.RetryAt
		}

		t.log("The review is finished, but not posted; trying again at %s: %v", next.Local().Format("15:04"), err)

		if stopped := sleep(ctx, time.Until(next)); stopped != nil {
			return nil, errors.Join(stopped, &PostingError{err})
		}

		threads, unread := t.Client.Threads(ctx, t.change)
		if unread != nil {
			// Nothing was sent, so this does not end the wait for the limit.
			err = errors.Join(unread, refusal)
			continue
		}

		rival, err = t.postAgain(ctx, pipeline, report, before, threads, refusal)
		refusal = err
	}

	if err != nil {
		return nil, &PostingError{err}
	}

	return rival, nil
}

// resolveSettled resolves the threads of the earlier findings that a posted review found fixed or settled by a reply, also
// after Ctrl-C. When that fails, the review counts nevertheless: such a thread stays open, and the next review checks it
// again.
func (t *turn) resolveSettled(ctx context.Context, report *review.Report) {
	if len(report.ToResolve(report.Threads())) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resolveTimeout)
	defer cancel()

	// Somebody can have pushed during the review, and taken a fix back or changed what a reply is about.
	current, err := t.Client.Change(ctx, t.change.Repo, t.change.Number)
	if err != nil {
		t.log("The threads of settled findings stay open, because the change cannot be read again: %v", err)
		return
	}

	if current.HeadSHA != t.change.HeadSHA {
		t.log("The threads of settled findings stay open, because %.8s was pushed meanwhile", current.HeadSHA)
		return
	}

	// Posting can have taken long, and somebody can have answered since the judge read the threads.
	threads, err := t.Client.Threads(ctx, t.change)
	if err != nil {
		t.log("The threads of settled findings stay open, because the threads cannot be read again: %v", err)
		return
	}

	for _, thread := range report.ToResolve(threads) {
		err := t.Client.Resolve(ctx, t.change, thread.ID)
		if err == nil {
			t.log("Resolved the thread of a settled finding: %s", thread.URL)
			continue
		}

		t.log("Could not resolve the thread of a settled finding, %s: %v", thread.URL, err)

		// The others would fail too.
		if errors.As(err, new(*forge.PermissionError)) || errors.As(err, new(*forge.RateLimitError)) ||
			ctx.Err() != nil {
			return
		}
	}
}

// postAgain posts the review after an attempt that failed because of a limit, unless something of it is up already. The
// threads are those before the first attempt, and those now.
func (t *turn) postAgain(
	ctx context.Context,
	pipeline *review.Pipeline,
	report *review.Report,
	before, threads []forge.Thread,
	failure error,
) (*review.PastReview, error) {
	// The limit can have come after the summary, and a review of a newer revision after that.
	for _, thread := range threads {
		if marker, ok := review.ReadMarker(thread); ok && marker.String() == report.Marker().String() {
			report.ReviewURL = thread.URL
			return nil, nil
		}
	}

	rival, err := t.findRival(ctx, report, threads)
	if err != nil || rival != nil {
		return rival, err
	}

	// GitLab can have published some comments before it wanted fewer requests.
	isNew := func(thread forge.Thread) bool {
		return review.IsFinding(thread) &&
			!slices.ContainsFunc(before, func(known forge.Thread) bool { return known.URL == thread.URL })
	}
	if slices.ContainsFunc(threads, isNew) {
		// This error does not wrap the limit, because that would be waited for again.
		return nil, fmt.Errorf("only a part of the review is up at %s: %s", t.change.URL, failure.Error())
	}

	return nil, pipeline.Post(ctx, t.Client, t.change, report)
}

// findRival returns a review that another lgta posted since the one in the report began, and that makes this one
// superfluous, or nil. That can happen without commit statuses, or when a review takes longer than a pending status
// counts. The threads are those on the change now.
func (t *turn) findRival(
	ctx context.Context,
	report *review.Report,
	threads []forge.Thread,
) (*review.PastReview, error) {
	rival := report.Rival(threads)
	if rival == nil {
		return nil, nil
	}

	if rival.HeadSHA != t.change.HeadSHA {
		current, err := t.Client.Change(ctx, t.change.Repo, t.change.Number)
		if err != nil || rival.HeadSHA != current.HeadSHA {
			return nil, ctx.Err()
		}
	}

	t.log(
		"The review is not posted, because another lgta has reviewed %.8s meanwhile: %s",
		rival.HeadSHA,
		rival.URL,
	)

	return rival, nil
}

// explain adds to an error what the user can do about it.
func (t *turn) explain(err error) error {
	if !errors.As(err, new(*review.RoundsError)) {
		return err
	}

	advice := "raise rounds under [review] in the profile"
	if t.settings.Once {
		advice = `remove "lgta: once" from the description`
	}

	return fmt.Errorf(`%w; %s, comment "lgta: review" on the change, or add --dry-run to only print a review`,
		err, advice)
}
