//go:build integration

package codex

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/container"
)

// fakeCodex runs tasks in real containers in which testdata/bin/codex takes the place of Codex.
type fakeCodex struct {
	*container.Runner
	bin string // with codex and the login that "codex login" gives
}

func (f fakeCodex) Run(ctx context.Context, task container.Task) error {
	task.Mounts = append(slices.Clone(task.Mounts), container.Mount{Source: f.bin, Target: "/fake"})
	task.Env["PATH"] = "/fake:/usr/local/bin:/usr/bin:/bin"

	return f.Runner.Run(ctx, task)
}

func newFakeCodex(t *testing.T) fakeCodex {
	t.Helper()

	script, err := os.ReadFile("testdata/bin/codex")
	if err != nil {
		t.Fatal(err)
	}

	bin := t.TempDir()
	write(t, filepath.Join(bin, "auth.json"), authJSON("1", "a"))
	write(t, filepath.Join(bin, "codex"), string(script))

	if err := os.Chmod(filepath.Join(bin, "codex"), 0o755); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}

	return fakeCodex{Runner: container.New(t.TempDir(), t.Output()), bin: bin}
}

func containerTask(t *testing.T) agent.Task {
	t.Helper()

	inputs := t.TempDir()
	write(t, filepath.Join(inputs, "file"), "an input")

	return agent.Task{
		Checkout: t.TempDir(),
		Inputs:   inputs,
		Prompt:   "the prompt",
		Schema:   jsontext.Value(`{"type": "object"}`),
		Timeout:  time.Minute,
	}
}

// TestInContainer signs in, reviews and asks for the limits, each in a container, and checks that the login goes from
// one to the next, renewed.
func TestInContainer(t *testing.T) {
	runner := newFakeCodex(t)
	login := NewLogin(filepath.Join(t.TempDir(), "codex"), signInCommand)

	var shown []string

	if err := login.SignIn(t.Context(), runner, func(line string) { shown = append(shown, line) }); err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(shown, "   https://auth.openai.com/codex/device") {
		t.Errorf("showed %q", shown)
	}

	c, err := New(runner, Options{Model: "m", Auth: agent.AuthSubscription, Login: login})
	if err != nil {
		t.Fatal(err)
	}

	result, err := c.Run(t.Context(), containerTask(t))
	if err != nil {
		t.Fatal(err)
	}

	// The token, which the run renewed, is kept out of the answer.
	if string(result.Output) != `{"answer":"a login, [removed]"}` {
		t.Errorf("got %s", result.Output)
	}

	kept, err := login.read()
	if err != nil || kept.token("refresh_token") != newCredentials(t, "2").token("refresh_token") ||
		!strings.HasPrefix(kept.token("access_token"), "access-2.") {
		t.Errorf("the renewed login is not kept: %v", err)
	}

	limits, err := c.Limits(t.Context())
	if err != nil || len(limits) != 1 || limits[0].UsedPercent != 42 {
		t.Errorf("got limits %+v, %v", limits, err)
	}

	if _, err := os.Stat(login.copyDir()); !os.IsNotExist(err) {
		t.Errorf("the copy of the login is left behind: %v", err)
	}
}

// TestKeyInContainer reviews with an API key, without a login.
func TestKeyInContainer(t *testing.T) {
	c, err := New(newFakeCodex(t), Options{Model: "m", Auth: agent.AuthAPIKey, APIKey: testKey})
	if err != nil {
		t.Fatal(err)
	}

	result, err := c.Run(t.Context(), containerTask(t))
	if err != nil || string(result.Output) != `{"answer":"a key, "}` {
		t.Errorf("got %s, %v", result.Output, err)
	}
}

// TestRejectedInContainer asks for the limits with a login that OpenAI no longer accepts, and checks that the renewed one
// is used and kept.
func TestRejectedInContainer(t *testing.T) {
	login := newLogin(t)

	c, err := New(newFakeCodex(t), Options{Model: "m", Auth: agent.AuthSubscription, Login: login})
	if err != nil {
		t.Fatal(err)
	}

	limits, err := c.Limits(t.Context())
	if err != nil || len(limits) != 1 || limits[0].UsedPercent != 42 {
		t.Errorf("got limits %+v, %v", limits, err)
	}

	if kept, err := login.read(); err != nil ||
		kept.token("refresh_token") != newCredentials(t, "2").token("refresh_token") {
		t.Errorf("the renewed login is not kept: %v", err)
	}
}

// TestTimeoutInContainer stops a run that takes too long and checks that the login it renewed is kept.
func TestTimeoutInContainer(t *testing.T) {
	login := newLogin(t)

	c, err := New(newFakeCodex(t), Options{Model: "slow", Auth: agent.AuthSubscription, Login: login})
	if err != nil {
		t.Fatal(err)
	}

	task := containerTask(t)
	task.Timeout = 3 * time.Second

	if _, err := c.Run(t.Context(), task); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}

	if kept, err := login.read(); err != nil ||
		kept.token("refresh_token") != newCredentials(t, "2").token("refresh_token") {
		t.Errorf("the renewed login is not kept: %v", err)
	}
}

// TestKilledRun starts a container the way a killed lgta leaves it behind, running and with a copy of the login,
// and checks that the next run stops it first.
func TestKilledRun(t *testing.T) {
	runner, login := newFakeCodex(t), newLogin(t)

	if err := os.Mkdir(login.copyDir(), 0o700); err != nil {
		t.Fatal(err)
	}

	ended := make(chan error, 1)
	started := make(chan struct{})

	go func() {
		// Until the next run stops it, it replaces the login all the time.
		ended <- runner.Runner.Run(t.Context(), login.access().task(container.Task{
			Command: []string{"sh", "-c", `echo started; i=0; while :; do i=$((i+1)); echo "$i" >/codex/count; done`},
			Output: func([]byte) error {
				close(started)
				return nil
			},
		}))
	}()

	<-started
	write(t, filepath.Join(login.copyDir(), "auth.json"), authJSON("2", "a"))

	if err := login.lend(t.Context(), runner, func(access) error {
		select {
		case err := <-ended:
			if !errors.As(err, new(*container.ExitError)) {
				t.Errorf("the container ended with %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Error("the container still runs")
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	checkKept(t, login, "2")
}

// TestOptionsExist asks the real Codex for its help with all options that lgta uses, which it refuses when it does
// not know one. Nothing else of Codex runs.
func TestOptionsExist(t *testing.T) {
	review := newCodex(t, nil, agent.AuthAPIKey).reviewCommand(agent.Task{Schema: jsontext.Value("{}")})

	for name, command := range map[string][]string{
		"review": review,
		"limits": append([]string{"codex", "app-server"}, settings...),
		"login":  append([]string{"codex", "login", "--device-auth"}, settings...),
	} {
		var lines []string

		err := container.New(t.TempDir(), t.Output()).Run(t.Context(), container.Task{
			Command: append(command, "--help"),
			Output: func(line []byte) error {
				lines = append(lines, string(line))
				return nil
			},
		})
		if err != nil || !strings.Contains(strings.Join(lines, "\n"), "Usage: codex ") {
			t.Errorf("%s: got %v and %q", name, err, lines)
		}
	}
}
