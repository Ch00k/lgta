package gitrepo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Ch00k/lgta/internal/filelock"
)

// ErrCommitGone is returned when the server does not have a commit, for example after a force push.
var ErrCommitGone = errors.New("the server does not have the commit any more")

// Cache keeps one clone per remote repository.
type Cache struct {
	Dir string // may not exist yet
}

// Remote is a repository on a server.
type Remote struct {
	URL   string // HTTPS, or HTTP on the same machine; without credentials
	Token string // for reading the repository; can be empty for a public one
}

const (
	// keptRefs is where a clone keeps the commits it fetched, each under its own ID. This saves them from git's cleanup.
	keptRefs = "refs/lgta/"

	// credentialHelper is a shell function that gives git the token from its environment. Git runs it with one argument,
	// which is "get" when it wants a credential. Both forges take any user name with most tokens, but GitLab only this one
	// with a token from an OAuth login.
	credentialHelper = `!f() { test "$1" = get && printf 'username=oauth2\npassword=%s\n' "$` + tokenVariable +
		`"; }; f`
	tokenVariable = "LGTA_GIT_TOKEN" //nolint:gosec // the name of the variable

	// unusedAfter is the age of the last fetch at which a clone is removed.
	unusedAfter = 30 * 24 * time.Hour
)

var fullCommitID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// Fetch returns the clone of a repository, with these commits and their whole history in it. The commits are full IDs.
//
// Several processes can use the same clone. One that is damaged is made again.
func (c Cache) Fetch(ctx context.Context, remote Remote, commits ...string) (*Repo, error) {
	address, err := parseRemote(remote.URL)
	if err != nil {
		return nil, err
	}

	for _, commit := range commits {
		if !fullCommitID.MatchString(commit) {
			return nil, fmt.Errorf("%q is not a full commit ID", commit)
		}
	}

	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating the cache: %w", err)
	}

	dir := filepath.Join(c.Dir, cloneName(address))
	lock := dir + lockSuffix

	unlock, err := filelock.Lock(ctx, lock, nil)
	if err != nil {
		return nil, fmt.Errorf("waiting for another lgta to fetch: %w", err)
	}
	defer unlock()

	// RemoveUnused goes by the time of the lock file.
	if err := os.Chtimes(lock, time.Time{}, time.Now()); err != nil {
		return nil, fmt.Errorf("marking the clone as used: %w", err)
	}

	if err := removeLeftovers(dir); err != nil {
		return nil, fmt.Errorf("removing what an interrupted fetch left: %w", err)
	}

	err = fetchInto(ctx, dir, address, remote.Token, commits)
	if err != nil && ctx.Err() == nil && isDamaged(ctx, dir) {
		err = replaceClone(ctx, dir, address, remote.Token, commits)
	}

	if err != nil {
		return nil, err
	}

	return &Repo{git: cloneGit(dir)}, nil
}

// RemoveUnused removes the clones that nobody has fetched into for 30 days. The next Fetch makes them again.
func (c Cache) RemoveUnused(ctx context.Context) error {
	entries, err := os.ReadDir(c.Dir)
	if err != nil {
		return fmt.Errorf("looking for clones: %w", err)
	}

	var failed error

	for _, entry := range entries {
		if cloneLock.MatchString(entry.Name()) {
			dir := filepath.Join(c.Dir, strings.TrimSuffix(entry.Name(), lockSuffix))
			failed = errors.Join(failed, removeIfUnused(ctx, dir))
		}
	}

	return failed
}

// removeIfUnused removes one clone. Its lock file stays: a process that waits for the lock at this moment would
// otherwise get that of a file which nobody else sees any more.
func removeIfUnused(ctx context.Context, dir string) error {
	lock := dir + lockSuffix
	isUnused := func() bool {
		info, err := os.Lstat(lock)
		return err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > unusedAfter
	}

	if !isUnused() {
		return nil
	}

	unlock, err := filelock.Lock(ctx, lock, nil)
	if err != nil {
		return err
	}
	defer unlock()

	// Whoever had the lock can have fetched into the clone.
	if !isUnused() {
		return nil
	}

	return errors.Join(os.RemoveAll(dir), os.RemoveAll(dir+replacementSuffix))
}

