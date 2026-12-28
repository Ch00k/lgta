package container

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const testSecret = "made-up-secret"

// fakeDocker puts testdata/docker first in PATH, with the current image present, and returns its state directory.
// Scripts replace the behaviour of commands, by command name.
func fakeDocker(t *testing.T, scripts map[string]string) string {
	t.Helper()

	state := t.TempDir()
	if err := os.Mkdir(filepath.Join(state, "images"), 0o750); err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(state, "images", imageTag()), "")

	for command, script := range scripts {
		write(t, filepath.Join(state, command+".sh"), script)
	}

	bin, err := filepath.Abs("testdata")
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_DOCKER", state)

	return state
}

func write(t *testing.T, path, content string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// read returns a file that the fake docker wrote.
func read(t *testing.T, state, name string) string {
	t.Helper()

	content, err := os.ReadFile(filepath.Join(state, name)) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}

	return string(content)
}

// calls returns the arguments of every docker command that started with this word.
func calls(t *testing.T, state, command string) []string {
	t.Helper()

	var found []string

	for line := range strings.Lines(read(t, state, "calls")) {
		if strings.HasPrefix(line, command) {
			found = append(found, strings.TrimSpace(line))
		}
	}

	return found
}

// syncBuffer collects progress from several goroutines.
type syncBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buffer.Write(data)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buffer.String()
}

// mountedDir is the directory that runTask mounts, in the state directory of the fake docker.
const mountedDir = "some, where"

// runTask runs a task with a secret and returns the lines it printed. It fails the test if there was any progress to
// report.
func runTask(ctx context.Context, t *testing.T, state string) ([]string, error) {
	t.Helper()

	// Readable for everyone, because the container has another user when root runs the tests.
	source := filepath.Join(state, mountedDir)
	if err := os.Mkdir(source, 0o755); err != nil { //nolint:gosec // see above
		t.Fatal(err)
	}

	var (
		lines    []string
		progress syncBuffer
	)

	err := New(t.TempDir(), &progress).Run(ctx, Task{
		Command: []string{"agent", "--flag"},
		Stdin:   "the prompt",
		Dir:     "/checkout",
		Mounts:  []Mount{{Source: source, Target: "/checkout"}},
		Env:     map[string]string{"SETTING": "1"},
		Secrets: map[string]string{"TOKEN": testSecret},
		Output: func(line []byte) error {
			lines = append(lines, string(line))
			return nil
		},
	})

	if text := progress.String(); text != "" {
		t.Errorf("unexpected progress: %s", text)
	}

	return lines, err
}

// TestRun checks what a normal run passes to Docker and gets back, with a line far longer than any buffer.
func TestRun(t *testing.T) {
	state := fakeDocker(t, map[string]string{
		"start": `cat; echo; head -c 5000000 /dev/zero | tr '\0' x; printf '\nlast'; exit 0`,
	})

	lines, err := runTask(t.Context(), t, state)
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{"the prompt", strings.Repeat("x", 5_000_000), "last"}; !slices.Equal(lines, want) {
		t.Errorf("got %d lines, not the prompt, the long line and the last one", len(lines))
	}

	create := calls(t, state, "create")[0]
	for _, want := range []string{
		"--rm", "--pull never", "--cap-drop ALL", "--security-opt no-new-privileges", "--read-only", "--memory 4g",
		"--pids-limit 512", "--label lgta=task", " --entrypoint= ", "--workdir /checkout", "--env SETTING=1", "--env TOKEN ",
		`--mount type=bind,"src=` + filepath.Join(state, mountedDir) + `",dst=/checkout,readonly`, " timeout ", " agent --flag",
	} {
		if !strings.Contains(create, want) {
			t.Errorf("%q is missing in: %s", want, create)
		}
	}

	if !strings.Contains(read(t, state, "environment"), "TOKEN="+testSecret) {
		t.Error("docker create did not get the secret in its environment")
	}

	if all := strings.Join(calls(t, state, ""), "\n"); strings.Contains(all, testSecret) {
		t.Errorf("the secret is in an argument: %s", all)
	}

	if len(calls(t, state, "rm --force")) != 1 {
		t.Error("the container was not removed")
	}
}

