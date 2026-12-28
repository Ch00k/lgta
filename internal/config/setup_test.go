package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
)

// simpleSetup is one account on GitHub and one Claude subscription.
func simpleSetup() Setup {
	return Setup{
		Forges: []*Forge{
			{Name: "github", Kind: forge.KindGitHub, URL: "https://github.com", TokenFile: "personal-github-token"},
		},
		Reviewers: []*Reviewer{{
			Name: "claude", Agent: agent.KindClaude, Auth: agent.AuthSubscription, TokenFile: "personal-claude-token",
			Model: "opus", Effort: "high",
		}},
		DefaultReviewers: []string{"claude"},
		Judge:            "claude",
	}
}

// TestSetupWrite checks that the simplest setup gives the example in the documentation, in a file that only the user can
// read, and that Load reads the same from it.
func TestSetupWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "lgta", "config.toml")

	written, err := simpleSetup().Write(path)
	if err != nil {
		t.Fatal(err)
	}

	content, err := os.ReadFile(path) //nolint:gosec // in the test's own directory
	if err != nil || string(content) != example {
		t.Errorf("got %v and\n%s", err, content)
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("got %v, %v", info.Mode(), err)
	}

	loaded, err := Load(path)
	if err != nil || !reflect.DeepEqual(loaded, written) {
		t.Errorf("got %+v, %v, want %+v", loaded, err, written)
	}

	checkFiles(t, filepath.Dir(path), "config.toml")
}

// TestSetupSignIn checks that the file names the command that signs in for this profile and no other.
func TestSetupSignIn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/c")

	text := Setup{Reviewers: []*Reviewer{{
		Name: "codex", Agent: agent.KindCodex, Auth: agent.AuthSubscription, Model: "gpt",
	}}}.text("/c/lgta/work.toml")
	if !strings.Contains(text, `# "lgta login codex --profile work" signs in. `) {
		t.Errorf("got\n%s", text)
	}
}

// TestSetupSignInElsewhere checks that the path of a file outside the directory cannot break the file.
func TestSetupSignInElsewhere(t *testing.T) {
	chosen := simpleSetup()
	chosen.Reviewers = append(chosen.Reviewers, &Reviewer{
		Name: "codex", Agent: agent.KindCodex, Auth: agent.AuthSubscription, Model: "gpt",
	})

	path := filepath.Join(t.TempDir(), "a\nb", "work.toml")
	if _, err := chosen.Write(path); err != nil {
		t.Error(err)
	}
}

// TestSetupQuotes checks that a value with characters that mean something in TOML survives.
func TestSetupQuotes(t *testing.T) {
	const command = `pass show "a\b" | sed 's/#.*$//' # é`

	chosen := simpleSetup()
	chosen.Forges[0].TokenFile, chosen.Forges[0].TokenCommand = "", command

	cfg, err := chosen.Write(filepath.Join(t.TempDir(), "config.toml"))
	if err != nil || cfg.Forges["github"].TokenCommand != command {
		t.Errorf("got %+v, %v", cfg, err)
	}
}

// TestSetupWriteRefuses checks that an existing file and a wrong setup leave everything as it was.
func TestSetupWriteRefuses(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")

	wrong := simpleSetup()
	wrong.Judge = "gpt"

	if _, err := wrong.Write(path); err == nil || !strings.Contains(err.Error(), `there is no reviewer "gpt"`) {
		t.Errorf("wrong setup: got error %v", err)
	}

	checkFiles(t, dir)

	if err := os.WriteFile(path, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := simpleSetup().Write(path); err == nil || !strings.Contains(err.Error(), "created in the meantime") {
		t.Errorf("existing file: got error %v", err)
	}

	if content, err := os.ReadFile(path); err != nil || string(content) != "mine" { //nolint:gosec // as above
		t.Errorf("the file is now %q, %v", content, err)
	}

	checkFiles(t, dir, "config.toml")
}

func checkFiles(t *testing.T, dir string, want ...string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("the directory has %q, want %q", got, want)
	}
}

// TestCheck checks that a section on its own gives its first problem without the name of the setting.
func TestCheck(t *testing.T) {
	chosen := simpleSetup()
	if err := chosen.Forges[0].Check(); err != nil {
		t.Error(err)
	}

	if err := chosen.Reviewers[0].Check(); err != nil {
		t.Error(err)
	}

	chosen.Forges[0].URL = "http://git.example.com"
	if err := chosen.Forges[0].Check(); err == nil ||
		err.Error() != "use https, because http is not encrypted" {
		t.Errorf("got error %v", err)
	}

	chosen.Reviewers[0].Model = ""
	if err := chosen.Reviewers[0].Check(); err == nil || !strings.HasPrefix(err.Error(), "missing; set it to a model") {
		t.Errorf("got error %v", err)
	}
}
