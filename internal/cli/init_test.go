package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/forge"
)

// newComputer is a machine without a profile and with no agent installed.
func newComputer(t *testing.T) machine {
	t.Helper()

	m := newMachine(t, healthyDocker)

	// The directory of the agents in a real home directory would make them count as installed.
	if err := os.Remove(filepath.Join(m.home, ".claude")); err != nil {
		t.Fatal(err)
	}

	// Nothing may be left behind, so the directory of the profile is not there yet either.
	if err := os.RemoveAll(filepath.Join(m.home, ".config")); err != nil {
		t.Fatal(err)
	}

	return m
}

// answer runs the questions for the default profile, with one line for each answer, and returns what the user sees.
func (m machine) answer(t *testing.T, answers ...string) (string, error) {
	t.Helper()
	return answerFor(t, m.config, answers...)
}

// answerFor does what answer does, for a profile at the path. If that is empty, the first answer is the name. Every
// sign-in succeeds at once.
func answerFor(t *testing.T, path string, answers ...string) (string, error) {
	t.Helper()

	s := &setup{path: path}
	s.signIn = func(context.Context, agent.Kind) error { return nil }

	return s.answer(t, answers...)
}

// answer runs the questions with one line for each answer, and returns what the user sees.
func (s *setup) answer(t *testing.T, answers ...string) (string, error) {
	t.Helper()

	var screen bytes.Buffer

	in := strings.NewReader(strings.Join(answers, "\n") + "\n")
	s.questions = newQuestions(in, &screen)
	err := s.run(t.Context())

	if line, _ := s.in.ReadString('\n'); line != "" && err == nil {
		t.Errorf("the answer %q was not needed in\n%s", line, screen.String())
	}

	return screen.String(), err
}

func (m machine) authDir() string { return filepath.Join(m.home, ".local", "share", "lgta", "auth") }

func (m machine) checkNothingWritten(t *testing.T) {
	t.Helper()

	for _, dir := range []string{filepath.Join(m.home, ".config"), m.authDir()} {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is left: %v", dir, err)
		}
	}
}

func checkScreen(t *testing.T, screen string, want ...string) {
	t.Helper()

	for _, text := range want {
		if !strings.Contains(screen, text) {
			t.Errorf("%q is missing in\n%s", text, screen)
		}
	}
}

