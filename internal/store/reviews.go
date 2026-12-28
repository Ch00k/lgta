package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/Ch00k/lgta/internal/filelock"
	"github.com/Ch00k/lgta/internal/forge"
)

// Outcome is how a review ended.
type Outcome string

// The outcomes.
const (
	OutcomeRunning     Outcome = "running"
	OutcomeDone        Outcome = "done"
	OutcomeFailed      Outcome = "failed"
	OutcomeUnavailable Outcome = "unavailable" // the vendor of a model has an outage, rejects the login, or has reached a limit
	OutcomeInterrupted Outcome = "interrupted" // by the user
	OutcomeCrashed     Outcome = "crashed"     // the process ended before the review did
)

// Review is one review of this machine.
type Review struct {
	ID       int64
	DryRun   bool
	Started  time.Time
	Finished time.Time // zero while it runs, and after a crash
	Ending
}

// Ending is what is known of a review once it has ended.
type Ending struct {
	Outcome   Outcome
	Head      string // the reviewed revision
	MergeBase string // the commit that it was compared with
	Round     int
	Result    string         // what it found, in a few words
	Error     string         // why it failed
	ReviewURL string         // empty unless it was posted
	Report    jsontext.Value // empty when it failed without one
}

// Size is how many lines a change adds and removes, and how many the patches that the reviewers get do. In a review of what
// is new, these start from the last review, except for files where it is not clear what is new. So they are not a part of
// the first two. Files that are left out do not count.
type Size struct {
	Added, Removed                 int
	ReviewedAdded, ReviewedRemoved int
}

// Recording is a review that runs. Other processes can tell that it does until it is finished or its process ends.
type Recording struct {
	store  *Store
	id     int64
	lock   string // the path of the locked file
	unlock func()
}

// Begin saves that this version of lgta starts a review with the profile of this name. The change is nil without a pull
// request.
func (s *Store) Begin(
	ctx context.Context,
	version, profile string,
	change *forge.Change,
	dryRun bool,
) (*Recording, error) {
	name := rand.Text()
	r := &Recording{store: s, lock: filepath.Join(s.running, name)}

	var err error

	// The lock comes first, because a review without one counts as crashed.
	r.unlock, err = filelock.Lock(ctx, r.lock, nil)
	// The name of the file is random, so it says nothing to the user.
	if problem, ok := errors.AsType[*fs.PathError](err); ok {
		return nil, fmt.Errorf("creating a file in %s, which has to be writable: %w", s.running, problem.Err)
	}

	if err != nil {
		return nil, err
	}

	err = s.transact(ctx, "saving the start of the review", func(tx *sql.Tx) error {
		var (
			changeID *int64
			head     string
		)

		if change != nil {
			id, err := saveChange(ctx, tx, *change)
			if err != nil {
				return err
			}

			changeID, head = &id, change.HeadSHA
		}

		return tx.QueryRowContext(ctx, `
			INSERT INTO reviews (lgta_version, config, change_id, dry_run, head, started, outcome, lock)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			RETURNING id`,
			version, profile, changeID, dryRun, head, time.Now().UnixMilli(), OutcomeRunning, name).Scan(&r.id)
	})
	if err != nil {
		return nil, errors.Join(err, r.release())
	}

	return r, nil
}

// SaveSize saves how large the change is.
func (r *Recording) SaveSize(ctx context.Context, size Size) error {
	_, err := r.store.db.ExecContext(ctx, `
		UPDATE reviews SET
			lines_added = ?, lines_removed = ?, reviewed_lines_added = ?, reviewed_lines_removed = ?
		WHERE id = ?`,
		size.Added, size.Removed, size.ReviewedAdded, size.ReviewedRemoved, r.id)
	if err != nil {
		return fmt.Errorf("saving the size of the change: %w", err)
	}

	return nil
}

// Finish saves how the review ended. An ending without a head keeps the one with which the review began.
func (r *Recording) Finish(ctx context.Context, ending Ending) error {
	_, err := r.store.db.ExecContext(ctx, `
		UPDATE reviews SET
			finished = ?, outcome = ?, head = coalesce(nullif(?, ''), head), merge_base = ?, round = ?, result = ?,
			error = ?, review_url = ?, report = ?
		WHERE id = ?`,
		time.Now().UnixMilli(), ending.Outcome, ending.Head, ending.MergeBase, ending.Round, ending.Result,
		ending.Error, ending.ReviewURL, string(ending.Report), r.id)
	if err != nil {
		err = fmt.Errorf("saving the review: %w", err)
	}

	return errors.Join(err, r.release())
}

