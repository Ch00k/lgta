package gitrepo

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func isNotExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }

func openLocal(t *testing.T, dir string) *Local {
	t.Helper()

	local, err := OpenLocal(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}

	return local
}

// TestLocalReview goes through a review of the current branch: from a directory within a worktree, with a target branch
// that has moved on and with uncommitted changes. It checks that the user's repository stays as it is.
func TestLocalReview(t *testing.T) {
	r := newTestRepo(t)
	start := r.commit("start", files{"a": "1\n", "sub/b": "1\n"})
	r.git("branch", "feature")
	r.commit("elsewhere", files{"a": "main\n", "sub/b": "1\n"})
	r.git("worktree", "add", "--quiet", "../worktree", "feature")

	worktree := testRepo{t: t, dir: filepath.Join(filepath.Dir(r.dir), "worktree")}
	first := worktree.commit("Change b\n\nBecause of ż.", files{"a": "1\n", "sub/b": "2\n"})
	second := worktree.commit("Add c", files{"a": "1\n", "sub/b": "2\n", "c": "1\n"})
	worktree.git("reset", "--quiet", "--hard")

	if err := os.WriteFile(filepath.Join(worktree.dir, "sub", "b"), []byte("uncommitted\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	before := onDisk(t, filepath.Join(r.dir, ".git", "objects"))
	status := worktree.git("status", "--porcelain")

	local := openLocal(t, filepath.Join(worktree.dir, "sub"))

	head, err := local.Head(t.Context())
	if err != nil || head != second {
		t.Fatalf("the head is %s, %v; want %s", head, err, second)
	}

	target, err := local.Commit(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}

	repo, err := local.Copy(t.Context(), filepath.Join(t.TempDir(), "copy.git"))
	if err != nil {
		t.Fatal(err)
	}

	base, err := repo.MergeBase(t.Context(), target, head)
	if err != nil || base != start {
		t.Errorf("the merge base is %s, %v; want %s", base, err, start)
	}

	commits, err := repo.Commits(t.Context(), target, head)
	if want := []Commit{{first, "Change b\n\nBecause of ż."}, {second, "Add c"}}; err != nil ||
		!reflect.DeepEqual(commits, want) {
		t.Errorf("got the commits %q, %v; want %q", commits, err, want)
	}

	d, err := repo.Diff(t.Context(), base, head, target)
	if err != nil || len(d.Files) != 2 || d.Files[0].Path != "c" || d.Files[1].Path != "sub/b" {
		t.Errorf("got %+v, %v", d, err)
	}

	dir := filepath.Join(t.TempDir(), "checkout")
	if _, err := repo.Checkout(t.Context(), dir, head, target); err != nil {
		t.Fatal(err)
	}

	checkFiles(t, onDisk(t, dir), files{"a": "1\n", "sub/b": "2\n", "c": "1\n"})

	if after := onDisk(t, filepath.Join(r.dir, ".git", "objects")); !reflect.DeepEqual(after, before) {
		t.Error("the objects of the user's repository changed")
	}

	if after := worktree.git("status", "--porcelain"); after != status {
		t.Errorf("the status of the worktree went from %q to %q", status, after)
	}
}

// TestHasUncommitted looks at a repository with a changed file, with a new one and with neither, and looks from where
// there are no files, as in a bare one.
func TestHasUncommitted(t *testing.T) {
	// The programs in the user's configuration are allowed to run here.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_COUNT", "0")

	r := newTestRepo(t)
	r.commit("start", files{"a": "1\n", "sub/b": "1\n"})
	r.git("reset", "--quiet", "--hard")

	check := func(situation, dir string, want bool) {
		t.Helper()

		if got, err := openLocal(t, dir).HasUncommitted(t.Context()); err != nil || got != want {
			t.Errorf("%s: got %v, %v", situation, got, err)
		}
	}

	check("clean", r.dir, false)

	for _, name := range []string{"a", "new"} {
		path := filepath.Join(r.dir, name)
		if err := os.WriteFile(path, []byte("2\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		check(name, filepath.Join(r.dir, "sub"), true)
		check("without files", filepath.Join(r.dir, ".git"), false)
		r.git("stash", "--quiet", "--include-untracked")
	}
}

// TestLocalShallow checks a shallow clone: a review within the history that is there works, one beyond it explains what
// to do.
func TestLocalShallow(t *testing.T) {
	r := newTestRepo(t)
	r.commit("one", files{"a": "1\n"})
	r.git("branch", "old")
	base := r.commit("two", files{"a": "2\n"})
	r.git("branch", "base")
	r.commit("three", files{"a": "3\n"})

	clone := testRepo{t: t, dir: filepath.Join(filepath.Dir(r.dir), "clone")}
	r.git("clone", "--quiet", "--depth=2", "--no-single-branch", "file://"+r.dir, clone.dir)

	local := openLocal(t, clone.dir)
	repo := clone.copy()

	head, err := local.Head(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	got, err := repo.MergeBase(t.Context(), base, head)
	if err != nil || got != base {
		t.Errorf("the merge base is %s, %v; want %s", got, err, base)
	}

	if _, err := repo.Commits(t.Context(), base, head); err != nil {
		t.Error(err)
	}

	r.git("checkout", "--quiet", "--orphan", "other")
	r.git("commit", "--quiet", "--allow-empty", "-m", "unrelated")
	clone.git("fetch", "--quiet", "--depth=1", "origin", "other")

	_, err = clone.copy().MergeBase(t.Context(), clone.git("rev-parse", "FETCH_HEAD"), head)
	checkError(t, err, "git fetch --unshallow")
}

// TestLocalPartialClone checks that missing content of a partial clone gives advice, and is not fetched.
func TestLocalPartialClone(t *testing.T) {
	r := newTestRepo(t)
	base := r.commit("one", files{"a": "1\n"})
	head := r.commit("two", files{"a": "2\n"})
	r.git("config", "uploadpack.allowFilter", "true")

	clone := testRepo{t: t, dir: filepath.Join(filepath.Dir(r.dir), "clone")}
	r.git("clone", "--quiet", "--no-checkout", "--filter=blob:none", "file://"+r.dir, clone.dir)

	const advice = `if the repository is a partial clone, run "git fetch --refetch --no-filter" in it first`

	_, err := clone.copy().Diff(t.Context(), base, head, base)
	checkError(t, err, advice)

	_, err = clone.copy().ReadFile(t.Context(), head, "a")
	checkError(t, err, advice)

	_, err = clone.copy().Checkout(t.Context(), filepath.Join(t.TempDir(), "checkout"), head, base)
	checkError(t, err, advice)
}

// TestLocalObjectFormat checks a repository with SHA-256 IDs.
func TestLocalObjectFormat(t *testing.T) {
	r := testRepo{t: t, dir: t.TempDir()}
	r.git("init", "--quiet", "--object-format=sha256", "--initial-branch=main")
	base := r.commit("one", files{"a": "1\n"})
	head := r.commit("two", files{"a": "2\n"})

	d, err := r.copy().Diff(t.Context(), base, head, base)
	if err != nil || len(d.Files) != 1 || len(head) != 64 {
		t.Errorf("got %+v, %v", d, err)
	}
}

// TestLocalHead checks what needs a commit or a branch: a detached head can be reviewed, but belongs to no pull request.
func TestLocalHead(t *testing.T) {
	r := newTestRepo(t)
	local := openLocal(t, r.dir)

	_, err := local.Head(t.Context())
	checkError(t, err, "the current branch has no commits yet")

	sha := r.commit("one", files{"a": "1\n"})
	r.git("checkout", "--quiet", "--detach")

	if head, err := local.Head(t.Context()); err != nil || head != sha {
		t.Errorf("the detached head is %s, %v; want %s", head, err, sha)
	}

	_, err = local.Branch(t.Context())
	checkError(t, err, "no branch is checked out here")

	_, err = OpenLocal(t.Context(), t.TempDir())
	checkError(t, err, "is not in a git repository")
}

// TestLocalCommit checks how a revision is found and what is suggested when it is not.
func TestLocalCommit(t *testing.T) {
	r := newTestRepo(t)
	sha := r.commit("one", files{"a": "1\n"})
	r.git("tag", "-a", "-m", "x", "v1")
	r.git("update-ref", "refs/remotes/origin/develop", sha)

	local := openLocal(t, r.dir)

	for _, revision := range []string{"main", "v1", "origin/develop", sha[:8]} {
		if got, err := local.Commit(t.Context(), revision); err != nil || got != sha {
			t.Errorf("%s is %s, %v; want %s", revision, got, err, sha)
		}
	}

	_, err := local.Commit(t.Context(), "develop")
	checkError(t, err, `there is no branch "develop" here; did you mean origin/develop?`)

	for _, revision := range []string{"missing", "--all", ""} {
		_, err := local.Commit(t.Context(), revision)
		checkError(t, err, "there is no branch or commit")
	}
}

// TestNewerUpstream starts a branch from origin/main while the local main is a commit behind, and compares with each kind
// of revision. Only the local branch leaves out a commit that its upstream has.
func TestNewerUpstream(t *testing.T) {
	origin := newTestRepo(t)
	start := origin.commit("start", files{"a": "1\n"})

	clone := testRepo{t: t, dir: filepath.Join(filepath.Dir(origin.dir), "clone")}
	origin.git("clone", "--quiet", "file://"+origin.dir, clone.dir)
	clone.git("branch", "--no-track", "alone")

	origin.commit("elsewhere", files{"a": "2\n"})
	clone.git("fetch", "--quiet")
	clone.git("tag", "old", start)

	local := openLocal(t, clone.dir)
	check := func(situation string, want map[string]string) {
		t.Helper()

		for revision, upstream := range want {
			if got := local.NewerUpstream(t.Context(), revision, clone.git("rev-parse", "HEAD")); got != upstream {
				t.Errorf("%s: got %q for %s, want %q", situation, got, revision, upstream)
			}
		}
	}

	clone.git("switch", "--quiet", "--create", "own", "main")
	clone.git("commit", "--quiet", "--allow-empty", "-m", "own")
	check("started from the local main", map[string]string{"main": ""})

	clone.git("switch", "--quiet", "--create", "feature", "origin/main")
	clone.git("commit", "--quiet", "--allow-empty", "-m", "feature")
	check("started from origin/main", map[string]string{
		"main": "origin/main", "refs/heads/main": "origin/main",
		"origin/main": "", "alone": "", "old": "", "main~0": "", start: "", "feature": "", "missing": "",
	})

	clone.git("update-ref", "-d", "refs/remotes/origin/main")
	check("without origin/main", map[string]string{"main": ""})

	clone.git("fetch", "--quiet", "origin", "main:main")
	check("with a current main", map[string]string{"main": ""})
}

// TestLocalRemoteURLs checks that all remotes are there, with the addresses that git uses for them, and also when no branch
// is checked out.
func TestLocalRemoteURLs(t *testing.T) {
	r := newTestRepo(t)
	r.commit("one", files{"a": "1\n"})
	r.git("checkout", "--quiet", "--detach")

	local := openLocal(t, r.dir)

	check := func(want map[string][]string) {
		t.Helper()

		if got, err := local.RemoteURLs(t.Context()); err != nil || !maps.EqualFunc(got, want, slices.Equal) {
			t.Errorf("got %q, %v; want %q", got, err, want)
		}
	}

	check(nil)

	r.git("remote", "add", "fork", "git@github.com:ada/app.git")
	r.git("remote", "add", "origin", "short:octo/app")
	r.git("config", "url.https://github.com/.insteadOf", "short:")
	check(map[string][]string{"fork": {"git@github.com:ada/app.git"}, "origin": {"https://github.com/octo/app"}})

	r.git("remote", "set-url", "--add", "fork", "git@github.com:ada/more.git")
	r.git("remote", "set-url", "--push", "origin", "https://gitlab.com/work/app")
	check(map[string][]string{
		"fork":   {"git@github.com:ada/app.git", "git@github.com:ada/more.git"},
		"origin": {"https://github.com/octo/app", "https://gitlab.com/work/app"},
	})
}

// TestLocalRemotesOfUser checks the remotes that only the user's own configuration mentions: without an address there is no
// such remote, but one with an address works in every clone.
func TestLocalRemotesOfUser(t *testing.T) {
	r := newTestRepo(t)
	r.commit("one", files{"a": "1\n"})

	global := filepath.Join(t.TempDir(), "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", global)

	configure := func(content string) {
		t.Helper()

		if err := os.WriteFile(global, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	local := openLocal(t, r.dir)

	configure("[remote \"origin\"]\nprune = true\n")

	if got, err := local.RemoteURLs(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("no remote: got %q, %v", got, err)
	}

	_, err := local.Branch(t.Context())
	checkError(t, err, "the repository has no remote")

	r.git("remote", "add", "fork", "git@github.com:ada/app.git")

	if got, err := local.Branch(t.Context()); err != nil || got.RemoteURL != "git@github.com:ada/app.git" {
		t.Errorf("one remote: got %+v, %v", got, err)
	}

	for _, test := range []struct {
		name, settings string // of the remote
		want           []string
	}{
		{"an address", "url = https://github.com/work/app", []string{"https://github.com/work/app"}},
		{
			"others to push to",
			"url = https://github.com/work/app\npushurl = https://a.example/x\npushurl = https://b.example/x",
			[]string{"https://github.com/work/app", "https://a.example/x", "https://b.example/x"},
		},
		{"only one to push to", "pushurl = https://a.example/x", []string{"https://a.example/x"}},
		{
			"one that is replaced for a push",
			"url = https://b.example/x\n[url \"https://c.example/\"]\npushInsteadOf = https://b.example/",
			[]string{"https://b.example/x", "https://c.example/x"},
		},
		{
			"a partial clone", "url = https://a.example/x\npromisor = true\npartialclonefilter = blob:none",
			[]string{"https://a.example/x"},
		},
	} {
		configure("[remote \"for all\"]\n" + test.settings + "\n")

		want := map[string][]string{"for all": test.want, "fork": {"git@github.com:ada/app.git"}}
		if got, err := local.RemoteURLs(t.Context()); err != nil || !maps.EqualFunc(got, want, slices.Equal) {
			t.Errorf("%s: got %q, %v", test.name, got, err)
		}
	}

	configure("[remote \"all\"]\nurl = https://a.example/x\nurl = https://b.example/x\npushurl = https://c.example/x\n")

	_, err = local.RemoteURLs(t.Context())
	checkError(t, err, `git does not tell all addresses of the remote "all"`)
}

// TestLocalBranch checks which remote and which name a branch has, for the ways in which people set them up.
func TestLocalBranch(t *testing.T) {
	r := newTestRepo(t)
	sha := r.commit("one", files{"a": "1\n"})
	r.git("checkout", "--quiet", "-b", "fix/it")

	local := openLocal(t, r.dir)

	_, err := local.Branch(t.Context())
	checkError(t, err, "the repository has no remote")

	r.git("remote", "add", "fork", "git@github.com:ada/app.git")

	check := func(situation, name, address string) {
		t.Helper()

		got, err := local.Branch(t.Context())
		if err != nil || got.Name != name || got.RemoteURL != address {
			t.Errorf("%s: got %+v, %v; want %s at %s", situation, got, err, name, address)
		}
	}

	check("one remote", "fix/it", "git@github.com:ada/app.git")

	r.git("remote", "add", "upstream", "https://github.com/octo/app")

	_, err = local.Branch(t.Context())
	checkError(t, err, "which of the remotes fork, upstream")

	r.git("remote", "rename", "upstream", "origin")
	check("origin", "fix/it", "https://github.com/octo/app")

	r.git("config", "branch.fix/it.remote", "origin")
	r.git("config", "branch.fix/it.merge", "refs/heads/other")
	check("started from another branch and not pushed", "fix/it", "https://github.com/octo/app")

	r.git("update-ref", "refs/remotes/fork/fix/it", sha)
	check("started from another remote and pushed to a fork", "fix/it", "git@github.com:ada/app.git")
	r.git("update-ref", "-d", "refs/remotes/fork/fix/it")

	r.git("config", "push.default", "upstream")
	r.git("tag", "fix/it")
	r.git("update-ref", "refs/remotes/origin/fix/it/below", sha)
	check("another name on the remote", "other", "https://github.com/octo/app")

	r.git("update-ref", "-d", "refs/remotes/origin/fix/it/below")
	r.git("update-ref", "refs/remotes/origin/fix/it", sha)
	check("started from another branch and pushed", "fix/it", "https://github.com/octo/app")

	r.git("config", "remote.pushDefault", "fork")
	check("pushed to a fork", "fix/it", "git@github.com:ada/app.git")

	r.git("config", "branch.fix/it.pushRemote", "https://github.com/bob/app.git")
	check("pushed to an address", "fix/it", "https://github.com/bob/app.git")
}

// TestCommitsWithoutAny checks a branch that has nothing of its own.
func TestCommitsWithoutAny(t *testing.T) {
	r := newTestRepo(t)
	sha := r.commit(strings.Repeat("x", 100), files{"a": "1\n"})

	commits, err := r.copy().Commits(t.Context(), sha, sha)
	if err != nil || len(commits) != 0 {
		t.Errorf("got %v, %v", commits, err)
	}
}
