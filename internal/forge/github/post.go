package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/go-github/v94/github"

	"github.com/Ch00k/lgta/internal/forge"
)

const (
	maxBody = 65536 // characters in one comment
	cutNote = "(The rest is longer than GitHub allows.)"
	// minShare is what a shortened comment has to keep of its body, so that the title of a finding and cutNote fit.
	minShare = 500

	// clockDifference is how far the clocks of GitHub and this machine can be apart.
	clockDifference = 10 * time.Minute

	left  = "LEFT"  // the file before the change
	right = "RIGHT" // the file after the change
)

// Post implements forge.Forge. A review consists of its summary and of comments in the diff. What cannot go into the
// diff goes into the summary.
//
// Once it has started, it goes on when the user stops the program. Otherwise nobody would know whether the review is up.
func (c *Client) Post(ctx context.Context, change forge.Change, review forge.Review) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	ctx = context.WithoutCancel(ctx)

	var (
		drafts   []*github.DraftReviewComment
		unplaced []forge.ReviewComment
	)

	for _, comment := range review.Comments {
		if comment.Place == nil {
			unplaced = append(unplaced, comment)
		} else {
			drafts = append(drafts, draft(comment))
		}
	}

	body := c.summary(change, review, unplaced, "")
	address, err := c.postReview(ctx, change, review, body, drafts)

	if isRefused(err) && !isPending(err) && len(drafts) > 0 {
		body = c.summary(change, review, review.Comments,
			"GitHub did not accept the comments on their lines, so they are here instead.")
		address, err = c.postReview(ctx, change, review, body, nil)
	}

	switch {
	case isPending(err):
		// GitHub accepts nothing else in the diff until the user has submitted or discarded the review they are writing.
		address, err = c.postComment(ctx, change, review, c.summary(change, review, review.Comments,
			"You have a review on this pull request that you have not submitted yet. "+
				"Until then GitHub accepts no other comments on lines, so they are here instead."))
	case isRefused(err):
		// Unlike a review, a comment needs no commit, which GitHub can have forgotten by now.
		address, err = c.postComment(ctx, change, review, body)
	}

	if err != nil {
		what := fmt.Sprintf("the pull request %s#%d", change.Repo, change.Number)
		return "", c.explainAction(err, "posting the review on "+what, what)
	}

	return address, nil
}

// refusal returns why GitHub found a request invalid, or nothing when that is not what went wrong.
func refusal(err error) string {
	var refused *github.ErrorResponse
	if !errors.As(err, &refused) || refused.Response.StatusCode != http.StatusUnprocessableEntity {
		return ""
	}

	reasons := []string{refused.Message}
	for _, detail := range refused.Errors {
		reasons = append(reasons, detail.Message)
	}

	return strings.Join(reasons, "; ")
}

// isTooQuick reports whether GitHub refused a request because the account writes too fast.
func isTooQuick(err error) bool {
	return strings.Contains(refusal(err), "submitted too quickly")
}

// isPending reports whether GitHub refused a review because the account is still writing another one.
func isPending(err error) bool {
	return strings.Contains(refusal(err), "pending review")
}

// isRefused reports whether GitHub refused what is in a request.
func isRefused(err error) bool {
	return refusal(err) != "" && !isTooQuick(err)
}

// postReview submits a review with its comments in one request.
func (c *Client) postReview(
	ctx context.Context,
	change forge.Change,
	review forge.Review,
	body string,
	drafts []*github.DraftReviewComment,
) (string, error) {
	owner, name, err := splitRepo(change.Repo)
	if err != nil {
		return "", err
	}

	return c.deliver(ctx, change, review, body, len(drafts), func() (string, error) {
		posted, _, err := c.api.PullRequests.CreateReview(ctx, owner, name, change.Number,
			github.PullRequestReviewRequest{
				CommitID: new(review.HeadSHA), Body: new(body), Event: new("COMMENT"), Comments: drafts,
			})

		return posted.GetHTMLURL(), err
	})
}

// postComment puts a comment on the pull request as a whole.
func (c *Client) postComment(
	ctx context.Context,
	change forge.Change,
	review forge.Review,
	body string,
) (string, error) {
	owner, name, err := splitRepo(change.Repo)
	if err != nil {
		return "", err
	}

	return c.deliver(ctx, change, review, body, 0, func() (string, error) {
		posted, _, err := c.api.Issues.CreateComment(ctx, owner, name, change.Number,
			github.IssueCommentRequest{Body: body})

		return posted.GetHTMLURL(), err
	})
}

