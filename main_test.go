package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/update/releasetest"
)

// build returns an lgta of this version that takes its updates from the server.
func build(t *testing.T, server *releasetest.Server, version string) []byte {
	t.Helper()

	out := filepath.Join(t.TempDir(), "lgta")

	cmd := exec.CommandContext(t.Context(), "go", "build", "-ldflags", server.Flags(version), "-o", out, ".")
	if text, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, text)
	}

	program, err := os.ReadFile(out) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}

	return program
}

// TestUpdate has the built program replace itself with a release from a local server. It is started through a symbolic
// link, with a home directory that has lgta's skill of another version for Claude Code, and none for Codex.
func TestUpdate(t *testing.T) {
	server := releasetest.New(t)
	home, bin, links := t.TempDir(), t.TempDir(), t.TempDir()
	path, link := filepath.Join(bin, "lgta"), filepath.Join(links, "lgta")
	skill := filepath.Join(home, ".claude", "skills", "lgta", "SKILL.md")

	lgta := func(wantCode int, args ...string) (stdout, stderr string) {
		t.Helper()

		var out, errOut bytes.Buffer

		cmd := exec.CommandContext(t.Context(), link, args...)
		cmd.Env = []string{"HOME=" + home, "PATH=" + t.TempDir()}
		cmd.Stdout, cmd.Stderr = &out, &errOut

		err := cmd.Run()
		if err != nil && !errors.As(err, new(*exec.ExitError)) {
			t.Fatal(err)
		}

		if code := cmd.ProcessState.ExitCode(); code != wantCode {
			t.Errorf("%q: got exit code %d, want %d", args, code, wantCode)
		}

		return out.String(), errOut.String()
	}

	check := func(got, want string) {
		t.Helper()

		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}

	first, second := build(t, server, "v0.1.0"), build(t, server, "v0.2.0")

	for name, content := range map[string][]byte{
		path:                                  first,
		filepath.Join(home, ".codex", "file"): nil,
		skill:                                 []byte("---\nmetadata:\n  written-by: lgta skill install, once\n---\n"),
	} {
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(name, content, 0o755); err != nil { //nolint:gosec // one of them has to run
			t.Fatal(err)
		}
	}

	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}

	// On macOS, every temporary directory is behind a link.
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}

	server.Publish("v0.1.0", first)

	stdout, stderr := lgta(0, "update")
	check(stdout, "lgta v0.1.0 is up to date.\n")
	check(stderr, "")

	server.Publish("v0.2.0", second)
	server.Handle("/latest/download/checksums.txt.sig", releasetest.Bytes(make([]byte, 64)))

	stdout, stderr = lgta(1, "update")
	check(stdout, "")

	if !strings.HasPrefix(stderr, "Error: the signature of the newest release is wrong") {
		t.Errorf("got %q", stderr)
	}

	stdout, _ = lgta(0, "version")
	check(stdout, "lgta v0.1.0\n")

	server.Publish("v0.2.0", second)

	stdout, stderr = lgta(0, "update")
	check(
		stdout,
		"Updated lgta from v0.1.0 to v0.2.0: "+realPath+"\nUpdated the skill for Claude Code: "+skill+"\n",
	)
	check(stderr, "Downloading lgta v0.2.0.\n")

	stdout, _ = lgta(0, "version")
	check(stdout, "lgta v0.2.0\n")

	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link is gone: %v, %v", info, err)
	}

	installed, err := os.ReadFile(skill) //nolint:gosec // the test's own file
	if err != nil || !bytes.Contains(installed, []byte("# Reviews")) {
		t.Errorf("the skill is not that of the release: %v", err)
	}

	if _, err := os.Stat(filepath.Join(home, ".agents")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the skill was installed where it was not before: %v", err)
	}
}
