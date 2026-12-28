package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Local is a repository of the user. Nothing in it is ever changed.
type Local struct {
	git *git
	dir string
}

// Branch is the branch that the user is on.
type Branch struct {
	Name      string // on the remote
	RemoteURL string // can contain a password
}

// ErrNoRemote says that no change can belong to a branch.
var ErrNoRemote = errors.New("the repository has no remote, so it has no pull requests; pass the URL of the change")

// UnknownRevisionError says that the repository has no branch or commit of this name.
type UnknownRevisionError struct {
	Revision string
	Similar  string // a branch of a remote with this name, or empty
}

func (e *UnknownRevisionError) Error() string {
	if e.Similar != "" {
		return fmt.Sprintf("there is no branch %q here; did you mean %s?", e.Revision, e.Similar)
	}

	return fmt.Sprintf("there is no branch or commit %q here; check its spelling or fetch it", e.Revision)
}

// OpenLocal opens the repository that dir is in. It can be a worktree or a bare repository.
func OpenLocal(ctx context.Context, dir string) (*Local, error) {
	l := &Local{git: userGit(dir), dir: dir}

	if _, err := l.git.line(ctx, "rev-parse", "--git-dir"); err != nil {
		if exitCode(err) > 0 && strings.Contains(err.Error(), "not a git repository") {
			return nil, fmt.Errorf("%s is not in a git repository; change to the directory of the project", dir)
		}

		return nil, err
	}

	return l, nil
}

// Describe returns the directory of the checkout, and a short name for it with the branch, such as "lgta:main". They are only
// for the log, so what git cannot tell is replaced by something close.
func (l *Local) Describe(ctx context.Context) (dir, name string) {
	dir, err := l.git.line(ctx, "rev-parse", "--show-toplevel")
	if err != nil || dir == "" {
		dir = l.dir
	}

	branch, err := l.git.line(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		branch = "HEAD"
	}

	return dir, filepath.Base(dir) + ":" + branch
}

// Head returns the commit that is checked out.
func (l *Local) Head(ctx context.Context) (string, error) {
	sha, err := l.commit(ctx, "HEAD")
	if exitCode(err) == 1 {
		return "", errors.New("the current branch has no commits yet; commit something first")
	}

	return sha, err
}

// Commit returns the commit that a branch, tag or other revision names, or an *UnknownRevisionError.
func (l *Local) Commit(ctx context.Context, revision string) (string, error) {
	sha, err := l.commit(ctx, revision)
	if exitCode(err) != 1 {
		return sha, err
	}

	remotes, err := l.git.line(ctx, "for-each-ref", "--count=1", "--format=%(refname:short)",
		"refs/remotes/*/"+revision)
	if err != nil {
		return "", err
	}

	return "", &UnknownRevisionError{Revision: revision, Similar: remotes}
}

