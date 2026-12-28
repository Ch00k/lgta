package gitrepo

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

// checkOut writes the checkout of a change from one set of files to another. It returns what is on the disk, in the
// notation of files, and the deviations by path.
func checkOut(t *testing.T, target, head files) (files, map[string]string) {
	t.Helper()

	r := newTestRepo(t)

	return checkOutCommits(t, r, r.commit("target", target), r.commit("head", head))
}

func checkOutCommits(t *testing.T, r testRepo, target, head string) (files, map[string]string) {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "checkout")

	deviations, err := r.copy().Checkout(t.Context(), dir, head, target)
	if err != nil {
		t.Fatal(err)
	}

	reasons := map[string]string{}
	for _, deviation := range deviations {
		reasons[deviation.Path] = deviation.Reason
	}

	checkReadable(t, dir)

	return onDisk(t, dir), reasons
}

// checkReadable checks that every user can read a checkout and only its owner can change it.
func checkReadable(t *testing.T, dir string) {
	t.Helper()

	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.Type() == fs.ModeSymlink {
			return err
		}

		info, err := entry.Info()
		if err != nil {
			return err
		}

		if mode := info.Mode().Perm(); mode != 0o755 && (entry.IsDir() || mode != 0o644) {
			t.Errorf("%s has the mode %s", path, info.Mode())
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// onDisk reads a directory without following symbolic links. Empty directories have the value "directory:".
func onDisk(t *testing.T, dir string) files {
	t.Helper()

	found := files{}

	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}

		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}

		info, err := entry.Info()
		if err != nil {
			return err
		}

		switch {
		case entry.IsDir():
			below, err := os.ReadDir(path)
			if len(below) == 0 {
				found[name] = "directory:"
			}

			return err
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			found[name] = symlink + target

			return err
		default:
			content, err := os.ReadFile(path) //nolint:gosec // a file of the test
			found[name] = string(content)

			if info.Mode().Perm() == 0o755 {
				found[name] = executable + found[name]
			}

			return err
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	return found
}

func checkFiles(t *testing.T, got, want files) {
	t.Helper()

	for path := range want {
		if text, ok := got[path]; !ok || text != want[path] {
			t.Errorf("%q: got %q, want %q", path, text, want[path])
		}
	}

	for path := range got {
		if _, ok := want[path]; !ok {
			t.Errorf("%q should not be there; it has %q", path, got[path])
		}
	}
}

// TestCheckout checks that all files arrive unchanged, whatever the attributes in the change and the umask say.
func TestCheckout(t *testing.T) {
	umask := syscall.Umask(0o077)
	defer syscall.Umask(umask)

	head := files{
		".gitattributes": "* export-ignore filter=trap text eol=crlf ident export-subst working-tree-encoding=UTF-16\n",
		"empty":          "",
		"main.go":        "package main\r\n\n// $Id$ $Format:%H$\n",
		"run.sh":         executable + "#!/bin/sh\n",
		"a/b/c/deep":     "no line end",
		"a b\n\"c\t":     "odd name\n",
		"zażółć/日本":      "x",
		"binary":         "\x00\xff\n",
		"-rf":            "x",
		".hooks/x":       "x",
	}

	got, deviations := checkOut(t, files{"gone": "x"}, head)
	checkFiles(t, got, head)

	if len(deviations) > 0 {
		t.Errorf("got the deviations %v", deviations)
	}
}

// TestCheckoutSubmodule checks that a submodule is an empty directory, and that nothing in .gitmodules is acted upon.
func TestCheckoutSubmodule(t *testing.T) {
	head := files{
		".gitmodules": "[submodule \"../../x\"]\n\tpath = lib\n\turl = ext::sh -c touch% " + trapMark +
			"\n\tupdate = !" + trap + "\n",
		"lib": submodule + strings.Repeat("3", 40),
	}

	got, _ := checkOut(t, files{}, head)

	head["lib"] = "directory:"
	checkFiles(t, got, head)
}

// TestCheckoutSymlinks checks that links within the repository work, and that no other one becomes a link.
func TestCheckoutSymlinks(t *testing.T) {
	inside := files{
		"a/b/file": "x", "link": symlink + "a/b/file", "a/up": symlink + "../link", "a/b/top": symlink + "../..",
		"dir": symlink + "a//./b/", "dangling": symlink + "nowhere", "through": symlink + "dir/file",
	}
	outside := files{
		"abs": "/etc/passwd", "proc": "/proc/self/environ", "up": "..", "a/up2": "../../x", "a/b/hop": "top/../secret",
		"winding": "a/../../x", "checkout": "/checkout/a", "long": strings.Repeat("a/", 600) + "x",
	}

	head := maps.Clone(inside)
	for path, target := range outside {
		head[path] = symlink + target
	}

	got, deviations := checkOut(t, files{}, head)

	want := maps.Clone(inside)
	maps.Copy(want, outside)
	checkFiles(t, got, want)

	for path := range outside {
		if !strings.Contains(deviations[path], "can lead out of the repository") {
			t.Errorf("%s has the deviation %q", path, deviations[path])
		}
	}

	if len(deviations) != len(outside) {
		t.Errorf("got the deviations %v", deviations)
	}
}

// TestCheckoutHugeSymlink checks that the target of a link does not fill the memory, and arrives as a whole.
func TestCheckoutHugeSymlink(t *testing.T) {
	const size = 64 << 20

	r := newTestRepo(t)
	target := r.commit("target", files{})
	head := r.commit("head", files{"link": symlink + strings.Repeat("a", size)})
	repo, dir := r.copy(), filepath.Join(t.TempDir(), "checkout")

	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)

	if _, err := repo.Checkout(t.Context(), dir, head, target); err != nil {
		t.Fatal(err)
	}

	runtime.ReadMemStats(&after)

	if used := after.TotalAlloc - before.TotalAlloc; used > size/4 {
		t.Errorf("the checkout used %d MB of memory", used>>20)
	}

	if info, err := os.Lstat(
		filepath.Join(dir, "link"),
	); err != nil || !info.Mode().IsRegular() ||
		info.Size() != size {
		t.Errorf("got %+v, %v", info, err)
	}
}

