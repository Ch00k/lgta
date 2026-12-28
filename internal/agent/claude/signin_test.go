package claude

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/container"
)

// What the pinned version prints, with a made-up link. The line with the token is written after its source.
const (
	linkLine = "\x1b]8;id=1;https://claude.ai/oauth/authorize?a=1&b=2\ahttps://claude.ai/oauth/authorize?a=1&b=2" +
		"\x1b]8;;\a\r\r\n"
	refusedLine = "\x1b[2K\x1b[1A\x1b[G\r\x1b[1C\x1b[1A✘\x1b[4GOAuth error: Invalid\x1b[26Gcode.\x1b[33GCopy\x1b[38Git" +
		"\x1b[41Gagain.\r\r\n"
	tokenLine = "\x1b[33msk-ant-oat01-made_up-TOKEN_0123456789\x1b[39m\r\r\n"
)

// signInRunner stands in for the container of a sign-in. It prints the link twice, and once it has the code and Enter,
// the output.
type signInRunner struct {
	output string
	typed  string
	task   container.Task
}

func (r *signInRunner) Run(ctx context.Context, task container.Task) error {
	r.task = task

	if err := task.Output([]byte("\x1b[2GPaste\x1b[8Gcode\x1b[13Ghere\r\r")); err != nil {
		return err
	}

	for range 2 {
		if err := task.Output([]byte(strings.TrimSuffix(linkLine, "\n"))); err != nil {
			return err
		}
	}

	typed := make(chan string, 1)

	go func() {
		var text bytes.Buffer

		buffer := make([]byte, 100)

		for !strings.HasSuffix(text.String(), "\r") {
			count, err := task.Input.Read(buffer)
			if err != nil {
				return
			}

			text.Write(buffer[:count])
		}

		typed <- text.String()
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case r.typed = <-typed:
	}

	var refused error

	// As in a real container, the lines after an error still come.
	for line := range strings.Lines(r.output) {
		if err := task.Output([]byte(strings.TrimSuffix(line, "\n"))); refused == nil {
			refused = err
		}
	}

	return refused
}

// TestSignIn passes on the link once and types the code, and takes the token out of what is meant for a terminal.
func TestSignIn(t *testing.T) {
	runner := &signInRunner{output: "\x1b[2GYour\x1b[7GOAuth\x1b[13Gtoken\r\r\n" + tokenLine +
		"\x1b[2GStore\x1b[8Gthis\x1b[13Gtoken\r\r\n"}

	var links []string

	token, err := SignIn(t.Context(), runner, func(_ context.Context, link string) (string, error) {
		links = append(links, link)
		return "code#state", nil
	})
	if err != nil || token != "sk-ant-oat01-made_up-TOKEN_0123456789" {
		t.Errorf("got the token %q and error %v", token, err)
	}

	if want := []string{"https://claude.ai/oauth/authorize?a=1&b=2"}; !slices.Equal(links, want) {
		t.Errorf("got the links %q, want %q", links, want)
	}

	if runner.typed != "code#state\r" {
		t.Errorf("typed %q", runner.typed)
	}

	if !slices.Contains(runner.task.Hosts, "platform.claude.com") || len(runner.task.Secrets) > 0 {
		t.Errorf("got the hosts %q and %d secrets", runner.task.Hosts, len(runner.task.Secrets))
	}
}

// TestSignInFails checks what the user learns when there is no token, also when it is the user who stops.
func TestSignInFails(t *testing.T) {
	stopped := errors.New("no code")

	for name, test := range map[string]struct {
		output string
		err    error // of asking for the code
		want   string
	}{
		"wrong code": {output: refusedLine, want: "the sign-in failed: Invalid code. Copy it again."},
		"no token":   {output: "something else\n", want: "the sign-in ended without a token; try again"},
		"no code":    {err: stopped, want: "no code"},
	} {
		t.Run(name, func(t *testing.T) {
			token, err := SignIn(t.Context(), &signInRunner{output: test.output},
				func(context.Context, string) (string, error) { return "code", test.err })
			if token != "" || err == nil || err.Error() != test.want {
				t.Errorf("got the token %q and error %v, want %q", token, err, test.want)
			}
		})
	}

	ctx, cancel := context.WithCancel(t.Context())

	_, err := SignIn(ctx, &signInRunner{}, func(ctx context.Context, _ string) (string, error) {
		cancel()
		<-ctx.Done()

		return "", ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("after Ctrl-C: got %v", err)
	}
}
