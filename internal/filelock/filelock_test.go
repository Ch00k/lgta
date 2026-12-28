package filelock

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestLock takes the lock on a file and on a directory twice. The second one waits, says so once, and gets the lock when
// the first gives it up.
func TestLock(t *testing.T) {
	dir := t.TempDir()

	for name, path := range map[string]string{"file": filepath.Join(dir, "lock"), "directory": dir} {
		t.Run(name, func(t *testing.T) { lockTwice(t, path) })
	}
}

func lockTwice(t *testing.T, path string) {
	t.Helper()

	unlock, err := Lock(t.Context(), path, func() { t.Error("waited for a free lock") })
	if err != nil {
		t.Fatal(err)
	}

	waits := 0

	unlockSecond, err := Lock(t.Context(), path, func() {
		waits++

		time.AfterFunc(2*poll, unlock)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unlockSecond()

	if waits != 1 {
		t.Errorf("said %d times that it waits, want 1", waits)
	}
}

// TestLockCancelled stops waiting for a lock that somebody else keeps.
func TestLockCancelled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")

	unlock, err := Lock(t.Context(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	ctx, cancel := context.WithCancel(t.Context())

	if _, err := Lock(ctx, path, cancel); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want that the wait was cancelled", err)
	}
}

// TestLockWithoutDirectory reports a lock file that cannot be created.
func TestLockWithoutDirectory(t *testing.T) {
	if _, err := Lock(t.Context(), filepath.Join(t.TempDir(), "missing", "lock"), nil); err == nil {
		t.Error("got no error")
	}
}

// TestHeld asks about a lock that is missing, held and given up.
func TestHeld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")

	check := func(want bool) {
		t.Helper()

		if held, err := Held(path); err != nil || held != want {
			t.Errorf("got %v and %v, want %v", held, err, want)
		}
	}

	check(false)

	unlock, err := Lock(t.Context(), path, nil)
	if err != nil {
		t.Fatal(err)
	}

	check(true)
	unlock()
	check(false)
}

// TestGivenUpDuringFork checks that a lock is free as soon as it is given up. A program that is being started at that
// moment has a copy of the open file for a short time, and must not keep the lock with it.
func TestGivenUpDuringFork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	ctx, cancel := context.WithCancel(t.Context())

	var starts sync.WaitGroup
	for range 4 {
		starts.Go(func() {
			for ctx.Err() == nil {
				_ = exec.CommandContext(ctx, "true").Run()
			}
		})
	}

	for range 2000 {
		unlock, err := Lock(ctx, path, func() { t.Error("waited for a lock that was given up") })
		if err != nil {
			t.Fatal(err)
		}

		unlock()

		if held, err := Held(path); err != nil || held {
			t.Errorf("got %v and %v for a lock that was given up", held, err)
		}
	}

	cancel()
	starts.Wait()
}