// TestCheckoutCraftedTree checks trees that git itself would never create: names that lead out of the checkout or into
// a .git directory, and one name twice, as a link and as a directory.
func TestCheckoutCraftedTree(t *testing.T) {
	r := newTestRepo(t)
	target := r.commit("target", files{})

	blob := r.gitWithInput("planted\n", "hash-object", "-w", "--stdin")
	link := r.gitWithInput("inner", "hash-object", "-w", "--stdin")
	file := func(name string) string { return "100644 blob " + blob + "\t" + name + "\n" }

	makeTree := func(entries string) string { return r.gitWithInput(entries, "mktree") }
	subtree := makeTree(file("config"))

	// mktree refuses a slash in a name, so the ways up are directories.
	head := r.commitTree("head", makeTree(
		"040000 tree "+subtree+"\t.git\n"+
			"040000 tree "+subtree+"\t.GIT\n"+
			"040000 tree "+subtree+"\t..\n"+
			"040000 tree "+subtree+"\tinner\n"+
			"120000 blob "+link+"\tsame\n"+
			"040000 tree "+subtree+"\tsame\n"+
			file("good")))

	got, deviations := checkOutCommits(t, r, target, head)
	checkFiles(t, got, files{"good": "planted\n", "inner/config": "planted\n", "same/config": "planted\n"})

	// The patches show such files under their own names.
	d, err := r.copy().Diff(t.Context(), target, head, target)
	if err != nil || len(d.Files) < 5 {
		t.Errorf("got %+v, %v", d, err)
	}

	for path, reason := range map[string]string{
		".git/config": "git does not allow", ".GIT/config": "git does not allow", "../config": "git does not allow",
		"same": "the same as another one",
	} {
		if !strings.Contains(deviations[path], reason) {
			t.Errorf("%s has the deviation %q, want %q", path, deviations[path], reason)
		}
	}
}

// TestCheckoutRepository checks that no directory of a checkout is a git repository, whose configuration would come from
// the change.
func TestCheckoutRepository(t *testing.T) {
	const branch = "ref: refs/heads/main\n"

	config := "[core]\n\tbare = false\n\tworktree = .\n\tfsmonitor = " + trap + "\n"
	head := files{
		"HEAD": branch, "config": config, "objects/x": "x", "refs/x": "x",
		"linked/HEAD": branch, "linked/config": config, "linked/commondir": "..\n",
		"mac/head": branch, "mac/Objects": executable + "x", "mac/REFS": "x",
		"src/HEAD": "x", "src/refs/x": "x",
	}

	got, deviations := checkOut(t, files{}, head)

	for _, path := range []string{"HEAD", "linked/HEAD", "mac/head"} {
		delete(head, path)

		if !strings.Contains(deviations[path], "take the directory for a repository") {
			t.Errorf("%s has the deviation %q", path, deviations[path])
		}
	}

	checkFiles(t, got, head)
}