// Discard forgets a review that ended before any agent ran.
func (r *Recording) Discard(ctx context.Context) error {
	_, err := r.store.db.ExecContext(ctx, "DELETE FROM reviews WHERE id = ?", r.id)
	if err != nil {
		err = fmt.Errorf("removing a review that did not start: %w", err)
	}

	return errors.Join(err, r.release())
}

func (r *Recording) release() error {
	err := os.Remove(r.lock)
	r.unlock()

	return err
}

// findCrashed marks the reviews whose process ended before they did.
func (s *Store) findCrashed(ctx context.Context) error {
	const doing = "looking for reviews that crashed"

	rows, err := s.db.QueryContext(ctx, "SELECT lock FROM reviews WHERE outcome = ?", OutcomeRunning)
	if err != nil {
		return fmt.Errorf("%s: %w", doing, err)
	}

	var names []string

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("%s: %w", doing, errors.Join(err, rows.Close()))
		}

		names = append(names, name)
	}

	// This also closes the rows, which gives the connection back.
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("%s: %w", doing, err)
	}

	for _, name := range names {
		lock := filepath.Join(s.running, name)

		held, err := filelock.Held(lock)
		if err != nil {
			return fmt.Errorf("%s: %w", doing, err)
		}

		if held {
			continue
		}

		// A review that has finished meanwhile is not running any more, so it keeps its outcome. If it was discarded, a new
		// one can have its ID, but not its lock.
		if _, err := s.db.ExecContext(ctx, "UPDATE reviews SET outcome = ? WHERE lock = ? AND outcome = ?",
			OutcomeCrashed, name, OutcomeRunning); err != nil {
			return fmt.Errorf("%s: %w", doing, err)
		}

		if err := os.Remove(lock); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s: %w", doing, err)
		}
	}

	return nil
}

// reviewColumns are what scannedReview reads. The table of the reviews is called r.
const reviewColumns = `r.id, r.dry_run, r.started, r.finished, r.outcome, r.head, r.merge_base, r.round, r.result, r.error,
	r.review_url`

// scannedReview reads the columns of a review, which are all null when there is none.
type scannedReview struct {
	id, round                                                  sql.Null[int64]
	dryRun                                                     sql.Null[bool]
	started, finished                                          time.Time
	outcome, head, mergeBase, result, problem, address, report sql.Null[string]
}

func (r *scannedReview) targets() []any {
	return []any{
		&r.id, &r.dryRun,
		moment{&r.started},
		moment{&r.finished},
		&r.outcome, &r.head, &r.mergeBase, &r.round,
		&r.result, &r.problem, &r.address,
	}
}

func (r *scannedReview) review() *Review {
	return &Review{
		ID: r.id.V, DryRun: r.dryRun.V, Started: r.started, Finished: r.finished,
		Ending: Ending{
			Outcome: Outcome(r.outcome.V), Head: r.head.V, MergeBase: r.mergeBase.V, Round: int(r.round.V),
			Result: r.result.V, Error: r.problem.V, ReviewURL: r.address.V, Report: jsontext.Value(r.report.V),
		},
	}
}

// LatestReview returns the latest review of a change that is not running any more, or nil.
func (s *Store) LatestReview(ctx context.Context, changeURL string) (*Review, error) {
	return s.latest(ctx, changeURL, "r.outcome <> ?", OutcomeRunning)
}

// RunningReview returns the review of a change that runs on this machine, or nil.
func (s *Store) RunningReview(ctx context.Context, changeURL string) (*Review, error) {
	return s.latest(ctx, changeURL, "r.outcome = ?", OutcomeRunning)
}

// PostedReview returns the review of a change that this machine posted at the address, or nil.
func (s *Store) PostedReview(ctx context.Context, changeURL, reviewURL string) (*Review, error) {
	return s.latest(ctx, changeURL, "r.review_url = ?", reviewURL)
}

// latest returns the latest review of a change for which a condition with one value holds.
func (s *Store) latest(ctx context.Context, changeURL, condition string, value any) (*Review, error) {
	if err := s.findCrashed(ctx); err != nil {
		return nil, err
	}

	var found scannedReview

	err := s.db.QueryRowContext(ctx, `
		SELECT `+reviewColumns+`, r.report
		FROM reviews r JOIN changes c ON c.id = r.change_id
		WHERE c.url = ? AND `+condition+`
		ORDER BY r.id DESC LIMIT 1`,
		changeURL, value).Scan(append(found.targets(), &found.report)...)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("reading the latest review: %w", err)
	}

	return found.review(), nil
}
