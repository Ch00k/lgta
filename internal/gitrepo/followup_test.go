package gitrepo

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/gittest"
)

// TestSince reviews a branch, lets its author and the target branch go on in all the usual ways, and checks what is new
// in the branch then. The branch changes line 5 of code.txt, adds added.txt and changes logo.png.
func TestSince(t *testing.T) {
	const added = "one\ntwo\nthree\n"

	line := func(numbers ...int) string {
		replaced := map[int]string{}
		for _, number := range numbers {
			replaced[number] = "changed\n"
		}

		return thirtyLines(replaced)
	}

	start := files{"code.txt": line(), "logo.png": "a\x00b", "other.txt": "other\n"}
	reviewed := files{
		"code.txt":  line(5),
		"logo.png":  "a\x00c",
		"other.txt": "other\n",
		"added.txt": added,
	}

	tests := map[string]struct {
		target    files // what the target branch gets meanwhile, on top of the start
		steps     []string
		edit      files // what the branch gets in the end; empty content removes a file
		amend     bool  // the last commit of the branch, instead of adding one
		unchanged bool
		want      map[string][]string // the lines that the patches of the new files add and delete
		conflicts []string
	}{
		"push": {
			edit: files{"code.txt": line(5, 20), "more.txt": "more\n"},
			want: map[string][]string{
				"code.txt": {"-line " + strings.Repeat("x", 20), "+changed"}, "more.txt": {"+more"},
			},
		},
		"nothing": {unchanged: true},
		"rebase alone": {
			target: files{"code.txt": line(28), "other.txt": "moved on\n"}, steps: []string{"rebase"}, unchanged: true,
		},
		"rebase and change": {
			target: files{"code.txt": line(28), "other.txt": "moved on\n"}, steps: []string{"rebase"},
			edit: files{"added.txt": "one\n2\nthree\n"},
			want: map[string][]string{"added.txt": {"-two", "+2"}},
		},
		"amend": {
			edit: files{"added.txt": "one\n2\nthree\n"}, amend: true,
			want: map[string][]string{"added.txt": {"-two", "+2"}},
		},
		"squash": {steps: []string{"squash"}, unchanged: true},
		"target merged": {
			target: files{"code.txt": line(28), "other.txt": "moved on\n"}, steps: []string{"merge"}, unchanged: true,
		},
		"target merged and change": {
			target: files{"code.txt": line(28), "other.txt": "moved on\n"}, steps: []string{"merge"},
			edit: files{"code.txt": line(5, 15, 28)},
			want: map[string][]string{"code.txt": {"-line " + strings.Repeat("x", 15), "+changed"}},
		},
		"conflict resolved": {
			target: files{"code.txt": strings.Replace(line(), "line xxxxx\n", "theirs\n", 1)},
			steps:  []string{"rebase"}, edit: files{"code.txt": strings.Replace(line(), "line xxxxx\n", "both\n", 1)},
			amend: true,
			want:  map[string][]string{"code.txt": {"-theirs", "+both"}}, conflicts: []string{"code.txt"},
		},
		"conflict in a binary file": {
			target: files{
				"logo.png": "a\x00d",
			},
			steps:     []string{"rebase"},
			edit:      files{"logo.png": "a\x00e"},
			amend:     true,
			want:      map[string][]string{"logo.png": nil},
			conflicts: []string{"logo.png"},
		},
		"conflict given up": {
			target: files{"code.txt": strings.Replace(line(), "line xxxxx\n", "theirs\n", 1)},
			steps:  []string{"rebase"}, edit: files{"code.txt": strings.Replace(line(), "line xxxxx\n", "theirs\n", 1)},
			amend: true,
		},
		"moved": {
			edit: files{"code.txt": "", "dir/code.txt": line(5, 20)},
			want: map[string][]string{"dir/code.txt": {"-line " + strings.Repeat("x", 20), "+changed"}},
		},
		"moved by the target": {
			target: files{"code.txt": "", "dir/code.txt": line()}, steps: []string{"rebase"},
			edit: files{"dir/code.txt": line(5, 20)},
			want: map[string][]string{"dir/code.txt": {"-line " + strings.Repeat("x", 20), "+changed"}},
		},
		"reverted": {edit: files{"code.txt": line()}},
		"removed again": {
			edit: files{"added.txt": ""},
		},
		"deleted": {
			edit: files{"other.txt": ""},
			want: map[string][]string{"other.txt": {"-other"}},
		},
		"binary": {
			edit: files{"logo.png": "a\x00d"},
			want: map[string][]string{"logo.png": nil},
		},
		"merged in part": {
			target: files{"added.txt": added}, steps: []string{"rebase"}, unchanged: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			r := newTestRepo(t)
			git := func(args ...string) { gittest.Run(t, r.dir, "", args...) }

			base := gittest.Commit(t, r.dir, "Start", start)
			git("switch", "--quiet", "--create", "work")
			gittest.Commit(t, r.dir, "Begin", files{
				"code.txt": line(5), "logo.png": start["logo.png"], "other.txt": "other\n",
			})
			head := gittest.Commit(t, r.dir, "Go on", reviewed)

			if test.target != nil {
				git("switch", "--quiet", "main")
				gittest.Commit(t, r.dir, "Move on", edited(start, test.target))
				git("switch", "--quiet", "work")
			}

			for _, step := range test.steps {
				switch step {
				case "rebase":
					// "theirs" is the branch here. A test for a conflict replaces this resolution.
					git("rebase", "--quiet", "--strategy-option=theirs", "main")
				case "merge":
					git("merge", "--quiet", "--no-edit", "main")
				case "squash":
					git("reset", "--quiet", "--soft", "main")
					git("commit", "--quiet", "--message", "All")
				}
			}

			if test.edit != nil {
				edit(t, r.dir, test.edit)
				git("add", "--all")

				args := []string{"commit", "--quiet", "--message", "Edit"}
				if test.amend {
					args = append(args, "--amend")
				}

				git(args...)
			}

			repo := r.copy()
			current := Revision{Head: r.git("rev-parse", "work"), MergeBase: r.git("merge-base", "main", "work")}

			whole, err := repo.Diff(t.Context(), current.MergeBase, current.Head, current.MergeBase)
			if err != nil {
				t.Fatal(err)
			}

			got, err := repo.Since(t.Context(), Revision{Head: head, MergeBase: base}, current, whole.Files)
			if err != nil {
				t.Fatal(err)
			}

			if got.Changed == test.unchanged {
				t.Errorf("got changed %t", got.Changed)
			}

			changed := map[string][]string{}
			for _, file := range got.Files {
				changed[file.Path] = changedLines(file)
			}

			if !maps.EqualFunc(changed, test.want, slices.Equal[[]string]) {
				t.Errorf("got %q\nwant %q", changed, test.want)
			}

			if !slices.Equal(got.Conflicts, test.conflicts) {
				t.Errorf("got conflicts in %q", got.Conflicts)
			}
		})
	}
}

