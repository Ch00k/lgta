package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-github/v94/github"

	"github.com/Ch00k/lgta/internal/forge"
)

// noCommit is a commit ID that no commit has.
var noCommit = strings.Repeat("0", 40)

// probe is a request that shows whether the token may do something.
type probe struct {
	action forge.Action
	method string
	path   string
	body   any
	// expected is the status with which GitHub answers when the token has the permission.
	expected int
}

// Permissions implements forge.Forge. GitHub does not tell what a fine-grained token can do. But it looks at the
// permission first, so a request that is wrong in another way shows it.
func (c *Client) Permissions(ctx context.Context, repo string) ([]forge.Permission, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, err
	}

	found, response, err := c.api.Repositories.Get(ctx, owner, name)
	if err != nil {
		return nil, c.explain(err, "the repository "+repo)
	}

	path := "repos/" + found.GetFullName()

	// Posting is a pull request without branches. Reviews need the same permission.
	posting := probe{
		forge.ActionPostReviews, http.MethodPost, path + "/pulls", struct{}{}, http.StatusUnprocessableEntity,
	}

	// To resolve a thread, GitHub wants a fine-grained token to have write access to the code as well. No request about a
	// thread shows that, because GitHub looks for the thread first. So this is a new branch without a name. With a
	// classic token, posting and resolving need the same scope.
	resolving := probe{
		forge.ActionResolveThreads, http.MethodPost, path + "/git/refs", struct{}{}, http.StatusUnprocessableEntity,
	}
	if _, isClassic := response.Header["X-Oauth-Scopes"]; isClassic {
		resolving.path = posting.path
	}

	probes := []probe{
		{forge.ActionReadChanges, http.MethodGet, path + "/pulls?per_page=1", nil, http.StatusOK},
		{forge.ActionReadCode, http.MethodGet, path + "/commits?per_page=1", nil, http.StatusOK},
		posting,
		{
			forge.ActionSetStatuses, http.MethodPost, path + "/statuses/" + noCommit,
			github.RepoStatus{State: new("pending"), Context: new(forge.StatusName)},
			http.StatusUnprocessableEntity,
		},
		resolving,
	}

	// Without that, a probe of a classic token shows only its scope.
	needsPush := map[forge.Action]string{
		forge.ActionSetStatuses:    "a commit status",
		forge.ActionResolveThreads: "resolving threads on the pull requests of others",
	}

	var permissions []forge.Permission

	for _, probe := range probes {
		permission := forge.Permission{Action: probe.action}

		err := c.try(ctx, probe, repo)

		if err == nil && probe.action == forge.ActionReadCode {
			err = forge.CheckGit(ctx, c.name, c.cloneURL(found.GetFullName()), c.token)
		}

		if purpose, ok := needsPush[probe.action]; ok && err == nil && !found.GetPermissions().GetPush() {
			err = &forge.PermissionError{Message: fmt.Sprintf(
				"the account of the forge %s cannot push to %s, which GitHub wants for %s", c.name, repo, purpose)}
		}

		if refused, ok := errors.AsType[*forge.PermissionError](err); ok {
			permission.Refusals = append(permission.Refusals, refused.Message)
		} else if err != nil {
			return nil, err
		}

		permissions = append(permissions, permission)
	}

	return permissions, nil
}

// try sends the request of a probe. It returns a *forge.PermissionError when the token lacks the permission.
func (c *Client) try(ctx context.Context, probe probe, repo string) error {
	request, err := c.api.NewRequest(ctx, probe.method, probe.path, probe.body)
	if err != nil {
		return err
	}

	_, err = c.api.Do(request, nil)

	var refused *github.ErrorResponse

	switch {
	case err == nil && probe.expected != http.StatusOK:
		return fmt.Errorf("GitHub accepted a request to %s that it had to refuse; look what changed there", repo)
	case errors.As(err, &refused):
		switch refused.Response.StatusCode {
		case probe.expected, http.StatusConflict: // GitHub answers with a conflict when the repository is empty
			return nil
		case http.StatusNotFound:
			// The token can see the repository, so this is how GitHub hides the rest.
			return &forge.PermissionError{Message: fmt.Sprintf(
				"%s: the token of the forge %s is not allowed to do this; a classic token needs the scope repo",
				action(probe), c.name)}
		}
	}

	if err == nil {
		return nil
	}

	return c.explainAction(err, action(probe), repo)
}

// action describes for an error what a probe is about.
func action(probe probe) string {
	return map[forge.Action]string{
		forge.ActionReadChanges:    "reading pull requests",
		forge.ActionReadCode:       "reading the code",
		forge.ActionPostReviews:    "posting reviews",
		forge.ActionSetStatuses:    "setting commit statuses",
		forge.ActionResolveThreads: "resolving threads, for which GitHub wants write access to the code",
	}[probe.action]
}
