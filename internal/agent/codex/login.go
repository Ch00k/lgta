package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/container"
	"github.com/Ch00k/lgta/internal/filelock"
)

const (
	// homeDir is where a container has Codex's own directory, with the login.
	homeDir = "/codex"
	// authFile is the file in it that Codex keeps the login in.
	authFile = "auth.json"

	// maxSecrets is how many tokens a run remembers, enough for several renewals. An agent could otherwise fill the memory
	// with made-up ones.
	maxSecrets = 30

	deviceCodeAdvice = "Codex signs in with a code. If ChatGPT does not accept it, turn on device code login in the " +
		"security settings of ChatGPT, or ask the admin of your workspace to allow it."
)

// colour matches what Codex prints to colour its text.
var colour = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// Login is the ChatGPT login that lgta keeps for its own runs of Codex. Codex replaces the login from time to time
// while it runs, and the one before stops working then. So only one run at a time gets it, as a copy in a directory of
// its own, and what Codex made of the copy is kept.
type Login struct {
	dir     string
	command string // that signs in
}

// NewLogin returns the login that is kept in the directory, which may not exist yet. The command is what the user runs to
// sign in.
func NewLogin(dir, command string) *Login {
	return &Login{dir: dir, command: command}
}

func (l *Login) keptPath() string { return filepath.Join(l.dir, authFile) }

// copyDir is the directory for the one run that has the login. After a run it is gone, so when it is there at the start
// of a run, lgta was killed during the one before.
func (l *Login) copyDir() string { return filepath.Join(l.dir, "run") }

// advice says how to get a login that works.
func (l *Login) advice() string { return `run "` + l.command + `"` }

// mark is what all containers with this login have in common.
func (l *Login) mark() string {
	sum := sha256.Sum256([]byte(l.dir))
	return "codex-" + hex.EncodeToString(sum[:])[:16]
}

// read returns the login that is kept.
func (l *Login) read() (*credentials, error) {
	content, err := readUntrusted(l.keptPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("there is no Codex login; %s", l.advice())
	}

	if err != nil {
		return nil, fmt.Errorf("reading the Codex login %s: %w", l.keptPath(), err)
	}

	kept, err := parseCredentials(content)
	if err != nil {
		return nil, fmt.Errorf("the Codex login in %s is unusable, because %w; %s", l.keptPath(), err, l.advice())
	}

	return kept, nil
}

// SignIn lets the user sign in to ChatGPT and keeps the login in place of an earlier one. It passes on to show what the
// user has to do, line by line.
func (l *Login) SignIn(ctx context.Context, runner runner, show func(line string)) error {
	unlock, err := l.lock(ctx, runner)
	if err != nil {
		return err
	}
	defer unlock()

	if err := os.Mkdir(l.copyDir(), 0o700); err != nil {
		return fmt.Errorf("creating a directory for the sign-in: %w", err)
	}
	defer func() {
		if err := l.finish(context.WithoutCancel(ctx), runner, nil); err != nil {
			runner.Report("%v", err)
		}
	}()

	show(deviceCodeAdvice)

	err = runner.Run(ctx, l.access().task(container.Task{
		Command: append([]string{"codex", "login", "--device-auth", "--config", `cli_auth_credentials_store="file"`},
			settings...),
		Output: func(line []byte) error {
			show(colour.ReplaceAllString(string(line), ""))
			return nil
		},
	}))

	var exit *container.ExitError

	switch {
	case errors.As(err, &exit) && !exit.OutOfMemory:
		return fmt.Errorf("the sign-in failed: %s", agent.ExcerptEnd(exit.Stderr))
	case err != nil:
		return err
	}

	content, err := readUntrusted(filepath.Join(l.copyDir(), authFile))
	if err != nil {
		return fmt.Errorf("the sign-in left no login behind: %w", err)
	}

	if _, err := parseCredentials(content); err != nil {
		return fmt.Errorf("the sign-in left no usable login behind, because %w", err)
	}

	return l.keep(content)
}

// lend calls use with a copy of the login while no other run has one, and keeps what became of the copy.
func (l *Login) lend(ctx context.Context, runner runner, use func(access) error) error {
	unlock, err := l.lock(ctx, runner)
	if err != nil {
		return err
	}
	defer unlock()

	kept, err := l.read()
	if err != nil {
		return err
	}

	if err := os.Mkdir(l.copyDir(), 0o700); err != nil {
		return fmt.Errorf("creating a directory for the Codex login: %w", err)
	}

	if err := os.WriteFile(filepath.Join(l.copyDir(), authFile), kept.document(), 0o600); err != nil {
		return errors.Join(fmt.Errorf("copying the Codex login: %w", err), removeAll(l.copyDir()))
	}

	usedErr := use(l.access(kept.secrets()...))

	// The next run tries again, so this one can still give its answer.
	if err := l.finish(context.WithoutCancel(ctx), runner, kept); err != nil {
		runner.Report("%v", err)
	}

	return usedErr
}

