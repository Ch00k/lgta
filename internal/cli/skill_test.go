package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestSkillInstall checks what the command says about each agent, and that a foreign skill for one of them does not stop
// the others.
func TestSkillInstall(t *testing.T) {
	m := newMachine(t, healthyDocker)
	claudeSkill := filepath.Join(m.home, ".claude", "skills", "lgta", "SKILL.md")
	codexSkill := filepath.Join(m.home, ".agents", "skills", "lgta", "SKILL.md")

	if err := os.Mkdir(filepath.Join(m.home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}

	checkOutput(t, "stdout", runOK(t, "skill", "install"),
		"Installed for Claude Code: "+claudeSkill+"\nInstalled for Codex: "+codexSkill+"\n")

	if err := os.WriteFile(claudeSkill, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), "", []string{"skill", "install"}, &stdout, &stderr); code != exitFailed {
		t.Errorf("got exit code %d", code)
	}

	checkOutput(t, "stdout", stdout.String(), "Already up to date for Codex: "+codexSkill+"\n")
	checkOutput(t, "stderr", stderr.String(), "Error: not installed for Claude Code: "+claudeSkill+
		` is not from lgta; move or rename it, and then run "lgta skill install"`+"\n")
}

// TestSkillOnlyUpdate checks that only a skill of another version is replaced, and that nothing is said about the others.
func TestSkillOnlyUpdate(t *testing.T) {
	m := newMachine(t, healthyDocker)
	path := filepath.Join(m.home, ".claude", "skills", "lgta", "SKILL.md")

	checkOutput(t, "stdout", runOK(t, "skill", "install", "--only-update"), "")

	if _, err := os.Stat(path); err == nil {
		t.Error("the skill was installed where it was not before")
	}

	runOK(t, "skill", "install")
	checkOutput(t, "stdout", runOK(t, "skill", "install", "--only-update"), "")

	current, err := os.ReadFile(path) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct{ before, after, stdout string }{
		{string(current) + "outdated", string(current), "Updated the skill for Claude Code: " + path + "\n"},
		{"mine", "mine", ""},
	} {
		if err := os.WriteFile(path, []byte(test.before), 0o600); err != nil {
			t.Fatal(err)
		}

		checkOutput(t, "stdout", runOK(t, "skill", "install", "--only-update"), test.stdout)

		if text, err := os.ReadFile(path); err != nil || string(text) != test.after { //nolint:gosec // as above
			t.Errorf("got the skill %q, %v", text, err)
		}
	}
}

// TestSkillInstallElsewhere checks that the command names the place to which a symbolic link leads.
func TestSkillInstallElsewhere(t *testing.T) {
	m := newMachine(t, healthyDocker)

	elsewhere, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(m.home, ".claude", "skills")
	if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}

	checkOutput(t, "stdout", runOK(t, "skill", "install"), "Installed for Claude Code: "+link+
		"/lgta/SKILL.md (links to "+elsewhere+"/lgta/SKILL.md)\n")
}

// TestSkillInstallWithoutAgents checks that the command does not end quietly when it did nothing.
func TestSkillInstallWithoutAgents(t *testing.T) {
	m := newMachine(t, healthyDocker)
	if err := os.Remove(filepath.Join(m.home, ".claude")); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), "", []string{"skill", "install"}, &stdout, &stderr); code != exitFailed ||
		stderr.String() != "Error: no Claude Code, Codex or pi found\n" {
		t.Errorf("got exit code %d and %q", code, stderr.String())
	}
}

var (
	shellBlock = regexp.MustCompile("(?s)```bash\n(.*?)```")
	codeSpan   = regexp.MustCompile("`([^`\n]+)`")
)

// TestSkillCommands checks that the commands in the skill exist and take the flags and arguments that it gives them.
func TestSkillCommands(t *testing.T) {
	text, err := os.ReadFile(filepath.Join("..", "skill", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}

	var lines []string

	for _, block := range shellBlock.FindAllStringSubmatch(string(text), -1) {
		lines = append(lines, strings.Split(block[1], "\n")...)
	}

	for _, span := range codeSpan.FindAllStringSubmatch(string(text), -1) {
		lines = append(lines, span[1])
	}

	var found []string

	for _, line := range lines {
		// The skill names flags without their command only for review.
		if flag, isFlag := strings.CutPrefix(line, "--"); isFlag {
			name, _, _ := strings.Cut(flag, " ")

			review, _, err := rootCommand("").Find([]string{"review"})
			if err != nil {
				t.Fatal(err)
			}

			if review.Flag(name) == nil {
				t.Errorf("review has no flag %q", line)
			}

			continue
		}

		words := strings.Fields(line)
		if len(words) < 2 || words[0] != "lgta" {
			continue
		}

		root := rootCommand("")

		command, args, err := root.Find(words[1:])
		if err != nil || command == root {
			t.Errorf("%q: there is no such command: %v", line, err)
			continue
		}

		if err := command.ParseFlags(args); err != nil {
			t.Errorf("%q: %v", line, err)
			continue
		}

		if err := command.ValidateArgs(command.Flags().Args()); err != nil {
			t.Errorf("%q: %v", line, err)
		}

		found = append(found, command.Name())
	}

	for _, name := range []string{"review", "reviewers", "show"} {
		if !slices.Contains(found, name) {
			t.Errorf("the skill does not name %q, or this test does not recognise it", name)
		}
	}
}
