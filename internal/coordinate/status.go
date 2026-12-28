package coordinate

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/review"
	"github.com/Ch00k/lgta/internal/store"
)

const (
	// clockSkew is how far the clocks of this machine and the forge can be apart.
	clockSkew = time.Minute
	// claimAttempts is how often lgta tries to claim a change when the forge fails.
	claimAttempts = 3
	// settleTimeout is for writing the last status, also after Ctrl-C.
	settleTimeout = 30 * time.Second
	// resolveTimeout is for resolving the threads of all settled findings, also after Ctrl-C.
	resolveTimeout = time.Minute
)

const (
	// noReview starts the description of a status that says why there is no review.
	noReview = "No review: "
	// limitReached is what the status says when a usage limit holds the review.
	limitReached = "a usage limit is reached"
	// untilReset follows it when the reset is known.
	untilReset = " until 2 January 2006 15:04 UTC"
)

// claim writes the pending status, unless another lgta is reviewing the change: then it fails with a *TakenError.
// Without the permission for statuses, the review goes on without one.
func (t *turn) claim(ctx context.Context) error {
	for attempt := 1; ; attempt++ {
		err := t.tryClaim(ctx)

		switch {
		case errors.As(err, new(*forge.PermissionError)):
			t.goWithoutStatuses(err)
			return nil
		case err == nil, ctx.Err() != nil, errors.As(err, new(*TakenError)), attempt == claimAttempts:
			return err
		}

		pause := 5 * time.Second
		if t.retry != 0 {
			pause = t.retry
		}

		if err := sleep(ctx, pause); err != nil {
			return err
		}
	}
}

func (t *turn) tryClaim(ctx context.Context) error {
	status, err := t.Client.Status(ctx, t.change, t.change.HeadSHA)
	if err != nil {
		return err
	}

	known := int64(0) // the ID of a pending status that a crash of this review would leave

	switch {
	case status.State != forge.StatusPending:
		t.before = status
	case isRunning(status) && slices.Contains(t.own, status.ID):
		// The answer to an earlier attempt was lost. That one is no leftover, because the claims that it hides count.
		known = status.ID
	case t.isLeftover(ctx, status):
		t.leftover, known = status.ID, status.ID
	default:
		t.claimed = false
		return &TakenError{by: status.ID}
	}

	t.saveClaim(ctx, known, time.Now())

	holder, won, err := t.Client.Claim(ctx, t.change, forge.Status{Description: forge.ClaimDescription}, t.leftover)

	switch {
	// The status can be there, although the answer was lost.
	case err != nil && holder.ID != 0:
		t.hold(holder)
		t.saveClaim(ctx, holder.ID, time.Time{})

		return err
	// There is no new status of this review, so another pending one is that of another lgta.
	case err != nil && known != 0:
		t.saveClaim(ctx, known, time.Time{})
		return err
	case err != nil:
		t.endClaim(ctx)
		return err
	// The status is that of an earlier attempt. The ID of the one from this attempt is not known, so the claim stays as it is.
	case !won && holder.State == forge.StatusPending && slices.Contains(t.own, holder.ID):
		t.hold(holder)
		return ctx.Err()
	case !won:
		t.claimed = false
		t.endClaim(ctx)

		return &TakenError{by: holder.ID}
	}

	t.hold(holder)
	t.saveClaim(ctx, holder.ID, time.Time{})

	return ctx.Err()
}

// hold remembers a pending status of this review.
func (t *turn) hold(status forge.Status) {
	t.claimed, t.claimedAt, t.own = true, status.At, append(t.own, status.ID)
}

// isLeftover reports whether nobody else works on a pending status any more: it is too old, or it is from this review or
// from one of this machine that crashed, because no other review of the change runs here.
func (t *turn) isLeftover(ctx context.Context, status forge.Status) bool {
	if !isRunning(status) || slices.Contains(t.own, status.ID) {
		return true
	}

	if t.Store == nil {
		return false
	}

	claim, err := t.Store.Claim(ctx, t.change.URL)
	if err != nil {
		t.log("Cannot tell whether the review that is running is one of this machine: %v", err)
		return false
	}

	return isClaimed(claim, t.change, status)
}

// isClaimed reports whether a pending status on the head of a change is the one that a claim of this machine is for.
func isClaimed(claim store.Claim, change forge.Change, status forge.Status) bool {
	// The claim can have been saved before the forge had answered.
	return claim.Head == change.HeadSHA &&
		(claim.StatusID == status.ID || status.At.Sub(claim.Made).Abs() < clockSkew)
}

// saveClaim saves which status this review has, see store.Claim.
func (t *turn) saveClaim(ctx context.Context, status int64, made time.Time) {
	if t.Store == nil {
		return
	}

	err := t.Store.SaveClaim(context.WithoutCancel(ctx), store.Claim{
		ChangeURL: t.change.URL, Head: t.change.HeadSHA, StatusID: status, Made: made,
	})
	if err != nil {
		t.log("If this review crashes, the next one waits up to three hours for it: %v", err)
	}
}

func (t *turn) endClaim(ctx context.Context) {
	if t.Store == nil {
		return
	}

	if err := t.Store.EndClaim(context.WithoutCancel(ctx), t.change.URL); err != nil {
		t.log("The end of the review is not saved: %v", err)
	}
}

