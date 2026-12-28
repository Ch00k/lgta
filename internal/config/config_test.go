package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
)

const reviewers = `
[reviewers.claude]
agent = "claude"
auth = "subscription"
token_env = "CLAUDE_CODE_OAUTH_TOKEN"
model = "opus"

[reviewers.security]
agent = "codex"
auth = "subscription"
model = "gpt"
focus = "security"
`

const valid = reviewers + `
[review]
reviewers = ["claude"]
judge = "claude"
`

func load(t *testing.T, content string) (*Config, error) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	return Load(path)
}

func mustLoad(t *testing.T, content string) *Config {
	t.Helper()

	cfg, err := load(t, content)
	if err != nil {
		t.Fatal(err)
	}

	return cfg
}

// TestLoad reads a file that uses every setting and compares the whole result.
func TestLoad(t *testing.T) {
	got := mustLoad(t, `
[forges.github]
type = "github"
token_env = "GITHUB_TOKEN"
repositories = ["Ch00k/*", "oar-cd/oar"]

[forges.work]
type = "gitlab"
url = "https://gitlab.example.com"
token_command = "op read op://dev/gitlab/token"

[reviewers.claude]
agent = "claude"
auth = "subscription"
token_file = "claude-token"
model = "opus"
effort = "high"
use_for = "security"

[reviewers.deepseek]
agent = "pi"
auth = "api-key"
key_command = "op read op://dev/deepseek/key"
model = "deepseek/v4"
focus = "speed"
local_only = true

[review]
reviewers = ["claude"]
judge = "claude"
rounds = 5
min_severity = "major"
max_usd_per_day = 2.5
max_5_hour_percent = 90
max_weekly_percent = 60
reviewer_timeout = "1h30m"
`)

	want := &Config{
		Name: Name(got.Path), Path: got.Path,
		Forges: map[string]*Forge{
			"github": {
				Name: "github", File: got.Path, Kind: forge.KindGitHub, URL: "https://github.com",
				TokenEnv: "GITHUB_TOKEN", Repositories: []string{"Ch00k/*", "oar-cd/oar"},
			},
			"work": {
				Name: "work", File: got.Path, Kind: forge.KindGitLab, URL: "https://gitlab.example.com",
				TokenCommand: "op read op://dev/gitlab/token",
			},
		},
		Reviewers: map[string]*Reviewer{
			"claude": {
				Name: "claude", File: got.Path, Agent: agent.KindClaude, Auth: agent.AuthSubscription,
				TokenFile: "claude-token", Model: "opus", Effort: "high", UseFor: "security",
			},
			"deepseek": {
				Name: "deepseek", File: got.Path, Agent: agent.KindPi, Auth: agent.AuthAPIKey,
				KeyCommand: "op read op://dev/deepseek/key", Model: "deepseek/v4", Focus: "speed",
				LocalOnly: true,
			},
		},
		Review: Review{
			Reviewers: []string{"claude"}, Judge: "claude", Rounds: 5, MinSeverity: agent.SeverityMajor,
			MaxUSDPerDay: 2.5, Max5HourPercent: 90, MaxWeeklyPercent: 60,
			ReviewerTimeout: Duration{90 * time.Minute},
		},
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}

	sites := []forge.Site{
		{
			Name: "github", Kind: forge.KindGitHub, URL: "https://github.com",
			Repositories: []string{"Ch00k/*", "oar-cd/oar"},
		},
		{Name: "work", Kind: forge.KindGitLab, URL: "https://gitlab.example.com"},
	}
	if got := got.Sites(); !reflect.DeepEqual(got, sites) {
		t.Errorf("got sites %+v, want %+v", got, sites)
	}
}

// TestLoadDefaults checks what a file without optional settings gives. It has no forge either, because reviews of a
// local branch need none.
func TestLoadDefaults(t *testing.T) {
	want := Review{
		Reviewers: []string{"claude"}, Judge: "claude", Rounds: 3, MinSeverity: agent.SeverityMinor,
		MaxUSDPerDay: 20, Max5HourPercent: 80, MaxWeeklyPercent: 80, ReviewerTimeout: Duration{20 * time.Minute},
	}

	cfg := mustLoad(t, valid)
	if !reflect.DeepEqual(cfg.Review, want) {
		t.Errorf("got %+v, want %+v", cfg.Review, want)
	}
}

