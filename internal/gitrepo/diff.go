package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
)

// Diff is what a change does to the files of the repository.
type Diff struct {
	Files   []File
	LeftOut []LeftOut
}

// File is one changed file.
type File struct {
	Path    string // the old path when the file was deleted
	OldPath string // only when the file was renamed
	Status  Status
	Binary  bool // the patch does not show the content

	// Patch is what git prints for this file, from the line "diff --git" on. A file that turned into a symbolic link or
	// back has two of these, one that deletes it and one that creates it.
	Patch string
	Hunks []Hunk
}

// Status is what happened to a file.
type Status string

// What can happen to a file. A file whose mode changed counts as modified.
const (
	StatusAdded       Status = "added"
	StatusDeleted     Status = "deleted"
	StatusModified    Status = "modified"
	StatusRenamed     Status = "renamed" // possibly with changes
	StatusTypeChanged Status = "type changed"
)

var statuses = map[byte]Status{
	'A': StatusAdded,
	'D': StatusDeleted,
	'M': StatusModified,
	'R': StatusRenamed,
	'T': StatusTypeChanged,
}

// Hunk is a run of lines in a patch. The forges accept comments only on these lines, and a comment on several lines has
// to stay within one hunk.
type Hunk struct {
	Lines []Line
}

// Line is where a line of a patch is in the file. A line that the change adds has no old number, one that it deletes no
// new number. The missing one is 0.
type Line struct {
	Old int
	New int
}

// LeftOut is a changed file that is not reviewed.
type LeftOut struct {
	Path   string
	Reason string // the attribute that .gitattributes gives it, or lockFile
}

// generated is the attribute that marks a file as generated, or with the value false as not generated.
const generated = "linguist-generated"

// lockFile is the reason for leaving out a file that is in lockFiles.
const lockFile = "lock file"

// lockFiles are the names of files in which a package manager records the exact versions. They are long, and nobody
// reads them. They are those that GitHub collapses by their name, and those of Go and Yarn.
var lockFiles = []string{
	".terraform.lock.hcl", "apm.lock.yaml", "bun.lock", "bun.lockb", "Cargo.lock", "composer.lock", "deno.lock",
	"esy.lock", "flake.lock", "glide.lock", "go.sum", "Gopkg.lock", "mise.lock", "MODULE.bazel.lock",
	"npm-shrinkwrap.json", "Package.resolved", "package-lock.json", "pdm.lock", "Pipfile.lock", "pixi.lock",
	"pnpm-lock.yaml", "poetry.lock", "uv.lock", "yarn.lock",
}

// Diff compares two revisions, each a commit or a tree. It leaves out files that the .gitattributes of the target commit
// mark as generated or vendored, and lock files unless they are marked as not generated.
func (r *Repo) Diff(ctx context.Context, from, to, target string) (Diff, error) {
	files, err := r.compare(ctx, from, to)
	if err != nil {
		return Diff{}, err
	}

	noise, err := r.noise(ctx, files, target)
	if err != nil {
		return Diff{}, err
	}

	var (
		diff   Diff
		marked []LeftOut // by .gitattributes
	)

	for _, file := range files {
		// A file that moves into a vendored directory is still reviewed.
		reason := noise[file.Path]
		if file.OldPath != "" && noise[file.OldPath] == "" {
			reason = ""
		}

		switch reason {
		case "":
			diff.Files = append(diff.Files, file)
		case lockFile:
			diff.LeftOut = append(diff.LeftOut, LeftOut{Path: file.Path, Reason: reason})
		default:
			marked = append(marked, LeftOut{Path: file.Path, Reason: reason})
		}
	}

	// The lock files come first, because long lists are cut, and the project has not asked to leave them out.
	diff.LeftOut = append(diff.LeftOut, marked...)

	return diff, nil
}

