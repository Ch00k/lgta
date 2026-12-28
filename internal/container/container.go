// Package container runs agents in disposable Docker containers, from an image that it builds on this machine.
package container

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultMemory = "4g"
	maxProcesses  = "512"
	tmpfsOptions  = "rw,nosuid,nodev,noexec,mode=1777,size=512m"

	// maxLine is the longest line of output, far above what an agent prints. The output is kept in memory until the line
	// ends, so a command that never ends it would use up the memory of the host.
	maxLine = 64 << 20

	// interruptGrace is how long an interrupted command gets to report what it used so far.
	interruptGrace = 10 * time.Second
	// maxLifetime ends a container whose task has no time limit.
	maxLifetime = 24 * time.Hour

	// removalTimeout is how long to wait for containers that Docker is already removing.
	removalTimeout = 20 * time.Second

	// exitKilled is the exit code of a command that got SIGKILL, as the kernel sends when memory runs out.
	exitKilled = 137

	nobody = "65534:65534"

	// removed takes the place of a secret in a text.
	removed = "[removed]"
)

// Runner runs tasks in containers. Several tasks can run at the same time.
type Runner struct {
	cacheDir       string
	progress       io.Writer
	memory         string
	removalTimeout time.Duration
	refused        refusals
}

// New returns a Runner that keeps its lock file in cacheDir and tells the user on progress about slow steps. Tasks that
// run at the same time all write to progress, so it has to allow that, as os.Stderr does.
func New(cacheDir string, progress io.Writer) *Runner {
	return &Runner{
		cacheDir:       cacheDir,
		progress:       progress,
		memory:         defaultMemory,
		removalTimeout: removalTimeout,
	}
}

// Report tells the user something on progress.
func (r *Runner) Report(format string, args ...any) {
	_, _ = fmt.Fprintf(r.progress, format+"\n", args...)
}

// Task is one command to run in a container of its own.
type Task struct {
	Command []string
	Stdin   string
	// HoldStdin keeps stdin open after the text, for a command that stops once it closes. Such a task ends when the
	// command does, or when Output returns an error.
	HoldStdin bool
	// Input is what follows on a stdin that is held open, for a command that asks something while it runs. It can be nil.
	// Run does not wait until it ends, so the caller has to close it.
	Input   io.Reader
	Dir     string // the working directory inside the container
	Mounts  []Mount
	Env     map[string]string // settings that anyone may see
	Secrets map[string]string // like Env, for credentials: their values stay out of arguments, output and errors
	// Hidden returns other texts to keep out of output and errors, such as credentials in a mounted file. It is called
	// for every line, because the command can change them. It can be nil.
	Hidden func() []string
	// Hosts are the servers that the command can reach, on port 443, through the proxy in its environment. Without any it
	// has no network at all.
	Hosts []string
	// Mark is a label for the container, with which RemoveMarked finds it. It can be empty.
	Mark string
	// Output gets every line that the command prints, without the line break. An error interrupts the command. Output
	// still gets the lines that follow, and Run returns the first error.
	Output func(line []byte) error
}

// Mount makes a directory of the host readable in the container.
type Mount struct {
	Source string // an absolute path on the host
	Target string
	// Writable lets the container change the directory, without a limit on the size. What it leaves there is as
	// untrusted as its output.
	Writable bool
}

// ExitError says that the command itself failed.
type ExitError struct {
	Code        int    // -1 when the docker command was killed
	OutOfMemory bool   // the kernel killed the command because the container had no memory left
	Stderr      string // the end of what the command printed there
}

func (e *ExitError) Error() string {
	if e.OutOfMemory {
		return "the container ran out of memory; if Docker runs in a virtual machine, such as Docker Desktop, " +
			"give it more memory in its settings"
	}

	if e.Stderr == "" {
		return fmt.Sprintf("the command in the container failed with exit code %d", e.Code)
	}

	return fmt.Sprintf("the command in the container failed with exit code %d: %s", e.Code, e.Stderr)
}

