// Package coordinate reviews one change from its control lines to its commit status, and waits for the review of a
// change. Any number of lgta processes can do that for the same change, on one machine or several, and one of them
// reviews it.
package coordinate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/Ch00k/lgta/internal/filelock"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gitrepo"
	"github.com/Ch00k/lgta/internal/review"
)

const (
	// staleAfter is the age at which nobody works on a pending status any more. A review with several parts can take more
	// than an hour.
	staleAfter = 3 * time.Hour
	// maxTrouble is how long the forge can fail before lgta stops waiting for a review of somebody else.
	maxTrouble = 5 * time.Minute
	// limitPause is how long lgta sends nothing when the forge wants fewer requests and does not say until when.
	limitPause = time.Minute
	// maxPostingWait is how long a finished review waits for a limit of the forge. The limits of GitHub reset every hour.
	maxPostingWait = time.Hour
)

// PostingError says that a finished review is not on the change, or not all of it.
type PostingError struct {
	Err error
}

func (e *PostingError) Error() string { return e.Err.Error() }
func (e *PostingError) Unwrap() error { return e.Err }

// IsInterrupted reports whether something failed because the user stopped it. Posting goes on after Ctrl-C, so when it
// fails, the user has to know.
func IsInterrupted(ctx context.Context, err error) bool {
	failedPosting := errors.As(err, new(*PostingError)) && !errors.Is(err, context.Canceled)

	return err != nil && ctx.Err() != nil && !failedPosting
}

// IsAttempt reports whether a review counts as one, although it can have failed. What stops it before an agent has run says
// nothing about the change and can be over soon, unless the change is too large.
func IsAttempt(err error, ran bool) bool { return ran || errors.Is(err, gitrepo.ErrTooLarge) }

// lockPath returns the file that is locked while this machine reviews a change.
func lockPath(dataDir, changeURL string) string {
	name := sha256.Sum256([]byte(changeURL))

	return filepath.Join(dataDir, "changes", hex.EncodeToString(name[:16])+".lock")
}

// lock waits until no other process of this machine reviews the change. It reports whether it had to wait.
func lock(ctx context.Context, dataDir, changeURL string, waiting func()) (unlock func(), waited bool, err error) {
	path := lockPath(dataDir, changeURL)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false, fmt.Errorf("creating the data directory: %w", err)
	}

	unlock, err = filelock.Lock(ctx, path, func() {
		waited = true

		waiting()
	})

	return unlock, waited, err
}

func log(progress io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintln(progress, review.Printable(fmt.Sprintf(format, args...)))
}

// isRunning reports whether the status is that of a review that somebody works on.
func isRunning(status forge.Status) bool {
	return status.State == forge.StatusPending && time.Since(status.At) < staleAfter
}

// sleep waits for some time, or until ctx is cancelled.
func sleep(ctx context.Context, duration time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(duration):
		return nil
	}
}

// trouble is a series of failed requests to a forge.
type trouble struct {
	since time.Time // zero while the forge answers
	// until is when the forge wants requests again, or zero when it does not limit them.
	until time.Time
}

// pause returns how long to wait before the next request, which is at least the usual time.
func (t *trouble) pause(usual time.Duration) time.Duration { return max(usual, time.Until(t.until)) }

// bear returns nil for an error that can pass by itself, until that takes too long. A limit on requests always passes.
func (t *trouble) bear(ctx context.Context, progress io.Writer, err error) error {
	var limited *forge.RateLimitError

	switch {
	case err == nil:
		*t = trouble{}
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, forge.ErrNotFound), errors.As(err, new(*forge.PermissionError)):
		return err
	case errors.As(err, &limited):
		if t.until.IsZero() {
			log(progress, "Waiting until the forge takes requests again: %v", err)
		}

		// It has answered.
		t.since = time.Time{}

		t.until = limited.RetryAt
		if t.until.IsZero() {
			t.until = time.Now().Add(limitPause)
		}
	case t.since.IsZero():
		t.since = time.Now()

		log(progress, "Trying again, because the forge did not answer: %v", err)
	case time.Since(t.since) >= maxTrouble:
		return fmt.Errorf("the forge has not answered for %.0f minutes: %w", maxTrouble.Minutes(), err)
	}

	return nil
}
