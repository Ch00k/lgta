// Package gitrepo brings the code of a change onto the disk: it keeps clones, compares revisions and writes checkouts.
//
// The code under review is hostile. It is only ever read as objects of a bare repository that lgta created, with
// the configuration, hooks and attributes of the user and of the reviewed repository out of play.
package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	minGitMajor = 2
	minGitMinor = 43

	// maxOutput limits what is read into memory. A few small objects can describe a tree with billions of files.
	maxOutput = 128 << 20

	// timeLimit is for git commands whose time the code under review can drive up without end. Comparing a file with many
	// equal lines takes the square of their number, and a few small objects can describe billions of empty directories.
	timeLimit = 10 * time.Minute
)

// git runs git commands in one repository.
type git struct {
	options []string // before the command
	env     []string
	advice  string // what to do when a command fails unexpectedly; can be empty

	timeLimit time.Duration // for limitedOutput
}

// commandError is a git command that failed.
type commandError struct {
	command string
	message string // what git printed, or the error of starting it
	advice  string
	cause   error
}

func (e *commandError) Error() string {
	text := "git " + e.command + " failed: " + e.message
	if e.advice != "" {
		text += "; " + e.advice
	}

	return text
}

func (e *commandError) Unwrap() error { return e.cause }

// exitCode returns the exit code of the git command behind err, or -1.
func exitCode(err error) int {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}

	return -1
}

// isolatedGit returns a git for a bare repository of lgta's own. Nothing from the user's git setup reaches it.
func isolatedGit(dir, advice string) *git {
	return &git{
		options: []string{
			// Naming the repository keeps git from looking for another one further up when this one is damaged.
			"--git-dir=" + dir,
			"-c", "core.hooksPath=" + os.DevNull,
			// Without this, git reads the file "attributes" in the user's configuration directory.
			"-c", "core.attributesFile=" + os.DevNull,
			// Leaves letters outside ASCII readable in patches.
			"-c", "core.quotePath=false",
			"-c", "protocol.allow=never",
		},
		env:       isolatedEnv(dir),
		advice:    advice,
		timeLimit: timeLimit,
	}
}

// isolatedEnv is the environment of the process without what changes how git works. The home directory is replaced
// because of .netrc, whose password would go to the server in place of the token.
func isolatedEnv(home string) []string {
	// These say how to reach a server with a private certificate, and where git itself is installed.
	keep := []string{"GIT_SSL_CAINFO", "GIT_SSL_CAPATH", "GIT_EXEC_PATH"}

	env := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		if name == "HOME" || name == "XDG_CONFIG_HOME" || name == "SSH_ASKPASS" || name == "LC_ALL" {
			return true
		}

		return strings.HasPrefix(name, "GIT_") && !slices.Contains(keep, name)
	})

	return append(env,
		"HOME="+home,
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_LITERAL_PATHSPECS=1",
		"GIT_TERMINAL_PROMPT=0",
	)
}

// userGit returns a git for the user's own repository, with their configuration. It is only for commands that look up
// names, settings and the status.
func userGit(dir string) *git {
	// Git sets these for its hooks. They would make it use another repository than the one in dir.
	drop := []string{
		"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_PREFIX", "GIT_SHALLOW_FILE", "GIT_GRAFT_FILE",
	}

	env := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return name == "LC_ALL" || slices.Contains(drop, name)
	})

	// Without a protocol, a partial clone cannot fetch what it lacks.
	return &git{options: []string{"-C", dir}, env: append(env,
		"LC_ALL=C", "GIT_OPTIONAL_LOCKS=0", "GIT_ALLOW_PROTOCOL=")}
}

func (g *git) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", slices.Concat(g.options, args)...)
	cmd.Env = g.env
	// Git removes its lock files on SIGTERM, but not the packs that it is receiving, see removeLeftovers.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second

	return cmd
}

// ErrTooLarge is returned for code that would fill the memory or the disk, or keep git busy without end.
var ErrTooLarge = errors.New("the repository or the change is too large for a review")

// output runs a command and returns what it prints. The input can be nil.
func (g *git) output(ctx context.Context, input io.Reader, args ...string) ([]byte, error) {
	var stdout bytes.Buffer

	err := g.run(ctx, input, func(r io.Reader) error {
		_, err := stdout.ReadFrom(io.LimitReader(r, maxOutput+1))
		if err == nil && stdout.Len() > maxOutput {
			err = fmt.Errorf("git %s printed more than %d MiB: %w", args[0], maxOutput>>20, ErrTooLarge)
		}

		return err
	}, args...)

	return stdout.Bytes(), err
}

// limitedOutput is output for a command that the code under review can keep busy without end. It stops at the time limit.
func (g *git) limitedOutput(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, g.timeLimit,
		fmt.Errorf("it took longer than %v minutes: %w", g.timeLimit.Minutes(), ErrTooLarge))
	defer cancel()

	return g.output(ctx, nil, args...)
}

// line runs a command that prints one line and returns the line.
func (g *git) line(ctx context.Context, args ...string) (string, error) {
	out, err := g.output(ctx, nil, args...)
	return strings.TrimSuffix(string(out), "\n"), err
}

// run runs a command and passes its output to read while it runs. An error from read stops the command.
func (g *git) run(ctx context.Context, input io.Reader, read func(io.Reader) error, args ...string) error {
	if _, err := Version(); err != nil {
		return err
	}

	running, cancel := context.WithCancel(ctx)
	defer cancel()

	var stderr bytes.Buffer

	cmd := g.command(running, args...)
	cmd.Stdin = input
	cmd.Stderr = &stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("starting git: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting git: %w", err)
	}

	readErr := read(stdout)
	if readErr != nil {
		cancel()
	}

	err = cmd.Wait()

	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("git %s was stopped: %w", args[0], context.Cause(ctx))
	case err != nil && (readErr == nil || exitCode(err) > 0):
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}

		return &commandError{command: args[0], message: message, advice: g.advice, cause: err}
	default:
		return readErr
	}
}

var versionNumber = regexp.MustCompile(`^git version (\d+)\.(\d+)`)

// Version returns the version of git, such as "2.43.0". It fails when git is not there or too old.
var Version = sync.OnceValues(func() (string, error) {
	advice := fmt.Sprintf("install git %d.%d or later", minGitMajor, minGitMinor)

	out, err := exec.CommandContext(context.Background(), "git", "version").Output()
	if err != nil {
		return "", fmt.Errorf("running git: %w; %s", err, advice)
	}

	version := strings.TrimSpace(strings.TrimPrefix(string(out), "git version "))

	return version, versionProblem(string(out), advice)
})

func versionProblem(printed, advice string) error {
	parts := versionNumber.FindStringSubmatch(printed)
	if parts == nil {
		return fmt.Errorf("git reports the version as %q; %s", strings.TrimSpace(printed), advice)
	}

	major, _ := strconv.Atoi(parts[1])
	minor, _ := strconv.Atoi(parts[2])

	if major < minGitMajor || (major == minGitMajor && minor < minGitMinor) {
		return fmt.Errorf("git %d.%d is too old; %s", major, minor, advice)
	}

	return nil
}