// Run runs the task and removes its container, whatever happens. When ctx ends it interrupts the command, still passes
// on what that prints, and returns the error of ctx. A command that fails gives an *ExitError.
func (r *Runner) Run(ctx context.Context, task Task) error {
	mode, err := r.prepare(ctx)
	if err != nil {
		return err
	}

	user := containerUser(mode, os.Getuid(), os.Getgid())
	if err := checkAccess(task.Mounts, mode, user); err != nil {
		return err
	}

	name := "lgta-" + strings.ToLower(rand.Text())

	if len(task.Hosts) == 0 {
		return r.runContainer(ctx, name, user, nil, task)
	}

	proxy, err := r.startProxy(ctx, name+"-proxy", user, task.Hosts)
	if err != nil {
		return err
	}

	defer func() {
		r.stopProxy(ctx, proxy)
		r.reportRefused(proxy, task)
	}()

	return proxy.guard(ctx, func(ctx context.Context) error {
		return r.runContainer(ctx, name, user, proxy, task)
	})
}

// runContainer runs the task in a container with this name. The proxy can be nil.
func (r *Runner) runContainer(ctx context.Context, name, user string, proxy *proxy, task Task) error {
	defer r.remove(ctx, name)

	if err := r.create(ctx, name, user, proxy, task); err != nil {
		return err
	}

	return r.start(ctx, name, task)
}

// containerUser returns the user and group to run as, which must be able to read the mounted directories.
func containerUser(mode userMode, uid, gid int) string {
	switch {
	case mode == rootlessUsers:
		// Without root, Docker maps the container's root to the user that runs Docker, and every other user to one that
		// cannot read this user's files.
		return "0:0"
	case uid == 0:
		return nobody
	default:
		return fmt.Sprintf("%d:%d", uid, gid)
	}
}

// checkAccess refuses directories that the user of the container cannot read, or write when it should, because it is not
// the one who runs lgta. An agent would find nothing in them and report no findings.
func checkAccess(mounts []Mount, mode userMode, user string) error {
	reason := otherUser(mode, user)
	if reason == "" {
		return nil
	}

	for _, mount := range mounts {
		info, err := os.Stat(mount.Source)
		if err != nil {
			return err
		}

		needed, verb := os.FileMode(0o005), "read"
		if mount.Writable {
			needed, verb = 0o007, "write to"
		}

		if info.Mode().Perm()&needed != needed {
			return fmt.Errorf("the container cannot %s %s, because %s", verb, mount.Source, reason)
		}
	}

	return nil
}

// otherUser says why the user of the container is not the one who runs lgta, and what to do about it. It returns
// nothing when they are the same.
func otherUser(mode userMode, user string) string {
	switch {
	case mode == remappedUsers:
		return "Docker is set up with userns-remap; turn that off, or use rootless Docker"
	case user == nobody:
		return "lgta runs as root and the container does not; run lgta as another user"
	default:
		return ""
	}
}

// create creates the container without starting it. It does not stop when ctx ends, so that afterwards the container
// either exists and can be removed, or never will. Only when Docker hangs can one appear later, for removeStale.
func (r *Runner) create(ctx context.Context, name, user string, proxy *proxy, task Task) error {
	args, err := r.createArgs(ctx, name, user, proxy, task)
	if err != nil {
		return err
	}

	variables := make([]string, 0, len(task.Secrets))
	for key, value := range task.Secrets {
		variables = append(variables, key+"="+value)
	}

	if _, err := docker(context.WithoutCancel(ctx), variables, args...); err != nil {
		return fmt.Errorf("creating the container failed: %w", err)
	}

	return ctx.Err()
}

// createOptions returns the options that every container has.
func createOptions(name, user, memory, processes string) []string {
	return []string{
		"create", "--name", name, "--label", taskLabel, "--rm", "--interactive", "--pull", "never",
		"--user", user, "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--memory", memory, "--memory-swap", memory, "--pids-limit", processes,
		"--read-only", "--tmpfs", "/tmp:" + tmpfsOptions, "--tmpfs", "/home/agent:" + tmpfsOptions,
		// Docker would otherwise keep a copy of the output on disk.
		"--log-driver", "none",
		// The entrypoint of the Node.js image runs a file of the working directory, which is the hostile code, when it has
		// the name of the command.
		"--entrypoint=",
	}
}

