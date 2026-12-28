package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Claim is a pending commit status that this machine wrote for a review.
type Claim struct {
	ChangeURL string
	Head      string // the commit that has the status
	// StatusID is the newest status known to be of this machine, or 0. While Made is set, there can be a newer one.
	StatusID int64
	// Made is when a status was sent whose ID is not known, or when a review began that could not be posted. Otherwise it is
	// zero.
	Made time.Time
}

// SaveClaim saves a claim in place of the last one for the same change.
func (s *Store) SaveClaim(ctx context.Context, claim Claim) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO claims (change_url, head, status_id, made) VALUES (?, ?, ?, ?)
		ON CONFLICT (change_url) DO UPDATE SET
			head = excluded.head, status_id = excluded.status_id, made = excluded.made`,
		claim.ChangeURL, claim.Head, claim.StatusID, claim.Made.UnixMilli())
	if err != nil {
		return fmt.Errorf("saving the claim of a review: %w", err)
	}

	return nil
}

// Claim returns the claim for a change that no review has ended, or an empty one.
func (s *Store) Claim(ctx context.Context, changeURL string) (Claim, error) {
	claim := Claim{ChangeURL: changeURL}

	err := s.db.QueryRowContext(ctx, "SELECT head, status_id, made FROM claims WHERE change_url = ?", changeURL).
		Scan(&claim.Head, &claim.StatusID, moment{&claim.Made})

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Claim{}, nil
	case err != nil:
		return Claim{}, fmt.Errorf("reading the claim of a review: %w", err)
	}

	return claim, nil
}

// EndClaim forgets the claim for a change.
func (s *Store) EndClaim(ctx context.Context, changeURL string) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM claims WHERE change_url = ?", changeURL); err != nil {
		return fmt.Errorf("removing the claim of a review: %w", err)
	}

	return nil
}
