package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
)

// TestSecretsResolve checks that each kind of source gives its secret without the whitespace around it.
func TestSecretsResolve(t *testing.T) {
	t.Setenv("LGTA_TEST_SECRET", " from-env\n")

	credential := func(r Reviewer) func(context.Context) (string, error) {
		return func(ctx context.Context) (string, error) { return r.Credential(ctx, &SecretCommands{}) }
	}

	tests := []struct {
		name    string
		resolve func(context.Context) (string, error)
		want    string
	}{
		{"forge variable", (&Forge{TokenEnv: "LGTA_TEST_SECRET"}).Token, "from-env"},
		{"forge command", (&Forge{TokenCommand: "echo ' from-command '"}).Token, "from-command"},
		{"forge command with a helper", (&Forge{TokenCommand: "echo from-command; sleep 5 &"}).Token, "from-command"},
		{"reviewer token", credential(Reviewer{TokenEnv: "LGTA_TEST_SECRET"}), "from-env"},
		{"reviewer key", credential(Reviewer{KeyCommand: `echo "$LGTA_TEST_SECRET" | tr e E`}), "from-Env"},
		{"login kept by lgta", credential(Reviewer{}), ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got, err := test.resolve(t.Context()); err != nil || got != test.want {
				t.Errorf("got %q and error %v, want %q", got, err, test.want)
			}
		})
	}
}

// TestSecretsFail checks that each failure names the setting, and never the output or the values of the settings.
func TestSecretsFail(t *testing.T) {
	t.Setenv("LGTA_TEST_EMPTY", " ")

	tests := []struct {
		name  string
		forge Forge
		err   string
	}{
		{"not set", Forge{TokenEnv: "s3cret"}, "that forges.x.token_env names is not set"},
		{"no name of a variable", Forge{TokenEnv: "S3CRET-7"}, "that forges.x.token_env names is not set"},
		{
			"empty",
			Forge{TokenEnv: "LGTA_TEST_EMPTY"},
			"variable LGTA_TEST_EMPTY (forges.x.token_env) is not set",
		},
		{"command fails", Forge{TokenCommand: "echo s3cret; echo s3cret >&2; exit 3"}, "failed with exit status 3"},
		{"no output", Forge{TokenCommand: "echo s3cret >&2"}, "the command in forges.x.token_command printed nothing"},
		{
			"several words or lines",
			Forge{TokenCommand: "echo s3cret; echo s3cret"},
			"forges.x.token_command gives several words or lines",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.forge.Name = "x"

			value, err := test.forge.Token(t.Context())
			if value != "" || err == nil || !strings.Contains(err.Error(), test.err) {
				t.Fatalf("got %q and error %v, want an error with %q", value, err, test.err)
			}

			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("the error shows a secret: %v", err)
			}
		})
	}
}

// TestSecretCommandsRunOnce checks that a command that several reviewers share runs once, whether it works or fails, and
// that each error names the setting of its own reviewer.
func TestSecretCommandsRunOnce(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	commands := &SecretCommands{}

	for _, test := range []struct{ command, err string }{
		{fmt.Sprintf("echo x >>'%s'; echo token", calls), ""},
		{fmt.Sprintf("echo x >>'%s'; exit 3", calls), ".token_command failed with exit status 3"},
	} {
		if err := os.WriteFile(calls, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		for _, name := range []string{"first", "second"} {
			value, err := (&Reviewer{Name: name, TokenCommand: test.command}).Credential(t.Context(), commands)

			if test.err == "" && (err != nil || value != "token") {
				t.Errorf("%s: got %q and error %v", name, value, err)
			}

			if test.err != "" && (err == nil || !strings.Contains(err.Error(), "reviewers."+name+test.err)) {
				t.Errorf("%s: got error %v, want %q", name, err, test.err)
			}
		}

		if got, err := os.ReadFile(calls); err != nil || string(got) != "x\n" { //nolint:gosec // the test's own file
			t.Errorf("%s: got the calls %q, %v", test.command, got, err)
		}
	}
}

// TestSecretCommandStops checks that a command that hangs is ended by the time limit and by cancellation, also when a
// process it started keeps the output open.
func TestSecretCommandStops(t *testing.T) {
	const hang = "echo s3cret; sleep 30 & sleep 30"

	start := time.Now()

	_, err := resolveSecret(
		t.Context(),
		&SecretCommands{},
		"x",
		source{command: hang},
		nil,
		50*time.Millisecond,
	)
	if err == nil || !strings.Contains(err.Error(), "did not finish within 50ms") {
		t.Errorf("time limit: got error %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	_, err = resolveSecret(ctx, &SecretCommands{}, "x", source{command: hang}, nil, time.Minute)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancellation: got error %v", err)
	}

	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("stopping took %s", took)
	}
}

// TestPlan checks which reviewers share a subscription.
func TestPlan(t *testing.T) {
	claude := Reviewer{Name: "a", Agent: agent.KindClaude, Auth: agent.AuthSubscription, TokenEnv: "A", Model: "opus"}
	same := Reviewer{Name: "b", Agent: agent.KindClaude, Auth: agent.AuthSubscription, TokenEnv: "A", Model: "haiku"}
	other := Reviewer{Name: "c", Agent: agent.KindClaude, Auth: agent.AuthSubscription, TokenCommand: "A"}
	file := Reviewer{Name: "f", Agent: agent.KindClaude, Auth: agent.AuthSubscription, TokenFile: "A"}
	elsewhere := claude
	elsewhere.File = "/c/work.toml"
	codex := Reviewer{Name: "d", File: "/c/personal.toml", Agent: agent.KindCodex, Auth: agent.AuthSubscription}
	sameCodex, otherCodex := codex, codex
	sameCodex.Name, otherCodex.File = "g", "/c/work.toml"
	key := Reviewer{Name: "e", Agent: agent.KindClaude, Auth: agent.AuthAPIKey, KeyEnv: "A"}

	if claude.Plan() == "" || claude.Plan() != same.Plan() || claude.Plan() != elsewhere.Plan() ||
		codex.Plan() != sameCodex.Plan() {
		t.Error("two reviewers with the same token or login have different plans")
	}

	if claude.Plan() == other.Plan() || claude.Plan() == file.Plan() || claude.Plan() == codex.Plan() ||
		codex.Plan() == "" || codex.Plan() == otherCodex.Plan() ||
		key.Plan() != "" {
		t.Error("different subscriptions count as one, or an API key as a subscription")
	}
}