// limited returns the image and a command that ends by itself some time after ctx, even if lgta is killed and
// cannot stop it.
func limited(ctx context.Context, command ...string) []string {
	lifetime := maxLifetime
	if deadline, ok := ctx.Deadline(); ok {
		lifetime = time.Until(deadline) + interruptGrace + time.Minute
	}

	seconds := strconv.Itoa(int(lifetime.Seconds()))

	return append([]string{imageTag(), "timeout", "--foreground", "--signal", "KILL", seconds}, command...)
}

func (r *Runner) createArgs(ctx context.Context, name, user string, proxy *proxy, task Task) ([]string, error) {
	args := append(createOptions(name, user, r.memory, maxProcesses), "--network", "none")

	if task.Mark != "" {
		args = append(args, "--label", markKey+"="+task.Mark)
	}

	if task.Dir != "" {
		args = append(args, "--workdir", task.Dir)
	}

	for _, mount := range task.Mounts {
		option, err := mountOption(mount)
		if err != nil {
			return nil, err
		}

		args = append(args, "--mount", option)
	}

	for _, key := range slices.Sorted(maps.Keys(task.Env)) {
		args = append(args, "--env", key+"="+task.Env[key])
	}

	// Without a value, Docker takes it from its own environment, so it is not in the list of processes.
	for _, key := range slices.Sorted(maps.Keys(task.Secrets)) {
		args = append(args, "--env", key)
	}

	command := task.Command

	if proxy != nil {
		args = append(args, proxy.options()...)
		command = proxy.forwarded(command)
	}

	return append(args, limited(ctx, command...)...), nil
}

// mountOption writes a mount the way Docker reads it: as a line of CSV.
func mountOption(mount Mount) (string, error) {
	var option strings.Builder

	fields := []string{"type=bind", "src=" + mount.Source, "dst=" + mount.Target}
	if !mount.Writable {
		fields = append(fields, "readonly")
	}

	writer := csv.NewWriter(&option)
	if err := writer.Write(fields); err != nil {
		return "", err
	}

	writer.Flush()

	return strings.TrimSuffix(option.String(), "\n"), nil
}

// start runs the container until its command ends.
func (r *Runner) start(ctx context.Context, name string, task Task) error {
	running, stop := context.WithCancel(ctx)
	defer stop()

	stdout := &lineWriter{stop: stop, output: func(line []byte) error { return task.Output(task.redact(line)) }}

	var stderr tailWriter

	cmd := command(running, "start", "--attach", "--interactive", name)
	cmd.Stdout = stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = interruptGrace
	cmd.Cancel = func() error {
		if _, err := docker(context.WithoutCancel(ctx), nil, "kill", "--signal", "INT", name); err != nil {
			return cmd.Process.Kill()
		}

		return nil
	}

	if err := connectStdin(running, cmd, task); err != nil {
		return err
	}

	err := cmd.Run()

	stdout.flush()

	var exit *exec.ExitError

	switch {
	case stdout.err != nil:
		return stdout.err
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, &exit):
		return &ExitError{
			Code:        exit.ExitCode(),
			OutOfMemory: exit.ExitCode() == exitKilled && wasOutOfMemory(ctx, name),
			Stderr:      strings.TrimSpace(string(task.redact([]byte(stderr.String())))),
		}
	case err != nil:
		return fmt.Errorf("running the container failed: %w", err)
	}

	return nil
}

// connectStdin gives the command the task's input. Held open, it closes when ctx ends or the command has ended.
func connectStdin(ctx context.Context, cmd *exec.Cmd, task Task) error {
	if !task.HoldStdin {
		cmd.Stdin = strings.NewReader(task.Stdin)
		return nil
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("connecting to the container: %w", err)
	}

	context.AfterFunc(ctx, func() { _ = stdin.Close() })

	// A command that ends without reading everything breaks the pipe. Its exit code and output say why.
	go func() {
		if _, err := io.WriteString(stdin, task.Stdin); err == nil && task.Input != nil {
			_, _ = io.Copy(stdin, task.Input)
		}
	}()

	return nil
}

