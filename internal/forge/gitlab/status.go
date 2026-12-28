package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/Ch00k/lgta/internal/forge"
)

// maxStatusText is how many characters GitLab accepts in the description and in the link of a commit status.
const maxStatusText = 255

// commitStatus is a commit status with what GitLab needs to change it.
type commitStatus struct {
	forge.Status
	pipeline int64
}

// SetStatus implements forge.Forge.
//
// GitLab keeps a status as a job in a pipeline: the newest one of the commit, or a new one without any CI. When GitLab
// creates a pipeline after the review started, the pending status is in an older one. The result goes to the newest,
// where the merge request shows it, and then to those where a status is still pending.
func (c *Client) SetStatus(ctx context.Context, change forge.Change, head string, status forge.Status) error {
	if status.State == forge.StatusPending {
		if _, err := c.setStatus(ctx, change, head, status, 0); err != nil && !isPendingAlready(err) {
			return c.explain(err, "setting "+statusOf(change, head))
		}

		return nil
	}

	before, err := c.statuses(ctx, change, head)
	if err != nil {
		return err
	}

	written, err := c.setStatus(ctx, change, head, status, 0)
	if err != nil {
		return c.explain(err, "setting "+statusOf(change, head))
	}

	done := map[int64]bool{written.pipeline: true}

	for _, old := range before {
		if old.State != forge.StatusPending || done[old.pipeline] {
			continue
		}

		if _, err := c.setStatus(ctx, change, head, status, old.pipeline); err != nil {
			return c.explain(err, "setting "+statusOf(change, head))
		}

		done[old.pipeline] = true
	}

	return nil
}

// states are the names that GitLab has for the states of a status when it is written.
var states = map[forge.StatusState]gitlab.BuildStateValue{
	forge.StatusPending: gitlab.Pending,
	forge.StatusSuccess: gitlab.Success,
	forge.StatusFailure: gitlab.Failed,
	withdrawn:           gitlab.Canceled,
}

// withdrawn is the state of a pending status that gave way to another. It keeps its description, which tells it from the
// status of a stopped review.
const withdrawn = forge.StatusStopped

// setStatus writes a status in a pipeline of the commit, or in the newest one for 0. When one of the same account is
// pending there, it changes that one. One of another account stays as it is, but GitLab takes it for an earlier attempt
// then, which no longer counts for the state of the pipeline. It returns the error as it is.
func (c *Client) setStatus(
	ctx context.Context,
	change forge.Change,
	head string,
	status forge.Status,
	pipeline int64,
) (commitStatus, error) {
	options := &gitlab.SetCommitStatusOptions{
		State:       states[status.State],
		Name:        new(forge.StatusName),
		Description: new(forge.ShortText(status.Description, maxStatusText)),
	}

	if status.TargetURL != "" && len(status.TargetURL) <= maxStatusText {
		options.TargetURL = new(status.TargetURL)
	}

	if pipeline != 0 {
		options.PipelineID = new(pipeline)
	}

	written, err := c.sendStatus(ctx, change.Repo, head, options)

	if errors.Is(err, gitlab.ErrNotFound) && pipeline == 0 {
		// The commit is in no branch of the project, as in a merge request from a fork.
		options.Ref = new(fmt.Sprintf("refs/merge-requests/%d/head", change.Number))
		written, err = c.sendStatus(ctx, change.Repo, head, options)
	}

	if err != nil {
		return commitStatus{}, err
	}

	return describeStatus(written), nil
}

// sendStatus sends a status, a few times when GitLab is busy with another one.
func (c *Client) sendStatus(
	ctx context.Context,
	repo, head string,
	options *gitlab.SetCommitStatusOptions,
) (*gitlab.CommitStatus, error) {
	const attempts = 3

	for attempt := 1; ; attempt++ {
		written, _, err := c.api.Commits.SetCommitStatus(repo, head, options, gitlab.WithContext(ctx))
		if !isBusy(err) || attempt == attempts {
			return written, err
		}

		time.Sleep(c.busyWait)
	}
}

// isPendingAlready reports whether GitLab refused a pending status because there is one.
func isPendingAlready(err error) bool {
	refused, ok := errors.AsType[*gitlab.ErrorResponse](err)

	return ok && refused.StatusCode == http.StatusBadRequest &&
		strings.Contains(refused.Message, "Cannot transition status")
}

// isBusy reports whether GitLab refused a status because it is writing another one for the same commit.
func isBusy(err error) bool {
	refused, ok := errors.AsType[*gitlab.ErrorResponse](err)

	return ok && refused.StatusCode == http.StatusConflict
}

// Status implements forge.Forge.
func (c *Client) Status(ctx context.Context, change forge.Change, head string) (forge.Status, error) {
	statuses, err := c.statuses(ctx, change, head)
	return forge.StatusFor(change, plain(statuses)), err
}

// statuses returns every status that lgta wrote on a commit, without withdrawn ones. That of a stopped review counts: the
// pending status of another account in front of it stays pending for good, see setStatus.
func (c *Client) statuses(ctx context.Context, change forge.Change, head string) ([]commitStatus, error) {
	found, err := all(func(page gitlab.ListOptions) ([]*gitlab.CommitStatus, *gitlab.Response, error) {
		return c.api.Commits.GetCommitStatuses(change.Repo, head, &gitlab.GetCommitStatusesOptions{
			ListOptions: page, Name: new(forge.StatusName), All: new(true),
		}, gitlab.WithContext(ctx))
	})
	if err != nil {
		return nil, c.explain(err, "getting "+statusOf(change, head))
	}

	statuses := make([]commitStatus, 0, len(found))
	for _, status := range found {
		statuses = append(statuses, describeStatus(status))
	}

	return slices.DeleteFunc(statuses, func(s commitStatus) bool {
		return s.State == withdrawn && (s.Description == forge.ClaimDescription || s.Description == "")
	}), nil
}