// TestRunFailures checks that every way to fail gives its own error and leaves no container behind.
func TestRunFailures(t *testing.T) {
	tests := []struct {
		name    string
		scripts map[string]string
		want    ExitError
	}{
		{
			name:    "command fails",
			scripts: map[string]string{"start": `echo "it broke with ` + testSecret + `" >&2; exit 3`},
			want:    ExitError{Code: 3, Stderr: "it broke with [removed]"},
		},
		{
			name:    "out of memory",
			scripts: map[string]string{"start": "exit 137", "events": "echo oom; exit 0"},
			want:    ExitError{Code: 137, OutOfMemory: true},
		},
		{
			name:    "killed for another reason",
			scripts: map[string]string{"start": "exit 137"},
			want:    ExitError{Code: 137},
		},
		{
			name:    "docker client crashes",
			scripts: map[string]string{"start": "kill -KILL $$"},
			want:    ExitError{Code: -1},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := fakeDocker(t, test.scripts)

			_, err := runTask(t.Context(), t, state)

			var exit *ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("got %v", err)
			}

			if *exit != test.want {
				t.Errorf("got %+v, want %+v", *exit, test.want)
			}

			if len(calls(t, state, "rm --force")) != 1 {
				t.Error("the container was not removed")
			}
		})
	}
}

// waitForKill is a command that runs until it is interrupted, and then prints a last line.
const waitForKill = `echo started; while [ ! -e killed ]; do sleep 0.02; done; echo "interrupted ` + testSecret + `"; exit 130`

// TestRunInterrupted checks that a run that is out of time gets to print a last line and leaves no container behind.
func TestRunInterrupted(t *testing.T) {
	state := fakeDocker(t, map[string]string{"start": waitForKill})

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	lines, err := runTask(ctx, t, state)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}

	if !slices.Equal(lines, []string{"started", "interrupted [removed]"}) {
		t.Errorf("got lines %q", lines)
	}

	if len(calls(t, state, "rm --force")) != 1 {
		t.Error("the container was not removed")
	}
}

// TestRunStoppedByOutput checks that an error from Output ends the run, and that Output still gets the last line.
func TestRunStoppedByOutput(t *testing.T) {
	state := fakeDocker(t, map[string]string{"start": waitForKill})

	var lines []string

	refused := errors.New("refused")

	err := New(t.TempDir(), t.Output()).Run(t.Context(), Task{Output: func(line []byte) error {
		lines = append(lines, string(line))
		if len(lines) > 1 {
			return errors.New("too late to matter")
		}

		return refused
	}})
	if !errors.Is(err, refused) {
		t.Errorf("got %v", err)
	}

	if len(lines) != 2 {
		t.Errorf("got lines %q", lines)
	}

	if len(calls(t, state, "rm --force")) != 1 {
		t.Error("the container was not removed")
	}
}

// TestRunHoldsStdin runs a command that would miss the end of its input, and checks that the input stays open until the
// answer has arrived, and closes then and when the command ends by itself.
func TestRunHoldsStdin(t *testing.T) {
	const answer = `read -r line; (sleep 0.3; echo "$line answered") & `

	answered := errors.New("answered")

	for name, script := range map[string]string{
		"stopped by the answer":   answer + `cat; echo closed; wait; exit 0`,
		"the command ends itself": answer + `wait; exit 0`,
	} {
		t.Run(name, func(t *testing.T) {
			state := fakeDocker(t, map[string]string{"start": script})
			started := time.Now()

			var lines []string

			err := New(t.TempDir(), t.Output()).Run(t.Context(), Task{
				Stdin: "question\n", HoldStdin: true, Hidden: func() []string { return []string{"answ"} },
				Output: func(line []byte) error {
					lines = append(lines, string(line))
					return answered
				},
			})
			if !errors.Is(err, answered) {
				t.Errorf("got %v", err)
			}

			if len(lines) == 0 || lines[0] != "question [removed]ered" {
				t.Errorf("got lines %q", lines)
			}

			if took := time.Since(started); took > interruptGrace/2 {
				t.Errorf("it took %s to end", took)
			}

			if len(calls(t, state, "rm --force")) != 1 {
				t.Error("the container was not removed")
			}
		})
	}
}

