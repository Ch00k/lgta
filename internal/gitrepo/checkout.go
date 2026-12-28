package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

const (
	// maxSymlinkTarget is the longest path that the common systems accept in a symbolic link.
	maxSymlinkTarget = 1023

	// maxCheckout is the space on the disk that a checkout may take.
	maxCheckout = 8 << 30

	// blockSize is what a file or directory takes on the disk in addition to its content, roughly.
	blockSize = 4 << 10
)

// Deviation is a place where a checkout differs from the revision.
type Deviation struct {
	Path   string
	Reason string
}

// Checkout writes the code of a commit to dir, which must not exist yet. It returns where it had to deviate.
//
// The files have exactly the content of the commit, whatever .gitattributes says. The instruction files for coding
// agents are the exception: they are those of the target commit. Every user of the machine can read the checkout, so
// that the user in a container can, and the directory around it has to be private. No symbolic link leads out of it.
func (r *Repo) Checkout(ctx context.Context, dir, head, target string) ([]Deviation, error) {
	code, err := r.tree(ctx, head)
	if err != nil {
		return nil, err
	}

	targetCode, err := r.tree(ctx, target)
	if err != nil {
		return nil, err
	}

	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating the checkout: %w", err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("creating the checkout: %w", err)
	}

	defer func() { _ = root.Close() }()

	w := &treeWriter{root: root, room: maxCheckout, madeDirs: map[string]bool{}}
	if err := w.makeDir("."); err != nil {
		return nil, fmt.Errorf("creating the checkout: %w", err)
	}

	instructions, err := r.instructions(ctx, w, target, targetCode)
	if err != nil {
		return nil, err
	}

	imports := importChecker{
		target: byFoldedPath(targetCode),
		head:   byFoldedPath(code),
		read:   func(entry treeEntry) ([]byte, error) { return r.blob(ctx, entry) },
	}

	// The instructions come first, so that nothing in the change can take their place.
	instructions = withoutDisplaced(w, instructions, code)

	err = r.writeEntries(ctx, w, instructions, func(entry treeEntry, content io.Reader) (io.Reader, error) {
		text, err := io.ReadAll(content)
		if err != nil {
			return nil, err
		}

		text, err = imports.disarm(entry.path, text)

		return bytes.NewReader(text), err
	})
	if err != nil {
		return nil, fmt.Errorf("writing the instruction files: %w", err)
	}

	code = slices.DeleteFunc(code, func(entry treeEntry) bool { return isInstruction(entry.path) })
	code = withoutRepositories(w, code)

	err = r.writeEntries(ctx, w, code, func(_ treeEntry, content io.Reader) (io.Reader, error) { return content, nil })
	if err != nil {
		return nil, fmt.Errorf("writing the checkout: %w", err)
	}

	return w.deviations, nil
}

// instructions returns the instruction files of the target commit. A symbolic link among them is replaced by what it
// leads to there, because the change can have other content in that place.
func (r *Repo) instructions(
	ctx context.Context,
	w *treeWriter,
	target string,
	code []treeEntry,
) ([]treeEntry, error) {
	var entries []treeEntry

	for _, entry := range code {
		if !isInstruction(entry.path) {
			continue
		}

		if entry.mode != modeSymlink {
			entries = append(entries, entry)
			continue
		}

		found, err := r.lookUp(ctx, target, entry.path)
		if err != nil {
			return nil, err
		}

		switch found.kind {
		case "blob":
			// Git does not say which file the link leads to. When another one has the same content, either will do.
			entry.id, entry.mode = found.id, modeFile
			if slices.ContainsFunc(
				code,
				func(e treeEntry) bool { return e.id == found.id && e.mode == modeExecutable },
			) {
				entry.mode = modeExecutable
			}

			entries = append(entries, entry)
		case "tree":
			below, err := r.tree(ctx, found.id)
			if err != nil {
				return nil, err
			}

			for _, file := range below {
				file.path = entry.path + "/" + file.path

				// A link further down could lead back up and never end.
				if file.mode == modeSymlink {
					w.deviate(file.path, "a symbolic link in a linked directory of instructions, left out")
				} else {
					entries = append(entries, file)
				}
			}
		default:
			w.deviate(
				entry.path,
				"an instruction file of the target branch, left out because it is a symbolic link to "+
					"nothing in the repository",
			)
		}
	}

	return entries, nil
}