// saveSecret puts "right" into a file of lgta, as the user does with a token of Claude.
func (m machine) saveSecret(t *testing.T, name string) {
	t.Helper()

	if err := os.MkdirAll(m.authDir(), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(m.authDir(), name), []byte("right"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// path is one way through a group of questions: the answers, and what the profile then says.
type path[T any] struct {
	answers []string
	want    *T
}

// forgePaths are the ways through the questions about the forge. The tokens for servers of the user's own are tried there,
// and those for github.com and gitlab.com are added later, because trying them would ask the real ones.
func forgePaths(gitHub, gitLab string) []path[config.Forge] {
	forgeOf := func(name string, kind forge.Kind, url, file string) *config.Forge {
		return &config.Forge{Name: name, Kind: kind, URL: url, TokenFile: "personal-" + file + "-token"}
	}

	return []path[config.Forge]{
		{[]string{"", "", ""}, forgeOf("github", forge.KindGitHub, "https://github.com", "github")},
		{[]string{"2", "", "y"}, forgeOf("gitlab", forge.KindGitLab, "https://gitlab.com", "gitlab")},
		{
			[]string{"3", gitHub, "right"},
			forgeOf("github-enterprise", forge.KindGitHub, gitHub, serverName(gitHub)),
		},
		{[]string{"4", gitLab, "right"}, forgeOf("gitlab-server", forge.KindGitLab, gitLab, serverName(gitLab))},
	}
}

// reviewerPaths are the ways through the questions about each agent. The first of each is not to pick it.
func reviewerPaths() (claude, codex, pi []path[config.Reviewer]) {
	key := func(r config.Reviewer, before ...string) []path[config.Reviewer] {
		r.Auth, r.KeyFile = agent.AuthAPIKey, "personal-"+r.Name+"-key"

		return []path[config.Reviewer]{
			{append(append([]string{}, before...), "right"), &r},
			{append(append([]string{}, before...), "", ""), &r},
		}
	}

	claude = append([]path[config.Reviewer]{{}, {[]string{""}, &config.Reviewer{
		Name: "claude", Agent: agent.KindClaude, Auth: agent.AuthSubscription, Model: "opus", Effort: "high",
		TokenFile: "personal-claude-token",
	}}}, key(config.Reviewer{Name: "claude", Agent: agent.KindClaude, Model: "sonnet", Effort: "medium"}, "2")...)

	withCodex := config.Reviewer{Name: "codex", Agent: agent.KindCodex, Model: "gpt-6.2-sol", Effort: "medium"}
	signedIn := withCodex
	signedIn.Auth = agent.AuthSubscription
	codex = append([]path[config.Reviewer]{{}, {[]string{"1"}, &signedIn}}, key(withCodex, "2")...)

	pi = append([]path[config.Reviewer]{{}}, key(config.Reviewer{
		Name: "deepseek", Agent: agent.KindPi, Model: "deepseek/deepseek-flash", Effort: "high",
	}, "")...)
	pi = append(pi, key(config.Reviewer{
		Name: "mistral", Agent: agent.KindPi, Model: "mistral/mistral-large-4",
	}, "mistral/mistral-large-4")...)

	return claude, codex, pi
}

// TestInitPaths goes through the questions in every way: all combinations of answers about the agents, and all forges.
// Each time, the file has to be valid and say what was chosen. All agents review, and the first one is the judge.
func TestInitPaths(t *testing.T) {
	m := newComputer(t)

	gitLab := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id": 1, "username": "ada"}`)
	}))
	defer gitLab.Close()

	forges := forgePaths(m.github, gitLab.URL)
	claudes, codexes, pis := reviewerPaths()
	count := 0

	for _, claude := range claudes {
		for _, codex := range codexes {
			for _, pi := range pis {
				var (
					numbers, reviewerAnswers []string
					want                     []*config.Reviewer
				)

				for i, picked := range []path[config.Reviewer]{claude, codex, pi} {
					if picked.want != nil {
						numbers = append(numbers, fmt.Sprint(i+1))
						reviewerAnswers = append(reviewerAnswers, picked.answers...)
						want = append(want, picked.want)
					}
				}

				if len(want) == 0 {
					continue
				}

				f := forges[count%len(forges)]
				count++

				for _, dir := range []string{filepath.Dir(m.config), m.authDir()} {
					if err := os.RemoveAll(dir); err != nil {
						t.Fatal(err)
					}
				}

				answers := append(append([]string{}, f.answers...), strings.Join(numbers, ","))
				answers = append(answers, reviewerAnswers...)

				screen, err := m.answer(t, answers...)
				if err != nil {
					t.Fatalf("%q: %v in\n%s", answers, err, screen)
				}

				checkConfig(t, m.config, f.want, want)

				if t.Failed() {
					t.Fatalf("with the answers %q and\n%s", answers, screen)
				}
			}
		}
	}
}

// checkConfig checks that the file at path has exactly this forge and these reviewers, all of them by default and the first
// one as the judge, and that nothing else differs from the defaults.
func checkConfig(t *testing.T, path string, f *config.Forge, reviewers []*config.Reviewer) {
	t.Helper()

	got, err := config.Load(path)
	if err != nil {
		t.Error(err)
		return
	}

	if len(got.Forges) != 1 || len(got.Reviewers) != len(reviewers) {
		t.Errorf("got %d forges and %d reviewers", len(got.Forges), len(got.Reviewers))
	}

	wantForge := *f
	wantForge.File = path

	if !reflect.DeepEqual(got.Forges[f.Name], &wantForge) {
		t.Errorf("got the forge %+v, want %+v", got.Forges[f.Name], wantForge)
	}

	var names []string

	for _, reviewer := range reviewers {
		want := *reviewer
		want.File = path
		names = append(names, want.Name)

		if !reflect.DeepEqual(got.Reviewers[want.Name], &want) {
			t.Errorf("got the reviewer %+v, want %+v", got.Reviewers[want.Name], want)
		}
	}

	want := config.Review{
		Reviewers: names, Judge: names[0], Rounds: 3, MinSeverity: agent.SeverityMinor, MaxUSDPerDay: 20,
		Max5HourPercent: 80, MaxWeeklyPercent: 80, ReviewerTimeout: config.Duration{Duration: 20 * time.Minute},
	}
	if !reflect.DeepEqual(got.Review, want) {
		t.Errorf("got %+v, want %+v", got.Review, want)
	}
}

