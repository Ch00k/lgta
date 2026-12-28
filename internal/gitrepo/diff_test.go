package gitrepo

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// diff compares two sets of files. The target branch has the old ones.
func diff(t *testing.T, before, after files) Diff {
	t.Helper()

	r := newTestRepo(t)
	from := r.commit("before", before)
	to := r.commit("after", after)

	d, err := r.copy().Diff(t.Context(), from, to, from)
	if err != nil {
		t.Fatal(err)
	}

	return d
}

// thirtyLines returns the content of a file, with some of its lines replaced.
func thirtyLines(replaced map[int]string) string {
	var text strings.Builder

	for i := 1; i <= 30; i++ {
		line, ok := replaced[i]
		if !ok {
			line = "line " + strings.Repeat("x", i) + "\n"
		}

		text.WriteString(line)
	}

	return text.String()
}

// TestDiffPatch checks the exact patch, so that nothing in the user's configuration can change its format.
func TestDiffPatch(t *testing.T) {
	d := diff(t, files{"a.txt": "one\ntwo\nthree\nfour\nfive\n"}, files{"a.txt": "one\ntwo\nthree\n4\nfive\n"})

	want := `diff --git a/a.txt b/a.txt
index eb1ae458f8ee6d18b2ee09a13d6b2a6e64a1c0f0..0000000000000000000000000000000000000000 100644
--- a/a.txt
+++ b/a.txt
@@ -1,5 +1,5 @@
 one
 two
 three
-four
+4
 five
`

	withoutIDs := func(patch string) string {
		lines := strings.Split(patch, "\n")
		if len(lines) > 1 {
			if ids := strings.Fields(lines[1]); len(ids) != 3 || len(ids[1]) != 82 {
				t.Errorf("the IDs are not full in %q", lines[1])
			}

			lines[1] = "index"
		}

		return strings.Join(lines, "\n")
	}

	if len(d.Files) != 1 || withoutIDs(d.Files[0].Patch) != withoutIDs(want) {
		t.Errorf("got  %+v\nwant %s", d.Files, want)
	}
}

// TestDiffFiles checks the kinds of change that a file can go through.
func TestDiffFiles(t *testing.T) {
	const module = "3333333333333333333333333333333333333333"

	long := thirtyLines(nil)

	tests := map[string]struct {
		before, after files
		want          File     // without Patch and Hunks
		inPatch       []string // lines that the patch has
	}{
		"added": {
			files{"z": ""},
			files{"z": "", "new.txt": "hello"},
			File{Path: "new.txt", Status: StatusAdded},
			[]string{"new file mode 100644", "+hello", `\ No newline at end of file`},
		},
		"empty added": {
			files{"z": ""},
			files{"z": "", "new.txt": ""},
			File{Path: "new.txt", Status: StatusAdded},
			[]string{"new file mode 100644"},
		},
		"deleted": {
			files{"old.txt": "hello\n"},
			files{},
			File{Path: "old.txt", Status: StatusDeleted},
			[]string{"deleted file mode 100644", "-hello"},
		},
		"renamed": {
			files{"old.txt": long},
			files{"dir/new.txt": long},
			File{Path: "dir/new.txt", OldPath: "old.txt", Status: StatusRenamed},
			[]string{"similarity index 100%", "rename from old.txt", "rename to dir/new.txt"},
		},
		"renamed and changed": {
			files{"old.txt": long},
			files{"new.txt": thirtyLines(map[int]string{3: "changed\n"})},
			File{Path: "new.txt", OldPath: "old.txt", Status: StatusRenamed},
			[]string{"rename from old.txt", "+changed"},
		},
		"mode": {
			files{"run.sh": "echo\n"},
			files{"run.sh": executable + "echo\n"},
			File{Path: "run.sh", Status: StatusModified},
			[]string{"old mode 100644", "new mode 100755"},
		},
		"binary": {
			files{"logo.png": "a\x00b"},
			files{"logo.png": "a\x00c"},
			File{Path: "logo.png", Status: StatusModified, Binary: true},
			[]string{"Binary files a/logo.png and b/logo.png differ"},
		},
		"symbolic link": {
			files{"link": symlink + "a"},
			files{"link": symlink + "b"},
			File{Path: "link", Status: StatusModified},
			[]string{"-a", "+b"},
		},
		"file to symbolic link": {
			files{"config": "a\n"},
			files{"config": symlink + "/etc/passwd"},
			File{Path: "config", Status: StatusTypeChanged},
			[]string{"deleted file mode 100644", "-a", "new file mode 120000", "+/etc/passwd"},
		},
		"submodule": {
			files{"lib": submodule + headOf(module, "4")},
			files{"lib": submodule + module},
			File{Path: "lib", Status: StatusModified},
			[]string{"+Subproject commit " + module},
		},
		"file to submodule": {
			files{"lib": "a\n"},
			files{"lib": submodule + module},
			File{Path: "lib", Status: StatusTypeChanged},
			[]string{"-a", "+Subproject commit " + module},
		},
		"name in another alphabet": {
			files{"z": ""},
			files{"z": "", "zażółć 日本.txt": "hello\n"},
			File{Path: "zażółć 日本.txt", Status: StatusAdded},
			[]string{"+++ b/zażółć 日本.txt\t"},
		},
		"name with control characters": {
			files{"z": ""},
			files{"z": "", "a\n\"diff --git\t'b.txt": "hello\n"},
			File{Path: "a\n\"diff --git\t'b.txt", Status: StatusAdded},
			[]string{`+++ "b/a\n\"diff --git\t'b.txt"` + "\t"},
		},
		"name that is not UTF-8": {
			files{"z": ""},
			files{"z": "", "caf\xe9": "hello\n"},
			File{Path: "caf\xe9", Status: StatusAdded},
			[]string{"+hello"},
		},
		"attributes of the change that hide it": {
			files{"z": ""},
			files{"z": "", "a.go": "evil()\n", ".gitattributes": "*.go -diff linguist-generated export-ignore\n"},
			File{Path: "a.go", Status: StatusAdded},
			[]string{"+evil()"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			d := diff(t, test.before, test.after)
			if len(d.LeftOut) > 0 || len(d.Files) == 0 {
				t.Fatalf("got %+v", d)
			}

			got := d.Files[len(d.Files)-1]
			for _, line := range test.inPatch {
				if !strings.Contains(got.Patch, "\n"+line+"\n") {
					t.Errorf("the line %q is missing in the patch:\n%s", line, got.Patch)
				}
			}

			got.Patch, got.Hunks = "", nil
			if !reflect.DeepEqual(got, test.want) {
				t.Errorf("got  %+v\nwant %+v", got, test.want)
			}
		})
	}
}

