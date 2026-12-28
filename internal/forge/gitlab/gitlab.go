// Package gitlab reads merge requests from GitLab and posts reviews on them.
package gitlab

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	"golang.org/x/oauth2"

	"github.com/Ch00k/lgta/internal/forge"
)

const (
	// GitLab itself gives up on a request after 60 seconds, so nothing goes on there after this.
	requestTimeout = 65 * time.Second

	pageSize = 100
)

// Client is one account on a GitLab server.
type Client struct {
	name string // the name of the forge in the profile
	site *url.URL
	api  *gitlab.Client

	// When a request that publishes something fails in an unclear way, the client looks for the result this often and until
	// so long after the request.
	checkInterval, settleTime time.Duration
	// busyWait is the time after which the client repeats a commit status for which GitLab was too busy.
	busyWait time.Duration
	// takeoverWait is the time that others who take over the same review get to do so. It has to be longer than all their
	// repeated requests.
	takeoverWait time.Duration

	ownIssue   *regexp.Regexp // see issueAddress
	portDetour string

	userMutex sync.Mutex
	user      *gitlab.User // the token's account, once it is known

	token string // for git
}

// New returns a client for the GitLab at siteURL, the address of its web interface.
func New(name, siteURL, token string) (*Client, error) {
	site, err := forge.ParseSiteURL(siteURL)
	if err != nil {
		return nil, fmt.Errorf("the url of the forge %s: %w", name, err)
	}

	// This way of sending the token works for every kind, also for one from an OAuth login.
	api, err := gitlab.NewAuthSourceClient(
		gitlab.OAuthTokenSource{TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token})},
		gitlab.WithBaseURL(site.String()),
		gitlab.WithHTTPClient(&http.Client{Timeout: requestTimeout}),
		// A repeated request could post something twice.
		gitlab.WithoutRetries(),
		gitlab.WithUserAgent("lgta"),
	)
	if err != nil {
		return nil, fmt.Errorf("setting up the forge %s: %w", name, err)
	}

	client := &Client{
		name: name, site: site, api: api, token: token,
		checkInterval: 2 * time.Second, settleTime: requestTimeout,
		busyWait: 500 * time.Millisecond, takeoverWait: 6 * time.Second,
	}
	client.ownIssue, client.portDetour = issueAddress(site)

	return client, nil
}

// Change implements forge.Forge.
func (c *Client) Change(ctx context.Context, repo string, number int) (forge.Change, error) {
	merge, _, err := c.api.MergeRequests.GetMergeRequest(repo, int64(number), nil, gitlab.WithContext(ctx))
	if err != nil {
		return forge.Change{}, c.explain(err, fmt.Sprintf("getting the merge request %s!%d", repo, number))
	}

	state := forge.StateOpen

	switch merge.State {
	case "merged":
		state = forge.StateMerged
	case "closed":
		state = forge.StateClosed
	}

	baseSHA := merge.DiffRefs.StartSha
	if merge.References == nil || merge.Author == nil || merge.SHA == "" ||
		(state != forge.StateOpen && baseSHA == "") {
		return forge.Change{}, fmt.Errorf(
			"the answer from %s lacks details of the merge request; it can have no commits, or GitLab is still "+
				"preparing it, so try again",
			c.site.Host,
		)
	}

	// "group/subgroup/name!1"
	path, _, _ := strings.Cut(merge.References.Full, "!")

	// GitLab keeps the commit from when the merge request was last updated, although the branch moves on.
	if state == forge.StateOpen {
		if baseSHA, err = c.Tip(ctx, path, merge.TargetBranch); err != nil {
			return forge.Change{}, err
		}
	}

	// GitLab gives only the ID of a fork, which its API takes in place of the path.
	headRepo := path

	switch merge.SourceProjectID {
	case merge.TargetProjectID:
	case 0:
		headRepo = ""
	default:
		headRepo = strconv.FormatInt(merge.SourceProjectID, 10)
	}

	return forge.Change{
		Forge:       c.name,
		Repo:        path,
		Number:      int(merge.IID),
		URL:         merge.WebURL,
		Title:       merge.Title,
		Description: merge.Description,
		Author:      merge.Author.Username,
		State:       state,
		HeadSHA:     merge.SHA,
		HeadBranch:  merge.SourceBranch,
		HeadRepo:    headRepo,
		BaseSHA:     baseSHA,
		BaseBranch:  merge.TargetBranch,
		CloneURL:    c.cloneURL(path),
	}, nil
}

// Tip implements forge.Forge. It asks for a commit and not for the branch, which would need one more permission.
func (c *Client) Tip(ctx context.Context, repo, branch string) (string, error) {
	commit, _, err := c.api.Commits.GetCommit(repo, "refs/heads/"+branch, nil, gitlab.WithContext(ctx))
	if err != nil {
		return "", c.explain(err, fmt.Sprintf("getting the branch %s of the project %s", branch, repo))
	}

	return commit.ID, nil
}

