package review

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Ch00k/lgta/internal/gitrepo"
)

// The files in the inputs directory. Every one is there only when it has something to say, except the first two.
const (
	filesInput      = "files.md"
	changeInput     = "change.md"
	referencesInput = "references.md"
	guidanceInput   = "REVIEW.md"
	notesInput      = "notes.md"
	patchesDir      = "patches"

	// These two are there in a follow-up review.
	newInput   = "new.md"
	newPatches = "new"

	// These two are for the judge. They are written when the reviewers are done.
	findingsInput = "findings.json"
	threadsInput  = "threads.json"
)

const (
	maxReferences = 5

	// The limits of texts, in bytes. Strangers write them, and the reviewers pay for reading them.
	maxDescription = 32 << 10
	maxCommits     = 32 << 10
	maxReference   = 8 << 10
	maxGuidance    = 32 << 10

	// maxNoted is how many files each list in the notes names. Every agent reads the notes, and an update of vendored code
	// can touch thousands of files.
	maxNoted = 50
)

// inputs says which of the optional files an agent got.
type inputs struct {
	HasReferences bool
	HasGuidance   bool
	HasNotes      bool

	// FollowUp says that only what is new since an earlier review counts. ToReview is the list of the files that are new
	// then.
	FollowUp bool

	// Part is the number of the part that a reviewer covers, or 0 without parts. ToReview is the list of its files then.
	Part  int
	Parts int

	ToReview string

	// For the judge.
	HasThreads bool
	HasEarlier bool
}

// forPart returns the inputs for the reviewer of a part.
func (in inputs) forPart(number, parts int) inputs {
	if parts > 1 {
		in.Part, in.Parts, in.ToReview = number, parts, partInput(number)
	}

	return in
}

func partInput(number int) string { return fmt.Sprintf("part-%d.md", number) }

// inputWriter writes files into the inputs directory. It keeps the first error.
type inputWriter struct {
	dir string
	err error
}

// writeInputs creates the inputs directory, which all reviewers share. It returns in how many parts they review the
// files. In a follow-up review these have patches of their own, which show what is new.
func writeInputs(
	ctx context.Context,
	dir string,
	s subject,
	diff gitrepo.Diff,
	toReview []gitrepo.File,
	followUp bool,
	deviations []gitrepo.Deviation,
) (inputs, int, error) {
	w := &inputWriter{dir: dir}
	w.makeDir(".")
	w.makeDir(patchesDir)

	entries := w.writePatches(diff.Files)
	parts := split(toReview)

	provided := inputs{ToReview: filesInput, FollowUp: followUp}

	if followUp {
		provided.ToReview = newInput
		w.makeDir(newPatches)
		w.writeNewPatches(diff.Files, toReview, entries)
	}

	if len(parts) > 1 {
		for i, part := range parts {
			w.writeList(partInput(i+1), part.files, entries)
		}
	}

	commits, err := s.repo.Commits(ctx, s.target, s.head)
	if err != nil {
		return inputs{}, 0, err
	}

	w.write(changeInput, describe(s, commits))

	guidance, err := s.repo.ReadFile(ctx, s.target, guidanceInput)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return inputs{}, 0, err
	}

	provided.HasReferences = len(s.references) > 0
	provided.HasGuidance = strings.TrimSpace(string(guidance)) != ""
	provided.HasNotes = len(diff.LeftOut)+len(deviations) > 0

	if provided.HasReferences {
		var text strings.Builder

		for _, reference := range s.references {
			fmt.Fprintf(&text, "# %s\n\n%s\n\n%s\n\n", oneLine(reference.Title), reference.URL,
				cut(reference.Description, maxReference))
		}

		w.write(referencesInput, text.String())
	}

	if provided.HasGuidance {
		w.write(guidanceInput, cut(string(guidance), maxGuidance))
	}

	if provided.HasNotes {
		w.write(notesInput, notes(diff.LeftOut, deviations))
	}

	return provided, len(parts), w.err
}

