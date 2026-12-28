package store

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"

	"github.com/Ch00k/lgta/internal/forge"
)

// KnownChange is a change that lgta has reviewed.
type KnownChange struct {
	URL    string
	Title  string
	State  forge.State // when lgta last read it from the forge
	Latest *Review     // without its report; nil when none is known on this machine
	Rounds int         // the round of the latest review that was posted
}

// saveChange adds the change or updates what is known of it, and returns its ID.
func saveChange(ctx context.Context, tx *sql.Tx, change forge.Change) (int64, error) {
	var id int64

	err := tx.QueryRowContext(ctx, `
		INSERT INTO changes (url, forge, repo, number, title, state) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (url) DO UPDATE SET
			forge = excluded.forge, repo = excluded.repo, number = excluded.number,
			title = excluded.title, state = excluded.state
		RETURNING id`,
		change.URL, change.Forge, change.Repo, change.Number, change.Title, change.State).Scan(&id)

	return id, err
}

// UpdateChange saves the title and the state of a change that the store knows. It ignores another one.
func (s *Store) UpdateChange(ctx context.Context, change forge.Change) error {
	_, err := s.db.ExecContext(ctx, "UPDATE changes SET title = ?, state = ? WHERE url = ?",
		change.Title, change.State, change.URL)
	if err != nil {
		return fmt.Errorf("saving the state of a change: %w", err)
	}

	return nil
}

// Changes returns every known change: open ones first, then by their latest review.
func (s *Store) Changes(ctx context.Context) (changes []KnownChange, err error) {
	if err := s.findCrashed(ctx); err != nil {
		return nil, err
	}

	const doing = "reading the changes"

	rows, err := s.db.QueryContext(ctx, `
		SELECT c.url, c.title, c.state,
			coalesce((SELECT round FROM reviews WHERE change_id = c.id AND review_url <> '' ORDER BY id DESC LIMIT 1), 0),
			`+reviewColumns+`
		FROM changes c LEFT JOIN reviews r ON r.id = (SELECT max(id) FROM reviews WHERE change_id = c.id)
		ORDER BY c.state <> ?, r.id DESC, c.id DESC`, forge.StateOpen)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", doing, err)
	}

	defer func() { err = cmp.Or(err, rows.Close()) }()

	for rows.Next() {
		var (
			change KnownChange
			latest scannedReview
		)

		if err := rows.Scan(append([]any{&change.URL, &change.Title, &change.State, &change.Rounds},
			latest.targets()...)...); err != nil {
			return nil, fmt.Errorf("%s: %w", doing, err)
		}

		if latest.id.Valid {
			change.Latest = latest.review()
		}

		changes = append(changes, change)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", doing, err)
	}

	return changes, nil
}