// TestSinceGenerated checks that a change of a file that is left out counts as a change, but gives nothing to review.
func TestSinceGenerated(t *testing.T) {
	r := newTestRepo(t)
	attributes := "*.gen linguist-generated\n"
	base := r.commit("Start", files{".gitattributes": attributes, "a.gen": "1\n"})
	earlier := r.commit("Change", files{".gitattributes": attributes, "a.gen": "2\n", "b": "b\n"})
	head := r.commit("Again", files{".gitattributes": attributes, "a.gen": "3\n", "b": "b\n"})
	repo := r.copy()

	whole, err := repo.Diff(t.Context(), base, head, base)
	if err != nil {
		t.Fatal(err)
	}

	got, err := repo.Since(t.Context(), Revision{Head: earlier, MergeBase: base},
		Revision{Head: head, MergeBase: base}, whole.Files)
	if err != nil || !got.Changed || len(got.Files) != 0 {
		t.Errorf("got %+v, %v", got, err)
	}
}

// TestSinceLeftOutBefore checks that a file is reviewed as a whole once it is no longer left out.
func TestSinceLeftOutBefore(t *testing.T) {
	r := newTestRepo(t)
	attributes := files{".gitattributes": "*.gen linguist-generated\n"}
	base := r.commit("Start", attributes)
	earlier := r.commit("Add", edited(attributes, files{"a.gen": "1\n"}))
	binary := r.commit("Add as binary", edited(attributes, files{"a.go": "1\x00\n"}))
	moved := r.commit("Move", edited(attributes, files{"a.go": "1\n"}))
	r.git("switch", "--quiet", "--create", "target", base)
	target := r.commit("Review generated files", files{"b": "b\n"})
	rebased := r.commit("Add", files{"b": "b\n", "a.gen": "1\n"})
	repo := r.copy()

	tests := map[string]struct {
		earlier string
		current Revision
		want    string
	}{
		"moved":             {earlier, Revision{Head: moved, MergeBase: base}, "a.go"},
		"attribute is gone": {earlier, Revision{Head: rebased, MergeBase: target}, "a.gen"},
		"was binary":        {binary, Revision{Head: moved, MergeBase: base}, "a.go"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			whole, err := repo.Diff(t.Context(), test.current.MergeBase, test.current.Head, test.current.MergeBase)
			if err != nil {
				t.Fatal(err)
			}

			got, err := repo.Since(
				t.Context(),
				Revision{Head: test.earlier, MergeBase: base},
				test.current,
				whole.Files,
			)
			if err != nil || len(got.Files) != 1 || got.Files[0].Path != test.want ||
				!slices.Equal(changedLines(got.Files[0]), []string{"+1"}) {
				t.Errorf("got %+v, %v", got, err)
			}
		})
	}
}