// access gives a container the copy of the login, which has these secrets when it starts.
func (l *Login) access(secrets ...string) access {
	seen := slices.Clone(secrets)

	return access{
		mark:   l.mark(),
		hosts:  []string{signInHost, planHost},
		mounts: []container.Mount{{Source: l.copyDir(), Target: homeDir, Writable: true}},
		env:    map[string]string{"CODEX_HOME": homeDir},
		hidden: func() []string {
			current := l.copiedSecrets()

			// The agent can remove a token from the copy after reading it.
			for _, secret := range current {
				if len(seen) < maxSecrets && !slices.Contains(seen, secret) {
					seen = append(seen, secret)
				}
			}

			return slices.Concat(seen, current)
		},
	}
}

// copiedSecrets returns the tokens that are in the copy now, because Codex can have renewed them during the run. It
// leaves out short ones: a real token is far longer, and removing a planted one would garble the answer.
func (l *Login) copiedSecrets() []string {
	const shortest = 20

	content, err := readUntrusted(filepath.Join(l.copyDir(), authFile))
	if err != nil {
		return nil
	}

	copied, err := parseCredentials(content)
	if err != nil {
		return nil
	}

	return slices.DeleteFunc(copied.secrets(), func(secret string) bool { return len(secret) < shortest })
}

// lock waits until no other run has the login, and then finishes the one before if lgta was killed during it.
func (l *Login) lock(ctx context.Context, runner runner) (unlock func(), err error) {
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating the directory for the Codex login: %w", err)
	}

	unlock, err = filelock.Lock(ctx, filepath.Join(l.dir, "lock"), func() {
		runner.Report("Waiting for another run that uses the Codex login.")
	})
	if err != nil {
		return nil, err
	}

	if err := l.recover(ctx, runner); err != nil {
		unlock()
		return nil, err
	}

	return unlock, nil
}

func (l *Login) recover(ctx context.Context, runner runner) error {
	if _, err := os.Lstat(l.copyDir()); errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	// Without a login to compare with, the copy cannot be trusted.
	kept, err := l.read()
	if err != nil {
		kept = nil
	}

	return l.finish(ctx, runner, kept)
}

// finish ends a run: it takes the login back from the copy, unless kept is nil, and removes the copy. After an error the
// copy is still there, so that the next run does this again.
func (l *Login) finish(ctx context.Context, runner runner, kept *credentials) error {
	// The container can still be there, after a crash or when Docker did not remove it, and Codex can still change the
	// login.
	if err := runner.RemoveMarked(ctx, l.mark()); err != nil {
		return err
	}

	if kept != nil {
		if err := l.takeBack(kept, runner); err != nil {
			return err
		}
	}

	if err := removeAll(l.copyDir()); err != nil {
		return fmt.Errorf("removing the copy of the Codex login: %w", err)
	}

	return nil
}

// takeBack keeps the login in the copy, if Codex changed it. The reviewed code can have made the agent write anything
// there, so a copy that is not a newer login of the same account is ignored.
func (l *Login) takeBack(kept *credentials, runner runner) error {
	content, err := readUntrusted(filepath.Join(l.copyDir(), authFile))
	if err == nil {
		var renewed *credentials

		if renewed, err = kept.renew(content); err == nil && string(renewed.document()) != string(kept.document()) {
			if err := l.keep(renewed.document()); err != nil {
				return err
			}
		}
	}

	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		runner.Report("Ignored what a run of Codex made of its login, because %v.", err)
	}

	return nil
}

// keep replaces the login that is kept, at once or not at all.
func (l *Login) keep(content []byte) error {
	temporary := l.keptPath() + ".new"

	if err := writeSynced(temporary, content); err != nil {
		return fmt.Errorf("saving the Codex login: %w", errors.Join(err, os.Remove(temporary)))
	}

	if err := os.Rename(temporary, l.keptPath()); err != nil {
		return fmt.Errorf("saving the Codex login: %w", err)
	}

	return nil
}

func writeSynced(path string, content []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // the caller's own path
	if err != nil {
		return err
	}

	_, err = file.Write(content)

	return errors.Join(err, file.Sync(), file.Close())
}

// removeAll removes a directory that a container could write to, also when the container took away the permission to
// look into a part of it. Nothing may write there any more.
func removeAll(dir string) error {
	if err := os.RemoveAll(dir); err == nil {
		return nil
	}

	// What goes wrong here shows when removing fails again.
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, _ error) error {
		if entry != nil && entry.IsDir() {
			_ = os.Chmod(path, 0o700) //nolint:gosec // a directory needs the right to enter it
		}

		return nil
	})

	return os.RemoveAll(dir)
}