func (w *inputWriter) makeDir(name string) {
	if w.err != nil {
		return
	}

	dir := filepath.Join(w.dir, name)

	// The mode has to let the user of the container in, whatever the umask is. The directory around it is private.
	if err := errors.Join(os.Mkdir(dir, 0o755), os.Chmod(dir, 0o755)); err != nil { //nolint:gosec // see above
		w.err = fmt.Errorf("writing the inputs of the review: %w", err)
	}
}

func (w *inputWriter) write(name, content string) {
	if w.err != nil {
		return
	}

	file := filepath.Join(w.dir, name)

	//nolint:gosec // readable for the reason that makeDir gives
	if err := errors.Join(os.WriteFile(file, []byte(content), 0o644), os.Chmod(file, 0o644)); err != nil {
		w.err = fmt.Errorf("writing the inputs of the review: %w", err)
	}
}

// writePatches writes a patch for each file, and the list that says which patch belongs to which file. It returns the
// entries of the list by the path of the file.
func (w *inputWriter) writePatches(files []gitrepo.File) map[string]string {
	entries := map[string]string{}

	for i, file := range files {
		name := patchName(patchesDir, i+1, file.Path)
		entries[file.Path] = listEntry(file, name)

		w.write(name, numberLines(file, true))
	}

	w.writeList(filesInput, files, entries)

	return entries
}

// writeNewPatches writes what is new in each file, and the list of these files. The files are all of the change, and those
// with something new. Their entries take the place of those that they have in the list of all files.
func (w *inputWriter) writeNewPatches(files, withNews []gitrepo.File, entries map[string]string) {
	for i, file := range files {
		at := slices.IndexFunc(withNews, func(f gitrepo.File) bool { return f.Path == file.Path })

		// A file that is new as a whole keeps its entry.
		if at < 0 || withNews[at].Patch == file.Patch {
			continue
		}

		name := patchName(newPatches, i+1, file.Path)
		entries[file.Path] = listEntry(withNews[at], name)

		w.write(name, numberLines(withNews[at], false))
	}

	w.writeList(newInput, withNews, entries)
}

func (w *inputWriter) writeList(name string, files []gitrepo.File, entries map[string]string) {
	var list strings.Builder
	for _, file := range files {
		list.WriteString(entries[file.Path])
	}

	w.write(name, list.String())
}

// listEntry describes a file and its patch on one line.
func listEntry(file gitrepo.File, patch string) string {
	added, deleted := countLines(file)

	what := string(file.Status)
	if file.OldPath != "" {
		what += " from " + displayPath(file.OldPath)
	}

	if file.Binary {
		what += ", binary, so the patch does not show the content"
	}

	return fmt.Sprintf("- %s (%s, +%d -%d): %s\n", displayPath(file.Path), what, added, deleted, patch)
}

var unsafeInName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// patchName returns a file name that is unique through its number and tells an agent what is in the patch.
func patchName(dir string, number int, filePath string) string {
	base := unsafeInName.ReplaceAllString(path.Base(filePath), "_")
	if len(base) > 60 {
		base = base[len(base)-60:]
	}

	return fmt.Sprintf("%s/%03d-%s.patch", dir, number, base)
}

// displayPath writes a path on one line. A path that has unusual characters is quoted.
func displayPath(filePath string) string {
	unusual := func(r rune) bool { return !unicode.IsPrint(r) || r == utf8.RuneError }
	if strings.ContainsFunc(filePath, unusual) {
		return strconv.Quote(filePath)
	}

	return filePath
}

// countLines counts the lines that the patches of the files add and delete. Binary files have none.
func countLines(files ...gitrepo.File) (added, deleted int) {
	for _, file := range files {
		for _, hunk := range file.Hunks {
			for _, line := range hunk.Lines {
				switch {
				case line.Old == 0:
					added++
				case line.New == 0:
					deleted++
				}
			}
		}
	}

	return added, deleted
}