// removeLeftovers removes what fetches that were interrupted left in a clone whose lock this process has: packs that are
// not complete, and the marks that keep git from ever cleaning up a pack that no ref leads to.
//
// Git's own cleanup ends before the lock is given up. Only one whose lgta was stopped can still run, and it changes
// nothing in the clone when its files are gone.
func removeLeftovers(dir string) error {
	packs := filepath.Join(dir, "objects", "pack")

	// In a damaged clone this directory can be missing. Fetching finds that out.
	entries, _ := os.ReadDir(packs)

	var failed error

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "tmp_") || strings.HasSuffix(entry.Name(), ".keep") {
			failed = errors.Join(failed, os.RemoveAll(filepath.Join(packs, entry.Name())))
		}
	}

	return failed
}

// replaceClone makes a damaged clone again. The damaged one stays until the new one is complete.
func replaceClone(ctx context.Context, dir string, address *url.URL, token string, commits []string) error {
	replacement := dir + replacementSuffix

	// Left over when the process was killed.
	if err := os.RemoveAll(replacement); err != nil {
		return fmt.Errorf("replacing a damaged clone: %w", err)
	}

	if err := fetchInto(ctx, replacement, address, token, commits); err != nil {
		return errors.Join(err, os.RemoveAll(replacement))
	}

	if err := errors.Join(os.RemoveAll(dir), os.Rename(replacement, dir)); err != nil {
		return fmt.Errorf("replacing a damaged clone: %w", err)
	}

	return nil
}

// isDamaged looks for damage in a clone whose lock this process has. It finds what keeps git from working with the
// clone, but does not read all content.
func isDamaged(ctx context.Context, dir string) bool {
	g := cloneGit(dir)

	for _, args := range [][]string{
		{"rev-list", "--quiet", "--all"},
		{"rev-list", "--quiet", "--objects", "--no-walk", "--all"},
	} {
		if _, err := g.output(ctx, nil, args...); err != nil {
			return ctx.Err() == nil
		}
	}

	damaged := false
	objects := filepath.Join(dir, "objects")

	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		// Git gets by with what is left over among the objects.
		if err == nil && path == objects {
			return filepath.SkipDir
		}

		if err != nil || entry.IsDir() {
			return err
		}

		info, err := entry.Info()
		if err != nil {
			return err
		}

		// Lock files are from a git that was killed. A ref becomes empty when the computer goes down.
		isRef := filepath.Base(filepath.Dir(path)) == filepath.Base(keptRefs)
		if strings.HasSuffix(path, ".lock") || (isRef && info.Size() == 0) {
			damaged = true
			return filepath.SkipAll
		}

		return nil
	})

	return damaged || err != nil
}

func parseRemote(raw string) (*url.URL, error) {
	address, err := url.Parse(raw)

	// The address stays out of the error, because it can contain a password.
	if err != nil || (address.Scheme != "https" && address.Scheme != "http") || address.Host == "" ||
		address.User != nil {
		return nil, errors.New("a repository is fetched from an HTTPS address without a login in it")
	}

	return address, nil
}

var (
	unsafeInName = regexp.MustCompile(`[^A-Za-z0-9.-]+`)
	// cloneLock matches the lock file beside a clone with a name from cloneName.
	cloneLock = regexp.MustCompile(`^[A-Za-z0-9.-]+-[0-9a-f]{12}\.git\.lock$`)
)

// What follows the name of a clone in the names of its lock file, and of the clone that is to replace it.
const (
	lockSuffix        = ".lock"
	replacementSuffix = ".new"
)

// cloneName returns the directory name for the clone of a remote repository. The readable part can be the same for two
// repositories, the hash is not.
func cloneName(address *url.URL) string {
	readable := unsafeInName.ReplaceAllString(address.Host+strings.TrimSuffix(address.Path, ".git"), "-")
	hash := sha256.Sum256([]byte(address.String()))

	return fmt.Sprintf("%.100s-%s.git", readable, hex.EncodeToString(hash[:6]))
}