// TestHiddenChanges checks that a text is kept out of the output from the moment that it is a secret, and out of errors.
func TestHiddenChanges(t *testing.T) {
	fakeDocker(t, map[string]string{"start": `echo "one two"; echo "one two"; echo "one two" >&2; exit 1`})

	hidden := []string{"one"}

	var lines []string

	err := New(t.TempDir(), t.Output()).Run(t.Context(), Task{
		Hidden: func() []string { return hidden },
		Output: func(line []byte) error {
			lines = append(lines, string(line))
			hidden = []string{"one", "two"}

			return nil
		},
	})

	if want := []string{"[removed] two", "[removed] [removed]"}; !slices.Equal(lines, want) {
		t.Errorf("got lines %q, want %q", lines, want)
	}

	var exit *ExitError
	if !errors.As(err, &exit) || exit.Stderr != "[removed] [removed]" {
		t.Errorf("got %v", err)
	}
}

// TestRemoveMarked checks that the containers with a mark are removed, and that a failure is an error.
func TestRemoveMarked(t *testing.T) {
	state := fakeDocker(t, map[string]string{
		"ps": `[ -e "$FAKE_DOCKER/gone" ] || printf 'one\ntwo\n'`,
		"rm": `case "$*" in *two) : >"$FAKE_DOCKER/gone" ;; esac`,
	})
	runner := New(t.TempDir(), t.Output())

	if err := runner.Run(t.Context(), Task{Mark: "m"}); err != nil {
		t.Fatal(err)
	}

	if create := calls(t, state, "create")[0]; !strings.Contains(create, " --label lgta.mark=m ") {
		t.Errorf("the mark is missing in: %s", create)
	}

	if err := runner.RemoveMarked(t.Context(), "m"); err != nil {
		t.Fatal(err)
	}

	if list := calls(t, state, "ps")[0]; !strings.Contains(list, " label=lgta.mark=m ") {
		t.Errorf("looked for: %s", list)
	}

	want := []string{"rm --force --volumes one", "rm --force --volumes two"}
	if removed := calls(t, state, "rm"); !slices.Equal(removed[len(removed)-2:], want) {
		t.Errorf("removed %q, want %q", removed, want)
	}

	write(t, filepath.Join(state, "ps.sh"), "echo one")
	write(t, filepath.Join(state, "rm.sh"), "echo 'the daemon is on fire' >&2; exit 1")

	if err := runner.RemoveMarked(
		t.Context(),
		"m",
	); err == nil ||
		!strings.Contains(err.Error(), "docker rm --force --volumes one") {
		t.Errorf("got %v", err)
	}
}

// TestRemoveMarkedWaits checks that a container which Docker is already removing counts as gone only once Docker no
// longer lists it.
func TestRemoveMarkedWaits(t *testing.T) {
	const busy = "echo 'removal of container one is already in progress' >&2; exit 1"

	state := fakeDocker(t, map[string]string{
		"ps": `echo x >>"$FAKE_DOCKER/asked"; [ "$(wc -l <"$FAKE_DOCKER/asked")" -gt 2 ] || echo one`,
		"rm": busy,
	})
	runner := New(t.TempDir(), t.Output())

	if err := runner.RemoveMarked(t.Context(), "m"); err != nil {
		t.Error(err)
	}

	if asked := len(calls(t, state, "ps")); asked != 3 {
		t.Errorf("asked %d times", asked)
	}

	write(t, filepath.Join(state, "ps.sh"), "echo one")

	runner.removalTimeout = 300 * time.Millisecond

	if err := runner.RemoveMarked(t.Context(), "m"); err == nil || !strings.Contains(err.Error(), "being removed") {
		t.Errorf("got %v", err)
	}
}

