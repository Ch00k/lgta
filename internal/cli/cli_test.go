package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/coordinate"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gittest"
)

const validConfig = `
[reviewers.claude]
agent = "claude"
auth = "subscription"
token_env = "CLAUDE_CODE_OAUTH_TOKEN"
model = "opus"

[review]
reviewers = ["claude"]
judge = "claude"
`

// TestRun checks the exit code, and what goes to stdout and to stderr, for what a user can type. Errors never go to
// stdout. The profile comes from a temporary directory.
func TestRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")

	if err := os.Mkdir(filepath.Join(home, "lgta"), 0o700); err != nil {
		t.Fatal(err)
	}

	broken := filepath.Join(home, "broken.toml")

	for path, content := range map[string]string{
		filepath.Join(home, "lgta", "personal.toml"): validConfig,
		broken: "[review]\nround = 3",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		args   string
		code   int
		stdout string
		stderr string
	}{
		{"version", 0, "lgta v1.2.3\n", ""},
		{"--version", 0, "lgta v1.2.3\n", ""},
		{"", 0, "Exit codes:", ""},
		{"review --help", 0, "--with reviewers", ""},
		{"completion bash", 0, "lgta", ""},

		{"revew", 2, "", `unknown command "revew"; did you mean review?`},
		{"frobnicate", 2, "", `unknown command "frobnicate"; see "lgta --help"`},
		{"version now", 2, "", `unexpected argument "now"`},
		{"review a b", 2, "", `unexpected argument "b"; see "lgta review --help"`},
		{"review --fast", 2, "", `unknown flag: --fast; see "lgta review --help"`},
		{"review --base main https://github.com/a/b/pull/1", 2, "", "use either a URL or --base"},
		{"review --base=", 2, "", "--base needs a branch"},
		{"review --base main", 2, "", "choose whose reviewers may see the code with --profile"},
		{"review --base main --profile other", 2, "", "no profile at " + home + "/lgta/other.toml"},
		{"review --profile=", 2, "", "--profile is empty"},
		{"review --with=", 2, "", "--with needs reviewers"},
		{"review --with claude, second", 2, "", "--with has an empty name or a space; write it like"},
		{"review --base main --profile personal --with gpt", 2, "", `there is no reviewer "gpt"; use "claude"`},
		{"review --profile " + broken, 2, "", "line 2: unknown key review.round"},
		{"review --profile " + home + "/none.toml", 2, "", "there is no profile"},

		{"show", 2, "", `a URL is needed, such as "lgta show https://`},
		{"show a b", 2, "", `unexpected argument "b"`},
		{"show https://example.com/1", 2, "", "no profile has a forge"},
		{"list all", 2, "", `unexpected argument "all"`},
		{"usage --since week", 2, "", `--since "week" must be like "7d" or "`},

		{"token", 2, "", `name the file, such as "lgta token personal-github-token"`},
		{"token a b", 2, "", `unexpected argument "b"`},

		{"login", 2, "", `name the agent: claude or codex`},
		{"login codex now", 2, "", `unexpected argument "now"`},
		{"login codex --profile wrk", 2, "", "no profile at " + home + "/lgta/wrk.toml"},
		{"login codex --profile " + home, 2, "", "is a directory"},
		{"login codex --profile=", 2, "", "--profile is empty"},
		{
			"login claude",
			2,
			"",
			"no reviewer in " + home + "/lgta/personal.toml has a Claude subscription with a token_file",
		},
		{"login pi", 2, "", "pi uses an API key"},
		{"login antigravity", 2, "", `cannot sign in to "antigravity"`},

		{
			"review --base main --profile personal",
			2,
			"",
			"variable CLAUDE_CODE_OAUTH_TOKEN (reviewers.claude.token_env) is not set",
		},
	}

	for _, test := range tests {
		t.Run(test.args, func(t *testing.T) {
			var stdout, stderr bytes.Buffer

			code := run(t.Context(), "v1.2.3", strings.Fields(test.args), &stdout, &stderr)
			if code != test.code {
				t.Errorf("got exit code %d, want %d", code, test.code)
			}

			checkOutput(t, "stdout", stdout.String(), test.stdout)
			checkOutput(t, "stderr", stderr.String(), test.stderr)
		})
	}
}

// checkOutput checks that a stream has the text, or that it is empty when no text is expected.
func checkOutput(t *testing.T, stream, got, want string) {
	t.Helper()

	if !strings.Contains(got, want) || (want == "" && got != "") {
		t.Errorf("got %q on %s, want %q", got, stream, want)
	}
}

