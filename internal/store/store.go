// Package store keeps what the forges do not know: every review of this machine with what it cost. Several processes can use it at the same time.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // the driver

	"github.com/Ch00k/lgta/internal/filelock"
)

// file is the name of the database in the data directory.
const file = "lgta.db"

// schema has the tables of a new database. An earlier one gets them from steps.
//
//go:embed schema.sql
var schema string

// Store is the open database.
type Store struct {
	db *sql.DB
	// running is the directory with a locked file for each review that runs.
	running string
}

// Open opens the database in the data directory, and creates both if they are not there. It upgrades the database of an
// earlier lgta.
func Open(ctx context.Context, dir string) (*Store, error) {
	return openWith(ctx, dir, schema, steps)
}

// openWith is Open with this schema and these steps.
func openWith(ctx context.Context, dir, schema string, steps []string) (*Store, error) {
	running := filepath.Join(dir, "running")
	if err := os.MkdirAll(running, 0o700); err != nil { //nolint:gosec // the user chooses the directory
		return nil, fmt.Errorf("creating the data directory: %w", err)
	}

	// SQLite does not wait for others while it turns on the write-ahead log, so processes that open a database for the
	// first time take turns.
	unlock, err := filelock.Lock(ctx, filepath.Join(dir, "lgta.lock"), nil)
	if err != nil {
		return nil, err
	}
	defer unlock()

	path := filepath.Join(dir, file)
	if err := createPrivate(path); err != nil {
		return nil, fmt.Errorf("creating the database: %w", err)
	}

	// Waiting for other processes comes first, because the other settings can need that already. A transaction takes the
	// write lock when it starts: one that takes it later fails at once when somebody else has written meanwhile.
	address := url.URL{Scheme: "file", Path: path, RawQuery: url.Values{
		"_pragma": {"busy_timeout(10000)", "journal_mode(WAL)", "foreign_keys(1)"},
		"_txlock": {"immediate"},
	}.Encode()}

	db, err := sql.Open("sqlite", address.String())
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}

	// The goroutines of a process take turns here and not in SQLite.
	db.SetMaxOpenConns(1)

	s := &Store{db: db, running: running}
	if err := s.prepare(ctx, path, schema, steps); err != nil {
		return nil, errors.Join(err, db.Close())
	}

	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// createPrivate creates a file that only the user can read. SQLite gives its other files the same permissions. A file
// that exists is not opened, because closing it again would release the locks that SQLite has on it in this process.
func createPrivate(path string) error {
	created, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // in the data directory
	if errors.Is(err, fs.ErrExist) {
		return nil
	}

	if err != nil {
		return err
	}

	return created.Close()
}

// prepare creates the tables in an empty database and upgrades an earlier one, each step in its own transaction. Every
// transaction reads the version again, because another process can have upgraded the database meanwhile.
func (s *Store) prepare(ctx context.Context, path, schema string, steps []string) error {
	newest := oldestVersion + len(steps)

	for version := 0; version != newest; {
		err := s.transact(ctx, "opening "+path, func(tx *sql.Tx) error {
			if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
				return err
			}

			switch {
			case version == newest:
				return nil
			case version == 0:
				version = newest
				return apply(ctx, tx, schema, version)
			case version > newest:
				return errors.New("it belongs to a newer version of lgta; run \"lgta update\"")
			case version < oldestVersion:
				return errors.New("it belongs to another version of lgta; stop lgta and delete this file, and " +
					"those next to it that end in -wal and -shm, to start with an empty history")
			}

			step := steps[version-oldestVersion]
			version++

			if err := apply(ctx, tx, step, version); err != nil {
				return fmt.Errorf("upgrading it to version %d: %w", version, err)
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// apply runs SQL that brings the database to a version. The line break ends a comment at the end of the SQL.
func apply(ctx context.Context, tx *sql.Tx, statements string, version int) error {
	_, err := tx.ExecContext(ctx, fmt.Sprintf("%s\n; PRAGMA user_version = %d", statements, version))
	return err
}

// transact lets do change the database in one step, or not at all when it fails. The errors start with what is done.
func (s *Store) transact(ctx context.Context, doing string, do func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", doing, err)
	}

	defer func() { _ = tx.Rollback() }() // without effect after the commit

	if err := do(tx); err != nil {
		return fmt.Errorf("%s: %w", doing, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: %w", doing, err)
	}

	return nil
}

// moment reads a time, which can be null.
type moment struct {
	time *time.Time
}

// Scan implements sql.Scanner.
func (m moment) Scan(value any) error {
	if milliseconds, ok := value.(int64); ok {
		*m.time = time.UnixMilli(milliseconds)
	}

	return nil
}
