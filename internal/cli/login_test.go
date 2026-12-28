package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/config"
)

// signInScripts stand in for "docker create" and "docker start" of the container that signs in to Codex. The login goes
// into the directory that is mounted for it.
var signInScripts = map[string]string{
	"image.sh":  "exit 0",
	"create.sh": `echo "$*" | sed -n 's/.*src=\([^,]*\),dst=.codex .*/\1/p' >home; exit 0`,
	"start.sh": `printf 'Open \033[94mhttps://auth.openai.com/codex/device\033[0m\n'
		echo '{"tokens":{"id_token":"e30.e30.x","access_token":"a","refresh_token":"r"}}' >"$(cat home)/auth.json"
		exit 0`,
}

// TestLoginCodex signs in to Codex, with a script in the place of docker, and checks that the user sees what to do and
// that the login is where the reviewers of the profile look for it. The content of the file does not matter.
func TestLoginCodex(t *testing.T) {
	bin, err := filepath.Abs("../container/testdata")
	if err != nil {
		t.Fatal(err)
	}

	docker, data, home := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_DOCKER", docker)
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	for name, script := range signInScripts {
		if err := os.WriteFile(filepath.Join(docker, name), []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	login := func(wantCode int, args ...string) string {
		t.Helper()

		var stdout, stderr bytes.Buffer

		code := run(t.Context(), "", append([]string{"login", "codex"}, args...), &stdout, &stderr)
		if code != wantCode || stdout.String() != "" {
			t.Errorf("%q: got exit code %d and %q", args, code, stdout.String())
		}

		return stderr.String()
	}

	checkLogins := func(want ...string) {
		t.Helper()

		got, err := filepath.Glob(filepath.Join(data, "lgta", "auth", "codex", "*"))
		if err != nil {
			t.Fatal(err)
		}

		for i, path := range got {
			got[i] = filepath.Base(path)

			if _, err := os.Stat(filepath.Join(path, "auth.json")); err != nil {
				t.Error(err)
			}
		}

		if !slices.Equal(got, want) {
			t.Errorf("got the logins %q, want %q", got, want)
		}
	}

	checkOutput(t, "stderr", login(exitMisuse), "there is no profile in ")

	write := func(path string) {
		t.Helper()

		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte("?"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, "lgta", "personal.toml"))

	shown := login(exitOK)
	for _, want := range []string{
		`for profile "personal"`, "\nOpen https://auth.openai.com/codex/device\n", "Signed in.",
	} {
		checkOutput(t, "stderr", shown, want)
	}

	checkLogins("personal")

	write(filepath.Join(home, "lgta", "work.toml"))
	checkOutput(t, "stderr", login(exitMisuse), "choose a profile with --profile: personal or work")
	checkLogins("personal")

	checkOutput(t, "stderr", login(exitOK, "--profile", "work"), `for profile "work"`)
	checkLogins("personal", "work")

	elsewhere := filepath.Join(home, "work.toml")
	write(elsewhere)
	login(exitOK, "--profile", elsewhere)
	checkLogins("personal", "work", config.Name(elsewhere))
}

// signInDocker stands in for the container that signs in to Claude: after a link, it reads a code of five letters. It
// also reports the limits of the plan when it gets the prompt for that.
const signInDocker = dockerBasics + `case "$1" in
start)
	echo https://claude.ai/oauth/authorize?made=up
	case "$(head -c 5)" in
	right)
		echo sk-ant-oat01-012345678901234567890
		echo Store this token securely.
		;;
	Reply)
		cat >/dev/null
		echo '{"type": "rate_limit_event", "rate_limit_info": {"unifiedWindows": {"five_hour": {"utilization": 0.4}}}}'
		;;
	*) echo 'OAuth error: Invalid code.' ;;
	esac
	;;
esac
`

// TestLoginClaude signs in to Claude, with a script in the place of docker. The token replaces an earlier one, and a sign-in
// that fails leaves it.
func TestLoginClaude(t *testing.T) {
	const name = "personal-claude-token"

	m := newMachine(t, signInDocker)
	m.saveProfile(t, m.config)
	m.saveSecret(t, name)

	file, err := claudeTokenFile(m.config)
	if err != nil {
		t.Fatal(err)
	}

	signIn := func(answers string) (string, error) {
		var screen bytes.Buffer

		s := &setup{questions: newQuestions(strings.NewReader(answers), &screen)}
		err := s.signInToClaude(t.Context(), file)

		return screen.String(), err
	}

	if _, err := signIn("wrong\n"); err == nil || err.Error() != "the sign-in failed: Invalid code." {
		t.Errorf("a wrong code: got error %v", err)
	}

	if content, err := os.ReadFile(file.Path()); err != nil || string(content) != "right" {
		t.Errorf("a wrong code: got %q and error %v", content, err)
	}

	screen, err := signIn("\nright\n")
	if err != nil {
		t.Fatalf("%v in\n%s", err, screen)
	}

	checkOutput(
		t,
		"screen",
		screen,
		"Open this link to sign in to Claude:\nhttps://claude.ai/oauth/authorize?made=up\n"+
			"Paste the code from the browser (hidden): \n"+
			"Paste the code from the browser (hidden): \nSigned in.\n",
	)
	m.checkSaved(t, name, "sk-ant-oat01-012345678901234567890")
}

// TestLoginClaudeChoice checks that a profile with several Claude subscriptions gets a command for each, and that nobody
// but the user at a terminal can sign in.
func TestLoginClaudeChoice(t *testing.T) {
	m := newMachine(t, healthyDocker)
	m.saveProfile(t, m.config)

	login := func(want string) {
		t.Helper()

		var stdout, stderr bytes.Buffer

		if code := run(t.Context(), "", []string{"login", "claude"}, &stdout, &stderr); code != exitMisuse {
			t.Errorf("got exit code %d", code)
		}

		checkOutput(t, "stderr", stderr.String(), want)
	}

	login(`"lgta login" needs a terminal`)

	content, err := os.ReadFile(m.config)
	if err != nil {
		t.Fatal(err)
	}

	second := `
[reviewers.second]
agent = "claude"
auth = "subscription"
token_file = "another-token"
model = "opus"
`
	content = append(content, second...)
	if err := os.WriteFile(m.config, content, 0o600); err != nil { //nolint:gosec // the test's own
		t.Fatal(err)
	}

	login("choose a subscription: lgta token another-token or lgta token personal-claude-token")
}
