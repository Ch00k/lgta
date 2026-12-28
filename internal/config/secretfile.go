package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// plainFileName matches the names that init gives and the documentation uses. Another name in the profile can be the
// secret itself, put there by mistake, so no message repeats it.
var plainFileName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*-(token|key)$`)

// readSecretFile returns the content of a file in AuthDir. Only the user may have access to it.
func readSecretFile(setting, name string, howToSave func(name string) string) (string, error) {
	dir, err := AuthDir()
	if err != nil {
		return "", err
	}

	path := filepath.Join(dir, name)
	shown := "the file in " + dir + " that " + setting + " names"
	advice := "check the name, or " + howToSave("NAME")

	if plainFileName.MatchString(name) {
		shown = path + " (" + setting + ")"
		advice = howToSave(name)
	}

	info, err := os.Stat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("%s does not exist; %s", shown, advice)
	case err != nil:
		return "", fmt.Errorf("%s cannot be read: %w", shown, withoutPath(err))
	case !info.Mode().IsRegular():
		return "", fmt.Errorf("%s is not a file", shown)
	case info.Mode().Perm()&0o077 != 0:
		return "", fmt.Errorf(
			"%s is open to other users; run chmod 600 on it",
			shown,
		)
	}

	content, err := os.ReadFile(path) //nolint:gosec // the user names the file
	if err != nil {
		return "", fmt.Errorf("%s cannot be read: %w", shown, withoutPath(err))
	}

	if strings.TrimSpace(string(content)) == "" {
		return "", fmt.Errorf("%s is empty; %s", shown, advice)
	}

	return string(content), nil
}

// withoutPath returns the reason of an error about a file.
func withoutPath(err error) error {
	if failed, ok := errors.AsType[*fs.PathError](err); ok {
		return failed.Err
	}

	return err
}

func quoteForShell(text string) string { return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'" }

// saveWithLgta says how to save a secret of the profile at the path.
func saveWithLgta(path string) func(name string) string {
	return func(name string) string { return `run "` + TokenCommandLine(name, path) + `"` }
}

// ClaudeSignIn returns the command that creates and saves the token of a Claude subscription for the profile at the path.
func ClaudeSignIn(path string) string { return "lgta login claude " + Option(path) }

// TokenCommandLine returns the command that asks for a secret of the profile at the path and saves it in the file.
func TokenCommandLine(name, path string) string {
	line := "lgta token " + name
	if path != "" && !IsInDir(path) {
		line += " " + Option(path)
	}

	return line
}

// SecretFile is a file for a token or an API key in AuthDir.
type SecretFile struct {
	Name string // for token_file or key_file
	dir  string
}

// SecretFiles returns the files that a profile of this name has left behind with a token or an API key of what the name
// says, the newest first, and a free one for another. The name of the free one starts with that of the profile. It is
// neither there, because the forges show a secret only once, nor in one of the profiles, also if the user has not saved
// the secret yet.
func (f Files) SecretFiles(name, kind, profile string) (saved []SecretFile, free SecretFile, err error) {
	dir, err := AuthDir()
	if err != nil {
		return nil, SecretFile{}, err
	}

	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, SecretFile{}, fmt.Errorf("looking for saved tokens and keys: %w", err)
	}

	// As plainFileName wants it.
	own := strings.ReplaceAll(strings.ToLower(profile), "_", "-") + "-" + name
	pattern := regexp.MustCompile("^" + regexp.QuoteMeta(own) + `(-\d{1,3})?-` + regexp.QuoteMeta(kind) + "$")
	times := map[string]time.Time{}

	for _, entry := range entries {
		file := SecretFile{Name: entry.Name(), dir: dir}
		if info, err := os.Stat(file.Path()); pattern.MatchString(file.Name) && err == nil && info.Size() > 0 &&
			!f.hasSecretIn(file.Name) {
			saved = append(saved, file)
			times[file.Name] = info.ModTime()
		}
	}

	slices.SortStableFunc(saved, func(a, b SecretFile) int { return times[b.Name].Compare(times[a.Name]) })

	free = SecretFile{Name: own + "-" + kind, dir: dir}
	for number := 2; free.Exists() || f.hasSecretIn(free.Name); number++ {
		free.Name = fmt.Sprintf("%s-%d-%s", own, number, kind)
	}

	return saved, free, nil
}

// OpenSecretFile returns the file of this name, which a profile has for a token or an API key.
func OpenSecretFile(name string) (SecretFile, error) {
	dir, err := AuthDir()

	return SecretFile{Name: name, dir: dir}, err
}

// Path returns where the file is.
func (f SecretFile) Path() string { return filepath.Join(f.dir, f.Name) }

// Exists reports whether something is in the file.
func (f SecretFile) Exists() bool {
	info, err := os.Stat(f.Path())
	return err == nil && info.Size() > 0
}

// Save writes the secret. It never replaces another one.
func (f SecretFile) Save(secret string) error {
	if f.Exists() {
		return fmt.Errorf("%s was created in the meantime; start again", f.Path())
	}

	return f.Replace(secret)
}

// Replace writes the secret, in place of another one if there is one.
func (f SecretFile) Replace(secret string) error {
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return fmt.Errorf("creating the directory for tokens and keys: %w", err)
	}

	file, err := os.CreateTemp(f.dir, ".new-*") // which only the user can read
	if err != nil {
		return fmt.Errorf("saving a secret: %w", err)
	}

	_, err = file.WriteString(secret + "\n")
	if err = errors.Join(err, file.Close()); err == nil {
		err = os.Rename(file.Name(), f.Path())
	}

	if err != nil {
		return fmt.Errorf("saving a secret: %w", errors.Join(err, os.Remove(file.Name())))
	}

	return nil
}
