package cli

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/config"
)

const reviewersConfig = `
[reviewers.claude]
agent = "claude"
auth = "subscription"
token_env = "TEST_UNSET"
model = "opus"

[reviewers.audit]
agent = "codex"
auth = "subscription"
model = "gpt"
effort = "high"
use_for = "changes to login"
focus = "security"
local_only = true

[reviewers.checker]
agent = "claude"
auth = "subscription"
token_env = "TEST_UNSET"
model = "sonnet"

[review]
reviewers = ["claude"]
judge = "checker"
`

// writeConfigs gives the test a directory for the profile with these files, by their names.
func writeConfigs(t *testing.T, contents map[string]string) {
	t.Helper()

	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)

	if err := os.Mkdir(filepath.Join(home, "lgta"), 0o700); err != nil {
		t.Fatal(err)
	}

	for name, content := range contents {
		if err := os.WriteFile(filepath.Join(home, "lgta", name+".toml"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func writeReviewersConfig(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

// TestReviewers checks what the command prints for people and as JSON, where every key is there, with null for what is not
// set. The variable that the profile names is not set, so it also checks that the command needs no secrets.
func TestReviewers(t *testing.T) {
	path := writeReviewersConfig(t, reviewersConfig)

	want := config.Name(path) + `:
  audit: codex, gpt, high (local branches only)
    use for: changes to login
    focus: security
  claude: claude, opus (default)
`
	if got := runOK(t, "reviewers", "--profile", path); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}

	var got []map[string]any
	if err := json.Unmarshal([]byte(runOK(t, "reviewers", "--json", "--profile", path)), &got); err != nil {
		t.Fatal(err)
	}

	wantJSON := []map[string]any{
		{
			"profile": config.Name(
				path,
			),
			"name":       "audit",
			"default":    false,
			"agent":      "codex",
			"model":      "gpt",
			"effort":     "high",
			"use_for":    "changes to login",
			"focus":      "security",
			"local_only": true,
		},
		{
			"profile":    config.Name(path),
			"name":       "claude",
			"default":    true,
			"agent":      "claude",
			"model":      "opus",
			"effort":     nil,
			"use_for":    nil,
			"focus":      nil,
			"local_only": false,
		},
	}
	if !reflect.DeepEqual(got, wantJSON) {
		t.Errorf("got %v, want %v", got, wantJSON)
	}
}

// TestReviewersJudge checks when the judge is listed: as a default reviewer, or with a use_for.
func TestReviewersJudge(t *testing.T) {
	for _, test := range []struct {
		name, old, replacement string
		listed                 bool
	}{
		{"only the judge", "", "", false},
		{"a default too", `reviewers = ["claude"]`, `reviewers = ["claude", "checker"]`, true},
		{"with a use_for", `model = "sonnet"`, "model = \"sonnet\"\nuse_for = \"typos\"", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := writeReviewersConfig(t, strings.Replace(reviewersConfig, test.old, test.replacement, 1))

			got := runOK(t, "reviewers", "--profile", path)
			if strings.Contains(got, "checker: ") != test.listed {
				t.Errorf("listed should be %v, got\n%s", test.listed, got)
			}
		})
	}
}

// TestReviewersOfFiles checks the list of all files, and with an address, that of the file for it, and errors where no review
// is possible.
func TestReviewersOfFiles(t *testing.T) {
	const github = `
[forges.github]
type = "github"
token_env = "TEST_UNSET"
`

	writeConfigs(t, map[string]string{
		"personal": reviewersConfig + github + "repositories = [\"!work/*\", \"!both/*\"]\n",
		"work": reviewersConfig + github +
			"repositories = [\"work/*\"]\n[forges.gitlab]\ntype = \"gitlab\"\ntoken_env = \"TEST_UNSET\"\n",
		"none": reviewersConfig,
	})

	for _, test := range []struct {
		args string
		want []string // the files
		err  string
	}{
		{"", []string{"none", "personal", "work"}, ""},
		{"--profile work", []string{"work"}, ""},
		{"https://github.com/octo/app", []string{"personal"}, ""},
		{"https://github.com/work/app/pull/1", []string{"work"}, ""},
		{"https://gitlab.com/octo/app/-/merge_requests/1", []string{"work"}, ""},
		{"https://github.com/both/app", nil, "lgta may not review both/app"},
		{"https://github.com/work/app --profile personal", nil, "lgta may not review work/app"},
		{"https://gitlab.example.com/octo/app", nil, "not the address of a repository or a change on a forge"},
	} {
		var stdout, stderr bytes.Buffer

		args := append([]string{"reviewers", "--json"}, strings.Fields(test.args)...)
		if code := run(t.Context(), "", args, &stdout, &stderr); (code == exitMisuse) != (test.err != "") {
			t.Errorf("%q: got exit code %d", test.args, code)
		}

		checkOutput(t, "stderr", stderr.String(), test.err)

		if test.err != "" {
			continue
		}

		var listed []listedReviewer
		if err := json.Unmarshal(stdout.Bytes(), &listed); err != nil {
			t.Fatal(err)
		}

		var got []string
		for _, r := range listed {
			got = append(got, r.Profile)
		}

		if got = slices.Compact(got); !slices.Equal(got, test.want) {
			t.Errorf("%q: got the files %q, want %q", test.args, got, test.want)
		}
	}
}
