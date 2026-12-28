package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/forge"
)

// writeFiles gives the test a directory with these files, by their names, and returns it.
func writeFiles(t *testing.T, contents map[string]string) string {
	t.Helper()

	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)

	dir := filepath.Join(home, "lgta")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	for name, content := range contents {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

// TestLoadFiles checks which files are read, and that one that is broken or has an unusable name stops everything, unless
// the user named another one.
func TestLoadFiles(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"personal.toml": valid, "work.toml": valid, ".hidden.toml": "?", "work.toml~": "?", "old.TOML": "?",
	})

	files, err := LoadFiles("")
	if err != nil {
		t.Fatal(err)
	}

	if len(files.All) != 2 || files.All[0].Name != "personal" || files.All[1].Name != "work" || files.IsNamed ||
		files.All[1].Path != filepath.Join(dir, "work.toml") {
		t.Errorf("got %+v", files)
	}

	if _, others, err := Paths(); err != nil ||
		!slices.Equal(others, []string{".hidden.toml", "old.TOML", "work.toml~"}) {
		t.Errorf("got the other files %q, %v", others, err)
	}

	for name, broken := range map[string]struct{ content, err string }{
		"new.toml":    {"[review]\nround = 3", "/new.toml: line 2: unknown key review.round"},
		"my own.toml": {valid, "/my own.toml: rename the file: the name of a profile can"},
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(broken.content), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := LoadFiles(""); err == nil || !strings.Contains(err.Error(), broken.err) {
			t.Errorf("%s: got error %v", name, err)
		}

		if files, err := LoadFiles(
			filepath.Join(dir, "work.toml"),
		); err != nil || len(files.All) != 1 ||
			!files.IsNamed {
			t.Errorf("named: got %+v, %v", files, err)
		}

		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}

	// A link to nowhere can stand for a file that has the repository.
	if err := os.Symlink("nowhere", filepath.Join(dir, "gone.toml")); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadFiles(""); err == nil || !strings.Contains(err.Error(), "gone.toml") {
		t.Errorf("a broken link: got error %v", err)
	}
}