// TestWritableMount checks that only a mount that asks for it can be written to.
func TestWritableMount(t *testing.T) {
	for writable, want := range map[bool]string{
		false: "type=bind,src=/host,dst=/target,readonly",
		true:  "type=bind,src=/host,dst=/target",
	} {
		got, err := mountOption(Mount{Source: "/host", Target: "/target", Writable: writable})
		if got != want || err != nil {
			t.Errorf("got %s, %v, want %s", got, err, want)
		}
	}
}

// TestRunCreateFails checks the error when Docker refuses to create the container.
func TestRunCreateFails(t *testing.T) {
	state := fakeDocker(t, map[string]string{"create": "echo 'bind source path does not exist' >&2; exit 1"})

	_, err := runTask(t.Context(), t, state)
	if err == nil || !strings.Contains(err.Error(), "bind source path does not exist") {
		t.Errorf("got %v", err)
	}
}

// TestRemoveFails checks that the user hears about a container that is left behind.
func TestRemoveFails(t *testing.T) {
	fakeDocker(t, map[string]string{"rm": "echo 'the daemon is on fire' >&2; exit 1"})

	var progress syncBuffer

	if err := New(t.TempDir(), &progress).Run(t.Context(), Task{}); err != nil {
		t.Fatal(err)
	}

	if text := progress.String(); !strings.Contains(text, "docker rm --force --volumes lgta-") {
		t.Errorf("got %q", text)
	}
}

// TestDockerUnusable checks the advice for each reason why Docker does not work, with the messages of Docker 29.
func TestDockerUnusable(t *testing.T) {
	tests := []struct {
		name   string
		stderr string
		want   string
	}{
		{
			"not running",
			"failed to connect to the docker API at unix:///var/run/docker.sock; check if the path is correct and if " +
				"the daemon is running",
			"start Docker Desktop",
		},
		{
			"remote not running",
			"Cannot connect to the Docker daemon at tcp://127.0.0.1:1. Is the docker daemon running?",
			"start Docker Desktop",
		},
		{
			"not permitted",
			"permission denied while trying to connect to the docker API at unix:///var/run/docker.sock",
			"usermod -aG docker",
		},
		{"anything else", "context \"x\" does not exist", `run "docker info"`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fakeDocker(t, map[string]string{"info": "cat <<'EOF' >&2\n" + test.stderr + "\nEOF\nexit 1"})

			err := New(t.TempDir(), t.Output()).Prepare(t.Context())
			if err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), test.stderr) {
				t.Errorf("got %v", err)
			}
		})
	}

	t.Run("not installed", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())

		err := New(t.TempDir(), t.Output()).Prepare(t.Context())
		if err == nil || !strings.Contains(err.Error(), "https://docs.docker.com/get-docker/") {
			t.Errorf("got %v", err)
		}
	})
}