func (l *Local) commit(ctx context.Context, revision string) (string, error) {
	return l.git.line(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", revision+"^{commit}")
}

// NewerUpstream returns the upstream of a local branch when head has commits from there that the branch does not have, and
// otherwise nothing. The branch can be any revision that Commit accepts. The answer is only for advice, so it is nothing
// too when git cannot tell, for example because the upstream was deleted.
func (l *Local) NewerUpstream(ctx context.Context, branch, head string) string {
	ref, err := l.git.line(ctx, "rev-parse", "--verify", "--symbolic-full-name", "--end-of-options", branch)
	if err != nil || !strings.HasPrefix(ref, "refs/heads/") {
		return ""
	}

	upstream, err := l.git.line(ctx, "for-each-ref", "--format=%(upstream:short)", ref)
	if err != nil || upstream == "" {
		return ""
	}

	shared, err := l.git.line(ctx, "merge-base", upstream, head)
	if err != nil {
		return ""
	}

	if _, err := l.git.line(ctx, "merge-base", "--is-ancestor", shared, ref); exitCode(err) != 1 {
		return ""
	}

	return upstream
}

// Branch returns the current branch as the remote knows it.
func (l *Local) Branch(ctx context.Context) (Branch, error) {
	ref, err := l.git.line(ctx, "symbolic-ref", "--quiet", "HEAD")
	if exitCode(err) == 1 {
		return Branch{}, errors.New("no branch is checked out here; switch to one, or pass the URL of the change")
	}

	if err != nil {
		return Branch{}, err
	}

	name := strings.TrimPrefix(ref, "refs/heads/")

	remote, err := l.remoteOf(ctx, name)
	if err != nil {
		return Branch{}, err
	}

	// The remote can also be an address. This does not contact it.
	address, err := l.git.line(ctx, "ls-remote", "--get-url", "--", remote)
	if err != nil {
		return Branch{}, err
	}

	remoteName, err := l.nameOnRemote(ctx, name, remote)
	if err != nil {
		return Branch{}, err
	}

	return Branch{Name: remoteName, RemoteURL: address}, nil
}

// RemoteURLs returns the addresses of each remote by its name, also those that git only pushes to. They can contain a
// password. Git also lists a remote for which only the user's own configuration has settings, such as remote.origin.prune.
// Without an address there, it is left out. An address that git does not tell is an error.
func (l *Local) RemoteURLs(ctx context.Context) (map[string][]string, error) {
	remotes, err := l.git.line(ctx, "remote")
	if err != nil {
		return nil, err
	}

	addresses := map[string][]string{}

	for _, remote := range splitLines(remotes) {
		found, err := l.remoteURLs(ctx, remote)
		if err != nil {
			return nil, err
		}

		for _, address := range found {
			if !slices.Contains(addresses[remote], address) {
				addresses[remote] = append(addresses[remote], address)
			}
		}
	}

	return addresses, nil
}

// remoteURLs returns the addresses of a remote. The same one can be there more than once.
func (l *Local) remoteURLs(ctx context.Context, remote string) ([]string, error) {
	fetched, err := l.git.line(ctx, "remote", "get-url", "--all", "--", remote)
	if exitCode(err) == 2 { // it is not in the configuration of the repository
		return l.userRemoteURLs(ctx, remote)
	}

	if err != nil {
		return nil, err
	}

	pushed, err := l.git.line(ctx, "remote", "get-url", "--all", "--push", "--", remote)

	return splitLines(fetched + "\n" + pushed), err
}

// userRemoteURLs is remoteURLs for a remote that is only in the user's own configuration. The list of git has only the
// first address to fetch from, and can lack others to push to.
func (l *Local) userRemoteURLs(ctx context.Context, remote string) ([]string, error) {
	configured, err := l.git.line(ctx, "config", "--get-all", "remote."+remote+".url")
	if err != nil && exitCode(err) != 1 { // 1 without any
		return nil, err
	}

	if strings.Contains(configured, "\n") {
		return nil, fmt.Errorf(
			`git does not tell all addresses of the remote %q, because your own git configuration has `+
				`several "url" for it; keep one there, and add each address to push to as "pushurl"`,
			remote,
		)
	}

	list, err := l.git.line(ctx, "remote", "--verbose")
	if err != nil {
		return nil, err
	}

	var addresses []string

	// A line is the name, a tab and "address (fetch)", also with a filter after it, or nothing without an address.
	for _, line := range splitLines(list) {
		address, ok := strings.CutPrefix(line, remote+"\t")
		if end := strings.LastIndex(address, " ("); ok && end > 0 {
			addresses = append(addresses, address[:end])
		}
	}

	return addresses, nil
}

// splitLines returns the lines that are not empty.
func splitLines(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool { return r == '\n' })
}

// HasUncommitted reports whether there are changes that no commit has, new files too. It runs
// the user's filters, because a file that Git LFS manages looks changed without them.
func (l *Local) HasUncommitted(ctx context.Context) (bool, error) {
	// A bare repository has none.
	isInFiles, err := l.git.line(ctx, "rev-parse", "--is-inside-work-tree")
	if err != nil || isInFiles != "true" {
		return false, err
	}

	changed, err := l.git.line(ctx, "status", "--porcelain")

	return changed != "", err
}

// remoteOf returns the remote that a branch is pushed to: the name of one, or an address.
func (l *Local) remoteOf(ctx context.Context, branch string) (string, error) {
	for _, key := range []string{"branch." + branch + ".pushRemote", "remote.pushDefault"} {
		remote, err := l.setting(ctx, key)
		if err != nil {
			return "", err
		}

		if isRemote(remote) {
			return remote, nil
		}
	}

	addresses, err := l.RemoteURLs(ctx)
	if err != nil {
		return "", err
	}

	var pushedTo []string

	remotes := slices.Sorted(maps.Keys(addresses))
	for _, remote := range remotes {
		isThere, err := l.isOnRemote(ctx, branch, remote)
		if err != nil {
			return "", err
		}

		if isThere {
			pushedTo = append(pushedTo, remote)
		}
	}

	upstream, err := l.setting(ctx, "branch."+branch+".remote")
	if err != nil {
		return "", err
	}

	switch {
	// The upstream can be the branch that this one was started from, while it was pushed to a fork.
	case len(pushedTo) == 1:
		return pushedTo[0], nil
	case isRemote(upstream):
		return upstream, nil
	case len(remotes) == 0:
		return "", ErrNoRemote
	case len(remotes) > 1 && !slices.Contains(remotes, "origin"):
		return "", fmt.Errorf("it is not clear which of the remotes %s the branch %s belongs to; "+
			"pass the URL of the change", strings.Join(remotes, ", "), branch)
	case len(remotes) > 1:
		return "origin", nil
	default:
		return remotes[0], nil
	}
}

