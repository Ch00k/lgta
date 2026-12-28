package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/google/go-github/v94/github"

	"github.com/Ch00k/lgta/internal/forge"
)

// maxStatusDescription is how many characters GitHub accepts in the description of a commit status.
const maxStatusDescription = 140

// SetStatus implements forge.Forge.
func (c *Client) SetStatus(ctx context.Context, change forge.Change, head string, status forge.Status) error {
	if _, err := c.setStatus(ctx, change, head, status); err != nil {
		return c.explainWrite(err, statusOf(change, head))
	}

	return nil
}

// setStatus returns the error as it is.
func (c *Client) setStatus(
	ctx context.Context,
	change forge.Change,
	head string,
	status forge.Status,
) (forge.Status, error) {
	owner, name, err := splitRepo(change.Repo)
	if err != nil {
		return forge.Status{}, err
	}

	sent := github.RepoStatus{
		State:       new(stateName(status.State)),
		Context:     new(forge.StatusName),
		Description: new(forge.ShortText(status.Description, maxStatusDescription)),
	}
	if status.TargetURL != "" {
		sent.TargetURL = new(status.TargetURL)
	}

	written, _, err := c.api.Repositories.CreateStatus(ctx, owner, name, head, sent)
	if err != nil {
		return forge.Status{}, err
	}

	return describeStatus(written), nil
}

// errorState is what GitHub calls the state of a stopped review.
const errorState = "error"

// stateName returns what GitHub calls a state.
func stateName(state forge.StatusState) string {
	if state == forge.StatusStopped {
		return errorState
	}

	return string(state)
}

// explainWrite says what to do about a commit status that GitHub refused. GitHub hides from some tokens that there is
// something to write to.
func (c *Client) explainWrite(err error, what string) error {
	var refused *github.ErrorResponse
	if errors.As(err, &refused) && refused.Response.StatusCode == http.StatusNotFound {
		return &forge.PermissionError{Message: fmt.Sprintf(
			"writing %s: the token of the forge %s is not allowed to do this; give a fine-grained token the permission "+
				"statuses=write, or a classic one the scope repo",
			what,
			c.name,
		)}
	}

	return c.explainAction(err, "writing "+what, what)
}

// Status implements forge.Forge.
func (c *Client) Status(ctx context.Context, change forge.Change, head string) (forge.Status, error) {
	statuses, err := c.statuses(ctx, change, head)
	return forge.StatusFor(change, statuses), err
}

// statuses returns every commit status that lgta wrote on a commit. GitHub keeps them all.
func (c *Client) statuses(ctx context.Context, change forge.Change, head string) ([]forge.Status, error) {
	owner, name, err := splitRepo(change.Repo)
	if err != nil {
		return nil, err
	}

	var statuses []forge.Status

	for status, err := range c.api.Repositories.ListStatusesIter(ctx, owner, name, head,
		&github.ListOptions{PerPage: 100}) {
		if err != nil {
			return nil, c.explain(err, statusOf(change, head))
		}

		if status.GetContext() == forge.StatusName {
			statuses = append(statuses, describeStatus(status))
		}
	}

	return statuses, nil
}

func statusOf(change forge.Change, head string) string {
	return fmt.Sprintf("the commit status of %s in %s", head, change.Repo)
}

func describeStatus(status *github.RepoStatus) forge.Status {
	described := forge.Status{
		State:       forge.StatusState(status.GetState()),
		Description: status.GetDescription(),
		TargetURL:   status.GetTargetURL(),
		ID:          status.GetID(),
		At:          status.GetCreatedAt().Time,
	}
	if described.State == errorState {
		described.State = forge.StatusStopped
	}

	return described
}

// Claim implements forge.Forge. GitHub adds every status to the others, so all who write one at the same moment see the
// same list afterwards.
func (c *Client) Claim(
	ctx context.Context,
	change forge.Change,
	status forge.Status,
	leftover int64,
) (forge.Status, bool, error) {
	before, err := c.statuses(ctx, change, change.HeadSHA)
	if err != nil {
		return forge.Status{}, false, err
	}

	// GitHub can have written the status when a request is cancelled.
	ctx = context.WithoutCancel(ctx)

	status.State = forge.StatusPending

	own, err := c.setStatus(ctx, change, change.HeadSHA, status)
	if err != nil {
		if isUnclear(err) {
			own = c.findClaim(ctx, change, before)
		}

		return own, false, c.explainWrite(err, statusOf(change, change.HeadSHA))
	}

	// An earlier status can take a moment to show up.
	time.Sleep(c.claimWait)

	statuses, err := c.statuses(ctx, change, change.HeadSHA)
	if err != nil {
		return own, false, err
	}

	if !slices.ContainsFunc(statuses, func(s forge.Status) bool { return s.ID == own.ID }) {
		statuses = append(statuses, own)
	}

	holder := forge.ClaimHolder(statuses, leftover)

	return holder, holder.ID == own.ID, nil
}

// findClaim looks for the status of a claim when the answer to its request was lost.
func (c *Client) findClaim(ctx context.Context, change forge.Change, before []forge.Status) forge.Status {
	const attempts = 5

	for range attempts {
		time.Sleep(c.settle)

		if after, err := c.statuses(ctx, change, change.HeadSHA); err == nil {
			return forge.NewPending(before, after)
		}
	}

	return forge.Status{}
}