// cloneGit returns the git for the clone in dir.
func cloneGit(dir string) *git {
	return isolatedGit(dir, "if this happens again, delete the clone in "+dir)
}

// fetchInto brings the clone in dir up to date, and creates it first if needed.
func fetchInto(ctx context.Context, dir string, address *url.URL, token string, commits []string) error {
	objectFormat := "sha1"
	if slices.ContainsFunc(commits, func(commit string) bool { return len(commit) == sha256.Size*2 }) {
		objectFormat = "sha256"
	}

	g := cloneGit(dir)
	if err := initRepo(ctx, g, objectFormat); err != nil {
		return err
	}

	var refspecs []string

	for _, commit := range slices.Compact(slices.Sorted(slices.Values(commits))) {
		_, err := g.line(ctx, "rev-parse", "--verify", "--quiet", keptRefs+commit)
		if err != nil {
			refspecs = append(refspecs, commit+":"+keptRefs+commit)
		}
	}

	if len(refspecs) > 0 {
		args := append([]string{
			"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", address.String(),
		}, refspecs...)

		if _, err := remoteGit(dir, address, token).output(ctx, nil, args...); err != nil {
			return explainFetch(err, address)
		}
	}

	// Checks that all directories and files of these commits are there, without reading the files.
	args := append([]string{"rev-list", "--quiet", "--objects", "--no-walk"}, commits...)
	_, err := g.output(ctx, nil, args...)

	return err
}

// remoteGit returns a git that can talk to the server at address. Only that server gets the token.
func remoteGit(dir string, address *url.URL, token string) *git {
	g := isolatedGit(dir, "")

	g.options = append(g.options,
		"-c", "protocol."+address.Scheme+".allow=always",
		"-c", "http.followRedirects=false",
		// Gives up on a connection that is silent for two minutes. A server that prepares a large answer sends a few
		// bytes every five seconds.
		"-c", "http.lowSpeedLimit=1",
		"-c", "http.lowSpeedTime=120",
		// Packs are written to the disk safely, single objects are not.
		"-c", "fetch.unpackLimit=1",
		// The occasional cleanup after a fetch has to end before the lock is given up.
		"-c", "gc.autoDetach=false",
		"-c", "maintenance.autoDetach=false",
	)

	if token != "" {
		g.options = append(
			g.options,
			"-c", "credential."+address.Scheme+"://"+address.Host+".helper="+credentialHelper,
		)
		g.env = append(g.env, tokenVariable+"="+token)
	}

	return g
}

// explainFetch says what to do about the common failures of git fetch.
func explainFetch(err error, address *url.URL) error {
	var failed *commandError
	if !errors.As(err, &failed) {
		return err
	}

	contains := func(parts ...string) bool {
		return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(failed.message, part) })
	}

	place := address.Host + address.Path

	switch {
	case contains("not our ref", "no such remote ref", "unadvertised object"):
		return fmt.Errorf(
			"fetching %s: %w; the change was probably updated just now, so try again",
			place,
			ErrCommitGone,
		)
	case contains("Authentication failed", "could not read Username", "returned error: 403", "' not found"):
		advice := `give it read access to the code of the repository ("Contents" on GitHub, "read_repository" on GitLab)`
		if reason := serverMessage(failed.message); reason != "" {
			advice += "; the server says: " + reason
		}

		return fmt.Errorf("fetching %s: the server refused the token; %s", place, advice)
	case contains("returned error: 30"):
		return fmt.Errorf("fetching %s: the server redirects to another address, which could give the token away; "+
			"check the url of the forge in the profile", place)
	default:
		return fmt.Errorf("fetching %s: %w", place, err)
	}
}

// serverMessage returns what the server told the user, which git marks in its output, on one line.
func serverMessage(printed string) string {
	var said []string

	for line := range strings.Lines(printed) {
		if text, ok := strings.CutPrefix(line, "remote:"); ok {
			said = append(said, strings.Fields(text)...)
		}
	}

	return strings.Join(said, " ")
}