// claudeSubscription is what init makes of a subscription whose token is in the file.
func claudeSubscription(tokenFile string) []*config.Reviewer {
	return []*config.Reviewer{{
		Name: "claude", Agent: agent.KindClaude, Auth: agent.AuthSubscription, TokenFile: tokenFile,
		Model: "opus", Effort: "high",
	}}
}

// TestInitDefaults presses only Enter on a machine without any token. This is all that the user gets to see.
func TestInitDefaults(t *testing.T) {
	m := newComputer(t)

	screen, err := answerFor(t, "", "", "", "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}

	checkConfig(t, m.config, &config.Forge{
		Name: "github", Kind: forge.KindGitHub, URL: "https://github.com", TokenFile: "personal-github-token",
	}, claudeSubscription("personal-claude-token"))

	checkOutput(t, "screen", screen, `Profile name [personal]: 
Which Git forge do you use?
  1  GitHub
  2  GitLab
  3  GitHub Enterprise Server
  4  Self-hosted GitLab
Number [1]: 
Create a token: https://github.com/settings/personal-access-tokens/new?`+
		`contents=read&issues=read&name=lgta&pull_requests=write&statuses=write
Paste the token (hidden): 
Add it later? (y/n) [y]: 
Which agents should review?
  1  Claude Code
  2  Codex
  3  pi (other providers, with an API key)
Numbers, comma-separated [1]: 
How should Claude Code sign in?
  1  Subscription
  2  API key (recommended for public repositories)
Number [1]: 
Created `+m.config+`


Next:
  1. Create a token: https://github.com/settings/personal-access-tokens/new?`+
		`contents=read&issues=read&name=lgta&pull_requests=write&statuses=write
     Save the token: lgta token personal-github-token
  2. Check the setup: lgta doctor
`)
}

// TestInitWorkingSetup has a token for everything. They are tried at once, and the checks of the doctor command follow.
func TestInitWorkingSetup(t *testing.T) {
	m := newComputer(t)
	m.saveSecret(t, "personal-claude-token")

	screen, err := m.answer(t, "3", m.github, "right", "", "", "")
	if err != nil {
		t.Fatalf("%v in\n%s", err, screen)
	}

	checkScreen(t, screen,
		"Paste the token (hidden): \nToken works (ada).\n",
		"Use the saved personal-claude-token? (y/n) [y]: \nCreated "+m.config+"\n",
		"ok           personal: forges.github-enterprise: token works (ada)\n",
		"Ready. Review the pull request of the current branch: lgta review\n",
	)

	if strings.Contains(screen, "Next:") {
		t.Errorf("there is something left to do in\n%s", screen)
	}
}

// TestInitCodexLogin checks that init signs in to Codex only without a login that lgta keeps for the profile.
func TestInitCodexLogin(t *testing.T) {
	m := newComputer(t)

	var signedIn []agent.Kind

	answer := func(path string, answers ...string) string {
		s := &setup{path: path}
		s.signIn = func(_ context.Context, kind agent.Kind) error {
			signedIn = append(signedIn, kind)
			return nil
		}

		screen, err := s.answer(t, answers...)
		if err != nil {
			t.Fatalf("%v in\n%s", err, screen)
		}

		return screen
	}

	checkScreen(t, answer(m.config, "3", m.github, "right", "2", "1"), "Numbers, comma-separated [1]: ")

	if !slices.Equal(signedIn, []agent.Kind{agent.KindCodex}) {
		t.Errorf("without a login: signed in to %q", signedIn)
	}

	if err := os.Remove(m.config); err != nil {
		t.Fatal(err)
	}

	login := filepath.Join(m.authDir(), "codex", "personal")
	if err := os.MkdirAll(login, 0o700); err != nil {
		t.Fatal(err)
	}

	const tokens = `{"tokens":{"id_token":"e30.e30.x","access_token":"a","refresh_token":"r"}}`
	if err := os.WriteFile(filepath.Join(login, "auth.json"), []byte(tokens), 0o600); err != nil {
		t.Fatal(err)
	}

	checkScreen(t, answer(m.config, "3", m.github, "", "", ""), "Numbers, comma-separated [2]: ",
		"ok           personal: reviewers.codex: signed in")

	if len(signedIn) != 1 {
		t.Errorf("with a login: signed in to %q", signedIn)
	}

	// A second profile has a login of its own.
	answer("", "", "", "", "", "work/*", "2", "1")

	if len(signedIn) != 2 {
		t.Errorf("for a second profile: signed in to %q", signedIn)
	}
}

// TestInitSignIns has a sign-in that works on the second try, and one that the user gives up. That one is a next step.
func TestInitSignIns(t *testing.T) {
	m := newComputer(t)
	tries := map[agent.Kind]int{}

	s := &setup{path: m.config}
	s.signIn = func(_ context.Context, kind agent.Kind) error {
		tries[kind]++
		if kind == agent.KindClaude && tries[kind] == 2 {
			return nil
		}

		return errors.New("wrong code")
	}

	screen, err := s.answer(t, "3", m.github, "right", "1,2", "1", "1", "", "n")
	if err != nil {
		t.Fatalf("%v in\n%s", err, screen)
	}

	checkScreen(t, screen, "Error: wrong code\nTry again? (y/n) [y]: ",
		"Next:\n  1. Sign in to Codex: lgta login codex --profile personal\n  2. Check the setup: lgta doctor\n")

	if tries[agent.KindClaude] != 2 || tries[agent.KindCodex] != 1 {
		t.Errorf("got the tries %v", tries)
	}
}

// TestInitSignInStops checks that after Ctrl-C at a sign-in, the user learns what is left: the profile is there already.
func TestInitSignInStops(t *testing.T) {
	m := newComputer(t)
	ctx, cancel := context.WithCancel(t.Context())

	var screen bytes.Buffer

	s := &setup{path: m.config}
	s.questions = newQuestions(strings.NewReader("3\n"+m.github+"\nright\n1,2\n1\n1\n"), &screen)
	s.signIn = func(ctx context.Context, _ agent.Kind) error {
		cancel()
		return ctx.Err()
	}

	if err := s.run(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("got error %v", err)
	}

	checkScreen(t, screen.String(), "Next:\n  1. Sign in to Claude: lgta login claude --profile personal\n"+
		"  2. Sign in to Codex: lgta login codex --profile personal\n  3. Check the setup: lgta doctor\n")

	if _, err := config.Load(m.config); err != nil {
		t.Error(err)
	}
}

// TestInitSignsInToClaude goes all the way, with a script in the place of docker: init creates the token, and the checks of
// the doctor command use it.
func TestInitSignsInToClaude(t *testing.T) {
	m := newMachine(t, signInDocker)
	s := &setup{path: filepath.Join(m.home, ".config", "lgta", "own.toml")}
	s.signIn = s.signInTo

	if err := os.Remove(m.config); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	screen, err := s.answer(t, "3", m.github, "right", "1", "1", "right")
	if err != nil {
		t.Fatalf("%v in\n%s", err, screen)
	}

	checkScreen(t, screen, "\nOpen this link to sign in to Claude:\n", "Signed in.\n",
		"own: reviewers.claude: token works; ", "\nReady. ")
	m.checkSaved(t, "own-claude-token", "sk-ant-oat01-012345678901234567890")
}

// TestInitSpendingLimit checks that the daily limit is promised only for an agent that reports what it costs.
func TestInitSpendingLimit(t *testing.T) {
	m := newComputer(t)

	for _, test := range []struct {
		answers []string
		want    string
	}{
		{[]string{"2", "2", "right"}, ""},
		{[]string{"1", "2", "right"}, "API key spending limit: 20 USD a day\n"},
		{[]string{"1,2", "2", "right", "2", "right"}, "API key spending limit: 20 USD a day, not counting Codex\n"},
	} {
		for _, dir := range []string{filepath.Dir(m.config), m.authDir()} {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		}

		screen, err := m.answer(t, append([]string{"3", m.github, "right"}, test.answers...)...)
		if err != nil {
			t.Fatal(err)
		}

		checkScreen(t, screen, test.want)

		if test.want == "" && strings.Contains(screen, "spending limit") {
			t.Errorf("a limit is promised for Codex in\n%s", screen)
		}
	}
}

// TestServerName checks that a plain host gives its own name, and that no two servers share one, nor the name of
// gitlab.com, whose section is "gitlab", also with the number of a further file.
func TestServerName(t *testing.T) {
	if name := serverName("https://git.example.com"); name != "git-example-com" {
		t.Errorf("got %q", name)
	}

	seen := map[string]string{"gitlab": "gitlab.com", "gitlab-2": "gitlab.com", "git-example-com-2": "a further file"}

	for _, address := range []string{
		"https://gitlab", "https://gitlab/2", "https://gitlab.2", "https://git.example.com", "https://git-example-com",
		"https://git.example.com.2", "https://git.example.com/team", "https://git.example.com/Team",
		"https://git.example.com:8443", "http://git.example.com", "https://例子",
		"https://" + strings.Repeat("long.", 60) + "com",
	} {
		name := serverName(address)
		if other, ok := seen[name]; ok || len(name) > 60 || name[0] == '-' {
			t.Errorf("%s: got %q, which %q has", address, name, other)
		}

		seen[name] = address
	}

	for _, address := range []string{"https://git.example.com:443", "https://Git.example.com//"} {
		if name := serverName(address); seen[name] != "https://git.example.com" {
			t.Errorf("%s has another file than the same server without the port", address)
		}
	}
}

// typist is a terminal on which every read gives one more line.
type typist struct{ lines int }

func (t *typist) Read(p []byte) (int, error) {
	t.lines++
	return copy(p, "y\n"), nil
}

// TestQuestionsLeaveTerminal checks that nothing reads from the terminal between the questions. Otherwise a password
// for a command that prints a token would be taken for an answer.
func TestQuestionsLeaveTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in := &typist{}

		if _, err := newQuestions(in, io.Discard).confirm(t.Context(), "Go on?"); err != nil {
			t.Fatal(err)
		}

		synctest.Wait()

		if in.lines != 1 {
			t.Errorf("%d lines were read for one answer", in.lines)
		}
	})
}

