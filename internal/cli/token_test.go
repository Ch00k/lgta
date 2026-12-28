package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/config"
)

const profileWithFiles = `
[forges.server]
type = "github"
url = "SERVER"
token_file = "personal-server-token"

[reviewers.claude]
agent = "claude"
auth = "subscription"
token_file = "personal-claude-token"
model = "opus"

[reviewers.deepseek]
agent = "pi"
auth = "api-key"
key_file = "personal-deepseek-key"
model = "deepseek/deepseek-flash"

[review]
reviewers = ["claude"]
judge = "claude"
`

// saveProfile writes a profile that has all its secrets in files.
func (m machine) saveProfile(t *testing.T, path string) {
	t.Helper()

	content := strings.Replace(profileWithFiles, "SERVER", m.github, 1)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// replace answers the questions about the secret in the file, with one line for each answer, and returns what the user
// sees.
func (m machine) replace(t *testing.T, name string, answers ...string) (string, error) {
	t.Helper()

	files, err := config.LoadFiles(m.config)
	if err != nil {
		t.Fatal(err)
	}

	wanted, err := findSecret(files, name)
	if err != nil {
		t.Fatal(err)
	}

	var screen bytes.Buffer

	s := &setup{questions: newQuestions(strings.NewReader(strings.Join(answers, "\n")+"\n"), &screen)}
	err = s.replaceSecret(t.Context(), wanted)

	return screen.String(), err
}

func (m machine) checkSaved(t *testing.T, name, want string) {
	t.Helper()

	path := filepath.Join(m.authDir(), name)

	content, err := os.ReadFile(path) //nolint:gosec // the test's own
	if err != nil || string(content) != want+"\n" {
		t.Errorf("%s: got %q and error %v, want %q", name, content, err, want)
	}

	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%s: got %v and error %v", name, info, err)
	}
}

// TestToken saves the token of a forge, which is tried first, and then replaces it once the user agrees.
func TestToken(t *testing.T) {
	const name = "personal-server-token"

	m := newMachine(t, healthyDocker)
	m.saveProfile(t, m.config)

	screen, err := m.replace(t, name, "s3cret-wrong", "n", "s3cret two", "right")
	if err != nil {
		t.Fatalf("%v in\n%s", err, screen)
	}

	checkScreen(t, screen, "Create a token: "+m.github+"/settings/personal-access-tokens/new?",
		"The token does not work: ", "Paste only the token itself.\n", "Token works (ada).\nSaved "+name+"\n")

	if strings.Contains(screen, "s3cret") {
		t.Errorf("a secret is in\n%s", screen)
	}

	m.checkSaved(t, name, "right")

	screen, err = m.replace(t, name, "n")
	if err != nil {
		t.Fatal(err)
	}

	checkOutput(t, "screen", screen, "Replace the saved "+name+"? (y/n) [y]: ")
	m.checkSaved(t, name, "right")

	if _, err := m.replace(t, name, "", ""); err == nil || err.Error() != "nothing was saved" {
		t.Errorf("without a token: got error %v", err)
	}

	m.checkSaved(t, name, "right")

	if screen, err := m.replace(t, name, "", "other", "y"); err != nil {
		t.Errorf("%v in\n%s", err, screen)
	}

	m.checkSaved(t, name, "other")
}

// TestTokenKey saves an API key, which is not tried, because that costs money.
func TestTokenKey(t *testing.T) {
	const name = "personal-deepseek-key"

	m := newMachine(t, healthyDocker)
	m.saveProfile(t, m.config)

	screen, err := m.replace(t, name, "key")
	if err != nil {
		t.Fatal(err)
	}

	checkOutput(t, "screen", screen, "Paste the API key (hidden): \nSaved "+name+"\n")
	m.checkSaved(t, name, "key")
}

// TestTokenRefuses checks that lgta does not ask for a file that no profile names, whose name can be the secret itself,
// or without a terminal.
func TestTokenRefuses(t *testing.T) {
	m := newMachine(t, healthyDocker)
	m.saveProfile(t, m.config)

	for name, want := range map[string]string{
		"personal-claude-token": "needs a terminal",
		"ghp_s3cret":            "check its spelling",
		"personal-server-token": "needs a terminal",
	} {
		var stdout, stderr bytes.Buffer

		code := run(t.Context(), "", []string{"token", name}, &stdout, &stderr)
		if code != exitMisuse || !strings.Contains(stderr.String(), want) ||
			strings.Contains(stderr.String(), "s3cret") {
			t.Errorf("%s: got exit code %d and %q, want %q", name, code, stderr.String(), want)
		}
	}

	if _, err := os.Stat(m.authDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("something was saved: %v", err)
	}
}

// TestTokenAdvice checks that the doctor command names this command for each secret that it takes, with the option for a
// profile elsewhere, and the sign-in for Claude.
func TestTokenAdvice(t *testing.T) {
	m := newMachine(t, healthyDocker)
	m.saveProfile(t, m.config)

	checkScreen(
		t,
		m.doctor(t, exitFailed),
		"personal-server-token (forges.server.token_file) does not exist; run \"lgta token personal-server-token\"\n",
		"personal-deepseek-key (reviewers.deepseek.key_file) does not exist; run \"lgta token personal-deepseek-key\"\n",
		"personal-claude-token (reviewers.claude.token_file) does not exist; run \"lgta login claude --profile personal\"\n",
	)

	path := filepath.Join(m.home, "work.toml")
	m.saveProfile(t, path)

	checkScreen(t, m.doctor(t, exitFailed, "--profile", path),
		"run \"lgta token personal-server-token --profile '"+path+"'\"\n")
}