func (t *turn) goWithoutStatuses(err error) {
	if !t.noStatuses {
		t.log("Going on without a commit status, so another machine can review the change at the same time: %v", err)
	}

	t.noStatuses = true
}

// conclude returns the status with which a review ends. It reports false when there is none to write. The rival is the
// review that took the place of this one, or nil.
func (t *turn) conclude(
	ctx context.Context,
	report *review.Report,
	rival *review.PastReview,
	err error,
) (forge.Status, bool) {
	var (
		limit       *review.LimitError
		reached     *agent.PlanLimitError
		unavailable *agent.UnavailableError
	)

	switch {
	case err == nil && rival != nil:
		return resultOf(rival), true
	case err == nil && report.Covers == review.CoversReviewed:
		return resultOf(report.LastReview), true
	case err == nil && report.Covers == review.CoversNothingNew:
		return forge.Status{
			State: forge.StatusSuccess, Description: report.Outcome(), TargetURL: report.LastReview.URL,
		}, true
	case err == nil:
		return forge.Status{
			State:       forge.StatusSuccess,
			Description: report.Outcome(),
			TargetURL:   report.ReviewURL,
		}, true
	case errors.As(err, new(*TakenError)), errors.As(err, new(*review.RoundsError)):
		return forge.Status{}, false
	case IsInterrupted(ctx, err):
		return t.stopped(noReview + "it was stopped"), t.claimed
	case errors.As(err, &unavailable):
		description := noReview + "the AI model is temporarily unavailable"
		if unavailable.Rejected {
			description = noReview + "a login or an API key was rejected, or has no credit left"
		}

		return t.stopped(description), t.claimed
	case errors.As(err, &limit):
		return t.stopped(describeLimit(limit.ResetsAt)), t.claimed
	case errors.As(err, &reached):
		return t.stopped(describeLimit(reached.ResetsAt)), t.claimed
	case errors.As(err, new(*PostingError)):
		return forge.Status{State: forge.StatusFailure, Description: "The review could not be posted"}, true
	default:
		return forge.Status{State: forge.StatusFailure, Description: "The review failed"}, true
	}
}

// describeLimit returns the description of the status when a usage limit holds the review until a time, which is zero when
// nobody knows it.
func describeLimit(resetsAt time.Time) string {
	description := noReview + limitReached
	if !resetsAt.IsZero() {
		description += resetsAt.UTC().Format(untilReset)
	}

	return description
}

func resultOf(past *review.PastReview) forge.Status {
	return forge.Status{State: forge.StatusSuccess, Description: past.Marker().Outcome(), TargetURL: past.URL}
}

// stopped returns the status of a review that ended without a result. If the revision has the result of an earlier
// review, that is the one that counts again.
func (t *turn) stopped(description string) forge.Status {
	switch {
	case t.before.State == forge.StatusSuccess:
		return t.before
	case t.last != nil && t.last.HeadSHA == t.change.HeadSHA:
		return resultOf(t.last)
	default:
		return forge.Status{State: forge.StatusStopped, Description: description}
	}
}

// settle writes the last status of a review, also after Ctrl-C. It leaves the status of another review alone if this one
// never claimed the change, or was given up by the others and replaced.
func (t *turn) settle(ctx context.Context, status forge.Status) {
	if t.noStatuses {
		return
	}

	// It tells to which change the status belongs, see forge.StatusFor.
	status.TargetURL = cmp.Or(status.TargetURL, t.change.URL)

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()

	// Before they give up, the newest status can be one that gave way to this review.
	isGivenUp := t.claimed && time.Since(t.claimedAt) >= staleAfter

	if !t.claimed || isGivenUp {
		current, err := t.Client.Status(ctx, t.change, t.change.HeadSHA)
		if err != nil {
			t.reportStatus(err)
			return
		}

		isPending := current.State == forge.StatusPending

		switch {
		case isPending && !t.isLeftover(ctx, current):
			// It can be that of another change with the same head.
			return
		case isGivenUp && !isPending && current.ID > slices.Max(t.own):
			return
		// What was there before the request says nothing about it.
		case !t.claimed && current.At.After(t.asked) && isAsGood(current, status):
			// A crash, or an answer that was lost, can have left a claim of this machine that the status has settled.
			t.endClaim(ctx)
			return
		}
	}

	if err := t.Client.SetStatus(ctx, t.change, t.change.HeadSHA, status); err != nil {
		t.reportStatus(err)
		return
	}

	t.endClaim(ctx)
	t.claimed = false
}

// isAsGood reports whether a last status of the change can stay in place of another one. A result can only give way to
// that of another review.
func isAsGood(current, status forge.Status) bool {
	if current.State == forge.StatusSuccess && status.State == forge.StatusSuccess {
		return current.TargetURL == status.TargetURL
	}

	return current.State == forge.StatusSuccess || current.State == status.State
}

func (t *turn) reportStatus(err error) {
	if errors.As(err, new(*forge.PermissionError)) {
		t.goWithoutStatuses(err)
		return
	}

	t.log("The commit status does not show how the review ended: %v", err)
}
