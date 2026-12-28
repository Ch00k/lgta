package gitrepo

import (
	"crypto/rand"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/filelock"
	"github.com/Ch00k/lgta/internal/gittest"
)

// testToken is the only token that the test servers accept. Nothing else on the machine contains it.
var testToken = "secret-" + rand.Text()

// gitServer serves the test repository over HTTP with git's own server program.
type gitServer struct {
	*httptest.Server
	repo     testRepo
	requests atomic.Int64
	failing  atomic.Bool // to send code
}

func newGitServer(t *testing.T, repo testRepo) *gitServer {
	t.Helper()

	backend := gittest.Handler(t, repo.dir)
	s := &gitServer{repo: repo}

	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)

		if s.failing.Load() && r.Method == http.MethodPost {
			w.WriteHeader(http.StatusBadGateway)
			return
		}

		if strings.HasPrefix(r.URL.Path, "/sso/") {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "The organization has enabled SAML SSO.\n\nAuthorize the token.\n")

			return
		}

		if strings.HasPrefix(r.URL.Path, "/forbidden/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		user, password, given := r.BasicAuth()
		if given && user == "wrong" {
			t.Error("git used the password from .netrc")
		}

		// GitLab accepts a token from an OAuth login only with this name.
		if user != "oauth2" || password != testToken {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)

	return s
}

func (s *gitServer) remote() Remote {
	return Remote{URL: s.URL + "/repo/.git", Token: testToken}
}

// onlyClone returns the directory of the only clone in the cache.
func onlyClone(t *testing.T, cache Cache) string {
	t.Helper()

	clones, err := filepath.Glob(filepath.Join(cache.Dir, "*.git"))
	if err != nil || len(clones) != 1 {
		t.Fatalf("the cache has the clones %q, %v; want one", clones, err)
	}

	return clones[0]
}

func newCache(t *testing.T) Cache {
	t.Helper()
	return Cache{Dir: filepath.Join(t.TempDir(), "cache", "clones")}
}

// TestFetch checks a first fetch, a fetch of what is there already, which asks nobody, and one of something newer.
func TestFetch(t *testing.T) {
	r := newTestRepo(t)
	base := r.commit("one", files{"a": "1\n"})
	head := r.commit("two", files{"a": "2\n"})
	server := newGitServer(t, r)
	cache := newCache(t)

	repo, err := cache.Fetch(t.Context(), server.remote(), head, base)
	if err != nil {
		t.Fatal(err)
	}

	d, err := repo.Diff(t.Context(), base, head, base)
	if err != nil || len(d.Files) != 1 {
		t.Errorf("got %+v, %v", d, err)
	}

	before := server.requests.Load()

	if _, err := cache.Fetch(t.Context(), server.remote(), base, head, head); err != nil {
		t.Error(err)
	}

	if after := server.requests.Load(); after != before {
		t.Errorf("the second fetch made %d requests", after-before)
	}

	// A force push: the branch goes on from the first commit, and the old head is on no branch.
	r.git("reset", "--quiet", "--soft", base)
	newer := r.commit("three", files{"a": "3\n"})

	repo, err = cache.Fetch(t.Context(), server.remote(), newer, base)
	if err != nil {
		t.Fatal(err)
	}

	for _, commit := range []string{head, newer} {
		if _, err := repo.ReadFile(t.Context(), commit, "a"); err != nil {
			t.Errorf("commit %s: %v", commit, err)
		}
	}

	onlyClone(t, cache)
}

// TestFetchObjectFormat fetches from a repository with SHA-256 IDs, twice because the clone exists the second time.
func TestFetchObjectFormat(t *testing.T) {
	r := testRepo{t: t, dir: filepath.Join(t.TempDir(), "repo")}
	if err := os.Mkdir(r.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	r.git("init", "--quiet", "--object-format=sha256", "--initial-branch=main")
	server := newGitServer(t, r)
	cache := newCache(t)

	for _, content := range []string{"1", "2"} {
		sha := r.commit(content, files{"a": content})

		repo, err := cache.Fetch(t.Context(), server.remote(), sha)
		if err != nil {
			t.Fatal(err)
		}

		if got, err := repo.ReadFile(t.Context(), sha, "a"); err != nil || string(got) != content {
			t.Errorf("got %q, %v; want %q", got, err, content)
		}
	}
}

// TestFetchKeepsTokenOffDisk looks for the token in all files of the cache, and in the arguments of every process that
// a fetch starts.
func TestFetchKeepsTokenOffDisk(t *testing.T) {
	r := newTestRepo(t)
	sha := r.commit("one", files{"a": "1\n"})
	server := newGitServer(t, r)
	cache := newCache(t)

	done := make(chan struct{})

	var watching sync.WaitGroup

	watching.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				checkArguments(t)
			}
		}
	})

	_, err := cache.Fetch(t.Context(), server.remote(), sha)

	close(done)
	watching.Wait()

	if err != nil {
		t.Fatal(err)
	}

	for path, content := range onDisk(t, cache.Dir) {
		if strings.Contains(content, testToken) {
			t.Errorf("%s has the token", path)
		}
	}
}

