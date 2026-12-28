package review

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/gitrepo"
)

// TestSplit checks which files end up together. Sizes are in tenths of what fits in a part.
func TestSplit(t *testing.T) {
	type file struct {
		path   string
		tenths int
	}

	tests := map[string]struct {
		files []file
		want  string // the parts, separated by " | "
	}{
		"one part": {
			files: []file{{"a/a", 4}, {"b/b", 3}, {"c", 3}},
			want:  "a/a b/b c",
		},
		"similar sizes": {
			files: []file{{"a/a", 5}, {"b/b", 5}, {"c/c", 5}, {"d/d", 1}},
			want:  "a/a b/b | c/c d/d",
		},
		"directories stay whole": {
			files: []file{{"a/a", 4}, {"b/a", 4}, {"b/b", 4}, {"c/c", 4}, {"c/d", 1}},
			want:  "a/a | b/a b/b | c/c c/d",
		},
		"a directory in another": {
			files: []file{{"a/a", 5}, {"a/b/c", 9}, {"a/d", 5}},
			want:  "a/a a/d | a/b/c",
		},
		"a large directory": {
			files: []file{{"a/a", 6}, {"a/b", 6}, {"a/c", 6}, {"a/d", 2}},
			want:  "a/a | a/b | a/c a/d",
		},
		"a huge file": {
			files: []file{{"a/a", 1}, {"a/b", 30}, {"a/c", 1}, {"b/a", 1}},
			want:  "a/b | a/a a/c b/a",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var files []gitrepo.File
			for _, f := range test.files {
				files = append(files, gitrepo.File{Path: f.path, Patch: strings.Repeat("x", f.tenths*partSize/10)})
			}

			if got := describeParts(split(files)); got != test.want {
				t.Errorf("got %s\nwant %s", got, test.want)
			}
		})
	}
}

// TestSplitDeleted checks that deleted files take little room, however long they were, so that removing a directory does
// not cost more than writing one.
func TestSplitDeleted(t *testing.T) {
	files := []gitrepo.File{{Path: "main.go", Patch: strings.Repeat("x", partSize/4)}}
	for i := range 100 {
		files = append(files, gitrepo.File{
			Path: fmt.Sprintf("old/%d.go", i), Status: gitrepo.StatusDeleted, Patch: strings.Repeat("x", partSize/4),
		})
	}

	if parts := split(files); len(parts) != 1 {
		t.Errorf("got %d parts", len(parts))
	}
}

// TestSplitHugeFile checks that a huge file does not make the other parts so large that reviewers overlook defects.
func TestSplitHugeFile(t *testing.T) {
	files := []gitrepo.File{{Path: "lock", Patch: strings.Repeat("x", 100*partSize)}}
	for i := range 80 {
		files = append(files, gitrepo.File{Path: fmt.Sprintf("%d.go", i), Patch: strings.Repeat("x", partSize/8)})
	}

	parts := split(files)
	if len(parts) != 11 {
		t.Errorf("got %d parts", len(parts))
	}

	for _, part := range parts[1:] {
		if part.size() > partSize {
			t.Errorf("a part has %d bytes", part.size())
		}
	}
}

func describeParts(parts []part) string {
	described := make([]string, len(parts))

	for i, part := range parts {
		var paths []string
		for _, file := range part.files {
			paths = append(paths, file.Path)
		}

		described[i] = strings.Join(paths, " ")
	}

	return strings.Join(described, " | ")
}

// TestSplitGigantic checks that a change of any size has a limited number of parts, and that no file is lost. Of the
// medium files, no two fit into the size that a part has at first.
func TestSplitGigantic(t *testing.T) {
	for name, test := range map[string]struct{ count, size int }{
		"small files":  {5000, partSize / 10},
		"medium files": {39, partSize*maxParts/39 + 100},
	} {
		t.Run(name, func(t *testing.T) {
			var files []gitrepo.File
			for i := range test.count {
				files = append(files,
					gitrepo.File{Path: fmt.Sprintf("%d/%d", i%50, i), Patch: strings.Repeat("x", test.size)})
			}

			parts := split(files)

			seen := map[string]bool{}
			for _, part := range parts {
				for _, file := range part.files {
					seen[file.Path] = true
				}
			}

			if len(parts) < maxParts/2 || len(parts) > maxParts || len(seen) != len(files) {
				t.Errorf("got %d parts with %d files", len(parts), len(seen))
			}
		})
	}
}
