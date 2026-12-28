package claude

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/container"
)

const (
	// typingPause is between the code and Enter. Together, Claude Code would take both for a pasted text.
	typingPause = 500 * time.Millisecond

	signInError = "OAuth error: "
)

// signInHosts are the servers that "claude setup-token" needs. The user opens the page on claude.ai in a browser.
var signInHosts = []string{"api.anthropic.com", "platform.claude.com"}

var (
	signInLink = regexp.MustCompile(`https://claude\.(?:ai|com)/\S+`)
	planToken  = regexp.MustCompile(`sk-ant-oat[0-9]+-[A-Za-z0-9_-]{20,}`)

	// Claude Code moves the cursor to a column instead of printing a space.
	cursorColumn = regexp.MustCompile(`\x1b\[[0-9]*G`)
	// terminalCode matches everything else that is for the terminal, such as colours and the address behind a link.
	terminalCode = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b\[[0-9;?<>=]*[A-Za-z]|\x1b.|\r`)
)

var errSignedIn = errors.New("the token is there")

// SignIn lets the user create a token for a subscription with "claude setup-token", and returns it. The function ask
// shows the link that the user opens, and returns the code that the browser shows then.
func SignIn(
	ctx context.Context,
	runner runner,
	ask func(ctx context.Context, link string) (code string, err error),
) (string, error) {
	var asking sync.WaitGroup
	defer asking.Wait()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	input, keyboard := io.Pipe()
	defer func() { _ = keyboard.Close() }()

	answer := func(link string) {
		code, err := ask(ctx, link)
		if err == nil {
			err = typeCode(ctx, keyboard, code)
		}

		if err != nil {
			cancel(err)
		}
	}

	token, hasAsked := "", false

	err := runner.Run(ctx, container.Task{
		// It needs a terminal, one that is wide enough for the link and the token.
		Command: []string{
			"script", "--quiet", "--return", "--command", "stty cols 1000 rows 50; claude setup-token", "/dev/null",
		},
		HoldStdin: true,
		Input:     input,
		Env:       environment,
		Hosts:     signInHosts,
		Output: func(line []byte) error {
			text := terminalCode.ReplaceAllString(cursorColumn.ReplaceAllString(string(line), " "), "")

			// More lines follow the one with the token.
			if found := planToken.FindString(text); found != "" {
				token = found
				return errSignedIn
			}

			if _, problem, failed := strings.Cut(text, signInError); failed {
				return fmt.Errorf("the sign-in failed: %s", agent.Excerpt(problem))
			}

			if link := signInLink.FindString(text); link != "" && !hasAsked {
				hasAsked = true

				asking.Go(func() { answer(link) })
			}

			return nil
		},
	})

	switch {
	case errors.Is(err, errSignedIn):
		return token, nil
	case ctx.Err() != nil:
		return "", context.Cause(ctx)
	case err != nil:
		return "", err
	default:
		return "", errors.New("the sign-in ended without a token; try again")
	}
}

func typeCode(ctx context.Context, keyboard io.Writer, code string) error {
	if _, err := io.WriteString(keyboard, code); err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(typingPause):
	}

	_, err := io.WriteString(keyboard, "\r")

	return err
}