// TestLoadRejectsContent checks errors that the TOML decoder finds. They name the line and the key, and never repeat
// the content of the file, where a secret can be by mistake.
func TestLoadRejectsContent(t *testing.T) {
	tests := []struct{ name, content, err string }{
		{"unknown key", "[review]\nround = 3", "line 2: unknown key review.round; check its spelling"},
		{"unknown section", "[review]\n[notify]\na = 1", "line 2: unknown key notify; "},
		{
			"token",
			"[forges.x]\ntoken = \"s3cret\"",
			"line 2: unknown key forges.x.token; use token_file, token_env or token_command",
		},
		{"key", "[reviewers.x]\nkey = \"s3cret\"", "unknown key reviewers.x.key; use key_file, key_env or key_command"},
		{"wrong type", "[review]\nrounds = \"s3cret\"", "line 2: review.rounds: this cannot be a string"},
		{
			"duration",
			"[review]\nreviewer_timeout = \"20\"",
			"line 2: review.reviewer_timeout: a duration is a string with a unit",
		},
		{
			"duration number", "[review]\nrounds = 3\nreviewer_timeout = 20 # minutes",
			"line 3: review.reviewer_timeout: a duration is a string with a unit",
		},
		{"no quotes", "[forges.x]\ntoken_env = s3cret", "line 2: unexpected character"},
		{"long number", "[forges.x]\ntoken_env = 53e99999", "line 2: forges.x.token_env: unable to parse float"},
		{"open string", "[forges.x]\ntoken_env = \"s3cret", "line 2: unterminated"},
		{"twice", "[review]\nrounds = 1\nrounds = 2", "line 3: rounds: key rounds is already defined"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := load(t, test.content)

			if !errors.As(err, new(*Error)) || !strings.Contains(err.Error(), test.err) {
				t.Errorf("got error %v, want one with %q", err, test.err)
			}

			if err != nil && (strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "53e99999")) {
				t.Errorf("the error shows the content of the file: %v", err)
			}
		})
	}
}

// TestLoadMissingFile checks that the error names the path and says how to create the file.
func TestLoadMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")

	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "no profile at "+path) ||
		!strings.Contains(err.Error(), "lgta init") {
		t.Errorf("got error %v", err)
	}
}

// TestExample checks that the example works as it is, that the documentation has the same one, and that errors show it
// only when a part of the profile is missing.
func TestExample(t *testing.T) {
	if cfg := mustLoad(t, example); len(cfg.Forges) != 1 || len(cfg.Review.Reviewers) != 1 {
		t.Errorf("got %+v", cfg)
	}

	documentation, err := os.ReadFile("../../docs/configuration.md")
	if err != nil || !strings.Contains(string(documentation), "```toml\n"+example+"```\n") {
		t.Errorf("docs/configuration.md lacks the example (%v)", err)
	}

	for content, want := range map[string]bool{
		"":        true,
		reviewers: true,
		reviewers + "[review]\njudge = \"claude\"": true,
		valid + "rounds = 0":                       false,
	} {
		if _, err := load(t, content); err == nil || strings.Contains(err.Error(), Example()) != want {
			t.Errorf("%q: got error %v", content, err)
		}
	}
}

