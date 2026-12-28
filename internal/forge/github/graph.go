package github

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"

	"github.com/Ch00k/lgta/internal/forge"
)

// pageInfo selects what page needs to go on.
const pageInfo = "pageInfo { hasNextPage endCursor }"

// readAdvice says what a token needs to read the comments of a pull request.
const readAdvice = "give a fine-grained token the permission pull_requests=read, or a classic one the scope repo"

// graphError is one entry of the errors in an answer from the GraphQL API.
type graphError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func (e graphError) isForbidden() bool {
	return e.Type == "FORBIDDEN" || e.Type == "INSUFFICIENT_SCOPES"
}

// query sends a GraphQL query for something and reads the data of the answer. An answer with errors counts as failed,
// also when it has data. The advice is for a token that lacks a permission.
func (c *Client) query(ctx context.Context, what, advice, query string, variables map[string]any, data any) error {
	request, err := c.api.NewRequest(ctx, http.MethodPost, graphURL(c.site), map[string]any{
		"query": query, "variables": variables,
	})
	if err != nil {
		return err
	}

	answer := struct {
		Data   any          `json:"data"`
		Errors []graphError `json:"errors"`
	}{Data: data}

	response, err := c.api.Do(request, &answer)
	if err != nil {
		return c.explain(err, what)
	}

	if len(answer.Errors) > 0 {
		return c.explainGraph(answer.Errors, what, response.Header, advice)
	}

	return nil
}

// explainGraph says what to do about a query for something of a pull request that failed. It returns a
// *forge.PermissionError only when nothing else is wrong.
func (c *Client) explainGraph(failures []graphError, what string, header http.Header, advice string) error {
	first := failures[0]

	for _, failure := range failures {
		if !failure.isForbidden() {
			first = failure
			break
		}
	}

	switch first.Type {
	case "FORBIDDEN", "INSUFFICIENT_SCOPES":
		return &forge.PermissionError{
			Message: fmt.Sprintf("getting %s: %s", what, c.explainRefusal(header, first.Message, advice)),
		}
	case "NOT_FOUND":
		return fmt.Errorf("%s: %w; check the address, and that the token of the forge %s can read the repository",
			what, forge.ErrNotFound, c.name)
	case "RATE_LIMITED", "RATE_LIMIT":
		return &forge.RateLimitError{Message: fmt.Sprintf(
			"the token of the forge %s has used up its queries to GitHub; try again within an hour",
			c.name,
		)}
	}

	messages := make([]string, len(failures))
	for i, failure := range failures {
		messages[i] = failure.Message
	}

	return fmt.Errorf("getting %s: %w", what, errors.New(strings.Join(messages, "; ")))
}

// parent is an object of GitHub that has lists: a pull request or a review thread.
type parent struct {
	what      string // for errors
	object    string // its GraphQL selection, with %s for the fields to read
	declared  string // the variables in object
	variables map[string]any
}

func pullParent(change forge.Change) (parent, error) {
	owner, repo, err := splitRepo(change.Repo)
	if err != nil {
		return parent{}, err
	}

	return parent{
		what:      fmt.Sprintf("the comments on %s#%d", change.Repo, change.Number),
		object:    "repository(owner: $owner, name: $repo) { pull: pullRequest(number: $number) { %s } }",
		declared:  "$owner: String!, $repo: String!, $number: Int!, ",
		variables: map[string]any{"owner": owner, "repo": repo, "number": change.Number},
	}, nil
}

func threadParent(id string) parent {
	return parent{
		what:      "the comments of a review thread",
		object:    "thread: node(id: $id) { ... on PullRequestReviewThread { %s } }",
		declared:  "$id: ID!, ",
		variables: map[string]any{"id": id},
	}
}

// page is a part of a list.
type page[T any] struct {
	Nodes    []T `json:"nodes"`
	PageInfo struct {
		HasNextPage bool   `json:"hasNextPage"`
		EndCursor   string `json:"endCursor"`
	} `json:"pageInfo"`
}

// readAll reads these fields of every entry of a list, from the one after the cursor, or from the start without one.
func readAll[T any](
	ctx context.Context,
	c *Client,
	from parent,
	name, fields, cursor string,
) ([]T, error) {
	type lists struct {
		List page[T] `json:"list"`
	}

	query := fmt.Sprintf("query(%s$cursor: String) { "+from.object+" }", from.declared,
		fmt.Sprintf("list: %s(first: 50, after: $cursor) { nodes { %s } %s }", name, fields, pageInfo))

	variables := map[string]any{}
	maps.Copy(variables, from.variables)

	var all []T

	for {
		if cursor != "" {
			variables["cursor"] = cursor
		}

		var data struct {
			Repository struct {
				Pull *lists `json:"pull"`
			} `json:"repository"`
			Thread *lists `json:"thread"`
		}

		if err := c.query(ctx, from.what, readAdvice, query, variables, &data); err != nil {
			return nil, err
		}

		found := cmp.Or(data.Repository.Pull, data.Thread)
		if found == nil {
			return nil, fmt.Errorf("the answer from %s lacks %s; try again", c.site.Host, from.what)
		}

		all = append(all, found.List.Nodes...)

		if !found.List.PageInfo.HasNextPage {
			return all, nil
		}

		cursor = found.List.PageInfo.EndCursor
	}
}
