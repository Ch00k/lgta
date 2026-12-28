// Package skill teaches the coding agents on a machine to use lgta: it puts a file with instructions, a skill, where
// they look for one.
package skill

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

//go:embed SKILL.md
var content []byte

const fileName = "SKILL.md"

// signature is the line at the top of the skill by which lgta knows its own.
const signature = "\n  written-by: lgta skill install,"

// Place is where some of the agents look for the skill.
type Place struct {
	Agents []string // the names of those on this machine
	base   string   // the home directory, or the one that the user chose for the agent
	dir    string   // of the skill, below the base
}

// State says what is at a place.
type State string

// The states of a place.
const (
	StateMissing  State = "missing"
	StateOutdated State = "outdated" // or edited by the user
	StateCurrent  State = "up to date"
)

// ForeignError says that something is at the place that lgta did not put there.
type ForeignError struct {
	Path string
}

func (e *ForeignError) Error() string {
	return e.Path + ` is not from lgta; move or rename it, and then run "lgta skill install"`
}

// Places returns where the agents on this machine look for skills. An agent counts as there when its command or its
// directory in the home directory is.
func Places() ([]Place, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("finding your home directory: %w; set HOME", err)
	}

	claudeDir := os.Getenv("CLAUDE_CONFIG_DIR")
	claudeBase := claudeDir

	if !filepath.IsAbs(claudeDir) {
		claudeDir, claudeBase = filepath.Join(home, ".claude"), home
	}

	places := []Place{
		{base: claudeBase, dir: filepath.Join(claudeDir, "skills", "lgta")},
		{base: home, dir: filepath.Join(home, ".agents", "skills", "lgta")},
	}

	if isThere("claude", claudeDir) {
		places[0].Agents = []string{"Claude Code"}
	}

	if isThere("codex", filepath.Join(home, ".codex")) {
		places[1].Agents = append(places[1].Agents, "Codex")
	}

	if isThere("pi", filepath.Join(home, ".pi")) {
		places[1].Agents = append(places[1].Agents, "pi")
	}

	var used []Place

	for _, place := range places {
		if len(place.Agents) > 0 {
			used = append(used, place)
		}
	}

	return used, nil
}

func isThere(command, dir string) bool {
	if _, err := exec.LookPath(command); err == nil {
		return true
	}

	info, err := os.Stat(dir) //nolint:gosec // the directory that the user chose for Claude Code

	return err == nil && info.IsDir()
}

// Path returns where the file of the skill belongs.
func (p Place) Path() string { return filepath.Join(p.dir, fileName) }

// Target returns where the file really is. It differs from Path when a symbolic link leads somewhere else.
func (p Place) Target() (string, error) { return resolve(p.Path()) }

// IsElsewhere reports whether a symbolic link puts the file in another place than its path says. Links in the path of the
// home directory, or of the one that the user chose, are no surprise.
func (p Place) IsElsewhere() (bool, error) {
	target, err := p.Target()
	if err != nil {
		return false, err
	}

	base, err := resolve(p.base)
	if err != nil {
		return false, err
	}

	below, err := filepath.Rel(p.base, p.Path())

	return target != filepath.Join(base, below), err
}

// resolve follows the symbolic links in a path whose end may not exist yet.
func resolve(path string) (string, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		parent, err := resolve(filepath.Dir(path))
		return filepath.Join(parent, filepath.Base(path)), err
	}

	if err != nil {
		return "", err
	}

	target, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%s is a symbolic link that leads nowhere; repair or remove it", path)
	}

	return target, err
}

// State finds out whether the skill is there and that of this version. It returns a *ForeignError when something else is
// in its place.
func (p Place) State() (State, error) {
	target, err := p.Target()
	if errors.Is(err, syscall.ENOTDIR) {
		return "", &ForeignError{Path: p.dir}
	}

	if err != nil {
		return "", err
	}

	installed, err := os.ReadFile(target) //nolint:gosec // in the user's own directory for skills

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return p.stateWithoutFile(filepath.Dir(target))
	case err != nil:
		return "", fmt.Errorf("reading the installed skill: %w", err)
	case bytes.Equal(installed, content):
		return StateCurrent, nil
	case isOwn(installed):
		return StateOutdated, nil
	default:
		return "", &ForeignError{Path: p.Path()}
	}
}

// stateWithoutFile looks whether the directory of the skill is somebody else's.
func (p Place) stateWithoutFile(dir string) (State, error) {
	entries, err := os.ReadDir(dir)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return StateMissing, nil
	case err != nil:
		return "", fmt.Errorf("reading the directory of the skill: %w", err)
	case len(entries) > 0:
		return "", &ForeignError{Path: p.dir}
	default:
		return StateMissing, nil
	}
}

// isOwn looks for the signature between the two lines of dashes at the top of a skill.
func isOwn(installed []byte) bool {
	text, isSkill := strings.CutPrefix(string(installed), "---\n")
	top, _, _ := strings.Cut(text, "\n---")

	return isSkill && strings.Contains(top, signature)
}

// Install writes the skill, unless the one of this version is there already, and returns what was there before. It leaves
// everything alone that is not from lgta, and then returns a *ForeignError.
func (p Place) Install() (State, error) {
	before, err := p.State()
	if err != nil || before == StateCurrent {
		return before, err
	}

	target, err := p.Target()
	if err != nil {
		return "", err
	}

	if err := write(target); err != nil {
		return "", fmt.Errorf("writing the skill: %w", err)
	}

	return before, nil
}

// write replaces the file in one step, so that an agent never reads half of it.
func write(target string) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // like the other skills
		return err
	}

	file, err := os.CreateTemp(dir, fileName+".*")
	if err != nil {
		return err
	}

	_, err = file.Write(content)
	err = errors.Join(err, file.Chmod(0o644), file.Close())

	if err == nil {
		err = os.Rename(file.Name(), target)
	}

	if err != nil {
		return errors.Join(err, os.Remove(file.Name()))
	}

	return nil
}