// TestInitWrongAnswers checks that a wrong answer is explained and asked again, and that no secret gets on the screen or
// into the profile.
func TestInitWrongAnswers(t *testing.T) {
	m := newComputer(t)
	t.Setenv("TEST_TOKEN", "right")

	screen, err := answerFor(
		t,
		"",
		"my own", "personal",
		"none", "9", "3",
		"", "git.example.com", "http://git.example.com", m.github,
		"GITHUB_TOKEN", "$GITHUB_TOKEN", "${GITHUB_TOKEN}", "GITHUB_TOKEN=ghp_s3cret", "ghp_s3cret two", "\x1b[Ds3cret",
		"s3cret-expired", "",
		"", "n",
		"right",
		",", "1,3",
		"",
		"deepseek", "azure/gpt", "nobody/model", "\x1b[D", "deepseek/deepseek-flash",
		"s3cret-key",
	)
	if err != nil {
		t.Fatalf("%v in\n%s", err, screen)
	}

	checkScreen(
		t,
		screen,
		"Invalid answer: the name of a profile can have only letters",
		"Invalid answer: enter a number from 1 to 4.\n",
		"Invalid answer: a URL is needed.\n",
		"Invalid answer: not a URL; write it like https://gitlab.example.com.\n",
		"Invalid answer: use https, because http is not encrypted.\n",
		"The token does not work: ",
		"Keep it anyway? (y/n) [n]: Paste the token",
		"Add it later? (y/n) [y]: Paste the token (hidden): \nToken works (ada).\n",
		"Invalid answer: pick at least one.\n",
		"Invalid answer: pi needs the provider too",
		`Invalid answer: pi needs more than an API key for the provider "azure"`,
		`Invalid answer: pi has no provider "nobody"`,
		"Invalid answer: it has characters that cannot be shown.\n",
	)

	if count := strings.Count(screen, "Paste only the token itself.\n"); count != 6 {
		t.Errorf("got %d refusals of a text that is no token, want 6, in\n%s", count, screen)
	}

	content, err := os.ReadFile(m.config)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(screen+string(content), "s3cret") {
		t.Errorf("a secret is in\n%s\n%s", screen, content)
	}
}