// deliver sends a review or a comment with this body and returns its address. When the answer leaves open whether it
// arrived, deliver looks for it, and sends it a second time only when it is not there.
func (c *Client) deliver(
	ctx context.Context,
	change forge.Change,
	review forge.Review,
	body string,
	drafts int, // the number of comments in the diff
	send func() (string, error),
) (string, error) {
	started := time.Now()

	for attempt := 1; ; attempt++ {
		address, err := send()
		if err == nil && address == "" {
			err = errors.New("the answer has no address")
		}

		if err == nil || !isUnclear(err) {
			return address, err
		}

		err = forge.ExplainNetwork(err)

		time.Sleep(c.settle)

		address, lookErr := c.findPosted(ctx, change, review, body, drafts, started.Add(-clockDifference))

		switch {
		case lookErr != nil:
			return "", fmt.Errorf("%w; look whether the review is there before posting it again (%w)", err, lookErr)
		case address != "":
			return address, nil
		case attempt == 2:
			return "", fmt.Errorf("%w; the review is not there after two attempts, so try again later", err)
		}
	}
}

// isUnclear reports whether a request can have taken effect although it failed.
func isUnclear(err error) bool {
	var (
		limited   *github.RateLimitError
		throttled *github.AbuseRateLimitError
		refused   *github.ErrorResponse
	)

	if errors.As(err, &limited) || errors.As(err, &throttled) {
		return false
	}

	return !errors.As(err, &refused) || refused.Response.StatusCode >= http.StatusInternalServerError
}

// findPosted returns the address of the review or comment with this body that the account of the token has put on the
// pull request since then, or nothing. A review counts only when it is about the same commit and has as many comments in
// the diff.
func (c *Client) findPosted(
	ctx context.Context,
	change forge.Change,
	review forge.Review,
	body string,
	drafts int,
	since time.Time,
) (string, error) {
	const (
		common = "url body viewerDidAuthor publishedAt "
		fields = "reviews(last: 50) { nodes { " + common + "commit { oid } comments { totalCount } } } " +
			"comments(last: 50) { nodes { " + common + "} }"
	)

	pull, err := pullParent(change)
	if err != nil {
		return "", err
	}

	type posted struct {
		URL             string    `json:"url"`
		Body            string    `json:"body"`
		ViewerDidAuthor bool      `json:"viewerDidAuthor"`
		PublishedAt     time.Time `json:"publishedAt"` // null for a draft
		Commit          struct {
			OID string `json:"oid"`
		} `json:"commit"`
		Comments struct {
			TotalCount int `json:"totalCount"`
		} `json:"comments"`
	}

	var data struct {
		Repository struct {
			Pull struct {
				Reviews  page[posted] `json:"reviews"`
				Comments page[posted] `json:"comments"`
			} `json:"pull"`
		} `json:"repository"`
	}

	err = c.query(ctx, pull.what, readAdvice, fmt.Sprintf("query(%s) { "+pull.object+" }", pull.declared, fields),
		pull.variables, &data)
	if err != nil {
		return "", err
	}

	comparable := func(text string) string {
		return strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	}
	isSame := func(found posted) bool {
		return found.ViewerDidAuthor && found.PublishedAt.After(since) && comparable(found.Body) == comparable(body)
	}

	for _, found := range data.Repository.Pull.Reviews.Nodes {
		if isSame(found) && found.Commit.OID == review.HeadSHA && found.Comments.TotalCount == drafts {
			return found.URL, nil
		}
	}

	for _, found := range data.Repository.Pull.Comments.Nodes {
		if isSame(found) {
			return found.URL, nil
		}
	}

	return "", nil
}

// summary returns the summary of a review, followed by these comments with links to their lines. The notice, if any,
// says why they are there.
func (c *Client) summary(
	change forge.Change,
	review forge.Review,
	comments []forge.ReviewComment,
	notice string,
) string {
	// The comments share what the summary leaves.
	summary := assemble(review.Marker, review.Summary, "", maxBody/2)
	if len(comments) == 0 {
		return summary
	}

	join := func(notice string, moved []string) string {
		parts := []string{summary}
		if notice != "" {
			parts = append(parts, notice)
		}

		return strings.Join(append(parts, moved...), separator)
	}

	moved := make([]string, len(comments))
	for i, comment := range comments {
		moved[i] = c.moved(change, review, comment, maxBody)
	}

	text := join(notice, moved)
	if utf8.RuneCountInString(text) <= maxBody {
		return text
	}

	space := maxBody - utf8.RuneCountInString(join(notice, nil))
	if shortened, ok := c.shorten(change, review, comments, moved, space/len(comments)-len(separator)); ok {
		return join(notice, shortened)
	}

	// The first ones stay whole. The note comes before them, because after the last one it would count as a part of that when
	// the review is read again.
	for shown := range comments {
		note := fmt.Sprintf("Only %d of the %d findings fit here. On the machine that made this review, "+
			"`lgta show %s` prints all of them.", shown, len(comments), change.URL)

		longer := join(forge.Join(notice, note), moved[:shown])
		if utf8.RuneCountInString(longer) > maxBody {
			break
		}

		text = longer
	}

	return text
}

const separator = "\n\n---\n\n"