// headOf returns the ID with its first character replaced.
func headOf(id, first string) string { return first + id[1:] }

// TestDiffKeepsPatchesApart checks that content which looks like the format of a patch stays content.
func TestDiffKeepsPatchesApart(t *testing.T) {
	tricky := "diff --git a/x b/x\n@@ -1 +1 @@\n-- a/x\n++ b/x\nBinary files a and b differ\n"

	d := diff(t, files{"a": tricky, "b": "1\n", "c": "1\n"}, files{"a": "@@ -1 +1 @@\n", "b": tricky, "c": "2\n"})
	if len(d.Files) != 3 {
		t.Fatalf("got %d files, want 3", len(d.Files))
	}

	for i, name := range []string{"a", "b", "c"} {
		file := d.Files[i]
		if file.Path != name || !strings.HasPrefix(file.Patch, "diff --git a/"+name+" b/"+name+"\n") || file.Binary {
			t.Errorf("file %d is %+v, want %s", i, file, name)
		}
	}

	if got := strings.Count(d.Files[2].Patch, "\n"); got != 7 {
		t.Errorf("the patch of c has %d lines, want 7:\n%s", got, d.Files[2].Patch)
	}
}

// TestDiffLines checks the numbers of the lines that a patch shows, on both sides and in two hunks.
func TestDiffLines(t *testing.T) {
	d := diff(t, files{"a": thirtyLines(nil)}, files{"a": thirtyLines(map[int]string{
		2:  "",
		20: "new\nnewer\n",
	})})

	want := []Hunk{
		{Lines: []Line{{1, 1}, {2, 0}, {3, 2}, {4, 3}, {5, 4}}},
		{Lines: []Line{
			{17, 16},
			{18, 17},
			{19, 18},
			{20, 0},
			{0, 19},
			{0, 20},
			{21, 21},
			{22, 22},
			{23, 23},
		}},
	}
	if !reflect.DeepEqual(d.Files[0].Hunks, want) {
		t.Fatalf("got  %v\nwant %v", d.Files[0].Hunks, want)
	}
}

// TestDiffLeavesOutNoise checks which files count as generated or vendored: only the target branch decides, and a file
// that moves there is still reviewed.
func TestDiffLeavesOutNoise(t *testing.T) {
	attributes := "*.pb.go linguist-generated\nvendor/** linguist-vendored=true\n" +
		"vendor/ours/** -linguist-vendored\ndocs/** linguist-documentation linguist-generated=false\n"
	moved := thirtyLines(nil)

	d := diff(t,
		files{".gitattributes": attributes, "auth.go": moved, "vendor/a": moved + "a", "x": "1"},
		files{
			".gitattributes":     attributes + "* linguist-generated\n",
			"api.pb.go":          "1",
			"deep/api.pb.go":     "1",
			"vendor/lib.go":      "1",
			"vendor/ours/lib.go": "1",
			"docs/a":             "1",
			"vendor/auth.go":     thirtyLines(map[int]string{4: "evil()\n"}),
			"vendor/b":           moved + "a",
			"x":                  "2",
		})

	var got []string
	for _, file := range d.Files {
		got = append(got, file.Path)
	}

	want := []string{".gitattributes", "docs/a", "vendor/auth.go", "vendor/ours/lib.go", "x"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got the files %q, want %q", got, want)
	}

	wantLeftOut := []LeftOut{
		{"api.pb.go", "linguist-generated"},
		{"deep/api.pb.go", "linguist-generated"},
		{"vendor/b", "linguist-vendored"},
		{"vendor/lib.go", "linguist-vendored"},
	}
	if !reflect.DeepEqual(d.LeftOut, wantLeftOut) {
		t.Errorf("left out %v, want %v", d.LeftOut, wantLeftOut)
	}
}

