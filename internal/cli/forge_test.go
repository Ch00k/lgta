package cli

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/forge/github"
	"github.com/Ch00k/lgta/internal/forge/gitlab"
)

// TestConnect checks that both kinds of forge give their own client with its token, and what is said without a token.
func TestConnect(t *testing.T) {
	t.Setenv("TEST_TOKEN", "secret-token")

	for kind, want := range map[forge.Kind]forge.Forge{
		forge.KindGitHub: &github.Client{},
		forge.KindGitLab: &gitlab.Client{},
	} {
		client, token, err := connect(t.Context(), &config.Forge{
			Name: "work", Kind: kind, URL: "https://git.example", TokenEnv: "TEST_TOKEN",
		})
		if err != nil || reflect.TypeOf(client) != reflect.TypeOf(want) || token != "secret-token" {
			t.Errorf("%s: got the client %T, the error %v and the wrong token or none", kind, client, err)
		}
	}

	_, _, err := connect(t.Context(), &config.Forge{Name: "work", Kind: forge.KindGitLab, TokenEnv: "TEST_UNSET"})
	if !errors.As(err, new(misuseError)) || !strings.Contains(err.Error(), "forges.work.token_env") {
		t.Errorf("got the error %v", err)
	}
}
