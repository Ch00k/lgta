package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
)

// secretCommandTimeout leaves time to confirm a password manager's prompt.
const secretCommandTimeout = time.Minute

// HiddenVariable is one that Claude Code does not pass on to the commands that it runs. Reviews that it starts cannot read
// a token from it.
const HiddenVariable = "CLAUDE_CODE_OAUTH_TOKEN"

// SecretCommands runs the commands that print secrets. It runs each one once and keeps what came of it, because a password
// manager can ask the user every time. The zero value is ready to use.
type SecretCommands struct {
	results map[string]commandResult // by the command
}

type commandResult struct {
	output string
	err    error
}

func (c *SecretCommands) run(ctx context.Context, command string, timeout time.Duration) (string, error) {
	result, ok := c.results[command]
	if !ok {
		result.output, result.err = runSecretCommand(ctx, command, timeout)

		if c.results == nil {
			c.results = map[string]commandResult{}
		}

		c.results[command] = result
	}

	return result.output, result.err
}

// source says where a secret is. Only one of its fields is set, or none.
type source struct {
	file     string // in AuthDir
	variable string
	command  string
}

func (f *Forge) token() source { return source{f.TokenFile, f.TokenEnv, f.TokenCommand} }

func (r *Reviewer) token() source { return source{r.TokenFile, r.TokenEnv, r.TokenCommand} }

func (r *Reviewer) key() source { return source{r.KeyFile, r.KeyEnv, r.KeyCommand} }

// Token returns the token for the forge's API and for fetching its repositories.
func (f *Forge) Token(ctx context.Context) (string, error) {
	return resolveSecret(ctx, &SecretCommands{}, "forges."+f.Name+".token", f.token(), saveWithLgta(f.File),
		secretCommandTimeout)
}

// Credential returns the subscription token or the API key, whichever Auth asks for. It is empty for a Codex
// subscription, whose login lgta keeps in a file.
func (r *Reviewer) Credential(ctx context.Context, commands *SecretCommands) (string, error) {
	section := "reviewers." + r.Name

	switch {
	case r.key() != source{}:
		return resolveSecret(ctx, commands, section+".key", r.key(), saveWithLgta(r.File), secretCommandTimeout)
	case r.token() != source{}:
		return resolveSecret(ctx, commands, section+".token", r.token(), r.howToSignIn, secretCommandTimeout)
	default:
		return "", nil
	}
}

func (r *Reviewer) howToSignIn(string) string { return `run "` + ClaudeSignIn(r.File) + `"` }

// Plan returns a text that is the same for all reviewers on one subscription, or nothing for a reviewer on an API key.
// It is made of where the credential comes from, not of the credential. The login of Codex belongs to the name of the
// profile.
func (r *Reviewer) Plan() string {
	if r.Auth != agent.AuthSubscription {
		return ""
	}

	if r.Agent == agent.KindCodex {
		return fmt.Sprintf("%s\x00%s", r.Agent, Name(r.File))
	}

	return fmt.Sprintf("%s\x00%s\x00%s\x00%s", r.Agent, r.TokenFile, r.TokenEnv, r.TokenCommand)
}

// IsVariable reports whether a text is probably the name of a variable, and not a secret that somebody has put there by
// mistake: tokens and keys have small letters.
func IsVariable(text string) bool { return variablePattern.MatchString(text) }

var variablePattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

// resolveSecret reads the secret from its source. The function howToSave says how to save one in a file of lgta. The errors
// name the setting and leave out its value if that can be the secret itself.
func resolveSecret(
	ctx context.Context,
	commands *SecretCommands,
	setting string,
	from source,
	howToSave func(name string) string,
	timeout time.Duration,
) (string, error) {
	var (
		value string
		err   error
	)

	switch {
	case from.file != "":
		setting += "_file"
		value, err = readSecretFile(setting, from.file, howToSave)
	case from.variable != "":
		setting += "_env"
		value, err = readVariable(setting, from.variable)
	default:
		setting += "_command"

		value, err = commands.run(ctx, from.command, timeout)
		if err != nil {
			err = fmt.Errorf("the command in %s %w; run it in a terminal to see why", setting, err)
		} else if strings.TrimSpace(value) == "" {
			err = fmt.Errorf("the command in %s printed nothing; run it in a terminal to see why", setting)
		}
	}

	if err != nil {
		return "", err
	}

	value = strings.TrimSpace(value)
	if !IsOneWord(value) {
		return "", fmt.Errorf("%s gives several words or lines, not only the secret", setting)
	}

	return value, nil
}

// IsOneWord reports whether a text can be a token or an API key, without whitespace around it.
func IsOneWord(value string) bool { return value != "" && !strings.ContainsAny(value, " \t\r\n\x00") }

func readVariable(setting, variable string) (string, error) {
	value := os.Getenv(variable)

	switch {
	case strings.TrimSpace(value) != "":
		return value, nil
	case variable == HiddenVariable && os.Getenv("CLAUDECODE") != "":
		return "", fmt.Errorf("%s names %s, which Claude Code hides; use another variable, such as "+
			"LGTA_CLAUDE_TOKEN", setting, HiddenVariable)
	case IsVariable(variable):
		return "", fmt.Errorf("the environment variable %s (%s) is not set",
			variable, setting)
	default:
		return "", fmt.Errorf("the environment variable that %s names is not set", setting)
	}
}

// runSecretCommand returns what the command prints. Its errors never contain any of the output.
func runSecretCommand(ctx context.Context, command string, timeout time.Duration) (string, error) {
	limited, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var output bytes.Buffer

	cmd := exec.CommandContext(limited, "sh", "-c", command)
	cmd.Stdout = &output
	// A process that the command left behind can hold the pipe open after the shell is gone. If the shell succeeded, that
	// gives ErrWaitDelay, and the output is complete.
	cmd.WaitDelay = time.Second

	err := cmd.Run()

	var exit *exec.ExitError

	switch {
	case ctx.Err() != nil:
		return "", fmt.Errorf("was stopped: %w", ctx.Err())
	case limited.Err() != nil:
		return "", fmt.Errorf("did not finish within %s", timeout)
	case errors.As(err, &exit):
		return "", fmt.Errorf("failed with %s", exit.ProcessState)
	case err != nil && !errors.Is(err, exec.ErrWaitDelay):
		return "", fmt.Errorf("failed: %w", err)
	}

	return output.String(), nil
}