// compare returns every file that differs between two revisions, each a commit or a tree.
func (r *Repo) compare(ctx context.Context, from, to string) ([]File, error) {
	// Git itself compares trees of any size, until the memory is full. Listing them stops in time.
	for _, revision := range []string{from, to} {
		if _, err := r.tree(ctx, revision); err != nil {
			return nil, err
		}
	}

	raw, patch, err := r.diffTree(ctx, from, to)
	if err != nil {
		return nil, err
	}

	files, err := changedFiles(raw)
	if err != nil {
		return nil, err
	}

	patches, err := splitPatches(patch)
	if err != nil {
		return nil, err
	}

	for i := range files {
		count := 1
		if files[i].Status == StatusTypeChanged {
			count = 2
		}

		if len(patches) < count {
			return nil, errors.New("git printed fewer patches than changed files; please report this")
		}

		for _, p := range patches[:count] {
			files[i].Patch += p.text
			files[i].Hunks = append(files[i].Hunks, p.hunks...)
			files[i].Binary = files[i].Binary || p.binary
		}

		patches = patches[count:]
	}

	if len(patches) > 0 {
		return nil, errors.New("git printed more patches than changed files; please report this")
	}

	return files, nil
}

// diffTree compares two revisions. It returns the records of the changed files and their patches. Its settings are those
// that the forges use for their diffs, so that the patches show the same lines.
func (r *Repo) diffTree(ctx context.Context, from, to string) (raw, patch []byte, err error) {
	out, err := r.git.limitedOutput(ctx, "diff-tree", "-r", "--find-renames=50%", "-l1000", "--no-ext-diff",
		"--no-textconv", "--no-color", "--submodule=short", "--ignore-submodules=none", "--raw", "-z", "--patch",
		"--unified=3", "--diff-algorithm=myers", "--indent-heuristic", "--inter-hunk-context=0", "--full-index",
		"--src-prefix=a/", "--dst-prefix=b/", from, to)

	// Every record ends with a NUL character and none is empty. Another one separates them from the patches.
	raw, patch, _ = bytes.Cut(out, []byte("\x00\x00"))

	return raw, patch, err
}

// changedFiles reads the records of the changed files.
func changedFiles(raw []byte) ([]File, error) {
	var files []File

	// Each file has the record ":<old mode> <new mode> <old id> <new id> <status>" and then a record with its path. A
	// renamed one has two paths.
	records := splitNUL(raw)
	for len(records) > 0 {
		fields := strings.Fields(records[0])
		if len(fields) != 5 || len(records) < 2 {
			return nil, fmt.Errorf("git diff-tree printed an unexpected record %q", records[0])
		}

		status, ok := statuses[fields[4][0]]
		if !ok {
			return nil, fmt.Errorf("git diff-tree printed an unknown status %q", fields[4])
		}

		file := File{Path: records[1], Status: status}
		records = records[2:]

		if status == StatusRenamed {
			if len(records) == 0 {
				return nil, fmt.Errorf("git diff-tree printed no new path for %q", file.Path)
			}

			file.OldPath, file.Path = file.Path, records[0]
			records = records[1:]
		}

		files = append(files, file)
	}

	return files, nil
}

// patch is one section of a diff, which starts with "diff --git".
type patch struct {
	text   string
	hunks  []Hunk
	binary bool
}

// splitPatches cuts a diff into the sections of its files. It counts the lines of each hunk, so that no content of a
// file is taken for a part of the format.
func splitPatches(diff []byte) ([]patch, error) {
	var (
		patches []patch
		start   int // of the current section
	)

	finish := func(end int) {
		if len(patches) > 0 {
			patches[len(patches)-1].text = string(diff[start:end])
		}
	}

	for at := 0; at < len(diff); {
		line, next := lineAt(diff, at)

		switch {
		case bytes.HasPrefix(line, []byte("diff --git ")):
			finish(at)

			patches = append(patches, patch{})
			start = at
		case len(patches) == 0:
			return nil, fmt.Errorf("the diff starts with an unexpected line %q", line)
		case bytes.HasPrefix(line, []byte("Binary files ")):
			patches[len(patches)-1].binary = true
		case bytes.HasPrefix(line, []byte("@@ ")):
			hunk, end, err := parseHunk(diff, line, next)
			if err != nil {
				return nil, err
			}

			current := &patches[len(patches)-1]
			current.hunks = append(current.hunks, hunk)
			next = end
		}

		at = next
	}

	finish(len(diff))

	return patches, nil
}