// withoutDisplaced leaves out the instruction files for which the change has no room, because it has a file or a symbolic
// link where a directory above them was.
func withoutDisplaced(w *treeWriter, instructions, code []treeEntry) []treeEntry {
	taken := map[string]bool{}

	for _, entry := range code {
		if !isInstruction(entry.path) {
			taken[entry.path] = true
		}
	}

	return slices.DeleteFunc(instructions, func(entry treeEntry) bool {
		for dir := path.Dir(entry.path); dir != "."; dir = path.Dir(dir) {
			if taken[dir] {
				w.deviate(entry.path, "an instruction file of the target branch, left out because the change replaced "+
					"its directory")

				return true
			}
		}

		return false
	})
}

// withoutRepositories leaves out each file HEAD that makes git take its directory for a repository. Git would obey the
// configuration that the change puts beside it, and that can name programs to run.
func withoutRepositories(w *treeWriter, code []treeEntry) []treeEntry {
	names := map[string]bool{} // of files and directories, in folded case

	for _, entry := range code {
		for name := foldCase(entry.path); name != "." && !names[name]; name = path.Dir(name) {
			names[name] = true
		}
	}

	return slices.DeleteFunc(code, func(entry treeEntry) bool {
		beside := func(name string) bool { return names[foldCase(path.Join(path.Dir(entry.path), name))] }

		// The file "commondir" says that the other two are elsewhere.
		if foldCase(path.Base(entry.path)) != foldCase("HEAD") ||
			(!beside("commondir") && (!beside("objects") || !beside("refs"))) {
			return false
		}

		w.deviate(entry.path, "left out, because git would take the directory for a repository")

		return true
	})
}

// blob returns the content of one file.
func (r *Repo) blob(ctx context.Context, entry treeEntry) ([]byte, error) {
	var content []byte

	err := r.readBlobs(ctx, []treeEntry{entry}, func(_ treeEntry, blob io.Reader) error {
		var err error
		content, err = io.ReadAll(blob)

		return err
	})

	return content, err
}

// writeEntries writes files, submodules and symbolic links. The content of each file goes through the function first.
//
// The links come last: where names differ only in case but the disk treats them as the same, a file could otherwise be
// written through a link.
func (r *Repo) writeEntries(
	ctx context.Context,
	w *treeWriter,
	entries []treeEntry,
	convert func(treeEntry, io.Reader) (io.Reader, error),
) error {
	var files, links []treeEntry

	for _, entry := range entries {
		switch {
		case !isSafePath(entry.path):
			w.deviate(entry.path, "left out, because git does not allow the name")
		case entry.mode == modeSubmodule:
			if err := w.tolerate(entry.path, w.makeDir(entry.path)); err != nil {
				return err
			}
		case entry.mode == modeSymlink:
			links = append(links, entry)
		default:
			files = append(files, entry)
		}
	}

	err := r.readBlobs(ctx, files, func(entry treeEntry, content io.Reader) error {
		converted, err := convert(entry, content)
		if err != nil {
			return err
		}

		return w.tolerate(entry.path, w.writeFile(entry.path, converted, entry.mode == modeExecutable))
	})
	if err != nil {
		return err
	}

	return r.readBlobs(ctx, links, func(entry treeEntry, content io.Reader) error {
		// Whatever is longer cannot be a link, and may not fit in the memory.
		target, err := io.ReadAll(io.LimitReader(content, maxSymlinkTarget+1))
		if err != nil {
			return err
		}

		if staysInside(entry.path, string(target)) {
			return w.tolerate(entry.path, w.writeSymlink(entry.path, string(target)))
		}

		w.deviate(entry.path, "a symbolic link that can lead out of the repository, written as a file with its target")

		whole := io.MultiReader(bytes.NewReader(target), content)

		return w.tolerate(entry.path, w.writeFile(entry.path, whole, false))
	})
}

// dotGit matches the names, in folded case, that some disk takes for ".git". "git~1" is its short name on Windows.
var dotGit = regexp.MustCompile(`^(\.GIT|GIT~1)[ .]*([:\\]|$)`)