func statusOf(change forge.Change, head string) string {
	return fmt.Sprintf("the commit status of %s in %s", head, change.Repo)
}

func describeStatus(status *gitlab.CommitStatus) commitStatus {
	described := commitStatus{
		Status: forge.Status{
			State: forge.StatusPending, Description: status.Description, TargetURL: status.TargetURL, ID: status.ID,
		},
		pipeline: status.PipelineID,
	}

	switch status.Status {
	case "success":
		described.State = forge.StatusSuccess
	case "failed":
		described.State = forge.StatusFailure
	case "canceled", "skipped":
		described.State = withdrawn
	}

	for _, at := range []*time.Time{status.CreatedAt, status.FinishedAt} {
		if at != nil {
			described.At = *at
		}
	}

	return described
}

func plain(statuses []commitStatus) []forge.Status {
	result := make([]forge.Status, len(statuses))
	for i, status := range statuses {
		result[i] = status.Status
	}

	return result
}

// Claim implements forge.Forge. In one pipeline GitLab refuses a second pending status, so the first has the review. When
// GitLab created another pipeline meanwhile, both are there and the earliest has it.
func (c *Client) Claim(
	ctx context.Context,
	change forge.Change,
	status forge.Status,
	leftover int64,
) (forge.Status, bool, error) {
	head := change.HeadSHA

	before, err := c.statuses(ctx, change, head)
	if err != nil {
		return forge.Status{}, false, err
	}

	if leftover != 0 {
		if err := c.withdrawLeftover(ctx, change, before, leftover); err != nil {
			return forge.Status{}, false, err
		}
	}

	// GitLab can have written the status when a request is cancelled.
	ctx = context.WithoutCancel(ctx)

	status.State = forge.StatusPending

	own, refusal := c.setStatus(ctx, change, head, status, 0)
	if refusal != nil && !isPendingAlready(refusal) && !isBusy(refusal) {
		if isUnclear(refusal) {
			own.Status = c.findClaim(ctx, change, before)
		}

		return own.Status, false, c.explain(refusal, "setting "+statusOf(change, head))
	}

	if leftover != 0 {
		// Somebody else who took over at the same moment can still withdraw this status, see withdrawLeftover.
		time.Sleep(c.takeoverWait)
	}

	statuses, err := c.statuses(ctx, change, head)
	if err != nil {
		return own.Status, false, err
	}

	// Only a pending one: the withdrawal of a finished status would hit that of somebody else in the same pipeline.
	isOwn := func(s commitStatus) bool { return s.ID == own.ID && s.State == forge.StatusPending }

	holder := forge.ClaimHolder(plain(statuses), leftover)
	isNobody := holder.State == "" || slices.ContainsFunc(before, func(s commitStatus) bool {
		return s.ID == holder.ID && s.State != forge.StatusPending
	})

	switch {
	case isNobody && refusal != nil:
		// The status in the way was withdrawn just now, or GitLab is busy with somebody else's.
		return forge.Status{}, false, c.explain(refusal, "setting "+statusOf(change, head))
	case isNobody:
		return own.Status, false, fmt.Errorf("%s was withdrawn by another lgta at the same moment; try again",
			statusOf(change, head))
	case refusal == nil && holder.ID != own.ID && slices.ContainsFunc(statuses, isOwn):
		withdrawal := own.Status
		withdrawal.State = withdrawn

		if _, err := c.setStatus(ctx, change, head, withdrawal, own.pipeline); err != nil {
			return own.Status, false, c.explain(err, "withdrawing "+statusOf(change, head))
		}
	}

	// A review that was only believed to be crashed can have finished this status, see SetStatus.
	won := refusal == nil && holder.ID == own.ID && holder.State == forge.StatusPending

	return holder, won, nil
}

// findClaim looks for the status of a claim when the answer to its request was lost, until GitLab must have given up.
func (c *Client) findClaim(ctx context.Context, change forge.Change, before []commitStatus) forge.Status {
	for deadline := time.Now().Add(c.settleTime); ; time.Sleep(c.checkInterval) {
		after, err := c.statuses(ctx, change, change.HeadSHA)
		if found := forge.NewPending(plain(before), plain(after)); err == nil && found.State != "" {
			return found
		}

		if time.Now().After(deadline) {
			return forge.Status{}
		}
	}
}

// withdrawLeftover makes room for another pending status, unless somebody else already did.
//
// GitLab has no request that names the status to change, only its pipeline. So two that do this at the same moment can
// withdraw what the other has just written. Claim therefore waits before it looks who has the review.
func (c *Client) withdrawLeftover(
	ctx context.Context,
	change forge.Change,
	statuses []commitStatus,
	leftover int64,
) error {
	if forge.NewestStatus(plain(statuses)).ID != leftover {
		return nil
	}

	for _, status := range statuses {
		if status.State != forge.StatusPending {
			continue
		}

		status.State = withdrawn
		if _, err := c.setStatus(ctx, change, change.HeadSHA, status.Status, status.pipeline); err != nil {
			return c.explain(err, "withdrawing "+statusOf(change, change.HeadSHA))
		}
	}

	return nil
}