// checkArguments looks for the token in the arguments of all processes. It finds none on systems without /proc.
func checkArguments(t *testing.T) {
	t.Helper()

	paths, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		t.Error(err)
	}

	for _, path := range paths {
		arguments, err := os.ReadFile(path) //nolint:gosec // the files of the system
		if err == nil && strings.Contains(string(arguments), testToken) {
			t.Errorf("%s has the token", path)
		}
	}
}

// TestFetchErrors checks the advice for each way in which a server can refuse, and that the clone survives it.
func TestFetchErrors(t *testing.T) {
	r := newTestRepo(t)
	sha := r.commit("one", files{"a": "1\n"})
	server := newGitServer(t, r)
	missing := strings.Repeat("1", 40)

	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", server.URL+r.URL.String())
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(redirecting.Close)

	const refused = "the server refused the token; give it read access"

	tests := map[string]struct {
		remote Remote
		commit string
		want   string
	}{
		"wrong token": {Remote{URL: server.URL + "/repo/.git", Token: "wrong"}, sha, refused},
		"no token":    {Remote{URL: server.URL + "/repo/.git"}, sha, refused},
		"forbidden with a reason": {
			Remote{URL: server.URL + "/sso/x.git", Token: testToken},
			sha,
			`"read_repository" on GitLab); the server says: The organization has enabled SAML SSO. Authorize the token.`,
		},
		"forbidden":     {Remote{URL: server.URL + "/forbidden/x.git", Token: testToken}, sha, refused},
		"no repository": {Remote{URL: server.URL + "/missing.git", Token: testToken}, sha, refused},
		"redirect": {
			Remote{URL: redirecting.URL + "/repo/.git", Token: testToken},
			sha,
			"redirects to another address",
		},
		"no such commit": {
			server.remote(), missing, "the server does not have the commit any more; the change was probably updated",
		},
		"no server": {
			Remote{URL: "http://127.0.0.1:1/x.git", Token: testToken},
			sha,
			"fetching 127.0.0.1:1/x.git: ",
		},
		"SSH":          {Remote{URL: "ssh://git@github.com/x/y"}, sha, "is fetched from an HTTPS address"},
		"local path":   {Remote{URL: r.dir}, sha, "is fetched from an HTTPS address"},
		"password":     {Remote{URL: "https://ada:" + testToken + "@example.com/x"}, sha, "without a login in it"},
		"short ID":     {server.remote(), sha[:10], "is not a full commit ID"},
		"not an ID":    {server.remote(), "--upload-pack=x", "is not a full commit ID"},
		"branch as ID": {server.remote(), "main", "is not a full commit ID"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := newCache(t).Fetch(t.Context(), test.remote, test.commit)
			checkError(t, err, test.want)

			if err != nil && strings.Contains(err.Error(), testToken) {
				t.Errorf("the error has the token: %v", err)
			}

			if errors.Is(err, ErrCommitGone) != (test.commit == missing) {
				t.Errorf("the error %v is of the wrong kind", err)
			}
		})
	}
}