// TestTreeBomb checks that a tree with ten billion files, made of eleven small objects, fills neither the memory nor the
// disk.
func TestTreeBomb(t *testing.T) {
	r := newTestRepo(t)
	target := r.commit("target", files{"a": "x"})

	entry := "100644 blob " + r.gitWithInput("x", "hash-object", "-w", "--stdin")

	for range 10 {
		var tree strings.Builder
		for name := range 10 {
			fmt.Fprintf(&tree, "%s\t%d\n", entry, name)
		}

		entry = "040000 tree " + r.gitWithInput(tree.String(), "mktree")
	}

	head := r.commitTree("head", strings.TrimPrefix(entry, "040000 tree "))
	repo := r.copy()

	_, err := repo.Checkout(t.Context(), filepath.Join(t.TempDir(), "checkout"), head, target)
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("the checkout has the error %v", err)
	}

	if _, err := repo.Diff(t.Context(), target, head, target); !errors.Is(err, ErrTooLarge) {
		t.Errorf("the diff has the error %v", err)
	}
}

// TestTreeWriterRoom checks that content, files, links and directories all count towards the limit.
func TestTreeWriterRoom(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = root.Close() }()

	// Room for two directories, two files with five bytes each, and a link.
	w := &treeWriter{root: root, room: 5*blockSize + 10, madeDirs: map[string]bool{}}

	err = errors.Join(
		w.writeFile("dir/a", strings.NewReader("12345"), false),
		w.writeFile("dir/b", strings.NewReader("12345"), false),
		w.writeSymlink("dir/link", "a"),
		w.makeDir("dir/below"),
	)
	if err != nil || w.room != 0 {
		t.Fatalf("%d bytes are left, %v", w.room, err)
	}

	if err := w.writeFile("large", strings.NewReader(strings.Repeat("x", 100)), false); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got the error %v", err)
	}

	if info, err := root.Stat("large"); err != nil || info.Size() != 1 {
		t.Errorf("got %+v, %v; want no more than one byte", info, err)
	}
}

// TestIsSafePath checks the names that some disk takes for the directory of a repository.
func TestIsSafePath(t *testing.T) {
	for path, want := range map[string]bool{
		".gitignore": true, "a/.github/x": true, "git": true, "x.git": true, "git~10": true, "...": true,

		".git": false, "a/.GIT/config": false, "git~1/config": false, ".git./config": false, ".git . /config": false,
		".git::$INDEX_ALLOCATION/config": false, `.git\config`: false, ".g\u200cit/config": false,
		"": false, "a//b": false, "/a": false, "a/../b": false, "./a": false,
	} {
		if got := isSafePath(path); got != want {
			t.Errorf("%q: got %t, want %t", path, got, want)
		}
	}
}

// TestCheckoutLongName checks that a name which the disk cannot hold is reported.
func TestCheckoutLongName(t *testing.T) {
	name := strings.Repeat("x", 300)

	got, deviations := checkOut(t, files{}, files{name: "x", "good": "x"})
	checkFiles(t, got, files{"good": "x"})

	if !strings.Contains(deviations[name], "cannot store its name") {
		t.Errorf("got the deviations %v", deviations)
	}
}

// TestCheckoutInstructions checks that instruction files are those of the target branch, at every depth and in every
// spelling, and that the change cannot add, replace, redirect or remove one.
func TestCheckoutInstructions(t *testing.T) {
	target := files{
		"CLAUDE.md": "ours", "pkg/AGENTS.md": "ours", ".claude/settings.json": "ours", "gone/CLAUDE.md": "ours",
		"moved/CLAUDE.md": "ours", "file/.mcp.json": "ours", "main.go": "old",
	}
	head := files{
		"CLAUDE.md":          "planted",
		"pkg/AGENTS.md":      symlink + "../main.go",
		".claude":            symlink + "evil",
		"evil/settings.json": "planted",
		"moved":              symlink + "evil",
		"file":               "now a file",
		"main.go":            "new",

		"claude.MD":                   "planted",
		"deep/er/Claude.local.md":     "planted",
		"AGENTS.override.md":          "planted",
		"x/AGENT\u017f.md":            "planted",
		"x/CLAUDE\u200c.md":           "planted",
		".mcp.json":                   "planted",
		"a/.codex/config.toml":        "planted",
		"a/.AGENTS/skills/x/SKILL.md": "planted",
		".pi/settings.json":           "planted",
		"CLAUDE.local.md/x":           "planted",

		"docs/CLAUDE.md.txt": "fine",
		"claude/x":           "fine",
		"PKG":                "beside pkg",
	}

	got, deviations := checkOut(t, target, head)
	delete(got, "PKG") // there or not, depending on the disk
	checkFiles(t, got, files{
		"CLAUDE.md": "ours", "pkg/AGENTS.md": "ours", ".claude/settings.json": "ours", "gone/CLAUDE.md": "ours",
		"evil/settings.json": "planted", "moved": symlink + "evil", "file": "now a file", "main.go": "new",
		"docs/CLAUDE.md.txt": "fine", "claude/x": "fine",
	})

	for _, path := range []string{"moved/CLAUDE.md", "file/.mcp.json"} {
		if !strings.Contains(deviations[path], "the change replaced its directory") {
			t.Errorf("%s has the deviation %q", path, deviations[path])
		}
	}
}

