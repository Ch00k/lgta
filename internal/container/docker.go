package container

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	// quickTimeout is for Docker commands that answer at once, unless Docker hangs.
	quickTimeout = time.Minute
	// closeDelay is how long to wait for the output of a Docker command that has ended or was killed.
	closeDelay = time.Second
	// stderrLimit is how much of the end of a command's error output is kept.
	stderrLimit = 64 << 10
)

// commandError is a failed Docker command, with what it printed.
type commandError struct {
	command string
	stderr  string
	err     error
}

func (e *commandError) Error() string {
	if e.stderr == "" {
		return fmt.Sprintf("docker %s: %v", e.command, e.err)
	}

	return fmt.Sprintf("docker %s: %s", e.command, e.stderr)
}

func (e *commandError) Unwrap() error { return e.err }

// docker runs a quick Docker command and returns its output. The variables are added to its environment.
func docker(ctx context.Context, variables []string, args ...string) (string, error) {
	limited, cancel := context.WithTimeout(ctx, quickTimeout)
	defer cancel()

	var (
		stdout bytes.Buffer
		stderr tailWriter
	)

	cmd := command(limited, args...)
	cmd.Env = append(os.Environ(), variables...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()

	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case limited.Err() != nil:
		return "", fmt.Errorf("docker %s did not answer within %s; restart Docker", args[0], quickTimeout)
	case err != nil:
		return "", &commandError{command: args[0], stderr: strings.TrimSpace(stderr.String()), err: err}
	}

	return strings.TrimSpace(stdout.String()), nil
}

// command prepares a Docker command in a process group of its own. A Ctrl-C in the terminal therefore reaches only
// lgta, which then stops and removes its containers itself.
func command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = closeDelay

	return cmd
}

// userMode is how the user ids in a container relate to those of the host.
type userMode int

const (
	sameUsers     userMode = iota
	rootlessUsers          // Docker runs without root: the container's root is the user who runs Docker
	remappedUsers          // userns-remap: every user is one that owns nothing on the host
)

// checkDocker makes sure that Docker can be used.
func checkDocker(ctx context.Context) (userMode, error) {
	options, err := docker(ctx, nil, "info", "--format", "{{json .SecurityOptions}}")

	var failed *commandError

	switch {
	case errors.Is(err, exec.ErrNotFound):
		return 0, errors.New("the agents run in Docker containers, but Docker is not installed; " +
			"get it from https://docs.docker.com/get-docker/")
	case errors.As(err, &failed):
		return 0, explainInfo(failed)
	case err != nil:
		return 0, err
	case strings.Contains(options, "name=selinux"):
		// The mounts have no SELinux label, so an agent would find nothing in them and report no findings.
		return 0, errors.New("the containers cannot read the files of a review, because Docker runs with SELinux " +
			`support; use rootless Docker, or start the Docker daemon without "selinux-enabled", which takes the ` +
			"protection of SELinux from all your containers")
	case strings.Contains(options, "name=rootless"):
		return rootlessUsers, nil
	case strings.Contains(options, "name=userns"):
		return remappedUsers, nil
	default:
		return sameUsers, nil
	}
}

func explainInfo(failed *commandError) error {
	message := strings.ToLower(failed.stderr)

	switch {
	case strings.Contains(message, "permission denied"):
		return fmt.Errorf("your user may not use Docker; on Linux, add it to the docker group with "+
			`"sudo usermod -aG docker $USER" and log in again (%w)`, failed)
	case strings.Contains(message, "cannot connect"), strings.Contains(message, "failed to connect"),
		strings.Contains(message, "daemon running"):
		return fmt.Errorf("the agents run in Docker containers, but Docker is not running; start Docker Desktop, "+
			`or on Linux run "sudo systemctl start docker" (%w)`, failed)
	default:
		return fmt.Errorf(
			`the agents run in Docker containers, but Docker does not work; run "docker info" to see why (%w)`,
			failed,
		)
	}
}

// tailWriter keeps the end of what is written to it.
type tailWriter struct {
	data []byte
}

func (w *tailWriter) Write(data []byte) (int, error) {
	w.data = append(w.data, data...)
	if len(w.data) > stderrLimit {
		w.data = append(w.data[:0], w.data[len(w.data)-stderrLimit:]...)
	}

	return len(data), nil
}

func (w *tailWriter) String() string {
	return strings.ToValidUTF8(string(w.data), "")
}
