package cli

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/gittest"
)

// healthyDocker stands in for the docker command. Its Claude Code reports what is used of the plan.
const healthyDocker = dockerBasics + `case "$1" in
start)
	cat >/dev/null
	echo x >>"$0.runs"
	echo '{"type": "rate_limit_event", "rate_limit_info": {"unifiedWindows": {
		"five_hour": {"utilization": 0.4}, "seven_day": {"utilization": 0.9, "resetsAt": 1798110600}}}}' | tr -d '\n'
	;;
esac
`

// machine is what the doctor command examines in a test.
type machine struct {
	home   string
	github string // its address
	config string // the path of the default profile
}

// newMachine sets up a machine with git, the docker command, Claude Code and a GitHub that knows one token and takes no
// commit statuses from it. The test is outside every repository.
func newMachine(t *testing.T, docker string) machine {
	t.Helper()

	home, bin := t.TempDir(), t.TempDir()
	m := machine{home: home, config: filepath.Join(home, ".config", "lgta", "personal.toml")}

	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(git, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}

	// The fake docker needs the tools of the system. No agent is in these directories.
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("TEST_TOKEN", "right")
	t.Chdir(home)

	for _, dir := range []string{filepath.Join(home, ".claude"), filepath.Dir(m.config)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	//nolint:gosec // it has to be executable
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0o700); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(answerDoctor))
	t.Cleanup(server.Close)
	m.github = server.URL

	return m
}

// answerDoctor is a GitHub with the repositories octo/app and octo/lib. The token "blind" works, but it
// sees only octo/app and may do nothing there.
func answerDoctor(w http.ResponseWriter, r *http.Request) {
	answer := func(status int, body string) {
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body) //nolint:gosec // nobody opens this in a browser
	}

	path := strings.TrimPrefix(r.URL.Path, "/api/v3")
	_, password, _ := r.BasicAuth()

	switch {
	case r.Header.Get("Authorization") == "Bearer blind" && path == "/user":
		answer(http.StatusOK, `{"login": "bob"}`)
	case r.Header.Get("Authorization") == "Bearer blind" && strings.HasPrefix(path, "/repos/octo/app/"):
		answer(http.StatusForbidden, `{"message": "Resource not accessible by personal access token"}`)
	case r.Header.Get("Authorization") == "Bearer blind" && path != "/repos/octo/app":
		answer(http.StatusNotFound, `{"message": "Not Found"}`)
	case r.Header.Get("Authorization") != "Bearer right" && password != "right" &&
		r.Header.Get("Authorization") != "Bearer blind":
		answer(http.StatusUnauthorized, `{"message": "Bad credentials"}`)
	case path == "/user":
		answer(http.StatusOK, `{"login": "ada"}`)
	case path == "/repos/octo/app", path == "/repos/octo/lib":
		answer(http.StatusOK, fmt.Sprintf(`{"full_name": %q, "permissions": {"push": true}}`,
			strings.TrimPrefix(path, "/repos/")))
	case strings.Contains(path, "/statuses/"):
		answer(http.StatusForbidden, `{"message": "Resource not accessible by personal access token"}`)
	case r.Method == http.MethodPost:
		answer(http.StatusUnprocessableEntity, `{"message": "Validation Failed"}`)
	case strings.HasPrefix(path, "/repos/octo/"):
		answer(http.StatusOK, "[]")
	case strings.HasSuffix(path, ".git/info/refs"):
		answer(http.StatusOK, "")
	default:
		answer(http.StatusNotFound, `{"message": "Not Found"}`)
	}
}

