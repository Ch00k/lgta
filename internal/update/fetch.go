package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// newClient returns a client that sends nothing about the user and does not leave HTTPS.
func newClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(next *http.Request, previous []*http.Request) error {
			if len(previous) > maxRedirects {
				return errors.New("too many redirects")
			}

			if previous[0].URL.Scheme == "https" && next.URL.Scheme != "https" {
				return errors.New("the redirect is not to https")
			}

			return nil
		},
	}
}

// fetch writes what is at the address to a writer. Nothing of it can be trusted yet.
func (u *Updater) fetch(ctx context.Context, address string, to io.Writer, maxBytes int64, limit time.Duration) error {
	ctx, cancel := withLimit(ctx, limit)
	defer cancel()

	err := reason(ctx, u.get(ctx, address, to, maxBytes))

	// Its text repeats the address.
	if wrapper, ok := errors.AsType[*url.Error](err); ok {
		err = wrapper.Err
	}

	if err != nil {
		return fmt.Errorf("downloading %s: %w; nothing was changed; try again later", address, err)
	}

	return nil
}

func withLimit(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeoutCause(ctx, limit, fmt.Errorf("it took longer than %s", limit))
}

// reason returns why something failed: if its context has ended, that is the reason.
func reason(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return context.Cause(ctx)
	}

	return err
}

func (u *Updater) get(ctx context.Context, address string, to io.Writer, maxBytes int64) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}

	request.Header.Set("User-Agent", "lgta")

	response, err := u.client.Do(request)
	if err != nil {
		return err
	}

	defer func() { _ = response.Body.Close() }()

	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return errors.New("there is no such file, or no release yet")
	default:
		return fmt.Errorf("the server answered with status %d", response.StatusCode)
	}

	written, err := io.Copy(to, io.LimitReader(response.Body, maxBytes+1))
	if err != nil {
		return err
	}

	if written > maxBytes {
		return fmt.Errorf("the file is larger than %d bytes", maxBytes)
	}

	return nil
}