// TestDocumentedExamples checks that every profile in the documentation works. Those without a [review] section show
// only a part, and get the rest here.
func TestDocumentedExamples(t *testing.T) {
	const rest = `
[reviewers.other]
agent = "claude"
auth = "subscription"
token_env = "T"
model = "opus"

[review]
reviewers = ["other"]
judge = "other"
`

	documentation, err := os.ReadFile("../../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}

	blocks := strings.Split(string(documentation), "```toml\n")[1:]
	if len(blocks) < 8 {
		t.Errorf("got only %d examples", len(blocks))
	}

	for _, block := range blocks {
		content, _, _ := strings.Cut(block, "```")
		if !strings.Contains(content, "[review]") {
			content += rest
		}

		if _, err := parse("documented.toml", []byte(content)); err != nil {
			t.Errorf("%v in\n%s", err, content)
		}
	}
}

// TestLoadValidates changes one thing at a time in a valid file. Each change gives exactly one problem, which names the
// setting and what to do.
func TestLoadValidates(t *testing.T) {
	const (
		github  = "[forges.x]\ntype = \"github\"\n"
		token   = "token_env = \"T\"\n"
		claude  = "[reviewers.x]\nagent = \"claude\"\nmodel = \"m\"\n"
		codex   = "[reviewers.x]\nagent = \"codex\"\nmodel = \"m\"\n"
		pi      = "[reviewers.x]\nagent = \"pi\"\nmodel = \"p/m\"\n"
		plan    = "auth = \"subscription\"\n"
		apiKey  = "auth = \"api-key\"\n"
		review  = "[review]\nreviewers = [\"claude\"]\njudge = \"claude\"\n"
		literal = "sk-ant-s3cret"
	)

	tests := []struct{ name, content, err string }{
		{"no forge type", valid + "[forges.x]\n" + token, `forges.x.type: missing; set it to "github" or "gitlab"`},
		{
			"forge type",
			valid + "[forges.x]\ntype = \"svn\"\n" + token,
			`forges.x.type: unknown type "svn"; use "github"`,
		},
		{"forge name", valid + "[forges.\"a b\"]\ntype = \"github\"\n" + token, "forges.a b: a name can have only"},
		{"no token", valid + github, "forges.x: no token; set token_file, token_env or token_command"},
		{
			"two tokens",
			valid + github + token + "token_command = \"c\"\n",
			"forges.x: token_env and token_command are set; keep only one",
		},
		{
			"path as file", valid + github + "token_file = \"/etc/" + literal + "\"\n",
			"forges.x.token_file: must be a file name without a path",
		},
		{
			"name of the login", valid + github + "token_file = \"codex\"\n",
			"forges.x.token_file: use another name",
		},
		{
			"file and variable", valid + github + token + "token_file = \"x-token\"\n",
			"forges.x: token_file and token_env are set; keep only one",
		},
		{
			"three tokens", valid + github + token + "token_file = \"x-token\"\ntoken_command = \"c\"\n",
			"forges.x: token_file and token_env and token_command are set; keep only one",
		},
		{
			"token as variable", valid + github + "token_env = \"" + literal + "\"\n",
			"forges.x.token_env: must be the name of an environment variable, not the token itself",
		},
		{"url", valid + github + token + "url = \"gitlab.com\"\n", "forges.x.url: not a URL"},
		{
			"url login",
			valid + github + token + "url = \"https://u:s3cret@h\"\n",
			"forges.x.url: write only the address",
		},
		{"url http", valid + github + token + "url = \"http://h\"\n", "forges.x.url: use https"},
		{
			"url owner",
			valid + github + token + "url = \"https://github.com/me\"\n",
			"forges.x.url: write only the address, like https://github.com; owners",
		},
		{
			"no repositories",
			valid + github + token + "repositories = []\n",
			"forges.x.repositories: empty; name at least one",
		},
		{
			"repository",
			valid + github + token + "repositories = [\"*\"]\n",
			"forges.x.repositories: entry 1 is wrong",
		},
		{
			"pattern",
			valid + github + token + "repositories = [\"a/b\", \"https://u:s3cret@github.com/a/b\"]\n",
			"forges.x.repositories: entry 2 is wrong",
		},

		{"no agent", valid + "[reviewers.x]\n", "reviewers.x.agent: missing; set it to"},
		{"agent", valid + "[reviewers.x]\nagent = \"gpt\"\n", `unknown agent "gpt"; use "claude", "codex" or "pi"`},
		{"antigravity", valid + "[reviewers.x]\nagent = \"antigravity\"\n", "antigravity is not supported yet; use"},
		{"reviewer name", valid + strings.Replace(claude, "x", `"a,b"`, 1) + plan + token, "a name can have only"},
		{"no model", valid + strings.Replace(claude, `"m"`, `""`, 1) + plan + token, "reviewers.x.model: missing"},
		{
			"pi model",
			valid + strings.Replace(pi, "p/m", "m", 1) + apiKey + "key_env = \"K\"\n",
			"pi needs the provider too",
		},

		{"no auth", valid + claude + token, "reviewers.x.auth: missing; set it to"},
		{
			"auth",
			valid + claude + token + "auth = \"" + literal + "\"\n",
			`unknown value; use "subscription" or "api-key"`,
		},
		{"pi subscription", valid + pi + plan + token, "reviewers.x.auth: pi has no subscription"},
		{
			"claude without token",
			valid + claude + plan,
			`token_command; "lgta login claude" creates one for token_file`,
		},
		{
			"claude two tokens",
			valid + claude + plan + token + "token_command = \"c\"\n",
			"token_env and token_command are set; keep only one",
		},
		{"claude plan with key", valid + claude + plan + token + "key_env = \"K\"\n", `need auth = "api-key"`},
		{"codex with token", valid + codex + plan + token, "needs no token"},
		{"no key", valid + codex + apiKey, "reviewers.x: no key; set key_file"},
		{
			"two keys",
			valid + codex + apiKey + "key_env = \"K\"\nkey_command = \"c\"\n",
			"key_env and key_command are set; keep only one",
		},
		{"key with token", valid + codex + apiKey + "key_env = \"K\"\n" + token, "an API key needs key_file"},

		{"nothing", "", "reviewers: none configured"},
		{"no defaults", reviewers + "[review]\njudge = \"claude\"\n", `review.reviewers: missing; list the reviewers`},
		{"no judge", reviewers + "[review]\nreviewers = [\"claude\"]\n", `review.judge: missing; name the reviewer`},
		{
			"default",
			strings.Replace(valid, `["claude"]`, `["claud"]`, 1),
			`no reviewer "claud"; use "claude" or "security"`,
		},
		{"default twice", strings.Replace(valid, `["claude"]`, `["claude", "claude"]`, 1), `"claude" is there twice`},
		{
			"default for local branches",
			strings.NewReplacer(`judge = "claude"`, `judge = "security"`, `model = "opus"`, "model = \"opus\"\nlocal_only = true",
				`focus = "security"`, "", `["claude"]`, `["claude", "security"]`).
				Replace(valid),
			`review.reviewers: "claude" has local_only, but would run on pull requests too; use "security"`,
		},
		{
			"judge for local branches",
			strings.NewReplacer(`judge = "claude"`, `judge = "security"`, `model = "gpt"`, "model = \"gpt\"\nlocal_only = true").
				Replace(valid),
			`review.judge: "security" has local_only, but would run on pull requests too; use "claude"`,
		},
		{
			"all for local branches",
			strings.NewReplacer(`model = "opus"`, "model = \"opus\"\nlocal_only = true", `model = "gpt"`,
				"model = \"gpt\"\nlocal_only = true").Replace(valid),
			"reviewers: all have local_only; add one without it",
		},
		{"only focused", strings.Replace(valid, `["claude"]`, `["security"]`, 1), "add one without a focus"},
		{
			"judge",
			strings.Replace(valid, `judge = "claude"`, `judge = "gpt"`, 1),
			`review.judge: there is no reviewer "gpt"`,
		},
		{"rounds", reviewers + review + "rounds = 0\n", "review.rounds: must be 1 or more"},
		{
			"severity",
			reviewers + review + "min_severity = \"low\"\n",
			`unknown severity "low"; use "critical", "major" or "minor"`,
		},
		{"usd", reviewers + review + "max_usd_per_day = 0\n", "review.max_usd_per_day: must be more than 0"},
		{"usd nan", reviewers + review + "max_usd_per_day = nan\n", "review.max_usd_per_day: must be more than 0"},
		{
			"5-hour percent",
			reviewers + review + "max_5_hour_percent = 101\n",
			"review.max_5_hour_percent: must be more than 0 and at most 100",
		},
		{
			"weekly percent",
			reviewers + review + "max_weekly_percent = 0\n",
			"review.max_weekly_percent: must be more than 0 and at most 100",
		},
		{
			"timeout",
			reviewers + review + "reviewer_timeout = \"0s\"\n",
			"review.reviewer_timeout: must be longer than 0",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := load(t, test.content)

			var invalid *Error
			if !errors.As(err, &invalid) || len(invalid.Problems) != 1 || !strings.Contains(err.Error(), test.err) {
				t.Fatalf("got error %v, want a single problem with %q", err, test.err)
			}

			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("the error shows a secret: %v", err)
			}
		})
	}
}