// parseHunk reads the lines of the hunk with this header, which begin at the offset. It returns the offset behind them.
func parseHunk(diff, header []byte, at int) (Hunk, int, error) {
	// @@ -<old line>,<old count> +<new line>,<new count> @@
	fields := strings.Fields(string(header))
	if len(fields) < 4 {
		return Hunk{}, 0, fmt.Errorf("unexpected header of a hunk %q", header)
	}

	oldLine, oldCount, oldErr := parseRange(fields[1], "-")
	newLine, newCount, newErr := parseRange(fields[2], "+")

	if err := errors.Join(oldErr, newErr); err != nil {
		return Hunk{}, 0, fmt.Errorf("unexpected header of a hunk %q: %w", header, err)
	}

	var hunk Hunk

	oldEnd, newEnd := oldLine+oldCount, newLine+newCount

	for oldLine < oldEnd || newLine < newEnd {
		if at >= len(diff) {
			return Hunk{}, 0, fmt.Errorf("the hunk %q ends too early", header)
		}

		_, next := lineAt(diff, at)

		switch diff[at] {
		case ' ':
			hunk.Lines = append(hunk.Lines, Line{Old: oldLine, New: newLine})
			oldLine++
			newLine++
		case '-':
			hunk.Lines = append(hunk.Lines, Line{Old: oldLine})
			oldLine++
		case '+':
			hunk.Lines = append(hunk.Lines, Line{New: newLine})
			newLine++
		case '\\': // "\ No newline at end of file"
		default:
			return Hunk{}, 0, fmt.Errorf("the hunk %q has an unexpected line", header)
		}

		at = next
	}

	return hunk, at, nil
}

// parseRange reads "<sign><line>,<count>". The count is left out when it is 1.
func parseRange(text, sign string) (line, count int, err error) {
	first, second, found := strings.Cut(strings.TrimPrefix(text, sign), ",")
	if !found {
		second = "1"
	}

	line, lineErr := strconv.Atoi(first)
	count, countErr := strconv.Atoi(second)

	return line, count, errors.Join(lineErr, countErr)
}

// lineAt returns the line that starts at the offset, without its end, and the offset of the next one.
func lineAt(text []byte, at int) (line []byte, next int) {
	length := bytes.IndexByte(text[at:], '\n')
	if length < 0 {
		return text[at:], len(text)
	}

	return text[at : at+length], at + length + 1
}

// noise returns the paths that are not worth a review, with the reason: the .gitattributes of the target commit mark them
// as generated or vendored, or they are lock files and it does not mark them as not generated.
func (r *Repo) noise(ctx context.Context, files []File, target string) (map[string]string, error) {
	var paths strings.Builder

	noise := map[string]string{}

	for _, file := range files {
		for _, name := range []string{file.Path, file.OldPath} {
			if slices.Contains(lockFiles, path.Base(name)) {
				noise[name] = lockFile
			}

			// Git refuses the whole list for a path that leads out of the repository.
			if isSafePath(name) {
				paths.WriteString(name + "\x00")
			}
		}
	}

	out, err := r.git.output(ctx, strings.NewReader(paths.String()), "check-attr", "-z", "--stdin", "--source="+target,
		generated, "linguist-vendored")
	if err != nil {
		return nil, err
	}

	// Three records for each path and attribute: the path, the attribute and its value.
	for record := range slices.Chunk(splitNUL(out), 3) {
		if len(record) != 3 {
			continue
		}

		switch name, attribute, value := record[0], record[1], record[2]; {
		case value == "set" || value == "true":
			noise[name] = attribute
		case attribute == generated && (value == "unset" || value == "false"):
			delete(noise, name)
		}
	}

	return noise, nil
}