// TestLoadFilesWithoutAny checks the error without a file, also when the directory is missing.
func TestLoadFilesWithoutAny(t *testing.T) {
	dir := writeFiles(t, nil)

	for range 2 {
		if _, err := LoadFiles(""); err == nil || !strings.Contains(err.Error(), "no profile in "+dir) ||
			!strings.Contains(err.Error(), "lgta init") {
			t.Errorf("got error %v", err)
		}

		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPathOf checks what --profile can name.
func TestPathOf(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/c")

	for named, want := range map[string]string{
		"personal": "/c/lgta/personal.toml", "./personal": "./personal", "personal.toml": "personal.toml",
		"/x/work.toml": "/x/work.toml",
	} {
		if got, err := PathOf(named); err != nil || got != want {
			t.Errorf("%s: got %q, %v", named, got, err)
		}
	}
}

// TestName checks that a file outside the directory never has the name of one in it, or of one elsewhere, and that it does not
// matter how the path is written.
func TestName(t *testing.T) {
	dir := writeFiles(t, nil)
	t.Chdir(dir)

	for _, path := range []string{filepath.Join(dir, "work.toml"), "work.toml", "./work.toml", "../lgta/work.toml"} {
		if got := Name(path); got != "work" || !IsInDir(path) {
			t.Errorf("%s: got %q", path, got)
		}
	}

	parent := Name("../work.toml")
	if again := Name(filepath.Join(filepath.Dir(dir), "work.toml")); parent != again || CheckName(parent) != nil ||
		!strings.HasPrefix(
			parent,
			"work-",
		) || parent == Name("/x/work.toml") || parent == Name(filepath.Join(dir, "work")) {
		t.Errorf("got %q and %q", parent, again)
	}
}

// TestNameThroughLinks checks that a file has one name, whichever links lead to it, also before it is there. Only a link in
// the directory has a name of its own.
func TestNameThroughLinks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)

	dotfiles := filepath.Join(home, "dotfiles")
	if err := os.Mkdir(dotfiles, 0o700); err != nil {
		t.Fatal(err)
	}

	link := func(target, name string) {
		t.Helper()

		if err := os.Symlink(target, filepath.Join(home, name)); err != nil {
			t.Fatal(err)
		}
	}

	link("dotfiles", "lgta")
	link("dotfiles/work.toml", "link.toml")
	link("elsewhere.toml", "again.toml")

	elsewhere := Name(filepath.Join(home, "elsewhere.toml"))

	for range 2 {
		for path, want := range map[string]string{
			"lgta/work.toml": "work", "dotfiles/work.toml": "work", "elsewhere.toml": elsewhere,
		} {
			path = filepath.Join(home, path)
			if got := Name(path); got != want || IsInDir(path) != (want == "work") {
				t.Errorf("%s: got %q, want %q", path, got, want)
			}
		}

		for _, name := range []string{"dotfiles/work.toml", "elsewhere.toml"} {
			if err := os.WriteFile(filepath.Join(home, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	link("../elsewhere.toml", "dotfiles/linked.toml")

	for path, want := range map[string]string{
		"link.toml": "work", "again.toml": elsewhere, "lgta/linked.toml": "linked", "dotfiles/linked.toml": "linked",
	} {
		if got := Name(filepath.Join(home, path)); got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
}

// TestOption checks that --profile names the same file again.
func TestOption(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/c")

	for path, want := range map[string]string{
		"/c/lgta/personal.toml": "--profile personal", "/c/lgta/personal": "--profile '/c/lgta/personal'",
		"/x/it's/personal.toml": `--profile '/x/it'\''s/personal.toml'`,
	} {
		if got := Option(path); got != want {
			t.Errorf("%s: got %s", path, got)
		}
	}
}

// file returns a profile with one forge for each line, such as "github !work/*", or "https://git.example a/*"
// for a GitLab.
func file(name string, forges ...string) *Config {
	cfg := &Config{Name: name, Forges: map[string]*Forge{}}

	for i, line := range forges {
		words := strings.Fields(line)
		f := &Forge{Name: fmt.Sprintf("%s%d", name, i), Kind: forge.KindGitLab, URL: words[0], Repositories: words[1:]}

		if words[0] == "github" {
			f.Kind, f.URL = forge.KindGitHub, "https://github.com"
		}

		cfg.Forges[f.Name] = f
	}

	return cfg
}

const (
	several = "several profiles cover "
	refused = "lgta may not review "
)

// TestChoice checks which file is used for a repository, by the address of a change, of the repository, and of a git remote.
// All commands choose with these functions.
func TestChoice(t *testing.T) {
	personal, work := file("personal", "github !work/*"), file("work", "github work/*", "https://git.example")

	for _, test := range []struct {
		name       string
		files      []*Config
		repo       string // with the server
		want       string // the file, or empty with an error
		err        string // a part of it
		forReading string // the file for show, if it differs
		readingErr string // likewise
	}{
		{name: "one file", files: []*Config{file("a", "github")}, repo: "github.com/octo/app", want: "a"},
		{
			name: "one file, left out", files: []*Config{file("a", "github !octo/*")}, repo: "github.com/octo/app",
			err: refused + `octo/app, because profile "a" does not allow it; ` +
				`remove or narrow the "!" entry that matches it`,
			forReading: "a",
		},
		{
			name: "one file, not named", files: []*Config{file("a", "github !ada/x ada/*")}, repo: "github.com/octo/app",
			err:        refused + `octo/app, because profile "a" does not allow it; add it to "repositories" there`,
			forReading: "a",
		},
		{
			name: "one file, other server", files: []*Config{file("a", "github")}, repo: "git.example/octo/app",
			err: "on a forge in a profile",
		},
		{
			name: "no forge", files: []*Config{file("a"), file("b")}, repo: "github.com/octo/app",
			err: "no profile has a forge",
		},
		{name: "excluded in the other", files: []*Config{personal, work}, repo: "github.com/work/app", want: "work"},
		{name: "not in the other", files: []*Config{personal, work}, repo: "github.com/octo/app", want: "personal"},
		{name: "case", files: []*Config{personal, work}, repo: "GitHub.com/Work/App", want: "work"},
		{name: "other server", files: []*Config{personal, work}, repo: "git.example/octo/app", want: "work"},
		{
			name: "same server in two", files: []*Config{file("a", "github"), file("b", "github"), work},
			repo: "github.com/octo/app", err: several + `octo/app: "a" and "b"; limit "repositories"`,
		},
		{
			name: "left out in two", files: []*Config{file("a", "github !octo/*"), file("b", "github work/*")},
			repo: "github.com/octo/app",
			err: refused + `octo/app, because profiles "a" and "b" do not allow it; ` +
				`add it to "repositories" in "b"`,
			readingErr: `no profile allows octo/app; choose one with --profile: "a" and "b"`,
		},
		{
			name: "left out, and a server without it", files: []*Config{file("a", "github !octo/*"), file("b", "https://git.example")},
			repo: "github.com/octo/app", err: refused + "octo/app", forReading: "a",
		},
		{
			// The forge that covers it, and not one that leaves it out, decides within a file.
			name: "two forges in a file", files: []*Config{file("a", "github work/*", "github octo/*"), work},
			repo: "github.com/octo/app", want: "a",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			files := Files{All: test.files}
			change := "https://" + test.repo + "/pull/7"

			if strings.HasPrefix(test.repo, "git.example") {
				change = "https://" + test.repo + "/-/merge_requests/7"
			}

			check := func(function string, place Place, err error, want, wantErr string) {
				t.Helper()

				switch {
				case wantErr != "":
					if err == nil || !strings.Contains(err.Error(), wantErr) {
						t.Errorf("%s: got %+v and error %v, want %q", function, place, err, wantErr)
					}
				case err != nil:
					t.Errorf("%s: got error %v, want %q", function, err, want)
				case place.File.Name != want || !strings.HasSuffix(test.repo, place.Ref.Repo) || len(place.Sites) == 0:
					t.Errorf("%s: got %+v, want %q", function, place, want)
				}
			}

			for _, address := range []string{change, "https://" + test.repo} {
				place, err := files.ForRepository(address)
				check("ForRepository", place, err, test.want, test.err)
			}

			if test.err == "on a forge in a profile" {
				test.err = "no profile has a forge with the host"
			}

			place, err := files.ForChange(change)
			check("ForChange", place, err, test.want, test.err)

			place, err = files.ForRemote("https://" + test.repo + ".git")
			check("ForRemote", place, err, test.want, test.err)

			if test.forReading != "" {
				test.want, test.err = test.forReading, ""
			} else if test.readingErr != "" {
				test.err = test.readingErr
			}

			place, err = files.ForReading(change)
			check("ForReading", place, err, test.want, test.err)
		})
	}
}

// TestForBranch checks with which file the change of a branch is looked for. Only for one of several files does it matter at
// this point whether the repository of the branch is left out.
func TestForBranch(t *testing.T) {
	personal, work := file("personal", "github ada/*"), file("work", "github work/*")

	for _, test := range []struct{ name, repo, want, err string }{
		{"single file, left out", "octo/app", "personal", ""},
		{"covered", "work/app", "work", ""},
		{"left out in both", "octo/app", "", `add it to "repositories" there; if the change of this branch is in another repository, pass its URL`},
	} {
		files := Files{All: []*Config{personal, work}}
		if test.name == "single file, left out" {
			files.All = files.All[:1]
		}

		place, err := files.ForBranch("git@github.com:" + test.repo + ".git")
		if (err != nil) != (test.err != "") || err == nil && place.File.Name != test.want ||
			err != nil && !strings.Contains(err.Error(), test.err) {
			t.Errorf("%s: got %+v and error %v", test.name, place, err)
		}
	}

	if _, err := (Files{All: []*Config{file("a", "github"), file("b", "github")}}).ForBranch(
		"git@github.com:octo/app.git"); err == nil || !strings.Contains(err.Error(), several) {
		t.Errorf("covered by both: got error %v", err)
	}
}

// TestForClone checks which file reviews a clone with these remotes, without --profile and with a single file by it.
func TestForClone(t *testing.T) {
	const (
		none    = "this clone has no remote; choose whose reviewers may see the code with --profile"
		unclear = `the remote "%d" is not on a forge in any profile; choose whose reviewers may see`
		mixed   = `the remotes of this clone belong to several profiles, "personal" and "work"`
		mine    = "git@github.com:ada/app.git"
		theirs  = "https://github.com/work/app"
	)

	personal, work := file("personal", "github !work/*"), file("work", "github work/*", "https://git.example work/*")
	both := []*Config{personal, work}

	for _, test := range []struct {
		name    string
		files   []*Config
		isNamed bool
		remotes []string
		want    string // the file, or empty with an error
		err     string // a part of it
	}{
		{"one remote", both, false, []string{mine}, "personal", ""},
		{"two in one file", both, false, []string{theirs, "ssh://git@git.example:2222/work/app"}, "work", ""},
		{"two files", both, false, []string{mine, theirs}, "", mixed},
		{"two files on two servers", both, false, []string{mine, "git@git.example:work/app.git"}, "", mixed},
		{"one remote in two files", []*Config{file("a", "github"), file("b", "github")}, false, []string{mine}, "", several},
		{"left out on a known server", both, false, []string{mine, "https://git.example/octo/app"}, "", refused + "octo/app"},
		{"no repository on a known server", both, false, []string{mine, "https://github.com/work"}, "", "does not name a repository"},
		{"unknown server too", both, false, []string{mine, "https://ada:s3cret@example.com/x"}, "", fmt.Sprintf(unclear, 1)},
		{"alias too", both, false, []string{"employer:work/app", mine}, "", fmt.Sprintf(unclear, 0)},
		{"local path too", both, false, []string{mine, "/srv/app"}, "", fmt.Sprintf(unclear, 1)},
		{"unknown server, single file", []*Config{personal}, false, []string{"/srv/app"}, "", fmt.Sprintf(unclear, 0)},
		{"no remote", both, false, nil, "", none},
		{"no remote, single file", []*Config{personal}, false, nil, "", none},
		{"no forge, single file", []*Config{file("a")}, false, []string{mine}, "", fmt.Sprintf(unclear, 0)},

		{"named, no remote", []*Config{personal}, true, nil, "personal", ""},
		{"named, no forge", []*Config{file("a")}, true, []string{mine}, "a", ""},
		{"named, unknown server", []*Config{personal}, true, []string{mine, "https://git.example/work/app"}, "personal", ""},
		{"named, only unknown servers", []*Config{personal}, true, []string{"https://git.example/a/b", "/srv/app"}, "personal", ""},
		{"named, left out", []*Config{personal}, true, []string{mine, theirs}, "", refused + "work/app"},
		{"named, left out by another name", []*Config{personal}, true, []string{"ssh://git@ssh.github.com:443/work/app"}, "", refused + "work/app"},
	} {
		t.Run(test.name, func(t *testing.T) {
			remotes := map[string][]string{}
			for i, address := range test.remotes {
				remotes[fmt.Sprint(i)] = []string{address}
			}

			got, err := Files{All: test.files, IsNamed: test.isNamed}.ForClone(remotes)
			if (err != nil) != (test.err != "") || err == nil && got.Name != test.want ||
				err != nil && !strings.Contains(err.Error(), test.err) || strings.Contains(fmt.Sprint(err), "s3cret") {
				t.Errorf("got %+v, %v; want %q or the error %q", got, err, test.want, test.err)
			}
		})
	}
}

// TestCheckChange checks where a change may be that was found with the file personal: by its address, or as that of a fork.
func TestCheckChange(t *testing.T) {
	personal, work := file("personal", "github !work/*"), file("work", "github work/*")
	open := file("open", "github !work/*")

	for _, test := range []struct {
		name  string
		files Files
		repo  string
		err   string
	}{
		{"same file", Files{All: []*Config{personal, work}}, "octo/app", ""},
		{
			"other file", Files{All: []*Config{personal, work}}, "work/app", "the change is in work/app, which belongs to " +
				`profile "work", not "personal"; run: lgta review https://x/7`,
		},
		{"no file", Files{All: []*Config{personal}}, "work/app", refused + "work/app"},
		{"two files", Files{All: []*Config{personal, open}}, "octo/app", several + "octo/app"},
		{"named", Files{All: []*Config{personal}, IsNamed: true}, "octo/app", ""},
		{"named, left out", Files{All: []*Config{personal}, IsNamed: true}, "work/app", refused + "work/app"},
	} {
		err := test.files.CheckChange(personal, forge.Change{Forge: "personal0", Repo: test.repo, URL: "https://x/7"})
		if (err == nil) != (test.err == "") || err != nil && !strings.Contains(err.Error(), test.err) {
			t.Errorf("%s: got error %v, want %q", test.name, err, test.err)
		}
	}
}

// TestCheckChangeOfOtherForge checks that a forge does not give a change to review that only another one of its file covers.
func TestCheckChangeOfOtherForge(t *testing.T) {
	both := file("both", "github ada/*", "github octo/*")

	for name, want := range map[string]string{
		"both0": `the change is in octo/app, for which profile "both" uses forge "both1", not "both0"; ` +
			"try again",
		"both1": "<nil>",
	} {
		err := Files{
			All: []*Config{both},
		}.CheckChange(
			both,
			forge.Change{Forge: name, Repo: "octo/app", URL: "https://x/7"},
		)
		if fmt.Sprint(err) != want {
			t.Errorf("%s: got error %v", name, err)
		}
	}
}

// TestOverlaps checks when a new file, work, has repositories in common with one that is there, personal, and that the
// advice separates them.
func TestOverlaps(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/c")

	const (
		common  = `Profile "work" has repositories on https://github.com in common with "personal". `
		theirs  = "set repositories = [%s] under [forges.personal0] in /c/lgta/personal.toml"
		mine    = "set repositories = [%s] under [forges.github] in /c/lgta/work.toml"
		general = `set different "repositories" in each`
	)

	for _, test := range []struct {
		there []string // the forges of personal, as for the function file
		added string   // the repositories of work
		want  string   // empty without an overlap
	}{
		{[]string{"github"}, "", general},
		{[]string{"github"}, "work/*", fmt.Sprintf(theirs, `"!work/*"`)},
		{[]string{"github"}, "!ada/*", general},
		{[]string{"github !work/*"}, "work/*", ""},
		{[]string{"github !work/*"}, "Work/* ada/app", fmt.Sprintf(theirs, `"!work/*", "!Work/*", "!ada/app"`)},
		{[]string{"github ada/*"}, "", fmt.Sprintf(mine, `"!ada/*"`)},
		{[]string{"github ada/*"}, "!ada/*", ""},
		{[]string{"github ada/*"}, "work/*", ""},
		{[]string{"github ada/app"}, "ada/*", fmt.Sprintf(mine, `"ada/*", "!ada/app"`)},
		{[]string{"github ada/*"}, "ada/app", fmt.Sprintf(theirs, `"ada/*", "!ada/app"`)},
		{[]string{"github work/*"}, "work/*", general},
		{[]string{"github ada/*", "github octo/*"}, "", general},
		{[]string{"https://git.example"}, "", ""},
		{nil, "", ""},
	} {
		personal := file("personal", test.there...)
		personal.Path = "/c/lgta/personal.toml"
		added := &Forge{
			Name: "github", Kind: forge.KindGitHub, URL: "https://github.com", Repositories: strings.Fields(test.added),
		}

		got := Files{All: []*Config{personal}}.Overlaps("/c/lgta/work.toml", added)
		if test.want == "" && len(got) != 0 || test.want != "" &&
			(len(got) != 1 || !strings.HasPrefix(got[0], common) || !strings.Contains(got[0], test.want)) {
			t.Errorf("%q and %q: got %q, want %q", test.there, test.added, got, test.want)
		}
	}
}

// TestOverlapsOfSeveral checks that a new file gets one line that separates it from several others, also if two of them have
// the same repositories.
func TestOverlapsOfSeveral(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/c")

	files := Files{All: []*Config{file("a", "github ada/*"), file("b", "github octo/*"), file("c", "github octo/*")}}
	added := &Forge{Name: "github", Kind: forge.KindGitHub, URL: "https://github.com"}

	got := files.Overlaps("/c/lgta/work.toml", added)
	want := `Profile "work" has repositories on https://github.com in common with "a" and "b" and "c". ` +
		`To separate them, set repositories = ["!ada/*", "!octo/*"] under ` +
		"[forges.github] in /c/lgta/work.toml."

	if !slices.Equal(got, []string{want}) {
		t.Errorf("got %q", got)
	}
}