// TestLoadAccepts checks variants that the validation could refuse by mistake.
func TestLoadAccepts(t *testing.T) {
	mustLoad(t, valid+`
[forges.local]
type = "gitlab"
url = "http://127.0.0.1:8080/gitlab"
token_env = "T"

[reviewers.key]
agent = "claude"
auth = "api-key"
key_command = "c"
model = "haiku"
`)
}

// TestLoadReportsAllProblems checks that one run shows everything that is wrong, one problem per line.
func TestLoadReportsAllProblems(t *testing.T) {
	_, err := load(t, valid+"[forges.b]\n[forges.a]\ntype = \"github\"\n")

	var invalid *Error
	if !errors.As(err, &invalid) {
		t.Fatalf("got error %v", err)
	}

	want := " has 3 problems:\n  forges.a: no token"
	if len(invalid.Problems) != 3 || !strings.Contains(err.Error(), want) {
		t.Errorf("got %v, want three problems starting with forges.a", err)
	}
}

// TestLoadReportsLocalDefault checks the advice when the only default reviewer is for local branches and no other one can
// replace it.
func TestLoadReportsLocalDefault(t *testing.T) {
	_, err := load(t, strings.NewReplacer(`judge = "claude"`, `judge = "security"`,
		`model = "opus"`, "model = \"opus\"\nlocal_only = true").Replace(valid))

	var invalid *Error
	if !errors.As(err, &invalid) {
		t.Fatalf("got error %v", err)
	}

	want := []string{
		`review.reviewers: "claude" has local_only, but would run on pull requests too; use "security"`,
		"review.reviewers: add one without a focus and without local_only, because the others miss everything else",
	}
	if !slices.Equal(invalid.Problems, want) {
		t.Errorf("got %q, want %q", invalid.Problems, want)
	}
}

