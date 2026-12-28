package agents

import (
	"cmp"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/container"
)

// TestNew checks which reviewers give an agent, and the errors of the others, which never contain the credential.
func TestNew(t *testing.T) {
	const variable, credential = "LGTA_TEST_TOKEN", "made-up-credential"

	t.Setenv(variable, credential)
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	tests := []struct {
		name     string
		reviewer config.Reviewer
		want     string // in the error; empty when it works
	}{
		{"claude", config.Reviewer{Agent: agent.KindClaude, TokenEnv: variable}, ""},
		{
			"unknown effort",
			config.Reviewer{Agent: agent.KindClaude, TokenEnv: variable, Effort: "huge"},
			"reviewers.r: ",
		},
		{
			"no token",
			config.Reviewer{Agent: agent.KindClaude, TokenEnv: "LGTA_TEST_UNSET"},
			"reviewers.r.token_env",
		},
		{"codex", config.Reviewer{Agent: agent.KindCodex, Auth: agent.AuthAPIKey, KeyEnv: variable}, ""},
		{
			"codex without a login",
			config.Reviewer{Agent: agent.KindCodex},
			`reviewers.r: there is no Codex login; run "lgta login codex --profile '/x/work.toml'"`,
		},
		{
			"pi",
			config.Reviewer{
				Agent:  agent.KindPi,
				Auth:   agent.AuthAPIKey,
				Model:  "deepseek/deepseek-flash",
				KeyEnv: variable,
			},
			"",
		},
		{
			"unsupported provider",
			config.Reviewer{Agent: agent.KindPi, Auth: agent.AuthAPIKey, Model: "azure/gpt-6.2-sol", KeyEnv: variable},
			"reviewers.r: pi needs more than an API key",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.reviewer.Name, test.reviewer.File = "r", "/x/work.toml"
			test.reviewer.Auth = cmp.Or(test.reviewer.Auth, agent.AuthSubscription)
			test.reviewer.Model = cmp.Or(test.reviewer.Model, "haiku")

			created, err := New(
				t.Context(),
				container.New(t.TempDir(), t.Output()),
				&config.SecretCommands{},
				&test.reviewer,
			)

			switch {
			case test.want == "" && (err != nil || created == nil):
				t.Errorf("got %v", err)
			case test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)):
				t.Errorf("got %v, want %q", err, test.want)
			case err != nil && strings.Contains(err.Error(), credential):
				t.Errorf("the credential is in: %v", err)
			}
		})
	}
}

// TestCodexLogin checks that a file has its login under its own name, that no other file gets it, and that a login from
// before there were several files is not used.
func TestCodexLogin(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_CONFIG_HOME", "/c")

	codexDir := filepath.Join(data, "lgta", "auth", "codex")
	if err := os.MkdirAll(filepath.Join(codexDir, "personal"), 0o700); err != nil {
		t.Fatal(err)
	}

	const tokens = `{"tokens":{"id_token":"e30.e30.x","access_token":"a","refresh_token":"r"}}`

	for _, dir := range []string{codexDir, filepath.Join(codexDir, "personal")} {
		if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(tokens), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for file, want := range map[string]string{ // in the error; empty when there is a login
		"/c/lgta/personal.toml": "",
		"/c/lgta/work.toml":     `there is no Codex login; run "lgta login codex --profile work"`,
		"/c/personal.toml":      `there is no Codex login; run "lgta login codex --profile '/c/personal.toml'"`,
		"/c/lgta/...toml":       "the name of a profile can have only",
		"":                      "the name of a profile can have only",
	} {
		_, err := New(t.Context(), container.New(t.TempDir(), t.Output()), &config.SecretCommands{}, &config.Reviewer{
			Name: "r", File: file, Agent: agent.KindCodex, Auth: agent.AuthSubscription,
		})
		if (err != nil) != (want != "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", file, err, want)
		}
	}
}