// TestCheckoutLinkedInstructions checks that a link among the instruction files gives what it leads to in the target
// branch, because the change can put something else in that place.
func TestCheckoutLinkedInstructions(t *testing.T) {
	target := files{
		"AGENTS.md": symlink + "docs/guide.md", "docs/guide.md": "ours", ".claude/skills": symlink + "../skills",
		"skills/a/SKILL.md": "ours", "skills/a/run": executable + "our skill", "skills/loop": symlink + "..",
		"tools/run": executable + "our tool", ".claude/run": symlink + "../tools/run",
		"CLAUDE.md": symlink + "missing", "CLAUDE.local.md": symlink + "/etc/hostname",
	}
	head := files{"docs/guide.md": "planted", "skills/a/SKILL.md": "planted"}

	got, deviations := checkOut(t, target, head)
	checkFiles(t, got, files{
		"AGENTS.md": "ours", "docs/guide.md": "planted", "skills/a/SKILL.md": "planted",
		".claude/skills/a/SKILL.md": "ours", ".claude/skills/a/run": executable + "our skill",
		".claude/run": executable + "our tool",
	})

	for path, reason := range map[string]string{
		".claude/skills/loop": "in a linked directory", "CLAUDE.md": "to nothing", "CLAUDE.local.md": "to nothing",
	} {
		if !strings.Contains(deviations[path], reason) {
			t.Errorf("%s has the deviation %q, want %q", path, deviations[path], reason)
		}
	}
}

// TestCheckoutImports checks that an import in an instruction file only stays when the change cannot influence what it
// leads to.
func TestCheckoutImports(t *testing.T) {
	same := files{
		"docs/same.md": "x", "docs/nested.md": "see @changed.md", "docs/loop.md": "@loop.md @same.md",
		"docs/two words.md": "x", "types/node": "x",
	}

	target := maps.Clone(same)
	maps.Copy(
		target,
		files{
			"docs/changed.md": "old", "docs/linked.md": "x", "dir/a.md": "x", "Case.md": "x", "Mac/new.md": "x",
			"docs/\u00e9.md": "x",
		},
	)

	head := maps.Clone(same)
	maps.Copy(head, files{
		"docs/changed.md":    "planted",
		"docs/new.md":        "planted",
		"docs/linked.md":     symlink + "new.md",
		"dir":                symlink + "docs",
		"Case.md":            "x",
		"CASE.md":            "planted",
		"Mac/new.md":         "x",
		"mac":                symlink + "docs",
		"docs/New words.md":  "planted",
		"docs/e\u0301.md":    "planted",
		"@docs/changed.md":   "planted",
		"a @docs/changed.md": "planted",
	})

	tests := map[string]string{
		"@docs/same.md":             "@docs/same.md",
		"Read @docs/same.md.":       "Read @docs/same.md.",
		"@./docs/loop.md":           "@./docs/loop.md",
		`@docs/two\ words.md`:       `@docs/two\ words.md`,
		"@nobody and a@example.com": "@nobody and a@example.com",
		"@docs/missing.md":          "@docs/missing.md",
		"@~/notes.md":               "@~/notes.md",
		"@AGENTS.md":                "@AGENTS.md",

		"@docs/changed.md":            "docs/changed.md",
		"(@docs/changed.md, `@x`)":    "(docs/changed.md, `@x`)",
		"@docs/changed.md#part":       "docs/changed.md#part",
		"@docs/../docs/same.md":       "docs/../docs/same.md",
		"@DOCS/Changed.md":            "DOCS/Changed.md",
		"@docs/new.md @docs/same.md":  "docs/new.md @docs/same.md",
		"@docs/nested.md":             "docs/nested.md",
		"@docs/linked.md":             "docs/linked.md",
		"@docs/\u00e9.md":             "docs/\u00e9.md",
		"@@docs/changed.md":           "docs/changed.md",
		`@a\ @docs/changed.md`:        `a\ docs/changed.md`,
		"@docs/changed.md\u00a0x":     "docs/changed.md\u00a0x",
		"@dir/a.md":                   "dir/a.md",
		"@case.md":                    "case.md",
		"@mac/new.md":                 "mac/new.md",
		`@docs/new\ words.md`:         `docs/new\ words.md`,
		"- @docs/changed.md\r\n- end": "- docs/changed.md\r\n- end",
	}

	for text, want := range tests {
		t.Run(text, func(t *testing.T) {
			t.Parallel()

			withText := maps.Clone(target)
			withText["CLAUDE.md"] = text

			got, _ := checkOut(t, withText, head)
			if got["CLAUDE.md"] != want {
				t.Errorf("got %q, want %q", got["CLAUDE.md"], want)
			}
		})
	}
}

