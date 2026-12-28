package cli

import (
	"context"

	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/forge/github"
	"github.com/Ch00k/lgta/internal/forge/gitlab"
)

// connect returns the client for a configured forge, and its token, which git needs too.
func connect(ctx context.Context, cfg *config.Forge) (forge.Forge, string, error) {
	token, err := cfg.Token(ctx)
	if err != nil {
		return nil, "", misuseError{err}
	}

	client, err := newClient(cfg, token)
	if err != nil {
		return nil, "", err
	}

	return client, token, nil
}

func newClient(cfg *config.Forge, token string) (forge.Forge, error) {
	if cfg.Kind == forge.KindGitLab {
		return gitlab.New(cfg.Name, cfg.URL, token)
	}

	return github.New(cfg.Name, cfg.URL, token)
}
