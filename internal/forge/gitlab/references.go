package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/Ch00k/lgta/internal/forge"
)

// reference names a merge request or an issue, which have numbers of their own.
type reference struct {
	forge.Ref

	isMerge bool
}

// String writes the reference as GitLab does.
func (r reference) String() string {
	sign := "#"
	if r.isMerge {
		sign = "!"
	}

	return fmt.Sprintf("%s%s%d", r.Repo, sign, r.Number)
}

// Referenced implements forge.Forge.
func (c *Client) Referenced(ctx context.Context, change forge.Change, limit int) ([]forge.Reference, error) {
	var (
		references []forge.Reference
		problems   []error
	)

	refs := c.findReferences(change)
	if len(refs) == 0 || limit <= 0 {
		return nil, nil
	}

	projects := &projectReader{client: c, known: map[string]*gitlab.Project{}}

	// Without it, nothing says which references fewer people can see.
	reviewed, err := projects.get(ctx, change.Repo)
	if err != nil {
		return nil, c.explain(err, "getting the project "+change.Repo)
	}

	for i, ref := range refs {
		if i == limit {
			break
		}

		found, err := c.reference(ctx, projects, reviewed, ref)

		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil && !isRefusal(err):
			problems = append(problems, c.explain(err, "getting "+ref.String()))
		case found.URL != "":
			references = append(references, found)
		}
	}

	return references, errors.Join(problems...)
}

// isRefusal reports whether GitLab answered that the token cannot see something, or that it does not exist.
func isRefusal(err error) bool {
	var refused *gitlab.ErrorResponse

	return errors.Is(err, gitlab.ErrNotFound) ||
		(errors.As(err, &refused) && refused.StatusCode >= 400 && refused.StatusCode < 500 &&
			refused.StatusCode != http.StatusTooManyRequests)
}

// findReferences returns what the title and description of the change name in projects of the same top-level group, each
// once: "!1", "#1", "name#1" in the same group, "group/name!1" and web addresses.
func (c *Client) findReferences(change forge.Change) []reference {
	const repo = `((?:[\w.-]+/)*[\w.-]+)`

	pattern := regexp.MustCompile(`(?i)` + regexp.QuoteMeta(c.site.String()) + `/` + repo +
		`/(issues|work_items|merge_requests)/(\d+)\b` + `|(?:^|[^\w/.&-])` + repo + `?([#!])(\d+)\b`)
	topLevel, _, _ := strings.Cut(change.Repo, "/")
	group := change.Repo[:strings.LastIndex(change.Repo, "/")+1]
	seen := map[string]bool{key(reference{forge.Ref{Repo: change.Repo, Number: change.Number}, true}): true}

	var refs []reference

	for _, match := range pattern.FindAllStringSubmatch(change.Title+"\n"+change.Description, -1) {
		// A web address has "/-" after the project, except in old versions.
		path := strings.TrimSuffix(match[1], "/-") + match[4]

		switch {
		case path == "":
			path = change.Repo
		case !strings.Contains(path, "/"):
			path = group + path
		}

		number, err := strconv.Atoi(match[3] + match[6])
		if err != nil {
			continue
		}

		segments := strings.Split(path, "/")
		ref := reference{
			Ref:     forge.Ref{Repo: path, Number: number},
			isMerge: match[5] == "!" || strings.EqualFold(match[2], "merge_requests"),
		}

		if !strings.EqualFold(segments[0], topLevel) || slices.Contains(segments, ".") ||
			slices.Contains(segments, "..") || seen[key(ref)] {
			continue
		}

		seen[key(ref)] = true

		refs = append(refs, ref)
	}

	return refs
}

func key(ref reference) string {
	return strings.ToLower(ref.String())
}

// reference reads a merge request or an issue. The result is empty when its content must stay out of the review: because
// its project now belongs to somebody else, or because fewer people can see it than the change. Everyone who sees the
// change can read its review, which can quote what the reviewers read.
func (c *Client) reference(
	ctx context.Context,
	projects *projectReader,
	reviewed *gitlab.Project,
	ref reference,
) (forge.Reference, error) {
	project, err := projects.get(ctx, ref.Repo)
	if err != nil {
		return forge.Reference{}, err
	}

	needed := openness(reviewed, reviewed.MergeRequestsAccessLevel)
	reviewedGroup, _, _ := strings.Cut(reviewed.PathWithNamespace, "/")

	if group, _, _ := strings.Cut(project.PathWithNamespace, "/"); !strings.EqualFold(group, reviewedGroup) {
		return forge.Reference{}, nil
	}

	if ref.isMerge {
		if openness(project, project.MergeRequestsAccessLevel) < needed {
			return forge.Reference{}, nil
		}

		merge, _, err := c.api.MergeRequests.GetMergeRequest(project.ID, int64(ref.Number), nil,
			gitlab.WithContext(ctx))
		if err != nil {
			return forge.Reference{}, err
		}

		return forge.Reference{URL: merge.WebURL, Title: merge.Title, Description: merge.Description}, nil
	}

	if openness(project, project.IssuesAccessLevel) < needed {
		return forge.Reference{}, nil
	}

	issue, _, err := c.api.Issues.GetIssue(project.ID, int64(ref.Number), nil, gitlab.WithContext(ctx))
	// Only some members of its project can see a confidential issue, and nobody else, even if the change is as private.
	if err != nil || (issue.Confidential && (needed > 0 || project.ID != reviewed.ID)) {
		return forge.Reference{}, err
	}

	return forge.Reference{URL: issue.WebURL, Title: issue.Title, Description: issue.Description}, nil
}

// openness is higher the more people can see the issues or the merge requests of a project. A project can reserve either
// for its members with an access level.
func openness(project *gitlab.Project, level gitlab.AccessControlValue) int {
	switch {
	case level == gitlab.PrivateAccessControl:
		return 0
	case project.Visibility == gitlab.PublicVisibility:
		return 2
	case project.Visibility == gitlab.InternalVisibility:
		return 1
	default:
		return 0
	}
}

// projectReader reads each project once.
type projectReader struct {
	client *Client
	known  map[string]*gitlab.Project
}

func (r *projectReader) get(ctx context.Context, repo string) (*gitlab.Project, error) {
	name := strings.ToLower(repo)

	if project, ok := r.known[name]; ok {
		return project, nil
	}

	project, _, err := r.client.api.Projects.GetProject(repo, nil, gitlab.WithContext(ctx))
	if err == nil {
		r.known[name] = project
	}

	return project, err
}
