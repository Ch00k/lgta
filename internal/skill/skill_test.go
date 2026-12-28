package skill

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// newHome gives the test a home directory and a PATH with nothing in them.
func newHome(t *testing.T) string {
	t.Helper()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")

	return home
}

func makeDir(t *testing.T, path string) {
	t.Helper()

	if err := os.MkdirAll(path, 0o700); err != nil { //nolint:gosec // the test's own directory
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	makeDir(t, filepath.Dir(path))

	if err := os.WriteFile(path, []byte(text), 0o700); err != nil { //nolint:gosec // some have to be executable
		t.Fatal(err)
	}
}

// forClaude returns the place for Claude Code in a home directory that has no other agent.
func forClaude(t *testing.T, home string) Place {
	t.Helper()
	makeDir(t, filepath.Join(home, ".claude"))

	places, err := Places()
	if err != nil || len(places) != 1 {
		t.Fatalf("got %v, %v", places, err)
	}

	return places[0]
}

// TestPlaces checks which agents count as there, by their directory and by their command, and where each looks.
func TestPlaces(t *testing.T) {
	home := newHome(t)

	if places, err := Places(); err != nil || len(places) != 0 {
		t.Errorf("without agents: got %v, %v", places, err)
	}

	makeDir(t, filepath.Join(home, ".claude"))
	makeDir(t, filepath.Join(home, ".codex"))
	writeFile(t, filepath.Join(os.Getenv("PATH"), "pi"), "#!/bin/sh\n")

	places, err := Places()
	if err != nil || len(places) != 2 {
		t.Fatalf("got %v, %v", places, err)
	}

	for i, want := range []struct {
		agents []string
		path   string
	}{
		{[]string{"Claude Code"}, ".claude/skills/lgta/SKILL.md"},
		{[]string{"Codex", "pi"}, ".agents/skills/lgta/SKILL.md"},
	} {
		if !slices.Equal(places[i].Agents, want.agents) || places[i].Path() != filepath.Join(home, want.path) {
			t.Errorf("got %q in %s", places[i].Agents, places[i].Path())
		}
	}

	// On macOS, every temporary directory is behind a link.
	other := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), other); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CLAUDE_CONFIG_DIR", other)

	places, err = Places()
	if err != nil || places[0].Path() != filepath.Join(other, "skills", "lgta", "SKILL.md") {
		t.Errorf("got %v, %v", places, err)
	}

	if isElsewhere, err := places[0].IsElsewhere(); err != nil || isElsewhere {
		t.Errorf("a directory that the user chose is reported as elsewhere: %v, %v", isElsewhere, err)
	}
}

// TestInstall installs the skill, finds it up to date, and replaces one of another version.
func TestInstall(t *testing.T) {
	place := forClaude(t, newHome(t))

	for _, before := range []State{StateMissing, StateCurrent, StateOutdated} {
		if before == StateOutdated {
			writeFile(t, place.Path(), strings.Replace(string(content), "# Reviews", "# Old reviews", 1))
		}

		if state, err := place.State(); err != nil || state != before {
			t.Errorf("got the state %q, %v; want %q", state, err, before)
		}

		if got, err := place.Install(); err != nil || got != before {
			t.Errorf("got %q, %v; want %q", got, err, before)
		}

		if installed, err := os.ReadFile(place.Path()); err != nil || !bytes.Equal(installed, content) {
			t.Errorf("after %q, the skill is not installed: %v", before, err)
		}
	}

	entries, err := os.ReadDir(filepath.Dir(place.Path()))
	if err != nil || len(entries) != 1 {
		t.Errorf("got %v, %v next to the skill", entries, err)
	}
}

