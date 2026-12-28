package github

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/go-github/v94/github"

	"github.com/Ch00k/lgta/internal/forge"
)

// Referenced implements forge.Forge.
func (c *Client) Referenced(ctx context.Context, change forge.Change, limit int) ([]forge.Reference, error) {
	var (
		references []forge.Reference
		problems   []error
	)

	repos := &visibleRepos{client: c, change: change, known: map[string]string{}}

	for i, ref := range c.findReferences(change) {
		if i == limit {
			break
		}

		reference, err := c.reference(ctx, repos, ref)

		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil && !isRefusal(err):
			problems = append(problems, c.explain(err, fmt.Sprintf("%s#%d", ref.Repo, ref.Number)))
		case reference.URL != "":
			references = append(references, reference)
		}
	}

	return references, errors.Join(problems...)
}

// isRefusal reports whether GitHub answered that the token cannot see something, or that it does not exist.
func isRefusal(err error) bool {
	var refused *github.ErrorResponse

	return errors.As(err, &refused) && refused.Response.StatusCode >= 400 && refused.Response.StatusCode < 500
}

// findReferences returns what the title and description of the change name in repositories of the same owner, each
// once: "#1", "owner/name#1" and web addresses.
func (c *Client) findReferences(change forge.Change) []forge.Ref {
	const repo = `([\w.-]+/[\w.-]+)`

	pattern := regexp.MustCompile(`(?i)` + regexp.QuoteMeta(c.site.String()) + `/` + repo + `/(?:pull|issues)/(\d+)\b` +
		`|(?:^|[^\w/.&-])` + repo + `?#(\d+)\b`)
	owner, _, _ := strings.Cut(change.Repo, "/")
	seen := map[string]bool{key(change.Repo, change.Number): true}

	var refs []forge.Ref

	for _, match := range pattern.FindAllStringSubmatch(change.Title+"\n"+change.Description, -1) {
		ref := forge.Ref{Repo: match[1] + match[3]}
		if ref.Repo == "" {
			ref.Repo = change.Repo
		}

		var err error
		if ref.Number, err = strconv.Atoi(match[2] + match[4]); err != nil {
			continue
		}

		refOwner, name, _ := strings.Cut(ref.Repo, "/")
		if !strings.EqualFold(refOwner, owner) || name == "." || name == ".." || seen[key(ref.Repo, ref.Number)] {
			continue
		}

		seen[key(ref.Repo, ref.Number)] = true

		refs = append(refs, ref)
	}

	return refs
}

func key(repo string, number int) string {
	return fmt.Sprintf("%s#%d", strings.ToLower(repo), number)
}

// reference reads a pull request or an issue. The result is empty when it does not count.
func (c *Client) reference(ctx context.Context, repos *visibleRepos, ref forge.Ref) (forge.Reference, error) {
	repo, err := repos.find(ctx, ref.Repo)
	if err != nil || repo == "" {
		return forge.Reference{}, err
	}

	owner, name, err := splitRepo(repo)
	if err != nil {
		return forge.Reference{}, err
	}

	var found forge.Reference

	// The two have the same numbers, but each needs a permission of its own.
	pull, _, err := c.api.PullRequests.Get(ctx, owner, name, ref.Number)
	if err == nil {
		found = forge.Reference{URL: pull.GetHTMLURL(), Title: pull.GetTitle(), Description: pull.GetBody()}
	} else {
		if !isRefusal(err) {
			return forge.Reference{}, err
		}

		issue, _, err := c.api.Issues.Get(ctx, owner, name, ref.Number)
		if err != nil {
			return forge.Reference{}, err
		}

		found = forge.Reference{URL: issue.GetHTMLURL(), Title: issue.GetTitle(), Description: issue.GetBody()}
	}

	// GitHub forwards to where an issue has moved, which can be the repository of somebody else.
	home := c.site.String() + "/" + repo + "/"
	if !strings.HasPrefix(strings.ToLower(found.URL), strings.ToLower(home)) {
		return forge.Reference{}, nil
	}

	return found, nil
}

// visibleRepos decides which repositories a change may lead to.
type visibleRepos struct {
	client *Client
	change forge.Change
	known  map[string]string // the results of find
}

// find returns the full name of a repository, or nothing when its content must stay out of the review: because it now
// belongs to somebody else, or because fewer people can see it than the change. Everyone who sees the change can read its
// review, which can quote what the reviewers read.
func (v *visibleRepos) find(ctx context.Context, repo string) (string, error) {
	if strings.EqualFold(repo, v.change.Repo) {
		return v.change.Repo, nil
	}

	if name, ok := v.known[strings.ToLower(repo)]; ok {
		return name, nil
	}

	reviewed, err := v.get(ctx, v.change.Repo)
	if err != nil {
		return "", err
	}

	referenced, err := v.get(ctx, repo)
	if err != nil {
		return "", err
	}

	name := referenced.GetFullName()
	if !strings.EqualFold(referenced.GetOwner().GetLogin(), reviewed.GetOwner().GetLogin()) ||
		openness(referenced) < openness(reviewed) {
		name = ""
	}

	v.known[strings.ToLower(repo)] = name

	return name, nil
}

// openness is higher the more people can see a repository. An internal one, which a whole enterprise can see, counts as
// private in the older field, the only one that old servers have.
func openness(repo *github.Repository) int {
	switch {
	case !repo.GetPrivate():
		return 2
	case repo.GetVisibility() == "internal":
		return 1
	default:
		return 0
	}
}

func (v *visibleRepos) get(ctx context.Context, repo string) (*github.Repository, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, err
	}

	found, _, err := v.client.api.Repositories.Get(ctx, owner, name)

	return found, err
}