// TestInitKeepsBroken keeps a token that does not work, so that the user can fix it later, for example without a
// network. The last output then says to check the setup instead of that it works.
func TestInitKeepsBroken(t *testing.T) {
	m := newComputer(t)
	m.saveSecret(t, "personal-claude-token")

	screen, err := m.answer(t, "3", m.github, "wrong", "y", "", "", "")
	if err != nil {
		t.Fatalf("%v in\n%s", err, screen)
	}

	checkScreen(t, screen, "Next:\n  1. Check the setup: lgta doctor\n")

	name := "personal-" + serverName(m.github) + "-token"

	content, err := os.ReadFile(filepath.Join(m.authDir(), name)) //nolint:gosec // the test's own
	if err != nil || string(content) != "wrong\n" {
		t.Errorf("got %q and error %v", content, err)
	}
}

// TestInitStops checks that nothing is left behind when the answers end, or the user presses Ctrl-C, at any question.
func TestInitStops(t *testing.T) {
	m := newComputer(t)
	answers := []string{"1", "", "", "1,2", "1", "1"}

	for count := range answers {
		if screen, err := m.answer(t, answers[:count]...); !errors.Is(err, errInputEnded) {
			t.Errorf("%d answers: got error %v in\n%s", count, err, screen)
		}

		m.checkNothingWritten(t)

		in, typing := io.Pipe()
		ctx, cancel := context.WithCancel(t.Context())
		screen := &bytes.Buffer{}

		// After the answers, the user presses Ctrl-C while the next question waits.
		go func() {
			_, _ = io.WriteString(typing, strings.Join(answers[:count], "\n")+strings.Repeat("\n", min(count, 1)))

			cancel()
		}()

		s := &setup{questions: newQuestions(in, screen), path: m.config}

		if err := s.run(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("Ctrl-C after %d answers: got error %v", count, err)
		}

		m.checkNothingWritten(t)
	}

	if screen, err := m.answer(t, answers...); err != nil {
		t.Errorf("the answers do not reach the end: %v in\n%s", err, screen)
	}
}

