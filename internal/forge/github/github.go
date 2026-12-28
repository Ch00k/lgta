// Package github reads and reviews pull requests on github.com and GitHub Enterprise.
package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/go-github/v94/github"

	"github.com/Ch00k/lgta/internal/forge"
)

const requestTimeout = 30 * time.Second

// missingPermission matches what GitHub says when the token or its account lacks a permission. A refusal can have other
// reasons, such as an archived repository or a policy of the organisation.
var missingPermission = regexp.MustCompile(`^Resource not accessible by|does not have the correct permissions to|` +
	`has not been granted the required scopes`)

// Client is one account on a GitHub server.
type Client struct {
	name string // the name of the forge in the profile
	site *url.URL
	api  *github.Client
	// settle is how long GitHub gets to finish a request whose answer was lost.
	settle time.Duration
	// claimWait is the time between writing a claim and reading those of others.
	claimWait time.Duration

	token string // for git
}

// New returns a client for the GitHub at siteURL, the address of its web interface.
func New(name, siteURL, token string) (*Client, error) {
	site, err := forge.ParseSiteURL(siteURL)
	if err != nil {
		return nil, fmt.Errorf("the url of the forge %s: %w", name, err)
	}

	address := apiURL(site)

	api, err := github.NewClient(
		github.WithAuthToken(token),
		github.WithURLs(&address, nil),
		github.WithTimeout(requestTimeout),
		github.WithUserAgent("lgta"),
	)
	if err != nil {
		return nil, fmt.Errorf("setting up the forge %s: %w", name, err)
	}

	return &Client{
		name: name, site: site, api: api, settle: 5 * time.Second, claimWait: 2 * time.Second, token: token,
	}, nil
}

// apiURL returns the address of the REST API that belongs to a web interface. Both github.com and the enterprise clouds
// on ghe.com have it on a host of its own, a GitHub Enterprise Server does not.
func apiURL(site *url.URL) string {
	if site.Host == "github.com" || strings.HasSuffix(site.Host, ".ghe.com") {
		return site.Scheme + "://api." + site.Host + "/"
	}

	return site.Scheme + "://" + site.Host + "/api/v3/"
}

// graphURL returns the address of the GraphQL API that belongs to a web interface.
func graphURL(site *url.URL) string {
	return strings.TrimSuffix(apiURL(site), "v3/") + "graphql"
}

// Change implements forge.Forge.
func (c *Client) Change(ctx context.Context, repo string, number int) (forge.Change, error) {
	what := fmt.Sprintf("the pull request %s#%d", repo, number)

	owner, name, err := splitRepo(repo)
	if err != nil {
		return forge.Change{}, err
	}

	pull, _, err := c.api.PullRequests.Get(ctx, owner, name, number)
	if err != nil {
		return forge.Change{}, c.explain(err, what)
	}

	return c.change(ctx, pull)
}

// OpenChange implements forge.Forge.
func (c *Client) OpenChange(ctx context.Context, repo, branch string) (forge.Change, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return forge.Change{}, err
	}

	head, _, err := c.api.Repositories.Get(ctx, owner, name)
	if err != nil {
		return forge.Change{}, c.explain(err, "the repository "+repo)
	}

	bases := []*github.Repository{head}
	if parent := head.GetParent(); parent != nil {
		bases = append(bases, parent)
	}

	var pulls []*github.PullRequest

	for _, base := range bases {
		found, err := c.openPulls(ctx, base, head, branch)
		if err != nil {
			return forge.Change{}, err
		}

		pulls = append(pulls, found...)
	}

	switch len(pulls) {
	case 0:
		return forge.Change{}, fmt.Errorf(
			"an open pull request for the branch %s of %s: %w; push the branch and open one, "+
				"or pass the URL if it has another name there",
			branch,
			head.GetFullName(),
			forge.ErrNotFound,
		)
	case 1:
		return c.change(ctx, pulls[0])
	default:
		urls := make([]string, len(pulls))
		for i, pull := range pulls {
			urls[i] = pull.GetHTMLURL()
		}

		return forge.Change{}, fmt.Errorf(
			"the branch %s has several open pull requests; pass the URL of one of them:\n  %s",
			branch,
			strings.Join(urls, "\n  "),
		)
	}
}

// openPulls returns the open pull requests in base that merge this branch of head.
func (c *Client) openPulls(
	ctx context.Context,
	base, head *github.Repository,
	branch string,
) ([]*github.PullRequest, error) {
	found, _, err := c.api.PullRequests.List(ctx, base.GetOwner().GetLogin(), base.GetName(),
		&github.PullRequestListOptions{
			State:       "open",
			Head:        head.GetOwner().GetLogin() + ":" + branch,
			ListOptions: github.ListOptions{PerPage: 100},
		})
	if err != nil {
		return nil, c.explain(err, "the pull requests of "+base.GetFullName())
	}

	var pulls []*github.PullRequest

	for _, pull := range found {
		// The filter knows only the owner, who can have both the repository and a fork of it.
		if strings.EqualFold(pull.GetHead().GetRepo().GetFullName(), head.GetFullName()) {
			pulls = append(pulls, pull)
		}
	}

	return pulls, nil
}

func splitRepo(repo string) (owner, name string, err error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return "", "", fmt.Errorf(`%q is not a repository on GitHub; write it like "owner/name"`, repo)
	}

	return owner, name, nil
}

