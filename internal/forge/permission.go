package forge

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
)

// Action is something that lgta needs a token for.
type Action string

// The actions, from the most to the least needed.
const (
	ActionReadChanges    Action = "read_changes" // the changes with their threads
	ActionReadCode       Action = "read_code"
	ActionPostReviews    Action = "post_reviews"
	ActionSetStatuses    Action = "set_statuses"
	ActionResolveThreads Action = "resolve_threads"
)

// Permission says whether a token can do something in a repository.
type Permission struct {
	Action Action
	// Refusals say what the forge refused and what to do about it. Without one, the token can do it.
	Refusals []string
}

// CheckGit finds out whether git can fetch from a repository with a token. It returns a *PermissionError if not.
func CheckGit(ctx context.Context, name, cloneURL, token string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// This is how every fetch starts.
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, cloneURL+"/info/refs?service=git-upload-pack", nil)
	if err != nil {
		return err
	}

	request.SetBasicAuth("oauth2", token)
	request.Header.Set("Git-Protocol", "version=2") // otherwise the answer lists every branch
	request.Header.Set("User-Agent", "lgta")

	// lgta does not let git follow a redirect either, because that could give the token away.
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("checking access with git: %w", ExplainNetwork(err))
	}

	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))

	if err := response.Body.Close(); err != nil {
		return fmt.Errorf("checking access with git: %w", err)
	}

	switch status := response.StatusCode; {
	case status == http.StatusOK:
		return nil
	case status >= 300 && status < 400:
		return &PermissionError{Message: fmt.Sprintf(
			"git cannot fetch the code, because %s redirects to another address; check the url of the forge %s in the "+
				"profile and the name of the repository", request.URL.Host, name)}
	case slices.Contains([]int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound}, status):
		return &PermissionError{Message: fmt.Sprintf(
			"git cannot fetch the code with the token of the forge %s; let the token read the code (%s)",
			name, response.Status)}
	default:
		return fmt.Errorf("checking access with git: %s answered %s", request.URL.Host, response.Status)
	}
}