// TestFetchRepairsClone damages a clone in several ways and checks that the next fetch makes it whole again.
func TestFetchRepairsClone(t *testing.T) {
	remove := func(pattern string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			t.Helper()

			paths, err := filepath.Glob(filepath.Join(dir, pattern))
			if err != nil || len(paths) == 0 {
				t.Fatalf("nothing matches %s: %v", pattern, err)
			}

			for _, path := range paths {
				if err := os.RemoveAll(path); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	overwrite := func(pattern, content string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			t.Helper()

			paths, err := filepath.Glob(filepath.Join(dir, pattern))
			if err != nil || len(paths) == 0 {
				t.Fatalf("nothing matches %s: %v", pattern, err)
			}

			for _, path := range paths {
				if err := os.Chmod(path, 0o600); err != nil {
					t.Fatal(err)
				}

				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	tests := map[string]func(*testing.T, string){
		"no HEAD":              remove("HEAD"),
		"no objects":           remove("objects"),
		"no packs":             remove("objects/pack/*"),
		"no refs":              remove("refs"),
		"empty":                remove("*"),
		"truncated pack":       overwrite("objects/pack/*.pack", "PACK"),
		"empty pack index":     overwrite("objects/pack/*.idx", ""),
		"empty refs":           overwrite("refs/lgta/*", ""),
		"broken configuration": overwrite("config", "[core"),
		"wrong HEAD":           overwrite("HEAD", "x"),
		"lock of a killed git": func(t *testing.T, dir string) {
			t.Helper()

			refs, err := filepath.Glob(filepath.Join(dir, "refs", "lgta", "*"))
			if err != nil || len(refs) != 2 {
				t.Fatalf("got the refs %q, %v", refs, err)
			}

			if err := os.Rename(refs[0], refs[0]+".lock"); err != nil {
				t.Fatal(err)
			}
		},
	}

	r := newTestRepo(t)
	base := r.commit("one", files{"a": "1\n"})
	head := r.commit("two", files{"a": "2\n"})
	server := newGitServer(t, r)

	for name, damage := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cache := newCache(t)
			if _, err := cache.Fetch(t.Context(), server.remote(), base, head); err != nil {
				t.Fatal(err)
			}

			damage(t, onlyClone(t, cache))

			repo, err := cache.Fetch(t.Context(), server.remote(), base, head)
			if err != nil {
				t.Fatal(err)
			}

			if d, err := repo.Diff(t.Context(), base, head, base); err != nil || len(d.Files) != 1 {
				t.Errorf("got %+v, %v", d, err)
			}
		})
	}
}

// TestFetchRemovesLeftovers puts the files into a clone that git leaves there when a fetch is interrupted, during the
// transfer or after it. The next fetch removes them, also when it has nothing to ask the server for.
func TestFetchRemovesLeftovers(t *testing.T) {
	r := newTestRepo(t)
	sha := r.commit("one", files{"a": "1\n"})
	server := newGitServer(t, r)
	cache := newCache(t)

	if _, err := cache.Fetch(t.Context(), server.remote(), sha); err != nil {
		t.Fatal(err)
	}

	packs := filepath.Join(onlyClone(t, cache), "objects", "pack")
	want := onDisk(t, packs)

	for _, name := range []string{"tmp_pack_x1Y2z3", "tmp_idx_x1Y2z3", "pack-" + sha + ".keep"} {
		if err := os.WriteFile(filepath.Join(packs, name), nil, 0o400); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := cache.Fetch(t.Context(), server.remote(), sha); err != nil {
		t.Fatal(err)
	}

	if got := onDisk(t, packs); !maps.Equal(got, want) {
		t.Errorf("the packs are %q, want %q", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
}

// TestFetchKeepsCloneWithoutServer checks that a clone is not thrown away because the server fails to send the code.
func TestFetchKeepsCloneWithoutServer(t *testing.T) {
	r := newTestRepo(t)
	sha := r.commit("one", files{"a": "1\n"})
	server := newGitServer(t, r)
	cache := newCache(t)

	if _, err := cache.Fetch(t.Context(), server.remote(), sha); err != nil {
		t.Fatal(err)
	}

	mark := filepath.Join(onlyClone(t, cache), "mark")
	if err := os.WriteFile(mark, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	newer := r.commit("two", files{"a": "2\n"})

	// Git leaves this one alone and works without it.
	lock := filepath.Join(onlyClone(t, cache), "objects", "maintenance.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if isDamaged(t.Context(), onlyClone(t, cache)) {
		t.Error("the clone counts as damaged")
	}

	server.failing.Store(true)

	_, err := cache.Fetch(t.Context(), server.remote(), sha, newer)
	checkError(t, err, "returned error: 502")

	// A damaged clone stays too, until there is a new one.
	ref := filepath.Join(onlyClone(t, cache), keptRefs+sha)
	if err := os.WriteFile(ref, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = cache.Fetch(t.Context(), server.remote(), sha)
	checkError(t, err, "returned error: 502")

	if _, err := os.Stat(mark); err != nil {
		t.Errorf("the clone is gone: %v", err)
	}
}

// TestFetchTogether fetches with several goroutines at once, which take turns through the lock like processes do.
func TestFetchTogether(t *testing.T) {
	r := newTestRepo(t)

	var commits []string
	for _, content := range []string{"1", "2", "3", "4", "5"} {
		commits = append(commits, r.commit(content, files{"a": content}))
	}

	server := newGitServer(t, r)
	cache := newCache(t)

	var fetching sync.WaitGroup

	for _, commit := range commits {
		fetching.Go(func() {
			repo, err := cache.Fetch(t.Context(), server.remote(), commit)
			if err != nil {
				t.Error(err)
				return
			}

			if _, err := repo.ReadFile(t.Context(), commit, "a"); err != nil {
				t.Error(err)
			}
		})
	}

	fetching.Wait()
}

// TestRemoveUnused checks that only a clone goes away that nobody has used for 30 days, and that Fetch makes it again. A
// fetch that needs nothing from the server is use too. What lgta did not put there stays, however old it is.
func TestRemoveUnused(t *testing.T) {
	r := newTestRepo(t)
	sha := r.commit("one", files{"a": "1\n"})
	server := newGitServer(t, r)
	cache := newCache(t)

	if _, err := cache.Fetch(t.Context(), server.remote(), sha); err != nil {
		t.Fatal(err)
	}

	clone := onlyClone(t, cache)
	foreign := filepath.Join(cache.Dir, "mine.git")

	for _, dir := range []string{foreign, clone + ".new"} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(foreign+".lock", nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// check makes the lock files as old as given, calls use, removes what is unused and looks for the clone.
	check := func(age time.Duration, use func(), want bool) {
		t.Helper()

		for _, lock := range []string{clone + ".lock", foreign + ".lock"} {
			if err := os.Chtimes(lock, time.Now().Add(-age), time.Now().Add(-age)); err != nil {
				t.Fatal(err)
			}
		}

		use()

		if err := cache.RemoveUnused(t.Context()); err != nil {
			t.Fatal(err)
		}

		if _, err := os.Stat(clone); (err == nil) != want {
			t.Errorf("after %s: got %v for the clone", age, err)
		}

		if _, err := os.Stat(foreign); err != nil {
			t.Error(err)
		}
	}

	fetch := func() {
		if _, err := cache.Fetch(t.Context(), server.remote(), sha); err != nil {
			t.Error(err)
		}
	}

	check(unusedAfter-time.Hour, func() {}, true)
	check(unusedAfter+time.Hour, fetch, true)
	check(unusedAfter+time.Hour, func() {}, false)

	if _, err := os.Stat(clone + ".new"); !isNotExist(err) {
		t.Errorf("got %v for what was to replace the clone", err)
	}

	check(unusedAfter+time.Hour, fetch, true)
}

// TestRemoveUnusedWaits checks that a clone stays when somebody has its lock and fetches into it.
func TestRemoveUnusedWaits(t *testing.T) {
	cache := newCache(t)
	clone := filepath.Join(cache.Dir, "example.com-0123456789ab.git")

	if err := os.MkdirAll(clone, 0o700); err != nil {
		t.Fatal(err)
	}

	unlock, err := filelock.Lock(t.Context(), clone+".lock", nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Chtimes(clone+".lock", time.Time{}, time.Now().Add(-2*unusedAfter)); err != nil {
		t.Fatal(err)
	}

	time.AfterFunc(300*time.Millisecond, func() {
		if _, err := os.Stat(clone); err != nil {
			t.Error(err)
		}

		if err := os.Chtimes(clone+".lock", time.Time{}, time.Now()); err != nil {
			t.Error(err)
		}

		unlock()
	})

	if err := cache.RemoveUnused(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(clone); err != nil {
		t.Error(err)
	}
}

// TestCloneName checks that names are safe on disk and that no two repositories share one.
func TestCloneName(t *testing.T) {
	seen := map[string]string{}

	for _, raw := range []string{
		"https://github.com/octo/app.git", "https://github.com/octo-app.git", "https://github.com/octo/App.git",
		"https://github.com:444/octo/app.git", "https://github.com/../../x", "https://example.com/" + strings.Repeat("x/", 200),
	} {
		address, err := parseRemote(raw)
		if err != nil {
			t.Fatal(err)
		}

		name := cloneName(address)
		if other, ok := seen[name]; ok {
			t.Errorf("%s and %s share the name %s", raw, other, name)
		}

		if strings.ContainsAny(name, "/:") || len(name) > 150 || !cloneLock.MatchString(name+".lock") {
			t.Errorf("%s has the name %q", raw, name)
		}

		seen[name] = raw
	}
}
