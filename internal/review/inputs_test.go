package review

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/gitrepo"
)

// TestReviewerPrompt checks that the prompt mentions the optional files exactly when they are there.
func TestReviewerPrompt(t *testing.T) {
	names := []string{referencesInput, guidanceInput, notesInput, newInput, "/inputs/" + newPatches + "`", "Your focus"}

	full := reviewerPrompt(inputs{
		HasReferences: true, HasGuidance: true, HasNotes: true, FollowUp: true, ToReview: newInput,
	}, "secrets")
	bare := reviewerPrompt(inputs{ToReview: filesInput}, "")

	for _, name := range names {
		if !strings.Contains(full, name) {
			t.Errorf("the prompt does not mention %s", name)
		}

		if strings.Contains(bare, name) {
			t.Errorf("the prompt mentions %s, which is not there", name)
		}
	}

	for _, name := range []string{"/checkout", "/inputs/" + filesInput, "/inputs/" + changeInput, "/inputs/" + patchesDir} {
		if !strings.Contains(bare, "`"+name+"`") {
			t.Errorf("the prompt does not mention %s", name)
		}
	}
}

// TestNumberLinesTypeChange checks a file that became a symbolic link, whose patch has two parts, and lines that look
// like the parts of a patch.
func TestNumberLinesTypeChange(t *testing.T) {
	file := gitrepo.File{
		Patch: "diff --git a/x b/x\ndeleted file mode 100644\n--- a/x\n+++ /dev/null\n@@ -1,2 +0,0 @@\n" +
			"-@@ -1 +1 @@\n--- a/x\n\\ No newline at end of file\n" +
			"diff --git a/x b/x\nnew file mode 120000\n--- /dev/null\n+++ b/x\n@@ -0,0 +1 @@\n+y\n",
		Hunks: []gitrepo.Hunk{
			{Lines: []gitrepo.Line{{Old: 1}, {Old: 2}}},
			{Lines: []gitrepo.Line{{New: 1}}},
		},
	}

	want := `   old    new
diff --git a/x b/x
deleted file mode 100644
--- a/x
+++ /dev/null
@@ -1,2 +0,0 @@
     1        | -@@ -1 +1 @@
     2        | --- a/x
              | \ No newline at end of file
diff --git a/x b/x
new file mode 120000
--- /dev/null
+++ b/x
@@ -0,0 +1 @@
            1 | +y
`
	if got := numberLines(file, true); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// TestPaths checks that no path can add a line to a list, or lead a patch out of its directory.
func TestPaths(t *testing.T) {
	tests := []struct{ path, shown, patch string }{
		{"a/b.go", "a/b.go", "patches/007-b.go.patch"},
		{"źródło.go", "źródło.go", "patches/007-_r_d_o.go.patch"},
		{"x\n- y", `"x\n- y"`, "patches/007-x_-_y.patch"},
		{"a\u202eb", `"a\u202eb"`, "patches/007-a_b.patch"},
		{"bad\xff", `"bad\xff"`, "patches/007-bad_.patch"},
		{"..", "..", "patches/007-...patch"},
		{
			strings.Repeat("a", 200) + ".go", strings.Repeat("a", 200) + ".go",
			"patches/007-" + strings.Repeat("a", 57) + ".go.patch",
		},
	}

	for _, test := range tests {
		if got := displayPath(test.path); got != test.shown {
			t.Errorf("%q is shown as %s, want %s", test.path, got, test.shown)
		}

		if got := patchName(patchesDir, 7, test.path); got != test.patch {
			t.Errorf("the patch of %q is %s, want %s", test.path, got, test.patch)
		}
	}
}

// TestDescribeCommits checks that of too many messages the newest are there, and that one that is too long is cut.
func TestDescribeCommits(t *testing.T) {
	commit := func(id string, size int) gitrepo.Commit {
		return gitrepo.Commit{SHA: id + "2345678", Message: strings.Repeat("m", size)}
	}

	tests := map[string]struct {
		commits []gitrepo.Commit
		want    []string // the beginnings of the paragraphs
	}{
		"all fit": {
			[]gitrepo.Commit{commit("a", 9), commit("b", 9)},
			[]string{"## Commit a2345678", "mmm", "## Commit b2345678", "mmm"},
		},
		"too many": {
			[]gitrepo.Commit{commit("a", 9), commit("b", maxCommits/2), commit("c", maxCommits/2), commit("d", 9)},
			[]string{
				"[2 older commits left out, because the messages are long]", "## Commit c2345678", "mmm",
				"## Commit d2345678", "mmm",
			},
		},
		"the newest is too long": {
			[]gitrepo.Commit{commit("a", 9), commit("b", maxCommits)},
			[]string{
				"[1 older commit left out, because the messages are long]", "## Commit b2345678", "mmm",
				"[the rest is left out, because the text is long]",
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got := describeCommits(test.commits)

			paragraphs := strings.Split(got, "\n\n")
			if len(paragraphs) != len(test.want) || len(got) > maxCommits+200 {
				t.Fatalf("got %d paragraphs with %d bytes, want %q", len(paragraphs), len(got), test.want)
			}

			for i, want := range test.want {
				if !strings.HasPrefix(paragraphs[i], want) {
					t.Errorf("paragraph %d is %.80q, want %q", i, paragraphs[i], want)
				}
			}
		})
	}
}

// TestNotes checks that a list of thousands of files does not reach the agents.
func TestNotes(t *testing.T) {
	var (
		leftOut    []gitrepo.LeftOut
		deviations []gitrepo.Deviation
	)

	for i := range 100 {
		leftOut = append(leftOut, gitrepo.LeftOut{Path: fmt.Sprintf("vendor/%d", i), Reason: "linguist-vendored"})
		deviations = append(deviations, gitrepo.Deviation{Path: fmt.Sprintf("link/%d", i), Reason: "it leads out"})
	}

	got := notes(leftOut, deviations)

	for _, want := range []string{
		"\n- vendor/49 (linguist-vendored)\n- and 50 more\n\nWhere", "\n- link/49: it leads out\n- and 50 more\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is missing in\n%s", want, got)
		}
	}
}

// TestCut checks that a long text ends at a whole character and says that it is cut.
func TestCut(t *testing.T) {
	const note = "\n\n[the rest is left out, because the text is long]"

	for text, want := range map[string]string{
		" short \n": "short",
		"123456":    "123456",
		"1234567":   "123456" + note,
		"12345é":    "12345" + note,
	} {
		if got := cut(text, 6); got != want {
			t.Errorf("%q became %q", text, got)
		}
	}
}
