package gitrepo

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strconv"
	"strings"
)

// Repo is a bare repository of lgta's own that holds the commits of a change. Its methods take full commit IDs.
type Repo struct {
	git *git
}

// Commit is one commit of a change.
type Commit struct {
	SHA     string
	Message string
}

// The file modes of git that need their own treatment.
const (
	modeFile       = "100644"
	modeExecutable = "100755"
	modeSymlink    = "120000"
	modeSubmodule  = "160000"
)

// treeEntry is a file, symbolic link or submodule in a revision.
type treeEntry struct {
	path string
	mode string
	id   string
}

// initRepo creates the bare repository of g, or repairs the basic files of one that is already there.
func initRepo(ctx context.Context, g *git, objectFormat string) error {
	_, err := g.output(ctx, nil, "init", "--quiet", "--bare", "--template=", "--initial-branch=main",
		"--object-format="+objectFormat)

	return err
}

// MergeBase returns the commit where head left target.
func (r *Repo) MergeBase(ctx context.Context, target, head string) (string, error) {
	base, err := r.git.line(ctx, "merge-base", target, head)
	if exitCode(err) == 1 {
		return "", errors.New("the change and its target branch have no commit in common; if the repository is a " +
			`shallow clone, run "git fetch --unshallow" in it first`)
	}

	return base, err
}

// Commits returns the commits of head that target does not have, oldest first.
func (r *Repo) Commits(ctx context.Context, target, head string) ([]Commit, error) {
	out, err := r.git.output(ctx, nil, "log", "-z", "--reverse", "--topo-order", "--encoding=UTF-8",
		"--format=%H%n%B", target+".."+head)
	if err != nil {
		return nil, err
	}

	var commits []Commit

	for _, record := range splitNUL(out) {
		sha, message, _ := strings.Cut(record, "\n")
		commits = append(commits, Commit{SHA: sha, Message: strings.TrimSpace(message)})
	}

	return commits, nil
}

// ReadFile returns a file as it is in a commit. It follows symbolic links within the repository. If there is no such
// file, the error wraps fs.ErrNotExist.
func (r *Repo) ReadFile(ctx context.Context, commit, path string) ([]byte, error) {
	found, err := r.lookUp(ctx, commit, path)
	if err != nil {
		return nil, err
	}

	if found.kind != "blob" {
		return nil, fmt.Errorf("%s in commit %s: %w", path, commit, fs.ErrNotExist)
	}

	return found.content, nil
}

// object is what a path leads to in a commit.
type object struct {
	kind    string // "blob", "tree", or something else when the path leads to nothing in the commit
	id      string
	content []byte
}

// lookUp finds the object at a path and follows symbolic links within the commit.
func (r *Repo) lookUp(ctx context.Context, commit, path string) (object, error) {
	// Git stops with an error for some of these, but the path can come from an agent.
	if !isSafePath(path) || strings.Contains(path, "\x00") {
		return object{}, nil
	}

	name := commit + ":" + path

	out, err := r.git.output(ctx, strings.NewReader(name+"\x00"), "cat-file", "-Z", "--batch", "--follow-symlinks")
	if err != nil {
		return object{}, err
	}

	header, content, _ := bytes.Cut(out, []byte{0})

	// Every other answer than an object has two fields, or repeats the name and ends in "missing".
	fields := strings.Fields(string(header))
	if len(fields) == 3 && !bytes.HasPrefix(header, []byte(name)) {
		return object{kind: fields[1], id: fields[0], content: bytes.TrimSuffix(content, []byte{0})}, nil
	}

	// "missing" can also mean that the path is there and its content is not.
	entry, err := r.git.output(ctx, nil, "ls-tree", "--full-tree", "-z", commit, "--", path)
	if err != nil {
		return object{}, err
	}

	if len(entry) > 0 && bytes.HasSuffix(header, []byte(" missing")) {
		return object{}, r.missingContent(path)
	}

	return object{}, nil
}

// missingContent is the error for a file whose content is not in the repository.
func (r *Repo) missingContent(path string) error {
	return &commandError{
		command: "cat-file",
		message: fmt.Sprintf("the content of %q is missing", path),
		advice:  r.git.advice,
	}
}

// tree lists everything in a commit or tree, in all directories.
func (r *Repo) tree(ctx context.Context, revision string) ([]treeEntry, error) {
	out, err := r.git.limitedOutput(ctx, "ls-tree", "-r", "-z", "--full-tree", revision)
	if err != nil {
		return nil, err
	}

	var entries []treeEntry

	for _, record := range splitNUL(out) {
		// <mode> SP <type> SP <id> TAB <path>
		info, path, _ := strings.Cut(record, "\t")

		fields := strings.Fields(info)
		if len(fields) != 3 {
			return nil, fmt.Errorf("git ls-tree printed an unexpected line %q", record)
		}

		entries = append(entries, treeEntry{path: path, mode: fields[0], id: fields[2]})
	}

	return entries, nil
}

// readBlobs passes the content of each entry to read, in order. What read leaves of the content is skipped.
func (r *Repo) readBlobs(ctx context.Context, entries []treeEntry, read func(treeEntry, io.Reader) error) error {
	if len(entries) == 0 {
		return nil
	}

	var ids strings.Builder
	for _, entry := range entries {
		ids.WriteString(entry.id + "\n")
	}

	return r.git.run(ctx, strings.NewReader(ids.String()), func(out io.Reader) error {
		buffered := bufio.NewReaderSize(out, 1<<16)

		for _, entry := range entries {
			if err := r.readBlob(buffered, entry, read); err != nil {
				return err
			}
		}

		return nil
	}, "cat-file", "--batch", "--buffer")
}

// readBlob reads one answer of git cat-file: a line "<id> blob <size>", the content and a line end.
func (r *Repo) readBlob(out *bufio.Reader, entry treeEntry, read func(treeEntry, io.Reader) error) error {
	header, err := out.ReadString('\n')
	if err != nil {
		return fmt.Errorf("reading %q from the repository: %w", entry.path, err)
	}

	fields := strings.Fields(header)
	if len(fields) != 3 || fields[1] != "blob" {
		return r.missingContent(entry.path)
	}

	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		return fmt.Errorf("reading %q from the repository: %w", entry.path, err)
	}

	content := io.LimitReader(out, size)
	if err := read(entry, content); err != nil {
		return err
	}

	if _, err := io.Copy(io.Discard, content); err != nil {
		return fmt.Errorf("reading %q from the repository: %w", entry.path, err)
	}

	if _, err := out.Discard(1); err != nil {
		return fmt.Errorf("reading %q from the repository: %w", entry.path, err)
	}

	return nil
}

// splitNUL splits output in which every record ends with a NUL character.
func splitNUL(out []byte) []string {
	if len(out) == 0 {
		return nil
	}

	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}