// TestInitPaste pastes a token, which gets into its file only after the last answer. Without the profile, the next
// run offers it, and a new one does not replace it.
func TestInitPaste(t *testing.T) {
	m := newComputer(t)
	m.saveSecret(t, "personal-claude-token")

	server := serverName(m.github)
	first := filepath.Join(m.authDir(), "personal-"+server+"-token")

	if _, err := m.answer(t, "3", m.github, "right"); !errors.Is(err, errInputEnded) {
		t.Fatalf("got error %v", err)
	}

	if _, err := os.Stat(first); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("before the last answer: got error %v", err)
	}

	if screen, err := m.answer(t, "3", m.github, "right", "1", "1", ""); err != nil {
		t.Fatalf("%v in\n%s", err, screen)
	}

	if content, err := os.ReadFile(first); err != nil || string(content) != "right\n" { //nolint:gosec // the test's own
		t.Errorf("got %q and error %v", content, err)
	}

	if err := os.Remove(m.config); err != nil {
		t.Fatal(err)
	}

	screen, err := m.answer(t, "3", m.github, "", "1", "1", "")
	if err != nil {
		t.Fatalf("%v in\n%s", err, screen)
	}

	checkScreen(t, screen, "Use the saved "+filepath.Base(first)+"? (y/n) [y]: Token works (ada).\n")

	if err := os.Remove(m.config); err != nil {
		t.Fatal(err)
	}

	if screen, err = m.answer(t, "3", m.github, "n", "right", "1", "1", ""); err != nil {
		t.Fatalf("%v in\n%s", err, screen)
	}

	cfg, err := config.Load(m.config)
	if err != nil {
		t.Fatal(err)
	}

	if got, want := cfg.Forges["github-enterprise"].TokenFile, "personal-"+server+"-2-token"; got != want {
		t.Errorf("got the file %q, want %q", got, want)
	}

	if entries, err := os.ReadDir(m.authDir()); err != nil || len(entries) != 3 {
		t.Errorf("got %v and error %v, want three files", entries, err)
	}
}

