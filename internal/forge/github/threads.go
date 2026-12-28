package github

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/Ch00k/lgta/internal/forge"
)

// commentFields selects what comment holds. Reviews, comments in their threads and comments on the pull request have
// these in common.
const commentFields = "id url body publishedAt isMinimized " + authorFields

type comment struct {
	ID          string    `json:"id"`
	URL         string    `json:"url"`
	Body        string    `json:"body"`
	PublishedAt time.Time `json:"publishedAt"`
	IsMinimized bool      `json:"isMinimized"`
	// State is empty for a comment on the pull request.
	State             string `json:"state"`
	ViewerDidAuthor   bool   `json:"viewerDidAuthor"`
	AuthorAssociation string `json:"authorAssociation"`
	Author            *struct {
		Login string `json:"login"`
		Type  string `json:"__typename"`
	} `json:"author"` // nil when the account is gone
}

type reviewThread struct {
	ID         string `json:"id"`
	IsResolved bool   `json:"isResolved"`
	ResolvedBy *struct {
		Login string `json:"login"`
	} `json:"resolvedBy"` // nil when the account is gone
	Path     string        `json:"path"`
	Line     int           `json:"line"` // null when the thread is outdated
	DiffSide string        `json:"diffSide"`
	Comments page[comment] `json:"comments"`
	Pull     comment       `json:"pullRequest"` // only who wrote it
}

// authorFields selects who wrote a comment or opened a pull request.
const authorFields = "viewerDidAuthor authorAssociation author { login __typename } "

// isSettled reports whether a member or the account of the token resolved the thread. Besides those who can write to the
// repository, GitHub lets only the author of the pull request do that.
func (t reviewThread) isSettled() bool {
	if !t.IsResolved || t.ResolvedBy == nil {
		return false
	}

	// GitHub writes the name of an app with "[bot]" in some places and without it in others.
	if t.Pull.Author == nil ||
		strings.TrimSuffix(t.Pull.Author.Login, "[bot]") != strings.TrimSuffix(t.ResolvedBy.Login, "[bot]") {
		return true
	}

	author := t.Pull.describe()

	return author.Own || author.Member
}

// Threads implements forge.Forge. A review with a summary is a thread without a file, and a hidden comment counts as
// resolved.
func (c *Client) Threads(ctx context.Context, change forge.Change) ([]forge.Thread, error) {
	pull, err := pullParent(change)
	if err != nil {
		return nil, err
	}

	threads, err := c.reviewThreads(ctx, pull)
	if err != nil {
		return nil, err
	}

	general, err := readAll[comment](ctx, c, pull, "comments", commentFields, "")
	if err != nil {
		return nil, err
	}

	reviews, err := readAll[comment](ctx, c, pull, "reviews", commentFields+"state", "")
	if err != nil {
		return nil, err
	}

	for _, comment := range slices.Concat(general, reviews) {
		if comment.isDraft() || strings.TrimSpace(comment.Body) == "" {
			continue
		}

		threads = append(threads, forge.Thread{
			ID:       comment.ID,
			URL:      comment.URL,
			Resolved: comment.IsMinimized,
			Comments: []forge.Comment{comment.describe()},
		})
	}

	slices.SortStableFunc(threads, func(a, b forge.Thread) int {
		return a.Comments[0].CreatedAt.Compare(b.Comments[0].CreatedAt)
	})

	return threads, nil
}

// Resolve implements forge.Forge. Only the GraphQL API can do it.
func (c *Client) Resolve(ctx context.Context, _ forge.Change, thread string) error {
	const (
		mutation = "mutation($id: ID!) { resolveReviewThread(input: {threadId: $id}) { thread { isResolved } } }"
		advice   = "GitHub wants write access to the code for resolving threads: " +
			"give a fine-grained token the permission contents=write, or a classic one the scope repo; " +
			"on a pull request of somebody else, the account has to be able to push too"
	)

	var data struct{}

	return c.query(ctx, "the review thread to resolve", advice, mutation, map[string]any{"id": thread}, &data)
}

func (c *Client) reviewThreads(ctx context.Context, pull parent) ([]forge.Thread, error) {
	const fields = commentFields + "state"

	found, err := readAll[reviewThread](ctx, c, pull, "reviewThreads",
		"id isResolved resolvedBy { login } path line diffSide pullRequest { "+authorFields+"} "+
			"comments(first: 50) { nodes { "+fields+" } "+pageInfo+" }", "")
	if err != nil {
		return nil, err
	}

	var threads []forge.Thread

	for _, thread := range found {
		comments := thread.Comments.Nodes

		if thread.Comments.PageInfo.HasNextPage {
			more, err := readAll[comment](ctx, c, threadParent(thread.ID), "comments", fields,
				thread.Comments.PageInfo.EndCursor)
			if err != nil {
				return nil, err
			}

			comments = append(comments, more...)
		}

		comments = slices.DeleteFunc(comments, comment.isDraft)
		if len(comments) == 0 {
			continue
		}

		described := forge.Thread{
			ID: thread.ID, URL: comments[0].URL, File: thread.Path, Line: thread.Line,
			BeforeChange: thread.Line != 0 && thread.DiffSide == left, Resolved: thread.isSettled(),
		}
		for _, comment := range comments {
			described.Comments = append(described.Comments, comment.describe())
		}

		threads = append(threads, described)
	}

	return threads, nil
}

// isDraft reports whether a comment belongs to a review that the account of the token has not submitted yet. Nobody else
// sees it.
func (c comment) isDraft() bool {
	return c.State == "PENDING"
}

func (c comment) describe() forge.Comment {
	described := forge.Comment{
		Author: "ghost", // as GitHub calls a deleted account
		Own:    c.ViewerDidAuthor,
		// Whoever opened the pull request from a fork is a contributor, unless they belong to the project as well.
		Member:    slices.Contains([]string{"OWNER", "MEMBER", "COLLABORATOR"}, c.AuthorAssociation),
		Body:      c.Body,
		CreatedAt: c.PublishedAt,
	}

	if c.Author == nil {
		described.Member = false
		return described
	}

	described.Author = c.Author.Login

	// An app can repeat what strangers write, whatever its place in the project is.
	if c.Author.Type == "Bot" {
		described.Author = strings.TrimSuffix(c.Author.Login, "[bot]") + "[bot]"
		described.Member = false
	}

	return described
}
