package gitrepo

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/gittest"
)

// trap is a program that no test may ever start. It leaves a file behind when it runs.
var trap, trapMark string

// TestMain gives the tests a user whose git is set up in every way that could change the results: programs that run in
// place of git's own work, other formats, a password for the server, attributes for all files.
func TestMain(m *testing.M) {
	os.Exit(func() int {
		home, err := os.MkdirTemp("", "lgta-test-home-")
		if err != nil {
			panic(err)
		}

		defer func() { _ = os.RemoveAll(home) }()

		trap = filepath.Join(home, "trap")
		trapMark = filepath.Join(home, "trap-ran")

		files := map[string]string{
			"trap":                  "#!/bin/sh\ntouch " + trapMark + "\ncat\n",
			"hooks/post-checkout":   "#!/bin/sh\ntouch " + trapMark + "\n",
			"template/hooks/update": "#!/bin/sh\ntouch " + trapMark + "\n",
			".netrc":                "machine 127.0.0.1 login wrong password wrong\n",
			".config/git/attributes": "* -diff filter=trap diff=trap linguist-generated\n" +
				"*.md export-ignore\n",
			".gitconfig": `[core]
	hooksPath = ` + home + `/hooks
	quotePath = true
	fsmonitor = ` + trap + `
	autocrlf = true
[init]
	templateDir = ` + home + `/template
	defaultObjectFormat = sha256
[filter "trap"]
	smudge = ` + trap + `
	clean = ` + trap + `
	required = true
[diff]
	external = ` + trap + `
	noprefix = true
	mnemonicPrefix = true
	context = 0
	renames = false
	algorithm = patience
	submodule = log
	ignoreSubmodules = all
	wordRegex = .
[diff "trap"]
	textconv = ` + trap + `
	command = ` + trap + `
[color]
	ui = always
[log]
	showSignature = true
	date = relative
[credential]
	helper = "!` + trap + `"
[url "https://example.invalid/"]
	insteadOf = http://127.0.0.1
[safe]
	bareRepository = explicit
`,
		}

		for name, content := range files {
			path := filepath.Join(home, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				panic(err)
			}

			if err := os.WriteFile(path, []byte(content), 0o700); err != nil { //nolint:gosec // some are programs
				panic(err)
			}
		}

		for name, value := range map[string]string{
			"HOME":              home,
			"XDG_CONFIG_HOME":   filepath.Join(home, ".config"),
			"GIT_EXTERNAL_DIFF": trap,
			"GIT_DIFF_OPTS":     "--unified=1",
			"GIT_ASKPASS":       trap,
			"SSH_ASKPASS":       trap,
			"GIT_DIR":           filepath.Join(home, "elsewhere"),
			"GIT_CONFIG_COUNT":  "1",
			"GIT_CONFIG_KEY_0":  "diff.orderFile", "GIT_CONFIG_VALUE_0": filepath.Join(home, "missing"),
		} {
			if err := os.Setenv(name, value); err != nil {
				panic(err)
			}
		}

		return m.Run()
	}())
}

// checkTrap fails the test when something from the user's configuration or the reviewed repository ran.
func checkTrap(t *testing.T) {
	t.Helper()

	if _, err := os.Stat(trapMark); err == nil {
		t.Error("a program from the configuration or the repository ran")
	}
}

// testRepo is a repository to review, made with a git that is not set up in any way.
type testRepo struct {
	t   *testing.T
	dir string
}

func newTestRepo(t *testing.T) testRepo {
	t.Helper()
	t.Cleanup(func() { checkTrap(t) })

	r := testRepo{t: t, dir: filepath.Join(t.TempDir(), "repo")}
	if err := os.Mkdir(r.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	r.git("init", "--quiet", "--initial-branch=main")

	return r
}

func (r testRepo) git(args ...string) string {
	r.t.Helper()
	return r.gitWithInput("", args...)
}

func (r testRepo) gitWithInput(input string, args ...string) string {
	r.t.Helper()
	return gittest.Run(r.t, r.dir, input, args...)
}

// files describes the content of a tree by path. The prefix of a value sets the kind of the entry, see blobPrefixes.
type files map[string]string

// Prefixes for the content of files.
const (
	executable = "executable:"
	symlink    = "symlink:"
	submodule  = "submodule:"
)

// commit creates a commit with exactly these files and moves the current branch to it. The files never exist on disk,
// so their names and content can be anything.
func (r testRepo) commit(message string, content files) string {
	r.t.Helper()

	var index strings.Builder

	for _, path := range slices.Sorted(maps.Keys(content)) {
		mode, text := modeFile, content[path]

		switch {
		case strings.HasPrefix(text, executable):
			mode, text = modeExecutable, strings.TrimPrefix(text, executable)
		case strings.HasPrefix(text, symlink):
			mode, text = modeSymlink, strings.TrimPrefix(text, symlink)
		case strings.HasPrefix(text, submodule):
			fmt.Fprintf(&index, "%s %s\t%s\x00", modeSubmodule, strings.TrimPrefix(text, submodule), path)
			continue
		}

		id := r.gitWithInput(text, "hash-object", "-w", "--stdin")
		fmt.Fprintf(&index, "%s %s\t%s\x00", mode, id, path)
	}

	r.git("read-tree", "--empty")
	r.gitWithInput(index.String(), "update-index", "-z", "--index-info")

	return r.commitTree(message, r.git("write-tree"))
}

func (r testRepo) commitTree(message, tree string) string {
	r.t.Helper()

	args := []string{"commit-tree", tree, "-m", message}
	if parent := r.git("for-each-ref", "--format=%(objectname)", r.git("symbolic-ref", "HEAD")); parent != "" {
		args = append(args, "-p", parent)
	}

	sha := r.git(args...)
	r.git("update-ref", "HEAD", sha)

	return sha
}

// copy returns lgta's repository with all commits of the test repository.
func (r testRepo) copy() *Repo {
	r.t.Helper()

	local, err := OpenLocal(r.t.Context(), r.dir)
	if err != nil {
		r.t.Fatal(err)
	}

	repo, err := local.Copy(r.t.Context(), filepath.Join(r.t.TempDir(), "copy.git"))
	if err != nil {
		r.t.Fatal(err)
	}

	return repo
}

// checkError fails the test unless err contains the text.
func checkError(t *testing.T, err error, want string) {
	t.Helper()

	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("got the error %v, want one with %q", err, want)
	}
}

// TestVersionProblem checks which versions of git are accepted.
func TestVersionProblem(t *testing.T) {
	for printed, want := range map[string]string{
		"git version 2.43.0":                    "",
		"git version 2.50.1 (Apple Git-155)\n":  "",
		"git version 3.0.0":                     "",
		"git version 2.34.1":                    "git 2.34 is too old; install X",
		"git version 1.99.0":                    "git 1.99 is too old; install X",
		"something else that is called git too": "; install X",
	} {
		err := versionProblem(printed, "install X")
		if want == "" {
			if err != nil {
				t.Errorf("%q: %v", printed, err)
			}
		} else {
			checkError(t, err, want)
		}
	}
}
