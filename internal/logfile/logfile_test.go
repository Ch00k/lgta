package logfile

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func mustOpen(t *testing.T, dir string) *Log {
	t.Helper()

	log, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(log.Close)

	return log
}

func read(t *testing.T, path string) string {
	t.Helper()

	content, err := os.ReadFile(path) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}

	return string(content)
}

// TestLines checks that every line has all of its parts, and that nothing in it reaches the terminal as a command.
func TestLines(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new", "lgta")
	log := mustOpen(t, dir)

	_, _ = fmt.Fprintln(log, "Reviewing 2 files")

	log.SetSubject("a/b#1")
	log.Debug("claude: Read \x1b[2J{\"path\":\t\"x\"}\u202e")
	log.Error("first\n\nsecond\r\n")

	const at = `\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3} `

	want := regexp.MustCompile(
		"^" + at + "INFO  -  Reviewing 2 files\n" + at + `DEBUG a/b#1  claude: Read \[2J\{"path": "x"\}` +
			"\n" + at + "ERROR a/b#1  first\n" + at + "ERROR a/b#1  second\n$",
	)
	if got := read(t, Path(dir)); !want.MatchString(got) {
		t.Errorf("got\n%q", got)
	}

	if info, err := os.Stat(Path(dir)); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("got %v and error %v", info, err)
	}

	var none *Log

	none.SetSubject("x")
	none.Info("x")
	none.Close()
}

// TestSharedLog checks that the lines of reviews that run at the same time stay whole.
func TestSharedLog(t *testing.T) {
	dir := t.TempDir()

	var writing sync.WaitGroup

	for number := range 4 {
		log := mustOpen(t, dir)
		log.SetSubject(fmt.Sprintf("a/b#%d", number))
		writing.Go(func() {
			for range 200 {
				log.Info(strings.Repeat("x", 300))
			}
		})
	}

	writing.Wait()

	lines := strings.Split(strings.TrimSpace(read(t, Path(dir))), "\n")
	whole := regexp.MustCompile(`^\S+ \S+ INFO  a/b#\d  x{300}$`)

	if len(lines) != 800 {
		t.Errorf("got %d lines", len(lines))
	}

	for _, line := range lines {
		if !whole.MatchString(line) {
			t.Fatalf("got the line %q", line)
		}
	}
}

// TestPutAside checks that a large log makes room for a new one, and that a review that writes to it goes on.
func TestPutAside(t *testing.T) {
	dir := t.TempDir()
	first := mustOpen(t, dir)

	if err := os.Truncate(Path(dir), maxSize); err != nil {
		t.Fatal(err)
	}

	second := mustOpen(t, dir)

	first.Info("old")
	second.Info("new")
	mustOpen(t, dir).Info("newer")

	if got := read(t, Path(dir)); strings.Count(got, "\n") != 2 || !strings.Contains(got, "newer") {
		t.Errorf("got\n%s", got)
	}

	if got := read(t, Path(dir)+".1"); !strings.HasSuffix(got, "old\n") {
		t.Error("the review that was running lost its log")
	}
}