func (c *Client) change(ctx context.Context, pull *github.PullRequest) (forge.Change, error) {
	state := forge.StateOpen

	switch {
	case pull.MergedAt != nil:
		state = forge.StateMerged
	case pull.GetState() != "open":
		state = forge.StateClosed
	}

	repo := pull.GetBase().GetRepo().GetFullName()
	if repo == "" || pull.GetHead().GetSHA() == "" || pull.GetBase().GetSHA() == "" {
		return forge.Change{}, fmt.Errorf(
			"the answer from %s lacks details of the pull request; try again",
			c.site.Host,
		)
	}

	baseSHA := pull.GetBase().GetSHA()

	// GitHub keeps the commit from when the pull request was last updated, although the branch moves on.
	if state == forge.StateOpen {
		var err error
		if baseSHA, err = c.Tip(ctx, repo, pull.GetBase().GetRef()); err != nil {
			return forge.Change{}, err
		}
	}

	return forge.Change{
		Forge:       c.name,
		Repo:        repo,
		Number:      pull.GetNumber(),
		URL:         pull.GetHTMLURL(),
		Title:       pull.GetTitle(),
		Description: pull.GetBody(),
		Author:      pull.GetUser().GetLogin(),
		State:       state,
		HeadSHA:     pull.GetHead().GetSHA(),
		HeadBranch:  pull.GetHead().GetRef(),
		HeadRepo:    pull.GetHead().GetRepo().GetFullName(),
		BaseSHA:     baseSHA,
		BaseBranch:  pull.GetBase().GetRef(),
		CloneURL:    c.cloneURL(repo),
	}, nil
}

// Tip implements forge.Forge.
func (c *Client) Tip(ctx context.Context, repo, branch string) (string, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return "", err
	}

	ref, _, err := c.api.Git.GetRef(ctx, owner, name, "heads/"+branch)
	if err != nil {
		return "", c.explain(err, fmt.Sprintf("the branch %s of %s", branch, repo))
	}

	return ref.GetObject().GetSHA(), nil
}

// explain says what to do about a failed request for something.
func (c *Client) explain(err error, what string) error {
	return c.explainAction(err, "getting "+what, what)
}

// explainAction says what to do about an action that failed, such as "getting the pull request", when it needed what.
func (c *Client) explainAction(err error, action, what string) error {
	var (
		limited   *github.RateLimitError
		throttled *github.AbuseRateLimitError
		refused   *github.ErrorResponse
	)

	switch {
	case errors.As(err, &limited):
		return &forge.RateLimitError{
			Message: fmt.Sprintf("the token of the forge %s has used up its requests to GitHub; try again after %s",
				c.name, limited.Rate.Reset.Local().Format("15:04")),
			RetryAt: limited.Rate.Reset.Time,
		}
	case errors.As(err, &throttled):
		wait, retryAt := "in a few minutes", time.Time{}
		if throttled.RetryAfter != nil {
			wait = "in " + throttled.RetryAfter.Round(time.Second).String()
			retryAt = time.Now().Add(*throttled.RetryAfter)
		}

		return &forge.RateLimitError{
			Message: fmt.Sprintf("GitHub asks the forge %s to send fewer requests; try again %s", c.name, wait),
			RetryAt: retryAt,
		}
	case isTooQuick(err):
		return &forge.RateLimitError{
			Message: fmt.Sprintf("GitHub asks the forge %s to write more slowly; try again in a few minutes", c.name),
		}
	case !errors.As(err, &refused):
		return fmt.Errorf("%s: %w", action, forge.ExplainNetwork(err))
	}

	switch refused.Response.StatusCode {
	case http.StatusUnauthorized:
		return fmt.Errorf(
			"%s does not accept the token of the forge %s; it is wrong or has expired, so create another one",
			c.site.Host,
			c.name,
		)
	case http.StatusForbidden:
		header, advice := refused.Response.Header, "check its permissions"
		if needed := header.Get("X-Accepted-GitHub-Permissions"); needed != "" {
			advice = "give it the permission " + needed
		}

		return &forge.PermissionError{
			Message: fmt.Sprintf("%s: %s", action, c.explainRefusal(header, refused.Message, advice)),
		}
	case http.StatusNotFound:
		return fmt.Errorf("%s: %w; check the address, and that the token of the forge %s can read the repository",
			what, forge.ErrNotFound, c.name)
	default:
		return fmt.Errorf("%s: %w", action, err)
	}
}

// explainRefusal says why GitHub refused something to a valid token, by the header and the message of its answer. The
// advice is for a token that lacks a permission.
func (c *Client) explainRefusal(header http.Header, message, advice string) string {
	// "required; url=https://github.com/orgs/<name>/sso?authorization_request=..."
	if _, address, ok := strings.Cut(header.Get("X-GitHub-SSO"), "url="); ok {
		return fmt.Sprintf(
			"the organisation wants the token of the forge %s authorised first; open %s",
			c.name,
			address,
		)
	}

	message = strings.TrimSuffix(message, ".")

	if !missingPermission.MatchString(message) {
		return fmt.Sprintf("GitHub does not let the forge %s do this: %s", c.name, message)
	}

	return fmt.Sprintf("the token of the forge %s is not allowed to do this (%s); %s", c.name, message, advice)
}

// Login implements forge.Forge.
func (c *Client) Login(ctx context.Context) (string, error) {
	user, _, err := c.api.Users.Get(ctx, "")
	if err != nil {
		return "", c.explain(err, "the account of the token")
	}

	return user.GetLogin(), nil
}

func (c *Client) cloneURL(repo string) string {
	// The token goes to this address, so its host is the one from the profile.
	return fmt.Sprintf("%s/%s.git", c.site, repo)
}