// TestRunEmptyURL checks that an empty argument, such as an unset variable in a script, is not taken for no argument.
func TestRunEmptyURL(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run(t.Context(), "", []string{"review", "--dry-run", ""}, &stdout, &stderr)
	if code != exitMisuse || !strings.Contains(stderr.String(), "the URL is empty") {
		t.Errorf("got exit code %d and %q", code, stderr.String())
	}
}

// TestRunUnknownBase checks that a misspelled base counts as misuse.
func TestRunUnknownBase(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", home)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "x")

	path := filepath.Join(home, "config.toml")
	if err := os.WriteFile(path, []byte(validConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := gittest.New(t)
	gittest.Commit(t, dir, "Start", map[string]string{"a": "a\n"})
	t.Chdir(dir)

	var stdout, stderr bytes.Buffer

	code := run(t.Context(), "", []string{"review", "--base", "mian", "--profile", path}, &stdout, &stderr)
	if code != exitMisuse || !strings.Contains(stderr.String(), `no branch or commit "mian"`) {
		t.Errorf("got exit code %d and %q", code, stderr.String())
	}
}

// dockerBasics begins every script that stands in for the docker command. It also stands in for a proxy, which stays until
// its input closes.
const dockerBasics = `#!/bin/sh
case "$*" in
info*) echo '["name=seccomp,profile=builtin"]'; exit ;;
"start "*-proxy) echo '{"ready": true}'; exec cat ;;
esac
`

// fakeDocker stands in for the docker command. The prompt tells it whose container it starts: the judge's, which fails,
// the one that asks for the plan's limits, or the reviewer's.
const fakeDocker = dockerBasics + `case "$1" in
start)
	case "$(cat)" in
	*/findings.json*) echo "no judge today" >&2; exit 1 ;;
	"Reply with OK.") echo '{"type": "rate_limit_event", "rate_limit_info": {"unifiedWindows": {"five_hour": {}}}}' ;;
	*) echo '{"type": "result", "subtype": "success", "structured_output": {"findings": [{"file": "a", "start_line": 1,
		"end_line": 1, "side": "new", "severity": "major", "title": "Wrong letter", "body": "B", "suggestion": null
		}]}}' | tr -d '\n' ;;
	esac ;;
esac
`

// TestRunFailedJudge checks that a review of a branch whose judge fails prints its findings, as text and as JSON, and
// fails. The second time, a file is not committed.
func TestRunFailedJudge(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", home)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "x")
	t.Setenv("PATH", home+":"+os.Getenv("PATH"))

	path := filepath.Join(home, "config.toml")
	if err := os.WriteFile(path, []byte(validConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // it has to be executable
	if err := os.WriteFile(filepath.Join(home, "docker"), []byte(fakeDocker), 0o700); err != nil {
		t.Fatal(err)
	}

	dir := gittest.New(t)
	gittest.Commit(t, dir, "Start", map[string]string{"a": "a\n"})
	gittest.Run(t, dir, "", "switch", "--quiet", "--create", "work")
	gittest.Commit(t, dir, "Change", map[string]string{"a": "b\n"})
	t.Chdir(dir)

	for _, test := range []struct{ format, want string }{
		{"--json=false", "1. major: Wrong letter\n   a:1\n   found by claude, unchecked\n"},
		{"--json", `"unchecked": true`},
	} {
		format, want := test.format, test.want

		var stdout, stderr bytes.Buffer

		code := run(t.Context(), "", []string{"review", "--base", "main", "--profile", path, format}, &stdout, &stderr)
		if code != exitFailed {
			t.Errorf("%s: got exit code %d", format, code)
		}

		checkOutput(t, "stdout", stdout.String(), want)
		checkOutput(
			t,
			"stderr",
			stderr.String(),
			"Error: the review failed, because the judge claude did not check the findings",
		)
		checkOutput(t, "stderr", stderr.String(), "no judge today")

		const hint = "Uncommitted changes are not reviewed.\n"
		if strings.Contains(stderr.String(), hint) != (format == "--json") {
			t.Errorf("%s: got on stderr\n%s", format, stderr.String())
		}

		if err := os.WriteFile("new", nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRunInterrupted checks that a command that fails because of Ctrl-C reports only that.
func TestRunInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	var stdout, stderr bytes.Buffer

	code := run(ctx, "", []string{"review", "--profile", filepath.Join(t.TempDir(), "none.toml")}, &stdout, &stderr)
	if code != exitInterrupted || stderr.String() != "Interrupted.\n" {
		t.Errorf("got exit code %d and %q", code, stderr.String())
	}

	stderr.Reset()

	// What a posting that was stopped leaves behind matters nevertheless.
	err := &coordinate.PostingError{Err: errors.Join(ctx.Err(), &forge.LeftoverError{Advice: "drafts are left"})}
	if code := conclude(ctx, err, &stderr); code != exitInterrupted ||
		stderr.String() != "Interrupted.\nError: drafts are left\n" {
		t.Errorf("with something left behind: got exit code %d and %q", code, stderr.String())
	}
}

// TestVersionOrBuildInfo checks that a build without the Makefile still prints something.
func TestVersionOrBuildInfo(t *testing.T) {
	if got := versionOrBuildInfo(""); got == "" {
		t.Error("the version is empty")
	}
}

// TestStopWithClosedLog stops a process whose log nobody reads any more, as Ctrl-C does with "lgta doctor 2>&1 | tee
// log", and as a terminal does that closes. The process has to get to its end nevertheless, also when it gets SIGHUP once
// more.
func TestStopWithClosedLog(t *testing.T) {
	const variable = "LGTA_TEST_STOP"

	if os.Getenv(variable) != "" {
		ctx, stop := untilSignal()
		defer stop()

		fmt.Println("ready")
		<-ctx.Done()
		hangUp()

		stop()

		fmt.Fprintln(os.Stderr, "A line of the log")
		os.Exit(exitInterrupted)
	}

	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		//nolint:gosec // it is this test program
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), variable+"=1")

		log, err := cmd.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}

		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}

		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		if _, err := out.Read(make([]byte, 1)); err != nil {
			t.Fatal(err)
		}

		if err := errors.Join(log.Close(), cmd.Process.Signal(signal)); err != nil {
			t.Fatal(err)
		}

		if _ = cmd.Wait(); cmd.ProcessState.ExitCode() != exitInterrupted {
			t.Errorf("%s: the process ended with %s", signal, cmd.ProcessState)
		}
	}
}

// TestClosedOutput runs the whole program when nobody reads its output any more, as with "lgta review 2>&1 | head". A
// review is finished, posted and kept nevertheless. Other commands end at once.
func TestClosedOutput(t *testing.T) {
	configPath, address := setUpReview(t)

	docker := filepath.Join(filepath.Dir(configPath), "docker")
	//nolint:gosec // it has to be executable
	if err := os.WriteFile(docker, []byte(agreeingDocker), 0o700); err != nil {
		t.Fatal(err)
	}

	reader, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}

	defer func() { _ = output.Close() }()

	for _, test := range []struct{ args, want string }{
		{"review " + address, "exit status 0"},
		{"review --full --json " + address, "exit status 0"},
		{"list", "signal: broken pipe"},
		{"show " + address, "signal: broken pipe"},
	} {
		//nolint:gosec // it is this test program
		cmd := exec.CommandContext(t.Context(), os.Args[0], strings.Fields(test.args+" --profile "+configPath)...)
		cmd.Env = append(os.Environ(), programVariable+"=1")
		cmd.Stdout, cmd.Stderr = output, output

		if _ = cmd.Run(); cmd.ProcessState.String() != test.want {
			t.Errorf("%s: got %s, want %s", test.args, cmd.ProcessState, test.want)
		}
	}

	if got := runOK(t, "show", address, "--profile", configPath); !strings.Contains(got, "\nRound 2 of 3: ") ||
		!strings.Contains(got, "\nCovers the whole change.\n") {
		t.Errorf("got\n%s", got)
	}
}

// hangUp sends SIGHUP to this process.
func hangUp() { _ = syscall.Kill(os.Getpid(), syscall.SIGHUP) }

// TestHangupUnderNohup checks that a process goes on after SIGHUP when that was ignored at its start.
func TestHangupUnderNohup(t *testing.T) {
	const variable = "LGTA_TEST_NOHUP"

	if os.Getenv(variable) != "" {
		ctx, stop := untilSignal()
		defer stop()

		hangUp()

		select {
		case <-ctx.Done():
			os.Exit(exitInterrupted)
		case <-time.After(200 * time.Millisecond):
			os.Exit(exitOK)
		}
	}

	//nolint:gosec // as above
	cmd := exec.CommandContext(t.Context(), "sh", "-c", `trap "" HUP; exec "$0" "-test.run=^$1$"`, os.Args[0], t.Name())
	cmd.Env = append(os.Environ(), variable+"=1")

	if output, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, output)
	}
}