// configure writes the default profile, with the lines added to the section of the forge.
func (m machine) configure(t *testing.T, forge, more string) {
	t.Helper()

	content := fmt.Sprintf(`
[forges.work]
type = "github"
url = %q
token_env = "TEST_TOKEN"
%s

[reviewers.claude]
agent = "claude"
auth = "subscription"
token_env = "TEST_TOKEN"
model = "opus"

[review]
reviewers = ["claude"]
judge = "claude"
%s`, m.github, forge, more)

	if err := os.WriteFile(m.config, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// doctor runs the command and returns the checks, each as its state, name and message.
func (m machine) doctor(t *testing.T, wantCode int, args ...string) string {
	t.Helper()

	var stdout, stderr bytes.Buffer

	code := run(t.Context(), "", append([]string{"doctor", "--json"}, args...), &stdout, &stderr)
	if code != wantCode {
		t.Errorf("got exit code %d and %s", code, stderr.String())
	}

	var got struct {
		OK     bool    `json:"ok"`
		Checks []check `json:"checks"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("%v in %s", err, stdout.String())
	}

	if got.OK != (wantCode == exitOK) {
		t.Errorf("ok is %v with exit code %d", got.OK, code)
	}

	var text strings.Builder

	for _, c := range got.Checks {
		name := c.Name
		if c.Profile != nil && *c.Profile != "personal" {
			name = *c.Profile + ": " + name
		}

		fmt.Fprintf(&text, "%s %s: %s\n", c.State, name, c.Message)
	}

	return text.String()
}

func checkLines(t *testing.T, got string, want ...string) {
	t.Helper()

	for _, line := range want {
		if !strings.Contains("\n"+got, "\n"+line) {
			t.Errorf("%q is missing in\n%s", line, got)
		}
	}
}

// TestDoctor checks a machine on which only commit statuses and the skill are missing and the plan is nearly used up. That
// gives warnings, and the exit code stays 0.
func TestDoctor(t *testing.T) {
	m := newMachine(t, healthyDocker)
	m.configure(t, `repositories = ["octo/*", "octo/app"]`, `
[reviewers.deep]
agent = "claude"
auth = "subscription"
token_env = "TEST_TOKEN"
model = "opus"

[reviewers.key]
agent = "pi"
auth = "api-key"
key_env = "TEST_TOKEN"
model = "deepseek/deepseek-flash"
`)

	got := m.doctor(t, exitOK)
	checkLines(
		t,
		got,
		"ok profile: "+m.config+"\nreviewers: claude; judge: claude\n"+
			"limits: 3 rounds, 20 USD a day, 80% of 5 hours, 80% of the week\n",
		"ok git: 2.",
		"ok Docker: works\n",
		"ok database: ",
		"ok cache: works\n",
		"ok forges.work: token works (ada)",
		"ok forges.work, octo/app: token can read changes, read the code, post reviews, resolve threads\n",
		"warning forges.work, octo/app: token cannot write commit statuses: ",
		"warning reviewers.claude: token works; 40% of the 5-hour limit used, 90% of the weekly limit used, resets ",
		"warning reviewers.deep: token works; ",
		"ok reviewers.key: API key saved (not tried",
		"warning skill: missing for Claude Code; run \"lgta skill install\"",
		"warning skill: lgta is not in your PATH",
	)

	if want := " (review.max_weekly_percent is 80); reviews skip this reviewer; "; !strings.Contains(got, want) {
		t.Errorf("%q is missing in\n%s", want, got)
	}

	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}

	runs, err := os.ReadFile(docker + ".runs") //nolint:gosec // in the test's own directory
	if err != nil || string(runs) != "x\n" {
		t.Errorf("reviewers on one plan are asked once, not %q, %v", runs, err)
	}

	runOK(t, "skill", "install")
	checkLines(t, m.doctor(t, exitOK), "ok skill: installed for Claude Code")
}

// TestDoctorFiles checks the results of several files: what belongs to the machine is there once, a plan and a command that
// two files share are asked once, and a broken file does not stop the checks of the others.
func TestDoctorFiles(t *testing.T) {
	m := newMachine(t, healthyDocker)
	calls := filepath.Join(m.home, "calls")
	m.configure(t, `repositories = ["!octo/lib"]`, fmt.Sprintf(`
[reviewers.shared]
agent = "claude"
auth = "subscription"
token_command = "echo x >>'%s'; echo right"
model = "opus"
`, calls))

	content, err := os.ReadFile(m.config)
	if err != nil {
		t.Fatal(err)
	}

	dir := filepath.Dir(m.config)
	write := func(name, content string) {
		t.Helper()

		//nolint:gosec // the test's own file
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("second.toml", strings.Replace(string(content), `["!octo/lib"]`, `["octo/lib"]`, 1))

	got := m.doctor(t, exitOK, m.github+"/octo/lib")
	checkLines(t, got,
		"ok profile: "+m.config+"\nreviewers: claude",
		"ok second: profile: "+filepath.Join(dir, "second.toml")+"\nreviewers: claude",
		"not_checked forges.work, octo/lib: ",
		"ok second: forges.work, octo/lib: token can read changes",
		"warning reviewers.shared: token works; ", "warning second: reviewers.shared: token works; ")

	if strings.Count(got, "ok git: ") != 1 || strings.Contains(got, "several profiles") {
		t.Errorf("got\n%s", got)
	}

	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]string{docker + ".runs": "x\nx\n", calls: "x\n"} {
		if runs, err := os.ReadFile(path); err != nil || string(runs) != want { //nolint:gosec // the test's own file
			t.Errorf("%s: got %q, %v, want %q", path, runs, err, want)
		}
	}

	if got := m.doctor(t, exitOK, "--profile", "second"); strings.Contains(got, m.config) {
		t.Errorf("with --profile: got\n%s", got)
	}

	write("third.toml", strings.Replace(string(content), `["!octo/lib"]`, `["octo/*"]`, 1))
	checkLines(t, m.doctor(t, exitOK, m.github+"/octo/lib"),
		`warning profile: several profiles cover octo/lib: "second" and "third"; `)

	write("third.toml", "")
	checkLines(t, m.doctor(t, exitFailed), "ok forges.work: ", "problem third: profile: ",
		"not_checked third: forges and reviewers: ", "ok second: forges.work: ")
}

// TestDoctorSharedCommand checks that a command that gives the token of two reviewers runs once.
func TestDoctorSharedCommand(t *testing.T) {
	m := newMachine(t, healthyDocker)
	calls := filepath.Join(m.home, "calls")
	more := ""

	for _, name := range []string{"deep", "fast"} {
		more += fmt.Sprintf(`
[reviewers.%s]
agent = "claude"
auth = "subscription"
token_command = "echo x >>'%s'; echo right"
model = "opus"
`, name, calls)
	}

	m.configure(t, "", more)
	checkLines(t, m.doctor(t, exitOK), "warning reviewers.deep: token works; ",
		"warning reviewers.fast: token works; ")

	if got, err := os.ReadFile(calls); err != nil || string(got) != "x\n" { //nolint:gosec // the test's own file
		t.Errorf("got the calls %q, %v", got, err)
	}
}

// TestDoctorRepository checks for which repositories permissions are asked: that at the address, that of the current
// directory, and none when neither is known.
func TestDoctorRepository(t *testing.T) {
	m := newMachine(t, healthyDocker)
	m.configure(t, "", "")

	checkLines(
		t,
		m.doctor(t, exitOK),
		"not_checked forges.work: token permissions; to check them: lgta doctor "+m.github+"/owner/name",
	)
	checkLines(t, m.doctor(t, exitOK, m.github+"/octo/app/pull/7"), "ok forges.work, octo/app: ")
	checkLines(t, m.doctor(t, exitFailed, m.github+"/octo/other"), "problem forges.work, octo/other: ")

	m.configure(t, `repositories = ["ada/*"]`, "")
	checkLines(
		t,
		m.doctor(t, exitOK, m.github+"/octo/app"),
		"not_checked forges.work, octo/app: "+
			"the profile does not allow this repository",
	)

	// An exclusion wins over the name.
	m.configure(t, `repositories = ["octo/app", "octo/lib", "!octo/lib"]`, "")

	got := m.doctor(t, exitOK)
	checkLines(t, got, "ok forges.work, octo/app: ", "not_checked forges.work, octo/lib: the profile does not allow")

	if strings.Contains(got, "ok forges.work, octo/lib: ") {
		t.Errorf("a repository that is named and left out: got\n%s", got)
	}

	m.configure(t, "", "")

	dir := gittest.New(t)
	gittest.Run(t, dir, "", "remote", "add", "origin", m.github+"/octo/lib.git")
	t.Chdir(dir)
	checkLines(t, m.doctor(t, exitOK), "ok forges.work, octo/lib: ")

	if got := m.doctor(t, exitOK, m.github+"/octo/app"); strings.Contains(got, "octo/lib") {
		t.Errorf("the address does not replace the current directory:\n%s", got)
	}

	for _, address := range []string{"octo/app", ""} {
		if code := run(t.Context(), "", []string{"doctor", address}, io.Discard, io.Discard); code != exitMisuse {
			t.Errorf("%q: got exit code %d", address, code)
		}
	}
}

// TestDoctorSharedHost checks that with two tokens for one host, the one that can read changes in the repository is
// examined, as a review would use it.
func TestDoctorSharedHost(t *testing.T) {
	m := newMachine(t, healthyDocker)
	t.Setenv("TEST_BLIND", "blind")
	m.configure(
		t,
		"",
		fmt.Sprintf("[forges.another]\ntype = \"github\"\nurl = %q\ntoken_env = \"TEST_BLIND\"\n", m.github),
	)

	for _, repo := range []string{"octo/app", "octo/lib"} {
		checkLines(t, m.doctor(t, exitOK, m.github+"/"+repo), "ok forges.another: token works (bob)",
			"ok forges.work, "+repo+": token can read changes")
	}

	checkLines(t, m.doctor(t, exitFailed, m.github+"/octo/other"), "problem forges.another, octo/other: ")
}

// TestDoctorProblems breaks one thing after the other and checks that the rest is still examined.
func TestDoctorProblems(t *testing.T) {
	t.Run("no profile", func(t *testing.T) {
		m := newMachine(t, healthyDocker)

		if err := os.WriteFile(filepath.Join(filepath.Dir(m.config), "config.tml"), nil, 0o600); err != nil {
			t.Fatal(err)
		}

		checkLines(
			t,
			m.doctor(t, exitFailed),
			"problem profile: there is no profile in "+filepath.Dir(m.config),
			"warning profile: ignored, because the name does not end in .toml: config.tml\n",
			"ok git",
			"ok Docker",
			"ok database",
			"warning skill",
		)
	})

	t.Run("no Docker", func(t *testing.T) {
		m := newMachine(t, "#!/bin/sh\necho 'Cannot connect to the Docker daemon' >&2\nexit 1\n")
		m.configure(t, "", "")

		checkLines(t, m.doctor(t, exitFailed), "problem Docker: ", "ok forges.work: ",
			"not_checked reviewers.claude: token saved; the first review tries it")
	})

	t.Run("no image", func(t *testing.T) {
		m := newMachine(t, strings.Replace(healthyDocker, "start)", "image) exit 1 ;;\nbuild) exit 1 ;;\nstart)", 1))
		m.configure(t, "", "")

		checkLines(t, m.doctor(t, exitOK), "ok Docker: works; the first review takes a few minutes longer",
			"not_checked reviewers.claude: ")
	})

	t.Run("cache that cannot be written", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can write to every directory")
		}

		// A run with sudo creates the whole cache, or only what was not in it yet.
		for _, locked := range []string{"", "/runs", "/image.lock", "/clones/app.git.lock"} {
			m := newMachine(t, healthyDocker)
			m.configure(t, "", "")

			base := t.TempDir()
			cache := filepath.Join(base, "lgta")

			if err := os.MkdirAll(cache+"/clones", 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.Mkdir(cache+"/runs", 0o700); err != nil {
				t.Fatal(err)
			}

			for _, name := range []string{"/image.lock", "/clones/app.git.lock"} {
				if err := os.WriteFile(cache+name, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			if err := os.Chmod(cache+locked, 0o500); err != nil { //nolint:gosec // a directory needs the x
				t.Fatal(err)
			}

			// Otherwise the test's directory cannot be removed.
			t.Cleanup(func() { _ = os.Chmod(cache+locked, 0o700) }) //nolint:gosec // likewise

			t.Setenv("XDG_CACHE_HOME", base)
			checkLines(
				t,
				m.doctor(t, exitFailed),
				"problem cache: cannot write to "+cache+": open "+cache+locked,
				"ok forges.work: ",
			)
		}
	})

	t.Run("wrong tokens", func(t *testing.T) {
		m := newMachine(t, strings.Replace(healthyDocker, "start)", "start) echo refused >&2; exit 1 ;;\nunused)", 1))
		m.configure(t, "", `
[reviewers.codex]
agent = "codex"
auth = "subscription"
model = "gpt"

[reviewers.key]
agent = "claude"
auth = "api-key"
key_env = "TEST_UNSET"
model = "haiku"
`)
		t.Setenv("TEST_TOKEN", "expired-token")

		got := m.doctor(t, exitFailed)
		checkLines(t, got, "problem forges.work: ", "problem reviewers.claude: ",
			`problem reviewers.codex: there is no Codex login; run "lgta login codex --profile personal"`,
			"problem reviewers.key: the environment variable TEST_UNSET (reviewers.key.key_env) is not set")

		if strings.Contains(got, "expired-token") {
			t.Errorf("the token is in\n%s", got)
		}
	})
}

// TestDoctorInterrupted checks that no check is reported after the user has pressed Ctrl-C.
func TestDoctorInterrupted(t *testing.T) {
	m := newMachine(t, healthyDocker)
	m.configure(t, "", "")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var last check

	steps := newSteps(t.Context(), t.Output())
	defer steps.Close()

	d := &doctor{steps: steps, report: func(c check) {
		last = c

		if c.Name == "database" {
			cancel()
		}
	}}

	if err := d.examine(ctx, "", ""); !errors.Is(err, context.Canceled) {
		t.Errorf("got error %v", err)
	}

	if last.Name != "database" {
		t.Errorf("after Ctrl-C it still reports %+v", last)
	}
}

// TestDoctorText checks the lines for people: one for each check, with an indent for messages of several lines.
func TestDoctorText(t *testing.T) {
	m := newMachine(t, healthyDocker)
	if err := os.WriteFile(m.config, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer

	code := run(t.Context(), "", []string{"doctor"}, &stdout, &stderr)
	if code != exitFailed || stderr.String() != "Error: problems found: 1\n" {
		t.Errorf("got exit code %d and %q", code, stderr.String())
	}

	checkLines(t, stdout.String(), "problem      personal: profile: ", "             type = \"github\"\n", "\n",
		"ok           git: ", "not checked  personal: forges and reviewers: ")
}

// TestDoctorHiddenVariable checks the warning about the variable that Claude Code keeps from the commands it runs, and
// what is said when that has happened.
func TestDoctorHiddenVariable(t *testing.T) {
	m := newMachine(t, healthyDocker)
	m.configure(t, "", `
[reviewers.hidden]
agent = "claude"
auth = "subscription"
token_env = "CLAUDE_CODE_OAUTH_TOKEN"
model = "opus"
`)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "right")
	checkLines(t, m.doctor(t, exitOK), "warning reviewers.hidden: Claude Code cannot use this reviewer")

	t.Setenv("CLAUDECODE", "1")

	if output := m.doctor(t, exitOK); strings.Contains(output, "Claude Code cannot use") {
		t.Errorf("below Claude Code, with the token: got\n%s", output)
	}

	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	checkLines(t, m.doctor(t, exitFailed),
		"problem reviewers.hidden: reviewers.hidden.token_env names CLAUDE_CODE_OAUTH_TOKEN, which Claude Code hides")
}