// TestPrepareBuildsOnce lets several runners, as separate processes would, find the image missing at the same time.
// Exactly one builds it, without its output, and removes lgta's older image but no other one.
func TestPrepareBuildsOnce(t *testing.T) {
	state := fakeDocker(t, map[string]string{"build": "echo 'step 1 of 99' >&2"})
	images := filepath.Join(state, "images")

	if err := os.Rename(filepath.Join(images, imageTag()), filepath.Join(images, "lgta:old")); err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(images, "other:1"), "")

	var (
		progress syncBuffer
		group    sync.WaitGroup
	)

	cache := filepath.Join(t.TempDir(), "not", "there", "yet")

	for range 4 {
		group.Go(func() {
			if err := New(cache, &progress).Prepare(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}

	group.Wait()

	if builds := calls(t, state, "build"); len(builds) != 1 {
		t.Errorf("built %d times", len(builds))
	}

	if read(t, state, "dockerfile") != string(dockerfile) {
		t.Error("built from another Dockerfile")
	}

	left, err := os.ReadDir(images)
	if err != nil {
		t.Fatal(err)
	}

	names := make([]string, len(left))
	for i, entry := range left {
		names[i] = entry.Name()
	}

	if want := []string{imageTag(), "other:1"}; !slices.Equal(names, want) {
		t.Errorf("images are %q, want %q", names, want)
	}

	text := progress.String()
	if strings.Count(text, "Building the image for the agents") != 1 ||
		!strings.Contains(text, "Waiting for another") ||
		strings.Contains(text, "step 1") {
		t.Errorf("got progress %q", text)
	}
}

// TestPrepareRemovesStale checks that Prepare removes a container that was never started, but not one that another
// process has just created.
func TestPrepareRemovesStale(t *testing.T) {
	// Docker prints this for a zone without a name of its own, such as Tehran.
	now := time.Now().In(time.FixedZone("+0330", 12600))
	list := func(name string, age time.Duration) string {
		return "echo '" + name + " " + now.Add(-age).Format("2006-01-02 15:04:05 -0700 MST") + "'\n"
	}
	state := fakeDocker(t, map[string]string{
		"ps": list("lgta-old", time.Hour) + list("lgta-new", time.Second),
	})

	if err := New(t.TempDir(), t.Output()).Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}

	if want := []string{"rm --force --volumes lgta-old"}; !slices.Equal(calls(t, state, "rm"), want) {
		t.Errorf("removed %q, want %q", calls(t, state, "rm"), want)
	}
}

// TestPrepareBuildFails checks that the output of a failed build reaches the user and that old images stay.
func TestPrepareBuildFails(t *testing.T) {
	state := fakeDocker(t, map[string]string{"build": "echo 'no space left' >&2; exit 1"})
	images := filepath.Join(state, "images")

	if err := os.Rename(filepath.Join(images, imageTag()), filepath.Join(images, "lgta:old")); err != nil {
		t.Fatal(err)
	}

	var progress syncBuffer

	err := New(t.TempDir(), &progress).Prepare(t.Context())
	if err == nil || !strings.Contains(err.Error(), "building the container image failed") {
		t.Errorf("got %v", err)
	}

	if !strings.Contains(progress.String(), "no space left") {
		t.Errorf("got progress %q", progress.String())
	}

	if _, err := os.Stat(filepath.Join(images, "lgta:old")); err != nil {
		t.Error("the old image is gone")
	}
}

// TestContainerUser checks that a container never gets the root of the host.
func TestContainerUser(t *testing.T) {
	tests := []struct {
		name     string
		mode     userMode
		uid, gid int
		want     string
	}{
		{"the user's own id", sameUsers, 501, 20, "501:20"},
		{"root", sameUsers, 0, 0, nobody},
		{"rootless Docker", rootlessUsers, 1000, 1000, "0:0"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := containerUser(test.mode, test.uid, test.gid); got != test.want {
				t.Errorf("got %s, want %s", got, test.want)
			}
		})
	}
}

// TestCheckAccess checks that directories which only their owner can read are refused when the container has another
// user, and those that only their owner can write to when the container should.
func TestCheckAccess(t *testing.T) {
	tests := []struct {
		name string
		mode userMode
		user string
		want string // in the error for a private directory; empty when there is none
	}{
		{"the user's own id", sameUsers, "501:20", ""},
		{"root", sameUsers, nobody, "lgta runs as root"},
		{"rootless Docker", rootlessUsers, "0:0", ""},
		{"remapped", remappedUsers, "501:20", "userns-remap"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			mounts := []Mount{{Source: dir}}

			if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // readable for everyone on purpose
				t.Fatal(err)
			}

			if err := checkAccess(mounts, test.mode, test.user); err != nil {
				t.Errorf("readable for everyone: got %v", err)
			}

			writable := []Mount{{Source: dir, Writable: true}}

			err := checkAccess(writable, test.mode, test.user)
			if (err != nil) != (test.want != "") || err != nil && !strings.Contains(err.Error(), "cannot write to") {
				t.Errorf("writable for the owner: got %v", err)
			}

			if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a directory
				t.Fatal(err)
			}

			err = checkAccess(mounts, test.mode, test.user)
			if (err != nil) != (test.want != "") || err != nil && !strings.Contains(err.Error(), test.want) {
				t.Errorf("private: got %v, want %q", err, test.want)
			}
		})
	}
}