// TestCheckoutImportsBelow checks that an import counts from the directory of the instruction file.
func TestCheckoutImportsBelow(t *testing.T) {
	target := files{
		"pkg/CLAUDE.md":       "@style.md @../style.md",
		".claude/rules/go.md": "@../../style.md",
		".claude/x.txt":       "@../style.md @../pkg/style.md",
		"style.md":            "old",
		"pkg/style.md":        "x",
	}
	head := files{"style.md": "planted", "pkg/style.md": "x"}

	got, _ := checkOut(t, target, head)
	checkFiles(t, got, files{
		"pkg/CLAUDE.md":       "@style.md ../style.md",
		".claude/rules/go.md": "../../style.md",
		".claude/x.txt":       "../style.md @../pkg/style.md",
		"style.md":            "planted",
		"pkg/style.md":        "x",
	})
}

// TestCheckoutKeepsExistingDirectory checks that a checkout never mixes with something that is there already.
func TestCheckoutKeepsExistingDirectory(t *testing.T) {
	r := newTestRepo(t)
	sha := r.commit("one", files{"a": "1"})

	_, err := r.copy().Checkout(t.Context(), t.TempDir(), sha, sha)
	checkError(t, err, "file exists")
}

// TestIsInstruction checks names that a Mac's disk takes for those of instruction files, and names that only look alike.
func TestIsInstruction(t *testing.T) {
	for name, want := range map[string]bool{
		"CLAUDE.md": true, "CLAUDE.local.md": true, "AGENTS.md": true, "AGENTS.override.md": true, ".mcp.json": true,
		".claude": true, ".codex/config.toml": true, "a/.agents/x": true, "a/b/.pi": true, "AGENTS.md/x": true,
		"claude.MD": true, "a/AGENT\u017f.md": true, "\ufeff.pi/x": true, "x/.cl\u200daude": true, "\xe2/.PI": true,

		"": false, ".": false, "CLAUDE.md ": false, " CLAUDE.md": false, "CLAUDE.md.": false, "CLAUDE\u0301.md": false,
		"\u212aCLAUDE.md": false, ".p\u0131": false, "\uff0epi": false, "CLAUDE.md\\x": false, "\xffAGENTS.md": false,
		".pi\n": false, ".p/i": false, "a.claude": false, ".pi\u0338/x": false, "AGENTS.MD.md": false,
	} {
		if got := isInstruction(name); got != want {
			t.Errorf("got %v for %q", got, name)
		}
	}
}

// TestFoldCase checks the letters that only count as the same after more than a change to lower case.
func TestFoldCase(t *testing.T) {
	if foldCase("AGENTS.md") != foldCase("agent\u017f.MD") || foldCase("a") == foldCase("b") {
		t.Error("the wrong names are the same")
	}
}

// TestReadFile checks reading a file of a commit, through a link too, and what does not count as a file.
func TestReadFile(t *testing.T) {
	r := newTestRepo(t)
	sha := r.commit("one", files{
		"REVIEW.md":   "be strict\n\x00",
		"docs/a b.md": "x",
		"link":        symlink + "docs/a b.md",
		"out":         symlink + "/etc/passwd",
	})
	repo := r.copy()

	for path, want := range map[string]string{"REVIEW.md": "be strict\n\x00", "docs/a b.md": "x", "link": "x"} {
		got, err := repo.ReadFile(t.Context(), sha, path)
		if err != nil || !reflect.DeepEqual(string(got), want) {
			t.Errorf("%s: got %q, %v; want %q", path, got, err, want)
		}
	}

	for _, path := range []string{
		"review.md", "docs", "out", "docs/a b.md/x", "a missing file", "", "./REVIEW.md",
		"../REVIEW.md", "/REVIEW.md", "docs/", ":(glob)*", "REVIEW.md\x00x",
	} {
		if _, err := repo.ReadFile(t.Context(), sha, path); !isNotExist(err) {
			t.Errorf("%q: got the error %v", path, err)
		}
	}
}
