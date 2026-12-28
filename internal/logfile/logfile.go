// Package logfile writes the log of all reviews on this machine, to watch them and to find out what went wrong.
package logfile

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Ch00k/lgta/internal/filelock"
)

const (
	name = "lgta.log"
	// maxSize is when the log is put aside for a new one. Only one old log stays.
	maxSize = 10 << 20
)

// Log is the log as one review writes it. Several processes can write to the same file: each line is one write at its end.
// Its methods do nothing on a nil Log. They return no errors, because a review costs more than its log is worth.
type Log struct {
	file *os.File

	mutex   sync.Mutex
	subject string
}

// Path returns where the log in the directory is.
func Path(dir string) string { return filepath.Join(dir, name) }

// Open opens the log in the directory, which it creates if necessary. Only the user can read the log.
func Open(ctx context.Context, dir string) (*Log, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating the directory for the log: %w", err)
	}

	path := Path(dir)
	if err := putAside(ctx, path); err != nil {
		return nil, err
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // lgta's own directory
	if err != nil {
		return nil, fmt.Errorf("opening the log: %w", err)
	}

	return &Log{file: file, subject: "-"}, nil
}

// putAside renames a log that is too large. Whoever writes to it goes on doing that.
func putAside(ctx context.Context, path string) error {
	unlock, err := filelock.Lock(ctx, path+".lock", nil)
	if err != nil {
		return fmt.Errorf("opening the log: %w", err)
	}
	defer unlock()

	info, err := os.Stat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err == nil && info.Size() >= maxSize:
		err = os.Rename(path, path+".1")
	}

	if err != nil {
		return fmt.Errorf("putting the old log aside: %w", err)
	}

	return nil
}

// SetSubject sets what the next lines are about, such as "owner/name#1".
func (l *Log) SetSubject(subject string) {
	if l == nil {
		return
	}

	l.mutex.Lock()
	defer l.mutex.Unlock()

	l.subject = subject
}

// Debug logs a step of an agent.
func (l *Log) Debug(text string) { l.write("DEBUG", text) }

// Info logs how a review goes.
func (l *Log) Info(text string) { l.write("INFO", text) }

// Error logs why a review failed.
func (l *Log) Error(text string) { l.write("ERROR", text) }

// Write logs a message for the user.
func (l *Log) Write(message []byte) (int, error) {
	l.Info(string(message))
	return len(message), nil
}

// write gives every line of the text the time, the level and the subject, so that a search finds all of it.
func (l *Log) write(level, text string) {
	if l == nil {
		return
	}

	l.mutex.Lock()
	defer l.mutex.Unlock()

	now := time.Now().Format("2006-01-02 15:04:05.000")

	for line := range strings.Lines(text) {
		if line = printable(line); line != "" {
			_, _ = fmt.Fprintf(l.file, "%s %-5s %s  %s\n", now, level, printable(l.subject), line)
		}
	}
}

// printable removes what a terminal could obey, because the log quotes agents and the names in a change.
func printable(line string) string {
	return strings.TrimSpace(strings.Map(func(char rune) rune {
		switch {
		case char == '\t':
			return ' '
		case unicode.IsPrint(char):
			return char
		default:
			return -1
		}
	}, line))
}

// Close ends the log of this review.
func (l *Log) Close() {
	if l != nil {
		_ = l.file.Close()
	}
}