// TestInitCommand checks that the command never waits for an answer without a terminal, and that it leaves an existing
// profile alone.
func TestInitCommand(t *testing.T) {
	m := newComputer(t)

	var stdout, stderr bytes.Buffer

	if code := run(t.Context(), "", []string{"init"}, &stdout, &stderr); code != exitMisuse {
		t.Errorf("without a terminal: got exit code %d", code)
	}

	checkOutput(t, "stdout", stdout.String(), "")
	checkScreen(
		t,
		stderr.String(),
		"needs a terminal",
		"write "+filepath.Join(filepath.Dir(m.config), "NAME.toml")+" by hand",
		config.Example(),
		examplesURL,
	)
	m.checkNothingWritten(t)

	other := filepath.Join(m.home, "other.toml")
	if err := os.WriteFile(other, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}

	stderr.Reset()

	if code := run(t.Context(), "", []string{"init", "--profile", other}, &stdout, &stderr); code != exitMisuse {
		t.Errorf("with a profile: got exit code %d", code)
	}

	checkOutput(
		t,
		"stderr",
		stderr.String(),
		"Error: the profile \""+config.Name(other)+"\" already exists: "+other+"\n",
	)

	stderr.Reset()

	if code := run(t.Context(), "", []string{"init", "--profile", "../my own"}, &stdout, &stderr); code != exitMisuse {
		t.Errorf("with a wrong name: got exit code %d", code)
	}

	checkOutput(
		t,
		"stderr",
		stderr.String(),
		"Error: the name of a profile can have only letters, digits, - and _",
	)
}

// TestInitSecond adds a second profile to a first one, for which the user has pressed only Enter. It gets files of its own
// for its tokens, and has to say which repositories belong to it. The first one stays as it is.
func TestInitSecond(t *testing.T) {
	m := newComputer(t)
	dir := filepath.Dir(m.config)

	if _, err := answerFor(t, "", "", "", "", "", "", ""); err != nil {
		t.Fatal(err)
	}

	first, err := os.ReadFile(m.config)
	if err != nil {
		t.Fatal(err)
	}

	screen, err := answerFor(t, "", "personal", "", "", "", "", "", "work", "work/*", "", "")
	if err != nil {
		t.Fatalf("%v in\n%s", err, screen)
	}

	checkConfig(t, filepath.Join(dir, "work.toml"), &config.Forge{
		Name: "github", Kind: forge.KindGitHub, URL: "https://github.com", TokenFile: "work-github-token",
		Repositories: []string{"work/*"},
	}, claudeSubscription("work-claude-token"))

	checkScreen(
		t,
		screen,
		"Existing profiles: personal\nProfile name [work]: ",
		`Invalid answer: the profile "personal" already exists: `+m.config,
		"Another profile also uses https://github.com.\nRepositories for \"work\", such as owner/*: ",
		"Invalid answer: name at least one.\n",
		"Invalid answer: entry 1 is wrong",
		`2. Profile "work" has repositories on https://github.com in common with "personal". `+
			`To separate them, set repositories = ["!work/*"] under [forges.github] in `+m.config+
			".\n  3. Check the setup: lgta doctor\n",
	)

	if now, err := os.ReadFile(m.config); err != nil || !bytes.Equal(now, first) {
		t.Errorf("the first profile is now, with error %v,\n%s", err, now)
	}

	// Nothing can be suggested as the name of a third one.
	screen, err = answerFor(t, "", "", "third")
	if !errors.Is(err, errInputEnded) {
		t.Errorf("got error %v", err)
	}

	checkScreen(t, screen, "Existing profiles: personal, work\nProfile name: ")

	// A broken file can hide which tokens and repositories it has.
	if err := os.WriteFile(m.config, []byte("?"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := answerFor(t, "", "fourth"); !errors.As(err, new(misuseError)) ||
		!strings.Contains(err.Error(), m.config) {
		t.Errorf("with a broken file: got error %v", err)
	}
}

// TestInitElsewhere writes a file outside the directory of the profiles. lgta uses it only by its path, so it may have
// the repositories of another one, and nothing asks for them.
func TestInitElsewhere(t *testing.T) {
	m := newComputer(t)
	m.saveSecret(t, "personal-claude-token")

	if screen, err := m.answer(t, "3", m.github, "right", "1", "1", ""); err != nil {
		t.Fatalf("%v in\n%s", err, screen)
	}

	path := filepath.Join(m.home, "work.toml")
	m.saveSecret(t, config.Name(path)+"-claude-token")

	screen, err := answerFor(t, path, "3", m.github, "right", "1", "1", "")
	if err != nil {
		t.Fatalf("%v in\n%s", err, screen)
	}

	checkScreen(t, screen, "current branch: lgta review --profile '"+path+"'\n")
}
