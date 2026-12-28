// Package filelock makes processes take turns.
package filelock

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"time"
)

// poll is how often a process that waits looks whether the lock is free.
const poll = 200 * time.Millisecond

// Lock waits until nobody else has the lock file, in this process or another, and returns a function that gives it up.
// The system does that too when the process ends. If it has to wait, it calls waiting once, which can be nil. The path of
// a directory locks that directory.
func Lock(ctx context.Context, path string, waiting func()) (unlock func(), err error) {
	file, err := open(path)
	if err != nil {
		return nil, err
	}

	for first := true; ; first = false {
		unlock, err := try(file)
		if unlock != nil {
			return unlock, nil
		}

		if err != nil {
			return nil, errors.Join(err, file.Close())
		}

		if first && waiting != nil {
			waiting()
		}

		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), file.Close())
		case <-time.After(poll):
		}
	}
}

func open(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the callers choose the path
	if errors.Is(err, syscall.EISDIR) {
		file, err = os.Open(path) //nolint:gosec // as above
	}

	if err != nil {
		return nil, fmt.Errorf("opening the lock file: %w", err)
	}

	return file, nil
}

// try locks an open file. It returns no function when somebody else has the lock.
func try(file *os.File) (unlock func(), err error) {
	for {
		switch err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); {
		case err == nil:
			return func() {
				release(file)
				_ = file.Close()
			}, nil
		case errors.Is(err, syscall.EWOULDBLOCK):
			return nil, nil
		case !errors.Is(err, syscall.EINTR):
			return nil, fmt.Errorf("locking %s: %w", file.Name(), err)
		}
	}
}

// Held reports whether somebody has the lock file, in this process or another.
func Held(path string) (bool, error) {
	file, err := os.Open(path) //nolint:gosec // the callers choose the path
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("opening the lock file: %w", err)
	}

	defer func() { _ = file.Close() }()

	// A shared lock, so that two who ask at the same time do not take each other for the holder.
	for {
		switch err := syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); {
		case err == nil:
			release(file)
			return false, nil
		case errors.Is(err, syscall.EWOULDBLOCK):
			return true, nil
		case !errors.Is(err, syscall.EINTR):
			return false, fmt.Errorf("locking %s: %w", path, err)
		}
	}
}

// release gives up the lock. Closing the file is not enough: a program that is being started at this moment has a copy of
// the open file, which would keep the lock.
func release(file *os.File) { _ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN) }