// numberLines writes the patch of a file with the line numbers in front of each line of its hunks: the one before the
// change and the one after it. Models are bad at counting them from the headers of the hunks. The numbers before the
// change are left out where they are those of no revision.
func numberLines(file gitrepo.File, withOld bool) string {
	var (
		text  strings.Builder
		hunks = file.Hunks
		lines []gitrepo.Line // the rest of the current hunk
	)

	oldNumber := func(line gitrepo.Line) string {
		if !withOld {
			return ""
		}

		return lineNumber(line.Old)
	}

	text.WriteString("   old    new\n")

	for line := range strings.Lines(file.Patch) {
		switch {
		case strings.HasPrefix(line, `\`):
			fmt.Fprintf(&text, "%13s | %s", "", line)
		case len(lines) > 0:
			fmt.Fprintf(&text, "%6s %6s | %s", oldNumber(lines[0]), lineNumber(lines[0].New), line)
			lines = lines[1:]
		default:
			text.WriteString(line)

			if strings.HasPrefix(line, "@@ ") && len(hunks) > 0 {
				lines, hunks = hunks[0].Lines, hunks[1:]
			}
		}
	}

	return text.String()
}

func lineNumber(number int) string {
	if number == 0 {
		return ""
	}

	return strconv.Itoa(number)
}

// describe says what the author wants the change to do.
func describe(s subject, commits []gitrepo.Commit) string {
	var text strings.Builder

	if s.change != nil {
		fmt.Fprintf(&text, "# %s\n\n%s\nby %s, from the branch %s into %s\n\n%s\n\n", oneLine(s.change.Title),
			s.change.URL, s.change.Author, s.change.HeadBranch, s.targetName,
			cut(s.change.Description, maxDescription))
	} else {
		fmt.Fprintf(&text, "There is no pull request yet. The branch is compared with %s.\n\n", s.targetName)
	}

	text.WriteString(describeCommits(commits))

	return text.String()
}

// describeCommits returns the messages of the commits, which come oldest first. When they are too long together, the
// oldest are left out, because the newest say what the change has become.
func describeCommits(commits []gitrepo.Commit) string {
	var (
		messages []string // newest first
		size     int
	)

	for i, commit := range slices.Backward(commits) {
		message := cut(fmt.Sprintf("## Commit %.8s\n\n%s", commit.SHA, commit.Message), maxCommits)
		size += len(message)

		if size > maxCommits && len(messages) > 0 {
			messages = append(messages,
				fmt.Sprintf("[%s left out, because the messages are long]", count(i+1, "older commit")))
			break
		}

		messages = append(messages, message)
	}

	slices.Reverse(messages)

	return strings.Join(messages, "\n\n")
}

func notes(leftOut []gitrepo.LeftOut, deviations []gitrepo.Deviation) string {
	var text strings.Builder

	if len(leftOut) > 0 {
		text.WriteString("Changed files that are not part of the review:\n\n")

		for _, file := range leftOut[:min(len(leftOut), maxNoted)] {
			fmt.Fprintf(&text, "- %s (%s)\n", displayPath(file.Path), file.Reason)
		}

		noteRest(&text, len(leftOut))
		text.WriteString("\n")
	}

	if len(deviations) > 0 {
		text.WriteString("Where the checkout differs from the real code, for safety:\n\n")

		for _, deviation := range deviations[:min(len(deviations), maxNoted)] {
			fmt.Fprintf(&text, "- %s: %s\n", displayPath(deviation.Path), deviation.Reason)
		}

		noteRest(&text, len(deviations))
	}

	return text.String()
}

// noteRest ends a list in the notes with how many of its entries are not named.
func noteRest(text *strings.Builder, entries int) {
	if more := entries - maxNoted; more > 0 {
		fmt.Fprintf(text, "- and %d more\n", more)
	}
}

// cut shortens a text to at most limit bytes and says so.
func cut(text string, limit int) string {
	text = strings.TrimSpace(text)
	if len(text) <= limit {
		return text
	}

	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}

	return text[:limit] + "\n\n[the rest is left out, because the text is long]"
}