// TestDiffLeavesOutLockFiles checks that lock files are left out by their name, before the files that .gitattributes
// marks, and that only the target branch can bring them back.
func TestDiffLeavesOutLockFiles(t *testing.T) {
	d := diff(t,
		files{
			".gitattributes": "*.gen linguist-generated\nweb/yarn.lock linguist-generated=false\n" +
				"tools/go.sum -linguist-generated\nvendor/** linguist-vendored\nvendor/go.sum linguist-generated=false\n",
			"go.sum": "sums", "notes": thirtyLines(nil), "old/Cargo.lock": thirtyLines(nil) + "end\n",
		},
		files{
			".gitattributes":        "* linguist-generated=false\n",
			"a.gen":                 "1",
			"api/package-lock.json": "1",
			"go.sum.go":             "1",
			"new/Cargo.lock":        thirtyLines(nil) + "END\n",
			"tools/go.sum":          "1",
			"vendor/go.sum":         "1",
			"web/yarn.lock":         "1",
			"yarn.lock":             thirtyLines(map[int]string{4: "evil\n"}),
		})

	var got []string
	for _, file := range d.Files {
		got = append(got, file.Path)
	}

	want := []string{".gitattributes", "go.sum.go", "tools/go.sum", "web/yarn.lock", "yarn.lock"}
	if !slices.Equal(got, want) {
		t.Errorf("got the files %q, want %q", got, want)
	}

	wantLeftOut := []LeftOut{
		{"api/package-lock.json", "lock file"},
		{"go.sum", "lock file"},
		{"new/Cargo.lock", "lock file"},
		{"a.gen", "linguist-generated"},
		{"vendor/go.sum", "linguist-vendored"},
	}
	if !reflect.DeepEqual(d.LeftOut, wantLeftOut) {
		t.Errorf("left out %v, want %v", d.LeftOut, wantLeftOut)
	}
}

// TestDiffOfTrees checks that a tree without a commit can be compared, and that no difference is no error.
func TestDiffOfTrees(t *testing.T) {
	r := newTestRepo(t)
	first := r.commit("one", files{"a": "1\n"})
	second := r.commit("two", files{"a": "2\n"})
	repo := r.copy()

	d, err := repo.Diff(t.Context(), r.git("rev-parse", first+"^{tree}"), second, first)
	if err != nil || len(d.Files) != 1 {
		t.Errorf("got %+v, %v", d, err)
	}

	d, err = repo.Diff(t.Context(), first, first, first)
	if err != nil || len(d.Files) != 0 {
		t.Errorf("got %+v, %v", d, err)
	}
}

// TestTimeLimit checks that no change keeps git busy without end: neither a large file of short lines that repeat, whose
// comparison takes seconds here, nor a tree with 10^30 empty directories, made of eleven small objects.
func TestTimeLimit(t *testing.T) {
	r := newTestRepo(t)
	random := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // the same content in every run

	var revisions []string

	for range 3 {
		var content strings.Builder
		for range 500_000 {
			content.WriteByte("abcdefgh"[random.IntN(8)])
			content.WriteByte('\n')
		}

		revisions = append(revisions, r.commit("lines", files{"a": content.String()}))
	}

	tree := r.git("mktree")

	for range 10 {
		var entries strings.Builder
		for name := range 1000 {
			fmt.Fprintf(&entries, "040000 tree %s\t%d\n", tree, name)
		}

		tree = r.gitWithInput(entries.String(), "mktree")
	}

	directories := r.commitTree("directories", tree)
	repo := r.copy()
	repo.git.timeLimit = 200 * time.Millisecond

	for name, work := range map[string]func() error{
		"compare lines": func() error {
			_, err := repo.Diff(t.Context(), revisions[0], revisions[1], revisions[0])
			return err
		},
		"replay lines": func() error {
			_, _, err := repo.replay(t.Context(), Revision{Head: revisions[1], MergeBase: revisions[0]}, revisions[2])
			return err
		},
		"compare directories": func() error {
			_, err := repo.Diff(t.Context(), revisions[0], directories, revisions[0])
			return err
		},
		"check out directories": func() error {
			_, err := repo.Checkout(t.Context(), filepath.Join(t.TempDir(), "x"), directories, revisions[0])
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := work(); !errors.Is(err, ErrTooLarge) {
				t.Errorf("got the error %v", err)
			}
		})
	}
}