// wasOutOfMemory asks Docker's recent events, because the container itself is gone by now.
func wasOutOfMemory(ctx context.Context, name string) bool {
	// Docker ends the command only once the clock passes the second time.
	until := strconv.FormatInt(time.Now().Add(time.Second).Unix(), 10)

	output, err := docker(ctx, nil, "events", "--since", "10m", "--until", until,
		"--filter", "container="+name, "--filter", "event=oom", "--format", "{{.Action}}")

	return err == nil && output != ""
}

// remove stops and removes the container if it still exists, and reports a failure.
func (r *Runner) remove(ctx context.Context, name string) {
	if err := stopAndRemove(context.WithoutCancel(ctx), name); err != nil {
		r.Report("A container is left behind: %v", err)
	}
}

// RemoveMarked removes the containers of tasks with this mark that are left behind. Without an error, nothing runs in
// them any more.
func (r *Runner) RemoveMarked(ctx context.Context, mark string) error {
	for deadline := time.Now().Add(r.removalTimeout); ; time.Sleep(200 * time.Millisecond) {
		ids, err := listMarked(ctx, mark)
		if err != nil {
			return fmt.Errorf("looking for containers that were left behind: %w", err)
		}

		if len(ids) == 0 {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf(`a container is still being removed; run "docker rm --force --volumes %s", `+
				"or restart Docker", ids[0])
		}

		// While Docker is still removing a container, which counts as success here, its command can still run.
		for _, id := range ids {
			if err := stopAndRemove(ctx, id); err != nil {
				return err
			}
		}
	}
}

// listMarked returns the ids of the containers with this mark, also of those that Docker is removing.
func listMarked(ctx context.Context, mark string) ([]string, error) {
	output, err := docker(
		ctx,
		nil,
		"ps",
		"--all",
		"--no-trunc",
		"--filter",
		"label="+markKey+"="+mark,
		"--format",
		"{{.ID}}",
	)

	return strings.Fields(output), err
}

// stopAndRemove succeeds when the container is gone, or when Docker is already removing it.
func stopAndRemove(ctx context.Context, name string) error {
	_, err := docker(ctx, nil, "rm", "--force", "--volumes", name)
	if err == nil {
		return nil
	}

	message := strings.ToLower(err.Error())
	if strings.Contains(message, "no such container") || strings.Contains(message, "already in progress") {
		return nil
	}

	return fmt.Errorf(`could not remove a container; run "docker rm --force --volumes %s" (%w)`, name, err)
}

// secrets returns the texts that must not appear in output and errors.
func (t *Task) secrets() []string {
	secrets := slices.Collect(maps.Values(t.Secrets))
	if t.Hidden != nil {
		secrets = append(secrets, t.Hidden()...)
	}

	return slices.DeleteFunc(secrets, func(secret string) bool { return secret == "" })
}

// redact removes the secrets from a text.
func (t *Task) redact(text []byte) []byte {
	for _, secret := range t.secrets() {
		text = bytes.ReplaceAll(text, []byte(secret), []byte(removed))
	}

	return text
}

// lineWriter passes on what is written to it line by line, except lines longer than maxLine. It calls stop on the first
// error, which it keeps.
type lineWriter struct {
	output   func(line []byte) error
	stop     func()
	partial  []byte
	skipping bool // the current line is too long
	err      error
}

func (w *lineWriter) Write(data []byte) (int, error) {
	for rest := data; len(rest) > 0; {
		line, after, complete := bytes.Cut(rest, []byte("\n"))
		rest = after

		if len(w.partial)+len(line) > maxLine {
			w.partial = nil
			w.skipping = true
			w.fail(fmt.Errorf("the command in the container printed a line of more than %d MB", maxLine>>20))
		}

		if !w.skipping {
			w.partial = append(w.partial, line...)
		}

		if complete {
			w.flush()
			w.skipping = false
		}
	}

	return len(data), nil
}

func (w *lineWriter) fail(err error) {
	if w.err == nil {
		w.err = err
		w.stop()
	}
}

// flush passes on the last line even without a line break.
func (w *lineWriter) flush() {
	if len(w.partial) == 0 {
		return
	}

	if err := w.output(w.partial); err != nil {
		w.fail(err)
	}

	w.partial = w.partial[:0]
}