// TestSinceOriginalRemoved removes a file whose copy is already reviewed, which makes the copy a move in the whole change.
func TestSinceOriginalRemoved(t *testing.T) {
	r := newTestRepo(t)
	base := r.commit("Start", files{"a": thirtyLines(nil)})
	copied := thirtyLines(map[int]string{5: "changed\n"})
	earlier := r.commit("Copy", files{"a": thirtyLines(nil), "b": copied})

	tests := map[string]string{
		"nothing else":     copied,
		"the copy as well": thirtyLines(map[int]string{5: "changed\n", 20: "changed\n"}),
	}

	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			head := r.commit("Remove", files{"b": content})
			repo := r.copy()

			whole, err := repo.Diff(t.Context(), base, head, base)
			if err != nil {
				t.Fatal(err)
			}

			got, err := repo.Since(t.Context(), Revision{Head: earlier, MergeBase: base},
				Revision{Head: head, MergeBase: base}, whole.Files)
			if err != nil || len(got.Files) != 1 || got.Files[0].OldPath != "a" ||
				got.Files[0].Patch != whole.Files[0].Patch {
				t.Errorf("got %+v, %v", got, err)
			}
		})
	}
}

// TestSinceMoveUndone goes on with a file whose move is already reviewed. Once the moved file is gone, the whole change
// shows that the original is deleted. It shows that too when the moved file is not similar any more, but that is not new.
func TestSinceMoveUndone(t *testing.T) {
	r := newTestRepo(t)
	base := r.commit("Start", files{"a": thirtyLines(nil), "c": "c\n"})
	moved := files{"dir/a": thirtyLines(map[int]string{5: "changed\n"}), "c": "c\n"}
	earlier := r.commit("Move", moved)

	tests := map[string]struct {
		edit files
		want []string
	}{
		"deleted":   {files{"dir/a": ""}, []string{"a deleted"}},
		"rewritten": {files{"dir/a": "new\n"}, []string{"dir/a modified"}},
		"kept":      {files{"c": "d\n"}, []string{"c modified"}},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			head := r.commit("Go on", edited(moved, test.edit))
			repo := r.copy()

			whole, err := repo.Diff(t.Context(), base, head, base)
			if err != nil {
				t.Fatal(err)
			}

			progress, err := repo.Since(t.Context(), Revision{Head: earlier, MergeBase: base},
				Revision{Head: head, MergeBase: base}, whole.Files)
			if err != nil {
				t.Fatal(err)
			}

			var got []string
			for _, file := range progress.Files {
				got = append(got, file.Path+" "+string(file.Status))
			}

			if !slices.Equal(got, test.want) {
				t.Errorf("got %q, want %q", got, test.want)
			}
		})
	}
}

// TestSinceUnknownRevision checks that a commit that is not there is an error and not taken for a conflict.
func TestSinceUnknownRevision(t *testing.T) {
	r := newTestRepo(t)
	base := r.commit("Start", files{"a": "a\n"})
	missing := strings.Repeat("1", len(base))

	_, err := r.copy().Since(t.Context(), Revision{Head: missing, MergeBase: base},
		Revision{Head: base, MergeBase: base}, nil)
	checkError(t, err, "git merge-tree failed")
}

// edited returns the files with some of them replaced. Empty content removes one.
func edited(content, changes files) files {
	result := maps.Clone(content)
	maps.Copy(result, changes)
	maps.DeleteFunc(result, func(_, text string) bool { return text == "" })

	return result
}

// edit changes files in the directory. Empty content removes one.
func edit(t *testing.T, dir string, changes files) {
	t.Helper()

	for name, content := range changes {
		path := filepath.Join(dir, name)

		if content == "" {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}

			continue
		}

		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// changedLines returns the lines that the patch of a file adds and deletes.
func changedLines(file File) []string {
	var changed []string

	for line := range strings.Lines(file.Patch) {
		if (line[0] == '+' || line[0] == '-') && !strings.HasPrefix(line, "+++ ") && !strings.HasPrefix(line, "--- ") {
			changed = append(changed, strings.TrimSuffix(line, "\n"))
		}
	}

	return changed
}
