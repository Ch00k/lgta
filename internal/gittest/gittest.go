// Package gittest makes git repositories for tests, with a git that nothing on the machine has set up.
package gittest

import (
	"io"
	"net/http"
	"net/http/cgi" //nolint:gosec // the hole in it was closed in Go 1.6.3
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// environment is the setup of git for the repository in dir. No configuration outside it counts.
func environment(dir string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=Ada", "GIT_AUTHOR_EMAIL=ada@example.com",
		"GIT_COMMITTER_NAME=Ada", "GIT_COMMITTER_EMAIL=ada@example.com",
		"GIT_ALLOW_PROTOCOL=file",
	}
}

// Run runs git in dir and returns what it prints.
func Run(t *testing.T, dir, input string, args ...string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Stdin = strings.NewReader(input)
	cmd.Env = environment(dir)

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	return strings.TrimSpace(string(out))
}

// New creates a repository with an empty branch main and returns its directory, which is called "repo".
func New(t *testing.T) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	Run(t, dir, "", "init", "--quiet", "--initial-branch=main")

	return dir
}

// Commit replaces everything in the working directory with these files, commits that and returns the ID of the commit.
func Commit(t *testing.T, dir, message string, files map[string]string) string {
	t.Helper()

	Run(t, dir, "", "rm", "-r", "--quiet", "--ignore-unmatch", ".")

	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	Run(t, dir, "", "add", "--all")
	Run(t, dir, "", "commit", "--quiet", "--message", message)

	return Run(t, dir, "", "rev-parse", "HEAD")
}

// Handler serves the repository in dir with git's own server program, below "/<name of dir>/.git".
func Handler(t *testing.T, dir string) http.Handler {
	t.Helper()

	return &cgi.Handler{
		Path:   filepath.Join(Run(t, dir, "", "--exec-path"), "git-http-backend"),
		Env:    append(environment(dir), "GIT_PROJECT_ROOT="+filepath.Dir(dir), "GIT_HTTP_EXPORT_ALL=1"),
		Stderr: io.Discard, // the server's side of the errors that tests cause
	}
}