// TestUserMode checks how the security options of Docker are read.
func TestUserMode(t *testing.T) {
	for options, want := range map[string]userMode{
		`["name=seccomp,profile=builtin","name=cgroupns"]`: sameUsers,
		`["name=seccomp,profile=builtin","name=rootless"]`: rootlessUsers,
		`["name=seccomp,profile=builtin","name=userns"]`:   remappedUsers,
	} {
		fakeDocker(t, map[string]string{"info": "echo '" + options + "'; exit 0"})

		if got, err := checkDocker(t.Context()); got != want || err != nil {
			t.Errorf("%s: got %d, %v, want %d", options, got, err, want)
		}
	}

	fakeDocker(t, map[string]string{"info": `echo '["name=seccomp,profile=builtin","name=selinux"]'; exit 0`})

	if _, err := checkDocker(t.Context()); err == nil || !strings.Contains(err.Error(), "from all your containers") {
		t.Errorf("with SELinux: got %v", err)
	}
}

// TestPinned checks that the image can only be built with the versions of the agents that lgta was tested with, and
// of what they depend on.
func TestPinned(t *testing.T) {
	isPinned := regexp.MustCompile(` --before \S+ +@\S+@[\d.]+ `).MatchString

	for line := range strings.Lines(strings.ReplaceAll(string(dockerfile), "\\\n", "")) {
		if strings.Contains(line, "npm install --") && !isPinned(line) ||
			strings.Contains(line, "curl --") && !strings.Contains(line, "sha256sum --check") {
			t.Errorf("not pinned: %s", line)
		}
	}
}

// TestLineTooLong checks that a line without an end is refused and not kept, and that the lines around it arrive.
func TestLineTooLong(t *testing.T) {
	var lines []string

	stopped := 0
	writer := &lineWriter{stop: func() { stopped++ }, output: func(line []byte) error {
		lines = append(lines, string(line))
		return nil
	}}

	chunk := bytes.Repeat([]byte("x"), 1<<20)

	_, _ = writer.Write([]byte("before\n"))

	for range maxLine/len(chunk) + 2 {
		_, _ = writer.Write(chunk)
	}

	if len(writer.partial) != 0 {
		t.Errorf("%d bytes are kept", len(writer.partial))
	}

	_, _ = writer.Write([]byte("end\nafter\n"))

	if !slices.Equal(lines, []string{"before", "after"}) {
		t.Errorf("got %d lines", len(lines))
	}

	if writer.err == nil || !strings.Contains(writer.err.Error(), "more than 64 MB") || stopped != 1 {
		t.Errorf("got %v, stopped %d times", writer.err, stopped)
	}
}

// TestCheck checks what is said about Docker without building the image.
func TestCheck(t *testing.T) {
	remapped := map[string]string{"info": `echo '["name=userns"]'; exit 0`}

	tests := map[string]struct {
		scripts  map[string]string
		noImage  bool
		hasImage bool
		err      string
	}{
		"ready":    {hasImage: true},
		"no image": {noImage: true},
		"not running": {
			scripts: map[string]string{"info": `echo "Cannot connect" >&2; exit 1`},
			err:     "Docker is not running",
		},
		"other user": {
			scripts: remapped,
			err:     "cannot read the files of a review, because Docker is set up with userns",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			state := fakeDocker(t, test.scripts)

			if test.noImage {
				if err := os.Remove(filepath.Join(state, "images", imageTag())); err != nil {
					t.Fatal(err)
				}
			}

			hasImage, err := Check(t.Context())
			if hasImage != test.hasImage || (err == nil) != (test.err == "") ||
				(err != nil && !strings.Contains(err.Error(), test.err)) {
				t.Errorf("got %v, %v", hasImage, err)
			}

			if builds := calls(t, state, "build"); len(builds) > 0 {
				t.Errorf("it built the image: %q", builds)
			}
		})
	}
}