// shorten returns the comments for the summary, each in at most limit characters, whole when it fits. It reports false when
// one of them would keep too little to say what is wrong.
func (c *Client) shorten(
	change forge.Change,
	review forge.Review,
	comments []forge.ReviewComment,
	whole []string,
	limit int,
) ([]string, bool) {
	shortened := slices.Clone(whole)

	for i, comment := range comments {
		if utf8.RuneCountInString(whole[i]) <= limit {
			continue
		}

		shortened[i] = c.moved(change, review, comment, limit)
		if !strings.Contains(shortened[i], cutNote) {
			continue // only the suggestion is gone
		}

		comment.Body = ""
		if limit-utf8.RuneCountInString(c.moved(change, review, comment, limit)) < minShare {
			return nil, false
		}
	}

	return shortened, true
}

// moved returns a comment for the summary, in at most limit characters.
func (c *Client) moved(change forge.Change, review forge.Review, comment forge.ReviewComment, limit int) string {
	start := comment.Marker
	if comment.Place != nil {
		start = forge.Join(start, c.linkTo(change, review, *comment.Place))
	}

	return withReplacement(start, comment, limit)
}

// withReplacement returns a comment with its suggestion as a plain code block, for where GitHub cannot apply it.
func withReplacement(start string, comment forge.ReviewComment, limit int) string {
	replacement := ""

	switch {
	case comment.Suggestion == nil:
	case *comment.Suggestion == "":
		replacement = "Suggestion: delete these lines."
	default:
		replacement = "Suggestion:\n\n" + forge.CodeBlock("", *comment.Suggestion)
	}

	return assemble(start, comment.Body, ending(start, replacement, comment.Footer, limit), limit)
}

// ending returns what follows the body of a comment. A suggestion that takes more than half of the limit, or leaves less
// than minShare for the body, is left out.
func ending(start, replacement, footer string, limit int) string {
	length := utf8.RuneCountInString(replacement)
	if length > limit/2 || length > 0 && limit-length-utf8.RuneCountInString(start+footer) < minShare {
		replacement = "(The suggestion is longer than GitHub allows.)"
	}

	return forge.Join(replacement, footer)
}

// assemble puts a text together in at most limit characters. When there is not enough space, the body is cut.
func assemble(start, body, end string, limit int) string {
	const separators = len("\n\n") * 2

	return forge.Join(start, prepare(body, limit-utf8.RuneCountInString(start+end)-separators), end)
}

// prepare makes a text of a model fit for GitHub: it is no longer than limit, calls nobody, and does not take in what
// follows it.
func prepare(markdown string, limit int) string {
	return forge.Cut(markdown, limit, cutNote, func(markdown string) string {
		return forge.Close(silence(strings.TrimSpace(markdown)))
	})
}

// draft returns a comment as part of a review.
func draft(comment forge.ReviewComment) *github.DraftReviewComment {
	place := comment.Place
	endSide, end := position(place.Last, right)
	startSide, start := position(place.First, endSide)

	draft := &github.DraftReviewComment{Path: place.Path, Side: new(endSide), Line: new(end)}

	if startSide != endSide || start != end {
		draft.StartSide, draft.StartLine = new(startSide), new(start)
	}

	// Only lines that exist after the change can be replaced.
	if comment.Suggestion != nil && startSide == right && endSide == right && forge.FitsBlock(*comment.Suggestion) {
		suggestion := forge.CodeBlock("suggestion", *comment.Suggestion)
		draft.Body = assemble(comment.Marker, comment.Body,
			ending(comment.Marker, suggestion, comment.Footer, maxBody), maxBody)
	} else {
		draft.Body = withReplacement(comment.Marker, comment, maxBody)
	}

	return draft
}

// position returns the number of a line on the preferred side of the diff, or on the other one when it is only there.
func position(line forge.Line, preferred string) (side string, number int) {
	if line.New == 0 || preferred == left && line.Old != 0 {
		return left, line.Old
	}

	return right, line.New
}

// linkTo returns a link to the lines of a place, at the commit that was reviewed.
func (c *Client) linkTo(change forge.Change, review forge.Review, place forge.Place) string {
	endSide, end := position(place.Last, right)
	startSide, start := position(place.First, endSide)

	commit, path, version := review.HeadSHA, place.Path, ""
	if endSide == left {
		commit, path, version = review.MergeBaseSHA, place.OldPath, " (before the change)"
	}

	lines, anchor := fmt.Sprintf("line %d", end), fmt.Sprintf("L%d", end)
	if startSide == endSide && start != end {
		lines, anchor = fmt.Sprintf("lines %d-%d", start, end), fmt.Sprintf("L%d-L%d", start, end)
	}

	// Without "plain", a rendered file such as Markdown has no lines to go to.
	return fmt.Sprintf("[%s, %s](<%s/%s/blob/%s/%s?plain=1#%s>)%s", forge.CodeSpan(path), lines,
		c.site, change.Repo, commit, (&url.URL{Path: path}).EscapedPath(), anchor, version)
}