// OpenChange implements forge.Forge.
func (c *Client) OpenChange(ctx context.Context, repo, branch string) (forge.Change, error) {
	source, _, err := c.api.Projects.GetProject(repo, nil, gitlab.WithContext(ctx))
	if err != nil {
		return forge.Change{}, c.explain(err, "getting the project "+repo)
	}

	var targets []string

	// GitLab refuses to list them then. This is common for a fork.
	if source.MergeRequestsAccessLevel != gitlab.DisabledAccessControl {
		targets = append(targets, source.PathWithNamespace)
	}

	if source.ForkedFromProject != nil {
		targets = append(targets, source.ForkedFromProject.PathWithNamespace)
	}

	var (
		number  int
		target  string
		urls    []string
		refusal error
	)

	for _, path := range targets {
		merges, err := all(
			func(page gitlab.ListOptions) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
				return c.api.MergeRequests.ListProjectMergeRequests(path, &gitlab.ListProjectMergeRequestsOptions{
					ListOptions: page, State: new("opened"), SourceBranch: new(branch),
				}, gitlab.WithContext(ctx))
			},
		)
		if err != nil {
			explained := c.explain(err, "getting the merge requests of "+path)
			if !isRefusal(err) {
				return forge.Change{}, explained
			}

			// It can still be in the other project.
			refusal = cmp.Or(refusal, explained)
		}

		for _, merge := range merges {
			if merge.SourceProjectID == source.ID {
				number, target = int(merge.IID), path
				urls = append(urls, merge.WebURL)
			}
		}
	}

	if len(urls) == 0 && refusal != nil {
		return forge.Change{}, refusal
	}

	switch len(urls) {
	case 0:
		return forge.Change{}, fmt.Errorf(
			"an open merge request for the branch %s of %s: %w; push the branch and open one, "+
				"or pass the URL if it has another name there",
			branch,
			source.PathWithNamespace,
			forge.ErrNotFound,
		)
	case 1:
		return c.Change(ctx, target, number)
	default:
		return forge.Change{}, fmt.Errorf(
			"the branch %s has several open merge requests; pass the URL of one of them:\n  %s",
			branch,
			strings.Join(urls, "\n  "),
		)
	}
}

// all collects the results of a request from all pages.
func all[T any](list func(gitlab.ListOptions) ([]T, *gitlab.Response, error)) ([]T, error) {
	var items []T

	page := gitlab.ListOptions{PerPage: pageSize, Page: 1}

	for {
		found, response, err := list(page)
		if err != nil {
			return nil, err
		}

		items = append(items, found...)

		if response.NextPage == 0 {
			return items, nil
		}

		page.Page = response.NextPage
	}
}

// account returns the token's account.
func (c *Client) account(ctx context.Context) (*gitlab.User, error) {
	c.userMutex.Lock()
	defer c.userMutex.Unlock()

	if c.user == nil {
		user, _, err := c.api.Users.CurrentUser(gitlab.WithContext(ctx))
		if err != nil {
			return nil, c.explain(err, "getting the account of the token")
		}

		c.user = user
	}

	return c.user, nil
}

// userID returns the ID of the token's account.
func (c *Client) userID(ctx context.Context) (int64, error) {
	account, err := c.account(ctx)
	if err != nil {
		return 0, err
	}

	return account.ID, nil
}

// explain says what to do about a failed request. The words in doing say what it was for.
func (c *Client) explain(err error, doing string) error {
	if errors.Is(err, gitlab.ErrNotFound) {
		return fmt.Errorf("%s: %w; check the address, and that the token of the forge %s can read the project",
			doing, forge.ErrNotFound, c.name)
	}

	var refused *gitlab.ErrorResponse
	if !errors.As(err, &refused) {
		return fmt.Errorf("%s: %w", doing, forge.ExplainNetwork(err))
	}

	switch refused.StatusCode {
	case http.StatusUnauthorized:
		return fmt.Errorf(
			"%s does not accept the token of the forge %s; it is wrong or has expired, so create another one",
			c.site.Host,
			c.name,
		)
	case http.StatusForbidden:
		return &forge.PermissionError{Message: fmt.Sprintf("%s: %s", doing, c.permissionAdvice(refused))}
	case http.StatusTooManyRequests:
		wait, retryAt := waitingTime(refused.Response.Header)

		return &forge.RateLimitError{
			Message: fmt.Sprintf("GitLab asks the forge %s to send fewer requests; try again %s", c.name, wait),
			RetryAt: retryAt,
		}
	default:
		return fmt.Errorf("%s: %w", doing, err)
	}
}

// permissionAdvice says how to get access after GitLab refused a valid token.
func (c *Client) permissionAdvice(refused *gitlab.ErrorResponse) string {
	var answer struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}

	// An answer in another form has no advice in it.
	_ = json.Unmarshal(refused.Body, &answer)

	advice := fmt.Sprintf("the token of the forge %s is not allowed to do this", c.name)

	switch answer.Error {
	case "insufficient_granular_scope":
		// "Access denied: This operation requires a fine-grained personal access token with the following project
		// permissions: [Branch: Read]."
		if _, needed, ok := strings.Cut(answer.Description, "with the following "); ok {
			return advice + "; give it the " + strings.TrimSuffix(needed, ".")
		}
	case "insufficient_scope":
		return advice + `; create one with the scope "api", or for reading only with "read_api" and "read_repository"`
	}

	return fmt.Sprintf("%s (%s); check the role of its account in the project", advice, refused.Message)
}

// waitingTime says when GitLab accepts requests again, in words and as a time. The time is zero when GitLab does not say.
func waitingTime(header http.Header) (string, time.Time) {
	if seconds, err := strconv.Atoi(header.Get("Retry-After")); err == nil {
		wait := time.Duration(seconds) * time.Second
		return "in " + wait.String(), time.Now().Add(wait)
	}

	if reset, err := strconv.ParseInt(header.Get("RateLimit-Reset"), 10, 64); err == nil {
		retryAt := time.Unix(reset, 0)
		return "after " + retryAt.Format("15:04"), retryAt
	}

	return "in a few minutes", time.Time{}
}

// Login implements forge.Forge.
func (c *Client) Login(ctx context.Context) (string, error) {
	account, err := c.account(ctx)
	if err != nil {
		return "", err
	}

	return account.Username, nil
}

func (c *Client) cloneURL(repo string) string {
	// The token goes to this address, so its host is the one from the profile.
	return fmt.Sprintf("%s/%s.git", c.site, repo)
}