// isRemote reports whether a setting names a remote. A branch that follows another local branch has the remote ".".
func isRemote(setting string) bool { return setting != "" && setting != "." }

// isOnRemote reports whether a branch of this name was on the remote when git last talked to it.
func (l *Local) isOnRemote(ctx context.Context, branch, remote string) (bool, error) {
	_, err := l.git.line(ctx, "show-ref", "--verify", "--quiet", "refs/remotes/"+remote+"/"+branch)
	if exitCode(err) == 1 {
		return false, nil
	}

	return err == nil, err
}

// nameOnRemote returns the name of a branch on its remote. That is its own name, unless the user has set git up to push
// to the upstream. Otherwise the upstream can be the branch that this one was started from, with somebody else's change.
func (l *Local) nameOnRemote(ctx context.Context, branch, remote string) (string, error) {
	pushTo, err := l.setting(ctx, "push.default")
	if err != nil {
		return "", err
	}

	// The second one is an old name for the first.
	if pushTo != "upstream" && pushTo != "tracking" {
		return branch, nil
	}

	isThere, err := l.isOnRemote(ctx, branch, remote)
	if err != nil {
		return "", err
	}

	if isThere {
		return branch, nil
	}

	upstreamRemote, err := l.setting(ctx, "branch."+branch+".remote")
	if err != nil {
		return "", err
	}

	if upstreamRemote != remote {
		return branch, nil
	}

	upstream, err := l.setting(ctx, "branch."+branch+".merge")
	if err != nil {
		return "", err
	}

	if name, ok := strings.CutPrefix(upstream, "refs/heads/"); ok {
		return name, nil
	}

	return branch, nil
}

// setting returns a value from the user's git configuration, or nothing when it is not set.
func (l *Local) setting(ctx context.Context, key string) (string, error) {
	value, err := l.git.line(ctx, "config", "--get", key)
	if exitCode(err) == 1 {
		return "", nil
	}

	return value, err
}

// Copy creates a repository of lgta's own in dir that has all commits of the user's one. It borrows the objects,
// so it takes no time and hardly any space, and works only as long as the user's repository is there.
func (l *Local) Copy(ctx context.Context, dir string) (*Repo, error) {
	out, err := l.git.line(ctx, "rev-parse", "--path-format=absolute", "--show-object-format",
		"--git-path", "objects", "--git-path", "shallow")
	if err != nil {
		return nil, err
	}

	lines := strings.Split(out, "\n")
	if len(lines) != 3 {
		return nil, fmt.Errorf("cannot use the repository in %s, because its path contains a line end; rename the "+
			"directory", l.dir)
	}

	objectFormat, objects, shallow := lines[0], lines[1], lines[2]

	repo := &Repo{git: isolatedGit(dir,
		`if the repository is a partial clone, run "git fetch --refetch --no-filter" in it first`)}
	if err := initRepo(ctx, repo.git, objectFormat); err != nil {
		return nil, err
	}

	alternates := filepath.Join(dir, "objects", "info", "alternates")
	if err := os.WriteFile(alternates, []byte(objects+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("copying the repository: %w", err)
	}

	// The commits where the history of a shallow clone ends.
	boundary, err := os.ReadFile(shallow) //nolint:gosec // git says where the file is
	if errors.Is(err, fs.ErrNotExist) {
		return repo, nil
	}

	if err != nil {
		return nil, fmt.Errorf("copying the repository: %w", err)
	}

	shallowCopy := filepath.Join(dir, "shallow")
	if err := os.WriteFile(shallowCopy, boundary, 0o600); err != nil { //nolint:gosec // dir is lgta's own
		return nil, fmt.Errorf("copying the repository: %w", err)
	}

	return repo, nil
}
