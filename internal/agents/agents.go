// Package agents sets up the agent that a reviewer in the profile describes.
package agents

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/agent/claude"
	"github.com/Ch00k/lgta/internal/agent/codex"
	"github.com/Ch00k/lgta/internal/agent/pi"
	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/container"
)

// New returns the reviewer's agent, which runs in containers of the runner. It reads the reviewer's credential, which
// can start a command that asks the user to confirm.
func New(
	ctx context.Context,
	runner *container.Runner,
	commands *config.SecretCommands,
	reviewer *config.Reviewer,
) (agent.Agent, error) {
	credential, err := reviewer.Credential(ctx, commands)
	if err != nil {
		return nil, err
	}

	var created agent.Agent

	switch reviewer.Agent {
	case agent.KindClaude:
		created, err = claude.New(runner, claude.Options{
			Model:      reviewer.Model,
			Effort:     reviewer.Effort,
			Auth:       reviewer.Auth,
			Credential: credential,
		})
	case agent.KindCodex:
		created, err = newCodex(runner, reviewer, credential)
	case agent.KindPi:
		created, err = pi.New(runner, pi.Options{
			Model:      reviewer.Model,
			Effort:     reviewer.Effort,
			Credential: credential,
		})
	}

	if err != nil {
		return nil, fmt.Errorf("reviewers.%s: %w", reviewer.Name, err)
	}

	return created, nil
}

func newCodex(runner *container.Runner, reviewer *config.Reviewer, key string) (*codex.Codex, error) {
	login, err := CodexLogin(reviewer.File)
	if err != nil {
		return nil, err
	}

	return codex.New(runner, codex.Options{
		Model:  reviewer.Model,
		Effort: reviewer.Effort,
		Auth:   reviewer.Auth,
		APIKey: key,
		Login:  login,
	})
}

// CodexLogin returns the login that all reviewers with a Codex subscription in the profile at the path share. It
// belongs to the name of the profile.
func CodexLogin(file string) (*codex.Login, error) {
	name := config.Name(file)

	// The name of a profile that has not been loaded can lead to another directory.
	if err := config.CheckName(name); err != nil {
		return nil, err
	}

	dir, err := config.AuthDir()
	if err != nil {
		return nil, err
	}

	return codex.NewLogin(filepath.Join(dir, "codex", name), CodexSignIn(file)), nil
}

// CodexSignIn returns the command that signs in to Codex for the profile at the path.
func CodexSignIn(file string) string { return "lgta login codex " + config.Option(file) }