// TestPickReviewers checks the defaults, a pick by name, and that a reviewer with a focus never runs alone.
func TestPickReviewers(t *testing.T) {
	cfg := mustLoad(t, valid)

	tests := []struct{ names, want []string }{
		{nil, []string{"claude"}},
		{[]string{"claude", "claude"}, []string{"claude"}},
		{[]string{"security"}, []string{"security", "claude"}},
		{[]string{"claude", "security"}, []string{"claude", "security"}},
	}

	for _, test := range tests {
		picked, err := cfg.PickReviewers(test.names, false)
		if err != nil {
			t.Fatal(err)
		}

		var got []string
		for _, r := range picked {
			got = append(got, r.Name)
		}

		if !slices.Equal(got, test.want) {
			t.Errorf("%v: got %v, want %v", test.names, got, test.want)
		}
	}

	local := &Reviewer{Name: "local", LocalOnly: true}
	cfg.Reviewers["local"] = local

	for _, test := range []struct {
		isLocal bool
		want    string
	}{
		{true, `there is no reviewer "gpt"; use "claude", "local" or "security"`},
		{false, `there is no reviewer "gpt"; use "claude" or "security"`},
	} {
		if _, err := cfg.PickReviewers([]string{"gpt"}, test.isLocal); err == nil || err.Error() != test.want {
			t.Errorf("unknown reviewer: got error %v, want %s", err, test.want)
		}
	}

	picked, err := cfg.PickReviewers([]string{"local"}, true)
	if err != nil || !slices.Equal(picked, []*Reviewer{local}) {
		t.Errorf("local branch: got %v and error %v", picked, err)
	}

	_, err = cfg.PickReviewers([]string{"claude", "local"}, false)
	if err == nil || err.Error() != `reviewer "local" is only for local branches (--base); pick another one` {
		t.Errorf("change on a forge: got error %v", err)
	}
}

// TestPaths checks the XDG variables, and the fallback without them or with a relative one.
func TestPaths(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	t.Setenv("XDG_DATA_HOME", "")

	if got, err := DataDir(); err != nil || got != "/home/me/.local/share/lgta" {
		t.Errorf("data: got %q and error %v", got, err)
	}

	t.Setenv("XDG_STATE_HOME", "")

	if got, err := StateDir(); err != nil || got != "/home/me/.local/state/lgta" {
		t.Errorf("log: got %q and error %v", got, err)
	}

	if got, err := AuthDir(); err != nil || got != "/home/me/.local/share/lgta/auth" {
		t.Errorf("tokens and logins: got %q and error %v", got, err)
	}

	tests := []struct{ config, cache, wantConfig, wantCache string }{
		{"", "", "/home/me/.config/lgta", "/home/me/.cache/lgta"},
		{"/c", "/k", "/c/lgta", "/k/lgta"},
		{"c", "k", "/home/me/.config/lgta", "/home/me/.cache/lgta"},
	}

	for _, test := range tests {
		t.Setenv("XDG_CONFIG_HOME", test.config)
		t.Setenv("XDG_CACHE_HOME", test.cache)

		if got, err := Dir(); err != nil || got != test.wantConfig {
			t.Errorf("profile: got %q and error %v, want %q", got, err, test.wantConfig)
		}

		if got, err := CacheDir(); err != nil || got != test.wantCache {
			t.Errorf("cache: got %q and error %v, want %q", got, err, test.wantCache)
		}
	}
}

// TestNamedRepositories checks that patterns do not count as names, and that the setting stays as it is.
func TestNamedRepositories(t *testing.T) {
	f := &Forge{Repositories: []string{"octo/*", "octo/app", "octo/a*b", "!octo/secret", "octo/lib"}}

	if got := f.NamedRepositories(); !slices.Equal(got, []string{"octo/app", "octo/lib"}) || len(f.Repositories) != 5 {
		t.Errorf("got %q and %q", got, f.Repositories)
	}

	if got := (&Forge{Repositories: []string{"!octo/secret"}}).NamedRepositories(); len(got) != 0 {
		t.Errorf("got %q for one that is left out", got)
	}
}