// TestInstallForeign checks that nothing is replaced that is not from lgta.
func TestInstallForeign(t *testing.T) {
	tests := map[string]string{ // a file with its text
		".claude/skills/lgta/SKILL.md":  "---\nname: lgta\n---\n\nmetadata:" + signature + " but not at the top\n",
		".claude/skills/lgta/README.md": "something else",
		".claude/skills/lgta":           "a file",
	}

	for name, text := range tests {
		t.Run(name, func(t *testing.T) {
			home := newHome(t)
			path := filepath.Join(home, name)
			writeFile(t, path, text)

			_, err := forClaude(t, home).Install()
			if !errors.As(err, new(*ForeignError)) {
				t.Errorf("got the error %v", err)
			}

			kept, err := os.ReadFile(path) //nolint:gosec // the test's own file
			if err != nil || string(kept) != text {
				t.Errorf("the file has %q now, %v", kept, err)
			}
		})
	}
}

// TestInstallThroughLink checks that the skill goes where a symbolic link leads, that the user can see where that is, and
// that the link stays.
func TestInstallThroughLink(t *testing.T) {
	for _, link := range []string{".claude/skills", ".claude/skills/lgta", ".claude/skills/lgta/SKILL.md"} {
		t.Run(link, func(t *testing.T) {
			home := newHome(t)
			place := forClaude(t, home)
			elsewhere := filepath.Join(t.TempDir(), "elsewhere")
			makeDir(t, filepath.Dir(filepath.Join(home, link)))

			if filepath.Ext(link) == ".md" {
				writeFile(t, elsewhere, string(content)+"old")
			} else {
				makeDir(t, elsewhere)
			}

			if err := os.Symlink(elsewhere, filepath.Join(home, link)); err != nil {
				t.Fatal(err)
			}

			if _, err := place.Install(); err != nil {
				t.Fatal(err)
			}

			target, err := place.Target()
			if err != nil {
				t.Fatal(err)
			}

			real, err := filepath.EvalSymlinks(elsewhere)
			if err != nil || !strings.HasPrefix(target, real) {
				t.Errorf("the skill is in %s, %v", target, err)
			}

			installed, err := os.ReadFile(target) //nolint:gosec // the test's own file
			if err != nil || !bytes.Equal(installed, content) {
				t.Errorf("the skill is not installed: %v", err)
			}

			if isElsewhere, err := place.IsElsewhere(); err != nil || !isElsewhere {
				t.Errorf("got %v, %v", isElsewhere, err)
			}

			if info, err := os.Lstat(filepath.Join(home, link)); err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Errorf("the link is gone: %v, %v", info, err)
			}
		})
	}
}

// TestLinks checks that a home directory that is a link itself is no surprise, and what is said about a broken link.
func TestLinks(t *testing.T) {
	home := newHome(t)
	linked := filepath.Join(t.TempDir(), "home")

	if err := os.Symlink(home, linked); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", linked)

	place := forClaude(t, linked)
	if isElsewhere, err := place.IsElsewhere(); err != nil || isElsewhere {
		t.Errorf("got %v, %v", isElsewhere, err)
	}

	if err := os.Symlink("/no/such/directory", filepath.Join(home, ".claude", "skills")); err != nil {
		t.Fatal(err)
	}

	if _, err := place.Install(); err == nil || !strings.Contains(err.Error(), "leads nowhere") {
		t.Errorf("got the error %v", err)
	}
}

// TestContent checks what the agents and lgta need at the top of the skill, and that it names the settings with which
// the user keeps reviews away. Without them, an agent sends code of other people to the vendors of the reviewers.
func TestContent(t *testing.T) {
	if !isOwn(content) {
		t.Error("lgta does not recognise its own skill")
	}

	// Codex and pi refuse longer ones.
	_, description, _ := strings.Cut(string(content), "\ndescription: ")
	description, _, _ = strings.Cut(description, "\n")

	if len(description) == 0 || len(description) > 1024 || strings.Contains(description, ": ") {
		t.Errorf("this is no usable description: %q", description)
	}

	for _, setting := range []string{"`repositories`", "`lgta: skip`"} {
		if !strings.Contains(string(content), setting) {
			t.Errorf("the skill does not name %s", setting)
		}
	}
}
