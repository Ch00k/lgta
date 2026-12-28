package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/Ch00k/lgta/internal/forge"
)

// noCommit is a commit ID that no commit has.
var noCommit = strings.Repeat("0", 40)

// probe is a request that shows whether the token may do something.
type probe struct {
	action forge.Action
	method string
	path   string // below that of the project
	input  any    // the query or the body
}

// one keeps lists short.
var one = gitlab.ListOptions{PerPage: 1}

// probes are the requests that reviews need, on a merge request and a commit that do not exist where that is possible.
// GitLab looks at the permission first. If the token has it, the answer is "not found", and nothing is written.
var probes = []probe{
	{forge.ActionReadChanges, http.MethodGet, "merge_requests", one},
	{forge.ActionReadChanges, http.MethodGet, "merge_requests/0/discussions", nil},
	{forge.ActionReadChanges, http.MethodGet, "members/all/0", nil},
	{forge.ActionReadCode, http.MethodGet, "repository/commits", one},
	{forge.ActionPostReviews, http.MethodPost, "merge_requests/0/draft_notes", map[string]string{"note": "-"}},
	{forge.ActionPostReviews, http.MethodPost, "merge_requests/0/draft_notes/bulk_publish", nil},
	{forge.ActionPostReviews, http.MethodPost, "merge_requests/0/notes", map[string]string{"body": "-"}},
	{
		forge.ActionSetStatuses, http.MethodPost, "statuses/" + noCommit,
		map[string]string{"state": "pending", "name": forge.StatusName},
	},
	{
		forge.ActionResolveThreads, http.MethodPut, "merge_requests/0/discussions/0", map[string]bool{"resolved": true},
	},
}

// Permissions implements forge.Forge. A fine-grained token has one permission for each kind of request, so there are
// several requests for most actions.
func (c *Client) Permissions(ctx context.Context, repo string) ([]forge.Permission, error) {
	var permissions []forge.Permission

	for i, probe := range probes {
		if i == 0 || probes[i-1].action != probe.action {
			permissions = append(permissions, forge.Permission{Action: probe.action})
		}

		err := c.try(ctx, probe, repo)

		// The first request is for something that every project has.
		if errors.Is(err, gitlab.ErrNotFound) && i > 0 {
			err = nil
		}

		if err != nil {
			err = c.explain(err, action(probe.action)+" "+repo)
		} else if probe.action == forge.ActionReadCode {
			err = forge.CheckGit(ctx, c.name, c.cloneURL(repo), c.token)
		}

		if refused, ok := errors.AsType[*forge.PermissionError](err); ok {
			permission := &permissions[len(permissions)-1]
			if !slices.Contains(permission.Refusals, refused.Message) {
				permission.Refusals = append(permission.Refusals, refused.Message)
			}
		} else if err != nil {
			return nil, err
		}
	}

	return permissions, nil
}

func (c *Client) try(ctx context.Context, probe probe, repo string) error {
	path := fmt.Sprintf("projects/%s/%s", gitlab.PathEscape(repo), probe.path)

	request, err := c.api.NewRequest(probe.method, path, probe.input,
		[]gitlab.RequestOptionFunc{gitlab.WithContext(ctx)})
	if err != nil {
		return err
	}

	_, err = c.api.Do(request, nil)

	return err
}

// action describes for an error what needs the permission.
func action(action forge.Action) string {
	return map[forge.Action]string{
		forge.ActionReadChanges:    "reading the merge requests of",
		forge.ActionReadCode:       "reading the code of",
		forge.ActionPostReviews:    "posting reviews in",
		forge.ActionSetStatuses:    "setting commit statuses in",
		forge.ActionResolveThreads: "resolving threads in",
	}[action]
}