// isSafePath reports whether git itself would write a file with this path on every system. A crafted tree can hold
// others.
func isSafePath(filePath string) bool {
	return !slices.ContainsFunc(strings.Split(filePath, "/"), func(part string) bool {
		return part == "" || part == "." || part == ".." || dotGit.MatchString(foldCase(part))
	})
}

// staysInside reports whether a symbolic link at linkPath certainly leads to a place in the checkout.
//
// Going up is allowed only at the start of the target, where it begins at the directory of the link itself. After the
// name of a directory it is not, because that directory can be a link too, and ".." is then somewhere else.
func staysInside(linkPath, target string) bool {
	if target == "" || len(target) > maxSymlinkTarget || strings.HasPrefix(target, "/") ||
		strings.Contains(target, "\x00") {
		return false
	}

	up, clear := stepsUp(target)

	return clear && up <= strings.Count(linkPath, "/")
}

// stepsUp counts the ".." at the start of a path. The count is clear only when no other ".." follows a name.
func stepsUp(target string) (count int, clear bool) {
	down := false

	for part := range strings.SplitSeq(target, "/") {
		switch part {
		case "", ".":
		case "..":
			if down {
				return 0, false
			}

			count++
		default:
			down = true
		}
	}

	return count, true
}

// treeWriter writes files below a directory and never outside of it.
type treeWriter struct {
	root       *os.Root
	room       int64 // what the checkout may still take on the disk
	madeDirs   map[string]bool
	deviations []Deviation
}

func (w *treeWriter) deviate(filePath, reason string) {
	w.deviations = append(w.deviations, Deviation{Path: filePath, Reason: reason})
}

// use counts space on the disk. It fails when the checkout has taken all that it may.
func (w *treeWriter) use(size int64) error {
	w.room -= size
	if w.room < 0 {
		return fmt.Errorf("the checkout takes more than %d GiB: %w", maxCheckout>>30, ErrTooLarge)
	}

	return nil
}

// tolerate turns the errors that come from an unusual name into a deviation.
func (w *treeWriter) tolerate(filePath string, err error) error {
	switch {
	case errors.Is(err, fs.ErrExist), errors.Is(err, syscall.ENOTDIR):
		w.deviate(filePath, "left out, because this computer takes its name for the same as another one")
	case errors.Is(err, syscall.EILSEQ), errors.Is(err, syscall.ENAMETOOLONG):
		w.deviate(filePath, "left out, because this computer cannot store its name")
	default:
		return err
	}

	return nil
}

// makeDir creates a directory with those above it. Its permissions do not depend on the user's umask.
func (w *treeWriter) makeDir(dir string) error {
	if w.madeDirs[dir] {
		return nil
	}

	if dir != "." {
		if err := w.makeDir(path.Dir(dir)); err != nil {
			return err
		}

		if err := w.use(blockSize); err != nil {
			return err
		}

		err := w.root.Mkdir(dir, 0o755)
		if errors.Is(err, fs.ErrExist) {
			// Another spelling of a directory that is there already is fine, a file is not.
			info, statErr := w.root.Lstat(dir)
			if statErr != nil || !info.IsDir() {
				return errors.Join(err, statErr)
			}
		} else if err != nil {
			return err
		}
	}

	if err := w.root.Chmod(dir, 0o755); err != nil {
		return err
	}

	w.madeDirs[dir] = true

	return nil
}

func (w *treeWriter) writeFile(filePath string, content io.Reader, executable bool) error {
	if err := w.makeDir(path.Dir(filePath)); err != nil {
		return err
	}

	file, err := w.root.OpenFile(filePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}

	mode := fs.FileMode(0o644)
	if executable {
		mode = 0o755
	}

	size, copyErr := io.Copy(file, io.LimitReader(content, w.room+1))

	return errors.Join(copyErr, w.use(size+blockSize), file.Chmod(mode), file.Close())
}

func (w *treeWriter) writeSymlink(linkPath, target string) error {
	if err := w.makeDir(path.Dir(linkPath)); err != nil {
		return err
	}

	if err := w.use(blockSize); err != nil {
		return err
	}

	return w.root.Symlink(target, linkPath)
}
